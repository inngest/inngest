package wal_test

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// countingOSFileStore wraps sys.FileStore (typically *sys.OSFileStore) to count
// exact wal.ckpt rewrites, segment fdatasyncs, and SyncDir barriers on real OS
// disk I/O.
type countingOSFileStore struct {
	sys.FileStore
	ckptRenames   atomic.Int64
	ckptFsyncs    atomic.Int64
	segFsyncs     atomic.Int64
	syncDirCalls  atomic.Int64
	totalPwrites  atomic.Int64
	totalPwritten atomic.Int64
}

type countingOSFile struct {
	sys.File
	parent *countingOSFileStore
	isCkpt bool
	isSeg  bool
}

func (f *countingOSFile) Pwrite(p []byte, off int64) (int, error) {
	n, err := f.File.Pwrite(p, off)
	if n > 0 {
		f.parent.totalPwrites.Add(1)
		f.parent.totalPwritten.Add(int64(n))
	}
	return n, err
}

func (f *countingOSFile) Fdatasync() error {
	err := f.File.Fdatasync()
	if f.isCkpt {
		f.parent.ckptFsyncs.Add(1)
	} else if f.isSeg {
		f.parent.segFsyncs.Add(1)
	}
	return err
}

func (s *countingOSFileStore) Open(name string) (sys.File, error) {
	f, err := s.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &countingOSFile{
		File:   f,
		parent: s,
		isCkpt: strings.HasPrefix(name, "wal.ckpt"),
		isSeg:  strings.HasPrefix(name, "wal-") && strings.HasSuffix(name, ".seg"),
	}, nil
}

func (s *countingOSFileStore) Rename(oldName, newName string) error {
	if newName == "wal.ckpt" {
		s.ckptRenames.Add(1)
	}
	return s.FileStore.Rename(oldName, newName)
}

func (s *countingOSFileStore) SyncDir() error {
	s.syncDirCalls.Add(1)
	return s.FileStore.SyncDir()
}

// gateSegSyncFS wraps *sim.SimFS to pause or fail Fdatasync calls on WAL
// segment files while allowing wal.ckpt writes to proceed independently.
type gateSegSyncFS struct {
	*sim.SimFS
	mu           sync.Mutex
	gateArmed    bool
	entered      chan struct{}
	release      chan struct{}
	failNextSeg  error
	panicNextSeg any
	ckptRenames  atomic.Int64
	segFsyncs    atomic.Int64
}

type gateSegFile struct {
	sys.File
	parent *gateSegSyncFS
	isSeg  bool
}

func newGateSegSyncFS(seed uint64) *gateSegSyncFS {
	return &gateSegSyncFS{SimFS: sim.NewSimFS(sim.NewRand(seed))}
}

func (g *gateSegSyncFS) ArmNextSegSync() (entered <-chan struct{}, release func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	ent := make(chan struct{})
	rel := make(chan struct{})
	g.gateArmed = true
	g.entered = ent
	g.release = rel
	var once sync.Once
	return ent, func() { once.Do(func() { close(rel) }) }
}

func (g *gateSegSyncFS) FailNextSegSync(err error) {
	g.mu.Lock()
	g.failNextSeg = err
	g.mu.Unlock()
}

func (g *gateSegSyncFS) PanicNextSegSync(v any) {
	g.mu.Lock()
	g.panicNextSeg = v
	g.mu.Unlock()
}

func (g *gateSegSyncFS) Open(name string) (sys.File, error) {
	f, err := g.SimFS.Open(name)
	if err != nil {
		return nil, err
	}
	return &gateSegFile{
		File:   f,
		parent: g,
		isSeg:  strings.HasPrefix(name, "wal-") && strings.HasSuffix(name, ".seg"),
	}, nil
}

func (g *gateSegSyncFS) Rename(oldName, newName string) error {
	if newName == "wal.ckpt" {
		g.ckptRenames.Add(1)
	}
	return g.SimFS.Rename(oldName, newName)
}

func (f *gateSegFile) Fdatasync() error {
	if f.isSeg {
		f.parent.mu.Lock()
		var ent, rel chan struct{}
		if f.parent.gateArmed {
			f.parent.gateArmed = false
			ent = f.parent.entered
			rel = f.parent.release
		}
		failErr := f.parent.failNextSeg
		if failErr != nil {
			f.parent.failNextSeg = nil
		}
		panicVal := f.parent.panicNextSeg
		if panicVal != nil {
			f.parent.panicNextSeg = nil
		}
		f.parent.mu.Unlock()
		if ent != nil {
			close(ent)
			<-rel
		}
		if panicVal != nil {
			panic(panicVal)
		}
		if failErr != nil {
			return failErr
		}
		f.parent.segFsyncs.Add(1)
	}
	return f.File.Fdatasync()
}

