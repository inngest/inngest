package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// ============================================================================
// Test Helpers: Fake ColdQueueStore & Recording ReadyObserver
// ============================================================================

type fakeColdKey struct {
	vshard coldqueue.VShardID
	ptr    coldqueue.PointerHash
	lane   coldqueue.LaneID
}

type fakeColdBlock struct {
	id         uint32
	epoch      uint64
	vshard     coldqueue.VShardID
	ptr        coldqueue.PointerHash
	lane       coldqueue.LaneID
	blockType  coldqueue.BlockType
	liveItems  int32
	remEntries int32
	minGroupT  int64
	maxGroupT  int64
	freed      bool
}

type fakeColdEntry struct {
	item    coldqueue.ColdItem
	blockID uint32
}

// fakeColdQueueStore is a thread-safe in-memory ColdQueueStore honoring
// QueueCold lockrank so queue/ unit and conformance tests exercise real cold
// spilling, refill, lazy tombstone skipping, O(1) block drops, and checkpoints.
type fakeColdQueueStore struct {
	mu lockrank.Mutex[lockrank.QueueCold]

	nextBlockID uint32
	blocks      map[uint32]*fakeColdBlock
	fifos       map[fakeColdKey][]fakeColdEntry
	future      map[coldqueue.VShardID][]fakeColdEntry
	parked      map[coldqueue.PointerHash]bool
	checkpoints map[coldqueue.VShardID]coldqueue.CheckpointData
	flushedLSN  uint64
	closed      bool

	// Observability counters for tests
	appendCalls      int
	popCalls         int
	putFutureCalls   int
	dropRangeCalls   int
	blocksFreedTotal int64
	maxAppendedLSN   uint64
	durableSnap      *fakeColdDurableSnap
}

type fakeColdDurableSnap struct {
	nextBlockID uint32
	blocks      map[uint32]fakeColdBlock
	fifos       map[fakeColdKey][]fakeColdEntry
	future      map[coldqueue.VShardID][]fakeColdEntry
}

func newFakeColdQueueStore() *fakeColdQueueStore {
	return &fakeColdQueueStore{
		nextBlockID: 1,
		blocks:      make(map[uint32]*fakeColdBlock),
		fifos:       make(map[fakeColdKey][]fakeColdEntry),
		future:      make(map[coldqueue.VShardID][]fakeColdEntry),
		parked:      make(map[coldqueue.PointerHash]bool),
		checkpoints: make(map[coldqueue.VShardID]coldqueue.CheckpointData),
	}
}

func cloneColdItem(ci coldqueue.ColdItem) coldqueue.ColdItem {
	cp := ci
	if len(ci.ItemID) > 0 {
		cp.ItemID = append([]byte(nil), ci.ItemID...)
	}
	if len(ci.ConstraintKeys) > 0 {
		cp.ConstraintKeys = append([]byte(nil), ci.ConstraintKeys...)
	}
	if len(ci.Payload) > 0 {
		cp.Payload = append([]byte(nil), ci.Payload...)
	}
	return cp
}

func (f *fakeColdQueueStore) AppendFIFO(vshard coldqueue.VShardID, ptr coldqueue.PointerHash, lane coldqueue.LaneID, parked bool, items []coldqueue.ColdItem) ([]coldqueue.ColdLocHint, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil, coldqueue.ErrStoreClosed
	}
	f.appendCalls++
	f.parked[ptr] = parked
	if len(items) == 0 {
		return nil, nil
	}
	blkID := f.nextBlockID
	f.nextBlockID++
	blkEpoch := uint64(blkID)
	blk := &fakeColdBlock{
		id:         blkID,
		epoch:      blkEpoch,
		vshard:     vshard,
		ptr:        ptr,
		lane:       lane,
		blockType:  coldqueue.BlockTypeFIFODedicated,
		liveItems:  int32(len(items)),
		remEntries: int32(len(items)),
		minGroupT:  math.MaxInt64,
		maxGroupT:  math.MinInt64,
	}
	f.blocks[blkID] = blk

	k := fakeColdKey{vshard: vshard, ptr: ptr, lane: lane}
	hints := make([]coldqueue.ColdLocHint, len(items))
	for i, ci := range items {
		ts := coldqueue.GroupTimestampMS(ci.GroupID)
		if ts < blk.minGroupT {
			blk.minGroupT = ts
		}
		if ts > blk.maxGroupT {
			blk.maxGroupT = ts
		}
		mutLSN := max(ci.EnqueueLSN, ci.LastMutLSN)
		if mutLSN > f.maxAppendedLSN {
			f.maxAppendedLSN = mutLSN
		}
		f.fifos[k] = append(f.fifos[k], fakeColdEntry{item: cloneColdItem(ci), blockID: blkID})
		hints[i] = coldqueue.ColdLocHint{
			BlockID:    blkID,
			BlockEpoch: blkEpoch,
			SlotOrPage: uint16(i),
			BlockType:  coldqueue.BlockTypeFIFODedicated,
			Valid:      true,
		}
	}
	// Keep FIFO sorted by (AtMS, ItemIDHash) within the lane.
	sort.Slice(f.fifos[k], func(i, j int) bool {
		a, b := f.fifos[k][i].item, f.fifos[k][j].item
		if a.AtMS != b.AtMS {
			return a.AtMS < b.AtMS
		}
		return a.ItemIDHash.Less(b.ItemIDHash)
	})
	return hints, nil
}

func (f *fakeColdQueueStore) PopFIFO(_ context.Context, vshard coldqueue.VShardID, ptr coldqueue.PointerHash, lane coldqueue.LaneID, maxItems int, _ int64, isCanceled coldqueue.ItemTombstoneCheck, dst *[]coldqueue.ColdItem) (coldqueue.PopStats, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return coldqueue.PopStats{}, coldqueue.ErrStoreClosed
	}
	f.popCalls++
	k := fakeColdKey{vshard: vshard, ptr: ptr, lane: lane}
	list := f.fifos[k]
	var stats coldqueue.PopStats
	consumed := 0
	for consumed < len(list) && stats.ItemsPopped < maxItems {
		ent := list[consumed]
		consumed++
		blk := f.blocks[ent.blockID]
		if blk != nil && blk.freed {
			stats.ItemsSkipped++
			continue
		}
		if isCanceled != nil && isCanceled(&ent.item) {
			stats.ItemsSkipped++
			stats.SkippedKeys = append(stats.SkippedKeys, coldqueue.ColdIndexKey{
				ItemIDHash:  ent.item.ItemIDHash,
				GroupID:     ent.item.GroupID,
				PointerHash: ent.item.PointerHash,
				EnqueueLSN:  ent.item.EnqueueLSN,
				LastMutLSN:  max(ent.item.EnqueueLSN, ent.item.LastMutLSN),
			})
			if blk != nil {
				blk.remEntries--
				if blk.liveItems > 0 {
					blk.liveItems--
				}
				if (blk.liveItems == 0 || blk.remEntries <= 0) && !blk.freed {
					blk.liveItems = 0
					blk.freed = true
					stats.BlocksFreed++
					f.blocksFreedTotal++
				}
			}
			continue
		}
		*dst = append(*dst, cloneColdItem(ent.item))
		stats.ItemsPopped++
		stats.BytesRead += int64(len(ent.item.Payload) + len(ent.item.ItemID))
		if blk != nil {
			blk.remEntries--
			if blk.liveItems > 0 {
				blk.liveItems--
			}
			if (blk.liveItems == 0 || blk.remEntries <= 0) && !blk.freed {
				blk.liveItems = 0
				blk.freed = true
				stats.BlocksFreed++
				f.blocksFreedTotal++
			}
		}
	}
	list = list[consumed:]
	if len(list) == 0 {
		delete(f.fifos, k)
		stats.NewWatermarkMS = coldqueue.EmptyWatermarkMS
		stats.ColdEmpty = true
	} else {
		f.fifos[k] = list
		stats.NewWatermarkMS = list[0].item.AtMS
	}
	return stats, nil
}

func (f *fakeColdQueueStore) DropPointerFIFO(vshard coldqueue.VShardID, ptr coldqueue.PointerHash, upToLSN uint64) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	freed := 0
	for _, lane := range []coldqueue.LaneID{coldqueue.LanePriority, coldqueue.LaneNormal} {
		k := fakeColdKey{vshard: vshard, ptr: ptr, lane: lane}
		list := f.fifos[k]
		kept := list[:0]
		for _, ent := range list {
			if ent.item.EnqueueLSN <= upToLSN {
				// Items may already have had liveItems decremented by Cancel/Mutate;
				// decrement only remEntries so shared blocks are never double-decremented
				// and free once all their entries are removed.
				if blk := f.blocks[ent.blockID]; blk != nil && !blk.freed {
					blk.remEntries--
					if blk.remEntries <= 0 {
						blk.liveItems = 0
						blk.freed = true
						freed++
						f.blocksFreedTotal++
					}
				}
			} else {
				kept = append(kept, ent)
			}
		}
		if len(kept) == 0 {
			delete(f.fifos, k)
		} else {
			f.fifos[k] = kept
		}
	}
	// Also drop matching future items for this pointer without double-decrementing
	// shared wheel blocks that still contain other pointers' items.
	fut := f.future[vshard]
	keptF := fut[:0]
	for _, ent := range fut {
		if ent.item.PointerHash == ptr && ent.item.EnqueueLSN <= upToLSN {
			if blk := f.blocks[ent.blockID]; blk != nil && !blk.freed {
				blk.remEntries--
				if blk.remEntries <= 0 {
					blk.liveItems = 0
					blk.freed = true
					freed++
					f.blocksFreedTotal++
				}
			}
		} else {
			keptF = append(keptF, ent)
		}
	}
	f.future[vshard] = keptF
	return freed, nil
}

func (f *fakeColdQueueStore) DropBlocksInGroupTSRange(vshard coldqueue.VShardID, ptr coldqueue.PointerHash, startMS, endMS int64, _ uint64) (int, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dropRangeCalls++
	freed := 0
	var dropped int64
	for _, blk := range f.blocks {
		if blk.freed || blk.vshard != vshard || blk.ptr != ptr {
			continue
		}
		if blk.minGroupT >= startMS && blk.maxGroupT <= endMS {
			blk.freed = true
			dropped += int64(blk.liveItems)
			blk.liveItems = 0
			freed++
			f.blocksFreedTotal++
		}
	}
	if freed > 0 {
		for _, lane := range []coldqueue.LaneID{coldqueue.LanePriority, coldqueue.LaneNormal} {
			k := fakeColdKey{vshard: vshard, ptr: ptr, lane: lane}
			list := f.fifos[k]
			kept := list[:0]
			for _, ent := range list {
				if blk := f.blocks[ent.blockID]; blk != nil && blk.freed {
					continue
				}
				kept = append(kept, ent)
			}
			if len(kept) == 0 {
				delete(f.fifos, k)
			} else {
				f.fifos[k] = kept
			}
		}
	}
	return freed, dropped, nil
}

func (f *fakeColdQueueStore) SetPointerParked(_ coldqueue.VShardID, ptr coldqueue.PointerHash, parked bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.parked[ptr] = parked
}

func (f *fakeColdQueueStore) ColdWatermarkMS(vshard coldqueue.VShardID, ptr coldqueue.PointerHash, lane coldqueue.LaneID) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := fakeColdKey{vshard: vshard, ptr: ptr, lane: lane}
	list := f.fifos[k]
	for _, ent := range list {
		if blk := f.blocks[ent.blockID]; blk != nil && blk.freed {
			continue
		}
		return ent.item.AtMS
	}
	return coldqueue.EmptyWatermarkMS
}

func (f *fakeColdQueueStore) PutFuture(vshard coldqueue.VShardID, items []coldqueue.ColdItem) ([]coldqueue.ColdLocHint, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil, coldqueue.ErrStoreClosed
	}
	f.putFutureCalls++
	if len(items) == 0 {
		return nil, nil
	}
	blkID := f.nextBlockID
	f.nextBlockID++
	blkEpoch := uint64(blkID)
	blk := &fakeColdBlock{
		id:         blkID,
		epoch:      blkEpoch,
		vshard:     vshard,
		blockType:  coldqueue.BlockTypeWheelBucket,
		liveItems:  int32(len(items)),
		remEntries: int32(len(items)),
		minGroupT:  math.MaxInt64,
		maxGroupT:  math.MinInt64,
	}
	f.blocks[blkID] = blk

	hints := make([]coldqueue.ColdLocHint, len(items))
	for i, ci := range items {
		ts := coldqueue.GroupTimestampMS(ci.GroupID)
		if ts < blk.minGroupT {
			blk.minGroupT = ts
		}
		if ts > blk.maxGroupT {
			blk.maxGroupT = ts
		}
		mutLSN := max(ci.EnqueueLSN, ci.LastMutLSN)
		if mutLSN > f.maxAppendedLSN {
			f.maxAppendedLSN = mutLSN
		}
		f.future[vshard] = append(f.future[vshard], fakeColdEntry{item: cloneColdItem(ci), blockID: blkID})
		hints[i] = coldqueue.ColdLocHint{
			BlockID:    blkID,
			BlockEpoch: blkEpoch,
			SlotOrPage: uint16(i),
			BlockType:  coldqueue.BlockTypeWheelBucket,
			Valid:      true,
		}
	}
	return hints, nil
}

