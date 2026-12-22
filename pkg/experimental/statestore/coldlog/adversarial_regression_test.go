package coldlog

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// Regression for P0 #1: RecycleEligible early error must not leak deleteWG or deadlock Close.
func TestRegressionRecycleEligibleErrorDoesNotDeadlockClose(t *testing.T) {
	fs := newAlignedSimFS(9001)
	st := openTestStore(t, fs, nil, 16*PageSize, nil)

	// Create 3 sealed segments pinned by a snapshot, mark all eligible, then inject SyncDir failure.
	sp, err := st.BeginPinSnapshot()
	if err != nil {
		t.Fatalf("BeginPinSnapshot: %v", err)
	}
	sp.Release()

	var segIDs []uint64
	for i := 0; i < 3; i++ {
		if _, err := st.Append(1, uint64(i+1), 0, nil, []byte("seg")); err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
		info, _, err := st.Seal(1)
		if err != nil {
			t.Fatalf("Seal %d: %v", i, err)
		}
		segIDs = append(segIDs, info.SegmentID)
	}

	// Pin all 3 so MarkEligibleForRecycle does not delete them immediately.
	sp, err = st.BeginPinSnapshot()
	if err != nil {
		t.Fatalf("BeginPinSnapshot: %v", err)
	}
	for _, id := range segIDs {
		if _, err := st.MarkEligibleForRecycle(id); err != nil {
			t.Fatalf("MarkEligibleForRecycle %d: %v", id, err)
		}
	}
	// Fail SyncDir on first delete, then release snapshot pin so batch delete hits error on seg 1 of 3.
	fs.InjectSyncError(sim.ErrInjectedIO, 1)
	sp.Release()

	// Also verify RecycleEligible directly with 2 eligible segments when SyncDir fails.
	fs2 := newAlignedSimFS(9002)
	st2 := openTestStore(t, fs2, nil, 16*PageSize, nil)
	for i := 0; i < 2; i++ {
		if _, err := st2.Append(1, uint64(i+1), 0, nil, []byte("seg")); err != nil {
			t.Fatalf("Append2 %d: %v", i, err)
		}
		info, _, err := st2.Seal(1)
		if err != nil {
			t.Fatalf("Seal2 %d: %v", i, err)
		}
		rp, err := st2.AcquireReadPin(info.SegmentID)
		if err != nil {
			t.Fatalf("AcquireReadPin2 %d: %v", i, err)
		}
		if _, err := st2.MarkEligibleForRecycle(info.SegmentID); err != nil {
			t.Fatalf("MarkEligibleForRecycle2 %d: %v", i, err)
		}
		rp.Release()
	}
	fs2.InjectSyncError(sim.ErrInjectedIO, 1)
	if _, err := st2.RecycleEligible(); !errors.Is(err, ErrColdHalted) {
		t.Fatalf("expected ErrColdHalted from RecycleEligible, got %v", err)
	}

	// Both Close calls must return immediately without deadlocking on deleteWG.
	closeWithTimeout := func(store *Store) {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- store.Close() }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Close failed: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("Close deadlocked on leaked deleteWG")
		}
	}
	closeWithTimeout(st)
	closeWithTimeout(st2)
}

// Regression for P0 #2: Stale pre-install pins releasing after BeginInstall + import of same segID
// must never underflow new segment pins or delete the newly installed segment.
func TestRegressionStalePinsAcrossInstallABASafe(t *testing.T) {
	srcFS := newAlignedSimFS(9010)
	dstFS := newAlignedSimFS(9011)

	src := openTestStore(t, srcFS, nil, 16*PageSize, nil)
	defer src.Close()
	newRef, err := src.Append(1, 500, 0, nil, []byte("fresh-installed-payload"))
	if err != nil {
		t.Fatalf("src Append: %v", err)
	}
	srcInfo, _, err := src.Seal(1)
	if err != nil {
		t.Fatalf("src Seal: %v", err)
	}

	dst := openTestStore(t, dstFS, nil, 16*PageSize, nil)
	defer dst.Close()
	if _, err := dst.Append(1, 10, 0, nil, []byte("old-payload")); err != nil {
		t.Fatalf("dst Append: %v", err)
	}
	oldInfo, _, err := dst.Seal(1)
	if err != nil {
		t.Fatalf("dst Seal: %v", err)
	}
	if oldInfo.SegmentID != srcInfo.SegmentID {
		t.Fatalf("expected matching segID=1 for ABA test, got old=%d src=%d", oldInfo.SegmentID, srcInfo.SegmentID)
	}

	// Acquire every kind of pin on old segment 1 before BeginInstall.
	rp, err := dst.AcquireReadPin(oldInfo.SegmentID)
	if err != nil {
		t.Fatalf("AcquireReadPin: %v", err)
	}
	sp, err := dst.BeginPinSnapshot()
	if err != nil {
		t.Fatalf("BeginPinSnapshot: %v", err)
	}
	mp, err := dst.BeginMovePin([]uint64{oldInfo.SegmentID})
	if err != nil {
		t.Fatalf("BeginMovePin: %v", err)
	}
	reloc, err := dst.BeginRelocate(oldInfo.SegmentID)
	if err != nil {
		t.Fatalf("BeginRelocate: %v", err)
	}

	if err := dst.BeginInstall(); err != nil {
		t.Fatalf("BeginInstall: %v", err)
	}
	w, err := dst.NewImportSegmentWriter(srcInfo.SegmentID)
	if err != nil {
		t.Fatalf("NewImportSegmentWriter: %v", err)
	}
	chunk, _, err := src.ReadSegmentChunk(srcInfo.SegmentID, 0, int(srcInfo.FileSize))
	if err != nil {
		t.Fatalf("ReadSegmentChunk: %v", err)
	}
	if err := w.WriteChunk(0, chunk); err != nil {
		t.Fatalf("WriteChunk: %v", err)
	}
	if _, err := w.Finalize(); err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	if err := dst.CommitInstall(); err != nil {
		t.Fatalf("CommitInstall: %v", err)
	}

	// Now release all stale pre-install pins (including CommitRelocate which sets eligible!).
	if err := dst.CommitRelocate(reloc); err != nil {
		t.Fatalf("stale CommitRelocate: %v", err)
	}
	mp.Release()
	sp.Release()
	rp.Release()

	// New segment 1 must remain completely intact, uncorrupted, with 0 pins and EligibleGC=false!
	gotInfo, ok := dst.SegmentInfo(srcInfo.SegmentID)
	if !ok {
		t.Fatalf("newly installed segment %d was deleted by stale pin release", srcInfo.SegmentID)
	}
	if gotInfo.EligibleGC || gotInfo.ReadPins != 0 || gotInfo.SnapPins != 0 || gotInfo.MovePins != 0 || gotInfo.RelocPins != 0 {
		t.Fatalf("new segment metadata corrupted by stale pins: %+v", gotInfo)
	}
	got, err := dst.ReadPayload(context.Background(), 0, newRef)
	if err != nil || string(got) != "fresh-installed-payload" {
		t.Fatalf("new segment payload read failed: %q err=%v", got, err)
	}
}

