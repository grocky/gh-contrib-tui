package ghapi

import (
	"context"
	"sync"
	"time"
)

// searchInterval spaces search requests: GitHub allows 30 a minute for an
// authenticated user, across every search endpoint.
const searchInterval = 2 * time.Second

// searchPacer holds search requests at least one interval apart, across every
// fetch sharing the client. A dashboard fetches the whole team at once, and
// each fetch pages through several searches; sent as they come, those bursts
// are what trip GitHub's secondary limits.
type searchPacer struct {
	interval time.Duration
	now      func() time.Time
	sleep    func(context.Context, time.Duration) error

	mu   sync.Mutex
	next time.Time // the earliest the next search may go
}

func newSearchPacer(interval time.Duration, now func() time.Time, sleep func(context.Context, time.Duration) error) *searchPacer {
	return &searchPacer{interval: interval, now: now, sleep: sleep}
}

// wait blocks until this caller's turn to search. Turns are handed out in
// arrival order, so the lock is held only to take a ticket, never while
// waiting.
func (p *searchPacer) wait(ctx context.Context) error {
	p.mu.Lock()
	now := p.now()
	at := p.next
	if at.Before(now) {
		at = now
	}
	p.next = at.Add(p.interval)
	p.mu.Unlock()

	if d := at.Sub(now); d > 0 {
		return p.sleep(ctx, d)
	}
	return ctx.Err()
}
