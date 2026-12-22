package cluster

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"os"
	"slices"
	"sync"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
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
	kvGroupSnapMagic        = "KVGS"
	kvGroupSnapVersionV1    = uint8(1)
	kvGroupSnapVersion      = uint8(2)

	kvGroupSnapFlagActive        uint8 = 1 << 0
	kvGroupSnapFlagSnapInstalled uint8 = 1 << 1
)

type kvGroupSnapPartRecord struct {
	PartID        partition.PartitionID
	Meta          pebblepool.PartitionMeta
	Active        bool
	SnapInstalled bool
	SnapEpoch     partition.OwnershipEpoch
	SnapSeq       partition.PartitionSeq
	FileName      string
}

type kvGroupSnapTombstone struct {
	PartID              partition.PartitionID
	ReclaimedBelowEpoch partition.OwnershipEpoch
}

type kvGroupSnapManifest struct {
	SnapLSN    uint64
	Parts      []kvGroupSnapPartRecord
	Tombstones []kvGroupSnapTombstone
}

type kvGroupPinnedSnap struct {
	id    uint64
	files map[string][]byte
}

type kvGroupSnapState struct {
	mu         sync.Mutex
	memMarker  bool
	nextPinID  uint64
	pinsByID   map[uint64]*kvGroupPinnedSnap
	installing bool
	incoming   map[string][]byte
	finalized  map[string]bool
}

func encodeKVGroupManifest(m kvGroupSnapManifest) []byte {
	w := newBinWriter(32 + len(m.Parts)*112 + len(m.Tombstones)*16)
	w.buf = append(w.buf, kvGroupSnapMagic...)
	w.putUint8(kvGroupSnapVersion)
	w.putUint64(m.SnapLSN)
	w.putUint32(uint32(len(m.Parts)))
	for _, p := range m.Parts {
		w.putUint64(uint64(p.PartID))
		w.putUint8(uint8(p.Meta.State))
		w.putUint64(p.Meta.Incarnation)
		w.putUint64(p.Meta.AppliedGroupLSN)
		w.putUint64(p.Meta.AppliedPartitionSeq)
		w.putUint64(p.Meta.OwnershipEpoch)
		w.putUint64(p.Meta.FrozenAtSeq)
		w.putUint64(p.Meta.FrozenEpoch)
		w.putUint64(p.Meta.ReclaimedBelowEpoch)
		w.putUint64(p.Meta.StagingTargetGen)
		w.putUint64(p.Meta.SnapDigest)
		var flags uint8
		if p.Active {
			flags |= kvGroupSnapFlagActive
		}
		if p.SnapInstalled {
			flags |= kvGroupSnapFlagSnapInstalled
		}
		w.putUint8(flags)
		w.putUint64(uint64(p.SnapEpoch))
		w.putUint64(uint64(p.SnapSeq))
		w.putString(p.FileName)
	}
	w.putUint32(uint32(len(m.Tombstones)))
	for _, ts := range m.Tombstones {
		w.putUint64(uint64(ts.PartID))
		w.putUint64(uint64(ts.ReclaimedBelowEpoch))
	}
	return w.buf
}

