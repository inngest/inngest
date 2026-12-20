package cluster

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/storemetrics"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/inngest/inngest/pkg/telemetry/metrics"
)

// isFollowerClosedErr reports a store or WAL that closed for a clean shutdown.
// a record that is in the WAL and not applied is applied on replay after the
// next open, so this error must never set the divergence flag.
func isFollowerClosedErr(err error) bool {
	return errors.Is(err, engine.ErrEngineClosed) ||
		errors.Is(err, stqueue.ErrClosed) ||
		errors.Is(err, ErrReplicaClosed) ||
		errors.Is(err, wal.ErrWALClosed)
}

// isFollowerFencedErr reports a role-transition fence (e.g. promotion or
// demotion fence) that superseded an in-flight off-mutex completion without
// indicating WAL/memory divergence. Catchup-required errors are excluded.
func isFollowerFencedErr(err error) bool {
	if err == nil || errors.Is(err, shard.ErrNeedsCatchup) || errors.Is(err, ErrNeedCatchup) {
		return false
	}
	return errors.Is(err, shard.ErrFenced) ||
		errors.Is(err, engine.ErrFenced) ||
		errors.Is(err, stqueue.ErrFenced)
}

// asOverloadError extracts a typed *shard.OverloadError from err, mapping
// exported KV, Queue, and Idempotency overload sentinels onto their exact
// shard.OverloadReason without error-text matching.
func asOverloadError(err error) (*shard.OverloadError, bool) {
	if err == nil {
		return nil, false
	}
	if oe, ok := shard.IsOverload(err); ok {
		return oe, true
	}
	switch {
	case errors.Is(err, kvstore.ErrOverlayFull),
		errors.Is(err, stqueue.ErrOverlayFull),
		errors.Is(err, ErrIdemOverlayFull):
		return &shard.OverloadError{Reason: shard.OverloadOverlayBudget, Err: err}, true
	case errors.Is(err, stqueue.ErrArenaFull):
		return &shard.OverloadError{Reason: shard.OverloadArenaMemory, Err: err}, true
	default:
		return nil, false
	}
}

// followerStore is the minimal replication apply interface shared by
// *engine.Engine and *IdemStore.
type followerStore interface {
	ApplyReplicated(recs []wal.Record) error
	ApplyReplicatedWithCommit(recs []wal.Record, leaderCommittedLSN uint64) error
	FlushPendingReplicated() error
	TruncateUnappliedSuffix(anchorLSN, anchorTerm, anchorHash uint64) error
	WALState() (term, durableLSN, stagedLSN, prefixHash uint64)
	AppliedLSN() uint64
	CommittedLSN() uint64
	SetCommittedLSN(lsn uint64)
}

// stagedFollowerStore is optionally implemented by follower stores backed by
// shard.Runtime so Follower.HandleBatchWithToken can release f.mu (and
// Runtime.applyMu) while waiting for WAL.WaitDurable and post-durable commit
// completion. Concurrent pipelined same-term batches then stage into the WAL
// without serializing behind the previous batch's fsync and coalesce into
// shared WAL group-commit fsyncs.
type stagedFollowerStore interface {
	StageReplicated(recs []wal.Record) (shard.ReplicatedStage, error)
	WaitReplicatedDurable(stage shard.ReplicatedStage) error
	CompleteReplicatedWithCommit(stage shard.ReplicatedStage, leaderCommittedLSN uint64) error
}

type inFlightReplBatch struct {
	records    []wal.Record
	lastLSN    uint64
	lastTerm   uint64
	lastHash   uint64
	batchTerm  uint64
	batchEpoch uint64
}

const (
	followerHistoryLimit           = 4096
	followerAnchorRingLimit        = 128
	followerAckAnchorsMax          = 32
	defaultFollowerReorderWait     = 50 * time.Millisecond
	defaultFollowerBulkReorderWait = 300 * time.Millisecond
	maxFollowerReorderGapLSN       = 4096
)

type appliedMeta struct {
	term       uint64
	prefixHash uint64
}

// Follower handles inbound ReplBatchMsg frames on a follower replica, enforcing
// shard, term, LSN contiguity, and rolling PrefixHash integrity before applying
// mutations to the local shard store.
type Follower struct {
	shardID     uint32
	clock       sys.Clock
	store       followerStore
	stagedStore stagedFollowerStore

	mu            sync.Mutex
	logger        *slog.Logger
	shardKind     ShardKind
	wal           *wal.WAL
	warnDiv       storemetrics.WarnLimiter
	epoch         uint64
	term          uint64
	lastTerm      uint64
	durableLSN    uint64
	appliedLSN    uint64
	prefixHash    uint64
	needsCatchup  bool
	gapReported   bool
	applyDiverged bool
	truncating    bool
	abortGen      uint64
	orderWaitCh   chan struct{}

	// Pipelined off-mutex WAL durability state (guarded by f.mu).
	// When inFlightDurable == 0:
	//   stagedLSN == durableLSN, stagedTerm == lastTerm, stagedPrefixHash == prefixHash,
	//   inFlightWaitFailed == false, len(inFlightBatches) == 0.
	// When inFlightDurable > 0:
	//   stagedLSN >= durableLSN tracks the tip of WAL-staged (not yet durable)
	//   same-term batches; durableLSN/prefixHash/recentHistory/recentAnchors
	//   and atomic mirrors ONLY reflect actually fsync-durable records.
	inFlightDurable        int
	inFlightBarrierWaiters int
	exclusiveHolders       int
	inFlightWaitCh         chan struct{}
	inFlightWaitFailed     bool
	inFlightFailGen        uint64
	stagedLSN              uint64
	stagedTerm             uint64
	stagedPrefixHash       uint64
	inFlightBatches        []inFlightReplBatch
	// applyLatMu is a leaf mutex for applyLat.  ReportStats and
	// RecordApplyLatency then do not wait for f.mu during a WAL fsync or a
	// suffix truncation.
	applyLatMu              sync.Mutex
	applyLat                *latencyWindow
	recentHistory           map[uint64]appliedMeta
	historyRing             []uint64
	historyNext             int
	recentAnchors           []LogAnchor
	truncateAppliedFallback func(anchorLSN, anchorTerm, anchorHash uint64) error

	// verifiedLSN is the last local WAL LSN that matched a record or a
	// truncation anchor sent by the primary of verifiedTerm.  the store commit
	// point never passes it, so a newer primary's committed LSN never commits
	// diverged records that an older primary left in the local WAL.
	verifiedTerm uint64
	verifiedLSN  uint64

	// lock-free mirrors published with mu locked so BuildReport and hot-path
	// queries never contend with HandleBatch or suffix truncation.
	atomicLastTerm      atomic.Uint64
	atomicDurableLSN    atomic.Uint64
	atomicAppliedLSN    atomic.Uint64
	atomicPrefixHash    atomic.Uint64
	atomicNeedsCatchup  atomic.Bool
	atomicApplyDiverged atomic.Bool
	atomicAbortGen      atomic.Uint64

	// atomicLeaderCommitted is the highest LeaderCommittedLSN of a batch or a
	// heartbeat from a primary of the current term, and leaderCommittedTerm is
	// that term.  a higher term sets it back to zero.  the node compares it
	// with the durable LSN to find a follower that the primary does not feed.
	atomicLeaderCommitted atomic.Uint64
	leaderCommittedTerm   uint64
	// atomicStalled is the LSN-gap latch that MarkStalled sets.  every place
	// that clears needsCatchup clears it too.
	atomicStalled atomic.Bool
	// atomicEmptyDiskLatch is true when SetEmptyDiskNeedsCatchup set the
	// current divergence latch.  every other set or clear of applyDiverged
	// clears it.  only this latch can be cleared to promote after a forced
	// election with data loss.
	atomicEmptyDiskLatch atomic.Bool
}

func (f *Follower) syncAtomicsLocked() {
	f.atomicLastTerm.Store(f.lastTerm)
	f.atomicDurableLSN.Store(f.durableLSN)
	f.atomicAppliedLSN.Store(f.appliedLSN)
	f.atomicPrefixHash.Store(f.prefixHash)
	f.atomicNeedsCatchup.Store(f.needsCatchup)
	f.atomicApplyDiverged.Store(f.applyDiverged)
}

func (f *Follower) notifyOrderWaitersLocked() {
	if f.orderWaitCh != nil {
		close(f.orderWaitCh)
		f.orderWaitCh = make(chan struct{})
	}
}

func (f *Follower) notifyInFlightWaitersLocked() {
	if f.inFlightWaitCh != nil {
		close(f.inFlightWaitCh)
		f.inFlightWaitCh = make(chan struct{})
	}
}

func (f *Follower) finishInFlightIfEmptyLocked() {
	if f.inFlightDurable != 0 {
		return
	}
	if len(f.inFlightBatches) > 0 {
		clear(f.inFlightBatches)
		f.inFlightBatches = f.inFlightBatches[:0]
	}
	f.stagedLSN = f.durableLSN
	f.stagedTerm = f.lastTerm
	f.stagedPrefixHash = f.prefixHash
	f.inFlightWaitFailed = false
	f.notifyInFlightWaitersLocked()
}

func (f *Follower) waitInFlightDurableNoCtxLocked() {
	if f.inFlightDurable == 0 {
		return
	}
	f.inFlightBarrierWaiters++
	defer func() {
		f.inFlightBarrierWaiters--
		if f.inFlightBarrierWaiters == 0 {
			f.notifyOrderWaitersLocked()
		}
	}()
	for f.inFlightDurable > 0 {
		if f.inFlightWaitCh == nil {
			f.inFlightWaitCh = make(chan struct{})
		}
		ch := f.inFlightWaitCh
		f.mu.Unlock()
		<-ch
		f.mu.Lock()
	}
}

// DrainInFlightDurable waits until all in-flight off-mutex WAL durability
// waits have completed.
func (f *Follower) DrainInFlightDurable() {
	f.mu.Lock()
	f.waitInFlightDurableNoCtxLocked()
	f.mu.Unlock()
}

// RunExclusive drains all in-flight off-mutex WAL durability waits (and any
// prior RunExclusive holder), blocks new HandleBatchWithToken calls while fn
// executes off f.mu (preventing concurrent WAL/staging mutations during
// demotion rebuilds or resets), and then clears the barrier and wakes waiters.
func (f *Follower) RunExclusive(fn func()) {
	f.mu.Lock()
	if f.inFlightDurable > 0 || f.exclusiveHolders > 0 {
		f.inFlightBarrierWaiters++
		for f.inFlightDurable > 0 || f.exclusiveHolders > 0 {
			if f.inFlightWaitCh == nil {
				f.inFlightWaitCh = make(chan struct{})
			}
			ch := f.inFlightWaitCh
			f.mu.Unlock()
			<-ch
			f.mu.Lock()
		}
		f.inFlightBarrierWaiters--
	}
	f.exclusiveHolders++
	f.notifyOrderWaitersLocked()
	func() {
		f.mu.Unlock()
		defer func() {
			f.mu.Lock()
			f.exclusiveHolders--
			f.notifyOrderWaitersLocked()
			if f.exclusiveHolders == 0 {
				f.notifyInFlightWaitersLocked()
			}
			f.mu.Unlock()
		}()
		if fn != nil {
			fn()
		}
	}()
}

func (f *Follower) waitInFlightDurableLocked(ctx context.Context, abortToken uint64) (ReplAckMsg, bool) {
	if f.inFlightDurable == 0 {
		return ReplAckMsg{}, false
	}
	var ctxDone <-chan struct{}
	if ctx != nil {
		ctxDone = ctx.Done()
	}
	f.inFlightBarrierWaiters++
	defer func() {
		f.inFlightBarrierWaiters--
		if f.inFlightBarrierWaiters == 0 {
			f.notifyOrderWaitersLocked()
		}
	}()
	for f.inFlightDurable > 0 {
		if abortToken != 0 && f.abortGen != abortToken {
			return ReplAckMsg{
				ShardID:    f.shardID,
				Epoch:      f.epoch,
				Term:       f.term,
				OK:         false,
				LastTerm:   f.lastTerm,
				DurableLSN: f.durableLSN,
				AppliedLSN: f.appliedLSN,
				PrefixHash: f.prefixHash,
				ErrMsg:     "replica role changing",
			}, true
		}
		if ctx != nil && ctx.Err() != nil {
			return ReplAckMsg{
				ShardID:    f.shardID,
				Epoch:      f.epoch,
				Term:       f.term,
				OK:         false,
				LastTerm:   f.lastTerm,
				DurableLSN: f.durableLSN,
				AppliedLSN: f.appliedLSN,
				PrefixHash: f.prefixHash,
				ErrMsg:     ctx.Err().Error(),
			}, true
		}
		if f.inFlightWaitCh == nil {
			f.inFlightWaitCh = make(chan struct{})
		}
		waitCh := f.inFlightWaitCh
		f.mu.Unlock()
		var ctxCanceled bool
		select {
		case <-waitCh:
		case <-ctxDone:
			ctxCanceled = true
		}
		f.mu.Lock()
		if abortToken != 0 && f.abortGen != abortToken {
			return ReplAckMsg{
				ShardID:    f.shardID,
				Epoch:      f.epoch,
				Term:       f.term,
				OK:         false,
				LastTerm:   f.lastTerm,
				DurableLSN: f.durableLSN,
				AppliedLSN: f.appliedLSN,
				PrefixHash: f.prefixHash,
				ErrMsg:     "replica role changing",
			}, true
		}
		if ctxCanceled {
			return ReplAckMsg{
				ShardID:    f.shardID,
				Epoch:      f.epoch,
				Term:       f.term,
				OK:         false,
				LastTerm:   f.lastTerm,
				DurableLSN: f.durableLSN,
				AppliedLSN: f.appliedLSN,
				PrefixHash: f.prefixHash,
				ErrMsg:     ctx.Err().Error(),
			}, true
		}
	}
	return ReplAckMsg{}, false
}

