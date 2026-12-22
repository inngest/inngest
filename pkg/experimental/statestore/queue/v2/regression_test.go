package queuev2

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// TestPartitionConcurrentCloseAndLifecycle hammers concurrent Primary RPCs,
// canceled contexts, Checkpoint, Role/Epoch transitions, and DeferEngineApply
// while racing with Close() under -race -tags="lockrank invariants", and
// verifies external Arena handles (!ownsArena) are completely freed on Close().
func TestPartitionConcurrentCloseAndLifecycle(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))

	// Use an external shared Arena (!ownsArena) so we can verify Close() frees
	// every live hot handle with zero Arena bytes leaked.
	sharedArena := NewArena(ArenaConfig{
		MaxBytes: 4 << 20,
	})
	defer sharedArena.Close()

	var onEnvOrderMu sync.Mutex
	var lastEnvSeq partition.PartitionSeq

	r := newTestReplica(t, 501, clk, 31, 1, RolePrimary, func(c *Config) {
		c.Arena = sharedArena
		c.HotHeadMaxItems = 8
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			// Verify strict FirstSeq ordering of OnEnvelope delivery.
			onEnvOrderMu.Lock()
			defer onEnvOrderMu.Unlock()
			if env.FirstSeq <= lastEnvSeq {
				return fmt.Errorf("out-of-order OnEnvelope: got %d <= prev %d", env.FirstSeq, lastEnvSeq)
			}
			lastEnvSeq = env.FirstSeq
			return nil
		}
	})

	ptrs := []queue.PointerKey{
		makePtr(1, 1, 1),
		makePtr(1, 2, 2),
		makePtr(1, 3, 3),
	}

	// Pre-seed items so claims/extends/acks have work immediately.
	for i := 0; i < 12; i++ {
		_, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrs[i%len(ptrs)],
			ItemID:  []byte(fmt.Sprintf("seed-%03d", i)),
			AtMS:    clk.NowMS(),
			Payload: bytes.Repeat([]byte("S"), 256),
		})
		if err != nil {
			t.Fatalf("seed enqueue %d: %v", i, err)
		}
	}

	var seqErr atomic.Value
	var wg sync.WaitGroup
	stop := make(chan struct{})

	// Writers with mix of normal and short-canceled contexts (exercises abort+drain).
	for g := 0; g < 4; g++ {
		gid := g
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				select {
				case <-stop:
					return
				default:
				}
				callCtx := ctx
				if i%7 == 0 {
					cctx, cancel := context.WithCancel(ctx)
					cancel()
					callCtx = cctx
				}
				_, err := r.part.Enqueue(callCtx, queue.EnqueueReq{
					Pointer: ptrs[(gid+i)%len(ptrs)],
					ItemID:  []byte(fmt.Sprintf("g%d-item-%03d", gid, i)),
					AtMS:    clk.NowMS(),
					Payload: bytes.Repeat([]byte("P"), 200),
				})
				if err != nil && !errors.Is(err, queue.ErrClosed) &&
					!errors.Is(err, ErrNotPrimary) && !errors.Is(err, context.Canceled) &&
					!errors.Is(err, queue.ErrFenced) {
					seqErr.CompareAndSwap(nil, fmt.Sprintf("enqueue unexpected err: %v", err))
				}
			}
		}()
	}

	// Claimers + ConfirmLease + ExtendLease + Requeue + AckLease + Scavenge.
	for g := 0; g < 3; g++ {
		gid := g
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 30; i++ {
				select {
				case <-stop:
					return
				default:
				}
				prov := i%2 == 0
				res, err := r.part.ClaimBatch(ctx, ClaimBatchReq{
					Pointer:     ptrs[(gid+i)%len(ptrs)],
					MaxItems:    2,
					Provisional: prov,
					LeaseTTLMS:  5000,
					ClientID:    "race-w",
				})
				if err != nil {
					continue
				}
				for _, it := range res.Items {
					tok := it.Token
					if prov {
						cr, cerr := r.part.ConfirmLease(ctx, ConfirmLeaseReq{
							ItemKey: it.ItemKey, Token: tok, LeaseTTLMS: 5000,
						})
						if cerr != nil {
							continue
						}
						tok = cr.Token
					}
					switch i % 3 {
					case 0:
						_ = r.part.ExtendLease(ctx, ExtendLeaseReq{ItemKey: it.ItemKey, Token: tok, NewLeaseTTLMS: 5000})
						_ = r.part.AckLease(ctx, AckLeaseReq{ItemKey: it.ItemKey, Token: tok})
					case 1:
						_ = r.part.Requeue(ctx, RequeueReq{ItemKey: it.ItemKey, Token: tok, NewAtMS: clk.NowMS()})
					default:
						_ = r.part.AckLease(ctx, AckLeaseReq{ItemKey: it.ItemKey, Token: tok})
					}
				}
				_, _ = r.part.Scavenge(ctx, queue.ScavengeReq{MaxItems: 4})
			}
		}()
	}

	// Checkpointer + role/epoch flipper.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 6; i++ {
			select {
			case <-stop:
				return
			default:
			}
			_, _ = r.part.Checkpoint(ctx)
			if i == 2 {
				_ = r.part.SetOwnershipEpoch(2)
			}
			if i == 4 {
				r.part.SetRole(RoleFollower)
				r.part.SetRole(RolePrimary)
			}
			time.Sleep(time.Millisecond)
		}
	}()

	// Let goroutines race, then Close() mid-flight!
	time.Sleep(8 * time.Millisecond)
	if err := r.part.Close(); err != nil {
		t.Fatalf("Partition.Close during concurrent traffic: %v", err)
	}
	close(stop)
	wg.Wait()

	if v := seqErr.Load(); v != nil {
		t.Fatalf("concurrent lifecycle error: %v", v)
	}
	// Verify external shared Arena has ZERO leaked hot handles after Close()!
	if live := sharedArena.Stats().LiveBytes; live != 0 {
		t.Fatalf("external Arena leaked %d LiveBytes after Close()", live)
	}
}

// TestPartitionTwoPartitionElasticBudgetReclaim wires two Partitions to one
// shared ElasticArenaBudget and verifies Partition.TryReclaimBytes actively
// spills hot items to coldstore without losing items, leaking Arena handles,
// or duplicating items across crash+reopen.
func TestPartitionTwoPartitionElasticBudgetReclaim(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC))

	budget := NewElasticArenaBudget(ArenaBudgetConfig{
		TotalBytes:            48 << 10, // 48 KiB total across BOTH partitions
		ReservedHeadroomBytes: 8 << 10,
		TenantSoftCapBytes:    8 << 10,
		ChunkBytes:            4 << 10,
		PerArenaFloorBytes:    4 << 10,
	})
	defer budget.Close()

	p1 := newTestReplica(t, 511, clk, 41, 1, RolePrimary, func(c *Config) {
		c.Budget = budget
		c.HotHeadMaxItems = 256
	})
	p2 := newTestReplica(t, 512, clk, 42, 1, RolePrimary, func(c *Config) {
		c.Budget = budget
		c.HotHeadMaxItems = 256
	})

	ptr1 := makePtr(1, 1, 1)
	ptr2 := makePtr(2, 2, 2)
	now := clk.NowMS()

	// Partition 1 fills hot Arena (~32 KiB).
	const p1Count = 16
	for i := 0; i < p1Count; i++ {
		if _, err := p1.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr1,
			ItemID:  []byte(fmt.Sprintf("p1-item-%02d", i)),
			AtMS:    now + int64(i*10),
			Payload: bytes.Repeat([]byte{byte('A' + i%20)}, 1800),
		}); err != nil {
			t.Fatalf("p1 enqueue %d: %v", i, err)
		}
	}
	if p1.part.Stats().HotItems == 0 {
		t.Fatalf("expected p1 to hold hot items before reclaim")
	}

	// Partition 2 enqueues aggressively -> ElasticArenaBudget actively calls
	// p1.part.TryReclaimBytes to reclaim chunks for p2!
	const p2Count = 16
	for i := 0; i < p2Count; i++ {
		if _, err := p2.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr2,
			ItemID:  []byte(fmt.Sprintf("p2-item-%02d", i)),
			AtMS:    now + int64(i*10),
			Payload: bytes.Repeat([]byte{byte('a' + i%20)}, 1800),
		}); err != nil {
			t.Fatalf("p2 enqueue %d: %v", i, err)
		}
	}

	// Directly exercise TryReclaimBytes as well and verify > 0 bytes reclaimed!
	reclaimed := p1.part.TryReclaimBytes(8 << 10)
	if reclaimed == 0 && p1.part.Stats().ColdItems == 0 {
		t.Fatalf("expected TryReclaimBytes / budget pressure to spill p1 items to coldstore")
	}
	if p1.part.Stats().HotItems+p1.part.Stats().ColdItems != p1Count {
		t.Fatalf("p1 total items=%d (hot=%d cold=%d), want %d",
			p1.part.Stats().HotItems+p1.part.Stats().ColdItems,
			p1.part.Stats().HotItems, p1.part.Stats().ColdItems, p1Count)
	}

	// Checkpoint p1, crash, reopen, and verify EVERY single p1 item is delivered
	// exactly once with exact payload bytes and 0 Arena leaks!
	if _, err := p1.part.Checkpoint(ctx); err != nil {
		t.Fatalf("p1 Checkpoint: %v", err)
	}
	p1.crashAndReopen(t, 41, 1, RolePrimary, func(c *Config) {
		c.HotHeadMaxItems = 256
	})

	clk.Advance(time.Second)
	gotP1 := make(map[string]int)
	for {
		res, err := p1.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr1, MaxItems: 10})
		if err != nil {
			t.Fatalf("p1 ClaimBatch: %v", err)
		}
		if len(res.Items) == 0 {
			break
		}
		for _, it := range res.Items {
			gotP1[string(it.ItemID)]++
			if err := p1.part.AckLease(ctx, AckLeaseReq{ItemKey: it.ItemKey, Token: it.Token}); err != nil {
				t.Fatalf("p1 AckLease: %v", err)
			}
		}
	}
	if len(gotP1) != p1Count {
		t.Fatalf("p1 delivered %d unique items, want %d", len(gotP1), p1Count)
	}
	for id, cnt := range gotP1 {
		if cnt != 1 {
			t.Fatalf("p1 item %q delivered %d times (duplicate/resurrection!)", id, cnt)
		}
	}
	if live := p1.part.Arena().Stats().LiveBytes; live != 0 {
		t.Fatalf("p1 Arena leaked %d LiveBytes after drain", live)
	}
}

