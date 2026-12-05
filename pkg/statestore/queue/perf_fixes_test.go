package queue

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/coldqueue"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/wal"
)

func perfFixPtr(acct, env, app, fn, bucket uint64) PointerKey {
	var sc ScopePath
	binary.BigEndian.PutUint64(sc.L1[:8], acct)
	binary.BigEndian.PutUint64(sc.L2[:8], env)
	binary.BigEndian.PutUint64(sc.L3[:8], app)
	binary.BigEndian.PutUint64(sc.L4[:8], fn)
	return PointerKey{Scope: sc, BucketVer: 1, BucketID: bucket, KeyHash: bucket}
}

func TestPerfFix1_L0PerPointerIndexAndShortCircuit(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:  1,
		Log:     log,
		Clock:   clk,
		MaxKHot: 256,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	now := clk.NowMS()
	// Seed 2,000 unrelated future jobs across 50 pointers in L0 + farFuture.
	for i := 0; i < 2000; i++ {
		ptr := perfFixPtr(1, 1, 1, uint64(100+i%50), uint64(100+i%50))
		atMS := now + 15_000 + int64(i%50_000)
		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			GroupID: makeGroupIDWithTS(now, uint64(i+1)),
			ItemID:  []byte(fmt.Sprintf("unrelated-l0-%d", i)),
			AtMS:    atMS,
			Payload: []byte("u"),
		}); err != nil {
			t.Fatalf("seed L0 %d: %v", i, err)
		}
	}

	// Pointer A has 0 L0 items and 1 immediate hot item (exercises ps.l0Count == 0 short-circuit).
	ptrA := perfFixPtr(1, 1, 1, 1, 1)
	if _, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer: ptrA,
		GroupID: makeGroupIDWithTS(now, 9001),
		ItemID:  []byte("hot-a"),
		AtMS:    now,
		Payload: []byte("pa"),
	}); err != nil {
		t.Fatalf("Enqueue hot-a: %v", err)
	}
	respA, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptrA, MaxItems: 1, LeaseTTLMS: 5000})
	if err != nil || len(respA.Items) != 1 || string(respA.Items[0].ItemID) != "hot-a" {
		t.Fatalf("ClaimBatch ptrA: items=%d err=%v", len(respA.Items), err)
	}

	// Pointer B has 2 L0 items: one due at +10s, one later at +40s.
	ptrB := perfFixPtr(1, 1, 1, 2, 2)
	if _, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer: ptrB,
		GroupID: makeGroupIDWithTS(now, 9002),
		ItemID:  []byte("l0-b-soon"),
		AtMS:    now + 10_000,
		Payload: []byte("pb1"),
	}); err != nil {
		t.Fatalf("Enqueue l0-b-soon: %v", err)
	}
	if _, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer: ptrB,
		GroupID: makeGroupIDWithTS(now, 9003),
		ItemID:  []byte("l0-b-later"),
		AtMS:    now + 40_000,
		Payload: []byte("pb2"),
	}); err != nil {
		t.Fatalf("Enqueue l0-b-later: %v", err)
	}

	clk.Advance(11 * time.Second)
	respB, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptrB, MaxItems: 4, LeaseTTLMS: 5000})
	if err != nil || len(respB.Items) != 1 || string(respB.Items[0].ItemID) != "l0-b-soon" {
		t.Fatalf("ClaimBatch ptrB: items=%+v err=%v", respB.Items, err)
	}

	// Cancel ptrB and verify its empty byPtr map is cleaned up.
	if err := tbl.CancelPointer(ctx, ptrB); err != nil {
		t.Fatalf("CancelPointer ptrB: %v", err)
	}
	tbl.l0.mu.Lock()
	_, stillIndexed := tbl.l0.byPtr[ptrB]
	tbl.l0.mu.Unlock()
	if stillIndexed {
		t.Fatalf("expected empty byPtr map for ptrB to be deleted after removal")
	}
	if got := tbl.l0.Len(); got != 2000 {
		t.Fatalf("expected 2000 unrelated L0 items to remain untouched, got %d", got)
	}
}

func TestPerfFix2_ColdTombstoneCheckO1AndConsistency(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	sfs := sim.NewSimFS(sim.NewRand(101))
	sfs.SetRequireAlignedIO(coldqueue.PageSize)
	cold, err := coldqueue.Open(coldqueue.Options{FS: sfs, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = cold.Close() }()

	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:  1,
		Log:     log,
		Clock:   clk,
		Cold:    cold,
		MaxKHot: 8,
		MinKHot: 4,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	now := clk.NowMS()
	ptr := perfFixPtr(1, 1, 1, 7, 7)
	gidKeep := makeGroupIDWithTS(now, 1)
	gidCancel := makeGroupIDWithTS(now, 2)

	var keepIDs []uint64
	var cancelItemID uint64
	for i := 0; i < 64; i++ {
		gid := gidKeep
		if i%2 == 1 {
			gid = gidCancel
		}
		resp, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			GroupID: gid,
			ItemID:  []byte(fmt.Sprintf("cold-item-%03d", i)),
			AtMS:    now + int64(i),
			Payload: []byte("payload"),
		})
		if err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
		if i == 20 {
			cancelItemID = resp.ItemIDHash
		} else if i%2 == 0 {
			keepIDs = append(keepIDs, resp.ItemIDHash)
		}
	}

	if err := tbl.CancelGroup(ctx, CancelGroupReq{GroupID: gidCancel}); err != nil {
		t.Fatalf("CancelGroup: %v", err)
	}
	if err := tbl.CancelItem(ctx, CancelItemReq{Pointer: ptr, ItemIDHash: cancelItemID, GroupID: gidKeep}); err != nil {
		t.Fatalf("CancelItem: %v", err)
	}

	clk.Advance(time.Second)
	var claimed []uint64
	for {
		resp, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 16, LeaseTTLMS: 5000})
		if err != nil {
			t.Fatalf("ClaimBatch: %v", err)
		}
		if len(resp.Items) == 0 {
			break
		}
		for _, it := range resp.Items {
			claimed = append(claimed, it.ItemIDHash)
			if err := tbl.AckLease(ctx, AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
				t.Fatalf("AckLease: %v", err)
			}
		}
	}
	if len(claimed) != len(keepIDs) {
		t.Fatalf("claimed %d items, want %d", len(claimed), len(keepIDs))
	}
	for i := range keepIDs {
		if claimed[i] != keepIDs[i] {
			t.Fatalf("claimed[%d]=%x want %x", i, claimed[i], keepIDs[i])
		}
	}
	tbl.tracker.coldLiveMu.RLock()
	coldLiveLen := len(tbl.tracker.coldLive)
	tbl.tracker.coldLiveMu.RUnlock()
	if coldLiveLen != 0 {
		t.Fatalf("expected 0 entries in tracker.coldLive after full drain, got %d", coldLiveLen)
	}
}

func TestPerfFix3_MonotonicSpillNormalLaneAndEffectiveWatermark(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	sfs := sim.NewSimFS(sim.NewRand(303))
	sfs.SetRequireAlignedIO(coldqueue.PageSize)
	cold, err := coldqueue.Open(coldqueue.Options{
		FS:                    sfs,
		Clock:                 clk,
		SyncIO:                true,
		PromoteThresholdBytes: 64 << 10,
	})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = cold.Close() }()

	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:  1,
		Log:     log,
		Clock:   clk,
		Cold:    cold,
		MaxKHot: 64,
		MinKHot: 16,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	now := clk.NowMS()
	ptr := perfFixPtr(1, 1, 1, 3, 3)
	gid := makeGroupIDWithTS(now, 1)
	const nItems = 2000
	payload := bytes.Repeat([]byte("m"), 512)

	// Enqueue 2,000 strictly monotonic items (with a bulk spill after PersistedCommitLSN jumps).
	log.AutoPersist = false
	for i := 0; i < nItems; i++ {
		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			GroupID: gid,
			ItemID:  []byte(fmt.Sprintf("mono-%05d", i)),
			AtMS:    now - int64(nItems-i),
			Payload: payload,
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}
	// Bulk spill all excess at once (tests descending PopEvictableTail reversal).
	if _, _, err := tbl.SpillAndCheckpoint(ctx, tbl.appliedLSN.Load()); err != nil {
		t.Fatalf("SpillAndCheckpoint: %v", err)
	}

	// LanePriority MUST remain completely empty on a monotonic burst!
	wmPrio := cold.ColdWatermarkMS(1, ptr.PointerHash(), coldqueue.LanePriority)
	if wmPrio != coldqueue.EmptyWatermarkMS {
		t.Fatalf("expected LanePriority to be empty on monotonic burst, got watermark %d", wmPrio)
	}
	wmNorm := cold.ColdWatermarkMS(1, ptr.PointerHash(), coldqueue.LaneNormal)
	if wmNorm == coldqueue.EmptyWatermarkMS {
		t.Fatalf("expected LaneNormal to hold spilled monotonic burst")
	}

	// Drain all 2,000 items in batches of 32 and verify strict ascending order
	// and bounded read amplification (no 192x single-item pop blowup).
	var lastAt int64 = -1
	drained := 0
	for {
		resp, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 32, LeaseTTLMS: 10_000})
		if err != nil {
			t.Fatalf("ClaimBatch: %v", err)
		}
		if len(resp.Items) == 0 {
			break
		}
		for _, it := range resp.Items {
			if it.AtMS < lastAt {
				t.Fatalf("out-of-order claim: got %d after %d", it.AtMS, lastAt)
			}
			lastAt = it.AtMS
			if err := tbl.AckLease(ctx, AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
				t.Fatalf("AckLease: %v", err)
			}
			drained++
		}
	}
	if drained != nItems {
		t.Fatalf("drained=%d want %d", drained, nItems)
	}
	logicalBytes := int64(nItems) * int64(len(payload)+10)
	readBytes := cold.Stats().BytesRead
	if readBytes > 10*logicalBytes {
		t.Fatalf("excessive cold read amplification on monotonic drain: read=%d logical=%d (%.1fx)",
			readBytes, logicalBytes, float64(readBytes)/float64(logicalBytes))
	}
}

