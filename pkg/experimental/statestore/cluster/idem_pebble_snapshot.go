package cluster

import (
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"path/filepath"
	"sync"

	"github.com/cockroachdb/pebble/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/pebblesnap"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
)

// FileSnapshotStore returns the FileSnapshotStore adapter for this IdemStore
// (Pebble checkpoint snapshotter when Pebble-backed, or single-file idem.snap
// snapshotter when in-memory).
func (s *IdemStore) FileSnapshotStore() FileSnapshotStore {
	if s.pebble == nil {
		return idemMemFileSnap{s: s}
	}
	return idemPebbleFileSnap{s: s}
}

// idemPebbleFileSnap adapts a Pebble-backed *IdemStore to FileSnapshotStore
// and ReusableSnapshotStore via internal/pebblesnap.Manager and shard.Runtime.
type idemPebbleFileSnap struct {
	s *IdemStore
}

var (
	_ FileSnapshotStore     = idemPebbleFileSnap{}
	_ ReusableSnapshotStore = idemPebbleFileSnap{}
)

func (a idemPebbleFileSnap) SnapshotEngineTag() string {
	return IdemPebbleSnapshotEngineTag
}

func (a idemPebbleFileSnap) NeedsCatchup() bool {
	return a.s.NeedsCatchup()
}

func (a idemPebbleFileSnap) FlushForSnapshot(ctx context.Context, snapLSN uint64, _ int64) error {
	s := a.s
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return contextCauseOrErr(ctx)
	}
	if s.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if err := s.rt.UnhealthyError(); err != nil {
		return err
	}
	if snapLSN > 0 {
		if s.rt.CommitTracking() && s.rt.CommittedLSN() < snapLSN {
			return fmt.Errorf("%w: idem committed lsn %d < snap lsn %d", ErrCatchupAborted, s.rt.CommittedLSN(), snapLSN)
		}
		if s.wal != nil && snapLSN > s.DurableLSN() {
			// Under WALDelay > 0 at RF>=2, a record can quorum-commit via peers
			// while still buffered in the primary's local WAL. Sync it before
			// failing on DurableLSN.
			if err := s.rt.FlushWAL(); err != nil {
				return mapIdemShardErr(err)
			}
			if snapLSN > s.DurableLSN() {
				return fmt.Errorf("%w: idem snap lsn %d exceeds durable wal lsn %d", ErrCatchupAborted, snapLSN, s.DurableLSN())
			}
		}
		if !s.rt.CommitTracking() && s.rt.CommittedLSN() < snapLSN {
			s.rt.AdvanceCommit(snapLSN)
		}
		if err := s.drainCommittedToApplied(ctx, snapLSN); err != nil {
			return mapIdemShardErr(err)
		}
	}

	persistedLSN, err := s.persistCommitted(true, false, true)
	if err != nil {
		return err
	}
	if snapLSN > 0 && persistedLSN < snapLSN {
		return fmt.Errorf("%w: idem persisted lsn %d < snap lsn %d", ErrCatchupAborted, persistedLSN, snapLSN)
	}
	return ctx.Err()
}

