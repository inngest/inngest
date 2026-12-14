package coldqueue

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// ErrInstallMarkerIndeterminate is wrapped by WriteInstallMarker and
// WriteQuarantineMarker when the marker's on-disk presence cannot be ruled out
// after a failure (listing failed before open, the marker already existed
// before a failed rewrite, or cleanup removal / SyncDir failed after a failed
// write/fdatasync/close/syncdir). Callers must keep the shard fenced in
// NeedsCatchup without releasing its shared WAL floor until a clean snapshot
// install or durable marker write resolves the state.
var ErrInstallMarkerIndeterminate = errors.New("coldqueue: install marker state indeterminate")

// SnapshotEngineTag returns the coldqueue catchup snapshot format identifier.
func (s *ODirectFIFOWheelStore) SnapshotEngineTag() string {
	return SnapshotEngineTagODirect
}

// NeedsCatchup reports whether the local store requires a snapshot catchup
// install before serving reads/writes (stays true across restarts until
// ResetFromSnapshot succeeds).
func (s *ODirectFIFOWheelStore) NeedsCatchup() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.needsCatchup
}

// HasInstallMarker reports whether coldqueue.install.inprogress currently
// exists in the store's FileStore.
func (s *ODirectFIFOWheelStore) HasInstallMarker() bool {
	return s.fileExists(InstallMarkerFile)
}

// HasQuarantineMarker reports whether coldqueue.quarantine.inprogress currently
// exists in the store's FileStore.
func (s *ODirectFIFOWheelStore) HasQuarantineMarker() bool {
	return s.fileExists(QuarantineMarkerFile)
}

// HasBlockFiles reports whether any qblk-*.dat block file currently exists in
// the store's FileStore.
func (s *ODirectFIFOWheelStore) HasBlockFiles() (bool, error) {
	names, err := s.fs.List()
	if err != nil {
		return false, err
	}
	for _, name := range names {
		if _, ok := parseBlockFileName(name); ok {
			return true, nil
		}
	}
	return false, nil
}

// WriteInstallMarker durably writes coldqueue.install.inprogress (Fdatasync +
// SyncDir) and marks NeedsCatchup() == true so any crash before
// ResetFromSnapshot finishes is detected on reopen.
func (s *ODirectFIFOWheelStore) WriteInstallMarker() error {
	return s.writeMarker(InstallMarkerFile, "install")
}

// WriteQuarantineMarker durably writes coldqueue.quarantine.inprogress
// (Fdatasync + SyncDir) and marks NeedsCatchup() == true so a crash between
// quarantining cold blocks and quarantining ColdIndex unconditionally finishes
// quarantine on reopen without false-quarantining mid-snapshot installs.
func (s *ODirectFIFOWheelStore) WriteQuarantineMarker() error {
	return s.writeMarker(QuarantineMarkerFile, "quarantine")
}

// RemoveQuarantineMarker durably removes coldqueue.quarantine.inprogress (with
// SyncDir) while leaving NeedsCatchup() and coldqueue.install.inprogress
// intact.
func (s *ODirectFIFOWheelStore) RemoveQuarantineMarker() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrStoreClosed
	}
	s.beginOffLockIOLocked()
	s.mu.Unlock()

	rmErr := removeFileIgnoreNotExist(s.fs, QuarantineMarkerFile)
	var syncErr error
	if rmErr == nil {
		syncErr = s.io.SyncDir(s.fs)
	}

	s.mu.Lock()
	s.endOffLockIOLocked()
	closed := s.closed
	s.mu.Unlock()

	if rmErr != nil {
		return fmt.Errorf("coldqueue: remove quarantine marker: %w", rmErr)
	}
	if syncErr != nil {
		return fmt.Errorf("coldqueue: syncdir after removing quarantine marker: %w", syncErr)
	}
	if closed {
		return ErrStoreClosed
	}
	return nil
}

