# UniEdge Agent — Implementation Reference

This document describes what is in the source tree under [cmd/agent/](cmd/agent/) and [internal/](internal/), how those packages communicate at runtime, and how to drive the already-built `uniedge-agent` binary on this EC2 instance.

The source is the truth. Where the day1 / day2 summaries describe an earlier API shape, this document follows the code.

---

## 1. Overview

`uniedge-agent` is a single Go binary that boots [Unikraft](https://unikraft.org/) unikernels as QEMU child processes, places each one inside a per-instance cgroup v2 directory for resource limits, and tracks state in a local BoltDB file. It exposes four subcommands — `deploy`, `status`, `teardown`, `run` — and has no network listener or RPC surface of its own.

What the agent does:

- **Spawn unikernels.** Reads a JSON [`config.FunctionConfig`](../internal/config/config.go), allocates a host port from `[8080, 9079]`, generates a unique `<function_id>-<4hex>` instance ID, creates a cgroup v2 directory at `/sys/fs/cgroup/uniedge/<instance_id>/`, and `exec`s `qemu-system-x86_64` so that the child is born inside the cgroup via `clone3+CLONE_INTO_CGROUP`.
- **Wait for readiness.** Each `deploy` blocks for up to 10 s polling `http://localhost:<host_port><health.path>` and refuses to persist an instance that did not return HTTP 2xx/3xx.
- **Persist state.** Functions and instances live in BoltDB at `~/uniedge-agent/uniedge.db` so the next CLI invocation or daemon start sees the same set of running instances.
- **Reconcile on every invocation.** `newAgent` re-marks the host ports of every persisted `running` instance so a fresh allocation never collides with a surviving QEMU.
- **Tear down.** `teardown` rebuilds an `*exec.Cmd` from the stored PID, sends SIGTERM, falls back to SIGKILL after 2 s, removes the cgroup, releases the port, and deletes the BoltDB row.
- **Watch and probe (daemon mode).** `run` is a long-running process that, at startup, watches every persisted `running` PID via `/proc/<pid>/status` polling and runs an HTTP health probe per instance based on the persisted `HealthConfig`. On exit detection it flips the row to `crashed`; on health failure it flips it to `unhealthy`. The daemon does not kill QEMU on shutdown — unikernels survive a daemon restart.
- **Heal crashed instances (daemon mode, opt-in).** When a function's `FunctionConfig.RestartPolicy.Enabled` is true, the daemon's healer turns every `daemon: instance ... exit detected` event into a backed-off in-process redeploy via `(*agent).Spawn`. Attempt counting is carried in `Instance.RestartCount` (stamped on each successful heal); failed redeploys consume the budget; success does not reset the counter. Functions with no `restart_policy` or `enabled: false` are silently ignored.

What the agent does **not** do (verifiable by absence in [cmd/agent/main.go](../cmd/agent/main.go) and [internal/](../internal/)): it does not pull images, restart `unhealthy` instances (only `crashed`), scale, accept commands over a socket, or expose any API beyond the four CLI subcommands.

---

## 2. Architecture at a Glance

```
                          uniedge-agent (single binary)
  ┌─────────────────────────────────────────────────────────────────────────┐
  │                                                                         │
  │   cmd/agent/main.go                                                     │
  │   ┌──────────────────────────────────────────────────────────────┐      │
  │   │  agent { store, ports, cache, vmm, healer }                  │      │
  │   │                                                              │      │
  │   │   deploy ─┐                       ┌── monitor (daemon)       │      │
  │   │   status ─┼─► newAgent()/reconcile├── health  (daemon)       │      │
  │   │   teardown┤   ──► (*agent).Spawn  └── healer  (daemon, opt-in)│     │
  │   │   run    ─┘                                                  │      │
  │   └────┬────────┬────────┬────────┬────────────────┬─────────────┘      │
  │        │        │        │        │                │                    │
  │        ▼        ▼        ▼        ▼                ▼                    │
  │   ┌────────┐┌──────┐┌──────┐┌────────┐  ┌──────────────────────────┐    │
  │   │ store  ││ports ││cache ││  vmm   │  │ monitor   health  healer │    │
  │   │(bbolt) ││alloc ││ check││ (QEMU) │  │ (/proc)   (HTTP)  (timer)│    │
  │   └───┬────┘└──────┘└──┬───┘└───┬────┘  └────┬─────────┬────────┬─┘    │
  └───────┼────────────────┼────────┼────────────┼─────────┼────────────────┘
          │                │        │            │         │
          ▼                ▼        ▼            ▼         ▼
   ~/uniedge-agent/  (in-memory)  ~/uniedge-cache/   /proc/<pid>/  http://
   uniedge.db       sync.Mutex    <image>            status        localhost:
   (file lock)      port set                                       <port>
                                       │
                                       ▼ exec.Command(qemu-system-x86_64, ...)
                            ┌────────────────────────────────────┐
                            │   QEMU child (Setpgid, born into   │
                            │   cgroup via CLONE_INTO_CGROUP)    │
                            └────┬─────────────────────────┬─────┘
                                 │                         │
                                 ▼                         ▼
                  /sys/fs/cgroup/uniedge/<id>/   ~/uniedge-logs/<id>.log
                  memory.max, cpu.max,           (stdout+stderr append)
                  cgroup.procs
```

External entities the agent depends on but does not own: the `qemu-system-x86_64` binary, the cgroup v2 hierarchy under `/sys/fs/cgroup/`, the `~/uniedge-cache/<image>` files, and the per-instance log files.

---

## 3. Implemented Components

### 3.1 `cmd/agent` ([cmd/agent/main.go](../cmd/agent/main.go))

**Purpose.** CLI front end and daemon host. Owns the `agent` struct that wires every internal package together.

**Public API.** Only `func main()`. Internal helpers below shape the contract observable from the command line.

**Key types and constants** (verbatim from source):

```go
const (
    portMin             = 8080
    portMax             = 9079
    instanceIDAttempts  = 100
    deployReadyTimeout  = 10 * time.Second
    deployReadyPoll     = 50 * time.Millisecond
    httpbingoAppendCmd  = "/bin/go-httpbin"
    cgroupRoot          = "/sys/fs/cgroup/uniedge"
    monitorPollInterval = 1 * time.Second
    cliLockTimeout      = 200 * time.Millisecond

    qemuOverheadMB = 96

    statusRunning   = "running"
    statusCrashed   = "crashed"
    statusUnhealthy = "unhealthy"
)

var lockedHint = "database is locked: agent daemon is running, send commands via socket instead"

type agent struct {
    store  *store.Store
    ports  *portalloc.Allocator
    cache  *cache.Cache
    vmm    *vmm.VMM
    healer *healer.Healer // nil in CLI mode; set by run() in daemon mode
}
```

**Spawn / deploy split.** The post-validation deploy pipeline lives on `(*agent).Spawn`; the CLI `(*agent).deploy` is a thin wrapper that reads the JSON file, validates required fields, calls `Spawn`, and prints the deployed line.

```go
// Shared by the CLI deploy() flow and the daemon healer.
func (a *agent) Spawn(fc config.FunctionConfig) (config.Instance, error)
```

`Spawn` runs: cache check → `generateInstanceID` → `ports.Allocate` → `PutFunction` → `cgroup.Create` + open FD → `vmm.Boot(..., WithCgroupFD(fd))` → `waitForHTTP` → `PutInstance`. On any failure between cgroup creation and PutInstance, it shuts the VM down (best-effort), removes the cgroup, and releases the port; the instance row is never persisted on failure. The healer (§3.10) calls `Spawn` directly via the structural `Spawner` interface — `Spawn` is exported for that reason.

**Behavioral notes.**

- `newAgent` always creates `~/uniedge-agent/` if missing, opens the BoltDB at `~/uniedge-agent/uniedge.db`, and runs `reconcilePorts` before returning. CLI entrypoints use `mustCLIAgent` which forwards `store.WithLockTimeout(cliLockTimeout)`; `run` calls `newAgent()` with no options and blocks on the lock. `newAgent` never sets `a.healer` — only the `run` subcommand does, immediately after `newAgent` returns.
- `reconcilePorts` walks `ListInstances` and only re-marks ports for rows where `Status == "running"` and `HostPort` is in `[portMin, portMax]`. Rows in `crashed` / `unhealthy` are skipped so allocator slots are not leaked.
- `generateInstanceID` retries up to 100 times with `math/rand/v2` 16-bit suffixes, probing `GetInstance` for collisions.
- The cgroup memory cap is `(FunctionConfig.MemoryMB + qemuOverheadMB) MiB`. The `qemuOverheadMB = 96` constant is documented in source as the headroom for QEMU runtime + ROM + virtio buffers above the guest RAM size.
- On every failure path in `Spawn` (cgroup create, FD open, boot, readiness, persist), the code shuts the VM down (best-effort), removes the cgroup, and releases the port. An instance row is persisted only after `waitForHTTP` returns nil.
- `teardown` rebuilds `&exec.Cmd{Process: os.FindProcess(pid)}` from the stored PID; it iterates all instances of the function, captures the first error, and continues — one bad instance does not stop the others.
- `removeCgroupBestEffort` swallows `os.ErrNotExist` and logs every other error to stderr; teardown never fails on cgroup removal alone.
- The `-append` value is hardcoded to `/bin/go-httpbin` (`httpbingoAppendCmd`); `FunctionConfig` has no command field.
- `handleExit`, after persisting the row as `crashed` and releasing the port, calls `a.healer.OnCrash(inst.FunctionID, inst.RestartCount)` guarded by `a.healer != nil`. CLI subcommands never reach `handleExit` (it is wired only by the daemon's `monitor.New`), but the nil-guard is defensive.

**Test coverage.** `cmd/agent/` has no `*_test.go` file. The `Spawn` extraction is verified by running `deploy --config test-deploy.json` end-to-end against the pre-change baseline (stdout, stderr, exit, BoltDB row all byte-identical modulo PID, instance hex suffix, and timestamp).

---

### 3.2 `internal/config` ([internal/config/config.go](../internal/config/config.go), [internal/config/restart.go](../internal/config/restart.go))

**Purpose.** Pure data types shared by every other package, plus the `RestartPolicy` helpers used by the healer. Most types have no methods; `RestartPolicy` is the exception (two helpers — `MaxAttemptsOrDefault` and `Backoff`).

**Public API.**

```go
type HealthConfig struct {
    Path             string `json:"path"`
    Port             int    `json:"port"`
    IntervalSec      int    `json:"interval_sec"`
    TimeoutSec       int    `json:"timeout_sec"`
    FailureThreshold int    `json:"failure_threshold"`
}

type ScalingPolicy struct {
    MinReplicas       int `json:"min_replicas"`
    MaxReplicas       int `json:"max_replicas"`
    BurstThresholdRPS int `json:"burst_threshold_rps"`
    CooldownSeconds   int `json:"cooldown_seconds"`
}

type RestartPolicy struct {
    Enabled     bool  `json:"enabled"`
    MaxAttempts int   `json:"max_attempts,omitempty"`
    BackoffSec  []int `json:"backoff_sec,omitempty"`
}

const DefaultMaxAttempts = 5

var DefaultBackoffSec = []int{1, 2, 5, 10, 30}

func (p RestartPolicy) MaxAttemptsOrDefault() int
func (p RestartPolicy) Backoff(attempt int) time.Duration

type FunctionConfig struct {
    FunctionID    string         `json:"function_id"`
    Image         string         `json:"image"`
    MemoryMB      int            `json:"memory_mb"`
    CPUShares     int            `json:"cpu_shares"`
    Health        HealthConfig   `json:"health"`
    Scaling       ScalingPolicy  `json:"scaling"`
    RestartPolicy *RestartPolicy `json:"restart_policy,omitempty"`
}

type DeployCommand struct {
    Function FunctionConfig `json:"function"`
}

type Instance struct {
    InstanceID   string    `json:"instance_id"`
    FunctionID   string    `json:"function_id"`
    PID          int       `json:"pid"`
    HostPort     int       `json:"host_port"`
    CgroupPath   string    `json:"cgroup_path"`
    Status       string    `json:"status"`
    StartedAt    time.Time `json:"started_at"`
    RestartCount int       `json:"restart_count"`
}
```

**Behavioral notes.**

- `ScalingPolicy` is unmarshalled from JSON and persisted but never read by any code path.
- `Instance.RestartCount` is read by `agent.handleExit` (passed to `healer.OnCrash` as `previousRestarts`) and written by the healer's `fire` after a successful redeploy (stamped to `attempt+1`). The CLI deploy path always writes `0`.
- `DeployCommand` is declared but no code path constructs or unmarshals one.
- `FunctionConfig.RestartPolicy` is a pointer (rather than a value type) so that the JSON `omitempty` tag actually omits the key for unset configs. A legacy JSON without `restart_policy` decodes to nil; the healer's `OnCrash` short-circuits on `fc.RestartPolicy == nil || !fc.RestartPolicy.Enabled`.
- `MaxAttemptsOrDefault` returns `DefaultMaxAttempts` (5) when `MaxAttempts` is non-positive, otherwise the configured value.
- `Backoff(attempt)` indexes into `BackoffSec` with clamping: negative attempts read element 0; attempts past the end reuse the last element. An empty/nil `BackoffSec` falls back to `DefaultBackoffSec`. Every element is interpreted as seconds.

**Test coverage.** 9 tests in [restart_test.go](../internal/config/restart_test.go) covering both helpers' edge cases, the JSON omitempty contract, and a populated round-trip.

---

### 3.3 `internal/cache` ([internal/cache/cache.go](../internal/cache/cache.go))

**Purpose.** Read-only existence check for unikernel images under a single directory.

**Public API.**

```go
type Cache struct { /* unexported */ }

func New(dir string) *Cache
func (c *Cache) Path(image string) string
func (c *Cache) Has(image string) bool
func (c *Cache) Dir() string
```

**Behavioral notes.**

- `Path` returns `<dir>/<image>` whether the file exists or not.
- `Has` returns true only for regular files (`info.Mode().IsRegular()`); directories and symlinks return false.
- The directory is set to `~/uniedge-cache/` by `newAgent`. The cache never writes — the only file under it that matters at runtime is `~/uniedge-cache/httpbingo_v1.0`.

**Test coverage.** 5 tests in [cache_test.go](../internal/cache/cache_test.go).

---

### 3.4 `internal/cgroup` ([internal/cgroup/cgroup.go](../internal/cgroup/cgroup.go))

**Purpose.** Thin cgroup v2 wrapper that materializes a per-instance directory at `<root>/<instanceID>` and writes the `memory.max` / `cpu.max` interface files.

**Public API.**

```go
type Cgroup struct { /* unexported */ }

func New(root, instanceID string) *Cgroup
func (c *Cgroup) Path() string
func (c *Cgroup) Create(memMB, cpuShares int) error
func (c *Cgroup) Assign(pid int) error
func (c *Cgroup) Remove() error
```

**Behavioral notes.**

- `New` does not touch the filesystem.
- `Create` rejects non-positive `memMB` or `cpuShares`. It first writes `+cpu +memory` to the parent's `cgroup.subtree_control`; the source comment notes this is required because that file is empty by default on this host, so otherwise `memory.max` and `cpu.max` would not appear inside the child.
- `Create` writes `memory.max` as `memMB * 1024 * 1024` bytes and `cpu.max` as `<cpuShares*1000> 1000000` (period fixed at 1 second). Verified by the unit test `TestCreateAndRemove`: with `memMB=64, cpuShares=500` the files end up containing `67108864` and `500000 1000000`.
- `Assign` is exported but is **not** the production path. The production path is `vmm.WithCgroupFD`, which uses `clone3+CLONE_INTO_CGROUP` to place QEMU into the cgroup at fork time. The unit-test file's note explains why direct migration cannot be tested from a normal user.slice process.
- `Remove` is a single `os.Remove`. The kernel rejects rmdir on non-empty cgroups, so the caller is expected to have stopped every PID inside first.
- `writeCgroupFile` opens with `O_WRONLY` and no `O_TRUNC` — kernel pseudo-fs files reject truncation.

**Test coverage.** 4 tests in [cgroup_test.go](../internal/cgroup/cgroup_test.go) (skipped automatically when `/sys/fs/cgroup/uniedge` is not writable).

---

### 3.5 `internal/health` ([internal/health/health.go](../internal/health/health.go))

**Purpose.** Per-instance HTTP probe goroutines. Used by the `run` daemon only.

**Public API.**

```go
type UnhealthyCallback func(instanceID string)

type Checker struct { /* unexported */ }

func New(onUnhealthy UnhealthyCallback) *Checker
func (c *Checker) Start(inst config.Instance, hc config.HealthConfig) error
func (c *Checker) Stop(instanceID string)
func (c *Checker) StopAll()
```

**Behavioral notes.**

- `Start` validates `hc.IntervalSec > 0`, `hc.TimeoutSec > 0`, `hc.FailureThreshold > 0` and returns an error on duplicate instance ID.
- The probe URL is `http://localhost:<inst.HostPort><hc.Path>`. The HTTP client timeout is `hc.TimeoutSec` seconds.
- A 2xx/3xx response resets the failure counter to 0; everything else (timeout, dial error, 4xx, 5xx) increments. Once `failures >= hc.FailureThreshold` the worker self-removes from the map and invokes `onUnhealthy(inst.InstanceID)` exactly once before exiting.
- `Stop` and `StopAll` close the worker's stop channel; they never fire `onUnhealthy`.
- The self-removal step happens before invoking the callback, so a same-ID `Start` is allowed while the callback is in flight.

**Test coverage.** 6 tests in [health_test.go](../internal/health/health_test.go).

---

### 3.6 `internal/monitor` ([internal/monitor/monitor.go](../internal/monitor/monitor.go))

**Purpose.** Per-PID exit detection via `/proc/<pid>/status` polling. Used by the `run` daemon only.

**Public API.**

```go
type ExitCallback func(instanceID string, pid int)

type Monitor struct { /* unexported */ }

func New(pollInterval time.Duration, onExit ExitCallback) *Monitor
func (m *Monitor) Watch(instanceID string, pid int) error
func (m *Monitor) Unwatch(instanceID string)
func (m *Monitor) Stop()
```

**Behavioral notes.**

- One goroutine per watched PID, ticking at `pollInterval` (the daemon uses `monitorPollInterval = 1 * time.Second`).
- `alive(pid)` returns false when `/proc/<pid>/status` is gone *or* its `State:` letter is `Z` or `X`. Transient read errors are treated as alive — the next tick re-checks.
- `/proc` is read directly (not via `vmm.IsRunning`) to avoid an import cycle.
- `Watch` returns an error on duplicate instance ID. The watcher self-removes from the map before invoking `onExit` so a same-ID re-watch is allowed even if `onExit` blocks.
- `Unwatch` and `Stop` close the stop channel without firing the callback.

**Test coverage.** 5 tests in [monitor_test.go](../internal/monitor/monitor_test.go).

---

### 3.7 `internal/portalloc` ([internal/portalloc/portalloc.go](../internal/portalloc/portalloc.go))

**Purpose.** Mutex-guarded set allocator over an integer range — the source of host port numbers.

**Public API.**

```go
var ErrExhausted = errors.New("portalloc: no free ports in range")

type Allocator struct { /* unexported */ }

func New(min, max int) *Allocator
func (a *Allocator) Allocate() (int, error)
func (a *Allocator) Release(port int)
func (a *Allocator) MarkUsed(port int) error
```

**Behavioral notes.**

- `Allocate` returns the lowest unused port in `[min,max]`; returns `ErrExhausted` when the range is full.
- `Release` is idempotent and unconditional — releasing an unowned or out-of-range port silently does nothing. (The mark/release ledger is purely in-memory.)
- `MarkUsed` rejects ports outside `[min,max]` with a formatted error; otherwise it inserts the port into the used set even if already present.

**Test coverage.** 6 tests in [portalloc_test.go](../internal/portalloc/portalloc_test.go), including a 50-goroutine concurrency test that asserts every allocation is unique.

---

### 3.8 `internal/store` ([internal/store/store.go](../internal/store/store.go))

**Purpose.** BoltDB wrapper. Holds three buckets (`functions`, `instances`, `policies`) and owns the cross-process file lock that serializes the daemon vs CLI subcommands.

**Public API.**

```go
var (
    ErrNotFound = errors.New("store: not found")
    ErrLocked   = errors.New("store: database is locked")
)

type Store struct { /* unexported */ }
type Option func(*openOpts)

func WithLockTimeout(d time.Duration) Option
func Open(path string, opts ...Option) (*Store, error)

func (s *Store) Close() error

func (s *Store) PutFunction(fc config.FunctionConfig) error
func (s *Store) GetFunction(id string) (config.FunctionConfig, error)
func (s *Store) ListFunctions() ([]config.FunctionConfig, error)
func (s *Store) DeleteFunction(id string) error

func (s *Store) PutInstance(inst config.Instance) error
func (s *Store) GetInstance(id string) (config.Instance, error)
func (s *Store) ListInstances() ([]config.Instance, error)
func (s *Store) DeleteInstance(id string) error
func (s *Store) ListInstancesByFunction(functionID string) ([]config.Instance, error)
```

**Behavioral notes.**

- All three buckets are created on every `Open` (`CreateBucketIfNotExists`). The `policies` bucket is reserved by the schema but no code path in `internal/` or `cmd/agent/` writes to or reads from it.
- Values are JSON-marshalled `FunctionConfig` / `Instance` blobs keyed by their respective IDs.
- `PutFunction` and `PutInstance` reject empty IDs with a plain `errors.New` value.
- `GetFunction` and `GetInstance` return `ErrNotFound` (sentinel) when the key is absent.
- `ListInstancesByFunction` is implemented on top of `ListInstances` — it walks every row and filters in Go. Ordering is BoltDB's bucket-iteration order, which is byte-sorted by key.
- `WithLockTimeout` sets `bbolt.Options.Timeout`. On timeout, `Open` translates `bolt.ErrTimeout` to the package-level `ErrLocked` so callers can match it with `errors.Is`. With no option, `Timeout: 0` means block forever (used by `run`).

**Test coverage.** 8 tests in [store_test.go](../internal/store/store_test.go).

---

### 3.9 `internal/vmm` ([internal/vmm/vmm.go](../internal/vmm/vmm.go))

**Purpose.** Spawns and shuts down `qemu-system-x86_64` child processes. Owns the QEMU argv shape and the cross-process `/proc`-based liveness check.

**Public API.**

```go
type VMM struct { /* unexported */ }
type BootOption func(*bootOpts)

func New(logDir string) (*VMM, error)
func WithCgroupFD(fd int) BootOption
func (v *VMM) Boot(inst config.Instance, imagePath string, memMB int, appendCmd string, opts ...BootOption) (*exec.Cmd, error)
func (v *VMM) Shutdown(cmd *exec.Cmd) error
func (v *VMM) IsRunning(pid int) bool
```

**Argv (built by the unexported `buildArgv`).** Verbatim from source:

```go
return []string{
    "-kernel", imagePath,
    "-append", appendCmd,
    "-cpu", "qemu64,+pdpe1gb,+rdrand,+rdseed,-vmx,-svm",
    "-m", fmt.Sprintf("%dM", memMB),
    "-netdev", fmt.Sprintf("user,id=net0,hostfwd=tcp::%d-:8080", inst.HostPort),
    "-device", "virtio-net-pci,netdev=net0",
    "-serial", "stdio",
    "-nographic",
    "-nodefaults",
    "-no-reboot",
    "-vga", "none",
}
```

**Behavioral notes.**

- `New` does `os.MkdirAll(logDir, 0755)` and stores the path. The log directory is `~/uniedge-logs/` per `newAgent`.
- `Boot` validates `inst.InstanceID != ""`, that `imagePath` is absolute (`filepath.IsAbs`), and that the image file is `os.Stat`-able. It opens `<logDir>/<instanceID>.log` with `O_APPEND|O_CREATE|O_WRONLY` (mode 0644) and routes both stdout and stderr there.
- `cmd.SysProcAttr.Setpgid = true` is always set so the agent's signals (Ctrl-C) do not propagate to the QEMU child.
- `WithCgroupFD(fd)` sets `SysProcAttr.UseCgroupFD = true; CgroupFD = fd` so the child is born inside the cgroup via `clone3+CLONE_INTO_CGROUP`. The caller may close the FD after `Boot` returns (the kernel duplicates it). This is the only mechanism the agent uses to place QEMU into a cgroup; `cgroup.Assign` is not on this path.
- `Shutdown` sends SIGTERM, polls `/proc/<pid>/status` every 50 ms for up to 2 s, falls back to SIGKILL, polls again for up to 2 s, and finally returns an error if the PID is still alive. It uses only `cmd.Process.Signal` and `/proc` polling — never `cmd.Wait` — so `teardown` can shut down a QEMU spawned by an earlier process by synthesizing a `*exec.Cmd` whose `Process` was returned from `os.FindProcess`.
- `IsRunning(pid)` returns false for `pid <= 0`, false when `/proc/<pid>/status` is unreadable, and false when the `State:` letter is `Z` or `X`; otherwise true.

**Test coverage.** 14 tests in [vmm_test.go](../internal/vmm/vmm_test.go).

---

### 3.10 `internal/healer` ([internal/healer/healer.go](../internal/healer/healer.go))

**Purpose.** Turns a "crash detected" signal from the daemon's monitor goroutine into a backed-off in-process redeploy of the same `FunctionConfig`. Daemon-only; opt-in per function via `FunctionConfig.RestartPolicy.Enabled`.

**Public API.**

```go
type Spawner interface {
    Spawn(fc config.FunctionConfig) (config.Instance, error)
}

type Healer struct { /* unexported */ }

func New(ctx context.Context, sp Spawner, st *store.Store) *Healer
func (h *Healer) OnCrash(functionID string, previousRestarts int)
func (h *Healer) Stop()
```

**Behavioral notes.**

- `OnCrash` is the entry point invoked by `agent.handleExit` after the row has been flipped to `crashed` and the host port released. It looks up the function config, short-circuits on `nil` or disabled `RestartPolicy`, then either logs `exceeded max attempts (M), giving up` (when `previousRestarts >= MaxAttemptsOrDefault`) or schedules a `time.AfterFunc` to redeploy after `Backoff(previousRestarts)`.
- **At most one pending redeploy per function.** Re-entering `OnCrash` for a function with a live timer cancels the old timer and replaces it with the new one. The map is keyed on `functionID`.
- `fire` runs inside the timer goroutine. It removes the timer entry, bails out if the daemon's context is cancelled, looks up the function (silent on `store.ErrNotFound` — function deleted during backoff), then calls `Spawner.Spawn(fc)`.
  - On `Spawn` error: logs `redeploy failed: <err>` and re-enters `OnCrash(functionID, attempt+1)` so failures consume the budget.
  - On success: stamps the new `Instance.RestartCount = attempt+1`, `PutInstance`, and logs `redeployed instance=<id> (attempt N)`.
- `Stop` cancels every pending timer without firing the callback. Called via `defer hl.Stop()` in `run()`.
- Attempt counting is carried in `Instance.RestartCount` rather than in a healer-internal map. This survives daemon restarts: a healed instance that later crashes presents its on-disk `RestartCount` to `OnCrash`, and the healer continues the budget. Successful redeploys do **not** reset the counter — flaky functions exhaust their budget.
- The healer is intentionally not wired in CLI mode. `mustCLIAgent → newAgent` leaves `agent.healer` as the zero value (nil); only `run()` sets it after constructing it. CLI subcommands never invoke `handleExit`, but `handleExit` also nil-guards the call defensively.

**Log line contracts** (stdlib `log`, all prefixed `healer:`):

| Trigger | Format |
|---|---|
| Crash within budget | `healer: function=<id> attempt=<N>/<M> backoff=<duration>` |
| Crash beyond budget | `healer: function=<id> exceeded max attempts (<M>), giving up` |
| Successful redeploy | `healer: function=<id> redeployed instance=<id> (attempt <N>)` |
| `Spawn` returned error | `healer: function=<id> redeploy failed: <err>` |
| Non-`ErrNotFound` lookup error | `healer: function=<id> lookup failed: <err>` |
| `PutInstance` of stamped row failed | `healer: function=<id> could not update RestartCount: <err>` |

**Test coverage.** 9 tests in [healer_test.go](../internal/healer/healer_test.go) covering policy disabled, function not found, first-crash redeploy, max-attempts exceeded, failed-spawn-carries-attempt-forward (verifies increasing backoff), two-functions-independent, `Stop` cancels pending timers, function deleted during backoff, and `RestartCount` stamped on success.

---

## 4. Inter-Component Communication

This section traces what each subcommand actually does, in execution order. The numbered steps reference the calls in [cmd/agent/main.go](../cmd/agent/main.go).

### 4.1 `deploy --config <path>`

1. `mustCLIAgent()` opens the BoltDB at `~/uniedge-agent/uniedge.db` with a 200 ms lock timeout. On `store.ErrLocked`, prints `error: database is locked: agent daemon is running, send commands via socket instead` and exits 1.
2. `newAgent()` initialises the four collaborators (`store`, `portalloc.New(8080,9079)`, `cache.New(~/uniedge-cache)`, `vmm.New(~/uniedge-logs)`) and runs `reconcilePorts`: `store.ListInstances` → for each row whose `Status == "running"` and `HostPort ∈ [8080,9079]`, `ports.MarkUsed(HostPort)`. `agent.healer` is left nil.
3. `(*agent).deploy(configPath)` reads the JSON file, unmarshals into `config.FunctionConfig`, and validates `function_id != ""`, `image != ""`, `memory_mb > 0`, `cpu_shares > 0`. It then calls `(*agent).Spawn(fc)` and finally `fmt.Printf("deployed %s\tpid=%d\tport=%d\n", inst.InstanceID, inst.PID, inst.HostPort)` on success. Steps 4–13 below all happen inside `Spawn` and are reused by the daemon healer (§3.10, §4.4).
4. `cache.Has(fc.Image)` — if false, returns `image %q not in cache at %s`.
5. `generateInstanceID(fc.FunctionID)` — up to 100 attempts of `<function_id>-<4hex>`, each probed via `store.GetInstance` for collisions.
6. `ports.Allocate()` — lowest free port in `[8080,9079]`. On exhaustion the deploy aborts with `allocate port: %w`.
7. `store.PutFunction(fc)` — persists the function config so the daemon can later look up `Health` and `RestartPolicy` for this instance.
8. `cgroup.New(/sys/fs/cgroup/uniedge, <instanceID>).Create(MemoryMB+96, CPUShares)`. Writes `memory.max` and `cpu.max`.
9. `os.Open(cg.Path())` to obtain a directory FD on the cgroup directory.
10. `vmm.Boot(inst, ~/uniedge-cache/<image>, MemoryMB, "/bin/go-httpbin", WithCgroupFD(int(cgFD.Fd())))`. The QEMU argv is the one in §3.9, the child is born inside the cgroup, and stdout+stderr are appended to `~/uniedge-logs/<instanceID>.log`. The cgroup FD is closed immediately after `Boot` returns.
11. `waitForHTTP(port, fc.Health, 10s)` polls `http://localhost:<port><health.path or "/">` every 50 ms with a 200 ms per-request timeout. Returns nil on the first 2xx/3xx; on timeout, falls back to a single `net.DialTimeout` on `localhost:<port>` to disambiguate "TCP open but no HTTP" from "no TCP at all" in the error message.
12. On success: `inst.Status = "running"`, `inst.PID = cmd.Process.Pid`, `inst.CgroupPath = cg.Path()`, `store.PutInstance(inst)`, and `Spawn` returns the persisted `inst`. The CLI `deploy` then prints the `deployed ...` line; the healer instead stamps `inst.RestartCount = attempt+1` and writes the updated row.
13. On any failure between step 8 and step 12: `vmm.Shutdown(cmd)` (best-effort), `removeCgroupBestEffort(instanceID)`, `ports.Release(port)`, return error. The instance row is **not** persisted — the BoltDB invariant is "every `running` row was healthy at write time."

### 4.2 `status`

1. `mustCLIAgent()` (same as above).
2. `store.ListInstances()` — single bucket scan, JSON-decode each value into `config.Instance`.
3. Print the header `FUNCTION_ID\tINSTANCE_ID\tPID\tPORT\tSTATUS` and one tab-separated row per instance to stdout.

No filesystem or process operations.

### 4.3 `teardown --function <id>`

1. `mustCLIAgent()` (same as above).
2. `store.ListInstancesByFunction(functionID)` — full scan filtered in Go.
3. If the result is empty, prints `no instances for function %s` and returns 0.
4. For each instance: `os.FindProcess(inst.PID)`; on success, `vmm.Shutdown(&exec.Cmd{Process: proc})` (SIGTERM → 2 s poll → SIGKILL → 2 s poll). Errors are logged to stderr as `warn: shutdown ...` and the first one is captured.
5. `removeCgroupBestEffort(instanceID)` — `os.Remove` on the cgroup dir; ENOENT is silent, every other error logs `warn: remove cgroup ...` to stderr.
6. `ports.Release(inst.HostPort)` — in-memory only (the next `newAgent` will reconcile from disk anyway).
7. `store.DeleteInstance(inst.InstanceID)` — removes the row from the `instances` bucket.
8. `fmt.Printf("torn down %s\tpid=%d\tport=%d\n", ...)` to stdout.

The first captured error is returned at the end; one bad instance never blocks the others.

### 4.4 `run` (daemon mode)

1. `newAgent()` with **no** lock-timeout option — blocks on `bbolt.Open` until the file lock is acquired. After acquisition, `reconcilePorts` runs as in 4.1.
2. `monitor.New(1s, agent.handleExit)` and `health.New(agent.handleUnhealthy)` are constructed — no goroutines yet.
3. `ctx, cancel := context.WithCancel(context.Background())`, then `hl := healer.New(ctx, a, a.store)`. `defer cancel()` and `defer hl.Stop()` ensure the healer's pending timers are cancelled and the daemon's context is signalled on every exit path. `a.healer = hl` makes `handleExit` route crash events to the healer.
4. `reconcileInstances(mon, hc)` iterates `store.ListInstances()`:
   - Rows where `Status != "running"` are skipped.
   - For each `running` row, `vmm.IsRunning(inst.PID)` decides:
     - **Live PID**: `log.Printf("daemon: watching %s (pid %d port %d)", ...)`, `mon.Watch(instanceID, pid)`. Then `store.GetFunction(inst.FunctionID)`; if `IntervalSec > 0 && TimeoutSec > 0 && FailureThreshold > 0`, `hc.Start(inst, fc.Health)` (one health goroutine per instance).
     - **Dead PID**: `log.Printf("daemon: reconciled crash for %s (pid %d not running)", ...)`, set `inst.Status = "crashed"`, `store.PutInstance(inst)`, `ports.Release(inst.HostPort)`. No watcher, no health probe. **The healer is not invoked from the reconcile path** — crashes detected at startup do not trigger redeploys; only crashes detected at runtime do.
5. `signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)`, `log.Printf("daemon: ready, awaiting signal")`, then block on `<-sigCh`.
6. On signal: `log.Printf("daemon: received %v, stopping", sig)`, `mon.Stop()`, `hc.StopAll()`, then the deferred `hl.Stop()` and `cancel()` fire. **No `vmm.Shutdown` is called** — the QEMU children survive the daemon and are picked up by the next `run`. Pending healer timers die with the process; any still-`crashed` rows will be re-detected at the next startup but the healer does not act on them (per the previous bullet).

**Crash-event flow** (runtime, with the healer in the loop):

```
QEMU exits  ─►  monitor goroutine sees /proc/<pid>/status gone (≤ 1 s)
            ─►  agent.handleExit(instanceID, pid)
                  ├─ log "daemon: instance ... exit detected"
                  ├─ store.PutInstance(... Status: "crashed")
                  ├─ ports.Release(HostPort)
                  └─ a.healer.OnCrash(FunctionID, RestartCount)
                        ├─ store.GetFunction → bail if no policy or disabled
                        ├─ check budget → log "exceeded max attempts" if over
                        └─ time.AfterFunc(Backoff(attempt), fire)
                              └─ on timer: a.Spawn(fc) → succeed (stamp RestartCount) or
                                                          re-enter OnCrash with attempt+1
```

**Goroutines spawned by the daemon** (assuming N reconciled `running` instances, M of which have a non-zero `Health` config, K of which are currently in a healer backoff window):

| Goroutine | Owner | Loop | Communicates back via |
|---|---|---|---|
| One per watched PID | `monitor.Monitor` | `time.Ticker(1s)` ticks, calls `alive(pid)` which reads `/proc/<pid>/status` | `agent.handleExit(instanceID, pid)` |
| One per probed instance | `health.Checker` | `time.Ticker(IntervalSec)` ticks, GETs the health URL with `TimeoutSec` HTTP timeout | `agent.handleUnhealthy(instanceID)` |
| One per pending redeploy | `healer.Healer` (`time.AfterFunc`) | one-shot, fires after `Backoff(attempt)` | `(*agent).Spawn(fc)` directly |

Total goroutines while the daemon is running: 1 main + N PID watchers + M health probers + K pending healer timers + the runtime's signal handler.

`agent.handleExit` and `agent.handleUnhealthy` are simple synchronous BoltDB writes — they look up the instance row, flip `Status` to `crashed` or `unhealthy`, persist it, (on exit) release the port, and (on exit, when wired) call `a.healer.OnCrash(FunctionID, RestartCount)`. Both log every step through stdlib `log`.

**Daemon log substrings** (stable; emitted by [main.go](../cmd/agent/main.go) and [internal/healer/healer.go](../internal/healer/healer.go)):

| Substring | When |
|---|---|
| `daemon: watching <id> (pid <pid> port <port>)` | startup, live PID adopted |
| `daemon: reconciled crash for <id> (pid <pid> not running)` | startup, PID already dead |
| `daemon: ready, awaiting signal` | reconcile finished |
| `daemon: instance <id> (pid <pid>) exit detected` | runtime exit caught |
| `daemon: instance <id> unhealthy` | runtime health threshold crossed |
| `daemon: received <signal>, stopping` | signal handler |
| `healer: function=<id> attempt=<N>/<M> backoff=<duration>` | crash within budget; redeploy scheduled |
| `healer: function=<id> exceeded max attempts (<M>), giving up` | crash beyond budget |
| `healer: function=<id> redeployed instance=<id> (attempt <N>)` | redeploy succeeded |
| `healer: function=<id> redeploy failed: <err>` | `Spawn` returned an error |
| `healer: function=<id> lookup failed: <err>` | `store.GetFunction` returned non-`ErrNotFound` error |
| `healer: function=<id> could not update RestartCount: <err>` | post-success `PutInstance` failed |

### 4.5 Synchronisation between concurrent agent invocations

The agent has no socket and no internal locks beyond `portalloc`'s in-memory mutex. Cross-process serialisation is provided **entirely by BoltDB's file lock** on `~/uniedge-agent/uniedge.db` (`bbolt` uses `flock(LOCK_EX)` on Linux).

- The daemon (`run`) calls `store.Open(path)` with no timeout, so its `bbolt.Options.Timeout = 0`. This blocks indefinitely if another process holds the lock.
- CLI subcommands (`deploy`, `status`, `teardown`) call `store.Open(path, store.WithLockTimeout(200*time.Millisecond))`. On timeout, `bbolt` returns `bolt.ErrTimeout`, which `Open` translates to the sentinel `store.ErrLocked`. `mustCLIAgent` matches it via `errors.Is` and prints `error: database is locked: agent daemon is running, send commands via socket instead` then exits 1.

Implication: while the daemon is running, no CLI subcommand can succeed. The operator must stop the daemon first.

---

## 5. State and Persistence

| Artifact | Path | Format | Writer | Reader | On agent restart | On host reboot |
|---|---|---|---|---|---|---|
| BoltDB database | `~/uniedge-agent/uniedge.db` | bbolt file (3 buckets: `functions`, `instances`, `policies`) | `store.Put*` / `store.Delete*` from `deploy`, `teardown`, daemon callbacks (`handleExit`, `handleUnhealthy`, `reconcileInstances`), and the healer's `fire` (post-success `PutInstance` with stamped `RestartCount`) | `store.Get*` / `store.List*` from every subcommand and from `reconcilePorts`/`reconcileInstances`/`healer.OnCrash`/`healer.fire` | Survives. Reopened on next `newAgent`. Pending healer timers do not survive — re-detected `crashed` rows at startup are reconciled but **not** re-healed. | Survives (regular file under `$HOME`). |
| Per-VM stdout/stderr log | `~/uniedge-logs/<instance_id>.log` | Plain text, append-only | QEMU child (`cmd.Stdout = cmd.Stderr = logFile`) | Operator only (the agent never reads them) | Survives. New `Boot` reopens with `O_APPEND` and continues writing. | Survives. |
| Cgroup directory | `/sys/fs/cgroup/uniedge/<instance_id>/` | cgroup v2 interface files (`memory.max`, `cpu.max`, `cgroup.procs`, …) | `cgroup.Create` writes `memory.max` + `cpu.max`; the kernel populates `cgroup.procs` via `CLONE_INTO_CGROUP` at QEMU spawn | `agent.deploy` reads the FD on it; `removeCgroupBestEffort` rmdirs it on teardown | Survives if the QEMU child is still alive (the kernel pins it). The next `run` re-watches the existing PIDs. | **Lost.** `/sys/fs/cgroup` is tmpfs. The `uniedge` parent directory itself disappears. See §6.1. |
| Cgroup parent directory | `/sys/fs/cgroup/uniedge/` | cgroup v2 directory | Created out-of-band (by the operator or by `bench_full.sh`'s preflight); chowned to the agent's user so it can `mkdir` children | `cgroup.Create` writes its `cgroup.subtree_control` | n/a | **Lost** — must be recreated per host reboot. |
| Image cache | `~/uniedge-cache/<image>` | Unikraft kernel files | n/a (managed out of band; the agent never writes here) | `cache.Has` (`os.Stat`), `cache.Path` (string concat) | Untouched. | Survives. |
| In-memory port set | `portalloc.Allocator.used` | `map[int]struct{}` guarded by a `sync.Mutex` | `Allocate` / `Release` / `MarkUsed` | `Allocate` | Lost on every process exit. Repopulated by `reconcilePorts` on the next `newAgent` from the BoltDB rows. | n/a |

The `policies` bucket exists in the BoltDB schema (created by `Open`) but no code path in the agent writes to or reads from it.

---

## 6. Running the Agent

This section assumes the binary at `./uniedge-agent` has already been built, file caps have already been applied at least once with [scripts/setcap.sh](../scripts/setcap.sh), and `~/uniedge-cache/httpbingo_v1.0` is present. Working directory is the repo root unless otherwise noted.

### 6.1 Per-Boot and Per-Rebuild Prerequisites

#### After every host reboot — recreate the cgroup parent

`/sys/fs/cgroup/` is tmpfs. The `uniedge` parent directory and any per-instance children are wiped on reboot. The agent does not auto-create the parent. Recreate it before the first `deploy`:

```bash
sudo mkdir -p /sys/fs/cgroup/uniedge
sudo chown ubuntu:ubuntu /sys/fs/cgroup/uniedge
```

Verify:

```bash
ls -ld /sys/fs/cgroup/uniedge
# Expected: drwxr-xr-x  ... ubuntu ubuntu ... /sys/fs/cgroup/uniedge
```

If you forget, the first `deploy` fails inside `cgroup.Create` with an error wrapping `cgroup: mkdir /sys/fs/cgroup/uniedge/<id>: ...`.

#### After every `go build` of the agent — re-apply file caps

File capabilities live on the inode. A new binary file produced by `go build` has no caps regardless of the previous binary's. Re-apply with the helper script:

```bash
sudo bash scripts/setcap.sh
```

The script applies `cap_sys_admin,cap_dac_override+eip` to `./uniedge-agent` (override the path with `sudo bash scripts/setcap.sh /path/to/binary` if needed) and prints the resulting `getcap` line. Verify independently:

```bash
getcap ./uniedge-agent
# Expected: ./uniedge-agent cap_dac_override,cap_sys_admin=eip
```

If you forget, `deploy` fails during `vmm.Boot` with `vmm: start qemu-system-x86_64: ...` wrapping a permission-denied error from the `clone3` syscall (the cgroup-FD clone path needs both caps).

### 6.2 Running the Agent — One-Shot CLI Mode

| Command | Purpose |
|---|---|
| `./uniedge-agent deploy --config <path>` | Boot a unikernel from a JSON `FunctionConfig`. Required flag: `--config`. |
| `./uniedge-agent status` | Print one row per instance in the BoltDB. |
| `./uniedge-agent teardown --function <id>` | Stop and delete every instance for the given `function_id`. Required flag: `--function`. |
| `./uniedge-agent help` (or `-h`, `--help`) | Print the usage block to stderr. |

Exit codes (across every subcommand): `0` success, `1` runtime error (writes `error: ...` to stderr), `2` usage error.

#### `deploy --config <path>`

```bash
./uniedge-agent deploy --config test-deploy.json
```

What it does, end-to-end: §4.1.

Output on success (single line to stdout):

```
deployed httpbingo-a3f2	pid=12345	port=8080
```

(Tab-separated. The hex suffix is random.)

Blocking behavior: the call returns only after HTTP readiness succeeds or after the 10 s `deployReadyTimeout` elapses. Failure modes you can hit from the CLI:

| Symptom (stderr) | Cause |
|---|---|
| `error: database is locked: agent daemon is running, send commands via socket instead` | The `run` daemon is up. Stop it before running CLI subcommands (§6.3). |
| `error: image "..." not in cache at ...` | The path under `~/uniedge-cache/` is missing or not a regular file. |
| `error: invalid config: function_id, image, and memory_mb are required` | Required field missing or `memory_mb <= 0`. |
| `error: invalid config: cpu_shares must be > 0` | `cpu_shares` is missing or non-positive. |
| `error: allocate port: portalloc: no free ports in range` | All 1000 ports in `[8080, 9079]` are marked used. |
| `error: deploy failed readiness: port <port> not accepting connections within 10s` | QEMU did not bring up the listener inside 10 s. Inspect `~/uniedge-logs/<id>.log`. |
| `error: deploy failed readiness: port <port> accepts TCP but did not return HTTP 2xx/3xx within 10s` | TCP is open but the configured `health.path` did not return 2xx/3xx. |
| `error: create cgroup: ...` | The `/sys/fs/cgroup/uniedge` parent is missing or not writable by your user (§6.1). |

#### `status`

```bash
./uniedge-agent status
```

Output:

```
FUNCTION_ID	INSTANCE_ID	PID	PORT	STATUS
httpbingo	httpbingo-a3f2	12345	8080	running
```

The header is always present, even with zero instances. Columns are tab-separated; `awk '{print $4}' ` selects PORT.

`STATUS` values written by code: `starting` (transient — set just before the readiness wait, never persisted under that value), `running` (after readiness), `crashed` (set by `agent.handleExit` and `reconcileInstances` when a PID is gone), `unhealthy` (set by `agent.handleUnhealthy` when the health threshold is crossed).

#### `teardown --function <id>`

```bash
./uniedge-agent teardown --function httpbingo
```

Output: one line per instance:

```
torn down httpbingo-a3f2	pid=12345	port=8080
```

Or, if there are no instances for the function:

```
no instances for function httpbingo
```

Per-instance failures are non-fatal: `warn: ...` is logged to stderr and the loop continues. The first error encountered is returned as the process exit code (1) once every instance has been processed.

#### Worked example: deploy → status → curl → teardown

Using the repo-root `test-deploy.json`:

```json
{
  "function_id": "httpbingo",
  "image": "httpbingo_v1.0",
  "memory_mb": 64,
  "cpu_shares": 500,
  "health": {
    "path": "/",
    "port": 8080,
    "interval_sec": 5,
    "timeout_sec": 2,
    "failure_threshold": 3
  }
}
```

`restart_policy` is optional; an absent or `"enabled": false` policy means the daemon's healer ignores this function. To opt in, add the block before deploying — for example:

```jsonc
{
  "function_id": "httpbingo",
  "image":       "httpbingo_v1.0",
  "memory_mb":   64,
  "cpu_shares":  500,
  "health":      { "path": "/", "port": 8080, "interval_sec": 5, "timeout_sec": 2, "failure_threshold": 3 },
  "restart_policy": {
    "enabled":      true,
    "max_attempts": 5,
    "backoff_sec":  [1, 2, 5, 10, 30]
  }
}
```

Defaults (used when `max_attempts` is non-positive or `backoff_sec` is empty/omitted): `DefaultMaxAttempts = 5`, `DefaultBackoffSec = [1, 2, 5, 10, 30]` ([internal/config/restart.go](../internal/config/restart.go)). Indexing past the end of `backoff_sec` reuses the last element. The healer only acts in daemon mode (`./uniedge-agent run`); a CLI deploy of a config with `restart_policy` is functionally identical to one without — the policy is persisted into BoltDB so the next `run` can pick it up.

```bash
# 1. Deploy. Blocks ~1.4 s until httpbingo answers GET /.
./uniedge-agent deploy --config test-deploy.json
# stdout: deployed httpbingo-a3f2	pid=12345	port=8080

# 2. Inspect persisted state.
./uniedge-agent status
# FUNCTION_ID	INSTANCE_ID	PID	PORT	STATUS
# httpbingo	httpbingo-a3f2	12345	8080	running

# 3. Resolve the assigned host port. The hostfwd rule maps localhost:<PORT> → guest:8080.
PORT=$(./uniedge-agent status | awk 'NR>1 && $5=="running" {print $4; exit}')
echo "instance is on port $PORT"

# 4. Test the application. The httpbingo unikernel exposes the standard go-httpbin
#    endpoint set; the agent itself only probes "/", but anything httpbin offers works:

# 4a. Liveness — the same path the deploy readiness wait used.
curl -sS -o /dev/null -w "GET /  → HTTP %{http_code} in %{time_total}s\n" \
    "http://localhost:${PORT}/"

# 4b. Echo back the request headers the unikernel saw (proves request parsing works).
curl -sS "http://localhost:${PORT}/headers"

# 4c. Echo absolutely everything (method, headers, query, body, source IP) as JSON.
curl -sS -X POST -H 'Content-Type: application/json' \
     -d '{"hello":"unikraft"}' \
     "http://localhost:${PORT}/anything?from=uniedge"

# 4d. Status-code passthrough — useful to confirm error paths.
curl -sS -o /dev/null -w "%{http_code}\n" "http://localhost:${PORT}/status/418"
# expected: 418

# 4e. Concurrency smoke — fire 20 parallel GETs and count 200s.
seq 1 20 | xargs -n1 -P10 -I{} curl -sS -o /dev/null -w "%{http_code}\n" \
    "http://localhost:${PORT}/get" | sort | uniq -c
# expected: 20 200

# 5. Tear down. SIGTERM → 2s → SIGKILL fallback. Cgroup removed, port released, row deleted.
./uniedge-agent teardown --function httpbingo
# stdout: torn down httpbingo-a3f2	pid=12345	port=8080

# 6. Confirm gone.
./uniedge-agent status
# FUNCTION_ID	INSTANCE_ID	PID	PORT	STATUS
```

The `httpbingo` unikernel implements the [go-httpbin](https://github.com/mccutchen/go-httpbin) endpoint set — `/get`, `/post`, `/headers`, `/ip`, `/status/<code>`, `/delay/<n>`, `/anything`, `/redirect/<n>`, etc. The agent does not care which endpoint you hit; the deploy readiness probe only checks `health.path` (defaulting to `/`).

### 6.3 Running the Agent — Daemon Mode

```bash
./uniedge-agent run > /tmp/uniedge-daemon.log 2>&1 &
```

The daemon writes its own log via stdlib `log` (timestamped, to stderr). Redirecting both streams to a file makes the [§4.4](#44-run-daemon-mode) substrings greppable.

#### Graceful stop

```bash
kill -TERM %1                     # if started with the line above
# or, by name:
pkill -TERM -f "uniedge-agent run"
```

What survives a graceful stop:

- BoltDB (the lock is released immediately on process exit; `~/uniedge-agent/uniedge.db` is intact).
- Every QEMU child — `mon.Stop()` and `hc.StopAll()` close the worker channels but do **not** signal QEMU. Per-instance cgroups also remain (the kernel pins them as long as the QEMU PID is in `cgroup.procs`).
- Per-instance log files continue to be written by the surviving QEMU children.

The next `./uniedge-agent run` adopts every still-running instance via `reconcileInstances` (which calls `vmm.IsRunning(pid)` and `mon.Watch(...)` for each).

#### Forcible stop (`kill -9`)

```bash
pkill -KILL -f "uniedge-agent run"
```

QEMU children, the cgroup hierarchy, and BoltDB rows are unaffected. The OS releases the BoltDB file lock when the process is killed. Cleanup required: none in the data plane; if you also want to start fresh, see §6.5.

#### Daemon log line format

The daemon emits the substrings listed in [§4.4](#44-run-daemon-mode). Useful one-liners:

```bash
# Watch the daemon adopt instances at startup.
grep -E "watching|reconciled crash" /tmp/uniedge-daemon.log

# Watch live state transitions (monitor + health).
tail -F /tmp/uniedge-daemon.log | grep -E "exit detected|unhealthy"

# Watch the healer's redeploy lifecycle (only emitted for opt-in functions).
tail -F /tmp/uniedge-daemon.log | grep "^.*healer:"

# Confirm a no-policy function never triggers the healer.
grep -c "healer:" /tmp/uniedge-daemon.log   # expected: 0
```

### 6.4 Workflow: CLI Deploy + Daemon

Recommended sequence when the operator wants both lifecycle-management commands and ongoing supervision:

```bash
# 1. Deploy any instances you need while no daemon is running.
./uniedge-agent deploy --config test-deploy.json
./uniedge-agent deploy --config another-config.json
# ... etc.

# 2. Verify state.
./uniedge-agent status

# 3. Start the daemon. It reconciles everything in step 1 in one pass and
#    starts watching/probing every still-running PID.
./uniedge-agent run > /tmp/uniedge-daemon.log 2>&1 &

# 4. Confirm watchers are up.
grep "watching" /tmp/uniedge-daemon.log
grep "ready, awaiting signal" /tmp/uniedge-daemon.log
```

What fails if you try to run a CLI subcommand while the daemon is running: the CLI prints `error: database is locked: agent daemon is running, send commands via socket instead` and exits 1. To run a CLI subcommand again, stop the daemon first (§6.3).

### 6.5 Cleaning Up State

Complete clean-slate sequence. Every path here matches the constants/defaults in the source.

```bash
# 1. Stop the daemon (graceful, then force).
pkill -TERM -f "uniedge-agent run" 2>/dev/null
sleep 1
pkill -KILL -f "uniedge-agent run" 2>/dev/null

# 2. Kill every QEMU child the agent ever spawned.
pkill -KILL -f qemu-system-x86_64 2>/dev/null
sleep 1

# 3. Remove BoltDB. Next agent invocation recreates the file and the buckets.
rm -f ~/uniedge-agent/uniedge.db

# 4. Remove per-instance cgroups (kernel allows rmdir once cgroup.procs is empty).
rmdir /sys/fs/cgroup/uniedge/* 2>/dev/null

# 5. Remove per-instance log files.
rm -f ~/uniedge-logs/*.log
```

You do **not** need to remove `~/uniedge-cache/` or `/sys/fs/cgroup/uniedge/` itself — both are required for the next `deploy`.

### 6.6 Inspecting a Running Instance

```bash
# Pick the first running instance.
read -r INST PID PORT < <(./uniedge-agent status | awk 'NR>1 && $5=="running" {print $2, $3, $4; exit}')
echo "instance=$INST pid=$PID port=$PORT"

# Cgroup limits (set by cgroup.Create at deploy time).
cat /sys/fs/cgroup/uniedge/$INST/memory.max     # bytes; (memory_mb + 96) MiB
cat /sys/fs/cgroup/uniedge/$INST/cpu.max        # "<cpu_shares*1000> 1000000"

# Current resource usage.
cat /sys/fs/cgroup/uniedge/$INST/memory.current # bytes, kernel-accounted
cat /sys/fs/cgroup/uniedge/$INST/cgroup.procs   # PIDs in the cgroup (should contain $PID)

# QEMU process.
ps -o pid,pgid,rss,etime,cmd -p $PID

# Per-instance log (QEMU stdout+stderr, includes Unikraft serial output).
tail -n 50 ~/uniedge-logs/$INST.log

# Live HTTP probe from the host.
curl -sS http://localhost:$PORT/
```

### 6.7 Common Issues and Fixes

| Symptom | Likely cause | Fix |
|---|---|---|
| `error: database is locked: agent daemon is running, send commands via socket instead` (any CLI subcommand) | The `run` daemon owns the BoltDB lock; CLI's 200 ms `cliLockTimeout` expired. | Stop the daemon (§6.3) before running CLI subcommands. |
| `error: image "..." not in cache at /home/ubuntu/uniedge-cache/...` (deploy) | `cache.Has` returned false: the file is missing, is a directory, or is a symlink. | Make sure `~/uniedge-cache/<image>` is a regular file readable by the agent's user. |
| `error: invalid config: function_id, image, and memory_mb are required` (deploy) | One of the three required JSON fields is empty or `memory_mb <= 0`. | Fix the JSON. See §6.2 for the canonical `test-deploy.json`. |
| `error: invalid config: cpu_shares must be > 0` (deploy) | `cpu_shares` is missing or non-positive. | Set `cpu_shares` to a positive integer (the canonical config uses `500`). |
| `error: create cgroup: cgroup: mkdir /sys/fs/cgroup/uniedge/<id>: ...` (deploy) | `/sys/fs/cgroup/uniedge/` is missing (host was rebooted) or is not writable by your user. | Recreate it per §6.1. |
| `error: boot: vmm: start qemu-system-x86_64: ...` referring to `permission denied` (deploy) | The binary lost its file capabilities — usually because of a recent rebuild. | Re-run `sudo bash scripts/setcap.sh`. |
| `error: deploy failed readiness: port <p> not accepting connections within 10s` (deploy) | QEMU did not open the host-forwarded TCP listener inside the 10 s `deployReadyTimeout`. | Inspect `~/uniedge-logs/<instance_id>.log` — the unikernel either panicked or the wrong `-append` was used. |
| `error: deploy failed readiness: port <p> accepts TCP but did not return HTTP 2xx/3xx within 10s` (deploy) | The TCP listener is up but the configured `health.path` returned non-2xx/3xx (or hung past the 200 ms per-request HTTP timeout). | Try `curl -sS http://localhost:<p>/` against a different path, or fix `health.path` in the config. |
| `error: allocate port: portalloc: no free ports in range` (deploy) | All 1000 ports in `[8080,9079]` are reserved (rare; usually a leak). | Run `./uniedge-agent status` to find stale rows, then `teardown --function <id>` for each, or do a full reset (§6.5). |
| `warn: shutdown <id> (pid <pid>): ...` (teardown stderr) | `vmm.Shutdown` failed to send a signal or QEMU did not exit within `shutdownTimeout * 2`. | Verify the PID with `ps -p <pid>`; if it lingers, `kill -9 <pid>` manually then re-run `teardown`. |
| `warn: remove cgroup <id>: ...` (teardown stderr) | `os.Remove` on the cgroup directory failed for a reason other than ENOENT (typically `EBUSY` because `cgroup.procs` is non-empty). | Confirm QEMU exited (`pgrep -f qemu`); if it did not, `kill -9` it, then `rmdir /sys/fs/cgroup/uniedge/<id>` by hand. |
| Daemon log shows `daemon: reconciled crash for <id> (pid <pid> not running)` and the row is now `crashed` | The QEMU process exited while no daemon was running; `reconcileInstances` flipped the row at the next `run`. | Either redeploy (`./uniedge-agent deploy ...`) or `teardown` to clear the row. The agent does not auto-restart. |
| Daemon log shows `daemon: instance <id> unhealthy` | The HTTP health probe failed `failure_threshold` consecutive times. | Probe manually with `curl -sS http://localhost:<port><path>` and inspect `~/uniedge-logs/<id>.log`. The agent does not auto-recover. |
| Daemon log shows `healer: function=<id> exceeded max attempts (M), giving up` | The instance crashed `M` times in a row; the healer abandoned it. | Investigate the underlying crash via `~/uniedge-logs/<id>.log`. To re-arm the healer for this function, redeploy: the new instance starts at `RestartCount = 0`. |
| Daemon log shows `healer: function=<id> redeploy failed: <err>` | `Spawn` failed during a heal cycle — same failure modes as a CLI deploy (cache miss, port exhaustion, readiness timeout, cgroup error). | Resolve the underlying cause; the healer counts this attempt against the budget and will retry up to the next `Backoff(attempt+1)` window. |
| No `healer:` lines after a kill on a function that should be healed | Either the daemon was not running at the time of the crash, or the function's `restart_policy.enabled` is false / missing. | Confirm the daemon log shows `daemon: instance ... exit detected`; if so, dump the persisted function via `~/uniedge-agent/uniedge.db` and verify `restart_policy.enabled: true`. Note that crashes detected by `reconcileInstances` at daemon startup are **not** healed (per §4.4 step 4). |

---

## 7. Benchmark Comparison: UniEdge vs K3s

This section reports the recorded comparison between UniEdge and a K3s baseline on the same EC2 host. Numbers are from a run of [scripts/bench_full.sh](../scripts/bench_full.sh) on 2026-04-27 (17:41 → 18:02 UTC, wall 1232 s, `dry_run=false`); raw artifacts are in `~/results/full_eval/` and the aggregate is `~/results/full_eval/summary.json`.

**Host snapshot** (from `summary.json.host`): t3.medium, 2 vCPU (Intel Xeon E5-2686 v4 @ 2.30 GHz), 3909 MB RAM, kernel 6.17.0-1012-aws, `kvm_available: false`. Per CLAUDE.md, KVM is unavailable so QEMU runs in TCG software emulation.

### 7.1 Headline

UniEdge is dramatically lighter at idle, faster and far more predictable to deploy, and reaches ~7× more replicas on the same 4 GB host. K3s wins on mean crash-detection latency but with much higher variance, and the K3s number captures kubelet-detected unreadiness only — not a completed restart.

### 7.2 Per-criterion summary

| Criterion | UniEdge | K3s | Result |
|---|---:|---:|---|
| Idle RSS (orchestrator only) | 6,404 KB (~6.3 MB) | 401,364 KB (~392 MB) | UniEdge ~62× lighter |
| Per-instance footprint, n=5 | 90,497 KB mean (σ=178), cgroup `memory.current` | 4,602 KB mean (σ=39), in-pod `VmRSS` | not directly comparable — see §7.4 |
| Deploy latency p50, n=30 | 1358 ms (σ=1.1, max 1360) | 2521 ms (σ=726, max 5153) | UniEdge ~1.86× faster median, ~660× tighter spread |
| Deploy latency p99 | 1360 ms | 4728 ms | UniEdge ~3.5× lower |
| Density on 3909 MB host | 20/20 attempted succeeded; 3347 MB used at N=20 | 1, 3 succeeded; 5 failed (`scheduling failed`) | UniEdge cleared ~6.7× more replicas |
| Crash detection p50, n=20 | 1001 ms (σ=0.8) | 475 ms (σ=363) | K3s ~2.1× faster mean; UniEdge ~450× tighter |
| Crash detection p99 | 1002 ms | 1255 ms | UniEdge lower at the tail |

Success rates: deploy 100% / 100%; crash-detection 100% / 100%.

### 7.3 Reading the numbers

- **Idle footprint.** UniEdge daemon ≈ 6.3 MB RSS, K3s server ≈ 392 MB. K3s claims ~10% of total RAM before any workload runs.
- **Deploy latency.** UniEdge is dominated by the unikernel's deterministic ~1.36 s boot (consistent with the Day 1 raw-QEMU floor in `~/results/manual_deploy.csv`). The orchestrator adds essentially nothing measurable. K3s is ~1.2 s slower on average with a 13× larger standard deviation; tail latencies hit 5 s.
- **Density.** UniEdge cleared 1, 5, 10, and 20 replicas; at N=20, `free -m` showed 3347 MB used (still ~560 MB free). K3s cleared 1 and 3 but failed at N=5 with notes `scheduling failed` — `bench_full.sh`'s `k3s_density_failure_reason` classifies this as pods stuck `Pending`, i.e. the kubelet refused to schedule more on a 2 vCPU host given the manifest's CPU request.
- **Crash detection.** UniEdge's ~1 s mean is the agent's `monitorPollInterval = 1 * time.Second` ([cmd/agent/main.go:37](../cmd/agent/main.go#L37)) — the worker self-reports on the next tick after `kill -9`. The σ=0.8 ms confirms the polling is metronomic. K3s's kubelet uses kernel process events and is faster on average but with σ=363 ms and a tail of 1.25 s. The K3s measurement only captures `containerStatuses[0].ready=false`; UniEdge does not auto-restart, so neither figure includes recovery work.

### 7.4 Caveats

1. **Per-instance footprint asymmetry.** `bench_full.sh` reads `cgroup memory.current` for UniEdge (the entire QEMU host process: emulator + guest RAM + virtio buffers) but `VmRSS` of PID 1 inside the K3s pod (the application alone). The K3s number excludes containerd-shim and per-pod kubelet overhead. The smaller K3s number does **not** mean K3s uses less memory per workload. Density (`free -m` at N replicas) is the apples-to-apples view.
2. **No KVM** on t3.medium → QEMU runs in TCG software emulation. UniEdge boot times include this overhead; KVM hosts would be substantially faster.
3. **Single-host benchmark.** Both systems run on the same EC2 instance, never concurrently — `bench_full.sh` enforces a 10 s isolation settle between phases and aborts if either system is still running.
4. **K3s density ceiling here is scheduling, not OOM.** A larger host or a lower CPU request in the manifest would change the K3s density number.
5. **Crash-detection methodology** (verbatim from `summary.json.criteria.crash_detection.methodology`): T0 = instant `kill -9` was issued; T1 (UniEdge) = first appearance of `exit detected` for the killed instance ID in `/tmp/uniedge-bench-daemon.log` (poll 50 ms); T1 (K3s) = first poll where `kubectl get pod $POD -o jsonpath={.status.containerStatuses[0].ready}` returns `false` (poll 100 ms). Both timeouts: 10 s.

### 7.5 Reproducing

```bash
bash scripts/bench_full.sh              # full run (~20 min on this host)
bash scripts/bench_full.sh --dry-run    # reduced iterations, validation only
bash scripts/bench_full.sh --resume     # skip criteria whose CSVs are complete
bash scripts/bench_full.sh --criterion N   # run only criterion 1..5
```

Outputs land in `~/results/full_eval/`: one CSV per criterion plus `summary.json` and `run.log`.
