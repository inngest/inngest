package coldqueue

import (
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log/slog"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

var snapshotCRC32CTable = crc32.MakeTable(crc32.Castagnoli)

func crc32cColdFile(ctx context.Context, ioPool *sys.IOPool, f sys.File, size int64, buf []byte) (uint32, error) {
	if size == 0 {
		return 0, nil
	}
	var (
		h   uint32
		off int64
	)
	for off < size {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		want := int64(len(buf))
		if rem := size - off; rem < want {
			want = rem
		}
		n, err := ioPool.Pread(f, buf[:want], off)
		if n > 0 {
			h = crc32.Update(h, snapshotCRC32CTable, buf[:n])
			off += int64(n)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return 0, err
		}
		if n == 0 {
			break
		}
	}
	if off != size {
		return 0, fmt.Errorf("%w: short read checksumming cold block (%d/%d bytes)", ErrCorruptData, off, size)
	}
	return h, nil
}

// ErrInstallMarkerIndeterminate is wrapped by WriteInstallMarker and
// WriteQuarantineMarker when the marker's on-disk presence cannot be ruled out
// after a failure. Aliases installmarker.ErrIndeterminate so callers checking
// either sentinel match.
var ErrInstallMarkerIndeterminate = installmarker.ErrIndeterminate

type ioPoolFileStore struct {
	fs sys.FileStore
	io *sys.IOPool
}

func (s ioPoolFileStore) Open(name string) (sys.File, error) {
	f, err := s.fs.Open(name)
	if err != nil {
		return nil, err
	}
	return ioPoolFile{File: f, io: s.io}, nil
}

func (s ioPoolFileStore) Remove(name string) error             { return s.fs.Remove(name) }
func (s ioPoolFileStore) Rename(oldName, newName string) error { return s.fs.Rename(oldName, newName) }
func (s ioPoolFileStore) List() ([]string, error)              { return s.fs.List() }
func (s ioPoolFileStore) SyncDir() error                       { return s.io.SyncDir(s.fs) }

type ioPoolFile struct {
	sys.File
	io *sys.IOPool
}

func (f ioPoolFile) Pread(p []byte, off int64) (int, error)  { return f.io.Pread(f.File, p, off) }
func (f ioPoolFile) Pwrite(p []byte, off int64) (int, error) { return f.io.Pwrite(f.File, p, off) }
func (f ioPoolFile) Fdatasync() error                        { return f.io.Fdatasync(f.File) }
func (f ioPoolFile) Truncate(size int64) error               { return f.io.Truncate(f.File, size) }

func (s *ODirectFIFOWheelStore) markerFS() sys.FileStore {
	return ioPoolFileStore{fs: s.fs, io: s.io}
}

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

// HasInstallMarker reports whether install.inprogress currently exists in the
// store's FileStore.
func (s *ODirectFIFOWheelStore) HasInstallMarker() bool {
	marked, err := installmarker.Has(s.fs)
	return err == nil && marked
}

// HasInstallMarkerErr reports whether install.inprogress currently exists in
// the store's FileStore, surfacing any directory listing error.
func (s *ODirectFIFOWheelStore) HasInstallMarkerErr() (bool, error) {
	return installmarker.Has(s.fs)
}

// HasQuarantineMarker reports whether coldqueue.quarantine.inprogress currently
// exists in the store's FileStore.
func (s *ODirectFIFOWheelStore) HasQuarantineMarker() bool {
	marked, err := installmarker.HasNamed(s.fs, QuarantineMarkerFile)
	return err == nil && marked
}

// HasQuarantineMarkerErr reports whether coldqueue.quarantine.inprogress
// currently exists in the store's FileStore, surfacing any directory listing
// error.
func (s *ODirectFIFOWheelStore) HasQuarantineMarkerErr() (bool, error) {
	return installmarker.HasNamed(s.fs, QuarantineMarkerFile)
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

// WriteInstallMarker durably writes install.inprogress (Fdatasync + SyncDir)
// and marks NeedsCatchup() == true so any crash before ResetFromSnapshot
// finishes is detected on reopen.
func (s *ODirectFIFOWheelStore) WriteInstallMarker() error {
	return s.writeMarker(InstallMarkerFile)
}

// WriteQuarantineMarker durably writes coldqueue.quarantine.inprogress
// (Fdatasync + SyncDir) and marks NeedsCatchup() == true so a crash between
// quarantining cold blocks and quarantining ColdIndex unconditionally finishes
// quarantine on reopen without false-quarantining mid-snapshot installs.
func (s *ODirectFIFOWheelStore) WriteQuarantineMarker() error {
	return s.writeMarker(QuarantineMarkerFile)
}

// RemoveQuarantineMarker durably removes coldqueue.quarantine.inprogress (with
// SyncDir) while leaving NeedsCatchup() and install.inprogress intact.
func (s *ODirectFIFOWheelStore) RemoveQuarantineMarker() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrStoreClosed
	}
	s.beginOffLockIOLocked()
	s.mu.Unlock()

	err := installmarker.RemoveNamed(s.markerFS(), QuarantineMarkerFile)

	s.mu.Lock()
	s.endOffLockIOLocked()
	closed := s.closed
	s.mu.Unlock()

	if err != nil {
		return fmt.Errorf("coldqueue: remove quarantine marker: %w", err)
	}
	if closed {
		return ErrStoreClosed
	}
	return nil
}

