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
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/partgroup"
	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/pebblesnap"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

const (
	// QueueGroupPebbleSnapshotEngineTag identifies pebblepool-backed QueueGroup snapshots.
	QueueGroupPebbleSnapshotEngineTag = "pebblepool-queue/v1"
	// QueueGroupMemSnapshotEngineTag identifies MemPool-backed QueueGroup snapshots.
	QueueGroupMemSnapshotEngineTag = "mempool-queue/v1"

	qGroupSnapManifestName = "manifest.bin"
	qGroupSnapMagic        = "QGRP"
	qGroupSnapVersion      = uint8(1)

	qPartSnapManifestMagic = "QPSM"
	qPartSnapManifestVer   = uint8(1)

	// maxQueueCheckpointBytes caps decoded CheckpointLen in incoming live-move
	// manifests so a malformed manifest cannot trigger unbounded RAM allocation.
	maxQueueCheckpointBytes uint64 = 64 << 20

	// Framed PartSnapEntry section tags for QueueGroup live partition moves.
	qSnapSecManifest   byte = 0x01
	qSnapSecCheckpoint byte = 0x02
	qSnapSecPebbleKV   byte = 0x03
	qSnapSecColdLogSeg byte = 0x04

	qGroupMemSnapName    = "queuegroup.memsnap"
	qGroupMemSnapTmpName = "queuegroup.memsnap.tmp"
)

// -----------------------------------------------------------------------------
// Live Partition Move Snapshot Transfer (Resumable + Streaming coldlog/)
// -----------------------------------------------------------------------------

type qPartSnapSegMeta struct {
	SegmentID      uint64
	FileSize       uint64
	FullFileCRC32C uint32
	StreamKind     uint16
	MinWALSeq      uint64
	MaxWALSeq      uint64
	RecordCount    uint64
}

type qPartSnapManifest struct {
	PartitionID      partition.PartitionID
	Epoch            partition.OwnershipEpoch
	SnapSeq          partition.PartitionSeq
	TargetGen        uint64
	CheckpointLen    uint64
	CheckpointCRC32C uint32
	PebbleEntryCount uint64
	PebbleExportLen  uint64
	Segments         []qPartSnapSegMeta
}

func encodeQPartSnapManifest(m qPartSnapManifest) []byte {
	w := newBinWriter(64 + len(m.Segments)*46)
	w.Buf = append(w.Buf, qPartSnapManifestMagic...)
	w.PutUint8(qPartSnapManifestVer)
	w.PutUint64(uint64(m.PartitionID))
	w.PutUint64(uint64(m.Epoch))
	w.PutUint64(uint64(m.SnapSeq))
	w.PutUint64(m.TargetGen)
	w.PutUint64(m.CheckpointLen)
	w.PutUint32(m.CheckpointCRC32C)
	w.PutUint64(m.PebbleEntryCount)
	w.PutUint64(m.PebbleExportLen)
	w.PutUint32(uint32(len(m.Segments)))
	for _, s := range m.Segments {
		w.PutUint64(s.SegmentID)
		w.PutUint64(s.FileSize)
		w.PutUint32(s.FullFileCRC32C)
		w.PutUint16(s.StreamKind)
		w.PutUint64(s.MinWALSeq)
		w.PutUint64(s.MaxWALSeq)
		w.PutUint64(s.RecordCount)
	}
	crc := crc32.Checksum(w.Buf, kvSnapCRC32Table)
	w.PutUint32(crc)
	return w.Buf
}

func decodeQPartSnapManifest(raw []byte) (qPartSnapManifest, error) {
	var m qPartSnapManifest
	if len(raw) < 4+1+8*6+4+4+4 {
		return m, fmt.Errorf("%w: truncated queue partition snapshot manifest", ErrInvalidMessage)
	}
	body := raw[:len(raw)-4]
	wantCRC := binary.LittleEndian.Uint32(raw[len(raw)-4:])
	if crc32.Checksum(body, kvSnapCRC32Table) != wantCRC {
		return m, fmt.Errorf("%w: queue partition snapshot manifest crc mismatch", ErrInvalidMessage)
	}
	if string(body[0:4]) != qPartSnapManifestMagic {
		return m, fmt.Errorf("%w: bad queue partition snapshot manifest magic", ErrInvalidMessage)
	}
	r := newBinReader(body[4:])
	ver, err := r.GetUint8()
	if err != nil {
		return m, err
	}
	if ver != qPartSnapManifestVer {
		return m, fmt.Errorf("%w: unsupported queue partition snapshot manifest version %d", ErrInvalidMessage, ver)
	}
	pid, err := r.GetUint64()
	if err != nil {
		return m, err
	}
	m.PartitionID = partition.PartitionID(pid)
	ep, err := r.GetUint64()
	if err != nil {
		return m, err
	}
	m.Epoch = partition.OwnershipEpoch(ep)
	ss, err := r.GetUint64()
	if err != nil {
		return m, err
	}
	m.SnapSeq = partition.PartitionSeq(ss)
	if m.TargetGen, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.CheckpointLen, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.CheckpointCRC32C, err = r.GetUint32(); err != nil {
		return m, err
	}
	if m.PebbleEntryCount, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.PebbleExportLen, err = r.GetUint64(); err != nil {
		return m, err
	}
	nSegs, err := r.GetUint32()
	if err != nil {
		return m, err
	}
	if uint64(nSegs) > uint64(r.Remaining()/46+1) || nSegs > math.MaxInt32 {
		return m, fmt.Errorf("%w: implausible segment count %d", ErrInvalidMessage, nSegs)
	}
	if nSegs > 0 {
		m.Segments = make([]qPartSnapSegMeta, nSegs)
	}
	for i := range nSegs {
		var s qPartSnapSegMeta
		if s.SegmentID, err = r.GetUint64(); err != nil {
			return m, err
		}
		if s.FileSize, err = r.GetUint64(); err != nil {
			return m, err
		}
		if s.FullFileCRC32C, err = r.GetUint32(); err != nil {
			return m, err
		}
		if s.StreamKind, err = r.GetUint16(); err != nil {
			return m, err
		}
		if s.MinWALSeq, err = r.GetUint64(); err != nil {
			return m, err
		}
		if s.MaxWALSeq, err = r.GetUint64(); err != nil {
			return m, err
		}
		if s.RecordCount, err = r.GetUint64(); err != nil {
			return m, err
		}
		m.Segments[i] = s
	}
	if err := r.CheckDone(); err != nil {
		return m, err
	}
	return m, nil
}

func appendCRC32C(dst []byte, crc uint32) []byte {
	return binary.BigEndian.AppendUint32(dst, crc)
}

func verifyChunkValueCRC(prefix, valWithCRC []byte) ([]byte, error) {
	if len(valWithCRC) < 4 {
		return nil, fmt.Errorf("%w: truncated snapshot chunk crc", ErrInvalidMessage)
	}
	body := valWithCRC[:len(valWithCRC)-4]
	want := binary.BigEndian.Uint32(valWithCRC[len(valWithCRC)-4:])
	h := crc32.New(kvSnapCRC32Table)
	if len(prefix) > 0 {
		_, _ = h.Write(prefix)
	}
	_, _ = h.Write(body)
	if got := h.Sum32(); got != want {
		return nil, fmt.Errorf("%w: snapshot chunk crc mismatch (got 0x%08x, want 0x%08x)", ErrInvalidMessage, got, want)
	}
	return body, nil
}

func computeFramedCRC(prefix, body []byte) uint32 {
	h := crc32.New(kvSnapCRC32Table)
	if len(prefix) > 0 {
		_, _ = h.Write(prefix)
	}
	_, _ = h.Write(body)
	return h.Sum32()
}

type qPartSnapReadSession struct {
	partgroup.SnapReadBase
	mu          sync.Mutex
	closed      bool
	snapSeq     partition.PartitionSeq
	pebbleSnap  *pebblepool.PartitionSnapshot
	memSnap     *pebblepool.MemPartitionSnapshot
	coldLog     *coldlog.Store
	movePin     *coldlog.MovePin
	ckptData    []byte
	manifest    qPartSnapManifest
	manifestRaw []byte
}

func (s *qPartSnapReadSession) CloseReadSession() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.closeUnlocked()
}

func (s *qPartSnapReadSession) closeUnlocked() {
	if s.movePin != nil {
		s.movePin.Release()
		s.movePin = nil
	}
	if s.pebbleSnap != nil {
		_ = s.pebbleSnap.Close()
		s.pebbleSnap = nil
	}
	if s.memSnap != nil {
		_ = s.memSnap.Close()
		s.memSnap = nil
	}
	s.coldLog = nil
}

type qPartSnapInstallBuffer struct {
	partgroup.SnapInstallBase
	partID partition.PartitionID

	hasManifest     bool
	manifest        qPartSnapManifest
	manifestSegByID map[uint64]qPartSnapSegMeta

	ckptBuf      []byte
	ckptReceived uint64

	importer      *pebblepool.PartitionImporter
	memImporter   *pebblepool.MemPartitionImporter
	pebbleDigest  partgroup.SnapDigestState
	pebbleLastKey []byte
	pebbleBytes   uint64
	pebbleCount   uint64

	stageFS          sys.FileStore
	stageDir         string
	coldInstallStore *coldlog.Store
	activeSegID      uint64
	activeSegWriter  *coldlog.ImportSegmentWriter
	completedSegs    map[uint64]coldlog.SegmentInfo
}

func (buf *qPartSnapInstallBuffer) AbortInstall() {
	if buf == nil {
		return
	}
	if buf.activeSegWriter != nil {
		_ = buf.activeSegWriter.Abort()
		buf.activeSegWriter = nil
	}
	if buf.coldInstallStore != nil {
		_ = buf.coldInstallStore.Close()
		buf.coldInstallStore = nil
	}
	if buf.stageDir != "" {
		_ = os.RemoveAll(buf.stageDir)
		buf.stageDir = ""
	}
	if buf.importer != nil {
		_ = buf.importer.Abort()
	}
	if buf.memImporter != nil {
		_ = buf.memImporter.Abort()
	}
}

func (g *QueueGroup) effectiveStagingGen(partID partition.PartitionID, part *queueGroupPartition) uint64 {
	var gen uint64
	if part != nil {
		part.Mu.RLock()
		if !part.Reclaimed {
			gen = part.StagingTargetGen
		}
		part.Mu.RUnlock()
	}
	if mgen := g.partMig.StagingGen(partID); mgen > gen {
		gen = mgen
	}
	return gen
}

func (g *QueueGroup) advanceStagingGen(partID partition.PartitionID, part *queueGroupPartition, gen uint64, clearBuffers bool) {
	if gen == 0 {
		return
	}
	g.partMig.AdvanceStagingGen(partID, gen, clearBuffers)
	if part != nil {
		part.Mu.Lock()
		if !part.Reclaimed && gen > part.StagingTargetGen {
			part.StagingTargetGen = gen
		}
		part.Mu.Unlock()
	}
}

// hasExpiredMigrationSessions reports whether any live-move snapshot read
// session or staging install buffer has exceeded its idle TTL.
func (g *QueueGroup) hasExpiredMigrationSessions() bool {
	return g.partMig.HasExpired(g.clock.MonoNow())
}

// EvictExpiredMigrationSessions closes any idle live-move snapshot read
// sessions and aborts any expired staging install buffers to release movePins
// and staging resources promptly.
func (g *QueueGroup) EvictExpiredMigrationSessions() {
	g.partMig.EvictExpired(g.clock.MonoNow())
}

// ClosePartitionSnapshotSession closes and removes an active partition snapshot
// read session, releasing its Pebble snapshot and coldlog movePins.
func (g *QueueGroup) ClosePartitionSnapshotSession(snapID uint64) {
	g.partMig.CloseRead(snapID)
}

func isExactItemCanceled(
	queueID uint64,
	groupID [16]byte,
	enqueueSeq uint64,
	flags uint16,
	bulkCancels map[uint64]uint64,
	windowedBulkCancels map[uint64][]coldstore.WindowedBulkCancel,
) bool {
	if bulkSeq, ok := bulkCancels[queueID]; ok && enqueueSeq <= bulkSeq {
		return true
	}
	if flags&stqueue.ItemFlagFinalize != 0 {
		return false
	}
	for _, w := range windowedBulkCancels[queueID] {
		if w.Matches(groupID, enqueueSeq, flags) {
			return true
		}
	}
	return false
}

// scanPartSnapForMove scans an immutable partition snapshot strictly off
// WithEngine and PauseAndDrainApply, decoding 0x7C|0x03 and 0x7C|0x05 cancel
// tombstones first so live 0x7B items can be distinguished from canceled ones.
func (g *QueueGroup) scanPartSnapForMove(
	ctx context.Context,
	pebbleSnap *pebblepool.PartitionSnapshot,
	memSnap *pebblepool.MemPartitionSnapshot,
) (
	pebbleBytes uint64,
	pebbleCount uint64,
	liveSegSet map[uint64]struct{},
	canceledSegSet map[uint64]struct{},
	err error,
) {
	bulkCancels := make(map[uint64]uint64)
	windowedBulkCancels := make(map[uint64][]coldstore.WindowedBulkCancel)
	liveSegSet = make(map[uint64]struct{})
	canceledSegSet = make(map[uint64]struct{})

	cancelLow := []byte{coldstore.FamilyMeta, coldstore.MetaSubtypeBulkCancel}
	cancelUp := []byte{coldstore.FamilyMeta, coldstore.MetaSubtypeWindowedBulkCancel + 1}

	recordCancel := func(lk, v []byte) error {
		if len(lk) < 2 || lk[0] != coldstore.FamilyMeta {
			return nil
		}
		switch lk[1] {
		case coldstore.MetaSubtypeBulkCancel:
			qID, kerr := coldstore.DecodeBulkCancelKey(lk)
			if kerr != nil {
				return kerr
			}
			seq, verr := coldstore.DecodeCancelVal(v)
			if verr != nil {
				return verr
			}
			if seq > bulkCancels[qID] {
				bulkCancels[qID] = seq
			}
		case coldstore.MetaSubtypeWindowedBulkCancel:
			qID, cancelSeq, kerr := coldstore.DecodeWindowedBulkCancelKey(lk)
			if kerr != nil {
				return kerr
			}
			startMS, endMS, verr := coldstore.DecodeWindowedBulkCancelVal(v)
			if verr != nil {
				return verr
			}
			windowedBulkCancels[qID] = append(windowedBulkCancels[qID], coldstore.WindowedBulkCancel{
				QueueID:   qID,
				StartMS:   startMS,
				EndMS:     endMS,
				CancelSeq: cancelSeq,
			})
		}
		return nil
	}

	recordEntry := func(lk, v []byte) error {
		pebbleBytes += uint64(len(lk) + len(v))
		pebbleCount++
		if len(lk) > 0 && lk[0] == coldstore.FamilyExactItem {
			_, enqSeq, kerr := coldstore.DecodeExactItemKey(lk)
			if kerr != nil {
				return kerr
			}
			ev, verr := coldstore.DecodeExactItemVal(v)
			if verr != nil {
				return verr
			}
			if ev.Ref.SegmentID != 0 {
				if isExactItemCanceled(ev.QueueID, ev.GroupID, enqSeq, ev.Flags, bulkCancels, windowedBulkCancels) {
					canceledSegSet[ev.Ref.SegmentID] = struct{}{}
				} else {
					liveSegSet[ev.Ref.SegmentID] = struct{}{}
				}
			}
		}
		return nil
	}

	scanRange := func(lower, upper []byte, visit func(lk, v []byte) error) error {
		var seen uint64
		if pebbleSnap != nil {
			it, ierr := pebbleSnap.NewIter(lower, upper)
			if ierr != nil {
				return ierr
			}
			defer func() {
				if it != nil {
					_ = it.Close()
				}
			}()
			for ok := it.First(); ok; ok = it.Next() {
				if seen&0x3FF == 0 {
					if cerr := ctx.Err(); cerr != nil {
						return contextCauseOrErr(ctx)
					}
					if g.rt.Closed() {
						return engine.ErrEngineClosed
					}
				}
				seen++
				v, verr := it.ValueAndErr()
				if verr != nil {
					return verr
				}
				if uerr := visit(it.LogicalKey(), v); uerr != nil {
					return uerr
				}
			}
			ierr = it.Error()
			cerr := it.Close()
			it = nil
			if ierr != nil {
				return ierr
			}
			return cerr
		}
		if memSnap != nil {
			it, ierr := memSnap.NewIter(lower, upper)
			if ierr != nil {
				return ierr
			}
			defer func() {
				if it != nil {
					_ = it.Close()
				}
			}()
			for ok := it.First(); ok; ok = it.Next() {
				if seen&0x3FF == 0 {
					if cerr := ctx.Err(); cerr != nil {
						return contextCauseOrErr(ctx)
					}
					if g.rt.Closed() {
						return engine.ErrEngineClosed
					}
				}
				seen++
				if uerr := visit(it.LogicalKey(), it.Value()); uerr != nil {
					return uerr
				}
			}
			cerr := it.Close()
			it = nil
			return cerr
		}
		return ErrPartNotFound
	}

	if err = scanRange(cancelLow, cancelUp, recordCancel); err != nil {
		return 0, 0, nil, nil, err
	}
	if err = scanRange(nil, nil, recordEntry); err != nil {
		return 0, 0, nil, nil, err
	}
	return pebbleBytes, pebbleCount, liveSegSet, canceledSegSet, nil
}

