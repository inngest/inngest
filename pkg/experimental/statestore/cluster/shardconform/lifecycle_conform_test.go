package shardconform_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// lifecycleExpectedFailures lists the known pre-Stage-4/5 contract violations
// in the lifecycle conformance suite. Every entry MUST fail with its exact
// typed violationCode; when a later stage fixes it, the suite fails until the
// entry is deleted.
var lifecycleExpectedFailures = map[string]ExpectedFailure{
	"lifecycle/run/primary-lsn-order-before-commit": {
		Stage:             "Stage 5.6",
		ExpectedCode:      ViolPrimaryApplyBeforeCommit,
		ExpectedSubstring: "A(",
		Reason:            "run primary mutates hot state before commit so Applied (A) exceeds Committed (C)",
	},
	"lifecycle/idem-mem/primary-lsn-order-before-commit": {
		Stage:             "Stage 4.4",
		ExpectedCode:      ViolPrimaryApplyBeforeCommit,
		ExpectedSubstring: "A(",
		Reason:            "idempotency memory primary mutates stripe map before commit so Applied (A) exceeds Committed (C)",
	},
	"lifecycle/idem-pebble/primary-lsn-order-before-commit": {
		Stage:             "Stage 4.4",
		ExpectedCode:      ViolPrimaryApplyBeforeCommit,
		ExpectedSubstring: "A(",
		Reason:            "idempotency Pebble primary mutates overlay before commit so Applied (A) exceeds Committed (C)",
	},
}

// isAmbiguousWriteErr reports whether err is a genuine post-stage ambiguous
// reply (ErrMutationOutcomeUnknown, ErrFenced, or context cancellation/timeout).
// A nil error (acknowledged!) is NEVER ambiguous.
func isAmbiguousWriteErr(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, engine.ErrMutationOutcomeUnknown) ||
		errors.Is(err, stqueue.ErrMutationOutcomeUnknown) ||
		errors.Is(err, engine.ErrFenced) ||
		errors.Is(err, stqueue.ErrFenced) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, context.Canceled)
}

// directFollowerTransport is an in-process cluster.RPCTransport that delivers
// MsgReplBatch directly from a real primary cluster.Replicator to a follower
// ShardStore, capturing delivered WAL records for reference-model verification.
type directFollowerTransport struct {
	follower ShardHarness

	mu        sync.Mutex
	delivered []wal.Record
}

func (tr *directFollowerTransport) Call(_ context.Context, _ string, msgID uint8, payload []byte) (uint8, []byte, error) {
	if msgID != cluster.MsgReplBatch {
		return 0, nil, fmt.Errorf("directFollowerTransport: unexpected msgID %d", msgID)
	}
	req, err := cluster.DecodeReplBatch(payload)
	if err != nil {
		return 0, nil, err
	}
	if len(req.Records) > 0 {
		tr.mu.Lock()
		for _, r := range req.Records {
			tr.delivered = append(tr.delivered, cloneWALRecord(r))
		}
		tr.mu.Unlock()
	}
	if err := tr.follower.Store().ApplyReplicatedWithCommit(req.Records, req.LeaderCommittedLSN); err != nil {
		return cluster.MsgReplAck, cluster.EncodeReplAck(cluster.ReplAckMsg{
			ShardID: req.ShardID,
			Epoch:   req.Epoch,
			Term:    req.Term,
			OK:      false,
		}), nil
	}
	_, dur, _, _ := tr.follower.Store().WALState()
	return cluster.MsgReplAck, cluster.EncodeReplAck(cluster.ReplAckMsg{
		ShardID:    req.ShardID,
		Epoch:      req.Epoch,
		Term:       req.Term,
		OK:         true,
		DurableLSN: dur,
		AppliedLSN: tr.follower.Store().AppliedLSN(),
	}), nil
}

func (tr *directFollowerTransport) CallBulk(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	return tr.Call(ctx, addr, msgID, payload)
}

func (tr *directFollowerTransport) lastRecord() (wal.Record, bool) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if len(tr.delivered) == 0 {
		return wal.Record{}, false
	}
	return tr.delivered[len(tr.delivered)-1], true
}

// recordID uniquely identifies a staged WAL record across truncations and term changes.
type recordID struct {
	term uint64
	lsn  uint64
	hash uint64
}

// opEntry describes one logical write tracked by the 3-set reference model.
type opEntry struct {
	key string
	val string
	id  recordID
}

// threeSetRefModel implements the plan's three-set conformance oracle:
//   - acked: client received success; MUST be present on every replica with A >= lsn
//   - failedBeforeStage: rejected before WAL stage; MUST NOT be present
//   - ambiguous: fenced/timeout/lost-reply; committed WAL records (matched by
//     record identity: term, LSN, prefix hash) are ground truth. When committed,
//     effect MUST be whole, identical across replicas, and MUST NOT disappear on
//     subsequent checks (checkpoint, reclaim, close/reopen).
type threeSetRefModel struct {
	acked             map[string]opEntry
	failedBeforeStage map[string]opEntry
	ambiguous         map[string]opEntry

	// everObservedAmbiguous remembers ambiguous keys already confirmed present so
	// they can never disappear later.
	everObservedAmbiguous map[string]string
}

func newThreeSetRefModel() *threeSetRefModel {
	return &threeSetRefModel{
		acked:                 make(map[string]opEntry),
		failedBeforeStage:     make(map[string]opEntry),
		ambiguous:             make(map[string]opEntry),
		everObservedAmbiguous: make(map[string]string),
	}
}

func (m *threeSetRefModel) recordAcked(key, val string, rec wal.Record) {
	m.acked[key] = opEntry{key: key, val: val, id: recordID{term: rec.Term, lsn: rec.LSN, hash: rec.PrefixHash}}
}

func (m *threeSetRefModel) recordFailedBeforeStage(key, val string) {
	m.failedBeforeStage[key] = opEntry{key: key, val: val}
}

func (m *threeSetRefModel) recordAmbiguous(key, val string, rec wal.Record) {
	m.ambiguous[key] = opEntry{key: key, val: val, id: recordID{term: rec.Term, lsn: rec.LSN, hash: rec.PrefixHash}}
}

// walGroundTruth holds the exact committed WAL record identities and the
// checkpointed prefix floor below which committed records were already
// checkpointed into engine storage and reclaimed from WAL.
type walGroundTruth struct {
	committedLSN    uint64
	checkpointFloor uint64
	records         map[recordID]bool
}

func (g walGroundTruth) contains(id recordID) bool {
	if id.lsn == 0 || id.lsn > g.committedLSN {
		return false
	}
	if g.records[id] {
		return true
	}
	// Records below checkpointFloor were reclaimed after engine checkpoint;
	// only records whose LSN is below checkpointFloor AND that were previously
	// confirmed committed (checked via everObservedAmbiguous) can be absent from WAL.
	return false
}

func walCommittedGroundTruth(t *testing.T, h ShardHarness, shardID uint32) walGroundTruth {
	t.Helper()
	c := h.Store().CommittedLSN()
	gt := walGroundTruth{
		committedLSN: c,
		records:      make(map[recordID]bool),
	}
	if c == 0 {
		return gt
	}
	fromLSN := h.WAL().Checkpoint(shardID)
	if fromLSN == 0 {
		fromLSN = 1
	}
	gt.checkpointFloor = fromLSN
	err := h.WAL().ReplayShardRange(shardID, fromLSN, c, func(rec wal.Record) error {
		gt.records[recordID{term: rec.Term, lsn: rec.LSN, hash: rec.PrefixHash}] = true
		return nil
	})
	require.NoError(t, err)
	return gt
}

