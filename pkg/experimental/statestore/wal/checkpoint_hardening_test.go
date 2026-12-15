package wal_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

type ckptFaultFS struct {
	*sim.SimFS

	mu               sync.Mutex
	failOpen         string
	failPwrite       string
	failTruncate     string
	failFdatasync    string
	failClose        string
	failRename       bool
	failSyncDir      bool
	errInjected      error
	blockFdatasync   string
	inFdatasync      chan struct{}
	releaseFdatasync chan struct{}
	blockedOnce      bool
	onAfterFdatasync func(name string)
}

func newCkptFaultFS(seed uint64) *ckptFaultFS {
	return &ckptFaultFS{
		SimFS:       sim.NewSimFS(sim.NewRand(seed)),
		errInjected: errors.New("injected disk I/O error"),
	}
}

func (f *ckptFaultFS) matchName(pattern, name string) bool {
	if pattern == "" {
		return false
	}
	if strings.HasSuffix(pattern, "*") {
		return strings.HasPrefix(name, strings.TrimSuffix(pattern, "*"))
	}
	return name == pattern
}

func (f *ckptFaultFS) Open(name string) (sys.File, error) {
	f.mu.Lock()
	shouldFail := f.matchName(f.failOpen, name)
	err := f.errInjected
	f.mu.Unlock()
	if shouldFail {
		return nil, err
	}
	inner, err := f.SimFS.Open(name)
	if err != nil {
		return nil, err
	}
	return &ckptFaultFile{File: inner, fs: f, name: name}, nil
}

func (f *ckptFaultFS) Rename(oldName, newName string) error {
	f.mu.Lock()
	shouldFail := f.failRename
	err := f.errInjected
	f.mu.Unlock()
	if shouldFail {
		return err
	}
	return f.SimFS.Rename(oldName, newName)
}

func (f *ckptFaultFS) SyncDir() error {
	f.mu.Lock()
	shouldFail := f.failSyncDir
	err := f.errInjected
	f.mu.Unlock()
	if shouldFail {
		return err
	}
	return f.SimFS.SyncDir()
}

func (f *ckptFaultFS) Lock(name string) (io.Closer, error) {
	return f.SimFS.Lock(name)
}

type ckptFaultFile struct {
	sys.File
	fs   *ckptFaultFS
	name string
}

func (cf *ckptFaultFile) Pwrite(p []byte, off int64) (int, error) {
	cf.fs.mu.Lock()
	shouldFail := cf.fs.matchName(cf.fs.failPwrite, cf.name)
	err := cf.fs.errInjected
	cf.fs.mu.Unlock()
	if shouldFail {
		return 0, err
	}
	return cf.File.Pwrite(p, off)
}

func (cf *ckptFaultFile) Truncate(size int64) error {
	cf.fs.mu.Lock()
	shouldFail := cf.fs.matchName(cf.fs.failTruncate, cf.name)
	err := cf.fs.errInjected
	cf.fs.mu.Unlock()
	if shouldFail {
		return err
	}
	return cf.File.Truncate(size)
}

func (cf *ckptFaultFile) Fdatasync() error {
	cf.fs.mu.Lock()
	shouldFail := cf.fs.matchName(cf.fs.failFdatasync, cf.name)
	err := cf.fs.errInjected
	shouldBlock := !cf.fs.blockedOnce && cf.fs.matchName(cf.fs.blockFdatasync, cf.name)
	inCh := cf.fs.inFdatasync
	relCh := cf.fs.releaseFdatasync
	if shouldBlock {
		cf.fs.blockedOnce = true
	}
	cf.fs.mu.Unlock()

	if shouldBlock {
		close(inCh)
		<-relCh
	}
	if shouldFail {
		return err
	}
	if err := cf.File.Fdatasync(); err != nil {
		return err
	}
	cf.fs.mu.Lock()
	cb := cf.fs.onAfterFdatasync
	cf.fs.mu.Unlock()
	if cb != nil {
		cb(cf.name)
	}
	return nil
}

func (cf *ckptFaultFile) Close() error {
	cf.fs.mu.Lock()
	shouldFail := cf.fs.matchName(cf.fs.failClose, cf.name)
	err := cf.fs.errInjected
	cf.fs.mu.Unlock()
	if shouldFail {
		_ = cf.File.Close()
		return err
	}
	return cf.File.Close()
}

func TestNodeWALCoordinator_ReclaimConcurrentResetNeverWritesStaleCheckpoint(t *testing.T) {
	t.Run("WriteCheckpointsGuarded_RejectsStaleResetGen", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(8101))
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = w.Close() }()

		for i := 1; i <= 50; i++ {
			if _, err := w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 1,
				Term:    1,
				Payload: []byte(fmt.Sprintf("pre-%d", i)),
			}); err != nil {
				t.Fatalf("append pre %d: %v", i, err)
			}
		}
		if err := w.SetCheckpoint(1, 45); err != nil {
			t.Fatalf("SetCheckpoint(45): %v", err)
		}

		// Snapshot WAL reset generations before reset.
		staleGens := w.ShardResetGens()
		if staleGens != nil {
			t.Fatalf("expected nil ShardResetGens before any reset, got %v", staleGens)
		}

		// Reset shard 1 to LSN 10 (lowers checkpoint to 11), then advance post-reset
		// DurableLSN past the old pre-reset checkpoint (to 60).
		if err := w.AppendShardReset(1, 2, 10, 0xCAFE); err != nil {
			t.Fatalf("AppendShardReset: %v", err)
		}
		if got := w.Checkpoint(1); got != 11 {
			t.Fatalf("Checkpoint(1) after reset = %d, want 11", got)
		}
		if got := w.ShardResetGen(1); got != 1 {
			t.Fatalf("ShardResetGen(1) after reset = %d, want 1", got)
		}
		for i := 11; i <= 60; i++ {
			if _, err := w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 1,
				Term:    2,
				Payload: []byte(fmt.Sprintf("post-%d", i)),
			}); err != nil {
				t.Fatalf("append post %d: %v", i, err)
			}
		}

		// Stale pre-reset checkpoint write with pre-reset generation must be ignored.
		if err := w.WriteCheckpointsGuarded(map[uint32]uint64{1: 51}, staleGens, nil); err != nil {
			t.Fatalf("WriteCheckpointsGuarded stale: %v", err)
		}
		if got := w.Checkpoint(1); got != 11 {
			t.Fatalf("stale WriteCheckpointsGuarded overwrote post-reset Checkpoint(1): got %d, want 11", got)
		}

		// A fresh generation snapshot allows advancing the post-reset checkpoint.
		freshGens := w.ShardResetGens()
		if err := w.WriteCheckpointsGuarded(map[uint32]uint64{1: 25}, freshGens, nil); err != nil {
			t.Fatalf("WriteCheckpointsGuarded fresh: %v", err)
		}
		if got := w.Checkpoint(1); got != 25 {
			t.Fatalf("fresh WriteCheckpointsGuarded Checkpoint(1) = %d, want 25", got)
		}
	})

	t.Run("CoordinatorReclaim_PausedBeforeCkptLockAndReset", func(t *testing.T) {
		fs := newCkptFaultFS(8102)
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		coord := wal.NewNodeWALCoordinator(w, clk)
		defer func() { _ = coord.Close() }()

		for i := 1; i <= 50; i++ {
			if _, err := w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 1,
				Term:    1,
				Payload: []byte(fmt.Sprintf("s1-pre-%d", i)),
			}); err != nil {
				t.Fatalf("append s1 pre %d: %v", i, err)
			}
		}
		for i := 1; i <= 5; i++ {
			if _, err := w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 2,
				Term:    1,
				Payload: []byte(fmt.Sprintf("s2-%d", i)),
			}); err != nil {
				t.Fatalf("append s2 %d: %v", i, err)
			}
		}

		coord.RegisterShard(1)
		coord.UpdateCheckpoint(1, 51)
		if err := w.SetCheckpoint(1, 20); err != nil {
			t.Fatalf("SetCheckpoint(1, 20): %v", err)
		}

		// lock w.ckptMu with a blocked SetCheckpoint(2, 5) so coord.Reclaim snapshots
		// shard 1's pre-reset checkpoint (51), releases c.mu.RLock(), and blocks on w.ckptMu.
		inCkpt := make(chan struct{})
		releaseCkpt := make(chan struct{})
		fs.mu.Lock()
		fs.blockFdatasync = "wal.ckpt.tmp"
		fs.inFdatasync = inCkpt
		fs.releaseFdatasync = releaseCkpt
		fs.mu.Unlock()

		holderDone := make(chan error, 1)
		go func() {
			holderDone <- w.SetCheckpoint(2, 5)
		}()
		<-inCkpt

		reclaimDone := make(chan error, 1)
		go func() {
			_, rErr := coord.Reclaim(0)
			reclaimDone <- rErr
		}()

		// Give Reclaim a moment to snapshot shard 1 = 51 and block on w.ckptMu,
		// then reset shard 1's coordinator checkpoint before releasing w.ckptMu.
		time.Sleep(15 * time.Millisecond)
		coord.ResetShardCheckpoint(1, 11)
		close(releaseCkpt)

		if err := <-holderDone; err != nil {
			t.Fatalf("SetCheckpoint holder: %v", err)
		}
		if err := <-reclaimDone; err != nil {
			t.Fatalf("Reclaim: %v", err)
		}

		// Reclaim must NOT have written the stale pre-reset checkpoint 51.
		if got := w.Checkpoint(1); got != 20 {
			t.Fatalf("Checkpoint(1) after ResetShardCheckpoint race = %d, want unchanged 20", got)
		}
	})

	t.Run("ConcurrentHammer_ReclaimVsResetAndAdvance", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(8103))
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(4096))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		coord := wal.NewNodeWALCoordinator(w, clk)
		defer func() { _ = coord.Close() }()

		coord.RegisterShard(1)
		coord.RegisterShard(2)
		for i := 1; i <= 30; i++ {
			if _, err := w.Append(wal.Record{Type: wal.RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("init")}); err != nil {
				t.Fatalf("init s1: %v", err)
			}
			if _, err := w.Append(wal.Record{Type: wal.RecSaveStep, ShardID: 2, Term: 1, Payload: []byte("init")}); err != nil {
				t.Fatalf("init s2: %v", err)
			}
		}
		coord.UpdateCheckpoint(2, 31)

		var stop atomic.Bool
		var wg sync.WaitGroup
		for range 3 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for !stop.Load() {
					_, _ = coord.Reclaim(0)
				}
			}()
		}

		// Repeatedly raise shard 1's checkpoint to 31, then reset shard 1 down to
		// baseline 5 (ckpt 6) and advance post-reset DurableLSN to 35 WITHOUT
		// advancing shard 1's coordinator checkpoint above 6.
		for round := range 25 {
			term := uint64(round + 2)
			coord.UpdateCheckpoint(1, 31)
			time.Sleep(time.Millisecond)

			coord.ResetShardCheckpoint(1, 6)
			if err := w.AppendShardReset(1, term, 5, uint64(0x1000+round)); err != nil {
				t.Fatalf("round %d AppendShardReset: %v", round, err)
			}
			for lsn := uint64(6); lsn <= 35; lsn++ {
				if _, err := w.Append(wal.Record{
					Type:    wal.RecSaveStep,
					ShardID: 1,
					Term:    term,
					LSN:     lsn,
					Payload: []byte("post-reset"),
				}); err != nil {
					t.Fatalf("round %d append %d: %v", round, lsn, err)
				}
			}
			// Give concurrent Reclaim passes time to settle and verify none wrote a
			// stale pre-reset checkpoint (> 6) onto wal.ckpt.
			if got := w.Checkpoint(1); got > 6 {
				stop.Store(true)
				wg.Wait()
				t.Fatalf("round %d: stale pre-reset checkpoint leaked to wal.ckpt: got %d, want <= 6", round, got)
			}
		}

		stop.Store(true)
		wg.Wait()
		if got := w.Checkpoint(1); got > 6 {
			t.Fatalf("final Checkpoint(1) = %d, want <= 6", got)
		}
	})
}

