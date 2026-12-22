package shard

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

const (
	// wipeStartedFile exists while an install can have deleted local files.
	// Recovery keeps the files of a shard that does not have it.
	wipeStartedFile = "wipe.started"
	// keptFile is written last, so it proves that the WAL copy is complete.
	keptFile = "kept.json"

	// keptFileAlign is 4 KiB so kept.json Pwrite/Pread satisfy O_DIRECT /
	// aligned-I/O filesystems (e.g. record/engine coldFS with
	// SetRequireAlignedIO(4096)).
	keptFileAlign = 4096

	keptCopyBatchBytes = 1 << 20
)

// KeptData describes the local files of a shard that waits for a snapshot.
// kept.json contains it, so an operator can compare replicas.
type KeptData struct {
	Reason  string    `json:"reason"`
	SavedAt time.Time `json:"saved_at"`
	// LastTerm, CommittedLSN and DurableLSN come from the shared WAL.
	LastTerm     uint64 `json:"last_term"`
	CommittedLSN uint64 `json:"committed_lsn"`
	DurableLSN   uint64 `json:"durable_lsn"`
	// CheckpointLSN is the last record that the engine files contain. It is
	// also zero if the engine had no checkpoint on disk.
	CheckpointLSN uint64            `json:"checkpoint_lsn"`
	Partitions    map[string]uint64 `json:"partition_checkpoint_lsns,omitempty"`
	// FirstWALLSN is the first record in the private WAL, or zero if it has
	// no records.
	FirstWALLSN uint64 `json:"first_wal_lsn"`
	// GapStart and GapEnd are the first and last records that are in neither
	// the engine files nor the private WAL.
	GapStart uint64 `json:"gap_start,omitempty"`
	GapEnd   uint64 `json:"gap_end,omitempty"`
}

// KeptData returns the description of the files that wait for an install, or
// nil if there are none.
func (r *Runtime) KeptData() *KeptData {
	return r.kept.Load()
}

func isNilFileStore(fs sys.FileStore) bool {
	if fs == nil {
		return true
	}
	v := reflect.ValueOf(fs)
	return v.Kind() == reflect.Ptr && v.IsNil()
}

// keepFS returns nil if the shard cannot keep its files. A shard with its own
// WAL has no other replica that can send a snapshot.
func (r *Runtime) keepFS() sys.FileStore {
	keeper, ok := r.engine.(LocalDataKeeper)
	if !ok || r.wal == nil || r.ownWAL || !r.wal.PerShardLSN() {
		return nil
	}
	fs := keeper.KeepFS()
	if isNilFileStore(fs) {
		return nil
	}
	return fs
}

// HasWipeStarted reports whether wipe.started is present on this runtime's
// authoritative KeepFS (or false, nil when keepFS is not configured).
func (r *Runtime) HasWipeStarted() (bool, error) {
	fs := r.keepFS()
	if fs == nil {
		return false, nil
	}
	return installmarker.HasNamed(fs, wipeStartedFile)
}

// keepsLocalData reports whether recovery must keep the files. After an
// install starts they can be incomplete, and wipe.started is then on disk.
func (r *Runtime) keepsLocalData() (bool, error) {
	fs := r.keepFS()
	if fs == nil {
		return false, nil
	}
	started, err := installmarker.HasNamed(fs, wipeStartedFile)
	return err == nil && !started, err
}

