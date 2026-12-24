package cold

import (
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"sort"
	"sync"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
)

// BlockFileInfo describes a live sealed coldlog segment pinned for snapshot transfer.
type BlockFileInfo struct {
	BlockID        uint64
	Filename       string
	Size           int64
	IsJumbo        bool
	BlockEpoch     uint32
	BlockEpoch64   uint64
	Immutable      bool
	FullFileCRC32C uint32
	StreamKind     coldlog.StreamKind
}

// RawBlockData contains a complete raw cold segment image for bulk snapshot installation.
type RawBlockData struct {
	Filename string
	Data     []byte
}

// SnapshotBlocks seals all active segments, pins every live segment in coldlog,
// and returns their file descriptors with an idempotent unpin function.
func (s *Store) SnapshotBlocks() ([]BlockFileInfo, func(), error) {
	return s.SnapshotBlocksUpTo(0)
}

// SnapshotBlocksUpTo flushes eligible pending tombstones up to maxWALlsn,
// seals all non-empty active segments under writeMu, pins all live sealed
// segments in coldlog before releasing writeMu, and returns their descriptors
// along with an idempotent unpin function.
func (s *Store) SnapshotBlocksUpTo(maxWALlsn uint64) ([]BlockFileInfo, func(), error) {
	if err := s.beginOp(); err != nil {
		return nil, nil, err
	}
	defer s.endOp()

	var flushed []TombstoneEntry
	defer func() {
		s.notifyTombstonesFlushed(flushed)
	}()

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if err := s.checkWritable(); err != nil {
		return nil, nil, err
	}

	var err error
	flushed, err = s.sealActiveBlockUpToWriteLocked(maxWALlsn, maxWALlsn > 0)
	if err != nil {
		return nil, nil, err
	}

	snapPin, err := s.clog.BeginPinSnapshot()
	if err != nil {
		return nil, nil, s.mapColdLogWriteErr(err)
	}

	ids := snapPin.SegmentIDs()
	infos := make([]BlockFileInfo, 0, len(ids))
	for _, id := range ids {
		info, ok := s.clog.SegmentInfo(id)
		if !ok || !info.Sealed {
			continue
		}
		isOver := info.Flags&coldlog.SegFlagOversizedSingle != 0 || info.StreamKind == StreamKindRunOversized
		infos = append(infos, BlockFileInfo{
			BlockID:        id,
			Filename:       segmentFileName(id),
			Size:           int64(info.FileSize),
			IsJumbo:        isOver,
			BlockEpoch:     uint32(id),
			BlockEpoch64:   id,
			Immutable:      true,
			FullFileCRC32C: info.FullFileCRC32C,
			StreamKind:     info.StreamKind,
		})
	}
	sort.Slice(infos, func(i, j int) bool {
		return infos[i].BlockID < infos[j].BlockID
	})

	var unpinOnce sync.Once
	unpin := func() {
		unpinOnce.Do(func() {
			snapPin.Release()
		})
	}
	return infos, unpin, nil
}

// SegmentWireCRC32C computes the full-file Castagnoli wire CRC32C of sealed
// segment segID via strictly 1 x 4 KiB Pread of its footer page:
//
//	crc32.Update(info.FullFileCRC32C, crc32cTable, footerPage)
//
// Results are cached per immutable sealed segment for zero-I/O repeat snapshots.
func (s *Store) SegmentWireCRC32C(segID uint64) (uint32, error) {
	if err := s.beginOp(); err != nil {
		return 0, err
	}
	defer s.endOp()

	s.mu.RLock()
	if m, ok := s.segMeta[segID]; ok && m.hasWireCRC {
		c := m.wireCRC32C
		s.mu.RUnlock()
		return c, nil
	}
	s.mu.RUnlock()

	info, ok := s.clog.SegmentInfo(segID)
	if !ok {
		return 0, ErrInvalidColdLoc
	}
	if !info.Sealed || info.FileSize < coldlog.HeaderSize+coldlog.FooterSize {
		return 0, ErrCorruptData
	}
	footerOff := int64(info.FileSize) - coldlog.FooterSize
	footerPage, _, err := s.clog.ReadSegmentChunk(segID, footerOff, coldlog.FooterSize)
	if err != nil {
		return 0, s.mapColdLogReadErr(err)
	}
	if len(footerPage) != coldlog.FooterSize {
		s.latchHaltBoth(ErrCorruptData)
		return 0, ErrCorruptData
	}
	wireCRC := crc32.Update(info.FullFileCRC32C, crc32cTable, footerPage)

	s.mu.Lock()
	if !s.closed {
		m := s.ensureSegMetaLocked(segID, info.StreamKind, info.Flags&coldlog.SegFlagOversizedSingle != 0)
		m.wireCRC32C = wireCRC
		m.hasWireCRC = true
	}
	s.mu.Unlock()
	return wireCRC, nil
}

