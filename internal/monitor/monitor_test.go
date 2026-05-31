package monitor

import (
	"fmt"
	"os/exec"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func startSleep(t *testing.T, dur string) int {
	t.Helper()
	cmd := exec.Command("sleep", dur)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sleep %s: %v", dur, err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return cmd.Process.Pid
}

func TestWatchExits(t *testing.T) {
	t.Parallel()
	type call struct {
		id  string
		pid int
	}
	calls := make(chan call, 1)
	m := New(100*time.Millisecond, func(id string, pid int) {
		calls <- call{id, pid}
	})
	t.Cleanup(m.Stop)

	pid := startSleep(t, "0.3")
	if err := m.Watch("inst-A", pid); err != nil {
		t.Fatalf("Watch: %v", err)
	}

	select {
	case c := <-calls:
		if c.id != "inst-A" || c.pid != pid {
			t.Errorf("got callback (%q, %d), want (%q, %d)", c.id, c.pid, "inst-A", pid)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("callback did not fire within 2s")
	}
}

func TestUnwatchSuppresses(t *testing.T) {
	t.Parallel()
	var fired atomic.Bool
	m := New(100*time.Millisecond, func(id string, pid int) {
		fired.Store(true)
	})
	t.Cleanup(m.Stop)

	pid := startSleep(t, "0.3")
	if err := m.Watch("inst-B", pid); err != nil {
		t.Fatalf("Watch: %v", err)
	}
	m.Unwatch("inst-B")

	// Sleep exits at ~0.3s; wait beyond that plus a poll interval.
	time.Sleep(700 * time.Millisecond)
	if fired.Load() {
		t.Errorf("callback fired despite Unwatch")
	}
}

func TestStopSuppresses(t *testing.T) {
	t.Parallel()
	var fired atomic.Bool
	m := New(100*time.Millisecond, func(id string, pid int) {
		fired.Store(true)
	})

	pid := startSleep(t, "0.3")
	if err := m.Watch("inst-S", pid); err != nil {
		t.Fatalf("Watch: %v", err)
	}
	m.Stop()

	time.Sleep(700 * time.Millisecond)
	if fired.Load() {
		t.Errorf("callback fired despite Stop")
	}
}

func TestDoubleWatch(t *testing.T) {
	t.Parallel()
	m := New(100*time.Millisecond, func(string, int) {})
	t.Cleanup(m.Stop)

	pid := startSleep(t, "5")
	if err := m.Watch("inst-D", pid); err != nil {
		t.Fatalf("first Watch: %v", err)
	}
	if err := m.Watch("inst-D", pid); err == nil {
		t.Errorf("second Watch on same instanceID: expected error, got nil")
	}
}

func TestConcurrent(t *testing.T) {
	t.Parallel()
	const n = 10
	var (
		mu     sync.Mutex
		got    = make(map[string]int)
		fires  = make(chan string, n)
	)
	m := New(100*time.Millisecond, func(id string, pid int) {
		mu.Lock()
		got[id] = pid
		mu.Unlock()
		fires <- id
	})
	t.Cleanup(m.Stop)

	want := make(map[string]int)
	for i := 0; i < n; i++ {
		pid := startSleep(t, "0.4")
		id := fmt.Sprintf("inst-C-%d", i)
		want[id] = pid
		if err := m.Watch(id, pid); err != nil {
			t.Fatalf("Watch %s: %v", id, err)
		}
	}

	deadline := time.After(3 * time.Second)
	for i := 0; i < n; i++ {
		select {
		case <-fires:
		case <-deadline:
			t.Fatalf("only %d/%d callbacks fired", i, n)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	for id, wantPID := range want {
		if got[id] != wantPID {
			t.Errorf("instance %s: got pid %d, want %d", id, got[id], wantPID)
		}
	}
}