// TestPartitionDeferApplyLagAndCrashModes exercises:
//   - Lagging DeferEngineApply interleaved with CancelItem, SetOwnershipEpoch, and Checkpoint
//   - Post-checkpoint epoch-3 crash/reopen bounce-back with FirstSeq > AppliedSeq
//   - Checkpoint + crash with a leased cold item + tombstones + parked bucket + pointerPriorities + groupPtrs
//     under both PowerLossReorderSubset and PowerLossTornPage
//   - ErrCorruptCheckpoint on truncated/corrupt/oversized-count checkpoint blobs
//   - AckCheckpointPersisted when cfg.FS == nil
func TestPartitionDeferApplyLagAndCrashModes(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 10, 3, 0, 0, 0, 0, time.UTC))

	// Part A: FS == nil keeps WALReclaimFloor pinned until AckCheckpointPersisted.
	rNoFS := newTestReplica(t, 521, clk, 51, 1, RolePrimary, func(c *Config) {
		c.FS = nil
	})
	ptrA := makePtr(1, 1, 1)
	if _, err := rNoFS.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrA, ItemID: []byte("nofs-1"), AtMS: clk.NowMS(), Payload: []byte("v"),
	}); err != nil {
		t.Fatalf("Enqueue nofs: %v", err)
	}
	ckptNoFS, err := rNoFS.part.Checkpoint(ctx)
	if err != nil {
		t.Fatalf("Checkpoint nofs: %v", err)
	}
	if floor := rNoFS.part.WALReclaimFloor(); floor == 0 {
		t.Fatalf("expected WALReclaimFloor pinned when FS==nil before AckCheckpointPersisted")
	}
	if err := rNoFS.part.AckCheckpointPersisted(ckptNoFS.CheckpointSeq, ckptNoFS.CheckpointWALSeq); err != nil {
		t.Fatalf("AckCheckpointPersisted nofs: %v", err)
	}
	if floor := rNoFS.part.WALReclaimFloor(); floor != 0 {
		t.Fatalf("expected WALReclaimFloor=0 after AckCheckpointPersisted, got %d", floor)
	}

	// Part B: Lagging DeferEngineApply + CancelItem + SetOwnershipEpoch + Checkpoint +
	// post-checkpoint epoch-3 bounce-back with FirstSeq > AppliedSeq!
	r := newTestReplica(t, 522, clk, 52, 1, RolePrimary, func(c *Config) {
		c.DeferEngineApply = true
	})
	ptrB := makePtr(2, 20, 200)
	now := clk.NowMS()
	g1 := makeGroupID(now, 1)

	// Stage 3 envelopes: Enqueue hot, Enqueue cold, CancelItem on hot.
	env1, _ := r.part.PrepareEnvelope([]WALOp{makeEnqueueWALOp(queue.EnqueueReq{
		Pointer: ptrB, ItemID: []byte("lag-hot"), GroupID: g1, AtMS: now, Payload: []byte("h"),
	}, queue.HashItemID([]byte("lag-hot")), now)})
	env1.GroupLSN = 10
	env2, _ := r.part.PrepareEnvelope([]WALOp{makeEnqueueWALOp(queue.EnqueueReq{
		Pointer: ptrB, ItemID: []byte("lag-cold"), GroupID: g1, AtMS: now + 120_000, Payload: []byte("c"),
	}, queue.HashItemID([]byte("lag-cold")), now)})
	env2.GroupLSN = 20
	env3, _ := r.part.PrepareEnvelope([]WALOp{{
		Kind: OpCancelItem, NowMS: now, Pointer: ptrB, ItemKey: queue.HashItemID([]byte("lag-hot")),
	}})
	env3.GroupLSN = 30

	for _, e := range []partition.MutationEnvelope{env1, env2, env3} {
		if err := r.part.StageEnvelope(e); err != nil {
			t.Fatalf("StageEnvelope(%d): %v", e.FirstSeq, err)
		}
	}
	r.part.CommitUpTo(3)
	// Apply only 1 op, then Checkpoint mid-lag, then apply remaining 2 ops!
	if ok, _, err := r.part.ApplyNextCommitted(ctx); err != nil || !ok {
		t.Fatalf("ApplyNextCommitted 1: ok=%v err=%v", ok, err)
	}
	// GroupLSN (10) != PartitionSeq (1): verify WALReclaimFloor uses GroupLSN=10.
	if floor := r.part.WALReclaimFloor(); floor != 10 {
		t.Fatalf("expected WALReclaimFloor=GroupLSN(10), got %d", floor)
	}
	if _, err := r.part.Checkpoint(ctx); err != nil {
		t.Fatalf("Checkpoint mid-lag: %v", err)
	}
	if n, err := r.part.ApplyAllCommitted(ctx); err != nil || n != 2 {
		t.Fatalf("ApplyAllCommitted remaining 2: n=%d err=%v", n, err)
	}
	// OpCancelItem at GroupLSN=30 must pin WALReclaimFloor <= 30.
	if floor := r.part.WALReclaimFloor(); floor == 0 || floor > 30 {
		t.Fatalf("expected WALReclaimFloor pinned <= 30 after OpCancelItem, got %d", floor)
	}

	// Bump to epoch 3, checkpoint, crash, reopen with config epoch=1 (verifying
	// checkpoint restores epoch=3!), and replay a stale epoch-1 envelope whose
	// FirstSeq > AppliedSeq -> must fail with ErrEpochStale.
	if err := r.part.SetOwnershipEpoch(3); err != nil {
		t.Fatalf("SetOwnershipEpoch(3): %v", err)
	}
	if _, err := r.part.Checkpoint(ctx); err != nil {
		t.Fatalf("Checkpoint epoch 3: %v", err)
	}
	r.crashAndReopen(t, 52, 1, RolePrimary, nil)
	if gotEpoch := r.part.OwnershipEpoch(); gotEpoch != 3 {
		t.Fatalf("expected checkpoint restore to raise OwnershipEpoch to 3, got %d", gotEpoch)
	}
	staleHighSeq, err := EncodeEnvelope(52, 1, r.part.AppliedSeq()+5, []WALOp{{Kind: OpCancelGroup, GroupID: g1}})
	if err != nil {
		t.Fatalf("EncodeEnvelope staleHighSeq: %v", err)
	}
	if err := r.part.ApplyEnvelope(ctx, staleHighSeq); !errors.Is(err, ErrEpochStale) {
		t.Fatalf("expected ErrEpochStale on post-checkpoint bounce-back FirstSeq>AppliedSeq, got %v", err)
	}

	// Part C: Checkpoint + crash with actively LEASED cold item + tombstones +
	// parked bucket + pointerPriorities + groupPtrs under PowerLossReorderSubset
	// AND PowerLossTornPage!
	for _, mode := range []sim.PowerLossMode{sim.PowerLossReorderSubset, sim.PowerLossTornPage} {
		rc := newTestReplica(t, 525+int64(mode), clk, 53, 1, RolePrimary, nil)
		ptrC := makePtr(3, 30, 300)
		ptrPark := makePtr(3, 30, 301)
		gLive := makeGroupID(clk.NowMS(), 10)
		gDead := makeGroupID(clk.NowMS(), 11)

		coldPay := bytes.Repeat([]byte("LEASED-COLD-"), 32)
		if _, err := rc.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrC, ItemID: []byte("leased-cold"), GroupID: gLive, AtMS: clk.NowMS() + 120_000, Payload: coldPay,
		}); err != nil {
			t.Fatalf("enqueue leased-cold: %v", err)
		}
		if _, err := rc.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrC, ItemID: []byte("dead-item"), GroupID: gDead, AtMS: clk.NowMS() + 120_000, Payload: []byte("x"),
		}); err != nil {
			t.Fatalf("enqueue dead-item: %v", err)
		}
		if err := rc.part.CancelItem(ctx, queue.CancelItemReq{
			Pointer: ptrC, ItemIDHash: queue.HashItemID([]byte("dead-item")),
		}); err != nil {
			t.Fatalf("CancelItem: %v", err)
		}
		if err := rc.part.SetScopePriority(ctx, queue.SetScopePriorityReq{
			Level: queue.ScopeLevelPointer, Pointer: ptrC, Priority: 77, Version: 1, Explicit: true,
		}); err != nil {
			t.Fatalf("SetScopePriority pointer: %v", err)
		}

		// Advance clock so leased-cold is due, claim it, and park ptrPark right before Checkpoint!
		clk.Advance(130 * time.Second)
		if err := rc.part.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptrPark, TTLMS: 60_000}); err != nil {
			t.Fatalf("ParkBucket: %v", err)
		}
		cl, err := rc.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptrC, MaxItems: 5, LeaseTTLMS: 60_000})
		if err != nil || len(cl.Items) != 1 || string(cl.Items[0].ItemID) != "leased-cold" {
			t.Fatalf("claim leased-cold: %+v err=%v", cl, err)
		}
		ckptC, err := rc.part.Checkpoint(ctx)
		if err != nil {
			t.Fatalf("Checkpoint before power-loss mode %v: %v", mode, err)
		}

		// Write an unsynced post-checkpoint op so PowerLossReorderSubset/TornPage
		// actually has dirty data to drop/tear!
		_, _ = rc.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrC, ItemID: []byte("unckpt-tail"), AtMS: clk.NowMS(), Payload: []byte("tail"),
		})

		_ = rc.part.Close()
		_ = rc.cstore.Close()
		_ = rc.clog.Close()
		_ = rc.memPart.Close()
		rc.fs.Crash(mode)
		if err := rc.memPool.DBForGroup(1).Crash(); err != nil {
			t.Fatalf("MemDB.Crash mode %v: %v", mode, err)
		}

		clog2, err := coldlog.Open(coldlog.Config{
			FS: rc.fs, Clock: rc.clk, IOPool: rc.ioPool, ReadPool: rc.readPool,
			PartitionID: 53, Epoch: 1, SegmentTargetBytes: 256 << 10, FlushThreshold: 64 << 10,
		})
		if err != nil {
			t.Fatalf("coldlog reopen mode %v: %v", mode, err)
		}
		mh2, err := rc.memPool.OpenPartition(1, 53)
		if err != nil {
			t.Fatalf("OpenPartition mode %v: %v", mode, err)
		}
		idx2 := coldstore.NewMemBackend(mh2)
		cs2, err := coldstore.Open(coldstore.Config{ColdLog: clog2, Index: idx2, Clock: rc.clk})
		if err != nil {
			t.Fatalf("coldstore reopen mode %v: %v", mode, err)
		}
		p2, err := Open(ctx, Config{
			PartitionID: 53, OwnershipEpoch: 1, Role: RolePrimary,
			ColdStore: cs2, Index: idx2, FS: rc.fs, Clock: rc.clk,
		})
		if err != nil {
			t.Fatalf("Partition reopen mode %v: %v", mode, err)
		}
		rc.clog, rc.memPart, rc.idx, rc.cstore, rc.part = clog2, mh2, idx2, cs2, p2

		// Verify actively leased cold item, pointer priority, parked bucket, and tombstone survived!
		gotPay, err := rc.part.ReadLeasedPayload(ctx, cl.Items[0].ItemKey)
		if err != nil || !bytes.Equal(gotPay, coldPay) {
			t.Fatalf("mode %v ReadLeasedPayload after crash: err=%v match=%v", mode, err, bytes.Equal(gotPay, coldPay))
		}
		if rc.part.ResolvePriority(ptrC) != 77 {
			t.Fatalf("mode %v lost pointerPriority across checkpoint+crash: got %d", mode, rc.part.ResolvePriority(ptrC))
		}
		parkedRes, err := rc.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptrPark, MaxItems: 1})
		if err != nil || !parkedRes.Parked {
			t.Fatalf("mode %v lost parked bucket across checkpoint+crash: %+v err=%v", mode, parkedRes, err)
		}
		// Canceled dead-item must remain absent after checkpoint and crash
		// while its superseded item-cancel tombstone was pruned at Checkpoint.
		if _, err := rc.part.GetItem(ctx, queue.HashItemID([]byte("dead-item"))); !errors.Is(err, queue.ErrNotFound) {
			t.Fatalf("mode %v resurrected canceled dead-item across crash: err=%v", mode, err)
		}

		// Verify ErrCorruptCheckpoint on truncated, bit-flipped, and malicious huge-count blobs.
		if err := rc.part.RestoreFromCheckpoint(ctx, ckptC.Data[:len(ckptC.Data)/2]); !errors.Is(err, ErrCorruptCheckpoint) {
			t.Fatalf("truncated checkpoint: want ErrCorruptCheckpoint, got %v", err)
		}
		flipped := append([]byte(nil), ckptC.Data...)
		flipped[20] ^= 0xFF
		if err := rc.part.RestoreFromCheckpoint(ctx, flipped); !errors.Is(err, ErrCorruptCheckpoint) {
			t.Fatalf("bit-flipped checkpoint: want ErrCorruptCheckpoint, got %v", err)
		}
		// Craft a full 54-byte CRC32C-valid header (magic, ver=2, partID=53, epoch=1,
		// ckptSeq=1, ckptWALSeq=1, nextQID=1, descCount=0xFFFFFFFF + valid CRC) so
		// it passes CRC verification and exercises the descCount OOM pre-alloc guard.
		var bomb []byte
		bomb = binary.BigEndian.AppendUint32(bomb, checkpointMagic)
		bomb = binary.BigEndian.AppendUint16(bomb, checkpointVersion)
		bomb = binary.BigEndian.AppendUint64(bomb, 53) // partID
		bomb = binary.BigEndian.AppendUint64(bomb, 1)  // epoch
		bomb = binary.BigEndian.AppendUint64(bomb, 1)  // ckptSeq
		bomb = binary.BigEndian.AppendUint64(bomb, 1)  // ckptWALSeq
		bomb = binary.BigEndian.AppendUint64(bomb, 1)  // nextQID
		bomb = binary.BigEndian.AppendUint32(bomb, math.MaxUint32)
		bomb = binary.BigEndian.AppendUint32(bomb, crc32.Checksum(bomb, crc32cTable))
		if len(bomb) != 54 {
			t.Fatalf("unexpected bomb size %d, want 54", len(bomb))
		}
		if err := rc.part.RestoreFromCheckpoint(ctx, bomb); !errors.Is(err, ErrCorruptCheckpoint) {
			t.Fatalf("malicious huge-count checkpoint: want ErrCorruptCheckpoint, got %v", err)
		}
	}
}

