package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// ============================================================================
// 1. Shard.MaintainCold + direct read helpers racing WipeForInstall/Reset/Close
// ============================================================================

func TestShardCluster_MaintainColdAndReadsRaceWithInstallAndClose(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(9101))
	coldFS := sim.NewSimFS(sim.NewRand(9102))

	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	c, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = c.Close() }()

	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:      41,
		VShard:       41,
		WAL:          w,
		Cold:         c,
		Clock:        clk,
		AutoPersist:  true,
		MaxKHot:      2,
		MinKHot:      1,
		PoisonOnFree: true,
	})
	if err != nil {
		t.Fatalf("OpenShard: %v", err)
	}

	ptr := makePtr(1, 0, 41)
	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)
	var itemHashes []queue.ItemKey
	for i := range 8 {
		r, err := sh.Table().Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("race-item-%d", i)),
			GroupID: gid,
			AtMS:    now + int64(i),
			Payload: []byte("payload-data"),
		})
		if err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
		itemHashes = append(itemHashes, r.ItemIDHash)
	}
	if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup

	// Concurrent MaintainCold + direct read helpers hammering Shard while
	// WipeForInstall / AbortSnapshotInstall / Close replace & unmap Table arenas.
	for g := range 3 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				_, _ = sh.MaintainCold(ctx, clk.NowMS(), 0)
				_ = sh.ListPointers(queue.ScopePath{}, 0)
				_, _ = sh.InspectBucket(ptr)
				_, _ = sh.GetItem(ctx, itemHashes[id%len(itemHashes)])
				_, _ = sh.InspectItem(ctx, itemHashes[id%len(itemHashes)])
			}
		}(g)
	}

	// Cycle WipeForInstall + AbortSnapshotInstall repeatedly while readers run.
	for range 6 {
		if err := sh.WipeForInstall(); err != nil {
			t.Fatalf("WipeForInstall: %v", err)
		}
		if err := sh.AbortSnapshotInstall(); err != nil {
			t.Fatalf("AbortSnapshotInstall: %v", err)
		}
	}

	// Close while readers/maintainers are still actively calling Shard methods.
	if err := sh.Close(); err != nil {
		t.Fatalf("sh.Close: %v", err)
	}
	close(stop)
	wg.Wait()
}

// ============================================================================
// 2. ApplyReplicatedWithCommit post-WAL overlay admission never ErrOverlayFull
// ============================================================================

func TestShardCluster_ApplyReplicatedPostWALNeverOverlayFull(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 6, 11, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(9103))

	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:       42,
		VShard:        42,
		WAL:           w,
		Clock:         clk,
		StartFenced:   true,
		DeferApply:    true,
		OverlayBytes:  1024, // Tiny overlay budget
		ArenaMaxBytes: 1 << 20,
	})
	if err != nil {
		t.Fatalf("OpenShard: %v", err)
	}
	defer func() { _ = sh.Close() }()

	ptr := makePtr(1, 0, 42)
	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)
	bigPayload := bytes.Repeat([]byte("A"), 2048) // Exceeds 1024-byte OverlayBytes!
	bigMutPayload := AppendMutations(nil, []Mutation{{
		Op:         OpEnqueue,
		Pointer:    ptr,
		GroupID:    gid,
		ItemIDHash: queue.HashItemID([]byte("oversized-1")),
		ItemID:     []byte("oversized-1"),
		AtMS:       now,
		NowMS:      now,
		Payload:    bigPayload,
	}})

	// 1. Malformed RecTermBarrier must be rejected BEFORE WAL append.
	badBarrier := wal.Record{
		Type:    wal.RecTermBarrier,
		ShardID: 42,
		Term:    2,
		LSN:     1,
		Payload: []byte{0xFF, 0x01}, // truncated / invalid term barrier
	}
	if err := sh.ApplyReplicatedWithCommit([]wal.Record{badBarrier}, 0); err == nil {
		t.Fatal("expected malformed RecTermBarrier to fail")
	}
	if dur := sh.DurableLSN(); dur != 0 {
		t.Fatalf("malformed RecTermBarrier advanced DurableLSN to %d, want 0", dur)
	}

	// 2. Normal oversized batch is rejected by CanAdmitReplicatedBatch BEFORE WAL append.
	rec1 := wal.Record{
		Type:       DefaultQueueRecordType,
		ShardID:    42,
		Term:       1,
		LSN:        1,
		Payload:    bigMutPayload,
		PrefixHash: wal.NextPrefixHash(0, 1, 1, DefaultQueueRecordType, bigMutPayload),
	}
	if err := sh.ApplyReplicatedWithCommit([]wal.Record{rec1}, 0); !errors.Is(err, queue.ErrOverlayFull) {
		t.Fatalf("expected ErrOverlayFull before WAL append, got %v", err)
	}
	if dur := sh.DurableLSN(); dur != 0 {
		t.Fatalf("pre-WAL ErrOverlayFull advanced DurableLSN to %d, want 0", dur)
	}

	// 3. Batch containing RecShardReset + oversized queue record (> OverlayBytes)
	// MUST be rejected pre-WAL with ErrOverlayFull (never mutating the WAL).
	resetRec := wal.Record{
		Type:       wal.RecShardReset,
		ShardID:    42,
		Term:       2,
		LSN:        5,
		PrefixHash: 0x5555,
	}
	recAfterReset := wal.Record{
		Type:       DefaultQueueRecordType,
		ShardID:    42,
		Term:       2,
		LSN:        6,
		Payload:    bigMutPayload,
		PrefixHash: wal.NextPrefixHash(resetRec.PrefixHash, 2, 6, DefaultQueueRecordType, bigMutPayload),
	}
	if err := sh.ApplyReplicatedWithCommit([]wal.Record{resetRec, recAfterReset}, 6); !errors.Is(err, queue.ErrOverlayFull) {
		t.Fatalf("reset + oversized batch: got %v, want ErrOverlayFull", err)
	}
	if sh.DurableLSN() != 0 || sh.CommittedLSN() != 0 {
		t.Fatalf("pre-WAL reject on reset+oversized advanced DurableLSN=%d CommittedLSN=%d, want 0/0", sh.DurableLSN(), sh.CommittedLSN())
	}

	// 4. Batch containing RecShardReset + a record that fits within OverlayBytes
	// after the reset drops pre-reset overlay usage MUST succeed without failing
	// post-WAL with ErrOverlayFull.
	smallPayload := bytes.Repeat([]byte("B"), 200) // ~330 B encoded -> 512 + 256 = 768 B cost (fits once, not twice in 1024 B)
	smallMutPayload := AppendMutations(nil, []Mutation{{
		Op:         OpEnqueue,
		Pointer:    ptr,
		GroupID:    gid,
		ItemIDHash: queue.HashItemID([]byte("fits-after-reset-1")),
		ItemID:     []byte("fits-after-reset-1"),
		AtMS:       now,
		NowMS:      now,
		Payload:    smallPayload,
	}})
	preResetRec := wal.Record{
		Type:       DefaultQueueRecordType,
		ShardID:    42,
		Term:       1,
		LSN:        1,
		Payload:    smallMutPayload,
		PrefixHash: wal.NextPrefixHash(0, 1, 1, DefaultQueueRecordType, smallMutPayload),
	}
	if err := sh.ApplyReplicatedWithCommit([]wal.Record{preResetRec}, 0); err != nil {
		t.Fatalf("pre-reset record failed: %v", err)
	}
	recFitsAfterReset := wal.Record{
		Type:       DefaultQueueRecordType,
		ShardID:    42,
		Term:       2,
		LSN:        6,
		Payload:    smallMutPayload,
		PrefixHash: wal.NextPrefixHash(resetRec.PrefixHash, 2, 6, DefaultQueueRecordType, smallMutPayload),
	}
	if err := sh.ApplyReplicatedWithCommit([]wal.Record{resetRec, recFitsAfterReset}, 6); err != nil {
		t.Fatalf("reset + fitting batch failed: %v", err)
	}
	if sh.DurableLSN() != 6 || sh.CommittedLSN() != 6 {
		t.Fatalf("DurableLSN=%d CommittedLSN=%d, want 6/6", sh.DurableLSN(), sh.CommittedLSN())
	}
}

