package cluster

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/inngest/inngest/pkg/experimental/statestore/outbox"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
)

const (
	// queuePartOutboxTag distinguishes replicated atomic outbox delivery/retire
	// batches from queuev2 WALOp batches (0x01) and partition control ops (0xF0)
	// inside wal.RecPartitionBatch envelopes.
	queuePartOutboxTag     byte  = 0xF1
	queueOutboxBatchVer    uint8 = 1
	enqueueOutboxPayloadV1 uint8 = 1

	outboxPebbleOpSet      byte = 1
	outboxPebbleOpDelete   byte = 2
	outboxPebbleOpDelRange byte = 3

	// OutboxReasonInvalidEnqueueReq is the permanent rejection reason persisted
	// when an OpKindEnqueue intent carries a malformed or invalid EnqueueReq.
	OutboxReasonInvalidEnqueueReq uint16 = 1
	// OutboxReasonDuplicateItem is the permanent rejection reason persisted when
	// an OpKindEnqueue intent targets an ItemKey already live in the partition.
	OutboxReasonDuplicateItem uint16 = 2
	// OutboxReasonCanceledItem is retained for outcome-code compatibility
	// (unused under point-in-time cancel semantics where earlier cancels never
	// reject later enqueues).
	OutboxReasonCanceledItem uint16 = 3
)

// OutboxRetireResult reports the durable result of RetireOutbox.
type OutboxRetireResult struct {
	AppliedThrough partition.PartitionSeq
	HasMore        bool
}

// EnqueueOutboxPayload carries a queue.EnqueueReq inside an outbox.Intent of
// kind outbox.OpKindEnqueue.
type EnqueueOutboxPayload struct {
	Req stqueue.EnqueueReq
}

// EncodeEnqueueOutboxPayload deterministically encodes req for delivery inside
// an outbox.Intent of kind outbox.OpKindEnqueue.
func EncodeEnqueueOutboxPayload(req stqueue.EnqueueReq) ([]byte, error) {
	if _, err := validateGroupEnqueueReq(&req); err != nil {
		return nil, err
	}
	w := newBinWriter(1 + stqueue.PointerKeyWireLen + 64 + len(req.ItemID) + len(req.ConstraintKeys) + len(req.Payload))
	w.PutUint8(enqueueOutboxPayloadV1)
	var ptrBuf [stqueue.PointerKeyWireLen]byte
	req.Pointer.EncodeCanonical(&ptrBuf)
	w.Buf = append(w.Buf, ptrBuf[:]...)
	w.PutBytes(req.ItemID)
	w.Buf = append(w.Buf, req.GroupID[:]...)
	w.PutUint64(uint64(req.AtMS))
	flags := req.Flags &^ stqueue.ItemFlagFinalize
	if req.FinalizeOnEmpty {
		flags |= stqueue.ItemFlagFinalizeOnEmpty
	}
	w.PutUint16(flags)
	w.PutUint32(req.Attempt)
	w.PutUint16(req.PointerFlags)
	var seqByte uint8
	if req.Sequential {
		seqByte = 1
	}
	w.PutUint8(seqByte)
	w.PutBytes(req.ConstraintKeys)
	w.PutBytes(req.Payload)
	return w.Buf, nil
}

