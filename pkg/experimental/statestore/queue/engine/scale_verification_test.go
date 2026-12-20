package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/zeebo/xxh3"
)

// enqueueBulkReplicated applies a batch of OpEnqueue mutations in chunked WAL
// records so large cold-depth setup runs quickly under -race -tags lockrank
// while still exercising the full applyEnqueueLocked, Arena, HeadWindow,
// GroupJobTracker, and PebbleColdIndex paths.
func enqueueBulkReplicated(t *testing.T, tbl *Table, log *LocalLog, muts []Mutation) uint64 {
	t.Helper()
	const batchSize = 250
	lastLSN := max(tbl.Stats().AppliedLSN, log.LastLSN())
	for off := 0; off < len(muts); off += batchSize {
		end := min(off+batchSize, len(muts))
		lastLSN++
		payload := AppendMutations(nil, muts[off:end])
		if err := tbl.AddReplicated(lastLSN, payload); err != nil {
			t.Fatalf("AddReplicated(%d): %v", lastLSN, err)
		}
		tbl.SetPersistedCommitLSN(lastLSN)
		if err := tbl.Commit(lastLSN); err != nil {
			t.Fatalf("Commit(%d): %v", lastLSN, err)
		}
	}
	log.SetBaseLSN(lastLSN)
	return lastLSN
}

// TestScale_CheckpointSizeFlatAcrossColdDepth proves that 0x13 checkpoint
// payload size stays tiny and flat as cold backlog scales from 2K -> 10K -> 30K
// items (zero per-cold-item ColdRefs bytes), and that encoding + writing a 0x13
// checkpoint describing 1,000 pointers totaling 20,000,000 cold items (past the
// legacy ~14.9M ErrItemTooLarge ceiling) succeeds with a small payload and
// round-trips cleanly.
func TestScale_CheckpointSizeFlatAcrossColdDepth(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC))
	coldFS := sim.NewSimFS(sim.NewRand(9101))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)

	cold, err := coldqueue.Open(coldqueue.Options{
		FS:                    coldFS,
		Clock:                 clk,
		SyncIO:                false,
		PromoteThresholdBytes: 64 << 10,
		MaxStagingBytes:       1 << 20,
	})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = cold.Close() }()

	cache := pebble.NewCache(8 << 20)
	defer cache.Unref()
	coldIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/scale-ckpt-coldidx",
		FS:            vfs.NewMem(),
		Cache:         cache,
		MemTableBytes: 8 << 20,
	})
	if err != nil {
		t.Fatalf("OpenPebbleColdIndex: %v", err)
	}
	defer func() { _ = coldIdx.Close() }()

	const (
		vshard      coldqueue.VShardID = 1
		numPtrs                        = 8
		maxKHot                        = 4
		hotPerBatch                    = numPtrs * maxKHot // 32 hot items across 8 pointers
	)

	log := NewLocalLog()
	log.AutoCommit = true
	log.AutoPersist = false // batch spills per batch so 30K enqueues stay fast under -race
	tbl, err := NewTable(TableOptions{
		VShard:    vshard,
		Log:       log,
		Clock:     clk,
		Cold:      cold,
		ColdIndex: coldIdx,
		MaxKHot:   maxKHot,
		MinKHot:   maxKHot,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	ptrs := make([]queue.PointerKey, numPtrs)
	for i := range ptrs {
		ptrs[i] = perfTestPtr(1, 1, 1, 100, uint64(i+1))
	}

	now := clk.NowMS()
	payload := []byte("scale-ckpt-payload")
	var enqueued int

	spillToColdTarget := func(targetCold int) int {
		t.Helper()
		targetTotal := targetCold + hotPerBatch
		const spillChunk = 10000
		for enqueued < targetTotal {
			batchEnd := min(enqueued+spillChunk, targetTotal)
			muts := make([]Mutation, 0, batchEnd-enqueued)
			for enqueued < batchEnd {
				pIdx := enqueued % numPtrs
				seq := uint64(enqueued + 1)
				id := []byte(fmt.Sprintf("ckpt-item-%06d", seq))
				muts = append(muts, Mutation{
					Op:         OpEnqueue,
					Pointer:    ptrs[pIdx],
					GroupID:    makeGroupIDWithTS(now, uint64(pIdx+1)),
					ItemIDHash: queue.HashItemID(id),
					// Keep AtMS within L0ImmediateHorizonMS so every item enters
					// HeadWindow and spills cleanly into Cold FIFO.
					AtMS:    now + int64(seq%4000),
					NowMS:   now,
					ItemID:  id,
					Payload: payload,
				})
				enqueued++
			}
			lastLSN := enqueueBulkReplicated(t, tbl, log, muts)
			_, wrote, err := tbl.SpillAndCheckpoint(ctx, lastLSN)
			if err != nil {
				t.Fatalf("SpillAndCheckpoint(%d): %v", lastLSN, err)
			}
			if !wrote {
				t.Fatalf("expected SpillAndCheckpoint to write checkpoint at LSN=%d", lastLSN)
			}
		}

		st := tbl.Stats()
		if st.ColdItemCount != int64(targetCold) {
			t.Fatalf("expected ColdItemCount=%d, got %d (hot=%d backlog=%d)",
				targetCold, st.ColdItemCount, st.HotItemCount, st.BacklogSize)
		}
		ckpt, ok := cold.LatestCheckpoint(vshard)
		if !ok {
			t.Fatalf("LatestCheckpoint(%d) missing at targetCold=%d", vshard, targetCold)
		}
		return len(ckpt.Payload)
	}

	size2K := spillToColdTarget(2_000)
	size10K := spillToColdTarget(10_000)
	size30K := spillToColdTarget(30_000)

	t.Logf("0x13 checkpoint payload sizes: 2K=%d B, 10K=%d B, 30K=%d B (ratio 30K/2K=%.3fx)",
		size2K, size10K, size30K, float64(size30K)/float64(size2K))

	const maxFlatPayloadBytes = 32 << 10
	for _, tc := range []struct {
		label string
		sz    int
	}{
		{"2K", size2K},
		{"10K", size10K},
		{"30K", size30K},
	} {
		if tc.sz == 0 || tc.sz >= maxFlatPayloadBytes {
			t.Fatalf("0x13 checkpoint payload at %s = %d bytes, want in (0, %d)",
				tc.label, tc.sz, maxFlatPayloadBytes)
		}
	}
	if float64(size30K)/float64(size2K) >= 1.5 {
		t.Fatalf("0x13 checkpoint payload grew with cold depth: 2K=%d B, 10K=%d B, 30K=%d B (ratio=%.2fx >= 1.5x)",
			size2K, size10K, size30K, float64(size30K)/float64(size2K))
	}

	// Direct 20,000,000 cold-item checkpoint test (exceeds legacy ~14.9M ErrItemTooLarge ceiling).
	const (
		syntheticPtrs      = 1_000
		coldPerPtr         = int64(20_000)
		wheelPerPtr        = int64(5_000)
		wantTotalCold      = int64(syntheticPtrs) * coldPerPtr  // 20,000,000
		wantTotalColdWheel = int64(syntheticPtrs) * wheelPerPtr // 5,000,000
		vshard20M          = coldqueue.VShardID(2)
	)
	snap20M := &ckptSnapshot{
		NextLeaseToken:        42,
		ColdIdxCommittedEpoch: 7,
		Pointers:              make([]ckptPointerMeta, syntheticPtrs),
	}
	for i := range syntheticPtrs {
		snap20M.Pointers[i] = ckptPointerMeta{
			Pointer:          perfTestPtr(2, 1, 1, 200, uint64(i+1)),
			ColdCount:        coldPerPtr,
			ColdFloorMS:      now + int64(i),
			ColdTailMaxAtMS:  now + int64(i) + 100_000,
			ColdWheelCount:   wheelPerPtr,
			ColdWheelMinAtMS: now + 300_000 + int64(i),
		}
	}

	encoded := encodeCheckpointPayload(snap20M)
	t.Logf("20M cold-item (1,000 pointers) 0x13 encoded payload size: %d B", len(encoded))
	if len(encoded) >= 256<<10 {
		t.Fatalf("20M cold-item checkpoint payload = %d B, want < 256 KiB", len(encoded))
	}

	if err := writeColdCheckpoint(ctx, cold, vshard20M, coldqueue.CheckpointData{
		CheckpointLSN:      20_000_000,
		PersistedCommitLSN: 20_000_000,
		Payload:            encoded,
	}); err != nil {
		t.Fatalf("WriteCheckpoint(20M cold items): %v", err)
	}
	gotCkpt, ok := cold.LatestCheckpoint(vshard20M)
	if !ok {
		t.Fatalf("LatestCheckpoint(vshard=%d) not found", vshard20M)
	}
	decoded, err := decodeCheckpointPayload(gotCkpt.Payload)
	if err != nil {
		t.Fatalf("decodeCheckpointPayload(20M): %v", err)
	}
	if len(decoded.Pointers) != syntheticPtrs {
		t.Fatalf("decoded pointer count = %d, want %d", len(decoded.Pointers), syntheticPtrs)
	}
	var sumCold, sumWheel int64
	for _, pm := range decoded.Pointers {
		sumCold += pm.ColdCount
		sumWheel += pm.ColdWheelCount
	}
	if sumCold != wantTotalCold || sumWheel != wantTotalColdWheel {
		t.Fatalf("20M checkpoint round-trip mismatch: sumCold=%d (want %d) sumWheel=%d (want %d)",
			sumCold, wantTotalCold, sumWheel, wantTotalColdWheel)
	}
}

// TestScale_TrackerDRAMBoundedToHotOnly verifies that groupJobTracker in DRAM
// is enforced Hot + L0 + InProg items (zero cold items) across 10K spilled
// items, while PebbleColdIndex serves cold point lookups, InspectItem,
// ItemsByGroup, duplicate Enqueue rejection, and full checkpoint-only recovery
// + drain with exact item conservation.
func TestScale_TrackerDRAMBoundedToHotOnly(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 8, 2, 0, 0, 0, 0, time.UTC))
	coldFS := sim.NewSimFS(sim.NewRand(9201))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)

	coldOpts := coldqueue.Options{
		FS:                    coldFS,
		Clock:                 clk,
		SyncIO:                false,
		PromoteThresholdBytes: 64 << 10,
		MaxStagingBytes:       1 << 20,
	}
	cold, err := coldqueue.Open(coldOpts)
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}

	idxMemFS := vfs.NewMem()
	const idxDir = "/tracker-coldidx"
	cache := pebble.NewCache(8 << 20)
	defer cache.Unref()
	coldIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           idxDir,
		FS:            idxMemFS,
		Cache:         cache,
		MemTableBytes: 4 << 20,
	})
	if err != nil {
		_ = cold.Close()
		t.Fatalf("OpenPebbleColdIndex: %v", err)
	}

	const (
		vshard       coldqueue.VShardID = 3
		numPtrs                         = 16
		maxKHot                         = 2
		totalItems                      = 10_000
		itemsPerPtr                     = totalItems / numPtrs // 625
		expectedHot                     = numPtrs * maxKHot    // 32
		expectedCold                    = totalItems - expectedHot
	)

	log := NewLocalLog()
	log.AutoCommit = true
	log.AutoPersist = false
	tbl, err := NewTable(TableOptions{
		VShard:    vshard,
		Log:       log,
		Clock:     clk,
		Cold:      cold,
		ColdIndex: coldIdx,
		MaxKHot:   maxKHot,
		MinKHot:   maxKHot,
	})
	if err != nil {
		_ = coldIdx.Close()
		_ = cold.Close()
		t.Fatalf("NewTable: %v", err)
	}
	log.BindTable(tbl)

	now := clk.NowMS()
	ptrs := make([]queue.PointerKey, numPtrs)
	groups := make([][16]byte, numPtrs)
	for i := range numPtrs {
		ptrs[i] = perfTestPtr(3, 1, 1, 300, uint64(i+1))
		groups[i] = makeGroupIDWithTS(now, uint64(i+1))
	}

	type itemMeta struct {
		id  string
		key queue.ItemKey
		ptr queue.PointerKey
		gid [16]byte
	}
	sampleCold := make([]itemMeta, 0, numPtrs)
	allExpected := make(map[string]struct{}, totalItems)

	const spillChunk = 5000
	muts := make([]Mutation, 0, spillChunk)
	for i := 0; i < totalItems; i++ {
		pIdx := i % numPtrs
		perPtrIdx := i / numPtrs
		id := fmt.Sprintf("trk-p%02d-i%04d", pIdx, perPtrIdx)
		idBytes := []byte(id)
		key := queue.HashItemID(idBytes)
		allExpected[id] = struct{}{}
		muts = append(muts, Mutation{
			Op:         OpEnqueue,
			Pointer:    ptrs[pIdx],
			GroupID:    groups[pIdx],
			ItemIDHash: key,
			AtMS:       now + int64(perPtrIdx+1),
			NowMS:      now,
			ItemID:     idBytes,
			Payload:    []byte("tracker-bounded-payload"),
		})
		if perPtrIdx == itemsPerPtr/2 {
			sampleCold = append(sampleCold, itemMeta{
				id:  id,
				key: key,
				ptr: ptrs[pIdx],
				gid: groups[pIdx],
			})
		}
		if len(muts) == spillChunk || i+1 == totalItems {
			lastLSN := enqueueBulkReplicated(t, tbl, log, muts)
			muts = muts[:0]
			if _, wrote, err := tbl.SpillAndCheckpoint(ctx, lastLSN); err != nil || !wrote {
				t.Fatalf("SpillAndCheckpoint(%d): wrote=%v err=%v", lastLSN, wrote, err)
			}
		}
	}

	assertTrackerHotOnly := func(label string, target *Table) {
		t.Helper()
		st := target.Stats()
		hotResident := int(st.HotItemCount + st.L0ItemCount + st.InProgCount)
		target.trackerMu.Lock()
		occupied := target.tracker.occupied
		itemCount := target.tracker.itemToGroup.count
		for _, sc := range sampleCold {
			if _, inTracker := target.tracker.itemToGroup.get(sc.key); inTracker {
				target.trackerMu.Unlock()
				t.Fatalf("%s: cold item %s unexpectedly resident in DRAM tracker", label, sc.id)
			}
		}
		target.trackerMu.Unlock()

		if st.ColdItemCount != expectedCold || st.HotItemCount != expectedHot {
			t.Fatalf("%s: unexpected tier split hot=%d cold=%d (want hot=%d cold=%d)",
				label, st.HotItemCount, st.ColdItemCount, expectedHot, expectedCold)
		}
		if itemCount != hotResident {
			t.Fatalf("%s: tracker itemToGroup=%d != Hot+L0+InProg=%d (cold=%d leaked into tracker)",
				label, itemCount, hotResident, st.ColdItemCount)
		}
		if occupied > hotResident {
			t.Fatalf("%s: tracker occupied groups=%d > Hot+L0+InProg=%d",
				label, occupied, hotResident)
		}
	}

	assertColdLookups := func(label string, target *Table) {
		t.Helper()
		for _, sc := range sampleCold {
			got, err := target.GetItem(ctx, sc.key)
			if err != nil {
				t.Fatalf("%s GetItem(%s): %v", label, sc.id, err)
			}
			if string(got.ItemID) != sc.id || got.GroupID != sc.gid || got.Pointer != sc.ptr || got.Location != queue.ItemLocCold {
				t.Fatalf("%s GetItem(%s) mismatch: %+v", label, sc.id, got)
			}

			insp, err := target.InspectItem(ctx, sc.key)
			if err != nil {
				t.Fatalf("%s InspectItem(%s): %v", label, sc.id, err)
			}
			if string(insp.Item.ItemID) != sc.id || insp.Item.Location != queue.ItemLocCold || insp.Position < maxKHot {
				t.Fatalf("%s InspectItem(%s) mismatch: loc=%v pos=%d id=%q",
					label, sc.id, insp.Item.Location, insp.Position, insp.Item.ItemID)
			}

			dupResp, err := target.Enqueue(ctx, queue.EnqueueReq{
				Pointer: sc.ptr,
				GroupID: makeGroupIDWithTS(now, 99_999),
				ItemID:  []byte(sc.id),
				AtMS:    now + 10,
				Payload: []byte("dup"),
			})
			if !errors.Is(err, queue.ErrDuplicateItem) {
				t.Fatalf("%s duplicate Enqueue(%s): got err=%v, want ErrDuplicateItem", label, sc.id, err)
			}
			if dupResp.ExistingGroupID != sc.gid {
				t.Fatalf("%s duplicate Enqueue(%s): ExistingGroupID=%x want %x", label, sc.id, dupResp.ExistingGroupID, sc.gid)
			}
		}

		for pIdx, gid := range groups {
			grpResp, err := target.ItemsByGroup(ctx, gid)
			if err != nil {
				t.Fatalf("%s ItemsByGroup(p%d): %v", label, pIdx, err)
			}
			if len(grpResp.Items) != itemsPerPtr {
				t.Fatalf("%s ItemsByGroup(p%d): len=%d want %d", label, pIdx, len(grpResp.Items), itemsPerPtr)
			}
			var inCold int
			for _, it := range grpResp.Items {
				if it.InCold {
					inCold++
				}
			}
			if inCold != itemsPerPtr-maxKHot {
				t.Fatalf("%s ItemsByGroup(p%d): InCold=%d want %d", label, pIdx, inCold, itemsPerPtr-maxKHot)
			}
		}
	}

	assertTrackerHotOnly("before-restart", tbl)
	assertColdLookups("before-restart", tbl)

	// Clean restart from 0x13 checkpoint + coldqueue + PebbleColdIndex ONLY
	// (fresh LocalLog with ZERO WAL replay of the 10K spilled items).
	ckptBeforeClose, ok := cold.LatestCheckpoint(vshard)
	if !ok {
		t.Fatal("missing latest checkpoint before restart")
	}
	if err := tbl.Close(); err != nil {
		t.Fatalf("tbl.Close: %v", err)
	}
	if err := cold.Close(); err != nil {
		t.Fatalf("cold.Close: %v", err)
	}
	if err := coldIdx.Close(); err != nil {
		t.Fatalf("coldIdx.Close: %v", err)
	}

	cold2, err := coldqueue.Open(coldOpts)
	if err != nil {
		t.Fatalf("reopen coldqueue: %v", err)
	}
	defer func() { _ = cold2.Close() }()
	if err := cold2.Recover(ctx); err != nil {
		t.Fatalf("cold2.Recover: %v", err)
	}
	recCkpt, ok := cold2.LatestCheckpoint(vshard)
	if !ok || recCkpt.CheckpointLSN != ckptBeforeClose.CheckpointLSN {
		t.Fatalf("recovered checkpoint mismatch: ok=%v got=%d want=%d",
			ok, recCkpt.CheckpointLSN, ckptBeforeClose.CheckpointLSN)
	}
	coldIdx2, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           idxDir,
		FS:            idxMemFS,
		Cache:         cache,
		MemTableBytes: 4 << 20,
	})
	if err != nil {
		t.Fatalf("reopen PebbleColdIndex: %v", err)
	}
	defer func() { _ = coldIdx2.Close() }()

	log2 := NewLocalLog()
	log2.AutoCommit = true
	log2.AutoPersist = true
	log2.SetBaseLSN(recCkpt.CheckpointLSN)
	tbl2, err := NewTable(TableOptions{
		VShard:    vshard,
		Log:       log2,
		Clock:     clk,
		Cold:      cold2,
		ColdIndex: coldIdx2,
		MaxKHot:   maxKHot,
		MinKHot:   maxKHot,
	})
	if err != nil {
		t.Fatalf("NewTable recovery: %v", err)
	}
	defer func() { _ = tbl2.Close() }()
	log2.BindTable(tbl2)
	if err := tbl2.RestoreFromCheckpoint(recCkpt); err != nil {
		t.Fatalf("RestoreFromCheckpoint: %v", err)
	}

	assertTrackerHotOnly("after-restart", tbl2)
	assertColdLookups("after-restart", tbl2)

	// Drain all 10,000 items across all 16 pointers and verify exact conservation.
	clk.Advance(time.Minute)
	claimed := make(map[string]struct{}, totalItems)
	for _, ptr := range ptrs {
		for {
			resp, err := tbl2.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:    ptr,
				MaxItems:   256,
				LeaseTTLMS: 30_000,
			})
			if err != nil {
				t.Fatalf("ClaimBatch(%+v): %v", ptr, err)
			}
			if len(resp.Items) == 0 {
				break
			}
			for _, it := range resp.Items {
				id := string(it.ItemID)
				if _, dup := claimed[id]; dup {
					t.Fatalf("duplicate claim for item %s", id)
				}
				claimed[id] = struct{}{}
				if err := tbl2.AckLease(ctx, queue.AckLeaseReq{
					ItemIDHash: it.ItemIDHash,
					LeaseToken: it.LeaseToken,
				}); err != nil {
					t.Fatalf("AckLease(%s): %v", id, err)
				}
			}
		}
	}

	if len(claimed) != totalItems {
		t.Fatalf("claimed %d items, want %d", len(claimed), totalItems)
	}
	for id := range allExpected {
		if _, ok := claimed[id]; !ok {
			t.Fatalf("missing item %s after recovery drain", id)
		}
	}

	stFinal := tbl2.Stats()
	tbl2.trackerMu.Lock()
	finalOccupied := tbl2.tracker.occupied
	finalItems := tbl2.tracker.itemToGroup.count
	tbl2.trackerMu.Unlock()

	if stFinal.BacklogSize != 0 || stFinal.HotItemCount != 0 || stFinal.ColdItemCount != 0 || stFinal.InProgCount != 0 {
		t.Fatalf("expected quiescent empty table, got %+v", stFinal)
	}
	if finalOccupied != 0 || finalItems != 0 {
		t.Fatalf("expected tracker occupied=0 itemToGroup=0 at quiescence, got occupied=%d items=%d",
			finalOccupied, finalItems)
	}
}