func (a idemPebbleFileSnap) PinSnapshotWithHandle(minSnapLSN uint64) (uint64, uint64, []SnapshotFile, func(), error) {
	s := a.s
	p := s.pebble
	if s.rt.Closed() {
		return 0, 0, nil, nil, engine.ErrEngineClosed
	}
	if err := s.rt.UnhealthyError(); err != nil {
		return 0, 0, nil, nil, err
	}
	if minSnapLSN > 0 && s.rt.CommitTracking() && s.rt.CommittedLSN() < minSnapLSN {
		return 0, 0, nil, nil, fmt.Errorf("%w: idem committed lsn %d < snap lsn %d", ErrCatchupAborted, s.rt.CommittedLSN(), minSnapLSN)
	}
	if minSnapLSN > 0 {
		if !s.rt.CommitTracking() && s.rt.CommittedLSN() < minSnapLSN {
			s.rt.AdvanceCommit(minSnapLSN)
		}
		if err := s.drainCommittedToApplied(context.Background(), minSnapLSN); err != nil {
			return 0, 0, nil, nil, mapIdemShardErr(err)
		}
	}
	if s.wal != nil {
		if target := min(s.rt.AppliedLSN(), s.rt.CommittedLSN(), s.rt.DurableLSN()); target > s.rt.PersistedCommittedLSN() {
			if err := s.rt.PersistCommit(target); err != nil {
				return 0, 0, nil, nil, mapIdemShardErr(err)
			}
		}
	}

	var (
		pinID     uint64
		actualLSN uint64
		walUnpin  func()
	)
	pinErr := s.rt.WithEnginePinned(true, func(shard.Engine) error {
		return s.rt.WithReclaim(func() error {
			if s.rt.Closed() {
				return engine.ErrEngineClosed
			}
			if s.rt.Installing() || s.rt.NeedsCatchup() {
				return fmt.Errorf("%w: idem shard requires catchup", ErrCatchupAborted)
			}
			upTo := min(s.rt.AppliedLSN(), s.rt.PersistedCommittedLSN(), s.rt.CommittedLSN(), s.rt.DurableLSN())
			if _, err := s.drainOverlayToPebbleReclaimLocked(upTo, true, true); err != nil {
				p.recordPersistErr(err)
				s.rt.RecordEngineOpError(err)
				return err
			}
			p.clearPersistErr()

			p.writeMu.Lock()
			p.dbMu.RLock()
			if p.db == nil {
				p.dbMu.RUnlock()
				p.writeMu.Unlock()
				return engine.ErrFenced
			}
			flushed := false
			if p.dirtyMem.Load() || p.appliedMemLSN.Load() > p.persistedLSN.Load() {
				if err := p.db.Flush(); err != nil {
					p.dbMu.RUnlock()
					p.writeMu.Unlock()
					s.rt.RecordEngineOpError(err)
					return fmt.Errorf("cluster: flush idem pebble before checkpoint: %w", err)
				}
				flushed = true
			}
			if bgErr := p.backgroundError(); bgErr != nil {
				p.dbMu.RUnlock()
				p.writeMu.Unlock()
				s.rt.RecordEngineOpError(bgErr)
				return bgErr
			}
			if flushed {
				p.dirtyMem.Store(false)
			}
			actualLSN = max(p.appliedMemLSN.Load(), p.persistedLSN.Load())
			for {
				cur := p.persistedLSN.Load()
				if actualLSN <= cur {
					actualLSN = cur
					break
				}
				if p.persistedLSN.CompareAndSwap(cur, actualLSN) {
					break
				}
			}
			if actualLSN < minSnapLSN {
				p.dbMu.RUnlock()
				p.writeMu.Unlock()
				return fmt.Errorf("%w: idem pebble persisted lsn %d < min snap lsn %d", ErrCatchupAborted, actualLSN, minSnapLSN)
			}
			if s.rt.CommitTracking() && actualLSN > s.rt.CommittedLSN() {
				p.dbMu.RUnlock()
				p.writeMu.Unlock()
				return fmt.Errorf("%w: idem pebble persisted lsn %d exceeds committed lsn %d", ErrCatchupAborted, actualLSN, s.rt.CommittedLSN())
			}

			// Create only the fast hard-linked checkpoint under writeMu+dbMu
			// and reclaim locks; CRC32C checksumming runs completely off-lock
			// via FinishPin after all locks are released.
			var err error
			pinID, err = p.mgr.BeginPin(func(ckptDir string) error {
				return p.db.Checkpoint(ckptDir)
			})
			p.dbMu.RUnlock()
			p.writeMu.Unlock()
			if err != nil {
				s.rt.RecordReadError(err)
				return fmt.Errorf("cluster: checkpoint idem pebble: %w", err)
			}

			pinLSN := actualLSN + 1
			if actualLSN == math.MaxUint64 {
				pinLSN = math.MaxUint64
			}
			walUnpin = s.rt.PinWAL(pinLSN)
			return nil
		})
	})
	if pinErr != nil {
		if pinID != 0 {
			p.mgr.AbortPendingPin(pinID)
		}
		if walUnpin != nil {
			walUnpin()
		}
		return 0, 0, nil, nil, mapIdemShardErr(pinErr)
	}

	// stat and CRC32C-checksum the immutable hard-linked files
	// completely off writeMu, dbMu, reclaim, and engine pin locks.
	fileInfos, mgrUnpin, finishErr := p.mgr.FinishPin(pinID)
	if finishErr != nil {
		if walUnpin != nil {
			walUnpin()
		}
		if !errors.Is(finishErr, pebblesnap.ErrClosed) {
			s.rt.RecordReadError(finishErr)
		}
		if errors.Is(finishErr, pebblesnap.ErrClosed) {
			return 0, 0, nil, nil, engine.ErrEngineClosed
		}
		return 0, 0, nil, nil, mapIdemShardErr(fmt.Errorf("cluster: checksum idem pebble checkpoint: %w", finishErr))
	}

	files := make([]SnapshotFile, len(fileInfos))
	for i, fi := range fileInfos {
		files[i] = SnapshotFile{
			Family:   SnapshotFamilyBlock,
			Name:     fi.Name,
			Size:     fi.Size,
			Checksum: fi.CRC32C,
		}
	}

	var once sync.Once
	unpin := func() {
		once.Do(func() {
			if mgrUnpin != nil {
				mgrUnpin()
			}
			if walUnpin != nil {
				walUnpin()
			}
		})
	}
	return pinID, actualLSN, files, unpin, nil
}

