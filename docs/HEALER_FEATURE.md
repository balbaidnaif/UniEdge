# Feature: Crash Healer

> **Read this first.** This spec assumes the codebase shape described in `IMPLEMENTAION.md` (note: that filename is misspelled in the repo). Where this spec and that document conflict, *that document wins* — it describes the source code as it actually exists. Stop and ask before deviating.

## 1. Goal

Add automatic restart of crashed unikernel instances. When the daemon's monitor goroutine detects that a QEMU process has exited and `agent.handleExit` has flipped the instance row to `crashed`, the agent should — if and only if the function opts in via a `RestartPolicy` field — wait a bounded backoff and then redeploy a fresh instance of the same function.

## 2. Non-Goals

The following are explicitly out of scope. Do not implement them.

- **Healing `unhealthy` instances.** Only `crashed` instances are restarted. Unhealthy is a separate, harder feature.
- **Restarting on the same host port.** The healer always allocates a fresh port via `portalloc.Allocate`. Do not preserve the old port.
- **Cross-device migration, replication, autoscaling.** Single-host only.
- **Persisting in-flight backoff timers across daemon restarts.** Pending `time.AfterFunc` callbacks die with the daemon. The next `run` will re-detect any still-crashed rows during reconciliation and trigger fresh healer cycles. That is acceptable.
- **CLI changes.** No new subcommand, no new flag. Healing is daemon-only.
- **Touching `cmd/agent/main.go` more than necessary.** The minimal wiring is described in §4.5. Do not rearrange `run` or `newAgent` beyond that.
- **Auto-creating a `RestartPolicy` for legacy configs.** A function whose JSON has no `restart_policy` field gets `RestartPolicy{}` (zero-value, Enabled=false) and is not healed. Behavior must remain byte-identical for those functions.

## 3. Existing Codebase Shape (read carefully)

These facts about the current code constrain the design. They are taken from `IMPLEMENTAION.md` and must be verified against source before coding.

1. **`agent` is a struct in `cmd/agent/main.go`** with exactly four fields: `store, ports, cache, vmm`. The daemon's monitor and health checkers are constructed as **local variables inside the `run` block**, not as fields on the struct.
2. **`deploy(...)` is a free function in `cmd/agent/main.go`**, not a method on `agent`. It reads a JSON file, unmarshals into `FunctionConfig`, validates, and prints to stdout. The healer cannot call `deploy()` directly — see §4.1.
3. **`newAgent()` is shared by every CLI subcommand and by `run`.** It does not know whether it's running in CLI or daemon mode. That distinction lives in the calling subcommand only.
4. **`agent.handleExit(instanceID, pid)` and `agent.handleUnhealthy(instanceID)` already exist** as methods on the agent. They are wired into `monitor.New(...)` and `health.New(...)` in the `run` block. The healer hooks into the existing `handleExit`.
5. **`config.Instance` already has a `RestartCount int` field** (declared but never written anywhere). Reuse it.
6. **`config.FunctionConfig` has an unused `Scaling ScalingPolicy` field** that is unmarshalled from JSON but never read. Adding `RestartPolicy` follows the same pattern — additive, omitempty, fully backward-compatible.
7. **`store.GetFunction(id)` returns `store.ErrNotFound`** when the key is absent. Match it with `errors.Is`.
8. **The agent's module path is whatever `go.mod` declares.** Discover it before writing imports — do not hardcode a placeholder.

## 4. Design

The healer is a small package that turns a "crash detected" event into a "redeploy" call. Because `deploy()` is a free function tied to CLI plumbing, **the only correct design is to extract a reusable in-process redeploy primitive on `agent` and have both the CLI `deploy()` and the healer call it.**

### 4.1 Required refactor: extract `agent.spawn`

In `cmd/agent/main.go`, refactor `deploy()` so its core orchestration becomes a method on `*agent`:

```go
// New method on *agent. Contains everything that today lives between
// "validate config" and "PutInstance + stdout" in the existing deploy() —
// minus the JSON file read, validation, and stdout print, which stay
// in deploy().
func (a *agent) spawn(fc config.FunctionConfig) (config.Instance, error) {
    // 1. cache.Has
    // 2. generateInstanceID
    // 3. ports.Allocate
    // 4. store.PutFunction
    // 5. cgroup.Create + open FD
    // 6. vmm.Boot (with CgroupFD)
    // 7. waitForHTTP
    // 8. populate inst.Status="running", PID, CgroupPath; store.PutInstance
    // 9. on any failure between 5 and 8: vmm.Shutdown (best-effort),
    //    removeCgroupBestEffort, ports.Release; return error.
    //    DO NOT persist the instance row on failure.
    return inst, nil
}
```

