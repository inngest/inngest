package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

type queueRuntimeTestEnv struct {
	clk     *sim.SimClock
	walFS   *sim.SimFS
	coldFS  *sim.SimFS
	w       *wal.WAL
	coord   *wal.NodeWALCoordinator
	cold    *coldqueue.ODirectFIFOWheelStore
	coldIdx ColdIndex
	adapter *ShardEngineAdapter
	rt      *shard.Runtime
	shardID uint32
}

type queueRuntimeTestOpts struct {
	shardID          uint32
	seed             uint64
	coldIdx          ColdIndex
	tableOpts        TableOptions
	maxOverlayBytes  int64
	commitTracking   bool
	autoPersist      bool
	disableBgApplier bool
	stalledThreshold int
	onPressure       func()
	pressureBytes    int64
}

func openQueueRuntimeTestEnv(t *testing.T, opts queueRuntimeTestOpts) *queueRuntimeTestEnv {
	t.Helper()
	if opts.shardID == 0 {
		opts.shardID = 71
	}
	if opts.seed == 0 {
		opts.seed = 7101
	}
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(opts.seed))
	coldFS := sim.NewSimFS(sim.NewRand(opts.seed + 1))

	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)

	coldStore, err := coldqueue.Open(coldqueue.Options{
		FS:     coldFS,
		Clock:  clk,
		SyncIO: false,
	})
	require.NoError(t, err)

	coldIdx := opts.coldIdx
	if coldIdx == nil {
		coldIdx = NewMemColdIndex()
	}

	adapter := NewShardEngineAdapter(ShardEngineAdapterConfig{
		ShardID:         opts.shardID,
		VShard:          coldqueue.VShardID(opts.shardID),
		Clock:           clk,
		Cold:            coldStore,
		ColdIndex:       coldIdx,
		TableOptions:    opts.tableOpts,
		MaxOverlayBytes: opts.maxOverlayBytes,
	})

	localCommit := shard.LocalCommitDeferred
	if opts.autoPersist {
		localCommit = shard.LocalCommitPersist
	}
	applyMode := shard.ApplyModeBackground
	if opts.disableBgApplier {
		applyMode = shard.ApplyModeManual
	}
	rt, err := shard.OpenRuntime(context.Background(), shard.RuntimeConfig{
		ShardID:              opts.shardID,
		RecordType:           DefaultQueueRecordType,
		VisibilityMode:       shard.VisibilityApplied,
		Engine:               adapter,
		WAL:                  w,
		WALCoord:             coord,
		Clock:                clk,
		Term:                 1,
		CommitTracking:       opts.commitTracking,
		LocalCommitPolicy:    localCommit,
		ApplyMode:            applyMode,
		StalledThreshold:     opts.stalledThreshold,
		OnStagingPressure:    opts.onPressure,
		StagingPressureBytes: opts.pressureBytes,
		ApplierMinBackoff:    5 * time.Millisecond,
		ApplierMaxBackoff:    25 * time.Millisecond,
	})
	require.NoError(t, err)
	adapter.AttachLog(rt)

	env := &queueRuntimeTestEnv{
		clk:     clk,
		walFS:   walFS,
		coldFS:  coldFS,
		w:       w,
		coord:   coord,
		cold:    coldStore,
		coldIdx: coldIdx,
		adapter: adapter,
		rt:      rt,
		shardID: opts.shardID,
	}
	t.Cleanup(func() {
		_ = env.rt.Close()
		_ = env.w.Close()
	})
	return env
}

func makeTestEnqueueMutation(ptr queue.PointerKey, id string, nowMS, atMS int64, seq uint64, payload []byte) Mutation {
	idB := []byte(id)
	return Mutation{
		Op:         OpEnqueue,
		Pointer:    ptr,
		ItemID:     idB,
		ItemIDHash: queue.HashItemID(idB),
		GroupID:    makeGroupIDWithTS(nowMS, seq),
		AtMS:       atMS,
		NowMS:      nowMS,
		Payload:    payload,
	}
}

func makeReplicatedQueueRecord(shardID uint32, term, lsn uint64, prevHash uint64, payload []byte) wal.Record {
	rec := wal.Record{
		Type:    DefaultQueueRecordType,
		ShardID: shardID,
		Term:    term,
		LSN:     lsn,
		Payload: payload,
	}
	rec.PrefixHash = wal.NextPrefixHash(prevHash, term, lsn, DefaultQueueRecordType, payload)
	return rec
}

