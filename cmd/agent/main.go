package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/balbaidnaif/uniedge-agent/internal/cache"
	"github.com/balbaidnaif/uniedge-agent/internal/cgroup"
	"github.com/balbaidnaif/uniedge-agent/internal/config"
	"github.com/balbaidnaif/uniedge-agent/internal/healer"
	"github.com/balbaidnaif/uniedge-agent/internal/health"
	"github.com/balbaidnaif/uniedge-agent/internal/monitor"
	"github.com/balbaidnaif/uniedge-agent/internal/portalloc"
	"github.com/balbaidnaif/uniedge-agent/internal/store"
	"github.com/balbaidnaif/uniedge-agent/internal/vmm"
)

const (
	portMin             = 8080
	portMax             = 9079
	instanceIDAttempts  = 100
	deployReadyTimeout  = 10 * time.Second
	deployReadyPoll     = 50 * time.Millisecond
	httpbingoAppendCmd  = "/bin/go-httpbin" // Day 1 only; FunctionConfig may gain this on Day 2/3
	cgroupRoot          = "/sys/fs/cgroup/uniedge"
	monitorPollInterval = 1 * time.Second
	cliLockTimeout      = 200 * time.Millisecond

	// qemuOverheadMB is added to FunctionConfig.MemoryMB to compute the cgroup
	// memory.max. FunctionConfig.MemoryMB is the guest RAM size (QEMU's -m
	// flag). The cgroup limits the entire QEMU host process, which carries
	// ~50-60MB of QEMU runtime + ROM + virtio buffers on top of guest RAM.
	// Empirically: 64MB guest httpbingo runs at ~120MB host RSS. Headroom
	// chosen to leave ~40MB margin over steady-state.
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

// newAgent opens the store and reconciles in-memory state. opts are forwarded
// to store.Open: CLI subcommands pass WithLockTimeout to fail fast when the
// daemon owns the database; daemon mode passes nothing and blocks.
func newAgent(opts ...store.Option) (*agent, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("resolve home dir: %w", err)
	}
	dbDir := filepath.Join(home, "uniedge-agent")
	if err := os.MkdirAll(dbDir, 0755); err != nil {
		return nil, fmt.Errorf("create agent dir %s: %w", dbDir, err)
	}
	s, err := store.Open(filepath.Join(dbDir, "uniedge.db"), opts...)
	if err != nil {
		return nil, err
	}
	ports := portalloc.New(portMin, portMax)
	c := cache.New(filepath.Join(home, "uniedge-cache"))
	v, err := vmm.New(filepath.Join(home, "uniedge-logs"))
	if err != nil {
		s.Close()
		return nil, err
	}
	a := &agent{store: s, ports: ports, cache: c, vmm: v}
	if err := a.reconcilePorts(); err != nil {
		s.Close()
		return nil, err
	}
	return a, nil
}

func (a *agent) close() {
	_ = a.store.Close()
}

// reconcilePorts marks ports of running instances as in-use so a fresh
// Allocate() doesn't hand out a port owned by a surviving QEMU. Skips
// crashed/unhealthy instances — their ports were released when the daemon
// flipped their status, and re-marking would leak the allocator slot.
func (a *agent) reconcilePorts() error {
	insts, err := a.store.ListInstances()
	if err != nil {
		return fmt.Errorf("reconcile: list instances: %w", err)
	}
	for _, inst := range insts {
		if inst.Status != statusRunning {
			continue
		}
		if inst.HostPort < portMin || inst.HostPort > portMax {
			continue
		}
		if err := a.ports.MarkUsed(inst.HostPort); err != nil {
			return fmt.Errorf("reconcile: mark port %d: %w", inst.HostPort, err)
		}
	}
	return nil
}

func (a *agent) generateInstanceID(functionID string) (string, error) {
	for i := 0; i < instanceIDAttempts; i++ {
		suffix := fmt.Sprintf("%04x", rand.N(0x10000))
		id := fmt.Sprintf("%s-%s", functionID, suffix)
		_, err := a.store.GetInstance(id)
		if errors.Is(err, store.ErrNotFound) {
			return id, nil
		}
		if err != nil {
			return "", fmt.Errorf("probe instance %s: %w", id, err)
		}
	}
	return "", fmt.Errorf("failed to generate unique instance ID for %s after %d attempts", functionID, instanceIDAttempts)
}

