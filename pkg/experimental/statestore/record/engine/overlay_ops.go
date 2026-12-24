package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"sort"

	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
)

// --- Read Helpers with Non-Blocking Committed Overlay Merge ---

func (e *Engine) pinOverlayRecs(recs []*runOverlayRec) {
	for _, r := range recs {
		r.refs.Add(1)
	}
}

func (e *Engine) unpinOverlayRecs(recs []*runOverlayRec) {
	for _, r := range recs {
		e.releaseOverlayRec(r)
	}
}

// resolveOverlayPriorQueueRoute scans committed overlay records strictly
// preceding a zero-route MigrateRun to recover an immutable QueueRoutingKey
// established by an earlier overlay CreateRun or MigrateRun. If a DeleteRun
// intervenes (or a CreateRun established a zero route), needBase is false so
// the caller does not inherit a deleted/replaced RunIndex base's routing key.
func resolveOverlayPriorQueueRoute(prior []*runOverlayRec) (route [16]byte, needBase bool) {
	for i := len(prior) - 1; i >= 0; i-- {
		r := prior[i]
		if r.flags&ovFlagStructural == 0 {
			continue
		}
		switch r.subOp {
		case runWALOpDeleteRun:
			return [16]byte{}, false
		case runWALOpCreate:
			dec := r.decoded.payload.(*decodedWALCreateRun)
			return dec.Req.Meta.QueueRoutingKey, false
		case runWALOpMigrateRun:
			dec := r.decoded.payload.(*decodedWALMigrateRun)
			if dec.Req.Meta.QueueRoutingKey != ([16]byte{}) {
				return dec.Req.Meta.QueueRoutingKey, false
			}
		}
	}
	return [16]byte{}, true
}

// loadSectionsWithOverlay handles LoadSections when sp.overlay[id] has at least
// one committed record (chain.head.lsn <= c). Caller holds lifecycleMu.RLock(hint)
// and sp.mu.RLock(); this function ALWAYS releases sp.mu.RUnlock() before returning.
// Returns (snap, retry, err) where retry == true signals a stale ColdLoc retry.
func (e *Engine) loadSectionsWithOverlay(
	sp *indexSprig,
	slot uint32,
	ent *RunIndexEntry,
	found bool,
	id ulid.ULID,
	mask record.SectionMask,
	c uint64,
	hint uint32,
) (record.RecordSections, bool, error) {
	chain := sp.overlay[id]
	runLSN := e.readRunLSNLocked(c, chain)

	var recBuf [16]*runOverlayRec
	recs, lastStruct := e.collectCommittedOverlayLocked(sp, id, c, recBuf[:0])

	// Fast path: committed Delete at tail of structural ops -> ErrNotFound.
	if lastStruct >= 0 && recs[lastStruct].subOp == runWALOpDeleteRun {
		sp.mu.RUnlock()
		return record.RecordSections{}, false, record.ErrNotFound
	}

	// Fast path: committed Create or Migrate in overlay replaces base completely.
	if lastStruct >= 0 {
		m := &overlayRunModel{}
		if recs[lastStruct].subOp == runWALOpMigrateRun {
			dec := recs[lastStruct].decoded.payload.(*decodedWALMigrateRun)
			if dec.Req.Meta.QueueRoutingKey == ([16]byte{}) {
				priorRoute, needBase := resolveOverlayPriorQueueRoute(recs[:lastStruct])
				if priorRoute != ([16]byte{}) {
					m.meta.QueueRoutingKey = priorRoute
				} else if needBase && found && ent.IsLive() {
					if ent.TierState() == TierCold {
						coldLoc := e.slotColdLocLocked(ent, hint)
						e.pinOverlayRecs(recs[lastStruct:])
						sp.mu.RUnlock()
						defer e.unpinOverlayRecs(recs[lastStruct:])
						rawMeta, rErr := e.coldReadMetadata(coldLoc)
						if errors.Is(rErr, cold.ErrInvalidColdLoc) {
							if rErr = e.coldLocRetryErr(); rErr == nil {
								return record.RecordSections{}, true, nil
							}
						}
						if rErr != nil {
							return record.RecordSections{}, false, rErr
						}
						if cm, dErr := decodeColdMetaBytes(rawMeta.MetaBytes); dErr == nil {
							m.meta.QueueRoutingKey = cm.QueueRoutingKey
						}
						for i := lastStruct; i < len(recs); i++ {
							m.applyRec(recs[i])
						}
						if !m.live {
							return record.RecordSections{}, false, record.ErrNotFound
						}
						return m.toSections(mask, runLSN), false, nil
					} else if headChunk := e.slotHeadChunkLocked(ent, hint); headChunk != nil {
						m.meta.QueueRoutingKey = hotHeadQueueRoutingKey(headChunk)
					}
				}
			}
		}
		for i := lastStruct; i < len(recs); i++ {
			m.applyRec(recs[i])
		}
		sp.mu.RUnlock()
		if !m.live {
			return record.RecordSections{}, false, record.ErrNotFound
		}
		return m.toSections(mask, runLSN), false, nil
	}

	// Non-structural committed overlay ops on top of RunIndex base.
	if !found || !ent.IsLive() {
		sp.mu.RUnlock()
		return record.RecordSections{}, false, record.ErrNotFound
	}
	if mask == 0 {
		sp.mu.RUnlock()
		return record.RecordSections{RunLSN: runLSN}, false, nil
	}

	tier := ent.TierState()
	coldLoc := e.slotColdLocLocked(ent, hint)

	if tier == TierHot || (tier == TierFlushing && coldLoc.IsZero()) {
		m, err := e.loadBaseModelFromHotLocked(ent, hint)
		if err != nil {
			sp.mu.RUnlock()
			return record.RecordSections{}, false, err
		}
		for _, r := range recs {
			m.applyRec(r)
		}
		sp.mu.RUnlock()
		return m.toSections(mask, runLSN), false, nil
	}

	// TierCold or TierColdWithHotDelta: pin every collected overlay rec BEFORE
	// releasing sp.mu.RLock() so Apply cannot recycle rec.buf during cold I/O.
	var hotDelta *overlayRunModel
	if tier != TierCold {
		var err error
		hotDelta, err = e.loadBaseModelFromHotDeltaLocked(ent, hint)
		if err != nil {
			sp.mu.RUnlock()
			return record.RecordSections{}, false, err
		}
	}
	gen := ent.Generation
	e.pinOverlayRecs(recs)
	sp.mu.RUnlock()
	defer e.unpinOverlayRecs(recs)

	coldRun, err := e.coldReadRun(coldLoc)
	if errors.Is(err, cold.ErrInvalidColdLoc) {
		if err = e.coldLocRetryErr(); err == nil {
			return record.RecordSections{}, true, nil
		}
	}
	if err != nil {
		return record.RecordSections{}, false, err
	}

	var m *overlayRunModel
	if tier == TierCold {
		m, err = loadBaseModelFromColdOffLock(gen, coldRun)
		if err != nil {
			return record.RecordSections{}, false, err
		}
	} else {
		if err = mergeColdBaseIntoModel(hotDelta, coldRun); err != nil {
			return record.RecordSections{}, false, err
		}
		m = hotDelta
	}
	for _, r := range recs {
		m.applyRec(r)
	}
	return m.toSections(mask, runLSN), false, nil
}

