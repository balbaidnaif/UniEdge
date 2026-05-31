package health

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/balbaidnaif/uniedge-agent/internal/config"
)

func portOf(t *testing.T, srv *httptest.Server) int {
	t.Helper()
	u := strings.TrimPrefix(srv.URL, "http://")
	_, p, err := net.SplitHostPort(u)
	if err != nil {
		t.Fatalf("split host:port from %q: %v", srv.URL, err)
	}
	n, err := strconv.Atoi(p)
	if err != nil {
		t.Fatalf("atoi %q: %v", p, err)
	}
	return n
}

func unusedPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return port
}

func TestHealthy200(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(200)
	}))
	t.Cleanup(srv.Close)

	var fired atomic.Bool
	c := New(func(string) { fired.Store(true) })
	t.Cleanup(c.StopAll)

	inst := config.Instance{InstanceID: "h-200", HostPort: portOf(t, srv)}
	hc := config.HealthConfig{Path: "/", IntervalSec: 1, TimeoutSec: 1, FailureThreshold: 2}
	if err := c.Start(inst, hc); err != nil {
		t.Fatalf("Start: %v", err)
	}
	time.Sleep(3500 * time.Millisecond)
	if fired.Load() {
		t.Errorf("callback fired against healthy server")
	}
}

func TestUnhealthy500(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(500)
	}))
	t.Cleanup(srv.Close)

	fired := make(chan string, 1)
	c := New(func(id string) { fired <- id })
	t.Cleanup(c.StopAll)

	inst := config.Instance{InstanceID: "h-500", HostPort: portOf(t, srv)}
	hc := config.HealthConfig{Path: "/", IntervalSec: 1, TimeoutSec: 1, FailureThreshold: 2}
	if err := c.Start(inst, hc); err != nil {
		t.Fatalf("Start: %v", err)
	}

	select {
	case id := <-fired:
		if id != "h-500" {
			t.Errorf("got %q, want h-500", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("callback did not fire within 5s")
	}
}

func TestUnreachable(t *testing.T) {
	t.Parallel()
	port := unusedPort(t)

	fired := make(chan string, 1)
	c := New(func(id string) { fired <- id })
	t.Cleanup(c.StopAll)

	inst := config.Instance{InstanceID: "h-unreach", HostPort: port}
	hc := config.HealthConfig{Path: "/", IntervalSec: 1, TimeoutSec: 1, FailureThreshold: 2}
	if err := c.Start(inst, hc); err != nil {
		t.Fatalf("Start: %v", err)
	}

	select {
	case <-fired:
	case <-time.After(5 * time.Second):
		t.Fatal("callback did not fire within 5s")
	}
}

func TestStopBeforeFailure(t *testing.T) {
	t.Parallel()
	port := unusedPort(t)

	var fired atomic.Bool
	c := New(func(string) { fired.Store(true) })

	inst := config.Instance{InstanceID: "h-stop", HostPort: port}
	hc := config.HealthConfig{Path: "/", IntervalSec: 1, TimeoutSec: 1, FailureThreshold: 5}
	if err := c.Start(inst, hc); err != nil {
		t.Fatalf("Start: %v", err)
	}
	time.Sleep(1500 * time.Millisecond)
	c.Stop("h-stop")
	time.Sleep(2 * time.Second)
	if fired.Load() {
		t.Errorf("callback fired despite Stop")
	}
}

func TestDoubleStart(t *testing.T) {
	t.Parallel()
	c := New(func(string) {})
	t.Cleanup(c.StopAll)

	inst := config.Instance{InstanceID: "h-dup", HostPort: 9999}
	hc := config.HealthConfig{Path: "/", IntervalSec: 1, TimeoutSec: 1, FailureThreshold: 5}
	if err := c.Start(inst, hc); err != nil {
		t.Fatalf("first Start: %v", err)
	}
	if err := c.Start(inst, hc); err == nil {
		t.Errorf("second Start on same ID: expected error, got nil")
	}
}

func TestInvalidConfig(t *testing.T) {
	t.Parallel()
	c := New(func(string) {})
	inst := config.Instance{InstanceID: "h-bad", HostPort: 9999}
	cases := []config.HealthConfig{
		{Path: "/", IntervalSec: 0, TimeoutSec: 1, FailureThreshold: 1},
		{Path: "/", IntervalSec: 1, TimeoutSec: 0, FailureThreshold: 1},
		{Path: "/", IntervalSec: 1, TimeoutSec: 1, FailureThreshold: 0},
	}
	for i, hc := range cases {
		if err := c.Start(inst, hc); err == nil {
			t.Errorf("case %d %#v: expected error, got nil", i, hc)
		}
	}
}
