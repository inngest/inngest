package shard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

var (
	errListTestMalformed = errors.New("listtest: malformed payload")
	errListTestTransient = errors.New("listtest: transient apply error")
	errListTestDetReject = errors.New("listtest: deterministic rejection")
)

type listTestOp struct {
	Key    string `json:"k"`
	Val    string `json:"v"`
	Reject bool   `json:"reject,omitempty"`
}

func encodeListTestOp(op listTestOp) []byte {
	b, err := json.Marshal(op)
	if err != nil {
		panic(err)
	}
	return b
}

func decodeListTestOp(raw []byte) (listTestOp, error) {
	if len(raw) == 0 {
		return listTestOp{}, fmt.Errorf("%w: empty", errListTestMalformed)
	}
	var op listTestOp
	if err := json.Unmarshal(raw, &op); err != nil {
		return listTestOp{}, fmt.Errorf("%w: %v", errListTestMalformed, err)
	}
	if op.Key == "" {
		return listTestOp{}, fmt.Errorf("%w: empty key", errListTestMalformed)
	}
	return op, nil
}

func TestListStaging_BasicPeekCompleteAndRetryHead(t *testing.T) {
	t.Parallel()

	ls := NewListStaging(ListStagingConfig{
		MaxBytes: 1024,
		MaxItems: 10,
		Validate: func(p []byte) error {
			_, err := decodeListTestOp(p)
			return err
		},
	})

	id1 := RecordID{Term: 1, LSN: 1, StageGen: 0}
	id2 := RecordID{Term: 1, LSN: 2, StageGen: 0}
	id3 := RecordID{Term: 1, LSN: 3, StageGen: 0}

	p1 := encodeListTestOp(listTestOp{Key: "k1", Val: "v1"})
	p2 := encodeListTestOp(listTestOp{Key: "k2", Val: "v2"})
	p3 := encodeListTestOp(listTestOp{Key: "k3", Val: "v3"})

	// Verify payload cloning isolates staged payloads from caller mutations.
	mutBuf := append([]byte(nil), p1...)
	require.NoError(t, ls.AddStaged(id1, mutBuf))
	mutBuf[0] = 'X'

	require.NoError(t, ls.AddRecord(wal.Record{LSN: 2, Payload: p2}, id2))
	require.NoError(t, ls.AddStaged(id3, p3))

	require.Equal(t, 3, ls.Len())
	require.Equal(t, int64(len(p1)+len(p2)+len(p3)), ls.Bytes())
	require.Equal(t, uint64(3), ls.LastLSN())

	// Nothing committed yet -> PeekCommitted returns empty.
	require.Empty(t, ls.PeekCommitted(3))

	// Commit through LSN 2 only; LSN 3 remains uncommitted.
	ls.AdvanceCommit(2)
	require.Equal(t, uint64(2), ls.CommittedLSN())

	peeked := ls.PeekCommitted(10)
	require.Len(t, peeked, 2)
	require.Equal(t, id1, peeked[0].ID)
	require.Equal(t, p1, peeked[0].Payload)
	require.Equal(t, id2, peeked[1].ID)
	require.Equal(t, p2, peeked[1].Payload)

	// PeekCommittedBounded respects item limit.
	bounded := ls.PeekCommittedBounded(10, 1, 0)
	require.Len(t, bounded, 1)
	require.Equal(t, uint64(1), bounded[0].LSN)

	// RetryHead keeps head entry intact without popping it.
	retryRes := ls.RetryHead(errListTestTransient, true, 2)
	require.Equal(t, uint64(0), retryRes.AppliedThrough)
	require.True(t, retryRes.Stalled)
	require.Equal(t, uint64(2), retryRes.NeedPersistedCommit)
	require.ErrorIs(t, retryRes.Err, errListTestTransient)
	require.Equal(t, 3, ls.Len())
	require.Len(t, ls.PeekCommitted(2), 2)

	// CompleteThrough(1) pops LSN 1, reduces bytes, stores outcome for id1 only,
	// and ignores any outcome for unapplied id2.
	ls.CompleteThrough(1, []ListOutcome{
		{ID: id1, Value: "created:v1", Err: nil},
		{ID: id2, Value: "should-be-ignored", Err: errListTestDetReject},
	})
	require.Equal(t, uint64(1), ls.AppliedLSN())
	require.Equal(t, 2, ls.Len())
	require.Equal(t, int64(len(p2)+len(p3)), ls.Bytes())

	delivered, err := ls.OutcomeFor(id1)
	require.True(t, delivered)
	require.NoError(t, err)
	val, err, ok := ls.OutcomeValueFor(id1)
	require.True(t, ok)
	require.NoError(t, err)
	require.Equal(t, "created:v1", val)

	// OutcomeFor does not consume; TakeOutcome consumes and removes.
	val, err, ok = ls.TakeOutcome(id1)
	require.True(t, ok)
	require.NoError(t, err)
	require.Equal(t, "created:v1", val)
	require.Equal(t, 0, ls.OutcomeCount())

	// id2 was not applied yet so its outcome must NOT be delivered.
	delivered, _ = ls.OutcomeFor(id2)
	require.False(t, delivered)

	// CompleteThrough(2) pops LSN 2 and delivers its deterministic error.
	ls.CompleteThrough(2, []ListOutcome{
		{ID: id2, Value: "rejected", Err: errListTestDetReject},
	})
	require.Equal(t, uint64(2), ls.AppliedLSN())
	require.Equal(t, 1, ls.Len())
	require.Equal(t, int64(len(p3)), ls.Bytes())

	delivered, err = ls.OutcomeFor(id2)
	require.True(t, delivered)
	require.ErrorIs(t, err, errListTestDetReject)
	val, err, ok = ls.TakeOutcome(id2)
	require.True(t, ok)
	require.ErrorIs(t, err, errListTestDetReject)
	require.Equal(t, "rejected", val)
}

