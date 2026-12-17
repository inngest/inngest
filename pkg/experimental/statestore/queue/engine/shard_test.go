package engine

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

func openTestShardEnv(
	t *testing.T,
	seed uint64,
	withCoord bool,
	mutOpts func(*ShardOptions),
) (*sim.SimFS, *sim.SimFS, *sim.SimClock, *wal.WAL, *wal.NodeWALCoordinator, *coldqueue.ODirectFIFOWheelStore, *Shard) {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(seed*17 + 1))
	coldFS := sim.NewSimFS(sim.NewRand(seed*31 + 2))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)

	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	var coord *wal.NodeWALCoordinator
	if withCoord {
		coord = wal.NewNodeWALCoordinator(w, clk)
	}
	cold, err := coldqueue.Open(coldqueue.Options{
		FS:                    coldFS,
		Clock:                 clk,
		SyncIO:                true,
		PromoteThresholdBytes: 64 << 10,
		MaxStagingBytes:       256 << 10,
	})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}

	opts := ShardOptions{
		ShardID:                 7,
		VShard:                  7,
		WAL:                     w,
		WALCoord:                coord,
		Cold:                    cold,
		Clock:                   clk,
		MaxKHot:                 4,
		MinKHot:                 2,
		L0SlotMaxBytes:          512,
		DefaultProvisionalTTLMS: 1000,
		DefaultLeaseTTLMS:       5000,
		PoisonOnFree:            true,
	}
	if mutOpts != nil {
		mutOpts(&opts)
	}
	sh, err := OpenShard(ctx, opts)
	if err != nil {
		t.Fatalf("OpenShard: %v", err)
	}
	t.Cleanup(func() {
		_ = sh.Close()
		_ = cold.Close()
		_ = w.Close()
	})
	return walFS, coldFS, clk, w, coord, cold, sh
}

func TestQueueShardOpenRecoverCheckpointReclaimAndTruncate(t *testing.T) {
	ctx := context.Background()
	walFS, coldFS, clk, w, coord, cold, sh := openTestShardEnv(t, 101, true, nil)

	ptr := makePtr(1, 0, 100)
	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)

	// 1. Enqueue auto-commits to volatile DRAM with 0 wal.ckpt persistence.
	r1, err := sh.Table().Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("item-1"), GroupID: gid, AtMS: now, Payload: []byte("p1"),
	})
	if err != nil {
		t.Fatalf("Enqueue 1: %v", err)
	}
	if sh.CommittedLSN() != r1.LSN {
		t.Fatalf("CommittedLSN=%d, want %d", sh.CommittedLSN(), r1.LSN)
	}
	if sh.PersistedCommittedLSN() != 0 {
		t.Fatalf("expected 0 wal.ckpt I/O on AdvanceCommit, got PersistedCommittedLSN=%d", sh.PersistedCommittedLSN())
	}

	// FlushAndCheckpoint MUST NOT checkpoint unpersisted commits.
	ckptLSN, err := sh.FlushAndCheckpoint(ctx)
	if err != nil {
		t.Fatalf("FlushAndCheckpoint(unpersisted): %v", err)
	}
	if ckptLSN != 0 || sh.LastCheckpointLSN() != 0 {
		t.Fatalf("expected 0 checkpoint before PersistCommit, got ckptLSN=%d last=%d", ckptLSN, sh.LastCheckpointLSN())
	}

	// 2. PersistCommit -> FlushAndCheckpoint -> ReclaimWAL.
	if err := sh.PersistCommit(r1.LSN); err != nil {
		t.Fatalf("PersistCommit: %v", err)
	}
	ckptLSN, err = sh.FlushAndCheckpoint(ctx)
	if err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}
	if ckptLSN != r1.LSN || sh.LastCheckpointLSN() != r1.LSN {
		t.Fatalf("expected checkpoint at %d, got ckptLSN=%d last=%d", r1.LSN, ckptLSN, sh.LastCheckpointLSN())
	}
	if err := sh.ReclaimWAL(ctx); err != nil {
		t.Fatalf("ReclaimWAL: %v", err)
	}
	safe, ok := coord.EffectiveSafeLSN(7)
	if !ok || safe != r1.LSN+1 {
		t.Fatalf("EffectiveSafeLSN=%d (ok=%v), want %d", safe, ok, r1.LSN+1)
	}

	// 3. Stage an uncommitted record, Fence, verify TruncateWAL guards and overlay drop.
	setTestStageOnly(sh, true)
	r2, err := sh.Table().Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("uncommitted-2"), GroupID: gid, AtMS: now, Payload: []byte("p2"),
	})
	if err != nil {
		t.Fatalf("Enqueue uncommitted: %v", err)
	}
	if sh.Table().Stats().BacklogSize != 1 {
		t.Fatalf("uncommitted item leaked into DRAM: backlog=%d", sh.Table().Stats().BacklogSize)
	}
	if err := sh.TruncateWAL(r1.LSN); !errors.Is(err, queue.ErrNotFenced) {
		t.Fatalf("expected ErrNotFenced before Fence, got %v", err)
	}
	_, _, _, _ = sh.Fence()
	if !sh.IsFenced() {
		t.Fatalf("expected IsFenced=true")
	}
	if err := sh.TruncateWAL(0); !errors.Is(err, wal.ErrTruncateBelowCommitted) {
		t.Fatalf("expected wal.ErrTruncateBelowCommitted, got %v", err)
	}
	if err := sh.TruncateWAL(r1.LSN); err != nil {
		t.Fatalf("TruncateWAL(%d): %v", r1.LSN, err)
	}
	if sh.Table().Stats().OverlayBytes != 0 {
		t.Fatalf("expected overlay truncated to 0 bytes, got %d", sh.Table().Stats().OverlayBytes)
	}
	if err := sh.RebuildFromWAL(0); !errors.Is(err, wal.ErrTruncateBelowCommitted) {
		t.Fatalf("expected RebuildFromWAL below committed to fail with ErrTruncateBelowCommitted, got %v", err)
	}
	if err := sh.RebuildFromWAL(r1.LSN); err != nil {
		t.Fatalf("RebuildFromWAL(%d): %v", r1.LSN, err)
	}
	_ = r2

	// 4. Unfence, enqueue another committed item AFTER checkpoint, close, and reopen via OpenShard.
	sh.Unfence(0)
	setTestStageOnly(sh, false)
	r3, err := sh.Table().Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("item-3"), GroupID: gid, AtMS: now, Payload: []byte("p3"),
	})
	if err != nil {
		t.Fatalf("Enqueue 3: %v", err)
	}
	if err := sh.PersistCommit(r3.LSN); err != nil {
		t.Fatalf("PersistCommit 3: %v", err)
	}

	_ = sh.Close()
	_ = cold.Close()
	_ = w.Close()

	// Reopen WAL + Cold + Shard: must restore 0x13 ckpt + replay WAL > ckptLSN!
	w2, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open reopen: %v", err)
	}
	defer func() { _ = w2.Close() }()
	cold2, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("coldqueue.Open reopen: %v", err)
	}
	defer func() { _ = cold2.Close() }()
	sh2, err := OpenShard(ctx, ShardOptions{
		ShardID: 7, VShard: 7, WAL: w2, Cold: cold2, Clock: clk,
	})
	if err != nil {
		t.Fatalf("OpenShard reopen: %v", err)
	}
	defer func() { _ = sh2.Close() }()

	if sh2.Table().Stats().BacklogSize != 2 {
		t.Fatalf("expected 2 recovered items (ckpt + WAL replay), got %d", sh2.Table().Stats().BacklogSize)
	}
	clm, err := sh2.Table().ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 10})
	if err != nil || len(clm.Items) != 2 {
		t.Fatalf("expected 2 claimed items after recovery, got %d err=%v", len(clm.Items), err)
	}
}