// DecodeEnqueueOutboxPayload decodes a binary EnqueueOutboxPayload into a
// queue.EnqueueReq.
func DecodeEnqueueOutboxPayload(raw []byte) (stqueue.EnqueueReq, error) {
	if len(raw) < 1+stqueue.PointerKeyWireLen {
		return stqueue.EnqueueReq{}, fmt.Errorf("%w: truncated enqueue outbox payload", ErrInvalidMessage)
	}
	r := newBinReader(raw)
	ver, err := r.GetUint8()
	if err != nil {
		return stqueue.EnqueueReq{}, err
	}
	if ver != enqueueOutboxPayloadV1 {
		return stqueue.EnqueueReq{}, fmt.Errorf("%w: unsupported enqueue outbox payload version %d", ErrInvalidMessage, ver)
	}
	if r.Remaining() < stqueue.PointerKeyWireLen {
		return stqueue.EnqueueReq{}, fmt.Errorf("%w: truncated pointer in enqueue outbox payload", ErrInvalidMessage)
	}
	ptr := stqueue.DecodePointerKey(r.B[r.Off : r.Off+stqueue.PointerKeyWireLen])
	r.Off += stqueue.PointerKeyWireLen

	itemID, err := r.GetBytes()
	if err != nil {
		return stqueue.EnqueueReq{}, err
	}
	if r.Remaining() < 16 {
		return stqueue.EnqueueReq{}, fmt.Errorf("%w: truncated group id in enqueue outbox payload", ErrInvalidMessage)
	}
	var groupID [16]byte
	copy(groupID[:], r.B[r.Off:r.Off+16])
	r.Off += 16

	atU, err := r.GetUint64()
	if err != nil {
		return stqueue.EnqueueReq{}, err
	}
	flags, err := r.GetUint16()
	if err != nil {
		return stqueue.EnqueueReq{}, err
	}
	attempt, err := r.GetUint32()
	if err != nil {
		return stqueue.EnqueueReq{}, err
	}
	ptrFlags, err := r.GetUint16()
	if err != nil {
		return stqueue.EnqueueReq{}, err
	}
	seqB, err := r.GetUint8()
	if err != nil {
		return stqueue.EnqueueReq{}, err
	}
	ck, err := r.GetBytes()
	if err != nil {
		return stqueue.EnqueueReq{}, err
	}
	payload, err := r.GetBytes()
	if err != nil {
		return stqueue.EnqueueReq{}, err
	}
	if err := r.CheckDone(); err != nil {
		return stqueue.EnqueueReq{}, err
	}
	flags &= ^stqueue.ItemFlagFinalize
	req := stqueue.EnqueueReq{
		Pointer:         ptr,
		ItemID:          itemID,
		GroupID:         groupID,
		AtMS:            int64(atU),
		Flags:           flags,
		Attempt:         attempt,
		PointerFlags:    ptrFlags,
		Sequential:      seqB != 0,
		ConstraintKeys:  ck,
		Payload:         payload,
		FinalizeOnEmpty: flags&stqueue.ItemFlagFinalizeOnEmpty != 0,
	}
	if _, err := validateGroupEnqueueReq(&req); err != nil {
		return stqueue.EnqueueReq{}, err
	}
	return req, nil
}

type outboxPebbleOp struct {
	kind   byte
	key    []byte
	val    []byte
	end    []byte
	hasEnd bool
}

type outboxBatchPayload struct {
	pebbleOps  []outboxPebbleOp
	queueBytes []byte
}

func isQueuePartOutboxPayload(payload []byte) bool {
	return len(payload) > 0 && payload[0] == queuePartOutboxTag
}

func encodeOutboxBatchPayload(pebbleOps []outboxPebbleOp, queueOps []queueengine.WALOp) ([]byte, error) {
	var queueBytes []byte
	if len(queueOps) > 0 {
		var err error
		queueBytes, err = queueengine.EncodeBatchOps(queueOps)
		if err != nil {
			return nil, err
		}
	}
	est := 16 + len(queueBytes)
	for _, op := range pebbleOps {
		est += 10 + len(op.key) + len(op.val) + len(op.end)
	}
	w := newBinWriter(est)
	w.PutUint8(queuePartOutboxTag)
	w.PutUint8(queueOutboxBatchVer)
	w.PutUint32(uint32(len(pebbleOps)))
	for _, op := range pebbleOps {
		w.PutUint8(op.kind)
		w.PutBytes(op.key)
		switch op.kind {
		case outboxPebbleOpSet:
			w.PutBytes(op.val)
		case outboxPebbleOpDelete:
			// key only
		case outboxPebbleOpDelRange:
			if op.hasEnd {
				w.PutUint8(1)
				w.PutBytes(op.end)
			} else {
				w.PutUint8(0)
			}
		default:
			return nil, fmt.Errorf("%w: unknown outbox pebble op %d", ErrInvalidMessage, op.kind)
		}
	}
	if len(queueBytes) > 0 {
		w.PutUint8(1)
		w.PutBytes(queueBytes)
	} else {
		w.PutUint8(0)
	}
	return w.Buf, nil
}

