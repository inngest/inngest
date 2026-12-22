package wal

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

type wave4EventFS struct {
	*sim.SimFS
	mu            sync.Mutex
	events        []string
	failSyncDirAt int
	syncDirCalls  int
	onOpen        func(name string)
	onPwrite      func(name string, off int64, n int)
	onFdatasync   func(name string) error
	onRemove      func(name string) error
}

func (f *wave4EventFS) record(ev string) {
	f.mu.Lock()
	f.events = append(f.events, ev)
	f.mu.Unlock()
}

func (f *wave4EventFS) snapshotEvents() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.events))
	copy(out, f.events)
	return out
}

func (f *wave4EventFS) Open(name string) (sys.File, error) {
	if f.onOpen != nil {
		f.onOpen(name)
	}
	inner, err := f.SimFS.Open(name)
	if err != nil {
		return nil, err
	}
	return &wave4EventFile{File: inner, fs: f, name: name}, nil
}

func (f *wave4EventFS) Remove(name string) error {
	f.record("remove:" + name)
	if f.onRemove != nil {
		if err := f.onRemove(name); err != nil {
			return err
		}
	}
	return f.SimFS.Remove(name)
}

func (f *wave4EventFS) SyncDir() error {
	f.mu.Lock()
	f.syncDirCalls++
	callNum := f.syncDirCalls
	failAt := f.failSyncDirAt
	f.events = append(f.events, "syncdir")
	f.mu.Unlock()
	if failAt > 0 && callNum == failAt {
		return sim.ErrInjectedIO
	}
	return f.SimFS.SyncDir()
}

type wave4EventFile struct {
	sys.File
	fs   *wave4EventFS
	name string
}

func (f *wave4EventFile) Pwrite(p []byte, off int64) (int, error) {
	f.fs.record(fmt.Sprintf("pwrite:%s:%d:%d", f.name, off, len(p)))
	if f.fs.onPwrite != nil {
		f.fs.onPwrite(f.name, off, len(p))
	}
	return f.File.Pwrite(p, off)
}

func (f *wave4EventFile) Fdatasync() error {
	f.fs.record("fdatasync:" + f.name)
	if f.fs.onFdatasync != nil {
		if err := f.fs.onFdatasync(f.name); err != nil {
			return err
		}
	}
	return f.File.Fdatasync()
}

// TestWave4P0_ReclaimSyncsDirPerRemovedSegment verifies P0-1: Reclaim calls
// SyncDir after EACH removed segment so POSIX unlink reordering on power loss
// cannot remove segment k+1 while leaving segment k on disk (creating a gap).
func TestWave4P0_ReclaimSyncsDirPerRemovedSegment(t *testing.T) {
	t.Run("interleaved_remove_syncdir", func(t *testing.T) {
		fs := &wave4EventFS{SimFS: sim.NewSimFS(sim.NewRand(4001))}
		clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))
		w, err := Open(fs, WithClock(clk), WithPerShardLSN(true), WithSegmentBytes(512), WithLZ4(false))
		require.NoError(t, err)
		defer func() { _ = w.Close() }()

		for i := 0; w.Stats().SealedSegments < 3; i++ {
			_, err := w.AppendSync(Record{
				Type:    RecSaveStep,
				ShardID: 1,
				Term:    1,
				Payload: bytes.Repeat([]byte("a"), 300),
			})
			require.NoError(t, err)
		}
		ckpt := w.ShardDurableLSN(1) + 1
		require.NoError(t, w.SetCheckpoint(1, ckpt))

		fs.mu.Lock()
		fs.events = nil
		fs.mu.Unlock()

		n, err := w.Reclaim(func(uint32) uint64 { return ckpt }, 0)
		require.NoError(t, err)
		require.GreaterOrEqual(t, n, 3)

		var rel []string
		for _, ev := range fs.snapshotEvents() {
			if strings.HasPrefix(ev, "remove:") || ev == "syncdir" {
				rel = append(rel, ev)
			}
		}
		require.Len(t, rel, n*2)
		for i := 0; i < n; i++ {
			require.Equal(t, "remove:"+segmentFilename(uint64(i+1)), rel[2*i])
			require.Equal(t, "syncdir", rel[2*i+1])
		}
	})

	t.Run("syncdir_failure_after_seg1_stops_before_removing_seg2", func(t *testing.T) {
		fs := &wave4EventFS{SimFS: sim.NewSimFS(sim.NewRand(4002))}
		clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))
		w, err := Open(fs, WithClock(clk), WithPerShardLSN(true), WithSegmentBytes(512), WithLZ4(false))
		require.NoError(t, err)

		for w.Stats().SealedSegments < 3 {
			_, err := w.AppendSync(Record{
				Type:    RecSaveStep,
				ShardID: 1,
				Term:    1,
				Payload: bytes.Repeat([]byte("b"), 300),
			})
			require.NoError(t, err)
		}
		ckpt := w.ShardDurableLSN(1) + 1
		require.NoError(t, w.SetCheckpoint(1, ckpt))

		fs.mu.Lock()
		fs.events = nil
		fs.syncDirCalls = 0
		fs.failSyncDirAt = 1
		fs.mu.Unlock()

		n, err := w.Reclaim(func(uint32) uint64 { return ckpt }, 0)
		require.ErrorIs(t, err, ErrWALHalted)
		require.Equal(t, 1, n)
		require.True(t, w.Halted())
		_ = w.Close()

		// Only segment 1 may have been removed; segment 2 must NEVER be unlinked
		// after SyncDir(seg1) failed.
		for _, ev := range fs.snapshotEvents() {
			require.NotEqual(t, "remove:"+segmentFilename(2), ev)
		}

		// Reopen must succeed with contiguous remaining segments [2, 3, ...].
		fs.mu.Lock()
		fs.failSyncDirAt = 0
		fs.mu.Unlock()
		w2, err := Open(fs.SimFS, WithClock(clk), WithPerShardLSN(true))
		require.NoError(t, err)
		defer func() { _ = w2.Close() }()
		require.GreaterOrEqual(t, w2.Stats().Segments, 3)
	})
}