// Regression for P1 #3: Unsealed segment whose user payload contains "CFTR" at
// the exact start of the last 4 KiB page must reopen cleanly (not fail as corrupt footer).
func TestRegressionUnsealedPayloadWithCFTRAtPageBoundary(t *testing.T) {
	fs := newAlignedSimFS(9020)
	st := openTestStore(t, fs, nil, 32*PageSize, nil)

	// Record starts at offset 4096. Header is 32 bytes, so payload starts at 4128.
	// Place "CFTR" at offset 8192 (payload index 8192 - 4128 = 4064), total payload 5000 bytes
	// so the unsealed file size is 12288 (last page starts at 8192 with "CFTR").
	payload := bytes.Repeat([]byte{'x'}, 5000)
	copy(payload[8192-(HeaderSize+RecordHeaderSize):], []byte("CFTR"))

	ref, err := st.Append(1, 77, 0, nil, payload)
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := st.Sync(1); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	st2 := openTestStore(t, fs, nil, 32*PageSize, nil)
	defer st2.Close()

	got, err := st2.ReadPayload(context.Background(), 0, ref)
	if err != nil {
		t.Fatalf("ReadPayload after reopen: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("payload mismatch after reopening unsealed segment with CFTR bytes")
	}
}

// Regression for P1 #4: Recovered unsealed segment must call SyncDir on subsequent Sync/Seal.
func TestRegressionRecoveredUnsealedSegmentCallsSyncDir(t *testing.T) {
	fs := newAlignedSimFS(9030)
	st := openTestStore(t, fs, nil, 32*PageSize, nil)
	if _, err := st.Append(1, 10, 0, nil, []byte("hello")); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := st.Sync(1); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	st2 := openTestStore(t, fs, nil, 32*PageSize, nil)
	defer st2.Close()
	syncDirBefore := fs.Stats().SyncDirCount
	if _, _, err := st2.Seal(1); err != nil {
		t.Fatalf("Seal recovered unsealed segment: %v", err)
	}
	if fs.Stats().SyncDirCount <= syncDirBefore {
		t.Fatalf("expected SyncDir to run when sealing recovered unsealed segment")
	}
}

// Regression for P1 #5 & P2 #11: ForEachRecord fails closed on truncated sealed segment
// and respects ReadBufferPool caps smaller than 64 KiB.
func TestRegressionForEachRecordTruncatedAndSmallPool(t *testing.T) {
	fs := newAlignedSimFS(9040)
	smallPool, err := NewReadBufferPool(ReadBufferPoolConfig{
		MaxNodeBytes:   2 * PageSize, // 8 KiB (< 64 KiB)
		MaxTenantBytes: 2 * PageSize,
	})
	if err != nil {
		t.Fatalf("NewReadBufferPool: %v", err)
	}
	defer smallPool.Close()

	st := openTestStore(t, fs, nil, 32*PageSize, smallPool)
	defer st.Close()

	// Write enough records to span > 2 chunks of 8 KiB.
	for i := 0; i < 8; i++ {
		if _, err := st.Append(1, uint64(i+1), 0, nil, bytes.Repeat([]byte{byte('a' + i)}, 3000)); err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
	}
	info, _, err := st.Seal(1)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}

	// First verify ForEachRecord succeeds with 8 KiB ReadBufferPool.
	h, err := st.BeginRelocate(info.SegmentID)
	if err != nil {
		t.Fatalf("BeginRelocate: %v", err)
	}
	count := 0
	if err := h.ForEachRecord(func(ref PayloadRef, walSeq uint64, meta, payload []byte) error {
		count++
		return nil
	}); err != nil {
		t.Fatalf("ForEachRecord with small pool failed: %v", err)
	}
	if count != 8 {
		t.Fatalf("expected 8 records, got %d", count)
	}

	// Now truncate the sealed segment file at 12 KiB (mid-segment) and verify ForEachRecord fails closed!
	f, err := fs.Open(segmentFileName(info.SegmentID))
	if err != nil {
		t.Fatalf("Open raw: %v", err)
	}
	if err := f.Truncate(3 * PageSize); err != nil {
		t.Fatalf("Truncate: %v", err)
	}
	_ = f.Close()

	err = h.ForEachRecord(func(ref PayloadRef, walSeq uint64, meta, payload []byte) error {
		return nil
	})
	if !errors.Is(err, ErrCorruptSegment) && !errors.Is(err, ErrColdHalted) {
		t.Fatalf("expected ErrCorruptSegment/ErrColdHalted on truncated sealed segment, got %v", err)
	}
	if !errors.Is(st.HaltedErr(), ErrColdHalted) {
		t.Fatalf("expected store halted after truncated sealed segment scan, got %v", st.HaltedErr())
	}
	h.Abort()
	if smallPool.InUseBytes() != 0 {
		t.Fatalf("pool credit leak: %d", smallPool.InUseBytes())
	}
}

// Regression for P1 #6: Pin release on a halted store must not delete segment files.
func TestRegressionPinReleaseOnHaltedStoreDoesNotDelete(t *testing.T) {
	fs := newAlignedSimFS(9050)
	st := openTestStore(t, fs, nil, 16*PageSize, nil)
	defer st.Close()

	if _, err := st.Append(1, 1, 0, nil, []byte("keep-on-halt")); err != nil {
		t.Fatalf("Append: %v", err)
	}
	info, _, err := st.Seal(1)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	rp, err := st.AcquireReadPin(info.SegmentID)
	if err != nil {
		t.Fatalf("AcquireReadPin: %v", err)
	}
	if deleted, err := st.MarkEligibleForRecycle(info.SegmentID); err != nil || deleted {
		t.Fatalf("MarkEligibleForRecycle: deleted=%v err=%v", deleted, err)
	}

	// Halt the store via an injected write error on a new segment.
	fs.InjectWriteError(sim.ErrInjectedIO, 1)
	if _, err := st.Append(1, 2, 0, nil, []byte("trigger-halt")); !errors.Is(err, ErrColdHalted) {
		t.Fatalf("expected ErrColdHalted, got %v", err)
	}
	fs.ClearFaults()

	// Releasing the last read pin must NOT delete the segment while halted.
	rp.Release()
	if _, ok := st.SegmentInfo(info.SegmentID); !ok {
		t.Fatalf("segment %d should not be deleted after store halted", info.SegmentID)
	}
}