func TestAppendShardReset_FailureBeforeDurabilityLeavesPriorCheckpointIntact(t *testing.T) {
	cases := []struct {
		name string
		arm  func(fs *ckptFaultFS)
	}{
		{
			name: "fdatasync_failure",
			arm:  func(fs *ckptFaultFS) { fs.failFdatasync = "wal-*" },
		},
		{
			name: "pwrite_failure",
			arm:  func(fs *ckptFaultFS) { fs.failPwrite = "wal-*" },
		},
	}

	for idx, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs := newCkptFaultFS(uint64(8200 + idx))
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
			w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
			if err != nil {
				t.Fatalf("Open: %v", err)
			}

			for i := 1; i <= 20; i++ {
				if _, err := w.Append(wal.Record{
					Type:    wal.RecSaveStep,
					ShardID: 1,
					Term:    1,
					Payload: []byte(fmt.Sprintf("rec-%d", i)),
				}); err != nil {
					t.Fatalf("Append %d: %v", i, err)
				}
			}
			if err := w.SetCheckpoint(1, 20); err != nil {
				t.Fatalf("SetCheckpoint(20): %v", err)
			}
			if got := w.Checkpoint(1); got != 20 {
				t.Fatalf("Checkpoint(1) before reset = %d, want 20", got)
			}

			fs.mu.Lock()
			tc.arm(fs)
			fs.mu.Unlock()

			beforeSyncDir := fs.Stats().SyncDirCount
			err = w.AppendShardReset(1, 2, 5, 0xBEEF)
			if !errors.Is(err, wal.ErrWALHalted) {
				t.Fatalf("AppendShardReset error = %v, want ErrWALHalted", err)
			}
			if got := w.Checkpoint(1); got != 20 {
				t.Fatalf("in-memory Checkpoint(1) after failed reset = %d, want 20", got)
			}
			if got := fs.Stats().SyncDirCount; got != beforeSyncDir {
				t.Fatalf("SyncDirCount changed from %d to %d despite failed AppendShardReset (wal.ckpt must not be rewritten before RecShardReset is durable)", beforeSyncDir, got)
			}
			_ = w.Close()

			// Simulate power loss dropping any unsynced page-cache writes from the
			// failed segment Fdatasync, then reopen and verify prior wal.ckpt=20 is intact.
			fs.SimFS.Crash(sim.PowerLossDropAll)

			w2, err := wal.Open(fs.SimFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			if err != nil {
				t.Fatalf("reopen after failed reset: %v", err)
			}
			defer func() { _ = w2.Close() }()

			if got := w2.Checkpoint(1); got != 20 {
				t.Fatalf("reopened Checkpoint(1) = %d, want intact 20", got)
			}
			if got := w2.ShardDurableLSN(1); got != 20 {
				t.Fatalf("reopened ShardDurableLSN(1) = %d, want 20", got)
			}
		})
	}
}

func TestPersistCheckpoints_HaltsWALOnEveryIOError(t *testing.T) {
	cases := []struct {
		name string
		arm  func(fs *ckptFaultFS)
	}{
		{name: "open_tmp", arm: func(fs *ckptFaultFS) { fs.failOpen = "wal.ckpt.tmp" }},
		{name: "pwrite_tmp", arm: func(fs *ckptFaultFS) { fs.failPwrite = "wal.ckpt.tmp" }},
		{name: "truncate_tmp", arm: func(fs *ckptFaultFS) { fs.failTruncate = "wal.ckpt.tmp" }},
		{name: "fdatasync_tmp", arm: func(fs *ckptFaultFS) { fs.failFdatasync = "wal.ckpt.tmp" }},
		{name: "close_tmp", arm: func(fs *ckptFaultFS) { fs.failClose = "wal.ckpt.tmp" }},
		{name: "rename", arm: func(fs *ckptFaultFS) { fs.failRename = true }},
		{name: "syncdir", arm: func(fs *ckptFaultFS) { fs.failSyncDir = true }},
	}

	for idx, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs := newCkptFaultFS(uint64(8300 + idx))
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
			w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer func() { _ = w.Close() }()

			for i := 1; i <= 5; i++ {
				if _, err := w.Append(wal.Record{
					Type:    wal.RecSaveStep,
					ShardID: 1,
					Term:    1,
					Payload: []byte(fmt.Sprintf("p%d", i)),
				}); err != nil {
					t.Fatalf("Append %d: %v", i, err)
				}
			}
			if err := w.SetCheckpoint(1, 2); err != nil {
				t.Fatalf("initial SetCheckpoint(2): %v", err)
			}

			fs.mu.Lock()
			tc.arm(fs)
			fs.mu.Unlock()

			err = w.SetCheckpoint(1, 5)
			if !errors.Is(err, wal.ErrWALHalted) {
				t.Fatalf("SetCheckpoint on %s error = %v, want ErrWALHalted", tc.name, err)
			}
			if got := w.Checkpoint(1); got != 2 {
				t.Fatalf("in-memory Checkpoint(1) = %d, want rolled-back 2", got)
			}

			// Clear fault injection and confirm halt is latched permanently.
			fs.mu.Lock()
			fs.failOpen = ""
			fs.failPwrite = ""
			fs.failTruncate = ""
			fs.failFdatasync = ""
			fs.failClose = ""
			fs.failRename = false
			fs.failSyncDir = false
			fs.mu.Unlock()

			if _, err := w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 1,
				Term:    1,
				Payload: []byte("after-halt"),
			}); !errors.Is(err, wal.ErrWALHalted) {
				t.Fatalf("subsequent Append after %s error = %v, want ErrWALHalted", tc.name, err)
			}
			if err := w.SetCheckpoint(1, 5); !errors.Is(err, wal.ErrWALHalted) {
				t.Fatalf("subsequent SetCheckpoint after %s error = %v, want ErrWALHalted", tc.name, err)
			}
		})
	}
}

func readWALCkptBytes(t *testing.T, fs sys.FileStore) []byte {
	t.Helper()
	f, err := fs.Open("wal.ckpt")
	if err != nil {
		t.Fatalf("open wal.ckpt: %v", err)
	}
	defer func() { _ = f.Close() }()
	sz, err := f.Size()
	if err != nil {
		t.Fatalf("stat wal.ckpt: %v", err)
	}
	buf := make([]byte, sz)
	n, err := f.Pread(buf, 0)
	if err != nil || int64(n) != sz {
		t.Fatalf("read wal.ckpt: n=%d sz=%d err=%v", n, sz, err)
	}
	return buf
}

func TestLoadCheckpoint_PersistsClampedStaleCheckpointOnOpen(t *testing.T) {
	for _, tc := range []struct {
		name           string
		resetBaseLSN   uint64
		wantClampedCkp uint64
	}{
		{name: "non_zero_reset_base", resetBaseLSN: 10, wantClampedCkp: 11},
		{name: "zero_reset_base", resetBaseLSN: 0, wantClampedCkp: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := newCkptFaultFS(8400 + tc.resetBaseLSN)
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
			w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
			if err != nil {
				t.Fatalf("Open: %v", err)
			}

			for i := 1; i <= 50; i++ {
				if _, err := w.Append(wal.Record{
					Type:    wal.RecSaveStep,
					ShardID: 1,
					Term:    1,
					Payload: []byte(fmt.Sprintf("pre-%d", i)),
				}); err != nil {
					t.Fatalf("Append %d: %v", i, err)
				}
			}
			if err := w.SetCheckpoint(1, 50); err != nil {
				t.Fatalf("SetCheckpoint(50): %v", err)
			}
			staleCkptBytes := readWALCkptBytes(t, fs.SimFS)

			// Simulate a crash right after RecShardReset becomes durable on
			// disk but before persistCheckpointsLocked rewrites wal.ckpt.
			fs.mu.Lock()
			fs.failOpen = "wal.ckpt.tmp"
			fs.mu.Unlock()

			err = w.AppendShardReset(1, 2, tc.resetBaseLSN, 0xCAFE)
			if !errors.Is(err, wal.ErrWALHalted) {
				t.Fatalf("AppendShardReset err = %v, want ErrWALHalted", err)
			}
			_ = w.Close()

			// confirm wal.ckpt on disk still contains the stale pre-reset value (50).
			if got := readWALCkptBytes(t, fs.SimFS); !bytes.Equal(got, staleCkptBytes) {
				t.Fatalf("expected stale wal.ckpt bytes to remain untouched after injected crash")
			}

			// First Open after crash must clamp the stale checkpoint AND rewrite
			// wal.ckpt on disk before returning.
			fs.mu.Lock()
			fs.failOpen = ""
			fs.mu.Unlock()

			w2, err := wal.Open(fs.SimFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			if err != nil {
				t.Fatalf("first reopen: %v", err)
			}
			if got := w2.Checkpoint(1); got != tc.wantClampedCkp {
				t.Fatalf("Checkpoint(1) after first Open = %d, want %d", got, tc.wantClampedCkp)
			}
			if got := w2.ShardDurableLSN(1); got != tc.resetBaseLSN {
				t.Fatalf("ShardDurableLSN(1) after first Open = %d, want %d", got, tc.resetBaseLSN)
			}
			rewrittenCkptBytes := readWALCkptBytes(t, fs.SimFS)
			if bytes.Equal(rewrittenCkptBytes, staleCkptBytes) {
				t.Fatalf("wal.ckpt on disk was NOT rewritten after loadCheckpoint clamped stale entry")
			}

			// Append post-reset records, seal the segment containing RecShardReset,
			// append one more record into the new segment, and reclaim the old
			// segment WITHOUT calling SetCheckpoint so wal.ckpt relies on what
			// loadCheckpoint persisted.
			for lsn := tc.resetBaseLSN + 1; lsn <= tc.resetBaseLSN+4; lsn++ {
				if _, err := w2.Append(wal.Record{
					Type:    wal.RecSaveStep,
					ShardID: 1,
					Term:    2,
					LSN:     lsn,
					Payload: []byte(fmt.Sprintf("post-%d", lsn)),
				}); err != nil {
					t.Fatalf("post-reset Append %d: %v", lsn, err)
				}
			}
			if err := w2.SealActiveSegment(); err != nil {
				t.Fatalf("SealActiveSegment: %v", err)
			}
			finalLSN := tc.resetBaseLSN + 5
			if _, err := w2.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 1,
				Term:    2,
				LSN:     finalLSN,
				Payload: []byte("new-seg"),
			}); err != nil {
				t.Fatalf("Append in new segment: %v", err)
			}
			reclaimed, err := w2.Reclaim(func(uint32) uint64 { return finalLSN }, 0)
			if err != nil {
				t.Fatalf("Reclaim: %v", err)
			}
			if reclaimed == 0 {
				t.Fatalf("expected segment containing RecShardReset to be reclaimed")
			}
			if err := w2.Close(); err != nil {
				t.Fatalf("close w2: %v", err)
			}

			// Second Open after reclaiming the RecShardReset segment must NOT
			// resurrect the stale checkpoint (50) or jump DurableLSN to 49.
			w3, err := wal.Open(fs.SimFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			if err != nil {
				t.Fatalf("second reopen: %v", err)
			}
			defer func() { _ = w3.Close() }()

			if got := w3.ShardDurableLSN(1); got != finalLSN {
				t.Fatalf("ShardDurableLSN(1) after second Open = %d, want %d (stale checkpoint resurrected!)", got, finalLSN)
			}
			if got := w3.Checkpoint(1); got != tc.wantClampedCkp {
				t.Fatalf("Checkpoint(1) after second Open = %d, want %d", got, tc.wantClampedCkp)
			}
		})
	}
}