// TestQueueShardAdapterErrorClassificationComplete verifies that ClassifyQueueError
// and ShardEngineAdapter.ClassifyError classify every exported queue, queue/engine,
// and queue/engine/cold sentinel matching cluster/shardconform/error_classes_complete_test.go.
func TestQueueShardAdapterErrorClassificationComplete(t *testing.T) {
	adapter := NewShardEngineAdapter(ShardEngineAdapterConfig{ShardID: 1})

	cases := []struct {
		name string
		err  error
		want shard.ErrorClass
	}{
		// queue
		{"queue.ErrNotFound", queue.ErrNotFound, shard.ClassCallerValidation},
		{"queue.ErrDuplicateItem", queue.ErrDuplicateItem, shard.ClassCallerValidation},
		{"queue.ErrIdempotentDuplicate", queue.ErrIdempotentDuplicate, shard.ClassCallerValidation},
		{"queue.ErrInvalidLease", queue.ErrInvalidLease, shard.ClassCallerValidation},
		{"queue.ErrItemLeased", queue.ErrItemLeased, shard.ClassCallerValidation},
		{"queue.ErrOverlayFull", queue.ErrOverlayFull, shard.ClassTransient},
		{"queue.ErrArenaFull", queue.ErrArenaFull, shard.ClassTransient},
		{"queue.ErrInvalidArg", queue.ErrInvalidArg, shard.ClassCallerValidation},
		{"queue.ErrCanceled", queue.ErrCanceled, shard.ClassCallerValidation},
		{"queue.ErrNotFenced", queue.ErrNotFenced, shard.ClassCallerValidation},
		{"queue.ErrTruncateBelowCommitted", queue.ErrTruncateBelowCommitted, shard.ClassCallerValidation},
		{"queue.ErrSuffixAlreadyApplied", queue.ErrSuffixAlreadyApplied, shard.ClassRuntimeControl},
		{"queue.ErrSingletonExists", queue.ErrSingletonExists, shard.ClassCallerValidation},
		{"queue.ErrRunNotTracked", queue.ErrRunNotTracked, shard.ClassCallerValidation},
		{"queue.ErrClosed", queue.ErrClosed, shard.ClassRuntimeControl},
		{"queue.ErrFenced", queue.ErrFenced, shard.ClassRuntimeControl},
		{"queue.ErrMutationOutcomeUnknown", queue.ErrMutationOutcomeUnknown, shard.ClassRuntimeControl},
		{"queue.ErrNeedCatchup", queue.ErrNeedCatchup, shard.ClassRuntimeControl},

		// queue/engine
		{"engine.ErrRunTrackerCorrupt", ErrRunTrackerCorrupt, shard.ClassFatalStorage},
		{"engine.ErrRunTrackerUndercount", ErrRunTrackerUndercount, shard.ClassTransient},
		{"engine.ErrBadPayload", ErrBadPayload, shard.ClassFatalStorage},
		{"engine.ErrColdIndexDraining", ErrColdIndexDraining, shard.ClassTransient},
		{"engine.ErrColdIndexCorrupt", ErrColdIndexCorrupt, shard.ClassFatalStorage},
		{"engine.ErrColdIndexInvalidArg", ErrColdIndexInvalidArg, shard.ClassCallerValidation},
		{"engine.ErrColdIndexInstallNotActive", ErrColdIndexInstallNotActive, shard.ClassCallerValidation},
		{"engine.ErrColdIndexStaleEpoch", ErrColdIndexStaleEpoch, shard.ClassTransient},
		{"engine.ErrWaitTimeout", ErrWaitTimeout, shard.ClassTransient},
		{"engine.ErrColdIndexClosed", ErrColdIndexClosed, shard.ClassRuntimeControl},
		{"engine.ErrWaitAborted", ErrWaitAborted, shard.ClassRuntimeControl},
		{"engine.errTransientColdIdxRead", errTransientColdIdxRead, shard.ClassTransient},
		{"engine.errApplyQuiesced", errApplyQuiesced, shard.ClassTransient},
		{"engine.errMutateStaleSnapshot", errMutateStaleSnapshot, shard.ClassCallerValidation},

		// queue/engine/cold
		{"cold.ErrCorruptData", coldqueue.ErrCorruptData, shard.ClassFatalStorage},
		{"cold.ErrInvalidArg", coldqueue.ErrInvalidArg, shard.ClassCallerValidation},
		{"cold.ErrItemTooLarge", coldqueue.ErrItemTooLarge, shard.ClassCallerValidation},
		{"cold.ErrSnapshotNotFound", coldqueue.ErrSnapshotNotFound, shard.ClassCallerValidation},
		{"cold.ErrInstallMarkerIndeterminate", coldqueue.ErrInstallMarkerIndeterminate, shard.ClassFatalStorage},
		{"cold.ErrOutOfBlocks", coldqueue.ErrOutOfBlocks, shard.ClassFatalStorage},
		{"cold.ErrSnapshotTooNew", coldqueue.ErrSnapshotTooNew, shard.ClassTransient},
		{"cold.ErrStoreClosed", coldqueue.ErrStoreClosed, shard.ClassRuntimeControl},
		{"cold.ErrNeedsCatchup", coldqueue.ErrNeedsCatchup, shard.ClassRuntimeControl},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := adapter.ClassifyError(tc.err)
			require.True(t, ok, "expected adapter.ClassifyError to recognize %s", tc.name)
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.want, shard.Classify(tc.err), "registered shard.Classify must match")

			wrapped := fmt.Errorf("outer context: %w", tc.err)
			gotWrapped, okWrapped := adapter.ClassifyError(wrapped)
			require.True(t, okWrapped)
			require.Equal(t, tc.want, gotWrapped)
		})
	}

	// Fatal storage precedence: wrapping a fatal error inside a transient sentinel
	// MUST still classify as ClassFatalStorage and never as transient.
	fatalWrapped := fmt.Errorf("%w: %w", errTransientColdIdxRead, ErrColdIndexCorrupt)
	got, ok := adapter.ClassifyError(fatalWrapped)
	require.True(t, ok)
	require.Equal(t, shard.ClassFatalStorage, got)
	require.False(t, isTransientColdIndexReadErr(fatalWrapped))

	// Unknown errors return (ClassNone, false) so shard.ClassifyEngineOp defaults
	// to ClassFatalStorage and shard.ClassifyRead defaults to ClassCallerValidation.
	unknown := errors.New("unclassified io glitch")
	got, ok = adapter.ClassifyError(unknown)
	require.False(t, ok)
	require.Equal(t, shard.ClassNone, got)
	require.Equal(t, shard.ClassFatalStorage, shard.ClassifyEngineOp(adapter, unknown))
	require.Equal(t, shard.ClassCallerValidation, shard.ClassifyRead(adapter, unknown))
}

// TestQueueShardAdapterAdvanceCommitZeroApplyZeroIO verifies that
// ShardStaging.AdvanceCommit raises Table.committed ONLY with zero synchronous
// Apply work and zero disk I/O.
func TestQueueShardAdapterAdvanceCommitZeroApplyZeroIO(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	tbl, err := NewTable(TableOptions{
		VShard: 1,
		Log:    NewShardLogAdapter(nil),
		Clock:  clk,
	})
	require.NoError(t, err)
	defer func() { _ = tbl.Close() }()

	staging := NewShardStaging(tbl, nil, 0)
	ptr := makePtr(1, 1, 1001)
	now := clk.NowMS()
	p1 := AppendMutations(nil, []Mutation{makeTestEnqueueMutation(ptr, "item-1", now, now, 1, []byte("hello"))})
	require.NoError(t, staging.Add(1, p1))
	require.Positive(t, staging.Bytes())

	// Apply before AdvanceCommit must not apply uncommitted records.
	res := staging.Apply(1)
	require.NoError(t, res.Err)
	require.Equal(t, uint64(0), res.AppliedThrough)
	require.Equal(t, uint64(0), tbl.AppliedLSN())

	// AdvanceCommit raises tbl.committed ONLY — zero synchronous Apply!
	staging.AdvanceCommit(1)
	require.Equal(t, uint64(1), tbl.committed.Load())
	require.Equal(t, uint64(0), tbl.AppliedLSN(), "AdvanceCommit must NOT synchronously Apply")
	require.Positive(t, staging.Bytes(), "record must remain in overlay until Apply runs")

	// Explicit Apply drains the committed record cleanly.
	res = staging.Apply(1)
	require.NoError(t, res.Err)
	require.Equal(t, uint64(1), res.AppliedThrough)
	require.False(t, res.Partial)
	require.False(t, res.Stalled)
	require.Zero(t, res.NeedPersistedCommit)
	require.Zero(t, staging.Bytes())
}

