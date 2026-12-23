// Package lockrank gives each mutex of the statestore path a place in one lock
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
	// QueuePoolInit is Node.queuePoolInitMu, serializing lazy open/close of the
	// node-wide Queue pebblepool/mempool, ElasticArenaBudget, ReadBufferPool,
	// and shared coldlog IOPool. Never acquired under any shard/runtime lock.
	QueuePoolInit [1]struct{}

	// KVSweep is Table.smu.  Sweep keeps it locked while Log.Finish locks RuntimeApply.
	KVSweep [2]struct{}

	// QueueGroupPartStage is queueGroupPartition.stageMu, serializing primary
	// sequence allocation, staging, and deferred-apply drains on one Queue
	// partition. Strictly above RuntimeReclaim and RuntimeApply, and released
	// before calling Runtime.Finish so concurrent writes pipeline.
	QueueGroupPartStage [3]struct{}

	// Runtime Band 1: shard lifecycle serialization locks, strictly below
	// KVSweep/QueueGroupPartStage and strictly above BOTH KV and Queue engine locks.
	// RuntimeReclaim serializes WAL reclamation and engine checkpoint flushes.
	RuntimeReclaim [4]struct{}
	// RuntimeApply serializes replicated batch admission, truncation, and apply drains.
	RuntimeApply [5]struct{}

	// KVGroupSnapImport is KVGroup.snapImportMu, serializing group catchup
	// snapshot exports (RLock) against live partition snapshot imports (Lock)
	// strictly above KVCommit (acquired by reopenPartitionAfterImport) and
	// RuntimeApplyState (acquired by PauseAndDrainApply).
	KVGroupSnapImport [6]struct{}
	// QueueGroupSnapImport is QueueGroup.snapImportMu, serializing group catchup
	// snapshot exports (RLock) against live partition snapshot imports (Lock)
	// strictly above QueueGroupPartGC, QueueColdGate/QueueCommit, and RuntimeApplyState.
	QueueGroupSnapImport [7]struct{}
	// QueueGroupPartGC is queueGroupPartition.gcMu, serializing per-partition
	// coldstore maintenance GC and pending SST flushes against live partition
	// move and catchup snapshot cuts. Strictly below QueueGroupSnapImport and
	// strictly above Queue engine and ColdStore/ColdLog locks.
	QueueGroupPartGC [8]struct{}

	// KV engine locks.
	// KVReplicated is Table.rmu.
	KVReplicated [9]struct{}
	// KVCommit is Table.cmu.
	KVCommit [10]struct{}
	// KVStripe is the mu of one stripe of Table.  a goroutine never has two of them.
	KVStripe [11]struct{}
	// KVQueue is Table.qmu.  a write keeps it locked while Log.Stage locks RuntimeStage.
	KVQueue [12]struct{}
	// KVGroupStageOrder is KVGroup.stageOrderMu, held across Runtime.Stage and
	// applyQueue enqueue to keep GroupLSNs strictly ordered across sibling
	// partitions (acquired under KVReplicated or KVQueue, strictly above RuntimeStage).
	KVGroupStageOrder [13]struct{}

	// Queue engine locks (ordered strictly below KV engine locks so
	// TestRanksAreInOrder keeps a single monotonic sequence).
	// QueueReclaim serializes Partition-level checkpoint cuts.
	QueueReclaim [14]struct{}
	// QueueColdGate serializes non-WAL cold transitions against checkpoint cuts.
	QueueColdGate [15]struct{}
	// QueueCommit serializes overlay commit and truncation drains.
	QueueCommit [16]struct{}
	// QueueStripe is one of the per-pointer stripe locks in queueengine.Partition.
	// A goroutine never owns two QueueStripe locks simultaneously.
	QueueStripe [17]struct{}
	// QueueInProg protects active replicated lease maps in queueengine.Partition.
	QueueInProg [18]struct{}
	// QueueTracker protects scope pause/priority and cold-pointer tracker state.
	QueueTracker [19]struct{}
	// QueueGroupStageOrder is QueueGroup.stageOrderMu, held across Runtime.Stage
	// and applyQueue enqueue to keep GroupLSNs strictly ordered across sibling
	// queue partitions (strictly above RuntimeStage).
	QueueGroupStageOrder [20]struct{}

	// IdemOrder is IdemStore.stageOrderMu, held across Runtime.Stage and
	// ListStaging.AddStaged and acquired by ListStaging.Truncate/Add.
	IdemOrder [21]struct{}

	// Run engine outer locks (strictly below Band 1 RuntimeReclaim < RuntimeApply
	// and strictly above Band 2 RuntimeStage).
	// RunLifecycle is record/engine.Engine.lifecycleMu.
	RunLifecycle [22]struct{}
	// RunSprig is one per-sprig lock in record/engine.RunIndex.
	RunSprig [23]struct{}

	// Runtime Band 2: WAL staging lock acquired inside engine Stage paths,
	// strictly below KVQueue, KVGroupStageOrder, QueueGroupStageOrder,
	// IdemOrder, and RunSprig, and strictly above KVGroupControlApply,
	// QueueGroupControlApply, QueueGroupOutbox, and RunSlab.
	RuntimeStage [24]struct{}

	// KVGroupControlApply is KVGroup.controlApplyMu, serializing in-memory
	// committed control transitions from AdvanceCommit (under RuntimeStage) and
	// Apply (under RuntimeApply). Acquires only unranked leaf KVGroup locks.
	KVGroupControlApply [25]struct{}
	// QueueGroupControlApply is QueueGroup.controlApplyMu, serializing in-memory
	// committed control transitions from AdvanceCommit (under RuntimeStage) and
	// Apply (under RuntimeApply). Acquires only leaf QueueGroup locks.
	QueueGroupControlApply [26]struct{}
	// QueueGroupOutbox is queueGroupPartition.outboxMu, guarding in-memory
	// outbox staging snapshots and truncation strictly below RuntimeStage.
	QueueGroupOutbox [27]struct{}
	// QueueGroupPartMig is QueueGroup.partMigMu, guarding per-partition live
	// migration snapshot sessions and staging generation state.
	QueueGroupPartMig [28]struct{}
	// QueueGroupApplyQ is QueueGroup.applyQMu, guarding applyQueue, byte
	// accounting, pendingApplyByPart, and lastStagedLSN.
	QueueGroupApplyQ [29]struct{}
	// QueueGroupMu is QueueGroup.mu, guarding the partition map, epoch caches,
	// and per-partition op-lock registry.
	QueueGroupMu [30]struct{}
	// QueueGroupReadyPublish is QueueGroup.readyPublishMu, serializing ReadyHub
	// and ptrToPart publishing against role-stepdown, reset, and partition
	// eviction. Strictly below QueueGroupMu and strictly above QueueGroupPartMu,
	// QueueReadyBudget, and QueueReady.
	QueueGroupReadyPublish [31]struct{}
	// QueueGroupPartMu is queueGroupPartition.mu, guarding partition lifecycle,
	// fencing, epoch, and watermark state.
	QueueGroupPartMu [32]struct{}

	// QueueTombLeaf is a strict leaf RWMutex for seenRing, run/singleton
	// tracking, and observability stores; never acquires any higher lock.
	QueueTombLeaf [33]struct{}
	// QueueReadyBudget is ElasticReadyHubBudget.mu, strictly above QueueReady.
	// Reclaim passes snapshot borrowers under QueueReadyBudget and release it
	// before calling into any ReadyHub.
	QueueReadyBudget [34]struct{}
	// QueueReady is ReadyHub.mu (strict leaf; never held while acquiring any
	// Partition, QueueGroup, or QueueReadyBudget lock).
	QueueReady [35]struct{}
	// QueueProv is provStore.mu (strict leaf for primary-local volatile
	// provisional reservations; acquired under QueueStripe and never acquires
	// any other lock).
	QueueProv [36]struct{}
	// QueueArenaBudget is ElasticArenaBudget.mu, strictly above QueueArena.
	QueueArenaBudget [37]struct{}
	// QueueArena is queue/engine.Arena.mu (strict leaf slab allocator lock; never
	// held while acquiring QueueArenaBudget or any higher queue lock).
	QueueArena [38]struct{}

	// Run engine inner/cold/leaf locks (strictly below Band 2 RuntimeStage and
	// strictly above Band 3 runtime strict leaves).
	// RunSlab protects off-heap slab allocator state.
	RunSlab [39]struct{}
	// RunColdWrite serializes cold block writes for the Runs engine.
	RunColdWrite [40]struct{}
	// RunColdMeta protects Runs cold block index/metadata state.
	RunColdMeta [41]struct{}
	// RunColdIO protects Runs cold block file handle I/O cache.
	RunColdIO [42]struct{}
	// RunTombLeaf is a strict leaf lock for Runs tombstones.
	RunTombLeaf [43]struct{}

	// Shared ColdStore, PebblePool, and ColdLog locks (used by KV, Queue,
	// and Runs v2, strictly below engine locks and strictly above Runtime Band 3).
	// ColdStoreWrite serializes queue coldstore spill-buffer writes, flushes,
	// and heavy-pointer promotions.
	ColdStoreWrite [44]struct{}

	// PebblePool locks sit strictly below ColdStoreWrite and all engine/group
	// locks, and strictly above ColdStoreMeta because queue/coldstore callbacks
	// passed to PartitionHandle.Apply and IngestSortedSST acquire ColdStoreMeta
	// while holding PebblePoolApply and PebblePoolInc.
	// PebblePoolClose serializes Pool.Close and MemPool.Close teardown.
	PebblePoolClose [45]struct{}
	// PebblePoolImport serializes PartitionImporter and MemPartitionImporter state.
	PebblePoolImport [46]struct{}
	// PebblePoolReclaim serializes DB.RunReclaimOnce physical deletion passes.
	PebblePoolReclaim [47]struct{}
	// PebblePoolApply serializes PartitionHandle and MemPartitionHandle writes,
	// hides, ingests, and closes (multi-partition batches lock handles in
	// strictly ascending PartitionID order).
	PebblePoolApply [48]struct{}
	// PebblePoolInc guards DB and MemDB incarnation allocation, handle registry,
	// and per-incarnation pin counters.
	PebblePoolInc [49]struct{}
	// PebblePoolGroupLSN guards DB.groupLSNMu map lookups and per-group
	// groupLSNState.mu write serialization (never held simultaneously).
	PebblePoolGroupLSN [50]struct{}
	// PebblePoolState guards PartitionHandle and MemPartitionHandle metadata,
	// hidden/closed state, and reader incarnation pinning.
	PebblePoolState [51]struct{}
	// PebblePoolMem guards MemDB in-memory live/durable maps and pin counts.
	PebblePoolMem [52]struct{}
	// PebblePoolFlush guards DB coalesced flush coordination and close state.
	PebblePoolFlush [53]struct{}
	// PebblePoolBGJob is a strict leaf lock for Pebble EventListener job and
	// background error tracking.
	PebblePoolBGJob [54]struct{}

	// ColdStoreMeta guards queue coldstore stream metadata, pending-delta index,
	// and bloom/manifest state.
	ColdStoreMeta [55]struct{}
	// ColdLogWrite serializes coldlog active segment appends, flushes, and seals.
	ColdLogWrite [56]struct{}
	// ColdLogMeta guards coldlog segment registry, refcounted read/snap/move/reloc
	// pins, relocation commits, and physical recycle state.
	ColdLogMeta [57]struct{}
	// ColdLogIO protects coldlog open file-descriptor LRU cache.
	ColdLogIO [58]struct{}
	// ColdLogReadPool guards coldlog bounded read-buffer credit pool waiters.
	ColdLogReadPool [59]struct{}

	// Runtime Band 3: strict leaf locks for shard.Runtime, strictly below ALL
	// engine and cold locks (including QueueTombLeaf, QueueReady, QueueProv,
	// QueueArena, RunTombLeaf, PebblePoolBGJob, and ColdLogReadPool).
	// RuntimeApplyState guards apply/op pause counters, in-flight counts, and health errors.
	RuntimeApplyState [60]struct{}
	// RuntimeCommitWait guards the commit-waiter broadcast channel.
	RuntimeCommitWait [61]struct{}
	// RuntimeUnfence guards fence/unfence transitions and escalation state.
	RuntimeUnfence [62]struct{}
	// RuntimeHook guards the installed ReplicationHook.
	RuntimeHook [63]struct{}
	// RuntimeWaiter guards the installed ReadCommitWaiter.
	RuntimeWaiter [64]struct{}
	// RuntimeTail guards the attached replication Tail.
	RuntimeTail [65]struct{}
	// RuntimeSnapPins guards active snapshot pins.
	RuntimeSnapPins [66]struct{}
	// RuntimeHealth guards the health-change broadcast channel.
	RuntimeHealth [67]struct{}
	// RuntimeApplyWait guards the LSN-targeted apply-waiter heap.
	RuntimeApplyWait [68]struct{}
)
