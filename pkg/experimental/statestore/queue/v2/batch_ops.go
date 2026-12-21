package queuev2

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/desc"
)

// ConfirmLeaseBatch confirms multiple primary-local provisional reservations
// (and optionally parks one constrained pointer) in a single replicated WAL
// batch, returning per-item results in input order.
func (p *Partition) ConfirmLeaseBatch(ctx context.Context, req queue.ConfirmLeaseBatchReq) (queue.ConfirmLeaseBatchResp, error) {
	if p.closedAtomic.Load() {
		return queue.ConfirmLeaseBatchResp{}, queue.ErrClosed
	}
	if p.Role() != RolePrimary {
		return queue.ConfirmLeaseBatchResp{}, ErrNotPrimary
	}
	n := len(req.Items)
	hasPark := req.Park != nil && (req.Park.WakeAtMS > 0 || req.Park.TTLMS > 0) && !queue.IsFinalizePointer(req.Park.Pointer)
	if n == 0 && !hasPark {
		return queue.ConfirmLeaseBatchResp{}, nil
	}
	if n > queue.MaxLeaseBatchItems {
		return queue.ConfirmLeaseBatchResp{}, queue.ErrInvalidArg
	}

	type stagedConfirm struct {
		inputIdx       int
		opIdx          int
		leaseExpiresAt int64
		itemKey        queue.ItemKey
		clientID       string
		curClientID    string
		itemID         []byte
		constraintKeys []byte
	}

	nowMS := p.clock.NowMS()
	results := make([]queue.ConfirmLeaseItemResult, n)
	opCap := n
	if hasPark {
		opCap++
	}
	ops := make([]WALOp, 0, opCap)
	staged := make([]stagedConfirm, 0, n)
	seen := make(map[queue.ItemKey]struct{}, n)

	for i := range req.Items {
		item := &req.Items[i]
		if _, dup := seen[item.ItemIDHash]; dup {
			results[i].Err = queue.ErrInvalidArg
			continue
		}
		seen[item.ItemIDHash] = struct{}{}
		if item.LeaseToken == 0 {
			results[i].Err = queue.ErrInvalidArg
			continue
		}

		// 1. Idempotent retry: item already confirmed into replicated inProg.
		if cur, inIP := p.inProg.Get(item.ItemIDHash); inIP {
			if cur.Token.Token != item.LeaseToken && (cur.ProvToken == 0 || cur.ProvToken != item.LeaseToken) {
				cid := item.ClientID
				if cid == "" {
					cid = cur.ClientID
				}
				p.telemetry.recordStaleTokenReject(nowMS, cid)
				results[i].Err = queue.ErrInvalidLease
				continue
			}
			if !isFinalizeItem(cur.Flags, cur.Pointer, cur.GroupID, cur.ItemKey) &&
				(p.tracker.isCanceled(cur.ItemKey, cur.GroupID, cur.Pointer.Scope.L4, cur.EnqueueSeq) ||
					p.tracker.isPointerCanceledAt(cur.Pointer, cur.EnqueueSeq)) {
				results[i].Err = queue.ErrCanceled
				continue
			}
			results[i].LeaseExpiresAtMS = cur.LeaseExpiresAtMS
			continue
		}

		// 2. Active primary-local volatile provisional reservation.
		pe, ok := p.prov.Lookup(item.ItemIDHash)
		if !ok || pe.Token.Token != item.LeaseToken {
			if !ok && p.tracker.hasItemCancel(item.ItemIDHash) {
				results[i].Err = queue.ErrCanceled
				continue
			}
			cid := item.ClientID
			if cid == "" && ok {
				cid = pe.ClientID
			}
			p.telemetry.recordStaleTokenReject(nowMS, cid)
			results[i].Err = queue.ErrInvalidLease
			continue
		}
		if !isFinalizeItem(pe.Flags, pe.Pointer, pe.GroupID, pe.ItemKey) &&
			(p.tracker.isCanceled(pe.ItemKey, pe.GroupID, pe.Pointer.Scope.L4, pe.EnqueueSeq) ||
				p.tracker.isPointerCanceledAt(pe.Pointer, pe.EnqueueSeq)) {
			results[i].Err = queue.ErrCanceled
			continue
		}

		ttlMS := item.LeaseTTLMS
		if ttlMS <= 0 {
			ttlMS = p.cfg.DefaultLeaseTTLMS
		}
		expiresAtMS := addClampedMS(nowMS, ttlMS)
		cid := item.ClientID
		if cid == "" {
			cid = pe.ClientID
		}

		opIdx := len(ops)
		ops = append(ops, WALOp{
			Kind:                OpConfirmLease,
			NowMS:               nowMS,
			Pointer:             pe.Pointer,
			ItemKey:             pe.ItemKey,
			GroupID:             pe.GroupID,
			AtMS:                pe.AtMS,
			EnqueueSeq:          pe.EnqueueSeq,
			Flags:               pe.Flags,
			Attempt:             pe.Attempt,
			HasToken:            true,
			Token:               pe.Token,
			LeaseExpiresAtMS:    expiresAtMS,
			ClientID:            cid,
			ScavengeCount:       pe.ScavengeCount,
			ProvisionalExpiries: pe.ProvisionalExpiries,
		})
		staged = append(staged, stagedConfirm{
			inputIdx:       i,
			opIdx:          opIdx,
			leaseExpiresAt: expiresAtMS,
			itemKey:        item.ItemIDHash,
			clientID:       item.ClientID,
			curClientID:    pe.ClientID,
			itemID:         pe.ItemID,
			constraintKeys: pe.ConstraintKeys,
		})
	}

	if hasPark {
		wakeAt := clampParkWakeAtMS(nowMS, req.Park.WakeAtMS, req.Park.TTLMS, p.cfg.MaxParkTTLMS)
		ops = append(ops, WALOp{
			Kind:         OpParkBucket,
			NowMS:        nowMS,
			Pointer:      req.Park.Pointer,
			ParkWakeAtMS: wakeAt,
		})
	}

	if len(ops) == 0 {
		return queue.ConfirmLeaseBatchResp{Results: results}, nil
	}

	var out *applyOutcome
	var err error
	for {
		out, err = p.submitPrimaryOps(ctx, ops)
		if err != nil {
			return queue.ConfirmLeaseBatchResp{}, err
		}
		if out == nil || !out.prevalidatedReject {
			break
		}
		// One or more OpConfirmLease ops lost their provisional reservation or
		// target item before commitMu; record their errors and resubmit only
		// the remaining valid ops (plus any OpParkBucket) so invalid ops never
		// enter the WAL.
		nextOps := make([]WALOp, 0, len(ops))
		nextStaged := make([]stagedConfirm, 0, len(staged))
		for _, st := range staged {
			var opErr error
			if st.opIdx < len(out.opErrs) {
				opErr = out.opErrs[st.opIdx]
			}
			if opErr != nil {
				if errors.Is(opErr, queue.ErrInvalidLease) {
					cid := st.clientID
					if cid == "" {
						cid = st.curClientID
					}
					p.telemetry.recordStaleTokenReject(nowMS, cid)
				}
				results[st.inputIdx].Err = opErr
				continue
			}
			origIdx := st.opIdx
			st.opIdx = len(nextOps)
			nextOps = append(nextOps, ops[origIdx])
			nextStaged = append(nextStaged, st)
		}
		if hasPark {
			nextOps = append(nextOps, ops[len(ops)-1])
		}
		if len(nextOps) == 0 {
			return queue.ConfirmLeaseBatchResp{Results: results}, nil
		}
		ops = nextOps
		staged = nextStaged
	}

	for _, st := range staged {
		var opErr error
		if out != nil && st.opIdx < len(out.opErrs) {
			opErr = out.opErrs[st.opIdx]
		}
		if opErr != nil {
			if errors.Is(opErr, queue.ErrInvalidLease) {
				cid := st.clientID
				if cid == "" {
					cid = st.curClientID
				}
				p.telemetry.recordStaleTokenReject(nowMS, cid)
			}
			results[st.inputIdx].Err = opErr
			continue
		}
		exp := st.leaseExpiresAt
		if out != nil && st.opIdx < len(out.confirmExpiresList) && out.confirmExpiresList[st.opIdx] != 0 {
			exp = out.confirmExpiresList[st.opIdx]
		}
		if out != nil && st.opIdx < len(out.confirmTokens) && out.confirmTokens[st.opIdx].IsValid() &&
			(len(st.itemID) > 0 || len(st.constraintKeys) > 0) {
			p.inProg.SetCachedMeta(st.itemKey, out.confirmTokens[st.opIdx], st.itemID, st.constraintKeys)
		}
		results[st.inputIdx].LeaseExpiresAtMS = exp
	}

	if hasPark {
		p.telemetry.recordPark(nowMS, req.Park.Pointer)
	}
	return queue.ConfirmLeaseBatchResp{Results: results}, nil
}