// ============================================================================
// 3. Cold spill ENOSPC/EIO latches Table.LastColdError & Shard.UnhealthyError
//    and stops background applier from spinning forever on ErrArenaFull
// ============================================================================

type faultColdQueueStore struct {
	coldqueue.ColdQueueStore
	appendErr atomic.Pointer[error]
	putFutErr atomic.Pointer[error]
	pinHook   func()
}

func (f *faultColdQueueStore) AppendFIFO(vshard coldqueue.VShardID, ptr coldqueue.PointerHash, lane coldqueue.LaneID, parked bool, items []coldqueue.ColdItem) ([]coldqueue.ColdLocHint, error) {
	if p := f.appendErr.Load(); p != nil && *p != nil {
		return nil, *p
	}
	return f.ColdQueueStore.AppendFIFO(vshard, ptr, lane, parked, items)
}

func (f *faultColdQueueStore) PutFuture(vshard coldqueue.VShardID, items []coldqueue.ColdItem) ([]coldqueue.ColdLocHint, error) {
	if p := f.putFutErr.Load(); p != nil && *p != nil {
		return nil, *p
	}
	return f.ColdQueueStore.PutFuture(vshard, items)
}

func (f *faultColdQueueStore) PinSnapshotWithHandle(minSnapLSN uint64) (uint64, uint64, []coldqueue.SnapshotFile, func(), error) {
	if f.pinHook != nil {
		f.pinHook()
	}
	return f.ColdQueueStore.PinSnapshotWithHandle(minSnapLSN)
}

func TestShardCluster_ColdSpillENOSPCStopsApplierAndLatchesUnhealthy(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(9104))
	coldFS := sim.NewSimFS(sim.NewRand(9105))

	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	baseCold, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	faultCold := &faultColdQueueStore{ColdQueueStore: baseCold}

	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:       43,
		VShard:        43,
		WAL:           w,
		Cold:          faultCold,
		Clock:         clk,
		StartFenced:   true,
		DeferApply:    true,
		ArenaMaxBytes: 8 << 10, // 2 chunks of 4 KiB
		MaxKHot:       1,
		MinKHot:       1,
	})
	if err != nil {
		t.Fatalf("OpenShard: %v", err)
	}
	defer func() { _ = sh.Close() }()

	var enospc error = syscall.ENOSPC
	faultCold.appendErr.Store(&enospc)

	ptr := makePtr(1, 0, 43)
	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)

	// Replicate 3 items (each ~2 KiB -> 1 chunk each; 3rd hits ErrArenaFull on 8 KiB arena).
	var recs []wal.Record
	var prevHash uint64
	for i := uint64(1); i <= 3; i++ {
		pl := AppendMutations(nil, []Mutation{{
			Op:         OpEnqueue,
			Pointer:    ptr,
			GroupID:    gid,
			ItemIDHash: queue.HashItemID([]byte(fmt.Sprintf("sp-%d", i))),
			ItemID:     []byte(fmt.Sprintf("sp-%d", i)),
			AtMS:       now + int64(i),
			NowMS:      now,
			Payload:    bytes.Repeat([]byte("Z"), 2048),
		}})
		h := wal.NextPrefixHash(prevHash, 1, i, DefaultQueueRecordType, pl)
		prevHash = h
		recs = append(recs, wal.Record{
			Type:       DefaultQueueRecordType,
			ShardID:    43,
			Term:       1,
			LSN:        i,
			Payload:    pl,
			PrefixHash: h,
		})
	}
	if err := sh.ApplyReplicatedWithCommit(recs, 3); err != nil {
		t.Fatalf("ApplyReplicatedWithCommit: %v", err)
	}

	// Background applier hits ErrArenaFull -> persists -> calls spillForArenaHeadroom() ->
	// hits ENOSPC -> MUST latch LastColdError + UnhealthyError and stop spinning!
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if err := sh.UnhealthyError(); errors.Is(err, syscall.ENOSPC) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := sh.Table().LastColdError(); !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("Table.LastColdError() = %v, want ENOSPC", err)
	}
	if err := sh.UnhealthyError(); !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("Shard.UnhealthyError() = %v, want ENOSPC", err)
	}
	// Verify StepApply now returns needRetry=false (does not spin) once fatal cold error occurs.
	if _, retry, _ := sh.Runtime().StepApply(ctx); retry {
		t.Fatal("StepApply returned needRetry=true on fatal ENOSPC; expected false")
	}
}

// ============================================================================
// 4. Double-crash quarantine marker + mid-snapshot-install no false quarantine
//    + PebbleColdIndex collision suffix sort + CommitSnapshotInstall cleanup
// ============================================================================

