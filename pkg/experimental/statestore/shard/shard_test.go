package shard

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

func TestRecordID(t *testing.T) {
	var zero RecordID
	if zero.Valid() {
		t.Fatal("zero RecordID must not be Valid")
	}

	r1 := RecordID{Term: 1, LSN: 10, StageGen: 2}
	r2 := RecordID{Term: 1, LSN: 10, StageGen: 2}
	rDiffTerm := RecordID{Term: 2, LSN: 10, StageGen: 2}
	rDiffGen := RecordID{Term: 1, LSN: 10, StageGen: 3}
	rStandalone := RecordID{Term: 0, LSN: 1, StageGen: 0}

	if !r1.Valid() {
		t.Fatal("r1 must be Valid")
	}
	if !rStandalone.Valid() {
		t.Fatal("standalone RecordID with Term=0, LSN=1 must be Valid")
	}
	if !r1.Equal(r2) {
		t.Fatal("identical RecordIDs must be Equal")
	}
	if r1.Equal(rDiffTerm) {
		t.Fatal("RecordIDs with different Term must not be Equal")
	}
	if r1.Equal(rDiffGen) {
		t.Fatal("RecordIDs with different StageGen must not be Equal")
	}
	if got := r1.String(); got != "RecordID{term=1 lsn=10 stageGen=2}" {
		t.Fatalf("String() = %q", got)
	}
}

func TestWatermarksCheckLSNOrder(t *testing.T) {
	validCases := []struct {
		name string
		w    Watermarks
	}{
		{
			name: "empty_registered",
			w:    Watermarks{WALRegistered: true},
		},
		{
			name: "empty_unregistered",
			w:    Watermarks{WALRegistered: false},
		},
		{
			name: "kv_primary_valid",
			w: Watermarks{
				K: 4, P: 6, A: 6, C: 8, Q: 9, D: 10, S: 12,
				R: 5, F: 5,
				HasQ: true, Primary: true, ApplyNeedsPersistedCommit: true, WALRegistered: true,
			},
		},
		{
			name: "queue_primary_A_above_P_valid",
			w: Watermarks{
				K: 4, P: 5, A: 8, C: 8, Q: 9, D: 10, S: 12,
				R: 5, F: 3,
				HasQ: true, Primary: true, ApplyNeedsPersistedCommit: false, WALRegistered: true,
			},
		},
		{
			name: "follower_ignores_Q",
			w: Watermarks{
				K: 2, P: 3, A: 3, C: 5, Q: 0, D: 6, S: 6,
				R: 3, F: 3,
				HasQ: true, Primary: false, ApplyNeedsPersistedCommit: true, WALRegistered: true,
			},
		},
		{
			name: "forgotten_WAL_preserves_P_and_R_with_F_zero",
			w: Watermarks{
				K: 4, P: 6, A: 6, C: 8, D: 10, S: 10,
				R: 5, F: 0,
				ApplyNeedsPersistedCommit: true, WALRegistered: false,
			},
		},
		{
			name: "max_uint64_no_overflow",
			w: Watermarks{
				K: math.MaxUint64, P: math.MaxUint64, A: math.MaxUint64,
				C: math.MaxUint64, Q: math.MaxUint64, D: math.MaxUint64, S: math.MaxUint64,
				R: math.MaxUint64, F: math.MaxUint64,
				HasQ: true, Primary: true, ApplyNeedsPersistedCommit: true, WALRegistered: true,
			},
		},
	}

	for _, tc := range validCases {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			if err := tc.w.CheckLSNOrder(); err != nil {
				t.Fatalf("expected valid watermarks, got error: %v", err)
			}
			AssertLSNOrder(tc.w)
		})
	}

	baseValid := Watermarks{
		K: 4, P: 6, A: 6, C: 8, Q: 9, D: 10, S: 12,
		R: 5, F: 5,
		HasQ: true, Primary: true, ApplyNeedsPersistedCommit: true, WALRegistered: true,
	}

	invalidCases := []struct {
		name    string
		mutate  func(*Watermarks)
		wantSub string
	}{
		{
			name:    "K_gt_P",
			mutate:  func(w *Watermarks) { w.K = 7; w.A = 7; w.R = 7; w.F = 7 },
			wantSub: "K=7 > P=6",
		},
		{
			name:    "P_gt_C",
			mutate:  func(w *Watermarks) { w.P = 9 },
			wantSub: "P=9 > C=8",
		},
		{
			name:    "C_gt_D",
			mutate:  func(w *Watermarks) { w.C = 11; w.Q = 11 },
			wantSub: "C=11 > D=10",
		},
		{
			name:    "D_gt_S",
			mutate:  func(w *Watermarks) { w.S = 9 },
			wantSub: "D=10 > S=9",
		},
		{
			name:    "K_gt_A",
			mutate:  func(w *Watermarks) { w.A = 3 },
			wantSub: "K=4 > A=3",
		},
		{
			name:    "A_gt_C",
			mutate:  func(w *Watermarks) { w.ApplyNeedsPersistedCommit = false; w.A = 9 },
			wantSub: "A=9 > C=8",
		},
		{
			name:    "A_gt_P_when_ApplyNeedsPersistedCommit",
			mutate:  func(w *Watermarks) { w.A = 7 },
			wantSub: "A=7 > P=6",
		},
		{
			name:    "C_gt_Q_on_primary",
			mutate:  func(w *Watermarks) { w.Q = 7 },
			wantSub: "C=8 > Q=7",
		},
		{
			name:    "Q_gt_D_on_primary",
			mutate:  func(w *Watermarks) { w.Q = 11 },
			wantSub: "Q=11 > D=10",
		},
		{
			name:    "R_gt_K_plus_1",
			mutate:  func(w *Watermarks) { w.R = 6 },
			wantSub: "R=6 > K+1",
		},
		{
			name:    "F_gt_K_plus_1_when_WALRegistered",
			mutate:  func(w *Watermarks) { w.F = 6 },
			wantSub: "F=6 > K+1",
		},
		{
			name:    "F_nonzero_when_WALRegistered_false",
			mutate:  func(w *Watermarks) { w.WALRegistered = false; w.F = 1 },
			wantSub: "F=1 != 0",
		},
	}

	for _, tc := range invalidCases {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			w := baseValid
			tc.mutate(&w)
			err := w.CheckLSNOrder()
			if err == nil {
				t.Fatalf("expected CheckLSNOrder error for %s, got nil (w=%+v)", tc.name, w)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.wantSub)
			}

			// Verify AssertLSNOrder matches the build tag behavior.
			panicked := false
			func() {
				defer func() {
					if recover() != nil {
						panicked = true
					}
				}()
				AssertLSNOrder(w)
			}()
			if InvariantsEnabled && !panicked {
				t.Fatalf("AssertLSNOrder did not panic under -tags invariants for %s", tc.name)
			}
			if !InvariantsEnabled && panicked {
				t.Fatalf("AssertLSNOrder panicked without -tags invariants for %s", tc.name)
			}
		})
	}
}

