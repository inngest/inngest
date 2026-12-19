package engine

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

func TestConfirmLeaseBatchAndAckLeaseBatch_SingleWALRecordAndReadiness(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:            1,
		Log:               log,
		Clock:             clk,
		DefaultLeaseTTLMS: 30_000,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	ptr := queue.PointerKey{
		Scope:    queue.ScopePath{L1: [16]byte{1}, L2: [16]byte{2}, L3: [16]byte{3}, L4: [16]byte{4}},
		BucketID: 1,
		KeyHash:  42,
	}
	const batchN = 32
	const totalN = 40
	baseMS := clk.NowMS()
	for i := 0; i < totalN; i++ {
		var gid [16]byte
		gid[15] = byte(i + 1)
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			GroupID: gid,
			ItemID:  []byte(fmt.Sprintf("batch-item-%02d", i)),
			AtMS:    baseMS - int64(totalN-i),
			Payload: []byte("payload"),
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}

	// Claim 32 items provisionally (leaving 8 ready items in the bucket).
	cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    batchN,
		LeaseTTLMS:  5_000,
		Provisional: true,
		ClientID:    "worker-1",
	})
	if err != nil {
		t.Fatalf("ClaimBatch: %v", err)
	}
	if len(cl.Items) != batchN {
		t.Fatalf("claimed=%d want %d", len(cl.Items), batchN)
	}

	// Bucket must be awaiting confirmation with provisionalCount == 32.
	ptrs := tbl.ListPointers(ptr.Scope, queue.ScopeLevelL4)
	if len(ptrs) != 1 || !ptrs[0].AwaitingConfirm || ptrs[0].ProvisionalCount != batchN {
		t.Fatalf("before batch confirm: ptrs=%+v, want AwaitingConfirm=true ProvisionalCount=%d", ptrs, batchN)
	}

	// Confirm all 32 items in ONE ConfirmLeaseBatch call -> LSN must advance by exactly 1!
	lsnBeforeConfirm := tbl.AppliedLSN()
	clk.Advance(250 * time.Millisecond)
	confirmReqs := make([]queue.ConfirmLeaseReq, batchN)
	for i, it := range cl.Items {
		ttl := int64(20_000)
		if i == 0 {
			ttl = 0 // verify defaultLeaseTTL fallback
		}
		confirmReqs[i] = queue.ConfirmLeaseReq{
			ItemIDHash: it.ItemIDHash,
			LeaseToken: it.LeaseToken,
			LeaseTTLMS: ttl,
			ClientID:   "worker-1",
		}
	}

	confirmResp, err := tbl.ConfirmLeaseBatch(ctx, queue.ConfirmLeaseBatchReq{Items: confirmReqs})
	if err != nil {
		t.Fatalf("ConfirmLeaseBatch: %v", err)
	}
	if len(confirmResp.Results) != batchN {
		t.Fatalf("confirm results=%d want %d", len(confirmResp.Results), batchN)
	}
	if gotLSN := tbl.AppliedLSN(); gotLSN != lsnBeforeConfirm+1 {
		t.Fatalf("ConfirmLeaseBatch applied LSN=%d, want %d (single WAL record)", gotLSN, lsnBeforeConfirm+1)
	}

	nowConfirm := clk.NowMS()
	for i, r := range confirmResp.Results {
		if r.Err != nil {
			t.Fatalf("confirm result[%d]: unexpected err=%v", i, r.Err)
		}
		wantExp := nowConfirm + 20_000
		if i == 0 {
			wantExp = nowConfirm + 30_000
		}
		if r.LeaseExpiresAtMS != wantExp {
			t.Fatalf("confirm result[%d]: LeaseExpiresAtMS=%d want %d", i, r.LeaseExpiresAtMS, wantExp)
		}
		st, err := tbl.GetItem(ctx, cl.Items[i].ItemIDHash)
		if err != nil {
			t.Fatalf("GetItem[%d]: %v", i, err)
		}
		if st.Provisional {
			t.Fatalf("item[%d] still provisional after ConfirmLeaseBatch", i)
		}
		if st.LeaseExpiresAtMS != wantExp {
			t.Fatalf("item[%d] stored LeaseExpiresAtMS=%d want %d", i, st.LeaseExpiresAtMS, wantExp)
		}
	}

	// AwaitingConfirm and ProvisionalCount must clear immediately after the single batch apply!
	ptrs = tbl.ListPointers(ptr.Scope, queue.ScopeLevelL4)
	if len(ptrs) != 1 || ptrs[0].AwaitingConfirm || ptrs[0].ProvisionalCount != 0 || ptrs[0].ProvisionalLeaseUntilMS != 0 {
		t.Fatalf("after ConfirmLeaseBatch: ptrs=%+v, want AwaitingConfirm=false ProvisionalCount=0", ptrs)
	}

	// Ack all 32 items in ONE AckLeaseBatch call -> LSN must advance by exactly 1!
	lsnBeforeAck := tbl.AppliedLSN()
	clk.Advance(500 * time.Millisecond)
	ackReqs := make([]queue.AckLeaseReq, batchN)
	for i, it := range cl.Items {
		var idemTTL int64
		if i == 0 {
			idemTTL = 60_000 // verify IdempotencyTTLMS seenRing recording in batch ack
		}
		ackReqs[i] = queue.AckLeaseReq{
			ItemIDHash:       it.ItemIDHash,
			LeaseToken:       it.LeaseToken,
			ClientID:         "worker-1",
			IdempotencyTTLMS: idemTTL,
		}
	}

	ackResp, err := tbl.AckLeaseBatch(ctx, queue.AckLeaseBatchReq{Items: ackReqs})
	if err != nil {
		t.Fatalf("AckLeaseBatch: %v", err)
	}
	if len(ackResp.Results) != batchN {
		t.Fatalf("ack results=%d want %d", len(ackResp.Results), batchN)
	}
	if gotLSN := tbl.AppliedLSN(); gotLSN != lsnBeforeAck+1 {
		t.Fatalf("AckLeaseBatch applied LSN=%d, want %d (single WAL record)", gotLSN, lsnBeforeAck+1)
	}
	for i, r := range ackResp.Results {
		if r.Err != nil {
			t.Fatalf("ack result[%d]: unexpected err=%v", i, r.Err)
		}
		if _, err := tbl.GetItem(ctx, cl.Items[i].ItemIDHash); !errors.Is(err, queue.ErrNotFound) {
			t.Fatalf("item[%d] still present after AckLeaseBatch: err=%v", i, err)
		}
	}
	stats := tbl.Stats()
	if stats.InProgCount != 0 || stats.BacklogSize != totalN-batchN {
		t.Fatalf("stats after AckLeaseBatch: InProg=%d Backlog=%d, want 0 and %d", stats.InProgCount, stats.BacklogSize, totalN-batchN)
	}

	// Verify item-0 recorded idempotency tombstone in seenRing.
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		GroupID: [16]byte{99},
		ItemID:  []byte("batch-item-00"),
		AtMS:    clk.NowMS(),
		Payload: []byte("dup"),
	}); !errors.Is(err, queue.ErrIdempotentDuplicate) {
		t.Fatalf("re-enqueue of idempotent-acked item-0: got err=%v want ErrIdempotentDuplicate", err)
	}
}