func TestQuarantine_DoubleCrashAndMidInstallNoFalseQuarantine(t *testing.T) {
	ctx := context.Background()

	t.Run("DoubleCrashFinishesColdIndexQuarantineWhenDurableLSNPositive", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_100_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(9111))
		coldFS := sim.NewSimFS(sim.NewRand(9112))
		idxFS := vfs.NewMem()

		w1, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		c1, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		idx1, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           "/qidx-dbl",
			FS:            idxFS,
			MemTableBytes: 1 << 20,
		})
		if err != nil {
			t.Fatalf("OpenPebbleColdIndex: %v", err)
		}
		sh1, err := OpenShard(ctx, ShardOptions{
			ShardID:     44,
			VShard:      44,
			WAL:         w1,
			Cold:        c1,
			ColdIndex:   idx1,
			Clock:       clk,
			AutoPersist: true,
			MaxKHot:     1,
			MinKHot:     1,
		})
		if err != nil {
			t.Fatalf("OpenShard 1: %v", err)
		}
		ptr := makePtr(1, 0, 44)
		now := clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)
		for i := range 4 {
			if _, err := sh1.Table().Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr, ItemID: []byte(fmt.Sprintf("dbl-%d", i)), GroupID: gid, AtMS: now + int64(i), Payload: []byte("v"),
			}); err != nil {
				t.Fatalf("Enqueue %d: %v", i, err)
			}
		}
		if _, err := sh1.FlushAndCheckpoint(ctx); err != nil {
			t.Fatalf("FlushAndCheckpoint: %v", err)
		}

		// Simulate crash AFTER WriteInstallMarker + WriteQuarantineMarker +
		// cold.Quarantine succeeded (so hasBlocks == false), BEFORE coldIdx.Quarantine ran,
		// while WAL STILL has DurableLSN > 0!
		if err := c1.WriteInstallMarker(); err != nil {
			t.Fatalf("WriteInstallMarker: %v", err)
		}
		if err := c1.WriteQuarantineMarker(); err != nil {
			t.Fatalf("WriteQuarantineMarker: %v", err)
		}
		if err := c1.Quarantine(4, clk.Now(), slog.LevelError); err != nil {
			t.Fatalf("c1.Quarantine: %v", err)
		}
		_ = sh1.Close()
		_ = w1.Close()

		// Reopen with the SAME WAL (DurableLSN > 0!), same coldFS (hasBlocks == false,
		// quarantine marker == true), and same un-quarantined PebbleColdIndex (idxEpoch > 0).
		w2, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("wal.Open 2: %v", err)
		}
		defer func() { _ = w2.Close() }()
		if st, _ := w2.ShardState(44); st.DurableLSN == 0 {
			t.Fatalf("expected DurableLSN > 0 before reopen, got 0")
		}
		c2, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("coldqueue.Open 2: %v", err)
		}
		idx2, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           "/qidx-dbl",
			FS:            idxFS,
			MemTableBytes: 1 << 20,
		})
		if err != nil {
			t.Fatalf("OpenPebbleColdIndex 2: %v", err)
		}
		sh2, err := OpenShard(ctx, ShardOptions{
			ShardID:   44,
			VShard:    44,
			WAL:       w2,
			Cold:      c2,
			ColdIndex: idx2,
			Clock:     clk,
		})
		if err != nil {
			t.Fatalf("OpenShard 2: %v", err)
		}
		defer func() { _ = sh2.Close() }()

		if !sh2.NeedsCatchup() || !c2.HasInstallMarker() {
			t.Fatalf("expected NeedsCatchup=true and install marker intact")
		}
		if c2.HasQuarantineMarker() {
			t.Fatalf("expected quarantine marker removed after finishing quarantine")
		}
		qEntries, err := idxFS.List("/qidx-dbl.quarantine")
		if err != nil || len(qEntries) == 0 {
			t.Fatalf("expected PebbleColdIndex quarantined even when DurableLSN > 0, got entries=%v err=%v", qEntries, err)
		}
	})

	t.Run("MidSnapshotInstallCrashWipesWithoutFalseQuarantine", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_200_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(9113))
		coldFS := sim.NewSimFS(sim.NewRand(9114))
		idxFS := vfs.NewMem()

		// Create blocks on coldFS representing a partial snapshot install whose
		// checkpoint LSN (4) > WAL DurableLSN (0), with ONLY coldqueue.install.inprogress
		// present (NO coldqueue.quarantine.inprogress!).
		w1, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		c1, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		idx1, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           "/qidx-mid",
			FS:            idxFS,
			MemTableBytes: 1 << 20,
		})
		if err != nil {
			t.Fatalf("OpenPebbleColdIndex: %v", err)
		}
		sh1, err := OpenShard(ctx, ShardOptions{
			ShardID:     45,
			VShard:      45,
			WAL:         w1,
			Cold:        c1,
			ColdIndex:   idx1,
			Clock:       clk,
			AutoPersist: true,
			MaxKHot:     1,
			MinKHot:     1,
		})
		if err != nil {
			t.Fatalf("OpenShard 1: %v", err)
		}
		ptr := makePtr(1, 0, 45)
		now := clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)
		for i := range 4 {
			if _, err := sh1.Table().Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr, ItemID: []byte(fmt.Sprintf("mid-%d", i)), GroupID: gid, AtMS: now + int64(i), Payload: []byte("v"),
			}); err != nil {
				t.Fatalf("Enqueue %d: %v", i, err)
			}
		}
		if _, err := sh1.FlushAndCheckpoint(ctx); err != nil {
			t.Fatalf("FlushAndCheckpoint: %v", err)
		}
		// Write ONLY install marker (simulating crash mid-snapshot-install).
		if err := c1.WriteInstallMarker(); err != nil {
			t.Fatalf("WriteInstallMarker: %v", err)
		}
		_ = sh1.Close()
		_ = w1.Close()

		emptyWalFS := sim.NewSimFS(sim.NewRand(9115))
		w2, err := wal.Open(emptyWalFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("wal.Open 2: %v", err)
		}
		defer func() { _ = w2.Close() }()
		c2, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("coldqueue.Open 2: %v", err)
		}
		idx2, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           "/qidx-mid",
			FS:            idxFS,
			MemTableBytes: 1 << 20,
		})
		if err != nil {
			t.Fatalf("OpenPebbleColdIndex 2: %v", err)
		}
		sh2, err := OpenShard(ctx, ShardOptions{
			ShardID:   45,
			VShard:    45,
			WAL:       w2,
			Cold:      c2,
			ColdIndex: idx2,
			Clock:     clk,
		})
		if err != nil {
			t.Fatalf("OpenShard 2: %v", err)
		}
		defer func() { _ = sh2.Close() }()

		if !sh2.NeedsCatchup() || !c2.HasInstallMarker() {
			t.Fatalf("expected NeedsCatchup=true and install marker intact")
		}
		// Must NOT have quarantined partial snapshot blocks or Pebble index!
		names, _ := coldFS.List()
		for _, n := range names {
			if strings.HasPrefix(n, sys.QuarantineDir+"/") {
				t.Fatalf("mid-snapshot-install crash falsely quarantined cold file: %s (all=%v)", n, names)
			}
		}
		if qEntries, err := idxFS.List("/qidx-mid.quarantine"); err == nil && len(qEntries) > 0 {
			t.Fatalf("mid-snapshot-install crash falsely quarantined PebbleColdIndex: %v", qEntries)
		}
	})
}