func TestInitialCommit(t *testing.T) {
	cases := []struct {
		name                   string
		walCommit, p, k, r, d  uint64
		want                   uint64
	}{
		{"all_zero", 0, 0, 0, 0, 0, 0},
		{"R_zero_is_not_evidence", 0, 0, 0, 0, 10, 0},
		{"walCommit_wins", 7, 3, 2, 1, 10, 7},
		{"P_wins", 2, 8, 3, 4, 10, 8},
		{"K_wins", 2, 3, 9, 4, 10, 9},
		{"R_minus_1_wins", 2, 3, 4, 8, 10, 7},
		{"clamped_at_D", 20, 15, 12, 18, 10, 10},
		{"R_eq_1_gives_0", 0, 0, 0, 1, 5, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := InitialCommit(tc.walCommit, tc.p, tc.k, tc.r, tc.d); got != tc.want {
				t.Fatalf("InitialCommit(%d,%d,%d,%d,%d) = %d, want %d",
					tc.walCommit, tc.p, tc.k, tc.r, tc.d, got, tc.want)
			}
		})
	}
}

func TestInitialFloor(t *testing.T) {
	// R > K + 1 must fail with ErrMissingWALPrefix.
	for _, tc := range []struct{ k, r uint64 }{
		{0, 2},
		{5, 7},
		{100, 102},
	} {
		f, err := InitialFloor(tc.k, tc.r)
		if !errors.Is(err, ErrMissingWALPrefix) || f != 0 {
			t.Fatalf("InitialFloor(%d, %d) = (%d, %v), want (0, ErrMissingWALPrefix)", tc.k, tc.r, f, err)
		}
	}

	// Valid R > 0 returns R; R == 0 returns K + 1.
	valid := []struct{ k, r, want uint64 }{
		{0, 0, 1},
		{0, 1, 1},
		{5, 0, 6},
		{5, 1, 1},
		{5, 5, 5},
		{5, 6, 6},
		{math.MaxUint64, 0, math.MaxUint64},
		{math.MaxUint64, math.MaxUint64, math.MaxUint64},
	}
	for _, tc := range valid {
		f, err := InitialFloor(tc.k, tc.r)
		if err != nil || f != tc.want {
			t.Fatalf("InitialFloor(%d, %d) = (%d, %v), want (%d, nil)", tc.k, tc.r, f, err, tc.want)
		}
	}
}

