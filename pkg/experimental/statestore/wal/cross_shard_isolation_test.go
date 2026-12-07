package wal

import (
	"bytes"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

type blockingReclaimFS struct {
	sys.FileStore

	blockRemove   chan struct{}
	removeEntered chan struct{}
	removeOnce    sync.Once

	blockSyncDir   chan struct{}
	syncDirEntered chan struct{}
	syncDirOnce    sync.Once
	armSyncDir     atomic.Bool

	failRemoveAfter atomic.Int32
	removeCalls     atomic.Int32
}

func (f *blockingReclaimFS) Remove(name string) error {
	if strings.HasPrefix(name, "wal-") && strings.HasSuffix(name, ".seg") {
		call := f.removeCalls.Add(1)
		if limit := f.failRemoveAfter.Load(); limit > 0 && call > limit {
			return errors.New("injected remove failure")
		}
		if f.blockRemove != nil {
			f.removeOnce.Do(func() {
				close(f.removeEntered)
				<-f.blockRemove
			})
		}
	}
	return f.FileStore.Remove(name)
}

func (f *blockingReclaimFS) SyncDir() error {
	if f.blockSyncDir != nil && f.armSyncDir.Load() {
		f.syncDirOnce.Do(func() {
			close(f.syncDirEntered)
			<-f.blockSyncDir
		})
	}
	return f.FileStore.SyncDir()
}

// TestWALReclaimDoesNotBlockUnrelatedShardWrites verifies that Reclaim performs
// Remove and SyncDir off w.mu so concurrent writes on an unrelated shard finish
// immediately even when Remove or SyncDir stalls.
func TestWALReclaimDoesNotBlockUnrelatedShardWrites(t *testing.T) {
	baseFS := sim.NewSimFS(sim.NewRand(7701))
	bfs := &blockingReclaimFS{
		FileStore:      baseFS,
		blockRemove:    make(chan struct{}),
		removeEntered:  make(chan struct{}),
		blockSyncDir:   make(chan struct{}),
		syncDirEntered: make(chan struct{}),
	}
	clk := sim.NewSimClock(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))

	w, err := Open(bfs, WithClock(clk), WithPerShardLSN(true), WithSegmentBytes(16<<10), WithLZ4(false))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	payload := bytes.Repeat([]byte("A"), 6<<10)
	for i := 0; i < 10; i++ {
		if _, err := w.Append(Record{ShardID: 1, Term: 1, Type: RecCreateRun, Payload: payload}); err != nil {
			t.Fatalf("Append shard 1 #%d: %v", i, err)
		}
	}
	if w.Stats().SealedSegments < 2 {
		t.Fatalf("expected >= 2 sealed segments, got %d", w.Stats().SealedSegments)
	}
	dur1 := w.ShardDurableLSN(1)

	reclaimDone := make(chan struct {
		n   int
		err error
	}, 1)
	go func() {
		bfs.armSyncDir.Store(true)
		n, err := w.Reclaim(func(shardID uint32) uint64 {
			if shardID == 1 {
				return dur1 + 1
			}
			return 0
		}, 0)
		reclaimDone <- struct {
			n   int
			err error
		}{n: n, err: err}
	}()

	// Wait until Reclaim is blocked inside fs.Remove.
	select {
	case <-bfs.removeEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Reclaim to enter Remove")
	}

	// Unrelated shard 2 writes MUST complete promptly while Remove is blocked.
	writeDone := make(chan error, 1)
	go func() {
		_, err := w.Append(Record{ShardID: 2, Term: 1, Type: RecCreateRun, Payload: []byte("shard2-during-remove")})
		writeDone <- err
	}()
	select {
	case err := <-writeDone:
		if err != nil {
			t.Fatalf("shard 2 Append during Remove: %v", err)
		}
	case <-time.After(2 * time.Second):
		close(bfs.blockRemove)
		close(bfs.blockSyncDir)
		t.Fatal("shard 2 Append blocked on Reclaim Remove")
	}

	// Release Remove so Reclaim blocks inside fs.SyncDir.
	close(bfs.blockRemove)
	select {
	case <-bfs.syncDirEntered:
	case <-time.After(3 * time.Second):
		close(bfs.blockSyncDir)
		t.Fatal("timed out waiting for Reclaim to enter SyncDir")
	}

	// Unrelated shard 2 writes MUST ALSO complete promptly while SyncDir is blocked.
	go func() {
		_, err := w.Append(Record{ShardID: 2, Term: 1, Type: RecCreateRun, Payload: []byte("shard2-during-syncdir")})
		writeDone <- err
	}()
	select {
	case err := <-writeDone:
		if err != nil {
			t.Fatalf("shard 2 Append during SyncDir: %v", err)
		}
	case <-time.After(2 * time.Second):
		close(bfs.blockSyncDir)
		t.Fatal("shard 2 Append blocked on Reclaim SyncDir")
	}

	close(bfs.blockSyncDir)
	res := <-reclaimDone
	if res.err != nil || res.n < 2 {
		t.Fatalf("Reclaim = (%d, %v), want (>=2, nil)", res.n, res.err)
	}
	if w.ShardDurableLSN(2) != 2 {
		t.Fatalf("shard 2 durable LSN = %d, want 2", w.ShardDurableLSN(2))
	}
}