func (s *ODirectFIFOWheelStore) writeMarker(fileName, kind string) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrStoreClosed
	}
	s.beginOffLockIOLocked()
	s.mu.Unlock()

	err := s.writeMarkerFile(fileName, kind)

	s.mu.Lock()
	s.endOffLockIOLocked()
	if err != nil {
		if errors.Is(err, ErrInstallMarkerIndeterminate) && !s.closed {
			s.needsCatchup = true
		}
		s.mu.Unlock()
		return err
	}
	if s.closed {
		s.mu.Unlock()
		return ErrStoreClosed
	}
	s.needsCatchup = true
	s.mu.Unlock()
	return nil
}

func (s *ODirectFIFOWheelStore) writeMarkerFile(fileName, kind string) error {
	names, listErr := s.fs.List()
	if listErr != nil {
		return fmt.Errorf("coldqueue: list dir before %s marker (%w): %w", kind, ErrInstallMarkerIndeterminate, listErr)
	}
	existed := false
	for _, n := range names {
		if n == fileName {
			existed = true
			break
		}
	}
	cleanup := func(op string, opErr error) error {
		if existed {
			return fmt.Errorf("coldqueue: %s %s marker (%w): %w", op, kind, ErrInstallMarkerIndeterminate, opErr)
		}
		if rmErr := removeFileIgnoreNotExist(s.fs, fileName); rmErr != nil {
			return fmt.Errorf("coldqueue: %s %s marker (%w): %w (cleanup remove: %w)", op, kind, ErrInstallMarkerIndeterminate, opErr, rmErr)
		}
		if syncErr := s.io.SyncDir(s.fs); syncErr != nil {
			return fmt.Errorf("coldqueue: %s %s marker (%w): %w (cleanup syncdir: %w)", op, kind, ErrInstallMarkerIndeterminate, opErr, syncErr)
		}
		return fmt.Errorf("coldqueue: %s %s marker: %w", op, kind, opErr)
	}

	f, err := s.fs.Open(fileName)
	if err != nil {
		if existed {
			return fmt.Errorf("coldqueue: open %s marker (%w): %w", kind, ErrInstallMarkerIndeterminate, err)
		}
		return fmt.Errorf("coldqueue: open %s marker: %w", kind, err)
	}
	page := encodeInstallMarkerPage()
	if err := s.pwriteFull(f, page[:], 0); err != nil {
		_ = f.Close()
		return cleanup("write", err)
	}
	if err := s.io.Fdatasync(f); err != nil {
		_ = f.Close()
		return cleanup("fdatasync", err)
	}
	if err := f.Close(); err != nil {
		return cleanup("close", err)
	}
	if err := s.io.SyncDir(s.fs); err != nil {
		return cleanup("syncdir", err)
	}
	return nil
}