// TestWave4P0_OpenRejectsMiddleSegmentGapEvenForNewShard verifies P0-2: Open
// enforces strict segment ID contiguity across surviving segments so losing a
// middle segment that only contained newly-appearing shard(s) always fails
// closed with ErrCorruptSegment.
func TestWave4P0_OpenRejectsMiddleSegmentGapEvenForNewShard(t *testing.T) {
	for _, perShard := range []bool{false, true} {
		t.Run(fmt.Sprintf("per_shard=%v", perShard), func(t *testing.T) {
			fs := sim.NewSimFS(sim.NewRand(4010))
			clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))
			opts := []Option{WithClock(clk), WithPerShardLSN(perShard), WithLZ4(false)}

			w, err := Open(fs, opts...)
			require.NoError(t, err)

			// Segment 1: only shard 1.
			_, err = w.AppendSync(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("s1-1")})
			require.NoError(t, err)
			require.NoError(t, w.SealActiveSegment())

			// Segment 2: ONLY brand-new shard 99 (shard 1 does NOT appear here).
			_, err = w.AppendSync(Record{Type: RecSaveStep, ShardID: 99, Term: 1, Payload: []byte("s99-only")})
			require.NoError(t, err)
			require.NoError(t, w.SealActiveSegment())

			// Segment 3: only shard 1 (shard 1's state matches end of segment 1!).
			_, err = w.AppendSync(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("s1-2")})
			require.NoError(t, err)
			require.NoError(t, w.Close())

			require.NoError(t, fs.Remove(segmentFilename(2)))
			require.NoError(t, fs.SyncDir())

			_, err = Open(fs, opts...)
			require.ErrorIs(t, err, ErrCorruptSegment)
		})
	}
}

// TestWave4P0_OpenStripesRecoversFromFreshInitCrash verifies P0-3: OpenStripes
// safely recovers from a crash during fresh initialization (with empty initial
// segment 1 files and/or wal-stripes.tmp) while still failing closed with
// ErrCorruptSegment if any pre-existing file has data, States, segID > 1,
// wal.ckpt, bad CRC, or an unexpected stripe index.
func TestWave4P0_OpenStripesRecoversFromFreshInitCrash(t *testing.T) {
	t.Run("recovers_from_crash_before_manifest_rename_and_cleans_tmp", func(t *testing.T) {
		fs := &stripeFaultStore{SimFS: sim.NewSimFS(sim.NewRand(4020)), failRename: true}
		_, _, err := OpenStripes(fs, 3, WithPerShardLSN(true))
		require.ErrorIs(t, err, sim.ErrInjectedIO)
		require.Zero(t, fs.Stats().OpenHandles)

		// Leave wal-stripes.tmp and all 3 empty initial segments durable on disk.
		require.NoError(t, fs.SyncDir())
		fs.failRename = false

		logs, layout, err := OpenStripes(fs, 3, WithPerShardLSN(true))
		require.NoError(t, err)
		require.NoError(t, layout.Bind(1))
		require.NoError(t, layout.Bind(2))
		appendStripeRecord(t, logs[layout.Stripe(1)], 1)
		appendStripeRecord(t, logs[layout.Stripe(2)], 2)
		require.NoError(t, layout.Close())

		names, err := fs.List()
		require.NoError(t, err)
		require.NotContains(t, names, stripeTmp)
		require.Contains(t, names, stripeManifest)

		reopened, layout2, err := OpenStripes(fs, 3, WithPerShardLSN(true))
		require.NoError(t, err)
		defer func() { _ = layout2.Close() }()
		require.Equal(t, uint64(1), reopened[layout2.Stripe(1)].ShardDurableLSN(1))
		require.Equal(t, uint64(1), reopened[layout2.Stripe(2)].ShardDurableLSN(2))
	})

	t.Run("recovers_from_partial_stripe_creation_crash", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(4021))
		// Pre-create ONLY stripe 0's empty initial segment (simulating crash after stripe 0).
		hdr := encodeSegmentHeader(segmentHeader{
			Version:    segmentVersion,
			Flags:      segmentFlagPerShardLSN,
			SegmentID:  1,
			CreatedSec: 1_700_000_000,
			BaseLSN:    0,
			SealNonce:  0x1234,
		})
		f, err := fs.Open(stripePrefix(0) + segmentFilename(1))
		require.NoError(t, err)
		_, err = f.Pwrite(hdr, 0)
		require.NoError(t, err)
		require.NoError(t, f.Fdatasync())
		require.NoError(t, f.Close())
		require.NoError(t, fs.SyncDir())

		logs, layout, err := OpenStripes(fs, 2, WithPerShardLSN(true))
		require.NoError(t, err)
		require.NoError(t, layout.Bind(1))
		appendStripeRecord(t, logs[layout.Stripe(1)], 1)
		require.NoError(t, layout.Close())
	})

	t.Run("recovers_from_partial_initial_header_orphan", func(t *testing.T) {
		for _, partialSize := range []int{0, 16, SegmentHeaderSize} {
			fs := sim.NewSimFS(sim.NewRand(4023))
			f, err := fs.Open(stripePrefix(0) + segmentFilename(1))
			require.NoError(t, err)
			if partialSize > 0 {
				_, err = f.Pwrite(bytes.Repeat([]byte{0xFF}, partialSize), 0)
				require.NoError(t, err)
			}
			require.NoError(t, f.Close())
			require.NoError(t, fs.SyncDir())

			logs, layout, err := OpenStripes(fs, 2, WithPerShardLSN(true))
			require.NoError(t, err, "partialSize=%d", partialSize)
			require.NoError(t, layout.Bind(1))
			appendStripeRecord(t, logs[layout.Stripe(1)], 1)
			require.NoError(t, layout.Close())
		}
	})

	for _, tc := range []string{"data_records", "non_empty_states", "seg_id_gt_1", "ckpt_present", "unexpected_stripe", "corrupt_header_with_data", "unsupported_header_version"} {
		t.Run("fails_closed_"+tc, func(t *testing.T) {
			fs := sim.NewSimFS(sim.NewRand(4022))
			switch tc {
			case "data_records":
				logs, layout, err := OpenStripes(fs, 2, WithPerShardLSN(true))
				require.NoError(t, err)
				require.NoError(t, layout.Bind(1))
				appendStripeRecord(t, logs[0], 1)
				require.NoError(t, layout.Close())
				require.NoError(t, fs.Remove(stripeManifest))
			case "non_empty_states":
				hdr := encodeSegmentHeader(segmentHeader{
					Version:    segmentVersion,
					Flags:      segmentFlagPerShardLSN,
					SegmentID:  1,
					CreatedSec: 1_700_000_000,
					BaseLSN:    1,
					SealNonce:  0x1234,
					States:     []ShardState{{ShardID: 1, LastTerm: 1, DurableLSN: 1, PrefixHash: 0xAA}},
				})
				f, err := fs.Open(stripePrefix(0) + segmentFilename(1))
				require.NoError(t, err)
				_, err = f.Pwrite(hdr, 0)
				require.NoError(t, err)
				require.NoError(t, f.Close())
			case "seg_id_gt_1":
				hdr := encodeSegmentHeader(segmentHeader{
					Version:    segmentVersion,
					SegmentID:  2,
					CreatedSec: 1_700_000_000,
				})
				f, err := fs.Open(stripePrefix(0) + segmentFilename(2))
				require.NoError(t, err)
				_, err = f.Pwrite(hdr, 0)
				require.NoError(t, err)
				require.NoError(t, f.Close())
			case "ckpt_present":
				f, err := fs.Open(stripePrefix(0) + checkpointFilename)
				require.NoError(t, err)
				_, err = f.Pwrite(encodeCheckpoint(nil), 0)
				require.NoError(t, err)
				require.NoError(t, f.Close())
			case "unexpected_stripe":
				hdr := encodeSegmentHeader(segmentHeader{
					Version:    segmentVersion,
					SegmentID:  1,
					CreatedSec: 1_700_000_000,
				})
				f, err := fs.Open(stripePrefix(2) + segmentFilename(1))
				require.NoError(t, err)
				_, err = f.Pwrite(hdr, 0)
				require.NoError(t, err)
				require.NoError(t, f.Close())
			case "corrupt_header_with_data":
				f, err := fs.Open(stripePrefix(0) + segmentFilename(1))
				require.NoError(t, err)
				_, err = f.Pwrite(bytes.Repeat([]byte{0xFF}, SegmentHeaderSize+16), 0)
				require.NoError(t, err)
				require.NoError(t, f.Close())
			case "unsupported_header_version":
				hdr := encodeSegmentHeader(segmentHeader{
					Version:    segmentVersion + 1,
					SegmentID:  1,
					CreatedSec: 1_700_000_000,
				})
				f, err := fs.Open(stripePrefix(0) + segmentFilename(1))
				require.NoError(t, err)
				_, err = f.Pwrite(hdr, 0)
				require.NoError(t, err)
				require.NoError(t, f.Close())
			}
			_, _, err := OpenStripes(fs, 2, WithPerShardLSN(true))
			require.ErrorIs(t, err, ErrCorruptSegment)
			require.Zero(t, fs.Stats().OpenHandles)
		})
	}
}