func TestQueueShardBuggifyCheckpointAndReclaimFencing(t *testing.T) {
	ctx := context.Background()

	t.Run("checkpoint_before_publish_fenced", func(t *testing.T) {
		_, _, clk, _, _, _, sh := openTestShardEnv(t, 201, true, nil)
		ptr := makePtr(1, 0, 201)
		r1, err := sh.Table().Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte("ck-1"), GroupID: makeGroupIDWithTS(clk.NowMS(), 1), AtMS: clk.NowMS(), Payload: []byte("x"),
		})
		if err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		if err := sh.PersistCommit(r1.LSN); err != nil {
			t.Fatalf("PersistCommit: %v", err)
		}

		var hooked atomic.Bool
		sim.SetPointHook(func(point string) {
			if point == "shard.checkpoint.before_publish" && hooked.CompareAndSwap(false, true) {
				_, _, _, _ = sh.Fence()
			}
		})
		defer sim.SetPointHook(nil)

		got, err := sh.FlushAndCheckpoint(ctx)
		if err != nil {
			t.Fatalf("FlushAndCheckpoint: %v", err)
		}
		if !hooked.Load() {
			t.Fatalf("expected shard.checkpoint.before_publish hook to fire")
		}
		// a fence does not remove the checkpoint on disk.  a later reset below
		// its LSN is detected only if the runtime has that LSN.
		if got != r1.LSN || sh.LastCheckpointLSN() != r1.LSN {
			t.Fatalf("a fence during the checkpoint lost its LSN: got=%d last=%d want=%d", got, sh.LastCheckpointLSN(), r1.LSN)
		}
	})

	t.Run("reclaim_after_flush_fenced_with_coord", func(t *testing.T) {
		_, _, clk, _, coord, _, sh := openTestShardEnv(t, 202, true, nil)
		ptr := makePtr(1, 0, 202)
		r1, err := sh.Table().Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte("rc-1"), GroupID: makeGroupIDWithTS(clk.NowMS(), 1), AtMS: clk.NowMS(), Payload: []byte("x"),
		})
		if err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		if err := sh.PersistCommit(r1.LSN); err != nil {
			t.Fatalf("PersistCommit: %v", err)
		}

		initialSafe, _ := coord.EffectiveSafeLSN(7)
		var hooked atomic.Bool
		sim.SetPointHook(func(point string) {
			if point == "shard.reclaim.after_checkpoint" && hooked.CompareAndSwap(false, true) {
				_, _, _, _ = sh.Fence()
			}
		})
		defer sim.SetPointHook(nil)

		if err := sh.ReclaimWAL(ctx); err != nil {
			t.Fatalf("ReclaimWAL: %v", err)
		}
		if !hooked.Load() {
			t.Fatalf("expected shard.reclaim.after_checkpoint hook to fire")
		}
		if safe, _ := coord.EffectiveSafeLSN(7); safe != initialSafe {
			t.Fatalf("fenced ReclaimWAL must NOT advance coordinator checkpoint: got %d want %d", safe, initialSafe)
		}
	})

	t.Run("reclaim_without_coord_uses_guarded_write", func(t *testing.T) {
		_, _, clk, w, _, _, sh := openTestShardEnv(t, 203, false, nil)
		ptr := makePtr(1, 0, 203)
		r1, err := sh.Table().Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte("rc-nc-1"), GroupID: makeGroupIDWithTS(clk.NowMS(), 1), AtMS: clk.NowMS(), Payload: []byte("x"),
		})
		if err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		if err := sh.PersistCommit(r1.LSN); err != nil {
			t.Fatalf("PersistCommit: %v", err)
		}
		if err := sh.ReclaimWAL(ctx); err != nil {
			t.Fatalf("ReclaimWAL(no coord): %v", err)
		}
		if ck := w.Checkpoint(7); ck != r1.LSN+1 {
			t.Fatalf("expected WAL checkpoint %d without coord, got %d", r1.LSN+1, ck)
		}
	})
}

func TestQueueShardPinSnapshotValidationAndCatchupInstall(t *testing.T) {
	ctx := context.Background()
	_, _, clk, _, _, _, leader := openTestShardEnv(t, 301, true, nil)

	ptr := makePtr(2, 0, 301)
	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)

	r1, err := leader.Table().Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("snap-1"), GroupID: gid, AtMS: now, Payload: []byte("payload-1"),
	})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	// 1. Reject minSnapLSN > committedLSN
	if _, _, _, _, err := leader.PinSnapshotWithHandle(r1.LSN + 5); !errors.Is(err, coldqueue.ErrSnapshotTooNew) {
		t.Fatalf("expected ErrSnapshotTooNew for minSnapLSN > committed, got %v", err)
	}
	// 2. Reject minSnapLSN > persistedCommittedLSN
	if _, _, _, _, err := leader.PinSnapshotWithHandle(r1.LSN); !errors.Is(err, coldqueue.ErrSnapshotTooNew) {
		t.Fatalf("expected ErrSnapshotTooNew before PersistCommit, got %v", err)
	}
	// 3. PersistCommit without FlushAndCheckpoint -> durable cold still 0 -> reject!
	if err := leader.PersistCommit(r1.LSN); err != nil {
		t.Fatalf("PersistCommit: %v", err)
	}
	if _, _, _, _, err := leader.PinSnapshotWithHandle(r1.LSN); !errors.Is(err, coldqueue.ErrSnapshotTooNew) {
		t.Fatalf("expected ErrSnapshotTooNew before FlushAndCheckpoint, got %v", err)
	}

	// 4. FlushAndCheckpoint -> PinSnapshotWithHandle succeeds!
	ckptLSN, err := leader.FlushAndCheckpoint(ctx)
	if err != nil || ckptLSN != r1.LSN {
		t.Fatalf("FlushAndCheckpoint: lsn=%d err=%v", ckptLSN, err)
	}
	pinID, actualLSN, files, unpin, err := leader.PinSnapshotWithHandle(r1.LSN)
	if err != nil {
		t.Fatalf("PinSnapshotWithHandle: %v", err)
	}
	defer unpin()
	if actualLSN != r1.LSN || len(files) == 0 {
		t.Fatalf("unexpected pin result: actualLSN=%d files=%d", actualLSN, len(files))
	}

	// 5. Install snapshot onto a follower Shard via WipeForInstall -> WriteSnapshotChunk -> ResetFromSnapshot.
	_, _, _, _, _, _, follower := openTestShardEnv(t, 302, true, nil)
	if err := follower.WipeForInstall(); err != nil {
		t.Fatalf("WipeForInstall: %v", err)
	}
	if !follower.NeedsCatchup() || !follower.IsFenced() {
		t.Fatalf("expected follower NeedsCatchup=true and IsFenced=true during install")
	}
	if _, _, _, _, err := follower.PinSnapshotWithHandle(0); !errors.Is(err, coldqueue.ErrNeedsCatchup) {
		t.Fatalf("expected ErrNeedsCatchup when pinning follower needing catchup, got %v", err)
	}

	buf := make([]byte, 64<<10)
	for _, f := range files {
		for off := int64(0); off < f.Size; {
			n, rErr := leader.ReadSnapshotChunkForPin(pinID, f.Family, f.Name, off, buf)
			if rErr != nil {
				t.Fatalf("ReadSnapshotChunkForPin(%s): %v", f.Name, rErr)
			}
			if err := follower.WriteSnapshotChunk(f.Family, f.Name, off, buf[:n]); err != nil {
				t.Fatalf("WriteSnapshotChunk(%s): %v", f.Name, err)
			}
			off += int64(n)
		}
		if err := follower.FinalizeSnapshotFile(f.Family, f.Name, f.Checksum); err != nil {
			t.Fatalf("FinalizeSnapshotFile(%s): %v", f.Name, err)
		}
	}

	if err := follower.ResetFromSnapshot(ctx, 2, actualLSN, 0xABCD); err != nil {
		t.Fatalf("ResetFromSnapshot: %v", err)
	}
	if follower.NeedsCatchup() {
		t.Fatalf("expected NeedsCatchup=false after ResetFromSnapshot")
	}
	follower.Unfence(0)
	if follower.Table().Stats().BacklogSize != 1 {
		t.Fatalf("expected follower BacklogSize=1, got %d", follower.Table().Stats().BacklogSize)
	}
	clm, err := follower.Table().ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 5})
	if err != nil || len(clm.Items) != 1 || string(clm.Items[0].ItemID) != "snap-1" {
		t.Fatalf("follower claim mismatch: %+v err=%v", clm, err)
	}
}

func TestQueueShardWALExternalLossAndDoubleCrashMarker(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(401))
	coldFS := sim.NewSimFS(sim.NewRand(402))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)

	w1, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	c1, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	sh1, err := OpenShard(ctx, ShardOptions{ShardID: 9, VShard: 9, WAL: w1, Cold: c1, Clock: clk})
	if err != nil {
		t.Fatalf("OpenShard: %v", err)
	}
	ptr := makePtr(3, 0, 401)
	r1, err := sh1.Table().Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("lost-wal-1"), GroupID: makeGroupIDWithTS(clk.NowMS(), 1), AtMS: clk.NowMS(), Payload: []byte("v"),
	})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if err := sh1.PersistCommit(r1.LSN); err != nil {
		t.Fatalf("PersistCommit: %v", err)
	}
	if _, err := sh1.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}
	_ = sh1.Close()
	_ = c1.Close()
	_ = w1.Close()

	// Simulate WAL external loss: brand-new empty WAL paired with existing coldFS!
	emptyWalFS := sim.NewSimFS(sim.NewRand(403))
	w2, err := wal.Open(emptyWalFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open empty: %v", err)
	}
	c2, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("coldqueue.Open 2: %v", err)
	}
	sh2, err := OpenShard(ctx, ShardOptions{ShardID: 9, VShard: 9, WAL: w2, Cold: c2, Clock: clk})
	if err != nil {
		t.Fatalf("OpenShard external loss: %v", err)
	}
	if !sh2.NeedsCatchup() || !sh2.IsFenced() {
		t.Fatalf("expected NeedsCatchup=true & IsFenced=true on WAL external loss")
	}
	if !c2.HasInstallMarker() {
		t.Fatalf("expected durable install marker written on WAL external loss")
	}
	sh2.Unfence(0)
	if !sh2.IsFenced() {
		t.Fatalf("Unfence must not clear fence while NeedsCatchup is true")
	}
	_ = sh2.Close()
	_ = c2.Close()
	_ = w2.Close()

	// Double crash reopen: install marker MUST remain set and keep NeedsCatchup=true!
	w3, err := wal.Open(emptyWalFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open 3: %v", err)
	}
	defer func() { _ = w3.Close() }()
	c3, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("coldqueue.Open 3: %v", err)
	}
	defer func() { _ = c3.Close() }()
	sh3, err := OpenShard(ctx, ShardOptions{ShardID: 9, VShard: 9, WAL: w3, Cold: c3, Clock: clk})
	if err != nil {
		t.Fatalf("OpenShard double crash: %v", err)
	}
	defer func() { _ = sh3.Close() }()
	if !sh3.NeedsCatchup() || !sh3.IsFenced() || !c3.HasInstallMarker() {
		t.Fatalf("double crash must preserve install marker, NeedsCatchup, and fence")
	}
}