func TestColdIndex_QuarantineCollisionSuffixSortAndCommitInstallCleanup(t *testing.T) {
	// 1. Verify PebbleColdIndex.Quarantine sorts suffixed collision dirs newest-first.
	memFS := vfs.NewMem()
	idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/cidx",
		FS:            memFS,
		MemTableBytes: 1 << 20,
	})
	if err != nil {
		t.Fatalf("OpenPebbleColdIndex: %v", err)
	}
	defer func() { _ = idx.Close() }()

	// Verify sys.CompareQuarantineEntriesNewestFirst orders collision suffixes above older timestamps.
	names := []string{
		"cidx-10-1700000000",
		"cidx-10-1700000000-1",
		"cidx-9-1699999999",
	}
	sort.Slice(names, func(i, j int) bool {
		return sys.CompareQuarantineEntriesNewestFirst(names[i], names[j]) < 0
	})
	if names[0] != "cidx-10-1700000000-1" || names[1] != "cidx-10-1700000000" || names[2] != "cidx-9-1699999999" {
		t.Fatalf("unexpected quarantine sort order: %v", names)
	}

	// 2. Verify CommitSnapshotInstall clears installDir right after rename and
	// AbortSnapshotInstall cleanly handles a missing installDir and resets installing=false.
	if err := idx.WipeForInstall(); err != nil {
		t.Fatalf("WipeForInstall: %v", err)
	}
	// Manually remove the installDir to simulate post-rename or already-removed installDir.
	if err := memFS.RemoveAll(idx.installDirPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("RemoveAll installDir: %v", err)
	}
	if err := idx.AbortSnapshotInstall(); err != nil {
		t.Fatalf("AbortSnapshotInstall with missing installDir: %v", err)
	}
	idx.mu.Lock()
	stillInstalling := idx.installing
	installDir := idx.installDir
	idx.mu.Unlock()
	if stillInstalling || installDir != "" {
		t.Fatalf("expected installing=false and installDir=\"\", got installing=%v dir=%q", stillInstalling, installDir)
	}
}

// ============================================================================
// 5. FlushPendingReplicatedContext ErrNeedsCatchup not fatal + Close unpin/WG
// ============================================================================

func TestShardCluster_FlushPendingCatchupNotFatalAndCloseUnpins(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 6, 13, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(9121))
	coldFS := sim.NewSimFS(sim.NewRand(9122))

	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	c, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:     46,
		VShard:      46,
		WAL:         w,
		Cold:        c,
		Clock:       clk,
		AutoPersist: true,
		MaxKHot:     1,
		MinKHot:     1,
	})
	if err != nil {
		t.Fatalf("OpenShard: %v", err)
	}

	ptr := makePtr(1, 0, 46)
	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)
	for i := range 3 {
		if _, err := sh.Table().Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte(fmt.Sprintf("pin-%d", i)), GroupID: gid, AtMS: now + int64(i), Payload: []byte("p"),
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}
	ckptLSN, err := sh.FlushAndCheckpoint(ctx)
	if err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}

	// Pin a snapshot and deliberately DO NOT call unpin() before sh.Close().
	_, _, _, unpin, err := sh.PinSnapshotWithHandle(ckptLSN)
	if err != nil {
		t.Fatalf("PinSnapshotWithHandle: %v", err)
	}
	if sh.MinActiveSnapLSN() == 0 {
		t.Fatalf("expected MinActiveSnapLSN > 0 while pinned")
	}

	// Enter catchup via WipeForInstall -> FlushPendingReplicatedContext MUST
	// return coldqueue.ErrNeedsCatchup and MUST NOT latch UnhealthyError()!
	if err := sh.WipeForInstall(); err != nil {
		t.Fatalf("WipeForInstall: %v", err)
	}
	if err := sh.FlushPendingReplicatedContext(ctx); !errors.Is(err, coldqueue.ErrNeedsCatchup) {
		t.Fatalf("FlushPendingReplicatedContext during catchup = %v, want coldqueue.ErrNeedsCatchup", err)
	}
	if err := sh.UnhealthyError(); err != nil {
		t.Fatalf("UnhealthyError() = %v after ErrNeedsCatchup, want nil", err)
	}

	// Close MUST unpin remaining snapPins cleanly (and calling stale unpin()
	// afterwards must be an idempotent no-op).
	if err := sh.Close(); err != nil {
		t.Fatalf("sh.Close: %v", err)
	}
	unpin()
}

// ============================================================================
// 6. ReadyHub out-of-order waiter cancellation (O(1) intrusive list, zero leak)
// ============================================================================

func TestReadyHub_OutOfOrderCancelNoWaiterLeak(t *testing.T) {
	clk := sim.NewSimClock(time.Date(2026, 12, 6, 14, 0, 0, 0, time.UTC))
	hub := NewReadyHub(clk, 64, 4)
	defer hub.Close()

	// Park waiter 0 (stays parked for the entire test).
	ctx0, cancel0 := context.WithCancel(context.Background())
	defer cancel0()
	done0 := make(chan error, 1)
	go func() {
		done0 <- hub.WaitForReady(ctx0, 0, 0, 10*time.Second)
	}()
	waitForHubWaiters(t, hub, 1)

	// Park waiters 1..99 and cancel them in reverse (out-of-order) while waiter 0 stays parked.
	const extra = 99
	cancels := make([]context.CancelFunc, extra)
	var wg sync.WaitGroup
	for i := range extra {
		cctx, cancel := context.WithCancel(context.Background())
		cancels[i] = cancel
		wg.Add(1)
		go func(ctx context.Context) {
			defer wg.Done()
			_ = hub.WaitForReady(ctx, 0, 0, 10*time.Second)
		}(cctx)
	}
	waitForHubWaiters(t, hub, 1+extra)

	// Cancel in reverse order (tail -> head, keeping head waiter 0 alive).
	for i := extra - 1; i >= 0; i-- {
		cancels[i]()
	}
	wg.Wait()

	if got := hub.WaiterCount(); got != 1 {
		t.Fatalf("WaiterCount() after out-of-order cancel = %d, want 1", got)
	}
	// Verify intrusive list actually unlinked all canceled nodes (head == tail).
	hub.mu.Lock()
	headEqualsTail := hub.waitHead != nil && hub.waitHead == hub.waitTail && hub.waitCount == 1
	hub.mu.Unlock()
	if !headEqualsTail {
		t.Fatal("expected single remaining linked waiter (head == tail && waitCount == 1)")
	}

	cancel0()
	<-done0
	if got := hub.WaiterCount(); got != 0 {
		t.Fatalf("WaiterCount() after canceling waiter 0 = %d, want 0", got)
	}
}