// verifyReplica checks all 3 sets against one replica and returns observed
// ambiguous values so multi-replica parity can be asserted.
func (m *threeSetRefModel) verifyReplica(
	t *testing.T,
	ctx context.Context,
	label string,
	h ShardHarness,
	groundTruth walGroundTruth,
) map[string]string {
	t.Helper()
	wm := h.Watermarks()
	visibleLSN := wm.A
	if h.EngineKind() == EngineKV {
		visibleLSN = wm.C
	}

	// Ensure settled/reopened replicas genuinely applied/recovered every acked
	// write; an unapplied/empty reopen (A == 0 / C == 0) must never silently
	// skip the acked assertions below.
	var maxAckedLSN uint64
	for _, op := range m.acked {
		if op.id.lsn > maxAckedLSN {
			maxAckedLSN = op.id.lsn
		}
	}
	require.GreaterOrEqual(t, visibleLSN, maxAckedLSN,
		"%s: visibleLSN (%d) < maxAckedLSN (%d) (%s)", label, visibleLSN, maxAckedLSN, wm)

	// 1. Acked set: must be present on every settled/reopened replica.
	for _, op := range m.acked {
		got, ok, err := h.Read(ctx, op.key)
		require.NoError(t, err, "%s: read acked key %q", label, op.key)
		require.True(t, ok, "%s: acked key %q (lsn=%d) missing at visibleLSN=%d (%s)", label, op.key, op.id.lsn, visibleLSN, wm)
		require.Equal(t, op.val, got, "%s: acked key %q value mismatch", label, op.key)
	}

	// 2. Failed-before-stage set: must NOT be present.
	for _, op := range m.failedBeforeStage {
		if _, isAcked := m.acked[op.key]; isAcked {
			continue
		}
		got, ok, err := h.Read(ctx, op.key)
		require.NoError(t, err, "%s: read failed-before-stage key %q", label, op.key)
		require.False(t, ok, "%s: failed-before-stage key %q unexpectedly visible (val=%q)", label, op.key, got)
	}

	// 3. Ambiguous set: must match committed WAL ground truth, be whole, and never disappear.
	observed := make(map[string]string)
	for _, op := range m.ambiguous {
		got, ok, err := h.Read(ctx, op.key)
		require.NoError(t, err, "%s: read ambiguous key %q", label, op.key)

		_, previouslyConfirmed := m.everObservedAmbiguous[op.key]
		inCommittedWAL := groundTruth.contains(op.id) || (previouslyConfirmed && op.id.lsn > 0 && op.id.lsn < groundTruth.checkpointFloor)
		if inCommittedWAL {
			require.GreaterOrEqual(t, visibleLSN, op.id.lsn,
				"%s: visibleLSN (%d) < committed ambiguous key %q lsn (%d) (%s)",
				label, visibleLSN, op.key, op.id.lsn, wm)
			require.True(t, ok, "%s: committed ambiguous key %q (term=%d lsn=%d) missing from state", label, op.key, op.id.term, op.id.lsn)
			require.Equal(t, op.val, got, "%s: committed ambiguous key %q value corrupted/partial", label, op.key)
			observed[op.key] = got
			if prev, seen := m.everObservedAmbiguous[op.key]; seen {
				require.Equal(t, prev, got, "%s: ambiguous key %q changed from %q to %q", label, op.key, prev, got)
			}
			m.everObservedAmbiguous[op.key] = got
		} else {
			if prev, seen := m.everObservedAmbiguous[op.key]; seen {
				t.Fatalf("%s: previously observed ambiguous key %q (val=%q) disappeared from committed WAL", label, op.key, prev)
			}
			require.False(t, ok, "%s: uncommitted/truncated ambiguous key %q unexpectedly visible (val=%q)", label, op.key, got)
		}
	}
	return observed
}

// verifyParity asserts both replicas agree with the 3-set reference model and
// produce identical observations for every ambiguous key.
func (m *threeSetRefModel) verifyParity(
	t *testing.T,
	ctx context.Context,
	step string,
	primary, follower ShardHarness,
	shardID uint32,
) {
	t.Helper()
	gtPrimary := walCommittedGroundTruth(t, primary, shardID)
	gtFollower := walCommittedGroundTruth(t, follower, shardID)
	require.Equal(t, gtPrimary.committedLSN, gtFollower.committedLSN,
		"%s: primary CommittedLSN (%d) != follower CommittedLSN (%d)",
		step, gtPrimary.committedLSN, gtFollower.committedLSN)

	obsPrimary := m.verifyReplica(t, ctx, step+"/primary", primary, gtPrimary)
	obsFollower := m.verifyReplica(t, ctx, step+"/follower", follower, gtFollower)

	require.Equal(t, obsPrimary, obsFollower,
		"%s: observed ambiguous keys diverged between primary and follower", step)
}

// truncateToAnchor truncates a fenced shard store back to a legal committed anchor.
// Run and Idem primaries mutate memory before commit today, so TruncateUnappliedSuffix
// returns ErrSuffixAlreadyApplied and cluster.Replica falls back to TruncateWAL + RebuildFromWAL.
func truncateToAnchor(store ShardStore, anchorTerm, anchorLSN, anchorHash uint64) error {
	err := store.TruncateUnappliedSuffix(anchorLSN, anchorTerm, anchorHash)
	if errors.Is(err, engine.ErrSuffixAlreadyApplied) {
		if tErr := store.TruncateWAL(anchorTerm, anchorLSN, anchorHash); tErr != nil {
			return tErr
		}
		return store.RebuildFromWAL(anchorLSN)
	}
	return err
}

// assertLSNOrder verifies LSNOrder on h, failing immediately on any violation.
func assertLSNOrder(t *testing.T, step string, h ShardHarness, role ReplicaRole) {
	t.Helper()
	wm := h.Watermarks()
	if err := formatViolations(wm.CheckLSNOrder(h.EngineKind(), role)); err != nil {
		t.Fatalf("%s [%s/%s]: %v (%s)", step, h.FactoryName(), role, err, wm)
	}
}

