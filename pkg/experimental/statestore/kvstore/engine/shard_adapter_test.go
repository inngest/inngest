package engine

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

type spyApplyCall struct {
	lsn      uint64
	mutCount int
	muts     []Mutation
}

// spyKVEngine wraps MemEngine to observe exact Apply batch sizes, coalescing,
// and injected failure points.
type spyKVEngine struct {
	*MemEngine
	mu        sync.Mutex
	calls     []spyApplyCall
	failAtLSN uint64
	failErr   error
}

func newSpyKVEngine() *spyKVEngine {
	return &spyKVEngine{MemEngine: NewMemEngine()}
}

func (e *spyKVEngine) Apply(muts []Mutation, lsn uint64) error {
	e.mu.Lock()
	failAt := e.failAtLSN
	failErr := e.failErr
	e.mu.Unlock()

	if failAt > 0 && lsn >= failAt && failErr != nil {
		return failErr
	}
	cp := make([]Mutation, len(muts))
	copy(cp, muts)
	if err := e.MemEngine.Apply(muts, lsn); err != nil {
		return err
	}
	e.mu.Lock()
	e.calls = append(e.calls, spyApplyCall{
		lsn:      lsn,
		mutCount: len(cp),
		muts:     cp,
	})
	e.mu.Unlock()
	return nil
}

func (e *spyKVEngine) snapshotCalls() []spyApplyCall {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]spyApplyCall, len(e.calls))
	copy(out, e.calls)
	return out
}

func encodePutPayload(k kvstore.Key, ver uint64, val []byte) []byte {
	return AppendMutation(nil, Mutation{
		Op:  OpPut,
		Key: k,
		Meta: kvstore.Meta{
			Version:  ver,
			ValueLen: uint32(len(val)),
		},
		Value: val,
	})
}

type noopKVLog struct {
	mu      sync.Mutex
	nextLSN uint64
}

func (l *noopKVLog) Stage(payload []byte) (Staged, error) {
	l.mu.Lock()
	l.nextLSN++
	lsn := l.nextLSN
	l.mu.Unlock()
	return Staged{LSN: lsn}, nil
}

func (l *noopKVLog) Finish(context.Context, Staged) error { return nil }

func (l *noopKVLog) WaitCommitted(context.Context, uint64) error { return nil }

