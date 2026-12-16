package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

// ============================================================================
// Snapshot taken after volatile cold refill MUST still transfer ALL
// checkpointed jobs to a follower.
// ============================================================================

func TestSnapshotAfterVolatileRefillTransfersAllCheckpointedJobs(t *testing.T) {
	ctx := context.Background()
	leaderIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir: "leader-coldidx",
		FS:  vfs.NewMem(),
	})
	if err != nil {
		t.Fatalf("OpenPebbleColdIndex leader: %v", err)
	}
	t.Cleanup(func() { _ = leaderIdx.Close() })

	leader := openRealEnv(t, 2201, nil, func(o *ShardOptions) {
		o.ColdIndex = leaderIdx
		o.MaxKHot = 1
		o.MinKHot = 1
		o.AutoPersist = true
	})
	tbl := leader.sh.Table()
	ptr := makePtr(1, 0, 2201)
	now := leader.clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)

	// Enqueue 3 jobs, claim & ack job 0 so HeadWindow is empty and jobs 1 & 2
	// are both stored in cold storage before checkpoint.
	for i := 0; i < 3; i++ {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("r2-2-j%d", i)),
			GroupID: gid,
			AtMS:    now + int64((i+1)*10),
			Payload: []byte(fmt.Sprintf("snap-payload-%d", i)),
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}
	tbl.DrainAsyncSpills()
	leader.clk.Advance(time.Second)
	c0, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, ClientID: "w0"})
	if err != nil || len(c0.Items) != 1 || string(c0.Items[0].ItemID) != "r2-2-j0" {
		t.Fatalf("Claim j0: items=%+v err=%v", c0.Items, err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: c0.Items[0].ItemIDHash,
		LeaseToken: c0.Items[0].LeaseToken,
	}); err != nil {
		t.Fatalf("Ack j0: %v", err)
	}

	ckptLSN, err := leader.sh.FlushAndCheckpoint(ctx)
	if err != nil || ckptLSN == 0 {
		t.Fatalf("FlushAndCheckpoint: lsn=%d err=%v", ckptLSN, err)
	}
	if st := tbl.Stats(); st.BacklogSize != 2 || st.ColdItemCount != 2 {
		t.Fatalf("expected 2 cold checkpointed jobs, got %+v", st)
	}

	// Perform a volatile cold refill (popping 1 job from cold into hot DRAM
	// WITHOUT writing a new checkpoint).
	if err := tbl.refillPointerFromCold(ctx, ptr, 1, 1); err != nil {
		t.Fatalf("refillPointerFromCold: %v", err)
	}
	if st := tbl.Stats(); st.HotItemCount != 1 || st.ColdItemCount != 1 {
		t.Fatalf("expected 1 hot + 1 cold after volatile refill, got %+v", st)
	}

	// Pin snapshot on leader and install onto follower.
	pinID, actualLSN, files, unpin, err := leader.sh.PinSnapshotWithHandle(ckptLSN)
	if err != nil {
		t.Fatalf("PinSnapshotWithHandle(%d): %v", ckptLSN, err)
	}
	defer unpin()
	if actualLSN != ckptLSN || len(files) == 0 {
		t.Fatalf("unexpected pin result: actualLSN=%d want=%d files=%d", actualLSN, ckptLSN, len(files))
	}

	followerIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir: "follower-coldidx",
		FS:  vfs.NewMem(),
	})
	if err != nil {
		t.Fatalf("OpenPebbleColdIndex follower: %v", err)
	}
	t.Cleanup(func() { _ = followerIdx.Close() })

	follower := openRealEnv(t, 2202, nil, func(o *ShardOptions) {
		o.ColdIndex = followerIdx
		o.MaxKHot = 1
		o.MinKHot = 1
		o.AutoPersist = true
	})
	if err := follower.sh.WipeForInstall(); err != nil {
		t.Fatalf("follower.WipeForInstall: %v", err)
	}
	buf := make([]byte, 64<<10)
	var blockFiles, auxFiles int
	for _, sf := range files {
		if sf.Family == SnapshotFamilyBlock {
			blockFiles++
		} else if sf.Family == SnapshotFamilyAux {
			auxFiles++
		}
		for off := int64(0); off < sf.Size; {
			n, rerr := leader.sh.ReadSnapshotChunkForPin(pinID, sf.Family, sf.Name, off, buf)
			if rerr != nil && !errors.Is(rerr, io.EOF) {
				t.Fatalf("ReadSnapshotChunkForPin(%s): %v", sf.Name, rerr)
			}
			if n > 0 {
				if werr := follower.sh.WriteSnapshotChunk(sf.Family, sf.Name, off, buf[:n]); werr != nil {
					t.Fatalf("WriteSnapshotChunk(%s): %v", sf.Name, werr)
				}
				off += int64(n)
			}
			if errors.Is(rerr, io.EOF) {
				break
			}
		}
		if err := follower.sh.FinalizeSnapshotFile(sf.Family, sf.Name, sf.Checksum); err != nil {
			t.Fatalf("FinalizeSnapshotFile(%s): %v", sf.Name, err)
		}
	}
	if blockFiles == 0 || auxFiles == 0 {
		t.Fatalf("expected both block and aux snapshot files, got block=%d aux=%d", blockFiles, auxFiles)
	}

	if err := follower.sh.ResetFromSnapshot(ctx, 2, actualLSN, 0xCAFE); err != nil {
		t.Fatalf("follower.ResetFromSnapshot: %v", err)
	}
	follower.sh.Unfence(0)

	follower.clk.Advance(time.Second)
	fTbl := follower.sh.Table()
	if st := fTbl.Stats(); st.BacklogSize != 2 {
		t.Fatalf("expected follower BacklogSize=2, got %+v", st)
	}
	// Verify durable ColdIndex transferred in aux family serves point cold lookups before claim.
	for _, name := range []string{"r2-2-j1", "r2-2-j2"} {
		got, err := fTbl.GetItem(ctx, queue.HashItemID([]byte(name)))
		if err != nil {
			t.Fatalf("follower GetItem(%s): %v", name, err)
		}
		if string(got.ItemID) != name {
			t.Fatalf("follower GetItem(%s) got ItemID=%q", name, got.ItemID)
		}
	}
	clm, err := fTbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 5, ClientID: "fw"})
	if err != nil {
		t.Fatalf("follower ClaimBatch: %v", err)
	}
	if len(clm.Items) != 2 {
		t.Fatalf("expected follower to claim BOTH checkpointed jobs, got %d (%+v)", len(clm.Items), clm.Items)
	}
	if string(clm.Items[0].ItemID) != "r2-2-j1" || string(clm.Items[0].Payload) != "snap-payload-1" ||
		string(clm.Items[1].ItemID) != "r2-2-j2" || string(clm.Items[1].Payload) != "snap-payload-2" {
		t.Fatalf("follower claimed unexpected jobs: %+v", clm.Items)
	}
}

