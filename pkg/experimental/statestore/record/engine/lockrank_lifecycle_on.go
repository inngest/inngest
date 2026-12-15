//go:build lockrank

package engine

import "github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"

// lifecycleStripedRWMutex wraps stripedRWMutex with lockrank.RunLifecycle
// verification in -tags lockrank builds.
type lifecycleStripedRWMutex struct {
	rank    lockrank.RWMutex[lockrank.RunLifecycle]
	striped stripedRWMutex
}

func (m *lifecycleStripedRWMutex) RLock(stripe uint32) {
	m.rank.RLock()
	m.striped.RLock(stripe)
}

func (m *lifecycleStripedRWMutex) RUnlock(stripe uint32) {
	m.striped.RUnlock(stripe)
	m.rank.RUnlock()
}

func (m *lifecycleStripedRWMutex) LockAll() {
	m.rank.Lock()
	m.striped.LockAll()
}

func (m *lifecycleStripedRWMutex) UnlockAll() {
	m.striped.UnlockAll()
	m.rank.Unlock()
}
