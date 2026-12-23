package cluster

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func TestClassifyPartGroupError(t *testing.T) {
	t.Parallel()

	fatalSentinels := []struct {
		name string
		err  error
	}{
		{"pebble.ErrCorruption", pebble.ErrCorruption},
		{"pebble.ErrReadOnly", pebble.ErrReadOnly},
		{"pebblepool.ErrCorruptMeta", pebblepool.ErrCorruptMeta},
		{"io.ErrUnexpectedEOF", io.ErrUnexpectedEOF},
		{"engine.ErrInstallMarkerIndeterminate", engine.ErrInstallMarkerIndeterminate},
		{"ErrIncompatibleFormat", ErrIncompatibleFormat},
	}

	controlSentinels := []struct {
		name string
		err  error
	}{
		{"engine.ErrEngineClosed", engine.ErrEngineClosed},
		{"pebble.ErrClosed", pebble.ErrClosed},
		{"pebblepool.ErrClosed", pebblepool.ErrClosed},
		{"engine.ErrFenced", engine.ErrFenced},
		{"engine.ErrMutationOutcomeUnknown", engine.ErrMutationOutcomeUnknown},
		{"engine.ErrNeedCatchup", engine.ErrNeedCatchup},
		{"ErrNeedCatchup", ErrNeedCatchup},
		{"ErrNotPrimary", ErrNotPrimary},
		{"ErrCatchupAborted", ErrCatchupAborted},
	}

	validationSentinels := []struct {
		name string
		err  error
	}{
		{"ErrNotFenced", ErrNotFenced},
		{"ErrInvalidMessage", ErrInvalidMessage},
		{"engine.ErrSuffixAlreadyApplied", engine.ErrSuffixAlreadyApplied},
		{"ErrPartFrozen", ErrPartFrozen},
		{"ErrPartStaleEpoch", ErrPartStaleEpoch},
		{"ErrPartFutureEpoch", ErrPartFutureEpoch},
		{"ErrPartNotFound", ErrPartNotFound},
		{"ErrPartReclaimed", ErrPartReclaimed},
		{"ErrPartSeqGap", ErrPartSeqGap},
		{"ErrPartitionMoved", ErrPartitionMoved},
		{"ErrPartitionNotFound", ErrPartitionNotFound},
		{"partition.ErrInvalidPartitionID", partition.ErrInvalidPartitionID},
		{"partition.ErrInvalidOwnershipEpoch", partition.ErrInvalidOwnershipEpoch},
		{"partition.ErrInvalidPartitionSeq", partition.ErrInvalidPartitionSeq},
		{"partition.ErrInvalidBatchCount", partition.ErrInvalidBatchCount},
		{"partition.ErrPartitionSeqOverflow", partition.ErrPartitionSeqOverflow},
		{"partition.ErrBatchIndexOutOfRange", partition.ErrBatchIndexOutOfRange},
		{"partition.ErrOwnershipEpochMismatch", partition.ErrOwnershipEpochMismatch},
		{"partition.ErrStaleOwnershipEpoch", partition.ErrStaleOwnershipEpoch},
		{"partition.ErrFutureOwnershipEpoch", partition.ErrFutureOwnershipEpoch},
		{"partition.ErrWrongPartition", partition.ErrWrongPartition},
		{"partition.ErrPartitionMismatch", partition.ErrPartitionMismatch},
		{"partition.ErrNonMonotonicSeq", partition.ErrNonMonotonicSeq},
		{"partition.ErrNonMonotonicPartitionSeq", partition.ErrNonMonotonicPartitionSeq},
		{"partition.ErrNonContiguousSeq", partition.ErrNonContiguousSeq},
		{"partition.ErrShortBuffer", partition.ErrShortBuffer},
		{"partition.ErrInvalidEnvelope", partition.ErrInvalidEnvelope},
		{"partition.ErrUnsupportedEnvelopeVersion", partition.ErrUnsupportedEnvelopeVersion},
		{"partition.ErrPayloadTooLarge", partition.ErrPayloadTooLarge},
	}

	kvEng := &kvGroupEngine{}
	qEng := &queueGroupEngine{}

	// Nil and unrecognized errors.
	cls, ok := classifyPartGroupError(nil)
	require.False(t, ok)
	require.Equal(t, shard.ClassNone, cls)
	cls, ok = kvEng.ClassifyError(nil)
	require.False(t, ok)
	require.Equal(t, shard.ClassNone, cls)
	cls, ok = qEng.ClassifyError(nil)
	require.False(t, ok)
	require.Equal(t, shard.ClassNone, cls)

	unknown := errors.New("custom unrecognized error")
	cls, ok = classifyPartGroupError(unknown)
	require.False(t, ok)
	require.Equal(t, shard.ClassNone, cls)
	cls, ok = kvEng.ClassifyError(unknown)
	require.False(t, ok)
	require.Equal(t, shard.ClassNone, cls)
	cls, ok = qEng.ClassifyError(unknown)
	require.False(t, ok)
	require.Equal(t, shard.ClassNone, cls)

	checkGroup := func(want shard.ErrorClass, list []struct {
		name string
		err  error
	}) {
		for _, tc := range list {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				wrapped := fmt.Errorf("outer context: %w", tc.err)
				for _, e := range []error{tc.err, wrapped} {
					got, matched := classifyPartGroupError(e)
					require.True(t, matched, "classifyPartGroupError(%v)", e)
					require.Equal(t, want, got, "classifyPartGroupError(%v)", e)

					kvGot, kvMatched := kvEng.ClassifyError(e)
					require.True(t, kvMatched, "kvGroupEngine.ClassifyError(%v)", e)
					require.Equal(t, want, kvGot, "kvGroupEngine.ClassifyError(%v)", e)

					qGot, qMatched := qEng.ClassifyError(e)
					require.True(t, qMatched, "queueGroupEngine.ClassifyError(%v)", e)
					require.Equal(t, want, qGot, "queueGroupEngine.ClassifyError(%v)", e)
				}
			})
		}
	}

	checkGroup(shard.ClassFatalStorage, fatalSentinels)
	checkGroup(shard.ClassRuntimeControl, controlSentinels)
	checkGroup(shard.ClassCallerValidation, validationSentinels)

	// Strict precedence: FatalStorage > RuntimeControl > CallerValidation.
	t.Run("precedence", func(t *testing.T) {
		fatalOverControl := fmt.Errorf("%w: %w", engine.ErrFenced, pebble.ErrCorruption)
		fatalOverValidation := fmt.Errorf("%w: %w", ErrPartSeqGap, pebblepool.ErrCorruptMeta)
		controlOverValidation := fmt.Errorf("%w: %w", partition.ErrNonContiguousSeq, ErrNeedCatchup)

		got, ok := classifyPartGroupError(fatalOverControl)
		require.True(t, ok)
		require.Equal(t, shard.ClassFatalStorage, got)

		got, ok = classifyPartGroupError(fatalOverValidation)
		require.True(t, ok)
		require.Equal(t, shard.ClassFatalStorage, got)

		got, ok = classifyPartGroupError(controlOverValidation)
		require.True(t, ok)
		require.Equal(t, shard.ClassRuntimeControl, got)

		// Engine-specific fatal errors must also beat shared validation and control errors.
		kvFatalOverVal := fmt.Errorf("%w: %w", ErrPartNotFound, kvengine.ErrBadPayload)
		got, ok = kvEng.ClassifyError(kvFatalOverVal)
		require.True(t, ok)
		require.Equal(t, shard.ClassFatalStorage, got)

		for _, decodeErr := range []error{
			errors.New("statestore/kvpool: malformed meta record"),
			errors.New("statestore/kvpebble: invalid list item"),
		} {
			for _, other := range []error{ErrPartSeqGap, ErrPartNotFound, engine.ErrFenced} {
				compound := fmt.Errorf("%w: %w", other, decodeErr)
				got, ok = kvEng.ClassifyError(compound)
				require.True(t, ok, "kvEng.ClassifyError(%v)", compound)
				require.Equal(t, shard.ClassFatalStorage, got, "kvEng.ClassifyError(%v)", compound)
			}
		}

		kvCtrlOverVal := fmt.Errorf("%w: %w", partition.ErrInvalidEnvelope, kvengine.ErrClosed)
		got, ok = kvEng.ClassifyError(kvCtrlOverVal)
		require.True(t, ok)
		require.Equal(t, shard.ClassRuntimeControl, got)

		// KV-specific validation and transient still delegate cleanly.
		got, ok = kvEng.ClassifyError(kvstore.ErrOverlayFull)
		require.True(t, ok)
		require.Equal(t, shard.ClassTransient, got)
		got, ok = kvEng.ClassifyError(kvstore.ErrNotFound)
		require.True(t, ok)
		require.Equal(t, shard.ClassCallerValidation, got)

		// Queue-specific fatal & control precedence over shared validation errors.
		qFatalOverVal := fmt.Errorf("%w: %w", ErrPartSeqGap, coldlog.ErrCorruptSegment)
		got, ok = qEng.ClassifyError(qFatalOverVal)
		require.True(t, ok)
		require.Equal(t, shard.ClassFatalStorage, got)

		qFatalOpOverVal := fmt.Errorf("%w: %w", partition.ErrInvalidEnvelope, queueengine.ErrCorruptOp)
		got, ok = qEng.ClassifyError(qFatalOpOverVal)
		require.True(t, ok)
		require.Equal(t, shard.ClassFatalStorage, got)

		qCtrlOverVal := fmt.Errorf("%w: %w", ErrPartNotFound, stqueue.ErrClosed)
		got, ok = qEng.ClassifyError(qCtrlOverVal)
		require.True(t, ok)
		require.Equal(t, shard.ClassRuntimeControl, got)

		qCatchupOverVal := fmt.Errorf("%w: %w", partition.ErrNonContiguousSeq, coldlog.ErrNeedsCatchup)
		got, ok = qEng.ClassifyError(qCatchupOverVal)
		require.True(t, ok)
		require.Equal(t, shard.ClassRuntimeControl, got)

		for _, compound := range []error{
			fmt.Errorf("%w: %w", ErrPartNotFound, stqueue.ErrNeedCatchup),
			fmt.Errorf("%w: %w", ErrPartSeqGap, stqueue.ErrFenced),
			fmt.Errorf("%w: %w", partition.ErrWrongPartition, queueengine.ErrWaitAborted),
		} {
			got, ok = qEng.ClassifyError(compound)
			require.True(t, ok, "qEng.ClassifyError(%v)", compound)
			require.Equal(t, shard.ClassRuntimeControl, got, "qEng.ClassifyError(%v)", compound)
		}

		// Nil-receiver safety on QueueGroup.PersistedCommitLSN.
		require.Equal(t, uint64(0), (*QueueGroup)(nil).PersistedCommitLSN())
	})
}