func TestQueueExtendLeaseVsScavengeRace(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _, _ := newTestTable(t)

	ptr := makePtr(4, 0, 501)
	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)

	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("race-ext"), GroupID: gid, AtMS: now, Payload: []byte("body"),
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	clm, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer: ptr, MaxItems: 1, LeaseTTLMS: 2000, ClientID: "w1",
	})
	if err != nil || len(clm.Items) != 1 {
		t.Fatalf("ClaimBatch: %+v err=%v", clm, err)
	}
	it := clm.Items[0]

	// Advance clock past lease expiry (Option A: token remains valid until Scavenge commits).
	clk.Advance(3 * time.Second)

	// Hook between DetectExpiredLeases and Scavenge staging OpRequeue: ExtendLease commits first!
	var extended atomic.Bool
	sim.SetPointHook(func(point string) {
		if point == "queue.scavenge.before_stage" && extended.CompareAndSwap(false, true) {
			if eErr := tbl.ExtendLease(ctx, queue.ExtendLeaseReq{
				ItemIDHash:    it.ItemIDHash,
				LeaseToken:    it.LeaseToken,
				NewLeaseTTLMS: 10_000,
				ClientID:      "w1",
			}); eErr != nil {
				t.Errorf("racing ExtendLease failed: %v", eErr)
			}
		}
	})
	defer sim.SetPointHook(nil)

	scav, err := tbl.Scavenge(ctx, queue.ScavengeReq{MaxItems: 10})
	if err != nil {
		t.Fatalf("Scavenge: %v", err)
	}
	if !extended.Load() {
		t.Fatalf("expected queue.scavenge.before_stage hook to fire")
	}
	if scav.Requeued != 0 || scav.ConfirmedRequeued != 0 {
		t.Fatalf("stale Scavenge must be a no-op after racing ExtendLease, got %+v", scav)
	}
	if tbl.Stats().InProgCount != 1 || tbl.Stats().BacklogSize != 0 {
		t.Fatalf("renewed lease was wrongly evicted: stats=%+v", tbl.Stats())
	}
	// Original token must still Ack cleanly.
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken, ClientID: "w1"}); err != nil {
		t.Fatalf("AckLease after racing scavenge failed: %v", err)
	}
}

func TestQueueParkBucketVsClaimBatchRace(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _, _ := newTestTable(t)

	ptr := makePtr(4, 1, 502)
	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)

	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("race-park"), GroupID: gid, AtMS: now, Payload: []byte("body"),
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	var parked atomic.Bool
	sim.SetPointHook(func(point string) {
		if point == "queue.claim.before_stage" && parked.CompareAndSwap(false, true) {
			if pErr := tbl.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptr, TTLMS: 4000}); pErr != nil {
				t.Errorf("racing ParkBucket failed: %v", pErr)
			}
		}
	})
	defer sim.SetPointHook(nil)

	clm, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 5, ClientID: "w1"})
	if err != nil {
		t.Fatalf("ClaimBatch: %v", err)
	}
	if !parked.Load() {
		t.Fatalf("expected queue.claim.before_stage hook to fire")
	}
	if len(clm.Items) != 0 || !clm.Parked {
		t.Fatalf("ClaimBatch must reject items when racing ParkBucket committed first: %+v", clm)
	}
	if tbl.Stats().InProgCount != 0 || tbl.Stats().BacklogSize != 1 {
		t.Fatalf("item state corrupted after park/claim race: stats=%+v", tbl.Stats())
	}
}

func TestQueueCommitLeaseAllOrNothingAndArenaExhaustion(t *testing.T) {
	ctx := context.Background()

	t.Run("duplicate_successor_aborts_atomically", func(t *testing.T) {
		tbl, log, clk, _, _ := newTestTable(t)
		ptr := makePtr(5, 0, 601)
		now := clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)

		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: []byte("P"), GroupID: gid, AtMS: now, Payload: []byte("p")}); err != nil {
			t.Fatalf("Enqueue P: %v", err)
		}
		clm, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, ClientID: "w1"})
		if err != nil || len(clm.Items) != 1 {
			t.Fatalf("Claim P: %v", err)
		}
		p := clm.Items[0]

		// Pre-enqueue S2 so S2 collides at apply time!
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: []byte("S2"), GroupID: gid, AtMS: now, Payload: []byte("s2")}); err != nil {
			t.Fatalf("Enqueue S2: %v", err)
		}
		// Craft CommitLease(P, [S1, S2]) directly via AddReplicated to test apply-time atomicity!
		muts := []Mutation{
			{Op: OpAckLease, ItemIDHash: p.ItemIDHash, LeaseToken: p.LeaseToken, NowMS: now},
			{Op: OpEnqueue, Pointer: ptr, GroupID: gid, ItemIDHash: queue.HashItemID([]byte("S1")), ItemID: []byte("S1"), AtMS: now, NowMS: now, Payload: []byte("s1")},
			{Op: OpEnqueue, Pointer: ptr, GroupID: gid, ItemIDHash: queue.HashItemID([]byte("S2")), ItemID: []byte("S2"), AtMS: now, NowMS: now, Payload: []byte("s2")},
		}
		payload := AppendMutations(nil, muts)
		lsn := log.LastLSN() + 1
		if err := tbl.AddReplicated(lsn, payload); err != nil {
			t.Fatalf("AddReplicated: %v", err)
		}
		if err := tbl.Commit(lsn); err != nil {
			t.Fatalf("Commit: %v", err)
		}
		// P must STILL be leased (NOT acked!) and S1 must NOT exist!
		if _, ok := tbl.inProg.Validate(p.ItemIDHash, p.LeaseToken); !ok {
			t.Fatalf("P was acked despite S2 duplicate failure!")
		}
		if tbl.Stats().BacklogSize != 1 { // only original S2
			t.Fatalf("S1 leaked on atomic CommitLease abort: BacklogSize=%d", tbl.Stats().BacklogSize)
		}
	})

	t.Run("arena_exhaustion_primary_and_replay_preserves_appliedLSN", func(t *testing.T) {
		// 2 Class-0 chunks max arena capacity.
		tbl, log, clk, _, _ := newTestTable(t, func(o *TableOptions) {
			o.Cold = nil // pure DRAM to exercise hard arena cap
			o.ArenaMaxBytes = 2 * int64(arenaClassSizes[0])
		})
		ptr := makePtr(5, 1, 602)
		now := clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)

		// Fill 2 chunks (P + Q).
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: []byte("P"), GroupID: gid, AtMS: now, Payload: []byte("a")}); err != nil {
			t.Fatalf("Enqueue P: %v", err)
		}
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: []byte("Q"), GroupID: gid, AtMS: now, Payload: []byte("b")}); err != nil {
			t.Fatalf("Enqueue Q: %v", err)
		}
		// Primary pre-check rejects 3rd item with ErrArenaFull BEFORE writing WAL!
		lsnBefore := log.LastLSN()
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: []byte("R"), GroupID: gid, AtMS: now, Payload: []byte("c")}); !errors.Is(err, queue.ErrArenaFull) {
			t.Fatalf("expected ErrArenaFull on primary Enqueue, got %v", err)
		}
		if log.LastLSN() != lsnBefore {
			t.Fatalf("primary ErrArenaFull must NOT write WAL: before=%d after=%d", lsnBefore, log.LastLSN())
		}

		// Claim P so P is inProg (still occupies 1 chunk; Q occupies 1 chunk -> 8 KiB full).
		clm, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, ClientID: "w1"})
		if err != nil || len(clm.Items) != 1 {
			t.Fatalf("Claim P: %v", err)
		}
		p := clm.Items[0]

		// Replicated CommitLease(P, [S1, S2]) needs 2 pre-allocated chunks -> must fail with ErrArenaFull
		// WITHOUT mutating P or advancing appliedLSN!
		appliedBefore := tbl.Stats().AppliedLSN
		muts := []Mutation{
			{Op: OpAckLease, ItemIDHash: p.ItemIDHash, LeaseToken: p.LeaseToken, NowMS: now},
			{Op: OpEnqueue, Pointer: ptr, GroupID: gid, ItemIDHash: queue.HashItemID([]byte("S1")), ItemID: []byte("S1"), AtMS: now, NowMS: now, Payload: []byte("s1")},
			{Op: OpEnqueue, Pointer: ptr, GroupID: gid, ItemIDHash: queue.HashItemID([]byte("S2")), ItemID: []byte("S2"), AtMS: now, NowMS: now, Payload: []byte("s2")},
		}
		lsn := log.LastLSN() + 1
		if err := tbl.AddReplicated(lsn, AppendMutations(nil, muts)); err != nil {
			t.Fatalf("AddReplicated: %v", err)
		}
		if err := tbl.Commit(lsn); !errors.Is(err, queue.ErrArenaFull) {
			t.Fatalf("expected ErrArenaFull from Commit, got %v", err)
		}
		if tbl.Stats().AppliedLSN != appliedBefore {
			t.Fatalf("appliedLSN advanced on ErrArenaFull: before=%d after=%d", appliedBefore, tbl.Stats().AppliedLSN)
		}
		if _, ok := tbl.inProg.Validate(p.ItemIDHash, p.LeaseToken); !ok {
			t.Fatalf("P must remain leased when CommitLease hits ErrArenaFull!")
		}

		// Free Q's chunk (via direct arena cap lift simulation: expand? No, just cancel Q wouldn't work while lsn is ahead in overlay;
		// verify record stayed in overlay and LastApplyError == ErrArenaFull).
		if !errors.Is(tbl.LastApplyError(), queue.ErrArenaFull) {
			t.Fatalf("expected LastApplyError=ErrArenaFull, got %v", tbl.LastApplyError())
		}
	})
}

