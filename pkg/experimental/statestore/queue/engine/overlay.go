package engine

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"sync"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// Log is the shard's replicated WAL as the queue Table sees it on the primary.
type Log interface {
	// Stage appends one encoded payload and returns its staged LSN.
	// Table keeps qmu (QueueOrder) locked across Stage so overlay LSN order matches WAL
	// order without gaps.
	Stage(payload []byte) (Staged, error)
	// Finish waits until the staged record is committed. Table calls Finish with
	// zero locks taken.
	Finish(ctx context.Context, s Staged) error
	// WaitCommitted blocks until lsn is committed.
	WaitCommitted(ctx context.Context, lsn uint64) error
}

// bypassAdmissionLog is optionally implemented by Log implementations that
// distinguish client growth writes from drain/cleanup/control writes under
// node admission shedding.
type bypassAdmissionLog interface {
	StageBypassAdmission(payload []byte) (Staged, error)
}

// Staged identifies one WAL record returned by Log.Stage.
type Staged struct {
	LSN      uint64
	Seq      uint64
	ResetGen uint64
	Append   wal.StagedAppend
	Record   wal.Record
}

// Committer is the shard lifecycle boundary for replication, commit promotion,
// truncation, and persisted-commit gating.
type Committer interface {
	AddReplicated(lsn uint64, payload []byte) error
	AddReplicatedBounded(lsn uint64, payload []byte) error
	AdvanceCommit(lsn uint64)
	Apply(lsn uint64) error
	Commit(lsn uint64) error
	Truncate(lsn uint64)
	SetPersistedCommitLSN(lsn uint64)
}

const (
	overlayRecCost    = 256
	overlayMinShift   = 8  // 256 B
	overlayMaxShift   = 20 // 1 MiB
	overlayMaxPayload = 1 << 25
)

var errApplyQuiesced = errors.New("statestore/queue: apply quiesced")

type obuf struct {
	b     []byte
	class int
}

// applyOutcome contains the authoritative committed result of one WAL record,
// populated synchronously inside applyRecordLocked and published via
// overlayRec.outcome before the overlay reference is released.
//
// err is reserved for record-level failures (infra errors, ErrClosed,
// ErrMutationOutcomeUnknown, or legacy single-op errors). Per-item logical
// errors from OpExtendLease / OpAckLease are stored in singleMutErr (len == 1,
// zero-alloc) or mutErrs (len > 1) so record-level failures never collide with
// per-item outcomes.
type applyOutcome struct {
	err                  error
	singleMutErr         error
	mutErrs              []error
	existingGroupID      [16]byte
	claimed              []queue.ClaimedItem
	scavenged            int
	provisionalRequeued  int
	confirmedRequeued    int
	droppedCanceled      int
	scavengeDropped      int
	scavengedIDs         []queue.ItemKey
	acked                bool
	singletonPrevGroupID [16]byte
	singletonReleased    bool
}

func (o *applyOutcome) setMutErr(total, idx int, err error) {
	if o == nil || err == nil {
		return
	}
	if total == 1 {
		o.singleMutErr = err
		return
	}
	if len(o.mutErrs) < total {
		grown := make([]error, total)
		copy(grown, o.mutErrs)
		o.mutErrs = grown
	}
	o.mutErrs[idx] = err
}

func (o *applyOutcome) mutErrAt(total, idx int) error {
	if o == nil {
		return nil
	}
	if total == 1 {
		return o.singleMutErr
	}
	if idx >= 0 && idx < len(o.mutErrs) {
		return o.mutErrs[idx]
	}
	return nil
}

// enqueueObs carries non-replicated DRAM per-bucket key-observability sideband
// data (NEVER serialized to WAL) so applyEnqueueLocked / commitPreallocatedEnqueueLocked
// can call ps.observeRawKeyLocked while st.mu is ALREADY locked.
type enqueueObs struct {
	rawKeyHash uint64
	keySample  []byte
}

// overlayRec represents one staged or replicated WAL record (containing 1+
// atomic mutations) awaiting commit promotion or truncation.
//
// Uncommitted records (lsn > committedLSN) live ONLY in the overlay linked list
// and are completely invisible to ClaimBatch, HeadWindow, ReadyObserver, and
// ColdQueueStore.
type overlayRec struct {
	lsn                uint64
	buf                *obuf
	payload            []byte
	cost               int64
	reservedArenaBytes atomic.Int64
	refs               int32
	hasCaller          bool
	hasPark            bool
	outcome            atomic.Pointer[applyOutcome]
	retryErr           atomic.Pointer[error]
	resumeIdx          int
	partialOut         *applyOutcome
	next               *overlayRec
	pendingClaim       *pendingClaimRef
	pendingEnq         *pendingEnqueueRef

	// Non-replicated DRAM sideband for per-bucket observeRawKeyLocked (0 on WAL replay).
	// Single-enqueue (Enqueue and 1-successor CommitLease) uses the inline fixed
	// buffer to avoid heap allocations and caller-slice aliasing races.
	obsRawKeyHash uint64
	obsSampleLen  uint8
	obsSample     [bucketKeySampleMaxLen]byte
	obsMulti      []enqueueObs
}

func (r *overlayRec) setSingleEnqueueObs(rawKeyHash uint64, keySample []byte) {
	r.obsRawKeyHash = rawKeyHash
	n := min(len(keySample), bucketKeySampleMaxLen)
	r.obsSampleLen = uint8(n)
	if n > 0 {
		copy(r.obsSample[:n], keySample[:n])
	}
}

func (r *overlayRec) obsSampleSlice() []byte {
	if r.obsSampleLen == 0 {
		return nil
	}
	return r.obsSample[:r.obsSampleLen]
}

func (r *overlayRec) enqueueObsAt(idx int) (uint64, []byte) {
	if r == nil {
		return 0, nil
	}
	if len(r.obsMulti) > 0 {
		if idx >= 0 && idx < len(r.obsMulti) {
			return r.obsMulti[idx].rawKeyHash, r.obsMulti[idx].keySample
		}
		return 0, nil
	}
	if idx == 0 && r.obsRawKeyHash != 0 {
		return r.obsRawKeyHash, r.obsSampleSlice()
	}
	return 0, nil
}

var (
	overlayRecPool = sync.Pool{
		New: func() any { return new(overlayRec) },
	}
	overlayBufPools [overlayMaxShift - overlayMinShift + 1]sync.Pool
)

func overlayBufClass(n int) int {
	if n <= 1<<overlayMinShift {
		return 0
	}
	return bits.Len(uint(n-1)) - overlayMinShift
}

