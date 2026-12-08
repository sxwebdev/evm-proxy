package main

import (
	"context"
	"math/rand/v2"
	"sync"
	"time"
)

type endpoint struct {
	url     string
	secrets []string // to cut out of answers and errors
	readyAt time.Time
	// rejectedUntil: the endpoint did not let us in. It is not waited for, but
	// a long-running proxy tries it again after a while.
	rejectedUntil time.Time
}

// pool hands out endpoints round-robin, skipping those that are rate limited,
// failing or rejected.
type pool struct {
	mu        sync.Mutex
	endpoints []*endpoint
	next      int
	interval  time.Duration // between two requests to one endpoint; 0: no limit
}

// newPool starts from a random endpoint: every run of the CLI is a new process,
// and with a fixed start all of them would load the first one.
func newPool(urls []string, rps int) *pool {
	p := &pool{}
	if rps > 0 {
		p.interval = time.Second / time.Duration(rps)
	}
	for _, u := range urls {
		p.endpoints = append(p.endpoints, &endpoint{url: u, secrets: secretsOf(u)})
	}
	if len(p.endpoints) > 0 {
		p.next = rand.IntN(len(p.endpoints))
	}
	return p
}

// acquire waits for the next usable endpoint.
func (p *pool) acquire(ctx context.Context) (*endpoint, error) {
	for {
		e, readyAt := p.take()
		if e != nil {
			return e, nil
		}
		if readyAt.IsZero() {
			return nil, errNoUsableEndpoints
		}
		if deadline, ok := ctx.Deadline(); ok && deadline.Before(readyAt) {
			return nil, context.DeadlineExceeded // none comes back in time
		}
		if err := sleep(ctx, time.Until(readyAt)); err != nil {
			return nil, err
		}
	}
}

// take returns a ready endpoint, or the moment the earliest one becomes ready.
// Both are zero when none is left.
func (p *pool) take() (*endpoint, time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := time.Now()
	var earliest time.Time
	for i := range p.endpoints {
		idx := (p.next + i) % len(p.endpoints)
		e := p.endpoints[idx]
		if e.rejectedUntil.After(now) {
			continue
		}
		if !e.readyAt.After(now) {
			e.readyAt = now.Add(p.interval)
			p.next = idx + 1
			return e, time.Time{}
		}
		if earliest.IsZero() || e.readyAt.Before(earliest) {
			earliest = e.readyAt
		}
	}
	return nil, earliest
}

// suspend takes the endpoint out of rotation for d.
func (p *pool) suspend(e *endpoint, d time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if until := time.Now().Add(d); until.After(e.readyAt) {
		e.readyAt = until
	}
}

// reject takes the endpoint out of rotation for d; nobody waits for it.
func (p *pool) reject(e *endpoint, d time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e.rejectedUntil = time.Now().Add(d)
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
