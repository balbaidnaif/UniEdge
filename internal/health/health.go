// Package health runs per-instance HTTP probes and fires a callback when an
// instance fails the configured threshold of consecutive checks.
package health

import (
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/balbaidnaif/uniedge-agent/internal/config"
)

// UnhealthyCallback is invoked exactly once when an instance crosses its
// failure threshold. After firing, the checker for that instance stops.
type UnhealthyCallback func(instanceID string)

// Checker manages a set of per-instance health goroutines.
type Checker struct {
	onUnhealthy UnhealthyCallback

	mu      sync.Mutex
	workers map[string]chan struct{} // instanceID -> stop channel
}

// New returns a Checker that invokes onUnhealthy when an instance fails.
func New(onUnhealthy UnhealthyCallback) *Checker {
	return &Checker{
		onUnhealthy: onUnhealthy,
		workers:     make(map[string]chan struct{}),
	}
}

// Start begins polling the instance. Returns error on duplicate or invalid hc.
func (c *Checker) Start(inst config.Instance, hc config.HealthConfig) error {
	if hc.IntervalSec <= 0 {
		return fmt.Errorf("health: IntervalSec must be > 0")
	}
	if hc.TimeoutSec <= 0 {
		return fmt.Errorf("health: TimeoutSec must be > 0")
	}
	if hc.FailureThreshold <= 0 {
		return fmt.Errorf("health: FailureThreshold must be > 0")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.workers[inst.InstanceID]; ok {
		return fmt.Errorf("health: instance %q already being checked", inst.InstanceID)
	}
	stop := make(chan struct{})
	c.workers[inst.InstanceID] = stop
	go c.run(inst, hc, stop)
	return nil
}

// Stop ends the checker for instanceID without firing the callback.
// Idempotent.
func (c *Checker) Stop(instanceID string) {
	c.mu.Lock()
	stop, ok := c.workers[instanceID]
	if ok {
		delete(c.workers, instanceID)
	}
	c.mu.Unlock()
	if ok {
		close(stop)
	}
}

// StopAll ends all checkers without firing callbacks.
func (c *Checker) StopAll() {
	c.mu.Lock()
	stops := make([]chan struct{}, 0, len(c.workers))
	for id, s := range c.workers {
		stops = append(stops, s)
		delete(c.workers, id)
	}
	c.mu.Unlock()
	for _, s := range stops {
		close(s)
	}
}

func (c *Checker) run(inst config.Instance, hc config.HealthConfig, stop <-chan struct{}) {
	url := fmt.Sprintf("http://localhost:%d%s", inst.HostPort, hc.Path)
	client := &http.Client{Timeout: time.Duration(hc.TimeoutSec) * time.Second}
	interval := time.Duration(hc.IntervalSec) * time.Second

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	failures := 0
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			if probe(client, url) {
				failures = 0
				continue
			}
			failures++
			if failures < hc.FailureThreshold {
				continue
			}
			// Self-remove before invoking callback (callback may block).
			c.mu.Lock()
			if cur, ok := c.workers[inst.InstanceID]; ok {
				select {
				case <-cur:
					// Stop already fired — skip callback.
					c.mu.Unlock()
					return
				default:
					delete(c.workers, inst.InstanceID)
				}
			}
			c.mu.Unlock()
			if c.onUnhealthy != nil {
				c.onUnhealthy(inst.InstanceID)
			}
			return
		}
	}
}

func probe(client *http.Client, url string) bool {
	resp, err := client.Get(url)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode < 400
}
