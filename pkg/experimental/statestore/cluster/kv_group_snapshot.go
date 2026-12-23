package cluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"math"
	"sync"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/pebblesnap"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

const (
	// KVGroupPebbleSnapshotEngineTag identifies pebblepool-backed KVGroup snapshots.
	KVGroupPebbleSnapshotEngineTag = "pebblepool-kv/v1"
	// KVGroupMemSnapshotEngineTag identifies MemPool-backed KVGroup snapshots.
	KVGroupMemSnapshotEngineTag = "mempool-kv/v1"

	kvGroupSnapManifestName = "manifest.bin"
)

type kvGroupPinnedSnap struct {
	id    uint64
	files map[string][]byte
}

type kvGroupSnapState struct {
	mu         sync.Mutex
	nextPinID  uint64
	pinsByID   map[uint64]*kvGroupPinnedSnap
	installing bool
	incoming   map[string][]byte
	finalized  map[string]bool
}

// SnapshotEngineTag returns the group snapshot format tag.
func (g *KVGroup) SnapshotEngineTag() string {
	if g.pebbleDB != nil {
		return KVGroupPebbleSnapshotEngineTag
	}
	return KVGroupMemSnapshotEngineTag
}

// FlushForSnapshot ensures every committed record up to snapLSN is persisted
// in wal.ckpt, applied to pebblepool, and flushed to disk.
func (g *KVGroup) FlushForSnapshot(ctx context.Context, snapLSN uint64, _ int64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return contextCauseOrErr(ctx)
	}
	if g.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if g.rt.Wiping() {
		return fmt.Errorf("%w: %w", engine.ErrFenced, shard.ErrFenced)
	}
	if err := g.rt.UnhealthyError(); err != nil {
		return err
	}

	if snapLSN > 0 {
		if g.rt.CommitTracking() && g.rt.CommittedLSN() < snapLSN {
			return fmt.Errorf("%w: kvgroup committed lsn %d < snap lsn %d", ErrCatchupAborted, g.rt.CommittedLSN(), snapLSN)
		}
		if g.wal != nil && snapLSN > g.DurableLSN() {
			if err := g.rt.FlushWAL(); err != nil {
				return mapKVShardErr(err)
			}
			if snapLSN > g.DurableLSN() {
				return fmt.Errorf("%w: kvgroup snap lsn %d exceeds durable wal lsn %d", ErrCatchupAborted, snapLSN, g.DurableLSN())
			}
		}
		if !g.rt.CommitTracking() && g.rt.CommittedLSN() < snapLSN {
			g.rt.AdvanceCommit(snapLSN)
		}
		if err := g.rt.PersistCommitAndApply(ctx, snapLSN); err != nil {
			return mapKVShardErr(err)
		}
	}

	var flushedLSN uint64
	err := g.rt.WithEnginePinned(true, func(shard.Engine) error {
		var flushErr error
		flushedLSN, flushErr = g.flushDBContext(ctx)
		if flushErr != nil {
			g.recordFlushStats(flushErr)
			g.rt.RecordEngineOpError(flushErr)
			return flushErr
		}
		if snapLSN > 0 && flushedLSN < snapLSN {
			return fmt.Errorf("%w: kvgroup flushed lsn %d < snap lsn %d", ErrCatchupAborted, flushedLSN, snapLSN)
		}
		return nil
	})
	if err != nil {
		return mapKVShardErr(err)
	}
	g.emitKVTrace("KV.FlushEngine", []any{flushedLSN}, map[string]any{"flushed_lsn": flushedLSN})
	return ctx.Err()
}

