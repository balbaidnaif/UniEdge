# Day 2 — Monitoring, Health, Isolation

**Source of truth:** `CLAUDE.md`. This brief overrides the older plan (`UniEdge_FINAL_Plan_AWS.md` Day 2 section) where they conflict — see "Deviations" at the end.

**Prerequisite:** Day 1 complete and signed off (`day1_summary.md`). Read both `CLAUDE.md` and `day1_summary.md` before starting. The Day 1 API surface is the contract Day 2 builds on.

**Goal:** Agent becomes a long-running daemon. Detects QEMU crashes within ~1s. Polls per-instance health endpoints. Enforces memory and CPU limits via cgroup v2. Survives its own restart by reconciling state from BoltDB.

**Time estimate:** ~7–8 hours of focused work.

---

## Structural change introduced today

Day 1 is one-shot CLI. Day 2 introduces a **daemon mode**: `./uniedge-agent run` blocks indefinitely, hosting monitor and health goroutines. The existing `deploy`, `status`, `teardown` subcommands keep working as one-shot CLI invocations against the same BoltDB — they read/write the store but do **not** start the monitor/health loops. The daemon (when running) picks up new instances by polling the store every few seconds, or accepts them via a simple Unix socket / signal (decision below).

**Why now:** Monitor and health checkers need a process that lives long enough to observe state changes. CLI deploy returns after readiness — too short.

**Day 1 design preserved:** `Shutdown` still uses `/proc` polling (works across process boundaries). Reconciliation logic in `newAgent()` is unchanged but now also runs at daemon startup.

---

## Build order

### 1. `internal/cgroup/cgroup.go` (~2 hr)

Cgroup v2 wrapper. **No v1 fallback** — CLAUDE.md confirms v2 is the only path.

```go
package cgroup

type Cgroup struct {
    path string  // /sys/fs/cgroup/uniedge/
}

func New(root, instanceID string) *Cgroup
func (c *Cgroup) Create(memMB int, cpuShares int) error  // mkdir, write memory.max + cpu.max
func (c *Cgroup) Assign(pid int) error                   // echo PID > cgroup.procs
func (c *Cgroup) Remove() error                          // rmdir (requires no procs inside)
func (c *Cgroup) Path() string
```