func hasControlResetOrTrunc(shardID uint32, recs []wal.Record) bool {
	for i := range recs {
		if recs[i].ShardID == shardID && (recs[i].Type == wal.RecShardReset || recs[i].Type == wal.RecShardTruncate) {
			return true
		}
	}
	return false
}

func (f *Follower) canPipelineAppendLocked(batch ReplBatchMsg) bool {
	if f.stagedStore == nil || f.inFlightDurable == 0 || f.inFlightWaitFailed || f.inFlightBarrierWaiters > 0 {
		return false
	}
	if batch.TruncateToLSN > 0 || len(batch.Records) == 0 {
		return false
	}
	if batch.Term != f.stagedTerm {
		return false
	}
	firstLSN := batch.Records[0].LSN
	if firstLSN != f.stagedLSN+1 {
		return false
	}
	if f.stagedLSN > 0 {
		if batch.PrevLSN != f.stagedLSN || batch.PrevPrefixHash == 0 || f.stagedPrefixHash == 0 || batch.PrevPrefixHash != f.stagedPrefixHash {
			return false
		}
	}
	return !hasControlResetOrTrunc(f.shardID, batch.Records)
}

func (f *Follower) canReorderWithInFlightLocked(batch ReplBatchMsg) bool {
	if f.stagedStore == nil || f.inFlightDurable == 0 || f.inFlightWaitFailed || f.inFlightBarrierWaiters > 0 {
		return false
	}
	if batch.TruncateToLSN > 0 || len(batch.Records) == 0 {
		return false
	}
	if batch.Term != f.stagedTerm {
		return false
	}
	firstLSN := batch.Records[0].LSN
	if firstLSN <= f.stagedLSN+1 {
		return false
	}
	if firstLSN-(f.stagedLSN+1) > maxFollowerReorderGapLSN {
		return false
	}
	return !hasControlResetOrTrunc(f.shardID, batch.Records)
}

// AbortGen returns the current role-transition abort generation captured at
// Replica batch admission to bind waitForReorderLocked cancellation.
func (f *Follower) AbortGen() uint64 {
	if g := f.atomicAbortGen.Load(); g != 0 {
		return g
	}
	return 1
}

// AbortOrderWaiters bumps abortGen and wakes any goroutines parked in
// waitForReorderLocked (and immediately rejects handlers admitted under an
// earlier generation) so promotions, depositions, and catchup starts never
// block on reorder timeouts.
func (f *Follower) AbortOrderWaiters() uint64 {
	f.mu.Lock()
	if f.abortGen == 0 {
		f.abortGen = 1
	}
	f.abortGen++
	gen := f.abortGen
	f.atomicAbortGen.Store(gen)
	f.notifyOrderWaitersLocked()
	f.notifyInFlightWaitersLocked()
	f.mu.Unlock()
	return gen
}

// NewFollower creates a Follower receiver bound to store and clock.
func NewFollower(shardID uint32, store followerStore, clock sys.Clock) *Follower {
	if clock == nil {
		clock = sys.NewRealClock()
	}
	kind := ShardKindRun
	switch store.(type) {
	case *IdemStore:
		kind = ShardKindIdem
	case *KVShard, *KVGroup:
		kind = ShardKindKV
	}
	stagedStore, _ := store.(stagedFollowerStore)
	f := &Follower{
		shardID:        shardID,
		clock:          clock,
		store:          store,
		stagedStore:    stagedStore,
		shardKind:      kind,
		abortGen:       1,
		orderWaitCh:    make(chan struct{}),
		inFlightWaitCh: make(chan struct{}),
		applyLat:       newLatencyWindow(defaultLatencyWindowDuration),
		recentHistory:  make(map[uint64]appliedMeta),
	}
	f.atomicAbortGen.Store(1)
	f.SyncFromStore()
	return f
}

// SetShardKind sets the shard kind label reported in follower divergence
// telemetry and logs.
func (f *Follower) SetShardKind(kind ShardKind) {
	f.mu.Lock()
	f.shardKind = kind
	f.mu.Unlock()
}

// SetLogger injects a *slog.Logger for follower logs (nil falls back to
// slog.Default()).
func (f *Follower) SetLogger(l *slog.Logger) {
	f.mu.Lock()
	f.logger = l
	f.mu.Unlock()
}

func (f *Follower) shardKindLabelLocked() string {
	return shardKindNames[shardKindIndex(f.shardKind)]
}

func (f *Follower) clearGapLocked() {
	f.needsCatchup = false
	f.gapReported = false
	f.atomicStalled.Store(false)
}

// the oldest record in the primary's tail can change on each retry.
// count the gap once but request catchup in every reply.
func (f *Follower) lsnGapAckLocked(ctx context.Context, detail string) ReplAckMsg {
	f.needsCatchup = true
	if !f.gapReported {
		f.gapReported = true
		f.recordDivergenceLocked(ctx, "lsn_gap", detail)
	}
	return ReplAckMsg{
		ShardID:     f.shardID,
		Epoch:       f.epoch,
		Term:        f.term,
		NeedCatchup: true,
		LastTerm:    f.lastTerm,
		DurableLSN:  f.durableLSN,
		AppliedLSN:  f.appliedLSN,
		PrefixHash:  f.prefixHash,
		ErrMsg:      detail,
	}
}

func (f *Follower) recordDivergenceLocked(ctx context.Context, reason string, detail string) {
	if ctx == nil {
		ctx = context.Background()
	}
	kind := f.shardKindLabelLocked()
	metrics.IncrStatestoreFollowerDivergencesCounter(ctx, 1, metrics.CounterOpt{
		PkgName: storemetrics.PkgName,
		Tags: map[string]any{
			"shard_kind": kind,
			"reason":     reason,
		},
	})
	// a gap must not suppress the first warning about a conflicting record.
	shouldLog, consec, suppressed := true, int64(1), int64(0)
	if reason != "lsn_gap" {
		shouldLog, consec, suppressed = f.warnDiv.Fail(f.clock.MonoNow(), f.clock.Now(), errors.New(detail))
	}
	if shouldLog {
		defaultLogger(f.logger).Warn("follower: replication divergence detected",
			"shard_id", f.shardID,
			"shard_kind", kind,
			"reason", reason,
			"detail", detail,
			"term", f.term,
			"durable_lsn", f.durableLSN,
			"applied_lsn", f.appliedLSN,
			"consecutive", consec,
			"suppressed_warns", suppressed,
		)
	}
}

func (f *Follower) recordApplyDivergedLocked(ctx context.Context, stage string, err error) {
	f.applyDiverged = true
	f.atomicEmptyDiskLatch.Store(false)
	f.needsCatchup = true
	if ctx == nil {
		ctx = context.Background()
	}
	kind := f.shardKindLabelLocked()
	metrics.IncrStatestoreFollowerDivergencesCounter(ctx, 1, metrics.CounterOpt{
		PkgName: storemetrics.PkgName,
		Tags: map[string]any{
			"shard_kind": kind,
			"reason":     "apply_diverged",
		},
	})
	defaultLogger(f.logger).Error("follower: fatal apply divergence latched; full catchup required",
		"shard_id", f.shardID,
		"shard_kind", kind,
		"stage", stage,
		"err", err,
		"term", f.term,
		"last_term", f.lastTerm,
		"durable_lsn", f.durableLSN,
		"applied_lsn", f.appliedLSN,
	)
}

// SetWAL attaches the shard's WAL so overlapping replication batches and
// truncation anchor lookups can be verified against durable WAL records.
func (f *Follower) SetWAL(w *wal.WAL) {
	f.mu.Lock()
	f.waitInFlightDurableNoCtxLocked()
	f.wal = w
	f.seedAnchorsFromWALLocked()
	f.mu.Unlock()
}

// SetTruncateAppliedFallback installs the fallback invoked when an in-band
// suffix truncation targets an anchor already applied to in-memory state (for
// example after a crash/restart replayed an uncommitted suffix).
func (f *Follower) SetTruncateAppliedFallback(fn func(anchorLSN, anchorTerm, anchorHash uint64) error) {
	f.mu.Lock()
	f.truncateAppliedFallback = fn
	f.mu.Unlock()
}

func (f *Follower) recordDurableLocked(lsn, term, prefixHash uint64) {
	if lsn == 0 {
		return
	}
	if f.recentHistory == nil {
		f.recentHistory = make(map[uint64]appliedMeta)
	}
	if _, exists := f.recentHistory[lsn]; !exists {
		if len(f.historyRing) < followerHistoryLimit {
			f.historyRing = append(f.historyRing, lsn)
		} else {
			evict := f.historyRing[f.historyNext]
			delete(f.recentHistory, evict)
			f.historyRing[f.historyNext] = lsn
			f.historyNext++
			if f.historyNext >= len(f.historyRing) {
				f.historyNext = 0
			}
		}
	}
	f.recentHistory[lsn] = appliedMeta{term: term, prefixHash: prefixHash}

	anchor := LogAnchor{LSN: lsn, Term: term, PrefixHash: prefixHash}
	if n := len(f.recentAnchors); n > 0 {
		if f.recentAnchors[n-1].LSN == lsn {
			f.recentAnchors[n-1] = anchor
			return
		}
		if lsn < f.recentAnchors[n-1].LSN {
			return
		}
	}
	if len(f.recentAnchors) >= followerAnchorRingLimit {
		copy(f.recentAnchors, f.recentAnchors[1:])
		f.recentAnchors[len(f.recentAnchors)-1] = anchor
	} else {
		f.recentAnchors = append(f.recentAnchors, anchor)
	}
}

type resetAnchorWAL interface {
	ShardResetAnchor(shardID uint32) (wal.Record, bool)
}

func walShardResetAnchor(w *wal.WAL, shardID uint32) (wal.Record, bool) {
	if w == nil {
		return wal.Record{}, false
	}
	ra, ok := any(w).(resetAnchorWAL)
	if !ok {
		return wal.Record{}, false
	}
	return ra.ShardResetAnchor(shardID)
}

func (f *Follower) seedAnchorsFromWALLocked() {
	clear(f.recentHistory)
	f.historyRing = f.historyRing[:0]
	f.historyNext = 0
	f.recentAnchors = f.recentAnchors[:0]

	if f.wal != nil && f.durableLSN > 0 {
		var fromLSN uint64 = 1
		if f.durableLSN > followerAnchorRingLimit {
			fromLSN = f.durableLSN - followerAnchorRingLimit + 1
		}
		if ckpt := f.wal.Checkpoint(f.shardID); ckpt > fromLSN {
			fromLSN = ckpt
		}
		if anchor, ok := walShardResetAnchor(f.wal, f.shardID); ok && anchor.LSN > 0 && anchor.LSN <= f.durableLSN {
			if anchor.LSN+1 >= fromLSN || f.durableLSN-anchor.LSN <= followerAnchorRingLimit {
				f.recordDurableLocked(anchor.LSN, anchor.Term, anchor.PrefixHash)
			}
		}
		if fromLSN <= f.durableLSN {
			_ = f.wal.ReplayShardRange(f.shardID, fromLSN, f.durableLSN, func(rec wal.Record) error {
				if rec.Type == wal.RecShardReset {
					f.recentAnchors = f.recentAnchors[:0]
					if rec.LSN > 0 {
						f.recordDurableLocked(rec.LSN, rec.Term, rec.PrefixHash)
					}
					return nil
				}
				f.recordDurableLocked(rec.LSN, rec.Term, rec.PrefixHash)
				return nil
			})
		}
	}
	if f.durableLSN > 0 {
		if f.prefixHash == 0 {
			if hist, ok := f.recentHistory[f.durableLSN]; ok && hist.prefixHash != 0 {
				f.prefixHash = hist.prefixHash
			}
		}
		if f.prefixHash != 0 {
			f.recordDurableLocked(f.durableLSN, f.lastTerm, f.prefixHash)
		} else if _, exists := f.recentHistory[f.durableLSN]; !exists {
			f.recordDurableLocked(f.durableLSN, f.lastTerm, 0)
		}
	}
}

