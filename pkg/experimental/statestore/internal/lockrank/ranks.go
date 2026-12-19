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
	// KVSweep is Table.smu.  Sweep keeps it locked while Log.Finish locks RuntimeApply.
	KVSweep [1]struct{}

	// Runtime Band 1: shard lifecycle serialization locks, strictly below
	// KVSweep and strictly above BOTH KV and Queue engine locks.
	// RuntimeReclaim serializes WAL reclamation and engine checkpoint flushes.
	RuntimeReclaim [2]struct{}
	// RuntimeApply serializes replicated batch admission, truncation, and apply drains.
	RuntimeApply [3]struct{}

	// KV engine locks.
	// KVReplicated is Table.rmu.
	KVReplicated [4]struct{}
	// KVCommit is Table.cmu.
	KVCommit [5]struct{}
	// KVStripe is the mu of one stripe of Table.  a goroutine never has two of them.
	KVStripe [6]struct{}
	// KVQueue is Table.qmu.  a write keeps it locked while Log.Stage locks RuntimeStage.
	KVQueue [7]struct{}

	// Queue engine locks (ordered strictly below KV engine locks so
	// TestRanksAreInOrder keeps a single monotonic sequence).
	// QueueReclaim serializes Table-level cold checkpoint flushes.
	QueueReclaim [8]struct{}
	// QueueColdGate serializes non-WAL cold transitions (refill, wheel promotion,
	// spills, and deferred cold block drops) against checkpoint FlushUpTo/WriteCheckpoint.
	QueueColdGate [9]struct{}
	// QueueCommit serializes overlay commit and truncation drains.
	QueueCommit [10]struct{}
	// QueueStripe is one of the 256 per-pointer stripe locks in queueengine.Table.
	// A goroutine never owns two QueueStripe locks simultaneously.
	QueueStripe [11]struct{}
	// QueueInProg protects active lease maps and the 100ms in-progress wheel.
	QueueInProg [12]struct{}
	// QueueTracker protects GroupJobTracker and off-heap tombstone/cancel tables.
	QueueTracker [13]struct{}
	// QueueWheel protects the DRAM L0 timing wheel and parked-bucket wakeups.
	QueueWheel [14]struct{}
	// QueueOrder is queueengine.Table.qmu, held across Log.Stage and overlay enqueue.
	QueueOrder [15]struct{}
	// QueueStage is the standalone LocalLog / queuebench WAL staging lock.
	QueueStage [16]struct{}

	// IdemOrder is IdemStore.stageOrderMu, held across Runtime.Stage and
	// ListStaging.AddStaged and acquired by ListStaging.Truncate/Add.
	IdemOrder [17]struct{}

	// Run engine outer locks (strictly below Band 1 RuntimeReclaim < RuntimeApply
	// and strictly above Band 2 RuntimeStage).
	// RunLifecycle is record/engine.Engine.lifecycleMu.
	RunLifecycle [18]struct{}
	// RunSprig is one per-sprig lock in record/engine.RunIndex.
	RunSprig [19]struct{}

	// Runtime Band 2: WAL staging lock acquired inside engine Stage paths,
	// strictly below KVQueue, QueueOrder, IdemOrder, and RunSprig, and strictly
	// above QueueCold and RunSlab.
	RuntimeStage [20]struct{}

	// QueueCold protects ODirectFIFOWheelStore block/chain/wheel metadata.
	QueueCold [21]struct{}
	// QueueColdIO protects ODirectFIFOWheelStore file handle LRU cache.
	QueueColdIO [22]struct{}
	// QueueColdIndex guards ColdIndex (PebbleColdIndex / MemColdIndex)
	// metadata, snapshot pins, and flush state; acquired under QueueColdGate,
	// QueueCommit -> QueueStripe, or QueueTracker; never acquires any Table or
	// coldqueue lock.
	QueueColdIndex [23]struct{}
	// QueuePtrRegistry is a strict leaf RWMutex for pointerRegistry
	// (ptrByHash + scopeToPtrs), readable from coldqueue callbacks; never
	// acquires any other lock.
	QueuePtrRegistry [24]struct{}
	// QueueTombLeaf is a strict leaf RWMutex for tombstones + coldSuperseded,
	// readable from coldqueue callbacks; never acquires any other lock.
	QueueTombLeaf [25]struct{}
	// QueueSnapPins is queueengine.Shard.snapPinsMu (strict leaf; never held
	// while calling into Table or lower ranks).
	QueueSnapPins [26]struct{}
	// QueueReady is ReadyHub.mu (strict leaf; never held while acquiring any
	// Table or Shard lock).
	QueueReady [27]struct{}
	// QueueProv is provStore.mu (strict leaf for primary-local volatile
	// provisional reservations; acquired under QueueStripe and never acquires
	// any other lock).
	QueueProv [28]struct{}

	// Run engine inner/cold/leaf locks (strictly below Band 2 RuntimeStage and
	// strictly above Band 3 runtime strict leaves).
	// RunSlab protects off-heap slab allocator state.
	RunSlab [29]struct{}
	// RunColdWrite serializes cold block writes for the Runs engine.
	RunColdWrite [30]struct{}
	// RunColdMeta protects Runs cold block index/metadata state.
	RunColdMeta [31]struct{}
	// RunColdIO protects Runs cold block file handle I/O cache.
	RunColdIO [32]struct{}
	// RunTombLeaf is a strict leaf lock for Runs tombstones.
	RunTombLeaf [33]struct{}

	// Runtime Band 3: strict leaf locks for shard.Runtime, strictly below ALL
	// engine and cold locks (including QueueTombLeaf, QueueReady, QueueProv, and RunTombLeaf).
	// RuntimeApplyState guards apply/op pause counters, in-flight counts, and health errors.
	RuntimeApplyState [34]struct{}
	// RuntimeCommitWait guards the commit-waiter broadcast channel.
	RuntimeCommitWait [35]struct{}
	// RuntimeUnfence guards fence/unfence transitions and escalation state.
	RuntimeUnfence [36]struct{}
	// RuntimeHook guards the installed ReplicationHook.
	RuntimeHook [37]struct{}
	// RuntimeWaiter guards the installed ReadCommitWaiter.
	RuntimeWaiter [38]struct{}
	// RuntimeTail guards the attached replication Tail.
	RuntimeTail [39]struct{}
	// RuntimeSnapPins guards active snapshot pins.
	RuntimeSnapPins [40]struct{}
	// RuntimeHealth guards the health-change broadcast channel.
	RuntimeHealth [41]struct{}
	// RuntimeApplyWait guards the LSN-targeted apply-waiter heap.
	RuntimeApplyWait [42]struct{}
)
