package vmm

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/balbaidnaif/uniedge-agent/internal/config"
)

const (
	qemuBinary      = "qemu-system-x86_64"
	shutdownTimeout = 2 * time.Second
	pollInterval    = 50 * time.Millisecond
)

type VMM struct {
	logDir string
}

func New(logDir string) (*VMM, error) {
	if err := os.MkdirAll(logDir, 0755); err != nil {
		return nil, fmt.Errorf("vmm: create log dir %s: %w", logDir, err)
	}
	return &VMM{logDir: logDir}, nil
}

// buildArgv produces the QEMU argv documented in CLAUDE.md.
// Separated so it can be unit-tested without invoking QEMU.
//
// The -cpu flag is required under TCG (software emulation): qemu64's default
// feature set omits pdpe1gb, which Unikraft's x86_64 paging init needs.
// -serial stdio is required because -nodefaults suppresses the default
// serial device that -nographic would otherwise route to stdio — without it
// kernel output never reaches our log file.
func buildArgv(inst config.Instance, imagePath string, memMB int, appendCmd string) []string {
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
}

// BootOption customizes Boot behavior.
type BootOption func(*bootOpts)

type bootOpts struct {
	cgroupFD int // -1 = unset; otherwise a directory FD passed to clone3 via CLONE_INTO_CGROUP
}

// WithCgroupFD makes the spawned QEMU process be born inside the cgroup
// referenced by fd (a directory FD opened on a cgroup v2 directory).
// This avoids cross-subtree migration and works under cgroup v2 delegation
// where the agent has no write access to the common ancestor cgroup.procs.
// The caller may close fd after Boot returns; the kernel duplicates it.
func WithCgroupFD(fd int) BootOption {
	return func(o *bootOpts) { o.cgroupFD = fd }
}

func (v *VMM) Boot(inst config.Instance, imagePath string, memMB int, appendCmd string, opts ...BootOption) (*exec.Cmd, error) {
	o := bootOpts{cgroupFD: -1}
	for _, opt := range opts {
		opt(&o)
	}
	if inst.InstanceID == "" {
		return nil, errors.New("vmm: instance_id is empty")
	}
	if !filepath.IsAbs(imagePath) {
		return nil, fmt.Errorf("vmm: image path must be absolute, got %q", imagePath)
	}
	if _, err := os.Stat(imagePath); err != nil {
		return nil, fmt.Errorf("vmm: image not accessible: %w", err)
	}

	logPath := filepath.Join(v.logDir, inst.InstanceID+".log")
	logFile, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return nil, fmt.Errorf("vmm: open log file %s: %w", logPath, err)
	}

	argv := buildArgv(inst, imagePath, memMB, appendCmd)
	cmd := exec.Command(qemuBinary, argv...)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	// Put QEMU in its own process group so our agent's signals don't affect it
	// until Shutdown deliberately targets it.
	sa := &syscall.SysProcAttr{Setpgid: true}
	if o.cgroupFD >= 0 {
		sa.UseCgroupFD = true
		sa.CgroupFD = o.cgroupFD
	}
	cmd.SysProcAttr = sa

	if err := cmd.Start(); err != nil {
		logFile.Close()
		return nil, fmt.Errorf("vmm: start %s: %w", qemuBinary, err)
	}
	return cmd, nil
}

func (v *VMM) Shutdown(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return errors.New("vmm: nil cmd or process")
	}
	pid := cmd.Process.Pid

	_ = cmd.Process.Signal(syscall.SIGTERM)
	if v.waitUntilGone(pid, shutdownTimeout) {
		return nil
	}
	if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("vmm: SIGKILL pid %d: %w", pid, err)
	}
	if v.waitUntilGone(pid, shutdownTimeout) {
		return nil
	}
	return fmt.Errorf("vmm: pid %d did not exit after SIGKILL", pid)
}

func (v *VMM) waitUntilGone(pid int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !v.IsRunning(pid) {
			return true
		}
		time.Sleep(pollInterval)
	}
	return !v.IsRunning(pid)
}

func (v *VMM) IsRunning(pid int) bool {
	if pid <= 0 {
		return false
	}
	statusPath := fmt.Sprintf("/proc/%d/status", pid)
	f, err := os.Open(statusPath)
	if err != nil {
		return false
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "State:") {
			continue
		}
		// Line format: "State:\tR (running)" — take the letter after tab.
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return false
		}
		state := fields[1]
		return state != "Z" && state != "X"
	}
	return false
}