// AckLeaseBatch permanently acknowledges and removes multiple active confirmed
// leases in a single replicated WAL batch, preserving input order in Results.
func (p *Partition) AckLeaseBatch(ctx context.Context, req queue.AckLeaseBatchReq) (queue.AckLeaseBatchResp, error) {
	if p.closedAtomic.Load() {
		return queue.AckLeaseBatchResp{}, queue.ErrClosed
	}
	if p.Role() != RolePrimary {
		return queue.AckLeaseBatchResp{}, ErrNotPrimary
	}
	n := len(req.Items)
	if n == 0 {
		return queue.AckLeaseBatchResp{}, nil
	}
	if n > queue.MaxLeaseBatchItems {
		return queue.AckLeaseBatchResp{}, queue.ErrInvalidArg
	}

	type stagedAck struct {
		inputIdx    int
		opIdx       int
		pointer     queue.PointerKey
		claimedAtMS int64
		clientID    string
		curClientID string
	}

	nowMS := p.clock.NowMS()
	results := make([]queue.AckLeaseItemResult, n)
	ops := make([]WALOp, 0, n)
	staged := make([]stagedAck, 0, n)
	seen := make(map[queue.ItemKey]struct{}, n)

	for i := range req.Items {
		item := &req.Items[i]
		if _, dup := seen[item.ItemIDHash]; dup {
			results[i].Err = queue.ErrInvalidArg
			continue
		}
		seen[item.ItemIDHash] = struct{}{}
		if item.LeaseToken == 0 || item.IdempotencyTTLMS < 0 {
			results[i].Err = queue.ErrInvalidArg
			continue
		}
		cur, ok := p.inProg.ValidateRawToken(item.ItemIDHash, item.LeaseToken)
		if !ok {
			cid := item.ClientID
			if cid == "" {
				if existing, exists := p.inProg.Get(item.ItemIDHash); exists {
					cid = existing.ClientID
				}
			}
			p.telemetry.recordStaleTokenReject(nowMS, cid)
			results[i].Err = queue.ErrInvalidLease
			continue
		}
		opIdx := len(ops)
		ops = append(ops, WALOp{
			Kind:             OpAckLease,
			NowMS:            nowMS,
			Pointer:          cur.Pointer,
			ItemKey:          cur.ItemKey,
			GroupID:          cur.GroupID,
			AtMS:             cur.AtMS,
			EnqueueSeq:       cur.EnqueueSeq,
			HasToken:         true,
			Token:            cur.Token,
			ClientID:         item.ClientID,
			IdempotencyTTLMS: item.IdempotencyTTLMS,
		})
		staged = append(staged, stagedAck{
			inputIdx:    i,
			opIdx:       opIdx,
			pointer:     cur.Pointer,
			claimedAtMS: cur.ClaimedAtMS,
			clientID:    item.ClientID,
			curClientID: cur.ClientID,
		})
	}

	if len(ops) == 0 {
		return queue.AckLeaseBatchResp{Results: results}, nil
	}

	out, err := p.submitPrimaryOps(ctx, ops)
	if err != nil {
		return queue.AckLeaseBatchResp{}, err
	}

	for _, st := range staged {
		var opErr error
		if out != nil && st.opIdx < len(out.opErrs) {
			opErr = out.opErrs[st.opIdx]
		}
		if opErr != nil {
			if errors.Is(opErr, queue.ErrInvalidLease) {
				cid := st.clientID
				if cid == "" {
					cid = st.curClientID
				}
				p.telemetry.recordStaleTokenReject(nowMS, cid)
			}
			results[st.inputIdx].Err = opErr
			continue
		}
		p.telemetry.recordAck(nowMS, st.pointer, maxInt64(0, nowMS-st.claimedAtMS))
	}
	return queue.AckLeaseBatchResp{Results: results}, nil
}

// UnclaimAndPark atomically releases provisional reservations in DRAM and/or
// unclaims confirmed leases back to req.Pointer (optionally overriding AtMS via
// RequeueAtMS for confirmed items), and optionally parks req.Pointer until
// ParkWakeAtMS / ParkTTLMS.
func (p *Partition) UnclaimAndPark(ctx context.Context, req queue.UnclaimAndParkReq) error {
	if p.closedAtomic.Load() {
		return queue.ErrClosed
	}
	if p.Role() != RolePrimary {
		return ErrNotPrimary
	}
	if len(req.Items) == 0 && req.ParkWakeAtMS <= 0 && req.ParkTTLMS <= 0 {
		return queue.ErrInvalidArg
	}

	nowMS := p.clock.NowMS()
	ops := make([]WALOp, 0, len(req.Items)+1)
	var volItems []queue.AckLeaseReq
	seen := make(map[queue.ItemKey]struct{}, len(req.Items))

	for _, it := range req.Items {
		if it.LeaseToken == 0 {
			return queue.ErrInvalidArg
		}
		if _, dup := seen[it.ItemIDHash]; dup {
			return queue.ErrInvalidArg
		}
		seen[it.ItemIDHash] = struct{}{}

		if pe, ok := p.prov.Lookup(it.ItemIDHash); ok && pe.Token.Token == it.LeaseToken {
			if pe.Pointer != req.Pointer {
				return queue.ErrInvalidArg
			}
			volItems = append(volItems, it)
			continue
		}

		cur, ok := p.inProg.ValidateRawToken(it.ItemIDHash, it.LeaseToken)
		if !ok {
			cid := it.ClientID
			if cid == "" {
				cid = req.ClientID
			}
			p.telemetry.recordStaleTokenReject(nowMS, cid)
			return queue.ErrInvalidLease
		}
		if cur.Pointer != req.Pointer {
			return queue.ErrInvalidArg
		}

		targetAtMS := cur.AtMS
		if req.RequeueAtMS > 0 {
			targetAtMS = req.RequeueAtMS
		}
		op := WALOp{
			Kind:                OpUnclaim,
			NowMS:               nowMS,
			Pointer:             cur.Pointer,
			ItemKey:             cur.ItemKey,
			GroupID:             cur.GroupID,
			AtMS:                targetAtMS,
			OldAtMS:             cur.AtMS,
			HasOldAtMS:          true,
			EnqueueSeq:          cur.EnqueueSeq,
			Flags:               cur.Flags,
			Attempt:             cur.Attempt,
			HasToken:            true,
			Token:               cur.Token,
			ClientID:            it.ClientID,
			ScavengeCount:       cur.ScavengeCount,
			ProvisionalExpiries: cur.ProvisionalExpiries,
		}
		// Carry full body whenever AtMS changes or in-place mutation marked the
		// backing body dirty so Followers whose local tier is cold rewrite
		// cleanly with zero coldlog reads and zero 0x7B probes.
		if targetAtMS != cur.AtMS || cur.BodyDirty {
			body, err := p.readEntryBodyPrimary(ctx, cur)
			if err != nil {
				return err
			}
			op.ItemID = body.ItemID
			op.ConstraintKeys = body.ConstraintKeys
			op.Payload = body.Payload
			op.Flags = body.Flags
			op.Attempt = body.Attempt
			op.HasCarriedPayload = true
		}
		ops = append(ops, op)
	}

	isParking := (req.ParkWakeAtMS > 0 || req.ParkTTLMS > 0) && !queue.IsFinalizePointer(req.Pointer)
	if isParking {
		wakeAt := clampParkWakeAtMS(nowMS, req.ParkWakeAtMS, req.ParkTTLMS, p.cfg.MaxParkTTLMS)
		ops = append(ops, WALOp{
			Kind:         OpParkBucket,
			NowMS:        nowMS,
			Pointer:      req.Pointer,
			ParkWakeAtMS: wakeAt,
		})
	}

	releaseVolItems := func() {
		if len(volItems) == 0 {
			return
		}
		var notifications []readyNotification
		st := &p.stripes[req.Pointer.StripeIndex()]
		st.mu.Lock()
		h, d, found := st.store.LookupByPointer(req.Pointer)
		releasedAny := false
		for _, it := range volItems {
			if _, deleted := p.prov.DeleteIfRawToken(it.ItemIDHash, it.LeaseToken); deleted {
				releasedAny = true
				if found && d.ProvisionalCount() > 0 {
					_, _ = st.store.SubProvisional(h, 1)
				}
			}
		}
		if releasedAny && found {
			p.recordPointerReadyNotificationLocked(st, h, d, req.Pointer, &notifications)
		}
		st.mu.Unlock()
		p.dispatchReadyNotifications(notifications)
	}

	// Pure volatile unclaim without parking: release in DRAM with zero WAL writes.
	if len(ops) == 0 {
		releaseVolItems()
		return nil
	}

	out, err := p.submitPrimaryOps(ctx, ops)
	if err != nil {
		return err
	}
	// Release volatile items whenever the envelope committed (including when
	// OpParkBucket committed alongside a failed confirmed unclaim), so workers
	// never remain blocked on unreleased provisional reservations.
	committed := out == nil || !out.prevalidatedReject
	if committed {
		defer func() {
			releaseVolItems()
			if isParking {
				p.telemetry.recordPark(nowMS, req.Pointer)
			}
		}()
	}
	if out != nil && out.err != nil {
		if errors.Is(out.err, queue.ErrInvalidLease) {
			p.telemetry.recordStaleTokenReject(nowMS, req.ClientID)
		}
		return out.err
	}
	return nil
}

// CancelPointer cancels all hot, cold, provisional, and in-progress items on
// ptr, records a replicated pointer cancel tombstone, frees Arena handles, and
// releases the empty pointer cleanly. Ignored for dedicated finalize pointers.
func (p *Partition) CancelPointer(ctx context.Context, ptr queue.PointerKey) error {
	if p.closedAtomic.Load() {
		return queue.ErrClosed
	}
	if p.Role() != RolePrimary {
		return ErrNotPrimary
	}
	if queue.IsFinalizePointer(ptr) {
		return nil
	}
	op := WALOp{
		Kind:    OpCancelPointer,
		NowMS:   p.clock.NowMS(),
		Pointer: ptr,
	}
	out, err := p.submitPrimaryOps(ctx, []WALOp{op})
	if err != nil {
		return err
	}
	return out.err
}