func (f *fakeColdQueueStore) AdvanceWheel(ctx context.Context, vshard coldqueue.VShardID, nowMS int64, budget coldqueue.CascadeBudget, isCanceled coldqueue.ItemTombstoneCheck, onDue func(batch []coldqueue.ColdItem, stormMode bool) error) (int, int, error) {
	st, err := f.AdvanceWheelWithStats(ctx, vshard, nowMS, budget, isCanceled, onDue)
	return st.Promoted, st.Skipped, err
}

func (f *fakeColdQueueStore) AdvanceWheelWithStats(_ context.Context, vshard coldqueue.VShardID, nowMS int64, budget coldqueue.CascadeBudget, isCanceled coldqueue.ItemTombstoneCheck, onDue func(batch []coldqueue.ColdItem, stormMode bool) error) (coldqueue.AdvanceWheelStats, error) {
	f.mu.Lock()
	deadline := budget.PromoteDeadlineMS
	if deadline <= 0 {
		deadline = nowMS
	}
	maxItems := budget.MaxItems
	if maxItems <= 0 {
		maxItems = math.MaxInt
	}
	list := f.future[vshard]
	var due []coldqueue.ColdItem
	kept := make([]fakeColdEntry, 0, len(list))
	stats := coldqueue.AdvanceWheelStats{
		SkippedByPtr: make(map[coldqueue.PointerHash]int64),
	}
	for _, ent := range list {
		blk := f.blocks[ent.blockID]
		if blk != nil && blk.freed {
			stats.Skipped++
			stats.SkippedByPtr[ent.item.PointerHash]++
			stats.SkippedKeys = append(stats.SkippedKeys, coldqueue.ColdIndexKey{
				ItemIDHash:  ent.item.ItemIDHash,
				GroupID:     ent.item.GroupID,
				PointerHash: ent.item.PointerHash,
				EnqueueLSN:  ent.item.EnqueueLSN,
				LastMutLSN:  max(ent.item.EnqueueLSN, ent.item.LastMutLSN),
			})
			continue
		}
		if ent.item.AtMS <= deadline && len(due) < maxItems {
			if isCanceled != nil && isCanceled(&ent.item) {
				stats.Skipped++
				stats.SkippedByPtr[ent.item.PointerHash]++
				stats.SkippedKeys = append(stats.SkippedKeys, coldqueue.ColdIndexKey{
					ItemIDHash:  ent.item.ItemIDHash,
					GroupID:     ent.item.GroupID,
					PointerHash: ent.item.PointerHash,
					EnqueueLSN:  ent.item.EnqueueLSN,
					LastMutLSN:  max(ent.item.EnqueueLSN, ent.item.LastMutLSN),
				})
				if blk != nil {
					blk.remEntries--
					if blk.liveItems > 0 {
						blk.liveItems--
					}
					if (blk.liveItems == 0 || blk.remEntries <= 0) && !blk.freed {
						blk.liveItems = 0
						blk.freed = true
						f.blocksFreedTotal++
					}
				}
				continue
			}
			due = append(due, cloneColdItem(ent.item))
			if blk != nil {
				blk.remEntries--
				if blk.liveItems > 0 {
					blk.liveItems--
				}
				if (blk.liveItems == 0 || blk.remEntries <= 0) && !blk.freed {
					blk.liveItems = 0
					blk.freed = true
					f.blocksFreedTotal++
				}
			}
		} else {
			kept = append(kept, ent)
		}
	}
	f.future[vshard] = kept
	f.mu.Unlock()

	if len(due) > 0 && onDue != nil {
		if err := onDue(due, false); err != nil {
			return stats, err
		}
	}
	stats.Promoted = len(due)
	return stats, nil
}

func (f *fakeColdQueueStore) PeekWheel(_ context.Context, vshard coldqueue.VShardID, ptr coldqueue.PointerHash, fromMS, untilMS int64, maxItems int, isCanceled func(item coldqueue.ColdItem) bool) ([]coldqueue.ColdItem, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []coldqueue.ColdItem
	for _, ent := range f.future[vshard] {
		if ent.item.PointerHash != ptr {
			continue
		}
		if blk := f.blocks[ent.blockID]; blk != nil && blk.freed {
			continue
		}
		if fromMS != 0 && ent.item.AtMS < fromMS {
			continue
		}
		if untilMS != 0 && ent.item.AtMS > untilMS {
			continue
		}
		if isCanceled != nil && isCanceled(ent.item) {
			continue
		}
		out = append(out, cloneColdItem(ent.item))
		if maxItems > 0 && len(out) >= maxItems {
			break
		}
	}
	return out, nil
}

func (f *fakeColdQueueStore) TrimDeadHead(_ context.Context, vshard coldqueue.VShardID, ptr coldqueue.PointerHash, lane coldqueue.LaneID, maxItems int, isDead coldqueue.ItemTombstoneCheck) (coldqueue.TrimStats, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := fakeColdKey{vshard: vshard, ptr: ptr, lane: lane}
	list := f.fifos[k]
	var stats coldqueue.TrimStats
	consumed := 0
	for consumed < len(list) && (maxItems <= 0 || stats.ItemsTrimmed < maxItems) {
		ent := list[consumed]
		blk := f.blocks[ent.blockID]
		if blk != nil && blk.freed {
			consumed++
			continue
		}
		if isDead == nil || !isDead(&ent.item) {
			break
		}
		consumed++
		stats.ItemsTrimmed++
		stats.TrimmedKeys = append(stats.TrimmedKeys, coldqueue.ColdIndexKey{
			ItemIDHash:  ent.item.ItemIDHash,
			GroupID:     ent.item.GroupID,
			PointerHash: ent.item.PointerHash,
			EnqueueLSN:  ent.item.EnqueueLSN,
			LastMutLSN:  max(ent.item.EnqueueLSN, ent.item.LastMutLSN),
		})
		if blk != nil {
			blk.remEntries--
			if blk.liveItems > 0 {
				blk.liveItems--
			}
			if (blk.liveItems == 0 || blk.remEntries <= 0) && !blk.freed {
				blk.liveItems = 0
				blk.freed = true
				f.blocksFreedTotal++
				stats.BlocksFreed++
			}
		}
	}
	list = list[consumed:]
	if len(list) == 0 {
		delete(f.fifos, k)
		stats.NewWatermarkMS = coldqueue.EmptyWatermarkMS
		stats.ColdEmpty = true
	} else {
		f.fifos[k] = list
		minAt := list[0].item.AtMS
		for _, ent := range list[1:] {
			if ent.item.AtMS < minAt {
				minAt = ent.item.AtMS
			}
		}
		stats.NewWatermarkMS = minAt
	}
	return stats, nil
}

func (f *fakeColdQueueStore) TrimDeadWheel(_ context.Context, vshard coldqueue.VShardID, maxBucketTimeSec int64, budget coldqueue.CascadeBudget, isDead coldqueue.ItemTombstoneCheck) (coldqueue.TrimWheelStats, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	stats := coldqueue.TrimWheelStats{
		TrimmedByPtr: make(map[coldqueue.PointerHash]int64),
	}
	maxItems := budget.MaxItems
	if maxItems <= 0 {
		maxItems = math.MaxInt
	}
	maxAtMS := (maxBucketTimeSec + 1) * 1000
	list := f.future[vshard]
	kept := make([]fakeColdEntry, 0, len(list))
	for _, ent := range list {
		blk := f.blocks[ent.blockID]
		if blk != nil && blk.freed {
			continue
		}
		if stats.ItemsTrimmed < maxItems && ent.item.AtMS <= maxAtMS && isDead != nil && isDead(&ent.item) {
			stats.ItemsTrimmed++
			stats.TrimmedByPtr[ent.item.PointerHash]++
			stats.TrimmedKeys = append(stats.TrimmedKeys, coldqueue.ColdIndexKey{
				ItemIDHash:  ent.item.ItemIDHash,
				GroupID:     ent.item.GroupID,
				PointerHash: ent.item.PointerHash,
				EnqueueLSN:  ent.item.EnqueueLSN,
				LastMutLSN:  max(ent.item.EnqueueLSN, ent.item.LastMutLSN),
			})
			if blk != nil {
				blk.remEntries--
				if blk.liveItems > 0 {
					blk.liveItems--
				}
				if (blk.liveItems == 0 || blk.remEntries <= 0) && !blk.freed {
					blk.liveItems = 0
					blk.freed = true
					f.blocksFreedTotal++
					stats.BlocksFreed++
				}
			}
			continue
		}
		kept = append(kept, ent)
	}
	f.future[vshard] = kept
	return stats, nil
}

func (f *fakeColdQueueStore) DefragStepItems(_ context.Context, _ coldqueue.DefragOptions, isDead coldqueue.ItemTombstoneCheck) (coldqueue.DefragStats, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	stats := coldqueue.DefragStats{
		DroppedFIFOByPtr:  make(map[coldqueue.PointerHash]int64),
		DroppedWheelByPtr: make(map[coldqueue.PointerHash]int64),
	}
	if isDead == nil {
		return stats, nil
	}
	for k, list := range f.fifos {
		kept := list[:0]
		for _, ent := range list {
			blk := f.blocks[ent.blockID]
			if blk != nil && blk.freed {
				continue
			}
			if isDead(&ent.item) {
				stats.DroppedFIFOByPtr[ent.item.PointerHash]++
				stats.DroppedKeys = append(stats.DroppedKeys, coldqueue.ColdIndexKey{
					ItemIDHash:  ent.item.ItemIDHash,
					GroupID:     ent.item.GroupID,
					PointerHash: ent.item.PointerHash,
					EnqueueLSN:  ent.item.EnqueueLSN,
					LastMutLSN:  max(ent.item.EnqueueLSN, ent.item.LastMutLSN),
				})
				if blk != nil {
					blk.remEntries--
					if blk.liveItems > 0 {
						blk.liveItems--
					}
					if (blk.liveItems == 0 || blk.remEntries <= 0) && !blk.freed {
						blk.liveItems = 0
						blk.freed = true
						f.blocksFreedTotal++
						stats.BlocksReclaimed++
					}
				}
				continue
			}
			kept = append(kept, ent)
		}
		if len(kept) == 0 {
			delete(f.fifos, k)
		} else {
			f.fifos[k] = kept
		}
	}
	for vs, list := range f.future {
		kept := list[:0]
		for _, ent := range list {
			blk := f.blocks[ent.blockID]
			if blk != nil && blk.freed {
				continue
			}
			if isDead(&ent.item) {
				stats.DroppedWheelByPtr[ent.item.PointerHash]++
				stats.DroppedKeys = append(stats.DroppedKeys, coldqueue.ColdIndexKey{
					ItemIDHash:  ent.item.ItemIDHash,
					GroupID:     ent.item.GroupID,
					PointerHash: ent.item.PointerHash,
					EnqueueLSN:  ent.item.EnqueueLSN,
					LastMutLSN:  max(ent.item.EnqueueLSN, ent.item.LastMutLSN),
				})
				if blk != nil {
					blk.remEntries--
					if blk.liveItems > 0 {
						blk.liveItems--
					}
					if (blk.liveItems == 0 || blk.remEntries <= 0) && !blk.freed {
						blk.liveItems = 0
						blk.freed = true
						f.blocksFreedTotal++
						stats.BlocksReclaimed++
					}
				}
				continue
			}
			kept = append(kept, ent)
		}
		f.future[vs] = kept
	}
	return stats, nil
}