func (f *Follower) resolveDurablePrefixHashLocked(lsn uint64) uint64 {
	if lsn == 0 || f.wal == nil {
		return 0
	}
	var hash uint64
	err := f.wal.ReplayShardRange(f.shardID, lsn, lsn, func(r wal.Record) error {
		if r.LSN == lsn && r.PrefixHash != 0 {
			hash = r.PrefixHash
		}
		return nil
	})
	if err == nil && hash != 0 {
		return hash
	}
	if anchor, ok := walShardResetAnchor(f.wal, f.shardID); ok && anchor.LSN == lsn && anchor.PrefixHash != 0 {
		return anchor.PrefixHash
	}
	return 0
}

func (f *Follower) trimHistoryAfterLocked(anchorLSN uint64) {
	for lsn := range f.recentHistory {
		if lsn > anchorLSN {
			delete(f.recentHistory, lsn)
		}
	}
	keptRing := f.historyRing[:0]
	for _, lsn := range f.historyRing {
		if lsn <= anchorLSN {
			keptRing = append(keptRing, lsn)
		}
	}
	f.historyRing = keptRing
	if f.historyNext >= len(f.historyRing) {
		f.historyNext = 0
	}

	keptAnchors := f.recentAnchors[:0]
	for _, a := range f.recentAnchors {
		if a.LSN <= anchorLSN {
			keptAnchors = append(keptAnchors, a)
		}
	}
	f.recentAnchors = keptAnchors
	if anchorLSN > 0 {
		f.recordDurableLocked(anchorLSN, f.lastTerm, f.prefixHash)
	}
}

func (f *Follower) snapshotAnchorsLocked(maxAnchors int) []LogAnchor {
	if maxAnchors <= 0 {
		return nil
	}
	if len(f.recentAnchors) == 0 && f.durableLSN > 0 {
		f.seedAnchorsFromWALLocked()
	}

	n := len(f.recentAnchors)
	out := make([]LogAnchor, 0, min(n+1, maxAnchors))
	if n > 0 {
		if n <= maxAnchors-1 {
			for i := n - 1; i >= 0; i-- {
				out = append(out, f.recentAnchors[i])
			}
		} else {
			// Include the most recent anchors densely, then exponentially
			// stride back to the earliest retained anchor.
			dense := max(maxAnchors-8, 1)
			if dense > n {
				dense = n
			}
			for i := n - 1; i >= n-dense; i-- {
				out = append(out, f.recentAnchors[i])
			}
			idx := n - dense - 1
			step := 2
			for idx >= 0 && len(out) < maxAnchors-1 {
				out = append(out, f.recentAnchors[idx])
				if idx == 0 {
					break
				}
				if idx < step {
					idx = 0
				} else {
					idx -= step
					step *= 2
				}
			}
		}
	}

	// Include the empty-log anchor (0, 0, 0) when the log prefix down to LSN 1
	// is reachable so a primary with an empty log can truncate back to 0.
	if len(out) < maxAnchors {
		canTruncateToZero := f.durableLSN == 0
		if !canTruncateToZero && n > 0 && f.recentAnchors[0].LSN <= 1 {
			canTruncateToZero = true
		}
		if !canTruncateToZero && f.appliedLSN == 0 && (f.wal == nil || f.wal.Checkpoint(f.shardID) <= 1) {
			canTruncateToZero = true
		}
		if canTruncateToZero {
			out = append(out, LogAnchor{LSN: 0, Term: 0, PrefixHash: 0})
		}
	}
	return out
}

func (f *Follower) verifyLocalAnchorLocked(lsn, term, prefixHash uint64) bool {
	if lsn == 0 {
		return term == 0 && prefixHash == 0
	}
	if prefixHash == 0 {
		return false
	}
	if lsn == f.durableLSN {
		if f.lastTerm != 0 && term != f.lastTerm {
			return false
		}
		if f.prefixHash != 0 {
			return prefixHash == f.prefixHash
		}
		// the cached hash of the durable tip is 0.  the check goes on to recentHistory and then to the WAL.
	}
	if hist, ok := f.recentHistory[lsn]; ok {
		if hist.term != 0 && term != hist.term {
			return false
		}
		if hist.prefixHash != 0 {
			return prefixHash == hist.prefixHash
		}
		// the cached hash in recentHistory is 0.  the check goes on to the WAL.
	}
	if f.wal != nil {
		found := false
		var walRec wal.Record
		err := f.wal.ReplayShardRange(f.shardID, lsn, lsn, func(r wal.Record) error {
			if r.LSN == lsn {
				walRec = r
				found = true
			}
			return nil
		})
		if err == nil && found {
			if walRec.Term != term {
				return false
			}
			return walRec.PrefixHash != 0 && prefixHash == walRec.PrefixHash
		}
		if anchor, ok := walShardResetAnchor(f.wal, f.shardID); ok && anchor.LSN == lsn {
			if anchor.Term != term {
				return false
			}
			return anchor.PrefixHash != 0 && prefixHash == anchor.PrefixHash
		}
	}
	return false
}

func (f *Follower) needTruncateAckLocked(reason string) ReplAckMsg {
	return ReplAckMsg{
		ShardID:      f.shardID,
		Epoch:        f.epoch,
		Term:         f.term,
		OK:           false,
		NeedTruncate: true,
		LastTerm:     f.lastTerm,
		DurableLSN:   f.durableLSN,
		AppliedLSN:   f.appliedLSN,
		PrefixHash:   f.prefixHash,
		ErrMsg:       reason,
		Anchors:      f.snapshotAnchorsLocked(followerAckAnchorsMax),
	}
}

func (f *Follower) executeTruncationLocked(anchorLSN, anchorTerm, anchorHash uint64) error {
	if f.store != nil {
		if committed := f.store.CommittedLSN(); anchorLSN < committed {
			return fmt.Errorf("%w: truncate anchor lsn %d below local committed lsn %d", ErrNeedCatchup, anchorLSN, committed)
		}
		err := f.store.TruncateUnappliedSuffix(anchorLSN, anchorTerm, anchorHash)
		if errors.Is(err, engine.ErrSuffixAlreadyApplied) && f.truncateAppliedFallback != nil {
			// Release f.mu while the replica's control event loop runs WAL-first
			// truncation + RebuildFromWAL so concurrent SyncFromStore or
			// BuildReport calls never deadlock on f.mu.
			fb := f.truncateAppliedFallback
			f.truncating = true
			f.notifyOrderWaitersLocked()
			func() {
				f.mu.Unlock()
				defer func() {
					f.mu.Lock()
					f.truncating = false
				}()
				err = fb(anchorLSN, anchorTerm, anchorHash)
			}()
		}
		if err != nil {
			return err
		}
		f.appliedLSN = f.store.AppliedLSN()
	} else if f.appliedLSN > anchorLSN {
		f.appliedLSN = anchorLSN
	}
	f.durableLSN = anchorLSN
	f.lastTerm = anchorTerm
	f.prefixHash = anchorHash
	f.stagedLSN = anchorLSN
	f.stagedTerm = anchorTerm
	f.stagedPrefixHash = anchorHash
	if f.verifiedLSN > anchorLSN {
		f.verifiedLSN = anchorLSN
	}
	f.clearGapLocked()
	f.applyDiverged = false
	f.atomicEmptyDiskLatch.Store(false)
	f.trimHistoryAfterLocked(anchorLSN)
	f.syncAtomicsLocked()
	f.notifyOrderWaitersLocked()
	return nil
}

func (f *Follower) overlapPrefixAnchorVerifiedLocked(records []wal.Record, applyStart int) bool {
	if applyStart <= 0 || applyStart > len(records) {
		return false
	}
	lastOverlap := records[applyStart-1]
	if lastOverlap.LSN != f.durableLSN ||
		lastOverlap.ShardID != f.shardID ||
		lastOverlap.PrefixHash == 0 ||
		f.prefixHash == 0 ||
		lastOverlap.PrefixHash != f.prefixHash ||
		(f.lastTerm != 0 && lastOverlap.Term != f.lastTerm) {
		return false
	}
	for i := 0; i < applyStart; i++ {
		r := records[i]
		if r.ShardID != f.shardID || r.Term > lastOverlap.Term {
			return false
		}
		if i > 0 && r.LSN != records[i-1].LSN+1 {
			return false
		}
	}
	return true
}

type walRecordCheck struct {
	term       uint64
	prefixHash uint64
	found      bool
}

// a WAL reset or reclaim can remove the record before a retry arrives.
// without a matching anchor the follower must reject even an identical retry.
var errOverlapUnverified = errors.New("unable to verify overlapping record")

func (f *Follower) verifyOverlapRecordsLocked(records []wal.Record, anchorVerified bool) error {
	var missing []wal.Record
	var minMissingLSN, maxMissingLSN uint64

	// Pass 1: verify overlapping records that can be resolved in O(1) from the
	// durable tip or in-memory history, collecting records that need WAL lookup.
	for _, rec := range records {
		if rec.ShardID != f.shardID {
			return fmt.Errorf("overlap record shard mismatch: %d != %d", rec.ShardID, f.shardID)
		}
		if rec.LSN == 0 {
			if rec.PrefixHash != 0 {
				return fmt.Errorf("overlap record at lsn 0 has non-zero prefix hash 0x%x", rec.PrefixHash)
			}
			continue
		}
		if rec.PrefixHash == 0 {
			return fmt.Errorf("overlap record at lsn %d missing prefix hash", rec.LSN)
		}
		if rec.LSN == f.durableLSN {
			if f.lastTerm != 0 && rec.Term != f.lastTerm {
				return fmt.Errorf("overlap term mismatch at lsn %d: got %d, local %d", rec.LSN, rec.Term, f.lastTerm)
			}
			if f.prefixHash != 0 {
				if rec.PrefixHash != f.prefixHash {
					return fmt.Errorf("overlap prefix hash mismatch at lsn %d: got 0x%x, local 0x%x", rec.LSN, rec.PrefixHash, f.prefixHash)
				}
				continue
			}
			// the cached hash of the durable tip is 0.  the check goes on to recentHistory and then to the WAL.
		}
		if hist, ok := f.recentHistory[rec.LSN]; ok {
			if hist.term != 0 && rec.Term != hist.term {
				return fmt.Errorf("overlap term mismatch at lsn %d: got %d, local %d", rec.LSN, rec.Term, hist.term)
			}
			if hist.prefixHash != 0 {
				if rec.PrefixHash != hist.prefixHash {
					return fmt.Errorf("overlap prefix hash mismatch at lsn %d: got 0x%x, local 0x%x", rec.LSN, rec.PrefixHash, hist.prefixHash)
				}
				continue
			}
			// the cached hash in recentHistory is 0.  the check goes on to the WAL.
		}
		if rec.Term > f.lastTerm {
			return fmt.Errorf("overlap term %d exceeds local last term %d at lsn %d", rec.Term, f.lastTerm, rec.LSN)
		}
		if f.wal == nil {
			if anchorVerified {
				continue
			}
			return fmt.Errorf("%w at lsn %d against local history", errOverlapUnverified, rec.LSN)
		}
		missing = append(missing, rec)
		if rec.LSN > 0 {
			if minMissingLSN == 0 || rec.LSN < minMissingLSN {
				minMissingLSN = rec.LSN
			}
			if rec.LSN > maxMissingLSN {
				maxMissingLSN = rec.LSN
			}
		}
	}

	if len(missing) == 0 {
		return nil
	}

	// Pass 2: run at most one batched WAL range scan for all out-of-history
	// overlapping records instead of scanning the WAL once per record.
	var walMeta map[uint64]walRecordCheck
	var walErr error
	if maxMissingLSN > 0 {
		walMeta = make(map[uint64]walRecordCheck, len(missing))
		for _, rec := range missing {
			if rec.LSN > 0 {
				walMeta[rec.LSN] = walRecordCheck{}
			}
		}
		walErr = f.wal.ReplayShardRange(f.shardID, minMissingLSN, maxMissingLSN, func(r wal.Record) error {
			if _, wanted := walMeta[r.LSN]; wanted {
				walMeta[r.LSN] = walRecordCheck{
					term:       r.Term,
					prefixHash: r.PrefixHash,
					found:      true,
				}
			}
			return nil
		})
	}

	resetAnchor, hasResetAnchor := walShardResetAnchor(f.wal, f.shardID)

	for _, rec := range missing {
		if walErr == nil {
			if meta, ok := walMeta[rec.LSN]; ok && meta.found {
				if meta.term != rec.Term {
					return fmt.Errorf("overlap wal term mismatch at lsn %d: got %d, local %d", rec.LSN, rec.Term, meta.term)
				}
				if meta.prefixHash == 0 {
					return fmt.Errorf("unable to verify overlapping record at lsn %d: local wal prefix hash is zero", rec.LSN)
				}
				if rec.PrefixHash != meta.prefixHash {
					return fmt.Errorf("overlap wal prefix hash mismatch at lsn %d: got 0x%x, local 0x%x", rec.LSN, rec.PrefixHash, meta.prefixHash)
				}
				continue
			}
		}
		if hasResetAnchor && resetAnchor.LSN == rec.LSN {
			if resetAnchor.Term != rec.Term {
				return fmt.Errorf("overlap wal reset anchor term mismatch at lsn %d: got %d, local %d", rec.LSN, rec.Term, resetAnchor.Term)
			}
			if resetAnchor.PrefixHash == 0 {
				return fmt.Errorf("unable to verify overlapping record at lsn %d: local wal reset anchor prefix hash is zero", rec.LSN)
			}
			if rec.PrefixHash != resetAnchor.PrefixHash {
				return fmt.Errorf("overlap wal reset anchor prefix hash mismatch at lsn %d: got 0x%x, local 0x%x", rec.LSN, rec.PrefixHash, resetAnchor.PrefixHash)
			}
			continue
		}
		if anchorVerified {
			continue
		}
		if walErr != nil {
			return fmt.Errorf("%w at lsn %d against local history: %w", errOverlapUnverified, rec.LSN, walErr)
		}
		return fmt.Errorf("%w at lsn %d against local history", errOverlapUnverified, rec.LSN)
	}

	return nil
}

