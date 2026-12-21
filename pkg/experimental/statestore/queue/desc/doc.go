// Package desc implements compact, pointer-free, off-GC-scan queue descriptors
// with dual QueueID and generation-checked QueueHandle addressing, a full
// keyed head-window API, depth-adaptive hot item pages, incremental page
// compaction, and cold-only eviction/rehydration.
//
// # Concurrency Contract and Stripe Addressing
//
// Each Store is owned by a single partition stripe and synchronized externally
// by that stripe's lock. Store methods are not safe for concurrent use without
// external synchronization. Keeping one Store per stripe isolates descriptor
// pages, indices, item pools, and the intrusive LRU per stripe with zero
// cross-stripe lock contention.
//
// Durable QueueID values encode both a 56-bit monotonic sequence number and an
// 8-bit stripe identifier via EncodeQueueID(seq, stripe):
//
//	QueueID = (seq << 8) | uint64(stripe)
//
// Callers map any QueueID to its owning stripe in O(1) via QueueIDStripe(id)
// before acquiring that stripe's lock and calling Store.LookupByID.
//
// # Descriptor Layout (128 Bytes, Zero Go Pointers)
//
// Every field from queue/engine/table.go (pointerState) maps to one of four
// destinations: inline inside the 128-byte Descriptor, interned in scopeTable,
// stored lazily in a pointer-free side table (0 bytes when unused), or omitted
// because it belonged to the retired dual-lane/shallow cold tier.
//
//	pointerState field                 Old bytes  Destination in desc
//	---------------------------------  ---------  ------------------------------------------------------
//	ptr.Scope (ScopePath)              64B        Interned in scopeTable; descriptor scopeHandle (4B)
//	ptr.BucketVer (uint32)             4B         Descriptor bucketVer (4B)
//	ptr.BucketID (uint64)              8B         Descriptor bucketID (8B)
//	ptr.KeyHash (uint64)               8B         Descriptor keyHash (8B)
//	hw (headWindow, incl.              ~224B+     Descriptor inline (24B) + state (1B) + pointer-free
//	  hw.coldFloorMS,                             item pages; coldFloorMS cached in inline[2] while
//	  hw.coldTailMaxAtMS)                         StateColdOnly and in lazy coldMetaSide while hot
//	                                              (default EmptyWatermarkMS; coldTailMaxAtMS dropped)
//	l0Count (int64)                    8B         Descriptor l0Count (4B, checked/saturating)
//	coldCount (int64)                  8B         Descriptor coldCount (4B)
//	coldWheelCount (int64)             8B         Descriptor coldWheelCount (4B)
//	coldWheelMinAtMS (int64)           8B         Descriptor coldWheelMinAtMS (8B; init EmptyWatermarkMS)
//	coldStorageTier (ColdStorageTier)  1B         Dropped (unified cold backing)
//	shallowFIFOBytes (int64)           8B         Dropped (no shallow/deep cold tier split)
//	shallowTombSafeLSN (uint64)        8B         Dropped (no shallow copy LSN tracking)
//	inTransitCount (int64)             8B         Dropped (transient refill state)
//	inProgCount (int64)                8B         Descriptor inProgCount (4B, checked/saturating)
//	provisionalCount (int64)           8B         Descriptor provisionalCount (2B, checked/saturating)
//	provisionalLeaseUntilMS (int64)    8B         Lazy LeaseSide.ProvisionalLeaseUntilMS (0B unused)
//	provLimit (int64)                  8B         Descriptor provLimit (2B)
//	normPoppedMaxAtMS (int64)          8B         Dropped (legacy normal-lane watermark)
//	parked (bool)                      1B         Descriptor flags bit FlagParked (0B extra)
//	wakeAtMS (int64)                   8B         Lazy ParkSide.WakeAtMS (0B unused)
//	lastUnparkedAtMS (int64)           8B         Lazy ParkSide.LastUnparkedAtMS (0B unused)
//	sequential (bool)                  1B         Descriptor flags bit FlagSequential (0B extra)
//	cancelClearedSeq (bool)            1B         Descriptor flags bit FlagCancelClearedSeq (0B extra)
//	coldMetaLoaded (bool)              1B         Descriptor flags bit FlagColdMetaLoaded (0B extra)
//	stateRev (uint64)                  8B         Descriptor stateRev (8B)
//	evictPinCount (int32)              4B         Descriptor evictPinCount (4B, checked/saturating)
//	isReady (bool)                     1B         Descriptor flags bit FlagIsReady (0B extra)
//	lastReadyMinAt (int64)             8B         Descriptor lastReadyMinAt (8B)
//	lastReadyAwaiting (bool)           1B         Descriptor flags bit FlagLastReadyAwaiting (0B extra)
//	lastReadyLeaseUntilMS (int64)      8B         Lazy LeaseSide.LastReadyLeaseUntilMS (0B unused)
//	readyEventSeq (uint64)             8B         Descriptor readyEventSeq (8B, full uint64)
//	lruPrev (*pointerState)            8B (ptr)   Descriptor lruPrev (4B, slot+1 index, pointer-free)
//	lruNext (*pointerState)            8B (ptr)   Descriptor lruNext (4B, slot+1 index, pointer-free)
//	lruLinked (bool)                   1B         Internal flagLRULinked bit in flags (0B extra)
//	lastAccessSeq (uint64)             8B         Dropped (redundant with intrusive LRU)
//	firstRawKeyHash (uint64)           8B         Lazy SketchSide.FirstRawKeyHash (0B unused)
//	firstKeyCount (uint64)             8B         Lazy SketchSide.FirstKeyCount (0B unused)
//	firstKeySample ([]byte)            24B (ptr)  Lazy SketchSide.FirstKeySample [32]byte + Len (0 ptrs)
//	sketch (*bucketStatsSketch)        8B (ptr)   Lazy SketchSide.HeavyKeyHash/Count [4] (0 ptrs)
//	hasExecEMA (bool)                  1B         Lazy TelemetrySide.HasExecEMA (0B unused)
//	emaExecMS (float64)                8B         Lazy TelemetrySide.EMAExecMS (0B unused)
//	ackWinIdx (int64)                  8B         Lazy TelemetrySide.AckWinIdx (0B unused)
//	ackWinCur (uint32)                 4B         Lazy TelemetrySide.AckWinCur (0B unused)
//	ackWinPrev (uint32)                4B         Lazy TelemetrySide.AckWinPrev (0B unused)
//	lastAckMS (int64)                  8B         Lazy TelemetrySide.LastAckMS (0B unused)
//
// Additional Descriptor fields:
//
//	queueID (uint64)                   8B         Durable stripe-tagged queue identity
//	gen (uint32)                       4B         Monotonic 32-bit slot generation (4.29B recycles/slot)
//	flags (uint16)                     2B         14 caller flag bits + 2 internal Store bits
//	state (QueueState)                 1B         Depth-adaptive hot/cold storage state
//	_ (uint8)                          1B         Explicit alignment padding for exact 128-byte size
//
// Total Descriptor size: 7*8 + 24 (inline) + 10*4 + 3*2 + 1 + 1 = 128 bytes
// with zero Go pointers (allocated in runtime noscan spans). All Descriptor
// fields are unexported; callers inspect them via read-only accessors and
// mutate counters, flags, and watermarks through checked Store methods.
//
// # hotEntry to HotItem Field Map (72 Bytes, Zero Go Pointers)
//
// Every field from queue/engine/head_window.go (hotEntry) maps to the exact
// 72-byte pointer-free HotItem struct or its backing payload header:
//
//	hotEntry field                 Old bytes  Destination in desc
//	-----------------------------  ---------  ------------------------------------------------------
//	AtMS (int64)                   8B         HotItem.AtMS (8B)
//	ItemIDHash (queue.ItemKey)     16B        HotItem.ItemKey (16B, full 128-bit key)
//	GroupID ([16]byte)             16B        HotItem.GroupID (16B)
//	EnqueueLSN (uint64)            8B         HotItem.EnqueueSeq (8B)
//	LastMutLSN (uint64)            8B         HotItem.LastMutSeq (8B, full lossless uint64 inline)
//	ArenaHandle (ArenaHandle)      8B         HotItem.PayloadRef (8B tagged union: hot arena handle
//	                                          or immutable coldlog ref)
//	EncodedLen (uint32)            4B         Carried in hot arena packed header / coldlog PayloadRef
//	                                          length bits; not duplicated per HotItem
//	Flags (uint16)                 2B         HotItem.Flags (1B uint8; hot item flags fit in 8 bits)
//	Attempt (uint32)               4B         HotItem.Attempt (1B uint8; retry attempts fit in 0..255)
//	ScavengeCount (uint32)         4B         HotItem.ScavengeCount (1B uint8)
//	ProvisionalExpiries (uint32)   4B         HotItem.ProvisionalExpiries (1B uint8)
//	_ (uint32)                     -          4B explicit alignment padding for exact 72-byte size
//
// Total HotItem size: 4*8 + 16 + 16 + 4*1 + 4 = 72 bytes with zero Go pointers
// and zero external sequence overflow tables.
//
// # Deterministic Ordering and Depth-Adaptive Storage
//
// Hot items are strictly ordered by (AtMS, ItemKey) ascending via HotItemLess,
// matching queue/engine/head_window.go so primary and checkpoint-rebuilt
// replicas pop identical items. Duplicate ItemKeys within a queue are rejected
// with ErrDuplicateItem.
//
// Each queue transitions across five depth-adaptive states:
//   - StateEmpty: 0 hot items, 0 cold items.
//   - StateSingleton: 1 HotItem in a 64-slot pointer-free singleton page
//     (4608 B), with AtMS and a 64-bit key prefix cached in Descriptor.inline
//     and zero byID index overhead.
//   - StateSmall: 2..16 HotItems in a sorted 16-item pointer-free smallChunk
//     (1152 B; 7 chunks per 8064 B page fitting 1 exact 8 KiB Go span). Keyed
//     lookups scan the contiguous chunk in L1 cache with zero byID allocation.
//   - StateDeep: >16 HotItems in doubly-linked 56-item pointer-free deepPages
//     (4032 B each fitting Go's 4 KiB size class, split on out-of-order
//     inserts) paired with a lazy pointer-free open-addressed byID hash table.
//     Demotes back to StateSmall only when HotLen drops to <= 8 (hysteresis
//     preventing 16<->17 churn), releasing the byID index immediately upon
//     demotion.
//   - StateColdOnly: 0 hot items and ColdCount > 0. Descriptor.inline holds
//     ColdMinAtMS (default EmptyWatermarkMS), ColdHeadSeq, and ColdFloorMS
//     (default EmptyWatermarkMS).
//
// # Page Geometry, Idle Reserve, Compaction, and Lifecycle Contracts
//
// Fixed 64-slot pages are used for descriptors (8 KiB), singleton items
// (4.5 KiB), and interned scopes (4.5 KiB); 7-chunk small pages (8 KiB span)
// and 56-item deep pages (4 KiB class) align cleanly with Go's size classes.
// Freed descriptor slots cycle through a per-page FIFO free-slot ring rather
// than hammering slot 0. Every pool retains up to DefaultIdlePageReserve (2)
// empty pages so steady-state create/push/pop/release and state transitions
// allocate 0 bytes after warm-up. Callers call Store.ReclaimIdlePages to
// release idle reserves back to Go's runtime on full drain, and
// Store.CompactPages(maxMoves) to incrementally compact sparse pages onto
// denser or lower-index empty pages after partial drains. Because compaction
// relocates descriptor slots, callers hold durable QueueIDs across compaction
// boundaries and re-resolve ephemeral QueueHandles via LookupByID or
// LookupByPointer.
//
// Store.Release fails closed with ErrQueueNotEmpty when any count or pin is
// non-zero (HotLen, ColdCount, ColdWheelCount, L0Count, InProgCount,
// ProvisionalCount, EvictPinCount). Callers must reconcile external structures
// (parked heap, ready notifications, cold metadata) before calling Release.
// Store.EvictColdOnly unloads an eligible idle unparked StateColdOnly queue
// from DRAM while returning EvictedColdMeta so Store.RestoreColdOnly can
// rehydrate it later with its exact QueueID and watermarks.
package desc