func TestListStaging_AdmitBudgetsAndMixedControlBatches(t *testing.T) {
	t.Parallel()

	p10 := make([]byte, 10)
	copy(p10, "0123456789")

	ls := NewListStaging(ListStagingConfig{
		MaxBytes:      25,
		MaxItems:      2,
		PressureBytes: 18,
		Validate: func(p []byte) error {
			if len(p) == 0 || p[0] == '!' {
				return errListTestMalformed
			}
			return nil
		},
	})

	// Malformed engine record fails Admit with error (not budget false).
	ok, err := ls.Admit([]AdmitItem{{Kind: AdmitEngineRecord, LSN: 1, Payload: []byte("!bad")}})
	require.False(t, ok)
	require.ErrorIs(t, err, errListTestMalformed)

	// Malformed term barrier fails Admit with error.
	ok, err = ls.Admit([]AdmitItem{{Kind: AdmitTermBarrier, LSN: 1, Payload: []byte("corrupt")}})
	require.False(t, ok)
	require.Error(t, err)

	// Stage 2 records (20 bytes, 2 items) -> hits item cap and byte pressure.
	require.NoError(t, ls.Add(1, p10))
	require.NoError(t, ls.Add(2, p10))
	require.True(t, ls.HasPressure())

	// Adding a 3rd record exceeds both MaxBytes (30 > 25) and MaxItems (3 > 2) -> (false, nil).
	ok, err = ls.Admit([]AdmitItem{{Kind: AdmitEngineRecord, LSN: 3, Payload: p10}})
	require.NoError(t, err)
	require.False(t, ok)

	// Mixed batch: Truncate(1) frees uncommitted LSN 2 (10 bytes, 1 item) so a new LSN 2 fits!
	ok, err = ls.Admit([]AdmitItem{
		{Kind: AdmitShardTruncate, LSN: 1, AnchorLSN: 1},
		{Kind: AdmitEngineRecord, LSN: 2, Payload: p10},
	})
	require.NoError(t, err)
	require.True(t, ok)

	// Mixed batch: Reset(0) drops all prior cost so two fresh 10-byte records fit.
	ok, err = ls.Admit([]AdmitItem{
		{Kind: AdmitShardReset, LSN: 0, AnchorLSN: 0},
		{Kind: AdmitEngineRecord, LSN: 1, Payload: p10},
		{Kind: AdmitEngineRecord, LSN: 2, Payload: p10},
	})
	require.NoError(t, err)
	require.True(t, ok)

	// Mixed batch where a record BEFORE a mid-batch reset overflows budget must still be rejected.
	ok, err = ls.Admit([]AdmitItem{
		{Kind: AdmitEngineRecord, LSN: 3, Payload: p10},
		{Kind: AdmitShardReset, LSN: 0, AnchorLSN: 0},
	})
	require.NoError(t, err)
	require.False(t, ok)

	// If LSN 1 and 2 are committed, Truncate(0) is clamped at committed floor in AdmitShardTruncate,
	// so LSN 3 still cannot be admitted; whereas AdmitShardReset(0) clears all cost.
	ls.AdvanceCommit(2)
	ok, err = ls.Admit([]AdmitItem{
		{Kind: AdmitShardTruncate, LSN: 1, AnchorLSN: 1},
		{Kind: AdmitEngineRecord, LSN: 3, Payload: p10},
	})
	require.NoError(t, err)
	require.False(t, ok)

	// Term barrier alone consumes no budget even when full.
	ok, err = ls.Admit([]AdmitItem{{Kind: AdmitTermBarrier, LSN: 3}})
	require.NoError(t, err)
	require.True(t, ok)

	// Already-applied duplicate LSN (<= appliedLSN) must NOT charge byte/item
	// budget even when staging is at full capacity (matching appendEntry).
	ls.CompleteThrough(1, nil)
	require.NoError(t, ls.Add(3, p10)) // staging now full: LSN 2 + LSN 3 (2 items, 20 bytes)
	ok, err = ls.Admit([]AdmitItem{{Kind: AdmitEngineRecord, LSN: 1, Payload: p10}})
	require.NoError(t, err)
	require.True(t, ok, "duplicate already-applied LSN must not consume staging budget")
}