// TestScale_CancelPointerAndBulkCancelO1NoScan verifies O(1) CancelPointer and
// scope-scoped BulkCancel across 5K spilled items in 2 scopes (10 pointers),
// confirming immediate BacklogSize=0 and cold lookup invisibility for canceled
// items while untouched scope pointers retain 100% of their items and drain cleanly.
func TestScale_CancelPointerAndBulkCancelO1NoScan(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 8, 3, 0, 0, 0, 0, time.UTC))
	coldFS := sim.NewSimFS(sim.NewRand(9301))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)

	cold, err := coldqueue.Open(coldqueue.Options{
		FS:                    coldFS,
		Clock:                 clk,
		SyncIO:                false,
		PromoteThresholdBytes: 64 << 10,
		MaxStagingBytes:       1 << 20,
	})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = cold.Close() }()

	cache := pebble.NewCache(8 << 20)
	defer cache.Unref()
	coldIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/scale-cancel-coldidx",
		FS:            vfs.NewMem(),
		Cache:         cache,
		MemTableBytes: 2 << 20,
	})
	if err != nil {
		t.Fatalf("OpenPebbleColdIndex: %v", err)
	}
	defer func() { _ = coldIdx.Close() }()

	const (
		vshard      coldqueue.VShardID = 4
		ptrsPerScp                     = 5
		itemsPerPtr                    = 500
		maxKHot                        = 2
	)

	log := NewLocalLog()
	log.AutoCommit = true
	log.AutoPersist = false
	tbl, err := NewTable(TableOptions{
		VShard:    vshard,
		Log:       log,
		Clock:     clk,
		Cold:      cold,
		ColdIndex: coldIdx,
		MaxKHot:   maxKHot,
		MinKHot:   maxKHot,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	now := clk.NowMS()
	scopeAPtrs := make([]queue.PointerKey, ptrsPerScp)
	scopeBPtrs := make([]queue.PointerKey, ptrsPerScp)
	scopeAGroups := make([][16]byte, ptrsPerScp)
	scopeBGroups := make([][16]byte, ptrsPerScp)
	for i := range ptrsPerScp {
		scopeAPtrs[i] = makeScopedPtr(1, 1, 1, 10, uint64(i+1), uint64(i+1))
		scopeBPtrs[i] = makeScopedPtr(1, 1, 1, 20, uint64(i+1), uint64(i+1))
		scopeAGroups[i] = makeGroupIDWithTS(now+int64(i*10), uint64(100+i))
		scopeBGroups[i] = makeGroupIDWithTS(now+int64(i*10), uint64(200+i))
	}

	scopeAColdKeys := make([][]queue.ItemKey, ptrsPerScp)
	expectedScopeB := make(map[string]struct{}, ptrsPerScp*itemsPerPtr)

	for i := range ptrsPerScp {
		muts := make([]Mutation, 0, itemsPerPtr*2)
		for j := 0; j < itemsPerPtr; j++ {
			idA := fmt.Sprintf("scopeA-p%d-i%03d", i, j)
			idABytes := []byte(idA)
			keyA := queue.HashItemID(idABytes)
			muts = append(muts, Mutation{
				Op:         OpEnqueue,
				Pointer:    scopeAPtrs[i],
				GroupID:    scopeAGroups[i],
				ItemIDHash: keyA,
				AtMS:       now + int64(j+1),
				NowMS:      now,
				ItemID:     idABytes,
				Payload:    []byte("payload-A"),
			})
			if j >= maxKHot {
				scopeAColdKeys[i] = append(scopeAColdKeys[i], keyA)
			}

			idB := fmt.Sprintf("scopeB-p%d-i%03d", i, j)
			idBBytes := []byte(idB)
			expectedScopeB[idB] = struct{}{}
			muts = append(muts, Mutation{
				Op:         OpEnqueue,
				Pointer:    scopeBPtrs[i],
				GroupID:    scopeBGroups[i],
				ItemIDHash: queue.HashItemID(idBBytes),
				AtMS:       now + int64(j+1),
				NowMS:      now,
				ItemID:     idBBytes,
				Payload:    []byte("payload-B"),
			})
		}
		lastLSN := enqueueBulkReplicated(t, tbl, log, muts)
		if _, wrote, err := tbl.SpillAndCheckpoint(ctx, lastLSN); err != nil || !wrote {
			t.Fatalf("SpillAndCheckpoint(%d): wrote=%v err=%v", lastLSN, wrote, err)
		}
	}

	log.AutoPersist = true
	stBefore := tbl.Stats()
	if stBefore.BacklogSize != 5_000 || stBefore.ColdItemCount != 5_000-10*maxKHot {
		t.Fatalf("unexpected pre-cancel stats: %+v", stBefore)
	}

	// 1. O(1) CancelPointer on scopeAPtrs[0].
	if err := tbl.CancelPointer(ctx, scopeAPtrs[0]); err != nil {
		t.Fatalf("CancelPointer: %v", err)
	}
	if b, ok := tbl.InspectBucket(scopeAPtrs[0]); ok && (b.Depth != 0 || b.ColdCount != 0) {
		t.Fatalf("expected canceled pointer Depth=0 ColdCount=0 immediately, got depth=%d cold=%d", b.Depth, b.ColdCount)
	}
	if st := tbl.Stats(); st.BacklogSize != 4_500 {
		t.Fatalf("expected global BacklogSize=4500 immediately after CancelPointer, got %d", st.BacklogSize)
	}
	for _, k := range []queue.ItemKey{scopeAColdKeys[0][0], scopeAColdKeys[0][len(scopeAColdKeys[0])/2], scopeAColdKeys[0][len(scopeAColdKeys[0])-1]} {
		if _, err := tbl.GetItem(ctx, k); !errors.Is(err, queue.ErrNotFound) {
			t.Fatalf("GetItem on CancelPointer cold item: got err=%v, want ErrNotFound", err)
		}
	}
	if grp, err := tbl.ItemsByGroup(ctx, scopeAGroups[0]); err != nil || len(grp.Items) != 0 {
		t.Fatalf("ItemsByGroup on canceled pointer group: len=%d err=%v, want 0", len(grp.Items), err)
	}

	// 2. BulkCancel on Scope A covering remaining 4 pointers of Scope A.
	if err := tbl.BulkCancel(ctx, queue.BulkCancelReq{
		GroupScope: scopeAPtrs[0].Scope.L4,
		StartMS:    now - 1_000,
		EndMS:      now + 100_000,
	}); err != nil {
		t.Fatalf("BulkCancel(scopeA): %v", err)
	}
	for pIdx := 1; pIdx < ptrsPerScp; pIdx++ {
		for _, k := range []queue.ItemKey{scopeAColdKeys[pIdx][0], scopeAColdKeys[pIdx][len(scopeAColdKeys[pIdx])/2], scopeAColdKeys[pIdx][len(scopeAColdKeys[pIdx])-1]} {
			if _, err := tbl.GetItem(ctx, k); !errors.Is(err, queue.ErrNotFound) {
				t.Fatalf("GetItem on BulkCanceled cold item (p%d): got err=%v, want ErrNotFound", pIdx, err)
			}
		}
		if grp, err := tbl.ItemsByGroup(ctx, scopeAGroups[pIdx]); err != nil || len(grp.Items) != 0 {
			t.Fatalf("ItemsByGroup on BulkCanceled group (p%d): len=%d err=%v, want 0", pIdx, len(grp.Items), err)
		}
	}

	// 3. Untouched Scope B retains 100% of its 2,500 items and drains cleanly.
	clk.Advance(time.Minute)
	for pIdx := 0; pIdx < ptrsPerScp; pIdx++ {
		clA, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: scopeAPtrs[pIdx], MaxItems: 64})
		if err != nil {
			t.Fatalf("ClaimBatch(canceled scopeA p%d): %v", pIdx, err)
		}
		if len(clA.Items) != 0 {
			t.Fatalf("canceled scopeA p%d unexpectedly returned %d items", pIdx, len(clA.Items))
		}
	}

	claimedB := make(map[string]struct{}, len(expectedScopeB))
	for pIdx, ptr := range scopeBPtrs {
		var perPtrCount int
		for {
			resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:    ptr,
				MaxItems:   128,
				LeaseTTLMS: 30_000,
			})
			if err != nil {
				t.Fatalf("ClaimBatch(scopeB p%d): %v", pIdx, err)
			}
			if len(resp.Items) == 0 {
				break
			}
			for _, it := range resp.Items {
				if string(it.Payload) != "payload-B" {
					t.Fatalf("scopeB item %s payload=%q, want payload-B", it.ItemID, it.Payload)
				}
				claimedB[string(it.ItemID)] = struct{}{}
				perPtrCount++
				if err := tbl.AckLease(ctx, queue.AckLeaseReq{
					ItemIDHash: it.ItemIDHash,
					LeaseToken: it.LeaseToken,
				}); err != nil {
					t.Fatalf("AckLease(%s): %v", it.ItemID, err)
				}
			}
		}
		if perPtrCount != itemsPerPtr {
			t.Fatalf("scopeB pointer %d drained %d items, want %d", pIdx, perPtrCount, itemsPerPtr)
		}
	}
	if len(claimedB) != len(expectedScopeB) {
		t.Fatalf("scopeB total drained=%d, want %d", len(claimedB), len(expectedScopeB))
	}

	// Verify MaintainCold cleans up remaining canceled cold blocks.
	for range 16 {
		if _, err := tbl.MaintainCold(ctx, clk.NowMS(), log.LastLSN()+1, 0); err != nil {
			t.Fatalf("MaintainCold: %v", err)
		}
		if tbl.Stats().ColdItemCount == 0 && cold.Stats().LiveItems == 0 {
			break
		}
	}
	if st := tbl.Stats(); st.BacklogSize != 0 || st.ColdItemCount != 0 || cold.Stats().LiveItems != 0 {
		t.Fatalf("expected 0 remaining cold items after drain+maintain, got table=%+v coldLive=%d",
			st, cold.Stats().LiveItems)
	}
}