func TestWaitForCommitBatch_PiggybacksOntoPendingAndActiveFlushing(t *testing.T) {
	t.Run("leads_pending_batch_with_zero_ckpt_writes", func(t *testing.T) {
		gfs := newGateSegSyncFS(9101)
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		w, err := wal.Open(gfs, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithWALDelay(time.Hour))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = w.Close() }()

		// Flush shard 1 LSN 1 durably.
		if _, err := w.AppendSync(wal.Record{Type: wal.RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("s1-1")}); err != nil {
			t.Fatalf("AppendSync s1: %v", err)
		}
		// Buffer shard 2 LSN 1 in w.pending (not flushed yet due to WALDelay=1h).
		sa2, err := w.AppendStaged(wal.Record{Type: wal.RecSaveStep, ShardID: 2, Term: 1, Payload: []byte("s2-1")}, false)
		if err != nil {
			t.Fatalf("AppendStaged s2: %v", err)
		}
		if w.ShardDurableLSN(2) != 0 {
			t.Fatalf("expected shard 2 to remain pending, durable=%d", w.ShardDurableLSN(2))
		}

		// Record shard 1 commit and call WaitForCommitBatch: must lead flush of
		// shard 2's pending batch and piggyback shard 1's commit with zero wal.ckpt rewrites.
		ckptsBefore := gfs.ckptRenames.Load()
		segSyncsBefore := gfs.segFsyncs.Load()
		w.RecordCommittedLSN(1, 1)
		w.WaitForCommitBatch(1, 1)
		if err := w.PersistCommittedLSN(1, 1); err != nil {
			t.Fatalf("PersistCommittedLSN: %v", err)
		}
		if got := w.PersistedCommittedLSN(1); got != 1 {
			t.Fatalf("PersistedCommittedLSN(1) = %d, want 1", got)
		}
		if got := w.ShardDurableLSN(2); got != sa2.LSN {
			t.Fatalf("expected shard 2 pending batch to be flushed durably, got %d want %d", got, sa2.LSN)
		}
		if got := gfs.ckptRenames.Load() - ckptsBefore; got != 0 {
			t.Fatalf("expected 0 wal.ckpt rewrites, got %d", got)
		}
		if got := gfs.segFsyncs.Load() - segSyncsBefore; got != 1 {
			t.Fatalf("expected exactly 1 segment fdatasync, got %d", got)
		}
	})

	t.Run("joins_active_flushing_then_piggybacks_pending_batch", func(t *testing.T) {
		gfs := newGateSegSyncFS(9102)
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		w, err := wal.Open(gfs, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithWALDelay(time.Hour))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = w.Close() }()

		// Make shard 1 LSN 1 durable.
		if _, err := w.AppendSync(wal.Record{Type: wal.RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("s1-1")}); err != nil {
			t.Fatalf("AppendSync s1: %v", err)
		}

		// Pause shard 2's AppendSync inside Fdatasync (batch #1, does NOT carry shard 1 commit yet).
		entered, release := gfs.ArmNextSegSync()
		defer release()
		s2Done := make(chan error, 1)
		go func() {
			_, err := w.AppendSync(wal.Record{Type: wal.RecSaveStep, ShardID: 2, Term: 1, Payload: []byte("s2-1")})
			s2Done <- err
		}()
		<-entered

		// Stage shard 3 into w.pending while batch #1 is in-flight, and record shard 1 commit.
		if _, err := w.AppendStaged(wal.Record{Type: wal.RecSaveStep, ShardID: 3, Term: 1, Payload: []byte("s3-1")}, false); err != nil {
			t.Fatalf("AppendStaged s3: %v", err)
		}
		w.RecordCommittedLSN(1, 1)

		// Launch multiple concurrent WaitForCommitBatch callers for shard 1;
		// they should wait for batch #1, then ONE leads batch #2 (carrying shard 3 +
		// shard 1 commit) and the rest join batch #2 with ZERO wal.ckpt rewrites.
		const waiters = 8
		ckptsBefore := gfs.ckptRenames.Load()
		var wg sync.WaitGroup
		waitDone := make(chan struct{})
		for i := 0; i < waiters; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				w.WaitForCommitBatch(1, 1)
				if err := w.PersistCommittedLSN(1, 1); err != nil {
					t.Errorf("PersistCommittedLSN: %v", err)
				}
			}()
		}
		go func() {
			wg.Wait()
			close(waitDone)
		}()

		// Give goroutines a brief moment to enter WaitForCommitBatch, then release batch #1.
		time.Sleep(5 * time.Millisecond)
		release()
		if err := <-s2Done; err != nil {
			t.Fatalf("s2 AppendSync: %v", err)
		}
		<-waitDone

		if got := w.PersistedCommittedLSN(1); got != 1 {
			t.Fatalf("PersistedCommittedLSN(1) = %d, want 1", got)
		}
		if got := w.ShardDurableLSN(3); got != 1 {
			t.Fatalf("expected shard 3 pending batch to flush, durable=%d", got)
		}
		if got := gfs.ckptRenames.Load() - ckptsBefore; got != 0 {
			t.Fatalf("expected 0 wal.ckpt rewrites across %d concurrent callers, got %d", waiters, got)
		}
	})

	t.Run("commit_only_batch_when_idle_zero_ckpt_writes", func(t *testing.T) {
		for _, perShard := range []bool{true, false} {
			name := "global_lsn"
			if perShard {
				name = "per_shard_lsn"
			}
			t.Run(name, func(t *testing.T) {
				gfs := newGateSegSyncFS(9103)
				clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
				w, err := wal.Open(gfs, wal.WithClock(clk), wal.WithPerShardLSN(perShard), wal.WithWALDelay(0))
				if err != nil {
					t.Fatalf("Open: %v", err)
				}
				defer func() { _ = w.Close() }()

				lsn1, err := w.AppendSync(wal.Record{Type: wal.RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("s1-1")})
				if err != nil {
					t.Fatalf("AppendSync s1: %v", err)
				}
				lsn2, err := w.AppendSync(wal.Record{Type: wal.RecSaveStep, ShardID: 2, Term: 1, Payload: []byte("s2-1")})
				if err != nil {
					t.Fatalf("AppendSync s2: %v", err)
				}

				ckptsBefore := gfs.ckptRenames.Load()
				syncDirsBefore := gfs.Stats().SyncDirCount
				w.RecordCommittedLSN(1, lsn1)
				w.RecordCommittedLSN(2, lsn2)
				// WAL is idle (len(w.pending) == 0 && !w.flushing): Tier 2 emits one
				// commit-only WAL batch covering BOTH shards with zero wal.ckpt rewrites.
				w.WaitForCommitBatch(1, lsn1)
				if err := w.PersistCommittedLSN(1, lsn1); err != nil {
					t.Fatalf("PersistCommittedLSN(1): %v", err)
				}
				if err := w.PersistCommittedLSN(2, lsn2); err != nil {
					t.Fatalf("PersistCommittedLSN(2): %v", err)
				}
				if got := w.PersistedCommittedLSN(1); got != lsn1 {
					t.Fatalf("PersistedCommittedLSN(1) = %d, want %d", got, lsn1)
				}
				if got := w.PersistedCommittedLSN(2); got != lsn2 {
					t.Fatalf("PersistedCommittedLSN(2) = %d, want %d", got, lsn2)
				}
				if got := gfs.ckptRenames.Load() - ckptsBefore; got != 0 {
					t.Fatalf("expected 0 wal.ckpt rewrites, got %d", got)
				}
				if got := gfs.Stats().SyncDirCount - syncDirsBefore; got != 0 {
					t.Fatalf("expected 0 SyncDir calls for commit-only batch, got %d", got)
				}
			})
		}
	})
}

func TestWaitForCommitBatch_StalledWriteIsolation(t *testing.T) {
	gfs := newGateSegSyncFS(9201)
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	w, err := wal.Open(gfs, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithWALDelay(time.Hour))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	if _, err := w.AppendSync(wal.Record{Type: wal.RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("s1-1")}); err != nil {
		t.Fatalf("AppendSync s1: %v", err)
	}
	if _, err := w.AppendSync(wal.Record{Type: wal.RecSaveStep, ShardID: 2, Term: 1, Payload: []byte("s2-1")}); err != nil {
		t.Fatalf("AppendSync s2: %v", err)
	}

	// Stall a commit-only WAL batch for shard 1 inside Fdatasync.
	entered, release := gfs.ArmNextSegSync()
	defer release()
	w.RecordCommittedLSN(1, 1)
	s1Done := make(chan struct{})
	go func() {
		defer close(s1Done)
		w.WaitForCommitBatch(1, 1)
	}()
	<-entered

	// Now shard 2 records its commit and calls WaitForCommitBatch + PersistCommittedLSN
	// while shard 1's commit-only batch is stalled in Fdatasync.
	w.RecordCommittedLSN(2, 1)
	s2Err := make(chan error, 1)
	go func() {
		w.WaitForCommitBatch(2, 1)
		s2Err <- w.PersistCommittedLSN(2, 1)
	}()

	// Advance SimClock by 1ms; shard 2 must time out its wait and save wal.ckpt
	// without deadlocking on shard 1's stalled WAL sync!
	deadline := time.Now().Add(2 * time.Second)
	for {
		clk.Advance(time.Millisecond)
		select {
		case err := <-s2Err:
			if err != nil {
				t.Fatalf("shard 2 PersistCommittedLSN failed: %v", err)
			}
			goto done
		case <-time.After(5 * time.Millisecond):
			if time.Now().After(deadline) {
				t.Fatal("stalled commit-only WAL batch deadlocked shard 2 PersistCommittedLSN")
			}
		}
	}
done:
	if got := w.PersistedCommittedLSN(2); got != 1 {
		t.Fatalf("PersistedCommittedLSN(2) = %d, want 1", got)
	}
	if gfs.ckptRenames.Load() == 0 {
		t.Fatal("expected shard 2 fallback to wal.ckpt while WAL sync stalled")
	}
	release()
	<-s1Done
	if got := w.PersistedCommittedLSN(1); got != 1 {
		t.Fatalf("PersistedCommittedLSN(1) after release = %d, want 1", got)
	}
}

