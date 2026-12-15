package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

type shallowTestEnv struct {
	t         testing.TB
	clk       *sim.SimClock
	walFS     *sim.SimFS
	coldFS    *sim.SimFS
	coldIdxFS vfs.FS
	w         *wal.WAL
	cold      *coldqueue.ODirectFIFOWheelStore
	coldIdx   *PebbleColdIndex
	sh        *Shard
	coldOpts  coldqueue.Options
	shOpts    ShardOptions
}

func openShallowTestEnv(t testing.TB, seed uint64, customize func(*ShardOptions)) *shallowTestEnv {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(seed))
	coldFS := sim.NewSimFS(sim.NewRand(seed + 1))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	coldIdxFS := vfs.NewMem()

	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	cOpts := coldqueue.Options{
		FS:                    coldFS,
		Clock:                 clk,
		SyncIO:                true,
		PromoteThresholdBytes: 16 << 10,
		MaxStagingBytes:       256 << 10,
	}
	cold, err := coldqueue.Open(cOpts)
	if err != nil {
		_ = w.Close()
		t.Fatalf("coldqueue.Open: %v", err)
	}
	coldIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/coldidx",
		FS:            coldIdxFS,
		MemTableBytes: 2 << 20,
	})
	if err != nil {
		_ = cold.Close()
		_ = w.Close()
		t.Fatalf("OpenPebbleColdIndex: %v", err)
	}
	sOpts := ShardOptions{
		ShardID:     1,
		VShard:      1,
		WAL:         w,
		Cold:        cold,
		ColdIndex:   coldIdx,
		Clock:       clk,
		AutoPersist: true,
		MaxKHot:     2,
		MinKHot:     1,
	}
	if customize != nil {
		customize(&sOpts)
	}
	sh, err := OpenShard(ctx, sOpts)
	if err != nil {
		_ = coldIdx.Close()
		_ = cold.Close()
		_ = w.Close()
		t.Fatalf("OpenShard: %v", err)
	}
	env := &shallowTestEnv{
		t:         t,
		clk:       clk,
		walFS:     walFS,
		coldFS:    coldFS,
		coldIdxFS: coldIdxFS,
		w:         w,
		cold:      cold,
		coldIdx:   coldIdx,
		sh:        sh,
		coldOpts:  cOpts,
		shOpts:    sOpts,
	}
	t.Cleanup(env.closeAll)
	return env
}

func (e *shallowTestEnv) closeAll() {
	if e.sh != nil {
		_ = e.sh.Close()
		e.sh = nil
	}
	if e.coldIdx != nil {
		_ = e.coldIdx.Close()
		e.coldIdx = nil
	}
	if e.cold != nil {
		_ = e.cold.Close()
		e.cold = nil
	}
	if e.w != nil {
		_ = e.w.Close()
		e.w = nil
	}
}

func (e *shallowTestEnv) crashAndReopen(ctx context.Context) {
	e.t.Helper()
	e.walFS.Crash(sim.PowerLossDropAll)
	e.coldFS.Crash(sim.PowerLossDropAll)

	if e.sh != nil {
		if tbl := e.sh.Table(); tbl != nil {
			_ = tbl.Close()
		}
		e.sh = nil
	}
	if e.coldIdx != nil {
		_ = e.coldIdx.Close()
		e.coldIdx = nil
	}
	e.cold = nil
	e.w = nil

	w, err := wal.Open(e.walFS, wal.WithClock(e.clk), wal.WithPerShardLSN(true))
	if err != nil {
		e.t.Fatalf("reopen wal.Open: %v", err)
	}
	cOpts := e.coldOpts
	cOpts.FS = e.coldFS
	cOpts.Clock = e.clk
	cold, err := coldqueue.Open(cOpts)
	if err != nil {
		_ = w.Close()
		e.t.Fatalf("reopen coldqueue.Open: %v", err)
	}
	coldIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/coldidx",
		FS:            e.coldIdxFS,
		MemTableBytes: 2 << 20,
	})
	if err != nil {
		_ = cold.Close()
		_ = w.Close()
		e.t.Fatalf("reopen OpenPebbleColdIndex: %v", err)
	}
	sOpts := e.shOpts
	sOpts.WAL = w
	sOpts.Cold = cold
	sOpts.ColdIndex = coldIdx
	sOpts.Clock = e.clk
	sh, err := OpenShard(ctx, sOpts)
	if err != nil {
		_ = coldIdx.Close()
		_ = cold.Close()
		_ = w.Close()
		e.t.Fatalf("reopen OpenShard: %v", err)
	}
	e.w = w
	e.cold = cold
	e.coldIdx = coldIdx
	e.sh = sh
}

func pointerTierAndBytes(tbl *Table, ptr queue.PointerKey) (ColdStorageTier, int64, int64, bool) {
	st := tbl.stripeOf(ptr)
	st.mu.Lock()
	defer st.mu.Unlock()
	ps := st.ptrs[ptr]
	if ps == nil {
		return ColdStorageTierNone, 0, 0, false
	}
	return ps.coldStorageTier, ps.shallowFIFOBytes, ps.coldCount, true
}

func drainPointerExactOrder(t *testing.T, ctx context.Context, tbl *Table, ptr queue.PointerKey) []queue.ClaimedItem {
	t.Helper()
	var out []queue.ClaimedItem
	for {
		resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:  ptr,
			MaxItems: 4,
			ClientID: "shallow-drain",
		})
		if err != nil {
			t.Fatalf("ClaimBatch: %v", err)
		}
		if len(resp.Items) == 0 {
			break
		}
		for _, it := range resp.Items {
			out = append(out, it)
			if err := tbl.AckLease(ctx, queue.AckLeaseReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: it.LeaseToken,
			}); err != nil {
				t.Fatalf("AckLease(%s): %v", it.ItemID, err)
			}
		}
	}
	for i := 1; i < len(out); i++ {
		if out[i].AtMS < out[i-1].AtMS ||
			(out[i].AtMS == out[i-1].AtMS && out[i].ItemIDHash.Less(out[i-1].ItemIDHash)) {
			t.Fatalf("claim order violated at %d: (%d,%x) after (%d,%x)",
				i, out[i].AtMS, out[i].ItemIDHash, out[i-1].AtMS, out[i-1].ItemIDHash)
		}
	}
	return out
}