// TestScale_FollowerMaintainColdReclaimsWithoutClaim verifies that a follower
// Table applying replicated mutations (never calling ClaimBatch or PromoteDue)
// reclaims dead cold FIFO and far-future cold wheel segments solely through
// MaintainCold (TrimDeadHead + TrimDeadWheel + DefragStepItems) and garbage-
// collects tombstones + coldSuperseded once walOldestRetainedLSN advances.
func TestScale_FollowerMaintainColdReclaimsWithoutClaim(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 8, 4, 0, 0, 0, 0, time.UTC))

	// Leader setup.
	leaderColdFS := sim.NewSimFS(sim.NewRand(9401))
	leaderColdFS.SetRequireAlignedIO(coldqueue.PageSize)
	leaderCold, err := coldqueue.Open(coldqueue.Options{
		FS:                    leaderColdFS,
		Clock:                 clk,
		SyncIO:                false,
		PromoteThresholdBytes: 32 << 10,
		MaxStagingBytes:       256 << 10,
	})
	if err != nil {
		t.Fatalf("leader coldqueue.Open: %v", err)
	}
	defer func() { _ = leaderCold.Close() }()

	cache := pebble.NewCache(8 << 20)
	defer cache.Unref()
	leaderIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/scale-follower-leader-idx",
		FS:            vfs.NewMem(),
		Cache:         cache,
		MemTableBytes: 2 << 20,
	})
	if err != nil {
		t.Fatalf("leader OpenPebbleColdIndex: %v", err)
	}
	defer func() { _ = leaderIdx.Close() }()

	leaderLog := NewLocalLog()
	leaderLog.AutoCommit = true
	leaderLog.AutoPersist = true
	leaderTbl, err := NewTable(TableOptions{
		VShard:         5,
		Log:            leaderLog,
		Clock:          clk,
		Cold:           leaderCold,
		ColdIndex:      leaderIdx,
		MaxKHot:        2,
		MinKHot:        2,
		L0SlotMaxBytes: 512,
	})
	if err != nil {
		t.Fatalf("leader NewTable: %v", err)
	}
	defer func() { _ = leaderTbl.Close() }()
	leaderLog.BindTable(leaderTbl)

	// Follower setup: separate cold store + PebbleColdIndex + Table.
	// Follower NEVER calls ClaimBatch or PromoteDue!
	followerColdFS := sim.NewSimFS(sim.NewRand(9402))
	followerColdFS.SetRequireAlignedIO(coldqueue.PageSize)
	followerCold, err := coldqueue.Open(coldqueue.Options{
		FS:                    followerColdFS,
		Clock:                 clk,
		SyncIO:                false,
		PromoteThresholdBytes: 32 << 10,
		MaxStagingBytes:       256 << 10,
	})
	if err != nil {
		t.Fatalf("follower coldqueue.Open: %v", err)
	}
	defer func() { _ = followerCold.Close() }()

	followerIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/scale-follower-idx",
		FS:            vfs.NewMem(),
		Cache:         cache,
		MemTableBytes: 2 << 20,
	})
	if err != nil {
		t.Fatalf("follower OpenPebbleColdIndex: %v", err)
	}
	defer func() { _ = followerIdx.Close() }()

	followerLog := NewLocalLog()
	followerTbl, err := NewTable(TableOptions{
		VShard:         5,
		Log:            followerLog,
		Clock:          clk,
		Cold:           followerCold,
		ColdIndex:      followerIdx,
		MaxKHot:        2,
		MinKHot:        2,
		L0SlotMaxBytes: 512,
	})
	if err != nil {
		t.Fatalf("follower NewTable: %v", err)
	}
	defer func() { _ = followerTbl.Close() }()

	var replicatedLSN uint64
	replicateToFollower := func() {
		t.Helper()
		recs := leaderLog.RecordsAfter(replicatedLSN)
		if len(recs) == 0 {
			return
		}
		for _, r := range recs {
			if err := followerTbl.AddReplicated(r.LSN, r.Payload); err != nil {
				t.Fatalf("follower AddReplicated(%d): %v", r.LSN, err)
			}
			replicatedLSN = r.LSN
		}
		followerTbl.SetPersistedCommitLSN(replicatedLSN)
		if err := followerTbl.Commit(replicatedLSN); err != nil {
			t.Fatalf("follower Commit(%d): %v", replicatedLSN, err)
		}
	}

	now := clk.NowMS()
	ptrAck := perfTestPtr(5, 1, 1, 500, 1)
	ptrCancelItem := perfTestPtr(5, 1, 1, 500, 2)
	ptrCancelGroup := perfTestPtr(5, 1, 1, 500, 3)
	ptrCancelPtr := perfTestPtr(5, 1, 1, 500, 4)

	gidAck := makeGroupIDWithTS(now, 1)
	gidCancelItem := makeGroupIDWithTS(now, 2)
	gidCancelGroup := makeGroupIDWithTS(now, 3)
	gidCancelPtr := makeGroupIDWithTS(now, 4)

	const fifoPerPtr = 30
	const wheelPerPtr = 15
	wheelAtBase := now + L0MaxHorizonMS + 30_000 // 90s in the future -> FarFuture -> cold wheel

	var cancelItemKeys []queue.ItemKey
	enqBatch := func(ptr queue.PointerKey, gid [16]byte, tag string, recordKeys bool) {
		t.Helper()
		for i := 0; i < fifoPerPtr; i++ {
			resp, err := leaderTbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				GroupID: gid,
				ItemID:  []byte(fmt.Sprintf("%s-fifo-%02d", tag, i)),
				AtMS:    now + int64(i+1),
				Payload: bytes.Repeat([]byte("F"), 256),
			})
			if err != nil {
				t.Fatalf("Enqueue %s-fifo-%02d: %v", tag, i, err)
			}
			if recordKeys {
				cancelItemKeys = append(cancelItemKeys, resp.ItemIDHash)
			}
		}
		for i := 0; i < wheelPerPtr; i++ {
			resp, err := leaderTbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				GroupID: gid,
				ItemID:  []byte(fmt.Sprintf("%s-wheel-%02d", tag, i)),
				AtMS:    wheelAtBase + int64(i*1000),
				Payload: bytes.Repeat([]byte("W"), 256),
			})
			if err != nil {
				t.Fatalf("Enqueue %s-wheel-%02d: %v", tag, i, err)
			}
			if recordKeys {
				cancelItemKeys = append(cancelItemKeys, resp.ItemIDHash)
			}
		}
	}

	enqBatch(ptrAck, gidAck, "ack", false)
	enqBatch(ptrCancelItem, gidCancelItem, "ci", true)
	enqBatch(ptrCancelGroup, gidCancelGroup, "cg", false)
	enqBatch(ptrCancelPtr, gidCancelPtr, "cp", false)

	// Replicate all enqueues to follower and force spill + checkpoint on BOTH
	// leader and follower so follower physically contains both FIFO and wheel blocks.
	if _, wrote, err := leaderTbl.SpillAndCheckpoint(ctx, leaderLog.LastLSN()); err != nil || !wrote {
		t.Fatalf("leader SpillAndCheckpoint(1): wrote=%v err=%v", wrote, err)
	}
	replicateToFollower()
	if _, wrote, err := followerTbl.SpillAndCheckpoint(ctx, replicatedLSN); err != nil || !wrote {
		t.Fatalf("follower SpillAndCheckpoint(1): wrote=%v err=%v", wrote, err)
	}

	sumWheelCount := func(tbl *Table) int64 {
		var sum int64
		for _, ps := range tbl.ListPointers(queue.ScopePath{}, 0) {
			sum += ps.ColdWheelCount
		}
		return sum
	}
	if st := followerTbl.Stats(); st.ColdItemCount == 0 || sumWheelCount(followerTbl) == 0 || followerCold.Stats().LiveItems == 0 {
		t.Fatalf("expected follower cold FIFO + wheel items after spill: stats=%+v wheel=%d coldLive=%d",
			st, sumWheelCount(followerTbl), followerCold.Stats().LiveItems)
	}

	// Now kill 100% of items on leader via:
	// - ClaimBatch + AckLease on ptrAck (after advancing past wheel AtMS + PromoteDue on leader)
	// - CancelItem on every item of ptrCancelItem
	// - CancelGroup on gidCancelGroup (ptrCancelGroup)
	// - CancelPointer on ptrCancelPtr
	clk.Advance(3 * time.Minute)
	if _, err := leaderTbl.PromoteDue(ctx, clk.NowMS()); err != nil {
		t.Fatalf("leader PromoteDue: %v", err)
	}
	var ackedOnLeader int
	for {
		cl, err := leaderTbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    ptrAck,
			MaxItems:   64,
			LeaseTTLMS: 30_000,
		})
		if err != nil {
			t.Fatalf("leader ClaimBatch(ptrAck): %v", err)
		}
		if len(cl.Items) == 0 {
			break
		}
		for _, it := range cl.Items {
			if err := leaderTbl.AckLease(ctx, queue.AckLeaseReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: it.LeaseToken,
			}); err != nil {
				t.Fatalf("leader AckLease(%s): %v", it.ItemID, err)
			}
			ackedOnLeader++
		}
	}
	if ackedOnLeader != fifoPerPtr+wheelPerPtr {
		t.Fatalf("leader acked %d items on ptrAck, want %d", ackedOnLeader, fifoPerPtr+wheelPerPtr)
	}

	for _, key := range cancelItemKeys {
		if err := leaderTbl.CancelItem(ctx, queue.CancelItemReq{
			Pointer:    ptrCancelItem,
			ItemIDHash: key,
			GroupID:    gidCancelItem,
		}); err != nil {
			t.Fatalf("leader CancelItem: %v", err)
		}
	}
	if err := leaderTbl.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gidCancelGroup}); err != nil {
		t.Fatalf("leader CancelGroup: %v", err)
	}
	if err := leaderTbl.CancelPointer(ctx, ptrCancelPtr); err != nil {
		t.Fatalf("leader CancelPointer: %v", err)
	}

	// Replicate all kills to follower (follower STILL never calls ClaimBatch or PromoteDue!)
	// and checkpoint on follower.
	replicateToFollower()
	if _, wrote, err := followerTbl.SpillAndCheckpoint(ctx, replicatedLSN); err != nil || !wrote {
		t.Fatalf("follower SpillAndCheckpoint(2): wrote=%v err=%v", wrote, err)
	}

	// Confirm tombstones + coldSuperseded were populated by replicated kills.
	g0, i0, p0, _, s0 := followerTbl.tombstones.Counts()
	if g0 == 0 || i0 == 0 || p0 == 0 || s0 == 0 {
		t.Fatalf("expected non-zero follower tombstones/superseded before MaintainCold: groups=%d items=%d ptrs=%d superseded=%d",
			g0, i0, p0, s0)
	}

	// Run follower MaintainCold in a bounded loop until all dead FIFO + wheel
	// segments are physically reclaimed.
	var totalFIFOTrimmed, totalWheelTrimmed, totalDefrag int
	for round := 0; round < 32; round++ {
		ms, err := followerTbl.MaintainCold(ctx, clk.NowMS(), 0, 0)
		if err != nil {
			t.Fatalf("follower MaintainCold(round %d): %v", round, err)
		}
		totalFIFOTrimmed += ms.FIFOItemsTrimmed
		totalWheelTrimmed += ms.WheelItemsTrimmed
		totalDefrag += ms.DefragReclaimed
		if followerCold.Stats().LiveItems == 0 && followerTbl.Stats().ColdItemCount == 0 && sumWheelCount(followerTbl) == 0 {
			break
		}
	}

	if followerCold.Stats().LiveItems != 0 || followerTbl.Stats().ColdItemCount != 0 || sumWheelCount(followerTbl) != 0 {
		t.Fatalf("follower failed to reclaim cold segments without ClaimBatch/PromoteDue: coldLive=%d stats=%+v wheel=%d (fifoTrim=%d wheelTrim=%d defrag=%d)",
			followerCold.Stats().LiveItems, followerTbl.Stats(), sumWheelCount(followerTbl),
			totalFIFOTrimmed, totalWheelTrimmed, totalDefrag)
	}

	// Durable checkpoint drains pendingIdxDeletes, then MaintainCold with
	// advanced walOldestRetainedLSN clears unscrubbedDropLSN and GCs all
	// tombstones + coldSuperseded entries!
	if _, wrote, err := followerTbl.SpillAndCheckpoint(ctx, replicatedLSN); err != nil || !wrote {
		t.Fatalf("follower SpillAndCheckpoint(post-reclaim): wrote=%v err=%v", wrote, err)
	}
	walOldest := replicatedLSN + 1
	gcStats, err := followerTbl.MaintainCold(ctx, clk.NowMS(), walOldest, 0)
	if err != nil {
		t.Fatalf("follower MaintainCold(gc): %v", err)
	}
	if gcStats.TombstonesGCd == 0 {
		t.Fatalf("expected GCTombstones to reclaim tombstones+superseded, got TombstonesGCd=0")
	}

	g1, i1, p1, r1, s1 := followerTbl.tombstones.Counts()
	if g1 != 0 || i1 != 0 || p1 != 0 || r1 != 0 || s1 != 0 {
		t.Fatalf("expected all follower tombstones+superseded GC'd to 0, got groups=%d items=%d ptrs=%d rules=%d superseded=%d",
			g1, i1, p1, r1, s1)
	}
	if st := followerTbl.Stats(); st.BacklogSize != 0 || st.InProgCount != 0 || st.ColdItemCount != 0 {
		t.Fatalf("expected quiescent follower stats, got %+v", st)
	}
}