type locatedItem struct {
	pointer             queue.PointerKey
	itemKey             queue.ItemKey
	groupID             [16]byte
	atMS                int64
	enqueueSeq          uint64
	flags               uint16
	attempt             uint32
	scavengeCount       uint32
	provisionalExpiries uint32
	body                itemBody
	inProg              bool
	provisional         bool
	isCold              bool
}

// locateItemPrimary finds a live item across inProg, hot descriptors, and
// coldstore on Primary without allocating any hot Arena bytes for cold items.
func (p *Partition) locateItemPrimary(ctx context.Context, itemKey queue.ItemKey, hintPtr *queue.PointerKey, needBody bool) (locatedItem, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	// 1. Check replicated inProg.
	if entry, ok := p.inProg.Get(itemKey); ok {
		loc := locatedItem{
			pointer:             entry.Pointer,
			itemKey:             entry.ItemKey,
			groupID:             entry.GroupID,
			atMS:                entry.AtMS,
			enqueueSeq:          entry.EnqueueSeq,
			flags:               entry.Flags,
			attempt:             entry.Attempt,
			scavengeCount:       entry.ScavengeCount,
			provisionalExpiries: entry.ProvisionalExpiries,
			inProg:              true,
			isCold:              entry.IsCold,
		}
		if needBody {
			body, err := p.readEntryBodyPrimary(ctx, entry)
			if err != nil {
				return locatedItem{}, false, err
			}
			body.Attempt = entry.Attempt
			body.Flags = entry.Flags
			body.ScavengeCount = entry.ScavengeCount
			body.ProvisionalExpiries = entry.ProvisionalExpiries
			loc.body = body
		}
		return loc, true, nil
	}

	// 2. Fast hint check from volatile provStore, then hot itemPtrHint index.
	if pe, ok := p.prov.Lookup(itemKey); ok {
		hintPtr = &pe.Pointer
	} else if hintPtr == nil {
		if packed, ok := p.itemPtrHint.Get(itemKey); ok {
			if ptr, found := p.lookupPointerByPackedQID(packed); found {
				hintPtr = &ptr
			}
		}
	}

	checkPointer := func(ptr queue.PointerKey) (locatedItem, bool, error) {
		st := &p.stripes[ptr.StripeIndex()]
		st.mu.Lock()
		h, d, found := st.store.LookupByPointer(ptr)
		if !found {
			st.mu.Unlock()
			return locatedItem{}, false, nil
		}
		qid := d.QueueID()
		coldCnt := d.ColdCount()
		hi, inHot, _ := st.store.GetByID(h, itemKey)
		var raw []byte
		var hasRaw bool
		if inHot {
			raw, hasRaw = p.arena.BytesCopy(ArenaHandle(hi.PayloadRef))
		}
		st.mu.Unlock()

		if inHot {
			if !hasRaw {
				return locatedItem{}, false, nil
			}
			body, err := decodeItemBody(raw)
			if err != nil {
				return locatedItem{}, false, err
			}
			if !isFinalizeItem(body.Flags, ptr, body.GroupID, hi.ItemKey) &&
				(p.tracker.isCanceled(hi.ItemKey, body.GroupID, ptr.Scope.L4, hi.EnqueueSeq) ||
					p.tracker.isPointerCanceledAt(ptr, hi.EnqueueSeq)) {
				return locatedItem{}, false, nil
			}
			return locatedItem{
				pointer:             ptr,
				itemKey:             hi.ItemKey,
				groupID:             body.GroupID,
				atMS:                hi.AtMS,
				enqueueSeq:          hi.EnqueueSeq,
				flags:               body.Flags,
				attempt:             body.Attempt,
				scavengeCount:       max(body.ScavengeCount, uint32(hi.ScavengeCount)),
				provisionalExpiries: max(body.ProvisionalExpiries, uint32(hi.ProvisionalExpiries)),
				body:                body,
				provisional:         p.prov.IsReserved(hi.ItemKey),
				isCold:              false,
			}, true, nil
		}

		if coldCnt == 0 || !p.cold.HasItem(qid, itemKey) {
			return locatedItem{}, false, nil
		}
		for attempt := 0; attempt < 2; attempt++ {
			ci, ok, err := p.lookupColdByItemKey(ctx, qid, itemKey)
			if err != nil || !ok {
				return locatedItem{}, false, err
			}
			if p.tracker.isItemTombstonedForPointer(ptr, ci.ItemKey, ci.EnqueueSeq) || p.tracker.isPointerCanceledAt(ptr, ci.EnqueueSeq) {
				return locatedItem{}, false, nil
			}
			body, err := func() (itemBody, error) {
				lease, rerr := p.readColdPayloadBatch(ctx, tenantIDFromL1(ptr.Scope.L1), []coldlog.PayloadRef{ci.Ref})
				if rerr != nil {
					return itemBody{}, rerr
				}
				defer lease.Release()
				return decodeItemBody(lease.Payload(0))
			}()
			if err != nil {
				if isTransientSegmentNotFound(err) {
					if attempt == 0 {
						continue
					}
					p.coldSegmentMissing.Add(1)
					return locatedItem{}, false, fmt.Errorf("%w: %w", ErrColdSegmentMissing, err)
				}
				return locatedItem{}, false, err
			}
			if !isFinalizeItem(body.Flags, ptr, body.GroupID, ci.ItemKey) &&
				p.tracker.isCanceled(ci.ItemKey, body.GroupID, ptr.Scope.L4, ci.EnqueueSeq) {
				return locatedItem{}, false, nil
			}
			return locatedItem{
				pointer:             ptr,
				itemKey:             ci.ItemKey,
				groupID:             body.GroupID,
				atMS:                ci.AtMS,
				enqueueSeq:          ci.EnqueueSeq,
				flags:               body.Flags,
				attempt:             body.Attempt,
				scavengeCount:       body.ScavengeCount,
				provisionalExpiries: body.ProvisionalExpiries,
				body:                body,
				provisional:         p.prov.IsReserved(ci.ItemKey),
				isCold:              true,
			}, true, nil
		}
		return locatedItem{}, false, nil
	}

	if hintPtr != nil && *hintPtr != (queue.PointerKey{}) {
		if loc, ok, err := checkPointer(*hintPtr); err != nil || ok {
			return loc, ok, err
		}
	}

	// 3. Scan all stripes for hot matches and bloom-filtered cold candidates.
	type coldCand struct {
		ptr queue.PointerKey
		qid uint64
	}
	var coldCands []coldCand

	for i := range p.stripes {
		st := &p.stripes[i]
		st.mu.Lock()
		var matchedHot bool
		var matchedPtr queue.PointerKey
		var matchedHI desc.HotItem
		var matchedRaw []byte
		for qid := range st.liveQIDs {
			h, d, ok := st.store.LookupByID(qid)
			if !ok {
				continue
			}
			ptr, okPtr := st.store.PointerKeyFor(d)
			if !okPtr {
				continue
			}
			if hi, inHot, _ := st.store.GetByID(h, itemKey); inHot {
				raw, hasRaw := p.arena.BytesCopy(ArenaHandle(hi.PayloadRef))
				if hasRaw {
					matchedHot = true
					matchedPtr = ptr
					matchedHI = hi
					matchedRaw = raw
					break
				}
			}
			if d.ColdCount() > 0 && p.cold.HasItem(qid, itemKey) {
				coldCands = append(coldCands, coldCand{ptr: ptr, qid: qid})
			}
		}
		st.mu.Unlock()

		if matchedHot {
			body, err := decodeItemBody(matchedRaw)
			if err != nil {
				return locatedItem{}, false, err
			}
			if !isFinalizeItem(body.Flags, matchedPtr, body.GroupID, matchedHI.ItemKey) &&
				(p.tracker.isCanceled(matchedHI.ItemKey, body.GroupID, matchedPtr.Scope.L4, matchedHI.EnqueueSeq) ||
					p.tracker.isPointerCanceledAt(matchedPtr, matchedHI.EnqueueSeq)) {
				continue
			}
			return locatedItem{
				pointer:             matchedPtr,
				itemKey:             matchedHI.ItemKey,
				groupID:             body.GroupID,
				atMS:                matchedHI.AtMS,
				enqueueSeq:          matchedHI.EnqueueSeq,
				flags:               body.Flags,
				attempt:             body.Attempt,
				scavengeCount:       max(body.ScavengeCount, uint32(matchedHI.ScavengeCount)),
				provisionalExpiries: max(body.ProvisionalExpiries, uint32(matchedHI.ProvisionalExpiries)),
				body:                body,
				provisional:         p.prov.IsReserved(matchedHI.ItemKey),
				isCold:              false,
			}, true, nil
		}
	}

	for _, cand := range coldCands {
		for attempt := 0; attempt < 2; attempt++ {
			ci, ok, err := p.lookupColdByItemKey(ctx, cand.qid, itemKey)
			if err != nil {
				return locatedItem{}, false, err
			}
			if !ok {
				break
			}
			if p.tracker.isItemTombstonedForPointer(cand.ptr, ci.ItemKey, ci.EnqueueSeq) || p.tracker.isPointerCanceledAt(cand.ptr, ci.EnqueueSeq) {
				break
			}
			body, err := func() (itemBody, error) {
				lease, rerr := p.readColdPayloadBatch(ctx, tenantIDFromL1(cand.ptr.Scope.L1), []coldlog.PayloadRef{ci.Ref})
				if rerr != nil {
					return itemBody{}, rerr
				}
				defer lease.Release()
				return decodeItemBody(lease.Payload(0))
			}()
			if err != nil {
				if isTransientSegmentNotFound(err) {
					if attempt == 0 {
						continue
					}
					p.coldSegmentMissing.Add(1)
					return locatedItem{}, false, fmt.Errorf("%w: %w", ErrColdSegmentMissing, err)
				}
				return locatedItem{}, false, err
			}
			if !isFinalizeItem(body.Flags, cand.ptr, body.GroupID, ci.ItemKey) &&
				p.tracker.isCanceled(ci.ItemKey, body.GroupID, cand.ptr.Scope.L4, ci.EnqueueSeq) {
				break
			}
			return locatedItem{
				pointer:             cand.ptr,
				itemKey:             ci.ItemKey,
				groupID:             body.GroupID,
				atMS:                ci.AtMS,
				enqueueSeq:          ci.EnqueueSeq,
				flags:               body.Flags,
				attempt:             body.Attempt,
				scavengeCount:       body.ScavengeCount,
				provisionalExpiries: body.ProvisionalExpiries,
				body:                body,
				provisional:         p.prov.IsReserved(ci.ItemKey),
				isCold:              true,
			}, true, nil
		}
	}

	return locatedItem{}, false, nil
}

