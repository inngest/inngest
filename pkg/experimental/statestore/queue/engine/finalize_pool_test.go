package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

func TestFinalizePool_SlabBoundaryAndStaleHandlePoison(t *testing.T) {
	const (
		slotsPerSlab = arenaFinalizeChunksPerSlab // 1024
		totalAllocs  = slotsPerSlab + 1           // 1025: slab 0 [0..1023] + slab 1 [0]
		poolCap      = int64(totalAllocs) * arenaFinalizeChunkSize
	)
	a := NewArenaWithFinalizePool(4096, poolCap, true)
	defer func() { _ = a.Close() }()

	if got := a.FinalizeMaxBytes(); got != poolCap {
		t.Fatalf("FinalizeMaxBytes = %d, want %d", got, poolCap)
	}

	handles := make([]ArenaHandle, totalAllocs)
	encLens := make([]uint32, totalAllocs)
	ids := make([][24]byte, totalAllocs)

	for i := 0; i < totalAllocs; i++ {
		gid := makeGroupIDWithTS(10_000, uint64(i+1))
		ids[i] = queue.FinalizeItemIDBuf(gid)
		h, encLen, err := a.AllocPackedFinalizeItem(ids[i][:])
		if err != nil {
			t.Fatalf("AllocPackedFinalizeItem(%d): %v", i, err)
		}
		handles[i] = h
		encLens[i] = encLen

		class, slabIdx, chunkIdx, tag, ok := decodeArenaHandle(h)
		if !ok {
			t.Fatalf("decodeArenaHandle(%d) failed", i)
		}
		if class != arenaFinalizeClass {
			t.Fatalf("handle %d class=%d, want %d", i, class, arenaFinalizeClass)
		}
		wantSlab := uint32(i / slotsPerSlab)
		wantChunk := uint16(i % slotsPerSlab)
		if slabIdx != wantSlab || chunkIdx != wantChunk || tag != 1 {
			t.Fatalf("handle %d decoded=(slab=%d chunk=%d tag=%d), want (slab=%d chunk=%d tag=1)",
				i, slabIdx, chunkIdx, tag, wantSlab, wantChunk)
		}
	}

	// Finalize pool accounting is strictly decoupled from user-data AllocatedBytes.
	if got := a.AllocatedBytes(); got != 0 {
		t.Fatalf("user-data AllocatedBytes = %d, want 0", got)
	}
	if got := a.FinalizeAllocatedChunks(); got != totalAllocs {
		t.Fatalf("FinalizeAllocatedChunks = %d, want %d", got, totalAllocs)
	}
	if got := a.FinalizeAllocatedBytes(); got != poolCap {
		t.Fatalf("FinalizeAllocatedBytes = %d, want %d", got, poolCap)
	}
	if got := a.FinalizeAvailableBytes(); got != 0 {
		t.Fatalf("FinalizeAvailableBytes = %d, want 0", got)
	}

	// At cap, AllocPackedFinalizeItem returns errArenaOutOfMemory; Force bypasses cap.
	extraID := queue.FinalizeItemIDBuf(makeGroupIDWithTS(10_000, 99999))
	if _, _, err := a.AllocPackedFinalizeItem(extraID[:]); !errors.Is(err, errArenaOutOfMemory) {
		t.Fatalf("AllocPackedFinalizeItem at cap = %v, want errArenaOutOfMemory", err)
	}
	fh, fLen, err := a.AllocPackedFinalizeItemForce(extraID[:])
	if err != nil {
		t.Fatalf("AllocPackedFinalizeItemForce at cap: %v", err)
	}
	if got := a.FinalizeAllocatedChunks(); got != totalAllocs+1 {
		t.Fatalf("FinalizeAllocatedChunks after force = %d, want %d", got, totalAllocs+1)
	}
	if !a.PackedItemIDMatches(fh, fLen, extraID[:]) {
		t.Fatal("PackedItemIDMatches failed for forced finalize handle")
	}
	if err := a.Free(fh); err != nil {
		t.Fatalf("Free forced handle: %v", err)
	}

	// Verify ReadPackedItemCopy and PackedItemIDMatches on slab-0 boundaries and slab-1 slot 0.
	for _, idx := range []int{0, 1, slotsPerSlab - 1, slotsPerSlab} {
		idBytes, ckBytes, plBytes, err := a.ReadPackedItemCopy(handles[idx], encLens[idx])
		if err != nil {
			t.Fatalf("ReadPackedItemCopy(%d): %v", idx, err)
		}
		if !bytes.Equal(idBytes, ids[idx][:]) || len(ckBytes) != 0 || len(plBytes) != 0 {
			t.Fatalf("slot %d mismatch: id=%x ck=%d pl=%d", idx, idBytes, len(ckBytes), len(plBytes))
		}
		if !a.PackedItemIDMatches(handles[idx], encLens[idx], ids[idx][:]) {
			t.Fatalf("slot %d PackedItemIDMatches want true", idx)
		}
		wrong := ids[(idx+1)%totalAllocs]
		if a.PackedItemIDMatches(handles[idx], encLens[idx], wrong[:]) {
			t.Fatalf("slot %d PackedItemIDMatches want false for different ID", idx)
		}
	}

	// Free slot 1023 of slab 0 and slot 0 of slab 1: verify PoisonOnFree and stale-handle rejection.
	for _, idx := range []int{slotsPerSlab - 1, slotsPerSlab} {
		h := handles[idx]
		_, slabIdx, chunkIdx, _, _ := decodeArenaHandle(h)
		if err := a.Free(h); err != nil {
			t.Fatalf("Free(%d): %v", idx, err)
		}
		if _, _, _, err := a.ReadPackedItemCopy(h, encLens[idx]); !errors.Is(err, errArenaInvalidHandle) {
			t.Fatalf("ReadPackedItemCopy on freed slot %d = %v, want errArenaInvalidHandle", idx, err)
		}
		if err := a.Free(h); !errors.Is(err, errArenaInvalidHandle) {
			t.Fatalf("double Free on slot %d = %v, want errArenaInvalidHandle", idx, err)
		}

		// Verify 0xDEADBEEF poison pattern written across the freed 64-byte chunk.
		a.mu.RLock()
		off := int(chunkIdx) * arenaFinalizeChunkSize
		chunk := a.slabs[arenaFinalizeClass][slabIdx].data[off : off+arenaFinalizeChunkSize]
		for offW := 0; offW < arenaFinalizeChunkSize; offW += 4 {
			if got := binary.BigEndian.Uint32(chunk[offW : offW+4]); got != 0xDEADBEEF {
				a.mu.RUnlock()
				t.Fatalf("slot %d offset %d not poisoned: got %#x, want 0xDEADBEEF", idx, offW, got)
			}
		}
		a.mu.RUnlock()

		// Re-allocate that slot -> tag increments to 2, old handle still rejected!
		reID := queue.FinalizeItemIDBuf(makeGroupIDWithTS(20_000, uint64(idx+1)))
		nh, nLen, err := a.AllocPackedFinalizeItem(reID[:])
		if err != nil {
			t.Fatalf("re-alloc slot %d: %v", idx, err)
		}
		_, _, _, newTag, ok := decodeArenaHandle(nh)
		if !ok || newTag != 2 {
			t.Fatalf("re-alloc slot %d tag=%d ok=%v, want tag=2", idx, newTag, ok)
		}
		if _, _, _, err := a.ReadPackedItemCopy(h, encLens[idx]); !errors.Is(err, errArenaInvalidHandle) {
			t.Fatalf("stale handle %d must be rejected after slot reuse, got %v", idx, err)
		}
		gotID, _, _, err := a.ReadPackedItemCopy(nh, nLen)
		if err != nil || !bytes.Equal(gotID, reID[:]) {
			t.Fatalf("re-allocated handle %d read mismatch: err=%v", idx, err)
		}
		handles[idx] = nh
	}

	// Free all handles and confirm finalize pool counters return to 0.
	for i, h := range handles {
		if err := a.Free(h); err != nil {
			t.Fatalf("cleanup Free(%d): %v", i, err)
		}
	}
	if a.FinalizeAllocatedChunks() != 0 || a.FinalizeAllocatedBytes() != 0 {
		t.Fatalf("expected 0 finalize pool usage after freeing all, got chunks=%d bytes=%d",
			a.FinalizeAllocatedChunks(), a.FinalizeAllocatedBytes())
	}
}

func TestFinalizePool_100KArmedRunsUnder1MiBUserArena(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC))
	coldFS := sim.NewSimFS(sim.NewRand(7701))
	cold, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: false})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = cold.Close() }()

	const userArenaBytes int64 = 1 << 20 // 1 MiB = 256 Class-0 chunks
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:          1,
		Log:             log,
		Clock:           clk,
		Cold:            cold,
		ArenaMaxBytes:   userArenaBytes,
		MaxHotDRAMBytes: userArenaBytes,
		MaxKHot:         64,
		MinKHot:         4,
		PoisonOnFree:    true,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	log.BindTable(tbl)
	defer func() { _ = tbl.Close() }()

	sc := makeFullScope(60, 1, 1, 6001)
	ptr := makeRunTestPtr(sc, 1)
	ptrHash := ptr.PointerHash()
	baseMS := clk.NowMS()

	// 1) Arm 100,000 FinalizeOnEmpty runs (old coupled 4 KiB reservation would
	//    require 400 MiB and fail after 256 runs under a 1 MiB user-data Arena!).
	const armedRuns = 100_000
	var itemKeyBuf [16]byte
	for i := 0; i < armedRuns; i++ {
		gid := makeGroupIDWithTS(baseMS, uint64(i+1))
		binary.LittleEndian.PutUint64(itemKeyBuf[0:8], uint64(i+1))
		binary.LittleEndian.PutUint64(itemKeyBuf[8:16], 0x51a7e)
		tbl.runs.OnConfirmFinalizeOnEmpty(gid, sc, ptrHash, queue.ItemKey(itemKeyBuf))
	}

	if got := tbl.runs.UnfinalizedCount(); got != armedRuns {
		t.Fatalf("UnfinalizedCount = %d, want %d", got, armedRuns)
	}
	if got := tbl.ReservedFinalizeBytes(); got != 0 {
		t.Fatalf("ReservedFinalizeBytes = %d, want 0", got)
	}
	if got := tbl.ArenaAllocatedBytes(); got != 0 {
		t.Fatalf("ArenaAllocatedBytes = %d, want 0", got)
	}
	if got := tbl.AdaptiveKHot(); got != 64 {
		t.Fatalf("AdaptiveKHot with 100K armed runs = %d, want MaxKHot=64", got)
	}

	// 2) Full 1 MiB (256 Class-0 chunks) user-data Arena capacity remains 100%
	//    usable for normal Enqueue + ConfirmLease without ErrArenaFull!
	ptrUser := makeRunTestPtr(sc, 2)
	fullUserChunks := int(userArenaBytes / int64(arenaClassSizes[0])) // 256
	for i := 0; i < fullUserChunks; i++ {
		gid := makeGroupIDWithTS(baseMS+1000, uint64(armedRuns+i+1))
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer:         ptrUser,
			ItemID:          []byte(fmt.Sprintf("u1m-%d", i)),
			GroupID:         gid,
			AtMS:            baseMS,
			Payload:         []byte("ok"),
			FinalizeOnEmpty: true,
		}); err != nil {
			t.Fatalf("Enqueue %d/%d under 1 MiB arena with 100K armed runs: %v", i, fullUserChunks, err)
		}
	}
	// Non-provisional ClaimBatch arms 256 more runs right at 100% full 1 MiB user-data Arena!
	cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:    ptrUser,
		MaxItems:   fullUserChunks,
		LeaseTTLMS: 30_000,
		ClientID:   "w-1m",
	})
	if err != nil || len(cl.Items) != fullUserChunks {
		t.Fatalf("ClaimBatch %d items at 100%% user-data Arena: got %d err=%v", fullUserChunks, len(cl.Items), err)
	}
	if got := tbl.runs.UnfinalizedCount(); got != armedRuns+uint32(fullUserChunks) {
		t.Fatalf("UnfinalizedCount = %d, want %d", got, armedRuns+fullUserChunks)
	}
	if err := tbl.VerifyRunTrackerInvariants(); err != nil {
		t.Fatalf("VerifyRunTrackerInvariants: %v", err)
	}
}

func TestFinalizePool_WideCancelDrainsViaClaimWorkUnder64KiBPool(t *testing.T) {
	for _, mode := range []string{"BulkCancel", "CancelPointer"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Date(2026, 7, 2, 0, 0, 0, 0, time.UTC))
			hub := NewReadyHub(clk, 0, 0)
			defer hub.Close()

			const (
				numRuns       = 3000
				poolMaxBytes  = 64 << 10 // 64 KiB = exactly 1,024 finalize slots
				poolMaxSlots  = int(poolMaxBytes / arenaFinalizeChunkSize)
				cancelBatchSz = 250
			)
			log := NewLocalLog()
			tbl, err := NewTable(TableOptions{
				VShard:               1,
				Log:                  log,
				Clock:                clk,
				Observer:             hub,
				FinalizePoolMaxBytes: poolMaxBytes,
				PoisonOnFree:         true,
			})
			if err != nil {
				t.Fatalf("NewTable: %v", err)
			}
			log.BindTable(tbl)
			defer func() { _ = tbl.Close() }()

			sc := makeFullScope(61, 1, 1, 6101)
			ptrStep := makeRunTestPtr(sc, 1)
			baseMS := clk.NowMS()

			// Enqueue + non-provisional ClaimBatch arms all 3,000 runs.
			expectedRuns := make(map[[16]byte]int, numRuns)
			for start := 0; start < numRuns; start += cancelBatchSz {
				for i := start; i < start+cancelBatchSz; i++ {
					gid := makeGroupIDWithTS(baseMS, uint64(i+1))
					expectedRuns[gid] = 0
					if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
						Pointer:         ptrStep,
						ItemID:          []byte(fmt.Sprintf("wc-%s-%d", mode, i)),
						GroupID:         gid,
						AtMS:            baseMS,
						Payload:         []byte("p"),
						FinalizeOnEmpty: true,
					}); err != nil {
						t.Fatalf("Enqueue %d: %v", i, err)
					}
				}
				cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
					Pointer:    ptrStep,
					MaxItems:   cancelBatchSz,
					LeaseTTLMS: 60_000,
					ClientID:   "w-arm",
				})
				if err != nil || len(cl.Items) != cancelBatchSz {
					t.Fatalf("ClaimBatch %d: len=%d err=%v", start, len(cl.Items), err)
				}
			}

			// Single wide cancel cancels all 3,000 runs (> 2.9x poolMaxSlots!).
			if mode == "BulkCancel" {
				if err := tbl.BulkCancel(ctx, queue.BulkCancelReq{
					GroupScope: sc.L4,
					StartMS:    baseMS - 1,
					EndMS:      baseMS + 1,
				}); err != nil {
					t.Fatalf("BulkCancel: %v", err)
				}
			} else {
				if err := tbl.CancelPointer(ctx, ptrStep); err != nil {
					t.Fatalf("CancelPointer: %v", err)
				}
			}

			if err := tbl.LastApplyError(); err != nil {
				t.Fatalf("LastApplyError after %s = %v", mode, err)
			}
			if got := tbl.FinalizePoolAllocatedBytes(); got != poolMaxBytes {
				t.Fatalf("FinalizePoolAllocatedBytes = %d, want %d", got, poolMaxBytes)
			}
			if got := tbl.PendingFinalizeCount(); got != numRuns-poolMaxSlots {
				t.Fatalf("PendingFinalizeCount = %d, want %d", got, numRuns-poolMaxSlots)
			}
			if err := tbl.VerifyRunTrackerInvariants(); err != nil {
				t.Fatalf("VerifyRunTrackerInvariants right after %s: %v", mode, err)
			}

			// Workers drain all 3,000 F jobs via RunClaimWork + AckLease.
			deps := ClaimWorkDeps{
				Clock: clk,
				Hub:   hub,
				WithTable: func(fn func(*Table) error) error {
					return fn(tbl)
				},
				HasMaterializablePendingFinalizes: tbl.HasMaterializablePendingFinalizes,
			}
			drained := 0
			for drained < numRuns {
				resp, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
					MaxItems:   64,
					LeaseTTLMS: 30_000,
					OwnerID:    [16]byte{7},
					ClientID:   "w-drain",
				})
				if err != nil {
					t.Fatalf("RunClaimWork at drained=%d: %v", drained, err)
				}
				if len(resp.Items) == 0 {
					t.Fatalf("RunClaimWork returned 0 items with %d/%d drained (pending=%d pool=%d)",
						drained, numRuns, tbl.PendingFinalizeCount(), tbl.FinalizePoolAllocatedBytes())
				}
				for _, it := range resp.Items {
					if it.Flags&queue.ItemFlagFinalize == 0 {
						t.Fatalf("unexpected non-finalize item %x", it.ItemIDHash)
					}
					if _, ok := expectedRuns[it.GroupID]; !ok {
						t.Fatalf("unexpected finalize GroupID %x", it.GroupID)
					}
					expectedRuns[it.GroupID]++
					if err := tbl.AckLease(ctx, queue.AckLeaseReq{
						ItemIDHash: it.ItemIDHash,
						LeaseToken: it.LeaseToken,
						ClientID:   "w-drain",
					}); err != nil {
						t.Fatalf("AckLease F %x: %v", it.GroupID, err)
					}
					drained++
				}
				if got := tbl.FinalizePoolAllocatedBytes(); got > poolMaxBytes {
					t.Fatalf("FinalizePoolAllocatedBytes=%d exceeded cap %d during drain", got, poolMaxBytes)
				}
				if drained%500 == 0 {
					if err := tbl.VerifyRunTrackerInvariants(); err != nil {
						t.Fatalf("VerifyRunTrackerInvariants at drained=%d: %v", drained, err)
					}
				}
			}

			for gid, cnt := range expectedRuns {
				if cnt != 1 {
					t.Fatalf("run %x finalized %d times, want 1", gid, cnt)
				}
			}
			if len(tbl.RunTrackerSnapshot()) != 0 {
				t.Fatalf("expected 0 tracked runs after drain, got %d", len(tbl.RunTrackerSnapshot()))
			}
			if tbl.PendingFinalizeCount() != 0 || tbl.FinalizePoolAllocatedBytes() != 0 {
				t.Fatalf("expected empty finalize pool at quiescence: pending=%d pool=%d",
					tbl.PendingFinalizeCount(), tbl.FinalizePoolAllocatedBytes())
			}
			if err := tbl.VerifyRunTrackerInvariants(); err != nil {
				t.Fatalf("final VerifyRunTrackerInvariants: %v", err)
			}
		})
	}
}