// ReadPartitionSnapshotChunk pulls one framed, resumable snapshot chunk
// containing the manifest, queuev2 checkpoint, pebblepool KV export (including
// outbox 0x50..0x55 and coldstore 0x78..0x7C keys), and byte-for-byte sealed
// coldlog segment files pinned via BeginMovePin. When req.CloseOnly is true,
// the matching read session (or all sessions for PartitionID/OwnershipEpoch
// when SnapID == 0) is closed and its movePin released without reading entries.
func (g *QueueGroup) ReadPartitionSnapshotChunk(ctx context.Context, req PartSnapReadReq) (PartSnapReadResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return PartSnapReadResp{}, contextCauseOrErr(ctx)
	}
	if !req.PartitionID.Valid() {
		return PartSnapReadResp{}, partition.ErrInvalidPartitionID
	}
	if g.rt.Closed() {
		return PartSnapReadResp{}, engine.ErrEngineClosed
	}
	if req.CloseOnly {
		g.partMig.CloseReadsForReq(req)
		return PartSnapReadResp{
			SnapID:         req.SnapID,
			OwnershipEpoch: req.OwnershipEpoch,
			Done:           true,
		}, nil
	}
	if g.rt.Fenced() {
		return PartSnapReadResp{}, engine.ErrFenced
	}
	if err := g.rt.UnhealthyError(); err != nil {
		return PartSnapReadResp{}, err
	}

	if !req.OwnershipEpoch.Valid() {
		return PartSnapReadResp{}, partition.ErrInvalidOwnershipEpoch
	}

	part := g.partition(req.PartitionID)
	if part == nil {
		return PartSnapReadResp{}, ErrPartNotFound
	}
	part.Mu.RLock()
	if part.Reclaimed || part.ReclaimFencing {
		part.Mu.RUnlock()
		return PartSnapReadResp{}, ErrPartReclaimed
	}
	localEpoch := part.LocalEpoch
	part.Mu.RUnlock()

	if err := partgroup.MapEpochErr(partition.ValidateOwner(req.OwnershipEpoch, localEpoch)); err != nil {
		return PartSnapReadResp{}, err
	}

	maxBytes := int(req.MaxBytes)
	if maxBytes <= 0 {
		maxBytes = defaultPartSnapChunkBytes
	}
	now := g.clock.MonoNow()

	var (
		sess         *qPartSnapReadSession
		isNewSession bool
	)
	if req.SnapID == 0 {
		if err := g.FlushPendingReplicatedContext(ctx); err != nil {
			return PartSnapReadResp{}, err
		}

		if g.partMig.PrepareNewRead(req.PartitionID, now) {
			return PartSnapReadResp{}, fmt.Errorf("%w: too many active partition snapshot sessions", ErrCatchupAborted)
		}

		// Pre-flush checkpoint, pending coldstore SSTs, and active coldlog
		// segments off PauseAndDrainApply so the paused cut only flushes any
		// incremental writes that arrived since pre-flush. Hold snapImportMu.RLock
		// so p.qv2.Checkpoint never races with a staged directory swap.
		if err := g.rt.WithEngine(func(shard.Engine) error {
			g.meta.SnapImportMu.RLock()
			defer g.meta.SnapImportMu.RUnlock()

			if g.rt.Closed() {
				return engine.ErrEngineClosed
			}
			if g.rt.Wiping() || g.rt.Installing() {
				return ErrNeedCatchup
			}
			p := g.partition(req.PartitionID)
			if p == nil || p.Retired.Load() || p.qv2 == nil || p.coldLog == nil {
				return ErrPartNotFound
			}
			p.Mu.RLock()
			if p.Reclaimed || p.ReclaimFencing {
				p.Mu.RUnlock()
				return ErrPartReclaimed
			}
			if err := partgroup.MapEpochErr(partition.ValidateOwner(req.OwnershipEpoch, p.LocalEpoch)); err != nil {
				p.Mu.RUnlock()
				return err
			}
			p.Mu.RUnlock()

			p.gcMu.Lock()
			defer p.gcMu.Unlock()
			if p.Retired.Load() || p.qv2 == nil || p.coldLog == nil {
				return ErrPartNotFound
			}
			isFrozen := p.poolMeta().State == pebblepool.StateFrozen
			if !isFrozen {
				if _, err := p.qv2.Checkpoint(ctx); err != nil {
					if errors.Is(err, pebblepool.ErrPartitionFrozen) {
						isFrozen = true
					} else {
						return g.observeColdErr(err)
					}
				}
			}
			if p.coldStore != nil && !isFrozen {
				if _, err := p.coldStore.FlushPendingSST(ctx); err != nil && !errors.Is(err, pebblepool.ErrPartitionFrozen) {
					return g.observeColdErr(err)
				}
			}
			if _, err := p.coldLog.SealAll(); err != nil {
				return g.observeColdErr(err)
			}
			return nil
		}); err != nil {
			return PartSnapReadResp{}, mapQueueGroupErr(err)
		}

		s := &qPartSnapReadSession{
			SnapReadBase: partSnapReadBase{
				PartID:     req.PartitionID,
				Epoch:      localEpoch,
				LastAccess: now,
			},
		}
		sessionRegistered := false
		defer func() {
			if !sessionRegistered {
				s.CloseReadSession()
			}
		}()

		var (
			ckptData []byte
			snapSeq  partition.PartitionSeq
			coldPin  *coldlog.SnapshotPin
			coldLog  *coldlog.Store
			partRef  *queueGroupPartition
		)
		defer func() {
			if coldPin != nil {
				coldPin.Release()
			}
		}()

		// Phase 1: O(1) atomic cut under snapImportMu.RLock + PauseAndDrainApply
		// + p.gcMu so queuev2, Pebble, and coldlog capture the exact same
		// PartitionSeq cut, then release apply pause and WithEngine before
		// scanning Pebble.
		if err := g.rt.WithEngine(func(shard.Engine) error {
			g.meta.SnapImportMu.RLock()
			defer g.meta.SnapImportMu.RUnlock()

			g.rt.PauseAndDrainApply()
			defer g.rt.ResumeApply()

			if g.rt.Closed() {
				return engine.ErrEngineClosed
			}
			if g.rt.Wiping() || g.rt.Installing() {
				return ErrNeedCatchup
			}
			p := g.partition(req.PartitionID)
			if p == nil || p.Retired.Load() || p.qv2 == nil || p.coldLog == nil {
				return ErrPartNotFound
			}
			p.Mu.RLock()
			if p.Reclaimed || p.ReclaimFencing {
				p.Mu.RUnlock()
				return ErrPartReclaimed
			}
			if err := partgroup.MapEpochErr(partition.ValidateOwner(req.OwnershipEpoch, p.LocalEpoch)); err != nil {
				p.Mu.RUnlock()
				return err
			}
			p.Mu.RUnlock()

			p.gcMu.Lock()
			defer p.gcMu.Unlock()

			if p.Retired.Load() || p.qv2 == nil || p.coldLog == nil {
				return ErrPartNotFound
			}
			isFrozen := p.poolMeta().State == pebblepool.StateFrozen
			var ckptInfo queueengine.CheckpointInfo
			if !isFrozen {
				var err error
				ckptInfo, err = p.qv2.Checkpoint(ctx)
				if err != nil {
					if errors.Is(err, pebblepool.ErrPartitionFrozen) {
						isFrozen = true
						ckptInfo = queueengine.CheckpointInfo{}
					} else {
						return g.observeColdErr(err)
					}
				}
			}
			// Always read the current checkpoint payload inside the paused cut
			// rather than reusing pre-flush bytes so non-WAL checkpoint updates
			// (such as arena spills at the same CheckpointSeq) stay consistent
			// with the Pebble snapshot cut.
			var err error
			ckptData, err = readQueuePartCheckpointData(p, ckptInfo)
			if err != nil {
				return g.observeColdErr(err)
			}
			if p.coldStore != nil && !isFrozen {
				if _, err := p.coldStore.FlushPendingSST(ctx); err != nil && !errors.Is(err, pebblepool.ErrPartitionFrozen) {
					return g.observeColdErr(err)
				}
			}
			if _, err := p.coldLog.SealAll(); err != nil {
				return g.observeColdErr(err)
			}
			pin, err := p.coldLog.BeginPinSnapshot()
			if err != nil {
				return g.observeColdErr(err)
			}
			coldPin = pin
			coldLog = p.coldLog
			partRef = p
			snapSeq = ckptInfo.CheckpointSeq
			if snapSeq == 0 && isFrozen {
				snapSeq = p.durableCheckpointSeq()
			}

			if p.pebbleHandle != nil {
				snap, err := p.pebbleHandle.NewSnapshot()
				if err != nil {
					return err
				}
				meta, err := snap.ReadMeta()
				if err != nil {
					_ = snap.Close()
					return err
				}
				if partition.PartitionSeq(meta.AppliedPartitionSeq) > snapSeq {
					snapSeq = partition.PartitionSeq(meta.AppliedPartitionSeq)
				}
				s.pebbleSnap = snap
			} else if p.memHandle != nil {
				snap, err := p.memHandle.NewSnapshot()
				if err != nil {
					return err
				}
				meta, err := snap.ReadMeta()
				if err != nil {
					_ = snap.Close()
					return err
				}
				if partition.PartitionSeq(meta.AppliedPartitionSeq) > snapSeq {
					snapSeq = partition.PartitionSeq(meta.AppliedPartitionSeq)
				}
				s.memSnap = snap
			} else {
				return ErrPartNotFound
			}
			return nil
		}); err != nil {
			return PartSnapReadResp{}, mapQueueGroupErr(err)
		}

		// Phase 2: Scan the immutable Pebble snapshot, verify live 0x7B segment
		// references, acquire movePins, and encode the manifest strictly off
		// WithEngine and PauseAndDrainApply. coldPin keeps cut segments alive
		// until movePin is acquired.
		pebbleBytes, pebbleCount, liveSegSet, canceledSegSet, scanErr := g.scanPartSnapForMove(ctx, s.pebbleSnap, s.memSnap)
		if scanErr != nil {
			return PartSnapReadResp{}, mapQueueGroupErr(scanErr)
		}

		liveSegIDs := make([]uint64, 0, len(liveSegSet)+len(canceledSegSet))
		for sid := range liveSegSet {
			liveSegIDs = append(liveSegIDs, sid)
		}
		slices.Sort(liveSegIDs)
		for _, sid := range liveSegIDs {
			info, ok := coldLog.SegmentInfo(sid)
			if !ok {
				return PartSnapReadResp{}, fmt.Errorf("queue partition snapshot: live item references missing coldlog segment %d", sid)
			}
			if !info.Sealed {
				return PartSnapReadResp{}, fmt.Errorf("queue partition snapshot: live item references unsealed coldlog segment %d", sid)
			}
		}
		for sid := range canceledSegSet {
			if _, already := liveSegSet[sid]; already {
				continue
			}
			if info, ok := coldLog.SegmentInfo(sid); ok && info.Sealed {
				liveSegIDs = append(liveSegIDs, sid)
			}
		}
		slices.Sort(liveSegIDs)

		movePin, err := coldLog.BeginMovePin(liveSegIDs)
		if err != nil {
			if errors.Is(err, coldlog.ErrClosed) {
				if g.rt.Closed() {
					return PartSnapReadResp{}, engine.ErrEngineClosed
				}
				if g.rt.Wiping() || g.rt.Installing() {
					return PartSnapReadResp{}, ErrNeedCatchup
				}
				return PartSnapReadResp{}, ErrPartNotFound
			}
			return PartSnapReadResp{}, mapQueueGroupErr(g.observeColdErr(err))
		}
		s.movePin = movePin
		coldPin.Release()
		coldPin = nil

		pinManifest := movePin.Manifest()
		segs := make([]qPartSnapSegMeta, len(pinManifest))
		for i, pm := range pinManifest {
			segs[i] = qPartSnapSegMeta{
				SegmentID:      pm.SegmentID,
				FileSize:       pm.FileSize,
				FullFileCRC32C: pm.FullFileCRC32C,
				StreamKind:     uint16(pm.StreamKind),
				MinWALSeq:      pm.MinWALSeq,
				MaxWALSeq:      pm.MaxWALSeq,
				RecordCount:    pm.RecordCount,
			}
		}

		s.snapSeq = snapSeq
		s.coldLog = coldLog
		s.ckptData = ckptData
		s.manifest = qPartSnapManifest{
			PartitionID:      req.PartitionID,
			Epoch:            localEpoch,
			SnapSeq:          snapSeq,
			CheckpointLen:    uint64(len(ckptData)),
			CheckpointCRC32C: crc32.Checksum(ckptData, kvSnapCRC32Table),
			PebbleEntryCount: pebbleCount,
			PebbleExportLen:  pebbleBytes,
			Segments:         segs,
		}
		s.manifestRaw = encodeQPartSnapManifest(s.manifest)

		// Phase 3: O(1) session registration inside WithEngine + partMigMu so
		// Close, Fence, WipeForInstall, ReclaimPartition, and UnfreezePartition
		// cannot race past session detach and leave orphaned movePins.
		regErr := g.rt.WithEngine(func(shard.Engine) error {
			if _, err := g.partMig.RegisterRead(s, g.rt.Term(), g.clock.MonoNow(), func() error {
				if g.rt.Closed() {
					return engine.ErrEngineClosed
				}
				if g.rt.Fenced() {
					return engine.ErrFenced
				}
				if g.Role() != queueengine.RolePrimary {
					return ErrNotPrimary
				}
				if g.rt.Wiping() || g.rt.Installing() {
					return ErrNeedCatchup
				}
				curPart := g.partition(req.PartitionID)
				if curPart == nil || curPart != partRef || curPart.Retired.Load() {
					return ErrPartNotFound
				}
				curPart.Mu.RLock()
				if curPart.Reclaimed || curPart.ReclaimFencing {
					curPart.Mu.RUnlock()
					return ErrPartReclaimed
				}
				vErr := partgroup.MapEpochErr(partition.ValidateOwner(req.OwnershipEpoch, curPart.LocalEpoch))
				curPart.Mu.RUnlock()
				return vErr
			}); err != nil {
				return err
			}
			sessionRegistered = true
			return nil
		})
		if regErr != nil {
			return PartSnapReadResp{}, mapQueueGroupErr(regErr)
		}
		sess = s
		isNewSession = true
	} else {
		var ok bool
		sess, ok = g.partMig.LookupAndTouchRead(req.SnapID, now)
		if !ok || sess == nil || sess.PartID != req.PartitionID {
			return PartSnapReadResp{}, fmt.Errorf("%w: partition snapshot session %d not found", ErrCatchupAborted, req.SnapID)
		}
		if sess.Epoch != req.OwnershipEpoch {
			return PartSnapReadResp{}, ErrPartStaleEpoch
		}
	}

	returnOK := false
	if isNewSession {
		defer func() {
			if returnOK {
				return
			}
			g.partMig.DetachAndCloseReadIfMatch(sess.ID, sess)
		}()
	}

	var (
		entries    []PartSnapEntry
		nextCursor []byte
		done       bool
	)

	readErr := g.rt.WithEngine(func(shard.Engine) error {
		sess.mu.Lock()
		defer sess.mu.Unlock()
		if sess.closed {
			return fmt.Errorf("%w: partition snapshot session %d closed", ErrCatchupAborted, sess.ID)
		}

		// Decode resumable cursor:
		// empty -> start at qSnapSecManifest
		// [0x01] -> manifest
		// [0x02][offset:8B] -> checkpoint bytes
		// [0x03][nextLogicalKey...] -> pebble KV entries
		// [0x04][segIdx:4B][offset:8B] -> coldlog segment bytes
		sec := qSnapSecManifest
		var ckptOff uint64
		var pebbleCursor []byte
		var segIdx uint32
		var segOff uint64

		if len(req.Cursor) > 0 {
			sec = req.Cursor[0]
			switch sec {
			case qSnapSecManifest:
			case qSnapSecCheckpoint:
				if len(req.Cursor) != 9 {
					return fmt.Errorf("%w: invalid checkpoint cursor", ErrInvalidMessage)
				}
				ckptOff = binary.BigEndian.Uint64(req.Cursor[1:9])
			case qSnapSecPebbleKV:
				pebbleCursor = req.Cursor[1:]
			case qSnapSecColdLogSeg:
				if len(req.Cursor) != 13 {
					return fmt.Errorf("%w: invalid coldlog cursor", ErrInvalidMessage)
				}
				segIdx = binary.BigEndian.Uint32(req.Cursor[1:5])
				segOff = binary.BigEndian.Uint64(req.Cursor[5:13])
			default:
				return fmt.Errorf("%w: unknown snapshot cursor section %d", ErrInvalidMessage, sec)
			}
		}

		usedBytes := 0
		hasBudget := func(add int) bool {
			return len(entries) == 0 || usedBytes+add <= maxBytes
		}

		// Section 1: Manifest.
		if sec == qSnapSecManifest {
			entries = append(entries, PartSnapEntry{
				Key:   []byte{qSnapSecManifest},
				Value: bytes.Clone(sess.manifestRaw),
			})
			usedBytes += 1 + len(sess.manifestRaw)
			sec = qSnapSecCheckpoint
			ckptOff = 0
		}

		// Section 2: Checkpoint bytes.
		if sec == qSnapSecCheckpoint {
			for ckptOff < uint64(len(sess.ckptData)) {
				rem := uint64(len(sess.ckptData)) - ckptOff
				avail := maxBytes - usedBytes
				if len(entries) > 0 && avail <= 16 {
					var cur [9]byte
					cur[0] = qSnapSecCheckpoint
					binary.BigEndian.PutUint64(cur[1:9], ckptOff)
					nextCursor = cur[:]
					return nil
				}
				take := rem
				if avail > 16 && uint64(avail-16) < take {
					take = uint64(avail - 16)
				} else if avail <= 16 && uint64(maxBytes) < take {
					take = uint64(maxBytes)
				}
				var k [9]byte
				k[0] = qSnapSecCheckpoint
				binary.BigEndian.PutUint64(k[1:9], ckptOff)
				chunk := sess.ckptData[ckptOff : ckptOff+take]
				crc := computeFramedCRC(k[:], chunk)
				val := make([]byte, len(chunk)+4)
				copy(val, chunk)
				binary.BigEndian.PutUint32(val[len(chunk):], crc)

				entries = append(entries, PartSnapEntry{Key: bytes.Clone(k[:]), Value: val})
				usedBytes += len(k) + len(val)
				ckptOff += take
			}
			sec = qSnapSecPebbleKV
			pebbleCursor = nil
		}

		// Section 3: Pebble KV export (outbox 0x50..0x55 + coldstore 0x79..0x7C).
		if sec == qSnapSecPebbleKV {
			stopPebble := false
			emitKV := func(k, v []byte) bool {
				entryCost := 1 + len(k) + len(v) + 4
				if !hasBudget(entryCost) {
					cur := make([]byte, 1+len(k))
					cur[0] = qSnapSecPebbleKV
					copy(cur[1:], k)
					nextCursor = cur
					stopPebble = true
					return false
				}
				fk := make([]byte, 1+len(k))
				fk[0] = qSnapSecPebbleKV
				copy(fk[1:], k)
				crc := computeFramedCRC(k, v)
				fv := make([]byte, len(v)+4)
				copy(fv, v)
				binary.BigEndian.PutUint32(fv[len(v):], crc)
				entries = append(entries, PartSnapEntry{Key: fk, Value: fv})
				usedBytes += entryCost
				return true
			}

			if sess.pebbleSnap != nil {
				it, err := sess.pebbleSnap.NewIter(pebbleCursor, nil)
				if err != nil {
					return err
				}
				defer func() {
					if it != nil {
						_ = it.Close()
					}
				}()
				for ok := it.First(); ok; ok = it.Next() {
					if err := ctx.Err(); err != nil {
						return contextCauseOrErr(ctx)
					}
					v, verr := it.ValueAndErr()
					if verr != nil {
						return verr
					}
					if !emitKV(it.LogicalKey(), v) {
						break
					}
				}
				ierr := it.Error()
				cerr := it.Close()
				it = nil
				if ierr != nil {
					return ierr
				}
				if cerr != nil {
					return cerr
				}
			} else if sess.memSnap != nil {
				it, err := sess.memSnap.NewIter(pebbleCursor, nil)
				if err != nil {
					return err
				}
				defer func() {
					if it != nil {
						_ = it.Close()
					}
				}()
				for ok := it.First(); ok; ok = it.Next() {
					if err := ctx.Err(); err != nil {
						return contextCauseOrErr(ctx)
					}
					if !emitKV(it.LogicalKey(), it.Value()) {
						break
					}
				}
				cerr := it.Close()
				it = nil
				if cerr != nil {
					return cerr
				}
			}
			if stopPebble {
				return nil
			}
			sec = qSnapSecColdLogSeg
			segIdx = 0
			segOff = 0
		}

		// Section 4: ColdLog sealed segment files read byte-for-byte via ReadSegmentChunkContext.
		if sec == qSnapSecColdLogSeg {
			for int(segIdx) < len(sess.manifest.Segments) {
				segMeta := sess.manifest.Segments[segIdx]
				for segOff < segMeta.FileSize {
					avail := maxBytes - usedBytes
					if len(entries) > 0 && avail < coldlog.PageSize+32 {
						var cur [13]byte
						cur[0] = qSnapSecColdLogSeg
						binary.BigEndian.PutUint32(cur[1:5], segIdx)
						binary.BigEndian.PutUint64(cur[5:13], segOff)
						nextCursor = cur[:]
						return nil
					}
					readMax := avail - 32
					if readMax < coldlog.PageSize {
						readMax = max(maxBytes, coldlog.PageSize)
					}
					// Align read size down to PageSize when possible for aligned I/O.
					if readMax > coldlog.PageSize {
						readMax = (readMax / coldlog.PageSize) * coldlog.PageSize
					}
					rawChunk, _, rerr := sess.coldLog.ReadSegmentChunkContext(ctx, segMeta.SegmentID, int64(segOff), readMax)
					if rerr != nil {
						return rerr
					}
					if len(rawChunk) == 0 {
						if segOff < segMeta.FileSize {
							return io.ErrUnexpectedEOF
						}
						break
					}
					var k [17]byte
					k[0] = qSnapSecColdLogSeg
					binary.BigEndian.PutUint64(k[1:9], segMeta.SegmentID)
					binary.BigEndian.PutUint64(k[9:17], segOff)
					crc := computeFramedCRC(k[:], rawChunk)
					val := make([]byte, len(rawChunk)+4)
					copy(val, rawChunk)
					binary.BigEndian.PutUint32(val[len(rawChunk):], crc)

					entries = append(entries, PartSnapEntry{Key: bytes.Clone(k[:]), Value: val})
					usedBytes += len(k) + len(val)
					segOff += uint64(len(rawChunk))

					if usedBytes >= maxBytes && (segOff < segMeta.FileSize || int(segIdx)+1 < len(sess.manifest.Segments)) {
						nextIdx := segIdx
						nextOff := segOff
						if nextOff >= segMeta.FileSize {
							nextIdx++
							nextOff = 0
						}
						var cur [13]byte
						cur[0] = qSnapSecColdLogSeg
						binary.BigEndian.PutUint32(cur[1:5], nextIdx)
						binary.BigEndian.PutUint64(cur[5:13], nextOff)
						nextCursor = cur[:]
						return nil
					}
				}
				segIdx++
				segOff = 0
			}
		}

		done = true
		return nil
	})
	if readErr != nil {
		return PartSnapReadResp{}, mapQueueGroupErr(readErr)
	}

	// Keep the read session and its movePin alive after Done == true until
	// the caller sends an explicit CloseOnly release (after target install or
	// activation, or on abort), ReclaimPartition removes the partition, or
	// idle TTL eviction reaps an abandoned session.
	g.partMig.TouchRead(sess.ID, sess, g.clock.MonoNow())

	returnOK = true
	return PartSnapReadResp{
		SnapID:         sess.ID,
		SnapSeq:        sess.snapSeq,
		OwnershipEpoch: sess.Epoch,
		Entries:        entries,
		NextCursor:     nextCursor,
		Done:           done,
	}, nil
}