// PinSnapshotWithHandle flushes all buffered slabs/pages, seals active blocks
// so pinned files remain immutable under concurrent writes, pins every live
// block with a unique pinID, and returns their SnapshotFile descriptors along
// with an idempotent unpin function.
func (s *ODirectFIFOWheelStore) PinSnapshotWithHandle(minSnapLSN uint64) (uint64, uint64, []SnapshotFile, func(), error) {
	s.mu.Lock()
	muLocked := true
	defer func() {
		if muLocked {
			s.mu.Unlock()
		}
	}()
	if err := s.checkOpenLocked(); err != nil {
		return 0, 0, nil, nil, err
	}

	flushAndSealLocked := func() error {
		// Run bounded passes so slabs/writers/dedicated buffers opened while
		// earlier passes ran off-lock are also sealed before pinning, without
		// risking starvation under continuous concurrent writers.
		const maxSealPasses = 4
		for pass := 0; pass < maxSealPasses; pass++ {
			if err := s.checkOpenLocked(); err != nil {
				return err
			}
			// Wait for any in-flight staging-slab pop outside s.mu so flushed slabs never double-deliver.
			for {
				var waitCh chan struct{}
				for slab := s.stagingHead; slab != nil; slab = slab.lruNext {
					if slab.popping && slab.popDone != nil {
						waitCh = slab.popDone
						break
					}
				}
				if waitCh == nil {
					break
				}
				s.mu.Unlock()
				<-waitCh
				s.mu.Lock()
				if err := s.checkOpenLocked(); err != nil {
					return err
				}
			}

			// 1. Collect and flush all in-RAM staging slabs across all vshards
			// (disk writes & Fdatasync run strictly outside s.mu).
			var slabs []*stagingSlab
			for slab := s.stagingHead; slab != nil; slab = slab.lruNext {
				slabs = append(slabs, slab)
			}
			for _, slab := range slabs {
				if _, err := s.flushStagingSlabLocked(slab, false); err != nil {
					return err
				}
			}

			// 2. Collect and seal all active 0x11 shared writers (FIFO + Wheel pools)
			// so future writes allocate new blocks and never mutate any block pinned by
			// this snapshot (disk writes & Fdatasync run strictly outside s.mu).
			var sharedWriters []*sharedBlockWriter
			for _, w := range s.activeSharedFIFO {
				sharedWriters = append(sharedWriters, w)
			}
			for _, w := range s.activeSharedWheel {
				sharedWriters = append(sharedWriters, w)
			}
			for _, w := range sharedWriters {
				if err := s.sealSharedWriterLocked(w); err != nil {
					return err
				}
			}

			// 3. Collect and seal all active 0x10 FIFO and 0x12 Wheel dedicated write buffers
			// into a slice before releasing s.mu for disk writes & Fdatasync.
			var dbs []*dedicatedBuf
			for db := s.dedicatedHead; db != nil; db = db.lruNext {
				dbs = append(dbs, db)
			}
			for _, db := range dbs {
				if err := s.flushDedicatedLocked(db, true); err != nil {
					return err
				}
			}
			if err := s.checkOpenLocked(); err != nil {
				return err
			}
			if s.stagingHead == nil && len(s.activeSharedFIFO) == 0 && len(s.activeSharedWheel) == 0 && s.dedicatedHead == nil {
				return nil
			}
		}
		return s.checkOpenLocked()
	}

	computeSnapLSNLocked := func() (uint64, bool) {
		actual := s.maxPersistedLSN
		hasPayload := false
		for _, ckpt := range s.ckptData {
			if len(ckpt.Payload) > 0 {
				if !hasPayload || ckpt.CheckpointLSN < actual {
					actual = ckpt.CheckpointLSN
				}
				hasPayload = true
			}
		}
		if actual > s.maxPersistedLSN {
			actual = s.maxPersistedLSN
		}
		return actual, hasPayload
	}

	if err := flushAndSealLocked(); err != nil {
		return 0, 0, nil, nil, err
	}

	// Strictly validate minSnapLSN against durable persisted LSN BEFORE writing any
	// checkpoint or pinning any blocks; never advance actualSnapLSN past a hot
	// Payload checkpoint's CheckpointLSN or inflate above maxPersistedLSN.
	actualSnapLSN, hasPayloadCkpt := computeSnapLSNLocked()
	if minSnapLSN > 0 && actualSnapLSN < minSnapLSN {
		return 0, 0, nil, nil, fmt.Errorf("%w: minSnapLSN=%d > actualSnapLSN=%d", ErrSnapshotTooNew, minSnapLSN, actualSnapLSN)
	}

	// 4. In pure standalone coldqueue usage (no vshard has a caller-owned hot
	// Payload checkpoint), persist metadata-only 0x13 checkpoints so the follower
	// recovers identical pop offsets, wheel pop offsets, retired slots, and wheel
	// fast-forwards. When any Payload checkpoint exists, NEVER overwrite its
	// CheckpointLSN or write a hybrid 0x13 checkpoint with a stale Payload.
	if !hasPayloadCkpt {
		vshardsNeedCkpt := make(map[VShardID]bool)
		for k, st := range s.fifos {
			for _, seg := range st.segs {
				if seg.live && (seg.consumedIdx > 0 || seg.seqNum > 1) {
					vshardsNeedCkpt[k.vshard] = true
					break
				}
			}
		}
		for wk, wb := range s.wheel {
			if wb == nil {
				continue
			}
			for _, seg := range wb.segs {
				if seg.live && seg.consumedIdx > 0 {
					vshardsNeedCkpt[wk.vshard] = true
					break
				}
			}
		}
		for k, wm := range s.popWatermarks {
			if wm > 0 {
				vshardsNeedCkpt[k.vshard] = true
			}
		}
		for _, ff := range s.wheelFastFwds {
			vshardsNeedCkpt[ff.VShard] = true
		}
		for rk := range s.retiredSlots {
			if meta, ok := s.blocks[rk.blockID]; ok &&
				meta.BlockEpoch == rk.blockEpoch &&
				(meta.State == BlockStateActive || meta.State == BlockStateSealed || meta.State == BlockStatePendingRecycle) {
				vshardsNeedCkpt[meta.VShard] = true
			}
		}
		var ckptVShards []VShardID
		for vs := range vshardsNeedCkpt {
			ckptVShards = append(ckptVShards, vs)
		}
		sort.Slice(ckptVShards, func(i, j int) bool { return ckptVShards[i] < ckptVShards[j] })
		for _, vs := range ckptVShards {
			metaOnly := CheckpointData{
				CheckpointLSN:      s.maxPersistedLSN,
				PersistedCommitLSN: s.maxPersistedLSN,
			}
			if err := s.writeCheckpointLocked(context.Background(), vs, metaOnly); err != nil {
				return 0, 0, nil, nil, err
			}
		}
		if len(ckptVShards) > 0 {
			// writeCheckpointLocked yields outside s.mu; re-check open state and seal any
			// concurrent writers that appeared during the yield.
			if err := s.checkOpenLocked(); err != nil {
				return 0, 0, nil, nil, err
			}
			if err := flushAndSealLocked(); err != nil {
				return 0, 0, nil, nil, err
			}
			actualSnapLSN, _ = computeSnapLSNLocked()
			if minSnapLSN > 0 && actualSnapLSN < minSnapLSN {
				return 0, 0, nil, nil, fmt.Errorf("%w: minSnapLSN=%d > actualSnapLSN=%d", ErrSnapshotTooNew, minSnapLSN, actualSnapLSN)
			}
		}
	}

	// 5. Pin ONLY immutable BlockStateSealed blocks plus any PendingRecycle data
	// block still pinned by the selected durable 0x13 checkpoint. Never pin a
	// concurrently opened unsealed BlockStateActive block whose bytes/size are
	// still being mutated by an active writer.
	type snapMeta struct {
		blockID    uint32
		blockType  BlockType
		blockEpoch uint64
		meta       *BlockMeta
	}
	var live []snapMeta
	var pinnedIDs []uint32
	for id, meta := range s.blocks {
		isSealed := meta.State == BlockStateSealed
		isCkptPinnedPending := meta.State == BlockStatePendingRecycle && s.isCheckpointPinnedLocked(meta)
		if !isSealed && !isCkptPinnedPending {
			continue
		}
		meta.PinnedCount++
		pinnedIDs = append(pinnedIDs, id)
		live = append(live, snapMeta{
			blockID:    id,
			blockType:  meta.BlockType,
			blockEpoch: meta.BlockEpoch,
			meta:       meta,
		})
	}
	pinID := s.nextPinID
	s.nextPinID++
	pinGen := s.resetGen
	s.beginOffLockIOLocked()
	muLocked = false
	s.mu.Unlock()

	sort.Slice(live, func(i, j int) bool { return live[i].blockID < live[j].blockID })

	unpinLiveLocked := func() {
		if s.resetGen != pinGen {
			return
		}
		for _, ent := range live {
			if cur, ok := s.blocks[ent.blockID]; ok && cur == ent.meta {
				if cur.PinnedCount > 0 {
					cur.PinnedCount--
				}
				s.maybeRecycleDeferredLocked(cur)
			}
		}
	}

	// 6. Stat each pinned block file outside s.mu.
	files := make([]SnapshotFile, 0, len(live))
	fileMap := make(map[string]SnapshotFile, len(live))
	var statErr error
	for _, ent := range live {
		h, err := s.acquireHandle(ent.blockID)
		if err != nil {
			statErr = fmt.Errorf("coldqueue: open pinned block %d: %w", ent.blockID, err)
			break
		}
		sz, err := h.file.Size()
		s.releaseHandle(h)
		if err != nil {
			statErr = fmt.Errorf("coldqueue: stat pinned block %d: %w", ent.blockID, err)
			break
		}
		sf := SnapshotFile{
			Name:       blockFileName(ent.blockID),
			Size:       sz,
			BlockID:    ent.blockID,
			BlockType:  ent.blockType,
			BlockEpoch: ent.blockEpoch,
		}
		files = append(files, sf)
		fileMap[sf.Name] = sf
	}

	s.mu.Lock()
	s.endOffLockIOLocked()
	if statErr != nil {
		unpinLiveLocked()
		s.mu.Unlock()
		return 0, 0, nil, nil, statErr
	}
	if err := s.checkOpenLocked(); err != nil {
		unpinLiveLocked()
		s.mu.Unlock()
		return 0, 0, nil, nil, err
	}
	if s.resetGen != pinGen {
		s.mu.Unlock()
		return 0, 0, nil, nil, ErrNeedsCatchup
	}
	s.pins[pinID] = &snapshotPin{
		pinID:    pinID,
		files:    fileMap,
		blockIDs: pinnedIDs,
	}
	s.mu.Unlock()

	var once sync.Once
	unpin := func() {
		once.Do(func() {
			s.releasePin(pinID)
		})
	}
	return pinID, actualSnapLSN, files, unpin, nil
}