func TestFinalizePool_PostCancelEnqueueWhilePendingFinalize(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 7, 3, 0, 0, 0, 0, time.UTC))
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:               1,
		Log:                  log,
		Clock:                clk,
		FinalizePoolMaxBytes: arenaFinalizeChunkSize, // exactly 1 finalize slot
		PoisonOnFree:         true,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	log.BindTable(tbl)
	defer func() { _ = tbl.Close() }()

	sc := makeFullScope(62, 1, 1, 6201)
	ptrStep := makeRunTestPtr(sc, 1)
	ptrFin := queue.FinalizePointer(sc)
	baseMS := clk.NowMS()

	r1 := makeGroupIDWithTS(baseMS, 1)
	r2 := makeGroupIDWithTS(baseMS, 2)
	r3 := makeGroupIDWithTS(baseMS, 3)

	confirmedFinalizeStart(t, tbl, clk, ptrStep, r1, "pf-r1-start")
	confirmedFinalizeStart(t, tbl, clk, ptrStep, r2, "pf-r2-start")
	confirmedFinalizeStart(t, tbl, clk, ptrStep, r3, "pf-r3-start")

	// Cancel all 3 runs under a 1-slot pool -> 1 hot F + 2 pending Fs.
	if err := tbl.CancelPointer(ctx, ptrStep); err != nil {
		t.Fatalf("CancelPointer: %v", err)
	}
	if tbl.FinalizePoolAllocatedBytes() != arenaFinalizeChunkSize || tbl.PendingFinalizeCount() != 2 {
		t.Fatalf("after cancel: pool=%d pending=%d, want 64 / 2", tbl.FinalizePoolAllocatedBytes(), tbl.PendingFinalizeCount())
	}

	// Identify which run is hot and which two are pending.
	pendingRuns := tbl.pendingFinalizes.Snapshot()
	if len(pendingRuns) != 2 {
		t.Fatalf("pending snapshot len=%d, want 2", len(pendingRuns))
	}
	pendRearmGID := pendingRuns[0].GroupID
	pendRefinGID := pendingRuns[1].GroupID

	// Case A (re-arm): enqueue a late job for pendRearmGID while its F is STILL pending.
	ptrLate := makeRunTestPtr(sc, 2)
	lateA, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrLate,
		ItemID:  []byte("late-rearm"),
		GroupID: pendRearmGID,
		AtMS:    baseMS + 10,
	})
	if err != nil {
		t.Fatalf("Enqueue late-rearm: %v", err)
	}

	// Case B (re-finalize via SawEnqueueWhileFinalizing): enqueue AND complete a
	// late job for pendRefinGID while its F_1 is STILL pending!
	lateB, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrLate,
		ItemID:  []byte("late-refin"),
		GroupID: pendRefinGID,
		AtMS:    baseMS,
	})
	if err != nil {
		t.Fatalf("Enqueue late-refin: %v", err)
	}
	clB, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrLate, MaxItems: 1, LeaseTTLMS: 10_000, ClientID: "w-b"})
	if err != nil || len(clB.Items) != 1 || clB.Items[0].ItemIDHash != lateB.ItemIDHash {
		t.Fatalf("Claim late-refin: items=%+v err=%v", clB.Items, err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: lateB.ItemIDHash, LeaseToken: clB.Items[0].LeaseToken, ClientID: "w-b"}); err != nil {
		t.Fatalf("Ack late-refin: %v", err)
	}
	// pendRefinGID now has NormalJobs == 0, Finalizing == true, SawEnqueueWhileFinalizing == true,
	// and F_1 STILL sitting in pendingFinalizes!
	if err := tbl.VerifyRunTrackerInvariants(); err != nil {
		t.Fatalf("VerifyRunTrackerInvariants with late jobs on pending Fs: %v", err)
	}

	// 1) Drain the initially-hot F -> releases the 1 pool slot and materializes pendRearmGID's F.
	clF0, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrFin, MaxItems: 1, LeaseTTLMS: 10_000, ClientID: "w-f"})
	if err != nil || len(clF0.Items) != 1 {
		t.Fatalf("Claim F0: items=%d err=%v", len(clF0.Items), err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: clF0.Items[0].ItemIDHash, LeaseToken: clF0.Items[0].LeaseToken, ClientID: "w-f"}); err != nil {
		t.Fatalf("Ack F0: %v", err)
	}

	// 2) Claim & ack pendRearmGID's F while lateA is still alive -> must re-arm!
	clFA, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrFin, MaxItems: 1, LeaseTTLMS: 10_000, ClientID: "w-f"})
	if err != nil || len(clFA.Items) != 1 || clFA.Items[0].GroupID != pendRearmGID {
		t.Fatalf("Claim pendRearmGID F: items=%+v err=%v", clFA.Items, err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: clFA.Items[0].ItemIDHash, LeaseToken: clFA.Items[0].LeaseToken, ClientID: "w-f"}); err != nil {
		t.Fatalf("Ack pendRearmGID F: %v", err)
	}
	if ins := tbl.InspectRun(sc.L4, pendRearmGID); !ins.Tracked || ins.Finalizing || ins.NormalJobs != 1 {
		t.Fatalf("pendRearmGID after F1 ack = %+v, want re-armed with 1 job", ins)
	}
	if got := tbl.FinalizeRearmCount(); got != 1 {
		t.Fatalf("FinalizeRearmCount after Case A = %d, want 1", got)
	}

	// 3) Acking pendRearmGID's F freed the slot and materialized pendRefinGID's F_1.
	//    Claiming & acking F_1 must re-enqueue F_2 directly via reused 64 B handle!
	clFB1, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrFin, MaxItems: 1, LeaseTTLMS: 10_000, ClientID: "w-f"})
	if err != nil || len(clFB1.Items) != 1 || clFB1.Items[0].GroupID != pendRefinGID {
		t.Fatalf("Claim pendRefinGID F1: items=%+v err=%v", clFB1.Items, err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: clFB1.Items[0].ItemIDHash, LeaseToken: clFB1.Items[0].LeaseToken, ClientID: "w-f"}); err != nil {
		t.Fatalf("Ack pendRefinGID F1: %v", err)
	}
	if ins := tbl.InspectRun(sc.L4, pendRefinGID); !ins.Tracked || !ins.Finalizing || ins.NormalJobs != 0 {
		t.Fatalf("pendRefinGID after F1 ack = %+v, want Finalizing (F2 re-enqueued)", ins)
	}
	if got := tbl.FinalizeRearmCount(); got != 2 {
		t.Fatalf("FinalizeRearmCount after Case B = %d, want 2", got)
	}

	// Claim & ack F_2 for pendRefinGID -> untracks cleanly.
	clFB2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrFin, MaxItems: 1, LeaseTTLMS: 10_000, ClientID: "w-f"})
	if err != nil || len(clFB2.Items) != 1 || clFB2.Items[0].GroupID != pendRefinGID {
		t.Fatalf("Claim pendRefinGID F2: items=%+v err=%v", clFB2.Items, err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: clFB2.Items[0].ItemIDHash, LeaseToken: clFB2.Items[0].LeaseToken, ClientID: "w-f"}); err != nil {
		t.Fatalf("Ack pendRefinGID F2: %v", err)
	}
	if ins := tbl.InspectRun(sc.L4, pendRefinGID); ins.Tracked {
		t.Fatalf("pendRefinGID should be untracked after F2 ack, got %+v", ins)
	}

	// Complete lateA -> emits pendRearmGID's second F -> claim & ack to quiescence.
	clk.Advance(10 * time.Millisecond)
	clLateA, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrLate, MaxItems: 1, LeaseTTLMS: 10_000, ClientID: "w-a"})
	if err != nil || len(clLateA.Items) != 1 || clLateA.Items[0].ItemIDHash != lateA.ItemIDHash {
		t.Fatalf("Claim lateA: items=%+v err=%v", clLateA.Items, err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: lateA.ItemIDHash, LeaseToken: clLateA.Items[0].LeaseToken, ClientID: "w-a"}); err != nil {
		t.Fatalf("Ack lateA: %v", err)
	}
	clFA2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrFin, MaxItems: 1, LeaseTTLMS: 10_000, ClientID: "w-f"})
	if err != nil || len(clFA2.Items) != 1 || clFA2.Items[0].GroupID != pendRearmGID {
		t.Fatalf("Claim pendRearmGID F2: items=%+v err=%v", clFA2.Items, err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: clFA2.Items[0].ItemIDHash, LeaseToken: clFA2.Items[0].LeaseToken, ClientID: "w-f"}); err != nil {
		t.Fatalf("Ack pendRearmGID F2: %v", err)
	}

	if len(tbl.RunTrackerSnapshot()) != 0 || tbl.PendingFinalizeCount() != 0 || tbl.FinalizePoolAllocatedBytes() != 0 {
		t.Fatalf("expected clean quiescence: runs=%d pending=%d pool=%d",
			len(tbl.RunTrackerSnapshot()), tbl.PendingFinalizeCount(), tbl.FinalizePoolAllocatedBytes())
	}
	if err := tbl.VerifyRunTrackerInvariants(); err != nil {
		t.Fatalf("final VerifyRunTrackerInvariants: %v", err)
	}
}

func TestFinalizePool_FollowerClaimPendingFinalizeAndFullUserArena(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 7, 4, 0, 0, 0, 0, time.UTC))

	leaderLog := NewLocalLog()
	leader, err := NewTable(TableOptions{
		VShard:               1,
		Log:                  leaderLog,
		Clock:                clk,
		ArenaMaxBytes:        1 << 20,
		FinalizePoolMaxBytes: 16 << 20,
		PoisonOnFree:         true,
	})
	if err != nil {
		t.Fatalf("NewTable leader: %v", err)
	}
	leaderLog.BindTable(leader)
	defer func() { _ = leader.Close() }()

	followerLog := NewLocalLog()
	follower, err := NewTable(TableOptions{
		VShard:               1,
		Log:                  followerLog,
		Clock:                clk,
		ArenaMaxBytes:        1 << 20,
		FinalizePoolMaxBytes: 2 * arenaFinalizeChunkSize, // only 2 finalize slots!
		PoisonOnFree:         true,
	})
	if err != nil {
		t.Fatalf("NewTable follower: %v", err)
	}
	followerLog.BindTable(follower)
	defer func() { _ = follower.Close() }()

	var repLSN uint64
	replicate := func() {
		t.Helper()
		for _, r := range leaderLog.RecordsAfter(repLSN) {
			if err := follower.AddReplicated(r.LSN, r.Payload); err != nil {
				t.Fatalf("follower AddReplicated(%d): %v", r.LSN, err)
			}
			if err := follower.Commit(r.LSN); err != nil {
				t.Fatalf("follower Commit(%d): %v", r.LSN, err)
			}
			follower.SetPersistedCommitLSN(r.LSN)
			if err := follower.Apply(r.LSN); err != nil {
				t.Fatalf("follower Apply(%d): %v", r.LSN, err)
			}
			repLSN = r.LSN
		}
	}

	sc := makeFullScope(63, 1, 1, 6301)
	ptrStep := makeRunTestPtr(sc, 1)
	ptrFin := queue.FinalizePointer(sc)
	baseMS := clk.NowMS()

	// Arm 5 runs on leader & replicate.
	const numRuns = 5
	for i := 0; i < numRuns; i++ {
		confirmedFinalizeStart(t, leader, clk, ptrStep, makeGroupIDWithTS(baseMS, uint64(i+1)), fmt.Sprintf("fol-s-%d", i))
	}
	// Also arm 1 extra run with provisional claim so we can test ConfirmLease + AckLease on a 100% full follower user-data Arena.
	ptrExtra := makeRunTestPtr(sc, 2)
	extraGID := makeGroupIDWithTS(baseMS+50_000, 99)
	extraResp, err := leader.Enqueue(ctx, queue.EnqueueReq{
		Pointer:         ptrExtra,
		ItemID:          []byte("fol-extra"),
		GroupID:         extraGID,
		AtMS:            baseMS,
		FinalizeOnEmpty: true,
	})
	if err != nil {
		t.Fatalf("Enqueue extra: %v", err)
	}
	extraCl, err := leader.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:     ptrExtra,
		MaxItems:    1,
		Provisional: true,
		LeaseTTLMS:  5000,
		ClientID:    "w-extra",
	})
	if err != nil || len(extraCl.Items) != 1 {
		t.Fatalf("Claim extra: items=%d err=%v", len(extraCl.Items), err)
	}
	replicate()

	// Fill follower's user-data Arena to 100% (0 bytes free!).
	filler := fillArenaTo(t, follower, int64(arenaClassSizes[0]))
	defer func() {
		for _, h := range filler {
			_ = follower.arena.Free(h)
		}
	}()
	if _, _, err := follower.arena.Alloc(64); !errors.Is(err, errArenaOutOfMemory) {
		t.Fatalf("expected follower user-data arena 100%% full, got err=%v", err)
	}

	// ConfirmLease + AckLease on follower with 100% full user-data Arena succeeds infallibly!
	if err := leader.ConfirmLease(ctx, queue.ConfirmLeaseReq{
		ItemIDHash: extraResp.ItemIDHash,
		LeaseToken: extraCl.Items[0].LeaseToken,
		LeaseTTLMS: 30_000,
		ClientID:   "w-extra",
	}); err != nil {
		t.Fatalf("ConfirmLease extra: %v", err)
	}
	if err := leader.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: extraResp.ItemIDHash,
		LeaseToken: extraCl.Items[0].LeaseToken,
		ClientID:   "w-extra",
	}); err != nil {
		t.Fatalf("AckLease extra: %v", err)
	}
	replicate()

	// BulkCancel all 5 runs -> leader has 6 hot F jobs (0 pending); follower
	// has 2 hot F jobs (at 128 B cap) + 4 pending F jobs!
	if err := leader.BulkCancel(ctx, queue.BulkCancelReq{
		GroupScope: sc.L4,
		StartMS:    baseMS - 1,
		EndMS:      baseMS + 1,
	}); err != nil {
		t.Fatalf("BulkCancel: %v", err)
	}
	replicate()

	if leader.PendingFinalizeCount() != 0 || follower.PendingFinalizeCount() != 4 {
		t.Fatalf("pending counts: leader=%d follower=%d, want 0 / 4",
			leader.PendingFinalizeCount(), follower.PendingFinalizeCount())
	}
	if follower.FinalizePoolAllocatedBytes() != 2*arenaFinalizeChunkSize {
		t.Fatalf("follower pool bytes = %d, want %d", follower.FinalizePoolAllocatedBytes(), 2*arenaFinalizeChunkSize)
	}
	// RunTrackerDigest MUST stay 100% replica-invariant despite different physical locations!
	if leader.RunTrackerDigest() != follower.RunTrackerDigest() {
		t.Fatalf("RunTrackerDigest mismatch: leader=%x follower=%x", leader.RunTrackerDigest(), follower.RunTrackerDigest())
	}
	assertTrackerHealthy(t, leader)
	assertTrackerHealthy(t, follower)

	// Leader claims ALL 6 F jobs in one ClaimBatch (including 4 that are still in
	// follower's pendingFinalizes, exceeding follower's 2-slot pool cap!).
	// Follower replays OpClaim(F) cleanly: first spilling unleased hot Fs, then
	// falling back to AllocPackedFinalizeItemForce when all slots are leased inProg.
	clF, err := leader.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:    ptrFin,
		MaxItems:   10,
		LeaseTTLMS: 30_000,
		ClientID:   "w-fin-all",
	})
	if err != nil || len(clF.Items) != numRuns+1 {
		t.Fatalf("leader ClaimBatch all F: len=%d err=%v", len(clF.Items), err)
	}
	replicate()

	if follower.PendingFinalizeCount() != 0 {
		t.Fatalf("follower PendingFinalizeCount after claiming all F = %d, want 0", follower.PendingFinalizeCount())
	}
	if follower.FinalizePoolAllocatedBytes() != int64(numRuns+1)*arenaFinalizeChunkSize {
		t.Fatalf("follower pool bytes while all leased = %d, want %d",
			follower.FinalizePoolAllocatedBytes(), int64(numRuns+1)*arenaFinalizeChunkSize)
	}
	if leader.RunTrackerDigest() != follower.RunTrackerDigest() {
		t.Fatalf("RunTrackerDigest mismatch after OpClaim(F): leader=%x follower=%x", leader.RunTrackerDigest(), follower.RunTrackerDigest())
	}
	assertTrackerHealthy(t, leader)
	assertTrackerHealthy(t, follower)

	// Ack all 6 F jobs -> both replicas return cleanly to 0 tracked runs & 0 finalize pool bytes.
	for _, it := range clF.Items {
		if err := leader.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: it.ItemIDHash,
			LeaseToken: it.LeaseToken,
			ClientID:   "w-fin-all",
		}); err != nil {
			t.Fatalf("AckLease F %x: %v", it.GroupID, err)
		}
	}
	replicate()

	for name, tbl := range map[string]*Table{"leader": leader, "follower": follower} {
		if len(tbl.RunTrackerSnapshot()) != 0 || tbl.PendingFinalizeCount() != 0 || tbl.FinalizePoolAllocatedBytes() != 0 {
			t.Fatalf("%s not quiescent: runs=%d pending=%d pool=%d",
				name, len(tbl.RunTrackerSnapshot()), tbl.PendingFinalizeCount(), tbl.FinalizePoolAllocatedBytes())
		}
		assertTrackerHealthy(t, tbl)
	}
	if leader.RunTrackerDigest() != follower.RunTrackerDigest() {
		t.Fatalf("final RunTrackerDigest mismatch")
	}
}