// assertFenceKeepsStagedRecords fences h and strictly verifies that neither
// WALState nor the underlying WAL dropped the expected staged record.
func assertFenceKeepsStagedRecords(t *testing.T, label string, h ShardHarness, shardID uint32, stagedRec wal.Record) {
	t.Helper()
	preTerm, preDur, preStaged, preHash := h.Store().WALState()
	require.GreaterOrEqual(t, preStaged, stagedRec.LSN, "%s: staged record %d missing before Fence", label, stagedRec.LSN)

	fencedTerm, fencedLastLSN, fencedHash, err := h.Store().Fence()
	require.NoError(t, err, "%s: Fence failed", label)
	require.True(t, h.Store().IsFenced(), "%s: IsFenced must be true after Fence", label)
	require.Equal(t, preTerm, fencedTerm, "%s: Fence changed term", label)
	require.Equal(t, preDur, fencedLastLSN, "%s: FenceKeepsStagedRecords violated: returned lastLSN dropped from %d to %d", label, preDur, fencedLastLSN)
	require.GreaterOrEqual(t, fencedLastLSN, stagedRec.LSN, "%s: FenceKeepsStagedRecords violated: fencedLastLSN(%d) < stagedRec.LSN(%d)", label, fencedLastLSN, stagedRec.LSN)
	if preHash != 0 {
		require.Equal(t, preHash, fencedHash, "%s: Fence changed prefixHash", label)
	}

	postTerm, postDur, postStaged, postHash := h.Store().WALState()
	require.Equal(t, preTerm, postTerm, "%s: WALState term changed across Fence", label)
	require.Equal(t, preDur, postDur, "%s: FenceKeepsStagedRecords violated: WALState durableLSN dropped across Fence", label)
	require.Equal(t, preStaged, postStaged, "%s: FenceKeepsStagedRecords violated: WALState stagedLSN dropped across Fence", label)
	require.Equal(t, preHash, postHash, "%s: WALState prefixHash changed across Fence", label)

	// Confirm the staged record itself is still physically present in the WAL.
	var found bool
	err = h.WAL().ReplayShardRange(shardID, stagedRec.LSN, stagedRec.LSN, func(rec wal.Record) error {
		if rec.Term == stagedRec.Term && rec.LSN == stagedRec.LSN && rec.PrefixHash == stagedRec.PrefixHash {
			found = true
		}
		return nil
	})
	require.NoError(t, err, "%s: ReplayShardRange after Fence", label)
	require.True(t, found, "%s: FenceKeepsStagedRecords violated: staged WAL record (term=%d lsn=%d) disappeared from WAL", label, stagedRec.Term, stagedRec.LSN)
}

// verifyAckedOutcome verifies the client-visible PutOutcome matches the
// committed WAL record and logical write payload.
func verifyAckedOutcome(t *testing.T, label string, outcome PutOutcome, val string, rec wal.Record) {
	t.Helper()
	require.True(t, outcome.Applied, "%s: acked Put must report Applied=true outcome", label)
	require.Equal(t, len(val), outcome.ValueLen, "%s: outcome ValueLen mismatch (%s)", label, outcome.Summary)
	if outcome.LSN > 0 {
		require.Equal(t, rec.LSN, outcome.LSN, "%s: outcome LSN (%d) != committed WAL record LSN (%d) (%s)",
			label, outcome.LSN, rec.LSN, outcome.Summary)
	}
}

// verifyKVNoUncommittedReadLeak stages one KV write and pauses inside the
// ReplicationHook BEFORE commit to verify:
//  1. A concurrent reader MUST NOT see the uncommitted value before commit.
//  2. A concurrent waiting reader blocks until commit and then observes the
//     exact committed value once commit advances.
func verifyKVNoUncommittedReadLeak(
	t *testing.T,
	ctx context.Context,
	primary, follower ShardHarness,
	model *threeSetRefModel,
) {
	t.Helper()
	const (
		key = "kv-uncommitted-isolation"
		val = "must-not-leak-before-commit"
	)

	stagedCh := make(chan wal.Record, 1)
	releaseCh := make(chan struct{})

	primary.Store().SetReplicationHook(replicationHookFunc(func(_ context.Context, rec wal.Record) error {
		cp := cloneWALRecord(rec)
		stagedCh <- cp
		<-releaseCh
		if err := follower.Store().ApplyReplicatedWithCommit([]wal.Record{cp}, cp.LSN); err != nil {
			return err
		}
		primary.Store().SetCommittedLSN(cp.LSN)
		return nil
	}))

	type putResult struct {
		outcome PutOutcome
		err     error
	}
	putDone := make(chan putResult, 1)
	go func() {
		out, err := primary.PutWithOutcome(ctx, key, val)
		putDone <- putResult{outcome: out, err: err}
	}()

	// Wait until the KV write is staged in WAL + overlay, strictly BEFORE commit.
	var stagedRec wal.Record
	select {
	case stagedRec = <-stagedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for KV write to stage in ReplicationHook")
	}
	require.Less(t, primary.Store().CommittedLSN(), stagedRec.LSN,
		"KV write must still be uncommitted while paused in ReplicationHook")

	// Reader 1 (short deadline): MUST NOT return the uncommitted value before commit!
	leakCtx, cancelLeak := context.WithTimeout(ctx, 25*time.Millisecond)
	gotLeak, okLeak, leakErr := primary.Read(leakCtx, key)
	cancelLeak()
	if okLeak || (leakErr == nil && gotLeak == val) {
		close(releaseCh)
		<-putDone
		t.Fatalf("KV uncommitted read leak: concurrent reader observed (%q, ok=%v, err=%v) for uncommitted key %q (LSN=%d > C=%d)",
			gotLeak, okLeak, leakErr, key, stagedRec.LSN, primary.Store().CommittedLSN())
	}
	// Either the reader blocked waiting for commit (DeadlineExceeded) or returned
	// absent before commit (ok==false, err==nil).
	if leakErr != nil {
		require.ErrorIs(t, leakErr, context.DeadlineExceeded,
			"concurrent KV read before commit returned unexpected error: %v", leakErr)
	}

	// Reader 2 (full context): starts before commit, blocks on WaitCommitted,
	// and MUST see the exact value once commit is released.
	type readResult struct {
		val string
		ok  bool
		err error
	}
	waitReaderDone := make(chan readResult, 1)
	go func() {
		v, ok, err := primary.Read(ctx, key)
		waitReaderDone <- readResult{val: v, ok: ok, err: err}
	}()

	// Release hook -> replicates and commits stagedRec.
	close(releaseCh)

	pr := <-putDone
	require.NoError(t, pr.err, "KV uncommitted-isolation Put must succeed after release")
	verifyAckedOutcome(t, "kv-uncommitted-isolation", pr.outcome, val, stagedRec)

	require.NoError(t, primary.AdvanceAndApply(ctx, stagedRec.LSN))
	require.NoError(t, follower.AdvanceAndApply(ctx, stagedRec.LSN))

	select {
	case rr := <-waitReaderDone:
		require.NoError(t, rr.err, "waiting KV reader after commit")
		require.True(t, rr.ok, "waiting KV reader must observe committed key")
		require.Equal(t, val, rr.val, "waiting KV reader value mismatch")
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for concurrent KV reader after commit")
	}

	model.recordAcked(key, val, stagedRec)
	assertLSNOrder(t, "kv-uncommitted-isolation-primary", primary, RolePrimary)
	assertLSNOrder(t, "kv-uncommitted-isolation-follower", follower, RoleFollower)
}

// TestShardLifecycleConformance runs the Stage 1.2 lifecycle conformance script
// and 3-set reference model across all 7 engine factories.
func TestShardLifecycleConformance(t *testing.T) {
	for idx, factory := range allFactories() {
		factory := factory
		shardID := uint32(100 + idx)
		t.Run(factory.Name, func(t *testing.T) {
			runLifecycleConformForFactory(t, factory, shardID)
		})
	}
}