// TestQueueShardAdapterPrimaryStageFinishAndBackgroundApply mounts ShardEngineAdapter
// inside a real shard.Runtime and tests primary Enqueue/Claim/Ack and CommitTracking
// with Stage, Finish, AdvanceCommit, and background Apply.
func TestQueueShardAdapterPrimaryStageFinishAndBackgroundApply(t *testing.T) {
	ctx := context.Background()

	t.Run("StandalonePrimaryAutoCommitAndBackgroundApply", func(t *testing.T) {
		env := openQueueRuntimeTestEnv(t, queueRuntimeTestOpts{
			shardID:        71,
			seed:           7110,
			commitTracking: false,
			autoPersist:    false,
		})
		tbl := env.adapter.Table()
		require.NotNil(t, tbl)

		ptr := makePtr(1, 1, 7101)
		now := env.clk.NowMS()
		enqResp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("job-1"),
			GroupID: makeGroupIDWithTS(now, 1),
			AtMS:    now,
			Payload: []byte("payload-1"),
		})
		require.NoError(t, err)
		require.Equal(t, uint64(1), enqResp.LSN)
		require.Equal(t, uint64(1), env.rt.CommittedLSN())
		require.Equal(t, uint64(1), env.rt.AppliedLSN())
		require.Equal(t, uint64(1), tbl.AppliedLSN())
		require.NoError(t, env.rt.UnhealthyError())

		// Deterministic logical reject (ErrDuplicateItem) returns cleanly without latching health.
		_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("job-1"),
			GroupID: makeGroupIDWithTS(now, 2),
			AtMS:    now,
			Payload: []byte("dup"),
		})
		require.ErrorIs(t, err, queue.ErrDuplicateItem)
		require.NoError(t, env.rt.UnhealthyError())

		// Claim and ack the item end-to-end through shard.Runtime.
		claimResp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    ptr,
			MaxItems:   4,
			OwnerID:    [16]byte{1},
			LeaseTTLMS: 30_000,
		})
		require.NoError(t, err)
		require.Len(t, claimResp.Items, 1)
		require.Equal(t, []byte("payload-1"), claimResp.Items[0].Payload)

		err = tbl.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: claimResp.Items[0].ItemIDHash,
			LeaseToken: claimResp.Items[0].LeaseToken,
		})
		require.NoError(t, err)
		require.NoError(t, env.rt.UnhealthyError())
	})

	t.Run("CommitTrackingWaitsForAdvanceCommitThenBackgroundApply", func(t *testing.T) {
		env := openQueueRuntimeTestEnv(t, queueRuntimeTestOpts{
			shardID:        72,
			seed:           7120,
			commitTracking: true,
		})
		tbl := env.adapter.Table()
		ptr := makePtr(1, 1, 7201)
		now := env.clk.NowMS()

		doneCh := make(chan error, 1)
		go func() {
			_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte("tracked-job"),
				GroupID: makeGroupIDWithTS(now, 1),
				AtMS:    now,
				Payload: []byte("tracked-payload"),
			})
			doneCh <- err
		}()

		// Wait until record 1 is durable in WAL, still uncommitted & unapplied.
		require.Eventually(t, func() bool {
			return env.rt.DurableLSN() >= 1
		}, 5*time.Second, time.Millisecond)
		require.Equal(t, uint64(0), env.rt.CommittedLSN())
		require.Equal(t, uint64(0), env.rt.AppliedLSN())

		// Publish commit -> background applier applies -> Finish unblocks.
		env.rt.AdvanceCommit(1)
		select {
		case err := <-doneCh:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("Enqueue blocked after AdvanceCommit(1)")
		}
		require.Equal(t, uint64(1), env.rt.AppliedLSN())
		require.NoError(t, env.rt.UnhealthyError())
	})
}

// TestQueueShardAdapterErrArenaFullPersistSpillAndRetry verifies that when
// Apply hits queue.ErrArenaFull, ShardStaging returns NeedPersistedCommit so
// shard.Runtime persists commit, calls SetPersistedCommitLSN, calls
// SpillForHeadroom, and retries Apply without popping head.
func TestQueueShardAdapterErrArenaFullPersistSpillAndRetry(t *testing.T) {
	ctx := context.Background()
	env := openQueueRuntimeTestEnv(t, queueRuntimeTestOpts{
		shardID:          73,
		seed:             7130,
		commitTracking:   true,
		disableBgApplier: true,
		tableOpts: TableOptions{
			// 32 KiB arena: fits ~3 x 8 KiB items, overflows on item 4.
			ArenaMaxBytes:    32 << 10,
			MinKHot:          1,
			MaxKHot:          2,
			AllowZeroMinKHot: true,
		},
	})

	ptr := makePtr(1, 1, 7301)
	now := env.clk.NowMS()
	bigPayload := bytes.Repeat([]byte("a"), 7000)

	// Replicate 5 large items onto the shard.
	var prevHash uint64
	recs := make([]wal.Record, 0, 5)
	for i := uint64(1); i <= 5; i++ {
		p := AppendMutations(nil, []Mutation{
			makeTestEnqueueMutation(ptr, fmt.Sprintf("arena-item-%d", i), now, now+int64(i), i, bigPayload),
		})
		rec := makeReplicatedQueueRecord(env.shardID, 1, i, prevHash, p)
		prevHash = rec.PrefixHash
		recs = append(recs, rec)
	}
	require.NoError(t, env.rt.AppendReplicated(recs))
	env.rt.AdvanceCommit(5)

	// Confirm direct Staging.Apply hits ErrArenaFull and signals NeedPersistedCommit
	// before persisted commit allows cold spilling.
	firstRes := env.adapter.Staging().Apply(5)
	require.ErrorIs(t, firstRes.Err, queue.ErrArenaFull)
	require.Equal(t, uint64(5), firstRes.NeedPersistedCommit)
	require.Less(t, firstRes.AppliedThrough, uint64(5), "arena must fill before all 5 items fit")
	require.Greater(t, env.adapter.Staging().Bytes(), int64(0), "failing head record must remain in overlay")

	// Now let shard.Runtime.DrainApply drive the full headroom recovery loop:
	// PersistCommittedLSN -> SetPersistedCommitLSN -> SpillForHeadroom -> retry Apply!
	require.NoError(t, env.rt.DrainApply(ctx))
	require.Equal(t, uint64(5), env.rt.AppliedLSN())
	require.Equal(t, uint64(5), env.adapter.Table().AppliedLSN())
	require.Equal(t, uint64(5), env.rt.PersistedCommittedLSN())
	require.Zero(t, env.adapter.Staging().Bytes())
	require.Greater(t, env.adapter.Table().coldItemCount.Load(), int64(0), "headroom spill must have moved items to cold")
	require.NoError(t, env.rt.UnhealthyError())
}