func overlayBufCap(class int) int {
	return 1 << (class + overlayMinShift)
}

func overlayBufSizeAndClass(n int) (size, class int) {
	if n <= 1<<overlayMaxShift {
		class = overlayBufClass(n)
		return overlayBufCap(class), class
	}
	return n, -1
}

func getOverlayBuf(size, class int) *obuf {
	if class < 0 {
		return &obuf{b: make([]byte, 0, size), class: -1}
	}
	if b, ok := overlayBufPools[class].Get().(*obuf); ok {
		return b
	}
	return &obuf{b: make([]byte, 0, size), class: class}
}

func putOverlayBuf(b *obuf) {
	if b == nil {
		return
	}
	if b.class < 0 {
		b.b = nil
		return
	}
	b.b = b.b[:0]
	overlayBufPools[b.class].Put(b)
}

// prepareOverlayRec encodes muts into a pooled buffer BEFORE acquiring qmu
// (QueueOrder), enforcing the overlay memory budget.
func (t *Table) prepareOverlayRec(muts []Mutation, callerRef bool) (*overlayRec, error) {
	if len(muts) == 0 {
		return nil, queue.ErrInvalidArg
	}
	wireLen := 0
	hasPark := false
	for i := range muts {
		wireLen += mutationWireLen(&muts[i])
		if muts[i].Op == OpParkBucket {
			hasPark = true
		}
	}
	if wireLen > overlayMaxPayload {
		return nil, queue.ErrInvalidArg
	}
	bufSize, class := overlayBufSizeAndClass(wireLen)
	cost := int64(overlayRecCost) + int64(bufSize)
	if t.overlayUsed.Add(cost) > atomic.LoadInt64(&t.overlayBudget) {
		t.overlayUsed.Add(-cost)
		return nil, queue.ErrOverlayFull
	}

	b := getOverlayBuf(bufSize, class)
	p := AppendMutations(b.b[:0], muts)

	r := overlayRecPool.Get().(*overlayRec)
	r.lsn = 0
	r.buf = b
	r.payload = p
	r.cost = cost
	r.hasCaller = callerRef
	r.hasPark = hasPark
	r.reservedArenaBytes.Store(0)
	r.outcome.Store(nil)
	r.resumeIdx = 0
	r.partialOut = nil
	if callerRef {
		r.refs = 2
	} else {
		r.refs = 1
	}
	r.next = nil
	r.pendingClaim = nil
	r.pendingEnq = nil
	r.obsRawKeyHash = 0
	r.obsSampleLen = 0
	r.obsMulti = nil
	return r, nil
}

func (t *Table) releaseOverlayReserved(r *overlayRec) {
	if r == nil {
		return
	}
	if n := r.reservedArenaBytes.Swap(0); n > 0 {
		t.arena.ReleaseReserved(n)
	}
}

func (t *Table) releaseOverlayRec(r *overlayRec) {
	if r == nil {
		return
	}
	if atomic.AddInt32(&r.refs, -1) != 0 {
		return
	}
	t.releaseOverlayReserved(r)
	t.overlayUsed.Add(-r.cost)
	if r.buf != nil {
		putOverlayBuf(r.buf)
	}
	r.outcome.Store(nil)
	*r = overlayRec{}
	overlayRecPool.Put(r)
}

// enqueueOverlayLocked appends r to the LSN-ordered overlay list. Caller locks qmu.
func (t *Table) enqueueOverlayLocked(r *overlayRec) {
	if t.overlayTail == nil {
		t.overlayHead = r
	} else {
		t.overlayTail.next = r
	}
	t.overlayTail = r
	t.SetLastLSN(r.lsn)
}

func (t *Table) stageRecord(payload []byte, bypassAdmission bool) (Staged, error) {
	if bypassAdmission {
		if bl, ok := t.log.(bypassAdmissionLog); ok {
			return bl.StageBypassAdmission(payload)
		}
	}
	return t.log.Stage(payload)
}

func (t *Table) stagePreparedLocked(r *overlayRec) (Staged, error) {
	return t.stagePreparedWithAdmissionLocked(r, false)
}

func (t *Table) stagePreparedBypassLocked(r *overlayRec) (Staged, error) {
	return t.stagePreparedWithAdmissionLocked(r, true)
}

func (t *Table) stagePreparedWithAdmissionLocked(r *overlayRec, bypassAdmission bool) (Staged, error) {
	t.qmu.Lock()
	defer t.qmu.Unlock()
	return t.stageOrderedWithAdmission(r, bypassAdmission)
}

// stageOrdered requires qmu so the overlay and WAL have the same order.
func (t *Table) stageOrdered(r *overlayRec) (Staged, error) {
	return t.stageOrderedWithAdmission(r, false)
}

func (t *Table) stageOrderedWithAdmission(r *overlayRec, bypassAdmission bool) (Staged, error) {
	s, err := t.stageRecord(r.payload, bypassAdmission)
	if err != nil {
		if r.pendingEnq != nil {
			r.pendingEnq.finishStage(unassignedPendingLSN)
		}
		r.refs = 1
		t.releaseOverlayRec(r)
		return Staged{}, err
	}
	r.lsn = s.LSN
	if r.pendingClaim != nil {
		r.pendingClaim.lsn.Store(s.LSN)
	}
	if r.pendingEnq != nil {
		r.pendingEnq.finishStage(s.LSN)
	}
	if r.hasPark {
		t.raiseMaxStagedParkLSN(s.LSN)
	}
	t.enqueueOverlayLocked(r)
	return s, nil
}

// AddReplicated validates and adds one replicated WAL payload to the overlay
// without enforcing the budget (used during startup replay).
func (t *Table) AddReplicated(lsn uint64, payload []byte) error {
	return t.addReplicated(lsn, payload, false)
}

// AddReplicatedBounded validates and adds one replicated WAL payload to the
// overlay if it fits within the overlay budget, returning ErrOverlayFull
// otherwise without mutating state.
func (t *Table) AddReplicatedBounded(lsn uint64, payload []byte) error {
	return t.addReplicated(lsn, payload, true)
}