func TestPerfFix4_InProgMinHeapCorrectnessAndFastPath(t *testing.T) {
	ip := newInProgStore()
	ptr := perfFixPtr(1, 1, 1, 4, 4)

	if got := ip.DetectExpiredLeases(1000, 10); len(got) != 0 {
		t.Fatalf("empty store returned %d expired", len(got))
	}

	// Insert 100 leases expiring at 5000..5099.
	for i := 0; i < 100; i++ {
		ip.Put(&InProgEntry{
			Pointer:          ptr,
			ItemIDHash:       uint64(i + 1),
			LeaseToken:       uint64(i + 1),
			LeaseExpiresAtMS: 5000 + int64(i),
		})
	}
	if got := ip.DetectExpiredLeases(4999, 10); len(got) != 0 {
		t.Fatalf("expected 0 expired before min expiry, got %d", len(got))
	}

	// Extend earliest lease (id=1, 5000 -> 6000); new min must immediately be 5001!
	if found, matched := ip.Extend(1, 1, 6000, true, 10); !found || !matched {
		t.Fatalf("Extend(1) failed: found=%v matched=%v", found, matched)
	}
	if got := ip.DetectExpiredLeases(5000, 10); len(got) != 0 {
		t.Fatalf("expected 0 expired at 5000 after extending id=1, got %d", len(got))
	}

	// Remove id=2 (5001); new min must immediately be 5002!
	if _, found, matched := ip.Remove(2, 2, true); !found || !matched {
		t.Fatalf("Remove(2) failed")
	}
	if got := ip.DetectExpiredLeases(5001, 10); len(got) != 0 {
		t.Fatalf("expected 0 expired at 5001 after removing id=2, got %d", len(got))
	}

	// At 5005, ids 3,4,5,6 (expiries 5002,5003,5004,5005) must all be detected.
	got := ip.DetectExpiredLeases(5005, 10)
	if len(got) != 4 {
		t.Fatalf("expected 4 expired at 5005, got %d", len(got))
	}
	// Cap maxItems=2 must return exactly 2.
	if got2 := ip.DetectExpiredLeases(5005, 2); len(got2) != 2 {
		t.Fatalf("expected 2 expired with maxItems=2, got %d", len(got2))
	}
}

func TestPerfFix5_CheckpointDoesNotBlockForegroundCommits(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(501))
	coldFS := sim.NewSimFS(sim.NewRand(502))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)

	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()
	cold, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = cold.Close() }()

	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:     5,
		VShard:      5,
		WAL:         w,
		Cold:        cold,
		Clock:       clk,
		AutoPersist: true,
	})
	if err != nil {
		t.Fatalf("OpenShard: %v", err)
	}
	defer func() { _ = sh.Close() }()

	ptr := perfFixPtr(1, 1, 1, 5, 5)
	now := clk.NowMS()
	for i := 0; i < 8; i++ {
		if _, err := sh.Table().Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			GroupID: makeGroupIDWithTS(now, uint64(i+1)),
			ItemID:  []byte(fmt.Sprintf("seed-%d", i)),
			AtMS:    now,
			Payload: []byte("seed"),
		}); err != nil {
			t.Fatalf("seed Enqueue %d: %v", i, err)
		}
	}

	// Deterministic rendezvous: hold WriteCheckpoint mid-fsync until foreground
	// Enqueue + ClaimBatch + AckLease ALL commit and complete!
	enteredCkpt := make(chan struct{})
	releaseCkpt := make(chan struct{})
	var once sync.Once
	sim.SetPointHook(func(point string) {
		if point == "coldqueue.checkpoint.before_commit_footer" {
			once.Do(func() {
				close(enteredCkpt)
				<-releaseCkpt
			})
		}
	})
	defer sim.SetPointHook(nil)

	ckptErrCh := make(chan error, 1)
	go func() {
		_, err := sh.FlushAndCheckpoint(ctx)
		ckptErrCh <- err
	}()

	select {
	case <-enteredCkpt:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for WriteCheckpoint hook")
	}

	// Foreground Enqueue + ClaimBatch + AckLease MUST complete while checkpoint
	// is parked inside WriteCheckpoint (proving Table.cmu is NOT held!).
	fgDone := make(chan error, 1)
	go func() {
		if _, err := sh.Table().Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			GroupID: makeGroupIDWithTS(now, 999),
			ItemID:  []byte("fg-during-ckpt"),
			AtMS:    now,
			Payload: []byte("fg-payload"),
		}); err != nil {
			fgDone <- fmt.Errorf("fg Enqueue: %w", err)
			return
		}
		cl, err := sh.Table().ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 5000})
		if err != nil || len(cl.Items) != 1 {
			fgDone <- fmt.Errorf("fg ClaimBatch: items=%d err=%v", len(cl.Items), err)
			return
		}
		if err := sh.Table().AckLease(ctx, AckLeaseReq{
			ItemIDHash: cl.Items[0].ItemIDHash,
			LeaseToken: cl.Items[0].LeaseToken,
		}); err != nil {
			fgDone <- fmt.Errorf("fg AckLease: %w", err)
			return
		}
		fgDone <- nil
	}()

	select {
	case err := <-fgDone:
		close(releaseCkpt)
		if err != nil {
			t.Fatalf("foreground ops during checkpoint failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		close(releaseCkpt)
		t.Fatal("foreground Enqueue/ClaimBatch/AckLease DEADLOCKED on Table.cmu during WriteCheckpoint!")
	}

	if err := <-ckptErrCh; err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}
	if st := sh.Table().Stats(); st.BacklogSize != 8 {
		t.Fatalf("expected BacklogSize=8 (8 seed + 1 fg - 1 acked), got %d", st.BacklogSize)
	}
}

func TestPerfFix6A_StormPromotionCapsHotArenaAndSurvivesCrash(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(601))
	coldFS := sim.NewSimFS(sim.NewRand(602))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)

	open := func() (*wal.WAL, *coldqueue.ODirectFIFOWheelStore, *Shard) {
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		cold, err := coldqueue.Open(coldqueue.Options{
			FS:                  coldFS,
			Clock:               clk,
			SyncIO:              true,
			StormThresholdBytes: 32 << 10,
		})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		sh, err := OpenShard(ctx, ShardOptions{
			ShardID:     6,
			VShard:      6,
			WAL:         w,
			Cold:        cold,
			Clock:       clk,
			AutoPersist: true,
			MaxKHot:     16,
			MinKHot:     16,
		})
		if err != nil {
			t.Fatalf("OpenShard: %v", err)
		}
		return w, cold, sh
	}

	w, cold, sh := open()
	defer func() {
		if sh != nil {
			_ = sh.Close()
		}
		if cold != nil {
			_ = cold.Close()
		}
		if w != nil {
			_ = w.Close()
		}
	}()

	now := clk.NowMS()
	dueMS := now + 120_000
	ptr := perfFixPtr(1, 1, 1, 6, 6)
	gid := makeGroupIDWithTS(now, 1)
	const nStorm = 256
	payload := bytes.Repeat([]byte("S"), 256)

	for i := 0; i < nStorm; i++ {
		if _, err := sh.Table().Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			GroupID: gid,
			ItemID:  []byte(fmt.Sprintf("storm-%04d", i)),
			AtMS:    dueMS,
			Payload: payload,
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}
	if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}
	if got := sh.Table().arena.AllocatedBytes(); got != 0 {
		t.Fatalf("expected 0 hot arena bytes after spilling far-future storm to cold wheel, got %d", got)
	}

	// Advance clock past storm deadline and promote!
	clk.Advance(125 * time.Second)
	promoted, err := sh.Table().PromoteDue(ctx, clk.NowMS())
	if err != nil {
		t.Fatalf("PromoteDue: %v", err)
	}
	if promoted != nStorm {
		t.Fatalf("PromoteDue promoted=%d want %d", promoted, nStorm)
	}
	// Peak hot arena MUST be capped at K_hot (16 * 4 KiB = 64 KiB), NOT 256 * 4 KiB = 1 MiB!
	if arenaBytes := sh.Table().arena.AllocatedBytes(); arenaBytes > 16*4096 {
		t.Fatalf("storm promotion exceeded K_hot arena cap: got %d bytes, want <= %d", arenaBytes, 16*4096)
	}
	st := sh.Table().Stats()
	if st.HotItemCount != 16 || st.ColdItemCount != nStorm-16 || st.BacklogSize != nStorm {
		t.Fatalf("unexpected post-storm counts: hot=%d cold=%d backlog=%d", st.HotItemCount, st.ColdItemCount, st.BacklogSize)
	}

	// Checkpoint + abrupt crash + recovery via Shard must preserve all 256 items!
	if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("post-storm FlushAndCheckpoint: %v", err)
	}
	walFS.Crash(sim.PowerLossDropAll)
	coldFS.Crash(sim.PowerLossDropAll)
	sh, cold, w = nil, nil, nil

	w, cold, sh = open()
	if sh.NeedsCatchup() {
		t.Fatal("unexpected NeedsCatchup after storm crash recovery")
	}
	drained := 0
	for {
		resp, err := sh.Table().ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 32, LeaseTTLMS: 10_000})
		if err != nil {
			t.Fatalf("ClaimBatch: %v", err)
		}
		if len(resp.Items) == 0 {
			break
		}
		for _, it := range resp.Items {
			if !bytes.Equal(it.Payload, payload) {
				t.Fatalf("storm item %q payload mismatch", it.ItemID)
			}
			if err := sh.Table().AckLease(ctx, AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
				t.Fatalf("AckLease: %v", err)
			}
			drained++
		}
	}
	if drained != nStorm {
		t.Fatalf("post-crash storm drain got %d items, want %d", drained, nStorm)
	}
}

func TestPerfFix6B_ClaimBatchPreCapsWireLen(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:        1,
		Log:           log,
		Clock:         clk,
		ArenaMaxBytes: 64 << 20,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	now := clk.NowMS()
	ptr := perfFixPtr(1, 1, 1, 88, 88)
	gid := makeGroupIDWithTS(now, 1)
	bigPayload := bytes.Repeat([]byte("P"), 3<<20)
	for i := 0; i < 8; i++ {
		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			GroupID: gid,
			ItemID:  []byte(fmt.Sprintf("big-%d", i)),
			AtMS:    now,
			Payload: bigPayload,
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}

	resp, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 8, LeaseTTLMS: 10_000})
	if err != nil {
		t.Fatalf("ClaimBatch failed: %v", err)
	}
	// 5 x 3 MiB = 15 MiB <= 16 MiB (overlayMaxPayload / 2); 6th would exceed 16 MiB.
	if len(resp.Items) != 5 {
		t.Fatalf("expected 5 claimed 3 MiB items within 16 MiB cap, got %d", len(resp.Items))
	}
	if resp.RemainingCount != 3 {
		t.Fatalf("expected RemainingCount=3, got %d", resp.RemainingCount)
	}
}