func TestColdShallowFIFO_SpillRefillExactOrderAndZeroODirectBlocks(t *testing.T) {
	ctx := context.Background()
	env := openShallowTestEnv(t, 101, func(o *ShardOptions) {
		o.MaxKHot = 2
		o.MinKHot = 2
		o.ShallowColdMaxBytes = 32 << 10
	})
	tbl := env.sh.Table()
	ptr := makeScopedPtr(1, 2, 3, 4, 1, 11)
	now := env.clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)

	// Enqueue out-of-order and tied timestamps exceeding MaxKHot=2.
	atOffsets := []int64{50, 10, 30, 30, 20, 40, 10, 60, 25, 35}
	hashes := make([]queue.ItemKey, len(atOffsets))
	for i, off := range atOffsets {
		resp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			GroupID: gid,
			ItemID:  []byte(fmt.Sprintf("sh-item-%02d", i)),
			AtMS:    now + off,
			Payload: []byte(fmt.Sprintf("payload-%02d", i)),
		})
		if err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
		hashes[i] = resp.ItemIDHash
	}

	if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}

	// Spilled items must reside in Pebble 'q' with zero ODirect FIFO items.
	// Priority Flood Guard may keep up to 2*MaxKHot (4) earlier items in Hot.
	tier, shBytes, coldCnt, ok := pointerTierAndBytes(tbl, ptr)
	if !ok || tier != ColdStorageTierPebble || coldCnt < 6 || shBytes <= 0 {
		t.Fatalf("pointer state = (ok=%v tier=%d bytes=%d cold=%d), want Pebble with >=6 items", ok, tier, shBytes, coldCnt)
	}
	if cst := env.cold.Stats(); cst.LiveItems != 0 || cst.DedicatedBlocks != 0 || cst.SharedSlabBlocks != 0 {
		t.Fatalf("expected zero ODirect FIFO blocks/items for shallow partition, got %+v", cst)
	}
	if _, err := checkColdCopies(ctx, tbl); err != nil {
		t.Fatalf("checkColdCopies: %v", err)
	}

	// Verify GetItem, PeekPointer (full + keyset cursor), and InspectItem exact position.
	for i, h := range hashes {
		got, err := tbl.GetItem(ctx, h)
		if err != nil {
			t.Fatalf("GetItem(%d): %v", i, err)
		}
		if got.AtMS != now+atOffsets[i] {
			t.Fatalf("GetItem(%d) AtMS=%d, want %d", i, got.AtMS, now+atOffsets[i])
		}
	}

	peekAll, err := tbl.PeekPointer(ctx, queue.PeekPointerReq{Pointer: ptr, MaxItems: 32})
	if err != nil {
		t.Fatalf("PeekPointer: %v", err)
	}
	if len(peekAll) != len(atOffsets) {
		t.Fatalf("PeekPointer len=%d, want %d", len(peekAll), len(atOffsets))
	}
	// Verify paginated PeekPointer matches full PeekPointer identically.
	var paged []queue.StoredItem
	req := queue.PeekPointerReq{Pointer: ptr, MaxItems: 3}
	for {
		pg, err := tbl.PeekPointer(ctx, req)
		if err != nil {
			t.Fatalf("PeekPointer paged: %v", err)
		}
		if len(pg) == 0 {
			break
		}
		paged = append(paged, pg...)
		last := pg[len(pg)-1]
		req.HasAfterCursor = true
		req.AfterAtMS = last.AtMS
		req.AfterItemIDHash = last.ItemIDHash
	}
	if len(paged) != len(peekAll) {
		t.Fatalf("paged PeekPointer len=%d, want %d", len(paged), len(peekAll))
	}
	for i := range peekAll {
		if paged[i].ItemIDHash != peekAll[i].ItemIDHash {
			t.Fatalf("paged[%d]=%x != full[%d]=%x", i, paged[i].ItemIDHash, i, peekAll[i].ItemIDHash)
		}
		insp, err := tbl.InspectItem(ctx, peekAll[i].ItemIDHash)
		if err != nil {
			t.Fatalf("InspectItem(%d): %v", i, err)
		}
		if insp.Item.Location == queue.ItemLocCold {
			if insp.Position != int64(i) || !insp.PositionExact {
				t.Fatalf("InspectItem(%d) cold pos=(%d, exact=%v), want (%d, true)", i, insp.Position, insp.PositionExact, i)
			}
		}
	}

	// Drain all items and verify exact order, clean tier reset, and physical 'q' purge after checkpoint.
	env.clk.Advance(time.Second)
	drained := drainPointerExactOrder(t, ctx, tbl, ptr)
	if len(drained) != len(atOffsets) {
		t.Fatalf("drained %d items, want %d", len(drained), len(atOffsets))
	}
	for i := range drained {
		if drained[i].ItemIDHash != peekAll[i].ItemIDHash {
			t.Fatalf("drained[%d]=%x != peekAll[%d]=%x", i, drained[i].ItemIDHash, i, peekAll[i].ItemIDHash)
		}
	}
	if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("post-drain FlushAndCheckpoint: %v", err)
	}
	if st := tbl.Stats(); st.BacklogSize != 0 || st.ColdItemCount != 0 || st.HotItemCount != 0 {
		t.Fatalf("expected zeroed stats after drain, got %+v", st)
	}
	if tbl.shallowColdPtrCount.Load() != 0 {
		t.Fatalf("expected shallowColdPtrCount==0 after drain, got %d", tbl.shallowColdPtrCount.Load())
	}
	maxValid, aborted := tbl.coldIdxReadState()
	remQ, err := env.coldIdx.ScanShallowFIFO(ShallowFIFOScanOptions{
		PointerHash: ptr.PointerHash(),
		Lane:        coldqueue.LaneNormal,
		Limit:       16,
	}, maxValid, aborted)
	if err != nil || len(remQ) != 0 {
		t.Fatalf("expected empty 'q' after drain+checkpoint, got len=%d err=%v", len(remQ), err)
	}
}

func TestColdShallowFIFO_WhaleDirectBypassSkipsPebbleQueue(t *testing.T) {
	ctx := context.Background()
	env := openShallowTestEnv(t, 202, func(o *ShardOptions) {
		o.MaxKHot = 1
		o.MinKHot = 1
		o.ShallowColdMaxBytes = 4 << 10
	})
	tbl := env.sh.Table()
	ptr := makeScopedPtr(1, 2, 3, 4, 1, 22)
	now := env.clk.NowMS()
	gid := makeGroupIDWithTS(now, 2)

	// One single large payload (> 4 KiB threshold) on spill must bypass 'q' straight into ODirect.
	bigPayload := bytes.Repeat([]byte("W"), 6<<10)
	for i := range 4 {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			GroupID: gid,
			ItemID:  []byte(fmt.Sprintf("whale-%02d", i)),
			AtMS:    now + int64(i+1)*10,
			Payload: bigPayload,
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}
	if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}

	tier, shBytes, coldCnt, ok := pointerTierAndBytes(tbl, ptr)
	if !ok || tier != ColdStorageTierODirect || shBytes != 0 || coldCnt != 3 {
		t.Fatalf("whale pointer state = (ok=%v tier=%d bytes=%d cold=%d), want ODirect bytes=0 cold=3", ok, tier, shBytes, coldCnt)
	}
	if env.cold.Stats().LiveItems != 3 {
		t.Fatalf("expected 3 live items in ODirect, got %d", env.cold.Stats().LiveItems)
	}
	maxValid, aborted := tbl.coldIdxReadState()
	qItems, err := env.coldIdx.ScanShallowFIFO(ShallowFIFOScanOptions{
		PointerHash: ptr.PointerHash(),
		Lane:        coldqueue.LaneNormal,
		Limit:       16,
	}, maxValid, aborted)
	if err != nil || len(qItems) != 0 {
		t.Fatalf("whale bypass must write zero 'q' records, got len=%d err=%v", len(qItems), err)
	}
	if _, err := checkColdCopies(ctx, tbl); err != nil {
		t.Fatalf("checkColdCopies: %v", err)
	}

	env.clk.Advance(time.Second)
	drained := drainPointerExactOrder(t, ctx, tbl, ptr)
	if len(drained) != 4 {
		t.Fatalf("drained %d whale items, want 4", len(drained))
	}
}

func TestColdShallowFIFO_AtomicPromotionCrashBeforeAndAfterCheckpoint(t *testing.T) {
	ctx := context.Background()

	runPromotionCase := func(t *testing.T, seed uint64, commitC2 bool) {
		env := openShallowTestEnv(t, seed, func(o *ShardOptions) {
			o.MaxKHot = 2
			o.MinKHot = 2
			o.ShallowColdMaxBytes = 4 << 10
		})
		tbl := env.sh.Table()
		ptr := makeScopedPtr(1, 2, 3, 4, 1, 33)
		now := env.clk.NowMS()
		gid := makeGroupIDWithTS(now, 3)
		payload := bytes.Repeat([]byte("P"), 900)

		// Seed 5 items -> 2 hot, 3 in Pebble 'q' (~2.9 KiB < 4 KiB).
		var itemHashes []queue.ItemKey
		expectedIDs := make(map[string]int64)
		for i := range 5 {
			id := fmt.Sprintf("promo-base-%02d", i)
			at := now + int64((i+1)*10)
			resp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				GroupID: gid,
				ItemID:  []byte(id),
				AtMS:    at,
				Payload: payload,
			})
			if err != nil {
				t.Fatalf("Enqueue %s: %v", id, err)
			}
			itemHashes = append(itemHashes, resp.ItemIDHash)
			expectedIDs[id] = at
		}
		if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
			t.Fatalf("FlushAndCheckpoint C1: %v", err)
		}
		tier, _, _, _ := pointerTierAndBytes(tbl, ptr)
		if tier != ColdStorageTierPebble {
			t.Fatalf("expected ColdStorageTierPebble after C1, got %d", tier)
		}

		// Mutate one shallow item to a new AtMS, then enqueue 4 more items so
		// promotion crosses 4 KiB and migrates 'q' + new items into ODirect.
		newAt := now + 15
		if err := tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
			ItemIDHash:   itemHashes[3],
			HasAtMS:      true,
			NewAtMS:      newAt,
			UnleasedOnly: true,
		}); err != nil {
			t.Fatalf("MutateItemByID: %v", err)
		}
		expectedIDs["promo-base-03"] = newAt

		for i := range 4 {
			id := fmt.Sprintf("promo-over-%02d", i)
			at := now + 100 + int64(i*10)
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				GroupID: gid,
				ItemID:  []byte(id),
				AtMS:    at,
				Payload: payload,
			}); err != nil {
				t.Fatalf("Enqueue %s: %v", id, err)
			}
			expectedIDs[id] = at
		}

		tier, _, _, _ = pointerTierAndBytes(tbl, ptr)
		if tier != ColdStorageTierODirect {
			t.Fatalf("expected promotion to ColdStorageTierODirect, got %d", tier)
		}
		if _, err := checkColdCopies(ctx, tbl); err != nil {
			t.Fatalf("checkColdCopies after promotion: %v", err)
		}

		if commitC2 {
			if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
				t.Fatalf("FlushAndCheckpoint C2: %v", err)
			}
		}

		// Power loss + reopen.
		env.crashAndReopen(ctx)
		tbl2 := env.sh.Table()
		tier2, _, _, _ := pointerTierAndBytes(tbl2, ptr)
		if commitC2 && tier2 != ColdStorageTierODirect {
			t.Fatalf("after C2 crash reopen: tier=%d, want ODirect", tier2)
		}
		if _, err := checkColdCopies(ctx, tbl2); err != nil {
			t.Fatalf("checkColdCopies after reopen: %v", err)
		}

		env.clk.Advance(2 * time.Second)
		drained := drainPointerExactOrder(t, ctx, tbl2, ptr)
		if len(drained) != len(expectedIDs) {
			t.Fatalf("drained %d items after crash reopen, want %d", len(drained), len(expectedIDs))
		}
		seen := make(map[string]struct{}, len(drained))
		for _, it := range drained {
			id := string(it.ItemID)
			if _, dup := seen[id]; dup {
				t.Fatalf("duplicate item %s after promotion crash", id)
			}
			seen[id] = struct{}{}
			wantAt, ok := expectedIDs[id]
			if !ok || it.AtMS != wantAt {
				t.Fatalf("unexpected item %s AtMS=%d (want %d ok=%v)", id, it.AtMS, wantAt, ok)
			}
		}
		if st := tbl2.Stats(); st.BacklogSize != 0 || st.ColdItemCount != 0 {
			t.Fatalf("non-zero stats after drain: %+v", st)
		}
	}

	t.Run("CrashBeforeCheckpoint", func(t *testing.T) { runPromotionCase(t, 301, false) })
	t.Run("CrashAfterCheckpoint", func(t *testing.T) { runPromotionCase(t, 302, true) })
}

