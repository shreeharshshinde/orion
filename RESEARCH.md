# Orion: Research Document

> **Purpose:** This document defines Orion's research contribution, grounds every claim in the actual codebase, and structures the work as a master's research proposal targeting Japanese university labs in distributed systems and transaction processing.

---

## 1. Research Problem

### 1.1 Context

Modern ML training pipelines are expressed as DAGs. A pipeline like:

```
preprocess → train → evaluate → deploy
```

requires an orchestrator to advance nodes topologically: when `preprocess` completes, the orchestrator detects this, creates the `train` job, and dispatches it. This advancement loop runs asynchronously — it fires every scheduler tick (2 seconds in Orion).

The asynchronous design creates a **correctness window**: between the tick that evaluates which nodes are eligible to run and the tick that processes a node failure, a downstream node can be dispatched against an upstream artifact that does not exist.

### 1.2 The Ghost Advancement Race

In `internal/pipeline/advancement.go`, `advanceOne()` executes this sequence every 2 seconds per pipeline:

```
Step 1: Load all pipeline_jobs → build completed{} and createdNodes{}
Step 2: Check for any node with status = dead → if found, cascade-cancel downstream
Step 3: Call ReadyNodes(completed) → returns nodes whose all parents are in completed{}
Step 4: For each ready node not in createdNodes → CreateJob + Enqueue
```

The race condition lives between Step 2 and Step 4. Consider this interleaving across two scheduler ticks:

```
Tick T:
  advanceOne evaluates N_parent.status = running
  ReadyNodes() returns N_child as eligible  (all parents appear running)
  CreateJob(N_child) succeeds → N_child.status = queued
  Worker picks up N_child → N_child.status = running

Between T and T+1:
  N_parent's worker crashes
  Worker transitions N_parent: running → failed
  Scheduler's orphan sweeper eventually transitions: failed → dead

Tick T+1:
  advanceOne sees N_parent.status = dead
  Calls createCancelledDownstreamJobs(N_parent)
  But N_child is already running — cascade-cancel finds it in createdNodes, skips it
  N_child executes against N_parent's incomplete or absent output artifact
```

This is **Ghost Advancement**: N_child executes despite N_parent never completing successfully.

### 1.3 Why CAS Does Not Protect Against This

The existing CAS guard (`UPDATE jobs SET status=X WHERE status=Y`) protects against *concurrent claims on the same job*. It does not protect against the advancement eligibility check and the failure detection check being evaluated in separate reads without a shared transaction.

The root cause in code: `advanceOne()` reads `pipelineJobs` once at Step 1. This snapshot may be stale relative to N_parent's true status at the moment Step 4 dispatches N_child. No transaction wraps Steps 1–4.

### 1.4 Why This Is Silent in ML Pipelines

In data pipelines, a downstream node reading missing upstream output will typically fail with an I/O error — visible to the orchestrator. In ML pipelines, the downstream node often reads from a *partially written* artifact (a checkpoint directory, a feature store partition) and trains successfully on garbage data. The orchestrator logs `completed`. The error is invisible at the orchestration layer.

### 1.5 Research Questions

**Primary:**
> Under what concurrency and failure conditions does asynchronous DAG advancement produce Ghost Advancement, and what is the minimum transactional boundary needed to eliminate it?

**Secondary:**
> Does the dual-layer protection model (session advisory lock + per-job CAS) provide sufficient double-dispatch prevention during leader failover, and what is the measurable availability cost of that protection?

> What is the relationship between the buffered `jobCh` channel capacity and end-to-end dispatch latency under varying worker execution time distributions?

---

## 2. Literature Gap

