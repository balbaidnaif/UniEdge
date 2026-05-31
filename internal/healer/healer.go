// Package healer turns a "crash detected" signal from the daemon's monitor
// goroutine into a backed-off redeploy of the same FunctionConfig. It is
// invoked from agent.handleExit AFTER the instance row has been flipped to
// "crashed" and the host port released.
//
// The healer is opt-in per function via FunctionConfig.RestartPolicy. A
// function with a nil RestartPolicy or RestartPolicy.Enabled == false is
// silently ignored.
//
// Attempt counting is carried in Instance.RestartCount: every successful
// redeploy stamps the new instance with previousRestarts+1, so when that
// instance later crashes the next OnCrash sees the cumulative count and
// continues the budget. A successful redeploy does NOT reset the counter —
// flaky functions exhaust their budget eventually.
package healer

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"github.com/balbaidnaif/uniedge-agent/internal/config"
	"github.com/balbaidnaif/uniedge-agent/internal/store"
)

// Spawner is the subset of *agent the healer uses. Defined here so the healer
// is unit-testable without booting QEMU and so the agent (in package main)
// satisfies it implicitly via its exported Spawn method.
type Spawner interface {
	Spawn(fc config.FunctionConfig) (config.Instance, error)
}

// Healer schedules backed-off redeploys for crashed instances of opted-in
// functions. There is at most one pending redeploy per function at any time.
type Healer struct {
	spawner Spawner
	store   *store.Store
	ctx     context.Context

	mu     sync.Mutex
	timers map[string]*time.Timer // functionID -> pending redeploy timer
}

// New constructs a Healer. ctx is consulted at fire time and lets the daemon
// abort pending redeploys via cancel() during shutdown.
func New(ctx context.Context, sp Spawner, st *store.Store) *Healer {
	return &Healer{
		spawner: sp,
		store:   st,
		ctx:     ctx,
		timers:  map[string]*time.Timer{},
	}
}

// OnCrash is the entry point called by agent.handleExit. previousRestarts is
// the dying instance's RestartCount (0 for a never-restarted instance).
func (h *Healer) OnCrash(functionID string, previousRestarts int) {
	fc, err := h.store.GetFunction(functionID)
	if err != nil {
		// Function deleted (or transient store error) — nothing to do.
		return
	}
	if fc.RestartPolicy == nil || !fc.RestartPolicy.Enabled {
		return
	}

	attempt := previousRestarts // the (attempt+1)-th redeploy is what we're scheduling
	max := fc.RestartPolicy.MaxAttemptsOrDefault()
	if attempt >= max {
		log.Printf("healer: function=%s exceeded max attempts (%d), giving up", functionID, max)
		return
	}

	delay := fc.RestartPolicy.Backoff(attempt)
	log.Printf("healer: function=%s attempt=%d/%d backoff=%s", functionID, attempt+1, max, delay)

	h.mu.Lock()
	// Invariant: at most one pending redeploy per function. Replace any prior.
	if old, ok := h.timers[functionID]; ok {
		old.Stop()
	}
	timer := time.AfterFunc(delay, func() { h.fire(functionID, attempt) })
	h.timers[functionID] = timer
	h.mu.Unlock()
}

// Stop cancels every pending redeploy without firing. Idempotent. Call from
// daemon shutdown.
func (h *Healer) Stop() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, t := range h.timers {
		t.Stop()
	}
	h.timers = map[string]*time.Timer{}
}

func (h *Healer) fire(functionID string, attempt int) {
	h.mu.Lock()
	delete(h.timers, functionID)
	h.mu.Unlock()

	if h.ctx.Err() != nil {
		return
	}

	fc, err := h.store.GetFunction(functionID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			// Function torn down during backoff. Silent.
			return
		}
		log.Printf("healer: function=%s lookup failed: %v", functionID, err)
		return
	}

	inst, err := h.spawner.Spawn(fc)
	if err != nil {
		log.Printf("healer: function=%s redeploy failed: %v", functionID, err)
		// Carry attempt forward so failed redeploys count toward the budget.
		h.OnCrash(functionID, attempt+1)
		return
	}

	inst.RestartCount = attempt + 1
	if err := h.store.PutInstance(inst); err != nil {
		log.Printf("healer: function=%s could not update RestartCount: %v", functionID, err)
		// Non-fatal: the instance is running.
	}
	log.Printf("healer: function=%s redeployed instance=%s (attempt %d)", functionID, inst.InstanceID, attempt+1)
}
