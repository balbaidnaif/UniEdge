package portalloc

import (
	"errors"
	"fmt"
	"sync"
)

var ErrExhausted = errors.New("portalloc: no free ports in range")

type Allocator struct {
	mu   sync.Mutex
	min  int
	max  int
	used map[int]struct{}
}

func New(min, max int) *Allocator {
	return &Allocator{
		min:  min,
		max:  max,
		used: make(map[int]struct{}),
	}
}

func (a *Allocator) Allocate() (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for p := a.min; p <= a.max; p++ {
		if _, taken := a.used[p]; !taken {
			a.used[p] = struct{}{}
			return p, nil
		}
	}
	return 0, ErrExhausted
}

func (a *Allocator) Release(port int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.used, port)
}

func (a *Allocator) MarkUsed(port int) error {
	if port < a.min || port > a.max {
		return fmt.Errorf("portalloc: port %d out of range [%d,%d]", port, a.min, a.max)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.used[port] = struct{}{}
	return nil
}