func TestListStaging_TruncateProtectsCommittedAndApplied(t *testing.T) {
	t.Parallel()

	p := []byte("payload-12")
	var truncNotified []uint64
	ls := NewListStaging(ListStagingConfig{
		OnTruncate: func(afterLSN uint64) {
			truncNotified = append(truncNotified, afterLSN)
		},
	})

	id1 := RecordID{Term: 1, LSN: 1, StageGen: 0}
	id2 := RecordID{Term: 1, LSN: 2, StageGen: 0}
	id3 := RecordID{Term: 1, LSN: 3, StageGen: 0}
	require.NoError(t, ls.AddStaged(id1, p))
	require.NoError(t, ls.AddStaged(id2, p))
	require.NoError(t, ls.AddStaged(id3, p))

	ls.AdvanceCommit(2) // volatile commit at 2 (unapplied, unpersisted)
	ls.CompleteThrough(1, []ListOutcome{{ID: id1, Value: "v1"}})

	// Truncate(1) MUST drop volatile committed-but-unapplied/unpersisted LSN 2
	// AND uncommitted LSN 3, clamp committedLSN and lastLSN to 1, notify
	// OnTruncate(1), and allow a replacement LSN 2 to be added cleanly!
	ls.Truncate(1)
	require.Equal(t, uint64(1), ls.AppliedLSN())
	require.Equal(t, uint64(1), ls.CommittedLSN(), "Truncate must clamp volatile committedLSN to effective")
	require.Equal(t, uint64(1), ls.LastLSN())
	require.Equal(t, 0, ls.Len(), "volatile committed LSN 2 and uncommitted LSN 3 must be dropped")
	require.Equal(t, int64(0), ls.Bytes())
	require.Equal(t, []uint64{1}, truncNotified)

	// Subsequent Add(2, ...) must succeed cleanly without ErrNonMonotonicLSN.
	id2b := RecordID{Term: 2, LSN: 2, StageGen: 1}
	id3b := RecordID{Term: 2, LSN: 3, StageGen: 1}
	require.NoError(t, ls.AddStaged(id2b, p))
	require.NoError(t, ls.AddStaged(id3b, p))

	// When LSN 2 IS persisted (MinNonTruncatableLSN == 2), Truncate(1) MUST
	// clamp to 2, keep persisted LSN 2, and drop only uncommitted LSN 3.
	ls.AdvanceCommit(2)
	ls.SetPersistedCommitLSN(2)
	ls.Truncate(1)
	require.Equal(t, uint64(1), ls.AppliedLSN())
	require.Equal(t, uint64(2), ls.CommittedLSN())
	require.Equal(t, uint64(2), ls.PersistedCommitLSN())
	require.Equal(t, uint64(2), ls.LastLSN())
	require.Equal(t, 1, ls.Len(), "persisted LSN 2 must remain staged, uncommitted LSN 3 dropped")
	require.Equal(t, int64(len(p)), ls.Bytes())
	require.Equal(t, []uint64{1, 2}, truncNotified)

	// Outcome for applied LSN 1 is preserved.
	val, err, ok := ls.OutcomeValueFor(id1)
	require.True(t, ok)
	require.NoError(t, err)
	require.Equal(t, "v1", val)

	// Reset(10) clears everything and sets all watermarks to 10.
	var resetNotified uint64
	ls.onReset = func(base uint64) { resetNotified = base }
	ls.Reset(10)
	require.Equal(t, uint64(10), resetNotified)
	require.Equal(t, 0, ls.Len())
	require.Equal(t, int64(0), ls.Bytes())
	require.Equal(t, uint64(10), ls.AppliedLSN())
	require.Equal(t, uint64(10), ls.CommittedLSN())
	require.Equal(t, uint64(10), ls.PersistedCommitLSN())
	require.Equal(t, uint64(10), ls.LastLSN())
	require.Equal(t, 0, ls.OutcomeCount())
	_, _, ok = ls.OutcomeValueFor(id1)
	require.False(t, ok)

	// Reset(baseLSN < appliedLSN) lowers appliedLSN so subsequent Add(baseLSN+1)
	// is staged rather than silently dropped as already-applied.
	ls.Reset(3)
	require.Equal(t, uint64(3), ls.AppliedLSN())
	require.NoError(t, ls.Add(4, p))
	require.Equal(t, 1, ls.Len(), "Add(4) after Reset(3) from applied=10 must stage LSN 4")
}

func TestListStaging_RecordIDStrictMatchAcrossTruncateReuse(t *testing.T) {
	t.Parallel()

	p1 := []byte("first-write")
	p2 := []byte("replacement")

	ls := NewListStaging(ListStagingConfig{})

	oldID := RecordID{Term: 1, LSN: 1, StageGen: 0}
	require.NoError(t, ls.AddStaged(oldID, p1))

	// Truncate drops uncommitted LSN 1 (StageGen=0) before commit.
	ls.Truncate(0)
	require.Equal(t, 0, ls.Len())
	require.Equal(t, int64(0), ls.Bytes())

	// Reuse LSN 1 with higher StageGen (and also verify different Term).
	newID := RecordID{Term: 1, LSN: 1, StageGen: 1}
	require.NoError(t, ls.AddStaged(newID, p2))
	ls.AdvanceCommit(1)
	ls.CompleteThrough(1, []ListOutcome{{ID: newID, Value: "new-result", Err: nil}})

	// Old RecordID MUST NOT observe the replacement record's outcome!
	delivered, err := ls.OutcomeFor(oldID)
	require.False(t, delivered, "old RecordID must never receive replacement record's outcome")
	require.NoError(t, err)
	_, _, ok := ls.OutcomeValueFor(oldID)
	require.False(t, ok)

	// Different Term with same LSN and StageGen must also NOT match.
	otherTermID := RecordID{Term: 2, LSN: 1, StageGen: 1}
	delivered, _ = ls.OutcomeFor(otherTermID)
	require.False(t, delivered)

	// Exact newID MUST receive its outcome.
	delivered, err = ls.OutcomeFor(newID)
	require.True(t, delivered)
	require.NoError(t, err)
	val, err, ok := ls.TakeOutcome(newID)
	require.True(t, ok)
	require.NoError(t, err)
	require.Equal(t, "new-result", val)
}