The existing `deploy()` becomes:

```go
func deploy(a *agent, configPath string) error {
    fc, err := readAndValidateConfig(configPath)  // file read + validation, unchanged
    if err != nil { return err }
    inst, err := a.spawn(fc)
    if err != nil { return err }
    fmt.Printf("deployed %s\tpid=%d\tport=%d\n", inst.InstanceID, inst.PID, inst.HostPort)
    return nil
}
```

**Behavioral invariant:** running `deploy --config X.json` before and after this refactor must produce **byte-identical** stdout, stderr, BoltDB rows, and exit codes. This is a pure mechanical extraction. If you find yourself changing semantics, stop.

### 4.2 New: `internal/healer/healer.go`

```go
package healer

import (
    "context"
    "errors"
    "log"
    "sync"
    "time"

    "<module-path>/internal/config"
    "<module-path>/internal/store"
)

// Spawner is the subset of *agent the healer calls. Defined as an interface
// so the healer is unit-testable without booting QEMU.
type Spawner interface {
    Spawn(fc config.FunctionConfig) (config.Instance, error)
}

type Healer struct {
    spawner  Spawner
    store    *store.Store
    ctx      context.Context

    mu       sync.Mutex
    timers   map[string]*time.Timer  // functionID -> pending redeploy timer
}

func New(ctx context.Context, sp Spawner, st *store.Store) *Healer {
    return &Healer{
        spawner: sp,
        store:   st,
        ctx:     ctx,
        timers:  map[string]*time.Timer{},
    }
}

// OnCrash is invoked from agent.handleExit AFTER the row has been persisted
// as "crashed" and the port released.
func (h *Healer) OnCrash(functionID string, previousRestarts int) {
    fc, err := h.store.GetFunction(functionID)
    if err != nil {
        // Function deleted concurrently with the crash; nothing to do.
        return
    }
    if !fc.RestartPolicy.Enabled {
        return
    }

    attempt := previousRestarts  // 0-based: this is the (previousRestarts+1)-th attempt
    max := fc.RestartPolicy.MaxAttemptsOrDefault()
    if attempt >= max {
        log.Printf("healer: function=%s exceeded max attempts (%d), giving up", functionID, max)
        return
    }

    delay := fc.RestartPolicy.Backoff(attempt)
    log.Printf("healer: function=%s attempt=%d/%d backoff=%s",
        functionID, attempt+1, max, delay)

    h.mu.Lock()
    // Cancel any prior pending redeploy for the same function (keeps invariant
    // that there is at most one pending redeploy per function).
    if old, ok := h.timers[functionID]; ok {
        old.Stop()
    }
    timer := time.AfterFunc(delay, func() { h.fire(functionID, attempt) })
    h.timers[functionID] = timer
    h.mu.Unlock()
}

// Stop cancels every pending redeploy. Call from daemon shutdown.
func (h *Healer) Stop() {
    h.mu.Lock()
    defer h.mu.Unlock()
    for _, t := range h.timers {
        t.Stop()
    }
    h.timers = map[string]*time.Timer{}
}

func (h *Healer) fire(functionID string, attempt int) {
    // Drop our entry from the timers map first.
    h.mu.Lock()
    delete(h.timers, functionID)
    h.mu.Unlock()

    // Daemon shutting down? Bail.
    if h.ctx.Err() != nil {
        return
    }

    // Function torn down during backoff? Bail.
    fc, err := h.store.GetFunction(functionID)
    if err != nil {
        if errors.Is(err, store.ErrNotFound) {
            // Teardown won the race. Silent.
            return
        }
        log.Printf("healer: function=%s lookup failed: %v", functionID, err)
        return
    }

    // Spawn. This is the same path CLI deploy uses, so all existing
    // failure modes (cache miss, port exhaustion, readiness timeout, ...)
    // surface here as errors.
    inst, err := h.spawner.Spawn(fc)
    if err != nil {
        log.Printf("healer: function=%s redeploy failed: %v", functionID, err)
        // Carry the attempt counter forward by re-firing OnCrash with
        // the incremented count. This preserves the "failed redeploys
        // count toward the budget" rule.
        h.OnCrash(functionID, attempt+1)
        return
    }

    // Successful redeploy: stamp the new instance with the carried-forward
    // RestartCount so we know how many tries it took.
    inst.RestartCount = attempt + 1
    if err := h.store.PutInstance(inst); err != nil {
        log.Printf("healer: function=%s could not update RestartCount: %v", functionID, err)
        // Non-fatal — the instance is running.
    }
    log.Printf("healer: function=%s redeployed instance=%s (attempt %d)",
        functionID, inst.InstanceID, attempt+1)
}
```