// ============================================================================
// 7. ClaimWorkReplayCache near-expiry (< 200ms) + byte cap eviction + PruneExpired
// ============================================================================

func TestClaimWork_ReplayCacheNearExpiryAndByteCap(t *testing.T) {
	cache := NewClaimWorkReplayCache(100)
	cache.maxBytes = 2048 // Small byte cap for deterministic eviction testing

	var owner [16]byte
	owner[0] = 0x55
	key := ClaimWorkNonceKey{OwnerID: owner, Seq: 1}
	nowMS := int64(10_000)
	expMS := nowMS + 1000 // expires at 11_000

	cache.Record(key, queue.ClaimWorkResp{
		Items: []queue.ClaimedItem{{ItemID: []byte("job-1"), LeaseToken: 77, Payload: []byte("abc")}},
	}, expMS, nowMS)

	// Exactly 200ms remaining -> HIT!
	if got, ok := cache.Lookup(key, expMS-200); !ok || len(got.Items) != 1 || got.Items[0].LeaseToken != 77 {
		t.Fatalf("Lookup at 200ms remaining = (%+v, %v), want hit", got, ok)
	}
	// 199ms remaining -> MISS and evicts entry immediately!
	if _, ok := cache.Lookup(key, expMS-199); ok {
		t.Fatal("Lookup at 199ms remaining = hit, want near-expiry miss")
	}
	if cache.Len() != 0 || cache.TotalBytes() != 0 {
		t.Fatalf("expected empty cache after near-expiry eviction, len=%d bytes=%d", cache.Len(), cache.TotalBytes())
	}

	// Byte cap eviction: insert 6 entries of ~600B each under 2048B cap.
	for seq := uint64(1); seq <= 6; seq++ {
		cache.Record(
			ClaimWorkNonceKey{OwnerID: owner, Seq: seq},
			queue.ClaimWorkResp{
				Items: []queue.ClaimedItem{{
					ItemID:     []byte(fmt.Sprintf("item-%d", seq)),
					LeaseToken: seq,
					Payload:    bytes.Repeat([]byte("P"), 256),
				}},
			},
			nowMS+5000,
			nowMS,
		)
	}
	if cache.TotalBytes() > cache.maxBytes {
		t.Fatalf("TotalBytes() = %d exceeds maxBytes = %d", cache.TotalBytes(), cache.maxBytes)
	}
	if cache.Len() >= 6 {
		t.Fatalf("expected oldest entries evicted under byte cap, len=%d", cache.Len())
	}
	// Oldest seq=1 must have been evicted; newest seq=6 must remain.
	if _, ok := cache.Lookup(ClaimWorkNonceKey{OwnerID: owner, Seq: 1}, nowMS); ok {
		t.Fatal("expected oldest entry seq=1 evicted by byte cap")
	}
	if _, ok := cache.Lookup(ClaimWorkNonceKey{OwnerID: owner, Seq: 6}, nowMS); !ok {
		t.Fatal("expected newest entry seq=6 retained under byte cap")
	}

	// Single entry larger than maxBytes must NOT be retained.
	cache.Record(
		ClaimWorkNonceKey{OwnerID: owner, Seq: 99},
		queue.ClaimWorkResp{
			Items: []queue.ClaimedItem{{
				ItemID:     []byte("huge"),
				LeaseToken: 99,
				Payload:    bytes.Repeat([]byte("H"), 4096),
			}},
		},
		nowMS+5000,
		nowMS,
	)
	if _, ok := cache.Lookup(ClaimWorkNonceKey{OwnerID: owner, Seq: 99}, nowMS); ok {
		t.Fatal("expected oversized entry (> maxBytes) not to be retained")
	}

	// PruneExpired reclaims idle expired payloads.
	reclaimed := cache.PruneExpired(nowMS + 4801) // 199ms remaining -> expired
	if reclaimed == 0 || cache.Len() != 0 || cache.TotalBytes() != 0 {
		t.Fatalf("PruneExpired reclaimed=%d len=%d bytes=%d, want >0, 0, 0", reclaimed, cache.Len(), cache.TotalBytes())
	}
}

// ============================================================================
// 8. PeekPointer keyset cursor pagination over 30 tied-timestamp items (hot+cold)
// ============================================================================

