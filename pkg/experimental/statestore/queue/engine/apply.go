package engine

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/desc"
)

func isLogicalRejectErr(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, queue.ErrDuplicateItem) ||
		errors.Is(err, queue.ErrIdempotentDuplicate) ||
		errors.Is(err, queue.ErrSingletonExists) ||
		errors.Is(err, queue.ErrCanceled) ||
		errors.Is(err, queue.ErrInvalidLease) ||
		errors.Is(err, queue.ErrItemLeased) ||
		errors.Is(err, queue.ErrNotFound) ||
		errors.Is(err, queue.ErrInvalidArg) ||
		errors.Is(err, partition.ErrFutureOwnershipEpoch) ||
		errors.Is(err, partition.ErrInvalidOwnershipEpoch) ||
		errors.Is(err, partition.ErrWrongPartition)
}

// PrepareEnvelope allocates the next monotonic PartitionSeq range for ops and
// encodes them into a partition.MutationEnvelope without mutating engine state.
// Useful for DeferEngineApply staging and replication harnesses.
func (p *Partition) PrepareEnvelope(ops []WALOp) (partition.MutationEnvelope, error) {
	p.commitMu.Lock()
	defer p.commitMu.Unlock()
	if p.closed {
		return partition.MutationEnvelope{}, queue.ErrClosed
	}
	if len(ops) == 0 {
		return partition.MutationEnvelope{}, partition.ErrInvalidBatchCount
	}
	firstSeq, err := p.seq.NextRange(uint32(len(ops)))
	if err != nil {
		return partition.MutationEnvelope{}, err
	}
	env, err := EncodeEnvelope(p.partID, p.ownershipEpoch, firstSeq, ops)
	if err != nil {
		p.seq.Reset(firstSeq - 1)
		return partition.MutationEnvelope{}, err
	}
	env.GroupLSN = partition.GroupLSN(firstSeq)
	return env, nil
}

// StageEnvelope enqueues an uncommitted partition.MutationEnvelope into the
// deferred-apply queue without mutating descriptors, Arena, or coldstore until
// CommitUpTo and ApplyNextCommitted/ApplyAllCommitted are called.
func (p *Partition) StageEnvelope(env partition.MutationEnvelope) error {
	if err := env.Validate(); err != nil {
		return err
	}
	lastSeq, err := env.LastSeq()
	if err != nil {
		return err
	}

	p.commitMu.Lock()
	defer p.commitMu.Unlock()
	if p.closed {
		return queue.ErrClosed
	}
	if env.PartitionID != p.partID {
		return partition.ErrWrongPartition
	}
	if env.OwnershipEpoch < p.ownershipEpoch {
		return partition.ErrStaleOwnershipEpoch
	}
	if env.OwnershipEpoch > p.ownershipEpoch {
		return partition.ErrFutureOwnershipEpoch
	}
	if lastSeq <= p.appliedSeq {
		return nil
	}
	if env.FirstSeq <= p.stagedSeq {
		return partition.ErrNonMonotonicSeq
	}
	p.setStagedSeqLocked(lastSeq)
	p.seq.AdvanceFloor(lastSeq)
	p.pendingQueue = append(p.pendingQueue, &queuedEnvelope{
		env:     env,
		lastSeq: lastSeq,
	})
	p.syncPendingEnqueueCountLocked()
	return nil
}

// CommitUpTo monotonically advances the committed watermark up to seq (clamped
// to stagedSeq) and marks matching queued envelopes eligible for apply.
func (p *Partition) CommitUpTo(seq partition.PartitionSeq) {
	p.commitMu.Lock()
	defer p.commitMu.Unlock()
	if seq > p.stagedSeq {
		seq = p.stagedSeq
	}
	if seq > p.committedSeq {
		p.committedSeq = seq
	}
	for _, q := range p.pendingQueue {
		if q.lastSeq <= p.committedSeq {
			q.committed = true
			q.aborted = false
			q.uncertainCommit = false
		}
	}
}

// TruncateUncommitted discards all staged envelopes above committedSeq and
// rewinds stagedSeq and the PartitionSeq sequencer back to committedSeq.
func (p *Partition) TruncateUncommitted() {
	p.commitMu.Lock()
	defer p.commitMu.Unlock()

	keep := p.pendingQueue[:0]
	for _, q := range p.pendingQueue {
		if q.lastSeq <= p.committedSeq {
			keep = append(keep, q)
			continue
		}
		q.aborted = true
		q.err = queue.ErrFenced
		q.closeDoneLocked()
	}
	p.pendingQueue = keep
	p.syncPendingEnqueueCountLocked()
	if p.stagedSeq > p.committedSeq {
		p.setStagedSeqLocked(p.committedSeq)
	}
	floor := p.committedSeq
	if p.appliedSeq > floor {
		floor = p.appliedSeq
	}
	p.seq.Reset(floor)
}

// ErrPreStageAbort wraps an OnEnvelope error returned before any WAL record was
// staged, allowing submitPrimaryOps to rewind uncommitted tail PartitionSeqs
// without leaving a permanent sequence gap.
var ErrPreStageAbort = errors.New("queue/engine: pre-stage abort")

// PreStageAbortError wraps an error with ErrPreStageAbort semantics while
// unwrapping to the underlying caller-visible error.
type PreStageAbortError struct {
	Err error
}

func (e PreStageAbortError) Error() string {
	if e.Err == nil {
		return ErrPreStageAbort.Error()
	}
	return e.Err.Error()
}

func (e PreStageAbortError) Unwrap() error { return e.Err }

func (e PreStageAbortError) Is(target error) bool { return target == ErrPreStageAbort }

// AdvanceSeqFloor monotonically advances the partition sequencer and stagedSeq
// to at least seq in O(1) time.
func (p *Partition) AdvanceSeqFloor(seq partition.PartitionSeq) {
	p.commitMu.Lock()
	if seq > p.stagedSeq {
		p.hasExternalSeqGaps = true
		p.setStagedSeqLocked(seq)
	}
	p.seq.AdvanceFloor(seq)
	p.commitMu.Unlock()
}

// PrevalidateEnqueue checks whether req would be rejected as a live duplicate
// (inProg, hot, or cold) without mutating partition state.  an earlier cancel
// never rejects it.
// Fast-path checks run off commitMu using per-component locks and atomics so
// concurrent deferred enqueues do not convoy behind apply work holding commitMu.
func (p *Partition) PrevalidateEnqueue(ctx context.Context, req queue.EnqueueReq) (EnqueueResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(req.ItemID) == 0 || len(req.ItemID) > queue.MaxItemIDBytes {
		return EnqueueResp{}, queue.ErrInvalidArg
	}
	itemKey := queue.HashItemID(req.ItemID)
	if queue.IsFinalizeItemID(req.ItemID) || queue.IsFinalizePointer(req.Pointer) {
		return EnqueueResp{ItemKey: itemKey}, queue.ErrInvalidArg
	}
	if p.closedAtomic.Load() {
		return EnqueueResp{}, queue.ErrClosed
	}
	if p.Role() != RolePrimary {
		return EnqueueResp{}, ErrNotPrimary
	}
	g1 := p.tierTransitionGen.Load()
	if g1&1 != 0 || p.hasTransitioningKey(itemKey) || p.applyFailed.Load() {
		return p.prevalidateEnqueueCommitLocked(ctx, req, itemKey)
	}
	if existing, inIP := p.inProg.Get(itemKey); inIP {
		return EnqueueResp{ItemKey: itemKey, ExistingGroupID: existing.GroupID}, queue.ErrDuplicateItem
	}
	if p.pendingEnqueueCount.Load() > 0 && p.hasPendingEnqueueItemSlow(itemKey) {
		return EnqueueResp{ItemKey: itemKey}, queue.ErrDuplicateItem
	}

	if dup, existingGID := p.checkHotDuplicateAcrossPartition(req.Pointer, itemKey); dup {
		return EnqueueResp{ItemKey: itemKey, ExistingGroupID: existingGID}, queue.ErrDuplicateItem
	}

	if p.cold != nil && p.cold.HasItemAny(itemKey) {
		p.commitMu.Lock()
		if p.closed {
			p.commitMu.Unlock()
			return EnqueueResp{}, queue.ErrClosed
		}
		if p.Role() != RolePrimary {
			p.commitMu.Unlock()
			return EnqueueResp{}, ErrNotPrimary
		}
		dup, existingGID, err := p.checkColdDuplicateCommitLocked(ctx, req.Pointer, itemKey, req.GroupID, 0)
		p.commitMu.Unlock()
		if err != nil {
			return EnqueueResp{ItemKey: itemKey}, err
		}
		if dup {
			return EnqueueResp{ItemKey: itemKey, ExistingGroupID: existingGID}, queue.ErrDuplicateItem
		}
	}

	if p.seen.Contains(itemKey, msToSec(p.ClampedNowMS())) {
		return EnqueueResp{ItemKey: itemKey}, queue.ErrIdempotentDuplicate
	}
	if req.HasSingletonKey {
		lk := singletonLockKey{ScopeL4: req.Pointer.Scope.L4, KeyHash: req.SingletonKeyHash}
		if err := p.runs.CheckCanAcquire(lk, req.GroupID); err != nil {
			return EnqueueResp{ItemKey: itemKey}, err
		}
	}
	if p.tierTransitionGen.Load() != g1 {
		return p.prevalidateEnqueueCommitLocked(ctx, req, itemKey)
	}
	return EnqueueResp{ItemKey: itemKey}, nil
}

func (p *Partition) prevalidateEnqueueCommitLocked(ctx context.Context, req queue.EnqueueReq, itemKey queue.ItemKey) (EnqueueResp, error) {
	p.commitMu.Lock()
	defer p.commitMu.Unlock()
	if p.closed {
		return EnqueueResp{}, queue.ErrClosed
	}
	if p.Role() != RolePrimary {
		return EnqueueResp{}, ErrNotPrimary
	}
	if err := p.applyIncompleteLocked(); err != nil {
		return EnqueueResp{}, fmt.Errorf("%w: %w", ErrNotPrimary, err)
	}
	op := WALOp{
		Kind:             OpEnqueue,
		NowMS:            p.ClampedNowMS(),
		Pointer:          req.Pointer,
		ItemKey:          itemKey,
		GroupID:          req.GroupID,
		ItemID:           req.ItemID,
		HasSingletonKey:  req.HasSingletonKey,
		SingletonKeyHash: req.SingletonKeyHash,
		TrackSingleton:   req.TrackSingleton,
	}
	out, err := p.prevalidatePrimaryOpsLocked(ctx, []WALOp{op}, nil)
	if err != nil {
		return EnqueueResp{ItemKey: itemKey}, err
	}
	if out != nil && out.err != nil {
		if len(out.enqueueResps) > 0 {
			return out.enqueueResps[0], out.err
		}
		return EnqueueResp{ItemKey: itemKey}, out.err
	}
	return EnqueueResp{ItemKey: itemKey}, nil
}

func (p *Partition) syncPendingEnqueueCountLocked() {
	var n int32
	for _, q := range p.pendingQueue {
		if (q.aborted && !q.uncertainCommit) || q.applied || q.lastSeq <= p.appliedSeq {
			continue
		}
		if !q.enqItemKeysChecked || len(q.enqItemKeys) > 0 {
			n++
		}
	}
	p.pendingEnqueueCount.Store(n)
}

func (p *Partition) hasPendingEnqueueItemSlow(itemKey queue.ItemKey) bool {
	p.commitMu.Lock()
	defer p.commitMu.Unlock()
	p.syncPendingEnqueueCountLocked()
	if len(p.pendingQueue) == 0 {
		return false
	}
	return p.hasPendingEnqueueItemLocked(itemKey)
}

// ApplyNextCommitted applies the single earliest committed envelope from the
// deferred-apply queue. Returns (false, 0, nil) when no committed envelope is pending.
func (p *Partition) ApplyNextCommitted(ctx context.Context) (bool, partition.PartitionSeq, error) {
	return p.ApplyNextCommittedWithGroupLSN(ctx, 0)
}

// ApplyNextCommittedWithGroupLSN applies the earliest committed envelope from
// the deferred-apply queue, stamping groupLSN onto the envelope when valid.
func (p *Partition) ApplyNextCommittedWithGroupLSN(ctx context.Context, groupLSN partition.GroupLSN) (bool, partition.PartitionSeq, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var notifications []readyNotification

	p.commitMu.Lock()
	if p.closed {
		p.commitMu.Unlock()
		return false, 0, queue.ErrClosed
	}
	for len(p.pendingQueue) > 0 {
		head := p.pendingQueue[0]
		if head.lastSeq <= p.appliedSeq {
			p.pendingQueue = p.pendingQueue[1:]
			head.closeDoneLocked()
			continue
		}
		if head.aborted && !head.uncertainCommit {
			p.pendingQueue = p.pendingQueue[1:]
			continue
		}
		break
	}
	if len(p.pendingQueue) == 0 {
		p.pendingEnqueueCount.Store(0)
		p.commitMu.Unlock()
		return false, 0, nil
	}
	q := p.pendingQueue[0]
	if q.aborted && q.uncertainCommit {
		gapErr := fmt.Errorf("%w: pending head seq=%d has uncertain commit outcome", queue.ErrMutationOutcomeUnknown, q.env.FirstSeq)
		p.commitMu.Unlock()
		return false, 0, gapErr
	}
	if !q.committed {
		p.syncPendingEnqueueCountLocked()
		p.commitMu.Unlock()
		return false, 0, nil
	}
	if !q.externallyApplied && !p.hasExternalSeqGaps && p.cfg.OnStageEnvelope == nil && q.env.FirstSeq > p.appliedSeq+1 {
		gapErr := fmt.Errorf("%w: non-contiguous committed head firstSeq=%d appliedSeq=%d", queue.ErrMutationOutcomeUnknown, q.env.FirstSeq, p.appliedSeq)
		p.commitMu.Unlock()
		return false, 0, gapErr
	}
	p.pendingQueue = p.pendingQueue[1:]
	if groupLSN.Valid() {
		q.env.GroupLSN = groupLSN
	}
	q.applied = true

	out, err := p.applyEnvelopeLocked(ctx, q.env, &notifications)
	p.syncPendingEnqueueCountLocked()
	q.outcome = out
	q.err = err
	q.closeDoneLocked()
	appliedSeq := q.lastSeq
	p.commitMu.Unlock()

	p.dispatchReadyNotifications(notifications)
	return true, appliedSeq, err
}

// ApplyCommittedBySeq applies the head pending primary envelope if its LastSeq
// equals lastSeq, stamping the real GroupLSN before executing applyEnvelopeLocked.
// Returns (false, nil) when no matching pending primary envelope exists.
func (p *Partition) ApplyCommittedBySeq(ctx context.Context, lastSeq partition.PartitionSeq, groupLSN partition.GroupLSN) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var notifications []readyNotification

	p.commitMu.Lock()
	if p.closed {
		p.commitMu.Unlock()
		return false, queue.ErrClosed
	}
	for len(p.pendingQueue) > 0 {
		head := p.pendingQueue[0]
		if head.lastSeq <= p.appliedSeq {
			p.pendingQueue = p.pendingQueue[1:]
			head.closeDoneLocked()
			continue
		}
		if head.aborted && !head.uncertainCommit {
			p.pendingQueue = p.pendingQueue[1:]
			continue
		}
		break
	}
	if len(p.pendingQueue) == 0 || p.pendingQueue[0].lastSeq != lastSeq {
		p.syncPendingEnqueueCountLocked()
		p.commitMu.Unlock()
		return false, nil
	}
	q := p.pendingQueue[0]
	if !q.externallyApplied && !p.hasExternalSeqGaps && p.cfg.OnStageEnvelope == nil && q.env.FirstSeq > p.appliedSeq+1 {
		gapErr := fmt.Errorf("%w: non-contiguous committed head firstSeq=%d appliedSeq=%d", queue.ErrMutationOutcomeUnknown, q.env.FirstSeq, p.appliedSeq)
		p.commitMu.Unlock()
		return false, gapErr
	}
	p.pendingQueue = p.pendingQueue[1:]
	q.aborted = false
	q.uncertainCommit = false
	q.committed = true
	q.applied = true
	if groupLSN.Valid() {
		q.env.GroupLSN = groupLSN
	}

	out, err := p.applyEnvelopeLocked(ctx, q.env, &notifications)
	p.syncPendingEnqueueCountLocked()
	q.outcome = out
	q.err = err
	q.closeDoneLocked()
	p.commitMu.Unlock()

	p.dispatchReadyNotifications(notifications)
	return true, err
}

// ApplyEnvelopeForRecovery replays a committed historical WAL envelope whose
// OwnershipEpoch may be less than p.ownershipEpoch (for example when Pebble
// persisted a later freeze/unfreeze epoch bump ahead of queue_v2_checkpoint.bin).
func (p *Partition) ApplyEnvelopeForRecovery(ctx context.Context, env partition.MutationEnvelope) error {
	if ctx == nil {
		ctx = context.Background()
	}
	var notifications []readyNotification

	p.commitMu.Lock()
	_, err := p.applyEnvelopeWithOptionsLocked(ctx, env, true, &notifications)
	p.commitMu.Unlock()

	p.dispatchReadyNotifications(notifications)
	return err
}

// ApplyAllCommitted drains all committed envelopes currently queued in order.
func (p *Partition) ApplyAllCommitted(ctx context.Context) (int, error) {
	count := 0
	for {
		ok, _, err := p.ApplyNextCommitted(ctx)
		if err != nil {
			return count, err
		}
		if !ok {
			return count, nil
		}
		count++
	}
}

// ApplyEnvelope validates partition/epoch fencing and deterministically applies
// env in sequence order. Envelopes with LastSeq <= AppliedSeq are skipped
// idempotently so shared-WAL bounce-back replay never corrupts higher-epoch state.
func (p *Partition) ApplyEnvelope(ctx context.Context, env partition.MutationEnvelope) error {
	if ctx == nil {
		ctx = context.Background()
	}
	var notifications []readyNotification

	p.commitMu.Lock()
	_, err := p.applyEnvelopeLocked(ctx, env, &notifications)
	p.commitMu.Unlock()

	p.dispatchReadyNotifications(notifications)
	return err
}

// stagedCancel is a compact 48-byte fixed-field summary of one unapplied cancel
// op in pendingQueue, scanned in place under commitMu with zero heap allocations.
type stagedCancel struct {
	seq     partition.PartitionSeq // exact PartitionSeq of the cancel op (opOffset before staging)
	startMS int64                  // OpBulkCancel lower bound (inclusive)
	endMS   int64                  // OpBulkCancel upper bound (inclusive)
	id      [16]byte               // ItemKey | GroupID | ScopeID | PointerHash by kind
	kind    OpKind                 // 0 = opaque fallback (matches any job <= seq)
}

func (c *stagedCancel) matchesJob(
	ptr queue.PointerKey,
	ptrHash queue.PointerHash,
	key queue.ItemKey,
	groupID [16]byte,
	enqSeq uint64,
) bool {
	// A13: A cancel at c.seq only cancels jobs enqueued at or before c.seq.
	// A brand-new job enqueued after an unapplied cancel (enqSeq > c.seq) is
	// never hidden.
	if c.seq > 0 && enqSeq > uint64(c.seq) {
		return false
	}
	switch c.kind {
	case OpCancelItem:
		return c.id == [16]byte(key)
	case OpCancelGroup:
		return groupID != ([16]byte{}) && c.id == groupID
	case OpCancelPointer:
		return c.id == [16]byte(ptrHash)
	case OpBulkCancel:
		if c.id != ptr.Scope.L4 {
			return false
		}
		fullRange := c.startMS <= 0 && c.endMS == math.MaxInt64
		if !fullRange && groupID == ([16]byte{}) {
			return false
		}
		ts := groupTimestampMS(groupID)
		return ts >= c.startMS && ts <= c.endMS
	default:
		return true
	}
}

type itemTarget struct {
	ptrHash  queue.PointerHash
	scopeL4  [16]byte
	groupID  [16]byte
	enqSeq   uint64
	hasPtr   bool
	hasGroup bool
	isFin    bool
}

// mayOverlapTarget reports whether an unapplied scope/group/pointer cancel c
// could affect target t. Unknown coordinates fail closed (return true).
func (c *stagedCancel) mayOverlapTarget(t itemTarget) bool {
	if t.isFin {
		return false
	}
	if c.seq > 0 && t.enqSeq > 0 && t.enqSeq > uint64(c.seq) {
		return false
	}
	switch c.kind {
	case OpCancelItem:
		// Item-specific cancels are checked via itemFootprint.keys overlap.
		return false
	case OpCancelGroup:
		if !t.hasGroup {
			return true
		}
		return c.id == t.groupID
	case OpCancelPointer:
		if !t.hasPtr {
			return true
		}
		return c.id == [16]byte(t.ptrHash)
	case OpBulkCancel:
		if !t.hasPtr {
			return true
		}
		if c.id != t.scopeL4 {
			return false
		}
		fullRange := c.startMS <= 0 && c.endMS == math.MaxInt64
		if fullRange {
			return true
		}
		if !t.hasGroup {
			return true
		}
		ts := groupTimestampMS(t.groupID)
		return ts >= c.startMS && ts <= c.endMS
	default:
		return true
	}
}

// itemFootprint names the items that a batch of ops can change.
type itemFootprint struct {
	keys []queue.ItemKey
	// allItems is set when the batch contains a group, bulk, pointer, or opaque
	// cancel that can change items it does not name by ItemKey.
	allItems bool
	// byID is set when the batch contains an OpMutateItemByID.
	byID bool
	// cancel is set when the batch contains an OpCancelItem.
	cancel bool
	// hasNonCancel is set when the batch contains at least one non-cancel op
	// naming an ItemKey in keys (guards mixed batches for retried ConfirmLease).
	hasNonCancel bool
	// confirm is set when the batch contains an OpConfirmLease.
	confirm bool
	// targets describes each OpMutateItemByID / OpCancelItem target for B9
	// scope/pointer narrowing against unapplied broad cancels.
	targets []itemTarget
	// cancels contains a compact 48B summary of each op that cancels jobs.
	// A stagedCancel with kind == 0 can cancel any job with enqSeq <= seq.
	cancels []stagedCancel
}

