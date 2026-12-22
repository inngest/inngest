package coldstore

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"slices"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

const (
	ackStackCap  = 64
	maxNextSteps = 8
)

var (
	errNotIndexed = errors.New("coldstore: batch needs individual deletes")
	ackIterLower  = []byte{FamilyOrder}
	ackIterUpper  = []byte{FamilyExactItem + 1}
)

type indexedAck struct {
	elig      map[eligKey]uint32
	segments  map[uint64]ackSegment
	committed bool
}

type ackSegment struct {
	count    uint32
	bytes    uint64
	addCount uint32
	addBytes uint64
}

func mergeAckSegment(a, b ackSegment) ackSegment {
	return ackSegment{
		count:    a.count + b.count,
		bytes:    a.bytes + b.bytes,
		addCount: a.addCount + b.addCount,
		addBytes: a.addBytes + b.addBytes,
	}
}

type eligCount struct {
	key   eligKey
	count uint32
}

type ackItemMeta struct {
	groupID    [16]byte
	flags      uint16
	encodedLen uint32
}

type ackScratch struct {
	orderIdx    [ackStackCap]int
	exactIdx    [ackStackCap]int
	elig        [ackStackCap]eligCount
	metas       [ackStackCap]ackItemMeta
	order       [OrderKeyLen]byte
	exact       [ExactItemKeyLen]byte
	eligibility [EligibilityKeyLen]byte
	eligVal     [EligibilityValLen]byte
	mk          [SegmentManifestKeyL]byte
	mv          [SegmentManifestValL]byte
	scanGen     uint64
	schedBytes  uint64
	registered  bool
}

func (s *Store) pendingIndexedAckDeltaMetaLocked(segID uint64) (ackSegment, bool) {
	var total ackSegment
	var overlap bool
	for ack := range s.indexedAcks {
		if d, ok := ack.segments[segID]; ok {
			total = mergeAckSegment(total, d)
			overlap = true
		}
	}
	if def, ok := s.deferredManifestDecs[segID]; ok && (def.count > 0 || def.bytes > 0) {
		total = mergeAckSegment(total, def)
		overlap = true
	}
	return total, overlap
}

func applyAckDeltaToManifest(m SegmentManifest, d ackSegment) SegmentManifest {
	m.LiveCount += d.addCount
	m.LiveBytes += d.addBytes
	m.LiveCount -= min(m.LiveCount, d.count)
	m.LiveBytes -= min(m.LiveBytes, d.bytes)
	m.DeadCount += d.count
	return m
}

// applyPostCommitManifestDecMetaLocked applies a committed decrement d to
// s.manifests[segID]. If s.manifests[segID] has not yet received a concurrent
// post-commit add (from relocateSegment or CommitCheckpointCut), any unapplied
// remainder is parked in s.deferredManifestDecs[segID] so it is never lost to
// clamping and is drained atomically when the adder retires.
func (s *Store) applyPostCommitManifestDecMetaLocked(segID uint64, d ackSegment) {
	if segID == 0 || (d.count == 0 && d.bytes == 0) {
		return
	}
	hasPendingAdd := s.relocDestSegs[segID] > 0
	if !hasPendingAdd {
		for ack := range s.indexedAcks {
			if segD, ok := ack.segments[segID]; ok && (segD.addCount > 0 || segD.addBytes > 0) {
				hasPendingAdd = true
				break
			}
		}
	}
	if m, exists := s.manifests[segID]; exists {
		applyCount := min(m.LiveCount, d.count)
		applyBytes := min(m.LiveBytes, d.bytes)
		m.LiveCount -= applyCount
		m.LiveBytes -= applyBytes
		remCount := d.count - applyCount
		remBytes := d.bytes - applyBytes
		if (remCount > 0 || remBytes > 0) && hasPendingAdd {
			m.DeadCount += applyCount
			s.manifests[segID] = m
			cur := s.deferredManifestDecs[segID]
			cur.count += remCount
			cur.bytes += remBytes
			s.deferredManifestDecs[segID] = cur
			s.dirtyManifests[segID] = struct{}{}
		} else {
			m.DeadCount += d.count
			s.manifests[segID] = m
		}
		return
	}
	if hasPendingAdd {
		cur := s.deferredManifestDecs[segID]
		cur.count += d.count
		cur.bytes += d.bytes
		s.deferredManifestDecs[segID] = cur
		s.dirtyManifests[segID] = struct{}{}
	}
}

