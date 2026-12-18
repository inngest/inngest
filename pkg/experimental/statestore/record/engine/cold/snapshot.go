package cold

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"sync"
)

// BlockFileInfo describes a live on-disk cold block file pinned for raw block
// snapshot streaming.
type BlockFileInfo struct {
	BlockID      uint32
	Filename     string
	Size         int64
	IsJumbo      bool
	BlockEpoch   uint32
	BlockEpoch64 uint64
	Immutable    bool
}

// RawBlockData contains a complete raw cold block file image for bulk snapshot
// installation.
type RawBlockData struct {
	Filename string
	Data     []byte
}

// SnapshotBlocks seals the active write block (when non-empty), pins every live
// standard and Jumbo block so defragmentation and recycling cannot modify or
// truncate them during transfer, and returns their file descriptors along with
// an idempotent unpin function.
func (s *Store) SnapshotBlocks() ([]BlockFileInfo, func(), error) {
	return s.SnapshotBlocksUpTo(0)
}

// SnapshotBlocksUpTo flushes eligible pending tombstones (limited to
// WALlsn <= maxWALlsn when maxWALlsn > 0, or unfenced when maxWALlsn == 0),
// seals the active write block with writeMu locked, pins every live standard
// and Jumbo block before releasing writeMu, and returns their descriptors along
// with an idempotent unpin function.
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

	type snapEntry struct {
		blockID      uint32
		isJumbo      bool
		blockEpoch   uint32
		blockEpoch64 uint64
		immutable    bool
	}

	s.mu.Lock()
	if err := s.checkWritableLocked(); err != nil {
		s.mu.Unlock()
		return nil, nil, err
	}
	var entries []snapEntry
	var pinnedIDs []uint32
	for id, meta := range s.blocks {
		if meta.State == BlockFree || meta.recycling {
			continue
		}
		if meta.State == BlockActive && meta.LiveBytes == 0 && len(s.activeEntries) == 0 {
			continue
		}
		meta.PinnedCount++
		pinnedIDs = append(pinnedIDs, id)
		entries = append(entries, snapEntry{
			blockID:      id,
			isJumbo:      meta.State == BlockJumbo,
			blockEpoch:   uint32(meta.BlockEpoch),
			blockEpoch64: meta.BlockEpoch,
			immutable:    meta.State == BlockSealed || meta.State == BlockJumbo,
		})
	}
	s.mu.Unlock()

	sort.Slice(entries, func(i, j int) bool {
		return entries[i].blockID < entries[j].blockID
	})

	infos := make([]BlockFileInfo, 0, len(entries))
	for _, ent := range entries {
		h, err := s.acquireHandle(ent.blockID)
		if err != nil {
			s.UnpinBlocks(pinnedIDs)
			return nil, nil, fmt.Errorf("cold: open block %d for snapshot: %w", ent.blockID, err)
		}
		sz, err := h.file.Size()
		s.releaseHandle(h)
		if err != nil {
			s.UnpinBlocks(pinnedIDs)
			return nil, nil, fmt.Errorf("cold: stat block %d for snapshot: %w", ent.blockID, err)
		}
		infos = append(infos, BlockFileInfo{
			BlockID:      ent.blockID,
			Filename:     blockFileName(ent.blockID),
			Size:         sz,
			IsJumbo:      ent.isJumbo,
			BlockEpoch:   ent.blockEpoch,
			BlockEpoch64: ent.blockEpoch64,
			Immutable:    ent.immutable,
		})
	}

	var unpinOnce sync.Once
	unpin := func() {
		unpinOnce.Do(func() {
			s.UnpinBlocks(pinnedIDs)
		})
	}
	return infos, unpin, nil
}

// CachedBlockCRC returns the cached Castagnoli CRC32C checksum for an immutable
// sealed or Jumbo cold block matching (blockID, blockEpoch, size).
func (s *Store) CachedBlockCRC(blockID uint32, blockEpoch uint64, size int64) (uint32, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed || s.wiped.Load() || s.halted.Load() {
		return 0, false
	}
	slot, ok := s.blocks[blockID]
	if !ok || slot.recycling || (slot.State != BlockSealed && slot.State != BlockJumbo) {
		return 0, false
	}
	if !slot.hasCachedCRC || slot.BlockEpoch != blockEpoch || slot.cachedCRCEpoch != blockEpoch || slot.cachedCRCSize != size {
		return 0, false
	}
	return slot.cachedCRC32C, true
}