// saveKeptLocked copies the shard's records out of the shared WAL and then
// writes kept.json. The caller can release the shared WAL after it returns.
// It uses strictly read-only KeptSummary() and NEVER calls r.engine.Recover.
func (r *Runtime) saveKeptLocked(reason string, checkpointLSN uint64) error {
	keep, err := r.keepsLocalData()
	if err != nil || !keep {
		return err
	}
	fs := r.keepFS()
	// The shared WAL can already have fewer records than the finished copy.
	// A second copy would replace the longer one.
	if found, err := installmarker.HasNamed(fs, keptFile); err != nil {
		return err
	} else if found {
		var kept KeptData
		raw, err := readKeptFile(fs)
		if err == nil {
			err = json.Unmarshal(raw, &kept)
		}
		if err != nil {
			return fmt.Errorf("statestore/shard: read %s: %w", keptFile, err)
		}
		r.kept.Store(&kept)
		return nil
	}
	if err := removeKept(fs); err != nil {
		return err
	}

	st, _ := r.wal.ShardState(r.shardID)
	summaryCkpt, parts := r.engine.(LocalDataKeeper).KeptSummary()
	if checkpointLSN == 0 {
		checkpointLSN = summaryCkpt
	}
	kept := KeptData{
		Reason:        reason,
		SavedAt:       r.clock.Now().UTC(),
		LastTerm:      max(st.LastTerm, r.term.Load()),
		CommittedLSN:  max(r.committedLSN.Load(), r.wal.PersistedCommittedLSN(r.shardID)),
		DurableLSN:    st.DurableLSN,
		CheckpointLSN: checkpointLSN,
		Partitions:    parts,
	}
	sim.BuggifyYield("shard.keep.before_copy_wal")
	if kept.FirstWALLSN, err = r.copyWALLocked(fs, st); err != nil {
		_ = removeKept(fs)
		return fmt.Errorf("statestore/shard: copy WAL of shard %d: %w", r.shardID, err)
	}
	r.emitTrace("shard.keep.wal_copied", "KeepCopyPrivateWAL", RecordID{Term: kept.LastTerm, LSN: kept.DurableLSN}, nil)

	gapEnd := kept.DurableLSN
	if kept.FirstWALLSN > 0 {
		gapEnd = kept.FirstWALLSN - 1
	}
	if gapEnd > kept.CheckpointLSN {
		kept.GapStart, kept.GapEnd = kept.CheckpointLSN+1, gapEnd
	}
	sim.BuggifyYield("shard.keep.before_write_meta")
	if err := writeKept(fs, kept); err != nil {
		_ = removeKept(fs)
		return err
	}
	r.kept.Store(&kept)
	r.emitTrace("shard.keep.meta_written", "KeepWriteKeptMeta", RecordID{Term: kept.LastTerm, LSN: kept.DurableLSN}, nil)
	r.log().Error("statestore: shard needs a snapshot and keeps its local data until a primary sends one",
		"shard_id", r.shardID, "reason", kept.Reason, "last_term", kept.LastTerm,
		"committed_lsn", kept.CommittedLSN, "durable_lsn", kept.DurableLSN,
		"checkpoint_lsn", kept.CheckpointLSN, "first_wal_lsn", kept.FirstWALLSN,
		"gap_start", kept.GapStart, "gap_end", kept.GapEnd)
	return nil
}

// copyWALLocked writes the shard's records to a private WAL in fs. Other
// shards need the space in the shared WAL, so those segments cannot stay.
func (r *Runtime) copyWALLocked(fs sys.FileStore, st wal.ShardState) (first uint64, err error) {
	var (
		dst   *wal.WAL
		batch []wal.Record
		size  int
	)
	defer func() {
		if dst != nil {
			err = errors.Join(err, dst.Close())
		}
	}()
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		_, err := dst.AppendBatch(batch)
		batch, size = batch[:0], 0
		return err
	}
	err = r.wal.ReplayShardRange(r.shardID, 1, st.DurableLSN, func(rec wal.Record) error {
		if dst == nil {
			base, err := r.wal.ShardBaseState(r.shardID, rec.LSN)
			if err != nil {
				return err
			}
			if dst, err = wal.Open(fs, wal.WithClock(r.clock), wal.WithLogger(r.log()), wal.WithPerShardLSN(true)); err != nil {
				return err
			}
			if err := dst.AppendShardReset(r.shardID, base.LastTerm, base.DurableLSN, base.PrefixHash); err != nil {
				return err
			}
			first = rec.LSN
		}
		if rec.Type == wal.RecTermBarrier && len(rec.Payload) > 0 {
			tb, decErr := wal.DecodeTermBarrier(rec.Payload)
			if decErr != nil {
				return decErr
			}
			if err := flush(); err != nil {
				return err
			}
			curDst, _ := dst.ShardState(r.shardID)
			if tb.PrevTerm > curDst.LastTerm && tb.PrevLSN == curDst.DurableLSN {
				if err := dst.AppendShardTruncate(r.shardID, tb.PrevTerm, curDst.DurableLSN, curDst.PrefixHash); err != nil {
					return err
				}
			}
		}
		rec.Payload = bytes.Clone(rec.Payload)
		batch = append(batch, rec)
		if size += len(rec.Payload); size >= keptCopyBatchBytes {
			return flush()
		}
		return nil
	})
	if err != nil || dst == nil {
		return 0, err
	}
	if err := flush(); err != nil {
		return 0, err
	}
	got, _ := dst.ShardState(r.shardID)
	if got.DurableLSN == st.DurableLSN && got.PrefixHash == st.PrefixHash && got.LastTerm < st.LastTerm {
		if err := dst.AppendShardTruncate(r.shardID, st.LastTerm, got.DurableLSN, got.PrefixHash); err != nil {
			return 0, err
		}
		got, _ = dst.ShardState(r.shardID)
	}
	if got != st {
		return 0, fmt.Errorf("copy ends at %+v, want %+v", got, st)
	}
	return first, nil
}

