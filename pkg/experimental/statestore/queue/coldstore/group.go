package coldstore

import (
	"bytes"
	"cmp"
	"context"
	"slices"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

type groupKey struct {
	groupID    [16]byte
	queueID    uint64
	itemKey    queue.ItemKey
	enqueueSeq uint64
}

type itemSeqKey struct {
	itemKey    queue.ItemKey
	enqueueSeq uint64
}

// deleteGroupRow deletes the 0x78 row that belongs to a deleted 0x7B row.
func deleteGroupRow(w IndexWriter, groupID [16]byte, queueID uint64, itemKey queue.ItemKey, enqueueSeq uint64) error {
	if groupID == ([16]byte{}) {
		return nil
	}
	var kBuf [GroupItemKeyLen]byte
	return w.Delete(EncodeGroupItemKey(&kBuf, groupID, queueID, itemKey, enqueueSeq))
}

// GroupItems returns every live cold item of groupID across all queues in the
// partition in ascending (QueueID, ItemKey, EnqueueSeq) order using the 0x78
// prefix index (O(items_in_run), zero coldlog payload reads).
// Items still buffered in SpillPool are returned with a zero Ref unless flushed;
// callers requiring durable PayloadRefs can flush spill buffers first.
func (s *Store) GroupItems(ctx context.Context, groupID [16]byte) ([]ColdItem, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if groupID == ([16]byte{}) {
		return nil, nil
	}

	low, up := groupItemPrefixBounds(groupID)
	for {
		e1, err := s.waitEpochQuiet(ctx)
		if err != nil {
			return nil, err
		}

		// Open Pebble iterator first, then snapshot in-memory overlays + epochs
		// so a concurrent FlushPendingSST or CommitCheckpointCut cannot tear the view.
		it, err := s.index.NewIter(low, up)
		if err != nil {
			return nil, err
		}

		byEK := make(map[exactKey]ColdItem)
		s.metaMu.Lock()
		if s.closed {
			s.metaMu.Unlock()
			_ = it.Close()
			return nil, ErrClosed
		}
		e2 := s.ingestEpoch.Load()
		f2 := s.flushEpoch.Load()
		consistent := (e2 == f2 && e1 == e2)
		if consistent {
			addMem := func(byGroup map[[16]byte]map[exactKey]struct{}, items map[exactKey]*ColdItem, layer int) {
				for ek := range byGroup[groupID] {
					item := items[ek]
					if item == nil {
						continue
					}
					if s.isInFlightDeletedMetaLocked(ek) {
						continue
					}
					if s.isEffectiveCanceledMetaLocked(item.QueueID, item.GroupID, item.EnqueueSeq, item.Flags) {
						continue
					}
					if layer == 0 && s.isBaseItemMaskedMetaLocked(ek) {
						continue
					}
					if layer == 1 && s.isInFlightItemMaskedMetaLocked(ek) {
						continue
					}
					byEK[ek] = *item
				}
			}
			addMem(s.bufferedByGroup, s.bufferedItems, 0)
			addMem(s.pendingByGroup, s.pendingExact, 0)
			addMem(s.flushingByGroup, s.flushingExact, 0)
			if s.singleCutEnabled {
				if s.inFlightCut != nil {
					addMem(s.inFlightCut.rewriteByGroup, s.inFlightCut.rewrites, 1)
				}
				if s.activeCut != nil {
					addMem(s.activeCut.rewriteByGroup, s.activeCut.rewrites, 2)
				}
			}
		}
		s.metaMu.Unlock()
		if !consistent {
			_ = it.Close()
			continue
		}

		var xBuf [ExactItemKeyLen]byte
		retry := false
		for ok := it.First(); ok; ok = it.Next() {
			if ctx != nil {
				if err := ctx.Err(); err != nil {
					_ = it.Close()
					return nil, err
				}
			}
			gid, qID, ik, enqSeq, derr := DecodeGroupItemKey(it.LogicalKey())
			if derr != nil {
				_ = it.Close()
				return nil, derr
			}
			if gid != groupID {
				continue
			}
			ek := exactKey{queueID: qID, itemKey: ik, enqueueSeq: enqSeq}
			if _, seen := byEK[ek]; seen {
				continue
			}
			rawX, okX, gerr := s.index.Get(EncodeExactItemKey(&xBuf, ik, enqSeq))
			if gerr != nil {
				_ = it.Close()
				return nil, gerr
			}
			if !okX {
				continue
			}
			ev, verr := DecodeExactItemVal(rawX)
			if verr != nil {
				_ = it.Close()
				return nil, verr
			}
			if ev.QueueID != qID || ev.GroupID != groupID {
				continue
			}

			s.metaMu.Lock()
			if s.ingestEpoch.Load() != e1 || s.flushEpoch.Load() != e1 {
				s.metaMu.Unlock()
				retry = true
				break
			}
			inFlightDel := s.isInFlightDeletedMetaLocked(ek)
			masked := s.isBaseItemMaskedMetaLocked(ek)
			canceled := s.isEffectiveCanceledMetaLocked(qID, ev.GroupID, enqSeq, ev.Flags)
			var rwItem ColdItem
			var hasRW bool
			if masked && !inFlightDel {
				rwItem, hasRW = s.lookupOverlayRewriteMetaLocked(ek, true)
			}
			s.metaMu.Unlock()
			if inFlightDel {
				continue
			}
			if masked {
				if hasRW && rwItem.GroupID == groupID {
					byEK[exactKey{queueID: rwItem.QueueID, itemKey: rwItem.ItemKey, enqueueSeq: rwItem.EnqueueSeq}] = rwItem
				}
				continue
			}
			if canceled {
				continue
			}
			byEK[ek] = ColdItem{
				QueueID:    qID,
				AtMS:       ev.AtMS,
				ItemKey:    ik,
				EnqueueSeq: enqSeq,
				Attempt:    ev.Attempt,
				Flags:      ev.Flags,
				EncodedLen: ev.EncodedLen,
				GroupID:    ev.GroupID,
				Ref:        ev.Ref,
			}
		}
		if retry {
			_ = it.Close()
			continue
		}
		ierr := it.Error()
		cerr := it.Close()
		if ierr != nil {
			return nil, ierr
		}
		if cerr != nil {
			return nil, cerr
		}

		if len(byEK) == 0 {
			return nil, nil
		}
		out := make([]ColdItem, 0, len(byEK))
		for _, item := range byEK {
			out = append(out, item)
		}
		slices.SortFunc(out, func(a, b ColdItem) int {
			if c := cmp.Compare(a.QueueID, b.QueueID); c != 0 {
				return c
			}
			if c := bytes.Compare(a.ItemKey[:], b.ItemKey[:]); c != 0 {
				return c
			}
			return cmp.Compare(a.EnqueueSeq, b.EnqueueSeq)
		})
		return out, nil
	}
}

// sweepGroupDirect deletes all non-finalize cold items of groupID with
// EnqueueSeq <= maxCancelSeq across memory and Pebble 0x78/0x79/0x7A/0x7B
// in legacy non-Single-Cut mode. Serialized with IngestSortedSST via applyMu.
func (s *Store) sweepGroupDirect(ctx context.Context, groupID [16]byte, maxCancelSeq, pinWAL uint64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Barrier so any concurrent Spill/PutDirectCold holding writeMu finishes
	// publishing into bufferedItems/pendingExact before we sweep.
	s.writeMu.Lock()
	s.writeMu.Unlock()

	const chunkLimit = 512
	low, up := groupItemPrefixBounds(groupID)

	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		type groupDelRow struct {
			queueID    uint64
			atMS       int64
			itemKey    queue.ItemKey
			enqueueSeq uint64
			encodedLen uint32
			segID      uint64
			ownsOrder  bool
			hasExact   bool
		}

		var (
			moreInDB     bool
			committed    []groupDelRow
			delAck       = &indexedAck{}
			registered   bool
			wroteManSegs map[uint64]struct{}
			schedBytes   uint64
			metaBytes    uint64
		)
		cleanupAck := func() {
			if registered {
				s.metaMu.Lock()
				delete(s.indexedAcks, delAck)
				registered = false
				s.metaMu.Unlock()
			}
		}

		err := s.applyIndex(func(w IndexWriter) error {
			moreInDB = false
			committed = nil
			wroteManSegs = nil
			schedBytes = 0
			metaBytes = 0

			// Phase 1: Scan up to chunkLimit matching 0x78 rows in Pebble under applyMu.
			it, ierr := s.index.NewIter(low, up)
			if ierr != nil {
				return ierr
			}
			var (
				rows    []groupDelRow
				eligDec = make(map[eligKey]uint32)
				xBuf    [ExactItemKeyLen]byte
				oBuf    [OrderKeyLen]byte
				eBuf    [EligibilityKeyLen]byte
			)
			for ok := it.First(); ok; ok = it.Next() {
				gid, qID, ik, enqSeq, derr := DecodeGroupItemKey(it.LogicalKey())
				if derr != nil {
					_ = it.Close()
					return derr
				}
				if gid != groupID || enqSeq > maxCancelSeq {
					continue
				}
				row := groupDelRow{
					queueID:    qID,
					itemKey:    ik,
					enqueueSeq: enqSeq,
				}
				rawX, okX, gerr := s.index.Get(EncodeExactItemKey(&xBuf, ik, enqSeq))
				if gerr != nil {
					_ = it.Close()
					return gerr
				}
				if okX {
					ev, verr := DecodeExactItemVal(rawX)
					if verr != nil {
						_ = it.Close()
						return verr
					}
					if ev.Flags&queue.ItemFlagFinalize != 0 {
						continue
					}
					if ev.QueueID == qID && ev.GroupID == groupID {
						row.hasExact = true
						row.atMS = ev.AtMS
						row.encodedLen = ev.EncodedLen
						row.segID = ev.Ref.SegmentID
						rawO, okO, oerr := s.index.Get(EncodeOrderKey(&oBuf, qID, ev.AtMS, ik))
						if oerr != nil {
							_ = it.Close()
							return oerr
						}
						if okO {
							if ov, oderr := DecodeOrderVal(rawO); oderr == nil && ov.EnqueueSeq == enqSeq {
								row.ownsOrder = true
								eligDec[eligKey{atMS: ev.AtMS, queueID: qID}]++
							}
						}
					}
				}
				rows = append(rows, row)
				if len(rows) >= chunkLimit {
					moreInDB = true
					break
				}
			}
			iterErr := it.Error()
			closeErr := it.Close()
			if iterErr != nil {
				return iterErr
			}
			if closeErr != nil {
				return closeErr
			}

			type eligSnap struct {
				exists bool
				count  uint32
				minSeq uint64
				maxSeq uint64
			}
			eligSnaps := make(map[eligKey]eligSnap, len(eligDec))
			for el := range eligDec {
				rawE, okE, eerr := s.index.Get(EncodeEligibilityKey(&eBuf, el.atMS, el.queueID))
				if eerr != nil {
					return eerr
				}
				if okE {
					cnt, minS, maxS, derr := DecodeEligibilityVal(rawE)
					if derr != nil {
						return derr
					}
					eligSnaps[el] = eligSnap{exists: true, count: cnt, minSeq: minS, maxSeq: maxS}
				}
			}

			// Phase 2: Prune in-memory buffered/pending/flushing items of groupID
			// and stage manifest + WAL pin under applyMu -> metaMu.
			var mansToWrite []SegmentManifest
			s.metaMu.Lock()
			if s.closed {
				s.metaMu.Unlock()
				return ErrClosed
			}
			// If an SST build is active, exclude matching flushing items before pruning.
			if s.buildActive {
				for ek := range s.flushingByGroup[groupID] {
					if it := s.flushingExact[ek]; it != nil && it.Flags&queue.ItemFlagFinalize == 0 && it.EnqueueSeq <= maxCancelSeq {
						var gb [GroupItemKeyLen]byte
						var xb [ExactItemKeyLen]byte
						s.buildPostDeletes = append(s.buildPostDeletes,
							slices.Clone(EncodeGroupItemKey(&gb, groupID, it.QueueID, it.ItemKey, it.EnqueueSeq)),
							slices.Clone(EncodeExactItemKey(&xb, it.ItemKey, it.EnqueueSeq)),
						)
						s.buildModifiedElig[eligKey{atMS: it.AtMS, queueID: it.QueueID}] = struct{}{}
					}
				}
			}
			s.pruneCanceledGroupMetaLocked(groupID, maxCancelSeq)

			if len(rows) == 0 {
				s.metaMu.Unlock()
				return nil
			}

			segDeltas := make(map[uint64]ackSegment)
			for _, r := range rows {
				if r.hasExact && r.segID != 0 {
					d := segDeltas[r.segID]
					d.count++
					d.bytes += uint64(r.encodedLen)
					segDeltas[r.segID] = d
				}
			}
			wroteManSegs = make(map[uint64]struct{}, len(segDeltas))
			for segID, d := range segDeltas {
				if _, reloc := s.relocApplyingSrc[segID]; reloc {
					continue
				}
				if _, proving := s.provingDeadSegs[segID]; proving {
					continue
				}
				if m, ok := s.manifests[segID]; ok {
					pending, overlap := s.pendingIndexedAckDeltaMetaLocked(segID)
					mansToWrite = append(mansToWrite, applyAckDeltaToManifest(m, mergeAckSegment(pending, d)))
					wroteManSegs[segID] = struct{}{}
					if overlap {
						s.dirtyManifests[segID] = struct{}{}
					}
					if s.buildActive {
						s.buildExcludedManifests[segID] = struct{}{}
					}
				}
			}
			if len(segDeltas) > 0 || len(eligDec) > 0 {
				if s.indexedAcks == nil {
					s.indexedAcks = make(map[*indexedAck]struct{})
				}
				delAck.segments = segDeltas
				delAck.elig = eligDec
				s.indexedAcks[delAck] = struct{}{}
				registered = true
			}
			if s.buildActive {
				for el := range eligDec {
					s.buildModifiedElig[el] = struct{}{}
				}
			}
			s.recordDirtyApplyMetaLocked(pinWAL)
			s.recordExactDeleteApplyMetaLocked()
			s.metaMu.Unlock()

			committed = rows

			// Phase 3: Write atomic Pebble batch deletes.
			var (
				gBuf [GroupItemKeyLen]byte
				eVal [EligibilityValLen]byte
				mKey [SegmentManifestKeyL]byte
				mVal [SegmentManifestValL]byte
			)
			for _, r := range rows {
				if err := w.Delete(EncodeGroupItemKey(&gBuf, groupID, r.queueID, r.itemKey, r.enqueueSeq)); err != nil {
					return err
				}
				if r.hasExact {
					if err := w.Delete(EncodeExactItemKey(&xBuf, r.itemKey, r.enqueueSeq)); err != nil {
						return err
					}
				}
				if r.ownsOrder {
					if err := w.Delete(EncodeOrderKey(&oBuf, r.queueID, r.atMS, r.itemKey)); err != nil {
						return err
					}
				}
			}
			for el, dec := range eligDec {
				snap := eligSnaps[el]
				if !snap.exists {
					continue
				}
				ekBytes := EncodeEligibilityKey(&eBuf, el.atMS, el.queueID)
				if snap.count <= dec {
					if err := w.Delete(ekBytes); err != nil {
						return err
					}
				} else {
					evBytes := EncodeEligibilityVal(&eVal, snap.count-dec, snap.minSeq, snap.maxSeq)
					if err := w.Set(ekBytes, evBytes); err != nil {
						return err
					}
					schedBytes += uint64(len(ekBytes) + len(evBytes))
				}
			}
			for _, m := range mansToWrite {
				mk := EncodeSegmentManifestKey(&mKey, m.SegmentID)
				mv := EncodeSegmentManifestVal(&mVal, m)
				if err := w.Set(mk, mv); err != nil {
					return err
				}
				metaBytes += uint64(len(mk) + len(mv))
			}
			return nil
		})
		if err != nil {
			cleanupAck()
			return err
		}

		if len(committed) > 0 || registered {
			var deletedExact uint64
			s.metaMu.Lock()
			if registered {
				delAck.committed = true
				delete(s.indexedAcks, delAck)
				registered = false
			}
			for _, r := range committed {
				if !r.hasExact {
					continue
				}
				deletedExact++
				if r.segID != 0 {
					s.applyPostCommitManifestDecMetaLocked(r.segID, ackSegment{count: 1, bytes: uint64(r.encodedLen)})
					if _, wrote := wroteManSegs[r.segID]; !wrote {
						if _, exists := s.manifests[r.segID]; exists {
							s.dirtyManifests[r.segID] = struct{}{}
						}
					}
				}
				s.decDBCountsMetaLocked(r.queueID)
				s.decBacklogMetaLocked(r.queueID, r.encodedLen)
			}
			s.scanHeadGen++
			s.metaMu.Unlock()
			if deletedExact > 0 {
				s.bloomDeletes.Add(deletedExact)
			}
			if schedBytes > 0 {
				s.statsSchedIndexBytes.Add(schedBytes)
			}
			if metaBytes > 0 {
				s.statsMetaIndexBytes.Add(metaBytes)
			}
		}
		if !moreInDB {
			return nil
		}
	}
}