// TestPartitionRealPebblePoolCrashClone exercises Queue v2 over the REAL
// pebblepool.Pool + pebblepool.QueueComparer + vfs.NewCrashableMem().CrashClone
// + coldstore.NewPebbleBackend (not just MemPool!).
func TestPartitionRealPebblePoolCrashClone(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 10, 4, 0, 0, 0, 0, time.UTC))

	pebFS := vfs.NewCrashableMem()
	coldFS := sim.NewSimFS(sim.NewRand(531))
	coldFS.SetRequireAlignedIO(coldlog.PageSize)
	ioPool := sys.NewIOPool(0, true)
	defer ioPool.Close()
	rp, err := coldlog.NewReadBufferPool(coldlog.ReadBufferPoolConfig{MaxNodeBytes: 8 << 20, MaxTenantBytes: 4 << 20})
	if err != nil {
		t.Fatalf("ReadBufferPool: %v", err)
	}
	defer rp.Close()

	openWith := func(pfs vfs.FS, create bool) (*pebblepool.Pool, *pebblepool.PartitionHandle, *coldlog.Store, *coldstore.Store, *Partition, *pebble.Cache) {
		cache := pebble.NewCache(8 << 20)
		pool, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:                "/q2-pebble",
			FS:                 pfs,
			Class:              pebblepool.ClassQueue,
			NumDBs:             1,
			Cache:              cache,
			MemTableBytes:      2 << 20,
			DisableAutoReclaim: true,
		})
		if err != nil {
			t.Fatalf("pebblepool.Open: %v", err)
		}
		var ph *pebblepool.PartitionHandle
		if create {
			ph, err = pool.DBForGroup(1).CreatePartition(ctx, 1, 61, 1)
			if err != nil {
				t.Fatalf("CreatePartition: %v", err)
			}
			if err := pool.DBForGroup(1).FlushContext(ctx); err != nil {
				t.Fatalf("FlushContext: %v", err)
			}
		} else {
			ph, err = pool.DBForGroup(1).OpenPartition(1, 61)
			if err != nil {
				t.Fatalf("OpenPartition: %v", err)
			}
		}
		clog, err := coldlog.Open(coldlog.Config{
			FS: coldFS, Clock: clk, IOPool: ioPool, ReadPool: rp,
			PartitionID: 61, Epoch: 1, SegmentTargetBytes: 256 << 10, FlushThreshold: 32 << 10,
		})
		if err != nil {
			t.Fatalf("coldlog.Open: %v", err)
		}
		idx := coldstore.NewPebbleBackend(ph)
		cs, err := coldstore.Open(coldstore.Config{ColdLog: clog, Index: idx, Clock: clk})
		if err != nil {
			t.Fatalf("coldstore.Open: %v", err)
		}
		p, err := Open(ctx, Config{
			PartitionID: 61, OwnershipEpoch: 1, Role: RolePrimary,
			ColdStore: cs, Index: idx, FS: coldFS, Clock: clk,
		})
		if err != nil {
			t.Fatalf("Partition.Open: %v", err)
		}
		return pool, ph, clog, cs, p, cache
	}

	var walLog []partition.MutationEnvelope
	pool1, ph1, clog1, cs1, p1, cache1 := openWith(pebFS, true)
	p1.cfg.OnEnvelope = func(env partition.MutationEnvelope) error {
		walLog = append(walLog, env)
		return nil
	}

	ptr := makePtr(9, 90, 900)
	now := clk.NowMS()
	if _, err := p1.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("peb-hot"), AtMS: now, Payload: []byte("hot-payload"),
	}); err != nil {
		t.Fatalf("enqueue hot: %v", err)
	}
	if _, err := p1.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("peb-cold"), AtMS: now + 120_000, Payload: bytes.Repeat([]byte("Z"), 512),
	}); err != nil {
		t.Fatalf("enqueue cold: %v", err)
	}
	ckpt, err := p1.Checkpoint(ctx)
	if err != nil {
		t.Fatalf("Checkpoint real Pebble: %v", err)
	}
	// Post-checkpoint write lost on crash and recovered via WAL replay!
	if _, err := p1.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("peb-post"), AtMS: now + 130_000, Payload: []byte("post-cold"),
	}); err != nil {
		t.Fatalf("enqueue post-ckpt: %v", err)
	}

	crashedPebFS := pebFS.CrashClone(vfs.CrashCloneCfg{})
	_ = p1.Close()
	_ = cs1.Close()
	_ = clog1.Close()
	_ = ph1.Close()
	_ = pool1.Close()
	cache1.Unref()
	coldFS.Crash(sim.PowerLossDropAll)

	pool2, ph2, clog2, cs2, p2, cache2 := openWith(crashedPebFS, false)
	defer func() {
		_ = p2.Close()
		_ = cs2.Close()
		_ = clog2.Close()
		_ = ph2.Close()
		_ = pool2.Close()
		cache2.Unref()
	}()

	if p2.CheckpointSeq() != ckpt.CheckpointSeq {
		t.Fatalf("real Pebble crash reopen CheckpointSeq=%d != %d", p2.CheckpointSeq(), ckpt.CheckpointSeq)
	}
	for _, env := range walLog {
		if env.FirstSeq > p2.AppliedSeq() {
			if err := p2.ApplyEnvelope(ctx, env); err != nil {
				t.Fatalf("replay post-ckpt env %d: %v", env.FirstSeq, err)
			}
		}
	}

	clk.Advance(180 * time.Second)
	res, err := p2.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 10})
	if err != nil || len(res.Items) != 3 {
		t.Fatalf("real Pebble recovered ClaimBatch: len=%d err=%v", len(res.Items), err)
	}
	want := []string{"peb-hot", "peb-cold", "peb-post"}
	for i, w := range want {
		if string(res.Items[i].ItemID) != w {
			t.Fatalf("item[%d] = %q, want %q", i, string(res.Items[i].ItemID), w)
		}
	}
}