// TestScale_ClusterTwoFamilyCatchupSnapshot verifies cluster-ready
// 2-family (SnapshotFamilyBlock + SnapshotFamilyAux) catchup snapshots on real
// Shard + WAL + ODirectFIFOWheelStore + PebbleColdIndex (shared *pebble.Cache):
// overlapping pins under concurrent live mutations, full follower install &
// verification of FIFO+wheel reads/dedup/claim, and aborted-install fencing +
// marker durability + clean recovery on reinstall.
func TestScale_ClusterTwoFamilyCatchupSnapshot(t *testing.T) {
	ctx := context.Background()
	sharedCache := pebble.NewCache(8 << 20)
	defer sharedCache.Unref()

	leaderIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/cluster-leader-coldidx",
		FS:            vfs.NewMem(),
		Cache:         sharedCache,
		MemTableBytes: 2 << 20,
	})
	if err != nil {
		t.Fatalf("leader OpenPebbleColdIndex: %v", err)
	}
	t.Cleanup(func() { _ = leaderIdx.Close() })

	leader := openRealEnv(t, 9501, nil, func(o *ShardOptions) {
		o.ColdIndex = leaderIdx
		o.MaxKHot = 2
		o.MinKHot = 2
		o.L0SlotMaxBytes = 512
		o.AutoPersist = true
	})

	tag := leader.sh.SnapshotEngineTag()
	if tag == "" || tag != SnapshotEngineTagColdIndex {
		t.Fatalf("SnapshotEngineTag() = %q, want %q", tag, SnapshotEngineTagColdIndex)
	}

	lTbl := leader.sh.Table()
	now := leader.clk.NowMS()
	ptrFIFO := makePtr(1, 0, 9501)
	ptrWheel := makePtr(1, 1, 9502)
	gidFIFO := makeGroupIDWithTS(now, 1)
	gidWheel := makeGroupIDWithTS(now, 2)
	wheelAt := now + L0MaxHorizonMS + 30_000

	const (
		fifoCount  = 24
		wheelCount = 12
	)
	snapAFIFOIDs := make([]string, 0, fifoCount)
	snapAWheelIDs := make([]string, 0, wheelCount)
	for i := 0; i < fifoCount; i++ {
		id := fmt.Sprintf("snapA-fifo-%02d", i)
		snapAFIFOIDs = append(snapAFIFOIDs, id)
		if _, err := lTbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrFIFO,
			GroupID: gidFIFO,
			ItemID:  []byte(id),
			AtMS:    now + int64(i+1),
			Payload: []byte("snapA-fifo-payload"),
		}); err != nil {
			t.Fatalf("Enqueue %s: %v", id, err)
		}
	}
	for i := 0; i < wheelCount; i++ {
		id := fmt.Sprintf("snapA-wheel-%02d", i)
		snapAWheelIDs = append(snapAWheelIDs, id)
		if _, err := lTbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrWheel,
			GroupID: gidWheel,
			ItemID:  []byte(id),
			AtMS:    wheelAt + int64(i*1000),
			Payload: []byte("snapA-wheel-payload"),
		}); err != nil {
			t.Fatalf("Enqueue %s: %v", id, err)
		}
	}

	ckptLSNA, err := leader.sh.FlushAndCheckpoint(ctx)
	if err != nil || ckptLSNA == 0 {
		t.Fatalf("leader FlushAndCheckpoint(A): lsn=%d err=%v", ckptLSNA, err)
	}
	if st := lTbl.Stats(); st.ColdItemCount < int64(fifoCount-2+wheelCount) {
		t.Fatalf("expected FIFO + wheel items spilled to cold, got %+v", st)
	}

	// Pin TWO overlapping catchup snapshots A and B.
	pinA, actualLSNA, filesA, unpinA, err := leader.sh.PinSnapshotWithHandle(ckptLSNA)
	if err != nil {
		t.Fatalf("PinSnapshotWithHandle(A): %v", err)
	}
	defer unpinA()
	pinB, actualLSNB, filesB, unpinB, err := leader.sh.PinSnapshotWithHandle(ckptLSNA)
	if err != nil {
		t.Fatalf("PinSnapshotWithHandle(B): %v", err)
	}
	if pinA == pinB || actualLSNA != ckptLSNA || actualLSNB != ckptLSNA {
		t.Fatalf("overlapping pin mismatch: pinA=%d pinB=%d lsnA=%d lsnB=%d want=%d",
			pinA, pinB, actualLSNA, actualLSNB, ckptLSNA)
	}

	var blockCount, auxCount int
	for _, sf := range filesA {
		switch sf.Family {
		case SnapshotFamilyBlock:
			blockCount++
		case SnapshotFamilyAux:
			auxCount++
		}
	}
	if blockCount == 0 || auxCount == 0 || len(filesB) == 0 {
		t.Fatalf("expected both Block and Aux files in snapshot A (block=%d aux=%d filesB=%d)",
			blockCount, auxCount, len(filesB))
	}

	// While snapshot A is still pinned, mutate leader live state:
	// enqueue new items, cancel an item from snapshot A, spill & checkpoint again,
	// and close snapshot B.
	postID := "post-snapA-only"
	if _, err := lTbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrFIFO,
		GroupID: gidFIFO,
		ItemID:  []byte(postID),
		AtMS:    now + 10_000,
		Payload: []byte("post-snapA"),
	}); err != nil {
		t.Fatalf("leader post-snap Enqueue: %v", err)
	}
	deletedColdID := snapAFIFOIDs[fifoCount-1]
	if err := lTbl.CancelItem(ctx, queue.CancelItemReq{
		Pointer:    ptrFIFO,
		ItemIDHash: queue.HashItemID([]byte(deletedColdID)),
		GroupID:    gidFIFO,
	}); err != nil {
		t.Fatalf("leader CancelItem(%s): %v", deletedColdID, err)
	}
	if _, err := leader.sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("leader FlushAndCheckpoint(post-A): %v", err)
	}
	unpinB()

	installSnapshot := func(t *testing.T, dst *Shard, pinID, snapLSN uint64, files []SnapshotFile) {
		t.Helper()
		if err := dst.WipeForInstall(); err != nil {
			t.Fatalf("WipeForInstall: %v", err)
		}
		buf := make([]byte, 32<<10)
		for _, sf := range files {
			for off := int64(0); off < sf.Size; {
				n, rerr := leader.sh.ReadSnapshotChunkForPin(pinID, sf.Family, sf.Name, off, buf)
				if rerr != nil && !errors.Is(rerr, io.EOF) {
					t.Fatalf("ReadSnapshotChunkForPin(%v/%s): %v", sf.Family, sf.Name, rerr)
				}
				if n > 0 {
					if werr := dst.WriteSnapshotChunk(sf.Family, sf.Name, off, buf[:n]); werr != nil {
						t.Fatalf("WriteSnapshotChunk(%v/%s): %v", sf.Family, sf.Name, werr)
					}
					off += int64(n)
				}
				if errors.Is(rerr, io.EOF) {
					break
				}
			}
			if err := dst.FinalizeSnapshotFile(sf.Family, sf.Name, sf.Checksum); err != nil {
				t.Fatalf("FinalizeSnapshotFile(%v/%s): %v", sf.Family, sf.Name, err)
			}
		}
		if err := dst.ResetFromSnapshot(ctx, 2, snapLSN, 0xA11CE); err != nil {
			t.Fatalf("ResetFromSnapshot: %v", err)
		}
		dst.Unfence(0)
	}

	// Install snapshot A onto fresh follower 1.
	follower1Idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/cluster-follower1-coldidx",
		FS:            vfs.NewMem(),
		Cache:         sharedCache,
		MemTableBytes: 2 << 20,
	})
	if err != nil {
		t.Fatalf("follower1 OpenPebbleColdIndex: %v", err)
	}
	t.Cleanup(func() { _ = follower1Idx.Close() })

	follower1 := openRealEnv(t, 9502, nil, func(o *ShardOptions) {
		o.ColdIndex = follower1Idx
		o.MaxKHot = 2
		o.MinKHot = 2
		o.L0SlotMaxBytes = 512
		o.AutoPersist = true
	})
	installSnapshot(t, follower1.sh, pinA, actualLSNA, filesA)

	f1Tbl := follower1.sh.Table()
	if st := f1Tbl.Stats(); st.BacklogSize != fifoCount+wheelCount {
		t.Fatalf("follower1 BacklogSize=%d, want %d", st.BacklogSize, fifoCount+wheelCount)
	}

	// Point GetItem on cold FIFO (including the item leader canceled post-A) and cold wheel items.
	for _, id := range []string{snapAFIFOIDs[fifoCount/2], deletedColdID, snapAWheelIDs[wheelCount/2]} {
		got, err := f1Tbl.GetItem(ctx, queue.HashItemID([]byte(id)))
		if err != nil {
			t.Fatalf("follower1 GetItem(%s): %v", id, err)
		}
		if string(got.ItemID) != id || got.Location != queue.ItemLocCold {
			t.Fatalf("follower1 GetItem(%s) = %+v", id, got)
		}
	}
	// Item added on leader AFTER snapshot A must NOT exist on follower1.
	if _, err := f1Tbl.GetItem(ctx, queue.HashItemID([]byte(postID))); !errors.Is(err, queue.ErrNotFound) {
		t.Fatalf("follower1 unexpectedly found post-snapA item: err=%v", err)
	}

	// ItemsByGroup serves both FIFO and wheel cold items immediately.
	if gF, err := f1Tbl.ItemsByGroup(ctx, gidFIFO); err != nil || len(gF.Items) != fifoCount {
		t.Fatalf("follower1 ItemsByGroup(fifo): len=%d err=%v, want %d", len(gF.Items), err, fifoCount)
	}
	if gW, err := f1Tbl.ItemsByGroup(ctx, gidWheel); err != nil || len(gW.Items) != wheelCount {
		t.Fatalf("follower1 ItemsByGroup(wheel): len=%d err=%v, want %d", len(gW.Items), err, wheelCount)
	}

	// Duplicate Enqueue against cold items from snapshot A is rejected via ColdIndex.
	if dupResp, err := f1Tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrFIFO,
		GroupID: makeGroupIDWithTS(now, 999),
		ItemID:  []byte(deletedColdID),
		AtMS:    now + 10,
		Payload: []byte("dup"),
	}); !errors.Is(err, queue.ErrDuplicateItem) || dupResp.ExistingGroupID != gidFIFO {
		t.Fatalf("follower1 duplicate Enqueue(%s): resp=%+v err=%v", deletedColdID, dupResp, err)
	}

	// ClaimBatch drains all FIFO + wheel items from snapshot A cleanly.
	follower1.clk.Advance(3 * time.Minute)
	if _, err := f1Tbl.PromoteDue(ctx, follower1.clk.NowMS()); err != nil {
		t.Fatalf("follower1 PromoteDue: %v", err)
	}
	drainPtr := func(tbl *Table, ptr queue.PointerKey, want int) {
		t.Helper()
		var got int
		for {
			resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 32, LeaseTTLMS: 30_000})
			if err != nil {
				t.Fatalf("ClaimBatch: %v", err)
			}
			if len(resp.Items) == 0 {
				break
			}
			for _, it := range resp.Items {
				got++
				if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
					t.Fatalf("AckLease(%s): %v", it.ItemID, err)
				}
			}
		}
		if got != want {
			t.Fatalf("drained %d items, want %d", got, want)
		}
	}
	drainPtr(f1Tbl, ptrFIFO, fifoCount)
	drainPtr(f1Tbl, ptrWheel, wheelCount)
	if st := f1Tbl.Stats(); st.BacklogSize != 0 || st.InProgCount != 0 {
		t.Fatalf("follower1 expected empty after drain, got %+v", st)
	}

	// Aborted install test: marker durability, write blocking with ErrNeedsCatchup /
	// ErrFenced, survival across crash+reopen, and clean recovery after reinstall.
	f2IdxDir := filepath.Join(t.TempDir(), "cluster-follower2-coldidx")
	follower2Idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           f2IdxDir,
		Cache:         sharedCache,
		MemTableBytes: 2 << 20,
	})
	if err != nil {
		t.Fatalf("follower2 OpenPebbleColdIndex: %v", err)
	}
	t.Cleanup(func() { _ = follower2Idx.Close() })

	follower2 := openRealEnv(t, 9503, nil, func(o *ShardOptions) {
		o.ColdIndex = follower2Idx
		o.MaxKHot = 2
		o.MinKHot = 2
		o.AutoPersist = true
	})

	if err := follower2.sh.WipeForInstall(); err != nil {
		t.Fatalf("follower2 WipeForInstall: %v", err)
	}
	// Write one partial chunk then abort mid-install.
	if len(filesA) > 0 && filesA[0].Size > 0 {
		chunk := make([]byte, min(int64(4096), filesA[0].Size))
		n, rerr := leader.sh.ReadSnapshotChunkForPin(pinA, filesA[0].Family, filesA[0].Name, 0, chunk)
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			t.Fatalf("partial read: %v", rerr)
		}
		if n > 0 {
			if err := follower2.sh.WriteSnapshotChunk(filesA[0].Family, filesA[0].Name, 0, chunk[:n]); err != nil {
				t.Fatalf("partial WriteSnapshotChunk: %v", err)
			}
		}
	}
	if err := follower2.sh.AbortSnapshotInstall(); err != nil {
		t.Fatalf("follower2 AbortSnapshotInstall: %v", err)
	}

	assertBlockedForCatchup := func(phase string) {
		t.Helper()
		if !follower2.cold.HasInstallMarker() {
			t.Fatalf("%s: expected install.inprogress marker to exist", phase)
		}
		if !follower2.sh.NeedsCatchup() || !follower2.sh.IsFenced() {
			t.Fatalf("%s: expected NeedsCatchup=true IsFenced=true (nc=%v fenced=%v)",
				phase, follower2.sh.NeedsCatchup(), follower2.sh.IsFenced())
		}
		follower2.sh.Unfence(0)
		if !follower2.sh.IsFenced() {
			t.Fatalf("%s: Unfence must not clear fence while NeedsCatchup=true", phase)
		}
		if err := follower2.sh.PersistCommit(1); !errors.Is(err, coldqueue.ErrNeedsCatchup) {
			t.Fatalf("%s: PersistCommit expected ErrNeedsCatchup, got %v", phase, err)
		}
		if _, _, _, _, err := follower2.sh.PinSnapshotWithHandle(0); !errors.Is(err, coldqueue.ErrNeedsCatchup) {
			t.Fatalf("%s: PinSnapshotWithHandle expected ErrNeedsCatchup, got %v", phase, err)
		}
		if _, err := follower2.sh.Table().Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrFIFO,
			GroupID: gidFIFO,
			ItemID:  []byte("blocked-write"),
			AtMS:    now,
			Payload: []byte("blocked"),
		}); !errors.Is(err, queue.ErrFenced) {
			t.Fatalf("%s: Enqueue expected ErrFenced while awaiting catchup, got %v", phase, err)
		}
	}

	assertBlockedForCatchup("after-abort")

	// Crash & reopen follower2: marker MUST persist and shard MUST remain blocked.
	follower2.crashAndReopen(ctx)
	assertBlockedForCatchup("after-crash-reopen")

	// Clean reinstall of snapshot A unblocks follower2 and serves reads + writes.
	installSnapshot(t, follower2.sh, pinA, actualLSNA, filesA)
	if follower2.cold.HasInstallMarker() || follower2.sh.NeedsCatchup() || follower2.sh.IsFenced() {
		t.Fatalf("expected clean state after reinstall: marker=%v nc=%v fenced=%v",
			follower2.cold.HasInstallMarker(), follower2.sh.NeedsCatchup(), follower2.sh.IsFenced())
	}
	if got, err := follower2.sh.GetItem(ctx, queue.HashItemID([]byte(deletedColdID))); err != nil || string(got.ItemID) != deletedColdID {
		t.Fatalf("follower2 GetItem after reinstall: item=%+v err=%v", got, err)
	}
	if _, err := follower2.sh.Table().Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrFIFO,
		GroupID: gidFIFO,
		ItemID:  []byte("post-reinstall-write"),
		AtMS:    now + 50,
		Payload: []byte("ok"),
	}); err != nil {
		t.Fatalf("follower2 Enqueue after reinstall failed: %v", err)
	}
}