// InstallPartitionSnapshotChunk stages one framed snapshot chunk on the
// destination group primary. On Final == true, it finalizes all coldlog
// segments, writes the queuev2 checkpoint, imports the Pebble partition into
// StateStaging, reopens the staging engines, and quorum-commits qPartOpSnapInstall.
func (g *QueueGroup) InstallPartitionSnapshotChunk(ctx context.Context, req PartSnapInstallReq) (PartSnapInstallResp, error) {
	return g.installOrStagePartitionSnapshotChunk(ctx, req, true, nil, nil)
}

// InstallPartitionSnapshotChunkWithFollowers fans out chunks to followers inside
// migMu after primary validation passes and before committing qPartOpSnapInstall.
func (g *QueueGroup) InstallPartitionSnapshotChunkWithFollowers(
	ctx context.Context,
	req PartSnapInstallReq,
	stageFollowers func(context.Context, PartSnapInstallReq) error,
) (PartSnapInstallResp, error) {
	return g.installOrStagePartitionSnapshotChunk(ctx, req, true, stageFollowers, nil)
}

// StagePartitionSnapshotChunk performs follower-side local pre-staging of one
// framed partition snapshot chunk without committing qPartOpSnapInstall in WAL.
func (g *QueueGroup) StagePartitionSnapshotChunk(ctx context.Context, req PartSnapInstallReq) (PartSnapInstallResp, error) {
	return g.installOrStagePartitionSnapshotChunk(ctx, req, false, nil, nil)
}

// StagePartitionSnapshotChunkWithVerify invokes verifyFollower both upfront and
// under snapImportMu + PauseAndDrainApply before finishing the local import.
func (g *QueueGroup) StagePartitionSnapshotChunkWithVerify(
	ctx context.Context,
	req PartSnapInstallReq,
	verifyFollower func() error,
) (PartSnapInstallResp, error) {
	return g.installOrStagePartitionSnapshotChunk(ctx, req, false, nil, verifyFollower)
}

func (g *QueueGroup) validateSnapInstallEligibility(req PartSnapInstallReq) (*queueGroupPartition, uint64, error) {
	existing, _, existingGen, err := g.meta.ValidateSnapInstallEligibility(
		req,
		(*queueGroupPartition).lifecycleState,
		func(p *queueGroupPartition) partition.PartitionSeq {
			p.Mu.RLock()
			seq := p.lastStagedPartSeq
			p.Mu.RUnlock()
			return seq
		},
	)
	return existing, existingGen, err
}

func (g *QueueGroup) hasPendingApplyForPartition(partID partition.PartitionID) bool {
	return g.applyQ.PendingForPartition(partID) > 0
}

