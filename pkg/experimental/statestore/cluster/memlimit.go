package cluster

import (
	"bytes"
	"fmt"
	"math"
	"math/bits"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
)

const (
	// MinAutoRunIndexBudgetBytes is the lower bound applied when auto-deriving
	// a node-wide RunIndex off-heap budget from detected system/cgroup memory
	// (or when memory detection is unavailable).
	MinAutoRunIndexBudgetBytes int64 = 64 << 20 // 64 MiB

	defaultAutoRunIndexBudgetPercent = 40

	// DefaultMinIdemBlockCacheBytes is the minimum block cache headroom
	// reserved for Idem Pebble SST index, Bloom filter, and hot data blocks
	// after accounting for active and recycled memtables across all mounted
	// Idem replicas on a node.
	DefaultMinIdemBlockCacheBytes int64 = 32 << 20 // 32 MiB

	// DefaultIdemPebbleMemTableBytes is the default per-replica Pebble
	// memtable size for disk-backed Idem shards (8 MiB).
	DefaultIdemPebbleMemTableBytes int64 = 8 << 20 // 8 MiB

	// MinGoMemLimitBytes is the lowest GOMEMLIMIT value recommended by
	// PlanNodeMemoryBudget when node memory is known.
	MinGoMemLimitBytes int64 = 64 << 20 // 64 MiB

	// DefaultPerShardMaxRunArenaBytes caps any single Run shard's slab arena
	// when deriving per-shard caps from the node-wide Run arena budget.
	DefaultPerShardMaxRunArenaBytes int64 = 512 << 20 // 512 MiB

	// DefaultPerShardMaxQueueArenaBytes caps any single Queue shard's off-heap
	// user-data arena (1 GiB) when deriving per-shard caps from the node-wide
	// Queue arena budget (15% of node RAM by default). Slabs are allocated lazily
	// and PlanNodeMemoryBudget scales shards down automatically on dense or
	// small-RAM hosts, while sparse high-RAM hosts get enough headroom to pair
	// with DefaultMaxKHot (512) without premature cold spills.
	// Higher: more hot items kept off-heap per shard on sparse nodes, at the
	// cost of larger per-shard off-heap reservation.
	// Lower: tighter per-shard off-heap ceiling, at the cost of earlier cold
	// spills and underutilized node Queue arena budget on large hosts.
	DefaultPerShardMaxQueueArenaBytes int64 = 1 << 30 // 1 GiB

	// DefaultWALMaxPendingBytes is the default node-wide WAL pending write
	// buffer budget accounted against Go heap reservations.
	DefaultWALMaxPendingBytes int64 = 64 << 20 // 64 MiB

	// DefaultQueueFinalizePoolPerShardBytes is the nominal per-Queue-replica
	// off-heap finalize pool reservation before capping to the node share.
	DefaultQueueFinalizePoolPerShardBytes int64 = 16 << 20 // 16 MiB

	// MinPerShardRunArenaBytes is the lower bound for derived per-shard Run
	// slab arena sizes (NumSizeClasses + 2 slabs = 8 * 4 MiB = 32 MiB) so every
	// slab size class has space for an active slab plus 2 slabs of headroom.
	MinPerShardRunArenaBytes int64 = int64(engine.NumSizeClasses+2) * int64(engine.SlabSize) // 32 MiB

	// MinPerShardQueueArenaBytes is the lower bound for derived per-shard Queue
	// user-data arena sizes (4 MiB).
	MinPerShardQueueArenaBytes int64 = 4 << 20 // 4 MiB

	// MinPerShardQueueFinalizePoolBytes is the lower bound for derived
	// per-shard Queue finalize slab pool sizes (1 MiB).
	MinPerShardQueueFinalizePoolBytes int64 = 1 << 20 // 1 MiB

	// MinPerShardArenaBytes aliases MinPerShardQueueArenaBytes for backward
	// compatibility with callers expecting the 4 MiB floor.
	MinPerShardArenaBytes int64 = MinPerShardQueueArenaBytes

	// MinPerShardTailBytes and MaxPerShardTailBytes bound the derived per-shard
	// replication tail ring byte cap.
	MinPerShardTailBytes int64 = 1 << 20   // 1 MiB
	MaxPerShardTailBytes int64 = 128 << 20 // 128 MiB

	// MinPerShardStagingBytes and MaxPerShardStagingBytes bound the derived
	// per-shard WAL staging byte cap.
	MinPerShardStagingBytes int64 = 1 << 20   // 1 MiB
	MaxPerShardStagingBytes int64 = 128 << 20 // 128 MiB

	// MinNodeTailBudgetBytes and MaxNodeTailBudgetBytes clamp the default
	// node-wide replication tail budget (10% of node RAM).
	MinNodeTailBudgetBytes int64 = 16 << 20 // 16 MiB
	MaxNodeTailBudgetBytes int64 = 2 << 30  // 2 GiB

	// MinNodeStagingBudgetBytes and MaxNodeStagingBudgetBytes clamp the default
	// node-wide staging budget (10% of node RAM).
	MinNodeStagingBudgetBytes int64 = 16 << 20 // 16 MiB
	MaxNodeStagingBudgetBytes int64 = 2 << 30  // 2 GiB

	// GoroutineReservePerPebbleShardBytes accounts for goroutine stacks of
	// Pebble-backed shards (KV, Queue, Idem; ~21 goroutines per shard).
	GoroutineReservePerPebbleShardBytes int64 = 256 << 10 // 256 KiB

	// GoroutineReservePerRunShardBytes accounts for goroutine stacks of a Run
	// shard.
	GoroutineReservePerRunShardBytes int64 = 64 << 10 // 64 KiB

	defaultNodeRunArenaBudgetPercent      = 25
	defaultNodeQueueArenaBudgetPercent    = 15
	defaultNodeQueueFinalizeBudgetPercent = 5
	defaultNodeTailBudgetPercent          = 10
	defaultNodeStagingBudgetPercent       = 10
	maxOffHeapReservePercent              = 65
	maxTotalReservePercent                = 90
	goMemLimitHeadroomPercent             = 85

	fallbackNodeRunArenaBytes      int64 = 4 << 30
	fallbackNodeQueueArenaBytes    int64 = 2 << 30
	fallbackNodeQueueFinalizeBytes int64 = 512 << 20
	fallbackNodeTailBudgetBytes    int64 = 128 << 20
	fallbackNodeStagingBudgetBytes int64 = 128 << 20

	// cgroupV1UnlimitedSentinel filters out the Linux cgroup v1 "no limit"
	// sentinel values (typically ~PAGE_ALIGN(LLONG_MAX) ≈ 9.2e18).
	cgroupV1UnlimitedSentinel int64 = 1 << 60
)