func (s *ODirectFIFOWheelStore) writeMarker(fileName string) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrStoreClosed
	}
	s.beginOffLockIOLocked()
	s.mu.Unlock()

	err := installmarker.WriteNamed(s.markerFS(), fileName)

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

// BeginPinSnapshot flushes all buffered slabs/pages, seals active blocks so
// pinned files remain immutable under concurrent writes, pins every live
// immutable block under a unique pinID, and returns immediately WITHOUT reading
// or CRC32C-checksumming any block files.  callers with outer locks (such as
// coldGateMu and RuntimeReclaim) release those locks and then call
// FinishPinSnapshot(pinID) off-lock (or AbortPendingPin(pinID) on error).
func (s *ODirectFIFOWheelStore) BeginPinSnapshot(minSnapLSN uint64) (uint64, uint64, error) {
	return s.BeginPinSnapshotContext(context.Background(), minSnapLSN)
}

// BeginPinSnapshotContext stops between writes and while waiting for a
// FIFO pop so a canceled snapshot can release the shard reclaim lock.
func (s *ODirectFIFOWheelStore) BeginPinSnapshotContext(ctx context.Context, minSnapLSN uint64) (uint64, uint64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkOpenLocked(); err != nil {
		return 0, 0, err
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
				select {
				case <-waitCh:
				case <-ctx.Done():
				}
				s.mu.Lock()
				if err := ctx.Err(); err != nil {
					return err
				}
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
				if err := ctx.Err(); err != nil {
					return err
				}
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
				if err := ctx.Err(); err != nil {
					return err
				}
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
				if err := ctx.Err(); err != nil {
					return err
				}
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
		return 0, 0, err
	}

	// Strictly validate minSnapLSN against durable persisted LSN BEFORE writing any
	// checkpoint or pinning any blocks; never advance actualSnapLSN past a hot
	// Payload checkpoint's CheckpointLSN or inflate above maxPersistedLSN.
	actualSnapLSN, hasPayloadCkpt := computeSnapLSNLocked()
	if minSnapLSN > 0 && actualSnapLSN < minSnapLSN {
		return 0, 0, fmt.Errorf("%w: minSnapLSN=%d > actualSnapLSN=%d", ErrSnapshotTooNew, minSnapLSN, actualSnapLSN)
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
			if err := s.writeCheckpointLocked(ctx, vs, metaOnly); err != nil {
				return 0, 0, err
			}
		}
		if len(ckptVShards) > 0 {
			// writeCheckpointLocked yields outside s.mu; re-check open state and seal any
			// concurrent writers that appeared during the yield.
			if err := s.checkOpenLocked(); err != nil {
				return 0, 0, err
			}
			if err := flushAndSealLocked(); err != nil {
				return 0, 0, err
			}
			actualSnapLSN, _ = computeSnapLSNLocked()
			if minSnapLSN > 0 && actualSnapLSN < minSnapLSN {
				return 0, 0, fmt.Errorf("%w: minSnapLSN=%d > actualSnapLSN=%d", ErrSnapshotTooNew, minSnapLSN, actualSnapLSN)
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	// 5. Pin ONLY immutable BlockStateSealed blocks plus any PendingRecycle data
	// block still pinned by the selected durable 0x13 checkpoint. Never pin a
	// concurrently opened unsealed BlockStateActive block whose bytes/size are
	// still being mutated by an active writer.
	var live []pendingSnapBlock
	var pinnedIDs []uint32
	for id, meta := range s.blocks {
		isSealed := meta.State == BlockStateSealed
		isCkptPinnedPending := meta.State == BlockStatePendingRecycle && s.isCheckpointPinnedLocked(meta)
		if !isSealed && !isCkptPinnedPending {
			continue
		}
		meta.PinnedCount++
		pinnedIDs = append(pinnedIDs, id)
		pb := pendingSnapBlock{
			blockID:    id,
			blockType:  meta.BlockType,
			blockEpoch: meta.BlockEpoch,
			meta:       meta,
		}
		if meta.hasCachedCRC && meta.cachedCRCEpoch == meta.BlockEpoch {
			pb.cachedCRC32C = meta.cachedCRC32C
			pb.cachedCRCSize = meta.cachedCRCSize
			pb.hasCachedCRC = true
		}
		live = append(live, pb)
	}
	pinID := s.nextPinID
	s.nextPinID++
	if s.pendingPins == nil {
		s.pendingPins = make(map[uint64]*pendingSnapshotPin)
	}
	s.pendingPins[pinID] = &pendingSnapshotPin{
		pinID:     pinID,
		pinGen:    s.resetGen,
		live:      live,
		pinnedIDs: pinnedIDs,
	}
	s.refreshPendingBlockWorkLocked()
	return pinID, actualSnapLSN, nil
}

// FinishPinSnapshot stats and CRC32C-checksums every block pinned by
// BeginPinSnapshot(pinID) outside s.mu, promotes pinID into s.pins, and returns
// the SnapshotFile descriptors along with an idempotent unpin function.
func (s *ODirectFIFOWheelStore) FinishPinSnapshot(pinID uint64) ([]SnapshotFile, func(), error) {
	return s.FinishPinSnapshotContext(context.Background(), pinID)
}

// FinishPinSnapshotContext releases the blocks on cancellation so the store
// can reuse them after catchup stops.
func (s *ODirectFIFOWheelStore) FinishPinSnapshotContext(ctx context.Context, pinID uint64) ([]SnapshotFile, func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	pending, ok := s.pendingPins[pinID]
	if ok {
		delete(s.pendingPins, pinID)
		s.refreshPendingBlockWorkLocked()
	}
	if err := s.checkOpenLocked(); err != nil {
		if ok {
			s.unpinPendingBlocksLocked(pending)
		}
		s.mu.Unlock()
		return nil, nil, err
	}
	if !ok {
		s.mu.Unlock()
		return nil, nil, fmt.Errorf("%w: pending pin %d", ErrSnapshotNotFound, pinID)
	}
	if s.resetGen != pending.pinGen {
		s.mu.Unlock()
		return nil, nil, ErrNeedsCatchup
	}
	// Refresh cached CRC entries under s.mu so overlapping BeginPinSnapshot calls
	// benefit from CRCs populated by an earlier concurrent FinishPinSnapshot.
	for i := range pending.live {
		ent := &pending.live[i]
		if !ent.hasCachedCRC {
			if cur, exists := s.blocks[ent.blockID]; exists &&
				cur == ent.meta &&
				cur.BlockEpoch == ent.blockEpoch &&
				cur.hasCachedCRC &&
				cur.cachedCRCEpoch == ent.blockEpoch {
				ent.cachedCRC32C = cur.cachedCRC32C
				ent.cachedCRCSize = cur.cachedCRCSize
				ent.hasCachedCRC = true
			}
		}
	}
	s.beginOffLockIOLocked()
	s.mu.Unlock()

	live := pending.live
	sort.Slice(live, func(i, j int) bool { return live[i].blockID < live[j].blockID })

	// Stat and checksum each pinned block file completely outside s.mu.
	type computedBlockCRC struct {
		ent  pendingSnapBlock
		size int64
		crc  uint32
	}
	files := make([]SnapshotFile, 0, len(live))
	fileMap := make(map[string]SnapshotFile, len(live))
	var (
		computed []computedBlockCRC
		statErr  error
		crcBuf   [64 << 10]byte
	)
	for _, ent := range live {
		if statErr = ctx.Err(); statErr != nil {
			break
		}
		h, err := s.acquireHandle(ent.blockID)
		if err != nil {
			statErr = fmt.Errorf("coldqueue: open pinned block %d: %w", ent.blockID, err)
			break
		}
		sz, err := h.file.Size()
		var (
			crcVal   uint32
			cacheHit bool
		)
		if err == nil {
			if ent.hasCachedCRC && ent.cachedCRCSize == sz {
				crcVal = ent.cachedCRC32C
				cacheHit = true
			} else {
				crcVal, err = crc32cColdFile(ctx, s.io, h.file, sz, crcBuf[:])
			}
		}
		s.releaseHandle(h)
		if err != nil {
			statErr = fmt.Errorf("coldqueue: stat/checksum pinned block %d: %w", ent.blockID, err)
			break
		}
		if !cacheHit {
			computed = append(computed, computedBlockCRC{
				ent:  ent,
				size: sz,
				crc:  crcVal,
			})
		}
		sf := SnapshotFile{
			Name:       blockFileName(ent.blockID),
			Size:       sz,
			Checksum:   crcVal,
			BlockID:    ent.blockID,
			BlockType:  ent.blockType,
			BlockEpoch: ent.blockEpoch,
		}
		files = append(files, sf)
		fileMap[sf.Name] = sf
	}

	s.mu.Lock()
	s.endOffLockIOLocked()
	if statErr == nil {
		statErr = ctx.Err()
	}
	if statErr != nil {
		s.unpinPendingBlocksLocked(pending)
		s.mu.Unlock()
		return nil, nil, statErr
	}
	if err := s.checkOpenLocked(); err != nil {
		s.unpinPendingBlocksLocked(pending)
		s.mu.Unlock()
		return nil, nil, err
	}
	if s.resetGen != pending.pinGen {
		s.mu.Unlock()
		return nil, nil, ErrNeedsCatchup
	}
	for _, c := range computed {
		if cur, exists := s.blocks[c.ent.blockID]; exists &&
			cur == c.ent.meta &&
			cur.BlockEpoch == c.ent.blockEpoch &&
			(cur.State == BlockStateSealed || cur.State == BlockStatePendingRecycle) {
			cur.cachedCRC32C = c.crc
			cur.cachedCRCSize = c.size
			cur.cachedCRCEpoch = c.ent.blockEpoch
			cur.hasCachedCRC = true
		}
	}
	s.pins[pinID] = &snapshotPin{
		pinID:    pinID,
		files:    fileMap,
		blockIDs: pending.pinnedIDs,
	}
	s.refreshPendingBlockWorkLocked()
	s.mu.Unlock()

	var once sync.Once
	unpin := func() {
		once.Do(func() {
			s.releasePin(pinID)
		})
	}
	return files, unpin, nil
}

// AbortPendingPin releases the pinned block counts for an unfinished pin
// created by BeginPinSnapshot. Safe and idempotent to call on unknown pinIDs.
func (s *ODirectFIFOWheelStore) AbortPendingPin(pinID uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pending, ok := s.pendingPins[pinID]
	if !ok {
		return
	}
	delete(s.pendingPins, pinID)
	s.unpinPendingBlocksLocked(pending)
	s.refreshPendingBlockWorkLocked()
}

func (s *ODirectFIFOWheelStore) unpinPendingBlocksLocked(pending *pendingSnapshotPin) {
	if s.resetGen != pending.pinGen {
		return
	}
	for _, ent := range pending.live {
		if cur, ok := s.blocks[ent.blockID]; ok && cur == ent.meta {
			if cur.PinnedCount > 0 {
				cur.PinnedCount--
			}
			s.maybeRecycleDeferredLocked(cur)
		}
	}
}

// PinSnapshotWithHandle flushes all buffered slabs/pages, seals active blocks
// so pinned files remain immutable under concurrent writes, pins every live
// block with a unique pinID, and returns their SnapshotFile descriptors along
// with an idempotent unpin function.
func (s *ODirectFIFOWheelStore) PinSnapshotWithHandle(minSnapLSN uint64) (uint64, uint64, []SnapshotFile, func(), error) {
	pinID, actualSnapLSN, err := s.BeginPinSnapshot(minSnapLSN)
	if err != nil {
		return 0, 0, nil, nil, err
	}
	files, unpin, err := s.FinishPinSnapshot(pinID)
	if err != nil {
		return 0, 0, nil, nil, err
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
	s.refreshPendingBlockWorkLocked()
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
	if meta, exists := s.blocks[blockID]; exists {
		meta.clearCachedCRC()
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

// FinalizeSnapshotFile unconditionally verifies the Castagnoli CRC32C of block
// file name against expectedChecksum (removing corrupt files before syncing;
// expectedChecksum == 0 matches only zero-byte files), durably Fdatasyncs the
// file (creating it if it is a zero-byte file that received no
// WriteSnapshotChunk calls), and calls SyncDir.
func (s *ODirectFIFOWheelStore) FinalizeSnapshotFile(name string, expectedChecksum uint32) error {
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
	sz, szErr := h.file.Size()
	if szErr != nil {
		s.releaseHandle(h)
		return szErr
	}
	var crcBuf [64 << 10]byte
	gotCRC, crcErr := crc32cColdFile(context.Background(), s.io, h.file, sz, crcBuf[:])
	if crcErr != nil {
		s.releaseHandle(h)
		return crcErr
	}
	if gotCRC != expectedChecksum {
		s.releaseHandle(h)
		s.mu.Lock()
		if meta, exists := s.blocks[blockID]; exists {
			meta.clearCachedCRC()
		}
		s.mu.Unlock()
		s.evictHandle(blockID)
		mismatchErr := fmt.Errorf("%w: snapshot block %q CRC mismatch (got 0x%08x, want 0x%08x)",
			ErrCorruptData, name, gotCRC, expectedChecksum)
		var errs []error
		errs = append(errs, mismatchErr)
		if rmErr := s.fs.Remove(name); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("coldqueue: remove corrupt snapshot block %q: %w", name, rmErr))
		}
		if syncErr := s.io.SyncDir(s.fs); syncErr != nil && !errors.Is(syncErr, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("coldqueue: syncdir after corrupt snapshot block %q: %w", name, syncErr))
		}
		return errors.Join(errs...)
	}
	if err := s.io.Fdatasync(h.file); err != nil {
		s.releaseHandle(h)
		return err
	}
	s.releaseHandle(h)
	return s.io.SyncDir(s.fs)
}

// ReloadSnapshotFiles recovers all installed snapshot block files into memory
// while keeping install.inprogress on disk and NeedsCatchup() == true until
// CompleteSnapshotInstall is called after dependent WAL reset metadata has
// durably committed.
func (s *ODirectFIFOWheelStore) ReloadSnapshotFiles(ctx context.Context) error {
	if err := s.recoverInternal(ctx, true); err != nil {
		return err
	}
	marked, err := installmarker.Has(s.fs)
	if err != nil {
		return fmt.Errorf("coldqueue: check install marker after reload: %w", err)
	}
	if marked {
		s.mu.Lock()
		s.needsCatchup = true
		s.mu.Unlock()
	}
	return nil
}

// CompleteSnapshotInstall durably removes install.inprogress (with SyncDir) and
// clears NeedsCatchup() so the store resumes serving traffic. Callers must
// invoke this ONLY AFTER ReloadSnapshotFiles and any dependent WAL reset
// metadata (e.g. AppendShardReset + PersistCommittedLSN) succeed.
func (s *ODirectFIFOWheelStore) CompleteSnapshotInstall() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrStoreClosed
	}
	s.beginOffLockIOLocked()
	s.mu.Unlock()

	err := installmarker.Remove(s.markerFS())

	s.mu.Lock()
	s.endOffLockIOLocked()
	if err != nil {
		s.mu.Unlock()
		return fmt.Errorf("coldqueue: complete snapshot install: %w", err)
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
// keeping install.inprogress durable and NeedsCatchup() == true.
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
// into sys.QuarantineDir (leaving install.inprogress and coldqueue.lock
// untouched), resets in-memory state, and leaves NeedsCatchup() == true.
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
	if err := sys.QuarantineFilesWithLogger(s.fs, blockFiles, "coldqueue", lsn, now, s.logger, level, attrs...); err != nil {
		return fmt.Errorf("coldqueue: quarantine blocks: %w", err)
	}

	s.resetInMemoryLocked()
	s.needsCatchup = true
	return nil
}
