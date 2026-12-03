//go:build integration
// +build integration

// Package load contains EXP-01: Ghost Advancement chaos experiment.
//
// # What this test measures
//
// Ghost Advancement is a correctness violation in asynchronous DAG advancement:
// a downstream node begins execution before its parent's failure has propagated
// through the cascade-cancel routine. This happens because advanceOne() in
// internal/pipeline/advancement.go evaluates node eligibility and detects
// failures from the same stale database snapshot, without a wrapping transaction.
//
// # How to run
//
//	# Start infrastructure first:
//	docker compose up -d postgres redis
//	make migrate-up
//
//	# Run at default concurrency (5 workers):
//	go test -tags=integration -v -timeout=300s \
//	    ./tests/e2e/load/ -run TestEXP01_GhostAdvancement
//
//	# Run at all four concurrency levels (full research sweep):
//	for c in 1 5 10 20; do
//	    EXP01_CONCURRENCY=$c go test -tags=integration -v -timeout=300s \
//	        ./tests/e2e/load/ -run TestEXP01_GhostAdvancement
//	done
//
// # What counts as a Ghost Advancement event
//
// A Ghost Advancement is confirmed when a child node's job_execution row has
// started_at AFTER its parent node's job reached status=failed or status=dead.
// This means the child worker picked up the job after the parent was already
// known to have failed — the cascade-cancel arrived too late.
//
// # Expected output
//
// The test prints a results table compatible with RESEARCH.md Section 6:
//
//	=== EXP-01 Ghost Advancement Results ===
//	Concurrency : 5
//	Pipelines   : 100
//	GA events   : 3
//	GA rate     : 3.00%
//	...
package load

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/shreeharshshinde/orion/internal/domain"
	"github.com/shreeharshshinde/orion/internal/pipeline"
	redisqueue "github.com/shreeharshshinde/orion/internal/queue/redis"
	"github.com/shreeharshshinde/orion/internal/scheduler"
	pgstore "github.com/shreeharshshinde/orion/internal/store/postgres"
	"github.com/shreeharshshinde/orion/internal/worker"
)

// ─── experiment parameters ────────────────────────────────────────────────────

const (
	// defaultPipelineCount is the number of DAG pipelines submitted per run.
	// Each pipeline has the shape: root → [child-A, child-B].
	// Increasing this gives more statistical confidence in the GA rate.
	defaultPipelineCount = 100

	// chaosDelayMin is the minimum time before chaos injection fires on a
	// running parent. The delay is randomised to prevent all injections
	// happening at the same scheduler tick.
	chaosDelayMin = 50 * time.Millisecond
	chaosDelayMax = 300 * time.Millisecond

	// advancerTickInterval matches the scheduler's default tick so the race
	// window is representative of production behaviour.
	advancerTickInterval = 500 * time.Millisecond

	// testTimeout is the hard upper bound for the entire experiment.
	testTimeout = 4 * time.Minute
)

// ─── environment helpers ──────────────────────────────────────────────────────

func testDSN() string {
	if v := os.Getenv("ORION_DATABASE_DSN"); v != "" {
		return v
	}
	return "postgres://orion:orion@localhost:5432/orion?sslmode=disable"
}

func testRedisAddr() string {
	if v := os.Getenv("ORION_REDIS_ADDR"); v != "" {
		return v
	}
	return "localhost:6380"
}

