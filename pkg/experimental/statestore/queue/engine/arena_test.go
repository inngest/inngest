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

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// ============================================================================
// Tight arena concurrent Enqueues MUST NOT deadlock AckLease;
// CommitLease duplicate successors; Requeue(ReplacePayload) in 1-chunk
// arena; UnclaimAndPark validation; RestoreFromCheckpoint watermark guard.
// ============================================================================

func TestTightArenaConcurrentEnqueueNoSilentDropAndCommitLeaseDuplicateSuccessors(t *testing.T) {
	ctx := context.Background()

	t.Run("concurrent_enqueues_pre_reserve_no_ack_deadlock", func(t *testing.T) {
		tbl, _, clk, _, _ := newTestTable(t, func(o *TableOptions) {
			o.Cold = nil
			o.ArenaMaxBytes = 2 * int64(arenaClassSizes[0]) // exactly 2 Class-0 chunks
		})
		ptr := makePtr(6, 0, 6001)
		now := clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)

		// Occupy 1 chunk with item-0 and claim it (remains 1 chunk in InProg).
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte("item-0"), GroupID: gid, AtMS: now, Payload: []byte("0"),
		}); err != nil {
			t.Fatalf("Enqueue item-0: %v", err)
		}
		clm, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err != nil || len(clm.Items) != 1 {
			t.Fatalf("Claim item-0: %v", err)
		}

		// Launch 8 concurrent Enqueues competing for the single remaining 4 KiB chunk!
		const N = 8
		var wg sync.WaitGroup
		var okCount, fullCount, otherErr atomic.Int32
		startCh := make(chan struct{})
		for i := 0; i < N; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-startCh
				_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptr,
					ItemID:  []byte(fmt.Sprintf("race-%d", idx)),
					GroupID: gid,
					AtMS:    now,
					Payload: []byte("p"),
				})
				switch {
				case err == nil:
					okCount.Add(1)
				case errors.Is(err, queue.ErrArenaFull):
					fullCount.Add(1)
				default:
					otherErr.Add(1)
				}
			}(i)
		}
		close(startCh)
		wg.Wait()

		if okCount.Load() != 1 || fullCount.Load() != N-1 || otherErr.Load() != 0 {
			t.Fatalf("concurrent tight-arena enqueues: ok=%d full=%d other=%d (want 1/%d/0)",
				okCount.Load(), fullCount.Load(), otherErr.Load(), N-1)
		}
		if tbl.LastApplyError() != nil {
			t.Fatalf("expected nil LastApplyError (no head-of-line stall), got %v", tbl.LastApplyError())
		}
		if tbl.arena.ReservedBytes() != 0 {
			t.Fatalf("leaked arena reservation: %d", tbl.arena.ReservedBytes())
		}

		// AckLease on item-0 MUST succeed immediately (zero head-of-line deadlock!).
		if err := tbl.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: clm.Items[0].ItemIDHash,
			LeaseToken: clm.Items[0].LeaseToken,
		}); err != nil {
			t.Fatalf("AckLease blocked behind full arena: %v", err)
		}
	})

	t.Run("commitLease_dup_successors_requeue_1chunk_and_unclaim_validation", func(t *testing.T) {
		tbl, _, clk, _, _ := newTestTable(t, func(o *TableOptions) {
			o.Cold = nil
			o.ArenaMaxBytes = int64(arenaClassSizes[0]) // 1 Class-0 chunk
		})
		ptrA := makePtr(6, 0, 6002)
		ptrB := makePtr(6, 0, 6003)
		now := clk.NowMS()
		gid := makeGroupIDWithTS(now, 2)

		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrA, ItemID: []byte("only-1"), GroupID: gid, AtMS: now, Payload: []byte("old"),
		}); err != nil {
			t.Fatalf("Enqueue only-1: %v", err)
		}
		clm, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrA, MaxItems: 1})
		if err != nil || len(clm.Items) != 1 {
			t.Fatalf("Claim only-1: %v", err)
		}
		le := clm.Items[0]

		// Duplicate successors in CommitLease rejected atomically without acking P.
		if _, err := tbl.CommitLease(ctx, queue.CommitLeaseReq{
			Ack: queue.AckLeaseReq{ItemIDHash: le.ItemIDHash, LeaseToken: le.LeaseToken},
			Next: []queue.EnqueueReq{
				{Pointer: ptrA, ItemID: []byte("dup-s"), GroupID: gid, AtMS: now, Payload: []byte("x")},
				{Pointer: ptrA, ItemID: []byte("dup-s"), GroupID: gid, AtMS: now, Payload: []byte("y")},
			},
		}); !errors.Is(err, queue.ErrDuplicateItem) {
			t.Fatalf("expected ErrDuplicateItem on duplicate CommitLease successors, got %v", err)
		}

		// UnclaimAndPark with mismatched Pointer or duplicate ItemIDHash rejected with ErrInvalidArg.
		if err := tbl.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
			Pointer: ptrB,
			Items:   []queue.AckLeaseReq{{ItemIDHash: le.ItemIDHash, LeaseToken: le.LeaseToken}},
		}); !errors.Is(err, queue.ErrInvalidArg) {
			t.Fatalf("expected ErrInvalidArg on mismatched UnclaimAndPark pointer, got %v", err)
		}
		if err := tbl.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
			Pointer: ptrA,
			Items: []queue.AckLeaseReq{
				{ItemIDHash: le.ItemIDHash, LeaseToken: le.LeaseToken},
				{ItemIDHash: le.ItemIDHash, LeaseToken: le.LeaseToken},
			},
		}); !errors.Is(err, queue.ErrInvalidArg) {
			t.Fatalf("expected ErrInvalidArg on duplicate UnclaimAndPark item, got %v", err)
		}

		// Oversized Requeue(ReplacePayload) exceeding 4 KiB arena rejected at preflight with ErrArenaFull.
		if err := tbl.Requeue(ctx, queue.RequeueReq{
			ItemIDHash:     le.ItemIDHash,
			LeaseToken:     le.LeaseToken,
			NewAtMS:        now,
			ReplacePayload: true,
			Payload:        bytes.Repeat([]byte("X"), 8<<10),
		}); !errors.Is(err, queue.ErrArenaFull) {
			t.Fatalf("expected ErrArenaFull on oversized Requeue payload, got %v", err)
		}

		// Same-class Requeue(ReplacePayload) inside a 1-chunk arena SUCCEEDS by reusing old chunk space!
		if err := tbl.Requeue(ctx, queue.RequeueReq{
			ItemIDHash:     le.ItemIDHash,
			LeaseToken:     le.LeaseToken,
			NewAtMS:        now,
			ReplacePayload: true,
			Payload:        []byte("replaced-in-1-chunk"),
		}); err != nil {
			t.Fatalf("Requeue(ReplacePayload) in 1-chunk arena failed: %v", err)
		}
		clm2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrA, MaxItems: 1})
		if err != nil || len(clm2.Items) != 1 || string(clm2.Items[0].Payload) != "replaced-in-1-chunk" {
			t.Fatalf("expected replaced payload, got %+v err=%v", clm2.Items, err)
		}

		// Requeue(NewPointer) onto a canceled target pointer MUST NOT resurrect!
		if err := tbl.CancelPointer(ctx, ptrB); err != nil {
			t.Fatalf("CancelPointer(ptrB): %v", err)
		}
		if err := tbl.Requeue(ctx, queue.RequeueReq{
			ItemIDHash: clm2.Items[0].ItemIDHash,
			LeaseToken: clm2.Items[0].LeaseToken,
			NewAtMS:    now,
			NewPointer: &ptrB,
		}); err != nil {
			t.Fatalf("Requeue onto canceled ptrB: %v", err)
		}
		if tbl.Stats().BacklogSize != 0 || tbl.Stats().InProgCount != 0 {
			t.Fatalf("Requeue(NewPointer) resurrected item onto canceled pointer: %+v", tbl.Stats())
		}
	})

	t.Run("restore_checkpoint_exceeding_arena_cap_forces_and_bad_ckpt_preserves_watermarks", func(t *testing.T) {
		src, _, clk, _, _ := newTestTable(t)
		ptr := makePtr(6, 0, 6004)
		now := clk.NowMS()
		gid := makeGroupIDWithTS(now, 4)
		for i := 0; i < 2; i++ {
			if _, err := src.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr, ItemID: []byte(fmt.Sprintf("ck-%d", i)), GroupID: gid, AtMS: now, Payload: []byte("p"),
			}); err != nil {
				t.Fatalf("Enqueue %d: %v", i, err)
			}
		}
		ckpt, wrote, err := src.SpillAndCheckpoint(ctx, src.Stats().AppliedLSN)
		if err != nil || !wrote {
			t.Fatalf("SpillAndCheckpoint: wrote=%v err=%v", wrote, err)
		}

		dst, _, _, _, _ := newTestTable(t, func(o *TableOptions) {
			o.Cold = nil
			o.ArenaMaxBytes = int64(arenaClassSizes[0]) // only 1 chunk -> checkpoint has 2 items
		})

		// Corrupt checkpoint must fail pre-validation without advancing watermarks or leaking chunks.
		badCkpt := ckpt
		badCkpt.Payload = append([]byte(nil), ckpt.Payload...)
		badCkpt.Payload[len(badCkpt.Payload)-1] ^= 0xFF
		if err := dst.RestoreFromCheckpoint(badCkpt); err == nil {
			t.Fatalf("expected error on corrupt RestoreFromCheckpoint")
		}
		st := dst.Stats()
		if st.CheckpointLSN != 0 || st.AppliedLSN != 0 || st.CommittedLSN != 0 || st.PersistedCommitLSN != 0 || st.AllocatedHotChunks != 0 {
			t.Fatalf("failed RestoreFromCheckpoint advanced watermarks or leaked chunks: %+v", st)
		}

		// Valid checkpoint exceeding ArenaMaxBytes MUST succeed (forced allocation)
		// so dynamic ArenaMaxBytes shrinking never blocks recovery or snapshot install.
		if err := dst.RestoreFromCheckpoint(ckpt); err != nil {
			t.Fatalf("RestoreFromCheckpoint exceeding ArenaMaxBytes must succeed, got %v", err)
		}
		st = dst.Stats()
		if st.BacklogSize != 2 || st.AllocatedHotChunks != 2 {
			t.Fatalf("restored table missing items: %+v", st)
		}
		// Subsequent non-forced Enqueue without Cold store still enforces ArenaMaxBytes.
		if _, err := dst.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte("ck-over-cap"), GroupID: gid, AtMS: now, Payload: []byte("p"),
		}); !errors.Is(err, queue.ErrArenaFull) {
			t.Fatalf("expected ErrArenaFull on post-restore Enqueue above cap, got %v", err)
		}
	})
}