func (a *agent) deploy(configPath string) error {
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return fmt.Errorf("read %s: %w", configPath, err)
	}
	var fc config.FunctionConfig
	if err := json.Unmarshal(raw, &fc); err != nil {
		return fmt.Errorf("parse %s: %w", configPath, err)
	}
	if fc.FunctionID == "" || fc.Image == "" || fc.MemoryMB <= 0 {
		return fmt.Errorf("invalid config: function_id, image, and memory_mb are required")
	}
	if fc.CPUShares <= 0 {
		return fmt.Errorf("invalid config: cpu_shares must be > 0")
	}

	inst, err := a.Spawn(fc)
	if err != nil {
		return err
	}

	fmt.Printf("deployed %s\tpid=%d\tport=%d\n", inst.InstanceID, inst.PID, inst.HostPort)
	return nil
}

// Spawn runs the post-validation deploy pipeline for an already-validated
// FunctionConfig: cache check → ID/port allocation → PutFunction → cgroup →
// QEMU boot (into cgroup) → HTTP readiness → PutInstance. Returns the
// persisted Instance on success.
//
// On any failure between cgroup creation and PutInstance, Spawn shuts the VM
// down (best-effort), removes the cgroup, and releases the port. The instance
// row is never persisted on failure.
//
// Shared by the CLI deploy() flow and the daemon healer.
func (a *agent) Spawn(fc config.FunctionConfig) (config.Instance, error) {
	if !a.cache.Has(fc.Image) {
		return config.Instance{}, fmt.Errorf("image %q not in cache at %s", fc.Image, a.cache.Path(fc.Image))
	}

	instID, err := a.generateInstanceID(fc.FunctionID)
	if err != nil {
		return config.Instance{}, err
	}
	port, err := a.ports.Allocate()
	if err != nil {
		return config.Instance{}, fmt.Errorf("allocate port: %w", err)
	}

	inst := config.Instance{
		InstanceID: instID,
		FunctionID: fc.FunctionID,
		HostPort:   port,
		Status:     "starting",
		StartedAt:  time.Now().UTC(),
	}

	// Persist function config for future lookups (daemon health checker, healer).
	if err := a.store.PutFunction(fc); err != nil {
		a.ports.Release(port)
		return config.Instance{}, fmt.Errorf("persist function: %w", err)
	}

	cg := cgroup.New(cgroupRoot, instID)
	if err := cg.Create(fc.MemoryMB+qemuOverheadMB, fc.CPUShares); err != nil {
		a.ports.Release(port)
		return config.Instance{}, fmt.Errorf("create cgroup: %w", err)
	}
	cgFD, err := os.Open(cg.Path())
	if err != nil {
		_ = cg.Remove()
		a.ports.Release(port)
		return config.Instance{}, fmt.Errorf("open cgroup dir: %w", err)
	}

	cmd, bootErr := a.vmm.Boot(inst, a.cache.Path(fc.Image), fc.MemoryMB, httpbingoAppendCmd, vmm.WithCgroupFD(int(cgFD.Fd())))
	cgFD.Close()
	if bootErr != nil {
		_ = cg.Remove()
		a.ports.Release(port)
		return config.Instance{}, fmt.Errorf("boot: %w", bootErr)
	}
	inst.PID = cmd.Process.Pid
	inst.CgroupPath = cg.Path()

	// Wait for HTTP readiness (bounded). If the VM doesn't come up in time,
	// tear it down so we don't persist an instance that will never serve.
	if err := waitForHTTP(port, fc.Health, deployReadyTimeout); err != nil {
		_ = a.vmm.Shutdown(cmd)
		removeCgroupBestEffort(instID)
		a.ports.Release(port)
		return config.Instance{}, fmt.Errorf("deploy failed readiness: %w", err)
	}
	inst.Status = statusRunning

	if err := a.store.PutInstance(inst); err != nil {
		_ = a.vmm.Shutdown(cmd)
		removeCgroupBestEffort(instID)
		a.ports.Release(port)
		return config.Instance{}, fmt.Errorf("persist instance: %w", err)
	}

	return inst, nil
}

func waitForHTTP(hostPort int, h config.HealthConfig, timeout time.Duration) error {
	path := h.Path
	if path == "" {
		path = "/"
	}
	url := fmt.Sprintf("http://localhost:%d%s", hostPort, path)
	client := &http.Client{Timeout: 200 * time.Millisecond}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		resp, err := client.Get(url)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 400 {
				return nil
			}
		}
		time.Sleep(deployReadyPoll)
	}
	conn, derr := net.DialTimeout("tcp", fmt.Sprintf("localhost:%d", hostPort), 200*time.Millisecond)
	if derr == nil {
		conn.Close()
		return fmt.Errorf("port %d accepts TCP but did not return HTTP 2xx/3xx within %s", hostPort, timeout)
	}
	return fmt.Errorf("port %d not accepting connections within %s", hostPort, timeout)
}