Two design choices worth a code comment:

1. **Attempt count is carried in `Instance.RestartCount`, not in a healer-internal map.** When a healed instance later crashes, `handleExit` reads the dying row's `RestartCount` and passes it to `OnCrash` as `previousRestarts`. This survives daemon restarts (the count is on disk) without needing any new persistence schema.
2. **A successful spawn does NOT reset the count.** If a function has crashed 3 times, and the 4th attempt succeeds, that instance carries `RestartCount=4`. If it then crashes again, the next healer cycle sees `previousRestarts=4` and correctly proceeds to the 5th-attempt backoff. This is a deliberate departure from the earlier draft of this spec — resetting on success would mask a flaky function.

### 4.3 New: `RestartPolicy` on `FunctionConfig`

Add to `internal/config/config.go` (same file, alongside `ScalingPolicy`):

```go
type RestartPolicy struct {
    Enabled     bool  `json:"enabled"`
    MaxAttempts int   `json:"max_attempts,omitempty"`
    BackoffSec  []int `json:"backoff_sec,omitempty"`
}

const DefaultMaxAttempts = 5

var DefaultBackoffSec = []int{1, 2, 5, 10, 30}

func (p RestartPolicy) MaxAttemptsOrDefault() int {
    if p.MaxAttempts <= 0 {
        return DefaultMaxAttempts
    }
    return p.MaxAttempts
}

func (p RestartPolicy) Backoff(attempt int) time.Duration {
    seq := p.BackoffSec
    if len(seq) == 0 {
        seq = DefaultBackoffSec
    }
    if attempt < 0 {
        attempt = 0
    }
    if attempt >= len(seq) {
        attempt = len(seq) - 1
    }
    return time.Duration(seq[attempt]) * time.Second
}
```

Modify `FunctionConfig` to embed it (additive, follows the `Scaling` precedent):

```go
type FunctionConfig struct {
    FunctionID    string         `json:"function_id"`
    Image         string         `json:"image"`
    MemoryMB      int            `json:"memory_mb"`
    CPUShares     int            `json:"cpu_shares"`
    Health        HealthConfig   `json:"health"`
    Scaling       ScalingPolicy  `json:"scaling"`
    RestartPolicy RestartPolicy  `json:"restart_policy,omitempty"`  // NEW
}
```

`internal/config` currently has no test file. Add `restart_test.go` with cases for `MaxAttemptsOrDefault` and `Backoff` (defaults, custom sequence, out-of-range attempt, empty slice).

### 4.4 Expose `Spawn` on `*agent`

After §4.1's refactor, expose the lowercase method as a capitalized one *only if needed* by your import structure. If the healer lives in `internal/healer` and the agent lives in `cmd/agent`, the healer cannot import the agent (Go forbids importing `main`). Two options:

- **Preferred:** define the `Spawner` interface in `internal/healer` (as shown in §4.2). The agent does not need to expose anything publicly — it satisfies the interface implicitly because Go interface satisfaction is structural.
- The agent must still have a method named `Spawn(fc config.FunctionConfig) (config.Instance, error)` that forwards to its lowercase `spawn`. Or just rename `spawn` → `Spawn`. Either is fine.

### 4.5 Wire the healer into the daemon — minimal surgery

In `cmd/agent/main.go`'s `run` block, after the existing `monitor.New(...)` and `health.New(...)` constructions and *before* `reconcileInstances`, add:

```go
// In run() only — never in CLI commands.
ctx, cancel := context.WithCancel(context.Background())
hl := healer.New(ctx, a, a.store)
defer cancel()
defer hl.Stop()
```