// loadItemsByIDWithOverlay handles LoadItemsByID when sp.overlay[id] has at
// least one committed record. Caller holds sp.mu.RLock(); always releases it.
func (e *Engine) loadItemsByIDWithOverlay(
	sp *indexSprig,
	slot uint32,
	ent *RunIndexEntry,
	found bool,
	id ulid.ULID,
	itemIDs []string,
	c uint64,
	hint uint32,
) (map[string][]byte, bool, error) {
	var recBuf [16]*runOverlayRec
	recs, lastStruct := e.collectCommittedOverlayLocked(sp, id, c, recBuf[:0])

	out := make(map[string][]byte)
	if lastStruct >= 0 && recs[lastStruct].subOp == runWALOpDeleteRun {
		sp.mu.RUnlock()
		return out, false, nil
	}

	if lastStruct >= 0 {
		m := &overlayRunModel{}
		for i := lastStruct; i < len(recs); i++ {
			m.applyRec(recs[i])
		}
		sp.mu.RUnlock()
		if !m.live {
			return out, false, nil
		}
		for _, sid := range itemIDs {
			if data, ok := m.items[sid]; ok {
				out[sid] = bytes.Clone(data)
			}
		}
		return out, false, nil
	}

	if !found || !ent.IsLive() {
		sp.mu.RUnlock()
		return out, false, nil
	}

	// Fast path when committed overlay contains no InboxOp (only SaveStep/Meta/etc.):
	// check overlay SaveSteps first, then query RunIndex/cold only for missing IDs.
	hasInbox := false
	for _, r := range recs {
		if r.flags&ovFlagInboxOp != 0 {
			hasInbox = true
			break
		}
	}
	if !hasInbox {
		// Search ONLY the filtered committed slice recs (skipUpTo < lsn <= c,
		// lastStruct == -1) in forward order to preserve first-write-wins
		// semantics and never consult uncommitted or fuzzy-superseded records.
		var missing []string
		if len(recs) > runOverlayStepIdxThreshold && len(itemIDs) > 2 {
			ovSteps := make(map[string][]byte, len(recs))
			for _, r := range recs {
				if r.flags&ovFlagSaveStep != 0 {
					if _, seen := ovSteps[r.stepID]; !seen {
						ovSteps[r.stepID] = r.stepData
					}
				}
			}
			for _, sid := range itemIDs {
				if data, ok := ovSteps[sid]; ok {
					out[sid] = bytes.Clone(data)
				} else {
					missing = append(missing, sid)
				}
			}
		} else {
			for _, sid := range itemIDs {
				var hit *runOverlayRec
				for _, r := range recs {
					if r.flags&ovFlagSaveStep != 0 && r.stepID == sid {
						hit = r
						break
					}
				}
				if hit != nil {
					out[sid] = bytes.Clone(hit.stepData)
				} else {
					missing = append(missing, sid)
				}
			}
		}
		if len(missing) == 0 {
			sp.mu.RUnlock()
			return out, false, nil
		}
		tier := ent.TierState()
		coldLoc := e.slotColdLocLocked(ent, hint)
		if tier == TierHot || (tier == TierFlushing && coldLoc.IsZero()) {
			_, headChunk, err := e.hotHeadLocked(ent, hint)
			if err != nil {
				sp.mu.RUnlock()
				return nil, false, err
			}
			hdr, err := decodeHotRunHeader(headChunk)
			if err != nil {
				sp.mu.RUnlock()
				return nil, false, err
			}
			for _, sid := range missing {
				data, exists, err := e.lookupStepDataLocked(headChunk, &hdr, sid, hint)
				if err != nil {
					sp.mu.RUnlock()
					return nil, false, err
				}
				if exists {
					out[sid] = bytes.Clone(data)
				}
			}
			sp.mu.RUnlock()
			return out, false, nil
		}
		if tier == TierCold {
			sp.mu.RUnlock()
			coldRes, err := e.loadColdStepsWithIDs(coldLoc, missing)
			if errors.Is(err, cold.ErrInvalidColdLoc) {
				if err = e.coldLocRetryErr(); err == nil {
					return nil, true, nil
				}
			}
			if err != nil {
				return nil, false, err
			}
			for k, v := range coldRes {
				out[k] = v
			}
			return out, false, nil
		}
		// TierColdWithHotDelta
		_, headChunk, err := e.hotHeadLocked(ent, hint)
		if err != nil {
			sp.mu.RUnlock()
			return nil, false, err
		}
		hdr, err := decodeHotRunHeader(headChunk)
		if err != nil {
			sp.mu.RUnlock()
			return nil, false, err
		}
		var coldMissing []string
		for _, sid := range missing {
			data, exists, err := e.lookupStepDataLocked(headChunk, &hdr, sid, hint)
			if err != nil {
				sp.mu.RUnlock()
				return nil, false, err
			}
			if exists {
				out[sid] = bytes.Clone(data)
			} else {
				coldMissing = append(coldMissing, sid)
			}
		}
		sp.mu.RUnlock()
		if len(coldMissing) == 0 {
			return out, false, nil
		}
		coldRes, err := e.loadColdStepsWithIDs(coldLoc, coldMissing)
		if errors.Is(err, cold.ErrInvalidColdLoc) {
			if err = e.coldLocRetryErr(); err == nil {
				return nil, true, nil
			}
		}
		if err != nil {
			return nil, false, err
		}
		for k, v := range coldRes {
			out[k] = v
		}
		return out, false, nil
	}

	// InboxOp present in committed overlay: fold full model to include mailbox cut items.
	tier := ent.TierState()
	coldLoc := e.slotColdLocLocked(ent, hint)
	if tier == TierHot || (tier == TierFlushing && coldLoc.IsZero()) {
		m, err := e.loadBaseModelFromHotLocked(ent, hint)
		if err != nil {
			sp.mu.RUnlock()
			return nil, false, err
		}
		for _, r := range recs {
			m.applyRec(r)
		}
		sp.mu.RUnlock()
		for _, sid := range itemIDs {
			if data, ok := m.items[sid]; ok {
				out[sid] = bytes.Clone(data)
			}
		}
		return out, false, nil
	}

	var hotDelta *overlayRunModel
	if tier != TierCold {
		var err error
		hotDelta, err = e.loadBaseModelFromHotDeltaLocked(ent, hint)
		if err != nil {
			sp.mu.RUnlock()
			return nil, false, err
		}
	}
	gen := ent.Generation
	e.pinOverlayRecs(recs)
	sp.mu.RUnlock()
	defer e.unpinOverlayRecs(recs)

	coldRun, err := e.coldReadRun(coldLoc)
	if errors.Is(err, cold.ErrInvalidColdLoc) {
		if err = e.coldLocRetryErr(); err == nil {
			return nil, true, nil
		}
	}
	if err != nil {
		return nil, false, err
	}
	var m *overlayRunModel
	if tier == TierCold {
		m, err = loadBaseModelFromColdOffLock(gen, coldRun)
		if err != nil {
			return nil, false, err
		}
	} else {
		if err = mergeColdBaseIntoModel(hotDelta, coldRun); err != nil {
			return nil, false, err
		}
		m = hotDelta
	}
	for _, r := range recs {
		m.applyRec(r)
	}
	for _, sid := range itemIDs {
		if data, ok := m.items[sid]; ok {
			out[sid] = bytes.Clone(data)
		}
	}
	return out, false, nil
}

// recordExistsCommittedLocked returns whether id is live in the committed view
// (RunIndex + committed overlay entries <= c) while holding sp.mu.
func (e *Engine) recordExistsCommittedLocked(sp *indexSprig, ent *RunIndexEntry, found bool, id ulid.ULID, c uint64) bool {
	if sp.overlay != nil {
		if chain := sp.overlay[id]; chain != nil && chain.structCount > 0 && chain.head != nil && chain.head.lsn <= c {
			skipUpTo := e.catchupColdFlushedForRun(id)
			var lastStruct *runOverlayRec
			for cur := chain.head; cur != nil && cur.lsn <= c; cur = cur.runNext {
				if skipUpTo > 0 && cur.lsn <= skipUpTo {
					continue
				}
				if cur.flags&ovFlagStructural != 0 {
					lastStruct = cur
				}
			}
			if lastStruct != nil {
				return lastStruct.subOp != runWALOpDeleteRun
			}
		}
	}
	return found && ent.IsLive()
}

// --- Primary Overlay Write Paths (All 14 Operations) ---

func (e *Engine) buildDecodedFromPayload(payload []byte) (decodedWALRecord, error) {
	term := uint64(0)
	if e.rt != nil {
		term = e.rt.Term()
	}
	return decodeWALRecord(wal.Record{
		Type:    wal.RecRunOp,
		ShardID: e.shardID,
		Term:    term,
		Payload: payload,
	})
}

func (e *Engine) makePrimaryOverlayRecFromEncoded(payload []byte, subOp uint8, runID ulid.ULID, flags uint8) (*runOverlayRec, error) {
	cost := runOverlayPayloadCost(len(payload))
	if err := e.checkOverlayBudget(cost, flags&ovFlagBypassAdmission != 0); err != nil {
		return nil, err
	}
	// payload is already a freshly allocated owned byte slice; keep buf == nil
	// so StageWithHook (which takes ownership of payload for hooks/tail) can
	// never alias a recycled runOBuf.
	rec, err := e.allocOverlayRec(payload, false, 2)
	if err != nil {
		return nil, err
	}
	d, err := e.buildDecodedFromPayload(rec.payload)
	if err != nil {
		e.releaseOverlayRec(rec)
		e.releaseOverlayRec(rec)
		return nil, err
	}
	rec.decoded = d
	rec.subOp = subOp
	rec.runID = runID
	rec.flags = flags
	return rec, nil
}