func (f *fakeColdQueueStore) MinLiveSegmentLSN(vshard coldqueue.VShardID) uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	var minLSN uint64
	consider := func(lsn uint64) {
		if lsn > 0 && (minLSN == 0 || lsn < minLSN) {
			minLSN = lsn
		}
	}
	for k, list := range f.fifos {
		if k.vshard != vshard {
			continue
		}
		for _, ent := range list {
			if blk := f.blocks[ent.blockID]; blk != nil && blk.freed {
				continue
			}
			consider(ent.item.EnqueueLSN)
		}
	}
	for _, ent := range f.future[vshard] {
		if blk := f.blocks[ent.blockID]; blk != nil && blk.freed {
			continue
		}
		consider(ent.item.EnqueueLSN)
	}
	return minLSN
}

func (f *fakeColdQueueStore) FIFOPointerSummaries(vshard coldqueue.VShardID) []coldqueue.FIFOPointerSummary {
	f.mu.Lock()
	defer f.mu.Unlock()
	byPtr := make(map[coldqueue.PointerHash]*coldqueue.FIFOPointerSummary)
	for k, list := range f.fifos {
		if k.vshard != vshard || len(list) == 0 {
			continue
		}
		for _, ent := range list {
			if blk := f.blocks[ent.blockID]; blk != nil && blk.freed {
				continue
			}
			s := byPtr[k.ptr]
			if s == nil {
				s = &coldqueue.FIFOPointerSummary{
					PointerHash:       k.ptr,
					MinAtMS:           coldqueue.EmptyWatermarkMS,
					LaneNormalMaxAtMS: math.MinInt64,
				}
				byPtr[k.ptr] = s
			}
			s.UnconsumedCount++
			if ent.item.AtMS < s.MinAtMS {
				s.MinAtMS = ent.item.AtMS
			}
			if k.lane == coldqueue.LaneNormal && ent.item.AtMS > s.LaneNormalMaxAtMS {
				s.LaneNormalMaxAtMS = ent.item.AtMS
			}
		}
	}
	out := make([]coldqueue.FIFOPointerSummary, 0, len(byPtr))
	for _, s := range byPtr {
		out = append(out, *s)
	}
	return out
}

func (f *fakeColdQueueStore) MinUnflushedLSN(_ coldqueue.VShardID) uint64 { return 0 }
func (f *fakeColdQueueStore) MaxPersistedLSN() uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.flushedLSN
}
func (f *fakeColdQueueStore) FlushUpTo(_ context.Context, _ coldqueue.VShardID, targetLSN uint64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if targetLSN > f.flushedLSN {
		f.flushedLSN = targetLSN
	}
	return nil
}

// CutCheckpoint copies the cold state at the cut.  Write makes that copy the
// durable state, so a pop after the cut does not change the checkpoint.
func (f *fakeColdQueueStore) CutCheckpoint(vshard coldqueue.VShardID, ckpt coldqueue.CheckpointData) (coldqueue.CheckpointWriter, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := ckpt
	cp.Payload = append([]byte(nil), ckpt.Payload...)
	snap := f.durableSnapLocked()
	return ckptWriter{
		write: func(ctx context.Context) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			f.durableSnap = snap
			return nil
		},
		commit: func() error {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.checkpoints[vshard] = cp
			f.flushedLSN = max(f.flushedLSN, cp.CheckpointLSN)
			return nil
		},
	}, nil
}

func (f *fakeColdQueueStore) durableSnapLocked() *fakeColdDurableSnap {
	// Snapshot durable cold state (models write-once 4 MiB blocks + 0x13 PopOffsets on NVMe).
	snap := &fakeColdDurableSnap{
		nextBlockID: f.nextBlockID,
		blocks:      make(map[uint32]fakeColdBlock, len(f.blocks)),
		fifos:       make(map[fakeColdKey][]fakeColdEntry, len(f.fifos)),
		future:      make(map[coldqueue.VShardID][]fakeColdEntry, len(f.future)),
	}
	for id, blk := range f.blocks {
		snap.blocks[id] = *blk
	}
	for k, list := range f.fifos {
		copied := make([]fakeColdEntry, len(list))
		for i, ent := range list {
			copied[i] = fakeColdEntry{item: cloneColdItem(ent.item), blockID: ent.blockID}
		}
		snap.fifos[k] = copied
	}
	for vs, list := range f.future {
		copied := make([]fakeColdEntry, len(list))
		for i, ent := range list {
			copied[i] = fakeColdEntry{item: cloneColdItem(ent.item), blockID: ent.blockID}
		}
		snap.future[vs] = copied
	}
	return snap
}

// ckptWriter is a coldqueue.CheckpointWriter for test stores.  a nil recycle
// does nothing.
type ckptWriter struct {
	write   func(ctx context.Context) error
	commit  func() error
	recycle func()
}

func (w ckptWriter) Write(ctx context.Context) error { return w.write(ctx) }
func (w ckptWriter) Commit() error                   { return w.commit() }
func (w ckptWriter) Recycle() {
	if w.recycle != nil {
		w.recycle()
	}
}

// writeColdCheckpoint cuts, writes, commits and recycles a checkpoint in one
// call.
func writeColdCheckpoint(ctx context.Context, store coldqueue.ColdQueueStore, vshard coldqueue.VShardID, ckpt coldqueue.CheckpointData) error {
	w, err := store.CutCheckpoint(vshard, ckpt)
	if err != nil {
		return err
	}
	if err := w.Write(ctx); err != nil {
		return err
	}
	if err := w.Commit(); err != nil && !errors.Is(err, coldqueue.ErrCheckpointSuperseded) {
		return err
	}
	w.Recycle()
	return nil
}

func (f *fakeColdQueueStore) LatestCheckpoint(vshard coldqueue.VShardID) (coldqueue.CheckpointData, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp, ok := f.checkpoints[vshard]
	return cp, ok
}
func (f *fakeColdQueueStore) DefragStep(_ context.Context, _ int64, _ coldqueue.ItemTombstoneCheck) (int, error) {
	return 0, nil
}
func (f *fakeColdQueueStore) Recover(_ context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.durableSnap == nil {
		return nil
	}
	f.nextBlockID = f.durableSnap.nextBlockID
	f.blocks = make(map[uint32]*fakeColdBlock, len(f.durableSnap.blocks))
	for id, blk := range f.durableSnap.blocks {
		cp := blk
		f.blocks[id] = &cp
	}
	f.fifos = make(map[fakeColdKey][]fakeColdEntry, len(f.durableSnap.fifos))
	for k, list := range f.durableSnap.fifos {
		copied := make([]fakeColdEntry, len(list))
		for i, ent := range list {
			copied[i] = fakeColdEntry{item: cloneColdItem(ent.item), blockID: ent.blockID}
		}
		f.fifos[k] = copied
	}
	f.future = make(map[coldqueue.VShardID][]fakeColdEntry, len(f.durableSnap.future))
	for vs, list := range f.durableSnap.future {
		copied := make([]fakeColdEntry, len(list))
		for i, ent := range list {
			copied[i] = fakeColdEntry{item: cloneColdItem(ent.item), blockID: ent.blockID}
		}
		f.future[vs] = copied
	}
	return nil
}
func (f *fakeColdQueueStore) SnapshotEngineTag() string          { return coldqueue.SnapshotEngineTagODirect }
func (f *fakeColdQueueStore) NeedsCatchup() bool                 { return false }
func (f *fakeColdQueueStore) HasInstallMarker() bool             { return false }
func (f *fakeColdQueueStore) HasInstallMarkerErr() (bool, error) { return false, nil }
func (f *fakeColdQueueStore) WriteInstallMarker() error          { return nil }
func (f *fakeColdQueueStore) PinSnapshotWithHandle(minSnapLSN uint64) (uint64, uint64, []coldqueue.SnapshotFile, func(), error) {
	return 1, minSnapLSN, nil, func() {}, nil
}
func (f *fakeColdQueueStore) ReadSnapshotChunkForPin(_ uint64, _ string, _ int64, _ []byte) (int, error) {
	return 0, nil
}
func (f *fakeColdQueueStore) WipeForInstall() error                                { return nil }
func (f *fakeColdQueueStore) WriteSnapshotChunk(_ string, _ int64, _ []byte) error { return nil }
func (f *fakeColdQueueStore) FinalizeSnapshotFile(_ string, _ uint32) error        { return nil }
func (f *fakeColdQueueStore) ResetFromSnapshot(_ context.Context) error            { return nil }
func (f *fakeColdQueueStore) AbortSnapshotInstall() error                          { return nil }
func (f *fakeColdQueueStore) HasPendingBlockWork() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return false
	}
	for _, blk := range f.blocks {
		if !blk.freed {
			return true
		}
	}
	return false
}
func (f *fakeColdQueueStore) Stats() coldqueue.StoreStats {
	f.mu.Lock()
	defer f.mu.Unlock()
	var st coldqueue.StoreStats
	for _, blk := range f.blocks {
		if blk.freed {
			continue
		}
		st.LiveBlocks++
		st.LiveItems += int64(blk.liveItems)
		switch blk.blockType {
		case coldqueue.BlockTypeFIFODedicated:
			st.DedicatedBlocks++
		case coldqueue.BlockTypeWheelBucket:
			st.WheelBlocks++
		}
	}
	st.BlocksFreed = f.blocksFreedTotal
	return st
}
func (f *fakeColdQueueStore) ReadItemAt(_ context.Context, vshard coldqueue.VShardID, ptr coldqueue.PointerHash, itemIDHash queue.ItemKey, enqueueLSN uint64, _ uint64, _ int64, hint coldqueue.ColdLocHint) (coldqueue.ColdItem, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return coldqueue.ColdItem{}, false, coldqueue.ErrStoreClosed
	}
	if hint.Valid {
		if blk := f.blocks[hint.BlockID]; blk == nil || blk.freed || blk.epoch != hint.BlockEpoch {
			return coldqueue.ColdItem{}, false, nil
		}
	}
	for _, lane := range []coldqueue.LaneID{coldqueue.LanePriority, coldqueue.LaneNormal} {
		k := fakeColdKey{vshard: vshard, ptr: ptr, lane: lane}
		for _, ent := range f.fifos[k] {
			if blk := f.blocks[ent.blockID]; blk != nil && blk.freed {
				continue
			}
			if hint.Valid && ent.blockID != hint.BlockID {
				continue
			}
			if ent.item.ItemIDHash == itemIDHash && (enqueueLSN == 0 || ent.item.EnqueueLSN == enqueueLSN) {
				return cloneColdItem(ent.item), true, nil
			}
		}
	}
	for _, ent := range f.future[vshard] {
		if blk := f.blocks[ent.blockID]; blk != nil && blk.freed {
			continue
		}
		if hint.Valid && ent.blockID != hint.BlockID {
			continue
		}
		if ent.item.PointerHash == ptr && ent.item.ItemIDHash == itemIDHash && (enqueueLSN == 0 || ent.item.EnqueueLSN == enqueueLSN) {
			return cloneColdItem(ent.item), true, nil
		}
	}
	return coldqueue.ColdItem{}, false, nil
}

func (f *fakeColdQueueStore) PeekFIFO(_ context.Context, vshard coldqueue.VShardID, ptr coldqueue.PointerHash, lane coldqueue.LaneID,
	fromMS, untilMS int64, maxItems int, isCanceled func(item coldqueue.ColdItem) bool) ([]coldqueue.ColdItem, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil, coldqueue.ErrStoreClosed
	}
	if maxItems <= 0 {
		return nil, nil
	}
	k := fakeColdKey{vshard: vshard, ptr: ptr, lane: lane}
	list := f.fifos[k]
	var out []coldqueue.ColdItem
	for _, ent := range list {
		if len(out) >= maxItems {
			break
		}
		if blk := f.blocks[ent.blockID]; blk != nil && blk.freed {
			continue
		}
		if isCanceled != nil && isCanceled(ent.item) {
			continue
		}
		if fromMS != 0 && ent.item.AtMS < fromMS {
			continue
		}
		if untilMS != 0 && ent.item.AtMS > untilMS {
			continue
		}
		out = append(out, cloneColdItem(ent.item))
	}
	return out, nil
}