func TestColdShallowFIFO_CancelBulkCancelTrimDeadAndTombstoneGC(t *testing.T) {
	ctx := context.Background()
	env := openShallowTestEnv(t, 404, func(o *ShardOptions) {
		o.MaxKHot = 1
		o.MinKHot = 1
		o.ShallowColdMaxBytes = 32 << 10
	})
	tbl := env.sh.Table()
	now := env.clk.NowMS()

	pCancel := makeScopedPtr(1, 2, 3, 10, 1, 1)
	pBulk := makeScopedPtr(1, 2, 3, 20, 1, 1)
	pTrim := makeScopedPtr(1, 2, 3, 30, 1, 1)

	gidCancel := makeGroupIDWithTS(now, 1)
	gidBulkHit := makeGroupIDWithTS(now-10_000, 2)
	gidBulkKeep := makeGroupIDWithTS(now+10_000, 3)
	gidTrimKill := makeGroupIDWithTS(now, 4)
	gidTrimKeep := makeGroupIDWithTS(now, 5)

	for i := range 5 {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: pCancel, GroupID: gidCancel, ItemID: []byte(fmt.Sprintf("pc-%d", i)), AtMS: now + int64(i+1)*10, Payload: []byte("pc"),
		}); err != nil {
			t.Fatalf("Enqueue pCancel: %v", err)
		}
	}
	for i := range 4 {
		gid := gidBulkHit
		if i%2 == 1 {
			gid = gidBulkKeep
		}
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: pBulk, GroupID: gid, ItemID: []byte(fmt.Sprintf("pb-%d", i)), AtMS: now + int64(i+1)*10, Payload: []byte("pb"),
		}); err != nil {
			t.Fatalf("Enqueue pBulk: %v", err)
		}
	}
	var trimCancelItem queue.ItemKey
	for i := range 5 {
		gid := gidTrimKill
		if i == 0 || i == 4 {
			gid = gidTrimKeep
		}
		r, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: pTrim, GroupID: gid, ItemID: []byte(fmt.Sprintf("pt-%d", i)), AtMS: now + int64(i+1)*10, Payload: bytes.Repeat([]byte("t"), 128),
		})
		if err != nil {
			t.Fatalf("Enqueue pTrim: %v", err)
		}
		if i == 4 {
			trimCancelItem = r.ItemIDHash
		}
	}

	if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint initial: %v", err)
	}
	_, bytesBeforeTrim, _, _ := pointerTierAndBytes(tbl, pTrim)

	// 1. CancelPointer on pCancel retires all pre-cancel 'q' items.
	if err := tbl.CancelPointer(ctx, pCancel); err != nil {
		t.Fatalf("CancelPointer: %v", err)
	}

	// 2. BulkCancel hitting only gidBulkHit on pBulk.
	if err := tbl.BulkCancel(ctx, queue.BulkCancelReq{
		GroupScope: pBulk.Scope.L4,
		StartMS:    now - 15_000,
		EndMS:      now - 5_000,
	}); err != nil {
		t.Fatalf("BulkCancel: %v", err)
	}

	// 3. CancelGroup(gidTrimKill) + CancelItem(pt-4) on pTrim.
	if err := tbl.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gidTrimKill}); err != nil {
		t.Fatalf("CancelGroup: %v", err)
	}
	if err := tbl.CancelItem(ctx, queue.CancelItemReq{Pointer: pTrim, ItemIDHash: trimCancelItem, GroupID: gidTrimKeep}); err != nil {
		t.Fatalf("CancelItem: %v", err)
	}

	// Tombstone GC MUST NOT drop gidTrimKill's tombstone while pTrim's 'q' still has un-trimmed copies!
	highWALRetain := tbl.Stats().AppliedLSN + 100
	if gc := tbl.GCTombstones(0, highWALRetain, 0); gc != 0 {
		t.Fatalf("GCTombstones prematurely collected %d tombstones while un-trimmed shallow 'q' items exist", gc)
	}

	// MaintainCold trims pTrim's dead 'q' copies, reclaims shallowFIFOBytes, and drains pending ops.
	mStats, err := tbl.MaintainCold(ctx, env.clk.NowMS(), highWALRetain, 0)
	if err != nil {
		t.Fatalf("MaintainCold: %v", err)
	}
	if mStats.FIFOItemsTrimmed == 0 {
		t.Fatalf("expected MaintainCold to trim dead shallow FIFO items on pTrim, got 0")
	}
	_, bytesAfterTrim, coldAfterTrim, _ := pointerTierAndBytes(tbl, pTrim)
	if coldAfterTrim != 0 || bytesAfterTrim >= bytesBeforeTrim {
		t.Fatalf("expected pTrim shallow bytes reclaimed (before=%d after=%d cold=%d)", bytesBeforeTrim, bytesAfterTrim, coldAfterTrim)
	}

	if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint after cancels: %v", err)
	}
	if _, err := checkColdCopies(ctx, tbl); err != nil {
		t.Fatalf("checkColdCopies: %v", err)
	}

	// Drain all 3 pointers and verify exact surviving items.
	env.clk.Advance(time.Second)
	gotCancel := drainPointerExactOrder(t, ctx, tbl, pCancel)
	if len(gotCancel) != 0 {
		t.Fatalf("pCancel drained %d items, want 0", len(gotCancel))
	}
	gotBulk := drainPointerExactOrder(t, ctx, tbl, pBulk)
	if len(gotBulk) != 2 || string(gotBulk[0].ItemID) != "pb-1" || string(gotBulk[1].ItemID) != "pb-3" {
		t.Fatalf("pBulk drained %d items, want pb-1 & pb-3", len(gotBulk))
	}
	gotTrim := drainPointerExactOrder(t, ctx, tbl, pTrim)
	if len(gotTrim) != 1 || string(gotTrim[0].ItemID) != "pt-0" {
		t.Fatalf("pTrim drained %d items, want only pt-0", len(gotTrim))
	}

	// After drain + checkpoint + MaintainCold, tombstones must be reclaimable.
	if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("final FlushAndCheckpoint: %v", err)
	}
	if _, err := tbl.MaintainCold(ctx, env.clk.NowMS(), tbl.Stats().AppliedLSN+100, 0); err != nil {
		t.Fatalf("final MaintainCold: %v", err)
	}
	if st := tbl.Stats(); st.BacklogSize != 0 || st.ColdItemCount != 0 {
		t.Fatalf("expected zeroed stats after drain, got %+v", st)
	}
}