Modify `agent.handleExit` to call the healer **only if** an `*Healer` was wired in (so CLI handleExit calls — there are none today, but defensively — do not heal):

```go
type agent struct {
    store  *store.Store
    ports  *portalloc.Allocator
    cache  *cache.Cache
    vmm    *vmm.VMM
    healer *healer.Healer  // NEW; nil in CLI mode, set by run()
}

func (a *agent) handleExit(instanceID string, pid int) {
    // ---- existing behavior, unchanged ----
    inst, err := a.store.GetInstance(instanceID)
    if err != nil { /* existing log */ ; return }
    inst.Status = statusCrashed
    if err := a.store.PutInstance(inst); err != nil { /* existing log */ }
    a.ports.Release(inst.HostPort)
    log.Printf("daemon: instance %s (pid %d) exit detected", instanceID, pid)
    // ---- end existing behavior ----

    // NEW: trigger healer if wired and policy permits.
    if a.healer != nil {
        a.healer.OnCrash(inst.FunctionID, inst.RestartCount)
    }
}
```

The daemon's `run` block sets `a.healer = hl` after constructing the healer. CLI subcommands never set it; their `agent.healer` is `nil`.

### 4.6 Logging spec (exhaustive)

Add exactly these lines, no more. They go through stdlib `log` (matching existing daemon logging style).

| Trigger | Format |
|---|---|
| Crash arrives, policy enabled, within budget | `healer: function=<id> attempt=<N>/<M> backoff=<duration>` |
| Crash arrives, budget exceeded | `healer: function=<id> exceeded max attempts (<M>), giving up` |
| Successful redeploy | `healer: function=<id> redeployed instance=<id> (attempt <N>)` |
| Spawn returned an error | `healer: function=<id> redeploy failed: <err>` |
| `store.GetFunction` returned a non-ErrNotFound error inside `fire` | `healer: function=<id> lookup failed: <err>` |
| `PutInstance` to update RestartCount fails | `healer: function=<id> could not update RestartCount: <err>` |

**No log lines when policy is disabled.** Verify by running the existing `test-deploy.json` (no policy field) and grepping the daemon log for `healer:` — there must be zero matches.

## 5. Test Plan

### 5.1 Unit tests for `internal/config/restart_test.go`

| Test | Assertion |
|---|---|
| `TestMaxAttemptsOrDefault_Zero` | Zero returns `DefaultMaxAttempts` |
| `TestMaxAttemptsOrDefault_Negative` | Negative returns `DefaultMaxAttempts` |
| `TestMaxAttemptsOrDefault_Custom` | 7 returns 7 |
| `TestBackoff_DefaultsWhenEmpty` | `RestartPolicy{}` returns `DefaultBackoffSec[0]=1s` for attempt 0 |
| `TestBackoff_CustomSequence` | `[2,4,8]`, attempt 0/1/2 → 2s/4s/8s |
| `TestBackoff_BeyondLastIndex` | `[1,2]`, attempt 5 → 2s (saturates) |
| `TestBackoff_NegativeAttempt` | Attempt -1 → first element |
| `TestRestartPolicy_OmitemptyJSON` | `json.Marshal(FunctionConfig{...})` with `RestartPolicy{}` does NOT contain `"restart_policy"` |
| `TestRestartPolicy_RoundTrip` | Marshal then unmarshal a populated policy; values match |

### 5.2 Unit tests for `internal/healer/healer_test.go`

Use a fake `Spawner` and a real `*store.Store` backed by a temp file. Inject `time.AfterFunc` indirection if you want sub-second tests, otherwise use a 50 ms BackoffSec sequence and accept the wall-clock wait.