func TestConfirmLeaseBatchAndAckLeaseBatch_PartialFailuresDuplicatesAndBounds(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{VShard: 1, Log: log, Clock: clk})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	ptr := queue.PointerKey{
		Scope:    queue.ScopePath{L1: [16]byte{1}, L4: [16]byte{7}},
		BucketID: 1,
		KeyHash:  7,
	}
	baseMS := clk.NowMS()
	for i := 0; i < 5; i++ {
		var gid [16]byte
		gid[15] = byte(i + 1)
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			GroupID: gid,
			ItemID:  []byte(fmt.Sprintf("partial-item-%d", i)),
			AtMS:    baseMS - 100 + int64(i),
			Payload: []byte("p"),
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}

	// Claim 4 items provisionally.
	cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    4,
		LeaseTTLMS:  1_000,
		Provisional: true,
		ClientID:    "w1",
	})
	if err != nil {
		t.Fatalf("ClaimBatch: %v", err)
	}
	if len(cl.Items) != 4 {
		t.Fatalf("claimed=%d want 4", len(cl.Items))
	}

	// Cancel item 2 so confirming it must return ErrCanceled.
	if err := tbl.CancelItem(ctx, queue.CancelItemReq{
		Pointer:    ptr,
		ItemIDHash: cl.Items[2].ItemIDHash,
		GroupID:    cl.Items[2].GroupID,
	}); err != nil {
		t.Fatalf("CancelItem: %v", err)
	}

	// Confirm item 3 with a short TTL, then advance past expiry and scavenge only item 3?
	// Even simpler: item 0 valid, item 1 wrong token, item 2 canceled, item 3 valid,
	// duplicate of item 0, missing item, zero-token item.
	missingHash := queue.HashItemID([]byte("does-not-exist"))
	zeroTokHash := queue.HashItemID([]byte("zero-token-item"))

	lsnBefore := tbl.AppliedLSN()
	cResp, err := tbl.ConfirmLeaseBatch(ctx, queue.ConfirmLeaseBatchReq{
		Items: []queue.ConfirmLeaseReq{
			{ItemIDHash: cl.Items[0].ItemIDHash, LeaseToken: cl.Items[0].LeaseToken, LeaseTTLMS: 10_000, ClientID: "w1"},
			{ItemIDHash: cl.Items[1].ItemIDHash, LeaseToken: cl.Items[1].LeaseToken + 999, LeaseTTLMS: 10_000, ClientID: "w1"},
			{ItemIDHash: cl.Items[2].ItemIDHash, LeaseToken: cl.Items[2].LeaseToken, LeaseTTLMS: 10_000, ClientID: "w1"},
			{ItemIDHash: cl.Items[0].ItemIDHash, LeaseToken: cl.Items[0].LeaseToken, LeaseTTLMS: 10_000, ClientID: "w1"}, // duplicate within batch
			{ItemIDHash: missingHash, LeaseToken: 12345, LeaseTTLMS: 10_000, ClientID: "w1"},
			{ItemIDHash: zeroTokHash, LeaseToken: 0, LeaseTTLMS: 10_000, ClientID: "w1"},
			{ItemIDHash: cl.Items[3].ItemIDHash, LeaseToken: cl.Items[3].LeaseToken, LeaseTTLMS: 15_000, ClientID: "w1"},
		},
	})
	if err != nil {
		t.Fatalf("ConfirmLeaseBatch: %v", err)
	}
	if len(cResp.Results) != 7 {
		t.Fatalf("results len=%d want 7", len(cResp.Results))
	}
	if got := tbl.AppliedLSN(); got != lsnBefore+1 {
		t.Fatalf("partial ConfirmLeaseBatch LSN=%d want %d", got, lsnBefore+1)
	}
	if cResp.Results[0].Err != nil || cResp.Results[0].LeaseExpiresAtMS != baseMS+10_000 {
		t.Fatalf("result[0]=%+v want ok exp=%d", cResp.Results[0], baseMS+10_000)
	}
	if !errors.Is(cResp.Results[1].Err, queue.ErrInvalidLease) {
		t.Fatalf("result[1]=%v want ErrInvalidLease", cResp.Results[1].Err)
	}
	if !errors.Is(cResp.Results[2].Err, queue.ErrCanceled) {
		t.Fatalf("result[2]=%v want ErrCanceled", cResp.Results[2].Err)
	}
	if !errors.Is(cResp.Results[3].Err, queue.ErrInvalidArg) {
		t.Fatalf("result[3] (duplicate)=%v want ErrInvalidArg", cResp.Results[3].Err)
	}
	if !errors.Is(cResp.Results[4].Err, queue.ErrInvalidLease) {
		t.Fatalf("result[4] (missing)=%v want ErrInvalidLease", cResp.Results[4].Err)
	}
	if !errors.Is(cResp.Results[5].Err, queue.ErrInvalidArg) {
		t.Fatalf("result[5] (zero token)=%v want ErrInvalidArg", cResp.Results[5].Err)
	}
	if cResp.Results[6].Err != nil || cResp.Results[6].LeaseExpiresAtMS != baseMS+15_000 {
		t.Fatalf("result[6]=%+v want ok exp=%d", cResp.Results[6], baseMS+15_000)
	}

	// All-invalid ConfirmLeaseBatch must write ZERO WAL records (LSN unchanged).
	lsnBeforeNoop := tbl.AppliedLSN()
	noopResp, err := tbl.ConfirmLeaseBatch(ctx, queue.ConfirmLeaseBatchReq{
		Items: []queue.ConfirmLeaseReq{
			{ItemIDHash: missingHash, LeaseToken: 99, LeaseTTLMS: 5_000},
			{ItemIDHash: zeroTokHash, LeaseToken: 0, LeaseTTLMS: 5_000},
		},
	})
	if err != nil {
		t.Fatalf("all-invalid ConfirmLeaseBatch: %v", err)
	}
	if tbl.AppliedLSN() != lsnBeforeNoop {
		t.Fatalf("all-invalid ConfirmLeaseBatch advanced LSN from %d to %d", lsnBeforeNoop, tbl.AppliedLSN())
	}
	if !errors.Is(noopResp.Results[0].Err, queue.ErrInvalidLease) || !errors.Is(noopResp.Results[1].Err, queue.ErrInvalidArg) {
		t.Fatalf("all-invalid confirm results=%+v", noopResp.Results)
	}

	// Partial AckLeaseBatch: item 0 valid, item 1 wrong token, duplicate item 0, negative IdempotencyTTLMS, item 3 valid.
	lsnBeforeAck := tbl.AppliedLSN()
	aResp, err := tbl.AckLeaseBatch(ctx, queue.AckLeaseBatchReq{
		Items: []queue.AckLeaseReq{
			{ItemIDHash: cl.Items[0].ItemIDHash, LeaseToken: cl.Items[0].LeaseToken, ClientID: "w1"},
			{ItemIDHash: cl.Items[1].ItemIDHash, LeaseToken: cl.Items[1].LeaseToken + 1, ClientID: "w1"},
			{ItemIDHash: cl.Items[0].ItemIDHash, LeaseToken: cl.Items[0].LeaseToken, ClientID: "w1"}, // duplicate
			{ItemIDHash: cl.Items[1].ItemIDHash, LeaseToken: cl.Items[1].LeaseToken, IdempotencyTTLMS: -1},
			{ItemIDHash: cl.Items[3].ItemIDHash, LeaseToken: cl.Items[3].LeaseToken, ClientID: "w1"},
		},
	})
	if err != nil {
		t.Fatalf("AckLeaseBatch: %v", err)
	}
	if tbl.AppliedLSN() != lsnBeforeAck+1 {
		t.Fatalf("partial AckLeaseBatch LSN=%d want %d", tbl.AppliedLSN(), lsnBeforeAck+1)
	}
	if aResp.Results[0].Err != nil {
		t.Fatalf("ack[0]=%v want nil", aResp.Results[0].Err)
	}
	if !errors.Is(aResp.Results[1].Err, queue.ErrInvalidLease) {
		t.Fatalf("ack[1]=%v want ErrInvalidLease", aResp.Results[1].Err)
	}
	if !errors.Is(aResp.Results[2].Err, queue.ErrInvalidArg) {
		t.Fatalf("ack[2] (dup)=%v want ErrInvalidArg", aResp.Results[2].Err)
	}
	// Note index 3 shares ItemIDHash with index 1 -> duplicate within batch -> ErrInvalidArg.
	if !errors.Is(aResp.Results[3].Err, queue.ErrInvalidArg) {
		t.Fatalf("ack[3]=%v want ErrInvalidArg", aResp.Results[3].Err)
	}
	if aResp.Results[4].Err != nil {
		t.Fatalf("ack[4]=%v want nil", aResp.Results[4].Err)
	}

	// Empty batch and oversized batch checks.
	emptyC, err := tbl.ConfirmLeaseBatch(ctx, queue.ConfirmLeaseBatchReq{})
	if err != nil || len(emptyC.Results) != 0 {
		t.Fatalf("empty ConfirmLeaseBatch: resp=%+v err=%v", emptyC, err)
	}
	emptyA, err := tbl.AckLeaseBatch(ctx, queue.AckLeaseBatchReq{})
	if err != nil || len(emptyA.Results) != 0 {
		t.Fatalf("empty AckLeaseBatch: resp=%+v err=%v", emptyA, err)
	}
	if _, err := tbl.ConfirmLeaseBatch(ctx, queue.ConfirmLeaseBatchReq{
		Items: make([]queue.ConfirmLeaseReq, queue.MaxLeaseBatchItems+1),
	}); !errors.Is(err, queue.ErrInvalidArg) {
		t.Fatalf("oversized ConfirmLeaseBatch: got %v want ErrInvalidArg", err)
	}
	if _, err := tbl.AckLeaseBatch(ctx, queue.AckLeaseBatchReq{
		Items: make([]queue.AckLeaseReq, queue.MaxLeaseBatchItems+1),
	}); !errors.Is(err, queue.ErrInvalidArg) {
		t.Fatalf("oversized AckLeaseBatch: got %v want ErrInvalidArg", err)
	}
}