func (f *fakeColdQueueStore) EstimatePositionFIFO(_ context.Context, vshard coldqueue.VShardID, ptr coldqueue.PointerHash,
	itemIDHash queue.ItemKey, enqueueLSN uint64, _ coldqueue.ColdLocHint, isCanceled func(item coldqueue.ColdItem) bool) (int64, bool, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return 0, false, false, coldqueue.ErrStoreClosed
	}
	var ahead int64
	for _, lane := range []coldqueue.LaneID{coldqueue.LanePriority, coldqueue.LaneNormal} {
		k := fakeColdKey{vshard: vshard, ptr: ptr, lane: lane}
		for _, ent := range f.fifos[k] {
			if blk := f.blocks[ent.blockID]; blk != nil && blk.freed {
				continue
			}
			if ent.item.ItemIDHash == itemIDHash && (enqueueLSN == 0 || ent.item.EnqueueLSN == enqueueLSN) {
				return ahead, true, true, nil
			}
			if isCanceled != nil && isCanceled(ent.item) {
				continue
			}
			ahead++
		}
	}
	return 0, false, false, nil
}

func (f *fakeColdQueueStore) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

// recordingObserver captures ReadyObserver callbacks for assertions.
type recordingObserver struct {
	mu     sync.Mutex
	events []queue.ReadyEvent
}

func (o *recordingObserver) OnPointerReady(ptr queue.PointerKey, minAtMS int64, count int64) {
	o.mu.Lock()
	o.events = append(o.events, queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: ptr, MinAtMS: minAtMS, Count: count})
	o.mu.Unlock()
}

func (o *recordingObserver) OnPointerEmpty(ptr queue.PointerKey) {
	o.mu.Lock()
	o.events = append(o.events, queue.ReadyEvent{Kind: queue.ReadyEventEmpty, Pointer: ptr})
	o.mu.Unlock()
}

func (o *recordingObserver) OnPointerParked(ptr queue.PointerKey, wakeAtMS int64) {
	o.mu.Lock()
	o.events = append(o.events, queue.ReadyEvent{Kind: queue.ReadyEventParked, Pointer: ptr, WakeAtMS: wakeAtMS})
	o.mu.Unlock()
}

func (o *recordingObserver) OnReadyEvent(ev queue.ReadyEvent) {
	o.mu.Lock()
	o.events = append(o.events, ev)
	o.mu.Unlock()
}

func (o *recordingObserver) Drain() []queue.ReadyEvent {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := append([]queue.ReadyEvent(nil), o.events...)
	o.events = o.events[:0]
	return out
}

func makeGroupIDWithTS(tsMS int64, seq uint64) [16]byte {
	var id [16]byte
	u := uint64(tsMS)
	id[0] = byte(u >> 40)
	id[1] = byte(u >> 32)
	id[2] = byte(u >> 24)
	id[3] = byte(u >> 16)
	id[4] = byte(u >> 8)
	id[5] = byte(u)
	binary.BigEndian.PutUint64(id[8:16], seq)
	return id
}

func makeScope(acct, env, app, group byte) queue.ScopePath {
	var s queue.ScopePath
	s.L1[0] = acct
	s.L2[0] = env
	s.L3[0] = app
	s.L4[0] = group
	return s
}

func makePtr(group byte, bucketID uint64, keyHash uint64) queue.PointerKey {
	return queue.PointerKey{
		Scope:     makeScope(1, 1, 1, group),
		BucketVer: 1,
		BucketID:  bucketID,
		KeyHash:   keyHash,
	}
}

func newTestTable(t *testing.T, opts ...func(*TableOptions)) (*Table, *LocalLog, *sim.SimClock, *fakeColdQueueStore, *recordingObserver) {
	t.Helper()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	log := NewLocalLog()
	cold := newFakeColdQueueStore()
	obs := &recordingObserver{}

	o := TableOptions{
		VShard:       1,
		Log:          log,
		Clock:        clk,
		Cold:         cold,
		Observer:     obs,
		PoisonOnFree: true,
	}
	for _, fn := range opts {
		fn(&o)
	}
	tbl, err := NewTable(o)
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	log.BindTable(tbl)
	t.Cleanup(func() {
		_ = tbl.Close()
		_ = cold.Close()
	})
	return tbl, log, clk, cold, obs
}

// ============================================================================
// Unit Tests
// ============================================================================

func TestPointerKeyHashingZeroAlloc(t *testing.T) {
	p := makePtr(7, 42, 0xCAFEBABE)
	h1 := p.RouteHash()
	h2 := p.RouteHash()
	if h1 != h2 {
		t.Fatalf("RouteHash not deterministic: %x != %x", h1, h2)
	}
	if p.Slot() != uint16(h1&(queue.SlotCount-1)) {
		t.Fatalf("Slot mismatch")
	}
	ph1 := p.PointerHash()
	ph2 := p.PointerHash()
	if ph1 != ph2 || ph1.IsZero() {
		t.Fatalf("PointerHash not deterministic or zero: %s != %s", ph1, ph2)
	}
	if p.StripeIndex() != uint8((h1>>32)&255) {
		t.Fatalf("StripeIndex mismatch")
	}
	allocs := testing.AllocsPerRun(100, func() {
		_ = p.RouteHash()
		_ = p.PointerHash()
		_ = p.Slot()
		_ = p.StripeIndex()
	})
	if allocs != 0 {
		t.Fatalf("expected 0 allocs for PointerKey hash/slot/stripe, got %v", allocs)
	}
}

func TestArenaOffHeapAndPoisonOnFree(t *testing.T) {
	a := NewArena(0, true)
	defer func() { _ = a.Close() }()

	// Exercise all 4 size classes + jumbo.
	sizes := []int{64, 5000, 20000, 100000, 300000}
	handles := make([]ArenaHandle, len(sizes))
	views := make([][]byte, len(sizes))

	for i, sz := range sizes {
		h, buf, err := a.Alloc(sz)
		if err != nil {
			t.Fatalf("Alloc(%d): %v", sz, err)
		}
		for j := range buf {
			buf[j] = byte(i + 1)
		}
		handles[i] = h
		views[i] = buf
	}
	if a.AllocatedChunks() != int64(len(sizes)) {
		t.Fatalf("AllocatedChunks=%d want %d", a.AllocatedChunks(), len(sizes))
	}

	// Free class-0..3 chunks and verify PoisonFill + stale handle rejection.
	for i := 0; i < 4; i++ {
		if err := a.Free(handles[i]); err != nil {
			t.Fatalf("Free(%d): %v", i, err)
		}
		if !sys.IsPoisoned(views[i]) {
			t.Fatalf("chunk %d not poison-filled after Free", i)
		}
		if _, err := a.Read(handles[i], sizes[i]); err == nil {
			t.Fatalf("expected stale handle error for chunk %d", i)
		}
	}
	if err := a.Free(handles[4]); err != nil {
		t.Fatalf("Free jumbo: %v", err)
	}
	if a.AllocatedChunks() != 0 || a.AllocatedBytes() != 0 {
		t.Fatalf("arena leaked: chunks=%d bytes=%d", a.AllocatedChunks(), a.AllocatedBytes())
	}
}

func TestBasicLifecycleProvisionalExtendCommitAck(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _, obs := newTestTable(t)
	now := clk.NowMS()
	ptr := makePtr(1, 0, 100)
	gid := makeGroupIDWithTS(now, 1)

	// Enqueue 2 items.
	r1, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:        ptr,
		ItemID:         []byte("item-1"),
		GroupID:        gid,
		AtMS:           now,
		ConstraintKeys: []byte("ck-1"),
		Payload:        []byte("payload-1"),
	})
	if err != nil {
		t.Fatalf("Enqueue 1: %v", err)
	}
	r2, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("item-2"),
		GroupID: gid,
		AtMS:    now + 10,
		Payload: []byte("payload-2"),
	})
	if err != nil {
		t.Fatalf("Enqueue 2: %v", err)
	}
	// Duplicate rejected.
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: []byte("item-1"), GroupID: gid, AtMS: now}); !errors.Is(err, queue.ErrDuplicateItem) {
		t.Fatalf("expected ErrDuplicateItem, got %v", err)
	}

	evs := obs.Drain()
	if len(evs) == 0 || evs[0].Kind != queue.ReadyEventReady {
		t.Fatalf("expected ReadyEventReady, got %+v", evs)
	}

	// Default mode is parallel FIFO: ClaimBatch(2) claims both items concurrently.
	clk.Advance(20 * time.Millisecond)
	claim, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    2,
		Provisional: true,
	})
	if err != nil {
		t.Fatalf("ClaimBatch: %v", err)
	}
	if len(claim.Items) != 2 {
		t.Fatalf("claimed %d want 2", len(claim.Items))
	}
	if claim.Items[0].ItemIDHash != r1.ItemIDHash || claim.Items[1].ItemIDHash != r2.ItemIDHash {
		t.Fatalf("FIFO order violated")
	}
	if !claim.Items[0].Provisional || !bytes.Equal(claim.Items[0].ConstraintKeys, []byte("ck-1")) || !bytes.Equal(claim.Items[0].Payload, []byte("payload-1")) {
		t.Fatalf("claimed item metadata mismatch: %+v", claim.Items[0])
	}

	// ExtendLease + Confirm provisional lease.
	if err := tbl.ExtendLease(ctx, queue.ExtendLeaseReq{
		ItemIDHash:    claim.Items[0].ItemIDHash,
		LeaseToken:    claim.Items[0].LeaseToken,
		NewLeaseTTLMS: 10_000,
		Confirm:       true,
	}); err != nil {
		t.Fatalf("ExtendLease: %v", err)
	}
	// Wrong lease token rejected.
	if err := tbl.ExtendLease(ctx, queue.ExtendLeaseReq{
		ItemIDHash:    claim.Items[0].ItemIDHash,
		LeaseToken:    claim.Items[0].LeaseToken + 999,
		NewLeaseTTLMS: 10_000,
	}); !errors.Is(err, queue.ErrInvalidLease) {
		t.Fatalf("expected ErrInvalidLease, got %v", err)
	}

	// CommitLease: atomically ack item-1 and enqueue item-3 on a DIFFERENT pointer (cross-stripe).
	ptr2 := makePtr(2, 5, 200)
	nextResps, err := tbl.CommitLease(ctx, queue.CommitLeaseReq{
		Ack: queue.AckLeaseReq{ItemIDHash: claim.Items[0].ItemIDHash, LeaseToken: claim.Items[0].LeaseToken},
		Next: []queue.EnqueueReq{{
			Pointer: ptr2,
			ItemID:  []byte("item-3"),
			GroupID: gid,
			AtMS:    clk.NowMS(),
			Payload: []byte("payload-3"),
		}},
	})
	if err != nil || len(nextResps) != 1 {
		t.Fatalf("CommitLease: %v, len=%d", err, len(nextResps))
	}

	// Unconfirmed volatile provisional lease cannot be Acked directly; confirm first, then Ack item-2.
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: claim.Items[1].ItemIDHash, LeaseToken: claim.Items[1].LeaseToken}); !errors.Is(err, queue.ErrInvalidLease) {
		t.Fatalf("AckLease unconfirmed provisional: got %v, want ErrInvalidLease", err)
	}
	if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{
		ItemIDHash: claim.Items[1].ItemIDHash,
		LeaseToken: claim.Items[1].LeaseToken,
		LeaseTTLMS: 10_000,
	}); err != nil {
		t.Fatalf("ConfirmLease item-2: %v", err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: claim.Items[1].ItemIDHash, LeaseToken: claim.Items[1].LeaseToken}); err != nil {
		t.Fatalf("AckLease: %v", err)
	}

	// Claim and ack item-3 on ptr2.
	c3, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr2, MaxItems: 1})
	if err != nil || len(c3.Items) != 1 || !bytes.Equal(c3.Items[0].Payload, []byte("payload-3")) {
		t.Fatalf("ClaimBatch ptr2: %+v err=%v", c3, err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: c3.Items[0].ItemIDHash, LeaseToken: c3.Items[0].LeaseToken}); err != nil {
		t.Fatalf("AckLease item-3: %v", err)
	}

	st := tbl.Stats()
	if st.BacklogSize != 0 || st.InProgCount != 0 || st.AllocatedHotChunks != 0 || st.ReadyPointerCount != 0 {
		t.Fatalf("expected clean quiescence, got %+v", st)
	}
}