// drainDeferredManifestDecMetaLocked drains any parked decrements for segID
// into s.manifests[segID] after a post-commit adder updates s.manifests[segID].
func (s *Store) drainDeferredManifestDecMetaLocked(segID uint64) bool {
	def, ok := s.deferredManifestDecs[segID]
	if !ok || (def.count == 0 && def.bytes == 0) {
		delete(s.deferredManifestDecs, segID)
		return false
	}
	m, exists := s.manifests[segID]
	if !exists {
		return false
	}
	applyCount := min(m.LiveCount, def.count)
	applyBytes := min(m.LiveBytes, def.bytes)
	m.LiveCount -= applyCount
	m.LiveBytes -= applyBytes
	m.DeadCount += applyCount
	s.manifests[segID] = m
	remCount := def.count - applyCount
	remBytes := def.bytes - applyBytes
	if remCount == 0 && remBytes == 0 {
		delete(s.deferredManifestDecs, segID)
	} else {
		s.deferredManifestDecs[segID] = ackSegment{count: remCount, bytes: remBytes}
	}
	s.dirtyManifests[segID] = struct{}{}
	return true
}

// seekForward positions it at targetKey assuming targetKey is strictly
// increasing across calls. It steps forward with Next up to maxNextSteps times
// before falling back to SeekGE, avoiding full LSM seeks for adjacent keys.
func seekForward(it IndexIter, positioned *bool, targetKey []byte) ([]byte, error) {
	if !*positioned {
		*positioned = it.SeekGE(targetKey)
	} else {
		if !it.Valid() {
			*positioned = false
			if err := it.Error(); err != nil {
				return nil, err
			}
			return nil, errNotIndexed
		}
		c := bytes.Compare(it.LogicalKey(), targetKey)
		if c > 0 {
			if err := it.Error(); err != nil {
				return nil, err
			}
			return nil, errNotIndexed
		}
		if c < 0 {
			foundOrPast := false
			for range maxNextSteps {
				if !it.Next() {
					*positioned = false
					if err := it.Error(); err != nil {
						return nil, err
					}
					return nil, errNotIndexed
				}
				c = bytes.Compare(it.LogicalKey(), targetKey)
				if c >= 0 {
					foundOrPast = true
					break
				}
			}
			if !foundOrPast {
				*positioned = it.SeekGE(targetKey)
			} else if c > 0 {
				if err := it.Error(); err != nil {
					return nil, err
				}
				return nil, errNotIndexed
			} else {
				if !it.Valid() {
					*positioned = false
					if err := it.Error(); err != nil {
						return nil, err
					}
					return nil, errNotIndexed
				}
				v := it.Value()
				if err := it.Error(); err != nil {
					return nil, err
				}
				return v, nil
			}
		}
	}
	if !*positioned || !it.Valid() {
		*positioned = false
		if err := it.Error(); err != nil {
			return nil, err
		}
		return nil, errNotIndexed
	}
	if !bytes.Equal(it.LogicalKey(), targetKey) {
		if err := it.Error(); err != nil {
			return nil, err
		}
		return nil, errNotIndexed
	}
	v := it.Value()
	if err := it.Error(); err != nil {
		return nil, err
	}
	return v, nil
}

// coalesceEligCounts sorts elig in FamilyEligibility key order (AtMS, QueueID)
// and merges identical keys in place.
func coalesceEligCounts(elig []eligCount) []eligCount {
	slices.SortFunc(elig, func(a, b eligCount) int {
		if c := cmp.Compare(a.key.atMS, b.key.atMS); c != 0 {
			return c
		}
		return cmp.Compare(a.key.queueID, b.key.queueID)
	})
	n := 0
	for i := range elig {
		if n > 0 && elig[n-1].key == elig[i].key {
			elig[n-1].count += elig[i].count
		} else {
			elig[n] = elig[i]
			n++
		}
	}
	return elig[:n]
}