func TestConfirmLeaseBatchAndAckLeaseBatch_WALReplayRecovery(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
	fs := sim.NewSimFS(sim.NewRand(0xBEEF))
	w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	sh1, err := OpenShard(ctx, ShardOptions{
		ShardID: 1,
		VShard:  1,
		WAL:     w,
		Clock:   clk,
	})
	if err != nil {
		t.Fatalf("OpenShard 1: %v", err)
	}

	ptr := queue.PointerKey{
		Scope:    queue.ScopePath{L1: [16]byte{5}, L4: [16]byte{6}},
		BucketID: 1,
		KeyHash:  11,
	}
	baseMS := clk.NowMS()
	for i := 0; i < 6; i++ {
		var gid [16]byte
		gid[15] = byte(i + 1)
		if _, err := sh1.Table().Enqueue(ctx, queue.EnqueueReq{
			Pointer:         ptr,
			GroupID:         gid,
			ItemID:          []byte(fmt.Sprintf("replay-item-%d", i)),
			AtMS:            baseMS - 100 + int64(i),
			Payload:         []byte("payload"),
			FinalizeOnEmpty: i == 0,
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}

	cl, err := sh1.Table().ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    6,
		LeaseTTLMS:  5_000,
		Provisional: true,
		ClientID:    "w1",
	})
	if err != nil {
		t.Fatalf("ClaimBatch: %v", err)
	}

	// Confirm all 6 in one WAL record, then ack the first 3 in one WAL record.
	confirmReqs := make([]queue.ConfirmLeaseReq, 6)
	for i, it := range cl.Items {
		confirmReqs[i] = queue.ConfirmLeaseReq{
			ItemIDHash: it.ItemIDHash,
			LeaseToken: it.LeaseToken,
			LeaseTTLMS: 25_000,
			ClientID:   "w1",
		}
	}
	cResp, err := sh1.Table().ConfirmLeaseBatch(ctx, queue.ConfirmLeaseBatchReq{Items: confirmReqs})
	if err != nil {
		t.Fatalf("ConfirmLeaseBatch: %v", err)
	}
	for i, r := range cResp.Results {
		if r.Err != nil {
			t.Fatalf("confirm[%d]: %v", i, r.Err)
		}
	}

	ackReqs := make([]queue.AckLeaseReq, 3)
	for i := 0; i < 3; i++ {
		ackReqs[i] = queue.AckLeaseReq{
			ItemIDHash: cl.Items[i].ItemIDHash,
			LeaseToken: cl.Items[i].LeaseToken,
			ClientID:   "w1",
		}
	}
	aResp, err := sh1.Table().AckLeaseBatch(ctx, queue.AckLeaseBatchReq{Items: ackReqs})
	if err != nil {
		t.Fatalf("AckLeaseBatch: %v", err)
	}
	for i, r := range aResp.Results {
		if r.Err != nil {
			t.Fatalf("ack[%d]: %v", i, r.Err)
		}
	}

	appliedLSN := sh1.Table().AppliedLSN()
	if err := sh1.Close(); err != nil {
		t.Fatalf("sh1.Close: %v", err)
	}

	// Reopen shard from WAL replay and verify exact restored state.
	sh2, err := OpenShard(ctx, ShardOptions{
		ShardID: 1,
		VShard:  1,
		WAL:     w,
		Clock:   clk,
	})
	if err != nil {
		t.Fatalf("OpenShard 2: %v", err)
	}
	defer func() { _ = sh2.Close() }()

	if sh2.Table().AppliedLSN() != appliedLSN {
		t.Fatalf("replayed AppliedLSN=%d want %d", sh2.Table().AppliedLSN(), appliedLSN)
	}
	// Items 0..2 were acked -> NotFound; items 3..5 remain confirmed in-progress.
	for i := 0; i < 3; i++ {
		if _, err := sh2.Table().GetItem(ctx, cl.Items[i].ItemIDHash); !errors.Is(err, queue.ErrNotFound) {
			t.Fatalf("replayed acked item[%d]: err=%v want ErrNotFound", i, err)
		}
	}
	for i := 3; i < 6; i++ {
		st, err := sh2.Table().GetItem(ctx, cl.Items[i].ItemIDHash)
		if err != nil {
			t.Fatalf("replayed confirmed item[%d]: %v", i, err)
		}
		if st.Provisional || st.LeaseExpiresAtMS != baseMS+25_000 || st.LeaseToken != cl.Items[i].LeaseToken {
			t.Fatalf("replayed item[%d] state mismatch: %+v", i, st)
		}
	}
	// Item 0 had FinalizeOnEmpty=true, was confirmed (opting into runTracker), and
	// then acked (enqueuing finalize job F); verify run is tracked and finalizing.
	insp := sh2.Table().InspectRun(ptr.Scope.L4, cl.Items[0].GroupID)
	if !insp.Tracked || !insp.Finalizing {
		t.Fatalf("replayed FinalizeOnEmpty run inspect=%+v, want Tracked=true Finalizing=true", insp)
	}
}