func (a *agent) status() error {
	insts, err := a.store.ListInstances()
	if err != nil {
		return fmt.Errorf("list instances: %w", err)
	}
	fmt.Println("FUNCTION_ID\tINSTANCE_ID\tPID\tPORT\tSTATUS")
	for _, inst := range insts {
		fmt.Printf("%s\t%s\t%d\t%d\t%s\n",
			inst.FunctionID, inst.InstanceID, inst.PID, inst.HostPort, inst.Status)
	}
	return nil
}

func (a *agent) teardown(functionID string) error {
	insts, err := a.store.ListInstancesByFunction(functionID)
	if err != nil {
		return fmt.Errorf("list instances: %w", err)
	}
	if len(insts) == 0 {
		fmt.Printf("no instances for function %s\n", functionID)
		return nil
	}
	var firstErr error
	for _, inst := range insts {
		// We're a different process from the one that launched QEMU, so we
		// don't have a live *exec.Cmd. Synthesize one whose Process points at
		// the stored PID so Shutdown's SIGTERM/SIGKILL path works.
		proc, err := os.FindProcess(inst.PID)
		if err != nil {
			fmt.Fprintf(os.Stderr, "warn: find process %d: %v\n", inst.PID, err)
		} else {
			cmd := &exec.Cmd{Process: proc}
			if err := a.vmm.Shutdown(cmd); err != nil {
				fmt.Fprintf(os.Stderr, "warn: shutdown %s (pid %d): %v\n", inst.InstanceID, inst.PID, err)
				if firstErr == nil {
					firstErr = err
				}
			}
		}
		removeCgroupBestEffort(inst.InstanceID)
		a.ports.Release(inst.HostPort)
		if err := a.store.DeleteInstance(inst.InstanceID); err != nil {
			fmt.Fprintf(os.Stderr, "warn: delete instance %s: %v\n", inst.InstanceID, err)
			if firstErr == nil {
				firstErr = err
			}
		}
		fmt.Printf("torn down %s\tpid=%d\tport=%d\n", inst.InstanceID, inst.PID, inst.HostPort)
	}
	return firstErr
}

// removeCgroupBestEffort attempts to rmdir the per-instance cgroup. Logs to
// stderr on failure but never returns an error: teardown is best-effort, and
// the kernel may take a tick to drain cgroup.procs after QEMU exits. Silent
// on ENOENT (Day 1 instances had no cgroup; double-teardown likewise no-ops).
func removeCgroupBestEffort(instanceID string) {
	cg := cgroup.New(cgroupRoot, instanceID)
	if err := cg.Remove(); err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(os.Stderr, "warn: remove cgroup %s: %v\n", instanceID, err)
	}
}

