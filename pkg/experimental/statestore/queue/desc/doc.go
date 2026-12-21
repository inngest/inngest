// Package desc implements compact, pointer-free, off-GC-scan queue descriptors
// with dual QueueID and generation-checked QueueHandle addressing.
//
// A Store is not safe for concurrent use without external synchronization.
// Callers in Phase 5 synchronize Store mutations at the shard or stripe lock
// boundary, allowing hot-path callers to mutate scalar Descriptor fields
// directly after Resolve without acquiring a second lock.
//
// # pointerState to Descriptor Field Map
//
// Every field from queue/engine/table.go (pointerState, lines 194-264) maps to
// one of four destinations: inline inside the 128-byte Descriptor, interned in
// scopeTable, stored lazily in a side-table (0 bytes when unused), or dropped
// in Phase 5.
//
//	pointerState field                 Old bytes  Destination in desc / Phase 5
//	---------------------------------  ---------  ------------------------------------------------------
//	ptr.Scope (ScopePath)              64B        Interned in scopeTable; Descriptor.ScopeHandle (4B)
//	ptr.BucketVer (uint32)             4B         Descriptor.BucketVer (4B)
//	ptr.BucketID (uint64)              8B         Descriptor.BucketID (8B)
//	ptr.KeyHash (uint64)               8B         Descriptor.KeyHash (8B)
//	hw (headWindow, incl.              ~224B+     Descriptor.Inline (24B) + State (1B) + slab/ring pages
//	  hw.coldFloorMS,                             (hw.coldTailMaxAtMS dropped in Phase 5 with LaneNormal;
//	  hw.coldTailMaxAtMS)                         coldFloorMS handled by Phase 5 unified cold tier)
//	l0Count (int64)                    8B         Descriptor.L0Count (4B)
//	coldCount (int64)                  8B         Descriptor.ColdCount (4B)
//	coldWheelCount (int64)             8B         Descriptor.ColdWheelCount (4B)
//	coldWheelMinAtMS (int64)           8B         Descriptor.ColdWheelMinAtMS (8B; init EmptyWatermarkMS)
//	coldStorageTier (ColdStorageTier)  1B         Dropped in Phase 5 (unified cold backing)
//	shallowFIFOBytes (int64)           8B         Dropped in Phase 5 (no shallow/deep tier split)
//	shallowTombSafeLSN (uint64)        8B         Dropped in Phase 5 (no shallow 'q' copy LSN tracking)
//	inTransitCount (int64)             8B         Dropped in Phase 5 (transient refill state)
//	inProgCount (int64)                8B         Descriptor.InProgCount (4B)
//	provisionalCount (int64)           8B         Descriptor.ProvisionalCount (2B)
//	provisionalLeaseUntilMS (int64)    8B         Lazy LeaseSide.ProvisionalLeaseUntilMS (0B unused)
//	provLimit (int64)                  8B         Descriptor.ProvLimit (2B)
//	normPoppedMaxAtMS (int64)          8B         Dropped in Phase 5 (legacy LaneNormal watermark)
//	parked (bool)                      1B         Descriptor.Flags bit FlagParked (0B extra)
//	wakeAtMS (int64)                   8B         Lazy ParkSide.WakeAtMS (0B unused)
//	lastUnparkedAtMS (int64)           8B         Lazy ParkSide.LastUnparkedAtMS (0B unused)
//	sequential (bool)                  1B         Descriptor.Flags bit FlagSequential (0B extra)
//	cancelClearedSeq (bool)            1B         Descriptor.Flags bit FlagCancelClearedSeq (0B extra)
//	coldMetaLoaded (bool)              1B         Descriptor.Flags bit FlagColdMetaLoaded (0B extra)
//	stateRev (uint64)                  8B         Descriptor.StateRev (8B)
//	evictPinCount (int32)              4B         Descriptor.EvictPinCount (4B, widened uint32)
//	isReady (bool)                     1B         Descriptor.Flags bit FlagIsReady (0B extra)
//	lastReadyMinAt (int64)             8B         Descriptor.LastReadyMinAt (8B)
//	lastReadyAwaiting (bool)           1B         Descriptor.Flags bit FlagLastReadyAwaiting (0B extra)
//	lastReadyLeaseUntilMS (int64)      8B         Lazy LeaseSide.LastReadyLeaseUntilMS (0B unused)
//	readyEventSeq (uint64)             8B         Descriptor.ReadyEventSeq (8B, full uint64, non-wrapping)
//	lruPrev (*pointerState)            8B (ptr)   Descriptor.LRUPrev (4B, slot+1 index, pointer-free)
//	lruNext (*pointerState)            8B (ptr)   Descriptor.LRUNext (4B, slot+1 index, pointer-free)
//	lruLinked (bool)                   1B         Internal flagLRULinked bit in Flags (0B extra)
//	lastAccessSeq (uint64)             8B         Dropped in Phase 5 (redundant with intrusive LRU)
//	firstRawKeyHash (uint64)           8B         Lazy SketchSide.FirstRawKeyHash (0B unused)
//	firstKeyCount (uint64)             8B         Lazy SketchSide.FirstKeyCount (0B unused)
//	firstKeySample ([]byte)            24B (ptr)  Lazy SketchSide.FirstKeySample (0B unused)
//	sketch (*bucketStatsSketch)        8B (ptr)   Lazy SketchSide.HeavyHitters (0B unused)
//	hasExecEMA (bool)                  1B         Lazy TelemetrySide.HasExecEMA (0B unused)
//	emaExecMS (float64)                8B         Lazy TelemetrySide.EMAExecMS (0B unused)
//	ackWinIdx (int64)                  8B         Lazy TelemetrySide.AckWinIdx (0B unused)
//	ackWinCur (uint32)                 4B         Lazy TelemetrySide.AckWinCur (0B unused)
//	ackWinPrev (uint32)                4B         Lazy TelemetrySide.AckWinPrev (0B unused)
//	lastAckMS (int64)                  8B         Lazy TelemetrySide.LastAckMS (0B unused)
//
// New fields added directly to Descriptor:
//
//	QueueID (uint64)                   8B         Durable per-partition queue identity (input to Create)
//	Gen (uint32)                       4B         Monotonic 32-bit slot generation for QueueHandle
//	flagHasSideData (1 bit in Flags)   0B extra   Internal guard to skip side-table lookups on Release
//	_ (uint16)                         2B         Explicit reserved padding for exact 128-byte size
//
// Total Descriptor size: 7*8 + 24 (Inline) + 10*4 + 2*2 + 2*1 + 2 (reserved) =
// 128 bytes with zero Go pointers (allocated in runtime noscan spans).
//
// # Phase 5 Seam Notes and Contracts
//
//   - QueueID allocation: QueueID is always supplied as an explicit input to
//     Store.Create rather than derived solely from PartitionSeq, because a
//     single replicated batch at one PartitionSeq may create multiple queues.
//     QueueIDSeq provides a deterministic monotonic allocator for tests and
//     Phase 5 replicated apply paths; live PartitionSeq replication wiring
//     happens in Phase 5.
//   - Pruning contract: Store.Release fails closed with ErrQueueNotEmpty when
//     any count or pin is non-zero (HotLen, ColdCount, ColdWheelCount, L0Count,
//     InProgCount, ProvisionalCount, EvictPinCount). Release does not reject
//     status flags (FlagParked, FlagIsReady, FlagColdMetaLoaded) because Store
//     does not own the external parked heap, ReadyHub, or cold metadata store;
//     Phase 5 callers must unpark, emit ReadyEventEmpty, and reconcile evicted
//     cold metadata before releasing a descriptor.
//   - ColdWheelMinAtMS default: Store.Create initializes ColdWheelMinAtMS to
//     EmptyWatermarkMS (math.MaxInt64) so timestamp 0ms is never conflated with
//     an empty cold timing wheel.
//   - ItemRef.ItemIDHash vs 128-bit queue.ItemKey: ItemRef carries a 64-bit
//     hash/prefix inside its 24-byte hot entry to keep Descriptor and item slab
//     pages compact. Whenever exact 128-bit queue.ItemKey equality is required
//     (dedupe, cancel, mutate-by-ID), Phase 5 adapters dereference the full
//     ItemKey via PayloadRef (arena handle or cold record).
//   - Hot item ordering: Store.PushHot and Store.PopHot order items by
//     non-decreasing AtMS with FIFO insertion order breaking equal-AtMS ties
//     (unlike legacy headWindow.hotEntryLess, which broke equal-AtMS ties by
//     ItemIDHash). Because replicated apply feeds mutations in identical log
//     order on primary and followers, FIFO tie-breaking remains deterministic
//     across replicas while keeping monotonic appends O(1).
//   - Internal flags: flagLRULinked and flagHasSideData are unexported and
//     masked out of Descriptor.SetFlag / ClearFlag so callers cannot corrupt
//     Store-managed LRU or side-table invariants.
package desc