func TestPerfFix6C_BoundedDrainedPointersTrackerSketchesTelemetry(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{VShard: 1, Log: log, Clock: clk})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	now := clk.NowMS()
	for i := 0; i < 2000; i++ {
		ptr := perfFixPtr(uint64(i+1), uint64(i+1), uint64(i+1), uint64(i+1), uint64(i+1))
		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			GroupID: makeGroupIDWithTS(now, uint64(i+1)),
			ItemID:  []byte(fmt.Sprintf("tr-%d", i)),
			AtMS:    now,
			Payload: []byte("x"),
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
		cl, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 10_000})
		if err != nil || len(cl.Items) != 1 {
			t.Fatalf("ClaimBatch %d: items=%d err=%v", i, len(cl.Items), err)
		}
		if err := tbl.AckLease(ctx, AckLeaseReq{ItemIDHash: cl.Items[0].ItemIDHash, LeaseToken: cl.Items[0].LeaseToken}); err != nil {
			t.Fatalf("AckLease %d: %v", i, err)
		}
	}

	var retainedPtrs int
	for i := range tbl.stripes {
		tbl.stripes[i].mu.Lock()
		retainedPtrs += len(tbl.stripes[i].ptrs)
		tbl.stripes[i].mu.Unlock()
	}
	if retainedPtrs != 0 {
		t.Fatalf("expected 0 retained drained pointers in stripes, got %d", retainedPtrs)
	}

	tbl.trackerMu.Lock()
	ptrByHashLen := len(tbl.tracker.ptrByHash)
	ptrRefLen := len(tbl.tracker.ptrRefCount)
	tbl.trackerMu.Unlock()
	if ptrByHashLen != 0 || ptrRefLen != 0 {
		t.Fatalf("expected 0 retained pointers in tracker, got ptrByHash=%d ptrRefCount=%d", ptrByHashLen, ptrRefLen)
	}

	tbl.sketches.mu.Lock()
	skLen := len(tbl.sketches.groups)
	tbl.sketches.mu.Unlock()
	if skLen > maxSketchGroups {
		t.Fatalf("expected sketch groups <= %d, got %d", maxSketchGroups, skLen)
	}

	tbl.telemetry.mu.Lock()
	envLen := len(tbl.telemetry.cur.envLL)
	fnLen := len(tbl.telemetry.cur.funcLL)
	tbl.telemetry.mu.Unlock()
	if envLen > maxTelemetryScopes || fnLen > maxTelemetryScopes {
		t.Fatalf("expected telemetry scopes <= %d, got env=%d func=%d", maxTelemetryScopes, envLen, fnLen)
	}
}

func TestP1_CheckpointSucceedsUnderContinuousLoad(t *testing.T) {
	ctx := context.Background()

	t.Run("table_spill_and_checkpoint", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		coldFS := sim.NewSimFS(sim.NewRand(701))
		coldFS.SetRequireAlignedIO(coldqueue.PageSize)
		cold, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: false})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		defer func() { _ = cold.Close() }()

		log := NewLocalLog()
		log.AutoCommit = true
		log.AutoPersist = true
		tbl, err := NewTable(TableOptions{
			VShard:  1,
			Log:     log,
			Clock:   clk,
			Cold:    cold,
			MaxKHot: 16,
			MinKHot: 8,
		})
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}
		defer func() { _ = tbl.Close() }()
		log.BindTable(tbl)

		now := clk.NowMS()
		stopCh := make(chan struct{})
		errCh := make(chan error, 8)
		var wg sync.WaitGroup

		// 4 continuous producer/consumer workers with zero idle pauses.
		for w := 0; w < 4; w++ {
			w := w
			ptr := perfFixPtr(1, 1, 1, uint64(w+1), uint64(w+1))
			wg.Add(1)
			go func() {
				defer wg.Done()
				for seq := uint64(1); ; seq++ {
					select {
					case <-stopCh:
						return
					default:
					}
					if _, err := tbl.Enqueue(ctx, EnqueueReq{
						Pointer: ptr,
						GroupID: makeGroupIDWithTS(now, uint64(w)*1_000_000+seq),
						ItemID:  []byte(fmt.Sprintf("w%d-item-%d", w, seq)),
						AtMS:    now,
						Payload: []byte("continuous-load-payload"),
					}); err != nil {
						errCh <- fmt.Errorf("worker %d Enqueue: %w", w, err)
						return
					}
					if seq%2 == 0 {
						cl, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 2, LeaseTTLMS: 10_000})
						if err != nil {
							errCh <- fmt.Errorf("worker %d ClaimBatch: %w", w, err)
							return
						}
						for _, it := range cl.Items {
							if err := tbl.AckLease(ctx, AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
								errCh <- fmt.Errorf("worker %d AckLease: %w", w, err)
								return
							}
						}
					}
				}
			}()
		}

		// Concurrently run SpillAndCheckpoint + cold.DefragStep every 20ms for 300ms.
		var attempts, succeeded int
		var lastCkptLSN uint64
		var strictAdvances int
		deadline := time.Now().Add(300 * time.Millisecond)
		for time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
			attempts++
			ckpt, wrote, err := tbl.SpillAndCheckpoint(ctx, tbl.Stats().PersistedCommitLSN)
			if err != nil {
				close(stopCh)
				wg.Wait()
				t.Fatalf("SpillAndCheckpoint: %v", err)
			}
			if wrote {
				succeeded++
				if ckpt.CheckpointLSN > ckpt.PersistedCommitLSN {
					close(stopCh)
					wg.Wait()
					t.Fatalf("invariant violation: CheckpointLSN=%d > PersistedCommitLSN=%d",
						ckpt.CheckpointLSN, ckpt.PersistedCommitLSN)
				}
				if ckpt.CheckpointLSN > lastCkptLSN {
					strictAdvances++
					lastCkptLSN = ckpt.CheckpointLSN
				}
			}
			if _, err := cold.DefragStep(ctx, clk.NowMS(), tbl.makeColdTombstoneCheck()); err != nil {
				close(stopCh)
				wg.Wait()
				t.Fatalf("DefragStep: %v", err)
			}
		}

		close(stopCh)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("foreground worker error: %v", err)
		}

		if succeeded < 5 {
			t.Fatalf("checkpoint starved under continuous load: succeeded=%d attempts=%d lastCkptLSN=%d",
				succeeded, attempts, lastCkptLSN)
		}
		if strictAdvances < 5 {
			t.Fatalf("checkpointLSN failed to strictly advance >= 5 times: advances=%d lastCkptLSN=%d",
				strictAdvances, lastCkptLSN)
		}
		if succeeded*5 < attempts*4 {
			t.Fatalf("checkpoint write rate too low under continuous load: succeeded=%d attempts=%d",
				succeeded, attempts)
		}
	})

	t.Run("shard_flush_reclaim_defrag", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(702))
		coldFS := sim.NewSimFS(sim.NewRand(703))
		coldFS.SetRequireAlignedIO(coldqueue.PageSize)

		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		defer func() { _ = w.Close() }()
		coord := wal.NewNodeWALCoordinator(w, clk)
		cold, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: false})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		defer func() { _ = cold.Close() }()

		sh, err := OpenShard(ctx, ShardOptions{
			ShardID:     11,
			VShard:      11,
			WAL:         w,
			WALCoord:    coord,
			Cold:        cold,
			Clock:       clk,
			AutoPersist: true,
			MaxKHot:     16,
			MinKHot:     8,
		})
		if err != nil {
			t.Fatalf("OpenShard: %v", err)
		}
		defer func() { _ = sh.Close() }()

		now := clk.NowMS()
		stopCh := make(chan struct{})
		errCh := make(chan error, 8)
		var wg sync.WaitGroup

		for worker := 0; worker < 4; worker++ {
			worker := worker
			ptr := perfFixPtr(2, 1, 1, uint64(worker+1), uint64(worker+1))
			wg.Add(1)
			go func() {
				defer wg.Done()
				tbl := sh.Table()
				for seq := uint64(1); ; seq++ {
					select {
					case <-stopCh:
						return
					default:
					}
					if _, err := tbl.Enqueue(ctx, EnqueueReq{
						Pointer: ptr,
						GroupID: makeGroupIDWithTS(now, uint64(worker)*1_000_000+seq),
						ItemID:  []byte(fmt.Sprintf("sh-w%d-%d", worker, seq)),
						AtMS:    now,
						Payload: []byte("shard-continuous-payload"),
					}); err != nil {
						errCh <- fmt.Errorf("shard worker %d Enqueue: %w", worker, err)
						return
					}
					if seq%2 == 0 {
						cl, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 2, LeaseTTLMS: 10_000})
						if err != nil {
							errCh <- fmt.Errorf("shard worker %d ClaimBatch: %w", worker, err)
							return
						}
						for _, it := range cl.Items {
							if err := tbl.AckLease(ctx, AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
								errCh <- fmt.Errorf("shard worker %d AckLease: %w", worker, err)
								return
							}
						}
					}
				}
			}()
		}

		var lastCkptLSN uint64
		var strictAdvances int
		deadline := time.Now().Add(300 * time.Millisecond)
		for time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
			ckptLSN, err := sh.FlushAndCheckpoint(ctx)
			if err != nil {
				close(stopCh)
				wg.Wait()
				t.Fatalf("FlushAndCheckpoint: %v", err)
			}
			if ckptLSN > lastCkptLSN {
				strictAdvances++
				lastCkptLSN = ckptLSN
			}
			if err := sh.ReclaimWAL(ctx); err != nil {
				close(stopCh)
				wg.Wait()
				t.Fatalf("ReclaimWAL: %v", err)
			}
			if _, err := cold.DefragStep(ctx, clk.NowMS(), sh.Table().makeColdTombstoneCheck()); err != nil {
				close(stopCh)
				wg.Wait()
				t.Fatalf("DefragStep: %v", err)
			}
		}

		close(stopCh)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("shard foreground worker error: %v", err)
		}

		if strictAdvances < 5 {
			t.Fatalf("Shard FlushAndCheckpoint starved under continuous load: advances=%d lastCkptLSN=%d",
				strictAdvances, lastCkptLSN)
		}
		safeLSN, ok := coord.EffectiveSafeLSN(11)
		if !ok || safeLSN <= 1 {
			t.Fatalf("ReclaimWAL failed to advance WAL safe LSN under load: ok=%v safeLSN=%d lastCkptLSN=%d",
				ok, safeLSN, lastCkptLSN)
		}
		if lastCkptLSN > sh.PersistedCommittedLSN() {
			t.Fatalf("invariant violation: lastCkptLSN=%d > PersistedCommittedLSN=%d",
				lastCkptLSN, sh.PersistedCommittedLSN())
		}
	})
}