| System | DAG Advancement Mechanism | Ghost Advancement Addressed? |
|:---|:---|:---|
| Apache Airflow | Scheduler loop, row-level DB locks per task instance | No formal definition or measurement |
| Argo Workflows | Kubernetes CRD reconciliation loop | Delegated to K8s etcd; no analysis |
| Temporal / Cadence | Append-only event sourcing (eliminates race by design) | N/A — different architecture entirely |
| Kubeflow Pipelines | Built on Argo; inherits its properties | No |
| Google Omega (EuroSys 2013) | Shared-state optimistic concurrency for *resource* scheduling | Addresses resource contention, not DAG topological correctness |

**The gap:** No existing work formally defines Ghost Advancement as a failure class, provides a methodology to measure it, or quantifies the tradeoff between elimination cost (serializable transaction overhead) and occurrence rate under load. Temporal eliminates it by design but at the cost of a fundamentally different architectural model (event sourcing) that is not applicable to Kubernetes-native batch job orchestration.

---

## 3. System Architecture

Orion provides the testbed. Its architecture is intentionally observable — every state transition emits an OpenTelemetry span, every metric is exposed to Prometheus, and the failure modes are reproducible through controlled chaos injection.

```
Client (HTTP/gRPC)
      │
      ▼
  API Server  ──────────────────────► PostgreSQL (source of truth)
      │                                     ▲
      │                               ┌─────┴──────┐
      │                           Scheduler    Pipeline
      │                           (leader)     Advancer
      │                               │
      │                               ▼
      │                         Redis Streams
      │                               │
      └──────────────────────────► Worker Pool
                                       │
                              ┌────────┴────────┐
                        InlineExecutor    KubernetesExecutor
```

### 3.1 Leader Election

**File:** `internal/scheduler/scheduler.go` — `tryAcquireLeaderLock()`

```go
conn, err := s.db.Acquire(ctx)  // dedicated connection — not pool-rotated
conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", 7331001).Scan(&held)
```

The advisory lock is session-scoped. Using a *dedicated* connection (not a pooled one) is critical: `pgxpool` can silently close idle connections, which would release the lock. By acquiring a `pgxpool.Conn` and holding it for the entire leadership tenure, the lock survives until the process crashes or `conn.Release()` is called.

**Key property:** At most one scheduler dispatches at any time. But correctness does not depend on this — if two schedulers dispatch simultaneously, the CAS inner layer still prevents double-dispatch.

### 3.2 Per-Job CAS State Transitions

**File:** `internal/store/postgres/` — all state transitions

```sql
UPDATE jobs
SET    status = $new_status
WHERE  id = $1
AND    status = $expected_status
RETURNING id
```

If `RETURNING id` returns zero rows → `ErrStateConflict` → caller skips this job. This is the inner correctness layer. It is mathematically robust: PostgreSQL guarantees the `WHERE` check and the `SET` are atomic within a single statement.

**8-state machine:**

```
queued → scheduled → running → completed
                             → failed → retrying → queued
                                      → dead
                  → cancelled
```

### 3.3 DAG Advancement — Where Ghost Advancement Lives

**File:** `internal/pipeline/advancement.go` — `advanceOne()`

The function executes these steps in a single call, without a wrapping transaction:

1. `store.GetPipelineJobs(ctx, p.ID)` — snapshot of all node statuses
2. Iterate snapshot: if any node is `dead` → `createCancelledDownstreamJobs()` → return
3. `p.DAGSpec.ReadyNodes(completed)` — pure function on snapshot
4. For each ready node not yet created: `store.CreateJob()` + `store.AddPipelineJob()`

Steps 1 and 4 are separated by arbitrary Go execution time and multiple DB round-trips. There is no transaction holding a consistent view across them.

**`ReadyNodes()` in `internal/domain/pipeline.go`:**

```go
func (d *DAGSpec) ReadyNodes(completed map[string]bool) []string {
    deps := make(map[string][]string)
    for _, edge := range d.Edges {
        deps[edge.Target] = append(deps[edge.Target], edge.Source)
    }
    var ready []string
    for _, node := range d.Nodes {
        if completed[node.ID] { continue }
        allDepsComplete := true
        for _, dep := range deps[node.ID] {
            if !completed[dep] { allDepsComplete = false; break }
        }
        if allDepsComplete { ready = append(ready, node.ID) }
    }
    return ready
}
```