func TestListStaging_ApplyPartialHeadAndRetrySemantics(t *testing.T) {
	t.Parallel()

	var (
		callCount int
		applied   []uint64
	)
	ls := NewListStaging(ListStagingConfig{
		ApplyBatch: func(entries []ListEntry) ListApplyResult {
			callCount++
			switch callCount {
			case 1:
				// Fail head entry transiently: must NOT pop LSN 1.
				return ListApplyResult{
					AppliedThrough: 0,
					Stalled:        true,
					Err:            errListTestTransient,
				}
			case 2:
				// Partial apply on head LSN 1: pins MinNonTruncatableLSN=1, does NOT advance AppliedLSN.
				return ListApplyResult{
					AppliedThrough: 0,
					Partial:        true,
					PartialLSN:     entries[0].LSN,
				}
			case 3:
				// Complete LSN 1, then stall on LSN 2 in the same batch.
				applied = append(applied, entries[0].LSN)
				return ListApplyResult{
					AppliedThrough: entries[0].LSN,
					Outcomes:       []ListOutcome{{ID: entries[0].ID, Value: "ok-1"}},
					Stalled:        true,
					Err:            errListTestTransient,
				}
			default:
				// Complete remaining head LSN 2.
				for _, e := range entries {
					applied = append(applied, e.LSN)
				}
				return ListApplyResult{
					AppliedThrough: entries[len(entries)-1].LSN,
					Outcomes:       []ListOutcome{{ID: entries[0].ID, Value: "ok-2"}},
				}
			}
		},
	})

	id1 := RecordID{Term: 1, LSN: 1, StageGen: 0}
	id2 := RecordID{Term: 1, LSN: 2, StageGen: 0}
	require.NoError(t, ls.AddStaged(id1, []byte("a")))
	require.NoError(t, ls.AddStaged(id2, []byte("b")))
	ls.AdvanceCommit(2)

	// Pass 1: transient failure on head -> nothing popped.
	r1 := ls.Apply(2)
	require.Equal(t, uint64(0), r1.AppliedThrough)
	require.True(t, r1.Stalled)
	require.ErrorIs(t, r1.Err, errListTestTransient)
	require.Equal(t, 2, ls.Len())

	// Pass 2: partial apply on LSN 1 -> head stays, MinNonTruncatableLSN == 1.
	r2 := ls.Apply(2)
	require.Equal(t, uint64(0), r2.AppliedThrough)
	require.True(t, r2.Partial)
	require.Equal(t, uint64(1), ls.MinNonTruncatableLSN())
	require.Equal(t, 2, ls.Len())

	// Pass 3: LSN 1 completes, LSN 2 stalls -> LSN 1 popped with outcome, LSN 2 remains head.
	r3 := ls.Apply(2)
	require.Equal(t, uint64(1), r3.AppliedThrough)
	require.True(t, r3.Stalled)
	require.ErrorIs(t, r3.Err, errListTestTransient)
	require.Equal(t, 1, ls.Len())
	val1, err, ok := ls.TakeOutcome(id1)
	require.True(t, ok)
	require.NoError(t, err)
	require.Equal(t, "ok-1", val1)

	// Pass 4: LSN 2 retries and completes.
	r4 := ls.Apply(2)
	require.Equal(t, uint64(2), r4.AppliedThrough)
	require.NoError(t, r4.Err)
	require.False(t, r4.Stalled)
	require.Equal(t, 0, ls.Len())
	require.Equal(t, int64(0), ls.Bytes())
	require.Equal(t, []uint64{1, 2}, applied)
	val2, err, ok := ls.TakeOutcome(id2)
	require.True(t, ok)
	require.NoError(t, err)
	require.Equal(t, "ok-2", val2)

	// Trailing RecTermBarrier advances appliedLSN via ApplyMarker.
	var markerTo uint64
	ls.applyMarker = func(upTo uint64) error {
		markerTo = upTo
		return nil
	}
	ls.SetLastLSN(3)
	ls.AdvanceCommit(3)
	r5 := ls.Apply(3)
	require.Equal(t, uint64(3), r5.AppliedThrough)
	require.Equal(t, uint64(3), markerTo)
}

func TestListStaging_NoUnboundedOutcomeGrowth(t *testing.T) {
	t.Parallel()

	ls := NewListStaging(ListStagingConfig{
		MaxOutcomes: 64,
		ApplyBatch: func(entries []ListEntry) ListApplyResult {
			outs := make([]ListOutcome, 0, len(entries))
			for _, e := range entries {
				if e.ID.Valid() {
					outs = append(outs, ListOutcome{ID: e.ID, Value: e.LSN})
				}
			}
			return ListApplyResult{
				AppliedThrough: entries[len(entries)-1].LSN,
				Outcomes:       outs,
			}
		},
	})

	// 1. 10,000 follower records via Add(lsn, payload) must produce ZERO stored outcomes.
	payload := []byte("follower-rec")
	for lsn := uint64(1); lsn <= 10_000; lsn++ {
		require.NoError(t, ls.Add(lsn, payload))
		ls.AdvanceCommit(lsn)
		res := ls.Apply(lsn)
		require.NoError(t, res.Err)
		require.Equal(t, lsn, res.AppliedThrough)
	}
	require.Equal(t, 0, ls.OutcomeCount(), "follower records must never populate outcome map")
	require.Equal(t, 0, ls.Len())
	require.Equal(t, int64(0), ls.Bytes())

	// 2. 1,000 abandoned primary records (caller never calls TakeOutcome) must stay bounded by MaxOutcomes.
	for i := uint64(1); i <= 1000; i++ {
		lsn := 10_000 + i
		id := RecordID{Term: 1, LSN: lsn, StageGen: 0}
		require.NoError(t, ls.AddStaged(id, payload))
		ls.AdvanceCommit(lsn)
		res := ls.Apply(lsn)
		require.NoError(t, res.Err)
	}
	require.LessOrEqual(t, ls.OutcomeCount(), 64, "abandoned primary outcomes must be bounded by MaxOutcomes")

	// Most recent outcome is still present, oldest was evicted.
	_, _, latestOK := ls.OutcomeValueFor(RecordID{Term: 1, LSN: 11_000, StageGen: 0})
	require.True(t, latestOK)
	_, _, oldestOK := ls.OutcomeValueFor(RecordID{Term: 1, LSN: 10_001, StageGen: 0})
	require.False(t, oldestOK)
}

func TestListStaging_ConcurrentAccess(t *testing.T) {
	t.Parallel()

	var appliedCount atomic.Int64
	ls := NewListStaging(ListStagingConfig{
		MaxBytes:    1 << 20,
		MaxItems:    10000,
		MaxOutcomes: 2048,
		ApplyBatch: func(entries []ListEntry) ListApplyResult {
			outs := make([]ListOutcome, 0, len(entries))
			for _, e := range entries {
				appliedCount.Add(1)
				if e.ID.Valid() {
					outs = append(outs, ListOutcome{ID: e.ID, Value: e.LSN})
				}
			}
			return ListApplyResult{
				AppliedThrough: entries[len(entries)-1].LSN,
				Outcomes:       outs,
			}
		},
	})

	const total = 500
	var wg sync.WaitGroup

	// Applier goroutine.
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				if c := ls.CommittedLSN(); c > ls.AppliedLSN() {
					ls.Apply(c)
				}
			}
		}
	}()

	// Concurrent observer goroutine exercising Bytes/HasPressure/Len/OutcomeFor.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_ = ls.Bytes()
				_ = ls.Len()
				_ = ls.HasPressure()
				_, _ = ls.OutcomeFor(RecordID{Term: 1, LSN: 1, StageGen: 0})
			}
		}
	}()

	// Producer staging in LSN order and advancing commit.
	ids := make([]RecordID, 0, total)
	for lsn := uint64(1); lsn <= total; lsn++ {
		id := RecordID{Term: 1, LSN: lsn, StageGen: 0}
		ids = append(ids, id)
		require.NoError(t, ls.AddStaged(id, []byte("concurrent-item")))
		ls.AdvanceCommit(lsn)
	}

	require.Eventually(t, func() bool {
		return ls.AppliedLSN() == total
	}, 5*time.Second, time.Millisecond)

	close(stop)
	wg.Wait()

	require.Equal(t, int64(total), appliedCount.Load())
	require.Equal(t, 0, ls.Len())
	require.Equal(t, int64(0), ls.Bytes())
	for _, id := range ids {
		val, err, ok := ls.TakeOutcome(id)
		require.True(t, ok, "missing outcome for %s", id)
		require.NoError(t, err)
		require.Equal(t, id.LSN, val)
	}
	require.Equal(t, 0, ls.OutcomeCount())
}