// TestScale_ItemKey128BitAndExactItemID verifies 128-bit xxh3 ItemKey identity
// (distinct from 64-bit truncation) and exact ItemID []byte matching in both
// hot DRAM and cold PebbleColdIndex paths for GetItem, InspectItem, and Enqueue
// deduplication (including simulated 128-bit key collision guard).
func TestScale_ItemKey128BitAndExactItemID(t *testing.T) {
	ctx := context.Background()

	// 1. Verify HashItemID produces full 128-bit xxh3.Hash128 distinct from 64-bit truncation.
	sampleIDs := [][]byte{
		[]byte("item-alpha"),
		[]byte("item-beta-0123456789abcdef"),
		{0x00, 0x01, 0x02, 0xff, 0xfe, 0xfd},
		bytes.Repeat([]byte("k"), queue.MaxItemIDBytes),
	}
	for _, raw := range sampleIDs {
		got := queue.HashItemID(raw)
		want128 := xxh3.Hash128(raw)
		var want queue.ItemKey
		binary.BigEndian.PutUint64(want[0:8], want128.Hi)
		binary.BigEndian.PutUint64(want[8:16], want128.Lo)
		if len(got) != 16 || got != want {
			t.Fatalf("HashItemID(%x) = %x, want xxh3.Hash128 %x", raw, got, want)
		}
		hi := binary.BigEndian.Uint64(got[0:8])
		lo := binary.BigEndian.Uint64(got[8:16])
		if hi == 0 || lo == 0 {
			t.Fatalf("HashItemID(%x) unexpectedly zero-padded in 64-bit half: hi=%x lo=%x", raw, hi, lo)
		}
		if got == coldqueue.ItemKeyFromUint64(lo) {
			t.Fatalf("HashItemID(%x) collapsed to 64-bit truncation", raw)
		}
	}

	// Two synthetic 128-bit ItemKeys sharing identical low 64 bits MUST compare distinct.
	var kLowSameA, kLowSameB queue.ItemKey
	binary.BigEndian.PutUint64(kLowSameA[0:8], 0x1111111111111111)
	binary.BigEndian.PutUint64(kLowSameA[8:16], 0xdeadbeefcafebabe)
	binary.BigEndian.PutUint64(kLowSameB[0:8], 0x2222222222222222)
	binary.BigEndian.PutUint64(kLowSameB[8:16], 0xdeadbeefcafebabe)
	if kLowSameA == kLowSameB || kLowSameA.Compare(kLowSameB) >= 0 || !kLowSameA.Less(kLowSameB) {
		t.Fatalf("128-bit ItemKeys differing only in upper 64 bits failed distinct ordering: a=%s b=%s",
			kLowSameA, kLowSameB)
	}

	// 2. Verify exact ItemID []byte matching across hot and cold (PebbleColdIndex) paths.
	clk := sim.NewSimClock(time.Date(2026, 8, 5, 0, 0, 0, 0, time.UTC))
	coldFS := sim.NewSimFS(sim.NewRand(9601))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	cold, err := coldqueue.Open(coldqueue.Options{
		FS:     coldFS,
		Clock:  clk,
		SyncIO: false,
	})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = cold.Close() }()

	cache := pebble.NewCache(4 << 20)
	defer cache.Unref()
	coldIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/scale-itemkey-coldidx",
		FS:            vfs.NewMem(),
		Cache:         cache,
		MemTableBytes: 1 << 20,
	})
	if err != nil {
		t.Fatalf("OpenPebbleColdIndex: %v", err)
	}
	defer func() { _ = coldIdx.Close() }()

	log := NewLocalLog()
	log.AutoCommit = true
	log.AutoPersist = true
	tbl, err := NewTable(TableOptions{
		VShard:    6,
		Log:       log,
		Clock:     clk,
		Cold:      cold,
		ColdIndex: coldIdx,
		MaxKHot:   2,
		MinKHot:   2,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	now := clk.NowMS()
	ptr1 := perfTestPtr(6, 1, 1, 600, 1)
	ptr2 := perfTestPtr(6, 1, 1, 600, 2)
	gid1 := makeGroupIDWithTS(now, 1)
	gid2 := makeGroupIDWithTS(now, 2)

	hotID := []byte("exact-hot-id-\x00\xff-01")
	hotID2 := []byte("exact-hot-id-\x00\xff-02")
	coldID := []byte("exact-cold-id-\x00\xfe-03")
	coldID2 := bytes.Repeat([]byte("z"), queue.MaxItemIDBytes)

	rHot1, err := tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr1, GroupID: gid1, ItemID: hotID, AtMS: now + 1, Payload: []byte("h1")})
	if err != nil {
		t.Fatalf("Enqueue hot1: %v", err)
	}
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr1, GroupID: gid1, ItemID: hotID2, AtMS: now + 2, Payload: []byte("h2")}); err != nil {
		t.Fatalf("Enqueue hot2: %v", err)
	}
	rCold1, err := tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr1, GroupID: gid1, ItemID: coldID, AtMS: now + 3, Payload: []byte("c1")})
	if err != nil {
		t.Fatalf("Enqueue cold1: %v", err)
	}
	rCold2, err := tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr1, GroupID: gid1, ItemID: coldID2, AtMS: now + 4, Payload: []byte("c2")})
	if err != nil {
		t.Fatalf("Enqueue cold2: %v", err)
	}
	if _, wrote, err := tbl.SpillAndCheckpoint(ctx, log.LastLSN()); err != nil || !wrote {
		t.Fatalf("SpillAndCheckpoint: wrote=%v err=%v", wrote, err)
	}

	// Verify GetItem, InspectItem, and exact duplicate Enqueue rejection for both hot and cold.
	for _, tc := range []struct {
		name string
		raw  []byte
		key  queue.ItemKey
		loc  queue.ItemLocation
	}{
		{"hot", hotID, rHot1.ItemIDHash, queue.ItemLocHot},
		{"cold-binary", coldID, rCold1.ItemIDHash, queue.ItemLocCold},
		{"cold-max-len", coldID2, rCold2.ItemIDHash, queue.ItemLocCold},
	} {
		got, err := tbl.GetItem(ctx, tc.key)
		if err != nil {
			t.Fatalf("GetItem(%s): %v", tc.name, err)
		}
		if !bytes.Equal(got.ItemID, tc.raw) || got.ItemIDHash != tc.key || got.Location != tc.loc {
			t.Fatalf("GetItem(%s) mismatch: got id=%x loc=%v want id=%x loc=%v",
				tc.name, got.ItemID, got.Location, tc.raw, tc.loc)
		}

		insp, err := tbl.InspectItem(ctx, tc.key)
		if err != nil {
			t.Fatalf("InspectItem(%s): %v", tc.name, err)
		}
		if !bytes.Equal(insp.Item.ItemID, tc.raw) || insp.Item.ItemIDHash != tc.key || insp.Item.Location != tc.loc {
			t.Fatalf("InspectItem(%s) mismatch: got id=%x loc=%v", tc.name, insp.Item.ItemID, insp.Item.Location)
		}

		dupResp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr2,
			GroupID: gid2,
			ItemID:  tc.raw,
			AtMS:    now + 100,
			Payload: []byte("dup"),
		})
		if !errors.Is(err, queue.ErrDuplicateItem) || dupResp.ExistingGroupID != gid1 {
			t.Fatalf("duplicate Enqueue(%s): resp=%+v err=%v, want ErrDuplicateItem + gid1",
				tc.name, dupResp, err)
		}
	}

	// 3. Verify decodeMutation rejects mismatched ItemIDHash != HashItemID(ItemID),
	// and verify the apply-time exact ItemID []byte guard prevents false dedup on
	// a synthetic 128-bit hash collision in BOTH hot DRAM (PackedItemIDMatches)
	// and cold (PebbleColdIndex).
	badPayload := AppendMutations(nil, []Mutation{{
		Op:         OpEnqueue,
		Pointer:    ptr2,
		ItemIDHash: rHot1.ItemIDHash,
		GroupID:    gid2,
		AtMS:       now + 10,
		NowMS:      now,
		ItemID:     []byte("mismatched-hash-raw-id"),
		Payload:    []byte("bad"),
	}})
	if _, err := DecodeMutations(nil, badPayload); !errors.Is(err, ErrBadPayload) {
		t.Fatalf("DecodeMutations with mismatched ItemIDHash: got err=%v, want ErrBadPayload", err)
	}

	applySynthetic := func(mut Mutation) (applyOutcome, int64) {
		t.Helper()
		var out applyOutcome
		coldCache, rErr := tbl.resolveApplyColdOffLock([]queue.ItemKey{mut.ItemIDHash}, nil, nil)
		if rErr != nil {
			t.Fatalf("resolveApplyColdOffLock: %v", rErr)
		}
		tbl.cmu.Lock()
		nextLSN := tbl.appliedLSN.Load() + 1
		err := tbl.applyEnqueueLocked(nextLSN, &mut, nil, &out, 0, nil, &coldCache)
		if err == nil {
			tbl.appliedLSN.Store(nextLSN)
		}
		tbl.unlockCommit()
		if err != nil {
			t.Fatalf("applyEnqueueLocked(%d): %v", nextLSN, err)
		}
		return out, tbl.Stats().BacklogSize
	}

	baseBacklog := tbl.Stats().BacklogSize
	// Exact same ItemKey + exact same ItemID on hot -> rejected with ErrDuplicateItem.
	outHotDup, gotHotDup := applySynthetic(Mutation{
		Op:         OpEnqueue,
		Pointer:    ptr2,
		ItemIDHash: rHot1.ItemIDHash,
		GroupID:    gid2,
		AtMS:       now + 10,
		NowMS:      now,
		ItemID:     hotID,
		Payload:    []byte("dup-hot"),
	})
	if !errors.Is(outHotDup.err, queue.ErrDuplicateItem) || outHotDup.existingGroupID != gid1 || gotHotDup != baseBacklog {
		t.Fatalf("exact hot duplicate was not rejected: out=%+v backlog=%d want %d", outHotDup, gotHotDup, baseBacklog)
	}
	// Exact same ItemKey + DIFFERENT ItemID on hot -> accepted (exact ItemID check distinguishes them!).
	outHotCol, gotHotCol := applySynthetic(Mutation{
		Op:         OpEnqueue,
		Pointer:    ptr2,
		ItemIDHash: rHot1.ItemIDHash,
		GroupID:    gid2,
		AtMS:       now + 11,
		NowMS:      now,
		ItemID:     []byte("synthetic-collision-hot-different-bytes"),
		Payload:    []byte("collided-hot"),
	})
	if outHotCol.err != nil || gotHotCol != baseBacklog+1 {
		t.Fatalf("hot synthetic collision with distinct ItemID was falsely dropped: out=%+v backlog=%d want %d",
			outHotCol, gotHotCol, baseBacklog+1)
	}

	baseBacklog = tbl.Stats().BacklogSize
	// Exact same ItemKey + exact same ItemID on cold (PebbleColdIndex) -> rejected with ErrDuplicateItem.
	outColdDup, gotColdDup := applySynthetic(Mutation{
		Op:         OpEnqueue,
		Pointer:    ptr2,
		ItemIDHash: rCold1.ItemIDHash,
		GroupID:    gid2,
		AtMS:       now + 12,
		NowMS:      now,
		ItemID:     coldID,
		Payload:    []byte("dup-cold"),
	})
	if !errors.Is(outColdDup.err, queue.ErrDuplicateItem) || outColdDup.existingGroupID != gid1 || gotColdDup != baseBacklog {
		t.Fatalf("exact cold duplicate was not rejected: out=%+v backlog=%d want %d", outColdDup, gotColdDup, baseBacklog)
	}
	// Exact same ItemKey + DIFFERENT ItemID on cold (PebbleColdIndex) -> accepted!
	outColdCol, gotColdCol := applySynthetic(Mutation{
		Op:         OpEnqueue,
		Pointer:    ptr2,
		ItemIDHash: rCold1.ItemIDHash,
		GroupID:    gid2,
		AtMS:       now + 13,
		NowMS:      now,
		ItemID:     []byte("synthetic-collision-cold-different-bytes"),
		Payload:    []byte("collided-cold"),
	})
	if outColdCol.err != nil || gotColdCol != baseBacklog+1 {
		t.Fatalf("cold synthetic collision with distinct ItemID was falsely dropped: out=%+v backlog=%d want %d",
			outColdCol, gotColdCol, baseBacklog+1)
	}
}