func (e *Engine) createRecordOverlay(
	ctx context.Context,
	req record.CreateRecordReq,
	id ulid.ULID,
	lockStripe uint32,
	mut *mutationTelemetry,
) (record.RecordSections, error) {
	if err := e.checkPrimaryOverlayEntry(false); err != nil {
		return record.RecordSections{}, err
	}

	evts := req.Events
	if evts == nil {
		evts = [][]byte{}
	}
	eventSize := req.EventSize
	if eventSize <= 0 {
		for _, raw := range evts {
			eventSize += len(raw)
		}
	}
	if uint64(eventSize) > math.MaxUint32 {
		return record.RecordSections{}, ErrChunkTooLarge
	}
	encodedEvents, err := encodeEvents(evts)
	if err != nil {
		return record.RecordSections{}, err
	}

	nowMS := e.clock.NowMS()
	idemExpiresAtMS := nowMS + e.keyTTL.Milliseconds()

	var localKeyBuf [4]record.Key128
	localKeys := dedupLocalKeys(localKeyBuf[:0], req.Keys.LocalKeys)

	var metaAuxScratch [256]byte
	metaAux, err := encodeMetaAuxInto(metaAuxScratch[:0], req.Meta.Body, metaAuxKeys{
		LocalKeys:       localKeys,
		GlobalKey:       req.Keys.GlobalKey,
		IdemExpiresAtMS: idemExpiresAtMS,
	})
	if err != nil {
		return record.RecordSections{}, err
	}

	var itemInputs map[string][]byte
	stateSize := int64(eventSize)
	if len(req.ItemInputs) > 0 {
		itemInputs = make(map[string][]byte, len(req.ItemInputs))
		for _, it := range req.ItemInputs {
			if prev, dup := itemInputs[it.ID]; dup {
				stateSize -= int64(len(prev))
			}
			itemInputs[it.ID] = it.Data
			stateSize += int64(len(it.Data))
		}
	}
	var encodedStepInputs []byte
	if len(itemInputs) > 0 {
		encodedStepInputs, err = encodeStepInputs(itemInputs)
		if err != nil {
			return record.RecordSections{}, err
		}
	}

	var items []record.KeyedBlob
	if len(req.Items) > 0 {
		items = make([]record.KeyedBlob, 0, len(req.Items))
		seenItems := make(map[string]int, len(req.Items))
		for _, it := range req.Items {
			if len(it.ID) > math.MaxUint16 {
				return record.RecordSections{}, fmt.Errorf("engine: itemID length %d exceeds uint16", len(it.ID))
			}
			if prevIdx, dup := seenItems[it.ID]; dup {
				stateSize -= int64(len(items[prevIdx].Data))
				items[prevIdx].Data = it.Data
				items[prevIdx].Tag = it.Tag
				stateSize += int64(len(it.Data))
				continue
			}
			if prevIn, hadIn := itemInputs[it.ID]; hadIn {
				stateSize -= int64(len(prevIn))
			}
			seenItems[it.ID] = len(items)
			items = append(items, it)
			stateSize += int64(len(it.Data))
		}
	}
	if stateSize < 0 || stateSize > math.MaxUint32 {
		return record.RecordSections{}, fmt.Errorf("engine: invalid StateSize %d", stateSize)
	}

	hdr := hotRunHeader{
		UserFlags:       req.Meta.UserFlags,
		RunID:           id,
		AuxVersion:      req.Meta.AuxVersion,
		MetadataSize:    req.Meta.MetaSize,
		EventSize:       uint32(eventSize),
		StateSize:       uint32(stateSize),
		StepCount:       uint32(len(items)),
		QueueRoutingKey: req.Meta.QueueRoutingKey,
	}
	if req.Meta.StartedAtSet {
		hdr.StartedAtMS = req.Meta.StartedAtMS
		hdr.Flags |= hdrFlagStartedAtSet
	}
	if req.Meta.QueueRoutingKey != ([16]byte{}) {
		hdr.Flags |= hdrFlagHasQueueRoute
	}

	var (
		cachedColdLoc cold.ColdLoc
		cachedColdRun *cold.ColdRunData
	)
	const existingMask = record.SectionMeta | record.SectionOrder | record.SectionEvents | record.SectionItems

	for {
		if err := e.checkPrimaryOverlayEntry(false); err != nil {
			return record.RecordSections{}, err
		}
		sp, bi, ok := e.index.tryLockSprig(id)
		if !ok {
			return record.RecordSections{}, ErrEngineClosed
		}
		c := e.overlayCommittedLSN()
		resetGen := e.overlayResetGen()
		var chain *runOverlayChain
		if sp.overlay != nil {
			chain = sp.overlay[id]
		}
		if waitLSN := waitLSNForAnyUncommitted(chain, c); waitLSN > 0 {
			if err := e.waitOverlayCommittedSinceReset(ctx, lockStripe, sp, waitLSN, resetGen); err != nil {
				return record.RecordSections{}, err
			}
			continue
		}

		slot, ent, found := sp.findLocked(bi, id)
		m, needColdLoc, err := e.loadCommittedModelLocked(sp, slot, ent, found, id, c, lockStripe, cachedColdLoc, cachedColdRun)
		if err != nil {
			sp.mu.Unlock()
			return record.RecordSections{}, err
		}
		if !needColdLoc.IsZero() {
			sp.mu.Unlock()
			cr, rErr := e.coldReadRun(needColdLoc)
			if rErr != nil {
				if errors.Is(rErr, cold.ErrInvalidColdLoc) {
					if rErr = e.coldLocRetryErr(); rErr == nil {
						continue
					}
				}
				return record.RecordSections{}, rErr
			}
			cachedColdLoc = needColdLoc
			cachedColdRun = cr
			continue
		}

		curSec := uint32(max(e.clock.NowMS()/1000, 0))
		if m.live {
			sec := m.toSections(existingMask, 0)
			sp.mu.Unlock()
			return sec, record.ErrAlreadyExists
		}
		reuseSlot := NilSlot
		if m.tombstoned {
			expired := curSec >= m.tombTouchSec && curSec-m.tombTouchSec >= e.index.tombstoneTTLSec
			canReclaim := true
			if found && ent.TierState() == TierTombstone && e.userCanReclaimTomb != nil {
				canReclaim = e.userCanReclaimTomb(slot, ent)
			}
			if !expired || !canReclaim {
				sp.mu.Unlock()
				return record.RecordSections{TombstoneID: id}, record.ErrTombstoned
			}
			if found && ent.TierState() == TierTombstone {
				reuseSlot = slot
			}
		}

		// Soft-pressure & fixed-capacity admission check (same contract as direct path).
		// Account for already-staged overlay Creates targeting this sprig that have
		// not yet materialized into RunIndex slots so concurrent/pipelined Creates
		// cannot overshoot the soft watermark during Apply.
		if reuseSlot == NilSlot && e.index.SoftPressure() {
			pendingCreates := 0
			for ovID, ovChain := range sp.overlay {
				if ovChain == nil || ovChain.structCount == 0 {
					continue
				}
				biOv := sp.bucketForID(ovID)
				if _, _, inIdx := sp.findLocked(biOv, ovID); inIdx {
					continue
				}
				for r := ovChain.head; r != nil; r = r.runNext {
					if r.subOp == runWALOpCreate || r.subOp == runWALOpMigrateRun {
						pendingCreates++
						break
					}
				}
			}
			freeSlots := 0
			if int(sp.bumpSlot) < len(sp.entries) {
				freeSlots += len(sp.entries) - int(sp.bumpSlot)
			}
			for cur := sp.freeHead; cur != NilSlot && freeSlots <= pendingCreates; cur = sp.entries[cur].NextSlot() {
				freeSlots++
			}
			if freeSlots <= pendingCreates && sp.tombHead != NilSlot {
				sp.reclaimExpiredLocked(curSec, e.index.tombstoneTTLSec, maxTombReclaimPerAlloc, true)
				freeSlots = 0
				if int(sp.bumpSlot) < len(sp.entries) {
					freeSlots += len(sp.entries) - int(sp.bumpSlot)
				}
				for cur := sp.freeHead; cur != NilSlot && freeSlots <= pendingCreates; cur = sp.entries[cur].NextSlot() {
					freeSlots++
				}
			}
			if e.index.SoftPressure() && freeSlots <= pendingCreates {
				if _, needBytes, growOK := sp.growTargetLocked(); !growOK || needBytes > 0 {
					e.index.budget.RecordSoftReject()
					sp.mu.Unlock()
					return record.RecordSections{}, ErrIndexBudgetSoftLimit
				}
			}
		}

		newGen := e.nextGenAboveColdTombstones(nil, id, m.gen)
		payload, encErr := encodeWALCreateRun(nowMS, id, &hdr, metaAux, encodedEvents, encodedStepInputs, items, newGen)
		if encErr != nil {
			sp.mu.Unlock()
			return record.RecordSections{}, encErr
		}
		rec, recErr := e.makePrimaryOverlayRecFromEncoded(payload, runWALOpCreate, id, ovFlagStructural)
		if recErr != nil {
			sp.mu.Unlock()
			return record.RecordSections{}, recErr
		}
		finishErr := func() error {
			stagedInQ := false
			defer func() {
				if !stagedInQ {
					e.releaseOverlayRec(rec) // drop overlay ref
				}
				e.releaseOverlayRec(rec) // drop caller ref
			}()
			var stageRes primaryOverlayStageResult
			var stageErr error
			stageRes, stagedInQ, stageErr = e.stageOverlayRecLocked(ctx, sp, rec, false)
			sp.mu.Unlock()
			if stageErr != nil {
				return stageErr
			}
			return e.finishOverlayRec(ctx, stageRes, mut)
		}()
		if finishErr != nil {
			return record.RecordSections{}, finishErr
		}

		var bodyCopy []byte
		if len(req.Meta.Body) > 0 {
			bodyCopy = append([]byte(nil), req.Meta.Body...)
		}
		rm := record.RecordMeta{
			ID:              id,
			Body:            bodyCopy,
			MetaSize:        hdr.MetadataSize,
			AuxVersion:      hdr.AuxVersion,
			UserFlags:       hdr.UserFlags,
			StartedAtSet:    hdr.Flags&hdrFlagStartedAtSet != 0,
			StartedAtMS:     hdr.StartedAtMS,
			EventSize:       int(hdr.EventSize),
			StateSize:       int(hdr.StateSize),
			StepCount:       int(hdr.StepCount),
			QueueRoutingKey: hdr.QueueRoutingKey,
		}
		var order []string
		if len(items) == 0 {
			order = []string{}
		} else {
			order = make([]string, len(items))
			for i, it := range items {
				order[i] = it.ID
			}
		}
		var mergedItems map[string][]byte
		if len(itemInputs) == 0 && len(items) == 0 {
			mergedItems = map[string][]byte{}
		} else {
			mergedItems = make(map[string][]byte, len(itemInputs)+len(items))
			for k, rawIn := range itemInputs {
				inBytes := rawIn
				if len(inBytes) == 0 {
					inBytes = []byte("null")
				}
				wrapped := make([]byte, 0, len(inBytes)+10)
				wrapped = append(wrapped, `{"input":`...)
				wrapped = append(wrapped, inBytes...)
				wrapped = append(wrapped, '}')
				mergedItems[k] = wrapped
			}
			for _, it := range items {
				mergedItems[it.ID] = it.Data
			}
		}
		return record.RecordSections{
			Meta:   rm,
			Events: evts,
			Items:  mergedItems,
			Order:  order,
		}, nil
	}
}

