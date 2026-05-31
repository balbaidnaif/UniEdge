// Package cgroup provides a thin wrapper around cgroup v2 directories used to
// enforce per-instance memory and CPU limits on QEMU processes.
package cgroup

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
)

// Cgroup is a single cgroup v2 directory at <root>/<instanceID>.
type Cgroup struct {
	path string
}

// New returns a Cgroup descriptor. It does NOT touch the filesystem.
func New(root, instanceID string) *Cgroup {
	return &Cgroup{path: filepath.Join(root, instanceID)}
}

// Path returns the absolute filesystem path of the cgroup directory.
func (c *Cgroup) Path() string { return c.path }

// Create makes the cgroup directory and writes memory.max + cpu.max.
//
// memMB is the memory cap in MiB. cpuShares is interpreted as milli-CPU per
// 1-second period: 500 means 50% of one CPU. Period is fixed at 1,000,000 µs.
//
// On first call, the cpu and memory controllers are enabled in the parent
// cgroup's subtree_control so that the new child exposes memory.max / cpu.max.
// Subsequent enables are no-ops.
func (c *Cgroup) Create(memMB, cpuShares int) error {
	if memMB <= 0 {
		return fmt.Errorf("cgroup: memMB must be > 0, got %d", memMB)
	}
	if cpuShares <= 0 {
		return fmt.Errorf("cgroup: cpuShares must be > 0, got %d", cpuShares)
	}

	parent := filepath.Dir(c.path)
	if err := writeCgroupFile(filepath.Join(parent, "cgroup.subtree_control"), "+cpu +memory"); err != nil {
		return fmt.Errorf("cgroup: enable controllers in %s: %w", parent, err)
	}

	if err := os.MkdirAll(c.path, 0o755); err != nil {
		return fmt.Errorf("cgroup: mkdir %s: %w", c.path, err)
	}

	memBytes := strconv.Itoa(memMB * 1024 * 1024)
	if err := writeCgroupFile(filepath.Join(c.path, "memory.max"), memBytes); err != nil {
		return fmt.Errorf("cgroup: write memory.max: %w", err)
	}

	cpuMax := fmt.Sprintf("%d 1000000", cpuShares*1000)
	if err := writeCgroupFile(filepath.Join(c.path, "cpu.max"), cpuMax); err != nil {
		return fmt.Errorf("cgroup: write cpu.max: %w", err)
	}
	return nil
}

// Assign moves the given PID into this cgroup. The cgroup must already exist.
func (c *Cgroup) Assign(pid int) error {
	if _, err := os.Stat(c.path); err != nil {
		return fmt.Errorf("cgroup: %s not created: %w", c.path, err)
	}
	if err := writeCgroupFile(filepath.Join(c.path, "cgroup.procs"), strconv.Itoa(pid)); err != nil {
		return fmt.Errorf("cgroup: assign pid %d: %w", pid, err)
	}
	return nil
}

// Remove deletes the cgroup directory. Fails if any PIDs are still inside —
// the kernel rejects rmdir on non-empty cgroups.
func (c *Cgroup) Remove() error {
	if err := os.Remove(c.path); err != nil {
		return fmt.Errorf("cgroup: remove %s: %w", c.path, err)
	}
	return nil
}

// writeCgroupFile opens with O_WRONLY (no O_TRUNC) so kernel pseudo-fs files
// accept the write. cgroup interface files are write-then-replace internally.
func writeCgroupFile(path, content string) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.WriteString(content); err != nil {
		return err
	}
	return nil
}