// MutateItemByID deletes or updates (NewAtMS, ResetAttempt) an item by
// ItemIDHash across hot, cold, and in-progress tiers without requiring a
// LeaseToken. Always carries the item's logical coordinates (and full body on
// non-delete mutations) in the WAL so Follower replay performs zero cold
// payload reads and zero 0x7B exact-index probes.
func (p *Partition) MutateItemByID(ctx context.Context, req queue.MutateItemByIDReq) error {
	if p.closedAtomic.Load() {
		return queue.ErrClosed
	}
	if p.Role() != RolePrimary {
		return ErrNotPrimary
	}
	if req.ItemIDHash.IsZero() || req.IdempotencyTTLMS < 0 {
		return queue.ErrInvalidArg
	}
	if !req.Delete && !req.HasAtMS && !req.ResetAttempt {
		return queue.ErrInvalidArg
	}

	loc, found, err := p.locateItemPrimary(ctx, req.ItemIDHash, req.Pointer, !req.Delete)
	if err != nil {
		return err
	}
	if !found {
		return queue.ErrNotFound
	}
	if req.Delete && isFinalizeItem(loc.flags, loc.pointer, loc.groupID, loc.itemKey) {
		return queue.ErrNotFound
	}
	if req.UnleasedOnly && (loc.inProg || loc.provisional) {
		return queue.ErrItemLeased
	}

	nowMS := p.clock.NowMS()
	op := WALOp{
		Kind:                OpMutateItemByID,
		NowMS:               nowMS,
		Pointer:             loc.pointer,
		ItemKey:             loc.itemKey,
		GroupID:             loc.groupID,
		AtMS:                req.NewAtMS,
		OldAtMS:             loc.atMS,
		HasOldAtMS:          true,
		EnqueueSeq:          loc.enqueueSeq,
		Flags:               loc.flags,
		Attempt:             loc.attempt,
		ScavengeCount:       loc.scavengeCount,
		ProvisionalExpiries: loc.provisionalExpiries,
		MutateDelete:        req.Delete,
		IdempotencyTTLMS:    req.IdempotencyTTLMS,
		MutateHasAtMS:       req.HasAtMS,
		MutateResetAttempt:  req.ResetAttempt,
		MutateUnleasedOnly:  req.UnleasedOnly,
	}
	if !req.Delete {
		finalAttempt := loc.attempt
		if req.ResetAttempt {
			finalAttempt = 0
		}
		op.Attempt = finalAttempt
		op.ItemID = loc.body.ItemID
		op.ConstraintKeys = loc.body.ConstraintKeys
		op.Payload = loc.body.Payload
		op.HasCarriedPayload = true
	}

	out, err := p.submitPrimaryOps(ctx, []WALOp{op})
	if err != nil {
		return err
	}
	return out.err
}

// Deterministic WAL apply handlers for OpUnclaim, OpCancelPointer, OpMutateItemByID.

