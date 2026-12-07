package wal_test

import (
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

var errCheckpointCrashed = errors.New("checkpointcrash: process crashed")

// checkpointCrashFS passes every call to a SimFS.  once armed, it counts the calls
// that SetCheckpoint makes and crashes the SimFS in place of call number
// crashAt.  every later call fails, the same as calls of a dead process.
type checkpointCrashFS struct {
	*sim.SimFS
	mode    sim.PowerLossMode
	armed   bool
	calls   int
	crashAt int
	crashed bool
}

func (c *checkpointCrashFS) step() error {
	if !c.armed {
		return nil
	}
	if c.crashed {
		return errCheckpointCrashed
	}
	c.calls++
	if c.calls == c.crashAt {
		c.crashed = true
		c.SimFS.Crash(c.mode)
		return errCheckpointCrashed
	}
	return nil
}

func (c *checkpointCrashFS) Open(name string) (sys.File, error) {
	if err := c.step(); err != nil {
		return nil, err
	}
	f, err := c.SimFS.Open(name)
	if err != nil {
		return nil, err
	}
	return &checkpointCrashFile{File: f, fs: c}, nil
}

func (c *checkpointCrashFS) Rename(oldName, newName string) error {
	if err := c.step(); err != nil {
		return err
	}
	return c.SimFS.Rename(oldName, newName)
}

func (c *checkpointCrashFS) SyncDir() error {
	if err := c.step(); err != nil {
		return err
	}
	return c.SimFS.SyncDir()
}

func (c *checkpointCrashFS) Lock(name string) (io.Closer, error) {
	return c.SimFS.Lock(name)
}

type checkpointCrashFile struct {
	sys.File
	fs *checkpointCrashFS
}

func (f *checkpointCrashFile) Pwrite(p []byte, off int64) (int, error) {
	if err := f.fs.step(); err != nil {
		return 0, err
	}
	return f.File.Pwrite(p, off)
}

func (f *checkpointCrashFile) Fdatasync() error {
	if err := f.fs.step(); err != nil {
		return err
	}
	return f.File.Fdatasync()
}

func (f *checkpointCrashFile) Close() error {
	if err := f.fs.step(); err != nil {
		return err
	}
	return f.File.Close()
}

// TestCheckpointCrashAtEveryStep crashes the disk at each file call that
// SetCheckpoint makes, under each power loss mode.  Open after the crash must
// return the old checkpoint or the new one.  a torn checkpoint file fails
// Open, and a lost one makes recovery replay records that are already durable
// in other state.
func TestCheckpointCrashAtEveryStep(t *testing.T) {
	const shard = 3
	modes := []sim.PowerLossMode{
		sim.PowerLossDropAll,
		sim.PowerLossReorderSubset,
		sim.PowerLossTornPage,
	}
	appendRecs := func(t *testing.T, w *wal.WAL, n int) uint64 {
		t.Helper()
		var lsn uint64
		for i := 0; i < n; i++ {
			var err error
			lsn, err = w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: shard,
				Term:    1,
				Payload: []byte(fmt.Sprintf("p%d", i)),
			})
			if err != nil {
				t.Fatalf("Append: %v", err)
			}
		}
		return lsn
	}

	// one call more than SetCheckpoint makes, so the last case crashes after
	// the call returns.
	const calls = 7
	for mi, mode := range modes {
		for crashAt := 1; crashAt <= calls; crashAt++ {
			t.Run(fmt.Sprintf("mode%d/call%d", mi, crashAt), func(t *testing.T) {
				fs := &checkpointCrashFS{
					SimFS:   sim.NewSimFS(sim.NewRand(uint64(7700 + mi*10 + crashAt))),
					mode:    mode,
					crashAt: crashAt,
				}
				w, err := wal.Open(fs)
				if err != nil {
					t.Fatalf("Open: %v", err)
				}
				oldLSN := appendRecs(t, w, 4)
				if err := w.SetCheckpoint(shard, oldLSN); err != nil {
					t.Fatalf("SetCheckpoint old: %v", err)
				}
				newLSN := appendRecs(t, w, 4)

				fs.armed = true
				setErr := w.SetCheckpoint(shard, newLSN)
				if !fs.crashed {
					if setErr != nil {
						t.Fatalf("SetCheckpoint new: %v", setErr)
					}
					if got := w.Checkpoint(shard); got != newLSN {
						t.Fatalf("Checkpoint after SetCheckpoint = %d, want %d", got, newLSN)
					}
					fs.SimFS.Crash(mode)
				} else if setErr == nil {
					t.Fatalf("SetCheckpoint returned nil after the crash at call %d", crashAt)
				}

				w2, err := wal.Open(fs.SimFS)
				if err != nil {
					t.Fatalf("Open after crash at call %d: %v", crashAt, err)
				}
				defer func() { _ = w2.Close() }()
				got := w2.Checkpoint(shard)
				if got != oldLSN && got != newLSN {
					t.Fatalf("Checkpoint after crash at call %d = %d, want %d or %d", crashAt, got, oldLSN, newLSN)
				}
				if !fs.crashed && got != newLSN {
					t.Fatalf("Checkpoint after a completed SetCheckpoint = %d, want %d", got, newLSN)
				}
				var replayed []uint64
				if err := w2.ReplayShard(shard, got, func(r wal.Record) error {
					replayed = append(replayed, r.LSN)
					return nil
				}); err != nil {
					t.Fatalf("ReplayShard: %v", err)
				}
				if len(replayed) == 0 || replayed[0] != got {
					t.Fatalf("replay from checkpoint %d returned %v", got, replayed)
				}
			})
		}
	}
}