func footprintOf(ops []WALOp) *itemFootprint {
	fp := &itemFootprint{keys: make([]queue.ItemKey, 0, len(ops))}
	makeTarget := func(op *WALOp) itemTarget {
		hasPtr := op.Pointer != (queue.PointerKey{})
		var ph queue.PointerHash
		if hasPtr {
			ph = op.Pointer.PointerHash()
		}
		return itemTarget{
			ptrHash:  ph,
			scopeL4:  op.Pointer.Scope.L4,
			groupID:  op.GroupID,
			enqSeq:   op.EnqueueSeq,
			hasPtr:   hasPtr,
			hasGroup: op.GroupID != ([16]byte{}),
			isFin:    isFinalizeItem(op.Flags, op.Pointer, op.GroupID, op.ItemKey),
		}
	}
	for i := range ops {
		op := &ops[i]
		switch op.Kind {
		case OpMutateItemByID:
			fp.byID = true
			fp.hasNonCancel = true
			fp.keys = append(fp.keys, op.ItemKey)
			fp.targets = append(fp.targets, makeTarget(op))
		case OpCancelItem:
			fp.cancel = true
			fp.cancels = append(fp.cancels, stagedCancel{
				seq:  partition.PartitionSeq(i),
				kind: OpCancelItem,
				id:   [16]byte(op.ItemKey),
			})
			fp.keys = append(fp.keys, op.ItemKey)
			fp.targets = append(fp.targets, makeTarget(op))
		case OpConfirmLease:
			fp.confirm = true
			fp.hasNonCancel = true
			fp.keys = append(fp.keys, op.ItemKey)
		case OpEnqueue, OpClaim, OpRequeue, OpAckLease, OpScavenge, OpUnclaim:
			fp.hasNonCancel = true
			fp.keys = append(fp.keys, op.ItemKey)
		case OpEnqueueBatch, OpCommitLease:
			fp.hasNonCancel = true
			if op.Kind == OpCommitLease {
				fp.keys = append(fp.keys, op.ItemKey)
			}
			for j := range op.Items {
				fp.keys = append(fp.keys, op.Items[j].ItemKey)
			}
		case OpExtendLease, OpParkBucket, OpWakeGroup, OpSetScopePriority, OpPauseScope, OpUnpauseScope, OpReleaseSingleton, OpReplicaDigest:
			// these change a lease deadline, a pointer or a scope.  they never move
			// an item, so a cancel does not wait for the heartbeats of a worker.
		case OpCancelGroup:
			fp.allItems = true
			fp.cancels = append(fp.cancels, stagedCancel{
				seq:  partition.PartitionSeq(i),
				kind: OpCancelGroup,
				id:   op.GroupID,
			})
		case OpCancelPointer:
			fp.allItems = true
			fp.cancels = append(fp.cancels, stagedCancel{
				seq:  partition.PartitionSeq(i),
				kind: OpCancelPointer,
				id:   [16]byte(op.Pointer.PointerHash()),
			})
		case OpBulkCancel:
			fp.allItems = true
			fp.cancels = append(fp.cancels, stagedCancel{
				seq:     partition.PartitionSeq(i),
				kind:    OpBulkCancel,
				id:      op.ScopeID,
				startMS: op.StartMS,
				endMS:   op.EndMS,
			})
		default:
			// unknown op kind: fail closed against all items <= seq.
			fp.allItems = true
			fp.cancels = append(fp.cancels, stagedCancel{
				seq: partition.PartitionSeq(i),
			})
		}
	}
	return fp
}

// stampFirstSeq shifts every stagedCancel.seq from its 0-based batch offset to
// its exact PartitionSeq once FirstSeq is allocated.
func (fp *itemFootprint) stampFirstSeq(firstSeq partition.PartitionSeq) {
	for i := range fp.cancels {
		fp.cancels[i].seq += firstSeq
	}
}

// mustFollow reports whether fp must stage after prev is applied.  a retried
// confirm waits for non-cancel records of its own job (behind the ack of the
// job, it leases the job again on a replica that no longer has the ack record).
// a pure cancel is not in this rule because prevalidatePrimaryOpsLocked rejects
// the confirm.  OpCancelItem / OpMutateItemByID only wait on unapplied broad
// cancels (prev.allItems) that can actually overlap their target (B9).
func (fp *itemFootprint) mustFollow(prev *itemFootprint) bool {
	if (fp.byID || fp.cancel) && prev.allItems {
		if len(fp.targets) == 0 {
			return true
		}
		for _, t := range fp.targets {
			for i := range prev.cancels {
				if prev.cancels[i].mayOverlapTarget(t) {
					return true
				}
			}
		}
	}
	if !(fp.byID || fp.cancel || prev.byID || (fp.confirm && (!prev.cancel || prev.hasNonCancel))) {
		return false
	}
	return slices.ContainsFunc(fp.keys, func(k queue.ItemKey) bool {
		return slices.Contains(prev.keys, k)
	})
}

// itemsLocked returns the footprint of q.  p.commitMu must be locked.
func (q *queuedEnvelope) itemsLocked() *itemFootprint {
	if q.footprint == nil {
		// StageEnvelope accepts encoded records without the decoded ops.
		if ops, err := DecodeEnvelopeOps(q.env); err == nil {
			fp := footprintOf(ops)
			fp.stampFirstSeq(q.env.FirstSeq)
			q.footprint = fp
		} else {
			q.footprint = &itemFootprint{
				allItems: true,
				cancels:  []stagedCancel{{seq: q.lastSeq}},
			}
		}
	}
	return q.footprint
}

// isPendingCanceledLocked reports whether any unapplied cancel in p.pendingQueue
// cancels the job (with enqSeq <= cancelSeq, A13). A claim in the WAL behind the
// cancel of its job is not safe because a replica that checkpoints between the
// two deletes the cancel record and leases the job. Scans pendingQueue in place
// with zero heap allocations (C5). p.commitMu must be locked.
func (p *Partition) isPendingCanceledLocked(
	ptr queue.PointerKey,
	ptrHash queue.PointerHash,
	key queue.ItemKey,
	groupID [16]byte,
	flags uint16,
	enqSeq uint64,
) bool {
	if len(p.pendingQueue) == 0 || isFinalizeItem(flags, ptr, groupID, key) {
		return false
	}
	for _, q := range p.pendingQueue {
		if (q.aborted && !q.uncertainCommit) || q.applied || q.lastSeq <= p.appliedSeq {
			continue
		}
		cancels := q.itemsLocked().cancels
		for i := range cancels {
			if cancels[i].matchesJob(ptr, ptrHash, key, groupID, enqSeq) {
				return true
			}
		}
	}
	return false
}

// cancelsJob reports whether any entry in cancels removes the job when it applies.
func cancelsJob(cancels []stagedCancel, ptr queue.PointerKey, key queue.ItemKey, groupID [16]byte, flags uint16, enqSeq uint64) bool {
	if len(cancels) == 0 || isFinalizeItem(flags, ptr, groupID, key) {
		return false
	}
	ptrHash := ptr.PointerHash()
	for i := range cancels {
		if cancels[i].matchesJob(ptr, ptrHash, key, groupID, enqSeq) {
			return true
		}
	}
	return false
}

// lastConflictLocked returns the newest staged and unapplied envelope that fp
// must follow.  envelopes apply in order, so the older ones are done when it is.
// p.commitMu must be locked.
func (p *Partition) lastConflictLocked(fp *itemFootprint) *queuedEnvelope {
	for i := len(p.pendingQueue) - 1; i >= 0; i-- {
		prev := p.pendingQueue[i]
		if (prev.aborted && !prev.uncertainCommit) || prev.applied || prev.lastSeq <= p.appliedSeq {
			continue
		}
		if fp.mustFollow(prev.itemsLocked()) {
			return prev
		}
	}
	return nil
}