func (e *Engine) saveStepOverlay(
	ctx context.Context,
	id ulid.ULID,
	stepID string,
	data []byte,
	metaSizeDelta int64,
	itemTag string,
	hint uint32,
	mut *mutationTelemetry,
) (bool, error) {
	if err := e.checkPrimaryOverlayEntry(false); err != nil {
		return false, err
	}
	nowMS := e.clock.NowMS()

	// Pre-encode SaveStep WAL payload OUTSIDE sp.mu.
	// When backed by shard.Runtime (e.partHost == nil), StageWithHook takes
	// ownership of the payload slice for hooks/tail, so encode directly into an
	// owned slice (buf == nil) to prevent runOBuf pool aliasing. Under
	// PartitionHost (which copies into group WAL), use pooled runOBuf.
	var (
		buf         *runOBuf
		payloadView []byte
		dataView    []byte
		err         error
	)
	if e.partHost != nil {
		buf, payloadView, dataView, err = encodeWALSaveStepIntoBuf(nowMS, id, stepID, data, metaSizeDelta, itemTag)
	} else {
		payloadView, dataView, err = encodeWALSaveStepOwned(nowMS, id, stepID, data, metaSizeDelta, itemTag)
	}
	if err != nil {
		return false, err
	}
	cost := runOverlayPayloadCost(len(payloadView))
	if err := e.checkOverlayBudget(cost, false); err != nil {
		if buf != nil {
			putRunBuf(buf)
		}
		return false, err
	}

	term := uint64(0)
	if e.rt != nil {
		term = e.rt.Term()
	}
	rec := e.allocOverlayRecWithBuf(buf, payloadView, 2)
	rec.subOp = runWALOpSaveStep
	rec.runID = id
	rec.flags = ovFlagSaveStep
	rec.stepID = stepID
	rec.stepData = dataView
	decPayload := &decodedWALSaveStep{
		NowMS:             nowMS,
		ID:                id,
		StepID:            stepID,
		Data:              dataView,
		MetadataSizeDelta: metaSizeDelta,
		ItemTag:           itemTag,
	}
	rec.decoded = decodedWALRecord{
		rec: wal.Record{
			Type:    wal.RecRunOp,
			ShardID: e.shardID,
			Term:    term,
		},
		subOp:   runWALOpSaveStep,
		runID:   id,
		hasRun:  true,
		payload: decPayload,
	}

	stagedInQ := false
	defer func() {
		if !stagedInQ {
			e.releaseOverlayRec(rec) // drop overlay ref if never staged
		}
		e.releaseOverlayRec(rec) // drop caller ref
	}()

	var (
		cachedColdLoc cold.ColdLoc
		cachedColdRun *cold.ColdRunData
	)

	for {
		if err := e.checkPrimaryOverlayEntry(false); err != nil {
			return false, err
		}
		sp, bi, ok := e.index.tryLockSprig(id)
		if !ok {
			return false, ErrEngineClosed
		}
		c := e.overlayCommittedLSN()
		resetGen := e.overlayResetGen()
		var chain *runOverlayChain
		if sp.overlay != nil {
			chain = sp.overlay[id]
		}

		// Fast path: no structural, pending-mutating, or mailbox ops in chain,
		// and base run is TierHot (or first-time TierFlushing). Zero heap allocs!
		fastChain := chain == nil || (chain.structCount == 0 && chain.pendingMutCount == 0 && chain.inboxOpCount == 0)
		slot, ent, found := sp.findLocked(bi, id)

		if fastChain && found && ent.IsLive() {
			tier := ent.TierState()
			coldLoc := e.slotColdLocLocked(ent, hint)
			if tier == TierHot || (tier == TierFlushing && coldLoc.IsZero()) {
				_, headChunk, hErr := e.hotHeadLocked(ent, hint)
				if hErr != nil {
					sp.mu.Unlock()
					return false, hErr
				}
				hdr, dErr := decodeHotRunHeader(headChunk)
				if dErr != nil {
					sp.mu.Unlock()
					return false, dErr
				}

				if waitLSN := waitLSNForSaveStep(chain, c, stepID, int64(hdr.StateSize), len(data)); waitLSN > 0 {
					if err := e.waitOverlayCommittedSinceReset(ctx, hint, sp, waitLSN, resetGen); err != nil {
						return false, err
					}
					continue
				}

				// Check committed overlay SaveSteps for same stepID (O(1) via stepIdx when > 8).
				if dup := chain.findSaveStepLocked(stepID); dup != nil && dup.lsn <= c {
					eq := bytes.Equal(dup.stepData, data)
					hasPend := hdr.PendingCount > 0
					sp.mu.Unlock()
					if eq {
						return hasPend, record.ErrIdempotentItem
					}
					return false, record.ErrDuplicateItem
				}

				// Check base hot slab for same stepID.
				if existingData, exists, lErr := e.lookupStepDataLocked(headChunk, &hdr, stepID, hint); lErr != nil {
					sp.mu.Unlock()
					return false, lErr
				} else if exists {
					eq := bytes.Equal(existingData, data)
					hasPend := hdr.PendingCount > 0
					sp.mu.Unlock()
					if eq {
						return hasPend, record.ErrIdempotentItem
					}
					return false, record.ErrDuplicateItem
				}

				// Compute committed StateSize delta (accounting for committed overlay steps + step input).
				baseSize := int64(hdr.StateSize)
				if chain != nil {
					for cur := chain.head; cur != nil && cur.lsn <= c; cur = cur.runNext {
						if cur.flags&ovFlagSaveStep != 0 {
							baseSize += int64(len(cur.stepData))
							if hdr.StepInputsHandle != InvalidHandle {
								if inLen, hadIn, _ := lookupStepInputLen(e.alloc, hdr.StepInputsHandle, cur.stepID, hint); hadIn {
									baseSize -= int64(inLen)
								}
							}
						}
					}
				}
				deltaSize := int64(len(data))
				if hdr.StepInputsHandle != InvalidHandle {
					prevInLen, hadInput, inErr := lookupStepInputLen(e.alloc, hdr.StepInputsHandle, stepID, hint)
					if inErr != nil {
						sp.mu.Unlock()
						return false, inErr
					}
					if hadInput {
						deltaSize -= int64(prevInLen)
					}
				}
				if baseSize+deltaSize > math.MaxUint32 {
					sp.mu.Unlock()
					return false, ErrChunkTooLarge
				}

				// Compute HasPending & whether this SaveStep mutates Pending.
				hasPending := false
				rec.flags = ovFlagSaveStep
				if hdr.PendingCount > 0 {
					inPend, pErr := e.isPendingLocked(headChunk, &hdr, stepID, hint)
					if pErr != nil {
						sp.mu.Unlock()
						return false, pErr
					}
					if inPend {
						rec.flags |= ovFlagPendingMut
						hasPending = hdr.PendingCount > 1
					} else {
						hasPending = true
					}
				}

				var stageRes primaryOverlayStageResult
				stageRes, stagedInQ, err = e.stageOverlayRecLocked(ctx, sp, rec, false)
				sp.mu.Unlock()
				if err != nil {
					return false, err
				}
				if err := e.finishOverlayRec(ctx, stageRes, mut); err != nil {
					return false, err
				}
				return hasPending, nil
			}
		}

		// General path (structural/pending/mailbox ops in overlay, absent run, or cold/delta base).
		if waitLSN := waitLSNForSaveStep(chain, c, stepID, 0, len(data)); waitLSN > 0 {
			if err := e.waitOverlayCommittedSinceReset(ctx, hint, sp, waitLSN, resetGen); err != nil {
				return false, err
			}
			continue
		}

		m, needColdLoc, err := e.loadCommittedModelLocked(sp, slot, ent, found, id, c, hint, cachedColdLoc, cachedColdRun)
		if err != nil {
			sp.mu.Unlock()
			return false, err
		}
		if !needColdLoc.IsZero() {
			sp.mu.Unlock()
			cr, rErr := e.coldReadRun(needColdLoc)
			if rErr != nil {
				if errors.Is(rErr, cold.ErrInvalidColdLoc) {
					if rErr = e.coldLocRetryErr(); rErr == nil {
						continue
					}
				}
				return false, rErr
			}
			cachedColdLoc = needColdLoc
			cachedColdRun = cr
			continue
		}

		// Re-check StateSize overflow against uncommitted SaveSteps using exact m.meta.StateSize.
		if waitLSN := waitLSNForSaveStep(chain, c, stepID, int64(m.meta.StateSize), len(data)); waitLSN > 0 {
			if err := e.waitOverlayCommittedSinceReset(ctx, hint, sp, waitLSN, resetGen); err != nil {
				return false, err
			}
			continue
		}

		if !m.live {
			sp.mu.Unlock()
			return false, record.ErrNotFound
		}
		if existing, exists := m.items[stepID]; exists {
			hasPend := len(m.pending) > 0
			eq := bytes.Equal(existing, data)
			sp.mu.Unlock()
			if eq {
				return hasPend, record.ErrIdempotentItem
			}
			return false, record.ErrDuplicateItem
		}
		deltaSize := int64(len(data))
		if prevIn, hadIn := m.itemInputs[stepID]; hadIn {
			deltaSize -= int64(len(prevIn))
		}
		if int64(m.meta.StateSize)+deltaSize > math.MaxUint32 {
			sp.mu.Unlock()
			return false, ErrChunkTooLarge
		}

		rec.flags = ovFlagSaveStep
		if m.isPending(stepID) {
			rec.flags |= ovFlagPendingMut
			m.removePending(stepID)
		}
		hasPending := len(m.pending) > 0

		var stageRes primaryOverlayStageResult
		stageRes, stagedInQ, err = e.stageOverlayRecLocked(ctx, sp, rec, false)
		sp.mu.Unlock()
		if err != nil {
			return false, err
		}
		if err := e.finishOverlayRec(ctx, stageRes, mut); err != nil {
			return false, err
		}
		return hasPending, nil
	}
}

func (e *Engine) updateRecordMetaOverlay(ctx context.Context, id ulid.ULID, patch record.MetaPatch, hint uint32, mut *mutationTelemetry) error {
	if err := e.checkPrimaryOverlayEntry(false); err != nil {
		return err
	}
	nowMS := e.clock.NowMS()
	payload, err := encodeWALUpdateMeta(nowMS, id, patch)
	if err != nil {
		return err
	}
	rec, err := e.makePrimaryOverlayRecFromEncoded(payload, runWALOpUpdateMeta, id, 0)
	if err != nil {
		return err
	}
	stagedInQ := false
	defer func() {
		if !stagedInQ {
			e.releaseOverlayRec(rec)
		}
		e.releaseOverlayRec(rec)
	}()

	for {
		if err := e.checkPrimaryOverlayEntry(false); err != nil {
			return err
		}
		sp, bi, ok := e.index.tryLockSprig(id)
		if !ok {
			return ErrEngineClosed
		}
		c := e.overlayCommittedLSN()
		resetGen := e.overlayResetGen()
		var chain *runOverlayChain
		if sp.overlay != nil {
			chain = sp.overlay[id]
		}
		if waitLSN := waitLSNForStructuralOnly(chain, c); waitLSN > 0 {
			if err := e.waitOverlayCommittedSinceReset(ctx, hint, sp, waitLSN, resetGen); err != nil {
				return err
			}
			continue
		}
		_, ent, found := sp.findLocked(bi, id)
		if !e.recordExistsCommittedLocked(sp, ent, found, id, c) {
			sp.mu.Unlock()
			return record.ErrNotFound
		}
		var stageRes primaryOverlayStageResult
		stageRes, stagedInQ, err = e.stageOverlayRecLocked(ctx, sp, rec, false)
		sp.mu.Unlock()
		if err != nil {
			return err
		}
		return e.finishOverlayRec(ctx, stageRes, mut)
	}
}

func (e *Engine) incrementMetaSizeOverlay(ctx context.Context, id ulid.ULID, delta int64, hint uint32, mut *mutationTelemetry) error {
	if err := e.checkPrimaryOverlayEntry(false); err != nil {
		return err
	}
	nowMS := e.clock.NowMS()
	payload := encodeWALIncrementMetaSize(nowMS, id, delta)
	rec, err := e.makePrimaryOverlayRecFromEncoded(payload, runWALOpIncrementMetaSize, id, 0)
	if err != nil {
		return err
	}
	stagedInQ := false
	defer func() {
		if !stagedInQ {
			e.releaseOverlayRec(rec)
		}
		e.releaseOverlayRec(rec)
	}()

	for {
		if err := e.checkPrimaryOverlayEntry(false); err != nil {
			return err
		}
		sp, bi, ok := e.index.tryLockSprig(id)
		if !ok {
			return ErrEngineClosed
		}
		c := e.overlayCommittedLSN()
		resetGen := e.overlayResetGen()
		var chain *runOverlayChain
		if sp.overlay != nil {
			chain = sp.overlay[id]
		}
		if waitLSN := waitLSNForStructuralOnly(chain, c); waitLSN > 0 {
			if err := e.waitOverlayCommittedSinceReset(ctx, hint, sp, waitLSN, resetGen); err != nil {
				return err
			}
			continue
		}
		_, ent, found := sp.findLocked(bi, id)
		if !e.recordExistsCommittedLocked(sp, ent, found, id, c) {
			sp.mu.Unlock()
			return record.ErrNotFound
		}
		var stageRes primaryOverlayStageResult
		stageRes, stagedInQ, err = e.stageOverlayRecLocked(ctx, sp, rec, false)
		sp.mu.Unlock()
		if err != nil {
			return err
		}
		return e.finishOverlayRec(ctx, stageRes, mut)
	}
}

func (e *Engine) setPendingOverlay(ctx context.Context, id ulid.ULID, pending []string, hint uint32, mut *mutationTelemetry) error {
	if err := e.checkPrimaryOverlayEntry(false); err != nil {
		return err
	}
	if _, _, err := encodePendingSet(pending); err != nil {
		return err
	}
	nowMS := e.clock.NowMS()
	payload, err := encodeWALSavePending(nowMS, id, pending)
	if err != nil {
		return err
	}
	rec, err := e.makePrimaryOverlayRecFromEncoded(payload, runWALOpSavePending, id, ovFlagPendingMut)
	if err != nil {
		return err
	}
	stagedInQ := false
	defer func() {
		if !stagedInQ {
			e.releaseOverlayRec(rec)
		}
		e.releaseOverlayRec(rec)
	}()

	for {
		if err := e.checkPrimaryOverlayEntry(false); err != nil {
			return err
		}
		sp, bi, ok := e.index.tryLockSprig(id)
		if !ok {
			return ErrEngineClosed
		}
		c := e.overlayCommittedLSN()
		resetGen := e.overlayResetGen()
		var chain *runOverlayChain
		if sp.overlay != nil {
			chain = sp.overlay[id]
		}
		if waitLSN := waitLSNForStructuralOnly(chain, c); waitLSN > 0 {
			if err := e.waitOverlayCommittedSinceReset(ctx, hint, sp, waitLSN, resetGen); err != nil {
				return err
			}
			continue
		}
		_, ent, found := sp.findLocked(bi, id)
		if !e.recordExistsCommittedLocked(sp, ent, found, id, c) {
			sp.mu.Unlock()
			return nil
		}
		var stageRes primaryOverlayStageResult
		stageRes, stagedInQ, err = e.stageOverlayRecLocked(ctx, sp, rec, false)
		sp.mu.Unlock()
		if err != nil {
			return err
		}
		return e.finishOverlayRec(ctx, stageRes, mut)
	}
}