// TestArenaReadPackedItemCopy_NoUAFUnderConcurrentFreeAndUnmap exercises
// concurrent GetItem, Requeue(ReplacePayload: true), AckLease, and CancelItem
// on both jumbo (>256 KiB, munmap on Free) and slab (PoisonOnFree) items under
// -race -tags lockrank.
func TestArenaReadPackedItemCopy_NoUAFUnderConcurrentFreeAndUnmap(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:       1,
		Log:          log,
		Clock:        clk,
		PoisonOnFree: true,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	ptr := makePtr(1, 2, 100)
	// Jumbo payload (> 256 KiB class 3) triggers mmapAnon / munmapAnon on Free.
	jumboA := bytes.Repeat([]byte("A"), 300*1024)
	jumboB := bytes.Repeat([]byte("B"), 320*1024)
	slabA := bytes.Repeat([]byte("S"), 1024)
	slabB := bytes.Repeat([]byte("T"), 2048)

	isValidPayload := func(p []byte) bool {
		return bytes.Equal(p, jumboA) || bytes.Equal(p, jumboB) ||
			bytes.Equal(p, slabA) || bytes.Equal(p, slabB)
	}

	const numItems = 24
	hashes := make([]queue.ItemKey, numItems)
	groups := make([][16]byte, numItems)
	for i := 0; i < numItems; i++ {
		id := []byte(fmt.Sprintf("uaf-item-%03d", i))
		gid := makeGroupIDWithTS(clk.NowMS(), uint64(i+1))
		pl := jumboA
		if i%2 == 1 {
			pl = slabA
		}
		resp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  id,
			GroupID: gid,
			AtMS:    clk.NowMS(),
			Payload: pl,
		})
		if err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
		hashes[i] = resp.ItemIDHash
		groups[i] = gid
	}

	var stop atomic.Bool
	var wg sync.WaitGroup
	var errMu sync.Mutex
	var firstErr error
	recordErr := func(e error) {
		errMu.Lock()
		if firstErr == nil {
			firstErr = e
		}
		errMu.Unlock()
	}

	// Reader goroutines continuously hammer GetItem on all hashes.
	for r := 0; r < 6; r++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for !stop.Load() {
				for _, h := range hashes {
					it, gErr := tbl.GetItem(ctx, h)
					if gErr != nil {
						if errors.Is(gErr, queue.ErrNotFound) {
							continue
						}
						recordErr(fmt.Errorf("reader %d GetItem: %w", id, gErr))
						return
					}
					if !isValidPayload(it.Payload) {
						recordErr(fmt.Errorf("reader %d saw corrupt payload (len=%d)", id, len(it.Payload)))
						return
					}
				}
			}
		}(r)
	}

	// Mutator goroutine claims items and alternates Requeue(ReplacePayload),
	// AckLease, and CancelItem to trigger slab reuse + jumbo munmap concurrently.
	for round := 0; round < 5; round++ {
		claimed, cErr := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:  ptr,
			MaxItems: numItems,
			ClientID: "worker-uaf",
		})
		if cErr != nil {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("ClaimBatch round %d: %v", round, cErr)
		}
		for idx, ci := range claimed.Items {
			if !isValidPayload(ci.Payload) {
				stop.Store(true)
				wg.Wait()
				t.Fatalf("ClaimBatch returned corrupt payload len=%d", len(ci.Payload))
			}
			switch {
			case round < 4:
				// Toggle between slab and jumbo payloads to force munmap + realloc!
				nextPL := jumboB
				if (round+idx)%2 == 0 {
					nextPL = slabB
				} else if (round+idx)%3 == 0 {
					nextPL = jumboA
				}
				if rErr := tbl.Requeue(ctx, queue.RequeueReq{
					ItemIDHash:     ci.ItemIDHash,
					LeaseToken:     ci.LeaseToken,
					NewAtMS:        clk.NowMS(),
					ReplacePayload: true,
					Payload:        nextPL,
					ClientID:       "worker-uaf",
				}); rErr != nil {
					stop.Store(true)
					wg.Wait()
					t.Fatalf("Requeue round %d idx %d: %v", round, idx, rErr)
				}
			case idx%2 == 0:
				if aErr := tbl.AckLease(ctx, queue.AckLeaseReq{
					ItemIDHash: ci.ItemIDHash,
					LeaseToken: ci.LeaseToken,
					ClientID:   "worker-uaf",
				}); aErr != nil {
					stop.Store(true)
					wg.Wait()
					t.Fatalf("AckLease idx %d: %v", idx, aErr)
				}
			default:
				if xErr := tbl.CancelItem(ctx, queue.CancelItemReq{
					Pointer:    ptr,
					ItemIDHash: ci.ItemIDHash,
					GroupID:    ci.GroupID,
				}); xErr != nil {
					stop.Store(true)
					wg.Wait()
					t.Fatalf("CancelItem idx %d: %v", idx, xErr)
				}
			}
		}
	}

	stop.Store(true)
	wg.Wait()
	if firstErr != nil {
		t.Fatal(firstErr)
	}
}

