package lockrank

import (
	"context"
	"sync"
)

// ContextMutex lets a caller stop waiting for a lock of rank R when its
// deadline expires.  the zero value is unlocked.
type ContextMutex[R any] struct {
	once sync.Once
	gate chan struct{}
}

func (m *ContextMutex[R]) init() {
	m.gate = make(chan struct{}, 1)
}

func (m *ContextMutex[R]) TryLock() bool {
	m.once.Do(m.init)
	select {
	case m.gate <- struct{}{}:
		acquire[R](m, false)
		return true
	default:
		return false
	}
}

func (m *ContextMutex[R]) Lock() {
	m.once.Do(m.init)
	acquire[R](m, true)
	m.gate <- struct{}{}
}

func (m *ContextMutex[R]) LockContext(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	m.once.Do(m.init)
	acquire[R](m, true)
	if ctx.Err() != nil {
		release(m)
		return context.Cause(ctx)
	}
	select {
	case m.gate <- struct{}{}:
		// cancellation and the lock can become available together.
		if ctx.Err() != nil {
			m.Unlock()
			return context.Cause(ctx)
		}
		return nil
	case <-ctx.Done():
		release(m)
		return context.Cause(ctx)
	}
}

func (m *ContextMutex[R]) Unlock() {
	release(m)
	select {
	case <-m.gate:
	default:
		panic("unlock of unlocked ContextMutex")
	}
}