func decodeKVGroupManifest(raw []byte) (kvGroupSnapManifest, error) {
	var m kvGroupSnapManifest
	if len(raw) < 4+1+8+4 {
		return m, fmt.Errorf("%w: truncated kvgroup snapshot manifest", ErrInvalidMessage)
	}
	if string(raw[0:4]) != kvGroupSnapMagic {
		return m, fmt.Errorf("%w: invalid kvgroup snapshot manifest magic", ErrInvalidMessage)
	}
	r := newBinReader(raw[4:])
	ver, err := r.getUint8()
	if err != nil {
		return m, err
	}
	if ver != kvGroupSnapVersionV1 && ver != kvGroupSnapVersion {
		return m, fmt.Errorf("%w: unsupported kvgroup snapshot version %d", ErrIncompatibleFormat, ver)
	}
	if m.SnapLSN, err = r.getUint64(); err != nil {
		return m, err
	}
	n, err := r.getUint32()
	if err != nil {
		return m, err
	}
	if uint64(n) > uint64(r.remaining()/64+1) || n > math.MaxInt32 {
		return m, fmt.Errorf("%w: implausible kvgroup snapshot partition count %d", ErrInvalidMessage, n)
	}
	if n > 0 {
		m.Parts = make([]kvGroupSnapPartRecord, n)
	}
	for i := range n {
		var rec kvGroupSnapPartRecord
		pid, err := r.getUint64()
		if err != nil {
			return m, err
		}
		rec.PartID = partition.PartitionID(pid)
		if !rec.PartID.Valid() {
			return m, fmt.Errorf("%w: invalid partition ID in snapshot manifest", ErrInvalidMessage)
		}
		st, err := r.getUint8()
		if err != nil {
			return m, err
		}
		rec.Meta.Version = pebblepool.PartitionMetaVersion
		rec.Meta.State = pebblepool.PartitionState(st)
		if !rec.Meta.State.Valid() || rec.Meta.State == pebblepool.StateDeleted {
			return m, fmt.Errorf("%w: invalid partition state %d in snapshot manifest", ErrInvalidMessage, st)
		}
		if rec.Meta.Incarnation, err = r.getUint64(); err != nil {
			return m, err
		}
		if rec.Meta.AppliedGroupLSN, err = r.getUint64(); err != nil {
			return m, err
		}
		if rec.Meta.AppliedPartitionSeq, err = r.getUint64(); err != nil {
			return m, err
		}
		if rec.Meta.OwnershipEpoch, err = r.getUint64(); err != nil {
			return m, err
		}
		if rec.Meta.FrozenAtSeq, err = r.getUint64(); err != nil {
			return m, err
		}
		if rec.Meta.FrozenEpoch, err = r.getUint64(); err != nil {
			return m, err
		}
		if rec.Meta.ReclaimedBelowEpoch, err = r.getUint64(); err != nil {
			return m, err
		}
		if ver >= kvGroupSnapVersion {
			if rec.Meta.StagingTargetGen, err = r.getUint64(); err != nil {
				return m, err
			}
			if rec.Meta.SnapDigest, err = r.getUint64(); err != nil {
				return m, err
			}
		}
		flags, err := r.getUint8()
		if err != nil {
			return m, err
		}
		rec.Active = (flags & kvGroupSnapFlagActive) != 0
		rec.SnapInstalled = (flags & kvGroupSnapFlagSnapInstalled) != 0
		se, err := r.getUint64()
		if err != nil {
			return m, err
		}
		rec.SnapEpoch = partition.OwnershipEpoch(se)
		ss, err := r.getUint64()
		if err != nil {
			return m, err
		}
		rec.SnapSeq = partition.PartitionSeq(ss)
		if rec.FileName, err = r.getString(); err != nil {
			return m, err
		}
		if !pebblesnap.ValidFilename(rec.FileName) {
			return m, fmt.Errorf("%w: invalid snapshot partition filename %q", ErrInvalidMessage, rec.FileName)
		}
		m.Parts[i] = rec
	}
	if r.remaining() > 0 {
		nt, err := r.getUint32()
		if err != nil {
			return m, err
		}
		if uint64(nt) > uint64(r.remaining()/16+1) || nt > math.MaxInt32 {
			return m, fmt.Errorf("%w: implausible kvgroup snapshot tombstone count %d", ErrInvalidMessage, nt)
		}
		if nt > 0 {
			m.Tombstones = make([]kvGroupSnapTombstone, nt)
		}
		for i := range nt {
			pid, err := r.getUint64()
			if err != nil {
				return m, err
			}
			rb, err := r.getUint64()
			if err != nil {
				return m, err
			}
			m.Tombstones[i] = kvGroupSnapTombstone{
				PartID:              partition.PartitionID(pid),
				ReclaimedBelowEpoch: partition.OwnershipEpoch(rb),
			}
		}
	}
	if err := r.checkDone(); err != nil {
		return m, err
	}
	return m, nil
}

type kvStreamEntryIterator struct {
	data []byte
	off  int
	key  []byte
	val  []byte
	err  error
}