// CanAdmitReplicatedBatch reports whether the overlay currently has enough
// budget headroom to admit every WAL payload in payloads without mutating
// overlay state. If any payload is malformed, it returns (false, err).
func (t *Table) CanAdmitReplicatedBatch(payloads [][]byte) (bool, error) {
	if len(payloads) == 0 {
		return true, nil
	}
	t.cmu.Lock()
	defer t.cmu.Unlock()

	var total int64
	for _, p := range payloads {
		muts, err := DecodeMutations(t.replDecode[:0], p)
		t.replDecode = muts
		clear(muts)
		if err != nil {
			return false, err
		}
		bufSize, _ := overlayBufSizeAndClass(len(p))
		cost := int64(overlayRecCost) + int64(bufSize)
		if total > math.MaxInt64-cost {
			total = math.MaxInt64
			continue
		}
		total += cost
	}
	budget := atomic.LoadInt64(&t.overlayBudget)
	return total <= budget && t.overlayUsed.Load() <= budget-total, nil
}

func (t *Table) addReplicated(lsn uint64, payload []byte, bounded bool) error {
	t.cmu.Lock()
	defer t.cmu.Unlock()

	muts, err := DecodeMutations(t.replDecode[:0], payload)
	if err != nil {
		return err
	}
	t.replDecode = muts
	defer clear(muts)

	if lsn == 0 {
		return fmt.Errorf("statestore/queue: replicated LSN must be > 0: %w", queue.ErrInvalidArg)
	}

	bufSize, class := overlayBufSizeAndClass(len(payload))
	cost := int64(overlayRecCost) + int64(bufSize)
	if bounded {
		if t.overlayUsed.Add(cost) > atomic.LoadInt64(&t.overlayBudget) {
			t.overlayUsed.Add(-cost)
			return queue.ErrOverlayFull
		}
	} else {
		t.overlayUsed.Add(cost)
	}

	b := getOverlayBuf(bufSize, class)
	p := append(b.b[:0], payload...)
	r := overlayRecPool.Get().(*overlayRec)
	r.lsn = lsn
	r.buf = b
	r.payload = p
	r.cost = cost
	r.refs = 1
	r.hasCaller = false
	r.outcome.Store(nil)
	r.next = nil
	r.pendingClaim = nil
	r.pendingEnq = nil
	r.obsRawKeyHash = 0
	r.obsSampleLen = 0
	r.obsMulti = nil

	t.qmu.Lock()
	last := t.lastLSN.Load()
	if lsn <= last {
		t.qmu.Unlock()
		t.releaseOverlayRec(r)
		return fmt.Errorf("statestore/queue: replicated LSN %d at or below last LSN %d", lsn, last)
	}
	t.enqueueOverlayLocked(r)
	for i := range muts {
		t.rememberCancelLocked(lsn, &muts[i])
		if muts[i].Op == OpParkBucket {
			t.raiseMaxStagedParkLSN(lsn)
		}
	}
	t.qmu.Unlock()
	return nil
}

// AdvanceCommit monotonically raises the in-memory commit point to at least lsn
// and immediately promotes committed overlay records into volatile DRAM
// (HeadWindow / L0 / InProg / Tracker / Tombstones / Parking / ReadyObserver)
// with ZERO disk I/O so Enqueue -> Ready -> ClaimBatch has sub-microsecond
// visibility.
//
// If applying a committed record fails arena allocation (ErrArenaFull), the
// failed record remains at the head of the overlay, appliedLSN does NOT
// advance, and LastApplyError() surfaces the failure until retried via Apply.
func (t *Table) AdvanceCommit(lsn uint64) {
	if drv, ok := t.log.(runtimeApplyDriver); ok && drv.hasRuntime() {
		drv.advanceRuntimeCommit(lsn)
		return
	}
	// appliedLSN never passes committed, so committed is already at least lsn
	// and the record at lsn is applied.  drainCommittedLocked stores its outcome
	// and sends its ready events before it stores appliedLSN, so a caller that
	// returns here sees both.
	if t.appliedLSN.Load() >= lsn {
		return
	}
	t.cmu.Lock()
	// Advance committed inside QueueCommit so a goroutine blocked on cmu
	// cannot have its LSN drained early by an earlier caller before the
	// higher-LSN caller can reach SetPersistedCommitLSN (and so concurrent
	// Truncate strictly serializes with AdvanceCommit).
	for {
		c := t.committed.Load()
		if lsn <= c || t.committed.CompareAndSwap(c, lsn) {
			break
		}
	}
	restoreGenBefore := t.restoreGen.Load()
	for {
		err := t.drainCommittedLocked(t.committed.Load())
		if errors.Is(err, errApplyQuiesced) {
			for t.applyQuiesceWaiters > 0 && !t.closed.Load() {
				t.applyCond.Wait()
			}
			if !t.closed.Load() && t.restoreGen.Load() == restoreGenBefore {
				continue
			}
		}
		break
	}
	t.unlockCommit()
	t.tryDrainPendingColdOps()
}

type applyForceMode uint8

const (
	// applyForceNormal enforces ArenaMaxBytes during apply except for records
	// covered by arenaShrinkBarrierLSN (staged prior to a dynamic cap shrink).
	applyForceNormal applyForceMode = iota
	// applyForceAll forces arena allocations for all committed records up to
	// target (used for WAL replay and follower apply without cold storage).
	applyForceAll
	// applyForceOne forces arena allocations for the single head committed
	// record up to target (used after SpillForHeadroom finds no spillable
	// items, so follower/replay apply always makes progress while keeping
	// subsequent records eligible for normal spilling).
	applyForceOne
)

// Apply drains committed overlay records up to min(lsn, committed) into
// volatile DRAM and advances appliedLSN to target (handling trailing non-queue
// WAL records cleanly). If any committed record fails arena allocation, Apply
// returns the error without advancing appliedLSN so the WAL remains 100%
// replayable.
func (t *Table) Apply(lsn uint64) error {
	return t.applyWithMode(lsn, applyForceNormal)
}

// ApplyForce drains committed overlay records up to min(lsn, committed) with
// forced arena allocations (ignoring ArenaMaxBytes) so WAL replay and follower
// apply never stall on a local soft limit.
func (t *Table) ApplyForce(lsn uint64) error {
	return t.applyWithMode(lsn, applyForceAll)
}

// ApplyForceOne applies the single head committed overlay record <= min(lsn,
// committed) with forced arena allocations (ignoring ArenaMaxBytes). If no
// overlay record is pending <= target, appliedLSN advances to target (handling
// trailing non-queue WAL records).
func (t *Table) ApplyForceOne(lsn uint64) error {
	return t.applyWithMode(lsn, applyForceOne)
}

