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

	// PartGroupSnapImport is {KV,Queue,Run}Group.snapImportMu, serializing group
	// catchup snapshot exports (RLock) against live partition snapshot imports
	// (Lock) strictly below RuntimeApply and strictly above QueueGroupPartGC,
	// KV*, Queue*, Run*, and RuntimeApplyState.
	PartGroupSnapImport [6]struct{}
	// QueueGroupPartGC is queueGroupPartition.gcMu, serializing per-partition
	// coldstore maintenance GC and pending SST flushes against live partition
	// move and catchup snapshot cuts. Strictly below PartGroupSnapImport and
	// strictly above Queue engine and ColdStore/ColdLog locks.
	QueueGroupPartGC [7]struct{}

	// KV engine locks.
	// KVReplicated is Table.rmu.
	KVReplicated [8]struct{}
	// KVCommit is Table.cmu.
	KVCommit [9]struct{}
	// KVStripe is the mu of one stripe of Table.  a goroutine never has two of them.
	KVStripe [10]struct{}
	// KVQueue is Table.qmu.  a write keeps it locked while Log.Stage locks RuntimeStage.
	KVQueue [11]struct{}

	// Queue engine locks (ordered strictly below KV engine locks so
	// TestRanksAreInOrder keeps a single monotonic sequence).
	// QueueReclaim serializes Partition-level checkpoint cuts.
	QueueReclaim [12]struct{}
	// QueueColdGate serializes non-WAL cold transitions against checkpoint cuts.
	QueueColdGate [13]struct{}
	// QueueCommit serializes overlay commit and truncation drains.
	QueueCommit [14]struct{}
	// QueueStripe is one of the per-pointer stripe locks in queueengine.Partition.
	// A goroutine never owns two QueueStripe locks simultaneously.
	QueueStripe [15]struct{}
	// QueueInProg protects active replicated lease maps in queueengine.Partition.
	QueueInProg [16]struct{}
	// QueueTracker protects scope pause/priority and cold-pointer tracker state.
	QueueTracker [17]struct{}

	// IdemOrder is IdemStore.stageOrderMu, held across Runtime.Stage and
	// ListStaging.AddStaged and acquired by ListStaging.Truncate/Add.
	IdemOrder [18]struct{}

	// Run engine outer locks (strictly below Band 1 RuntimeReclaim < RuntimeApply
	// and strictly above PartGroupStageOrder < Band 2 RuntimeStage).
	// RunLifecycle is record/engine.Engine.lifecycleMu.
	RunLifecycle [19]struct{}
	// RunSprig is one per-sprig lock in record/engine.RunIndex.
	RunSprig [20]struct{}

	// PartGroupStageOrder is {KV,Queue,Run}Group.stageOrderMu, held across
	// Runtime.Stage and applyQueue enqueue to keep GroupLSNs strictly ordered
	// across sibling partitions. Placed strictly below KVQueue, QueueCommit,
	// IdemOrder, and RunSprig (so RunGroup SaveStep under RunSprig can acquire
	// stageOrderMu without inversion) and strictly above RuntimeStage.
	PartGroupStageOrder [21]struct{}

	// Runtime Band 2: WAL staging lock acquired inside engine Stage paths,
	// strictly below KVQueue, IdemOrder, RunSprig, and PartGroupStageOrder, and
	// strictly above PartGroupControlApply, PartGroupOutbox, and RunSlab.
	RuntimeStage [22]struct{}

	// PartGroupControlApply is {KV,Queue,Run}Group.controlApplyMu, serializing
	// in-memory committed control transitions from AdvanceCommit (under
	// RuntimeStage) and Apply (under RuntimeApply). Acquires only leaf
	// partition-group locks below it.
	PartGroupControlApply [23]struct{}
	// PartGroupOutbox is {queue,run}GroupPartition.outboxMu, guarding in-memory
	// outbox staging snapshots and truncation strictly below RuntimeStage.
	PartGroupOutbox [24]struct{}
	// PartGroupPartMig is {KV,Queue,Run}Group.partMigMu, guarding per-partition
	// live migration snapshot sessions and staging generation state.
	PartGroupPartMig [25]struct{}
	// PartGroupApplyQ is {KV,Queue,Run}Group.applyQMu, guarding applyQueue, byte
	// accounting, pendingApplyByPart, and lastStagedLSN.
	PartGroupApplyQ [26]struct{}
	// PartGroupMu is {KV,Queue,Run}Group.mu, guarding the partition map, epoch
	// caches, and per-partition op-lock registry.
	PartGroupMu [27]struct{}
	// QueueGroupReadyPublish is QueueGroup.readyPublishMu, serializing ReadyHub
	// and ptrToPart publishing against role-stepdown, reset, and partition
	// eviction. Strictly below PartGroupMu and strictly above PartGroupPartMu,
	// QueueReadyBudget, and QueueReady.
	QueueGroupReadyPublish [28]struct{}
	// PartGroupPartMu is {kv,queue,run}GroupPartition.mu, guarding partition
	// lifecycle, fencing, epoch, and watermark state.
	PartGroupPartMu [29]struct{}

	// QueueTombLeaf is a strict leaf RWMutex for seenRing, run/singleton
	// tracking, and observability stores; never acquires any higher lock.
	QueueTombLeaf [30]struct{}
	// QueueReadyBudget is ElasticReadyHubBudget.mu, strictly above QueueReady.
	// Reclaim passes snapshot borrowers under QueueReadyBudget and release it
	// before calling into any ReadyHub.
	QueueReadyBudget [31]struct{}
	// QueueReady is ReadyHub.mu (strict leaf; never held while acquiring any
	// Partition, QueueGroup, or QueueReadyBudget lock).
	QueueReady [32]struct{}
	// QueueProv is provStore.mu (strict leaf for primary-local volatile
	// provisional reservations; acquired under QueueStripe and never acquires
	// any other lock).
	QueueProv [33]struct{}
	// QueueArenaBudget is ElasticArenaBudget.mu, strictly above QueueArena.
	QueueArenaBudget [34]struct{}
	// QueueArena is queue/engine.Arena.mu (strict leaf slab allocator lock; never
	// held while acquiring QueueArenaBudget or any higher queue lock).
	QueueArena [35]struct{}

	// Run engine inner/cold/leaf locks (strictly below Band 2 RuntimeStage and
	// strictly above Band 3 runtime strict leaves).
	// RunSlab protects off-heap slab allocator state.
	RunSlab [36]struct{}
	// RunColdWrite serializes cold block writes for the Runs engine.
	RunColdWrite [37]struct{}
	// RunColdMeta protects Runs cold block index/metadata state.
	RunColdMeta [38]struct{}
	// RunColdIO protects Runs cold block file handle I/O cache.
	RunColdIO [39]struct{}
	// RunTombLeaf is a strict leaf lock for Runs tombstones.
	RunTombLeaf [40]struct{}

	// PartGroupMemSnap is {KV,Queue,Run}Group.memSnap.mu, serializing atomic
	// MemDB group-snapshot persist, load, and remove operations on MetaFS.
	// Strictly below RuntimeApply, PartGroupSnapImport, QueueGroupPartGC, and
	// PartGroupMu (Load unlocks before callers record tombstones under
	// PartGroupMu), and strictly above ColdStoreWrite and PebblePool*.
	PartGroupMemSnap [41]struct{}

	// Shared ColdStore, PebblePool, and ColdLog locks (used by KV, Queue,
	// and Runs v2, strictly below engine locks and strictly above Runtime Band 3).
	// ColdStoreWrite serializes queue coldstore spill-buffer writes, flushes,
	// and heavy-pointer promotions.
	ColdStoreWrite [42]struct{}

	// PebblePool locks sit strictly below ColdStoreWrite and all engine/group
	// locks, and strictly above ColdStoreMeta because queue/coldstore callbacks
	// passed to PartitionHandle.Apply and IngestSortedSST acquire ColdStoreMeta
	// while holding PebblePoolApply and PebblePoolInc.
	// PebblePoolClose serializes Pool.Close and MemPool.Close teardown.
	PebblePoolClose [43]struct{}
	// PebblePoolImport serializes PartitionImporter and MemPartitionImporter state.
	PebblePoolImport [44]struct{}
	// PebblePoolReclaim serializes DB.RunReclaimOnce physical deletion passes.
	PebblePoolReclaim [45]struct{}
	// PebblePoolApply serializes PartitionHandle and MemPartitionHandle writes,
	// hides, ingests, and closes (multi-partition batches lock handles in
	// strictly ascending PartitionID order).
	PebblePoolApply [46]struct{}
	// PebblePoolInc guards DB and MemDB incarnation allocation, handle registry,
	// and per-incarnation pin counters.
	PebblePoolInc [47]struct{}
	// PebblePoolGroupLSN guards DB.groupLSNMu map lookups and per-group
	// groupLSNState.mu write serialization (never held simultaneously).
	PebblePoolGroupLSN [48]struct{}
	// PebblePoolState guards PartitionHandle and MemPartitionHandle metadata,
	// hidden/closed state, and reader incarnation pinning.
	PebblePoolState [49]struct{}
	// PebblePoolMem guards MemDB in-memory live/durable maps and pin counts.
	PebblePoolMem [50]struct{}
	// PebblePoolFlush guards DB coalesced flush coordination and close state.
	PebblePoolFlush [51]struct{}
	// PebblePoolBGJob is a strict leaf lock for Pebble EventListener job and
	// background error tracking.
	PebblePoolBGJob [52]struct{}

	// ColdStoreMeta guards queue coldstore stream metadata, pending-delta index,
	// and bloom/manifest state.
	ColdStoreMeta [53]struct{}
	// ColdLogWrite serializes coldlog active segment appends, flushes, and seals.
	ColdLogWrite [54]struct{}
	// ColdLogMeta guards coldlog segment registry, refcounted read/snap/move/reloc
	// pins, relocation commits, and physical recycle state.
	ColdLogMeta [55]struct{}
	// ColdLogIO protects coldlog open file-descriptor LRU cache.
	ColdLogIO [56]struct{}
	// ColdLogReadPool guards coldlog bounded read-buffer credit pool waiters.
	ColdLogReadPool [57]struct{}

	// Runtime Band 3: strict leaf locks for shard.Runtime, strictly below ALL
	// engine and cold locks (including QueueTombLeaf, QueueReady, QueueProv,
	// QueueArena, RunTombLeaf, PebblePoolBGJob, and ColdLogReadPool).
	// RuntimeApplyState guards apply/op pause counters, in-flight counts, and health errors.
	RuntimeApplyState [58]struct{}
	// RuntimeCommitWait guards the commit-waiter broadcast channel.
	RuntimeCommitWait [59]struct{}
	// RuntimeUnfence guards fence/unfence transitions and escalation state.
	RuntimeUnfence [60]struct{}
	// RuntimeHook guards the installed ReplicationHook.
	RuntimeHook [61]struct{}
	// RuntimeWaiter guards the installed ReadCommitWaiter.
	RuntimeWaiter [62]struct{}
	// RuntimeTail guards the attached replication Tail.
	RuntimeTail [63]struct{}
	// RuntimeSnapPins guards active snapshot pins.
	RuntimeSnapPins [64]struct{}
	// RuntimeHealth guards the health-change broadcast channel.
	RuntimeHealth [65]struct{}
	// RuntimeApplyWait guards the LSN-targeted apply-waiter heap.
	RuntimeApplyWait [66]struct{}
)