// TestScale_PointerHash128Bit verifies that PointerKey.PointerHash() produces
// full 128-bit xxh3.Hash128 identity (both upper and lower 64 bits non-zero,
// distinct from 64-bit truncation) and preserves full 128-bit fidelity through
// comparison, PointerTombstone checkpoints, and PebbleColdIndex.
func TestScale_PointerHash128Bit(t *testing.T) {
	samplePtrs := []queue.PointerKey{
		perfTestPtr(1, 1, 1, 100, 1),
		perfTestPtr(2, 3, 4, 200, 0xdeadbeefcafebabe),
		makePtr(7, 42, 0x123456789abcdef0),
		makePtr(255, math.MaxUint64, math.MaxUint64-1),
	}
	seen := make(map[coldqueue.PointerHash]queue.PointerKey, len(samplePtrs))
	for _, p := range samplePtrs {
		got := p.PointerHash()
		var buf [queue.PointerKeyWireLen]byte
		p.EncodeCanonical(&buf)
		want128 := xxh3.Hash128(buf[:])
		var want coldqueue.PointerHash
		binary.BigEndian.PutUint64(want[0:8], want128.Hi)
		binary.BigEndian.PutUint64(want[8:16], want128.Lo)
		if len(got) != 16 || got != want {
			t.Fatalf("PointerKey.PointerHash() = %x, want xxh3.Hash128 %x", got, want)
		}
		if got.IsZero() {
			t.Fatalf("PointerKey.PointerHash() unexpectedly zero")
		}
		hi := binary.BigEndian.Uint64(got[0:8])
		lo := binary.BigEndian.Uint64(got[8:16])
		if hi == 0 || lo == 0 {
			t.Fatalf("PointerKey.PointerHash() unexpectedly zero-padded in 64-bit half: hi=%x lo=%x", hi, lo)
		}
		if got == coldqueue.PointerHashFromUint64(lo) {
			t.Fatalf("PointerKey.PointerHash() collapsed to low 64-bit truncation")
		}
		if got == coldqueue.PointerHashFromUint64(p.RouteHash()) {
			t.Fatalf("PointerKey.PointerHash() collapsed to 64-bit RouteHash")
		}
		if prev, dup := seen[got]; dup {
			t.Fatalf("distinct PointerKeys collided on 128-bit PointerHash %s: %+v vs %+v", got, prev, p)
		}
		seen[got] = p
	}

	// Two synthetic 128-bit PointerHashes sharing identical low 64 bits MUST compare distinct.
	var pLowSameA, pLowSameB coldqueue.PointerHash
	binary.BigEndian.PutUint64(pLowSameA[0:8], 0x1111111111111111)
	binary.BigEndian.PutUint64(pLowSameA[8:16], 0xdeadbeefcafebabe)
	binary.BigEndian.PutUint64(pLowSameB[0:8], 0x2222222222222222)
	binary.BigEndian.PutUint64(pLowSameB[8:16], 0xdeadbeefcafebabe)
	if pLowSameA == pLowSameB || pLowSameA.Compare(pLowSameB) >= 0 || !pLowSameA.Less(pLowSameB) {
		t.Fatalf("128-bit PointerHashes differing only in upper 64 bits failed distinct ordering: a=%s b=%s",
			pLowSameA, pLowSameB)
	}

	// Verify full 128-bit PointerHash round-trips through checkpoint PointerTombs
	// without losing the upper 64 bits.
	snap := &ckptSnapshot{
		NextLeaseToken: 1,
		PointerTombs: []PointerTombstone{
			{Key: pLowSameA, CancelLSN: 11, Epoch: 1},
			{Key: pLowSameB, CancelLSN: 22, Epoch: 2},
		},
	}
	raw := encodeCheckpointPayload(snap)
	dec, err := decodeCheckpointPayload(raw)
	if err != nil {
		t.Fatalf("decodeCheckpointPayload(128-bit PointerTombs): %v", err)
	}
	if len(dec.PointerTombs) != 2 || dec.PointerTombs[0].Key != pLowSameA || dec.PointerTombs[1].Key != pLowSameB {
		t.Fatalf("128-bit PointerTombs checkpoint round-trip mismatch: got %+v", dec.PointerTombs)
	}

	// Verify full 128-bit PointerHash round-trips through PebbleColdIndex ('i' and 'g' values).
	cache := pebble.NewCache(2 << 20)
	defer cache.Unref()
	coldIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/scale-ptrhash-coldidx",
		FS:            vfs.NewMem(),
		Cache:         cache,
		MemTableBytes: 1 << 20,
	})
	if err != nil {
		t.Fatalf("OpenPebbleColdIndex: %v", err)
	}
	defer func() { _ = coldIdx.Close() }()

	gid := makeGroupIDWithTS(1_700_000_000_000, 1)
	eA := ColdIndexEntry{
		ItemIDHash:  queue.HashItemID([]byte("ptrhash-a")),
		GroupID:     gid,
		PointerHash: pLowSameA,
		AtMS:        1_700_000_000_001,
		EnqueueLSN:  1,
		MutLSN:      1,
		ItemID:      []byte("ptrhash-a"),
	}
	eB := ColdIndexEntry{
		ItemIDHash:  queue.HashItemID([]byte("ptrhash-b")),
		GroupID:     gid,
		PointerHash: pLowSameB,
		AtMS:        1_700_000_000_002,
		EnqueueLSN:  2,
		MutLSN:      2,
		ItemID:      []byte("ptrhash-b"),
	}
	if err := coldIdx.PutBatch(1, []ColdIndexEntry{eA, eB}); err != nil {
		t.Fatalf("PutBatch: %v", err)
	}
	gotA, okA, err := coldIdx.GetItem(eA.ItemIDHash, 1, nil)
	if err != nil || !okA || gotA.PointerHash != pLowSameA {
		t.Fatalf("GetItem(eA): ok=%v err=%v ptr=%s want %s", okA, err, gotA.PointerHash, pLowSameA)
	}
	gotB, okB, err := coldIdx.GetItem(eB.ItemIDHash, 1, nil)
	if err != nil || !okB || gotB.PointerHash != pLowSameB {
		t.Fatalf("GetItem(eB): ok=%v err=%v ptr=%s want %s", okB, err, gotB.PointerHash, pLowSameB)
	}
	byGrp, err := coldIdx.ItemsByGroup(gid, 1, nil)
	if err != nil || len(byGrp) != 2 {
		t.Fatalf("ItemsByGroup: len=%d err=%v", len(byGrp), err)
	}
	grpPtrs := map[queue.ItemKey]coldqueue.PointerHash{}
	for _, g := range byGrp {
		grpPtrs[g.ItemIDHash] = g.PointerHash
	}
	if grpPtrs[eA.ItemIDHash] != pLowSameA || grpPtrs[eB.ItemIDHash] != pLowSameB {
		t.Fatalf("ItemsByGroup 128-bit PointerHash mismatch: got %+v", grpPtrs)
	}
}