// SyncFromStore refreshes cached WAL watermarks from the backing store (for
// example after startup recovery, RebuildFromWAL, or ResetFromColdSnapshot).
func (f *Follower) SyncFromStore() {
	if f.store == nil {
		return
	}
	f.mu.Lock()
	f.waitInFlightDurableNoCtxLocked()
	term, durableLSN, stagedLSN, prefixHash := f.store.WALState()
	applied := f.store.AppliedLSN()
	if durableLSN == 0 {
		f.lastTerm = 0
	} else {
		f.lastTerm = term
	}
	if term > f.term {
		f.term = term
	}
	f.durableLSN = durableLSN
	f.appliedLSN = applied
	if durableLSN == 0 {
		f.prefixHash = 0
	} else if stagedLSN == durableLSN && prefixHash != 0 {
		f.prefixHash = prefixHash
	} else {
		f.prefixHash = f.resolveDurablePrefixHashLocked(durableLSN)
	}
	f.stagedLSN = f.durableLSN
	f.stagedTerm = f.lastTerm
	f.stagedPrefixHash = f.prefixHash
	f.clearGapLocked()
	f.applyDiverged = false
	f.atomicEmptyDiskLatch.Store(false)
	f.warnDiv.Succeed()
	f.verifiedTerm = 0
	f.verifiedLSN = 0
	f.seedAnchorsFromWALLocked()
	f.syncAtomicsLocked()
	f.notifyOrderWaitersLocked()
	f.mu.Unlock()
}

// markVerifiedLocked records that the local WAL up to lsn matches the log of
// the primary of term.
func (f *Follower) markVerifiedLocked(term, lsn uint64) {
	if term != f.verifiedTerm {
		f.verifiedTerm = term
		f.verifiedLSN = 0
	}
	f.verifiedLSN = max(f.verifiedLSN, min(lsn, f.durableLSN))
}

// prefixHashMatchesLocked reports whether the local WAL record at lsn has
// prefixHash.  the prefix hash covers every record up to lsn, so a match
// verifies the whole local prefix.
func (f *Follower) prefixHashMatchesLocked(lsn, prefixHash uint64) bool {
	if lsn == 0 || prefixHash == 0 || lsn > f.durableLSN {
		return false
	}
	if lsn == f.durableLSN && f.prefixHash != 0 {
		return f.prefixHash == prefixHash
	}
	if hist, ok := f.recentHistory[lsn]; ok && hist.prefixHash != 0 {
		return hist.prefixHash == prefixHash
	}
	if f.wal == nil {
		return false
	}
	var local uint64
	_ = f.wal.ReplayShardRange(f.shardID, lsn, lsn, func(r wal.Record) error {
		if r.LSN == lsn {
			local = r.PrefixHash
		}
		return nil
	})
	if local == 0 {
		if anchor, ok := walShardResetAnchor(f.wal, f.shardID); ok && anchor.LSN == lsn {
			local = anchor.PrefixHash
		}
	}
	return local != 0 && local == prefixHash
}

// commitLimitLocked returns the highest LSN that batch lets the store mark
// committed.  it is the primary's committed LSN, capped at the last LSN this
// follower verified against the primary of batch.Term.
func (f *Follower) commitLimitLocked(batch ReplBatchMsg) uint64 {
	if f.verifiedTerm != batch.Term {
		return 0
	}
	return min(batch.LeaderCommittedLSN, f.verifiedLSN)
}

// UpdateMembership updates the follower's expected routing table epoch and term.
func (f *Follower) UpdateMembership(epoch, term uint64) {
	f.mu.Lock()
	changed := false
	if epoch > f.epoch {
		f.epoch = epoch
		changed = true
	}
	if term > f.term {
		f.term = term
		changed = true
	}
	if term > f.leaderCommittedTerm {
		f.leaderCommittedTerm = term
		f.atomicLeaderCommitted.Store(0)
	}
	if changed {
		f.notifyOrderWaitersLocked()
	}
	f.mu.Unlock()
}

// State returns the follower's latest tracked (lastTerm, durableLSN,
// appliedLSN, prefixHash).
func (f *Follower) State() (lastTerm, durableLSN, appliedLSN, prefixHash uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastTerm, f.durableLSN, f.appliedLSN, f.prefixHash
}

// ReportStats returns a snapshot of follower watermarks, windowed apply P99
// latency, and catchup flag for BuildReport without acquiring f.mu.
func (f *Follower) ReportStats() (lastTerm, durableLSN, appliedLSN, prefixHash, applyP99US uint64, needsCatchup bool) {
	p99 := f.applyP99(f.clock.MonoNow())
	return f.atomicLastTerm.Load(),
		f.atomicDurableLSN.Load(),
		f.atomicAppliedLSN.Load(),
		f.atomicPrefixHash.Load(),
		p99,
		f.atomicNeedsCatchup.Load() || f.atomicApplyDiverged.Load() || f.atomicStalled.Load()
}

// LeaderCommittedLSN returns the highest commit point that the primary sent
// to this follower.
func (f *Follower) LeaderCommittedLSN() uint64 {
	return f.atomicLeaderCommitted.Load()
}

// NeedsCatchup reports whether the follower latched a gap or divergence
// requiring catchup. Lock-free so BuildReport and hot paths never block.
func (f *Follower) NeedsCatchup() bool {
	return f.atomicNeedsCatchup.Load() || f.atomicApplyDiverged.Load() || f.atomicStalled.Load()
}

// MarkStalled sets the LSN-gap catchup latch for a follower that the primary
// does not feed.  it does not set the divergence latch, so the catchup can be
// a delta catchup.  it does not lock f.mu, so a batch that waits on a WAL
// fsync does not block the caller.
func (f *Follower) MarkStalled() {
	f.atomicStalled.Store(true)
}

// HasFatalDivergence reports whether the follower latched an unrecoverable
// local apply divergence or explicit catchup requirement rather than a benign
// replication LSN gap.
func (f *Follower) HasFatalDivergence() bool {
	return f.atomicApplyDiverged.Load()
}

// ApplyDiverged reports whether the follower latched a fatal WAL-vs-memory
// apply divergence requiring full catchup.
func (f *Follower) ApplyDiverged() bool {
	return f.atomicApplyDiverged.Load()
}

// ClearGapNeedsCatchup clears a benign LSN-gap catchup latch when no fatal
// local divergence has been recorded.
func (f *Follower) ClearGapNeedsCatchup() {
	f.mu.Lock()
	if !f.applyDiverged {
		wasWaiting := f.needsCatchup
		f.clearGapLocked()
		if wasWaiting {
			f.atomicNeedsCatchup.Store(false)
			f.notifyOrderWaitersLocked()
		}
	}
	f.mu.Unlock()
}

// SetNeedsCatchup explicitly sets or clears the follower's catchup-required
// latch. When set to true, inbound replication batches are also rejected until
// state is rebuilt or caught up.
func (f *Follower) SetNeedsCatchup(v bool) {
	f.mu.Lock()
	f.clearGapLocked()
	f.needsCatchup = v
	f.applyDiverged = v
	f.atomicNeedsCatchup.Store(v)
	f.atomicApplyDiverged.Store(v)
	f.atomicEmptyDiskLatch.Store(false)
	f.notifyOrderWaitersLocked()
	f.mu.Unlock()
}

// SetEmptyDiskNeedsCatchup sets the same latch as SetNeedsCatchup(true) for a
// replica that starts with an empty WAL while the shard has committed
// records.  a forced election with data loss can clear only this latch, so a
// replica that diverged for another reason does not become primary.
func (f *Follower) SetEmptyDiskNeedsCatchup() {
	f.mu.Lock()
	f.needsCatchup = true
	f.atomicStalled.Store(false)
	f.applyDiverged = true
	f.atomicNeedsCatchup.Store(true)
	f.atomicApplyDiverged.Store(true)
	f.atomicEmptyDiskLatch.Store(true)
	f.notifyOrderWaitersLocked()
	f.mu.Unlock()
}

// EmptyDiskNeedsCatchup reports whether SetEmptyDiskNeedsCatchup set the
// current divergence latch.
func (f *Follower) EmptyDiskNeedsCatchup() bool {
	return f.atomicEmptyDiskLatch.Load()
}

// RecordApplyLatency records a follower apply latency sample (in microseconds)
// at nowMono.
func (f *Follower) RecordApplyLatency(nowMono time.Duration, durUS uint64) {
	f.applyLatMu.Lock()
	f.applyLat.add(nowMono, durUS)
	f.applyLatMu.Unlock()
}

// applyP99 returns the P99 apply latency of the window at nowMono.  a window
// with fewer than minSlowLatencySamples samples returns zero, as the primary
// does for FollowerAckP99US, so one slow apply does not make the follower
// slow.
func (f *Follower) applyP99(nowMono time.Duration) uint64 {
	f.applyLatMu.Lock()
	p99, n := f.applyLat.p99(nowMono)
	f.applyLatMu.Unlock()
	if n < minSlowLatencySamples {
		return 0
	}
	return p99
}

func (f *Follower) reorderTipLSNLocked() uint64 {
	if f.inFlightDurable > 0 && !f.inFlightWaitFailed && f.stagedLSN > f.durableLSN {
		return f.stagedLSN
	}
	return f.durableLSN
}

func (f *Follower) canWaitForReorderLocked(batch ReplBatchMsg, firstLSN uint64) bool {
	if batch.TruncateToLSN > 0 || len(batch.Records) == 0 {
		return false
	}
	if f.needsCatchup || f.applyDiverged || f.truncating || f.exclusiveHolders > 0 || f.inFlightWaitFailed {
		return false
	}
	expectedTerm := f.term
	if f.inFlightDurable > 0 && f.stagedTerm > expectedTerm {
		expectedTerm = f.stagedTerm
	}
	if expectedTerm != 0 && batch.Term != expectedTerm {
		return false
	}
	tip := f.reorderTipLSNLocked()
	if firstLSN <= tip+1 {
		return false
	}
	return firstLSN-(tip+1) <= maxFollowerReorderGapLSN
}

func isBulkReplBatch(batch ReplBatchMsg) bool {
	total := replBatchHeaderBytes + 1
	for i := range batch.Records {
		total += replRecordHeaderBytes + len(batch.Records[i].Payload)
		if total > MaxSmallFrameBytes {
			return true
		}
	}
	return false
}