func (it *kvStreamEntryIterator) Next() bool {
	if it.err != nil || it.off >= len(it.data) {
		return false
	}
	if len(it.data)-it.off < 4 {
		it.err = fmt.Errorf("%w: truncated kv stream key length", ErrInvalidMessage)
		return false
	}
	kLen := int(binary.BigEndian.Uint32(it.data[it.off : it.off+4]))
	it.off += 4
	if kLen < 0 || len(it.data)-it.off < kLen+4 {
		it.err = fmt.Errorf("%w: truncated kv stream key body", ErrInvalidMessage)
		return false
	}
	it.key = it.data[it.off : it.off+kLen : it.off+kLen]
	it.off += kLen
	vLen := int(binary.BigEndian.Uint32(it.data[it.off : it.off+4]))
	it.off += 4
	if vLen < 0 || len(it.data)-it.off < vLen {
		it.err = fmt.Errorf("%w: truncated kv stream value body", ErrInvalidMessage)
		return false
	}
	it.val = it.data[it.off : it.off+vLen : it.off+vLen]
	it.off += vLen
	return true
}

func (it *kvStreamEntryIterator) Key() []byte   { return it.key }
func (it *kvStreamEntryIterator) Value() []byte { return it.val }
func (it *kvStreamEntryIterator) Err() error    { return it.err }

func appendKVStreamEntry(dst, k, v []byte) []byte {
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(k)))
	dst = append(dst, lenBuf[:]...)
	dst = append(dst, k...)
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(v)))
	dst = append(dst, lenBuf[:]...)
	dst = append(dst, v...)
	return dst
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
	if !pebblesnap.ValidFilename(name) {
		return fmt.Errorf("cluster: invalid snapshot filename %q", name)
	}
	if off < 0 || int64(len(data)) > math.MaxInt64-off {
		return fmt.Errorf("cluster: invalid snapshot write offset %d len %d", off, len(data))
	}

	g.snap.mu.Lock()
	defer g.snap.mu.Unlock()
	if !g.snap.installing {
		return errors.New("cluster: kvgroup snapshot install staging is not active")
	}
	buf := g.snap.incoming[name]
	if off == 0 && len(data) == 0 {
		if buf == nil {
			g.snap.incoming[name] = []byte{}
		}
		return nil
	}
	end := off + int64(len(data))
	if end > int64(math.MaxInt) {
		return fmt.Errorf("cluster: snapshot chunk end %d exceeds max slice size", end)
	}
	if end > int64(cap(buf)) {
		newCap := int64(cap(buf)) * 2
		if newCap < end {
			newCap = end
		}
		if newCap > int64(math.MaxInt) {
			newCap = end
		}
		grown := make([]byte, end, newCap)
		copy(grown, buf)
		buf = grown
	} else if end > int64(len(buf)) {
		buf = buf[:end]
	}
	copy(buf[off:], data)
	g.snap.incoming[name] = buf
	return nil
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
	data, ok := g.snap.incoming[name]
	if !ok {
		data = []byte{}
		g.snap.incoming[name] = data
	}
	gotCRC := crc32.Checksum(data, kvSnapCRC32Table)
	if gotCRC != expectedChecksum {
		delete(g.snap.incoming, name)
		delete(g.snap.finalized, name)
		return fmt.Errorf("%w: kvgroup snapshot %q checksum mismatch (got 0x%08x, want 0x%08x)",
			ErrInvalidMessage, name, gotCRC, expectedChecksum)
	}
	g.snap.finalized[name] = true
	return nil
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

// Install marker helpers shared by kvGroupEngine.
func (g *KVGroup) hasInstallMarker() (bool, error) {
	if g.markerMgr != nil {
		return g.markerMgr.HasInstallMarker()
	}
	if g.metaFS != nil {
		return installmarker.Has(g.metaFS)
	}
	g.snap.mu.Lock()
	m := g.snap.memMarker
	g.snap.mu.Unlock()
	return m, nil
}

