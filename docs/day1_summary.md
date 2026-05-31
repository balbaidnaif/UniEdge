# Day 1 — Summary (executed 2026-04-24)

**Source of truth:** `CLAUDE.md`. This doc describes what was built and the decisions made. If they conflict, `CLAUDE.md` wins.

**Status:** all 8 deliverables complete, full checkpoint passing.

---

## What exists now

### Binary
- `uniedge-agent` (8 MB, statically linked from `cmd/agent/`)
- Three subcommands: `deploy`, `status`, `teardown`
- Exit-code contract: `0` success, `1` runtime error, `2` usage error

### Module layout
```
github.com/balbaidnaif/uniedge-agent (Go 1.22.4, GOTOOLCHAIN=local)
├── cmd/agent/main.go               CLI entrypoint
├── internal/config/config.go       data types (no methods)
├── internal/store/                 BoltDB wrapper (bbolt v1.3.11)
├── internal/portalloc/             in-memory host-port allocator
├── internal/cache/                 unikernel image directory lookup
├── internal/vmm/                   QEMU process wrapper
├── test-deploy.json                sample FunctionConfig for httpbingo
└── scripts/bench_manual_deploy.sh  100× raw QEMU boot benchmark
```

### Test inventory (33 unit tests, all passing)
- `internal/store` — 8 tests (roundtrip, ErrNotFound, ListInstancesByFunction, etc.)
- `internal/portalloc` — 6 tests (including `-race` concurrent allocation test)
- `internal/cache` — 5 tests (regular-file vs. directory vs. missing)
- `internal/vmm` — 14 tests (argv composition, regression guards, SIGTERM+SIGKILL, /proc state checks)

### On-disk state the agent uses
- `~/uniedge-agent/uniedge.db` — BoltDB, buckets `functions`, `instances`, `policies` (policies empty, reserved for Day 4)
- `~/uniedge-cache/<image>` — kernel files, read-only
- `~/uniedge-logs/<instance_id>.log` — per-VM QEMU stdout+stderr (serial)
- `~/results/manual_deploy.csv` — benchmark output

---

## API surface Day 2 will consume

### `internal/config`
```go
type FunctionConfig struct {
    FunctionID string        `json:"function_id"`
    Image      string        `json:"image"`
    MemoryMB   int           `json:"memory_mb"`
    CPUShares  int           `json:"cpu_shares"`
    Health     HealthConfig  `json:"health"`
    Scaling    ScalingPolicy `json:"scaling"`
}
type HealthConfig struct {
    Path             string `json:"path"`
    Port             int    `json:"port"`               // guest-side, always 8080 for httpbingo
    IntervalSec      int    `json:"interval_sec"`
    TimeoutSec       int    `json:"timeout_sec"`
    FailureThreshold int    `json:"failure_threshold"`
}
type ScalingPolicy struct {
    MinReplicas, MaxReplicas, BurstThresholdRPS, CooldownSeconds int
}
type Instance struct {
    InstanceID, FunctionID, CgroupPath, Status string
    PID, HostPort, RestartCount                int
    StartedAt                                  time.Time
}
type DeployCommand struct {
    Function FunctionConfig `json:"function"`    // Day 3 MQTT envelope
}
```
**No methods on any of these.** Validation/conversion lives in the packages that use them.

### `internal/store`
```go
func Open(path string) (*Store, error)
func (s *Store) Close() error
func (s *Store) PutFunction(fc config.FunctionConfig) error
func (s *Store) GetFunction(id string) (config.FunctionConfig, error)       // ErrNotFound on miss
func (s *Store) ListFunctions() ([]config.FunctionConfig, error)
func (s *Store) DeleteFunction(id string) error
func (s *Store) PutInstance(inst config.Instance) error
func (s *Store) GetInstance(id string) (config.Instance, error)             // ErrNotFound on miss
func (s *Store) ListInstances() ([]config.Instance, error)
func (s *Store) DeleteInstance(id string) error
func (s *Store) ListInstancesByFunction(functionID string) ([]config.Instance, error)
var ErrNotFound = errors.New("store: not found")
```
Values are JSON-encoded blobs. `PutFunction`/`PutInstance` reject empty IDs.