func decodeOutboxBatchPayload(raw []byte) (outboxBatchPayload, error) {
	if len(raw) < 7 || raw[0] != queuePartOutboxTag {
		return outboxBatchPayload{}, fmt.Errorf("%w: invalid outbox batch tag", ErrInvalidMessage)
	}
	r := newBinReader(raw[1:])
	ver, err := r.GetUint8()
	if err != nil {
		return outboxBatchPayload{}, err
	}
	if ver != queueOutboxBatchVer {
		return outboxBatchPayload{}, fmt.Errorf("%w: unsupported outbox batch version %d", ErrInvalidMessage, ver)
	}
	n, err := r.GetUint32()
	if err != nil {
		return outboxBatchPayload{}, err
	}
	if uint64(n) > uint64(r.Remaining()/5+1) || n > math.MaxInt32 {
		return outboxBatchPayload{}, fmt.Errorf("%w: implausible outbox pebble op count %d", ErrInvalidMessage, n)
	}
	ops := make([]outboxPebbleOp, 0, n)
	for range n {
		k, err := r.GetUint8()
		if err != nil {
			return outboxBatchPayload{}, err
		}
		key, err := r.GetBytes()
		if err != nil {
			return outboxBatchPayload{}, err
		}
		op := outboxPebbleOp{kind: k, key: key}
		switch k {
		case outboxPebbleOpSet:
			op.val, err = r.GetBytes()
			if err != nil {
				return outboxBatchPayload{}, err
			}
		case outboxPebbleOpDelete:
			// no value
		case outboxPebbleOpDelRange:
			hasEnd, err := r.GetUint8()
			if err != nil {
				return outboxBatchPayload{}, err
			}
			if hasEnd != 0 {
				op.hasEnd = true
				op.end, err = r.GetBytes()
				if err != nil {
					return outboxBatchPayload{}, err
				}
			}
		default:
			return outboxBatchPayload{}, fmt.Errorf("%w: unknown outbox pebble op %d", ErrInvalidMessage, k)
		}
		ops = append(ops, op)
	}
	hasQ, err := r.GetUint8()
	if err != nil {
		return outboxBatchPayload{}, err
	}
	var qBytes []byte
	if hasQ != 0 {
		qBytes, err = r.GetBytes()
		if err != nil {
			return outboxBatchPayload{}, err
		}
		if _, err := queueengine.DecodeBatchOps(qBytes); err != nil {
			return outboxBatchPayload{}, err
		}
	}
	if err := r.CheckDone(); err != nil {
		return outboxBatchPayload{}, err
	}
	return outboxBatchPayload{pebbleOps: ops, queueBytes: qBytes}, nil
}

type outboxPebbleOpRecorder struct {
	ops []outboxPebbleOp
}

func (r *outboxPebbleOpRecorder) Set(logicalKey, value []byte) error {
	r.ops = append(r.ops, outboxPebbleOp{
		kind: outboxPebbleOpSet,
		key:  slices.Clone(logicalKey),
		val:  slices.Clone(value),
	})
	return nil
}

func (r *outboxPebbleOpRecorder) Delete(logicalKey []byte) error {
	r.ops = append(r.ops, outboxPebbleOp{
		kind: outboxPebbleOpDelete,
		key:  slices.Clone(logicalKey),
	})
	return nil
}

func (r *outboxPebbleOpRecorder) DeleteRange(startLogical, endLogical []byte) error {
	r.ops = append(r.ops, outboxPebbleOp{
		kind:   outboxPebbleOpDelRange,
		key:    slices.Clone(startLogical),
		end:    slices.Clone(endLogical),
		hasEnd: endLogical != nil,
	})
	return nil
}

func applyOutboxPebbleOpsToWriter(w outbox.BatchWriter, ops []outboxPebbleOp) error {
	for _, op := range ops {
		switch op.kind {
		case outboxPebbleOpSet:
			if err := w.Set(op.key, op.val); err != nil {
				return err
			}
		case outboxPebbleOpDelete:
			if err := w.Delete(op.key); err != nil {
				return err
			}
		case outboxPebbleOpDelRange:
			var end []byte
			if op.hasEnd {
				end = op.end
			}
			if err := w.DeleteRange(op.key, end); err != nil {
				return err
			}
		default:
			return fmt.Errorf("%w: unknown outbox pebble op %d", ErrInvalidMessage, op.kind)
		}
	}
	return nil
}

type outboxQueueCollectorKey struct{}

type outboxQueueCollector struct {
	ops []queueengine.WALOp
}

// AppendOutboxQueueOp allows a custom outbox.DestHandler running inside
// QueueGroup.DeliverOutbox to emit deterministic queueengine.WALOps that commit
// atomically with the outbox sparse outcome on OutcomeAccepted.
func AppendOutboxQueueOp(ctx context.Context, op queueengine.WALOp) {
	if ctx == nil {
		return
	}
	if col, ok := ctx.Value(outboxQueueCollectorKey{}).(*outboxQueueCollector); ok && col != nil {
		col.ops = append(col.ops, op)
	}
}

type outboxPartitionCtxKey struct{}

// errWaitStagedItemKey is an internal transient error returned by
// handleOutboxEnqueue when an ItemKey is present in part.stagedItemKeys so
// DeliverOutbox releases stageMu and calls WaitCommittedSinceReset before
// committing a permanent OutboxReasonDuplicateItem rejection.
type errWaitStagedItemKey struct {
	lsn           uint64
	resetGen      uint64
	mustWaitApply bool
}

func (e errWaitStagedItemKey) Error() string {
	return fmt.Sprintf("wait staged item key lsn=%d resetGen=%d", e.lsn, e.resetGen)
}