// TestQueueShardAdapterPartialMultiMutationApplyDeferCheckpointAndTruncateFloor
// triggers a genuine partial multi-mutation apply (mutation 0 mutates DRAM,
// mutation 1 hits ErrArenaFull), verifying:
//   - ApplyResult.Partial == true and AppliedThrough stops before the partial record
//   - Checkpoint returns CheckpointResult{Deferred: true, Err: nil} (never fatal!)
//   - Runtime.ReclaimWAL completes cleanly without error or advancing K
//   - Runtime.Truncate refuses anchorLSN < PartialApplyLSN with wal.ErrTruncateBelowCommitted
//   - After headroom spill and resume, partial apply finishes and ReclaimWAL advances K.
func TestQueueShardAdapterPartialMultiMutationApplyDeferCheckpointAndTruncateFloor(t *testing.T) {
	ctx := context.Background()
	env := openQueueRuntimeTestEnv(t, queueRuntimeTestOpts{
		shardID:          74,
		seed:             7140,
		commitTracking:   true,
		disableBgApplier: true,
		tableOpts: TableOptions{
			// 12 KiB arena: each 3 KiB payload allocates a 4 KiB slab chunk, so
			// 3 chunks fit (LSN 1 + mutations 0 & 1 of LSN 2) and mutation 2
			// overflows -> PartialApplyLSN == 2!
			ArenaMaxBytes:    12 << 10,
			MinKHot:          1,
			MaxKHot:          2,
			AllowZeroMinKHot: true,
		},
	})

	ptr := makePtr(1, 1, 7401)
	now := env.clk.NowMS()
	chunkPayload := bytes.Repeat([]byte("p"), 3000)

	// Record 1 (LSN 1): 1 item -> uses 4 KiB of 12 KiB arena.
	p1 := AppendMutations(nil, []Mutation{
		makeTestEnqueueMutation(ptr, "partial-seed-1", now, now, 1, chunkPayload),
	})
	rec1 := makeReplicatedQueueRecord(env.shardID, 1, 1, 0, p1)

	// Record 2 (LSN 2): 3 OpEnqueue mutations in ONE WAL record!
	// Mutation 0 succeeds (8 KiB used), Mutation 1 succeeds (12 KiB used),
	// Mutation 2 overflows 12 KiB -> ErrArenaFull mid-record -> PartialApplyLSN == 2!
	p2 := AppendMutations(nil, []Mutation{
		makeTestEnqueueMutation(ptr, "partial-2a", now, now+1, 2, chunkPayload),
		makeTestEnqueueMutation(ptr, "partial-2b", now, now+2, 3, chunkPayload),
		makeTestEnqueueMutation(ptr, "partial-2c", now, now+3, 4, chunkPayload),
	})
	rec2 := makeReplicatedQueueRecord(env.shardID, 1, 2, rec1.PrefixHash, p2)

	// Record 3 (LSN 3): uncommitted tail record above partial record.
	p3 := AppendMutations(nil, []Mutation{
		makeTestEnqueueMutation(ptr, "uncommitted-3", now, now+4, 5, []byte("small")),
	})
	rec3 := makeReplicatedQueueRecord(env.shardID, 1, 3, rec2.PrefixHash, p3)

	require.NoError(t, env.rt.AppendReplicated([]wal.Record{rec1, rec2, rec3}))

	// Apply LSN 1 cleanly first.
	env.rt.AdvanceCommit(1)
	require.NoError(t, env.rt.DrainApply(ctx))
	require.Equal(t, uint64(1), env.rt.AppliedLSN())
	require.Equal(t, uint64(0), env.adapter.Table().PartialApplyLSN())

	// Advance commit to 2 and call Staging.Apply(2) directly (without spilling)
	// to enter the partial-apply state at LSN 2.
	env.adapter.Staging().AdvanceCommit(2)
	res := env.adapter.Staging().Apply(2)
	require.ErrorIs(t, res.Err, queue.ErrArenaFull)
	require.Equal(t, uint64(1), res.AppliedThrough, "AppliedThrough must stop before partially applied LSN 2")
	require.True(t, res.Partial, "ApplyResult.Partial must be true")
	require.Equal(t, uint64(2), res.NeedPersistedCommit)
	require.Equal(t, uint64(2), env.adapter.Table().PartialApplyLSN())
	require.Equal(t, uint64(2), env.adapter.Staging().MinNonTruncatableLSN())

	// Checkpoint MUST defer cleanly (Deferred: true, Err: nil) while PartialApplyLSN != 0.
	ckptRes := env.adapter.Checkpoint(ctx, 1, nil)
	require.NoError(t, ckptRes.Err)
	require.True(t, ckptRes.Deferred, "Checkpoint must defer while PartialApplyLSN != 0")

	// Runtime.ReclaimWAL must treat deferral as a clean no-op (no error, no health latch, K stays 0).
	require.NoError(t, env.rt.ReclaimWAL(ctx))
	require.NoError(t, env.rt.UnhealthyError())
	require.Equal(t, uint64(0), env.rt.CheckpointLSN())

	// Runtime.Truncate MUST refuse truncating to LSN 1 (below PartialApplyLSN == 2)
	// with wal.ErrTruncateBelowCommitted!
	_, _, _, err := env.rt.Fence()
	require.NoError(t, err)
	truncErr := env.rt.Truncate(1, 1, rec1.PrefixHash)
	require.ErrorIs(t, truncErr, wal.ErrTruncateBelowCommitted)

	// Truncating strictly above PartialApplyLSN (dropping uncommitted LSN 3 at anchor 2) succeeds!
	require.NoError(t, env.rt.Truncate(1, 2, rec2.PrefixHash))
	require.Equal(t, uint64(2), env.adapter.Table().PartialApplyLSN(), "Truncate(2) preserves partial record 2")
	require.NoError(t, env.rt.Unfence(1))

	// Now publish commit 2 on Runtime and run DrainApply -> Runtime persists commit,
	// spills for headroom, resumes partial record 2, clears PartialApplyLSN, advances A=2!
	env.rt.AdvanceCommit(2)
	require.NoError(t, env.rt.DrainApply(ctx))
	require.Equal(t, uint64(2), env.rt.AppliedLSN())
	require.Equal(t, uint64(0), env.adapter.Table().PartialApplyLSN())
	require.NoError(t, env.rt.UnhealthyError())

	// Now ReclaimWAL checkpoints cleanly and advances K to 2!
	require.NoError(t, env.rt.ReclaimWAL(ctx))
	require.Equal(t, uint64(2), env.rt.CheckpointLSN())
	require.Equal(t, uint64(3), env.rt.ReclaimFloor())
}