type uncommittedToggleLog struct {
	inner      *LocalLog
	skipCommit bool
}

func (l *uncommittedToggleLog) Stage(payload []byte) (Staged, error) {
	return l.inner.Stage(payload)
}

func (l *uncommittedToggleLog) Finish(ctx context.Context, s Staged) error {
	if l.skipCommit {
		return nil
	}
	return l.inner.Finish(ctx, s)
}

func (l *uncommittedToggleLog) WaitCommitted(ctx context.Context, lsn uint64) error {
	return l.inner.WaitCommitted(ctx, lsn)
}

func TestConfirmLeaseBatchAndAckLeaseBatch_RecordLevelOutcomeError(t *testing.T) {
	for _, batchSize := range []int{1, 3} {
		t.Run(fmt.Sprintf("batch_size_%d", batchSize), func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
			inner := NewLocalLog()
			log := &uncommittedToggleLog{inner: inner}
			tbl, err := NewTable(TableOptions{
				VShard:            1,
				Log:               log,
				Clock:             clk,
				DefaultLeaseTTLMS: 30_000,
			})
			if err != nil {
				t.Fatalf("NewTable: %v", err)
			}
			defer func() { _ = tbl.Close() }()
			inner.BindTable(tbl)

			ptr := queue.PointerKey{
				Scope:    queue.ScopePath{L1: [16]byte{1}, L4: [16]byte{55}},
				BucketID: 1,
				KeyHash:  55,
			}
			baseMS := clk.NowMS()
			for i := 0; i < batchSize; i++ {
				var gid [16]byte
				gid[15] = byte(i + 1)
				if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptr,
					GroupID: gid,
					ItemID:  []byte(fmt.Sprintf("rec-err-item-%d", i)),
					AtMS:    baseMS - int64(batchSize-i),
					Payload: []byte("p"),
				}); err != nil {
					t.Fatalf("Enqueue %d: %v", i, err)
				}
			}

			cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:     ptr,
				MaxItems:    batchSize,
				LeaseTTLMS:  5_000,
				Provisional: true,
				ClientID:    "w1",
			})
			if err != nil {
				t.Fatalf("ClaimBatch: %v", err)
			}
			if len(cl.Items) != batchSize {
				t.Fatalf("claimed=%d want %d", len(cl.Items), batchSize)
			}

			confirmReqs := make([]queue.ConfirmLeaseReq, batchSize)
			ackReqs := make([]queue.AckLeaseReq, batchSize)
			for i, it := range cl.Items {
				confirmReqs[i] = queue.ConfirmLeaseReq{
					ItemIDHash: it.ItemIDHash,
					LeaseToken: it.LeaseToken,
					LeaseTTLMS: 20_000,
					ClientID:   "w1",
				}
				ackReqs[i] = queue.AckLeaseReq{
					ItemIDHash: it.ItemIDHash,
					LeaseToken: it.LeaseToken,
					ClientID:   "w1",
				}
			}

			// Simulate a record-level waitOverlayOutcome failure (LSN staged, Finish returned nil without commit).
			// Both 1-item and multi-item ConfirmLeaseBatch must return top-level ErrMutationOutcomeUnknown,
			// never silent nil or per-item false success.
			log.skipCommit = true
			if _, err := tbl.ConfirmLeaseBatch(ctx, queue.ConfirmLeaseBatchReq{Items: confirmReqs}); !errors.Is(err, queue.ErrMutationOutcomeUnknown) {
				t.Fatalf("ConfirmLeaseBatch(n=%d) with uncommitted LSN: got err=%v, want ErrMutationOutcomeUnknown", batchSize, err)
			}
			// Decision 1: AckLease / AckLeaseBatch on unconfirmed volatile tokens reject per-item with ErrInvalidLease (0 WAL).
			if aResp, err := tbl.AckLeaseBatch(ctx, queue.AckLeaseBatchReq{Items: ackReqs}); err != nil {
				t.Fatalf("AckLeaseBatch(n=%d) on unconfirmed volatile tokens: unexpected top-level err=%v", batchSize, err)
			} else {
				for i, r := range aResp.Results {
					if !errors.Is(r.Err, queue.ErrInvalidLease) {
						t.Fatalf("AckLeaseBatch(n=%d) unconfirmed[%d]: got %v, want ErrInvalidLease", batchSize, i, r.Err)
					}
				}
			}
			if batchSize == 1 {
				if _, err := tbl.ExtendLeaseWithExpiry(ctx, queue.ExtendLeaseReq{
					ItemIDHash:    cl.Items[0].ItemIDHash,
					LeaseToken:    cl.Items[0].LeaseToken,
					NewLeaseTTLMS: 20_000,
					Confirm:       true,
					ClientID:      "w1",
				}); !errors.Is(err, queue.ErrMutationOutcomeUnknown) {
					t.Fatalf("ExtendLeaseWithExpiry with uncommitted LSN: got err=%v, want ErrMutationOutcomeUnknown", err)
				}
				if err := tbl.AckLease(ctx, ackReqs[0]); !errors.Is(err, queue.ErrInvalidLease) {
					t.Fatalf("AckLease on unconfirmed volatile token: got err=%v, want ErrInvalidLease", err)
				}
			}

			// Truncate the uncommitted overlay records, re-enable commit, and confirm the batch.
			tbl.Truncate(tbl.committed.Load())
			log.skipCommit = false
			cResp, err := tbl.ConfirmLeaseBatch(ctx, queue.ConfirmLeaseBatchReq{Items: confirmReqs})
			if err != nil {
				t.Fatalf("ConfirmLeaseBatch after recovery: %v", err)
			}
			for i, r := range cResp.Results {
				if r.Err != nil {
					t.Fatalf("confirm[%d] after recovery: %v", i, r.Err)
				}
			}

			// Now that the leases are confirmed, AckLeaseBatch and AckLease with uncommitted LSN
			// must return top-level ErrMutationOutcomeUnknown.
			log.skipCommit = true
			if _, err := tbl.AckLeaseBatch(ctx, queue.AckLeaseBatchReq{Items: ackReqs}); !errors.Is(err, queue.ErrMutationOutcomeUnknown) {
				t.Fatalf("AckLeaseBatch(n=%d) confirmed with uncommitted LSN: got err=%v, want ErrMutationOutcomeUnknown", batchSize, err)
			}
			if batchSize == 1 {
				if err := tbl.AckLease(ctx, ackReqs[0]); !errors.Is(err, queue.ErrMutationOutcomeUnknown) {
					t.Fatalf("AckLease confirmed with uncommitted LSN: got err=%v, want ErrMutationOutcomeUnknown", err)
				}
			}
			tbl.Truncate(tbl.committed.Load())
			log.skipCommit = false

			aResp, err := tbl.AckLeaseBatch(ctx, queue.AckLeaseBatchReq{Items: ackReqs})
			if err != nil {
				t.Fatalf("AckLeaseBatch after recovery: %v", err)
			}
			for i, r := range aResp.Results {
				if r.Err != nil {
					t.Fatalf("ack[%d] after recovery: %v", i, r.Err)
				}
			}
		})
	}
}