### `internal/portalloc`
```go
func New(min, max int) *Allocator                 // agent uses 8080, 9079
func (a *Allocator) Allocate() (int, error)       // ErrExhausted on range full
func (a *Allocator) Release(port int)             // idempotent
func (a *Allocator) MarkUsed(port int) error      // for startup reconciliation
var ErrExhausted = errors.New("portalloc: no free ports in range")
```
Thread-safe via `sync.Mutex`. Reconciliation on startup (done in `cmd/agent`) iterates persisted instances and `MarkUsed`s each.

### `internal/cache`
```go
func New(dir string) *Cache
func (c *Cache) Path(image string) string    // returns <dir>/<image>, whether or not it exists
func (c *Cache) Has(image string) bool       // regular-file check (rejects directories/symlinks)
func (c *Cache) Dir() string
```
Day 3 will add `Fetch` for OCI pulls. Day 1 is file-existence only.

### `internal/vmm`
```go
func New(logDir string) (*VMM, error)           // MkdirAll on logDir
func (v *VMM) Boot(inst config.Instance, imagePath string, memMB int, appendCmd string) (*exec.Cmd, error)
func (v *VMM) Shutdown(cmd *exec.Cmd) error     // SIGTERM → 2s poll → SIGKILL fallback
func (v *VMM) IsRunning(pid int) bool           // /proc/<pid>/status, false on Z or X state
```
- `Boot` validates `imagePath` is absolute, file exists, instance_id is non-empty.
- Child runs with `Setpgid: true` so agent signals (Ctrl-C) don't propagate.
- stdout+stderr → `<logDir>/<inst.InstanceID>.log` (O_APPEND, survives restarts).
- **Shutdown uses only `cmd.Process.Signal` + `/proc` polling, NOT `cmd.Wait`**, so it works across process boundaries. The teardown CLI synthesizes `&exec.Cmd{Process: os.FindProcess(pid)}` from the stored PID and passes it to `Shutdown`.

### `cmd/agent/main.go`
- Each invocation opens DB, does work, closes. No daemon.
- `newAgent()` calls `reconcilePorts()` every time — marks ports of all persisted instances as used.
- `deploy` waits for HTTP readiness (2xx/3xx on `health.path`) up to 10s before persisting. On timeout, calls `Shutdown` + `Release` + returns error — instance is NOT persisted.
- `status` output is **tab-separated** with uppercase header; `awk '{print $4}'` gives PORT.
- `teardown` reconstructs `*exec.Cmd` from stored PID via `os.FindProcess`.

---

## The QEMU command (verified working, matches CLAUDE.md)
```
qemu-system-x86_64
-kernel <absolute-path>
-append <cmd>
-cpu qemu64,+pdpe1gb,+rdrand,+rdseed,-vmx,-svm
-m <N>M
-netdev user,id=net0,hostfwd=tcp::<HOST_PORT>-:8080
-device virtio-net-pci,netdev=net0
-serial stdio
-nographic -nodefaults -no-reboot -vga none
```
- `+pdpe1gb` is **required** under TCG; Unikraft paging init panics without it.
- `-serial stdio` is **required** because `-nodefaults` suppresses the default serial device.
- No `-enable-kvm`, no `-cpu host` (KVM unavailable on this EC2).

---

## Baseline numbers (for Day 3 comparison)

**`~/results/manual_deploy.csv`** (100 iter, warmup 1–10 discarded, n=90):

| | boot-to-healthy (ms) |
|---|---:|
| min | 1366 |
| p50 | 1370 |
| mean | 1370.16 |
| p95 | 1373 |
| p99 | 1379 |
| max | 1379 |

- Spread: **13 ms** across 90 iterations (TCG is deterministic)
- 0/100 failures
- This is the **raw VMM+unikernel floor**. Day 3's agent-stack benchmark measures everything on top of this.