func runLifecycleConformForFactory(t *testing.T, factory Factory, shardID uint32) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_765_000_000, 0))
	model := newThreeSetRefModel()

	primary := factory.New(t, HarnessOptions{
		ShardID:        shardID,
		Clock:          clk,
		Seed:           uint64(shardID*10 + 1),
		StartFenced:    true,
		CommitTracking: true,
	})
	follower := factory.New(t, HarnessOptions{
		ShardID:        shardID,
		Clock:          clk,
		Seed:           uint64(shardID*10 + 2),
		StartFenced:    true,
		CommitTracking: true,
	})

	// Step 0: Initial fenced state obeys LSNOrder.
	require.True(t, primary.Store().IsFenced())
	require.True(t, follower.Store().IsFenced())
	assertLSNOrder(t, "init-primary", primary, RolePrimary)
	assertLSNOrder(t, "init-follower", follower, RoleFollower)

	// Step 1: Fence BEFORE stage — writes must fail with ErrFenced and leave no effect.
	fencedOut, err := primary.PutWithOutcome(ctx, "fenced-before-stage", "must-not-exist")
	require.Error(t, err, "write while fenced must fail")
	require.False(t, fencedOut.Applied, "fenced write must not report Applied outcome")
	model.recordFailedBeforeStage("fenced-before-stage", "must-not-exist")
	assertLSNOrder(t, "after-fenced-put", primary, RolePrimary)

	// Step 2: Promote primary to term 1 and append term barrier; replicate barrier to follower.
	primary.Store().Unfence(1)
	require.False(t, primary.Store().IsFenced())
	require.Equal(t, uint64(1), primary.Store().Term())

	b1LSN, err := primary.Store().AppendTermBarrier(1)
	require.NoError(t, err)
	require.Equal(t, uint64(1), b1LSN)
	require.NoError(t, primary.Store().FlushWAL())

	b1Term, b1Dur, _, b1Hash := primary.Store().WALState()
	require.Equal(t, uint64(1), b1Term)
	require.Equal(t, b1LSN, b1Dur)

	follower.Store().UnfenceFollower(1)
	b1Rec := wal.Record{
		Type:       wal.RecTermBarrier,
		ShardID:    shardID,
		Term:       1,
		LSN:        b1LSN,
		PrefixHash: b1Hash,
		Payload:    wal.EncodeTermBarrier(wal.TermBarrierPayload{Term: 1, PrevTerm: 0, PrevLSN: 0}),
	}
	require.NoError(t, follower.Store().ApplyReplicatedWithCommit([]wal.Record{b1Rec}, b1LSN))
	require.NoError(t, primary.AdvanceAndApply(ctx, b1LSN))
	require.NoError(t, follower.AdvanceAndApply(ctx, b1LSN))
	assertLSNOrder(t, "after-term1-barrier-primary", primary, RolePrimary)
	assertLSNOrder(t, "after-term1-barrier-follower", follower, RoleFollower)

	// Step 3: Caller validation failure BEFORE stage leaves no state and obeys LSNOrder.
	beforeInvalid := primary.Watermarks()
	rejectedKey, err := primary.PutInvalid(ctx)
	require.Error(t, err, "PutInvalid must fail validation")
	afterInvalid := primary.Watermarks()
	require.Equal(t, beforeInvalid.S, afterInvalid.S, "PutInvalid must not advance S")
	require.Equal(t, beforeInvalid.D, afterInvalid.D, "PutInvalid must not advance D")
	require.Equal(t, beforeInvalid.C, afterInvalid.C, "PutInvalid must not advance C")
	require.Equal(t, beforeInvalid.A, afterInvalid.A, "PutInvalid must not advance A")
	if rejectedKey != "" {
		model.recordFailedBeforeStage(rejectedKey, "bad")
	}
	assertLSNOrder(t, "after-put-invalid", primary, RolePrimary)

	// Step 4: Stage -> (mid-N1 check) -> Replicate -> Commit -> Apply (normal acked path).
	// During the ReplicationHook, the record has been staged on the primary WAL
	// but NOT yet committed. Check LSNOrder here to verify the pre-commit watermark
	// contract (catching the known Stage 0 A > C violations on runs and idem).
	var (
		capturedMu       sync.Mutex
		capturedRecs     []wal.Record
		midN1CheckOnce   sync.Once
		midN1OrderErr    error
		hookErrToReturn  error
		autoCommitInHook = true
	)
	primary.Store().SetReplicationHook(replicationHookFunc(func(_ context.Context, rec wal.Record) error {
		cp := cloneWALRecord(rec)
		capturedMu.Lock()
		capturedRecs = append(capturedRecs, cp)
		injectErr := hookErrToReturn
		autoCommit := autoCommitInHook
		capturedMu.Unlock()

		midN1CheckOnce.Do(func() {
			wm := primary.Watermarks()
			vs := wm.CheckLSNOrder(primary.EngineKind(), RolePrimary)
			if len(vs) == 1 && wm.A > wm.C {
				// Emit typed ViolPrimaryApplyBeforeCommit ONLY when the sole
				// violation is A > C; any other watermark violation stays untyped
				// so it fails loudly even on xfailed engines.
				midN1OrderErr = newViolation(ViolPrimaryApplyBeforeCommit, "%s (%s)", formatViolations(vs).Error(), wm)
			} else if len(vs) > 0 {
				midN1OrderErr = formatViolations(vs)
			}
		})

		if injectErr != nil {
			return injectErr
		}
		if autoCommit {
			if err := follower.Store().ApplyReplicatedWithCommit([]wal.Record{cp}, cp.LSN); err != nil {
				return err
			}
			primary.Store().SetCommittedLSN(cp.LSN)
		}
		return nil
	}))

	// Perform 3 acked writes in term 1 and verify each returned outcome.
	for i := 1; i <= 3; i++ {
		k := fmt.Sprintf("acked-t1-k%d", i)
		v := fmt.Sprintf("val-t1-%d", i)
		outcome, putErr := primary.PutWithOutcome(ctx, k, v)
		require.NoError(t, putErr)
		capturedMu.Lock()
		lastRec := capturedRecs[len(capturedRecs)-1]
		capturedMu.Unlock()
		verifyAckedOutcome(t, fmt.Sprintf("acked-t1-%d", i), outcome, v, lastRec)
		require.NoError(t, primary.AdvanceAndApply(ctx, lastRec.LSN))
		require.NoError(t, follower.AdvanceAndApply(ctx, lastRec.LSN))
		model.recordAcked(k, v, lastRec)
		assertLSNOrder(t, fmt.Sprintf("acked-t1-%d-primary", i), primary, RolePrimary)
		assertLSNOrder(t, fmt.Sprintf("acked-t1-%d-follower", i), follower, RoleFollower)
	}

	// Enforce strict typed expected-failure check on the mid-N1 (before commit) LSNOrder!
	midN1ID := fmt.Sprintf("lifecycle/%s/primary-lsn-order-before-commit", factory.Name)
	checkExpectation(t, lifecycleExpectedFailures, midN1ID, midN1OrderErr)

	// Step 4b (KV): Verify a concurrent reader NEVER observes an uncommitted write
	// before commit, and observes it cleanly once commit advances.
	if factory.Kind == EngineKV {
		verifyKVNoUncommittedReadLeak(t, ctx, primary, follower, model)
	}

	model.verifyParity(t, ctx, "after-acked-t1", primary, follower, shardID)

	// Step 5: Ambiguous Case A — lost reply after WAL stage & replication, then committed.
	// Client sees ErrMutationOutcomeUnknown, but quorum actually commits the record.
	capturedMu.Lock()
	hookErrToReturn = nil
	autoCommitInHook = false
	beforeAmbigA := len(capturedRecs)
	capturedMu.Unlock()

	primary.Store().SetReplicationHook(replicationHookFunc(func(_ context.Context, rec wal.Record) error {
		cp := cloneWALRecord(rec)
		capturedMu.Lock()
		capturedRecs = append(capturedRecs, cp)
		capturedMu.Unlock()
		// Replicate durably to follower (uncommitted), then return ambiguous error to caller!
		if err := follower.Store().ApplyReplicatedWithCommit([]wal.Record{cp}, follower.Store().CommittedLSN()); err != nil {
			return err
		}
		return engine.ErrMutationOutcomeUnknown
	}))

	ambigAOut, err := primary.PutWithOutcome(ctx, "ambig-committed", "whole-ambig-val")
	require.Error(t, err, "simulated lost reply must return error to caller")
	require.False(t, ambigAOut.Applied, "ambiguous write must not report Applied outcome")
	require.True(t, isAmbiguousWriteErr(err), "ambig-committed must return an ambiguous write error, got: %v", err)
	capturedMu.Lock()
	require.Greater(t, len(capturedRecs), beforeAmbigA)
	ambigARec := capturedRecs[len(capturedRecs)-1]
	capturedMu.Unlock()
	model.recordAmbiguous("ambig-committed", "whole-ambig-val", ambigARec)

	// Quorum now commits the ambiguous record on both replicas.
	require.NoError(t, primary.AdvanceAndApply(ctx, ambigARec.LSN))
	require.NoError(t, follower.AdvanceAndApply(ctx, ambigARec.LSN))
	assertLSNOrder(t, "ambig-A-committed-primary", primary, RolePrimary)
	assertLSNOrder(t, "ambig-A-committed-follower", follower, RoleFollower)
	model.verifyParity(t, ctx, "after-ambig-A-committed", primary, follower, shardID)

	// Step 6: Fence AFTER stage / BEFORE commit (N1 mid-write fence) + Ambiguous Case B (truncated).
	// Record is staged in WAL, NOT replicated/committed; primary is fenced, verifying
	// FenceKeepsStagedRecords strictly, and then truncated back to committed anchor.
	committedAnchorTerm, committedAnchorLSN, _, committedAnchorHash := primary.Store().WALState()
	require.Equal(t, ambigARec.LSN, committedAnchorLSN)

	primary.Store().SetReplicationHook(replicationHookFunc(func(_ context.Context, rec wal.Record) error {
		cp := cloneWALRecord(rec)
		capturedMu.Lock()
		capturedRecs = append(capturedRecs, cp)
		capturedMu.Unlock()
		// Do NOT replicate to follower, do NOT commit; simulate fence/abort before commit.
		return engine.ErrFenced
	}))

	beforeAmbigB := len(capturedRecs)
	ambigBOut, err := primary.PutWithOutcome(ctx, "ambig-truncated", "must-vanish")
	require.Error(t, err)
	require.False(t, ambigBOut.Applied, "fenced post-stage write must not report Applied outcome")
	require.True(t, isAmbiguousWriteErr(err), "ambig-truncated must return an ambiguous write error, got: %v", err)
	capturedMu.Lock()
	require.Greater(t, len(capturedRecs), beforeAmbigB)
	ambigBRec := capturedRecs[len(capturedRecs)-1]
	capturedMu.Unlock()
	model.recordAmbiguous("ambig-truncated", "must-vanish", ambigBRec)

	// Fence primary: strictly verify FenceKeepsStagedRecords!
	assertFenceKeepsStagedRecords(t, "step6-primary-fence", primary, shardID, ambigBRec)

	// Truncate primary back to committedAnchorLSN (legal anchor == C).
	require.NoError(t, truncateToAnchor(primary.Store(), committedAnchorTerm, committedAnchorLSN, committedAnchorHash))
	_, afterTruncDur, afterTruncStaged, afterTruncHash := primary.Store().WALState()
	require.Equal(t, committedAnchorLSN, afterTruncDur)
	require.Equal(t, committedAnchorLSN, afterTruncStaged)
	require.Equal(t, committedAnchorHash, afterTruncHash)
	assertLSNOrder(t, "after-primary-truncate-ambig-B", primary, RolePrimary)

	// Step 7: Truncate at EACH legal anchor on follower (and reject illegal truncate < C).
	// Stage two uncommitted records on follower (LSN C+1, C+2) with leaderCommittedLSN = C.
	// Inspect and classify EVERY Put's actual return error IMMEDIATELY before any truncation!
	primary.Store().Unfence(1)
	var uncommittedRecs []wal.Record
	primary.Store().SetReplicationHook(replicationHookFunc(func(_ context.Context, rec wal.Record) error {
		cp := cloneWALRecord(rec)
		uncommittedRecs = append(uncommittedRecs, cp)
		// Stage on follower WITHOUT advancing commit!
		if err := follower.Store().ApplyReplicatedWithCommit([]wal.Record{cp}, committedAnchorLSN); err != nil {
			return err
		}
		return engine.ErrMutationOutcomeUnknown
	}))

	suffixOps := []struct {
		key string
		val string
	}{
		{key: "suffix-1", val: "s1"},
		{key: "suffix-2", val: "s2"},
	}
	for i, op := range suffixOps {
		beforeLen := len(uncommittedRecs)
		out, putErr := primary.PutWithOutcome(ctx, op.key, op.val)
		require.Len(t, uncommittedRecs, beforeLen+1, "suffix write %q must stage exactly one WAL record", op.key)
		rec := uncommittedRecs[len(uncommittedRecs)-1]
		require.Equal(t, committedAnchorLSN+uint64(i+1), rec.LSN)

		// CRITICAL: Inspect the ACTUAL reply BEFORE any truncation!
		// Because C == committedAnchorLSN < rec.LSN, returning nil (acknowledged)
		// is a durability violation and MUST fail immediately rather than being
		// silently reclassified as ambiguous after truncation.
		if putErr == nil {
			t.Fatalf("staged uncommitted suffix write %q (LSN=%d > C=%d) unexpectedly returned nil (acknowledged before commit; outcome=%s)",
				op.key, rec.LSN, committedAnchorLSN, out.Summary)
		}
		require.False(t, out.Applied, "uncommitted suffix write %q must not report Applied outcome", op.key)
		require.True(t, isAmbiguousWriteErr(putErr),
			"staged suffix write %q (LSN=%d) must return an ambiguous error (ErrMutationOutcomeUnknown/ErrFenced/timeout), got: %v",
			op.key, rec.LSN, putErr)
		model.recordAmbiguous(op.key, op.val, rec)
	}
	recS1 := uncommittedRecs[0]
	recS2 := uncommittedRecs[1]

	// Follower now has durable uncommitted suffix [C+1, C+2] above C.
	assertLSNOrder(t, "follower-with-uncommitted-suffix", follower, RoleFollower)
	_, folDur, _, _ := follower.Store().WALState()
	require.Equal(t, recS2.LSN, folDur)
	require.Equal(t, committedAnchorLSN, follower.Store().CommittedLSN())

	// Legal anchor 1: fence follower (verifying FenceKeepsStagedRecords), then
	// truncate from C+2 down to C+1 (dropping only C+2).
	assertFenceKeepsStagedRecords(t, "step7-follower-fence", follower, shardID, recS2)
	require.NoError(t, follower.Store().TruncateUnappliedSuffix(recS1.LSN, recS1.Term, recS1.PrefixHash))
	_, folDurAfter1, _, _ := follower.Store().WALState()
	require.Equal(t, recS1.LSN, folDurAfter1)
	assertLSNOrder(t, "follower-truncate-to-C+1", follower, RoleFollower)

	// Legal anchor 2: truncate follower from C+1 down to C (dropping C+1 as well).
	require.NoError(t, follower.Store().TruncateUnappliedSuffix(committedAnchorLSN, committedAnchorTerm, committedAnchorHash))
	_, folDurAfter2, _, _ := follower.Store().WALState()
	require.Equal(t, committedAnchorLSN, folDurAfter2)
	assertLSNOrder(t, "follower-truncate-to-C", follower, RoleFollower)

	// Illegal anchor: truncating below committed C (e.g. anchorLSN = 1 < C) MUST fail!
	if committedAnchorLSN > 1 {
		err = follower.Store().TruncateUnappliedSuffix(b1LSN, b1Term, b1Hash)
		require.Error(t, err, "truncating below committed C must be rejected")
	}

	// Clean up primary's uncommitted suffix so both replicas match at committedAnchorLSN.
	assertFenceKeepsStagedRecords(t, "step7-primary-fence", primary, shardID, recS2)
	require.NoError(t, truncateToAnchor(primary.Store(), committedAnchorTerm, committedAnchorLSN, committedAnchorHash))
	assertLSNOrder(t, "primary-realigned-at-anchor", primary, RolePrimary)

	// Step 8: Promote follower -> new primary (term 2), demote old primary -> follower (term 2),
	// and drive term-2 replication through a REAL primary *cluster.Replicator so
	// HasQ=true and C <= Q <= D are genuinely exercised across all 7 factories!
	newPrimary := follower
	newFollower := primary

	newPrimary.Store().Unfence(2)
	require.False(t, newPrimary.Store().IsFenced())
	require.Equal(t, uint64(2), newPrimary.Store().Term())

	b2LSN, err := newPrimary.Store().AppendTermBarrier(2)
	require.NoError(t, err)
	require.Equal(t, committedAnchorLSN+1, b2LSN)
	require.NoError(t, newPrimary.Store().FlushWAL())
	_, _, _, b2Hash := newPrimary.Store().WALState()

	newFollower.Store().UnfenceFollower(2)
	require.Equal(t, uint64(2), newFollower.Store().Term())
	b2Rec := wal.Record{
		Type:       wal.RecTermBarrier,
		ShardID:    shardID,
		Term:       2,
		LSN:        b2LSN,
		PrefixHash: b2Hash,
		Payload: wal.EncodeTermBarrier(wal.TermBarrierPayload{
			Term:     2,
			PrevTerm: committedAnchorTerm,
			PrevLSN:  committedAnchorLSN,
		}),
	}
	require.NoError(t, newFollower.Store().ApplyReplicatedWithCommit([]wal.Record{b2Rec}, b2LSN))
	require.NoError(t, newPrimary.AdvanceAndApply(ctx, b2LSN))
	require.NoError(t, newFollower.AdvanceAndApply(ctx, b2LSN))
	assertLSNOrder(t, "promote-term2-primary", newPrimary, RolePrimary)
	assertLSNOrder(t, "demote-term2-follower", newFollower, RoleFollower)

	// Attach a real primary cluster.Replicator for term 2 so Watermarks() exposes
	// real Q (quorum commit) with HasQ=true.
	replTransport := &directFollowerTransport{follower: newFollower}
	replTail := cluster.NewTail(1<<20, 64)
	replTail.ResetWithState(2, b2LSN, b2Hash)
	rep := cluster.NewReplicator(cluster.ReplicatorConfig{
		ShardID:     shardID,
		NodeID:      "n1",
		Epoch:       2,
		Term:        2,
		BaseLSN:     b2LSN,
		Replicas:    []string{"n1", "n2"},
		InSync:      []string{"n1", "n2"},
		Clock:       clk,
		Transport:   replTransport,
		Tail:        replTail,
		WAL:         newPrimary.WAL(),
		ResolveAddr: func(nodeID string) string { return nodeID },
		OnCommitted: func(lsn uint64) {
			newPrimary.Store().SetCommittedLSN(lsn)
		},
	})
	defer func() {
		newPrimary.AttachReplicator(nil)
		rep.Stop()
	}()
	newPrimary.AttachReplicator(rep)
	newPrimary.Store().SetReplicationHook(rep)
	newPrimary.Store().SetReadCommitWaiter(rep.WaitCommitted)

	// Verify real Q is exposed with HasQ=true right after attaching Replicator.
	initQWM := newPrimary.Watermarks()
	require.True(t, initQWM.HasQ, "primary with attached Replicator must expose HasQ=true")
	require.Equal(t, b2LSN, initQWM.Q, "initial Replicator Q must equal BaseLSN")
	assertLSNOrder(t, "term2-replicator-init", newPrimary, RolePrimary)

	// Replicate term-2 acked writes from newPrimary -> newFollower through Replicator.
	for i := 1; i <= 2; i++ {
		k := fmt.Sprintf("acked-t2-k%d", i)
		v := fmt.Sprintf("val-t2-%d", i)
		outcome, putErr := newPrimary.PutWithOutcome(ctx, k, v)
		require.NoError(t, putErr)
		lastRec, ok := replTransport.lastRecord()
		require.True(t, ok, "Replicator must deliver WAL record to follower")
		verifyAckedOutcome(t, fmt.Sprintf("acked-t2-%d", i), outcome, v, lastRec)

		require.NoError(t, newPrimary.AdvanceAndApply(ctx, lastRec.LSN))
		require.NoError(t, newFollower.AdvanceAndApply(ctx, lastRec.LSN))
		model.recordAcked(k, v, lastRec)

		wmPrim := newPrimary.Watermarks()
		require.True(t, wmPrim.HasQ, "primary Watermarks must report HasQ=true during Replicator phase")
		require.Equal(t, lastRec.LSN, wmPrim.Q, "primary Replicator Q must advance to %d", lastRec.LSN)
		assertLSNOrder(t, fmt.Sprintf("acked-t2-%d-primary", i), newPrimary, RolePrimary)
		assertLSNOrder(t, fmt.Sprintf("acked-t2-%d-follower", i), newFollower, RoleFollower)
	}
	model.verifyParity(t, ctx, "after-promote-demote-writes", newPrimary, newFollower, shardID)

	// Detach & stop Replicator before fencing/reopening; verify HasQ explicitly returns to false.
	newPrimary.Store().SetReplicationHook(nil)
	newPrimary.Store().SetReadCommitWaiter(nil)
	newPrimary.AttachReplicator(nil)
	rep.Stop()
	require.False(t, newPrimary.Watermarks().HasQ, "HasQ must be false once Replicator is detached")

	// Step 9: Fence AFTER commit — committed writes remain visible and durable.
	_, _, _, err = newPrimary.Store().Fence()
	require.NoError(t, err)
	assertLSNOrder(t, "after-fence-post-commit", newPrimary, RolePrimary)
	newPrimary.Store().Unfence(2)

	// Step 10: Checkpoint, Reclaim, and FileSnapshotStore check.
	// Verify real engine K advances on engines that expose K (KV and Queue).
	_, err = newPrimary.Checkpoint(ctx)
	require.NoError(t, err)
	// every record is committed here, so a checkpoint moves each overlay
	// entry into the engine.  an entry left in the overlay was not persisted.
	require.True(t, newPrimary.MidBatchOverlayEmpty(), "primary checkpoint left committed entries in the overlay")
	require.NoError(t, newPrimary.Reclaim(ctx))
	wmAfterCkptPrim := newPrimary.Watermarks()
	if wmAfterCkptPrim.HasK {
		require.Greater(t, wmAfterCkptPrim.K, uint64(0), "checkpoint must advance real K > 0 on %s", factory.Name)
	}
	assertLSNOrder(t, "after-reclaim-primary", newPrimary, RolePrimary)

	_, err = newFollower.Checkpoint(ctx)
	require.NoError(t, err)
	require.True(t, newFollower.MidBatchOverlayEmpty(), "follower checkpoint left committed entries in the overlay")
	require.NoError(t, newFollower.Reclaim(ctx))
	wmAfterCkptFol := newFollower.Watermarks()
	if wmAfterCkptFol.HasK {
		require.Greater(t, wmAfterCkptFol.K, uint64(0), "follower checkpoint must advance real K > 0 on %s", factory.Name)
	}
	assertLSNOrder(t, "after-reclaim-follower", newFollower, RoleFollower)

	verifyFileSnapshotReadRoundTrip(t, newPrimary)
	assertLSNOrder(t, "after-snapshot-read-primary", newPrimary, RolePrimary)

	// Step 11: Close and Reopen both replicas on the exact same storage, then
	// verify LSNOrder and full 3-set reference model (including that committed
	// ambiguous writes never disappear across restart).
	require.NoError(t, newPrimary.Reopen(ctx))
	require.NoError(t, newFollower.Reopen(ctx))

	// Unfence reopened replicas so reads under CommitTracking are allowed.
	newPrimary.Store().Unfence(2)
	newFollower.Store().Unfence(2)

	assertLSNOrder(t, "after-reopen-primary", newPrimary, RolePrimary)
	assertLSNOrder(t, "after-reopen-follower", newFollower, RoleFollower)
	model.verifyParity(t, ctx, "after-reopen", newPrimary, newFollower, shardID)
}