This is a pure function on `completed{}` — which was built from the stale snapshot at Step 1. If a parent failed *after* the snapshot was taken, it still appears in `completed{}` as `running`, and `ReadyNodes()` returns its children as eligible.

### 3.4 Buffered Channel Backpressure

**File:** `internal/worker/pool.go`

```go
jobCh := make(chan *jobTask, cfg.Concurrency)  // capacity = N workers
```

When all N workers are busy, `jobCh` is full. The dequeue goroutine's `case jobCh <- task:` blocks. The blocking goroutine stops calling `XREADGROUP` — Redis messages stay in the stream. This is the backpressure mechanism: no job is prefetched beyond what can be immediately picked up by a free worker.

**Open research question:** The optimal channel capacity is not necessarily `N`. If worker execution time has high variance (e.g., some jobs take 1s, others 10 minutes), a larger buffer could reduce worker idle time between jobs. What is the formula for optimal capacity given an execution time distribution?

---

## 4. Failure Mode Taxonomy

| Failure Mode | Code Location | Root Cause | ML-Specific Consequence |
|:---|:---|:---|:---|
| **Double-Dispatch (DD)** | `scheduler.go` → `store.TransitionJobState` | Two schedulers claim the same `queued` job before CAS fires | Duplicate GPU allocation, corrupted model checkpoint |
| **Orphaned State (OS)** | `scheduler.go` → `reclaimOrphanedJobs()` | Worker crashes after XREADGROUP ack but before job completion | Pipeline stalls indefinitely; no retry fires |
| **Priority Inversion (PI)** | `scheduler/fairqueue.go` → `ComputeAllocations()` | Redis Streams polling latency at saturation causes cross-queue non-determinism | Critical training jobs wait behind batch preprocessing |
| **Ghost Advancement (GA)** | `pipeline/advancement.go` → `advanceOne()` | Eligibility evaluation (Step 3) and failure detection (Step 2) read the same stale snapshot; no transaction boundary | Downstream node trains on absent or partial upstream artifact; orchestrator logs `completed` |

---

## 5. Experiments

### EXP-01 — Ghost Advancement Rate vs. Worker Concurrency

**Question:** How does Ghost Advancement rate scale with worker concurrency?

**Test harness:** `tests/e2e/load/ghost_advancement_test.go`

**Pipeline shape:** root (chaos_parent) → [child-A, child-B] (chaos_child)
Each root node blocks mid-execution until a chaos signal fires, then returns an error.
Children complete immediately if reached.

**Chaos injection mechanism:**
- A `chaos_parent` inline handler blocks on a per-job signal channel
- A chaos goroutine fires the signal after a random delay (50–300ms)
- The handler returns an error, triggering the `running → failed` transition
- The delay is randomised so failures land across different scheduler ticks

**Detection condition (exact):**
```
Ghost Advancement confirmed when:
  child_execution.started_at > parent_job.updated_at
  AND parent_job.status IN (failed, dead)
  AND child_execution.started_at IS NOT NULL
```
`parent_job.updated_at` is set atomically by PostgreSQL when the status transitions to `failed`. Any child execution starting after this timestamp means the child worker picked up the job *after* the parent was already in a failure state — the cascade-cancel arrived too late.

**Run command:**
```bash
# Single concurrency level:
EXP01_CONCURRENCY=5 go test -tags=integration -v -timeout=300s \
    ./tests/e2e/load/ -run TestEXP01_GhostAdvancement

# Full research sweep (all four levels):
for c in 1 5 10 20; do
    EXP01_CONCURRENCY=$c EXP01_PIPELINES=100 \
    go test -tags=integration -v -timeout=300s \
        ./tests/e2e/load/ -run TestEXP01_GhostAdvancement
done
```