// listTestEngine wires ListStaging into a real shard.Runtime with VisibilityApplied.
type listTestEngine struct {
	orderMu sync.Mutex
	mu      sync.Mutex
	data    map[string]string
	staging *ListStaging

	failNextApply atomic.Int32
}

func newListTestEngine(maxBytes int64, maxItems int) *listTestEngine {
	eng := &listTestEngine{
		data: make(map[string]string),
	}
	eng.staging = NewListStaging(ListStagingConfig{
		MaxBytes: maxBytes,
		MaxItems: maxItems,
		Validate: func(p []byte) error {
			_, err := decodeListTestOp(p)
			return err
		},
		ApplyBatch: eng.applyBatch,
	})
	return eng
}

func (e *listTestEngine) applyBatch(entries []ListEntry) ListApplyResult {
	if e.failNextApply.Add(-1) >= 0 {
		return ListApplyResult{
			AppliedThrough: e.staging.AppliedLSN(),
			Stalled:        true,
			Err:            errListTestTransient,
		}
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	outs := make([]ListOutcome, 0, len(entries))
	var lastLSN uint64
	for _, ent := range entries {
		op, err := decodeListTestOp(ent.Payload)
		if err != nil {
			return ListApplyResult{AppliedThrough: lastLSN, Outcomes: outs, Err: err}
		}
		if op.Reject {
			if ent.ID.Valid() {
				outs = append(outs, ListOutcome{ID: ent.ID, Value: "rejected:" + op.Key, Err: errListTestDetReject})
			}
			lastLSN = ent.LSN
			continue
		}
		e.data[op.Key] = op.Val
		if ent.ID.Valid() {
			outs = append(outs, ListOutcome{ID: ent.ID, Value: "applied:" + op.Key + "=" + op.Val, Err: nil})
		}
		lastLSN = ent.LSN
	}
	return ListApplyResult{
		AppliedThrough: lastLSN,
		Outcomes:       outs,
	}
}

func (e *listTestEngine) Write(ctx context.Context, rt *Runtime, op listTestOp) (string, Staged, error) {
	raw := encodeListTestOp(op)

	e.orderMu.Lock()
	st, err := rt.Stage(raw)
	if err != nil {
		e.orderMu.Unlock()
		return "", Staged{}, err
	}
	if err := e.staging.AddStaged(st.ID, raw); err != nil {
		e.orderMu.Unlock()
		return "", st, err
	}
	e.orderMu.Unlock()

	defer e.staging.ReleaseOutcome(st.ID)

	finishErr := rt.Finish(ctx, st)
	val, _, ok := e.staging.TakeOutcome(st.ID)
	if finishErr != nil {
		if ok {
			if s, _ := val.(string); s != "" {
				return s, st, finishErr
			}
		}
		return "", st, finishErr
	}
	s, _ := val.(string)
	return s, st, nil
}

func (e *listTestEngine) StageOnly(rt *Runtime, op listTestOp) (Staged, error) {
	raw := encodeListTestOp(op)
	e.orderMu.Lock()
	defer e.orderMu.Unlock()

	st, err := rt.Stage(raw)
	if err != nil {
		return Staged{}, err
	}
	if err := e.staging.AddStaged(st.ID, raw); err != nil {
		return st, err
	}
	return st, nil
}

func (e *listTestEngine) Get(key string) (string, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	v, ok := e.data[key]
	return v, ok
}

func (e *listTestEngine) Staging() Staging                                    { return e.staging }
func (e *listTestEngine) SpillForHeadroom(context.Context, uint64) error      { return nil }
func (e *listTestEngine) Recover(context.Context) (uint64, error)             { return 0, nil }
func (e *listTestEngine) Close() error                                        { return nil }
func (e *listTestEngine) Checkpoint(context.Context, uint64, func(uint64) (uint64, error)) CheckpointResult {
	return CheckpointResult{CoveredLSN: e.staging.AppliedLSN()}
}
func (e *listTestEngine) WipeLocal() error {
	e.mu.Lock()
	clear(e.data)
	e.mu.Unlock()
	e.staging.Reset(0)
	return nil
}
func (e *listTestEngine) ClassifyError(err error) (ErrorClass, bool) {
	switch {
	case errors.Is(err, errListTestTransient):
		return ClassTransient, true
	case errors.Is(err, errListTestMalformed), errors.Is(err, errListTestDetReject):
		return ClassCallerValidation, true
	default:
		return ClassNone, false
	}
}

var _ Engine = (*listTestEngine)(nil)

func openListTestRuntime(
	t *testing.T,
	shardID uint32,
	eng *listTestEngine,
	customize func(*RuntimeConfig),
) (*Runtime, *wal.WAL) {
	t.Helper()
	fs := sim.NewSimFS(sim.NewRand(uint64(shardID) + 1))
	w, err := wal.Open(fs, wal.WithPerShardLSN(true))
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })

	cfg := RuntimeConfig{
		ShardID:           shardID,
		RecordType:        wal.RecUpdateMeta,
		VisibilityMode:    VisibilityApplied,
		Engine:            eng,
		WAL:               w,
		Term:              1,
		ApplierMinBackoff: time.Millisecond,
		ApplierMaxBackoff: 5 * time.Millisecond,
	}
	if customize != nil {
		customize(&cfg)
	}
	rt, err := OpenRuntime(context.Background(), cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })
	return rt, w
}

