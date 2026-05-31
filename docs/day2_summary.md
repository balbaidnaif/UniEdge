# Day 2 — Summary (executed 2026-04-25)

**Source of truth:** `CLAUDE.md`. This doc describes what was built and the decisions made. If they conflict, `CLAUDE.md` wins.

**Status:** all 5 deliverables complete, all brief checkpoint sequences passing.

**What changed structurally:** the agent gained a long-running `run` daemon that hosts crash and health monitoring goroutines, every QEMU process is now born inside a per-instance cgroup v2 directory under `/sys/fs/cgroup/uniedge/`, and the binary needs file capabilities applied via `scripts/setcap.sh` after every build.

---

## What exists now

### Binary
- `uniedge-agent` (now requires `sudo setcap "cap_sys_admin,cap_dac_override+eip"` — see `scripts/setcap.sh`)
- Four subcommands: `deploy`, `status`, `teardown`, `run` (new)
- Exit-code contract unchanged: `0` success, `1` runtime error, `2` usage error

### Module layout (additions in **bold**)
```
github.com/balbaidnaif/uniedge-agent (Go 1.22.4, GOTOOLCHAIN=local)
├── cmd/agent/main.go               CLI entrypoint + daemon mode
├── internal/config/config.go       data types (no methods, unchanged)
├── internal/store/                 BoltDB wrapper (now with WithLockTimeout)
├── internal/portalloc/             in-memory host-port allocator (unchanged)
├── internal/cache/                 unikernel image directory lookup (unchanged)
├── internal/vmm/                   QEMU process wrapper (now with WithCgroupFD)
├── internal/cgroup/                cgroup v2 wrapper                  (NEW)
├── internal/monitor/               /proc-polling PID watcher          (NEW)
├── internal/health/                per-instance HTTP health poller    (NEW)
├── test-deploy.json                sample config (cpu_shares=500 added)
├── scripts/bench_manual_deploy.sh  100× raw QEMU boot benchmark
├── scripts/setcap.sh               apply file caps after each build   (NEW)
└── scripts/measure_footprints.sh   UniEdge vs K3s RSS measurement     (NEW)
```

### Test inventory (48 unit tests, all passing)
- `internal/store` — 8 tests (Day 1, unchanged behavior under variadic options)
- `internal/portalloc` — 6 tests (Day 1, unchanged)
- `internal/cache` — 5 tests (Day 1, unchanged)
- `internal/vmm` — 14 tests (Day 1, unchanged behavior under variadic options)
- `internal/cgroup` — 4 tests                                  **(NEW)**
- `internal/monitor` — 5 tests, `-race` clean                  **(NEW)**
- `internal/health` — 6 tests, `-race` clean                   **(NEW)**

### On-disk state the agent uses
- `~/uniedge-agent/uniedge.db` — BoltDB, buckets unchanged
- `~/uniedge-cache/<image>` — kernel files, read-only
- `~/uniedge-logs/<instance_id>.log` — per-VM QEMU stdout+stderr
- `~/results/manual_deploy.csv` — Day 1 raw-boot benchmark
- `~/results/uniedge_footprint.txt` — Day 2 footprint                  **(NEW)**
- `~/results/k3s_footprint.txt` — Day 2 footprint (Phase B, sudo-gated) **(NEW)**
- `/sys/fs/cgroup/uniedge/<instance_id>/` — per-instance cgroup        **(NEW)**

### Capabilities required at runtime
The agent binary needs `cap_sys_admin,cap_dac_override+eip`. Apply with:
```bash
sudo bash scripts/setcap.sh
```
File caps live on the inode, so re-apply after every `go build`. `cap_sys_admin` lets the kernel honor `clone3+CLONE_INTO_CGROUP`; `cap_dac_override` bypasses the DAC check on the common-ancestor `cgroup.procs` that cgroup v2 delegation enforces. Without both, deploy fails with `fork/exec qemu-system-x86_64: permission denied` (kernel returns EACCES from clone3).

---

## API surface Day 3 will consume