func TestFinalizePool_CheckpointV1PendingFinalizesRoundTrip(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 7, 5, 0, 0, 0, 0, time.UTC))

	log1 := NewLocalLog()
	tbl1, err := NewTable(TableOptions{
		VShard:               1,
		Log:                  log1,
		Clock:                clk,
		FinalizePoolMaxBytes: 2 * arenaFinalizeChunkSize, // 2 slots
		PoisonOnFree:         true,
	})
	if err != nil {
		t.Fatalf("NewTable tbl1: %v", err)
	}
	log1.BindTable(tbl1)
	defer func() { _ = tbl1.Close() }()

	sc := makeFullScope(64, 1, 1, 6401)
	ptrStep := makeRunTestPtr(sc, 1)
	ptrFin := queue.FinalizePointer(sc)
	baseMS := clk.NowMS()

	const totalRuns = 5
	for i := 0; i < totalRuns; i++ {
		confirmedFinalizeStart(t, tbl1, clk, ptrStep, makeGroupIDWithTS(baseMS, uint64(i+1)), fmt.Sprintf("ck-s-%d", i))
	}
	if err := tbl1.CancelPointer(ctx, ptrStep); err != nil {
		t.Fatalf("CancelPointer: %v", err)
	}
	// Claim 1 of the 2 hot Fs so the checkpoint has: 1 hot F, 1 inProg F, 3 pending Fs.
	clOne, err := tbl1.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:    ptrFin,
		MaxItems:   1,
		LeaseTTLMS: 30_000,
		ClientID:   "w-ck",
	})
	if err != nil || len(clOne.Items) != 1 {
		t.Fatalf("ClaimBatch 1 F: items=%d err=%v", len(clOne.Items), err)
	}
	assertTrackerHealthy(t, tbl1)

	ckpt, wrote, err := tbl1.SpillAndCheckpoint(ctx, log1.LastLSN())
	if err != nil || !wrote {
		t.Fatalf("SpillAndCheckpoint: wrote=%v err=%v", wrote, err)
	}
	if ver := binary.LittleEndian.Uint16(ckpt.Payload[4:6]); ver != ckptVersion || ckptVersion != 1 {
		t.Fatalf("checkpoint version = %d, want 1", ver)
	}

	// Unknown checkpoint version (e.g. 99) must be rejected cleanly.
	badVerCkpt := ckpt
	badVerCkpt.Payload = append([]byte(nil), ckpt.Payload...)
	binary.LittleEndian.PutUint16(badVerCkpt.Payload[4:6], 99)
	if _, err := decodeCheckpointPayload(badVerCkpt.Payload); !errors.Is(err, errBadCheckpoint) {
		t.Fatalf("unknown checkpoint version decode = %v, want errBadCheckpoint", err)
	}

	// Restore onto a fresh Table with a tiny user-data ArenaMaxBytes (4 KiB = 1
	// chunk, smaller than 2 legacy 4 KiB F jobs!) to prove restored F items
	// allocate strictly from the dedicated finalize pool, never user-data Arena.
	log2 := NewLocalLog()
	tbl2, err := NewTable(TableOptions{
		VShard:               1,
		Log:                  log2,
		Clock:                clk,
		ArenaMaxBytes:        4 << 10,
		FinalizePoolMaxBytes: 2 * arenaFinalizeChunkSize,
		PoisonOnFree:         true,
	})
	if err != nil {
		t.Fatalf("NewTable tbl2: %v", err)
	}
	log2.BindTable(tbl2)
	defer func() { _ = tbl2.Close() }()

	if err := tbl2.RestoreFromCheckpoint(ckpt); err != nil {
		t.Fatalf("RestoreFromCheckpoint: %v", err)
	}
	if tbl2.ArenaAllocatedBytes() != 0 {
		t.Fatalf("restored user-data ArenaAllocatedBytes = %d, want 0", tbl2.ArenaAllocatedBytes())
	}
	if tbl2.FinalizePoolAllocatedBytes() != 2*arenaFinalizeChunkSize {
		t.Fatalf("restored FinalizePoolAllocatedBytes = %d, want %d", tbl2.FinalizePoolAllocatedBytes(), 2*arenaFinalizeChunkSize)
	}
	if tbl2.PendingFinalizeCount() != 3 {
		t.Fatalf("restored PendingFinalizeCount = %d, want 3", tbl2.PendingFinalizeCount())
	}
	if tbl2.RunTrackerDigest() != tbl1.RunTrackerDigest() {
		t.Fatalf("restored RunTrackerDigest mismatch")
	}
	assertTrackerHealthy(t, tbl2)

	// Ack the restored inProg F, then claim & ack the remaining 4 Fs to quiescence.
	if err := tbl2.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: clOne.Items[0].ItemIDHash,
		LeaseToken: clOne.Items[0].LeaseToken,
		ClientID:   "w-ck",
	}); err != nil {
		t.Fatalf("Ack restored inProg F: %v", err)
	}
	acked := 1
	for acked < totalRuns {
		cl, err := tbl2.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    ptrFin,
			MaxItems:   2,
			LeaseTTLMS: 30_000,
			ClientID:   "w-ck2",
		})
		if err != nil || len(cl.Items) == 0 {
			t.Fatalf("ClaimBatch restored F at acked=%d: items=%d err=%v", acked, len(cl.Items), err)
		}
		for _, it := range cl.Items {
			if err := tbl2.AckLease(ctx, queue.AckLeaseReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: it.LeaseToken,
				ClientID:   "w-ck2",
			}); err != nil {
				t.Fatalf("Ack restored F %x: %v", it.GroupID, err)
			}
			acked++
		}
	}
	if len(tbl2.RunTrackerSnapshot()) != 0 || tbl2.PendingFinalizeCount() != 0 || tbl2.FinalizePoolAllocatedBytes() != 0 {
		t.Fatalf("expected clean quiescence on restored table: runs=%d pending=%d pool=%d",
			len(tbl2.RunTrackerSnapshot()), tbl2.PendingFinalizeCount(), tbl2.FinalizePoolAllocatedBytes())
	}
	assertTrackerHealthy(t, tbl2)
}

func TestFinalizePool_RequeueReplacePayloadRejected(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 7, 6, 0, 0, 0, 0, time.UTC))
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:               1,
		Log:                  log,
		Clock:                clk,
		FinalizePoolMaxBytes: 4 * arenaFinalizeChunkSize,
		PoisonOnFree:         true,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	log.BindTable(tbl)
	defer func() { _ = tbl.Close() }()

	sc := makeFullScope(65, 1, 1, 6501)
	ptrStep := makeRunTestPtr(sc, 1)
	ptrFin := queue.FinalizePointer(sc)
	gid := makeGroupIDWithTS(clk.NowMS(), 1)

	startKey, startTok := confirmedFinalizeStart(t, tbl, clk, ptrStep, gid, "req-pl-start")
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: startKey, LeaseToken: startTok, ClientID: "w1"}); err != nil {
		t.Fatalf("AckLease start: %v", err)
	}

	clF, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:    ptrFin,
		MaxItems:   1,
		LeaseTTLMS: 30_000,
		ClientID:   "w-f",
	})
	if err != nil || len(clF.Items) != 1 {
		t.Fatalf("ClaimBatch F: items=%d err=%v", len(clF.Items), err)
	}
	fItem := clF.Items[0]

	// Table.Requeue must reject ReplacePayload on a finalize job with ErrInvalidArg.
	err = tbl.Requeue(ctx, queue.RequeueReq{
		ItemIDHash:     fItem.ItemIDHash,
		LeaseToken:     fItem.LeaseToken,
		NewAtMS:        clk.NowMS() + 500,
		ReplacePayload: true,
		Payload:        []byte("must-not-replace"),
		ClientID:       "w-f",
	})
	if !errors.Is(err, queue.ErrInvalidArg) {
		t.Fatalf("Requeue(F, ReplacePayload: true) = %v, want ErrInvalidArg", err)
	}

	// Direct Arena.ReallocPackedItem on a finalize-class handle must also reject with ErrInvalidArg.
	ip, ok := tbl.inProg.Get(fItem.ItemIDHash)
	if !ok {
		t.Fatalf("expected F still inProg after rejected Requeue")
	}
	if _, _, err := tbl.arena.ReallocPackedItem(ip.ArenaHandle, ip.EncodedLen, fItem.ItemID, nil, []byte("forbidden")); !errors.Is(err, queue.ErrInvalidArg) {
		t.Fatalf("Arena.ReallocPackedItem on finalize handle = %v, want ErrInvalidArg", err)
	}

	// Replaying a raw OpRequeue WAL record with ReplacePayload=true on F must
	// ignore payload replacement and keep F payload-free inside arenaFinalizeClass.
	rec, err := tbl.prepareOverlayRec([]Mutation{{
		Op:             OpRequeue,
		ItemIDHash:     fItem.ItemIDHash,
		LeaseToken:     fItem.LeaseToken,
		AtMS:           clk.NowMS() + 100,
		NowMS:          clk.NowMS(),
		ReplacePayload: true,
		Payload:        []byte("replayed-payload"),
	}}, true)
	if err != nil {
		t.Fatalf("prepareOverlayRec raw OpRequeue: %v", err)
	}
	s, err := tbl.stagePreparedLocked(rec)
	if err != nil {
		t.Fatalf("stagePreparedLocked raw OpRequeue: %v", err)
	}
	if err := log.Finish(ctx, s); err != nil {
		tbl.releaseOverlayRec(rec)
		t.Fatalf("Finish raw OpRequeue: %v", err)
	}
	out := tbl.waitOverlayOutcome(s.LSN, rec)
	tbl.releaseOverlayRec(rec)
	if out != nil && out.err != nil {
		t.Fatalf("raw OpRequeue outcome err = %v", out.err)
	}

	if got := tbl.FinalizePoolAllocatedBytes(); got != arenaFinalizeChunkSize {
		t.Fatalf("FinalizePoolAllocatedBytes = %d, want %d", got, arenaFinalizeChunkSize)
	}
	if got := tbl.ArenaAllocatedBytes(); got != 0 {
		t.Fatalf("user-data ArenaAllocatedBytes = %d, want 0", got)
	}
	stored, err := tbl.GetItem(ctx, fItem.ItemIDHash)
	if err != nil {
		t.Fatalf("GetItem F: %v", err)
	}
	if len(stored.Payload) != 0 || len(stored.ConstraintKeys) != 0 {
		t.Fatalf("F must stay payload-free after replay, got payload=%q ck=%q", stored.Payload, stored.ConstraintKeys)
	}

	// Checkpoint & Restore round-trip must remain valid.
	ckpt, wrote, err := tbl.SpillAndCheckpoint(ctx, log.LastLSN())
	if err != nil || !wrote {
		t.Fatalf("SpillAndCheckpoint: wrote=%v err=%v", wrote, err)
	}
	log2 := NewLocalLog()
	tbl2, err := NewTable(TableOptions{
		VShard:               1,
		Log:                  log2,
		Clock:                clk,
		FinalizePoolMaxBytes: 4 * arenaFinalizeChunkSize,
		PoisonOnFree:         true,
	})
	if err != nil {
		t.Fatalf("NewTable tbl2: %v", err)
	}
	log2.BindTable(tbl2)
	defer func() { _ = tbl2.Close() }()
	if err := tbl2.RestoreFromCheckpoint(ckpt); err != nil {
		t.Fatalf("RestoreFromCheckpoint: %v", err)
	}
	if tbl2.FinalizePoolAllocatedBytes() != arenaFinalizeChunkSize || tbl2.ArenaAllocatedBytes() != 0 {
		t.Fatalf("restored pool/arena bytes = %d / %d, want 64 / 0", tbl2.FinalizePoolAllocatedBytes(), tbl2.ArenaAllocatedBytes())
	}
	assertTrackerHealthy(t, tbl)
	assertTrackerHealthy(t, tbl2)
}

func TestFinalizePool_MutateAndCancelParityAcrossPoolCaps(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 7, 7, 0, 0, 0, 0, time.UTC))

	leaderLog := NewLocalLog()
	leader, err := NewTable(TableOptions{
		VShard:               1,
		Log:                  leaderLog,
		Clock:                clk,
		FinalizePoolMaxBytes: 128 << 10,
		PoisonOnFree:         true,
	})
	if err != nil {
		t.Fatalf("NewTable leader: %v", err)
	}
	leaderLog.BindTable(leader)
	defer func() { _ = leader.Close() }()

	followerLog := NewLocalLog()
	follower, err := NewTable(TableOptions{
		VShard:               1,
		Log:                  followerLog,
		Clock:                clk,
		FinalizePoolMaxBytes: arenaFinalizeChunkSize, // 1 slot (64 B)
		PoisonOnFree:         true,
	})
	if err != nil {
		t.Fatalf("NewTable follower: %v", err)
	}
	followerLog.BindTable(follower)
	defer func() { _ = follower.Close() }()

	var repLSN uint64
	replicate := func() {
		t.Helper()
		for _, r := range leaderLog.RecordsAfter(repLSN) {
			if err := follower.AddReplicated(r.LSN, r.Payload); err != nil {
				t.Fatalf("follower AddReplicated(%d): %v", r.LSN, err)
			}
			if err := follower.Commit(r.LSN); err != nil {
				t.Fatalf("follower Commit(%d): %v", r.LSN, err)
			}
			follower.SetPersistedCommitLSN(r.LSN)
			if err := follower.Apply(r.LSN); err != nil {
				t.Fatalf("follower Apply(%d): %v", r.LSN, err)
			}
			repLSN = r.LSN
		}
	}

	sc := makeFullScope(66, 1, 1, 6601)
	ptrStep := makeRunTestPtr(sc, 1)
	baseMS := clk.NowMS()
	gids := make([][16]byte, 3)
	for i := range gids {
		gids[i] = makeGroupIDWithTS(baseMS, uint64(i+1))
		confirmedFinalizeStart(t, leader, clk, ptrStep, gids[i], fmt.Sprintf("mc-s-%d", i))
	}
	if err := leader.BulkCancel(ctx, queue.BulkCancelReq{
		GroupScope: sc.L4,
		StartMS:    baseMS - 1,
		EndMS:      baseMS + 1,
	}); err != nil {
		t.Fatalf("BulkCancel: %v", err)
	}
	replicate()

	if leader.PendingFinalizeCount() != 0 || follower.PendingFinalizeCount() != 2 {
		t.Fatalf("pending counts: leader=%d follower=%d, want 0 / 2", leader.PendingFinalizeCount(), follower.PendingFinalizeCount())
	}

	// Pick two runs whose F is hot on Leader and staged in pendingFinalizes on Follower:
	//   - targetGID tests delete/cancel immunity + orphan pending reconcile.
	//   - mutateGID tests non-delete MutateItemByID (HasAtMS) parity across hot Leader and pending Follower.
	pendSnap := follower.pendingFinalizes.Snapshot()
	targetGID := pendSnap[0].GroupID
	targetKey := queue.FinalizeItemKey(targetGID)
	mutateGID := pendSnap[1].GroupID
	mutateKey := queue.FinalizeItemKey(mutateGID)

	// Table.MutateItemByID(Delete) must reject F with ErrNotFound.
	if err := leader.MutateItemByID(ctx, queue.MutateItemByIDReq{
		ItemIDHash: targetKey,
		Delete:     true,
	}); !errors.Is(err, queue.ErrNotFound) {
		t.Fatalf("MutateItemByID(F, Delete) = %v, want ErrNotFound", err)
	}

	// Stage raw OpMutateItemByID(Delete) and OpCancelItem(zero Pointer, zero GroupID, FinalizeItemKey)
	// directly into WAL to verify both Leader (hot F) and Follower (pending F) reject them identically.
	{
		mut := Mutation{
			Op:           OpMutateItemByID,
			ItemIDHash:   targetKey,
			NowMS:        baseMS,
			MutateDelete: true,
		}
		rec, err := leader.prepareOverlayRec([]Mutation{mut}, true)
		if err != nil {
			t.Fatalf("prepareOverlayRec raw mutate delete: %v", err)
		}
		s, err := leader.stagePreparedLocked(rec)
		if err != nil {
			t.Fatalf("stagePreparedLocked raw mutate delete: %v", err)
		}
		if err := leaderLog.Finish(ctx, s); err != nil {
			leader.releaseOverlayRec(rec)
			t.Fatalf("Finish raw mutate delete: %v", err)
		}
		out := leader.waitOverlayOutcome(s.LSN, rec)
		leader.releaseOverlayRec(rec)
		if out == nil || !errors.Is(out.err, queue.ErrNotFound) {
			t.Fatalf("raw OpMutateItemByID(Delete) outcome = %+v, want ErrNotFound", out)
		}
	}
	if err := leader.CancelItem(ctx, queue.CancelItemReq{
		ItemIDHash: targetKey,
	}); err != nil {
		t.Fatalf("CancelItem(zero ptr/gid, F key): %v", err)
	}
	replicate()

	// Neither Leader nor Follower may install an item tombstone or superseded entry for targetKey.
	if _, canceled := leader.tombstones.IsItemCanceled(targetKey); canceled {
		t.Fatal("leader must not install item tombstone for F")
	}
	if _, canceled := follower.tombstones.IsItemCanceled(targetKey); canceled {
		t.Fatal("follower must not install item tombstone for pending F")
	}
	lg, li, lp, lr, ls := leader.tombstones.Counts()
	fg, fi, fp, fr, fs := follower.tombstones.Counts()
	if lg != fg || li != fi || lp != fp || lr != fr || ls != fs {
		t.Fatalf("tombstone counts mismatch: leader=(%d,%d,%d,%d,%d) follower=(%d,%d,%d,%d,%d)",
			lg, li, lp, lr, ls, fg, fi, fp, fr, fs)
	}
	// Leader's hot F and Follower's pending F must both remain readable with original AtMS.
	itemL, err := leader.GetItem(ctx, targetKey)
	if err != nil {
		t.Fatalf("leader GetItem(F): %v", err)
	}
	if itemL.AtMS != baseMS {
		t.Fatalf("leader F.AtMS mutated to %d, want %d", itemL.AtMS, baseMS)
	}
	if leader.RunTrackerDigest() != follower.RunTrackerDigest() {
		t.Fatalf("RunTrackerDigest mismatch: leader=%x follower=%x", leader.RunTrackerDigest(), follower.RunTrackerDigest())
	}

	// Reconcile finalize scan on follower must count both materialized and pending F jobs,
	// and ReconcileKindRetrackFinalize must retrack an orphaned pending F with PendingFinalize=true.
	if _, err := follower.ReconcileRunTracker(ctx, ReconcileOptions{StripesPerPass: queue.StripeCount}); err != nil {
		t.Fatalf("follower ReconcileRunTracker: %v", err)
	}
	rStats := follower.RunTrackerStats()
	if rStats.QueuedFinalizeJobs != 3 {
		t.Fatalf("follower QueuedFinalizeJobs = %d, want 3 (1 hot + 2 pending)", rStats.QueuedFinalizeJobs)
	}
	if rStats.PendingFinalizeJobs != 2 {
		t.Fatalf("follower PendingFinalizeJobs = %d, want 2", rStats.PendingFinalizeJobs)
	}

	// Simulate an orphaned pending F (run missing from runTracker) and verify reconcile repairs it.
	follower.runs.mu.Lock()
	if rIdx, ok := follower.runs.runIdx[targetGID]; ok {
		follower.runs.freeRunLocked(rIdx)
	}
	follower.runs.mu.Unlock()
	recStats, err := follower.ReconcileRunTracker(ctx, ReconcileOptions{StripesPerPass: queue.StripeCount})
	if err != nil {
		t.Fatalf("follower ReconcileRunTracker orphan pending: %v", err)
	}
	if recStats.Staged[ReconcileKindRetrackFinalize] != 1 {
		t.Fatalf("expected 1 ReconcileKindRetrackFinalize staged for orphaned pending F, got %d",
			recStats.Staged[ReconcileKindRetrackFinalize])
	}

	// Non-delete MutateItemByID(HasAtMS) on mutateGID (hot on Leader, pending on Follower)
	// must apply identically on both replicas and allow subsequent Claim + Ack parity.
	mutatedAtMS := baseMS + 5_000
	if err := leader.MutateItemByID(ctx, queue.MutateItemByIDReq{
		ItemIDHash: mutateKey,
		HasAtMS:    true,
		NewAtMS:    mutatedAtMS,
	}); err != nil {
		t.Fatalf("leader MutateItemByID(F, HasAtMS): %v", err)
	}
	replicate()
	gotL, err := leader.GetItem(ctx, mutateKey)
	if err != nil || gotL.AtMS != mutatedAtMS {
		t.Fatalf("leader GetItem(mutated F) = (%+v, %v), want AtMS=%d", gotL, err, mutatedAtMS)
	}
	gotF, err := follower.GetItem(ctx, mutateKey)
	if err != nil || gotF.AtMS != mutatedAtMS {
		t.Fatalf("follower GetItem(mutated F) = (%+v, %v), want AtMS=%d", gotF, err, mutatedAtMS)
	}
	if leader.RunTrackerDigest() != follower.RunTrackerDigest() {
		t.Fatalf("RunTrackerDigest mismatch after MutateItemByID(F): leader=%x follower=%x",
			leader.RunTrackerDigest(), follower.RunTrackerDigest())
	}

	// Advance clock past mutatedAtMS and drain all 3 finalize jobs across Leader -> Follower.
	clk.Advance(10 * time.Second)
	finPtr := queue.FinalizePointer(sc)
	cl, err := leader.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:    finPtr,
		MaxItems:   10,
		LeaseTTLMS: 30_000,
		OwnerID:    [16]byte{4},
	})
	if err != nil || len(cl.Items) != 3 {
		t.Fatalf("ClaimBatch(finPtr) after MutateItemByID(F): len=%d err=%v, want 3", len(cl.Items), err)
	}
	replicate()
	for _, it := range cl.Items {
		if err := leader.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: it.ItemIDHash,
			LeaseToken: it.LeaseToken,
		}); err != nil {
			t.Fatalf("AckLease(%x): %v", it.GroupID, err)
		}
	}
	replicate()
	if leader.RunTrackerDigest() != follower.RunTrackerDigest() {
		t.Fatalf("RunTrackerDigest mismatch after draining mutated F: leader=%x follower=%x",
			leader.RunTrackerDigest(), follower.RunTrackerDigest())
	}
	if leader.Stats().BacklogSize != 0 || follower.Stats().BacklogSize != 0 {
		t.Fatalf("expected 0 backlog after drain: leader=%d follower=%d",
			leader.Stats().BacklogSize, follower.Stats().BacklogSize)
	}
	assertTrackerHealthy(t, leader)
	assertTrackerHealthy(t, follower)
}