| Test | Setup | Assertion |
|---|---|---|
| `TestOnCrash_PolicyDisabled` | Function with `Enabled=false` | Spawner.Spawn never called |
| `TestOnCrash_FunctionNotFound` | `store.GetFunction` returns ErrNotFound | No panic, no Spawn |
| `TestOnCrash_FirstCrashRedeploys` | Enabled, MaxAttempts=3, BackoffSec=[1] | Spawn called exactly once, ≥1s after OnCrash |
| `TestOnCrash_MaxAttemptsExceeded` | Enabled, MaxAttempts=2, simulate two failed Spawns | Spawn called twice; third OnCrash logs "giving up" and does not call Spawn |
| `TestOnCrash_FailedSpawnCarriesAttemptForward` | MaxAttempts=3, Spawn fails twice then succeeds on 3rd | Spawn called 3 times, second backoff > first, third backoff > second |
| `TestOnCrash_TwoFunctionsIndependent` | Functions A and B both crashing | Each has its own backoff sequence and budget |
| `TestStop_CancelsPendingTimers` | Schedule a redeploy with 10s backoff, immediately call Stop | Spawn never fires |
| `TestOnCrash_FunctionDeletedDuringBackoff` | Schedule redeploy, delete function from store, wait | Spawn never fires, no error logged |
| `TestOnCrash_RestartCountStampedOnSuccess` | Enabled, single attempt that succeeds | Resulting Instance row has `RestartCount=1` |

### 5.3 Integration test (real QEMU)

`test/integration/healer_test.go`, build-tagged `//go:build integration`. Runs against a real daemon and real QEMU.

1. Recreate `/sys/fs/cgroup/uniedge` if needed (preflight).
2. Start the daemon as a subprocess; capture stderr to a file.
3. Write a `test-deploy-with-healer.json` with `RestartPolicy.Enabled=true, MaxAttempts=2, BackoffSec=[1]`.
4. `deploy --config <that file>`, capture the printed PID and instance ID.
5. *But you cannot run CLI deploy while the daemon holds the lock.* Two options: (a) deploy first, then start the daemon; (b) build a small in-test helper that does the deploy in-process. **Use (a)**: it matches operator usage and avoids a test-only code path.

Adjusted procedure:

```
1. Ensure no daemon is running and DB lock is free.
2. CLI: deploy --config test-deploy-with-healer.json   → instance httpbingo-X1, port P1, pid PID1
3. Start daemon in background.
4. Wait for "daemon: ready" in daemon log.
5. kill -9 PID1
6. Within 5s, expect daemon log to contain:
    "daemon: instance httpbingo-X1 (pid PID1) exit detected"
    "healer: function=httpbingo attempt=1/2 backoff=1s"
    "healer: function=httpbingo redeployed instance=httpbingo-X2 (attempt 1)"
7. Read store via a helper or via a status-equivalent: there is exactly ONE
   row for function httpbingo with status=running, instance ID != X1,
   port != P1, and RestartCount == 1.
8. kill -9 PID2 (the new instance's PID).
9. Wait. Expect another redeploy → instance X3, RestartCount=2.
10. kill -9 PID3.
11. Wait. Expect log "healer: function=httpbingo exceeded max attempts (2), giving up".
12. The store has zero running instances for httpbingo (only crashed rows).
13. Send SIGTERM to daemon, expect clean shutdown.
```

If your CI cannot run real QEMU, gate this behind a build tag and run it manually as documented in §6.

### 5.4 Regression — every existing test passes unmodified

Run the full suite **before** any changes and save the output. After implementation, the new run must show:

- All previously passing tests still pass. No test names removed, no test bodies modified.
- The only new test files are `internal/config/restart_test.go`, `internal/healer/*_test.go`, and `test/integration/healer_test.go`.

Existing test files that deserve special attention because they touch the same code paths:

- `internal/cache/cache_test.go` (5 tests) — must be untouched.
- `internal/cgroup/cgroup_test.go` (4 tests) — must be untouched.
- `internal/health/health_test.go` (6 tests) — must be untouched.
- `internal/monitor/monitor_test.go` (5 tests) — must be untouched.
- `internal/portalloc/portalloc_test.go` (6 tests) — must be untouched.
- `internal/store/store_test.go` (8 tests) — must be untouched.
- `internal/vmm/vmm_test.go` (14 tests) — must be untouched.

`cmd/agent/main.go` has no `*_test.go` today. Do not add one solely to test the `spawn` extraction — verify the refactor by running `deploy --config test-deploy.json` end-to-end and confirming byte-identical behavior.

### 5.5 Manual regression checklist

After implementation, run each of these and confirm the expected behavior:

| Step | Expected |
|---|---|
| `./uniedge-agent deploy --config test-deploy.json` (no restart_policy) | Same stdout format as before, exit 0, instance row in store with `RestartCount=0` |
| `./uniedge-agent status` | Same column header and tab-separated format as before |
| `./uniedge-agent teardown --function httpbingo` | Same stdout format, all instances stopped, ports freed |
| Start `./uniedge-agent run`; deploy without policy; `kill -9 <pid>` | Daemon logs `exit detected`, NO `healer:` lines, instance stays `crashed` |
| Start daemon; deploy WITH policy; `kill -9 <pid>` | Daemon logs `exit detected` then `healer: function=...` then a new running instance appears |
| `./uniedge-agent deploy ...` while daemon runs | Fails with the existing `database is locked` message |
| Re-run `density.csv` and `crash_detection.csv` workloads | Idle RSS within ±2 MB of pre-change baseline; crash detection p50 within ±50 ms |

## 6. Files Touched (complete list)

The implementation modifies exactly these files. **No other files may be modified.**

| Path | Change |
|---|---|
| `internal/config/config.go` | Add `RestartPolicy` field to `FunctionConfig` |
| `internal/config/restart.go` (new) | Define `RestartPolicy` type, constants, helpers |
| `internal/config/restart_test.go` (new) | Tests from §5.1 |
| `internal/healer/healer.go` (new) | Healer package per §4.2 |
| `internal/healer/healer_test.go` (new) | Tests from §5.2 |
| `cmd/agent/main.go` | Refactor `deploy()` to use new `(*agent).Spawn`; add `healer` field to `agent` struct (nil-ok); wire healer in `run` only; call `a.healer.OnCrash` at the end of `handleExit`; defer-stop healer on daemon shutdown |
| `test/integration/healer_test.go` (new, optional) | Integration test from §5.3, build-tag `integration` |

If your refactor of `deploy()` requires touching imports or helper functions in `cmd/agent/main.go`, that is allowed. Anything outside `cmd/agent/main.go` and the new files listed is **not** allowed.

## 7. Acceptance Checklist

The work is done when **every** item is true:

- [ ] `internal/config/restart.go` exists; all tests in §5.1 pass.
- [ ] `internal/healer/healer.go` exists; all tests in §5.2 pass.
- [ ] `(*agent).Spawn` (or whatever name was chosen) exists in `cmd/agent/main.go`; the existing `deploy()` calls it; `deploy --config test-deploy.json` produces byte-identical output to the pre-change binary.
- [ ] `agent.handleExit` calls `a.healer.OnCrash(inst.FunctionID, inst.RestartCount)` at the end, guarded by `a.healer != nil`.
- [ ] Daemon `run` constructs and stops the healer; `defer hl.Stop()` and `defer cancel()` are present.
- [ ] CLI subcommands (`deploy`, `status`, `teardown`) leave `agent.healer == nil`.
- [ ] Existing test suite passes unmodified. No existing test file under `internal/` was edited.
- [ ] Configs without `restart_policy` deploy and behave identically to before, with no `healer:` log lines.
- [ ] `density.csv` and `crash_detection.csv` workloads re-run within tolerance.
- [ ] BoltDB rows written before this change still decode without error (verify by copying a pre-change `uniedge.db` and running `status` against the new binary).
- [ ] §5.5 manual checklist passes end to end.

## 8. Example Usage After Implementation

```jsonc
// test-deploy-with-healer.json
{
  "function_id": "httpbingo",
  "image":       "httpbingo_v1.0",
  "memory_mb":   128,
  "cpu_shares":  500,
  "health":      { "path": "/", "port": 8080, "interval_sec": 5, "timeout_sec": 2, "failure_threshold": 3 },
  "restart_policy": {
    "enabled":      true,
    "max_attempts": 5,
    "backoff_sec":  [1, 2, 5, 10, 30]
  }
}
```

```bash
# Cgroup parent already created (post-reboot), caps already applied.
./uniedge-agent deploy --config test-deploy-with-healer.json
# deployed httpbingo-a3f2  pid=12345  port=8080

./uniedge-agent run &
DAEMON=$!
sleep 1                                  # let it reconcile

kill -9 12345                            # simulate crash
sleep 3                                  # 1s backoff + ~1.4s boot floor
./uniedge-agent status                   # daemon released the lock... NO IT DIDN'T
```

**Important caveat (operator-facing):** because the daemon holds the BoltDB lock, you cannot run `status` against a live daemon. To inspect state during healer testing, either (a) tail the daemon log, (b) stop the daemon and then run `status`, or (c) use the integration test helper that reads BoltDB in-process. This is an existing limitation of the agent, not introduced by this feature.