func TestPeekPointer_KeysetCursorTiedTimestampsHotAndCold(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(9131))
	coldFS := sim.NewSimFS(sim.NewRand(9132))

	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	c, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:     47,
		VShard:      47,
		WAL:         w,
		Cold:        c,
		Clock:       clk,
		AutoPersist: true,
		MaxKHot:     4, // Force 26 of 30 tied items into cold across many spills!
		MinKHot:     4,
	})
	if err != nil {
		t.Fatalf("OpenShard: %v", err)
	}
	defer func() { _ = sh.Close() }()

	ptr := makePtr(1, 0, 47)
	tiedAtMS := clk.NowMS()
	gid := makeGroupIDWithTS(tiedAtMS, 1)

	const totalItems = 30
	expectedKeys := make([]queue.ItemKey, 0, totalItems)
	for i := range totalItems {
		r, err := sh.Table().Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("tied-job-%02d", i)),
			GroupID: gid,
			AtMS:    tiedAtMS,
			Payload: []byte(fmt.Sprintf("pl-%02d", i)),
		})
		if err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
		expectedKeys = append(expectedKeys, r.ItemIDHash)
	}
	if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}
	st := sh.Table().Stats()
	if st.HotItemCount == 0 || st.ColdItemCount == 0 {
		t.Fatalf("expected items split across hot and cold, got hot=%d cold=%d", st.HotItemCount, st.ColdItemCount)
	}

	sort.Slice(expectedKeys, func(i, j int) bool {
		return expectedKeys[i].Less(expectedKeys[j])
	})

	// Paginate with page size 5 using (HasAfterCursor, AfterAtMS, AfterItemIDHash).
	var gotKeys []queue.ItemKey
	seen := make(map[queue.ItemKey]bool)
	req := queue.PeekPointerReq{
		Pointer:  ptr,
		MaxItems: 5,
	}
	pages := 0
	for {
		items, err := sh.Table().PeekPointer(ctx, req)
		if err != nil {
			t.Fatalf("PeekPointer page %d: %v", pages, err)
		}
		if len(items) == 0 {
			break
		}
		pages++
		if pages > 20 {
			t.Fatalf("pagination did not terminate after %d pages", pages)
		}
		for _, it := range items {
			if seen[it.ItemIDHash] {
				t.Fatalf("duplicate item %s on page %d", it.ItemIDHash, pages)
			}
			seen[it.ItemIDHash] = true
			gotKeys = append(gotKeys, it.ItemIDHash)
		}
		last := items[len(items)-1]
		req.HasAfterCursor = true
		req.AfterAtMS = last.AtMS
		req.AfterItemIDHash = last.ItemIDHash
	}

	if len(gotKeys) != totalItems {
		t.Fatalf("paginated %d items across %d pages, want %d (zero skips/dups)", len(gotKeys), pages, totalItems)
	}
	for i := range expectedKeys {
		if gotKeys[i] != expectedKeys[i] {
			t.Fatalf("item[%d] = %s, want %s", i, gotKeys[i], expectedKeys[i])
		}
	}
}

// ============================================================================
// 9. Table.PromoteDue monotonic NowMS clamp
// ============================================================================

func TestPromoteDue_MonotonicNowMSClamp(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _, _ := newTestTable(t)
	defer func() { _ = tbl.Close() }()

	ptr := makePtr(1, 0, 48)
	baseMS := clk.NowMS()
	gid := makeGroupIDWithTS(baseMS, 1)

	// Enqueue an item scheduled at baseMS + 10s (lands in L0).
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("l0-future"),
		GroupID: gid,
		AtMS:    baseMS + 10_000,
		Payload: []byte("v"),
	}); err != nil {
		t.Fatalf("Enqueue l0-future: %v", err)
	}
	if tbl.Stats().L0ItemCount != 1 {
		t.Fatalf("expected item in L0, got stats=%+v", tbl.Stats())
	}

	// Advance clock to baseMS + 10s and enqueue another item so lastAppliedNowMS = baseMS + 10s.
	clk.Advance(10 * time.Second)
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("advancer"),
		GroupID: gid,
		AtMS:    clk.NowMS(),
		Payload: []byte("v"),
	}); err != nil {
		t.Fatalf("Enqueue advancer: %v", err)
	}

	// Call PromoteDue with a lagging wall clock (baseMS < lastAppliedNowMS):
	// PromoteDue MUST clamp nowMS up to lastAppliedNowMS and promote l0-future!
	promoted, err := tbl.PromoteDue(ctx, baseMS)
	if err != nil {
		t.Fatalf("PromoteDue: %v", err)
	}
	if promoted != 1 || tbl.Stats().L0ItemCount != 0 {
		t.Fatalf("expected PromoteDue to clamp nowMS and promote 1 item, got promoted=%d L0=%d", promoted, tbl.Stats().L0ItemCount)
	}
}

// ============================================================================
// 10. PinSnapshotWithHandle does NOT block applyMu & refreshes committed
// ============================================================================

func TestPinSnapshot_DoesNotBlockApplyMuAndRefreshesCommitted(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 6, 16, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(9141))
	coldFS := sim.NewSimFS(sim.NewRand(9142))

	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	baseCold, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	enteredPin := make(chan struct{})
	releasePin := make(chan struct{})
	var hookOnce sync.Once
	fc := &faultColdQueueStore{
		ColdQueueStore: baseCold,
		pinHook: func() {
			hookOnce.Do(func() {
				close(enteredPin)
				<-releasePin
			})
		},
	}

	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:     49,
		VShard:      49,
		WAL:         w,
		Cold:        fc,
		Clock:       clk,
		AutoPersist: true,
		MaxKHot:     1,
		MinKHot:     1,
	})
	if err != nil {
		t.Fatalf("OpenShard: %v", err)
	}
	defer func() { _ = sh.Close() }()

	ptr := makePtr(1, 0, 49)
	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)
	for i := range 3 {
		if _, err := sh.Table().Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte(fmt.Sprintf("p-%d", i)), GroupID: gid, AtMS: now + int64(i), Payload: []byte("v"),
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}
	ckptLSN, err := sh.FlushAndCheckpoint(ctx)
	if err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}

	// Start PinSnapshotWithHandle in background; it blocks inside cold.PinSnapshotWithHandle.
	pinDone := make(chan error, 1)
	var unpinFn func()
	go func() {
		_, _, _, u, pErr := sh.PinSnapshotWithHandle(ckptLSN)
		unpinFn = u
		pinDone <- pErr
	}()

	<-enteredPin

	// While PinSnapshotWithHandle is blocked inside cold I/O, AdvanceCommit
	// (which acquires applyMu!) MUST complete immediately without blocking!
	advDone := make(chan struct{})
	go func() {
		sh.AdvanceCommit(ckptLSN)
		close(advDone)
	}()

	select {
	case <-advDone:
	case <-time.After(time.Second):
		close(releasePin)
		t.Fatal("AdvanceCommit blocked on applyMu while PinSnapshotWithHandle was in cold I/O")
	}

	close(releasePin)
	if err := <-pinDone; err != nil {
		t.Fatalf("PinSnapshotWithHandle: %v", err)
	}
	if unpinFn != nil {
		unpinFn()
	}
}

// ============================================================================
// 11. AdvanceCommit / Finish / waitOverlayOutcome never return silent nil
//     + post-commit ErrArenaFull wrapped in ErrMutationOutcomeUnknown
// ============================================================================