// TestQueueShardAdapterTransientColdIdxStallsAndRecoversWithoutHealthLatch
// verifies that repeated transient ColdIndex read errors set ApplyStalled() == true
// without latching UnhealthyError(), and automatically heal when the fault clears.
func TestQueueShardAdapterTransientColdIdxStallsAndRecoversWithoutHealthLatch(t *testing.T) {
	ctx := context.Background()
	idx := &transientGetItemColdIndex{
		ColdIndex: NewMemColdIndex(),
		err:       ErrColdIndexDraining,
	}
	env := openQueueRuntimeTestEnv(t, queueRuntimeTestOpts{
		shardID:          75,
		seed:             7150,
		coldIdx:          idx,
		commitTracking:   true,
		stalledThreshold: 3,
		tableOpts: TableOptions{
			ArenaMaxBytes: 64 << 10,
		},
	})

	// Seed a far-future item at LSN 1 and checkpoint it so it spills to cold + ColdIndex.
	ptr := makePtr(1, 1, 7501)
	now := env.clk.NowMS()
	p1 := AppendMutations(nil, []Mutation{
		makeTestEnqueueMutation(ptr, "cold-seed-stall", now, now+10*60*1000, 1, bytes.Repeat([]byte("c"), 1024)),
	})
	rec1 := makeReplicatedQueueRecord(env.shardID, 1, 1, 0, p1)
	require.NoError(t, env.rt.AppendReplicated([]wal.Record{rec1}))
	env.rt.AdvanceCommit(1)
	require.NoError(t, env.rt.DrainApply(ctx))
	require.NoError(t, env.rt.PersistCommit(1))
	require.NoError(t, env.rt.ReclaimWAL(ctx))
	require.Greater(t, env.adapter.Table().coldItemCount.Load(), int64(0), "item must be spilled to cold")

	// Inject repeated transient ColdIndex read failures and replicate a delete
	// mutation that looks up the cold item in ColdIndex during Apply.
	idx.failRemaining.Store(100)
	p2 := AppendMutations(nil, []Mutation{{
		Op:           OpMutateItemByID,
		ItemIDHash:   queue.HashItemID([]byte("cold-seed-stall")),
		MutateDelete: true,
		NowMS:        now + 1000,
	}})
	rec2 := makeReplicatedQueueRecord(env.shardID, 1, 2, rec1.PrefixHash, p2)
	require.NoError(t, env.rt.AppendReplicated([]wal.Record{rec2}))
	env.rt.AdvanceCommit(2)

	// Step the simulated clock until ApplyStalled becomes true.
	deadline := time.Now().Add(10 * time.Second)
	for !env.rt.ApplyStalled() {
		if time.Now().After(deadline) {
			t.Fatalf("ApplyStalled never became true; failRemaining=%d applied=%d",
				idx.failRemaining.Load(), env.rt.AppliedLSN())
		}
		require.NoError(t, env.rt.UnhealthyError(), "transient cold index read must never latch UnhealthyError")
		env.clk.Advance(30 * time.Millisecond)
		time.Sleep(200 * time.Microsecond)
	}
	require.Equal(t, uint64(1), env.rt.AppliedLSN())
	require.NoError(t, env.rt.UnhealthyError(), "stalled shard must remain healthy")
	require.NoError(t, env.adapter.BackgroundError(), "transient apply error must not surface as fatal BackgroundError")

	// Clear the transient fault and advance clock: background applier must heal automatically.
	idx.failRemaining.Store(0)
	deadline = time.Now().Add(10 * time.Second)
	for env.rt.AppliedLSN() < 2 || env.rt.ApplyStalled() {
		if time.Now().After(deadline) {
			t.Fatalf("runtime did not heal after transient fault cleared: applied=%d stalled=%v",
				env.rt.AppliedLSN(), env.rt.ApplyStalled())
		}
		env.clk.Advance(30 * time.Millisecond)
		time.Sleep(200 * time.Microsecond)
	}
	require.Equal(t, uint64(2), env.rt.AppliedLSN())
	require.False(t, env.rt.ApplyStalled())
	require.NoError(t, env.rt.UnhealthyError())
	require.NoError(t, env.adapter.Table().LastApplyError())
}

type corruptBackgroundColdIndex struct {
	ColdIndex
	bgErr atomic.Pointer[error]
}

func (c *corruptBackgroundColdIndex) BackgroundError() error {
	if p := c.bgErr.Load(); p != nil {
		return *p
	}
	return c.ColdIndex.BackgroundError()
}

// TestQueueShardAdapterFatalColdIdxCorruptLatchesHealthAndReclaimDoesNotClear
// verifies that ErrColdIndexCorrupt during Apply immediately latches
// UnhealthyError() (ClassFatalStorage) and is NOT cleared by ReclaimWAL.
func TestQueueShardAdapterFatalColdIdxCorruptLatchesHealthAndReclaimDoesNotClear(t *testing.T) {
	ctx := context.Background()

	t.Run("ApplyFatalLatchesHealth", func(t *testing.T) {
		idx := &transientGetItemColdIndex{
			ColdIndex: NewMemColdIndex(),
			err:       ErrColdIndexCorrupt,
		}
		env := openQueueRuntimeTestEnv(t, queueRuntimeTestOpts{
			shardID:          76,
			seed:             7160,
			coldIdx:          idx,
			commitTracking:   true,
			disableBgApplier: true,
			tableOpts: TableOptions{
				ArenaMaxBytes: 64 << 10,
			},
		})

		ptr := makePtr(1, 1, 7601)
		now := env.clk.NowMS()
		p1 := AppendMutations(nil, []Mutation{
			makeTestEnqueueMutation(ptr, "cold-seed-fatal", now, now+10*60*1000, 1, bytes.Repeat([]byte("f"), 1024)),
		})
		rec1 := makeReplicatedQueueRecord(env.shardID, 1, 1, 0, p1)
		require.NoError(t, env.rt.AppendReplicated([]wal.Record{rec1}))
		env.rt.AdvanceCommit(1)
		require.NoError(t, env.rt.DrainApply(ctx))
		require.NoError(t, env.rt.PersistCommit(1))
		require.NoError(t, env.rt.ReclaimWAL(ctx))
		require.Greater(t, env.adapter.Table().coldItemCount.Load(), int64(0))

		// Inject fatal ErrColdIndexCorrupt on the next ColdIndex read during Apply.
		idx.failRemaining.Store(1)
		p2 := AppendMutations(nil, []Mutation{{
			Op:           OpMutateItemByID,
			ItemIDHash:   queue.HashItemID([]byte("cold-seed-fatal")),
			MutateDelete: true,
			NowMS:        now + 1000,
		}})
		rec2 := makeReplicatedQueueRecord(env.shardID, 1, 2, rec1.PrefixHash, p2)
		require.NoError(t, env.rt.AppendReplicated([]wal.Record{rec2}))
		env.rt.AdvanceCommit(2)

		_, needRetry, stepErr := env.rt.StepApply(ctx)
		require.ErrorIs(t, stepErr, ErrColdIndexCorrupt)
		require.False(t, needRetry, "fatal storage error must never retry")
		require.False(t, env.rt.ApplyStalled())
		require.ErrorIs(t, env.rt.UnhealthyError(), ErrColdIndexCorrupt)

		// Even after clearing the injected read error, ReclaimWAL MUST NOT clear
		// latched UnhealthyError!
		idx.failRemaining.Store(0)
		reclaimErr := env.rt.ReclaimWAL(ctx)
		require.ErrorIs(t, reclaimErr, ErrColdIndexCorrupt)
		require.ErrorIs(t, env.rt.UnhealthyError(), ErrColdIndexCorrupt)
	})

	t.Run("BackgroundErrorLatchesHealth", func(t *testing.T) {
		idx := &corruptBackgroundColdIndex{ColdIndex: NewMemColdIndex()}
		env := openQueueRuntimeTestEnv(t, queueRuntimeTestOpts{
			shardID:          77,
			seed:             7170,
			coldIdx:          idx,
			commitTracking:   true,
			disableBgApplier: true,
		})
		require.NoError(t, env.rt.UnhealthyError())

		fatal := fmt.Errorf("pebble sst crc mismatch: %w", ErrColdIndexCorrupt)
		idx.bgErr.Store(&fatal)
		require.ErrorIs(t, env.rt.UnhealthyError(), ErrColdIndexCorrupt)

		// Clearing live source must NOT unlatch Runtime's already-latched healthErr.
		idx.bgErr.Store(nil)
		require.ErrorIs(t, env.rt.UnhealthyError(), ErrColdIndexCorrupt)
		require.ErrorIs(t, env.rt.ReclaimWAL(ctx), ErrColdIndexCorrupt)
	})
}