// DetectSystemMemoryBytes returns the effective RAM limit in bytes available to
// the current process (respecting Linux cgroup v2/v1 memory limits capped by
// host RAM, macOS hw.memsize, or 0 when unavailable).
func DetectSystemMemoryBytes() int64 {
	return detectSystemMemoryBytes()
}

// DefaultAutoRunIndexBudgetBytes returns 40% of DetectSystemMemoryBytes(),
// clamped to at least MinAutoRunIndexBudgetBytes (64 MiB).
func DefaultAutoRunIndexBudgetBytes() int64 {
	return autoRunIndexBudgetForMemory(DetectSystemMemoryBytes())
}

func autoRunIndexBudgetForMemory(memBytes int64) int64 {
	if memBytes <= 0 {
		return MinAutoRunIndexBudgetBytes
	}
	// Compute 40% without int64 multiplication overflow.
	budget := (memBytes/100)*defaultAutoRunIndexBudgetPercent +
		((memBytes%100)*defaultAutoRunIndexBudgetPercent)/100
	if budget < MinAutoRunIndexBudgetBytes {
		return MinAutoRunIndexBudgetBytes
	}
	return budget
}

// DefaultNodeReplByteBudgetBytes returns the memory-scaled node-wide sender
// replication byte budget: clamp(memBytes/16, 16 MiB, 512 MiB).
func DefaultNodeReplByteBudgetBytes() int64 {
	return replNodeByteBudgetForMemory(DetectSystemMemoryBytes())
}

func replNodeByteBudgetForMemory(memBytes int64) int64 {
	const (
		minBudget     int64 = 16 << 20
		maxBudget     int64 = 512 << 20
		fallbackBytes int64 = 128 << 20
	)
	if memBytes <= 0 {
		return fallbackBytes
	}
	return min(max(memBytes/16, minBudget), maxBudget)
}

// DefaultNodeReplOversizedSlots returns the bounded concurrency cap for
// oversized single-record replication batches: clamp(memBytes/32 MiB, 2, 16).
func DefaultNodeReplOversizedSlots() int {
	return replOversizedSlotsForMemory(DetectSystemMemoryBytes())
}

func replOversizedSlotsForMemory(memBytes int64) int {
	const (
		minSlots      = 2
		maxSlots      = 16
		fallbackSlots = 4
	)
	if memBytes <= 0 {
		return fallbackSlots
	}
	slots := memBytes / (32 << 20)
	if slots < minSlots {
		return minSlots
	}
	if slots > maxSlots {
		return maxSlots
	}
	return int(slots)
}

// DefaultNodeBulkRecvBudgetBytes returns the memory-scaled node-wide TCP bulk
// receive budget: clamp(memBytes/16, 64 MiB, 512 MiB).
func DefaultNodeBulkRecvBudgetBytes() int64 {
	return nodeBulkRecvBudgetForMemory(DetectSystemMemoryBytes())
}

func nodeBulkRecvBudgetForMemory(memBytes int64) int64 {
	const (
		minBudget     int64 = 64 << 20
		maxBudget     int64 = 512 << 20
		fallbackBytes int64 = 256 << 20
	)
	if memBytes <= 0 {
		return fallbackBytes
	}
	return min(max(memBytes/16, minBudget), maxBudget)
}

// DefaultPerPeerReplMaxInFlightBytes returns the memory-scaled per-peer
// in-flight replication byte cap:
// min(DefaultReplMaxInFlightBytes, max(1 MiB, memBytes / (40 * max(1, totalShards)))).
func DefaultPerPeerReplMaxInFlightBytes(totalShards int) int {
	return perPeerReplMaxInFlightBytesForMemory(DetectSystemMemoryBytes(), totalShards)
}

func perPeerReplMaxInFlightBytesForMemory(memBytes int64, totalShards int) int {
	const (
		minPerPeer = 1 << 20
		maxPerPeer = DefaultReplMaxInFlightBytes
	)
	if memBytes <= 0 {
		return maxPerPeer
	}
	denom := int64(40 * max(1, totalShards))
	perPeer := memBytes / denom
	if perPeer < minPerPeer {
		return minPerPeer
	}
	if perPeer > maxPerPeer {
		return maxPerPeer
	}
	return int(perPeer)
}

// RequiredIdemPebbleCacheBytes returns the minimum shared Idem Pebble cache
// size in bytes needed to fit two memtables (active plus recycled) for every
// mounted Idem replica while retaining at least minBlockCacheBytes for index,
// filter, and hot data blocks.
func RequiredIdemPebbleCacheBytes(
	minBlockCacheBytes int64,
	idemReplicas int,
	memTableBytes int64,
) (int64, error) {
	if minBlockCacheBytes < 0 || idemReplicas < 0 || memTableBytes < 0 {
		return 0, fmt.Errorf(
			"cluster: shared pebble idem cache budget arguments invalid (minBlock=%d idemReplicas=%d idemMem=%d): %w",
			minBlockCacheBytes, idemReplicas, memTableBytes, statestore.ErrInvalidArg,
		)
	}
	var idemBudget int64
	if idemReplicas > 0 {
		if memTableBytes <= 0 {
			return 0, fmt.Errorf("cluster: idem memtable size must be > 0 when idemReplicas=%d: %w",
				idemReplicas, statestore.ErrInvalidArg)
		}
		if memTableBytes > math.MaxInt64/2 {
			return 0, fmt.Errorf("cluster: shared pebble idem cache budget overflow for memTableBytes=%d: %w",
				memTableBytes, statestore.ErrInvalidArg)
		}
		perIdem := 2 * memTableBytes
		if int64(idemReplicas) > math.MaxInt64/perIdem {
			return 0, fmt.Errorf("cluster: shared pebble idem cache budget overflow for idemReplicas=%d memTableBytes=%d: %w",
				idemReplicas, memTableBytes, statestore.ErrInvalidArg)
		}
		idemBudget = int64(idemReplicas) * perIdem
	}
	if idemBudget > math.MaxInt64-minBlockCacheBytes {
		return 0, fmt.Errorf("cluster: shared pebble idem cache budget overflow combining memtables (%d) and minBlockCache (%d): %w",
			idemBudget, minBlockCacheBytes, statestore.ErrInvalidArg)
	}
	return idemBudget + minBlockCacheBytes, nil
}

