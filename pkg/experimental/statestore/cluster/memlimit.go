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
	// Queue arena budget (15% of node RAM on mixed 4-engine nodes, scaling up to
	// 45% on dedicated Queue-only nodes via NodeOffHeapBudgetRatios). Slabs are
	// allocated lazily and PlanNodeMemoryBudget scales shards down automatically
	// on dense or small-RAM hosts, while sparse high-RAM hosts get enough
	// headroom to pair with DefaultMaxKHot (512) without premature cold spills.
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

	// Node-wide default memory budget percentages and admission ceilings used by
	// PlanNodeMemoryBudget and NodeOffHeapBudgetRatios (all percentages of
	// detected or configured node RAM unless noted otherwise).
	//
	// How the defaults fit together:
	//   - On a mixed 4-engine node (Run + Queue + KV + Idem), baseline off-heap
	//     weights sum exactly to maxOffHeapReservePercent (65%):
	//       25% RunArena + 8% RunIndex headroom + 15% QueueArena
	//       + 5% QueueFinalize + 8% KVCache + 4% IdemCache = 65%.
	//   - On dedicated or partial-role nodes (e.g., Queue-only, Run-only, KV-only,
	//     Idem-only, Queue+KV), NodeOffHeapBudgetRatios redistributes the unused
	//     shard kinds' off-heap shares proportionally across the active pools up
	//     to each pool's ceiling so single-role nodes actually use their RAM:
	//       Queue-only: 45% QueueArena + 5% Finalize + 15% ColdIndex Pebble (65%)
	//       Run-only:   40% RunArena + 25% RunIndex headroom (65%)
	//       KV-only:    50% KV Pebble cache under CGO=1 (40% under CGO=0)
	//       Idem-only:  50% Idem Pebble cache under CGO=1 (40% under CGO=0)
	//       KV+Idem:    33% KV + 16% Idem under CGO=1 (26% + 13% under CGO=0)
	//   - If fixed off-heap caches (e.g., dense Pebble memtables or explicit
	//     RunIndex) need more room, only the auto-derived arenas scale down
	//     proportionally.
	//   - Default Go-heap ring/staging buffers: 10% replication tail + 10% WAL
	//     staging/overlay = 20%, leaving room inside the 90% total cap for WAL
	//     pending buffers, network replication/bulk-recv budgets, goroutine stacks,
	//     and live Go allocations.
	//   - Remaining 10% unreserved RAM plus the 85% GOMEMLIMIT headroom factor
	//     protect against OS/kernel overhead, page cache, and soft-limit overshoot.

	// defaultNodeRunArenaBudgetPercent is the baseline share of node RAM (25% on
	// a mixed 4-engine node; scales up to maxNodeRunArenaBudgetPercent = 40% on
	// dedicated Run-only nodes via NodeOffHeapBudgetRatios) reserved off-heap
	// for all mounted Run shards' 4 MiB mmap slab arenas (NodeRunArenaBudgetBytes),
	// divided across Run replicas (between 32 MiB and PerShardMaxRunArenaBytes,
	// capped at RunReplicas * per-shard max when replica counts are known). Run
	// arenas hold hot active run state; crossing HighWaterMark (75%) flushes
	// oldest runs to cold disk storage. Set to 25% as the largest slice of the
	// mixed-node off-heap pool because multi-step run state is typically the
	// largest hot off-heap working set.
	// Higher: keeps more active runs hot in DRAM with fewer cold flushes/reads,
	// at the cost of less off-heap room for RunIndex, Queue arenas, and Pebble caches.
	// Lower: frees off-heap RAM for other engines or Go heap, at the cost of
	// earlier cold evictions, higher disk IOPS, or failing startup if per-shard
	// shares drop below MinPerShardRunArenaBytes (32 MiB).
	defaultNodeRunArenaBudgetPercent = 25

	// defaultNodeRunIndexReservePercent is the baseline off-heap weight (8% on a
	// mixed 4-engine node) held back in NodeOffHeapBudgetRatios for RunIndex when
	// Run shards are active so Run/Queue arenas and Pebble caches do not crowd
	// out RunIndex on joining or role-scoped nodes. clusterfx still expands
	// RunIndex up to defaultAutoRunIndexBudgetPercent (40%) whenever other pools
	// leave unused off-heap room under maxOffHeapReservePercent (65%).
	// Higher: reserves a larger minimum RunIndex floor on mixed/Run nodes, at the
	// cost of shrinking auto-derived Run/Queue arena targets.
	// Lower: shifts more off-heap RAM to arenas and Pebble caches, at the cost of
	// tighter RunIndex room on high-cardinality Run clusters.
	defaultNodeRunIndexReservePercent = 8

	// defaultNodeQueueArenaBudgetPercent is the baseline share of node RAM (15%
	// on a mixed 4-engine node; scales up to maxNodeQueueArenaBudgetPercent = 45%
	// on dedicated Queue-only nodes via NodeOffHeapBudgetRatios) reserved
	// off-heap for all mounted Queue shards' user-data slab arenas
	// (NodeQueueArenaBudgetBytes), divided across Queue replicas (between 4 MiB
	// and PerShardMaxQueueArenaBytes, capped at QueueReplicas * per-shard max
	// when replica counts are known). Queue arenas hold hot job payloads so
	// ready/near-term items can be leased without reading cold storage. Set to
	// 15% on mixed nodes (below Run's 25%) because queue items are generally
	// smaller and spill cleanly to cold FIFO/wheel storage when full, while
	// scaling up automatically when Run/KV/Idem shards are absent.
	// Higher: keeps more queued items hot in DRAM with fewer cold spills and
	// read-back IOPS, at the cost of consuming off-heap headroom from Run and
	// Pebble caches.
	// Lower: tighter off-heap queue footprint, at the cost of earlier cold
	// spills, more disk I/O, or failing startup if per-shard shares drop below
	// MinPerShardQueueArenaBytes (4 MiB).
	defaultNodeQueueArenaBudgetPercent = 15

	// defaultNodeQueueFinalizeBudgetPercent is the share of node RAM (5%)
	// reserved off-heap for Queue shards' dedicated 64-byte finalize slab pools
	// (NodeQueueFinalizeBudgetBytes), divided across Queue replicas (between
	// 1 MiB and DefaultQueueFinalizePoolPerShardBytes = 16 MiB, capped at
	// QueueReplicas * 16 MiB when replica counts are known). Isolates payload-free
	// finalize jobs (F) from user-data arena pressure so payload spikes cannot
	// starve run finalization. Kept fixed at 5% even on Queue-only nodes because
	// finalize slots are tiny (64 B; 16 MiB = 262k concurrent jobs/shard), so 5%
	// already funds full 16 MiB pools on ~200 shards on a 64 GiB host and freed
	// off-heap shares are far more valuable in QueueArena.
	// Higher: lets very dense nodes absorb larger wide-cancel finalize bursts in
	// DRAM before spilling pending finalizes to ColdIndex, at the cost of
	// reserving more off-heap RAM away from user-data arenas.
	// Lower: reduces finalize reservations on dense nodes, at the cost of earlier
	// ColdIndex spills during massive cancellations or failing startup if
	// per-shard shares drop below MinPerShardQueueFinalizePoolBytes (1 MiB).
	defaultNodeQueueFinalizeBudgetPercent = 5

	// defaultNodeKVCacheBudgetPercent is the baseline off-heap weight (8% on a
	// mixed 4-engine node; scales up to maxNodePebbleOnlyCachePercent = 50% on
	// dedicated KV-only nodes) for the shared KV/Queue Pebble block+memtable
	// cache when KV shards are active.
	// Higher: improves Pebble read hit rates and accommodates denser KV shard
	// memtables, at the cost of less off-heap RAM for arenas and RunIndex.
	// Lower: frees off-heap RAM for arenas, at the cost of more NVMe reads on
	// KV lookups or failing mount validation on high-shard-count nodes.
	defaultNodeKVCacheBudgetPercent = 8

	// defaultNodeQueueColdIndexCachePercent is the baseline off-heap weight (5%;
	// scales up to maxNodeQueueColdIndexCachePercent = 15% on dedicated
	// Queue-only nodes) for the shared Pebble cache when Queue shards are active
	// without KV shards. Sized at 5% (vs 15% QueueArena) so dedicated Queue-only
	// nodes allocate 45% QueueArena + 5% Finalize + 15% ColdIndex Pebble = 65%,
	// keeping 'i' 10-bit prefix Bloom filters resident alongside 's'/'r'/'p'/'q'
	// index and data blocks so negative cold dedup lookups stay in DRAM instead
	// of evicting filter blocks to NVMe at multi-billion cold-item scale.
	// Higher: caches more ColdIndex SST Bloom filter and metadata blocks in DRAM,
	// at the cost of shrinking QueueArena or Go heap headroom.
	// Lower: shifts RAM toward QueueArena, at the cost of filter-block evictions
	// and disk reads on Enqueue cold-dedup checks, promotions, and unparks.
	defaultNodeQueueColdIndexCachePercent = 5

	// defaultNodeIdemCacheBudgetPercent is the baseline off-heap weight (4% on a
	// mixed 4-engine node; scales up to maxNodePebbleOnlyCachePercent = 50% on
	// dedicated Idem-only nodes) for the shared Idem Pebble block+memtable cache
	// when Idem shards are active.
	// Higher: keeps more idempotency key SST blocks and Bloom filters resident in
	// DRAM, at the cost of less off-heap RAM for other engines.
	// Lower: frees off-heap RAM for arenas/KV, at the cost of higher disk read
	// latency on idempotency checks or tighter memtable limits on dense nodes.
	defaultNodeIdemCacheBudgetPercent = 4

	// Per-pool ceilings applied by NodeOffHeapBudgetRatios when unused shard
	// kinds' off-heap shares are redistributed on dedicated or partial-role nodes.
	//
	// maxNodeRunArenaBudgetPercent (40%) caps RunArena on Run-only nodes so at
	// least 25% of RAM stays available for RunIndex under the 65% ceiling.
	// Higher: more hot run payloads in DRAM, at the cost of a smaller RunIndex
	// ceiling when Run shards fill their arena budget.
	// Lower: preserves larger guaranteed RunIndex room, at the cost of earlier
	// cold run evictions on dedicated Run nodes.
	maxNodeRunArenaBudgetPercent = 40

	// maxNodeQueueArenaBudgetPercent (45%) caps QueueArena on Queue-only nodes so
	// 45% QueueArena + 5% QueueFinalize + up to 15% ColdIndex Pebble = 65%
	// off-heap, leaving >= 35% of RAM for Go heap (ReadyHub, FIFO/wheel metadata,
	// slot pointers, replication tail, and WAL staging) and OS overhead.
	// Higher: keeps more hot queue payloads off-heap, at the cost of squeezing Go
	// heap used by ReadyHub and high-cardinality key-queue metadata.
	// Lower: gives Go heap more room, at the cost of earlier cold queue spills.
	maxNodeQueueArenaBudgetPercent = 45

	// maxNodeQueueColdIndexCachePercent (15%) caps the Pebble ColdIndex cache
	// share when KV is absent (e.g., 9.6 GiB on 64 GiB, 19.2 GiB on 128 GiB).
	// Pebble shares one block cache across ColdIndex 'i' prefix Bloom filters
	// (10 bits/key ≈ 1.25 B/key) and 's'/'r'/'p'/'q' SST data/index blocks; using
	// the full 65% off-heap budget (45% QueueArena + 5% Finalize + 15% ColdIndex)
	// keeps billions of cold keys' filter blocks resident in DRAM without
	// shrinking QueueArena, preventing cold scans from evicting 'i' Bloom filters
	// and turning negative Enqueue dedup checks into NVMe reads.
	// Higher: caches even larger cold-item filter sets in DRAM, at the cost of
	// cutting into QueueArena or Go heap headroom.
	// Lower: leaves more RAM for Go heap or OS page cache, at the cost of earlier
	// filter-block evictions and NVMe I/O on cold-heavy Enqueue and unpark paths.
	maxNodeQueueColdIndexCachePercent = 15

	// maxNodePebbleOnlyCachePercent (50%) caps combined KV/Idem Pebble caches on
	// Pebble-only nodes (no Run or Queue arenas) when Pebble uses off-heap CGO
	// caches (CGO=1), leaving 50% of RAM for Go heap, WAL/staging/tail buffers,
	// and Linux page cache for SSTs/WAL.
	//
	// maxNodePebbleOnlyCachePercentNoCGO (40%) applies when CGO=0 so Pebble
	// caches (which live on the Go heap without CGO) plus Go-heap tail (10%),
	// staging (10%), WAL pending (64 MiB), repl/bulk-recv (6.25% each), and
	// goroutine stacks still fit comfortably inside the 85% RecommendedGoMemLimit
	// even on small 2-4 GiB nodes.
	// Higher: larger Pebble block cache on dedicated KV/Idem nodes, at the cost
	// of less OS page cache (CGO=1) or tighter GOMEMLIMIT headroom (CGO=0).
	// Lower: wider Go heap and OS page cache margin, at the cost of lower Pebble
	// block cache hit rates on dedicated KV/Idem hosts.
	maxNodePebbleOnlyCachePercent      = 50
	maxNodePebbleOnlyCachePercentNoCGO = 40

	// defaultNodeTailBudgetPercent is the default share of node RAM (10%,
	// clamped to [16 MiB, 2 GiB]) budgeted on the Go heap for per-shard
	// in-memory replication tail rings (NodeTailBudgetBytes), divided across all
	// mounted shards (clamped to [1 MiB, 128 MiB] per shard). Primaries keep
	// recent WAL records in this ring to replicate and live-catchup followers
	// from RAM without reading or pinning shared WAL segments. Set to 10% so
	// committed replication tail and uncommitted staging (10%) share 20% of RAM
	// evenly, leaving ample Go heap room under the 90% total cap.
	// Higher: retains a longer recent-write window so lagging followers recover
	// from RAM instead of falling back to disk/snapshot catchup, at the cost of
	// higher Go heap reservations and GC overhead.
	// Lower: reduces Go heap usage, at the cost of evicting tail records sooner
	// (triggering more disk/snapshot catchups) or failing startup if per-shard
	// shares fall below MinPerShardTailBytes (1 MiB).
	defaultNodeTailBudgetPercent = 10

	// defaultNodeStagingBudgetPercent is the default share of node RAM (10%,
	// clamped to [16 MiB, 2 GiB]) budgeted on the Go heap for uncommitted WAL
	// staging and write-overlay buffers (NodeStagingBudgetBytes), divided across
	// all mounted shards (clamped to [1 MiB, 128 MiB] per shard; governs Run/Idem
	// staging lists and Queue/KV overlays). Bounds in-flight uncommitted writes
	// buffered in Go memory before primaries shed load (e.g., ErrOverlayFull).
	// Set to 10% to mirror the replication tail budget (20% Go heap combined),
	// absorbing normal replication bursts without squeezing Go heap headroom.
	// Higher: absorbs deeper write bursts and transient replication lag without
	// shedding writes, at the cost of larger Go heap reservations, heavier GC
	// load, and longer failover replay.
	// Lower: tighter Go heap ceiling and faster failover replay, at the cost of
	// earlier write backpressure under bursts or failing startup if per-shard
	// shares fall below MinPerShardStagingBytes (1 MiB).
	defaultNodeStagingBudgetPercent = 10

	// maxOffHeapReservePercent caps total off-heap reservations (65% of node
	// RAM: Run arenas + RunIndex + Queue arenas + Queue finalize pools + CGO
	// Pebble caches when CGO is enabled). Auto-derived arenas scale down to fit
	// this cap, and PlanNodeMemoryBudget rejects startup if fixed/explicit
	// off-heap reservations exceed it. Set to 65% to fit the 45% auto-arena
	// defaults plus ~20% for RunIndex and Pebble caches while guaranteeing at
	// least 35% of RAM stays available for the Go runtime and OS.
	// Higher: permits larger off-heap arenas, RunIndex, or Pebble caches, at the
	// cost of shrinking RAM available for Go (availForGo), increasing GC
	// thrashing or OOM risk.
	// Lower: preserves more RAM for Go heap and OS page cache, at the cost of
	// shrinking auto-derived off-heap arenas or rejecting dense shard layouts.
	maxOffHeapReservePercent = 65

	// maxTotalReservePercent caps combined planned reservations (90% of node
	// RAM: OffHeapReservedBytes + GoHeapReservedBytes). Auto-derived arenas
	// scale down if needed to fit, and startup fails if explicit/fixed budgets
	// exceed it. Set to 90% so at least 10% of host/cgroup RAM remains
	// unreserved for the OS kernel, Linux page cache (WAL/cold reads), allocator
	// fragmentation, and unbudgeted runtime spikes.
	// Higher: allows packing more budgeted caches and arenas onto a node, at the
	// cost of a thinner OOM safety margin in containerized cgroup environments.
	// Lower: widens the OOM buffer and leaves more RAM for OS page cache, at the
	// cost of smaller cache/arena budgets or rejecting denser shard layouts.
	maxTotalReservePercent = 90

	// goMemLimitHeadroomPercent sets RecommendedGoMemLimit to 85% of the RAM
	// remaining after off-heap reservations (availForGo = nodeTotal - offHeap,
	// floored at MinGoMemLimitBytes). Also enforces in reverse that Go heap
	// reservations fit within that limit. Because GOMEMLIMIT is a soft limit
	// (and GOGC is left unchanged), Go can transiently overshoot it during
	// allocation bursts; 85% leaves a 15% buffer of availForGo for GC mark/sweep
	// spikes, cgroup accounting, and kernel overhead before the OOM killer fires
	// (e.g., at 65% off-heap, 85% of the remaining 35% gives a ~30% GOMEMLIMIT,
	// keeping worst-case spikes around ~95% while planned reserves stay <= 90%).
	// Higher: raises GOMEMLIMIT for less frequent GC and larger allowed Go heap
	// reservations, at the cost of higher OOM risk during sudden allocation bursts.
	// Lower: triggers GC earlier with a wider OOM safety margin, at the cost of
	// higher GC CPU overhead and tighter caps on Go heap reservations.
	goMemLimitHeadroomPercent = 85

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

	// KVUsesMemEngine and QueueUsesMemColdIndex indicate that KV or Queue
	// ColdIndex runs in-memory rather than on Pebble so NodeOffHeapBudgetRatios
	// does not reserve Pebble cache weight for those engines while still
	// accounting for their replicas in totalShards, goroutine reserves, tail,
	// and staging budgets.
	KVUsesMemEngine       bool
	QueueUsesMemColdIndex bool

	// QueueV2 indicates that Queue shards run the Queue v2 Go-heap Arena +
	// coldlog/coldstore stack (no off-heap mmap queue arena or finalize slab
	// pool). When true, NodeQueueArenaBudgetBytes is accounted inside Go heap
	// (so GOMEMLIMIT is not double-penalized by subtracting a Go-heap arena as
	// off-heap memory) while still sizing ElasticArenaBudget.TotalBytes.
	QueueV2 bool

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
	stackReserveBytes     int64
	QueueV2               bool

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