// n1FencePoint names one place in the N1 primary write where the test fences
// the primary.
type n1FencePoint string

const (
	// the record is durable in the primary WAL and the follower has no copy.
	fenceAfterLocalDurable n1FencePoint = "after-local-durable"
	// the record is durable on the primary and the follower and is not committed.
	fenceAfterFollowerDurable n1FencePoint = "after-follower-durable"
	// the caller waits for the commit point to reach its record.
	fenceWhileCallerWaitsForCommit n1FencePoint = "while-caller-waits-for-commit"
	// the store has the commit point and the test has not run apply.
	fenceAfterCommitBeforeApply n1FencePoint = "after-commit-before-apply"
	// the engine apply of the record is in progress.
	fenceDuringApply n1FencePoint = "during-apply"
	// the caller has its acknowledgement and the test has not run apply.
	fenceAfterOutcome n1FencePoint = "after-outcome"
)

var allN1FencePoints = []n1FencePoint{
	fenceAfterLocalDurable,
	fenceAfterFollowerDurable,
	fenceWhileCallerWaitsForCommit,
	fenceAfterCommitBeforeApply,
	fenceDuringApply,
	fenceAfterOutcome,
}

// n1FenceExpectedFailures lists the fence points that a factory cannot reach
// before its runtime stage.
var n1FenceExpectedFailures = map[string]ExpectedFailure{
	"n1fence/run/during-apply": {
		Stage:             "Stage 5.6",
		ExpectedCode:      ViolFaultInjectionUnsupported,
		ExpectedSubstring: "no apply step after commit",
		Reason:            "record/engine.Engine applies each mutation before commit",
	},
	"n1fence/idem-mem/during-apply": {
		Stage:             "Stage 4.4",
		ExpectedCode:      ViolFaultInjectionUnsupported,
		ExpectedSubstring: "no apply step after commit",
		Reason:            "IdemStore applies each claim before commit",
	},
	"n1fence/idem-pebble/during-apply": {
		Stage:             "Stage 4.4",
		ExpectedCode:      ViolFaultInjectionUnsupported,
		ExpectedSubstring: "no apply step after commit",
		Reason:            "IdemStore applies each claim before commit",
	},
}