func TestColdShallowFIFO_ParkedBucketSpillsToZeroKHot(t *testing.T) {
	ctx := context.Background()
	env := openShallowTestEnv(t, 505, func(o *ShardOptions) {
		o.MaxKHot = 16
		o.MinKHot = 16
		o.ShallowColdMaxBytes = 32 << 10
	})
	tbl := env.sh.Table()
	ptrRun := makeScopedPtr(1, 2, 3, 4, 1, 51)
	ptrPark := makeScopedPtr(1, 2, 3, 4, 1, 52)
	now := env.clk.NowMS()
	gid := makeGroupIDWithTS(now, 5)

	for i := range 6 {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrRun, GroupID: gid, ItemID: []byte(fmt.Sprintf("run-%d", i)), AtMS: now + int64(i+1)*10, Payload: bytes.Repeat([]byte("r"), 512),
		}); err != nil {
			t.Fatalf("Enqueue run: %v", err)
		}
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrPark, GroupID: gid, ItemID: []byte(fmt.Sprintf("park-%d", i)), AtMS: now + int64(i+1)*10, Payload: bytes.Repeat([]byte("k"), 512),
		}); err != nil {
			t.Fatalf("Enqueue park: %v", err)
		}
	}
	arenaBeforePark := tbl.ArenaAllocatedBytes()

	// Parking ptrPark immediately spills its entire HeadWindow (K_hot=0) into Pebble 'q'.
	if err := tbl.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptrPark, TTLMS: 5_000}); err != nil {
		t.Fatalf("ParkBucket: %v", err)
	}
	if tbl.ArenaAllocatedBytes() >= arenaBeforePark {
		t.Fatalf("expected ArenaAllocatedBytes to drop after parking (before=%d after=%d)", arenaBeforePark, tbl.ArenaAllocatedBytes())
	}
	tier, shBytes, coldCnt, ok := pointerTierAndBytes(tbl, ptrPark)
	if !ok || tier != ColdStorageTierPebble || coldCnt != 6 || shBytes <= 0 {
		t.Fatalf("parked pointer state = (ok=%v tier=%d bytes=%d cold=%d), want Pebble with 6 items", ok, tier, shBytes, coldCnt)
	}
	if env.cold.Stats().LiveItems != 0 {
		t.Fatalf("expected zero ODirect items for shallow parked pointer, got %d", env.cold.Stats().LiveItems)
	}

	// Runnable pointer remains hot (within MaxKHot=16).
	if st := tbl.Stats(); st.HotItemCount != 6 || st.ColdItemCount != 6 {
		t.Fatalf("stats = (hot=%d cold=%d), want (6, 6)", st.HotItemCount, st.ColdItemCount)
	}

	// Unpark via WakeGroup and verify ClaimBatch refills and drains all 6 items cleanly.
	if err := tbl.WakeGroup(ctx, queue.WakeGroupReq{Pointer: &ptrPark}); err != nil {
		t.Fatalf("WakeGroup: %v", err)
	}
	env.clk.Advance(time.Second)
	drained := drainPointerExactOrder(t, ctx, tbl, ptrPark)
	if len(drained) != 6 {
		t.Fatalf("drained %d items after unpark, want 6", len(drained))
	}
	// Also test UnclaimAndPark spills the unclaimed item straight to K_hot=0.
	clm, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrRun, MaxItems: 1})
	if err != nil || len(clm.Items) != 1 {
		t.Fatalf("ClaimBatch ptrRun: len=%d err=%v", len(clm.Items), err)
	}
	if err := tbl.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
		Pointer:   ptrRun,
		Items:     []queue.AckLeaseReq{{ItemIDHash: clm.Items[0].ItemIDHash, LeaseToken: clm.Items[0].LeaseToken}},
		ParkTTLMS: 3_000,
	}); err != nil {
		t.Fatalf("UnclaimAndPark: %v", err)
	}
	tierRun, _, coldRun, _ := pointerTierAndBytes(tbl, ptrRun)
	if tierRun != ColdStorageTierPebble || coldRun != 6 {
		t.Fatalf("after UnclaimAndPark: tier=%d cold=%d, want Pebble cold=6", tierRun, coldRun)
	}
	if st := tbl.Stats(); st.HotItemCount != 0 {
		t.Fatalf("expected HotItemCount==0 when all pointers parked, got %d", st.HotItemCount)
	}
}

func TestColdShallowFIFO_SameAtMSMutateRespillConservation(t *testing.T) {
	ctx := context.Background()
	env := openShallowTestEnv(t, 606, func(o *ShardOptions) {
		o.MaxKHot = 1
		o.MinKHot = 1
		o.ShallowColdMaxBytes = 32 << 10
	})
	tbl := env.sh.Table()
	ptr := makeScopedPtr(1, 2, 3, 4, 1, 61)
	now := env.clk.NowMS()
	gid := makeGroupIDWithTS(now, 6)

	var hashes []queue.ItemKey
	for i := range 4 {
		r, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, GroupID: gid, ItemID: []byte(fmt.Sprintf("same-at-%d", i)), AtMS: now + int64(i+1)*10, Payload: []byte("same-at"),
		})
		if err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
		hashes = append(hashes, r.ItemIDHash)
	}

	// Mutate tail item hashes[3] with ResetAttempt (keeping identical AtMS ==
	// coldTailMaxAtMS so FlushAndCheckpoint immediately re-spills it onto its
	// existing 'q' slot) and re-spill 3 times.
	for round := range 3 {
		if err := tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
			ItemIDHash:   hashes[3],
			ResetAttempt: true,
			UnleasedOnly: true,
		}); err != nil {
			t.Fatalf("round %d MutateItemByID: %v", round, err)
		}
		if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
			t.Fatalf("round %d FlushAndCheckpoint: %v", round, err)
		}
		if _, err := checkColdCopies(ctx, tbl); err != nil {
			t.Fatalf("round %d checkColdCopies: %v", round, err)
		}
		if st := tbl.Stats(); st.BacklogSize != 4 || st.HotItemCount != 1 || st.ColdItemCount != 3 {
			t.Fatalf("round %d counter drift: %+v", round, st)
		}
	}

	env.clk.Advance(time.Second)
	drained := drainPointerExactOrder(t, ctx, tbl, ptr)
	if len(drained) != 4 {
		t.Fatalf("drained %d, want 4", len(drained))
	}
	if st := tbl.Stats(); st.BacklogSize != 0 || st.ColdItemCount != 0 {
		t.Fatalf("non-zero quiescence stats: %+v", st)
	}
}

func TestColdShallowFIFO_RestoreRejectsMissingOrMismatchedAuxIndex(t *testing.T) {
	ctx := context.Background()
	env := openShallowTestEnv(t, 707, func(o *ShardOptions) {
		o.MaxKHot = 1
		o.MinKHot = 1
		o.ShallowColdMaxBytes = 32 << 10
	})
	tbl := env.sh.Table()
	ptr := makeScopedPtr(1, 2, 3, 4, 1, 71)
	now := env.clk.NowMS()
	gid := makeGroupIDWithTS(now, 7)

	for i := range 4 {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, GroupID: gid, ItemID: []byte(fmt.Sprintf("aux-%d", i)), AtMS: now + int64(i+1)*10, Payload: []byte("aux"),
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}
	ckpt, wrote, err := tbl.SpillAndCheckpoint(ctx, tbl.Stats().AppliedLSN)
	if err != nil || !wrote {
		t.Fatalf("SpillAndCheckpoint: wrote=%v err=%v", wrote, err)
	}
	snap, err := decodeCheckpointPayload(ckpt.Payload)
	if err != nil {
		t.Fatalf("decodeCheckpointPayload: %v", err)
	}

	openRestoreTable := func(idx ColdIndex) *Table {
		t.Helper()
		ll := NewLocalLog()
		rt, err := NewTable(TableOptions{
			VShard:           1,
			Log:              ll,
			Clock:            env.clk,
			Cold:             nil,
			ColdIndex:        idx,
			LeaseTokenPrefix: queue.LeaseTokenPrefixForShard(1),
		})
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}
		t.Cleanup(func() { _ = rt.Close() })
		return rt
	}

	// 1. Nil ColdIndex must be rejected.
	if err := openRestoreTable(nil).RestoreFromCheckpoint(ckpt); !errors.Is(err, errBadCheckpoint) {
		t.Fatalf("restore with nil ColdIndex: got %v, want errBadCheckpoint", err)
	}

	// 2. Empty ColdIndex missing durable cut binding must be rejected.
	emptyIdx := NewMemColdIndex()
	defer func() { _ = emptyIdx.Close() }()
	if err := openRestoreTable(emptyIdx).RestoreFromCheckpoint(ckpt); !errors.Is(err, errBadCheckpoint) {
		t.Fatalf("restore with empty ColdIndex: got %v, want errBadCheckpoint", err)
	}

	// 3. Forged cut binding with zero live 'q' records must be rejected.
	forgedIdx := NewMemColdIndex()
	defer func() { _ = forgedIdx.Close() }()
	if err := forgedIdx.RecordCheckpointCut(ColdCheckpointCutBinding{
		CutEpoch:             snap.ColdIdxCommittedEpoch,
		CheckpointLSN:        ckpt.CheckpointLSN,
		ShallowFIFOPtrCount:  1,
		ShallowFIFOItemCount: 3,
	}); err != nil {
		t.Fatalf("RecordCheckpointCut forged: %v", err)
	}
	if err := openRestoreTable(forgedIdx).RestoreFromCheckpoint(ckpt); !errors.Is(err, errBadCheckpoint) {
		t.Fatalf("restore with forged empty 'q' ColdIndex: got %v, want errBadCheckpoint", err)
	}

	// 4. Matching PebbleColdIndex must succeed.
	if err := openRestoreTable(env.coldIdx).RestoreFromCheckpoint(ckpt); err != nil {
		t.Fatalf("restore with matching ColdIndex: %v", err)
	}
}