func (p *Partition) applyUnclaimLocked(
	ctx context.Context,
	opSeq partition.PartitionSeq,
	walSeq uint64,
	op *WALOp,
	notifications *[]readyNotification,
) error {
	if !op.HasToken {
		return queue.ErrInvalidLease
	}
	if err := op.Token.ValidateForPartition(p.partID, p.ownershipEpoch); err != nil {
		return err
	}
	cur, ok := p.inProg.Validate(op.ItemKey, op.Token)
	if !ok {
		return queue.ErrInvalidLease
	}

	droppedByCancel := !isFinalizeItem(cur.Flags, cur.Pointer, cur.GroupID, cur.ItemKey) &&
		(p.tracker.isCanceledAtOp(cur.ItemKey, cur.GroupID, cur.Pointer.Scope.L4, cur.EnqueueSeq, uint64(opSeq)) ||
			p.tracker.isPointerCanceledAtOp(cur.Pointer, cur.EnqueueSeq, uint64(opSeq)))
	targetAtMS := cur.AtMS
	if op.AtMS > 0 {
		targetAtMS = op.AtMS
	}
	isRecoveryPhantom := cur.SkipGroupRemove && p.tracker.isFutureRecoveryTombstoned(cur.ItemKey, cur.EnqueueSeq, uint64(opSeq))
	inPlaceCold := cur.IsCold && !op.HasCarriedPayload && !cur.BodyDirty && targetAtMS == cur.AtMS
	coldRewrite := !droppedByCancel && cur.IsCold && !isRecoveryPhantom && !inPlaceCold

	if droppedByCancel && cur.IsCold {
		p.tracker.addColdAckTombstone(cur.ItemKey, cur.EnqueueSeq, uint64(opSeq))
	}
	if coldRewrite {
		if err := p.persistColdRewriteMarker(ctx, cur.ItemKey, cur.EnqueueSeq, uint64(opSeq), cur.QueueID, 0, walSeq); err != nil {
			return err
		}
		p.tracker.recordColdRewriteMarker(cur.ItemKey, cur.EnqueueSeq, uint64(opSeq), cur.QueueID, 0, false)
		if cur.QueueID != 0 {
			if err := p.cold.DeleteItemWithWALSeq(ctx, cur.QueueID, cur.AtMS, cur.ItemKey, cur.EnqueueSeq, walSeq); err != nil {
				return err
			}
		}
		p.coldMutateGen.Add(1)
	}

	if !droppedByCancel && !isRecoveryPhantom {
		p.addTransitioningKey(cur.ItemKey)
		defer p.clearTransitioningKey(cur.ItemKey)
	}
	p.beginTierTransitionLocked()
	entry, ok := p.inProg.RemoveIfToken(op.ItemKey, op.Token)
	p.endTierTransitionLocked()
	if !ok {
		return queue.ErrInvalidLease
	}
	p.telemetry.recordInProgDelta(entry.ClientID, -1)

	srcStripe := &p.stripes[entry.Pointer.StripeIndex()]
	srcStripe.mu.Lock()
	if h, d, found := srcStripe.store.LookupByPointer(entry.Pointer); found {
		if d.InProgCount() > 0 {
			_, _ = srcStripe.store.SubInProg(h, 1)
		}
	}
	srcStripe.mu.Unlock()

	// Drop if canceled while leased (finalize jobs F are immune).
	if droppedByCancel {
		if entry.HotHandle != 0 {
			p.arena.Free(entry.HotHandle)
		}
		if entry.IsCold {
			if err := p.cold.DeleteItemWithWALSeq(ctx, entry.QueueID, entry.AtMS, entry.ItemKey, entry.EnqueueSeq, walSeq); err != nil {
				return err
			}
		}
		srcStripe.mu.Lock()
		if h, d, found := srcStripe.store.LookupByPointer(entry.Pointer); found {
			p.recordPointerReadyNotificationLocked(srcStripe, h, d, entry.Pointer, notifications)
			p.maybeReleaseEmptyPointerLocked(srcStripe, h, d)
		}
		srcStripe.mu.Unlock()
		if !entry.SkipGroupRemove {
			p.tracker.removeGroupItem(entry.QueueID, entry.GroupID)
		}
		toFin := p.runs.OnItemRemoved(entry.ItemKey)
		return p.commitFinalizeSpecsLocked(ctx, opSeq, walSeq, op.NowMS, toFin, notifications)
	}

	if isRecoveryPhantom {
		if entry.HotHandle != 0 {
			p.arena.Free(entry.HotHandle)
		}
		return nil
	}

	// Case 1: Cold item unclaimed in-place (same AtMS, no carried rewrite, clean body).
	if inPlaceCold {
		if entry.RecoveryPreDeleted {
			return nil
		}
		dstStripe := &p.stripes[entry.Pointer.StripeIndex()]
		dstStripe.mu.Lock()
		h, d, _, _, err := p.getOrCreatePointerLocked(dstStripe, entry.Pointer, false)
		if err != nil {
			dstStripe.mu.Unlock()
			return err
		}
		dstQID := packQID(int(entry.Pointer.StripeIndex()), d.QueueID())
		coldCnt := d.ColdCount() + 1
		coldMin, coldHeadSeq, hasCold := dstStripe.store.ColdMeta(h)
		coldMin, coldHeadSeq = updateColdMin(coldMin, coldHeadSeq, hasCold, targetAtMS, entry.EnqueueSeq)
		_ = p.setColdStateLocked(dstStripe, h, d, coldCnt, coldMin, coldHeadSeq)
		p.recordPointerReadyNotificationLocked(dstStripe, h, d, entry.Pointer, notifications)
		dstStripe.mu.Unlock()
		if entry.SkipGroupRemove {
			p.tracker.addGroupItem(dstQID, entry.Pointer.Scope.L4, entry.GroupID)
		}
		return nil
	}

	// Case 2: Cold item unclaimed with AtMS override using carried WAL body.
	// The old cold copy was already deleted before releasing inProg above.
	if entry.IsCold {
		dstQID, routedCold, err := p.insertExistingItemLocked(ctx, opSeq, walSeq, entry.Pointer, entry.ItemKey, entry.GroupID,
			targetAtMS, entry.EnqueueSeq, entry.Flags, entry.Attempt, entry.ScavengeCount, entry.ProvisionalExpiries,
			itemBody{
				Flags:               entry.Flags,
				Attempt:             entry.Attempt,
				ScavengeCount:       entry.ScavengeCount,
				ProvisionalExpiries: entry.ProvisionalExpiries,
				GroupID:             entry.GroupID,
				ItemID:              op.ItemID,
				ConstraintKeys:      op.ConstraintKeys,
				Payload:             op.Payload,
			}, op.NowMS, entry.QueueID, notifications)
		if err != nil {
			return err
		}
		p.tracker.clearColdRewritePending(entry.ItemKey, entry.EnqueueSeq)
		_, rawDstQID := unpackQID(dstQID)
		if routedCold && (p.tracker.isFutureRecoveryTombstoned(entry.ItemKey, entry.EnqueueSeq, uint64(opSeq)) ||
			p.tracker.isFutureScopeCanceled(rawDstQID, entry.GroupID, entry.EnqueueSeq, uint64(opSeq))) {
			p.tracker.markRecoveryMaterializedCold(entry.ItemKey, entry.EnqueueSeq)
		}
		if entry.SkipGroupRemove {
			p.tracker.addGroupItem(dstQID, entry.Pointer.Scope.L4, entry.GroupID)
		}
		return nil
	}

	// Case 3: Hot item unclaimed (preserving existing ArenaHandle when clean).
	if entry.BodyDirty {
		raw, exists := p.arena.BytesCopy(entry.HotHandle)
		if !exists {
			return queue.ErrNotFound
		}
		body, derr := decodeItemBody(raw)
		if derr != nil {
			p.arena.Free(entry.HotHandle)
			return derr
		}
		p.arena.Free(entry.HotHandle)
		body.Attempt = entry.Attempt
		body.Flags = entry.Flags
		body.ScavengeCount = entry.ScavengeCount
		body.ProvisionalExpiries = entry.ProvisionalExpiries
		dstQID, routedCold, err := p.insertExistingItemLocked(ctx, opSeq, walSeq, entry.Pointer, entry.ItemKey, entry.GroupID,
			targetAtMS, entry.EnqueueSeq, entry.Flags, entry.Attempt, entry.ScavengeCount, entry.ProvisionalExpiries,
			body, op.NowMS, entry.QueueID, notifications)
		if err != nil {
			return err
		}
		p.tracker.clearColdRewritePending(entry.ItemKey, entry.EnqueueSeq)
		_, rawDstQID := unpackQID(dstQID)
		if routedCold && (p.tracker.isFutureRecoveryTombstoned(entry.ItemKey, entry.EnqueueSeq, uint64(opSeq)) ||
			p.tracker.isFutureScopeCanceled(rawDstQID, entry.GroupID, entry.EnqueueSeq, uint64(opSeq))) {
			p.tracker.markRecoveryMaterializedCold(entry.ItemKey, entry.EnqueueSeq)
		}
		if entry.SkipGroupRemove {
			p.tracker.addGroupItem(dstQID, entry.Pointer.Scope.L4, entry.GroupID)
		}
		return nil
	}
	isFarFuture := targetAtMS > op.NowMS && uint64(targetAtMS)-uint64(op.NowMS) > uint64(p.cfg.DirectColdLeadMS)
	dstStripe := &p.stripes[entry.Pointer.StripeIndex()]
	dstStripe.mu.Lock()
	h, d, _, _, err := p.getOrCreatePointerLocked(dstStripe, entry.Pointer, false)
	if err != nil {
		dstStripe.mu.Unlock()
		p.arena.Free(entry.HotHandle)
		return err
	}
	qid := d.QueueID()
	dstQID := packQID(int(entry.Pointer.StripeIndex()), qid)
	routeCold := isFarFuture || int(d.HotLen()) >= p.cfg.HotHeadMaxItems
	if !routeCold {
		hi := desc.HotItem{
			AtMS:                targetAtMS,
			EnqueueSeq:          entry.EnqueueSeq,
			LastMutSeq:          uint64(opSeq),
			PayloadRef:          uint64(entry.HotHandle),
			ItemKey:             entry.ItemKey,
			GroupID:             entry.GroupID,
			Flags:               uint8(entry.Flags & 0xFF),
			Attempt:             uint8(min(entry.Attempt, math.MaxUint8)),
			ScavengeCount:       uint8(min(entry.ScavengeCount, math.MaxUint8)),
			ProvisionalExpiries: uint8(min(entry.ProvisionalExpiries, math.MaxUint8)),
		}
		if err := p.pushHotLocked(dstStripe, h, hi); err != nil {
			p.arena.Free(entry.HotHandle)
			dstStripe.mu.Unlock()
			return err
		}
		dstStripe.store.TouchLRU(h)
		p.itemPtrHint.Set(entry.ItemKey, dstQID)
		p.recordPointerReadyNotificationLocked(dstStripe, h, d, entry.Pointer, notifications)
		dstStripe.mu.Unlock()
		p.tracker.clearColdRewritePending(entry.ItemKey, entry.EnqueueSeq)
		if entry.SkipGroupRemove {
			p.tracker.addGroupItem(dstQID, entry.Pointer.Scope.L4, entry.GroupID)
		}
		return nil
	}
	dstStripe.mu.Unlock()

	raw, exists := p.arena.BytesCopy(entry.HotHandle)
	if !exists {
		return queue.ErrNotFound
	}
	if err := p.persistColdRewriteMarker(ctx, entry.ItemKey, entry.EnqueueSeq, uint64(opSeq), entry.QueueID, qid, walSeq); err != nil {
		p.arena.Free(entry.HotHandle)
		return err
	}
	p.tracker.recordColdRewriteMarker(entry.ItemKey, entry.EnqueueSeq, uint64(opSeq), entry.QueueID, qid, false)
	if _, err := p.cold.PutDirectCold(ctx, coldstore.SpillEntry{
		QueueID:     qid,
		AtMS:        targetAtMS,
		ItemKey:     entry.ItemKey,
		EnqueueSeq:  entry.EnqueueSeq,
		WALSeq:      walSeq,
		Attempt:     minUint16Attempt(entry.Attempt),
		Flags:       entry.Flags,
		EncodedLen:  uint32(len(raw)),
		GroupIDHash: groupIDHash64(entry.GroupID),
		Payload:     raw,
	}); err != nil {
		p.arena.Free(entry.HotHandle)
		return err
	}
	p.arena.Free(entry.HotHandle)

	dstStripe.mu.Lock()
	if h2, d2, ok := dstStripe.store.LookupByID(qid); ok {
		coldCnt := d2.ColdCount() + 1
		coldMin, coldHeadSeq, hasCold := dstStripe.store.ColdMeta(h2)
		coldMin, coldHeadSeq = updateColdMin(coldMin, coldHeadSeq, hasCold, targetAtMS, entry.EnqueueSeq)
		_ = p.setColdStateLocked(dstStripe, h2, d2, coldCnt, coldMin, coldHeadSeq)
		p.recordPointerReadyNotificationLocked(dstStripe, h2, d2, entry.Pointer, notifications)
	}
	dstStripe.mu.Unlock()
	p.tracker.clearColdRewritePending(entry.ItemKey, entry.EnqueueSeq)
	if p.tracker.isFutureRecoveryTombstoned(entry.ItemKey, entry.EnqueueSeq, uint64(opSeq)) ||
		p.tracker.isFutureScopeCanceled(qid, entry.GroupID, entry.EnqueueSeq, uint64(opSeq)) {
		p.tracker.markRecoveryMaterializedCold(entry.ItemKey, entry.EnqueueSeq)
	}
	if entry.SkipGroupRemove {
		p.tracker.addGroupItem(dstQID, entry.Pointer.Scope.L4, entry.GroupID)
	}
	return nil
}

