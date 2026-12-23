package cluster

import (
	"github.com/cockroachdb/pebble/v2"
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
	// Queue's elastic arena is allocated on the Go heap rather than off-heap,
	// so OffHeapReservedBytes excludes NodeQueueArenaBudgetBytes.
	fixed := plan.OffHeapReservedBytes - plan.NodeRunArenaBudgetBytes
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
			if ms.queueGroup == nil {
				return fallback
			}
			// Queue Arena slabs are allocated on the Go heap, so the Go
			// runtime already accounts for them inside GOMEMLIMIT; do not
			// double-count them as off-heap pool capacity.
			continue
		}
	}
	if n.tablePtr.Load() != table {
		return fallback
	}
	p.floor = max(MinGoMemLimitBytes, plan.GoHeapReservedBytes-plan.stackReserveBytes+stacks)
	return p
}