func (e *Engine) deleteRecordOverlay(
	ctx context.Context,
	id ulid.ULID,
	skipOutbox bool,
	reserve func(DeletedTombstoneInfo) error,
	hint uint32,
	mut *mutationTelemetry,
) error {
	if err := e.checkPrimaryOverlayEntry(true); err != nil {
		return err
	}
	nowMS := e.clock.NowMS()

	var (
		cachedColdLoc  cold.ColdLoc
		cachedColdInfo runIdemInfo
		hasCachedCold  bool
	)

	for {
		if err := e.checkPrimaryOverlayEntry(true); err != nil {
			return err
		}
		sp, bi, ok := e.index.tryLockSprig(id)
		if !ok {
			return ErrEngineClosed
		}
		c := e.overlayCommittedLSN()
		resetGen := e.overlayResetGen()
		var chain *runOverlayChain
		if sp.overlay != nil {
			chain = sp.overlay[id]
		}
		// Wait on uncommitted structural ops.
		if waitLSN := waitLSNForStructuralOnly(chain, c); waitLSN > 0 {
			if err := e.waitOverlayCommittedSinceReset(ctx, hint, sp, waitLSN, resetGen); err != nil {
				return err
			}
			continue
		}

		_, ent, found := sp.findLocked(bi, id)
		var recBuf [16]*runOverlayRec
		recs, lastStruct := e.collectCommittedOverlayLocked(sp, id, c, recBuf[:0])

		var (
			live              bool
			repeatDelete      bool
			hasOverlayDelInfo bool
			overlayDelInfo    DeletedTombstoneInfo
			curGen            uint32
			curInfo           runIdemInfo
		)
		if lastStruct >= 0 {
			sr := recs[lastStruct]
			switch sr.subOp {
			case runWALOpDeleteRun:
				live = false
				repeatDelete = true
				dec := sr.decoded.payload.(*decodedWALDeleteRun)
				if !dec.SkipOutbox {
					expMS := dec.IdemExpiresAtMS
					if expMS == 0 && len(dec.Tombs) > 0 {
						expMS = dec.Tombs[0].ExpiresAtMS
					}
					overlayDelInfo = DeletedTombstoneInfo{
						RunID:          dec.ID,
						GlobalKey:      dec.GlobalKey,
						PrevGlobalKeys: dec.PrevGlobalKeys,
						ExpiresAtMS:    expMS,
						DeletedAtMS:    dec.NowMS,
					}
					hasOverlayDelInfo = true
				}
			case runWALOpCreate:
				dec := sr.decoded.payload.(*decodedWALCreateRun)
				live = true
				curGen = dec.Generation
				if curGen == 0 {
					curGen = 1
				}
				curInfo = runIdemInfo{
					localKeys:       dec.Req.Keys.LocalKeys,
					globalKey:       dec.Req.Keys.GlobalKey,
					idemExpiresAtMS: dec.IdemExpiresAtMS,
				}
			case runWALOpMigrateRun:
				dec := sr.decoded.payload.(*decodedWALMigrateRun)
				live = true
				curGen = dec.Generation
				if curGen == 0 {
					curGen = 1
				}
				curInfo = runIdemInfo{
					localKeys:       dec.Req.Keys.LocalKeys,
					globalKey:       dec.Req.Keys.GlobalKey,
					prevKeys:        dec.Idem.prevKeys,
					idemExpiresAtMS: dec.Idem.expiresAtMS,
					isMigrated:      true,
				}
			}
			// Count ALL non-structural records in chain after lastStruct
			// (both committed and uncommitted, since they precede Delete in
			// WAL order; waitLSNForStructuralOnly guaranteed no uncommitted
			// structural op exists in chain).
			for cur := recs[lastStruct].runNext; cur != nil; cur = cur.runNext {
				curGen++
				if curGen == 0 {
					curGen = 1
				}
			}
		} else if found {
			if ent.IsLive() {
				live = true
				curGen = ent.Generation
				if ent.TierState() == TierCold {
					coldLoc := e.slotColdLocLocked(ent, hint)
					if !hasCachedCold || cachedColdLoc != coldLoc {
						sp.mu.Unlock()
						pInfo, pErr := e.extractIdemInfoFromCold(coldLoc)
						if pErr != nil {
							if errors.Is(pErr, cold.ErrInvalidColdLoc) {
								if pErr = e.coldLocRetryErr(); pErr == nil {
									continue
								}
							}
							return pErr
						}
						cachedColdLoc = coldLoc
						cachedColdInfo = pInfo
						hasCachedCold = true
						continue
					}
					curInfo = cachedColdInfo
				} else {
					var iErr error
					curInfo, iErr = e.extractIdemInfoForEntryLocked(ent, hint)
					if iErr != nil {
						sp.mu.Unlock()
						return iErr
					}
				}
				if chain != nil {
					skipUpTo := e.catchupColdFlushedForRun(id)
					for cur := chain.head; cur != nil; cur = cur.runNext {
						if skipUpTo > 0 && cur.lsn <= skipUpTo {
							continue
						}
						curGen++
						if curGen == 0 {
							curGen = 1
						}
					}
				}
			} else {
				repeatDelete = true
			}
		}

		if !live {
			// If absent/tomb in committed state, wait on any uncommitted op
			// before returning nil so a concurrent uncommitted Create/Migrate
			// settles first.
			if waitLSN := waitLSNForAnyUncommitted(chain, c); waitLSN > 0 {
				if err := e.waitOverlayCommittedSinceReset(ctx, hint, sp, waitLSN, resetGen); err != nil {
					return err
				}
				continue
			}
			sp.mu.Unlock()
			if reserve != nil && repeatDelete && !skipOutbox {
				if hasOverlayDelInfo {
					return reserve(overlayDelInfo)
				}
				if info, ok := e.recentDeletedTombstone(id); ok {
					return reserve(info)
				}
			}
			return nil
		}

		var deletedPrevGlobalKeys []record.GlobalKeyRef
		prevExpMS := curInfo.idemExpiresAtMS
		if prevExpMS <= 0 {
			prevExpMS = nowMS + e.keyTTL.Milliseconds()
		}
		if nowMS < prevExpMS {
			for _, pk := range curInfo.prevKeys {
				if pk.Global != nil && pk.Global.Key != "" && !containsGlobalKey(deletedPrevGlobalKeys, *pk.Global) {
					deletedPrevGlobalKeys = append(deletedPrevGlobalKeys, *pk.Global)
				}
			}
		}
		deletedGlobalKey := record.GlobalKeyRef{}
		if curInfo.globalKey != nil {
			deletedGlobalKey = *curInfo.globalKey
		}
		deletedIdemExp := curInfo.idemExpiresAtMS
		if deletedIdemExp <= 0 {
			deletedIdemExp = nowMS + e.keyTTL.Milliseconds()
		}

		nextGen := curGen + 1
		if nextGen == 0 {
			nextGen = 1
		}

		delInfo := DeletedTombstoneInfo{
			RunID:          id,
			GlobalKey:      deletedGlobalKey,
			PrevGlobalKeys: deletedPrevGlobalKeys,
			ExpiresAtMS:    deletedIdemExp,
			DeletedAtMS:    nowMS,
		}
		if !skipOutbox && reserve != nil {
			if err := reserve(delInfo); err != nil {
				sp.mu.Unlock()
				return err
			}
		}

		payload := encodeWALDeleteRun(nowMS, id, skipOutbox, nextGen, nil, deletedGlobalKey, deletedIdemExp, deletedPrevGlobalKeys)
		rec, recErr := e.makePrimaryOverlayRecFromEncoded(payload, runWALOpDeleteRun, id, ovFlagStructural|ovFlagBypassAdmission)
		if recErr != nil {
			sp.mu.Unlock()
			return recErr
		}
		finishErr := func() error {
			stagedInQ := false
			defer func() {
				if !stagedInQ {
					e.releaseOverlayRec(rec)
				}
				e.releaseOverlayRec(rec)
			}()
			var stageRes primaryOverlayStageResult
			var stageErr error
			stageRes, stagedInQ, stageErr = e.stageOverlayRecLocked(ctx, sp, rec, true)
			if stageErr == nil {
				e.recordRunAgeAtDelete(id, nowMS)
			}
			sp.mu.Unlock()
			if stageErr != nil {
				return stageErr
			}
			return e.finishOverlayRec(ctx, stageRes, mut)
		}()
		if finishErr != nil {
			return finishErr
		}
		if !skipOutbox {
			e.recordRecentDeletedTombstone(delInfo)
		}
		return nil
	}
}

