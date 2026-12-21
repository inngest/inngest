package outbox

import (
	"context"
	"sync"
)

type waiterEntry struct {
	done    chan struct{}
	outcome Outcome
	err     error
	waiters int
}

// WaiterHub deduplicates in-memory primary callers waiting on the terminal
// outcome of an outbox OpKey. It is concurrency-safe, panic-safe, leak-free on
// context cancellation, and supports bulk cancellation and permanent close
// latching on primary step-down or shutdown.
type WaiterHub struct {
	mu        sync.Mutex
	entries   map[OpKey]*waiterEntry
	closed    bool
	closedErr error
}

// Subscription is a pre-registered waiter for one OpKey in a WaiterHub.
// Callers use Subscribe before checking durable storage or waking the
// dispatcher so a concurrent Resolve, CancelAll, or Close cannot be missed.
type Subscription struct {
	hub   *WaiterHub
	key   OpKey
	entry *waiterEntry
	once  sync.Once
}

// NewWaiterHub constructs an empty WaiterHub.
func NewWaiterHub() *WaiterHub {
	return &WaiterHub{
		entries: make(map[OpKey]*waiterEntry),
	}
}

func preErroredSubscription(err error) (*Subscription, func()) {
	done := make(chan struct{})
	close(done)
	return &Subscription{
		entry: &waiterEntry{
			done: done,
			err:  err,
		},
	}, func() {}
}

// Subscribe registers a waiter for key under h.mu and returns the Subscription
// along with an idempotent cancel function. Callers should invoke cancel
// (typically via defer cancel()) even if Wait is never called.
//
// If key is invalid or the hub has been closed via Close, Subscribe returns a
// pre-errored Subscription whose Wait immediately returns ErrInvalidOpKey or
// the latched close error.
func (h *WaiterHub) Subscribe(key OpKey) (*Subscription, func()) {
	if !key.Valid() {
		return preErroredSubscription(ErrInvalidOpKey)
	}

	h.mu.Lock()
	if h.closed {
		err := h.closedErr
		h.mu.Unlock()
		return preErroredSubscription(err)
	}
	if h.entries == nil {
		h.entries = make(map[OpKey]*waiterEntry)
	}
	entry := h.entries[key]
	if entry == nil {
		entry = &waiterEntry{done: make(chan struct{})}
		h.entries[key] = entry
	}
	entry.waiters++
	h.mu.Unlock()

	sub := &Subscription{
		hub:   h,
		key:   key,
		entry: entry,
	}
	return sub, sub.cancel
}

func (s *Subscription) cancel() {
	if s == nil || s.hub == nil || s.entry == nil {
		return
	}
	s.once.Do(func() {
		s.hub.mu.Lock()
		s.entry.waiters--
		if s.entry.waiters <= 0 && s.hub.entries[s.key] == s.entry {
			delete(s.hub.entries, s.key)
		}
		s.hub.mu.Unlock()
	})
}

// Wait blocks until the subscribed OpKey resolves via Resolve, is cancelled via
// CancelAll/Close, or ctx is cancelled. Cleanup always runs via defer so panics
// in ctx.Done() cannot leak hub entries.
func (s *Subscription) Wait(ctx context.Context) (Outcome, error) {
	if s == nil || s.entry == nil {
		return Outcome{}, ErrInvalidOpKey
	}
	defer s.cancel()

	// Deliver immediately if Resolve, CancelAll, or Close already fired.
	select {
	case <-s.entry.done:
		if s.entry.err != nil {
			return Outcome{}, s.entry.err
		}
		return cloneOutcome(s.entry.outcome), nil
	default:
	}

	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return Outcome{}, err
	}

	select {
	case <-s.entry.done:
		if s.entry.err != nil {
			return Outcome{}, s.entry.err
		}
		return cloneOutcome(s.entry.outcome), nil
	case <-ctx.Done():
		select {
		case <-s.entry.done:
			if s.entry.err != nil {
				return Outcome{}, s.entry.err
			}
			return cloneOutcome(s.entry.outcome), nil
		default:
			return Outcome{}, ctx.Err()
		}
	}
}

// Wait blocks until Resolve(key, outcome), CancelAll/Close, or ctx cancellation.
// Multiple concurrent Wait calls for the same OpKey share one waiter entry and
// each receives an independent cloned Outcome copy upon resolution.
func (h *WaiterHub) Wait(ctx context.Context, key OpKey) (Outcome, error) {
	if !key.Valid() {
		return Outcome{}, ErrInvalidOpKey
	}
	sub, cancel := h.Subscribe(key)
	defer cancel()
	return sub.Wait(ctx)
}

// Resolve wakes all waiters currently blocked on key with outcome and removes
// key from the hub. Calling Resolve when no waiters are registered is a no-op.
func (h *WaiterHub) Resolve(key OpKey, outcome Outcome) {
	h.mu.Lock()
	entry, ok := h.entries[key]
	if ok {
		entry.outcome = cloneOutcome(outcome)
		delete(h.entries, key)
		close(entry.done)
	}
	h.mu.Unlock()
}

// CancelAll wakes every active waiter currently registered across all keys
// with err (defaulting to context.Canceled if err == nil) and removes them
// from the hub without permanently closing the hub, allowing reuse across
// primary step-down and re-election. Use Close for permanent shutdown.
func (h *WaiterHub) CancelAll(err error) {
	if err == nil {
		err = context.Canceled
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	old := h.entries
	h.entries = make(map[OpKey]*waiterEntry)
	for _, entry := range old {
		entry.err = err
		close(entry.done)
	}
	h.mu.Unlock()
}

// Close cancels all active waiters with err (defaulting to context.Canceled if
// err == nil) and latches the closed state so future Subscribe and Wait calls
// return err immediately. Idempotent.
func (h *WaiterHub) Close(err error) {
	if err == nil {
		err = context.Canceled
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	h.closedErr = err
	old := h.entries
	h.entries = nil
	for _, entry := range old {
		entry.err = err
		close(entry.done)
	}
	h.mu.Unlock()
}

// Len returns the number of distinct OpKeys currently tracked by the hub.
func (h *WaiterHub) Len() int {
	h.mu.Lock()
	n := len(h.entries)
	h.mu.Unlock()
	return n
}

// WaiterCount returns the number of active goroutines currently waiting on key.
func (h *WaiterHub) WaiterCount(key OpKey) int {
	h.mu.Lock()
	var n int
	if entry := h.entries[key]; entry != nil {
		n = entry.waiters
	}
	h.mu.Unlock()
	return n
}