func TestShardResetAnchor_LiveAndAfterCrashRecovery(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(8501))
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	if _, ok := w.ShardResetAnchor(1); ok {
		t.Fatalf("expected no ShardResetAnchor before any reset")
	}

	for i := 1; i <= 5; i++ {
		if _, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: []byte(fmt.Sprintf("r-%d", i)),
		}); err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
	}

	const (
		anchorTerm1 uint64 = 3
		anchorLSN1  uint64 = 10
		anchorHash1 uint64 = 0x1122334455667788
	)
	if err := w.AppendShardReset(1, anchorTerm1, anchorLSN1, anchorHash1); err != nil {
		t.Fatalf("AppendShardReset 1: %v", err)
	}

	checkAnchor := func(label string, target *wal.WAL, wantTerm, wantLSN, wantHash uint64) {
		t.Helper()
		rec, ok := target.ShardResetAnchor(1)
		if !ok {
			t.Fatalf("%s: ShardResetAnchor(1) ok=false, want true", label)
		}
		if rec.Type != wal.RecShardReset || rec.ShardID != 1 || rec.Term != wantTerm || rec.LSN != wantLSN || rec.PrefixHash != wantHash {
			t.Fatalf("%s: ShardResetAnchor(1) = %+v, want {Type:RecShardReset ShardID:1 Term:%d LSN:%d PrefixHash:0x%x}",
				label, rec, wantTerm, wantLSN, wantHash)
		}
		if _, ok := target.ShardResetAnchor(2); ok {
			t.Fatalf("%s: unexpected ShardResetAnchor for unrelated shard 2", label)
		}
	}

	checkAnchor("live after first reset", w, anchorTerm1, anchorLSN1, anchorHash1)
	if err := w.Close(); err != nil {
		t.Fatalf("close w: %v", err)
	}

	// Reopen with RecShardReset in an unsealed active segment.
	w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("reopen unsealed: %v", err)
	}
	checkAnchor("after unsealed recovery", w2, anchorTerm1, anchorLSN1, anchorHash1)

	// Seal the segment containing the first reset, append a post-reset record,
	// and reopen to verify sealed-segment recovery reconstructs the anchor too.
	if _, err := w2.Append(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 1,
		Term:    anchorTerm1,
		LSN:     anchorLSN1 + 1,
		Payload: []byte("after-reset-1"),
	}); err != nil {
		t.Fatalf("Append after reset 1: %v", err)
	}
	if err := w2.SealActiveSegment(); err != nil {
		t.Fatalf("SealActiveSegment: %v", err)
	}
	if err := w2.Close(); err != nil {
		t.Fatalf("close w2: %v", err)
	}

	w3, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("reopen sealed: %v", err)
	}
	checkAnchor("after sealed recovery", w3, anchorTerm1, anchorLSN1, anchorHash1)

	// A newer RecShardReset updates the anchor both live and across recovery.
	const (
		anchorTerm2 uint64 = 4
		anchorLSN2  uint64 = 25
		anchorHash2 uint64 = 0x8877665544332211
	)
	if err := w3.AppendShardReset(1, anchorTerm2, anchorLSN2, anchorHash2); err != nil {
		t.Fatalf("AppendShardReset 2: %v", err)
	}
	checkAnchor("live after second reset", w3, anchorTerm2, anchorLSN2, anchorHash2)
	if err := w3.SealActiveSegment(); err != nil {
		t.Fatalf("SealActiveSegment 2: %v", err)
	}
	if _, err := w3.Append(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 1,
		Term:    anchorTerm2,
		LSN:     anchorLSN2 + 1,
		Payload: []byte("seg-3"),
	}); err != nil {
		t.Fatalf("Append seg-3: %v", err)
	}
	if err := w3.Close(); err != nil {
		t.Fatalf("close w3: %v", err)
	}

	w4, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("reopen after second reset: %v", err)
	}
	defer func() { _ = w4.Close() }()
	checkAnchor("after second reset recovery", w4, anchorTerm2, anchorLSN2, anchorHash2)

	// Reclaiming the segment containing RecShardReset clears the anchor cleanly.
	reclaimed, err := w4.Reclaim(func(uint32) uint64 { return anchorLSN2 + 1 }, 0)
	if err != nil {
		t.Fatalf("Reclaim: %v", err)
	}
	if reclaimed == 0 {
		t.Fatalf("expected sealed segments with RecShardReset to be reclaimed")
	}
	if _, ok := w4.ShardResetAnchor(1); ok {
		t.Fatalf("expected ShardResetAnchor(1) to be cleared after reclaiming reset segment")
	}
}

func TestPersistCommittedLSN_RoundTripPiggybackAndFastNoOp(t *testing.T) {
	fs := newCkptFaultFS(8601)
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	for i := 1; i <= 50; i++ {
		if _, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: []byte(fmt.Sprintf("s1-%d", i)),
		}); err != nil {
			t.Fatalf("append s1 %d: %v", i, err)
		}
	}
	for i := 1; i <= 30; i++ {
		if _, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 2,
			Term:    1,
			Payload: []byte(fmt.Sprintf("s2-%d", i)),
		}); err != nil {
			t.Fatalf("append s2 %d: %v", i, err)
		}
	}

	// RecordCommittedLSN updates in-memory watermark with zero disk I/O.
	syncsBefore := fs.Stats().SyncDirCount
	w.RecordCommittedLSN(1, 25)
	if got := w.CommittedLSN(1); got != 25 {
		t.Fatalf("CommittedLSN(1) = %d, want 25", got)
	}
	if got := w.PersistedCommittedLSN(1); got != 0 {
		t.Fatalf("PersistedCommittedLSN(1) = %d, want 0 before wal.ckpt write", got)
	}
	if got := fs.Stats().SyncDirCount; got != syncsBefore {
		t.Fatalf("RecordCommittedLSN performed unexpected SyncDir: before=%d after=%d", syncsBefore, got)
	}

	// SetCheckpoint on another shard piggybacks shard 1's recorded committed LSN
	// into the same wal.ckpt write with zero extra fsyncs.
	if err := w.SetCheckpoint(2, 10); err != nil {
		t.Fatalf("SetCheckpoint(2, 10): %v", err)
	}
	if got := w.PersistedCommittedLSN(1); got != 25 {
		t.Fatalf("PersistedCommittedLSN(1) after piggyback = %d, want 25", got)
	}

	// PersistCommittedLSN <= already-persisted watermark must be a zero-I/O no-op.
	syncsBefore = fs.Stats().SyncDirCount
	if err := w.PersistCommittedLSN(1, 25); err != nil {
		t.Fatalf("PersistCommittedLSN(1, 25): %v", err)
	}
	if err := w.PersistCommittedLSN(1, 20); err != nil {
		t.Fatalf("PersistCommittedLSN(1, 20): %v", err)
	}
	if got := fs.Stats().SyncDirCount; got != syncsBefore {
		t.Fatalf("PersistCommittedLSN no-op performed disk I/O: before=%d after=%d", syncsBefore, got)
	}

	// Persist higher committed watermarks for both shards.
	if err := w.PersistCommittedLSN(1, 45); err != nil {
		t.Fatalf("PersistCommittedLSN(1, 45): %v", err)
	}
	if err := w.PersistCommittedLSN(2, 28); err != nil {
		t.Fatalf("PersistCommittedLSN(2, 28): %v", err)
	}
	if got := w.CommittedLSN(1); got != 45 {
		t.Fatalf("CommittedLSN(1) = %d, want 45", got)
	}
	if got := w.PersistedCommittedLSN(1); got != 45 {
		t.Fatalf("PersistedCommittedLSN(1) = %d, want 45", got)
	}
	if got := w.PersistedCommittedLSN(2); got != 28 {
		t.Fatalf("PersistedCommittedLSN(2) = %d, want 28", got)
	}

	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen and verify exact round-trip of both checkpoints and committed LSNs.
	w2, err := wal.Open(fs.SimFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = w2.Close() }()

	if got := w2.Checkpoint(1); got != 0 {
		t.Fatalf("reopened Checkpoint(1) = %d, want 0", got)
	}
	if got := w2.Checkpoint(2); got != 10 {
		t.Fatalf("reopened Checkpoint(2) = %d, want 10", got)
	}
	if got := w2.CommittedLSN(1); got != 45 {
		t.Fatalf("reopened CommittedLSN(1) = %d, want 45", got)
	}
	if got := w2.PersistedCommittedLSN(1); got != 45 {
		t.Fatalf("reopened PersistedCommittedLSN(1) = %d, want 45", got)
	}
	if got := w2.CommittedLSN(2); got != 28 {
		t.Fatalf("reopened CommittedLSN(2) = %d, want 28", got)
	}
	if got := w2.PersistedCommittedLSN(2); got != 28 {
		t.Fatalf("reopened PersistedCommittedLSN(2) = %d, want 28", got)
	}
}

func TestPersistCommittedAll_ZeroIONoOpAndMultiShardBatchCrashRecovery(t *testing.T) {
	fs := newCkptFaultFS(8602)
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	for _, sid := range []uint32{1, 2, 3} {
		for i := 1; i <= 10; i++ {
			if _, err := w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: sid,
				Term:    1,
				Payload: []byte(fmt.Sprintf("s%d-%d", sid, i)),
			}); err != nil {
				t.Fatalf("append shard %d rec %d: %v", sid, i, err)
			}
		}
	}

	// Clean WAL: PersistCommittedAll must be a zero-I/O no-op.
	statsBefore := fs.Stats()
	if err := w.PersistCommittedAll(); err != nil {
		t.Fatalf("PersistCommittedAll clean: %v", err)
	}
	if after := fs.Stats(); after.SyncDirCount != statsBefore.SyncDirCount || after.FdatasyncCount != statsBefore.FdatasyncCount {
		t.Fatalf("PersistCommittedAll clean performed I/O: before=%+v after=%+v", statsBefore, after)
	}

	// Record committed watermarks across three shards with zero disk I/O.
	w.RecordCommittedLSN(1, 7)
	w.RecordCommittedLSN(2, 4)
	w.RecordCommittedLSN(3, 10)
	if after := fs.Stats(); after.SyncDirCount != statsBefore.SyncDirCount {
		t.Fatalf("RecordCommittedLSN performed unexpected SyncDir: before=%d after=%d", statsBefore.SyncDirCount, after.SyncDirCount)
	}

	// PersistCommittedAll must persist ALL three shards in a single wal.ckpt write.
	syncsBefore := fs.Stats().SyncDirCount
	if err := w.PersistCommittedAll(); err != nil {
		t.Fatalf("PersistCommittedAll dirty: %v", err)
	}
	if got := fs.Stats().SyncDirCount - syncsBefore; got != 1 {
		t.Fatalf("PersistCommittedAll performed %d SyncDir calls for 3 dirty shards, want 1", got)
	}
	for sid, want := range map[uint32]uint64{1: 7, 2: 4, 3: 10} {
		if got := w.PersistedCommittedLSN(sid); got != want {
			t.Fatalf("PersistedCommittedLSN(%d) = %d, want %d", sid, got, want)
		}
	}

	// Second call with no new recorded commits must perform zero disk I/O.
	statsBefore = fs.Stats()
	if err := w.PersistCommittedAll(); err != nil {
		t.Fatalf("PersistCommittedAll second clean: %v", err)
	}
	if after := fs.Stats(); after.SyncDirCount != statsBefore.SyncDirCount || after.FdatasyncCount != statsBefore.FdatasyncCount {
		t.Fatalf("PersistCommittedAll second clean performed I/O: before=%+v after=%+v", statsBefore, after)
	}

	// Simulate crash (drop any unsynced data) and reopen; all three shards'
	// PersistedCommittedLSN values must survive.
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	fs.Crash(sim.PowerLossDropAll)

	w2, err := wal.Open(fs.SimFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("reopen after crash: %v", err)
	}
	for sid, want := range map[uint32]uint64{1: 7, 2: 4, 3: 10} {
		if got := w2.PersistedCommittedLSN(sid); got != want {
			t.Fatalf("reopened PersistedCommittedLSN(%d) = %d, want %d", sid, got, want)
		}
		if got := w2.CommittedLSN(sid); got != want {
			t.Fatalf("reopened CommittedLSN(%d) = %d, want %d", sid, got, want)
		}
	}
	if err := w2.Close(); err != nil {
		t.Fatalf("Close w2: %v", err)
	}
	if err := w2.PersistCommittedAll(); !errors.Is(err, wal.ErrWALClosed) {
		t.Fatalf("PersistCommittedAll on closed WAL = %v, want ErrWALClosed", err)
	}
}