func (e *Engine) migrateRecordOverlay(
	ctx context.Context,
	req record.CreateRecordReq,
	id ulid.ULID,
	hint uint32,
	mut *mutationTelemetry,
) error {
	if err := e.checkPrimaryOverlayEntry(false); err != nil {
		return err
	}
	nowMS := e.clock.NowMS()

	evts := req.Events
	if evts == nil {
		evts = [][]byte{}
	}
	normEventSize := req.EventSize
	if normEventSize <= 0 {
		for _, raw := range evts {
			normEventSize += len(raw)
		}
	}
	if uint64(normEventSize) > math.MaxUint32 {
		return ErrChunkTooLarge
	}
	encodedEvents, err := encodeEvents(evts)
	if err != nil {
		return err
	}
	var itemInputs map[string][]byte
	if len(req.ItemInputs) > 0 {
		itemInputs = make(map[string][]byte, len(req.ItemInputs))
		for _, it := range req.ItemInputs {
			itemInputs[it.ID] = it.Data
		}
	}
	var encodedStepInputs []byte
	if len(itemInputs) > 0 {
		encodedStepInputs, err = encodeStepInputs(itemInputs)
		if err != nil {
			return err
		}
	}
	if len(req.Pending) > 0 {
		if _, _, err := encodePendingSet(req.Pending); err != nil {
			return err
		}
	}
	itemsMap := make(map[string][]byte, len(req.Items))
	for _, it := range req.Items {
		itemsMap[it.ID] = it.Data
	}
	computedStateSize := int64(normEventSize)
	for k, v := range itemInputs {
		if _, hasOut := itemsMap[k]; !hasOut {
			computedStateSize += int64(len(v))
		}
	}
	for _, v := range itemsMap {
		computedStateSize += int64(len(v))
	}
	eventSize := int64(req.Meta.EventSize)
	if eventSize == 0 && len(evts) > 0 {
		eventSize = int64(normEventSize)
	}
	stepCount := int64(req.Meta.StepCount)
	if stepCount == 0 && len(itemsMap) > 0 {
		stepCount = int64(len(itemsMap))
	}
	stateSize := int64(req.Meta.StateSize)
	if stateSize == 0 && (len(evts) > 0 || len(itemsMap) > 0 || len(itemInputs) > 0) {
		stateSize = computedStateSize
	}
	if eventSize < 0 || eventSize > math.MaxUint32 ||
		stepCount < 0 || stepCount > math.MaxUint32 ||
		stateSize < 0 || stateSize > math.MaxUint32 {
		return fmt.Errorf("engine: migrate metrics out of uint32 bounds")
	}

	var newLocalKeyBuf [4]record.Key128
	newLocalKeys := dedupLocalKeys(newLocalKeyBuf[:0], req.Keys.LocalKeys)

	var (
		cachedColdLoc cold.ColdLoc
		cachedColdRun *cold.ColdRunData
	)

	for {
		if err := e.checkPrimaryOverlayEntry(false); err != nil {
			return err
		}
		sp, bi, ok := e.index.tryLockSprig(id)
		if !ok {
			return ErrEngineClosed
		}
		c := e.overlayCommittedLSN()
		resetGen := e.overlayResetGen()
		var chain *runOverlayChain
		if sp.overlay != nil {
			chain = sp.overlay[id]
		}
		if waitLSN := waitLSNForAnyUncommitted(chain, c); waitLSN > 0 {
			if err := e.waitOverlayCommittedSinceReset(ctx, hint, sp, waitLSN, resetGen); err != nil {
				return err
			}
			continue
		}

		slot, ent, found := sp.findLocked(bi, id)
		m, needColdLoc, err := e.loadCommittedModelLocked(sp, slot, ent, found, id, c, hint, cachedColdLoc, cachedColdRun)
		if err != nil {
			sp.mu.Unlock()
			return err
		}
		if !needColdLoc.IsZero() {
			sp.mu.Unlock()
			cr, rErr := e.coldReadRun(needColdLoc)
			if rErr != nil {
				if errors.Is(rErr, cold.ErrInvalidColdLoc) {
					if rErr = e.coldLocRetryErr(); rErr == nil {
						continue
					}
				}
				return rErr
			}
			cachedColdLoc = needColdLoc
			cachedColdRun = cr
			continue
		}

		var info runIdemInfo
		if m.live {
			info = m.idemInfo
		}
		// Preserve QueueRoutingKey if the replacement leaves it zero.
		effReq := req
		if effReq.Meta.QueueRoutingKey == ([16]byte{}) && m.live && m.meta.QueueRoutingKey != ([16]byte{}) {
			effReq.Meta.QueueRoutingKey = m.meta.QueueRoutingKey
		}

		idem := buildMigrateIdem(info, effReq.Keys.GlobalKey, nowMS, e.keyTTL)
		metaAux, err := encodeMetaAux(effReq.Meta.Body, metaAuxKeys{
			LocalKeys:       newLocalKeys,
			GlobalKey:       effReq.Keys.GlobalKey,
			PrevKeys:        idem.prevKeys,
			IdemExpiresAtMS: idem.expiresAtMS,
		})
		if err != nil {
			sp.mu.Unlock()
			return err
		}
		nextGen := e.nextGenAboveColdTombstones(nil, id, m.gen)
		payload, err := encodeWALMigrateRun(nowMS, effReq, metaAux, encodedEvents, encodedStepInputs, idem.hdrFlags(), nextGen)
		if err != nil {
			sp.mu.Unlock()
			return err
		}
		rec, recErr := e.makePrimaryOverlayRecFromEncoded(payload, runWALOpMigrateRun, id, ovFlagStructural)
		if recErr != nil {
			sp.mu.Unlock()
			return recErr
		}
		return func() error {
			stagedInQ := false
			defer func() {
				if !stagedInQ {
					e.releaseOverlayRec(rec)
				}
				e.releaseOverlayRec(rec)
			}()
			var stageRes primaryOverlayStageResult
			var stageErr error
			stageRes, stagedInQ, stageErr = e.stageOverlayRecLocked(ctx, sp, rec, false)
			sp.mu.Unlock()
			if stageErr != nil {
				return stageErr
			}
			return e.finishOverlayRec(ctx, stageRes, mut)
		}()
	}
}

func (e *Engine) putSubRecordOverlay(ctx context.Context, id ulid.ULID, req record.PutSubRecordReq, hint uint32, mut *mutationTelemetry) error {
	if err := e.checkPrimaryOverlayEntry(false); err != nil {
		return err
	}
	nowMS := e.clock.NowMS()
	payload, err := encodeWALPutSubRecord(nowMS, id, req)
	if err != nil {
		return err
	}
	rec, err := e.makePrimaryOverlayRecFromEncoded(payload, runWALOpDeferOp, id, ovFlagDeferOp)
	if err != nil {
		return err
	}
	stagedInQ := false
	defer func() {
		if !stagedInQ {
			e.releaseOverlayRec(rec)
		}
		e.releaseOverlayRec(rec)
	}()

	var (
		cachedColdLoc cold.ColdLoc
		cachedColdRun *cold.ColdRunData
	)

	for {
		if err := e.checkPrimaryOverlayEntry(false); err != nil {
			return err
		}
		sp, bi, ok := e.index.tryLockSprig(id)
		if !ok {
			return ErrEngineClosed
		}
		c := e.overlayCommittedLSN()
		resetGen := e.overlayResetGen()
		var chain *runOverlayChain
		if sp.overlay != nil {
			chain = sp.overlay[id]
		}
		if waitLSN := waitLSNForDeferOp(chain, c); waitLSN > 0 {
			if err := e.waitOverlayCommittedSinceReset(ctx, hint, sp, waitLSN, resetGen); err != nil {
				return err
			}
			continue
		}
		slot, ent, found := sp.findLocked(bi, id)
		m, needColdLoc, err := e.loadCommittedModelLocked(sp, slot, ent, found, id, c, hint, cachedColdLoc, cachedColdRun)
		if err != nil {
			sp.mu.Unlock()
			return err
		}
		if !needColdLoc.IsZero() {
			sp.mu.Unlock()
			cr, rErr := e.coldReadRun(needColdLoc)
			if rErr != nil {
				if errors.Is(rErr, cold.ErrInvalidColdLoc) {
					if rErr = e.coldLocRetryErr(); rErr == nil {
						continue
					}
				}
				return rErr
			}
			cachedColdLoc = needColdLoc
			cachedColdRun = cr
			continue
		}
		if !m.live {
			sp.mu.Unlock()
			return record.ErrNotFound
		}
		sr := req.Record
		for i := range m.subRecords {
			if m.subRecords[i].Key == sr.Key {
				sp.mu.Unlock()
				return nil
			}
		}
		if req.MaxCount > 0 && len(m.subRecords) >= req.MaxCount {
			sp.mu.Unlock()
			return record.ErrLimitExceeded
		}
		overflowSentinel := false
		if len(sr.Payload) > 0 && req.MaxAggPayload > 0 && int64(m.deferAggBytes)+int64(len(sr.Payload)) > req.MaxAggPayload {
			if !req.RejectOnOverflow {
				sp.mu.Unlock()
				return record.ErrAggregateExceeded
			}
			overflowSentinel = true
		}
		if len(m.subRecords) >= math.MaxUint16 {
			sp.mu.Unlock()
			return fmt.Errorf("engine: sub-record count %d exceeds uint16", len(m.subRecords)+1)
		}

		var stageRes primaryOverlayStageResult
		stageRes, stagedInQ, err = e.stageOverlayRecLocked(ctx, sp, rec, false)
		sp.mu.Unlock()
		if err != nil {
			return err
		}
		if err := e.finishOverlayRec(ctx, stageRes, mut); err != nil {
			return err
		}
		if overflowSentinel {
			return record.ErrAggregateExceeded
		}
		return nil
	}
}

func (e *Engine) setSubRecordStatusOverlay(ctx context.Context, id ulid.ULID, key string, status uint8, dropPayload bool, hint uint32, mut *mutationTelemetry) error {
	if err := e.checkPrimaryOverlayEntry(dropPayload); err != nil {
		return err
	}
	nowMS := e.clock.NowMS()
	payload, err := encodeWALSetSubRecordStatus(nowMS, id, key, status, dropPayload)
	if err != nil {
		return err
	}
	flags := ovFlagDeferOp
	if dropPayload {
		flags |= ovFlagBypassAdmission
	}
	rec, err := e.makePrimaryOverlayRecFromEncoded(payload, runWALOpDeferOp, id, flags)
	if err != nil {
		return err
	}
	stagedInQ := false
	defer func() {
		if !stagedInQ {
			e.releaseOverlayRec(rec)
		}
		e.releaseOverlayRec(rec)
	}()

	var (
		cachedColdLoc cold.ColdLoc
		cachedColdRun *cold.ColdRunData
	)

	for {
		if err := e.checkPrimaryOverlayEntry(dropPayload); err != nil {
			return err
		}
		sp, bi, ok := e.index.tryLockSprig(id)
		if !ok {
			return ErrEngineClosed
		}
		c := e.overlayCommittedLSN()
		resetGen := e.overlayResetGen()
		var chain *runOverlayChain
		if sp.overlay != nil {
			chain = sp.overlay[id]
		}
		if waitLSN := waitLSNForDeferOp(chain, c); waitLSN > 0 {
			if err := e.waitOverlayCommittedSinceReset(ctx, hint, sp, waitLSN, resetGen); err != nil {
				return err
			}
			continue
		}
		slot, ent, found := sp.findLocked(bi, id)
		m, needColdLoc, err := e.loadCommittedModelLocked(sp, slot, ent, found, id, c, hint, cachedColdLoc, cachedColdRun)
		if err != nil {
			sp.mu.Unlock()
			return err
		}
		if !needColdLoc.IsZero() {
			sp.mu.Unlock()
			cr, rErr := e.coldReadRun(needColdLoc)
			if rErr != nil {
				if errors.Is(rErr, cold.ErrInvalidColdLoc) {
					if rErr = e.coldLocRetryErr(); rErr == nil {
						continue
					}
				}
				return rErr
			}
			cachedColdLoc = needColdLoc
			cachedColdRun = cr
			continue
		}
		if !m.live {
			sp.mu.Unlock()
			return record.ErrNotFound
		}
		foundSub := false
		for i := range m.subRecords {
			if m.subRecords[i].Key == key {
				foundSub = true
				break
			}
		}
		if !foundSub {
			sp.mu.Unlock()
			return fmt.Errorf("%w for key %q", record.ErrSubRecordNotFound, key)
		}
		var stageRes primaryOverlayStageResult
		stageRes, stagedInQ, err = e.stageOverlayRecLocked(ctx, sp, rec, dropPayload)
		sp.mu.Unlock()
		if err != nil {
			return err
		}
		return e.finishOverlayRec(ctx, stageRes, mut)
	}
}