// Regression for P1 #9: ImportSegmentWriter.WriteChunk rolls back on pwriteAligned failure.
func TestRegressionImportWriteChunkRollbackOnWriteError(t *testing.T) {
	srcFS := newAlignedSimFS(9060)
	dstFS := newAlignedSimFS(9061)

	src := openTestStore(t, srcFS, nil, 16*PageSize, nil)
	defer src.Close()
	ref, err := src.Append(1, 1, 0, nil, bytes.Repeat([]byte("R"), 2000))
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	info, _, err := src.Seal(1)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}

	dst := openTestStore(t, dstFS, nil, 16*PageSize, nil)
	defer dst.Close()

	w, err := dst.NewImportSegmentWriter(info.SegmentID)
	if err != nil {
		t.Fatalf("NewImportSegmentWriter: %v", err)
	}
	fullBytes, _, err := src.ReadSegmentChunk(info.SegmentID, 0, int(info.FileSize))
	if err != nil {
		t.Fatalf("ReadSegmentChunk: %v", err)
	}

	// Inject recoverable ENOSPC write error on first aligned chunk (5000 bytes >= 4096).
	dstFS.InjectWriteError(syscall.ENOSPC, 1)
	if err := w.WriteChunk(0, fullBytes[:5000]); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("expected ErrNoSpace, got %v", err)
	}
	if dst.HaltedErr() != nil {
		t.Fatalf("ENOSPC WriteChunk must not halt store: %v", dst.HaltedErr())
	}
	if w.Offset() != 0 {
		t.Fatalf("expected Offset rolled back to 0 after write error, got %d", w.Offset())
	}

	// Clear fault and retry the exact same chunk + remainder -> must succeed!
	dstFS.ClearFaults()
	if err := w.WriteChunk(0, fullBytes[:5000]); err != nil {
		t.Fatalf("retry WriteChunk 1: %v", err)
	}
	if err := w.WriteChunk(5000, fullBytes[5000:]); err != nil {
		t.Fatalf("WriteChunk 2: %v", err)
	}
	if _, err := w.Finalize(); err != nil {
		t.Fatalf("Finalize after retry: %v", err)
	}
	got, err := dst.ReadPayload(context.Background(), 0, ref)
	if err != nil || !bytes.Equal(got, bytes.Repeat([]byte("R"), 2000)) {
		t.Fatalf("read after retry import failed: err=%v", err)
	}
}

// Regression for P1 #10: ReadRecord / ReadSegmentChunk latches ErrColdHalted on fatal read I/O error.
func TestRegressionSealedReadErrorLatchesHalt(t *testing.T) {
	fs := newAlignedSimFS(9070)
	st := openTestStore(t, fs, nil, 16*PageSize, nil)
	defer st.Close()

	ref, err := st.Append(1, 1, 0, nil, []byte("data"))
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	if _, _, err := st.Seal(1); err != nil {
		t.Fatalf("Seal: %v", err)
	}

	fs.InjectReadError(sim.ErrInjectedIO, 1)
	if _, err := st.ReadPayload(context.Background(), 0, ref); !errors.Is(err, sim.ErrInjectedIO) {
		t.Fatalf("expected ErrInjectedIO, got %v", err)
	}
	if !errors.Is(st.HaltedErr(), ErrColdHalted) {
		t.Fatalf("expected ErrColdHalted latched after fatal sealed read error, got %v", st.HaltedErr())
	}
}

// Regression for P2 #12: ReadBufferPool.Acquire overflow check & large-waiter fairness.
func TestRegressionReadBufferPoolOverflowAndFairness(t *testing.T) {
	pool, err := NewReadBufferPool(ReadBufferPoolConfig{
		MaxNodeBytes:   4 * PageSize,
		MaxTenantBytes: 4 * PageSize,
	})
	if err != nil {
		t.Fatalf("NewReadBufferPool: %v", err)
	}
	defer pool.Close()

	// Huge size near math.MaxInt must return ErrBufferTooLarge without overflowing.
	if _, err := pool.Acquire(context.Background(), 1, math.MaxInt); !errors.Is(err, ErrBufferTooLarge) {
		t.Fatalf("expected ErrBufferTooLarge for math.MaxInt, got %v", err)
	}

	// Hold 2 pages (2 pages free), enqueue a 3-page waiter blocked on node capacity.
	l1, err := pool.Acquire(context.Background(), 1, 2*PageSize)
	if err != nil {
		t.Fatalf("Acquire l1: %v", err)
	}
	largeDone := make(chan *ReadBufLease, 1)
	go func() {
		l, err := pool.Acquire(context.Background(), 2, 3*PageSize)
		if err == nil {
			largeDone <- l
		}
	}()
	deadline := time.Now().Add(time.Second)
	for pool.Waits() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}

	// A 1-page request from tenant 3 must NOT barge ahead of tenant 2's node-blocked waiter.
	ctxShort, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := pool.Acquire(ctxShort, 3, PageSize); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected small barge-in to queue behind node-blocked large waiter, got %v", err)
	}

	l1.Release()
	lLarge := <-largeDone
	lLarge.Release()
	if pool.InUseBytes() != 0 {
		t.Fatalf("leaked bytes: %d", pool.InUseBytes())
	}
}