Specifics:
- `Create` writes `memory.max` as `<memMB * 1024 * 1024>` (bytes, decimal)
- `Create` writes `cpu.max` as `<quota> <period>`. For `cpuShares=500`, write `500000 1000000` (50% of one CPU). Period stays at 1,000,000 µs.
- `Assign` writes the PID as a string to `cgroup.procs`
- `Remove` calls `os.Remove(c.path)` — fails if any PID is still inside (that's correct, caller must shutdown VM first)
- All file writes use `os.WriteFile` with mode 0644

**Tests** (`cgroup_test.go`):
- Skip if `/sys/fs/cgroup/uniedge/` is not writable (`testing.Skip`) — keeps tests passing in CI without this env
- Create → verify memory.max contents → Remove → verify dir gone
- Create with invalid (negative) memMB returns error
- Assign before Create returns error

**Wiring into VMM:** Add `cgroupPath string` parameter to `vmm.Boot`, OR wrap externally. **Recommendation: wrap externally** in `cmd/agent/main.go`. VMM stays clean; cgroup is composed:

```go
cg := cgroup.New("/sys/fs/cgroup/uniedge", inst.InstanceID)
if err := cg.Create(fc.MemoryMB, fc.CPUShares); err != nil { ... }
cmd, err := vmm.Boot(inst, imagePath, fc.MemoryMB, "/bin/go-httpbin")
if err := cg.Assign(cmd.Process.Pid); err != nil { ... }
inst.CgroupPath = cg.Path()
store.PutInstance(inst)
```

Note: there's a small race — QEMU runs unconfined for the few microseconds between Boot and Assign. Acceptable for v1. If it matters later, use `unshare(CLONE_NEWCGROUP)` or fork-into-cgroup, but not now.

### 2. `internal/monitor/monitor.go` (~2 hr)

Goroutine-per-PID watcher. Detects unexpected exits, fires a callback.

**Critical design:** Use `/proc/<pid>/status` polling, NOT `cmd.Wait()`. The daemon may inherit instances it didn't spawn (after its own restart) — `cmd.Wait()` would not work for those. This matches the `Shutdown` design from Day 1.

```go
package monitor

type ExitCallback func(instanceID string, pid int)

type Monitor struct {
    pollInterval time.Duration  // 1 second
    onExit       ExitCallback
    // internal: map[instanceID]*watcherState, sync.Mutex
}

func New(pollInterval time.Duration, onExit ExitCallback) *Monitor
func (m *Monitor) Watch(instanceID string, pid int) error  // spawn goroutine
func (m *Monitor) Unwatch(instanceID string)               // signal goroutine to stop
func (m *Monitor) Stop()                                   // stop all watchers
```

Each watcher goroutine:
- Polls `/proc/<pid>/status` every `pollInterval`
- Treats "directory missing" or `State:` line containing `Z` (zombie) or `X` (dead) as exit
- On exit: removes itself from the map, calls `onExit(instanceID, pid)` exactly once
- Respects a stop signal (use `context.Context` or a `chan struct{}`)

**Why 1 second poll:** The plan's "detect within ~1ms" was aspirational and would require `pidfd_open` + epoll (Linux 5.3+, fine on this kernel but adds complexity). 1-second polling is good enough for the recovery benchmark — we're competing against K3s pod restarts which take 5–15s, not microseconds. If you have time later, swap in `pidfd`.

**Tests** (`monitor_test.go`):
- Watch a `sleep 0.5` process, verify callback fires within 1.5s with the right instanceID
- Unwatch before exit, verify callback does NOT fire
- Watch 10 processes concurrently with `-race`

### 3. `internal/health/health.go` (~1.5 hr)

Per-instance HTTP health-poller goroutine. Tracks consecutive failures and fires a callback at threshold.

```go
package health

type UnhealthyCallback func(instanceID string)

type Checker struct {
    onUnhealthy UnhealthyCallback
    // internal: map[instanceID]*healthState, sync.Mutex
}

func New(onUnhealthy UnhealthyCallback) *Checker
func (c *Checker) Start(inst config.Instance, hc config.HealthConfig) error
func (c *Checker) Stop(instanceID string)
func (c *Checker) StopAll()
```

Each health goroutine:
- Sleeps `hc.IntervalSec` between probes
- Issues `GET http://localhost:<inst.HostPort><hc.Path>` with timeout `hc.TimeoutSec`
- 2xx/3xx → reset failure counter
- Anything else (timeout, non-2xx, connection refused) → increment failure counter
- When counter ≥ `hc.FailureThreshold`: call `onUnhealthy(instanceID)` once, then **stop** (no further probes — caller will tear down or restart)

`onUnhealthy` is invoked from the goroutine, must be non-blocking or short — Day 2's wiring just logs and marks status. Day 4 will replace it with the healer's restart logic.

**Tests** (`health_test.go`):
- `httptest.NewServer` returning 200 → callback never fires after several intervals
- `httptest.NewServer` returning 500 → callback fires after threshold intervals
- Server unreachable (closed listener) → callback fires after threshold

### 4. Daemon mode + wiring (`cmd/agent/main.go` updates) (~2 hr)

Add `run` subcommand:
./uniedge-agent run

Behavior:
- Open store (read-only contention with one-shot CLI? Actually BoltDB allows multiple readers but only one writer — this needs handling. **Decision:** the daemon owns the DB exclusively. While `run` is active, `deploy`/`status`/`teardown` should fail with a clear error: `database is locked: agent daemon is running, send commands via socket instead`. Day 3 introduces MQTT, which solves this properly. For Day 2, daemon-only is fine.)
- Read all instances from store at startup
- For each one with `Status=running`:
  - `MarkUsed` its port in the allocator
  - `monitor.Watch(instanceID, pid)` if `vmm.IsRunning(pid)`. If not running (the daemon was down when QEMU crashed), mark `Status=crashed` and skip.
  - `health.Start(inst, fc.Health)` (look up the FunctionConfig)
- Block on `signal.Notify(SIGINT, SIGTERM)`. On signal: `monitor.StopAll()`, `health.StopAll()`, close store, exit 0. **Do not** kill QEMU processes — they survive the daemon. The next `run` reconciles them.

Wire callbacks:
- `monitor.onExit`: log, set instance status to `crashed` in store, release its port
- `health.onUnhealthy`: log, set instance status to `unhealthy` in store. (Day 4's healer will react.)

**Modify `deploy`** to (a) check if daemon is running by trying to take the BoltDB write lock, (b) if daemon is running, return the locked-error immediately. There's no IPC yet — that's Day 3.

This is awkward but honest about the seam. Day 3 fixes it with MQTT.

### 5. Footprint measurement (~30 min)

Run with one instance deployed, measure:

```bash
# Start daemon in background
./uniedge-agent run > /tmp/uniedge-daemon.log 2>&1 &
DAEMON_PID=$!
sleep 2

# Deploy via the daemon's auto-pickup? No — daemon doesn't watch the store yet.
# Workaround for Day 2: stop daemon, deploy via CLI, restart daemon (it reconciles).

kill $DAEMON_PID
./uniedge-agent deploy --config test-deploy.json
./uniedge-agent run > /tmp/uniedge-daemon.log 2>&1 &
DAEMON_PID=$!
sleep 5

# Now measure
{
  echo "=== UniEdge (1 instance) ==="
  echo "Agent RSS (KB): $(ps -o rss= -p $DAEMON_PID)"
  QEMU_PID=$(pgrep -f qemu-system-x86_64 | head -1)
  echo "QEMU RSS (KB): $(ps -o rss= -p $QEMU_PID)"
  echo "Cgroup memory.current: $(cat /sys/fs/cgroup/uniedge/httpbingo-*/memory.current 2>/dev/null)"
  echo "Total RSS (KB): $(($(ps -o rss= -p $DAEMON_PID) + $(ps -o rss= -p $QEMU_PID)))"
} >> ~/results/uniedge_footprint.txt

# Cleanup
kill $DAEMON_PID
./uniedge-agent teardown --function httpbingo
```

For K3s comparison (run separately, after stopping the agent):

```bash
sudo systemctl start k3s
sleep 30  # K3s needs time to settle
sudo k3s kubectl apply -f ~/baseline-container/k3s-deploy.yaml
sleep 15  # pod to start

{
  echo "=== K3s + 1 pod ==="
  echo "K3s server RSS (KB): $(ps -o rss= -p $(pgrep -f 'k3s server'))"
  CONTAINERD_RSS=$(ps -o rss= -C containerd-shim-runc-v2 2>/dev/null | awk '{s+=$1}END{print s}')
  echo "containerd-shim RSS (KB): ${CONTAINERD_RSS:-0}"
  POD_RSS=$(sudo k3s kubectl top pod sensor-function-... --no-headers 2>/dev/null | awk '{print $3}' || echo "N/A")
  echo "Pod working set: $POD_RSS"
} >> ~/results/k3s_footprint.txt

sudo k3s kubectl delete -f ~/baseline-container/k3s-deploy.yaml
sudo systemctl stop k3s
```

Save script as `scripts/measure_footprints.sh`.

---

## Day 2 Checkpoint

All of these must pass:

```bash
cd ~/uniedge-agent

# Build and unit-test
GOTOOLCHAIN=local go build -o uniedge-agent ./cmd/agent/
GOTOOLCHAIN=local go test ./...
GOTOOLCHAIN=local go test -race ./internal/monitor/ ./internal/health/

# Cgroup creation works end-to-end
./uniedge-agent deploy --config test-deploy.json
INST_ID=$(./uniedge-agent status | tail -1 | awk '{print $2}')
ls /sys/fs/cgroup/uniedge/$INST_ID/                  # cgroup dir exists
cat /sys/fs/cgroup/uniedge/$INST_ID/memory.max       # 67108864 (64M in bytes)
cat /sys/fs/cgroup/uniedge/$INST_ID/cgroup.procs     # contains the QEMU PID

# Daemon detects crash
./uniedge-agent run > /tmp/d.log 2>&1 &
sleep 2
QEMU_PID=$(pgrep -f qemu-system-x86_64 | head -1)
kill -9 $QEMU_PID
sleep 3                                              # >1s poll interval
grep -i "crashed\|exit" /tmp/d.log                   # log shows detection
kill %1                                              # stop daemon
./uniedge-agent status                               # status shows "crashed"

# Cleanup
./uniedge-agent teardown --function httpbingo
ls /sys/fs/cgroup/uniedge/                          # empty (cgroup removed)

# Daemon survives its own restart
./uniedge-agent deploy --config test-deploy.json
./uniedge-agent run > /tmp/d.log 2>&1 &
sleep 2
kill -TERM %1                                        # graceful shutdown
wait
pgrep -f qemu-system-x86_64                          # QEMU still alive
./uniedge-agent run > /tmp/d2.log 2>&1 &
sleep 2
grep -i "reconcil\|watching" /tmp/d2.log             # daemon picked up the orphan
kill %1
./uniedge-agent teardown --function httpbingo

# Footprints recorded
bash scripts/measure_footprints.sh
cat ~/results/uniedge_footprint.txt
cat ~/results/k3s_footprint.txt
```

---

## What to report when done

1. `~/results/uniedge_footprint.txt` and `~/results/k3s_footprint.txt` contents
2. Total UniEdge RSS (agent + 1 QEMU + cgroup overhead) vs K3s RSS (k3s + containerd + pod)
3. Output of the daemon-restart-recovery sequence (the second `grep -i reconcil`)
4. Any deviations from CLAUDE.md or this brief, with rationale

---

## Deviations from `UniEdge_FINAL_Plan_AWS.md` Day 2 (intentional)

1. **Monitor uses `/proc` polling, not `cmd.Wait()`.** Day 1 already established this for `Shutdown`. Same reason: works across process boundaries when the daemon is restarted.
2. **Cgroup creation lives in `cmd/agent/main.go`, not embedded in `vmm.Boot`.** Keeps VMM dependency-free (it's already tested with 14 unit tests). Composition over coupling.
3. **No cgroup v1 fallback.** CLAUDE.md confirms v2. Removing dead code.
4. **Daemon mode (`./uniedge-agent run`) introduced in this day, not Day 3.** Required to host the monitor and health goroutines. The plan was implicit about when daemonization happens.
5. **Daemon-only DB writes.** Until MQTT (Day 3), one-shot `deploy`/`teardown` while the daemon is running fails fast with a clear error. The plan didn't address concurrent CLI + daemon access to BoltDB.

---

## Known TODOs deferred to later days

- **No healer.** `monitor.onExit` only marks status; it doesn't restart. Day 4.
- **No restart-count threshold / crash-loop detection.** Day 4.
- **No IPC between CLI and daemon.** Day 3 introduces MQTT, which makes this moot.
- **No first-class daemon supervisor (systemd unit).** Day 5 if time permits.
- **`signal 0` / `pidfd` upgrades for monitor.** Optional, only if 1-second poll resolution becomes a bottleneck in benchmarks.

---

## Known gotchas

- `cgroup.Remove` fails if PIDs still inside — always `Shutdown` the VM first
- `memory.max` value is **bytes**, not MB. Convert: `memMB * 1024 * 1024`
- `cpu.max` line format is `<quota> <period>`, space-separated, single line. No newline embedded
- BoltDB single-writer lock — daemon and CLI cannot both have the DB open for writing. The daemon-only-writer convention is enforced manually until MQTT arrives
- If `kill -9` on the daemon during shutdown, monitor goroutines die mid-flight, instances may stay in inconsistent state. Use SIGTERM
- Race window: a few hundred microseconds between QEMU `exec.Start` and `cgroup.Assign`. Acceptable; documented
- t3.medium has 4GB RAM; running `k3s + agent + QEMU + go test` simultaneously may OOM. Footprint script stops the agent before starting K3s