func newTestKVStaging(t *testing.T, overlayBytes int64, applyBatchBytes int, maxOverlayBytes int64) (*Table, *spyKVEngine, *noopKVLog, shard.Staging) {
	t.Helper()
	eng := newSpyKVEngine()
	log := &noopKVLog{}
	tbl, err := NewTable(TableOptions{
		Engine:          eng,
		Log:             log,
		Clock:           sys.NewRealClock(),
		OverlayBytes:    overlayBytes,
		ApplyBatchBytes: applyBatchBytes,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	st := NewShardStaging(tbl, eng, maxOverlayBytes)
	return tbl, eng, log, st
}

func TestShardStagingMultiLSNBatchAndCoalescing(t *testing.T) {
	tbl, eng, _, st := newTestKVStaging(t, 1<<20, 4<<20, 1<<20)

	k1 := valueKey(t, 1, "alpha")
	k2 := valueKey(t, 1, "beta")

	// stage exactly 5 LSNs: 3 overwrites on k1 and 2 overwrites on k2.
	payloads := []struct {
		lsn uint64
		key kvstore.Key
		ver uint64
		val []byte
	}{
		{1, k1, 1, []byte("v1")},
		{2, k2, 2, []byte("b1")},
		{3, k1, 3, []byte("v2")},
		{4, k1, 4, []byte("v3-final")},
		{5, k2, 5, []byte("b2-final")},
	}
	for _, p := range payloads {
		if err := st.Add(p.lsn, encodePutPayload(p.key, p.ver, p.val)); err != nil {
			t.Fatalf("Add(lsn=%d): %v", p.lsn, err)
		}
	}
	if st.Bytes() <= 0 {
		t.Fatalf("expected positive Bytes() after Add, got %d", st.Bytes())
	}

	// Before AdvanceCommit, Apply must not apply uncommitted records.
	res := st.Apply(5)
	if res.Err != nil || res.AppliedThrough != 0 {
		t.Fatalf("Apply before AdvanceCommit = %+v, want AppliedThrough=0 Err=nil", res)
	}
	if len(eng.snapshotCalls()) != 0 {
		t.Fatalf("expected 0 Engine.Apply calls before AdvanceCommit, got %d", len(eng.snapshotCalls()))
	}

	// AdvanceCommit makes records readable from overlay without touching engine yet.
	st.AdvanceCommit(5)
	if eng.AppliedLSN() != 0 {
		t.Fatalf("AdvanceCommit must not apply to engine, got AppliedLSN=%d", eng.AppliedLSN())
	}
	meta, val, err := tbl.Get(context.Background(), k1, nil)
	if err != nil {
		t.Fatalf("Get(k1) from committed overlay: %v", err)
	}
	if meta.Version != 4 || !bytes.Equal(val, []byte("v3-final")) {
		t.Fatalf("overlay Get(k1) = (ver=%d val=%q), want (4, v3-final)", meta.Version, val)
	}

	// Single Apply(5) must batch all 5 LSNs into ONE Engine.Apply call and
	// coalesce the 5 writes down to 2 (one per key).
	res = st.Apply(5)
	if res.Err != nil {
		t.Fatalf("Apply(5) error: %v", res.Err)
	}
	if res.AppliedThrough != 5 {
		t.Fatalf("AppliedThrough = %d, want 5", res.AppliedThrough)
	}
	if res.Partial || res.Stalled || res.NeedPersistedCommit != 0 {
		t.Fatalf("unexpected ApplyResult flags: %+v", res)
	}
	if st.Bytes() != 0 {
		t.Fatalf("Bytes() after full Apply = %d, want 0", st.Bytes())
	}

	calls := eng.snapshotCalls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 batched Engine.Apply call across 5 LSNs, got %d: %+v", len(calls), calls)
	}
	if calls[0].lsn != 5 {
		t.Fatalf("batched Engine.Apply lsn = %d, want 5", calls[0].lsn)
	}
	if calls[0].mutCount != 2 {
		t.Fatalf("coalesced mutation count = %d, want 2 (1 per key)", calls[0].mutCount)
	}

	// Verify final engine values match the last LSN per key.
	_, pin1, ok, err := eng.Get(k1)
	if err != nil || !ok {
		t.Fatalf("eng.Get(k1): ok=%v err=%v", ok, err)
	}
	if !bytes.Equal(pin1.Bytes, []byte("v3-final")) {
		t.Fatalf("eng k1 = %q, want v3-final", pin1.Bytes)
	}
	pin1.Release()

	_, pin2, ok, err := eng.Get(k2)
	if err != nil || !ok {
		t.Fatalf("eng.Get(k2): ok=%v err=%v", ok, err)
	}
	if !bytes.Equal(pin2.Bytes, []byte("b2-final")) {
		t.Fatalf("eng k2 = %q, want b2-final", pin2.Bytes)
	}
	pin2.Release()
}

func TestShardStagingAdmitMixedResetAndTruncate(t *testing.T) {
	k := valueKey(t, 1, "k")
	// 1 KiB value -> pooled buffer 1024 + recCost 512 = 1536 bytes per record.
	val := bytes.Repeat([]byte("a"), 1000)
	p := encodePutPayload(k, 1, val)

	// Budget allows exactly 1 record (1536 bytes), not 2 (3072 bytes).
	const budget = 2000
	_, _, _, st := newTestKVStaging(t, budget, 4<<20, budget)

	// Without truncate/reset, 2 engine records exceed budget.
	ok, err := st.Admit([]shard.AdmitItem{
		{Kind: shard.AdmitEngineRecord, LSN: 1, Payload: p},
		{Kind: shard.AdmitEngineRecord, LSN: 2, Payload: p},
	})
	if err != nil {
		t.Fatalf("Admit 2 records unexpected err: %v", err)
	}
	if ok {
		t.Fatal("Admit 2 records should be rejected (over budget)")
	}

	// With an intervening AdmitShardTruncate dropping LSN 2 (anchor 0),
	// the replacement record at LSN 1 fits cleanly within budget.
	ok, err = st.Admit([]shard.AdmitItem{
		{Kind: shard.AdmitEngineRecord, LSN: 2, Payload: p},
		{Kind: shard.AdmitShardTruncate, LSN: 0, AnchorLSN: 0},
		{Kind: shard.AdmitEngineRecord, LSN: 1, Payload: p},
	})
	if err != nil {
		t.Fatalf("Admit mixed truncate unexpected err: %v", err)
	}
	if !ok {
		t.Fatal("Admit mixed truncate should admit because earlier record was dropped")
	}

	// Add one pre-existing record to fill the overlay (1536 bytes used of 2000).
	if err := st.Add(1, p); err != nil {
		t.Fatalf("Add(1): %v", err)
	}

	// A plain record cannot fit alongside existing overlay usage.
	ok, err = st.Admit([]shard.AdmitItem{
		{Kind: shard.AdmitEngineRecord, LSN: 2, Payload: p},
	})
	if err != nil || ok {
		t.Fatalf("Admit over pre-existing usage = (%v, %v), want (false, nil)", ok, err)
	}

	// An AdmitShardReset with AnchorLSN == 0 drops pre-existing baseUsed so
	// a new record following the reset is admitted.
	ok, err = st.Admit([]shard.AdmitItem{
		{Kind: shard.AdmitShardReset, LSN: 0, AnchorLSN: 0},
		{Kind: shard.AdmitEngineRecord, LSN: 1, Payload: p},
	})
	if err != nil || !ok {
		t.Fatalf("Admit after reset(0) = (%v, %v), want (true, nil)", ok, err)
	}

	// A truncate with non-zero AnchorLSN retains conservative baseUsed (1536),
	// so another 1536-byte record is conservatively rejected.
	ok, err = st.Admit([]shard.AdmitItem{
		{Kind: shard.AdmitShardTruncate, LSN: 1, AnchorLSN: 1},
		{Kind: shard.AdmitEngineRecord, LSN: 2, Payload: p},
	})
	if err != nil || ok {
		t.Fatalf("Admit after truncate(1) with baseUsed = (%v, %v), want (false, nil)", ok, err)
	}

	// Term barrier validation: valid barrier admitted, malformed barrier returns ErrInvalidRecord.
	validBarrier := wal.EncodeTermBarrier(wal.TermBarrierPayload{Term: 2, PrevTerm: 1, PrevLSN: 1})
	ok, err = st.Admit([]shard.AdmitItem{
		{Kind: shard.AdmitTermBarrier, LSN: 2, Payload: validBarrier},
	})
	if err != nil || !ok {
		t.Fatalf("Admit valid term barrier = (%v, %v), want (true, nil)", ok, err)
	}
	ok, err = st.Admit([]shard.AdmitItem{
		{Kind: shard.AdmitTermBarrier, LSN: 2, Payload: []byte("short")},
	})
	if ok || !errors.Is(err, wal.ErrInvalidRecord) {
		t.Fatalf("Admit malformed term barrier = (%v, %v), want (false, wal.ErrInvalidRecord)", ok, err)
	}

	// Malformed KV payload returns ErrBadPayload.
	ok, err = st.Admit([]shard.AdmitItem{
		{Kind: shard.AdmitEngineRecord, LSN: 2, Payload: []byte{0xff}},
	})
	if ok || !errors.Is(err, ErrBadPayload) {
		t.Fatalf("Admit malformed engine payload = (%v, %v), want (false, ErrBadPayload)", ok, err)
	}
}

func TestShardStagingSetLastLSNMinNonTruncatableAndTruncate(t *testing.T) {
	tbl, _, log, st := newTestKVStaging(t, 1<<20, 4<<20, 1<<20)
	k := valueKey(t, 1, "ver")

	// SetLastLSN raises lastLSN floor (simulating RecTermBarrier / RecShardReset at LSN 10).
	st.SetLastLSN(10)
	log.mu.Lock()
	log.nextLSN = 10
	log.mu.Unlock()
	if err := st.Add(10, encodePutPayload(k, 1, []byte("x"))); err == nil {
		t.Fatal("Add at LSN <= lastLSN must fail")
	}
	meta, err := tbl.Set(context.Background(), kvstore.SetReq{Key: k, Value: []byte("fresh")})
	if err != nil {
		t.Fatalf("Table.Set after SetLastLSN: %v", err)
	}
	if meta.Version != 11 {
		t.Fatalf("new key version after SetLastLSN(10) = %d, want 11", meta.Version)
	}

	// Truncate drops uncommitted overlay record above anchor 10.
	if st.Bytes() <= 0 {
		t.Fatalf("expected positive Bytes() after Table.Set, got %d", st.Bytes())
	}
	st.Truncate(10)
	if st.Bytes() != 0 {
		t.Fatalf("Bytes() after Truncate(10) = %d, want 0", st.Bytes())
	}

	// Add records 11 and 12, commit only 11, verify Truncate(11) keeps 11 and drops 12.
	if err := st.Add(11, encodePutPayload(k, 11, []byte("committed"))); err != nil {
		t.Fatalf("Add(11): %v", err)
	}
	bytesAt11 := st.Bytes()
	if err := st.Add(12, encodePutPayload(k, 12, []byte("uncommitted"))); err != nil {
		t.Fatalf("Add(12): %v", err)
	}
	if st.Bytes() <= bytesAt11 {
		t.Fatalf("expected Bytes() to grow after Add(12): got %d <= %d", st.Bytes(), bytesAt11)
	}
	st.AdvanceCommit(11)
	st.Truncate(11)
	if st.Bytes() != bytesAt11 {
		t.Fatalf("Bytes() after Truncate(11) = %d, want %d", st.Bytes(), bytesAt11)
	}

	// MinNonTruncatableLSN tracks max(eng.AppliedLSN(), persistedCommitLSN).
	if got := st.MinNonTruncatableLSN(); got != 0 {
		t.Fatalf("initial MinNonTruncatableLSN = %d, want 0", got)
	}
	st.SetPersistedCommitLSN(11)
	st.SetPersistedCommitLSN(5) // monotonic: lower value ignored
	if got := st.MinNonTruncatableLSN(); got != 11 {
		t.Fatalf("MinNonTruncatableLSN after SetPersistedCommitLSN(11, 5) = %d, want 11", got)
	}

	res := st.Apply(11)
	if res.Err != nil || res.AppliedThrough != 11 {
		t.Fatalf("Apply(11) = %+v, want AppliedThrough=11 Err=nil", res)
	}
	if st.Bytes() != 0 {
		t.Fatalf("Bytes() after Apply(11) = %d, want 0", st.Bytes())
	}
	if got := st.MinNonTruncatableLSN(); got != 11 {
		t.Fatalf("MinNonTruncatableLSN after Apply(11) = %d, want 11", got)
	}
}

func TestShardStagingApplyPartialBatchFailurePreservesProgressAndRetries(t *testing.T) {
	// Force 1 LSN per batch by setting ApplyBatchBytes to 1.
	_, eng, _, st := newTestKVStaging(t, 1<<20, 1, 1<<20)
	k := valueKey(t, 1, "retry")

	for lsn := uint64(1); lsn <= 3; lsn++ {
		if err := st.Add(lsn, encodePutPayload(k, lsn, []byte("val"))); err != nil {
			t.Fatalf("Add(%d): %v", lsn, err)
		}
	}
	st.AdvanceCommit(3)

	injected := errors.New("injected disk error")
	eng.mu.Lock()
	eng.failAtLSN = 2
	eng.failErr = injected
	eng.mu.Unlock()

	res := st.Apply(3)
	if !errors.Is(res.Err, injected) {
		t.Fatalf("Apply(3) err = %v, want %v", res.Err, injected)
	}
	// Batch 1 succeeded before batch 2 failed, so AppliedThrough reflects forward progress.
	if res.AppliedThrough != 1 {
		t.Fatalf("AppliedThrough = %d, want 1", res.AppliedThrough)
	}
	// Records 2 and 3 must stay in the overlay.
	if st.Bytes() <= 0 {
		t.Fatalf("expected unapplied records to remain in overlay, got Bytes=%d", st.Bytes())
	}

	// Clear injected error and retry: remaining records drain cleanly.
	eng.mu.Lock()
	eng.failAtLSN = 0
	eng.failErr = nil
	eng.mu.Unlock()

	res = st.Apply(3)
	if res.Err != nil || res.AppliedThrough != 3 {
		t.Fatalf("retry Apply(3) = %+v, want AppliedThrough=3 Err=nil", res)
	}
	if st.Bytes() != 0 {
		t.Fatalf("Bytes() after retry Apply(3) = %d, want 0", st.Bytes())
	}
}

func TestClassifyError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want shard.ErrorClass
		ok   bool
	}{
		{name: "nil", err: nil, want: shard.ClassNone, ok: false},
		{name: "ErrBadPayload", err: ErrBadPayload, want: shard.ClassFatalStorage, ok: true},
		{name: "errOverlayState", err: errOverlayState, want: shard.ClassFatalStorage, ok: true},
		{name: "ErrOverlayFull", err: kvstore.ErrOverlayFull, want: shard.ClassTransient, ok: true},
		{name: "ErrNotFound", err: kvstore.ErrNotFound, want: shard.ClassCallerValidation, ok: true},
		{name: "ErrInvalidArg", err: kvstore.ErrInvalidArg, want: shard.ClassCallerValidation, ok: true},
		{name: "ErrConflict", err: kvstore.ErrConflict, want: shard.ClassCallerValidation, ok: true},
		{name: "ErrFull", err: kvstore.ErrFull, want: shard.ClassCallerValidation, ok: true},
		{name: "ErrTooLarge", err: kvstore.ErrTooLarge, want: shard.ClassCallerValidation, ok: true},
		{name: "ErrInvalidKey", err: kvstore.ErrInvalidKey, want: shard.ClassCallerValidation, ok: true},
		{name: "unknown", err: errors.New("other"), want: shard.ClassNone, ok: false},
	}
	for _, tc := range cases {
		got, ok := ClassifyError(tc.err)
		if got != tc.want || ok != tc.ok {
			t.Errorf("ClassifyError(%s) = (%v, %v), want (%v, %v)", tc.name, got, ok, tc.want, tc.ok)
		}
		if tc.ok && shard.Classify(tc.err) != tc.want {
			t.Errorf("shard.Classify(%s) = %v, want %v", tc.name, shard.Classify(tc.err), tc.want)
		}
	}
}
