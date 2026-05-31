package healer

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/balbaidnaif/uniedge-agent/internal/config"
	"github.com/balbaidnaif/uniedge-agent/internal/store"
)

// fakeSpawner records every Spawn call and can be configured to fail the
// first failsBeforeSuccess attempts. After the failure budget is exhausted
// (or if alwaysFail is true), it either succeeds or keeps failing forever.
type fakeSpawner struct {
	mu                  sync.Mutex
	failsBeforeSuccess  int
	alwaysFail          bool
	calls               []time.Time
	perFunctionCalls    map[string][]time.Time
	nextSuffix          int
}

func (f *fakeSpawner) Spawn(fc config.FunctionConfig) (config.Instance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.Now()
	f.calls = append(f.calls, now)
	if f.perFunctionCalls == nil {
		f.perFunctionCalls = map[string][]time.Time{}
	}
	f.perFunctionCalls[fc.FunctionID] = append(f.perFunctionCalls[fc.FunctionID], now)
	if f.alwaysFail {
		return config.Instance{}, errors.New("synthetic spawn failure")
	}
	if f.failsBeforeSuccess > 0 {
		f.failsBeforeSuccess--
		return config.Instance{}, errors.New("synthetic spawn failure")
	}
	f.nextSuffix++
	return config.Instance{
		InstanceID: fmt.Sprintf("%s-%04x", fc.FunctionID, f.nextSuffix),
		FunctionID: fc.FunctionID,
		HostPort:   8080 + f.nextSuffix,
		PID:        10000 + f.nextSuffix,
		Status:     "running",
		StartedAt:  now,
	}, nil
}

func (f *fakeSpawner) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeSpawner) callsFor(fid string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.perFunctionCalls[fid])
}

func (f *fakeSpawner) callTimes() []time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]time.Time, len(f.calls))
	copy(out, f.calls)
	return out
}

func newTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func putFunc(t *testing.T, st *store.Store, fc config.FunctionConfig) {
	t.Helper()
	if err := st.PutFunction(fc); err != nil {
		t.Fatalf("PutFunction: %v", err)
	}
}

func TestOnCrash_PolicyDisabled(t *testing.T) {
	st := newTestStore(t)
	putFunc(t, st, config.FunctionConfig{
		FunctionID:    "f",
		Image:         "img",
		MemoryMB:      64,
		CPUShares:     500,
		RestartPolicy: &config.RestartPolicy{Enabled: false, BackoffSec: []int{0}},
	})
	sp := &fakeSpawner{}
	h := New(context.Background(), sp, st)
	defer h.Stop()

	h.OnCrash("f", 0)
	time.Sleep(200 * time.Millisecond)

	if got := sp.callCount(); got != 0 {
		t.Errorf("Spawn called %d times, want 0", got)
	}
}

func TestOnCrash_FunctionNotFound(t *testing.T) {
	st := newTestStore(t)
	sp := &fakeSpawner{}
	h := New(context.Background(), sp, st)
	defer h.Stop()

	h.OnCrash("ghost", 0)
	time.Sleep(100 * time.Millisecond)

	if got := sp.callCount(); got != 0 {
		t.Errorf("Spawn called %d times for missing function, want 0", got)
	}
}

func TestOnCrash_FirstCrashRedeploys(t *testing.T) {
	st := newTestStore(t)
	putFunc(t, st, config.FunctionConfig{
		FunctionID:    "f",
		Image:         "img",
		MemoryMB:      64,
		CPUShares:     500,
		RestartPolicy: &config.RestartPolicy{Enabled: true, MaxAttempts: 3, BackoffSec: []int{1}},
	})
	sp := &fakeSpawner{}
	h := New(context.Background(), sp, st)
	defer h.Stop()

	t0 := time.Now()
	h.OnCrash("f", 0)

	deadline := time.Now().Add(2500 * time.Millisecond)
	for time.Now().Before(deadline) && sp.callCount() == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if got := sp.callCount(); got != 1 {
		t.Fatalf("Spawn count: got %d, want 1", got)
	}
	elapsed := sp.callTimes()[0].Sub(t0)
	if elapsed < 900*time.Millisecond {
		t.Errorf("Spawn fired too early: %s after OnCrash", elapsed)
	}
}

func TestOnCrash_MaxAttemptsExceeded(t *testing.T) {
	st := newTestStore(t)
	putFunc(t, st, config.FunctionConfig{
		FunctionID:    "f",
		Image:         "img",
		MemoryMB:      64,
		CPUShares:     500,
		RestartPolicy: &config.RestartPolicy{Enabled: true, MaxAttempts: 2, BackoffSec: []int{0}},
	})
	sp := &fakeSpawner{alwaysFail: true}
	h := New(context.Background(), sp, st)
	defer h.Stop()

	h.OnCrash("f", 0)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && sp.callCount() < 2 {
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond) // grace for any further spawns

	if got := sp.callCount(); got != 2 {
		t.Fatalf("Spawn count: got %d, want exactly 2 (MaxAttempts=2)", got)
	}
}