func (t *Table) applyWithMode(lsn uint64, mode applyForceMode) error {
	t.cmu.Lock()

	restoreGenBefore := t.restoreGen.Load()
	var appliedAny bool
	for {
		target := min(lsn, t.committed.Load())
		if target == 0 {
			t.unlockCommit()
			return nil
		}
		applied, err := t.drainCommittedWithModeLocked(target, mode)
		if applied {
			appliedAny = true
		}
		if errors.Is(err, errApplyQuiesced) {
			for t.applyQuiesceWaiters > 0 && !t.closed.Load() {
				t.applyCond.Wait()
			}
			if !t.closed.Load() && t.restoreGen.Load() == restoreGenBefore {
				continue
			}
			t.unlockCommit()
			if t.closed.Load() {
				return queue.ErrClosed
			}
			return nil
		}
		if err != nil {
			t.unlockCommit()
			return err
		}
		break
	}
	if !t.closed.Load() && t.restoreGen.Load() == restoreGenBefore {
		target := min(lsn, t.committed.Load())
		if (mode != applyForceOne || !appliedAny) && t.appliedLSN.Load() < target {
			t.appliedLSN.Store(target)
			t.SetLastLSN(target)
		}
	}
	t.unlockCommit()
	t.tryDrainPendingColdOps()
	return nil
}

// testAllowUncommittedOutcome is nil in production builds and set only by
// package-internal tests that deliberately stage uncommitted records (such as
// LocalLog{AutoCommit: false} or testStageOnlyLog).
var testAllowUncommittedOutcome func(Log) bool

// wrapPostCommitApplyErr maps the error of a committed record for its caller.
// a logical reject that apply gives the same on every replica is returned as
// is.  any other error, such as ErrArenaFull, a cold index read error or a
// tracker growth error, came from this replica's own state after the record
// was in the WAL, so it becomes ErrMutationOutcomeUnknown.  the original error
// is kept only as text, so a caller cannot match it as a clean reject.
func wrapPostCommitApplyErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, queue.ErrArenaFull) {
		return fmt.Errorf("%w: %v", queue.ErrMutationOutcomeUnknown, err)
	}
	unknown := errors.Is(err, queue.ErrMutationOutcomeUnknown)
	switch det := isDeterministicApplyReject(err); {
	case det && !unknown:
		return err
	case unknown && !det:
		return err
	default:
		return fmt.Errorf("%w: %v", queue.ErrMutationOutcomeUnknown, err)
	}
}

// isDeterministicApplyReject reports whether err is a logical outcome that
// apply records with no state change, and that every replica reaches the same
// way at the same LSN.
func isDeterministicApplyReject(err error) bool {
	return errors.Is(err, queue.ErrNotFound) ||
		errors.Is(err, queue.ErrDuplicateItem) ||
		errors.Is(err, queue.ErrIdempotentDuplicate) ||
		errors.Is(err, queue.ErrInvalidLease) ||
		errors.Is(err, queue.ErrItemLeased) ||
		errors.Is(err, queue.ErrInvalidArg) ||
		errors.Is(err, queue.ErrCanceled) ||
		errors.Is(err, queue.ErrSingletonExists) ||
		errors.Is(err, errMutateStaleSnapshot)
}

// callerResult reports a failed attempt while the record is still staged.
// only the completed record has an outcome.  a retry cannot change it.
func (r *overlayRec) callerResult() *applyOutcome {
	if out := r.outcome.Load(); out != nil {
		if wrapped := wrapPostCommitApplyErr(out.err); wrapped != out.err {
			cp := *out
			cp.err = wrapped
			return &cp
		}
		return out
	}
	if err := r.retryErr.Load(); err != nil {
		return &applyOutcome{err: wrapPostCommitApplyErr(*err)}
	}
	return nil
}

// waitOverlayOutcome returns the authoritative applyOutcome for a caller's
// overlayRec once lsn has committed. Only explicit stage-only test logs may
// observe a nil outcome before commit; in all normal / replicated paths, if
// lsn was not committed or applied (or r.outcome was never populated), this
// fails loudly with ErrMutationOutcomeUnknown instead of returning silent nil.
// Post-commit ErrArenaFull is wrapped in ErrMutationOutcomeUnknown so callers
// never treat a committed mutation as a clean pre-commit failure.
func (t *Table) waitOverlayOutcome(lsn uint64, r *overlayRec) *applyOutcome {
	if out := r.callerResult(); out != nil {
		return out
	}
	if drv, ok := t.log.(runtimeApplyDriver); ok && drv.hasRuntime() {
		if err := drv.driveRuntimeApplyOnce(context.Background(), lsn); err != nil {
			return &applyOutcome{err: wrapPostCommitApplyErr(err)}
		}
		if out := r.callerResult(); out != nil {
			return out
		}
		return &applyOutcome{err: queue.ErrMutationOutcomeUnknown}
	}
	if t.committed.Load() < lsn {
		if testAllowUncommittedOutcome != nil && testAllowUncommittedOutcome(t.log) {
			return nil
		}
		return &applyOutcome{err: queue.ErrMutationOutcomeUnknown}
	}
	t.cmu.Lock()
	restoreGenBefore := t.restoreGen.Load()
	var drainErr error
	for {
		if r.outcome.Load() != nil || r.retryErr.Load() != nil {
			drainErr = nil
			break
		}
		target := min(lsn, t.committed.Load())
		if target < lsn {
			break
		}
		drainErr = t.drainCommittedLocked(target)
		if errors.Is(drainErr, errApplyQuiesced) {
			for t.applyQuiesceWaiters > 0 && !t.closed.Load() {
				t.applyCond.Wait()
			}
			if !t.closed.Load() && t.restoreGen.Load() == restoreGenBefore {
				continue
			}
			if t.closed.Load() {
				drainErr = queue.ErrClosed
			} else {
				drainErr = nil
			}
		}
		break
	}
	t.unlockCommit()
	t.tryDrainPendingColdOps()
	if out := r.callerResult(); out != nil {
		return out
	}
	if errors.Is(drainErr, queue.ErrClosed) {
		return &applyOutcome{err: queue.ErrClosed}
	}
	if drainErr != nil {
		return &applyOutcome{err: wrapPostCommitApplyErr(drainErr)}
	}
	return &applyOutcome{err: queue.ErrMutationOutcomeUnknown}
}

// Commit raises the commit point to at least lsn and promotes all overlay
// records up to lsn into volatile DRAM.
func (t *Table) Commit(lsn uint64) error {
	if drv, ok := t.log.(runtimeApplyDriver); ok && drv.hasRuntime() {
		return drv.driveRuntimeCommit(context.Background(), lsn)
	}
	t.AdvanceCommit(lsn)
	return t.Apply(lsn)
}