func (g *KVGroup) writeInstallMarker() error {
	if g.markerMgr != nil {
		err := g.markerMgr.WriteInstallMarker()
		if err != nil && errors.Is(err, engine.ErrInstallMarkerIndeterminate) {
			return fmt.Errorf("%w: %w", shard.ErrInstallMarkerIndeterminate, err)
		}
		return err
	}
	if g.metaFS != nil {
		err := installmarker.Write(g.metaFS)
		if err != nil && errors.Is(err, engine.ErrInstallMarkerIndeterminate) {
			return fmt.Errorf("%w: %w", shard.ErrInstallMarkerIndeterminate, err)
		}
		return err
	}
	g.snap.mu.Lock()
	g.snap.memMarker = true
	g.snap.mu.Unlock()
	return nil
}

func (g *KVGroup) removeInstallMarker() error {
	if g.markerMgr != nil {
		return g.markerMgr.RemoveInstallMarker()
	}
	if g.metaFS != nil {
		return installmarker.Remove(g.metaFS)
	}
	g.snap.mu.Lock()
	g.snap.memMarker = false
	g.snap.mu.Unlock()
	return nil
}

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
	g.mu.RLock()
	out := make([]*kvGroupPartition, 0, len(g.partitions))
	for _, p := range g.partitions {
		out = append(out, p)
	}
	g.mu.RUnlock()
	slices.SortFunc(out, func(a, b *kvGroupPartition) int {
		if a.partID < b.partID {
			return -1
		}
		if a.partID > b.partID {
			return 1
		}
		return 0
	})
	return out
}

const (
	kvGroupMemSnapName    = "kvgroup.memsnap"
	kvGroupMemSnapTmpName = "kvgroup.memsnap.tmp"
	kvGroupMemSnapMagic   = uint32(0x4B56474D) // "KVGM"
	kvGroupMemSnapVersion = uint32(1)
)

var kvGroupMemSnapCRCTable = crc32.MakeTable(crc32.Castagnoli)

func encodeKVGroupMemSnap(manifest kvGroupSnapManifest, blobs map[string][]byte) []byte {
	manBytes := encodeKVGroupManifest(manifest)
	size := 4 + 4 + 4 + len(manBytes) + 4 + 4
	for _, pr := range manifest.Parts {
		size += 8 + 4 + len(blobs[pr.FileName])
	}
	w := newBinWriter(size)
	w.putUint32(kvGroupMemSnapMagic)
	w.putUint32(kvGroupMemSnapVersion)
	w.putBytes(manBytes)
	w.putUint32(uint32(len(manifest.Parts)))
	for _, pr := range manifest.Parts {
		w.putUint64(uint64(pr.PartID))
		w.putBytes(blobs[pr.FileName])
	}
	crc := crc32.Checksum(w.buf, kvGroupMemSnapCRCTable)
	w.putUint32(crc)
	return w.buf
}

func decodeKVGroupMemSnap(data []byte) (kvGroupSnapManifest, map[string][]byte, error) {
	if len(data) < 16 {
		return kvGroupSnapManifest{}, nil, fmt.Errorf("%w: kvgroup memsnap truncated", ErrInvalidMessage)
	}
	body := data[:len(data)-4]
	wantCRC := binary.LittleEndian.Uint32(data[len(data)-4:])
	if gotCRC := crc32.Checksum(body, kvGroupMemSnapCRCTable); gotCRC != wantCRC {
		return kvGroupSnapManifest{}, nil, fmt.Errorf("%w: kvgroup memsnap crc mismatch", ErrInvalidMessage)
	}
	r := newBinReader(body)
	magic, err := r.getUint32()
	if err != nil {
		return kvGroupSnapManifest{}, nil, err
	}
	if magic != kvGroupMemSnapMagic {
		return kvGroupSnapManifest{}, nil, fmt.Errorf("%w: bad kvgroup memsnap magic", ErrInvalidMessage)
	}
	ver, err := r.getUint32()
	if err != nil {
		return kvGroupSnapManifest{}, nil, err
	}
	if ver != kvGroupMemSnapVersion {
		return kvGroupSnapManifest{}, nil, fmt.Errorf("%w: unsupported kvgroup memsnap version %d", ErrInvalidMessage, ver)
	}
	manBytes, err := r.getBytes()
	if err != nil {
		return kvGroupSnapManifest{}, nil, err
	}
	man, err := decodeKVGroupManifest(manBytes)
	if err != nil {
		return kvGroupSnapManifest{}, nil, err
	}
	count, err := r.getUint32()
	if err != nil {
		return kvGroupSnapManifest{}, nil, err
	}
	if int(count) != len(man.Parts) {
		return kvGroupSnapManifest{}, nil, fmt.Errorf("%w: kvgroup memsnap part count mismatch", ErrInvalidMessage)
	}
	blobs := make(map[string][]byte, len(man.Parts))
	for i := range man.Parts {
		pid, err := r.getUint64()
		if err != nil {
			return kvGroupSnapManifest{}, nil, err
		}
		if partition.PartitionID(pid) != man.Parts[i].PartID {
			return kvGroupSnapManifest{}, nil, fmt.Errorf("%w: kvgroup memsnap part id mismatch", ErrInvalidMessage)
		}
		blob, err := r.getBytes()
		if err != nil {
			return kvGroupSnapManifest{}, nil, err
		}
		blobs[man.Parts[i].FileName] = blob
	}
	if err := r.checkDone(); err != nil {
		return kvGroupSnapManifest{}, nil, err
	}
	return man, blobs, nil
}

