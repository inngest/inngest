//go:build lockrank

package pebblepool

import (
	"fmt"
	"sync"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
)

// applyMutex enforces lockrank.PebblePoolApply on single-handle acquisitions
// and on the first handle of a multi-partition batch, while verifying strict
// ascending PartitionID order on subsequent handles in the same batch.
type applyMutex struct {
	rank lockrank.Mutex[lockrank.PebblePoolApply]
	mu   sync.Mutex
}

func (m *applyMutex) Lock() {
	m.rank.Lock()
	m.mu.Lock()
}

func (m *applyMutex) Unlock() {
	m.mu.Unlock()
	m.rank.Unlock()
}

func (m *applyMutex) lockOrdered(prevPartID, curPartID partition.PartitionID) {
	if curPartID <= prevPartID {
		panic(fmt.Sprintf("pebblepool: applyMu multi-lock order violation: prev partID=%d cur partID=%d", prevPartID, curPartID))
	}
	m.mu.Lock()
}

func (m *applyMutex) unlockOrdered() {
	m.mu.Unlock()
}