// -----------------------------------------------------------------------------
// Mock engine & stateful fuzzer for partGroupRuntime
// -----------------------------------------------------------------------------

var (
	errMockTransient  = &shard.OverloadError{Reason: shard.OverloadBackpressure}
	errMockValidation = ErrPartNotFound
	errMockFatal      = pebble.ErrCorruption
)

type mockPartRuntimeEngine struct {
	rt *partGroupRuntime

	mu             sync.Mutex
	staged         map[uint64][]byte
	lastStagedLSN  uint64
	committedLSN   uint64
	persistedLSN   uint64
	appliedLSN     uint64
	nextApplyErr   error
	stickyApplyErr error
	reclaimCount   atomic.Int64
}

func newMockPartRuntimeEngine(rt *partGroupRuntime) *mockPartRuntimeEngine {
	return &mockPartRuntimeEngine{
		rt:     rt,
		staged: make(map[uint64][]byte),
	}
}

func (e *mockPartRuntimeEngine) Staging() shard.Staging { return e }

func (e *mockPartRuntimeEngine) SpillForHeadroom(context.Context, uint64) error { return nil }

func (e *mockPartRuntimeEngine) Checkpoint(_ context.Context, _ uint64, _ func(uint64) (uint64, error)) shard.CheckpointResult {
	e.reclaimCount.Add(1)
	e.rt.recordFlushSuccess()
	return shard.CheckpointResult{CoveredLSN: e.rt.appliedGroupLSN.Load()}
}