func loadKVGroupMemSnapFile(fs sys.FileStore) ([]byte, bool, error) {
	if fs == nil {
		return nil, false, nil
	}
	names, err := fs.List()
	if err != nil {
		return nil, false, err
	}
	if slices.Contains(names, kvGroupMemSnapTmpName) {
		_ = fs.Remove(kvGroupMemSnapTmpName)
	}
	if !slices.Contains(names, kvGroupMemSnapName) {
		return nil, false, nil
	}
	f, err := fs.Open(kvGroupMemSnapName)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	defer func() { _ = f.Close() }()
	sz, err := f.Size()
	if err != nil {
		return nil, false, err
	}
	if sz == 0 {
		return nil, false, nil
	}
	buf := make([]byte, sz)
	n, err := f.Pread(buf, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, false, err
	}
	if int64(n) != sz {
		return nil, false, fmt.Errorf("%w: short read %s (%d < %d)", ErrInvalidMessage, kvGroupMemSnapName, n, sz)
	}
	return buf, true, nil
}

func (g *KVGroup) persistMemGroupSnap(ctx context.Context, snapLSN uint64) error {
	if g.memDB == nil || g.metaFS == nil {
		return nil
	}
	// P0-8: Export directly from MemDB's single immutable durable snapshot
	// (created atomically by FlushContext) under d.mu.RLock() so kvgroup.memsnap
	// never mixes mismatched cross-partition LSNs.
	gm, durableParts, tombstones, err := g.memDB.ExportMemGroupDurable(ctx, g.groupID)
	if err != nil {
		return err
	}
	if gm.AppliedGroupLSN > 0 {
		snapLSN = gm.AppliedGroupLSN
	}
	manifest := kvGroupSnapManifest{
		SnapLSN:    snapLSN,
		Parts:      make([]kvGroupSnapPartRecord, 0, len(durableParts)),
		Tombstones: make([]kvGroupSnapTombstone, 0, len(tombstones)),
	}
	blobs := make(map[string][]byte, len(durableParts))
	for _, part := range durableParts {
		var stream []byte
		for _, kv := range part.Entries {
			stream = appendKVStreamEntry(stream, kv.Key, kv.Value)
		}
		if stream == nil {
			stream = []byte{}
		}
		fileName := fmt.Sprintf("part-%d.bin", part.PartitionID)
		rec := kvGroupSnapPartRecord{
			PartID:        part.PartitionID,
			Meta:          part.Meta,
			FileName:      fileName,
			Active:        part.Meta.State == pebblepool.StateActive || part.Meta.State == pebblepool.StateFrozen,
			SnapInstalled: part.Meta.State == pebblepool.StateStaging,
		}
		if part.Meta.State == pebblepool.StateStaging {
			rec.SnapEpoch = partition.OwnershipEpoch(part.Meta.OwnershipEpoch)
			rec.SnapSeq = partition.PartitionSeq(part.Meta.AppliedPartitionSeq)
		}
		manifest.Parts = append(manifest.Parts, rec)
		blobs[fileName] = stream
	}
	for _, ts := range tombstones {
		if ts.Meta.ReclaimedBelowEpoch > 0 {
			manifest.Tombstones = append(manifest.Tombstones, kvGroupSnapTombstone{
				PartID:              ts.PartitionID,
				ReclaimedBelowEpoch: partition.OwnershipEpoch(ts.Meta.ReclaimedBelowEpoch),
			})
		}
	}
	encoded := encodeKVGroupMemSnap(manifest, blobs)
	f, err := g.metaFS.Open(kvGroupMemSnapTmpName)
	if err != nil {
		return err
	}
	if err := f.Truncate(0); err != nil {
		_ = f.Close()
		_ = g.metaFS.Remove(kvGroupMemSnapTmpName)
		return err
	}
	if _, err := f.Pwrite(encoded, 0); err != nil {
		_ = f.Close()
		_ = g.metaFS.Remove(kvGroupMemSnapTmpName)
		return err
	}
	if err := f.Fdatasync(); err != nil {
		_ = f.Close()
		_ = g.metaFS.Remove(kvGroupMemSnapTmpName)
		return err
	}
	if err := f.Close(); err != nil {
		_ = g.metaFS.Remove(kvGroupMemSnapTmpName)
		return err
	}
	if err := g.metaFS.Rename(kvGroupMemSnapTmpName, kvGroupMemSnapName); err != nil {
		_ = g.metaFS.Remove(kvGroupMemSnapTmpName)
		return err
	}
	return g.metaFS.SyncDir()
}