func TestConfirmLeaseBatch_PiggybackPark_SingleWALRecord(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:       1,
		Log:          log,
		Clock:        clk,
		MaxParkTTLMS: 60_000,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	ptr := makePtr(3, 4, 5)
	baseMS := clk.NowMS()
	for i := range 4 {
		var gid [16]byte
		gid[15] = byte(i + 1)
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			GroupID: gid,
			ItemID:  []byte(fmt.Sprintf("pb-item-%d", i)),
			AtMS:    baseMS - int64(4-i),
			Payload: []byte("p"),
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}

	// Volatile ClaimBatch writes 0 WAL records.
	lsn0 := tbl.AppliedLSN()
	cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    4,
		LeaseTTLMS:  5_000,
		Provisional: true,
		ClientID:    "w1",
	})
	if err != nil || len(cl.Items) != 4 {
		t.Fatalf("ClaimBatch: len=%d err=%v", len(cl.Items), err)
	}
	if got := tbl.AppliedLSN(); got != lsn0 {
		t.Fatalf("volatile ClaimBatch wrote WAL: %d -> %d", lsn0, got)
	}

	// Confirm items 0..1 AND park ptr in 1 WAL record ([OpClaim(Confirm: true)*2, OpParkBucket]).
	wakeAtMS := baseMS + 20_000
	cResp, err := tbl.ConfirmLeaseBatch(ctx, queue.ConfirmLeaseBatchReq{
		Items: []queue.ConfirmLeaseReq{
			{ItemIDHash: cl.Items[0].ItemIDHash, LeaseToken: cl.Items[0].LeaseToken, LeaseTTLMS: 30_000, ClientID: "w1"},
			{ItemIDHash: cl.Items[1].ItemIDHash, LeaseToken: cl.Items[1].LeaseToken, LeaseTTLMS: 30_000, ClientID: "w1"},
		},
		Park: &queue.ConfirmLeasePark{
			Pointer:  ptr,
			WakeAtMS: wakeAtMS,
		},
	})
	if err != nil {
		t.Fatalf("ConfirmLeaseBatch with Park: %v", err)
	}
	if got := tbl.AppliedLSN(); got != lsn0+1 {
		t.Fatalf("ConfirmLeaseBatch+Park WAL advance: %d -> %d, want +1", lsn0, got)
	}
	for i, r := range cResp.Results {
		if r.Err != nil || r.LeaseExpiresAtMS != baseMS+30_000 {
			t.Fatalf("confirm[%d]: got (%d, %v), want (%d, nil)", i, r.LeaseExpiresAtMS, r.Err, baseMS+30_000)
		}
	}

	// Releasing ungranted volatile tail with ParkWakeAtMS=0 writes 0 WAL records.
	if err := tbl.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
		Pointer: ptr,
		Items: []queue.AckLeaseReq{
			{ItemIDHash: cl.Items[2].ItemIDHash, LeaseToken: cl.Items[2].LeaseToken, ClientID: "w1"},
			{ItemIDHash: cl.Items[3].ItemIDHash, LeaseToken: cl.Items[3].LeaseToken, ClientID: "w1"},
		},
	}); err != nil {
		t.Fatalf("UnclaimAndPark volatile tail: %v", err)
	}
	if got := tbl.AppliedLSN(); got != lsn0+1 {
		t.Fatalf("volatile tail unclaim wrote WAL: %d -> %d", lsn0+1, got)
	}

	// Pointer must be parked (cannot claim items 2..3 until wakeAtMS).
	blocked, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 4, LeaseTTLMS: 5_000, Provisional: true})
	if err != nil || !blocked.Parked || len(blocked.Items) != 0 {
		t.Fatalf("ClaimBatch on piggyback-parked ptr: resp=%+v err=%v, want Parked=true len=0", blocked, err)
	}

	// Park-only ConfirmLeaseBatch (0 items, Park set) writes 1 OpParkBucket WAL record.
	clk.Advance(25 * time.Second)
	_, _ = tbl.UnparkExpired(ctx, clk.NowMS())
	lsnBeforeParkOnly := tbl.AppliedLSN()
	parkOnlyResp, err := tbl.ConfirmLeaseBatch(ctx, queue.ConfirmLeaseBatchReq{
		Park: &queue.ConfirmLeasePark{
			Pointer: ptr,
			TTLMS:   15_000,
		},
	})
	if err != nil || len(parkOnlyResp.Results) != 0 {
		t.Fatalf("park-only ConfirmLeaseBatch: resp=%+v err=%v", parkOnlyResp, err)
	}
	if got := tbl.AppliedLSN(); got != lsnBeforeParkOnly+1 {
		t.Fatalf("park-only ConfirmLeaseBatch WAL advance: %d -> %d, want +1", lsnBeforeParkOnly, got)
	}
	blocked2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 4, LeaseTTLMS: 5_000, Provisional: true})
	if err != nil || !blocked2.Parked || len(blocked2.Items) != 0 {
		t.Fatalf("ClaimBatch after park-only ConfirmLeaseBatch: resp=%+v err=%v", blocked2, err)
	}
}