func (e *mockPartRuntimeEngine) Recover(context.Context) (uint64, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.appliedLSN, nil
}

func (e *mockPartRuntimeEngine) WipeLocal() error {
	e.mu.Lock()
	clear(e.staged)
	e.lastStagedLSN = 0
	e.committedLSN = 0
	e.persistedLSN = 0
	e.appliedLSN = 0
	e.mu.Unlock()
	e.rt.resetAllWatermarks()
	return nil
}

func (e *mockPartRuntimeEngine) ClassifyError(err error) (shard.ErrorClass, bool) {
	return classifyPartGroupError(err)
}

func (e *mockPartRuntimeEngine) Close() error { return nil }

func (e *mockPartRuntimeEngine) Admit(items []shard.AdmitItem) (bool, error) {
	return true, nil
}

func (e *mockPartRuntimeEngine) Add(lsn uint64, payload []byte) error {
	e.mu.Lock()
	e.staged[lsn] = append([]byte(nil), payload...)
	if lsn > e.lastStagedLSN {
		e.lastStagedLSN = lsn
	}
	e.mu.Unlock()
	return nil
}

func (e *mockPartRuntimeEngine) SetLastLSN(lsn uint64) {
	e.mu.Lock()
	if lsn > e.lastStagedLSN {
		e.lastStagedLSN = lsn
	}
	e.mu.Unlock()
}

func (e *mockPartRuntimeEngine) SetPersistedCommitLSN(lsn uint64) {
	e.mu.Lock()
	if lsn > e.persistedLSN {
		e.persistedLSN = lsn
	}
	e.mu.Unlock()
	e.rt.SetPersistedCommitLSN(lsn)
}

func (e *mockPartRuntimeEngine) MinNonTruncatableLSN() uint64 {
	return e.rt.MinNonTruncatableLSN()
}

func (e *mockPartRuntimeEngine) AdvanceCommit(lsn uint64) {
	e.mu.Lock()
	if lsn > e.committedLSN {
		e.committedLSN = lsn
	}
	e.mu.Unlock()
	e.rt.advanceCommittedLSN(lsn)
}

func (e *mockPartRuntimeEngine) Apply(upTo uint64) shard.ApplyResult {
	e.mu.Lock()
	var err error
	if e.stickyApplyErr != nil {
		err = e.stickyApplyErr
	} else if e.nextApplyErr != nil {
		err = e.nextApplyErr
		e.nextApplyErr = nil
	}
	if err == nil && upTo > e.appliedLSN {
		e.appliedLSN = upTo
		for lsn := range e.staged {
			if lsn <= upTo {
				delete(e.staged, lsn)
			}
		}
	}
	applied := e.appliedLSN
	e.mu.Unlock()

	if err == nil && applied > 0 {
		e.rt.advanceAppliedGroupLSN(applied)
	}
	e.rt.recordApplyStats(upTo, err)
	return shard.ApplyResult{
		AppliedThrough: e.rt.appliedGroupLSN.Load(),
		Err:            err,
	}
}

func (e *mockPartRuntimeEngine) Truncate(lsn uint64) {
	e.mu.Lock()
	for k := range e.staged {
		if k > lsn {
			delete(e.staged, k)
		}
	}
	if e.lastStagedLSN > lsn {
		e.lastStagedLSN = max(lsn, e.appliedLSN)
	}
	if e.committedLSN > lsn {
		e.committedLSN = max(lsn, e.appliedLSN)
	}
	e.mu.Unlock()
	e.rt.truncateCommittedLSN(lsn)
	e.rt.notifyApplied()
}

func (e *mockPartRuntimeEngine) Reset(baseLSN uint64) {
	e.mu.Lock()
	clear(e.staged)
	e.lastStagedLSN = baseLSN
	e.committedLSN = baseLSN
	e.persistedLSN = baseLSN
	if e.appliedLSN > baseLSN {
		e.appliedLSN = baseLSN
	}
	e.mu.Unlock()
	e.rt.resetAppliedAndWatermarks(baseLSN)
}

func (e *mockPartRuntimeEngine) Bytes() int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return int64(len(e.staged) * 32)
}

func (e *mockPartRuntimeEngine) setNextApplyErr(err error) {
	e.mu.Lock()
	e.nextApplyErr = err
	e.mu.Unlock()
}