func (g *QueueGroup) handleOutboxEnqueue(
	ctx context.Context,
	_ outbox.Txn,
	destPartSeq partition.PartitionSeq,
	intent outbox.Intent,
) (outbox.Outcome, error) {
	req, err := DecodeEnqueueOutboxPayload(intent.Payload)
	if err != nil {
		return outbox.Rejected(OutboxReasonInvalidEnqueueReq), nil
	}
	itemKey, err := validateGroupEnqueueReq(&req)
	if err != nil {
		return outbox.Rejected(OutboxReasonInvalidEnqueueReq), nil
	}
	// Pre-validate against both staged-but-unapplied item keys and queuev2
	// (inProg + hot + cold live duplicates, singletons, and seenRing) so
	// duplicates persist a deterministic Outcome without emitting a diverging
	// OpEnqueue op. Under point-in-time cancel semantics, earlier cancels never
	// reject later enqueues, so an outbox job sent before a cancel and
	// delivered after it is accepted and runs normally.
	part, _ := ctx.Value(outboxPartitionCtxKey{}).(*queueGroupPartition)
	if part != nil {
		if ent, dup := part.lookupStagedItemKey(itemKey); dup {
			if ent.mustWaitApply || (g.rt != nil && (ent.lsn > g.rt.CommittedLSN() || ent.resetGen != g.rt.ResetGen())) {
				return outbox.Outcome{}, errWaitStagedItemKey{
					lsn:           ent.lsn,
					resetGen:      ent.resetGen,
					mustWaitApply: ent.mustWaitApply,
				}
			}
			return outbox.Rejected(OutboxReasonDuplicateItem), nil
		}
		if part.qv2 != nil {
			if _, perr := part.qv2.PrevalidateEnqueue(ctx, req); perr != nil {
				if errors.Is(perr, stqueue.ErrDuplicateItem) || errors.Is(perr, stqueue.ErrIdempotentDuplicate) {
					return outbox.Rejected(OutboxReasonDuplicateItem), nil
				}
				return outbox.Outcome{}, perr
			}
		}
	}
	op := buildQueueWALEnqueueOp(req, itemKey, g.effectiveNowMS(part))
	AppendOutboxQueueOp(ctx, op)

	var meta [8 + 16]byte
	binary.BigEndian.PutUint64(meta[0:8], uint64(destPartSeq))
	copy(meta[8:24], itemKey[:])
	return outbox.Accepted(meta[:]), nil
}

// RegisterOutboxHandler registers an additional outbox.DestHandler on this
// QueueGroup's outbox.DestRegistry.
func (g *QueueGroup) RegisterOutboxHandler(kind outbox.OpKind, h outbox.DestHandler) error {
	return g.outboxReg.Register(kind, h)
}

// OutboxRegistry returns the group's outbox.DestRegistry.
func (g *QueueGroup) OutboxRegistry() *outbox.DestRegistry {
	return g.outboxReg
}

