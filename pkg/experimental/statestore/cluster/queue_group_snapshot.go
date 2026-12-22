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
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/pebblesnap"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	queuev2 "github.com/inngest/inngest/pkg/experimental/statestore/queue/v2"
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
	w.buf = append(w.buf, qPartSnapManifestMagic...)
	w.putUint8(qPartSnapManifestVer)
	w.putUint64(uint64(m.PartitionID))
	w.putUint64(uint64(m.Epoch))
	w.putUint64(uint64(m.SnapSeq))
	w.putUint64(m.TargetGen)
	w.putUint64(m.CheckpointLen)
	w.putUint32(m.CheckpointCRC32C)
	w.putUint64(m.PebbleEntryCount)
	w.putUint64(m.PebbleExportLen)
	w.putUint32(uint32(len(m.Segments)))
	for _, s := range m.Segments {
		w.putUint64(s.SegmentID)
		w.putUint64(s.FileSize)
		w.putUint32(s.FullFileCRC32C)
		w.putUint16(s.StreamKind)
		w.putUint64(s.MinWALSeq)
		w.putUint64(s.MaxWALSeq)
		w.putUint64(s.RecordCount)
	}
	crc := crc32.Checksum(w.buf, kvSnapCRC32Table)
	w.putUint32(crc)
	return w.buf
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
	ver, err := r.getUint8()
	if err != nil {
		return m, err
	}
	if ver != qPartSnapManifestVer {
		return m, fmt.Errorf("%w: unsupported queue partition snapshot manifest version %d", ErrInvalidMessage, ver)
	}
	pid, err := r.getUint64()
	if err != nil {
		return m, err
	}
	m.PartitionID = partition.PartitionID(pid)
	ep, err := r.getUint64()
	if err != nil {
		return m, err
	}
	m.Epoch = partition.OwnershipEpoch(ep)
	ss, err := r.getUint64()
	if err != nil {
		return m, err
	}
	m.SnapSeq = partition.PartitionSeq(ss)
	if m.TargetGen, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.CheckpointLen, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.CheckpointCRC32C, err = r.getUint32(); err != nil {
		return m, err
	}
	if m.PebbleEntryCount, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.PebbleExportLen, err = r.getUint64(); err != nil {
		return m, err
	}
	nSegs, err := r.getUint32()
	if err != nil {
		return m, err
	}
	if uint64(nSegs) > uint64(r.remaining()/46+1) || nSegs > math.MaxInt32 {
		return m, fmt.Errorf("%w: implausible segment count %d", ErrInvalidMessage, nSegs)
	}
	if nSegs > 0 {
		m.Segments = make([]qPartSnapSegMeta, nSegs)
	}
	for i := range nSegs {
		var s qPartSnapSegMeta
		if s.SegmentID, err = r.getUint64(); err != nil {
			return m, err
		}
		if s.FileSize, err = r.getUint64(); err != nil {
			return m, err
		}
		if s.FullFileCRC32C, err = r.getUint32(); err != nil {
			return m, err
		}
		if s.StreamKind, err = r.getUint16(); err != nil {
			return m, err
		}
		if s.MinWALSeq, err = r.getUint64(); err != nil {
			return m, err
		}
		if s.MaxWALSeq, err = r.getUint64(); err != nil {
			return m, err
		}
		if s.RecordCount, err = r.getUint64(); err != nil {
			return m, err
		}
		m.Segments[i] = s
	}
	if err := r.checkDone(); err != nil {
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
	mu          sync.Mutex
	closed      bool
	id          uint64
	partID      partition.PartitionID
	snapSeq     partition.PartitionSeq
	epoch       partition.OwnershipEpoch
	lastAccess  time.Duration
	pebbleSnap  *pebblepool.PartitionSnapshot
	memSnap     *pebblepool.MemPartitionSnapshot
	coldLog     *coldlog.Store
	movePin     *coldlog.MovePin
	ckptData    []byte
	manifest    qPartSnapManifest
	manifestRaw []byte
}