// CachedBlockCRC returns the cached Castagnoli wire CRC32C for sealed segment segID.
func (s *Store) CachedBlockCRC(segID uint64, blockEpoch uint64, size int64) (uint32, bool) {
	if size < 0 || blockEpoch != segID || s.Halted() || s.wiped.Load() {
		return 0, false
	}
	info, ok := s.clog.SegmentInfo(segID)
	if !ok || !info.Sealed || int64(info.FileSize) != size {
		return 0, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return 0, false
	}
	m, ok := s.segMeta[segID]
	if !ok || !m.hasWireCRC {
		return 0, false
	}
	return m.wireCRC32C, true
}

// SetCachedBlockCRC stores a computed Castagnoli wire CRC32C for sealed segment segID.
func (s *Store) SetCachedBlockCRC(segID uint64, blockEpoch uint64, size int64, crc uint32) {
	if size < 0 || blockEpoch != segID || s.Halted() || s.wiped.Load() {
		return
	}
	info, ok := s.clog.SegmentInfo(segID)
	if !ok || !info.Sealed || int64(info.FileSize) != size {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	m := s.ensureSegMetaLocked(segID, info.StreamKind, info.Flags&coldlog.SegFlagOversizedSingle != 0)
	m.wireCRC32C = crc
	m.hasWireCRC = true
}

// SegmentsDigest returns the deterministic 64-bit FNV-1a digest over all
// currently sealed segments in coldlog.
func (s *Store) SegmentsDigest() uint64 {
	if s.clog == nil {
		return 0
	}
	return coldlog.SegmentsDigest(s.clog.ListSegments())
}

// SegmentsDigestFromBlocks computes the deterministic 64-bit FNV-1a digest
// over the exact pinned sealed blocks of a snapshot cut.
func SegmentsDigestFromBlocks(blocks []BlockFileInfo) uint64 {
	if len(blocks) == 0 {
		return 0
	}
	segs := make([]coldlog.SegmentInfo, 0, len(blocks))
	for _, b := range blocks {
		segs = append(segs, coldlog.SegmentInfo{
			SegmentID:      b.BlockID,
			FileSize:       uint64(b.Size),
			FullFileCRC32C: b.FullFileCRC32C,
			Sealed:         true,
		})
	}
	return coldlog.SegmentsDigest(segs)
}

// --- Live-Move Hooks for Seam 6.1c ---

// BeginMovePin pins the requested durable sealed segments for live transfer.
func (s *Store) BeginMovePin(segIDs []uint64) (*coldlog.MovePin, error) {
	if err := s.beginOp(); err != nil {
		return nil, err
	}
	defer s.endOp()
	if err := s.checkWritable(); err != nil {
		return nil, err
	}
	mp, err := s.clog.BeginMovePin(segIDs)
	if err != nil {
		return nil, s.mapColdLogReadErr(err)
	}
	return mp, nil
}

// PinAllDurableForMove pins all currently sealed durable segments for live move transfer.
func (s *Store) PinAllDurableForMove() (*coldlog.MovePin, error) {
	if err := s.beginOp(); err != nil {
		return nil, err
	}
	defer s.endOp()
	if err := s.checkWritable(); err != nil {
		return nil, err
	}
	mp, err := s.clog.PinAllDurableForMove()
	if err != nil {
		return nil, s.mapColdLogReadErr(err)
	}
	return mp, nil
}

// NewImportSegmentWriter starts a streaming segment import writer for segID.
func (s *Store) NewImportSegmentWriter(segID uint64) (*coldlog.ImportSegmentWriter, error) {
	if err := s.beginOp(); err != nil {
		return nil, err
	}
	defer s.endOp()
	w, err := s.clog.NewImportSegmentWriter(segID)
	if err != nil {
		return nil, s.mapColdLogWriteErr(err)
	}
	return w, nil
}

// ReadSegmentChunk reads raw bytes from sealed segment segID via coldlog.
func (s *Store) ReadSegmentChunk(segID uint64, offset int64, maxBytes int) ([]byte, bool, error) {
	if err := s.beginOp(); err != nil {
		return nil, false, err
	}
	defer s.endOp()
	data, eof, err := s.clog.ReadSegmentChunk(segID, offset, maxBytes)
	if err != nil {
		return nil, false, s.mapColdLogReadErr(err)
	}
	return data, eof, nil
}

// ReadBlockChunk reads up to len(buf) bytes from sealed segment file filename
// at byte offset off via coldlog.
func (s *Store) ReadBlockChunk(filename string, off int64, buf []byte) (int, error) {
	segID, ok := parseSegmentFileName(filename)
	if !ok {
		return 0, fmt.Errorf("%w: invalid segment filename %q", ErrInvalidColdLoc, filename)
	}
	if off < 0 {
		return 0, fmt.Errorf("%w: negative offset %d", ErrInvalidColdLoc, off)
	}
	if err := s.beginOp(); err != nil {
		return 0, err
	}
	defer s.endOp()

	if len(buf) == 0 {
		return 0, nil
	}
	data, eof, err := s.clog.ReadSegmentChunk(segID, off, len(buf))
	if err != nil {
		return 0, s.mapColdLogReadErr(err)
	}
	n := copy(buf, data)
	if eof && n == 0 {
		return 0, io.EOF
	}
	if eof {
		return n, io.EOF
	}
	return n, nil
}

// --- Wipe & Streaming Snapshot Install ---

// Wipe wipes all local cold segment files and resets in-memory tracking.
func (s *Store) Wipe() error {
	return s.wipeInternal(false)
}

// WipeForInstall wipes local cold segment files to prepare for snapshot
// installation even when the store previously latched ErrColdHalted.
func (s *Store) WipeForInstall() error {
	return s.wipeInternal(true)
}

func (s *Store) wipeInternal(allowHalted bool) error {
	if err := s.beginOp(); err != nil {
		return err
	}
	defer s.endOp()

	s.abortAllImportWriters()

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if allowHalted {
		s.mu.RLock()
		closed := s.closed
		s.mu.RUnlock()
		if closed {
			return ErrStoreClosed
		}
	} else if err := s.checkWritable(); err != nil {
		return err
	}

	s.wiped.Store(true)

	// Release any retained read pins before BeginInstall / reopen so coldlog
	// does not wait on stale pins.
	s.mu.Lock()
	pins := s.drainAllReadPinsLocked()
	s.mu.Unlock()
	for _, rp := range pins {
		rp.Release()
	}

	// If coldlog previously latched ErrColdHalted (e.g., from a local corrupt
	// read), close and reopen it in install mode so BeginInstall can wipe the
	// damaged local segments cleanly while cold.Store keeps its halt latch
	// until ClearHaltOnInstallComplete.
	if allowHalted && s.clog != nil && s.clog.HaltedErr() != nil {
		_ = s.clog.Close()
		if err := installmarker.Write(s.markerFS); err != nil {
			return s.latchHalt(err)
		}
		fresh, err := coldlog.OpenForInstall(s.clogCfg)
		if err != nil {
			return s.latchHalt(err)
		}
		s.clog = fresh
	}

	if err := s.clog.BeginInstall(); err != nil {
		return s.mapColdLogWriteErr(err)
	}

	s.mu.Lock()
	var resetErr error
	s.segMeta = make(map[uint64]*segMetaEntry)
	s.resetLargeRunsLocked()
	if err := s.runSegIdx.reset(0); err != nil && resetErr == nil {
		resetErr = err
	}
	if err := s.tombSegIdx.reset(0); err != nil && resetErr == nil {
		resetErr = err
	}
	s.pendingTombstones = nil
	s.pendingFreeOversized = nil
	s.recycleQueue = nil
	s.pendingPruneSegs = make(map[uint64]*pendingPruneEntry)
	s.activeDataSegID = 0
	s.mu.Unlock()
	return resetErr
}

// WriteBlockFile writes a raw segment chunk during snapshot installation.
func (s *Store) WriteBlockFile(filename string, off int64, data []byte) error {
	return s.writeBlockFileInternal(filename, off, data, false)
}

// WriteBlockFileForInstall writes a raw segment chunk during snapshot
// installation even when the store previously latched ErrColdHalted.
func (s *Store) WriteBlockFileForInstall(filename string, off int64, data []byte) error {
	return s.writeBlockFileInternal(filename, off, data, true)
}

func (s *Store) writeBlockFileInternal(filename string, off int64, data []byte, allowHalted bool) error {
	segID, ok := parseSegmentFileName(filename)
	if !ok {
		return fmt.Errorf("%w: invalid segment filename %q", ErrInvalidColdLoc, filename)
	}
	if off < 0 {
		return fmt.Errorf("%w: negative offset %d", ErrInvalidColdLoc, off)
	}
	if err := s.beginOp(); err != nil {
		return err
	}
	defer s.endOp()

	if allowHalted {
		s.mu.RLock()
		closed := s.closed
		s.mu.RUnlock()
		if closed {
			return ErrStoreClosed
		}
	} else if err := s.checkWritable(); err != nil {
		return err
	}

	s.importMu.Lock()
	st := s.importWriters[segID]
	if st == nil {
		st = &importSegmentState{}
		s.importWriters[segID] = st
	}
	s.importMu.Unlock()

	st.mu.Lock()
	defer st.mu.Unlock()

	if st.writer == nil {
		w, err := s.clog.NewImportSegmentWriter(segID)
		if err != nil {
			return s.mapColdLogWriteErr(err)
		}
		st.writer = w
		st.crc = 0
	}

	if len(data) == 0 {
		return nil
	}
	curOff := st.writer.Offset()
	if err := st.writer.WriteChunk(off, data); err != nil {
		return s.mapColdLogWriteErr(err)
	}
	// Update incremental wire CRC32C only for newly accepted suffix bytes.
	newOff := st.writer.Offset()
	if newOff > curOff {
		startIdx := curOff - off
		endIdx := newOff - off
		st.crc = crc32.Update(st.crc, crc32cTable, data[startIdx:endIdx])
	}
	return nil
}

// FinalizeBlockFile finalizes a streamed segment without an external wire CRC check.
func (s *Store) FinalizeBlockFile(filename string) error {
	return s.finalizeBlockFileInternal(filename, 0, false, false)
}

// FinalizeBlockFileForInstall finalizes a streamed segment during install without
// an external wire CRC check (still validating coldlog header+footer+FullFileCRC32C).
func (s *Store) FinalizeBlockFileForInstall(filename string) error {
	return s.finalizeBlockFileInternal(filename, 0, false, true)
}

// FinalizeBlockFileWithChecksumForInstall validates both expectedCRC32C (wire CRC)
// and coldlog's ImportSegmentWriter.Finalize() (header+footer+FullFileCRC32C+MetaIndexCRC32C)
// before atomically installing the segment.
func (s *Store) FinalizeBlockFileWithChecksumForInstall(filename string, expectedCRC32C uint32) error {
	return s.finalizeBlockFileInternal(filename, expectedCRC32C, true, true)
}

func (s *Store) finalizeBlockFileInternal(filename string, expectedCRC32C uint32, checkWireCRC bool, allowHalted bool) error {
	segID, ok := parseSegmentFileName(filename)
	if !ok {
		return fmt.Errorf("%w: invalid segment filename %q", ErrInvalidColdLoc, filename)
	}
	if err := s.beginOp(); err != nil {
		return err
	}
	defer s.endOp()

	if allowHalted {
		s.mu.RLock()
		closed := s.closed
		s.mu.RUnlock()
		if closed {
			return ErrStoreClosed
		}
	} else if err := s.checkWritable(); err != nil {
		return err
	}

	s.importMu.Lock()
	st := s.importWriters[segID]
	delete(s.importWriters, segID)
	s.importMu.Unlock()

	if st == nil {
		return fmt.Errorf("%w: segment %q has no active import writer", ErrCorruptData, filename)
	}

	st.mu.Lock()
	defer st.mu.Unlock()

	if st.writer == nil {
		return fmt.Errorf("%w: segment %q import writer already closed", ErrCorruptData, filename)
	}
	w := st.writer
	gotWireCRC := st.crc
	st.writer = nil

	if checkWireCRC && gotWireCRC != expectedCRC32C {
		_ = w.Abort()
		return fmt.Errorf("%w: cold segment %q checksum 0x%08x != expected 0x%08x", ErrCorruptData, filename, gotWireCRC, expectedCRC32C)
	}

	info, err := w.Finalize()
	if err != nil {
		if errors.Is(err, coldlog.ErrCorruptSegment) || errors.Is(err, coldlog.ErrCorruptRecord) {
			return fmt.Errorf("%w: %w", ErrCorruptData, err)
		}
		return s.mapColdLogWriteErr(err)
	}

	s.mu.Lock()
	if !s.closed {
		m := s.ensureSegMetaLocked(info.SegmentID, info.StreamKind, info.Flags&coldlog.SegFlagOversizedSingle != 0)
		m.wireCRC32C = gotWireCRC
		m.hasWireCRC = true
	}
	s.mu.Unlock()
	return nil
}

// RemoveBlockFile aborts any active import writer for filename and deletes
// the file from the cold store directory.
func (s *Store) RemoveBlockFile(filename string) error {
	segID, ok := parseSegmentFileName(filename)
	if !ok {
		return fmt.Errorf("%w: invalid segment filename %q", ErrInvalidColdLoc, filename)
	}
	if err := s.beginOp(); err != nil {
		return err
	}
	defer s.endOp()

	s.importMu.Lock()
	st := s.importWriters[segID]
	delete(s.importWriters, segID)
	s.importMu.Unlock()
	if st != nil {
		st.mu.Lock()
		if st.writer != nil {
			_ = st.writer.Abort()
			st.writer = nil
		}
		st.mu.Unlock()
	}

	if err := s.fs.Remove(filename); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return s.io.SyncDir(s.fs)
}

// SyncColdDir durably syncs the cold directory.
func (s *Store) SyncColdDir() error {
	if err := s.beginOp(); err != nil {
		return err
	}
	defer s.endOp()

	if err := s.checkWritable(); err != nil {
		return err
	}
	if err := s.io.SyncDir(s.fs); err != nil {
		return s.latchHalt(err)
	}
	return nil
}

// InstallSnapshotBlocks wipes existing segment files and durably installs
// every segment image in blocks through ImportSegmentWriter + CommitInstall.
func (s *Store) InstallSnapshotBlocks(blocks []RawBlockData) error {
	if err := s.Wipe(); err != nil {
		return err
	}
	for _, b := range blocks {
		if err := s.WriteBlockFile(b.Filename, 0, b.Data); err != nil {
			return err
		}
		if err := s.FinalizeBlockFile(b.Filename); err != nil {
			return err
		}
	}
	if err := s.clog.CommitInstall(); err != nil {
		return err
	}
	s.wiped.Store(false)
	return nil
}

// Reload re-runs cold recovery over the segments currently on disk and returns
// all live recovered runs sorted by RunID. If an install is in progress (from
// Wipe + WriteBlockFile + FinalizeBlockFile), Reload commits the install first.
func (s *Store) Reload() ([]RecoveredRun, error) {
	if s.wiped.Load() {
		if err := s.clog.CommitInstall(); err != nil {
			return nil, s.mapColdLogWriteErr(err)
		}
		s.wiped.Store(false)
	}
	var runs []RecoveredRun
	_, _, _, err := s.recoverInternalWithOpts(
		false,
		false,
		false,
		func(liveCount int) {
			runs = make([]RecoveredRun, 0, liveCount)
		},
		func(rr RecoveredRun) error {
			runs = append(runs, rr)
			return nil
		},
		nil,
	)
	if err != nil {
		return nil, err
	}
	sort.Slice(runs, func(i, j int) bool {
		return runs[i].RunID.Compare(runs[j].RunID) < 0
	})
	return runs, nil
}

// ResetAndRecover is an alias for Reload.
func (s *Store) ResetAndRecover() ([]RecoveredRun, error) {
	return s.Reload()
}