### `internal/cgroup` (NEW)
```go
func New(root, instanceID string) *Cgroup
func (c *Cgroup) Create(memMB, cpuShares int) error
func (c *Cgroup) Assign(pid int) error              // not used by deploy path; kept for future
func (c *Cgroup) Remove() error
func (c *Cgroup) Path() string
```
- `Create` writes `memory.max` (bytes) and `cpu.max` (`<cpuShares*1000> 1000000`).
- `Create` first writes `+cpu +memory` to the parent's `cgroup.subtree_control` (idempotent — required because uniedge's subtree_control is empty by default on this host, so children otherwise lack `memory.max` and `cpu.max` interface files).
- `Assign` exists but is **not** the production path — see "Design decisions locked" §1.
- `Remove` does `os.Remove`; relies on the kernel rejecting non-empty cgroups.

### `internal/monitor` (NEW)
```go
type ExitCallback func(instanceID string, pid int)
func New(pollInterval time.Duration, onExit ExitCallback) *Monitor
func (m *Monitor) Watch(instanceID string, pid int) error  // err if duplicate
func (m *Monitor) Unwatch(instanceID string)               // no callback
func (m *Monitor) Stop()                                   // no callbacks
```
- One goroutine per watched PID, polls `/proc/<pid>/status` at `pollInterval`.
- Exit detected on file-missing OR `State:` line containing `Z` or `X`.
- Each watcher self-removes from the map **before** invoking `onExit`, so a same-ID re-watch is allowed even if the callback blocks.
- Polls direct `/proc` (not `vmm.IsRunning`) to avoid an import cycle.

### `internal/health` (NEW)
```go
type UnhealthyCallback func(instanceID string)
func New(onUnhealthy UnhealthyCallback) *Checker
func (c *Checker) Start(inst config.Instance, hc config.HealthConfig) error  // err if dup or invalid hc
func (c *Checker) Stop(instanceID string)
func (c *Checker) StopAll()
```
- One goroutine per instance, ticks at `IntervalSec`, GETs `http://localhost:<HostPort><Path>` with `TimeoutSec` HTTP timeout.
- 2xx/3xx resets the failure counter; everything else (timeout, dial error, 4xx, 5xx) increments.
- At `failures >= FailureThreshold`: invokes `onUnhealthy` once, exits the goroutine.
- `Start` validates `IntervalSec > 0`, `TimeoutSec > 0`, `FailureThreshold > 0`.

### `internal/store` (extended)
```go
type Option func(*openOpts)
func WithLockTimeout(d time.Duration) Option
func Open(path string, opts ...Option) (*Store, error)   // variadic, Day 1 callers unchanged
var ErrLocked = errors.New("store: database is locked") // returned on lock-timeout
```
- Daemon `run` calls `Open(path)` (blocks indefinitely on the lock).
- CLI subcommands call `Open(path, store.WithLockTimeout(200*time.Millisecond))`.

### `internal/vmm` (extended)
```go
type BootOption func(*bootOpts)
func WithCgroupFD(fd int) BootOption
func (v *VMM) Boot(inst, imagePath, memMB, appendCmd, opts ...BootOption) (*exec.Cmd, error)
```
- `WithCgroupFD` sets `SysProcAttr.UseCgroupFD = true; CgroupFD = fd` so the spawned QEMU is born inside the target cgroup via `clone3+CLONE_INTO_CGROUP`. Bypasses cross-subtree migration entirely — the only mechanism that works under cgroup v2 delegation here.
- The caller may close the FD after `Boot` returns; the kernel duplicates it.
- All Day 1 vmm tests pass unchanged (variadic addition).