// TestPartitionReplicaPlacementMismatchAndCodecHardening covers:
//   - OpConfirmLease deterministic Follower apply (never branching on p.prov/Role)
//   - Primary (hot) vs Follower (cold) placement mismatch on Requeue, Scavenge, CancelItem
//   - Stale Scavenge racing with ExtendLease is a clean no-op
//   - Cold poison-pill ScavengeCount persistence & ScavengeDropLimit drop
//   - Cold ClaimBatch pagination past >32 bounded BulkCancel tombstones
//   - Pointerless CancelItem (Pointer == zero)
//   - EnqueueBatch intra-batch dup rejection + decodeWALOp hardening
func TestPartitionReplicaPlacementMismatchAndCodecHardening(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC))

	// Primary keeps items HOT (HotHeadMaxItems=64); Follower forces items COLD (HotHeadMaxItems=1)!
	flw := newTestReplica(t, 542, clk, 71, 1, RoleFollower, func(c *Config) {
		c.HotHeadMaxItems = 1
		c.ScavengeDropLimit = 3
	})
	pri := newTestReplica(t, 541, clk, 71, 1, RolePrimary, func(c *Config) {
		c.HotHeadMaxItems = 64
		c.ScavengeDropLimit = 3
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			flw.fsSpy.trackFollower.Store(true)
			flw.idxSpy.trackFollower.Store(true)
			err := flw.part.ApplyEnvelope(ctx, env)
			flw.idxSpy.trackFollower.Store(false)
			flw.fsSpy.trackFollower.Store(false)
			return err
		}
	})

	ptr := makePtr(7, 70, 700)
	now := clk.NowMS()
	for i := 0; i < 4; i++ {
		if _, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("mismatch-%d", i)),
			AtMS:    now + int64(i*10),
			Payload: []byte(fmt.Sprintf("pay-%d", i)),
		}); err != nil {
			t.Fatalf("enqueue %d: %v", i, err)
		}
	}
	// Primary has all 4 hot; Follower spilled 3 to cold!
	if pri.part.Stats().HotItems != 4 || flw.part.Stats().ColdItems != 3 {
		t.Fatalf("expected placement mismatch (pri hot=4, flw cold=3), got pri=%+v flw=%+v", pri.part.Stats(), flw.part.Stats())
	}

	// Advance clock so all 4 items (now..now+30ms) are due!
	clk.Advance(100 * time.Millisecond)

	// Provisional Claim + ConfirmLease, then Requeue changing AtMS + Payload.
	prov, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 2, Provisional: true, LeaseTTLMS: 5000})
	if err != nil || len(prov.Items) != 2 {
		t.Fatalf("prov claim: %+v err=%v", prov, err)
	}
	conf0, err := pri.part.ConfirmLease(ctx, ConfirmLeaseReq{ItemKey: prov.Items[0].ItemKey, Token: prov.Items[0].Token, LeaseTTLMS: 5000})
	if err != nil {
		t.Fatalf("ConfirmLease 0: %v", err)
	}
	conf1, err := pri.part.ConfirmLease(ctx, ConfirmLeaseReq{ItemKey: prov.Items[1].ItemKey, Token: prov.Items[1].Token, LeaseTTLMS: 5000})
	if err != nil {
		t.Fatalf("ConfirmLease 1: %v", err)
	}

	// Requeue item 1 (hot on Primary, cold on Follower!) with new AtMS + Payload.
	if err := pri.part.Requeue(ctx, RequeueReq{
		ItemKey: prov.Items[1].ItemKey, Token: conf1.Token,
		NewAtMS: now + 50, ReplacePayload: true, Payload: []byte("updated-pay-1"),
	}); err != nil {
		t.Fatalf("Requeue mismatch: %v", err)
	}

	// Scavenge item 0 after lease expiry (hot on Primary, cold on Follower? item 0 was hot on both,
	// so claim item 2 which IS cold on Follower and scavenge it!).
	c2, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 1000})
	if err != nil || len(c2.Items) != 1 {
		t.Fatalf("claim item 2: %+v err=%v", c2, err)
	}
	// Verify ExtendLease vs stale OpScavenge race guard:
	// Extend conf0 well past nowMS, then directly apply a stale OpScavenge with old NowMS!
	if err := pri.part.ExtendLease(ctx, ExtendLeaseReq{
		ItemKey: prov.Items[0].ItemKey, Token: conf0.Token, NewLeaseTTLMS: 30_000,
	}); err != nil {
		t.Fatalf("ExtendLease 0: %v", err)
	}
	staleScavEnv, err := EncodeEnvelope(71, 1, pri.part.AppliedSeq()+1, []WALOp{{
		Kind: OpScavenge, IsScavenge: true, NowMS: clk.NowMS() + 5000,
		Pointer: ptr, ItemKey: prov.Items[0].ItemKey, HasToken: true, Token: conf0.Token,
	}})
	if err != nil {
		t.Fatalf("EncodeEnvelope staleScav: %v", err)
	}
	if err := pri.part.ApplyEnvelope(ctx, staleScavEnv); err != nil {
		t.Fatalf("stale Scavenge ApplyEnvelope: %v", err)
	}
	if err := flw.part.ApplyEnvelope(ctx, staleScavEnv); err != nil {
		t.Fatalf("follower stale Scavenge ApplyEnvelope: %v", err)
	}
	if _, stillLeased := pri.part.GetInProg(prov.Items[0].ItemKey); !stillLeased {
		t.Fatalf("stale OpScavenge stole freshly extended lease!")
	}

	// Advance past c2's 1s lease (not conf0's 30s lease) and scavenge c2 (hot on Primary, cold on Follower!).
	clk.Advance(2 * time.Second)
	sr, err := pri.part.Scavenge(ctx, queue.ScavengeReq{MaxItems: 10})
	if err != nil || sr.ConfirmedRequeued != 1 {
		t.Fatalf("Scavenge mismatch item: resp=%+v err=%v", sr, err)
	}

	// CancelItem on item 3 (hot on Primary, cold on Follower) + pointerless CancelItem.
	if err := pri.part.CancelItem(ctx, queue.CancelItemReq{
		Pointer: ptr, ItemIDHash: queue.HashItemID([]byte("mismatch-3")),
	}); err != nil {
		t.Fatalf("CancelItem mismatch-3: %v", err)
	}
	// Pointerless CancelItem on item 0 (currently leased on both).
	if err := pri.part.CancelItem(ctx, queue.CancelItemReq{
		ItemIDHash: prov.Items[0].ItemKey,
	}); err != nil {
		t.Fatalf("pointerless CancelItem: %v", err)
	}

	// Assert ZERO follower cold payload reads & ZERO follower 0x7B exact probes!
	if flw.part.FollowerColdPayloadReads() != 0 || flw.part.FollowerExactIndexProbes() != 0 ||
		flw.fsSpy.segPreads.Load() != 0 || flw.idxSpy.exactProbes.Load() != 0 {
		t.Fatalf("follower violated zero-hydration under placement mismatch: part=(%d,%d) spy=(%d,%d)",
			flw.part.FollowerColdPayloadReads(), flw.part.FollowerExactIndexProbes(),
			flw.fsSpy.segPreads.Load(), flw.idxSpy.exactProbes.Load())
	}

	// Promote Follower -> Primary and verify exact payloads (including rewritten updated-pay-1) & absent canceled items!
	pri.part.SetRole(RoleFollower)
	flw.part.SetRole(RolePrimary)
	clk.Advance(10 * time.Second)
	got := make(map[string][]byte)
	for {
		res, err := flw.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 10})
		if err != nil {
			t.Fatalf("promoted follower drain: %v", err)
		}
		if len(res.Items) == 0 {
			break
		}
		for _, it := range res.Items {
			got[string(it.ItemID)] = append([]byte(nil), it.Payload...)
			if err := flw.part.AckLease(ctx, AckLeaseReq{ItemKey: it.ItemKey, Token: it.Token}); err != nil {
				t.Fatalf("ack on promoted follower: %v", err)
			}
		}
	}
	if !bytes.Equal(got["mismatch-1"], []byte("updated-pay-1")) || !bytes.Equal(got["mismatch-2"], []byte("pay-2")) || len(got) != 2 {
		t.Fatalf("promoted follower mismatch: got=%v", got)
	}

	// Cold poison-pill ScavengeDropLimit=3 test:
	pPoison := makePtr(7, 71, 701)
	if _, err := flw.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: pPoison, ItemID: []byte("cold-poison"), AtMS: clk.NowMS() + 120_000, Payload: []byte("bad"),
	}); err != nil {
		t.Fatalf("enqueue cold-poison: %v", err)
	}
	clk.Advance(130 * time.Second)
	for attempt := 1; attempt <= 3; attempt++ {
		cl, err := flw.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: pPoison, MaxItems: 1, LeaseTTLMS: 1000})
		if err != nil || len(cl.Items) != 1 {
			t.Fatalf("poison claim %d: %+v err=%v", attempt, cl, err)
		}
		if cl.Items[0].ScavengeCount != uint32(attempt-1) {
			t.Fatalf("poison claim %d ScavengeCount=%d, want %d", attempt, cl.Items[0].ScavengeCount, attempt-1)
		}
		clk.Advance(2 * time.Second)
		sr, err := flw.part.Scavenge(ctx, queue.ScavengeReq{MaxItems: 5})
		if err != nil {
			t.Fatalf("poison scavenge %d: %v", attempt, err)
		}
		if attempt < 3 {
			if sr.ConfirmedRequeued != 1 || sr.ScavengeDropped != 0 {
				t.Fatalf("poison scavenge %d: want ConfirmedRequeued=1, got %+v", attempt, sr)
			}
		} else {
			if sr.ScavengeDropped != 1 || sr.ConfirmedRequeued != 0 {
				t.Fatalf("poison scavenge %d: want ScavengeDropped=1, got %+v", attempt, sr)
			}
		}
	}

	// ClaimBatch pagination past >32 bounded BulkCancel cold items:
	pPage := makePtr(7, 72, 702)
	gBulkDead := makeGroupID(clk.NowMS(), 50)
	gBulkLive := makeGroupID(clk.NowMS()+50_000, 51)
	for i := 0; i < 40; i++ {
		if _, err := flw.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: pPage, ItemID: []byte(fmt.Sprintf("dead-cold-%02d", i)),
			GroupID: gBulkDead, AtMS: clk.NowMS() + 120_000 + int64(i), Payload: []byte("d"),
		}); err != nil {
			t.Fatalf("enqueue dead-cold %d: %v", i, err)
		}
	}
	for i := 0; i < 3; i++ {
		if _, err := flw.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: pPage, ItemID: []byte(fmt.Sprintf("live-cold-%02d", i)),
			GroupID: gBulkLive, AtMS: clk.NowMS() + 120_100 + int64(i), Payload: []byte("l"),
		}); err != nil {
			t.Fatalf("enqueue live-cold %d: %v", i, err)
		}
	}
	if err := flw.part.BulkCancel(ctx, queue.BulkCancelReq{
		GroupScope: pPage.Scope.L4, StartMS: clk.NowMS() - 1000, EndMS: clk.NowMS() + 1000,
	}); err != nil {
		t.Fatalf("BulkCancel: %v", err)
	}
	clk.Advance(180 * time.Second)
	paged, err := flw.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: pPage, MaxItems: 5})
	if err != nil || len(paged.Items) != 3 {
		t.Fatalf("ClaimBatch cold pagination past 40 BulkCanceled items: got %d items, want 3 (err=%v)", len(paged.Items), err)
	}

	// EnqueueBatch intra-batch duplicate rejection:
	dupID := []byte("intra-dup")
	if _, err := flw.part.EnqueueBatch(ctx, []queue.EnqueueReq{
		{Pointer: pPage, ItemID: dupID, AtMS: clk.NowMS(), Payload: []byte("a")},
		{Pointer: pPage, ItemID: dupID, AtMS: clk.NowMS(), Payload: []byte("b")},
	}); !errors.Is(err, queue.ErrDuplicateItem) {
		t.Fatalf("EnqueueBatch intra-batch dup: want ErrDuplicateItem, got %v", err)
	}

	// decodeWALOp hardening: nested batch depth > 1, illegal child kind, unknown bits.
	badNested := WALOp{
		Kind: OpEnqueueBatch,
		Items: []WALOp{{
			Kind:  OpEnqueueBatch,
			Items: []WALOp{{Kind: OpEnqueue, ItemID: []byte("x")}},
		}},
	}
	rawNested, err := EncodeBatchOps([]WALOp{badNested})
	if err != nil {
		t.Fatalf("EncodeBatchOps nested: %v", err)
	}
	if _, err := DecodeBatchOps(rawNested); !errors.Is(err, ErrCorruptOp) {
		t.Fatalf("nested OpEnqueueBatch must fail with ErrCorruptOp, got %v", err)
	}

	badChild := WALOp{
		Kind:  OpCommitLease,
		Items: []WALOp{{Kind: OpCancelGroup}},
	}
	rawChild, err := EncodeBatchOps([]WALOp{badChild})
	if err != nil {
		t.Fatalf("EncodeBatchOps badChild: %v", err)
	}
	if _, err := DecodeBatchOps(rawChild); !errors.Is(err, ErrCorruptOp) {
		t.Fatalf("non-OpEnqueue child in OpCommitLease must fail with ErrCorruptOp, got %v", err)
	}

	validRaw, err := EncodeBatchOps([]WALOp{{Kind: OpCancelGroup}})
	if err != nil {
		t.Fatalf("EncodeBatchOps valid: %v", err)
	}
	// Batch header = 3B (version u8 + count u16), op header = 5B (kind u8 + bodyLen u32),
	// op body[0..1] = bits u16 BE. Set unknown high bit in bits!
	validRaw[8] |= 0x80
	if _, err := DecodeBatchOps(validRaw); !errors.Is(err, ErrCorruptOp) {
		t.Fatalf("unknown bits flag must fail with ErrCorruptOp, got %v", err)
	}
}