// TestQueueShardAdapterAdmitMixedResetAndTruncate verifies exact Queue overlay
// byte accounting, OverloadError rejection via Runtime.AppendReplicated,
// mid-batch reset/truncate cost drops, and payload validation.
func TestQueueShardAdapterAdmitMixedResetAndTruncate(t *testing.T) {
	ptr := makePtr(1, 1, 7801)
	now := int64(1_766_000_000_000)
	p := AppendMutations(nil, []Mutation{
		makeTestEnqueueMutation(ptr, "admit-item", now, now, 1, bytes.Repeat([]byte("x"), 900)),
	})
	recCost := queueOverlayRecordCost(len(p))
	// Budget allows strictly 1 record, not 2.
	budget := recCost + 64

	var pressureCalls atomic.Int32
	env := openQueueRuntimeTestEnv(t, queueRuntimeTestOpts{
		shardID:          78,
		seed:             7180,
		commitTracking:   true,
		disableBgApplier: true,
		maxOverlayBytes:  budget,
		tableOpts: TableOptions{
			OverlayBytes: budget,
		},
		onPressure: func() {
			pressureCalls.Add(1)
		},
	})
	staging := env.adapter.Staging()

	// 1. Two engine records exceed budget -> Admit returns (false, nil).
	ok, err := staging.Admit([]shard.AdmitItem{
		{Kind: shard.AdmitEngineRecord, LSN: 1, Payload: p},
		{Kind: shard.AdmitEngineRecord, LSN: 2, Payload: p},
	})
	require.NoError(t, err)
	require.False(t, ok, "2 records must exceed 1-record budget")

	// Via Runtime.AppendReplicated, budget rejection returns *shard.OverloadError
	// without touching WAL and triggers OnStagingPressure.
	r1 := makeReplicatedQueueRecord(env.shardID, 1, 1, 0, p)
	r2 := makeReplicatedQueueRecord(env.shardID, 1, 2, r1.PrefixHash, p)
	appendErr := env.rt.AppendReplicated([]wal.Record{r1, r2})
	oe, isOE := shard.IsOverload(appendErr)
	require.True(t, isOE, "expected *shard.OverloadError, got %v", appendErr)
	require.Equal(t, shard.OverloadOverlayBudget, oe.Reason)
	require.Equal(t, uint64(0), env.rt.DurableLSN(), "budget reject must not touch WAL")
	require.Greater(t, pressureCalls.Load(), int32(0))

	// 2. Mixed batch with mid-batch AdmitShardTruncate drops earlier record's cost.
	ok, err = staging.Admit([]shard.AdmitItem{
		{Kind: shard.AdmitEngineRecord, LSN: 2, Payload: p},
		{Kind: shard.AdmitShardTruncate, LSN: 0, AnchorLSN: 0},
		{Kind: shard.AdmitEngineRecord, LSN: 1, Payload: p},
	})
	require.NoError(t, err)
	require.True(t, ok, "mid-batch truncate must drop earlier record cost")

	// 3.  stage one record into overlay (filling budget).
	require.NoError(t, env.rt.AppendReplicated([]wal.Record{r1}))
	require.Equal(t, recCost, staging.Bytes())

	// Adding another record directly is rejected over pre-existing usage.
	ok, err = staging.Admit([]shard.AdmitItem{
		{Kind: shard.AdmitEngineRecord, LSN: 2, Payload: p},
	})
	require.NoError(t, err)
	require.False(t, ok)

	// Mid-batch AdmitShardTruncate(0) drops the uncommitted pre-existing LSN 1
	// record so a replacement LSN 1 record is admitted!
	ok, err = staging.Admit([]shard.AdmitItem{
		{Kind: shard.AdmitShardTruncate, LSN: 0, AnchorLSN: 0},
		{Kind: shard.AdmitEngineRecord, LSN: 1, Payload: p},
	})
	require.NoError(t, err)
	require.True(t, ok, "truncate(0) drops uncommitted pre-existing record cost")

	// Mid-batch AdmitShardReset(0) also drops pre-existing usage.
	ok, err = staging.Admit([]shard.AdmitItem{
		{Kind: shard.AdmitShardReset, LSN: 0, AnchorLSN: 0},
		{Kind: shard.AdmitEngineRecord, LSN: 1, Payload: p},
	})
	require.NoError(t, err)
	require.True(t, ok)

	// 4. AdmitTermBarrier consumes 0 bytes and validates payload.
	validBarrier := wal.EncodeTermBarrier(wal.TermBarrierPayload{Term: 2, PrevTerm: 1, PrevLSN: 1})
	ok, err = staging.Admit([]shard.AdmitItem{
		{Kind: shard.AdmitTermBarrier, LSN: 2, Payload: validBarrier},
	})
	require.NoError(t, err)
	require.True(t, ok)

	ok, err = staging.Admit([]shard.AdmitItem{
		{Kind: shard.AdmitTermBarrier, LSN: 2, Payload: []byte("bad")},
	})
	require.ErrorIs(t, err, wal.ErrInvalidRecord)
	require.False(t, ok)

	// 5. Malformed queue mutation payload returns ErrBadPayload.
	ok, err = staging.Admit([]shard.AdmitItem{
		{Kind: shard.AdmitEngineRecord, LSN: 2, Payload: []byte{0xff}},
	})
	require.ErrorIs(t, err, ErrBadPayload)
	require.False(t, ok)
}

func TestQueueShardAdapterMaxPersistedLSNWithoutAllocations(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	cold, err := coldqueue.Open(coldqueue.Options{FS: sim.NewSimFS(sim.NewRand(7903)), Clock: clk})
	require.NoError(t, err)
	defer cold.Close()

	for name, store := range map[string]coldqueue.ColdQueueStore{"cold": cold, "fake": newFakeColdQueueStore()} {
		t.Run(name, func(t *testing.T) {
			adapter := NewShardEngineAdapter(ShardEngineAdapterConfig{ShardID: 1, VShard: 1, Clock: clk, Cold: store})
			require.NoError(t, writeColdCheckpoint(t.Context(), store, 1, coldqueue.CheckpointData{
				CheckpointLSN:      42,
				PersistedCommitLSN: 42,
				Payload:            []byte("checkpoint"),
			}))
			var got uint64
			allocs := testing.AllocsPerRun(100, func() {
				got = adapter.MaxPersistedLSN()
			})
			require.Equal(t, uint64(42), got)
			// lockrank allocates when the store takes its mutex.  count only
			// those allocations so a checkpoint copy still fails the test.
			var want float64
			if lockrank.Enabled {
				want = testing.AllocsPerRun(100, func() {
					store.MaxPersistedLSN()
				})
			}
			require.Equal(t, want, allocs)
		})
	}
}