**First-TCP-accept** (measured separately): ~22 ms — the host-port listener is open almost immediately after `exec.Cmd.Start` returns. `-1348ms happens inside the guest (SeaBIOS + iPXE ROM probe + Unikraft paging/driver init + SLiRP DHCP).

**K3s baseline (from `~/results/k3s_footprint.txt`):** idle RSS ~1.66 GB, recorded pre-Day 1.

---

## Design decisions locked during Day 1

These are on top of what's already in `CLAUDE.md`. Don't revisit without asking.

1. **Go stays at 1.22.4 (system toolchain).** bbolt pinned to v1.3.11 (maintained bugfix branch) to avoid auto-fetching Go 1.23+. Build with `GOTOOLCHAIN=local`.
2. **All `internal/` packages are dependency-free outside of stdlib + bbolt.** No third-party deps added beyond what `go.mod` shows (`bbolt`, `golang.org/x/sys` indirect).
3. **Deploy is synchronous and health-gated.** `./uniedge-agent deploy` blocks up to 10 s for HTTP 2xx/3xx on the configured health path, then persists. Timeouts tear down the VM and return error. Invariant: any instance in the store was healthy at the moment it was written.
4. **Teardown is best-effort for multiple instances.** One failing instance doesn't stop others from being torn down. First error is returned at the end.
5. **Port reconciliation runs in every `newAgent`**, not just deploy. Keeps the allocator consistent regardless of which subcommand runs first.
6. **Instance IDs are `<function_id>-<4-hex>`**, collision-probed against the store up to 100 attempts. Uses `math/rand/v2` (not crypto/rand — not a security token).
7. **`/bin/go-httpbin` is hardcoded in `cmd/agent/main.go`** as the `-append` value. `FunctionConfig` has no command field per the brief. When Day 2/3 adds a second function type, this needs to become a field.
8. **`status` output is tab-separated** with uppercase header. The brief's `|` was descriptive, not literal; `awk '{print $4}'` only works on whitespace.
9. **No daemonization, no systemd unit.** Each CLI invocation is a fresh process; BoltDB file-lock serializes concurrent calls. Long-running daemon may come in Day 5+ with MQTT.
10. **Shutdown uses `/proc` polling, not `cmd.Wait`.** Required for teardown from a different process than the one that called Boot.

---

## Known TODOs / intentional gaps (for Day 2+ pickup)

- **No cgroups.** `Instance.CgroupPath` exists in the struct but is always empty. CLAUDE.md locks `/sys/fs/cgroup/uniedge/<instance_id>/` with `memory.max` + `cpu.max` (v2). Day 2 likely.
- **No health monitor loop.** Deploy does a one-shot readiness check; after that, unhealth is not detected. `HealthConfig.IntervalSec` / `FailureThreshold` are unused.
- **No healer.** If QEMU crashes, the Instance row stays `running` forever. `Instance.RestartCount` is always zero.
- **No OCI pull.** `cache.Has` returns false for images not pre-staged to `~/uniedge-cache/`. Day 3 adds `Fetch`.
- **No MQTT.** Day 3.
- **No autoscaler.** Day 4. `ScalingPolicy` fields in `FunctionConfig` are unused.
- **No command field on `FunctionConfig`.** Hardcoded `/bin/go-httpbin` works for httpbingo only. Adding a second function requires extending the struct.

---

## Deviations from the Day 1 brief (all already approved or called out)

1. **CLAUDE.md updated** with `-cpu qemu64,+pdpe1gb,+rdrand,+rdseed,-vmx,-svm` and `-serial stdio`. Original template didn't boot on this host. Approved under "Apply A, B, C."
2. **Deploy waits for HTTP readiness** before persisting — brief said just "boot → persist" but the checkpoint script assumed readiness. Keeps checkpoint reliable in CI.
3. **`VMM.New` takes `logDir`** (constructor); brief only specified methods. Enables injection and testing.
4. **Extra `*_test.go` files** were added beyond what the brief required (portalloc, cache, vmm). Total 33 unit tests.

---

## Commands to remember

```bash
# Build
GOTOOLCHAIN=local go build -o uniedge-agent ./cmd/agent/

# Unit tests
GOTOOLCHAIN=local go test ./...

# End-to-end smoke
./uniedge-agent deploy --config test-deploy.json
./uniedge-agent status
./uniedge-agent teardown --function httpbingo

# Benchmark (2m27s, don't run during other work)
bash scripts/bench_manual_deploy.sh

# Clean slate
rm -f ~/uniedge-agent/uniedge.db ~/uniedge-logs/*.log
pgrep qemu-system-x86_64 | xargs -r kill -KILL
```