// PinSnapshotWithHandle exports ALL non-deleted partitions hosted in this
// KVGroup at a consistent applied GroupLSN >= minSnapLSN into checksummed
// snapshot files, pins the WAL at actualSnapLSN+1, and returns the pin handle.
func (g *KVGroup) PinSnapshotWithHandle(minSnapLSN uint64) (uint64, uint64, []SnapshotFile, func(), error) {
	if g.rt.Closed() {
		return 0, 0, nil, nil, engine.ErrEngineClosed
	}
	if g.rt.Wiping() {
		return 0, 0, nil, nil, fmt.Errorf("%w: %w", engine.ErrFenced, shard.ErrFenced)
	}
	if minSnapLSN > 0 && g.rt.CommitTracking() && g.rt.CommittedLSN() < minSnapLSN {
		return 0, 0, nil, nil, fmt.Errorf("%w: kvgroup committed lsn %d < snap lsn %d", ErrCatchupAborted, g.rt.CommittedLSN(), minSnapLSN)
	}
	if minSnapLSN > 0 {
		if !g.rt.CommitTracking() && g.rt.CommittedLSN() < minSnapLSN {
			g.rt.AdvanceCommit(minSnapLSN)
		}
		if err := g.rt.PersistCommitAndApply(context.Background(), minSnapLSN); err != nil {
			return 0, 0, nil, nil, mapKVShardErr(err)
		}
	}

	var (
		pinID     uint64
		pinnedLSN uint64
		files     []SnapshotFile
		walUnpin  func()
		pinUnpin  func()
	)

	pinErr := g.rt.WithEnginePinned(true, func(shard.Engine) error {
		var (
			actualSnapLSN uint64
			preWalUnpin   func()
			keepPreWal    bool
		)
		defer func() {
			if !keepPreWal && preWalUnpin != nil {
				preWalUnpin()
			}
		}()
		if err := g.rt.WithReclaim(func() error {
			actualSnapLSN = g.appliedGroupLSN.Load()
			if actualSnapLSN < minSnapLSN {
				return fmt.Errorf("%w: kvgroup applied lsn %d < min snap lsn %d", ErrCatchupAborted, actualSnapLSN, minSnapLSN)
			}
			if g.rt.CommitTracking() && actualSnapLSN > g.rt.CommittedLSN() {
				return fmt.Errorf("%w: kvgroup applied lsn %d exceeds committed lsn %d", ErrCatchupAborted, actualSnapLSN, g.rt.CommittedLSN())
			}
			prePinLSN := actualSnapLSN + 1
			if actualSnapLSN == math.MaxUint64 {
				prePinLSN = math.MaxUint64
			}
			preWalUnpin = g.rt.PinWAL(prePinLSN)
			return nil
		}); err != nil {
			return err
		}

		// P1-2: Serialize group snapshot export against live partition
		// ImportPartition + reopenPartitionAfterImport, and pause apply so all
		// partitions are exported at the exact same AppliedGroupLSN cut.
		g.snapImportMu.RLock()
		defer g.snapImportMu.RUnlock()

		g.rt.PauseAndDrainApply()
		defer g.rt.ResumeApply()

		pinnedLSN = g.appliedGroupLSN.Load()
		if pinnedLSN < minSnapLSN {
			return fmt.Errorf("%w: kvgroup pinned lsn %d < min snap lsn %d", ErrCatchupAborted, pinnedLSN, minSnapLSN)
		}
		if g.rt.CommitTracking() && pinnedLSN > g.rt.CommittedLSN() {
			return fmt.Errorf("%w: kvgroup pinned lsn %d exceeds committed lsn %d", ErrCatchupAborted, pinnedLSN, g.rt.CommittedLSN())
		}

		parts := g.sortedPartitionsSnapshot()
		fileBlobs := make(map[string][]byte, len(parts)+1)
		manifest := kvGroupSnapManifest{
			SnapLSN: pinnedLSN,
			Parts:   make([]kvGroupSnapPartRecord, 0, len(parts)),
		}

		for _, p := range parts {
			// P1-2: Never filter by future in-memory p.reclaimed / p.active
			// (which AdvanceCommit may have updated ahead of appliedGroupLSN);
			// read authoritative applied-at-engine state directly from meta.
			var streamBuf []byte
			meta, err := p.rawEng.ExportSnapshot(context.Background(), func(key, val []byte) error {
				streamBuf = appendKVStreamEntry(streamBuf, key, val)
				return nil
			})
			if errors.Is(err, pebblepool.ErrPartitionDeleted) {
				continue
			}
			if err != nil {
				g.rt.RecordReadError(err)
				return err
			}
			if meta.State == pebblepool.StateDeleted {
				continue
			}

			var (
				snapInstalled bool
				snapEpoch     partition.OwnershipEpoch
				snapSeq       partition.PartitionSeq
			)
			if meta.State == pebblepool.StateStaging {
				// P1-A / P1-2: Treat meta.AppliedGroupLSN > 0 as authoritative
				// proof that PartOpSnapInstall was applied at <= pinnedLSN
				// (even if a later WAL PartOpReclaim already cleared in-memory
				// p.snapInstalled under DeferEngineApply=true). Fall back to
				// p.snapInstalled only when AppliedGroupLSN == 0 so uncommitted
				// local imports are still skipped.
				installed := meta.AppliedGroupLSN > 0
				if !installed {
					p.mu.RLock()
					installed = p.snapInstalled
					p.mu.RUnlock()
				}
				if !installed {
					continue
				}
				snapInstalled = true
				snapEpoch = partition.OwnershipEpoch(meta.OwnershipEpoch)
				snapSeq = partition.PartitionSeq(meta.AppliedPartitionSeq)
			}

			fileName := fmt.Sprintf("part-%d.bin", p.partID)
			if streamBuf == nil {
				streamBuf = []byte{}
			}
			fileBlobs[fileName] = streamBuf
			manifest.Parts = append(manifest.Parts, kvGroupSnapPartRecord{
				PartID:        p.partID,
				Meta:          meta,
				Active:        meta.State == pebblepool.StateActive || meta.State == pebblepool.StateFrozen,
				SnapInstalled: snapInstalled,
				SnapEpoch:     snapEpoch,
				SnapSeq:       snapSeq,
				FileName:      fileName,
			})
		}

		// Preserve durable reclaimed tombstones from the DB so catchup
		// followers never resurrect reclaimed partitions from stale tables.
		var allEntries []pebblepool.PartitionEntry
		var listErr error
		if g.pebbleDB != nil {
			allEntries, listErr = g.pebbleDB.ListAllPartitions(g.groupID)
		} else if g.memDB != nil {
			allEntries, listErr = g.memDB.ListAllPartitions(g.groupID)
		}
		if listErr != nil {
			// without the tombstones, the follower can bring back a partition
			// that was moved away.
			g.rt.RecordReadError(listErr)
			return listErr
		}
		for _, ent := range allEntries {
			if ent.Meta.State == pebblepool.StateDeleted && ent.Meta.ReclaimedBelowEpoch > 0 {
				manifest.Tombstones = append(manifest.Tombstones, kvGroupSnapTombstone{
					PartID:              ent.PartitionID,
					ReclaimedBelowEpoch: partition.OwnershipEpoch(ent.Meta.ReclaimedBelowEpoch),
				})
			}
		}

		manifestBlob := encodeKVGroupManifest(manifest)
		fileBlobs[kvGroupSnapManifestName] = manifestBlob

		// Deterministic file order: manifest.bin first, then sorted part-*.bin.
		fileNames := make([]string, 0, len(fileBlobs))
		fileNames = append(fileNames, kvGroupSnapManifestName)
		for _, pr := range manifest.Parts {
			fileNames = append(fileNames, pr.FileName)
		}
		files = make([]SnapshotFile, 0, len(fileNames))
		for _, name := range fileNames {
			blob := fileBlobs[name]
			files = append(files, SnapshotFile{
				Family:   SnapshotFamilyBlock,
				Name:     name,
				Size:     int64(len(blob)),
				Checksum: crc32.Checksum(blob, kvSnapCRC32Table),
			})
		}

		g.snap.mu.Lock()
		g.snap.nextPinID++
		pinID = g.snap.nextPinID
		if g.snap.pinsByID == nil {
			g.snap.pinsByID = make(map[uint64]*kvGroupPinnedSnap)
		}
		g.snap.pinsByID[pinID] = &kvGroupPinnedSnap{
			id:    pinID,
			files: fileBlobs,
		}
		g.snap.mu.Unlock()

		if pinnedLSN > actualSnapLSN {
			pinLSN := pinnedLSN + 1
			if pinnedLSN == math.MaxUint64 {
				pinLSN = math.MaxUint64
			}
			walUnpin = g.rt.PinWAL(pinLSN)
		} else {
			walUnpin = preWalUnpin
			keepPreWal = true
		}

		capturedID := pinID
		pinUnpin = func() {
			g.snap.mu.Lock()
			delete(g.snap.pinsByID, capturedID)
			g.snap.mu.Unlock()
		}
		return nil
	})
	if pinErr != nil {
		return 0, 0, nil, nil, mapKVShardErr(pinErr)
	}

	var once sync.Once
	combinedUnpin := func() {
		once.Do(func() {
			if pinUnpin != nil {
				pinUnpin()
			}
			if walUnpin != nil {
				walUnpin()
			}
		})
	}
	g.emitKVTrace("KV.ExportSnapshot", []any{pinnedLSN}, map[string]any{"pinned_lsn": pinnedLSN})
	return pinID, pinnedLSN, files, combinedUnpin, nil
}