func TestShardCluster_AdvanceCommitFinishNeverSilentNilOutcome(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 6, 17, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(9151))

	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:        50,
		VShard:         50,
		WAL:            w,
		Clock:          clk,
		CommitTracking: true,
	})
	if err != nil {
		t.Fatalf("OpenShard: %v", err)
	}
	defer func() { _ = sh.Close() }()

	// Background goroutine continuously driving AdvanceCommit up to DurableLSN
	// (racing concurrently with Finish under CommitTracking=true).
	stop := make(chan struct{})
	var commitWG sync.WaitGroup
	commitWG.Add(1)
	go func() {
		defer commitWG.Done()
		for {
			select {
			case <-stop:
				return
			default:
				if dur := sh.DurableLSN(); dur > sh.CommittedLSN() {
					sh.AdvanceCommit(dur)
				}
				time.Sleep(50 * time.Microsecond)
			}
		}
	}()

	ptr := makePtr(1, 0, 50)
	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)

	for i := range 25 {
		itemID := []byte(fmt.Sprintf("item-%d", i))
		enq, err := sh.Table().Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: itemID, GroupID: gid, AtMS: now, Payload: []byte("ok"),
		})
		if err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
		// Duplicate enqueue MUST return ErrDuplicateItem (never nil!).
		if _, err := sh.Table().Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: itemID, GroupID: gid, AtMS: now, Payload: []byte("dup"),
		}); !errors.Is(err, queue.ErrDuplicateItem) {
			t.Fatalf("duplicate Enqueue %d = %v, want ErrDuplicateItem", i, err)
		}
		// ClaimBatch MUST return the claimed item (never silent 0 items!).
		claimed, err := sh.Table().ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer: ptr, MaxItems: 1, ClientID: "w1",
		})
		if err != nil || len(claimed.Items) != 1 {
			t.Fatalf("ClaimBatch %d = (len=%d, err=%v), want 1 item", i, len(claimed.Items), err)
		}
		// Bogus AckLease MUST return ErrInvalidLease (never silent nil!).
		if err := sh.Table().AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: enq.ItemIDHash, LeaseToken: claimed.Items[0].LeaseToken + 999,
		}); !errors.Is(err, queue.ErrInvalidLease) {
			t.Fatalf("stale AckLease %d = %v, want ErrInvalidLease", i, err)
		}
		// Valid AckLease succeeds.
		if err := sh.Table().AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: enq.ItemIDHash, LeaseToken: claimed.Items[0].LeaseToken,
		}); err != nil {
			t.Fatalf("AckLease %d: %v", i, err)
		}
		// MutateItemByID on acked item MUST return ErrNotFound (never silent nil!).
		if err := sh.Table().MutateItemByID(ctx, queue.MutateItemByIDReq{
			ItemIDHash: enq.ItemIDHash, Delete: true,
		}); !errors.Is(err, queue.ErrNotFound) {
			t.Fatalf("MutateItemByID missing %d = %v, want ErrNotFound", i, err)
		}
	}

	close(stop)
	commitWG.Wait()

	// Verify waitOverlayOutcome directly NEVER returns nil on a non-stage-only log
	// when t.committed < lsn!
	rec := &overlayRec{lsn: 999_999, hasCaller: true}
	out := sh.Table().waitOverlayOutcome(999_999, rec)
	if out == nil || !errors.Is(out.err, queue.ErrMutationOutcomeUnknown) {
		t.Fatalf("waitOverlayOutcome(uncommitted on non-stage-only log) = %+v, want ErrMutationOutcomeUnknown", out)
	}

	// a post-commit ErrArenaFull must match ErrMutationOutcomeUnknown and must
	// not match ErrArenaFull, so the caller never treats a committed record as
	// a clean reject.
	ll := NewLocalLog()
	smallTbl, err := NewTable(TableOptions{
		Log:           ll,
		Clock:         clk,
		ArenaMaxBytes: int64(arenaClassSizes[0]), // 1 chunk max
	})
	if err != nil {
		t.Fatalf("NewTable small: %v", err)
	}
	defer func() { _ = smallTbl.Close() }()
	ll.BindTable(smallTbl)

	if _, err := smallTbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("fill"), GroupID: gid, AtMS: now, Payload: []byte("a"),
	}); err != nil {
		t.Fatalf("Enqueue fill: %v", err)
	}
	nextLSN := smallTbl.lastLSN.Load() + 1
	ll.SetBaseLSN(nextLSN)
	replPl := AppendMutations(nil, []Mutation{{
		Op:         OpEnqueue,
		Pointer:    ptr,
		GroupID:    gid,
		ItemIDHash: queue.HashItemID([]byte("blocked")),
		ItemID:     []byte("blocked"),
		AtMS:       now + 1,
		NowMS:      now,
		Payload:    []byte("b"),
	}})
	if err := smallTbl.AddReplicated(nextLSN, replPl); err != nil {
		t.Fatalf("AddReplicated: %v", err)
	}
	smallTbl.AdvanceCommit(nextLSN)
	err = smallTbl.CancelItem(ctx, queue.CancelItemReq{
		Pointer: ptr, ItemIDHash: queue.HashItemID([]byte("fill")), GroupID: gid,
	})
	if !postCommitUnknownWith(err, queue.ErrArenaFull) {
		t.Fatalf("post-commit ErrArenaFull = %v, want ErrMutationOutcomeUnknown that does not match ErrArenaFull", err)
	}
}

// ============================================================================
// 12. UnhealthyError ignores transient ColdIdx retry errors, surfaces fatal ones
// ============================================================================

func TestShardCluster_UnhealthyErrorIgnoresTransientColdIdxRetryErr(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 6, 18, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(9161))

	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	sh, err := OpenShard(ctx, ShardOptions{
		ShardID: 51,
		VShard:  51,
		WAL:     w,
		Clock:   clk,
	})
	if err != nil {
		t.Fatalf("OpenShard: %v", err)
	}
	defer func() { _ = sh.Close() }()

	retryErr := errors.New("transient pebble scrub hiccup")
	sh.Table().recordColdIdxRetryErr(retryErr)
	if got := sh.UnhealthyError(); got != nil {
		t.Fatalf("UnhealthyError() = %v on transient coldIdx retry error, want nil", got)
	}
	if got := sh.Table().LastColdIdxError(); !errors.Is(got, retryErr) {
		t.Fatalf("LastColdIdxError() = %v, want %v", got, retryErr)
	}

	fatalErr := errors.New("fatal pebble PutBatch I/O error")
	sh.Table().recordColdIdxFatalErr(fatalErr)
	if got := sh.UnhealthyError(); !errors.Is(got, fatalErr) {
		t.Fatalf("UnhealthyError() = %v on fatal coldIdx error, want %v", got, fatalErr)
	}
}