func TestQueueStrictNormalColdOrderingAndRetryCounters(t *testing.T) {
	ctx := context.Background()
	_, _, clk, _, _, _, sh := openTestShardEnv(t, 701, false, func(o *ShardOptions) {
		o.MaxKHot = 2
		o.MinKHot = 2
		o.AutoPersist = true
	})
	tbl := sh.Table()
	ptr := makePtr(6, 0, 701)
	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)

	// 1. Enqueue 4 items with AtMS = now+100, now+200, now+300, now+400 -> tail (300, 400) spills to LaneNormal.
	//    coldTailMaxAtMS becomes now+400.
	for i := 1; i <= 4; i++ {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("ord-%d", i)),
			GroupID: gid,
			AtMS:    now + int64(i*100),
			Payload: []byte("v"),
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}
	if tbl.Stats().ColdItemCount == 0 {
		t.Fatalf("expected tail items spilled to cold")
	}

	// 2. Now enqueue out-of-order urgent items with AtMS = now+150, now+250, now+350 (all < coldTailMaxAtMS = now+400!)
	//    and push > 2*K_hot so overflow routes to LanePriority instead of breaking NormalColdFIFO order!
	for _, off := range []int64{150, 250, 350, 50, 75} {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("urg-%d", off)),
			GroupID: gid,
			AtMS:    now + off,
			Payload: []byte("u"),
		}); err != nil {
			t.Fatalf("Enqueue urg-%d: %v", off, err)
		}
	}

	// Claim all 9 items (advance clock so all are due) and verify strictly non-decreasing AtMS order!
	clk.Advance(time.Second)
	var gotAt []int64
	for len(gotAt) < 9 {
		clm, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err != nil {
			t.Fatalf("ClaimBatch: %v", err)
		}
		if len(clm.Items) == 0 {
			t.Fatalf("expected 9 items, stopped at %d", len(gotAt))
		}
		gotAt = append(gotAt, clm.Items[0].AtMS)
		if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: clm.Items[0].ItemIDHash, LeaseToken: clm.Items[0].LeaseToken}); err != nil {
			t.Fatalf("AckLease: %v", err)
		}
	}
	for i := 1; i < len(gotAt); i++ {
		if gotAt[i] < gotAt[i-1] {
			t.Fatalf("cold ordering violated: gotAt=%v", gotAt)
		}
	}

	// 3. Retry counters (Attempt, ScavengeCount, ProvisionalExpiries) preserved across cold spill & refill!
	ptr2 := makePtr(6, 1, 702)
	now2 := clk.NowMS()
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr2, ItemID: []byte("retry-item"), GroupID: gid, AtMS: now2 + 500, Payload: []byte("r"),
	}); err != nil {
		t.Fatalf("Enqueue retry-item: %v", err)
	}
	// Provisional claim -> expire -> scavenge => ProvisionalExpiries = 1, Attempt = 0, ScavengeCount = 0.
	clk.Advance(time.Second)
	c1, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr2, MaxItems: 1, Provisional: true, LeaseTTLMS: 500, ClientID: "w1"})
	if err != nil || len(c1.Items) != 1 {
		t.Fatalf("Claim prov: %+v err=%v", c1, err)
	}
	clk.Advance(time.Second)
	if _, err := tbl.Scavenge(ctx, queue.ScavengeReq{MaxItems: 10}); err != nil {
		t.Fatalf("Scavenge prov: %v", err)
	}
	// Confirmed claim -> expire -> scavenge => ProvisionalExpiries = 1, Attempt = 0, ScavengeCount = 1.
	c2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr2, MaxItems: 1, Provisional: false, LeaseTTLMS: 500, ClientID: "w1"})
	if err != nil || len(c2.Items) != 1 {
		t.Fatalf("Claim conf: %+v err=%v", c2, err)
	}
	clk.Advance(time.Second)
	if _, err := tbl.Scavenge(ctx, queue.ScavengeReq{MaxItems: 10, RequeueDelayMS: 1000}); err != nil {
		t.Fatalf("Scavenge conf: %v", err)
	}
	// Push 3 earlier items onto ptr2 so "retry-item" (with later AtMS) spills to ColdQueueStore!
	now3 := clk.NowMS()
	for i := 0; i < 3; i++ {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr2, ItemID: []byte(fmt.Sprintf("front-%d", i)), GroupID: gid, AtMS: now3 + int64(i), Payload: []byte("f"),
		}); err != nil {
			t.Fatalf("Enqueue front %d: %v", i, err)
		}
	}
	if tbl.Stats().ColdItemCount == 0 {
		t.Fatalf("expected retry-item to spill to cold")
	}
	// Advance clock, claim & ack front items, then refill and claim retry-item from cold!
	clk.Advance(5 * time.Second)
	var found *queue.ClaimedItem
	for i := 0; i < 4; i++ {
		clm, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr2, MaxItems: 1})
		if err != nil || len(clm.Items) != 1 {
			t.Fatalf("Claim %d: %+v err=%v", i, clm, err)
		}
		if string(clm.Items[0].ItemID) == "retry-item" {
			cp := clm.Items[0]
			found = &cp
		}
		_ = tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: clm.Items[0].ItemIDHash, LeaseToken: clm.Items[0].LeaseToken})
	}
	if found == nil {
		t.Fatalf("retry-item not recovered from cold")
	}
	if found.Attempt != 0 || found.ScavengeCount != 1 || found.ProvisionalExpiries != 1 {
		t.Fatalf("retry counters lost across cold spill/refill: Attempt=%d Scavenge=%d ProvExp=%d (want 0/1/1)",
			found.Attempt, found.ScavengeCount, found.ProvisionalExpiries)
	}
}

