// Package lockrank gives each mutex of the KV path a place in one lock
// order.  a build with the tag lockrank panics when a goroutine locks two
// of them against that order, so a test on one goroutine finds a deadlock
// that needs two goroutines to occur.  a build without the tag uses plain
// sync mutexes.
package lockrank

// the ranks, in lock order.  a goroutine that has a lock of one rank locks
// only the ranks below it in this file, and never a second lock of the same
// rank.  the array length of a rank is its place in the order.
// TestRanksAreInOrder fails when the lengths do not go up by one.
type (
	// KVSweep is Table.smu.  Sweep keeps it locked while Log.Finish locks KVShard.applyMu.
	KVSweep [1]struct{}
	// KVReclaim is KVShard.reclaimMu.
	KVReclaim [2]struct{}
	// KVApply is KVShard.applyMu.
	KVApply [3]struct{}
	// KVReplicated is Table.rmu.
	KVReplicated [4]struct{}
	// KVCommit is Table.cmu.
	KVCommit [5]struct{}
	// KVStripe is the mu of one stripe of Table.  a goroutine never has two of them.
	KVStripe [6]struct{}
	// KVQueue is Table.qmu.  a write keeps it locked while Log.Stage locks KVShard.stageMu.
	KVQueue [7]struct{}
	// KVStage is KVShard.stageMu.
	KVStage [8]struct{}
	// KVApplyState is KVShard.applyStateMu.
	KVApplyState [9]struct{}
	// KVCommitWait is KVShard.commitWaitMu.
	KVCommitWait [10]struct{}
	// KVUnfence is KVShard.unfenceMu.
	KVUnfence [11]struct{}
	// KVHook is KVShard.hookMu.
	KVHook [12]struct{}
	// KVWaiter is KVShard.waiterMu.
	KVWaiter [13]struct{}
	// KVTail is KVShard.tailMu.
	KVTail [14]struct{}

	// Queue ranks (independent queue shard path; ordered strictly below KV ranks
	// so TestRanksAreInOrder keeps a single monotonic sequence).
	// QueueReclaim serializes queue WAL reclamation and cold checkpoint flushes.
	QueueReclaim [15]struct{}
	// QueueApply serializes committed record drains into hot DRAM / cold storage.
	QueueApply [16]struct{}
	// QueueColdGate serializes non-WAL cold transitions (refill, wheel promotion,
	// spills, and deferred cold block drops) against checkpoint FlushUpTo/WriteCheckpoint.
	QueueColdGate [17]struct{}
	// QueueCommit serializes overlay commit and truncation drains.
	QueueCommit [18]struct{}
	// QueueStripe is one of the 256 per-pointer stripe locks in queueengine.Table.
	// A goroutine never holds two QueueStripe locks simultaneously.
	QueueStripe [19]struct{}
	// QueueInProg protects active lease maps and the 100ms in-progress wheel.
	QueueInProg [20]struct{}
	// QueueTracker protects GroupJobTracker and off-heap tombstone/cancel tables.
	QueueTracker [21]struct{}
	// QueueWheel protects the DRAM L0 timing wheel and parked-bucket wakeups.
	QueueWheel [22]struct{}
	// QueueOrder is queueengine.Table.qmu, held across Log.Stage and overlay enqueue.
	QueueOrder [23]struct{}
	// QueueStage is the queue WAL staging lock.
	QueueStage [24]struct{}
	// QueueCold protects ODirectFIFOWheelStore block/chain/wheel metadata.
	QueueCold [25]struct{}
	// QueueColdIO protects ODirectFIFOWheelStore file handle LRU cache.
	QueueColdIO [26]struct{}
	// QueueColdIndex guards ColdIndex (PebbleColdIndex / MemColdIndex)
	// metadata, snapshot pins, and flush state; acquired under QueueColdGate,
	// QueueCommit -> QueueStripe, or QueueTracker; never acquires any Table or
	// coldqueue lock.
	QueueColdIndex [27]struct{}
	// QueuePtrRegistry is a strict leaf RWMutex for pointerRegistry
	// (ptrByHash + scopeToPtrs), readable from coldqueue callbacks; never
	// acquires any other lock.
	QueuePtrRegistry [28]struct{}
	// QueueTombLeaf is a strict leaf RWMutex for tombstones + coldSuperseded,
	// readable from coldqueue callbacks; never acquires any other lock.
	QueueTombLeaf [29]struct{}
	// QueueApplyState is QueueShard.applyStateMu (strict leaf; never held
	// while calling into Table or lower ranks).
	QueueApplyState [30]struct{}
	// QueueCommitWait is QueueShard.commitWaitMu (strict leaf; never held
	// while calling into Table or lower ranks).
	QueueCommitWait [31]struct{}
	// QueueUnfence is QueueShard.unfenceMu (strict leaf; never held
	// while calling into Table or lower ranks).
	QueueUnfence [32]struct{}
	// QueueHook is QueueShard.hookMu (strict leaf; never held
	// while calling into Table or lower ranks).
	QueueHook [33]struct{}
	// QueueWaiter is QueueShard.waiterMu (strict leaf; never held
	// while calling into Table or lower ranks).
	QueueWaiter [34]struct{}
	// QueueSnapPins is QueueShard.snapPinsMu (strict leaf; never held
	// while calling into Table or lower ranks).
	QueueSnapPins [35]struct{}
	// QueueReady is ReadyHub.mu (strict leaf; never held while acquiring any
	// Table or Shard lock).
	QueueReady [36]struct{}
)