func TestSequentialFIFOPointerSemantics(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _, obs := newTestTable(t)
	now := clk.NowMS()
	ptr := makePtr(9, 1, 900)
	gid := makeGroupIDWithTS(now, 99)

	// Enqueue 4 items onto an opt-in sequential pointer.
	for i := 0; i < 4; i++ {
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer:    ptr,
			ItemID:     []byte(fmt.Sprintf("seq-%d", i)),
			GroupID:    gid,
			AtMS:       now + int64(i),
			Sequential: true,
			Payload:    []byte(fmt.Sprintf("p-%d", i)),
		})
		if err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}
	clk.Advance(10 * time.Millisecond)
	obs.Drain()

	// ClaimBatch with MaxItems=4 must return AT MOST 1 item for sequential pointer!
	c0, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 4, LeaseTTLMS: 1000})
	if err != nil {
		t.Fatalf("ClaimBatch 0: %v", err)
	}
	if len(c0.Items) != 1 || string(c0.Items[0].ItemID) != "seq-0" {
		t.Fatalf("expected only seq-0, got %+v", c0.Items)
	}

	// Ready notification must be suppressed (pointer transitioned to empty/blocked while inProgCount == 1).
	evs := obs.Drain()
	foundEmpty := false
	for _, ev := range evs {
		if ev.Kind == queue.ReadyEventReady {
			t.Fatalf("unexpected ReadyEventReady while sequential pointer has inProgCount=1: %+v", evs)
		}
		if ev.Kind == queue.ReadyEventEmpty {
			foundEmpty = true
		}
	}
	if !foundEmpty {
		t.Fatalf("expected ReadyEventEmpty when sequential pointer became busy, got %+v", evs)
	}

	// A second concurrent ClaimBatch must return 0 items while seq-0 is in-progress!
	cBlocked, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 4})
	if err != nil {
		t.Fatalf("ClaimBatch blocked: %v", err)
	}
	if len(cBlocked.Items) != 0 {
		t.Fatalf("sequential pointer allowed concurrent claim: %+v", cBlocked.Items)
	}

	// Watchdog must recognize sequential pointer with inProgCount == 1 as VALID (0 violations).
	if viols := tbl.VerifyWatchdogInvariants(clk.NowMS()); len(viols) != 0 {
		t.Fatalf("watchdog falsely flagged sequential pointer: %+v", viols)
	}

	// Ack seq-0 -> must IMMEDIATELY re-emit OnPointerReady for remaining backlog!
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: c0.Items[0].ItemIDHash, LeaseToken: c0.Items[0].LeaseToken}); err != nil {
		t.Fatalf("Ack seq-0: %v", err)
	}
	evs = obs.Drain()
	if len(evs) == 0 || evs[len(evs)-1].Kind != queue.ReadyEventReady {
		t.Fatalf("expected immediate ReadyEventReady after Ack dropped inProgCount to 0, got %+v", evs)
	}

	// Claim seq-1, then test Scavenge re-emitting Ready on lease expiry!
	c1, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 2, LeaseTTLMS: 500})
	if err != nil || len(c1.Items) != 1 || string(c1.Items[0].ItemID) != "seq-1" {
		t.Fatalf("expected seq-1, got %+v err=%v", c1.Items, err)
	}
	obs.Drain()
	clk.Advance(600 * time.Millisecond)
	scav, err := tbl.Scavenge(ctx, queue.ScavengeReq{MaxItems: 10})
	if err != nil || scav.Requeued != 1 {
		t.Fatalf("Scavenge: %+v err=%v", scav, err)
	}
	evs = obs.Drain()
	if len(evs) == 0 || evs[len(evs)-1].Kind != queue.ReadyEventReady {
		t.Fatalf("expected ReadyEventReady after Scavenge released sequential slot, got %+v", evs)
	}

	// Drain all remaining sequentially, asserting strict inProgCount <= 1 and
	// exact head-of-line FIFO order preserved across confirmed lease scavenge!
	var drained []string
	for {
		c, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 10})
		if err != nil {
			t.Fatalf("ClaimBatch drain: %v", err)
		}
		if len(c.Items) == 0 {
			break
		}
		if len(c.Items) != 1 {
			t.Fatalf("sequential pointer returned %d items", len(c.Items))
		}
		if tbl.Stats().InProgCount > 1 {
			t.Fatalf("sequential pointer exceeded 1 in-progress")
		}
		drained = append(drained, string(c.Items[0].ItemID))
		if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: c.Items[0].ItemIDHash, LeaseToken: c.Items[0].LeaseToken}); err != nil {
			t.Fatalf("Ack: %v", err)
		}
	}
	if len(drained) != 3 || drained[0] != "seq-1" || drained[1] != "seq-2" || drained[2] != "seq-3" {
		t.Fatalf("unexpected sequential drain order (expected head-of-line preservation): %v", drained)
	}
	if st := tbl.Stats(); st.BacklogSize != 0 || st.InProgCount != 0 || st.AllocatedHotChunks != 0 {
		t.Fatalf("expected quiescence, got %+v", st)
	}
}

func TestParkingWakeAndLatencySplit(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _, obs := newTestTable(t, func(o *TableOptions) {
		o.MaxParkTTLMS = 5000
	})
	t0 := clk.NowMS()
	ptr := makePtr(3, 1, 300)
	gid := makeGroupIDWithTS(t0, 1)

	_, err := tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: []byte("a"), GroupID: gid, AtMS: t0, Payload: []byte("a")})
	if err != nil {
		t.Fatalf("Enqueue a: %v", err)
	}
	_, err = tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: []byte("b"), GroupID: gid, AtMS: t0, Payload: []byte("b")})
	if err != nil {
		t.Fatalf("Enqueue b: %v", err)
	}

	// Claim item a, then UnclaimAndPark with requested 60s TTL -> must clamp to MaxParkTTL (5s)!
	c, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1})
	if err != nil || len(c.Items) != 1 {
		t.Fatalf("ClaimBatch: %+v err=%v", c, err)
	}
	obs.Drain()
	if err := tbl.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
		Pointer:   ptr,
		Items:     []queue.AckLeaseReq{{ItemIDHash: c.Items[0].ItemIDHash, LeaseToken: c.Items[0].LeaseToken}},
		ParkTTLMS: 60_000, // exceeds 5s MaxParkTTL!
	}); err != nil {
		t.Fatalf("UnclaimAndPark: %v", err)
	}

	evs := obs.Drain()
	if len(evs) == 0 || evs[len(evs)-1].Kind != queue.ReadyEventParked {
		t.Fatalf("expected ReadyEventParked, got %+v", evs)
	}
	if evs[len(evs)-1].WakeAtMS != t0+5000 {
		t.Fatalf("expected WakeAtMS clamped to %d, got %d", t0+5000, evs[len(evs)-1].WakeAtMS)
	}

	// ClaimBatch while parked returns Parked: true and 0 items.
	clk.Advance(1000 * time.Millisecond)
	cp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 2})
	if err != nil || !cp.Parked || len(cp.Items) != 0 {
		t.Fatalf("expected parked response, got %+v err=%v", cp, err)
	}

	// WakeGroup at t0+2000ms sets LastUnparkedAtMS = t0+2000ms.
	clk.Advance(1000 * time.Millisecond)
	if err := tbl.WakeGroup(ctx, queue.WakeGroupReq{GroupScope: ptr.Scope.L4}); err != nil {
		t.Fatalf("WakeGroup: %v", err)
	}
	// Advance 150ms after unpark before claiming -> Sojourn=2000ms, System=150ms!
	clk.Advance(150 * time.Millisecond)
	c2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1})
	if err != nil || len(c2.Items) != 1 {
		t.Fatalf("ClaimBatch after wake: %+v err=%v", c2, err)
	}
	if c2.Items[0].SojournLatencyMS != 2000 || c2.Items[0].SystemLatencyMS != 150 {
		t.Fatalf("latency split mismatch: sojourn=%d system=%d (want 2000, 150)",
			c2.Items[0].SojournLatencyMS, c2.Items[0].SystemLatencyMS)
	}

	// Test automatic unpark on AckLease when bucket is parked!
	if err := tbl.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptr, TTLMS: 3000}); err != nil {
		t.Fatalf("ParkBucket: %v", err)
	}
	obs.Drain()
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: c2.Items[0].ItemIDHash, LeaseToken: c2.Items[0].LeaseToken}); err != nil {
		t.Fatalf("AckLease auto-unpark: %v", err)
	}
	evs = obs.Drain()
	if len(evs) == 0 || evs[len(evs)-1].Kind != queue.ReadyEventReady {
		t.Fatalf("expected auto-unpark ReadyEventReady on AckLease, got %+v", evs)
	}
}

func TestPriorityFloodGuardAdaptiveKHotAndColdRefill(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, cold, _ := newTestTable(t, func(o *TableOptions) {
		o.MaxKHot = 10
		o.MinKHot = 4
		o.MaxHotDRAMBytes = 64 << 10 // small to test adaptive K_hot shrinking
	})
	now := clk.NowMS()
	ptr := makePtr(5, 1, 500)

	// Enqueue 30 normal items at t0+100..t0+129 -> should spill past K_hot to LaneNormal.
	for i := 0; i < 30; i++ {
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("norm-%02d", i)),
			GroupID: makeGroupIDWithTS(now, uint64(i+1)),
			AtMS:    now + 100 + int64(i),
			Payload: make([]byte, 512),
		})
		if err != nil {
			t.Fatalf("Enqueue norm %d: %v", i, err)
		}
	}
	st := tbl.Stats()
	if st.ColdItemCount == 0 {
		t.Fatalf("expected items spilled to ColdQueueStore, got ColdItemCount=0")
	}

	// Now flood 25 urgent priority items with AtMS < coldFloorMS (t0+1..t0+25).
	// Priority Flood Guard allows up to 2*K_hot in HeadWindow, then evicts tail to LanePriority!
	for i := 0; i < 25; i++ {
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("prio-%02d", i)),
			GroupID: makeGroupIDWithTS(now, uint64(100+i)),
			AtMS:    now + 1 + int64(i),
			Payload: make([]byte, 512),
		})
		if err != nil {
			t.Fatalf("Enqueue prio %d: %v", i, err)
		}
	}

	// Verify adaptive K_hot shrinks when hot DRAM usage crosses 75% of MaxHotDRAMBytes.
	if k := computeAdaptiveKHot(60<<10, 64<<10, 16, 2048); k >= 2048 || k < 16 {
		t.Fatalf("computeAdaptiveKHot did not shrink properly: %d", k)
	}
	if k := computeAdaptiveKHot(64<<10, 64<<10, 16, 2048); k != 16 {
		t.Fatalf("computeAdaptiveKHot at 100%% = %d want 16", k)
	}

	// Drain ALL 55 items and verify exact global (AtMS) ordering across HeadWindow + LanePriority + LaneNormal!
	clk.Advance(500 * time.Millisecond)
	var prevAt int64 = -1
	totalClaimed := 0
	for {
		resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 7})
		if err != nil {
			t.Fatalf("ClaimBatch: %v", err)
		}
		if len(resp.Items) == 0 {
			break
		}
		for _, it := range resp.Items {
			if it.AtMS < prevAt {
				t.Fatalf("out-of-order refill! item %s at %d < prev %d", it.ItemID, it.AtMS, prevAt)
			}
			prevAt = it.AtMS
			totalClaimed++
			if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
				t.Fatalf("Ack: %v", err)
			}
		}
	}
	if totalClaimed != 55 {
		t.Fatalf("drained %d items, want 55", totalClaimed)
	}
	if cold.Stats().LiveItems != 0 {
		t.Fatalf("cold store still has %d live items", cold.Stats().LiveItems)
	}
	if st := tbl.Stats(); st.BacklogSize != 0 || st.InProgCount != 0 || st.AllocatedHotChunks != 0 {
		t.Fatalf("expected quiescence, got %+v", st)
	}
}