func TestFinalizePool_RejectsSubChunkMaxBytes(t *testing.T) {
	clk := sim.NewSimClock(time.Date(2026, 7, 8, 0, 0, 0, 0, time.UTC))
	for _, bad := range []int64{1, 32, 63} {
		log := NewLocalLog()
		tbl, err := NewTable(TableOptions{
			VShard:               1,
			Log:                  log,
			Clock:                clk,
			FinalizePoolMaxBytes: bad,
		})
		if !errors.Is(err, queue.ErrInvalidArg) || tbl != nil {
			if tbl != nil {
				_ = tbl.Close()
			}
			t.Fatalf("NewTable(FinalizePoolMaxBytes=%d) = (%v, %v), want (nil, ErrInvalidArg)", bad, tbl, err)
		}
		a := NewArenaWithFinalizePool(4096, bad, false)
		if got := a.FinalizeMaxBytes(); got != arenaFinalizeChunkSize {
			_ = a.Close()
			t.Fatalf("NewArenaWithFinalizePool(%d).FinalizeMaxBytes() = %d, want clamped %d", bad, got, arenaFinalizeChunkSize)
		}
		_ = a.Close()
	}

	// 0 (default), -1 (unlimited), and 64 (1 slot) must all succeed.
	for _, tc := range []struct {
		in   int64
		want int64
	}{
		{0, DefaultFinalizePoolMaxBytes},
		{-1, 0},
		{arenaFinalizeChunkSize, arenaFinalizeChunkSize},
	} {
		log := NewLocalLog()
		tbl, err := NewTable(TableOptions{
			VShard:               1,
			Log:                  log,
			Clock:                clk,
			FinalizePoolMaxBytes: tc.in,
		})
		if err != nil {
			t.Fatalf("NewTable(FinalizePoolMaxBytes=%d): %v", tc.in, err)
		}
		if got := tbl.FinalizePoolMaxBytes(); got != tc.want {
			_ = tbl.Close()
			t.Fatalf("NewTable(FinalizePoolMaxBytes=%d).FinalizePoolMaxBytes() = %d, want %d", tc.in, got, tc.want)
		}
		_ = tbl.Close()
	}
}

func TestFinalizePool_ClaimWorkDrainsRestoredPendingUnderContinuousNormalWork(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 7, 9, 0, 0, 0, 0, time.UTC))

	// Build a checkpoint with 4 pending finalizes and empty FinalizePointer.hw.
	log1 := NewLocalLog()
	tbl1, err := NewTable(TableOptions{
		VShard:               1,
		Log:                  log1,
		Clock:                clk,
		FinalizePoolMaxBytes: arenaFinalizeChunkSize,
		PoisonOnFree:         true,
	})
	if err != nil {
		t.Fatalf("NewTable tbl1: %v", err)
	}
	log1.BindTable(tbl1)
	defer func() { _ = tbl1.Close() }()

	sc := makeFullScope(67, 1, 1, 6701)
	ptrStep := makeRunTestPtr(sc, 1)
	baseMS := clk.NowMS()
	const numFinRuns = 4
	finSeen := make(map[[16]byte]int, numFinRuns)
	for i := 0; i < numFinRuns; i++ {
		gid := makeGroupIDWithTS(baseMS, uint64(i+1))
		finSeen[gid] = 0
		confirmedFinalizeStart(t, tbl1, clk, ptrStep, gid, fmt.Sprintf("starve-s-%d", i))
	}
	if err := tbl1.CancelPointer(ctx, ptrStep); err != nil {
		t.Fatalf("CancelPointer: %v", err)
	}
	ckpt, wrote, err := tbl1.SpillAndCheckpoint(ctx, log1.LastLSN())
	if err != nil || !wrote {
		t.Fatalf("SpillAndCheckpoint: wrote=%v err=%v", wrote, err)
	}

	// Move the single hot F in the checkpoint snapshot into PendingFinalizes so
	// the restored table starts with empty FinalizePointer.hw and all 4 Fs pending.
	snap, err := decodeCheckpointPayload(ckpt.Payload)
	if err != nil {
		t.Fatalf("decodeCheckpointPayload: %v", err)
	}
	if len(snap.HeadItems) != 1 || len(snap.PendingFinalizes) != numFinRuns-1 {
		t.Fatalf("unexpected baseline checkpoint: head=%d pending=%d", len(snap.HeadItems), len(snap.PendingFinalizes))
	}
	hotF := snap.HeadItems[0]
	snap.HeadItems = nil
	snap.PendingFinalizes = append([]PendingFinalizeEntry{{
		GroupID:    hotF.GroupID,
		Scope:      hotF.Pointer.Scope,
		EnqueueLSN: hotF.EnqueueLSN,
		AtMS:       hotF.AtMS,
	}}, snap.PendingFinalizes...)
	ckpt.Payload = encodeCheckpointPayload(snap)

	// Restore onto tbl2 (1-slot pool, 64 B) wired to a ReadyHub with continuous normal work.
	hub := NewReadyHub(clk, 0, 0)
	defer hub.Close()
	log2 := NewLocalLog()
	tbl2, err := NewTable(TableOptions{
		VShard:               1,
		Log:                  log2,
		Clock:                clk,
		Observer:             hub,
		FinalizePoolMaxBytes: arenaFinalizeChunkSize, // 64 B = 1 slot
		PoisonOnFree:         true,
	})
	if err != nil {
		t.Fatalf("NewTable tbl2: %v", err)
	}
	log2.BindTable(tbl2)
	defer func() { _ = tbl2.Close() }()

	if err := tbl2.RestoreFromCheckpoint(ckpt); err != nil {
		t.Fatalf("RestoreFromCheckpoint: %v", err)
	}
	if tbl2.PendingFinalizeCount() != numFinRuns || tbl2.FinalizePoolAllocatedBytes() != 0 {
		t.Fatalf("after restore: pending=%d pool=%d, want %d / 0",
			tbl2.PendingFinalizeCount(), tbl2.FinalizePoolAllocatedBytes(), numFinRuns)
	}

	// Enqueue continuous normal work so ReadyHub always has due normal work and
	// SelectNext never misses.
	scNorm := makeFullScope(67, 1, 2, 6702)
	ptrNorm := makeRunTestPtr(scNorm, 1)
	normSeq := 0
	enqueueNorm := func() {
		t.Helper()
		normSeq++
		if _, err := tbl2.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrNorm,
			ItemID:  []byte(fmt.Sprintf("norm-%d", normSeq)),
			GroupID: makeGroupIDWithTS(baseMS, uint64(1000+normSeq)),
			AtMS:    baseMS,
			Payload: []byte("work"),
		}); err != nil {
			t.Fatalf("Enqueue norm-%d: %v", normSeq, err)
		}
	}
	enqueueNorm()
	enqueueNorm()

	deps := ClaimWorkDeps{
		Clock: clk,
		Hub:   hub,
		WithTable: func(fn func(*Table) error) error {
			return fn(tbl2)
		},
		HasMaterializablePendingFinalizes: tbl2.HasMaterializablePendingFinalizes,
	}

	finDrained := 0
	for iter := 0; iter < 64 && finDrained < numFinRuns; iter++ {
		resp, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
			MaxItems:   1,
			LeaseTTLMS: 30_000,
			OwnerID:    [16]byte{9},
			ClientID:   "w-cont",
		})
		if err != nil || len(resp.Items) == 0 {
			t.Fatalf("RunClaimWork iter=%d: items=%d err=%v", iter, len(resp.Items), err)
		}
		it := resp.Items[0]
		if err := tbl2.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: it.ItemIDHash,
			LeaseToken: it.LeaseToken,
			ClientID:   "w-cont",
		}); err != nil {
			t.Fatalf("AckLease: %v", err)
		}
		if it.Flags&queue.ItemFlagFinalize != 0 {
			finSeen[it.GroupID]++
			finDrained++
		} else {
			// Immediately replenish normal work so ReadyHub never goes empty.
			enqueueNorm()
		}
	}

	if finDrained != numFinRuns {
		t.Fatalf("pending finalizes starved under continuous normal work: drained=%d/%d pending=%d pool=%d",
			finDrained, numFinRuns, tbl2.PendingFinalizeCount(), tbl2.FinalizePoolAllocatedBytes())
	}
	for gid, cnt := range finSeen {
		if cnt != 1 {
			t.Fatalf("run %x finalized %d times, want 1", gid, cnt)
		}
	}
	if tbl2.PendingFinalizeCount() != 0 || tbl2.FinalizePoolAllocatedBytes() != 0 {
		t.Fatalf("expected empty finalize pool: pending=%d pool=%d",
			tbl2.PendingFinalizeCount(), tbl2.FinalizePoolAllocatedBytes())
	}
	assertTrackerHealthy(t, tbl2)
}

func TestFinalizePool_ClaimWorkParksAndWakesOnAckFinalize(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 7, 10, 0, 0, 0, 0, time.UTC))
	hub := NewReadyHub(clk, 0, 0)
	defer hub.Close()

	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:               1,
		Log:                  log,
		Clock:                clk,
		Observer:             hub,
		FinalizePoolMaxBytes: arenaFinalizeChunkSize, // 1 slot
		PoisonOnFree:         true,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	log.BindTable(tbl)
	defer func() { _ = tbl.Close() }()

	sc := makeFullScope(68, 1, 1, 6801)
	ptrStep := makeRunTestPtr(sc, 1)
	ptrFin := queue.FinalizePointer(sc)
	baseMS := clk.NowMS()

	r1 := makeGroupIDWithTS(baseMS, 1)
	r2 := makeGroupIDWithTS(baseMS, 2)
	confirmedFinalizeStart(t, tbl, clk, ptrStep, r1, "wake-s1")
	confirmedFinalizeStart(t, tbl, clk, ptrStep, r2, "wake-s2")
	if err := tbl.CancelPointer(ctx, ptrStep); err != nil {
		t.Fatalf("CancelPointer: %v", err)
	}
	if tbl.PendingFinalizeCount() != 1 || tbl.FinalizePoolAllocatedBytes() != arenaFinalizeChunkSize {
		t.Fatalf("after cancel: pending=%d pool=%d, want 1 / 64", tbl.PendingFinalizeCount(), tbl.FinalizePoolAllocatedBytes())
	}

	// Lease the single hot F so FinalizePointer.hw is empty while 1 pending F is queued.
	cl1, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:    ptrFin,
		MaxItems:   1,
		LeaseTTLMS: 30_000,
		ClientID:   "w1",
	})
	if err != nil || len(cl1.Items) != 1 {
		t.Fatalf("ClaimBatch F1: items=%d err=%v", len(cl1.Items), err)
	}
	f1 := cl1.Items[0]

	deps := ClaimWorkDeps{
		Clock: clk,
		Hub:   hub,
		WithTable: func(fn func(*Table) error) error {
			return fn(tbl)
		},
		HasMaterializablePendingFinalizes: tbl.HasMaterializablePendingFinalizes,
	}

	type claimResult struct {
		resp queue.ClaimWorkResp
		err  error
	}
	resCh := make(chan claimResult, 1)
	go func() {
		resp, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
			MaxItems:   1,
			LeaseTTLMS: 30_000,
			MaxWait:    5 * time.Second,
			OwnerID:    [16]byte{11},
			ClientID:   "w2",
		})
		resCh <- claimResult{resp: resp, err: err}
	}()

	// Wait until worker 2 is parked in ReadyHub.
	deadline := time.Now().Add(2 * time.Second)
	for hub.WaiterCount() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for RunClaimWork to park")
		}
		time.Sleep(1 * time.Millisecond)
	}

	// Ack F1 -> frees the single finalize slot, materializes F2, and wakes worker 2
	// immediately without advancing SimClock!
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: f1.ItemIDHash,
		LeaseToken: f1.LeaseToken,
		ClientID:   "w1",
	}); err != nil {
		t.Fatalf("AckLease F1: %v", err)
	}

	select {
	case r := <-resCh:
		if r.err != nil {
			t.Fatalf("parked RunClaimWork returned error: %v", r.err)
		}
		if len(r.resp.Items) != 1 || r.resp.Items[0].Flags&queue.ItemFlagFinalize == 0 {
			t.Fatalf("parked RunClaimWork expected F2, got %+v", r.resp.Items)
		}
		if r.resp.Items[0].GroupID == f1.GroupID {
			t.Fatalf("parked RunClaimWork got duplicate F1 %x", f1.GroupID)
		}
		if err := tbl.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: r.resp.Items[0].ItemIDHash,
			LeaseToken: r.resp.Items[0].LeaseToken,
			ClientID:   "w2",
		}); err != nil {
			t.Fatalf("AckLease F2: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("parked RunClaimWork did not wake immediately on AckLease(F1)")
	}

	if tbl.PendingFinalizeCount() != 0 || tbl.FinalizePoolAllocatedBytes() != 0 || len(tbl.RunTrackerSnapshot()) != 0 {
		t.Fatalf("expected clean quiescence: pending=%d pool=%d runs=%d",
			tbl.PendingFinalizeCount(), tbl.FinalizePoolAllocatedBytes(), len(tbl.RunTrackerSnapshot()))
	}
	assertTrackerHealthy(t, tbl)
}

func TestFinalizePool_BoundedReadyHubMaxEntriesOne(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 7, 11, 0, 0, 0, 0, time.UTC))
	hub := NewReadyHubWithOptions(ReadyHubOptions{
		Clock:      clk,
		MaxEntries: 1,
	})
	defer hub.Close()

	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:               1,
		Log:                  log,
		Clock:                clk,
		Observer:             hub,
		FinalizePoolMaxBytes: arenaFinalizeChunkSize, // 1 slot
		PoisonOnFree:         true,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	log.BindTable(tbl)
	defer func() { _ = tbl.Close() }()

	baseMS := clk.NowMS()
	scFin := makeFullScope(69, 1, 1, 6901)
	ptrFinSrc := makeRunTestPtr(scFin, 1)

	const (
		numFinRuns  = 5
		numNormPtrs = 5
	)
	wantFin := make(map[[16]byte]int, numFinRuns)
	for i := 0; i < numFinRuns; i++ {
		gid := makeGroupIDWithTS(baseMS, uint64(i+1))
		wantFin[gid] = 0
		confirmedFinalizeStart(t, tbl, clk, ptrFinSrc, gid, fmt.Sprintf("bh-fin-%d", i))
	}
	if err := tbl.CancelPointer(ctx, ptrFinSrc); err != nil {
		t.Fatalf("CancelPointer: %v", err)
	}

	// Competing normal pointers across distinct scopes to force ReadyHub(MaxEntries=1) overflow.
	wantNorm := make(map[string]int, numNormPtrs)
	for i := 0; i < numNormPtrs; i++ {
		scN := makeFullScope(69, 1, uint64(i+2), uint64(6910+i))
		ptrN := makeRunTestPtr(scN, 1)
		id := fmt.Sprintf("bh-norm-%d", i)
		wantNorm[id] = 0
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrN,
			ItemID:  []byte(id),
			GroupID: makeGroupIDWithTS(baseMS, uint64(100+i)),
			AtMS:    baseMS,
			Payload: []byte("n"),
		}); err != nil {
			t.Fatalf("Enqueue %s: %v", id, err)
		}
	}

	totalExpected := numFinRuns + numNormPtrs
	deps := ClaimWorkDeps{
		Clock: clk,
		Hub:   hub,
		WithTable: func(fn func(*Table) error) error {
			return fn(tbl)
		},
		HasMaterializablePendingFinalizes: tbl.HasMaterializablePendingFinalizes,
	}
	drained := 0
	for drained < totalExpected {
		if hub.Len() > 1 {
			t.Fatalf("ReadyHub exceeded MaxEntries=1: len=%d", hub.Len())
		}
		resp, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
			MaxItems:   1,
			LeaseTTLMS: 30_000,
			OwnerID:    [16]byte{12},
			ClientID:   "w-bh",
		})
		if err != nil {
			t.Fatalf("RunClaimWork at drained=%d: %v", drained, err)
		}
		if len(resp.Items) == 0 {
			t.Fatalf("RunClaimWork stalled at drained=%d/%d (pending=%d pool=%d)",
				drained, totalExpected, tbl.PendingFinalizeCount(), tbl.FinalizePoolAllocatedBytes())
		}
		it := resp.Items[0]
		if err := tbl.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: it.ItemIDHash,
			LeaseToken: it.LeaseToken,
			ClientID:   "w-bh",
		}); err != nil {
			t.Fatalf("AckLease %x: %v", it.ItemIDHash, err)
		}
		if it.Flags&queue.ItemFlagFinalize != 0 {
			wantFin[it.GroupID]++
		} else {
			wantNorm[string(it.ItemID)]++
		}
		drained++
	}

	for gid, cnt := range wantFin {
		if cnt != 1 {
			t.Fatalf("finalize run %x drained %d times, want 1", gid, cnt)
		}
	}
	for id, cnt := range wantNorm {
		if cnt != 1 {
			t.Fatalf("normal item %s drained %d times, want 1", id, cnt)
		}
	}
	if tbl.PendingFinalizeCount() != 0 || tbl.FinalizePoolAllocatedBytes() != 0 || len(tbl.RunTrackerSnapshot()) != 0 {
		t.Fatalf("expected clean quiescence: pending=%d pool=%d runs=%d",
			tbl.PendingFinalizeCount(), tbl.FinalizePoolAllocatedBytes(), len(tbl.RunTrackerSnapshot()))
	}
	assertTrackerHealthy(t, tbl)
}