func (g *QueueGroup) installOrStagePartitionSnapshotChunk(
	ctx context.Context,
	req PartSnapInstallReq,
	commitWAL bool,
	stageFollowers func(context.Context, PartSnapInstallReq) error,
	verifyFollower func() error,
) (PartSnapInstallResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return PartSnapInstallResp{}, contextCauseOrErr(ctx)
	}
	if !req.PartitionID.Valid() {
		return PartSnapInstallResp{}, partition.ErrInvalidPartitionID
	}
	if !req.ExpectedEpoch.Valid() {
		return PartSnapInstallResp{}, partition.ErrInvalidOwnershipEpoch
	}
	if req.SnapID == 0 {
		return PartSnapInstallResp{}, fmt.Errorf("%w: snap ID must be non-zero", ErrInvalidMessage)
	}
	if g.rt.Closed() {
		return PartSnapInstallResp{}, engine.ErrEngineClosed
	}
	if commitWAL && g.rt.Fenced() {
		return PartSnapInstallResp{}, engine.ErrFenced
	}
	if !commitWAL && (g.rt.Wiping() || g.rt.Installing()) {
		return PartSnapInstallResp{}, ErrNeedCatchup
	}
	if err := g.rt.UnhealthyError(); err != nil {
		return PartSnapInstallResp{}, err
	}
	if verifyFollower != nil {
		if err := verifyFollower(); err != nil {
			return PartSnapInstallResp{}, err
		}
	}

	migMu := g.meta.MigMuFor(req.PartitionID)
	migMu.Lock()
	defer migMu.Unlock()

	existing, existingGen, err := g.validateSnapInstallEligibility(req)
	if err != nil {
		return PartSnapInstallResp{}, err
	}

	key := partSnapInstallKey{PartID: req.PartitionID, SnapID: req.SnapID}
	now := g.clock.MonoNow()

	preCompleted, hasPreCompleted, curGen, preErr := g.partMig.PreValidateInstall(req, existingGen, now, nil)
	if preErr != nil {
		return PartSnapInstallResp{}, preErr
	}

	if hasPreCompleted {
		localMatches := false
		if p := g.partition(req.PartitionID); p != nil {
			m := p.poolMeta()
			if m.State == pebblepool.StateStaging &&
				m.OwnershipEpoch == uint64(req.ExpectedEpoch) &&
				m.AppliedPartitionSeq == uint64(req.SnapSeq) &&
				m.SnapDigest == preCompleted.Digest {
				localMatches = true
			}
		}
		if localMatches {
			if stageFollowers != nil {
				if err := stageFollowers(ctx, req); err != nil {
					return PartSnapInstallResp{}, err
				}
			}
			if !commitWAL {
				return PartSnapInstallResp{DurableSeq: 0, SnapInstalled: false}, nil
			}
			if p := g.partition(req.PartitionID); p != nil {
				p.Mu.RLock()
				alreadyCommitted := p.SnapInstalled && p.SnapEpoch == req.ExpectedEpoch && p.SnapSeq == req.SnapSeq
				p.Mu.RUnlock()
				if alreadyCommitted {
					return PartSnapInstallResp{DurableSeq: req.SnapSeq, SnapInstalled: true}, nil
				}
			}
			effGen := max(curGen, max(req.TargetGen, preCompleted.TargetGen))
			if _, _, err := g.stageAndCommitControlOp(ctx, req.PartitionID, req.ExpectedEpoch, req.SnapSeq, partControlOp{
				Op:            partOpSnapInstall,
				SnapSeq:       req.SnapSeq,
				SnapEpoch:     req.ExpectedEpoch,
				Incarnation:   preCompleted.Incarnation,
				TargetGen:     effGen,
				SnapDigest:    preCompleted.Digest,
				ColdLogDigest: preCompleted.ColdLogDigest,
			}); err != nil {
				return PartSnapInstallResp{}, err
			}
			return PartSnapInstallResp{DurableSeq: req.SnapSeq, SnapInstalled: true}, nil
		}
	}

	// Pre-validate every entry's CRC before fanning out to followers or
	// mutating local state so corrupt chunks are rejected cleanly and allow
	// callers to retry from the exact same offset without tearing down the
	// resumable staging session.
	for _, ent := range req.Entries {
		if len(ent.Key) == 0 {
			return PartSnapInstallResp{}, fmt.Errorf("%w: empty snapshot entry key", ErrInvalidMessage)
		}
		switch ent.Key[0] {
		case qSnapSecManifest:
			if _, merr := decodeQPartSnapManifest(ent.Value); merr != nil {
				return PartSnapInstallResp{}, merr
			}
		case qSnapSecCheckpoint:
			if len(ent.Key) != 9 {
				return PartSnapInstallResp{}, fmt.Errorf("%w: invalid checkpoint entry key len %d", ErrInvalidMessage, len(ent.Key))
			}
			if _, cerr := verifyChunkValueCRC(ent.Key, ent.Value); cerr != nil {
				return PartSnapInstallResp{}, cerr
			}
		case qSnapSecPebbleKV:
			if _, cerr := verifyChunkValueCRC(ent.Key[1:], ent.Value); cerr != nil {
				return PartSnapInstallResp{}, cerr
			}
		case qSnapSecColdLogSeg:
			if len(ent.Key) != 17 {
				return PartSnapInstallResp{}, fmt.Errorf("%w: invalid coldlog entry key len %d", ErrInvalidMessage, len(ent.Key))
			}
			if _, cerr := verifyChunkValueCRC(ent.Key, ent.Value); cerr != nil {
				return PartSnapInstallResp{}, cerr
			}
		default:
			return PartSnapInstallResp{}, fmt.Errorf("%w: unknown snapshot section %d", ErrInvalidMessage, ent.Key[0])
		}
	}

	if stageFollowers != nil {
		if err := stageFollowers(ctx, req); err != nil {
			return PartSnapInstallResp{}, err
		}
	}

	lastChunkMeta := partgroup.MakeSnapChunkMeta(req.Entries)
	buf, foundBuf, effGen, updateExistingGen, isDuplicateChunk, lookupErr := g.partMig.CheckoutOrPrepareInstall(req, existingGen, now)
	if lookupErr != nil {
		return PartSnapInstallResp{}, lookupErr
	}

	if !foundBuf {
		// Stage incoming coldlog segments and checkpoint into an isolated
		// per-attempt staging dir/FS so an aborted, retargeted, or crashed
		// transfer never touches or wipes live g.partitions[partID] or part-<id>/.
		var createdBuf *qPartSnapInstallBuffer
		impErr := g.rt.WithEngine(func(shard.Engine) error {
			if g.rt.Closed() {
				return engine.ErrEngineClosed
			}
			if g.rt.Wiping() || g.rt.Installing() {
				return ErrNeedCatchup
			}
			var (
				pebImp *pebblepool.PartitionImporter
				memImp *pebblepool.MemPartitionImporter
				err    error
			)
			if g.pebbleDB != nil {
				pebImp, err = g.pebbleDB.NewPartitionImporter(ctx, g.groupID, req.PartitionID)
				if err != nil {
					return err
				}
			} else if g.memDB != nil {
				memImp, err = g.memDB.NewMemPartitionImporter(ctx, g.groupID, req.PartitionID)
				if err != nil {
					return err
				}
			} else {
				return engine.ErrEngineClosed
			}

			var (
				stageFS  sys.FileStore
				stageDir string
			)
			if g.cfg.ColdLogDir != "" && g.cfg.ColdLogFSFactory == nil {
				stageDir = filepath.Join(g.cfg.ColdLogDir, fmt.Sprintf("part-%d.stage-%d", req.PartitionID, req.SnapID))
				_ = os.RemoveAll(stageDir)
				stageFS, err = sys.NewOSFileStore(stageDir)
			} else {
				stageFS = sim.NewSimFS(sim.NewRand(uint64(req.PartitionID)*1009 + req.SnapID + 17))
			}
			if err != nil {
				if pebImp != nil {
					_ = pebImp.Abort()
				}
				if memImp != nil {
					_ = memImp.Abort()
				}
				return err
			}
			coldStore, err := coldlog.OpenForInstall(g.coldLogConfigFor(req.PartitionID, req.ExpectedEpoch, stageFS))
			if err != nil {
				if stageDir != "" {
					_ = os.RemoveAll(stageDir)
				}
				if pebImp != nil {
					_ = pebImp.Abort()
				}
				if memImp != nil {
					_ = memImp.Abort()
				}
				return err
			}
			if err := coldStore.BeginInstall(); err != nil {
				_ = coldStore.Close()
				if stageDir != "" {
					_ = os.RemoveAll(stageDir)
				}
				if pebImp != nil {
					_ = pebImp.Abort()
				}
				if memImp != nil {
					_ = memImp.Abort()
				}
				return err
			}

			cand := &qPartSnapInstallBuffer{
				SnapInstallBase: partSnapInstallBase{
					Epoch:      req.ExpectedEpoch,
					TargetGen:  req.TargetGen,
					LastAccess: now,
					InUse:      true,
				},
				partID:           req.PartitionID,
				importer:         pebImp,
				memImporter:      memImp,
				pebbleDigest:     partgroup.NewSnapDigestState(),
				stageFS:          stageFS,
				stageDir:         stageDir,
				coldInstallStore: coldStore,
				completedSegs:    make(map[uint64]coldlog.SegmentInfo),
			}
			if regErr := g.partMig.RegisterInstall(key, cand, now, func() error {
				if g.rt.Closed() {
					return engine.ErrEngineClosed
				}
				if g.rt.Wiping() || g.rt.Installing() {
					return ErrNeedCatchup
				}
				return nil
			}); regErr != nil {
				return regErr
			}
			createdBuf = cand
			return nil
		})
		if impErr != nil {
			return PartSnapInstallResp{}, mapQueueGroupErr(impErr)
		}
		buf = createdBuf
	}

	detachAndAbortBuf := func() {
		g.partMig.DetachAndAbortInstall(key, buf)
	}

	mutatingBuf := false
	defer func() {
		g.partMig.ReleaseInstall(key, buf, g.clock.MonoNow(), mutatingBuf)
	}()

	// Apply chunk entries into streaming importers (O(1) RAM for coldlog & Pebble).
	if !isDuplicateChunk {
		mutatingBuf = true
		for _, ent := range req.Entries {
			switch ent.Key[0] {
			case qSnapSecManifest:
				if buf.hasManifest {
					mutatingBuf = false
					detachAndAbortBuf()
					return PartSnapInstallResp{}, fmt.Errorf("%w: duplicate snapshot manifest", ErrInvalidMessage)
				}
				man, merr := decodeQPartSnapManifest(ent.Value)
				if merr != nil {
					mutatingBuf = false
					detachAndAbortBuf()
					return PartSnapInstallResp{}, merr
				}
				if man.PartitionID != req.PartitionID {
					mutatingBuf = false
					detachAndAbortBuf()
					return PartSnapInstallResp{}, partition.ErrWrongPartition
				}
				if man.Epoch > req.ExpectedEpoch || man.SnapSeq != req.SnapSeq ||
					(man.TargetGen != 0 && req.TargetGen != 0 && man.TargetGen != req.TargetGen) {
					mutatingBuf = false
					detachAndAbortBuf()
					return PartSnapInstallResp{}, ErrPartStaleEpoch
				}
				if man.CheckpointLen > maxQueueCheckpointBytes {
					mutatingBuf = false
					detachAndAbortBuf()
					return PartSnapInstallResp{}, fmt.Errorf("%w: checkpoint len %d exceeds cap %d", ErrInvalidMessage, man.CheckpointLen, maxQueueCheckpointBytes)
				}
				buf.hasManifest = true
				buf.manifest = man
				buf.manifestSegByID = make(map[uint64]qPartSnapSegMeta, len(man.Segments))
				for _, s := range man.Segments {
					buf.manifestSegByID[s.SegmentID] = s
				}
				if man.CheckpointLen > 0 {
					buf.ckptBuf = make([]byte, man.CheckpointLen)
				}

			case qSnapSecCheckpoint:
				if !buf.hasManifest {
					mutatingBuf = false
					detachAndAbortBuf()
					return PartSnapInstallResp{}, fmt.Errorf("%w: checkpoint chunk before manifest", ErrInvalidMessage)
				}
				off := binary.BigEndian.Uint64(ent.Key[1:9])
				chunk, cerr := verifyChunkValueCRC(ent.Key, ent.Value)
				if cerr != nil {
					mutatingBuf = false
					return PartSnapInstallResp{}, cerr
				}
				if off != buf.ckptReceived {
					mutatingBuf = false
					detachAndAbortBuf()
					return PartSnapInstallResp{}, fmt.Errorf("%w: non-contiguous checkpoint offset %d (want %d)", ErrInvalidMessage, off, buf.ckptReceived)
				}
				if off > buf.manifest.CheckpointLen || uint64(len(chunk)) > buf.manifest.CheckpointLen-off {
					mutatingBuf = false
					detachAndAbortBuf()
					return PartSnapInstallResp{}, fmt.Errorf("%w: checkpoint chunk exceeds manifest len", ErrInvalidMessage)
				}
				copy(buf.ckptBuf[off:], chunk)
				buf.ckptReceived = off + uint64(len(chunk))

			case qSnapSecPebbleKV:
				if !buf.hasManifest {
					mutatingBuf = false
					detachAndAbortBuf()
					return PartSnapInstallResp{}, fmt.Errorf("%w: pebble kv chunk before manifest", ErrInvalidMessage)
				}
				lk := ent.Key[1:]
				lv, cerr := verifyChunkValueCRC(lk, ent.Value)
				if cerr != nil {
					mutatingBuf = false
					return PartSnapInstallResp{}, cerr
				}
				if len(buf.pebbleLastKey) > 0 && bytes.Compare(buf.pebbleLastKey, lk) >= 0 {
					mutatingBuf = false
					detachAndAbortBuf()
					return PartSnapInstallResp{}, pebblepool.ErrUnsortedKeys
				}
				var addErr error
				if buf.importer != nil {
					addErr = buf.importer.Add(lk, lv)
				} else if buf.memImporter != nil {
					addErr = buf.memImporter.Add(lk, lv)
				} else {
					addErr = engine.ErrEngineClosed
				}
				if addErr != nil {
					mutatingBuf = false
					detachAndAbortBuf()
					return PartSnapInstallResp{}, mapQueueGroupErr(addErr)
				}
				buf.pebbleDigest.Add(lk, lv)
				buf.pebbleLastKey = bytes.Clone(lk)
				buf.pebbleBytes += uint64(len(lk) + len(lv))
				buf.pebbleCount++

			case qSnapSecColdLogSeg:
				if !buf.hasManifest {
					mutatingBuf = false
					detachAndAbortBuf()
					return PartSnapInstallResp{}, fmt.Errorf("%w: coldlog chunk before manifest", ErrInvalidMessage)
				}
				segID := binary.BigEndian.Uint64(ent.Key[1:9])
				off := binary.BigEndian.Uint64(ent.Key[9:17])
				segMeta, ok := buf.manifestSegByID[segID]
				if !ok {
					mutatingBuf = false
					detachAndAbortBuf()
					return PartSnapInstallResp{}, fmt.Errorf("%w: unexpected coldlog segment %d", ErrInvalidMessage, segID)
				}
				rawChunk, cerr := verifyChunkValueCRC(ent.Key, ent.Value)
				if cerr != nil {
					mutatingBuf = false
					return PartSnapInstallResp{}, cerr
				}
				if _, alreadyDone := buf.completedSegs[segID]; alreadyDone {
					continue
				}
				if buf.activeSegWriter != nil && buf.activeSegID != segID {
					mutatingBuf = false
					detachAndAbortBuf()
					return PartSnapInstallResp{}, fmt.Errorf("%w: interleaved coldlog segment %d while %d open", ErrInvalidMessage, segID, buf.activeSegID)
				}
				if buf.activeSegWriter == nil {
					w, werr := buf.coldInstallStore.NewImportSegmentWriter(segID)
					if werr != nil {
						mutatingBuf = false
						detachAndAbortBuf()
						return PartSnapInstallResp{}, mapQueueGroupErr(werr)
					}
					buf.activeSegID = segID
					buf.activeSegWriter = w
				}
				if werr := buf.activeSegWriter.WriteChunk(int64(off), rawChunk); werr != nil {
					mutatingBuf = false
					detachAndAbortBuf()
					return PartSnapInstallResp{}, mapQueueGroupErr(werr)
				}
				if uint64(buf.activeSegWriter.Offset()) >= segMeta.FileSize {
					w := buf.activeSegWriter
					buf.activeSegWriter = nil
					buf.activeSegID = 0
					info, ferr := w.Finalize()
					if ferr != nil {
						mutatingBuf = false
						detachAndAbortBuf()
						return PartSnapInstallResp{}, mapQueueGroupErr(ferr)
					}
					if info.FileSize != segMeta.FileSize || info.FullFileCRC32C != segMeta.FullFileCRC32C {
						mutatingBuf = false
						detachAndAbortBuf()
						return PartSnapInstallResp{}, fmt.Errorf("%w: segment %d size/crc mismatch after finalize", coldlog.ErrCorruptSegment, segID)
					}
					buf.completedSegs[segID] = info
				}
			}
		}

		buf.RecordLastChunk(req, lastChunkMeta)
		mutatingBuf = false
	}

	if !req.Final {
		if updateExistingGen && existing != nil {
			existing.Mu.Lock()
			if !existing.Reclaimed && effGen > existing.StagingTargetGen {
				existing.StagingTargetGen = effGen
			}
			existing.Mu.Unlock()
		}
		return PartSnapInstallResp{DurableSeq: 0, SnapInstalled: false}, nil
	}

	// Verify completeness of manifest, checkpoint, Pebble export, and every coldlog segment.
	if !buf.hasManifest {
		detachAndAbortBuf()
		return PartSnapInstallResp{}, fmt.Errorf("%w: final snapshot chunk without manifest", ErrInvalidMessage)
	}
	if buf.ckptReceived != buf.manifest.CheckpointLen {
		detachAndAbortBuf()
		return PartSnapInstallResp{}, fmt.Errorf("%w: incomplete checkpoint (%d != %d)", ErrCatchupAborted, buf.ckptReceived, buf.manifest.CheckpointLen)
	}
	if crc32.Checksum(buf.ckptBuf, kvSnapCRC32Table) != buf.manifest.CheckpointCRC32C {
		detachAndAbortBuf()
		return PartSnapInstallResp{}, fmt.Errorf("%w: checkpoint crc mismatch", queueengine.ErrCorruptCheckpoint)
	}
	if buf.pebbleBytes != buf.manifest.PebbleExportLen || buf.pebbleCount != buf.manifest.PebbleEntryCount {
		detachAndAbortBuf()
		return PartSnapInstallResp{}, fmt.Errorf("%w: incomplete pebble export", ErrCatchupAborted)
	}
	if buf.activeSegWriter != nil || len(buf.completedSegs) != len(buf.manifest.Segments) {
		detachAndAbortBuf()
		return PartSnapInstallResp{}, fmt.Errorf("%w: incomplete coldlog segments (%d/%d)", ErrCatchupAborted, len(buf.completedSegs), len(buf.manifest.Segments))
	}

	coldLogDigest := computeColdLogManifestDigest(buf.manifest.Segments)
	pebDigest := buf.pebbleDigest.Finalize()
	snapDigest := partgroup.SnapFNVWriteUint64(partgroup.SnapFNVWriteUint64(partgroup.SnapFNVWriteUint32(partgroup.SnapFNVOffset64, buf.manifest.CheckpointCRC32C), pebDigest), coldLogDigest)
	if snapDigest == 0 {
		snapDigest = 1
	}

	resetGenBefore := g.rt.ResetGen()
	if err := g.FlushPendingReplicatedContext(ctx); err != nil {
		return PartSnapInstallResp{}, err
	}

	var (
		stats           pebblepool.ImportStats
		reopened        *queueGroupPartition
		finishAttempted bool
	)
	err = g.rt.WithEngine(func(shard.Engine) error {
		g.meta.SnapImportMu.Lock()
		defer g.meta.SnapImportMu.Unlock()

		g.rt.PauseAndDrainApply()
		defer g.rt.ResumeApply()

		if g.rt.Closed() {
			return engine.ErrEngineClosed
		}
		if g.rt.ResetGen() != resetGenBefore {
			return ErrNeedCatchup
		}
		if commitWAL && g.rt.Fenced() {
			return engine.ErrFenced
		}
		if !commitWAL && (g.rt.Wiping() || g.rt.Installing()) {
			return ErrNeedCatchup
		}
		if verifyFollower != nil {
			if verr := verifyFollower(); verr != nil {
				return verr
			}
		}

		// Coordinate with concurrent ensurePartition (e.g., SyncPartitionsFromTable)
		// via g.mu (openingParts + removingPartDirs). Because applyUpTo is already
		// paused/drained and ensurePartition never waits on snapImportMu or
		// PauseAndDrainApply, failing closed with ErrNeedCatchup when openingParts > 0
		// and holding removingPartDirs[partID] across the swap + reopen/rollback is
		// deadlock-free.
		g.meta.Mu.Lock()
		if g.openingParts[req.PartitionID] > 0 || g.removingPartDirs[req.PartitionID] != nil {
			g.meta.Mu.Unlock()
			return ErrNeedCatchup
		}
		swapDirDoneCh := make(chan struct{})
		if g.removingPartDirs == nil {
			g.removingPartDirs = make(map[partition.PartitionID]chan struct{})
		}
		g.removingPartDirs[req.PartitionID] = swapDirDoneCh
		g.meta.Mu.Unlock()
		defer func() {
			g.meta.Mu.Lock()
			if g.removingPartDirs[req.PartitionID] == swapDirDoneCh {
				delete(g.removingPartDirs, req.PartitionID)
			}
			g.meta.Mu.Unlock()
			close(swapDirDoneCh)
		}()

		if _, _, eligErr := g.validateSnapInstallEligibility(req); eligErr != nil {
			return eligErr
		}
		if g.hasPendingApplyForPartition(req.PartitionID) {
			return ErrNeedCatchup
		}
		if err := ctx.Err(); err != nil {
			return contextCauseOrErr(ctx)
		}
		if !g.partMig.IsInstallAttached(key, buf) {
			return ErrNeedCatchup
		}

		finishAttempted = true
		mutatingBuf = true

		// 1. Commit coldlog install inside isolated stageFS, close it, and
		// write queuev2 checkpoint + sidecar into stageFS.
		if err := buf.coldInstallStore.CommitInstall(); err != nil {
			return err
		}
		if err := buf.coldInstallStore.Close(); err != nil {
			return err
		}
		buf.coldInstallStore = nil

		if err := writeQueueCheckpointAtomic(buf.stageFS, queueengine.DefaultCheckpointFile, buf.ckptBuf); err != nil {
			return err
		}
		if err := writeQGroupCkptMeta(buf.stageFS, 0, req.SnapSeq, coldLogDigest); err != nil {
			return err
		}

		// 2. Checkpoint any uncheckpointed tail on oldPart before detaching/closing
		// it so that if the replacement swap or importer.Finish fails, rollback
		// preserves all applied tail records instead of truncating back to an older
		// checkpoint. Snapshot oldPart metadata after checkpointing so any swap or
		// importer.Finish error rolls back and remounts oldPart cleanly instead of
		// vanishing it. If oldPart.coldLog is pinned by an active
		// PinSnapshotWithHandle, keep it open and defer closing + removing oldDir
		// until the pin releases.
		finishCtx := context.WithoutCancel(ctx)
		if curOld := g.partition(req.PartitionID); curOld != nil && curOld.qv2 != nil {
			if curOld.qv2.AppliedSeq() > curOld.qv2.CheckpointSeq() || curOld.qv2.WALReclaimFloor() != 0 {
				var (
					ckptInfo queueengine.CheckpointInfo
					ckptErr  error
				)
				func() {
					curOld.gcMu.Lock()
					defer curOld.gcMu.Unlock()
					if curOld.Retired.Load() || curOld.qv2 == nil {
						return
					}
					ckptInfo, ckptErr = curOld.qv2.Checkpoint(finishCtx)
				}()
				if ckptErr != nil {
					return ckptErr
				}
				if _, ferr := g.flushDBContext(finishCtx); ferr != nil {
					return ferr
				}
				curOld.Mu.Lock()
				if ckptInfo.CheckpointSeq > curOld.ckptPartSeq {
					curOld.ckptPartSeq = ckptInfo.CheckpointSeq
				}
				if curOld.lastAppliedGroupLSN > curOld.ckptGroupLSN {
					curOld.ckptGroupLSN = curOld.lastAppliedGroupLSN
				}
				ckptLSN := curOld.ckptGroupLSN
				ckptSeq := curOld.ckptPartSeq
				clDigest := curOld.ColdLogDigest
				curOld.Mu.Unlock()
				if _, werr := curOld.writeCkptMeta(ckptLSN, ckptSeq, clDigest, false, false); werr != nil {
					return werr
				}
			}
		}

		var (
			oldPart          *queueGroupPartition
			savedOld         qPartRollbackState
			oldColdLog       *coldlog.Store
			oldColdFS        *coldReadCountingFS
			oldColdLogPinned bool
		)
		g.meta.Mu.Lock()
		oldPart = g.meta.Partitions[req.PartitionID]
		if oldPart != nil {
			oldPart.Mu.RLock()
			savedOld = qPartRollbackState{
				localEpoch:                oldPart.LocalEpoch,
				epochControlLSN:           oldPart.EpochControlLSN,
				active:                    oldPart.Active,
				cpActivatedEpoch:          oldPart.CPActivatedEpoch,
				frozen:                    oldPart.Frozen,
				freezeFencing:             oldPart.FreezeFencing,
				frozenEpoch:               oldPart.FrozenEpoch,
				frozenAtSeq:               oldPart.FrozenAtSeq,
				snapInstalled:             oldPart.SnapInstalled,
				snapEpoch:                 oldPart.SnapEpoch,
				snapSeq:                   oldPart.SnapSeq,
				stagingTargetGen:          oldPart.StagingTargetGen,
				snapDigest:                oldPart.SnapDigest,
				coldLogDigest:             oldPart.ColdLogDigest,
				recovering:                oldPart.recovering,
				lastStagedPartSeq:         oldPart.lastStagedPartSeq,
				committedSeq:              oldPart.CommittedSeq,
				appliedPartSeq:            oldPart.appliedPartSeq,
				ckptGroupLSN:              oldPart.ckptGroupLSN,
				ckptPartSeq:               oldPart.ckptPartSeq,
				lastAppliedGroupLSN:       oldPart.lastAppliedGroupLSN,
				minUncheckpointedGroupLSN: oldPart.minUncheckpointedGroupLSN,
			}
			oldPart.Mu.RUnlock()
			oldColdLog = oldPart.coldLog
			oldColdFS = oldPart.coldFS
			delete(g.meta.Partitions, req.PartitionID)
			g.refreshPriorityPartsLocked()
		}
		g.meta.Mu.Unlock()
		if oldPart != nil {
			if oldPart.qv2 != nil && oldPart.qv2.AppliedSeq() > savedOld.appliedPartSeq {
				savedOld.appliedPartSeq = oldPart.qv2.AppliedSeq()
			}
			g.snap.mu.Lock()
			oldColdLogPinned = oldColdLog != nil && g.coldLogPinnedLocked(oldColdLog)
			g.snap.mu.Unlock()
			oldPart.closeHandlesWithColdLog(!oldColdLogPinned)
		}

		swapCommitted := false
		var rollbackSwap func() error
		defer func() {
			if swapCommitted {
				return
			}
			var rbErr error
			if rollbackSwap != nil {
				rbErr = rollbackSwap()
			}
			if oldPart == nil {
				return
			}
			if rbErr != nil {
				if oldColdLogPinned && oldColdLog != nil {
					g.deferOrCloseColdLog(oldColdLog, req.PartitionID, "")
				}
				g.observeColdErr(fmt.Errorf("%w: rollback swap for partition %d failed: %w", coldlog.ErrColdHalted, req.PartitionID, rbErr))
				return
			}
			var (
				reuseCL *coldlog.Store
				reuseFS *coldReadCountingFS
			)
			if oldColdLogPinned && oldColdLog != nil {
				reuseCL = oldColdLog
				reuseFS = oldColdFS
			}
			if _, rerr := g.reopenPartitionAfterRollback(finishCtx, req.PartitionID, savedOld, reuseCL, reuseFS); rerr != nil {
				if reuseCL != nil {
					g.deferOrCloseColdLog(reuseCL, req.PartitionID, "")
				}
				g.observeColdErr(fmt.Errorf("%w: rollback reopen partition %d failed: %w", coldlog.ErrColdHalted, req.PartitionID, rerr))
			}
		}()

		var commitSwap func()
		commitSwap, rollbackSwap, err = g.swapStagedPartColdLogFS(
			req.PartitionID,
			req.SnapID,
			buf.stageFS,
			buf.stageDir,
			oldPart != nil,
			oldColdLog,
			oldColdFS,
			oldColdLogPinned,
		)
		if err != nil {
			return err
		}
		buf.stageDir = ""

		// 3. Finish Pebble KV import into StateStaging.
		meta := pebblepool.PartitionMeta{
			Version:             pebblepool.PartitionMetaVersion,
			State:               pebblepool.StateStaging,
			AppliedGroupLSN:     0,
			AppliedPartitionSeq: uint64(req.SnapSeq),
			OwnershipEpoch:      uint64(req.ExpectedEpoch),
			ReclaimedBelowEpoch: uint64(g.meta.ReclaimedBelowFor(req.PartitionID)),
			StagingTargetGen:    effGen,
			SnapDigest:          snapDigest,
		}
		var impErr error
		if hook := g.beforePartImportFinishHook.Load(); hook != nil && *hook != nil {
			impErr = (*hook)()
		}
		if impErr == nil {
			if buf.importer != nil {
				stats, impErr = buf.importer.Finish(finishCtx, meta, pebblepool.ImportOptions{})
			} else if buf.memImporter != nil {
				stats, impErr = buf.memImporter.Finish(finishCtx, meta, pebblepool.ImportOptions{})
				if impErr == nil && g.memDB != nil && g.metaFS != nil {
					if ferr := g.memDB.FlushContext(finishCtx); ferr != nil {
						impErr = ferr
					} else if perr := g.persistMemGroupSnap(finishCtx, g.AppliedGroupLSN.Load()); perr != nil {
						impErr = perr
					}
				}
			} else {
				return engine.ErrEngineClosed
			}
		}
		if impErr != nil {
			return impErr
		}
		swapCommitted = true
		if commitSwap != nil {
			commitSwap()
		}

		var openErr error
		reopened, openErr = g.reopenPartitionAfterImport(finishCtx, req.PartitionID, req.ExpectedEpoch, req.SnapSeq, effGen, snapDigest, coldLogDigest, false)
		if openErr != nil {
			g.observeColdErr(fmt.Errorf("%w: reopen imported partition %d failed: %w", coldlog.ErrColdHalted, req.PartitionID, openErr))
		}
		return openErr
	})
	if err != nil {
		if finishAttempted {
			mutatingBuf = false
			detachAndAbortBuf()
		}
		return PartSnapInstallResp{}, mapQueueGroupErr(err)
	}
	if reopened != nil && effGen > 0 {
		reopened.Mu.Lock()
		if effGen > reopened.StagingTargetGen {
			reopened.StagingTargetGen = effGen
		}
		reopened.Mu.Unlock()
	}

	g.partMig.CompleteInstall(key, buf, partSnapCompletedMeta{
		Epoch:           req.ExpectedEpoch,
		SnapSeq:         req.SnapSeq,
		TargetGen:       effGen,
		Incarnation:     stats.Incarnation,
		Digest:          snapDigest,
		ColdLogDigest:   coldLogDigest,
		LastChunk:       lastChunkMeta,
		FinalChunkIndex: req.ChunkIndex,
		LastAccess:      g.clock.MonoNow(),
	})
	mutatingBuf = false

	if !commitWAL {
		return PartSnapInstallResp{DurableSeq: 0, SnapInstalled: false}, nil
	}

	if _, _, err := g.stageAndCommitControlOp(ctx, req.PartitionID, req.ExpectedEpoch, req.SnapSeq, partControlOp{
		Op:            partOpSnapInstall,
		SnapSeq:       req.SnapSeq,
		SnapEpoch:     req.ExpectedEpoch,
		Incarnation:   stats.Incarnation,
		TargetGen:     effGen,
		SnapDigest:    snapDigest,
		ColdLogDigest: coldLogDigest,
	}); err != nil {
		return PartSnapInstallResp{}, err
	}

	return PartSnapInstallResp{
		DurableSeq:    req.SnapSeq,
		SnapInstalled: true,
	}, nil
}