// TestWave4P1_CloseDoesNotDeadlockWithActiveReplayCursorCallingCheckpoint
// verifies P1-1: Close() drains activeReplays/flushing/reclaiming BEFORE
// acquiring w.ckptMu so an active replay cursor calling Checkpoint/SetCheckpoint/
// PersistCommittedLSN never AB-BA deadlocks with Close().
func TestWave4P1_CloseDoesNotDeadlockWithActiveReplayCursorCallingCheckpoint(t *testing.T) {
	t.Run("replay_cursor_calls_ckpt_methods_during_close", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(4030))
		clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))
		w, err := Open(fs, WithClock(clk), WithPerShardLSN(true))
		require.NoError(t, err)

		for i := 0; i < 3; i++ {
			_, err := w.AppendSync(Record{
				Type:    RecSaveStep,
				ShardID: 1,
				Term:    1,
				Payload: []byte("rec"),
			})
			require.NoError(t, err)
		}

		enteredReplay := make(chan struct{})
		closeStarted := make(chan struct{})
		replayDone := make(chan error, 1)
		closeDone := make(chan error, 1)

		go func() {
			first := true
			replayDone <- w.Replay(0, func(r Record) error {
				if first {
					first = false
					close(enteredReplay)
					<-closeStarted
					// Wait briefly until Close() has set w.closing and parked on activeReplays.
					for {
						w.mu.RLock()
						closing := w.closing
						w.mu.RUnlock()
						if closing {
							break
						}
						time.Sleep(time.Millisecond)
					}
					// Every ckptMu method must complete immediately without AB-BA deadlock.
					_ = w.Checkpoint(1)
					if err := w.SetCheckpoint(1, 2); !errors.Is(err, ErrWALClosed) {
						return fmt.Errorf("SetCheckpoint during Close = %v, want ErrWALClosed", err)
					}
					if err := w.PersistCommittedLSN(1, 1); !errors.Is(err, ErrWALClosed) {
						return fmt.Errorf("PersistCommittedLSN during Close = %v, want ErrWALClosed", err)
					}
					if err := w.ForgetShard(1); !errors.Is(err, ErrWALClosed) {
						return fmt.Errorf("ForgetShard during Close = %v, want ErrWALClosed", err)
					}
				}
				return nil
			})
		}()

		<-enteredReplay
		go func() {
			close(closeStarted)
			closeDone <- w.Close()
		}()

		select {
		case err := <-replayDone:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("deadlock: Replay did not complete while Close was waiting")
		}
		select {
		case err := <-closeDone:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("deadlock: Close did not complete after Replay finished")
		}
	})

	t.Run("ckptMu_holder_waiting_for_flush_does_not_deadlock_with_close", func(t *testing.T) {
		fs := &wave4EventFS{SimFS: sim.NewSimFS(sim.NewRand(4031))}
		clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))
		w, err := Open(fs, WithClock(clk), WithPerShardLSN(true), WithWALDelay(time.Hour))
		require.NoError(t, err)

		// Stage a buffered record (not flushed yet).
		_, err = w.Append(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("buffered")})
		require.NoError(t, err)

		inFlush := make(chan struct{})
		releaseFlush := make(chan struct{})
		var blockedOnce atomic.Bool
		fs.onFdatasync = func(name string) error {
			if strings.HasPrefix(name, "wal-") && blockedOnce.CompareAndSwap(false, true) {
				close(inFlush)
				<-releaseFlush
			}
			return nil
		}

		forgetDone := make(chan error, 1)
		go func() {
			// ForgetShard acquires ckptMu, then calls waitOrLeadFlushLocked.
			forgetDone <- w.ForgetShard(1)
		}()

		<-inFlush
		closeDone := make(chan error, 1)
		go func() {
			closeDone <- w.Close()
		}()

		for {
			w.mu.RLock()
			closing := w.closing
			w.mu.RUnlock()
			if closing {
				break
			}
			time.Sleep(time.Millisecond)
		}
		close(releaseFlush)

		select {
		case err := <-forgetDone:
			require.ErrorIs(t, err, ErrWALClosed)
		case <-time.After(5 * time.Second):
			t.Fatal("deadlock: ForgetShard did not return during Close")
		}
		select {
		case err := <-closeDone:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("deadlock: Close did not return after ForgetShard released ckptMu")
		}
	})
}