// SetCachedBlockCRC stores a computed Castagnoli CRC32C checksum for an
// immutable sealed or Jumbo cold block matching (blockID, blockEpoch).
func (s *Store) SetCachedBlockCRC(blockID uint32, blockEpoch uint64, size int64, crc uint32) {
	if size < 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.wiped.Load() || s.halted.Load() {
		return
	}
	slot, ok := s.blocks[blockID]
	if !ok || slot.recycling || (slot.State != BlockSealed && slot.State != BlockJumbo) {
		return
	}
	if slot.BlockEpoch != blockEpoch {
		return
	}
	slot.cachedCRC32C = crc
	slot.cachedCRCSize = size
	slot.cachedCRCEpoch = blockEpoch
	slot.hasCachedCRC = true
}

// ReadBlockChunk reads up to len(buf) bytes from cold block file filename at
// byte offset off through the store's sys.FileStore and I/O pool.
func (s *Store) ReadBlockChunk(filename string, off int64, buf []byte) (int, error) {
	blockID, ok := parseBlockFileName(filename)
	if !ok {
		return 0, fmt.Errorf("%w: invalid block filename %q", ErrInvalidColdLoc, filename)
	}
	if off < 0 {
		return 0, fmt.Errorf("%w: negative offset %d", ErrInvalidColdLoc, off)
	}
	if err := s.beginOp(); err != nil {
		return 0, err
	}
	defer s.endOp()

	h, err := s.acquireHandle(blockID)
	if err != nil {
		return 0, err
	}
	defer s.releaseHandle(h)

	n, err := s.io.Pread(h.file, buf, off)
	if n > 0 {
		adviseDontNeed(h.file, off, int64(n))
	}
	return n, err
}

// Wipe closes cached block file handles, deletes every blk-*.dat file in the
// cold FileStore, syncs the directory, and resets all in-memory block tracking
// structures so incoming snapshot blocks can be installed cleanly. Non-block
// files in the same directory (such as lock files or aux spill segments) are
// preserved.
func (s *Store) Wipe() error {
	return s.wipeInternal(false)
}

// WipeForInstall wipes local cold block files to prepare for snapshot
// installation even when the store previously latched ErrColdHalted. The halt
// latch remains intact until ClearHaltOnInstallComplete is called on install
// completion.
func (s *Store) WipeForInstall() error {
	return s.wipeInternal(true)
}

func (s *Store) wipeInternal(allowHalted bool) error {
	if err := s.beginOp(); err != nil {
		return err
	}
	defer s.endOp()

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
	// Clear all cached CRCs before removing any block files so a partial wipe
	// error cannot leave stale cached CRCs for deleted blocks.
	s.mu.Lock()
	for _, slot := range s.blocks {
		slot.clearCachedCRC()
	}
	s.mu.Unlock()
	_ = s.closeAllHandles(false)

	names, err := s.fs.List()
	if err != nil {
		return fmt.Errorf("cold: list dir for wipe: %w", err)
	}
	for _, name := range names {
		if _, ok := parseBlockFileName(name); !ok {
			continue
		}
		if rmErr := s.fs.Remove(name); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return s.latchHalt(rmErr)
		}
	}
	if err := s.io.SyncDir(s.fs); err != nil {
		return s.latchHalt(err)
	}

	s.mu.Lock()
	var resetErr error
	s.blocks = make(map[uint32]*blockSlot)
	s.resetLargeRunsLocked()
	s.freeBlocks = nil
	s.recycledMaxEpoch = make(map[uint32]uint64)
	if err := s.runBlockIdx.reset(0); err != nil && resetErr == nil {
		resetErr = err
	}
	if err := s.tombBlockIdx.reset(0); err != nil && resetErr == nil {
		resetErr = err
	}
	s.nextBlockID = 1
	s.activeBlockID = 0
	s.activeCursor = 0
	s.activeEntries = nil
	s.activeMaxWriteSeq = 0
	s.pendingTombstones = nil
	s.pendingFreeJumbos = nil
	s.tombInFlight = 0
	s.recycleQueue = nil
	s.mu.Unlock()
	return resetErr
}

// WriteBlockFile writes a raw data chunk into cold block file filename at byte
// offset off through the store's sys.FileStore. Safe to call concurrently
// across disjoint block files (or disjoint offsets within a block) during
// snapshot installation. Call FinalizeBlockFile after all chunks for filename
// have been written, followed by a single SyncColdDir once all blocks are
// finalized.
func (s *Store) WriteBlockFile(filename string, off int64, data []byte) error {
	return s.writeBlockFileInternal(filename, off, data, false)
}