// waitForReorderLocked briefly waits (releasing f.mu) for preceding pipelined
// batches to advance f.durableLSN up to firstLSN-1. Returns an early error ack
// if role transition, ctx cancellation, truncation, divergence, stale term, or
// a pipelined-batch timeout occurred while waiting.
func (f *Follower) waitForReorderLocked(ctx context.Context, batch ReplBatchMsg, firstLSN uint64, abortToken uint64) (ReplAckMsg, bool) {
	roleChangingAck := func() ReplAckMsg {
		return ReplAckMsg{
			ShardID:    f.shardID,
			Epoch:      f.epoch,
			Term:       f.term,
			OK:         false,
			LastTerm:   f.lastTerm,
			DurableLSN: f.durableLSN,
			AppliedLSN: f.appliedLSN,
			PrefixHash: f.prefixHash,
			ErrMsg:     "replica role changing",
		}
	}
	if abortToken != 0 && f.abortGen != abortToken {
		return roleChangingAck(), true
	}
	if ctx != nil && ctx.Err() != nil {
		return ReplAckMsg{
			ShardID:    f.shardID,
			Epoch:      f.epoch,
			Term:       f.term,
			OK:         false,
			LastTerm:   f.lastTerm,
			DurableLSN: f.durableLSN,
			AppliedLSN: f.appliedLSN,
			PrefixHash: f.prefixHash,
			ErrMsg:     ctx.Err().Error(),
		}, true
	}
	if !f.canWaitForReorderLocked(batch, firstLSN) {
		return ReplAckMsg{}, false
	}

	waitDur := defaultFollowerReorderWait
	if isBulkReplBatch(batch) {
		waitDur = defaultFollowerBulkReorderWait
	}

	clockExpired := make(chan struct{})
	clockTimer := f.clock.AfterFunc(waitDur, func() {
		close(clockExpired)
	})
	defer clockTimer.Stop()

	var ctxDone <-chan struct{}
	if ctx != nil {
		ctxDone = ctx.Done()
	}

	startFailGen := f.inFlightFailGen
	for f.canWaitForReorderLocked(batch, firstLSN) {
		if f.inFlightFailGen != startFailGen {
			break
		}
		if abortToken != 0 && f.abortGen != abortToken {
			return roleChangingAck(), true
		}
		if f.orderWaitCh == nil {
			f.orderWaitCh = make(chan struct{})
		}
		waitCh := f.orderWaitCh
		f.mu.Unlock()
		var (
			timedOut    bool
			ctxCanceled bool
		)
		select {
		case <-waitCh:
		case <-ctxDone:
			ctxCanceled = true
		case <-clockExpired:
			timedOut = true
		}
		f.mu.Lock()
		if abortToken != 0 && f.abortGen != abortToken {
			return roleChangingAck(), true
		}
		if ctxCanceled {
			return ReplAckMsg{
				ShardID:    f.shardID,
				Epoch:      f.epoch,
				Term:       f.term,
				OK:         false,
				LastTerm:   f.lastTerm,
				DurableLSN: f.durableLSN,
				AppliedLSN: f.appliedLSN,
				PrefixHash: f.prefixHash,
				ErrMsg:     ctx.Err().Error(),
			}, true
		}
		if f.truncating || f.exclusiveHolders > 0 {
			return ReplAckMsg{
				ShardID:    f.shardID,
				Epoch:      f.epoch,
				Term:       f.term,
				OK:         false,
				LastTerm:   f.lastTerm,
				DurableLSN: f.durableLSN,
				AppliedLSN: f.appliedLSN,
				PrefixHash: f.prefixHash,
				ErrMsg:     "follower truncation in progress",
			}, true
		}
		if f.applyDiverged {
			return ReplAckMsg{
				ShardID:     f.shardID,
				Epoch:       f.epoch,
				Term:        f.term,
				OK:          false,
				NeedCatchup: true,
				LastTerm:    f.lastTerm,
				DurableLSN:  f.durableLSN,
				AppliedLSN:  f.appliedLSN,
				PrefixHash:  f.prefixHash,
				ErrMsg:      "follower WAL and in-memory state diverged; catchup required",
			}, true
		}
		if batch.Term < f.term || batch.Term < f.lastTerm {
			return ReplAckMsg{
				ShardID:    f.shardID,
				Epoch:      f.epoch,
				Term:       f.term,
				OK:         false,
				LastTerm:   max(f.term, f.lastTerm),
				DurableLSN: f.durableLSN,
				AppliedLSN: f.appliedLSN,
				PrefixHash: f.prefixHash,
				ErrMsg:     ErrTermStale.Error(),
			}, true
		}
		if f.inFlightFailGen != startFailGen {
			break
		}
		if timedOut {
			if batch.Pipelined && firstLSN > f.reorderTipLSNLocked()+1 && !f.needsCatchup && !f.applyDiverged && !f.truncating && f.exclusiveHolders == 0 {
				return ReplAckMsg{
					ShardID:     f.shardID,
					Epoch:       f.epoch,
					Term:        f.term,
					OK:          false,
					NeedCatchup: false,
					LastTerm:    f.lastTerm,
					DurableLSN:  f.durableLSN,
					AppliedLSN:  f.appliedLSN,
					PrefixHash:  f.prefixHash,
					ErrMsg:      fmt.Sprintf("pipelined lsn gap (retry): got %d, local durable %d", firstLSN, f.durableLSN),
				}, true
			}
			break
		}
	}
	return ReplAckMsg{}, false
}

// HandleBatch validates and applies one ReplBatchMsg, returning a structured
// ReplAckMsg.
func (f *Follower) HandleBatch(batch ReplBatchMsg) ReplAckMsg {
	return f.HandleBatchWithToken(context.Background(), batch, 0)
}