// TestQueueShardAdapterReclaimRecoverAndInstallMarkers verifies checkpoint
// recovery, install marker persistence across restart, and WAL-loss quarantine.
func TestQueueShardAdapterReclaimRecoverAndInstallMarkers(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(7901))
	coldFS := sim.NewSimFS(sim.NewRand(7902))
	const shardID uint32 = 79

	// Open runtime #1, enqueue 2 items, checkpoint via ReclaimWAL, enqueue 1 more
	// committed item after checkpoint, and close.
	w1, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord1 := wal.NewNodeWALCoordinator(w1, clk)
	cold1, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: false})
	require.NoError(t, err)
	adapter1 := NewShardEngineAdapter(ShardEngineAdapterConfig{
		ShardID: shardID,
		VShard:  coldqueue.VShardID(shardID),
		Clock:   clk,
		Cold:    cold1,
	})
	rt1, err := shard.OpenRuntime(ctx, shard.RuntimeConfig{
		ShardID:           shardID,
		RecordType:        DefaultQueueRecordType,
		VisibilityMode:    shard.VisibilityApplied,
		Engine:            adapter1,
		WAL:               w1,
		WALCoord:          coord1,
		Clock:             clk,
		Term:              1,
		LocalCommitPolicy: shard.LocalCommitPersist,
	})
	require.NoError(t, err)
	adapter1.AttachLog(rt1)

	ptr := makePtr(1, 1, 7901)
	now := clk.NowMS()
	_, err = adapter1.Table().Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("rec-1"), GroupID: makeGroupIDWithTS(now, 1), AtMS: now, Payload: []byte("v1"),
	})
	require.NoError(t, err)
	_, err = adapter1.Table().Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("rec-2"), GroupID: makeGroupIDWithTS(now, 2), AtMS: now + 1, Payload: []byte("v2"),
	})
	require.NoError(t, err)

	require.NoError(t, rt1.ReclaimWAL(ctx))
	require.Equal(t, uint64(2), rt1.CheckpointLSN())
	require.Equal(t, uint64(3), rt1.ReclaimFloor())

	// Enqueue 3rd item (persisted in WAL strictly above checkpoint K=2).
	_, err = adapter1.Table().Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("rec-3"), GroupID: makeGroupIDWithTS(now, 3), AtMS: now + 2, Payload: []byte("v3"),
	})
	require.NoError(t, err)
	require.NoError(t, rt1.Close())
	require.NoError(t, w1.Close())

	// Reopen #2 on the same walFS + coldFS: must restore checkpoint K=2 and replay LSN 3!
	w2, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord2 := wal.NewNodeWALCoordinator(w2, clk)
	cold2, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: false})
	require.NoError(t, err)
	adapter2 := NewShardEngineAdapter(ShardEngineAdapterConfig{
		ShardID: shardID,
		VShard:  coldqueue.VShardID(shardID),
		Clock:   clk,
		Cold:    cold2,
	})
	rt2, err := shard.OpenRuntime(ctx, shard.RuntimeConfig{
		ShardID:           shardID,
		RecordType:        DefaultQueueRecordType,
		VisibilityMode:    shard.VisibilityApplied,
		Engine:            adapter2,
		WAL:               w2,
		WALCoord:          coord2,
		Clock:             clk,
		Term:              1,
		LocalCommitPolicy: shard.LocalCommitPersist,
	})
	require.NoError(t, err)
	adapter2.AttachLog(rt2)

	require.Equal(t, uint64(2), rt2.CheckpointLSN())
	require.Equal(t, uint64(3), rt2.AppliedLSN())
	hasData, err := adapter2.HasLocalData()
	require.NoError(t, err)
	require.True(t, hasData)
	require.Equal(t, uint64(2), adapter2.MaxPersistedLSN())

	// All 3 items must be readable after checkpoint restore + WAL replay.
	for _, id := range []string{"rec-1", "rec-2", "rec-3"} {
		it, gErr := adapter2.Table().GetItem(ctx, queue.HashItemID([]byte(id)))
		require.NoError(t, gErr, "item %s must survive checkpoint+replay", id)
		require.Equal(t, []byte(id), it.ItemID)
	}

	// Write install marker, close, and reopen -> must enter NeedsCatchup automatically.
	require.NoError(t, adapter2.WriteInstallMarker())
	hasMarker, err := adapter2.HasInstallMarker()
	require.NoError(t, err)
	require.True(t, hasMarker)
	require.NoError(t, rt2.Close())
	require.NoError(t, w2.Close())

	w3, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	defer func() { _ = w3.Close() }()
	coord3 := wal.NewNodeWALCoordinator(w3, clk)
	cold3, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: false})
	require.NoError(t, err)
	adapter3 := NewShardEngineAdapter(ShardEngineAdapterConfig{
		ShardID: shardID,
		VShard:  coldqueue.VShardID(shardID),
		Clock:   clk,
		Cold:    cold3,
	})
	rt3, err := shard.OpenRuntime(ctx, shard.RuntimeConfig{
		ShardID:        shardID,
		RecordType:     DefaultQueueRecordType,
		VisibilityMode: shard.VisibilityApplied,
		Engine:         adapter3,
		WAL:            w3,
		WALCoord:       coord3,
		Clock:          clk,
		Term:           1,
	})
	require.NoError(t, err)
	defer func() { _ = rt3.Close() }()

	require.True(t, rt3.NeedsCatchup(), "leftover install marker must latch NeedsCatchup on open")
	require.True(t, rt3.Fenced())
	require.Equal(t, uint64(0), rt3.AppliedLSN())
	require.NoError(t, adapter3.RemoveInstallMarker())
	hasMarker, err = adapter3.HasInstallMarker()
	require.NoError(t, err)
	require.False(t, hasMarker)
}

// TestQueueShardAdapterCloseDeadlockFreedom exercises concurrent Enqueue,
// PersistCommit, ReclaimWAL, and background Apply racing against Runtime.Close
// under -race -tags 'lockrank invariants' to guarantee zero deadlocks and zero
// lock-ordering violations.
func TestQueueShardAdapterCloseDeadlockFreedom(t *testing.T) {
	for iter := 0; iter < 5; iter++ {
		env := openQueueRuntimeTestEnv(t, queueRuntimeTestOpts{
			shardID:        uint32(80 + iter),
			seed:           uint64(8000 + iter*10),
			commitTracking: false,
			autoPersist:    false,
			tableOpts: TableOptions{
				ArenaMaxBytes:    64 << 10,
				MinKHot:          1,
				MaxKHot:          4,
				AllowZeroMinKHot: true,
			},
		})
		tbl := env.adapter.Table()
		ptr := makePtr(1, 1, uint64(8000+iter))
		now := env.clk.NowMS()

		var (
			wg   sync.WaitGroup
			stop atomic.Bool
		)

		// Concurrent primary writers.
		for g := 0; g < 3; g++ {
			g := g
			wg.Add(1)
			go func() {
				defer wg.Done()
				for seq := uint64(1); !stop.Load() && seq <= 40; seq++ {
					ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
					_, _ = tbl.Enqueue(ctx, queue.EnqueueReq{
						Pointer: ptr,
						ItemID:  []byte(fmt.Sprintf("close-%d-%d-%d", iter, g, seq)),
						GroupID: makeGroupIDWithTS(now, uint64(g*1000)+seq),
						AtMS:    now + int64(seq),
						Payload: bytes.Repeat([]byte("z"), 512),
					})
					cancel()
				}
			}()
		}

		// Concurrent ReclaimWAL / checkpoint worker.
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				_ = env.rt.ReclaimWAL(context.Background())
				time.Sleep(time.Millisecond)
			}
		}()

		time.Sleep(15 * time.Millisecond)

		closeDone := make(chan error, 1)
		go func() {
			closeDone <- env.rt.Close()
		}()
		select {
		case err := <-closeDone:
			require.NoError(t, err)
		case <-time.After(10 * time.Second):
			t.Fatalf("iter %d: Runtime.Close deadlocked", iter)
		}

		stop.Store(true)
		wg.Wait()
		// Second Close must be idempotent.
		require.NoError(t, env.rt.Close())
	}
}