// TestWave4P1_OpenRedirtiesLastSealedSegmentForFsyncgate verifies P1-2: when
// the last segment on disk is sealed (isLast && sealedOK), Open re-dirties its
// footer/trailer range via Pwrite, calls Fdatasync, and calls SyncDir before
// closing the handle (closing Linux fsyncgate after a failed seal Fdatasync).
func TestWave4P1_OpenRedirtiesLastSealedSegmentForFsyncgate(t *testing.T) {
	for _, withReset := range []bool{false, true} {
		t.Run(fmt.Sprintf("with_reset=%v", withReset), func(t *testing.T) {
			fs := &wave4EventFS{SimFS: sim.NewSimFS(sim.NewRand(4040))}
			clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))
			opts := []Option{WithClock(clk), WithPerShardLSN(true), WithLZ4(false)}

			w, err := Open(fs, opts...)
			require.NoError(t, err)
			_, err = w.AppendSync(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("r1")})
			require.NoError(t, err)
			if withReset {
				require.NoError(t, w.AppendShardReset(1, 2, 1, 0xCAFE))
				_, err = w.AppendSync(Record{Type: RecSaveStep, ShardID: 1, Term: 2, Payload: []byte("r2")})
				require.NoError(t, err)
			}
			require.NoError(t, w.SealActiveSegment())
			require.NoError(t, w.Close())

			// Remove newly rotated empty segment 2 so sealed segment 1 is last.
			require.NoError(t, fs.Remove(segmentFilename(2)))
			require.NoError(t, fs.SyncDir())

			fs.mu.Lock()
			fs.events = nil
			fs.mu.Unlock()

			w2, err := Open(fs, opts...)
			require.NoError(t, err)
			require.NoError(t, w2.Close())

			events := fs.snapshotEvents()
			pwriteIdx, fdatasyncIdx, syncDirIdx := -1, -1, -1
			for i, ev := range events {
				if pwriteIdx < 0 && strings.HasPrefix(ev, "pwrite:"+segmentFilename(1)+":") {
					pwriteIdx = i
				}
				if fdatasyncIdx < 0 && ev == "fdatasync:"+segmentFilename(1) {
					fdatasyncIdx = i
				}
				if fdatasyncIdx >= 0 && syncDirIdx < 0 && ev == "syncdir" {
					syncDirIdx = i
				}
			}
			require.GreaterOrEqual(t, pwriteIdx, 0, "expected redirty Pwrite on last sealed segment; events=%v", events)
			require.Greater(t, fdatasyncIdx, pwriteIdx, "expected Fdatasync after redirty Pwrite; events=%v", events)
			require.Greater(t, syncDirIdx, fdatasyncIdx, "expected SyncDir after Fdatasync; events=%v", events)

			// If Fdatasync fails during Open on the last sealed segment, Open must fail closed.
			fs.onFdatasync = func(name string) error {
				if name == segmentFilename(1) {
					return sim.ErrInjectedIO
				}
				return nil
			}
			_, err = Open(fs, opts...)
			require.ErrorIs(t, err, sim.ErrInjectedIO)
		})
	}
}

// TestWave4P1_OpenSyncsDirAfterLoadingCheckpoint verifies P1-3: Open calls
// SyncDir after loading wal.ckpt (even when zero segment files exist), so an
// unsynced rename of wal.ckpt is made durable before Open returns.
func TestWave4P1_OpenSyncsDirAfterLoadingCheckpoint(t *testing.T) {
	fs := &wave4EventFS{SimFS: sim.NewSimFS(sim.NewRand(4050))}
	clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))

	// Write wal.ckpt.tmp, Fdatasync, and Rename to wal.ckpt WITHOUT SyncDir.
	buf := encodeCheckpointV3(
		[]checkpointEntry{{ShardID: 1, LSN: 10}},
		[]checkpointEntry{{ShardID: 1, LSN: 9}},
		nil,
	)
	f, err := fs.SimFS.Open(checkpointTmpFilename)
	require.NoError(t, err)
	_, err = f.Pwrite(buf, 0)
	require.NoError(t, err)
	require.NoError(t, f.Fdatasync())
	require.NoError(t, f.Close())
	require.NoError(t, fs.SimFS.Rename(checkpointTmpFilename, checkpointFilename))

	fs.mu.Lock()
	fs.syncDirCalls = 0
	fs.mu.Unlock()

	w, err := Open(fs, WithClock(clk), WithPerShardLSN(true))
	require.NoError(t, err)
	require.Equal(t, uint64(10), w.Checkpoint(1))
	require.Equal(t, uint64(9), w.PersistedCommittedLSN(1))

	fs.mu.Lock()
	syncs := fs.syncDirCalls
	fs.mu.Unlock()
	require.GreaterOrEqual(t, syncs, 1, "Open must call SyncDir after loading wal.ckpt")
	require.NoError(t, w.Close())

	// Power loss after Open must preserve wal.ckpt because Open synced the dir.
	fs.SimFS.Crash(sim.PowerLossDropAll)
	w2, err := Open(fs.SimFS, WithClock(clk), WithPerShardLSN(true))
	require.NoError(t, err)
	defer func() { _ = w2.Close() }()
	require.Equal(t, uint64(10), w2.Checkpoint(1))
	require.Equal(t, uint64(9), w2.PersistedCommittedLSN(1))
}