func TestPersistCommittedLSN_ClampsOnResetAndTruncate(t *testing.T) {
	t.Run("AppendShardReset", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(8611))
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		for i := 1; i <= 50; i++ {
			if _, err := w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 1,
				Term:    1,
				Payload: []byte(fmt.Sprintf("r-%d", i)),
			}); err != nil {
				t.Fatalf("Append %d: %v", i, err)
			}
		}
		if err := w.PersistCommittedLSN(1, 45); err != nil {
			t.Fatalf("PersistCommittedLSN(45): %v", err)
		}

		if err := w.AppendShardReset(1, 2, 10, 0xCAFE); err != nil {
			t.Fatalf("AppendShardReset(10): %v", err)
		}
		if got := w.CommittedLSN(1); got != 10 {
			t.Fatalf("CommittedLSN(1) after reset(10) = %d, want 10", got)
		}
		if got := w.PersistedCommittedLSN(1); got != 10 {
			t.Fatalf("PersistedCommittedLSN(1) after reset(10) = %d, want 10", got)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("reopen after reset(10): %v", err)
		}
		if got := w2.CommittedLSN(1); got != 10 {
			t.Fatalf("reopened CommittedLSN(1) = %d, want 10", got)
		}

		if err := w2.AppendShardReset(1, 3, 0, 0); err != nil {
			t.Fatalf("AppendShardReset(0): %v", err)
		}
		if got := w2.CommittedLSN(1); got != 0 {
			t.Fatalf("CommittedLSN(1) after reset(0) = %d, want 0", got)
		}
		if err := w2.Close(); err != nil {
			t.Fatalf("Close w2: %v", err)
		}

		w3, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("reopen after reset(0): %v", err)
		}
		defer func() { _ = w3.Close() }()
		if got := w3.CommittedLSN(1); got != 0 {
			t.Fatalf("reopened CommittedLSN(1) after reset(0) = %d, want 0", got)
		}
	})

	t.Run("AppendShardTruncate", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(8612))
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		var hashAt20, hashAt47 uint64
		for i := 1; i <= 50; i++ {
			if _, err := w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 1,
				Term:    1,
				Payload: []byte(fmt.Sprintf("t-%d", i)),
			}); err != nil {
				t.Fatalf("Append %d: %v", i, err)
			}
			if i == 20 {
				st, _ := w.ShardState(1)
				hashAt20 = st.PrefixHash
			}
			if i == 47 {
				st, _ := w.ShardState(1)
				hashAt47 = st.PrefixHash
			}
		}
		if err := w.PersistCommittedLSN(1, 45); err != nil {
			t.Fatalf("PersistCommittedLSN(45): %v", err)
		}

		// a truncate below the persisted commit point is refused and writes
		// nothing.
		if err := w.AppendShardTruncate(1, 1, 20, hashAt20); !errors.Is(err, wal.ErrTruncateBelowCommitted) {
			t.Fatalf("AppendShardTruncate(20) err = %v, want ErrTruncateBelowCommitted", err)
		}
		if got := w.CommittedLSN(1); got != 45 {
			t.Fatalf("CommittedLSN(1) after refused truncate(20) = %d, want 45", got)
		}
		if got := w.PersistedCommittedLSN(1); got != 45 {
			t.Fatalf("PersistedCommittedLSN(1) after refused truncate(20) = %d, want 45", got)
		}
		if st, _ := w.ShardState(1); st.DurableLSN != 50 {
			t.Fatalf("DurableLSN after refused truncate(20) = %d, want 50", st.DurableLSN)
		}

		// a truncate above the commit point keeps committedLSN.
		if err := w.AppendShardTruncate(1, 1, 47, hashAt47); err != nil {
			t.Fatalf("AppendShardTruncate(47): %v", err)
		}
		if got := w.CommittedLSN(1); got != 45 {
			t.Fatalf("CommittedLSN(1) after truncate(47) = %d, want 45", got)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("reopen: %v", err)
		}
		defer func() { _ = w2.Close() }()
		if got := w2.CommittedLSN(1); got != 45 {
			t.Fatalf("reopened CommittedLSN(1) = %d, want 45", got)
		}
		if st, _ := w2.ShardState(1); st.DurableLSN != 47 {
			t.Fatalf("reopened DurableLSN = %d, want 47", st.DurableLSN)
		}
	})

	t.Run("RefusedTruncateWritesNothing", func(t *testing.T) {
		fs := newCkptFaultFS(8613)
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		var hashAt15 uint64
		for i := 1; i <= 40; i++ {
			if _, err := w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 1,
				Term:    1,
				Payload: []byte(fmt.Sprintf("c-%d", i)),
			}); err != nil {
				t.Fatalf("Append %d: %v", i, err)
			}
			if i == 15 {
				st, _ := w.ShardState(1)
				hashAt15 = st.PrefixHash
			}
		}
		if err := w.PersistCommittedLSN(1, 38); err != nil {
			t.Fatalf("PersistCommittedLSN(38): %v", err)
		}
		staleBytes := readWALCkptBytes(t, fs.SimFS)

		// a write of wal.ckpt halts the WAL, so a refused truncate must not
		// write wal.ckpt or the WAL.
		fs.mu.Lock()
		fs.failOpen = "wal.ckpt.tmp"
		fs.mu.Unlock()
		if err := w.AppendShardTruncate(1, 1, 15, hashAt15); !errors.Is(err, wal.ErrTruncateBelowCommitted) {
			t.Fatalf("AppendShardTruncate err = %v, want ErrTruncateBelowCommitted", err)
		}
		if err := w.Flush(); err != nil {
			t.Fatalf("Flush after refused truncate: %v", err)
		}
		_ = w.Close()

		fs.mu.Lock()
		fs.failOpen = ""
		fs.mu.Unlock()

		w2, err := wal.Open(fs.SimFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("reopen: %v", err)
		}
		defer func() { _ = w2.Close() }()
		if got := w2.PersistedCommittedLSN(1); got != 38 {
			t.Fatalf("reopened PersistedCommittedLSN(1) = %d, want 38", got)
		}
		if st, _ := w2.ShardState(1); st.DurableLSN != 40 {
			t.Fatalf("reopened DurableLSN = %d, want 40", st.DurableLSN)
		}
		if !bytes.Equal(readWALCkptBytes(t, fs.SimFS), staleBytes) {
			t.Fatalf("refused truncate rewrote wal.ckpt")
		}
	})
}

func TestLoadCheckpoint_BackwardCompatLegacyV1Format(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(8621))
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	for i := 1; i <= 30; i++ {
		if _, err := w.Append(wal.Record{Type: wal.RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("s1")}); err != nil {
			t.Fatalf("append s1: %v", err)
		}
	}
	for i := 1; i <= 20; i++ {
		if _, err := w.Append(wal.Record{Type: wal.RecSaveStep, ShardID: 2, Term: 1, Payload: []byte("s2")}); err != nil {
			t.Fatalf("append s2: %v", err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Write a raw legacy v1 wal.ckpt:
	// [0..4) Magic "IWCK", [4..6) Version 1, [6..8) Reserved 0, [8..12) Count 2,
	// [12..36) two 12-byte entries, [36..40) CRC32C.
	v1 := make([]byte, 12+2*12+4)
	copy(v1[0:4], "IWCK")
	binary.LittleEndian.PutUint16(v1[4:6], 1)
	binary.LittleEndian.PutUint16(v1[6:8], 0)
	binary.LittleEndian.PutUint32(v1[8:12], 2)
	binary.LittleEndian.PutUint32(v1[12:16], 1)
	binary.LittleEndian.PutUint64(v1[16:24], 21)
	binary.LittleEndian.PutUint32(v1[24:28], 2)
	binary.LittleEndian.PutUint64(v1[28:36], 11)
	crc := crc32.Checksum(v1[:36], crc32.MakeTable(crc32.Castagnoli))
	binary.LittleEndian.PutUint32(v1[36:40], crc)

	f, err := fs.Open("wal.ckpt")
	if err != nil {
		t.Fatalf("open wal.ckpt: %v", err)
	}
	if _, err := f.Pwrite(v1, 0); err != nil {
		t.Fatalf("pwrite v1: %v", err)
	}
	if err := f.Truncate(int64(len(v1))); err != nil {
		t.Fatalf("truncate v1: %v", err)
	}
	if err := f.Fdatasync(); err != nil {
		t.Fatalf("fdatasync v1: %v", err)
	}
	_ = f.Close()
	if err := fs.SyncDir(); err != nil {
		t.Fatalf("SyncDir: %v", err)
	}

	w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("Open with legacy v1 wal.ckpt: %v", err)
	}
	if got := w2.Checkpoint(1); got != 21 {
		t.Fatalf("Checkpoint(1) from v1 = %d, want 21", got)
	}
	if got := w2.Checkpoint(2); got != 11 {
		t.Fatalf("Checkpoint(2) from v1 = %d, want 11", got)
	}
	if got := w2.CommittedLSN(1); got != 0 {
		t.Fatalf("CommittedLSN(1) from v1 = %d, want 0", got)
	}
	if got := w2.CommittedLSN(2); got != 0 {
		t.Fatalf("CommittedLSN(2) from v1 = %d, want 0", got)
	}

	// Upgrading to v2 via PersistCommittedLSN must preserve existing checkpoints.
	if err := w2.PersistCommittedLSN(1, 25); err != nil {
		t.Fatalf("PersistCommittedLSN(1, 25): %v", err)
	}
	if err := w2.Close(); err != nil {
		t.Fatalf("Close w2: %v", err)
	}

	w3, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("Open after v2 upgrade: %v", err)
	}
	defer func() { _ = w3.Close() }()
	if got := w3.Checkpoint(1); got != 21 {
		t.Fatalf("Checkpoint(1) after v2 upgrade = %d, want 21", got)
	}
	if got := w3.Checkpoint(2); got != 11 {
		t.Fatalf("Checkpoint(2) after v2 upgrade = %d, want 11", got)
	}
	if got := w3.CommittedLSN(1); got != 25 {
		t.Fatalf("CommittedLSN(1) after v2 upgrade = %d, want 25", got)
	}
	if got := w3.CommittedLSN(2); got != 0 {
		t.Fatalf("CommittedLSN(2) after v2 upgrade = %d, want 0", got)
	}
}

func hasWALCkptFile(t *testing.T, fs sys.FileStore) bool {
	t.Helper()
	names, err := fs.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	for _, n := range names {
		if n == "wal.ckpt" {
			return true
		}
	}
	return false
}