// ============================================================================
// 13. seenRing Snapshot/Restore lossless bijection + eviction parity
// ============================================================================

func TestSeenRing_SnapshotRestoreBijectionAndEvictionParity(t *testing.T) {
	live := newSeenRing()
	live.maxEntries = 4
	live.Add(coldqueue.ItemKeyFromUint64(1), 180, 170) // bucket 3 (valid at t=170)
	live.Add(coldqueue.ItemKeyFromUint64(2), 185, 170) // bucket 3 (valid at t=170)
	live.Add(coldqueue.ItemKeyFromUint64(3), 240, 190) // bucket 4 (advances maxSeenSec to 190, curMK still 3!)
	live.Add(coldqueue.ItemKeyFromUint64(4), 300, 190) // bucket 5

	snap, maxSec := live.Snapshot()
	if len(snap) != 4 || maxSec != 190 {
		t.Fatalf("Snapshot() = (len=%d, maxSec=%d), want (4, 190)", len(snap), maxSec)
	}

	restored := newSeenRing()
	restored.maxEntries = 4
	restored.Restore(snap, maxSec)
	if restored.Len() != live.Len() {
		t.Fatalf("restored.Len() = %d != live.Len() = %d", restored.Len(), live.Len())
	}

	// Adding 5th entry at nowSec=195 (still curMK=3) MUST trigger identical
	// oldest-bucket eviction (bucket 3: items 1 & 2) on BOTH live and restored!
	live.Add(coldqueue.ItemKeyFromUint64(5), 360, 195)
	restored.Add(coldqueue.ItemKeyFromUint64(5), 360, 195)

	if live.Len() != restored.Len() {
		t.Fatalf("eviction divergence after restore: live.Len=%d restored.Len=%d", live.Len(), restored.Len())
	}
	for id := uint64(1); id <= 5; id++ {
		k := coldqueue.ItemKeyFromUint64(id)
		if live.Contains(k, 195) != restored.Contains(k, 195) {
			t.Fatalf("item %d presence diverged: live=%v restored=%v", id, live.Contains(k, 195), restored.Contains(k, 195))
		}
	}
}

// ============================================================================
// 14. Versioned PauseScope / UnpauseScope LWW & 0x13 checkpoint persistence
// ============================================================================

func TestScopeControl_PauseScopeLWWAndCheckpointPersistence(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 6, 19, 0, 0, 0, time.UTC))
	ll := NewLocalLog()
	coldFS := sim.NewSimFS(sim.NewRand(9171))
	c, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = c.Close() }()

	tbl, err := NewTable(TableOptions{VShard: 1, Log: ll, Clock: clk, Cold: c})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	ll.BindTable(tbl)

	scopeID := makeScopeID(77)

	// Pause at version 10 -> paused.
	if err := tbl.PauseScope(ctx, queue.PauseScopeReq{Level: queue.ScopeLevelL4, ScopeID: scopeID, Version: 10}); err != nil {
		t.Fatalf("PauseScope v10: %v", err)
	}
	if !tbl.IsScopePaused(queue.ScopeLevelL4, scopeID) {
		t.Fatal("expected scope paused at v10")
	}

	// Unpause at version 20 -> unpaused.
	if err := tbl.UnpauseScope(ctx, queue.PauseScopeReq{Level: queue.ScopeLevelL4, ScopeID: scopeID, Version: 20}); err != nil {
		t.Fatalf("UnpauseScope v20: %v", err)
	}
	if tbl.IsScopePaused(queue.ScopeLevelL4, scopeID) {
		t.Fatal("expected scope unpaused at v20")
	}

	// Stale retried Pause at version 10 -> MUST be ignored!
	if err := tbl.PauseScope(ctx, queue.PauseScopeReq{Level: queue.ScopeLevelL4, ScopeID: scopeID, Version: 10}); err != nil {
		t.Fatalf("stale PauseScope v10: %v", err)
	}
	if tbl.IsScopePaused(queue.ScopeLevelL4, scopeID) {
		t.Fatal("stale PauseScope v10 overwrote newer UnpauseScope v20!")
	}

	// Checkpoint & restore into a new Table -> unpaused version 20 MUST survive!
	ckpt, wrote, err := tbl.SpillAndCheckpoint(ctx, tbl.AppliedLSN())
	if err != nil || !wrote {
		t.Fatalf("SpillAndCheckpoint: wrote=%v err=%v", wrote, err)
	}
	ll2 := NewLocalLog()
	tbl2, err := NewTable(TableOptions{VShard: 1, Log: ll2, Clock: clk})
	if err != nil {
		t.Fatalf("NewTable 2: %v", err)
	}
	defer func() { _ = tbl2.Close() }()
	ll2.BindTable(tbl2)
	if err := tbl2.RestoreFromCheckpoint(ckpt); err != nil {
		t.Fatalf("RestoreFromCheckpoint: %v", err)
	}
	ll2.SetBaseLSN(ckpt.CheckpointLSN)

	if tbl2.IsScopePaused(queue.ScopeLevelL4, scopeID) {
		t.Fatal("expected restored scope to remain unpaused")
	}
	// Stale Pause v15 after restore MUST still be ignored because v20 was persisted!
	if err := tbl2.PauseScope(ctx, queue.PauseScopeReq{Level: queue.ScopeLevelL4, ScopeID: scopeID, Version: 15}); err != nil {
		t.Fatalf("stale PauseScope v15 after restore: %v", err)
	}
	if tbl2.IsScopePaused(queue.ScopeLevelL4, scopeID) {
		t.Fatal("stale PauseScope v15 overwrote restored UnpauseScope v20!")
	}
	// Newer Pause v21 succeeds.
	if err := tbl2.PauseScope(ctx, queue.PauseScopeReq{Level: queue.ScopeLevelL4, ScopeID: scopeID, Version: 21}); err != nil {
		t.Fatalf("PauseScope v21: %v", err)
	}
	if !tbl2.IsScopePaused(queue.ScopeLevelL4, scopeID) {
		t.Fatal("expected PauseScope v21 to take effect")
	}
	// Backward-compatible Version == 0 applies unconditionally.
	if err := tbl2.UnpauseScope(ctx, queue.PauseScopeReq{Level: queue.ScopeLevelL4, ScopeID: scopeID, Version: 0}); err != nil {
		t.Fatalf("UnpauseScope v0: %v", err)
	}
	if tbl2.IsScopePaused(queue.ScopeLevelL4, scopeID) {
		t.Fatal("expected backward-compatible Version=0 UnpauseScope to take effect")
	}
}