// DeliverOutbox executes intent with exactly-once semantics on partID fenced by
// epoch, obeying the single-outbox.Txn primary-staging contract. Under
// DeferEngineApply, duplicate retries inside the unapplied window observe the
// staged sparse outcome in outbox.StagingQueue without re-invoking the handler,
// and wait for quorum commit before returning any uncommitted staged hit.
func (g *QueueGroup) DeliverOutbox(
	ctx context.Context,
	partID partition.PartitionID,
	epoch partition.OwnershipEpoch,
	intent outbox.Intent,
) (outbox.DeliveryResult, error) {
	part, err := g.preparePrimaryWrite(ctx, partID, epoch)
	if err != nil {
		return outbox.DeliveryResult{}, err
	}
	defer part.EndWrite()

	part.stageMu.Lock()
	stageHeld := true
	defer func() {
		if stageHeld {
			part.stageMu.Unlock()
		}
	}()

	var (
		destPartSeq partition.PartitionSeq
		recorder    *outboxPebbleOpRecorder
		collector   *outboxQueueCollector
		res         outbox.DeliveryResult
	)
	for {
		part.Mu.RLock()
		destPartSeq = part.lastStagedPartSeq + 1
		part.Mu.RUnlock()

		// Snapshot outboxStaging via O(1) COW copy and release outboxMu before any
		// Pebble I/O or DestHandler execution.
		part.outboxMu.Lock()
		if part.outboxStaging == nil {
			part.outboxMu.Unlock()
			return outbox.DeliveryResult{}, engine.ErrEngineClosed
		}
		snapReader, lastStagedOutboxLSN := part.outboxStaging.Snapshot()
		stagedResetGen := part.outboxStagedResetGen
		part.outboxMu.Unlock()

		recorder = &outboxPebbleOpRecorder{}
		collector = &outboxQueueCollector{}
		handlerCtx := context.WithValue(ctx, outboxQueueCollectorKey{}, collector)
		handlerCtx = context.WithValue(handlerCtx, outboxPartitionCtxKey{}, part)

		recOv := outbox.NewOverlay(snapReader, recorder)
		var derr error
		res, derr = outbox.ApplyDelivery(handlerCtx, partID, destPartSeq, recOv, intent, g.outboxReg)
		if derr != nil {
			recOv.Discard()
			var waitKey errWaitStagedItemKey
			if errors.As(derr, &waitKey) {
				stageHeld = false
				part.stageMu.Unlock()
				if werr := g.rt.WaitCommittedSinceReset(ctx, waitKey.lsn, waitKey.resetGen); werr != nil {
					return outbox.DeliveryResult{}, mapQueueGroupErr(werr)
				}
				if waitKey.mustWaitApply {
					if ferr := g.FlushPendingReplicatedContext(ctx); ferr != nil {
						return outbox.DeliveryResult{}, mapQueueGroupErr(ferr)
					}
				}
				part.stageMu.Lock()
				stageHeld = true
				continue
			}
			return outbox.DeliveryResult{}, derr
		}
		if res.Status == outbox.DeliveryCachedOutcome || res.Status == outbox.DeliveryAlreadyRetired {
			recOv.Discard()
			stageHeld = false
			part.stageMu.Unlock()
			if lastStagedOutboxLSN > 0 {
				if werr := g.rt.WaitCommittedSinceReset(ctx, lastStagedOutboxLSN, stagedResetGen); werr != nil {
					return outbox.DeliveryResult{}, mapQueueGroupErr(werr)
				}
			}
			return res, nil
		}
		if ferr := recOv.Flush(); ferr != nil {
			recOv.Discard()
			return outbox.DeliveryResult{}, ferr
		}
		break
	}

	var queueOps []queueengine.WALOp
	if res.Outcome.Code == outbox.OutcomeAccepted && len(collector.ops) > 0 {
		queueOps = collector.ops
	}

	batchCount := uint32(1)
	if len(queueOps) > 1 {
		batchCount = uint32(len(queueOps))
	}
	payload, err := encodeOutboxBatchPayload(recorder.ops, queueOps)
	if err != nil {
		return outbox.DeliveryResult{}, err
	}
	env := partition.MutationEnvelope{
		PartitionID:    partID,
		OwnershipEpoch: epoch,
		FirstSeq:       destPartSeq,
		BatchCount:     batchCount,
		Payload:        payload,
	}
	raw, err := partition.EncodeEnvelope(env)
	if err != nil {
		return outbox.DeliveryResult{}, err
	}
	if err := g.checkOverlayBudget(int64(len(raw))); err != nil {
		return outbox.DeliveryResult{}, err
	}
	lastSeq, err := env.LastSeq()
	if err != nil {
		return outbox.DeliveryResult{}, err
	}

	var (
		st                 shard.Staged
		truncGen           uint64
		stagedRecordActive bool
	)
	stageErr := g.rt.WithEngine(func(shard.Engine) error {
		defer func() {
			if stagedRecordActive {
				part.endStagedRecord(truncGen)
			}
		}()
		if part.Retired.Load() {
			return engine.ErrFenced
		}
		g.meta.StageOrderMu.Lock()

		var (
			sErr     error
			flushErr error
		)
		st, sErr = g.stageWithApplyHook(raw, false, func(id shard.RecordID, resetGen uint64) error {
			envCopy := env
			envCopy.GroupLSN = partition.GroupLSN(id.LSN)
			if len(queueOps) > 0 {
				truncGen = part.beginStagedRecord()
				stagedRecordActive = true
			}

			part.outboxMu.Lock()
			if part.outboxStaging != nil && len(recorder.ops) > 0 {
				ov := part.outboxStaging.BeginRecord(id.LSN, nil)
				if rerr := applyOutboxPebbleOpsToWriter(ov, recorder.ops); rerr == nil {
					flushErr = ov.Flush()
				} else {
					ov.Discard()
					flushErr = rerr
				}
				if flushErr == nil {
					part.outboxStagedResetGen = resetGen
				}
			}
			part.outboxMu.Unlock()

			part.Mu.Lock()
			if lastSeq > part.lastStagedPartSeq {
				part.lastStagedPartSeq = lastSeq
			}
			part.Mu.Unlock()

			// Always enqueue into applyQueue once WAL Stage has succeeded so
			// applyQueue stays contiguous with WAL LSNs.
			g.enqueueApplyEntry(queueGroupApplyEntry{
				lsn:          id.LSN,
				partID:       partID,
				kind:         qApplyKindOutbox,
				env:          envCopy,
				lastPartSeq:  lastSeq,
				payloadBytes: int32(min(len(raw), math.MaxInt32)),
			})
			return nil
		})
		g.meta.StageOrderMu.Unlock()
		if sErr != nil {
			return sErr
		}
		if len(queueOps) > 0 {
			stagedRecordActive = false
			part.recordStagedEnqueueOps(queueOps, st.ID.LSN, st.ResetGen, truncGen)
		}
		if flushErr != nil {
			return fmt.Errorf("%w: %w", ErrNeedCatchup, flushErr)
		}
		return nil
	})
	stageHeld = false
	part.stageMu.Unlock()
	if stageErr != nil {
		return outbox.DeliveryResult{}, mapQueueGroupErr(stageErr)
	}

	if err := g.rt.Finish(ctx, st); err != nil {
		return outbox.DeliveryResult{}, mapQueueGroupErr(err)
	}
	if !g.deferEngineApply {
		if err := g.PersistAndApplyCommitted(); err != nil {
			return outbox.DeliveryResult{}, fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, err)
		}
	}
	return res, nil
}