func TestListStaging_RuntimeIntegration_PrimaryConcurrentAndFollower(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	priEng := newListTestEngine(1<<20, 1000)
	priRT, _ := openListTestRuntime(t, 501, priEng, nil)

	folEng := newListTestEngine(1<<20, 1000)
	folRT, _ := openListTestRuntime(t, 501, folEng, func(c *RuntimeConfig) {
		c.CommitTracking = true
		c.StartFenced = true
	})
	require.NoError(t, folRT.UnfenceFollower(1))

	// Capture every staged record from primary to ship to follower.
	var (
		repMu sync.Mutex
		recs  []wal.Record
	)
	priRT.SetReplicationHook(funcReplicationHook(func(_ context.Context, rec wal.Record) error {
		repMu.Lock()
		recs = append(recs, rec)
		repMu.Unlock()
		return nil
	}))

	// 1. Concurrent primary writers (including a deterministic rejection).
	const writers = 16
	var wg sync.WaitGroup
	for i := range writers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			key := fmt.Sprintf("k-%02d", idx)
			val := fmt.Sprintf("v-%02d", idx)
			reject := idx%5 == 0
			out, _, err := priEng.Write(ctx, priRT, listTestOp{Key: key, Val: val, Reject: reject})
			if reject {
				require.ErrorIs(t, err, errListTestDetReject)
				require.Equal(t, "rejected:"+key, out)
			} else {
				require.NoError(t, err)
				require.Equal(t, "applied:"+key+"="+val, out)
			}
		}(i)
	}
	wg.Wait()

	require.Equal(t, uint64(writers), priRT.AppliedLSN())
	require.Equal(t, 0, priEng.staging.OutcomeCount(), "TakeOutcome must leave outcome map empty")
	require.Equal(t, 0, priEng.staging.Len())
	require.Equal(t, int64(0), priEng.staging.Bytes())

	// 2. Replicate in LSN order to follower and verify exact state convergence.
	repMu.Lock()
	byLSN := make([]wal.Record, writers)
	for _, r := range recs {
		byLSN[r.LSN-1] = r
	}
	repMu.Unlock()

	require.NoError(t, folRT.AppendReplicated(byLSN))
	folRT.AdvanceCommit(uint64(writers))
	require.NoError(t, folRT.DrainApply(ctx))
	require.Equal(t, uint64(writers), folRT.AppliedLSN())
	require.Equal(t, 0, folEng.staging.OutcomeCount(), "follower must never retain outcomes")

	for i := range writers {
		key := fmt.Sprintf("k-%02d", i)
		pv, pok := priEng.Get(key)
		fv, fok := folEng.Get(key)
		require.Equal(t, pok, fok, "key %s presence mismatch", key)
		require.Equal(t, pv, fv, "key %s value mismatch", key)
	}
}

func TestListStaging_RuntimeIntegration_TruncateReuseAndRetryHead(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	eng := newListTestEngine(1<<20, 100)
	rt, w := openListTestRuntime(t, 502, eng, func(c *RuntimeConfig) {
		c.CommitTracking = true
	})

	// Stage LSN 1 (Term=1, StageGen=0) without committing.
	oldSt, err := eng.StageOnly(rt, listTestOp{Key: "reuse", Val: "old"})
	require.NoError(t, err)
	require.NoError(t, w.WaitDurable(oldSt.Append))
	require.Equal(t, uint64(1), oldSt.ID.LSN)
	require.Equal(t, uint64(0), oldSt.ID.StageGen)

	// Fence and truncate back to LSN 0 -> bumps StageGen, drops old staged record.
	_, _, _, err = rt.Fence()
	require.NoError(t, err)
	require.NoError(t, rt.Truncate(1, 0, 0))
	require.Equal(t, 0, eng.staging.Len())
	require.Equal(t, int64(0), eng.staging.Bytes())

	// Unfence and stage replacement at the SAME LSN 1 with higher StageGen!
	require.NoError(t, rt.Unfence(1))
	newSt, err := eng.StageOnly(rt, listTestOp{Key: "reuse", Val: "new"})
	require.NoError(t, err)
	require.NoError(t, w.WaitDurable(newSt.Append))
	require.Equal(t, uint64(1), newSt.ID.LSN)
	require.Greater(t, newSt.ID.StageGen, oldSt.ID.StageGen)

	// Inject a transient apply failure on the first Apply attempt so RetryHead is exercised
	// inside real shard.Runtime before the retry succeeds!
	eng.failNextApply.Store(1)

	rt.AdvanceCommit(1)
	require.NoError(t, rt.DrainApply(ctx))
	require.Equal(t, uint64(1), rt.AppliedLSN())

	// Replacement value applied cleanly after transient head retry.
	v, ok := eng.Get("reuse")
	require.True(t, ok)
	require.Equal(t, "new", v)

	// Old Finish MUST NOT receive the replacement record's outcome!
	oldErr := rt.Finish(ctx, oldSt)
	require.ErrorIs(t, oldErr, ErrMutationOutcomeUnknown)

	// New Finish MUST succeed and deliver the replacement outcome.
	require.NoError(t, rt.Finish(ctx, newSt))
	outVal, outErr, ok := eng.staging.TakeOutcome(newSt.ID)
	require.True(t, ok)
	require.NoError(t, outErr)
	require.Equal(t, "applied:reuse=new", outVal)
}