func TestWaitForCommitBatch_ClosedHaltedResetTruncateForget(t *testing.T) {
	t.Run("closed_wal_no_hang", func(t *testing.T) {
		gfs := newGateSegSyncFS(9301)
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		w, err := wal.Open(gfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if _, err := w.AppendSync(wal.Record{Type: wal.RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("a")}); err != nil {
			t.Fatalf("AppendSync: %v", err)
		}
		w.RecordCommittedLSN(1, 1)
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		w.WaitForCommitBatch(1, 1)
		if err := w.PersistCommittedLSN(1, 1); !errors.Is(err, wal.ErrWALClosed) {
			t.Fatalf("PersistCommittedLSN after Close = %v, want ErrWALClosed", err)
		}
	})

	t.Run("halted_on_commit_only_fsync_error_surfaces_to_persist", func(t *testing.T) {
		gfs := newGateSegSyncFS(9302)
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		w, err := wal.Open(gfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = w.Close() }()
		if _, err := w.AppendSync(wal.Record{Type: wal.RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("a")}); err != nil {
			t.Fatalf("AppendSync: %v", err)
		}
		w.RecordCommittedLSN(1, 1)
		gfs.FailNextSegSync(errors.New("injected commit-only fsync error"))
		w.WaitForCommitBatch(1, 1)
		if got := w.PersistedCommittedLSN(1); got != 0 {
			t.Fatalf("PersistedCommittedLSN(1) after failed fsync = %d, want 0", got)
		}
		if err := w.PersistCommittedLSN(1, 1); !errors.Is(err, wal.ErrWALHalted) {
			t.Fatalf("PersistCommittedLSN after commit-only fsync error = %v, want ErrWALHalted", err)
		}
	})

	t.Run("forgotten_shard_skips_piggyback_and_unforgets_on_persist", func(t *testing.T) {
		gfs := newGateSegSyncFS(9303)
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		w, err := wal.Open(gfs, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithWALDelay(time.Hour))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = w.Close() }()
		for i := 0; i < 3; i++ {
			if _, err := w.AppendSync(wal.Record{Type: wal.RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("a")}); err != nil {
				t.Fatalf("AppendSync %d: %v", i, err)
			}
		}
		if err := w.ForgetShard(1); err != nil {
			t.Fatalf("ForgetShard: %v", err)
		}
		w.RecordCommittedLSN(1, 3)
		// WaitForCommitBatch must safely skip the forgotten shard without hanging.
		w.WaitForCommitBatch(1, 3)
		if err := w.PersistCommittedLSN(1, 3); err != nil {
			t.Fatalf("PersistCommittedLSN: %v", err)
		}
		if w.IsShardForgotten(1) {
			t.Fatal("expected PersistCommittedLSN to un-forget shard 1")
		}
		if got := w.PersistedCommittedLSN(1); got != 3 {
			t.Fatalf("PersistedCommittedLSN(1) = %d, want 3", got)
		}
	})

	t.Run("reset_and_truncate_with_commit_only_batches_across_reopen", func(t *testing.T) {
		gfs := newGateSegSyncFS(9304)
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		w, err := wal.Open(gfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		for i := 0; i < 5; i++ {
			if _, err := w.AppendSync(wal.Record{Type: wal.RecSaveStep, ShardID: 1, Term: 1, Payload: []byte(fmt.Sprintf("v-%d", i))}); err != nil {
				t.Fatalf("AppendSync %d: %v", i, err)
			}
		}
		// Persist commit=3 via commit-only WAL batch.
		w.RecordCommittedLSN(1, 3)
		w.WaitForCommitBatch(1, 3)
		if err := w.PersistCommittedLSN(1, 3); err != nil {
			t.Fatalf("PersistCommittedLSN(3): %v", err)
		}
		if gfs.ckptRenames.Load() != 0 {
			t.Fatalf("expected commit-only batch (0 wal.ckpt rewrites), got %d", gfs.ckptRenames.Load())
		}

		// Truncate below persisted commit=3 must still fail closed!
		if err := w.AppendShardTruncate(1, 1, 2, 0); !errors.Is(err, wal.ErrTruncateBelowCommitted) {
			t.Fatalf("AppendShardTruncate(2) = %v, want ErrTruncateBelowCommitted", err)
		}

		// Reset shard 1 back to LSN 1, append LSN 2, commit LSN 2 via commit-only batch.
		if err := w.AppendShardReset(1, 2, 1, 0); err != nil {
			t.Fatalf("AppendShardReset: %v", err)
		}
		if _, err := w.AppendSync(wal.Record{Type: wal.RecSaveStep, ShardID: 1, Term: 2, Payload: []byte("post-reset")}); err != nil {
			t.Fatalf("AppendSync post-reset: %v", err)
		}
		w.RecordCommittedLSN(1, 2)
		w.WaitForCommitBatch(1, 2)
		if err := w.PersistCommittedLSN(1, 2); err != nil {
			t.Fatalf("PersistCommittedLSN(2): %v", err)
		}

		// Seal the segment (now has reset + trailing commit-only batch) and reopen!
		if err := w.SealActiveSegment(); err != nil {
			t.Fatalf("SealActiveSegment: %v", err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		w2, err := wal.Open(gfs.SimFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("reopen: %v", err)
		}
		defer func() { _ = w2.Close() }()
		if got := w2.PersistedCommittedLSN(1); got != 2 {
			t.Fatalf("reopened PersistedCommittedLSN(1) = %d, want 2", got)
		}
		var replayed []string
		if err := w2.ReplayShard(1, 1, func(r wal.Record) error {
			replayed = append(replayed, string(r.Payload))
			return nil
		}); err != nil {
			t.Fatalf("ReplayShard: %v", err)
		}
		if len(replayed) != 1 || replayed[0] != "post-reset" {
			t.Fatalf("ReplayShard after reset + commit-only batch = %v, want [post-reset]", replayed)
		}
	})
}

func TestCommitOnlyBatch_CrashRecoverySealAndReclaim(t *testing.T) {
	crashModes := []struct {
		name string
		mode sim.PowerLossMode
	}{
		{name: "DropAll", mode: sim.PowerLossDropAll},
		{name: "ReorderSubset", mode: sim.PowerLossReorderSubset},
	}

	for _, cm := range crashModes {
		for _, perShard := range []bool{true, false} {
			for _, sealBeforeCrash := range []bool{false, true} {
				name := fmt.Sprintf("%s_perShard=%v_seal=%v", cm.name, perShard, sealBeforeCrash)
				t.Run(name, func(t *testing.T) {
					sfs := sim.NewSimFS(sim.NewRand(9401))
					clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
					w, err := wal.Open(sfs,
						wal.WithClock(clk),
						wal.WithPerShardLSN(perShard),
						wal.WithSegmentBytes(64<<10),
					)
					if err != nil {
						t.Fatalf("Open: %v", err)
					}

					expectedPayloads := make(map[uint32][][]byte)
					expectedPersisted := make(map[uint32]uint64)

					// Interleave records and commit-only WAL batches across 3 shards.
					for round := 0; round < 6; round++ {
						for _, sid := range []uint32{1, 2, 3} {
							p := []byte(fmt.Sprintf("shard-%d-round-%d-payload-data", sid, round))
							lsn, err := w.AppendSync(wal.Record{
								Type:    wal.RecPartitionBatch,
								ShardID: sid,
								Term:    1,
								Payload: p,
							})
							if err != nil {
								t.Fatalf("AppendSync s%d r%d: %v", sid, round, err)
							}
							expectedPayloads[sid] = append(expectedPayloads[sid], p)
							// Commit via commit-only WAL batch on idle WAL.
							w.RecordCommittedLSN(sid, lsn)
							w.WaitForCommitBatch(sid, lsn)
							if err := w.PersistCommittedLSN(sid, lsn); err != nil {
								t.Fatalf("PersistCommittedLSN s%d r%d: %v", sid, round, err)
							}
							expectedPersisted[sid] = lsn
						}
					}

					if sealBeforeCrash {
						// Seal with trailing commit-only batch right before the footer!
						if err := w.SealActiveSegment(); err != nil {
							t.Fatalf("SealActiveSegment: %v", err)
						}
					}

					// Crash WITHOUT calling Close (simulating real power loss)!
					sfs.Crash(cm.mode)

					w2, err := wal.Open(sfs, wal.WithClock(clk), wal.WithPerShardLSN(perShard))
					if err != nil {
						t.Fatalf("reopen after %s: %v", cm.name, err)
					}
					defer func() { _ = w2.Close() }()

					// Verify exact PersistedCommittedLSN survival across crash.
					for sid, want := range expectedPersisted {
						if got := w2.PersistedCommittedLSN(sid); got != want {
							t.Fatalf("after %s: PersistedCommittedLSN(%d) = %d, want %d", cm.name, sid, got, want)
						}
					}

					// Verify exact record replay via both Replay and ReplayShard.
					for sid, wantList := range expectedPayloads {
						var gotList [][]byte
						if err := w2.ReplayShard(sid, 1, func(r wal.Record) error {
							gotList = append(gotList, bytes.Clone(r.Payload))
							return nil
						}); err != nil {
							t.Fatalf("ReplayShard(%d): %v", sid, err)
						}
						if len(gotList) != len(wantList) {
							t.Fatalf("ReplayShard(%d) count = %d, want %d", sid, len(gotList), len(wantList))
						}
						for i := range wantList {
							if !bytes.Equal(gotList[i], wantList[i]) {
								t.Fatalf("ReplayShard(%d)[%d] mismatch: got %q want %q", sid, i, gotList[i], wantList[i])
							}
						}
					}

					var totalReplay int
					if err := w2.Replay(0, func(r wal.Record) error {
						totalReplay++
						return nil
					}); err != nil {
						t.Fatalf("Replay(0): %v", err)
					}
					if totalReplay != 18 {
						t.Fatalf("Replay(0) count = %d, want 18", totalReplay)
					}

					// Now seal, checkpoint, reclaim all sealed segments, crash again,
					// and verify Reclaim preserved PersistedCommittedLSN into wal.ckpt!
					if !sealBeforeCrash {
						if err := w2.SealActiveSegment(); err != nil {
							t.Fatalf("SealActiveSegment post-reopen: %v", err)
						}
					}
					// Append one new record in the new active segment so sealed segment is reclaimable.
					for _, sid := range []uint32{1, 2, 3} {
						if err := w2.SetCheckpoint(sid, expectedPersisted[sid]+1); err != nil {
							t.Fatalf("SetCheckpoint(%d): %v", sid, err)
						}
					}
					reclaimed, err := w2.Reclaim(func(sid uint32) uint64 { return w2.Checkpoint(sid) }, 0)
					if err != nil {
						t.Fatalf("Reclaim: %v", err)
					}
					if reclaimed == 0 {
						t.Fatal("expected sealed segment with commit-only batches to be reclaimed")
					}
					sfs.Crash(cm.mode)

					w3, err := wal.Open(sfs, wal.WithClock(clk), wal.WithPerShardLSN(perShard))
					if err != nil {
						t.Fatalf("reopen after reclaim + crash: %v", err)
					}
					defer func() { _ = w3.Close() }()
					for sid, want := range expectedPersisted {
						if got := w3.PersistedCommittedLSN(sid); got != want {
							t.Fatalf("after reclaim + crash: PersistedCommittedLSN(%d) = %d, want %d", sid, got, want)
						}
					}
				})
			}
		}
	}
}

func TestCommitOnlyBatch_GlobalLSNOtherShardCommitRecovery(t *testing.T) {
	cases := []struct {
		name      string
		seal      bool
		withReset bool
	}{
		{name: "unsealed", seal: false, withReset: false},
		{name: "sealed", seal: true, withReset: false},
		{name: "sealed_with_reset", seal: true, withReset: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gfs := newGateSegSyncFS(9501)
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
			w, err := wal.Open(gfs, wal.WithClock(clk), wal.WithPerShardLSN(false))
			if err != nil {
				t.Fatalf("Open: %v", err)
			}

			// Append 5 records for Shard 1 only (global LSNs 1..5); Shard 2 has
			// zero records in Segment 1.
			var lastLSN uint64
			for i := 0; i < 5; i++ {
				lsn, err := w.AppendSync(wal.Record{
					Type:    wal.RecSaveStep,
					ShardID: 1,
					Term:    1,
					Payload: []byte(fmt.Sprintf("s1-%d", i+1)),
				})
				if err != nil {
					t.Fatalf("AppendSync %d: %v", i, err)
				}
				lastLSN = lsn
			}
			if lastLSN != 5 {
				t.Fatalf("expected global LSN 5, got %d", lastLSN)
			}

			if tc.withReset {
				// Add a RecShardReset for Shard 3 at LSN 5 so the sealed segment
				// takes the recoverSealedSegmentWithReset recovery path while
				// Shard 2 still has zero records in Segment 1.
				if err := w.AppendShardReset(3, 2, 5, 0); err != nil {
					t.Fatalf("AppendShardReset(3): %v", err)
				}
			}

			// Persist Shard 2 commit at LSN 5 strictly via commit-only WAL batch
			// (zero wal.ckpt rewrites).
			ckptsBefore := gfs.ckptRenames.Load()
			w.RecordCommittedLSN(2, 5)
			w.WaitForCommitBatch(2, 5)
			if err := w.PersistCommittedLSN(2, 5); err != nil {
				t.Fatalf("PersistCommittedLSN(2, 5): %v", err)
			}
			if got := gfs.ckptRenames.Load() - ckptsBefore; got != 0 {
				t.Fatalf("expected 0 wal.ckpt rewrites, got %d", got)
			}
			if got := w.PersistedCommittedLSN(2); got != 5 {
				t.Fatalf("PersistedCommittedLSN(2) before reopen = %d, want 5", got)
			}

			if tc.seal {
				if err := w.SealActiveSegment(); err != nil {
					t.Fatalf("SealActiveSegment: %v", err)
				}
			}
			if err := w.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			w2, err := wal.Open(gfs.SimFS, wal.WithClock(clk), wal.WithPerShardLSN(false))
			if err != nil {
				t.Fatalf("reopen: %v", err)
			}
			defer func() { _ = w2.Close() }()

			if got := w2.PersistedCommittedLSN(2); got != 5 {
				t.Fatalf("reopened PersistedCommittedLSN(2) = %d, want 5", got)
			}
			if got := w2.DurableLSN(); got != 5 {
				t.Fatalf("reopened DurableLSN = %d, want 5", got)
			}
		})
	}
}

func TestCommitOnlyBatch_ForgetShardRaceSealReopen(t *testing.T) {
	for _, simulateMidRotationCrash := range []bool{false, true} {
		name := "with_next_segment"
		if simulateMidRotationCrash {
			name = "sealed_is_last_segment"
		}
		t.Run(name, func(t *testing.T) {
			gfs := newGateSegSyncFS(9502)
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
			w, err := wal.Open(gfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
			if err != nil {
				t.Fatalf("Open: %v", err)
			}

			if _, err := w.AppendSync(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 1,
				Term:    1,
				Payload: []byte("s1-r1"),
			}); err != nil {
				t.Fatalf("AppendSync: %v", err)
			}

			// Pause the commit-only WAL batch for Shard 1 inside Fdatasync.
			entered, release := gfs.ArmNextSegSync()
			defer release()
			w.RecordCommittedLSN(1, 1)
			waitDone := make(chan struct{})
			go func() {
				defer close(waitDone)
				w.WaitForCommitBatch(1, 1)
			}()
			<-entered

			// Race ForgetShard(1) while the commit-only batch is in-flight off-lock.
			// Once the batch finishes syncing, its frame is on disk past lastEnd,
			// but Shard 1 is forgotten/resetGen-bumped so seg.committed stays empty
			// and the sealed footer carries len(footer.Commits) == 0.
			if err := w.ForgetShard(1); err != nil {
				t.Fatalf("ForgetShard(1): %v", err)
			}
			release()
			<-waitDone

			if err := w.SealActiveSegment(); err != nil {
				t.Fatalf("SealActiveSegment: %v", err)
			}
			if err := w.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			if simulateMidRotationCrash {
				// Simulate crash right after sealing wal-00000001.seg before
				// wal-00000002.seg becomes visible so wal-00000001.seg is isLast
				// on recovery; rejecting readSealedFooter would truncate its footer.
				if err := gfs.SimFS.Remove("wal-00000002.seg"); err != nil {
					t.Fatalf("Remove wal-00000002.seg: %v", err)
				}
			}

			seg1, err := gfs.SimFS.Open("wal-00000001.seg")
			if err != nil {
				t.Fatalf("Open wal-00000001.seg: %v", err)
			}
			sizeBefore, err := seg1.Size()
			_ = seg1.Close()
			if err != nil {
				t.Fatalf("Size before reopen: %v", err)
			}

			w2, err := wal.Open(gfs.SimFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			if err != nil {
				t.Fatalf("reopen: %v", err)
			}
			defer func() { _ = w2.Close() }()

			seg1After, err := gfs.SimFS.Open("wal-00000001.seg")
			if err != nil {
				t.Fatalf("Open wal-00000001.seg after reopen: %v", err)
			}
			sizeAfter, err := seg1After.Size()
			_ = seg1After.Close()
			if err != nil {
				t.Fatalf("Size after reopen: %v", err)
			}
			if sizeAfter != sizeBefore {
				t.Fatalf("sealed segment was truncated on reopen: sizeBefore=%d sizeAfter=%d", sizeBefore, sizeAfter)
			}

			st := w2.Stats()
			if st.SealedSegments != 1 {
				t.Fatalf("expected 1 sealed segment after reopen, got %d (active=%d)", st.SealedSegments, st.ActiveSegments)
			}
			if simulateMidRotationCrash && st.ActiveSegments != 0 {
				t.Fatalf("expected 0 active segments when sealed segment is last, got %d", st.ActiveSegments)
			}
			if !w2.IsShardForgotten(1) {
				t.Fatal("expected shard 1 to remain forgotten after reopen")
			}
			var replayed []string
			if err := w2.ReplayShard(1, 1, func(r wal.Record) error {
				replayed = append(replayed, string(r.Payload))
				return nil
			}); err != nil {
				t.Fatalf("ReplayShard(1): %v", err)
			}
			if len(replayed) != 1 || replayed[0] != "s1-r1" {
				t.Fatalf("ReplayShard(1) = %v, want [s1-r1]", replayed)
			}
		})
	}
}

func TestWaitForCommitBatch_PanicInFdatasyncDoesNotDeadlockClose(t *testing.T) {
	gfs := newGateSegSyncFS(9503)
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	w, err := wal.Open(gfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	if _, err := w.AppendSync(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 1,
		Term:    1,
		Payload: []byte("panic-test"),
	}); err != nil {
		t.Fatalf("AppendSync: %v", err)
	}

	w.RecordCommittedLSN(1, 1)
	gfs.PanicNextSegSync("injected Fdatasync panic during WaitForCommitBatch")

	var recovered any
	func() {
		defer func() {
			recovered = recover()
		}()
		w.WaitForCommitBatch(1, 1)
	}()
	if recovered == nil {
		t.Fatal("expected panic from injected Fdatasync during WaitForCommitBatch")
	}

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- w.Close()
	}()
	select {
	case err := <-closeDone:
		if err != nil && !errors.Is(err, wal.ErrWALHalted) {
			t.Fatalf("Close after recovered panic returned unexpected error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Close deadlocked on w.mu after panic inside WaitForCommitBatch")
	}
}

func TestCommitOnlyBatch_TornTailAndMidSegmentCorruption(t *testing.T) {
	segFileSize := func(t *testing.T, sfs *sim.SimFS, name string) int64 {
		t.Helper()
		f, err := sfs.Open(name)
		if err != nil {
			t.Fatalf("Open(%s): %v", name, err)
		}
		defer func() { _ = f.Close() }()
		sz, err := f.Size()
		if err != nil {
			t.Fatalf("Size(%s): %v", name, err)
		}
		return sz
	}

	tailCases := []struct {
		name    string
		corrupt func(t *testing.T, sfs *sim.SimFS, goodEnd, totalSize int64)
	}{
		{
			name: "partial_header",
			corrupt: func(t *testing.T, sfs *sim.SimFS, goodEnd, totalSize int64) {
				f, err := sfs.Open("wal-00000001.seg")
				if err != nil {
					t.Fatalf("Open: %v", err)
				}
				defer func() { _ = f.Close() }()
				if err := f.Truncate(goodEnd + wal.BatchHeaderSize/2); err != nil {
					t.Fatalf("Truncate partial_header: %v", err)
				}
				if err := f.Fdatasync(); err != nil {
					t.Fatalf("Fdatasync: %v", err)
				}
			},
		},
		{
			name: "truncated_payload",
			corrupt: func(t *testing.T, sfs *sim.SimFS, goodEnd, totalSize int64) {
				f, err := sfs.Open("wal-00000001.seg")
				if err != nil {
					t.Fatalf("Open: %v", err)
				}
				defer func() { _ = f.Close() }()
				if totalSize-goodEnd <= wal.BatchHeaderSize+1 {
					t.Fatalf("unexpected commit-only batch size: goodEnd=%d totalSize=%d", goodEnd, totalSize)
				}
				if err := f.Truncate(totalSize - 2); err != nil {
					t.Fatalf("Truncate truncated_payload: %v", err)
				}
				if err := f.Fdatasync(); err != nil {
					t.Fatalf("Fdatasync: %v", err)
				}
			},
		},
		{
			name: "flipped_crc",
			corrupt: func(t *testing.T, sfs *sim.SimFS, goodEnd, totalSize int64) {
				f, err := sfs.Open("wal-00000001.seg")
				if err != nil {
					t.Fatalf("Open: %v", err)
				}
				defer func() { _ = f.Close() }()
				var b [1]byte
				crcOff := goodEnd + wal.BatchHeaderSize - 1
				if _, err := f.Pread(b[:], crcOff); err != nil {
					t.Fatalf("Pread crc byte: %v", err)
				}
				b[0] ^= 0xff
				if _, err := f.Pwrite(b[:], crcOff); err != nil {
					t.Fatalf("Pwrite crc byte: %v", err)
				}
				if err := f.Fdatasync(); err != nil {
					t.Fatalf("Fdatasync: %v", err)
				}
			},
		},
	}

	for _, tc := range tailCases {
		t.Run("torn_tail_"+tc.name, func(t *testing.T) {
			gfs := newGateSegSyncFS(9504)
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
			w, err := wal.Open(gfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
			if err != nil {
				t.Fatalf("Open: %v", err)
			}

			for i := 1; i <= 2; i++ {
				if _, err := w.AppendSync(wal.Record{
					Type:    wal.RecSaveStep,
					ShardID: 1,
					Term:    1,
					Payload: []byte(fmt.Sprintf("rec-%d", i)),
				}); err != nil {
					t.Fatalf("AppendSync %d: %v", i, err)
				}
			}

			// First valid commit-only batch: commits LSN 1.
			w.RecordCommittedLSN(1, 1)
			w.WaitForCommitBatch(1, 1)
			if err := w.PersistCommittedLSN(1, 1); err != nil {
				t.Fatalf("PersistCommittedLSN(1): %v", err)
			}
			goodEnd := segFileSize(t, gfs.SimFS, "wal-00000001.seg")

			// Second commit-only batch at tail: commits LSN 2 (this one will be torn/corrupted).
			w.RecordCommittedLSN(1, 2)
			w.WaitForCommitBatch(1, 2)
			if err := w.PersistCommittedLSN(1, 2); err != nil {
				t.Fatalf("PersistCommittedLSN(2): %v", err)
			}
			if gfs.ckptRenames.Load() != 0 {
				t.Fatalf("expected 0 wal.ckpt rewrites, got %d", gfs.ckptRenames.Load())
			}
			if err := w.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			totalSize := segFileSize(t, gfs.SimFS, "wal-00000001.seg")
			if totalSize <= goodEnd+wal.BatchHeaderSize {
				t.Fatalf("expected second commit-only batch after goodEnd: goodEnd=%d totalSize=%d", goodEnd, totalSize)
			}

			tc.corrupt(t, gfs.SimFS, goodEnd, totalSize)

			w2, err := wal.Open(gfs.SimFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			if err != nil {
				t.Fatalf("reopen after %s: %v", tc.name, err)
			}
			defer func() { _ = w2.Close() }()

			if gotSize := segFileSize(t, gfs.SimFS, "wal-00000001.seg"); gotSize != goodEnd {
				t.Fatalf("truncated segment size = %d, want %d", gotSize, goodEnd)
			}
			if got := w2.PersistedCommittedLSN(1); got != 1 {
				t.Fatalf("PersistedCommittedLSN(1) = %d, want 1 (preserved earlier commit-only batch, dropped torn tail)", got)
			}
			var replayed []string
			if err := w2.ReplayShard(1, 1, func(r wal.Record) error {
				replayed = append(replayed, string(r.Payload))
				return nil
			}); err != nil {
				t.Fatalf("ReplayShard(1): %v", err)
			}
			if len(replayed) != 2 || replayed[0] != "rec-1" || replayed[1] != "rec-2" {
				t.Fatalf("ReplayShard(1) = %v, want [rec-1 rec-2]", replayed)
			}
		})
	}

	t.Run("mid_segment_record_corruption_before_valid_commit_only_batch", func(t *testing.T) {
		gfs := newGateSegSyncFS(9505)
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		w, err := wal.Open(gfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		if _, err := w.AppendSync(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: []byte("rec-1"),
		}); err != nil {
			t.Fatalf("AppendSync 1: %v", err)
		}
		rec1End := segFileSize(t, gfs.SimFS, "wal-00000001.seg")

		if _, err := w.AppendSync(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: []byte("rec-2-to-corrupt"),
		}); err != nil {
			t.Fatalf("AppendSync 2: %v", err)
		}
		rec2End := segFileSize(t, gfs.SimFS, "wal-00000001.seg")

		// Append a valid commit-only batch AFTER the second record batch.
		w.RecordCommittedLSN(1, 2)
		w.WaitForCommitBatch(1, 2)
		if err := w.PersistCommittedLSN(1, 2); err != nil {
			t.Fatalf("PersistCommittedLSN(2): %v", err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		totalSize := segFileSize(t, gfs.SimFS, "wal-00000001.seg")
		if totalSize <= rec2End {
			t.Fatalf("expected commit-only batch after rec2End: rec2End=%d totalSize=%d", rec2End, totalSize)
		}

		// Corrupt rec-2's payload while leaving the trailing commit-only batch intact.
		f, err := gfs.SimFS.Open("wal-00000001.seg")
		if err != nil {
			t.Fatalf("Open seg: %v", err)
		}
		var b [1]byte
		corruptOff := rec1End + wal.BatchHeaderSize
		if _, err := f.Pread(b[:], corruptOff); err != nil {
			_ = f.Close()
			t.Fatalf("Pread: %v", err)
		}
		b[0] ^= 0xff
		if _, err := f.Pwrite(b[:], corruptOff); err != nil {
			_ = f.Close()
			t.Fatalf("Pwrite: %v", err)
		}
		if err := f.Fdatasync(); err != nil {
			_ = f.Close()
			t.Fatalf("Fdatasync: %v", err)
		}
		_ = f.Close()

		_, err = wal.Open(gfs.SimFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if !errors.Is(err, wal.ErrCorruptSegment) {
			t.Fatalf("reopen after mid-segment corruption before valid commit-only batch = %v, want ErrCorruptSegment", err)
		}
	})

	t.Run("mid_segment_commit_only_corruption_before_valid_commit_only_batch", func(t *testing.T) {
		gfs := newGateSegSyncFS(9506)
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		w, err := wal.Open(gfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		for i := 1; i <= 2; i++ {
			if _, err := w.AppendSync(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 1,
				Term:    1,
				Payload: []byte(fmt.Sprintf("rec-%d", i)),
			}); err != nil {
				t.Fatalf("AppendSync %d: %v", i, err)
			}
		}
		recsEnd := segFileSize(t, gfs.SimFS, "wal-00000001.seg")

		// First commit-only batch (LSN 1) — will be corrupted.
		w.RecordCommittedLSN(1, 1)
		w.WaitForCommitBatch(1, 1)
		commit1End := segFileSize(t, gfs.SimFS, "wal-00000001.seg")

		// Second commit-only batch (LSN 2) — remains valid after the corrupted one.
		w.RecordCommittedLSN(1, 2)
		w.WaitForCommitBatch(1, 2)
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		totalSize := segFileSize(t, gfs.SimFS, "wal-00000001.seg")
		if totalSize <= commit1End || commit1End <= recsEnd {
			t.Fatalf("unexpected offsets: recsEnd=%d commit1End=%d totalSize=%d", recsEnd, commit1End, totalSize)
		}

		f, err := gfs.SimFS.Open("wal-00000001.seg")
		if err != nil {
			t.Fatalf("Open seg: %v", err)
		}
		var b [1]byte
		corruptOff := recsEnd + wal.BatchHeaderSize
		if _, err := f.Pread(b[:], corruptOff); err != nil {
			_ = f.Close()
			t.Fatalf("Pread: %v", err)
		}
		b[0] ^= 0xff
		if _, err := f.Pwrite(b[:], corruptOff); err != nil {
			_ = f.Close()
			t.Fatalf("Pwrite: %v", err)
		}
		if err := f.Fdatasync(); err != nil {
			_ = f.Close()
			t.Fatalf("Fdatasync: %v", err)
		}
		_ = f.Close()

		_, err = wal.Open(gfs.SimFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if !errors.Is(err, wal.ErrCorruptSegment) {
			t.Fatalf("reopen after mid-segment commit-only corruption = %v, want ErrCorruptSegment", err)
		}
	})
}

func TestCommitOnlyBatch_CrossesSegmentBytesAutoRotatesAndReclaims(t *testing.T) {
	// Measure exact on-disk size after 3 record batches so we can choose a
	// segmentBytes threshold that sits strictly between the record batches and
	// the following commit-only batch.
	measureFS := sim.NewSimFS(sim.NewRand(9507))
	measureClk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	mw, err := wal.Open(measureFS, wal.WithClock(measureClk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(64<<10))
	if err != nil {
		t.Fatalf("measure Open: %v", err)
	}
	payloads := []struct {
		sid uint32
		p   []byte
	}{
		{sid: 1, p: []byte("shard1-rec1-auto-rotate-payload")},
		{sid: 1, p: []byte("shard1-rec2-auto-rotate-payload")},
		{sid: 2, p: []byte("shard2-rec1-auto-rotate-payload")},
	}
	for _, rec := range payloads {
		if _, err := mw.AppendSync(wal.Record{
			Type:    wal.RecPartitionBatch,
			ShardID: rec.sid,
			Term:    1,
			Payload: rec.p,
		}); err != nil {
			t.Fatalf("measure AppendSync: %v", err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("measure Close: %v", err)
	}
	mf, err := measureFS.Open("wal-00000001.seg")
	if err != nil {
		t.Fatalf("measure Open seg: %v", err)
	}
	recsSize, err := mf.Size()
	_ = mf.Close()
	if err != nil {
		t.Fatalf("measure Size: %v", err)
	}

	// Choose segmentBytes just 16 bytes above recsSize so the record batches
	// stay unsealed and the single commit-only batch crosses segmentBytes.
	segLimit := recsSize + 16

	gfs := newGateSegSyncFS(9508)
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	w, err := wal.Open(gfs, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(segLimit))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	for _, rec := range payloads {
		if _, err := w.AppendSync(wal.Record{
			Type:    wal.RecPartitionBatch,
			ShardID: rec.sid,
			Term:    1,
			Payload: rec.p,
		}); err != nil {
			t.Fatalf("AppendSync: %v", err)
		}
	}
	if st := w.Stats(); st.SealedSegments != 0 || st.ActiveSegments != 1 {
		t.Fatalf("before commit-only batch: expected 0 sealed / 1 active, got %d / %d", st.SealedSegments, st.ActiveSegments)
	}

	// Commit-only batch crosses segLimit and must automatically trigger
	// sealAndRotateOffLockLocked() with zero wal.ckpt rewrites.
	w.RecordCommittedLSN(1, 2)
	w.RecordCommittedLSN(2, 1)
	w.WaitForCommitBatch(1, 2)
	if err := w.PersistCommittedLSN(1, 2); err != nil {
		t.Fatalf("PersistCommittedLSN(1): %v", err)
	}
	if err := w.PersistCommittedLSN(2, 1); err != nil {
		t.Fatalf("PersistCommittedLSN(2): %v", err)
	}
	if got := gfs.ckptRenames.Load(); got != 0 {
		t.Fatalf("expected 0 wal.ckpt rewrites, got %d", got)
	}

	if st := w.Stats(); st.SealedSegments != 1 || st.ActiveSegments != 1 {
		t.Fatalf("after commit-only batch crossing segmentBytes: expected 1 sealed / 1 active, got %d / %d", st.SealedSegments, st.ActiveSegments)
	}

	// Verify sealed segment size is bounded right around segLimit + single
	// commit-only batch + sealed footer/trailer.
	seg1, err := gfs.SimFS.Open("wal-00000001.seg")
	if err != nil {
		t.Fatalf("Open wal-00000001.seg: %v", err)
	}
	sealedSize, err := seg1.Size()
	_ = seg1.Close()
	if err != nil {
		t.Fatalf("Size wal-00000001.seg: %v", err)
	}
	if sealedSize < segLimit || sealedSize > segLimit+512 {
		t.Fatalf("sealed segment size = %d out of expected bounded range [%d, %d]", sealedSize, segLimit, segLimit+512)
	}

	// Append post-rotation records into the new active segment, then reopen.
	if _, err := w.AppendSync(wal.Record{
		Type:    wal.RecPartitionBatch,
		ShardID: 1,
		Term:    1,
		Payload: []byte("shard1-rec3-seg2"),
	}); err != nil {
		t.Fatalf("AppendSync s1 post-rotate: %v", err)
	}
	if _, err := w.AppendSync(wal.Record{
		Type:    wal.RecPartitionBatch,
		ShardID: 2,
		Term:    1,
		Payload: []byte("shard2-rec2-seg2"),
	}); err != nil {
		t.Fatalf("AppendSync s2 post-rotate: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	w2, err := wal.Open(gfs.SimFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(segLimit))
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = w2.Close() }()

	if st := w2.Stats(); st.SealedSegments != 1 || st.ActiveSegments != 1 {
		t.Fatalf("reopened stats: expected 1 sealed / 1 active, got %d / %d", st.SealedSegments, st.ActiveSegments)
	}
	if got := w2.PersistedCommittedLSN(1); got != 2 {
		t.Fatalf("reopened PersistedCommittedLSN(1) = %d, want 2", got)
	}
	if got := w2.PersistedCommittedLSN(2); got != 1 {
		t.Fatalf("reopened PersistedCommittedLSN(2) = %d, want 1", got)
	}

	var s1Replayed, s2Replayed []string
	if err := w2.ReplayShard(1, 1, func(r wal.Record) error {
		s1Replayed = append(s1Replayed, string(r.Payload))
		return nil
	}); err != nil {
		t.Fatalf("ReplayShard(1): %v", err)
	}
	if err := w2.ReplayShard(2, 1, func(r wal.Record) error {
		s2Replayed = append(s2Replayed, string(r.Payload))
		return nil
	}); err != nil {
		t.Fatalf("ReplayShard(2): %v", err)
	}
	if len(s1Replayed) != 3 || s1Replayed[2] != "shard1-rec3-seg2" {
		t.Fatalf("ReplayShard(1) = %v, want 3 records ending with shard1-rec3-seg2", s1Replayed)
	}
	if len(s2Replayed) != 2 || s2Replayed[1] != "shard2-rec2-seg2" {
		t.Fatalf("ReplayShard(2) = %v, want 2 records ending with shard2-rec2-seg2", s2Replayed)
	}

	// Reclaim the auto-rotated sealed segment and verify commit watermarks
	// survive into wal.ckpt across reopen.
	if err := w2.SetCheckpoint(1, 3); err != nil {
		t.Fatalf("SetCheckpoint(1): %v", err)
	}
	if err := w2.SetCheckpoint(2, 2); err != nil {
		t.Fatalf("SetCheckpoint(2): %v", err)
	}
	reclaimed, err := w2.Reclaim(func(sid uint32) uint64 { return w2.Checkpoint(sid) }, 0)
	if err != nil {
		t.Fatalf("Reclaim: %v", err)
	}
	if reclaimed != 1 {
		t.Fatalf("Reclaim = %d, want 1", reclaimed)
	}
	if err := w2.Close(); err != nil {
		t.Fatalf("Close after reclaim: %v", err)
	}

	w3, err := wal.Open(gfs.SimFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(segLimit))
	if err != nil {
		t.Fatalf("reopen after reclaim: %v", err)
	}
	defer func() { _ = w3.Close() }()
	if st := w3.Stats(); st.SealedSegments != 0 {
		t.Fatalf("expected 0 sealed segments after reclaim + reopen, got %d", st.SealedSegments)
	}
	if got := w3.PersistedCommittedLSN(1); got != 2 {
		t.Fatalf("post-reclaim PersistedCommittedLSN(1) = %d, want 2", got)
	}
	if got := w3.PersistedCommittedLSN(2); got != 1 {
		t.Fatalf("post-reclaim PersistedCommittedLSN(2) = %d, want 1", got)
	}
}

type commitPiggybackResult struct {
	elapsed      time.Duration
	totalOps     int
	opsPerSec    float64
	ckptRewrites int64
	ckptFsyncs   int64
	segFsyncs    int64
	syncDirs     int64
	walBatches   int64
	piggybacked  int64
	p50Persist   time.Duration
	p99Persist   time.Duration
}

func runRealOSCommitWorkload(t testing.TB, shards, partsPerShard, opsPerPart int, walDelay time.Duration, forceSync bool, usePiggyback bool) commitPiggybackResult {
	t.Helper()
	dir, err := os.MkdirTemp("", "wal-commit-piggyback-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()

	osFS, err := sys.NewOSFileStore(dir)
	if err != nil {
		t.Fatalf("NewOSFileStore: %v", err)
	}
	cfs := &countingOSFileStore{FileStore: osFS}
	w, err := wal.Open(cfs,
		wal.WithClock(sys.NewRealClock()),
		wal.WithPerShardLSN(true),
		wal.WithWALDelay(walDelay),
	)
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	// Realistic 1.2 KiB payload (Rule #4: never 10-40 B stubs).
	payload := make([]byte, 1228)
	for i := range payload {
		payload[i] = byte((i*31 + 7) & 0xff)
	}

	totalWorkers := shards * partsPerShard
	totalOps := totalWorkers * opsPerPart
	latencies := make([]time.Duration, totalOps)

	var (
		piggybacked atomic.Int64
		persisted   atomic.Int64
		firstErr    atomic.Value
		wg          sync.WaitGroup
	)
	recordErr := func(err error) {
		if err != nil {
			firstErr.CompareAndSwap(nil, err)
		}
	}

	start := time.Now()
	for s := 0; s < shards; s++ {
		shardID := uint32(s + 1)
		for p := 0; p < partsPerShard; p++ {
			workerIdx := s*partsPerShard + p
			wg.Add(1)
			go func(sid uint32, wIdx int) {
				defer wg.Done()
				base := wIdx * opsPerPart
				for i := 0; i < opsPerPart; i++ {
					var (
						lsn uint64
						err error
					)
					if forceSync {
						sa, sErr := w.AppendBatchStaged([]wal.Record{{
							Type:    wal.RecPartitionBatch,
							ShardID: sid,
							Term:    1,
							Payload: payload,
						}}, true)
						if sErr != nil {
							recordErr(sErr)
							return
						}
						if err = w.WaitDurable(sa); err != nil {
							recordErr(err)
							return
						}
						lsn = sa.LSN
					} else {
						lsn, err = w.AppendBatch([]wal.Record{{
							Type:    wal.RecPartitionBatch,
							ShardID: sid,
							Term:    1,
							Payload: payload,
						}})
						if err != nil {
							recordErr(err)
							return
						}
					}
					// Match shard.Runtime.PersistCommit: target = min(lsn, DurableLSN).
					target := min(lsn, w.ShardDurableLSN(sid))
					if target == 0 {
						continue
					}
					persisted.Add(1)
					t0 := time.Now()
					w.RecordCommittedLSN(sid, target)
					if usePiggyback {
						w.WaitForCommitBatch(sid, target)
					}
					if w.PersistedCommittedLSN(sid) >= target {
						piggybacked.Add(1)
					}
					if err := w.PersistCommittedLSN(sid, target); err != nil {
						recordErr(err)
						return
					}
					latencies[base+i] = time.Since(t0)
				}
			}(shardID, workerIdx)
		}
	}
	wg.Wait()
	elapsed := time.Since(start)
	if v := firstErr.Load(); v != nil {
		t.Fatalf("workload error: %v", v)
	}

	slices.Sort(latencies)
	p50 := latencies[len(latencies)/2]
	p99 := latencies[(len(latencies)*99)/100]
	st := w.Stats()

	return commitPiggybackResult{
		elapsed:      elapsed,
		totalOps:     int(persisted.Load()),
		opsPerSec:    float64(totalOps) / elapsed.Seconds(),
		ckptRewrites: cfs.ckptRenames.Load(),
		ckptFsyncs:   cfs.ckptFsyncs.Load(),
		segFsyncs:    cfs.segFsyncs.Load(),
		syncDirs:     cfs.syncDirCalls.Load(),
		walBatches:   st.BatchesWritten,
		piggybacked:  piggybacked.Load(),
		p50Persist:   p50,
		p99Persist:   p99,
	}
}

func TestCommitPiggyback_RealOSFsyncProfile(t *testing.T) {
	if testing.Short() {
		t.Skip("real OS fsync profile skipped in -short mode")
	}
	configs := []struct {
		name          string
		shards        int
		partsPerShard int
		opsPerPart    int
		walDelay      time.Duration
		forceSync     bool
	}{
		{name: "3shards_48parts_delay1ms_buf", shards: 3, partsPerShard: 16, opsPerPart: 40, walDelay: time.Millisecond, forceSync: false},
		{name: "3shards_48parts_delay1ms_sync", shards: 3, partsPerShard: 16, opsPerPart: 40, walDelay: time.Millisecond, forceSync: true},
		{name: "3shards_48parts_delay0", shards: 3, partsPerShard: 16, opsPerPart: 40, walDelay: 0, forceSync: false},
		{name: "1shard_1part_sync", shards: 1, partsPerShard: 1, opsPerPart: 30, walDelay: time.Millisecond, forceSync: true},
	}

	for _, cfg := range configs {
		t.Run(cfg.name, func(t *testing.T) {
			noPiggy := runRealOSCommitWorkload(t, cfg.shards, cfg.partsPerShard, cfg.opsPerPart, cfg.walDelay, cfg.forceSync, false)
			withPiggy := runRealOSCommitWorkload(t, cfg.shards, cfg.partsPerShard, cfg.opsPerPart, cfg.walDelay, cfg.forceSync, true)
			t.Logf("%-30s NO_PIGGY:   elapsed=%v ops/s=%.0f ckptRewrites=%d segFsyncs=%d syncDirs=%d walBatches=%d piggy=%d/%d p50=%v p99=%v",
				cfg.name, noPiggy.elapsed.Round(time.Millisecond), noPiggy.opsPerSec,
				noPiggy.ckptRewrites, noPiggy.segFsyncs, noPiggy.syncDirs, noPiggy.walBatches,
				noPiggy.piggybacked, noPiggy.totalOps, noPiggy.p50Persist, noPiggy.p99Persist)
			t.Logf("%-30s WITH_PIGGY: elapsed=%v ops/s=%.0f ckptRewrites=%d segFsyncs=%d syncDirs=%d walBatches=%d piggy=%d/%d p50=%v p99=%v",
				cfg.name, withPiggy.elapsed.Round(time.Millisecond), withPiggy.opsPerSec,
				withPiggy.ckptRewrites, withPiggy.segFsyncs, withPiggy.syncDirs, withPiggy.walBatches,
				withPiggy.piggybacked, withPiggy.totalOps, withPiggy.p50Persist, withPiggy.p99Persist)

			if cfg.name == "1shard_1part_sync" && withPiggy.ckptRewrites != 0 {
				t.Fatalf("expected 0 wal.ckpt rewrites in 1shard_1part_sync, got %d", withPiggy.ckptRewrites)
			}
			if cfg.name == "3shards_48parts_delay1ms_buf" && withPiggy.ckptRewrites*5 > noPiggy.ckptRewrites {
				t.Fatalf("expected >=80%% reduction in wal.ckpt rewrites for 3/48 delay1ms_buf: noPiggy=%d withPiggy=%d",
					noPiggy.ckptRewrites, withPiggy.ckptRewrites)
			}
		})
	}
}