func TestQueueInTransitAtomicHandoffPopAndL0(t *testing.T) {
	ctx := context.Background()

	t.Run("pop_after_detach_cancel_no_double_decrement", func(t *testing.T) {
		_, _, clk, _, _, _, sh := openTestShardEnv(t, 801, false, func(o *ShardOptions) {
			o.MaxKHot = 2
			o.MinKHot = 2
			o.AutoPersist = true
		})
		tbl := sh.Table()
		ptr := makePtr(7, 0, 801)
		now := clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)

		for i := 0; i < 4; i++ {
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr, ItemID: []byte(fmt.Sprintf("p-%d", i)), GroupID: gid, AtMS: now + int64(i*10), Payload: []byte("v"),
			}); err != nil {
				t.Fatalf("Enqueue %d: %v", i, err)
			}
		}
		// Claim & ack hot items (p-0, p-1) so only cold items (p-2, p-3) remain!
		clk.Advance(time.Second)
		c0, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 2})
		if err != nil || len(c0.Items) != 2 {
			t.Fatalf("Claim initial: %+v err=%v", c0, err)
		}
		for _, it := range c0.Items {
			_ = tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken})
		}

		// Cancel p-2 right at queue.pop.after_detach!
		p2Hash := queue.HashItemID([]byte("p-2"))
		var hooked atomic.Bool
		sim.SetPointHook(func(point string) {
			if point == "queue.pop.after_detach" && hooked.CompareAndSwap(false, true) {
				if cErr := tbl.CancelItem(ctx, queue.CancelItemReq{Pointer: ptr, ItemIDHash: p2Hash, GroupID: gid}); cErr != nil {
					t.Errorf("CancelItem during pop.after_detach: %v", cErr)
				}
			}
		})
		defer sim.SetPointHook(nil)

		clm, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 5})
		if err != nil {
			t.Fatalf("ClaimBatch: %v", err)
		}
		if !hooked.Load() {
			t.Fatalf("expected queue.pop.after_detach hook to fire")
		}
		if len(clm.Items) != 1 || string(clm.Items[0].ItemID) != "p-3" {
			t.Fatalf("expected only p-3 claimed (p-2 canceled in-transit), got %+v", clm.Items)
		}
		if tbl.Stats().BacklogSize != 0 {
			t.Fatalf("BacklogSize drift (double decrement?): got %d, want 0", tbl.Stats().BacklogSize)
		}
	})

	t.Run("pop_after_detach_checkpoint_zero_loss", func(t *testing.T) {
		_, _, clk, _, _, _, sh := openTestShardEnv(t, 802, false, func(o *ShardOptions) {
			o.MaxKHot = 2
			o.MinKHot = 2
			o.AutoPersist = true
		})
		tbl := sh.Table()
		ptr := makePtr(7, 1, 802)
		now := clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)

		for i := 0; i < 4; i++ {
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr, ItemID: []byte(fmt.Sprintf("pc-%d", i)), GroupID: gid, AtMS: now + int64(i*10), Payload: []byte("v"),
			}); err != nil {
				t.Fatalf("Enqueue %d: %v", i, err)
			}
		}
		clk.Advance(time.Second)
		c0, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 2})
		if err != nil || len(c0.Items) != 2 {
			t.Fatalf("Claim initial: %v", err)
		}
		for _, it := range c0.Items {
			_ = tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken})
		}

		// Take a 0x13 checkpoint right during queue.pop.after_detach!
		var capturedCkpt coldqueue.CheckpointData
		var hooked atomic.Bool
		sim.SetPointHook(func(point string) {
			if point == "queue.pop.after_detach" && hooked.CompareAndSwap(false, true) {
				ck, wrote, cErr := tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN)
				if cErr != nil || !wrote {
					t.Errorf("SpillAndCheckpoint in pop.after_detach: wrote=%v err=%v", wrote, cErr)
				}
				capturedCkpt = ck
			}
		})
		defer sim.SetPointHook(nil)

		if _, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 2}); err != nil {
			t.Fatalf("ClaimBatch: %v", err)
		}
		if !hooked.Load() {
			t.Fatalf("expected queue.pop.after_detach hook to fire")
		}

		// Restore captured checkpoint into a fresh Table: MUST contain BOTH pc-2 and pc-3!
		tbl2, err := NewTable(TableOptions{
			Log:              NewLocalLog(),
			Clock:            clk,
			LeaseTokenPrefix: queue.LeaseTokenPrefixForShard(sh.ShardID()),
		})
		if err != nil {
			t.Fatalf("NewTable restore: %v", err)
		}
		defer func() { _ = tbl2.Close() }()
		if err := tbl2.RestoreFromCheckpoint(capturedCkpt); err != nil {
			t.Fatalf("RestoreFromCheckpoint: %v", err)
		}
		if tbl2.Stats().BacklogSize != 2 {
			t.Fatalf("in-transit popped items lost in 0x13 checkpoint: BacklogSize=%d, want 2", tbl2.Stats().BacklogSize)
		}
	})

	t.Run("l0_after_detach_cancel_and_checkpoint", func(t *testing.T) {
		tbl, _, clk, _, _ := newTestTable(t)
		ptr := makePtr(7, 2, 803)
		now := clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)

		// Enqueue 2 items into L0 (20s in the future).
		for i := 0; i < 2; i++ {
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr, ItemID: []byte(fmt.Sprintf("l0-%d", i)), GroupID: gid, AtMS: now + 20_000 + int64(i), Payload: []byte("v"),
			}); err != nil {
				t.Fatalf("Enqueue l0-%d: %v", i, err)
			}
		}
		if tbl.Stats().L0ItemCount != 2 {
			t.Fatalf("expected L0ItemCount=2, got %d", tbl.Stats().L0ItemCount)
		}

		// Advance clock so both are due; at queue.l0.after_detach, take a 0x13 checkpoint AND cancel l0-0!
		clk.Advance(20 * time.Second)
		l0ZeroHash := queue.HashItemID([]byte("l0-0"))
		var ckptBeforeCancel coldqueue.CheckpointData
		var hooked atomic.Bool
		sim.SetPointHook(func(point string) {
			if point == "queue.l0.after_detach" && hooked.CompareAndSwap(false, true) {
				ck, wrote, cErr := tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN)
				if cErr != nil || !wrote {
					t.Errorf("SpillAndCheckpoint in l0.after_detach: wrote=%v err=%v", wrote, cErr)
				}
				ckptBeforeCancel = ck
				if cErr := tbl.CancelItem(ctx, queue.CancelItemReq{Pointer: ptr, ItemIDHash: l0ZeroHash, GroupID: gid}); cErr != nil {
					t.Errorf("CancelItem in l0.after_detach: %v", cErr)
				}
			}
		})
		defer sim.SetPointHook(nil)

		promoted, err := tbl.PromoteDue(ctx, clk.NowMS())
		if err != nil {
			t.Fatalf("PromoteDue: %v", err)
		}
		if !hooked.Load() {
			t.Fatalf("expected queue.l0.after_detach hook to fire")
		}
		if promoted != 1 {
			t.Fatalf("expected 1 promoted (l0-0 canceled in-transit), got %d", promoted)
		}
		if tbl.Stats().BacklogSize != 1 || tbl.Stats().HotItemCount != 1 || tbl.Stats().L0ItemCount != 0 {
			t.Fatalf("L0 in-transit accounting mismatch: stats=%+v", tbl.Stats())
		}
		if tbl.Stats().AllocatedHotChunks != 1 {
			t.Fatalf("arena leak on canceled in-transit L0 item: chunks=%d", tbl.Stats().AllocatedHotChunks)
		}

		// Checkpoint taken before cancel during l0.after_detach MUST preserve both items!
		tbl2, _, _, _, _ := newTestTable(t)
		if err := tbl2.RestoreFromCheckpoint(ckptBeforeCancel); err != nil {
			t.Fatalf("RestoreFromCheckpoint: %v", err)
		}
		if tbl2.Stats().BacklogSize != 2 {
			t.Fatalf("in-transit L0 items lost in 0x13 checkpoint: BacklogSize=%d, want 2", tbl2.Stats().BacklogSize)
		}
	})
}

func TestQueueColdRefillForwardProgressAndArenaFullStop(t *testing.T) {
	ctx := context.Background()

	t.Run("forward_progress_past_100pct_canceled_cold_batch", func(t *testing.T) {
		_, _, clk, _, _, _, sh := openTestShardEnv(t, 901, false, func(o *ShardOptions) {
			o.MaxKHot = 2
			o.MinKHot = 2
			o.AutoPersist = true
		})
		tbl := sh.Table()
		ptr := makePtr(8, 0, 901)
		now := clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)

		// Enqueue 12 items: first 2 stay hot, items 2..11 spill to cold.
		for i := 0; i < 12; i++ {
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr, ItemID: []byte(fmt.Sprintf("fp-%02d", i)), GroupID: gid, AtMS: now + int64(i*10), Payload: []byte("v"),
			}); err != nil {
				t.Fatalf("Enqueue %d: %v", i, err)
			}
		}
		// Cancel items 0..9 (including hot items AND first 8 cold items!), leaving only fp-10 and fp-11 live in cold.
		for i := 0; i < 10; i++ {
			if err := tbl.CancelItem(ctx, queue.CancelItemReq{
				Pointer: ptr, ItemIDHash: queue.HashItemID([]byte(fmt.Sprintf("fp-%02d", i))), GroupID: gid,
			}); err != nil {
				t.Fatalf("CancelItem %d: %v", i, err)
			}
		}
		clk.Advance(time.Second)
		clm, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 5})
		if err != nil {
			t.Fatalf("ClaimBatch: %v", err)
		}
		if len(clm.Items) != 2 || string(clm.Items[0].ItemID) != "fp-10" || string(clm.Items[1].ItemID) != "fp-11" {
			t.Fatalf("expected forward progress to fp-10 & fp-11, got %+v", clm.Items)
		}
	})

	t.Run("arena_full_during_refill_preserves_uninserted_items", func(t *testing.T) {
		// 3 Class-0 chunks arena cap; MaxKHot = 2 -> 3rd item spills to cold,
		// so we can load 6 items total (2 hot + 4 cold), then test refill under tight arena!
		_, _, clk, _, _, _, sh := openTestShardEnv(t, 902, false, func(o *ShardOptions) {
			o.MaxKHot = 2
			o.MinKHot = 2
			o.ArenaMaxBytes = 3 * int64(arenaClassSizes[0]) // 3 chunks max
			o.AutoPersist = true
		})
		tbl := sh.Table()
		ptr := makePtr(8, 1, 902)
		now := clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)

		for i := 0; i < 6; i++ {
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr, ItemID: []byte(fmt.Sprintf("af-%d", i)), GroupID: gid, AtMS: now + int64(i*10), Payload: []byte("v"),
			}); err != nil {
				t.Fatalf("Enqueue %d: %v", i, err)
			}
		}
		if tbl.Stats().BacklogSize != 6 {
			t.Fatalf("expected 6 items, got %d", tbl.Stats().BacklogSize)
		}
		// Claim and ack all 6 items one-by-one (even when refill requests more than remaining arena capacity!).
		clk.Advance(time.Second)
		seen := make(map[string]bool)
		for len(seen) < 6 {
			clm, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 2})
			if err != nil {
				t.Fatalf("ClaimBatch: %v", err)
			}
			if len(clm.Items) == 0 {
				t.Fatalf("lost items during arena-constrained refill: got %d/6", len(seen))
			}
			for _, it := range clm.Items {
				seen[string(it.ItemID)] = true
				if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
					t.Fatalf("AckLease: %v", err)
				}
			}
		}
		if tbl.Stats().BacklogSize != 0 || tbl.Stats().InProgCount != 0 || tbl.Stats().AllocatedHotChunks != 0 {
			t.Fatalf("non-zero state at quiescence: stats=%+v", tbl.Stats())
		}
	})
}

