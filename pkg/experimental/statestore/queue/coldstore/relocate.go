package coldstore

import (
	"bytes"
	"context"
	"fmt"
	"slices"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

// RelocateResult summarizes a completed two-phase segment relocation.
type RelocateResult struct {
	OldSegmentID     uint64
	LiveItemsMoved   uint64
	SkippedItems     uint64
	NewSegmentIDs    []uint64
	RecycledSegments int
}

type relocatedEntry struct {
	queueID    uint64
	itemKey    queue.ItemKey
	enqueueSeq uint64
	walSeq     uint64
	exactVal   ExactItemValue
	oldRef     coldlog.PayloadRef
	newRef     coldlog.PayloadRef
	ownsOrder  bool
}

type staleCanceledEntry struct {
	queueID     uint64
	atMS        int64
	itemKey     queue.ItemKey
	enqueueSeq  uint64
	groupIDHash uint64
	flags       uint16
	encodedLen  uint32
	oldRef      coldlog.PayloadRef
	ownsOrder   bool
}

type relocWatcher struct {
	deleted       map[exactKey]struct{}
	sharedDstSegs map[uint64]struct{}
}

type relocRemapEntry struct {
	oldLen uint32
	oldCRC uint32
	newRef coldlog.PayloadRef
}

type relocSegRemap struct {
	byOffset map[uint32]relocRemapEntry
	dstSegs  []uint64
	orderSeq uint64
}

type manifestDelta struct {
	streamKind    coldlog.StreamKind
	minWALSeq     uint64
	maxWALSeq     uint64
	liveCount     uint32
	liveBytes     uint64
	minAtMS       int64
	maxAtMS       int64
	minEnqueueSeq uint64
	hasItems      bool
}

func applyManifestDelta(base SegmentManifest, exists bool, segID uint64, d manifestDelta) SegmentManifest {
	if !exists {
		return SegmentManifest{
			SegmentID:     segID,
			StreamKind:    d.streamKind,
			MinWALSeq:     d.minWALSeq,
			MaxWALSeq:     d.maxWALSeq,
			LiveCount:     d.liveCount,
			LiveBytes:     d.liveBytes,
			MinAtMS:       d.minAtMS,
			MaxAtMS:       d.maxAtMS,
			MinEnqueueSeq: d.minEnqueueSeq,
		}
	}
	if d.minWALSeq > 0 && (base.MinWALSeq == 0 || d.minWALSeq < base.MinWALSeq) {
		base.MinWALSeq = d.minWALSeq
	}
	if d.maxWALSeq > base.MaxWALSeq {
		base.MaxWALSeq = d.maxWALSeq
	}
	if d.minEnqueueSeq > 0 && (base.MinEnqueueSeq == 0 || d.minEnqueueSeq < base.MinEnqueueSeq) {
		base.MinEnqueueSeq = d.minEnqueueSeq
	}
	base.LiveCount += d.liveCount
	base.LiveBytes += d.liveBytes
	if d.hasItems {
		if d.minAtMS < base.MinAtMS {
			base.MinAtMS = d.minAtMS
		}
		if d.maxAtMS > base.MaxAtMS {
			base.MaxAtMS = d.maxAtMS
		}
	}
	return base
}

// RelocateSegment performs a crash-safe two-phase relocation of sealed coldlog
// segment segID:
//  1. Pins segID via coldlog.BeginRelocate first (requiring segID already sealed),
//     rejects active relocation targets, passes a writeMu barrier, and flushes
//     pendingDelta until segID has no un-ingested entries.
//  2. Streams all records, skipping items deleted or covered by lazy tombstones,
//     appending live items to a pinned destination segment under writeMu.
//  3. Seals and Fdatasyncs the destination segment before updating Pebble.
//  4. Atomically updates 0x79, 0x7A, 0x7B, and 0x7C manifests inside Apply
//     (re-verifying 0x7B refs and 0x79 ownership via index.Get before acquiring
//     s.metaMu, updating manifests and WALReclaimFloor pins atomically).
//  5. Flushes Pebble, then calls CommitRelocate and RecycleEligible.
func (s *Store) RelocateSegment(ctx context.Context, segID uint64) (RelocateResult, error) {
	return s.relocateSegment(ctx, segID, false)
}

func (s *Store) relocateSegment(ctx context.Context, segID uint64, deferFlush bool) (RelocateResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return RelocateResult{}, err
	}

	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return RelocateResult{}, ErrClosed
	}
	s.opWG.Add(1)
	s.metaMu.Unlock()
	defer s.opWG.Done()

	// Step 1: BeginRelocate first (requires segID already sealed and pins relocPins
	// so no future Append can land on segID and GC cannot remove it).
	h, err := s.coldlog.BeginRelocate(segID)
	if err != nil {
		return RelocateResult{}, err
	}
	handedOffHandle := false
	defer func() {
		if !handedOffHandle {
			h.Abort()
		}
	}()

	// Reject relocating a segment that is currently an uncommitted relocation target.
	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return RelocateResult{}, ErrClosed
	}
	if s.relocDestSegs[segID] > 0 {
		s.metaMu.Unlock()
		return RelocateResult{}, fmt.Errorf("%w: segment %d is an active relocation destination", coldlog.ErrSegmentRelocating, segID)
	}
	if s.cutRewriteSegCountMetaLocked(segID) > 0 {
		s.metaMu.Unlock()
		return RelocateResult{}, fmt.Errorf("%w: segment %d is pinned by uncommitted single-cut rewrites", coldlog.ErrSegmentRelocating, segID)
	}
	s.metaMu.Unlock()

	// Write barrier: drain any pre-seal Spill/PutDirectCold holding writeMu so
	// every entry ever written to segID is published into pendingExact before flush.
	s.writeMu.Lock()
	s.writeMu.Unlock()

	// Flush until segID is absent from both pendingSegCounts and flushingSegCounts.
	for {
		s.metaMu.Lock()
		if s.closed {
			s.metaMu.Unlock()
			return RelocateResult{}, ErrClosed
		}
		if s.cutRewriteSegCountMetaLocked(segID) > 0 {
			s.metaMu.Unlock()
			return RelocateResult{}, fmt.Errorf("%w: segment %d is pinned by uncommitted single-cut rewrites", coldlog.ErrSegmentRelocating, segID)
		}
		_, hasPending := s.pendingSegCounts[segID]
		_, hasFlushing := s.flushingSegCounts[segID]
		s.metaMu.Unlock()
		if !hasPending && !hasFlushing {
			break
		}
		if _, err := s.FlushPendingSST(ctx); err != nil {
			return RelocateResult{}, err
		}
	}

	// Register a relocation watcher so concurrent deletes, newer 0x79 order-key
	// overwrites, and any concurrent non-relocation appends sharing a destination
	// segment are observed atomically inside Step 4.
	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return RelocateResult{}, ErrClosed
	}
	relocStartMaxCancel := s.maxCancelSeq
	curAppliedWAL := s.storeMeta.AppliedWALSeq
	watcher := &relocWatcher{
		deleted:       make(map[exactKey]struct{}),
		sharedDstSegs: make(map[uint64]struct{}),
	}
	s.relocWatchers[watcher] = struct{}{}
	s.metaMu.Unlock()

	var (
		pinnedDestSegs   []uint64
		dstPins          []*coldlog.ReadPin
		applyCommitted   bool
		committedDstSegs map[uint64]struct{}
	)
	defer func() {
		s.metaMu.Lock()
		delete(s.relocWatchers, watcher)
		for _, dstID := range pinnedDestSegs {
			if n := s.relocDestSegs[dstID] - 1; n <= 0 {
				delete(s.relocDestSegs, dstID)
				delete(s.deferredManifestDecs, dstID)
			} else {
				s.relocDestSegs[dstID] = n
			}
		}
		s.metaMu.Unlock()

		for _, pin := range dstPins {
			pin.Release()
		}

		// Recycle any already-sealed destination segment that either aborted before
		// commit OR committed with zero surviving items (all moved entries were
		// concurrently deleted/canceled before Step 4), after verifying under
		// writeMu -> metaMu that no concurrent append, pendingDelta, or relocation
		// references it.
		if len(pinnedDestSegs) > 0 {
			for _, dstID := range pinnedDestSegs {
				if applyCommitted {
					if _, used := committedDstSegs[dstID]; used {
						continue
					}
				}
				canRecycle := false
				s.writeMu.Lock()
				if info, ok := s.coldlog.SegmentInfo(dstID); ok && info.Sealed {
					s.metaMu.Lock()
					canRecycle = !s.closed &&
						s.relocDestSegs[dstID] == 0 &&
						s.pendingSegCounts[dstID] == 0 &&
						s.flushingSegCounts[dstID] == 0 &&
						s.cutRewriteSegCountMetaLocked(dstID) == 0
					if _, has := s.manifests[dstID]; has {
						canRecycle = false
					}
					s.metaMu.Unlock()
				}
				s.writeMu.Unlock()
				// A failed proof leaves the segment for the next GC tick.
				if canRecycle {
					if dead, err := s.proveSegmentFileDead(ctx, dstID); err == nil && dead {
						_, _ = s.coldlog.MarkEligibleForRecycle(dstID)
					}
				}
			}
		}
	}()

	destKind := h.Info().StreamKind
	if destKind == 0 {
		destKind = StreamKindImmediate
	}

	var (
		moved         []relocatedEntry
		staleCanceled []staleCanceledEntry
		skipped       uint64
		newSegSet     = make(map[uint64]struct{})
		scanned       []exactKey
	)

	err = h.ForEachRecordContext(ctx, 0, func(ref coldlog.PayloadRef, walSeq uint64, meta, payload []byte) error {
		qID, itemKey, enqSeq, derr := DecodeRecordMeta(meta)
		if derr != nil {
			return derr
		}
		scanned = append(scanned, exactKey{queueID: qID, itemKey: itemKey, enqueueSeq: enqSeq})

		var xKeyBuf [ExactItemKeyLen]byte
		rawExact, found, gerr := s.index.Get(EncodeExactItemKey(&xKeyBuf, qID, itemKey, enqSeq))
		if gerr != nil {
			return gerr
		}
		if !found {
			skipped++
			return nil
		}
		ev, verr := DecodeExactItemVal(rawExact)
		if verr != nil {
			return verr
		}
		if ev.Ref != ref {
			skipped++
			return nil
		}

		s.metaMu.Lock()
		canceled := s.isCanceledMetaLocked(qID, ev.GroupIDHash, enqSeq, ev.Flags)
		ek := exactKey{queueID: qID, itemKey: itemKey, enqueueSeq: enqSeq}
		_, deletedDuringReloc := watcher.deleted[ek]
		inFlightDel := s.isInFlightDeletedMetaLocked(ek)
		s.metaMu.Unlock()

		if deletedDuringReloc || inFlightDel {
			skipped++
			return nil
		}
		if canceled {
			skipped++
			staleCanceled = append(staleCanceled, staleCanceledEntry{
				queueID:     qID,
				atMS:        ev.AtMS,
				itemKey:     itemKey,
				enqueueSeq:  enqSeq,
				groupIDHash: ev.GroupIDHash,
				flags:       ev.Flags,
				oldRef:      ref,
			})
			return nil
		}

		// Acquire writeMu around coldlog.Append + registering relocDestSegs +
		// acquiring a ReadPin on the destination segment so no concurrent
		// relocation or GC can reclaim dstSeg even if Append auto-seals it.
		appendWAL := max(curAppliedWAL, walSeq)
		s.writeMu.Lock()
		// start with a fresh destination only when a live record needs
		// a copy.  an empty sweep can leave the active stream open.
		if len(moved) == 0 {
			if _, _, err := s.coldlog.Seal(destKind); err != nil {
				s.writeMu.Unlock()
				return err
			}
		}
		newRef, aerr := s.coldlog.Append(destKind, appendWAL, 0, meta, payload)
		if aerr != nil {
			s.writeMu.Unlock()
			return aerr
		}
		if _, seen := newSegSet[newRef.SegmentID]; !seen {
			pin, perr := s.coldlog.AcquireReadPin(newRef.SegmentID)
			if perr != nil {
				s.writeMu.Unlock()
				return perr
			}
			s.metaMu.Lock()
			s.relocDestSegs[newRef.SegmentID]++
			s.metaMu.Unlock()
			newSegSet[newRef.SegmentID] = struct{}{}
			pinnedDestSegs = append(pinnedDestSegs, newRef.SegmentID)
			dstPins = append(dstPins, pin)
		}
		s.writeMu.Unlock()

		moved = append(moved, relocatedEntry{
			queueID:    qID,
			itemKey:    itemKey,
			enqueueSeq: enqSeq,
			walSeq:     walSeq,
			exactVal:   ev,
			oldRef:     ref,
			newRef:     newRef,
		})
		return nil
	})
	if err != nil {
		return RelocateResult{}, err
	}

	// Step 3: Seal and Fdatasync the destination segment under writeMu before
	// updating Pebble refs so data is durable and WALReclaimFloor never regresses.
	if len(moved) > 0 {
		s.writeMu.Lock()
		_, _, sealErr := s.coldlog.Seal(destKind)
		s.writeMu.Unlock()
		if sealErr != nil {
			return RelocateResult{}, sealErr
		}
	}

	var beforeHook func(ctx context.Context, srcSegID uint64, dstSegIDs []uint64) error
	var preWAL uint64
	s.metaMu.Lock()
	preWAL = s.storeMeta.AppliedWALSeq
	beforeHook = s.beforeRelocApplyHook
	s.metaMu.Unlock()

	if beforeHook != nil {
		dstIDs := make([]uint64, 0, len(newSegSet))
		for id := range newSegSet {
			dstIDs = append(dstIDs, id)
		}
		slices.Sort(dstIDs)
		if herr := beforeHook(ctx, segID, dstIDs); herr != nil {
			return RelocateResult{}, herr
		}
	}

	// Sort moved and staleCanceled in strict 0x7B ExactItem key order off-lock
	// so Phase 4a can verify them with one forward iterator merge under applyMu.
	cmpExact := func(qA uint64, kA queue.ItemKey, sA uint64, qB uint64, kB queue.ItemKey, sB uint64) int {
		if qA < qB {
			return -1
		}
		if qA > qB {
			return 1
		}
		if c := bytes.Compare(kA[:], kB[:]); c != 0 {
			return c
		}
		if sA < sB {
			return -1
		}
		if sA > sB {
			return 1
		}
		return 0
	}
	slices.SortFunc(moved, func(a, b relocatedEntry) int {
		return cmpExact(a.queueID, a.itemKey, a.enqueueSeq, b.queueID, b.itemKey, b.enqueueSeq)
	})
	slices.SortFunc(staleCanceled, func(a, b staleCanceledEntry) int {
		return cmpExact(a.queueID, a.itemKey, a.enqueueSeq, b.queueID, b.itemKey, b.enqueueSeq)
	})

	// Step 4: Atomically update 0x79, 0x7A, 0x7B, and 0x7C manifests in Pebble.
	// Inside Apply (under applyMu), re-verify each entry against Pebble via a
	// single sorted iterator merge BEFORE acquiring s.metaMu so concurrent
	// DeleteItem, Cancel, or newer 0x79 overwrites can never resurrect or be clobbered.
	// In-memory manifests, DB counts, backlog, and remap updates are applied ONLY
	// after applyIndex returns nil so a failed Apply never exposes uncommitted state.
	var (
		survivingCount     uint64
		extraSkipped       uint64
		deletedCanceledCnt uint64
		schedBytes         uint64
		exactBytes         uint64
		metaBytes          uint64
		relocApplySeq      uint64
		committedSurviving []relocatedEntry
		committedCanceled  []staleCanceledEntry
		committedDeltas    map[uint64]manifestDelta
		committedMetaSnap  StoreMeta
		markedApplyingSrc  bool
		relocAck           = &indexedAck{}
		registeredRelocAck bool
	)
	defer func() {
		if markedApplyingSrc || registeredRelocAck {
			s.metaMu.Lock()
			if markedApplyingSrc {
				delete(s.relocApplyingSrc, segID)
				if _, exists := s.manifests[segID]; exists {
					s.dirtyManifests[segID] = struct{}{}
				}
				markedApplyingSrc = false
			}
			if registeredRelocAck {
				delete(s.indexedAcks, relocAck)
				registeredRelocAck = false
			}
			s.metaMu.Unlock()
		}
	}()
	curNextSegID := s.coldlog.NextSegID()
	if err := s.applyIndex(func(w IndexWriter) error {
		var (
			oKey [OrderKeyLen]byte
			xKey [ExactItemKeyLen]byte
			eKey [EligibilityKeyLen]byte
		)

		// Phase 4a (under applyMu, no metaMu held): re-verify every moved and
		// staleCanceled item against Pebble's live state via a single sorted merge.
		verifiedMoved := make([]relocatedEntry, 0, len(moved))
		verifiedCanceled := make([]staleCanceledEntry, 0, len(staleCanceled))
		extraSkipped = 0
		deletedCanceledCnt = 0
		committedSurviving = nil
		committedCanceled = nil
		committedDeltas = nil
		committedMetaSnap = StoreMeta{}
		schedBytes = 0
		exactBytes = 0
		metaBytes = 0

		type eligSnapshot struct {
			exists bool
			count  uint32
			minSeq uint64
			maxSeq uint64
		}
		eligSnaps := make(map[eligKey]eligSnapshot)

		if len(moved) > 0 || len(staleCanceled) > 0 {
			it, ierr := s.index.NewIter([]byte{FamilyOrder}, []byte{FamilyExactItem + 1})
			if ierr != nil {
				return ierr
			}
			defer func() { _ = it.Close() }()

			started := false
			seekForward := func(key []byte) ([]byte, bool, error) {
				if !started || (it.Valid() && bytes.Compare(it.LogicalKey(), key) < 0) {
					started = true
					if !it.SeekGE(key) {
						return nil, false, it.Error()
					}
				}
				if it.Valid() && bytes.Equal(it.LogicalKey(), key) {
					return it.Value(), true, it.Error()
				}
				return nil, false, it.Error()
			}

			// Pass 1: Merge-scan 0x7B ExactItem keys in ascending order.
			mi, si := 0, 0
			for mi < len(moved) || si < len(staleCanceled) {
				takeMoved := false
				if mi < len(moved) && si < len(staleCanceled) {
					takeMoved = cmpExact(
						moved[mi].queueID, moved[mi].itemKey, moved[mi].enqueueSeq,
						staleCanceled[si].queueID, staleCanceled[si].itemKey, staleCanceled[si].enqueueSeq,
					) <= 0
				} else if mi < len(moved) {
					takeMoved = true
				}
				if takeMoved {
					m := moved[mi]
					mi++
					rawX, okX, gerr := seekForward(EncodeExactItemKey(&xKey, m.queueID, m.itemKey, m.enqueueSeq))
					if gerr != nil {
						return gerr
					}
					if !okX {
						extraSkipped++
						continue
					}
					ev, derr := DecodeExactItemVal(rawX)
					if derr != nil {
						return derr
					}
					if ev.Ref != m.oldRef {
						extraSkipped++
						continue
					}
					m.exactVal = ev
					m.ownsOrder = false
					verifiedMoved = append(verifiedMoved, m)
				} else {
					sc := staleCanceled[si]
					si++
					rawX, okX, gerr := seekForward(EncodeExactItemKey(&xKey, sc.queueID, sc.itemKey, sc.enqueueSeq))
					if gerr != nil {
						return gerr
					}
					if !okX {
						continue
					}
					ev, derr := DecodeExactItemVal(rawX)
					if derr != nil {
						return derr
					}
					if ev.Ref != sc.oldRef {
						continue
					}
					sc.atMS = ev.AtMS
					sc.groupIDHash = ev.GroupIDHash
					sc.flags = ev.Flags
					sc.encodedLen = ev.EncodedLen
					sc.ownsOrder = false
					verifiedCanceled = append(verifiedCanceled, sc)
				}
			}

			// Pass 2: Verify 0x79 Order ownership in ascending (QueueID, AtMS, ItemKey) order.
			type orderRef struct {
				queueID    uint64
				atMS       int64
				itemKey    queue.ItemKey
				enqueueSeq uint64
				isCanceled bool
				idx        int
			}
			orderRefs := make([]orderRef, 0, len(verifiedMoved)+len(verifiedCanceled))
			for i := range verifiedMoved {
				m := &verifiedMoved[i]
				orderRefs = append(orderRefs, orderRef{
					queueID:    m.queueID,
					atMS:       m.exactVal.AtMS,
					itemKey:    m.itemKey,
					enqueueSeq: m.enqueueSeq,
					isCanceled: false,
					idx:        i,
				})
			}
			for i := range verifiedCanceled {
				sc := &verifiedCanceled[i]
				orderRefs = append(orderRefs, orderRef{
					queueID:    sc.queueID,
					atMS:       sc.atMS,
					itemKey:    sc.itemKey,
					enqueueSeq: sc.enqueueSeq,
					isCanceled: true,
					idx:        i,
				})
			}
			slices.SortFunc(orderRefs, func(a, b orderRef) int {
				if a.queueID != b.queueID {
					if a.queueID < b.queueID {
						return -1
					}
					return 1
				}
				if a.atMS != b.atMS {
					if a.atMS < b.atMS {
						return -1
					}
					return 1
				}
				return bytes.Compare(a.itemKey[:], b.itemKey[:])
			})

			started = false
			eligSet := make(map[eligKey]struct{})
			for _, ref := range orderRefs {
				rawO, okO, oerr := seekForward(EncodeOrderKey(&oKey, ref.queueID, ref.atMS, ref.itemKey))
				if oerr != nil {
					return oerr
				}
				if okO {
					if ov, oderr := DecodeOrderVal(rawO); oderr == nil && ov.EnqueueSeq == ref.enqueueSeq {
						if ref.isCanceled {
							verifiedCanceled[ref.idx].ownsOrder = true
						} else {
							verifiedMoved[ref.idx].ownsOrder = true
						}
						eligSet[eligKey{atMS: ref.atMS, queueID: ref.queueID}] = struct{}{}
					}
				}
			}

			// Pass 3: Read existing 0x7A values in ascending (AtMS, QueueID) order
			// continuing forward on the same iterator (0x79 < 0x7A).
			if len(eligSet) > 0 {
				eligKeys := make([]eligKey, 0, len(eligSet))
				for el := range eligSet {
					eligKeys = append(eligKeys, el)
				}
				slices.SortFunc(eligKeys, func(a, b eligKey) int {
					if a.atMS != b.atMS {
						if a.atMS < b.atMS {
							return -1
						}
						return 1
					}
					if a.queueID < b.queueID {
						return -1
					}
					if a.queueID > b.queueID {
						return 1
					}
					return 0
				})
				for _, el := range eligKeys {
					rawE, okE, gerr := seekForward(EncodeEligibilityKey(&eKey, el.atMS, el.queueID))
					if gerr != nil {
						return gerr
					}
					if !okE {
						eligSnaps[el] = eligSnapshot{}
						continue
					}
					cnt, minS, maxS, derr := DecodeEligibilityVal(rawE)
					if derr != nil {
						return derr
					}
					eligSnaps[el] = eligSnapshot{exists: true, count: cnt, minSeq: minS, maxSeq: maxS}
				}
			}
		}

		// Phase 4b (under applyMu -> metaMu): filter against in-memory deletes and
		// tombstones; update manifests and WAL floor pin.
		// an order row that Pass 2 matched changes even if memory contains a newer
		// version of the item.  that version writes its own order row at ingest.  a
		// cancel can drop it before the ingest, and an old row that stays then
		// returns a canceled item from ScanDueOrder.
		s.metaMu.Lock()
		if s.closed {
			s.metaMu.Unlock()
			return ErrClosed
		}
		surviving := make([]relocatedEntry, 0, len(verifiedMoved))
		toDeleteCanceled := make([]staleCanceledEntry, 0, len(verifiedCanceled))
		eligDecs := make(map[eligKey]uint32)

		for _, sc := range verifiedCanceled {
			if !s.isCanceledMetaLocked(sc.queueID, sc.groupIDHash, sc.enqueueSeq, sc.flags) {
				// Defense-in-depth: skip any entry whose cancel watermark is not committed.
				continue
			}
			if sc.ownsOrder {
				eligDecs[eligKey{atMS: sc.atMS, queueID: sc.queueID}]++
			}
			toDeleteCanceled = append(toDeleteCanceled, sc)
		}

		deltas := make(map[uint64]manifestDelta, len(newSegSet))
		for _, m := range verifiedMoved {
			ek := exactKey{queueID: m.queueID, itemKey: m.itemKey, enqueueSeq: m.enqueueSeq}
			if _, del := watcher.deleted[ek]; del {
				extraSkipped++
				continue
			}
			if s.isInFlightDeletedMetaLocked(ek) {
				extraSkipped++
				continue
			}
			if s.isCanceledMetaLocked(m.queueID, m.exactVal.GroupIDHash, m.enqueueSeq, m.exactVal.Flags) {
				extraSkipped++
				if m.ownsOrder {
					eligDecs[eligKey{atMS: m.exactVal.AtMS, queueID: m.queueID}]++
				}
				toDeleteCanceled = append(toDeleteCanceled, staleCanceledEntry{
					queueID:     m.queueID,
					atMS:        m.exactVal.AtMS,
					itemKey:     m.itemKey,
					enqueueSeq:  m.enqueueSeq,
					groupIDHash: m.exactVal.GroupIDHash,
					flags:       m.exactVal.Flags,
					encodedLen:  m.exactVal.EncodedLen,
					oldRef:      m.oldRef,
					ownsOrder:   m.ownsOrder,
				})
				continue
			}

			surviving = append(surviving, m)

			dstSeg := m.newRef.SegmentID
			d := deltas[dstSeg]
			if !d.hasItems {
				d = manifestDelta{
					streamKind:    destKind,
					minWALSeq:     m.walSeq,
					maxWALSeq:     m.walSeq,
					liveCount:     1,
					liveBytes:     uint64(m.exactVal.EncodedLen),
					minAtMS:       m.exactVal.AtMS,
					maxAtMS:       m.exactVal.AtMS,
					minEnqueueSeq: m.enqueueSeq,
					hasItems:      true,
				}
			} else {
				if m.walSeq > 0 && (d.minWALSeq == 0 || m.walSeq < d.minWALSeq) {
					d.minWALSeq = m.walSeq
				}
				if m.walSeq > d.maxWALSeq {
					d.maxWALSeq = m.walSeq
				}
				if m.enqueueSeq > 0 && (d.minEnqueueSeq == 0 || m.enqueueSeq < d.minEnqueueSeq) {
					d.minEnqueueSeq = m.enqueueSeq
				}
				d.liveCount++
				d.liveBytes += uint64(m.exactVal.EncodedLen)
				if m.exactVal.AtMS < d.minAtMS {
					d.minAtMS = m.exactVal.AtMS
				}
				if m.exactVal.AtMS > d.maxAtMS {
					d.maxAtMS = m.exactVal.AtMS
				}
			}
			deltas[dstSeg] = d
		}

		// Compute merged destination manifests and StoreMeta snapshot WITHOUT
		// mutating live s.manifests, DB counts, backlog, or remap maps before Apply commits.
		mergedManifests := make(map[uint64]SegmentManifest, len(deltas))
		relocAckSegs := make(map[uint64]ackSegment, len(deltas)+1)
		relocAckSegs[segID] = ackSegment{}
		metaSnap := s.storeMeta
		for dstSeg, d := range deltas {
			base, exists := s.manifests[dstSeg]
			merged := applyManifestDelta(base, exists, dstSeg, d)
			pending, overlap := s.pendingIndexedAckDeltaMetaLocked(dstSeg)
			if overlap {
				mergedManifests[dstSeg] = applyAckDeltaToManifest(merged, pending)
			} else {
				mergedManifests[dstSeg] = merged
			}
			relocAckSegs[dstSeg] = ackSegment{addCount: d.liveCount, addBytes: d.liveBytes}
			if dstSeg >= metaSnap.NextSegID {
				metaSnap.NextSegID = dstSeg + 1
			}
		}
		if curNextSegID > metaSnap.NextSegID {
			metaSnap.NextSegID = curNextSegID
		}
		if s.indexedAcks == nil {
			s.indexedAcks = make(map[*indexedAck]struct{})
		}
		relocAck.segments = relocAckSegs
		if len(eligDecs) > 0 {
			relocAck.elig = eligDecs
		} else {
			relocAck.elig = nil
		}
		s.indexedAcks[relocAck] = struct{}{}
		registeredRelocAck = true
		if s.buildActive {
			s.buildExcludedManifests[segID] = struct{}{}
			for dstSeg := range deltas {
				s.buildExcludedManifests[dstSeg] = struct{}{}
			}
			for el := range eligDecs {
				s.buildModifiedElig[el] = struct{}{}
			}
		}
		// Pin WAL floor at the monotonic current AppliedWALSeq rather than the
		// historical relocated item WALSeq so compaction never pulls WALReclaimFloor backwards.
		pinWAL := s.storeMeta.AppliedWALSeq
		if pinWAL == 0 {
			pinWAL = preWAL
		}
		s.relocApplyingSrc[segID] = struct{}{}
		markedApplyingSrc = true
		s.recordDirtyApplyMetaLocked(pinWAL)
		if len(toDeleteCanceled) > 0 {
			s.recordExactDeleteApplyMetaLocked()
		}
		relocApplySeq = s.applySeq.Load()
		s.metaMu.Unlock()

		committedSurviving = surviving
		committedCanceled = toDeleteCanceled
		committedDeltas = deltas
		committedMetaSnap = metaSnap
		survivingCount = uint64(len(surviving))
		deletedCanceledCnt = uint64(len(toDeleteCanceled))

		var (
			oVal [OrderValLen]byte
			xVal [ExactItemValLen]byte
			eVal [EligibilityValLen]byte
			mKey [SegmentManifestKeyL]byte
			mVal [SegmentManifestValL]byte
		)
		for _, m := range surviving {
			ev := m.exactVal
			ev.Ref = m.newRef
			if m.ownsOrder {
				okBytes := EncodeOrderKey(&oKey, m.queueID, ev.AtMS, m.itemKey)
				ovBytes := EncodeOrderVal(&oVal, OrderValue{
					EnqueueSeq:  m.enqueueSeq,
					Attempt:     ev.Attempt,
					Flags:       ev.Flags,
					EncodedLen:  ev.EncodedLen,
					GroupIDHash: ev.GroupIDHash,
					Ref:         m.newRef,
				})
				if err := w.Set(okBytes, ovBytes); err != nil {
					return err
				}
				schedBytes += uint64(len(okBytes) + len(ovBytes))
			}

			xkBytes := EncodeExactItemKey(&xKey, m.queueID, m.itemKey, m.enqueueSeq)
			xvBytes := EncodeExactItemVal(&xVal, ev)
			if err := w.Set(xkBytes, xvBytes); err != nil {
				return err
			}
			exactBytes += uint64(len(xkBytes) + len(xvBytes))
		}
		for _, sc := range toDeleteCanceled {
			if sc.ownsOrder {
				if err := w.Delete(EncodeOrderKey(&oKey, sc.queueID, sc.atMS, sc.itemKey)); err != nil {
					return err
				}
			}
			if err := w.Delete(EncodeExactItemKey(&xKey, sc.queueID, sc.itemKey, sc.enqueueSeq)); err != nil {
				return err
			}
		}
		for el, dec := range eligDecs {
			snap := eligSnaps[el]
			if !snap.exists {
				continue
			}
			ekBytes := EncodeEligibilityKey(&eKey, el.atMS, el.queueID)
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
		if err := w.Delete(EncodeSegmentManifestKey(&mKey, segID)); err != nil {
			return err
		}
		for dstSeg, man := range mergedManifests {
			mk := EncodeSegmentManifestKey(&mKey, dstSeg)
			mv := EncodeSegmentManifestVal(&mVal, man)
			if err := w.Set(mk, mv); err != nil {
				return err
			}
			metaBytes += uint64(len(mk) + len(mv))
		}
		var smK [StoreMetaKeyLen]byte
		var smV [StoreMetaValLen]byte
		kMeta := EncodeStoreMetaKey(&smK)
		vMeta := EncodeStoreMetaVal(&smV, metaSnap)
		if err := w.Set(kMeta, vMeta); err != nil {
			return err
		}
		metaBytes += uint64(len(kMeta) + len(vMeta))
		if len(mergedManifests) > 0 {
			committedDstSegs = make(map[uint64]struct{}, len(mergedManifests))
			for dstSeg := range mergedManifests {
				committedDstSegs[dstSeg] = struct{}{}
			}
		}
		return nil
	}); err != nil {
		return RelocateResult{}, err
	}
	applyCommitted = true

	// Apply all in-memory manifest, count, backlog, filter, and remap updates
	// atomically under metaMu ONLY after Pebble Apply committed.
	s.metaMu.Lock()
	if registeredRelocAck {
		relocAck.committed = true
		delete(s.indexedAcks, relocAck)
		registeredRelocAck = false
	}
	delete(s.relocApplyingSrc, segID)
	markedApplyingSrc = false
	delete(s.manifests, segID)
	delete(s.dirtyManifests, segID)
	delete(s.sweptCancelSeq, segID)
	delete(s.segGroupFilter, segID)
	delete(s.segQueueFilter, segID)
	for _, sc := range committedCanceled {
		s.decDBCountsMetaLocked(sc.queueID, sc.groupIDHash, sc.flags)
		s.decBacklogMetaLocked(sc.queueID, sc.encodedLen)
	}
	for _, m := range committedSurviving {
		s.addSegFiltersMetaLocked(m.newRef.SegmentID, m.queueID, m.exactVal.GroupIDHash, m.exactVal.Flags)
	}
	for dstSeg, d := range committedDeltas {
		base, exists := s.manifests[dstSeg]
		s.manifests[dstSeg] = applyManifestDelta(base, exists, dstSeg, d)
		hadDef := s.drainDeferredManifestDecMetaLocked(dstSeg)
		if _, overlap := s.pendingIndexedAckDeltaMetaLocked(dstSeg); overlap {
			s.dirtyManifests[dstSeg] = struct{}{}
		} else if !hadDef && s.pendingSegCounts[dstSeg] == 0 && s.flushingSegCounts[dstSeg] == 0 {
			delete(s.dirtyManifests, dstSeg)
		}
		if dstSeg >= s.storeMeta.NextSegID {
			s.storeMeta.NextSegID = dstSeg + 1
		}
		// Mark dstSeg swept up to relocStartMaxCancel only when dstSeg did not
		// receive concurrent unswept writes from Spill/PutDirectCold.
		if _, shared := watcher.sharedDstSegs[dstSeg]; !shared &&
			s.pendingSegCounts[dstSeg] == 0 &&
			s.flushingSegCounts[dstSeg] == 0 &&
			s.cutRewriteSegCountMetaLocked(dstSeg) == 0 &&
			relocStartMaxCancel > s.sweptCancelSeq[dstSeg] {
			s.sweptCancelSeq[dstSeg] = relocStartMaxCancel
		}
	}
	if committedMetaSnap.NextSegID > s.storeMeta.NextSegID {
		s.storeMeta.NextSegID = committedMetaSnap.NextSegID
	}
	s.legacyStoreMeta = false
	// Record oldRef -> newRef remap atomically in the same metaMu critical
	// section as delete(s.manifests, segID) so concurrent pruneDeadRelocRemaps
	// never sees a transient gap where segID is absent from both maps.
	if len(committedSurviving) > 0 {
		byOffset := make(map[uint32]relocRemapEntry, len(committedSurviving))
		for _, m := range committedSurviving {
			byOffset[m.oldRef.Offset] = relocRemapEntry{
				oldLen: m.oldRef.Length,
				oldCRC: m.oldRef.CRC32C,
				newRef: m.newRef,
			}
		}
		dstSegs := make([]uint64, 0, len(committedDeltas))
		for dstSeg := range committedDeltas {
			dstSegs = append(dstSegs, dstSeg)
		}
		s.recordRelocRemapMetaLocked(segID, byOffset, dstSegs)
	}
	s.scanHeadGen++
	s.metaMu.Unlock()

	if deletedCanceledCnt > 0 {
		s.bloomDeletes.Add(deletedCanceledCnt)
	}
	s.statsSchedIndexBytes.Add(schedBytes)
	s.statsExactIndexBytes.Add(exactBytes)
	s.statsMetaIndexBytes.Add(metaBytes)

	// A delete that this relocation skipped can fail or remain in flight,
	// leaving its row referencing segID. Verify zero references before unlink.
	dead, err := s.proveSegmentDead(h.Info(), func(visit func(exactKey) error) error {
		for _, ek := range scanned {
			if err := visit(ek); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return RelocateResult{}, err
	}

	var recycled int
	if !dead {
		// GC will re-verify segID once its remaining references are gone.
	} else if deferFlush {
		// Capture applySeq AFTER proveSegmentDead so any Pebble delete that
		// landed between relocApplySeq and the dead proof is flushed before
		// FinalizeRecycledSegments unlinks segID.
		if postProofApplySeq := s.applySeq.Load(); postProofApplySeq > relocApplySeq {
			relocApplySeq = postProofApplySeq
		}
		// Defer physical unlink until the caller flushes Pebble and invokes
		// FinalizeRecycledSegments; keep h pinned so segID stays protected.
		s.metaMu.Lock()
		if !s.closed {
			s.pendingDeferredRecycles[segID] = deferredRecycle{
				segID:       segID,
				fileSize:    h.Info().FileSize,
				relocHandle: h,
				minApplySeq: relocApplySeq,
			}
			handedOffHandle = true
		}
		s.metaMu.Unlock()
	} else {
		if err := s.flushDirtyApplies(ctx); err != nil {
			return RelocateResult{}, err
		}

		// Step 5: Commit relocation and physically recycle eligible unpinned segments.
		if err := s.coldlog.CommitRelocate(h); err != nil {
			return RelocateResult{}, err
		}
		var deletedInReloc uint64
		if _, exists := s.coldlog.SegmentInfo(segID); !exists {
			deletedInReloc++
		}
		var rerr error
		recycled, rerr = s.coldlog.RecycleEligible()
		if rerr != nil {
			return RelocateResult{}, rerr
		}
		deletedInReloc += uint64(recycled)
		if deletedInReloc > 0 {
			s.statsRecycledSegments.Add(deletedInReloc)
		}
	}

	newIDs := make([]uint64, 0, len(newSegSet))
	for id := range newSegSet {
		newIDs = append(newIDs, id)
	}
	slices.Sort(newIDs)

	totalSkipped := skipped + extraSkipped
	s.statsRelocations.Add(1)
	s.statsRelocatedLive.Add(survivingCount)
	s.statsRelocatedSkipped.Add(totalSkipped)

	return RelocateResult{
		OldSegmentID:     segID,
		LiveItemsMoved:   survivingCount,
		SkippedItems:     totalSkipped,
		NewSegmentIDs:    newIDs,
		RecycledSegments: recycled,
	}, nil
}