// ReadSnapshotChunkForPin reads a chunk from a pinned KVGroup snapshot file.
func (g *KVGroup) ReadSnapshotChunkForPin(pinID uint64, family SnapshotFileFamily, name string, off int64, buf []byte) (int, error) {
	if g.rt.Closed() {
		return 0, engine.ErrEngineClosed
	}
	if family != SnapshotFamilyBlock {
		return 0, fmt.Errorf("cluster: kvgroup snapshot has no family %d", family)
	}
	if off < 0 {
		return 0, fmt.Errorf("cluster: negative snapshot read offset %d", off)
	}
	g.snap.mu.Lock()
	pin := g.snap.pinsByID[pinID]
	var data []byte
	var ok bool
	if pin != nil {
		data, ok = pin.files[name]
	}
	g.snap.mu.Unlock()
	if !ok {
		return 0, fmt.Errorf("cluster: kvgroup snapshot pin %d file %q not active", pinID, name)
	}
	return copySnapshotChunk(data, off, buf)
}

// WipeForInstall writes the install marker, marks NeedsCatchup, hides &
// schedules reclaim of all existing partitions in this group, and resets
// [0x00][groupID] = 0.
func (g *KVGroup) WipeForInstall() error {
	return mapKVShardErr(g.rt.WipeForInstall())
}