func TestQueueShardFinishRaceWithFenceAndTruncateWAL(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name               string
		autoPersist        bool
		autoPersistInWAL   bool
		expectTruncateFail bool
	}{
		{
			name:               "auto_persist",
			autoPersist:        true,
			autoPersistInWAL:   false,
			expectTruncateFail: false,
		},
		{
			name:               "auto_commit_no_persist",
			autoPersist:        false,
			autoPersistInWAL:   false,
			expectTruncateFail: false,
		},
		{
			name:               "auto_persist_in_wal",
			autoPersist:        true,
			autoPersistInWAL:   true,
			expectTruncateFail: true,
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, clk, _, _, _, sh := openTestShardEnv(t, uint64(910+i), false, func(o *ShardOptions) {
				o.AutoPersist = tc.autoPersist
				o.AutoPersistInWAL = tc.autoPersistInWAL
			})
			tbl := sh.Table()
			ptr := makePtr(9, 1, uint64(910+i))
			now := clk.NowMS()
			gid := makeGroupIDWithTS(now, 1)

			r1, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr, ItemID: []byte("item-1"), GroupID: gid, AtMS: now, Payload: []byte("v1"),
			})
			if err != nil {
				t.Fatalf("Enqueue item-1: %v", err)
			}
			if !tc.autoPersist {
				if err := sh.PersistCommit(r1.LSN); err != nil {
					t.Fatalf("PersistCommit(r1): %v", err)
				}
			}

			// Interleave Fence() + TruncateWAL(r1.LSN) right after WaitDurable and
			// the unlocked fence check in Shard.Finish, before Finish takes stageMu.RLock.
			var hooked atomic.Bool
			var truncErr error
			sim.SetPointHook(func(point string) {
				if point == "shard.finish.before_commit" && hooked.CompareAndSwap(false, true) {
					_, _, _, _ = sh.Fence()
					truncErr = sh.TruncateWAL(r1.LSN)
				}
			})
			defer sim.SetPointHook(nil)

			_, enqErr := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr, ItemID: []byte("item-2"), GroupID: gid, AtMS: now, Payload: []byte("v2"),
			})
			if !hooked.Load() {
				t.Fatal("expected shard.finish.before_commit hook to fire")
			}
			if !errors.Is(enqErr, queue.ErrFenced) {
				t.Fatalf("Enqueue item-2 after Fence+TruncateWAL: err = %v, want ErrFenced (must not acknowledge truncated/fenced write)", enqErr)
			}

			if tc.expectTruncateFail {
				if !errors.Is(truncErr, wal.ErrTruncateBelowCommitted) {
					t.Fatalf("TruncateWAL(%d) with piggybacked auto-commit: err = %v, want ErrTruncateBelowCommitted", r1.LSN, truncErr)
				}
				walPersisted := sh.wal.PersistedCommittedLSN(sh.ShardID())
				if walPersisted < r1.LSN+1 || sh.DurableLSN() < r1.LSN+1 {
					t.Fatalf("expected item-2 to remain durable & committed in WAL: walPersisted=%d durable=%d", walPersisted, sh.DurableLSN())
				}
				if sh.PersistedCommittedLSN() > sh.CommittedLSN() {
					t.Fatalf("runtime PersistedCommittedLSN=%d must remain <= CommittedLSN=%d", sh.PersistedCommittedLSN(), sh.CommittedLSN())
				}
			} else {
				if truncErr != nil {
					t.Fatalf("TruncateWAL(%d): %v", r1.LSN, truncErr)
				}
				if got := sh.CommittedLSN(); got != r1.LSN {
					t.Fatalf("CommittedLSN = %d, want %d (must not advance past truncated LSN)", got, r1.LSN)
				}
				if got := tbl.appliedLSN.Load(); got != r1.LSN {
					t.Fatalf("Table.appliedLSN = %d, want %d", got, r1.LSN)
				}
				if got := tbl.committed.Load(); got != r1.LSN {
					t.Fatalf("Table.committed = %d, want %d", got, r1.LSN)
				}
				if got := sh.DurableLSN(); got != r1.LSN {
					t.Fatalf("DurableLSN = %d, want %d", got, r1.LSN)
				}
				if _, err := tbl.GetItem(ctx, queue.HashItemID([]byte("item-2"))); !errors.Is(err, queue.ErrNotFound) {
					t.Fatalf("truncated item-2 GetItem err = %v, want ErrNotFound", err)
				}
			}
		})
	}

	// Reverse interleaving: Finish acquires stageMu.RLock() first and pauses in
	// wal.ckpt Fdatasync inside PersistCommittedLSN; Fence()+TruncateWAL() must
	// block on stageMu.Lock() until Finish commits and then fail with
	// wal.ErrTruncateBelowCommitted.
	t.Run("finish_locks_stageMu_during_persist_commit", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
		baseWALFS := sim.NewSimFS(sim.NewRand(919*17 + 1))
		walFS := &ckptSyncGateFS{SimFS: baseWALFS}
		coldFS := sim.NewSimFS(sim.NewRand(919*31 + 2))
		coldFS.SetRequireAlignedIO(coldqueue.PageSize)

		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		defer w.Close()

		cold, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		defer cold.Close()

		sh, err := OpenShard(ctx, ShardOptions{
			ShardID:     919,
			VShard:      1,
			WAL:         w,
			Cold:        cold,
			Clock:       clk,
			AutoPersist: true,
		})
		if err != nil {
			t.Fatalf("OpenShard: %v", err)
		}
		defer sh.Close()

		tbl := sh.Table()
		ptr := makePtr(9, 1, 919)
		now := clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)

		r1, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte("item-1"), GroupID: gid, AtMS: now, Payload: []byte("v1"),
		})
		if err != nil {
			t.Fatalf("Enqueue item-1: %v", err)
		}

		inSync := make(chan struct{})
		releaseSync := make(chan struct{})
		walFS.arm(inSync, releaseSync)

		enqErrCh := make(chan error, 1)
		go func() {
			_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr, ItemID: []byte("item-2"), GroupID: gid, AtMS: now, Payload: []byte("v2"),
			})
			enqErrCh <- err
		}()

		// Wait until Finish is inside stageMu.RLock() -> PersistCommittedLSN -> wal.ckpt.tmp Fdatasync.
		<-inSync

		fenceDoneCh := make(chan struct{})
		truncErrCh := make(chan error, 1)
		go func() {
			_, _, _, _ = sh.Fence()
			close(fenceDoneCh)
			truncErrCh <- sh.TruncateWAL(r1.LSN)
		}()

		// Wait until Fence() has marked the shard fenced (and reached stageMu.Lock()).
		for !sh.IsFenced() {
			runtime.Gosched()
		}
		select {
		case <-fenceDoneCh:
			t.Fatal("Fence() returned while Finish still had stageMu.RLock()")
		case <-time.After(10 * time.Millisecond):
		}

		close(releaseSync)

		if err := <-enqErrCh; err != nil {
			t.Fatalf("Enqueue item-2: %v", err)
		}
		if err := <-truncErrCh; !errors.Is(err, wal.ErrTruncateBelowCommitted) {
			t.Fatalf("TruncateWAL(%d) after Finish committed: err = %v, want ErrTruncateBelowCommitted", r1.LSN, err)
		}
		if got := sh.CommittedLSN(); got != r1.LSN+1 {
			t.Fatalf("CommittedLSN = %d, want %d", got, r1.LSN+1)
		}
		if got := sh.PersistedCommittedLSN(); got != r1.LSN+1 {
			t.Fatalf("PersistedCommittedLSN = %d, want %d", got, r1.LSN+1)
		}
		if _, err := tbl.GetItem(ctx, queue.HashItemID([]byte("item-2"))); err != nil {
			t.Fatalf("committed item-2 missing: %v", err)
		}
	})
}