func TestFinalizePool_RequeuedL0NearAndFarFutureAcrossCheckpoint(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 7, 12, 0, 0, 0, 0, time.UTC))
	log1 := NewLocalLog()
	tbl1, err := NewTable(TableOptions{
		VShard:               1,
		Log:                  log1,
		Clock:                clk,
		FinalizePoolMaxBytes: 4 * arenaFinalizeChunkSize, // 4 materialized slots
		PoisonOnFree:         true,
	})
	if err != nil {
		t.Fatalf("NewTable tbl1: %v", err)
	}
	log1.BindTable(tbl1)
	defer func() { _ = tbl1.Close() }()

	sc := makeFullScope(70, 1, 1, 7001)
	ptrStep := makeRunTestPtr(sc, 1)
	ptrFin := queue.FinalizePointer(sc)
	baseMS := clk.NowMS()

	const totalRuns = 6
	wantGIDs := make(map[[16]byte]int, totalRuns)
	for i := 0; i < totalRuns; i++ {
		gid := makeGroupIDWithTS(baseMS, uint64(i+1))
		wantGIDs[gid] = 0
		confirmedFinalizeStart(t, tbl1, clk, ptrStep, gid, fmt.Sprintf("l0-s-%d", i))
	}
	if err := tbl1.CancelPointer(ctx, ptrStep); err != nil {
		t.Fatalf("CancelPointer: %v", err)
	}
	// 4 materialized in hw, 2 pending in pendingFinalizes.
	if tbl1.FinalizePoolAllocatedBytes() != 4*arenaFinalizeChunkSize || tbl1.PendingFinalizeCount() != 2 {
		t.Fatalf("after cancel: pool=%d pending=%d, want 256 / 2", tbl1.FinalizePoolAllocatedBytes(), tbl1.PendingFinalizeCount())
	}

	// Claim 3 of the 4 hot Fs:
	//  - items[0] -> stays inProg
	//  - items[1] -> Requeue into L0 near-future (> L0ImmediateHorizonMS, <= L0MaxHorizonMS)
	//  - items[2] -> Requeue into L0 far-future (> L0MaxHorizonMS)
	//  - 4th materialized F remains in hw
	//  - 2 remaining Fs remain in pendingFinalizes
	cl3, err := tbl1.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:    ptrFin,
		MaxItems:   3,
		LeaseTTLMS: 300_000,
		ClientID:   "w-l0",
	})
	if err != nil || len(cl3.Items) != 3 {
		t.Fatalf("ClaimBatch 3 Fs: len=%d err=%v", len(cl3.Items), err)
	}
	inProgF := cl3.Items[0]
	nearAtMS := baseMS + L0ImmediateHorizonMS + 5_000
	farAtMS := baseMS + L0MaxHorizonMS + 60_000

	if err := tbl1.Requeue(ctx, queue.RequeueReq{
		ItemIDHash: cl3.Items[1].ItemIDHash,
		LeaseToken: cl3.Items[1].LeaseToken,
		NewAtMS:    nearAtMS,
		ClientID:   "w-l0",
	}); err != nil {
		t.Fatalf("Requeue near L0 F: %v", err)
	}
	if err := tbl1.Requeue(ctx, queue.RequeueReq{
		ItemIDHash: cl3.Items[2].ItemIDHash,
		LeaseToken: cl3.Items[2].LeaseToken,
		NewAtMS:    farAtMS,
		ClientID:   "w-l0",
	}); err != nil {
		t.Fatalf("Requeue far L0 F: %v", err)
	}

	// Confirm all 5 physical locations simultaneously before checkpoint!
	st1 := tbl1.Stats()
	if st1.HotItemCount != 1 || st1.L0ItemCount != 2 || st1.InProgCount != 1 || tbl1.PendingFinalizeCount() != 2 {
		t.Fatalf("unexpected pre-checkpoint layout: hot=%d l0=%d inProg=%d pending=%d, want 1/2/1/2",
			st1.HotItemCount, st1.L0ItemCount, st1.InProgCount, tbl1.PendingFinalizeCount())
	}
	assertTrackerHealthy(t, tbl1)

	ckpt, wrote, err := tbl1.SpillAndCheckpoint(ctx, log1.LastLSN())
	if err != nil || !wrote {
		t.Fatalf("SpillAndCheckpoint: wrote=%v err=%v", wrote, err)
	}

	log2 := NewLocalLog()
	tbl2, err := NewTable(TableOptions{
		VShard:               1,
		Log:                  log2,
		Clock:                clk,
		FinalizePoolMaxBytes: 4 * arenaFinalizeChunkSize,
		PoisonOnFree:         true,
	})
	if err != nil {
		t.Fatalf("NewTable tbl2: %v", err)
	}
	log2.BindTable(tbl2)
	defer func() { _ = tbl2.Close() }()

	if err := tbl2.RestoreFromCheckpoint(ckpt); err != nil {
		t.Fatalf("RestoreFromCheckpoint: %v", err)
	}
	st2 := tbl2.Stats()
	if st2.HotItemCount != 1 || st2.L0ItemCount != 2 || st2.InProgCount != 1 || tbl2.PendingFinalizeCount() != 2 {
		t.Fatalf("unexpected restored layout: hot=%d l0=%d inProg=%d pending=%d, want 1/2/1/2",
			st2.HotItemCount, st2.L0ItemCount, st2.InProgCount, tbl2.PendingFinalizeCount())
	}
	if tbl2.RunTrackerDigest() != tbl1.RunTrackerDigest() {
		t.Fatal("restored RunTrackerDigest mismatch")
	}
	assertTrackerHealthy(t, tbl2)

	// Ack restored inProg F.
	if err := tbl2.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: inProgF.ItemIDHash,
		LeaseToken: inProgF.LeaseToken,
		ClientID:   "w-l0",
	}); err != nil {
		t.Fatalf("Ack restored inProg F: %v", err)
	}
	wantGIDs[inProgF.GroupID]++

	drainDue := func() {
		t.Helper()
		for {
			cl, err := tbl2.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:    ptrFin,
				MaxItems:   4,
				LeaseTTLMS: 30_000,
				ClientID:   "w-drain",
			})
			if err != nil {
				t.Fatalf("ClaimBatch: %v", err)
			}
			if len(cl.Items) == 0 {
				return
			}
			for _, it := range cl.Items {
				wantGIDs[it.GroupID]++
				if err := tbl2.AckLease(ctx, queue.AckLeaseReq{
					ItemIDHash: it.ItemIDHash,
					LeaseToken: it.LeaseToken,
					ClientID:   "w-drain",
				}); err != nil {
					t.Fatalf("AckLease %x: %v", it.GroupID, err)
				}
			}
		}
	}

	// Drain hw + pending Fs now, then promote & drain near L0, then far L0.
	drainDue()
	clk.Advance(time.Duration(nearAtMS-clk.NowMS()+1000) * time.Millisecond)
	if _, err := tbl2.PromoteDue(ctx, clk.NowMS()); err != nil {
		t.Fatalf("PromoteDue near: %v", err)
	}
	drainDue()
	assertTrackerHealthy(t, tbl2)

	clk.Advance(time.Duration(farAtMS-clk.NowMS()+1000) * time.Millisecond)
	if _, err := tbl2.PromoteDue(ctx, clk.NowMS()); err != nil {
		t.Fatalf("PromoteDue far: %v", err)
	}
	drainDue()

	for gid, cnt := range wantGIDs {
		if cnt != 1 {
			t.Fatalf("run %x finalized %d times, want 1", gid, cnt)
		}
	}
	if tbl2.PendingFinalizeCount() != 0 || tbl2.FinalizePoolAllocatedBytes() != 0 || len(tbl2.RunTrackerSnapshot()) != 0 {
		t.Fatalf("expected clean quiescence: pending=%d pool=%d runs=%d",
			tbl2.PendingFinalizeCount(), tbl2.FinalizePoolAllocatedBytes(), len(tbl2.RunTrackerSnapshot()))
	}
	assertTrackerHealthy(t, tbl2)
}

func TestFinalizePool_CommitLeaseFinalizeMaterializesPending(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 7, 13, 0, 0, 0, 0, time.UTC))
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:               1,
		Log:                  log,
		Clock:                clk,
		FinalizePoolMaxBytes: arenaFinalizeChunkSize, // 1 slot
		PoisonOnFree:         true,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	log.BindTable(tbl)
	defer func() { _ = tbl.Close() }()

	sc := makeFullScope(71, 1, 1, 7101)
	ptrStep := makeRunTestPtr(sc, 1)
	ptrNext := makeRunTestPtr(sc, 2)
	ptrFin := queue.FinalizePointer(sc)
	baseMS := clk.NowMS()

	r1 := makeGroupIDWithTS(baseMS, 1)
	r2 := makeGroupIDWithTS(baseMS, 2)
	r3 := makeGroupIDWithTS(baseMS, 3)

	confirmedFinalizeStart(t, tbl, clk, ptrStep, r1, "cl-s1")
	confirmedFinalizeStart(t, tbl, clk, ptrStep, r2, "cl-s2")
	if err := tbl.CancelPointer(ctx, ptrStep); err != nil {
		t.Fatalf("CancelPointer: %v", err)
	}
	if tbl.PendingFinalizeCount() != 1 || tbl.FinalizePoolAllocatedBytes() != arenaFinalizeChunkSize {
		t.Fatalf("after cancel: pending=%d pool=%d, want 1 / 64", tbl.PendingFinalizeCount(), tbl.FinalizePoolAllocatedBytes())
	}

	cl1, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:    ptrFin,
		MaxItems:   1,
		LeaseTTLMS: 30_000,
		ClientID:   "w-f",
	})
	if err != nil || len(cl1.Items) != 1 {
		t.Fatalf("ClaimBatch F1: items=%d err=%v", len(cl1.Items), err)
	}
	f1 := cl1.Items[0]

	// CommitLease(F1, [S1]) frees F1's slot and must immediately materialize the pending F2.
	nextResps, err := tbl.CommitLease(ctx, queue.CommitLeaseReq{
		Ack: queue.AckLeaseReq{
			ItemIDHash: f1.ItemIDHash,
			LeaseToken: f1.LeaseToken,
			ClientID:   "w-f",
		},
		Next: []queue.EnqueueReq{{
			Pointer: ptrNext,
			ItemID:  []byte("succ-after-f1"),
			GroupID: r3,
			AtMS:    baseMS,
			Payload: []byte("next"),
		}},
	})
	if err != nil || len(nextResps) != 1 {
		t.Fatalf("CommitLease(F1, [S1]): resps=%d err=%v", len(nextResps), err)
	}
	if tbl.PendingFinalizeCount() != 0 {
		t.Fatalf("PendingFinalizeCount after CommitLease(F1, [S1]) = %d, want 0", tbl.PendingFinalizeCount())
	}
	if tbl.FinalizePoolAllocatedBytes() != arenaFinalizeChunkSize {
		t.Fatalf("FinalizePoolAllocatedBytes after materialization = %d, want %d", tbl.FinalizePoolAllocatedBytes(), arenaFinalizeChunkSize)
	}
	assertTrackerHealthy(t, tbl)

	// Claim and ack materialized F2.
	cl2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:    ptrFin,
		MaxItems:   1,
		LeaseTTLMS: 30_000,
		ClientID:   "w-f",
	})
	if err != nil || len(cl2.Items) != 1 || cl2.Items[0].GroupID == f1.GroupID {
		t.Fatalf("ClaimBatch F2: items=%+v err=%v", cl2.Items, err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: cl2.Items[0].ItemIDHash,
		LeaseToken: cl2.Items[0].LeaseToken,
		ClientID:   "w-f",
	}); err != nil {
		t.Fatalf("AckLease F2: %v", err)
	}
	if tbl.PendingFinalizeCount() != 0 || tbl.FinalizePoolAllocatedBytes() != 0 || len(tbl.RunTrackerSnapshot()) != 0 {
		t.Fatalf("expected clean quiescence: pending=%d pool=%d runs=%d",
			tbl.PendingFinalizeCount(), tbl.FinalizePoolAllocatedBytes(), len(tbl.RunTrackerSnapshot()))
	}
	assertTrackerHealthy(t, tbl)
}

func TestFinalizePool_RejectsCorruptCheckpoints(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 7, 14, 0, 0, 0, 0, time.UTC))
	log1 := NewLocalLog()
	tbl1, err := NewTable(TableOptions{
		VShard:               1,
		Log:                  log1,
		Clock:                clk,
		FinalizePoolMaxBytes: 2 * arenaFinalizeChunkSize, // 2 materialized slots
		PoisonOnFree:         true,
	})
	if err != nil {
		t.Fatalf("NewTable tbl1: %v", err)
	}
	log1.BindTable(tbl1)
	defer func() { _ = tbl1.Close() }()

	sc := makeFullScope(72, 1, 1, 7201)
	ptrStep := makeRunTestPtr(sc, 1)
	ptrFin := queue.FinalizePointer(sc)
	baseMS := clk.NowMS()

	for i := 0; i < 3; i++ {
		confirmedFinalizeStart(t, tbl1, clk, ptrStep, makeGroupIDWithTS(baseMS, uint64(i+1)), fmt.Sprintf("corrupt-s-%d", i))
	}
	if err := tbl1.CancelPointer(ctx, ptrStep); err != nil {
		t.Fatalf("CancelPointer: %v", err)
	}
	// Claim 1 of the 2 materialized Fs -> checkpoint has 1 HeadItem F, 1 InProgItem F, 1 PendingFinalize.
	if cl, err := tbl1.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrFin, MaxItems: 1, LeaseTTLMS: 30_000, ClientID: "w-c"}); err != nil || len(cl.Items) != 1 {
		t.Fatalf("ClaimBatch: items=%d err=%v", len(cl.Items), err)
	}
	// Also keep 1 non-finalizing armed run in the checkpoint so we can test non-Finalizing pending entry.
	nonFinGID := makeGroupIDWithTS(baseMS, 99)
	ptrArmed := makeRunTestPtr(sc, 2)
	confirmedFinalizeStart(t, tbl1, clk, ptrArmed, nonFinGID, "corrupt-armed")

	baseCkpt, wrote, err := tbl1.SpillAndCheckpoint(ctx, log1.LastLSN())
	if err != nil || !wrote {
		t.Fatalf("SpillAndCheckpoint: wrote=%v err=%v", wrote, err)
	}

	restoreMutated := func(t *testing.T, mutate func(*ckptSnapshot)) error {
		t.Helper()
		snap, err := decodeCheckpointPayload(baseCkpt.Payload)
		if err != nil {
			t.Fatalf("decodeCheckpointPayload: %v", err)
		}
		mutate(snap)
		badCkpt := baseCkpt
		badCkpt.Payload = encodeCheckpointPayload(snap)

		log2 := NewLocalLog()
		tbl2, err := NewTable(TableOptions{
			VShard:               1,
			Log:                  log2,
			Clock:                clk,
			FinalizePoolMaxBytes: 2 * arenaFinalizeChunkSize,
			PoisonOnFree:         true,
		})
		if err != nil {
			t.Fatalf("NewTable tbl2: %v", err)
		}
		defer func() { _ = tbl2.Close() }()
		return tbl2.RestoreFromCheckpoint(badCkpt)
	}

	cases := []struct {
		name   string
		mutate func(*ckptSnapshot)
	}{
		{
			name: "duplicate_groupID_in_pending_finalizes",
			mutate: func(s *ckptSnapshot) {
				s.PendingFinalizes = append(s.PendingFinalizes, s.PendingFinalizes[0])
			},
		},
		{
			name: "groupID_in_both_materialized_and_pending",
			mutate: func(s *ckptSnapshot) {
				hotF := s.HeadItems[0]
				s.PendingFinalizes = append(s.PendingFinalizes, PendingFinalizeEntry{
					GroupID:    hotF.GroupID,
					Scope:      hotF.Pointer.Scope,
					EnqueueLSN: hotF.EnqueueLSN,
					AtMS:       hotF.AtMS,
				})
			},
		},
		{
			name: "duplicate_materialized_across_head_and_l0",
			mutate: func(s *ckptSnapshot) {
				dup := s.HeadItems[0]
				dup.AtMS += L0ImmediateHorizonMS + 10_000
				s.L0Items = append(s.L0Items, dup)
			},
		},
		{
			name: "duplicate_materialized_across_head_and_inprog",
			mutate: func(s *ckptSnapshot) {
				ipF := s.InProgItems[0]
				if ipF.Flags&queue.ItemFlagFinalize == 0 {
					ipF = s.InProgItems[1]
				}
				s.HeadItems = append(s.HeadItems, ckptHotItem{
					Pointer:    ipF.Pointer,
					AtMS:       ipF.AtMS,
					ItemIDHash: ipF.ItemIDHash,
					GroupID:    ipF.GroupID,
					EnqueueLSN: ipF.EnqueueLSN,
					LastMutLSN: ipF.LastMutLSN,
					Flags:      queue.ItemFlagFinalize,
					ItemID:     append([]byte(nil), ipF.ItemID...),
				})
			},
		},
		{
			name: "non_finalizing_pending_entry",
			mutate: func(s *ckptSnapshot) {
				s.PendingFinalizes = append(s.PendingFinalizes, PendingFinalizeEntry{
					GroupID:    nonFinGID,
					Scope:      sc,
					EnqueueLSN: 1,
					AtMS:       baseMS,
				})
			},
		},
		{
			name: "mismatched_pending_scope",
			mutate: func(s *ckptSnapshot) {
				s.PendingFinalizes[0].Scope = makeFullScope(72, 1, 99, 9999)
			},
		},
		{
			name: "finalize_item_with_non_empty_payload",
			mutate: func(s *ckptSnapshot) {
				s.HeadItems[0].Payload = []byte("x")
			},
		},
		{
			name: "finalize_item_with_non_empty_constraint_keys",
			mutate: func(s *ckptSnapshot) {
				s.HeadItems[0].ConstraintKeys = []byte("k")
			},
		},
		{
			name: "finalize_item_on_non_finalize_pointer",
			mutate: func(s *ckptSnapshot) {
				s.HeadItems[0].Pointer = ptrStep
			},
		},
		{
			name: "finalize_item_with_wrong_item_id",
			mutate: func(s *ckptSnapshot) {
				s.HeadItems[0].ItemID = []byte("wrong-finalize-id")
			},
		},
		{
			name: "non_finalize_item_on_finalize_pointer",
			mutate: func(s *ckptSnapshot) {
				id := []byte("normal-on-fin-ptr")
				s.HeadItems = append(s.HeadItems, ckptHotItem{
					Pointer:    ptrFin,
					AtMS:       baseMS,
					ItemIDHash: queue.HashItemID(id),
					GroupID:    makeGroupIDWithTS(baseMS, 501),
					EnqueueLSN: 1,
					LastMutLSN: 1,
					Flags:      0,
					ItemID:     id,
				})
			},
		},
		{
			name: "non_finalize_item_with_finalize_item_id",
			mutate: func(s *ckptSnapshot) {
				gid := makeGroupIDWithTS(baseMS, 502)
				id := queue.FinalizeItemID(gid)
				s.HeadItems = append(s.HeadItems, ckptHotItem{
					Pointer:    ptrStep,
					AtMS:       baseMS,
					ItemIDHash: queue.HashItemID([]byte("other-key")),
					GroupID:    gid,
					EnqueueLSN: 1,
					LastMutLSN: 1,
					Flags:      0,
					ItemID:     id,
				})
			},
		},
		{
			name: "non_finalize_item_with_finalize_item_key",
			mutate: func(s *ckptSnapshot) {
				gid := makeGroupIDWithTS(baseMS, 503)
				s.HeadItems = append(s.HeadItems, ckptHotItem{
					Pointer:    ptrStep,
					AtMS:       baseMS,
					ItemIDHash: queue.FinalizeItemKey(gid),
					GroupID:    gid,
					EnqueueLSN: 1,
					LastMutLSN: 1,
					Flags:      0,
					ItemID:     []byte("normal-id-spoofed-hash"),
				})
			},
		},
		{
			name: "conflicting_nonzero_l1_pending_scope",
			mutate: func(s *ckptSnapshot) {
				bad := s.PendingFinalizes[0].Scope
				bad.L1[0] ^= 0xFF
				s.PendingFinalizes[0].Scope = bad
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := restoreMutated(t, tc.mutate)
			if !errors.Is(err, errBadCheckpoint) {
				t.Fatalf("RestoreFromCheckpoint(%s) = %v, want errBadCheckpoint", tc.name, err)
			}
		})
	}
}