// WriteSnapshotChunk stages one chunk of a group catchup snapshot file.
func (g *KVGroup) WriteSnapshotChunk(family SnapshotFileFamily, name string, off int64, data []byte) error {
	if g.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if !g.rt.Installing() {
		return errors.New("cluster: kvgroup snapshot install is not active")
	}
	if family != SnapshotFamilyBlock {
		return fmt.Errorf("cluster: kvgroup snapshot has no family %d", family)
	}
	if err := validateBlockSnapWriteArgs(name, off, len(data)); err != nil {
		return err
	}

	g.snap.mu.Lock()
	defer g.snap.mu.Unlock()
	if !g.snap.installing {
		return errors.New("cluster: kvgroup snapshot install staging is not active")
	}
	return writeIncomingBlockChunkLocked(g.snap.incoming, g.snap.finalized, name, off, data)
}

// FinalizeSnapshotFile verifies the Castagnoli CRC32C of one staged group
// snapshot file.
func (g *KVGroup) FinalizeSnapshotFile(family SnapshotFileFamily, name string, expectedChecksum uint32) error {
	if g.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if !g.rt.Installing() {
		return errors.New("cluster: kvgroup snapshot install is not active")
	}
	if family != SnapshotFamilyBlock {
		return fmt.Errorf("cluster: kvgroup snapshot has no family %d", family)
	}
	if !pebblesnap.ValidFilename(name) {
		return fmt.Errorf("cluster: invalid snapshot filename %q", name)
	}

	g.snap.mu.Lock()
	defer g.snap.mu.Unlock()
	if !g.snap.installing {
		return errors.New("cluster: kvgroup snapshot install staging is not active")
	}
	return finalizeIncomingBlockFileLocked("kvgroup", g.snap.incoming, g.snap.finalized, name, expectedChecksum)
}