type ckptSyncGateFS struct {
	*sim.SimFS
	mu      sync.Mutex
	armed   bool
	inSync  chan struct{}
	release chan struct{}
}

func (f *ckptSyncGateFS) arm(inSync, release chan struct{}) {
	f.mu.Lock()
	f.armed = true
	f.inSync = inSync
	f.release = release
	f.mu.Unlock()
}

func (f *ckptSyncGateFS) Open(name string) (sys.File, error) {
	inner, err := f.SimFS.Open(name)
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(name, "wal.ckpt") {
		return inner, nil
	}
	return &ckptSyncGateFile{File: inner, fs: f}, nil
}

type ckptSyncGateFile struct {
	sys.File
	fs *ckptSyncGateFS
}

func (cf *ckptSyncGateFile) Fdatasync() error {
	cf.fs.mu.Lock()
	shouldBlock := cf.fs.armed
	inSync := cf.fs.inSync
	release := cf.fs.release
	if shouldBlock {
		cf.fs.armed = false
	}
	cf.fs.mu.Unlock()
	if shouldBlock {
		close(inSync)
		<-release
	}
	return cf.File.Fdatasync()
}

// testStageOnlyLog is a test-only Log wrapper used by deterministic pipeline
// and truncation tests to stage records into WAL + overlay without committing.
type testStageOnlyLog struct {
	sh *Shard
}

func (l *testStageOnlyLog) Stage(payload []byte) (Staged, error) {
	return l.sh.Stage(payload)
}

func (l *testStageOnlyLog) Finish(_ context.Context, s Staged) error {
	if s.LSN == 0 {
		return nil
	}
	return l.sh.FlushWAL()
}

func init() {
	testAllowUncommittedOutcome = func(log Log) bool {
		if _, ok := log.(*testStageOnlyLog); ok {
			return true
		}
		if ll, ok := log.(*LocalLog); ok {
			ll.mu.Lock()
			auto := ll.AutoCommit
			ll.mu.Unlock()
			return !auto
		}
		return false
	}
}

func (l *testStageOnlyLog) WaitCommitted(ctx context.Context, lsn uint64) error {
	return l.sh.WaitCommitted(ctx, lsn)
}

func setTestStageOnly(sh *Shard, enabled bool) {
	if sh == nil || sh.adapter == nil {
		return
	}
	var log Log = sh.adapter.logBridge
	if enabled {
		log = &testStageOnlyLog{sh: sh}
	}
	sh.adapter.baseOpts.Log = log
	if tbl := sh.Table(); tbl != nil {
		tbl.log = log
	}
	sh.EnableCommitTracking(enabled)
}

// an early ErrDuplicateItem would hide a paused, fenced, or unhealthy shard.
func TestQueueShardDuplicateEnqueueRespectsPausedFencedUnhealthy(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(8101))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	sh, err := OpenShard(ctx, ShardOptions{
		ShardID: 81,
		VShard:  81,
		WAL:     w,
		Clock:   clk,
		Term:    1,
	})
	if err != nil {
		t.Fatalf("OpenShard: %v", err)
	}
	defer func() { _ = sh.Close() }()

	ptr := makePtr(1, 81, 8101)
	now := clk.NowMS()
	dupReq := queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("dup-item-1"),
		GroupID: makeGroupIDWithTS(now, 1),
		AtMS:    now,
		Payload: []byte("p1"),
	}
	if _, err := sh.Table().Enqueue(ctx, dupReq); err != nil {
		t.Fatalf("initial Enqueue: %v", err)
	}

	// Sanity: healthy unfenced duplicate returns ErrDuplicateItem.
	if _, err := sh.Table().Enqueue(ctx, dupReq); !errors.Is(err, queue.ErrDuplicateItem) {
		t.Fatalf("healthy duplicate Enqueue err=%v, want ErrDuplicateItem", err)
	}

	// 1. Paused ops: duplicate Enqueue must fail with ErrFenced (not ErrDuplicateItem).
	sh.rt.PauseAndDrainOps()
	_, err = sh.Table().Enqueue(ctx, dupReq)
	sh.rt.ResumeOps()
	if !errors.Is(err, queue.ErrFenced) {
		t.Fatalf("duplicate Enqueue while ops paused err=%v, want ErrFenced", err)
	}

	// 2. Fenced shard: duplicate Enqueue must fail with ErrFenced (not ErrDuplicateItem).
	if _, _, _, err := sh.Fence(); err != nil {
		t.Fatalf("Fence: %v", err)
	}
	if _, err := sh.Table().Enqueue(ctx, dupReq); !errors.Is(err, queue.ErrFenced) {
		t.Fatalf("duplicate Enqueue while fenced err=%v, want ErrFenced", err)
	}
	sh.Unfence(2)

	// 3. Unhealthy shard: duplicate Enqueue must fail with latched fatal error (not ErrDuplicateItem).
	sh.rt.RecordReadError(ErrColdIndexCorrupt)
	if _, err := sh.Table().Enqueue(ctx, dupReq); !errors.Is(err, ErrColdIndexCorrupt) {
		t.Fatalf("duplicate Enqueue while unhealthy err=%v, want ErrColdIndexCorrupt", err)
	}
}

// FlushPendingReplicatedContext uses rt.TrackFlush so Close cannot finish
// while a flush is starting.
func TestQueueShardFlushPendingReplicatedContextCloseRace(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	for iter := range 16 {
		walFS := sim.NewSimFS(sim.NewRand(uint64(8200 + iter)))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		sh, err := OpenShard(ctx, ShardOptions{
			ShardID:     82,
			VShard:      82,
			WAL:         w,
			Clock:       clk,
			Term:        1,
			StartFenced: true,
			DeferApply:  true,
		})
		if err != nil {
			_ = w.Close()
			t.Fatalf("OpenShard: %v", err)
		}
		sh.UnfenceFollower(1)

		ptr := makePtr(1, 82, 8201)
		now := clk.NowMS()
		p1 := AppendMutations(nil, []Mutation{makeTestEnqueueMutation(ptr, "race-1", now, now, 1, []byte("v"))})
		rec := makeReplicatedQueueRecord(82, 1, 1, 0, p1)
		if err := sh.ApplyReplicatedWithCommit([]wal.Record{rec}, 1); err != nil {
			_ = sh.Close()
			_ = w.Close()
			t.Fatalf("ApplyReplicatedWithCommit: %v", err)
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_ = sh.FlushPendingReplicatedContext(ctx)
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_ = sh.Close()
		}()
		close(start)
		wg.Wait()
		_ = w.Close()
	}
}

// TestQueueShardStageRejectsWhenLastApplyErrorSet is a regression test for
// Shard.Stage must reject staging with queue.ErrFenced when the active
// Table has a non-validation LastApplyError set, without appending to the WAL.
func TestQueueShardStageRejectsWhenLastApplyErrorSet(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(8301))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	sh, err := OpenShard(ctx, ShardOptions{
		ShardID: 83,
		VShard:  83,
		WAL:     w,
		Clock:   clk,
		Term:    1,
	})
	if err != nil {
		t.Fatalf("OpenShard: %v", err)
	}
	defer func() { _ = sh.Close() }()

	// Latch a transient apply error on the active Table.
	arenaErr := queue.ErrArenaFull
	sh.Table().lastApplyErr.Store(&arenaErr)

	ptr := makePtr(1, 83, 8301)
	now := clk.NowMS()
	payload := AppendMutations(nil, []Mutation{makeTestEnqueueMutation(ptr, "blocked-by-apply-err", now, now, 1, []byte("p"))})

	_, err = sh.Stage(payload)
	if !errors.Is(err, queue.ErrFenced) {
		t.Fatalf("Stage with LastApplyError=%v returned %v, want ErrFenced", arenaErr, err)
	}
	_, dur, staged, _ := sh.WALState()
	if dur != 0 || staged != 0 {
		t.Fatalf("Stage appended to WAL despite LastApplyError: durable=%d staged=%d", dur, staged)
	}
}