// TestWave4P1_PersistCheckpointsDoesNotOverwritePostResetPersistedCommitted
// verifies P1-4:
//  1. Generic Append* methods reject RecShardReset with ErrInvalidRecord and
//     enforce ErrTruncateBelowCommitted for RecShardTruncate.
//  2. persistCheckpointsTraceLocked snapshots shardResetGen and refuses to
//     overwrite post-reset persistedCommitted when a concurrent reset/truncate
//     flushes while wal.ckpt disk I/O is in flight.
//  3. applyCheckpoint auto-unforgets a shard with a recovered RecShardReset
//     whose post-reset DurableLSN differs from the forgotten snapshot, while
//     keeping shards forgotten when ForgetShard occurred after reset.
func TestWave4P1_PersistCheckpointsDoesNotOverwritePostResetPersistedCommitted(t *testing.T) {
	t.Run("generic_append_rejects_reset_and_checks_truncate_commit", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(4060))
		clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))
		w, err := Open(fs, WithClock(clk), WithPerShardLSN(true))
		require.NoError(t, err)
		defer func() { _ = w.Close() }()

		var hashAt3 uint64
		for i := 1; i <= 5; i++ {
			_, err := w.AppendSync(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("d")})
			require.NoError(t, err)
			if i == 3 {
				st, _ := w.ShardState(1)
				hashAt3 = st.PrefixHash
			}
		}
		require.NoError(t, w.PersistCommittedLSN(1, 4))

		resetRec := Record{Type: RecShardReset, ShardID: 1, Term: 2, LSN: 0, PrefixHash: 0}
		_, err = w.Append(resetRec)
		require.ErrorIs(t, err, ErrInvalidRecord)
		_, err = w.AppendSync(resetRec)
		require.ErrorIs(t, err, ErrInvalidRecord)
		_, err = w.AppendStaged(resetRec, true)
		require.ErrorIs(t, err, ErrInvalidRecord)
		_, err = w.AppendBatch([]Record{resetRec, {Type: RecSaveStep, ShardID: 1, Term: 2, LSN: 1}})
		require.ErrorIs(t, err, ErrInvalidRecord)
		_, err = w.AppendBatchStaged([]Record{resetRec, {Type: RecSaveStep, ShardID: 1, Term: 2, LSN: 1}}, true)
		require.ErrorIs(t, err, ErrInvalidRecord)

		// RecShardTruncate below committed LSN 4 must fail with ErrTruncateBelowCommitted
		// across both single and batch staged paths.
		truncBelow := Record{Type: RecShardTruncate, ShardID: 1, Term: 1, LSN: 3, PrefixHash: hashAt3}
		_, err = w.AppendStaged(truncBelow, true)
		require.ErrorIs(t, err, ErrTruncateBelowCommitted)
		_, err = w.AppendBatchStaged([]Record{
			truncBelow,
			{Type: RecSaveStep, ShardID: 1, Term: 1, LSN: 4, Payload: []byte("rep")},
		}, true)
		require.ErrorIs(t, err, ErrTruncateBelowCommitted)
	})

	t.Run("persist_checkpoints_respects_concurrent_reset_gen", func(t *testing.T) {
		fs := &wave4EventFS{SimFS: sim.NewSimFS(sim.NewRand(4061))}
		clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))
		w, err := Open(fs, WithClock(clk), WithPerShardLSN(true))
		require.NoError(t, err)
		defer func() { _ = w.Close() }()

		for i := 1; i <= 10; i++ {
			_, err := w.AppendSync(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("pre")})
			require.NoError(t, err)
		}
		require.NoError(t, w.PersistCommittedLSN(1, 5))
		w.RecordCommittedLSN(1, 10)

		inCkptWrite := make(chan struct{})
		releaseCkptWrite := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseCkptWrite) }) }
		defer release()
		var paused atomic.Bool
		fs.onPwrite = func(name string, _ int64, _ int) {
			if name == checkpointTmpFilename && paused.CompareAndSwap(false, true) {
				close(inCkptWrite)
				<-releaseCkptWrite
			}
		}

		persistDone := make(chan error, 1)
		go func() {
			persistDone <- w.PersistCommittedAll()
		}()

		<-inCkptWrite
		// Concurrently flush a RecShardReset(newLSN=2) while wal.ckpt write is in flight.
		resetRec := Record{Type: RecShardReset, ShardID: 1, Term: 2, LSN: 2, PrefixHash: 0xBEEF}
		sa, err := w.appendStagedWithPrecomputed(&resetRec, true, false, false, true, nil, nil, 0, false, nil)
		require.NoError(t, err)
		require.NoError(t, w.WaitDurable(sa))
		require.Equal(t, uint64(2), w.PersistedCommittedLSN(1))
		require.Equal(t, uint64(1), w.ShardResetGen(1))

		release()
		require.NoError(t, <-persistDone)

		// Post-reset persistedCommitted MUST remain 2 (never overwritten with stale 10).
		require.Equal(t, uint64(2), w.PersistedCommittedLSN(1))
		require.Equal(t, uint64(2), w.CommittedLSN(1))
	})

	t.Run("apply_checkpoint_auto_unforgets_post_forget_reset", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(4062))
		clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))
		w, err := Open(fs, WithClock(clk), WithPerShardLSN(true))
		require.NoError(t, err)

		for i := 1; i <= 10; i++ {
			_, err := w.AppendSync(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("x")})
			require.NoError(t, err)
		}
		require.NoError(t, w.ForgetShard(1))
		require.True(t, w.IsShardForgotten(1))

		// Simulate a durable RecShardReset(newLSN=3) on disk while wal.ckpt still
		// carries forgotten[1]=10.
		resetRec := Record{Type: RecShardReset, ShardID: 1, Term: 2, LSN: 3, PrefixHash: 0x1234}
		sa, err := w.appendStagedWithPrecomputed(&resetRec, true, false, false, true, nil, nil, 0, false, nil)
		require.NoError(t, err)
		require.NoError(t, w.WaitDurable(sa))
		require.NoError(t, w.Close())

		w2, err := Open(fs, WithClock(clk), WithPerShardLSN(true))
		require.NoError(t, err)
		require.False(t, w2.IsShardForgotten(1), "shard reset after forget must auto-unforget on Open")
		require.Equal(t, uint64(3), w2.ShardDurableLSN(1))

		// Now ForgetShard AFTER the reset (durableLSN == forgottenAtLSN == 3)
		// must stay forgotten across reopen even while the reset segment remains.
		require.NoError(t, w2.ForgetShard(1))
		require.NoError(t, w2.Close())

		w3, err := Open(fs, WithClock(clk), WithPerShardLSN(true))
		require.NoError(t, err)
		defer func() { _ = w3.Close() }()
		require.True(t, w3.IsShardForgotten(1), "shard forgotten after reset must stay forgotten")
	})

	t.Run("apply_checkpoint_auto_unforgets_post_forget_truncate", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(4063))
		clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))
		w, err := Open(fs, WithClock(clk), WithPerShardLSN(true))
		require.NoError(t, err)

		var hashAt3 uint64
		for i := 1; i <= 10; i++ {
			_, err := w.AppendSync(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("t")})
			require.NoError(t, err)
			if i == 3 {
				st, _ := w.ShardState(1)
				hashAt3 = st.PrefixHash
			}
		}
		require.NoError(t, w.ForgetShard(1))
		require.True(t, w.IsShardForgotten(1))

		// AppendBatchStaged with RecShardTruncate(3) leaves wal.ckpt carrying forgotten[1]=10.
		sa, err := w.AppendBatchStaged([]Record{
			{Type: RecShardTruncate, ShardID: 1, Term: 1, LSN: 3, PrefixHash: hashAt3},
			{Type: RecSaveStep, ShardID: 1, Term: 1, LSN: 4, Payload: []byte("post-trunc")},
		}, true)
		require.NoError(t, err)
		require.NoError(t, w.WaitDurable(sa))
		require.False(t, w.IsShardForgotten(1))
		require.NoError(t, w.Close())

		w2, err := Open(fs, WithClock(clk), WithPerShardLSN(true))
		require.NoError(t, err)
		defer func() { _ = w2.Close() }()
		require.False(t, w2.IsShardForgotten(1), "RecShardTruncate after ForgetShard must auto-unforget on Open")
		require.Equal(t, uint64(4), w2.ShardDurableLSN(1))
	})
}