// ValidateIdemPebbleCacheBudget verifies that a node's shared Idem Pebble cache
// is large enough to fit two memtables (active plus recycled) for every
// mounted Idem replica while retaining at least minBlockCacheBytes for index,
// filter, and hot data blocks.
func ValidateIdemPebbleCacheBudget(
	cacheBytes, minBlockCacheBytes int64,
	idemReplicas int,
	memTableBytes int64,
) error {
	if cacheBytes <= 0 || minBlockCacheBytes < 0 || idemReplicas < 0 || memTableBytes < 0 {
		return fmt.Errorf(
			"cluster: shared pebble idem cache budget arguments invalid (cache=%d minBlock=%d idemReplicas=%d idemMem=%d): %w",
			cacheBytes, minBlockCacheBytes, idemReplicas, memTableBytes, statestore.ErrInvalidArg,
		)
	}
	required, err := RequiredIdemPebbleCacheBytes(minBlockCacheBytes, idemReplicas, memTableBytes)
	if err != nil {
		return err
	}
	if cacheBytes < required {
		return fmt.Errorf(
			"cluster: shared pebble idem cache %d bytes < required %d bytes (%d idem replicas * 2 * %d + %d min block cache): %w",
			cacheBytes, required, idemReplicas, memTableBytes, minBlockCacheBytes, statestore.ErrInvalidArg,
		)
	}
	return nil
}

// NodeMemoryBudgetConfig configures node-level off-heap, Go-heap, and per-shard
// memory planning. Zero-valued fields are derived from NodeTotalBytes (or
// DetectSystemMemoryBytes() when NodeTotalBytes == 0) and replica counts.
type NodeMemoryBudgetConfig struct {
	NodeTotalBytes int64 // 0 -> DetectSystemMemoryBytes()

	RunReplicas   int
	QueueReplicas int
	KVReplicas    int
	IdemReplicas  int

	NodeRunArenaBudgetBytes   int64
	RunIndexBudgetBytes       int64
	NodeQueueArenaBudgetBytes int64
	QueueFinalizePoolMaxBytes int64
	KVCacheBytes              int64
	IdemPebbleCacheBytes      int64

	NodeTailBudgetBytes     int64
	NodeStagingBudgetBytes  int64
	WALMaxPendingBytes      int64
	ReplNodeByteBudgetBytes int64
	BulkRecvBudgetBytes     int64

	PerShardMaxRunArenaBytes   int64
	PerShardMaxQueueArenaBytes int64

	// UnknownReplicaCounts indicates that this node is joining an existing
	// cluster without known shard/replica counts. When true, node-level Run
	// arena, Queue arena, and Queue finalize budgets reserve their full default
	// node percentages instead of capping to a single replica's per-shard max,
	// and per-shard floor checks are deferred until shards actually mount.
	UnknownReplicaCounts bool
}

// NodeMemoryPlan summarizes node-level off-heap and Go-heap reservations,
// recommended GOMEMLIMIT, effective node-wide budgets, and derived per-shard
// memory caps.
type NodeMemoryPlan struct {
	NodeTotalBytes        int64
	OffHeapReservedBytes  int64
	GoHeapReservedBytes   int64
	RecommendedGoMemLimit int64

	// Effective node-wide budgets after deriving defaults. All five budgets
	// govern dynamic per-shard cap rebalancing when shards mount or unmount.
	NodeRunArenaBudgetBytes      int64
	NodeQueueArenaBudgetBytes    int64
	NodeQueueFinalizeBudgetBytes int64
	NodeTailBudgetBytes          int64
	NodeStagingBudgetBytes       int64

	PerShardRunArenaBytes          int64
	PerShardQueueArenaBytes        int64
	PerShardQueueFinalizePoolBytes int64
	PerShardTailMaxBytes           int64
	PerShardStagingMaxBytes        int64
}

// DerivePerShardMemoryCaps divides node-level Run arena, Queue arena, and
// replication tail budgets across the currently mounted shard counts, honoring
// per-shard minimums, maximums, and 4 MiB Run slab alignment.
func DerivePerShardMemoryCaps(
	runBudget, queueBudget, tailBudget, maxRun, maxQueue int64,
	runCount, queueCount, totalCount int,
) (perShardRun, perShardQueue, perShardTail int64) {
	if maxRun <= 0 {
		maxRun = DefaultPerShardMaxRunArenaBytes
	}
	if maxQueue <= 0 {
		maxQueue = DefaultPerShardMaxQueueArenaBytes
	}
	if runCount > 0 && runBudget > 0 {
		perShard := floorTo4MiB(min(maxRun, runBudget/int64(runCount)))
		if perShard < MinPerShardRunArenaBytes {
			perShard = MinPerShardRunArenaBytes
		}
		perShardRun = perShard
	}
	if queueCount > 0 && queueBudget > 0 {
		perShard := min(maxQueue, queueBudget/int64(queueCount))
		if perShard < MinPerShardQueueArenaBytes {
			perShard = MinPerShardQueueArenaBytes
		}
		perShardQueue = perShard
	}
	if tailBudget > 0 {
		denom := max(int64(1), int64(totalCount))
		perShardTail = clampInt64(tailBudget/denom, MinPerShardTailBytes, MaxPerShardTailBytes)
	}
	return perShardRun, perShardQueue, perShardTail
}

// DerivePerShardFinalizeAndStagingCaps divides node-level Queue finalize pool
// and WAL staging budgets across currently mounted shard counts, honoring
// per-shard minimums and maximums.
func DerivePerShardFinalizeAndStagingCaps(
	finalizeBudget, stagingBudget, maxFinalize int64,
	queueCount, totalCount int,
) (perShardFinalize, perShardStaging int64) {
	if maxFinalize <= 0 {
		maxFinalize = DefaultQueueFinalizePoolPerShardBytes
	}
	if queueCount > 0 && finalizeBudget > 0 {
		perShard := min(maxFinalize, finalizeBudget/int64(queueCount))
		if perShard < MinPerShardQueueFinalizePoolBytes {
			perShard = MinPerShardQueueFinalizePoolBytes
		}
		perShardFinalize = perShard
	}
	if stagingBudget > 0 {
		denom := max(int64(1), int64(totalCount))
		perShardStaging = clampInt64(stagingBudget/denom, MinPerShardStagingBytes, MaxPerShardStagingBytes)
	}
	return perShardFinalize, perShardStaging
}