// expConcurrency reads EXP01_CONCURRENCY from the environment.
// Defaults to 5 if not set. Valid values: 1, 5, 10, 20.
func expConcurrency() int {
	if v := os.Getenv("EXP01_CONCURRENCY"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return 5
}

// expPipelineCount reads EXP01_PIPELINES from the environment.
func expPipelineCount() int {
	if v := os.Getenv("EXP01_PIPELINES"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return defaultPipelineCount
}

// ─── chaos signal map ─────────────────────────────────────────────────────────

// chaosSignals maps parent job ID → channel that the chaos goroutine closes
// to signal "inject failure now". The chaos_parent handler blocks on this
// channel, then returns an error — simulating a worker crash mid-execution.
var (
	chaosMu      sync.Mutex
	chaosSignals = make(map[uuid.UUID]chan struct{})
)

func registerChaosSignal(jobID uuid.UUID) chan struct{} {
	ch := make(chan struct{})
	chaosMu.Lock()
	chaosSignals[jobID] = ch
	chaosMu.Unlock()
	return ch
}

func fireChaosSignal(jobID uuid.UUID) {
	chaosMu.Lock()
	ch, ok := chaosSignals[jobID]
	chaosMu.Unlock()
	if ok {
		select {
		case <-ch: // already closed
		default:
			close(ch)
		}
	}
}

func getChaosSignal(jobID uuid.UUID) (chan struct{}, bool) {
	chaosMu.Lock()
	defer chaosMu.Unlock()
	ch, ok := chaosSignals[jobID]
	return ch, ok
}

// ─── chaos_parent handler ─────────────────────────────────────────────────────

// chaosParentHandler is the inline handler registered as "chaos_parent".
// It blocks until its chaos signal fires, then returns an error.
// This simulates a parent node's worker dying mid-execution, which is
// the trigger condition for a Ghost Advancement race.
//
// The signal is fired externally by the chaos injection goroutine after
// a random delay between chaosDelayMin and chaosDelayMax.
func chaosParentHandler(ctx context.Context, job *domain.Job) error {
	ch, ok := getChaosSignal(job.ID)
	if !ok {
		// No signal registered — this is a child job, complete normally.
		return nil
	}

	// Block until chaos fires or context is cancelled (test timeout).
	select {
	case <-ch:
		return fmt.Errorf("chaos: simulated parent worker failure (job_id=%s)", job.ID)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// chaosChildHandler is the inline handler registered as "chaos_child".
// It completes successfully. Its job_execution record is what we check
// for Ghost Advancement: did it start after its parent failed?
func chaosChildHandler(_ context.Context, _ *domain.Job) error {
	// Intentional small sleep to make the execution window observable.
	time.Sleep(20 * time.Millisecond)
	return nil
}

// ─── pipeline shape ───────────────────────────────────────────────────────────

// pipelineIDs holds the IDs of all jobs created for one pipeline run.
type pipelineIDs struct {
	pipelineID uuid.UUID
	parentID   uuid.UUID // root node job ID
	childAID   uuid.UUID // child-A job ID (may be zero if not yet created)
	childBID   uuid.UUID // child-B job ID (may be zero if not yet created)
}

// ─── TestEXP01_GhostAdvancement ──────────────────────────────────────────────

// TestEXP01_GhostAdvancement is the EXP-01 research experiment.
//
// It submits N three-node DAG pipelines (root → child-A, child-B), forces
// the root node to fail mid-execution at a random time, then checks whether
// any child node began executing after the root was confirmed failed.
//
// Results are printed in a format ready to paste into RESEARCH.md Section 6.
func TestEXP01_GhostAdvancement(t *testing.T) {
	concurrency := expConcurrency()
	pipelineCount := expPipelineCount()

	t.Logf("=== EXP-01 Ghost Advancement ===")
	t.Logf("Concurrency  : %d workers", concurrency)
	t.Logf("Pipelines    : %d", pipelineCount)
	t.Logf("Chaos window : %v – %v per parent", chaosDelayMin, chaosDelayMax)

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelWarn, // suppress Info noise during bulk runs
	}))

	// ── 1. PostgreSQL ─────────────────────────────────────────────────────────
	pool, err := pgxpool.New(ctx, testDSN())
	if err != nil {
		t.Fatalf("postgres connect: %v", err)
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("postgres ping: %v\n  → run: docker compose up -d postgres", err)
	}
	st := pgstore.New(pool)

	// ── 2. Redis ──────────────────────────────────────────────────────────────
	rc := redis.NewClient(&redis.Options{Addr: testRedisAddr()})
	if err := rc.Ping(ctx).Err(); err != nil {
		t.Fatalf("redis ping: %v\n  → run: docker compose up -d redis", err)
	}
	defer rc.Close()

	workerID := fmt.Sprintf("exp01-worker-%d", time.Now().UnixNano())
	q, err := redisqueue.New(rc, nil, logger, workerID)
	if err != nil {
		t.Fatalf("redis queue init: %v", err)
	}
	defer q.Close()

	// ── 3. Scheduler + Advancer ───────────────────────────────────────────────
	advancer := pipeline.NewAdvancer(st, nil, logger)
	sched := scheduler.New(
		scheduler.Config{
			BatchSize:        50,
			ScheduleInterval: advancerTickInterval,
			OrphanInterval:   60 * time.Second,
		},
		pool, st, q, advancer,
		nil, nil, nil, // metrics, rateLimiter, queueAllocations — all disabled
		logger,
	)
	schedCtx, schedCancel := context.WithCancel(ctx)
	defer schedCancel()
	go func() { _ = sched.Run(schedCtx) }()

	// ── 4. Worker pool ────────────────────────────────────────────────────────
	// Register chaos_parent and chaos_child handlers.
	registry := worker.NewRegistry()
	registry.Register("chaos_parent", chaosParentHandler)
	registry.Register("chaos_child", chaosChildHandler)

	inlineExec := worker.NewInlineExecutor(registry, logger)
	workerPool := worker.NewPool(
		worker.WorkerConfig{
			WorkerID:          workerID,
			QueueNames:        []string{"orion:queue:default"},
			Concurrency:       concurrency,
			VisibilityTimeout: 60 * time.Second,
			HeartbeatInterval: 15 * time.Second,
			ShutdownTimeout:   10 * time.Second,
		},
		q, st,
		[]worker.Executor{inlineExec},
		nil, logger,
	)
	workerCtx, workerCancel := context.WithCancel(ctx)
	defer workerCancel()
	go func() { _ = workerPool.Start(workerCtx) }()

	// Give infra a moment to stabilise before submitting pipelines.
	time.Sleep(500 * time.Millisecond)

	// ── 5. Submit pipelines ───────────────────────────────────────────────────
	// Each pipeline: root (chaos_parent) → [child-A (chaos_child), child-B (chaos_child)]
	//
	// DAGSpec edges:
	//   root  → child-a
	//   root  → child-b
	//
	// We register a chaos signal for the root node's job BEFORE submitting,
	// but the root job ID is only known after CreatePipeline returns and the
	// advancer creates the root job on its first tick.
	// So we submit all pipelines first, then start the chaos injection loop.

	submitted := make([]pipelineIDs, 0, pipelineCount)

	for i := 0; i < pipelineCount; i++ {
		pName := fmt.Sprintf("exp01-pipeline-%d-%d", time.Now().UnixNano(), i)

		p := &domain.Pipeline{
			Name:   pName,
			Status: domain.PipelineStatusPending,
			DAGSpec: domain.DAGSpec{
				Nodes: []domain.DAGNode{
					{
						ID: "root",
						JobTemplate: domain.JobPayload{
							HandlerName: "chaos_parent",
						},
					},
					{
						ID: "child-a",
						JobTemplate: domain.JobPayload{
							HandlerName: "chaos_child",
						},
					},
					{
						ID: "child-b",
						JobTemplate: domain.JobPayload{
							HandlerName: "chaos_child",
						},
					},
				},
				Edges: []domain.DAGEdge{
					{Source: "root", Target: "child-a"},
					{Source: "root", Target: "child-b"},
				},
			},
		}

		created, err := st.CreatePipeline(ctx, p)
		if err != nil {
			t.Fatalf("CreatePipeline %d: %v", i, err)
		}

		submitted = append(submitted, pipelineIDs{pipelineID: created.ID})
	}

	t.Logf("submitted %d pipelines, waiting for advancer to create root jobs...", pipelineCount)

	// ── 6. Wait for root jobs to be created and register chaos signals ────────
	// The advancer creates the root job on the first tick after pipeline is pending.
	// We poll GetPipelineJobs until each pipeline has a root job, then register
	// the chaos signal for that job ID.

	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		allReady := true
		for i := range submitted {
			if submitted[i].parentID != uuid.Nil {
				continue // already found
			}
			pjobs, err := st.GetPipelineJobs(ctx, submitted[i].pipelineID)
			if err != nil {
				continue
			}
			for _, pj := range pjobs {
				if pj.NodeID == "root" {
					submitted[i].parentID = pj.JobID
					_ = registerChaosSignal(pj.JobID)
				}
			}
			if submitted[i].parentID == uuid.Nil {
				allReady = false
			}
		}
		if allReady {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}

	// Count how many got root jobs.
	readyCount := 0
	for _, s := range submitted {
		if s.parentID != uuid.Nil {
			readyCount++
		}
	}
	t.Logf("%d/%d pipelines have root jobs created", readyCount, pipelineCount)
	if readyCount == 0 {
		t.Fatal("no root jobs were created — is the scheduler running?")
	}

	// ── 7. Chaos injection ────────────────────────────────────────────────────
	// For each pipeline that has a root job, fire the chaos signal after a
	// random delay. This simulates the parent worker dying mid-execution.
	// The delay randomisation ensures failures don't all land on the same
	// scheduler tick (which would be artificially easy to handle).

	var injected atomic.Int64
	var wg sync.WaitGroup

	for _, s := range submitted {
		if s.parentID == uuid.Nil {
			continue
		}
		wg.Add(1)
		parentID := s.parentID // capture for goroutine

		go func() {
			defer wg.Done()
			// Random delay between chaosDelayMin and chaosDelayMax.
			jitter := chaosDelayMin + time.Duration(
				float64(chaosDelayMax-chaosDelayMin)*
					float64(time.Now().UnixNano()%1000)/1000.0,
			)
			select {
			case <-time.After(jitter):
				fireChaosSignal(parentID)
				injected.Add(1)
			case <-ctx.Done():
			}
		}()
	}

	// Wait for all chaos signals to fire.
	wg.Wait()
	t.Logf("chaos injected on %d parent jobs", injected.Load())

	// ── 8. Wait for pipelines to reach terminal state ─────────────────────────
	// Give the system time to process failures and attempt cascade-cancel.
	// We wait until all submitted pipelines are in a terminal state (failed,
	// completed, or cancelled), or the deadline passes.

	t.Log("waiting for all pipelines to reach terminal state...")
	terminalDeadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(terminalDeadline) {
		terminalCount := 0
		for _, s := range submitted {
			p, err := st.GetPipeline(ctx, s.pipelineID)
			if err != nil {
				continue
			}
			switch p.Status {
			case domain.PipelineStatusFailed,
				domain.PipelineStatusCompleted,
				domain.PipelineStatusCancelled:
				terminalCount++
			}
		}
		if terminalCount >= readyCount {
			t.Logf("all %d pipelines reached terminal state", terminalCount)
			break
		}
		time.Sleep(500 * time.Millisecond)
	}

	// ── 9. Ghost Advancement detection ───────────────────────────────────────
	// For each pipeline, check:
	//   1. When did the parent job reach failed/dead? (parent_failed_at)
	//   2. Did any child job have an execution that started AFTER parent_failed_at?
	//
	// A child execution starting after parent_failed_at is a confirmed Ghost
	// Advancement: the child worker picked up the job after the parent was
	// already in a failure state.

	type gaEvent struct {
		pipelineID    uuid.UUID
		parentJobID   uuid.UUID
		childJobID    uuid.UUID
		childNodeID   string
		parentFailedAt time.Time
		childStartedAt time.Time
		delta         time.Duration
	}

	var gaEvents []gaEvent
	var pipelinesChecked int

	for _, s := range submitted {
		if s.parentID == uuid.Nil {
			continue
		}
		pipelinesChecked++

		// Get parent job to find when it failed.
		parentJob, err := st.GetJob(ctx, s.parentID)
		if err != nil {
			continue
		}

		// Parent must have failed for this to be a valid check.
		if parentJob.Status != domain.JobStatusFailed &&
			parentJob.Status != domain.JobStatusDead {
			continue
		}

		// Use UpdatedAt as the failure timestamp (set when status transitions).
		parentFailedAt := parentJob.UpdatedAt

		// Get all pipeline jobs to find child job IDs.
		pjobs, err := st.GetPipelineJobs(ctx, s.pipelineID)
		if err != nil {
			continue
		}

		for _, pj := range pjobs {
			if pj.NodeID == "root" {
				continue // skip parent
			}

			// Get execution records for this child job.
			execs, err := st.GetExecutions(ctx, pj.JobID)
			if err != nil || len(execs) == 0 {
				continue
			}

			for _, exec := range execs {
				if exec.StartedAt == nil {
					continue
				}
				// Ghost Advancement: child started AFTER parent failed.
				if exec.StartedAt.After(parentFailedAt) {
					gaEvents = append(gaEvents, gaEvent{
						pipelineID:    s.pipelineID,
						parentJobID:   s.parentID,
						childJobID:    pj.JobID,
						childNodeID:   pj.NodeID,
						parentFailedAt: parentFailedAt,
						childStartedAt: *exec.StartedAt,
						delta:         exec.StartedAt.Sub(parentFailedAt),
					})
				}
			}
		}
	}

	// ── 10. Results reporter ──────────────────────────────────────────────────

	gaCount := len(gaEvents)
	gaRate := 0.0
	if pipelinesChecked > 0 {
		gaRate = float64(gaCount) / float64(pipelinesChecked) * 100.0
	}

	fmt.Println()
	fmt.Println("╔══════════════════════════════════════════════════════════╗")
	fmt.Println("║           EXP-01: Ghost Advancement Results              ║")
	fmt.Println("╠══════════════════════════════════════════════════════════╣")
	fmt.Printf("║  Concurrency (workers)  : %-30d║\n", concurrency)
	fmt.Printf("║  Pipelines submitted    : %-30d║\n", pipelineCount)
	fmt.Printf("║  Pipelines checked      : %-30d║\n", pipelinesChecked)
	fmt.Printf("║  Chaos injections fired : %-30d║\n", injected.Load())
	fmt.Printf("║  Ghost Advancement events : %-28d║\n", gaCount)
	fmt.Printf("║  Ghost Advancement rate   : %-27s║\n", fmt.Sprintf("%.2f%%", gaRate))
	fmt.Println("╠══════════════════════════════════════════════════════════╣")
	fmt.Println("║  RESEARCH.md paste-in:                                   ║")
	fmt.Printf("║  | GA (concurrency=%2d) | %4d | %.2f%% | EXP-01        |  ║\n",
		concurrency, gaCount, gaRate)
	fmt.Println("╚══════════════════════════════════════════════════════════╝")
	fmt.Println()

	if gaCount > 0 {
		fmt.Println("Ghost Advancement event details:")
		fmt.Println("─────────────────────────────────────────────────────────")
		for i, ev := range gaEvents {
			if i >= 10 {
				fmt.Printf("  ... and %d more events\n", gaCount-10)
				break
			}
			fmt.Printf("  Pipeline : %s\n", ev.pipelineID)
			fmt.Printf("  Node     : %s (job %s)\n", ev.childNodeID, ev.childJobID)
			fmt.Printf("  Parent failed at : %s\n", ev.parentFailedAt.Format(time.RFC3339Nano))
			fmt.Printf("  Child started at : %s\n", ev.childStartedAt.Format(time.RFC3339Nano))
			fmt.Printf("  Delta    : %v (child started this long AFTER parent failed)\n", ev.delta)
			fmt.Println()
		}
	}

	// Log for go test -v output.
	t.Logf("RESULT: %d Ghost Advancement events out of %d pipelines (%.2f%%)",
		gaCount, pipelinesChecked, gaRate)

	// The test does NOT fail on GA events — this experiment MEASURES the rate,
	// not asserts it is zero. The fix experiment (EXP-04) asserts zero.
	// If you want a hard assertion, set EXP01_ASSERT_ZERO=1.
	if os.Getenv("EXP01_ASSERT_ZERO") == "1" && gaCount > 0 {
		t.Errorf("EXP01_ASSERT_ZERO=1 but detected %d Ghost Advancement events", gaCount)
	}
}