func TestP1_CheckpointDeterministicInterleavedCommit(t *testing.T) {
	ctx := context.Background()

	t.Run("persisted_interleaved_commit_succeeds", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		coldFS := sim.NewSimFS(sim.NewRand(801))
		coldFS.SetRequireAlignedIO(coldqueue.PageSize)
		cold, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		defer func() { _ = cold.Close() }()

		log := NewLocalLog()
		log.AutoCommit = true
		log.AutoPersist = true
		tbl, err := NewTable(TableOptions{
			VShard:  1,
			Log:     log,
			Clock:   clk,
			Cold:    cold,
			MaxKHot: 4,
			MinKHot: 2,
		})
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}
		defer func() { _ = tbl.Close() }()
		log.BindTable(tbl)

		ptr := perfFixPtr(1, 1, 1, 81, 81)
		now := clk.NowMS()
		for i := 0; i < 8; i++ {
			if _, err := tbl.Enqueue(ctx, EnqueueReq{
				Pointer: ptr,
				GroupID: makeGroupIDWithTS(now, uint64(i+1)),
				ItemID:  []byte(fmt.Sprintf("seed-%d", i)),
				AtMS:    now + int64(i),
				Payload: []byte("seed"),
			}); err != nil {
				t.Fatalf("seed Enqueue %d: %v", i, err)
			}
		}

		initialPersisted := tbl.Stats().PersistedCommitLSN
		var hookFired atomic.Bool
		var newEnqLSN atomic.Uint64
		var hookErr atomic.Value

		sim.SetPointHook(func(point string) {
			if point == "queue.checkpoint.before_capture" && hookFired.CompareAndSwap(false, true) {
				resp, err := tbl.Enqueue(ctx, EnqueueReq{
					Pointer: ptr,
					GroupID: makeGroupIDWithTS(now, 999),
					ItemID:  []byte("interleaved-persisted"),
					AtMS:    now + 100,
					Payload: []byte("interleaved"),
				})
				if err != nil {
					hookErr.Store(err)
					return
				}
				newEnqLSN.Store(resp.LSN)
			}
		})
		defer sim.SetPointHook(nil)

		// Pass the stale pre-interleave initialPersisted, mimicking a caller
		// whose snapshot aged while foreground commits persisted new LSNs.
		ckpt, wrote, err := tbl.SpillAndCheckpoint(ctx, initialPersisted)
		if err != nil {
			t.Fatalf("SpillAndCheckpoint: %v", err)
		}
		if !hookFired.Load() {
			t.Fatal("expected queue.checkpoint.before_capture hook to fire")
		}
		if v := hookErr.Load(); v != nil {
			t.Fatalf("interleaved Enqueue failed: %v", v)
		}
		if !wrote {
			t.Fatalf("SpillAndCheckpoint spuriously aborted on interleaved persisted commit (initial=%d new=%d persisted=%d)",
				initialPersisted, newEnqLSN.Load(), tbl.Stats().PersistedCommitLSN)
		}
		if ckpt.CheckpointLSN < newEnqLSN.Load() {
			t.Fatalf("expected ckptLSN >= %d, got %d", newEnqLSN.Load(), ckpt.CheckpointLSN)
		}
		if curPersisted := tbl.Stats().PersistedCommitLSN; ckpt.CheckpointLSN > curPersisted {
			t.Fatalf("invariant violation: ckptLSN=%d > persistedCommitLSN=%d", ckpt.CheckpointLSN, curPersisted)
		}
		gotCkpt, ok := cold.LatestCheckpoint(1)
		if !ok || gotCkpt.CheckpointLSN != ckpt.CheckpointLSN {
			t.Fatalf("cold LatestCheckpoint mismatch: ok=%v got=%d want=%d", ok, gotCkpt.CheckpointLSN, ckpt.CheckpointLSN)
		}
	})

	t.Run("unpersisted_interleaved_commit_refused", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		coldFS := sim.NewSimFS(sim.NewRand(802))
		coldFS.SetRequireAlignedIO(coldqueue.PageSize)
		cold, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		defer func() { _ = cold.Close() }()

		log := NewLocalLog()
		log.AutoCommit = true
		log.AutoPersist = true
		tbl, err := NewTable(TableOptions{
			VShard:  1,
			Log:     log,
			Clock:   clk,
			Cold:    cold,
			MaxKHot: 4,
			MinKHot: 2,
		})
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}
		defer func() { _ = tbl.Close() }()
		log.BindTable(tbl)

		ptr := perfFixPtr(1, 1, 1, 82, 82)
		now := clk.NowMS()
		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			GroupID: makeGroupIDWithTS(now, 1),
			ItemID:  []byte("persisted-seed"),
			AtMS:    now,
			Payload: []byte("seed"),
		}); err != nil {
			t.Fatalf("seed Enqueue: %v", err)
		}
		persistedBefore := tbl.Stats().PersistedCommitLSN

		// Disable AutoPersist so the interleaved commit advances appliedLSN
		// WITHOUT advancing persistedCommitLSN!
		log.AutoPersist = false
		var hookFired atomic.Bool
		var hookErr atomic.Value
		sim.SetPointHook(func(point string) {
			if point == "queue.checkpoint.before_capture" && hookFired.CompareAndSwap(false, true) {
				if _, err := tbl.Enqueue(ctx, EnqueueReq{
					Pointer: ptr,
					GroupID: makeGroupIDWithTS(now, 2),
					ItemID:  []byte("unpersisted-interleaved"),
					AtMS:    now + 10,
					Payload: []byte("unpersisted"),
				}); err != nil {
					hookErr.Store(err)
				}
			}
		})
		defer sim.SetPointHook(nil)

		ckpt, wrote, err := tbl.SpillAndCheckpoint(ctx, persistedBefore)
		if err != nil {
			t.Fatalf("SpillAndCheckpoint: %v", err)
		}
		if !hookFired.Load() {
			t.Fatal("expected queue.checkpoint.before_capture hook to fire")
		}
		if v := hookErr.Load(); v != nil {
			t.Fatalf("interleaved unpersisted Enqueue failed: %v", v)
		}
		if wrote {
			t.Fatalf("NothingOutsideWALAbovePersistedCommit VIOLATED: wrote checkpoint at LSN=%d while persistedCommitLSN=%d",
				ckpt.CheckpointLSN, tbl.Stats().PersistedCommitLSN)
		}
		if got, ok := cold.LatestCheckpoint(1); ok && got.CheckpointLSN > persistedBefore {
			t.Fatalf("cold store published checkpoint LSN=%d > persistedCommitLSN=%d", got.CheckpointLSN, persistedBefore)
		}
	})
}

func measureOpStats(iters int, fn func()) (nsPerOp float64, bytesPerOp float64) {
	fn() // warm up
	var mBefore, mAfter runtime.MemStats
	runtime.ReadMemStats(&mBefore)
	t0 := time.Now()
	for i := 0; i < iters; i++ {
		fn()
	}
	elapsed := time.Since(t0)
	runtime.ReadMemStats(&mAfter)
	nsPerOp = float64(elapsed.Nanoseconds()) / float64(iters)
	bytesPerOp = float64(mAfter.TotalAlloc-mBefore.TotalAlloc) / float64(iters)
	return nsPerOp, bytesPerOp
}