func (p *Partition) applyCancelPointerLocked(
	ctx context.Context,
	opSeq partition.PartitionSeq,
	walSeq uint64,
	op *WALOp,
	notifications *[]readyNotification,
) error {
	if queue.IsFinalizePointer(op.Pointer) {
		return nil
	}
	p.tracker.addPointerCancel(op.Pointer, uint64(opSeq), walSeq)

	// Clear primary-local volatile provisional reservations on this pointer.
	removedProv := p.prov.DeleteByPointer(op.Pointer)

	// Remove all confirmed in-progress leases on this pointer.
	removedIP := p.inProg.RemoveByPointer(op.Pointer)
	var coldIPToDelete []InProgEntry
	for _, ip := range removedIP {
		p.telemetry.recordInProgDelta(ip.ClientID, -1)
		if ip.HotHandle != 0 {
			p.arena.Free(ip.HotHandle)
		}
		if ip.IsCold {
			coldIPToDelete = append(coldIPToDelete, ip)
		}
	}

	var toFree []ArenaHandle
	var coldQID uint64

	st := &p.stripes[op.Pointer.StripeIndex()]
	st.mu.Lock()
	h, d, found := st.store.LookupByPointer(op.Pointer)
	if found {
		if len(removedProv) > 0 && d.ProvisionalCount() > 0 {
			sub := uint16(min(len(removedProv), int(d.ProvisionalCount())))
			_, _ = st.store.SubProvisional(h, sub)
		}
		if len(removedIP) > 0 && d.InProgCount() > 0 {
			sub := uint32(min(len(removedIP), int(d.InProgCount())))
			_, _ = st.store.SubInProg(h, sub)
		}
		var hotKeys []queue.ItemKey
		_ = st.store.ForEachHot(h, func(it desc.HotItem) bool {
			hotKeys = append(hotKeys, it.ItemKey)
			return true
		})
		for _, k := range hotKeys {
			if hi, ok, _ := p.deleteHotByIDLocked(st, h, k); ok && hi.PayloadRef != 0 {
				toFree = append(toFree, ArenaHandle(hi.PayloadRef))
				p.itemPtrHint.Delete(k)
			}
		}
		if d.ColdCount() > 0 || len(coldIPToDelete) > 0 {
			coldQID = d.QueueID()
			_ = p.setColdStateLocked(st, h, d, 0, desc.EmptyWatermarkMS, 0)
		}
		if d.HasFlag(desc.FlagParked) {
			p.clearParkedLocked(st, h, d)
		}
		if d.HasFlag(desc.FlagSequential) {
			_ = st.store.ClearFlag(h, desc.FlagSequential)
		}
		p.recordPointerReadyNotificationLocked(st, h, d, op.Pointer, notifications)
		if !p.maybeReleaseEmptyPointerLocked(st, h, d) {
			p.tracker.releasePointer(d.QueueID(), op.Pointer.Scope.L4)
		}
	}
	st.mu.Unlock()

	for _, fh := range toFree {
		p.arena.Free(fh)
	}
	for _, ip := range coldIPToDelete {
		p.tracker.addColdAckTombstone(ip.ItemKey, ip.EnqueueSeq, uint64(opSeq))
		if err := p.persistColdAckTombstone(ctx, ip.ItemKey, ip.EnqueueSeq, uint64(opSeq), walSeq); err != nil {
			return err
		}
		if err := p.cold.DeleteItemWithWALSeq(ctx, ip.QueueID, ip.AtMS, ip.ItemKey, ip.EnqueueSeq, walSeq); err != nil {
			return err
		}
	}
	if coldQID != 0 {
		if err := p.cold.BulkCancel(ctx, coldQID, uint64(opSeq)); err != nil {
			return err
		}
	}

	toFin := p.runs.OnCancelPointer(op.Pointer.PointerHash())
	return p.commitFinalizeSpecsLocked(ctx, opSeq, walSeq, op.NowMS, toFin, notifications)
}