func (e *mockPartRuntimeEngine) setStickyApplyErr(err error) {
	e.mu.Lock()
	e.stickyApplyErr = err
	e.mu.Unlock()
}

func TestPartGroupRuntimeLifecycleAndDeferredApply(t *testing.T) {
	t.Parallel()

	seeds := 24
	if v := os.Getenv("PART_RUNTIME_FUZZ_SEEDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			seeds = n
		}
	}
	steps := 200
	if v := os.Getenv("PART_RUNTIME_FUZZ_STEPS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			steps = n
		}
	}
	trace := os.Getenv("PART_RUNTIME_FUZZ_TRACE") == "1"

	for seed := 0; seed < seeds; seed++ {
		seed := seed
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			t.Parallel()
			rng := rand.New(rand.NewPCG(uint64(seed+1)*0x9e3779b97f4a7c15, uint64(seed+77)*0xbf58476d1ce4e5b9))
			useWAL := seed%2 == 0
			deferApply := (seed/2)%2 == 0
			traceCommit := (seed/4)%2 == 0
			alwaysVis := (seed/8)%2 == 0

			clk := sim.NewSimClock(time.Unix(1_767_800_000, 0))
			var (
				w     *wal.WAL
				coord *wal.NodeWALCoordinator
			)
			if useWAL {
				wfs := sim.NewSimFS(sim.NewRand(uint64(seed*31 + 3)))
				var err error
				w, err = wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
				require.NoError(t, err)
				t.Cleanup(func() { _ = w.Close() })
				coord = wal.NewNodeWALCoordinator(w, clk)
				t.Cleanup(func() { _ = coord.Close() })
			}

			var (
				pr   partGroupRuntime
				eng  = newMockPartRuntimeEngine(&pr)
				evMu sync.Mutex
				evs  []string
			)
			recordEv := func(name string) {
				// Re-enter leaf-lock accessors inside every hook to prove zero
				// partGroupRuntime locks are held when hooks fire.
				_ = pr.LastApplyError()
				_ = pr.getReplicationHook()
				_ = pr.getReadCommitWaiter()
				evMu.Lock()
				evs = append(evs, name)
				evMu.Unlock()
			}
			takeEvs := func() []string {
				evMu.Lock()
				out := append([]string(nil), evs...)
				evs = nil
				evMu.Unlock()
				return out
			}

			var onCommitPersisted func(uint64)
			if traceCommit {
				onCommitPersisted = func(lsn uint64) {
					recordEv(fmt.Sprintf("commitPersisted:%d", lsn))
				}
			}

			err := openPartGroupRuntime(&pr, context.Background(), partGroupRuntimeOpenConfig{
				GroupID:                       uint32(100 + seed),
				Kind:                          ShardKindKV,
				LogLabel:                      "fuzzgroup",
				NodeID:                        fmt.Sprintf("n-%d", seed),
				Engine:                        eng,
				WAL:                           w,
				WALCoord:                      coord,
				Clock:                         clk,
				Logger:                        slog.New(slog.NewTextHandler(io.Discard, nil)),
				StartFenced:                   false,
				CommitTracking:                true,
				DeferEngineApply:              deferApply,
				AlwaysCommitOverlayVisibility: alwaysVis,
				OverlayLimitBytes:             64 << 10,
				OverlayPressureBytes:          32 << 10,
				ReclaimTimeout:                2 * time.Second,
				Hooks: partGroupRuntimeHooks{
					mapErr: mapKVShardErr,
					onFence: func() {
						recordEv("fence")
					},
					onSetFenced: func(req, now bool) {
						recordEv(fmt.Sprintf("setFenced:%v:%v", req, now))
					},
					onUnfencePrimary: func(term uint64) {
						recordEv(fmt.Sprintf("unfencePrimary:%d", term))
					},
					onBeforeUnfenceFollower: func(term uint64) {
						// Verify this runs BEFORE rt.UnfenceFollower updates term / unfences.
						recordEv(fmt.Sprintf("beforeUnfenceFollower:%d:fenced=%v", term, pr.IsFenced()))
					},
					onAfterUnfenceFollower: func(term uint64) {
						// Verify this runs AFTER rt.UnfenceFollower.
						recordEv(fmt.Sprintf("afterUnfenceFollower:%d:fenced=%v", term, pr.IsFenced()))
					},
					onSetTerm: func(term uint64) {
						recordEv(fmt.Sprintf("setTerm:%d", term))
					},
					onRebuild: func(maxLSN uint64) {
						recordEv(fmt.Sprintf("rebuild:%d", maxLSN))
					},
					onReclaimPreflight: func() {
						recordEv("reclaimPreflight")
					},
					onCommitPersisted: onCommitPersisted,
				},
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = pr.rt.Close() })

			// Verify initial invariants right after open.
			require.Equal(t, uint64(0), pr.Term(), "AllowZeroInitialTerm must start fresh runtime at term 0")
			require.Equal(t, uint32(100+seed), pr.ShardID())
			require.Equal(t, uint32(100+seed), pr.GroupID())
			require.Equal(t, ShardKindKV, pr.ShardKind())
			require.Equal(t, traceCommit, pr.TracesCommitPersist())

			// Pause background applier when DeferEngineApply is true so step-by-step
			// HasPendingApply invariants are deterministic (concurrent_race_stress
			// exercises the live unpaused background applier under -race).
			if deferApply {
				pr.rt.PauseAndDrainApply()
			}

			var (
				curTerm       uint64 = 1
				prevApplyErrs uint64
				prevFlushErrs uint64
				expectedFatal bool
			)
			appendValidRecs := func(n int, commit bool, payloadTag string) error {
				if pr.IsFenced() {
					pr.UnfenceFollower(curTerm)
					takeEvs()
				}
				_, _, stagedLSN, prevHash := pr.WALState()
				recs := make([]wal.Record, n)
				h := prevHash
				for i := 0; i < n; i++ {
					lsn := stagedLSN + uint64(i+1)
					payload := []byte(fmt.Sprintf("%s-r%d", payloadTag, i))
					h = wal.NextPrefixHash(h, curTerm, lsn, wal.RecPartitionBatch, payload)
					recs[i] = wal.Record{
						ShardID:    pr.GroupID(),
						Term:       curTerm,
						LSN:        lsn,
						PrefixHash: h,
						Type:       wal.RecPartitionBatch,
						Payload:    payload,
					}
				}
				commitLSN := pr.CommittedLSN()
				if commit {
					commitLSN = recs[len(recs)-1].LSN
				}
				if rng.IntN(2) == 0 {
					return pr.ApplyReplicatedWithCommit(recs, commitLSN)
				}
				st, sErr := pr.StageReplicated(recs)
				if sErr != nil {
					return sErr
				}
				if wErr := pr.WaitReplicatedDurable(st); wErr != nil {
					return wErr
				}
				return pr.CompleteReplicatedWithCommit(st, commitLSN)
			}
			pr.SetTerm(curTerm)
			require.Equal(t, []string{"setTerm:1"}, takeEvs())
			pr.UnfenceFollower(curTerm)
			initEvs := takeEvs()
			require.Len(t, initEvs, 2)
			require.Contains(t, initEvs[0], "beforeUnfenceFollower:1")
			require.Contains(t, initEvs[1], "afterUnfenceFollower:1")

			assertInvariants := func(step int, op string) {
				t.Helper()
				es := pr.errorStats()
				require.GreaterOrEqual(t, es.ApplyErrors, prevApplyErrs, "seed=%d step=%d op=%s applyErrors regressed", seed, step, op)
				require.GreaterOrEqual(t, es.FlushErrors, prevFlushErrs, "seed=%d step=%d op=%s flushErrors regressed", seed, step, op)
				prevApplyErrs = es.ApplyErrors
				prevFlushErrs = es.FlushErrors

				// Exact HasPendingApply predicate check.
				wantPending := false
				if !pr.rt.Closed() && !pr.rt.Installing() && !pr.rt.NeedsCatchup() && pr.UnhealthyError() == nil {
					if pr.hasLastApplyErr() {
						wantPending = true
					} else {
						target := pr.CommittedLSN()
						if w != nil {
							if p := w.PersistedCommittedLSN(pr.GroupID()); p < target {
								target = p
							}
						}
						wantPending = pr.EngineAppliedLSN() < target
					}
				}
				require.Equal(t, wantPending, pr.HasPendingApply(),
					"seed=%d step=%d op=%s HasPendingApply mismatch (applied=%d committed=%d hasErr=%v unhealthy=%v)",
					seed, step, op, pr.EngineAppliedLSN(), pr.CommittedLSN(), pr.hasLastApplyErr(), pr.UnhealthyError())
				require.Equal(t, wantPending, pr.NeedsPersistedNotify(pr.PersistedCommitLSN()))
			}

			for step := 0; step < steps; step++ {
				if expectedFatal {
					break
				}
				clk.Advance(time.Millisecond)
				ctx := context.Background()
				choice := rng.IntN(100)
				opName := ""

				switch {
				case choice < 24:
					// Replicate 1-3 records via ApplyReplicatedWithCommit or Stage/Wait/Complete.
					opName = "replicate"
					if pr.IsFenced() {
						pr.UnfenceFollower(curTerm)
						gotEvs := takeEvs()
						require.Len(t, gotEvs, 2)
						require.Contains(t, gotEvs[0], "beforeUnfenceFollower")
						require.Contains(t, gotEvs[1], "afterUnfenceFollower")
					}
					_ = appendValidRecs(1+rng.IntN(3), rng.IntN(2) == 0, fmt.Sprintf("s%d", step))

				case choice < 36:
					// Advance commit to staged LSN.
					opName = "set_committed"
					_, _, stagedLSN, _ := pr.WALState()
					if stagedLSN > pr.CommittedLSN() {
						pr.SetCommittedLSN(stagedLSN)
					}

				case choice < 48:
					// Inject transient or validation error on next apply and attempt apply.
					opName = "inject_nonfatal_err"
					if rng.IntN(2) == 0 {
						eng.setNextApplyErr(errMockTransient)
					} else {
						eng.setNextApplyErr(errMockValidation)
					}
					_ = pr.PersistAndApplyCommitted()
					require.Nil(t, pr.UnhealthyError(), "non-fatal apply error must never latch unhealthy")

				case choice < 60:
					// Promotion-drain test: latch lastApplyErr at equal LSN (or current state)
					// and verify FlushPendingReplicatedContext drains & clears it cleanly.
					opName = "equal_lsn_drain_latched_err"
					eng.setNextApplyErr(nil)
					eng.setStickyApplyErr(nil)
					// If shard.Runtime cached a caller-validation error at the current
					// committedLSN, advance commit by one record so retry is permitted.
					if errors.Is(pr.LastApplyError(), errMockValidation) && pr.AppliedLSN() < pr.CommittedLSN() {
						require.NoError(t, appendValidRecs(1, true, fmt.Sprintf("unblock-%d", step)))
					}
					// First drain any unapplied records cleanly.
					if deferApply {
						pr.rt.ResumeApply()
					}
					require.NoError(t, pr.FlushPendingReplicatedContext(ctx))
					require.Equal(t, pr.CommittedLSN(), pr.AppliedLSN())
					require.Equal(t, pr.CommittedLSN(), pr.EngineAppliedLSN())

					// Latch a stale non-fatal apply error at AppliedLSN == CommittedLSN.
					pr.recordApplyStats(pr.CommittedLSN(), errMockTransient)
					require.True(t, pr.HasPendingApply(), "latched lastApplyErr at equal LSN must report HasPendingApply=true")
					require.NotNil(t, pr.LastApplyError())

					// FlushPendingReplicatedContext MUST NOT skip when lastApplyErr != nil;
					// it must run PersistAndApplyCommitted and clear lastApplyErr!
					require.NoError(t, pr.FlushPendingReplicatedContext(ctx))
					require.Nil(t, pr.LastApplyError(), "FlushPendingReplicatedContext must clear stale lastApplyErr at equal LSN")
					require.False(t, pr.HasPendingApply())
					if deferApply {
						pr.rt.PauseAndDrainApply()
					}

				case choice < 68:
					// ApplyPersisted / OnCommitPersisted.
					opName = "apply_persisted"
					eng.setNextApplyErr(nil)
					pr.OnCommitPersisted(pr.CommittedLSN())
					gotEvs := takeEvs()
					if traceCommit {
						require.Equal(t, []string{fmt.Sprintf("commitPersisted:%d", pr.CommittedLSN())}, gotEvs)
					} else {
						require.Empty(t, gotEvs)
					}
					_ = pr.ApplyPersisted(pr.CommittedLSN())

				case choice < 76:
					// FlushPendingUpToContext (partial or full committed target).
					opName = "flush_up_to"
					eng.setNextApplyErr(nil)
					c := pr.CommittedLSN()
					if c > 0 {
						target := 1 + uint64(rng.IntN(int(c)))
						if deferApply {
							pr.rt.ResumeApply()
							_ = pr.FlushPendingUpToContext(ctx, target)
							pr.rt.PauseAndDrainApply()
						} else {
							_ = pr.FlushPendingUpToContext(ctx, target)
						}
					}

				case choice < 83:
					// Fence -> TruncateWAL / RebuildFromWAL -> Unfence(primary) -> UnfenceFollower.
					opName = "fence_unfence_cycle"
					takeEvs()
					_, _, _, fErr := pr.Fence()
					require.NoError(t, fErr)
					require.Equal(t, []string{"fence"}, takeEvs())
					require.True(t, pr.IsFenced())

					// RebuildFromWAL at committed anchor.
					anchor := pr.CommittedLSN()
					if rbErr := pr.RebuildFromWAL(anchor); rbErr == nil {
						require.Equal(t, []string{fmt.Sprintf("rebuild:%d", anchor)}, takeEvs())
					} else {
						takeEvs()
					}

					// Promote to primary at next term.
					curTerm++
					pr.Unfence(curTerm)
					require.Equal(t, []string{fmt.Sprintf("unfencePrimary:%d", curTerm)}, takeEvs())
					require.False(t, pr.IsFenced())
					require.Equal(t, curTerm, pr.Term())

					// Append a term barrier as primary.
					_, _ = pr.AppendTermBarrier(curTerm)

					// Fence and transition back to follower.
					_, _, _, fErr = pr.Fence()
					require.NoError(t, fErr)
					require.Equal(t, []string{"fence"}, takeEvs())

					curTerm++
					pr.UnfenceFollower(curTerm)
					gotEvs := takeEvs()
					require.Len(t, gotEvs, 2)
					require.Equal(t, fmt.Sprintf("beforeUnfenceFollower:%d:fenced=true", curTerm), gotEvs[0])
					require.Equal(t, fmt.Sprintf("afterUnfenceFollower:%d:fenced=false", curTerm), gotEvs[1])

				case choice < 89:
					// SetFenced(true) / SetFenced(false) hook check.
					opName = "set_fenced"
					takeEvs()
					pr.SetFenced(true)
					require.Equal(t, []string{"setFenced:true:true"}, takeEvs())
					pr.SetFenced(false)
					require.Equal(t, []string{"setFenced:false:false"}, takeEvs())
					// Return to follower mode for subsequent AppendReplicated steps.
					_, _, _, _ = pr.Fence()
					takeEvs()
					curTerm++
					pr.UnfenceFollower(curTerm)
					takeEvs()

				case choice < 94:
					// ReclaimWALContext & hook preflight check.
					opName = "reclaim"
					takeEvs()
					require.NoError(t, pr.ReclaimWALContext(ctx))
					require.Equal(t, []string{"reclaimPreflight"}, takeEvs())

				case choice < 98:
					// Hook accessors round-trip.
					opName = "hooks_roundtrip"
					pr.SetReplicationHook(nil)
					require.Nil(t, pr.getReplicationHook())
					waiter := func(context.Context, uint64) error { return nil }
					pr.SetReadCommitWaiter(waiter)
					require.NotNil(t, pr.getReadCommitWaiter())
					pr.SetReadCommitWaiter(nil)
					require.Nil(t, pr.getReadCommitWaiter())

				default:
					// Fatal error path on the final seeds only (last 2 seeds, late step):
					// verify fatal error latches unhealthy and PersistAndApplyCommitted
					// NEVER clears lastApplyErr or returns nil.
					if seed >= seeds-2 && step > steps/2 {
						opName = "fatal_error_latches"
						if deferApply {
							pr.rt.ResumeApply()
						}
						eng.setStickyApplyErr(errMockFatal)
						_ = appendValidRecs(1, true, fmt.Sprintf("fatal-%d", step))
						_ = pr.PersistAndApplyCommitted()
						require.Error(t, pr.UnhealthyError())
						require.Error(t, pr.LastApplyError())
						require.Error(t, pr.PersistAndApplyCommitted())
						require.Error(t, pr.FlushPendingReplicatedContext(ctx))
						require.False(t, pr.HasPendingApply(), "unhealthy runtime must report HasPendingApply=false")
						expectedFatal = true
					}
				}

				if trace && opName != "" {
					t.Logf("seed=%d step=%d op=%s term=%d committed=%d applied=%d engApplied=%d pending=%v err=%v",
						seed, step, opName, pr.Term(), pr.CommittedLSN(), pr.AppliedLSN(), pr.EngineAppliedLSN(), pr.HasPendingApply(), pr.LastApplyError())
				}
				assertInvariants(step, opName)
			}

			// End-of-seed drain gate for non-fatal seeds.
			if !expectedFatal {
				if deferApply {
					pr.rt.ResumeApply()
				}
				eng.setNextApplyErr(nil)
				eng.setStickyApplyErr(nil)
				ctx := context.Background()
				if errors.Is(pr.LastApplyError(), errMockValidation) && pr.AppliedLSN() < pr.CommittedLSN() {
					require.NoError(t, appendValidRecs(1, true, "drain-unblock"))
				}
				require.NoError(t, pr.FlushPendingReplicatedContext(ctx))
				require.Nil(t, pr.LastApplyError())
				require.Nil(t, pr.UnhealthyError())
				require.False(t, pr.HasPendingApply())
				require.Equal(t, pr.CommittedLSN(), pr.AppliedLSN())
				require.Equal(t, pr.CommittedLSN(), pr.EngineAppliedLSN())
			}
		})
	}

	// Concurrent -race stress test exercising partGroupRuntime methods in parallel.
	t.Run("concurrent_race_stress", func(t *testing.T) {
		t.Parallel()
		clk := sim.NewSimClock(time.Unix(1_767_810_000, 0))
		wfs := sim.NewSimFS(sim.NewRand(777))
		w, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		t.Cleanup(func() { _ = w.Close() })
		coord := wal.NewNodeWALCoordinator(w, clk)
		t.Cleanup(func() { _ = coord.Close() })

		var pr partGroupRuntime
		eng := newMockPartRuntimeEngine(&pr)
		require.NoError(t, openPartGroupRuntime(&pr, context.Background(), partGroupRuntimeOpenConfig{
			GroupID:                       909,
			Kind:                          ShardKindQueue,
			LogLabel:                      "racegroup",
			NodeID:                        "race-n1",
			Engine:                        eng,
			WAL:                           w,
			WALCoord:                      coord,
			Clock:                         clk,
			Logger:                        slog.New(slog.NewTextHandler(io.Discard, nil)),
			CommitTracking:                true,
			DeferEngineApply:              true,
			AlwaysCommitOverlayVisibility: false,
			OverlayLimitBytes:             64 << 10,
			Hooks: partGroupRuntimeHooks{
				mapErr: mapQueueGroupErr,
				onFence: func() {
					_ = pr.LastApplyError()
				},
				onBeforeUnfenceFollower: func(uint64) {
					_ = pr.getReplicationHook()
				},
				onAfterUnfenceFollower: func(uint64) {
					_ = pr.getReadCommitWaiter()
				},
				onCommitPersisted: func(uint64) {
					_ = pr.errorStats()
				},
			},
		}))
		t.Cleanup(func() { _ = pr.rt.Close() })

		pr.SetTerm(1)
		pr.UnfenceFollower(1)

		var stop atomic.Bool
		var wg sync.WaitGroup

		// Goroutine 1: replicate + commit records.
		wg.Add(1)
		go func() {
			defer wg.Done()
			var prevHash uint64
			for i := uint64(1); i <= 80; i++ {
				payload := []byte("race-payload")
				prevHash = wal.NextPrefixHash(prevHash, 1, i, wal.RecPartitionBatch, payload)
				rec := wal.Record{
					ShardID:    909,
					Term:       1,
					LSN:        i,
					PrefixHash: prevHash,
					Type:       wal.RecPartitionBatch,
					Payload:    payload,
				}
				_ = pr.ApplyReplicatedWithCommit([]wal.Record{rec}, i)
				if i%7 == 0 {
					eng.setNextApplyErr(errMockTransient)
				}
				time.Sleep(time.Millisecond / 4)
			}
			stop.Store(true)
		}()

		// Goroutine 2: concurrent PersistAndApplyCommitted / FlushPendingReplicatedContext / ApplyPersisted.
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx := context.Background()
			for !stop.Load() {
				_ = pr.ApplyPersisted(pr.CommittedLSN())
				_ = pr.FlushPendingReplicatedContext(ctx)
				pr.OnCommitPersisted(pr.CommittedLSN())
			}
		}()

		// Goroutine 3: concurrent stats, hooks, and read accessors.
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				_ = pr.HasPendingApply()
				_ = pr.LastApplyError()
				_ = pr.errorStats()
				_ = pr.Watermarks()
				_ = pr.DurableLSN()
				pr.recordFlushStats(errMockTransient)
				pr.recordFlushSuccess()
				pr.SetReadCommitWaiter(func(context.Context, uint64) error { return nil })
				_ = pr.getReadCommitWaiter()
				pr.SetReadCommitWaiter(nil)
			}
		}()

		wg.Wait()
		eng.setNextApplyErr(nil)
		require.NoError(t, pr.FlushPendingReplicatedContext(context.Background()))
		require.Nil(t, pr.LastApplyError())
		require.False(t, pr.HasPendingApply())
		require.Equal(t, pr.CommittedLSN(), pr.AppliedLSN())
		require.Equal(t, pr.CommittedLSN(), pr.EngineAppliedLSN())
	})
}