func TestColdShallowFIFO_StormModePromoteRespectsSingleTier(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC))
	coldFS := sim.NewSimFS(sim.NewRand(808))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	coldIdxFS := vfs.NewMem()

	cold, err := coldqueue.Open(coldqueue.Options{
		FS:                    coldFS,
		Clock:                 clk,
		SyncIO:                true,
		PromoteThresholdBytes: 16 << 10,
		MaxStagingBytes:       256 << 10,
		StormThresholdBytes:   2 << 10,
	})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = cold.Close() }()
	coldIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: "/coldidx", FS: coldIdxFS, MemTableBytes: 2 << 20})
	if err != nil {
		t.Fatalf("OpenPebbleColdIndex: %v", err)
	}
	defer func() { _ = coldIdx.Close() }()

	ll := NewLocalLog()
	ll.AutoCommit = true
	ll.AutoPersist = true
	tbl, err := NewTable(TableOptions{
		VShard:              1,
		Log:                 ll,
		Clock:               clk,
		Cold:                cold,
		ColdIndex:           coldIdx,
		MaxKHot:             2,
		MinKHot:             2,
		ShallowColdMaxBytes: 3 << 10,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	ll.BindTable(tbl)

	ptrStay := makeScopedPtr(1, 2, 3, 4, 1, 81)
	ptrPromote := makeScopedPtr(1, 2, 3, 4, 1, 82)
	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 8)

	// Seed 3 immediate items on each pointer -> 1 shallow 'q' item each.
	for i := range 3 {
		for _, ptr := range []queue.PointerKey{ptrStay, ptrPromote} {
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr, GroupID: gid, ItemID: []byte(fmt.Sprintf("imm-%x-%d", ptr.KeyHash, i)), AtMS: now + int64(i+1)*10, Payload: bytes.Repeat([]byte("i"), 256),
			}); err != nil {
				t.Fatalf("Enqueue imm: %v", err)
			}
		}
	}
	// Seed far-future wheel items that trigger storm mode:
	// ptrStay stays under 3 KiB; ptrPromote crosses 3 KiB and promotes 'q' -> ODirect.
	for i := range 4 {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrStay, GroupID: gid, ItemID: []byte(fmt.Sprintf("w-stay-%d", i)), AtMS: now + 120_000 + int64(i)*10, Payload: bytes.Repeat([]byte("s"), 200),
		}); err != nil {
			t.Fatalf("Enqueue w-stay: %v", err)
		}
	}
	for i := range 8 {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrPromote, GroupID: gid, ItemID: []byte(fmt.Sprintf("w-promo-%d", i)), AtMS: now + 120_000 + int64(i)*10, Payload: bytes.Repeat([]byte("p"), 512),
		}); err != nil {
			t.Fatalf("Enqueue w-promo: %v", err)
		}
	}
	if _, wrote, err := tbl.SpillAndCheckpoint(ctx, ll.LastLSN()); err != nil || !wrote {
		t.Fatalf("SpillAndCheckpoint: wrote=%v err=%v", wrote, err)
	}

	clk.Advance(3 * time.Minute)
	if _, err := tbl.PromoteDue(ctx, clk.NowMS()); err != nil {
		t.Fatalf("PromoteDue storm: %v", err)
	}
	if _, err := checkColdCopies(ctx, tbl); err != nil {
		t.Fatalf("checkColdCopies after storm PromoteDue: %v", err)
	}
	tierStay, _, _, _ := pointerTierAndBytes(tbl, ptrStay)
	tierPromo, _, _, _ := pointerTierAndBytes(tbl, ptrPromote)
	if tierStay != ColdStorageTierPebble {
		t.Fatalf("ptrStay tier=%d, want Pebble", tierStay)
	}
	if tierPromo != ColdStorageTierODirect {
		t.Fatalf("ptrPromote tier=%d, want ODirect", tierPromo)
	}

	gotStay := drainPointerExactOrder(t, ctx, tbl, ptrStay)
	gotPromo := drainPointerExactOrder(t, ctx, tbl, ptrPromote)
	if len(gotStay) != 7 || len(gotPromo) != 11 {
		t.Fatalf("drained stay=%d promo=%d, want (7, 11)", len(gotStay), len(gotPromo))
	}
	if st := tbl.Stats(); st.BacklogSize != 0 || st.ColdItemCount != 0 {
		t.Fatalf("expected zeroed stats, got %+v", st)
	}
}

func TestColdShallowFIFO_CatchupSnapshotInstall(t *testing.T) {
	ctx := context.Background()
	leader := openShallowTestEnv(t, 909, func(o *ShardOptions) {
		o.MaxKHot = 1
		o.MinKHot = 1
		o.ShallowColdMaxBytes = 32 << 10
	})
	tbl := leader.sh.Table()
	ptr := makeScopedPtr(1, 2, 3, 4, 1, 91)
	now := leader.clk.NowMS()
	gid := makeGroupIDWithTS(now, 9)

	for i := range 6 {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, GroupID: gid, ItemID: []byte(fmt.Sprintf("snap-%02d", i)), AtMS: now + int64(i+1)*10, Payload: []byte("snap-payload"),
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}

	if _, err := leader.sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}
	pinID, snapLSN, files, unpin, err := leader.sh.PinSnapshotWithHandle(tbl.Stats().AppliedLSN)
	if err != nil {
		t.Fatalf("PinSnapshotWithHandle: %v", err)
	}
	defer unpin()

	// Install the 2-family snapshot onto a fresh fenced follower shard.
	follower := openShallowTestEnv(t, 950, func(o *ShardOptions) {
		o.StartFenced = true
		o.MaxKHot = 1
		o.MinKHot = 1
		o.ShallowColdMaxBytes = 32 << 10
	})
	if err := follower.sh.WipeForInstall(); err != nil {
		t.Fatalf("WipeForInstall: %v", err)
	}
	chunkBuf := make([]byte, 64<<10)
	for _, f := range files {
		var off int64
		for off < f.Size {
			n, rErr := leader.sh.ReadSnapshotChunkForPin(pinID, f.Family, f.Name, off, chunkBuf)
			if rErr != nil && !errors.Is(rErr, io.EOF) {
				t.Fatalf("ReadSnapshotChunkForPin(%s): %v", f.Name, rErr)
			}
			if n > 0 {
				if wErr := follower.sh.WriteSnapshotChunk(f.Family, f.Name, off, chunkBuf[:n]); wErr != nil {
					t.Fatalf("WriteSnapshotChunk(%s): %v", f.Name, wErr)
				}
				off += int64(n)
			}
			if errors.Is(rErr, io.EOF) || n == 0 {
				break
			}
		}
		if fErr := follower.sh.FinalizeSnapshotFile(f.Family, f.Name, f.Checksum); fErr != nil {
			t.Fatalf("FinalizeSnapshotFile(%s): %v", f.Name, fErr)
		}
	}
	if err := follower.sh.ResetFromSnapshot(ctx, 1, snapLSN, 0x1234); err != nil {
		t.Fatalf("ResetFromSnapshot: %v", err)
	}
	follower.sh.Unfence(1)

	ftbl := follower.sh.Table()
	tier, _, coldCnt, ok := pointerTierAndBytes(ftbl, ptr)
	if !ok || tier != ColdStorageTierPebble || coldCnt != 5 {
		t.Fatalf("follower pointer state = (ok=%v tier=%d cold=%d), want Pebble cold=5", ok, tier, coldCnt)
	}
	if _, err := checkColdCopies(ctx, ftbl); err != nil {
		t.Fatalf("follower checkColdCopies: %v", err)
	}
	follower.clk.Advance(time.Second)
	drained := drainPointerExactOrder(t, ctx, ftbl, ptr)
	if len(drained) != 6 {
		t.Fatalf("follower drained %d items, want 6", len(drained))
	}
}