func (s *ODirectFIFOWheelStore) releasePin(pinID uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pin, ok := s.pins[pinID]
	if !ok {
		return
	}
	delete(s.pins, pinID)
	for _, id := range pin.blockIDs {
		if meta, exists := s.blocks[id]; exists {
			if meta.PinnedCount > 0 {
				meta.PinnedCount--
			}
			s.maybeRecycleDeferredLocked(meta)
		}
	}
}

// ReadSnapshotChunkForPin reads up to len(buf) bytes from file name at byte
// offset off belonging to the exact snapshot pinID.
func (s *ODirectFIFOWheelStore) ReadSnapshotChunkForPin(pinID uint64, name string, off int64, buf []byte) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("%w: negative offset %d", ErrInvalidArg, off)
	}
	s.mu.Lock()
	if err := s.checkOpenLocked(); err != nil {
		s.mu.Unlock()
		return 0, err
	}
	pin, ok := s.pins[pinID]
	if !ok {
		s.mu.Unlock()
		return 0, fmt.Errorf("%w: pin %d", ErrSnapshotNotFound, pinID)
	}
	sf, ok := pin.files[name]
	if !ok {
		s.mu.Unlock()
		return 0, fmt.Errorf("%w: file %q not in pin %d", ErrSnapshotNotFound, name, pinID)
	}
	readGen := s.resetGen
	origMeta := s.blocks[sf.BlockID]
	if origMeta != nil {
		origMeta.ReadPins++
	}
	s.beginOffLockIOLocked()
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		s.endOffLockIOLocked()
		if s.resetGen == readGen && origMeta != nil {
			if meta, exists := s.blocks[sf.BlockID]; exists && meta == origMeta {
				if meta.ReadPins > 0 {
					meta.ReadPins--
				}
				s.maybeRecycleDeferredLocked(meta)
			}
		}
		s.mu.Unlock()
	}()

	if off >= sf.Size {
		return 0, io.EOF
	}
	if len(buf) == 0 {
		return 0, nil
	}

	want := int64(len(buf))
	if off+want > sf.Size {
		want = sf.Size - off
	}

	h, err := s.acquireHandle(sf.BlockID)
	if err != nil {
		return 0, err
	}
	defer s.releaseHandle(h)

	// Fast aligned path when both offset and read size are PageSize-aligned.
	if off%PageSize == 0 && want%PageSize == 0 {
		n, err := s.preadFull(h.file, buf[:want], off)
		s.mu.Lock()
		if s.resetGen == readGen {
			s.bytesRead += int64(n)
		}
		s.mu.Unlock()
		if err != nil && err != io.EOF {
			return n, err
		}
		if int64(n) < int64(len(buf)) && off+int64(n) >= sf.Size {
			return n, nil
		}
		return n, nil
	}

	// Unaligned chunk fallback: read PageSize-aligned span so SetRequireAlignedIO(4096) works seamlessly.
	alignedStart := (off / PageSize) * PageSize
	alignedEnd := ((off + want + PageSize - 1) / PageSize) * PageSize
	tmp := make([]byte, alignedEnd-alignedStart)
	n, err := s.preadFull(h.file, tmp, alignedStart)
	s.mu.Lock()
	if s.resetGen == readGen {
		s.bytesRead += int64(n)
	}
	s.mu.Unlock()
	if err != nil && err != io.EOF {
		return 0, err
	}
	relOff := int(off - alignedStart)
	if relOff >= n {
		return 0, io.EOF
	}
	avail := n - relOff
	if int64(avail) > want {
		avail = int(want)
	}
	copy(buf[:avail], tmp[relOff:relOff+avail])
	return avail, nil
}