// TestWave4P1_GlobalLSNMidSegmentCorruptTruncateFailsClosed verifies P1-5:
// in global-LSN mode, corrupting a RecShardTruncate batch that is followed by a
// valid post-truncate batch (whose FirstLSN <= pre-truncate durableLSN) fails
// closed with ErrCorruptSegment rather than silently truncating both batches
// and resurrecting truncated records.
func TestWave4P1_GlobalLSNMidSegmentCorruptTruncateFailsClosed(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(4070))
	clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))
	opts := []Option{WithClock(clk), WithPerShardLSN(false), WithLZ4(false)}

	w, err := Open(fs, opts...)
	require.NoError(t, err)

	var hashAt5 uint64
	for i := 1; i <= 10; i++ {
		_, err := w.AppendSync(Record{
			Type:    RecKVOp,
			ShardID: 1,
			Term:    1,
			Payload: []byte(fmt.Sprintf("orig-%d", i)),
		})
		require.NoError(t, err)
		if i == 5 {
			st, _ := w.ShardState(1)
			hashAt5 = st.PrefixHash
		}
	}
	truncOff := w.active.writeOff
	require.NoError(t, w.AppendShardTruncate(1, 1, 5, hashAt5))

	lsn, err := w.AppendSync(Record{
		Type:    RecKVOp,
		ShardID: 1,
		Term:    1,
		Payload: []byte("post-truncate-6"),
	})
	require.NoError(t, err)
	require.Equal(t, uint64(6), lsn)
	require.NoError(t, w.Close())

	// Bit-rot the RecShardTruncate batch (at truncOff) while leaving the
	// following valid batch (LSN 6 <= pre-truncate durableLSN 10) intact.
	fs.InjectBitRot(segmentFilename(1), truncOff+BatchHeaderSize+4, 0xFF)

	_, err = Open(fs, opts...)
	require.ErrorIs(t, err, ErrCorruptSegment)
}

// TestWave4P1_PanicInOffLockFlushOrReclaimDoesNotDeadlockClose verifies P1-6:
// panics during off-lock I/O in leadFlushLocked, SealActiveSegment, or reclaim
// cleanly clear w.flushing / w.reclaiming, broadcast leaderCond, and halt the
// WAL so Close() never permanently deadlocks.
func TestWave4P1_PanicInOffLockFlushOrReclaimDoesNotDeadlockClose(t *testing.T) {
	closeWithTimeout := func(t *testing.T, w *WAL) {
		t.Helper()
		done := make(chan error, 1)
		go func() {
			done <- w.Close()
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("deadlock: Close() hung after panic in off-lock I/O")
		}
	}

	t.Run("panic_in_lead_flush", func(t *testing.T) {
		fs := &wave4EventFS{SimFS: sim.NewSimFS(sim.NewRand(4080))}
		clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))
		w, err := Open(fs, WithClock(clk), WithPerShardLSN(true))
		require.NoError(t, err)

		_, err = w.AppendSync(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("ok")})
		require.NoError(t, err)

		fs.onFdatasync = func(name string) error {
			if strings.HasPrefix(name, "wal-") {
				panic("injected flush panic")
			}
			return nil
		}

		panicked := false
		func() {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			_, _ = w.AppendSync(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("boom")})
		}()
		require.True(t, panicked)
		require.True(t, w.Halted())
		closeWithTimeout(t, w)
	})

	t.Run("panic_in_seal_active_segment", func(t *testing.T) {
		fs := &wave4EventFS{SimFS: sim.NewSimFS(sim.NewRand(4081))}
		clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))
		w, err := Open(fs, WithClock(clk), WithPerShardLSN(true))
		require.NoError(t, err)

		_, err = w.AppendSync(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("ok")})
		require.NoError(t, err)

		fs.onPwrite = func(name string, off int64, _ int) {
			if strings.HasPrefix(name, "wal-") && off > SegmentHeaderSize {
				panic("injected seal panic")
			}
		}

		panicked := false
		func() {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			_ = w.SealActiveSegment()
		}()
		require.True(t, panicked)
		require.True(t, w.Halted())
		closeWithTimeout(t, w)
	})

	t.Run("panic_in_reclaim", func(t *testing.T) {
		fs := &wave4EventFS{SimFS: sim.NewSimFS(sim.NewRand(4082))}
		clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))
		w, err := Open(fs, WithClock(clk), WithPerShardLSN(true), WithSegmentBytes(512), WithLZ4(false))
		require.NoError(t, err)

		for w.Stats().SealedSegments < 2 {
			_, err := w.AppendSync(Record{
				Type:    RecSaveStep,
				ShardID: 1,
				Term:    1,
				Payload: bytes.Repeat([]byte("r"), 300),
			})
			require.NoError(t, err)
		}
		ckpt := w.ShardDurableLSN(1) + 1
		require.NoError(t, w.SetCheckpoint(1, ckpt))

		fs.onRemove = func(name string) error {
			panic("injected remove panic")
		}

		panicked := false
		func() {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			_, _ = w.Reclaim(func(uint32) uint64 { return ckpt }, 0)
		}()
		require.True(t, panicked)
		require.True(t, w.Halted())
		require.GreaterOrEqual(t, w.Stats().SealedSegments, 2, "unremoved segments must be restored on panic")
		closeWithTimeout(t, w)
	})

	t.Run("panic_in_reclaim_ckpt_flush_releases_ckptMu", func(t *testing.T) {
		fs := &wave4EventFS{SimFS: sim.NewSimFS(sim.NewRand(4083))}
		clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))
		w, err := Open(fs, WithClock(clk), WithPerShardLSN(true), WithLZ4(false))
		require.NoError(t, err)

		_, err = w.AppendSync(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("p1")})
		require.NoError(t, err)
		w.RecordCommittedLSN(1, 1)
		// Piggyback committed[1]=1 into segment 1 without writing wal.ckpt.
		_, err = w.AppendSync(Record{Type: RecSaveStep, ShardID: 2, Term: 1, Payload: []byte("p2")})
		require.NoError(t, err)
		require.NoError(t, w.SealActiveSegment())

		// Inject a panic during reclaim's wal.ckpt.tmp flush.
		fs.onPwrite = func(name string, _ int64, _ int) {
			if name == checkpointTmpFilename {
				panic("injected reclaim ckpt panic")
			}
		}

		panicked := false
		func() {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			_, _ = w.Reclaim(func(uint32) uint64 { return 10 }, 0)
		}()
		require.True(t, panicked)
		closeWithTimeout(t, w)
	})
}