// WriteBlockFileForInstall writes a raw snapshot block chunk during snapshot
// installation even if the prior cold store latched ErrColdHalted.
func (s *Store) WriteBlockFileForInstall(filename string, off int64, data []byte) error {
	return s.writeBlockFileInternal(filename, off, data, true)
}

func (s *Store) writeBlockFileInternal(filename string, off int64, data []byte, allowHalted bool) error {
	blockID, ok := parseBlockFileName(filename)
	if !ok {
		return fmt.Errorf("%w: invalid block filename %q", ErrInvalidColdLoc, filename)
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
	s.mu.Lock()
	if slot, exists := s.blocks[blockID]; exists {
		slot.clearCachedCRC()
	}
	s.mu.Unlock()
	h, err := s.acquireHandle(blockID)
	if err != nil {
		return err
	}
	defer s.releaseHandle(h)

	if len(data) == 0 {
		return nil
	}
	return s.pwriteFull(h.file, data, off)
}

// FinalizeBlockFile durably Fdatasyncs block file filename and advises the OS
// page cache to drop its pages after chunked installation completes. Call
// SyncColdDir once after finalizing all snapshot blocks (Reload and
// ResetAndRecover also sync the directory once before returning).
func (s *Store) FinalizeBlockFile(filename string) error {
	return s.finalizeBlockFileInternal(filename, false)
}

// FinalizeBlockFileForInstall durably syncs a transferred snapshot block file
// during snapshot installation even if the prior cold store latched ErrColdHalted.
func (s *Store) FinalizeBlockFileForInstall(filename string) error {
	return s.finalizeBlockFileInternal(filename, true)
}

func (s *Store) finalizeBlockFileInternal(filename string, allowHalted bool) error {
	blockID, ok := parseBlockFileName(filename)
	if !ok {
		return fmt.Errorf("%w: invalid block filename %q", ErrInvalidColdLoc, filename)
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
	s.mu.Lock()
	if slot, exists := s.blocks[blockID]; exists {
		slot.clearCachedCRC()
	}
	s.mu.Unlock()
	h, err := s.acquireHandle(blockID)
	if err != nil {
		return err
	}
	if err := s.io.Fdatasync(h.file); err != nil {
		s.releaseHandle(h)
		return s.latchHalt(err)
	}
	adviseDontNeed(h.file, 0, 0)
	s.releaseHandle(h)
	return nil
}

// RemoveBlockFile evicts any cached handle for filename and deletes the block
// file from the cold store (used to discard a corrupt staged snapshot block
// before exposing it).
func (s *Store) RemoveBlockFile(filename string) error {
	blockID, ok := parseBlockFileName(filename)
	if !ok {
		return fmt.Errorf("%w: invalid block filename %q", ErrInvalidColdLoc, filename)
	}
	if err := s.beginOp(); err != nil {
		return err
	}
	defer s.endOp()

	s.mu.Lock()
	if slot, exists := s.blocks[blockID]; exists {
		slot.clearCachedCRC()
	}
	s.mu.Unlock()
	s.evictHandle(blockID)
	if err := s.fs.Remove(filename); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return s.io.SyncDir(s.fs)
}

// SyncColdDir durably syncs the cold block directory once so newly created or
// finalized snapshot block files survive power loss.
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

// InstallSnapshotBlocks wipes existing cold block files and durably installs
// every block image in blocks through the store's sys.FileStore, syncing the
// cold directory once at the end. Call Reload or ResetAndRecover afterwards to
// rebuild in-memory block metadata.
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
	if len(blocks) > 0 {
		if err := s.SyncColdDir(); err != nil {
			return err
		}
	}
	return nil
}

// Reload re-runs cold recovery over the block files currently on disk,
// rebuilding the block table, free list, and active block state, and returns
// all live recovered runs sorted by RunID.
func (s *Store) Reload() ([]RecoveredRun, error) {
	var runs []RecoveredRun
	_, _, _, err := s.recoverInternal(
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

// ResetAndRecover is an alias for Reload that rebuilds all cold store metadata
// from the installed block files and returns the recovered live runs.
func (s *Store) ResetAndRecover() ([]RecoveredRun, error) {
	return s.Reload()
}
