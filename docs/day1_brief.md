# Day 1 — Lifecycle Management

**Goal:** Go code boots a unikernel via QEMU, tracks the instance in BoltDB, tears it down cleanly. Measure the manual baseline: 100 × raw QEMU boot-to-healthy.

**Prerequisite:** Read `../CLAUDE.md` first. It overrides anything in this file if there's conflict.

## Build order (do not skip)

### 1. `internal/config/config.go` (~30 min)
Structs only, no methods. Add JSON tags.
- `FunctionConfig` — function_id, image, memory_mb, cpu_shares, health, scaling (references ScalingPolicy, HealthConfig)
- `ScalingPolicy` — min_replicas, max_replicas, burst_threshold_rps, cooldown_seconds
- `HealthConfig` — path, port (guest-side, usually 8080), interval_sec, timeout_sec, failure_threshold
- `DeployCommand` — wraps FunctionConfig for the MQTT/CLI envelope (Day 3 wires MQTT; Day 1 reads JSON from CLI flag)
- `Instance` — instance_id, function_id, pid, host_port, cgroup_path, status, started_at (time.Time), restart_count

### 2. `internal/store/store.go` + `internal/store/store_test.go` (~1 hr)
BoltDB wrapper. Buckets: `functions`, `instances`, `policies`.

Methods:
- `Open(path string) (*Store, error)` / `Close() error`
- `PutFunction(fc config.FunctionConfig) error` / `GetFunction(id string) (config.FunctionConfig, error)` / `ListFunctions() ([]config.FunctionConfig, error)` / `DeleteFunction(id string) error`
- Same CRUD for `Instance` keyed by instance_id
- `ListInstancesByFunction(functionID string) ([]config.Instance, error)` (linear scan is fine)

Tests (use `t.TempDir()` for DB path):
- put/get roundtrip for FunctionConfig and Instance
- GetFunction on missing key returns non-nil error (use `errors.Is` with a named `ErrNotFound`)
- ListFunctions after multiple puts returns all
- ListInstancesByFunction filters correctly

Run `go test ./internal/store/` and paste output when done.

### 3. `internal/portalloc/portalloc.go` (~30 min)
In-memory port allocator, range 8080–9079.
- `New(min, max int) *Allocator`
- `Allocate() (int, error)` — first free port, errors on exhaustion
- `Release(port int)` — idempotent
- `MarkUsed(port int) error` — for startup reconciliation; errors if out of range
- Thread-safe (sync.Mutex)

### 4. `internal/cache/cache.go` (~30 min)
- `New(dir string) *Cache`
- `Has(image string) bool` — checks if `<dir>/<image>` exists as a regular file
- `Path(image string) string` — returns absolute path (even if file doesn't exist yet)

For Day 1, `image` is just the filename like `httpbingo_v1.0` (OCI pull comes Day 3).

### 5. `internal/vmm/vmm.go` (~2 hr)
QEMU wrapper. Use the exact template from `CLAUDE.md`.

Methods:
- `Boot(inst config.Instance, imagePath string, memMB int, appendCmd string) (*exec.Cmd, error)` — builds argv, starts process, returns running *exec.Cmd. Redirects stdout+stderr to `~/uniedge-logs/<instance_id>.log`.
- `Shutdown(cmd *exec.Cmd) error` — SIGTERM, wait up to 2 sec, SIGKILL fallback.
- `IsRunning(pid int) bool` — checks `/proc/<pid>/status` exists and `State:` is not zombie.

DO NOT include cgroup creation here. That's Day 2.

### 6. `cmd/agent/main.go` (~1 hr)
Plain `flag` stdlib CLI, no Cobra.

Subcommands:
- `./uniedge-agent deploy --config test-deploy.json`
  parse JSON → generate instance ID → allocate port → check cache → boot VMM → persist Instance
- `./uniedge-agent status`
  list all instances from store, print `function_id | instance_id | pid | port | status`
- `./uniedge-agent teardown --function <function_id>`
  look up instances for function → shutdown each → release ports → delete Instance records

Agent state (Store, PortAllocator, Cache, VMM) initialized at startup for every command. Store path: `~/uniedge-agent/uniedge.db`.

### 7. `test-deploy.json`
```json
{
  "function_id": "httpbingo",
  "image": "httpbingo_v1.0",
  "memory_mb": 64,
  "health": {
    "path": "/",
    "port": 8080,
    "interval_sec": 5,
    "timeout_sec": 2,
    "failure_threshold": 3
  }
}
```
Note: `memory_mb: 64` matches the verified kraft boot. Don't set 32 on Day 1.

### 8. `scripts/bench_manual_deploy.sh`
100 iterations of raw QEMU boot → wait for HTTP 200 on `/` → shutdown. Record boot-to-healthy time in milliseconds.

Output: `~/results/manual_deploy.csv`
Header: `iteration,boot_ms`

This benchmark calls QEMU directly, NOT the agent. It measures the floor — VMM + unikernel only, zero orchestrator overhead. Day 3 measures the full agent stack for comparison.

## Day 1 Checkpoint — all must pass

```bash
cd ~/uniedge-agent
go build -o uniedge-agent ./cmd/agent/
go test ./...                                          # store tests pass

./uniedge-agent deploy --config test-deploy.json       # prints allocated port
PORT=$(./uniedge-agent status | grep httpbingo | awk '{print $4}')
curl -sf http://localhost:$PORT/ | head -c 100         # HTTP response from go-httpbin
./uniedge-agent status                                 # running, correct port + pid
./uniedge-agent teardown --function httpbingo          # clean shutdown
./uniedge-agent status                                 # empty
pgrep qemu-system-x86_64                               # no orphan QEMU

bash scripts/bench_manual_deploy.sh                    # 100 iterations, ~3 min
wc -l ~/results/manual_deploy.csv                      # 101 (header + 100)
```

## Known gotchas
- QEMU process lingers if you only kill the Go parent — always `Shutdown(cmd)` explicitly.
- Port may be in TIME_WAIT after teardown — 1000-port range is large enough that we don't need reuse logic in v1.
- If `go build` fails with "module not found": `go mod tidy` then retry.
- If QEMU fails from Go, run the exact same command manually first. Compare `cmd.Stderr` output.

## What to report when done
- Output of `./uniedge-agent status` after a successful deploy (shows the assigned port)
- `curl` response body (confirms httpbingo is serving)
- Mean and p95 of `manual_deploy.csv` (ignore first 10 rows)
- Any deviations from the design in CLAUDE.md, with rationale