// TestWave4P1_CoordinatorForgetShardPreservesActivePinAndUnforgetBumpsResetGen
// verifies P1-7:
//  1. NodeWALCoordinator.ForgetShard preserves active PinShard pins (and pins
//     acquired after ForgetShard) until unpinned.
//  2. Un-forgetting a shard via durable flush, PersistCommittedLSN, or
//     SetCheckpoint increments w.shardResetGen[sid]++, and staging an unflushed
//     record does NOT clear w.forgotten prematurely.
func TestWave4P1_CoordinatorForgetShardPreservesActivePinAndUnforgetBumpsResetGen(t *testing.T) {
	t.Run("coordinator_forget_respects_active_pins", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(4090))
		clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))
		w, err := Open(fs, WithClock(clk), WithPerShardLSN(true), WithLZ4(false))
		require.NoError(t, err)
		defer func() { _ = w.Close() }()

		coord := NewNodeWALCoordinator(w, clk)
		coord.RegisterShard(1)
		coord.RegisterShard(2)

		_, err = w.AppendSync(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("s1")})
		require.NoError(t, err)
		_, err = w.AppendSync(Record{Type: RecSaveStep, ShardID: 2, Term: 1, Payload: []byte("s2")})
		require.NoError(t, err)
		require.NoError(t, w.SealActiveSegment())
		coord.UpdateCheckpoint(1, 2)

		// Pin shard 2 at LSN 1 BEFORE ForgetShard(2).
		unpin1 := coord.PinShard(2, 1)
		coord.ForgetShard(2)

		// Active pin must keep segment 1 pinned despite ForgetShard(2).
		n, err := coord.Reclaim(0)
		require.NoError(t, err)
		require.Equal(t, 0, n, "ForgetShard must not destroy active PinShard pin")

		// A second pin acquired AFTER ForgetShard must also hold until unpinned.
		unpin2 := coord.PinShard(2, 1)
		unpin1()
		n, err = coord.Reclaim(0)
		require.NoError(t, err)
		require.Equal(t, 0, n, "second active pin on forgotten shard must keep segment pinned")

		// Once all pins release, Reclaim deletes segment 1 cleanly.
		unpin2()
		n, err = coord.Reclaim(0)
		require.NoError(t, err)
		require.Equal(t, 1, n)

		// Verify ForgetShard zeroes checkpointLSN when retaining a pinned entry
		// so a subsequent RegisterShard never inherits a stale pre-forget checkpoint.
		coord.RegisterShard(3)
		coord.UpdateCheckpoint(3, 50)
		unpin3 := coord.PinShard(3, 10)
		coord.ForgetShard(3)
		coord.RegisterShard(3)
		safe, reg := coord.EffectiveSafeLSN(3)
		require.True(t, reg)
		require.Equal(t, uint64(0), safe, "RegisterShard after ForgetShard must not inherit stale pre-forget checkpointLSN")
		unpin3()
	})

	t.Run("unforget_deferred_until_durable_and_bumps_resetgen", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(4091))
		clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))
		w, err := Open(fs, WithClock(clk), WithPerShardLSN(true), WithWALDelay(time.Hour))
		require.NoError(t, err)
		defer func() { _ = w.Close() }()

		_, err = w.AppendSync(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("init")})
		require.NoError(t, err)
		require.NoError(t, w.ForgetShard(1))
		genAfterForget := w.ShardResetGen(1)

		// Staging without flushing must NOT clear forgotten prematurely.
		_, err = w.AppendStaged(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("staged")}, false)
		require.NoError(t, err)
		require.True(t, w.IsShardForgotten(1), "pre-durable staging must not clear forgotten")
		require.Equal(t, genAfterForget, w.ShardResetGen(1))

		// Flushing makes the record durable, clears forgotten, and bumps resetGen.
		require.NoError(t, w.Flush())
		require.False(t, w.IsShardForgotten(1))
		require.Greater(t, w.ShardResetGen(1), genAfterForget)

		// Un-forget via PersistCommittedLSN bumps resetGen.
		require.NoError(t, w.ForgetShard(1))
		gen2 := w.ShardResetGen(1)
		require.NoError(t, w.PersistCommittedLSN(1, 2))
		require.False(t, w.IsShardForgotten(1))
		require.Greater(t, w.ShardResetGen(1), gen2)

		// Un-forget via SetCheckpoint bumps resetGen.
		require.NoError(t, w.ForgetShard(1))
		gen3 := w.ShardResetGen(1)
		require.NoError(t, w.SetCheckpoint(1, 3))
		require.False(t, w.IsShardForgotten(1))
		require.Greater(t, w.ShardResetGen(1), gen3)
	})
}

