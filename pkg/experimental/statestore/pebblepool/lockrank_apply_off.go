//go:build !lockrank

package pebblepool

import (
	"sync"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
)

// applyMutex is a zero-overhead sync.Mutex wrapper when built without -tags lockrank.
type applyMutex struct {
	sync.Mutex
}

func (m *applyMutex) lockOrdered(_, _ partition.PartitionID) {
	m.Mutex.Lock()
}

func (m *applyMutex) unlockOrdered() {
	m.Mutex.Unlock()
}