func TestListStaging_RuntimeIntegration_FollowerBudgetAnd10kApplies(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	p := encodeListTestOp(listTestOp{Key: "k", Val: "1234567890"})
	// Budget fits exactly 2 records.
	folEng := newListTestEngine(int64(len(p)*2), 2)
	folRT, _ := openListTestRuntime(t, 503, folEng, func(c *RuntimeConfig) {
		c.CommitTracking = true
		c.StartFenced = true
		c.DisableBackgroundApplier = true
	})
	require.NoError(t, folRT.UnfenceFollower(1))

	var hash uint64
	makeRec := func(lsn uint64, payload []byte) wal.Record {
		hash = wal.NextPrefixHash(hash, 1, lsn, wal.RecUpdateMeta, payload)
		return wal.Record{
			Type:       wal.RecUpdateMeta,
			ShardID:    503,
			Term:       1,
			LSN:        lsn,
			PrefixHash: hash,
			Payload:    payload,
		}
	}

	// Admit 2 records -> fills budget.
	rec1 := makeRec(1, p)
	hashAt1 := hash
	rec2 := makeRec(2, p)
	require.NoError(t, folRT.AppendReplicated([]wal.Record{rec1, rec2}))
	require.Equal(t, uint64(2), folRT.DurableLSN())

	// 3rd record exceeds budget -> OverloadError(OverloadOverlayBudget), WAL untouched!
	rec3 := makeRec(3, p)
	err := folRT.AppendReplicated([]wal.Record{rec3})
	oe, isOverload := IsOverload(err)
	require.True(t, isOverload, "expected OverloadError, got %v", err)
	require.Equal(t, OverloadOverlayBudget, oe.Reason)
	require.Equal(t, uint64(2), folRT.DurableLSN(), "rejected batch must not mutate WAL")

	// Mixed batch: RecShardTruncate(1) + replacement LSN 2 fits within the 2-record budget!
	hash = hashAt1
	truncRec := wal.Record{
		Type:       wal.RecShardTruncate,
		ShardID:    503,
		Term:       1,
		LSN:        1,
		PrefixHash: hashAt1,
	}
	repl2 := makeRec(2, p)
	require.NoError(t, folRT.AppendReplicated([]wal.Record{truncRec, repl2}))
	require.Equal(t, 2, folEng.staging.Len())

	// Commit and apply to free budget, then stream 10,000 follower records verifying 0 outcomes retained.
	folRT.AdvanceCommit(2)
	require.NoError(t, folRT.DrainApply(ctx))
	require.Equal(t, 0, folEng.staging.Len())
	require.Equal(t, int64(0), folEng.staging.Bytes())

	// Reopen with larger budget for fast batched 10,000-record follower soak.
	soakEng := newListTestEngine(1<<20, 2000)
	soakRT, _ := openListTestRuntime(t, 504, soakEng, func(c *RuntimeConfig) {
		c.CommitTracking = true
		c.StartFenced = true
		c.DisableBackgroundApplier = true
	})
	require.NoError(t, soakRT.UnfenceFollower(1))

	const batchSize = 200
	var soakHash uint64
	for base := uint64(1); base <= 10_000; base += batchSize {
		batch := make([]wal.Record, batchSize)
		for i := range batchSize {
			lsn := base + uint64(i)
			soakHash = wal.NextPrefixHash(soakHash, 1, lsn, wal.RecUpdateMeta, p)
			batch[i] = wal.Record{
				Type:       wal.RecUpdateMeta,
				ShardID:    504,
				Term:       1,
				LSN:        lsn,
				PrefixHash: soakHash,
				Payload:    p,
			}
		}
		require.NoError(t, soakRT.AppendReplicated(batch))
		tip := base + batchSize - 1
		soakRT.AdvanceCommit(tip)
		require.NoError(t, soakRT.DrainApply(ctx))
	}
	require.Equal(t, uint64(10_000), soakRT.AppliedLSN())
	require.Equal(t, 0, soakEng.staging.OutcomeCount(), "10k follower applies must retain 0 outcomes")
	require.Equal(t, 0, soakEng.staging.Len())
	require.Equal(t, int64(0), soakEng.staging.Bytes())
}

func TestListStaging_RuntimeIntegration_RollbackVolatileCommitAndRecShardReset(t *testing.T) {
	ctx := context.Background()

	eng := newListTestEngine(1<<20, 100)
	var truncatedTo []uint64
	eng.staging.onTruncate = func(after uint64) {
		truncatedTo = append(truncatedTo, after)
	}
	rt, _ := openListTestRuntime(t, 505, eng, func(c *RuntimeConfig) {
		c.CommitTracking = true
		c.StartFenced = true
		c.DisableBackgroundApplier = true
	})
	require.NoError(t, rt.UnfenceFollower(1))

	p1 := encodeListTestOp(listTestOp{Key: "k1", Val: "v1"})
	p2 := encodeListTestOp(listTestOp{Key: "k2", Val: "v2"})
	p2New := encodeListTestOp(listTestOp{Key: "k2", Val: "v2-new"})

	h1 := wal.NextPrefixHash(0, 1, 1, wal.RecUpdateMeta, p1)
	h2 := wal.NextPrefixHash(h1, 1, 2, wal.RecUpdateMeta, p2)
	require.NoError(t, rt.AppendReplicated([]wal.Record{
		{Type: wal.RecUpdateMeta, ShardID: 505, Term: 1, LSN: 1, PrefixHash: h1, Payload: p1},
		{Type: wal.RecUpdateMeta, ShardID: 505, Term: 1, LSN: 2, PrefixHash: h2, Payload: p2},
	}))

	// Apply LSN 1, then advance volatile commit to LSN 2 (unapplied, unpersisted).
	rt.AdvanceCommit(1)
	require.NoError(t, rt.DrainApply(ctx))
	require.Equal(t, uint64(1), rt.AppliedLSN())
	rt.AdvanceCommit(2)
	require.Equal(t, uint64(2), rt.CommittedLSN())
	require.Equal(t, uint64(2), eng.staging.CommittedLSN())

	// RollbackOverlayOrCatchup(1) must drop volatile LSN 2, notify OnTruncate(1),
	// clamp ListStaging.CommittedLSN to 1, and allow adding a new LSN 2!
	require.NoError(t, rt.RollbackOverlayOrCatchup(1))
	require.Equal(t, uint64(1), rt.CommittedLSN())
	require.Equal(t, uint64(1), eng.staging.CommittedLSN())
	require.Equal(t, uint64(1), eng.staging.LastLSN())
	require.Equal(t, 0, eng.staging.Len())
	require.Equal(t, []uint64{1}, truncatedTo)

	require.NoError(t, eng.staging.Add(2, p2New))
	require.Equal(t, 1, eng.staging.Len())

	// RecShardReset to a lower LSN (< appliedLSN) must reset ListStaging so a
	// subsequent Add(resetLSN+1) is staged and applied instead of dropped.
	rt.AdvanceCommit(2)
	require.NoError(t, rt.DrainApply(ctx))
	require.Equal(t, uint64(2), rt.AppliedLSN())

	resetHash := wal.NextPrefixHash(0, 2, 1, wal.RecShardReset, nil)
	require.NoError(t, rt.AppendShardReset(2, 1, resetHash))
	require.Equal(t, uint64(1), rt.AppliedLSN())
	require.Equal(t, uint64(1), eng.staging.AppliedLSN())

	h2b := wal.NextPrefixHash(resetHash, 2, 2, wal.RecUpdateMeta, p2New)
	require.NoError(t, rt.AppendReplicated([]wal.Record{
		{Type: wal.RecUpdateMeta, ShardID: 505, Term: 2, LSN: 2, PrefixHash: h2b, Payload: p2New},
	}))
	require.Equal(t, 1, eng.staging.Len(), "record at resetLSN+1 must be staged after RecShardReset < prior appliedLSN")
}