func BenchmarkColdShallowFIFO_ManyShallowPartitions(b *testing.B) {
	ctx := context.Background()
	const (
		numPartitions = 2048
		itemsPerPtr   = 8
	)
	payload := bytes.Repeat([]byte("b"), 256)

	for _, disableShallow := range []bool{true, false} {
		name := "ShallowEnabled"
		if disableShallow {
			name = "ODirectOnly"
		}
		b.Run(name, func(b *testing.B) {
			var lastLiveBlocks, lastBytesWritten int64
			for range b.N {
				b.StopTimer()
				env := openShallowTestEnv(b, 1001, func(o *ShardOptions) {
					o.MaxKHot = 2
					o.MinKHot = 2
					o.DisableShallowColdFIFO = disableShallow
					o.ShallowColdMaxBytes = DefaultShallowColdMaxBytes
				})
				tbl := env.sh.Table()
				now := env.clk.NowMS()
				gid := makeGroupIDWithTS(now, 1)

				b.StartTimer()
				for p := range numPartitions {
					ptr := makeScopedPtr(1, 2, 3, byte(p/64+1), 1, uint64(p+1))
					for i := range itemsPerPtr {
						if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
							Pointer: ptr,
							GroupID: gid,
							ItemID:  []byte(fmt.Sprintf("p%d-i%d", p, i)),
							AtMS:    now + int64(i+1)*10,
							Payload: payload,
						}); err != nil {
							b.Fatalf("Enqueue: %v", err)
						}
					}
				}
				if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
					b.Fatalf("FlushAndCheckpoint: %v", err)
				}
				b.StopTimer()

				cst := env.cold.Stats()
				lastLiveBlocks = int64(cst.LiveBlocks)
				lastBytesWritten = cst.BytesWritten
				env.closeAll()
			}
			b.ReportMetric(float64(lastLiveBlocks), "odirect_live_blocks")
			b.ReportMetric(float64(lastBytesWritten), "odirect_bytes_written")
		})
	}
}

func BenchmarkColdShallowFIFO_WhaleBypass(b *testing.B) {
	ctx := context.Background()
	const whaleItems = 256
	payload := bytes.Repeat([]byte("w"), 4<<10)

	var lastQCount int64
	for range b.N {
		b.StopTimer()
		env := openShallowTestEnv(b, 2002, func(o *ShardOptions) {
			o.MaxKHot = 2
			o.MinKHot = 2
			o.ShallowColdMaxBytes = DefaultShallowColdMaxBytes
		})
		tbl := env.sh.Table()
		ptr := makeScopedPtr(1, 2, 3, 4, 1, 999)
		now := env.clk.NowMS()
		gid := makeGroupIDWithTS(now, 2)

		b.StartTimer()
		for i := range whaleItems {
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				GroupID: gid,
				ItemID:  []byte(fmt.Sprintf("whale-%04d", i)),
				AtMS:    now + int64(i+1)*10,
				Payload: payload,
			}); err != nil {
				b.Fatalf("Enqueue: %v", err)
			}
		}
		if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
			b.Fatalf("FlushAndCheckpoint: %v", err)
		}
		b.StopTimer()

		maxValid, aborted := tbl.coldIdxReadState()
		qItems, _ := env.coldIdx.ScanShallowFIFO(ShallowFIFOScanOptions{
			PointerHash: ptr.PointerHash(),
			Lane:        coldqueue.LaneNormal,
			Limit:       math.MaxInt,
		}, maxValid, aborted)
		lastQCount = int64(len(qItems))
		env.closeAll()
	}
	b.ReportMetric(float64(lastQCount), "pebble_q_items")
}

func TestColdShallowFIFO_CancelPointerRaceWithPostCancelSpillAndRefill(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 10, 3, 0, 0, 0, 0, time.UTC))
	coldFS := sim.NewSimFS(sim.NewRand(1101))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	cold, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = cold.Close() }()
	coldIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: "/coldidx", FS: vfs.NewMem(), MemTableBytes: 1 << 20})
	if err != nil {
		t.Fatalf("OpenPebbleColdIndex: %v", err)
	}
	defer func() { _ = coldIdx.Close() }()

	ll := NewLocalLog()
	ll.AutoCommit = true
	ll.AutoPersist = true
	tbl, err := NewTable(TableOptions{
		VShard:              1,
		Log:                 ll,
		Clock:               clk,
		Cold:                cold,
		ColdIndex:           coldIdx,
		MaxKHot:             1,
		MinKHot:             1,
		ShallowColdMaxBytes: 32 << 10,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	ll.BindTable(tbl)

	ptr := makeScopedPtr(1, 2, 3, 4, 1, 111)
	now := clk.NowMS()
	gidOld := makeGroupIDWithTS(now, 1)

	// Seed 6 items -> 1 hot, 5 in Pebble 'q'.
	for i := range 6 {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, GroupID: gidOld, ItemID: []byte(fmt.Sprintf("pre-%02d", i)), AtMS: now + int64(i+1)*10, Payload: []byte("pre"),
		}); err != nil {
			t.Fatalf("Enqueue pre-%d: %v", i, err)
		}
	}
	if _, wrote, err := tbl.SpillAndCheckpoint(ctx, tbl.Stats().AppliedLSN); err != nil || !wrote {
		t.Fatalf("SpillAndCheckpoint pre: wrote=%v err=%v", wrote, err)
	}

	// lock coldGateMu while applying CancelPointer so the 5 pre-cancel 'q'
	// records remain in Pebble 'q' (un-drained coldOpDropPtr), then write 2
	// post-cancel items (EnqueueLSN > cancelLSN) directly into 'q' and set
	// ps.coldCount = 2. Verify popShallowFIFOForRefillUnderColdGateLocked
	// retires all 5 pre-cancel records WITHOUT counting them in consumedCount
	// or double-decrementing ps.coldCount, leaving post-02 intact!
	tbl.coldGateMu.Lock()
	if err := tbl.CancelPointer(ctx, ptr); err != nil {
		tbl.coldGateMu.Unlock()
		t.Fatalf("CancelPointer: %v", err)
	}
	cancelLSN := tbl.Stats().AppliedLSN
	gidNew := makeGroupIDWithTS(now+1000, 2)
	postItems := make([]coldqueue.ColdItem, 2)
	for i := range 2 {
		id := []byte(fmt.Sprintf("post-%02d", i))
		enqLSN := cancelLSN + uint64(i+1)
		postItems[i] = coldqueue.ColdItem{
			ItemIDHash:  queue.HashItemID(id),
			GroupID:     gidNew,
			PointerHash: ptr.PointerHash(),
			AtMS:        now + 200 + int64(i)*10,
			EnqueueLSN:  enqLSN,
			LastMutLSN:  enqLSN,
			ItemID:      id,
			Payload:     []byte("post"),
		}
	}
	wRes, wErr := tbl.writeShallowSpillUnderColdGateLocked(ptr.PointerHash(), postItems, false)
	if wErr != nil {
		tbl.coldGateMu.Unlock()
		t.Fatalf("writeShallowSpillUnderColdGateLocked: %v", wErr)
	}
	st := tbl.stripeOf(ptr)
	st.mu.Lock()
	ps := tbl.getOrCreatePointerLocked(st, ptr)
	ps.coldCount = 2
	ps.setColdStorageTierLocked(tbl, ColdStorageTierPebble)
	ps.shallowFIFOBytes = wRes.addedBytes
	ps.hw.coldFloorMS = postItems[0].AtMS
	tbl.coldItemCount.Add(2)
	tbl.backlogSize.Add(2)
	st.mu.Unlock()

	popRes, pErr := tbl.popShallowFIFOForRefillUnderColdGateLocked(ptr, 1, 16<<20)
	if pErr != nil {
		tbl.coldGateMu.Unlock()
		t.Fatalf("popShallowFIFOForRefillUnderColdGateLocked: %v", pErr)
	}
	if len(popRes.popped) != 1 || string(popRes.popped[0].ItemID) != "post-00" || popRes.consumedCount != 1 || popRes.shallowEmpty {
		tbl.coldGateMu.Unlock()
		t.Fatalf("unexpected shallow pop with pre-cancel records: popped=%d consumed=%d empty=%v",
			len(popRes.popped), popRes.consumedCount, popRes.shallowEmpty)
	}
	// Apply the exact refill count decrement and verify post-01 remains counted and readable in 'q'.
	st.mu.Lock()
	tbl.decPointerColdCountLocked(ps, popRes.consumedCount, 0, true)
	ps.shallowFIFOBytes = max(int64(0), ps.shallowFIFOBytes-popRes.consumedBytes)
	ps.hw.coldFloorMS = popRes.newFloorMS
	remCount := ps.coldCount
	remTier := ps.coldStorageTier
	st.mu.Unlock()
	tbl.coldGateMu.Unlock()

	if remCount != 1 || remTier != ColdStorageTierPebble {
		t.Fatalf("after 1st pop past 5 pre-cancel records: coldCount=%d tier=%d, want (1, Pebble)", remCount, remTier)
	}
	got2, err := tbl.GetItem(ctx, postItems[1].ItemIDHash)
	if err != nil || string(got2.ItemID) != "post-01" {
		t.Fatalf("post-01 orphaned after 1st pop: got=%q err=%v", got2.ItemID, err)
	}
}