// TestPartitionP0ColdDuplicatePrevalidationNoRF3Divergence verifies that:
// direct-to-cold Enqueue(K) followed by duplicate Enqueue(K) and CommitLease(Ack: A, Next: [K])
// are both rejected cleanly on Primary under commitMu BEFORE allocating PartitionSeq
// or emitting WAL envelopes, keeping Primary and Follower 100% identical (A still leased,
// HotLen==0, ColdCount==1, zero Follower cold reads/probes).
func TestPartitionP0ColdDuplicatePrevalidationNoRF3Divergence(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))

	flw := newTestReplica(t, 602, clk, 81, 1, RoleFollower, nil)
	var envCount atomic.Int32
	pri := newTestReplica(t, 601, clk, 81, 1, RolePrimary, func(c *Config) {
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			envCount.Add(1)
			flw.fsSpy.trackFollower.Store(true)
			flw.idxSpy.trackFollower.Store(true)
			err := flw.part.ApplyEnvelope(ctx, env)
			flw.idxSpy.trackFollower.Store(false)
			flw.fsSpy.trackFollower.Store(false)
			return err
		}
	})

	ptr := makePtr(8, 80, 800)
	now := clk.NowMS()

	// Enqueue hot item A and claim it so A is actively leased.
	if _, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("item-A"), AtMS: now, Payload: []byte("pay-A"),
	}); err != nil {
		t.Fatalf("Enqueue A: %v", err)
	}
	clA, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 30_000})
	if err != nil || len(clA.Items) != 1 {
		t.Fatalf("Claim A: %+v err=%v", clA, err)
	}

	// Enqueue direct-to-cold item K (> 60s DirectColdLeadMS).
	rK, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("item-K"), AtMS: now + 120_000, Payload: []byte("pay-K"),
	})
	if err != nil || !rK.DirectCold {
		t.Fatalf("Enqueue K direct-to-cold: resp=%+v err=%v", rK, err)
	}

	envsBefore := envCount.Load()
	seqBefore := pri.part.AppliedSeq()

	// Duplicate Enqueue(K) must reject with ErrDuplicateItem BEFORE WAL!
	if _, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("item-K"), AtMS: now, Payload: []byte("dup-K"),
	}); !errors.Is(err, queue.ErrDuplicateItem) {
		t.Fatalf("dup Enqueue(K): want ErrDuplicateItem, got %v", err)
	}
	// Duplicate EnqueueBatch containing K must reject BEFORE WAL!
	if _, err := pri.part.EnqueueBatch(ctx, []queue.EnqueueReq{
		{Pointer: ptr, ItemID: []byte("item-fresh"), AtMS: now, Payload: []byte("f")},
		{Pointer: ptr, ItemID: []byte("item-K"), AtMS: now, Payload: []byte("dup-K")},
	}); !errors.Is(err, queue.ErrDuplicateItem) {
		t.Fatalf("dup EnqueueBatch(K): want ErrDuplicateItem, got %v", err)
	}
	// CommitLease(Ack: A, Next: [K]) must reject BEFORE WAL (A remains leased on both Primary and Follower)!
	if _, err := pri.part.CommitLease(ctx, CommitLeaseReq{
		Ack:  AckLeaseReq{ItemKey: clA.Items[0].ItemKey, Token: clA.Items[0].Token},
		Next: []queue.EnqueueReq{{Pointer: ptr, ItemID: []byte("item-K"), AtMS: now, Payload: []byte("dup-K")}},
	}); !errors.Is(err, queue.ErrDuplicateItem) {
		t.Fatalf("dup CommitLease(Ack A, Next K): want ErrDuplicateItem, got %v", err)
	}

	if envCount.Load() != envsBefore || pri.part.AppliedSeq() != seqBefore || flw.part.AppliedSeq() != seqBefore {
		t.Fatalf("rejected cold duplicates entered WAL: envs %d->%d priSeq=%d flwSeq=%d want=%d",
			envsBefore, envCount.Load(), pri.part.AppliedSeq(), flw.part.AppliedSeq(), seqBefore)
	}

	// Verify 100% parity between Primary and Follower: A still leased, HotLen==0, ColdCount==1.
	for name, rep := range map[string]*testReplica{"primary": pri, "follower": flw} {
		if _, ok := rep.part.GetInProg(clA.Items[0].ItemKey); !ok {
			t.Fatalf("%s lost active lease on item A", name)
		}
		hotLen, coldCnt, inProgCnt, _, _, ok := rep.part.PointerCounts(ptr)
		if !ok || hotLen != 0 || coldCnt != 1 || inProgCnt != 1 {
			t.Fatalf("%s PointerCounts=(hot=%d cold=%d inProg=%d ok=%v), want (0,1,1,true)",
				name, hotLen, coldCnt, inProgCnt, ok)
		}
	}
	if flw.part.FollowerColdPayloadReads() != 0 || flw.part.FollowerExactIndexProbes() != 0 ||
		flw.fsSpy.segPreads.Load() != 0 || flw.idxSpy.exactProbes.Load() != 0 {
		t.Fatalf("follower hydrated during cold dup prevalidation test")
	}
}