// TestCheckpointNeverPassesDurableLSN checks that SetCheckpoint lowers an
// LSN past the durable records, and that Open moves the next LSN to the
// checkpoint.  a record with an LSN below the checkpoint is skipped by the
// next recovery.
func TestCheckpointNeverPassesDurableLSN(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(7790))
	w, err := wal.Open(fs)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := w.Append(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 1,
		Term:    1,
		Payload: []byte("a"),
	}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := w.SetCheckpoint(1, 100); err != nil {
		t.Fatalf("SetCheckpoint: %v", err)
	}
	if got := w.Checkpoint(1); got != 2 {
		t.Fatalf("Checkpoint(1) = %d, want DurableLSN+1 = 2", got)
	}
	if got := w.Checkpoint(2); got != 0 {
		t.Fatalf("Checkpoint(2) before setting = %d, want 0", got)
	}
	// Setting shard 2's checkpoint must not overwrite shard 1's checkpoint.
	if err := w.SetCheckpoint(2, 1); err != nil {
		t.Fatalf("SetCheckpoint(2, 1): %v", err)
	}
	if got := w.Checkpoint(1); got != 2 {
		t.Fatalf("Checkpoint(1) after setting shard 2 = %d, want 2", got)
	}
	if got := w.Checkpoint(2); got != 1 {
		t.Fatalf("Checkpoint(2) = %d, want 1", got)
	}
	// Setting a zero or lower checkpoint must be a no-op.
	if err := w.SetCheckpoint(1, 0); err != nil {
		t.Fatalf("SetCheckpoint(1, 0): %v", err)
	}
	if err := w.SetCheckpoint(1, 1); err != nil {
		t.Fatalf("SetCheckpoint(1, 1): %v", err)
	}
	if got := w.Checkpoint(1); got != 2 {
		t.Fatalf("Checkpoint(1) after lower SetCheckpoint = %d, want 2", got)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// a checkpoint above every segment moves the next LSN past it.
	for _, name := range []string{"wal-00000001.seg"} {
		if err := fs.Remove(name); err != nil {
			t.Fatalf("Remove %s: %v", name, err)
		}
	}
	w2, err := wal.Open(fs)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = w2.Close() }()
	if got := w2.Checkpoint(1); got != 2 {
		t.Fatalf("reopened Checkpoint(1) = %d, want 2", got)
	}
	if got := w2.Checkpoint(2); got != 1 {
		t.Fatalf("reopened Checkpoint(2) = %d, want 1", got)
	}
	lsn, err := w2.Append(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 1,
		Term:    1,
		Payload: []byte("b"),
	})
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	if lsn < w2.Checkpoint(1) {
		t.Fatalf("Append after Open got LSN %d below checkpoint %d", lsn, w2.Checkpoint(1))
	}
}

// TestMultiShardCheckpointsPersistAcrossCrash verifies that checkpoints for
// multiple shards are stored independently in wal.ckpt and survive abrupt
// crashes and reopens without clobbering one another.
func TestMultiShardCheckpointsPersistAcrossCrash(t *testing.T) {
	modes := []sim.PowerLossMode{
		sim.PowerLossDropAll,
		sim.PowerLossReorderSubset,
		sim.PowerLossTornPage,
	}
	for mi, mode := range modes {
		t.Run(fmt.Sprintf("mode%d", mi), func(t *testing.T) {
			fs := sim.NewSimFS(sim.NewRand(uint64(7800 + mi)))
			w, err := wal.Open(fs)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}

			shards := []uint32{7, 2, 15, 1}
			shardLast := make(map[uint32]uint64, len(shards))
			for round := 0; round < 3; round++ {
				for _, sid := range shards {
					lsn, err := w.Append(wal.Record{
						Type:    wal.RecSaveStep,
						ShardID: sid,
						Term:    1,
						Payload: []byte(fmt.Sprintf("s%d-r%d", sid, round)),
					})
					if err != nil {
						t.Fatalf("Append shard %d: %v", sid, err)
					}
					shardLast[sid] = lsn
				}
			}

			// Set distinct checkpoints in non-sorted shard order and advance one shard twice.
			want := map[uint32]uint64{
				7:  shardLast[7] - 4,
				2:  shardLast[2],
				15: shardLast[15] - 8,
				1:  shardLast[1] - 4,
			}
			for _, sid := range shards {
				if err := w.SetCheckpoint(sid, want[sid]); err != nil {
					t.Fatalf("SetCheckpoint(%d, %d): %v", sid, want[sid], err)
				}
			}
			want[7] = shardLast[7]
			if err := w.SetCheckpoint(7, want[7]); err != nil {
				t.Fatalf("SetCheckpoint(7, %d): %v", want[7], err)
			}

			// Calling SetCheckpoint with a lower or zero LSN must not do disk I/O or alter other shards.
			beforeSyncs := fs.Stats().SyncDirCount
			if err := w.SetCheckpoint(7, want[7]-1); err != nil {
				t.Fatalf("SetCheckpoint lower: %v", err)
			}
			if err := w.SetCheckpoint(99, 0); err != nil {
				t.Fatalf("SetCheckpoint zero: %v", err)
			}
			if fs.Stats().SyncDirCount != beforeSyncs {
				t.Fatalf("no-op SetCheckpoint unexpectedly called SyncDir")
			}

			fs.Crash(mode)

			w2, err := wal.Open(fs)
			if err != nil {
				t.Fatalf("Open after crash: %v", err)
			}
			defer func() { _ = w2.Close() }()

			for sid, wantLSN := range want {
				if got := w2.Checkpoint(sid); got != wantLSN {
					t.Fatalf("Checkpoint(%d) after crash = %d, want %d", sid, got, wantLSN)
				}
			}
			if got := w2.Checkpoint(99); got != 0 {
				t.Fatalf("Checkpoint(99) after crash = %d, want 0", got)
			}
		})
	}
}