func TestFinalizePool_RestoreRespectsCapAndPrioritizesActiveLeases(t *testing.T) {
	ctx := context.Background()

	t.Run("three_unleased_hot_into_one_slot_pool", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 7, 15, 0, 0, 0, 0, time.UTC))
		log1 := NewLocalLog()
		tbl1, err := NewTable(TableOptions{
			VShard:               1,
			Log:                  log1,
			Clock:                clk,
			FinalizePoolMaxBytes: DefaultFinalizePoolMaxBytes,
			PoisonOnFree:         true,
		})
		if err != nil {
			t.Fatalf("NewTable tbl1: %v", err)
		}
		log1.BindTable(tbl1)
		defer func() { _ = tbl1.Close() }()

		sc := makeFullScope(73, 1, 1, 7301)
		ptrStep := makeRunTestPtr(sc, 1)
		ptrFin := queue.FinalizePointer(sc)
		baseMS := clk.NowMS()

		for i := 0; i < 3; i++ {
			confirmedFinalizeStart(t, tbl1, clk, ptrStep, makeGroupIDWithTS(baseMS, uint64(i+1)), fmt.Sprintf("cap-unleased-%d", i))
		}
		if err := tbl1.CancelPointer(ctx, ptrStep); err != nil {
			t.Fatalf("CancelPointer: %v", err)
		}
		if tbl1.Stats().HotItemCount != 3 || tbl1.PendingFinalizeCount() != 0 {
			t.Fatalf("src stats=%+v pending=%d, want hot=3 pending=0", tbl1.Stats(), tbl1.PendingFinalizeCount())
		}

		ckpt, wrote, err := tbl1.SpillAndCheckpoint(ctx, log1.LastLSN())
		if err != nil || !wrote {
			t.Fatalf("SpillAndCheckpoint: wrote=%v err=%v", wrote, err)
		}

		log2 := NewLocalLog()
		tbl2, err := NewTable(TableOptions{
			VShard:               1,
			Log:                  log2,
			Clock:                clk,
			FinalizePoolMaxBytes: arenaFinalizeChunkSize, // 1 slot = 64 B
			PoisonOnFree:         true,
		})
		if err != nil {
			t.Fatalf("NewTable tbl2: %v", err)
		}
		log2.BindTable(tbl2)
		defer func() { _ = tbl2.Close() }()

		if err := tbl2.RestoreFromCheckpoint(ckpt); err != nil {
			t.Fatalf("RestoreFromCheckpoint: %v", err)
		}

		if got := tbl2.FinalizePoolAllocatedBytes(); got != arenaFinalizeChunkSize {
			t.Fatalf("FinalizePoolAllocatedBytes = %d, want %d", got, arenaFinalizeChunkSize)
		}
		st := tbl2.Stats()
		if st.HotItemCount != 1 || st.PendingFinalizeCount != 2 || st.BacklogSize != 3 {
			t.Fatalf("restored stats = %+v, want hot=1 pending=2 backlog=3", st)
		}
		if err := tbl2.VerifyRunTrackerInvariants(); err != nil {
			t.Fatalf("VerifyRunTrackerInvariants after restore: %v", err)
		}

		drained := 0
		for drained < 3 {
			cl, err := tbl2.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:    ptrFin,
				MaxItems:   1,
				LeaseTTLMS: 30_000,
				ClientID:   "w-drain",
			})
			if err != nil || len(cl.Items) != 1 {
				t.Fatalf("ClaimBatch drained=%d: items=%d err=%v", drained, len(cl.Items), err)
			}
			if err := tbl2.AckLease(ctx, queue.AckLeaseReq{
				ItemIDHash: cl.Items[0].ItemIDHash,
				LeaseToken: cl.Items[0].LeaseToken,
				ClientID:   "w-drain",
			}); err != nil {
				t.Fatalf("AckLease drained=%d: %v", drained, err)
			}
			drained++
		}
		if tbl2.FinalizePoolAllocatedBytes() != 0 || tbl2.PendingFinalizeCount() != 0 || tbl2.Stats().BacklogSize != 0 {
			t.Fatalf("expected empty after drain: pool=%d pending=%d stats=%+v",
				tbl2.FinalizePoolAllocatedBytes(), tbl2.PendingFinalizeCount(), tbl2.Stats())
		}
		assertTrackerHealthy(t, tbl2)
	})

	t.Run("inprog_lease_prioritized_over_unleased_hot_into_one_slot_pool", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 7, 15, 1, 0, 0, 0, time.UTC))
		log1 := NewLocalLog()
		tbl1, err := NewTable(TableOptions{
			VShard:               1,
			Log:                  log1,
			Clock:                clk,
			FinalizePoolMaxBytes: DefaultFinalizePoolMaxBytes,
			PoisonOnFree:         true,
		})
		if err != nil {
			t.Fatalf("NewTable tbl1: %v", err)
		}
		log1.BindTable(tbl1)
		defer func() { _ = tbl1.Close() }()

		sc := makeFullScope(74, 1, 1, 7401)
		ptrStep := makeRunTestPtr(sc, 1)
		ptrFin := queue.FinalizePointer(sc)
		baseMS := clk.NowMS()

		for i := 0; i < 3; i++ {
			confirmedFinalizeStart(t, tbl1, clk, ptrStep, makeGroupIDWithTS(baseMS, uint64(i+1)), fmt.Sprintf("cap-inprog-%d", i))
		}
		if err := tbl1.CancelPointer(ctx, ptrStep); err != nil {
			t.Fatalf("CancelPointer: %v", err)
		}
		clInProg, err := tbl1.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    ptrFin,
			MaxItems:   1,
			LeaseTTLMS: 30_000,
			ClientID:   "w-active",
		})
		if err != nil || len(clInProg.Items) != 1 {
			t.Fatalf("ClaimBatch active lease: items=%d err=%v", len(clInProg.Items), err)
		}
		activeF := clInProg.Items[0]

		ckpt, wrote, err := tbl1.SpillAndCheckpoint(ctx, log1.LastLSN())
		if err != nil || !wrote {
			t.Fatalf("SpillAndCheckpoint: wrote=%v err=%v", wrote, err)
		}

		log2 := NewLocalLog()
		tbl2, err := NewTable(TableOptions{
			VShard:               1,
			Log:                  log2,
			Clock:                clk,
			FinalizePoolMaxBytes: arenaFinalizeChunkSize, // 1 slot = 64 B
			PoisonOnFree:         true,
		})
		if err != nil {
			t.Fatalf("NewTable tbl2: %v", err)
		}
		log2.BindTable(tbl2)
		defer func() { _ = tbl2.Close() }()

		if err := tbl2.RestoreFromCheckpoint(ckpt); err != nil {
			t.Fatalf("RestoreFromCheckpoint: %v", err)
		}

		if got := tbl2.FinalizePoolAllocatedBytes(); got != arenaFinalizeChunkSize {
			t.Fatalf("FinalizePoolAllocatedBytes = %d, want %d", got, arenaFinalizeChunkSize)
		}
		st := tbl2.Stats()
		if st.InProgCount != 1 || st.HotItemCount != 0 || st.PendingFinalizeCount != 2 || st.BacklogSize != 2 {
			t.Fatalf("restored stats = %+v, want inProg=1 hot=0 pending=2 backlog=2", st)
		}
		if err := tbl2.VerifyRunTrackerInvariants(); err != nil {
			t.Fatalf("VerifyRunTrackerInvariants: %v", err)
		}

		// Ack active lease -> immediately materializes 1 of the 2 pending finalizes.
		if err := tbl2.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: activeF.ItemIDHash,
			LeaseToken: activeF.LeaseToken,
			ClientID:   "w-active",
		}); err != nil {
			t.Fatalf("AckLease activeF: %v", err)
		}
		for i := 0; i < 2; i++ {
			cl, err := tbl2.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:    ptrFin,
				MaxItems:   1,
				LeaseTTLMS: 30_000,
				ClientID:   "w-drain",
			})
			if err != nil || len(cl.Items) != 1 {
				t.Fatalf("ClaimBatch remaining %d: items=%d err=%v", i, len(cl.Items), err)
			}
			if err := tbl2.AckLease(ctx, queue.AckLeaseReq{
				ItemIDHash: cl.Items[0].ItemIDHash,
				LeaseToken: cl.Items[0].LeaseToken,
				ClientID:   "w-drain",
			}); err != nil {
				t.Fatalf("AckLease remaining %d: %v", i, err)
			}
		}
		if tbl2.FinalizePoolAllocatedBytes() != 0 || tbl2.PendingFinalizeCount() != 0 || tbl2.Stats().BacklogSize != 0 {
			t.Fatalf("expected clean empty after drain: pool=%d pending=%d stats=%+v",
				tbl2.FinalizePoolAllocatedBytes(), tbl2.PendingFinalizeCount(), tbl2.Stats())
		}
		assertTrackerHealthy(t, tbl2)
	})
}

func TestFinalizePool_LogicalReadsAndDepthParityWithPending(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 7, 16, 0, 0, 0, 0, time.UTC))

	smallLog := NewLocalLog()
	small, err := NewTable(TableOptions{
		VShard:               1,
		Log:                  smallLog,
		Clock:                clk,
		FinalizePoolMaxBytes: arenaFinalizeChunkSize, // 1 slot
		PoisonOnFree:         true,
	})
	if err != nil {
		t.Fatalf("NewTable small: %v", err)
	}
	smallLog.BindTable(small)
	defer func() { _ = small.Close() }()

	largeLog := NewLocalLog()
	large, err := NewTable(TableOptions{
		VShard:               1,
		Log:                  largeLog,
		Clock:                clk,
		FinalizePoolMaxBytes: DefaultFinalizePoolMaxBytes, // 16 MiB
		PoisonOnFree:         true,
	})
	if err != nil {
		t.Fatalf("NewTable large: %v", err)
	}
	defer func() { _ = large.Close() }()

	var repLSN uint64
	syncLarge := func() {
		t.Helper()
		for _, r := range smallLog.RecordsAfter(repLSN) {
			if err := large.AddReplicated(r.LSN, r.Payload); err != nil {
				t.Fatalf("large.AddReplicated(%d): %v", r.LSN, err)
			}
			if err := large.Commit(r.LSN); err != nil {
				t.Fatalf("large.Commit(%d): %v", r.LSN, err)
			}
			large.SetPersistedCommitLSN(r.LSN)
			if err := large.Apply(r.LSN); err != nil {
				t.Fatalf("large.Apply(%d): %v", r.LSN, err)
			}
			repLSN = r.LSN
		}
	}

	sc := makeFullScope(75, 1, 1, 7501)
	ptrStep := makeRunTestPtr(sc, 1)
	ptrFin := queue.FinalizePointer(sc)
	baseMS := clk.NowMS()

	gid1 := makeGroupIDWithTS(baseMS, 1)
	gid2 := makeGroupIDWithTS(baseMS, 2)
	confirmedFinalizeStart(t, small, clk, ptrStep, gid1, "read-s1")
	confirmedFinalizeStart(t, small, clk, ptrStep, gid2, "read-s2")
	if err := small.CancelPointer(ctx, ptrStep); err != nil {
		t.Fatalf("CancelPointer: %v", err)
	}
	syncLarge()

	stSmall := small.Stats()
	stLarge := large.Stats()
	if stSmall.HotItemCount != 1 || stSmall.PendingFinalizeCount != 1 || stSmall.BacklogSize != 2 {
		t.Fatalf("small stats = %+v, want hot=1 pending=1 backlog=2", stSmall)
	}
	if stLarge.HotItemCount != 2 || stLarge.PendingFinalizeCount != 0 || stLarge.BacklogSize != 2 {
		t.Fatalf("large stats = %+v, want hot=2 pending=0 backlog=2", stLarge)
	}
	if stSmall.BacklogSize != stLarge.BacklogSize {
		t.Fatalf("BacklogSize mismatch: small=%d large=%d", stSmall.BacklogSize, stLarge.BacklogSize)
	}
	if small.RunTrackerDigest() != large.RunTrackerDigest() {
		t.Fatalf("RunTrackerDigest mismatch: small=%x large=%x", small.RunTrackerDigest(), large.RunTrackerDigest())
	}

	for _, gid := range [][16]byte{gid1, gid2} {
		fKey := queue.FinalizeItemKey(gid)
		itS, err := small.GetItem(ctx, fKey)
		if err != nil {
			t.Fatalf("small.GetItem(%x): %v", gid, err)
		}
		itL, err := large.GetItem(ctx, fKey)
		if err != nil {
			t.Fatalf("large.GetItem(%x): %v", gid, err)
		}
		if itS.Pointer != itL.Pointer || !bytes.Equal(itS.ItemID, itL.ItemID) ||
			itS.ItemIDHash != itL.ItemIDHash || itS.GroupID != itL.GroupID ||
			itS.AtMS != itL.AtMS || itS.EnqueueLSN != itL.EnqueueLSN ||
			itS.Flags != itL.Flags || itS.Location != queue.ItemLocHot || itL.Location != queue.ItemLocHot {
			t.Fatalf("GetItem mismatch for %x:\nsmall=%+v\nlarge=%+v", gid, itS, itL)
		}

		inspS, err := small.InspectItem(ctx, fKey)
		if err != nil {
			t.Fatalf("small.InspectItem(%x): %v", gid, err)
		}
		inspL, err := large.InspectItem(ctx, fKey)
		if err != nil {
			t.Fatalf("large.InspectItem(%x): %v", gid, err)
		}
		if inspS.Item.ItemIDHash != inspL.Item.ItemIDHash || inspS.Item.Pointer != inspL.Item.Pointer {
			t.Fatalf("InspectItem mismatch for %x: small=%+v large=%+v", gid, inspS.Item, inspL.Item)
		}

		grpS, err := small.ItemsByGroup(ctx, gid)
		if err != nil {
			t.Fatalf("small.ItemsByGroup(%x): %v", gid, err)
		}
		grpL, err := large.ItemsByGroup(ctx, gid)
		if err != nil {
			t.Fatalf("large.ItemsByGroup(%x): %v", gid, err)
		}
		if len(grpS.Items) != 1 || len(grpL.Items) != 1 || grpS.Items[0] != grpL.Items[0] {
			t.Fatalf("ItemsByGroup mismatch for %x: small=%+v large=%+v", gid, grpS.Items, grpL.Items)
		}

		if err := small.MutateItemByID(ctx, queue.MutateItemByIDReq{ItemIDHash: fKey, Delete: true}); !errors.Is(err, queue.ErrNotFound) {
			t.Fatalf("small.MutateItemByID(%x) = %v, want ErrNotFound", gid, err)
		}
	}

	peekS, err := small.PeekPointer(ctx, queue.PeekPointerReq{Pointer: ptrFin, MaxItems: 10})
	if err != nil {
		t.Fatalf("small.PeekPointer: %v", err)
	}
	peekL, err := large.PeekPointer(ctx, queue.PeekPointerReq{Pointer: ptrFin, MaxItems: 10})
	if err != nil {
		t.Fatalf("large.PeekPointer: %v", err)
	}
	if len(peekS) != 2 || len(peekL) != 2 {
		t.Fatalf("PeekPointer len: small=%d large=%d, want 2", len(peekS), len(peekL))
	}
	for i := range peekS {
		if peekS[i].ItemIDHash != peekL[i].ItemIDHash || peekS[i].AtMS != peekL[i].AtMS || !bytes.Equal(peekS[i].ItemID, peekL[i].ItemID) {
			t.Fatalf("PeekPointer[%d] mismatch: small=%+v large=%+v", i, peekS[i], peekL[i])
		}
	}

	// Verify pagination cursor + limit across materialized and pending finalizes.
	page1, err := small.PeekPointer(ctx, queue.PeekPointerReq{Pointer: ptrFin, MaxItems: 1})
	if err != nil || len(page1) != 1 || page1[0].ItemIDHash != peekS[0].ItemIDHash {
		t.Fatalf("PeekPointer page1 = %+v err=%v", page1, err)
	}
	page2, err := small.PeekPointer(ctx, queue.PeekPointerReq{
		Pointer:         ptrFin,
		MaxItems:        1,
		HasAfterCursor:  true,
		AfterAtMS:       page1[0].AtMS,
		AfterItemIDHash: page1[0].ItemIDHash,
	})
	if err != nil || len(page2) != 1 || page2[0].ItemIDHash != peekS[1].ItemIDHash {
		t.Fatalf("PeekPointer page2 = %+v err=%v", page2, err)
	}

	assertTrackerHealthy(t, small)
	assertTrackerHealthy(t, large)
}

