// Package monitor watches a set of PIDs and fires a callback when any of them
// exits. It uses /proc polling rather than cmd.Wait() so it works for processes
// the daemon did not spawn (e.g. orphaned QEMU instances picked up after a
// daemon restart).
package monitor

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

// ExitCallback is invoked exactly once when a watched process exits.
type ExitCallback func(instanceID string, pid int)

// Monitor manages a set of per-PID watcher goroutines.
type Monitor struct {
	pollInterval time.Duration
	onExit       ExitCallback

	mu       sync.Mutex
	watchers map[string]chan struct{} // instanceID -> stop channel
}

// New returns a Monitor that polls each watched PID every pollInterval.
func New(pollInterval time.Duration, onExit ExitCallback) *Monitor {
	return &Monitor{
		pollInterval: pollInterval,
		onExit:       onExit,
		watchers:     make(map[string]chan struct{}),
	}
}

// Watch starts a goroutine that polls /proc/<pid>/status. When the process
// exits (file gone, or State Z/X), onExit is invoked once and the watcher
// removes itself. Returns an error if instanceID is already being watched.
func (m *Monitor) Watch(instanceID string, pid int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.watchers[instanceID]; ok {
		return fmt.Errorf("monitor: instance %q already watched", instanceID)
	}
	stop := make(chan struct{})
	m.watchers[instanceID] = stop
	go m.run(instanceID, pid, stop)
	return nil
}

// Unwatch stops the watcher for instanceID without firing the callback.
// Idempotent: no-op if instanceID isn't watched.
func (m *Monitor) Unwatch(instanceID string) {
	m.mu.Lock()
	stop, ok := m.watchers[instanceID]
	if ok {
		delete(m.watchers, instanceID)
	}
	m.mu.Unlock()
	if ok {
		close(stop)
	}
}

// Stop stops all watchers without firing callbacks.
func (m *Monitor) Stop() {
	m.mu.Lock()
	stops := make([]chan struct{}, 0, len(m.watchers))
	for id, c := range m.watchers {
		stops = append(stops, c)
		delete(m.watchers, id)
	}
	m.mu.Unlock()
	for _, c := range stops {
		close(c)
	}
}

func (m *Monitor) run(instanceID string, pid int, stop <-chan struct{}) {
	ticker := time.NewTicker(m.pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			if !alive(pid) {
				// Remove ourselves so a re-Watch with the same ID is allowed
				// before invoking the callback (callback may be slow / blocking).
				m.mu.Lock()
				if cur, ok := m.watchers[instanceID]; ok {
					// Only delete if we're still the registered watcher;
					// avoids racing with Unwatch already in flight.
					select {
					case <-cur:
						// already closed by Unwatch — bail out quietly
						m.mu.Unlock()
						return
					default:
						delete(m.watchers, instanceID)
					}
				}
				m.mu.Unlock()
				if m.onExit != nil {
					m.onExit(instanceID, pid)
				}
				return
			}
		}
	}
}

// alive reports whether /proc/<pid>/status exists and the process is not in
// state Z (zombie) or X (dead). Mirrors vmm.IsRunning but reads /proc directly
// to avoid an import cycle.
func alive(pid int) bool {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false
		}
		// Transient read errors: treat as alive; next tick re-checks.
		return true
	}
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "State:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return true
		}
		switch fields[1] {
		case "Z", "X":
			return false
		}
		return true
	}
	return true
}