// WipeForInstall durably writes the install marker, closes all cached block
// handles, deletes all qblk-*.dat files, SyncDirs, and resets in-memory state
// with NeedsCatchup() == true.
func (s *ODirectFIFOWheelStore) WipeForInstall() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrStoreClosed
	}
	s.mu.Unlock()

	// Ensure install marker is durable BEFORE removing any local block files.
	if err := s.WriteInstallMarker(); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrStoreClosed
	}
	s.needsCatchup = true
	s.waitLifecycleQuiescentLocked()
	if s.closed {
		return ErrStoreClosed
	}

	s.closeAllHandles()
	names, err := s.fs.List()
	if err != nil {
		return fmt.Errorf("coldqueue: list dir for wipe: %w", err)
	}
	for _, name := range names {
		if _, ok := parseBlockFileName(name); !ok {
			continue
		}
		if rmErr := removeFileIgnoreNotExist(s.fs, name); rmErr != nil {
			return fmt.Errorf("coldqueue: remove %s during wipe: %w", name, rmErr)
		}
	}
	if err := s.io.SyncDir(s.fs); err != nil {
		return fmt.Errorf("coldqueue: syncdir after wipe: %w", err)
	}

	s.resetInMemoryLocked()
	s.needsCatchup = true
	return nil
}