// run is the long-running daemon. It hosts monitor + health goroutines for
// every running instance, reconciles state from the store at startup, and
// shuts down gracefully on SIGINT/SIGTERM. Does NOT terminate QEMU on shutdown
// — the unikernels survive the daemon and are picked up by the next run.
func (a *agent) run() error {
	mon := monitor.New(monitorPollInterval, a.handleExit)
	hc := health.New(a.handleUnhealthy)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hl := healer.New(ctx, a, a.store)
	defer hl.Stop()
	a.healer = hl

	if err := a.reconcileInstances(mon, hc); err != nil {
		return fmt.Errorf("reconcile: %w", err)
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	log.Printf("daemon: ready, awaiting signal")
	sig := <-sigCh
	log.Printf("daemon: received %v, stopping", sig)
	mon.Stop()
	hc.StopAll()
	return nil
}

// reconcileInstances walks persisted running instances at daemon startup.
// Live PIDs get watched + health-polled. Dead PIDs (the daemon was down
// when QEMU crashed) are flipped to "crashed" and their ports released.
func (a *agent) reconcileInstances(mon *monitor.Monitor, hc *health.Checker) error {
	insts, err := a.store.ListInstances()
	if err != nil {
		return fmt.Errorf("list instances: %w", err)
	}
	for _, inst := range insts {
		if inst.Status != statusRunning {
			continue
		}
		if !a.vmm.IsRunning(inst.PID) {
			log.Printf("daemon: reconciled crash for %s (pid %d not running)", inst.InstanceID, inst.PID)
			inst.Status = statusCrashed
			if err := a.store.PutInstance(inst); err != nil {
				log.Printf("daemon: persist crash for %s: %v", inst.InstanceID, err)
			}
			a.ports.Release(inst.HostPort)
			continue
		}
		log.Printf("daemon: watching %s (pid %d port %d)", inst.InstanceID, inst.PID, inst.HostPort)
		if err := mon.Watch(inst.InstanceID, inst.PID); err != nil {
			log.Printf("daemon: watch %s: %v", inst.InstanceID, err)
		}
		fc, err := a.store.GetFunction(inst.FunctionID)
		if err != nil {
			log.Printf("daemon: get function %s for health: %v", inst.FunctionID, err)
			continue
		}
		// HealthConfig may be empty (not configured); skip rather than error.
		if fc.Health.IntervalSec <= 0 || fc.Health.TimeoutSec <= 0 || fc.Health.FailureThreshold <= 0 {
			continue
		}
		if err := hc.Start(inst, fc.Health); err != nil {
			log.Printf("daemon: health start %s: %v", inst.InstanceID, err)
		}
	}
	return nil
}

func (a *agent) handleExit(instanceID string, pid int) {
	log.Printf("daemon: instance %s (pid %d) exit detected", instanceID, pid)
	inst, err := a.store.GetInstance(instanceID)
	if err != nil {
		log.Printf("daemon: get instance %s on exit: %v", instanceID, err)
		return
	}
	inst.Status = statusCrashed
	if err := a.store.PutInstance(inst); err != nil {
		log.Printf("daemon: persist crash status for %s: %v", instanceID, err)
		return
	}
	a.ports.Release(inst.HostPort)
	if a.healer != nil {
		a.healer.OnCrash(inst.FunctionID, inst.RestartCount)
	}
}

func (a *agent) handleUnhealthy(instanceID string) {
	log.Printf("daemon: instance %s unhealthy", instanceID)
	inst, err := a.store.GetInstance(instanceID)
	if err != nil {
		log.Printf("daemon: get instance %s on unhealthy: %v", instanceID, err)
		return
	}
	inst.Status = statusUnhealthy
	if err := a.store.PutInstance(inst); err != nil {
		log.Printf("daemon: persist unhealthy status for %s: %v", instanceID, err)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `uniedge-agent — unikernel orchestrator

subcommands:
  deploy   --config <path>       boot a unikernel from a function config JSON
  status                         list running instances
  teardown --function <id>       stop and delete all instances for a function
  run                            run as a long-running daemon (monitor + health)`)
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	sub := os.Args[1]
	args := os.Args[2:]

	switch sub {
	case "-h", "--help", "help":
		usage()
		return
	case "deploy":
		fs := flag.NewFlagSet("deploy", flag.ExitOnError)
		configPath := fs.String("config", "", "path to function config JSON")
		_ = fs.Parse(args)
		if *configPath == "" {
			fmt.Fprintln(os.Stderr, "deploy: --config is required")
			os.Exit(2)
		}
		a := mustCLIAgent()
		defer a.close()
		if err := a.deploy(*configPath); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
	case "status":
		a := mustCLIAgent()
		defer a.close()
		if err := a.status(); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
	case "teardown":
		fs := flag.NewFlagSet("teardown", flag.ExitOnError)
		functionID := fs.String("function", "", "function_id to teardown")
		_ = fs.Parse(args)
		if *functionID == "" {
			fmt.Fprintln(os.Stderr, "teardown: --function is required")
			os.Exit(2)
		}
		a := mustCLIAgent()
		defer a.close()
		if err := a.teardown(*functionID); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
	case "run":
		a, err := newAgent() // blocking lock — daemon owns the DB
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		defer a.close()
		if err := a.run(); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand: %s\n\n", sub)
		usage()
		os.Exit(2)
	}
}

// mustCLIAgent opens the store with a short lock-acquisition timeout. If the
// daemon already holds the lock, prints the user-facing locked hint and exits.
func mustCLIAgent() *agent {
	a, err := newAgent(store.WithLockTimeout(cliLockTimeout))
	if err != nil {
		if errors.Is(err, store.ErrLocked) {
			fmt.Fprintf(os.Stderr, "error: %s\n", lockedHint)
			os.Exit(1)
		}
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	return a
}
