package lockrank

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// the process clock measures time in the critical section even when the
// shard clock is paused.  these samples never affect scheduling.
var holdClock = sys.NewRealClock()

type holdCounter struct {
	name string
	ns   atomic.Int64
	_    [104]byte
}

const (
	holdReady = iota
	holdProv
	holdQueueStripe
	holdQueueCommit
	holdColdGate
	holdKVStripe
	holdWAL
)

var holds = [...]holdCounter{
	holdReady:       {name: "ready_hub"},
	holdProv:        {name: "prov_store"},
	holdQueueStripe: {name: "queue_stripe"},
	holdQueueCommit: {name: "queue_commit"},
	holdColdGate:    {name: "queue_cold_gate"},
	holdKVStripe:    {name: "kv_stripe"},
	holdWAL:         {name: "wal"},
}

func counter[R any]() *holdCounter {
	var rank R
	switch any(rank).(type) {
	case QueueReady:
		return &holds[holdReady]
	case QueueProv:
		return &holds[holdProv]
	case QueueStripe:
		return &holds[holdQueueStripe]
	case QueueCommit:
		return &holds[holdQueueCommit]
	case QueueColdGate:
		return &holds[holdColdGate]
	case KVStripe:
		return &holds[holdKVStripe]
	default:
		panic("lockrank unknown timed mutex")
	}
}

func (h *holdCounter) observe(d time.Duration) {
	for prev := h.ns.Load(); int64(d) > prev; prev = h.ns.Load() {
		if h.ns.CompareAndSwap(prev, int64(d)) {
			return
		}
	}
}

// FlushHoldMax reports the longest completed exclusive hold per lock class
// in this process since the previous call.  idle classes report zero.
func FlushHoldMax(emit func(string, time.Duration)) {
	for i := range holds {
		h := &holds[i]
		emit(h.name, time.Duration(h.ns.Swap(0)))
	}
}

type TimedMutex[R any] struct {
	mu    Mutex[R]
	start time.Duration
}

func (m *TimedMutex[R]) Lock() {
	m.mu.Lock()
	m.start = holdClock.MonoNow()
}

func (m *TimedMutex[R]) TryLock() bool {
	if !m.mu.TryLock() {
		return false
	}
	m.start = holdClock.MonoNow()
	return true
}

func (m *TimedMutex[R]) Unlock() {
	d := holdClock.MonoNow() - m.start
	m.mu.Unlock()
	counter[R]().observe(d)
}

type TimedContextMutex[R any] struct {
	mu    ContextMutex[R]
	start time.Duration
}

func (m *TimedContextMutex[R]) Lock() {
	m.mu.Lock()
	m.start = holdClock.MonoNow()
}

func (m *TimedContextMutex[R]) TryLock() bool {
	if !m.mu.TryLock() {
		return false
	}
	m.start = holdClock.MonoNow()
	return true
}

func (m *TimedContextMutex[R]) LockContext(ctx context.Context) error {
	if err := m.mu.LockContext(ctx); err != nil {
		return err
	}
	m.start = holdClock.MonoNow()
	return nil
}

func (m *TimedContextMutex[R]) Unlock() {
	d := holdClock.MonoNow() - m.start
	m.mu.Unlock()
	counter[R]().observe(d)
}

// WALMutex times writers only.  concurrent readers share the lock and
// cannot share a start time.
type WALMutex struct {
	sync.RWMutex
	start time.Duration
}

func (m *WALMutex) Lock() {
	m.RWMutex.Lock()
	m.start = holdClock.MonoNow()
}

func (m *WALMutex) TryLock() bool {
	if !m.RWMutex.TryLock() {
		return false
	}
	m.start = holdClock.MonoNow()
	return true
}

func (m *WALMutex) Unlock() {
	d := holdClock.MonoNow() - m.start
	m.RWMutex.Unlock()
	holds[holdWAL].observe(d)
}