// HandleBatchWithToken validates and applies one ReplBatchMsg while honoring
// ctx cancellation and role-transition abortToken during reorder waits.
func (f *Follower) HandleBatchWithToken(ctx context.Context, batch ReplBatchMsg, abortToken uint64) ReplAckMsg {
	enterMono := f.clock.MonoNow()
	f.mu.Lock()
	defer f.mu.Unlock()
	prevDurable, prevTerm, prevEpoch := f.durableLSN, f.term, f.epoch
	prevNeedsCatchup, prevApplyDiverged := f.needsCatchup, f.applyDiverged
	defer func() {
		f.syncAtomicsLocked()
		if f.durableLSN != prevDurable ||
			f.term != prevTerm ||
			f.epoch != prevEpoch ||
			f.needsCatchup != prevNeedsCatchup ||
			f.applyDiverged != prevApplyDiverged {
			f.notifyOrderWaitersLocked()
		}
	}()

	reorderWaited := false
	for {
		if f.truncating || f.exclusiveHolders > 0 {
			return ReplAckMsg{
				ShardID:    f.shardID,
				Epoch:      f.epoch,
				Term:       f.term,
				OK:         false,
				LastTerm:   f.lastTerm,
				DurableLSN: f.durableLSN,
				AppliedLSN: f.appliedLSN,
				PrefixHash: f.prefixHash,
				ErrMsg:     "follower truncation in progress",
			}
		}

		if batch.ShardID != f.shardID {
			return ReplAckMsg{
				ShardID:    f.shardID,
				Epoch:      f.epoch,
				Term:       f.term,
				OK:         false,
				LastTerm:   f.lastTerm,
				DurableLSN: f.durableLSN,
				AppliedLSN: f.appliedLSN,
				PrefixHash: f.prefixHash,
				ErrMsg:     fmt.Sprintf("wrong shard %d, expected %d", batch.ShardID, f.shardID),
			}
		}

		if f.applyDiverged {
			return ReplAckMsg{
				ShardID:     f.shardID,
				Epoch:       f.epoch,
				Term:        f.term,
				OK:          false,
				NeedCatchup: true,
				LastTerm:    f.lastTerm,
				DurableLSN:  f.durableLSN,
				AppliedLSN:  f.appliedLSN,
				PrefixHash:  f.prefixHash,
				ErrMsg:      "follower WAL and in-memory state diverged; catchup required",
			}
		}

		// Refresh baseline from store only when no pipelined WaitDurable is in
		// flight so out-of-band resets or rebuilds are visible while keeping
		// durableLSN (WAL tip) distinct from appliedLSN (in-memory tip). While
		// inFlightDurable > 0, stStaged > stDur is expected and out-of-band
		// resets/rebuilds wait on batchGate / SyncFromStore's in-flight barrier.
		if f.store != nil && f.inFlightDurable == 0 {
			stTerm, stDur, stStaged, stHash := f.store.WALState()
			stApplied := f.store.AppliedLSN()
			if stDur != f.durableLSN {
				f.durableLSN = stDur
				f.appliedLSN = stApplied
				f.verifiedTerm = 0
				f.verifiedLSN = 0
				if stDur == 0 {
					f.lastTerm = 0
					f.prefixHash = 0
				} else {
					f.lastTerm = stTerm
					if stStaged == stDur && stHash != 0 {
						f.prefixHash = stHash
					} else {
						f.prefixHash = f.resolveDurablePrefixHashLocked(stDur)
					}
				}
				f.seedAnchorsFromWALLocked()
				f.notifyOrderWaitersLocked()
			} else {
				f.appliedLSN = stApplied
				if stDur > 0 && stTerm > f.lastTerm {
					f.lastTerm = stTerm
				}
				if stDur == 0 {
					f.prefixHash = 0
				} else if stStaged == stDur && stHash != 0 {
					f.prefixHash = stHash
				} else if f.prefixHash == 0 {
					f.prefixHash = f.resolveDurablePrefixHashLocked(stDur)
				}
				if f.durableLSN > 0 && f.prefixHash != 0 {
					f.recordDurableLocked(f.durableLSN, f.lastTerm, f.prefixHash)
				}
			}
			f.stagedLSN = f.durableLSN
			f.stagedTerm = f.lastTerm
			f.stagedPrefixHash = f.prefixHash
		}

		if batch.Term < f.term || batch.Term < f.lastTerm {
			return ReplAckMsg{
				ShardID:    f.shardID,
				Epoch:      f.epoch,
				Term:       f.term,
				OK:         false,
				LastTerm:   max(f.term, f.lastTerm),
				DurableLSN: f.durableLSN,
				AppliedLSN: f.appliedLSN,
				PrefixHash: f.prefixHash,
				ErrMsg:     ErrTermStale.Error(),
			}
		}

		// Reject both heartbeats and data batches consistently before touching the
		// WAL whenever the underlying shard store has latched a fatal health error.
		if unhealthyAck, unhealthy := f.checkStoreHealthLocked(ctx); unhealthy {
			return unhealthyAck
		}

		// Replicated data records (LSN > 0) and non-zero truncate anchors must carry
		// a non-zero PrefixHash before overlap verification, anchor verification, or
		// WAL mutation so a missing hash can never bypass verification or let the
		// WAL synthesize a hash from an unverified local prefix. Empty heartbeats
		// and RecShardReset at LSN == 0 are unaffected.
		if batch.TruncateToLSN > 0 && batch.TruncateToHash == 0 {
			return ReplAckMsg{
				ShardID:    f.shardID,
				Epoch:      f.epoch,
				Term:       f.term,
				OK:         false,
				LastTerm:   f.lastTerm,
				DurableLSN: f.durableLSN,
				AppliedLSN: f.appliedLSN,
				PrefixHash: f.prefixHash,
				ErrMsg:     fmt.Sprintf("truncate anchor at lsn %d missing prefix hash", batch.TruncateToLSN),
			}
		}
		for i := range batch.Records {
			rec := batch.Records[i]
			if rec.LSN > 0 && rec.PrefixHash == 0 {
				return ReplAckMsg{
					ShardID:    f.shardID,
					Epoch:      f.epoch,
					Term:       f.term,
					OK:         false,
					LastTerm:   f.lastTerm,
					DurableLSN: f.durableLSN,
					AppliedLSN: f.appliedLSN,
					PrefixHash: f.prefixHash,
					ErrMsg:     fmt.Sprintf("replicated record at lsn %d missing prefix hash", rec.LSN),
				}
			}
		}

		if f.inFlightDurable == 0 {
			break
		}
		if f.canPipelineAppendLocked(batch) {
			break
		}
		if !reorderWaited && f.canReorderWithInFlightLocked(batch) {
			reorderWaited = true
			if earlyAck, ok := f.waitForReorderLocked(ctx, batch, batch.Records[0].LSN, abortToken); ok {
				return earlyAck
			}
			prevDurable, prevTerm, prevEpoch = f.durableLSN, f.term, f.epoch
			prevNeedsCatchup, prevApplyDiverged = f.needsCatchup, f.applyDiverged
			if f.inFlightDurable == 0 || f.canPipelineAppendLocked(batch) {
				continue
			}
		}
		// Serialization barrier: non-pipelined operations (truncation, term
		// change, heartbeat, overlap, prefix mismatch, control record, or
		// failed in-flight durability) wait until all in-flight WaitDurable
		// calls complete before inspecting or mutating follower state.
		if earlyAck, ok := f.waitInFlightDurableLocked(ctx, abortToken); ok {
			return earlyAck
		}
		prevDurable, prevTerm, prevEpoch = f.durableLSN, f.term, f.epoch
		prevNeedsCatchup, prevApplyDiverged = f.needsCatchup, f.applyDiverged
	}

	if batch.Term > f.leaderCommittedTerm {
		f.leaderCommittedTerm = batch.Term
		f.atomicLeaderCommitted.Store(batch.LeaderCommittedLSN)
	} else if batch.Term == f.leaderCommittedTerm && batch.LeaderCommittedLSN > f.atomicLeaderCommitted.Load() {
		f.atomicLeaderCommitted.Store(batch.LeaderCommittedLSN)
	}

	var toApply []wal.Record
	if f.inFlightDurable > 0 {
		// Fast pipelined path: batch matched canPipelineAppendLocked against
		// (f.stagedTerm, f.stagedLSN, f.stagedPrefixHash). Verify internal
		// contiguity before staging directly onto the active WAL suffix.
		toApply = batch.Records
		expectedLSN := f.stagedLSN + 1
		for _, rec := range toApply {
			if rec.ShardID != f.shardID {
				return ReplAckMsg{
					ShardID:    f.shardID,
					Epoch:      f.epoch,
					Term:       f.term,
					OK:         false,
					LastTerm:   f.lastTerm,
					DurableLSN: f.durableLSN,
					AppliedLSN: f.appliedLSN,
					PrefixHash: f.prefixHash,
					ErrMsg:     fmt.Sprintf("batch record shard mismatch: %d != %d", rec.ShardID, f.shardID),
				}
			}
			if rec.LSN != expectedLSN {
				return f.lsnGapAckLocked(ctx, fmt.Sprintf("non-contiguous lsn %d, expected %d", rec.LSN, expectedLSN))
			}
			expectedLSN++
		}
	} else {
		// Execute in-band suffix truncation before contiguity/overlap checks when
		// instructed by the primary (either to an explicit TruncateToLSN > 0, or
		// back to LSN 0 when starting a conflicting Term at LSN 1).
		if batch.TruncateToLSN > 0 {
			if batch.TruncateToLSN < batch.LeaderCommittedLSN {
				f.needsCatchup = true
				detail := fmt.Sprintf("truncate anchor lsn %d below leader committed %d", batch.TruncateToLSN, batch.LeaderCommittedLSN)
				f.recordDivergenceLocked(ctx, "truncate_failed", detail)
				return ReplAckMsg{
					ShardID:     f.shardID,
					Epoch:       f.epoch,
					Term:        f.term,
					OK:          false,
					NeedCatchup: true,
					LastTerm:    f.lastTerm,
					DurableLSN:  f.durableLSN,
					AppliedLSN:  f.appliedLSN,
					PrefixHash:  f.prefixHash,
					ErrMsg:      detail,
				}
			}
			if batch.TruncateToLSN > f.durableLSN {
				f.needsCatchup = true
				detail := fmt.Sprintf("truncate anchor lsn %d exceeds local durable %d", batch.TruncateToLSN, f.durableLSN)
				f.recordDivergenceLocked(ctx, "truncate_failed", detail)
				return ReplAckMsg{
					ShardID:     f.shardID,
					Epoch:       f.epoch,
					Term:        f.term,
					OK:          false,
					NeedCatchup: true,
					LastTerm:    f.lastTerm,
					DurableLSN:  f.durableLSN,
					AppliedLSN:  f.appliedLSN,
					PrefixHash:  f.prefixHash,
					ErrMsg:      detail,
				}
			}
			// the primary of batch.Term never changes its own records.  a truncate
			// from it below a record that it sent or verified is a resent or delayed
			// copy.  the follower keeps those records and checks the batch records
			// against them, because the primary can count them as acked.
			if batch.TruncateToLSN < f.durableLSN && f.lastTerm != batch.Term &&
				(f.verifiedTerm != batch.Term || f.verifiedLSN <= batch.TruncateToLSN) {
				if !f.verifyLocalAnchorLocked(batch.TruncateToLSN, batch.TruncateToTerm, batch.TruncateToHash) {
					f.needsCatchup = true
					detail := fmt.Sprintf("truncate anchor mismatch at lsn %d", batch.TruncateToLSN)
					f.recordDivergenceLocked(ctx, "truncate_failed", detail)
					return ReplAckMsg{
						ShardID:     f.shardID,
						Epoch:       f.epoch,
						Term:        f.term,
						OK:          false,
						NeedCatchup: true,
						LastTerm:    f.lastTerm,
						DurableLSN:  f.durableLSN,
						AppliedLSN:  f.appliedLSN,
						PrefixHash:  f.prefixHash,
						ErrMsg:      detail,
					}
				}
				if err := f.executeTruncationLocked(batch.TruncateToLSN, batch.TruncateToTerm, batch.TruncateToHash); err != nil {
					f.needsCatchup = true
					detail := fmt.Sprintf("truncate suffix to lsn %d: %v", batch.TruncateToLSN, err)
					f.recordDivergenceLocked(ctx, "truncate_failed", detail)
					return ReplAckMsg{
						ShardID:     f.shardID,
						Epoch:       f.epoch,
						Term:        f.term,
						OK:          false,
						NeedCatchup: true,
						LastTerm:    f.lastTerm,
						DurableLSN:  f.durableLSN,
						AppliedLSN:  f.appliedLSN,
						PrefixHash:  f.prefixHash,
						ErrMsg:      detail,
					}
				}
			} else if !f.verifyLocalAnchorLocked(batch.TruncateToLSN, batch.TruncateToTerm, batch.TruncateToHash) {
				detail := fmt.Sprintf("truncate tip mismatch at lsn %d", batch.TruncateToLSN)
				f.recordDivergenceLocked(ctx, "truncate_failed", detail)
				if f.store != nil {
					return f.needTruncateAckLocked(detail)
				}
				f.needsCatchup = true
				return ReplAckMsg{
					ShardID:     f.shardID,
					Epoch:       f.epoch,
					Term:        f.term,
					OK:          false,
					NeedCatchup: true,
					LastTerm:    f.lastTerm,
					DurableLSN:  f.durableLSN,
					AppliedLSN:  f.appliedLSN,
					PrefixHash:  f.prefixHash,
					ErrMsg:      detail,
				}
			}
			// the local WAL now ends at the primary's anchor.
			f.verifiedTerm = batch.Term
			f.verifiedLSN = batch.TruncateToLSN
		} else if batch.TruncateToLSN == 0 && batch.TruncateToTerm == 0 && batch.TruncateToHash == 0 &&
			batch.LeaderCommittedLSN == 0 &&
			len(batch.Records) > 0 && batch.Records[0].LSN == 1 && f.durableLSN > 0 && f.store != nil {
			applyStart := 0
			for applyStart < len(batch.Records) && batch.Records[applyStart].LSN <= f.durableLSN {
				applyStart++
			}
			anchorVerified := f.overlapPrefixAnchorVerifiedLocked(batch.Records, applyStart)
			if !anchorVerified {
				if err := f.verifyOverlapRecordsLocked(batch.Records[:1], false); err != nil {
					// the records up to the local commit point are committed.  a
					// primary that starts a new log at LSN 1 does not have them,
					// so executeTruncationLocked refuses to drop them.
					err := f.executeTruncationLocked(0, 0, 0)
					if err != nil {
						f.needsCatchup = true
						detail := fmt.Sprintf("truncate suffix to lsn 0: %v", err)
						f.recordDivergenceLocked(ctx, "truncate_failed", detail)
						return ReplAckMsg{
							ShardID:     f.shardID,
							Epoch:       f.epoch,
							Term:        f.term,
							OK:          false,
							NeedCatchup: true,
							LastTerm:    f.lastTerm,
							DurableLSN:  f.durableLSN,
							AppliedLSN:  f.appliedLSN,
							PrefixHash:  f.prefixHash,
							ErrMsg:      detail,
						}
					}
				}
			}
		}

		// Membership-only table updates (such as AddReplica or ExpandInSync) advance
		// ShardRow.Epoch without changing the shard primary or Term, so same-term
		// batches with a slightly older Epoch remain valid and must not stall
		// replication or planned primary handoffs.

		if len(batch.Records) == 0 {
			if batch.PrevLSN > f.durableLSN {
				return f.lsnGapAckLocked(ctx, fmt.Sprintf("lsn gap: heartbeat prev %d, local durable %d", batch.PrevLSN, f.durableLSN))
			}
			if batch.Term > f.term {
				f.term = batch.Term
			}
			if batch.Epoch > f.epoch {
				f.epoch = batch.Epoch
			}
			if f.prefixHashMatchesLocked(batch.PrevLSN, batch.PrevPrefixHash) {
				f.markVerifiedLocked(batch.Term, batch.PrevLSN)
			}
			commitLSN := f.commitLimitLocked(batch)
			if f.store != nil && commitLSN > f.appliedLSN {
				if err := f.store.ApplyReplicatedWithCommit(nil, commitLSN); err != nil {
					if isFollowerClosedErr(err) {
						return ReplAckMsg{
							ShardID:    f.shardID,
							Epoch:      f.epoch,
							Term:       f.term,
							OK:         false,
							LastTerm:   f.lastTerm,
							DurableLSN: f.durableLSN,
							AppliedLSN: f.appliedLSN,
							PrefixHash: f.prefixHash,
							ErrMsg:     err.Error(),
						}
					}
					f.recordApplyDivergedLocked(ctx, "heartbeat_commit_advance", err)
					return ReplAckMsg{
						ShardID:     f.shardID,
						Epoch:       f.epoch,
						Term:        f.term,
						OK:          false,
						NeedCatchup: true,
						LastTerm:    f.lastTerm,
						DurableLSN:  f.durableLSN,
						AppliedLSN:  f.appliedLSN,
						PrefixHash:  f.prefixHash,
						ErrMsg:      err.Error(),
					}
				}
				f.appliedLSN = f.store.AppliedLSN()
			}
			// a follower that restarted has applied records above its persisted
			// commit point.  a heartbeat then raises only the commit point.
			if f.store != nil && min(commitLSN, f.appliedLSN) > f.store.CommittedLSN() {
				f.store.SetCommittedLSN(min(commitLSN, f.appliedLSN))
			}
			return ReplAckMsg{
				ShardID:    f.shardID,
				Epoch:      f.epoch,
				Term:       f.term,
				OK:         true,
				LastTerm:   f.lastTerm,
				DurableLSN: f.durableLSN,
				AppliedLSN: f.appliedLSN,
				PrefixHash: f.prefixHash,
			}
		}

		firstLSN := batch.Records[0].LSN
		// Allow a bounded in-order wait when a pipelined batch arrives ahead of
		// an earlier in-flight batch from the same term.
		if !reorderWaited && firstLSN > f.durableLSN+1 {
			if earlyAck, ok := f.waitForReorderLocked(ctx, batch, firstLSN, abortToken); ok {
				return earlyAck
			}
			prevDurable, prevTerm, prevEpoch = f.durableLSN, f.term, f.epoch
			prevNeedsCatchup, prevApplyDiverged = f.needsCatchup, f.applyDiverged
			// If a preceding batch entered Phase 1 while we waited in
			// waitForReorderLocked, chain directly onto it if contiguous;
			// otherwise wait for it to finish before checking against durableLSN.
			if f.inFlightDurable > 0 {
				if f.canPipelineAppendLocked(batch) {
					if unhealthyAck, unhealthy := f.checkStoreHealthLocked(ctx); unhealthy {
						return unhealthyAck
					}
					toApply = batch.Records
					expectedLSN := f.stagedLSN + 1
					for _, rec := range toApply {
						if rec.ShardID != f.shardID {
							return ReplAckMsg{
								ShardID:    f.shardID,
								Epoch:      f.epoch,
								Term:       f.term,
								OK:         false,
								LastTerm:   f.lastTerm,
								DurableLSN: f.durableLSN,
								AppliedLSN: f.appliedLSN,
								PrefixHash: f.prefixHash,
								ErrMsg:     fmt.Sprintf("batch record shard mismatch: %d != %d", rec.ShardID, f.shardID),
							}
						}
						if rec.LSN != expectedLSN {
							return f.lsnGapAckLocked(ctx, fmt.Sprintf("non-contiguous lsn %d, expected %d", rec.LSN, expectedLSN))
						}
						expectedLSN++
					}
					goto applyPath
				}
				if earlyAck, ok := f.waitInFlightDurableLocked(ctx, abortToken); ok {
					return earlyAck
				}
				prevDurable, prevTerm, prevEpoch = f.durableLSN, f.term, f.epoch
				prevNeedsCatchup, prevApplyDiverged = f.needsCatchup, f.applyDiverged
				if f.truncating || f.exclusiveHolders > 0 {
					return ReplAckMsg{
						ShardID:    f.shardID,
						Epoch:      f.epoch,
						Term:       f.term,
						OK:         false,
						LastTerm:   f.lastTerm,
						DurableLSN: f.durableLSN,
						AppliedLSN: f.appliedLSN,
						PrefixHash: f.prefixHash,
						ErrMsg:     "follower truncation in progress",
					}
				}
				if f.applyDiverged {
					return ReplAckMsg{
						ShardID:     f.shardID,
						Epoch:       f.epoch,
						Term:        f.term,
						OK:          false,
						NeedCatchup: true,
						LastTerm:    f.lastTerm,
						DurableLSN:  f.durableLSN,
						AppliedLSN:  f.appliedLSN,
						PrefixHash:  f.prefixHash,
						ErrMsg:      "follower WAL and in-memory state diverged; catchup required",
					}
				}
				if batch.Term < f.term || batch.Term < f.lastTerm {
					return ReplAckMsg{
						ShardID:    f.shardID,
						Epoch:      f.epoch,
						Term:       f.term,
						OK:         false,
						LastTerm:   max(f.term, f.lastTerm),
						DurableLSN: f.durableLSN,
						AppliedLSN: f.appliedLSN,
						PrefixHash: f.prefixHash,
						ErrMsg:     ErrTermStale.Error(),
					}
				}
			}
			if unhealthyAck, unhealthy := f.checkStoreHealthLocked(ctx); unhealthy {
				return unhealthyAck
			}
		}
		// Check for LSN gap above local durable WAL state.
		if firstLSN > f.durableLSN+1 {
			if batch.Pipelined && batch.TruncateToLSN == 0 && !f.needsCatchup && !f.applyDiverged && !f.truncating && f.exclusiveHolders == 0 && (f.term == 0 || batch.Term == f.term) {
				return ReplAckMsg{
					ShardID:     f.shardID,
					Epoch:       f.epoch,
					Term:        f.term,
					OK:          false,
					NeedCatchup: false,
					LastTerm:    f.lastTerm,
					DurableLSN:  f.durableLSN,
					AppliedLSN:  f.appliedLSN,
					PrefixHash:  f.prefixHash,
					ErrMsg:      fmt.Sprintf("pipelined lsn gap (retry): got %d, local durable %d", firstLSN, f.durableLSN),
				}
			}
			return f.lsnGapAckLocked(ctx, fmt.Sprintf("lsn gap: got %d, local durable %d", firstLSN, f.durableLSN))
		}

		// Check exact prefix hash match when the batch starts right at durableLSN+1.
		if firstLSN == f.durableLSN+1 && batch.PrevLSN == f.durableLSN && batch.PrevPrefixHash != 0 {
			if f.durableLSN > 0 && f.prefixHash == 0 {
				f.prefixHash = f.resolveDurablePrefixHashLocked(f.durableLSN)
			}
			if f.prefixHash != 0 && batch.PrevPrefixHash != f.prefixHash {
				reason := fmt.Sprintf("prefix hash mismatch at lsn %d: got 0x%x, local 0x%x", f.durableLSN, batch.PrevPrefixHash, f.prefixHash)
				f.recordDivergenceLocked(ctx, "prefix_mismatch", reason)
				if f.store != nil {
					return f.needTruncateAckLocked(reason)
				}
				f.needsCatchup = true
				return ReplAckMsg{
					ShardID:     f.shardID,
					Epoch:       f.epoch,
					Term:        f.term,
					OK:          false,
					NeedCatchup: true,
					LastTerm:    f.lastTerm,
					DurableLSN:  f.durableLSN,
					AppliedLSN:  f.appliedLSN,
					PrefixHash:  f.prefixHash,
					ErrMsg:      reason,
				}
			}
		}

		// Verify every already-durable overlapping record against our local term
		// and prefix-hash history before deduplicating it so a diverged follower
		// never silently skips conflicting records.
		applyStart := 0
		for applyStart < len(batch.Records) && batch.Records[applyStart].LSN <= f.durableLSN {
			applyStart++
		}
		if applyStart > 0 {
			// Check whether the overlapping prefix is anchored by an exact match on
			// (f.durableLSN, f.lastTerm, f.prefixHash), which cryptographically
			// binds the contiguous prefix chain even when older records were
			// compacted away by a snapshot or WAL reset.
			anchorVerified := f.overlapPrefixAnchorVerifiedLocked(batch.Records, applyStart)

			if err := f.verifyOverlapRecordsLocked(batch.Records[:applyStart], anchorVerified); err != nil {
				reason := "prefix_mismatch"
				if errors.Is(err, errOverlapUnverified) {
					reason = "overlap_unverified"
				}
				f.recordDivergenceLocked(ctx, reason, err.Error())
				if f.store != nil {
					return f.needTruncateAckLocked(err.Error())
				}
				f.needsCatchup = true
				return ReplAckMsg{
					ShardID:     f.shardID,
					Epoch:       f.epoch,
					Term:        f.term,
					OK:          false,
					NeedCatchup: true,
					LastTerm:    f.lastTerm,
					DurableLSN:  f.durableLSN,
					AppliedLSN:  f.appliedLSN,
					PrefixHash:  f.prefixHash,
					ErrMsg:      err.Error(),
				}
			}
			f.markVerifiedLocked(batch.Term, batch.Records[applyStart-1].LSN)
		}
		if applyStart >= len(batch.Records) {
			f.clearGapLocked()
			if batch.Term > f.term {
				f.term = batch.Term
			}
			if batch.Epoch > f.epoch {
				f.epoch = batch.Epoch
			}
			commitLSN := f.commitLimitLocked(batch)
			if f.store != nil && commitLSN > f.appliedLSN {
				if err := f.store.ApplyReplicatedWithCommit(nil, commitLSN); err != nil {
					if isFollowerClosedErr(err) {
						return ReplAckMsg{
							ShardID:    f.shardID,
							Epoch:      f.epoch,
							Term:       f.term,
							OK:         false,
							LastTerm:   f.lastTerm,
							DurableLSN: f.durableLSN,
							AppliedLSN: f.appliedLSN,
							PrefixHash: f.prefixHash,
							ErrMsg:     err.Error(),
						}
					}
					f.recordApplyDivergedLocked(ctx, "overlap_commit_advance", err)
					return ReplAckMsg{
						ShardID:     f.shardID,
						Epoch:       f.epoch,
						Term:        f.term,
						OK:          false,
						NeedCatchup: true,
						LastTerm:    f.lastTerm,
						DurableLSN:  f.durableLSN,
						AppliedLSN:  f.appliedLSN,
						PrefixHash:  f.prefixHash,
						ErrMsg:      err.Error(),
					}
				}
				f.appliedLSN = f.store.AppliedLSN()
			}
			if f.store != nil && min(commitLSN, f.appliedLSN) > f.store.CommittedLSN() {
				f.store.SetCommittedLSN(min(commitLSN, f.appliedLSN))
			}
			return ReplAckMsg{
				ShardID:    f.shardID,
				Epoch:      f.epoch,
				Term:       f.term,
				OK:         true,
				LastTerm:   f.lastTerm,
				DurableLSN: f.durableLSN,
				AppliedLSN: f.appliedLSN,
				PrefixHash: f.prefixHash,
			}
		}
		toApply = batch.Records[applyStart:]

		// Verify internal contiguity of the slice to persist.
		expectedLSN := f.durableLSN + 1
		for _, rec := range toApply {
			if rec.ShardID != f.shardID {
				return ReplAckMsg{
					ShardID:    f.shardID,
					Epoch:      f.epoch,
					Term:       f.term,
					OK:         false,
					LastTerm:   f.lastTerm,
					DurableLSN: f.durableLSN,
					AppliedLSN: f.appliedLSN,
					PrefixHash: f.prefixHash,
					ErrMsg:     fmt.Sprintf("batch record shard mismatch: %d != %d", rec.ShardID, f.shardID),
				}
			}
			if rec.LSN != expectedLSN {
				return f.lsnGapAckLocked(ctx, fmt.Sprintf("non-contiguous lsn %d, expected %d", rec.LSN, expectedLSN))
			}
			expectedLSN++
		}

		if firstLSN == f.durableLSN+1 && batch.PrevLSN == f.durableLSN && f.prefixHashMatchesLocked(batch.PrevLSN, batch.PrevPrefixHash) {
			f.markVerifiedLocked(batch.Term, batch.PrevLSN)
		}
	}

applyPath:
	startMono := f.clock.MonoNow()
	queueWaitUS := uint64(max(startMono-enterMono, 0) / time.Microsecond)
	if f.stagedStore != nil && !hasControlResetOrTrunc(f.shardID, toApply) {
		return f.handleBatchStagedLocked(ctx, batch, toApply, startMono, queueWaitUS)
	}
	if f.store != nil {
		// the WAL append checks the prefix hash chain from the local tip.  when
		// it succeeds, the local WAL up to the last record of the batch matches
		// the primary, so the commit limit is that record.
		commitLSN := min(batch.LeaderCommittedLSN, toApply[len(toApply)-1].LSN)
		if err := f.store.ApplyReplicatedWithCommit(toApply, commitLSN); err != nil {
			return f.handleApplyErrorLocked(ctx, batch, err, f.durableLSN)
		}
	}
	endMono := f.clock.MonoNow()
	applyUS := uint64(max(endMono-startMono, 0) / time.Microsecond)
	f.RecordApplyLatency(endMono, applyUS)
	f.clearGapLocked()
	f.warnDiv.Succeed()

	if batch.Term > f.term {
		f.term = batch.Term
	}
	if batch.Epoch > f.epoch {
		f.epoch = batch.Epoch
	}

	for _, rec := range toApply {
		f.recordDurableLocked(rec.LSN, rec.Term, rec.PrefixHash)
	}
	last := toApply[len(toApply)-1]
	f.lastTerm = max(f.lastTerm, last.Term)
	f.durableLSN = last.LSN
	f.prefixHash = last.PrefixHash
	if f.store != nil {
		stTerm, stDur, stStaged, stHash := f.store.WALState()
		if stTerm > f.lastTerm {
			f.lastTerm = stTerm
		}
		f.durableLSN = stDur
		f.appliedLSN = f.store.AppliedLSN()
		if stStaged == stDur && stHash != 0 {
			f.prefixHash = stHash
		}
		if f.durableLSN > 0 {
			f.recordDurableLocked(f.durableLSN, f.lastTerm, f.prefixHash)
		}
	} else {
		f.appliedLSN = last.LSN
	}
	f.stagedLSN = f.durableLSN
	f.stagedTerm = f.lastTerm
	f.stagedPrefixHash = f.prefixHash
	f.markVerifiedLocked(batch.Term, last.LSN)
	// a restarted follower has applied records above its persisted commit
	// point.  the append drains only new records, so it does not commit them.
	if commitLSN := min(f.commitLimitLocked(batch), f.appliedLSN); f.store != nil && commitLSN > f.store.CommittedLSN() {
		f.store.SetCommittedLSN(commitLSN)
	}

	var reportedQueueWaitUS uint64
	if batch.Pipelined {
		reportedQueueWaitUS = queueWaitUS
	}

	return ReplAckMsg{
		ShardID:            f.shardID,
		Epoch:              f.epoch,
		Term:               f.term,
		OK:                 true,
		LastTerm:           f.lastTerm,
		DurableLSN:         f.durableLSN,
		AppliedLSN:         f.appliedLSN,
		PrefixHash:         f.prefixHash,
		ApplyLatencyUS:     applyUS,
		QueueWaitLatencyUS: reportedQueueWaitUS,
	}
}