// PlanNodeMemoryBudget computes and validates a CGO-aware node memory budget
// plan from cfg.
func PlanNodeMemoryBudget(cfg NodeMemoryBudgetConfig) (NodeMemoryPlan, error) {
	return planNodeMemoryBudget(cfg, pebbleUsesOffHeapCGO)
}

func planNodeMemoryBudget(cfg NodeMemoryBudgetConfig, pebbleOffHeap bool) (NodeMemoryPlan, error) {
	if cfg.NodeTotalBytes < 0 ||
		cfg.RunReplicas < 0 || cfg.QueueReplicas < 0 || cfg.KVReplicas < 0 || cfg.IdemReplicas < 0 ||
		cfg.NodeRunArenaBudgetBytes < 0 || cfg.RunIndexBudgetBytes < 0 ||
		cfg.NodeQueueArenaBudgetBytes < 0 || cfg.QueueFinalizePoolMaxBytes < 0 ||
		cfg.KVCacheBytes < 0 || cfg.IdemPebbleCacheBytes < 0 ||
		cfg.NodeTailBudgetBytes < 0 || cfg.NodeStagingBudgetBytes < 0 ||
		cfg.WALMaxPendingBytes < 0 || cfg.ReplNodeByteBudgetBytes < 0 || cfg.BulkRecvBudgetBytes < 0 ||
		cfg.PerShardMaxRunArenaBytes < 0 || cfg.PerShardMaxQueueArenaBytes < 0 {
		return NodeMemoryPlan{}, fmt.Errorf("cluster: node memory budget arguments must be non-negative: %w", statestore.ErrInvalidArg)
	}

	nodeTotal := cfg.NodeTotalBytes
	if nodeTotal == 0 {
		nodeTotal = DetectSystemMemoryBytes()
	}

	perShardMaxRunArena := cfg.PerShardMaxRunArenaBytes
	if perShardMaxRunArena == 0 {
		perShardMaxRunArena = DefaultPerShardMaxRunArenaBytes
	}
	perShardMaxQueueArena := cfg.PerShardMaxQueueArenaBytes
	if perShardMaxQueueArena == 0 {
		perShardMaxQueueArena = DefaultPerShardMaxQueueArenaBytes
	}

	// Derive node-level Run arena budget (default 25% of node RAM when
	// RunReplicas > 0; capped at RunReplicas * perShardMaxRunArena when
	// replica counts are known so sparse nodes do not over-reserve unused
	// arena bytes, and kept at full 25% when UnknownReplicaCounts is set).
	autoRunArena := cfg.NodeRunArenaBudgetBytes == 0 && cfg.RunReplicas > 0
	nodeRunArena := cfg.NodeRunArenaBudgetBytes
	if autoRunArena {
		if cfg.UnknownReplicaCounts {
			if nodeTotal > 0 {
				nodeRunArena = percentOf(nodeTotal, defaultNodeRunArenaBudgetPercent)
			} else {
				nodeRunArena = fallbackNodeRunArenaBytes
			}
		} else {
			maxUseful, ok := mulCheckedInt64(int64(cfg.RunReplicas), perShardMaxRunArena)
			if !ok {
				maxUseful = math.MaxInt64
			}
			if nodeTotal > 0 {
				nodeRunArena = min(percentOf(nodeTotal, defaultNodeRunArenaBudgetPercent), maxUseful)
			} else {
				nodeRunArena = min(fallbackNodeRunArenaBytes, maxUseful)
			}
		}
	}

	// Derive node-level Queue arena budget (default 15% of node RAM when
	// QueueReplicas > 0; capped at QueueReplicas * perShardMaxQueueArena when
	// replica counts are known, and kept at full 15% when UnknownReplicaCounts).
	autoQueueArena := cfg.NodeQueueArenaBudgetBytes == 0 && cfg.QueueReplicas > 0
	nodeQueueArena := cfg.NodeQueueArenaBudgetBytes
	if autoQueueArena {
		if cfg.UnknownReplicaCounts {
			if nodeTotal > 0 {
				nodeQueueArena = percentOf(nodeTotal, defaultNodeQueueArenaBudgetPercent)
			} else {
				nodeQueueArena = fallbackNodeQueueArenaBytes
			}
		} else {
			maxUseful, ok := mulCheckedInt64(int64(cfg.QueueReplicas), perShardMaxQueueArena)
			if !ok {
				maxUseful = math.MaxInt64
			}
			if nodeTotal > 0 {
				nodeQueueArena = min(percentOf(nodeTotal, defaultNodeQueueArenaBudgetPercent), maxUseful)
			} else {
				nodeQueueArena = min(fallbackNodeQueueArenaBytes, maxUseful)
			}
		}
	}

	// Derive Queue finalize pool budget (default 5% of node RAM when
	// QueueReplicas > 0; capped at QueueReplicas * DefaultQueueFinalizePoolPerShardBytes
	// when replica counts are known so the reservation matches actual allocation,
	// and kept at full 5% when UnknownReplicaCounts is set).
	autoQueueFinalize := cfg.QueueFinalizePoolMaxBytes == 0 && cfg.QueueReplicas > 0
	queueFinalizePool := cfg.QueueFinalizePoolMaxBytes
	if autoQueueFinalize {
		if cfg.UnknownReplicaCounts {
			if nodeTotal > 0 {
				queueFinalizePool = percentOf(nodeTotal, defaultNodeQueueFinalizeBudgetPercent)
			} else {
				queueFinalizePool = fallbackNodeQueueFinalizeBytes
			}
		} else {
			raw, ok := mulCheckedInt64(int64(cfg.QueueReplicas), DefaultQueueFinalizePoolPerShardBytes)
			if !ok {
				raw = math.MaxInt64
			}
			if nodeTotal > 0 {
				queueFinalizePool = min(raw, percentOf(nodeTotal, defaultNodeQueueFinalizeBudgetPercent))
			} else {
				queueFinalizePool = min(raw, fallbackNodeQueueFinalizeBytes)
			}
		}
	}

	nodeTail := cfg.NodeTailBudgetBytes
	if nodeTail == 0 {
		if nodeTotal > 0 {
			nodeTail = clampInt64(percentOf(nodeTotal, defaultNodeTailBudgetPercent), MinNodeTailBudgetBytes, MaxNodeTailBudgetBytes)
		} else {
			nodeTail = fallbackNodeTailBudgetBytes
		}
	}

	nodeStaging := cfg.NodeStagingBudgetBytes
	if nodeStaging == 0 {
		if nodeTotal > 0 {
			nodeStaging = clampInt64(percentOf(nodeTotal, defaultNodeStagingBudgetPercent), MinNodeStagingBudgetBytes, MaxNodeStagingBudgetBytes)
		} else {
			nodeStaging = fallbackNodeStagingBudgetBytes
		}
	}

	walMaxPending := cfg.WALMaxPendingBytes
	if walMaxPending == 0 {
		walMaxPending = DefaultWALMaxPendingBytes
	}

	replByteBudget := cfg.ReplNodeByteBudgetBytes
	if replByteBudget == 0 {
		replByteBudget = replNodeByteBudgetForMemory(nodeTotal)
	}

	bulkRecvBudget := cfg.BulkRecvBudgetBytes
	if bulkRecvBudget == 0 {
		bulkRecvBudget = nodeBulkRecvBudgetForMemory(nodeTotal)
	}

	// Account for goroutine stacks: 256 KiB per Pebble-backed shard
	// (KV/Queue/Idem, ~21 goroutines each) + 64 KiB per Run shard.
	pebbleShards, ok := addCheckedInt64(int64(cfg.KVReplicas), int64(cfg.QueueReplicas))
	if !ok {
		return NodeMemoryPlan{}, fmt.Errorf("cluster: replica count overflow: %w", statestore.ErrInvalidArg)
	}
	pebbleShards, ok = addCheckedInt64(pebbleShards, int64(cfg.IdemReplicas))
	if !ok {
		return NodeMemoryPlan{}, fmt.Errorf("cluster: replica count overflow: %w", statestore.ErrInvalidArg)
	}
	pebbleGoroutineBytes, ok := mulCheckedInt64(pebbleShards, GoroutineReservePerPebbleShardBytes)
	if !ok {
		return NodeMemoryPlan{}, fmt.Errorf("cluster: pebble goroutine stack reserve overflow: %w", statestore.ErrInvalidArg)
	}
	runGoroutineBytes, ok := mulCheckedInt64(int64(cfg.RunReplicas), GoroutineReservePerRunShardBytes)
	if !ok {
		return NodeMemoryPlan{}, fmt.Errorf("cluster: run goroutine stack reserve overflow: %w", statestore.ErrInvalidArg)
	}
	goroutineReserve, ok := addCheckedInt64(pebbleGoroutineBytes, runGoroutineBytes)
	if !ok {
		return NodeMemoryPlan{}, fmt.Errorf("cluster: goroutine stack reserve overflow: %w", statestore.ErrInvalidArg)
	}

	totalShards, ok := addCheckedInt64(pebbleShards, int64(cfg.RunReplicas))
	if !ok {
		return NodeMemoryPlan{}, fmt.Errorf("cluster: total shard count overflow: %w", statestore.ErrInvalidArg)
	}

	pebbleCaches, ok := addCheckedInt64(cfg.KVCacheBytes, cfg.IdemPebbleCacheBytes)
	if !ok {
		return NodeMemoryPlan{}, fmt.Errorf("cluster: pebble cache budget overflow: %w", statestore.ErrInvalidArg)
	}

	goHeap, ok := sumCheckedInt64(nodeTail, nodeStaging, walMaxPending, replByteBudget, bulkRecvBudget, goroutineReserve)
	if !ok {
		return NodeMemoryPlan{}, fmt.Errorf("cluster: go-heap memory budget overflow: %w", statestore.ErrInvalidArg)
	}
	if !pebbleOffHeap {
		goHeap, ok = addCheckedInt64(goHeap, pebbleCaches)
		if !ok {
			return NodeMemoryPlan{}, fmt.Errorf("cluster: go-heap memory budget overflow with pebble caches: %w", statestore.ErrInvalidArg)
		}
	}

	// When nodeTotal is known and mandatory off-heap caches (e.g. auto-sized
	// Pebble caches on dense 256x4 nodes) plus default auto-derived off-heap
	// arena percentages exceed the off-heap/total headroom, scale ONLY the
	// auto-derived arena defaults proportionally into the remaining off-heap
	// room. Explicit budgets are never reduced, and per-shard minimum floor
	// checks below still reject infeasible shard densities honestly.
	if nodeTotal > 0 {
		var autoTotal, fixedOffHeap int64
		if autoRunArena {
			autoTotal, ok = addCheckedInt64(autoTotal, nodeRunArena)
			if !ok {
				return NodeMemoryPlan{}, fmt.Errorf("cluster: auto off-heap budget overflow: %w", statestore.ErrInvalidArg)
			}
		} else {
			fixedOffHeap, ok = addCheckedInt64(fixedOffHeap, nodeRunArena)
			if !ok {
				return NodeMemoryPlan{}, fmt.Errorf("cluster: off-heap memory budget overflow: %w", statestore.ErrInvalidArg)
			}
		}
		if autoQueueArena {
			autoTotal, ok = addCheckedInt64(autoTotal, nodeQueueArena)
			if !ok {
				return NodeMemoryPlan{}, fmt.Errorf("cluster: auto off-heap budget overflow: %w", statestore.ErrInvalidArg)
			}
		} else {
			fixedOffHeap, ok = addCheckedInt64(fixedOffHeap, nodeQueueArena)
			if !ok {
				return NodeMemoryPlan{}, fmt.Errorf("cluster: off-heap memory budget overflow: %w", statestore.ErrInvalidArg)
			}
		}
		if autoQueueFinalize {
			autoTotal, ok = addCheckedInt64(autoTotal, queueFinalizePool)
			if !ok {
				return NodeMemoryPlan{}, fmt.Errorf("cluster: auto off-heap budget overflow: %w", statestore.ErrInvalidArg)
			}
		} else {
			fixedOffHeap, ok = addCheckedInt64(fixedOffHeap, queueFinalizePool)
			if !ok {
				return NodeMemoryPlan{}, fmt.Errorf("cluster: off-heap memory budget overflow: %w", statestore.ErrInvalidArg)
			}
		}
		fixedOffHeap, ok = addCheckedInt64(fixedOffHeap, cfg.RunIndexBudgetBytes)
		if !ok {
			return NodeMemoryPlan{}, fmt.Errorf("cluster: off-heap memory budget overflow: %w", statestore.ErrInvalidArg)
		}
		if pebbleOffHeap {
			fixedOffHeap, ok = addCheckedInt64(fixedOffHeap, pebbleCaches)
			if !ok {
				return NodeMemoryPlan{}, fmt.Errorf("cluster: off-heap memory budget overflow with pebble caches: %w", statestore.ErrInvalidArg)
			}
		}

		if autoTotal > 0 {
			maxOffHeap := percentOf(nodeTotal, maxOffHeapReservePercent)
			maxTotal := percentOf(nodeTotal, maxTotalReservePercent)
			minAvailForGo := max(MinGoMemLimitBytes, ceilPercentInverse(goHeap, goMemLimitHeadroomPercent))
			availForAuto := min(
				maxOffHeap-fixedOffHeap,
				min(maxTotal-fixedOffHeap-goHeap, nodeTotal-fixedOffHeap-minAvailForGo),
			)
			if availForAuto > 0 && autoTotal > availForAuto {
				if autoRunArena {
					nodeRunArena = scaleRatioInt64(nodeRunArena, availForAuto, autoTotal)
				}
				if autoQueueArena {
					nodeQueueArena = scaleRatioInt64(nodeQueueArena, availForAuto, autoTotal)
				}
				if autoQueueFinalize {
					queueFinalizePool = scaleRatioInt64(queueFinalizePool, availForAuto, autoTotal)
				}
			}
		}
	}

	// Fail startup honestly when derived per-shard budgets fall below their
	// functional per-shard floors instead of silently raising reservations.
	if !cfg.UnknownReplicaCounts {
		if cfg.RunReplicas > 0 {
			perShardRun := floorTo4MiB(min(perShardMaxRunArena, nodeRunArena/int64(cfg.RunReplicas)))
			if perShardRun < MinPerShardRunArenaBytes {
				return NodeMemoryPlan{}, fmt.Errorf(
					"cluster: per-shard run arena budget %d bytes (nodeRunArena=%d, maxRun=%d, runReplicas=%d) is below minimum %d bytes: %w",
					perShardRun, nodeRunArena, perShardMaxRunArena, cfg.RunReplicas, MinPerShardRunArenaBytes, statestore.ErrInvalidArg,
				)
			}
		}
		if cfg.QueueReplicas > 0 {
			perShardQueue := min(perShardMaxQueueArena, nodeQueueArena/int64(cfg.QueueReplicas))
			if perShardQueue < MinPerShardQueueArenaBytes {
				return NodeMemoryPlan{}, fmt.Errorf(
					"cluster: per-shard queue arena budget %d bytes (nodeQueueArena=%d, maxQueue=%d, queueReplicas=%d) is below minimum %d bytes: %w",
					perShardQueue, nodeQueueArena, perShardMaxQueueArena, cfg.QueueReplicas, MinPerShardQueueArenaBytes, statestore.ErrInvalidArg,
				)
			}
			perShardFin := min(DefaultQueueFinalizePoolPerShardBytes, queueFinalizePool/int64(cfg.QueueReplicas))
			if perShardFin < MinPerShardQueueFinalizePoolBytes {
				return NodeMemoryPlan{}, fmt.Errorf(
					"cluster: per-shard queue finalize pool budget %d bytes (queueFinalizePool=%d, queueReplicas=%d) is below minimum %d bytes: %w",
					perShardFin, queueFinalizePool, cfg.QueueReplicas, MinPerShardQueueFinalizePoolBytes, statestore.ErrInvalidArg,
				)
			}
		}
		if totalShards > 0 {
			if perShardTail := nodeTail / totalShards; perShardTail < MinPerShardTailBytes {
				return NodeMemoryPlan{}, fmt.Errorf(
					"cluster: per-shard tail budget %d bytes (nodeTail=%d, totalShards=%d) is below minimum %d bytes: %w",
					perShardTail, nodeTail, totalShards, MinPerShardTailBytes, statestore.ErrInvalidArg,
				)
			}
			if perShardStaging := nodeStaging / totalShards; perShardStaging < MinPerShardStagingBytes {
				return NodeMemoryPlan{}, fmt.Errorf(
					"cluster: per-shard staging budget %d bytes (nodeStaging=%d, totalShards=%d) is below minimum %d bytes: %w",
					perShardStaging, nodeStaging, totalShards, MinPerShardStagingBytes, statestore.ErrInvalidArg,
				)
			}
		}
	}

	offHeap, ok := sumCheckedInt64(nodeRunArena, cfg.RunIndexBudgetBytes, nodeQueueArena, queueFinalizePool)
	if !ok {
		return NodeMemoryPlan{}, fmt.Errorf("cluster: off-heap memory budget overflow: %w", statestore.ErrInvalidArg)
	}
	if pebbleOffHeap {
		offHeap, ok = addCheckedInt64(offHeap, pebbleCaches)
		if !ok {
			return NodeMemoryPlan{}, fmt.Errorf("cluster: off-heap memory budget overflow with pebble caches: %w", statestore.ErrInvalidArg)
		}
	}

	var recommendedGoMemLimit int64
	if nodeTotal > 0 {
		maxOffHeap := percentOf(nodeTotal, maxOffHeapReservePercent)
		if offHeap > maxOffHeap {
			return NodeMemoryPlan{}, fmt.Errorf(
				"cluster: off-heap memory reservation %d bytes exceeds %d%% of node RAM (%d / %d bytes): %w",
				offHeap, maxOffHeapReservePercent, maxOffHeap, nodeTotal, statestore.ErrInvalidArg,
			)
		}
		totalReserved, ok := addCheckedInt64(offHeap, goHeap)
		if !ok {
			return NodeMemoryPlan{}, fmt.Errorf("cluster: total memory reservation overflow: %w", statestore.ErrInvalidArg)
		}
		maxTotal := percentOf(nodeTotal, maxTotalReservePercent)
		if totalReserved > maxTotal {
			return NodeMemoryPlan{}, fmt.Errorf(
				"cluster: total memory reservation %d bytes (offHeap=%d + goHeap=%d) exceeds %d%% of node RAM (%d / %d bytes): %w",
				totalReserved, offHeap, goHeap, maxTotalReservePercent, maxTotal, nodeTotal, statestore.ErrInvalidArg,
			)
		}
		availForGo := nodeTotal - offHeap
		if availForGo < MinGoMemLimitBytes {
			return NodeMemoryPlan{}, fmt.Errorf(
				"cluster: available memory for Go runtime %d bytes (nodeTotal=%d - offHeap=%d) is below minimum GOMEMLIMIT %d bytes: %w",
				availForGo, nodeTotal, offHeap, MinGoMemLimitBytes, statestore.ErrInvalidArg,
			)
		}
		recommendedGoMemLimit = min(availForGo, max(MinGoMemLimitBytes, percentOf(availForGo, goMemLimitHeadroomPercent)))
		if goHeap > recommendedGoMemLimit {
			return NodeMemoryPlan{}, fmt.Errorf(
				"cluster: Go heap reservation %d bytes exceeds recommended GOMEMLIMIT %d bytes (availForGo=%d): %w",
				goHeap, recommendedGoMemLimit, availForGo, statestore.ErrInvalidArg,
			)
		}
	}

	perShardRun, perShardQueue, perShardTail := DerivePerShardMemoryCaps(
		nodeRunArena, nodeQueueArena, nodeTail,
		perShardMaxRunArena, perShardMaxQueueArena,
		cfg.RunReplicas, cfg.QueueReplicas, int(totalShards),
	)
	perShardFinalize, perShardStaging := DerivePerShardFinalizeAndStagingCaps(
		queueFinalizePool, nodeStaging, DefaultQueueFinalizePoolPerShardBytes,
		cfg.QueueReplicas, int(totalShards),
	)

	return NodeMemoryPlan{
		NodeTotalBytes:                 nodeTotal,
		OffHeapReservedBytes:           offHeap,
		GoHeapReservedBytes:            goHeap,
		RecommendedGoMemLimit:          recommendedGoMemLimit,
		NodeRunArenaBudgetBytes:        nodeRunArena,
		NodeQueueArenaBudgetBytes:      nodeQueueArena,
		NodeQueueFinalizeBudgetBytes:   queueFinalizePool,
		NodeTailBudgetBytes:            nodeTail,
		NodeStagingBudgetBytes:         nodeStaging,
		PerShardRunArenaBytes:          perShardRun,
		PerShardQueueArenaBytes:        perShardQueue,
		PerShardQueueFinalizePoolBytes: perShardFinalize,
		PerShardTailMaxBytes:           perShardTail,
		PerShardStagingMaxBytes:        perShardStaging,
	}, nil
}