// TestAdversarial_UnscrubbedDropLSNPersistsAcrossRestart proves that dropping
// a pointer residing in a staging or shared 0x11 slab (where blocksFreed == 0)
// still raises unscrubbedDropLSN, persists unscrubbedDropLSN across 0x13
// checkpoint + restart, prevents GCTombstones from prematurely dropping the
// pointer tombstone before ColdIndex is scrubbed, and never resurrects canceled
// items in ColdIndex.
func TestAdversarial_UnscrubbedDropLSNPersistsAcrossRestart(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
	coldFS := sim.NewSimFS(sim.NewRand(9701))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)

	coldOpts := coldqueue.Options{
		FS:                    coldFS,
		Clock:                 clk,
		SyncIO:                false,
		PromoteThresholdBytes: 64 << 10, // keep small pointers in shared 0x11 / staging slabs (blocksFreed == 0)
		MaxStagingBytes:       1 << 20,
	}
	cold, err := coldqueue.Open(coldOpts)
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}

	idxMemFS := vfs.NewMem()
	const idxDir = "/adv-unscrubbed-coldidx"
	cache := pebble.NewCache(4 << 20)
	defer cache.Unref()
	coldIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           idxDir,
		FS:            idxMemFS,
		Cache:         cache,
		MemTableBytes: 2 << 20,
	})
	if err != nil {
		_ = cold.Close()
		t.Fatalf("OpenPebbleColdIndex: %v", err)
	}

	const vshard coldqueue.VShardID = 21
	log := NewLocalLog()
	log.AutoCommit = true
	log.AutoPersist = true
	tbl, err := NewTable(TableOptions{
		VShard:                 vshard,
		Log:                    log,
		Clock:                  clk,
		Cold:                   cold,
		ColdIndex:              coldIdx,
		MaxKHot:                1,
		MinKHot:                1,
		DisableShallowColdFIFO: true,
	})
	if err != nil {
		_ = coldIdx.Close()
		_ = cold.Close()
		t.Fatalf("NewTable: %v", err)
	}
	log.BindTable(tbl)

	now := clk.NowMS()
	ptrA := perfTestPtr(21, 1, 1, 1, 1)
	ptrB := perfTestPtr(21, 1, 1, 1, 2)
	gidA := makeGroupIDWithTS(now, 101)
	gidB := makeGroupIDWithTS(now, 102)

	var coldKeysA []queue.ItemKey
	for i := 0; i < 6; i++ {
		idA := fmt.Sprintf("unscrub-A-%d", i)
		rA, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrA,
			GroupID: gidA,
			ItemID:  []byte(idA),
			AtMS:    now + int64(i+1),
			Payload: []byte("small-shared-slab-A"),
		})
		if err != nil {
			t.Fatalf("Enqueue A %d: %v", i, err)
		}
		if i > 0 {
			coldKeysA = append(coldKeysA, rA.ItemIDHash)
		}
		idB := fmt.Sprintf("unscrub-B-%d", i)
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrB,
			GroupID: gidB,
			ItemID:  []byte(idB),
			AtMS:    now + int64(i+1),
			Payload: []byte("small-shared-slab-B"),
		}); err != nil {
			t.Fatalf("Enqueue B %d: %v", i, err)
		}
	}

	if _, wrote, err := tbl.SpillAndCheckpoint(ctx, tbl.appliedLSN.Load()); err != nil || !wrote {
		t.Fatalf("SpillAndCheckpoint(1): wrote=%v err=%v", wrote, err)
	}
	// CancelPointer on ptrA drops its FIFO inside the shared 0x11 slab (blocksFreed == 0).
	if err := tbl.CancelPointer(ctx, ptrA); err != nil {
		t.Fatalf("CancelPointer(ptrA): %v", err)
	}
	dropLSNBefore := tbl.unscrubbedDropLSN.Load()
	if dropLSNBefore == 0 {
		t.Fatal("expected unscrubbedDropLSN > 0 after CancelPointer in shared 0x11 slab (blocksFreed == 0)")
	}
	ckpt1, wrote, err := tbl.SpillAndCheckpoint(ctx, tbl.appliedLSN.Load())
	if err != nil || !wrote {
		t.Fatalf("SpillAndCheckpoint(2): wrote=%v err=%v", wrote, err)
	}

	// Restart from checkpoint + coldqueue + PebbleColdIndex.
	_ = tbl.Close()
	_ = cold.Close()
	_ = coldIdx.Close()

	cold2, err := coldqueue.Open(coldOpts)
	if err != nil {
		t.Fatalf("reopen coldqueue: %v", err)
	}
	defer func() { _ = cold2.Close() }()
	if err := cold2.Recover(ctx); err != nil {
		t.Fatalf("cold2.Recover: %v", err)
	}
	recCkpt, ok := cold2.LatestCheckpoint(vshard)
	if !ok || recCkpt.CheckpointLSN != ckpt1.CheckpointLSN {
		t.Fatalf("recovered checkpoint mismatch: ok=%v got=%d want=%d", ok, recCkpt.CheckpointLSN, ckpt1.CheckpointLSN)
	}
	coldIdx2, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           idxDir,
		FS:            idxMemFS,
		Cache:         cache,
		MemTableBytes: 2 << 20,
	})
	if err != nil {
		t.Fatalf("reopen PebbleColdIndex: %v", err)
	}
	defer func() { _ = coldIdx2.Close() }()

	log2 := NewLocalLog()
	log2.AutoCommit = true
	log2.AutoPersist = true
	log2.SetBaseLSN(recCkpt.CheckpointLSN)
	tbl2, err := NewTable(TableOptions{
		VShard:    vshard,
		Log:       log2,
		Clock:     clk,
		Cold:      cold2,
		ColdIndex: coldIdx2,
		MaxKHot:   1,
		MinKHot:   1,
	})
	if err != nil {
		t.Fatalf("NewTable(2): %v", err)
	}
	defer func() { _ = tbl2.Close() }()
	log2.BindTable(tbl2)
	if err := tbl2.RestoreFromCheckpoint(recCkpt); err != nil {
		t.Fatalf("RestoreFromCheckpoint: %v", err)
	}

	if got := tbl2.unscrubbedDropLSN.Load(); got != dropLSNBefore {
		t.Fatalf("unscrubbedDropLSN lost across restart: got=%d want=%d", got, dropLSNBefore)
	}

	// GCTombstones while ptrB still contains live cold items MUST preserve ptrA's
	// pointer tombstone so ptrA's unscrubbed ColdIndex records cannot resurrect!
	_ = tbl2.GCTombstones(0, recCkpt.CheckpointLSN+100, 0)
	if _, _, ptrTombs, _, _ := tbl2.tombstones.Counts(); ptrTombs == 0 {
		t.Fatal("pointer tombstone was prematurely GC'd while unscrubbedDropLSN > 0 after restart")
	}
	for _, k := range coldKeysA {
		if _, err := tbl2.GetItem(ctx, k); !errors.Is(err, queue.ErrNotFound) {
			t.Fatalf("canceled ptrA cold item resurrected in ColdIndex after restart+GC: err=%v", err)
		}
	}
	if grp, err := tbl2.ItemsByGroup(ctx, gidA); err != nil || len(grp.Items) != 0 {
		t.Fatalf("canceled ptrA group resurrected in ItemsByGroup: len=%d err=%v", len(grp.Items), err)
	}

	// Drain ptrB so cold becomes completely empty, checkpoint, and verify
	// MaintainCold clears unscrubbedDropLSN via coldIdxAborted and GCs the
	// pointer tombstone WITHOUT resurrecting ptrA's items in ColdIndex.
	clk.Advance(time.Minute)
	for {
		resp, err := tbl2.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrB, MaxItems: 16, LeaseTTLMS: 30_000})
		if err != nil {
			t.Fatalf("ClaimBatch(ptrB): %v", err)
		}
		if len(resp.Items) == 0 {
			break
		}
		for _, it := range resp.Items {
			if err := tbl2.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
				t.Fatalf("AckLease(ptrB): %v", err)
			}
		}
	}
	if _, wrote, err := tbl2.SpillAndCheckpoint(ctx, tbl2.appliedLSN.Load()); err != nil || !wrote {
		t.Fatalf("SpillAndCheckpoint(empty): wrote=%v err=%v", wrote, err)
	}
	if _, err := tbl2.MaintainCold(ctx, clk.NowMS(), tbl2.appliedLSN.Load()+10, 0); err != nil {
		t.Fatalf("MaintainCold(empty): %v", err)
	}
	if got := tbl2.unscrubbedDropLSN.Load(); got != 0 {
		t.Fatalf("expected unscrubbedDropLSN cleared when cold empty, got %d", got)
	}
	for _, k := range coldKeysA {
		if _, err := tbl2.GetItem(ctx, k); !errors.Is(err, queue.ErrNotFound) {
			t.Fatalf("canceled ptrA item resurrected after unscrubbedDropLSN clear: err=%v", err)
		}
	}
}