func (f *Follower) handleBatchStagedLocked(
	ctx context.Context,
	batch ReplBatchMsg,
	toApply []wal.Record,
	startMono time.Duration,
	queueWaitUS uint64,
) ReplAckMsg {
	prevTip := max(f.durableLSN, f.stagedLSN)
	last := toApply[len(toApply)-1]
	commitLSN := min(batch.LeaderCommittedLSN, last.LSN)

	// Phase 1 (under f.mu, short Runtime.applyMu): admit budget, append to WAL
	// without fsync, and stage into engine overlay in strict LSN order.
	stage, err := f.stagedStore.StageReplicated(toApply)
	if err != nil {
		return f.handleApplyErrorLocked(ctx, batch, err, prevTip)
	}

	f.inFlightDurable++
	inFlightReleased := false
	defer func() {
		if !inFlightReleased {
			f.inFlightWaitFailed = true
			f.inFlightFailGen++
			f.notifyOrderWaitersLocked()
			f.inFlightDurable--
			f.finishInFlightIfEmptyLocked()
		}
	}()
	f.stagedLSN = last.LSN
	f.stagedTerm = max(f.stagedTerm, batch.Term, last.Term)
	f.stagedPrefixHash = last.PrefixHash
	f.inFlightBatches = append(f.inFlightBatches, inFlightReplBatch{
		records:    toApply,
		lastLSN:    last.LSN,
		lastTerm:   last.Term,
		lastHash:   last.PrefixHash,
		batchTerm:  batch.Term,
		batchEpoch: batch.Epoch,
	})
	// Wake any out-of-order pipelined batch waiting for stagedLSN to reach its
	// firstLSN-1 so it can also join the same WAL group-commit fsync.
	f.notifyOrderWaitersLocked()

	// Phase 2 & 3 (OFF f.mu and OFF Runtime.applyMu): await WAL Fdatasync and
	// run monotonic post-durable watermark/commit completion.
	var (
		waitErr     error
		completeErr error
	)
	func() {
		f.mu.Unlock()
		defer f.mu.Lock()
		waitErr = f.stagedStore.WaitReplicatedDurable(stage)
		if waitErr == nil {
			completeErr = f.stagedStore.CompleteReplicatedWithCommit(stage, commitLSN)
		}
	}()

	// Phase 4 (back under f.mu): reconcile durable watermarks and release the
	// in-flight slot.
	if waitErr != nil || completeErr != nil {
		opErr := waitErr
		if opErr == nil {
			opErr = completeErr
		}
		f.inFlightWaitFailed = true
		f.inFlightFailGen++
		f.notifyOrderWaitersLocked()
		ack := f.handleApplyErrorLocked(ctx, batch, opErr, prevTip)
		f.inFlightDurable--
		inFlightReleased = true
		f.finishInFlightIfEmptyLocked()
		return ack
	}

	// If a concurrent sibling (or control path) latched fatal apply divergence
	// while we were off f.mu, refuse to ack OK or advance durable/commit state.
	if f.applyDiverged {
		f.inFlightDurable--
		inFlightReleased = true
		f.finishInFlightIfEmptyLocked()
		return ReplAckMsg{
			ShardID:     f.shardID,
			Epoch:       f.epoch,
			Term:        f.term,
			OK:          false,
			NeedCatchup: true,
			LastTerm:    f.lastTerm,
			DurableLSN:  f.durableLSN,
			AppliedLSN:  f.appliedLSN,
			PrefixHash:  f.prefixHash,
			ErrMsg:      "follower WAL and in-memory state diverged; catchup required",
		}
	}

	endMono := f.clock.MonoNow()
	applyUS := uint64(max(endMono-startMono, 0) / time.Microsecond)
	f.RecordApplyLatency(endMono, applyUS)
	f.clearGapLocked()
	f.warnDiv.Succeed()

	// Drain every contiguous in-flight batch covered by our durable WAL fsync
	// in strict ascending LSN order so recentHistory and recentAnchors never
	// observe out-of-order LSNs even when concurrent WaitDurable callers return
	// out of order.
	drained := 0
	for drained < len(f.inFlightBatches) && f.inFlightBatches[drained].lastLSN <= last.LSN {
		e := &f.inFlightBatches[drained]
		if e.batchTerm > f.term {
			f.term = e.batchTerm
		}
		if e.batchEpoch > f.epoch {
			f.epoch = e.batchEpoch
		}
		for _, rec := range e.records {
			f.recordDurableLocked(rec.LSN, rec.Term, rec.PrefixHash)
		}
		f.lastTerm = max(f.lastTerm, e.lastTerm)
		if e.lastLSN > f.durableLSN {
			f.durableLSN = e.lastLSN
			f.prefixHash = e.lastHash
		}
		f.markVerifiedLocked(e.batchTerm, e.lastLSN)
		drained++
	}
	if drained > 0 {
		remaining := copy(f.inFlightBatches, f.inFlightBatches[drained:])
		clear(f.inFlightBatches[remaining:])
		f.inFlightBatches = f.inFlightBatches[:remaining]
	}

	f.inFlightDurable--
	inFlightReleased = true
	if f.store != nil {
		if f.inFlightDurable == 0 && !f.inFlightWaitFailed && !f.applyDiverged {
			stTerm, stDur, stStaged, stHash := f.store.WALState()
			if stTerm > f.lastTerm {
				f.lastTerm = stTerm
			}
			if stDur > f.durableLSN {
				f.durableLSN = stDur
			}
			if stDur == f.durableLSN && stStaged == stDur && stHash != 0 {
				f.prefixHash = stHash
			}
			if f.durableLSN > 0 {
				f.recordDurableLocked(f.durableLSN, f.lastTerm, f.prefixHash)
			}
		}
		if applied := f.store.AppliedLSN(); applied > f.appliedLSN {
			f.appliedLSN = applied
		}
	}
	f.finishInFlightIfEmptyLocked()

	// Never return OK:true with a higher Term to a deposed primary if
	// UpdateMembership advanced f.term while we were awaiting WaitDurable
	// (ReplicatorPeer.tla BugWrongTermAck invariant). Our WAL records are
	// already durably recorded above.
	if batch.Term < f.term {
		return ReplAckMsg{
			ShardID:    f.shardID,
			Epoch:      f.epoch,
			Term:       f.term,
			OK:         false,
			LastTerm:   max(f.term, f.lastTerm),
			DurableLSN: f.durableLSN,
			AppliedLSN: f.appliedLSN,
			PrefixHash: f.prefixHash,
			ErrMsg:     ErrTermStale.Error(),
		}
	}

	// a restarted follower has applied records above its persisted commit
	// point.  the append drains only new records, so it does not commit them.
	if commitTarget := min(f.commitLimitLocked(batch), f.appliedLSN); f.store != nil && commitTarget > f.store.CommittedLSN() {
		f.store.SetCommittedLSN(commitTarget)
	}

	var reportedQueueWaitUS uint64
	if batch.Pipelined {
		reportedQueueWaitUS = queueWaitUS
	}

	return ReplAckMsg{
		ShardID:            f.shardID,
		Epoch:              f.epoch,
		Term:               f.term,
		OK:                 true,
		LastTerm:           f.lastTerm,
		DurableLSN:         f.durableLSN,
		AppliedLSN:         f.appliedLSN,
		PrefixHash:         f.prefixHash,
		ApplyLatencyUS:     applyUS,
		QueueWaitLatencyUS: reportedQueueWaitUS,
	}
}