func TestAutoCommitWaitsForWALBatch(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failSync bool
	}{
		{name: "synced"},
		{name: "sync_failed", failSync: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const delay = 10 * time.Millisecond
				fs := newCkptFaultFS(8699)
				clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
				w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithWALDelay(delay))
				if err != nil {
					t.Fatal(err)
				}
				defer w.Close()
				rec := wal.Record{Type: wal.RecSaveStep, ShardID: 1, Term: 1}
				if _, err := w.AppendSync(rec); err != nil {
					t.Fatal(err)
				}
				w.RecordCommittedLSN(1, 1)
				before := fs.Stats()

				var appends [2]wal.StagedAppend
				for i := range appends {
					appends[i], err = w.AppendStagedAutoCommit(rec, false)
					if err != nil {
						t.Fatal(err)
					}
				}
				rec.ShardID = 2
				if _, err := w.AppendStaged(rec, false); err != nil {
					t.Fatal(err)
				}
				results := make(chan error, len(appends))
				for _, sa := range appends {
					go func() { results <- w.WaitDurable(sa) }()
				}
				synctest.Wait()
				if len(results) != 0 || w.ShardDurableLSN(1) != 1 || w.PersistedCommittedLSN(1) != 0 {
					t.Fatal("auto-commit escaped before the batch sync")
				}

				if tc.failSync {
					fs.failFdatasync = "wal-*"
				}
				clk.Advance(delay)
				for range appends {
					err := <-results
					if tc.failSync {
						if !errors.Is(err, wal.ErrWALHalted) {
							t.Fatalf("WaitDurable error = %v, want ErrWALHalted", err)
						}
					} else if err != nil {
						t.Fatal(err)
					}
				}
				if tc.failSync {
					if w.ShardDurableLSN(1) != 1 || w.CommittedLSN(1) != 1 || w.PersistedCommittedLSN(1) != 0 {
						t.Fatal("failed sync published an auto-commit")
					}
					return
				}

				after := fs.Stats()
				if after.FdatasyncCount != before.FdatasyncCount+1 || after.SyncDirCount != before.SyncDirCount {
					t.Fatalf("want one batch sync and no directory sync, before=%+v after=%+v", before, after)
				}
				if w.ShardDurableLSN(1) != 3 || w.CommittedLSN(1) != 3 || w.PersistedCommittedLSN(1) != 3 {
					t.Fatal("successful sync did not commit the auto-commit records")
				}
				if w.ShardDurableLSN(2) != 1 || w.PersistedCommittedLSN(2) != 0 {
					t.Fatal("auto-commit affected the other shard")
				}
				if hasWALCkptFile(t, fs) {
					t.Fatal("auto-commit rewrote wal.ckpt")
				}

				fs.SimFS.Crash(sim.PowerLossDropAll)
				_ = w.Close()
				reopened, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
				if err != nil {
					t.Fatal(err)
				}
				defer reopened.Close()
				if got := reopened.PersistedCommittedLSN(1); got != 3 {
					t.Fatalf("recovered commit watermark = %d, want 3", got)
				}
			})
		})
	}
}

func TestCommitWatermarkPiggyback_ZeroCkptWritesAndPowerLossRecovery(t *testing.T) {
	modes := []sim.PowerLossMode{
		sim.PowerLossDropAll,
		sim.PowerLossReorderSubset,
		sim.PowerLossTornPage,
	}
	for _, lz4Enabled := range []bool{true, false} {
		for mi, mode := range modes {
			for _, sealed := range []bool{false, true} {
				name := fmt.Sprintf("lz4=%v/mode=%d/sealed=%v", lz4Enabled, mi, sealed)
				t.Run(name, func(t *testing.T) {
					fs := sim.NewSimFS(sim.NewRand(uint64(8700 + mi*10)))
					clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
					w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithLZ4(lz4Enabled))
					if err != nil {
						t.Fatalf("Open: %v", err)
					}

					for i := 1; i <= 5; i++ {
						if _, err := w.Append(wal.Record{
							Type:    wal.RecSaveStep,
							ShardID: 1,
							Term:    1,
							Payload: []byte(fmt.Sprintf("s1-%d", i)),
						}); err != nil {
							t.Fatalf("append s1-%d: %v", i, err)
						}
					}
					for i := 1; i <= 3; i++ {
						if _, err := w.Append(wal.Record{
							Type:    wal.RecSaveStep,
							ShardID: 2,
							Term:    1,
							Payload: []byte(fmt.Sprintf("s2-%d", i)),
						}); err != nil {
							t.Fatalf("append s2-%d: %v", i, err)
						}
					}

					// Mark shard 1 committed up to 4 and shard 2 committed up to 2.
					w.RecordCommittedLSN(1, 4)
					w.RecordCommittedLSN(2, 2)
					if got := w.PersistedCommittedLSN(1); got != 0 {
						t.Fatalf("PersistedCommittedLSN(1) before next batch = %d, want 0", got)
					}

					// Next write on shard 2 piggybacks BOTH shards' commit watermarks
					// onto the regular WAL group-commit batch with zero wal.ckpt writes.
					syncDirBefore := fs.Stats().SyncDirCount
					if _, err := w.Append(wal.Record{
						Type:    wal.RecSaveStep,
						ShardID: 2,
						Term:    1,
						Payload: []byte("s2-4"),
					}); err != nil {
						t.Fatalf("append s2-4: %v", err)
					}
					if got := fs.Stats().SyncDirCount; got != syncDirBefore {
						t.Fatalf("piggybacked commit triggered unexpected SyncDir: before=%d after=%d", syncDirBefore, got)
					}
					if hasWALCkptFile(t, fs) {
						t.Fatalf("wal.ckpt should not have been created by piggybacked WAL batch")
					}
					if got := w.PersistedCommittedLSN(1); got != 4 {
						t.Fatalf("PersistedCommittedLSN(1) after WAL batch = %d, want 4", got)
					}
					if got := w.PersistedCommittedLSN(2); got != 2 {
						t.Fatalf("PersistedCommittedLSN(2) after WAL batch = %d, want 2", got)
					}

					// PersistCommittedAll and PersistCommittedLSN must now be zero-I/O no-ops.
					statsBefore := fs.Stats()
					if err := w.PersistCommittedAll(); err != nil {
						t.Fatalf("PersistCommittedAll: %v", err)
					}
					if err := w.PersistCommittedLSN(1, 4); err != nil {
						t.Fatalf("PersistCommittedLSN(1, 4): %v", err)
					}
					if err := w.PersistCommittedLSN(2, 2); err != nil {
						t.Fatalf("PersistCommittedLSN(2, 2): %v", err)
					}
					if after := fs.Stats(); after.FdatasyncCount != statsBefore.FdatasyncCount || after.SyncDirCount != statsBefore.SyncDirCount {
						t.Fatalf("PersistCommittedAll/LSN performed disk I/O after piggyback: before=%+v after=%+v", statsBefore, after)
					}

					if sealed {
						if err := w.SealActiveSegment(); err != nil {
							t.Fatalf("SealActiveSegment: %v", err)
						}
					}

					// Power loss without ever writing wal.ckpt.
					fs.Crash(mode)
					_ = w.Close()

					w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithLZ4(lz4Enabled))
					if err != nil {
						t.Fatalf("reopen after power loss: %v", err)
					}
					defer func() { _ = w2.Close() }()

					if got := w2.PersistedCommittedLSN(1); got != 4 {
						t.Fatalf("recovered PersistedCommittedLSN(1) = %d, want 4", got)
					}
					if got := w2.CommittedLSN(1); got != 4 {
						t.Fatalf("recovered CommittedLSN(1) = %d, want 4", got)
					}
					if got := w2.PersistedCommittedLSN(2); got != 2 {
						t.Fatalf("recovered PersistedCommittedLSN(2) = %d, want 2", got)
					}
					if got := w2.CommittedLSN(2); got != 2 {
						t.Fatalf("recovered CommittedLSN(2) = %d, want 2", got)
					}

					// Verify shard records, LSNs, and PrefixHashes were undisturbed.
					var s1Count, s2Count int
					if err := w2.ReplayShard(1, 1, func(r wal.Record) error {
						s1Count++
						if r.LSN != uint64(s1Count) {
							return fmt.Errorf("shard 1 unexpected LSN %d at idx %d", r.LSN, s1Count)
						}
						return nil
					}); err != nil {
						t.Fatalf("ReplayShard(1): %v", err)
					}
					if s1Count != 5 {
						t.Fatalf("shard 1 replayed %d records, want 5", s1Count)
					}
					if err := w2.ReplayShard(2, 1, func(r wal.Record) error {
						s2Count++
						if r.LSN != uint64(s2Count) {
							return fmt.Errorf("shard 2 unexpected LSN %d at idx %d", r.LSN, s2Count)
						}
						return nil
					}); err != nil {
						t.Fatalf("ReplayShard(2): %v", err)
					}
					if s2Count != 4 {
						t.Fatalf("shard 2 replayed %d records, want 4", s2Count)
					}
				})
			}
		}
	}
}

func TestCommitWatermarkPiggyback_ReclaimFlushesCkptBeforeDeletingSegment(t *testing.T) {
	fs := newCkptFaultFS(8751)
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Write records to shard 1 and piggyback commit watermark 8 into segment 1
	// with zero wal.ckpt writes.
	for i := 1; i <= 9; i++ {
		if _, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: []byte(fmt.Sprintf("s1-%d", i)),
		}); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
		if i == 8 {
			w.RecordCommittedLSN(1, 8)
		}
	}
	if hasWALCkptFile(t, fs.SimFS) {
		t.Fatalf("expected no wal.ckpt before Reclaim")
	}
	if got := w.PersistedCommittedLSN(1); got != 8 {
		t.Fatalf("PersistedCommittedLSN(1) = %d, want 8", got)
	}

	// Seal segment 1 and write a record into segment 2 (with no new commit watermark).
	if err := w.SealActiveSegment(); err != nil {
		t.Fatalf("SealActiveSegment: %v", err)
	}
	if _, err := w.Append(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 1,
		Term:    1,
		Payload: []byte("s1-seg2"),
	}); err != nil {
		t.Fatalf("append seg2: %v", err)
	}

	// reclaim segment 1.  Because segment 1 contains commit watermark 8 and wal.ckpt
	// has not persisted it yet, Reclaim MUST persist wal.ckpt BEFORE removing segment 1.
	reclaimed, err := w.Reclaim(func(uint32) uint64 { return 10 }, 0)
	if err != nil {
		t.Fatalf("Reclaim: %v", err)
	}
	if reclaimed != 1 {
		t.Fatalf("reclaimed = %d, want 1", reclaimed)
	}
	if !hasWALCkptFile(t, fs.SimFS) {
		t.Fatalf("expected Reclaim to persist wal.ckpt before deleting segment containing commit watermark")
	}

	fs.SimFS.Crash(sim.PowerLossDropAll)
	_ = w.Close()

	// Reopen after segment 1 is gone: PersistedCommittedLSN(1) must still be 8!
	w2, err := wal.Open(fs.SimFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("reopen after reclaim + crash: %v", err)
	}
	defer func() { _ = w2.Close() }()
	if got := w2.PersistedCommittedLSN(1); got != 8 {
		t.Fatalf("PersistedCommittedLSN(1) after segment deletion = %d, want 8", got)
	}
	if got := w2.CommittedLSN(1); got != 8 {
		t.Fatalf("CommittedLSN(1) after segment deletion = %d, want 8", got)
	}
}