func (p *Partition) applyMutateItemByIDLocked(
	ctx context.Context,
	opSeq partition.PartitionSeq,
	walSeq uint64,
	op *WALOp,
	notifications *[]readyNotification,
) error {
	nowSec := msToSec(op.NowMS)
	if op.MutateDelete {
		if isFinalizeItem(op.Flags, op.Pointer, op.GroupID, op.ItemKey) {
			return queue.ErrNotFound
		}

		// 1. Check inProg.
		if entry, inIP := p.inProg.Get(op.ItemKey); inIP {
			if isFinalizeItem(entry.Flags, entry.Pointer, entry.GroupID, entry.ItemKey) {
				return queue.ErrNotFound
			}
			if op.MutateUnleasedOnly {
				return queue.ErrItemLeased
			}
			if entry.IsCold {
				p.tracker.addColdAckTombstone(entry.ItemKey, entry.EnqueueSeq, uint64(opSeq))
				if err := p.persistColdAckTombstone(ctx, entry.ItemKey, entry.EnqueueSeq, uint64(opSeq), walSeq); err != nil {
					return err
				}
				if entry.QueueID != 0 {
					if err := p.cold.DeleteItemWithWALSeq(ctx, entry.QueueID, entry.AtMS, entry.ItemKey, entry.EnqueueSeq, walSeq); err != nil {
						return err
					}
				}
			}
			if !func() bool {
				p.beginTierTransitionLocked()
				defer p.endTierTransitionLocked()
				removed, ok := p.inProg.Remove(op.ItemKey)
				if !ok {
					return false
				}
				p.telemetry.recordInProgDelta(removed.ClientID, -1)
				p.finishRemovedLeaseMemoryLocked(opSeq, removed, false, 0, notifications)
				if expSec, ok := seenExpirySec(op.NowMS, op.IdempotencyTTLMS); ok {
					p.seen.Add(op.ItemKey, expSec, nowSec)
				} else {
					p.seen.Prune(nowSec)
				}
				return true
			}() {
				return queue.ErrNotFound
			}
			toFin := p.runs.OnItemRemoved(op.ItemKey)
			return p.commitFinalizeSpecsLocked(ctx, opSeq, walSeq, op.NowMS, toFin, notifications)
		}

		// Clear any volatile provisional reservation on this item without
		// branching WAL apply outcome on primary-local p.prov.
		if pe, removedProv := p.prov.Delete(op.ItemKey); removedProv {
			st := &p.stripes[pe.Pointer.StripeIndex()]
			st.mu.Lock()
			if h, d, ok := st.store.LookupByPointer(pe.Pointer); ok && d.ProvisionalCount() > 0 {
				_, _ = st.store.SubProvisional(h, 1)
			}
			st.mu.Unlock()
		}

		// 2. Delete from hot or cold on op.Pointer (zero follower 0x7B probes).
		if op.Pointer != (queue.PointerKey{}) {
			st := &p.stripes[op.Pointer.StripeIndex()]
			st.mu.Lock()
			h, d, found := st.store.LookupByPointer(op.Pointer)
			if found {
				qid := d.QueueID()
				packedQID := packQID(int(op.Pointer.StripeIndex()), qid)
				p.beginTierTransitionLocked()
				hi, removedHot, _ := p.deleteHotByIDLocked(st, h, op.ItemKey)
				if removedHot {
					if isFinalizeHotItem(op.Pointer, hi) {
						_ = p.pushHotLocked(st, h, hi)
						p.endTierTransitionLocked()
						st.mu.Unlock()
						return queue.ErrNotFound
					}
					p.itemPtrHint.Delete(op.ItemKey)
					p.tracker.removeGroupItem(packedQID, hi.GroupID)
					p.recordPointerReadyNotificationLocked(st, h, d, op.Pointer, notifications)
					p.maybeReleaseEmptyPointerLocked(st, h, d)
					st.mu.Unlock()
					if hi.PayloadRef != 0 {
						p.arena.Free(ArenaHandle(hi.PayloadRef))
					}
					if hi.EnqueueSeq > 0 {
						p.tracker.addColdAckTombstone(op.ItemKey, hi.EnqueueSeq, uint64(opSeq))
					}
					if expSec, ok := seenExpirySec(op.NowMS, op.IdempotencyTTLMS); ok {
						p.seen.Add(op.ItemKey, expSec, nowSec)
					} else {
						p.seen.Prune(nowSec)
					}
					p.endTierTransitionLocked()
					toFin := p.runs.OnItemRemoved(op.ItemKey)
					return p.commitFinalizeSpecsLocked(ctx, opSeq, walSeq, op.NowMS, toFin, notifications)
				}
				p.endTierTransitionLocked()
				if d.ColdCount() > 0 && op.EnqueueSeq > 0 &&
					!p.tracker.isItemTombstonedForPointer(op.Pointer, op.ItemKey, op.EnqueueSeq) &&
					!p.tracker.isPointerCanceledAtOp(op.Pointer, op.EnqueueSeq, uint64(opSeq)) &&
					!p.tracker.isCanceledAtOp(op.ItemKey, op.GroupID, op.Pointer.Scope.L4, op.EnqueueSeq, uint64(opSeq)) {
					p.addTransitioningKey(op.ItemKey)
					defer p.clearTransitioningKey(op.ItemKey)
					p.beginTierTransitionLocked()
					coldMin, coldHeadSeq, hasCold := st.store.ColdMeta(h)
					if !hasCold {
						coldMin = desc.EmptyWatermarkMS
					}
					newCold := d.ColdCount() - 1
					if newCold == 0 {
						coldMin = desc.EmptyWatermarkMS
						coldHeadSeq = 0
					}
					_ = p.setColdStateLocked(st, h, d, newCold, coldMin, coldHeadSeq)
					p.endTierTransitionLocked()
					p.tracker.addColdAckTombstone(op.ItemKey, op.EnqueueSeq, uint64(opSeq))
					if _, removedProv := p.prov.Delete(op.ItemKey); removedProv && d.ProvisionalCount() > 0 {
						_, _ = st.store.SubProvisional(h, 1)
					}
					p.tracker.removeGroupItem(packedQID, op.GroupID)
					p.recordPointerReadyNotificationLocked(st, h, d, op.Pointer, notifications)
					p.maybeReleaseEmptyPointerLocked(st, h, d)
					st.mu.Unlock()

					if err := p.persistColdAckTombstone(ctx, op.ItemKey, op.EnqueueSeq, uint64(opSeq), walSeq); err != nil {
						return err
					}
					if err := p.cold.DeleteItemWithWALSeq(ctx, qid, op.OldAtMS, op.ItemKey, op.EnqueueSeq, walSeq); err != nil {
						return err
					}
					if expSec, ok := seenExpirySec(op.NowMS, op.IdempotencyTTLMS); ok {
						p.seen.Add(op.ItemKey, expSec, nowSec)
					} else {
						p.seen.Prune(nowSec)
					}
					toFin := p.runs.OnItemRemoved(op.ItemKey)
					return p.commitFinalizeSpecsLocked(ctx, opSeq, walSeq, op.NowMS, toFin, notifications)
				}
			}
			st.mu.Unlock()
		}

		return queue.ErrNotFound
	}

	// Non-delete metadata mutation (NewAtMS and/or ResetAttempt).
	p.seen.Prune(nowSec)

	// 1. Check inProg.
	if entry, inIP := p.inProg.Get(op.ItemKey); inIP {
		if op.MutateUnleasedOnly {
			return queue.ErrItemLeased
		}
		if !op.MutateHasAtMS {
			// In-place update on active lease (ResetAttempt only).
			newAttempt := entry.Attempt
			if op.MutateResetAttempt {
				newAttempt = 0
			}
			var newHotHandle ArenaHandle
			if !entry.IsCold && entry.HotHandle != 0 && op.MutateResetAttempt {
				if raw, exists := p.arena.BytesCopy(entry.HotHandle); exists {
					if body, derr := decodeItemBody(raw); derr == nil {
						body.Attempt = 0
						enc := encodeItemBody(body)
						if nh, aerr := p.arena.Alloc(entry.Pointer.Scope.L1, enc); aerr == nil {
							newHotHandle = nh
						}
					}
				}
			}
			p.inProg.Mutate(op.ItemKey, func(e *InProgEntry) {
				e.Attempt = newAttempt
				e.LastMutSeq = uint64(opSeq)
				if newHotHandle != 0 {
					old := e.HotHandle
					e.HotHandle = newHotHandle
					e.BodyDirty = false
					if old != 0 {
						p.arena.Free(old)
					}
				} else if op.MutateResetAttempt {
					e.BodyDirty = true
				}
			})
			return nil
		}

		// Reschedule InProg item out of lease back into queued state at op.AtMS.
		isRecoveryPhantom := entry.SkipGroupRemove && p.tracker.isFutureRecoveryTombstoned(entry.ItemKey, entry.EnqueueSeq, uint64(opSeq))
		if entry.IsCold && !isRecoveryPhantom {
			if err := p.persistColdRewriteMarker(ctx, entry.ItemKey, entry.EnqueueSeq, uint64(opSeq), entry.QueueID, 0, walSeq); err != nil {
				return err
			}
			p.tracker.recordColdRewriteMarker(entry.ItemKey, entry.EnqueueSeq, uint64(opSeq), entry.QueueID, 0, false)
			if entry.QueueID != 0 {
				if err := p.cold.DeleteItemWithWALSeq(ctx, entry.QueueID, entry.AtMS, entry.ItemKey, entry.EnqueueSeq, walSeq); err != nil {
					return err
				}
			}
			p.coldMutateGen.Add(1)
		}
		if !isRecoveryPhantom {
			p.addTransitioningKey(entry.ItemKey)
			defer p.clearTransitioningKey(entry.ItemKey)
		}
		p.beginTierTransitionLocked()
		removed, ok := p.inProg.Remove(op.ItemKey)
		p.endTierTransitionLocked()
		if !ok {
			return queue.ErrNotFound
		}
		p.telemetry.recordInProgDelta(removed.ClientID, -1)
		st := &p.stripes[removed.Pointer.StripeIndex()]
		st.mu.Lock()
		if h, d, found := st.store.LookupByPointer(removed.Pointer); found && d.InProgCount() > 0 {
			_, _ = st.store.SubInProg(h, 1)
		}
		st.mu.Unlock()

		var body itemBody
		if op.HasCarriedPayload {
			body = itemBody{
				Flags:               removed.Flags,
				Attempt:             removed.Attempt,
				ScavengeCount:       removed.ScavengeCount,
				ProvisionalExpiries: removed.ProvisionalExpiries,
				GroupID:             removed.GroupID,
				ItemID:              op.ItemID,
				ConstraintKeys:      op.ConstraintKeys,
				Payload:             op.Payload,
			}
		} else if !removed.IsCold && removed.HotHandle != 0 {
			raw, exists := p.arena.BytesCopy(removed.HotHandle)
			if !exists {
				return queue.ErrNotFound
			}
			var derr error
			body, derr = decodeItemBody(raw)
			if derr != nil {
				p.arena.Free(removed.HotHandle)
				return derr
			}
		}
		if isRecoveryPhantom {
			if removed.HotHandle != 0 {
				p.arena.Free(removed.HotHandle)
			}
			return nil
		}
		if removed.HotHandle != 0 {
			p.arena.Free(removed.HotHandle)
		}
		newAttempt := removed.Attempt
		if op.MutateResetAttempt {
			newAttempt = 0
		}
		body.Attempt = newAttempt
		body.Flags = removed.Flags
		body.ScavengeCount = removed.ScavengeCount
		body.ProvisionalExpiries = removed.ProvisionalExpiries
		dstQID, routedCold, err := p.insertExistingItemLocked(ctx, opSeq, walSeq, removed.Pointer, removed.ItemKey, removed.GroupID,
			op.AtMS, removed.EnqueueSeq, removed.Flags, newAttempt, removed.ScavengeCount, removed.ProvisionalExpiries,
			body, op.NowMS, removed.QueueID, notifications)
		if err != nil {
			return err
		}
		p.tracker.clearColdRewritePending(removed.ItemKey, removed.EnqueueSeq)
		_, rawDstQID := unpackQID(dstQID)
		if routedCold && (p.tracker.isFutureRecoveryTombstoned(removed.ItemKey, removed.EnqueueSeq, uint64(opSeq)) ||
			p.tracker.isFutureScopeCanceled(rawDstQID, removed.GroupID, removed.EnqueueSeq, uint64(opSeq))) {
			p.tracker.markRecoveryMaterializedCold(removed.ItemKey, removed.EnqueueSeq)
		}
		if removed.SkipGroupRemove {
			p.tracker.addGroupItem(dstQID, removed.Pointer.Scope.L4, removed.GroupID)
		}
		return nil
	}

	// Clear any volatile provisional reservation before mutating queued item
	// without branching WAL apply outcome on primary-local p.prov.
	if pe, removedProv := p.prov.Delete(op.ItemKey); removedProv {
		st := &p.stripes[pe.Pointer.StripeIndex()]
		st.mu.Lock()
		if h, d, ok := st.store.LookupByPointer(pe.Pointer); ok && d.ProvisionalCount() > 0 {
			_, _ = st.store.SubProvisional(h, 1)
		}
		st.mu.Unlock()
	}

	if op.Pointer == (queue.PointerKey{}) {
		return queue.ErrNotFound
	}

	st := &p.stripes[op.Pointer.StripeIndex()]
	st.mu.Lock()
	h, d, found := st.store.LookupByPointer(op.Pointer)
	if !found {
		st.mu.Unlock()
		return queue.ErrNotFound
	}
	qid := d.QueueID()

	// 2. Check hot tier.
	p.beginTierTransitionLocked()
	hi, removedHot, _ := p.deleteHotByIDLocked(st, h, op.ItemKey)
	if removedHot {
		p.addTransitioningKey(op.ItemKey)
		defer p.clearTransitioningKey(op.ItemKey)
	}
	p.endTierTransitionLocked()
	if removedHot {
		p.itemPtrHint.Delete(op.ItemKey)
		raw, hasRaw := p.arena.BytesCopy(ArenaHandle(hi.PayloadRef))
		st.mu.Unlock()
		if hi.PayloadRef != 0 {
			p.arena.Free(ArenaHandle(hi.PayloadRef))
		}
		if !hasRaw {
			return queue.ErrNotFound
		}
		body, derr := decodeItemBody(raw)
		if derr != nil {
			return derr
		}
		newAtMS := hi.AtMS
		if op.MutateHasAtMS {
			newAtMS = op.AtMS
		}
		newAttempt := body.Attempt
		if op.MutateResetAttempt {
			newAttempt = 0
		}
		body.Attempt = newAttempt
		_, routedCold, err := p.insertExistingItemLocked(ctx, opSeq, walSeq, op.Pointer, hi.ItemKey, body.GroupID,
			newAtMS, hi.EnqueueSeq, body.Flags, newAttempt,
			max(body.ScavengeCount, uint32(hi.ScavengeCount)),
			max(body.ProvisionalExpiries, uint32(hi.ProvisionalExpiries)),
			body, op.NowMS, qid, notifications)
		if err == nil {
			p.tracker.clearColdRewritePending(hi.ItemKey, hi.EnqueueSeq)
			if routedCold && (p.tracker.isFutureRecoveryTombstoned(hi.ItemKey, hi.EnqueueSeq, uint64(opSeq)) ||
				p.tracker.isFutureScopeCanceled(qid, body.GroupID, hi.EnqueueSeq, uint64(opSeq))) {
				p.tracker.markRecoveryMaterializedCold(hi.ItemKey, hi.EnqueueSeq)
			}
		}
		return err
	}

	// 3. Check cold tier (using carried payload from WALOp: zero follower cold reads/probes).
	pendingRewrite := p.tracker.isColdRewritePending(op.ItemKey, op.EnqueueSeq, uint64(opSeq))
	if (d.ColdCount() > 0 || pendingRewrite) && op.HasCarriedPayload && op.EnqueueSeq > 0 &&
		!p.tracker.isItemTombstonedForPointer(op.Pointer, op.ItemKey, op.EnqueueSeq) &&
		!p.tracker.isPointerCanceledAtOp(op.Pointer, op.EnqueueSeq, uint64(opSeq)) &&
		!p.tracker.isCanceledAtOp(op.ItemKey, op.GroupID, op.Pointer.Scope.L4, op.EnqueueSeq, uint64(opSeq)) {
		st.mu.Unlock()
		p.addTransitioningKey(op.ItemKey)
		defer p.clearTransitioningKey(op.ItemKey)
		p.beginTierTransitionLocked()
		p.endTierTransitionLocked()

		if err := p.persistColdRewriteMarker(ctx, op.ItemKey, op.EnqueueSeq, uint64(opSeq), qid, 0, walSeq); err != nil {
			return err
		}
		p.tracker.recordColdRewriteMarker(op.ItemKey, op.EnqueueSeq, uint64(opSeq), qid, 0, false)
		if err := p.cold.DeleteItemWithWALSeq(ctx, qid, op.OldAtMS, op.ItemKey, op.EnqueueSeq, walSeq); err != nil {
			return err
		}

		st.mu.Lock()
		p.coldMutateGen.Add(1)
		if _, removedProv := p.prov.Delete(op.ItemKey); removedProv {
			if h2, d2, ok := st.store.LookupByPointer(op.Pointer); ok && d2.ProvisionalCount() > 0 {
				_, _ = st.store.SubProvisional(h2, 1)
			}
		}
		if !pendingRewrite {
			if h2, d2, ok := st.store.LookupByPointer(op.Pointer); ok && d2.ColdCount() > 0 {
				coldMin, coldHeadSeq, hasCold := st.store.ColdMeta(h2)
				if !hasCold {
					coldMin = desc.EmptyWatermarkMS
				}
				newCold := d2.ColdCount() - 1
				if newCold == 0 {
					coldMin = desc.EmptyWatermarkMS
					coldHeadSeq = 0
				}
				_ = p.setColdStateLocked(st, h2, d2, newCold, coldMin, coldHeadSeq)
			}
		}
		st.mu.Unlock()

		newAtMS := op.OldAtMS
		if op.MutateHasAtMS {
			newAtMS = op.AtMS
		}
		newAttempt := op.Attempt
		if op.MutateResetAttempt {
			newAttempt = 0
		}
		body := itemBody{
			Flags:               op.Flags,
			Attempt:             newAttempt,
			ScavengeCount:       op.ScavengeCount,
			ProvisionalExpiries: op.ProvisionalExpiries,
			GroupID:             op.GroupID,
			ItemID:              op.ItemID,
			ConstraintKeys:      op.ConstraintKeys,
			Payload:             op.Payload,
		}
		_, routedCold, err := p.insertExistingItemLocked(ctx, opSeq, walSeq, op.Pointer, op.ItemKey, op.GroupID,
			newAtMS, op.EnqueueSeq, op.Flags, newAttempt, op.ScavengeCount, op.ProvisionalExpiries,
			body, op.NowMS, qid, notifications)
		if err == nil {
			p.tracker.clearColdRewritePending(op.ItemKey, op.EnqueueSeq)
			if routedCold && (p.tracker.isFutureRecoveryTombstoned(op.ItemKey, op.EnqueueSeq, uint64(opSeq)) ||
				p.tracker.isFutureScopeCanceled(qid, op.GroupID, op.EnqueueSeq, uint64(opSeq))) {
				p.tracker.markRecoveryMaterializedCold(op.ItemKey, op.EnqueueSeq)
			}
		}
		return err
	}
	st.mu.Unlock()
	return queue.ErrNotFound
}