func TestOnCrash_FailedSpawnCarriesAttemptForward(t *testing.T) {
	st := newTestStore(t)
	putFunc(t, st, config.FunctionConfig{
		FunctionID:    "f",
		Image:         "img",
		MemoryMB:      64,
		CPUShares:     500,
		RestartPolicy: &config.RestartPolicy{Enabled: true, MaxAttempts: 3, BackoffSec: []int{1, 2, 3}},
	})
	sp := &fakeSpawner{failsBeforeSuccess: 2}
	h := New(context.Background(), sp, st)
	defer h.Stop()

	h.OnCrash("f", 0)

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && sp.callCount() < 3 {
		time.Sleep(50 * time.Millisecond)
	}
	if got := sp.callCount(); got != 3 {
		t.Fatalf("Spawn count: got %d, want 3", got)
	}
	times := sp.callTimes()
	gap1 := times[1].Sub(times[0])
	gap2 := times[2].Sub(times[1])
	if gap2 <= gap1 {
		t.Errorf("backoff did not increase: gap1=%s gap2=%s", gap1, gap2)
	}
}

func TestOnCrash_TwoFunctionsIndependent(t *testing.T) {
	st := newTestStore(t)
	for _, fid := range []string{"a", "b"} {
		putFunc(t, st, config.FunctionConfig{
			FunctionID:    fid,
			Image:         "img",
			MemoryMB:      64,
			CPUShares:     500,
			RestartPolicy: &config.RestartPolicy{Enabled: true, MaxAttempts: 1, BackoffSec: []int{0}},
		})
	}
	sp := &fakeSpawner{}
	h := New(context.Background(), sp, st)
	defer h.Stop()

	h.OnCrash("a", 0)
	h.OnCrash("b", 0)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && (sp.callsFor("a") < 1 || sp.callsFor("b") < 1) {
		time.Sleep(20 * time.Millisecond)
	}
	if sp.callsFor("a") != 1 || sp.callsFor("b") != 1 {
		t.Errorf("per-function calls: a=%d b=%d (want 1 and 1)", sp.callsFor("a"), sp.callsFor("b"))
	}
}

func TestStop_CancelsPendingTimers(t *testing.T) {
	st := newTestStore(t)
	putFunc(t, st, config.FunctionConfig{
		FunctionID:    "f",
		Image:         "img",
		MemoryMB:      64,
		CPUShares:     500,
		RestartPolicy: &config.RestartPolicy{Enabled: true, MaxAttempts: 3, BackoffSec: []int{10}},
	})
	sp := &fakeSpawner{}
	h := New(context.Background(), sp, st)

	h.OnCrash("f", 0)
	h.Stop()
	time.Sleep(300 * time.Millisecond)

	if got := sp.callCount(); got != 0 {
		t.Errorf("Spawn called %d times after Stop, want 0", got)
	}
}

func TestOnCrash_FunctionDeletedDuringBackoff(t *testing.T) {
	st := newTestStore(t)
	putFunc(t, st, config.FunctionConfig{
		FunctionID:    "f",
		Image:         "img",
		MemoryMB:      64,
		CPUShares:     500,
		RestartPolicy: &config.RestartPolicy{Enabled: true, MaxAttempts: 3, BackoffSec: []int{1}},
	})
	sp := &fakeSpawner{}
	h := New(context.Background(), sp, st)
	defer h.Stop()

	h.OnCrash("f", 0)
	if err := st.DeleteFunction("f"); err != nil {
		t.Fatalf("DeleteFunction: %v", err)
	}
	time.Sleep(2 * time.Second)

	if got := sp.callCount(); got != 0 {
		t.Errorf("Spawn called %d times after function deletion, want 0", got)
	}
}

func TestOnCrash_RestartCountStampedOnSuccess(t *testing.T) {
	st := newTestStore(t)
	putFunc(t, st, config.FunctionConfig{
		FunctionID:    "f",
		Image:         "img",
		MemoryMB:      64,
		CPUShares:     500,
		RestartPolicy: &config.RestartPolicy{Enabled: true, MaxAttempts: 3, BackoffSec: []int{0}},
	})
	sp := &fakeSpawner{}
	h := New(context.Background(), sp, st)
	defer h.Stop()

	h.OnCrash("f", 0)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && sp.callCount() < 1 {
		time.Sleep(20 * time.Millisecond)
	}
	if sp.callCount() != 1 {
		t.Fatalf("Spawn count: got %d, want 1", sp.callCount())
	}
	// Allow PutInstance to finish.
	time.Sleep(100 * time.Millisecond)

	insts, err := st.ListInstancesByFunction("f")
	if err != nil {
		t.Fatalf("ListInstancesByFunction: %v", err)
	}
	if len(insts) != 1 {
		t.Fatalf("expected 1 instance, got %d", len(insts))
	}
	if insts[0].RestartCount != 1 {
		t.Errorf("RestartCount: got %d, want 1", insts[0].RestartCount)
	}
}
