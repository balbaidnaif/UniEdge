package portalloc

import (
	"errors"
	"sync"
	"testing"
)

func TestAllocateSequential(t *testing.T) {
	a := New(8080, 8082)
	for want := 8080; want <= 8082; want++ {
		got, err := a.Allocate()
		if err != nil {
			t.Fatalf("Allocate: %v", err)
		}
		if got != want {
			t.Fatalf("want %d, got %d", want, got)
		}
	}
	if _, err := a.Allocate(); !errors.Is(err, ErrExhausted) {
		t.Fatalf("expected ErrExhausted, got %v", err)
	}
}

func TestReleaseReusesPort(t *testing.T) {
	a := New(8080, 8081)
	p1, _ := a.Allocate()
	p2, _ := a.Allocate()
	if _, err := a.Allocate(); !errors.Is(err, ErrExhausted) {
		t.Fatal("should be exhausted")
	}
	a.Release(p1)
	p3, err := a.Allocate()
	if err != nil {
		t.Fatalf("Allocate after release: %v", err)
	}
	if p3 != p1 {
		t.Fatalf("expected reuse of %d, got %d", p1, p3)
	}
	_ = p2
}

func TestReleaseIdempotent(t *testing.T) {
	a := New(8080, 8080)
	a.Release(8080)
	a.Release(9999)
	a.Release(8080)
	p, err := a.Allocate()
	if err != nil || p != 8080 {
		t.Fatalf("expected 8080, got %d, err=%v", p, err)
	}
}

func TestMarkUsedSkipsPort(t *testing.T) {
	a := New(8080, 8082)
	if err := a.MarkUsed(8081); err != nil {
		t.Fatalf("MarkUsed: %v", err)
	}
	p1, _ := a.Allocate()
	p2, _ := a.Allocate()
	if p1 != 8080 || p2 != 8082 {
		t.Fatalf("expected 8080 then 8082, got %d then %d", p1, p2)
	}
}

func TestMarkUsedOutOfRange(t *testing.T) {
	a := New(8080, 8082)
	if err := a.MarkUsed(9000); err == nil {
		t.Fatal("expected error for out-of-range port")
	}
	if err := a.MarkUsed(8079); err == nil {
		t.Fatal("expected error for below-range port")
	}
}

func TestConcurrentAllocate(t *testing.T) {
	a := New(8080, 8080+99)
	const workers = 50
	var wg sync.WaitGroup
	results := make(chan int, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, err := a.Allocate()
			if err != nil {
				t.Errorf("Allocate: %v", err)
				return
			}
			results <- p
		}()
	}
	wg.Wait()
	close(results)
	seen := map[int]bool{}
	for p := range results {
		if seen[p] {
			t.Errorf("duplicate allocation of port %d", p)
		}
		seen[p] = true
	}
	if len(seen) != workers {
		t.Fatalf("expected %d unique ports, got %d", workers, len(seen))
	}
}