type stubClassifyEngine struct {
	fn func(error) (ErrorClass, bool)
}

func (stubClassifyEngine) Staging() Staging                                        { return nil }
func (stubClassifyEngine) SpillForHeadroom(context.Context, uint64) error          { return nil }
func (stubClassifyEngine) Checkpoint(context.Context, uint64, func(uint64) (uint64, error)) CheckpointResult {
	return CheckpointResult{}
}
func (stubClassifyEngine) Recover(context.Context) (uint64, error) { return 0, nil }
func (stubClassifyEngine) WipeLocal() error                        { return nil }
func (stubClassifyEngine) Close() error                            { return nil }
func (e stubClassifyEngine) ClassifyError(err error) (ErrorClass, bool) {
	if e.fn == nil {
		return ClassNone, false
	}
	return e.fn(err)
}

func TestClassifyErrors(t *testing.T) {
	if got := Classify(nil); got != ClassNone {
		t.Fatalf("Classify(nil) = %v, want ClassNone", got)
	}

	// Every wal sentinel must match cluster/shardconform/error_classes_complete_test.go.
	walCases := []struct {
		err  error
		want ErrorClass
	}{
		{wal.ErrWALHalted, ClassFatalStorage},
		{wal.ErrCorruptSegment, ClassFatalStorage},
		{wal.ErrCorruptBatch, ClassFatalStorage},
		{wal.ErrInvalidRecord, ClassCallerValidation},
		{wal.ErrNonMonotonicLSN, ClassCallerValidation},
		{wal.ErrPrefixHashMismatch, ClassCallerValidation},
		{wal.ErrInvalidTermBarrier, ClassCallerValidation},
		{wal.ErrTruncateBelowCommitted, ClassCallerValidation},
		{wal.ErrWALClosed, ClassRuntimeControl},
		{wal.ErrStaleTerm, ClassRuntimeControl},
	}
	for _, tc := range walCases {
		if got := Classify(tc.err); got != tc.want {
			t.Errorf("Classify(%v) = %v, want %v", tc.err, got, tc.want)
		}
		wrapped := fmt.Errorf("wrapped: %w", tc.err)
		if got := Classify(wrapped); got != tc.want {
			t.Errorf("Classify(wrapped %v) = %v, want %v", tc.err, got, tc.want)
		}
	}

	// Shared shard sentinels and stdlib context/syscall errors.
	shardCases := []struct {
		err  error
		want ErrorClass
	}{
		{ErrFenced, ClassRuntimeControl},
		{ErrNotPrimary, ClassRuntimeControl},
		{ErrNeedsCatchup, ClassRuntimeControl},
		{ErrClosed, ClassRuntimeControl},
		{ErrMutationOutcomeUnknown, ClassRuntimeControl},
		{ErrMissingWALPrefix, ClassRuntimeControl},
		{ErrWALBehindEngine, ClassRuntimeControl},
		{ErrInstallMarkerIndeterminate, ClassFatalStorage},
		{ErrWALHalted, ClassFatalStorage},
		{context.Canceled, ClassTransient},
		{context.DeadlineExceeded, ClassTransient},
		{syscall.EIO, ClassFatalStorage},
		{syscall.ENOSPC, ClassFatalStorage},
		{syscall.EROFS, ClassFatalStorage},
	}
	for _, tc := range shardCases {
		if got := Classify(tc.err); got != tc.want {
			t.Errorf("Classify(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}

	// Fatal storage errors must NEVER be downgraded to transient even when wrapped.
	if got := Classify(WrapClass(ClassTransient, syscall.EIO)); got != ClassFatalStorage {
		t.Fatalf("wrapped syscall.EIO classified as %v, want ClassFatalStorage", got)
	}
	if got := Classify(&OverloadError{Reason: OverloadOverlayBudget, Err: wal.ErrWALHalted}); got != ClassFatalStorage {
		t.Fatalf("OverloadError wrapping ErrWALHalted classified as %v, want ClassFatalStorage", got)
	}

	// WrapClass and OverloadError.
	customErr := errors.New("custom engine sentinel")
	if WrapClass(ClassTransient, nil) != nil {
		t.Fatal("WrapClass(_, nil) must return nil")
	}
	wrapped := WrapClass(ClassCallerValidation, customErr)
	if !errors.Is(wrapped, customErr) {
		t.Fatal("WrapClass must preserve errors.Is")
	}
	if got := Classify(wrapped); got != ClassCallerValidation {
		t.Fatalf("Classify(WrapClass) = %v, want ClassCallerValidation", got)
	}

	for _, reason := range []OverloadReason{
		OverloadOverlayBudget,
		OverloadStagedRecords,
		OverloadBackpressure,
		OverloadArenaMemory,
		OverloadWALPending,
	} {
		oe := &OverloadError{Reason: reason, Detail: "limit hit", Err: customErr}
		if got := Classify(oe); got != ClassTransient {
			t.Fatalf("Classify(OverloadError{%v}) = %v, want ClassTransient", reason, got)
		}
		extracted, ok := IsOverload(fmt.Errorf("rpc: %w", oe))
		if !ok || extracted.Reason != reason {
			t.Fatalf("IsOverload failed for reason %v: ok=%v extracted=%+v", reason, ok, extracted)
		}
		if !strings.Contains(oe.Error(), reason.String()) {
			t.Fatalf("OverloadError.Error() = %q missing reason %q", oe.Error(), reason.String())
		}
	}

	// Engine.ClassifyError + operation-specific defaults.
	engErr := errors.New("engine-transient")
	unknownErr := errors.New("unclassified-boom")
	eng := stubClassifyEngine{fn: func(err error) (ErrorClass, bool) {
		if errors.Is(err, engErr) {
			return ClassTransient, true
		}
		return ClassNone, false
	}}
	if got := ClassifyEngineOp(eng, engErr); got != ClassTransient {
		t.Fatalf("ClassifyEngineOp(engErr) = %v, want ClassTransient", got)
	}
	if got := ClassifyEngineOp(eng, unknownErr); got != ClassFatalStorage {
		t.Fatalf("ClassifyEngineOp(unknownErr) = %v, want ClassFatalStorage default", got)
	}
	if got := ClassifyRead(eng, unknownErr); got != ClassCallerValidation {
		t.Fatalf("ClassifyRead(unknownErr) = %v, want ClassCallerValidation default", got)
	}
	if got := ClassifyRead(eng, syscall.EIO); got != ClassFatalStorage {
		t.Fatalf("ClassifyRead(syscall.EIO) = %v, want ClassFatalStorage", got)
	}

	// Process-wide registration hook.
	regErr := errors.New("registered-engine-error")
	RegisterErrorClassifier(func(err error) (ErrorClass, bool) {
		if errors.Is(err, regErr) {
			return ClassCallerValidation, true
		}
		return ClassNone, false
	})
	if got := Classify(regErr); got != ClassCallerValidation {
		t.Fatalf("Classify(regErr) = %v, want ClassCallerValidation", got)
	}
}

func TestDirtySetBasicAndOverflow(t *testing.T) {
	ds := NewDirtySet()
	if ds.Len() != 0 {
		t.Fatalf("initial Len() = %d, want 0", ds.Len())
	}

	ids := []uint32{0, 1, 63, 64, 4095, 65535, 65536, 100000, math.MaxUint32}
	for _, id := range ids {
		ds.MarkDirty(id)
		ds.MarkDirty(id) // duplicate mark must be idempotent
	}
	if got := ds.Len(); got != len(ids) {
		t.Fatalf("Len() = %d, want %d", got, len(ids))
	}

	// Remove one fast-path ID and one overflow ID.
	ds.Remove(64)
	ds.Remove(100000)
	ds.Remove(100000) // idempotent remove
	if got := ds.Len(); got != len(ids)-2 {
		t.Fatalf("Len() after Remove = %d, want %d", got, len(ids)-2)
	}

	got := ds.TakeDirty(nil)
	slices.Sort(got)
	want := []uint32{0, 1, 63, 4095, 65535, 65536, math.MaxUint32}
	if !slices.Equal(got, want) {
		t.Fatalf("TakeDirty = %v, want %v", got, want)
	}
	if ds.Len() != 0 {
		t.Fatalf("Len() after TakeDirty = %d, want 0", ds.Len())
	}
	if again := ds.TakeDirty(got[:0]); len(again) != 0 {
		t.Fatalf("second TakeDirty = %v, want empty", again)
	}
}

func TestDirtySetConcurrentMarkAndTake(t *testing.T) {
	var ds DirtySet
	const (
		writers    = 8
		perWriter  = 256
		totalIDs   = writers * perWriter
	)

	// Verify zero lost marks under concurrent writers and drainers.
	var seen [totalIDs + 16]bool
	var seenMu sync.Mutex
	stop := make(chan struct{})

	var drainWG sync.WaitGroup
	drainWG.Add(1)
	go func() {
		defer drainWG.Done()
		var buf []uint32
		for {
			buf = ds.TakeDirty(buf[:0])
			if len(buf) > 0 {
				seenMu.Lock()
				for _, id := range buf {
					if int(id) < len(seen) {
						seen[id] = true
					}
				}
				seenMu.Unlock()
			}
			select {
			case <-stop:
				return
			default:
			}
		}
	}()

	var writeWG sync.WaitGroup
	for w := range writers {
		writeWG.Add(1)
		go func(base uint32) {
			defer writeWG.Done()
			for i := uint32(0); i < perWriter; i++ {
				ds.MarkDirty(base + i)
			}
		}(uint32(w * perWriter))
	}
	writeWG.Wait()
	close(stop)
	drainWG.Wait()

	// Final drain after all writers finished must observe any remaining marks.
	for _, id := range ds.TakeDirty(nil) {
		if int(id) < len(seen) {
			seen[id] = true
		}
	}
	for i := range totalIDs {
		if !seen[i] {
			t.Fatalf("shard %d was marked dirty but lost before TakeDirty", i)
		}
	}
}

func TestDirtySetMarkDirtyZeroAllocs(t *testing.T) {
	ds := NewDirtySet()
	ds.MarkDirty(42)
	allocs := testing.AllocsPerRun(100, func() {
		ds.MarkDirty(42)
	})
	if allocs != 0 {
		t.Fatalf("MarkDirty fast path allocated %.1f times/op, want 0", allocs)
	}
}

func TestHooksInterfaces(t *testing.T) {
	var waited uint64
	var w ReadCommitWaiter = ReadCommitWaiterFunc(func(_ context.Context, lsn uint64) error {
		waited = lsn
		return nil
	})
	if err := w.WaitCommitted(context.Background(), 77); err != nil || waited != 77 {
		t.Fatalf("WaitCommitted = (%d, %v), want (77, nil)", waited, err)
	}

	var obs LifecycleObserver = NopLifecycleObserver{}
	obs.OnFenced()
	obs.OnUnfenced(2, true)
	obs.OnWipeForInstall()
	obs.OnResetFromSnapshot(10)
	obs.OnClosed()

	var events []TraceEvent
	var sink TraceSink = func(ev TraceEvent) {
		events = append(events, ev)
	}
	sink(TraceEvent{
		Action:     "ShardCommit.Advance",
		RecordID:   RecordID{Term: 1, LSN: 5, StageGen: 1},
		Watermarks: Watermarks{C: 5, D: 5, S: 5, WALRegistered: true},
		Extra:      map[string]any{"lsn": uint64(5)},
	})
	if len(events) != 1 || events[0].Action != "ShardCommit.Advance" {
		t.Fatalf("unexpected trace events: %+v", events)
	}
}