func (s *qPartSnapReadSession) closeLocked() {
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

type qPartSnapInstallKey struct {
	partID partition.PartitionID
	snapID uint64
}

type qPartSnapCompletedRecord struct {
	epoch           partition.OwnershipEpoch
	snapSeq         partition.PartitionSeq
	targetGen       uint64
	incarnation     uint64
	digest          uint64
	coldLogDigest   uint64
	lastChunk       partSnapChunkMeta
	finalChunkIndex uint64
	lastAccess      time.Duration
}

type qPartSnapInstallBuffer struct {
	partID         partition.PartitionID
	epoch          partition.OwnershipEpoch
	targetGen      uint64
	nextChunkIndex uint64
	chunkIndexed   bool
	lastAccess     time.Duration
	inUse          bool

	hasManifest     bool
	manifest        qPartSnapManifest
	manifestSegByID map[uint64]qPartSnapSegMeta

	ckptBuf      []byte
	ckptReceived uint64

	importer      *pebblepool.PartitionImporter
	memImporter   *pebblepool.MemPartitionImporter
	pebbleDigest  partSnapDigestState
	pebbleLastKey []byte
	pebbleBytes   uint64
	pebbleCount   uint64

	stageFS          sys.FileStore
	stageDir         string
	coldInstallStore *coldlog.Store
	activeSegID      uint64
	activeSegWriter  *coldlog.ImportSegmentWriter
	completedSegs    map[uint64]coldlog.SegmentInfo

	hasLastChunk      bool
	lastChunkFirstKey []byte
	lastChunkLastKey  []byte
	lastChunkCount    uint64
	lastChunkHash     uint64
}

func (buf *qPartSnapInstallBuffer) abort() {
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

func abortQPartSnapInstallBuffers(bufs []*qPartSnapInstallBuffer) {
	for _, b := range bufs {
		b.abort()
	}
}

func (buf *qPartSnapInstallBuffer) matchesLastChunk(entries []PartSnapEntry) bool {
	if len(entries) == 0 {
		return !buf.hasLastChunk
	}
	if !buf.hasLastChunk || buf.lastChunkCount != uint64(len(entries)) {
		return false
	}
	if !bytes.Equal(buf.lastChunkFirstKey, entries[0].Key) ||
		!bytes.Equal(buf.lastChunkLastKey, entries[len(entries)-1].Key) {
		return false
	}
	return buf.lastChunkHash == computePartSnapChunkDigest(entries)
}

func (buf *qPartSnapInstallBuffer) checkChunkIndex(req PartSnapInstallReq) (isDuplicate bool, err error) {
	if !buf.chunkIndexed && req.ChunkIndex == 0 {
		if buf.nextChunkIndex >= 1 && buf.matchesLastChunk(req.Entries) {
			return true, nil
		}
		return false, nil
	}
	if req.ChunkIndex == buf.nextChunkIndex {
		return false, nil
	}
	if buf.nextChunkIndex > 0 && req.ChunkIndex == buf.nextChunkIndex-1 {
		if buf.matchesLastChunk(req.Entries) {
			return true, nil
		}
		return false, fmt.Errorf("%w: snapshot chunk %d retry payload mismatch", ErrCatchupAborted, req.ChunkIndex)
	}
	return false, fmt.Errorf("%w: out-of-order snapshot chunk %d (want %d)", ErrCatchupAborted, req.ChunkIndex, buf.nextChunkIndex)
}

func (g *QueueGroup) clearPartSnapInstallsForPartitionLocked(partID partition.PartitionID) []*qPartSnapInstallBuffer {
	var aborted []*qPartSnapInstallBuffer
	for k, b := range g.partSnapInstalls {
		if k.partID == partID {
			delete(g.partSnapInstalls, k)
			aborted = append(aborted, b)
		}
	}
	for k := range g.partSnapCompleted {
		if k.partID == partID {
			delete(g.partSnapCompleted, k)
		}
	}
	return aborted
}

// clearPartSnapInstallsBelowEpochLocked detaches the installs that a reclaim
// makes stale.  an install at belowEpoch or later belongs to the partition's
// next stay in this group, and removing it stops that move.  a buffer in use is
// not returned, because its installer still writes to it and aborts it.
func (g *QueueGroup) clearPartSnapInstallsBelowEpochLocked(partID partition.PartitionID, belowEpoch partition.OwnershipEpoch) []*qPartSnapInstallBuffer {
	var aborted []*qPartSnapInstallBuffer
	for k, b := range g.partSnapInstalls {
		if k.partID != partID || b.epoch >= belowEpoch {
			continue
		}
		delete(g.partSnapInstalls, k)
		if !b.inUse {
			aborted = append(aborted, b)
		}
	}
	for k, c := range g.partSnapCompleted {
		if k.partID == partID && c.epoch < belowEpoch {
			delete(g.partSnapCompleted, k)
		}
	}
	return aborted
}

func (g *QueueGroup) detachOtherPartSnapInstallsForPartitionLocked(partID partition.PartitionID, keepSnapID uint64) []*qPartSnapInstallBuffer {
	var aborted []*qPartSnapInstallBuffer
	for k, b := range g.partSnapInstalls {
		if k.partID == partID && k.snapID != keepSnapID && !b.inUse {
			delete(g.partSnapInstalls, k)
			aborted = append(aborted, b)
		}
	}
	return aborted
}

func (g *QueueGroup) detachPartSnapReadsForPartitionLocked(partID partition.PartitionID) []*qPartSnapReadSession {
	var detached []*qPartSnapReadSession
	for id, s := range g.partSnapReads {
		if s.partID == partID {
			delete(g.partSnapReads, id)
			detached = append(detached, s)
		}
	}
	return detached
}

func (g *QueueGroup) evictExpiredPartSnapReadsLocked(now time.Duration) []*qPartSnapReadSession {
	var evicted []*qPartSnapReadSession
	for id, s := range g.partSnapReads {
		if now-s.lastAccess >= partSnapSessionIdleTTL {
			delete(g.partSnapReads, id)
			evicted = append(evicted, s)
		}
	}
	return evicted
}

func (g *QueueGroup) evictExpiredPartSnapInstallsLocked(now time.Duration) []*qPartSnapInstallBuffer {
	var evicted []*qPartSnapInstallBuffer
	for k, b := range g.partSnapInstalls {
		if !b.inUse && now-b.lastAccess >= partSnapSessionIdleTTL {
			delete(g.partSnapInstalls, k)
			evicted = append(evicted, b)
		}
	}
	for k, c := range g.partSnapCompleted {
		if now-c.lastAccess >= partSnapSessionIdleTTL {
			delete(g.partSnapCompleted, k)
		}
	}
	return evicted
}

func (g *QueueGroup) effectiveStagingGen(partID partition.PartitionID, part *queueGroupPartition) uint64 {
	var gen uint64
	if part != nil {
		part.mu.RLock()
		if !part.reclaimed {
			gen = part.stagingTargetGen
		}
		part.mu.RUnlock()
	}
	g.partMigMu.Lock()
	if mgen := g.partStagingGen[partID]; mgen > gen {
		gen = mgen
	}
	g.partMigMu.Unlock()
	return gen
}

func (g *QueueGroup) advanceStagingGen(partID partition.PartitionID, part *queueGroupPartition, gen uint64, clearBuffers bool) {
	if gen == 0 {
		return
	}
	var aborted []*qPartSnapInstallBuffer
	g.partMigMu.Lock()
	if g.partStagingGen == nil {
		g.partStagingGen = make(map[partition.PartitionID]uint64)
	}
	if gen > g.partStagingGen[partID] {
		g.partStagingGen[partID] = gen
		if clearBuffers {
			aborted = g.clearPartSnapInstallsForPartitionLocked(partID)
		}
	}
	g.partMigMu.Unlock()
	abortQPartSnapInstallBuffers(aborted)
	if part != nil {
		part.mu.Lock()
		if !part.reclaimed && gen > part.stagingTargetGen {
			part.stagingTargetGen = gen
		}
		part.mu.Unlock()
	}
}

// hasExpiredMigrationSessions reports whether any live-move snapshot read
// session or staging install buffer has exceeded its idle TTL.
func (g *QueueGroup) hasExpiredMigrationSessions() bool {
	now := g.clock.MonoNow()
	g.partMigMu.Lock()
	defer g.partMigMu.Unlock()
	for _, s := range g.partSnapReads {
		if now-s.lastAccess >= partSnapSessionIdleTTL {
			return true
		}
	}
	for _, b := range g.partSnapInstalls {
		if !b.inUse && now-b.lastAccess >= partSnapSessionIdleTTL {
			return true
		}
	}
	for _, c := range g.partSnapCompleted {
		if now-c.lastAccess >= partSnapSessionIdleTTL {
			return true
		}
	}
	return false
}

// EvictExpiredMigrationSessions closes any idle live-move snapshot read
// sessions and aborts any expired staging install buffers to release movePins
// and staging resources promptly.
func (g *QueueGroup) EvictExpiredMigrationSessions() {
	now := g.clock.MonoNow()
	g.partMigMu.Lock()
	evictedReads := g.evictExpiredPartSnapReadsLocked(now)
	evictedInstalls := g.evictExpiredPartSnapInstallsLocked(now)
	g.partMigMu.Unlock()
	for _, s := range evictedReads {
		s.closeLocked()
	}
	abortQPartSnapInstallBuffers(evictedInstalls)
}

// ClosePartitionSnapshotSession closes and removes an active partition snapshot
// read session, releasing its Pebble snapshot and coldlog movePins.
func (g *QueueGroup) ClosePartitionSnapshotSession(snapID uint64) {
	if snapID == 0 {
		return
	}
	g.partMigMu.Lock()
	sess := g.partSnapReads[snapID]
	if sess != nil {
		delete(g.partSnapReads, snapID)
	}
	g.partMigMu.Unlock()
	if sess != nil {
		sess.closeLocked()
	}
}

func isExactItemCanceled(
	queueID, groupIDHash, enqueueSeq uint64,
	flags uint16,
	bulkCancels, groupCancels map[uint64]uint64,
) bool {
	if bulkSeq, ok := bulkCancels[queueID]; ok && enqueueSeq <= bulkSeq {
		return true
	}
	if flags&stqueue.ItemFlagFinalize != 0 {
		return false
	}
	if groupIDHash != 0 {
		if grpSeq, ok := groupCancels[groupIDHash]; ok && enqueueSeq <= grpSeq {
			return true
		}
	}
	return false
}

// scanPartSnapForMove scans an immutable partition snapshot strictly off
// WithEngine and PauseAndDrainApply, decoding 0x7C|0x02 and 0x7C|0x03 cancel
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
	groupCancels := make(map[uint64]uint64)
	liveSegSet = make(map[uint64]struct{})
	canceledSegSet = make(map[uint64]struct{})

	cancelLow := []byte{coldstore.FamilyMeta, coldstore.MetaSubtypeGroupCancel}
	cancelUp := []byte{coldstore.FamilyMeta, coldstore.MetaSubtypeStoreMeta}

	recordCancel := func(lk, v []byte) error {
		if len(lk) < 2 || lk[0] != coldstore.FamilyMeta {
			return nil
		}
		switch lk[1] {
		case coldstore.MetaSubtypeGroupCancel:
			gHash, kerr := coldstore.DecodeGroupCancelKey(lk)
			if kerr != nil {
				return kerr
			}
			seq, verr := coldstore.DecodeCancelVal(v)
			if verr != nil {
				return verr
			}
			if seq > groupCancels[gHash] {
				groupCancels[gHash] = seq
			}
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
		}
		return nil
	}

	recordEntry := func(lk, v []byte) error {
		pebbleBytes += uint64(len(lk) + len(v))
		pebbleCount++
		if len(lk) > 0 && lk[0] == coldstore.FamilyExactItem {
			qID, _, enqSeq, kerr := coldstore.DecodeExactItemKey(lk)
			if kerr != nil {
				return kerr
			}
			ev, verr := coldstore.DecodeExactItemVal(v)
			if verr != nil {
				return verr
			}
			if ev.Ref.SegmentID != 0 {
				if isExactItemCanceled(qID, ev.GroupIDHash, enqSeq, ev.Flags, bulkCancels, groupCancels) {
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
// outbox 0x50..0x55 and coldstore 0x79..0x7C keys), and byte-for-byte sealed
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
	if g.rt.Fenced() {
		return PartSnapReadResp{}, engine.ErrFenced
	}
	if err := g.rt.UnhealthyError(); err != nil {
		return PartSnapReadResp{}, err
	}

	if req.CloseOnly {
		g.partMigMu.Lock()
		var closed []*qPartSnapReadSession
		if req.SnapID != 0 {
			if s := g.partSnapReads[req.SnapID]; s != nil && s.partID == req.PartitionID &&
				(!req.OwnershipEpoch.Valid() || s.epoch == req.OwnershipEpoch) {
				delete(g.partSnapReads, req.SnapID)
				closed = append(closed, s)
			}
		} else {
			for id, s := range g.partSnapReads {
				if s.partID == req.PartitionID &&
					(!req.OwnershipEpoch.Valid() || s.epoch == req.OwnershipEpoch) {
					delete(g.partSnapReads, id)
					closed = append(closed, s)
				}
			}
		}
		g.partMigMu.Unlock()
		for _, s := range closed {
			s.closeLocked()
		}
		return PartSnapReadResp{
			SnapID:         req.SnapID,
			OwnershipEpoch: req.OwnershipEpoch,
			Done:           true,
		}, nil
	}

	if !req.OwnershipEpoch.Valid() {
		return PartSnapReadResp{}, partition.ErrInvalidOwnershipEpoch
	}

	part := g.partition(req.PartitionID)
	if part == nil {
		return PartSnapReadResp{}, ErrPartNotFound
	}
	part.mu.RLock()
	if part.reclaimed || part.reclaimFencing {
		part.mu.RUnlock()
		return PartSnapReadResp{}, ErrPartReclaimed
	}
	localEpoch := part.localEpoch
	part.mu.RUnlock()

	if err := mapPartEpochErr(partition.ValidateOwner(req.OwnershipEpoch, localEpoch)); err != nil {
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

		g.partMigMu.Lock()
		evicted := g.evictExpiredPartSnapReadsLocked(now)
		evicted = append(evicted, g.detachPartSnapReadsForPartitionLocked(req.PartitionID)...)
		atCap := len(g.partSnapReads) >= maxPartSnapReadSessions
		g.partMigMu.Unlock()
		for _, es := range evicted {
			es.closeLocked()
		}
		if atCap {
			return PartSnapReadResp{}, fmt.Errorf("%w: too many active partition snapshot sessions", ErrCatchupAborted)
		}

		// Pre-flush checkpoint, pending coldstore SSTs, and active coldlog
		// segments off PauseAndDrainApply so the paused cut only flushes any
		// incremental writes that arrived since pre-flush.
		if err := g.rt.WithEngine(func(shard.Engine) error {
			if g.rt.Closed() {
				return engine.ErrEngineClosed
			}
			if g.rt.Wiping() || g.rt.Installing() {
				return ErrNeedCatchup
			}
			p := g.partition(req.PartitionID)
			if p == nil || p.retired.Load() || p.qv2 == nil || p.coldLog == nil {
				return ErrPartNotFound
			}
			p.mu.RLock()
			if p.reclaimed || p.reclaimFencing {
				p.mu.RUnlock()
				return ErrPartReclaimed
			}
			if err := mapPartEpochErr(partition.ValidateOwner(req.OwnershipEpoch, p.localEpoch)); err != nil {
				p.mu.RUnlock()
				return err
			}
			p.mu.RUnlock()

			p.gcMu.Lock()
			defer p.gcMu.Unlock()
			if p.retired.Load() || p.qv2 == nil || p.coldLog == nil {
				return ErrPartNotFound
			}
			if _, err := p.qv2.Checkpoint(ctx); err != nil {
				return g.observeColdErr(err)
			}
			if p.coldStore != nil {
				if _, err := p.coldStore.FlushPendingSST(ctx); err != nil {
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
			partID:     req.PartitionID,
			epoch:      localEpoch,
			lastAccess: now,
		}
		sessionRegistered := false
		defer func() {
			if !sessionRegistered {
				s.closeLocked()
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
			g.snapImportMu.RLock()
			defer g.snapImportMu.RUnlock()

			g.rt.PauseAndDrainApply()
			defer g.rt.ResumeApply()

			if g.rt.Closed() {
				return engine.ErrEngineClosed
			}
			if g.rt.Wiping() || g.rt.Installing() {
				return ErrNeedCatchup
			}
			p := g.partition(req.PartitionID)
			if p == nil || p.retired.Load() || p.qv2 == nil || p.coldLog == nil {
				return ErrPartNotFound
			}
			p.mu.RLock()
			if p.reclaimed || p.reclaimFencing {
				p.mu.RUnlock()
				return ErrPartReclaimed
			}
			if err := mapPartEpochErr(partition.ValidateOwner(req.OwnershipEpoch, p.localEpoch)); err != nil {
				p.mu.RUnlock()
				return err
			}
			p.mu.RUnlock()

			p.gcMu.Lock()
			defer p.gcMu.Unlock()

			if p.retired.Load() || p.qv2 == nil || p.coldLog == nil {
				return ErrPartNotFound
			}
			ckptInfo, err := p.qv2.Checkpoint(ctx)
			if err != nil {
				return g.observeColdErr(err)
			}
			// Always read the current checkpoint payload inside the paused cut
			// rather than reusing pre-flush bytes so non-WAL checkpoint updates
			// (such as arena spills at the same CheckpointSeq) stay consistent
			// with the Pebble snapshot cut.
			ckptData, err = readQueuePartCheckpointData(p, ckptInfo)
			if err != nil {
				return g.observeColdErr(err)
			}
			if p.coldStore != nil {
				if _, err := p.coldStore.FlushPendingSST(ctx); err != nil {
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
		var replaced []*qPartSnapReadSession
		regErr := g.rt.WithEngine(func(shard.Engine) error {
			g.partMigMu.Lock()
			if g.rt.Closed() {
				g.partMigMu.Unlock()
				return engine.ErrEngineClosed
			}
			if g.rt.Fenced() {
				g.partMigMu.Unlock()
				return engine.ErrFenced
			}
			if g.Role() != queuev2.RolePrimary {
				g.partMigMu.Unlock()
				return ErrNotPrimary
			}
			if g.rt.Wiping() || g.rt.Installing() {
				g.partMigMu.Unlock()
				return ErrNeedCatchup
			}
			curPart := g.partition(req.PartitionID)
			if curPart == nil || curPart != partRef || curPart.retired.Load() {
				g.partMigMu.Unlock()
				return ErrPartNotFound
			}
			curPart.mu.RLock()
			if curPart.reclaimed || curPart.reclaimFencing {
				curPart.mu.RUnlock()
				g.partMigMu.Unlock()
				return ErrPartReclaimed
			}
			if err := mapPartEpochErr(partition.ValidateOwner(req.OwnershipEpoch, curPart.localEpoch)); err != nil {
				curPart.mu.RUnlock()
				g.partMigMu.Unlock()
				return err
			}
			curPart.mu.RUnlock()

			replaced = g.detachPartSnapReadsForPartitionLocked(req.PartitionID)
			if len(g.partSnapReads) >= maxPartSnapReadSessions {
				g.partMigMu.Unlock()
				return fmt.Errorf("%w: too many active partition snapshot sessions", ErrCatchupAborted)
			}
			g.nextPartSnapID++
			termPrefix := (g.rt.Term() & 0xFFFF) << 48
			saltPrefix := (g.snapIDSalt & 0xFFFF) << 32
			seqPart := g.nextPartSnapID & 0xFFFFFFFF
			if seqPart == 0 {
				g.nextPartSnapID++
				seqPart = g.nextPartSnapID & 0xFFFFFFFF
			}
			s.id = termPrefix | saltPrefix | seqPart
			if s.id == 0 {
				s.id = 1
			}
			s.lastAccess = g.clock.MonoNow()
			if g.partSnapReads == nil {
				g.partSnapReads = make(map[uint64]*qPartSnapReadSession)
			}
			g.partSnapReads[s.id] = s
			sessionRegistered = true
			g.partMigMu.Unlock()
			return nil
		})
		for _, rs := range replaced {
			rs.closeLocked()
		}
		if regErr != nil {
			return PartSnapReadResp{}, mapQueueGroupErr(regErr)
		}
		sess = s
		isNewSession = true
	} else {
		g.partMigMu.Lock()
		evicted := g.evictExpiredPartSnapReadsLocked(now)
		sess = g.partSnapReads[req.SnapID]
		if sess != nil {
			sess.lastAccess = now
		}
		g.partMigMu.Unlock()
		for _, es := range evicted {
			es.closeLocked()
		}
		if sess == nil || sess.partID != req.PartitionID {
			return PartSnapReadResp{}, fmt.Errorf("%w: partition snapshot session %d not found", ErrCatchupAborted, req.SnapID)
		}
		if sess.epoch != req.OwnershipEpoch {
			return PartSnapReadResp{}, ErrPartStaleEpoch
		}
	}

	returnOK := false
	if isNewSession {
		defer func() {
			if returnOK {
				return
			}
			g.partMigMu.Lock()
			if g.partSnapReads[sess.id] == sess {
				delete(g.partSnapReads, sess.id)
			}
			g.partMigMu.Unlock()
			sess.closeLocked()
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
			return fmt.Errorf("%w: partition snapshot session %d closed", ErrCatchupAborted, sess.id)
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
	g.partMigMu.Lock()
	if g.partSnapReads[sess.id] == sess {
		sess.lastAccess = g.clock.MonoNow()
	}
	g.partMigMu.Unlock()

	returnOK = true
	return PartSnapReadResp{
		SnapID:         sess.id,
		SnapSeq:        sess.snapSeq,
		OwnershipEpoch: sess.epoch,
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
	if req.ExpectedEpoch < g.reclaimedBelowFor(req.PartitionID) {
		return nil, 0, ErrPartReclaimed
	}
	if req.ExpectedEpoch < g.cpKnownEpochFor(req.PartitionID) {
		return nil, 0, ErrPartStaleEpoch
	}
	if g.cpActivatedEpochFor(req.PartitionID) >= req.ExpectedEpoch {
		return nil, 0, ErrPartStaleEpoch
	}
	var existingGen uint64
	existing := g.partition(req.PartitionID)
	if existing != nil {
		existing.mu.RLock()
		localEpoch := existing.localEpoch
		active := existing.active
		frozen := existing.frozen
		freezeFencing := existing.freezeFencing
		reclaimed := existing.reclaimed
		cpActivatedEpoch := existing.cpActivatedEpoch
		committedSeq := existing.committedSeq
		lastStaged := existing.lastStagedPartSeq
		if !reclaimed {
			existingGen = existing.stagingTargetGen
		}
		existing.mu.RUnlock()
		if !reclaimed {
			if localEpoch > req.ExpectedEpoch ||
				active ||
				frozen ||
				freezeFencing ||
				(localEpoch.Valid() && cpActivatedEpoch >= localEpoch) {
				return nil, 0, ErrPartStaleEpoch
			}
			if localEpoch == req.ExpectedEpoch {
				curSeq := max(committedSeq, lastStaged)
				if req.SnapSeq < curSeq {
					return nil, 0, ErrPartStaleEpoch
				}
			}
		}
	}
	return existing, existingGen, nil
}

func (g *QueueGroup) hasPendingApplyForPartition(partID partition.PartitionID) bool {
	g.applyQMu.Lock()
	defer g.applyQMu.Unlock()
	for i := range g.applyQueue {
		ent := &g.applyQueue[i]
		if !ent.skip && ent.partID == partID {
			return true
		}
	}
	return false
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

	migMu := g.migMuFor(req.PartitionID)
	migMu.Lock()
	defer migMu.Unlock()

	existing, existingGen, err := g.validateSnapInstallEligibility(req)
	if err != nil {
		return PartSnapInstallResp{}, err
	}

	key := qPartSnapInstallKey{partID: req.PartitionID, snapID: req.SnapID}
	now := g.clock.MonoNow()

	var (
		preCompleted    qPartSnapCompletedRecord
		hasPreCompleted bool
		preAborted      []*qPartSnapInstallBuffer
		preErr          error
	)
	g.partMigMu.Lock()
	preAborted = g.evictExpiredPartSnapInstallsLocked(now)
	curGen := max(g.partStagingGen[req.PartitionID], existingGen)
	if req.TargetGen > 0 && req.TargetGen < curGen {
		preErr = ErrPartStaleEpoch
	}
	if preErr == nil && req.Final && (req.TargetGen == 0 || req.TargetGen <= curGen) {
		if comp, ok := g.partSnapCompleted[key]; ok {
			if comp.epoch == req.ExpectedEpoch &&
				comp.snapSeq == req.SnapSeq &&
				(req.TargetGen == 0 || comp.targetGen == 0 || comp.targetGen == req.TargetGen) &&
				(comp.finalChunkIndex == 0 || req.ChunkIndex == comp.finalChunkIndex) &&
				comp.lastChunk.matches(req.Entries) {
				preCompleted = comp
				hasPreCompleted = true
			}
		}
	}
	if preErr == nil && !hasPreCompleted {
		if req.TargetGen > curGen {
			if req.ChunkIndex > 0 {
				preErr = fmt.Errorf("%w: non-zero snapshot chunk %d without staging buffer", ErrCatchupAborted, req.ChunkIndex)
			}
		} else if buf := g.partSnapInstalls[key]; buf != nil {
			if buf.epoch != req.ExpectedEpoch || (req.TargetGen > 0 && buf.targetGen != 0 && buf.targetGen != req.TargetGen) {
				delete(g.partSnapInstalls, key)
				preAborted = append(preAborted, buf)
				preErr = ErrPartStaleEpoch
			} else if _, idxErr := buf.checkChunkIndex(req); idxErr != nil {
				delete(g.partSnapInstalls, key)
				preAborted = append(preAborted, buf)
				preErr = idxErr
			}
		} else if req.ChunkIndex > 0 {
			preErr = fmt.Errorf("%w: non-zero snapshot chunk %d without staging buffer", ErrCatchupAborted, req.ChunkIndex)
		}
	}
	g.partMigMu.Unlock()
	abortQPartSnapInstallBuffers(preAborted)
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
				m.SnapDigest == preCompleted.digest {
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
				p.mu.RLock()
				alreadyCommitted := p.snapInstalled && p.snapEpoch == req.ExpectedEpoch && p.snapSeq == req.SnapSeq
				p.mu.RUnlock()
				if alreadyCommitted {
					return PartSnapInstallResp{DurableSeq: req.SnapSeq, SnapInstalled: true}, nil
				}
			}
			effGen := max(curGen, max(req.TargetGen, preCompleted.targetGen))
			if _, err := g.stageAndCommitControlOp(ctx, req.PartitionID, req.ExpectedEpoch, req.SnapSeq, qPartControlOp{
				op:            qPartOpSnapInstall,
				snapSeq:       req.SnapSeq,
				snapEpoch:     req.ExpectedEpoch,
				incarnation:   preCompleted.incarnation,
				targetGen:     effGen,
				snapDigest:    preCompleted.digest,
				coldLogDigest: preCompleted.coldLogDigest,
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

	var (
		effGen            uint64
		updateExistingGen bool
		buf               *qPartSnapInstallBuffer
		toAbort           []*qPartSnapInstallBuffer
		lookupErr         error
		isDuplicateChunk  bool
		lastChunkMeta     = makePartSnapChunkMeta(req.Entries)
	)
	g.partMigMu.Lock()
	toAbort = g.evictExpiredPartSnapInstallsLocked(now)
	if g.partSnapInstalls == nil {
		g.partSnapInstalls = make(map[qPartSnapInstallKey]*qPartSnapInstallBuffer)
	}
	if g.partStagingGen == nil {
		g.partStagingGen = make(map[partition.PartitionID]uint64)
	}
	curGen = max(g.partStagingGen[req.PartitionID], existingGen)
	if req.TargetGen > 0 {
		if req.TargetGen < curGen {
			lookupErr = ErrPartStaleEpoch
		} else if req.TargetGen > curGen {
			if req.ChunkIndex > 0 {
				lookupErr = fmt.Errorf("%w: non-zero snapshot chunk %d without staging buffer", ErrCatchupAborted, req.ChunkIndex)
			} else {
				toAbort = append(toAbort, g.clearPartSnapInstallsForPartitionLocked(req.PartitionID)...)
				g.partStagingGen[req.PartitionID] = req.TargetGen
				curGen = req.TargetGen
				updateExistingGen = true
			}
		}
	}
	if lookupErr == nil {
		buf = g.partSnapInstalls[key]
		if buf != nil {
			if buf.epoch != req.ExpectedEpoch || (req.TargetGen > 0 && buf.targetGen != 0 && buf.targetGen != req.TargetGen) {
				delete(g.partSnapInstalls, key)
				toAbort = append(toAbort, buf)
				buf = nil
				lookupErr = ErrPartStaleEpoch
			} else if isDup, idxErr := buf.checkChunkIndex(req); idxErr != nil {
				delete(g.partSnapInstalls, key)
				toAbort = append(toAbort, buf)
				buf = nil
				lookupErr = idxErr
			} else {
				isDuplicateChunk = isDup
				if req.TargetGen > buf.targetGen {
					buf.targetGen = req.TargetGen
				}
				buf.lastAccess = now
				buf.inUse = true
				effGen = max(curGen, max(req.TargetGen, buf.targetGen))
			}
		} else if req.ChunkIndex > 0 {
			lookupErr = fmt.Errorf("%w: non-zero snapshot chunk %d without staging buffer", ErrCatchupAborted, req.ChunkIndex)
		} else {
			toAbort = append(toAbort, g.detachOtherPartSnapInstallsForPartitionLocked(req.PartitionID, req.SnapID)...)
			effGen = max(curGen, req.TargetGen)
		}
	}
	g.partMigMu.Unlock()
	abortQPartSnapInstallBuffers(toAbort)
	if lookupErr != nil {
		return PartSnapInstallResp{}, lookupErr
	}

	if buf == nil {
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
				partID:           req.PartitionID,
				epoch:            req.ExpectedEpoch,
				targetGen:        req.TargetGen,
				lastAccess:       now,
				inUse:            true,
				importer:         pebImp,
				memImporter:      memImp,
				pebbleDigest:     newPartSnapDigestState(),
				stageFS:          stageFS,
				stageDir:         stageDir,
				coldInstallStore: coldStore,
				completedSegs:    make(map[uint64]coldlog.SegmentInfo),
			}
			g.partMigMu.Lock()
			if g.rt.Closed() || g.rt.Wiping() || g.rt.Installing() {
				closed := g.rt.Closed()
				g.partMigMu.Unlock()
				cand.abort()
				if closed {
					return engine.ErrEngineClosed
				}
				return ErrNeedCatchup
			}
			if g.partSnapInstalls == nil {
				g.partSnapInstalls = make(map[qPartSnapInstallKey]*qPartSnapInstallBuffer)
			}
			g.partSnapInstalls[key] = cand
			g.partMigMu.Unlock()
			createdBuf = cand
			return nil
		})
		if impErr != nil {
			return PartSnapInstallResp{}, mapQueueGroupErr(impErr)
		}
		buf = createdBuf
	}

	detachAndAbortBuf := func() {
		g.partMigMu.Lock()
		if g.partSnapInstalls[key] == buf {
			delete(g.partSnapInstalls, key)
		}
		g.partMigMu.Unlock()
		buf.abort()
	}

	mutatingBuf := false
	defer func() {
		if mutatingBuf {
			detachAndAbortBuf()
		}
		g.partMigMu.Lock()
		buf.inUse = false
		buf.lastAccess = g.clock.MonoNow()
		detached := g.partSnapInstalls[key] != buf
		g.partMigMu.Unlock()
		if detached {
			// a reclaim or a group reset does not abort a buffer in use.
			// its staging files and importer pins leak without this abort.
			buf.abort()
		}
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
				buf.pebbleDigest.add(lk, lv)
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

		if len(req.Entries) > 0 {
			buf.hasLastChunk = true
			buf.lastChunkFirstKey = bytes.Clone(req.Entries[0].Key)
			buf.lastChunkLastKey = bytes.Clone(req.Entries[len(req.Entries)-1].Key)
			buf.lastChunkCount = uint64(len(req.Entries))
			buf.lastChunkHash = lastChunkMeta.digest
		} else {
			buf.hasLastChunk = false
			buf.lastChunkFirstKey = nil
			buf.lastChunkLastKey = nil
			buf.lastChunkCount = 0
			buf.lastChunkHash = 0
		}
		if req.ChunkIndex > 0 {
			buf.chunkIndexed = true
		}
		buf.nextChunkIndex++
		mutatingBuf = false
	}

	if !req.Final {
		if updateExistingGen && existing != nil {
			existing.mu.Lock()
			if !existing.reclaimed && effGen > existing.stagingTargetGen {
				existing.stagingTargetGen = effGen
			}
			existing.mu.Unlock()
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
		return PartSnapInstallResp{}, fmt.Errorf("%w: checkpoint crc mismatch", queuev2.ErrCorruptCheckpoint)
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
	pebDigest := buf.pebbleDigest.finalize()
	snapDigest := partSnapFNVWriteUint64(partSnapFNVWriteUint64(partSnapFNVWriteUint32(partSnapFNVOffset64, buf.manifest.CheckpointCRC32C), pebDigest), coldLogDigest)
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
		g.snapImportMu.Lock()
		defer g.snapImportMu.Unlock()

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
		if _, _, eligErr := g.validateSnapInstallEligibility(req); eligErr != nil {
			return eligErr
		}
		if g.hasPendingApplyForPartition(req.PartitionID) {
			return ErrNeedCatchup
		}
		if err := ctx.Err(); err != nil {
			return contextCauseOrErr(ctx)
		}
		g.partMigMu.Lock()
		attached := g.partSnapInstalls[key] == buf
		g.partMigMu.Unlock()
		if !attached {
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

		if err := writeQueueCheckpointAtomic(buf.stageFS, queuev2.DefaultCheckpointFile, buf.ckptBuf); err != nil {
			return err
		}
		if err := writeQGroupCkptMeta(buf.stageFS, 0, req.SnapSeq, coldLogDigest); err != nil {
			return err
		}

		// 2. Detach and close any previous non-active staging partition before
		// swapping the finalized coldlog directory/FS into the live location.
		g.mu.Lock()
		oldPart := g.partitions[req.PartitionID]
		if oldPart != nil {
			delete(g.partitions, req.PartitionID)
		}
		g.mu.Unlock()
		if oldPart != nil {
			oldPart.closeHandles()
		}

		if err := g.swapStagedPartColdLogFS(req.PartitionID, req.SnapID, buf.stageFS, buf.stageDir); err != nil {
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
			ReclaimedBelowEpoch: uint64(g.reclaimedBelowFor(req.PartitionID)),
			StagingTargetGen:    effGen,
			SnapDigest:          snapDigest,
		}
		finishCtx := context.WithoutCancel(ctx)
		var impErr error
		if buf.importer != nil {
			stats, impErr = buf.importer.Finish(finishCtx, meta, pebblepool.ImportOptions{})
		} else if buf.memImporter != nil {
			stats, impErr = buf.memImporter.Finish(finishCtx, meta, pebblepool.ImportOptions{})
			if impErr == nil && g.memDB != nil && g.metaFS != nil {
				if ferr := g.memDB.FlushContext(finishCtx); ferr != nil {
					impErr = ferr
				} else if perr := g.persistMemGroupSnap(finishCtx, g.appliedGroupLSN.Load()); perr != nil {
					impErr = perr
				}
			}
		} else {
			return engine.ErrEngineClosed
		}
		if impErr != nil {
			return impErr
		}

		var openErr error
		reopened, openErr = g.reopenPartitionAfterImport(finishCtx, req.PartitionID, req.ExpectedEpoch, req.SnapSeq, effGen, snapDigest, coldLogDigest, false)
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
		reopened.mu.Lock()
		if effGen > reopened.stagingTargetGen {
			reopened.stagingTargetGen = effGen
		}
		reopened.mu.Unlock()
	}

	g.partMigMu.Lock()
	if g.partSnapInstalls[key] == buf {
		delete(g.partSnapInstalls, key)
	}
	if g.partSnapCompleted == nil {
		g.partSnapCompleted = make(map[qPartSnapInstallKey]qPartSnapCompletedRecord)
	}
	g.partSnapCompleted[key] = qPartSnapCompletedRecord{
		epoch:           req.ExpectedEpoch,
		snapSeq:         req.SnapSeq,
		targetGen:       effGen,
		incarnation:     stats.Incarnation,
		digest:          snapDigest,
		coldLogDigest:   coldLogDigest,
		lastChunk:       lastChunkMeta,
		finalChunkIndex: req.ChunkIndex,
		lastAccess:      g.clock.MonoNow(),
	}
	g.partMigMu.Unlock()
	mutatingBuf = false

	if !commitWAL {
		return PartSnapInstallResp{DurableSeq: 0, SnapInstalled: false}, nil
	}

	if _, err := g.stageAndCommitControlOp(ctx, req.PartitionID, req.ExpectedEpoch, req.SnapSeq, qPartControlOp{
		op:            qPartOpSnapInstall,
		snapSeq:       req.SnapSeq,
		snapEpoch:     req.ExpectedEpoch,
		incarnation:   stats.Incarnation,
		targetGen:     effGen,
		snapDigest:    snapDigest,
		coldLogDigest: coldLogDigest,
	}); err != nil {
		return PartSnapInstallResp{}, err
	}

	return PartSnapInstallResp{
		DurableSeq:    req.SnapSeq,
		SnapInstalled: true,
	}, nil
}

func (g *QueueGroup) swapStagedPartColdLogFS(partID partition.PartitionID, snapID uint64, stageFS sys.FileStore, stageDir string) error {
	if stageDir != "" && g.cfg.ColdLogDir != "" && g.cfg.ColdLogFSFactory == nil {
		liveDir := g.partColdLogDir(partID)
		oldDir := filepath.Join(g.cfg.ColdLogDir, fmt.Sprintf("part-%d.old-%d", partID, snapID))
		_ = os.RemoveAll(oldDir)
		hadOld := false
		if _, err := os.Stat(liveDir); err == nil {
			if rerr := os.Rename(liveDir, oldDir); rerr != nil {
				return rerr
			}
			hadOld = true
		}
		if err := os.Rename(stageDir, liveDir); err != nil {
			if hadOld {
				_ = os.Rename(oldDir, liveDir)
			}
			return err
		}
		dirFD, derr := os.Open(g.cfg.ColdLogDir)
		if derr != nil {
			return derr
		}
		syncErr := dirFD.Sync()
		closeErr := dirFD.Close()
		if syncErr != nil {
			return syncErr
		}
		if closeErr != nil {
			return closeErr
		}
		if hadOld {
			_ = os.RemoveAll(oldDir)
		}
		g.noteKnownColdLogPart(partID)
		return nil
	}
	liveFS, err := g.openPartColdLogFS(partID)
	if err != nil {
		return err
	}
	if oldNames, lerr := liveFS.List(); lerr == nil {
		for _, n := range oldNames {
			_ = liveFS.Remove(n)
		}
	}
	names, err := stageFS.List()
	if err != nil {
		return err
	}
	const copyBufSize = 64 << 10
	copyBuf := make([]byte, copyBufSize)
	for _, n := range names {
		if strings.HasSuffix(n, ".tmp") || n == coldlog.LockFileName {
			continue
		}
		src, oerr := stageFS.Open(n)
		if oerr != nil {
			return oerr
		}
		sz, serr := src.Size()
		if serr != nil {
			_ = src.Close()
			return serr
		}
		dst, derr := liveFS.Open(n)
		if derr != nil {
			_ = src.Close()
			return derr
		}
		if terr := dst.Truncate(0); terr != nil {
			_ = src.Close()
			_ = dst.Close()
			return terr
		}
		for off := int64(0); off < sz; {
			want := min(int64(len(copyBuf)), sz-off)
			rn, rerr := src.Pread(copyBuf[:want], off)
			if rerr != nil && !errors.Is(rerr, io.EOF) {
				_ = src.Close()
				_ = dst.Close()
				return rerr
			}
			if rn == 0 {
				break
			}
			if _, werr := dst.Pwrite(copyBuf[:rn], off); werr != nil {
				_ = src.Close()
				_ = dst.Close()
				return werr
			}
			off += int64(rn)
		}
		_ = src.Close()
		if ferr := dst.Fdatasync(); ferr != nil {
			_ = dst.Close()
			return ferr
		}
		if cerr := dst.Close(); cerr != nil {
			return cerr
		}
	}
	return liveFS.SyncDir()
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
	w.buf = append(w.buf, qGroupSnapMagic...)
	w.putUint8(qGroupSnapVersion)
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
		w.putString(p.KVFileName)
		w.putString(p.CkptFileName)
		w.putUint32(uint32(len(p.ColdFiles)))
		for _, cf := range p.ColdFiles {
			w.putUint64(cf.SegID)
			w.putUint64(cf.FileSize)
			w.putUint32(cf.Checksum)
			w.putString(cf.FileName)
		}
	}
	w.putUint32(uint32(len(m.Tombstones)))
	for _, ts := range m.Tombstones {
		w.putUint64(uint64(ts.PartID))
		w.putUint64(uint64(ts.ReclaimedBelowEpoch))
	}
	return w.buf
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
	ver, err := r.getUint8()
	if err != nil {
		return m, err
	}
	if ver != qGroupSnapVersion {
		return m, fmt.Errorf("%w: unsupported queuegroup snapshot version %d", ErrIncompatibleFormat, ver)
	}
	if m.SnapLSN, err = r.getUint64(); err != nil {
		return m, err
	}
	n, err := r.getUint32()
	if err != nil {
		return m, err
	}
	if uint64(n) > uint64(r.remaining()/64+1) || n > math.MaxInt32 {
		return m, fmt.Errorf("%w: implausible queuegroup snapshot partition count %d", ErrInvalidMessage, n)
	}
	if n > 0 {
		m.Parts = make([]qGroupSnapPartRecord, n)
	}
	for i := range n {
		var rec qGroupSnapPartRecord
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
		if rec.Meta.StagingTargetGen, err = r.getUint64(); err != nil {
			return m, err
		}
		if rec.Meta.SnapDigest, err = r.getUint64(); err != nil {
			return m, err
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
		if rec.KVFileName, err = r.getString(); err != nil {
			return m, err
		}
		if rec.CkptFileName, err = r.getString(); err != nil {
			return m, err
		}
		if !pebblesnap.ValidFilename(rec.KVFileName) || !pebblesnap.ValidFilename(rec.CkptFileName) {
			return m, fmt.Errorf("%w: invalid snapshot filenames", ErrInvalidMessage)
		}
		ncf, err := r.getUint32()
		if err != nil {
			return m, err
		}
		if ncf > 0 {
			rec.ColdFiles = make([]qGroupSnapColdFile, ncf)
		}
		for j := range ncf {
			var cf qGroupSnapColdFile
			if cf.SegID, err = r.getUint64(); err != nil {
				return m, err
			}
			if cf.FileSize, err = r.getUint64(); err != nil {
				return m, err
			}
			if cf.Checksum, err = r.getUint32(); err != nil {
				return m, err
			}
			if cf.FileName, err = r.getString(); err != nil {
				return m, err
			}
			if !pebblesnap.ValidFilename(cf.FileName) {
				return m, fmt.Errorf("%w: invalid coldlog filename %q", ErrInvalidMessage, cf.FileName)
			}
			rec.ColdFiles[j] = cf
		}
		m.Parts[i] = rec
	}
	nt, err := r.getUint32()
	if err != nil {
		return m, err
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
	if err := r.checkDone(); err != nil {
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
	tailBuf []byte
}

func (aw *qGroupAuxWriter) recordTailLocked(data []byte) {
	if len(data) == 0 {
		return
	}
	if len(data) >= coldlog.FooterSize {
		aw.tailBuf = append(aw.tailBuf[:0], data[len(data)-coldlog.FooterSize:]...)
		return
	}
	aw.tailBuf = append(aw.tailBuf, data...)
	if len(aw.tailBuf) > coldlog.FooterSize {
		copy(aw.tailBuf, aw.tailBuf[len(aw.tailBuf)-coldlog.FooterSize:])
		aw.tailBuf = aw.tailBuf[:coldlog.FooterSize]
	}
}

type qGroupSnapState struct {
	mu                    sync.Mutex
	memMarker             bool
	nextPinID             uint64
	pinsByID              map[uint64]*qGroupPinnedSnap
	deferredReclaimCloses map[*coldlog.Store]partition.PartitionID
	installing            bool
	incoming              map[string][]byte
	finalized             map[string]bool
	auxFinalized          map[string]bool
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

func (g *QueueGroup) closeOrDeferReclaimedColdLog(partID partition.PartitionID, cl *coldlog.Store) {
	if cl == nil {
		_ = g.removePartColdLogDir(partID)
		return
	}
	g.snap.mu.Lock()
	if g.coldLogPinnedLocked(cl) {
		if g.snap.deferredReclaimCloses == nil {
			g.snap.deferredReclaimCloses = make(map[*coldlog.Store]partition.PartitionID)
		}
		g.snap.deferredReclaimCloses[cl] = partID
		g.snap.mu.Unlock()
		return
	}
	g.snap.mu.Unlock()
	_ = cl.Close()
	_ = g.removePartColdLogDir(partID)
}

func (g *QueueGroup) takeUnpinnedDeferredReclaimsLocked() []struct {
	cl     *coldlog.Store
	partID partition.PartitionID
} {
	var ready []struct {
		cl     *coldlog.Store
		partID partition.PartitionID
	}
	for cl, pid := range g.snap.deferredReclaimCloses {
		if !g.coldLogPinnedLocked(cl) {
			delete(g.snap.deferredReclaimCloses, cl)
			ready = append(ready, struct {
				cl     *coldlog.Store
				partID partition.PartitionID
			}{cl: cl, partID: pid})
		}
	}
	return ready
}

func (g *QueueGroup) finalizeDeferredReclaimedColdLog(cl *coldlog.Store, partID partition.PartitionID) {
	if cl != nil {
		_ = cl.Close()
	}
	// Hold snapImportMu so a concurrent live bounce-back install or InitPartition
	// cannot race with directory removal. Only remove the coldlog directory if
	// partID is still absent from g.partitions and has no active staging install.
	g.snapImportMu.Lock()
	defer g.snapImportMu.Unlock()
	if g.partition(partID) != nil {
		return
	}
	g.partMigMu.Lock()
	hasInstall := false
	for k := range g.partSnapInstalls {
		if k.partID == partID {
			hasInstall = true
			break
		}
	}
	g.partMigMu.Unlock()
	if hasInstall {
		return
	}
	_ = g.removePartColdLogDir(partID)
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
	for cl, pid := range deferred {
		g.finalizeDeferredReclaimedColdLog(cl, pid)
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

// PinSnapshotWithHandle exports all non-deleted hosted partitions (checkpoint,
// Pebble KV stream, and pinned sealed coldlog segments via BeginPinSnapshot) at
// a consistent GroupLSN >= minSnapLSN.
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

		g.snapImportMu.RLock()
		defer g.snapImportMu.RUnlock()

		g.rt.PauseAndDrainApply()
		defer g.rt.ResumeApply()

		pinnedLSN = g.appliedGroupLSN.Load()
		if pinnedLSN < minSnapLSN {
			return fmt.Errorf("%w: queuegroup pinned lsn %d < min snap lsn %d", ErrCatchupAborted, pinnedLSN, minSnapLSN)
		}
		if g.rt.CommitTracking() && pinnedLSN > g.rt.CommittedLSN() {
			return fmt.Errorf("%w: queuegroup pinned lsn %d exceeds committed lsn %d", ErrCatchupAborted, pinnedLSN, g.rt.CommittedLSN())
		}

		ctx := context.Background()
		parts := g.sortedPartitionsSnapshot()
		fileBlobs := make(map[string][]byte, len(parts)*2+1)
		auxSegs := make(map[string]qGroupPinnedColdSeg)
		var coldPins []*coldlog.SnapshotPin
		var pinnedColdLogs []*coldlog.Store
		keepPins := false
		defer func() {
			if !keepPins {
				for _, cp := range coldPins {
					cp.Release()
				}
			}
		}()

		manifest := qGroupSnapManifest{
			SnapLSN: pinnedLSN,
			Parts:   make([]qGroupSnapPartRecord, 0, len(parts)),
		}

		for _, p := range parts {
			if p.qv2 == nil || p.coldLog == nil {
				continue
			}
			var (
				ckptData  []byte
				coldPin   *coldlog.SnapshotPin
				streamBuf []byte
				meta      pebblepool.PartitionMeta
				skipPart  bool
			)
			if err := func() error {
				p.gcMu.Lock()
				defer p.gcMu.Unlock()

				if p.retired.Load() || p.qv2 == nil || p.coldLog == nil {
					skipPart = true
					return nil
				}
				ckptInfo, err := p.qv2.Checkpoint(ctx)
				if err != nil {
					return g.observeColdErr(err)
				}
				ckptData, err = readQueuePartCheckpointData(p, ckptInfo)
				if err != nil {
					return g.observeColdErr(err)
				}
				if p.coldStore != nil {
					if _, err := p.coldStore.FlushPendingSST(ctx); err != nil {
						return g.observeColdErr(err)
					}
				}
				if _, err := p.coldLog.SealAll(); err != nil {
					return g.observeColdErr(err)
				}
				// Acquire coldlog SnapshotPin before ExportPartition under gcMu so no
				// sealed segment referenced by the exported Pebble snapshot can be
				// relocated or recycled between SealAll and ExportPartition.
				coldPin, err = p.coldLog.BeginPinSnapshot()
				if err != nil {
					return g.observeColdErr(err)
				}
				coldPins = append(coldPins, coldPin)
				pinnedColdLogs = append(pinnedColdLogs, p.coldLog)

				if p.pebbleHandle != nil {
					meta, err = pebblepool.ExportPartition(ctx, p.pebbleHandle, func(k, v []byte) error {
						streamBuf = appendKVStreamEntry(streamBuf, k, v)
						return nil
					})
				} else if p.memHandle != nil {
					meta, err = pebblepool.ExportMemPartition(ctx, p.memHandle, func(k, v []byte) error {
						streamBuf = appendKVStreamEntry(streamBuf, k, v)
						return nil
					})
				} else {
					skipPart = true
					return nil
				}
				if errors.Is(err, pebblepool.ErrPartitionDeleted) {
					skipPart = true
					return nil
				}
				if err != nil {
					g.rt.RecordReadError(err)
					return err
				}
				if meta.State == pebblepool.StateDeleted {
					skipPart = true
					return nil
				}
				return nil
			}(); err != nil {
				return err
			}
			if skipPart {
				continue
			}

			var (
				snapInstalled bool
				snapEpoch     partition.OwnershipEpoch
				snapSeq       partition.PartitionSeq
			)
			if meta.State == pebblepool.StateStaging {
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

			coldFiles, err := pinnedColdFiles(p.partID, coldPin.SegmentIDs(), p.coldLog.ListSegments())
			if err != nil {
				return g.observeColdErr(err)
			}
			for _, cf := range coldFiles {
				auxSegs[cf.FileName] = qGroupPinnedColdSeg{coldLog: p.coldLog, segID: cf.SegID}
			}

			kvName := fmt.Sprintf("part-%d-kv.bin", p.partID)
			ckptName := fmt.Sprintf("part-%d-ckpt.bin", p.partID)
			if streamBuf == nil {
				streamBuf = []byte{}
			}
			fileBlobs[kvName] = streamBuf
			fileBlobs[ckptName] = ckptData

			manifest.Parts = append(manifest.Parts, qGroupSnapPartRecord{
				PartID:        p.partID,
				Meta:          meta,
				Active:        meta.State == pebblepool.StateActive || meta.State == pebblepool.StateFrozen,
				SnapInstalled: snapInstalled,
				SnapEpoch:     snapEpoch,
				SnapSeq:       snapSeq,
				KVFileName:    kvName,
				CkptFileName:  ckptName,
				ColdFiles:     coldFiles,
			})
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
				manifest.Tombstones = append(manifest.Tombstones, kvGroupSnapTombstone{
					PartID:              ent.PartitionID,
					ReclaimedBelowEpoch: partition.OwnershipEpoch(ent.Meta.ReclaimedBelowEpoch),
				})
			}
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
		g.snap.nextPinID++
		pinID = g.snap.nextPinID
		if g.snap.pinsByID == nil {
			g.snap.pinsByID = make(map[uint64]*qGroupPinnedSnap)
		}
		pinned := &qGroupPinnedSnap{
			id:       pinID,
			files:    fileBlobs,
			auxSegs:  auxSegs,
			coldPins: coldPins,
			coldLogs: pinnedColdLogs,
		}
		g.snap.pinsByID[pinID] = pinned
		keepPins = true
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
				g.finalizeDeferredReclaimedColdLog(item.cl, item.partID)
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
	if !pebblesnap.ValidFilename(name) {
		return fmt.Errorf("cluster: invalid snapshot filename %q", name)
	}
	if off < 0 || int64(len(data)) > math.MaxInt64-off {
		return fmt.Errorf("cluster: invalid snapshot write offset %d len %d", off, len(data))
	}

	if family == SnapshotFamilyBlock {
		g.snap.mu.Lock()
		defer g.snap.mu.Unlock()
		if !g.snap.installing {
			return errors.New("cluster: queuegroup snapshot install staging is not active")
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
			newCap := max(int64(cap(buf))*2, end)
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
		// chunk writes on the same segment. Record only newly appended tail bytes
		// when Offset strictly advances so retried/overlapping chunks never
		// corrupt tailBuf.
		aw.mu.Lock()
		prevOff := aw.w.Offset()
		werr := aw.w.WriteChunk(off, data)
		if werr == nil && aw.w.Offset() > prevOff {
			skip := prevOff - off
			if skip >= 0 && skip < int64(len(data)) {
				aw.recordTailLocked(data[skip:])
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
		data, ok := g.snap.incoming[name]
		if !ok {
			data = []byte{}
			g.snap.incoming[name] = data
		}
		gotCRC := crc32.Checksum(data, kvSnapCRC32Table)
		if gotCRC != expectedChecksum {
			delete(g.snap.incoming, name)
			delete(g.snap.finalized, name)
			return fmt.Errorf("%w: queuegroup snapshot %q checksum mismatch (got 0x%08x, want 0x%08x)",
				ErrInvalidMessage, name, gotCRC, expectedChecksum)
		}
		g.snap.finalized[name] = true
		return nil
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
		// blocks concurrent snapshot operations. Check footer FullFileCRC32C
		// before Finalize commits the segment into coldlog so a checksum
		// mismatch aborts the temp file cleanly and remains immediately retryable.
		aw.mu.Lock()
		if len(aw.tailBuf) == coldlog.FooterSize {
			footerCRC := binary.LittleEndian.Uint32(aw.tailBuf[48:52])
			if footerCRC != expectedChecksum {
				_ = aw.w.Abort()
				aw.mu.Unlock()
				g.snap.mu.Lock()
				delete(g.snap.auxFinalized, name)
				g.snap.mu.Unlock()
				return fmt.Errorf("%w: queuegroup aux %q checksum mismatch (got 0x%08x, want 0x%08x)",
					ErrInvalidMessage, name, footerCRC, expectedChecksum)
			}
		}
		info, err := aw.w.Finalize()
		aw.mu.Unlock()
		if err != nil {
			return err
		}
		if info.FullFileCRC32C != expectedChecksum {
			g.snap.mu.Lock()
			delete(g.snap.auxFinalized, name)
			g.snap.mu.Unlock()
			return fmt.Errorf("%w: queuegroup aux %q checksum mismatch (got 0x%08x, want 0x%08x)",
				ErrInvalidMessage, name, info.FullFileCRC32C, expectedChecksum)
		}

		g.snap.mu.Lock()
		if g.snap.installing {
			g.snap.auxFinalized[name] = true
		}
		g.snap.mu.Unlock()
		return nil
	}

	return fmt.Errorf("cluster: queuegroup snapshot has no family %d", family)
}

func (g *QueueGroup) ResetFromSnapshot(term, snapLSN, prefixHash uint64) error {
	err := g.rt.ResetFromSnapshot(context.Background(), term, snapLSN, prefixHash)
	if err != nil {
		return mapQueueGroupErr(err)
	}
	g.statsMu.Lock()
	g.lastApplyErr = nil
	g.statsMu.Unlock()
	return nil
}

func (g *QueueGroup) AbortSnapshotInstall() {
	if !g.rt.Installing() {
		return
	}
	_ = g.rt.AbortSnapshotInstall()
}

func (g *QueueGroup) hasInstallMarker() (bool, error) {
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

func (g *QueueGroup) writeInstallMarker() error {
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

func (g *QueueGroup) removeInstallMarker() error {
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

func (g *QueueGroup) prepareInstallStaging() {
	g.snap.mu.Lock()
	g.closeAuxInstallLocked()
	g.snap.installing = true
	g.snap.incoming = make(map[string][]byte)
	g.snap.finalized = make(map[string]bool)
	g.snap.auxFinalized = make(map[string]bool)
	g.snap.auxStores = make(map[partition.PartitionID]*coldlog.Store)
	g.snap.auxWriters = make(map[string]*qGroupAuxWriter)
	g.snap.mu.Unlock()
}

func (g *QueueGroup) clearInstallStaging() {
	g.snap.mu.Lock()
	g.closeAuxInstallLocked()
	g.snap.installing = false
	g.snap.incoming = nil
	g.snap.finalized = nil
	g.snap.auxFinalized = nil
	g.snap.mu.Unlock()
}

func (g *QueueGroup) closeAuxInstallLocked() {
	for _, aw := range g.snap.auxWriters {
		aw.mu.Lock()
		_ = aw.w.Abort()
		aw.mu.Unlock()
	}
	g.snap.auxWriters = nil
	for _, st := range g.snap.auxStores {
		_ = st.Close()
	}
	g.snap.auxStores = nil
}

type openedQueueGroupSnapshot struct {
	manifest qGroupSnapManifest
	blobs    map[string][]byte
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
	for _, pr := range manifest.Parts {
		if !g.snap.finalized[pr.KVFileName] {
			return nil, fmt.Errorf("cluster: queuegroup snapshot missing finalized %q", pr.KVFileName)
		}
		if !g.snap.finalized[pr.CkptFileName] {
			return nil, fmt.Errorf("cluster: queuegroup snapshot missing finalized %q", pr.CkptFileName)
		}
		for _, cf := range pr.ColdFiles {
			if !g.snap.auxFinalized[cf.FileName] {
				return nil, fmt.Errorf("cluster: queuegroup snapshot missing finalized aux %q", cf.FileName)
			}
		}
		blobs[pr.KVFileName] = bytes.Clone(g.snap.incoming[pr.KVFileName])
		blobs[pr.CkptFileName] = bytes.Clone(g.snap.incoming[pr.CkptFileName])
	}
	return &openedQueueGroupSnapshot{manifest: manifest, blobs: blobs}, nil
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
		if err := writeQueueCheckpointAtomic(partFS, queuev2.DefaultCheckpointFile, opened.blobs[pr.CkptFileName]); err != nil {
			return 0, err
		}
		segMetas := make([]qPartSnapSegMeta, len(pr.ColdFiles))
		for i, cf := range pr.ColdFiles {
			segMetas[i] = qPartSnapSegMeta{
				SegmentID:      cf.SegID,
				FileSize:       cf.FileSize,
				FullFileCRC32C: cf.Checksum,
			}
		}
		clDigest := computeColdLogManifestDigest(segMetas)
		if err := writeQGroupCkptMeta(partFS, expectedLSN, partition.PartitionSeq(pr.Meta.AppliedPartitionSeq), clDigest); err != nil {
			return 0, err
		}

		it := &kvStreamEntryIterator{data: opened.blobs[pr.KVFileName]}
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
		g.recordReclaimedBelow(ts.PartID, ts.ReclaimedBelowEpoch)
	}

	if err := g.setDBGroupAppliedLSN(expectedLSN); err != nil {
		return 0, err
	}
	g.appliedGroupLSN.Store(expectedLSN)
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
		g.recordReclaimedBelow(ts.PartID, ts.ReclaimedBelowEpoch)
	}

	g.clearInstallStaging()
	return expectedLSN, nil
}

// -----------------------------------------------------------------------------
// MemDB crash persistence (queuegroup.memsnap on MetaFS)
// -----------------------------------------------------------------------------

func (g *QueueGroup) persistMemGroupSnap(ctx context.Context, snapLSN uint64) error {
	if g.memDB == nil || g.metaFS == nil {
		return nil
	}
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
	f, err := g.metaFS.Open(qGroupMemSnapTmpName)
	if err != nil {
		return err
	}
	if err := f.Truncate(0); err != nil {
		_ = f.Close()
		_ = g.metaFS.Remove(qGroupMemSnapTmpName)
		return err
	}
	if _, err := f.Pwrite(encoded, 0); err != nil {
		_ = f.Close()
		_ = g.metaFS.Remove(qGroupMemSnapTmpName)
		return err
	}
	if err := f.Fdatasync(); err != nil {
		_ = f.Close()
		_ = g.metaFS.Remove(qGroupMemSnapTmpName)
		return err
	}
	if err := f.Close(); err != nil {
		_ = g.metaFS.Remove(qGroupMemSnapTmpName)
		return err
	}
	if err := g.metaFS.Rename(qGroupMemSnapTmpName, qGroupMemSnapName); err != nil {
		_ = g.metaFS.Remove(qGroupMemSnapTmpName)
		return err
	}
	return g.metaFS.SyncDir()
}

func (g *QueueGroup) loadMemGroupSnap(ctx context.Context) error {
	if g.memDB == nil {
		return nil
	}
	if gm, ok, err := g.memDB.ReadGroupMeta(g.groupID); err != nil {
		return err
	} else if ok && gm.AppliedGroupLSN > 0 {
		return nil
	}
	if g.metaFS == nil {
		return nil
	}
	names, err := g.metaFS.List()
	if err != nil {
		return err
	}
	if slices.Contains(names, qGroupMemSnapTmpName) {
		_ = g.metaFS.Remove(qGroupMemSnapTmpName)
	}
	if !slices.Contains(names, qGroupMemSnapName) {
		return nil
	}
	f, err := g.metaFS.Open(qGroupMemSnapName)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer func() { _ = f.Close() }()
	sz, err := f.Size()
	if err != nil || sz == 0 {
		return err
	}
	data := make([]byte, sz)
	n, err := f.Pread(data, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if int64(n) != sz {
		return fmt.Errorf("%w: short read %s", ErrInvalidMessage, qGroupMemSnapName)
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

func (g *QueueGroup) removeMemGroupSnap() error {
	if g.metaFS == nil {
		return nil
	}
	for _, name := range []string{qGroupMemSnapName, qGroupMemSnapTmpName} {
		if err := g.metaFS.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return g.metaFS.SyncDir()
}

// readQueuePartCheckpointData returns the serialized v2 checkpoint payload for
// snapshot transfer. When qv2.Checkpoint took its clean-skip path because the
// on-disk checkpoint file is already current, ckptInfo.Data is empty and the
// durable length-prefixed checkpoint bytes are read back from p.partFS.
func readQueuePartCheckpointData(p *queueGroupPartition, ckptInfo queuev2.CheckpointInfo) ([]byte, error) {
	if len(ckptInfo.Data) > 0 || p.partFS == nil {
		return ckptInfo.Data, nil
	}
	f, err := p.partFS.Open(queuev2.DefaultCheckpointFile)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	sz, err := f.Size()
	if err != nil {
		return nil, err
	}
	if sz < 4 {
		return nil, fmt.Errorf("%w: truncated checkpoint file size=%d", queuev2.ErrCorruptCheckpoint, sz)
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
		return nil, fmt.Errorf("%w: invalid checkpoint length %d (file size %d)", queuev2.ErrCorruptCheckpoint, dataLen, sz)
	}
	out := make([]byte, dataLen)
	copy(out, buf[4:4+dataLen])
	return out, nil
}