// ResetFromSnapshot imports all partitions from the staged group catchup
// snapshot into pebblepool, persists [0x00][groupID] = snapLSN, flushes,
// resets the WAL anchor, and removes the install marker.
func (g *KVGroup) ResetFromSnapshot(term, snapLSN, prefixHash uint64) error {
	err := g.rt.ResetFromSnapshot(context.Background(), term, snapLSN, prefixHash)
	if err != nil {
		return mapKVShardErr(err)
	}
	g.statsMu.Lock()
	g.lastApplyErr = nil
	g.statsMu.Unlock()
	return nil
}

// AbortSnapshotInstall cleans up an aborted group snapshot install.
func (g *KVGroup) AbortSnapshotInstall() {
	if !g.rt.Installing() {
		return
	}
	_ = g.rt.AbortSnapshotInstall()
}

func (g *KVGroup) stageEmptySnapshotForReset() error {
	raw := encodeKVGroupManifest(kvGroupSnapManifest{
		SnapLSN: 0,
	})
	if err := g.WriteSnapshotChunk(SnapshotFamilyBlock, kvGroupSnapManifestName, 0, raw); err != nil {
		return err
	}
	return g.FinalizeSnapshotFile(SnapshotFamilyBlock, kvGroupSnapManifestName, crc32.Checksum(raw, kvSnapCRC32Table))
}

// Install marker helpers shared by kvGroupEngine.
func (g *KVGroup) hasInstallMarker() (bool, error) { return g.installMarker.Has() }
func (g *KVGroup) writeInstallMarker() error       { return g.installMarker.Write() }
func (g *KVGroup) removeInstallMarker() error      { return g.installMarker.Remove() }

func (g *KVGroup) prepareInstallStaging() {
	g.snap.mu.Lock()
	g.snap.installing = true
	g.snap.incoming = make(map[string][]byte)
	g.snap.finalized = make(map[string]bool)
	g.snap.mu.Unlock()
}

func (g *KVGroup) clearInstallStaging() {
	g.snap.mu.Lock()
	g.snap.installing = false
	g.snap.incoming = nil
	g.snap.finalized = nil
	g.snap.mu.Unlock()
}

type openedGroupSnapshot struct {
	manifest kvGroupSnapManifest
	blobs    map[string][]byte
}

func (g *KVGroup) openStagedGroupSnapshot() (*openedGroupSnapshot, error) {
	g.snap.mu.Lock()
	if !g.snap.installing {
		g.snap.mu.Unlock()
		return nil, errors.New("cluster: kvgroup snapshot install is not active")
	}
	if !g.snap.finalized[kvGroupSnapManifestName] {
		g.snap.mu.Unlock()
		return nil, fmt.Errorf("cluster: kvgroup snapshot missing finalized %q", kvGroupSnapManifestName)
	}
	manifestBlob := bytes.Clone(g.snap.incoming[kvGroupSnapManifestName])
	manifest, err := decodeKVGroupManifest(manifestBlob)
	if err != nil {
		g.snap.mu.Unlock()
		return nil, err
	}
	blobs := make(map[string][]byte, len(manifest.Parts))
	for _, pr := range manifest.Parts {
		if !g.snap.finalized[pr.FileName] {
			g.snap.mu.Unlock()
			return nil, fmt.Errorf("cluster: kvgroup snapshot missing finalized %q", pr.FileName)
		}
		blobs[pr.FileName] = bytes.Clone(g.snap.incoming[pr.FileName])
	}
	g.snap.mu.Unlock()
	return &openedGroupSnapshot{
		manifest: manifest,
		blobs:    blobs,
	}, nil
}