**Expected:** GA rate increases with concurrency. Higher concurrency shrinks the window between eligibility evaluation and cascade-cancel propagation, making the race more likely.

**Results:**

| Concurrency | Pipelines | GA Events | GA Rate |
|---:|---:|---:|---:|
| 1  | 100 | `[ TBD ]` | `[ TBD ]` |
| 5  | 100 | `[ TBD ]` | `[ TBD ]` |
| 10 | 100 | `[ TBD ]` | `[ TBD ]` |
| 20 | 100 | `[ TBD ]` | `[ TBD ]` |

---

### EXP-02 — Leader Failover and Double-Dispatch Prevention

**Question:** Does CAS alone prevent double-dispatch when advisory lock failover creates a split-brain window?

**Setup:**
- Run 2 scheduler replicas
- Use `tc netem` to partition the primary scheduler's network connection every 30 seconds
- Process 10,000 independent jobs during 10 partition events
- Detection: double-dispatch = any `job_id` with 2+ rows in `job_executions` where both rows have `status = running`

**Expected:**
- Double-Dispatch count: 0 (CAS inner layer prevents it regardless of advisory lock state)
- Dispatch latency spike during failover: measurable (~1–2s while standby acquires lock)

**Result:** `[ RUN EXPERIMENT — fill in real numbers ]`

---

### EXP-03 — Orphan Reclamation Under Worker Chaos

**Question:** What fraction of orphaned jobs are not reclaimed within the configured sweep window?

**Setup:**
- Run 10,000 jobs across 10 workers
- `SIGKILL` 20% of workers at random points mid-execution
- Orphan timeout: `workerHeartbeatTTL * 2 = 90s`
- Measure: jobs still in `running` state at `t = 180s` after last worker heartbeat

**Expected:** Near-zero unreclaimed orphans. Any residual represents cases where the heartbeat TTL interaction with PEL reclaim timing produced an edge case.

**Result:** `[ RUN EXPERIMENT — fill in real numbers ]`

---

### EXP-04 — Ghost Advancement Elimination via DAG-Level Locking

**Question:** What is the latency cost of wrapping DAG advancement in a serializable transaction?

**Fix to implement in `internal/pipeline/advancement.go`:**

Wrap Steps 1–4 of `advanceOne()` in a single serializable transaction:

```go
tx, err := s.store.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
// Step 1: GetPipelineJobs within tx
// Step 2: failure detection within tx
// Step 3: ReadyNodes on consistent snapshot
// Step 4: CreateJob + AddPipelineJob within tx
tx.Commit()
```

Under `SERIALIZABLE` isolation, PostgreSQL detects phantom reads and aborts the transaction if the snapshot is inconsistent. The advancer retries on next tick.

**Setup:**
- Apply fix to `advancement.go`
- Re-run EXP-01 at all four concurrency levels with fix applied
- Measure: Ghost Advancement count (expected: 0) and `advanceOne()` p50/p99 latency (expected: higher than baseline)

**Expected tradeoff:** Ghost Advancement eliminated at the cost of ~5–20ms additional latency per pipeline per tick (serializable snapshot overhead + potential retry on conflict).

**Result:** `[ RUN EXPERIMENT — fill in real numbers ]`

---

## 6. Failure Mode Summary

| Failure Mode | Count | Rate | Status |
|:---|---:|---:|:---|
| **Double-Dispatch (DD)** | `[ TBD ]` | `[ TBD ]` | Pending EXP-02 |
| **Orphaned State (OS)** | `[ TBD ]` | `[ TBD ]` | Pending EXP-03 |
| **Priority Inversion (PI)** | `[ TBD ]` | `[ TBD ]` | Pending EXP-01 side data |
| **Ghost Advancement (GA) — baseline** | `[ TBD ]` | `[ TBD ]` | Pending EXP-01 |
| **Ghost Advancement (GA) — with fix** | `[ TBD ]` | `[ TBD ]` | Pending EXP-04 |

---

## 7. Research Proposal (For University Applications)