// n1PutResult is the reply that one PutWithOutcome call gave its caller.
type n1PutResult struct {
	outcome PutOutcome
	err     error
}

// TestFenceAtEachN1Step fences the primary at each N1 step that the test can
// reach through the replication hook, the commit waiter and the engine apply
// hooks of the harness.  the fence must keep the staged record in the WAL.
// after Unfence, commit and apply, the record must be visible and the caller
// reply must be an acknowledgement or an ambiguous error.
func TestFenceAtEachN1Step(t *testing.T) {
	for fIdx, factory := range allFactories() {
		factory := factory
		t.Run(factory.Name, func(t *testing.T) {
			for pIdx, point := range allN1FencePoints {
				point := point
				shardID := uint32(300 + fIdx*10 + pIdx)
				t.Run(string(point), func(t *testing.T) {
					id := fmt.Sprintf("n1fence/%s/%s", factory.Name, point)
					checkExpectation(t, n1FenceExpectedFailures, id, runN1FencePoint(t, factory, shardID, point))
				})
			}
		})
	}
}

// openN1FencePair opens a primary in term 1 and a follower that has the term
// barrier.  both have commit tracking on.
func openN1FencePair(t *testing.T, factory Factory, shardID uint32) (primary, follower ShardHarness) {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_000_000, 0))
	primary = factory.New(t, HarnessOptions{
		ShardID:        shardID,
		Clock:          clk,
		Seed:           uint64(shardID*10 + 1),
		StartFenced:    true,
		CommitTracking: true,
	})
	follower = factory.New(t, HarnessOptions{
		ShardID:        shardID,
		Clock:          clk,
		Seed:           uint64(shardID*10 + 2),
		StartFenced:    true,
		CommitTracking: true,
	})
	primary.Store().Unfence(1)
	bLSN, err := primary.Store().AppendTermBarrier(1)
	require.NoError(t, err)
	require.NoError(t, primary.Store().FlushWAL())
	_, _, _, bHash := primary.Store().WALState()
	follower.Store().UnfenceFollower(1)
	require.NoError(t, follower.Store().ApplyReplicatedWithCommit([]wal.Record{{
		Type:       wal.RecTermBarrier,
		ShardID:    shardID,
		Term:       1,
		LSN:        bLSN,
		PrefixHash: bHash,
		Payload:    wal.EncodeTermBarrier(wal.TermBarrierPayload{Term: 1}),
	}}, bLSN))
	require.NoError(t, primary.AdvanceAndApply(ctx, bLSN))
	require.NoError(t, follower.AdvanceAndApply(ctx, bLSN))
	return primary, follower
}