// TestPartitionP0SequentialScavengeHotPrimaryColdFollower verifies that:
// a Sequential pointer item that is hot on Primary and cold on Follower preserves
// exact ItemID and Payload on Follower after Scavenge + failover!
func TestPartitionP0SequentialScavengeHotPrimaryColdFollower(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC))

	flw := newTestReplica(t, 612, clk, 82, 1, RoleFollower, func(c *Config) {
		c.HotHeadMaxItems = 1 // forces 2nd sequential item cold on Follower!
	})
	pri := newTestReplica(t, 611, clk, 82, 1, RolePrimary, func(c *Config) {
		c.HotHeadMaxItems = 64 // keeps all sequential items hot on Primary!
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			flw.fsSpy.trackFollower.Store(true)
			flw.idxSpy.trackFollower.Store(true)
			err := flw.part.ApplyEnvelope(ctx, env)
			flw.idxSpy.trackFollower.Store(false)
			flw.fsSpy.trackFollower.Store(false)
			return err
		}
	})

	ptr := makePtr(8, 81, 801)
	now := clk.NowMS()
	pay1 := []byte("seq-payload-1")
	pay2 := []byte("seq-payload-2-hot-on-pri-cold-on-flw")

	if _, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("seq-1"), AtMS: now, Sequential: true, Payload: pay1,
	}); err != nil {
		t.Fatalf("Enqueue seq-1: %v", err)
	}
	if _, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("seq-2"), AtMS: now + 10, Sequential: true, Payload: pay2,
	}); err != nil {
		t.Fatalf("Enqueue seq-2: %v", err)
	}
	if pri.part.Stats().HotItems != 2 || flw.part.Stats().ColdItems != 1 {
		t.Fatalf("expected pri hot=2 flw cold=1, got pri=%+v flw=%+v", pri.part.Stats(), flw.part.Stats())
	}

	// Claim and ack seq-1 so seq-2 (hot on Primary, cold on Follower) is head of Sequential pointer.
	clk.Advance(20 * time.Millisecond)
	c1, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, Sequential: true, LeaseTTLMS: 5000})
	if err != nil || len(c1.Items) != 1 || string(c1.Items[0].ItemID) != "seq-1" {
		t.Fatalf("claim seq-1: %+v err=%v", c1, err)
	}
	if err := pri.part.AckLease(ctx, AckLeaseReq{ItemKey: c1.Items[0].ItemKey, Token: c1.Items[0].Token}); err != nil {
		t.Fatalf("ack seq-1: %v", err)
	}

	// Claim seq-2, let lease expire, and Scavenge (Sequential keeps newAt == ex.AtMS!).
	c2, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, Sequential: true, LeaseTTLMS: 1000})
	if err != nil || len(c2.Items) != 1 || string(c2.Items[0].ItemID) != "seq-2" {
		t.Fatalf("claim seq-2: %+v err=%v", c2, err)
	}
	clk.Advance(2 * time.Second)
	sr, err := pri.part.Scavenge(ctx, queue.ScavengeReq{MaxItems: 5})
	if err != nil || sr.ConfirmedRequeued != 1 {
		t.Fatalf("Scavenge seq-2: resp=%+v err=%v", sr, err)
	}

	// Failover to Follower and claim seq-2: ItemID, Payload, and ScavengeCount==1 must match!
	pri.part.SetRole(RoleFollower)
	flw.part.SetRole(RolePrimary)
	c2After, err := flw.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, Sequential: true, LeaseTTLMS: 5000})
	if err != nil || len(c2After.Items) != 1 {
		t.Fatalf("post-failover claim seq-2: %+v err=%v", c2After, err)
	}
	if string(c2After.Items[0].ItemID) != "seq-2" || !bytes.Equal(c2After.Items[0].Payload, pay2) || c2After.Items[0].ScavengeCount != 1 {
		t.Fatalf("post-failover seq-2 corrupted: id=%q pay=%q scav=%d",
			string(c2After.Items[0].ItemID), string(c2After.Items[0].Payload), c2After.Items[0].ScavengeCount)
	}
	if flw.part.FollowerColdPayloadReads() != 0 || flw.part.FollowerExactIndexProbes() != 0 ||
		flw.fsSpy.segPreads.Load() != 0 || flw.idxSpy.exactProbes.Load() != 0 {
		t.Fatalf("follower hydrated during sequential scavenge test")
	}
}