// ShardStaging.Admit must still enforce the overlay
// budget on AdmitEngineRecord items appearing AFTER AdmitShardReset in a mixed
// batch (resetting running cost to 0 at AdmitShardReset, then continuing to
// enforce budget on subsequent records).
func TestQueueShardAdapterAdmitEnforcesBudgetAfterShardReset(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	tbl, err := NewTable(TableOptions{
		VShard: 1,
		Log:    NewShardLogAdapter(nil),
		Clock:  clk,
	})
	require.NoError(t, err)
	defer func() { _ = tbl.Close() }()

	ptr := makePtr(1, 1, 9001)
	now := clk.NowMS()
	smallPayload := AppendMutations(nil, []Mutation{
		makeTestEnqueueMutation(ptr, "small-1", now, now, 1, bytes.Repeat([]byte("a"), 128)),
	})
	smallCost := queueOverlayRecordCost(len(smallPayload))

	// Budget fits exactly ONE smallPayload record, NOT two!
	staging := NewShardStaging(tbl, nil, smallCost)

	// Pre-populate overlay to full budget before the mixed reset batch.
	require.NoError(t, staging.Add(1, smallPayload))
	require.Equal(t, smallCost, staging.Bytes())

	// 1. Mixed batch: [AdmitShardReset, 1 small record] -> MUST be admitted
	//    because AdmitShardReset drops the pre-existing record's cost to 0.
	admitted, err := staging.Admit([]shard.AdmitItem{
		{Kind: shard.AdmitShardReset, LSN: 10, AnchorLSN: 10},
		{Kind: shard.AdmitEngineRecord, LSN: 11, Payload: smallPayload},
	})
	require.NoError(t, err)
	require.True(t, admitted, "post-reset record fitting within budget must be admitted")

	// 2. Mixed batch: [AdmitShardReset, 2 small records] -> MUST be REJECTED
	//    because 2 * smallCost exceeds budget even after reset zeroes cost!
	admitted, err = staging.Admit([]shard.AdmitItem{
		{Kind: shard.AdmitShardReset, LSN: 10, AnchorLSN: 10},
		{Kind: shard.AdmitEngineRecord, LSN: 11, Payload: smallPayload},
		{Kind: shard.AdmitEngineRecord, LSN: 12, Payload: smallPayload},
	})
	require.NoError(t, err)
	require.False(t, admitted, "post-reset records exceeding budget must be rejected")

	// 3. Mixed batch: [AdmitShardReset, oversized record] -> MUST be REJECTED!
	bigPayload := AppendMutations(nil, []Mutation{
		makeTestEnqueueMutation(ptr, "big-1", now, now, 2, bytes.Repeat([]byte("b"), int(smallCost)*2)),
	})
	admitted, err = staging.Admit([]shard.AdmitItem{
		{Kind: shard.AdmitShardReset, LSN: 10, AnchorLSN: 10},
		{Kind: shard.AdmitEngineRecord, LSN: 11, Payload: bigPayload},
	})
	require.NoError(t, err)
	require.False(t, admitted, "oversized post-reset record must be rejected")
}

// ErrRunTrackerUndercount returned from client reads (such as
// InspectTrackedRun via Shard.WithTable) is retryable (ClassTransient) and must
// NEVER latch UnhealthyError() or brick subsequent Enqueue writes, while
// genuine fatal storage errors on reads MUST still latch UnhealthyError().
func TestQueueShardRunTrackerUndercountDoesNotLatchHealth(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(7901))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	defer func() { _ = w.Close() }()

	sh, err := OpenShard(ctx, ShardOptions{
		ShardID: 79,
		VShard:  79,
		WAL:     w,
		Clock:   clk,
		Term:    1,
	})
	require.NoError(t, err)
	defer func() { _ = sh.Close() }()

	// 1. ErrRunTrackerUndercount must classify as ClassTransient (never ClassFatalStorage).
	class, ok := ClassifyQueueError(ErrRunTrackerUndercount)
	require.True(t, ok)
	require.Equal(t, shard.ClassTransient, class)
	require.Equal(t, shard.ClassTransient, shard.Classify(ErrRunTrackerUndercount))

	// 2. Client read via Shard.WithTable returning ErrRunTrackerUndercount must NOT latch health.
	readErr := sh.WithTable(func(*Table) error {
		return fmt.Errorf("%w: run has 1 uncounted live job", ErrRunTrackerUndercount)
	})
	require.ErrorIs(t, readErr, ErrRunTrackerUndercount)
	require.NoError(t, sh.UnhealthyError(), "ErrRunTrackerUndercount on read must NOT latch UnhealthyError")

	// Subsequent Enqueue writes MUST succeed!
	ptr := makePtr(1, 79, 7901)
	now := clk.NowMS()
	_, err = sh.Table().Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("after-undercount"),
		GroupID: makeGroupIDWithTS(now, 1),
		AtMS:    now,
		Payload: []byte("ok"),
	})
	require.NoError(t, err, "Enqueue must still succeed after ErrRunTrackerUndercount read")

	// 3. Genuine fatal storage error on read MUST still latch UnhealthyError and reject writes.
	fatalErr := sh.WithTable(func(*Table) error {
		return fmt.Errorf("corrupt sst: %w", ErrColdIndexCorrupt)
	})
	require.ErrorIs(t, fatalErr, ErrColdIndexCorrupt)
	require.ErrorIs(t, sh.UnhealthyError(), ErrColdIndexCorrupt, "fatal read error must latch UnhealthyError")

	_, err = sh.Table().Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("after-fatal"),
		GroupID: makeGroupIDWithTS(now, 2),
		AtMS:    now,
		Payload: []byte("blocked"),
	})
	require.ErrorIs(t, err, ErrColdIndexCorrupt, "Enqueue must fail once fatal health error is latched")
}

// apply-side internal ColdIndex reads encountering
// ErrColdIndexInvalidArg must be wrapped as errTransientColdIdxRead (ClassTransient)
// rather than returned bare as ClassCallerValidation (which wedges the applier).
func TestQueueApplyColdIndexInvalidArgDoesNotWedgeApplier(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	tbl, err := NewTable(TableOptions{
		VShard: 80,
		Log:    NewLocalLog(),
		Clock:  clk,
	})
	require.NoError(t, err)
	defer func() { _ = tbl.Close() }()

	wrapped := tbl.wrapApplyColdIdxReadErr(ErrColdIndexInvalidArg)
	require.ErrorIs(t, wrapped, errTransientColdIdxRead, "apply-side ColdIndex invalid arg must wrap as transient, not bare CallerValidation")
	require.Equal(t, shard.ClassTransient, shard.Classify(wrapped))
	require.True(t, isTransientColdIndexReadErr(wrapped))
}