func TestCI_ComplexityAndAllocationScalingGuards(t *testing.T) {
	ctx := context.Background()

	t.Run("claim_batch_unrelated_l0_scaling", func(t *testing.T) {
		run := func(unrelatedL0 int) (nsPerOp, bytesPerOp float64) {
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
			log := NewLocalLog()
			tbl, err := NewTable(TableOptions{
				VShard:  1,
				Log:     log,
				Clock:   clk,
				MaxKHot: 512,
			})
			if err != nil {
				t.Fatalf("NewTable: %v", err)
			}
			defer func() { _ = tbl.Close() }()
			log.BindTable(tbl)

			now := clk.NowMS()
			// Seed N unrelated future items directly into L0 slots + farFuture.
			for i := 0; i < unrelatedL0; i++ {
				uPtr := perfFixPtr(1, 1, 1, uint64(100+i%50), uint64(100+i%50))
				farFuture := i%2 == 1
				atMS := now + 15_000 + int64(i%40_000)
				if farFuture {
					atMS = now + 120_000 + int64(i)
				}
				tbl.l0.Add(uPtr, hotEntry{
					AtMS:       atMS,
					ItemIDHash: uint64(10_000_000 + i),
					EnqueueLSN: uint64(i + 1),
					EncodedLen: 32,
				}, farFuture)
			}

			// Target pointer has 1 non-due L0 item (so CollectDueForPointer runs
			// through the per-pointer index rather than skipping L0) + due hot items.
			ptrTarget := perfFixPtr(1, 1, 1, 1, 1)
			if _, err := tbl.Enqueue(ctx, EnqueueReq{
				Pointer: ptrTarget,
				GroupID: makeGroupIDWithTS(now, 1),
				ItemID:  []byte("target-future"),
				AtMS:    now + 30_000,
				Payload: []byte("f"),
			}); err != nil {
				t.Fatalf("Enqueue target-future: %v", err)
			}

			const iters = 100
			for i := 0; i < iters+1; i++ {
				if _, err := tbl.Enqueue(ctx, EnqueueReq{
					Pointer: ptrTarget,
					GroupID: makeGroupIDWithTS(now, uint64(100+i)),
					ItemID:  []byte(fmt.Sprintf("hot-%d", i)),
					AtMS:    now,
					Payload: []byte("p"),
				}); err != nil {
					t.Fatalf("Enqueue hot-%d: %v", i, err)
				}
			}

			return measureOpStats(iters, func() {
				resp, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptrTarget, MaxItems: 1, LeaseTTLMS: 10_000})
				if err != nil || len(resp.Items) != 1 {
					t.Fatalf("ClaimBatch: items=%d err=%v", len(resp.Items), err)
				}
			})
		}

		nsSmall, bSmall := run(100)
		nsBig, bBig := run(20_000)
		t.Logf("ClaimBatch L0 scaling: N=100 -> %.0f ns/op, %.0f B/op | N=20000 -> %.0f ns/op, %.0f B/op",
			nsSmall, bSmall, nsBig, bBig)
		if bBig > bSmall*2+512 {
			t.Fatalf("ClaimBatch bytes/op scaled with unrelated L0 backlog: N=100 %.0f B/op vs N=20000 %.0f B/op",
				bSmall, bBig)
		}
		if nsBig > nsSmall*5+10_000 {
			t.Fatalf("ClaimBatch latency scaled with unrelated L0 backlog: N=100 %.0f ns/op vs N=20000 %.0f ns/op",
				nsSmall, nsBig)
		}
	})

	t.Run("refill_pointer_from_cold_tracker_scaling", func(t *testing.T) {
		run := func(coldTrackerItems int) (nsPerOp, bytesPerOp float64) {
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
			coldFS := sim.NewSimFS(sim.NewRand(901))
			coldFS.SetRequireAlignedIO(coldqueue.PageSize)
			cold, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: false})
			if err != nil {
				t.Fatalf("coldqueue.Open: %v", err)
			}
			defer func() { _ = cold.Close() }()

			log := NewLocalLog()
			tbl, err := NewTable(TableOptions{
				VShard:  1,
				Log:     log,
				Clock:   clk,
				Cold:    cold,
				MaxKHot: 8,
				MinKHot: 4,
			})
			if err != nil {
				t.Fatalf("NewTable: %v", err)
			}
			defer func() { _ = tbl.Close() }()
			log.BindTable(tbl)

			now := clk.NowMS()
			ptrTarget := perfFixPtr(1, 1, 1, 9, 9)
			gidTarget := makeGroupIDWithTS(now, 1)
			const totalItems = 112 // 8 hot + 104 cold (13 batches of 8)
			for i := 0; i < totalItems; i++ {
				if _, err := tbl.Enqueue(ctx, EnqueueReq{
					Pointer: ptrTarget,
					GroupID: gidTarget,
					ItemID:  []byte(fmt.Sprintf("cold-refill-%04d", i)),
					AtMS:    now + int64(i),
					Payload: []byte("refill-payload"),
				}); err != nil {
					t.Fatalf("Enqueue %d: %v", i, err)
				}
			}

			// Populate N unrelated cold JobRefs in shard tracker + coldLive index.
			tbl.trackerMu.Lock()
			for i := 0; i < coldTrackerItems; i++ {
				uPtr := perfFixPtr(9, 9, 9, uint64(100+i%64), uint64(100+i%64))
				uGID := makeGroupIDWithTS(now, uint64(100_000+i))
				if err := tbl.tracker.Upsert(uGID, JobRef{
					ItemIDHash:  uint64(50_000_000 + i),
					PointerHash: uPtr.PointerHash(),
					EnqueueLSN:  uint64(10_000 + i),
					LastMutLSN:  uint64(10_000 + i),
					StateFlags:  jobFlagInCold,
				}); err != nil {
					tbl.trackerMu.Unlock()
					t.Fatalf("tracker.Upsert %d: %v", i, err)
				}
			}
			tbl.trackerMu.Unlock()

			// Advance clock so all target items are due, and drain initial 8 hot items
			// without triggering refill (drain HeadWindow directly before each measured refill).
			clk.Advance(time.Second)
			drainHot := func() {
				st := tbl.stripeOf(ptrTarget)
				st.mu.Lock()
				ps := st.ptrs[ptrTarget]
				for ps != nil && ps.hw.Len() > 0 {
					e, ok := ps.hw.PopMin()
					if !ok {
						break
					}
					tbl.hotItemCount.Add(-1)
					tbl.backlogSize.Add(-1)
					_ = tbl.arena.Free(e.ArenaHandle)
				}
				st.mu.Unlock()
			}
			drainHot()

			// Warm up 1 refill, then measure 10 refills of 8 items each (allocations
			// only counted inside refillPointerFromCold).
			if err := tbl.refillPointerFromCold(ctx, ptrTarget, 8, 8); err != nil {
				t.Fatalf("warmup refillPointerFromCold: %v", err)
			}
			drainHot()

			const iters = 10
			var totalNS int64
			var totalBytes uint64
			for i := 0; i < iters; i++ {
				var mBefore, mAfter runtime.MemStats
				runtime.ReadMemStats(&mBefore)
				t0 := time.Now()
				if err := tbl.refillPointerFromCold(ctx, ptrTarget, 8, 8); err != nil {
					t.Fatalf("refillPointerFromCold iter %d: %v", i, err)
				}
				totalNS += time.Since(t0).Nanoseconds()
				runtime.ReadMemStats(&mAfter)
				totalBytes += mAfter.TotalAlloc - mBefore.TotalAlloc
				drainHot()
			}
			return float64(totalNS) / float64(iters), float64(totalBytes) / float64(iters)
		}

		nsSmall, bSmall := run(1_000)
		nsBig, bBig := run(20_000)
		t.Logf("refillPointerFromCold tracker scaling: N=1000 -> %.0f ns/op, %.0f B/op | N=20000 -> %.0f ns/op, %.0f B/op",
			nsSmall, bSmall, nsBig, bBig)
		if bBig > bSmall*2 {
			t.Fatalf("refillPointerFromCold bytes/op scaled with shard cold tracker size: N=1000 %.0f B/op vs N=20000 %.0f B/op",
				bSmall, bBig)
		}
		if nsBig > nsSmall*5+25_000 {
			t.Fatalf("refillPointerFromCold latency scaled with shard cold tracker size: N=1000 %.0f ns/op vs N=20000 %.0f ns/op",
				nsSmall, nsBig)
		}
	})

	t.Run("detect_expired_leases_unexpired_scaling", func(t *testing.T) {
		run := func(nLeases int) (nsPerOp, bytesPerOp, lockBytes float64) {
			ip := newInProgStore()
			ptr := perfFixPtr(1, 1, 1, 44, 44)
			const nowMS int64 = 1_700_000_000_000
			for i := 0; i < nLeases; i++ {
				ip.Put(&InProgEntry{
					Pointer:          ptr,
					ItemIDHash:       uint64(i + 1),
					LeaseToken:       uint64(i + 1),
					LeaseExpiresAtMS: nowMS + 60_000 + int64(i),
				})
			}
			// Measure bare mutex overhead so -tags lockrank instrumentation
			// (0 B/op in standard/-race builds) is accounted for cleanly.
			_, lockBytes = measureOpStats(200, func() {
				ip.mu.Lock()
				ip.mu.Unlock()
			})
			nsPerOp, bytesPerOp = measureOpStats(1000, func() {
				if got := ip.DetectExpiredLeases(nowMS, 64); len(got) != 0 {
					t.Fatalf("expected 0 expired leases, got %d", len(got))
				}
			})
			return nsPerOp, bytesPerOp, lockBytes
		}

		nsSmall, bSmall, lockB := run(100)
		nsBig, bBig, _ := run(10_000)
		t.Logf("DetectExpiredLeases unexpired scaling: N=100 -> %.1f ns/op, %.0f B/op | N=10000 -> %.1f ns/op, %.0f B/op (mutex baseline %.0f B/op)",
			nsSmall, bSmall, nsBig, bBig, lockB)
		if bSmall > lockB || bBig > lockB {
			t.Fatalf("DetectExpiredLeases must allocate 0 B/op above mutex on unexpired fast path: N=100 %.0f B/op, N=10000 %.0f B/op (mutex %.0f B/op)",
				bSmall, bBig, lockB)
		}
		if nsBig > nsSmall*5+5_000 {
			t.Fatalf("DetectExpiredLeases latency scaled with unexpired leases: N=100 %.1f ns/op vs N=10000 %.1f ns/op",
				nsSmall, nsBig)
		}
	})
}