// TestPartitionP0EnqueueSeqInvariantHotPrimaryColdFollowerRequeueAck verifies that:
// when an item is hot on Primary and cold on Follower, Requeue(NewAtMS) -> ClaimBatch ->
// failover to Follower preserves identical EnqueueSeq across hot/cold tiers so
// ReadLeasedPayload succeeds with exact bytes AND AckLease cleanly deletes the item
// from Follower's coldstore (ColdCount == 0, LookupByItemKey == false).
func TestPartitionP0EnqueueSeqInvariantHotPrimaryColdFollowerRequeueAck(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC))

	flw := newTestReplica(t, 622, clk, 83, 1, RoleFollower, func(c *Config) {
		c.HotHeadMaxItems = 1 // item-2 spills cold on Follower!
	})
	pri := newTestReplica(t, 621, clk, 83, 1, RolePrimary, func(c *Config) {
		c.HotHeadMaxItems = 64 // item-2 stays hot on Primary!
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			flw.fsSpy.trackFollower.Store(true)
			flw.idxSpy.trackFollower.Store(true)
			err := flw.part.ApplyEnvelope(ctx, env)
			flw.idxSpy.trackFollower.Store(false)
			flw.fsSpy.trackFollower.Store(false)
			return err
		}
	})

	ptr := makePtr(8, 82, 802)
	now := clk.NowMS()
	if _, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("enqseq-1"), AtMS: now, Payload: []byte("p1"),
	}); err != nil {
		t.Fatalf("Enqueue 1: %v", err)
	}
	if _, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("enqseq-2"), AtMS: now + 10, Payload: []byte("p2-orig"),
	}); err != nil {
		t.Fatalf("Enqueue 2: %v", err)
	}
	if pri.part.Stats().HotItems != 2 || flw.part.Stats().ColdItems != 1 {
		t.Fatalf("expected pri hot=2 flw cold=1, got pri=%+v flw=%+v", pri.part.Stats(), flw.part.Stats())
	}

	// Claim both items, ack item-1, Requeue item-2 with a new AtMS + updated payload!
	clk.Advance(20 * time.Millisecond)
	cl, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 2, LeaseTTLMS: 10_000})
	if err != nil || len(cl.Items) != 2 {
		t.Fatalf("ClaimBatch: len=%d err=%v", len(cl.Items), err)
	}
	if err := pri.part.AckLease(ctx, AckLeaseReq{ItemKey: cl.Items[0].ItemKey, Token: cl.Items[0].Token}); err != nil {
		t.Fatalf("Ack item-1: %v", err)
	}
	newPay := []byte("p2-requeued-invariant-seq")
	if err := pri.part.Requeue(ctx, RequeueReq{
		ItemKey: cl.Items[1].ItemKey, Token: cl.Items[1].Token,
		NewAtMS: now + 200, ReplacePayload: true, Payload: newPay,
	}); err != nil {
		t.Fatalf("Requeue item-2: %v", err)
	}

	// Re-claim item-2 on Primary (now both replicas hold active lease with identical EnqueueSeq!).
	clk.Advance(300 * time.Millisecond)
	recl, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 30_000})
	if err != nil || len(recl.Items) != 1 || string(recl.Items[0].ItemID) != "enqseq-2" {
		t.Fatalf("re-claim item-2: %+v err=%v", recl, err)
	}

	priIP, okP := pri.part.GetInProg(recl.Items[0].ItemKey)
	flwIP, okF := flw.part.GetInProg(recl.Items[0].ItemKey)
	if !okP || !okF || priIP.EnqueueSeq != flwIP.EnqueueSeq {
		t.Fatalf("EnqueueSeq diverged across hot/cold requeue: pri=%+v flw=%+v", priIP, flwIP)
	}
	flwQID, okQ := flw.part.LookupQueueID(ptr)
	if !okQ {
		t.Fatalf("follower missing QueueID for ptr")
	}

	// Failover to Follower mid-lease: ReadLeasedPayload must succeed with exact bytes
	// AND AckLease must delete from Follower's coldstore cleanly!
	pri.part.SetRole(RoleFollower)
	flw.part.SetRole(RolePrimary)
	gotPay, err := flw.part.ReadLeasedPayload(ctx, recl.Items[0].ItemKey)
	if err != nil || !bytes.Equal(gotPay, newPay) {
		t.Fatalf("post-failover ReadLeasedPayload: got=%q want=%q err=%v", string(gotPay), string(newPay), err)
	}
	if err := flw.part.AckLease(ctx, AckLeaseReq{ItemKey: recl.Items[0].ItemKey, Token: recl.Items[0].Token}); err != nil {
		t.Fatalf("post-failover AckLease: %v", err)
	}

	if st := flw.part.Stats(); st.ColdItems != 0 || st.HotItems != 0 || st.InProgItems != 0 {
		t.Fatalf("follower leftover state after AckLease: %+v", st)
	}
	if _, found, err := flw.cstore.LookupByItemKey(ctx, flwQID, recl.Items[0].ItemKey); err != nil || found {
		t.Fatalf("follower coldstore still holds acked item: found=%v err=%v", found, err)
	}
}