// waitConflict returns when done closes, or after a short delay.  the caller
// must check for a conflict again.
func waitConflict(ctx context.Context, done <-chan struct{}) error {
	recheck := time.NewTimer(5 * time.Millisecond)
	defer recheck.Stop()
	select {
	case <-done:
		return nil
	case <-recheck.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// submitPrimaryOps allocates PartitionSeqs, encodes a MutationEnvelope, invokes
// OnEnvelope strictly off all lockrank mutexes in strict FirstSeq order (when
// configured), and applies committed envelopes contiguously.
func (p *Partition) submitPrimaryOps(ctx context.Context, ops []WALOp) (*applyOutcome, error) {
	return p.submitPrimaryOpsWithSelection(ctx, ops, nil)
}

type claimSelection struct {
	readGen           uint64
	qid               uint64
	sequential        bool
	pendingSequential bool
	droppedByCancel   bool
	// live contains the selected jobs in the same order as the claim ops.
	live       []dueCandidate
	coldMutGen uint64
}

// dropStaleClaimsLocked removes each job that changed after ClaimBatch selected
// it from ops and from selection.live.  the WAL record of such a claim would
// lease an acked or canceled job again, or lease a moved job at its old due
// time.  this replica can reject the record while another one accepts it.  the index
// is read only when coldMutateGen shows that a cold row can be gone.
func (p *Partition) dropStaleClaimsLocked(ctx context.Context, ops []WALOp, selection *claimSelection) error {
	ptr := ops[0].Pointer
	ptrHash := ptr.PointerHash()
	st := &p.stripes[ptr.StripeIndex()]
	readIndex := st.coldMutateGen.Load() != selection.coldMutGen
	n := 0
	for i, c := range selection.live {
		st.mu.Lock()
		var hi desc.HotItem
		hot := false
		anyCold := false
		if h, d, found := st.store.LookupByPointer(ptr); found {
			hi, hot, _ = st.store.GetByID(h, c.itemKey)
			anyCold = d.ColdCount() > 0
		}
		st.mu.Unlock()
		if hot == c.isCold || p.inProg.Contains(c.itemKey) || p.prov.IsReserved(c.itemKey) {
			continue
		}
		if !c.isCold && hi != c.hotItem {
			continue
		}
		if c.isCold && !anyCold {
			continue
		}
		if !isFinalizeItem(c.body.Flags, ptr, c.body.GroupID, c.itemKey) &&
			(p.tracker.isCanceled(c.itemKey, c.body.GroupID, ptr.Scope.L4, c.enqueueSeq) ||
				p.tracker.isPointerCanceledAt(ptr, c.enqueueSeq)) {
			continue
		}
		if p.isPendingCanceledLocked(ptr, ptrHash, c.itemKey, c.body.GroupID, c.body.Flags, c.enqueueSeq) {
			selection.droppedByCancel = true
			continue
		}
		if c.isCold && readIndex {
			row, found, err := p.cold.LookupExactItem(ctx, selection.qid, c.itemKey, c.enqueueSeq)
			if err != nil {
				return err
			}
			if !found || row.AtMS != c.atMS || row.Ref != c.coldItem.Ref {
				continue
			}
		}
		selection.live[n] = c
		ops[n] = ops[i]
		// the next submit stamps the current epoch.
		ops[n].TokenEpoch = 0
		n++
	}
	selection.live = selection.live[:n]
	return nil
}

// isSequentialEnqueueOp reports whether an enqueue WALOp opts its pointer
// into sequential/FIFO mode via either the boolean flag or PointerFlagSequential.
func isSequentialEnqueueOp(op *WALOp) bool {
	return op.Sequential || op.PointerFlags&queue.PointerFlagSequential != 0
}

func sequentialEnqueuePointers(ops []WALOp) []queue.PointerKey {
	var pointers []queue.PointerKey
	for i := range ops {
		op := &ops[i]
		if op.Kind == OpEnqueue && isSequentialEnqueueOp(op) && !slices.Contains(pointers, op.Pointer) {
			pointers = append(pointers, op.Pointer)
		}
		for j := range op.Items {
			if isSequentialEnqueueOp(&op.Items[j]) && !slices.Contains(pointers, op.Items[j].Pointer) {
				pointers = append(pointers, op.Items[j].Pointer)
			}
		}
	}
	return pointers
}

func enqueueItemKeys(ops []WALOp) []queue.ItemKey {
	var keys []queue.ItemKey
	for i := range ops {
		op := &ops[i]
		if op.Kind == OpEnqueue {
			keys = append(keys, op.ItemKey)
		}
		for j := range op.Items {
			keys = append(keys, op.Items[j].ItemKey)
		}
	}
	return keys
}

func (p *Partition) hasPendingEnqueueItemLocked(itemKey queue.ItemKey) bool {
	for _, prev := range p.pendingQueue {
		if (prev.aborted && !prev.uncertainCommit) || prev.applied || prev.lastSeq <= p.appliedSeq {
			continue
		}
		if !prev.enqItemKeysChecked {
			ForEachStagedEnqueue(prev.env, func(op *WALOp) {
				prev.enqItemKeys = append(prev.enqItemKeys, op.ItemKey)
			})
			prev.enqItemKeysChecked = true
		}
		if slices.Contains(prev.enqItemKeys, itemKey) {
			return true
		}
	}
	return false
}

func (p *Partition) hasPendingSequentialEnqueueLocked(ptr queue.PointerKey) bool {
	for _, prev := range p.pendingQueue {
		if (prev.aborted && !prev.uncertainCommit) || prev.applied || prev.lastSeq <= p.appliedSeq {
			continue
		}
		// StageEnvelope accepts encoded records without decoding the
		// operations. Cache sequential pointers once so non-enqueue
		// batches stay zero-decode and repeated checks avoid re-decoding.
		if !prev.sequentialPointersChecked {
			ForEachStagedEnqueue(prev.env, func(op *WALOp) {
				if isSequentialEnqueueOp(op) && !slices.Contains(prev.sequentialPointers, op.Pointer) {
					prev.sequentialPointers = append(prev.sequentialPointers, op.Pointer)
				}
			})
			prev.sequentialPointersChecked = true
		}
		if slices.Contains(prev.sequentialPointers, ptr) {
			return true
		}
	}
	return false
}

func canPreEncodePrimaryOps(ops []WALOp) bool {
	if len(ops) == 0 {
		return false
	}
	for i := range ops {
		switch ops[i].Kind {
		case OpCancelItem, OpMutateItemByID:
			return false
		}
	}
	return true
}

func stampTokenEpochTracked(ops []WALOp, epoch partition.OwnershipEpoch) []int {
	var stamped []int
	for i := range ops {
		if (ops[i].Kind == OpClaim || ops[i].Kind == OpConfirmLease) && !ops[i].TokenEpoch.Valid() {
			ops[i].TokenEpoch = epoch
			stamped = append(stamped, i)
		}
	}
	return stamped
}

func updateStampedTokenEpoch(ops []WALOp, stamped []int, epoch partition.OwnershipEpoch) {
	for _, idx := range stamped {
		ops[idx].TokenEpoch = epoch
	}
	for i := range ops {
		if (ops[i].Kind == OpClaim || ops[i].Kind == OpConfirmLease) && !ops[i].TokenEpoch.Valid() {
			ops[i].TokenEpoch = epoch
		}
	}
}

func (p *Partition) submitPrimaryOpsWithSelection(ctx context.Context, ops []WALOp, selection *claimSelection) (*applyOutcome, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	// Pre-encode batch payload off stageLocker and commitMu when ops do not
	// mutate coordinates during prevalidation. If OwnershipEpoch changes before
	// commitMu is acquired, stamped token epochs are updated and re-encoded under commitMu.
	var (
		preEncodedPayload []byte
		preEncodedEpoch   partition.OwnershipEpoch
		preStamped        []int
		hasPreEncoded     bool
	)
	if canPreEncodePrimaryOps(ops) {
		preEpoch := p.OwnershipEpoch()
		if preEpoch.Valid() {
			preStamped = stampTokenEpochTracked(ops, preEpoch)
			if encoded, err := EncodeBatchOps(ops); err == nil {
				preEncodedPayload = encoded
				preEncodedEpoch = preEpoch
				hasPreEncoded = true
			}
		}
	}

	// Fast path when no external replication hook and no deferred apply:
	// sequence and apply under a single commitMu hold.
	if p.cfg.OnEnvelope == nil && p.cfg.OnStageEnvelope == nil && !p.cfg.DeferEngineApply &&
		(selection == nil || p.cfg.HasPendingSequentialEnqueue == nil) {
		var notifications []readyNotification
		p.commitMu.Lock()
		if p.closed {
			p.commitMu.Unlock()
			return nil, queue.ErrClosed
		}
		if p.Role() != RolePrimary {
			p.commitMu.Unlock()
			return nil, ErrNotPrimary
		}
		if err := p.applyIncompleteLocked(); err != nil {
			p.commitMu.Unlock()
			return nil, fmt.Errorf("%w: %w", ErrNotPrimary, err)
		}
		if rejectOut, perr := p.prevalidatePrimaryOpsLocked(ctx, ops, selection); perr != nil {
			p.commitMu.Unlock()
			return nil, perr
		} else if rejectOut != nil {
			p.commitMu.Unlock()
			return rejectOut, nil
		}
		updateStampedTokenEpoch(ops, preStamped, p.ownershipEpoch)
		firstSeq, err := p.seq.NextRange(uint32(len(ops)))
		if err != nil {
			p.commitMu.Unlock()
			return nil, err
		}
		var env partition.MutationEnvelope
		if hasPreEncoded && p.ownershipEpoch == preEncodedEpoch {
			env = partition.MutationEnvelope{
				PartitionID:    p.partID,
				OwnershipEpoch: p.ownershipEpoch,
				FirstSeq:       firstSeq,
				BatchCount:     uint32(len(ops)),
				Payload:        preEncodedPayload,
			}
		} else {
			env, err = EncodeEnvelope(p.partID, p.ownershipEpoch, firstSeq, ops)
			if err != nil {
				p.seq.Reset(firstSeq - 1)
				p.commitMu.Unlock()
				return nil, err
			}
		}
		env.GroupLSN = partition.GroupLSN(firstSeq)
		out, err := p.applyEnvelopeLocked(ctx, env, &notifications)
		p.commitMu.Unlock()

		p.dispatchReadyNotifications(notifications)
		return out, err
	}

	// Ordered staging path: stageLocker guarantees strict FirstSeq delivery
	// order to OnStageEnvelope/OnEnvelope while keeping all lower lockrank
	// mutexes released during WAL staging and replication. Guard unlock with
	// defer so a panic never leaves stageLocker permanently held.
	var stageLocker sync.Locker = &p.stageOrderMu
	if p.cfg.StageLocker != nil {
		stageLocker = p.cfg.StageLocker
	}
	stageLocked := false
	defer func() {
		if stageLocked {
			stageLocker.Unlock()
		}
	}()

	fp := footprintOf(ops)
	for {
		stageLocker.Lock()
		stageLocked = true
		// the lock itself ignores ctx.  a caller that is out of time must not
		// stage a record that nobody waits for.
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		if p.cfg.BeforeStage != nil {
			if err := p.cfg.BeforeStage(ctx); err != nil {
				return nil, err
			}
		}
		// StageLocker blocks new enqueues.  if apply clears this entry, the
		// descriptor check under commitMu sees the new delivery order.
		if selection != nil && !selection.sequential && p.cfg.HasPendingSequentialEnqueue != nil {
			selection.pendingSequential = p.cfg.HasPendingSequentialEnqueue(ops[0].Pointer)
		}

		p.commitMu.Lock()
		if p.closed {
			p.commitMu.Unlock()
			return nil, queue.ErrClosed
		}
		if p.Role() != RolePrimary {
			p.commitMu.Unlock()
			return nil, ErrNotPrimary
		}
		// followers would apply an op that this replica checked against a half
		// applied mutation.  ErrNotPrimary makes the client retry until another
		// replica is primary.
		if err := p.applyIncompleteLocked(); err != nil {
			p.commitMu.Unlock()
			return nil, fmt.Errorf("%w: %w", ErrNotPrimary, err)
		}
		// with DeferEngineApply the caller applies each envelope later, so a
		// wait here never ends.
		if p.cfg.DeferEngineApply {
			break
		}
		// OpMutateItemByID records the due time, attempt and body of its item in
		// the WAL.  OpCancelItem records the due time.  an unapplied op on the same
		// item makes this record stale, and apply then leaves a second cold copy,
		// restores an old attempt or leaves ColdCount too high.  only
		// ops that share the item wait, and they wait without stageLocker, so all
		// other ops share the next commit.
		prev := p.lastConflictLocked(fp)
		if prev == nil {
			break
		}
		// done closes early when the caller of prev times out.  the record can
		// still commit, so waitConflict falls back to its timer.
		done := prev.done
		if prev.closedDone {
			done = nil
		}
		p.commitMu.Unlock()
		stageLocked = false
		stageLocker.Unlock()
		if err := waitConflict(ctx, done); err != nil {
			return nil, err
		}
	}
	if rejectOut, perr := p.prevalidatePrimaryOpsLocked(ctx, ops, selection); perr != nil {
		p.commitMu.Unlock()
		return nil, perr
	} else if rejectOut != nil {
		p.commitMu.Unlock()
		return rejectOut, nil
	}
	updateStampedTokenEpoch(ops, preStamped, p.ownershipEpoch)
	firstSeq, err := p.seq.NextRange(uint32(len(ops)))
	if err != nil {
		p.commitMu.Unlock()
		return nil, err
	}
	var env partition.MutationEnvelope
	if hasPreEncoded && p.ownershipEpoch == preEncodedEpoch {
		env = partition.MutationEnvelope{
			PartitionID:    p.partID,
			OwnershipEpoch: p.ownershipEpoch,
			FirstSeq:       firstSeq,
			BatchCount:     uint32(len(ops)),
			Payload:        preEncodedPayload,
		}
	} else {
		env, err = EncodeEnvelope(p.partID, p.ownershipEpoch, firstSeq, ops)
		if err != nil {
			p.seq.Reset(firstSeq - 1)
			p.commitMu.Unlock()
			return nil, err
		}
	}
	env.GroupLSN = partition.GroupLSN(firstSeq)
	lastSeq, _ := env.LastSeq()
	fp.stampFirstSeq(firstSeq)
	p.setStagedSeqLocked(lastSeq)
	enqKeys := enqueueItemKeys(ops)
	q := &queuedEnvelope{
		sequentialPointers:        sequentialEnqueuePointers(ops),
		sequentialPointersChecked: true,
		enqItemKeys:               enqKeys,
		enqItemKeysChecked:        true,
		footprint:                 fp,
		env:                       env,
		lastSeq:                   lastSeq,
		done:                      make(chan struct{}),
	}
	p.pendingQueue = append(p.pendingQueue, q)
	if len(enqKeys) > 0 {
		p.pendingEnqueueCount.Add(1)
	}
	onStage := p.cfg.OnStageEnvelope
	onEnv := p.cfg.OnEnvelope
	deferApply := p.cfg.DeferEngineApply
	p.commitMu.Unlock()

	if onStage != nil {
		finish, externallyApplied, stageErr := onStage(ctx, env)
		if stageErr != nil {
			var notifications []readyNotification
			preStage := errors.Is(stageErr, ErrPreStageAbort)
			var preErr PreStageAbortError
			if errors.As(stageErr, &preErr) && preErr.Err != nil {
				stageErr = preErr.Err
			}
			p.commitMu.Lock()
			if !q.applied {
				q.aborted = true
				q.uncertainCommit = !preStage
				q.err = stageErr
				q.closeDoneLocked()
				if preStage && len(p.pendingQueue) > 0 && p.pendingQueue[len(p.pendingQueue)-1] == q {
					p.pendingQueue = p.pendingQueue[:len(p.pendingQueue)-1]
					floor := max(p.appliedSeq, p.committedSeq, firstSeq-1)
					for _, rem := range p.pendingQueue {
						if !rem.aborted && rem.lastSeq > floor {
							floor = rem.lastSeq
						}
					}
					p.setStagedSeqLocked(floor)
					p.seq.Reset(floor)
				}
			}
			if !externallyApplied {
				p.drainCommittedHeadsLocked(context.WithoutCancel(ctx), &notifications)
			}
			p.syncPendingEnqueueCountLocked()
			p.commitMu.Unlock()
			stageLocked = false
			stageLocker.Unlock()
			p.dispatchReadyNotifications(notifications)
			return nil, stageErr
		}

		p.commitMu.Lock()
		q.stagedInWAL = true
		q.externallyApplied = externallyApplied
		p.commitMu.Unlock()

		// Phase 1 succeeded: release stageLocker before Phase 2 (WAL flush,
		// replication RTT, and coalesced apply wait) so concurrent writes pipeline.
		stageLocked = false
		stageLocker.Unlock()

		if finish != nil {
			finishReturned := false
			defer func() {
				if !finishReturned {
					var notifications []readyNotification
					p.commitMu.Lock()
					if !q.applied {
						q.aborted = true
						q.uncertainCommit = true
						if q.err == nil {
							q.err = queue.ErrMutationOutcomeUnknown
						}
						q.closeDoneLocked()
					}
					if !externallyApplied {
						p.drainCommittedHeadsLocked(context.WithoutCancel(ctx), &notifications)
					}
					p.syncPendingEnqueueCountLocked()
					p.commitMu.Unlock()
					p.dispatchReadyNotifications(notifications)
				}
			}()
			rerr := finish(ctx)
			finishReturned = true
			if rerr != nil {
				var notifications []readyNotification
				p.commitMu.Lock()
				if !q.applied {
					q.aborted = true
					q.uncertainCommit = true
					q.err = rerr
					q.closeDoneLocked()
				}
				if !externallyApplied {
					p.drainCommittedHeadsLocked(context.WithoutCancel(ctx), &notifications)
				}
				p.commitMu.Unlock()
				p.dispatchReadyNotifications(notifications)
				return nil, rerr
			}
		}

		if deferApply {
			return &applyOutcome{firstSeq: firstSeq}, nil
		}

		if externallyApplied {
			p.commitMu.Lock()
			applied := q.applied
			outcome := q.outcome
			qerr := q.err
			p.commitMu.Unlock()
			if !applied {
				if qerr != nil {
					return nil, qerr
				}
				return nil, fmt.Errorf("%w: primary envelope outcome not applied", queue.ErrMutationOutcomeUnknown)
			}
			return outcome, qerr
		}

		var notifications []readyNotification
		p.commitMu.Lock()
		if p.closed && !q.applied {
			p.commitMu.Unlock()
			return nil, queue.ErrClosed
		}
		if !q.applied {
			q.committed = true
			p.drainCommittedHeadsLocked(context.WithoutCancel(ctx), &notifications)
		}
		p.commitMu.Unlock()
		p.dispatchReadyNotifications(notifications)

		select {
		case <-q.done:
			return q.outcome, q.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	if onEnv != nil {
		if rerr := onEnv(env); rerr != nil {
			var notifications []readyNotification
			preStage := errors.Is(rerr, ErrPreStageAbort)
			var preErr PreStageAbortError
			if errors.As(rerr, &preErr) && preErr.Err != nil {
				rerr = preErr.Err
			}
			p.commitMu.Lock()
			if !q.applied {
				q.aborted = true
				q.uncertainCommit = !preStage
				q.err = rerr
				q.closeDoneLocked()
				if preStage && len(p.pendingQueue) > 0 && p.pendingQueue[len(p.pendingQueue)-1] == q {
					p.pendingQueue = p.pendingQueue[:len(p.pendingQueue)-1]
					floor := max(p.appliedSeq, p.committedSeq, firstSeq-1)
					for _, rem := range p.pendingQueue {
						if !rem.aborted && rem.lastSeq > floor {
							floor = rem.lastSeq
						}
					}
					p.setStagedSeqLocked(floor)
					p.seq.Reset(floor)
				}
			}
			p.drainCommittedHeadsLocked(context.WithoutCancel(ctx), &notifications)
			p.syncPendingEnqueueCountLocked()
			p.commitMu.Unlock()
			stageLocked = false
			stageLocker.Unlock()
			p.dispatchReadyNotifications(notifications)
			return nil, rerr
		}
	}

	if deferApply {
		return &applyOutcome{firstSeq: firstSeq}, nil
	}

	var notifications []readyNotification
	p.commitMu.Lock()
	if p.closed && !q.applied {
		p.commitMu.Unlock()
		return nil, queue.ErrClosed
	}
	if !q.applied {
		q.committed = true
		p.drainCommittedHeadsLocked(context.WithoutCancel(ctx), &notifications)
	}
	p.commitMu.Unlock()
	stageLocked = false
	stageLocker.Unlock()

	p.dispatchReadyNotifications(notifications)

	select {
	case <-q.done:
		return q.outcome, q.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// prevalidatePrimaryOpsLocked validates Enqueue, EnqueueBatch, and CommitLease
// duplicates (inProg + hot + cold) and cancel tombstones on Primary under
// commitMu BEFORE allocating PartitionSeq or calling OnEnvelope so rejected
// cold/hot duplicates never enter the WAL or diverge Primary vs Follower state.
func (p *Partition) prevalidatePrimaryOpsLocked(ctx context.Context, ops []WALOp, selection *claimSelection) (*applyOutcome, error) {
	// a claim can wait for staging across a role change.  reject the old
	// selection before the new primary assigns it a sequence number.
	if selection != nil {
		if selection.readGen != p.prov.readGen.Load() {
			return nil, queue.ErrFenced
		}
		// a parallel selection can skip the head.  a prior enqueue in
		// the WAL can make the pointer sequential before the claim applies.
		ptr := ops[0].Pointer
		if !selection.sequential && (selection.pendingSequential || p.hasPendingSequentialEnqueueLocked(ptr)) {
			return &applyOutcome{prevalidatedReject: true}, nil
		}
		st := &p.stripes[ptr.StripeIndex()]
		st.mu.Lock()
		_, d, found := st.store.LookupByPointer(ptr)
		stale := !found || d.QueueID() != selection.qid || (!selection.sequential && d.HasFlag(desc.FlagSequential))
		st.mu.Unlock()
		if stale {
			return &applyOutcome{prevalidatedReject: true}, nil
		}
		if err := p.dropStaleClaimsLocked(ctx, ops, selection); err != nil {
			return nil, err
		}
		if len(selection.live) < len(ops) {
			return &applyOutcome{prevalidatedReject: true}, nil
		}
	}
	checkOneEnqueue := func(op *WALOp, checkSingleton bool) (EnqueueResp, error) {
		if queue.IsFinalizeItemID(op.ItemID) || queue.IsFinalizePointer(op.Pointer) {
			return EnqueueResp{ItemKey: op.ItemKey}, queue.ErrInvalidArg
		}
		if existing, inIP := p.inProg.Get(op.ItemKey); inIP {
			return EnqueueResp{ItemKey: op.ItemKey, ExistingGroupID: existing.GroupID}, queue.ErrDuplicateItem
		}
		if len(p.pendingQueue) > 0 && p.hasPendingEnqueueItemLocked(op.ItemKey) {
			return EnqueueResp{ItemKey: op.ItemKey}, queue.ErrDuplicateItem
		}
		if dup, existingGID, err := p.checkColdDuplicateCommitLocked(ctx, op.Pointer, op.ItemKey, op.GroupID, 0); err != nil {
			return EnqueueResp{ItemKey: op.ItemKey}, err
		} else if dup {
			return EnqueueResp{ItemKey: op.ItemKey, ExistingGroupID: existingGID}, queue.ErrDuplicateItem
		}
		if dup, existingGID := p.checkHotDuplicateAcrossPartition(op.Pointer, op.ItemKey); dup {
			return EnqueueResp{ItemKey: op.ItemKey, ExistingGroupID: existingGID}, queue.ErrDuplicateItem
		}
		if p.seen.Contains(op.ItemKey, msToSec(op.NowMS)) {
			return EnqueueResp{ItemKey: op.ItemKey}, queue.ErrIdempotentDuplicate
		}
		if checkSingleton && op.HasSingletonKey {
			lk := singletonLockKey{ScopeL4: op.Pointer.Scope.L4, KeyHash: op.SingletonKeyHash}
			if err := p.runs.CheckCanAcquire(lk, op.GroupID); err != nil {
				return EnqueueResp{ItemKey: op.ItemKey}, err
			}
		}
		return EnqueueResp{}, nil
	}

	var confirmRejectErrs []error
	hasConfirmReject := false

	for i := range ops {
		op := &ops[i]
		switch op.Kind {
		case OpEnqueue:
			resp, err := checkOneEnqueue(op, true)
			if err != nil {
				if isLogicalRejectErr(err) {
					return &applyOutcome{enqueueResps: []EnqueueResp{resp}, err: err, prevalidatedReject: true}, nil
				}
				return nil, err
			}
		case OpEnqueueBatch:
			seen := make(map[queue.ItemKey]struct{}, len(op.Items))
			batchLocks := make(map[singletonLockKey][16]byte)
			batchRunToLock := make(map[[16]byte]singletonLockKey)
			for j := range op.Items {
				ch := &op.Items[j]
				if _, dup := seen[ch.ItemKey]; dup {
					return &applyOutcome{err: queue.ErrDuplicateItem, prevalidatedReject: true}, nil
				}
				seen[ch.ItemKey] = struct{}{}
				resp, err := checkOneEnqueue(ch, true)
				if err != nil {
					if isLogicalRejectErr(err) {
						return &applyOutcome{enqueueResps: []EnqueueResp{resp}, err: err, prevalidatedReject: true}, nil
					}
					return nil, err
				}
				if ch.HasSingletonKey {
					lk := singletonLockKey{ScopeL4: ch.Pointer.Scope.L4, KeyHash: ch.SingletonKeyHash}
					if prevOwner, ok := batchLocks[lk]; ok && prevOwner != ch.GroupID {
						return &applyOutcome{err: queue.ErrSingletonExists, prevalidatedReject: true}, nil
					}
					if prevLK, ok := batchRunToLock[ch.GroupID]; ok {
						if prevLK.ScopeL4 != lk.ScopeL4 {
							return &applyOutcome{err: queue.ErrInvalidArg, prevalidatedReject: true}, nil
						}
						if prevLK != lk {
							return &applyOutcome{err: queue.ErrSingletonExists, prevalidatedReject: true}, nil
						}
					}
					batchLocks[lk] = ch.GroupID
					batchRunToLock[ch.GroupID] = lk
				}
			}
		case OpConfirmLease:
			setConfirmReject := func(rerr error) {
				if confirmRejectErrs == nil {
					confirmRejectErrs = make([]error, len(ops))
				}
				confirmRejectErrs[i] = rerr
				hasConfirmReject = true
			}
			if p.isPendingCanceledLocked(op.Pointer, op.Pointer.PointerHash(), op.ItemKey, op.GroupID, op.Flags, op.EnqueueSeq) {
				setConfirmReject(queue.ErrCanceled)
				continue
			}
			if op.HasToken {
				if err := op.Token.ValidateForPartition(p.partID, p.ownershipEpoch); err != nil {
					if isLogicalRejectErr(err) {
						setConfirmReject(err)
						continue
					}
					return nil, err
				}
				if cur, inIP := p.inProg.Get(op.ItemKey); inIP {
					if cur.Token.Token == op.Token.Token || (cur.ProvToken != 0 && cur.ProvToken == op.Token.Token) {
						if !isFinalizeItem(cur.Flags, cur.Pointer, cur.GroupID, cur.ItemKey) &&
							(p.tracker.isCanceled(cur.ItemKey, cur.GroupID, cur.Pointer.Scope.L4, cur.EnqueueSeq) ||
								p.tracker.isPointerCanceledAt(cur.Pointer, cur.EnqueueSeq)) {
							setConfirmReject(queue.ErrCanceled)
						}
						continue
					}
					setConfirmReject(queue.ErrInvalidLease)
					continue
				}
				pe, ok := p.prov.Lookup(op.ItemKey)
				if !ok || pe.Token.Token != op.Token.Token {
					if !ok && p.tracker.hasItemCancel(op.ItemKey) {
						setConfirmReject(queue.ErrCanceled)
					} else {
						setConfirmReject(queue.ErrInvalidLease)
					}
					continue
				}
			}
			if !isFinalizeItem(op.Flags, op.Pointer, op.GroupID, op.ItemKey) &&
				(p.tracker.isCanceled(op.ItemKey, op.GroupID, op.Pointer.Scope.L4, op.EnqueueSeq) ||
					p.tracker.isPointerCanceledAt(op.Pointer, op.EnqueueSeq)) {
				setConfirmReject(queue.ErrCanceled)
				continue
			}
			st := &p.stripes[op.Pointer.StripeIndex()]
			st.mu.Lock()
			h, d, found := st.store.LookupByPointer(op.Pointer)
			liveExist := false
			if found {
				if hasHot, _ := st.store.HasID(h, op.ItemKey); hasHot {
					liveExist = true
				} else if d.ColdCount() > 0 {
					liveExist = true
				}
			}
			st.mu.Unlock()
			if !liveExist {
				setConfirmReject(queue.ErrNotFound)
			}
		case OpCommitLease:
			if !op.HasToken {
				return &applyOutcome{err: queue.ErrInvalidLease, prevalidatedReject: true}, nil
			}
			if err := op.Token.ValidateForPartition(p.partID, p.ownershipEpoch); err != nil {
				if isLogicalRejectErr(err) {
					return &applyOutcome{err: err, prevalidatedReject: true}, nil
				}
				return nil, err
			}
			entry, ok := p.inProg.Validate(op.ItemKey, op.Token)
			if !ok {
				return &applyOutcome{err: queue.ErrInvalidLease, prevalidatedReject: true}, nil
			}
			seen := make(map[queue.ItemKey]struct{}, len(op.Items))
			for j := range op.Items {
				ch := &op.Items[j]
				if ch.ItemKey == op.ItemKey {
					return &applyOutcome{err: queue.ErrDuplicateItem, prevalidatedReject: true}, nil
				}
				if _, dup := seen[ch.ItemKey]; dup {
					return &applyOutcome{err: queue.ErrDuplicateItem, prevalidatedReject: true}, nil
				}
				seen[ch.ItemKey] = struct{}{}
				resp, err := checkOneEnqueue(ch, false)
				if err != nil {
					if isLogicalRejectErr(err) {
						return &applyOutcome{enqueueResps: []EnqueueResp{resp}, err: err, prevalidatedReject: true}, nil
					}
					return nil, err
				}
			}
			if err := p.runs.ValidateCommitLease(op.ItemKey, entry.GroupID, op.Items); err != nil {
				if isLogicalRejectErr(err) {
					return &applyOutcome{err: err, prevalidatedReject: true}, nil
				}
				return nil, err
			}
		case OpUnclaim:
			if !op.HasToken {
				return &applyOutcome{err: queue.ErrInvalidLease, prevalidatedReject: true}, nil
			}
			if err := op.Token.ValidateForPartition(p.partID, p.ownershipEpoch); err != nil {
				if isLogicalRejectErr(err) {
					return &applyOutcome{err: err, prevalidatedReject: true}, nil
				}
				return nil, err
			}
			cur, ok := p.inProg.Validate(op.ItemKey, op.Token)
			if !ok {
				return &applyOutcome{err: queue.ErrInvalidLease, prevalidatedReject: true}, nil
			}
			// an attempt reset can commit after the caller built this op.  without
			// the body, each replica with a cold copy would lose the payload.
			if cur.BodyDirty && !op.HasCarriedPayload {
				return &applyOutcome{err: errUnclaimNeedsBody, prevalidatedReject: true}, nil
			}
		case OpCancelItem:
			// Resolve authoritative live coordinates under commitMu before WAL
			// staging so concurrent Requeue/Unclaim/Mutate cannot leave stale
			// (Pointer, AtMS, EnqueueSeq) in the replicated cancel record.
			// With DeferEngineApply an unapplied envelope can still move this
			// item, because submit does not wait for it.  Then keep
			// Pointer/GroupID hints and finalize checks but leave AtMS/EnqueueSeq
			// zeroed so applyCancelItemLocked cannot delete or decrement cold
			// state using pre-move coordinates.
			hasPending := p.lastConflictLocked(&itemFootprint{
				keys: []queue.ItemKey{op.ItemKey},
				byID: true,
			}) != nil
			if ip, ok := p.inProg.Get(op.ItemKey); ok {
				if isFinalizeItem(ip.Flags, ip.Pointer, ip.GroupID, ip.ItemKey) {
					return &applyOutcome{prevalidatedReject: true}, nil
				}
				op.Pointer = ip.Pointer
				op.Flags = ip.Flags
				if ip.GroupID != ([16]byte{}) {
					op.GroupID = ip.GroupID
				}
				if hasPending {
					op.AtMS = 0
					op.EnqueueSeq = 0
				} else {
					op.AtMS = ip.AtMS
					op.EnqueueSeq = ip.EnqueueSeq
				}
				continue
			}
			var hintPtr *queue.PointerKey
			if op.Pointer != (queue.PointerKey{}) {
				ptrCopy := op.Pointer
				hintPtr = &ptrCopy
			}
			loc, found, lerr := p.locateItemPrimary(ctx, op.ItemKey, hintPtr, false)
			if lerr != nil {
				return nil, lerr
			}
			if found {
				if isFinalizeItem(loc.flags, loc.pointer, loc.groupID, loc.itemKey) {
					return &applyOutcome{prevalidatedReject: true}, nil
				}
				op.Pointer = loc.pointer
				op.Flags = loc.flags
				if loc.groupID != ([16]byte{}) {
					op.GroupID = loc.groupID
				}
				if hasPending {
					op.AtMS = 0
					op.EnqueueSeq = 0
				} else {
					op.AtMS = loc.atMS
					op.EnqueueSeq = loc.enqueueSeq
				}
			} else {
				op.AtMS = 0
				op.EnqueueSeq = 0
			}
		case OpMutateItemByID:
			// Re-verify live coordinates under commitMu before WAL allocation so
			// raced deletes/moves/provisional claims never diverge or corrupt ColdCount.
			var hintPtr *queue.PointerKey
			if op.Pointer != (queue.PointerKey{}) {
				ptrCopy := op.Pointer
				hintPtr = &ptrCopy
			}
			loc, found, lerr := p.locateItemPrimary(ctx, op.ItemKey, hintPtr, !op.MutateDelete)
			if lerr != nil {
				return nil, lerr
			}
			if !found {
				return &applyOutcome{err: queue.ErrNotFound, prevalidatedReject: true}, nil
			}
			if op.MutateDelete && isFinalizeItem(loc.flags, loc.pointer, loc.groupID, loc.itemKey) {
				return &applyOutcome{err: queue.ErrNotFound, prevalidatedReject: true}, nil
			}
			if op.MutateUnleasedOnly && (loc.inProg || loc.provisional) {
				return &applyOutcome{err: queue.ErrItemLeased, prevalidatedReject: true}, nil
			}
			op.Pointer = loc.pointer
			op.GroupID = loc.groupID
			op.OldAtMS = loc.atMS
			op.HasOldAtMS = true
			op.EnqueueSeq = loc.enqueueSeq
			op.Flags = loc.flags
			op.ScavengeCount = loc.scavengeCount
			op.ProvisionalExpiries = loc.provisionalExpiries
			if !op.MutateDelete {
				finalAttempt := loc.attempt
				if op.MutateResetAttempt {
					finalAttempt = 0
				}
				op.Attempt = finalAttempt
				op.ItemID = loc.body.ItemID
				op.ConstraintKeys = loc.body.ConstraintKeys
				op.Payload = loc.body.Payload
				op.HasCarriedPayload = true
			} else {
				op.Attempt = loc.attempt
			}
		}
	}
	if hasConfirmReject {
		var firstErr error
		for _, e := range confirmRejectErrs {
			if e != nil {
				firstErr = e
				break
			}
		}
		return &applyOutcome{
			err:                firstErr,
			opErrs:             confirmRejectErrs,
			prevalidatedReject: true,
		}, nil
	}
	return nil, nil
}

func (p *Partition) drainCommittedHeadsLocked(ctx context.Context, notifications *[]readyNotification) {
	for len(p.pendingQueue) > 0 {
		head := p.pendingQueue[0]
		if head.lastSeq <= p.appliedSeq {
			p.pendingQueue = p.pendingQueue[1:]
			head.closeDoneLocked()
			continue
		}
		if head.aborted {
			if !head.uncertainCommit {
				p.pendingQueue = p.pendingQueue[1:]
				continue
			}
			// An aborted head that may have committed in WAL must never be skipped
			// to apply later envelopes over a sequence gap. Fail closed on any
			// committed successors waiting behind it.
			gapErr := fmt.Errorf("%w: pending head seq=%d has uncertain commit outcome", queue.ErrMutationOutcomeUnknown, head.env.FirstSeq)
			for i := 1; i < len(p.pendingQueue); i++ {
				next := p.pendingQueue[i]
				if next.committed && !next.applied {
					next.aborted = true
					next.uncertainCommit = true
					next.err = gapErr
					next.closeDoneLocked()
				}
			}
			break
		}
		if !head.committed {
			break
		}
		if !head.externallyApplied && !p.hasExternalSeqGaps && p.cfg.OnStageEnvelope == nil && head.env.FirstSeq > p.appliedSeq+1 {
			gapErr := fmt.Errorf("%w: non-contiguous committed head firstSeq=%d appliedSeq=%d", queue.ErrMutationOutcomeUnknown, head.env.FirstSeq, p.appliedSeq)
			head.aborted = true
			head.uncertainCommit = true
			head.err = gapErr
			head.closeDoneLocked()
			break
		}
		p.pendingQueue = p.pendingQueue[1:]
		head.applied = true
		out, aerr := p.applyEnvelopeLocked(ctx, head.env, notifications)
		head.outcome = out
		head.err = aerr
		head.closeDoneLocked()
	}
	p.syncPendingEnqueueCountLocked()
}

// ErrApplyIncomplete means a storage error stopped a mutation halfway.  the
// partition rejects applies and checkpoints until it opens again and replays the
// WAL from its last checkpoint.
var ErrApplyIncomplete = errors.New("queue/engine: apply incomplete")

// ErrReplayIncomplete means WAL replay has not reached the newest tombstone or
// rewrite marker in the index, so the partition cannot be checkpointed yet.
var ErrReplayIncomplete = errors.New("queue/engine: WAL replay incomplete")

// applyIncompleteLocked does not wrap the storage error.  a wrapped context or
// closed error lets the shard retry and stay healthy.
func (p *Partition) applyIncompleteLocked() error {
	if p.applyErr == nil {
		return nil
	}
	return fmt.Errorf("%w: %v", ErrApplyIncomplete, p.applyErr)
}

func (p *Partition) applyEnvelopeLocked(
	ctx context.Context,
	env partition.MutationEnvelope,
	notifications *[]readyNotification,
) (*applyOutcome, error) {
	return p.applyEnvelopeWithOptionsLocked(ctx, env, false, notifications)
}

func (p *Partition) applyEnvelopeWithOptionsLocked(
	ctx context.Context,
	env partition.MutationEnvelope,
	allowOlderEpoch bool,
	notifications *[]readyNotification,
) (_ *applyOutcome, retErr error) {
	if p.closed {
		return nil, queue.ErrClosed
	}
	if err := p.applyIncompleteLocked(); err != nil {
		return nil, err
	}
	if err := env.Validate(); err != nil {
		return nil, err
	}
	if env.PartitionID != p.partID {
		return nil, partition.ErrWrongPartition
	}
	if env.OwnershipEpoch < p.ownershipEpoch && !allowOlderEpoch {
		return nil, partition.ErrStaleOwnershipEpoch
	}
	if env.OwnershipEpoch > p.ownershipEpoch {
		return nil, partition.ErrFutureOwnershipEpoch
	}
	lastSeq, err := env.LastSeq()
	if err != nil {
		return nil, err
	}

	// Clean idempotent skip for already-applied envelopes (replay / bounce-back).
	if lastSeq <= p.appliedSeq {
		return &applyOutcome{firstSeq: env.FirstSeq}, nil
	}

	if !p.hasCheckpointed && p.needsUncheckpointedPurge {
		if perr := p.cold.PurgeAboveSeq(ctx, 0); perr != nil {
			return nil, perr
		}
		p.needsUncheckpointedPurge = false
	}

	ops, err := DecodeEnvelopeOps(env)
	if err != nil {
		return nil, err
	}

	out := &applyOutcome{
		firstSeq:           env.FirstSeq,
		opErrs:             make([]error, len(ops)),
		confirmTokens:      make([]queue.LogicalLeaseToken, len(ops)),
		confirmExpiresList: make([]int64, len(ops)),
	}
	walSeq := uint64(env.GroupLSN)
	if walSeq == 0 {
		walSeq = uint64(env.FirstSeq)
	}

	// a failure from here on can leave part of the envelope applied.  a logical
	// reject leaves the partition complete.
	defer func() {
		if retErr != nil && !isLogicalRejectErr(retErr) {
			p.applyErr = retErr
			p.applyFailed.Store(true)
		}
	}()

	for i := range ops {
		opSeq := env.FirstSeq + partition.PartitionSeq(i)
		if opSeq <= p.appliedSeq {
			continue
		}
		if ops[i].NowMS > p.lastAppliedNowMS {
			p.lastAppliedNowMS = ops[i].NowMS
			p.lastAppliedNowMSAtomic.Store(ops[i].NowMS)
		}
		opWALSeq := walSeq
		if env.GroupLSN == 0 {
			opWALSeq = uint64(opSeq)
		}

		if err := p.applyOneOpLocked(ctx, env.OwnershipEpoch, opSeq, opWALSeq, i, &ops[i], out, notifications); err != nil {
			return out, err
		}

		if ops[i].Kind != OpReplicaDigest {
			p.lastNonDigestSeqAtomic.Store(uint64(opSeq))
		}
		if opSeq > p.appliedSeq {
			p.setAppliedSeqLocked(opSeq)
		}
		if opSeq > p.committedSeq {
			p.committedSeq = opSeq
		}
		if opSeq > p.stagedSeq {
			p.setStagedSeqLocked(opSeq)
		}
		if opWALSeq > p.lastAppliedWALSeq {
			p.lastAppliedWALSeq = opWALSeq
		}
		p.seq.AdvanceFloor(opSeq)
	}

	if p.tracker.hasAnyRemovedItemAtomic.Load() {
		p.tracker.pruneRemovedItems(uint64(p.appliedSeq), msToSec(p.lastAppliedNowMS))
	}

	return out, nil
}

// markDirtyCheckpointLocked marks checkpointable metadata dirty even when
// appliedSeq did not advance (for example epoch bumps or hot-to-cold spills).
func (p *Partition) markDirtyCheckpointLocked() {
	p.dirtyCheckpoint = true
	if p.ckptInFlight {
		p.ckptInFlightDirty = true
	}
}

// noteHotUncheckpointedLocked pins WALReclaimFloor at walSeq (GroupLSN space)
// until a durable Checkpoint persists the hot/metadata state. Never compares
// GroupLSN against PartitionSeq (checkpointSeq).
func (p *Partition) noteHotUncheckpointedLocked(walSeq uint64) {
	if walSeq == 0 {
		return
	}
	if p.minUncheckpointedWALSeq == 0 || walSeq < p.minUncheckpointedWALSeq {
		p.minUncheckpointedWALSeq = walSeq
	}
	if p.ckptInFlight {
		if p.ckptInFlightMinWALSeq == 0 || walSeq < p.ckptInFlightMinWALSeq {
			p.ckptInFlightMinWALSeq = walSeq
		}
	}
}

func (p *Partition) applyOneOpLocked(
	ctx context.Context,
	epoch partition.OwnershipEpoch,
	opSeq partition.PartitionSeq,
	walSeq uint64,
	opIdx int,
	op *WALOp,
	out *applyOutcome,
	notifications *[]readyNotification,
) error {
	switch op.Kind {
	case OpEnqueue:
		resp, err := p.applyEnqueueOneLocked(ctx, opSeq, walSeq, op, notifications)
		if err != nil {
			if isLogicalRejectErr(err) {
				out.err = err
				if opIdx < len(out.opErrs) {
					out.opErrs[opIdx] = err
				}
				out.enqueueResps = append(out.enqueueResps, resp)
				return nil
			}
			return err
		}
		out.enqueueResps = append(out.enqueueResps, resp)
		return nil

	case OpEnqueueBatch:
		// Pre-validate intra-batch duplicates, group/pointer cancellations,
		// seenRing, singleton locks, and live hot/inProg/cold duplicates before
		// mutating any state.
		seen := make(map[queue.ItemKey]struct{}, len(op.Items))
		batchLocks := make(map[singletonLockKey][16]byte)
		batchRunToLock := make(map[[16]byte]singletonLockKey)
		nowSec := msToSec(op.NowMS)
		p.seen.Prune(nowSec)
		for i := range op.Items {
			ch := &op.Items[i]
			if queue.IsFinalizeItemID(ch.ItemID) || queue.IsFinalizePointer(ch.Pointer) {
				out.err = queue.ErrInvalidArg
				return nil
			}
			if _, dup := seen[ch.ItemKey]; dup {
				out.err = queue.ErrDuplicateItem
				return nil
			}
			seen[ch.ItemKey] = struct{}{}
			if existing, inIP := p.inProg.Get(ch.ItemKey); inIP {
				out.err = queue.ErrDuplicateItem
				out.enqueueResps = append(out.enqueueResps, EnqueueResp{ItemKey: ch.ItemKey, ExistingGroupID: existing.GroupID})
				return nil
			}
			if dup, existingGID := p.checkHotDuplicateAcrossPartition(ch.Pointer, ch.ItemKey); dup {
				out.err = queue.ErrDuplicateItem
				out.enqueueResps = append(out.enqueueResps, EnqueueResp{ItemKey: ch.ItemKey, ExistingGroupID: existingGID})
				return nil
			}
			chEnqSeq := ch.EnqueueSeq
			if chEnqSeq == 0 {
				chEnqSeq = uint64(opSeq)
			}
			if dup, existingGID, cerr := p.checkColdDuplicateCommitLocked(ctx, ch.Pointer, ch.ItemKey, ch.GroupID, chEnqSeq); cerr != nil {
				return cerr
			} else if dup {
				out.err = queue.ErrDuplicateItem
				out.enqueueResps = append(out.enqueueResps, EnqueueResp{ItemKey: ch.ItemKey, ExistingGroupID: existingGID})
				return nil
			}
			if p.seen.Contains(ch.ItemKey, nowSec) {
				out.err = queue.ErrIdempotentDuplicate
				return nil
			}
			if p.tracker.isGroupCanceledAt(ch.GroupID, chEnqSeq) || p.tracker.isPointerCanceledAt(ch.Pointer, chEnqSeq) {
				out.err = queue.ErrCanceled
				return nil
			}
			if ch.HasSingletonKey {
				lk := singletonLockKey{ScopeL4: ch.Pointer.Scope.L4, KeyHash: ch.SingletonKeyHash}
				if err := p.runs.CheckCanAcquire(lk, ch.GroupID); err != nil {
					out.err = err
					return nil
				}
				if prevOwner, ok := batchLocks[lk]; ok && prevOwner != ch.GroupID {
					out.err = queue.ErrSingletonExists
					return nil
				}
				if prevLK, ok := batchRunToLock[ch.GroupID]; ok {
					if prevLK.ScopeL4 != lk.ScopeL4 {
						out.err = queue.ErrInvalidArg
						return nil
					}
					if prevLK != lk {
						out.err = queue.ErrSingletonExists
						return nil
					}
				}
				batchLocks[lk] = ch.GroupID
				batchRunToLock[ch.GroupID] = lk
			}
		}
		type batchInserted struct {
			ptr               queue.PointerKey
			itemKey           queue.ItemKey
			groupID           [16]byte
			atMS              int64
			enqSeq            uint64
			directCold        bool
			newlyMaterialized bool
			runUndo           enqueueRunUndo
		}
		savedQIDHighWater := p.qidSeq.HighWater()
		inserted := make([]batchInserted, 0, len(op.Items))
		respMark := len(out.enqueueResps)
		notifMark := 0
		if notifications != nil {
			notifMark = len(*notifications)
		}
		for i := range op.Items {
			ch := &op.Items[i]
			resp, runUndo, mat, err := p.applyEnqueueOneInternalLocked(ctx, opSeq, walSeq, ch, notifications)
			if err != nil {
				if isLogicalRejectErr(err) {
					out.err = err
					return nil
				}
				// Roll back already-inserted items 0..i-1 so WAL replay retries
				// cleanly with zero leaked Arena handles and zero partial loss.
				// Use WithoutCancel(ctx) so a caller cancellation cannot skip
				// cold deletion and ColdCount/groupPtrs cleanup.
				rollbackCtx := context.WithoutCancel(ctx)
				touchedStripes := make(map[uint8]struct{}, len(inserted)+1)
				touchedStripes[ch.Pointer.StripeIndex()] = struct{}{}
				for j := len(inserted) - 1; j >= 0; j-- {
					ins := inserted[j]
					touchedStripes[ins.ptr.StripeIndex()] = struct{}{}
					if ins.newlyMaterialized {
						st := &p.stripes[ins.ptr.StripeIndex()]
						var freed ArenaHandle
						var coldQID uint64
						removedHot := false
						st.mu.Lock()
						if h, d, found := st.store.LookupByPointer(ins.ptr); found {
							coldQID = d.QueueID()
							if hi, ok, _ := p.deleteHotByIDLocked(st, h, ins.itemKey); ok {
								removedHot = true
								freed = ArenaHandle(hi.PayloadRef)
								p.itemPtrHint.Delete(ins.itemKey)
								p.tracker.removeGroupItem(coldQID, ins.groupID)
								p.maybeReleaseEmptyPointerLocked(st, h, d)
							}
						}
						st.mu.Unlock()
						if freed != 0 {
							p.arena.Free(freed)
						}
						if !removedHot && coldQID != 0 && (ins.directCold || p.cold.HasItem(coldQID, ins.itemKey)) {
							if derr := p.cold.DeleteItemWithWALSeq(rollbackCtx, coldQID, ins.atMS, ins.itemKey, ins.enqSeq, walSeq); derr == nil {
								st.coldMutateGen.Add(1)
								st.mu.Lock()
								if h, d, found := st.store.LookupByID(coldQID); found && d.ColdCount() > 0 {
									cm, chs, has := st.store.ColdMeta(h)
									if !has {
										cm = desc.EmptyWatermarkMS
									}
									nc := d.ColdCount() - 1
									if nc == 0 {
										cm = desc.EmptyWatermarkMS
										chs = 0
									}
									_ = p.setColdStateLocked(st, h, d, nc, cm, chs)
									p.tracker.removeGroupItem(coldQID, ins.groupID)
									p.maybeReleaseEmptyPointerLocked(st, h, d)
								}
								st.mu.Unlock()
							}
						}
					}
					p.runs.RollbackEnqueue(ins.runUndo)
				}
				// Restore qidSeq if every pointer allocated during the failed batch
				// was released cleanly so retry replays assign identical QueueIDs.
				if p.qidSeq.HighWater() > savedQIDHighWater {
					anyRetained := false
					for si := range touchedStripes {
						st := &p.stripes[si]
						st.mu.Lock()
						for qid := range st.liveQIDs {
							if desc.QueueIDSeqNum(qid) > savedQIDHighWater {
								anyRetained = true
								break
							}
						}
						st.mu.Unlock()
						if anyRetained {
							break
						}
					}
					if !anyRetained {
						p.qidSeq = desc.NewQueueIDSeq(savedQIDHighWater)
					}
				}
				out.enqueueResps = out.enqueueResps[:respMark]
				if notifications != nil {
					*notifications = (*notifications)[:notifMark]
				}
				return err
			}
			enqSeq := ch.EnqueueSeq
			if enqSeq == 0 {
				enqSeq = uint64(opSeq)
			}
			inserted = append(inserted, batchInserted{
				ptr:               ch.Pointer,
				itemKey:           ch.ItemKey,
				groupID:           ch.GroupID,
				atMS:              ch.AtMS,
				enqSeq:            enqSeq,
				directCold:        resp.DirectCold,
				newlyMaterialized: mat.newlyMaterialized,
				runUndo:           runUndo,
			})
			out.enqueueResps = append(out.enqueueResps, resp)
		}
		return nil

	case OpClaim:
		tok, err := p.applyClaimLocked(ctx, epoch, opSeq, op, notifications)
		if err != nil {
			if isLogicalRejectErr(err) {
				out.claimTokens = append(out.claimTokens, queue.LogicalLeaseToken{})
				return nil
			}
			return err
		}
		out.claimTokens = append(out.claimTokens, tok)
		p.noteHotUncheckpointedLocked(walSeq)
		return nil

	case OpConfirmLease:
		tok, exp, err := p.applyConfirmLeaseLocked(ctx, epoch, opSeq, op, notifications)
		if err != nil {
			if isLogicalRejectErr(err) {
				out.err = err
				if opIdx < len(out.opErrs) {
					out.opErrs[opIdx] = err
				}
				return nil
			}
			return err
		}
		out.confirmToken = tok
		out.confirmExpires = exp
		if opIdx < len(out.confirmTokens) {
			out.confirmTokens[opIdx] = tok
		}
		if opIdx < len(out.confirmExpiresList) {
			out.confirmExpiresList[opIdx] = exp
		}
		p.noteHotUncheckpointedLocked(walSeq)
		return nil

	case OpExtendLease:
		if err := p.applyExtendLeaseLocked(opSeq, op); err != nil {
			if isLogicalRejectErr(err) {
				out.err = err
				if opIdx < len(out.opErrs) {
					out.opErrs[opIdx] = err
				}
				return nil
			}
			return err
		}
		p.noteHotUncheckpointedLocked(walSeq)
		return nil

	case OpRequeue:
		if err := p.applyRequeueLocked(ctx, opSeq, walSeq, op, notifications); err != nil {
			if isLogicalRejectErr(err) {
				out.err = err
				if opIdx < len(out.opErrs) {
					out.opErrs[opIdx] = err
				}
				return nil
			}
			return err
		}
		p.noteHotUncheckpointedLocked(walSeq)
		return nil

	case OpAckLease:
		if err := p.applyAckLeaseLocked(ctx, opSeq, walSeq, op, notifications); err != nil {
			if isLogicalRejectErr(err) {
				out.err = err
				if opIdx < len(out.opErrs) {
					out.opErrs[opIdx] = err
				}
				return nil
			}
			return err
		}
		p.noteHotUncheckpointedLocked(walSeq)
		return nil

	case OpCommitLease:
		resps, err := p.applyCommitLeaseLocked(ctx, opSeq, walSeq, op, notifications)
		if err != nil {
			if isLogicalRejectErr(err) {
				out.err = err
				if opIdx < len(out.opErrs) {
					out.opErrs[opIdx] = err
				}
				return nil
			}
			return err
		}
		out.enqueueResps = resps
		p.noteHotUncheckpointedLocked(walSeq)
		return nil

	case OpCancelItem:
		return p.applyCancelItemLocked(ctx, opSeq, walSeq, op, notifications)

	case OpCancelGroup:
		if err := p.applyCancelGroupLocked(ctx, opSeq, walSeq, op, notifications); err != nil {
			return err
		}
		p.noteHotUncheckpointedLocked(walSeq)
		return nil

	case OpBulkCancel:
		if err := p.applyBulkCancelLocked(ctx, opSeq, walSeq, op, notifications); err != nil {
			return err
		}
		p.noteHotUncheckpointedLocked(walSeq)
		return nil

	case OpParkBucket:
		p.applyParkBucketLocked(op, notifications)
		p.noteHotUncheckpointedLocked(walSeq)
		return nil

	case OpWakeGroup:
		out.unparkedCount += p.applyWakeGroupLocked(op, notifications)
		p.noteHotUncheckpointedLocked(walSeq)
		return nil

	case OpScavenge:
		if err := p.applyScavengeLocked(ctx, opSeq, walSeq, op, &out.scavengeResp, notifications); err != nil {
			return err
		}
		p.noteHotUncheckpointedLocked(walSeq)
		return nil

	case OpSetScopePriority:
		if p.tracker.setScopePriority(op.ScopeLevel, op.ScopeID, op.Pointer, op.Priority, op.Version, op.Explicit) &&
			p.sink != nil && notifications != nil {
			*notifications = append(*notifications, readyNotification{
				kind:       notifyScopePriorityChanged,
				scopeLevel: op.ScopeLevel,
				scopeID:    op.ScopeID,
				ptr:        op.Pointer,
			})
		}
		p.noteHotUncheckpointedLocked(walSeq)
		return nil

	case OpPauseScope:
		if p.tracker.setScopePaused(op.ScopeLevel, op.ScopeID, true, op.Version) &&
			p.sink != nil && notifications != nil && p.liveQIDsTotal.Load() > 0 &&
			p.tracker.isScopePaused(op.ScopeLevel, op.ScopeID) {
			for i := range p.stripes {
				st := &p.stripes[i]
				if st.liveQIDCount.Load() == 0 {
					continue
				}
				st.mu.Lock()
				for qid := range st.liveQIDs {
					_, d, ok := st.store.LookupByID(qid)
					if !ok {
						continue
					}
					ptr, okPtr := st.store.PointerKeyFor(d)
					if !okPtr || queue.IsFinalizePointer(ptr) || !pointerMatchesScope(ptr, op.ScopeLevel, op.ScopeID) {
						continue
					}
					if !p.tracker.isPointerPaused(ptr) {
						continue
					}
					*notifications = append(*notifications, readyNotification{
						kind: notifyEmpty,
						ptr:  ptr,
						event: queue.ReadyEvent{
							Kind:     queue.ReadyEventEmpty,
							Pointer:  ptr,
							EventSeq: p.nextReadyEventSeq(),
						},
					})
				}
				st.mu.Unlock()
			}
		}
		p.noteHotUncheckpointedLocked(walSeq)
		return nil

	case OpUnpauseScope:
		if p.tracker.setScopePaused(op.ScopeLevel, op.ScopeID, false, op.Version) &&
			p.sink != nil && notifications != nil && p.liveQIDsTotal.Load() > 0 &&
			!p.tracker.isScopePaused(op.ScopeLevel, op.ScopeID) {
			nowMS := p.ClampedNowMS()
			for i := range p.stripes {
				st := &p.stripes[i]
				if st.liveQIDCount.Load() == 0 {
					continue
				}
				st.mu.Lock()
				for qid := range st.liveQIDs {
					h, d, ok := st.store.LookupByID(qid)
					if !ok {
						continue
					}
					ptr, okPtr := st.store.PointerKeyFor(d)
					if !okPtr || queue.IsFinalizePointer(ptr) || !pointerMatchesScope(ptr, op.ScopeLevel, op.ScopeID) {
						continue
					}
					p.recordPointerReadyNotificationAtNowLocked(st, h, d, ptr, nowMS, notifications)
				}
				st.mu.Unlock()
			}
		}
		p.noteHotUncheckpointedLocked(walSeq)
		return nil

	case OpUnclaim:
		if err := p.applyUnclaimLocked(ctx, opSeq, walSeq, op, notifications); err != nil {
			if isLogicalRejectErr(err) {
				out.err = err
				if opIdx < len(out.opErrs) {
					out.opErrs[opIdx] = err
				}
				return nil
			}
			return err
		}
		p.noteHotUncheckpointedLocked(walSeq)
		return nil

	case OpCancelPointer:
		if err := p.applyCancelPointerLocked(ctx, opSeq, walSeq, op, notifications); err != nil {
			return err
		}
		p.noteHotUncheckpointedLocked(walSeq)
		return nil

	case OpMutateItemByID:
		if err := p.applyMutateItemByIDLocked(ctx, opSeq, walSeq, op, notifications); err != nil {
			if isLogicalRejectErr(err) {
				out.err = err
				if opIdx < len(out.opErrs) {
					out.opErrs[opIdx] = err
				}
				return nil
			}
			return err
		}
		p.noteHotUncheckpointedLocked(walSeq)
		return nil

	case OpReleaseSingleton:
		p.applyReleaseSingletonLocked(op, out)
		p.noteHotUncheckpointedLocked(walSeq)
		return nil

	case OpReplicaDigest:
		p.applyReplicaDigestLocked(opSeq, op)
		return nil

	default:
		return fmt.Errorf("%w: unsupported op kind %d", ErrCorruptOp, op.Kind)
	}
}

func (p *Partition) getOrCreatePointerLocked(st *partitionStripe, ptr queue.PointerKey, fifo bool) (desc.QueueHandle, *desc.Descriptor, bool, bool, error) {
	nowSec := msToSec(p.lastAppliedNowMS)
	expSec := fifoExpireSec(p.lastAppliedNowMS, 0, 0)
	if fifo {
		p.tracker.markFIFO(ptr, expSec)
	} else if p.tracker.isFIFOAt(ptr, nowSec) {
		p.tracker.touchFIFOIfMarked(ptr, expSec)
		fifo = true
	}
	if h, d, ok := st.store.LookupByPointer(ptr); ok {
		newlySeq := false
		if fifo && !d.HasFlag(desc.FlagSequential) {
			_ = st.store.SetFlag(h, desc.FlagSequential)
			newlySeq = true
		} else if d.HasFlag(desc.FlagSequential) {
			p.tracker.markFIFO(ptr, expSec)
		}
		return h, d, false, newlySeq, nil
	}
	if !fifo {
		p.tracker.deleteExpiredFIFO(ptr, nowSec)
	}
	qid := p.qidSeq.Next(ptr.StripeIndex())
	h, d, err := st.store.Create(ptr, qid)
	if err != nil {
		return desc.InvalidHandle, nil, false, false, err
	}
	if fifo {
		_ = st.store.SetFlag(h, desc.FlagSequential)
	}
	p.addLiveQIDLocked(st, qid)
	// WAL replay can lease an item before its pointer exists.  the new pointer
	// must count that lease, or it is released while an item is still leased.
	if n := p.inProg.CountByPointer(ptr); n > 0 {
		_, _ = st.store.AddInProg(h, uint32(n))
	}
	st.store.TouchLRU(h)
	return h, d, true, fifo, nil
}

func (p *Partition) applyEnqueuePriorityHintLocked(op *WALOp, notifications *[]readyNotification) {
	if op.PriorityHint == 0 {
		return
	}
	lvl := op.PriorityScopeLevel
	if lvl == 0 {
		lvl = 4
	}
	var (
		sid         [16]byte
		ptrForNotif queue.PointerKey
		changed     bool
	)
	if lvl == 5 {
		ptrForNotif = op.Pointer
		changed = p.tracker.setScopePriority(5, [16]byte{}, op.Pointer, op.PriorityHint, op.PriorityVersion, false)
	} else {
		switch lvl {
		case 1:
			sid = op.Pointer.Scope.L1
		case 2:
			sid = op.Pointer.Scope.L2
		case 3:
			sid = op.Pointer.Scope.L3
		default:
			lvl = 4
			sid = op.Pointer.Scope.L4
		}
		changed = p.tracker.setScopePriority(lvl, sid, queue.PointerKey{}, op.PriorityHint, op.PriorityVersion, false)
	}
	if changed && p.sink != nil && notifications != nil {
		*notifications = append(*notifications, readyNotification{
			kind:       notifyScopePriorityChanged,
			scopeLevel: lvl,
			scopeID:    sid,
			ptr:        ptrForNotif,
		})
	}
}

func (p *Partition) applyEnqueueOneLocked(
	ctx context.Context,
	opSeq partition.PartitionSeq,
	walSeq uint64,
	op *WALOp,
	notifications *[]readyNotification,
) (EnqueueResp, error) {
	resp, _, _, err := p.applyEnqueueOneInternalLocked(ctx, opSeq, walSeq, op, notifications)
	return resp, err
}

type enqueueMaterialization struct {
	newlyMaterialized bool
}

func (p *Partition) applyEnqueueOneInternalLocked(
	ctx context.Context,
	opSeq partition.PartitionSeq,
	walSeq uint64,
	op *WALOp,
	notifications *[]readyNotification,
) (EnqueueResp, enqueueRunUndo, enqueueMaterialization, error) {
	if queue.IsFinalizeItemID(op.ItemID) || queue.IsFinalizePointer(op.Pointer) {
		return EnqueueResp{ItemKey: op.ItemKey}, enqueueRunUndo{}, enqueueMaterialization{}, queue.ErrInvalidArg
	}
	enqSeq := op.EnqueueSeq
	if enqSeq == 0 {
		enqSeq = uint64(opSeq)
	}
	// Live duplicate checks take precedence over ErrCanceled.
	if existing, inIP := p.inProg.Get(op.ItemKey); inIP {
		return EnqueueResp{ItemKey: op.ItemKey, ExistingGroupID: existing.GroupID}, enqueueRunUndo{}, enqueueMaterialization{}, queue.ErrDuplicateItem
	}
	// Deduplicate retried cold enqueues via the lock-free coldItemBloom.
	if dup, existingGID, err := p.checkColdDuplicateCommitLocked(ctx, op.Pointer, op.ItemKey, op.GroupID, enqSeq); err != nil {
		return EnqueueResp{ItemKey: op.ItemKey}, enqueueRunUndo{}, enqueueMaterialization{}, err
	} else if dup {
		return EnqueueResp{ItemKey: op.ItemKey, ExistingGroupID: existingGID}, enqueueRunUndo{}, enqueueMaterialization{}, queue.ErrDuplicateItem
	}

	flags := op.Flags
	if op.FinalizeOnEmpty {
		flags |= queue.ItemFlagFinalizeOnEmpty
	}

	encoded := encodeItemBody(itemBody{
		Flags:               flags,
		Attempt:             op.Attempt,
		ScavengeCount:       op.ScavengeCount,
		ProvisionalExpiries: op.ProvisionalExpiries,
		GroupID:             op.GroupID,
		ItemID:              op.ItemID,
		ConstraintKeys:      op.ConstraintKeys,
		Payload:             op.Payload,
	})

	isFarFuture := op.AtMS > op.NowMS && uint64(op.AtMS)-uint64(op.NowMS) > uint64(p.cfg.DirectColdLeadMS)
	oversizedForArena := len(encoded) > queue.MaxItemPayloadBytes
	nowSec := msToSec(op.NowMS)
	p.seen.Prune(nowSec)

	st := &p.stripes[op.Pointer.StripeIndex()]
	// A9 parity: if a non-sequential enqueue arrives after FIFO TTL expiry on
	// a replica that still retains a lazy-canceled cold descriptor (e.g., a
	// Follower after CancelGroup/BulkCancel while Primary already released the
	// hot descriptor), reconcile off st.mu so a zombie descriptor cannot keep
	// FlagSequential alive past FIFO expiry.
	if !isSequentialEnqueueOp(op) && p.cold != nil && p.tracker.hasAnyCancels() {
		var zombieQID uint64
		appliedNowSec := msToSec(p.lastAppliedNowMS)
		st.mu.Lock()
		if _, d, exists := st.store.LookupByPointer(op.Pointer); exists &&
			d.HasFlag(desc.FlagSequential) &&
			d.HotLen() == 0 &&
			d.InProgCount() == 0 &&
			d.ColdCount() > 0 &&
			!p.tracker.isFIFOAt(op.Pointer, appliedNowSec) {
			zombieQID = d.QueueID()
		}
		st.mu.Unlock()
		if zombieQID != 0 {
			var unclaimedBuf, metaFilteredBuf []coldstore.ColdItem
			p.reconcileOneColdCancelQIDLocked(
				ctx,
				packQID(int(op.Pointer.StripeIndex()), zombieQID),
				true,
				walSeq,
				notifications,
				&unclaimedBuf,
				&metaFilteredBuf,
			)
		}
	}
	if packed, hasHint := p.itemPtrHint.Get(op.ItemKey); hasHint {
		hintStripeIdx, hintQID := unpackQID(packed)
		if hintStripeIdx != int(op.Pointer.StripeIndex()) {
			hst := &p.stripes[hintStripeIdx]
			hst.mu.Lock()
			if hExist, _, exists := hst.store.LookupByID(hintQID); exists {
				if hi, dup, _ := hst.store.GetByID(hExist, op.ItemKey); dup {
					hst.mu.Unlock()
					return EnqueueResp{ItemKey: op.ItemKey, ExistingGroupID: hi.GroupID}, enqueueRunUndo{}, enqueueMaterialization{}, queue.ErrDuplicateItem
				}
			}
			hst.mu.Unlock()
		}
	}
	st.mu.Lock()
	if hExist, _, exists := st.store.LookupByPointer(op.Pointer); exists {
		if hi, dup, _ := st.store.GetByID(hExist, op.ItemKey); dup {
			st.mu.Unlock()
			return EnqueueResp{ItemKey: op.ItemKey, ExistingGroupID: hi.GroupID}, enqueueRunUndo{}, enqueueMaterialization{}, queue.ErrDuplicateItem
		}
	}
	if packed, hasHint := p.itemPtrHint.Get(op.ItemKey); hasHint {
		hintStripeIdx, hintQID := unpackQID(packed)
		if hintStripeIdx == int(op.Pointer.StripeIndex()) {
			if hExist, _, exists := st.store.LookupByID(hintQID); exists {
				if hi, dup, _ := st.store.GetByID(hExist, op.ItemKey); dup {
					st.mu.Unlock()
					return EnqueueResp{ItemKey: op.ItemKey, ExistingGroupID: hi.GroupID}, enqueueRunUndo{}, enqueueMaterialization{}, queue.ErrDuplicateItem
				}
			}
		}
	}
	if p.seen.Contains(op.ItemKey, nowSec) {
		st.mu.Unlock()
		return EnqueueResp{ItemKey: op.ItemKey}, enqueueRunUndo{}, enqueueMaterialization{}, queue.ErrIdempotentDuplicate
	}
	if p.tracker.isItemCanceledAt(op.ItemKey, enqSeq) || p.tracker.isGroupCanceledAt(op.GroupID, enqSeq) || p.tracker.isPointerCanceledAt(op.Pointer, enqSeq) {
		st.mu.Unlock()
		return EnqueueResp{ItemKey: op.ItemKey}, enqueueRunUndo{}, enqueueMaterialization{}, queue.ErrCanceled
	}
	if op.HasSingletonKey {
		lk := singletonLockKey{ScopeL4: op.Pointer.Scope.L4, KeyHash: op.SingletonKeyHash}
		if err := p.runs.CheckCanAcquire(lk, op.GroupID); err != nil {
			st.mu.Unlock()
			return EnqueueResp{ItemKey: op.ItemKey}, enqueueRunUndo{}, enqueueMaterialization{}, err
		}
	}
	h, d, created, _, err := p.getOrCreatePointerLocked(st, op.Pointer, isSequentialEnqueueOp(op))
	if err != nil {
		st.mu.Unlock()
		return EnqueueResp{ItemKey: op.ItemKey}, enqueueRunUndo{}, enqueueMaterialization{}, err
	}
	if d.HasFlag(desc.FlagSequential) {
		p.tracker.touchFIFOIfMarked(op.Pointer, fifoExpireSec(op.NowMS, op.AtMS, 0))
	}
	qid := d.QueueID()

	routeCold := isFarFuture || oversizedForArena
	var spillTail desc.HotItem
	var spillTailRaw []byte
	hasSpillTail := false
	spillTracked := false
	defer func() {
		if spillTracked {
			p.clearTransitioningKey(spillTail.ItemKey)
		}
	}()

	if !routeCold && int(d.HotLen()) >= p.cfg.HotHeadMaxItems {
		if maxHot, ok, _ := st.store.PeekMax(h); ok && op.AtMS >= maxHot.AtMS {
			routeCold = true
		} else {
			p.beginTierTransitionLocked()
			popped, _ := p.popEvictableTailLocked(st, h, 1, math.MaxUint64, 0, queue.ItemKey{}, false, nil)
			if len(popped) == 1 {
				if raw, ok := p.arena.BytesCopy(ArenaHandle(popped[0].PayloadRef)); ok {
					spillTail = popped[0]
					spillTailRaw = raw
					hasSpillTail = true
					p.addTransitioningKey(spillTail.ItemKey)
					spillTracked = true
				}
			} else {
				routeCold = true
			}
			p.endTierTransitionLocked()
		}
	}

	var hotHandle ArenaHandle
	if !routeCold {
		var allocErr error
		hotHandle, allocErr = p.arena.Alloc(op.Pointer.Scope.L1, encoded)
		if allocErr != nil {
			routeCold = true
			if hasSpillTail {
				_ = p.pushHotLocked(st, h, spillTail)
				hasSpillTail = false
				spillTailRaw = nil
			}
		}
	}

	if !routeCold {
		hi := desc.HotItem{
			AtMS:                op.AtMS,
			EnqueueSeq:          enqSeq,
			LastMutSeq:          uint64(opSeq),
			PayloadRef:          uint64(hotHandle),
			ItemKey:             op.ItemKey,
			GroupID:             op.GroupID,
			Flags:               uint8(flags & 0xFF),
			Attempt:             uint8(min(op.Attempt, math.MaxUint8)),
			ScavengeCount:       uint8(min(op.ScavengeCount, math.MaxUint8)),
			ProvisionalExpiries: uint8(min(op.ProvisionalExpiries, math.MaxUint8)),
		}
		if err := p.pushHotLocked(st, h, hi); err != nil {
			p.arena.Free(hotHandle)
			if hasSpillTail {
				_ = p.pushHotLocked(st, h, spillTail)
			}
			st.mu.Unlock()
			return EnqueueResp{ItemKey: op.ItemKey}, enqueueRunUndo{}, enqueueMaterialization{}, err
		}
		st.store.TouchLRU(h)
		p.itemPtrHint.Set(op.ItemKey, packQID(int(op.Pointer.StripeIndex()), qid))
	}
	st.mu.Unlock()

	if hasSpillTail {
		rollbackHotOnSpillErr := func() {
			st.mu.Lock()
			if h2, _, ok := st.store.LookupByID(qid); ok {
				if !routeCold {
					_, _, _ = p.deleteHotByIDLocked(st, h2, op.ItemKey)
					p.itemPtrHint.Delete(op.ItemKey)
				}
				_ = p.pushHotLocked(st, h2, spillTail)
			}
			st.mu.Unlock()
			if !routeCold && hotHandle != 0 {
				p.arena.Free(hotHandle)
			}
		}
		body, derr := decodeItemBody(spillTailRaw)
		if derr != nil {
			rollbackHotOnSpillErr()
			return EnqueueResp{ItemKey: op.ItemKey}, enqueueRunUndo{}, enqueueMaterialization{}, derr
		}
		if _, serr := p.cold.PutDirectCold(ctx, coldstore.SpillEntry{
			QueueID:    qid,
			AtMS:       spillTail.AtMS,
			ItemKey:    spillTail.ItemKey,
			EnqueueSeq: spillTail.EnqueueSeq,
			MutSeq:     spillTail.LastMutSeq,
			WALSeq:     walSeq,
			Attempt:    uint16(min(body.Attempt, math.MaxUint16)),
			Flags:      body.Flags,
			EncodedLen: uint32(len(spillTailRaw)),
			GroupID:    body.GroupID,
			Payload:    spillTailRaw,
		}); serr != nil {
			rollbackHotOnSpillErr()
			return EnqueueResp{ItemKey: op.ItemKey}, enqueueRunUndo{}, enqueueMaterialization{}, serr
		}
		st.coldRewriteGen.Add(1)
		p.arena.Free(ArenaHandle(spillTail.PayloadRef))
		p.itemPtrHint.Delete(spillTail.ItemKey)
		st.mu.Lock()
		if h2, d2, ok := st.store.LookupByID(qid); ok {
			coldCnt := d2.ColdCount() + 1
			coldMin, coldHeadSeq, hasCold := st.store.ColdMeta(h2)
			coldMin, coldHeadSeq = updateColdMin(coldMin, coldHeadSeq, hasCold, spillTail.AtMS, spillTail.EnqueueSeq)
			_ = p.setColdStateLocked(st, h2, d2, coldCnt, coldMin, coldHeadSeq)
		}
		st.mu.Unlock()
		if spillTracked {
			p.clearTransitioningKey(spillTail.ItemKey)
			spillTracked = false
		}
	}

	if routeCold {
		if _, err := p.cold.PutDirectCold(ctx, coldstore.SpillEntry{
			QueueID:    qid,
			AtMS:       op.AtMS,
			ItemKey:    op.ItemKey,
			EnqueueSeq: enqSeq,
			MutSeq:     uint64(opSeq),
			WALSeq:     walSeq,
			Attempt:    uint16(min(op.Attempt, math.MaxUint16)),
			Flags:      flags,
			EncodedLen: uint32(len(encoded)),
			GroupID:    op.GroupID,
			Payload:    encoded,
		}); err != nil {
			if created {
				st.mu.Lock()
				if h2, d2, ok := st.store.LookupByID(qid); ok {
					p.maybeReleaseEmptyPointerLocked(st, h2, d2)
				}
				st.mu.Unlock()
			}
			return EnqueueResp{ItemKey: op.ItemKey}, enqueueRunUndo{}, enqueueMaterialization{}, err
		}
		st.coldRewriteGen.Add(1)
		st.mu.Lock()
		if h2, d2, ok := st.store.LookupByID(qid); ok {
			coldCnt := d2.ColdCount() + 1
			coldMin, coldHeadSeq, hasCold := st.store.ColdMeta(h2)
			coldMin, coldHeadSeq = updateColdMin(coldMin, coldHeadSeq, hasCold, op.AtMS, enqSeq)
			_ = p.setColdStateLocked(st, h2, d2, coldCnt, coldMin, coldHeadSeq)
		}
		st.mu.Unlock()
	}

	p.applyEnqueuePriorityHintLocked(op, notifications)

	undo := p.runs.OnEnqueue(
		singletonLockKey{ScopeL4: op.Pointer.Scope.L4, KeyHash: op.SingletonKeyHash},
		op.HasSingletonKey,
		op.TrackSingleton,
		op.GroupID,
		op.ItemKey,
		op.Pointer.Scope,
		op.Pointer.PointerHash(),
	)

	st.mu.Lock()
	if h2, d2, ok := st.store.LookupByID(qid); ok {
		p.recordPointerReadyNotificationLocked(st, h2, d2, op.Pointer, notifications)
	}
	st.mu.Unlock()

	p.tracker.addGroupItem(packQID(int(op.Pointer.StripeIndex()), qid), op.Pointer.Scope.L4, op.GroupID)

	// Pin hot WAL reclaim floor on every enqueue including direct-to-cold appends
	// so WAL never truncates ahead of checkpoint.bin descriptor ColdCount/metadata.
	p.noteHotUncheckpointedLocked(walSeq)

	return EnqueueResp{
		Seq:        opSeq,
		ItemKey:    op.ItemKey,
		DirectCold: routeCold,
	}, undo, enqueueMaterialization{newlyMaterialized: true}, nil
}

func (p *Partition) applyClaimLocked(
	ctx context.Context,
	epoch partition.OwnershipEpoch,
	opSeq partition.PartitionSeq,
	op *WALOp,
	notifications *[]readyNotification,
) (queue.LogicalLeaseToken, error) {
	if p.inProg.Contains(op.ItemKey) {
		return queue.LogicalLeaseToken{}, queue.ErrItemLeased
	}
	isFin := isFinalizeItem(op.Flags, op.Pointer, op.GroupID, op.ItemKey)
	if !isFin && (p.tracker.isCanceledAtOp(op.ItemKey, op.GroupID, op.Pointer.Scope.L4, op.EnqueueSeq, uint64(opSeq)) ||
		p.tracker.isPointerCanceledAtOp(op.Pointer, op.EnqueueSeq, uint64(opSeq))) {
		return queue.LogicalLeaseToken{}, queue.ErrCanceled
	}
	if !isFin && op.EnqueueSeq > 0 && p.tracker.isItemRemovedAt(op.ItemKey, op.EnqueueSeq, uint64(opSeq), msToSec(p.lastAppliedNowMS)) {
		return queue.LogicalLeaseToken{}, queue.ErrNotFound
	}

	localTok, err := queue.FormatLocalReplicatedToken(opSeq)
	if err != nil {
		return queue.LogicalLeaseToken{}, err
	}
	tokEpoch := epoch
	if op.TokenEpoch.Valid() {
		tokEpoch = op.TokenEpoch
	}
	tok := queue.LogicalLeaseToken{
		PartitionID:    p.partID,
		OwnershipEpoch: tokEpoch,
		Token:          localTok,
	}

	var provTok uint64
	if op.Kind == OpConfirmLease && op.HasToken {
		provTok = op.Token.Token
	}

	var qid uint64
	var hotHandle ArenaHandle
	isCold := false
	encodedLen := uint32(0)

	st := &p.stripes[op.Pointer.StripeIndex()]
	if err := func() error {
		p.beginTierTransitionLocked()
		defer p.endTierTransitionLocked()
		st.mu.Lock()
		defer st.mu.Unlock()
		h, d, found := st.store.LookupByPointer(op.Pointer)
		if !found {
			return queue.ErrNotFound
		}
		// Deterministic park-expiry clearance across all replicas for new claims.
		// ConfirmLease confirms an already-reserved provisional claim and must not
		// fail on or unpark a subsequently parked pointer.
		if op.Kind != OpConfirmLease && d.HasFlag(desc.FlagParked) {
			ps, hasPark := st.store.GetParkSide(h)
			assertInvariant(hasPark, "parked descriptor missing ParkSide in applyClaimLocked")
			if !hasPark || op.NowMS < ps.WakeAtMS {
				return queue.ErrNotFound
			}
			p.clearParkedLocked(st, h, d)
		}
		// Deterministic sequential invariant enforcement across all replicas.
		if d.HasFlag(desc.FlagSequential) && d.InProgCount() > 0 {
			return queue.ErrItemLeased
		}

		qid = d.QueueID()

		if hi, inHot, _ := p.deleteHotByIDLocked(st, h, op.ItemKey); inHot {
			hotHandle = ArenaHandle(hi.PayloadRef)
			encodedLen = uint32(p.arena.Len(hotHandle))
			p.itemPtrHint.Delete(op.ItemKey)
		} else {
			// Cold item: metadata-only claim on both Primary and Follower.
			// Fail closed if ColdCount == 0 so a raced ConfirmLease/Claim for a
			// missing item never creates a phantom lease.
			if d.ColdCount() == 0 {
				if _, removedProv := p.prov.Delete(op.ItemKey); removedProv && d.ProvisionalCount() > 0 {
					_, _ = st.store.SubProvisional(h, 1)
				}
				return queue.ErrNotFound
			}
			isCold = true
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
		}

		_, _ = st.store.AddInProg(h, 1)

		// Publish into inProg BEFORE deleting any primary-local provisional
		// reservation while holding st.mu (QueueStripe -> QueueInProg -> QueueProv)
		// so a concurrent volatile ClaimBatch never observes a cold item absent
		// from both prov and inProg.
		p.inProg.Put(InProgEntry{
			QueueID:             qid,
			Pointer:             op.Pointer,
			ItemKey:             op.ItemKey,
			EnqueueSeq:          op.EnqueueSeq,
			LastMutSeq:          uint64(opSeq),
			GroupID:             op.GroupID,
			AtMS:                op.AtMS,
			Flags:               op.Flags,
			Attempt:             op.Attempt,
			ScavengeCount:       op.ScavengeCount,
			ProvisionalExpiries: op.ProvisionalExpiries,
			EncodedLen:          encodedLen,
			Token:               tok,
			ProvToken:           provTok,
			ClaimedAtMS:         op.NowMS,
			LeaseExpiresAtMS:    op.LeaseExpiresAtMS,
			ClientID:            op.ClientID,
			HotHandle:           hotHandle,
			IsCold:              isCold,
		})
		if _, removedProv := p.prov.Delete(op.ItemKey); removedProv && d.ProvisionalCount() > 0 {
			_, _ = st.store.SubProvisional(h, 1)
		}

		p.recordPointerReadyNotificationLocked(st, h, d, op.Pointer, notifications)
		return nil
	}(); err != nil {
		return queue.LogicalLeaseToken{}, err
	}

	if op.Kind == OpConfirmLease {
		p.telemetry.recordInProgDelta(op.ClientID, +1)
	} else {
		p.telemetry.recordClaim(op.NowMS, op.Pointer, op.AtMS, op.ClientID, false)
	}

	if !isFin && op.Flags&queue.ItemFlagFinalizeOnEmpty != 0 {
		p.runs.OnConfirmFinalizeOnEmpty(op.GroupID, op.Pointer.Scope, op.Pointer.PointerHash(), op.ItemKey)
	}
	return tok, nil
}

// applyConfirmLeaseLocked applies committed OpConfirmLease identically across
// Primary and Follower without branching on volatile p.prov or p.Role().
func (p *Partition) applyConfirmLeaseLocked(
	ctx context.Context,
	epoch partition.OwnershipEpoch,
	opSeq partition.PartitionSeq,
	op *WALOp,
	notifications *[]readyNotification,
) (queue.LogicalLeaseToken, int64, error) {
	if op.HasToken {
		if err := op.Token.ValidateForPartition(p.partID, epoch); err != nil {
			return queue.LogicalLeaseToken{}, 0, err
		}
		// Idempotent confirm retry when already transitioned to replicated inProg.
		if cur, inIP := p.inProg.Get(op.ItemKey); inIP {
			if cur.Token.Token == op.Token.Token || (cur.ProvToken != 0 && cur.ProvToken == op.Token.Token) {
				if !isFinalizeItem(cur.Flags, cur.Pointer, cur.GroupID, cur.ItemKey) &&
					(p.tracker.isCanceledAtOp(cur.ItemKey, cur.GroupID, cur.Pointer.Scope.L4, cur.EnqueueSeq, uint64(opSeq)) ||
						p.tracker.isPointerCanceledAtOp(cur.Pointer, cur.EnqueueSeq, uint64(opSeq))) {
					return queue.LogicalLeaseToken{}, 0, queue.ErrCanceled
				}
				return cur.Token, cur.LeaseExpiresAtMS, nil
			}
			return queue.LogicalLeaseToken{}, 0, queue.ErrInvalidLease
		}
	}
	tok, err := p.applyClaimLocked(ctx, epoch, opSeq, op, notifications)
	if err != nil {
		return queue.LogicalLeaseToken{}, 0, err
	}
	return tok, op.LeaseExpiresAtMS, nil
}

func (p *Partition) applyExtendLeaseLocked(opSeq partition.PartitionSeq, op *WALOp) error {
	if !op.HasToken {
		return queue.ErrInvalidLease
	}
	if err := op.Token.ValidateForPartition(p.partID, p.ownershipEpoch); err != nil {
		return err
	}
	if _, ok := p.inProg.Extend(op.ItemKey, op.Token, op.LeaseExpiresAtMS, uint64(opSeq)); !ok {
		return queue.ErrInvalidLease
	}
	return nil
}

func (p *Partition) applyRequeueLocked(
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

	targetPtr := cur.Pointer
	isFin := isFinalizeItem(cur.Flags, cur.Pointer, cur.GroupID, cur.ItemKey)

	droppedByCancel := !isFin && (p.tracker.isCanceledAtOp(cur.ItemKey, cur.GroupID, targetPtr.Scope.L4, cur.EnqueueSeq, uint64(opSeq)) ||
		p.tracker.isPointerCanceledAtOp(targetPtr, cur.EnqueueSeq, uint64(opSeq)))
	inPlaceCold := cur.IsCold && !op.HasCarriedPayload && !op.ReplacePayload &&
		op.AtMS == cur.AtMS
	coldDeleteBeforeRelease := cur.IsCold && (droppedByCancel || !inPlaceCold)

	if coldDeleteBeforeRelease {
		// Delete/mask the old cold copy while inProg still shields it from
		// concurrent volatile ClaimBatch scans, then bump coldMutateGen.
		if cur.QueueID != 0 {
			if err := p.cold.DeleteItemWithWALSeq(ctx, cur.QueueID, cur.AtMS, cur.ItemKey, cur.EnqueueSeq, walSeq); err != nil {
				return err
			}
		}
		p.stripes[cur.Pointer.StripeIndex()].coldMutateGen.Add(1)
		if !droppedByCancel {
			p.stripes[cur.Pointer.StripeIndex()].coldRewriteGen.Add(1)
		}
	}

	if !droppedByCancel {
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

	// Decrement source pointer's InProgCount.
	srcStripe := &p.stripes[entry.Pointer.StripeIndex()]
	srcStripe.mu.Lock()
	if h, d, found := srcStripe.store.LookupByPointer(entry.Pointer); found {
		if d.InProgCount() > 0 {
			_, _ = srcStripe.store.SubInProg(h, 1)
		}
	}
	srcStripe.mu.Unlock()

	// If the item is canceled while leased, drop it cleanly without leaking
	// its Arena handle.
	if droppedByCancel {
		if entry.HotHandle != 0 {
			p.arena.Free(entry.HotHandle)
		}
		srcStripe.mu.Lock()
		if h, d, found := srcStripe.store.LookupByPointer(entry.Pointer); found {
			p.recordPointerReadyNotificationLocked(srcStripe, h, d, entry.Pointer, notifications)
			p.maybeReleaseEmptyPointerLocked(srcStripe, h, d)
		}
		srcStripe.mu.Unlock()
		p.tracker.removeGroupItem(entry.QueueID, entry.GroupID)
		toFin := p.runs.OnItemRemoved(entry.ItemKey)
		return p.commitFinalizeSpecsLocked(ctx, opSeq, walSeq, op.NowMS, toFin, notifications)
	}

	newFlags := entry.Flags
	if op.HasFlags {
		// Preserve system finalize bits so caller-provided flags cannot strip them.
		sysBits := entry.Flags & (queue.ItemFlagFinalize | queue.ItemFlagFinalizeOnEmpty)
		newFlags = (op.Flags &^ (queue.ItemFlagFinalize | queue.ItemFlagFinalizeOnEmpty)) | sysBits
	}
	newAttempt := entry.Attempt
	if op.HasAttempt {
		newAttempt = op.Attempt
	} else if !op.IsScavenge {
		newAttempt = entry.Attempt + 1
	}
	newScav := entry.ScavengeCount
	if op.IsScavenge {
		newScav = op.ScavengeCount
	}

	// Case 1: Cold item requeued in-place (same pointer, same AtMS, no rewrite).
	// Zero coldstore writes, zero coldlog reads, zero exact-index probes.
	if inPlaceCold {
		dstStripe := &p.stripes[targetPtr.StripeIndex()]
		dstStripe.mu.Lock()
		h, d, _, _, err := p.getOrCreatePointerLocked(dstStripe, targetPtr, false)
		if err != nil {
			dstStripe.mu.Unlock()
			return err
		}
		coldCnt := d.ColdCount() + 1
		coldMin, coldHeadSeq, hasCold := dstStripe.store.ColdMeta(h)
		coldMin, coldHeadSeq = updateColdMin(coldMin, coldHeadSeq, hasCold, op.AtMS, entry.EnqueueSeq)
		_ = p.setColdStateLocked(dstStripe, h, d, coldCnt, coldMin, coldHeadSeq)
		p.recordPointerReadyNotificationLocked(dstStripe, h, d, targetPtr, notifications)
		dstStripe.mu.Unlock()
		return nil
	}

	// Case 2: Cold item rewritten using carried payload from WALOp.
	// The old cold copy was already deleted before releasing inProg above.
	if entry.IsCold {
		_, _, err := p.insertExistingItemLocked(ctx, opSeq, walSeq, targetPtr, entry.ItemKey, entry.GroupID,
			op.AtMS, entry.EnqueueSeq, newFlags, newAttempt, newScav, entry.ProvisionalExpiries,
			itemBody{
				Flags:               newFlags,
				Attempt:             newAttempt,
				ScavengeCount:       newScav,
				ProvisionalExpiries: entry.ProvisionalExpiries,
				GroupID:             entry.GroupID,
				ItemID:              op.ItemID,
				ConstraintKeys:      op.ConstraintKeys,
				Payload:             op.Payload,
			}, op.NowMS, notifications)
		return err
	}

	// Case 3: Hot item requeue. Avoid copying or decoding the existing Arena
	// buffer when reusing entry.HotHandle directly or when WALOp already carries
	// the rewritten body.
	needNewHandle := op.ReplacePayload || op.HasFlags || newAttempt != entry.Attempt || op.IsScavenge || entry.BodyDirty
	var newEncoded []byte
	if needNewHandle {
		if op.HasCarriedPayload {
			newEncoded = encodeItemBody(itemBody{
				Flags:               newFlags,
				Attempt:             newAttempt,
				ScavengeCount:       newScav,
				ProvisionalExpiries: entry.ProvisionalExpiries,
				GroupID:             entry.GroupID,
				ItemID:              op.ItemID,
				ConstraintKeys:      op.ConstraintKeys,
				Payload:             op.Payload,
			})
		} else {
			raw, exists := p.arena.BytesCopy(entry.HotHandle)
			if !exists {
				return queue.ErrNotFound
			}
			body, err := decodeItemBody(raw)
			if err != nil {
				p.arena.Free(entry.HotHandle)
				return err
			}
			if op.ReplacePayload {
				body.Payload = op.Payload
			}
			body.Flags = newFlags
			body.Attempt = newAttempt
			body.ScavengeCount = newScav
			body.ProvisionalExpiries = entry.ProvisionalExpiries
			newEncoded = encodeItemBody(body)
		}
	}

	isFarFuture := op.AtMS > op.NowMS && uint64(op.AtMS)-uint64(op.NowMS) > uint64(p.cfg.DirectColdLeadMS)
	dstStripe := &p.stripes[targetPtr.StripeIndex()]
	dstStripe.mu.Lock()
	h, d, _, _, err := p.getOrCreatePointerLocked(dstStripe, targetPtr, false)
	if err != nil {
		dstStripe.mu.Unlock()
		p.arena.Free(entry.HotHandle)
		return err
	}
	qid := d.QueueID()

	routeCold := isFarFuture || int(d.HotLen()) >= p.cfg.HotHeadMaxItems || len(newEncoded) > queue.MaxItemPayloadBytes
	finalHandle := entry.HotHandle
	if !routeCold && needNewHandle {
		nh, allocErr := p.arena.Alloc(targetPtr.Scope.L1, newEncoded)
		if allocErr != nil {
			routeCold = true
		} else {
			p.arena.Free(entry.HotHandle)
			finalHandle = nh
		}
	}

	if !routeCold {
		hi := desc.HotItem{
			AtMS:                op.AtMS,
			EnqueueSeq:          entry.EnqueueSeq,
			LastMutSeq:          uint64(opSeq),
			PayloadRef:          uint64(finalHandle),
			ItemKey:             entry.ItemKey,
			GroupID:             entry.GroupID,
			Flags:               uint8(newFlags & 0xFF),
			Attempt:             uint8(min(newAttempt, math.MaxUint8)),
			ScavengeCount:       uint8(min(newScav, math.MaxUint8)),
			ProvisionalExpiries: uint8(min(entry.ProvisionalExpiries, math.MaxUint8)),
		}
		if err := p.pushHotLocked(dstStripe, h, hi); err != nil {
			p.arena.Free(finalHandle)
			dstStripe.mu.Unlock()
			return err
		}
		dstQID := packQID(int(targetPtr.StripeIndex()), qid)
		dstStripe.store.TouchLRU(h)
		p.itemPtrHint.Set(entry.ItemKey, dstQID)
		p.recordPointerReadyNotificationLocked(dstStripe, h, d, targetPtr, notifications)
		dstStripe.mu.Unlock()
		p.tracker.noteScopePointer(dstQID, targetPtr.Scope.L4)
		return nil
	}
	dstStripe.mu.Unlock()

	if !needNewHandle {
		raw, exists := p.arena.BytesCopy(entry.HotHandle)
		if !exists {
			return queue.ErrNotFound
		}
		newEncoded = raw
	}

	if _, err := p.cold.PutDirectCold(ctx, coldstore.SpillEntry{
		QueueID:    qid,
		AtMS:       op.AtMS,
		ItemKey:    entry.ItemKey,
		EnqueueSeq: entry.EnqueueSeq,
		MutSeq:     uint64(opSeq),
		WALSeq:     walSeq,
		Attempt:    uint16(min(newAttempt, math.MaxUint16)),
		Flags:      newFlags,
		EncodedLen: uint32(len(newEncoded)),
		GroupID:    entry.GroupID,
		Payload:    newEncoded,
	}); err != nil {
		p.arena.Free(entry.HotHandle)
		return err
	}
	p.arena.Free(entry.HotHandle)
	dstStripe.coldRewriteGen.Add(1)

	dstQID := packQID(int(targetPtr.StripeIndex()), qid)
	dstStripe.mu.Lock()
	if h2, d2, ok := dstStripe.store.LookupByID(qid); ok {
		coldCnt := d2.ColdCount() + 1
		coldMin, coldHeadSeq, hasCold := dstStripe.store.ColdMeta(h2)
		coldMin, coldHeadSeq = updateColdMin(coldMin, coldHeadSeq, hasCold, op.AtMS, entry.EnqueueSeq)
		_ = p.setColdStateLocked(dstStripe, h2, d2, coldCnt, coldMin, coldHeadSeq)
		p.recordPointerReadyNotificationLocked(dstStripe, h2, d2, targetPtr, notifications)
	}
	dstStripe.mu.Unlock()
	p.tracker.noteScopePointer(dstQID, targetPtr.Scope.L4)
	return nil
}

func (p *Partition) applyAckLeaseLocked(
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
	if cur.IsCold {
		if cur.QueueID != 0 {
			if err := p.cold.DeleteItemWithWALSeq(ctx, cur.QueueID, cur.AtMS, cur.ItemKey, cur.EnqueueSeq, walSeq); err != nil {
				return err
			}
		}
		p.stripes[cur.Pointer.StripeIndex()].coldMutateGen.Add(1)
	}
	var (
		entry InProgEntry
		isFin bool
	)
	if !func() bool {
		p.beginTierTransitionLocked()
		defer p.endTierTransitionLocked()
		var ok bool
		entry, ok = p.inProg.RemoveIfToken(op.ItemKey, op.Token)
		if !ok {
			return false
		}
		p.telemetry.recordInProgDelta(entry.ClientID, -1)
		p.finishRemovedLeaseMemoryLocked(entry, uint64(opSeq), true, op.NowMS, notifications)
		isFin = isFinalizeItem(entry.Flags, entry.Pointer, entry.GroupID, entry.ItemKey)
		if !isFin {
			nowSec := msToSec(op.NowMS)
			if expSec, ok := seenExpirySec(op.NowMS, op.IdempotencyTTLMS); ok {
				p.seen.Add(entry.ItemKey, expSec, nowSec)
			} else {
				p.seen.Prune(nowSec)
			}
		}
		return true
	}() {
		return queue.ErrInvalidLease
	}

	if isFin {
		_, reEnq := p.runs.OnFinalizeAcked(entry.GroupID)
		if reEnq != nil {
			return p.insertFinalizeItemLocked(ctx, opSeq, walSeq, op.NowMS, *reEnq, notifications)
		}
		return nil
	}

	toFin := p.runs.OnItemRemoved(entry.ItemKey)
	return p.commitFinalizeSpecsLocked(ctx, opSeq, walSeq, op.NowMS, toFin, notifications)
}

func (p *Partition) finishRemovedLeaseLocked(
	ctx context.Context,
	opSeq partition.PartitionSeq,
	walSeq uint64,
	entry InProgEntry,
	notifications *[]readyNotification,
) error {
	return p.finishRemovedLeaseWithOptsLocked(ctx, opSeq, walSeq, entry, false, 0, notifications)
}

func (p *Partition) finishRemovedLeaseWithOptsLocked(
	ctx context.Context,
	opSeq partition.PartitionSeq,
	walSeq uint64,
	entry InProgEntry,
	isAck bool,
	nowMS int64,
	notifications *[]readyNotification,
) error {
	if entry.IsCold {
		if entry.QueueID != 0 {
			if err := p.cold.DeleteItemWithWALSeq(ctx, entry.QueueID, entry.AtMS, entry.ItemKey, entry.EnqueueSeq, walSeq); err != nil {
				return err
			}
		}
		p.stripes[entry.Pointer.StripeIndex()].coldMutateGen.Add(1)
	}
	p.finishRemovedLeaseMemoryLocked(entry, uint64(opSeq), isAck, nowMS, notifications)
	return nil
}

func (p *Partition) finishRemovedLeaseMemoryLocked(entry InProgEntry, removeSeq uint64, isAck bool, nowMS int64, notifications *[]readyNotification) {
	if entry.HotHandle != 0 {
		p.arena.Free(entry.HotHandle)
	}
	st := &p.stripes[entry.Pointer.StripeIndex()]
	st.mu.Lock()
	if h, d, found := st.store.LookupByPointer(entry.Pointer); found {
		if d.InProgCount() > 0 {
			_, _ = st.store.SubInProg(h, 1)
		}
		clearedPark := false
		if isAck {
			recordPointerAckTelemetryLocked(st, h, nowMS, maxInt64(0, nowMS-entry.ClaimedAtMS))
			if d.HasFlag(desc.FlagParked) {
				// QueueSemantics.tla:847 intentionally clears FlagParked on
				// successful ACK; compute 3-way readiness afterward so FIFO
				// blocking, AwaitingConfirm, pauses, and empty release stay exact.
				p.clearParkedLocked(st, h, d)
				clearedPark = true
			}
		}
		if clearedPark {
			p.recordUnparkedReadyNotificationLocked(st, h, d, entry.Pointer, notifications)
		} else {
			p.recordPointerReadyNotificationLocked(st, h, d, entry.Pointer, notifications)
		}
		p.maybeReleaseEmptyPointerLocked(st, h, d)
	}
	st.mu.Unlock()
	p.tracker.removeGroupItem(entry.QueueID, entry.GroupID)
	// Record entry.EnqueueSeq (not opSeq) as the in-memory item watermark for
	// non-finalize items so raced OpConfirmLease / OpMutateItemByID / OpCancelItem
	// for an already-acked/deleted hot or cold item fail closed without touching
	// sibling ColdCount or creating phantom leases, while never shadowing a newer
	// re-enqueue (including same-opSeq CommitLease follow-ups).
	if entry.EnqueueSeq > 0 && !isFinalizeItem(entry.Flags, entry.Pointer, entry.GroupID, entry.ItemKey) {
		p.tracker.addRemovedItem(entry.ItemKey, entry.EnqueueSeq, removeSeq, msToSec(p.lastAppliedNowMS))
	}
}

func (p *Partition) applyCommitLeaseLocked(
	ctx context.Context,
	opSeq partition.PartitionSeq,
	walSeq uint64,
	op *WALOp,
	notifications *[]readyNotification,
) ([]EnqueueResp, error) {
	if !op.HasToken {
		return nil, queue.ErrInvalidLease
	}
	if err := op.Token.ValidateForPartition(p.partID, p.ownershipEpoch); err != nil {
		return nil, err
	}
	cur, ok := p.inProg.Validate(op.ItemKey, op.Token)
	if !ok {
		return nil, queue.ErrInvalidLease
	}

	// Validate all follow-up items before mutating any state (duplicates take
	// precedence over ErrCanceled).
	nowSec := msToSec(op.NowMS)
	p.seen.Prune(nowSec)
	seen := make(map[queue.ItemKey]struct{}, len(op.Items))
	for i := range op.Items {
		ch := &op.Items[i]
		if queue.IsFinalizeItemID(ch.ItemID) || queue.IsFinalizePointer(ch.Pointer) {
			return nil, queue.ErrInvalidArg
		}
		if ch.ItemKey == op.ItemKey {
			return nil, queue.ErrDuplicateItem
		}
		if _, dup := seen[ch.ItemKey]; dup {
			return nil, queue.ErrDuplicateItem
		}
		seen[ch.ItemKey] = struct{}{}
		if p.inProg.Contains(ch.ItemKey) {
			return nil, queue.ErrDuplicateItem
		}
		if dup, _ := p.checkHotDuplicateAcrossPartition(ch.Pointer, ch.ItemKey); dup {
			return nil, queue.ErrDuplicateItem
		}
		chEnqSeq := ch.EnqueueSeq
		if chEnqSeq == 0 {
			chEnqSeq = uint64(opSeq)
		}
		if dup, _, cerr := p.checkColdDuplicateCommitLocked(ctx, ch.Pointer, ch.ItemKey, ch.GroupID, chEnqSeq); cerr != nil {
			return nil, cerr
		} else if dup {
			return nil, queue.ErrDuplicateItem
		}
		if p.seen.Contains(ch.ItemKey, nowSec) {
			return nil, queue.ErrIdempotentDuplicate
		}
		if p.tracker.isGroupCanceledAt(ch.GroupID, chEnqSeq) || p.tracker.isPointerCanceledAt(ch.Pointer, chEnqSeq) {
			return nil, queue.ErrCanceled
		}
	}
	if err := p.runs.ValidateCommitLease(op.ItemKey, cur.GroupID, op.Items); err != nil {
		return nil, err
	}

	if cur.IsCold {
		if cur.QueueID != 0 {
			if err := p.cold.DeleteItemWithWALSeq(ctx, cur.QueueID, cur.AtMS, cur.ItemKey, cur.EnqueueSeq, walSeq); err != nil {
				return nil, err
			}
		}
		p.stripes[cur.Pointer.StripeIndex()].coldMutateGen.Add(1)
	}
	var (
		entry InProgEntry
		isFin bool
	)
	if !func() bool {
		p.beginTierTransitionLocked()
		defer p.endTierTransitionLocked()
		var ok bool
		entry, ok = p.inProg.RemoveIfToken(op.ItemKey, op.Token)
		if !ok {
			return false
		}
		p.telemetry.recordInProgDelta(entry.ClientID, -1)
		p.finishRemovedLeaseMemoryLocked(entry, uint64(opSeq), true, op.NowMS, notifications)
		isFin = isFinalizeItem(entry.Flags, entry.Pointer, entry.GroupID, entry.ItemKey)
		if !isFin {
			if expSec, ok := seenExpirySec(op.NowMS, op.IdempotencyTTLMS); ok {
				p.seen.Add(entry.ItemKey, expSec, nowSec)
			}
		}
		return true
	}() {
		return nil, queue.ErrInvalidLease
	}

	keepsAlive := !isFin && p.runs.CommitLeaseKeepsRunAlive(entry.ItemKey, op.Items)
	var toFin []finalizeSpec
	if !isFin && !keepsAlive {
		// Release acked item (and its singleton lock if it was the last item)
		// before enqueueing successors so a successor with a new GroupID can
		// atomically acquire the lock.
		toFin = p.runs.OnItemRemoved(entry.ItemKey)
	}

	resps := make([]EnqueueResp, 0, len(op.Items))
	for i := range op.Items {
		resp, err := p.applyEnqueueOneLocked(ctx, opSeq, walSeq, &op.Items[i], notifications)
		if err != nil {
			return nil, err
		}
		resps = append(resps, resp)
	}

	if isFin {
		_, reEnq := p.runs.OnFinalizeAcked(entry.GroupID)
		if reEnq != nil {
			if err := p.insertFinalizeItemLocked(ctx, opSeq, walSeq, op.NowMS, *reEnq, notifications); err != nil {
				return nil, err
			}
		}
		return resps, nil
	}

	if keepsAlive {
		toFin = p.runs.OnItemRemoved(entry.ItemKey)
	}
	if err := p.commitFinalizeSpecsLocked(ctx, opSeq, walSeq, op.NowMS, toFin, notifications); err != nil {
		return nil, err
	}
	return resps, nil
}

func (p *Partition) applyCancelItemLocked(
	ctx context.Context,
	opSeq partition.PartitionSeq,
	walSeq uint64,
	op *WALOp,
	notifications *[]readyNotification,
) error {
	if isFinalizeItem(op.Flags, op.Pointer, op.GroupID, op.ItemKey) {
		return nil
	}
	if entry, inIP := p.inProg.Get(op.ItemKey); inIP && isFinalizeItem(entry.Flags, entry.Pointer, entry.GroupID, entry.ItemKey) {
		return nil
	}
	if p.runs.IsFinalizeKey(op.ItemKey) {
		return nil
	}

	alreadyCanceled := false
	if op.EnqueueSeq > 0 {
		prev := uint64(opSeq) - 1
		alreadyCanceled = p.tracker.isPointerCanceledAtOp(op.Pointer, op.EnqueueSeq, prev) ||
			p.tracker.isCanceledAtOp(op.ItemKey, op.GroupID, op.Pointer.Scope.L4, op.EnqueueSeq, prev) ||
			p.tracker.isItemRemovedAt(op.ItemKey, op.EnqueueSeq, uint64(opSeq), msToSec(p.lastAppliedNowMS))
	}

	p.tracker.addItemCancel(op.ItemKey, uint64(opSeq))

	if pe, removedProv := p.prov.Delete(op.ItemKey); removedProv {
		st := &p.stripes[pe.Pointer.StripeIndex()]
		st.mu.Lock()
		if h, d, ok := st.store.LookupByPointer(pe.Pointer); ok && d.ProvisionalCount() > 0 {
			_, _ = st.store.SubProvisional(h, 1)
		}
		st.mu.Unlock()
	}

	if cur, inIP := p.inProg.Get(op.ItemKey); inIP {
		if cur.IsCold {
			if cur.QueueID != 0 {
				if err := p.cold.DeleteItemWithWALSeq(ctx, cur.QueueID, cur.AtMS, cur.ItemKey, cur.EnqueueSeq, walSeq); err != nil {
					return err
				}
			}
			p.stripes[cur.Pointer.StripeIndex()].coldMutateGen.Add(1)
		}
		if entry, removed := p.inProg.Remove(op.ItemKey); removed {
			p.telemetry.recordInProgDelta(entry.ClientID, -1)
			p.noteHotUncheckpointedLocked(walSeq)
			p.finishRemovedLeaseMemoryLocked(entry, uint64(opSeq), false, 0, notifications)
			toFin := p.runs.OnItemRemoved(op.ItemKey)
			return p.commitFinalizeSpecsLocked(ctx, opSeq, walSeq, op.NowMS, toFin, notifications)
		}
	}

	// Pointerless CancelItem: check hot itemPtrHint first, then scan stripes
	// for any matching hot item (and free its Arena handle) so items are never
	// orphaned when Pointer is omitted.
	if op.Pointer == (queue.PointerKey{}) {
		removedViaHint := false
		if packed, hasHint := p.itemPtrHint.Get(op.ItemKey); hasHint {
			stripeIdx, qid := unpackQID(packed)
			st := &p.stripes[stripeIdx]
			var freed ArenaHandle
			st.mu.Lock()
			if h, d, ok := st.store.LookupByID(qid); ok {
				hintPtr, okPtr := st.store.PointerKeyFor(d)
				if !okPtr || !queue.IsFinalizePointer(hintPtr) {
					if hi, removedHot, _ := p.deleteHotByIDLocked(st, h, op.ItemKey); removedHot {
						if okPtr && isFinalizeHotItem(hintPtr, hi) {
							_ = p.pushHotLocked(st, h, hi)
						} else {
							freed = ArenaHandle(hi.PayloadRef)
							p.itemPtrHint.Delete(op.ItemKey)
							p.tracker.removeGroupItem(packed, hi.GroupID)
							if okPtr {
								p.recordPointerReadyNotificationLocked(st, h, d, hintPtr, notifications)
							}
							p.maybeReleaseEmptyPointerLocked(st, h, d)
							removedViaHint = true
						}
					}
				}
			}
			st.mu.Unlock()
			if freed != 0 {
				p.arena.Free(freed)
			}
		}
		if !removedViaHint {
			foundScan := false
			for i := range p.stripes {
				st := &p.stripes[i]
				var freed ArenaHandle
				st.mu.Lock()
				for qid := range st.liveQIDs {
					h, d, ok := st.store.LookupByID(qid)
					if !ok {
						continue
					}
					ptr, okPtr := st.store.PointerKeyFor(d)
					if okPtr && queue.IsFinalizePointer(ptr) {
						continue
					}
					if hi, removedHot, _ := p.deleteHotByIDLocked(st, h, op.ItemKey); removedHot {
						if okPtr && isFinalizeHotItem(ptr, hi) {
							_ = p.pushHotLocked(st, h, hi)
							continue
						}
						freed = ArenaHandle(hi.PayloadRef)
						p.itemPtrHint.Delete(op.ItemKey)
						p.tracker.removeGroupItem(packQID(i, qid), hi.GroupID)
						if okPtr {
							p.recordPointerReadyNotificationLocked(st, h, d, ptr, notifications)
						}
						p.maybeReleaseEmptyPointerLocked(st, h, d)
						foundScan = true
						break
					}
				}
				st.mu.Unlock()
				if freed != 0 {
					p.arena.Free(freed)
					break
				}
			}
			if !foundScan && !alreadyCanceled {
				p.tracker.markItemCancelShadowOnly(op.ItemKey, uint64(opSeq))
				if op.GroupID != ([16]byte{}) {
					var qidBuf [8]uint64
					p.tracker.markDirtyColdCancelQIDs(p.tracker.appendQIDsForGroup(qidBuf[:0], op.GroupID))
				}
			}
		}
		p.noteHotUncheckpointedLocked(walSeq)
		toFin := p.runs.OnItemRemoved(op.ItemKey)
		return p.commitFinalizeSpecsLocked(ctx, opSeq, walSeq, op.NowMS, toFin, notifications)
	}

	st := &p.stripes[op.Pointer.StripeIndex()]
	st.mu.Lock()
	h, d, found := st.store.LookupByPointer(op.Pointer)
	if !found {
		st.mu.Unlock()
		// Check hot itemPtrHint in case a pipelined Requeue moved the item
		// onto a different pointer after CancelItem prevalidation.
		removedMovedHot := false
		if packed, hasHint := p.itemPtrHint.Get(op.ItemKey); hasHint {
			stripeIdx, qid := unpackQID(packed)
			hst := &p.stripes[stripeIdx]
			var movedFreed ArenaHandle
			hst.mu.Lock()
			if hh, hd, hok := hst.store.LookupByID(qid); hok {
				hintPtr, okPtr := hst.store.PointerKeyFor(hd)
				if okPtr && hintPtr != op.Pointer && !queue.IsFinalizePointer(hintPtr) {
					if hi, ok, _ := p.deleteHotByIDLocked(hst, hh, op.ItemKey); ok {
						if isFinalizeHotItem(hintPtr, hi) {
							_ = p.pushHotLocked(hst, hh, hi)
						} else {
							movedFreed = ArenaHandle(hi.PayloadRef)
							p.itemPtrHint.Delete(op.ItemKey)
							p.tracker.removeGroupItem(packed, hi.GroupID)
							p.recordPointerReadyNotificationLocked(hst, hh, hd, hintPtr, notifications)
							p.maybeReleaseEmptyPointerLocked(hst, hh, hd)
							removedMovedHot = true
						}
					}
				}
			}
			hst.mu.Unlock()
			if movedFreed != 0 {
				p.arena.Free(movedFreed)
				p.noteHotUncheckpointedLocked(walSeq)
			}
		}
		if !removedMovedHot && !alreadyCanceled {
			p.tracker.markItemCancelShadowOnly(op.ItemKey, uint64(opSeq))
			p.noteHotUncheckpointedLocked(walSeq)
		}
		if p.index == nil {
			p.noteHotUncheckpointedLocked(walSeq)
		}
		wasTracked := p.runs.HasItem(op.ItemKey)
		toFin := p.runs.OnItemRemoved(op.ItemKey)
		if wasTracked || len(toFin) > 0 {
			p.noteHotUncheckpointedLocked(walSeq)
		}
		return p.commitFinalizeSpecsLocked(ctx, opSeq, walSeq, op.NowMS, toFin, notifications)
	}
	qid := d.QueueID()
	packedQID := packQID(int(op.Pointer.StripeIndex()), qid)
	removedHot := false
	deletedCold := false
	hadColdOnPtr := d.ColdCount() > 0
	var freedHandle ArenaHandle
	if hi, ok, _ := p.deleteHotByIDLocked(st, h, op.ItemKey); ok {
		if isFinalizeHotItem(op.Pointer, hi) {
			_ = p.pushHotLocked(st, h, hi)
			st.mu.Unlock()
			return nil
		}
		removedHot = true
		freedHandle = ArenaHandle(hi.PayloadRef)
		p.itemPtrHint.Delete(op.ItemKey)
		p.tracker.removeGroupItem(packedQID, hi.GroupID)
	}
	if !removedHot && !alreadyCanceled && d.ColdCount() > 0 && op.EnqueueSeq > 0 {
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
		if op.GroupID != ([16]byte{}) {
			p.tracker.removeGroupItem(packedQID, op.GroupID)
		}
		deletedCold = true
	}
	p.recordPointerReadyNotificationLocked(st, h, d, op.Pointer, notifications)
	// Deterministic pointer release across all replicas regardless of local
	// checkpoint state so NextQueueID never diverges between Primary and Follower.
	releasedPtr := p.maybeReleaseEmptyPointerLocked(st, h, d)
	st.mu.Unlock()

	if !removedHot && !deletedCold {
		if packed, hasHint := p.itemPtrHint.Get(op.ItemKey); hasHint && packed != packedQID {
			stripeIdx, hQID := unpackQID(packed)
			hst := &p.stripes[stripeIdx]
			var movedFreed ArenaHandle
			hst.mu.Lock()
			if hh, hd, hok := hst.store.LookupByID(hQID); hok {
				hintPtr, okPtr := hst.store.PointerKeyFor(hd)
				if okPtr && hintPtr != op.Pointer && !queue.IsFinalizePointer(hintPtr) {
					if hi, ok, _ := p.deleteHotByIDLocked(hst, hh, op.ItemKey); ok {
						if isFinalizeHotItem(hintPtr, hi) {
							_ = p.pushHotLocked(hst, hh, hi)
						} else {
							movedFreed = ArenaHandle(hi.PayloadRef)
							p.itemPtrHint.Delete(op.ItemKey)
							p.tracker.removeGroupItem(packed, hi.GroupID)
							p.recordPointerReadyNotificationLocked(hst, hh, hd, hintPtr, notifications)
							p.maybeReleaseEmptyPointerLocked(hst, hh, hd)
							removedHot = true
						}
					}
				}
			}
			hst.mu.Unlock()
			if movedFreed != 0 {
				p.arena.Free(movedFreed)
				p.noteHotUncheckpointedLocked(walSeq)
			}
		}
	}

	if freedHandle != 0 {
		p.arena.Free(freedHandle)
		p.noteHotUncheckpointedLocked(walSeq)
	}
	if releasedPtr {
		p.noteHotUncheckpointedLocked(walSeq)
	}
	if !removedHot && !alreadyCanceled && op.EnqueueSeq > 0 {
		if err := p.cold.DeleteItemWithWALSeq(ctx, qid, op.AtMS, op.ItemKey, op.EnqueueSeq, walSeq); err != nil {
			return err
		}
		st.coldMutateGen.Add(1)
		p.noteHotUncheckpointedLocked(walSeq)
	} else if !removedHot {
		if !alreadyCanceled && (hadColdOnPtr || op.EnqueueSeq == 0) {
			p.tracker.markItemCancelShadowOnly(op.ItemKey, uint64(opSeq))
			if hadColdOnPtr && !releasedPtr {
				p.tracker.markDirtyColdCancelQID(packedQID)
			}
			p.noteHotUncheckpointedLocked(walSeq)
		} else {
			p.noteHotUncheckpointedLocked(walSeq)
		}
	}
	wasTracked := p.runs.HasItem(op.ItemKey)
	toFin := p.runs.OnItemRemoved(op.ItemKey)
	if wasTracked || len(toFin) > 0 {
		p.noteHotUncheckpointedLocked(walSeq)
	}
	return p.commitFinalizeSpecsLocked(ctx, opSeq, walSeq, op.NowMS, toFin, notifications)
}

func (p *Partition) applyCancelGroupLocked(
	ctx context.Context,
	opSeq partition.PartitionSeq,
	walSeq uint64,
	op *WALOp,
	notifications *[]readyNotification,
) error {
	p.tracker.addGroupCancel(op.GroupID, uint64(opSeq), walSeq)

	for _, pe := range p.prov.DeleteByGroup(op.GroupID) {
		st := &p.stripes[pe.Pointer.StripeIndex()]
		st.mu.Lock()
		if h, d, ok := st.store.LookupByPointer(pe.Pointer); ok && d.ProvisionalCount() > 0 {
			_, _ = st.store.SubProvisional(h, 1)
		}
		st.mu.Unlock()
	}

	for _, entry := range p.inProg.RemoveByGroup(op.GroupID, uint64(opSeq)) {
		p.telemetry.recordInProgDelta(entry.ClientID, -1)
		if err := p.finishRemovedLeaseLocked(ctx, opSeq, walSeq, entry, notifications); err != nil {
			return err
		}
	}

	var qidBuf [8]uint64
	qids := p.tracker.appendQIDsForGroup(qidBuf[:0], op.GroupID)
	var nonFinBuf [8]uint64
	nonFinQIDs := nonFinBuf[:0]
	var dirtyColdBuf [8]uint64
	dirtyColdQIDs := dirtyColdBuf[:0]
	anyCold := false

	for _, packed := range qids {
		stripeIdx, qid := unpackQID(packed)
		var toFree []ArenaHandle

		st := &p.stripes[stripeIdx]
		st.mu.Lock()
		h, d, found := st.store.LookupByID(qid)
		if found {
			ptr, hasPtr := st.store.PointerKeyFor(d)
			if hasPtr && queue.IsFinalizePointer(ptr) {
				st.mu.Unlock()
				continue
			}
			nonFinQIDs = append(nonFinQIDs, packed)
			if d.HotLen() > 0 {
				var keys []queue.ItemKey
				_ = st.store.ForEachHot(h, func(it desc.HotItem) bool {
					if it.GroupID == op.GroupID && it.EnqueueSeq <= uint64(opSeq) && (!hasPtr || !isFinalizeHotItem(ptr, it)) {
						keys = append(keys, it.ItemKey)
					}
					return true
				})
				for _, k := range keys {
					if hi, ok, _ := p.deleteHotByIDLocked(st, h, k); ok {
						toFree = append(toFree, ArenaHandle(hi.PayloadRef))
						p.itemPtrHint.Delete(k)
					}
				}
			}
			if d.ColdCount() > 0 {
				anyCold = true
				dirtyColdQIDs = append(dirtyColdQIDs, packed)
			}
			if hasPtr {
				p.recordPointerReadyNotificationLocked(st, h, d, ptr, notifications)
			}
			p.maybeReleaseEmptyPointerLocked(st, h, d)
		} else {
			nonFinQIDs = append(nonFinQIDs, packed)
		}
		st.mu.Unlock()

		for _, fh := range toFree {
			p.arena.Free(fh)
		}
	}

	if len(dirtyColdQIDs) > 0 {
		p.tracker.markDirtyColdCancelQIDs(dirtyColdQIDs)
	}
	if op.GroupID != ([16]byte{}) && (anyCold || p.hasAnyColdStoreData()) {
		if err := p.cold.CancelGroup(ctx, 0, op.GroupID, uint64(opSeq)); err != nil {
			return err
		}
	}
	p.tracker.removeGroupQIDs(op.GroupID, nonFinQIDs)
	toFin := p.runs.OnCancelGroup(op.GroupID)
	return p.commitFinalizeSpecsLocked(ctx, opSeq, walSeq, op.NowMS, toFin, notifications)
}

func (p *Partition) applyBulkCancelLocked(
	ctx context.Context,
	opSeq partition.PartitionSeq,
	walSeq uint64,
	op *WALOp,
	notifications *[]readyNotification,
) error {
	p.tracker.addBulkCancel(bulkCancelRule{
		ScopeL4: op.ScopeID,
		StartMS: op.StartMS,
		EndMS:   op.EndMS,
		MaxSeq:  uint64(opSeq),
		WALSeq:  walSeq,
	})

	for _, pe := range p.prov.DeleteByBulkCancel(op.ScopeID, op.StartMS, op.EndMS, uint64(opSeq)) {
		st := &p.stripes[pe.Pointer.StripeIndex()]
		st.mu.Lock()
		if h, d, ok := st.store.LookupByPointer(pe.Pointer); ok && d.ProvisionalCount() > 0 {
			_, _ = st.store.SubProvisional(h, 1)
		}
		st.mu.Unlock()
	}

	for _, entry := range p.inProg.RemoveByBulkCancel(op.ScopeID, op.StartMS, op.EndMS, uint64(opSeq)) {
		p.telemetry.recordInProgDelta(entry.ClientID, -1)
		if err := p.finishRemovedLeaseLocked(ctx, opSeq, walSeq, entry, notifications); err != nil {
			return err
		}
	}

	fullRange := op.StartMS <= 0 && op.EndMS == math.MaxInt64
	var qidBuf [16]uint64
	qids := p.tracker.appendQIDsForScope(qidBuf[:0], op.ScopeID)
	var dirtyColdBuf [16]uint64
	dirtyColdQIDs := dirtyColdBuf[:0]
	for _, packed := range qids {
		stripeIdx, qid := unpackQID(packed)
		var toFree []ArenaHandle
		var coldQID uint64

		st := &p.stripes[stripeIdx]
		st.mu.Lock()
		h, d, found := st.store.LookupByID(qid)
		if found {
			ptr, hasPtr := st.store.PointerKeyFor(d)
			if hasPtr && queue.IsFinalizePointer(ptr) {
				st.mu.Unlock()
				continue
			}
			if d.HotLen() > 0 {
				var keys []queue.ItemKey
				_ = st.store.ForEachHot(h, func(it desc.HotItem) bool {
					if hasPtr && isFinalizeHotItem(ptr, it) {
						return true
					}
					if !fullRange && it.GroupID == ([16]byte{}) {
						return true
					}
					ts := groupTimestampMS(it.GroupID)
					if it.EnqueueSeq <= uint64(opSeq) && ts >= op.StartMS && ts <= op.EndMS {
						keys = append(keys, it.ItemKey)
					}
					return true
				})
				for _, k := range keys {
					if hi, ok, _ := p.deleteHotByIDLocked(st, h, k); ok {
						toFree = append(toFree, ArenaHandle(hi.PayloadRef))
						p.itemPtrHint.Delete(k)
						p.tracker.removeGroupItem(packed, hi.GroupID)
					}
				}
			}
			p.tracker.removeGroupsMatchingBulkCancel(packed, op.StartMS, op.EndMS)
			if d.ColdCount() > 0 {
				if fullRange {
					coldQID = qid
					_ = p.setColdStateLocked(st, h, d, 0, desc.EmptyWatermarkMS, 0)
				} else {
					coldQID = qid
					dirtyColdQIDs = append(dirtyColdQIDs, packed)
				}
			}
			if hasPtr {
				p.recordPointerReadyNotificationLocked(st, h, d, ptr, notifications)
			}
			p.maybeReleaseEmptyPointerLocked(st, h, d)
		}
		st.mu.Unlock()

		for _, fh := range toFree {
			p.arena.Free(fh)
		}
		if coldQID != 0 {
			if fullRange {
				if err := p.cold.BulkCancel(ctx, coldQID, uint64(opSeq)); err != nil {
					return err
				}
			} else {
				if err := p.cold.BulkCancelWindow(ctx, coldQID, op.StartMS, op.EndMS, uint64(opSeq)); err != nil {
					return err
				}
			}
		}
	}
	if len(dirtyColdQIDs) > 0 {
		p.tracker.markDirtyColdCancelQIDs(dirtyColdQIDs)
	}
	toFin := p.runs.OnBulkCancel(op.ScopeID, op.StartMS, op.EndMS)
	return p.commitFinalizeSpecsLocked(ctx, opSeq, walSeq, op.NowMS, toFin, notifications)
}

func (p *Partition) applyParkBucketLocked(op *WALOp, notifications *[]readyNotification) {
	if queue.IsFinalizePointer(op.Pointer) {
		return
	}
	var packed uint64
	st := &p.stripes[op.Pointer.StripeIndex()]
	st.mu.Lock()
	h, d, _, _, err := p.getOrCreatePointerLocked(st, op.Pointer, false)
	if err == nil {
		packed = packQID(int(op.Pointer.StripeIndex()), d.QueueID())
		p.setParkedLocked(st, h, d, op.ParkWakeAtMS)
		nowMS := p.ClampedNowMS()
		if nowMS >= op.ParkWakeAtMS {
			// Park is already expired by the time deferred apply runs: publish
			// authoritative expired-park readiness (preserving AwaitingConfirm
			// or due work) rather than evicting with a stale ReadyEventParked.
			p.recordPointerReadyNotificationAtNowLocked(st, h, d, op.Pointer, nowMS, notifications)
		} else {
			seq := p.nextReadyEventSeq()
			*notifications = append(*notifications, readyNotification{
				kind:     notifyParked,
				ptr:      op.Pointer,
				wakeAtMS: op.ParkWakeAtMS,
				event: queue.ReadyEvent{
					Kind:     queue.ReadyEventParked,
					Pointer:  op.Pointer,
					WakeAtMS: op.ParkWakeAtMS,
					EventSeq: seq,
				},
			})
		}
	}
	st.mu.Unlock()
	if packed != 0 {
		p.tracker.noteScopePointer(packed, op.Pointer.Scope.L4)
	}
}

func (p *Partition) applyWakeGroupLocked(op *WALOp, notifications *[]readyNotification) int {
	unparked := 0
	unparkDesc := func(st *partitionStripe, h desc.QueueHandle, d *desc.Descriptor, ptr queue.PointerKey) {
		if !d.HasFlag(desc.FlagParked) {
			return
		}
		var parkWakeAtMS int64
		if op.ConditionalOnExpiry {
			ps, hasPark := st.store.GetParkSide(h)
			assertInvariant(hasPark, "parked descriptor missing ParkSide in conditional OpWakeGroup")
			if !hasPark {
				return
			}
			if ps.WakeAtMS > op.NowMS {
				// A fresh ParkBucket/UnclaimAndPark/ConfirmLeaseBatch(Park)
				// moved WakeAtMS into the future before this conditional wake
				// applied: deterministic no-op across every replica.
				if p.Role() == RolePrimary {
					p.parkExpirySupersededTotal.Add(1)
				}
				return
			}
			parkWakeAtMS = ps.WakeAtMS
		}
		p.clearParkedLocked(st, h, d)
		unparked++
		if op.ConditionalOnExpiry && p.Role() == RolePrimary {
			p.parkExpiredTotal.Add(1)
			lagMS := p.recordParkExpiryLagAtomics(op.NowMS - parkWakeAtMS)
			if p.cfg.OnParkExpiredLag != nil && notifications != nil {
				*notifications = append(*notifications, readyNotification{
					kind:     notifyParkExpiredLag,
					wakeAtMS: lagMS,
				})
			}
		}
		p.recordUnparkedReadyNotificationLocked(st, h, d, ptr, notifications)
		p.maybeReleaseEmptyPointerLocked(st, h, d)
	}

	if op.HasWakePointer {
		ptr := op.WakePointer
		st := &p.stripes[ptr.StripeIndex()]
		st.mu.Lock()
		if h, d, found := st.store.LookupByPointer(ptr); found {
			unparkDesc(st, h, d, ptr)
		}
		st.mu.Unlock()
		return unparked
	}

	var qidBuf [16]uint64
	qids := p.tracker.appendQIDsForScope(qidBuf[:0], op.ScopeID)
	for _, packed := range qids {
		stripeIdx, qid := unpackQID(packed)
		st := &p.stripes[stripeIdx]
		st.mu.Lock()
		if h, d, found := st.store.LookupByID(qid); found {
			if ptr, hasPtr := st.store.PointerKeyFor(d); hasPtr {
				unparkDesc(st, h, d, ptr)
			}
		}
		st.mu.Unlock()
	}
	return unparked
}

func (p *Partition) applyScavengeLocked(
	ctx context.Context,
	opSeq partition.PartitionSeq,
	walSeq uint64,
	op *WALOp,
	resp *queue.ScavengeResp,
	notifications *[]readyNotification,
) error {
	if !op.HasToken {
		return nil
	}
	// Token-fenced and deadline-fenced: if lease was extended, requeued, or
	// acked before Scavenge committed, this is a clean deterministic no-op.
	entry, ok := p.inProg.Validate(op.ItemKey, op.Token)
	if !ok {
		return nil
	}
	if entry.LeaseExpiresAtMS > op.NowMS {
		return nil
	}
	p.telemetry.recordScavengeDeath(op.NowMS, entry.Pointer, entry.ClientID, false)
	isFin := isFinalizeItem(entry.Flags, entry.Pointer, entry.GroupID, entry.ItemKey)
	if op.DropItem && !isFin {
		canceled := p.tracker.isCanceledAtOp(entry.ItemKey, entry.GroupID, entry.Pointer.Scope.L4, entry.EnqueueSeq, uint64(opSeq)) ||
			p.tracker.isPointerCanceledAtOp(entry.Pointer, entry.EnqueueSeq, uint64(opSeq))
		if entry.IsCold {
			if entry.QueueID != 0 {
				if err := p.cold.DeleteItemWithWALSeq(ctx, entry.QueueID, entry.AtMS, entry.ItemKey, entry.EnqueueSeq, walSeq); err != nil {
					return err
				}
			}
			p.stripes[entry.Pointer.StripeIndex()].coldMutateGen.Add(1)
		}
		if _, removed := p.inProg.RemoveIfToken(op.ItemKey, op.Token); removed {
			p.telemetry.recordInProgDelta(entry.ClientID, -1)
			p.finishRemovedLeaseMemoryLocked(entry, uint64(opSeq), false, 0, notifications)
			if canceled {
				resp.DroppedCanceled++
			} else {
				if expSec, ok := seenExpirySec(op.NowMS, MaxSeenRingTTLMS); ok {
					p.seen.Add(entry.ItemKey, expSec, msToSec(op.NowMS))
				}
				p.scavengeDropped.Add(1)
				resp.ScavengeDropped++
			}
			toFin := p.runs.OnItemRemoved(entry.ItemKey)
			return p.commitFinalizeSpecsLocked(ctx, opSeq, walSeq, op.NowMS, toFin, notifications)
		}
		return nil
	}

	racedCanceled := !isFin && (p.tracker.isCanceledAtOp(entry.ItemKey, entry.GroupID, entry.Pointer.Scope.L4, entry.EnqueueSeq, uint64(opSeq)) ||
		p.tracker.isPointerCanceledAtOp(entry.Pointer, entry.EnqueueSeq, uint64(opSeq)))
	if err := p.applyRequeueLocked(ctx, opSeq, walSeq, op, notifications); err != nil {
		if isLogicalRejectErr(err) {
			return nil
		}
		return err
	}
	if racedCanceled {
		resp.DroppedCanceled++
		return nil
	}
	resp.ConfirmedRequeued++
	resp.Requeued++
	return nil
}

func (p *Partition) pointerMinAtLocked(st *partitionStripe, h desc.QueueHandle, d *desc.Descriptor) int64 {
	var minAt int64
	has := false
	if hm, ok := d.HotMinAtMS(); ok {
		minAt = hm
		has = true
	}
	if d.ColdCount() > 0 {
		if cm, _, ok := st.store.ColdMeta(h); ok && cm != desc.EmptyWatermarkMS {
			if !has || cm < minAt {
				minAt = cm
			}
		}
	}
	return minAt
}

type pointerReadinessKind uint8

const (
	pointerReadinessParked pointerReadinessKind = iota + 1
	pointerReadinessRemove
	pointerReadinessAwaitingConfirm
	pointerReadinessEligible
)

// pointerReadinessLocked is the single authoritative 3-way readiness calculation
// shared across ProbeReadyPointers, ReadyPointers, enqueue, requeue, scavenge,
// ACK, explicit wake, and conditional park expiry. Caller must hold st.mu.
//
// Outcomes:
//   - pointerReadinessParked: descriptor has FlagParked (caller suppresses notifications)
//   - pointerReadinessRemove: empty, paused, or confirmed FIFO head (remove from selection)
//   - pointerReadinessAwaitingConfirm: provisionally blocked FIFO head or all items
//     provisionally reserved (preserve/establish AwaitingConfirm with ProvisionalLeaseUntilMS)
//   - pointerReadinessEligible: unreserved work available (publish one ReadyEvent with
//     the unreserved count)
func (p *Partition) pointerReadinessLocked(
	st *partitionStripe,
	h desc.QueueHandle,
	d *desc.Descriptor,
	ptr queue.PointerKey,
) (queue.ReadyEvent, pointerReadinessKind) {
	if d.HasFlag(desc.FlagParked) {
		return queue.ReadyEvent{}, pointerReadinessParked
	}
	return p.pointerReadinessUnparkedLocked(st, h, d, ptr)
}

// pointerReadinessUnparkedLocked computes the 3-way readiness state of a
// descriptor ignoring FlagParked (shared by pointerReadinessLocked and
// ExpiredParkedReadyEvents so paused/FIFO/provisional/AwaitingConfirm logic
// cannot drift). Caller must hold st.mu.
func (p *Partition) pointerReadinessUnparkedLocked(
	st *partitionStripe,
	h desc.QueueHandle,
	d *desc.Descriptor,
	ptr queue.PointerKey,
) (queue.ReadyEvent, pointerReadinessKind) {
	if p.tracker.isPointerPaused(ptr) {
		return queue.ReadyEvent{Kind: queue.ReadyEventEmpty, Pointer: ptr}, pointerReadinessRemove
	}
	seq := d.HasFlag(desc.FlagSequential) || p.tracker.isFIFOAt(ptr, msToSec(p.lastAppliedNowMSAtomic.Load()))
	if seq && d.InProgCount() > 0 {
		return queue.ReadyEvent{Kind: queue.ReadyEventEmpty, Pointer: ptr}, pointerReadinessRemove
	}
	total := int64(d.HotLen()) + int64(d.ColdCount())
	if total <= 0 {
		return queue.ReadyEvent{Kind: queue.ReadyEventEmpty, Pointer: ptr}, pointerReadinessRemove
	}
	provCnt := int64(d.ProvisionalCount())
	var unreserved int64
	var awaiting bool
	if seq && provCnt > 0 {
		// FIFO head is provisionally leased: queued items behind it are
		// head-locked until the provisional lease finishes or expires.
		unreserved = 0
		awaiting = true
	} else {
		unreserved = maxInt64(0, total-provCnt)
		awaiting = unreserved == 0 && provCnt > 0
	}
	minAt := p.pointerMinAtLocked(st, h, d)
	prio := p.tracker.resolvePriority(ptr)
	if awaiting {
		return queue.ReadyEvent{
			Kind:                    queue.ReadyEventReady,
			Pointer:                 ptr,
			MinAtMS:                 minAt,
			Count:                   0,
			Priority:                prio,
			ProvisionalCount:        provCnt,
			AwaitingConfirm:         true,
			ProvisionalLeaseUntilMS: p.prov.MaxExpiryForPointer(ptr),
		}, pointerReadinessAwaitingConfirm
	}
	return queue.ReadyEvent{
		Kind:             queue.ReadyEventReady,
		Pointer:          ptr,
		MinAtMS:          minAt,
		Count:            unreserved,
		Priority:         prio,
		ProvisionalCount: provCnt,
	}, pointerReadinessEligible
}

// pointerReadinessAtNowLocked computes authoritative 3-way readiness for a
// descriptor at nowMS, treating an expired FlagParked (WakeAtMS <= nowMS) as
// unparked with MinAtMS clamped to at least WakeAtMS (matching ClaimBatch and
// ExpiredParkedReadyEvents). Caller must hold st.mu.
func (p *Partition) pointerReadinessAtNowLocked(
	st *partitionStripe,
	h desc.QueueHandle,
	d *desc.Descriptor,
	ptr queue.PointerKey,
	nowMS int64,
) (queue.ReadyEvent, pointerReadinessKind) {
	if d.HasFlag(desc.FlagParked) {
		ps, hasPark := st.store.GetParkSide(h)
		if !hasPark || nowMS < ps.WakeAtMS {
			return queue.ReadyEvent{}, pointerReadinessParked
		}
		ev, state := p.pointerReadinessUnparkedLocked(st, h, d, ptr)
		if (state == pointerReadinessEligible || state == pointerReadinessAwaitingConfirm) && ps.WakeAtMS > ev.MinAtMS {
			ev.MinAtMS = ps.WakeAtMS
		}
		return ev, state
	}
	return p.pointerReadinessUnparkedLocked(st, h, d, ptr)
}

// PointerReadinessEvent snapshots ptr's authoritative 3-way readiness under
// st.mu (stamped with monotonic readyEventSeq) for off-lock ReadyHub
// reconciliation when no ReadyHub snapVer is available (direct selection).
// Expired parks (FlagParked with WakeAtMS <= ClampedNowMS) are reported as
// eligible/awaiting rather than parked so direct-claim reconciliation and cold
// probes never evict claimable expired-park pointers.
func (p *Partition) PointerReadinessEvent(ptr queue.PointerKey) (queue.ReadyEvent, bool) {
	if p == nil || p.closedAtomic.Load() {
		return queue.ReadyEvent{}, false
	}
	nowMS := p.ClampedNowMS()
	st := &p.stripes[ptr.StripeIndex()]
	st.mu.Lock()
	if p.closedAtomic.Load() {
		st.mu.Unlock()
		return queue.ReadyEvent{}, false
	}
	h, d, found := st.store.LookupByPointer(ptr)
	if !found {
		seq := p.nextReadyEventSeq()
		st.mu.Unlock()
		return queue.ReadyEvent{
			Kind:     queue.ReadyEventEmpty,
			Pointer:  ptr,
			EventSeq: seq,
		}, true
	}
	ev, state := p.pointerReadinessAtNowLocked(st, h, d, ptr, nowMS)
	seq := p.nextReadyEventSeq()
	st.mu.Unlock()
	if state == pointerReadinessParked {
		return queue.ReadyEvent{
			Kind:     queue.ReadyEventParked,
			Pointer:  ptr,
			EventSeq: seq,
		}, true
	}
	ev.EventSeq = seq
	return ev, true
}

func (p *Partition) recordPointerReadyNotificationAtNowLocked(
	st *partitionStripe,
	h desc.QueueHandle,
	d *desc.Descriptor,
	ptr queue.PointerKey,
	nowMS int64,
	notifications *[]readyNotification,
) {
	if p.sink == nil || notifications == nil {
		return
	}
	ev, state := p.pointerReadinessAtNowLocked(st, h, d, ptr, nowMS)
	p.appendReadinessNotificationLocked(ptr, ev, state, false, notifications)
}

func (p *Partition) recordPointerReadyNotificationLocked(
	st *partitionStripe,
	h desc.QueueHandle,
	d *desc.Descriptor,
	ptr queue.PointerKey,
	notifications *[]readyNotification,
) {
	p.recordReadinessNotificationLocked(st, h, d, ptr, false, notifications)
}

func (p *Partition) recordUnparkedReadyNotificationLocked(
	st *partitionStripe,
	h desc.QueueHandle,
	d *desc.Descriptor,
	ptr queue.PointerKey,
	notifications *[]readyNotification,
) {
	p.recordReadinessNotificationLocked(st, h, d, ptr, true, notifications)
}

func (p *Partition) recordReadinessNotificationLocked(
	st *partitionStripe,
	h desc.QueueHandle,
	d *desc.Descriptor,
	ptr queue.PointerKey,
	unparked bool,
	notifications *[]readyNotification,
) {
	if p.sink == nil || notifications == nil {
		return
	}
	ev, state := p.pointerReadinessAtNowLocked(st, h, d, ptr, p.ClampedNowMS())
	p.appendReadinessNotificationLocked(ptr, ev, state, unparked, notifications)
}

func (p *Partition) appendReadinessNotificationLocked(
	ptr queue.PointerKey,
	ev queue.ReadyEvent,
	state pointerReadinessKind,
	unparked bool,
	notifications *[]readyNotification,
) {
	switch state {
	case pointerReadinessParked:
		return
	case pointerReadinessRemove:
		ev.EventSeq = p.nextReadyEventSeq()
		*notifications = append(*notifications, readyNotification{
			kind:  notifyEmpty,
			ptr:   ptr,
			event: ev,
		})
	case pointerReadinessAwaitingConfirm:
		ev.EventSeq = p.nextReadyEventSeq()
		*notifications = append(*notifications, readyNotification{
			kind:  notifyAwaitingConfirm,
			ptr:   ptr,
			event: ev,
		})
	case pointerReadinessEligible:
		ev.EventSeq = p.nextReadyEventSeq()
		kind := notifyReady
		if unparked {
			kind = notifyUnparked
		}
		*notifications = append(*notifications, readyNotification{
			kind:    kind,
			ptr:     ptr,
			minAtMS: ev.MinAtMS,
			count:   ev.Count,
			event:   ev,
		})
	}
}

func (p *Partition) maybeReleaseEmptyPointerLocked(st *partitionStripe, h desc.QueueHandle, d *desc.Descriptor) bool {
	if !d.CanRelease() || d.HasFlag(desc.FlagParked) {
		return false
	}
	ptr, hasPtr := st.store.PointerKeyFor(d)
	qid := d.QueueID()
	if err := st.store.Release(h); err == nil {
		p.deleteLiveQIDLocked(st, qid)
		if hasPtr {
			p.tracker.releasePointer(qid, ptr.Scope.L4)
		}
		return true
	}
	return false
}

func (p *Partition) dispatchReadyNotifications(notifications []readyNotification) {
	if len(notifications) == 0 {
		return
	}
	var (
		evSink    ReadyEventSink
		hasEvSink bool
	)
	if p.sink != nil {
		evSink, hasEvSink = p.sink.(ReadyEventSink)
	}
	for _, n := range notifications {
		if n.kind == notifyParkExpiredLag {
			if p.cfg.OnParkExpiredLag != nil {
				p.cfg.OnParkExpiredLag(n.wakeAtMS)
			}
			continue
		}
		if p.sink == nil {
			continue
		}
		switch n.kind {
		case notifyReady:
			if hasEvSink {
				evSink.OnPointerEvent(n.event)
			} else {
				p.sink.OnPointerReady(n.ptr, n.minAtMS, n.count)
			}
		case notifyAwaitingConfirm:
			if hasEvSink {
				evSink.OnPointerEvent(n.event)
			}
		case notifyEmpty:
			if hasEvSink {
				ev := n.event
				assertInvariant(ev.Kind == queue.ReadyEventEmpty, "notifyEmpty missing ReadyEventEmpty payload")
				if ev.Kind == 0 {
					ev.Kind = queue.ReadyEventEmpty
					ev.Pointer = n.ptr
				}
				evSink.OnPointerEvent(ev)
			} else {
				p.sink.OnPointerEmpty(n.ptr)
			}
		case notifyParked:
			if hasEvSink {
				ev := n.event
				assertInvariant(ev.Kind == queue.ReadyEventParked, "notifyParked missing ReadyEventParked payload")
				if ev.Kind == 0 {
					ev.Kind = queue.ReadyEventParked
					ev.Pointer = n.ptr
					ev.WakeAtMS = n.wakeAtMS
				}
				evSink.OnPointerEvent(ev)
			} else {
				p.sink.OnPointerParked(n.ptr, n.wakeAtMS)
			}
		case notifyUnparked:
			if hasEvSink {
				evSink.OnPointerEvent(n.event)
			} else {
				p.sink.OnPointerUnparked(n.ptr, n.minAtMS, n.count)
			}
		case notifyScopePriorityChanged:
			if scSink, ok := p.sink.(ReadyScopeControlSink); ok {
				scSink.OnScopePriorityChanged(n.scopeLevel, n.scopeID, n.ptr)
			}
		}
	}
}
