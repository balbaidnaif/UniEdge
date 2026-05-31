package cgroup

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testRoot = "/sys/fs/cgroup/uniedge"

// skipIfUnwritable skips the test if /sys/fs/cgroup/uniedge isn't writable
// (CI without delegated cgroups, non-Linux, etc.). Probes by mkdir+rmdir.
func skipIfUnwritable(t *testing.T) {
	t.Helper()
	if _, err := os.Stat(testRoot); err != nil {
		t.Skipf("cgroup root %s not present: %v", testRoot, err)
	}
	probe := filepath.Join(testRoot, fmt.Sprintf("probe-%d-%s", os.Getpid(), strings.ReplaceAll(t.Name(), "/", "_")))
	if err := os.Mkdir(probe, 0o755); err != nil {
		t.Skipf("cgroup root %s not writable: %v", testRoot, err)
	}
	_ = os.Remove(probe)
}

func uniqueID(t *testing.T, label string) string {
	return fmt.Sprintf("test-%s-%d-%s", label, os.Getpid(), strings.ReplaceAll(t.Name(), "/", "_"))
}

func TestCreateAndRemove(t *testing.T) {
	skipIfUnwritable(t)
	cg := New(testRoot, uniqueID(t, "cr"))
	t.Cleanup(func() { _ = os.Remove(cg.Path()) })

	if err := cg.Create(64, 500); err != nil {
		t.Fatalf("Create: %v", err)
	}

	mem, err := os.ReadFile(filepath.Join(cg.Path(), "memory.max"))
	if err != nil {
		t.Fatalf("read memory.max: %v", err)
	}
	if got := strings.TrimSpace(string(mem)); got != "67108864" {
		t.Errorf("memory.max = %q, want 67108864", got)
	}

	cpu, err := os.ReadFile(filepath.Join(cg.Path(), "cpu.max"))
	if err != nil {
		t.Fatalf("read cpu.max: %v", err)
	}
	if got := strings.TrimSpace(string(cpu)); got != "500000 1000000" {
		t.Errorf("cpu.max = %q, want %q", got, "500000 1000000")
	}

	if err := cg.Remove(); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := os.Stat(cg.Path()); !os.IsNotExist(err) {
		t.Errorf("cgroup dir still exists after Remove: err=%v", err)
	}
}

func TestCreateInvalidMemory(t *testing.T) {
	cg := New(testRoot, "test-invalid-mem")
	if err := cg.Create(-1, 500); err == nil {
		t.Errorf("memMB=-1: expected error, got nil")
	}
	if err := cg.Create(0, 500); err == nil {
		t.Errorf("memMB=0: expected error, got nil")
	}
}

func TestCreateInvalidCPU(t *testing.T) {
	cg := New(testRoot, "test-invalid-cpu")
	if err := cg.Create(64, -1); err == nil {
		t.Errorf("cpuShares=-1: expected error, got nil")
	}
	if err := cg.Create(64, 0); err == nil {
		t.Errorf("cpuShares=0: expected error, got nil")
	}
}

func TestAssignWithoutCreate(t *testing.T) {
	cg := New(testRoot, uniqueID(t, "noassign"))
	if err := cg.Assign(os.Getpid()); err == nil {
		t.Errorf("expected error assigning to non-existent cgroup, got nil")
	}
}

// Note: there is no test that calls Assign with a real PID and verifies the
// kernel migration. Cgroup v2 delegation requires write access to the common
// ancestor of source and destination cgroups for cross-subtree migration, and
// the test process lives in user.slice (owned by root). Production wiring uses
// CLONE_INTO_CGROUP via SysProcAttr.UseCgroupFD so QEMU is born inside the
// target cgroup, bypassing migration entirely. The end-to-end checkpoint in
// Deliverable 4 covers that path.