// runN1FencePoint stages one write, fences the primary at point, and checks
// that the write survives the fence.  it returns a typed violation when the
// write is lost.
func runN1FencePoint(t *testing.T, factory Factory, shardID uint32, point n1FencePoint) error {
	t.Helper()
	ctx := context.Background()
	primary, follower := openN1FencePair(t, factory, shardID)
	hooker, hasApplyHook := primary.(interface{ SetApplyHook(func()) })
	if point == fenceDuringApply {
		if !hasApplyHook {
			return newViolation(ViolFaultInjectionUnsupported,
				"%s has no apply step after commit to fence in", factory.Name)
		}
		if primary.EngineKind() == EngineQueue {
			// a cold item makes every queue enqueue apply look up the cold index.
			primary.Store().SetReplicationHook(replicationHookFunc(func(_ context.Context, rec wal.Record) error {
				cp := cloneWALRecord(rec)
				if err := follower.Store().ApplyReplicatedWithCommit([]wal.Record{cp}, cp.LSN); err != nil {
					return err
				}
				primary.Store().SetCommittedLSN(cp.LSN)
				return nil
			}))
			require.NoError(t, primary.PrepareForReadFault(ctx, "n1-cold-seed", "cold"))
			_, dur, _, _ := primary.Store().WALState()
			require.NoError(t, follower.AdvanceAndApply(ctx, dur))
		}
	}
	key := "n1-" + string(point)
	val := "val-" + string(point)

	// the commit waiter stands in for the replicator.  it returns when the
	// store has the commit point and returns ErrFenced when the store is
	// fenced, which is what Replicator.WaitCommitted does on a fenced shard.
	primary.Store().SetReadCommitWaiter(func(ctx context.Context, lsn uint64) error {
		for {
			if primary.Store().CommittedLSN() >= lsn {
				return nil
			}
			if primary.Store().IsFenced() {
				return engine.ErrFenced
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(100 * time.Microsecond):
			}
		}
	})
	defer primary.Store().SetReadCommitWaiter(nil)

	staged := make(chan wal.Record, 1)
	replicate := point != fenceAfterLocalDurable
	callerWaits := point == fenceWhileCallerWaitsForCommit || point == fenceDuringApply
	primary.Store().SetReplicationHook(replicationHookFunc(func(_ context.Context, rec wal.Record) error {
		cp := cloneWALRecord(rec)
		if replicate {
			if err := follower.Store().ApplyReplicatedWithCommit([]wal.Record{cp}, follower.Store().CommittedLSN()); err != nil {
				return err
			}
		}
		staged <- cp
		switch {
		case point == fenceAfterOutcome:
			primary.Store().SetCommittedLSN(cp.LSN)
			return nil
		case callerWaits:
			return nil
		default:
			return engine.ErrMutationOutcomeUnknown
		}
	}))
	defer primary.Store().SetReplicationHook(nil)

	putDone := make(chan n1PutResult, 1)
	go func() {
		out, err := primary.PutWithOutcome(ctx, key, val)
		putDone <- n1PutResult{
			outcome: out,
			err:     err,
		}
	}()
	var rec wal.Record
	select {
	case rec = <-staged:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s: write did not reach the replication hook", point)
	}
	label := fmt.Sprintf("n1fence/%s/%s", factory.Name, point)

	var reply n1PutResult
	waitReply := func() {
		t.Helper()
		select {
		case reply = <-putDone:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: caller got no reply after the fence", label)
		}
	}
	switch point {
	case fenceAfterLocalDurable, fenceAfterFollowerDurable:
		waitReply()
		assertFenceKeepsStagedRecords(t, label, primary, shardID, rec)
	case fenceWhileCallerWaitsForCommit:
		assertFenceKeepsStagedRecords(t, label, primary, shardID, rec)
		waitReply()
	case fenceAfterCommitBeforeApply:
		waitReply()
		primary.Store().SetCommittedLSN(rec.LSN)
		if primary.EngineKind() == EngineKV {
			require.Less(t, primary.Watermarks().A, rec.LSN, "%s: KV applied the record before the test ran apply", label)
		}
		assertFenceKeepsStagedRecords(t, label, primary, shardID, rec)
	case fenceDuringApply:
		fenceDone := make(chan error, 1)
		fenceFinished := make(chan struct{})
		var once sync.Once
		hooker.SetApplyHook(func() {
			once.Do(func() {
				go func() {
					_, _, _, err := primary.Store().Fence()
					fenceDone <- err
					close(fenceFinished)
				}()
				// wait for the fence while apply is in progress.  a fence
				// that waits for apply to end finishes after the hook returns.
				select {
				case <-fenceFinished:
				case <-time.After(200 * time.Millisecond):
				}
			})
		})
		defer hooker.SetApplyHook(nil)
		primary.Store().SetCommittedLSN(rec.LSN)
		applyCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		_ = primary.AdvanceAndApply(applyCtx, rec.LSN)
		cancel()
		select {
		case err := <-fenceDone:
			require.NoError(t, err, "%s: Fence during apply", label)
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: apply hook did not run or Fence did not finish", label)
		}
		hooker.SetApplyHook(nil)
		waitReply()
		assertFencedWALKeepsRecord(t, label, primary, shardID, rec)
	case fenceAfterOutcome:
		waitReply()
		require.NoError(t, reply.err, "%s: committed write must be acknowledged", label)
		assertFenceKeepsStagedRecords(t, label, primary, shardID, rec)
	}
	return assertFencedRecordCommits(t, ctx, label, primary, follower, replicate, rec, key, val, reply)
}