func TestColdShallowFIFO_MaintainColdClampsTombstoneBarrierToAppliedLSN(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 10, 3, 0, 0, 0, 0, time.UTC))
	coldFS := sim.NewSimFS(sim.NewRand(1201))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	cold, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = cold.Close() }()
	coldIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: "/coldidx", FS: vfs.NewMem(), MemTableBytes: 1 << 20})
	if err != nil {
		t.Fatalf("OpenPebbleColdIndex: %v", err)
	}
	defer func() { _ = coldIdx.Close() }()

	ll := NewLocalLog()
	ll.AutoCommit = true
	ll.AutoPersist = true
	tbl, err := NewTable(TableOptions{
		VShard:              1,
		Log:                 ll,
		Clock:               clk,
		Cold:                cold,
		ColdIndex:           coldIdx,
		MaxKHot:             1,
		MinKHot:             1,
		ShallowColdMaxBytes: 32 << 10,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	ll.BindTable(tbl)

	ptr := makeScopedPtr(1, 2, 3, 4, 1, 121)
	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 12)
	var cancelKey queue.ItemKey
	for i := range 3 {
		r, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, GroupID: gid, ItemID: []byte(fmt.Sprintf("clamp-%d", i)), AtMS: now + int64(i+1)*10, Payload: []byte("c"),
		})
		if err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
		if i == 1 {
			cancelKey = r.ItemIDHash
		}
	}
	appliedBefore := tbl.Stats().AppliedLSN

	// Advance persistedCommitLSN far ahead of appliedLSN (as in DeferApply/follower
	// lag) and run MaintainCold: shallowTombSafeLSN must clamp to appliedBefore+1,
	// NOT persistedCommitLSN+1.
	tbl.SetPersistedCommitLSN(appliedBefore + 50)
	if _, err := tbl.MaintainCold(ctx, now, appliedBefore+100, 0); err != nil {
		t.Fatalf("MaintainCold: %v", err)
	}

	// Now apply CancelItem at LSN = appliedBefore+1 (<= persistedCommitLSN):
	// GCTombstones MUST preserve this tombstone while clamp-1 is still in 'q'.
	if err := tbl.CancelItem(ctx, queue.CancelItemReq{Pointer: ptr, ItemIDHash: cancelKey, GroupID: gid}); err != nil {
		t.Fatalf("CancelItem: %v", err)
	}
	if gc := tbl.GCTombstones(0, appliedBefore+100, 0); gc != 0 {
		t.Fatalf("GCTombstones dropped %d tombstones needed by 'q' item after persisted>applied MaintainCold", gc)
	}

	clk.Advance(time.Second)
	drained := drainPointerExactOrder(t, ctx, tbl, ptr)
	if len(drained) != 2 {
		t.Fatalf("drained %d items, want 2 (canceled item resurrected)", len(drained))
	}
	for _, it := range drained {
		if it.ItemIDHash == cancelKey {
			t.Fatalf("canceled item %s was resurrected!", it.ItemID)
		}
	}
}

func TestColdShallowFIFO_RefillPastLargeDeadPrefixMaintainsOrder(t *testing.T) {
	ctx := context.Background()
	env := openShallowTestEnv(t, 1301, func(o *ShardOptions) {
		o.MaxKHot = 10
		o.MinKHot = 10
		o.ShallowColdMaxBytes = 64 << 10
	})
	tbl := env.sh.Table()
	ptr := makeScopedPtr(1, 2, 3, 4, 1, 131)
	now := env.clk.NowMS()
	gidDead := makeGroupIDWithTS(now, 13)
	gidLive := makeGroupIDWithTS(now, 14)

	// Enqueue 60 items at AtMS=now+1..60, 6 live items at now+100..105, and 10
	// later items at now+1000..1009, then park & wake (or spill) so all 60 dead +
	// 6 early live items sit in 'q' ahead of the 10 later hot items.
	for i := range 60 {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, GroupID: gidDead, ItemID: []byte(fmt.Sprintf("dead-%02d", i)), AtMS: now + int64(i+1), Payload: []byte("d"),
		}); err != nil {
			t.Fatalf("Enqueue dead-%d: %v", i, err)
		}
	}
	for i := range 6 {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, GroupID: gidLive, ItemID: []byte(fmt.Sprintf("early-%02d", i)), AtMS: now + 100 + int64(i), Payload: []byte("e"),
		}); err != nil {
			t.Fatalf("Enqueue early-%d: %v", i, err)
		}
	}
	// Park to flush all 66 items into Pebble 'q', then wake, then enqueue 6 later items into Hot.
	if err := tbl.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptr, TTLMS: 1000}); err != nil {
		t.Fatalf("ParkBucket: %v", err)
	}
	if err := tbl.WakeGroup(ctx, queue.WakeGroupReq{Pointer: &ptr}); err != nil {
		t.Fatalf("WakeGroup: %v", err)
	}
	for i := range 6 {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, GroupID: gidLive, ItemID: []byte(fmt.Sprintf("late-%02d", i)), AtMS: now + 1000 + int64(i), Payload: []byte("l"),
		}); err != nil {
			t.Fatalf("Enqueue late-%d: %v", i, err)
		}
	}
	// Cancel all 60 dead items in 'q' via CancelGroup (without trimming yet).
	if err := tbl.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gidDead}); err != nil {
		t.Fatalf("CancelGroup: %v", err)
	}

	env.clk.Advance(5 * time.Second)
	resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 10})
	if err != nil {
		t.Fatalf("ClaimBatch: %v", err)
	}
	if len(resp.Items) != 10 {
		t.Fatalf("ClaimBatch len=%d, want 10", len(resp.Items))
	}
	// First 6 claimed items MUST be all 6 early-00..early-05 (AtMS=now+100..105),
	// followed by late-00..late-03 (AtMS=now+1000..1003).
	for i := range 6 {
		wantID := fmt.Sprintf("early-%02d", i)
		if string(resp.Items[i].ItemID) != wantID {
			t.Fatalf("claim[%d]=%s (AtMS=%d), want %s (refill terminated early on dead prefix)", i, resp.Items[i].ItemID, resp.Items[i].AtMS, wantID)
		}
	}
	for i := 6; i < 10; i++ {
		wantID := fmt.Sprintf("late-%02d", i-6)
		if string(resp.Items[i].ItemID) != wantID {
			t.Fatalf("claim[%d]=%s, want %s", i, resp.Items[i].ItemID, wantID)
		}
	}
}