type memReadOnlyFileStore struct {
	files map[string][]byte
}

func (m *memReadOnlyFileStore) Open(name string) (sys.File, error) {
	data, ok := m.files[name]
	if !ok {
		return nil, os.ErrNotExist
	}
	return &memReadOnlyFile{data: data}, nil
}

func (m *memReadOnlyFileStore) Remove(string) error {
	return errors.New("cluster: read-only backup fs")
}

func (m *memReadOnlyFileStore) Rename(string, string) error {
	return errors.New("cluster: read-only backup fs")
}

func (m *memReadOnlyFileStore) List() ([]string, error) {
	names := make([]string, 0, len(m.files))
	for n := range m.files {
		names = append(names, n)
	}
	return names, nil
}

func (m *memReadOnlyFileStore) SyncDir() error { return nil }

type memReadOnlyFile struct {
	data []byte
}

func (f *memReadOnlyFile) Pread(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("cluster: negative pread offset")
	}
	if off >= int64(len(f.data)) {
		return 0, io.EOF
	}
	n := copy(p, f.data[off:])
	if off+int64(n) >= int64(len(f.data)) && n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (f *memReadOnlyFile) Pwrite([]byte, int64) (int, error) {
	return 0, errors.New("cluster: read-only backup file")
}

func (f *memReadOnlyFile) Fdatasync() error     { return nil }
func (f *memReadOnlyFile) Truncate(int64) error { return errors.New("cluster: read-only backup file") }
func (f *memReadOnlyFile) Size() (int64, error) { return int64(len(f.data)), nil }
func (f *memReadOnlyFile) Close() error         { return nil }

func backupPartFSFiles(fs sys.FileStore) (map[string][]byte, error) {
	names, err := fs.List()
	if err != nil {
		return nil, err
	}
	backup := make(map[string][]byte, len(names))
	for _, n := range names {
		if strings.HasSuffix(n, ".tmp") || n == coldlog.LockFileName {
			continue
		}
		f, oerr := fs.Open(n)
		if oerr != nil {
			return nil, oerr
		}
		sz, serr := f.Size()
		if serr != nil {
			_ = f.Close()
			return nil, serr
		}
		buf := make([]byte, sz)
		for off := int64(0); off < sz; {
			rn, rerr := f.Pread(buf[off:], off)
			off += int64(rn)
			if rerr != nil {
				if errors.Is(rerr, io.EOF) {
					break
				}
				_ = f.Close()
				return nil, rerr
			}
			if rn == 0 {
				_ = f.Close()
				return nil, io.ErrUnexpectedEOF
			}
		}
		_ = f.Close()
		backup[n] = buf
	}
	return backup, nil
}

func restorePartFSFiles(fs sys.FileStore, backup map[string][]byte) error {
	curNames, err := fs.List()
	if err != nil {
		return err
	}
	for _, n := range curNames {
		if n == coldlog.LockFileName {
			continue
		}
		if rerr := fs.Remove(n); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			return rerr
		}
	}
	for n, data := range backup {
		dst, err := fs.Open(n)
		if err != nil {
			return err
		}
		if err := dst.Truncate(0); err != nil {
			_ = dst.Close()
			return err
		}
		if len(data) > 0 {
			if _, err := dst.Pwrite(data, 0); err != nil {
				_ = dst.Close()
				return err
			}
		}
		if err := dst.Fdatasync(); err != nil {
			_ = dst.Close()
			return err
		}
		if err := dst.Close(); err != nil {
			return err
		}
	}
	return fs.SyncDir()
}

func (g *QueueGroup) swapStagedPartColdLogFS(
	partID partition.PartitionID,
	snapID uint64,
	stageFS sys.FileStore,
	stageDir string,
	hadPrevPart bool,
	oldColdLog *coldlog.Store,
	oldColdFS *coldReadCountingFS,
	oldColdLogPinned bool,
) (commitSwap func(), rollbackSwap func() error, err error) {
	if stageDir != "" && g.cfg.ColdLogDir != "" && g.cfg.ColdLogFSFactory == nil {
		liveDir := g.partColdLogDir(partID)
		oldDir := filepath.Join(g.cfg.ColdLogDir, fmt.Sprintf("part-%d.old-%d", partID, snapID))
		_ = os.RemoveAll(oldDir)
		hadOld := false
		var origBase sys.FileStore
		if _, serr := os.Stat(liveDir); serr == nil {
			if oldColdLogPinned && oldColdFS != nil {
				oldColdFS.mu.Lock()
				if rerr := os.Rename(liveDir, oldDir); rerr != nil {
					oldColdFS.mu.Unlock()
					return nil, nil, rerr
				}
				oldFS, ferr := sys.NewOSFileStore(oldDir)
				if ferr != nil {
					restErr := os.Rename(oldDir, liveDir)
					oldColdFS.mu.Unlock()
					if restErr != nil {
						return nil, func() error { return restErr }, ferr
					}
					return nil, nil, ferr
				}
				origBase = oldColdFS.base
				oldColdFS.base = oldFS
				oldColdFS.mu.Unlock()
			} else {
				if rerr := os.Rename(liveDir, oldDir); rerr != nil {
					return nil, nil, rerr
				}
			}
			hadOld = true
		}
		restoreOldDir := func(removeLive bool) error {
			if removeLive {
				_ = os.RemoveAll(liveDir)
			}
			var rerr error
			if hadOld {
				if oldColdLogPinned && oldColdFS != nil && origBase != nil {
					oldColdFS.mu.Lock()
					rerr = os.Rename(oldDir, liveDir)
					if rerr == nil {
						oldColdFS.base = origBase
					}
					oldColdFS.mu.Unlock()
				} else {
					rerr = os.Rename(oldDir, liveDir)
				}
			}
			if fd, oerr := os.Open(g.cfg.ColdLogDir); oerr == nil {
				serr := fd.Sync()
				cerr := fd.Close()
				if rerr == nil {
					if serr != nil {
						rerr = serr
					} else if cerr != nil {
						rerr = cerr
					}
				}
			} else if rerr == nil {
				rerr = oerr
			}
			return rerr
		}
		failWithRestoreOldDir := func(removeLive bool, swapErr error) (func(), func() error, error) {
			if restErr := restoreOldDir(removeLive); restErr != nil {
				return nil, func() error { return restErr }, swapErr
			}
			return nil, nil, swapErr
		}
		if rerr := os.Rename(stageDir, liveDir); rerr != nil {
			return failWithRestoreOldDir(false, rerr)
		}
		dirFD, derr := os.Open(g.cfg.ColdLogDir)
		if derr != nil {
			return failWithRestoreOldDir(true, derr)
		}
		syncErr := dirFD.Sync()
		closeErr := dirFD.Close()
		if syncErr != nil {
			return failWithRestoreOldDir(true, syncErr)
		}
		if closeErr != nil {
			return failWithRestoreOldDir(true, closeErr)
		}
		g.noteKnownColdLogPart(partID)
		commit := func() {
			if oldColdLogPinned && oldColdLog != nil {
				dirToRemove := ""
				if hadOld {
					dirToRemove = oldDir
				}
				g.deferOrCloseColdLog(oldColdLog, partID, dirToRemove)
				return
			}
			if hadOld {
				_ = os.RemoveAll(oldDir)
			}
		}
		rollback := func() error {
			return restoreOldDir(true)
		}
		return commit, rollback, nil
	}
	liveFS, err := g.openPartColdLogFS(partID)
	if err != nil {
		return nil, nil, err
	}
	var (
		backupFiles map[string][]byte
		origBase    sys.FileStore
	)
	if hadPrevPart {
		backupFiles, err = backupPartFSFiles(liveFS)
		if err != nil {
			return nil, nil, err
		}
		if oldColdLogPinned && oldColdFS != nil {
			oldColdFS.mu.Lock()
			origBase = oldColdFS.base
			oldColdFS.base = &memReadOnlyFileStore{files: backupFiles}
			oldColdFS.mu.Unlock()
		}
	}
	restoreLiveFS := func() error {
		if !hadPrevPart {
			_ = g.removePartColdLogDir(partID)
			return nil
		}
		rerr := restorePartFSFiles(liveFS, backupFiles)
		if rerr == nil && oldColdLogPinned && oldColdFS != nil && origBase != nil {
			oldColdFS.mu.Lock()
			oldColdFS.base = origBase
			oldColdFS.mu.Unlock()
		}
		return rerr
	}
	failWithRestoreLiveFS := func(swapErr error) (func(), func() error, error) {
		if rerr := restoreLiveFS(); rerr != nil {
			return nil, func() error { return rerr }, swapErr
		}
		return nil, nil, swapErr
	}
	if oldNames, lerr := liveFS.List(); lerr == nil {
		for _, n := range oldNames {
			if n == coldlog.LockFileName {
				continue
			}
			_ = liveFS.Remove(n)
		}
	}
	names, err := stageFS.List()
	if err != nil {
		return failWithRestoreLiveFS(err)
	}
	const copyBufSize = 64 << 10
	copyBuf := make([]byte, copyBufSize)
	for _, n := range names {
		if strings.HasSuffix(n, ".tmp") || n == coldlog.LockFileName {
			continue
		}
		src, oerr := stageFS.Open(n)
		if oerr != nil {
			return failWithRestoreLiveFS(oerr)
		}
		sz, serr := src.Size()
		if serr != nil {
			_ = src.Close()
			return failWithRestoreLiveFS(serr)
		}
		dst, derr := liveFS.Open(n)
		if derr != nil {
			_ = src.Close()
			return failWithRestoreLiveFS(derr)
		}
		if terr := dst.Truncate(0); terr != nil {
			_ = src.Close()
			_ = dst.Close()
			return failWithRestoreLiveFS(terr)
		}
		for off := int64(0); off < sz; {
			want := min(int64(len(copyBuf)), sz-off)
			rn, rerr := src.Pread(copyBuf[:want], off)
			if rerr != nil && !errors.Is(rerr, io.EOF) {
				_ = src.Close()
				_ = dst.Close()
				return failWithRestoreLiveFS(rerr)
			}
			if rn == 0 {
				break
			}
			if _, werr := dst.Pwrite(copyBuf[:rn], off); werr != nil {
				_ = src.Close()
				_ = dst.Close()
				return failWithRestoreLiveFS(werr)
			}
			off += int64(rn)
		}
		_ = src.Close()
		if ferr := dst.Fdatasync(); ferr != nil {
			_ = dst.Close()
			return failWithRestoreLiveFS(ferr)
		}
		if cerr := dst.Close(); cerr != nil {
			return failWithRestoreLiveFS(cerr)
		}
	}
	if serr := liveFS.SyncDir(); serr != nil {
		return failWithRestoreLiveFS(serr)
	}
	var commit func()
	if oldColdLogPinned && oldColdLog != nil {
		commit = func() {
			g.deferOrCloseColdLog(oldColdLog, partID, "")
		}
	}
	rollback := func() error {
		return restoreLiveFS()
	}
	return commit, rollback, nil
}

func writeQueueCheckpointAtomic(fs sys.FileStore, name string, data []byte) error {
	if fs == nil {
		return nil
	}
	if len(data) == 0 {
		if err := fs.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return fs.SyncDir()
	}
	total := 4 + len(data)
	padded := ((total + coldlog.PageSize - 1) / coldlog.PageSize) * coldlog.PageSize
	framed := make([]byte, padded)
	binary.BigEndian.PutUint32(framed[0:4], uint32(len(data)))
	copy(framed[4:total], data)

	tmp := name + ".tmp"
	f, err := fs.Open(tmp)
	if err != nil {
		return err
	}
	if err := f.Truncate(0); err != nil {
		_ = f.Close()
		_ = fs.Remove(tmp)
		return err
	}
	if _, err := f.Pwrite(framed, 0); err != nil {
		_ = f.Close()
		_ = fs.Remove(tmp)
		return err
	}
	if err := f.Fdatasync(); err != nil {
		_ = f.Close()
		_ = fs.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = fs.Remove(tmp)
		return err
	}
	if err := fs.Rename(tmp, name); err != nil {
		_ = fs.Remove(tmp)
		return err
	}
	return fs.SyncDir()
}

// -----------------------------------------------------------------------------
// Group-Level Catchup Snapshot (FileSnapshotStore for RF3 Follower Catchup)
// -----------------------------------------------------------------------------

type qGroupSnapColdFile struct {
	SegID    uint64
	FileSize uint64
	Checksum uint32
	FileName string
}

type qGroupSnapPartRecord struct {
	PartID        partition.PartitionID
	Meta          pebblepool.PartitionMeta
	Active        bool
	SnapInstalled bool
	SnapEpoch     partition.OwnershipEpoch
	SnapSeq       partition.PartitionSeq
	KVFileName    string
	CkptFileName  string
	ColdFiles     []qGroupSnapColdFile
}

type qGroupSnapManifest struct {
	SnapLSN    uint64
	Parts      []qGroupSnapPartRecord
	Tombstones []kvGroupSnapTombstone
}

func encodeQGroupManifest(m qGroupSnapManifest) []byte {
	w := newBinWriter(32 + len(m.Parts)*160 + len(m.Tombstones)*16)
	w.Buf = append(w.Buf, qGroupSnapMagic...)
	w.PutUint8(qGroupSnapVersion)
	w.PutUint64(m.SnapLSN)
	w.PutUint32(uint32(len(m.Parts)))
	for _, p := range m.Parts {
		w.PutUint64(uint64(p.PartID))
		w.PutUint8(uint8(p.Meta.State))
		w.PutUint64(p.Meta.Incarnation)
		w.PutUint64(p.Meta.AppliedGroupLSN)
		w.PutUint64(p.Meta.AppliedPartitionSeq)
		w.PutUint64(p.Meta.OwnershipEpoch)
		w.PutUint64(p.Meta.FrozenAtSeq)
		w.PutUint64(p.Meta.FrozenEpoch)
		w.PutUint64(p.Meta.ReclaimedBelowEpoch)
		w.PutUint64(p.Meta.StagingTargetGen)
		w.PutUint64(p.Meta.SnapDigest)
		var flags uint8
		if p.Active {
			flags |= partgroup.GroupSnapFlagActive
		}
		if p.SnapInstalled {
			flags |= partgroup.GroupSnapFlagSnapInstalled
		}
		w.PutUint8(flags)
		w.PutUint64(uint64(p.SnapEpoch))
		w.PutUint64(uint64(p.SnapSeq))
		w.PutString(p.KVFileName)
		w.PutString(p.CkptFileName)
		w.PutUint32(uint32(len(p.ColdFiles)))
		for _, cf := range p.ColdFiles {
			w.PutUint64(cf.SegID)
			w.PutUint64(cf.FileSize)
			w.PutUint32(cf.Checksum)
			w.PutString(cf.FileName)
		}
	}
	w.PutUint32(uint32(len(m.Tombstones)))
	for _, ts := range m.Tombstones {
		w.PutUint64(uint64(ts.PartID))
		w.PutUint64(uint64(ts.ReclaimedBelowEpoch))
	}
	return w.Buf
}

func decodeQGroupManifest(raw []byte) (qGroupSnapManifest, error) {
	var m qGroupSnapManifest
	if len(raw) < 4+1+8+4 {
		return m, fmt.Errorf("%w: truncated queuegroup snapshot manifest", ErrInvalidMessage)
	}
	if string(raw[0:4]) != qGroupSnapMagic {
		return m, fmt.Errorf("%w: invalid queuegroup snapshot manifest magic", ErrInvalidMessage)
	}
	r := newBinReader(raw[4:])
	ver, err := r.GetUint8()
	if err != nil {
		return m, err
	}
	if ver != qGroupSnapVersion {
		return m, fmt.Errorf("%w: unsupported queuegroup snapshot version %d", ErrIncompatibleFormat, ver)
	}
	if m.SnapLSN, err = r.GetUint64(); err != nil {
		return m, err
	}
	n, err := r.GetUint32()
	if err != nil {
		return m, err
	}
	if uint64(n) > uint64(r.Remaining()/64+1) || n > math.MaxInt32 {
		return m, fmt.Errorf("%w: implausible queuegroup snapshot partition count %d", ErrInvalidMessage, n)
	}
	if n > 0 {
		m.Parts = make([]qGroupSnapPartRecord, n)
	}
	for i := range n {
		var rec qGroupSnapPartRecord
		pid, err := r.GetUint64()
		if err != nil {
			return m, err
		}
		rec.PartID = partition.PartitionID(pid)
		if !rec.PartID.Valid() {
			return m, fmt.Errorf("%w: invalid partition ID in snapshot manifest", ErrInvalidMessage)
		}
		st, err := r.GetUint8()
		if err != nil {
			return m, err
		}
		rec.Meta.Version = pebblepool.PartitionMetaVersion
		rec.Meta.State = pebblepool.PartitionState(st)
		if !rec.Meta.State.Valid() || rec.Meta.State == pebblepool.StateDeleted {
			return m, fmt.Errorf("%w: invalid partition state %d in snapshot manifest", ErrInvalidMessage, st)
		}
		if rec.Meta.Incarnation, err = r.GetUint64(); err != nil {
			return m, err
		}
		if rec.Meta.AppliedGroupLSN, err = r.GetUint64(); err != nil {
			return m, err
		}
		if rec.Meta.AppliedPartitionSeq, err = r.GetUint64(); err != nil {
			return m, err
		}
		if rec.Meta.OwnershipEpoch, err = r.GetUint64(); err != nil {
			return m, err
		}
		if rec.Meta.FrozenAtSeq, err = r.GetUint64(); err != nil {
			return m, err
		}
		if rec.Meta.FrozenEpoch, err = r.GetUint64(); err != nil {
			return m, err
		}
		if rec.Meta.ReclaimedBelowEpoch, err = r.GetUint64(); err != nil {
			return m, err
		}
		if rec.Meta.StagingTargetGen, err = r.GetUint64(); err != nil {
			return m, err
		}
		if rec.Meta.SnapDigest, err = r.GetUint64(); err != nil {
			return m, err
		}
		flags, err := r.GetUint8()
		if err != nil {
			return m, err
		}
		rec.Active = (flags & partgroup.GroupSnapFlagActive) != 0
		rec.SnapInstalled = (flags & partgroup.GroupSnapFlagSnapInstalled) != 0
		se, err := r.GetUint64()
		if err != nil {
			return m, err
		}
		rec.SnapEpoch = partition.OwnershipEpoch(se)
		ss, err := r.GetUint64()
		if err != nil {
			return m, err
		}
		rec.SnapSeq = partition.PartitionSeq(ss)
		if rec.KVFileName, err = r.GetString(); err != nil {
			return m, err
		}
		if rec.CkptFileName, err = r.GetString(); err != nil {
			return m, err
		}
		if !pebblesnap.ValidFilename(rec.KVFileName) || !pebblesnap.ValidFilename(rec.CkptFileName) {
			return m, fmt.Errorf("%w: invalid snapshot filenames", ErrInvalidMessage)
		}
		ncf, err := r.GetUint32()
		if err != nil {
			return m, err
		}
		if ncf > 0 {
			rec.ColdFiles = make([]qGroupSnapColdFile, ncf)
		}
		for j := range ncf {
			var cf qGroupSnapColdFile
			if cf.SegID, err = r.GetUint64(); err != nil {
				return m, err
			}
			if cf.FileSize, err = r.GetUint64(); err != nil {
				return m, err
			}
			if cf.Checksum, err = r.GetUint32(); err != nil {
				return m, err
			}
			if cf.FileName, err = r.GetString(); err != nil {
				return m, err
			}
			if !pebblesnap.ValidFilename(cf.FileName) {
				return m, fmt.Errorf("%w: invalid coldlog filename %q", ErrInvalidMessage, cf.FileName)
			}
			rec.ColdFiles[j] = cf
		}
		m.Parts[i] = rec
	}
	nt, err := r.GetUint32()
	if err != nil {
		return m, err
	}
	if nt > 0 {
		m.Tombstones = make([]kvGroupSnapTombstone, nt)
	}
	for i := range nt {
		pid, err := r.GetUint64()
		if err != nil {
			return m, err
		}
		rb, err := r.GetUint64()
		if err != nil {
			return m, err
		}
		m.Tombstones[i] = kvGroupSnapTombstone{
			PartID:              partition.PartitionID(pid),
			ReclaimedBelowEpoch: partition.OwnershipEpoch(rb),
		}
	}
	if err := r.CheckDone(); err != nil {
		return m, err
	}
	return m, nil
}