type funcReplicationHook func(ctx context.Context, rec wal.Record) error

func (f funcReplicationHook) OnMutation(ctx context.Context, rec wal.Record) error {
	return f(ctx, rec)
}

// TestListStaging5000ConcurrentWaitersNeverDropOutcomes verifies U33:
// 5,000 active live waiters completing in a single batch MUST NEVER have their
// outcomes evicted by MaxOutcomes (even when MaxOutcomes == 64), and releasing
// or taking all outcomes leaves OutcomeCount() == 0 (including early
// ReleaseOutcome called before Apply).
func TestListStaging5000ConcurrentWaitersNeverDropOutcomes(t *testing.T) {
	t.Parallel()

	const totalWaiters = 5000
	ls := NewListStaging(ListStagingConfig{
		MaxOutcomes: 64,
		ApplyBatch: func(entries []ListEntry) ListApplyResult {
			outs := make([]ListOutcome, 0, len(entries))
			for _, e := range entries {
				if e.ID.Valid() {
					outs = append(outs, ListOutcome{ID: e.ID, Value: e.LSN})
				}
			}
			return ListApplyResult{
				AppliedThrough: entries[len(entries)-1].LSN,
				Outcomes:       outs,
			}
		},
	})

	payload := []byte("waiter-rec")
	ids := make([]RecordID, totalWaiters)
	for i := range totalWaiters {
		id := RecordID{Term: 1, LSN: uint64(i + 1), StageGen: 1}
		ids[i] = id
		require.NoError(t, ls.AddStagedWithWaiter(id, payload))
	}

	// Stage one extra waiter that detaches via ReleaseOutcome BEFORE Apply to
	// confirm it never leaks an outcome entry when Apply later runs.
	detachedID := RecordID{Term: 1, LSN: totalWaiters + 1, StageGen: 1}
	require.NoError(t, ls.AddStagedWithWaiter(detachedID, payload))
	ls.ReleaseOutcome(detachedID)

	ls.AdvanceCommit(totalWaiters + 1)
	res := ls.Apply(totalWaiters + 1)
	require.NoError(t, res.Err)
	require.Equal(t, uint64(totalWaiters+1), res.AppliedThrough)
	require.Equal(t, totalWaiters, ls.OutcomeCount(), "all 5000 active waiter outcomes must be retained (detached waiter must not be stored)")

	var wg sync.WaitGroup
	var missing atomic.Int64
	for i := range totalWaiters {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			id := ids[idx]
			val, err, ok := ls.TakeOutcome(id)
			if !ok || err != nil || val != id.LSN {
				missing.Add(1)
			}
		}(i)
	}
	wg.Wait()

	require.Zero(t, missing.Load(), "zero active waiters may lose their outcome")
	require.Equal(t, 0, ls.OutcomeCount(), "OutcomeCount must return to 0 once all 5000 callers take their outcomes")
}

// TestListStagingAddStagedRejectsBehindApplied verifies the U0 defense-in-depth
// guard: AddStaged / AddStagedWithWaiter MUST NEVER silently drop a primary
// record with LSN <= appliedLSN (panicking under -tags invariants and returning
// wal.ErrNonMonotonicLSN otherwise), while Add for replicated/replayed records
// retains idempotent skip semantics.
func TestListStagingAddStagedRejectsBehindApplied(t *testing.T) {
	t.Parallel()

	ls := NewListStaging(ListStagingConfig{
		ApplyBatch: func(entries []ListEntry) ListApplyResult {
			return ListApplyResult{AppliedThrough: entries[len(entries)-1].LSN}
		},
	})
	ls.SetLastLSN(3)
	ls.AdvanceCommit(3)
	res := ls.Apply(3)
	require.NoError(t, res.Err)
	require.Equal(t, uint64(3), ls.AppliedLSN())

	// Replicated/replayed Add at LSN <= appliedLSN skips idempotently.
	require.NoError(t, ls.Add(2, []byte("dup-replay")))

	// Primary AddStaged at LSN <= appliedLSN MUST NOT return nil.
	lateID := RecordID{Term: 1, LSN: 2, StageGen: 1}
	if InvariantsEnabled {
		require.Panics(t, func() {
			_ = ls.AddStagedWithWaiter(lateID, []byte("late-primary"))
		}, "AddStagedWithWaiter with LSN <= appliedLSN must panic under -tags invariants")
	} else {
		err := ls.AddStagedWithWaiter(lateID, []byte("late-primary"))
		require.ErrorIs(t, err, wal.ErrNonMonotonicLSN)
	}
}
