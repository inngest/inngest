package cluster

import (
	"github.com/cockroachdb/pebble/v2"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
)

type memoryPools struct {
	capacity, used, floor int64
	mounted               bool
}

func startupPools(plan NodeMemoryPlan) memoryPools {
	return memoryPools{
		capacity: plan.OffHeapReservedBytes,
		floor:    max(MinGoMemLimitBytes, plan.GoHeapReservedBytes),
	}
}

func (p *memoryPools) add(limit, used int64) {
	p.capacity += max(limit, used)
	p.used += used
}

func cacheUsage(cache *pebble.Cache) int64 {
	if cache == nil {
		return 0
	}
	return min(cache.MaxSize(), cache.Size())
}

// memoryPools keeps the full startup reservation until the node has applied
// the table.  a partial mount leaves some arena caps out of the sum.
func (n *Node) memoryPools(plan NodeMemoryPlan) memoryPools {
	fallback := startupPools(plan)
	n.mu.RLock()
	table := n.tablePtr.Load()
	if n.closed || table == nil || table.Version == 0 || n.reconciledVer != table.Version ||
		n.reconcileFailVer != 0 || len(n.replicas) == 0 {
		n.mu.RUnlock()
		return fallback
	}
	shards := make([]*mountedShard, 0, len(n.replicas))
	for _, ms := range n.replicas {
		shards = append(shards, ms)
	}
	n.mu.RUnlock()

	// the shared caches and run index keep their startup caps across mounts.
	fixed := plan.OffHeapReservedBytes - plan.NodeRunArenaBudgetBytes - plan.NodeQueueArenaBudgetBytes - plan.NodeQueueFinalizeBudgetBytes
	index := n.RunIndexBudget()
	p := memoryPools{mounted: true}
	p.add(index.LimitBytes(), index.UsedBytes())
	if pebbleUsesOffHeapCGO {
		n.kvCacheMu.Lock()
		used := cacheUsage(n.kvSharedCache)
		n.kvCacheMu.Unlock()
		n.idemCacheMu.Lock()
		used += cacheUsage(n.idemCache)
		n.idemCacheMu.Unlock()
		p.add(max(0, fixed-index.LimitBytes()), used)
	}
	stacks := int64(0)
	for _, ms := range shards {
		if ms.kind == ShardKindRun {
			stacks += GoroutineReservePerRunShardBytes
			if ms.eng == nil {
				return fallback
			}
			limit, allocated := ms.eng.ArenaUsage()
			if limit == 0 {
				return fallback
			}
			p.add(limit, allocated)
		} else {
			stacks += GoroutineReservePerPebbleShardBytes
		}
		if ms.kind == ShardKindQueue {
			if ms.queue == nil {
				return fallback
			}
			var bounded bool
			err := ms.queue.WithTable(func(t *queueengine.Table) error {
				arena, finalize := t.ArenaMaxBytes(), t.FinalizePoolMaxBytes()
				bounded = arena > 0 && finalize > 0
				// unused pages in a mapped slab still need RAM on first write.
				used := min(t.ArenaMappedBytes(), t.ArenaAllocatedBytes()+t.FinalizePoolAllocatedBytes())
				p.add(arena+finalize, used)
				return nil
			})
			if err != nil || !bounded {
				return fallback
			}
		}
	}
	if n.tablePtr.Load() != table {
		return fallback
	}
	p.floor = max(MinGoMemLimitBytes, plan.GoHeapReservedBytes-plan.stackReserveBytes+stacks)
	return p
}