func TestFinalizePool_CheckpointPartialScopeBackfillAndNormalization(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 7, 17, 0, 0, 0, 0, time.UTC))
	log1 := NewLocalLog()
	tbl1, err := NewTable(TableOptions{
		VShard:               1,
		Log:                  log1,
		Clock:                clk,
		FinalizePoolMaxBytes: arenaFinalizeChunkSize, // 1 slot
		PoisonOnFree:         true,
	})
	if err != nil {
		t.Fatalf("NewTable tbl1: %v", err)
	}
	log1.BindTable(tbl1)
	defer func() { _ = tbl1.Close() }()

	fullScope := makeFullScope(76, 10, 20, 7601)
	partialScope := queue.ScopePath{L4: fullScope.L4}
	ptrPartial := makeRunTestPtr(partialScope, 1)
	ptrFull := makeRunTestPtr(fullScope, 2)
	baseMS := clk.NowMS()

	gid1 := makeGroupIDWithTS(baseMS, 1)
	gid2 := makeGroupIDWithTS(baseMS, 2)
	gid3 := makeGroupIDWithTS(baseMS, 3)

	// Confirm 2 runs with partial scope (zero L1..L3) and cancel so run 1 fills
	// the 1-slot pool and run 2 lands in pendingFinalizes with partialScope.
	confirmedFinalizeStart(t, tbl1, clk, ptrPartial, gid1, "bf-1")
	confirmedFinalizeStart(t, tbl1, clk, ptrPartial, gid2, "bf-2")
	if err := tbl1.CancelPointer(ctx, ptrPartial); err != nil {
		t.Fatalf("CancelPointer: %v", err)
	}
	if tbl1.PendingFinalizeCount() != 1 {
		t.Fatalf("PendingFinalizeCount = %d, want 1", tbl1.PendingFinalizeCount())
	}

	// Confirm a 3rd run under the same L4 with fullScope; unrelated runs must
	// NEVER mutate existing runs' ScopePath, so gid1/gid2 retain partialScope
	// while gid3 gets its own fullScope slot.
	confirmedFinalizeStart(t, tbl1, clk, ptrFull, gid3, "bf-3")

	ckpt, wrote, err := tbl1.SpillAndCheckpoint(ctx, log1.LastLSN())
	if err != nil || !wrote {
		t.Fatalf("SpillAndCheckpoint: wrote=%v err=%v", wrote, err)
	}

	log2 := NewLocalLog()
	tbl2, err := NewTable(TableOptions{
		VShard:               1,
		Log:                  log2,
		Clock:                clk,
		FinalizePoolMaxBytes: arenaFinalizeChunkSize,
		PoisonOnFree:         true,
	})
	if err != nil {
		t.Fatalf("NewTable tbl2: %v", err)
	}
	log2.BindTable(tbl2)
	defer func() { _ = tbl2.Close() }()

	if err := tbl2.RestoreFromCheckpoint(ckpt); err != nil {
		t.Fatalf("RestoreFromCheckpoint with mixed partial/full scopes failed: %v", err)
	}
	pfSnap := tbl2.pendingFinalizes.Snapshot()
	if len(pfSnap) != 1 {
		t.Fatalf("restored pendingFinalizes len = %d, want 1", len(pfSnap))
	}
	if pfSnap[0].GroupID != gid1 && pfSnap[0].GroupID != gid2 {
		t.Fatalf("unexpected pendingFinalize GroupID %x", pfSnap[0].GroupID)
	}
	if pfSnap[0].Scope != partialScope {
		t.Fatalf("restored pendingFinalize Scope = %+v, want preserved partialScope %+v", pfSnap[0].Scope, partialScope)
	}
	_, _, gotG3Scope := tbl2.runs.InspectRunWithScope(fullScope.L4, gid3)
	if gotG3Scope != fullScope {
		t.Fatalf("restored gid3 Scope = %+v, want fullScope %+v", gotG3Scope, fullScope)
	}
	if err := tbl2.VerifyRunTrackerInvariants(); err != nil {
		t.Fatalf("VerifyRunTrackerInvariants after mixed-scope restore: %v", err)
	}
}

func TestFinalizePool_SequentialRejectedAndReverseAsymmetryParity(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 7, 18, 0, 0, 0, 0, time.UTC))

	leaderLog := NewLocalLog()
	leader, err := NewTable(TableOptions{
		VShard:               1,
		Log:                  leaderLog,
		Clock:                clk,
		FinalizePoolMaxBytes: arenaFinalizeChunkSize, // small leader: 1 slot (64 B)
		PoisonOnFree:         true,
	})
	if err != nil {
		t.Fatalf("NewTable leader: %v", err)
	}
	leaderLog.BindTable(leader)
	defer func() { _ = leader.Close() }()

	followerLog := NewLocalLog()
	follower, err := NewTable(TableOptions{
		VShard:               1,
		Log:                  followerLog,
		Clock:                clk,
		FinalizePoolMaxBytes: DefaultFinalizePoolMaxBytes, // large follower: 16 MiB
		PoisonOnFree:         true,
	})
	if err != nil {
		t.Fatalf("NewTable follower: %v", err)
	}
	defer func() { _ = follower.Close() }()

	var repLSN uint64
	syncAndAssertParity := func(label string, gids [][16]byte) {
		t.Helper()
		for _, r := range leaderLog.RecordsAfter(repLSN) {
			if err := follower.AddReplicated(r.LSN, r.Payload); err != nil {
				t.Fatalf("%s: follower.AddReplicated(%d): %v", label, r.LSN, err)
			}
			if err := follower.Commit(r.LSN); err != nil {
				t.Fatalf("%s: follower.Commit(%d): %v", label, r.LSN, err)
			}
			follower.SetPersistedCommitLSN(r.LSN)
			if err := follower.Apply(r.LSN); err != nil {
				t.Fatalf("%s: follower.Apply(%d): %v", label, r.LSN, err)
			}
			repLSN = r.LSN
		}
		if leader.RunTrackerDigest() != follower.RunTrackerDigest() {
			t.Fatalf("%s: digest mismatch leader=%x follower=%x", label, leader.RunTrackerDigest(), follower.RunTrackerDigest())
		}
		if leader.Stats().BacklogSize != follower.Stats().BacklogSize {
			t.Fatalf("%s: BacklogSize mismatch leader=%+v follower=%+v", label, leader.Stats(), follower.Stats())
		}
		for _, gid := range gids {
			fKey := queue.FinalizeItemKey(gid)
			itL, errL := leader.GetItem(ctx, fKey)
			itF, errF := follower.GetItem(ctx, fKey)
			if !errors.Is(errL, errF) {
				t.Fatalf("%s: GetItem(%x) err mismatch leader=%v follower=%v", label, gid, errL, errF)
			}
			if errL == nil && (itL.ItemIDHash != itF.ItemIDHash || itL.InProgress != itF.InProgress || itL.AtMS != itF.AtMS) {
				t.Fatalf("%s: GetItem(%x) mismatch leader=%+v follower=%+v", label, gid, itL, itF)
			}
			gL, err := leader.ItemsByGroup(ctx, gid)
			if err != nil {
				t.Fatalf("%s: leader.ItemsByGroup(%x): %v", label, gid, err)
			}
			gF, err := follower.ItemsByGroup(ctx, gid)
			if err != nil {
				t.Fatalf("%s: follower.ItemsByGroup(%x): %v", label, gid, err)
			}
			if len(gL.Items) != len(gF.Items) {
				t.Fatalf("%s: ItemsByGroup(%x) len mismatch leader=%d follower=%d", label, gid, len(gL.Items), len(gF.Items))
			}
		}
		if err := leader.VerifyRunTrackerInvariants(); err != nil {
			t.Fatalf("%s: leader invariants: %v", label, err)
		}
		if err := follower.VerifyRunTrackerInvariants(); err != nil {
			t.Fatalf("%s: follower invariants: %v", label, err)
		}
	}

	sc := makeFullScope(77, 1, 1, 7701)
	ptrStep := makeRunTestPtr(sc, 1)
	ptrFin := queue.FinalizePointer(sc)
	baseMS := clk.NowMS()

	gids := make([][16]byte, 4)
	for i := range gids {
		gids[i] = makeGroupIDWithTS(baseMS, uint64(i+1))
		confirmedFinalizeStart(t, leader, clk, ptrStep, gids[i], fmt.Sprintf("rev-s-%d", i))
	}
	if err := leader.CancelPointer(ctx, ptrStep); err != nil {
		t.Fatalf("CancelPointer: %v", err)
	}
	syncAndAssertParity("after_cancel", gids)

	// ClaimBatch with Sequential: true on FinalizePointer must be rejected.
	if _, err := leader.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:    ptrFin,
		MaxItems:   1,
		Sequential: true,
		LeaseTTLMS: 30_000,
		ClientID:   "w-seq",
	}); !errors.Is(err, queue.ErrInvalidArg) {
		t.Fatalf("ClaimBatch(FinalizePointer, Sequential=true) = %v, want ErrInvalidArg", err)
	}

	// Claim F0, requeue into L0, claim next F1, CommitLease with successor,
	// claim + ack remaining Fs, then advance clock and drain requeued F0.
	cl0, err := leader.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrFin, MaxItems: 1, LeaseTTLMS: 30_000, ClientID: "w-rev"})
	if err != nil || len(cl0.Items) != 1 {
		t.Fatalf("ClaimBatch 0: items=%d err=%v", len(cl0.Items), err)
	}
	syncAndAssertParity("after_claim0", gids)

	f0FutureAt := baseMS + L0ImmediateHorizonMS + 10_000
	if err := leader.Requeue(ctx, queue.RequeueReq{
		ItemIDHash: cl0.Items[0].ItemIDHash,
		LeaseToken: cl0.Items[0].LeaseToken,
		NewAtMS:    f0FutureAt,
		ClientID:   "w-rev",
	}); err != nil {
		t.Fatalf("Requeue F0 to L0: %v", err)
	}
	syncAndAssertParity("after_requeue_l0", gids)

	// Anti-starvation allows leader (1-slot pool pinned by sleeping L0 F0) to
	// materialize and claim the next due pending finalize!
	cl1, err := leader.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrFin, MaxItems: 1, LeaseTTLMS: 30_000, ClientID: "w-rev"})
	if err != nil || len(cl1.Items) != 1 {
		t.Fatalf("ClaimBatch 1 (with F0 sleeping in L0): items=%d err=%v", len(cl1.Items), err)
	}
	syncAndAssertParity("after_claim1", gids)

	// CommitLease on F1 with a successor job on a fresh non-canceled pointer
	// (belongs to a new group so F1 finishes cleanly while normal work is enqueued).
	ptrStep2 := makeRunTestPtr(sc, 2)
	if _, err := leader.CommitLease(ctx, queue.CommitLeaseReq{
		Ack: queue.AckLeaseReq{
			ItemIDHash: cl1.Items[0].ItemIDHash,
			LeaseToken: cl1.Items[0].LeaseToken,
			ClientID:   "w-rev",
		},
		Next: []queue.EnqueueReq{{
			Pointer: ptrStep2,
			ItemID:  []byte("rev-commit-succ"),
			GroupID: makeGroupIDWithTS(baseMS, 999),
			AtMS:    clk.NowMS(),
			Payload: []byte("ok"),
		}},
	}); err != nil {
		t.Fatalf("CommitLease F1: %v", err)
	}
	syncAndAssertParity("after_commit_lease", gids)

	// Apply a direct OpClaim with Sequential: true on FinalizePointer on both
	// replicas to prove applyClaimLocked never sets ps.sequential or performs
	// head-of-line rejection on FinalizePointer.
	remainingDue := 2
	for i := 0; i < remainingDue; i++ {
		cl, err := leader.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrFin, MaxItems: 1, LeaseTTLMS: 30_000, ClientID: "w-rev"})
		if err != nil || len(cl.Items) != 1 {
			t.Fatalf("ClaimBatch rem %d: items=%d err=%v", i, len(cl.Items), err)
		}
		if err := leader.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: cl.Items[0].ItemIDHash,
			LeaseToken: cl.Items[0].LeaseToken,
			ClientID:   "w-rev",
		}); err != nil {
			t.Fatalf("AckLease rem %d: %v", i, err)
		}
		syncAndAssertParity(fmt.Sprintf("after_ack_rem_%d", i), gids)
	}

	// Advance clock to wake F0 from L0, apply a synthetic OpClaim with
	// Sequential: true on both replicas, and ack F0.
	clk.Advance(time.Duration(L0ImmediateHorizonMS+15_000) * time.Millisecond)
	if _, err := leader.PromoteDue(ctx, clk.NowMS()); err != nil {
		t.Fatalf("PromoteDue: %v", err)
	}
	f0ID := queue.FinalizeItemID(cl0.Items[0].GroupID)
	seqClaimPayload := AppendMutations(nil, []Mutation{{
		Op:             OpClaim,
		Pointer:        ptrFin,
		GroupID:        cl0.Items[0].GroupID,
		ItemIDHash:     cl0.Items[0].ItemIDHash,
		ItemID:         f0ID,
		AtMS:           f0FutureAt,
		EnqueueLSN:     cl0.Items[0].EnqueueLSN,
		Flags:          queue.ItemFlagFinalize,
		LeaseToken:     leader.allocLeaseToken(),
		LeaseExpiresAt: clk.NowMS() + 30_000,
		Sequential:     true,
		NowMS:          clk.NowMS(),
	}})
	s, err := leaderLog.Stage(seqClaimPayload)
	if err != nil {
		t.Fatalf("Stage synthetic seq OpClaim: %v", err)
	}
	if err := leader.AddReplicated(s.LSN, seqClaimPayload); err != nil {
		t.Fatalf("leader.AddReplicated seq OpClaim: %v", err)
	}
	if err := leaderLog.Finish(ctx, s); err != nil {
		t.Fatalf("leaderLog.Finish seq OpClaim: %v", err)
	}
	syncAndAssertParity("after_synthetic_seq_claim", gids)

	// Verify ps.sequential stayed false on both replicas.
	for name, tbl := range map[string]*Table{"leader": leader, "follower": follower} {
		st := tbl.stripeOf(ptrFin)
		st.mu.Lock()
		if ps := st.ptrs[ptrFin]; ps != nil && ps.sequential {
			st.mu.Unlock()
			t.Fatalf("%s: FinalizePointer became sequential=true", name)
		}
		st.mu.Unlock()
	}

	// Ack F0 and drain the successor on ptrStep.
	f0Stored, err := leader.GetItem(ctx, cl0.Items[0].ItemIDHash)
	if err != nil || !f0Stored.InProgress {
		t.Fatalf("leader.GetItem(F0): item=%+v err=%v", f0Stored, err)
	}
	if err := leader.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: f0Stored.ItemIDHash,
		LeaseToken: f0Stored.LeaseToken,
	}); err != nil {
		t.Fatalf("AckLease F0: %v", err)
	}
	clSucc, err := leader.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrStep2, MaxItems: 1, LeaseTTLMS: 30_000})
	if err != nil || len(clSucc.Items) != 1 {
		t.Fatalf("ClaimBatch succ: items=%d err=%v", len(clSucc.Items), err)
	}
	if err := leader.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: clSucc.Items[0].ItemIDHash,
		LeaseToken: clSucc.Items[0].LeaseToken,
	}); err != nil {
		t.Fatalf("AckLease succ: %v", err)
	}
	syncAndAssertParity("final_empty", gids)
	assertTrackerHealthy(t, leader)
	assertTrackerHealthy(t, follower)
}

func TestFinalizePool_FutureRequeuedDoesNotStarvePendingFinalizes(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name      string
		requeueAt int64 // offset from baseMS
		expectL0  bool
	}{
		{
			name:      "sleeping_retry_pinned_in_l0",
			requeueAt: L0ImmediateHorizonMS + 60_000,
			expectL0:  true,
		},
		{
			name:      "sleeping_retry_pinned_in_hw",
			requeueAt: 2_000,
			expectL0:  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clk := sim.NewSimClock(time.Date(2026, 7, 19, 0, 0, 0, 0, time.UTC))
			hub := NewReadyHub(clk, 0, 0)
			defer hub.Close()

			log := NewLocalLog()
			tbl, err := NewTable(TableOptions{
				VShard:               1,
				Log:                  log,
				Clock:                clk,
				Observer:             hub,
				FinalizePoolMaxBytes: arenaFinalizeChunkSize, // 1 slot (64 B)
				PoisonOnFree:         true,
			})
			if err != nil {
				t.Fatalf("NewTable: %v", err)
			}
			log.BindTable(tbl)
			defer func() { _ = tbl.Close() }()

			sc := makeFullScope(78, 1, 1, 7801)
			ptrStep := makeRunTestPtr(sc, 1)
			ptrFin := queue.FinalizePointer(sc)
			baseMS := clk.NowMS()

			for i := 0; i < 3; i++ {
				confirmedFinalizeStart(t, tbl, clk, ptrStep, makeGroupIDWithTS(baseMS, uint64(i+1)), fmt.Sprintf("starve-%s-%d", tc.name, i))
			}
			if err := tbl.CancelPointer(ctx, ptrStep); err != nil {
				t.Fatalf("CancelPointer: %v", err)
			}
			if tbl.FinalizePoolAllocatedBytes() != arenaFinalizeChunkSize || tbl.PendingFinalizeCount() != 2 {
				t.Fatalf("initial: pool=%d pending=%d, want 64 / 2",
					tbl.FinalizePoolAllocatedBytes(), tbl.PendingFinalizeCount())
			}

			// Claim the materialized F1 and requeue it into the future, pinning the
			// single 64 B pool slot in L0 (or future hw).
			cl1, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:    ptrFin,
				MaxItems:   1,
				LeaseTTLMS: 30_000,
				ClientID:   "w-sleep",
			})
			if err != nil || len(cl1.Items) != 1 {
				t.Fatalf("ClaimBatch F1: items=%d err=%v", len(cl1.Items), err)
			}
			f1 := cl1.Items[0]
			if err := tbl.Requeue(ctx, queue.RequeueReq{
				ItemIDHash: f1.ItemIDHash,
				LeaseToken: f1.LeaseToken,
				NewAtMS:    baseMS + tc.requeueAt,
				ClientID:   "w-sleep",
			}); err != nil {
				t.Fatalf("Requeue F1: %v", err)
			}
			if tc.expectL0 {
				if tbl.Stats().L0ItemCount != 1 || tbl.Stats().HotItemCount != 0 {
					t.Fatalf("expected F1 in L0: stats=%+v", tbl.Stats())
				}
			} else {
				if tbl.Stats().HotItemCount != 1 || tbl.Stats().L0ItemCount != 0 {
					t.Fatalf("expected F1 in future hw: stats=%+v", tbl.Stats())
				}
			}

			// RunClaimWork at baseMS must NOT starve: both due pending finalizes
			// must materialize one-at-a-time via the single anti-starvation slot
			// and drain cleanly while F1 stays sleeping.
			deps := ClaimWorkDeps{
				Clock: clk,
				Hub:   hub,
				WithTable: func(fn func(*Table) error) error {
					return fn(tbl)
				},
				HasMaterializablePendingFinalizes: tbl.HasMaterializablePendingFinalizes,
			}
			drainedDue := 0
			for drainedDue < 2 {
				resp, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
					MaxItems:   1,
					LeaseTTLMS: 30_000,
					OwnerID:    [16]byte{11},
					ClientID:   "w-due",
				})
				if err != nil || len(resp.Items) != 1 {
					t.Fatalf("RunClaimWork due %d: items=%d err=%v (pending=%d pool=%d)",
						drainedDue, len(resp.Items), err, tbl.PendingFinalizeCount(), tbl.FinalizePoolAllocatedBytes())
				}
				if resp.Items[0].GroupID == f1.GroupID {
					t.Fatalf("unexpectedly claimed sleeping future F1 before its AtMS")
				}
				// Bounded overhead: at most 1 sleeping slot + 1 active progress slot.
				if got := tbl.FinalizePoolAllocatedBytes(); got > 2*arenaFinalizeChunkSize {
					t.Fatalf("FinalizePoolAllocatedBytes = %d, exceeded bounded 2 slots (%d)", got, 2*arenaFinalizeChunkSize)
				}
				if err := tbl.AckLease(ctx, queue.AckLeaseReq{
					ItemIDHash: resp.Items[0].ItemIDHash,
					LeaseToken: resp.Items[0].LeaseToken,
					ClientID:   "w-due",
				}); err != nil {
					t.Fatalf("AckLease due %d: %v", drainedDue, err)
				}
				drainedDue++
			}
			if tbl.PendingFinalizeCount() != 0 {
				t.Fatalf("expected 0 pending finalizes after draining due jobs, got %d", tbl.PendingFinalizeCount())
			}

			// Now advance clock past F1's scheduled AtMS and drain F1.
			clk.Advance(time.Duration(tc.requeueAt+1_000) * time.Millisecond)
			resp, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
				MaxItems:   1,
				LeaseTTLMS: 30_000,
				OwnerID:    [16]byte{12},
				ClientID:   "w-wake",
			})
			if err != nil || len(resp.Items) != 1 || resp.Items[0].GroupID != f1.GroupID {
				t.Fatalf("RunClaimWork wake F1: items=%+v err=%v", resp.Items, err)
			}
			if err := tbl.AckLease(ctx, queue.AckLeaseReq{
				ItemIDHash: resp.Items[0].ItemIDHash,
				LeaseToken: resp.Items[0].LeaseToken,
				ClientID:   "w-wake",
			}); err != nil {
				t.Fatalf("AckLease F1: %v", err)
			}
			if tbl.FinalizePoolAllocatedBytes() != 0 || tbl.Stats().BacklogSize != 0 || tbl.Stats().InProgCount != 0 {
				t.Fatalf("expected completely drained table: pool=%d stats=%+v",
					tbl.FinalizePoolAllocatedBytes(), tbl.Stats())
			}
			assertTrackerHealthy(t, tbl)
		})
	}
}