func (g *KVGroup) commitGroupSnapshotInstall(ctx context.Context, expectedLSN uint64, opened *openedGroupSnapshot) (uint64, error) {
	if opened == nil {
		return 0, errors.New("cluster: nil opened kvgroup snapshot")
	}
	if opened.manifest.SnapLSN != expectedLSN {
		return opened.manifest.SnapLSN, fmt.Errorf("cluster: installed kvgroup snapshot applied lsn %d does not match snap lsn %d",
			opened.manifest.SnapLSN, expectedLSN)
	}

	// Wipe any stale partitions in this group before importing the snapshot cut.
	if err := g.hideAndResetGroupInDB(ctx); err != nil {
		return 0, err
	}

	for _, pr := range opened.manifest.Parts {
		it := &kvStreamEntryIterator{data: opened.blobs[pr.FileName]}
		if g.pebbleDB != nil {
			if _, err := pebblepool.ImportPartition(ctx, g.pebbleDB, g.groupID, pr.PartID, pr.Meta, it); err != nil {
				return 0, err
			}
		} else if g.memDB != nil {
			if _, err := pebblepool.ImportMemPartition(ctx, g.memDB, g.groupID, pr.PartID, pr.Meta, it); err != nil {
				return 0, err
			}
		} else {
			return 0, engine.ErrEngineClosed
		}
	}

	// P0-A: Durably persist reclaimed tombstones into pebblepool BEFORE
	// FlushContext so a subsequent restart preserves ReclaimedBelowEpoch!
	for _, ts := range opened.manifest.Tombstones {
		if !ts.PartID.Valid() || !ts.ReclaimedBelowEpoch.Valid() {
			continue
		}
		if g.pebbleDB != nil {
			if err := g.pebbleDB.RecordPartitionTombstone(ctx, g.groupID, ts.PartID, uint64(ts.ReclaimedBelowEpoch)); err != nil {
				return 0, err
			}
		} else if g.memDB != nil {
			if err := g.memDB.RecordPartitionTombstone(ctx, g.groupID, ts.PartID, uint64(ts.ReclaimedBelowEpoch)); err != nil {
				return 0, err
			}
		}
		g.recordReclaimedBelow(ts.PartID, ts.ReclaimedBelowEpoch)
	}

	if err := g.setDBGroupAppliedLSN(expectedLSN); err != nil {
		return 0, err
	}
	g.appliedGroupLSN.Store(expectedLSN)
	if _, err := g.flushDBContext(ctx); err != nil {
		return 0, err
	}

	// Reopen all imported partition handles and rebuild Tables cleanly.
	metaByID := make(map[partition.PartitionID]kvGroupSnapPartRecord, len(opened.manifest.Parts))
	for _, pr := range opened.manifest.Parts {
		metaByID[pr.PartID] = pr
	}
	if err := g.reopenAllPartitionsFromDB(metaByID, expectedLSN); err != nil {
		return 0, err
	}
	for _, ts := range opened.manifest.Tombstones {
		g.recordReclaimedBelow(ts.PartID, ts.ReclaimedBelowEpoch)
	}

	g.clearInstallStaging()
	return expectedLSN, nil
}

func (g *KVGroup) sortedPartitionsSnapshot() []*kvGroupPartition {
	return g.sortedSnapshot()
}

const (
	kvGroupMemSnapName    = "kvgroup.memsnap"
	kvGroupMemSnapTmpName = "kvgroup.memsnap.tmp"
)

func loadKVGroupMemSnapFile(fs sys.FileStore) ([]byte, bool, error) {
	return loadPartMemGroupSnapFile(fs, kvGroupMemSnapName, kvGroupMemSnapTmpName)
}

func (g *KVGroup) persistMemGroupSnap(ctx context.Context, snapLSN uint64) error {
	return g.memSnap.Persist(ctx, snapLSN)
}

func (g *KVGroup) loadMemGroupSnap(ctx context.Context) error {
	tombstones, err := g.memSnap.Load(ctx)
	if err != nil {
		return err
	}
	for _, ts := range tombstones {
		g.recordReclaimedBelow(ts.PartID, ts.ReclaimedBelowEpoch)
	}
	return nil
}

func (g *KVGroup) removeMemGroupSnap() error {
	return g.memSnap.Remove()
}