func TestPrevalidateEnqueueConcurrentTierTransitions(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 10, 10, 0, 0, 0, 0, time.UTC))
	h := newTestReplica(t, 701, clk, 91, 1, RolePrimary, func(cfg *Config) {
		cfg.HotHeadMaxItems = 2
		cfg.DirectColdLeadMS = 60_000
	})

	ptr := makePtr(9, 91, 901)
	now := clk.NowMS()
	targetID := []byte("tier-transition-target")
	targetReq := queue.EnqueueReq{
		Pointer: ptr,
		GroupID: makeGroupID(now, 901),
		ItemID:  targetID,
		AtMS:    now,
		Payload: []byte("payload-target"),
	}
	if _, err := h.part.Enqueue(ctx, targetReq); err != nil {
		t.Fatalf("Enqueue target: %v", err)
	}

	stop := make(chan struct{})
	stopOnce := sync.Once{}
	var wg sync.WaitGroup
	stopWorkers := func() {
		stopOnce.Do(func() { close(stop) })
		wg.Wait()
	}
	var missed atomic.Int64
	var unrelatedErr atomic.Int64
	defer stopWorkers()
	for worker := range 4 {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			otherReq := queue.EnqueueReq{
				Pointer: ptr,
				GroupID: makeGroupID(now, 902+uint64(w)),
				ItemID:  []byte(fmt.Sprintf("unrelated-%d", w)),
				AtMS:    now,
				Payload: []byte("x"),
			}
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := h.part.PrevalidateEnqueue(ctx, targetReq); !errors.Is(err, queue.ErrDuplicateItem) && !errors.Is(err, queue.ErrIdempotentDuplicate) {
					missed.Add(1)
				}
				if _, err := h.part.PrevalidateEnqueue(ctx, otherReq); err != nil {
					unrelatedErr.Add(1)
				}
			}
		}(worker)
	}

	// Drive target through Hot -> InProg -> Hot -> InProg -> Cold -> InProg -> Hot -> InProg -> Seen.
	for iter := range 12 {
		// Hot -> InProg
		cl, err := h.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 10_000})
		if err != nil || len(cl.Items) != 1 {
			t.Fatalf("iter %d hot ClaimBatch: len=%d err=%v", iter, len(cl.Items), err)
		}
		tok := cl.Items[0].Token
		ik := cl.Items[0].ItemKey

		// InProg -> Hot (Requeue near-term)
		if err := h.part.Requeue(ctx, RequeueReq{
			ItemKey: ik, Token: tok, NewAtMS: clk.NowMS(),
		}); err != nil {
			t.Fatalf("iter %d Requeue hot: %v", iter, err)
		}

		// Hot -> InProg -> Cold (Requeue far-future)
		cl, err = h.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 10_000})
		if err != nil || len(cl.Items) != 1 {
			t.Fatalf("iter %d hot->cold ClaimBatch: len=%d err=%v", iter, len(cl.Items), err)
		}
		farAt := clk.NowMS() + 180_000
		if err := h.part.Requeue(ctx, RequeueReq{
			ItemKey: cl.Items[0].ItemKey, Token: cl.Items[0].Token, NewAtMS: farAt,
		}); err != nil {
			t.Fatalf("iter %d Requeue cold: %v", iter, err)
		}

		// Cold -> InProg -> Hot (UnclaimAndPark)
		clk.Advance(200 * time.Second)
		cl, err = h.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 10_000})
		if err != nil || len(cl.Items) != 1 {
			t.Fatalf("iter %d cold ClaimBatch: len=%d err=%v", iter, len(cl.Items), err)
		}
		if err := h.part.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
			Pointer: ptr,
			Items: []queue.AckLeaseReq{{
				ItemIDHash:   cl.Items[0].ItemKey,
				LeaseToken:   cl.Items[0].Token.Token,
				LogicalToken: cl.Items[0].Token,
			}},
			RequeueAtMS: clk.NowMS(),
		}); err != nil {
			t.Fatalf("iter %d UnclaimAndPark: %v", iter, err)
		}
	}

	// Final InProg -> Seen transition with IdempotencyTTLMS.
	cl, err := h.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 10_000})
	if err != nil || len(cl.Items) != 1 {
		t.Fatalf("final ClaimBatch: len=%d err=%v", len(cl.Items), err)
	}
	if err := h.part.AckLease(ctx, AckLeaseReq{
		ItemKey: cl.Items[0].ItemKey, Token: cl.Items[0].Token, IdempotencyTTLMS: 120_000,
	}); err != nil {
		t.Fatalf("final AckLease: %v", err)
	}

	stopWorkers()

	if missed.Load() != 0 {
		t.Fatalf("PrevalidateEnqueue missed live/seen item %d times during concurrent tier transitions", missed.Load())
	}
	if unrelatedErr.Load() != 0 {
		t.Fatalf("PrevalidateEnqueue failed for unrelated key %d times", unrelatedErr.Load())
	}
	if gen := h.part.tierTransitionGen.Load(); gen&1 != 0 {
		t.Fatalf("tierTransitionGen left odd: %d", gen)
	}
	if cnt := h.part.transitioningCount.Load(); cnt != 0 {
		t.Fatalf("transitioningCount leaked: %d", cnt)
	}
}

func TestPendingEnqueueCountOrderingAndRestoreReset(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 10, 11, 0, 0, 0, 0, time.UTC))

	var stageMu sync.Mutex
	var staged []partition.MutationEnvelope
	h := newTestReplica(t, 702, clk, 92, 1, RolePrimary, func(cfg *Config) {
		cfg.DeferEngineApply = true
		cfg.OnStageEnvelope = func(_ context.Context, env partition.MutationEnvelope) (func(context.Context) error, bool, error) {
			stageMu.Lock()
			staged = append(staged, env)
			stageMu.Unlock()
			return func(context.Context) error { return nil }, true, nil
		}
	})

	ptr := makePtr(9, 92, 902)
	now := clk.NowMS()
	req1 := queue.EnqueueReq{
		Pointer: ptr, GroupID: makeGroupID(now, 911), ItemID: []byte("pend-1"), AtMS: now, Payload: []byte("p1"),
	}
	if _, err := h.part.Enqueue(ctx, req1); err != nil {
		t.Fatalf("Enqueue 1: %v", err)
	}
	if got := h.part.pendingEnqueueCount.Load(); got != 1 {
		t.Fatalf("expected pendingEnqueueCount=1 after deferred Enqueue, got %d", got)
	}
	if _, err := h.part.PrevalidateEnqueue(ctx, req1); !errors.Is(err, queue.ErrDuplicateItem) {
		t.Fatalf("expected ErrDuplicateItem while pending, got %v", err)
	}

	last1, _ := staged[0].LastSeq()
	applied, err := h.part.ApplyCommittedBySeq(ctx, last1, partition.GroupLSN(last1))
	if err != nil || !applied {
		t.Fatalf("ApplyCommittedBySeq: applied=%v err=%v", applied, err)
	}
	if got := h.part.pendingEnqueueCount.Load(); got != 0 {
		t.Fatalf("expected pendingEnqueueCount=0 after ApplyCommittedBySeq, got %d", got)
	}
	if _, err := h.part.PrevalidateEnqueue(ctx, req1); !errors.Is(err, queue.ErrDuplicateItem) {
		t.Fatalf("expected ErrDuplicateItem after apply, got %v", err)
	}

	// Checkpoint hot-only partition twice to verify O(1) idle checkpoint skip.
	info1, err := h.part.Checkpoint(ctx)
	if err != nil {
		t.Fatalf("Checkpoint 1: %v", err)
	}
	info2, err := h.part.Checkpoint(ctx)
	if err != nil {
		t.Fatalf("Checkpoint 2: %v", err)
	}
	if info2.CheckpointSeq != info1.CheckpointSeq {
		t.Fatalf("clean-skip checkpoint seq mismatch: %d vs %d", info2.CheckpointSeq, info1.CheckpointSeq)
	}

	// Stage another deferred enqueue without applying, then RestoreFromCheckpoint
	// and verify pendingEnqueueCount resets cleanly to 0.
	req2 := queue.EnqueueReq{
		Pointer: ptr, GroupID: makeGroupID(now, 912), ItemID: []byte("pend-2"), AtMS: now + 1, Payload: []byte("p2"),
	}
	if _, err := h.part.Enqueue(ctx, req2); err != nil {
		t.Fatalf("Enqueue 2: %v", err)
	}
	if got := h.part.pendingEnqueueCount.Load(); got != 1 {
		t.Fatalf("expected pendingEnqueueCount=1 before RestoreFromCheckpoint, got %d", got)
	}

	if err := h.part.RestoreFromCheckpoint(ctx, info1.Data); err != nil {
		t.Fatalf("RestoreFromCheckpoint: %v", err)
	}
	if got := h.part.pendingEnqueueCount.Load(); got != 0 {
		t.Fatalf("expected pendingEnqueueCount=0 after RestoreFromCheckpoint, got %d", got)
	}
	if gen := h.part.tierTransitionGen.Load(); gen&1 != 0 {
		t.Fatalf("tierTransitionGen left odd after RestoreFromCheckpoint: %d", gen)
	}
}