// WriteSnapshotChunk writes raw snapshot bytes into block file name at off.
// Safe to call concurrently for different files during parallel catchup streams.
func (s *ODirectFIFOWheelStore) WriteSnapshotChunk(name string, off int64, data []byte) error {
	blockID, ok := parseBlockFileName(name)
	if !ok {
		return fmt.Errorf("%w: invalid snapshot filename %q", ErrInvalidArg, name)
	}
	if off < 0 {
		return fmt.Errorf("%w: negative offset %d", ErrInvalidArg, off)
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrStoreClosed
	}
	writeGen := s.resetGen
	s.beginOffLockIOLocked()
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		s.endOffLockIOLocked()
		s.mu.Unlock()
	}()

	h, err := s.acquireHandle(blockID)
	if err != nil {
		return err
	}
	defer s.releaseHandle(h)

	if len(data) == 0 {
		return nil
	}
	if err := s.pwriteFull(h.file, data, off); err != nil {
		return err
	}
	s.mu.Lock()
	if s.resetGen == writeGen {
		s.bytesWritten += int64(len(data))
	}
	s.mu.Unlock()
	return nil
}

// FinalizeSnapshotFile durably Fdatasyncs block file name (creating it if it is
// a zero-byte file that received no WriteSnapshotChunk calls) and calls SyncDir.
func (s *ODirectFIFOWheelStore) FinalizeSnapshotFile(name string) error {
	blockID, ok := parseBlockFileName(name)
	if !ok {
		return fmt.Errorf("%w: invalid snapshot filename %q", ErrInvalidArg, name)
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrStoreClosed
	}
	s.beginOffLockIOLocked()
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		s.endOffLockIOLocked()
		s.mu.Unlock()
	}()

	h, err := s.acquireHandle(blockID)
	if err != nil {
		return err
	}
	if err := s.io.Fdatasync(h.file); err != nil {
		s.releaseHandle(h)
		return err
	}
	s.releaseHandle(h)
	return s.io.SyncDir(s.fs)
}

// ReloadSnapshotFiles recovers all installed snapshot block files into memory
// while keeping coldqueue.install.inprogress on disk and NeedsCatchup() == true
// until CompleteSnapshotInstall is called after dependent WAL reset metadata
// has durably committed.
func (s *ODirectFIFOWheelStore) ReloadSnapshotFiles(ctx context.Context) error {
	if err := s.recoverInternal(ctx, true); err != nil {
		return err
	}
	if s.fileExists(InstallMarkerFile) {
		s.mu.Lock()
		s.needsCatchup = true
		s.mu.Unlock()
	}
	return nil
}