// TestWave4P2_DecodeBatchHeaderRejectsHugeRecordCountAndDiskSpaceAtomicAndDrainLimiterRefund
// verifies P2-1 and P2-3:
//  1. decodeBatchHeader rejects RecordCount*recordHeaderSize > RawLen with ErrCorruptBatch.
//  2. readSegmentHeader / readSealedFooter enforce maxDecodableBatchRawBytes bounds.
//  3. NodeWALCoordinator disk space snapshot/exhaustion reads never tear (free <= total).
//  4. DrainLimiter.Wait refunds tokens when ctx cancels while waiting.
//  5. haltLocked restores StagedLSN >= DurableLSN after a failed truncate.
func TestWave4P2_DecodeBatchHeaderRejectsHugeRecordCountAndDiskSpaceAtomicAndDrainLimiterRefund(t *testing.T) {
	t.Run("decode_batch_header_rejects_huge_record_count", func(t *testing.T) {
		var buf [BatchHeaderSize]byte
		copy(buf[0:4], batchMagic[:])
		buf[4] = batchVersion
		buf[5] = 0
		binary.LittleEndian.PutUint32(buf[8:12], 64)   // CompressedLen
		binary.LittleEndian.PutUint32(buf[12:16], 64)  // RawLen
		binary.LittleEndian.PutUint32(buf[16:20], 100) // RecordCount: 100*recordHeaderSize > 64
		binary.LittleEndian.PutUint64(buf[20:28], 1)
		binary.LittleEndian.PutUint64(buf[28:36], 100)

		_, err := decodeBatchHeader(buf[:])
		require.ErrorIs(t, err, ErrCorruptBatch)
	})

	t.Run("segment_header_and_footer_length_bounds", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(4100))
		f, err := fs.Open("huge-hdr")
		require.NoError(t, err)
		var fixed [SegmentHeaderSize]byte
		copy(fixed[0:4], segmentMagic[:])
		binary.LittleEndian.PutUint16(fixed[4:6], segmentVersion)
		binary.LittleEndian.PutUint64(fixed[8:16], 1)
		binary.LittleEndian.PutUint32(fixed[36:40], maxDecodableBatchRawBytes+shardStateSize)
		_, err = f.Pwrite(fixed[:], 0)
		require.NoError(t, err)
		_, valid, hdrErr := readSegmentHeader(f, 1, SegmentHeaderSize+maxDecodableBatchRawBytes+shardStateSize)
		require.NoError(t, hdrErr)
		require.False(t, valid)
		require.NoError(t, f.Close())

		f2, err := fs.Open("huge-ftr")
		require.NoError(t, err)
		const fakeSize = int64(SegmentHeaderSize + BatchHeaderSize + maxDecodableBatchRawBytes + 64 + SegmentTrailerSize)
		var trBuf [SegmentTrailerSize]byte
		copy(trBuf[0:4], trailerMagic[:])
		binary.LittleEndian.PutUint16(trBuf[4:6], trailerVersion)
		binary.LittleEndian.PutUint64(trBuf[8:16], uint64(SegmentHeaderSize+BatchHeaderSize))
		binary.LittleEndian.PutUint32(trBuf[16:20], uint32(maxDecodableBatchRawBytes+64))
		_, err = f2.Pwrite(trBuf[:], fakeSize-SegmentTrailerSize)
		require.NoError(t, err)
		_, _, ok, ftrErr := readSealedFooter(f2, 1, 0, SegmentHeaderSize, fakeSize, false)
		require.NoError(t, ftrErr)
		require.False(t, ok)
		require.NoError(t, f2.Close())
	})

	t.Run("disk_space_snapshot_is_atomic", func(t *testing.T) {
		coord := NewNodeWALCoordinator(nil, sim.NewSimClock(time.Unix(1_766_900_000, 0)))
		coord.UpdateDiskSpace(50, 100)

		stop := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				if i%2 == 0 {
					coord.UpdateDiskSpace(5, 100)
				} else {
					coord.UpdateDiskSpace(9000, 10000)
				}
			}
		}()

		for range 10000 {
			free, total, _ := coord.DiskSpaceSnapshot()
			require.LessOrEqual(t, free, total, "torn disk space snapshot: free=%d > total=%d", free, total)
			_ = coord.DiskNearlyExhausted()
		}
		close(stop)
		wg.Wait()
	})

	t.Run("drain_limiter_refunds_on_cancel", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))
		lim := NewDrainLimiter(10<<20, clk) // 10 MiB/s, burst 4 MiB

		// Drain initial burst to 0 tokens.
		require.NoError(t, lim.Wait(context.Background(), 4<<20))

		// Wait for 20 MiB (would require 2s wait), then cancel ctx immediately.
		ctx, cancel := context.WithCancel(context.Background())
		waitErrCh := make(chan error, 1)
		go func() {
			waitErrCh <- lim.Wait(ctx, 20<<20)
		}()
		// Wait until timer is armed (tokens went negative).
		for {
			lim.mu.Lock()
			neg := lim.tokens < 0
			lim.mu.Unlock()
			if neg {
				break
			}
			time.Sleep(time.Millisecond)
		}
		cancel()
		require.ErrorIs(t, <-waitErrCh, context.Canceled)

		// Advance clock by 100ms (1 MiB refill). Because the cancelled 20 MiB was
		// refunded, waiting for 1 MiB must succeed immediately without blocking!
		clk.Advance(100 * time.Millisecond)
		ctx2, cancel2 := context.WithCancel(context.Background())
		defer cancel2()
		lim.mu.Lock()
		lim.refillLocked(clk.MonoNow())
		gotTokens := lim.tokens
		lim.mu.Unlock()
		require.InDelta(t, float64(1<<20), gotTokens, 1024, "cancelled Wait must refund tokens")
		require.NoError(t, lim.Wait(ctx2, 1<<20))
	})

	t.Run("halt_locked_keeps_staged_lsn_ge_durable_lsn", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(4101))
		clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))
		w, err := Open(fs, WithClock(clk), WithPerShardLSN(false), WithWALDelay(time.Hour))
		require.NoError(t, err)
		defer func() { _ = w.Close() }()

		var hashAt2 uint64
		for i := 1; i <= 5; i++ {
			_, err := w.AppendSync(Record{Type: RecKVOp, ShardID: 1, Term: 1, Payload: []byte("d")})
			require.NoError(t, err)
			if i == 2 {
				st, _ := w.ShardState(1)
				hashAt2 = st.PrefixHash
			}
		}
		require.Equal(t, uint64(5), w.DurableLSN())

		// Stage RecShardTruncate(2) buffered (lowers stagedLSN to 2 < durableLSN 5).
		_, err = w.AppendStaged(Record{Type: RecShardTruncate, ShardID: 1, Term: 1, LSN: 2, PrefixHash: hashAt2}, false)
		require.NoError(t, err)
		require.Equal(t, uint64(2), w.StagedLSN())

		// Fail flush to trigger haltLocked.
		fs.InjectWriteError(sim.ErrInjectedIO, 1)
		require.ErrorIs(t, w.Flush(), ErrWALHalted)
		require.Equal(t, uint64(5), w.DurableLSN())
		require.GreaterOrEqual(t, w.StagedLSN(), w.DurableLSN())
		require.Equal(t, uint64(5), w.ShardStagedLSN(1))
	})
}

// TestWave4Rule2_SealActiveSegmentRotatesWhenAllSegmentsSealed verifies Global
// Rule #2 (soak seed=0): after a mid-rotation crash recovers with only sealed
// segments (w.active == nil), SealActiveSegment creates a fresh empty active
// segment carrying the durable LSN and shard state floors so Reclaim can delete
// the last sealed segment instead of pinning it on disk indefinitely.
func TestWave4Rule2_SealActiveSegmentRotatesWhenAllSegmentsSealed(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(4110))
	clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))
	opts := []Option{WithClock(clk), WithPerShardLSN(true), WithLZ4(false)}

	w, err := Open(fs, opts...)
	require.NoError(t, err)
	for range 5 {
		_, err := w.AppendSync(Record{
			Type:    RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: bytes.Repeat([]byte("z"), 512),
		})
		require.NoError(t, err)
	}
	require.NoError(t, w.SealActiveSegment())
	require.NoError(t, w.Close())

	// Simulate mid-rotation crash where empty segment 2 was never synced/created.
	require.NoError(t, fs.Remove(segmentFilename(2)))
	require.NoError(t, fs.SyncDir())

	w2, err := Open(fs, opts...)
	require.NoError(t, err)
	require.Nil(t, w2.active)
	require.Equal(t, 1, w2.Stats().SealedSegments)

	// Reclaim alone cannot delete the sole remaining segment when w.active == nil.
	n, err := w2.Reclaim(func(uint32) uint64 { return 100 }, 0)
	require.NoError(t, err)
	require.Equal(t, 0, n)

	// SealActiveSegment creates an empty active segment carrying durableLSN and
	// shard state floors so Reclaim immediately deletes the last sealed segment.
	require.NoError(t, w2.SealActiveSegment())
	require.NotNil(t, w2.active)
	require.Equal(t, uint64(2), w2.active.id)

	n, err = w2.Reclaim(func(uint32) uint64 { return 100 }, 0)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.Equal(t, 0, w2.Stats().SealedSegments)
	require.Equal(t, 1, w2.Stats().ActiveSegments)
	require.NoError(t, w2.Close())

	// Reopen preserves DurableLSN and ShardState from segment 2's header.
	w3, err := Open(fs, opts...)
	require.NoError(t, err)
	defer func() { _ = w3.Close() }()
	require.Equal(t, uint64(5), w3.ShardDurableLSN(1))
	require.Equal(t, 1, w3.Stats().Segments)
}