func TestFinalizePool_FollowerReversedBatchProvisionalScavengeAndRearmOverCap(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC))

	leaderLog := NewLocalLog()
	leader, err := NewTable(TableOptions{
		VShard:               1,
		Log:                  leaderLog,
		Clock:                clk,
		FinalizePoolMaxBytes: DefaultFinalizePoolMaxBytes, // 16 MiB
		PoisonOnFree:         true,
	})
	if err != nil {
		t.Fatalf("NewTable leader: %v", err)
	}
	leaderLog.BindTable(leader)
	defer func() { _ = leader.Close() }()

	followerLog := NewLocalLog()
	follower, err := NewTable(TableOptions{
		VShard:               1,
		Log:                  followerLog,
		Clock:                clk,
		FinalizePoolMaxBytes: arenaFinalizeChunkSize, // 1 slot (64 B)
		PoisonOnFree:         true,
	})
	if err != nil {
		t.Fatalf("NewTable follower: %v", err)
	}
	defer func() { _ = follower.Close() }()

	var repLSN uint64
	syncFollower := func(label string) {
		t.Helper()
		for _, r := range leaderLog.RecordsAfter(repLSN) {
			if err := follower.AddReplicated(r.LSN, r.Payload); err != nil {
				t.Fatalf("%s: follower.AddReplicated(%d): %v", label, r.LSN, err)
			}
			if err := follower.Commit(r.LSN); err != nil {
				t.Fatalf("%s: follower.Commit(%d): %v", label, r.LSN, err)
			}
			follower.SetPersistedCommitLSN(r.LSN)
			if err := follower.Apply(r.LSN); err != nil {
				t.Fatalf("%s: follower.Apply(%d): %v", label, r.LSN, err)
			}
			repLSN = r.LSN
		}
		if leader.RunTrackerDigest() != follower.RunTrackerDigest() {
			t.Fatalf("%s: digest mismatch leader=%x follower=%x", label, leader.RunTrackerDigest(), follower.RunTrackerDigest())
		}
		if err := leader.VerifyRunTrackerInvariants(); err != nil {
			t.Fatalf("%s: leader invariants: %v", label, err)
		}
		if err := follower.VerifyRunTrackerInvariants(); err != nil {
			t.Fatalf("%s: follower invariants: %v", label, err)
		}
	}

	sc := makeFullScope(79, 1, 1, 7901)
	ptrStep := makeRunTestPtr(sc, 1)
	ptrFin := queue.FinalizePointer(sc)
	baseMS := clk.NowMS()

	gid1 := makeGroupIDWithTS(baseMS, 1)
	gid2 := makeGroupIDWithTS(baseMS, 2)
	confirmedFinalizeStart(t, leader, clk, ptrStep, gid1, "rb-1")
	confirmedFinalizeStart(t, leader, clk, ptrStep, gid2, "rb-2")
	if err := leader.CancelPointer(ctx, ptrStep); err != nil {
		t.Fatalf("CancelPointer: %v", err)
	}
	syncFollower("after_cancel")

	// Determine which F is pending vs hot on the 1-slot follower.
	var hotGID, pendGID [16]byte
	if follower.pendingFinalizes.Has(gid2) {
		hotGID, pendGID = gid1, gid2
	} else if follower.pendingFinalizes.Has(gid1) {
		hotGID, pendGID = gid2, gid1
	} else {
		t.Fatalf("expected 1 hot + 1 pending on 1-slot follower, got pending=%d", follower.PendingFinalizeCount())
	}

	hotStored, err := leader.GetItem(ctx, queue.FinalizeItemKey(hotGID))
	if err != nil {
		t.Fatalf("GetItem hotGID: %v", err)
	}
	pendStored, err := leader.GetItem(ctx, queue.FinalizeItemKey(pendGID))
	if err != nil {
		t.Fatalf("GetItem pendGID: %v", err)
	}

	// Stage a single WAL record with reversed multi-claim order:
	// [OpClaim(F_pending, Provisional: true), OpClaim(F_hot, Provisional: true)].
	// On follower: first OpClaim spills F_hot to pending and leases F_pending;
	// second OpClaim leases F_hot from pending via AllocPackedFinalizeItemForce,
	// putting follower over cap (128 B = 2 leased slots).
	tokPend := leader.allocLeaseToken()
	tokHot := leader.allocLeaseToken()
	claimNowMS := clk.NowMS()
	provExp := claimNowMS + 2_000
	revPayload := AppendMutations(nil, []Mutation{
		{
			Op:             OpClaim,
			Pointer:        ptrFin,
			GroupID:        pendGID,
			ItemIDHash:     pendStored.ItemIDHash,
			ItemID:         pendStored.ItemID,
			AtMS:           pendStored.AtMS,
			EnqueueLSN:     pendStored.EnqueueLSN,
			Flags:          queue.ItemFlagFinalize,
			LeaseToken:     tokPend,
			LeaseExpiresAt: provExp,
			Provisional:    true,
			NowMS:          claimNowMS,
		},
		{
			Op:             OpClaim,
			Pointer:        ptrFin,
			GroupID:        hotGID,
			ItemIDHash:     hotStored.ItemIDHash,
			ItemID:         hotStored.ItemID,
			AtMS:           hotStored.AtMS,
			EnqueueLSN:     hotStored.EnqueueLSN,
			Flags:          queue.ItemFlagFinalize,
			LeaseToken:     tokHot,
			LeaseExpiresAt: provExp,
			Provisional:    true,
			NowMS:          claimNowMS,
		},
	})
	stRec, err := leaderLog.Stage(revPayload)
	if err != nil {
		t.Fatalf("Stage reversed batch: %v", err)
	}
	if err := leader.AddReplicated(stRec.LSN, revPayload); err != nil {
		t.Fatalf("leader.AddReplicated reversed batch: %v", err)
	}
	if err := leaderLog.Finish(ctx, stRec); err != nil {
		t.Fatalf("leaderLog.Finish reversed batch: %v", err)
	}
	syncFollower("after_reversed_provisional_claim")

	if follower.FinalizePoolAllocatedBytes() != 2*arenaFinalizeChunkSize {
		t.Fatalf("follower pool = %d, want %d (2 leased via Force)", follower.FinalizePoolAllocatedBytes(), 2*arenaFinalizeChunkSize)
	}

	// Confirm F_pend's lease (extending TTL), leave F_hot provisional so it expires.
	if err := leader.ConfirmLease(ctx, queue.ConfirmLeaseReq{
		ItemIDHash: pendStored.ItemIDHash,
		LeaseToken: tokPend,
		LeaseTTLMS: 60_000,
	}); err != nil {
		t.Fatalf("ConfirmLease pendGID: %v", err)
	}

	// Enqueue and ack a normal step on a fresh pointer for pendGID while F_pend
	// is leased -> sets SawEnqueueWhileFinalizing and returns NormalJobs to 0,
	// so AckLease(F_pend) must re-enqueue F_2 directly via handle reuse while
	// follower is over cap!
	ptrStep2 := makeRunTestPtr(sc, 2)
	if _, err := leader.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrStep2,
		ItemID:  []byte("rearm-step-while-finalizing"),
		GroupID: pendGID,
		AtMS:    clk.NowMS(),
		Payload: []byte("late"),
	}); err != nil {
		t.Fatalf("Enqueue late step: %v", err)
	}
	clLate, err := leader.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrStep2, MaxItems: 1, LeaseTTLMS: 30_000})
	if err != nil || len(clLate.Items) != 1 {
		t.Fatalf("ClaimBatch late step: items=%d err=%v", len(clLate.Items), err)
	}
	if err := leader.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: clLate.Items[0].ItemIDHash,
		LeaseToken: clLate.Items[0].LeaseToken,
	}); err != nil {
		t.Fatalf("AckLease late step: %v", err)
	}
	syncFollower("after_late_step_saw_enqueue")

	// Expire provisional lease on F_hot and scavenge it (requeues F_hot to hw
	// with ProvisionalExpiries=1 while follower stays over cap at 128 B).
	clk.Advance(3 * time.Second)
	scavResp, err := leader.Scavenge(ctx, queue.ScavengeReq{})
	if err != nil || scavResp.ProvisionalRequeued != 1 {
		t.Fatalf("Scavenge provisional F_hot: resp=%+v err=%v", scavResp, err)
	}
	syncFollower("after_provisional_scavenge")

	// Ack F_pend while follower is over cap (128 B): triggers SawEnqueueWhileFinalizing
	// re-enqueue of F_2 reusing F_pend's 64 B handle!
	if err := leader.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: pendStored.ItemIDHash,
		LeaseToken: tokPend,
	}); err != nil {
		t.Fatalf("AckLease F_pend (re-enqueue F_2): %v", err)
	}
	syncFollower("after_ack_rearm_over_cap")

	if leader.FinalizeRearmCount() != 1 || follower.FinalizeRearmCount() != 1 {
		t.Fatalf("FinalizeRearmCount: leader=%d follower=%d, want 1", leader.FinalizeRearmCount(), follower.FinalizeRearmCount())
	}

	// Drain both remaining finalize jobs (requeued F_hot and re-enqueued F_2).
	for i := 0; i < 2; i++ {
		cl, err := leader.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrFin, MaxItems: 1, LeaseTTLMS: 30_000})
		if err != nil || len(cl.Items) != 1 {
			t.Fatalf("ClaimBatch final %d: items=%d err=%v", i, len(cl.Items), err)
		}
		if err := leader.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: cl.Items[0].ItemIDHash,
			LeaseToken: cl.Items[0].LeaseToken,
		}); err != nil {
			t.Fatalf("AckLease final %d: %v", i, err)
		}
		syncFollower(fmt.Sprintf("after_final_ack_%d", i))
	}

	if leader.FinalizePoolAllocatedBytes() != 0 || follower.FinalizePoolAllocatedBytes() != 0 {
		t.Fatalf("expected empty finalize pools: leader=%d follower=%d",
			leader.FinalizePoolAllocatedBytes(), follower.FinalizePoolAllocatedBytes())
	}
	assertTrackerHealthy(t, leader)
	assertTrackerHealthy(t, follower)
}

func TestFinalizePool_CursoredReconcileFindsOrphanBeyondMaxItems(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 7, 21, 0, 0, 0, 0, time.UTC))
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:               1,
		Log:                  log,
		Clock:                clk,
		FinalizePoolMaxBytes: arenaFinalizeChunkSize, // 1 slot
		PoisonOnFree:         true,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	log.BindTable(tbl)
	defer func() { _ = tbl.Close() }()

	sc := makeFullScope(80, 1, 1, 8001)
	ptrStep := makeRunTestPtr(sc, 1)
	ptrFin := queue.FinalizePointer(sc)
	baseMS := clk.NowMS()

	const numRuns = 8
	for i := 0; i < numRuns; i++ {
		confirmedFinalizeStart(t, tbl, clk, ptrStep, makeGroupIDWithTS(baseMS, uint64(i+1)), fmt.Sprintf("cur-rec-%d", i))
	}
	if err := tbl.CancelPointer(ctx, ptrStep); err != nil {
		t.Fatalf("CancelPointer: %v", err)
	}
	if tbl.PendingFinalizeCount() != numRuns-1 {
		t.Fatalf("PendingFinalizeCount = %d, want %d", tbl.PendingFinalizeCount(), numRuns-1)
	}

	// Pick an entry well past MaxItems=2 (index 5 in pendingFinalizes) and
	// remove its runTracker record to simulate an orphaned pending finalize.
	snap := tbl.pendingFinalizes.Snapshot()
	if len(snap) < 6 {
		t.Fatalf("expected >= 6 pending entries, got %d", len(snap))
	}
	orphanGID := snap[5].GroupID
	tbl.cmu.Lock()
	tbl.runs.mu.Lock()
	if rIdx, ok := tbl.runs.runIdx[orphanGID]; ok {
		tbl.runs.freeRunLocked(rIdx)
	}
	tbl.runs.mu.Unlock()
	tbl.cmu.Unlock()

	if tbl.runs.isTracked(orphanGID) {
		t.Fatalf("expected orphanGID %x to be untracked before reconcile", orphanGID)
	}

	// Run bounded reconcile passes with MaxItems=2; the persistent cursor must
	// advance through pendingFinalizes and retrack orphanGID beyond index 2.
	repaired := false
	for pass := 0; pass < 6; pass++ {
		st, err := tbl.ReconcileRunTracker(ctx, ReconcileOptions{
			MaxItems:       2,
			MaxRuns:        16,
			MaxRepairs:     4,
			StripesPerPass: 32,
		})
		if err != nil {
			t.Fatalf("ReconcileRunTracker pass %d: %v", pass, err)
		}
		if st.Staged[ReconcileKindRetrackFinalize] > 0 {
			repaired = true
			break
		}
	}
	if !repaired {
		t.Fatalf("cursored reconcileFinalizeScan failed to detect orphan beyond MaxItems=2")
	}
	if !tbl.runs.isTracked(orphanGID) {
		t.Fatalf("orphanGID %x was not retracked", orphanGID)
	}
	if err := tbl.VerifyRunTrackerInvariants(); err != nil {
		t.Fatalf("VerifyRunTrackerInvariants after retrack: %v", err)
	}

	// Drain all 8 finalize jobs cleanly.
	for i := 0; i < numRuns; i++ {
		cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrFin, MaxItems: 1, LeaseTTLMS: 30_000})
		if err != nil || len(cl.Items) != 1 {
			t.Fatalf("ClaimBatch %d: items=%d err=%v", i, len(cl.Items), err)
		}
		if err := tbl.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: cl.Items[0].ItemIDHash,
			LeaseToken: cl.Items[0].LeaseToken,
		}); err != nil {
			t.Fatalf("AckLease %d: %v", i, err)
		}
	}
	assertTrackerHealthy(t, tbl)
}

func TestFinalizePool_MaterializeSurfacesInfraErrorAndClaimWorkSkipsWithTable(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 7, 22, 0, 0, 0, 0, time.UTC))
	hub := NewReadyHub(clk, 0, 0)
	defer hub.Close()

	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:               1,
		Log:                  log,
		Clock:                clk,
		Observer:             hub,
		FinalizePoolMaxBytes: arenaFinalizeChunkSize, // 1 slot
		PoisonOnFree:         true,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	log.BindTable(tbl)
	defer func() { _ = tbl.Close() }()

	sc := makeFullScope(81, 1, 1, 8101)
	ptrNorm := makeRunTestPtr(sc, 1)
	baseMS := clk.NowMS()

	// 1. With 0 pending finalizes and normal work ready in ReadyHub, RunClaimWork
	//    must call WithTable exactly ONCE (for ClaimBatch) and NOT enter an extra
	//    WithTable call for MaterializePendingFinalizes.
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrNorm,
		ItemID:  []byte("norm-no-pend"),
		GroupID: makeGroupIDWithTS(baseMS, 1),
		AtMS:    baseMS,
		Payload: []byte("ok"),
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	withTableCalls := 0
	deps := ClaimWorkDeps{
		Clock: clk,
		Hub:   hub,
		WithTable: func(fn func(*Table) error) error {
			withTableCalls++
			return fn(tbl)
		},
		HasMaterializablePendingFinalizes: tbl.HasMaterializablePendingFinalizes,
	}
	resp, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
		MaxItems:   1,
		LeaseTTLMS: 30_000,
		OwnerID:    [16]byte{15},
		ClientID:   "w-fast",
	})
	if err != nil || len(resp.Items) != 1 {
		t.Fatalf("RunClaimWork: items=%d err=%v", len(resp.Items), err)
	}
	if withTableCalls != 1 {
		t.Fatalf("RunClaimWork WithTable calls = %d, want 1 (lock-free HasMaterializablePendingFinalizes must skip extra WithTable)", withTableCalls)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: resp.Items[0].ItemIDHash,
		LeaseToken: resp.Items[0].LeaseToken,
		ClientID:   "w-fast",
	}); err != nil {
		t.Fatalf("AckLease: %v", err)
	}

	// 2.  stage one pending finalize while arena is closed: MaterializePendingFinalizes
	//    must surface errArenaClosed rather than silently returning (0, nil).
	ptrStep := makeRunTestPtr(sc, 2)
	tbl2, _, clk2, _ := newFinalizeTestTable(t, false, 1<<20)
	runID := makeGroupIDWithTS(clk2.NowMS(), 20)
	key, token := confirmedFinalizeStart(t, tbl2, clk2, ptrStep, runID, "infra-err-f")
	tbl2.arena.mu.Lock()
	tbl2.arena.closed = true
	tbl2.arena.mu.Unlock()
	ackWithoutFinalizePrealloc(t, tbl2, clk2, key, token, nil)

	n, mErr := tbl2.MaterializePendingFinalizes(8)
	if !errors.Is(mErr, errArenaClosed) || n != 0 {
		tbl2.arena.mu.Lock()
		tbl2.arena.closed = false
		tbl2.arena.mu.Unlock()
		t.Fatalf("MaterializePendingFinalizes on closed arena: n=%d err=%v, want 0 / errArenaClosed", n, mErr)
	}
	tbl2.arena.mu.Lock()
	tbl2.arena.closed = false
	tbl2.arena.mu.Unlock()
	if n, err := tbl2.MaterializePendingFinalizes(8); err != nil || n != 1 {
		t.Fatalf("MaterializePendingFinalizes after reopen: n=%d err=%v, want 1 / nil", n, err)
	}
	assertTrackerHealthy(t, tbl2)
}