func TestCancelGroupItemBulkAndColdLazyNoDoubleDecrement(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, cold, _ := newTestTable(t, func(o *TableOptions) {
		o.MaxKHot = 4
		o.MinKHot = 2
	})
	now := clk.NowMS()
	ptr := makePtr(6, 1, 600)

	gidCancelGroup := makeGroupIDWithTS(now-5000, 1)
	gidBulkCancel := makeGroupIDWithTS(now-1000, 2)
	gidKeep := makeGroupIDWithTS(now+5000, 3)

	// Enqueue 12 items (forcing several into ColdQueueStore) across 3 groups.
	for i := 0; i < 4; i++ {
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: []byte(fmt.Sprintf("cg-%d", i)), GroupID: gidCancelGroup, AtMS: now + int64(i)})
		if err != nil {
			t.Fatalf("Enqueue cg: %v", err)
		}
	}
	for i := 0; i < 4; i++ {
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: []byte(fmt.Sprintf("bc-%d", i)), GroupID: gidBulkCancel, AtMS: now + 10 + int64(i)})
		if err != nil {
			t.Fatalf("Enqueue bc: %v", err)
		}
	}
	for i := 0; i < 4; i++ {
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: []byte(fmt.Sprintf("kp-%d", i)), GroupID: gidKeep, AtMS: now + 20 + int64(i)})
		if err != nil {
			t.Fatalf("Enqueue kp: %v", err)
		}
	}

	// Verify ItemsByGroup returns all 4 items for gidCancelGroup in O(1).
	byGrp, err := tbl.ItemsByGroup(ctx, gidCancelGroup)
	if err != nil || len(byGrp.Items) != 4 {
		t.Fatalf("ItemsByGroup: %+v err=%v", byGrp, err)
	}

	// CancelGroup cancels all 4 items (hot + cold) and decrements BacklogSize ONCE per item.
	if err := tbl.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gidCancelGroup}); err != nil {
		t.Fatalf("CancelGroup: %v", err)
	}
	if tbl.Stats().BacklogSize != 8 {
		t.Fatalf("BacklogSize after CancelGroup = %d want 8", tbl.Stats().BacklogSize)
	}
	// New enqueue for canceled group must return ErrCanceled.
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: []byte("cg-late"), GroupID: gidCancelGroup, AtMS: now}); !errors.Is(err, queue.ErrCanceled) {
		t.Fatalf("expected ErrCanceled, got %v", err)
	}

	// BulkCancel covers gidBulkCancel's timestamp [now-2000, now].
	if err := tbl.BulkCancel(ctx, queue.BulkCancelReq{
		GroupScope: ptr.Scope.L4,
		StartMS:    now - 2000,
		EndMS:      now,
	}); err != nil {
		t.Fatalf("BulkCancel: %v", err)
	}
	if tbl.Stats().BacklogSize != 4 {
		t.Fatalf("BacklogSize after BulkCancel = %d want 4", tbl.Stats().BacklogSize)
	}
	if cold.dropRangeCalls == 0 {
		t.Fatalf("expected DropBlocksInGroupTSRange to be called")
	}

	// CancelItem cancels kp-1 specifically. Because kp-1 is in cold storage,
	// single-accounting-point keeps ColdItemCount/BacklogSize until cold refill
	// skips kp-1, while GetItem immediately sees it as canceled (ErrNotFound).
	if err := tbl.CancelItem(ctx, queue.CancelItemReq{Pointer: ptr, ItemIDHash: queue.HashItemID([]byte("kp-1")), GroupID: gidKeep}); err != nil {
		t.Fatalf("CancelItem: %v", err)
	}
	if _, err := tbl.GetItem(ctx, queue.HashItemID([]byte("kp-1"))); !errors.Is(err, queue.ErrNotFound) {
		t.Fatalf("GetItem(kp-1) after CancelItem = %v want ErrNotFound", err)
	}
	if tbl.Stats().BacklogSize != 4 {
		t.Fatalf("BacklogSize after cold CancelItem = %d want 4 (single-accounting-point)", tbl.Stats().BacklogSize)
	}

	// Drain remaining items -> must get ONLY kp-0, kp-2, kp-3 (no double-decrement on skipped cold items!).
	clk.Advance(100 * time.Millisecond)
	var got []string
	for {
		c, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 10})
		if err != nil {
			t.Fatalf("ClaimBatch: %v", err)
		}
		if len(c.Items) == 0 {
			break
		}
		for _, it := range c.Items {
			got = append(got, string(it.ItemID))
			if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
				t.Fatalf("Ack: %v", err)
			}
		}
	}
	if len(got) != 3 || got[0] != "kp-0" || got[1] != "kp-2" || got[2] != "kp-3" {
		t.Fatalf("unexpected remaining items: %v", got)
	}

	// Checkpoint + MaintainCold flushes deferred ColdIndex deletes and clears
	// unscrubbed bulk-drop epochs so LSN-based Tombstone GC can reclaim all tombstones/rules.
	if _, _, err := tbl.SpillAndCheckpoint(ctx, tbl.appliedLSN.Load()); err != nil {
		t.Fatalf("SpillAndCheckpoint: %v", err)
	}
	maintStats, err := tbl.MaintainCold(ctx, clk.NowMS(), 1000, 1000)
	if err != nil {
		t.Fatalf("MaintainCold: %v", err)
	}
	if maintStats.TombstonesGCd < 3 {
		t.Fatalf("expected >= 3 tombstones/rules GC'd, got %d", maintStats.TombstonesGCd)
	}
	st := tbl.Stats()
	if st.CanceledGroups != 0 || st.CanceledItems != 0 || st.BulkCancelRules != 0 {
		t.Fatalf("expected all tombstones GC'd, got %+v", st)
	}
	if st.BacklogSize != 0 || st.InProgCount != 0 || st.AllocatedHotChunks != 0 {
		t.Fatalf("expected quiescence, got %+v", st)
	}
}

func TestL0WheelOverflowAndFutureSpill(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, cold, _ := newTestTable(t, func(o *TableOptions) {
		o.L0SlotMaxBytes = 512 // small cap to force L0 slot overflow
	})
	now := clk.NowMS()
	ptr := makePtr(8, 1, 800)
	gid := makeGroupIDWithTS(now, 8)

	// 1. Mid-horizon item (now + 15s) -> goes to L0 wheel.
	_, err := tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: []byte("mid-1"), GroupID: gid, AtMS: now + 15_000, Payload: make([]byte, 300)})
	if err != nil {
		t.Fatalf("Enqueue mid-1: %v", err)
	}
	// 2. Second item in same 1s slot -> overflows L0SlotMaxBytes into far-future staging!
	_, err = tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: []byte("mid-2"), GroupID: gid, AtMS: now + 15_100, Payload: make([]byte, 300)})
	if err != nil {
		t.Fatalf("Enqueue mid-2: %v", err)
	}
	// 3. Far-future item (now + 120s) -> goes to far-future staging -> spills to ColdQueueStore.PutFuture.
	_, err = tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: []byte("far-1"), GroupID: gid, AtMS: now + 120_000, Payload: []byte("far")})
	if err != nil {
		t.Fatalf("Enqueue far-1: %v", err)
	}

	if tbl.Stats().L0ItemCount != 3 || tbl.Stats().HotItemCount != 0 {
		t.Fatalf("expected 3 L0 items, got %+v", tbl.Stats())
	}

	// SpillAndCheckpoint spills overflow & far-future to ColdQueueStore.PutFuture.
	_, ok, err := tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN)
	if err != nil || !ok {
		t.Fatalf("SpillAndCheckpoint: ok=%v err=%v", ok, err)
	}
	if cold.putFutureCalls == 0 || tbl.Stats().ColdItemCount != 2 {
		t.Fatalf("expected 2 items spilled to PutFuture, got calls=%d cold=%d", cold.putFutureCalls, tbl.Stats().ColdItemCount)
	}

	// Advance clock to +15.2s and promote -> mid-1 & mid-2 become claimable; far-1 still cold.
	clk.Advance(15_200 * time.Millisecond)
	promoted, err := tbl.PromoteDue(ctx, clk.NowMS())
	if err != nil || promoted != 2 {
		t.Fatalf("PromoteDue(15.2s): promoted=%d err=%v", promoted, err)
	}
	c, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 5})
	if err != nil || len(c.Items) != 2 {
		t.Fatalf("ClaimBatch(15.2s): %+v err=%v", c, err)
	}
	for _, it := range c.Items {
		_ = tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken})
	}

	// Advance clock past 120s -> far-1 promotes from ColdQueueStore.AdvanceWheel!
	clk.Advance(110 * time.Second)
	promoted, err = tbl.PromoteDue(ctx, clk.NowMS())
	if err != nil || promoted != 1 {
		t.Fatalf("PromoteDue(125s): promoted=%d err=%v", promoted, err)
	}
	c2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 5})
	if err != nil || len(c2.Items) != 1 || string(c2.Items[0].ItemID) != "far-1" {
		t.Fatalf("ClaimBatch(125s): %+v err=%v", c2, err)
	}
	_ = tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: c2.Items[0].ItemIDHash, LeaseToken: c2.Items[0].LeaseToken})

	if st := tbl.Stats(); st.BacklogSize != 0 || st.InProgCount != 0 || st.AllocatedHotChunks != 0 || cold.Stats().LiveItems != 0 {
		t.Fatalf("expected full quiescence, got table=%+v cold=%+v", st, cold.Stats())
	}
}

func TestOverlayUncommittedInvisibilityTruncateAndBackpressure(t *testing.T) {
	ctx := context.Background()
	tbl, log, clk, cold, obs := newTestTable(t, func(o *TableOptions) {
		o.OverlayBytes = 8 << 10 // tight budget to trigger ErrOverlayFull
	})
	log.AutoCommit = false
	log.AutoPersist = false

	now := clk.NowMS()
	ptr := makePtr(10, 1, 1000)
	gid := makeGroupIDWithTS(now, 10)

	// stage one committed item manually.
	r1, err := tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: []byte("c-1"), GroupID: gid, AtMS: now, Payload: []byte("ok")})
	if err != nil {
		t.Fatalf("Enqueue c-1: %v", err)
	}
	// Before commit: MUST BE INVISIBLE to ClaimBatch, ReadyObserver, BacklogSize!
	if tbl.Stats().BacklogSize != 0 {
		t.Fatalf("uncommitted item leaked into BacklogSize=%d", tbl.Stats().BacklogSize)
	}
	if len(obs.Drain()) != 0 {
		t.Fatalf("uncommitted item triggered ReadyObserver")
	}
	cEmpty, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 5})
	if err != nil || len(cEmpty.Items) != 0 {
		t.Fatalf("uncommitted item visible to ClaimBatch: %+v", cEmpty)
	}

	// Commit r1.LSN (WITHOUT persisting commit yet!).
	log.CommitUpTo(r1.LSN, false)
	if tbl.Stats().BacklogSize != 1 {
		t.Fatalf("AdvanceCommit did not promote immediately: BacklogSize=%d", tbl.Stats().BacklogSize)
	}
	// SpillAndCheckpoint at persistedCommitLSN=0 must NOT write unpersisted-commit record to cold or checkpoint!
	_, wroteCkpt, err := tbl.SpillAndCheckpoint(ctx, 0)
	if err != nil {
		t.Fatalf("SpillAndCheckpoint(0): %v", err)
	}
	if wroteCkpt || cold.maxAppendedLSN > 0 {
		t.Fatalf("unpersisted-commit record leaked to cold/checkpoint: wrote=%v maxColdLSN=%d", wroteCkpt, cold.maxAppendedLSN)
	}

	// Stage uncommitted items u-2 and u-3, then verify ErrOverlayFull on oversized payload.
	_, err = tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: []byte("u-2"), GroupID: gid, AtMS: now, Payload: make([]byte, 2000)})
	if err != nil {
		t.Fatalf("Enqueue u-2: %v", err)
	}
	_, err = tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: []byte("u-3"), GroupID: gid, AtMS: now, Payload: make([]byte, 7000)})
	if !errors.Is(err, queue.ErrOverlayFull) {
		t.Fatalf("expected ErrOverlayFull, got %v", err)
	}

	// Truncate back to r1.LSN -> drops u-2 in O(1) without touching committed c-1!
	log.TruncateTo(r1.LSN)
	if tbl.Stats().OverlayBytes != 0 {
		t.Fatalf("expected OverlayBytes=0 after Truncate, got %d", tbl.Stats().OverlayBytes)
	}
	if tbl.Stats().BacklogSize != 1 {
		t.Fatalf("Truncate damaged committed c-1: BacklogSize=%d", tbl.Stats().BacklogSize)
	}

	// Re-enable AutoCommit and claim & ack committed c-1.
	log.AutoCommit = true
	log.AutoPersist = true
	c1, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 5})
	if err != nil || len(c1.Items) != 1 || string(c1.Items[0].ItemID) != "c-1" {
		t.Fatalf("expected only committed c-1, got %+v", c1)
	}
}