func (f *Follower) checkStoreHealthLocked(ctx context.Context) (ReplAckMsg, bool) {
	if f.store == nil {
		return ReplAckMsg{}, false
	}
	hs, ok := f.store.(healthCheckStore)
	if !ok {
		return ReplAckMsg{}, false
	}
	unhealthyErr := hs.UnhealthyError()
	if unhealthyErr == nil {
		return ReplAckMsg{}, false
	}
	if errors.Is(unhealthyErr, wal.ErrWALHalted) || (f.wal != nil && f.wal.Halted()) {
		return ReplAckMsg{
			ShardID:     f.shardID,
			Epoch:       f.epoch,
			Term:        f.term,
			OK:          false,
			NeedCatchup: false,
			LastTerm:    f.lastTerm,
			DurableLSN:  f.durableLSN,
			AppliedLSN:  f.appliedLSN,
			PrefixHash:  f.prefixHash,
			ErrMsg:      fmt.Sprintf("store unhealthy: %v", unhealthyErr),
		}, true
	}
	f.recordApplyDivergedLocked(ctx, "store_unhealthy", unhealthyErr)
	return ReplAckMsg{
		ShardID:     f.shardID,
		Epoch:       f.epoch,
		Term:        f.term,
		OK:          false,
		NeedCatchup: true,
		LastTerm:    f.lastTerm,
		DurableLSN:  f.durableLSN,
		AppliedLSN:  f.appliedLSN,
		PrefixHash:  f.prefixHash,
		ErrMsg:      fmt.Sprintf("store unhealthy: %v", unhealthyErr),
	}, true
}

func (f *Follower) handleApplyErrorLocked(ctx context.Context, batch ReplBatchMsg, err error, prevTip uint64) ReplAckMsg {
	isWALConflict := errors.Is(err, wal.ErrPrefixHashMismatch) ||
		errors.Is(err, wal.ErrNonMonotonicLSN) ||
		errors.Is(err, wal.ErrInvalidTermBarrier)
	if isFollowerClosedErr(err) || isFollowerFencedErr(err) {
		// the store closed or transitioned role/fence generation after the WAL
		// append.  neither indicates WAL/memory divergence, so never latch
		// applyDiverged or NeedCatchup.
		return ReplAckMsg{
			ShardID:    f.shardID,
			Epoch:      f.epoch,
			Term:       f.term,
			OK:         false,
			LastTerm:   f.lastTerm,
			DurableLSN: f.durableLSN,
			AppliedLSN: f.appliedLSN,
			PrefixHash: f.prefixHash,
			ErrMsg:     err.Error(),
		}
	}
	if errors.Is(err, wal.ErrWALHalted) || (f.wal != nil && f.wal.Halted()) {
		return ReplAckMsg{
			ShardID:     f.shardID,
			Epoch:       f.epoch,
			Term:        f.term,
			OK:          false,
			NeedCatchup: false,
			LastTerm:    f.lastTerm,
			DurableLSN:  f.durableLSN,
			AppliedLSN:  f.appliedLSN,
			PrefixHash:  f.prefixHash,
			ErrMsg:      err.Error(),
		}
	}
	_, stDur, stStaged, _ := f.store.WALState()
	if isWALConflict && max(stDur, stStaged) <= prevTip {
		f.recordDivergenceLocked(ctx, "prefix_mismatch", err.Error())
		return f.needTruncateAckLocked(err.Error())
	}
	var overloadReason shard.OverloadReason
	if oe, isOverload := asOverloadError(err); isOverload && max(stDur, stStaged) <= prevTip {
		overloadReason = oe.Reason
		// Deliver the verified commit watermark even when the new batch
		// cannot enter a full overlay so already-durable records on
		// this follower can drain and clear overlay space.
		if verifiedCommit := f.commitLimitLocked(batch); verifiedCommit > f.store.CommittedLSN() || verifiedCommit > f.appliedLSN {
			if commitErr := f.store.ApplyReplicatedWithCommit(nil, verifiedCommit); commitErr != nil {
				if isFollowerClosedErr(commitErr) {
					return ReplAckMsg{
						ShardID:    f.shardID,
						Epoch:      f.epoch,
						Term:       f.term,
						OK:         false,
						LastTerm:   f.lastTerm,
						DurableLSN: f.durableLSN,
						AppliedLSN: f.appliedLSN,
						PrefixHash: f.prefixHash,
						ErrMsg:     commitErr.Error(),
					}
				}
				if _, commitOverload := asOverloadError(commitErr); !commitOverload {
					f.recordApplyDivergedLocked(ctx, "overlay_commit_advance", commitErr)
					return ReplAckMsg{
						ShardID:     f.shardID,
						Epoch:       f.epoch,
						Term:        f.term,
						OK:          false,
						NeedCatchup: true,
						LastTerm:    f.lastTerm,
						DurableLSN:  f.durableLSN,
						AppliedLSN:  f.appliedLSN,
						PrefixHash:  f.prefixHash,
						ErrMsg:      commitErr.Error(),
					}
				}
			}
		}
		f.appliedLSN = f.store.AppliedLSN()
	}
	needCatchup := isWALConflict
	if max(stDur, stStaged) > prevTip {
		// Step 1 appended records to the local WAL before Step 3 failed
		// in-memory apply; refuse subsequent batches until state is
		// rebuilt or caught up so retries can never silently skip records.
		f.recordApplyDivergedLocked(ctx, "apply_replicated", err)
		needCatchup = true
	} else if hs, ok := f.store.(healthCheckStore); ok && hs.UnhealthyError() != nil {
		f.recordApplyDivergedLocked(ctx, "store_unhealthy", hs.UnhealthyError())
		needCatchup = true
	} else if isWALConflict {
		f.recordDivergenceLocked(ctx, "prefix_mismatch", err.Error())
	}
	if needCatchup {
		f.needsCatchup = true
		overloadReason = shard.OverloadUnknown
	}
	return ReplAckMsg{
		ShardID:        f.shardID,
		Epoch:          f.epoch,
		Term:           f.term,
		OK:             false,
		NeedCatchup:    needCatchup,
		LastTerm:       f.lastTerm,
		DurableLSN:     f.durableLSN,
		AppliedLSN:     f.appliedLSN,
		PrefixHash:     f.prefixHash,
		ErrMsg:         err.Error(),
		OverloadReason: overloadReason,
	}
}