// TestWALReclaimPartialRemoveFailureRestoresRemainingSegments verifies that if
// fs.Remove fails partway through an off-lock reclaim, the WAL halts cleanly
// while restoring un-removed segments into w.segments and reporting exact counts.
func TestWALReclaimPartialRemoveFailureRestoresRemainingSegments(t *testing.T) {
	baseFS := sim.NewSimFS(sim.NewRand(7702))
	bfs := &blockingReclaimFS{FileStore: baseFS}
	clk := sim.NewSimClock(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))

	w, err := Open(bfs, WithClock(clk), WithPerShardLSN(true), WithSegmentBytes(16<<10), WithLZ4(false))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	payload := bytes.Repeat([]byte("B"), 6<<10)
	for i := 0; i < 12; i++ {
		if _, err := w.Append(Record{ShardID: 1, Term: 1, Type: RecCreateRun, Payload: payload}); err != nil {
			t.Fatalf("Append #%d: %v", i, err)
		}
	}
	before := w.Stats()
	if before.SealedSegments < 3 {
		t.Fatalf("expected >= 3 sealed segments, got %d", before.SealedSegments)
	}

	// Succeed on first segment unlink, fail on second.
	dur1 := w.ShardDurableLSN(1)
	bfs.failRemoveAfter.Store(1)
	reclaimed, err := w.Reclaim(func(uint32) uint64 { return dur1 + 1 }, 0)
	if err == nil {
		t.Fatal("expected Reclaim error on injected Remove failure")
	}
	if reclaimed != 1 {
		t.Fatalf("reclaimed = %d, want 1", reclaimed)
	}
	if !w.Halted() {
		t.Fatal("expected WAL to be halted after Remove failure")
	}
	after := w.Stats()
	if after.ReclaimedSegments != 1 {
		t.Fatalf("ReclaimedSegments = %d, want 1", after.ReclaimedSegments)
	}
	if after.Segments != before.Segments-1 {
		t.Fatalf("Segments = %d, want %d (un-removed segments must be restored)", after.Segments, before.Segments-1)
	}
}

// TestWALDirtyCommitWatermarkIncrementalScan verifies that group commit only
// scans dirty shards (O(dirty)) instead of iterating every shard in w.committed.
func TestWALDirtyCommitWatermarkIncrementalScan(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(7703))
	clk := sim.NewSimClock(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))

	w, err := Open(fs, WithClock(clk), WithPerShardLSN(true), WithLZ4(false))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	const totalShards = 256
	for sid := uint32(1); sid <= totalShards; sid++ {
		lsn, err := w.Append(Record{ShardID: sid, Term: 1, Type: RecCreateRun, Payload: []byte("init")})
		if err != nil {
			t.Fatalf("Append shard %d: %v", sid, err)
		}
		w.RecordCommittedLSN(sid, lsn)
	}
	if err := w.PersistCommittedAll(); err != nil {
		t.Fatalf("PersistCommittedAll: %v", err)
	}

	// Reset counter after all 256 shards are clean/persisted.
	w.dirtyCommitScanEntries.Store(0)

	// Clean write with zero dirty shards must scan 0 entries.
	lsn42, err := w.Append(Record{ShardID: 42, Term: 1, Type: RecSaveStep, Payload: []byte("step-clean")})
	if err != nil {
		t.Fatalf("Append clean: %v", err)
	}
	if scanned := w.dirtyCommitScanEntries.Load(); scanned != 0 {
		t.Fatalf("clean flush scanned %d committed entries, want 0", scanned)
	}

	// Dirtying exactly 1 shard out of 256 must scan only 1 entry on next flush.
	w.RecordCommittedLSN(42, lsn42)
	if _, err := w.Append(Record{ShardID: 7, Term: 1, Type: RecSaveStep, Payload: []byte("piggyback-flush")}); err != nil {
		t.Fatalf("Append piggyback: %v", err)
	}
	if scanned := w.dirtyCommitScanEntries.Load(); scanned != 1 {
		t.Fatalf("single-dirty flush scanned %d entries, want 1 (out of %d total shards)", scanned, totalShards)
	}
	if got := w.PersistedCommittedLSN(42); got != lsn42 {
		t.Fatalf("PersistedCommittedLSN(42) = %d, want %d", got, lsn42)
	}

	// Subsequent flush with no new dirty commits must again scan 0 entries.
	if _, err := w.Append(Record{ShardID: 7, Term: 1, Type: RecSaveStep, Payload: []byte("post-clean")}); err != nil {
		t.Fatalf("Append post-clean: %v", err)
	}
	if scanned := w.dirtyCommitScanEntries.Load(); scanned != 1 {
		t.Fatalf("post-clean flush raised scanned entries to %d, want 1", scanned)
	}
}