// TryDeleteIndexedBatch deletes distinct indexed items and their order keys
// in the same batch as the caller's tombstones. Returning false with a nil
// error leaves the index unchanged so the caller can fall back to individual
// deletes for pending or replaced items.
func (s *Store) TryDeleteIndexedBatch(ctx context.Context, items []ColdItem, walSeq uint64, tombstones func(IndexWriter) error) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	n := len(items)
	if n < 2 || n > queue.MaxLeaseBatchItems || walSeq == 0 {
		return false, nil
	}

	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return false, ErrClosed
	}
	if s.singleCutEnabled {
		effCut := s.effectiveDurableCutMetaLocked()
		var deferred []ColdItem
		var direct []ColdItem
		for _, item := range items {
			if item.QueueID == 0 || item.EnqueueSeq == 0 {
				s.metaMu.Unlock()
				return false, nil
			}
			ek := exactKey{queueID: item.QueueID, itemKey: item.ItemKey, enqueueSeq: item.EnqueueSeq}
			isDef := item.EnqueueSeq <= effCut ||
				(s.activeCut != nil && s.activeCut.rewrites[ek] != nil) ||
				(s.inFlightCut != nil && s.inFlightCut.rewrites[ek] != nil)
			if isDef {
				deferred = append(deferred, item)
			} else {
				direct = append(direct, item)
			}
		}
		if len(direct) == 0 {
			if tombstones != nil {
				s.metaMu.Unlock()
				if err := s.ApplyMetaBatch(ctx, walSeq, tombstones); err != nil {
					return false, err
				}
				s.metaMu.Lock()
				if s.closed {
					s.metaMu.Unlock()
					return false, ErrClosed
				}
			}
			var fallback []ColdItem
			for _, item := range deferred {
				if !s.deleteDeferredItemMetaLocked(item.QueueID, item.AtMS, item.ItemKey, item.EnqueueSeq, walSeq) {
					fallback = append(fallback, item)
				}
			}
			s.metaMu.Unlock()
			for _, item := range fallback {
				if err := s.DeleteItemWithWALSeq(ctx, item.QueueID, item.AtMS, item.ItemKey, item.EnqueueSeq, walSeq); err != nil {
					return false, err
				}
			}
			return true, nil
		}
		s.metaMu.Unlock()

		if len(deferred) > 0 {
			if len(direct) == 1 {
				if tombstones != nil {
					return false, nil
				}
				d := direct[0]
				if err := s.DeleteItemWithWALSeq(ctx, d.QueueID, d.AtMS, d.ItemKey, d.EnqueueSeq, walSeq); err != nil {
					return false, err
				}
			} else {
				ok, err := s.tryDeleteIndexedBatchDirect(ctx, direct, walSeq, tombstones)
				if err != nil || !ok {
					return ok, err
				}
			}
			s.metaMu.Lock()
			if s.closed {
				s.metaMu.Unlock()
				return false, ErrClosed
			}
			var fallback []ColdItem
			for _, item := range deferred {
				if !s.deleteDeferredItemMetaLocked(item.QueueID, item.AtMS, item.ItemKey, item.EnqueueSeq, walSeq) {
					fallback = append(fallback, item)
				}
			}
			s.metaMu.Unlock()
			for _, item := range fallback {
				if err := s.DeleteItemWithWALSeq(ctx, item.QueueID, item.AtMS, item.ItemKey, item.EnqueueSeq, walSeq); err != nil {
					return false, err
				}
			}
			return true, nil
		}
		return s.tryDeleteIndexedBatchDirect(ctx, items, walSeq, tombstones)
	}
	s.metaMu.Unlock()

	return s.tryDeleteIndexedBatchDirect(ctx, items, walSeq, tombstones)
}