// CompleteSnapshotInstall durably removes coldqueue.install.inprogress (with
// SyncDir) and clears NeedsCatchup() so the store resumes serving traffic.
// Callers must invoke this ONLY AFTER ReloadSnapshotFiles and any dependent
// WAL reset metadata (e.g. AppendShardReset + PersistCommittedLSN) succeed.
func (s *ODirectFIFOWheelStore) CompleteSnapshotInstall() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrStoreClosed
	}
	s.beginOffLockIOLocked()
	s.mu.Unlock()

	rmErr := removeFileIgnoreNotExist(s.fs, InstallMarkerFile)
	var syncErr error
	if rmErr == nil {
		syncErr = s.io.SyncDir(s.fs)
	}

	s.mu.Lock()
	s.endOffLockIOLocked()
	if rmErr != nil {
		s.mu.Unlock()
		return fmt.Errorf("coldqueue: remove install marker: %w", rmErr)
	}
	if syncErr != nil {
		s.mu.Unlock()
		return fmt.Errorf("coldqueue: syncdir after removing install marker: %w", syncErr)
	}
	if s.closed {
		s.mu.Unlock()
		return ErrStoreClosed
	}
	s.needsCatchup = false
	s.mu.Unlock()
	return nil
}

// ResetFromSnapshot recovers all installed snapshot block files into memory,
// and ONLY after recovery succeeds removes the install marker (with SyncDir)
// and clears NeedsCatchup().
func (s *ODirectFIFOWheelStore) ResetFromSnapshot(ctx context.Context) error {
	if err := s.ReloadSnapshotFiles(ctx); err != nil {
		return err
	}
	return s.CompleteSnapshotInstall()
}

// AbortSnapshotInstall cleans up any partially installed block files while
// keeping coldqueue.install.inprogress durable and NeedsCatchup() == true.
func (s *ODirectFIFOWheelStore) AbortSnapshotInstall() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrStoreClosed
	}
	s.needsCatchup = true
	s.waitLifecycleQuiescentLocked()
	if s.closed {
		return ErrStoreClosed
	}

	s.closeAllHandles()
	names, err := s.fs.List()
	if err != nil {
		return fmt.Errorf("coldqueue: list dir for abort: %w", err)
	}
	for _, name := range names {
		if _, ok := parseBlockFileName(name); !ok {
			continue
		}
		if rmErr := removeFileIgnoreNotExist(s.fs, name); rmErr != nil {
			return fmt.Errorf("coldqueue: remove %s during abort: %w", name, rmErr)
		}
	}
	if err := s.io.SyncDir(s.fs); err != nil {
		return fmt.Errorf("coldqueue: syncdir after abort: %w", err)
	}

	s.resetInMemoryLocked()
	s.needsCatchup = true
	return nil
}

// Quarantine closes all open block handles, moves ONLY local qblk-*.dat files
// into sys.QuarantineDir (leaving coldqueue.install.inprogress and
// coldqueue.lock untouched), resets in-memory state, and leaves
// NeedsCatchup() == true.
func (s *ODirectFIFOWheelStore) Quarantine(lsn uint64, now time.Time, level slog.Level, attrs ...any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrStoreClosed
	}
	s.needsCatchup = true
	s.waitLifecycleQuiescentLocked()
	if s.closed {
		return ErrStoreClosed
	}

	s.closeAllHandles()
	names, err := s.fs.List()
	if err != nil {
		return fmt.Errorf("coldqueue: list dir for quarantine: %w", err)
	}
	var blockFiles []string
	for _, name := range names {
		if _, ok := parseBlockFileName(name); ok {
			blockFiles = append(blockFiles, name)
		}
	}
	if err := sys.QuarantineFiles(s.fs, blockFiles, "coldqueue", lsn, now, level, attrs...); err != nil {
		return fmt.Errorf("coldqueue: quarantine blocks: %w", err)
	}

	s.resetInMemoryLocked()
	s.needsCatchup = true
	return nil
}