// ApplyGoMemLimit configures the Go runtime soft memory limit to limitBytes
// unless the operator explicitly set the GOMEMLIMIT environment variable. It
// intentionally leaves GOGC unchanged so GC pacing stays healthy near the limit.
func ApplyGoMemLimit(limitBytes int64) (applied int64, skippedBecauseEnv bool) {
	if val, ok := os.LookupEnv("GOMEMLIMIT"); ok && strings.TrimSpace(val) != "" {
		return 0, true
	}
	if limitBytes <= 0 {
		return 0, false
	}
	debug.SetMemoryLimit(limitBytes)
	return limitBytes, false
}

func percentOf(total, pct int64) int64 {
	if total <= 0 || pct <= 0 {
		return 0
	}
	return (total/100)*pct + ((total%100)*pct)/100
}

func clampInt64(v, lo, hi int64) int64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func floorTo4MiB(v int64) int64 {
	if v <= 0 {
		return 0
	}
	const align = int64(engine.SlabSize)
	return (v / align) * align
}

func ceilPercentInverse(v, pct int64) int64 {
	if v <= 0 || pct <= 0 {
		return 0
	}
	q, r := v/pct, v%pct
	if q > math.MaxInt64/100 {
		return math.MaxInt64
	}
	rem := (r*100 + pct - 1) / pct
	if q*100 > math.MaxInt64-rem {
		return math.MaxInt64
	}
	return q*100 + rem
}

