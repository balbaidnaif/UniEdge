package store

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/balbaidnaif/uniedge-agent/internal/config"
)

func newStore(t *testing.T) *Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "uniedge.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestFunctionRoundtrip(t *testing.T) {
	s := newStore(t)
	fc := config.FunctionConfig{
		FunctionID: "httpbingo",
		Image:      "httpbingo_v1.0",
		MemoryMB:   64,
		Health: config.HealthConfig{
			Path: "/", Port: 8080, IntervalSec: 5, TimeoutSec: 2, FailureThreshold: 3,
		},
	}
	if err := s.PutFunction(fc); err != nil {
		t.Fatalf("PutFunction: %v", err)
	}
	got, err := s.GetFunction("httpbingo")
	if err != nil {
		t.Fatalf("GetFunction: %v", err)
	}
	if got.FunctionID != fc.FunctionID || got.Image != fc.Image || got.MemoryMB != fc.MemoryMB {
		t.Fatalf("mismatch: got %+v want %+v", got, fc)
	}
	if got.Health != fc.Health {
		t.Fatalf("health mismatch: got %+v want %+v", got.Health, fc.Health)
	}
}

func TestGetFunctionNotFound(t *testing.T) {
	s := newStore(t)
	_, err := s.GetFunction("missing")
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestListFunctions(t *testing.T) {
	s := newStore(t)
	ids := []string{"a", "b", "c"}
	for _, id := range ids {
		if err := s.PutFunction(config.FunctionConfig{FunctionID: id, Image: id + ".img"}); err != nil {
			t.Fatalf("PutFunction %s: %v", id, err)
		}
	}
	list, err := s.ListFunctions()
	if err != nil {
		t.Fatalf("ListFunctions: %v", err)
	}
	if len(list) != len(ids) {
		t.Fatalf("want %d, got %d: %+v", len(ids), len(list), list)
	}
	seen := map[string]bool{}
	for _, fc := range list {
		seen[fc.FunctionID] = true
	}
	for _, id := range ids {
		if !seen[id] {
			t.Errorf("missing %s in list", id)
		}
	}
}

func TestDeleteFunction(t *testing.T) {
	s := newStore(t)
	_ = s.PutFunction(config.FunctionConfig{FunctionID: "x", Image: "x.img"})
	if err := s.DeleteFunction("x"); err != nil {
		t.Fatalf("DeleteFunction: %v", err)
	}
	if _, err := s.GetFunction("x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
}

func TestInstanceRoundtrip(t *testing.T) {
	s := newStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	inst := config.Instance{
		InstanceID: "httpbingo-a3f2",
		FunctionID: "httpbingo",
		PID:        1234,
		HostPort:   8080,
		CgroupPath: "/sys/fs/cgroup/uniedge/httpbingo-a3f2",
		Status:     "running",
		StartedAt:  now,
	}
	if err := s.PutInstance(inst); err != nil {
		t.Fatalf("PutInstance: %v", err)
	}
	got, err := s.GetInstance("httpbingo-a3f2")
	if err != nil {
		t.Fatalf("GetInstance: %v", err)
	}
	if got.InstanceID != inst.InstanceID || got.PID != inst.PID || got.HostPort != inst.HostPort {
		t.Fatalf("mismatch: got %+v want %+v", got, inst)
	}
	if !got.StartedAt.Equal(inst.StartedAt) {
		t.Fatalf("time mismatch: got %v want %v", got.StartedAt, inst.StartedAt)
	}
}

func TestGetInstanceNotFound(t *testing.T) {
	s := newStore(t)
	_, err := s.GetInstance("missing")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestListInstancesByFunction(t *testing.T) {
	s := newStore(t)
	insts := []config.Instance{
		{InstanceID: "foo-0001", FunctionID: "foo"},
		{InstanceID: "foo-0002", FunctionID: "foo"},
		{InstanceID: "bar-0001", FunctionID: "bar"},
	}
	for _, inst := range insts {
		if err := s.PutInstance(inst); err != nil {
			t.Fatalf("PutInstance %s: %v", inst.InstanceID, err)
		}
	}
	fooList, err := s.ListInstancesByFunction("foo")
	if err != nil {
		t.Fatalf("ListInstancesByFunction foo: %v", err)
	}
	if len(fooList) != 2 {
		t.Fatalf("want 2 foo instances, got %d: %+v", len(fooList), fooList)
	}
	for _, inst := range fooList {
		if inst.FunctionID != "foo" {
			t.Errorf("leaked %s into foo list", inst.FunctionID)
		}
	}
	barList, err := s.ListInstancesByFunction("bar")
	if err != nil {
		t.Fatalf("ListInstancesByFunction bar: %v", err)
	}
	if len(barList) != 1 {
		t.Fatalf("want 1 bar instance, got %d", len(barList))
	}
	emptyList, err := s.ListInstancesByFunction("nope")
	if err != nil {
		t.Fatalf("ListInstancesByFunction nope: %v", err)
	}
	if len(emptyList) != 0 {
		t.Fatalf("want 0 for unknown function, got %d", len(emptyList))
	}
}

func TestDeleteInstance(t *testing.T) {
	s := newStore(t)
	_ = s.PutInstance(config.Instance{InstanceID: "x-0001", FunctionID: "x"})
	if err := s.DeleteInstance("x-0001"); err != nil {
		t.Fatalf("DeleteInstance: %v", err)
	}
	if _, err := s.GetInstance("x-0001"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
}