// Regression for second-pass P1 #3: canceling a head large waiter must immediately
// wake a queued smaller waiter that now fits.
func TestRegressionReadBufferPoolCancelHeadWakesSmallerWaiter(t *testing.T) {
	pool, err := NewReadBufferPool(ReadBufferPoolConfig{
		MaxNodeBytes:   4 * PageSize,
		MaxTenantBytes: 4 * PageSize,
	})
	if err != nil {
		t.Fatalf("NewReadBufferPool: %v", err)
	}
	defer pool.Close()

	// Hold 1 page (3 pages free).
	lHold, err := pool.Acquire(context.Background(), 1, PageSize)
	if err != nil {
		t.Fatalf("Acquire hold: %v", err)
	}
	defer lHold.Release()

	// W1 needs 4 pages (blocked on node cap).
	ctxW1, cancelW1 := context.WithCancel(context.Background())
	w1Done := make(chan error, 1)
	go func() {
		_, err := pool.Acquire(ctxW1, 2, 4*PageSize)
		w1Done <- err
	}()
	deadline := time.Now().Add(time.Second)
	for pool.Waits() < 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}

	// W2 needs 2 pages (fits in 3 free pages, but queues behind node-blocked W1).
	w2LeaseCh := make(chan *ReadBufLease, 1)
	go func() {
		l, err := pool.Acquire(context.Background(), 3, 2*PageSize)
		if err == nil {
			w2LeaseCh <- l
		}
	}()
	for pool.Waits() < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}

	// Cancel W1 -> W2 must wake immediately without waiting for lHold.Release()!
	cancelW1()
	if err := <-w1Done; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected W1 context.Canceled, got %v", err)
	}
	select {
	case l2 := <-w2LeaseCh:
		l2.Release()
	case <-time.After(time.Second):
		t.Fatalf("W2 stalled indefinitely after head waiter W1 was canceled")
	}
}