func TestSketchesHLLTopKHistogramAndMerge(t *testing.T) {
	ctx := context.Background()
	tbl1, _, clk1, _, _ := newTestTable(t)
	tbl2, _, clk2, _, _ := newTestTable(t)

	scope := makeScope(1, 1, 1, 77)
	// Node 1 observes 500 unique keys + hot key "hot-A" 40 times.
	for i := 0; i < 500; i++ {
		kh := xxhash.Sum64([]byte(fmt.Sprintf("n1-key-%d", i)))
		ptr := queue.PointerKey{Scope: scope, BucketVer: 1, BucketID: uint64(i % 16), KeyHash: kh}
		_, err := tbl1.Enqueue(ctx, queue.EnqueueReq{
			Pointer:   ptr,
			ItemID:    []byte(fmt.Sprintf("n1-item-%d", i)),
			GroupID:   makeGroupIDWithTS(clk1.NowMS(), uint64(i+1)),
			AtMS:      clk1.NowMS(),
			KeySample: []byte(fmt.Sprintf("n1-key-%d", i)),
		})
		if err != nil {
			t.Fatalf("n1 Enqueue: %v", err)
		}
	}
	hotHash := xxhash.Sum64([]byte("hot-A"))
	hotPtr := queue.PointerKey{Scope: scope, BucketVer: 1, BucketID: 99, KeyHash: hotHash}
	for i := 0; i < 40; i++ {
		_, _ = tbl1.Enqueue(ctx, queue.EnqueueReq{
			Pointer:   hotPtr,
			ItemID:    []byte(fmt.Sprintf("hot-n1-%d", i)),
			GroupID:   makeGroupIDWithTS(clk1.NowMS(), uint64(1000+i)),
			AtMS:      clk1.NowMS(),
			KeySample: []byte("hot-A"),
		})
	}

	// Node 2 observes 500 distinct keys + same hot key "hot-A" 35 times.
	for i := 0; i < 500; i++ {
		kh := xxhash.Sum64([]byte(fmt.Sprintf("n2-key-%d", i)))
		ptr := queue.PointerKey{Scope: scope, BucketVer: 1, BucketID: uint64(i % 16), KeyHash: kh}
		_, err := tbl2.Enqueue(ctx, queue.EnqueueReq{
			Pointer:   ptr,
			ItemID:    []byte(fmt.Sprintf("n2-item-%d", i)),
			GroupID:   makeGroupIDWithTS(clk2.NowMS(), uint64(i+1)),
			AtMS:      clk2.NowMS(),
			KeySample: []byte(fmt.Sprintf("n2-key-%d", i)),
		})
		if err != nil {
			t.Fatalf("n2 Enqueue: %v", err)
		}
	}
	for i := 0; i < 35; i++ {
		_, _ = tbl2.Enqueue(ctx, queue.EnqueueReq{
			Pointer:   hotPtr,
			ItemID:    []byte(fmt.Sprintf("hot-n2-%d", i)),
			GroupID:   makeGroupIDWithTS(clk2.NowMS(), uint64(2000+i)),
			AtMS:      clk2.NowMS(),
			KeySample: []byte("hot-A"),
		})
	}

	// Rotate HLL on node 1 and verify estimate persists via Prev window.
	tbl1.RotateSketches()

	s1, ok1 := tbl1.GroupSketches(scope.L4)
	s2, ok2 := tbl2.GroupSketches(scope.L4)
	if !ok1 || !ok2 {
		t.Fatalf("missing group sketches")
	}

	merged := MergeGroupSketches(s1, s2)
	// True unique keys = 1001. Allow generous 8% bound for p=12 HLL.
	if merged.EstimatedUniqueKeys < 920 || merged.EstimatedUniqueKeys > 1080 {
		t.Fatalf("merged HLL estimate=%v out of expected [920, 1080]", merged.EstimatedUniqueKeys)
	}
	// Space-Saving guarantees: Count - Error <= trueCount (75) <= Count.
	if len(merged.TopKeys) == 0 || merged.TopKeys[0].KeyHash != hotHash ||
		merged.TopKeys[0].Count < 75 || merged.TopKeys[0].Count-merged.TopKeys[0].Error > 75 {
		t.Fatalf("merged TopK mismatch: %+v", merged.TopKeys[:min(3, len(merged.TopKeys))])
	}
	if merged.BacklogSize != 1075 {
		t.Fatalf("merged BacklogSize=%d want 1075", merged.BacklogSize)
	}
	var histTotal uint64
	for _, b := range merged.DepthHistogram {
		histTotal += b
	}
	// 500 single-item key pointers + 1 hot key pointer on each of the 2 nodes = 1002 buckets.
	if histTotal != 1002 || merged.DepthHistogram[1] != 1000 || merged.DepthHistogram[6] != 2 {
		t.Fatalf("merged DepthHistogram mismatch: total=%d bins=%v", histTotal, merged.DepthHistogram)
	}
}

func TestConcurrentStressRaceAndLockrank(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _, _ := newTestTable(t, func(o *TableOptions) {
		o.MaxKHot = 32
		o.MinKHot = 8
	})

	const workers = 6
	const itemsPerWorker = 40
	var wg sync.WaitGroup
	now := clk.NowMS()

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(wid int) {
			defer wg.Done()
			ptr := makePtr(byte(wid+1), uint64(wid%3), uint64(wid+1))
			seq := wid%2 == 0
			for i := 0; i < itemsPerWorker; i++ {
				gid := makeGroupIDWithTS(now, uint64(wid*1000+i+1))
				_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
					Pointer:    ptr,
					ItemID:     []byte(fmt.Sprintf("w%d-i%d", wid, i)),
					GroupID:    gid,
					AtMS:       now,
					Sequential: seq,
					Payload:    []byte("payload"),
				})
				if err != nil {
					t.Errorf("Enqueue w%d-i%d: %v", wid, i, err)
					return
				}
				c, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 4})
				if err != nil {
					t.Errorf("ClaimBatch w%d: %v", wid, err)
					return
				}
				for _, it := range c.Items {
					if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
						t.Errorf("Ack w%d: %v", wid, err)
						return
					}
				}
			}
		}(w)
	}
	wg.Wait()

	// Drain any stragglers.
	for w := 0; w < workers; w++ {
		ptr := makePtr(byte(w+1), uint64(w%3), uint64(w+1))
		for {
			c, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 16})
			if err != nil {
				t.Fatalf("final drain: %v", err)
			}
			if len(c.Items) == 0 {
				break
			}
			for _, it := range c.Items {
				if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
					t.Fatalf("final ack: %v", err)
				}
			}
		}
	}

	if st := tbl.Stats(); st.BacklogSize != 0 || st.InProgCount != 0 || st.AllocatedHotChunks != 0 {
		t.Fatalf("expected quiescence after concurrent stress, got %+v", st)
	}
}

func TestProvisionalVsConfirmedScavengeAndZombieFencing(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _, _ := newTestTable(t)
	t0 := clk.NowMS()
	ptr := makePtr(12, 0, 1200)
	gid := makeGroupIDWithTS(t0, 12)

	_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("job-1"),
		GroupID: gid,
		AtMS:    t0,
		Payload: []byte("work"),
	})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	// 1. Provisional claim by client-prov -> dies before starting work (2s ProvisionalTTL).
	c1, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    1,
		Provisional: true,
		LeaseTTLMS:  2000,
		ClientID:    "client-prov",
	})
	if err != nil || len(c1.Items) != 1 {
		t.Fatalf("ClaimBatch prov: %+v err=%v", c1, err)
	}
	provToken := c1.Items[0].LeaseToken

	clk.Advance(2500 * time.Millisecond)
	scav1, err := tbl.Scavenge(ctx, queue.ScavengeReq{MaxItems: 10})
	if err != nil {
		t.Fatalf("Scavenge prov: %v", err)
	}
	if scav1.ProvisionalRequeued != 1 || scav1.ConfirmedRequeued != 0 {
		t.Fatalf("expected ProvisionalRequeued=1 ConfirmedRequeued=0, got %+v", scav1)
	}

	// 2. Re-claim by client-exec: original AtMS preserved, ProvisionalExpiries=1, ScavengeCount=0, Attempt=0!
	c2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    1,
		Provisional: true,
		LeaseTTLMS:  2000,
		ClientID:    "client-exec",
	})
	if err != nil || len(c2.Items) != 1 {
		t.Fatalf("ClaimBatch 2: %+v err=%v", c2, err)
	}
	it2 := c2.Items[0]
	if it2.AtMS != t0 || it2.ProvisionalExpiries != 1 || it2.ScavengeCount != 0 || it2.Attempt != 0 {
		t.Fatalf("provisional expiry metadata wrong: at=%d (want %d) provExp=%d scav=%d att=%d",
			it2.AtMS, t0, it2.ProvisionalExpiries, it2.ScavengeCount, it2.Attempt)
	}
	if it2.LeaseToken <= provToken {
		t.Fatalf("LeaseToken not strictly monotonic: %d <= %d", it2.LeaseToken, provToken)
	}

	// Confirm lease (Provisional: true -> false) with 10s LeaseTTL.
	if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{
		ItemIDHash: it2.ItemIDHash,
		LeaseToken: it2.LeaseToken,
		LeaseTTLMS: 10_000,
		ClientID:   "client-exec",
	}); err != nil {
		t.Fatalf("ConfirmLease: %v", err)
	}

	// 3. Zombie client-prov returns with stale provToken on ALL lease ops -> MUST fail with ErrInvalidLease!
	if err := tbl.ExtendLease(ctx, queue.ExtendLeaseReq{ItemIDHash: it2.ItemIDHash, LeaseToken: provToken, NewLeaseTTLMS: 5000, ClientID: "client-prov"}); !errors.Is(err, queue.ErrInvalidLease) {
		t.Fatalf("zombie ExtendLease: got %v want ErrInvalidLease", err)
	}
	if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{ItemIDHash: it2.ItemIDHash, LeaseToken: provToken, LeaseTTLMS: 5000, ClientID: "client-prov"}); !errors.Is(err, queue.ErrInvalidLease) {
		t.Fatalf("zombie ConfirmLease: got %v want ErrInvalidLease", err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it2.ItemIDHash, LeaseToken: provToken, ClientID: "client-prov"}); !errors.Is(err, queue.ErrInvalidLease) {
		t.Fatalf("zombie AckLease: got %v want ErrInvalidLease", err)
	}
	if _, err := tbl.CommitLease(ctx, queue.CommitLeaseReq{
		Ack:  queue.AckLeaseReq{ItemIDHash: it2.ItemIDHash, LeaseToken: provToken, ClientID: "client-prov"},
		Next: []queue.EnqueueReq{{Pointer: ptr, ItemID: []byte("leaked-next"), GroupID: gid, AtMS: clk.NowMS()}},
	}); !errors.Is(err, queue.ErrInvalidLease) {
		t.Fatalf("zombie CommitLease: got %v want ErrInvalidLease", err)
	}
	if err := tbl.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
		Pointer:   ptr,
		Items:     []queue.AckLeaseReq{{ItemIDHash: it2.ItemIDHash, LeaseToken: provToken, ClientID: "client-prov"}},
		ParkTTLMS: 1000,
		ClientID:  "client-prov",
	}); !errors.Is(err, queue.ErrInvalidLease) {
		t.Fatalf("zombie UnclaimAndPark: got %v want ErrInvalidLease", err)
	}
	// Verify zombie CommitLease did NOT enqueue leaked-next and UnclaimAndPark did NOT park!
	if tbl.Stats().BacklogSize != 0 || tbl.Stats().ParkedPointerCount != 0 || tbl.Stats().InProgCount != 1 {
		t.Fatalf("zombie mutated state: %+v", tbl.Stats())
	}

	// 4. Confirmed lease expires (client-exec died mid-execution) -> ScavengeCount=1, Attempt=0!
	clk.Advance(11 * time.Second)
	scav2, err := tbl.Scavenge(ctx, queue.ScavengeReq{MaxItems: 10})
	if err != nil {
		t.Fatalf("Scavenge confirmed: %v", err)
	}
	if scav2.ConfirmedRequeued != 1 || scav2.ProvisionalRequeued != 0 {
		t.Fatalf("expected ConfirmedRequeued=1, got %+v", scav2)
	}
	c3, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, ClientID: "client-healthy"})
	if err != nil || len(c3.Items) != 1 {
		t.Fatalf("ClaimBatch 3: %+v err=%v", c3, err)
	}
	if c3.Items[0].ScavengeCount != 1 || c3.Items[0].ProvisionalExpiries != 1 || c3.Items[0].Attempt != 0 {
		t.Fatalf("confirmed expiry metadata wrong: %+v", c3.Items[0])
	}

	// 5. Cancel while in-flight -> must NOT re-enqueue and BacklogSize stays 0!
	if err := tbl.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gid}); err != nil {
		t.Fatalf("CancelGroup in-flight: %v", err)
	}
	if st := tbl.Stats(); st.BacklogSize != 0 || st.InProgCount != 0 || st.AllocatedHotChunks != 0 {
		t.Fatalf("expected 0 after in-flight cancel, got %+v", st)
	}
}