func TestCommitWatermarkPiggyback_ResetAndTruncateNotOverwrittenByInFlightBatch(t *testing.T) {
	t.Run("in_flight_batch_vs_AppendShardReset", func(t *testing.T) {
		fs := newCkptFaultFS(8761)
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		for i := 1; i <= 20; i++ {
			if _, err := w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 1,
				Term:    1,
				Payload: []byte(fmt.Sprintf("pre-%d", i)),
			}); err != nil {
				t.Fatalf("append pre %d: %v", i, err)
			}
		}
		w.RecordCommittedLSN(1, 18)

		// Pause the next WAL segment Fdatasync while it carries the dirty commit (18).
		inSync := make(chan struct{})
		releaseSync := make(chan struct{})
		fs.mu.Lock()
		fs.blockFdatasync = "wal-*"
		fs.inFdatasync = inSync
		fs.releaseFdatasync = releaseSync
		fs.mu.Unlock()

		appendDone := make(chan error, 1)
		go func() {
			_, aErr := w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 2,
				Term:    1,
				Payload: []byte("trigger-piggyback"),
			})
			appendDone <- aErr
		}()
		<-inSync

		// Concurrently start AppendShardReset(1, term=2, newLSN=5, hash=0xCAFE).
		resetDone := make(chan error, 1)
		go func() {
			resetDone <- w.AppendShardReset(1, 2, 5, 0xCAFE)
		}()

		time.Sleep(10 * time.Millisecond)
		close(releaseSync)

		if err := <-appendDone; err != nil {
			t.Fatalf("in-flight Append: %v", err)
		}
		if err := <-resetDone; err != nil {
			t.Fatalf("AppendShardReset: %v", err)
		}

		// Post-reset committed LSN must be clamped to 5 (never overwritten by stale 18).
		if got := w.CommittedLSN(1); got != 5 {
			t.Fatalf("CommittedLSN(1) after reset = %d, want 5", got)
		}
		if got := w.PersistedCommittedLSN(1); got != 5 {
			t.Fatalf("PersistedCommittedLSN(1) after reset = %d, want 5", got)
		}

		fs.SimFS.Crash(sim.PowerLossDropAll)
		_ = w.Close()

		w2, err := wal.Open(fs.SimFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("reopen: %v", err)
		}
		defer func() { _ = w2.Close() }()
		if got := w2.PersistedCommittedLSN(1); got != 5 {
			t.Fatalf("recovered PersistedCommittedLSN(1) = %d, want 5", got)
		}
		if got := w2.CommittedLSN(1); got != 5 {
			t.Fatalf("recovered CommittedLSN(1) = %d, want 5", got)
		}
	})

	t.Run("crash_after_reset_before_ckpt_clamps_piggybacked_commit", func(t *testing.T) {
		fs := newCkptFaultFS(8762)
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		for i := 1; i <= 15; i++ {
			if _, err := w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 1,
				Term:    1,
				Payload: []byte(fmt.Sprintf("r-%d", i)),
			}); err != nil {
				t.Fatalf("append %d: %v", i, err)
			}
			if i == 12 {
				w.RecordCommittedLSN(1, 12)
			}
		}
		if got := w.PersistedCommittedLSN(1); got != 12 {
			t.Fatalf("PersistedCommittedLSN(1) = %d, want 12", got)
		}
		if hasWALCkptFile(t, fs.SimFS) {
			t.Fatalf("wal.ckpt should not exist yet")
		}

		// Fail wal.ckpt.tmp so RecShardReset syncs to WAL but wal.ckpt rewrite fails.
		fs.mu.Lock()
		fs.failOpen = "wal.ckpt.tmp"
		fs.mu.Unlock()
		if err := w.AppendShardReset(1, 2, 4, 0xBEEF); !errors.Is(err, wal.ErrWALHalted) {
			t.Fatalf("AppendShardReset err = %v, want ErrWALHalted", err)
		}
		_ = w.Close()

		fs.mu.Lock()
		fs.failOpen = ""
		fs.mu.Unlock()

		// Reopen must clamp the earlier piggybacked commit (12) down to reset baseLSN (4).
		w2, err := wal.Open(fs.SimFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("reopen: %v", err)
		}
		defer func() { _ = w2.Close() }()
		if got := w2.PersistedCommittedLSN(1); got != 4 {
			t.Fatalf("recovered PersistedCommittedLSN(1) = %d, want 4", got)
		}
		if got := w2.CommittedLSN(1); got != 4 {
			t.Fatalf("recovered CommittedLSN(1) = %d, want 4", got)
		}
	})
}

func TestShardReset_ConcurrentOtherShardFlushNeverUndoesReset(t *testing.T) {
	t.Run("deterministic_interleaving_between_reset_sync_and_ckpt", func(t *testing.T) {
		for idx, tc := range []struct {
			name    string
			resetTo uint64
			hash    uint64
			sealed  bool
		}{
			{name: "reset_to_0_active", resetTo: 0, hash: 0, sealed: false},
			{name: "reset_to_0_sealed", resetTo: 0, hash: 0, sealed: true},
			{name: "reset_to_5_active", resetTo: 5, hash: 0xCAFE, sealed: false},
			{name: "reset_to_5_sealed", resetTo: 5, hash: 0xCAFE, sealed: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				fs := newCkptFaultFS(uint64(8800 + idx))
				clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
				w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
				if err != nil {
					t.Fatalf("Open: %v", err)
				}

				for i := 1; i <= 10; i++ {
					if _, err := w.Append(wal.Record{
						Type:    wal.RecSaveStep,
						ShardID: 1,
						Term:    1,
						Payload: []byte(fmt.Sprintf("a-%d", i)),
					}); err != nil {
						t.Fatalf("append shard 1 rec %d: %v", i, err)
					}
				}
				// Record committed LSN 10 in memory without persisting wal.ckpt.
				w.RecordCommittedLSN(1, 10)
				if got := w.PersistedCommittedLSN(1); got != 0 {
					t.Fatalf("PersistedCommittedLSN(1) before reset = %d, want 0", got)
				}

				// Pause the RecShardReset batch in Fdatasync so shard 2 stages its
				// next batch and parks on leaderCond immediately behind it.
				inSync := make(chan struct{})
				releaseSync := make(chan struct{})
				fs.mu.Lock()
				fs.blockFdatasync = "wal-*"
				fs.inFdatasync = inSync
				fs.releaseFdatasync = releaseSync
				fs.blockedOnce = false
				fs.mu.Unlock()

				resetDone := make(chan error, 1)
				go func() {
					resetDone <- w.AppendShardReset(1, 2, tc.resetTo, tc.hash)
				}()
				<-inSync

				otherDone := make(chan error, 1)
				go func() {
					_, aErr := w.Append(wal.Record{
						Type:    wal.RecSaveStep,
						ShardID: 2,
						Term:    1,
						Payload: []byte("b-immediate-after-reset"),
					})
					otherDone <- aErr
				}()
				time.Sleep(10 * time.Millisecond)
				close(releaseSync)

				if err := <-resetDone; err != nil {
					t.Fatalf("AppendShardReset: %v", err)
				}
				if err := <-otherDone; err != nil {
					t.Fatalf("shard 2 Append: %v", err)
				}

				// Flush another batch on shard 2 and optionally seal/rotate.
				if _, err := w.Append(wal.Record{
					Type:    wal.RecSaveStep,
					ShardID: 2,
					Term:    1,
					Payload: []byte("b-post-reset"),
				}); err != nil {
					t.Fatalf("shard 2 post-reset Append: %v", err)
				}
				if tc.sealed {
					if err := w.SealActiveSegment(); err != nil {
						t.Fatalf("SealActiveSegment: %v", err)
					}
					if _, err := w.Append(wal.Record{
						Type:    wal.RecSaveStep,
						ShardID: 2,
						Term:    1,
						Payload: []byte("b-new-segment"),
					}); err != nil {
						t.Fatalf("shard 2 new-segment Append: %v", err)
					}
				}
				if err := w.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}

				w2, err := wal.Open(fs.SimFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
				if err != nil {
					t.Fatalf("reopen: %v", err)
				}
				defer func() { _ = w2.Close() }()

				if got := w2.CommittedLSN(1); got != tc.resetTo {
					t.Fatalf("reopened CommittedLSN(1) = %d, want %d", got, tc.resetTo)
				}
				if got := w2.PersistedCommittedLSN(1); got != tc.resetTo {
					t.Fatalf("reopened PersistedCommittedLSN(1) = %d, want %d", got, tc.resetTo)
				}
				if st, ok := w2.ShardState(1); !ok || st.DurableLSN != tc.resetTo {
					t.Fatalf("reopened ShardState(1) = (%+v, %v), want DurableLSN=%d", st, ok, tc.resetTo)
				}
			})
		}
	})

	t.Run("stress_300_iterations_concurrent_other_shard_flushes", func(t *testing.T) {
		const iterations = 300
		for iter := 0; iter < iterations; iter++ {
			resetTo := uint64(0)
			resetHash := uint64(0)
			if iter%3 == 1 {
				resetTo = 5
				resetHash = 0xBEEF
			}
			sealSegment := iter%2 == 1

			fs := sim.NewSimFS(sim.NewRand(uint64(8900 + iter)))
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
			w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
			if err != nil {
				t.Fatalf("iter %d Open: %v", iter, err)
			}

			for i := 1; i <= 10; i++ {
				if _, err := w.Append(wal.Record{
					Type:    wal.RecSaveStep,
					ShardID: 1,
					Term:    1,
					Payload: []byte("a"),
				}); err != nil {
					t.Fatalf("iter %d append shard 1 rec %d: %v", iter, i, err)
				}
			}
			// Leave commit point dirty in memory (not yet in wal.ckpt).
			w.RecordCommittedLSN(1, 10)

			var stop atomic.Bool
			var wg sync.WaitGroup
			errCh := make(chan error, 1)
			wg.Add(1)
			go func() {
				defer wg.Done()
				for !stop.Load() {
					if _, aErr := w.Append(wal.Record{
						Type:    wal.RecSaveStep,
						ShardID: 2,
						Term:    1,
						Payload: []byte("b"),
					}); aErr != nil {
						select {
						case errCh <- aErr:
						default:
						}
						return
					}
				}
			}()

			if err := w.AppendShardReset(1, 2, resetTo, resetHash); err != nil {
				stop.Store(true)
				wg.Wait()
				t.Fatalf("iter %d AppendShardReset(%d): %v", iter, resetTo, err)
			}
			// Keep shard 2 flushing briefly after reset before stopping.
			if _, err := w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 2,
				Term:    1,
				Payload: []byte("b-after"),
			}); err != nil {
				stop.Store(true)
				wg.Wait()
				t.Fatalf("iter %d post-reset shard 2 append: %v", iter, err)
			}
			stop.Store(true)
			wg.Wait()
			select {
			case aErr := <-errCh:
				t.Fatalf("iter %d shard 2 goroutine error: %v", iter, aErr)
			default:
			}

			if sealSegment {
				if err := w.SealActiveSegment(); err != nil {
					t.Fatalf("iter %d SealActiveSegment: %v", iter, err)
				}
				if _, err := w.Append(wal.Record{
					Type:    wal.RecSaveStep,
					ShardID: 2,
					Term:    1,
					Payload: []byte("b-seg2"),
				}); err != nil {
					t.Fatalf("iter %d seg2 append: %v", iter, err)
				}
			}
			if err := w.Close(); err != nil {
				t.Fatalf("iter %d Close: %v", iter, err)
			}

			w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
			if err != nil {
				t.Fatalf("iter %d reopen: %v", iter, err)
			}
			gotCommitted := w2.CommittedLSN(1)
			gotPersisted := w2.PersistedCommittedLSN(1)
			st, ok := w2.ShardState(1)
			_ = w2.Close()

			if gotCommitted != resetTo || gotPersisted != resetTo || !ok || st.DurableLSN != resetTo {
				t.Fatalf("iter %d (resetTo=%d sealed=%v): got committed=%d persisted=%d durable=(%d,%v), want all %d",
					iter, resetTo, sealSegment, gotCommitted, gotPersisted, st.DurableLSN, ok, resetTo)
			}
		}
	})

	t.Run("truncate_under_concurrent_other_shard_flushes", func(t *testing.T) {
		for iter := 0; iter < 50; iter++ {
			sealSegment := iter%2 == 1
			fs := sim.NewSimFS(sim.NewRand(uint64(9500 + iter)))
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
			w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
			if err != nil {
				t.Fatalf("iter %d Open: %v", iter, err)
			}

			var hashAt8 uint64
			for i := 1; i <= 15; i++ {
				if _, err := w.Append(wal.Record{
					Type:    wal.RecSaveStep,
					ShardID: 1,
					Term:    1,
					Payload: []byte("a"),
				}); err != nil {
					t.Fatalf("iter %d append shard 1 rec %d: %v", iter, i, err)
				}
				if i == 8 {
					st, _ := w.ShardState(1)
					hashAt8 = st.PrefixHash
				}
			}
			w.RecordCommittedLSN(1, 5)

			var stop atomic.Bool
			var wg sync.WaitGroup
			errCh := make(chan error, 1)
			wg.Add(1)
			go func() {
				defer wg.Done()
				for !stop.Load() {
					if _, aErr := w.Append(wal.Record{
						Type:    wal.RecSaveStep,
						ShardID: 2,
						Term:    1,
						Payload: []byte("b"),
					}); aErr != nil {
						select {
						case errCh <- aErr:
						default:
						}
						return
					}
				}
			}()

			if err := w.AppendShardTruncate(1, 1, 8, hashAt8); err != nil {
				stop.Store(true)
				wg.Wait()
				t.Fatalf("iter %d AppendShardTruncate(8): %v", iter, err)
			}
			// A stale pre-truncate RecordCommittedLSN(1, 15) must be clamped to 8.
			w.RecordCommittedLSN(1, 15)

			if _, err := w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 2,
				Term:    1,
				Payload: []byte("b-after-trunc"),
			}); err != nil {
				stop.Store(true)
				wg.Wait()
				t.Fatalf("iter %d post-truncate shard 2 append: %v", iter, err)
			}
			stop.Store(true)
			wg.Wait()
			select {
			case aErr := <-errCh:
				t.Fatalf("iter %d shard 2 goroutine error: %v", iter, aErr)
			default:
			}

			if sealSegment {
				if err := w.SealActiveSegment(); err != nil {
					t.Fatalf("iter %d SealActiveSegment: %v", iter, err)
				}
			}
			if err := w.Close(); err != nil {
				t.Fatalf("iter %d Close: %v", iter, err)
			}

			w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
			if err != nil {
				t.Fatalf("iter %d reopen: %v", iter, err)
			}
			gotCommitted := w2.CommittedLSN(1)
			gotPersisted := w2.PersistedCommittedLSN(1)
			st, ok := w2.ShardState(1)
			_ = w2.Close()

			if !ok || st.DurableLSN != 8 {
				t.Fatalf("iter %d reopened ShardState(1) = (%+v, %v), want DurableLSN=8", iter, st, ok)
			}
			if gotCommitted > 8 || gotCommitted < 5 {
				t.Fatalf("iter %d reopened CommittedLSN(1) = %d, want in [5, 8]", iter, gotCommitted)
			}
			if gotPersisted > 8 || gotPersisted < 5 {
				t.Fatalf("iter %d reopened PersistedCommittedLSN(1) = %d, want in [5, 8]", iter, gotPersisted)
			}
		}
	})
}