// insertExistingItemLocked re-inserts an already-live mutated or unclaimed item
// into hot Arena or coldstore without re-running new-item duplicate/runTracker
// admission checks. Caller holds p.commitMu.
func (p *Partition) insertExistingItemLocked(
	ctx context.Context,
	opSeq partition.PartitionSeq,
	walSeq uint64,
	ptr queue.PointerKey,
	itemKey queue.ItemKey,
	groupID [16]byte,
	atMS int64,
	enqueueSeq uint64,
	flags uint16,
	attempt uint32,
	scavengeCount uint32,
	provisionalExpiries uint32,
	body itemBody,
	nowMS int64,
	rewriteSrcQID uint64,
	notifications *[]readyNotification,
) (uint64, bool, error) {
	encoded := encodeItemBody(body)
	isFarFuture := atMS > nowMS && uint64(atMS)-uint64(nowMS) > uint64(p.cfg.DirectColdLeadMS)
	oversized := len(encoded) > queue.MaxItemPayloadBytes

	st := &p.stripes[ptr.StripeIndex()]
	st.mu.Lock()
	h, d, _, _, err := p.getOrCreatePointerLocked(st, ptr, false)
	if err != nil {
		st.mu.Unlock()
		return 0, false, err
	}
	qid := d.QueueID()
	packedQID := packQID(int(ptr.StripeIndex()), qid)

	routeCold := isFarFuture || oversized || int(d.HotLen()) >= p.cfg.HotHeadMaxItems
	var hotHandle ArenaHandle
	if !routeCold {
		var aerr error
		hotHandle, aerr = p.arena.Alloc(ptr.Scope.L1, encoded)
		if aerr != nil {
			routeCold = true
		}
	}

	if !routeCold {
		hi := desc.HotItem{
			AtMS:                atMS,
			EnqueueSeq:          enqueueSeq,
			LastMutSeq:          uint64(opSeq),
			PayloadRef:          uint64(hotHandle),
			ItemKey:             itemKey,
			GroupID:             groupID,
			Flags:               uint8(flags & 0xFF),
			Attempt:             uint8(min(attempt, math.MaxUint8)),
			ScavengeCount:       uint8(min(scavengeCount, math.MaxUint8)),
			ProvisionalExpiries: uint8(min(provisionalExpiries, math.MaxUint8)),
		}
		if err := p.pushHotLocked(st, h, hi); err != nil {
			p.arena.Free(hotHandle)
			st.mu.Unlock()
			return 0, false, err
		}
		st.store.TouchLRU(h)
		p.itemPtrHint.Set(itemKey, packedQID)
		p.recordPointerReadyNotificationLocked(st, h, d, ptr, notifications)
		st.mu.Unlock()
		p.tracker.noteScopePointer(packedQID, ptr.Scope.L4)
		return packedQID, false, nil
	}
	st.mu.Unlock()

	if err := p.persistColdRewriteMarker(ctx, itemKey, enqueueSeq, uint64(opSeq), rewriteSrcQID, qid, walSeq); err != nil {
		return 0, false, err
	}
	p.tracker.recordColdRewriteMarker(itemKey, enqueueSeq, uint64(opSeq), rewriteSrcQID, qid, false)

	if _, err := p.cold.PutDirectCold(ctx, coldstore.SpillEntry{
		QueueID:     qid,
		AtMS:        atMS,
		ItemKey:     itemKey,
		EnqueueSeq:  enqueueSeq,
		WALSeq:      walSeq,
		Attempt:     minUint16Attempt(attempt),
		Flags:       flags,
		EncodedLen:  uint32(len(encoded)),
		GroupIDHash: groupIDHash64(groupID),
		Payload:     encoded,
	}); err != nil {
		return 0, false, err
	}

	st.mu.Lock()
	if h2, d2, ok := st.store.LookupByID(qid); ok {
		coldCnt := d2.ColdCount() + 1
		coldMin, coldHeadSeq, hasCold := st.store.ColdMeta(h2)
		coldMin, coldHeadSeq = updateColdMin(coldMin, coldHeadSeq, hasCold, atMS, enqueueSeq)
		_ = p.setColdStateLocked(st, h2, d2, coldCnt, coldMin, coldHeadSeq)
		p.recordPointerReadyNotificationLocked(st, h2, d2, ptr, notifications)
	}
	st.mu.Unlock()
	p.tracker.noteScopePointer(packedQID, ptr.Scope.L4)
	return packedQID, true, nil
}
