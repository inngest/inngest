//go:build !lockrank

package engine

// lifecycleStripedRWMutex is a zero-overhead alias for stripedRWMutex when
// built without -tags lockrank.
type lifecycleStripedRWMutex struct {
	striped stripedRWMutex
}

func (m *lifecycleStripedRWMutex) RLock(stripe uint32)   { m.striped.RLock(stripe) }
func (m *lifecycleStripedRWMutex) RUnlock(stripe uint32) { m.striped.RUnlock(stripe) }
func (m *lifecycleStripedRWMutex) LockAll()              { m.striped.LockAll() }
func (m *lifecycleStripedRWMutex) UnlockAll()            { m.striped.UnlockAll() }