func TestAppendShardTruncate_RejectsPendingAndInFlightAutoCommit(t *testing.T) {
	t.Run("pending_auto_commit", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const delay = 10 * time.Millisecond
			fs := newCkptFaultFS(8901)
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
			w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithWALDelay(delay))
			if err != nil {
				t.Fatal(err)
			}
			defer w.Close()

			rec := wal.Record{Type: wal.RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("r1")}
			if _, err := w.AppendSync(rec); err != nil {
				t.Fatal(err)
			}
			if err := w.PersistCommittedLSN(1, 1); err != nil {
				t.Fatal(err)
			}
			st1, ok := w.ShardState(1)
			if !ok || st1.DurableLSN != 1 {
				t.Fatalf("ShardState(1) = (%+v, %v), want DurableLSN=1", st1, ok)
			}

			// Stage LSN 2 via AppendStagedAutoCommit without flushing yet.
			rec.Payload = []byte("r2")
			sa, err := w.AppendStagedAutoCommit(rec, false)
			if err != nil {
				t.Fatal(err)
			}
			doneCh := make(chan error, 1)
			go func() { doneCh <- w.WaitDurable(sa) }()
			synctest.Wait()

			// Truncating back to 1 while LSN 2 is pending auto-commit must be rejected.
			if err := w.AppendShardTruncate(1, 1, 1, st1.PrefixHash); !errors.Is(err, wal.ErrTruncateBelowCommitted) {
				t.Fatalf("AppendShardTruncate(1) with pending auto-commit LSN 2: err = %v, want ErrTruncateBelowCommitted", err)
			}

			clk.Advance(delay)
			if err := <-doneCh; err != nil {
				t.Fatalf("WaitDurable(2): %v", err)
			}
			if w.ShardDurableLSN(1) != 2 || w.PersistedCommittedLSN(1) != 2 {
				t.Fatalf("after flush: durable=%d persisted=%d, want 2/2", w.ShardDurableLSN(1), w.PersistedCommittedLSN(1))
			}
		})
	})

	t.Run("in_flight_auto_commit", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fs := newCkptFaultFS(8902)
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
			w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
			if err != nil {
				t.Fatal(err)
			}
			defer w.Close()

			rec := wal.Record{Type: wal.RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("r1")}
			if _, err := w.AppendSync(rec); err != nil {
				t.Fatal(err)
			}
			if err := w.PersistCommittedLSN(1, 1); err != nil {
				t.Fatal(err)
			}
			st1, ok := w.ShardState(1)
			if !ok || st1.DurableLSN != 1 {
				t.Fatalf("ShardState(1) = (%+v, %v), want DurableLSN=1", st1, ok)
			}

			// Pause leadFlushLocked inside Fdatasync after pendingAutoCommits has been
			// drained into the in-flight batch's dirtyCommits, before committed is updated.
			fs.mu.Lock()
			fs.blockFdatasync = "wal-*"
			fs.inFdatasync = make(chan struct{})
			fs.releaseFdatasync = make(chan struct{})
			fs.blockedOnce = false
			fs.mu.Unlock()

			rec.Payload = []byte("r2")
			sa, err := w.AppendStagedAutoCommit(rec, true)
			if err != nil {
				t.Fatal(err)
			}
			waitErr := make(chan error, 1)
			go func() { waitErr <- w.WaitDurable(sa) }()

			<-fs.inFdatasync

			// Start AppendShardTruncate(1) while the auto-commit batch is in flight.
			// synctest.Wait confirms it is durably parked in w.leaderCond.Wait()
			// rather than returning early or running after Fdatasync.
			truncErr := make(chan error, 1)
			go func() { truncErr <- w.AppendShardTruncate(1, 1, 1, st1.PrefixHash) }()
			synctest.Wait()
			select {
			case err := <-truncErr:
				t.Fatalf("AppendShardTruncate returned before in-flight flush completed: %v", err)
			default:
			}

			close(fs.releaseFdatasync)

			if err := <-waitErr; err != nil {
				t.Fatalf("WaitDurable(2): %v", err)
			}
			if err := <-truncErr; !errors.Is(err, wal.ErrTruncateBelowCommitted) {
				t.Fatalf("AppendShardTruncate(1) during in-flight auto-commit: err = %v, want ErrTruncateBelowCommitted", err)
			}
			if w.ShardDurableLSN(1) != 2 || w.PersistedCommittedLSN(1) != 2 {
				t.Fatalf("post-race state: durable=%d persisted=%d, want 2/2", w.ShardDurableLSN(1), w.PersistedCommittedLSN(1))
			}
		})
	})
}

func TestReclaimGuardedProtectsFirstEverShardReset(t *testing.T) {
	t.Run("nil_expected_map_gen_0_to_1", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(9101))
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = w.Close() }()

		for i := 1; i <= 50; i++ {
			if _, err := w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 1,
				Term:    1,
				Payload: []byte(fmt.Sprintf("pre-%d", i)),
			}); err != nil {
				t.Fatalf("append pre %d: %v", i, err)
			}
		}

		// Before any shard has been reset, ShardResetGens returns nil.
		expectedGens := w.ShardResetGens()
		if expectedGens != nil {
			t.Fatalf("ShardResetGens() before first reset = %v, want nil", expectedGens)
		}

		// Shard 1 undergoes its first-ever reset (gen 0 -> 1) and writes new
		// post-reset records 11..15 into segment 1 before sealing.
		if err := w.AppendShardReset(1, 2, 10, 0xCAFE); err != nil {
			t.Fatalf("AppendShardReset(1): %v", err)
		}
		for i := 11; i <= 15; i++ {
			if _, err := w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 1,
				Term:    2,
				Payload: []byte(fmt.Sprintf("post-%d", i)),
			}); err != nil {
				t.Fatalf("append post %d: %v", i, err)
			}
		}
		if err := w.SealActiveSegment(); err != nil {
			t.Fatalf("SealActiveSegment: %v", err)
		}
		if _, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 2,
			Term:    1,
			Payload: []byte("seg2"),
		}); err != nil {
			t.Fatalf("append seg2: %v", err)
		}

		// ReclaimGuarded with stale pre-reset cutoff (51) and nil expectedGens
		// MUST refuse to delete segment 1 containing RecShardReset + post-reset records.
		reclaimed, err := w.ReclaimGuarded(func(sid uint32) uint64 {
			if sid == 1 {
				return 51
			}
			return math.MaxUint64
		}, 0, expectedGens)
		if err != nil {
			t.Fatalf("ReclaimGuarded(stale nil): %v", err)
		}
		if reclaimed != 0 {
			t.Fatalf("ReclaimGuarded(stale nil) reclaimed %d segments, want 0", reclaimed)
		}

		var gotLSNs []uint64
		if err := w.ReplayShard(1, 0, func(rec wal.Record) error {
			gotLSNs = append(gotLSNs, rec.LSN)
			return nil
		}); err != nil {
			t.Fatalf("ReplayShard(1): %v", err)
		}
		wantLSNs := []uint64{11, 12, 13, 14, 15}
		if len(gotLSNs) != len(wantLSNs) {
			t.Fatalf("replayed post-reset LSNs = %v, want %v", gotLSNs, wantLSNs)
		}
		for i := range wantLSNs {
			if gotLSNs[i] != wantLSNs[i] {
				t.Fatalf("replayed post-reset LSNs = %v, want %v", gotLSNs, wantLSNs)
			}
		}

		// Once the caller re-snapshots ShardResetGens (gen=1), ReclaimGuarded
		// with a valid post-reset cutoff (16) reclaims segment 1.
		freshGens := w.ShardResetGens()
		reclaimed, err = w.ReclaimGuarded(func(sid uint32) uint64 {
			if sid == 1 {
				return 16
			}
			return math.MaxUint64
		}, 0, freshGens)
		if err != nil {
			t.Fatalf("ReclaimGuarded(fresh): %v", err)
		}
		if reclaimed != 1 {
			t.Fatalf("ReclaimGuarded(fresh) reclaimed %d segments, want 1", reclaimed)
		}
	})

	t.Run("non_nil_map_missing_key_gen_0_to_1", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(9102))
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = w.Close() }()

		for i := 1; i <= 50; i++ {
			if _, err := w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 1,
				Term:    1,
				Payload: []byte(fmt.Sprintf("s1-pre-%d", i)),
			}); err != nil {
				t.Fatalf("append s1 %d: %v", i, err)
			}
		}
		for i := 1; i <= 5; i++ {
			if _, err := w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 2,
				Term:    1,
				Payload: []byte(fmt.Sprintf("s2-pre-%d", i)),
			}); err != nil {
				t.Fatalf("append s2 %d: %v", i, err)
			}
		}

		// Reset shard 2 first so ShardResetGens() is non-nil ({2: 1}) while
		// omitting shard 1 (which is still at generation 0).
		if err := w.AppendShardReset(2, 2, 1, 0x1111); err != nil {
			t.Fatalf("AppendShardReset(2): %v", err)
		}
		expectedGens := w.ShardResetGens()
		if expectedGens == nil || expectedGens[2] != 1 {
			t.Fatalf("ShardResetGens() = %v, want non-nil with shard 2 gen 1", expectedGens)
		}
		if _, ok := expectedGens[1]; ok {
			t.Fatalf("expected shard 1 to be omitted at gen 0, got %v", expectedGens)
		}

		// Now shard 1 undergoes its first-ever reset (0 -> 1) and writes
		// post-reset records 11..15 before segment 1 is sealed.
		if err := w.AppendShardReset(1, 2, 10, 0xBEEF); err != nil {
			t.Fatalf("AppendShardReset(1): %v", err)
		}
		for i := 11; i <= 15; i++ {
			if _, err := w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 1,
				Term:    2,
				Payload: []byte(fmt.Sprintf("s1-post-%d", i)),
			}); err != nil {
				t.Fatalf("append s1 post %d: %v", i, err)
			}
		}
		if err := w.SealActiveSegment(); err != nil {
			t.Fatalf("SealActiveSegment: %v", err)
		}
		if _, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 2,
			Term:    2,
			Payload: []byte("seg2"),
		}); err != nil {
			t.Fatalf("append seg2: %v", err)
		}

		// ReclaimGuarded with stale expectedGens ({2: 1}, missing shard 1) MUST
		// catch shard 1's 0 -> 1 transition and keep segment 1 pinned.
		reclaimed, err := w.ReclaimGuarded(func(sid uint32) uint64 {
			if sid == 1 {
				return 51
			}
			return math.MaxUint64
		}, 0, expectedGens)
		if err != nil {
			t.Fatalf("ReclaimGuarded(stale map): %v", err)
		}
		if reclaimed != 0 {
			t.Fatalf("ReclaimGuarded(stale map) reclaimed %d segments, want 0", reclaimed)
		}

		var gotLSNs []uint64
		if err := w.ReplayShard(1, 0, func(rec wal.Record) error {
			gotLSNs = append(gotLSNs, rec.LSN)
			return nil
		}); err != nil {
			t.Fatalf("ReplayShard(1): %v", err)
		}
		if len(gotLSNs) != 5 || gotLSNs[0] != 11 || gotLSNs[4] != 15 {
			t.Fatalf("replayed post-reset LSNs = %v, want [11 12 13 14 15]", gotLSNs)
		}

		freshGens := w.ShardResetGens()
		reclaimed, err = w.ReclaimGuarded(func(sid uint32) uint64 {
			if sid == 1 {
				return 16
			}
			return math.MaxUint64
		}, 0, freshGens)
		if err != nil {
			t.Fatalf("ReclaimGuarded(fresh map): %v", err)
		}
		if reclaimed != 1 {
			t.Fatalf("ReclaimGuarded(fresh map) reclaimed %d segments, want 1", reclaimed)
		}
	})
}