// Truncate drops every uncommitted overlay record with LSN > lsn in O(1)
// without touching HeadWindow, L0, InProg, ReadyObserver, or ColdQueueStore.
//
// Floor guard: lsn is clamped to
// max(persistedCommitLSN, appliedLSN, checkpointLSN, partialApplyLSN)
// so Truncate never lowers committed or lastLSN below already-applied,
// partially applied, or durably persisted commits.
func (t *Table) Truncate(lsn uint64) {
	_ = t.truncateImpl(lsn, false)
}

// TruncateStrict behaves like Truncate, except it returns
// ErrTruncateBelowCommitted instead of clamping when lsn is strictly below
// max(persistedCommitLSN, appliedLSN, checkpointLSN, partialApplyLSN).
func (t *Table) TruncateStrict(lsn uint64) error {
	return t.truncateImpl(lsn, true)
}

func (t *Table) truncateImpl(lsn uint64, strict bool) error {
	t.cmu.Lock()
	defer t.cmu.Unlock()
	t.incApplyQuiesceWaitersLocked()
	for t.applyDraining {
		t.applyCond.Wait()
	}
	t.decApplyQuiesceWaitersLocked()

	floor := max(t.persistedCommitLSN.Load(), t.appliedLSN.Load(), t.checkpointLSN.Load(), t.partialApplyLSNAtomic.Load())
	if lsn < floor {
		if strict {
			return fmt.Errorf("%w: target %d < floor %d", queue.ErrTruncateBelowCommitted, lsn, floor)
		}
		lsn = floor
	}

	t.qmu.Lock()
	var keep *overlayRec
	r := t.overlayHead
	for r != nil && r.lsn <= lsn {
		keep = r
		r = r.next
	}
	dropFirst := r
	if keep == nil {
		t.overlayHead = nil
	} else {
		keep.next = nil
	}
	t.overlayTail = keep
	for n := len(t.pendingCancels); n > 0 && t.pendingCancels[n-1].lsn > lsn; n-- {
		t.pendingCancels = t.pendingCancels[:n-1]
	}

	for {
		cur := t.lastLSN.Load()
		if cur <= lsn || t.lastLSN.CompareAndSwap(cur, lsn) {
			break
		}
	}
	for {
		c := t.committed.Load()
		if c <= lsn || t.committed.CompareAndSwap(c, lsn) {
			break
		}
	}
	for {
		mp := t.maxStagedParkLSN.Load()
		if mp <= lsn || t.maxStagedParkLSN.CompareAndSwap(mp, lsn) {
			break
		}
	}
	t.qmu.Unlock()

	// Release dropped uncommitted records and clear any pending claim reservations
	// staged at LSN > lsn.
	for p := dropFirst; p != nil; {
		next := p.next
		p.next = nil
		t.releaseOverlayReserved(p)
		t.releaseOverlayRec(p)
		p = next
	}
	t.clearPendingAboveLSN(lsn)
	t.truncatePendingColdOpsLocked(lsn)
	return nil
}

// SetPersistedCommitLSN monotonically raises the persisted-commit LSN barrier.
// All cold spills, flushes, and 0x13 checkpoints strictly gate on
// lsn <= persistedCommitLSN.
func (t *Table) SetPersistedCommitLSN(lsn uint64) {
	for {
		cur := t.persistedCommitLSN.Load()
		if lsn <= cur || t.persistedCommitLSN.CompareAndSwap(cur, lsn) {
			break
		}
	}
	t.tryDrainPendingColdOps()
}

// drainCommittedLocked pops committed overlay records up to target from the
// overlay list and applies their mutations to volatile DRAM. Caller locks cmu.
//
// If applying a record returns a non-nil infrastructure error (e.g.,
// ErrArenaFull), that record and all subsequent records are re-attached at the
// head of the overlay list and appliedLSN is NOT advanced, preserving 100% WAL
// replayability.
func (t *Table) drainCommittedLocked(target uint64) error {
	_, err := t.drainCommittedWithModeLocked(target, applyForceNormal)
	return err
}

const maxApplyColdBatchRecords = 64

type applyBatchRec struct {
	rec      *overlayRec
	mutStart int
	mutEnd   int
}

type applyBatchScratch struct {
	recs         []applyBatchRec
	muts         []Mutation
	needItems    []queue.ItemKey
	seenItems    map[queue.ItemKey]struct{}
	needPayloads map[queue.ItemKey]struct{}
}

func (s *applyBatchScratch) reset() {
	clear(s.recs)
	s.recs = s.recs[:0]
	clear(s.muts)
	s.muts = s.muts[:0]
	s.needItems = s.needItems[:0]
	clear(s.seenItems)
	clear(s.needPayloads)
}

var applyBatchScratchPool = sync.Pool{
	New: func() any {
		return &applyBatchScratch{
			recs:         make([]applyBatchRec, 0, maxApplyColdBatchRecords),
			muts:         make([]Mutation, 0, maxApplyColdBatchRecords),
			needItems:    make([]queue.ItemKey, 0, maxApplyColdBatchRecords),
			seenItems:    make(map[queue.ItemKey]struct{}, maxApplyColdBatchRecords),
			needPayloads: make(map[queue.ItemKey]struct{}, 8),
		}
	},
}

func getApplyBatchScratch() *applyBatchScratch {
	s := applyBatchScratchPool.Get().(*applyBatchScratch)
	s.reset()
	return s
}

func putApplyBatchScratch(s *applyBatchScratch) {
	s.reset()
	if cap(s.muts) > 4096 || cap(s.needItems) > 4096 {
		return
	}
	applyBatchScratchPool.Put(s)
}

func isBatchCoalesceSafeOp(op Op) bool {
	switch op {
	case OpEnqueue, OpSetScopePriority, OpClaim, OpExtendLease, OpAckLease:
		return true
	default:
		return false
	}
}