func TestP0_ConcurrentCancelAfterCheckpointCutDoesNotCorruptCheckpoint(t *testing.T) {
	ctx := context.Background()

	type cancelKind int
	const (
		cancelItem cancelKind = iota
		cancelPointer
		bulkCancel
	)

	runCase := func(t *testing.T, kind cancelKind, persistedCancel bool, flushBeforeCut bool) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		coldFS := sim.NewSimFS(sim.NewRand(uint64(1001 + int(kind)*17)))
		coldFS.SetRequireAlignedIO(coldqueue.PageSize)

		cold, err := coldqueue.Open(coldqueue.Options{
			FS:                    coldFS,
			Clock:                 clk,
			SyncIO:                true,
			PromoteThresholdBytes: 4096,
		})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}

		log := NewLocalLog()
		log.AutoCommit = true
		log.AutoPersist = true
		tbl, err := NewTable(TableOptions{
			VShard:  1,
			Log:     log,
			Clock:   clk,
			Cold:    cold,
			MaxKHot: 1,
			MinKHot: 1,
		})
		if err != nil {
			_ = cold.Close()
			t.Fatalf("NewTable: %v", err)
		}
		log.BindTable(tbl)

		now := clk.NowMS()
		ptr := perfFixPtr(1, 1, 1, 50, 50)
		gid := makeGroupIDWithTS(now, 42)
		payloadX := bytes.Repeat([]byte("X"), 1024)
		if flushBeforeCut {
			// Exceed SharedSlotPayloadCap (~64 KiB) so AppendFIFO allocates a
			// dedicated 0x10 block and populates jobFlagHasColdLoc immediately.
			payloadX = bytes.Repeat([]byte("X"), 65<<10)
		}

		// Enqueue 5 items (LSN 1..5, all persisted). With MaxKHot=1, items 2..5
		// spill to cold (including target item X at index 4 / LSN 5).
		var itemXHash uint64
		var enqueuedIDs []string
		for i := 0; i < 5; i++ {
			id := fmt.Sprintf("p0-item-%d", i)
			enqueuedIDs = append(enqueuedIDs, id)
			pl := []byte(fmt.Sprintf("payload-%d", i))
			if i == 4 {
				pl = payloadX
			}
			resp, err := tbl.Enqueue(ctx, EnqueueReq{
				Pointer: ptr,
				GroupID: gid,
				ItemID:  []byte(id),
				AtMS:    now + int64(i*10),
				Payload: pl,
			})
			if err != nil {
				t.Fatalf("Enqueue %d: %v", i, err)
			}
			if i == 4 {
				itemXHash = resp.ItemIDHash
			}
		}

		cutLSN := tbl.Stats().PersistedCommitLSN
		if cutLSN != 5 {
			t.Fatalf("expected persistedCommitLSN=5, got %d", cutLSN)
		}
		if tbl.Stats().ColdItemCount < 4 {
			t.Fatalf("expected >=4 cold items before checkpoint, got %d", tbl.Stats().ColdItemCount)
		}
		if flushBeforeCut {
			// Flush cold blocks to disk before checkpoint cut so item X also
			// tests on-disk BlockTable.LiveItems protection (in addition to
			// unflushed RAM staging slab protection when flushBeforeCut==false).
			if err := cold.FlushUpTo(ctx, 1, cutLSN); err != nil {
				t.Fatalf("FlushUpTo(%d): %v", cutLSN, err)
			}
		}

		// Configure whether the interleaved LSN 6 cancel is persisted or unpersisted.
		log.AutoPersist = persistedCancel

		var hookFired atomic.Bool
		var hookErr atomic.Value
		sim.SetPointHook(func(point string) {
			if point == "queue.checkpoint.after_capture" && hookFired.CompareAndSwap(false, true) {
				var err error
				switch kind {
				case cancelItem:
					err = tbl.CancelItem(ctx, CancelItemReq{
						Pointer:    ptr,
						ItemIDHash: itemXHash,
						GroupID:    gid,
					})
				case cancelPointer:
					err = tbl.CancelPointer(ctx, ptr)
				case bulkCancel:
					err = tbl.BulkCancel(ctx, BulkCancelReq{
						GroupScope: ptr.Scope.L4,
						StartMS:    now - 1000,
						EndMS:      now + 1000,
					})
				}
				if err != nil {
					hookErr.Store(err)
				}
			}
		})
		defer sim.SetPointHook(nil)

		// Run SpillAndCheckpoint at LSN 5. Hook injects LSN 6 cancel right after
		// snap capture (while coldGateMu is held and BEFORE FlushUpTo + WriteCheckpoint).
		ckpt, wrote, err := tbl.SpillAndCheckpoint(ctx, cutLSN)
		if err != nil {
			t.Fatalf("SpillAndCheckpoint: %v", err)
		}
		if !hookFired.Load() {
			t.Fatal("expected queue.checkpoint.after_capture hook to fire")
		}
		if v := hookErr.Load(); v != nil {
			t.Fatalf("interleaved cancel at after_capture failed: %v", v)
		}
		if !wrote || ckpt.CheckpointLSN != cutLSN {
			t.Fatalf("expected checkpoint at LSN=%d, got wrote=%v ckptLSN=%d", cutLSN, wrote, ckpt.CheckpointLSN)
		}

		if !persistedCancel {
			// Unpersisted LSN 6 cancel MUST NOT have drained to cold store yet!
			if !tbl.hasPendingColdOps.Load() && (kind != cancelItem || flushBeforeCut) {
				t.Fatalf("expected unpersisted LSN 6 cold op to remain queued in pendingColdOps")
			}
		} else {
			// Persisted LSN 6 cancel MUST have drained cleanly after WriteCheckpoint(5)!
			if tbl.hasPendingColdOps.Load() {
				t.Fatalf("expected persisted LSN 6 pendingColdOps to be drained after WriteCheckpoint")
			}
		}

		// Simulate abrupt power loss losing anything above the durable LSN-5
		// checkpoint (simulating failover where unpersisted LSN 6 is lost, or
		// recovery from LSN 1..5).
		_ = tbl.Close()
		coldFS.Crash(sim.PowerLossDropAll)

		cold2, err := coldqueue.Open(coldqueue.Options{
			FS:                    coldFS,
			Clock:                 clk,
			SyncIO:                true,
			PromoteThresholdBytes: 4096,
		})
		if err != nil {
			t.Fatalf("reopen coldqueue: %v", err)
		}
		defer func() { _ = cold2.Close() }()
		if err := cold2.Recover(ctx); err != nil {
			t.Fatalf("cold2.Recover: %v", err)
		}
		recCkpt, ok := cold2.LatestCheckpoint(1)
		if !ok || recCkpt.CheckpointLSN != cutLSN {
			t.Fatalf("recovered checkpoint mismatch: ok=%v lsn=%d want=%d", ok, recCkpt.CheckpointLSN, cutLSN)
		}

		log2 := NewLocalLog()
		tbl2, err := NewTable(TableOptions{
			VShard:  1,
			Log:     log2,
			Clock:   clk,
			Cold:    cold2,
			MaxKHot: 1,
			MinKHot: 1,
		})
		if err != nil {
			t.Fatalf("NewTable recovery: %v", err)
		}
		defer func() { _ = tbl2.Close() }()
		log2.BindTable(tbl2)

		if err := tbl2.RestoreFromCheckpoint(recCkpt); err != nil {
			t.Fatalf("RestoreFromCheckpoint: %v", err)
		}
		if st := tbl2.Stats(); st.BacklogSize != 5 {
			t.Fatalf("recovered BacklogSize=%d want 5", st.BacklogSize)
		}

		// Advance clock past all 5 items and verify EVERY item (including X)
		// is 100% claimable with intact payload!
		clk.Advance(time.Second)
		gotIDs := make(map[string][]byte)
		for {
			resp, err := tbl2.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 8, LeaseTTLMS: 10_000})
			if err != nil {
				t.Fatalf("recovered ClaimBatch: %v", err)
			}
			if len(resp.Items) == 0 {
				break
			}
			for _, it := range resp.Items {
				gotIDs[string(it.ItemID)] = bytes.Clone(it.Payload)
				if err := tbl2.AckLease(ctx, AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
					t.Fatalf("recovered AckLease: %v", err)
				}
			}
		}
		if len(gotIDs) != len(enqueuedIDs) {
			t.Fatalf("recovered %d items, want %d (got=%v)", len(gotIDs), len(enqueuedIDs), gotIDs)
		}
		for i, id := range enqueuedIDs {
			pl, ok := gotIDs[id]
			if !ok {
				t.Fatalf("missing recovered item %q", id)
			}
			if i == 4 && !bytes.Equal(pl, payloadX) {
				t.Fatalf("item X payload corrupted after recovery: got len=%d want len=%d", len(pl), len(payloadX))
			}
		}
		if st := tbl2.Stats(); st.BacklogSize != 0 || st.ColdItemCount != 0 {
			t.Fatalf("post-drain stats not empty: backlog=%d cold=%d", st.BacklogSize, st.ColdItemCount)
		}
	}

	t.Run("unpersisted_cancel_item_flushed_block", func(t *testing.T) {
		runCase(t, cancelItem, false, true)
	})
	t.Run("persisted_cancel_item_flushed_block", func(t *testing.T) {
		runCase(t, cancelItem, true, true)
	})
	t.Run("unpersisted_cancel_pointer_ram_slab", func(t *testing.T) {
		runCase(t, cancelPointer, false, false)
	})
	t.Run("persisted_cancel_pointer_ram_slab", func(t *testing.T) {
		runCase(t, cancelPointer, true, false)
	})
	t.Run("unpersisted_cancel_pointer_flushed_block", func(t *testing.T) {
		runCase(t, cancelPointer, false, true)
	})
	t.Run("persisted_cancel_pointer_flushed_block", func(t *testing.T) {
		runCase(t, cancelPointer, true, true)
	})
	t.Run("unpersisted_bulk_cancel_ram_slab", func(t *testing.T) {
		runCase(t, bulkCancel, false, false)
	})
	t.Run("persisted_bulk_cancel_flushed_block", func(t *testing.T) {
		runCase(t, bulkCancel, true, true)
	})
}