// ============================================================================
// Strict Shard.ResetFromSnapshot:
// (a) Rejects ResetFromSnapshot without WipeForInstall AND rejects an
//     empty transfer at snapLSN=12 while keeping NeedsCatchup=true.
// (b) Valid transfer + injected WAL reset error fails, keeps
//     install.inprogress on disk, and reopens NeedsCatchup=true.
// ============================================================================

func TestSnapshotInstallRejectsEmptyAtLSN12AndPreservesMarkerOnWALError(t *testing.T) {
	ctx := context.Background()

	t.Run("reject_without_wipe_and_reject_empty_at_lsn12", func(t *testing.T) {
		follower := openRealEnv(t, 2301, nil, nil)

		// Calling ResetFromSnapshot without active WipeForInstall MUST fail.
		if err := follower.sh.ResetFromSnapshot(ctx, 1, 0, 0); err == nil {
			t.Fatalf("expected error calling ResetFromSnapshot without WipeForInstall")
		}

		// Begin install, transfer NO snapshot files, then attempt ResetFromSnapshot(snapLSN=12).
		if err := follower.sh.WipeForInstall(); err != nil {
			t.Fatalf("WipeForInstall: %v", err)
		}
		if err := follower.sh.ResetFromSnapshot(ctx, 2, 12, 0x1234); err == nil {
			t.Fatalf("expected error on empty transfer with snapLSN=12")
		}
		if !follower.sh.NeedsCatchup() || !follower.cold.HasInstallMarker() || !follower.cold.NeedsCatchup() {
			t.Fatalf("expected NeedsCatchup=true and install marker intact after rejected empty transfer (sh=%v marker=%v cold=%v)",
				follower.sh.NeedsCatchup(), follower.cold.HasInstallMarker(), follower.cold.NeedsCatchup())
		}
	})

	t.Run("preserve_marker_and_catchup_on_wal_reset_error", func(t *testing.T) {
		leader := openRealEnv(t, 2302, nil, func(o *ShardOptions) {
			o.AutoPersist = true
		})
		ptr := makePtr(1, 0, 2302)
		now := leader.clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)
		for i := 1; i <= 2; i++ {
			if _, err := leader.sh.Table().Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("r2-3-j%d", i)),
				GroupID: gid,
				AtMS:    now + int64(i*10),
				Payload: []byte("valid-snap"),
			}); err != nil {
				t.Fatalf("leader Enqueue %d: %v", i, err)
			}
		}
		ckptLSN, err := leader.sh.FlushAndCheckpoint(ctx)
		if err != nil || ckptLSN == 0 {
			t.Fatalf("leader FlushAndCheckpoint: lsn=%d err=%v", ckptLSN, err)
		}
		pinID, actualLSN, files, unpin, err := leader.sh.PinSnapshotWithHandle(ckptLSN)
		if err != nil {
			t.Fatalf("PinSnapshotWithHandle: %v", err)
		}
		defer unpin()

		follower := openRealEnv(t, 2303, nil, nil)
		if err := follower.sh.WipeForInstall(); err != nil {
			t.Fatalf("follower WipeForInstall: %v", err)
		}
		buf := make([]byte, 64<<10)
		for _, sf := range files {
			for off := int64(0); off < sf.Size; {
				n, rerr := leader.sh.ReadSnapshotChunkForPin(pinID, sf.Family, sf.Name, off, buf)
				if rerr != nil && !errors.Is(rerr, io.EOF) {
					t.Fatalf("ReadSnapshotChunkForPin: %v", rerr)
				}
				if n > 0 {
					if werr := follower.sh.WriteSnapshotChunk(sf.Family, sf.Name, off, buf[:n]); werr != nil {
						t.Fatalf("WriteSnapshotChunk: %v", werr)
					}
					off += int64(n)
				}
				if errors.Is(rerr, io.EOF) {
					break
				}
			}
			if err := follower.sh.FinalizeSnapshotFile(sf.Family, sf.Name, sf.Checksum); err != nil {
				t.Fatalf("FinalizeSnapshotFile: %v", err)
			}
		}

		// Inject WAL write + sync errors so AppendShardReset / PersistCommittedLSN fails.
		walErr := errors.New("injected wal reset io failure")
		follower.walFS.InjectWriteError(walErr, 8)
		follower.walFS.InjectSyncError(walErr, 8)

		resetErr := follower.sh.ResetFromSnapshot(ctx, 3, actualLSN, 0xBEEF)
		// Clear injected errors for reopen.
		follower.walFS.InjectWriteError(nil, 0)
		follower.walFS.InjectSyncError(nil, 0)

		if resetErr == nil {
			t.Fatalf("expected ResetFromSnapshot to fail on WAL reset error")
		}
		if !follower.cold.HasInstallMarker() {
			t.Fatalf("expected install.inprogress to remain on disk after WAL reset failure")
		}
		if !follower.sh.NeedsCatchup() || !follower.cold.NeedsCatchup() {
			t.Fatalf("expected NeedsCatchup=true after WAL reset failure (sh=%v cold=%v)",
				follower.sh.NeedsCatchup(), follower.cold.NeedsCatchup())
		}

		// Crash & reopen: install marker MUST still be on disk and reopen with NeedsCatchup=true!
		follower.crashAndReopen(ctx)
		if !follower.sh.NeedsCatchup() || !follower.sh.IsFenced() || !follower.cold.HasInstallMarker() || !follower.cold.NeedsCatchup() {
			t.Fatalf("expected NeedsCatchup=true, IsFenced=true, HasInstallMarker=true after reopen (sh=%v fenced=%v marker=%v cold=%v)",
				follower.sh.NeedsCatchup(), follower.sh.IsFenced(), follower.cold.HasInstallMarker(), follower.cold.NeedsCatchup())
		}
	})
}