func (a idemPebbleFileSnap) ReadSnapshotChunkForPin(pinID uint64, family SnapshotFileFamily, name string, off int64, buf []byte) (int, error) {
	s := a.s
	if s.rt.Closed() {
		return 0, engine.ErrEngineClosed
	}
	if family != SnapshotFamilyBlock {
		return 0, fmt.Errorf("cluster: idem pebble snapshot has no family %d", family)
	}
	n, err := s.pebble.mgr.ReadChunkForPin(pinID, name, off, buf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, pebblesnap.ErrPinNotActive) && !errors.Is(err, pebblesnap.ErrFileNotInPin) {
		s.rt.RecordReadError(err)
	}
	return n, err
}

func (a idemPebbleFileSnap) WipeForInstall() error {
	return mapIdemShardErr(a.s.rt.WipeForInstall())
}

func (a idemPebbleFileSnap) WriteSnapshotChunk(family SnapshotFileFamily, name string, off int64, data []byte) error {
	s := a.s
	if s.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if !s.rt.Installing() {
		return errors.New("cluster: idem pebble snapshot install is not active")
	}
	if family != SnapshotFamilyBlock {
		return fmt.Errorf("cluster: idem pebble snapshot has no family %d", family)
	}
	return s.pebble.mgr.WriteChunk(name, off, data)
}

func (a idemPebbleFileSnap) FinalizeSnapshotFile(family SnapshotFileFamily, name string, expectedChecksum uint32) error {
	s := a.s
	if s.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if !s.rt.Installing() {
		return errors.New("cluster: idem pebble snapshot install is not active")
	}
	if family != SnapshotFamilyBlock {
		return fmt.Errorf("cluster: idem pebble snapshot has no family %d", family)
	}
	return s.pebble.mgr.FinalizeFile(name, expectedChecksum)
}

func (a idemPebbleFileSnap) SnapshotInstanceID() uint64 {
	if a.s.rt.Closed() {
		return 0
	}
	return a.s.pebble.instanceID.Load()
}

func (a idemPebbleFileSnap) IsImmutableSnapshotFile(family SnapshotFileFamily, name string) bool {
	return family == SnapshotFamilyBlock && a.s.pebble.mgr.IsImmutableFile(name)
}

func (a idemPebbleFileSnap) PruneSnapshotInstall(keep map[string]struct{}) error {
	s := a.s
	if s.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if !s.rt.Installing() {
		return errors.New("cluster: idem pebble snapshot install is not active")
	}
	return s.pebble.mgr.PruneStaging(keep)
}

func (a idemPebbleFileSnap) ResetFromSnapshot(term, snapLSN, prefixHash uint64) error {
	return mapIdemShardErr(a.s.rt.ResetFromSnapshot(context.Background(), term, snapLSN, prefixHash))
}

func (a idemPebbleFileSnap) AbortSnapshotInstall() {
	if !a.s.rt.Installing() {
		return
	}
	_ = a.s.rt.AbortSnapshotInstall()
}

func (a idemPebbleFileSnap) stageEmptySnapshotForReset() error {
	if a.s.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if !a.s.rt.Installing() {
		return errors.New("cluster: idem pebble snapshot install is not active")
	}
	p := a.s.pebble
	if p == nil {
		return nil
	}
	var installDir string
	if err := func() error {
		p.writeMu.Lock()
		defer p.writeMu.Unlock()
		installDir = p.mgr.InstallDirPath()
		db, err := p.compactions.Open(installDir, &pebble.Options{
			FS:                 p.fs,
			Cache:              p.cache,
			DisableWAL:         true,
			FormatMajorVersion: pebble.FormatNewest,
			Logger:             idemQuietLogger{},
		})
		if err != nil {
			return fmt.Errorf("cluster: stage empty idem pebble db %s: %w", installDir, err)
		}
		if err := db.Close(); err != nil {
			return fmt.Errorf("cluster: close staged empty idem pebble db %s: %w", installDir, err)
		}
		return nil
	}(); err != nil {
		return err
	}
	names, err := p.fs.List(installDir)
	if err != nil {
		return fmt.Errorf("cluster: list staged empty idem pebble db %s: %w", installDir, err)
	}
	crcTable := crc32.MakeTable(crc32.Castagnoli)
	for _, name := range names {
		if name == "LOCK" {
			continue
		}
		f, err := p.fs.Open(filepath.Join(installDir, name))
		if err != nil {
			return fmt.Errorf("cluster: open staged empty idem pebble file %s: %w", name, err)
		}
		h := crc32.New(crcTable)
		_, copyErr := io.Copy(h, f)
		closeErr := f.Close()
		if copyErr != nil {
			return fmt.Errorf("cluster: hash staged empty idem pebble file %s: %w", name, copyErr)
		}
		if closeErr != nil {
			return fmt.Errorf("cluster: close staged empty idem pebble file %s: %w", name, closeErr)
		}
		if err := a.FinalizeSnapshotFile(SnapshotFamilyBlock, name, h.Sum32()); err != nil {
			return fmt.Errorf("cluster: finalize staged empty idem pebble file %s: %w", name, err)
		}
	}
	return nil
}