func TestP1_RefillNormPoppedMaxAtMSNoTOCTOUOutOfOrder(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	coldFS := sim.NewSimFS(sim.NewRand(1101))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)

	cold, err := coldqueue.Open(coldqueue.Options{
		FS:     coldFS,
		Clock:  clk,
		SyncIO: true,
	})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = cold.Close() }()

	log := NewLocalLog()
	log.AutoCommit = true
	log.AutoPersist = true
	tbl, err := NewTable(TableOptions{
		VShard:  1,
		Log:     log,
		Clock:   clk,
		Cold:    cold,
		MaxKHot: 1,
		MinKHot: 1,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	base := clk.NowMS()
	ptr := perfFixPtr(1, 1, 1, 77, 77)
	gid := makeGroupIDWithTS(base, 1)

	// Seed monotonic items: 900 stays hot, 1000 and 2000 spill into LaneNormal.
	for _, tc := range []struct {
		id   string
		atMS int64
	}{
		{"item-900", base + 900},
		{"item-1000", base + 1000},
		{"item-2000", base + 2000},
	} {
		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			GroupID: gid,
			ItemID:  []byte(tc.id),
			AtMS:    tc.atMS,
			Payload: []byte(tc.id),
		}); err != nil {
			t.Fatalf("Enqueue %s: %v", tc.id, err)
		}
	}

	// Advance clock so all items are due. Claim & ack 900 (no refill needed
	// since 900 < coldFloorMS=1000 and MaxItems=1), leaving HeadWindow empty
	// and LaneNormal = [1000, 2000].
	clk.Advance(5 * time.Second)
	c0, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 10_000})
	if err != nil || len(c0.Items) != 1 || string(c0.Items[0].ItemID) != "item-900" {
		t.Fatalf("initial ClaimBatch: items=%+v err=%v", c0.Items, err)
	}
	if err := tbl.AckLease(ctx, AckLeaseReq{ItemIDHash: c0.Items[0].ItemIDHash, LeaseToken: c0.Items[0].LeaseToken}); err != nil {
		t.Fatalf("AckLease 900: %v", err)
	}

	// Hook G1's first queue.pop.after_detach (after G1 pops 1000 with
	// normPoppedMax=1000, newWM1=2000). Inside the hook, G2 drains 1000 & 2000
	// so LaneNormal empties, spills earlier 500 & 600 into LaneNormal, and
	// leaves 700 in hot HeadWindow.
	var hookFired atomic.Bool
	var hookErr atomic.Value
	sim.SetPointHook(func(point string) {
		if point == "queue.pop.after_detach" && hookFired.CompareAndSwap(false, true) {
			// G2 claims & acks 1000 (from inTransitCold) and 2000 (draining LaneNormal).
			for _, want := range []string{"item-1000", "item-2000"} {
				cl, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 10_000})
				if err != nil || len(cl.Items) != 1 || string(cl.Items[0].ItemID) != want {
					hookErr.Store(fmt.Errorf("G2 drain %s: items=%+v err=%v", want, cl.Items, err))
					return
				}
				if err := tbl.AckLease(ctx, AckLeaseReq{ItemIDHash: cl.Items[0].ItemIDHash, LeaseToken: cl.Items[0].LeaseToken}); err != nil {
					hookErr.Store(fmt.Errorf("G2 ack %s: %w", want, err))
					return
				}
			}
			// Now LaneNormal is completely empty. Enqueue 400 (hot), 500 & 600
			// (spilled into fresh LaneNormal), claim & ack 400, and enqueue 700
			// into hot HeadWindow so hot=[700] and LaneNormal=[500, 600].
			for _, tc := range []struct {
				id   string
				atMS int64
			}{
				{"item-400", base + 400},
				{"item-500", base + 500},
				{"item-600", base + 600},
			} {
				if _, err := tbl.Enqueue(ctx, EnqueueReq{
					Pointer: ptr,
					GroupID: gid,
					ItemID:  []byte(tc.id),
					AtMS:    tc.atMS,
					Payload: []byte(tc.id),
				}); err != nil {
					hookErr.Store(fmt.Errorf("G2 enqueue %s: %w", tc.id, err))
					return
				}
			}
			cl400, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 10_000})
			if err != nil || len(cl400.Items) != 1 || string(cl400.Items[0].ItemID) != "item-400" {
				hookErr.Store(fmt.Errorf("G2 claim 400: items=%+v err=%v", cl400.Items, err))
				return
			}
			if err := tbl.AckLease(ctx, AckLeaseReq{ItemIDHash: cl400.Items[0].ItemIDHash, LeaseToken: cl400.Items[0].LeaseToken}); err != nil {
				hookErr.Store(fmt.Errorf("G2 ack 400: %w", err))
				return
			}
			if _, err := tbl.Enqueue(ctx, EnqueueReq{
				Pointer: ptr,
				GroupID: gid,
				ItemID:  []byte("item-700"),
				AtMS:    base + 700,
				Payload: []byte("item-700"),
			}); err != nil {
				hookErr.Store(fmt.Errorf("G2 enqueue 700: %w", err))
				return
			}
		}
	})
	defer sim.SetPointHook(nil)

	// G1 runs refillPointerFromCold (which yields at after_detach and then
	// resumes with stale local state). With the fix, G1 must NOT clobber
	// ps.hw.coldFloorMS or ps.normPoppedMaxAtMS with stale 2000 / 1000!
	if err := tbl.refillPointerFromCold(ctx, ptr, 1, 1); err != nil {
		t.Fatalf("G1 refillPointerFromCold: %v", err)
	}
	if !hookFired.Load() {
		t.Fatal("expected queue.pop.after_detach hook to fire")
	}
	if v := hookErr.Load(); v != nil {
		t.Fatalf("G2 hook failed: %v", v)
	}

	// Next ClaimBatch MUST claim AtMS=base+500 FIRST, then 600, then 700!
	wantOrder := []struct {
		id   string
		atMS int64
	}{
		{"item-500", base + 500},
		{"item-600", base + 600},
		{"item-700", base + 700},
	}
	for _, want := range wantOrder {
		cl, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 10_000})
		if err != nil {
			t.Fatalf("ClaimBatch expecting %s: %v", want.id, err)
		}
		if len(cl.Items) != 1 || string(cl.Items[0].ItemID) != want.id || cl.Items[0].AtMS != want.atMS {
			t.Fatalf("OUT-OF-ORDER ClaimBatch: got %+v, want id=%s atMS=%d", cl.Items, want.id, want.atMS)
		}
		if err := tbl.AckLease(ctx, AckLeaseReq{ItemIDHash: cl.Items[0].ItemIDHash, LeaseToken: cl.Items[0].LeaseToken}); err != nil {
			t.Fatalf("AckLease %s: %v", want.id, err)
		}
	}
}

type injectAppendFailColdStore struct {
	coldqueue.ColdQueueStore
	mu          sync.Mutex
	armed       bool
	failPtr     coldqueue.PointerHash
	failLane    coldqueue.LaneID
	failedOnce  bool
	failErr     error
	prioHints   []coldqueue.ColdLocHint
	decLiveRecs map[uint32]int32
}

func (s *injectAppendFailColdStore) AppendFIFO(
	vshard coldqueue.VShardID,
	ptr coldqueue.PointerHash,
	lane coldqueue.LaneID,
	parked bool,
	items []coldqueue.ColdItem,
) ([]coldqueue.ColdLocHint, error) {
	s.mu.Lock()
	shouldFail := s.armed && !s.failedOnce && ptr == s.failPtr && lane == s.failLane
	if shouldFail {
		s.failedOnce = true
	}
	err := s.failErr
	s.mu.Unlock()
	if shouldFail {
		return nil, err
	}
	hints, appendErr := s.ColdQueueStore.AppendFIFO(vshard, ptr, lane, parked, items)
	if appendErr == nil {
		s.mu.Lock()
		if s.armed && !s.failedOnce && ptr == s.failPtr && lane == coldqueue.LanePriority {
			s.prioHints = append(s.prioHints, hints...)
		}
		s.mu.Unlock()
	}
	return hints, appendErr
}

func (s *injectAppendFailColdStore) DecrementBlockLiveItems(blockID uint32, expectedEpoch uint64, count int32) bool {
	s.mu.Lock()
	if s.decLiveRecs == nil {
		s.decLiveRecs = make(map[uint32]int32)
	}
	s.decLiveRecs[blockID] += count
	s.mu.Unlock()
	return s.ColdQueueStore.DecrementBlockLiveItems(blockID, expectedEpoch, count)
}