// NodeOffHeapRatios holds the startup off-heap RAM percentage targets for each
// engine pool derived from which shard kinds are active on a node. The
// percentages (plus remaining RunIndex headroom when Run is active) never
// exceed maxOffHeapReservePercent (65%), leaving at least 35% of node RAM for
// Go heap and OS/kernel overhead.
type NodeOffHeapRatios struct {
	RunArenaPercent      int64
	QueueArenaPercent    int64
	QueueFinalizePercent int64
	KVCachePercent       int64
	IdemCachePercent     int64
}

// PebbleUsesOffHeapCGO reports whether this binary was built with CGO enabled
// so Pebble's shared block caches live off-heap rather than on the Go heap.
func PebbleUsesOffHeapCGO() bool {
	return pebbleUsesOffHeapCGO
}

// NodeOffHeapBudgetRatios computes startup off-heap RAM percentage targets for
// the active shard kinds on a node. When all four kinds are active it returns
// the exact mixed-node defaults (25% Run arena, 15% Queue arena, 5% Queue
// finalize, 8% KV/Queue Pebble cache, 4% Idem Pebble cache, leaving 8% for
// RunIndex = 65% total). When one or more shard kinds are absent (e.g., a
// dedicated Queue-only, Run-only, KV-only, or Idem-only node), unused off-heap
// shares are redistributed proportionally across the active pools up to each
// pool's ceiling (capped at 50% on Pebble-only nodes under CGO=1 and 40% under
// CGO=0 where Pebble caches reside on the Go heap).
func NodeOffHeapBudgetRatios(hasRun, hasQueue, hasKV, hasIdem bool) NodeOffHeapRatios {
	return nodeOffHeapBudgetRatios(hasRun, hasQueue, hasQueue, hasKV, hasIdem, pebbleUsesOffHeapCGO)
}