func (g *KVGroup) loadMemGroupSnap(ctx context.Context) error {
	if g.memDB == nil {
		return nil
	}
	// If memDB already has data for this group (e.g. shared MemPool reopen), skip file load.
	// Without an entry in wal.ckpt, recovery sets the WAL floor to AppliedGroupLSN+1.
	// Flush memDB (and persist kvgroup.memsnap when metaFS is configured) first so a
	// subsequent power loss or MemDB.Crash cannot lose unflushed writes and trigger a
	// false WAL gap wipe on the next open.
	if gm, ok, err := g.memDB.ReadGroupMeta(g.groupID); err != nil {
		return err
	} else if ok && gm.AppliedGroupLSN > 0 {
		if g.wal != nil && g.wal.Checkpoint(g.groupID) == 0 {
			if err := g.memDB.FlushContext(ctx); err != nil {
				return err
			}
			if g.metaFS != nil {
				if err := g.persistMemGroupSnap(ctx, gm.AppliedGroupLSN); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if g.metaFS == nil {
		return nil
	}
	data, found, err := loadKVGroupMemSnapFile(g.metaFS)
	if err != nil || !found {
		return err
	}
	man, blobs, err := decodeKVGroupMemSnap(data)
	if err != nil {
		return err
	}
	for _, pr := range man.Parts {
		it := &kvStreamEntryIterator{data: blobs[pr.FileName]}
		if _, err := pebblepool.ImportMemPartition(ctx, g.memDB, g.groupID, pr.PartID, pr.Meta, it); err != nil {
			return err
		}
	}
	for _, ts := range man.Tombstones {
		if !ts.PartID.Valid() || !ts.ReclaimedBelowEpoch.Valid() {
			continue
		}
		if err := g.memDB.RecordPartitionTombstone(ctx, g.groupID, ts.PartID, uint64(ts.ReclaimedBelowEpoch)); err != nil {
			return err
		}
		g.recordReclaimedBelow(ts.PartID, ts.ReclaimedBelowEpoch)
	}
	if err := g.memDB.SetGroupAppliedLSN(g.groupID, man.SnapLSN); err != nil {
		return err
	}
	return g.memDB.FlushContext(ctx)
}

func (g *KVGroup) removeMemGroupSnap() error {
	if g.metaFS == nil {
		return nil
	}
	for _, name := range []string{kvGroupMemSnapName, kvGroupMemSnapTmpName} {
		if err := g.metaFS.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return g.metaFS.SyncDir()
}
