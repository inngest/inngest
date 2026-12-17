package coldqueue

import (
	"context"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// TestPinSnapshotNeverPinsUnsealedActiveBlock verifies that
// PinSnapshotWithHandle MUST NEVER pin a concurrently opened unsealed
// BlockStateActive block, AND must check checkOpenLocked() (not only s.closed)
// after Step 6 file stats.
func TestPinSnapshotNeverPinsUnsealedActiveBlock(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	t.Run("NeverPinsActiveBlock", func(t *testing.T) {
		hfs := newHookFS(9009)
		st, err := Open(Options{FS: hfs, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		now := clk.NowMS()
		// Seed initial dedicated block (ptr=1) so flushAndSealLocked has work to do.
		if _, err := st.AppendFIFO(0, PointerHashFromUint64(1), LaneNormal, false, []ColdItem{
			makeTestItem(1, PointerHashFromUint64(1), now+1, now, 1, 70<<10),
		}); err != nil {
			t.Fatalf("AppendFIFO ptr=1: %v", err)
		}

		// Every time PinSnapshotWithHandle writes a Page-1023 seal footer, open a
		// brand-new active 0x10 block on a fresh pointer so even after bounded
		// seal passes, an unsealed BlockStateActive block exists when Step 5 runs!
		footerOff := int64(SealFooterPageIdx) * PageSize
		var activeIDsMu sync.Mutex
		var nextPtr atomic.Uint64
		nextPtr.Store(100)
		var activeBlockIDs []uint32

		hfs.mu.Lock()
		hfs.onWriteAt = func(_ string, _ []byte, off int64) error {
			if off != footerOff {
				return nil
			}
			p := nextPtr.Add(1)
			hints, aerr := st.AppendFIFO(0, PointerHashFromUint64(uint64(p)), LaneNormal, false, []ColdItem{
				makeTestItem(p, PointerHashFromUint64(uint64(p)), now+int64(p), now, p, 70<<10),
			})
			if aerr == nil && len(hints) == 1 && hints[0].Valid {
				activeIDsMu.Lock()
				activeBlockIDs = append(activeBlockIDs, hints[0].BlockID)
				activeIDsMu.Unlock()
			}
			return nil
		}
		hfs.mu.Unlock()

		_, _, files, unpin, err := st.PinSnapshotWithHandle(0)
		if err != nil {
			t.Fatalf("PinSnapshotWithHandle: %v", err)
		}
		defer unpin()

		// Clear hook and inspect pinned files vs block states.
		hfs.mu.Lock()
		hfs.onWriteAt = nil
		hfs.mu.Unlock()

		pinnedSet := make(map[uint32]bool, len(files))
		for _, f := range files {
			pinnedSet[f.BlockID] = true
		}

		st.mu.Lock()
		foundActive := false
		for id, meta := range st.blocks {
			if meta.State == BlockStateActive {
				foundActive = true
				if pinnedSet[id] {
					st.mu.Unlock()
					t.Fatalf("PinSnapshotWithHandle pinned unsealed BlockStateActive block %d!", id)
				}
				if meta.PinnedCount != 0 {
					st.mu.Unlock()
					t.Fatalf("unsealed BlockStateActive block %d has PinnedCount=%d; want 0", id, meta.PinnedCount)
				}
			}
		}
		st.mu.Unlock()

		if !foundActive {
			t.Fatal("test setup error: expected at least one concurrently opened BlockStateActive block")
		}
		if !pinnedSet[1] {
			t.Fatal("expected sealed initial block 1 to be pinned in snapshot")
		}
	})

	t.Run("RejectsNeedsCatchupAfterStep6Stat", func(t *testing.T) {
		hfs := newHookFS(9010)
		st, err := Open(Options{FS: hfs, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		now := clk.NowMS()
		if _, err := st.AppendFIFO(0, PointerHashFromUint64(1), LaneNormal, false, []ColdItem{
			makeTestItem(1, PointerHashFromUint64(1), now+1, now, 1, 70<<10),
		}); err != nil {
			t.Fatalf("AppendFIFO: %v", err)
		}

		// During Step 6 h.file.Size(), mark needsCatchup via WriteInstallMarker.
		var hookedOnce atomic.Bool
		hfs.mu.Lock()
		hfs.onSize = func(_ string) error {
			if hookedOnce.CompareAndSwap(false, true) {
				if err := st.WriteInstallMarker(); err != nil {
					t.Errorf("WriteInstallMarker during Step 6: %v", err)
				}
			}
			return nil
		}
		hfs.mu.Unlock()

		_, _, _, _, err = st.PinSnapshotWithHandle(0)
		if !errors.Is(err, ErrNeedsCatchup) {
			t.Fatalf("PinSnapshotWithHandle got err=%v; want ErrNeedsCatchup", err)
		}

		// Verify zero leaked pins and zero leaked PinnedCount!
		st.mu.Lock()
		if len(st.pins) != 0 {
			st.mu.Unlock()
			t.Fatalf("leaked %d pins after ErrNeedsCatchup", len(st.pins))
		}
		for id, meta := range st.blocks {
			if meta.PinnedCount != 0 {
				st.mu.Unlock()
				t.Fatalf("block %d leaked PinnedCount=%d after ErrNeedsCatchup", id, meta.PinnedCount)
			}
		}
		st.mu.Unlock()
	})
}

// TestOffLockIOFencedByCloseAndWipeForInstall verifies the following.
//  1. Close() waits for in-flight off-lock disk I/O to finish before closing
//     handles/IOPool, and ioClosed refuses any subsequent acquireHandle().
//  2. WipeForInstall() waits for in-flight off-lock disk I/O to finish before
//     deleting block files and resetting maps, and resetGen prevents stale
//     rollbacks from corrupting allocatedDedicatedBufs in the new generation.
//  3. DefragStep fenced cleanly when WipeForInstall runs while off-lock.
func TestOffLockIOFencedByCloseAndWipeForInstall(t *testing.T) {
	ctx := context.Background()

	t.Run("CloseWaitsForOffLockIOAndRefusesNewHandles", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		hfs := newHookFS(9012)
		st, err := Open(Options{FS: hfs, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		entered := make(chan struct{})
		release := make(chan struct{})
		var hookedOnce atomic.Bool
		hfs.mu.Lock()
		hfs.onFdatasync = func(name string) error {
			if name != InstallMarkerFile && hookedOnce.CompareAndSwap(false, true) {
				close(entered)
				<-release
			}
			return nil
		}
		hfs.mu.Unlock()

		appendDone := make(chan error, 1)
		go func() {
			_, err := st.AppendFIFO(0, PointerHashFromUint64(1), LaneNormal, false, []ColdItem{
				makeTestItem(1, PointerHashFromUint64(1), clk.NowMS(), clk.NowMS(), 1, 70<<10),
			})
			appendDone <- err
		}()

		<-entered

		closeDone := make(chan error, 1)
		go func() {
			closeDone <- st.Close()
		}()

		// Close() MUST NOT return while off-lock Fdatasync is still running!
		select {
		case err := <-closeDone:
			close(release)
			t.Fatalf("Close() returned prematurely (%v) while off-lock I/O was still in-flight!", err)
		case <-time.After(50 * time.Millisecond):
		}

		close(release)

		select {
		case err := <-closeDone:
			if err != nil {
				t.Fatalf("Close() failed: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Close() deadlocked after releasing off-lock I/O")
		}

		if err := <-appendDone; !errors.Is(err, ErrStoreClosed) {
			t.Fatalf("in-flight AppendFIFO after Close() got err=%v; want ErrStoreClosed", err)
		}

		// acquireHandle MUST refuse new handles after Close() (zero FD leak).
		if h, err := st.acquireHandle(1); !errors.Is(err, ErrStoreClosed) || h != nil {
			t.Fatalf("acquireHandle after Close() got h=%v err=%v; want nil, ErrStoreClosed", h, err)
		}
	})

	t.Run("WipeForInstallWaitsForOffLockIOAndFencesResetGen", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		hfs := newHookFS(9013)
		st, err := Open(Options{FS: hfs, Clock: clk, SyncIO: true, MaxDedicatedBuffers: 2})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		entered := make(chan struct{})
		release := make(chan struct{})
		var hookedOnce atomic.Bool
		hfs.mu.Lock()
		hfs.onFdatasync = func(name string) error {
			if name != InstallMarkerFile && hookedOnce.CompareAndSwap(false, true) {
				close(entered)
				<-release
			}
			return nil
		}
		hfs.mu.Unlock()

		appendDone := make(chan error, 1)
		go func() {
			_, err := st.AppendFIFO(0, PointerHashFromUint64(1), LaneNormal, false, []ColdItem{
				makeTestItem(1, PointerHashFromUint64(1), clk.NowMS(), clk.NowMS(), 1, 70<<10),
			})
			appendDone <- err
		}()

		<-entered

		wipeDone := make(chan error, 1)
		go func() {
			wipeDone <- st.WipeForInstall()
		}()

		// WipeForInstall MUST wait for the in-flight allocateBlockLocked off-lock I/O!
		select {
		case err := <-wipeDone:
			close(release)
			t.Fatalf("WipeForInstall() returned prematurely (%v) while off-lock I/O was still in-flight!", err)
		case <-time.After(50 * time.Millisecond):
		}

		close(release)

		select {
		case err := <-wipeDone:
			if err != nil {
				t.Fatalf("WipeForInstall() failed: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("WipeForInstall() deadlocked after releasing off-lock I/O")
		}

		if err := <-appendDone; !errors.Is(err, ErrNeedsCatchup) {
			t.Fatalf("in-flight AppendFIFO across WipeForInstall got err=%v; want ErrNeedsCatchup", err)
		}

		// Verify all qblk-*.dat files were deleted (no zombie file left by late off-lock writer!)
		// and allocatedDedicatedBufs == 0.
		names, err := hfs.List()
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		for _, n := range names {
			if _, ok := parseBlockFileName(n); ok {
				t.Fatalf("zombie block file %q remained after WipeForInstall!", n)
			}
		}
		st.mu.Lock()
		allocAfterWipe := st.allocatedDedicatedBufs
		st.mu.Unlock()
		if allocAfterWipe != 0 {
			t.Fatalf("allocatedDedicatedBufs = %d after WipeForInstall; want 0", allocAfterWipe)
		}

		// Resume store and verify new generation accounting is exact.
		if err := st.CompleteSnapshotInstall(); err != nil {
			t.Fatalf("CompleteSnapshotInstall: %v", err)
		}
		if _, err := st.AppendFIFO(0, PointerHashFromUint64(2), LaneNormal, false, []ColdItem{
			makeTestItem(2, PointerHashFromUint64(2), clk.NowMS(), clk.NowMS(), 2, 70<<10),
		}); err != nil {
			t.Fatalf("AppendFIFO post-wipe: %v", err)
		}
		st.mu.Lock()
		allocPost := st.allocatedDedicatedBufs
		st.mu.Unlock()
		if allocPost != 1 {
			t.Fatalf("allocatedDedicatedBufs = %d after post-wipe append; want 1", allocPost)
		}
	})

	t.Run("DefragFencedByWipeForInstall", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		hfs := newHookFS(9014)
		st, err := Open(Options{FS: hfs, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		now := clk.NowMS()
		// Create a sealed 0x11 shared block with 1 live slot so DefragStep picks it up after 60s.
		if _, err := st.AppendFIFO(0, PointerHashFromUint64(10), LaneNormal, false, []ColdItem{
			makeTestItem(1, PointerHashFromUint64(10), now+1, now, 1, 512),
		}); err != nil {
			t.Fatalf("AppendFIFO: %v", err)
		}
		if err := st.FlushUpTo(ctx, 0, 1); err != nil {
			t.Fatalf("FlushUpTo: %v", err)
		}
		st.mu.Lock()
		w := st.activeSharedFIFO[sharedActiveKey{vshard: 0, parked: false}]
		srcBlockID := w.blockID
		if err := st.sealSharedWriterLocked(w); err != nil {
			st.mu.Unlock()
			t.Fatalf("sealSharedWriterLocked: %v", err)
		}
		st.mu.Unlock()

		srcFile := blockFileName(srcBlockID)
		readEntered := make(chan struct{})
		readRelease := make(chan struct{})
		var hookedOnce atomic.Bool
		hfs.mu.Lock()
		hfs.onReadAt = func(name string, _ []byte, _ int64) error {
			if name == srcFile && hookedOnce.CompareAndSwap(false, true) {
				close(readEntered)
				<-readRelease
			}
			return nil
		}
		hfs.mu.Unlock()

		defragErrCh := make(chan error, 1)
		go func() {
			_, err := st.DefragStep(ctx, now+defragSharedMinAgeMS+1000, nil)
			defragErrCh <- err
		}()

		<-readEntered

		wipeDone := make(chan error, 1)
		go func() {
			wipeDone <- st.WipeForInstall()
		}()

		select {
		case err := <-wipeDone:
			close(readRelease)
			t.Fatalf("WipeForInstall returned prematurely (%v) while DefragStep disk read was in-flight", err)
		case <-time.After(50 * time.Millisecond):
		}

		close(readRelease)

		if err := <-wipeDone; err != nil {
			t.Fatalf("WipeForInstall failed: %v", err)
		}
		if err := <-defragErrCh; !errors.Is(err, ErrNeedsCatchup) {
			t.Fatalf("DefragStep across WipeForInstall got err=%v; want ErrNeedsCatchup", err)
		}
	})
}

// TestPinSnapshotNeverAdvancesPastHotCheckpointPayload verifies that
// PinSnapshotWithHandle NEVER overwrites a durable Payload checkpoint's
// CheckpointLSN with a newer cold-block LSN or writes a hybrid 0x13 checkpoint.
func TestPinSnapshotNeverAdvancesPastHotCheckpointPayload(t *testing.T) {
	s, _, clk := openTestStore(t, 2003, nil)
	ctx := context.Background()
	now := clk.NowMS()

	// Write a 0x13 checkpoint with a caller-owned hot Payload at CheckpointLSN=1
	// (and PersistedCommitLSN=5 to also prove PersistedCommitLSN never inflates maxPersistedLSN).
	if err := s.WriteCheckpoint(ctx, 1, CheckpointData{
		CheckpointLSN:      1,
		PersistedCommitLSN: 5,
		Payload:            []byte("hot-state-at-lsn-1"),
	}); err != nil {
		t.Fatalf("WriteCheckpoint: %v", err)
	}
	if got := s.MaxPersistedLSN(); got != 1 {
		t.Fatalf("MaxPersistedLSN=%d after CheckpointLSN=1/PersistedCommitLSN=5, want 1", got)
	}

	// Flush a newer cold data block at LSN=2 (advances s.maxPersistedLSN to 2,
	// while the hot Payload checkpoint is still at CheckpointLSN=1).
	it := makeTestItem(2, PointerHashFromUint64(42), now, now, 2, 512)
	if _, err := s.AppendFIFO(1, PointerHashFromUint64(42), LaneNormal, false, []ColdItem{it}); err != nil {
		t.Fatalf("AppendFIFO: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, 2); err != nil {
		t.Fatalf("FlushUpTo: %v", err)
	}
	if got := s.MaxPersistedLSN(); got != 2 {
		t.Fatalf("MaxPersistedLSN=%d after flushing LSN 2, want 2", got)
	}

	// Requesting minSnapLSN=2 MUST fail with ErrSnapshotTooNew!
	if _, gotLSN, _, _, err := s.PinSnapshotWithHandle(2); !errors.Is(err, ErrSnapshotTooNew) {
		t.Fatalf("PinSnapshotWithHandle(2): got err=%v lsn=%d, want ErrSnapshotTooNew", err, gotLSN)
	}

	// Requesting minSnapLSN=1 MUST succeed with actualSnapLSN == 1 (NEVER 2!),
	// and must NOT overwrite the 0x13 checkpoint on disk!
	_, actualSnapLSN, files, unpin, err := s.PinSnapshotWithHandle(1)
	if err != nil {
		t.Fatalf("PinSnapshotWithHandle(1): %v", err)
	}
	defer unpin()
	if actualSnapLSN != 1 {
		t.Fatalf("PinSnapshotWithHandle(1): actualSnapLSN=%d, want 1", actualSnapLSN)
	}
	if len(files) == 0 {
		t.Fatalf("expected non-empty snapshot files")
	}

	ckpt, ok := s.LatestCheckpoint(1)
	if !ok {
		t.Fatalf("missing LatestCheckpoint(1)")
	}
	if ckpt.CheckpointLSN != 1 || string(ckpt.Payload) != "hot-state-at-lsn-1" {
		t.Fatalf("PinSnapshotWithHandle mutated checkpoint! got lsn=%d payload=%q", ckpt.CheckpointLSN, string(ckpt.Payload))
	}
}

// TestSnapshotIncludesCheckpointPinnedPendingRecycleBlocks verifies
// that PinSnapshotWithHandle includes BlockStatePendingRecycle blocks that are
// still pinned by the selected 0x13 checkpoint (keeping them pinned until
// unpin()) so followers recover every job referenced by that 0x13 checkpoint.
func TestSnapshotIncludesCheckpointPinnedPendingRecycleBlocks(t *testing.T) {
	sender, _, clk := openTestStore(t, 2102, nil)
	ctx := context.Background()
	now := clk.NowMS()

	// Spill 2 jobs into two distinct dedicated 0x10 blocks (3 MiB each > half a 4 MiB block).
	job1 := makeTestItem(1, PointerHashFromUint64(501), now+1, now, 1, 3<<20)
	job2 := makeTestItem(2, PointerHashFromUint64(501), now+2, now, 2, 3<<20)
	hints, err := sender.AppendFIFO(1, PointerHashFromUint64(501), LaneNormal, false, []ColdItem{job1, job2})
	if err != nil {
		t.Fatalf("AppendFIFO: %v", err)
	}
	if err := sender.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo: %v", err)
	}
	if len(hints) != 2 || !hints[0].Valid || !hints[1].Valid || hints[0].BlockID == hints[1].BlockID {
		t.Fatalf("expected 2 distinct blocks for job1 & job2, got hints=%+v", hints)
	}
	block1ID := hints[0].BlockID

	// Write a caller-owned Payload 0x13 checkpoint pinning BOTH blocks at seq=1.
	ckpt1 := CheckpointData{
		CheckpointLSN:      2,
		PersistedCommitLSN: 2,
		Payload:            []byte("hot-state-lsn-2"),
	}
	if err := sender.WriteCheckpoint(ctx, 1, ckpt1); err != nil {
		t.Fatalf("WriteCheckpoint: %v", err)
	}

	// Volatile PopFIFO of job1 drains block1 into BlockStatePendingRecycle while
	// remaining checkpoint-pinned by ckpt1.
	var popped1 []ColdItem
	if _, err := sender.PopFIFO(ctx, 1, PointerHashFromUint64(501), LaneNormal, 1, 0, nil, &popped1); err != nil {
		t.Fatalf("volatile PopFIFO job1: %v", err)
	}
	if len(popped1) != 1 {
		t.Fatalf("expected 1 popped item, got %d", len(popped1))
	}

	sender.mu.Lock()
	m1 := sender.blocks[block1ID]
	if m1 == nil || m1.State != BlockStatePendingRecycle || m1.CkptPinnedSeq == 0 || !sender.isCheckpointPinnedLocked(m1) {
		sender.mu.Unlock()
		t.Fatalf("expected block %d to be PendingRecycle & checkpoint-pinned, got %+v", block1ID, m1)
	}
	sender.mu.Unlock()

	// Pin snapshot: MUST include block1 AND increment its PinnedCount!
	pinID, snapLSN, files, unpin, err := sender.PinSnapshotWithHandle(2)
	if err != nil {
		t.Fatalf("PinSnapshotWithHandle: %v", err)
	}
	if snapLSN != 2 {
		t.Fatalf("snapLSN=%d, want 2", snapLSN)
	}
	foundBlock1 := false
	for _, f := range files {
		if f.BlockID == block1ID {
			foundBlock1 = true
			break
		}
	}
	if !foundBlock1 {
		unpin()
		t.Fatalf("snapshot manifest omitted checkpoint-pinned PendingRecycle block %d! files=%+v", block1ID, files)
	}

	// Writing a superseding checkpoint on sender while pinned MUST NOT recycle block1
	// until unpin() runs.
	ckpt2 := CheckpointData{
		CheckpointLSN:      3,
		PersistedCommitLSN: 3,
		Payload:            []byte("hot-state-lsn-3"),
	}
	if err := sender.WriteCheckpoint(ctx, 1, ckpt2); err != nil {
		unpin()
		t.Fatalf("WriteCheckpoint superseding: %v", err)
	}
	sender.mu.Lock()
	if sender.blocks[block1ID].State != BlockStatePendingRecycle || sender.blocks[block1ID].PinnedCount != 1 {
		sender.mu.Unlock()
		unpin()
		t.Fatalf("block %d recycled prematurely while snapshot-pinned! meta=%+v", block1ID, sender.blocks[block1ID])
	}
	sender.mu.Unlock()

	// Stream snapshot to follower and recover.
	receiver, _, _ := openTestStore(t, 2103, nil)
	if err := receiver.WipeForInstall(); err != nil {
		unpin()
		t.Fatalf("receiver WipeForInstall: %v", err)
	}
	copySnapshotToStore(t, sender, pinID, files, receiver)
	unpin()

	// After unpin, block1 on sender should now have recycled cleanly to BlockStateFree.
	sender.mu.Lock()
	if sender.blocks[block1ID].State != BlockStateFree {
		sender.mu.Unlock()
		t.Fatalf("expected block %d to recycle after unpin(), got state=%v", block1ID, sender.blocks[block1ID].State)
	}
	sender.mu.Unlock()

	if err := receiver.ResetFromSnapshot(ctx); err != nil {
		t.Fatalf("receiver ResetFromSnapshot: %v", err)
	}
	gotCkpt, ok := receiver.LatestCheckpoint(1)
	if !ok || string(gotCkpt.Payload) != "hot-state-lsn-2" {
		t.Fatalf("receiver checkpoint mismatch: ok=%v ckpt=%+v", ok, gotCkpt)
	}

	// Follower MUST recover BOTH job1 and job2!
	var rxItems []ColdItem
	psRx, err := receiver.PopFIFO(ctx, 1, PointerHashFromUint64(501), LaneNormal, 10, 0, nil, &rxItems)
	if err != nil {
		t.Fatalf("receiver PopFIFO: %v", err)
	}
	if len(rxItems) != 2 || !psRx.ColdEmpty {
		t.Fatalf("receiver recovered %d items (coldEmpty=%v), want 2/true", len(rxItems), psRx.ColdEmpty)
	}
	assertItemsEqual(t, rxItems[0], job1)
	assertItemsEqual(t, rxItems[1], job2)
}

// TestPhasedInstallKeepsMarkerUntilComplete verifies the two-phase
// InstallPhasedColdStore contract: ReloadSnapshotFiles loads blocks/checkpoint
// while preserving install.inprogress and NeedsCatchup()==true across
// crashes, and CompleteSnapshotInstall durably removes the marker and clears
// NeedsCatchup().
func TestPhasedInstallKeepsMarkerUntilComplete(t *testing.T) {
	sender, _, clk := openTestStore(t, 2104, nil)
	ctx := context.Background()
	now := clk.NowMS()

	items := []ColdItem{
		makeTestItem(1, PointerHashFromUint64(601), now+1, now, 1, 512),
		makeTestItem(2, PointerHashFromUint64(601), now+2, now, 2, 512),
	}
	if _, err := sender.AppendFIFO(1, PointerHashFromUint64(601), LaneNormal, false, items); err != nil {
		t.Fatalf("sender AppendFIFO: %v", err)
	}
	if err := sender.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("sender FlushUpTo: %v", err)
	}
	if err := sender.WriteCheckpoint(ctx, 1, CheckpointData{
		CheckpointLSN:      2,
		PersistedCommitLSN: 2,
		Payload:            []byte("phased-ckpt"),
	}); err != nil {
		t.Fatalf("sender WriteCheckpoint: %v", err)
	}

	pinID, _, files, unpin, err := sender.PinSnapshotWithHandle(2)
	if err != nil {
		t.Fatalf("sender PinSnapshotWithHandle: %v", err)
	}
	defer unpin()

	rxFS := sim.NewSimFS(sim.NewRand(2105))
	rxFS.SetRequireAlignedIO(PageSize)
	rx1, err := Open(Options{FS: rxFS, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("open receiver1: %v", err)
	}
	var iface ColdQueueStore = rx1
	phased1, ok := iface.(InstallPhasedColdStore)
	if !ok {
		t.Fatalf("ODirectFIFOWheelStore must implement InstallPhasedColdStore")
	}

	if err := rx1.WipeForInstall(); err != nil {
		t.Fatalf("WipeForInstall: %v", err)
	}
	copySnapshotToStore(t, sender, pinID, files, rx1)

	// ReloadSnapshotFiles recovers files & checkpoint but MUST keep
	// install marker on disk and NeedsCatchup() == true!
	if err := phased1.ReloadSnapshotFiles(ctx); err != nil {
		t.Fatalf("ReloadSnapshotFiles: %v", err)
	}
	if !rx1.HasInstallMarker() || !rx1.NeedsCatchup() {
		t.Fatalf("after ReloadSnapshotFiles: HasInstallMarker=%v NeedsCatchup=%v, want true/true",
			rx1.HasInstallMarker(), rx1.NeedsCatchup())
	}
	if ckpt, ok := rx1.LatestCheckpoint(1); !ok || string(ckpt.Payload) != "phased-ckpt" {
		t.Fatalf("LatestCheckpoint after ReloadSnapshotFiles: ok=%v payload=%q", ok, string(ckpt.Payload))
	}
	var dummy []ColdItem
	if _, err := rx1.PopFIFO(ctx, 1, PointerHashFromUint64(601), LaneNormal, 10, 0, nil, &dummy); !errors.Is(err, ErrNeedsCatchup) {
		t.Fatalf("PopFIFO before CompleteSnapshotInstall: got %v, want ErrNeedsCatchup", err)
	}

	// Simulate crash BEFORE CompleteSnapshotInstall (e.g. wal.AppendShardReset failed).
	_ = rx1.Close()
	rxFS.Crash(sim.PowerLossDropAll)

	rx2, err := Open(Options{FS: rxFS, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("reopen receiver2 after pre-complete crash: %v", err)
	}
	if !rx2.HasInstallMarker() || !rx2.NeedsCatchup() {
		t.Fatalf("after pre-complete crash reopen: HasInstallMarker=%v NeedsCatchup=%v, want true/true",
			rx2.HasInstallMarker(), rx2.NeedsCatchup())
	}
	if err := rx2.Recover(ctx); !errors.Is(err, ErrNeedsCatchup) {
		t.Fatalf("Recover while marker present: got %v, want ErrNeedsCatchup", err)
	}

	// Complete phased install on reopened store.
	if err := rx2.ReloadSnapshotFiles(ctx); err != nil {
		t.Fatalf("rx2 ReloadSnapshotFiles: %v", err)
	}
	if err := rx2.CompleteSnapshotInstall(); err != nil {
		t.Fatalf("rx2 CompleteSnapshotInstall: %v", err)
	}
	if rx2.HasInstallMarker() || rx2.NeedsCatchup() {
		t.Fatalf("after CompleteSnapshotInstall: HasInstallMarker=%v NeedsCatchup=%v, want false/false",
			rx2.HasInstallMarker(), rx2.NeedsCatchup())
	}

	var got []ColdItem
	ps, err := rx2.PopFIFO(ctx, 1, PointerHashFromUint64(601), LaneNormal, 10, 0, nil, &got)
	if err != nil {
		t.Fatalf("rx2 PopFIFO: %v", err)
	}
	if len(got) != 2 || !ps.ColdEmpty {
		t.Fatalf("rx2 popped %d items (coldEmpty=%v), want 2/true", len(got), ps.ColdEmpty)
	}
	assertItemsEqual(t, got[0], items[0])
	assertItemsEqual(t, got[1], items[1])
	_ = rx2.Close()

	// Verify marker removal was durably SyncDired across a subsequent crash.
	rxFS.Crash(sim.PowerLossDropAll)
	rx3, err := Open(Options{FS: rxFS, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("reopen receiver3: %v", err)
	}
	defer rx3.Close()
	if rx3.HasInstallMarker() || rx3.NeedsCatchup() {
		t.Fatalf("after durable CompleteSnapshotInstall crash: HasInstallMarker=%v NeedsCatchup=%v, want false/false",
			rx3.HasInstallMarker(), rx3.NeedsCatchup())
	}
}

type cleanupErrFileStore struct {
	sys.FileStore
	removeErr  error
	syncDirErr error
}

func (f *cleanupErrFileStore) Remove(name string) error {
	if f.removeErr != nil {
		return f.removeErr
	}
	return f.FileStore.Remove(name)
}

func (f *cleanupErrFileStore) SyncDir() error {
	if f.syncDirErr != nil {
		return f.syncDirErr
	}
	return f.FileStore.SyncDir()
}

func TestFinalizeSnapshotFileChecksumMismatchSurfacesCleanupErrors(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	baseFS := sim.NewSimFS(sim.NewRand(9021))
	cfs := &cleanupErrFileStore{FileStore: baseFS}

	st, err := Open(Options{FS: cfs, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	if err := st.WipeForInstall(); err != nil {
		t.Fatalf("WipeForInstall: %v", err)
	}
	page := make([]byte, PageSize)
	copy(page, "corrupt-block-bytes")
	if err := st.WriteSnapshotChunk(blockFileName(1), 0, page); err != nil {
		t.Fatalf("WriteSnapshotChunk: %v", err)
	}

	injectedRemove := errors.New("injected cold remove failure")
	injectedSyncDir := errors.New("injected cold syncdir failure")
	cfs.removeErr = injectedRemove
	cfs.syncDirErr = injectedSyncDir

	err = st.FinalizeSnapshotFile(blockFileName(1), 0xDEADBEEF)
	if !errors.Is(err, ErrCorruptData) {
		t.Fatalf("expected ErrCorruptData, got %v", err)
	}
	if !errors.Is(err, injectedRemove) {
		t.Fatalf("expected remove cleanup error to be surfaced, got %v", err)
	}
	if !errors.Is(err, injectedSyncDir) {
		t.Fatalf("expected syncdir cleanup error to be surfaced, got %v", err)
	}
}

func TestBeginFinishAbortPendingSnapshotPin(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	hfs := newHookFS(9022)
	st, err := Open(Options{FS: hfs, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	now := clk.NowMS()
	if _, err := st.AppendFIFO(0, PointerHashFromUint64(1), LaneNormal, false, []ColdItem{
		makeTestItem(1, PointerHashFromUint64(1), now+1, now, 1, 70<<10),
	}); err != nil {
		t.Fatalf("AppendFIFO: %v", err)
	}

	var sizeCalls atomic.Int32
	hfs.mu.Lock()
	hfs.onSize = func(_ string) error {
		sizeCalls.Add(1)
		return nil
	}
	hfs.mu.Unlock()

	pinID, snapLSN, err := st.BeginPinSnapshot(0)
	if err != nil {
		t.Fatalf("BeginPinSnapshot: %v", err)
	}
	if snapLSN == 0 {
		t.Fatalf("expected non-zero snapLSN")
	}
	if calls := sizeCalls.Load(); calls != 0 {
		t.Fatalf("BeginPinSnapshot must not stat/checksum block files, got %d Size calls", calls)
	}

	files, unpin, err := st.FinishPinSnapshot(pinID)
	if err != nil {
		t.Fatalf("FinishPinSnapshot: %v", err)
	}
	if len(files) == 0 {
		t.Fatalf("expected pinned files")
	}
	if sizeCalls.Load() == 0 {
		t.Fatalf("expected FinishPinSnapshot to stat/checksum pinned block files")
	}
	unpin()

	cancelID, _, err := st.BeginPinSnapshot(0)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var reads atomic.Int32
	hfs.mu.Lock()
	hfs.onReadAt = func(string, []byte, int64) error {
		reads.Add(1)
		cancel()
		return nil
	}
	hfs.mu.Unlock()
	if _, _, err := st.FinishPinSnapshotContext(ctx, cancelID); !errors.Is(err, context.Canceled) || reads.Load() != 1 {
		t.Fatalf("canceled block scan returned %v after %d reads", err, reads.Load())
	}

	// AbortPendingPin releases PinnedCount cleanly.
	abortID, _, err := st.BeginPinSnapshot(0)
	if err != nil {
		t.Fatalf("BeginPinSnapshot(abort): %v", err)
	}
	st.AbortPendingPin(abortID)
	st.AbortPendingPin(abortID) // idempotent
	if _, _, err := st.FinishPinSnapshot(abortID); !errors.Is(err, ErrSnapshotNotFound) {
		t.Fatalf("FinishPinSnapshot after AbortPendingPin = %v, want ErrSnapshotNotFound", err)
	}
	st.mu.Lock()
	for id, meta := range st.blocks {
		if meta.PinnedCount != 0 {
			st.mu.Unlock()
			t.Fatalf("block %d leaked PinnedCount=%d after AbortPendingPin", id, meta.PinnedCount)
		}
	}
	st.mu.Unlock()
}

type popWaitContext struct {
	context.Context
	waiting chan struct{}
}

func (c popWaitContext) Done() <-chan struct{} {
	close(c.waiting)
	return c.Context.Done()
}

func TestBeginPinSnapshotCancelWaitingForPop(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	st, err := Open(Options{FS: newHookFS(9023), Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ptr := PointerHashFromUint64(1)
	if _, err := st.AppendFIFO(0, ptr, LaneNormal, false, []ColdItem{
		makeTestItem(1, ptr, clk.NowMS()+1, clk.NowMS(), 1, 64),
	}); err != nil {
		t.Fatal(err)
	}
	st.mu.Lock()
	slab := st.stagingHead
	if slab == nil {
		st.mu.Unlock()
		t.Fatal("missing staging slab")
	}
	slab.popping = true
	slab.popDone = make(chan struct{})
	st.mu.Unlock()
	defer func() {
		st.mu.Lock()
		slab.popping = false
		close(slab.popDone)
		slab.popDone = nil
		st.mu.Unlock()
	}()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	waiting := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, _, err := st.BeginPinSnapshotContext(popWaitContext{ctx, waiting}, 0)
		done <- err
	}()
	select {
	case <-waiting:
	case <-time.After(time.Second):
		t.Fatal("snapshot did not wait for pop")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("snapshot error %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("snapshot kept waiting after cancellation")
	}
}