func (e *Engine) saveMailboxItemOverlay(ctx context.Context, id ulid.ULID, req record.MailboxAppendReq, hint uint32, mut *mutationTelemetry) (*record.MailboxWake, error) {
	if err := e.checkPrimaryOverlayEntry(false); err != nil {
		return nil, err
	}
	nowMS := e.clock.NowMS()
	payload, err := encodeWALSaveMailboxItem(nowMS, id, req)
	if err != nil {
		return nil, err
	}
	rec, err := e.makePrimaryOverlayRecFromEncoded(payload, runWALOpInboxOp, id, ovFlagInboxOp|ovFlagPendingMut)
	if err != nil {
		return nil, err
	}
	stagedInQ := false
	defer func() {
		if !stagedInQ {
			e.releaseOverlayRec(rec)
		}
		e.releaseOverlayRec(rec)
	}()

	var (
		cachedColdLoc cold.ColdLoc
		cachedColdRun *cold.ColdRunData
	)

	for {
		if err := e.checkPrimaryOverlayEntry(false); err != nil {
			return nil, err
		}
		sp, bi, ok := e.index.tryLockSprig(id)
		if !ok {
			return nil, ErrEngineClosed
		}
		c := e.overlayCommittedLSN()
		resetGen := e.overlayResetGen()
		var chain *runOverlayChain
		if sp.overlay != nil {
			chain = sp.overlay[id]
		}
		if waitLSN := waitLSNForInboxOp(chain, c); waitLSN > 0 {
			if err := e.waitOverlayCommittedSinceReset(ctx, hint, sp, waitLSN, resetGen); err != nil {
				return nil, err
			}
			continue
		}
		slot, ent, found := sp.findLocked(bi, id)
		m, needColdLoc, err := e.loadCommittedModelLocked(sp, slot, ent, found, id, c, hint, cachedColdLoc, cachedColdRun)
		if err != nil {
			sp.mu.Unlock()
			return nil, err
		}
		if !needColdLoc.IsZero() {
			sp.mu.Unlock()
			cr, rErr := e.coldReadRun(needColdLoc)
			if rErr != nil {
				if errors.Is(rErr, cold.ErrInvalidColdLoc) {
					if rErr = e.coldLocRetryErr(); rErr == nil {
						continue
					}
				}
				return nil, rErr
			}
			cachedColdLoc = needColdLoc
			cachedColdRun = cr
			continue
		}
		if !m.live {
			sp.mu.Unlock()
			return nil, record.ErrNotFound
		}
		if m.mailbox == nil {
			m.mailbox = newStoredMailboxState()
		}
		if _, isClosed := m.mailbox.Closed[req.Mailbox]; isClosed {
			sp.mu.Unlock()
			return nil, record.ErrMailboxClosed
		}

		addedMsg := false
		if existing, exists := m.items[req.ItemID]; exists {
			if !bytes.Equal(existing, req.Value) {
				sp.mu.Unlock()
				return nil, record.ErrDuplicateItem
			}
		} else {
			if req.MaxItems > 0 && m.meta.StepCount >= req.MaxItems {
				sp.mu.Unlock()
				return nil, record.ErrLimitExceeded
			}
			if req.MaxStateSize > 0 && m.meta.StateSize+len(req.Value) > req.MaxStateSize {
				sp.mu.Unlock()
				return nil, record.ErrAggregateExceeded
			}
			if uint64(m.meta.StateSize)+uint64(len(req.Value)) > math.MaxUint32 {
				sp.mu.Unlock()
				return nil, ErrChunkTooLarge
			}
			if m.items == nil {
				m.items = make(map[string][]byte)
			}
			m.items[req.ItemID] = req.Value
			m.order = append(m.order, req.ItemID)
			m.meta.StepCount++
			m.meta.StateSize += len(req.Value)
			if req.ItemTag != "" {
				m.mailbox.ItemTags[req.ItemID] = req.ItemTag
			}
			addedMsg = true
		}

		wait, hasWait := m.mailbox.Waits[req.Mailbox]
		var wake *record.MailboxWake
		needWAL := addedMsg
		if hasWait {
			if wait.Batch != nil {
				cut := m.mailboxCut(req.Mailbox, wait.SeenItemID, wait.Batch.Max)
				if cut != "" {
					if _, cutExists := m.items[wait.WaitID]; !cutExists {
						val := encodeMailboxCutValue(cut)
						if uint64(m.meta.StateSize)+uint64(len(val)) > math.MaxUint32 {
							sp.mu.Unlock()
							return nil, ErrChunkTooLarge
						}
					}
					m.removePending(wait.WaitID)
					wake = &record.MailboxWake{
						Wait:       cloneMailboxWait(wait),
						ItemID:     req.ItemID,
						HasPending: len(m.pending) > 0,
					}
					needWAL = true
				}
			} else {
				one := 1
				if cut := m.mailboxCut(req.Mailbox, wait.SeenItemID, &one); cut != "" {
					m.removePending(wait.WaitID)
					wake = &record.MailboxWake{
						Wait:       cloneMailboxWait(wait),
						ItemID:     req.ItemID,
						HasPending: len(m.pending) > 0,
					}
					needWAL = true
				}
			}
		}

		if !needWAL {
			sp.mu.Unlock()
			return nil, nil
		}
		var stageRes primaryOverlayStageResult
		stageRes, stagedInQ, err = e.stageOverlayRecLocked(ctx, sp, rec, false)
		sp.mu.Unlock()
		if err != nil {
			return nil, err
		}
		if err := e.finishOverlayRec(ctx, stageRes, mut); err != nil {
			return nil, err
		}
		return wake, nil
	}
}

func (e *Engine) recordMailboxWaitOverlay(ctx context.Context, id ulid.ULID, wait record.MailboxWait, hint uint32, mut *mutationTelemetry) (*record.MailboxWake, error) {
	if err := e.checkPrimaryOverlayEntry(false); err != nil {
		return nil, err
	}
	nowMS := e.clock.NowMS()
	payload, err := encodeWALRecordMailboxWait(nowMS, id, wait)
	if err != nil {
		return nil, err
	}
	rec, err := e.makePrimaryOverlayRecFromEncoded(payload, runWALOpInboxOp, id, ovFlagInboxOp|ovFlagPendingMut)
	if err != nil {
		return nil, err
	}
	stagedInQ := false
	defer func() {
		if !stagedInQ {
			e.releaseOverlayRec(rec)
		}
		e.releaseOverlayRec(rec)
	}()

	var (
		cachedColdLoc cold.ColdLoc
		cachedColdRun *cold.ColdRunData
	)

	for {
		if err := e.checkPrimaryOverlayEntry(false); err != nil {
			return nil, err
		}
		sp, bi, ok := e.index.tryLockSprig(id)
		if !ok {
			return nil, ErrEngineClosed
		}
		c := e.overlayCommittedLSN()
		resetGen := e.overlayResetGen()
		var chain *runOverlayChain
		if sp.overlay != nil {
			chain = sp.overlay[id]
		}
		if waitLSN := waitLSNForInboxOp(chain, c); waitLSN > 0 {
			if err := e.waitOverlayCommittedSinceReset(ctx, hint, sp, waitLSN, resetGen); err != nil {
				return nil, err
			}
			continue
		}
		slot, ent, found := sp.findLocked(bi, id)
		m, needColdLoc, err := e.loadCommittedModelLocked(sp, slot, ent, found, id, c, hint, cachedColdLoc, cachedColdRun)
		if err != nil {
			sp.mu.Unlock()
			return nil, err
		}
		if !needColdLoc.IsZero() {
			sp.mu.Unlock()
			cr, rErr := e.coldReadRun(needColdLoc)
			if rErr != nil {
				if errors.Is(rErr, cold.ErrInvalidColdLoc) {
					if rErr = e.coldLocRetryErr(); rErr == nil {
						continue
					}
				}
				return nil, rErr
			}
			cachedColdLoc = needColdLoc
			cachedColdRun = cr
			continue
		}
		if !m.live {
			sp.mu.Unlock()
			return nil, record.ErrNotFound
		}
		if m.mailbox == nil {
			m.mailbox = newStoredMailboxState()
		}

		var wake *record.MailboxWake
		if _, isClosed := m.mailbox.Closed[wait.Mailbox]; isClosed {
			m.removePending(wait.WaitID)
			wake = &record.MailboxWake{
				Wait:       cloneMailboxWait(wait),
				Closed:     true,
				HasPending: len(m.pending) > 0,
			}
		} else {
			if wait.RequirePending && !m.isPending(wait.WaitID) {
				if wait.Batch != nil {
					if _, saved := m.items[wait.WaitID]; saved {
						hp := len(m.pending) > 0
						sp.mu.Unlock()
						return &record.MailboxWake{Wait: cloneMailboxWait(wait), HasPending: hp}, nil
					}
				} else if ans, ok := m.mailbox.Answered[mailboxAnswerKey(wait.Mailbox, wait.WaitID)]; ok {
					hp := len(m.pending) > 0
					sp.mu.Unlock()
					return &record.MailboxWake{Wait: cloneMailboxWait(wait), ItemID: ans.ItemID, HasPending: hp}, nil
				}
				sp.mu.Unlock()
				return &record.MailboxWake{Wait: cloneMailboxWait(wait), Ended: true}, nil
			}
			if wait.Batch != nil {
				cut := m.mailboxCut(wait.Mailbox, wait.SeenItemID, wait.Batch.Max)
				if cut == "" && wait.Batch.Unread {
					cut = m.mailboxCut(wait.Mailbox, "", nil)
				}
				if wait.Batch.Drain || wait.Batch.Unread || cut != "" {
					if _, cutExists := m.items[wait.WaitID]; !cutExists {
						val := encodeMailboxCutValue(cut)
						if uint64(m.meta.StateSize)+uint64(len(val)) > math.MaxUint32 {
							sp.mu.Unlock()
							return nil, ErrChunkTooLarge
						}
					}
					m.removePending(wait.WaitID)
					wake = &record.MailboxWake{
						Wait:       cloneMailboxWait(wait),
						HasPending: len(m.pending) > 0,
					}
				}
			} else {
				one := 1
				if first := m.mailboxCut(wait.Mailbox, wait.SeenItemID, &one); first != "" {
					m.removePending(wait.WaitID)
					wake = &record.MailboxWake{
						Wait:       cloneMailboxWait(wait),
						ItemID:     first,
						HasPending: len(m.pending) > 0,
					}
				}
			}
		}

		var stageRes primaryOverlayStageResult
		stageRes, stagedInQ, err = e.stageOverlayRecLocked(ctx, sp, rec, false)
		sp.mu.Unlock()
		if err != nil {
			return nil, err
		}
		if err := e.finishOverlayRec(ctx, stageRes, mut); err != nil {
			return nil, err
		}
		return wake, nil
	}
}