// scaleRatioInt64 computes floor(v * num / den) without int64 overflow for
// non-negative v, num, den with den > 0.
func scaleRatioInt64(v, num, den int64) int64 {
	if v <= 0 || num <= 0 || den <= 0 {
		return 0
	}
	hi, lo := bits.Mul64(uint64(v), uint64(num))
	if hi >= uint64(den) {
		return math.MaxInt64
	}
	q, _ := bits.Div64(hi, lo, uint64(den))
	if q > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(q)
}

func addCheckedInt64(a, b int64) (int64, bool) {
	if b > 0 && a > math.MaxInt64-b {
		return 0, false
	}
	if b < 0 && a < math.MinInt64-b {
		return 0, false
	}
	return a + b, true
}

func mulCheckedInt64(a, b int64) (int64, bool) {
	if a == 0 || b == 0 {
		return 0, true
	}
	if a > math.MaxInt64/b {
		return 0, false
	}
	return a * b, true
}

func sumCheckedInt64(vals ...int64) (int64, bool) {
	var total int64
	for _, v := range vals {
		var ok bool
		total, ok = addCheckedInt64(total, v)
		if !ok {
			return 0, false
		}
	}
	return total, true
}

// parseCgroupV2MemoryMax parses Linux cgroup v2 /sys/fs/cgroup/memory.max.
// It returns (0, false) for "max", empty, non-positive, huge (>= MaxInt64/2),
// or malformed values.
func parseCgroupV2MemoryMax(data []byte) (int64, bool) {
	s := strings.TrimSpace(string(data))
	if s == "" || s == "max" {
		return 0, false
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || v <= 0 || v >= math.MaxInt64/2 {
		return 0, false
	}
	return v, true
}

// parseCgroupV1MemoryLimit parses Linux cgroup v1
// /sys/fs/cgroup/memory/memory.limit_in_bytes, ignoring non-positive,
// malformed, or unlimited sentinel values (>= 1<<60).
func parseCgroupV1MemoryLimit(data []byte) (int64, bool) {
	s := strings.TrimSpace(string(data))
	if s == "" {
		return 0, false
	}
	u, err := strconv.ParseUint(s, 10, 64)
	if err != nil || u == 0 || u >= uint64(cgroupV1UnlimitedSentinel) {
		return 0, false
	}
	return int64(u), true
}

// parseProcMemInfoTotal extracts MemTotal in bytes from Linux /proc/meminfo.
func parseProcMemInfoTotal(data []byte) (int64, bool) {
	for _, rawLine := range bytes.Split(data, []byte{'\n'}) {
		line := strings.TrimSpace(string(rawLine))
		if !strings.HasPrefix(line, "MemTotal:") {
			continue
		}
		fields := strings.Fields(line[len("MemTotal:"):])
		if len(fields) == 0 {
			return 0, false
		}
		v, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil || v <= 0 {
			return 0, false
		}
		mult := int64(1024) // /proc/meminfo MemTotal is in kB
		if len(fields) >= 2 {
			switch strings.ToLower(fields[1]) {
			case "b":
				mult = 1
			case "kb", "kib":
				mult = 1024
			case "mb", "mib":
				mult = 1024 * 1024
			case "gb", "gib":
				mult = 1024 * 1024 * 1024
			default:
				return 0, false
			}
		}
		if v > math.MaxInt64/mult {
			return 0, false
		}
		return v * mult, true
	}
	return 0, false
}

// effectiveMemoryLimit combines detected host RAM and cgroup v2/v1 limits:
// cgroup v2 takes precedence over cgroup v1, and any cgroup limit is capped by
// host RAM when host RAM is known and smaller.
func effectiveMemoryLimit(hostMem, cgroupV2, cgroupV1 int64) int64 {
	var cg int64
	if cgroupV2 > 0 {
		cg = cgroupV2
	} else if cgroupV1 > 0 {
		cg = cgroupV1
	}
	if cg > 0 {
		if hostMem > 0 && hostMem < cg {
			return hostMem
		}
		return cg
	}
	if hostMem > 0 {
		return hostMem
	}
	return 0
}

// parseProcSelfCgroup parses Linux /proc/self/cgroup lines (<id>:<controllers>:<path>)
// and extracts the cgroup v2 unified relative path (0::<path>) and/or the cgroup
// v1 memory controller relative path.
func parseProcSelfCgroup(data []byte) (v2Path, v1MemPath string) {
	for _, rawLine := range bytes.Split(data, []byte{'\n'}) {
		line := strings.TrimSpace(string(rawLine))
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		hierID, controllers, relPath := parts[0], parts[1], parts[2]
		if hierID == "0" && controllers == "" {
			v2Path = relPath
			continue
		}
		for _, ctrl := range strings.Split(controllers, ",") {
			if ctrl == "memory" {
				v1MemPath = relPath
				break
			}
		}
	}
	return v2Path, v1MemPath
}

// parseCgroupV1HierarchicalMemoryLimit extracts hierarchical_memory_limit from
// Linux cgroup v1 memory.stat, ignoring unlimited sentinels.
func parseCgroupV1HierarchicalMemoryLimit(data []byte) (int64, bool) {
	for _, rawLine := range bytes.Split(data, []byte{'\n'}) {
		fields := strings.Fields(string(rawLine))
		if len(fields) == 2 && fields[0] == "hierarchical_memory_limit" {
			return parseCgroupV1MemoryLimit([]byte(fields[1]))
		}
	}
	return 0, false
}

func minPositiveInt64(a, b int64) int64 {
	if a <= 0 {
		return b
	}
	if b <= 0 {
		return a
	}
	if b < a {
		return b
	}
	return a
}

// joinCgroupRelPath joins root with a /proc/self/cgroup relative path while
// preventing any path traversal outside root.
func joinCgroupRelPath(root, relPath string) string {
	cleanRoot := filepath.Clean(root)
	if relPath == "" || relPath == "/" {
		return cleanRoot
	}
	cleaned := filepath.Clean("/" + relPath)
	if cleaned == "/" {
		return cleanRoot
	}
	return filepath.Join(cleanRoot, strings.TrimPrefix(cleaned, "/"))
}

// detectCgroupV2LimitFromFS walks from the process's cgroup v2 directory up
// through every ancestor to cgroupRoot, returning the minimum finite memory.max.
func detectCgroupV2LimitFromFS(cgroupRoot, v2RelPath string) int64 {
	root := filepath.Clean(cgroupRoot)
	cur := joinCgroupRelPath(root, v2RelPath)
	var limit int64
	for {
		if data, err := os.ReadFile(filepath.Join(cur, "memory.max")); err == nil {
			if v, ok := parseCgroupV2MemoryMax(data); ok {
				limit = minPositiveInt64(limit, v)
			}
		}
		if cur == root {
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return limit
}

// detectCgroupV1LimitFromFS walks from the process's cgroup v1 memory directory
// up to cgroupRoot/memory, reading both memory.limit_in_bytes and
// memory.stat's hierarchical_memory_limit and returning the minimum valid limit.
func detectCgroupV1LimitFromFS(cgroupRoot, v1RelPath string) int64 {
	memRoot := filepath.Join(filepath.Clean(cgroupRoot), "memory")
	cur := joinCgroupRelPath(memRoot, v1RelPath)
	var limit int64
	for {
		if data, err := os.ReadFile(filepath.Join(cur, "memory.limit_in_bytes")); err == nil {
			if v, ok := parseCgroupV1MemoryLimit(data); ok {
				limit = minPositiveInt64(limit, v)
			}
		}
		if data, err := os.ReadFile(filepath.Join(cur, "memory.stat")); err == nil {
			if v, ok := parseCgroupV1HierarchicalMemoryLimit(data); ok {
				limit = minPositiveInt64(limit, v)
			}
		}
		if cur == memRoot {
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return limit
}

// detectCgroupMemoryFromFS resolves the effective memory limit for a Linux
// process using /proc/self/cgroup, cgroupRoot (/sys/fs/cgroup), and hostRAM.
func detectCgroupMemoryFromFS(procSelfCgroup, cgroupRoot string, hostRAM int64) int64 {
	var v2Path, v1MemPath string
	if data, err := os.ReadFile(procSelfCgroup); err == nil {
		v2Path, v1MemPath = parseProcSelfCgroup(data)
	}
	cgroupV2 := detectCgroupV2LimitFromFS(cgroupRoot, v2Path)
	var cgroupV1 int64
	if cgroupV2 == 0 {
		cgroupV1 = detectCgroupV1LimitFromFS(cgroupRoot, v1MemPath)
	}
	return effectiveMemoryLimit(hostRAM, cgroupV2, cgroupV1)
}