// Regression for second-pass P0 #2: ForEachRecord invoking Append inside fn concurrently
// with BeginInstall must never AB-BA deadlock on ioWG vs writeMu.
func TestRegressionForEachRecordAppendNoDeadlockWithBeginInstall(t *testing.T) {
	fs := newAlignedSimFS(9080)
	pool, err := NewReadBufferPool(ReadBufferPoolConfig{
		MaxNodeBytes:   4 * PageSize,
		MaxTenantBytes: 4 * PageSize,
	})
	if err != nil {
		t.Fatalf("NewReadBufferPool: %v", err)
	}
	defer pool.Close()

	st := openTestStore(t, fs, nil, 16*PageSize, pool)
	defer st.Close()

	for i := 0; i < 4; i++ {
		if _, err := st.Append(1, uint64(i+1), 0, nil, bytes.Repeat([]byte("D"), 1000)); err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
	}
	info, _, err := st.Seal(1)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}

	h, err := st.BeginRelocate(info.SegmentID)
	if err != nil {
		t.Fatalf("BeginRelocate: %v", err)
	}
	defer h.Abort()

	inCallback := make(chan struct{})
	proceedAppend := make(chan struct{})
	scanDone := make(chan error, 1)
	go func() {
		first := true
		scanDone <- h.ForEachRecord(func(ref PayloadRef, walSeq uint64, meta, payload []byte) error {
			if first {
				first = false
				close(inCallback)
				<-proceedAppend
			}
			_, err := st.Append(2, walSeq+100, 0, meta, payload)
			return err
		})
	}()

	<-inCallback
	installDone := make(chan error, 1)
	go func() {
		installDone <- st.BeginInstall()
	}()
	// Give BeginInstall a moment to acquire writeMu, then let callback call Append.
	time.Sleep(10 * time.Millisecond)
	close(proceedAppend)

	select {
	case err := <-installDone:
		if err != nil {
			t.Fatalf("BeginInstall failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("BeginInstall deadlocked with ForEachRecord callback calling Append")
	}
	select {
	case err := <-scanDone:
		if err != nil && !errors.Is(err, ErrInstallInProgress) {
			t.Fatalf("unexpected ForEachRecord error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("ForEachRecord deadlocked")
	}
	if err := st.CommitInstall(); err != nil {
		t.Fatalf("CommitInstall: %v", err)
	}
	if pool.InUseBytes() != 0 {
		t.Fatalf("pool credit leak: %d", pool.InUseBytes())
	}
}

// Regression for P0-1: Stream 1 Append+Flush (no Sync) while Stream 2 Append+Sync
// triggers SyncDir, followed by ReorderSubset and TornPage crashes across seeds.
func TestRegressionUnsyncedHeaderFlushConcurrentSyncDirCrash(t *testing.T) {
	modes := []struct {
		name string
		mode sim.PowerLossMode
	}{
		{"ReorderSubset", sim.PowerLossReorderSubset},
		{"TornPage", sim.PowerLossTornPage},
	}

	for _, m := range modes {
		t.Run(m.name, func(t *testing.T) {
			for seed := uint64(1); seed <= 20; seed++ {
				fs := newAlignedSimFS(10000 + seed)
				st := openTestStore(t, fs, nil, 32*PageSize, nil)

				// Stream 1 creates a segment and flushes data without calling Sync.
				if _, err := st.Append(1, 10, 0, nil, bytes.Repeat([]byte("A"), 2000)); err != nil {
					t.Fatalf("seed %d stream 1 Append: %v", seed, err)
				}
				if err := st.Flush(1); err != nil {
					t.Fatalf("seed %d stream 1 Flush: %v", seed, err)
				}

				// Stream 2 creates a segment and calls Sync (which calls SyncDir on the directory!).
				ref2, err := st.Append(2, 20, 0, nil, []byte("stream2-synced"))
				if err != nil {
					t.Fatalf("seed %d stream 2 Append: %v", seed, err)
				}
				if err := st.Sync(2); err != nil {
					t.Fatalf("seed %d stream 2 Sync: %v", seed, err)
				}

				fs.Crash(m.mode)

				st2 := openTestStore(t, fs, nil, 32*PageSize, nil)
				got2, err := st2.ReadPayload(context.Background(), 0, ref2)
				if err != nil || string(got2) != "stream2-synced" {
					_ = st2.Close()
					t.Fatalf("seed %d stream 2 synced record failed after %s: %q err=%v", seed, m.name, got2, err)
				}
				_ = st2.Close()
			}
		})
	}
}

// Regression for P0-1: Torn 4 KiB header-only file (size == HeaderSize) is discarded on Open.
func TestRegressionTornHeaderOnlyFileDiscarded(t *testing.T) {
	fs := newAlignedSimFS(10100)
	st := openTestStore(t, fs, nil, 16*PageSize, nil)
	ref1, err := st.Append(1, 1, 0, nil, []byte("good"))
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	if _, _, err := st.Seal(1); err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Write a 4 KiB file with torn non-zero header bytes (size == HeaderSize).
	f, err := fs.Open(segmentFileName(2))
	if err != nil {
		t.Fatalf("Open seg-2: %v", err)
	}
	var torn [HeaderSize]byte
	copy(torn[:], []byte("CLOG\x01\x00\x00\x00torn-header-bytes"))
	if _, err := f.Pwrite(torn[:], 0); err != nil {
		t.Fatalf("Pwrite torn: %v", err)
	}
	_ = f.Fdatasync()
	_ = f.Close()
	_ = fs.SyncDir()

	st2 := openTestStore(t, fs, nil, 16*PageSize, nil)
	defer st2.Close()
	got, err := st2.ReadPayload(context.Background(), 0, ref1)
	if err != nil || string(got) != "good" {
		t.Fatalf("good segment failed: %q err=%v", got, err)
	}
	if _, ok := st2.SegmentInfo(2); ok {
		t.Fatalf("torn 4 KiB header-only segment 2 should have been discarded")
	}
}

// Regression for P1-1: ForEachRecord racing with CommitRelocate/Abort on an eligible
// segment must not recreate a deleted 0-byte segment file or falsely latch ErrColdHalted.
func TestRegressionForEachRecordRaceWithCommitAndAbort(t *testing.T) {
	for _, useCommit := range []bool{true, false} {
		name := "Abort"
		if useCommit {
			name = "Commit"
		}
		t.Run("Callback_"+name, func(t *testing.T) {
			fs := newAlignedSimFS(10200)
			smallPool, err := NewReadBufferPool(ReadBufferPoolConfig{
				MaxNodeBytes:   2 * PageSize,
				MaxTenantBytes: 2 * PageSize,
			})
			if err != nil {
				t.Fatalf("NewReadBufferPool: %v", err)
			}
			defer smallPool.Close()

			st := openTestStore(t, fs, nil, 64*PageSize, smallPool)
			defer st.Close()

			for i := 0; i < 10; i++ {
				if _, err := st.Append(1, uint64(i+1), 0, nil, bytes.Repeat([]byte{byte('a' + i)}, 3000)); err != nil {
					t.Fatalf("Append %d: %v", i, err)
				}
			}
			info, _, err := st.Seal(1)
			if err != nil {
				t.Fatalf("Seal: %v", err)
			}
			h, err := st.BeginRelocate(info.SegmentID)
			if err != nil {
				t.Fatalf("BeginRelocate: %v", err)
			}
			if !useCommit {
				if _, err := st.MarkEligibleForRecycle(info.SegmentID); err != nil {
					t.Fatalf("MarkEligibleForRecycle: %v", err)
				}
			}

			seen := 0
			err = h.ForEachRecord(func(ref PayloadRef, walSeq uint64, meta, payload []byte) error {
				seen++
				if seen == 1 {
					if useCommit {
						return st.CommitRelocate(h)
					}
					return st.AbortRelocate(h)
				}
				return nil
			})
			if err != nil && !errors.Is(err, ErrClosed) {
				t.Fatalf("unexpected ForEachRecord error: %v", err)
			}
			if st.HaltedErr() != nil {
				t.Fatalf("store falsely halted: %v", st.HaltedErr())
			}
			// Segment was eligible and unpinned, so it must be gone with no phantom file on disk.
			names, _ := fs.List()
			for _, n := range names {
				if n == segmentFileName(info.SegmentID) {
					t.Fatalf("phantom deleted file %s recreated on disk", n)
				}
			}
		})

		t.Run("Concurrent_"+name, func(t *testing.T) {
			fs := newAlignedSimFS(10210)
			smallPool, err := NewReadBufferPool(ReadBufferPoolConfig{
				MaxNodeBytes:   2 * PageSize,
				MaxTenantBytes: 2 * PageSize,
			})
			if err != nil {
				t.Fatalf("NewReadBufferPool: %v", err)
			}
			defer smallPool.Close()

			st := openTestStore(t, fs, nil, 64*PageSize, smallPool)
			defer st.Close()

			for iter := 0; iter < 5; iter++ {
				for i := 0; i < 8; i++ {
					if _, err := st.Append(1, uint64(iter*10+i+1), 0, nil, bytes.Repeat([]byte("Q"), 2500)); err != nil {
						t.Fatalf("Append: %v", err)
					}
				}
				info, _, err := st.Seal(1)
				if err != nil {
					t.Fatalf("Seal: %v", err)
				}
				h, err := st.BeginRelocate(info.SegmentID)
				if err != nil {
					t.Fatalf("BeginRelocate: %v", err)
				}
				if !useCommit {
					_, _ = st.MarkEligibleForRecycle(info.SegmentID)
				}

				var wg sync.WaitGroup
				wg.Add(2)
				go func() {
					defer wg.Done()
					_ = h.ForEachRecord(func(ref PayloadRef, walSeq uint64, meta, payload []byte) error {
						return nil
					})
				}()
				go func() {
					defer wg.Done()
					if useCommit {
						_ = st.CommitRelocate(h)
					} else {
						_ = st.AbortRelocate(h)
					}
				}()
				wg.Wait()

				if st.HaltedErr() != nil {
					t.Fatalf("iter %d store falsely halted: %v", iter, st.HaltedErr())
				}
				if _, err := st.RecycleEligible(); err != nil {
					t.Fatalf("iter %d RecycleEligible: %v", iter, err)
				}
				names, _ := fs.List()
				for _, n := range names {
					if n == segmentFileName(info.SegmentID) {
						t.Fatalf("iter %d phantom file %s left on disk", iter, n)
					}
				}
			}
		})
	}
}

// Regression for P1-2: ImportSegmentWriter installGen/state fencing, duplicate segID
// rejection, segID==0 rejection, and concurrent WriteChunk + Close with 0 leaked handles.
func TestRegressionImportSegmentWriterFencingDuplicatesAndClose(t *testing.T) {
	srcFS := newAlignedSimFS(10300)
	src := openTestStore(t, srcFS, nil, 16*PageSize, nil)
	defer src.Close()
	if _, err := src.Append(1, 1, 0, nil, bytes.Repeat([]byte("I"), 1500)); err != nil {
		t.Fatalf("src Append: %v", err)
	}
	srcInfo, _, err := src.Seal(1)
	if err != nil {
		t.Fatalf("src Seal: %v", err)
	}
	segBytes, _, err := src.ReadSegmentChunk(srcInfo.SegmentID, 0, int(srcInfo.FileSize))
	if err != nil {
		t.Fatalf("ReadSegmentChunk: %v", err)
	}

	t.Run("FencedByBeginInstallAndCommitInstall", func(t *testing.T) {
		dstFS := newAlignedSimFS(10301)
		dst := openTestStore(t, dstFS, nil, 16*PageSize, nil)
		defer dst.Close()

		// segID == 0 rejected cleanly.
		if _, err := dst.NewImportSegmentWriter(0); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("expected ErrInvalidConfig for segID=0, got %v", err)
		}

		// Open writer before BeginInstall; duplicate writer for same segID must be rejected.
		wPre, err := dst.NewImportSegmentWriter(srcInfo.SegmentID)
		if err != nil {
			t.Fatalf("NewImportSegmentWriter pre: %v", err)
		}
		if _, err := dst.NewImportSegmentWriter(srcInfo.SegmentID); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("expected ErrInvalidConfig on duplicate active import, got %v", err)
		}
		if err := wPre.WriteChunk(0, segBytes); err != nil {
			t.Fatalf("wPre WriteChunk: %v", err)
		}

		// BeginInstall fences wPre; Finalize must return ErrInstallInProgress without halting.
		if err := dst.BeginInstall(); err != nil {
			t.Fatalf("BeginInstall: %v", err)
		}
		if _, err := wPre.Finalize(); !errors.Is(err, ErrInstallInProgress) {
			t.Fatalf("expected ErrInstallInProgress for stale pre-install writer, got %v", err)
		}
		if dst.HaltedErr() != nil {
			t.Fatalf("stale writer must not halt store: %v", dst.HaltedErr())
		}
		if _, ok := dst.SegmentInfo(srcInfo.SegmentID); ok {
			t.Fatalf("stale segment must not be registered")
		}

		// Open writer during install: CommitInstall must reject while wMid is active,
		// and succeed once wMid is closed (sweeping its orphan .tmp file).
		wMid, err := dst.NewImportSegmentWriter(srcInfo.SegmentID)
		if err != nil {
			t.Fatalf("NewImportSegmentWriter mid: %v", err)
		}
		if err := wMid.WriteChunk(0, segBytes); err != nil {
			t.Fatalf("wMid WriteChunk: %v", err)
		}
		if err := dst.CommitInstall(); !errors.Is(err, ErrInstallInProgress) {
			t.Fatalf("expected ErrInstallInProgress from CommitInstall with active importer, got %v", err)
		}
		if dst.HaltedErr() != nil {
			t.Fatalf("CommitInstall rejection must not halt store: %v", dst.HaltedErr())
		}
		if err := wMid.Close(); err != nil {
			t.Fatalf("wMid Close: %v", err)
		}
		if err := dst.CommitInstall(); err != nil {
			t.Fatalf("CommitInstall after Close: %v", err)
		}
		if _, err := wMid.Finalize(); !errors.Is(err, ErrClosed) {
			t.Fatalf("expected ErrClosed for closed mid-install writer after CommitInstall, got %v", err)
		}
		if dst.HaltedErr() != nil {
			t.Fatalf("stale mid-install writer must not halt store: %v", dst.HaltedErr())
		}
		if _, ok := dst.SegmentInfo(srcInfo.SegmentID); ok {
			t.Fatalf("stale mid-install segment must not be registered")
		}
	})

	t.Run("ConcurrentWriteChunkAndClose", func(t *testing.T) {
		dstFS := newAlignedSimFS(10302)
		dst := openTestStore(t, dstFS, nil, 16*PageSize, nil)

		w, err := dst.NewImportSegmentWriter(srcInfo.SegmentID)
		if err != nil {
			t.Fatalf("NewImportSegmentWriter: %v", err)
		}

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			defer w.Abort()
			for off := 0; off < len(segBytes); off += 2048 {
				end := off + 2048
				if end > len(segBytes) {
					end = len(segBytes)
				}
				if err := w.WriteChunk(int64(off), segBytes[off:end]); err != nil {
					return
				}
			}
		}()
		go func() {
			defer wg.Done()
			_ = dst.Close()
		}()
		wg.Wait()

		if handles := dstFS.Stats().OpenHandles; handles != 0 {
			t.Fatalf("expected 0 leaked handles after concurrent WriteChunk + Close, got %d", handles)
		}
	})
}