func (e *Engine) timeoutMailboxWaitOverlay(ctx context.Context, id ulid.ULID, mailbox, waitID string, data []byte, hint uint32, mut *mutationTelemetry) (*record.MailboxWake, error) {
	if err := e.checkPrimaryOverlayEntry(false); err != nil {
		return nil, err
	}
	nowMS := e.clock.NowMS()
	payload, err := encodeWALTimeoutMailboxWait(nowMS, id, mailbox, waitID, data)
	if err != nil {
		return nil, err
	}
	rec, err := e.makePrimaryOverlayRecFromEncoded(payload, runWALOpInboxOp, id, ovFlagInboxOp|ovFlagPendingMut)
	if err != nil {
		return nil, err
	}
	stagedInQ := false
	defer func() {
		if !stagedInQ {
			e.releaseOverlayRec(rec)
		}
		e.releaseOverlayRec(rec)
	}()

	var (
		cachedColdLoc cold.ColdLoc
		cachedColdRun *cold.ColdRunData
	)

	for {
		if err := e.checkPrimaryOverlayEntry(false); err != nil {
			return nil, err
		}
		sp, bi, ok := e.index.tryLockSprig(id)
		if !ok {
			return nil, ErrEngineClosed
		}
		c := e.overlayCommittedLSN()
		resetGen := e.overlayResetGen()
		var chain *runOverlayChain
		if sp.overlay != nil {
			chain = sp.overlay[id]
		}
		if waitLSN := waitLSNForInboxOp(chain, c); waitLSN > 0 {
			if err := e.waitOverlayCommittedSinceReset(ctx, hint, sp, waitLSN, resetGen); err != nil {
				return nil, err
			}
			continue
		}
		slot, ent, found := sp.findLocked(bi, id)
		m, needColdLoc, err := e.loadCommittedModelLocked(sp, slot, ent, found, id, c, hint, cachedColdLoc, cachedColdRun)
		if err != nil {
			sp.mu.Unlock()
			return nil, err
		}
		if !needColdLoc.IsZero() {
			sp.mu.Unlock()
			cr, rErr := e.coldReadRun(needColdLoc)
			if rErr != nil {
				if errors.Is(rErr, cold.ErrInvalidColdLoc) {
					if rErr = e.coldLocRetryErr(); rErr == nil {
						continue
					}
				}
				return nil, rErr
			}
			cachedColdLoc = needColdLoc
			cachedColdRun = cr
			continue
		}
		if !m.live || m.mailbox == nil {
			sp.mu.Unlock()
			return nil, nil
		}
		wait, exists := m.mailbox.Waits[mailbox]
		if !exists || wait.WaitID != waitID {
			sp.mu.Unlock()
			return nil, nil
		}
		if _, saved := m.items[waitID]; !saved {
			if uint64(m.meta.StateSize)+uint64(len(data)) > math.MaxUint32 {
				sp.mu.Unlock()
				return nil, ErrChunkTooLarge
			}
		}
		m.removePending(waitID)
		wake := &record.MailboxWake{
			Wait:       cloneMailboxWait(wait),
			TimedOut:   true,
			HasPending: len(m.pending) > 0,
		}
		var stageRes primaryOverlayStageResult
		stageRes, stagedInQ, err = e.stageOverlayRecLocked(ctx, sp, rec, false)
		sp.mu.Unlock()
		if err != nil {
			return nil, err
		}
		if err := e.finishOverlayRec(ctx, stageRes, mut); err != nil {
			return nil, err
		}
		return wake, nil
	}
}

func (e *Engine) closeMailboxOverlay(ctx context.Context, id ulid.ULID, closing record.MailboxClose, hint uint32, mut *mutationTelemetry) (*record.MailboxWake, bool, error) {
	if err := e.checkPrimaryOverlayEntry(false); err != nil {
		return nil, false, err
	}
	nowMS := e.clock.NowMS()
	payload, err := encodeWALCloseMailbox(nowMS, id, closing)
	if err != nil {
		return nil, false, err
	}
	rec, err := e.makePrimaryOverlayRecFromEncoded(payload, runWALOpInboxOp, id, ovFlagInboxOp|ovFlagPendingMut)
	if err != nil {
		return nil, false, err
	}
	stagedInQ := false
	defer func() {
		if !stagedInQ {
			e.releaseOverlayRec(rec)
		}
		e.releaseOverlayRec(rec)
	}()

	var (
		cachedColdLoc cold.ColdLoc
		cachedColdRun *cold.ColdRunData
	)

	for {
		if err := e.checkPrimaryOverlayEntry(false); err != nil {
			return nil, false, err
		}
		sp, bi, ok := e.index.tryLockSprig(id)
		if !ok {
			return nil, false, ErrEngineClosed
		}
		c := e.overlayCommittedLSN()
		resetGen := e.overlayResetGen()
		var chain *runOverlayChain
		if sp.overlay != nil {
			chain = sp.overlay[id]
		}
		if waitLSN := waitLSNForInboxOp(chain, c); waitLSN > 0 {
			if err := e.waitOverlayCommittedSinceReset(ctx, hint, sp, waitLSN, resetGen); err != nil {
				return nil, false, err
			}
			continue
		}
		slot, ent, found := sp.findLocked(bi, id)
		m, needColdLoc, err := e.loadCommittedModelLocked(sp, slot, ent, found, id, c, hint, cachedColdLoc, cachedColdRun)
		if err != nil {
			sp.mu.Unlock()
			return nil, false, err
		}
		if !needColdLoc.IsZero() {
			sp.mu.Unlock()
			cr, rErr := e.coldReadRun(needColdLoc)
			if rErr != nil {
				if errors.Is(rErr, cold.ErrInvalidColdLoc) {
					if rErr = e.coldLocRetryErr(); rErr == nil {
						continue
					}
				}
				return nil, false, rErr
			}
			cachedColdLoc = needColdLoc
			cachedColdRun = cr
			continue
		}
		if !m.live {
			sp.mu.Unlock()
			return nil, false, record.ErrNotFound
		}
		if m.mailbox == nil {
			m.mailbox = newStoredMailboxState()
		}
		if _, saved := m.items[closing.ItemID]; !saved {
			cut := m.mailboxCut(closing.Mailbox, "", nil)
			val := encodeMailboxCutValue(cut)
			if uint64(m.meta.StateSize)+uint64(len(val)) > math.MaxUint32 {
				sp.mu.Unlock()
				return nil, false, ErrChunkTooLarge
			}
		}
		wait, hasWait := m.mailbox.Waits[closing.Mailbox]
		if hasWait {
			m.removePending(closing.ItemID, wait.WaitID)
		} else {
			m.removePending(closing.ItemID)
		}
		hp := len(m.pending) > 0
		var wake *record.MailboxWake
		if hasWait {
			wake = &record.MailboxWake{
				Wait:       cloneMailboxWait(wait),
				Closed:     true,
				HasPending: hp,
			}
		}

		var stageRes primaryOverlayStageResult
		stageRes, stagedInQ, err = e.stageOverlayRecLocked(ctx, sp, rec, false)
		sp.mu.Unlock()
		if err != nil {
			return nil, false, err
		}
		if err := e.finishOverlayRec(ctx, stageRes, mut); err != nil {
			return nil, false, err
		}
		return wake, hp, nil
	}
}

func (e *Engine) deleteMailboxWaitOverlay(ctx context.Context, id ulid.ULID, mailbox, waitID string, hint uint32, mut *mutationTelemetry) error {
	if err := e.checkPrimaryOverlayEntry(true); err != nil {
		return err
	}
	nowMS := e.clock.NowMS()
	payload, err := encodeWALDeleteMailboxWait(nowMS, id, mailbox, waitID)
	if err != nil {
		return err
	}
	rec, err := e.makePrimaryOverlayRecFromEncoded(payload, runWALOpInboxOp, id, ovFlagInboxOp|ovFlagPendingMut|ovFlagBypassAdmission)
	if err != nil {
		return err
	}
	stagedInQ := false
	defer func() {
		if !stagedInQ {
			e.releaseOverlayRec(rec)
		}
		e.releaseOverlayRec(rec)
	}()

	var (
		cachedColdLoc cold.ColdLoc
		cachedColdRun *cold.ColdRunData
	)

	for {
		if err := e.checkPrimaryOverlayEntry(true); err != nil {
			return err
		}
		sp, bi, ok := e.index.tryLockSprig(id)
		if !ok {
			return ErrEngineClosed
		}
		c := e.overlayCommittedLSN()
		resetGen := e.overlayResetGen()
		var chain *runOverlayChain
		if sp.overlay != nil {
			chain = sp.overlay[id]
		}
		if waitLSN := waitLSNForInboxOp(chain, c); waitLSN > 0 {
			if err := e.waitOverlayCommittedSinceReset(ctx, hint, sp, waitLSN, resetGen); err != nil {
				return err
			}
			continue
		}

		// Fast no-op check when no overlay entries exist and RunIndex has no inbox.
		slot, ent, found := sp.findLocked(bi, id)
		if (chain == nil || chain.head == nil || chain.head.lsn > c) &&
			(!found || !ent.IsLive() || (ent.TierState() != TierFlushing && !ent.HasInbox())) {
			sp.mu.Unlock()
			return nil
		}

		m, needColdLoc, err := e.loadCommittedModelLocked(sp, slot, ent, found, id, c, hint, cachedColdLoc, cachedColdRun)
		if err != nil {
			sp.mu.Unlock()
			return err
		}
		if !needColdLoc.IsZero() {
			sp.mu.Unlock()
			cr, rErr := e.coldReadRun(needColdLoc)
			if rErr != nil {
				if errors.Is(rErr, cold.ErrInvalidColdLoc) {
					if rErr = e.coldLocRetryErr(); rErr == nil {
						continue
					}
				}
				return rErr
			}
			cachedColdLoc = needColdLoc
			cachedColdRun = cr
			continue
		}
		if !m.live || m.mailbox == nil || (len(m.mailbox.Waits) == 0 && len(m.mailbox.Answered) == 0 && len(m.mailbox.Closed) == 0 && len(m.mailbox.ItemTags) == 0) {
			sp.mu.Unlock()
			return nil
		}

		var stageRes primaryOverlayStageResult
		stageRes, stagedInQ, err = e.stageOverlayRecLocked(ctx, sp, rec, true)
		sp.mu.Unlock()
		if err != nil {
			return err
		}
		return e.finishOverlayRec(ctx, stageRes, mut)
	}
}

var _ = sort.Strings