// NodeOffHeapBudgetRatiosWithEngines computes startup off-heap RAM percentage
// targets like NodeOffHeapBudgetRatios while allowing callers to distinguish
// Queue arenas from Pebble-backed Queue ColdIndex and KV Pebble caches (e.g.
// when KVUseMemEngine or QueueUseMemColdIndex is enabled).
func NodeOffHeapBudgetRatiosWithEngines(hasRun, hasQueue, hasQueueColdIndexPebble, hasKVPebble, hasIdem bool) NodeOffHeapRatios {
	return nodeOffHeapBudgetRatios(hasRun, hasQueue, hasQueueColdIndexPebble, hasKVPebble, hasIdem, pebbleUsesOffHeapCGO)
}

func nodeOffHeapBudgetRatios(hasRun, hasQueue, hasQueueColdIndexPebble, hasKVPebble, hasIdem, pebbleOffHeap bool) NodeOffHeapRatios {
	var out NodeOffHeapRatios
	if !hasRun && !hasQueue && !hasKVPebble && !hasIdem {
		return out
	}

	// Keep Queue finalize fixed at 5% when Queue is active; 64-byte finalize
	// slots do not benefit from scaling past 5% (3.2 GiB on 64 GiB already
	// funds 200 shards at 16 MiB each), so freed shares go to hot payload pools.
	pool := int64(maxOffHeapReservePercent)
	if hasQueue {
		out.QueueFinalizePercent = defaultNodeQueueFinalizeBudgetPercent
		pool -= out.QueueFinalizePercent
	}

	// Pebble-only nodes (no Run or Queue arenas) cap combined Pebble caches at
	// maxNodePebbleOnlyCachePercent (50% under CGO=1) or
	// maxNodePebbleOnlyCachePercentNoCGO (40% under CGO=0 where Pebble caches
	// count against GoHeapReservedBytes and the 85% GOMEMLIMIT).
	pebbleOnlyCap := int64(maxNodePebbleOnlyCachePercent)
	if !pebbleOffHeap {
		pebbleOnlyCap = maxNodePebbleOnlyCachePercentNoCGO
	}
	if !hasRun && !hasQueue {
		pool = pebbleOnlyCap
	}

	var wRunArena, wRunIdx, wQueueArena, wKV, wIdem int64
	if hasRun {
		wRunArena = defaultNodeRunArenaBudgetPercent
		wRunIdx = defaultNodeRunIndexReservePercent
	}
	if hasQueue {
		wQueueArena = defaultNodeQueueArenaBudgetPercent
	}
	if hasKVPebble {
		wKV = defaultNodeKVCacheBudgetPercent
	} else if hasQueue && hasQueueColdIndexPebble {
		wKV = defaultNodeQueueColdIndexCachePercent
	}
	if hasIdem {
		wIdem = defaultNodeIdemCacheBudgetPercent
	}

	totalWeight := wRunArena + wRunIdx + wQueueArena + wKV + wIdem
	if totalWeight <= 0 {
		return out
	}

	if hasRun {
		out.RunArenaPercent = min(maxNodeRunArenaBudgetPercent, (pool*wRunArena)/totalWeight)
	}
	if hasQueue {
		out.QueueArenaPercent = min(maxNodeQueueArenaBudgetPercent, (pool*wQueueArena)/totalWeight)
	}
	if hasKVPebble {
		out.KVCachePercent = min(pebbleOnlyCap, (pool*wKV)/totalWeight)
	} else if hasQueue && hasQueueColdIndexPebble {
		out.KVCachePercent = min(maxNodeQueueColdIndexCachePercent, (pool*wKV)/totalWeight)
	}
	if hasIdem {
		out.IdemCachePercent = min(pebbleOnlyCap, (pool*wIdem)/totalWeight)
	}

	return out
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

	ratios := nodeOffHeapBudgetRatios(
		cfg.RunReplicas > 0,
		cfg.QueueReplicas > 0,
		cfg.QueueReplicas > 0 && !cfg.QueueUsesMemColdIndex,
		cfg.KVReplicas > 0 && !cfg.KVUsesMemEngine,
		cfg.IdemReplicas > 0,
		pebbleOffHeap,
	)

	// Derive node-level Run arena budget using the role-aware percentage from
	// NodeOffHeapBudgetRatios (25% on mixed 4-engine nodes, up to 40% on
	// Run-only nodes; capped at RunReplicas * perShardMaxRunArena when replica
	// counts are known so sparse nodes do not over-reserve unused arena bytes,
	// and kept at the full percentage when UnknownReplicaCounts is set).
	autoRunArena := cfg.NodeRunArenaBudgetBytes == 0 && cfg.RunReplicas > 0
	nodeRunArena := cfg.NodeRunArenaBudgetBytes
	if autoRunArena {
		fallbackRun := scaleRatioInt64(fallbackNodeRunArenaBytes, ratios.RunArenaPercent, defaultNodeRunArenaBudgetPercent)
		if cfg.UnknownReplicaCounts {
			if nodeTotal > 0 {
				nodeRunArena = percentOf(nodeTotal, ratios.RunArenaPercent)
			} else {
				nodeRunArena = fallbackRun
			}
		} else {
			maxUseful, ok := mulCheckedInt64(int64(cfg.RunReplicas), perShardMaxRunArena)
			if !ok {
				maxUseful = math.MaxInt64
			}
			if nodeTotal > 0 {
				nodeRunArena = min(percentOf(nodeTotal, ratios.RunArenaPercent), maxUseful)
			} else {
				nodeRunArena = min(fallbackRun, maxUseful)
			}
		}
	}

	// Derive node-level Queue arena budget using the role-aware percentage from
	// NodeOffHeapBudgetRatios (15% on mixed 4-engine nodes, up to 45% on
	// Queue-only nodes; capped at QueueReplicas * perShardMaxQueueArena when
	// replica counts are known, and kept at full share when UnknownReplicaCounts).
	autoQueueArena := cfg.NodeQueueArenaBudgetBytes == 0 && cfg.QueueReplicas > 0
	nodeQueueArena := cfg.NodeQueueArenaBudgetBytes
	if autoQueueArena {
		fallbackQueue := scaleRatioInt64(fallbackNodeQueueArenaBytes, ratios.QueueArenaPercent, defaultNodeQueueArenaBudgetPercent)
		if cfg.UnknownReplicaCounts {
			if nodeTotal > 0 {
				nodeQueueArena = percentOf(nodeTotal, ratios.QueueArenaPercent)
			} else {
				nodeQueueArena = fallbackQueue
			}
		} else {
			maxUseful, ok := mulCheckedInt64(int64(cfg.QueueReplicas), perShardMaxQueueArena)
			if !ok {
				maxUseful = math.MaxInt64
			}
			if nodeTotal > 0 {
				nodeQueueArena = min(percentOf(nodeTotal, ratios.QueueArenaPercent), maxUseful)
			} else {
				nodeQueueArena = min(fallbackQueue, maxUseful)
			}
		}
	}

	// Derive Queue finalize pool budget (5% of node RAM when QueueReplicas > 0
	// in legacy Queue v1; Queue v2 stores finalize jobs in its Go-heap arena and
	// does not allocate an off-heap finalize mmap pool).
	autoQueueFinalize := !cfg.QueueV2 && cfg.QueueFinalizePoolMaxBytes == 0 && cfg.QueueReplicas > 0
	queueFinalizePool := cfg.QueueFinalizePoolMaxBytes
	if cfg.QueueV2 {
		queueFinalizePool = 0
	} else if autoQueueFinalize {
		if cfg.UnknownReplicaCounts {
			if nodeTotal > 0 {
				queueFinalizePool = percentOf(nodeTotal, ratios.QueueFinalizePercent)
			} else {
				queueFinalizePool = fallbackNodeQueueFinalizeBytes
			}
		} else {
			raw, ok := mulCheckedInt64(int64(cfg.QueueReplicas), DefaultQueueFinalizePoolPerShardBytes)
			if !ok {
				raw = math.MaxInt64
			}
			if nodeTotal > 0 {
				queueFinalizePool = min(raw, percentOf(nodeTotal, ratios.QueueFinalizePercent))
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
		if !cfg.QueueV2 {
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
			goHeapForScale := goHeap
			if cfg.QueueV2 && !autoQueueArena {
				goHeapForScale, ok = addCheckedInt64(goHeapForScale, nodeQueueArena)
				if !ok {
					return NodeMemoryPlan{}, fmt.Errorf("cluster: go-heap memory budget overflow: %w", statestore.ErrInvalidArg)
				}
			}
			minAvailForGo := max(MinGoMemLimitBytes, ceilPercentInverse(goHeapForScale, goMemLimitHeadroomPercent))
			availForAuto := min(
				maxOffHeap-fixedOffHeap,
				min(maxTotal-fixedOffHeap-goHeapForScale, nodeTotal-fixedOffHeap-minAvailForGo),
			)
			if availForAuto > 0 && autoTotal > availForAuto {
				if autoRunArena {
					nodeRunArena = scaleRatioInt64(nodeRunArena, availForAuto, autoTotal)
				}
				if !cfg.QueueV2 && autoQueueArena {
					nodeQueueArena = scaleRatioInt64(nodeQueueArena, availForAuto, autoTotal)
				}
				if autoQueueFinalize {
					queueFinalizePool = scaleRatioInt64(queueFinalizePool, availForAuto, autoTotal)
				}
			}
		}

		// In Queue v2, the elastic arena allocates Go-heap slabs, so scale an
		// auto-derived Queue v2 arena budget only against remaining Go-heap
		// headroom rather than penalizing off-heap limits.
		if cfg.QueueV2 && autoQueueArena {
			offHeapSoFar, ok := sumCheckedInt64(nodeRunArena, cfg.RunIndexBudgetBytes, queueFinalizePool)
			if !ok {
				return NodeMemoryPlan{}, fmt.Errorf("cluster: off-heap memory budget overflow: %w", statestore.ErrInvalidArg)
			}
			if pebbleOffHeap {
				offHeapSoFar, ok = addCheckedInt64(offHeapSoFar, pebbleCaches)
				if !ok {
					return NodeMemoryPlan{}, fmt.Errorf("cluster: off-heap memory budget overflow with pebble caches: %w", statestore.ErrInvalidArg)
				}
			}
			maxTotal := percentOf(nodeTotal, maxTotalReservePercent)
			availForGo := nodeTotal - offHeapSoFar
			recGoLimit := min(availForGo, max(MinGoMemLimitBytes, percentOf(availForGo, goMemLimitHeadroomPercent)))
			maxGoForArena := min(maxTotal-offHeapSoFar, recGoLimit) - goHeap
			if maxGoForArena > 0 && nodeQueueArena > maxGoForArena {
				nodeQueueArena = maxGoForArena
			}
		}
	}

	if cfg.QueueV2 {
		goHeap, ok = addCheckedInt64(goHeap, nodeQueueArena)
		if !ok {
			return NodeMemoryPlan{}, fmt.Errorf("cluster: go-heap memory budget overflow with queue v2 arena: %w", statestore.ErrInvalidArg)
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
			if !cfg.QueueV2 {
				perShardFin := min(DefaultQueueFinalizePoolPerShardBytes, queueFinalizePool/int64(cfg.QueueReplicas))
				if perShardFin < MinPerShardQueueFinalizePoolBytes {
					return NodeMemoryPlan{}, fmt.Errorf(
						"cluster: per-shard queue finalize pool budget %d bytes (queueFinalizePool=%d, queueReplicas=%d) is below minimum %d bytes: %w",
						perShardFin, queueFinalizePool, cfg.QueueReplicas, MinPerShardQueueFinalizePoolBytes, statestore.ErrInvalidArg,
					)
				}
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

	offHeapQueueArena := nodeQueueArena
	if cfg.QueueV2 {
		offHeapQueueArena = 0
	}
	offHeap, ok := sumCheckedInt64(nodeRunArena, cfg.RunIndexBudgetBytes, offHeapQueueArena, queueFinalizePool)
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
		stackReserveBytes:              goroutineReserve,
		QueueV2:                        cfg.QueueV2,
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
	total, ok := parseProcMemInfo(data, "MemTotal:")
	return total, ok && total > 0
}

func parseProcMemInfo(data []byte, key string) (int64, bool) {
	for _, rawLine := range bytes.Split(data, []byte{'\n'}) {
		line := strings.TrimSpace(string(rawLine))
		if !strings.HasPrefix(line, key) {
			continue
		}
		fields := strings.Fields(line[len(key):])
		if len(fields) == 0 {
			return 0, false
		}
		v, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil || v < 0 {
			return 0, false
		}
		mult := int64(1024)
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

// each parent charges all its children.  pair each limit with memory.current
// from the same directory so sibling processes count against the parent.
func cgroupV2Limits(root, rel string, pressure *memoryPressure) int64 {
	root = filepath.Clean(root)
	var limit int64
	for dir := joinCgroupRelPath(root, rel); ; dir = filepath.Dir(dir) {
		var local int64
		for _, name := range []string{"memory.max", "memory.high"} {
			data, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				if pressure != nil && (dir != root || !os.IsNotExist(err)) {
					pressure.complete = false
				}
				continue
			}
			if v, ok := parseCgroupV2MemoryMax(data); ok {
				local = minPositiveInt64(local, v)
			} else if pressure != nil && strings.TrimSpace(string(data)) != "max" {
				pressure.complete = false
			}
		}
		if local > 0 {
			limit = minPositiveInt64(limit, local)
			if pressure != nil {
				statData, statErr := os.ReadFile(filepath.Join(dir, "memory.stat"))
				pressure.cgroupWithStat(local, filepath.Join(dir, "memory.current"), statData, statErr, "inactive_file")
			}
		}
		if dir == root || filepath.Dir(dir) == dir {
			return limit
		}
	}
}

// detectCgroupV1LimitFromFS walks from the process's cgroup v1 memory directory
// up to cgroupRoot/memory, reading both memory.limit_in_bytes and
// memory.stat's hierarchical_memory_limit and returning the minimum valid limit.
func detectCgroupV1LimitFromFS(cgroupRoot, v1RelPath string, pressure *memoryPressure) int64 {
	memRoot := filepath.Join(filepath.Clean(cgroupRoot), "memory")
	cur := joinCgroupRelPath(memRoot, v1RelPath)
	var limit int64
	for {
		var local int64
		if data, err := os.ReadFile(filepath.Join(cur, "memory.limit_in_bytes")); err == nil {
			if v, ok := parseCgroupV1MemoryLimit(data); ok {
				local = minPositiveInt64(local, v)
			}
		} else if pressure != nil {
			pressure.complete = false
		}
		statData, statErr := os.ReadFile(filepath.Join(cur, "memory.stat"))
		if statErr == nil {
			if v, ok := parseCgroupV1HierarchicalMemoryLimit(statData); ok {
				local = minPositiveInt64(local, v)
			}
		}
		if local > 0 {
			limit = minPositiveInt64(limit, local)
			if pressure != nil {
				pressure.cgroupWithStat(local, filepath.Join(cur, "memory.usage_in_bytes"), statData, statErr, "total_inactive_file")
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
	cgroupV2 := cgroupV2Limits(cgroupRoot, v2Path, nil)
	var cgroupV1 int64
	if cgroupV2 == 0 {
		cgroupV1 = detectCgroupV1LimitFromFS(cgroupRoot, v1MemPath, nil)
	}
	return effectiveMemoryLimit(hostRAM, cgroupV2, cgroupV1)
}