### Title
Empirical Characterization and Elimination of Ghost Advancement in Asynchronous DAG Workflow Engines for Kubernetes-Native ML Orchestration

### Problem Statement
Distributed ML orchestrators advance DAG pipelines asynchronously: a scheduler loop evaluates node eligibility and dispatches ready nodes without holding a transaction across the evaluation and dispatch steps. When a parent node fails concurrently, a downstream node can be dispatched against an absent or partial upstream artifact — a failure we formally define as Ghost Advancement. This failure mode is uncharacterized in the literature, produces silent data corruption in ML workloads, and has no existing measurement methodology.

### Contributions
1. **Formal definition** of Ghost Advancement as a happens-before violation in asynchronous DAG advancement
2. **Empirical measurement** of its occurrence rate under varying concurrency and failure injection conditions using Orion as a reproducible testbed
3. **Implementation and evaluation** of a fix (DAG-level serializable transaction in `advancement.go`) with quantified latency tradeoff across concurrency levels

### Methodology
Systems implementation + controlled chaos experiments (network partition, SIGKILL) + formal analysis of the race as a snapshot isolation violation

### Why This Is Timely
Kubernetes-native ML orchestration is the dominant deployment model for large-scale training. Airflow, Argo, and Kubeflow are all used in production at scale. None has formally addressed this failure class. The fix has a known and measurable cost, making the tradeoff analysis immediately useful to practitioners and system designers.

### Target Lab Types
- Distributed systems / transaction processing (Tokyo, Keio, Tokyo Tech, NAIST)
- Systems software / cloud-native infrastructure (Waseda, Tohoku, Osaka)
- Formal methods / concurrent systems (JAIST)

---

## 8. Experiment Checklist (Complete Before Applying)

- [ ] Run EXP-01 at concurrency = 1, 5, 10, 20 — record raw Ghost Advancement counts
- [ ] Run EXP-02 with 2 schedulers under 10 partition events — record DD count and failover latency
- [ ] Run EXP-03 with 20% SIGKILL injection — record unreclaimed orphan count at t=180s
- [ ] Implement serializable transaction in `internal/pipeline/advancement.go`
- [ ] Run EXP-04 — record GA count and `advanceOne()` p50/p99 latency before and after fix
- [ ] Export OTel traces from all experiments to Jaeger; screenshot key race traces
- [ ] Fill in Section 6 with real numbers
- [ ] Add raw data path to Section 9

---

## 9. Repository Map

| Path | Research Role |
|:---|:---|
| `internal/pipeline/advancement.go` | **Source of Ghost Advancement** — `advanceOne()` Steps 1–4 lack a transaction boundary |
| `internal/pipeline/advancement_test.go` | Unit tests for advancement logic; extend for race condition simulation |
| `internal/scheduler/scheduler.go` | Leader election (`tryAcquireLeaderLock`) + dispatch loop |
| `internal/scheduler/fairqueue.go` | Weighted fair queue — Priority Inversion analysis |
| `internal/scheduler/ratelimiter.go` | Per-queue token bucket |
| `internal/worker/pool.go` | Buffered `jobCh` backpressure boundary |
| `internal/store/postgres/` | CAS state transitions — Double-Dispatch prevention |
| `internal/domain/pipeline.go` | `ReadyNodes()` — pure eligibility function on stale snapshot |
| `internal/domain/job.go` | 8-state machine + `ValidTransitions` |
| `tests/e2e/job_lifecycle_test.go` | Existing e2e lifecycle tests |
| `tests/e2e/load/` | `[ CREATE: load + chaos test harness for EXP-01 through EXP-04 ]` |
| `docs/adr/ADR-003-cas-state-transitions.md` | CAS design rationale |
| `docs/adr/ADR-004-buffered-jobch-backpressure.md` | Backpressure channel design |
| `docs/adr/ADR-010-weighted-fair-scheduling.md` | Weighted fair queue design |