func TestP1_StormPromotePartialAppendFIFOFailureNoDupOrLeak(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	coldFS := sim.NewSimFS(sim.NewRand(1201))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)

	rawCold, err := coldqueue.Open(coldqueue.Options{
		FS:                    coldFS,
		Clock:                 clk,
		SyncIO:                true,
		StormThresholdBytes:   16 << 10,
		PromoteThresholdBytes: 4 << 10,
	})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = rawCold.Close() }()

	ptrA := perfFixPtr(1, 1, 1, 91, 91)
	ptrB := perfFixPtr(1, 1, 1, 92, 92)
	injectedErr := errors.New("injected AppendFIFO LaneNormal failure")
	wrappedCold := &injectAppendFailColdStore{
		ColdQueueStore: rawCold,
		failPtr:        ptrB.PointerHash(),
		failLane:       coldqueue.LaneNormal,
		failErr:        injectedErr,
	}

	log := NewLocalLog()
	log.AutoCommit = true
	log.AutoPersist = true
	tbl, err := NewTable(TableOptions{
		VShard:  1,
		Log:     log,
		Clock:   clk,
		Cold:    wrappedCold,
		MaxKHot: 4,
		MinKHot: 4,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	now := clk.NowMS()
	// Align dueMS inside a 60s L1 wheel bucket so dueMS and dueMS+1000 share
	// the exact same storm wheel bucket!
	dueMS := ((now+120_000)/60_000)*60_000 + 10_000
	gid := makeGroupIDWithTS(now, 1)
	// 4 KiB payload × 20 LanePriority items = 80 KiB > 64 KiB shared slab cap,
	// forcing AppendFIFO(LanePriority) to flush/allocate real blocks with valid
	// ColdLocHints so DecrementBlockLiveItems rollback is deterministically verified.
	payload := bytes.Repeat([]byte("Z"), 4<<10)

	expectedIDs := make(map[string]int)

	// 1. Seed ptrB with 5 immediate items (AtMS <= now + 5s) so 1 item spills
	//    into ColdFIFO LaneNormal and sets coldFloorMS / coldTailMaxAtMS.
	//    Wait: we want coldFloorMS = dueMS + 500 so ptrB's storm items at dueMS
	//    route to LanePriority (< coldFloorMS) and storm items at dueMS+1000
	//    route to LaneNormal (>= coldTailMaxAtMS)!
	//    To get an item at dueMS+500 into ColdFIFO LaneNormal: temporarily
	//    advance or use coldFloorMS set by spilling items at dueMS+500 after
	//    enqueuing at now+5000? Even simpler: seed ptrB with 5 items at now+100..now+500
	//    first? No: dueMS > now+500, so all storm items would be > coldTailMaxAtMS!
	//    Instead: seed ptrB with 5 immediate items when clock is near dueMS+500?
	//    No, keep clock at `now` for storm enqueue, then BEFORE PromoteDue
	//    (after advancing clock to dueMS+2000!) enqueue 5 items on ptrB at
	//    dueMS+400..dueMS+500 so the 5th item spills to LaneNormal with
	//    coldFloorMS = coldTailMaxAtMS = dueMS+500!
	const perPtrStorm = 40
	// Enqueue ptrA first so ptrA precedes ptrB in ptrOrder inside PromoteDue
	// and has already committed hotSlice + coldSlice to ColdFIFO before ptrB fails!
	for i := 0; i < perPtrStorm; i++ {
		id := fmt.Sprintf("ptrA-storm-%03d", i)
		expectedIDs[id] = 1
		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptrA,
			GroupID: gid,
			ItemID:  []byte(id),
			AtMS:    dueMS + int64(i),
			Payload: payload,
		}); err != nil {
			t.Fatalf("Enqueue %s: %v", id, err)
		}
	}
	for i := 0; i < perPtrStorm; i++ {
		id := fmt.Sprintf("ptrB-storm-%03d", i)
		expectedIDs[id] = 1
		// Interleave priority (< dueMS+500) and normal (> dueMS+500) items so
		// the same wheel batch routes items to BOTH LanePriority and LaneNormal!
		atMS := dueMS + int64(i)
		if i%2 == 1 {
			atMS = dueMS + 1000 + int64(i)
		}
		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptrB,
			GroupID: gid,
			ItemID:  []byte(id),
			AtMS:    atMS,
			Payload: payload,
		}); err != nil {
			t.Fatalf("Enqueue %s: %v", id, err)
		}
	}

	// Spill all far-future storm items into the cold timing wheel.
	if _, _, err := tbl.SpillAndCheckpoint(ctx, tbl.appliedLSN.Load()); err != nil {
		t.Fatalf("SpillAndCheckpoint storm wheel: %v", err)
	}

	// Advance clock past dueMS+2000 and seed 2*MaxKHot+1 (=9) immediate items on
	// ptrB at dueMS+492..dueMS+500 so HeadWindow exceeds the 2*K_hot Priority
	// Flood Guard and spills dueMS+500 into ColdFIFO LaneNormal (setting
	// coldFloorMS = coldTailMaxAtMS = dueMS+500 and leaving hotRoom == 0).
	clk.Advance(time.Duration(dueMS+2000-now) * time.Millisecond)
	for i := 0; i < 9; i++ {
		id := fmt.Sprintf("ptrB-seed-%d", i)
		expectedIDs[id] = 1
		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptrB,
			GroupID: gid,
			ItemID:  []byte(id),
			AtMS:    dueMS + 492 + int64(i),
			Payload: payload,
		}); err != nil {
			t.Fatalf("Enqueue %s: %v", id, err)
		}
	}

	// Arm the one-shot AppendFIFO(ptrB, LaneNormal) failure right before
	// PromoteDue (after ptrB-seed has already spilled to LaneNormal).
	wrappedCold.mu.Lock()
	wrappedCold.armed = true
	wrappedCold.mu.Unlock()

	// First PromoteDue MUST fail on ptrB's LaneNormal AppendFIFO after ptrA
	// succeeded AND ptrB's LanePriority AppendFIFO succeeded.
	_, err = tbl.PromoteDue(ctx, clk.NowMS())
	if !errors.Is(err, injectedErr) {
		t.Fatalf("expected injected AppendFIFO error from first PromoteDue, got %v", err)
	}

	// Verify every valid LanePriority hint on ptrB was immediately rolled back
	// via DecrementBlockLiveItems so BlockTable.LiveItems never leaks!
	wrappedCold.mu.Lock()
	validPrioByBlock := make(map[uint32]int32)
	validPrioTotal := 0
	for _, h := range wrappedCold.prioHints {
		if h.Valid {
			validPrioByBlock[h.BlockID]++
			validPrioTotal++
		}
	}
	if validPrioTotal == 0 {
		wrappedCold.mu.Unlock()
		t.Fatal("test setup bug: expected >=1 valid prioHint on ptrB to exercise rollback")
	}
	for bid, wantDec := range validPrioByBlock {
		if gotDec := wrappedCold.decLiveRecs[bid]; gotDec < wantDec {
			wrappedCold.mu.Unlock()
			t.Fatalf("LiveItems leak on block %d: rolled back %d, want >= %d", bid, gotDec, wantDec)
		}
	}
	wrappedCold.mu.Unlock()

	// Retry PromoteDue: MUST succeed, skip ptrA's already-promoted items (no
	// duplicates!), and promote all of ptrB's storm items!
	if _, err := tbl.PromoteDue(ctx, clk.NowMS()); err != nil {
		t.Fatalf("retry PromoteDue failed: %v", err)
	}

	// Drain ALL items from ptrA and ptrB and verify exact once delivery!
	seen := make(map[string]int)
	for _, ptr := range []PointerKey{ptrA, ptrB} {
		for {
			resp, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 16, LeaseTTLMS: 10_000})
			if err != nil {
				t.Fatalf("ClaimBatch: %v", err)
			}
			if len(resp.Items) == 0 {
				break
			}
			for _, it := range resp.Items {
				seen[string(it.ItemID)]++
				if err := tbl.AckLease(ctx, AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
					t.Fatalf("AckLease %s: %v", it.ItemID, err)
				}
			}
		}
	}
	if len(seen) != len(expectedIDs) {
		t.Fatalf("claimed unique items=%d want %d", len(seen), len(expectedIDs))
	}
	for id, cnt := range seen {
		if cnt != 1 {
			t.Fatalf("item %q claimed %d times (duplicate!)", id, cnt)
		}
	}
	st := tbl.Stats()
	if st.BacklogSize != 0 || st.HotItemCount != 0 || st.ColdItemCount != 0 || st.InProgCount != 0 {
		t.Fatalf("expected empty table after full drain, got %+v", st)
	}
}

func TestP1_ShardFlushAndCheckpointClampsToDurableAndCommittedBound(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(1301))
	coldFS := sim.NewSimFS(sim.NewRand(1302))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)

	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()
	cold, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = cold.Close() }()

	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:     13,
		VShard:      13,
		WAL:         w,
		Cold:        cold,
		Clock:       clk,
		AutoPersist: false,
	})
	if err != nil {
		t.Fatalf("OpenShard: %v", err)
	}
	defer func() { _ = sh.Close() }()

	now := clk.NowMS()
	ptr := perfFixPtr(1, 1, 1, 13, 13)
	for i := 0; i < 3; i++ {
		if _, err := sh.Table().Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			GroupID: makeGroupIDWithTS(now, uint64(i+1)),
			ItemID:  []byte(fmt.Sprintf("sh-bound-%d", i)),
			AtMS:    now + int64(i),
			Payload: []byte("p"),
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}

	// Persist ONLY up to LSN 2 in wal.ckpt, while Table has appliedLSN=3 AND
	// artificially raise Table.persistedCommitLSN to 3 (simulating a stale or
	// direct Table.SetPersistedCommitLSN call above wal.PersistedCommittedLSN).
	if err := sh.PersistCommit(2); err != nil {
		t.Fatalf("PersistCommit(2): %v", err)
	}
	sh.Table().SetPersistedCommitLSN(3)

	// Shard.FlushAndCheckpoint MUST clamp to min(wal.PersistedCommittedLSN=2,
	// committedLSN=3, ShardDurableLSN=3) == 2, so applied=3 > 2 MUST NOT write
	// a checkpoint at LSN 3!
	ckptLSN, err := sh.FlushAndCheckpoint(ctx)
	if err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}
	if ckptLSN > 2 {
		t.Fatalf("Shard.FlushAndCheckpoint violated durable/persisted bound: ckptLSN=%d > wal.PersistedCommittedLSN=2", ckptLSN)
	}
	if got, ok := cold.LatestCheckpoint(13); ok && got.CheckpointLSN > 2 {
		t.Fatalf("cold store published ckptLSN=%d > wal.PersistedCommittedLSN=2", got.CheckpointLSN)
	}

	// Once wal.ckpt persists LSN 3, FlushAndCheckpoint advances cleanly to 3.
	if err := sh.PersistCommit(3); err != nil {
		t.Fatalf("PersistCommit(3): %v", err)
	}
	ckptLSN, err = sh.FlushAndCheckpoint(ctx)
	if err != nil {
		t.Fatalf("FlushAndCheckpoint after PersistCommit(3): %v", err)
	}
	if ckptLSN != 3 {
		t.Fatalf("expected ckptLSN=3 after PersistCommit(3), got %d", ckptLSN)
	}
}

func TestP2_SketchRegistryNewGroupInitAndTrackerPtrByHashNoLeak(t *testing.T) {
	// 1. Verify P2 #9: UpdateBucketDepth on a brand-new groupSketch initializes
	//    backlog=newDepth and hist.UpdateDepth(0, newDepth) instead of drifting.
	reg := newSketchRegistry()
	var scope [16]byte
	scope[0] = 0xAA

	reg.UpdateBucketDepth(scope, 5, 6)
	snap, ok := reg.Snapshot(scope)
	if !ok {
		t.Fatal("expected sketch snapshot for scope")
	}
	if snap.BacklogSize != 6 {
		t.Fatalf("new groupSketch backlog=%d want 6", snap.BacklogSize)
	}
	reg.Clear()
	reg.UpdateBucketDepth(scope, 5, 4)
	snap2, ok := reg.Snapshot(scope)
	if !ok {
		t.Fatal("expected sketch snapshot after Clear")
	}
	if snap2.BacklogSize != 4 {
		t.Fatalf("new groupSketch after Clear with shrinking depth: backlog=%d want 4", snap2.BacklogSize)
	}

	// 2. Verify P2 #7: RestoreFromCheckpoint does NOT leak ptrByHash for a
	//    parked pointer with ColdCount == 0 and zero live items.
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{VShard: 1, Log: log, Clock: clk})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	ptrParked := perfFixPtr(1, 1, 1, 99, 99)
	if err := tbl.ParkBucket(ctx, ParkBucketReq{Pointer: ptrParked, WakeAtMS: clk.NowMS() + 60_000}); err != nil {
		t.Fatalf("ParkBucket: %v", err)
	}
	ckpt, wrote, err := tbl.SpillAndCheckpoint(ctx, tbl.appliedLSN.Load())
	if err != nil || !wrote {
		t.Fatalf("SpillAndCheckpoint: wrote=%v err=%v", wrote, err)
	}

	log2 := NewLocalLog()
	tbl2, err := NewTable(TableOptions{VShard: 1, Log: log2, Clock: clk})
	if err != nil {
		t.Fatalf("NewTable 2: %v", err)
	}
	defer func() { _ = tbl2.Close() }()
	log2.BindTable(tbl2)
	if err := tbl2.RestoreFromCheckpoint(ckpt); err != nil {
		t.Fatalf("RestoreFromCheckpoint: %v", err)
	}
	tbl2.trackerMu.Lock()
	ptrByHashLen := len(tbl2.tracker.ptrByHash)
	tbl2.trackerMu.Unlock()
	if ptrByHashLen != 0 {
		t.Fatalf("expected 0 ptrByHash entries for empty parked pointer after RestoreFromCheckpoint, got %d", ptrByHashLen)
	}
}