type qGroupPinnedColdSeg struct {
	coldLog *coldlog.Store
	segID   uint64
}

type qGroupPinnedSnap struct {
	id       uint64
	files    map[string][]byte
	auxSegs  map[string]qGroupPinnedColdSeg
	coldPins []*coldlog.SnapshotPin
	coldLogs []*coldlog.Store
	released bool
}

func (p *qGroupPinnedSnap) release() {
	if p == nil || p.released {
		return
	}
	p.released = true
	for _, cp := range p.coldPins {
		cp.Release()
	}
	p.coldPins = nil
}

type qGroupAuxWriter struct {
	mu      sync.Mutex
	w       *coldlog.ImportSegmentWriter
	partID  partition.PartitionID
	segID   uint64
	wireCRC uint32
	written int64
}

type qGroupDeferredColdLogClose struct {
	cl         *coldlog.Store
	partID     partition.PartitionID
	removePart bool
	removeDir  string
}

type qGroupAuxFinalized struct {
	fileSize    uint64
	wireCRC     uint32
	fullFileCRC uint32
}

type qGroupSnapState struct {
	mu                    sync.Mutex
	nextPinID             uint64
	pinsByID              map[uint64]*qGroupPinnedSnap
	deferredReclaimCloses map[*coldlog.Store]qGroupDeferredColdLogClose
	installing            bool
	incoming              map[string][]byte
	finalized             map[string]bool
	auxFinalized          map[string]qGroupAuxFinalized
	auxStores             map[partition.PartitionID]*coldlog.Store
	auxWriters            map[string]*qGroupAuxWriter
}

func (g *QueueGroup) coldLogPinnedLocked(cl *coldlog.Store) bool {
	if cl == nil {
		return false
	}
	for _, pin := range g.snap.pinsByID {
		for _, pcl := range pin.coldLogs {
			if pcl == cl {
				return true
			}
		}
	}
	return false
}

// pinnedColdFiles returns the snapshot files for the pinned segments of one
// partition.  a pinned segment that is not in segs, or that has records and is
// not sealed, fails the snapshot.  without its file, the follower would install
// rows without their payload.
func pinnedColdFiles(partID partition.PartitionID, pinned []uint64, segs []coldlog.SegmentInfo) ([]qGroupSnapColdFile, error) {
	segByID := make(map[uint64]coldlog.SegmentInfo, len(segs))
	for _, si := range segs {
		segByID[si.SegmentID] = si
	}
	var files []qGroupSnapColdFile
	for _, sid := range pinned {
		si, ok := segByID[sid]
		if !ok {
			return nil, fmt.Errorf("%w: pinned segment %d of queue partition %d", coldlog.ErrSegmentNotFound, sid, partID)
		}
		if !si.Sealed {
			if si.RecordCount > 0 {
				return nil, fmt.Errorf("%w: pinned segment %d of queue partition %d is not sealed", ErrCatchupAborted, sid, partID)
			}
			// a failed first append leaves an open segment without records.
			continue
		}
		files = append(files, qGroupSnapColdFile{
			SegID:    sid,
			FileSize: si.FileSize,
			Checksum: si.FullFileCRC32C,
			FileName: fmt.Sprintf("part-%d-seg-%06d.dat", partID, sid),
		})
	}
	return files, nil
}

// populateColdFileWireCRCs converts each file's Checksum from coldlog's
// pre-footer FullFileCRC32C ([0, FileSize-FooterSize)) into the full-file
// Castagnoli CRC32C ([0, FileSize)) required by SnapshotFile.Checksum by
// folding in the sealed 4 KiB footer page.
func populateColdFileWireCRCs(cl *coldlog.Store, files []qGroupSnapColdFile) error {
	for i := range files {
		cf := &files[i]
		if cf.FileSize < coldlog.FooterSize {
			return fmt.Errorf("%w: sealed coldlog segment %d size %d < footer %d",
				coldlog.ErrCorruptSegment, cf.SegID, cf.FileSize, coldlog.FooterSize)
		}
		footerOff := int64(cf.FileSize - coldlog.FooterSize)
		footer, _, err := cl.ReadSegmentChunk(cf.SegID, footerOff, coldlog.FooterSize)
		if err != nil {
			return err
		}
		if len(footer) != coldlog.FooterSize {
			return fmt.Errorf("%w: short footer read for segment %d: got %d want %d",
				coldlog.ErrCorruptSegment, cf.SegID, len(footer), coldlog.FooterSize)
		}
		cf.Checksum = crc32.Update(cf.Checksum, kvSnapCRC32Table, footer)
	}
	return nil
}

func (g *QueueGroup) removePartColdLogDirIfUnused(partID partition.PartitionID) {
	g.meta.Mu.Lock()
	if g.meta.Partitions[partID] != nil ||
		g.openingParts[partID] > 0 ||
		g.removingPartDirs[partID] != nil ||
		(g.rt != nil && g.rt.Installing()) {
		g.meta.Mu.Unlock()
		return
	}
	doneCh := make(chan struct{})
	if g.removingPartDirs == nil {
		g.removingPartDirs = make(map[partition.PartitionID]chan struct{})
	}
	g.removingPartDirs[partID] = doneCh
	g.meta.Mu.Unlock()

	defer func() {
		g.meta.Mu.Lock()
		if g.removingPartDirs[partID] == doneCh {
			delete(g.removingPartDirs, partID)
		}
		g.meta.Mu.Unlock()
		close(doneCh)
	}()

	if hook := g.beforeDeferredColdLogRemoveHook.Load(); hook != nil && *hook != nil {
		(*hook)(partID)
	}
	_ = g.removePartColdLogDir(partID)
}

func (g *QueueGroup) removePartColdLogDirOwned(partID partition.PartitionID) {
	if g.rt != nil && g.rt.Installing() {
		return
	}
	if hook := g.beforeDeferredColdLogRemoveHook.Load(); hook != nil && *hook != nil {
		(*hook)(partID)
	}
	_ = g.removePartColdLogDir(partID)
}

func (g *QueueGroup) closeOrDeferReclaimedColdLog(partID partition.PartitionID, cl *coldlog.Store, ownsRemoveDir bool) {
	removeDir := func() {
		if ownsRemoveDir {
			g.removePartColdLogDirOwned(partID)
			return
		}
		g.removePartColdLogDirIfUnused(partID)
	}
	if cl == nil {
		removeDir()
		return
	}
	coldFS := g.unregisterColdFS(cl)

	g.snap.mu.Lock()
	pinned := g.coldLogPinnedLocked(cl)
	g.snap.mu.Unlock()
	if !pinned {
		_ = cl.Close()
		removeDir()
		return
	}

	// While cl is pinned by an active PinSnapshotWithHandle, detach its live
	// directory/FS from part-<id> so a higher-epoch bounce-back ensurePartition
	// never observes stale queue_v2_checkpoint.bin or segment files from the
	// reclaimed epoch, while active snapshot readers keep reading seamlessly.
	var (
		detachedDir string
		detached    bool
	)
	if coldFS != nil {
		var (
			canDetach bool
			doneCh    chan struct{}
		)
		if ownsRemoveDir {
			canDetach = g.rt == nil || !g.rt.Installing()
		} else {
			g.meta.Mu.Lock()
			canDetach = g.meta.Partitions[partID] == nil &&
				g.openingParts[partID] == 0 &&
				g.removingPartDirs[partID] == nil &&
				(g.rt == nil || !g.rt.Installing())
			if canDetach {
				doneCh = make(chan struct{})
				if g.removingPartDirs == nil {
					g.removingPartDirs = make(map[partition.PartitionID]chan struct{})
				}
				g.removingPartDirs[partID] = doneCh
			}
			g.meta.Mu.Unlock()
		}

		if canDetach {
			func() {
				if doneCh != nil {
					defer func() {
						g.meta.Mu.Lock()
						if g.removingPartDirs[partID] == doneCh {
							delete(g.removingPartDirs, partID)
						}
						g.meta.Mu.Unlock()
						close(doneCh)
					}()
				}

				if g.cfg.ColdLogDir != "" && g.cfg.ColdLogFSFactory == nil {
					liveDir := g.partColdLogDir(partID)
					seq := g.reclaimDirSeq.Add(1)
					reclaimDir := filepath.Join(g.cfg.ColdLogDir, fmt.Sprintf("part-%d.old-reclaim-%d", partID, seq))
					_ = os.RemoveAll(reclaimDir)
					if _, serr := os.Stat(liveDir); serr == nil {
						coldFS.mu.Lock()
						if rerr := os.Rename(liveDir, reclaimDir); rerr == nil {
							if oldFS, ferr := sys.NewOSFileStore(reclaimDir); ferr == nil {
								coldFS.base = oldFS
								detachedDir = reclaimDir
								detached = true
							} else {
								_ = os.Rename(reclaimDir, liveDir)
							}
						}
						coldFS.mu.Unlock()
						if detached {
							if fd, oerr := os.Open(g.cfg.ColdLogDir); oerr == nil {
								_ = fd.Sync()
								_ = fd.Close()
							}
						}
					} else if errors.Is(serr, os.ErrNotExist) {
						detached = true
					}
				} else if g.cfg.ColdLogFSFactory != nil {
					if liveFS, oerr := g.openPartColdLogFS(partID); oerr == nil && liveFS != nil {
						if backup, berr := backupPartFSFiles(liveFS); berr == nil {
							coldFS.mu.Lock()
							coldFS.base = &memReadOnlyFileStore{files: backup}
							coldFS.mu.Unlock()
							_ = g.removePartColdLogDir(partID)
							detached = true
						}
					}
				}
			}()
		}
	}

	g.snap.mu.Lock()
	if g.coldLogPinnedLocked(cl) {
		if g.snap.deferredReclaimCloses == nil {
			g.snap.deferredReclaimCloses = make(map[*coldlog.Store]qGroupDeferredColdLogClose)
		}
		g.snap.deferredReclaimCloses[cl] = qGroupDeferredColdLogClose{
			cl:         cl,
			partID:     partID,
			removePart: !detached,
			removeDir:  detachedDir,
		}
		g.snap.mu.Unlock()
		return
	}
	g.snap.mu.Unlock()
	_ = cl.Close()
	if detachedDir != "" {
		_ = os.RemoveAll(detachedDir)
	}
	if !detached {
		removeDir()
	}
}

func (g *QueueGroup) deferOrCloseColdLog(cl *coldlog.Store, partID partition.PartitionID, removeDir string) {
	if cl == nil {
		if removeDir != "" {
			_ = os.RemoveAll(removeDir)
		}
		return
	}
	g.unregisterColdFS(cl)
	g.snap.mu.Lock()
	if g.coldLogPinnedLocked(cl) {
		if g.snap.deferredReclaimCloses == nil {
			g.snap.deferredReclaimCloses = make(map[*coldlog.Store]qGroupDeferredColdLogClose)
		}
		g.snap.deferredReclaimCloses[cl] = qGroupDeferredColdLogClose{
			cl:         cl,
			partID:     partID,
			removePart: false,
			removeDir:  removeDir,
		}
		g.snap.mu.Unlock()
		return
	}
	g.snap.mu.Unlock()
	_ = cl.Close()
	if removeDir != "" {
		_ = os.RemoveAll(removeDir)
	}
}

func (g *QueueGroup) takeUnpinnedDeferredReclaimsLocked() []qGroupDeferredColdLogClose {
	var ready []qGroupDeferredColdLogClose
	for cl, item := range g.snap.deferredReclaimCloses {
		if !g.coldLogPinnedLocked(cl) {
			delete(g.snap.deferredReclaimCloses, cl)
			ready = append(ready, item)
		}
	}
	return ready
}

func (g *QueueGroup) finalizeDeferredReclaimedColdLog(item qGroupDeferredColdLogClose) {
	if item.cl != nil {
		g.unregisterColdFS(item.cl)
		_ = item.cl.Close()
	}
	if item.removeDir != "" {
		_ = os.RemoveAll(item.removeDir)
	}
	if !item.removePart {
		return
	}
	// Hold snapImportMu so a concurrent live bounce-back install swap,
	// checkpoint, or snapshot cut cannot race with directory removal. Also
	// coordinate via g.mu (openingParts + removingPartDirs) so a concurrent
	// ensurePartition (which must not take snapImportMu) never opens part-<id>/
	// concurrently with os.RemoveAll.
	g.meta.SnapImportMu.Lock()
	defer g.meta.SnapImportMu.Unlock()

	g.removePartColdLogDirIfUnused(item.partID)
}

func (g *QueueGroup) releaseAllGroupSnapPins() {
	g.snap.mu.Lock()
	pins := g.snap.pinsByID
	g.snap.pinsByID = nil
	deferred := g.snap.deferredReclaimCloses
	g.snap.deferredReclaimCloses = nil
	g.snap.mu.Unlock()

	for _, pin := range pins {
		pin.release()
	}
	for _, item := range deferred {
		g.finalizeDeferredReclaimedColdLog(item)
	}
}

func (g *QueueGroup) SnapshotEngineTag() string {
	if g.pebbleDB != nil {
		return QueueGroupPebbleSnapshotEngineTag
	}
	return QueueGroupMemSnapshotEngineTag
}

func (g *QueueGroup) FlushForSnapshot(ctx context.Context, snapLSN uint64, _ int64) error {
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
			return fmt.Errorf("%w: queuegroup committed lsn %d < snap lsn %d", ErrCatchupAborted, g.rt.CommittedLSN(), snapLSN)
		}
		if g.wal != nil && snapLSN > g.DurableLSN() {
			if err := g.rt.FlushWAL(); err != nil {
				return mapQueueGroupErr(err)
			}
			if snapLSN > g.DurableLSN() {
				return fmt.Errorf("%w: queuegroup snap lsn %d exceeds durable wal lsn %d", ErrCatchupAborted, snapLSN, g.DurableLSN())
			}
		}
		if !g.rt.CommitTracking() && g.rt.CommittedLSN() < snapLSN {
			g.rt.AdvanceCommit(snapLSN)
		}
		if err := g.rt.PersistCommitAndApply(ctx, snapLSN); err != nil {
			return mapQueueGroupErr(err)
		}
	}

	_, err := g.Checkpoint(ctx)
	return err
}

type qGroupCutPart struct {
	partID        partition.PartitionID
	meta          pebblepool.PartitionMeta
	snapInstalled bool
	snapEpoch     partition.OwnershipEpoch
	snapSeq       partition.PartitionSeq
	ckptData      []byte
	coldFiles     []qGroupSnapColdFile
	pebbleSnap    *pebblepool.PartitionSnapshot
	memSnap       *pebblepool.MemPartitionSnapshot
}

func exportPartitionSnapshotToStream(
	ctx context.Context,
	pebbleSnap *pebblepool.PartitionSnapshot,
	memSnap *pebblepool.MemPartitionSnapshot,
) ([]byte, error) {
	var streamBuf []byte
	if pebbleSnap != nil {
		it, err := pebbleSnap.NewIter(nil, nil)
		if err != nil {
			return nil, err
		}
		defer func() {
			if it != nil {
				_ = it.Close()
			}
		}()
		for ok := it.First(); ok; ok = it.Next() {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			v, err := it.ValueAndErr()
			if err != nil {
				return nil, err
			}
			streamBuf = partgroup.AppendKVStreamEntry(streamBuf, it.LogicalKey(), v)
		}
		if err := it.Error(); err != nil {
			return nil, err
		}
		err = it.Close()
		it = nil
		if err != nil {
			return nil, err
		}
		return streamBuf, nil
	}
	if memSnap != nil {
		it, err := memSnap.NewIter(nil, nil)
		if err != nil {
			return nil, err
		}
		defer func() {
			if it != nil {
				_ = it.Close()
			}
		}()
		for ok := it.First(); ok; ok = it.Next() {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			streamBuf = partgroup.AppendKVStreamEntry(streamBuf, it.LogicalKey(), it.Value())
		}
		err = it.Close()
		it = nil
		if err != nil {
			return nil, err
		}
		return streamBuf, nil
	}
	return []byte{}, nil
}