func TestColdShallowFIFO_ReopenWithShallowDisabledPromotesExistingQueue(t *testing.T) {
	ctx := context.Background()
	env := openShallowTestEnv(t, 1401, func(o *ShardOptions) {
		o.MaxKHot = 1
		o.MinKHot = 1
		o.ShallowColdMaxBytes = 32 << 10
	})
	tbl := env.sh.Table()
	ptr := makeScopedPtr(1, 2, 3, 4, 1, 141)
	now := env.clk.NowMS()
	gid := makeGroupIDWithTS(now, 14)

	for i := range 4 {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, GroupID: gid, ItemID: []byte(fmt.Sprintf("pre-dis-%d", i)), AtMS: now + int64(i+1)*10, Payload: []byte("d"),
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}
	if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}

	// Reopen the shard with DisableShallowColdFIFO: true.
	env.shOpts.DisableShallowColdFIFO = true
	env.crashAndReopen(ctx)
	tbl2 := env.sh.Table()

	// Enqueue 3 more items -> must promote existing 'q' + new items to ODirect
	// without orphaning pre-dis-1..3!
	for i := range 3 {
		if _, err := tbl2.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, GroupID: gid, ItemID: []byte(fmt.Sprintf("post-dis-%d", i)), AtMS: now + 100 + int64(i)*10, Payload: []byte("d"),
		}); err != nil {
			t.Fatalf("post-disable Enqueue %d: %v", i, err)
		}
	}
	if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("post-disable FlushAndCheckpoint: %v", err)
	}
	tier, _, _, _ := pointerTierAndBytes(tbl2, ptr)
	if tier != ColdStorageTierODirect {
		t.Fatalf("expected promotion to ODirect after reopen with DisableShallowColdFIFO, got tier=%d", tier)
	}
	if _, err := checkColdCopies(ctx, tbl2); err != nil {
		t.Fatalf("checkColdCopies: %v", err)
	}
	env.clk.Advance(time.Second)
	drained := drainPointerExactOrder(t, ctx, tbl2, ptr)
	if len(drained) != 7 {
		t.Fatalf("drained %d items, want 7 (existing 'q' items lost on DisableShallowColdFIFO reopen)", len(drained))
	}
	if st := tbl2.Stats(); st.BacklogSize != 0 || st.ColdItemCount != 0 {
		t.Fatalf("counter drift after drain: %+v", st)
	}
}

func TestColdShallowFIFO_InspectItemMutatedPositionIgnoresStaleCopy(t *testing.T) {
	ctx := context.Background()
	env := openShallowTestEnv(t, 1501, func(o *ShardOptions) {
		o.MaxKHot = 1
		o.MinKHot = 1
		o.ShallowColdMaxBytes = 32 << 10
	})
	tbl := env.sh.Table()
	ptr := makeScopedPtr(1, 2, 3, 4, 1, 151)
	now := env.clk.NowMS()
	gid := makeGroupIDWithTS(now, 15)

	// Enqueue 5 items: h[0] at +5 (hot), h[1..4] at +10, +20, +30, +40 (all in 'q').
	var hashes []queue.ItemKey
	for i, off := range []int64{5, 10, 20, 30, 40} {
		r, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, GroupID: gid, ItemID: []byte(fmt.Sprintf("insp-%d", i)), AtMS: now + off, Payload: []byte("p"),
		})
		if err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
		hashes = append(hashes, r.ItemIDHash)
	}
	if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}

	// Reschedule h[1] from +10 -> +50 (tail!) and spill it back into 'q'.
	// Now 'q' has stale dead copy of h[1] at +10 AND live copy of h[1] at +50.
	if err := tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
		ItemIDHash:   hashes[1],
		HasAtMS:      true,
		NewAtMS:      now + 50,
		UnleasedOnly: true,
	}); err != nil {
		t.Fatalf("MutateItemByID: %v", err)
	}
	if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint after mutate: %v", err)
	}

	insp, err := tbl.InspectItem(ctx, hashes[1])
	if err != nil {
		t.Fatalf("InspectItem(mutated): %v", err)
	}
	// Live order is h[0](+5 hot), h[2](+20), h[3](+30), h[4](+40), h[1](+50) -> position 4!
	if insp.Position != 4 || !insp.PositionExact {
		t.Fatalf("InspectItem(mutated) pos=(%d, exact=%v), want (4, true)", insp.Position, insp.PositionExact)
	}
}

// Verifies that GCTombstones uses max(maxDeadLSN, commitLSN) for superseded
// entries so a replicated cold claim recorded via AddSupersededAt(k, lsn-1, lsn)
// is never GC'd after MaintainCold advances shallowTombSafeLSN to lsn while
// persistedCommitLSN was still lsn-1.
func TestColdShallowFIFO_SupersededGCRespectsCommitLSN(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC))
	coldFS := sim.NewSimFS(sim.NewRand(1601))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	cold, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = cold.Close() }()
	coldIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/superseded-gc-commitlsn",
		FS:            vfs.NewMem(),
		MemTableBytes: 2 << 20,
	})
	if err != nil {
		t.Fatalf("OpenPebbleColdIndex: %v", err)
	}
	defer func() { _ = coldIdx.Close() }()

	log := NewLocalLog()
	log.AutoCommit = true
	log.AutoPersist = true
	tbl, err := NewTable(TableOptions{
		VShard:              16,
		Log:                 log,
		Clock:               clk,
		Cold:                cold,
		ColdIndex:           coldIdx,
		MaxKHot:             1,
		MinKHot:             1,
		ShallowColdMaxBytes: 32 << 10,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	now := clk.NowMS()
	ptr := makeScopedPtr(1, 2, 3, 4, 1, 161)
	gid := makeGroupIDWithTS(now, 16)

	var resps [3]queue.EnqueueResp
	for i := range 3 {
		r, enqErr := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			GroupID: gid,
			ItemID:  []byte(fmt.Sprintf("sgc-%d", i)),
			AtMS:    now + int64(i+1),
			Payload: []byte("payload"),
		})
		if enqErr != nil {
			t.Fatalf("Enqueue %d: %v", i, enqErr)
		}
		resps[i] = r
	}
	// Spill items 1 and 2 into shallow 'q' (item 0 stays hot).
	if err := tbl.spillPointerUpTo(ptr, 1, tbl.Stats().AppliedLSN); err != nil {
		t.Fatalf("spillPointerUpTo: %v", err)
	}
	if tbl.Stats().ColdItemCount != 2 {
		t.Fatalf("ColdItemCount = %d, want 2", tbl.Stats().ColdItemCount)
	}

	// Simulate follower applying replicated cold claim for item 1 at LSN 4
	// while persistedCommitLSN is still 3: applyClaimLocked records
	// AddSupersededAt(item1, maxDeadLSN=3, commitLSN=4).
	claimLSN := tbl.Stats().AppliedLSN + 1 // 4
	claimMut := Mutation{
		Op:             OpClaim,
		Pointer:        ptr,
		ItemIDHash:     resps[1].ItemIDHash,
		GroupID:        gid,
		AtMS:           now + 2,
		EnqueueLSN:     resps[1].LSN,
		ExpectedMutLSN: resps[1].LSN,
		NowMS:          now + 100,
		LeaseToken:     tbl.leaseTokenPrefix | 1,
		LeaseExpiresAt: now + 30_000,
		OwnerID:        [16]byte{1},
		ItemID:         []byte("sgc-1"),
		Payload:        []byte("payload"),
	}
	if err := tbl.AddReplicated(claimLSN, AppendMutations(nil, []Mutation{claimMut})); err != nil {
		t.Fatalf("AddReplicated: %v", err)
	}
	tbl.committed.Store(claimLSN)
	// Keep persistedCommitLSN at claimLSN-1 (3) during MaintainCold pass 1.
	if err := tbl.Apply(claimLSN); err != nil {
		t.Fatalf("Apply(claim): %v", err)
	}

	// MaintainCold pass 1 with persisted=3: item 1 has commitLSN=4 > 3 so it is
	// NOT trimmed yet, and shallowTombSafeLSN advances to 4.
	if _, err := tbl.MaintainCold(ctx, now+200, claimLSN, 0); err != nil {
		t.Fatalf("MaintainCold pass 1: %v", err)
	}

	// GCTombstones with walOldest=claimLSN+10 MUST NOT drop superseded[item1]
	// (commitLSN=4 == safeLSN=4, NOT < 4).
	if removed := tbl.GCTombstones(0, claimLSN+10, 0); removed != 0 {
		t.Fatalf("GCTombstones prematurely removed %d entries", removed)
	}

	// Advance persistedCommitLSN to claimLSN (4): MaintainCold pass 2 must trim
	// item 1 cleanly from shallow 'q' (never resurrecting it).
	tbl.SetPersistedCommitLSN(claimLSN)
	stats, err := tbl.MaintainCold(ctx, now+300, claimLSN, 0)
	if err != nil {
		t.Fatalf("MaintainCold pass 2: %v", err)
	}
	if stats.FIFOItemsTrimmed != 1 {
		t.Fatalf("FIFOItemsTrimmed = %d, want 1", stats.FIFOItemsTrimmed)
	}
	if got := tbl.Stats().ColdItemCount; got != 1 {
		t.Fatalf("ColdItemCount = %d, want 1", got)
	}
}