func TestShard_ResetFromSnapshotValidationBeforeColdIdxCommit(t *testing.T) {
	ctx := context.Background()

	leaderIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir: "leader-coldidx-val",
		FS:  vfs.NewMem(),
	})
	if err != nil {
		t.Fatalf("OpenPebbleColdIndex leader: %v", err)
	}
	t.Cleanup(func() { _ = leaderIdx.Close() })

	leader := openRealEnv(t, 2401, nil, func(o *ShardOptions) {
		o.ColdIndex = leaderIdx
		o.MaxKHot = 1
		o.MinKHot = 1
		o.AutoPersist = true
	})
	ptr := makePtr(1, 0, 2401)
	now := leader.clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)

	for i := range 3 {
		if _, err := leader.sh.Table().Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("val-j%d", i)),
			GroupID: gid,
			AtMS:    now + int64((i+1)*10),
			Payload: []byte(fmt.Sprintf("val-payload-%d", i)),
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}
	leader.clk.Advance(time.Second)
	c0, err := leader.sh.Table().ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, ClientID: "w0"})
	if err != nil || len(c0.Items) != 1 {
		t.Fatalf("Claim j0: items=%+v err=%v", c0.Items, err)
	}
	if err := leader.sh.Table().AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: c0.Items[0].ItemIDHash,
		LeaseToken: c0.Items[0].LeaseToken,
	}); err != nil {
		t.Fatalf("Ack j0: %v", err)
	}

	ckptLSN, err := leader.sh.FlushAndCheckpoint(ctx)
	if err != nil || ckptLSN == 0 {
		t.Fatalf("FlushAndCheckpoint: lsn=%d err=%v", ckptLSN, err)
	}

	pinID, actualLSN, files, unpin, err := leader.sh.PinSnapshotWithHandle(ckptLSN)
	if err != nil {
		t.Fatalf("PinSnapshotWithHandle: %v", err)
	}
	defer unpin()

	followerIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir: "follower-coldidx-val",
		FS:  vfs.NewMem(),
	})
	if err != nil {
		t.Fatalf("OpenPebbleColdIndex follower: %v", err)
	}
	t.Cleanup(func() { _ = followerIdx.Close() })

	follower := openRealEnv(t, 2402, nil, func(o *ShardOptions) {
		o.ColdIndex = followerIdx
		o.MaxKHot = 1
		o.MinKHot = 1
		o.AutoPersist = true
	})

	transfer := func() {
		t.Helper()
		if err := follower.sh.WipeForInstall(); err != nil {
			t.Fatalf("WipeForInstall: %v", err)
		}
		buf := make([]byte, 64<<10)
		for _, sf := range files {
			for off := int64(0); off < sf.Size; {
				n, rerr := leader.sh.ReadSnapshotChunkForPin(pinID, sf.Family, sf.Name, off, buf)
				if rerr != nil && !errors.Is(rerr, io.EOF) {
					t.Fatalf("ReadSnapshotChunkForPin(%s): %v", sf.Name, rerr)
				}
				if n > 0 {
					if werr := follower.sh.WriteSnapshotChunk(sf.Family, sf.Name, off, buf[:n]); werr != nil {
						t.Fatalf("WriteSnapshotChunk(%s): %v", sf.Name, werr)
					}
					off += int64(n)
				}
				if errors.Is(rerr, io.EOF) {
					break
				}
			}
			if err := follower.sh.FinalizeSnapshotFile(sf.Family, sf.Name, sf.Checksum); err != nil {
				t.Fatalf("FinalizeSnapshotFile(%s): %v", sf.Name, err)
			}
		}
	}

	// 1. Transfer all files, then pass mismatched snapLSN to ResetFromSnapshot.
	transfer()
	if err := follower.sh.ResetFromSnapshot(ctx, 2, actualLSN+99, 0xCAFE); err == nil {
		t.Fatalf("expected ResetFromSnapshot to fail on mismatched snapLSN")
	}
	if !follower.sh.NeedsCatchup() || !follower.cold.HasInstallMarker() {
		t.Fatalf("expected NeedsCatchup and install marker intact after mismatched snapLSN")
	}
	// ColdIndex MUST NOT have been prematurely committed before snapLSN validation.
	if followerIdx.MaxWrittenEpoch() != 0 {
		t.Fatalf("expected ColdIndex to remain uncommitted (MaxWrittenEpoch=0), got %d", followerIdx.MaxWrittenEpoch())
	}
	if _, _, gErr := followerIdx.GetItem(queue.HashItemID([]byte("val-j1")), 100, nil); !errors.Is(gErr, ErrColdIndexClosed) {
		t.Fatalf("expected ColdIndex DB to still be closed/uncommitted after validation failure, got err=%v", gErr)
	}

	// 2. AbortSnapshotInstall must succeed cleanly and allow a subsequent valid reinstall.
	if err := follower.sh.AbortSnapshotInstall(); err != nil {
		t.Fatalf("AbortSnapshotInstall: %v", err)
	}
	transfer()
	if err := follower.sh.ResetFromSnapshot(ctx, 2, actualLSN, 0xCAFE); err != nil {
		t.Fatalf("clean reinstall ResetFromSnapshot: %v", err)
	}
	follower.sh.Unfence(0)

	// 3. Verify restored ColdIndex and ColdQueueStore both serve the installed jobs.
	follower.clk.Advance(time.Second)
	for _, name := range []string{"val-j1", "val-j2"} {
		got, err := follower.sh.Table().GetItem(ctx, queue.HashItemID([]byte(name)))
		if err != nil {
			t.Fatalf("follower GetItem(%s): %v", name, err)
		}
		if string(got.ItemID) != name {
			t.Fatalf("follower GetItem(%s) got %q", name, got.ItemID)
		}
	}
	clm, err := follower.sh.Table().ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 5, ClientID: "fw"})
	if err != nil {
		t.Fatalf("follower ClaimBatch: %v", err)
	}
	if len(clm.Items) != 2 {
		t.Fatalf("expected 2 claimed items after clean reinstall, got %d", len(clm.Items))
	}
}