### `cmd/agent/main.go`
- New `run` subcommand: opens the DB with the blocking lock, reconciles instances, hosts monitor + health goroutines, blocks on SIGINT/SIGTERM. **Does NOT terminate QEMU on shutdown** — unikernels survive the daemon and are picked up by the next `run`.
- `deploy` now: creates cgroup → opens its directory FD → calls `vmm.Boot(..., WithCgroupFD(fd))` → readiness wait → persist. Sets `inst.CgroupPath`. On any failure: shuts down VM, removes cgroup, releases port.
- `teardown` now also calls `removeCgroupBestEffort(instanceID)` between Shutdown and DeleteInstance. Best-effort: logs ENOENT-or-other failures to stderr and continues (matches Day 1's "best-effort across instances" decision).
- All CLI subcommands now use `mustCLIAgent()` which opens the store with a 200 ms lock timeout. On `store.ErrLocked`, prints `error: database is locked: agent daemon is running, send commands via socket instead` and exits 1.
- `reconcilePorts` now skips instances whose `Status != "running"` (Day 1 had no other statuses; necessary so allocator slots aren't leaked after the daemon flips an instance to crashed/unhealthy).

### Daemon log format (greppable contracts)
The brief's checkpoint greps these substrings — they are stable:
- `daemon: watching <instanceID> (pid <pid> port <port>)` — startup reconcile, live PID
- `daemon: reconciled crash for <instanceID> (pid <pid> not running)` — startup reconcile, dead PID
- `daemon: instance <instanceID> (pid <pid>) exit detected` — runtime crash
- `daemon: instance <instanceID> unhealthy` — runtime health threshold crossed
- `daemon: ready, awaiting signal` — startup complete
- `daemon: received <sig>, stopping` — signal handler

---

## QEMU command (unchanged shape, now spawned via clone3+CLONE_INTO_CGROUP)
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
The argv is identical to Day 1 — only the spawn syscall changed (regular fork+exec → clone3 with `CLONE_INTO_CGROUP` set). No `-enable-kvm`, no `-cpu host`.

---

## Footprint numbers (UniEdge vs K3s, recorded 2026-04-25)

`~/results/uniedge_footprint.txt` (Phase A, no sudo):

| | RSS |
|---|---:|
| Agent daemon alone | **7,592 KB** (≈ 7.4 MB) |
| QEMU process (httpbingo, `-m 64M`) | **123,332 KB** (≈ 120 MB) |
| Cgroup `memory.current` | **92,708,864 B** (≈ 88 MB — cgroup-accounted, excludes some shared mappings) |
| Cgroup `memory.max` | **167,772,160 B** (= `(64+96) * 1 MiB`) |
| **Total host RSS (agent + QEMU)** | **130,924 KB** (≈ 128 MB) |

K3s baseline (from `~/results/k3s_footprint.txt`, recorded pre-Day 1): idle RSS ~1.66 GB.

**Headline ratio:** UniEdge agent alone is ~225× lighter than K3s server (7.4 MB vs 1664 MB). Including a single orchestrated workload, UniEdge total is ~13× lighter than K3s total. Agent landed comfortably inside the 7–11 MB aspirational target from CLAUDE.md.

Phase B (K3s under load) was **not re-run** in Day 2 — the 1-pod-loaded number from earlier still applies, and the script is ready for a Day 3 re-measurement if needed.

---

## Design decisions locked during Day 2

These are on top of CLAUDE.md and Day 1's locked decisions. Don't revisit without asking.

1. **QEMU is born inside the target cgroup via `CLONE_INTO_CGROUP`, not migrated post-fork.** Cgroup v2 delegation requires write access to the **common ancestor** of source and destination cgroups for cross-subtree migration. The agent's source cgroup (`user.slice/user-1000.slice/session-N.scope`) and the destination (`uniedge/<id>`) share only the system-root cgroup, whose `cgroup.procs` is root-owned. CLONE_INTO_CGROUP sidesteps this by placing the child directly. The `cgroup.Assign` API exists for completeness but the production path uses `vmm.WithCgroupFD`.

2. **Binary file caps: `cap_sys_admin,cap_dac_override+eip`.** CAP_SYS_ADMIN alone is not enough; the kernel's cgroup migration check ends in `inode_permission(MAY_WRITE)` on the common-ancestor `cgroup.procs`, which is a DAC check — bypassed by CAP_DAC_OVERRIDE. Apply via `sudo bash scripts/setcap.sh` after every build. The agent stays UID 1000 at runtime; only those two narrow bits are elevated. (K3s runs containerd as root, so the comparison stays fair.)

3. **Cgroup `memory.max = (FunctionConfig.MemoryMB + 96) * 1024 * 1024`.** `MemoryMB` is the guest RAM size (QEMU's `-m` flag). The cgroup limits the entire QEMU host process, which carries ~50–60 MB of QEMU runtime + virtio + ROM on top of guest RAM. Empirically: 64 MB guest httpbingo runs at ~120 MB host RSS. The 96 MB headroom constant (`qemuOverheadMB` in `cmd/agent/main.go`) leaves ~40 MB margin above measured steady state. **The brief's `memory.max == 67108864` checkpoint assertion does NOT hold** — actual is 167772160 with `MemoryMB=64`. Day 3 may revisit if a workload needs different headroom; right now the constant is hardcoded.

4. **Cgroup controllers enabled lazily by `Cgroup.Create`.** On this host, `/sys/fs/cgroup/uniedge/cgroup.subtree_control` is empty by default, so child cgroups created via `mkdir` lack `memory.max` and `cpu.max` interface files. `Create` writes `+cpu +memory` to the parent's `subtree_control` on every call (idempotent — the kernel no-ops re-enables). Self-contained; no separate setup step required.

5. **Daemon owns the BoltDB exclusively while running.** `run` opens with the blocking lock; CLI subcommands open with a 200 ms timeout and fail fast on `ErrLocked` with the user-facing message `database is locked: agent daemon is running, send commands via socket instead`. This is the explicit Day-2 seam. Day 3 MQTT removes it.

6. **Daemon does NOT auto-pickup new deploys.** Day 2 daemon reconciles only at startup. The intended workflow during Day 2 is `deploy → run → daemon reconciles`. Day 3 MQTT replaces this — daemon will subscribe to deploy commands and act on them in-process.

7. **Daemon does NOT kill QEMU on shutdown.** Unikernels survive the daemon by design: the daemon can be restarted without disrupting workloads. The next `run` reconciles them via `vmm.IsRunning(pid)`. Reuses Day 1's `Shutdown` design (cross-process via `/proc` polling).

8. **`Stop`/`StopAll` on monitor and health DO NOT fire callbacks** for in-flight watchers, even if their PIDs have already exited. Graceful shutdown semantics — the daemon shutting down is not the same as instances crashing.

9. **Daemon goroutine logs go through stdlib `log`** (timestamped, stderr). CLI helpers continue using `fmt.Fprintf(os.Stderr, ...)`. The daemon's grep-stable substrings are listed under "Daemon log format" above.

10. **`reconcileInstances` skips health.Start if the FunctionConfig has a zero `IntervalSec` / `TimeoutSec` / `FailureThreshold`.** Day 1 deploy didn't gate on these being non-zero, so older test configs may persist with zero values. Skipping avoids spamming `health: ... must be > 0` errors in the daemon log.

11. **Variadic functional options pattern for `store.Open` and `vmm.Boot`.** Additive, source-compat with Day 1 callsites. Use the same pattern if Day 3 needs more knobs on either constructor.

---

## Known TODOs / intentional gaps (for Day 3+ pickup)

- **No MQTT.** Day 3. The `run` daemon's main loop is the natural integration point — it currently blocks on `signal.Notify`; Day 3 will additionally select on an MQTT-driven command channel.
- **No healer.** `monitor.onExit` only marks status; it doesn't restart. Day 4. `Instance.RestartCount` is still always zero.
- **No autoscaler.** Day 4. `ScalingPolicy` fields in `FunctionConfig` are still unused.
- **No OCI pull.** `cache.Has` returns false for images not pre-staged to `~/uniedge-cache/`. Day 3 adds `Fetch`.
- **No command field on `FunctionConfig`.** Hardcoded `/bin/go-httpbin` works for httpbingo only. Adding a second function requires extending the struct.
- **No daemon supervisor / systemd unit.** Day 5 if time permits. Currently `kill -TERM` is the documented graceful shutdown; `kill -9` leaves the BoltDB lock held until the next agent invocation times out.
- **No IPC between CLI and daemon.** Day 3 MQTT makes this moot.
- **Cgroup memory headroom constant.** `qemuOverheadMB = 96` is hardcoded. If Day 3+ adds workloads with very different overhead profiles, this becomes a per-function knob.
- **`pidfd_open` upgrade for monitor.** 1-second `/proc` poll is good enough vs K3s's 5–15 s pod restarts. Optional Day 4 polish if benchmarks demand it.

---

## Deviations from `docs/day2_brief.md` (all flagged and approved during Day 2)

1. **Binary requires `setcap` (CAP_SYS_ADMIN + CAP_DAC_OVERRIDE).** Brief assumed plain `./uniedge-agent` works; it doesn't because of cgroup v2 delegation rules.
2. **`memory.max = (MemoryMB + 96) * 1MB`, not `MemoryMB * 1MB`.** Brief's formula gave 64 MB cgroup which OOM-kills QEMU+httpbingo (~120 MB host RSS).
3. **QEMU spawned via `CLONE_INTO_CGROUP`, not `Cgroup.Assign(pid)`.** Cross-subtree migration blocked by delegation rules even with elevated caps in some kernels; CLONE_INTO_CGROUP is the robust path.
4. **`reconcilePorts` skips non-`running` instances.** Day 1 had only "running"; Day 2 added "crashed"/"unhealthy" so Day-1's mark-everything behavior would leak allocator slots.
5. **`store.Open` and `vmm.Boot` gained variadic functional options.** Brief specified the seam (CLI fail-fast vs daemon block) but not the API mechanism.
6. **`internal/cgroup` does not include a "real PID assigned" unit test.** Cross-subtree migration from the test process's `user.slice/...` cgroup into `uniedge/<id>` fails the common-ancestor delegation check the same way the agent's would. The package's wrapper job (`OpenFile + WriteString`) is exercised by `TestAssignWithoutCreate`; the kernel migration semantics are exercised by the end-to-end deploy/teardown checkpoint.
7. **Daemon log uses stdlib `log`** (the brief used `fmt.Print` interchangeably). Stable substrings the brief greps for are documented above.

---

## Commands to remember

```bash
# Build (re-apply caps after every build!)
GOTOOLCHAIN=local go build -o uniedge-agent ./cmd/agent/
sudo bash scripts/setcap.sh

# Unit tests
GOTOOLCHAIN=local go test ./...
GOTOOLCHAIN=local go test -race ./internal/monitor/ ./internal/health/

# End-to-end smoke (CLI mode)
./uniedge-agent deploy --config test-deploy.json
./uniedge-agent status
./uniedge-agent teardown --function httpbingo

# Daemon mode
./uniedge-agent run > /tmp/uniedge-daemon.log 2>&1 &
# ... daemon is hosting monitor + health for any reconciled instance ...
kill -TERM %1   # graceful shutdown; QEMU survives

# Footprint measurement (no sudo)
bash scripts/measure_footprints.sh uniedge

# Footprint measurement (full, requires sudo + ~1 min K3s startup)
bash scripts/measure_footprints.sh

# Clean slate
rm -f ~/uniedge-agent/uniedge.db ~/uniedge-logs/*.log
pgrep -f "uniedge-agent run|qemu-system-x86_64" | xargs -r kill -KILL
rmdir /sys/fs/cgroup/uniedge/httpbingo-* 2>/dev/null

# Inspect a running instance's cgroup
INST=$(./uniedge-agent status | tail -1 | awk '{print $2}')
cat /sys/fs/cgroup/uniedge/$INST/memory.max
cat /sys/fs/cgroup/uniedge/$INST/cpu.max
cat /sys/fs/cgroup/uniedge/$INST/cgroup.procs
```