func readKeptFile(fs sys.FileStore) ([]byte, error) {
	f, err := fs.Open(keptFile)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	n, err := f.Size()
	if err != nil {
		return nil, err
	}
	raw := make([]byte, n)
	for off := 0; off < len(raw); {
		readN, rErr := f.Pread(raw[off:], int64(off))
		off += readN
		if rErr != nil && (!errors.Is(rErr, io.EOF) || off != len(raw)) {
			return nil, rErr
		}
		if readN == 0 && off < len(raw) {
			return nil, io.ErrUnexpectedEOF
		}
	}
	return raw, nil
}

func writeKept(fs sys.FileStore, kept KeptData) error {
	raw, err := json.MarshalIndent(kept, "", "  ")
	if err != nil {
		return err
	}
	// Pad with trailing spaces + '\n' to a 4 KiB multiple so O_DIRECT /
	// aligned-I/O filesystems (e.g. record/engine coldFS with
	// SetRequireAlignedIO(4096)) accept Pwrite/Pread cleanly.
	rem := (len(raw) + 1) % keptFileAlign
	pad := 0
	if rem != 0 {
		pad = keptFileAlign - rem
	}
	aligned := make([]byte, len(raw)+pad+1)
	copy(aligned, raw)
	for i := len(raw); i < len(raw)+pad; i++ {
		aligned[i] = ' '
	}
	aligned[len(aligned)-1] = '\n'

	tmp := keptFile + ".tmp"
	f, err := fs.Open(tmp)
	if err != nil {
		return err
	}
	writeErr := func() error {
		for written := 0; written < len(aligned); {
			n, wErr := f.Pwrite(aligned[written:], int64(written))
			if wErr != nil {
				return wErr
			}
			if n == 0 {
				return io.ErrShortWrite
			}
			written += n
		}
		if err := f.Truncate(int64(len(aligned))); err != nil {
			return err
		}
		return f.Fdatasync()
	}()
	closeErr := f.Close()
	if err = errors.Join(writeErr, closeErr); err != nil {
		_ = fs.Remove(tmp)
		return err
	}
	if err := fs.Rename(tmp, keptFile); err != nil {
		_ = fs.Remove(tmp)
		return err
	}
	return fs.SyncDir()
}

// removeKept deletes kept.json before the private WAL. The other order can
// leave a kept.json that describes missing records.
func removeKept(fs sys.FileStore) error {
	names, err := fs.List()
	if err != nil {
		return err
	}
	if slices.Contains(names, keptFile) {
		if err := installmarker.RemoveNamed(fs, keptFile); err != nil {
			return err
		}
	}
	for _, name := range names {
		if name != keptFile+".tmp" && !strings.HasPrefix(name, "wal-") && !strings.HasPrefix(name, "wal.ckpt") {
			continue
		}
		if err := fs.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return fs.SyncDir()
}

// beginWipe records on disk that the local files can be incomplete from now
// on. Without wipe.started, a restart would keep a partial snapshot.
func (r *Runtime) beginWipe(emitTrace bool) error {
	fs := r.keepFS()
	if fs == nil {
		return nil
	}
	sim.BuggifyYield("shard.install.before_wipe_started")
	if err := installmarker.WriteNamed(fs, wipeStartedFile); err != nil {
		if errors.Is(err, installmarker.ErrIndeterminate) {
			r.kept.Store(nil)
		}
		return err
	}
	r.kept.Store(nil)
	if emitTrace {
		r.emitTrace("shard.install.wipe_started", "InstallWriteWipeStarted", RecordID{}, nil)
	}
	sim.BuggifyYield("shard.install.before_remove_kept")
	if err := removeKept(fs); err != nil {
		return err
	}
	if emitTrace {
		r.emitTrace("shard.install.kept_removed", "InstallRemoveKept", RecordID{}, nil)
	}
	return nil
}

// endWipe runs before the install marker is removed. A later restart that
// needs a snapshot would delete complete files if wipe.started stayed.
func (r *Runtime) endWipe() error {
	fs := r.keepFS()
	if fs == nil {
		return nil
	}
	return installmarker.RemoveNamed(fs, wipeStartedFile)
}

// keepBeforeReleaseLocked saves the records that the caller is about to
// release. A failed copy is only logged, because a shard that keeps its place
// in the shared WAL can fill the disk of every other shard.
func (r *Runtime) keepBeforeReleaseLocked(reason string) {
	if err := r.saveKeptLocked(reason, r.checkpointLSN.Load()); err != nil {
		r.log().Error("statestore: shard releases its WAL records without a copy, so its local data can have a gap",
			"shard_id", r.shardID, "err", err)
	}
}