// PinSnapshotWithHandle exports all non-deleted hosted partitions (checkpoint,
// Pebble KV stream, and pinned sealed coldlog segments via BeginPinSnapshot) at
// a consistent GroupLSN >= minSnapLSN. Heavy Pebble/MemDB KV scanning and
// checksum serialization run strictly off PauseAndDrainApply against O(1)
// immutable point-in-time snapshots captured during the brief paused cut.
func (g *QueueGroup) PinSnapshotWithHandle(minSnapLSN uint64) (uint64, uint64, []SnapshotFile, func(), error) {
	if g.rt.Closed() {
		return 0, 0, nil, nil, engine.ErrEngineClosed
	}
	if g.rt.Wiping() {
		return 0, 0, nil, nil, fmt.Errorf("%w: %w", engine.ErrFenced, shard.ErrFenced)
	}
	if minSnapLSN > 0 && g.rt.CommitTracking() && g.rt.CommittedLSN() < minSnapLSN {
		return 0, 0, nil, nil, fmt.Errorf("%w: queuegroup committed lsn %d < snap lsn %d", ErrCatchupAborted, g.rt.CommittedLSN(), minSnapLSN)
	}
	if minSnapLSN > 0 {
		if !g.rt.CommitTracking() && g.rt.CommittedLSN() < minSnapLSN {
			g.rt.AdvanceCommit(minSnapLSN)
		}
		if err := g.rt.PersistCommitAndApply(context.Background(), minSnapLSN); err != nil {
			return 0, 0, nil, nil, mapQueueGroupErr(err)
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
		ctx := context.Background()

		// Phase 0: Pre-flush checkpoints, pending coldstore SSTs, and open
		// coldlog segments strictly off PauseAndDrainApply so the paused cut
		// below only flushes any incremental delta that arrived since pre-flush.
		if err := func() error {
			g.meta.SnapImportMu.RLock()
			defer g.meta.SnapImportMu.RUnlock()

			for _, p := range g.sortedPartitionsSnapshot() {
				if p.Retired.Load() || p.qv2 == nil || p.coldLog == nil {
					continue
				}
				p.Mu.RLock()
				skip := p.Reclaimed || p.Frozen || p.FreezeFencing
				p.Mu.RUnlock()
				if skip {
					continue
				}
				if err := func() error {
					p.gcMu.Lock()
					defer p.gcMu.Unlock()
					if p.Retired.Load() || p.qv2 == nil || p.coldLog == nil {
						return nil
					}
					p.Mu.RLock()
					skipLocked := p.Reclaimed || p.Frozen || p.FreezeFencing
					p.Mu.RUnlock()
					if skipLocked {
						return nil
					}
					if hook := g.beforeGroupSnapPhase0PartHook.Load(); hook != nil && *hook != nil {
						(*hook)(p.PartID)
					}
					isClosedPartErr := func(err error) bool {
						return !g.rt.Closed() && (errors.Is(err, stqueue.ErrClosed) ||
							errors.Is(err, coldstore.ErrClosed) ||
							errors.Is(err, coldlog.ErrClosed) ||
							errors.Is(err, pebblepool.ErrClosed) ||
							errors.Is(err, engine.ErrEngineClosed))
					}
					isFrozen := p.poolMeta().State == pebblepool.StateFrozen
					if !isFrozen {
						if _, err := p.qv2.Checkpoint(ctx); err != nil {
							if g.rt.Closed() {
								return engine.ErrEngineClosed
							}
							if errors.Is(err, pebblepool.ErrPartitionFrozen) {
								isFrozen = true
							} else if !p.Retired.Load() &&
								!errors.Is(err, pebblepool.ErrPartitionDeleted) &&
								!isClosedPartErr(err) {
								return g.observeColdErr(err)
							}
						}
					}
					if p.coldStore != nil && !isFrozen {
						if _, err := p.coldStore.FlushPendingSST(ctx); err != nil {
							if g.rt.Closed() {
								return engine.ErrEngineClosed
							}
							if !p.Retired.Load() &&
								!errors.Is(err, pebblepool.ErrPartitionFrozen) &&
								!errors.Is(err, pebblepool.ErrPartitionDeleted) &&
								!isClosedPartErr(err) {
								return g.observeColdErr(err)
							}
						}
					}
					if _, err := p.coldLog.SealAll(); err != nil {
						if g.rt.Closed() {
							return engine.ErrEngineClosed
						}
						if !p.Retired.Load() &&
							!errors.Is(err, coldlog.ErrClosed) {
							return g.observeColdErr(err)
						}
					}
					return nil
				}(); err != nil {
					return err
				}
			}
			return nil
		}(); err != nil {
			return err
		}

		var (
			actualSnapLSN     uint64
			preWalUnpin       func()
			keepPreWal        bool
			keepResult        bool
			cutParts          []qGroupCutPart
			tombstones        []kvGroupSnapTombstone
			registeredPin     *qGroupPinnedSnap
			registeredPinID   uint64
			keepRegisteredPin bool
		)
		defer func() {
			for i := range cutParts {
				if cutParts[i].pebbleSnap != nil {
					_ = cutParts[i].pebbleSnap.Close()
					cutParts[i].pebbleSnap = nil
				}
				if cutParts[i].memSnap != nil {
					_ = cutParts[i].memSnap.Close()
					cutParts[i].memSnap = nil
				}
			}
		}()
		defer func() {
			if !keepRegisteredPin && registeredPinID != 0 {
				g.snap.mu.Lock()
				p := g.snap.pinsByID[registeredPinID]
				delete(g.snap.pinsByID, registeredPinID)
				g.snap.mu.Unlock()
				if p != nil {
					p.release()
				}
				g.snap.mu.Lock()
				ready := g.takeUnpinnedDeferredReclaimsLocked()
				g.snap.mu.Unlock()
				for _, item := range ready {
					g.finalizeDeferredReclaimedColdLog(item)
				}
			}
		}()
		defer func() {
			if !keepResult && walUnpin != nil {
				walUnpin()
				walUnpin = nil
			}
			if !keepPreWal && preWalUnpin != nil {
				preWalUnpin()
				preWalUnpin = nil
			}
		}()

		// Phase 1: Pin WAL before pausing apply so WAL reclamation cannot prune
		// records past the cut point.
		if err := g.rt.WithReclaim(func() error {
			actualSnapLSN = g.AppliedGroupLSN.Load()
			if actualSnapLSN < minSnapLSN {
				return fmt.Errorf("%w: queuegroup applied lsn %d < min snap lsn %d", ErrCatchupAborted, actualSnapLSN, minSnapLSN)
			}
			if g.rt.CommitTracking() && actualSnapLSN > g.rt.CommittedLSN() {
				return fmt.Errorf("%w: queuegroup applied lsn %d exceeds committed lsn %d", ErrCatchupAborted, actualSnapLSN, g.rt.CommittedLSN())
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

		// Phase 2: Brief atomic cut under snapImportMu.RLock + PauseAndDrainApply.
		// Captures consistent checkpoints, coldlog SnapshotPins, O(1) Pebble/Mem
		// snapshots, tombstones, and WAL pin, and registers the pin in
		// g.snap.pinsByID so concurrent reclaims defer closing pinned coldLogs
		// once apply resumes for Phase 3.
		if err := func() error {
			g.meta.SnapImportMu.RLock()
			defer g.meta.SnapImportMu.RUnlock()

			g.rt.PauseAndDrainApply()
			defer g.rt.ResumeApply()

			pinnedLSN = g.AppliedGroupLSN.Load()
			if pinnedLSN < minSnapLSN {
				return fmt.Errorf("%w: queuegroup pinned lsn %d < min snap lsn %d", ErrCatchupAborted, pinnedLSN, minSnapLSN)
			}
			if g.rt.CommitTracking() && pinnedLSN > g.rt.CommittedLSN() {
				return fmt.Errorf("%w: queuegroup pinned lsn %d exceeds committed lsn %d", ErrCatchupAborted, pinnedLSN, g.rt.CommittedLSN())
			}

			parts := g.sortedPartitionsSnapshot()
			auxSegs := make(map[string]qGroupPinnedColdSeg)
			var coldPins []*coldlog.SnapshotPin
			var pinnedColdLogs []*coldlog.Store
			keepLocalPins := false
			defer func() {
				if !keepLocalPins {
					for _, cp := range coldPins {
						cp.Release()
					}
				}
			}()

			cutParts = make([]qGroupCutPart, 0, len(parts))
			for _, p := range parts {
				if p.qv2 == nil || p.coldLog == nil {
					continue
				}
				var (
					cp       qGroupCutPart
					coldPin  *coldlog.SnapshotPin
					skipPart bool
				)
				if err := func() error {
					p.gcMu.Lock()
					defer p.gcMu.Unlock()

					if p.Retired.Load() || p.qv2 == nil || p.coldLog == nil {
						skipPart = true
						return nil
					}
					isFrozen := p.poolMeta().State == pebblepool.StateFrozen
					var ckptInfo queueengine.CheckpointInfo
					if !isFrozen {
						var err error
						ckptInfo, err = p.qv2.Checkpoint(ctx)
						if err != nil {
							if errors.Is(err, pebblepool.ErrPartitionFrozen) {
								isFrozen = true
								ckptInfo = queueengine.CheckpointInfo{}
							} else {
								return g.observeColdErr(err)
							}
						}
					}
					ckptData, err := readQueuePartCheckpointData(p, ckptInfo)
					if err != nil {
						return g.observeColdErr(err)
					}
					if p.coldStore != nil && !isFrozen {
						if _, err := p.coldStore.FlushPendingSST(ctx); err != nil && !errors.Is(err, pebblepool.ErrPartitionFrozen) {
							return g.observeColdErr(err)
						}
					}
					if _, err := p.coldLog.SealAll(); err != nil {
						return g.observeColdErr(err)
					}
					// Acquire coldlog SnapshotPin before NewSnapshot under gcMu so
					// no sealed segment referenced by the Pebble snapshot can be
					// relocated or recycled between SealAll and NewSnapshot.
					pin, err := p.coldLog.BeginPinSnapshot()
					if err != nil {
						return g.observeColdErr(err)
					}
					pinKept := false
					defer func() {
						if !pinKept && pin != nil {
							pin.Release()
						}
					}()

					var (
						meta       pebblepool.PartitionMeta
						pebbleSnap *pebblepool.PartitionSnapshot
						memSnap    *pebblepool.MemPartitionSnapshot
					)
					snapKept := false
					defer func() {
						if !snapKept {
							if pebbleSnap != nil {
								_ = pebbleSnap.Close()
							}
							if memSnap != nil {
								_ = memSnap.Close()
							}
						}
					}()
					if p.pebbleHandle != nil {
						snap, serr := p.pebbleHandle.NewSnapshot()
						if errors.Is(serr, pebblepool.ErrPartitionDeleted) {
							skipPart = true
							return nil
						}
						if serr != nil {
							g.rt.RecordReadError(serr)
							return serr
						}
						pebbleSnap = snap
						meta, serr = snap.ReadMeta()
						if errors.Is(serr, pebblepool.ErrPartitionDeleted) || (serr == nil && meta.State == pebblepool.StateDeleted) {
							skipPart = true
							return nil
						}
						if serr != nil {
							g.rt.RecordReadError(serr)
							return serr
						}
					} else if p.memHandle != nil {
						snap, serr := p.memHandle.NewSnapshot()
						if errors.Is(serr, pebblepool.ErrPartitionDeleted) {
							skipPart = true
							return nil
						}
						if serr != nil {
							g.rt.RecordReadError(serr)
							return serr
						}
						memSnap = snap
						meta, serr = snap.ReadMeta()
						if errors.Is(serr, pebblepool.ErrPartitionDeleted) || (serr == nil && meta.State == pebblepool.StateDeleted) {
							skipPart = true
							return nil
						}
						if serr != nil {
							g.rt.RecordReadError(serr)
							return serr
						}
					} else {
						skipPart = true
						return nil
					}

					var (
						snapInstalled bool
						snapEpoch     partition.OwnershipEpoch
						snapSeq       partition.PartitionSeq
					)
					if meta.State == pebblepool.StateStaging {
						installed := meta.AppliedGroupLSN > 0
						if !installed {
							p.Mu.RLock()
							installed = p.SnapInstalled
							p.Mu.RUnlock()
						}
						if !installed {
							skipPart = true
							return nil
						}
						snapInstalled = true
						snapEpoch = partition.OwnershipEpoch(meta.OwnershipEpoch)
						snapSeq = partition.PartitionSeq(meta.AppliedPartitionSeq)
					}

					coldFiles, err := pinnedColdFiles(p.PartID, pin.SegmentIDs(), p.coldLog.ListSegments())
					if err != nil {
						return g.observeColdErr(err)
					}
					if err := populateColdFileWireCRCs(p.coldLog, coldFiles); err != nil {
						return g.observeColdErr(err)
					}
					for _, cf := range coldFiles {
						auxSegs[cf.FileName] = qGroupPinnedColdSeg{coldLog: p.coldLog, segID: cf.SegID}
					}

					coldPin = pin
					pinKept = true
					snapKept = true
					cp = qGroupCutPart{
						partID:        p.PartID,
						meta:          meta,
						snapInstalled: snapInstalled,
						snapEpoch:     snapEpoch,
						snapSeq:       snapSeq,
						ckptData:      ckptData,
						coldFiles:     coldFiles,
						pebbleSnap:    pebbleSnap,
						memSnap:       memSnap,
					}
					return nil
				}(); err != nil {
					return err
				}
				if skipPart {
					continue
				}
				coldPins = append(coldPins, coldPin)
				pinnedColdLogs = append(pinnedColdLogs, p.coldLog)
				cutParts = append(cutParts, cp)
			}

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
					tombstones = append(tombstones, kvGroupSnapTombstone{
						PartID:              ent.PartitionID,
						ReclaimedBelowEpoch: partition.OwnershipEpoch(ent.Meta.ReclaimedBelowEpoch),
					})
				}
			}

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

			g.snap.mu.Lock()
			g.snap.nextPinID++
			pinID = g.snap.nextPinID
			if g.snap.pinsByID == nil {
				g.snap.pinsByID = make(map[uint64]*qGroupPinnedSnap)
			}
			registeredPin = &qGroupPinnedSnap{
				id:       pinID,
				auxSegs:  auxSegs,
				coldPins: coldPins,
				coldLogs: pinnedColdLogs,
			}
			g.snap.pinsByID[pinID] = registeredPin
			registeredPinID = pinID
			keepLocalPins = true
			g.snap.mu.Unlock()
			return nil
		}(); err != nil {
			return err
		}

		// Phase 3: Export immutable Pebble/Mem snapshots, encode manifest, and
		// compute checksums strictly off PauseAndDrainApply, snapImportMu, and gcMu.
		if hook := g.beforeGroupSnapExportScanHook.Load(); hook != nil && *hook != nil {
			(*hook)()
		}

		fileBlobs := make(map[string][]byte, len(cutParts)*2+1)
		manifest := qGroupSnapManifest{
			SnapLSN:    pinnedLSN,
			Parts:      make([]qGroupSnapPartRecord, 0, len(cutParts)),
			Tombstones: tombstones,
		}
		for i := range cutParts {
			cp := &cutParts[i]
			streamBuf, err := exportPartitionSnapshotToStream(ctx, cp.pebbleSnap, cp.memSnap)
			if cp.pebbleSnap != nil {
				_ = cp.pebbleSnap.Close()
				cp.pebbleSnap = nil
			}
			if cp.memSnap != nil {
				_ = cp.memSnap.Close()
				cp.memSnap = nil
			}
			if err != nil {
				g.rt.RecordReadError(err)
				return err
			}
			kvName := fmt.Sprintf("part-%d-kv.bin", cp.partID)
			ckptName := fmt.Sprintf("part-%d-ckpt.bin", cp.partID)
			if streamBuf == nil {
				streamBuf = []byte{}
			}
			fileBlobs[kvName] = streamBuf
			fileBlobs[ckptName] = cp.ckptData

			manifest.Parts = append(manifest.Parts, qGroupSnapPartRecord{
				PartID:        cp.partID,
				Meta:          cp.meta,
				Active:        cp.meta.State == pebblepool.StateActive || cp.meta.State == pebblepool.StateFrozen,
				SnapInstalled: cp.snapInstalled,
				SnapEpoch:     cp.snapEpoch,
				SnapSeq:       cp.snapSeq,
				KVFileName:    kvName,
				CkptFileName:  ckptName,
				ColdFiles:     cp.coldFiles,
			})
		}

		manifestBlob := encodeQGroupManifest(manifest)
		fileBlobs[qGroupSnapManifestName] = manifestBlob

		files = append(files, SnapshotFile{
			Family:   SnapshotFamilyBlock,
			Name:     qGroupSnapManifestName,
			Size:     int64(len(manifestBlob)),
			Checksum: crc32.Checksum(manifestBlob, kvSnapCRC32Table),
		})
		for _, pr := range manifest.Parts {
			kv := fileBlobs[pr.KVFileName]
			files = append(files, SnapshotFile{
				Family:   SnapshotFamilyBlock,
				Name:     pr.KVFileName,
				Size:     int64(len(kv)),
				Checksum: crc32.Checksum(kv, kvSnapCRC32Table),
			})
			ck := fileBlobs[pr.CkptFileName]
			files = append(files, SnapshotFile{
				Family:   SnapshotFamilyBlock,
				Name:     pr.CkptFileName,
				Size:     int64(len(ck)),
				Checksum: crc32.Checksum(ck, kvSnapCRC32Table),
			})
			for _, cf := range pr.ColdFiles {
				files = append(files, SnapshotFile{
					Family:   SnapshotFamilyAux,
					Name:     cf.FileName,
					Size:     int64(cf.FileSize),
					Checksum: cf.Checksum,
				})
			}
		}

		g.snap.mu.Lock()
		registeredPin.files = fileBlobs
		keepRegisteredPin = true
		keepResult = true
		g.snap.mu.Unlock()

		capturedID := pinID
		pinUnpin = func() {
			g.snap.mu.Lock()
			p := g.snap.pinsByID[capturedID]
			delete(g.snap.pinsByID, capturedID)
			g.snap.mu.Unlock()
			if p != nil {
				p.release()
			}
			g.snap.mu.Lock()
			ready := g.takeUnpinnedDeferredReclaimsLocked()
			g.snap.mu.Unlock()
			for _, item := range ready {
				g.finalizeDeferredReclaimedColdLog(item)
			}
		}
		return nil
	})
	if pinErr != nil {
		return 0, 0, nil, nil, mapQueueGroupErr(pinErr)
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
	return pinID, pinnedLSN, files, combinedUnpin, nil
}

func (g *QueueGroup) ReadSnapshotChunkForPin(pinID uint64, family SnapshotFileFamily, name string, off int64, buf []byte) (int, error) {
	if g.rt.Closed() {
		return 0, engine.ErrEngineClosed
	}
	if off < 0 {
		return 0, fmt.Errorf("cluster: negative snapshot read offset %d", off)
	}
	if family == SnapshotFamilyBlock {
		g.snap.mu.Lock()
		pin := g.snap.pinsByID[pinID]
		var data []byte
		var ok bool
		if pin != nil {
			data, ok = pin.files[name]
		}
		g.snap.mu.Unlock()
		if !ok {
			return 0, fmt.Errorf("cluster: queuegroup snapshot pin %d file %q not active", pinID, name)
		}
		return copySnapshotChunk(data, off, buf)
	}
	if family == SnapshotFamilyAux {
		g.snap.mu.Lock()
		pin := g.snap.pinsByID[pinID]
		var seg qGroupPinnedColdSeg
		var ok bool
		if pin != nil {
			seg, ok = pin.auxSegs[name]
		}
		g.snap.mu.Unlock()
		if !ok || seg.coldLog == nil {
			return 0, fmt.Errorf("cluster: queuegroup snapshot pin %d aux file %q not active", pinID, name)
		}
		if len(buf) == 0 {
			return 0, nil
		}
		data, eof, err := seg.coldLog.ReadSegmentChunkContext(context.Background(), seg.segID, off, len(buf))
		if err != nil {
			return 0, err
		}
		n := copy(buf, data)
		if eof && n == 0 {
			return 0, io.EOF
		}
		return n, nil
	}
	return 0, fmt.Errorf("cluster: queuegroup snapshot has no family %d", family)
}

func (g *QueueGroup) WipeForInstall() error {
	return mapQueueGroupErr(g.rt.WipeForInstall())
}

func parseAuxColdFileName(name string) (partition.PartitionID, uint64, error) {
	// Format: part-<partID>-seg-<segID>.dat
	if !strings.HasPrefix(name, "part-") || !strings.HasSuffix(name, ".dat") {
		return 0, 0, fmt.Errorf("%w: invalid aux coldlog filename %q", ErrInvalidMessage, name)
	}
	trim := strings.TrimSuffix(strings.TrimPrefix(name, "part-"), ".dat")
	idx := strings.Index(trim, "-seg-")
	if idx <= 0 {
		return 0, 0, fmt.Errorf("%w: invalid aux coldlog filename %q", ErrInvalidMessage, name)
	}
	pid, err := strconv.ParseUint(trim[:idx], 10, 64)
	if err != nil || pid == 0 {
		return 0, 0, fmt.Errorf("%w: invalid partition id in %q", ErrInvalidMessage, name)
	}
	sid, err := strconv.ParseUint(trim[idx+len("-seg-"):], 10, 64)
	if err != nil || sid == 0 {
		return 0, 0, fmt.Errorf("%w: invalid segment id in %q", ErrInvalidMessage, name)
	}
	return partition.PartitionID(pid), sid, nil
}

func (g *QueueGroup) WriteSnapshotChunk(family SnapshotFileFamily, name string, off int64, data []byte) error {
	if g.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if !g.rt.Installing() {
		return errors.New("cluster: queuegroup snapshot install is not active")
	}
	if err := partgroup.ValidateBlockSnapWriteArgs(name, off, len(data)); err != nil {
		return err
	}

	if family == SnapshotFamilyBlock {
		g.snap.mu.Lock()
		defer g.snap.mu.Unlock()
		if !g.snap.installing {
			return errors.New("cluster: queuegroup snapshot install staging is not active")
		}
		return partgroup.WriteIncomingBlockChunkLocked(g.snap.incoming, g.snap.finalized, name, off, data)
	}

	if family == SnapshotFamilyAux {
		partID, segID, err := parseAuxColdFileName(name)
		if err != nil {
			return err
		}
		g.snap.mu.Lock()
		if !g.snap.installing {
			g.snap.mu.Unlock()
			return errors.New("cluster: queuegroup snapshot install staging is not active")
		}
		aw := g.snap.auxWriters[name]
		if aw == nil {
			st := g.snap.auxStores[partID]
			if st == nil {
				partFS, ferr := g.openPartColdLogFS(partID)
				if ferr != nil {
					g.snap.mu.Unlock()
					return ferr
				}
				st, ferr = coldlog.OpenForInstall(g.coldLogConfigFor(partID, 1, partFS))
				if ferr != nil {
					g.snap.mu.Unlock()
					return ferr
				}
				if berr := st.BeginInstall(); berr != nil {
					_ = st.Close()
					g.snap.mu.Unlock()
					return berr
				}
				g.snap.auxStores[partID] = st
			}
			w, werr := st.NewImportSegmentWriter(segID)
			if werr != nil {
				g.snap.mu.Unlock()
				return werr
			}
			aw = &qGroupAuxWriter{w: w, partID: partID, segID: segID}
			g.snap.auxWriters[name] = aw
		}
		g.snap.mu.Unlock()

		// Release g.snap.mu during coldlog disk I/O; per-writer mutex serializes
		// chunk writes on the same segment. Fold only newly appended contiguous
		// bytes when Offset strictly advances so retried/overlapping chunks
		// never double-count into wireCRC.
		aw.mu.Lock()
		prevOff := aw.w.Offset()
		werr := aw.w.WriteChunk(off, data)
		if werr == nil && aw.w.Offset() > prevOff {
			skip := prevOff - off
			if skip >= 0 && skip < int64(len(data)) {
				fresh := data[skip:]
				aw.wireCRC = crc32.Update(aw.wireCRC, kvSnapCRC32Table, fresh)
				aw.written += int64(len(fresh))
			}
		}
		aw.mu.Unlock()
		return werr
	}

	return fmt.Errorf("cluster: queuegroup snapshot has no family %d", family)
}

func (g *QueueGroup) FinalizeSnapshotFile(family SnapshotFileFamily, name string, expectedChecksum uint32) error {
	if g.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if !g.rt.Installing() {
		return errors.New("cluster: queuegroup snapshot install is not active")
	}
	if !pebblesnap.ValidFilename(name) {
		return fmt.Errorf("cluster: invalid snapshot filename %q", name)
	}

	if family == SnapshotFamilyBlock {
		g.snap.mu.Lock()
		defer g.snap.mu.Unlock()
		if !g.snap.installing {
			return errors.New("cluster: queuegroup snapshot install staging is not active")
		}
		return partgroup.FinalizeIncomingBlockFileLocked("queuegroup", g.snap.incoming, g.snap.finalized, name, expectedChecksum)
	}

	if family == SnapshotFamilyAux {
		g.snap.mu.Lock()
		if !g.snap.installing {
			g.snap.mu.Unlock()
			return errors.New("cluster: queuegroup snapshot install staging is not active")
		}
		aw := g.snap.auxWriters[name]
		if aw == nil {
			g.snap.mu.Unlock()
			return fmt.Errorf("%w: missing aux coldlog writer for %q", ErrInvalidMessage, name)
		}
		delete(g.snap.auxWriters, name)
		g.snap.mu.Unlock()

		// Perform Finalize off g.snap.mu so disk fsync/CRC verification never
		// blocks concurrent snapshot operations. Verify the full-file wire
		// Castagnoli CRC32C before Finalize commits the segment into coldlog so
		// any bit-flip or zero-checksum error aborts the temp file cleanly.
		aw.mu.Lock()
		gotWireCRC := aw.wireCRC
		written := aw.written
		if (written > 0 && expectedChecksum == 0) || gotWireCRC != expectedChecksum {
			_ = aw.w.Abort()
			aw.mu.Unlock()
			g.snap.mu.Lock()
			delete(g.snap.auxFinalized, name)
			g.snap.mu.Unlock()
			return fmt.Errorf("%w: queuegroup aux %q checksum mismatch (got 0x%08x, want 0x%08x)",
				ErrInvalidMessage, name, gotWireCRC, expectedChecksum)
		}
		info, err := aw.w.Finalize()
		aw.mu.Unlock()
		if err != nil {
			if errors.Is(err, coldlog.ErrCorruptSegment) {
				g.snap.mu.Lock()
				delete(g.snap.auxFinalized, name)
				g.snap.mu.Unlock()
				return fmt.Errorf("%w: queuegroup aux %q checksum mismatch: %w", ErrInvalidMessage, name, err)
			}
			return err
		}

		g.snap.mu.Lock()
		if g.snap.installing {
			g.snap.auxFinalized[name] = qGroupAuxFinalized{
				fileSize:    info.FileSize,
				wireCRC:     gotWireCRC,
				fullFileCRC: info.FullFileCRC32C,
			}
		}
		g.snap.mu.Unlock()
		return nil
	}

	return fmt.Errorf("cluster: queuegroup snapshot has no family %d", family)
}

// ResetFromSnapshot imports the staged catchup snapshot and resets the group.
// Explicit 1-line delegate preserves the AST FuncDecl entry point for
// TestApplyPurityQueueGroup.
func (g *QueueGroup) ResetFromSnapshot(term, snapLSN, prefixHash uint64) error {
	return g.partGroupRuntime.ResetFromSnapshot(term, snapLSN, prefixHash)
}

func (g *QueueGroup) stageEmptySnapshotForReset() error {
	raw := encodeQGroupManifest(qGroupSnapManifest{
		SnapLSN: 0,
	})
	if err := g.WriteSnapshotChunk(SnapshotFamilyBlock, qGroupSnapManifestName, 0, raw); err != nil {
		return err
	}
	return g.FinalizeSnapshotFile(SnapshotFamilyBlock, qGroupSnapManifestName, crc32.Checksum(raw, kvSnapCRC32Table))
}

func (g *QueueGroup) hasInstallMarker() (bool, error) { return g.installMarker.Has() }
func (g *QueueGroup) writeInstallMarker() error       { return g.installMarker.Write() }
func (g *QueueGroup) removeInstallMarker() error      { return g.installMarker.Remove() }

func (g *QueueGroup) prepareInstallStaging() {
	g.snap.mu.Lock()
	orphanParts := g.closeAuxInstallLocked()
	g.snap.installing = true
	g.snap.incoming = make(map[string][]byte)
	g.snap.finalized = make(map[string]bool)
	g.snap.auxFinalized = make(map[string]qGroupAuxFinalized)
	g.snap.auxStores = make(map[partition.PartitionID]*coldlog.Store)
	g.snap.auxWriters = make(map[string]*qGroupAuxWriter)
	g.snap.mu.Unlock()
	for _, pid := range orphanParts {
		if g.partition(pid) == nil {
			_ = g.removePartColdLogDir(pid)
		}
	}
}

func (g *QueueGroup) clearInstallStaging() {
	g.snap.mu.Lock()
	orphanParts := g.closeAuxInstallLocked()
	g.snap.installing = false
	g.snap.incoming = nil
	g.snap.finalized = nil
	g.snap.auxFinalized = nil
	g.snap.mu.Unlock()
	for _, pid := range orphanParts {
		if g.partition(pid) == nil {
			_ = g.removePartColdLogDir(pid)
		}
	}
}

func (g *QueueGroup) closeAuxInstallLocked() []partition.PartitionID {
	for _, aw := range g.snap.auxWriters {
		aw.mu.Lock()
		_ = aw.w.Abort()
		aw.mu.Unlock()
	}
	g.snap.auxWriters = nil
	var orphanParts []partition.PartitionID
	for pid, st := range g.snap.auxStores {
		_ = st.Close()
		orphanParts = append(orphanParts, pid)
	}
	g.snap.auxStores = nil
	return orphanParts
}

type openedQueueGroupSnapshot struct {
	manifest        qGroupSnapManifest
	blobs           map[string][]byte
	auxFullFileCRCs map[string]uint32
}

func (g *QueueGroup) openStagedGroupSnapshot() (*openedQueueGroupSnapshot, error) {
	g.snap.mu.Lock()
	defer g.snap.mu.Unlock()
	if !g.snap.installing {
		return nil, errors.New("cluster: queuegroup snapshot install is not active")
	}
	if !g.snap.finalized[qGroupSnapManifestName] {
		return nil, fmt.Errorf("cluster: queuegroup snapshot missing finalized %q", qGroupSnapManifestName)
	}
	manifest, err := decodeQGroupManifest(g.snap.incoming[qGroupSnapManifestName])
	if err != nil {
		return nil, err
	}
	blobs := make(map[string][]byte, len(manifest.Parts)*2)
	auxFullFileCRCs := make(map[string]uint32, len(g.snap.auxFinalized))
	expectedAuxCount := 0
	for _, pr := range manifest.Parts {
		if !g.snap.finalized[pr.KVFileName] {
			return nil, fmt.Errorf("cluster: queuegroup snapshot missing finalized %q", pr.KVFileName)
		}
		if !g.snap.finalized[pr.CkptFileName] {
			return nil, fmt.Errorf("cluster: queuegroup snapshot missing finalized %q", pr.CkptFileName)
		}
		for _, cf := range pr.ColdFiles {
			gotAux, ok := g.snap.auxFinalized[cf.FileName]
			if !ok {
				return nil, fmt.Errorf("cluster: queuegroup snapshot missing finalized aux %q", cf.FileName)
			}
			if gotAux.wireCRC != cf.Checksum || gotAux.fileSize != cf.FileSize {
				return nil, fmt.Errorf("cluster: queuegroup snapshot cut mismatch for aux %q (got crc=0x%08x size=%d, manifest crc=0x%08x size=%d)",
					cf.FileName, gotAux.wireCRC, gotAux.fileSize, cf.Checksum, cf.FileSize)
			}
			auxFullFileCRCs[cf.FileName] = gotAux.fullFileCRC
			expectedAuxCount++
		}
		blobs[pr.KVFileName] = bytes.Clone(g.snap.incoming[pr.KVFileName])
		blobs[pr.CkptFileName] = bytes.Clone(g.snap.incoming[pr.CkptFileName])
	}
	if len(g.snap.auxFinalized) != expectedAuxCount {
		return nil, fmt.Errorf("cluster: queuegroup snapshot cut mismatch: staged %d aux files, manifest expects %d",
			len(g.snap.auxFinalized), expectedAuxCount)
	}
	return &openedQueueGroupSnapshot{
		manifest:        manifest,
		blobs:           blobs,
		auxFullFileCRCs: auxFullFileCRCs,
	}, nil
}

func (g *QueueGroup) commitGroupSnapshotInstall(ctx context.Context, expectedLSN uint64, opened *openedQueueGroupSnapshot) (uint64, error) {
	if opened == nil {
		return 0, errors.New("cluster: nil opened queuegroup snapshot")
	}
	if opened.manifest.SnapLSN != expectedLSN {
		return opened.manifest.SnapLSN, fmt.Errorf("cluster: installed queuegroup snapshot applied lsn %d != snap lsn %d",
			opened.manifest.SnapLSN, expectedLSN)
	}

	// Abort any leftover auxWriters and commit/close all staged aux coldlog
	// install stores with panic/error-safe cleanup before hiding/reopening.
	g.snap.mu.Lock()
	auxStores := g.snap.auxStores
	auxWriters := g.snap.auxWriters
	g.snap.auxStores = nil
	g.snap.auxWriters = nil
	g.snap.mu.Unlock()

	for _, aw := range auxWriters {
		aw.mu.Lock()
		_ = aw.w.Abort()
		aw.mu.Unlock()
	}
	defer func() {
		for _, st := range auxStores {
			if st != nil {
				_ = st.Close()
			}
		}
	}()

	for pid, st := range auxStores {
		if err := st.CommitInstall(); err != nil {
			return 0, err
		}
		if err := st.Close(); err != nil {
			delete(auxStores, pid)
			return 0, err
		}
		delete(auxStores, pid)
	}

	// Wipe any stale DB entries (preserving freshly installed coldlog dirs for manifest parts).
	g.closeAllMigrationSessions()
	g.closeAllPartitions()
	if g.pebbleDB != nil {
		if entries, err := g.pebbleDB.ListPartitions(g.groupID); err == nil {
			for _, ent := range entries {
				if h, herr := g.pebbleDB.OpenPartition(g.groupID, ent.PartitionID); herr == nil {
					_ = h.HideAndScheduleReclaim(ctx)
					_ = h.Close()
				}
			}
		}
		_ = g.pebbleDB.ClearGroupTombstones(ctx, g.groupID)
	} else if g.memDB != nil {
		if entries, err := g.memDB.ListPartitions(g.groupID); err == nil {
			for _, ent := range entries {
				if h, herr := g.memDB.OpenPartition(g.groupID, ent.PartitionID); herr == nil {
					_ = h.HideAndScheduleReclaim(ctx)
					_ = h.Close()
				}
			}
		}
		_ = g.memDB.ClearGroupTombstones(ctx, g.groupID)
	}

	for _, pr := range opened.manifest.Parts {
		partFS, err := g.openPartColdLogFS(pr.PartID)
		if err != nil {
			return 0, err
		}
		// For manifest partitions with zero coldlog files, clear any stale files
		// or install markers left in partFS from a prior interrupted attempt.
		if len(pr.ColdFiles) == 0 {
			if stale, lerr := partFS.List(); lerr == nil {
				for _, n := range stale {
					_ = partFS.Remove(n)
				}
				_ = partFS.SyncDir()
			}
		}
		if err := writeQueueCheckpointAtomic(partFS, queueengine.DefaultCheckpointFile, opened.blobs[pr.CkptFileName]); err != nil {
			return 0, err
		}
		segMetas := make([]qPartSnapSegMeta, len(pr.ColdFiles))
		for i, cf := range pr.ColdFiles {
			segMetas[i] = qPartSnapSegMeta{
				SegmentID:      cf.SegID,
				FileSize:       cf.FileSize,
				FullFileCRC32C: opened.auxFullFileCRCs[cf.FileName],
			}
		}
		clDigest := computeColdLogManifestDigest(segMetas)
		if err := writeQGroupCkptMeta(partFS, expectedLSN, partition.PartitionSeq(pr.Meta.AppliedPartitionSeq), clDigest); err != nil {
			return 0, err
		}

		it := &kvStreamEntryIterator{Data: opened.blobs[pr.KVFileName]}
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
		g.meta.RecordReclaimedBelow(ts.PartID, ts.ReclaimedBelowEpoch)
	}

	if err := g.setDBGroupAppliedLSN(expectedLSN); err != nil {
		return 0, err
	}
	g.AppliedGroupLSN.Store(expectedLSN)
	if _, err := g.flushDBContext(ctx); err != nil {
		return 0, err
	}

	metaByID := make(map[partition.PartitionID]qGroupSnapPartRecord, len(opened.manifest.Parts))
	for _, pr := range opened.manifest.Parts {
		metaByID[pr.PartID] = pr
	}
	if _, err := g.reopenAllPartitionsFromDB(ctx, metaByID, expectedLSN); err != nil {
		return 0, err
	}
	for _, ts := range opened.manifest.Tombstones {
		g.meta.RecordReclaimedBelow(ts.PartID, ts.ReclaimedBelowEpoch)
	}

	g.clearInstallStaging()
	return expectedLSN, nil
}

// -----------------------------------------------------------------------------
// MemDB crash persistence (queuegroup.memsnap on MetaFS)
// -----------------------------------------------------------------------------

func (g *QueueGroup) persistMemGroupSnap(ctx context.Context, snapLSN uint64) error {
	return g.memSnap.Persist(ctx, snapLSN)
}

func (g *QueueGroup) loadMemGroupSnap(ctx context.Context) error {
	tombstones, err := g.memSnap.Load(ctx)
	if err != nil {
		return err
	}
	for _, ts := range tombstones {
		g.meta.RecordReclaimedBelow(ts.PartID, ts.ReclaimedBelowEpoch)
	}
	return nil
}

func (g *QueueGroup) removeMemGroupSnap() error {
	return g.memSnap.Remove()
}

// readQueuePartCheckpointData returns the serialized v2 checkpoint payload for
// snapshot transfer. When qv2.Checkpoint took its clean-skip path because the
// on-disk checkpoint file is already current, ckptInfo.Data is empty and the
// durable length-prefixed checkpoint bytes are read back from p.partFS.
func readQueuePartCheckpointData(p *queueGroupPartition, ckptInfo queueengine.CheckpointInfo) ([]byte, error) {
	if len(ckptInfo.Data) > 0 || p.partFS == nil {
		return ckptInfo.Data, nil
	}
	names, err := p.partFS.List()
	if err != nil {
		return nil, err
	}
	if !slices.Contains(names, queueengine.DefaultCheckpointFile) {
		if p.qv2 == nil || (p.qv2.CheckpointSeq() == 0 && p.qv2.AppliedSeq() == 0) {
			return nil, nil
		}
		return nil, fmt.Errorf("%w: missing checkpoint file", queueengine.ErrCorruptCheckpoint)
	}
	f, err := p.partFS.Open(queueengine.DefaultCheckpointFile)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	sz, err := f.Size()
	if err != nil {
		return nil, err
	}
	if sz < 4 {
		return nil, fmt.Errorf("%w: truncated checkpoint file size=%d", queueengine.ErrCorruptCheckpoint, sz)
	}
	readLen := ((int(sz) + coldlog.PageSize - 1) / coldlog.PageSize) * coldlog.PageSize
	buf := make([]byte, readLen)
	var off int64
	for off < sz {
		n, rerr := f.Pread(buf[off:], off)
		off += int64(n)
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			return nil, rerr
		}
		if n == 0 {
			return nil, io.ErrUnexpectedEOF
		}
	}
	if off < sz {
		return nil, io.ErrUnexpectedEOF
	}
	dataLen := int(binary.BigEndian.Uint32(buf[0:4]))
	if dataLen < 0 || 4+dataLen > int(sz) {
		return nil, fmt.Errorf("%w: invalid checkpoint length %d (file size %d)", queueengine.ErrCorruptCheckpoint, dataLen, sz)
	}
	out := make([]byte, dataLen)
	copy(out, buf[4:4+dataLen])
	return out, nil
}