func TestArenaSetMaxBytesReservedCeilingOverLimitAndFinalizeCap(t *testing.T) {
	a := NewArena(64<<10, true)
	defer func() { _ = a.Close() }()

	// Initial cap: 64 KiB, over-limit = 0.
	if got := a.OverLimitBytes(); got != 0 {
		t.Fatalf("initial OverLimitBytes = %d, want 0", got)
	}

	// Allocate 16 KiB (one 16 KiB class-4 chunk).
	pl14k := bytes.Repeat([]byte("a"), 14<<10)
	h1, len1, err := a.AllocPackedItem([]byte("item-1"), nil, pl14k)
	if err != nil {
		t.Fatalf("AllocPackedItem item-1: %v", err)
	}
	if got := a.AllocatedBytes(); got != 16<<10 {
		t.Fatalf("AllocatedBytes = %d, want %d", got, 16<<10)
	}

	// Pre-reserve another 16 KiB for an in-flight primary write.
	res, ok := a.ReservePacked(packedItemSize([]byte("item-2"), nil, pl14k))
	if !ok || res != 16<<10 {
		t.Fatalf("ReservePacked = (%d, %v), want (%d, true)", res, ok, 16<<10)
	}

	// Lower maxBytes to 4 KiB while 16 KiB is allocated and 16 KiB is reserved.
	a.SetMaxBytes(4 << 10)
	if got := a.AvailableBytes(); got != 0 {
		t.Fatalf("AvailableBytes after shrink = %d, want 0", got)
	}
	// New reservations and RespectingReserved allocations MUST enforce the new 4 KiB cap immediately.
	if _, ok := a.ReserveBytes(256); ok {
		t.Fatalf("ReserveBytes must reject immediately after SetMaxBytes(4 KiB)")
	}
	if _, _, err := a.AllocPackedItemRespectingReserved([]byte("refill"), nil, []byte("x")); !errors.Is(err, queue.ErrArenaFull) {
		t.Fatalf("AllocPackedItemRespectingReserved = %v, want ErrArenaFull", err)
	}

	// Apply allocation for the already-reserved write MUST succeed under reservedApplyCeiling.
	h2, len2, err := a.AllocPackedItem([]byte("item-2"), nil, pl14k)
	if err != nil {
		t.Fatalf("AllocPackedItem for pre-reserved write failed after shrink: %v", err)
	}
	if got := a.AllocatedBytes(); got != 32<<10 {
		t.Fatalf("AllocatedBytes = %d, want %d", got, 32<<10)
	}
	if got := a.OverLimitBytes(); got != 28<<10 {
		t.Fatalf("OverLimitBytes = %d, want %d", got, 28<<10)
	}

	// Releasing the last reservation clears reservedApplyCeiling.
	a.ReleaseReserved(res)
	if _, _, err := a.AllocPackedItem([]byte("item-3"), nil, []byte("x")); !errors.Is(err, queue.ErrArenaFull) {
		t.Fatalf("AllocPackedItem after reservation drained = %v, want ErrArenaFull", err)
	}

	// Non-growing ReallocPackedItem (same class) still succeeds even while over cap.
	pl14kB := bytes.Repeat([]byte("b"), 14<<10)
	h2b, len2b, err := a.ReallocPackedItem(h2, len2, []byte("item-2"), nil, pl14kB)
	if err != nil {
		t.Fatalf("non-growing ReallocPackedItem while over cap failed: %v", err)
	}
	h2, len2 = h2b, len2b

	// Growing ReallocPackedItem (16 KiB -> 64 KiB) fails without force, succeeds with ReallocPackedItemForce.
	pl32k := bytes.Repeat([]byte("c"), 32<<10)
	if _, _, err := a.ReallocPackedItem(h2, len2, []byte("item-2"), nil, pl32k); !errors.Is(err, queue.ErrArenaFull) {
		t.Fatalf("growing ReallocPackedItem without force = %v, want ErrArenaFull", err)
	}
	h2c, len2c, err := a.ReallocPackedItemForce(h2, len2, []byte("item-2"), nil, pl32k)
	if err != nil {
		t.Fatalf("ReallocPackedItemForce failed: %v", err)
	}
	_, _, gotPl, err := a.ReadPackedItemCopy(h2c, len2c)
	if err != nil || !bytes.Equal(gotPl, pl32k) {
		t.Fatalf("ReadPackedItemCopy after ReallocPackedItemForce: err=%v len=%d", err, len(gotPl))
	}
	if got := a.OverLimitBytes(); got != (16<<10)+(64<<10)-(4<<10) {
		t.Fatalf("OverLimitBytes after ReallocPackedItemForce = %d, want %d", got, (16<<10)+(64<<10)-(4<<10))
	}

	// Free everything -> OverLimitBytes returns to 0.
	if err := a.Free(h1); err != nil {
		t.Fatalf("Free h1: %v", err)
	}
	if err := a.Free(h2c); err != nil {
		t.Fatalf("Free h2c: %v", err)
	}
	_ = len1
	if got := a.OverLimitBytes(); got != 0 {
		t.Fatalf("OverLimitBytes after free = %d, want 0", got)
	}

	// Unbounded maxBytes (0) reports OverLimitBytes == 0.
	a.SetMaxBytes(0)
	if got := a.OverLimitBytes(); got != 0 {
		t.Fatalf("OverLimitBytes when unbounded = %d, want 0", got)
	}

	// Dynamic SetFinalizeMaxBytes: clamping, unlimited, enforcement, and race safety.
	a.SetFinalizeMaxBytes(1) // clamps to arenaFinalizeChunkSize (64 B)
	if got := a.FinalizeMaxBytes(); got != arenaFinalizeChunkSize {
		t.Fatalf("FinalizeMaxBytes(1) = %d, want %d", got, arenaFinalizeChunkSize)
	}
	fh1, _, err := a.AllocPackedFinalizeItem([]byte("fin-1"))
	if err != nil {
		t.Fatalf("AllocPackedFinalizeItem fin-1: %v", err)
	}
	if _, _, err := a.AllocPackedFinalizeItem([]byte("fin-2")); !errors.Is(err, queue.ErrArenaFull) {
		t.Fatalf("AllocPackedFinalizeItem at 1-slot cap = %v, want ErrArenaFull", err)
	}
	a.SetFinalizeMaxBytes(0) // disables cap
	if got := a.FinalizeMaxBytes(); got != 0 {
		t.Fatalf("FinalizeMaxBytes(0) = %d, want 0", got)
	}
	fh2, _, err := a.AllocPackedFinalizeItem([]byte("fin-2"))
	if err != nil {
		t.Fatalf("AllocPackedFinalizeItem unbounded fin-2: %v", err)
	}

	// Concurrent SetFinalizeMaxBytes + FinalizeAvailableBytes under -race.
	var wg sync.WaitGroup
	stopCh := make(chan struct{})
	wg.Add(2)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stopCh:
				return
			default:
				a.SetFinalizeMaxBytes(arenaFinalizeChunkSize)
				a.SetFinalizeMaxBytes(4 * arenaFinalizeChunkSize)
				a.SetFinalizeMaxBytes(0)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			_ = a.FinalizeMaxBytes()
			_ = a.FinalizeAvailableBytes()
		}
		close(stopCh)
	}()
	wg.Wait()
	_ = a.Free(fh1)
	_ = a.Free(fh2)
}