func (t *Table) drainCommittedWithModeLocked(target uint64, mode applyForceMode) (bool, error) {
	for t.applyDraining || t.applyQuiesceWaiters > 0 {
		if t.closed.Load() {
			return false, queue.ErrClosed
		}
		t.applyCond.Wait()
	}
	if t.closed.Load() {
		return false, queue.ErrClosed
	}
	t.applyDraining = true
	var batchScratch *applyBatchScratch
	defer func() {
		if batchScratch != nil {
			putApplyBatchScratch(batchScratch)
		}
		t.applyForceArena = false
		t.applyDraining = false
		t.applyCond.Broadcast()
	}()

	appliedAny := false
	for {
		t.qmu.Lock()
		if t.overlayHead == nil || t.overlayHead.lsn > target {
			t.qmu.Unlock()
			return appliedAny, nil
		}
		first := t.overlayHead
		last := first
		if mode != applyForceOne {
			for last.next != nil && last.next.lsn <= target {
				last = last.next
			}
		}
		t.overlayHead = last.next
		if t.overlayHead == nil {
			t.overlayTail = nil
		}
		last.next = nil
		t.qmu.Unlock()

		reattach := func(cur *overlayRec) {
			t.qmu.Lock()
			if t.overlayHead == nil {
				t.overlayHead = cur
				t.overlayTail = last
			} else {
				last.next = t.overlayHead
				t.overlayHead = cur
			}
			t.qmu.Unlock()
		}

		for r := first; r != nil; {
			// When cold items exist and multiple committed records are queued,
			// coalesce cold lookups across a contiguous batch window of
			// hot-path records into a single cmu unlock + resolveApplyColdOffLock
			// call (backed by ColdIndex.GetItemsBatch). Any concurrent spill,
			// ownership change, quiesce, or stale cache cleanly falls back to
			// the single-record resolve+retry path starting at the exact
			// affected record.
			if mode != applyForceOne &&
				r.next != nil &&
				t.coldIdx != nil &&
				t.coldItemCount.Load() > 0 &&
				t.applyQuiesceWaiters == 0 {
				runOwnerSeqBefore := t.runOwnerSeq.Load()
				if runOwnerSeqBefore&1 == 0 {
					if batchScratch == nil {
						batchScratch = getApplyBatchScratch()
					} else {
						batchScratch.reset()
					}
					spillSeqBefore := t.coldSpillSeq.Load()
					ownerSeqBefore := t.ptrOwnerSeq.Load()
					hasEvictedRuns := t.evictedRunCount.Load() > 0
					recordsWithNeeds := 0
					for cur := r; cur != nil && len(batchScratch.recs) < maxApplyColdBatchRecords; cur = cur.next {
						if cur.resumeIdx > 0 {
							break
						}
						mutStart := len(batchScratch.muts)
						decoded, decErr := DecodeMutations(batchScratch.muts, cur.payload)
						if decErr != nil {
							break
						}
						batchScratch.muts = decoded
						curMuts := batchScratch.muts[mutStart:]
						safe := true
						for i := range curMuts {
							m := &curMuts[i]
							if !isBatchCoalesceSafeOp(m.Op) || t.isWideColdCancelMutation(m) {
								safe = false
								break
							}
							// When evicted runs exist, OpExtendLease / OpAckLease inspect
							// t.inProg.Get(ItemIDHash) during collectApplyColdRunNeedsLocked.
							// If an earlier record in this window (e.g. provisional OpClaim)
							// will insert ItemIDHash into t.inProg, inspecting before apply
							// would miss the evicted run and cause split-brain hydration.
							if hasEvictedRuns && (m.Op == OpExtendLease || m.Op == OpAckLease) {
								if _, inProg := t.inProg.Get(m.ItemIDHash); !inProg {
									safe = false
									break
								}
							}
						}
						if !safe {
							clear(batchScratch.muts[mutStart:])
							batchScratch.muts = batchScratch.muts[:mutStart]
							break
						}
						if len(curMuts) > 0 {
							runNeeds := t.collectApplyColdRunNeedsLocked(curMuts)
							if !runNeeds.isEmpty() {
								clear(batchScratch.muts[mutStart:])
								batchScratch.muts = batchScratch.muts[:mutStart]
								break
							}
							needItems, needPayloads, needPtrs := t.collectApplyColdNeedsLocked(curMuts)
							if len(needPtrs) > 0 {
								clear(batchScratch.muts[mutStart:])
								batchScratch.muts = batchScratch.muts[:mutStart]
								break
							}
							if len(needItems) > 0 {
								recordsWithNeeds++
								for _, k := range needItems {
									if _, dup := batchScratch.seenItems[k]; !dup {
										batchScratch.seenItems[k] = struct{}{}
										batchScratch.needItems = append(batchScratch.needItems, k)
									}
								}
								for k := range needPayloads {
									batchScratch.needPayloads[k] = struct{}{}
								}
							}
						}
						batchScratch.recs = append(batchScratch.recs, applyBatchRec{
							rec:      cur,
							mutStart: mutStart,
							mutEnd:   len(batchScratch.muts),
						})
					}

					if len(batchScratch.recs) >= 2 && recordsWithNeeds >= 2 {
						var needPayloadsArg map[queue.ItemKey]struct{}
						if len(batchScratch.needPayloads) > 0 {
							needPayloadsArg = batchScratch.needPayloads
						}
						t.cmu.Unlock()
						resolved, rErr := t.resolveApplyColdOffLock(batchScratch.needItems, needPayloadsArg, nil)
						t.cmu.Lock()
						if t.closed.Load() {
							batchScratch.reset()
							reattach(r)
							return appliedAny, queue.ErrClosed
						}
						if t.applyQuiesceWaiters > 0 {
							batchScratch.reset()
							reattach(r)
							return appliedAny, errApplyQuiesced
						}
						batchValid := false
						if rErr == nil {
							curMax, curAborted := t.coldIdxReadState()
							if curMax == resolved.maxValid &&
								epochRangesEqual(curAborted, resolved.aborted) &&
								resolved.ownerSeq == ownerSeqBefore &&
								resolved.runOwnerSeq == runOwnerSeqBefore &&
								resolved.spillSeq == spillSeqBefore &&
								t.ptrOwnerSeq.Load() == ownerSeqBefore &&
								t.runOwnerSeq.Load() == runOwnerSeqBefore &&
								t.coldSpillSeq.Load() == spillSeqBefore {
								batchValid = true
							}
						}
						if batchValid {
							batchCache := resolved
							fellBack := false
							for i := range batchScratch.recs {
								br := batchScratch.recs[i]
								rec := br.rec
								recNext := rec.next
								if i > 0 {
									if t.closed.Load() {
										batchScratch.reset()
										reattach(rec)
										return appliedAny, queue.ErrClosed
									}
									curMax, curAborted := t.coldIdxReadState()
									if curMax != batchCache.maxValid ||
										!epochRangesEqual(curAborted, batchCache.aborted) ||
										t.coldSpillSeq.Load() != batchCache.spillSeq ||
										t.ptrOwnerSeq.Load() != batchCache.ownerSeq ||
										t.runOwnerSeq.Load() != batchCache.runOwnerSeq {
										r = rec
										fellBack = true
										break
									}
								}
								rec.next = nil
								recMuts := batchScratch.muts[br.mutStart:br.mutEnd]
								t.applyForceArena = mode == applyForceAll || mode == applyForceOne || rec.lsn <= t.arenaShrinkBarrierLSN.Load()
								out := rec.partialOut
								if out != nil {
									out.err = nil
								}
								out, nextIdx, applyErr := t.applyRecordLockedFrom(rec.lsn, recMuts, 0, out, rec.hasCaller, rec, &batchCache)
								t.applyForceArena = false
								if errors.Is(applyErr, errApplyColdCacheStale) {
									if nextIdx > 0 {
										rec.resumeIdx = nextIdx
										if out != nil {
											out.err = nil
										}
										rec.partialOut = out
										t.setPartialApplyLSNLocked(rec.lsn)
									}
									rec.next = recNext
									r = rec
									fellBack = true
									break
								}
								if applyErr != nil {
									rec.resumeIdx = nextIdx
									if nextIdx > 0 {
										if out != nil {
											out.err = nil
										}
										rec.partialOut = out
										t.setPartialApplyLSNLocked(rec.lsn)
									}
									errCopy := applyErr
									if rec.hasCaller {
										rec.retryErr.Store(&errCopy)
									}
									t.lastApplyErr.Store(&errCopy)
									rec.next = recNext
									batchScratch.reset()
									reattach(rec)
									return appliedAny, applyErr
								}
								rec.resumeIdx = 0
								rec.partialOut = nil
								t.setPartialApplyLSNLocked(0)
								t.lastApplyErr.Store(nil)
								if rec.hasCaller {
									if out == nil {
										out = &applyOutcome{}
									}
									rec.outcome.Store(out)
								}
								if rec.lsn > t.appliedLSN.Load() {
									t.appliedLSN.Store(rec.lsn)
								}
								appliedAny = true
								t.releaseOverlayReserved(rec)
								t.releaseOverlayRec(rec)
								r = recNext
							}
							batchScratch.reset()
							if !fellBack {
								continue
							}
						} else {
							batchScratch.reset()
						}
					} else {
						batchScratch.reset()
					}
				}
			}

			next := r.next
			r.next = nil
			muts, decErr := DecodeMutations(t.applyDecode[:0], r.payload)
			if decErr != nil {
				errCopy := decErr
				if r.hasCaller {
					r.retryErr.Store(&errCopy)
				}
				t.lastApplyErr.Store(&errCopy)
				// Re-attach r..last at the front of the overlay so a corrupt
				// replicated record is never silently skipped and appliedLSN
				// never advances past it.
				r.next = next
				reattach(r)
				return appliedAny, decErr
			}
			t.applyDecode = muts
			t.applyForceArena = mode == applyForceAll || mode == applyForceOne || r.lsn <= t.arenaShrinkBarrierLSN.Load()

			// Pre-resolve any ColdIndex lookups strictly OFF cmu, st.mu, and
			// trackerMu, then revalidate epoch/ownership/spill consistency under
			// cmu before mutating state. If an off-cmu spill or ownership move
			// races before apply mutates a mutation (including later OpClaims in
			// a multi-claim batch), applyRecordLockedFrom returns
			// (out, resumeIdx, errApplyColdCacheStale) so we resume cleanly at
			// resumeIdx without re-applying earlier mutations. Once a mid-record
			// resume occurs (or optimistic retries contend), acquire coldGateMu
			// strictly off cmu (rank 17 -> 18) to quiesce spills/evictions across
			// resolution + apply so completion is guaranteed without livelock.
			out := r.partialOut
			if out != nil {
				out.err = nil
			}
			var applyErr error
			resumeIdx := r.resumeIdx
			if resumeIdx > 0 {
				t.setPartialApplyLSNLocked(r.lsn)
			}
			const maxOptimisticRetries = 4
			quiesced := false
			for resumeIdx < len(muts) {
				if t.isWideColdCancelMutation(&muts[resumeIdx]) {
					q, wErr := t.executeWideColdCancelLocked(r, &muts[resumeIdx], resumeIdx)
					if q {
						quiesced = true
						break
					}
					if wErr != nil {
						applyErr = wErr
						break
					}
					if muts[resumeIdx].NowMS > 0 {
						t.advanceLastAppliedNowMS(muts[resumeIdx].NowMS)
					}
					resumeIdx++
					if resumeIdx < len(muts) {
						t.setPartialApplyLSNLocked(r.lsn)
					}
					continue
				}

				// Slice up to the next wide cold cancel mutation (if any) so
				// normal records with zero wide cancels execute as one slice.
				sliceEnd := len(muts)
				for k := resumeIdx + 1; k < len(muts); k++ {
					if t.isWideColdCancelMutation(&muts[k]) {
						sliceEnd = k
						break
					}
				}
				subMuts := muts[:sliceEnd]

				for attempt := 0; ; attempt++ {
					if out != nil {
						out.err = nil
					}
					runOwnerSeqCheck := t.runOwnerSeq.Load()
					if resumeIdx > 0 || attempt >= maxOptimisticRetries || runOwnerSeqCheck&1 != 0 {
						t.cmu.Unlock()
						t.coldGateMu.Lock()
						t.cmu.Lock()
						if t.closed.Load() {
							t.coldGateMu.Unlock()
							applyErr = queue.ErrClosed
							break
						}
						spillSeqBefore := t.coldSpillSeq.Load()
						ownerSeqBefore := t.ptrOwnerSeq.Load()
						runOwnerSeqBefore := t.runOwnerSeq.Load()
						needItems, needPayloads, needPtrs := t.collectApplyColdNeedsLocked(subMuts[resumeIdx:])
						runNeeds := t.collectApplyColdRunNeedsLocked(subMuts[resumeIdx:])
						var coldCache applyColdCache
						if len(needItems) == 0 && len(needPtrs) == 0 && runNeeds.isEmpty() {
							coldCache = applyColdCache{
								ownerSeq:      ownerSeqBefore,
								runOwnerSeq:   runOwnerSeqBefore,
								spillSeq:      spillSeqBefore,
								underColdGate: true,
							}
						} else {
							t.cmu.Unlock()
							var resolved applyColdCache
							var rErr error
							if len(needItems) > 0 || len(needPtrs) > 0 {
								resolved, rErr = t.resolveApplyColdOffLock(needItems, needPayloads, needPtrs)
							} else {
								maxValid, aborted := t.coldIdxReadState()
								resolved = applyColdCache{
									maxValid:    maxValid,
									aborted:     aborted,
									ownerSeq:    ownerSeqBefore,
									runOwnerSeq: runOwnerSeqBefore,
									spillSeq:    spillSeqBefore,
								}
							}
							resolved.underColdGate = true
							if rErr == nil && !runNeeds.isEmpty() {
								rErr = t.resolveAndHydrateApplyColdRunsUnderColdGateLocked(runNeeds, &resolved)
							}
							t.cmu.Lock()
							if t.closed.Load() {
								t.coldGateMu.Unlock()
								applyErr = queue.ErrClosed
								break
							}
							if rErr != nil {
								t.coldGateMu.Unlock()
								applyErr = rErr
								break
							}
							coldCache = resolved
						}
						var nextIdx int
						out, nextIdx, applyErr = t.applyRecordLockedFrom(r.lsn, subMuts, resumeIdx, out, r.hasCaller, r, &coldCache)
						if applyErr != nil && nextIdx > resumeIdx {
							resumeIdx = nextIdx
						}
						if applyErr != nil && resumeIdx > 0 {
							t.setPartialApplyLSNLocked(r.lsn)
						}
						t.coldGateMu.Unlock()
						if errors.Is(applyErr, errApplyColdCacheStale) {
							continue
						}
						break
					}

					var coldCache applyColdCache
					var preErr error
					spillSeqBefore := t.coldSpillSeq.Load()
					ownerSeqBefore := t.ptrOwnerSeq.Load()
					runOwnerSeqBefore := runOwnerSeqCheck
					needItems, needPayloads, needPtrs := t.collectApplyColdNeedsLocked(subMuts[resumeIdx:])
					runNeeds := t.collectApplyColdRunNeedsLocked(subMuts[resumeIdx:])
					if len(needItems) == 0 && len(needPtrs) == 0 && runNeeds.isEmpty() {
						coldCache = applyColdCache{
							ownerSeq:    ownerSeqBefore,
							runOwnerSeq: runOwnerSeqBefore,
							spillSeq:    spillSeqBefore,
						}
					} else {
						t.cmu.Unlock()
						var resolved applyColdCache
						var rErr error
						if len(needItems) > 0 || len(needPtrs) > 0 {
							resolved, rErr = t.resolveApplyColdOffLock(needItems, needPayloads, needPtrs)
						} else {
							maxValid, aborted := t.coldIdxReadState()
							resolved = applyColdCache{
								maxValid:    maxValid,
								aborted:     aborted,
								ownerSeq:    ownerSeqBefore,
								runOwnerSeq: runOwnerSeqBefore,
								spillSeq:    spillSeqBefore,
							}
						}
						var needsGate bool
						var pendingHits map[queue.ItemKey]struct{}
						if rErr == nil && !runNeeds.isEmpty() {
							needsGate, pendingHits, rErr = t.probeApplyColdRunNeedsOffLock(runNeeds)
						}
						t.cmu.Lock()
						if t.closed.Load() {
							preErr = queue.ErrClosed
						} else if rErr != nil {
							preErr = rErr
						} else if needsGate {
							// Cold run or pending finalize hit requires hydration under coldGateMu.
							attempt = maxOptimisticRetries - 1
							continue
						} else {
							curMax, curAborted := t.coldIdxReadState()
							if curMax != resolved.maxValid ||
								!epochRangesEqual(curAborted, resolved.aborted) ||
								resolved.ownerSeq != ownerSeqBefore ||
								resolved.runOwnerSeq != runOwnerSeqBefore ||
								resolved.spillSeq != spillSeqBefore ||
								t.ptrOwnerSeq.Load() != ownerSeqBefore ||
								t.runOwnerSeq.Load() != runOwnerSeqBefore ||
								t.coldSpillSeq.Load() != spillSeqBefore {
								continue
							}
							if len(pendingHits) > 0 {
								resolved.pendingFinKeys = pendingHits
							}
							coldCache = resolved
						}
					}

					if preErr != nil {
						applyErr = preErr
						break
					}
					var nextIdx int
					out, nextIdx, applyErr = t.applyRecordLockedFrom(r.lsn, subMuts, resumeIdx, out, r.hasCaller, r, &coldCache)
					if applyErr != nil && nextIdx > resumeIdx {
						resumeIdx = nextIdx
					}
					if applyErr != nil && resumeIdx > 0 {
						t.setPartialApplyLSNLocked(r.lsn)
					}
					if errors.Is(applyErr, errApplyColdCacheStale) {
						continue
					}
					break
				}
				if applyErr != nil {
					break
				}
				resumeIdx = sliceEnd
				if resumeIdx < len(muts) {
					t.setPartialApplyLSNLocked(r.lsn)
				}
			}
			clear(muts)
			t.applyForceArena = false
			if quiesced {
				r.resumeIdx = resumeIdx
				if resumeIdx > 0 {
					if out != nil {
						out.err = nil
					}
					r.partialOut = out
					t.setPartialApplyLSNLocked(r.lsn)
				}
				r.next = next
				reattach(r)
				return appliedAny, errApplyQuiesced
			}
			if applyErr != nil {
				r.resumeIdx = resumeIdx
				if resumeIdx > 0 {
					if out != nil {
						out.err = nil
					}
					r.partialOut = out
					t.setPartialApplyLSNLocked(r.lsn)
				}
				errCopy := applyErr
				if r.hasCaller {
					// a retry can change partialOut while the caller reads this error.
					r.retryErr.Store(&errCopy)
				}
				t.lastApplyErr.Store(&errCopy)
				// Re-attach r..last at the front of the overlay so a later
				// Apply / AdvanceCommit retries them in exact LSN order.
				r.next = next
				reattach(r)
				return appliedAny, applyErr
			}
			r.resumeIdx = 0
			r.partialOut = nil
			t.setPartialApplyLSNLocked(0)
			t.lastApplyErr.Store(nil)
			if r.hasCaller {
				if out == nil {
					out = &applyOutcome{}
				}
				r.outcome.Store(out)
			}
			if r.lsn > t.appliedLSN.Load() {
				t.appliedLSN.Store(r.lsn)
			}
			appliedAny = true
			t.releaseOverlayReserved(r)
			t.releaseOverlayRec(r)
			if mode == applyForceOne {
				return true, nil
			}
			r = next
		}
		// later WAL records have higher LSNs.  once apply reaches the
		// target it can return without waiting for another append.
		if t.appliedLSN.Load() >= target {
			return appliedAny, nil
		}
	}
}