func TestPoolKeptSummaryAndHideAllPoolPartitions(t *testing.T) {
	t.Parallel()

	require.Nil(t, poolBackgroundError(nil))

	for _, usePebble := range []bool{false, true} {
		usePebble := usePebble
		t.Run(fmt.Sprintf("pebble=%v", usePebble), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_767_820_000, 0))

			const (
				targetGroup  uint32 = 42
				siblingGroup uint32 = 43
			)

			var (
				pebbleDB *pebblepool.DB
				memDB    *pebblepool.MemDB
			)
			if usePebble {
				pool, err := pebblepool.Open(pebblepool.PoolConfig{
					Dir:           "pool-helper-test",
					FS:            vfs.NewMem(),
					Class:         pebblepool.ClassKV,
					NumDBs:        1,
					MemTableBytes: 1 << 20,
					Clock:         clk,
				})
				require.NoError(t, err)
				t.Cleanup(func() { _ = pool.Close() })
				pebbleDB = pool.DBForGroup(targetGroup)
				require.Nil(t, poolBackgroundError(pebbleDB))
			} else {
				pool, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
				require.NoError(t, err)
				t.Cleanup(func() { _ = pool.Close() })
				memDB = pool.DBForGroup(targetGroup)
			}

			// Helper to create a partition and advance its applied GroupLSN.
			seedPart := func(gid uint32, pid partition.PartitionID, lsn uint64) {
				t.Helper()
				if pebbleDB != nil {
					h, err := pebbleDB.OpenOrCreatePartition(ctx, gid, pid, 1)
					require.NoError(t, err)
					meta := h.Meta()
					meta.AppliedGroupLSN = lsn
					require.NoError(t, h.ApplyControlMeta(meta, lsn))
					require.NoError(t, h.Close())
				} else {
					h, err := memDB.OpenOrCreatePartition(ctx, gid, pid, 1)
					require.NoError(t, err)
					meta := h.Meta()
					meta.AppliedGroupLSN = lsn
					require.NoError(t, h.ApplyControlMeta(meta, lsn))
					require.NoError(t, h.Close())
				}
			}

			seedPart(targetGroup, 10, 100)
			seedPart(targetGroup, 20, 250)
			seedPart(siblingGroup, 30, 999)

			if pebbleDB != nil {
				require.NoError(t, pebbleDB.RecordPartitionTombstone(ctx, targetGroup, 99, 5))
				require.NoError(t, pebbleDB.SetGroupAppliedLSN(targetGroup, 250))
				require.NoError(t, pebbleDB.SetGroupAppliedLSN(siblingGroup, 999))
				require.NoError(t, pebbleDB.FlushContext(ctx))
			} else {
				require.NoError(t, memDB.RecordPartitionTombstone(ctx, targetGroup, 99, 5))
				require.NoError(t, memDB.SetGroupAppliedLSN(targetGroup, 250))
				require.NoError(t, memDB.SetGroupAppliedLSN(siblingGroup, 999))
				require.NoError(t, memDB.FlushContext(ctx))
			}

			// poolKeptSummary must return exact read-only summary for targetGroup
			// without mixing in siblingGroup.
			ckpt, partLSNs := poolKeptSummary(pebbleDB, memDB, targetGroup)
			require.Equal(t, uint64(250), ckpt)
			require.Equal(t, map[string]uint64{"10": 100, "20": 250}, partLSNs)

			sibCkpt, sibLSNs := poolKeptSummary(pebbleDB, memDB, siblingGroup)
			require.Equal(t, uint64(999), sibCkpt)
			require.Equal(t, map[string]uint64{"30": 999}, sibLSNs)

			// hideAllPoolPartitions must hide only targetGroup and return its IDs.
			hidden, err := hideAllPoolPartitions(ctx, pebbleDB, memDB, targetGroup)
			require.NoError(t, err)
			slices.Sort(hidden)
			require.Equal(t, []partition.PartitionID{10, 20}, hidden)

			// Post-drain assertions for targetGroup.
			ckptAfter, partLSNsAfter := poolKeptSummary(pebbleDB, memDB, targetGroup)
			require.Equal(t, uint64(0), ckptAfter)
			require.Empty(t, partLSNsAfter)

			if pebbleDB != nil {
				entries, err := pebbleDB.ListPartitions(targetGroup)
				require.NoError(t, err)
				require.Empty(t, entries)
				allEntries, err := pebbleDB.ListAllPartitions(targetGroup)
				require.NoError(t, err)
				for _, ent := range allEntries {
					require.NotEqual(t, partition.PartitionID(99), ent.PartitionID, "group tombstones must be cleared")
				}
			} else {
				entries, err := memDB.ListPartitions(targetGroup)
				require.NoError(t, err)
				require.Empty(t, entries)
				allEntries, err := memDB.ListAllPartitions(targetGroup)
				require.NoError(t, err)
				for _, ent := range allEntries {
					require.NotEqual(t, partition.PartitionID(99), ent.PartitionID, "group tombstones must be cleared")
				}
			}

			// Sibling group must remain completely untouched.
			sibCkptAfter, sibLSNsAfter := poolKeptSummary(pebbleDB, memDB, siblingGroup)
			require.Equal(t, uint64(999), sibCkptAfter)
			require.Equal(t, map[string]uint64{"30": 999}, sibLSNsAfter)
		})
	}
}