func TestClientDeathStatsAndCrossNodeMerge(t *testing.T) {
	ctx := context.Background()
	tbl1, _, clk1, _, _ := newTestTable(t)
	tbl2, _, clk2, _, _ := newTestTable(t)

	// Shard 1: "flaky-worker" dies 2× confirmed + 1× provisional, and returns as zombie 3×.
	ptr1 := makePtr(20, 0, 200)
	for i := 0; i < 2; i++ {
		now := clk1.NowMS()
		_, _ = tbl1.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr1, ItemID: []byte(fmt.Sprintf("s1-c-%d", i)), GroupID: makeGroupIDWithTS(now, uint64(i+1)), AtMS: now})
		c, _ := tbl1.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr1, MaxItems: 1, LeaseTTLMS: 1000, ClientID: "flaky-worker"})
		clk1.Advance(1500 * time.Millisecond)
		_, _ = tbl1.Scavenge(ctx, queue.ScavengeReq{MaxItems: 10})
		_ = tbl1.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: c.Items[0].ItemIDHash, LeaseToken: c.Items[0].LeaseToken, ClientID: "flaky-worker"})
	}
	// 1 provisional death on shard 1
	now1 := clk1.NowMS()
	_, _ = tbl1.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr1, ItemID: []byte("s1-p-0"), GroupID: makeGroupIDWithTS(now1, 99), AtMS: now1})
	cp, _ := tbl1.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr1, MaxItems: 1, Provisional: true, LeaseTTLMS: 1000, ClientID: "flaky-worker"})
	clk1.Advance(1500 * time.Millisecond)
	_, _ = tbl1.Scavenge(ctx, queue.ScavengeReq{MaxItems: 10})
	_ = tbl1.ExtendLease(ctx, queue.ExtendLeaseReq{ItemIDHash: cp.Items[0].ItemIDHash, LeaseToken: cp.Items[0].LeaseToken, NewLeaseTTLMS: 5000, ClientID: "flaky-worker"})

	// Shard 2: "flaky-worker" dies 3× confirmed, "other-worker" dies 1× confirmed.
	ptr2 := makePtr(21, 0, 210)
	for i := 0; i < 3; i++ {
		now := clk2.NowMS()
		_, _ = tbl2.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr2, ItemID: []byte(fmt.Sprintf("s2-c-%d", i)), GroupID: makeGroupIDWithTS(now, uint64(i+1)), AtMS: now})
		_, _ = tbl2.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr2, MaxItems: 1, LeaseTTLMS: 1000, ClientID: "flaky-worker"})
		clk2.Advance(1500 * time.Millisecond)
		_, _ = tbl2.Scavenge(ctx, queue.ScavengeReq{MaxItems: 10})
	}
	now2 := clk2.NowMS()
	_, _ = tbl2.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr2, ItemID: []byte("s2-o-0"), GroupID: makeGroupIDWithTS(now2, 50), AtMS: now2})
	_, _ = tbl2.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr2, MaxItems: 1, LeaseTTLMS: 1000, ClientID: "other-worker"})
	clk2.Advance(1500 * time.Millisecond)
	_, _ = tbl2.Scavenge(ctx, queue.ScavengeReq{MaxItems: 10})

	d1 := tbl1.ClientDeathStats()
	d2 := tbl2.ClientDeathStats()
	merged := MergeClientDeathSnapshots(d1, d2)

	if len(merged.TopDeadClients) < 2 || string(merged.TopDeadClients[0].KeySample) != "flaky-worker" || merged.TopDeadClients[0].Count != 5 {
		t.Fatalf("merged TopDeadClients mismatch: %+v", merged.TopDeadClients)
	}
	if len(merged.TopProvisionalDeathClients) == 0 || string(merged.TopProvisionalDeathClients[0].KeySample) != "flaky-worker" || merged.TopProvisionalDeathClients[0].Count != 1 {
		t.Fatalf("merged TopProvisionalDeathClients mismatch: %+v", merged.TopProvisionalDeathClients)
	}
	if len(merged.TopZombieClients) == 0 || string(merged.TopZombieClients[0].KeySample) != "flaky-worker" || merged.TopZombieClients[0].Count != 3 {
		t.Fatalf("merged TopZombieClients mismatch: %+v", merged.TopZombieClients)
	}
	if len(merged.Clients) < 2 || merged.Clients[0].ClientID != "flaky-worker" || merged.Clients[0].ConfirmedDeaths != 5 || merged.Clients[0].StaleTokenRejects != 3 {
		t.Fatalf("merged Clients mismatch: %+v", merged.Clients)
	}
}

func TestTelemetryLittlesLawHistogramsAndCrossShardMerge(t *testing.T) {
	ctx := context.Background()
	tbl1, _, clk1, _, _ := newTestTable(t)
	tbl2, _, clk2, _, _ := newTestTable(t)

	scopeA := makeScope(1, 10, 100, 1) // Acct 1, Env 10, Func 1
	ptr1 := queue.PointerKey{Scope: scopeA, BucketVer: 1, BucketID: 0, KeyHash: 111}
	ptr2 := queue.PointerKey{Scope: scopeA, BucketVer: 1, BucketID: 1, KeyHash: 222}

	// Simulate steady-state over 10 seconds on Shard 1:
	// Enqueue 10 items (1/sec), wait 200ms in queue, execute 500ms, ack.
	// Leave 2 extra items queued + 1 item in-progress at snapshot time!
	for i := 0; i < 10; i++ {
		enqAt := clk1.NowMS()
		_, err := tbl1.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr1,
			ItemID:  []byte(fmt.Sprintf("ll1-%d", i)),
			GroupID: makeGroupIDWithTS(enqAt, uint64(i+1)),
			AtMS:    enqAt,
		})
		if err != nil {
			t.Fatalf("s1 Enqueue: %v", err)
		}
		clk1.Advance(200 * time.Millisecond)
		c, err := tbl1.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr1, MaxItems: 1, ClientID: "worker-1"})
		if err != nil || len(c.Items) != 1 {
			t.Fatalf("s1 Claim: %v", err)
		}
		clk1.Advance(500 * time.Millisecond)
		if err := tbl1.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: c.Items[0].ItemIDHash, LeaseToken: c.Items[0].LeaseToken}); err != nil {
			t.Fatalf("s1 Ack: %v", err)
		}
		clk1.Advance(300 * time.Millisecond) // total 1000ms per cycle
	}
	// Add 2 queued + 1 in-progress live L on Shard 1.
	for i := 0; i < 3; i++ {
		_, _ = tbl1.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr1, ItemID: []byte(fmt.Sprintf("s1-live-%d", i)), GroupID: makeGroupIDWithTS(clk1.NowMS(), uint64(100+i)), AtMS: clk1.NowMS()})
	}
	_, _ = tbl1.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr1, MaxItems: 1, ClientID: "worker-1"})

	// Shard 2: 5 completed items over 10s + 1 parked bucket with sojourn wait + 1 queued.
	for i := 0; i < 5; i++ {
		enqAt := clk2.NowMS()
		_, _ = tbl2.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr2, ItemID: []byte(fmt.Sprintf("ll2-%d", i)), GroupID: makeGroupIDWithTS(enqAt, uint64(i+1)), AtMS: enqAt})
		clk2.Advance(400 * time.Millisecond)
		c, _ := tbl2.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr2, MaxItems: 1, ClientID: "worker-2"})
		clk2.Advance(600 * time.Millisecond)
		_ = tbl2.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: c.Items[0].ItemIDHash, LeaseToken: c.Items[0].LeaseToken})
		clk2.Advance(1000 * time.Millisecond)
	}
	_, _ = tbl2.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr2, ItemID: []byte("s2-live-0"), GroupID: makeGroupIDWithTS(clk2.NowMS(), 200), AtMS: clk2.NowMS()})

	snap1 := tbl1.TelemetrySnapshot(clk1.NowMS(), queue.TopKOptions{TopN: 10})
	snap2 := tbl2.TelemetrySnapshot(clk2.NowMS(), queue.TopKOptions{TopN: 10})

	// Verify per-shard Little's Law metrics on snap1.
	if len(snap1.FunctionLittlesLaw) != 1 || len(snap1.EnvLittlesLaw) != 1 {
		t.Fatalf("expected 1 env and 1 func Little's Law entry on snap1, got env=%d func=%d", len(snap1.EnvLittlesLaw), len(snap1.FunctionLittlesLaw))
	}
	fn1 := snap1.FunctionLittlesLaw[0]
	if fn1.BacklogSize != 2 || fn1.InProgCount != 1 || fn1.TotalWIP != 3 {
		t.Fatalf("snap1 live L mismatch: %+v", fn1)
	}
	if fn1.MeanExecTimeMS != 500 {
		t.Fatalf("snap1 MeanExecTimeMS=%v want 500", fn1.MeanExecTimeMS)
	}
	if fn1.ArrivalRate <= 0 || fn1.CompletionRate <= 0 || fn1.ImpliedQueueWaitSec <= 0 || fn1.ImpliedWIPTimeSec <= 0 || fn1.SaturationRatio <= 0 {
		t.Fatalf("snap1 Little's Law derived metrics invalid: %+v", fn1)
	}

	// Merge across Shard 1 + Shard 2!
	merged := MergeTopKSnapshots(snap1, snap2)
	if merged.BacklogSize != 3 || merged.InProgCount != 1 || merged.TotalWIP != 4 {
		t.Fatalf("merged live L mismatch: backlog=%d inProg=%d wip=%d", merged.BacklogSize, merged.InProgCount, merged.TotalWIP)
	}
	if len(merged.TopAccounts) != 1 || len(merged.TopEnvs) != 1 || len(merged.TopFunctions) != 1 || len(merged.TopHotKeys) != 2 {
		t.Fatalf("merged Top-K counts wrong: acct=%d env=%d fn=%d hk=%d",
			len(merged.TopAccounts), len(merged.TopEnvs), len(merged.TopFunctions), len(merged.TopHotKeys))
	}
	if len(merged.FunctionLittlesLaw) != 1 || len(merged.EnvLittlesLaw) != 1 {
		t.Fatalf("merged Little's Law counts wrong: env=%d fn=%d", len(merged.EnvLittlesLaw), len(merged.FunctionLittlesLaw))
	}
	mFn := merged.FunctionLittlesLaw[0]
	if mFn.EnqueueCount != 19 || mFn.AckCount != 15 {
		t.Fatalf("merged additive counts wrong: enq=%d ack=%d (want 19, 15)", mFn.EnqueueCount, mFn.AckCount)
	}
	// Merged mean exec time = (10*500 + 5*600) / 15 = 8000 / 15 = 533.333... ms!
	if math.Abs(mFn.MeanExecTimeMS-(8000.0/15.0)) > 0.01 {
		t.Fatalf("merged MeanExecTimeMS=%v want %.2f", mFn.MeanExecTimeMS, 8000.0/15.0)
	}
	// Verify histograms summed cleanly.
	var execHistTotal, sysHistTotal, depthHistTotal int64
	for i := 0; i < 16; i++ {
		execHistTotal += merged.ExecDurationBinsMS[i]
		sysHistTotal += merged.SystemLatencyBinsMS[i]
		depthHistTotal += merged.BucketDepthBins[i]
	}
	if execHistTotal != 15 || sysHistTotal != 16 || depthHistTotal != 2 {
		t.Fatalf("histogram totals mismatch: exec=%d sys=%d depth=%d", execHistTotal, sysHistTotal, depthHistTotal)
	}

	// Verify 5-minute window rotation (cur -> prev retains traffic; >10m clears rolling counts while live L persists).
	clk1.Advance(6 * time.Minute)
	snapRotated := tbl1.TelemetrySnapshot(clk1.NowMS(), queue.TopKOptions{})
	if snapRotated.WindowSeconds < 300 || len(snapRotated.TopFunctions) == 0 {
		t.Fatalf("6m rotation lost prev window: winSec=%v funcs=%d", snapRotated.WindowSeconds, len(snapRotated.TopFunctions))
	}
	clk1.Advance(11 * time.Minute)
	snapExpired := tbl1.TelemetrySnapshot(clk1.NowMS(), queue.TopKOptions{})
	if len(snapExpired.TopFunctions) != 0 || snapExpired.BacklogSize != 2 || snapExpired.InProgCount != 1 {
		t.Fatalf("17m expiry should clear rolling Top-K while keeping live L: funcs=%d backlog=%d inProg=%d",
			len(snapExpired.TopFunctions), snapExpired.BacklogSize, snapExpired.InProgCount)
	}
}