func (s *Store) tryDeleteIndexedBatchDirect(ctx context.Context, items []ColdItem, walSeq uint64, tombstones func(IndexWriter) error) (bool, error) {
	n := len(items)

	firstQueue := items[0].QueueID
	firstAtMS := items[0].AtMS
	sameQueue := true
	sameAtMS := true
	keysStrictlyAsc := true
	for i, item := range items {
		if item.QueueID == 0 || item.EnqueueSeq == 0 {
			return false, nil
		}
		if item.QueueID != firstQueue {
			sameQueue = false
		}
		if item.AtMS != firstAtMS {
			sameAtMS = false
		}
		if i > 0 && keysStrictlyAsc {
			c := bytes.Compare(items[i-1].ItemKey[:], item.ItemKey[:])
			if c == 0 {
				return false, nil
			}
			if c > 0 {
				keysStrictlyAsc = false
			}
		}
	}

	// Reject duplicate ItemKeys even across different QueueIDs without heap
	// map allocation for batches up to ackStackCap.
	if !sameQueue && !keysStrictlyAsc {
		var keyIdxBuf [ackStackCap]int
		var keyIdx []int
		if n <= ackStackCap {
			keyIdx = keyIdxBuf[:n]
		} else {
			keyIdx = make([]int, n)
		}
		for i := range n {
			keyIdx[i] = i
		}
		slices.SortFunc(keyIdx, func(a, b int) int {
			return bytes.Compare(items[a].ItemKey[:], items[b].ItemKey[:])
		})
		for i := 1; i < n; i++ {
			if items[keyIdx[i-1]].ItemKey == items[keyIdx[i]].ItemKey {
				return false, nil
			}
		}
	}

	var scratch ackScratch
	var orderIdx, exactIdx []int
	var eligSlice []eligCount
	var metas []ackItemMeta
	if n <= ackStackCap {
		orderIdx = scratch.orderIdx[:n]
		metas = scratch.metas[:n]
	} else {
		orderIdx = make([]int, n)
		metas = make([]ackItemMeta, n)
	}
	for i := range n {
		orderIdx[i] = i
	}

	switch {
	case sameQueue && sameAtMS:
		if !keysStrictlyAsc {
			slices.SortFunc(orderIdx, func(a, b int) int {
				return bytes.Compare(items[a].ItemKey[:], items[b].ItemKey[:])
			})
			for i := 1; i < n; i++ {
				if items[orderIdx[i-1]].ItemKey == items[orderIdx[i]].ItemKey {
					return false, nil
				}
			}
		}
		exactIdx = orderIdx
		eligSlice = scratch.elig[:1]
		eligSlice[0] = eligCount{
			key:   eligKey{atMS: firstAtMS, queueID: firstQueue},
			count: uint32(n),
		}

	case sameQueue:
		if n <= ackStackCap {
			exactIdx = scratch.exactIdx[:n]
			eligSlice = scratch.elig[:n]
		} else {
			exactIdx = make([]int, n)
			eligSlice = make([]eligCount, n)
		}
		for i := range n {
			exactIdx[i] = i
			eligSlice[i] = eligCount{
				key:   eligKey{atMS: items[i].AtMS, queueID: firstQueue},
				count: 1,
			}
		}
		if !keysStrictlyAsc {
			slices.SortFunc(exactIdx, func(a, b int) int {
				if c := bytes.Compare(items[a].ItemKey[:], items[b].ItemKey[:]); c != 0 {
					return c
				}
				return cmp.Compare(items[a].EnqueueSeq, items[b].EnqueueSeq)
			})
			for i := 1; i < n; i++ {
				if items[exactIdx[i-1]].ItemKey == items[exactIdx[i]].ItemKey {
					return false, nil
				}
			}
		}
		slices.SortFunc(orderIdx, func(a, b int) int {
			if c := cmp.Compare(items[a].AtMS, items[b].AtMS); c != 0 {
				return c
			}
			return bytes.Compare(items[a].ItemKey[:], items[b].ItemKey[:])
		})
		eligSlice = coalesceEligCounts(eligSlice)

	default:
		if n <= ackStackCap {
			exactIdx = scratch.exactIdx[:n]
			eligSlice = scratch.elig[:n]
		} else {
			exactIdx = make([]int, n)
			eligSlice = make([]eligCount, n)
		}
		for i := range n {
			exactIdx[i] = i
			eligSlice[i] = eligCount{
				key:   eligKey{atMS: items[i].AtMS, queueID: items[i].QueueID},
				count: 1,
			}
		}
		slices.SortFunc(orderIdx, func(a, b int) int {
			ia, ib := &items[a], &items[b]
			if c := cmp.Compare(ia.QueueID, ib.QueueID); c != 0 {
				return c
			}
			if c := cmp.Compare(ia.AtMS, ib.AtMS); c != 0 {
				return c
			}
			return bytes.Compare(ia.ItemKey[:], ib.ItemKey[:])
		})
		slices.SortFunc(exactIdx, func(a, b int) int {
			ia, ib := &items[a], &items[b]
			if c := bytes.Compare(ia.ItemKey[:], ib.ItemKey[:]); c != 0 {
				return c
			}
			return cmp.Compare(ia.EnqueueSeq, ib.EnqueueSeq)
		})
		eligSlice = coalesceEligCounts(eligSlice)
	}

	var segments map[uint64]ackSegment
	batch := &indexedAck{}
	defer func() {
		if scratch.registered {
			s.metaMu.Lock()
			delete(s.indexedAcks, batch)
			s.metaMu.Unlock()
		}
	}()
	err := s.applyIndex(func(w IndexWriter) error {
		if segments != nil {
			clear(segments)
		}
		scratch.schedBytes = 0
		scratch.scanGen = 0

		// Relocation and SST ingest use the same index writer, so a reference
		// saved at claim time can already point at a recycled segment.
		var it IndexIter
		// The memory backend copies the entire range when it opens an
		// iterator; use point reads there to keep work bounded by batch size.
		if _, mem := s.index.(*memBackend); !mem && s.cfg.Mem == nil {
			var err error
			it, err = s.index.NewIter(ackIterLower, ackIterUpper)
			if err != nil {
				return err
			}
			defer func() { _ = it.Close() }()
		}
		positioned := false
		get := func(key []byte) ([]byte, error) {
			if it == nil {
				v, ok, err := s.index.Get(key)
				if err == nil && !ok {
					return nil, errNotIndexed
				}
				return v, err
			}
			return seekForward(it, &positioned, key)
		}

		var orderRefsBuf [ackStackCap]coldlog.PayloadRef
		var orderRefs []coldlog.PayloadRef
		if n <= ackStackCap {
			orderRefs = orderRefsBuf[:n]
		} else {
			orderRefs = make([]coldlog.PayloadRef, n)
		}

		// Pass 1: FamilyOrder (0x79) in strictly ascending logical key order.
		for _, idx := range orderIdx {
			item := items[idx]
			okey := EncodeOrderKey(&scratch.order, item.QueueID, item.AtMS, item.ItemKey)
			raw, err := get(okey)
			if err != nil {
				return err
			}
			ov, err := DecodeOrderVal(raw)
			if err != nil {
				return err
			}
			if ov.EnqueueSeq != item.EnqueueSeq {
				return errNotIndexed
			}
			orderRefs[idx] = ov.Ref
			if err := w.Delete(okey); err != nil {
				return err
			}
		}

		// Pass 2: FamilyEligibility (0x7A) in strictly ascending logical key order.
		for _, e := range eligSlice {
			key := EncodeEligibilityKey(&scratch.eligibility, e.key.atMS, e.key.queueID)
			raw, err := get(key)
			if err != nil {
				return err
			}
			count, lo, hi, err := DecodeEligibilityVal(raw)
			if err != nil {
				return err
			}
			if count < e.count {
				return errNotIndexed
			}
			if count == e.count {
				if err := w.Delete(key); err != nil {
					return err
				}
			} else {
				if err := w.Set(key, EncodeEligibilityVal(&scratch.eligVal, count-e.count, lo, hi)); err != nil {
					return err
				}
				scratch.schedBytes += EligibilityKeyLen + EligibilityValLen
			}
		}

		// Pass 3: FamilyExactItem (0x7B) in strictly ascending (ItemKey, EnqueueSeq) order.
		if segments == nil {
			segments = make(map[uint64]ackSegment, 4)
		}
		for _, idx := range exactIdx {
			item := items[idx]
			xkey := EncodeExactItemKey(&scratch.exact, item.ItemKey, item.EnqueueSeq)
			raw, err := get(xkey)
			if err != nil {
				return err
			}
			ev, err := DecodeExactItemVal(raw)
			if err != nil {
				return err
			}
			if ev.QueueID != item.QueueID || ev.Ref != orderRefs[idx] || ev.AtMS != item.AtMS || ev.Ref.SegmentID == 0 {
				return errNotIndexed
			}
			metas[idx] = ackItemMeta{
				groupID:    ev.GroupID,
				flags:      ev.Flags,
				encodedLen: ev.EncodedLen,
			}
			d := segments[ev.Ref.SegmentID]
			d.count++
			d.bytes += uint64(ev.EncodedLen)
			segments[ev.Ref.SegmentID] = d
			if err := w.Delete(xkey); err != nil {
				return err
			}
			if err := deleteGroupRow(w, ev.GroupID, item.QueueID, item.ItemKey, item.EnqueueSeq); err != nil {
				return err
			}
		}

		if batch.elig == nil {
			eligMap := make(map[eligKey]uint32, len(eligSlice))
			for _, e := range eligSlice {
				eligMap[e.key] = e.count
			}
			batch.elig = eligMap
		}
		batch.segments = segments

		var manifestsBuf [8]SegmentManifest
		manifests := manifestsBuf[:0]
		if len(segments) > len(manifestsBuf) {
			manifests = make([]SegmentManifest, 0, len(segments))
		}
		if err := func() error {
			s.metaMu.Lock()
			defer s.metaMu.Unlock()
			if s.closed {
				return ErrClosed
			}
			var effCut uint64
			if s.singleCutEnabled {
				effCut = s.effectiveDurableCutMetaLocked()
			}
			for i, item := range items {
				if s.isCanceledMetaLocked(item.QueueID, metas[i].groupID, item.EnqueueSeq, metas[i].flags) {
					return errNotIndexed
				}
				ek := exactKey{item.QueueID, item.ItemKey, item.EnqueueSeq}
				if s.singleCutEnabled {
					if item.EnqueueSeq <= effCut ||
						(s.activeCut != nil && s.activeCut.rewrites[ek] != nil) ||
						(s.inFlightCut != nil && s.inFlightCut.rewrites[ek] != nil) {
						return errNotIndexed
					}
				}
				ok := orderKey{item.QueueID, item.AtMS, item.ItemKey}
				if s.isInFlightDeletedMetaLocked(ek) || s.bufferedItems[ek] != nil || s.pendingExact[ek] != nil || s.flushingExact[ek] != nil ||
					s.bufferedByQueue[item.QueueID][ok] != nil || s.pendingByQueue[item.QueueID][ok] != nil || s.flushingByQueue[item.QueueID][ok] != nil {
					return errNotIndexed
				}
			}

			for segID, d := range segments {
				if _, relocating := s.relocApplyingSrc[segID]; relocating {
					return errNotIndexed
				}
				if _, proving := s.provingDeadSegs[segID]; proving {
					return errNotIndexed
				}
				m, ok := s.manifests[segID]
				if !ok {
					return errNotIndexed
				}
				pending, overlap := s.pendingIndexedAckDeltaMetaLocked(segID)
				availCount := uint64(m.LiveCount) + uint64(pending.addCount)
				availBytes := m.LiveBytes + pending.addBytes
				if availCount < uint64(pending.count) || availCount-uint64(pending.count) < uint64(d.count) ||
					availBytes < pending.bytes || availBytes-pending.bytes < d.bytes {
					return errNotIndexed
				}
				m = applyAckDeltaToManifest(m, mergeAckSegment(pending, d))
				if overlap {
					s.dirtyManifests[segID] = struct{}{}
				}
				manifests = append(manifests, m)
			}
			if s.indexedAcks == nil {
				s.indexedAcks = make(map[*indexedAck]struct{})
			}
			s.indexedAcks[batch] = struct{}{}
			scratch.registered = true
			if s.buildActive {
				for _, e := range eligSlice {
					s.buildModifiedElig[e.key] = struct{}{}
				}
			}
			scratch.scanGen = s.scanHeadGen
			s.recordDirtyApplyMetaLocked(walSeq)
			s.recordExactDeleteApplyMetaLocked()
			return nil
		}(); err != nil {
			return err
		}
		var writeErr error
		for _, m := range manifests {
			if err := w.Set(EncodeSegmentManifestKey(&scratch.mk, m.SegmentID), EncodeSegmentManifestVal(&scratch.mv, m)); err != nil {
				writeErr = err
				break
			}
		}
		if writeErr == nil && tombstones != nil {
			writeErr = tombstones(w)
		}
		if writeErr != nil {
			s.metaMu.Lock()
			delete(s.indexedAcks, batch)
			scratch.registered = false
			s.metaMu.Unlock()
			return writeErr
		}
		return nil
	})
	if errors.Is(err, errNotIndexed) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	// Keep the higher live count until the batch commits so GC never recycles
	// a segment on a failed write. Apply only the delta because a spill can
	// add records while the index writer commits.
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	batch.committed = true
	delete(s.indexedAcks, batch)
	scratch.registered = false
	for segID, d := range segments {
		s.applyPostCommitManifestDecMetaLocked(segID, d)
	}
	for i, item := range items {
		s.decBacklogMetaLocked(item.QueueID, metas[i].encodedLen)
		s.decDBCountsMetaLocked(item.QueueID)
	}
	s.bloomDeletes.Add(uint64(len(items)))
	if !s.closed && !s.buildActive && s.scanHeadGen == scratch.scanGen {
		for _, idx := range orderIdx {
			item := items[idx]
			if floor, ok := s.scanHeadFloor[item.QueueID]; ok && floor.atMS == item.AtMS && floor.itemKey == item.ItemKey {
				if next, ok := nextOrderFloor(item.AtMS, item.ItemKey); ok {
					s.scanHeadFloor[item.QueueID] = next
				}
			}
		}
	}
	s.statsSchedIndexBytes.Add(scratch.schedBytes)
	s.statsMetaIndexBytes.Add(uint64(len(segments)) * (SegmentManifestKeyL + SegmentManifestValL))
	return true, nil
}
