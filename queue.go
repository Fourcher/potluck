package main

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"
)

// modelQueue is a context-aware FIFO queue for requests targeting the main model engine
// (which serves one slot at a time, -np 1). It gives clients visibility into queue depth and
// position via /potluck/state, and drops cancelled/disconnected clients before they ever reach
// the engine.
type modelQueue struct {
	mu      sync.Mutex
	busy    bool
	active  *queueWaiter
	waiters []*queueWaiter
	nextID  uint64
}

type queueWaiter struct {
	id     uint64
	source string
	since  time.Time
	ready  chan struct{}
}

// QueueEntry describes the active request (Position 0) or a queued waiter (Position >= 1).
type QueueEntry struct {
	Position int    `json:"position"`
	Source   string `json:"source"`
	WaitSec  int    `json:"waitSec"`
}

// QueueSnapshot is exposed in /potluck/state so chat, phone, and API clients can show live
// queue position instead of silently stalling.
type QueueSnapshot struct {
	Active  int          `json:"active"`
	Waiting int          `json:"waiting"`
	Entries []QueueEntry `json:"entries"`
}

func (h *Host) modelQueue() *modelQueue {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.mqueue == nil {
		h.mqueue = &modelQueue{}
	}
	return h.mqueue
}

// reqSource classifies the caller for queue visibility (never exposes user text or secrets).
func reqSource(r *http.Request) string {
	if isShared(r) {
		return "shared"
	}
	if s := strings.TrimSpace(r.Header.Get("X-Potluck-Source")); s != "" {
		if len(s) > 32 {
			s = s[:32]
		}
		return s
	}
	if r.Header.Get("X-Potluck") == "1" {
		return "chat"
	}
	return "api"
}

// Acquire waits in FIFO order for exclusive access to the main model engine, returning a
// release function and how long the request waited in the queue. If ctx is cancelled while
// waiting, the waiter is removed cleanly so subsequent requests are never blocked.
func (q *modelQueue) Acquire(ctx context.Context, source string) (release func(), waited time.Duration, err error) {
	if source == "" {
		source = "api"
	}
	now := time.Now()
	q.mu.Lock()
	q.nextID++
	w := &queueWaiter{id: q.nextID, source: source, since: now, ready: make(chan struct{})}
	if !q.busy {
		q.busy = true
		q.active = w
		q.mu.Unlock()
		return q.makeRelease(w), 0, nil
	}
	q.waiters = append(q.waiters, w)
	q.mu.Unlock()

	select {
	case <-w.ready:
		if ctx.Err() != nil {
			q.release(w)
			return nil, 0, ctx.Err()
		}
		return q.makeRelease(w), time.Since(now), nil
	case <-ctx.Done():
		handedOff := false
		q.mu.Lock()
		idx := -1
		for i, cur := range q.waiters {
			if cur == w {
				idx = i
				break
			}
		}
		if idx >= 0 {
			q.waiters = append(q.waiters[:idx], q.waiters[idx+1:]...)
		} else if q.active == w {
			handedOff = true
		}
		q.mu.Unlock()
		if handedOff {
			q.release(w)
		}
		return nil, 0, ctx.Err()
	}
}

func (q *modelQueue) makeRelease(w *queueWaiter) func() {
	var once sync.Once
	return func() {
		once.Do(func() { q.release(w) })
	}
}

func (q *modelQueue) release(w *queueWaiter) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.active != w {
		return
	}
	if len(q.waiters) == 0 {
		q.busy = false
		q.active = nil
		return
	}
	next := q.waiters[0]
	q.waiters[0] = nil
	q.waiters = q.waiters[1:]
	q.active = next
	close(next.ready)
}

// Snapshot returns the current active and waiting requests in FIFO order.
func (q *modelQueue) Snapshot() QueueSnapshot {
	q.mu.Lock()
	defer q.mu.Unlock()
	now := time.Now()
	snap := QueueSnapshot{
		Waiting: len(q.waiters),
		Entries: make([]QueueEntry, 0, len(q.waiters)+1),
	}
	if q.busy && q.active != nil {
		snap.Active = 1
		snap.Entries = append(snap.Entries, QueueEntry{
			Position: 0,
			Source:   q.active.source,
			WaitSec:  max(0, int(now.Sub(q.active.since).Seconds())),
		})
	}
	for i, w := range q.waiters {
		snap.Entries = append(snap.Entries, QueueEntry{
			Position: i + 1,
			Source:   w.source,
			WaitSec:  max(0, int(now.Sub(w.since).Seconds())),
		})
	}
	return snap
}