// assertFencedWALKeepsRecord checks a primary that a fence already stopped.
// the WAL must still have the staged record.
func assertFencedWALKeepsRecord(t *testing.T, label string, h ShardHarness, shardID uint32, rec wal.Record) {
	t.Helper()
	require.True(t, h.Store().IsFenced(), "%s: primary is not fenced", label)
	_, dur, staged, _ := h.Store().WALState()
	require.GreaterOrEqual(t, dur, rec.LSN, "%s: WALState durableLSN dropped below the staged record", label)
	require.GreaterOrEqual(t, staged, rec.LSN, "%s: WALState stagedLSN dropped below the staged record", label)
	var found bool
	require.NoError(t, h.WAL().ReplayShardRange(shardID, rec.LSN, rec.LSN, func(got wal.Record) error {
		found = found || (got.Term == rec.Term && got.LSN == rec.LSN && got.PrefixHash == rec.PrefixHash)
		return nil
	}))
	require.True(t, found, "%s: staged WAL record (term=%d lsn=%d) disappeared from the WAL", label, rec.Term, rec.LSN)
}

// assertFencedRecordCommits unfences the primary in the same term, commits and
// applies the fenced record, and reads it back on the primary and, when the
// follower has the record, on the follower.  the caller reply must be an
// acknowledgement with the record outcome or an ambiguous error.  a record
// that is not visible after its commit returns ViolFenceLostStagedRecord.
func assertFencedRecordCommits(
	t *testing.T,
	ctx context.Context,
	label string,
	primary, follower ShardHarness,
	replicated bool,
	rec wal.Record,
	key, val string,
	reply n1PutResult,
) error {
	t.Helper()
	if reply.err == nil {
		verifyAckedOutcome(t, label, reply.outcome, val, rec)
	} else {
		require.False(t, reply.outcome.Applied, "%s: failed reply reports Applied", label)
		require.True(t, isAmbiguousWriteErr(reply.err), "%s: reply after a post-stage fence must be ambiguous, got %v", label, reply.err)
	}

	primary.Store().Unfence(1)
	require.False(t, primary.Store().IsFenced(), "%s: Unfence did not clear the fence", label)
	replicas := []ShardHarness{primary}
	if replicated {
		replicas = append(replicas, follower)
	}
	for _, h := range replicas {
		require.NoError(t, h.AdvanceAndApply(ctx, rec.LSN), "%s: commit and apply on %s", label, h.FactoryName())
		wm := h.Watermarks()
		visible := wm.A
		if h.EngineKind() == EngineKV {
			visible = wm.C
		}
		require.GreaterOrEqual(t, visible, rec.LSN, "%s: record lsn=%d is not visible after commit (%s)", label, rec.LSN, wm)
		got, ok, err := h.Read(ctx, key)
		require.NoError(t, err, "%s: read %q after commit", label, key)
		if !ok || got != val {
			return newViolation(ViolFenceLostStagedRecord,
				"%s: record lsn=%d is committed and applied after the fence but %q reads (%q, found=%v)",
				label, rec.LSN, key, got, ok)
		}
	}
	assertLSNOrder(t, label+"-primary", primary, RolePrimary)
	if replicated {
		assertLSNOrder(t, label+"-follower", follower, RoleFollower)
	}
	return nil
}