func TestForgetThenResetLowerLSNTwoCrashDoesNotResurrectForgotten(t *testing.T) {
	t.Run("forget_100_reset_20_two_crash_sequence", func(t *testing.T) {
		fs := newCkptFaultFS(9201)
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		for i := 1; i <= 100; i++ {
			if _, err := w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 1,
				Term:    1,
				Payload: []byte(fmt.Sprintf("pre-%d", i)),
			}); err != nil {
				t.Fatalf("append %d: %v", i, err)
			}
		}
		if err := w.PersistCommittedLSN(1, 100); err != nil {
			t.Fatalf("PersistCommittedLSN(100): %v", err)
		}
		if err := w.SetCheckpoint(1, 50); err != nil {
			t.Fatalf("SetCheckpoint(50): %v", err)
		}
		if err := w.ForgetShard(1); err != nil {
			t.Fatalf("ForgetShard(1): %v", err)
		}
		if !w.IsShardForgotten(1) {
			t.Fatalf("expected shard 1 to be forgotten")
		}

		// Simulate crash #1 right after RecShardReset(20) Fdatasyncs to the WAL
		// segment, before any post-reset wal.ckpt rewrite could occur.
		fs.mu.Lock()
		fs.onAfterFdatasync = func(name string) {
			if strings.HasPrefix(name, "wal-") {
				fs.mu.Lock()
				fs.failOpen = "wal.ckpt.tmp"
				fs.mu.Unlock()
			}
		}
		fs.mu.Unlock()

		// AppendShardReset clears forgotten in wal.ckpt BEFORE persisting
		// RecShardReset(20); with the WAL preserving R=50 and P=100 across
		// ForgetShard, the post-reset wal.ckpt clamp hits the injected crash
		// failure on wal.ckpt.tmp right after RecShardReset(20) Fdatasyncs.
		if err := w.AppendShardReset(1, 2, 20, 0xBEEF); err == nil {
			t.Fatalf("expected injected wal.ckpt.tmp failure during post-reset clamp after RecShardReset(20)")
		}

		// Crash #1: power loss & reopen.
		fs.mu.Lock()
		fs.onAfterFdatasync = nil
		fs.failOpen = ""
		fs.mu.Unlock()
		fs.SimFS.Crash(sim.PowerLossDropAll)
		_ = w.Close()

		w2, err := wal.Open(fs.SimFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("reopen #1: %v", err)
		}
		if w2.IsShardForgotten(1) {
			t.Fatalf("after crash #1: shard 1 forgotten marker resurrected")
		}
		if got := w2.ShardDurableLSN(1); got != 20 {
			t.Fatalf("after crash #1: ShardDurableLSN(1) = %d, want 20", got)
		}

		// Write LSNs 21..50 (all <= old forgotten LSN 100) and record commit 50,
		// piggybacked onto a subsequent WAL batch without rewriting wal.ckpt.
		for i := 21; i <= 50; i++ {
			lsn, err := w2.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 1,
				Term:    2,
				Payload: []byte(fmt.Sprintf("post-%d", i)),
			})
			if err != nil {
				t.Fatalf("append post %d: %v", i, err)
			}
			if lsn != uint64(i) {
				t.Fatalf("append post got LSN %d, want %d", lsn, i)
			}
		}
		w2.RecordCommittedLSN(1, 50)
		// Piggyback committed LSN 50 onto a shard 2 batch (zero wal.ckpt rewrites).
		if _, err := w2.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 2,
			Term:    1,
			Payload: []byte("piggyback"),
		}); err != nil {
			t.Fatalf("append shard 2 piggyback: %v", err)
		}
		if got := w2.PersistedCommittedLSN(1); got != 50 {
			t.Fatalf("before crash #2: PersistedCommittedLSN(1) = %d, want 50", got)
		}

		// Crash #2: power loss & reopen while shard 1 LSN (50) <= old forgotten LSN (100).
		fs.SimFS.Crash(sim.PowerLossDropAll)
		_ = w2.Close()

		w3, err := wal.Open(fs.SimFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("reopen #2: %v", err)
		}
		defer func() { _ = w3.Close() }()

		if w3.IsShardForgotten(1) {
			t.Fatalf("after crash #2: shard 1 forgotten marker resurrected")
		}
		if got := w3.CommittedLSN(1); got != 50 {
			t.Fatalf("after crash #2: CommittedLSN(1) = %d, want 50", got)
		}
		if got := w3.PersistedCommittedLSN(1); got != 50 {
			t.Fatalf("after crash #2: PersistedCommittedLSN(1) = %d, want 50", got)
		}
		if got := w3.ShardDurableLSN(1); got != 50 {
			t.Fatalf("after crash #2: ShardDurableLSN(1) = %d, want 50", got)
		}
	})

	t.Run("forget_with_unflushed_staged_lsn", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(9202))
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		w, err := wal.Open(
			fs,
			wal.WithClock(clk),
			wal.WithPerShardLSN(true),
			wal.WithWALDelay(10*time.Second),
		)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		for i := 1; i <= 10; i++ {
			if _, err := w.AppendSync(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 1,
				Term:    1,
				Payload: []byte(fmt.Sprintf("durable-%d", i)),
			}); err != nil {
				t.Fatalf("AppendSync %d: %v", i, err)
			}
		}

		// Stage LSN 11 under T_wal > 0 without flushing yet.
		sa, err := w.AppendStaged(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: []byte("staged-11"),
		}, false)
		if err != nil {
			t.Fatalf("AppendStaged(11): %v", err)
		}
		if sa.LSN != 11 {
			t.Fatalf("staged LSN = %d, want 11", sa.LSN)
		}
		if got := w.ShardDurableLSN(1); got != 10 {
			t.Fatalf("ShardDurableLSN(1) before ForgetShard = %d, want 10", got)
		}
		if got := w.ShardStagedLSN(1); got != 11 {
			t.Fatalf("ShardStagedLSN(1) before ForgetShard = %d, want 11", got)
		}

		// ForgetShard must flush shard 1's staged record before writing wal.ckpt
		// so wal.ckpt never records an unflushed LSN above durable disk state.
		if err := w.ForgetShard(1); err != nil {
			t.Fatalf("ForgetShard(1): %v", err)
		}
		if got := w.ShardDurableLSN(1); got != 11 {
			t.Fatalf("ShardDurableLSN(1) after ForgetShard = %d, want 11", got)
		}

		// Crash #1 & reopen: shard 1 stays forgotten at durable LSN 11.
		fs.Crash(sim.PowerLossDropAll)
		_ = w.Close()

		w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("reopen #1: %v", err)
		}
		if !w2.IsShardForgotten(1) {
			t.Fatalf("after crash #1: shard 1 should remain forgotten")
		}
		if got := w2.ShardDurableLSN(1); got != 11 {
			t.Fatalf("after crash #1: ShardDurableLSN(1) = %d, want 11", got)
		}

		// Remount shard 1 via a normal Append (assigns LSN 12 > 11), piggyback
		// committed LSN 12 onto shard 2 without rewriting wal.ckpt, then crash #2.
		lsn, err := w2.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    2,
			Payload: []byte("remount-12"),
		})
		if err != nil {
			t.Fatalf("remount Append: %v", err)
		}
		if lsn != 12 {
			t.Fatalf("remount Append LSN = %d, want 12", lsn)
		}
		w2.RecordCommittedLSN(1, 12)
		if _, err := w2.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 2,
			Term:    1,
			Payload: []byte("piggyback-12"),
		}); err != nil {
			t.Fatalf("piggyback Append: %v", err)
		}
		if got := w2.PersistedCommittedLSN(1); got != 12 {
			t.Fatalf("before crash #2: PersistedCommittedLSN(1) = %d, want 12", got)
		}

		fs.Crash(sim.PowerLossDropAll)
		_ = w2.Close()

		w3, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("reopen #2: %v", err)
		}
		defer func() { _ = w3.Close() }()

		if w3.IsShardForgotten(1) {
			t.Fatalf("after crash #2: shard 1 forgotten marker resurrected")
		}
		if got := w3.CommittedLSN(1); got != 12 {
			t.Fatalf("after crash #2: CommittedLSN(1) = %d, want 12", got)
		}
		if got := w3.PersistedCommittedLSN(1); got != 12 {
			t.Fatalf("after crash #2: PersistedCommittedLSN(1) = %d, want 12", got)
		}
	})
}