// TestQueueTableCommitAndWaitPendingEnqueueRespectRuntimePauseAndHealth is a
// Table.Commit and Table.waitPendingEnqueue must
// route apply through shard.Runtime so PauseAndDrainApply and fatal health
// latch block ALL caller-side applies.
func TestQueueTableCommitAndWaitPendingEnqueueRespectRuntimePauseAndHealth(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(8401))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:        84,
		VShard:         84,
		WAL:            w,
		Clock:          clk,
		Term:           1,
		CommitTracking: true,
		DeferApply:     false,
	})
	if err != nil {
		t.Fatalf("OpenShard: %v", err)
	}
	defer func() { _ = sh.Close() }()

	ptr := makePtr(1, 84, 8401)
	now := clk.NowMS()
	p1 := AppendMutations(nil, []Mutation{makeTestEnqueueMutation(ptr, "p8-1", now, now, 1, []byte("v1"))})
	rec1 := makeReplicatedQueueRecord(84, 1, 1, 0, p1)
	if err := sh.rt.AppendReplicated([]wal.Record{rec1}); err != nil {
		t.Fatalf("AppendReplicated: %v", err)
	}
	sh.AdvanceCommit(1)

	// 1. PauseAndDrainApply must block both Table.Commit and waitPendingEnqueue.
	sh.rt.PauseAndDrainApply()
	if err := sh.Table().Commit(1); err == nil {
		t.Fatalf("Table.Commit succeeded while PauseAndDrainApply was held")
	}
	if sh.AppliedLSN() != 0 || sh.Table().AppliedLSN() != 0 {
		t.Fatalf("Table.Commit bypassed PauseAndDrainApply: rt=%d tbl=%d", sh.AppliedLSN(), sh.Table().AppliedLSN())
	}

	shortCtx, cancel := context.WithTimeout(ctx, 25*time.Millisecond)
	err = sh.Table().waitPendingEnqueue(shortCtx, 1)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waitPendingEnqueue while paused err=%v, want DeadlineExceeded", err)
	}
	if sh.AppliedLSN() != 0 || sh.Table().AppliedLSN() != 0 {
		t.Fatalf("waitPendingEnqueue bypassed PauseAndDrainApply: rt=%d tbl=%d", sh.AppliedLSN(), sh.Table().AppliedLSN())
	}
	sh.rt.ResumeApply()

	// 2. Fatal health latch must block both Table.Commit and waitPendingEnqueue.
	sh.rt.RecordReadError(ErrColdIndexCorrupt)
	if err := sh.Table().Commit(1); !errors.Is(err, ErrColdIndexCorrupt) {
		t.Fatalf("Table.Commit while unhealthy err=%v, want ErrColdIndexCorrupt", err)
	}
	if err := sh.Table().waitPendingEnqueue(ctx, 1); !errors.Is(err, ErrColdIndexCorrupt) {
		t.Fatalf("waitPendingEnqueue while unhealthy err=%v, want ErrColdIndexCorrupt", err)
	}
	if sh.AppliedLSN() != 0 || sh.Table().AppliedLSN() != 0 {
		t.Fatalf("apply bypassed fatal health latch: rt=%d tbl=%d", sh.AppliedLSN(), sh.Table().AppliedLSN())
	}
}

// TestQueueFollowerDeferApplyFalseAppliesSynchronously is a regression test for
// a queue follower with DeferApply=false has no background applier, so
// ApplyReplicatedWithCommit must synchronously drain committed records into DRAM.
func TestQueueFollowerDeferApplyFalseAppliesSynchronously(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(8501))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:     85,
		VShard:      85,
		WAL:         w,
		Clock:       clk,
		Term:        1,
		StartFenced: true,
		DeferApply:  false,
	})
	if err != nil {
		t.Fatalf("OpenShard: %v", err)
	}
	defer func() { _ = sh.Close() }()
	sh.UnfenceFollower(1)

	ptr := makePtr(1, 85, 8501)
	now := clk.NowMS()
	const count = maxFollowerApplyRecords + 1
	records := make([]wal.Record, count)
	var prevHash uint64
	for i := range records {
		lsn := uint64(i + 1)
		records[i] = encodeTestEnqueueRecord(85, 1, lsn, prevHash, ptr, fmt.Sprintf("sync-fol-%d", lsn),
			makeGroupIDWithTS(now, lsn), now, now, []byte("v1"))
		prevHash = records[i].PrefixHash
	}
	if err := sh.ApplyReplicatedWithCommit(records, count); err != nil {
		t.Fatalf("ApplyReplicatedWithCommit: %v", err)
	}
	if sh.AppliedLSN() != count || sh.Table().AppliedLSN() != count {
		t.Fatalf("DeferApply=false follower did not apply synchronously: rt=%d tbl=%d", sh.AppliedLSN(), sh.Table().AppliedLSN())
	}
	if got := sh.Table().Stats().BacklogSize; got != count {
		t.Fatalf("expected BacklogSize=%d after synchronous apply, got %d", count, got)
	}
}

// TestQueueShardErrArenaFullWithoutColdStoreFailsFast is a regression test for
// Unlisted 2.2 #2: when Cold==nil and DeferApply==true, hitting ErrArenaFull
// during primary Enqueue apply must fail fast (not spin until ctx deadline)
// while leaving UnhealthyError() == nil.
func TestQueueShardErrArenaFullWithoutColdStoreFailsFast(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(8601))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:       86,
		VShard:        86,
		WAL:           w,
		Cold:          nil,
		Clock:         clk,
		Term:          1,
		DeferApply:    true,
		ArenaMaxBytes: 8 << 10,
	})
	if err != nil {
		t.Fatalf("OpenShard: %v", err)
	}
	defer func() { _ = sh.Close() }()

	ptr := makePtr(1, 86, 8601)
	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)
	bigPayload := make([]byte, 2048)

	// Fill arena via Enqueue until pre-stage reservation rejects, then stage+Finish
	// a record directly (simulating a concurrent primary write or post-failover
	// commit) so Apply itself hits ErrArenaFull inside shard.Runtime.waitVisible!
	for i := range 20 {
		_, enqErr := sh.Table().Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("arena-nc-%02d", i)),
			GroupID: gid,
			AtMS:    now + int64(i),
			Payload: bigPayload,
		})
		if errors.Is(enqErr, queue.ErrArenaFull) {
			break
		}
		if enqErr != nil {
			t.Fatalf("unexpected pre-fill Enqueue error: %v", enqErr)
		}
	}

	// Stage one more record directly via Shard.Stage + Shard.Finish (bypassing
	// pre-stage reserveArenaCapacity) so Apply hits ErrArenaFull with Cold==nil.
	// With a 300ms timeout, spinning in waitVisible hits DeadlineExceeded.
	payload := AppendMutations(nil, []Mutation{makeTestEnqueueMutation(ptr, "arena-nc-apply-hit", now, now, 99, bigPayload)})
	st, err := sh.Stage(payload)
	if err != nil {
		t.Fatalf("Stage: %v", err)
	}
	if err := sh.Table().AddReplicated(st.LSN, payload); err != nil {
		t.Fatalf("AddReplicated: %v", err)
	}
	callCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	start := time.Now()
	finErr := sh.Finish(callCtx, st)
	elapsed := time.Since(start)
	cancel()
	if finErr == nil {
		t.Fatalf("expected Finish to fail on ErrArenaFull with Cold==nil")
	}
	if errors.Is(finErr, context.DeadlineExceeded) || elapsed > 200*time.Millisecond {
		t.Fatalf("Finish spun on ErrArenaFull with Cold==nil (elapsed=%v, err=%v)", elapsed, finErr)
	}
	if uErr := sh.UnhealthyError(); uErr != nil {
		t.Fatalf("ErrArenaFull with Cold==nil must not latch UnhealthyError, got %v", uErr)
	}
}

// TestQueueShardRebuildFromWALBelowCommittedDoesNotLatchNeedsCatchup is a
// regression test for Unlisted 2.2 #1: RebuildFromWAL below committed/applied
// must return ErrNeedCatchup + wal.ErrTruncateBelowCommitted WITHOUT writing an
// install marker or latching NeedsCatchup.
func TestQueueShardRebuildFromWALBelowCommittedDoesNotLatchNeedsCatchup(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(8701))
	coldFS := sim.NewSimFS(sim.NewRand(8702))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()
	coldStore, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = coldStore.Close() }()

	sh, err := OpenShard(ctx, ShardOptions{
		ShardID: 87,
		VShard:  87,
		WAL:     w,
		Cold:    coldStore,
		Clock:   clk,
		Term:    1,
	})
	if err != nil {
		t.Fatalf("OpenShard: %v", err)
	}
	defer func() { _ = sh.Close() }()

	ptr := makePtr(1, 87, 8701)
	now := clk.NowMS()
	if _, err := sh.Table().Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("committed-1"),
		GroupID: makeGroupIDWithTS(now, 1),
		AtMS:    now,
		Payload: []byte("p1"),
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	err = sh.RebuildFromWAL(0)
	if !errors.Is(err, queue.ErrNeedCatchup) || !errors.Is(err, wal.ErrTruncateBelowCommitted) {
		t.Fatalf("RebuildFromWAL(0) err=%v, want ErrNeedCatchup+ErrTruncateBelowCommitted", err)
	}
	if sh.NeedsCatchup() {
		t.Fatalf("RebuildFromWAL below committed must NOT latch NeedsCatchup")
	}
	if coldStore.HasInstallMarker() {
		t.Fatalf("RebuildFromWAL below committed must NOT write install marker")
	}
}
