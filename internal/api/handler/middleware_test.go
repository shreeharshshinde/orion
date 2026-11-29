package handler

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	"github.com/shreeharshshinde/orion/internal/observability"
)

func TestTracingMiddleware_ExtractsTraceparent(t *testing.T) {
	tp := sdktrace.NewTracerProvider()
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.TraceContext{})

	const incomingTraceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	const incomingSpanID = "00f067aa0ba902b7"
	traceparent := "00-" + incomingTraceID + "-" + incomingSpanID + "-01"

	var capturedSpan trace.Span
	innerHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedSpan = trace.SpanFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	})

	handler := TracingMiddleware(innerHandler)

	req := httptest.NewRequest(http.MethodGet, "/jobs/123", nil)
	req.Header.Set("traceparent", traceparent)
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	if capturedSpan == nil || !capturedSpan.SpanContext().IsValid() {
		t.Fatal("expected valid span in request context")
	}

	if got := capturedSpan.SpanContext().TraceID().String(); got != incomingTraceID {
		t.Errorf("expected TraceID %q, got %q", incomingTraceID, got)
	}
}

func TestTracingMiddleware_CreatesRootSpanWhenNoTraceparent(t *testing.T) {
	tp := sdktrace.NewTracerProvider()
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.TraceContext{})

	var capturedSpan trace.Span
	innerHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedSpan = trace.SpanFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	})

	handler := TracingMiddleware(innerHandler)

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	if capturedSpan == nil || !capturedSpan.SpanContext().IsValid() {
		t.Fatal("expected valid span in request context")
	}

	if capturedSpan.SpanContext().TraceID().String() == "" {
		t.Error("expected non-empty TraceID")
	}
}

func TestMetricsMiddleware_RecordsMetrics(t *testing.T) {
	reg := prometheus.NewRegistry()
	metrics := observability.NewMetrics(reg)

	innerHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	})

	handler := MetricsMiddleware(metrics, innerHandler)

	req := httptest.NewRequest(http.MethodPost, "/jobs", nil)
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	count := testutil.ToFloat64(metrics.HTTPRequestsTotal.WithLabelValues("POST", "/jobs", "201"))
	if count != 1 {
		t.Errorf("expected HTTPRequestsTotal=1, got %v", count)
	}
}

func TestRequestLogger_EnrichesWithTrace(t *testing.T) {
	tp := sdktrace.NewTracerProvider()
	otel.SetTracerProvider(tp)

	tracer := tp.Tracer("test")
	ctx, span := tracer.Start(context.Background(), "test-span")
	defer span.End()

	baseLogger := slog.New(slog.NewTextHandler(io.Discard, nil))
	req := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)

	enriched := RequestLogger(req, baseLogger)
	if enriched == baseLogger {
		t.Error("expected enriched logger to differ from base logger when span is present")
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// MaxBodySizeMiddleware tests
// ─────────────────────────────────────────────────────────────────────────────

// echoBodyHandler reads the entire request body and writes it back with 200.
// If reading fails it writes the error message with 400.
func echoBodyHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(err.Error()))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	})
}

func TestMaxBodySizeMiddleware(t *testing.T) {
	tests := []struct {
		name           string
		limit          int64
		bodySize       int
		wantStatus     int
		wantErrContain string // non-empty → response body must contain this substring
	}{
		{
			name:           "oversized body is rejected",
			limit:          100,
			bodySize:       101,
			wantStatus:     http.StatusBadRequest,
			wantErrContain: "request body too large",
		},
		{
			name:       "body at exact limit is allowed",
			limit:      100,
			bodySize:   100,
			wantStatus: http.StatusOK,
		},
		{
			name:       "body below limit is allowed",
			limit:      100,
			bodySize:   50,
			wantStatus: http.StatusOK,
		},
		{
			name:       "limit zero disables restriction",
			limit:      0,
			bodySize:   512 * 1024, // 512 KiB — well above any default
			wantStatus: http.StatusOK,
		},
		{
			name:       "negative limit disables restriction",
			limit:      -1,
			bodySize:   512 * 1024,
			wantStatus: http.StatusOK,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mw := MaxBodySizeMiddleware(tc.limit)(echoBodyHandler())

			body := bytes.Repeat([]byte("x"), tc.bodySize)
			req := httptest.NewRequest(http.MethodPost, "/jobs", bytes.NewReader(body))
			rec := httptest.NewRecorder()

			mw.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Errorf("status: want %d, got %d (body: %q)", tc.wantStatus, rec.Code, rec.Body.String())
			}

			if tc.wantErrContain != "" && !strings.Contains(rec.Body.String(), tc.wantErrContain) {
				t.Errorf("response body %q does not contain %q", rec.Body.String(), tc.wantErrContain)
			}
		})
	}
}

// TestMaxBodySizeMiddleware_DisabledPassesThrough verifies that limit=0 returns
// the next handler unmodified (the same http.Handler pointer, not a wrapper).
// This is an implementation detail but confirms zero overhead on the hot path.
func TestMaxBodySizeMiddleware_DisabledPassesThrough(t *testing.T) {
	inner := echoBodyHandler()
	result := MaxBodySizeMiddleware(0)(inner)

	// When limit <= 0, MaxBodySizeMiddleware returns next unchanged.
	// We can't compare interface values directly, but we can verify that a
	// 1 MiB body is accepted without error — the meaningful observable outcome.
	body := bytes.Repeat([]byte("a"), 1024*1024)
	req := httptest.NewRequest(http.MethodPost, "/jobs", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	result.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("expected 200 with disabled limit, got %d", rec.Code)
	}
	if rec.Body.Len() != len(body) {
		t.Errorf("expected echoed body length %d, got %d", len(body), rec.Body.Len())
	}
}