// Regression for P1-3: Unsealed segment with synced record 1 + unsynced torn record 2
// containing "CFTR" at footerOff must recover record 1 cleanly and truncate record 2.
func TestRegressionUnsealedTornTailWithCFTRAtPageBoundary(t *testing.T) {
	fs := newAlignedSimFS(10400)
	st := openTestStore(t, fs, nil, 32*PageSize, nil)

	ref1, err := st.Append(1, 10, 0, nil, bytes.Repeat([]byte("1"), 500))
	if err != nil {
		t.Fatalf("Append 1: %v", err)
	}
	if err := st.Sync(1); err != nil {
		t.Fatalf("Sync 1: %v", err)
	}

	// Sync(1) page-pads record 1 to offset 8192, so record 2 starts at offset 8192
	// and its payload starts at 8192 + 32 = 8224. Put "CFTR" at offset 12288
	// (payload index 12288 - 8224 = 4064), total payload 5000 bytes so the synced
	// file size is 16384 and the last 4 KiB page starts at 12288 with "CFTR".
	p2 := bytes.Repeat([]byte("2"), 5000)
	copy(p2[12288-(2*PageSize+RecordHeaderSize):], []byte("CFTR"))
	ref2, err := st.Append(1, 20, 0, nil, p2)
	if err != nil {
		t.Fatalf("Append 2: %v", err)
	}
	if err := st.Flush(1); err != nil {
		t.Fatalf("Flush 2: %v", err)
	}
	if err := st.Sync(1); err != nil {
		t.Fatalf("Sync 2: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Corrupt/zero the tail of record 2 past offset 12288+64 (leaving "CFTR" intact at 12288)
	// to simulate a torn record 2 spanning footerOff.
	fs.InjectBitRot(segmentFileName(ref1.SegmentID), 12288+100, 0xFF)

	st2 := openTestStore(t, fs, nil, 32*PageSize, nil)
	defer st2.Close()

	got1, err := st2.ReadPayload(context.Background(), 0, ref1)
	if err != nil || !bytes.Equal(got1, bytes.Repeat([]byte("1"), 500)) {
		t.Fatalf("synced record 1 lost/corrupt: err=%v len=%d", err, len(got1))
	}
	if _, err := st2.ReadPayload(context.Background(), 0, ref2); !errors.Is(err, ErrOffsetOutOfRange) {
		t.Fatalf("expected torn record 2 truncated away (ErrOffsetOutOfRange), got %v", err)
	}
}

// Regression for P2-1: OpenForInstall recovery path after ErrNeedsCatchup and
// re-entrant BeginInstall retry after a partial live install.
func TestRegressionOpenForInstallAndReentrantBeginInstall(t *testing.T) {
	srcFS := newAlignedSimFS(10500)
	src := openTestStore(t, srcFS, nil, 16*PageSize, nil)
	defer src.Close()
	ref1, err := src.Append(1, 100, 0, nil, []byte("installed-after-crash"))
	if err != nil {
		t.Fatalf("src Append: %v", err)
	}
	srcInfo, _, err := src.Seal(1)
	if err != nil {
		t.Fatalf("src Seal: %v", err)
	}
	segBytes, _, err := src.ReadSegmentChunk(srcInfo.SegmentID, 0, int(srcInfo.FileSize))
	if err != nil {
		t.Fatalf("ReadSegmentChunk: %v", err)
	}

	// Target starts BeginInstall, imports partial data, then crashes mid-install.
	dstFS := newAlignedSimFS(10501)
	dst := openTestStore(t, dstFS, nil, 16*PageSize, nil)
	if _, err := dst.Append(1, 1, 0, nil, []byte("old-data")); err != nil {
		t.Fatalf("dst Append: %v", err)
	}
	if _, _, err := dst.Seal(1); err != nil {
		t.Fatalf("dst Seal: %v", err)
	}
	if err := dst.BeginInstall(); err != nil {
		t.Fatalf("dst BeginInstall: %v", err)
	}
	dstFS.Crash(sim.PowerLossDropAll)

	// Normal Open must fail closed with ErrNeedsCatchup.
	if _, err := Open(Config{FS: dstFS, IOPoolSyncMode: true, SegmentTargetBytes: 16 * PageSize}); !errors.Is(err, ErrNeedsCatchup) {
		t.Fatalf("expected ErrNeedsCatchup, got %v", err)
	}

	// OpenForInstall succeeds directly into installing mode, but must fence
	// NewImportSegmentWriter and CommitInstall with ErrNeedsCatchup until BeginInstall runs.
	dstRec, err := OpenForInstall(Config{FS: dstFS, IOPoolSyncMode: true, SegmentTargetBytes: 16 * PageSize})
	if err != nil {
		t.Fatalf("OpenForInstall: %v", err)
	}
	if _, err := dstRec.NewImportSegmentWriter(srcInfo.SegmentID); !errors.Is(err, ErrNeedsCatchup) {
		t.Fatalf("expected ErrNeedsCatchup before BeginInstall wipe on NewImportSegmentWriter, got %v", err)
	}
	if err := dstRec.CommitInstall(); !errors.Is(err, ErrNeedsCatchup) {
		t.Fatalf("expected ErrNeedsCatchup before BeginInstall wipe on CommitInstall, got %v", err)
	}

	// Start a partial install, then retry via re-entrant BeginInstall!
	if err := dstRec.BeginInstall(); err != nil {
		t.Fatalf("BeginInstall #1: %v", err)
	}
	wPartial, err := dstRec.NewImportSegmentWriter(srcInfo.SegmentID)
	if err != nil {
		t.Fatalf("NewImportSegmentWriter partial: %v", err)
	}
	if err := wPartial.WriteChunk(0, segBytes[:4096]); err != nil {
		t.Fatalf("partial WriteChunk: %v", err)
	}
	// Re-entrant BeginInstall wipes partial import and advances installGen.
	if err := dstRec.BeginInstall(); err != nil {
		t.Fatalf("re-entrant BeginInstall #2: %v", err)
	}
	if err := wPartial.WriteChunk(4096, segBytes[4096:]); !errors.Is(err, ErrInstallInProgress) {
		t.Fatalf("expected stale partial writer fenced, got %v", err)
	}
	_ = wPartial.Abort()

	// Complete clean import + CommitInstall.
	wClean, err := dstRec.NewImportSegmentWriter(srcInfo.SegmentID)
	if err != nil {
		t.Fatalf("NewImportSegmentWriter clean: %v", err)
	}
	if err := wClean.WriteChunk(0, segBytes); err != nil {
		t.Fatalf("clean WriteChunk: %v", err)
	}
	if _, err := wClean.Finalize(); err != nil {
		t.Fatalf("clean Finalize: %v", err)
	}
	if err := dstRec.CommitInstall(); err != nil {
		t.Fatalf("CommitInstall: %v", err)
	}
	if err := dstRec.Close(); err != nil {
		t.Fatalf("dstRec Close: %v", err)
	}

	// Normal Open now succeeds and serves the imported segment.
	dstFinal := openTestStore(t, dstFS, nil, 16*PageSize, nil)
	defer dstFinal.Close()
	got, err := dstFinal.ReadPayload(context.Background(), 0, ref1)
	if err != nil || string(got) != "installed-after-crash" {
		t.Fatalf("final read failed: %q err=%v", got, err)
	}
}

// Regression for P2-2: ReadSegmentChunk and ReadSegmentChunkContext clamp to ReadBufferPool.maxLeaseBytes().
func TestRegressionReadSegmentChunkClampedToReadPool(t *testing.T) {
	fs := newAlignedSimFS(10600)
	smallPool, err := NewReadBufferPool(ReadBufferPoolConfig{
		MaxNodeBytes:   4 * PageSize, // 16 KiB
		MaxTenantBytes: 4 * PageSize,
	})
	if err != nil {
		t.Fatalf("NewReadBufferPool: %v", err)
	}
	defer smallPool.Close()

	st := openTestStore(t, fs, nil, 64*PageSize, smallPool)
	defer st.Close()

	for i := 0; i < 12; i++ {
		if _, err := st.Append(1, uint64(i+1), 0, nil, bytes.Repeat([]byte(fmt.Sprintf("%d", i%10)), 2500)); err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
	}
	info, _, err := st.Seal(1)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}

	// Request 256 KiB starting at unaligned offset 2000 with only a 16 KiB ReadBufferPool!
	chunk, eof, err := st.ReadSegmentChunk(info.SegmentID, 2000, 256<<10)
	if err != nil {
		t.Fatalf("ReadSegmentChunk clamped failed: %v", err)
	}
	if eof || len(chunk) == 0 || len(chunk) > 4*PageSize-2000 {
		t.Fatalf("unexpected clamped chunk len=%d eof=%v", len(chunk), eof)
	}

	// Stream the entire segment using ReadSegmentChunkContext with maxBytes=256 KiB.
	var total int64
	for off := int64(0); ; {
		part, done, err := st.ReadSegmentChunkContext(context.Background(), info.SegmentID, off, 256<<10)
		if err != nil {
			t.Fatalf("ReadSegmentChunkContext at %d: %v", off, err)
		}
		total += int64(len(part))
		off += int64(len(part))
		if done {
			break
		}
	}
	if uint64(total) != info.FileSize {
		t.Fatalf("streamed %d bytes, want %d", total, info.FileSize)
	}
	if smallPool.InUseBytes() != 0 {
		t.Fatalf("pool leak: %d", smallPool.InUseBytes())
	}

	// Verify canonical filename parsing rejects seg-000000.dat and non-padded seg-1.dat.
	for _, bad := range []string{"seg-000000.dat", "seg-1.dat", "seg-01.dat", "seg-abc.dat"} {
		if _, ok := parseSegmentFileName(bad); ok {
			t.Fatalf("parseSegmentFileName(%q) should have been rejected", bad)
		}
	}
	if id, ok := parseSegmentFileName("seg-000001.dat"); !ok || id != 1 {
		t.Fatalf("parseSegmentFileName(seg-000001.dat) = (%d, %v)", id, ok)
	}
}

// Regression for second-pass P1-1: ImportSegmentWriter.Abort keeps importingSegs
// and ioWG held across fs.Remove so concurrent NewImportSegmentWriter or BeginInstall
// never has its new temp file unlinked.
func TestRegressionImportAbortTOCTOURace(t *testing.T) {
	srcFS := newAlignedSimFS(10700)
	src := openTestStore(t, srcFS, nil, 16*PageSize, nil)
	defer src.Close()
	ref, err := src.Append(1, 42, 0, nil, bytes.Repeat([]byte("T"), 2000))
	if err != nil {
		t.Fatalf("src Append: %v", err)
	}
	srcInfo, _, err := src.Seal(1)
	if err != nil {
		t.Fatalf("src Seal: %v", err)
	}
	segBytes, _, err := src.ReadSegmentChunk(srcInfo.SegmentID, 0, int(srcInfo.FileSize))
	if err != nil {
		t.Fatalf("ReadSegmentChunk: %v", err)
	}

	t.Run("ConcurrentAbortAndSameGenImport", func(t *testing.T) {
		for iter := 0; iter < 15; iter++ {
			dstFS := newAlignedSimFS(10710 + uint64(iter))
			dst := openTestStore(t, dstFS, nil, 16*PageSize, nil)

			w1, err := dst.NewImportSegmentWriter(srcInfo.SegmentID)
			if err != nil {
				t.Fatalf("iter %d NewImportSegmentWriter w1: %v", iter, err)
			}
			if err := w1.WriteChunk(0, segBytes[:4096]); err != nil {
				t.Fatalf("iter %d w1 WriteChunk: %v", iter, err)
			}

			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				_ = w1.Abort()
			}()
			go func() {
				defer wg.Done()
				var w2 *ImportSegmentWriter
				for {
					var oerr error
					w2, oerr = dst.NewImportSegmentWriter(srcInfo.SegmentID)
					if oerr == nil {
						break
					}
					if !errors.Is(oerr, ErrInvalidConfig) {
						t.Errorf("iter %d unexpected open error: %v", iter, oerr)
						return
					}
				}
				if err := w2.WriteChunk(0, segBytes); err != nil {
					t.Errorf("iter %d w2 WriteChunk: %v", iter, err)
					_ = w2.Abort()
					return
				}
				if _, err := w2.Finalize(); err != nil {
					t.Errorf("iter %d w2 Finalize: %v", iter, err)
					return
				}
			}()
			wg.Wait()

			if dst.HaltedErr() != nil {
				t.Fatalf("iter %d store halted: %v", iter, dst.HaltedErr())
			}
			got, err := dst.ReadPayload(context.Background(), 0, ref)
			if err != nil || !bytes.Equal(got, bytes.Repeat([]byte("T"), 2000)) {
				t.Fatalf("iter %d payload read failed: err=%v", iter, err)
			}
			_ = dst.Close()
		}
	})

	t.Run("ConcurrentAbortAndBeginInstallImport", func(t *testing.T) {
		for iter := 0; iter < 15; iter++ {
			dstFS := newAlignedSimFS(10750 + uint64(iter))
			dst := openTestStore(t, dstFS, nil, 16*PageSize, nil)

			w1, err := dst.NewImportSegmentWriter(srcInfo.SegmentID)
			if err != nil {
				t.Fatalf("iter %d NewImportSegmentWriter w1: %v", iter, err)
			}
			if err := w1.WriteChunk(0, segBytes[:4096]); err != nil {
				t.Fatalf("iter %d w1 WriteChunk: %v", iter, err)
			}

			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				_ = w1.Abort()
			}()
			go func() {
				defer wg.Done()
				if err := dst.BeginInstall(); err != nil {
					t.Errorf("iter %d BeginInstall: %v", iter, err)
					return
				}
				w2, err := dst.NewImportSegmentWriter(srcInfo.SegmentID)
				if err != nil {
					t.Errorf("iter %d w2 open: %v", iter, err)
					return
				}
				if err := w2.WriteChunk(0, segBytes); err != nil {
					t.Errorf("iter %d w2 WriteChunk: %v", iter, err)
					_ = w2.Abort()
					return
				}
				if _, err := w2.Finalize(); err != nil {
					t.Errorf("iter %d w2 Finalize: %v", iter, err)
					return
				}
				if err := dst.CommitInstall(); err != nil {
					t.Errorf("iter %d CommitInstall: %v", iter, err)
					return
				}
			}()
			wg.Wait()

			if dst.HaltedErr() != nil {
				t.Fatalf("iter %d store halted: %v", iter, dst.HaltedErr())
			}
			got, err := dst.ReadPayload(context.Background(), 0, ref)
			if err != nil || !bytes.Equal(got, bytes.Repeat([]byte("T"), 2000)) {
				t.Fatalf("iter %d payload read failed: err=%v", iter, err)
			}
			_ = dst.Close()
		}
	})
}