// RetireOutbox advances RetiredThroughOpID(srcPartID) on destination partition
// partID and prunes up to maxPrune sparse outcomes atomically via PacificA WAL.
func (g *QueueGroup) RetireOutbox(
	ctx context.Context,
	partID partition.PartitionID,
	epoch partition.OwnershipEpoch,
	srcPartID partition.PartitionID,
	retiredThrough partition.PartitionSeq,
	maxPrune int,
) (OutboxRetireResult, error) {
	part, err := g.preparePrimaryWrite(ctx, partID, epoch)
	if err != nil {
		return OutboxRetireResult{}, err
	}
	defer part.EndWrite()

	part.stageMu.Lock()
	stageHeld := true
	defer func() {
		if stageHeld {
			part.stageMu.Unlock()
		}
	}()

	part.Mu.RLock()
	destPartSeq := part.lastStagedPartSeq + 1
	part.Mu.RUnlock()

	part.outboxMu.Lock()
	if part.outboxStaging == nil {
		part.outboxMu.Unlock()
		return OutboxRetireResult{}, engine.ErrEngineClosed
	}
	snapReader, lastStagedOutboxLSN := part.outboxStaging.Snapshot()
	stagedResetGen := part.outboxStagedResetGen
	part.outboxMu.Unlock()

	recorder := &outboxPebbleOpRecorder{}
	recOv := outbox.NewOverlay(snapReader, recorder)
	appliedThrough, hasMore, err := outbox.ApplyRetireBounded(recOv, partID, partID, srcPartID, retiredThrough, maxPrune)
	if err != nil {
		recOv.Discard()
		return OutboxRetireResult{}, err
	}
	if ferr := recOv.Flush(); ferr != nil {
		recOv.Discard()
		return OutboxRetireResult{}, ferr
	}

	if len(recorder.ops) == 0 {
		stageHeld = false
		part.stageMu.Unlock()
		if lastStagedOutboxLSN > 0 {
			if werr := g.rt.WaitCommittedSinceReset(ctx, lastStagedOutboxLSN, stagedResetGen); werr != nil {
				return OutboxRetireResult{}, mapQueueGroupErr(werr)
			}
		}
		return OutboxRetireResult{AppliedThrough: appliedThrough, HasMore: hasMore}, nil
	}

	payload, err := encodeOutboxBatchPayload(recorder.ops, nil)
	if err != nil {
		return OutboxRetireResult{}, err
	}
	env := partition.MutationEnvelope{
		PartitionID:    partID,
		OwnershipEpoch: epoch,
		FirstSeq:       destPartSeq,
		BatchCount:     1,
		Payload:        payload,
	}
	raw, err := partition.EncodeEnvelope(env)
	if err != nil {
		return OutboxRetireResult{}, err
	}
	if err := g.checkOverlayBudget(int64(len(raw))); err != nil {
		return OutboxRetireResult{}, err
	}
	lastSeq, err := env.LastSeq()
	if err != nil {
		return OutboxRetireResult{}, err
	}

	var st shard.Staged
	stageErr := g.rt.WithEngine(func(shard.Engine) error {
		if part.Retired.Load() {
			return engine.ErrFenced
		}
		g.meta.StageOrderMu.Lock()
		defer g.meta.StageOrderMu.Unlock()

		var (
			sErr     error
			flushErr error
		)
		st, sErr = g.stageWithApplyHook(raw, false, func(id shard.RecordID, resetGen uint64) error {
			envCopy := env
			envCopy.GroupLSN = partition.GroupLSN(id.LSN)

			part.outboxMu.Lock()
			if part.outboxStaging != nil {
				ov := part.outboxStaging.BeginRecord(id.LSN, nil)
				if rerr := applyOutboxPebbleOpsToWriter(ov, recorder.ops); rerr == nil {
					flushErr = ov.Flush()
				} else {
					ov.Discard()
					flushErr = rerr
				}
				if flushErr == nil {
					part.outboxStagedResetGen = resetGen
				}
			}
			part.outboxMu.Unlock()

			part.Mu.Lock()
			if lastSeq > part.lastStagedPartSeq {
				part.lastStagedPartSeq = lastSeq
			}
			part.Mu.Unlock()

			g.enqueueApplyEntry(queueGroupApplyEntry{
				lsn:          id.LSN,
				partID:       partID,
				kind:         qApplyKindOutbox,
				env:          envCopy,
				lastPartSeq:  lastSeq,
				payloadBytes: int32(min(len(raw), math.MaxInt32)),
			})
			return nil
		})
		if sErr != nil {
			return sErr
		}
		if flushErr != nil {
			return fmt.Errorf("%w: %w", ErrNeedCatchup, flushErr)
		}
		return nil
	})
	stageHeld = false
	part.stageMu.Unlock()
	if stageErr != nil {
		return OutboxRetireResult{}, mapQueueGroupErr(stageErr)
	}

	if err := g.rt.Finish(ctx, st); err != nil {
		return OutboxRetireResult{}, mapQueueGroupErr(err)
	}
	if !g.deferEngineApply {
		if err := g.PersistAndApplyCommitted(); err != nil {
			return OutboxRetireResult{}, fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, err)
		}
	}
	return OutboxRetireResult{AppliedThrough: appliedThrough, HasMore: hasMore}, nil
}

