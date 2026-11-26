package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"google.golang.org/grpc"

	grpcserver "github.com/shreeharshshinde/orion/internal/api/grpc"
	"github.com/shreeharshshinde/orion/internal/api/handler"
	"github.com/shreeharshshinde/orion/internal/config"
	"github.com/shreeharshshinde/orion/internal/observability"
	redisqueue "github.com/shreeharshshinde/orion/internal/queue/redis"
	"github.com/shreeharshshinde/orion/internal/scheduler"
	"github.com/shreeharshshinde/orion/internal/store/postgres"
	workercancel "github.com/shreeharshshinde/orion/internal/worker/cancel"
)

func main() {
	// ── 1. Config ─────────────────────────────────────────────────────────────
	cfg, err := config.Load()
	if err != nil {
		slog.Error("failed to load config", "err", err)
		os.Exit(1)
	}

	// ── 2. Logger ─────────────────────────────────────────────────────────────
	logger := observability.NewLogger(cfg.Service.LogLevel, "orion-api", cfg.Service.Environment)

	// ── 3. Prometheus registry + metrics [Phase 6] ────────────────────────────
	reg := prometheus.NewRegistry()
	metrics := observability.NewMetrics(reg)

	metricsSrv := observability.MetricsServer(cfg.Observability.MetricsPort, reg)
	go func() {
		logger.Info("metrics server listening", "port", cfg.Observability.MetricsPort)
		if err := metricsSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error("metrics server error", "err", err)
		}
	}()

	// ── 4. Tracing ────────────────────────────────────────────────────────────
	ctx := context.Background()
	shutdownTracing, err := observability.SetupTracing(
		ctx,
		"orion-api",
		cfg.Observability.ServiceVersion,
		cfg.Observability.OTLPEndpoint,
		cfg.Observability.TracingSampleRate,
		cfg.Observability.TracingTLS,
	)
	if err != nil {
		logger.Warn("tracing setup failed, continuing without traces", "err", err)
	} else {
		defer func() {
			tCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = shutdownTracing(tCtx)
		}()
	}

	// ── 5. PostgreSQL ─────────────────────────────────────────────────────────
	poolCfg, err := pgxpool.ParseConfig(cfg.Database.DSN)
	if err != nil {
		logger.Error("invalid database DSN", "err", err)
		os.Exit(1)
	}
	poolCfg.MaxConns = cfg.Database.MaxConns
	poolCfg.MinConns = cfg.Database.MinConns
	poolCfg.MaxConnIdleTime = cfg.Database.MaxConnIdleTime
	poolCfg.MaxConnLifetime = cfg.Database.MaxConnLifetime

	db, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		logger.Error("failed to connect to postgres", "err", err)
		os.Exit(1)
	}
	defer db.Close()

	if err := db.Ping(ctx); err != nil {
		logger.Error("postgres ping failed", "err", err)
		os.Exit(1)
	}
	logger.Info("connected to postgres")

	// ── 6. Store ──────────────────────────────────────────────────────────────
	pgStore := postgres.New(db).WithMetrics(metrics)

	// ── 6a. Redis client + queue (for /queues/{name}/stats depth reporting) ──
	redisClient := redis.NewClient(&redis.Options{
		Addr:     cfg.Redis.Addr,
		Password: cfg.Redis.Password,
		DB:       cfg.Redis.DB,
		PoolSize: cfg.Redis.PoolSize,
	})
	redisQ, err := redisqueue.New(redisClient, metrics, logger, "")
	if err != nil {
		logger.Warn("redis queue init failed, /queues stats will show depth=0", "err", err)
		redisQ = nil
	}
	if redisQ != nil {
		defer redisQ.Close()
	}

	// ── 6b. Rate limiter (shared with queue handler for /stats token reporting) ─
	rateLimiter := scheduler.NewQueueRateLimiter(map[string]scheduler.BucketConfig{
		"orion:queue:high":    {RatePerSec: cfg.Queue.High.RatePerSec, Burst: cfg.Queue.High.Burst},
		"orion:queue:default": {RatePerSec: cfg.Queue.Default.RatePerSec, Burst: cfg.Queue.Default.Burst},
		"orion:queue:low":     {RatePerSec: cfg.Queue.Low.RatePerSec, Burst: cfg.Queue.Low.Burst},
	})

	// ── 7. gRPC server [Phase 7] ──────────────────────────────────────────────
	// InstrumentedStore wraps pgStore and publishes job events to the broadcaster
	// on every state transition (running, completed, failed). The worker pool
	// uses this store so events are emitted when jobs change state.
	broadcaster := grpcserver.NewBroadcaster()
	instrumentedStore := grpcserver.NewInstrumentedStore(pgStore, broadcaster)

	// PG LISTEN/NOTIFY notifier: receives pg_notify('orion_job_events', ...) fired
	// by TransitionJobState and publishes to the broadcaster. This replaces the
	// 500ms poll ticker in WatchJob, dropping streaming DB load to near-zero.
	notifier := grpcserver.NewNotifier(cfg.Database.DSN, broadcaster, logger)
	notifierCtx, notifierCancel := context.WithCancel(ctx)
	go notifier.Run(notifierCtx)

	// maxGRPCMsgSize mirrors the HTTP body limit: 10 MiB per incoming message.
	// gRPC payload sizes are determined by the proto schema and do not vary by
	// environment, so this is a constant rather than a config value.
	const maxGRPCMsgSize = 10 * 1024 * 1024

	grpcSrv := grpc.NewServer(
		grpc.StatsHandler(otelgrpc.NewServerHandler()),
		grpc.MaxRecvMsgSize(maxGRPCMsgSize),
		// Phase 13: Bearer token authentication on all unary and streaming RPCs.
		// When cfg.Service.APIKey is empty, interceptors are no-ops.
		grpc.ChainUnaryInterceptor(
			handler.AuthUnaryInterceptor(cfg.Service.APIKey),
		),
		grpc.ChainStreamInterceptor(
			handler.AuthStreamInterceptor(cfg.Service.APIKey),
		),
	)
	grpcserver.RegisterGRPCServer(grpcSrv, grpcserver.NewServer(instrumentedStore, broadcaster, logger))

	grpcLis, err := net.Listen("tcp", fmt.Sprintf(":%d", cfg.Service.GRPCPort))
	if err != nil {
		logger.Error("failed to start gRPC listener", "err", err, "port", cfg.Service.GRPCPort)
		os.Exit(1)
	}
	go func() {
		logger.Info("gRPC server listening", "port", cfg.Service.GRPCPort)
		if err := grpcSrv.Serve(grpcLis); err != nil {
			logger.Error("gRPC server error", "err", err)
		}
	}()

	// ── 8. HTTP routes ────────────────────────────────────────────────────────
	// HTTP handlers use pgStore directly — they don't need event broadcasting.
	mux := http.NewServeMux()

	cancelSignaler := workercancel.NewRedisSignaler(redisClient)
	jobHandler := handler.NewJobHandler(pgStore, redisQ, logger, cancelSignaler)
	mux.HandleFunc("POST /jobs", jobHandler.SubmitJob)
	mux.HandleFunc("GET /jobs", jobHandler.ListJobs)
	mux.HandleFunc("GET /jobs/{id}", jobHandler.GetJob)
	mux.HandleFunc("GET /jobs/{id}/executions", jobHandler.GetExecutions)
	mux.HandleFunc("POST /jobs/{id}/cancel", jobHandler.CancelJob)
	mux.HandleFunc("POST /jobs/{id}/replay", jobHandler.ReplayJob)
	mux.HandleFunc("DELETE /jobs/{id}", jobHandler.DeleteJob)

	workerHandler := handler.NewWorkerHandler(pgStore, logger)
	mux.HandleFunc("GET /workers", workerHandler.ListWorkers)

	pipelineHandler := handler.NewPipelineHandler(pgStore, logger)
	mux.HandleFunc("POST /pipelines", pipelineHandler.CreatePipeline)
	mux.HandleFunc("GET /pipelines", pipelineHandler.ListPipelines)
	mux.HandleFunc("GET /pipelines/{id}", pipelineHandler.GetPipeline)
	mux.HandleFunc("GET /pipelines/{id}/jobs", pipelineHandler.GetPipelineJobs)
	mux.HandleFunc("POST /pipelines/{id}/cancel", pipelineHandler.CancelPipeline)

	// ── Phase 8: queue config routes ─────────────────────────────────────────
	// GET  /queues                  → list all queue configurations
	// GET  /queues/{name}           → get config for one queue
	// PUT  /queues/{name}           → update queue config (live reload, no restart)
	// GET  /queues/{name}/stats     → real-time depth + token availability
	queueHandler := handler.NewQueueHandler(pgStore, rateLimiter, redisQ, logger)
	mux.HandleFunc("GET /queues", queueHandler.ListQueues)
	mux.HandleFunc("GET /queues/{name}", queueHandler.GetQueue)
	mux.HandleFunc("PUT /queues/{name}", queueHandler.UpdateQueue)
	mux.HandleFunc("GET /queues/{name}/stats", queueHandler.GetQueueStats)

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if err := db.Ping(r.Context()); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"status":"unavailable"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ready"}`))
	})

	// ── 9. Observability + Auth + Body limit middleware chain ─────────────────
	// Order (outermost → innermost):
	//   TracingMiddleware      – root OTel span covering the full request lifetime
	//   AuthMiddleware         – rejects unauthenticated requests with 401 before
	//                            any body bytes are read
	//   MaxBodySizeMiddleware  – wraps r.Body with http.MaxBytesReader so handlers
	//                            that call json.Decode get a 400 on oversized bodies
	//   MetricsMiddleware      – records HTTP counters/histograms for authenticated,
	//                            size-valid requests
	//   mux                    – routes to the appropriate handler
	instrumentedHandler := handler.TracingMiddleware(
		handler.AuthMiddleware(cfg.Service.APIKey,
			handler.MaxBodySizeMiddleware(cfg.Service.MaxRequestBodyBytes)(
				handler.MetricsMiddleware(metrics, mux),
			),
		),
	)

	// ── 10. HTTP server ───────────────────────────────────────────────────────
	srv := &http.Server{
		Addr:         fmt.Sprintf(":%d", cfg.Service.HTTPPort),
		Handler:      instrumentedHandler,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		logger.Info("API server listening",
			"port", cfg.Service.HTTPPort,
			"env", cfg.Service.Environment,
		)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error("server exited unexpectedly", "err", err)
			os.Exit(1)
		}
	}()

	<-stop
	logger.Info("shutdown signal received")

	// Stop the PG notifier first so no new events are published during drain.
	notifierCancel()

	// Graceful shutdown: gRPC first (drains in-flight streams), then HTTP
	grpcSrv.GracefulStop()
	logger.Info("gRPC server stopped")

	_ = metricsSrv.Shutdown(context.Background())

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("graceful shutdown failed", "err", err)
	} else {
		logger.Info("API server stopped cleanly")
	}
}