// TestAdversarial_MaintainColdRespectsPersistedCommitLSN proves that
// MaintainCold NEVER physically trims or drops cold items for unpersisted
// CancelItem or CancelPointer mutations (LSN > persistedCommitLSN), and cleans
// them up cleanly once persistedCommitLSN advances past them.
func TestAdversarial_MaintainColdRespectsPersistedCommitLSN(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC))
	coldFS := sim.NewSimFS(sim.NewRand(9702))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)

	cold, err := coldqueue.Open(coldqueue.Options{
		FS:                    coldFS,
		Clock:                 clk,
		SyncIO:                false,
		PromoteThresholdBytes: 64 << 10,
		MaxStagingBytes:       1 << 20,
	})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = cold.Close() }()

	cache := pebble.NewCache(4 << 20)
	defer cache.Unref()
	coldIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/adv-persisted-maint-coldidx",
		FS:            vfs.NewMem(),
		Cache:         cache,
		MemTableBytes: 2 << 20,
	})
	if err != nil {
		t.Fatalf("OpenPebbleColdIndex: %v", err)
	}
	defer func() { _ = coldIdx.Close() }()

	log := NewLocalLog()
	log.AutoCommit = true
	log.AutoPersist = false // control persistedCommitLSN explicitly
	tbl, err := NewTable(TableOptions{
		VShard:                 22,
		Log:                    log,
		Clock:                  clk,
		Cold:                   cold,
		ColdIndex:              coldIdx,
		MaxKHot:                1,
		MinKHot:                1,
		DisableShallowColdFIFO: true,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	now := clk.NowMS()
	ptrItem := perfTestPtr(22, 1, 1, 2, 1)
	ptrPtr := perfTestPtr(22, 1, 1, 2, 2)
	gid1 := makeGroupIDWithTS(now, 201)
	gid2 := makeGroupIDWithTS(now, 202)

	var coldKeysItem []queue.ItemKey
	for i := 0; i < 6; i++ {
		r1, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrItem,
			GroupID: gid1,
			ItemID:  []byte(fmt.Sprintf("pm-item-%d", i)),
			AtMS:    now + int64(i+1),
			Payload: []byte("pm-payload-1"),
		})
		if err != nil {
			t.Fatalf("Enqueue ptrItem %d: %v", i, err)
		}
		if i > 0 {
			coldKeysItem = append(coldKeysItem, r1.ItemIDHash)
		}
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrPtr,
			GroupID: gid2,
			ItemID:  []byte(fmt.Sprintf("pm-ptr-%d", i)),
			AtMS:    now + int64(i+1),
			Payload: []byte("pm-payload-2"),
		}); err != nil {
			t.Fatalf("Enqueue ptrPtr %d: %v", i, err)
		}
	}

	baseLSN := tbl.Stats().AppliedLSN
	if _, wrote, err := tbl.SpillAndCheckpoint(ctx, baseLSN); err != nil || !wrote {
		t.Fatalf("SpillAndCheckpoint(base): wrote=%v err=%v", wrote, err)
	}
	liveBeforeCancel := cold.Stats().LiveItems
	if liveBeforeCancel != 10 {
		t.Fatalf("expected 10 cold items before unpersisted cancels, got %d", liveBeforeCancel)
	}

	// Apply CancelItem (for all cold items on ptrItem) and CancelPointer (on ptrPtr)
	// WITHOUT advancing persistedCommitLSN past baseLSN!
	for _, k := range coldKeysItem {
		if err := tbl.CancelItem(ctx, queue.CancelItemReq{Pointer: ptrItem, ItemIDHash: k, GroupID: gid1}); err != nil {
			t.Fatalf("CancelItem: %v", err)
		}
	}
	if err := tbl.CancelPointer(ctx, ptrPtr); err != nil {
		t.Fatalf("CancelPointer: %v", err)
	}
	if tbl.Stats().AppliedLSN <= baseLSN || tbl.Stats().PersistedCommitLSN != baseLSN {
		t.Fatalf("expected AppliedLSN > baseLSN == PersistedCommitLSN, got applied=%d persisted=%d base=%d",
			tbl.Stats().AppliedLSN, tbl.Stats().PersistedCommitLSN, baseLSN)
	}

	// MaintainCold MUST NOT physically trim or drop ANY cold item while cancels
	// are unpersisted (> persistedCommitLSN)!
	for round := 0; round < 4; round++ {
		ms, err := tbl.MaintainCold(ctx, clk.NowMS(), 0, 0)
		if err != nil {
			t.Fatalf("MaintainCold(unpersisted round %d): %v", round, err)
		}
		if ms.FIFOItemsTrimmed != 0 || ms.WheelItemsTrimmed != 0 || ms.BlocksFreed != 0 {
			t.Fatalf("MaintainCold prematurely reclaimed unpersisted cancel (round %d): %+v", round, ms)
		}
	}
	if got := cold.Stats().LiveItems; got != liveBeforeCancel {
		t.Fatalf("cold.LiveItems dropped from %d to %d despite unpersisted cancels", liveBeforeCancel, got)
	}

	// Once persistedCommitLSN advances past the cancels, MaintainCold reclaims
	// both ptrItem's canceled cold items and ptrPtr's dropped FIFO cleanly.
	tbl.SetPersistedCommitLSN(tbl.Stats().AppliedLSN)
	for round := 0; round < 8; round++ {
		if _, err := tbl.MaintainCold(ctx, clk.NowMS(), 0, 0); err != nil {
			t.Fatalf("MaintainCold(persisted round %d): %v", round, err)
		}
		if cold.Stats().LiveItems == 0 {
			break
		}
	}
	if got := cold.Stats().LiveItems; got != 0 {
		t.Fatalf("expected cold.LiveItems == 0 after persisting cancels + MaintainCold, got %d", got)
	}
}

// TestAdversarial_TableCloseConcurrentReadsNoPanic stresses Table.Close()
// racing concurrent GetItem, ItemsByGroup, InspectItem, PeekPointer, and Stats
// under -race -tags lockrank to guarantee zero use-after-unmap panics.
func TestAdversarial_TableCloseConcurrentReadsNoPanic(t *testing.T) {
	ctx := context.Background()
	for iter := 0; iter < 5; iter++ {
		clk := sim.NewSimClock(time.Date(2026, 9, 3, 0, 0, 0, 0, time.UTC))
		coldFS := sim.NewSimFS(sim.NewRand(uint64(9703 + iter)))
		coldFS.SetRequireAlignedIO(coldqueue.PageSize)

		cold, err := coldqueue.Open(coldqueue.Options{
			FS:                    coldFS,
			Clock:                 clk,
			SyncIO:                false,
			PromoteThresholdBytes: 64 << 10,
			MaxStagingBytes:       1 << 20,
		})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}

		log := NewLocalLog()
		log.AutoCommit = true
		log.AutoPersist = true
		tbl, err := NewTable(TableOptions{
			VShard:  coldqueue.VShardID(23 + iter),
			Log:     log,
			Clock:   clk,
			Cold:    cold,
			MaxKHot: 2,
			MinKHot: 2,
		})
		if err != nil {
			_ = cold.Close()
			t.Fatalf("NewTable: %v", err)
		}
		log.BindTable(tbl)

		now := clk.NowMS()
		ptr := perfTestPtr(uint64(23+iter), 1, 1, 3, 1)
		gid := makeGroupIDWithTS(now, uint64(300+iter))
		keys := make([]queue.ItemKey, 0, 12)
		for i := 0; i < 12; i++ {
			r, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				GroupID: gid,
				ItemID:  []byte(fmt.Sprintf("close-race-%d-%d", iter, i)),
				AtMS:    now + int64(i+1),
				Payload: []byte("close-race-payload"),
			})
			if err != nil {
				t.Fatalf("Enqueue: %v", err)
			}
			keys = append(keys, r.ItemIDHash)
		}
		// Install a tombstone so tombstoneStore tables are non-empty during Close.
		_ = tbl.CancelItem(ctx, queue.CancelItemReq{Pointer: ptr, ItemIDHash: keys[0], GroupID: gid})

		start := make(chan struct{})
		var wg sync.WaitGroup
		for g := 0; g < 6; g++ {
			wg.Add(1)
			go func(worker int) {
				defer wg.Done()
				<-start
				for step := 0; step < 80; step++ {
					k := keys[(worker+step)%len(keys)]
					_, _ = tbl.GetItem(ctx, k)
					_, _ = tbl.ItemsByGroup(ctx, gid)
					_, _ = tbl.InspectItem(ctx, k)
					_, _ = tbl.PeekPointer(ctx, queue.PeekPointerReq{Pointer: ptr, MaxItems: 16})
					_ = tbl.Stats()
				}
			}(g)
		}

		close(start)
		time.Sleep(time.Millisecond)
		if err := tbl.Close(); err != nil {
			t.Fatalf("tbl.Close: %v", err)
		}
		if err := tbl.Close(); err != nil {
			t.Fatalf("second tbl.Close: %v", err)
		}
		wg.Wait()
		_ = cold.Close()
	}
}

// TestAdversarial_MutateDeleteConcurrentSpillNoResurrection hammers
// MutateItemByID(Delete: true) concurrently with maybeSpillPointer under
// -race -tags lockrank and verifies zero deleted items ever resurrect into
// cold storage or get claimed, while all non-deleted items drain exactly once
// with exact counter conservation.
func TestAdversarial_MutateDeleteConcurrentSpillNoResurrection(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 9, 4, 0, 0, 0, 0, time.UTC))
	coldFS := sim.NewSimFS(sim.NewRand(9704))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)

	cold, err := coldqueue.Open(coldqueue.Options{
		FS:                    coldFS,
		Clock:                 clk,
		SyncIO:                false,
		PromoteThresholdBytes: 64 << 10,
		MaxStagingBytes:       2 << 20,
	})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = cold.Close() }()

	cache := pebble.NewCache(4 << 20)
	defer cache.Unref()
	coldIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/adv-del-spill-coldidx",
		FS:            vfs.NewMem(),
		Cache:         cache,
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
		VShard:    24,
		Log:       log,
		Clock:     clk,
		Cold:      cold,
		ColdIndex: coldIdx,
		MaxKHot:   4,
		MinKHot:   4,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	now := clk.NowMS()
	ptr := perfTestPtr(24, 1, 1, 4, 1)
	gid := makeGroupIDWithTS(now, 401)

	const totalBatches = 8
	const perBatch = 40
	deletedSet := make(map[string]struct{})
	expectedLive := make(map[string]struct{})
	var mu sync.Mutex

	for batch := 0; batch < totalBatches; batch++ {
		type rec struct {
			id  string
			key queue.ItemKey
		}
		batchRecs := make([]rec, 0, perBatch)
		// temporarily pause AutoPersist while staging the batch so items build up
		// in HeadWindow before concurrent spill + delete race on them.
		log.AutoPersist = false
		for i := 0; i < perBatch; i++ {
			id := fmt.Sprintf("delrace-w%02d-i%02d", batch, i)
			r, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				GroupID: gid,
				ItemID:  []byte(id),
				AtMS:    now + int64(batch*1000+i+1),
				Payload: []byte("del-spill-race"),
			})
			if err != nil {
				t.Fatalf("Enqueue %s: %v", id, err)
			}
			batchRecs = append(batchRecs, rec{id: id, key: r.ItemIDHash})
		}
		log.AutoPersist = true
		tbl.SetPersistedCommitLSN(tbl.Stats().AppliedLSN)

		start := make(chan struct{})
		var wg sync.WaitGroup

		// 2 goroutines hammering spillPointerUpTo / maybeSpillPointer.
		for s := 0; s < 2; s++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				for k := 0; k < 25; k++ {
					tbl.maybeSpillPointer(ptr)
				}
			}()
		}

		// Delete every even-indexed item concurrently with spilling!
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for i := 0; i < len(batchRecs); i += 2 {
				r := batchRecs[i]
				if err := tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
					ItemIDHash: r.key,
					Delete:     true,
				}); err != nil {
					t.Errorf("MutateItemByID(Delete %s): %v", r.id, err)
					continue
				}
				mu.Lock()
				deletedSet[r.id] = struct{}{}
				mu.Unlock()
			}
		}()

		close(start)
		wg.Wait()

		for i := 1; i < len(batchRecs); i += 2 {
			expectedLive[batchRecs[i].id] = struct{}{}
		}
	}

	if t.Failed() {
		t.FailNow()
	}

	// Verify NO deleted item is visible via GetItem.
	for id := range deletedSet {
		if _, err := tbl.GetItem(ctx, queue.HashItemID([]byte(id))); !errors.Is(err, queue.ErrNotFound) {
			t.Fatalf("deleted item %s resurrected in GetItem: err=%v", id, err)
		}
	}

	// Drain all remaining items and verify zero deleted items are claimed and
	// every non-deleted item is claimed exactly once.
	clk.Advance(time.Minute)
	claimed := make(map[string]int, len(expectedLive))
	for {
		resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    ptr,
			MaxItems:   64,
			LeaseTTLMS: 30_000,
		})
		if err != nil {
			t.Fatalf("ClaimBatch: %v", err)
		}
		if len(resp.Items) == 0 {
			break
		}
		for _, it := range resp.Items {
			id := string(it.ItemID)
			if _, wasDeleted := deletedSet[id]; wasDeleted {
				t.Fatalf("deleted item %s resurrected and was claimed!", id)
			}
			claimed[id]++
			if err := tbl.AckLease(ctx, queue.AckLeaseReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: it.LeaseToken,
			}); err != nil {
				t.Fatalf("AckLease(%s): %v", id, err)
			}
		}
	}

	if len(claimed) != len(expectedLive) {
		t.Fatalf("claimed unique items=%d want %d", len(claimed), len(expectedLive))
	}
	for id := range expectedLive {
		if claimed[id] != 1 {
			t.Fatalf("expected item %s claimed once, got %d", id, claimed[id])
		}
	}

	// Reclaim any dead cold copies left behind by concurrent deletes and verify
	// exact counter conservation.
	for round := 0; round < 16; round++ {
		if _, err := tbl.MaintainCold(ctx, clk.NowMS(), 0, 0); err != nil {
			t.Fatalf("MaintainCold: %v", err)
		}
		if tbl.Stats().ColdItemCount == 0 && cold.Stats().LiveItems == 0 {
			break
		}
	}
	st := tbl.Stats()
	if st.BacklogSize != 0 || st.HotItemCount != 0 || st.ColdItemCount != 0 || st.InProgCount != 0 || cold.Stats().LiveItems != 0 {
		t.Fatalf("expected quiescent empty table+cold after delete/spill race, got stats=%+v coldLive=%d",
			st, cold.Stats().LiveItems)
	}
}