// OutboxRetiredThrough reads the current RetiredThroughOpID watermark for
// srcPartID on partID (reflecting both committed Pebble state and staged
// unapplied records).
func (g *QueueGroup) OutboxRetiredThrough(partID, srcPartID partition.PartitionID) (partition.PartitionSeq, error) {
	part := g.partition(partID)
	if part == nil {
		return 0, ErrPartNotFound
	}
	part.outboxMu.Lock()
	if part.outboxStaging == nil {
		part.outboxMu.Unlock()
		return 0, engine.ErrEngineClosed
	}
	snapReader, _ := part.outboxStaging.Snapshot()
	part.outboxMu.Unlock()
	return outbox.RetiredThrough(snapReader, srcPartID)
}

// OutboxSparseOutcome reads the sparse outcome for key on partID (reflecting
// both committed Pebble state and staged unapplied records).
func (g *QueueGroup) OutboxSparseOutcome(partID partition.PartitionID, key outbox.OpKey) (outbox.Outcome, bool, error) {
	part := g.partition(partID)
	if part == nil {
		return outbox.Outcome{}, false, ErrPartNotFound
	}
	part.outboxMu.Lock()
	if part.outboxStaging == nil {
		part.outboxMu.Unlock()
		return outbox.Outcome{}, false, engine.ErrEngineClosed
	}
	snapReader, _ := part.outboxStaging.Snapshot()
	part.outboxMu.Unlock()
	return outbox.SparseOutcome(snapReader, key)
}

// applyOutboxEntryToEngine applies an atomic 0xF1 outbox WAL record on both
// Primary and Followers without ever re-running DestHandler.
func (g *QueueGroup) applyOutboxEntryToEngine(ctx context.Context, ent queueGroupApplyEntry) error {
	if g.isStaleDataRecord(ent.partID, ent.env.OwnershipEpoch, ent.lastPartSeq) {
		if p := g.partition(ent.partID); p != nil {
			p.outboxMu.Lock()
			if p.outboxStaging != nil {
				p.outboxStaging.PopAppliedThrough(ent.lsn)
			}
			p.outboxMu.Unlock()
			p.popStagedItemKeysThrough(ent.lsn)
		}
		return g.setDBGroupAppliedLSN(ent.lsn)
	}
	part := g.partition(ent.partID)
	if part == nil {
		return g.setDBGroupAppliedLSN(ent.lsn)
	}
	defer part.popStagedItemKeysThrough(ent.lsn)

	batch, err := decodeOutboxBatchPayload(ent.env.Payload)
	if err != nil {
		return err
	}

	curMeta := part.poolMeta()
	part.Mu.RLock()
	recovering := part.recovering
	part.Mu.RUnlock()

	if curMeta.State == pebblepool.StateDeleted ||
		(curMeta.OwnershipEpoch > uint64(ent.env.OwnershipEpoch) && !(recovering && uint64(ent.lastPartSeq) <= curMeta.AppliedPartitionSeq)) {
		part.outboxMu.Lock()
		if part.outboxStaging != nil {
			part.outboxStaging.PopAppliedThrough(ent.lsn)
		}
		part.outboxMu.Unlock()
		return g.setDBGroupAppliedLSN(ent.lsn)
	}
	if curMeta.State == pebblepool.StateFrozen && uint64(ent.lastPartSeq) > curMeta.FrozenAtSeq {
		return ErrPartFrozen
	}

	pebbleAlreadyApplied := recovering && uint64(ent.lastPartSeq) <= curMeta.AppliedPartitionSeq

	// 1. Apply raw Pebble outbox mutations atomically with partition metadata.
	if !pebbleAlreadyApplied {
		nextMeta := curMeta
		if uint64(ent.env.OwnershipEpoch) > nextMeta.OwnershipEpoch {
			nextMeta.OwnershipEpoch = uint64(ent.env.OwnershipEpoch)
		}
		if uint64(ent.lastPartSeq) > nextMeta.AppliedPartitionSeq {
			nextMeta.AppliedPartitionSeq = uint64(ent.lastPartSeq)
		}
		if ent.lsn > nextMeta.AppliedGroupLSN {
			nextMeta.AppliedGroupLSN = ent.lsn
		}

		if part.pebbleHandle != nil {
			err = part.pebbleHandle.Apply(func(w *pebblepool.PartitionWriter) error {
				return applyOutboxPebbleOpsToWriter(w, batch.pebbleOps)
			}, nextMeta, ent.lsn)
		} else if part.memHandle != nil {
			err = part.memHandle.Apply(func(w *pebblepool.MemPartitionWriter) error {
				return applyOutboxPebbleOpsToWriter(w, batch.pebbleOps)
			}, nextMeta, ent.lsn)
		}
		if err != nil {
			return err
		}
	} else {
		if err := g.setDBGroupAppliedLSN(ent.lsn); err != nil {
			return err
		}
	}

	// 2. Apply any deterministic queuev2 ops produced by the handler on Primary.
	if len(batch.queueBytes) > 0 && part.qv2 != nil {
		if ent.env.OwnershipEpoch > part.qv2.OwnershipEpoch() {
			if err := part.qv2.SetOwnershipEpoch(ent.env.OwnershipEpoch); err != nil {
				return err
			}
		}
		qEnv := partition.MutationEnvelope{
			PartitionID:    ent.env.PartitionID,
			OwnershipEpoch: ent.env.OwnershipEpoch,
			FirstSeq:       ent.env.FirstSeq,
			BatchCount:     ent.env.BatchCount,
			GroupLSN:       partition.GroupLSN(ent.lsn),
			Payload:        batch.queueBytes,
		}
		if pebbleAlreadyApplied && ent.env.OwnershipEpoch < part.qv2.OwnershipEpoch() {
			if err := part.qv2.ApplyEnvelopeForRecovery(ctx, qEnv); err != nil {
				return err
			}
		} else {
			if err := part.qv2.ApplyEnvelope(ctx, qEnv); err != nil {
				return err
			}
		}
	}

	// 3. Pop the applied record from outboxStaging now that Pebble reflects it.
	part.outboxMu.Lock()
	if part.outboxStaging != nil {
		part.outboxStaging.PopAppliedThrough(ent.lsn)
	}
	part.outboxMu.Unlock()

	part.Mu.Lock()
	if ent.lastPartSeq > part.appliedPartSeq {
		part.appliedPartSeq = ent.lastPartSeq
	}
	if ent.lastPartSeq > part.CommittedSeq {
		part.CommittedSeq = ent.lastPartSeq
	}
	if len(batch.queueBytes) > 0 && ent.lastPartSeq > part.qv2SeqFloor {
		part.qv2SeqFloor = ent.lastPartSeq
	}
	if part.recovering && uint64(part.appliedPartSeq) >= curMeta.AppliedPartitionSeq {
		part.recovering = false
	}
	needBaseCkpt := part.partFS != nil && part.ckptGroupLSN == 0 && ent.lsn > 1
	part.Mu.Unlock()
	if needBaseCkpt {
		baseLSN := ent.lsn - 1
		written, err := part.writeCkptMeta(baseLSN, 0, 0, true, false)
		if err != nil {
			return err
		}
		if written {
			part.Mu.Lock()
			if part.ckptGroupLSN == 0 {
				part.ckptGroupLSN = baseLSN
			}
			part.Mu.Unlock()
		}
	}
	part.noteUncheckpointedGroupLSN(ent.lsn)
	return nil
}
