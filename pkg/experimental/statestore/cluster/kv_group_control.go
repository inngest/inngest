package cluster

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

var kvGroupSnapIDSaltSeq atomic.Uint64

func nextKVGroupSnapIDSalt() uint64 {
	var b [8]byte
	_, _ = rand.Read(b[:])
	v := binary.LittleEndian.Uint64(b[:]) ^ kvGroupSnapIDSaltSeq.Add(0x9e3779b97f4a7c15)
	if v == 0 {
		v = 1
	}
	return v
}

const (
	partSnapFNVOffset64 uint64 = 14695981039346656037
	partSnapFNVPrime64  uint64 = 1099511628211
)

// partSnapDigestState computes a chunk-boundary-independent 64-bit FNV-1a
// digest incrementally in O(1) RAM by hashing each (len(k), k, len(v), v)
// tuple as entries stream in and mixing total entry count once at finalize.
type partSnapDigestState struct {
	hash  uint64
	count uint64
}

func newPartSnapDigestState() partSnapDigestState {
	return partSnapDigestState{hash: partSnapFNVOffset64}
}

func partSnapFNVWrite(h uint64, b []byte) uint64 {
	for _, c := range b {
		h ^= uint64(c)
		h *= partSnapFNVPrime64
	}
	return h
}

func partSnapFNVWriteUint32(h uint64, v uint32) uint64 {
	var buf [4]byte
	binary.BigEndian.PutUint32(buf[:], v)
	return partSnapFNVWrite(h, buf[:])
}

func partSnapFNVWriteUint64(h uint64, v uint64) uint64 {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], v)
	return partSnapFNVWrite(h, buf[:])
}

func (s *partSnapDigestState) add(k, v []byte) {
	h := s.hash
	if h == 0 {
		h = partSnapFNVOffset64
	}
	h = partSnapFNVWriteUint32(h, uint32(len(k)))
	h = partSnapFNVWrite(h, k)
	h = partSnapFNVWriteUint32(h, uint32(len(v)))
	h = partSnapFNVWrite(h, v)
	s.hash = h
	s.count++
}

func (s partSnapDigestState) finalize() uint64 {
	h := s.hash
	if h == 0 {
		h = partSnapFNVOffset64
	}
	h = partSnapFNVWriteUint64(h, s.count)
	if h == 0 {
		h = 1
	}
	return h
}

func computePartSnapDigest(entries []pebblepool.Entry) uint64 {
	st := newPartSnapDigestState()
	for i := range entries {
		st.add(entries[i].Key, entries[i].Value)
	}
	return st.finalize()
}

func computePartSnapChunkDigest(entries []PartSnapEntry) uint64 {
	st := newPartSnapDigestState()
	for i := range entries {
		st.add(entries[i].Key, entries[i].Value)
	}
	return st.finalize()
}

const (
	// kvPartControlTag distinguishes replicated partition control ops from KV
	// data mutation batches (whose first opcode byte is kvengine.OpPut..OpDeleteListItems, 1..6)
	// inside wal.RecPartitionBatch envelopes.
	kvPartControlTag byte = 0xF0

	kvPartOpInit        byte = 1 // [tag:1][op:1][epoch:8] = 10B
	kvPartOpSnapInstall byte = 2 // [tag:1][op:1][snapSeq:8][snapEpoch:8][incarnation:8][opt targetGen:8][opt snapDigest:8] = 26B, 34B, or 42B
	kvPartOpFreeze      byte = 3 // [tag:1][op:1][frozenEpoch:8][frozenAtSeq:8] = 18B
	kvPartOpUnfreeze    byte = 4 // [tag:1][op:1][expectedEpoch:8][newEpoch:8] = 18B
	kvPartOpActivate    byte = 5 // [tag:1][op:1][epoch:8][expectedSeq:8] = 18B
	kvPartOpReclaim     byte = 6 // [tag:1][op:1][reclaimBelowEpoch:8] = 10B

	defaultPartSnapChunkBytes = 1 << 20
	defaultPartTailFetchBytes = 4 << 20

	maxPartSnapReadSessions = 64
	partSnapSessionIdleTTL  = 60 * time.Second
)

type kvPartControlOp struct {
	op                byte
	epoch             partition.OwnershipEpoch
	expectedEpoch     partition.OwnershipEpoch
	newEpoch          partition.OwnershipEpoch
	frozenEpoch       partition.OwnershipEpoch
	frozenAtSeq       partition.PartitionSeq
	snapSeq           partition.PartitionSeq
	snapEpoch         partition.OwnershipEpoch
	incarnation       uint64
	targetGen         uint64
	snapDigest        uint64
	expectedSeq       partition.PartitionSeq
	reclaimBelowEpoch partition.OwnershipEpoch
}

func isKVPartControlPayload(payload []byte) bool {
	return len(payload) > 0 && payload[0] == kvPartControlTag
}

func encodeKVPartControlPayload(op kvPartControlOp) ([]byte, error) {
	switch op.op {
	case kvPartOpInit:
		if !op.epoch.Valid() {
			return nil, partition.ErrInvalidOwnershipEpoch
		}
		buf := make([]byte, 10)
		buf[0] = kvPartControlTag
		buf[1] = kvPartOpInit
		binary.BigEndian.PutUint64(buf[2:10], uint64(op.epoch))
		return buf, nil

	case kvPartOpSnapInstall:
		if !op.snapEpoch.Valid() {
			return nil, partition.ErrInvalidOwnershipEpoch
		}
		bufLen := 26
		if op.snapDigest > 0 {
			bufLen = 42
		} else if op.targetGen > 0 {
			bufLen = 34
		}
		buf := make([]byte, bufLen)
		buf[0] = kvPartControlTag
		buf[1] = kvPartOpSnapInstall
		binary.BigEndian.PutUint64(buf[2:10], uint64(op.snapSeq))
		binary.BigEndian.PutUint64(buf[10:18], uint64(op.snapEpoch))
		binary.BigEndian.PutUint64(buf[18:26], op.incarnation)
		if bufLen >= 34 {
			binary.BigEndian.PutUint64(buf[26:34], op.targetGen)
		}
		if bufLen >= 42 {
			binary.BigEndian.PutUint64(buf[34:42], op.snapDigest)
		}
		return buf, nil

	case kvPartOpFreeze:
		if !op.frozenEpoch.Valid() {
			return nil, partition.ErrInvalidOwnershipEpoch
		}
		buf := make([]byte, 18)
		buf[0] = kvPartControlTag
		buf[1] = kvPartOpFreeze
		binary.BigEndian.PutUint64(buf[2:10], uint64(op.frozenEpoch))
		binary.BigEndian.PutUint64(buf[10:18], uint64(op.frozenAtSeq))
		return buf, nil

	case kvPartOpUnfreeze:
		if !op.expectedEpoch.Valid() || !op.newEpoch.Valid() || op.newEpoch <= op.expectedEpoch {
			return nil, partition.ErrInvalidOwnershipEpoch
		}
		buf := make([]byte, 18)
		buf[0] = kvPartControlTag
		buf[1] = kvPartOpUnfreeze
		binary.BigEndian.PutUint64(buf[2:10], uint64(op.expectedEpoch))
		binary.BigEndian.PutUint64(buf[10:18], uint64(op.newEpoch))
		return buf, nil

	case kvPartOpActivate:
		if !op.epoch.Valid() {
			return nil, partition.ErrInvalidOwnershipEpoch
		}
		buf := make([]byte, 18)
		buf[0] = kvPartControlTag
		buf[1] = kvPartOpActivate
		binary.BigEndian.PutUint64(buf[2:10], uint64(op.epoch))
		binary.BigEndian.PutUint64(buf[10:18], uint64(op.expectedSeq))
		return buf, nil

	case kvPartOpReclaim:
		if !op.reclaimBelowEpoch.Valid() {
			return nil, partition.ErrInvalidOwnershipEpoch
		}
		buf := make([]byte, 10)
		buf[0] = kvPartControlTag
		buf[1] = kvPartOpReclaim
		binary.BigEndian.PutUint64(buf[2:10], uint64(op.reclaimBelowEpoch))
		return buf, nil

	default:
		return nil, fmt.Errorf("%w: unknown kv partition control op %d", ErrInvalidMessage, op.op)
	}
}

func decodeKVPartControlPayload(payload []byte) (kvPartControlOp, error) {
	if len(payload) < 2 || payload[0] != kvPartControlTag {
		return kvPartControlOp{}, fmt.Errorf("%w: invalid kv partition control tag", ErrInvalidMessage)
	}
	var out kvPartControlOp
	out.op = payload[1]
	switch out.op {
	case kvPartOpInit:
		if len(payload) != 10 {
			return kvPartControlOp{}, fmt.Errorf("%w: kv PartOpInit length %d != 10", ErrInvalidMessage, len(payload))
		}
		out.epoch = partition.OwnershipEpoch(binary.BigEndian.Uint64(payload[2:10]))
		if !out.epoch.Valid() {
			return kvPartControlOp{}, partition.ErrInvalidOwnershipEpoch
		}
		return out, nil

	case kvPartOpSnapInstall:
		if len(payload) != 26 && len(payload) != 34 && len(payload) != 42 {
			return kvPartControlOp{}, fmt.Errorf("%w: kv PartOpSnapInstall length %d not in {26,34,42}", ErrInvalidMessage, len(payload))
		}
		out.snapSeq = partition.PartitionSeq(binary.BigEndian.Uint64(payload[2:10]))
		out.snapEpoch = partition.OwnershipEpoch(binary.BigEndian.Uint64(payload[10:18]))
		out.incarnation = binary.BigEndian.Uint64(payload[18:26])
		if len(payload) >= 34 {
			out.targetGen = binary.BigEndian.Uint64(payload[26:34])
		}
		if len(payload) >= 42 {
			out.snapDigest = binary.BigEndian.Uint64(payload[34:42])
		}
		if !out.snapEpoch.Valid() {
			return kvPartControlOp{}, partition.ErrInvalidOwnershipEpoch
		}
		return out, nil

	case kvPartOpFreeze:
		if len(payload) != 18 {
			return kvPartControlOp{}, fmt.Errorf("%w: kv PartOpFreeze length %d != 18", ErrInvalidMessage, len(payload))
		}
		out.frozenEpoch = partition.OwnershipEpoch(binary.BigEndian.Uint64(payload[2:10]))
		out.frozenAtSeq = partition.PartitionSeq(binary.BigEndian.Uint64(payload[10:18]))
		if !out.frozenEpoch.Valid() {
			return kvPartControlOp{}, partition.ErrInvalidOwnershipEpoch
		}
		return out, nil

	case kvPartOpUnfreeze:
		if len(payload) != 18 {
			return kvPartControlOp{}, fmt.Errorf("%w: kv PartOpUnfreeze length %d != 18", ErrInvalidMessage, len(payload))
		}
		out.expectedEpoch = partition.OwnershipEpoch(binary.BigEndian.Uint64(payload[2:10]))
		out.newEpoch = partition.OwnershipEpoch(binary.BigEndian.Uint64(payload[10:18]))
		if !out.expectedEpoch.Valid() || !out.newEpoch.Valid() || out.newEpoch <= out.expectedEpoch {
			return kvPartControlOp{}, partition.ErrInvalidOwnershipEpoch
		}
		return out, nil

	case kvPartOpActivate:
		if len(payload) != 18 {
			return kvPartControlOp{}, fmt.Errorf("%w: kv PartOpActivate length %d != 18", ErrInvalidMessage, len(payload))
		}
		out.epoch = partition.OwnershipEpoch(binary.BigEndian.Uint64(payload[2:10]))
		out.expectedSeq = partition.PartitionSeq(binary.BigEndian.Uint64(payload[10:18]))
		if !out.epoch.Valid() {
			return kvPartControlOp{}, partition.ErrInvalidOwnershipEpoch
		}
		return out, nil

	case kvPartOpReclaim:
		if len(payload) != 10 {
			return kvPartControlOp{}, fmt.Errorf("%w: kv PartOpReclaim length %d != 10", ErrInvalidMessage, len(payload))
		}
		out.reclaimBelowEpoch = partition.OwnershipEpoch(binary.BigEndian.Uint64(payload[2:10]))
		if !out.reclaimBelowEpoch.Valid() {
			return kvPartControlOp{}, partition.ErrInvalidOwnershipEpoch
		}
		return out, nil

	default:
		return kvPartControlOp{}, fmt.Errorf("%w: unknown kv partition control op %d", ErrInvalidMessage, out.op)
	}
}

// encodeKVPartControlEnvelope wraps a partition control op in a 29-byte
// partition.MutationEnvelope.
//
// Invariant: PartitionSeq advances ONLY on data mutations. Control ops stamp
// FirstSeq = max(curPartSeq, 1) and BatchCount = 1 so the envelope satisfies
// MutationEnvelope.Validate() without introducing gaps into kvengine.Table's
// contiguous data PartitionSeq stream.
func encodeKVPartControlEnvelope(
	partID partition.PartitionID,
	epoch partition.OwnershipEpoch,
	curPartSeq partition.PartitionSeq,
	op kvPartControlOp,
) ([]byte, error) {
	inner, err := encodeKVPartControlPayload(op)
	if err != nil {
		return nil, err
	}
	firstSeq := curPartSeq
	if firstSeq == 0 {
		firstSeq = 1
	}
	env := partition.MutationEnvelope{
		PartitionID:    partID,
		OwnershipEpoch: epoch,
		FirstSeq:       firstSeq,
		BatchCount:     1,
		Payload:        inner,
	}
	return partition.EncodeEnvelope(env)
}

func (g *KVGroup) stageAndCommitControlOp(
	ctx context.Context,
	partID partition.PartitionID,
	envEpoch partition.OwnershipEpoch,
	curPartSeq partition.PartitionSeq,
	op kvPartControlOp,
) (uint64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, contextCauseOrErr(ctx)
	}
	if g.rt.Closed() {
		return 0, engine.ErrEngineClosed
	}
	if g.rt.Wiping() {
		return 0, fmt.Errorf("%w: %w", engine.ErrFenced, shard.ErrFenced)
	}
	if err := g.rt.UnhealthyError(); err != nil {
		return 0, err
	}

	raw, err := encodeKVPartControlEnvelope(partID, envEpoch, curPartSeq, op)
	if err != nil {
		return 0, err
	}

	var st shard.Staged
	err = g.rt.WithEngine(func(shard.Engine) error {
		g.stageOrderMu.Lock()
		defer g.stageOrderMu.Unlock()

		var stageErr error
		st, stageErr = g.rt.StageBypassAdmission(raw)
		if stageErr != nil {
			return stageErr
		}
		g.enqueueApplyEntry(kvGroupApplyEntry{
			lsn:       st.ID.LSN,
			partID:    partID,
			isControl: true,
			ctrl:      op,
		})
		return nil
	})
	if err != nil {
		return 0, mapKVShardErr(err)
	}

	if err := g.rt.Finish(ctx, st); err != nil {
		return st.ID.LSN, mapKVShardErr(err)
	}
	// Ensure in-memory state reflects the newly committed control op immediately
	// even on RF1/local-commit paths where AdvanceCommit ran inside Finish or
	// when DeferEngineApply is disabled.
	g.applyCommittedControlUpTo(st.ID.LSN)
	// Update Table's PartitionSeq sequencer monotonically outside
	// shard.Runtime.stageMu to preserve lockrank (Table.qmu -> Runtime.stageMu)
	// and never regress partSeq backwards under DeferEngineApply (P0-2).
	if p := g.partition(partID); p != nil && p.tbl != nil {
		switch op.op {
		case kvPartOpSnapInstall:
			p.tbl.AdvancePartitionSeqFloor(op.snapSeq)
		case kvPartOpActivate:
			p.tbl.AdvancePartitionSeqFloor(op.expectedSeq)
		}
	}
	if !g.deferEngineApply && !g.rt.CommitTracking() {
		if err := g.PersistAndApplyCommitted(); err != nil {
			return st.ID.LSN, fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, err)
		}
	}
	return st.ID.LSN, nil
}

// InitPartition replicates and quorum-commits PartOpInit for partID at epoch.
func (g *KVGroup) InitPartition(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch) error {
	if !partID.Valid() {
		return partition.ErrInvalidPartitionID
	}
	if !epoch.Valid() {
		return partition.ErrInvalidOwnershipEpoch
	}
	if g.rt.NeedsCatchup() || g.rt.Installing() || g.rt.Wiping() {
		return shard.ErrNeedsCatchup
	}
	migMu := g.migMuFor(partID)
	migMu.Lock()
	defer migMu.Unlock()

	var curSeq partition.PartitionSeq
	if err := g.rt.WithEnginePinned(false, func(shard.Engine) error {
		p, err := g.ensurePartition(ctx, partID, epoch, false, 0)
		if err != nil {
			return err
		}
		if p != nil && p.tbl != nil {
			curSeq = p.tbl.LastPartitionSeq()
		}
		return nil
	}); err != nil {
		return err
	}
	_, err := g.stageAndCommitControlOp(ctx, partID, epoch, curSeq, kvPartControlOp{
		op:    kvPartOpInit,
		epoch: epoch,
	})
	return err
}

// -----------------------------------------------------------------------------
// Per-Partition Live Migration Methods (matching cluster/partition_messages.go)
// -----------------------------------------------------------------------------

type partSnapReadSession struct {
	mu         sync.Mutex
	closed     bool
	id         uint64
	partID     partition.PartitionID
	snapSeq    partition.PartitionSeq
	epoch      partition.OwnershipEpoch
	lastAccess time.Duration
	pebbleSnap *pebblepool.PartitionSnapshot
	memSnap    *pebblepool.MemPartitionSnapshot
}

func (s *partSnapReadSession) closeLocked() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.closeUnlocked()
}

func (s *partSnapReadSession) closeUnlocked() {
	if s.pebbleSnap != nil {
		_ = s.pebbleSnap.Close()
		s.pebbleSnap = nil
	}
	if s.memSnap != nil {
		_ = s.memSnap.Close()
		s.memSnap = nil
	}
}

type partSnapInstallKey struct {
	partID partition.PartitionID
	snapID uint64
}

type partSnapChunkMeta struct {
	count    int
	firstKey []byte
	lastKey  []byte
	digest   uint64
}

func makePartSnapChunkMeta(entries []PartSnapEntry) partSnapChunkMeta {
	cm := partSnapChunkMeta{
		count:  len(entries),
		digest: computePartSnapChunkDigest(entries),
	}
	if len(entries) > 0 {
		cm.firstKey = bytes.Clone(entries[0].Key)
		cm.lastKey = bytes.Clone(entries[len(entries)-1].Key)
	}
	return cm
}

func (cm partSnapChunkMeta) matches(entries []PartSnapEntry) bool {
	if cm.count != len(entries) {
		return false
	}
	if cm.count == 0 {
		return true
	}
	return bytes.Equal(cm.firstKey, entries[0].Key) &&
		bytes.Equal(cm.lastKey, entries[len(entries)-1].Key) &&
		cm.digest == computePartSnapChunkDigest(entries)
}

type partSnapCompletedRecord struct {
	epoch           partition.OwnershipEpoch
	snapSeq         partition.PartitionSeq
	targetGen       uint64
	incarnation     uint64
	digest          uint64
	lastChunk       partSnapChunkMeta
	finalChunkIndex uint64
	lastAccess      time.Duration
}

// partSnapInstallBuffer streams incoming snapshot chunks directly into an
// on-disk pebblepool.PartitionImporter (or MemPartitionImporter) in O(1) RAM.
// importer/memImporter are immutable after construction so Abort() is always
// thread-safe and race-free without mutating pointer fields.
type partSnapInstallBuffer struct {
	epoch          partition.OwnershipEpoch
	targetGen      uint64
	nextChunkIndex uint64
	chunkIndexed   bool
	lastAccess     time.Duration
	inUse          bool
	importer       *pebblepool.PartitionImporter
	memImporter    *pebblepool.MemPartitionImporter
	digest         partSnapDigestState
	lastKey        []byte

	// O(1) RAM idempotent retry tracking for the most recent non-empty chunk.
	hasLastChunk      bool
	lastChunkFirstKey []byte
	lastChunkLastKey  []byte
	lastChunkCount    uint64
	lastChunkHash     uint64
}

func (buf *partSnapInstallBuffer) abort() {
	if buf == nil {
		return
	}
	if buf.importer != nil {
		_ = buf.importer.Abort()
	}
	if buf.memImporter != nil {
		_ = buf.memImporter.Abort()
	}
}

func abortPartSnapInstallBuffers(bufs []*partSnapInstallBuffer) {
	for _, b := range bufs {
		b.abort()
	}
}

func (buf *partSnapInstallBuffer) matchesLastChunk(entries []PartSnapEntry) bool {
	if len(entries) == 0 {
		return true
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

func (buf *partSnapInstallBuffer) matchesLastChunkStrict(entries []PartSnapEntry) bool {
	if len(entries) == 0 {
		return !buf.hasLastChunk
	}
	return buf.matchesLastChunk(entries)
}

// checkChunkIndex enforces contiguous zero-based chunk ordering on an active
// staging buffer, rejecting gaps or out-of-order chunks with ErrCatchupAborted
// while allowing idempotent duplicate retries of the immediately preceding chunk.
func (buf *partSnapInstallBuffer) checkChunkIndex(req PartSnapInstallReq) (isDuplicate bool, err error) {
	if !buf.chunkIndexed && req.ChunkIndex == 0 {
		if buf.nextChunkIndex == 1 && buf.matchesLastChunkStrict(req.Entries) {
			return true, nil
		}
		return false, nil
	}
	if req.ChunkIndex == buf.nextChunkIndex {
		return false, nil
	}
	if buf.nextChunkIndex > 0 && req.ChunkIndex == buf.nextChunkIndex-1 {
		if buf.matchesLastChunkStrict(req.Entries) {
			return true, nil
		}
		return false, fmt.Errorf("%w: snapshot chunk %d retry payload mismatch", ErrCatchupAborted, req.ChunkIndex)
	}
	return false, fmt.Errorf("%w: out-of-order snapshot chunk %d (want %d)", ErrCatchupAborted, req.ChunkIndex, buf.nextChunkIndex)
}

func (g *KVGroup) clearPartSnapInstallsForPartitionLocked(partID partition.PartitionID) []*partSnapInstallBuffer {
	var aborted []*partSnapInstallBuffer
	for k, b := range g.partSnapInstalls {
		if k.partID == partID {
			delete(g.partSnapInstalls, k)
			if !b.inUse {
				aborted = append(aborted, b)
			}
		}
	}
	for k := range g.partSnapCompleted {
		if k.partID == partID {
			delete(g.partSnapCompleted, k)
		}
	}
	return aborted
}

// clearPartSnapInstallsBelowEpochLocked detaches staging installs made stale
// by a reclaim below belowEpoch. Installs at epoch >= belowEpoch belong to a
// subsequent move back into this group and must be preserved. In-use buffers
// are removed from the map without being returned so their active installer
// detects detachment and aborts them race-free.
func (g *KVGroup) clearPartSnapInstallsBelowEpochLocked(partID partition.PartitionID, belowEpoch partition.OwnershipEpoch) []*partSnapInstallBuffer {
	var aborted []*partSnapInstallBuffer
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

// clearPartSnapInstallsBelowGenLocked detaches staging installs belonging to
// strictly older target generations (< belowGen), preserving installs at
// targetGen >= belowGen and letting in-use installers self-abort race-free.
func (g *KVGroup) clearPartSnapInstallsBelowGenLocked(partID partition.PartitionID, belowGen uint64) []*partSnapInstallBuffer {
	var aborted []*partSnapInstallBuffer
	for k, b := range g.partSnapInstalls {
		if k.partID != partID || b.targetGen >= belowGen {
			continue
		}
		delete(g.partSnapInstalls, k)
		if !b.inUse {
			aborted = append(aborted, b)
		}
	}
	for k, c := range g.partSnapCompleted {
		if k.partID == partID && c.targetGen < belowGen {
			delete(g.partSnapCompleted, k)
		}
	}
	return aborted
}

func (g *KVGroup) detachOtherPartSnapInstallsForPartitionLocked(partID partition.PartitionID, keepSnapID uint64) []*partSnapInstallBuffer {
	var aborted []*partSnapInstallBuffer
	for k, b := range g.partSnapInstalls {
		if k.partID == partID && k.snapID != keepSnapID && !b.inUse {
			delete(g.partSnapInstalls, k)
			aborted = append(aborted, b)
		}
	}
	return aborted
}

func (g *KVGroup) detachPartSnapReadsForPartitionLocked(partID partition.PartitionID) []*partSnapReadSession {
	var detached []*partSnapReadSession
	for id, s := range g.partSnapReads {
		if s.partID == partID {
			delete(g.partSnapReads, id)
			detached = append(detached, s)
		}
	}
	return detached
}

func (g *KVGroup) detachPartSnapReadsBelowEpochLocked(partID partition.PartitionID, belowEpoch partition.OwnershipEpoch) []*partSnapReadSession {
	var detached []*partSnapReadSession
	for id, s := range g.partSnapReads {
		if s.partID == partID && s.epoch < belowEpoch {
			delete(g.partSnapReads, id)
			detached = append(detached, s)
		}
	}
	return detached
}

// ClosePartitionSnapshotSession explicitly closes and removes an active
// partition snapshot read session (no-op if already closed or absent).
func (g *KVGroup) ClosePartitionSnapshotSession(snapID uint64) {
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

func (g *KVGroup) effectiveStagingGen(partID partition.PartitionID, part *kvGroupPartition) uint64 {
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

func (g *KVGroup) advanceStagingGen(partID partition.PartitionID, part *kvGroupPartition, gen uint64, clearBuffers bool) {
	if gen == 0 {
		return
	}
	var aborted []*partSnapInstallBuffer
	g.partMigMu.Lock()
	if g.partStagingGen == nil {
		g.partStagingGen = make(map[partition.PartitionID]uint64)
	}
	if gen > g.partStagingGen[partID] {
		g.partStagingGen[partID] = gen
		if clearBuffers {
			aborted = g.clearPartSnapInstallsBelowGenLocked(partID, gen)
		}
	}
	g.partMigMu.Unlock()
	abortPartSnapInstallBuffers(aborted)
	if part != nil {
		part.mu.Lock()
		if !part.reclaimed && gen > part.stagingTargetGen {
			part.stagingTargetGen = gen
		}
		part.mu.Unlock()
	}
}

func (g *KVGroup) evictExpiredPartSnapReadsLocked(now time.Duration) []*partSnapReadSession {
	var evicted []*partSnapReadSession
	for id, s := range g.partSnapReads {
		if now-s.lastAccess >= partSnapSessionIdleTTL {
			delete(g.partSnapReads, id)
			evicted = append(evicted, s)
		}
	}
	return evicted
}

func (g *KVGroup) evictExpiredPartSnapInstallsLocked(now time.Duration) []*partSnapInstallBuffer {
	var evicted []*partSnapInstallBuffer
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

// ReadPartitionSnapshotChunk pulls one logical snapshot chunk at a consistent
// committed SnapSeq from this group primary (Step 1b / Retarget snapshot).
func (g *KVGroup) ReadPartitionSnapshotChunk(ctx context.Context, req PartSnapReadReq) (PartSnapReadResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return PartSnapReadResp{}, contextCauseOrErr(ctx)
	}
	if !req.PartitionID.Valid() {
		return PartSnapReadResp{}, partition.ErrInvalidPartitionID
	}
	if !req.OwnershipEpoch.Valid() {
		return PartSnapReadResp{}, partition.ErrInvalidOwnershipEpoch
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

	part := g.partition(req.PartitionID)
	if part == nil {
		return PartSnapReadResp{}, ErrPartNotFound
	}
	part.mu.RLock()
	if part.reclaimed {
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
		sess         *partSnapReadSession
		isNewSession bool
	)
	if req.SnapID == 0 {
		// Ensure all committed writes on this group are applied to pebblepool
		// before opening the consistent snapshot cut.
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

		s := &partSnapReadSession{
			partID:     req.PartitionID,
			epoch:      localEpoch,
			lastAccess: now,
		}
		var replaced []*partSnapReadSession
		err := g.rt.WithEngine(func(shard.Engine) error {
			if g.rt.Closed() {
				return engine.ErrEngineClosed
			}
			if g.rt.Wiping() || g.rt.Installing() {
				return ErrNeedCatchup
			}
			p := g.partition(req.PartitionID)
			if p == nil {
				return ErrPartNotFound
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
				s.pebbleSnap = snap
				s.snapSeq = partition.PartitionSeq(meta.AppliedPartitionSeq)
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
				s.memSnap = snap
				s.snapSeq = partition.PartitionSeq(meta.AppliedPartitionSeq)
			} else {
				return ErrPartNotFound
			}

			// Register s strictly inside WithEngine so Close/WipeForInstall
			// cannot race past closeAllMigrationSessions and miss this session.
			g.partMigMu.Lock()
			if g.rt.Closed() || g.rt.Wiping() || g.rt.Installing() {
				closed := g.rt.Closed()
				g.partMigMu.Unlock()
				s.closeLocked()
				if closed {
					return engine.ErrEngineClosed
				}
				return ErrNeedCatchup
			}
			replaced = g.detachPartSnapReadsForPartitionLocked(req.PartitionID)
			if len(g.partSnapReads) >= maxPartSnapReadSessions {
				g.partMigMu.Unlock()
				s.closeLocked()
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
			if g.partSnapReads == nil {
				g.partSnapReads = make(map[uint64]*partSnapReadSession)
			}
			g.partSnapReads[s.id] = s
			g.partMigMu.Unlock()
			return nil
		})
		for _, rs := range replaced {
			rs.closeLocked()
		}
		if err != nil {
			return PartSnapReadResp{}, mapKVShardErr(err)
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

	// Panic/error-safe cleanup: if a freshly opened SnapID=0 session fails or
	// panics before returning its response, detach and close it immediately so
	// its snapshot pin never leaks.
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
		done       = true
		usedBytes  int
	)

	collect := func(k, v []byte) bool {
		entryBytes := len(k) + len(v)
		if len(entries) > 0 && usedBytes+entryBytes > maxBytes {
			nextCursor = bytes.Clone(k)
			done = false
			return false
		}
		entries = append(entries, PartSnapEntry{
			Key:   bytes.Clone(k),
			Value: bytes.Clone(v),
		})
		usedBytes += entryBytes
		return true
	}

	// Pin the runtime engine open and serialize per-session iteration so
	// concurrent Close/WipeForInstall or duplicate RPCs cannot UAF the snapshot.
	readErr := g.rt.WithEngine(func(shard.Engine) error {
		sess.mu.Lock()
		defer sess.mu.Unlock()
		if sess.closed {
			return fmt.Errorf("%w: partition snapshot session %d closed", ErrCatchupAborted, sess.id)
		}

		if sess.pebbleSnap != nil {
			it, err := sess.pebbleSnap.NewIter(req.Cursor, nil)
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
				if !collect(it.LogicalKey(), v) {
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
			it, err := sess.memSnap.NewIter(req.Cursor, nil)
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
				if !collect(it.LogicalKey(), it.Value()) {
					break
				}
			}
			cerr := it.Close()
			it = nil
			if cerr != nil {
				return cerr
			}
		}

		if done {
			sess.closed = true
			sess.closeUnlocked()
		}
		return nil
	})
	if readErr != nil {
		return PartSnapReadResp{}, mapKVShardErr(readErr)
	}

	if done {
		g.partMigMu.Lock()
		delete(g.partSnapReads, sess.id)
		g.partMigMu.Unlock()
	}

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

// InstallPartitionSnapshotChunk stages one logical snapshot chunk on the
// destination group primary. When req.Final is true, it flushes any pending
// prior-epoch apply entries, imports the partition into pebblepool in
// StateStaging under a fresh monotonic incarnation, reopens the staging
// handle/table, and quorum-commits PartOpSnapInstall via PacificA WAL.
func (g *KVGroup) InstallPartitionSnapshotChunk(ctx context.Context, req PartSnapInstallReq) (PartSnapInstallResp, error) {
	return g.installOrStagePartitionSnapshotChunk(ctx, req, true, nil, nil)
}

// InstallPartitionSnapshotChunkWithFollowers executes InstallPartitionSnapshotChunk
// with stageFollowers invoked strictly inside migMu AFTER all primary epoch,
// state, sequence, TargetGen, and chunk-ordering guards pass and BEFORE
// mutating primary staging state or committing kvPartOpSnapInstall in the WAL.
func (g *KVGroup) InstallPartitionSnapshotChunkWithFollowers(
	ctx context.Context,
	req PartSnapInstallReq,
	stageFollowers func(context.Context, PartSnapInstallReq) error,
) (PartSnapInstallResp, error) {
	return g.installOrStagePartitionSnapshotChunk(ctx, req, true, stageFollowers, nil)
}

// StagePartitionSnapshotChunk performs the follower-side local pre-staging of
// one logical partition snapshot chunk (buffering and, on Final=true, importing
// into pebblepool in StateStaging with AppliedGroupLSN=0) WITHOUT staging or
// committing kvPartOpSnapInstall in the WAL.
func (g *KVGroup) StagePartitionSnapshotChunk(ctx context.Context, req PartSnapInstallReq) (PartSnapInstallResp, error) {
	return g.installOrStagePartitionSnapshotChunk(ctx, req, false, nil, nil)
}

// StagePartitionSnapshotChunkWithVerify is like StagePartitionSnapshotChunk,
// invoking verifyFollower both upfront and inside snapImportMu +
// PauseAndDrainApply immediately before ImportPartition so mid-flight promotion
// or term changes fail closed without overwriting primary data.
func (g *KVGroup) StagePartitionSnapshotChunkWithVerify(
	ctx context.Context,
	req PartSnapInstallReq,
	verifyFollower func() error,
) (PartSnapInstallResp, error) {
	return g.installOrStagePartitionSnapshotChunk(ctx, req, false, nil, verifyFollower)
}

func (g *KVGroup) validateSnapInstallEligibility(req PartSnapInstallReq) (*kvGroupPartition, uint64, error) {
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
			// P0-1: On the same epoch, never allow a delayed snapshot carrying
			// a strictly older SnapSeq to overwrite already-installed tail/snap
			// progress (e.g., delayed SnapInstall(seq=10) after tail 11..20).
			if localEpoch == req.ExpectedEpoch {
				curSeq := committedSeq
				if existing.tbl != nil {
					if tblSeq := existing.tbl.LastPartitionSeq(); tblSeq > curSeq {
						curSeq = tblSeq
					}
				}
				if req.SnapSeq < curSeq {
					return nil, 0, ErrPartStaleEpoch
				}
			}
		}
	}
	return existing, existingGen, nil
}

func (g *KVGroup) hasPendingApplyForPartition(partID partition.PartitionID) bool {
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

func validatePartSnapEntriesSorted(entries []PartSnapEntry) error {
	for i := 1; i < len(entries); i++ {
		if bytes.Compare(entries[i-1].Key, entries[i].Key) >= 0 {
			return pebblepool.ErrUnsortedKeys
		}
	}
	return nil
}

func (g *KVGroup) installOrStagePartitionSnapshotChunk(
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
	if err := validatePartSnapEntriesSorted(req.Entries); err != nil {
		return PartSnapInstallResp{}, err
	}

	migMu := g.migMuFor(req.PartitionID)
	migMu.Lock()
	defer migMu.Unlock()

	existing, existingGen, err := g.validateSnapInstallEligibility(req)
	if err != nil {
		return PartSnapInstallResp{}, err
	}

	key := partSnapInstallKey{partID: req.PartitionID, snapID: req.SnapID}
	now := g.clock.MonoNow()

	// Pre-validate TargetGen, buffer compatibility, and idempotent retry state
	// BEFORE fanning out to followers so stale or invalid chunks never pollute
	// followers or mutate local staging state on failure.
	var (
		preCompleted    partSnapCompletedRecord
		hasPreCompleted bool
		preAborted      []*partSnapInstallBuffer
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
			// Higher TargetGen resets staging state so the new stream must begin at ChunkIndex == 0.
			if req.ChunkIndex > 0 {
				preErr = fmt.Errorf("%w: non-zero snapshot chunk %d without staging buffer", ErrCatchupAborted, req.ChunkIndex)
			}
		} else if buf := g.partSnapInstalls[key]; buf != nil {
			if buf.epoch != req.ExpectedEpoch || (req.TargetGen > 0 && buf.targetGen != 0 && buf.targetGen != req.TargetGen) {
				delete(g.partSnapInstalls, key)
				preAborted = append(preAborted, buf)
				preErr = ErrPartStaleEpoch
			} else if isDup, idxErr := buf.checkChunkIndex(req); idxErr != nil {
				delete(g.partSnapInstalls, key)
				preAborted = append(preAborted, buf)
				preErr = idxErr
			} else if !isDup && len(req.Entries) > 0 && len(buf.lastKey) > 0 && bytes.Compare(buf.lastKey, req.Entries[0].Key) >= 0 {
				if !buf.matchesLastChunk(req.Entries) {
					delete(g.partSnapInstalls, key)
					preAborted = append(preAborted, buf)
					preErr = pebblepool.ErrUnsortedKeys
				}
			}
		} else if req.ChunkIndex > 0 {
			preErr = fmt.Errorf("%w: non-zero snapshot chunk %d without staging buffer", ErrCatchupAborted, req.ChunkIndex)
		}
	}
	g.partMigMu.Unlock()
	abortPartSnapInstallBuffers(preAborted)
	if preErr != nil {
		return PartSnapInstallResp{}, preErr
	}

	// Check if this replica ALREADY imported this exact completed snapshot.
	if hasPreCompleted {
		localMatches := false
		if p := g.partition(req.PartitionID); p != nil && p.rawEng != nil {
			m := p.rawEng.Meta()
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
			if _, err := g.stageAndCommitControlOp(ctx, req.PartitionID, req.ExpectedEpoch, req.SnapSeq, kvPartControlOp{
				op:          kvPartOpSnapInstall,
				snapSeq:     req.SnapSeq,
				snapEpoch:   req.ExpectedEpoch,
				incarnation: preCompleted.incarnation,
				targetGen:   effGen,
				snapDigest:  preCompleted.digest,
			}); err != nil {
				return PartSnapInstallResp{}, err
			}
			return PartSnapInstallResp{DurableSeq: req.SnapSeq, SnapInstalled: true}, nil
		}
	}

	// Primary fans out to followers strictly AFTER primary validation passes
	// and BEFORE mutating primary staging state.
	if stageFollowers != nil {
		if err := stageFollowers(ctx, req); err != nil {
			return PartSnapInstallResp{}, err
		}
	}

	var (
		effGen            uint64
		updateExistingGen bool
		buf               *partSnapInstallBuffer
		toAbort           []*partSnapInstallBuffer
		lookupErr         error
		isDuplicateChunk  bool
		lastChunkMeta     = makePartSnapChunkMeta(req.Entries)
	)
	g.partMigMu.Lock()
	toAbort = g.evictExpiredPartSnapInstallsLocked(now)
	if g.partSnapInstalls == nil {
		g.partSnapInstalls = make(map[partSnapInstallKey]*partSnapInstallBuffer)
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
			// Fail closed: staging buffer was evicted or never opened at ChunkIndex == 0.
			// Never silently open a fresh empty importer for a non-zero chunk.
			lookupErr = fmt.Errorf("%w: non-zero snapshot chunk %d without staging buffer", ErrCatchupAborted, req.ChunkIndex)
		} else {
			// Starting a fresh SnapID at ChunkIndex == 0 supersedes any older
			// abandoned incomplete install buffer for the same partition.
			toAbort = append(toAbort, g.detachOtherPartSnapInstallsForPartitionLocked(req.PartitionID, req.SnapID)...)
			effGen = max(curGen, req.TargetGen)
		}
	}
	g.partMigMu.Unlock()
	abortPartSnapInstallBuffers(toAbort)
	if lookupErr != nil {
		return PartSnapInstallResp{}, lookupErr
	}

	// Never hold partMigMu across NewPartitionImporter / NewMemPartitionImporter,
	// and register the new buffer strictly inside WithEngine so Close/WipeForInstall
	// cannot race past closeAllMigrationSessions and miss this importer.
	if buf == nil {
		var createdBuf *partSnapInstallBuffer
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
			cand := &partSnapInstallBuffer{
				epoch:       req.ExpectedEpoch,
				targetGen:   req.TargetGen,
				lastAccess:  now,
				inUse:       true,
				importer:    pebImp,
				memImporter: memImp,
				digest:      newPartSnapDigestState(),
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
				g.partSnapInstalls = make(map[partSnapInstallKey]*partSnapInstallBuffer)
			}
			g.partSnapInstalls[key] = cand
			g.partMigMu.Unlock()
			createdBuf = cand
			return nil
		})
		if impErr != nil {
			return PartSnapInstallResp{}, mapKVShardErr(impErr)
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

	// Panic-safe cleanup: if a panic unwinds while mutating buf (mid-Add or
	// mid-Finish), detach and abort buf so no partially written SST or closed
	// importer survives in partSnapInstalls. If a concurrent reclaim, TargetGen
	// bump, or group reset detached buf while inUse was true, abort it here so
	// its staging files and importer pins never leak.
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
			buf.abort()
		}
	}()

	if !isDuplicateChunk && len(req.Entries) > 0 && len(buf.lastKey) > 0 && bytes.Compare(buf.lastKey, req.Entries[0].Key) >= 0 {
		if buf.matchesLastChunk(req.Entries) {
			isDuplicateChunk = true
		} else {
			detachAndAbortBuf()
			return PartSnapInstallResp{}, pebblepool.ErrUnsortedKeys
		}
	}

	// Stream entries directly into the on-disk SST importer outside partMigMu
	// while still serialized per-partition by migMu.
	if !isDuplicateChunk {
		if len(req.Entries) > 0 {
			mutatingBuf = true
			for _, ent := range req.Entries {
				var addErr error
				if buf.importer != nil {
					addErr = buf.importer.Add(ent.Key, ent.Value)
				} else if buf.memImporter != nil {
					addErr = buf.memImporter.Add(ent.Key, ent.Value)
				} else {
					addErr = engine.ErrEngineClosed
				}
				if addErr != nil {
					mutatingBuf = false
					detachAndAbortBuf()
					return PartSnapInstallResp{}, mapKVShardErr(addErr)
				}
				buf.digest.add(ent.Key, ent.Value)
			}
			buf.lastKey = bytes.Clone(req.Entries[len(req.Entries)-1].Key)
			buf.hasLastChunk = true
			buf.lastChunkFirstKey = bytes.Clone(req.Entries[0].Key)
			buf.lastChunkLastKey = buf.lastKey
			buf.lastChunkCount = uint64(len(req.Entries))
			buf.lastChunkHash = lastChunkMeta.digest
			mutatingBuf = false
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

	snapDigest := buf.digest.finalize()
	resetGenBefore := g.rt.ResetGen()

	// P0-3: Drain any previously committed deferred apply entries (e.g. an
	// earlier epoch's PartOpFreeze / PartOpReclaim on a G1->G2->G1 bounce-back)
	// BEFORE importing the new epoch's snapshot into pebblepool. Keep buf intact
	// if this fails or ctx cancels so retries remain idempotent.
	if err := g.FlushPendingReplicatedContext(ctx); err != nil {
		return PartSnapInstallResp{}, err
	}

	var (
		stats           pebblepool.ImportStats
		reopened        *kvGroupPartition
		finishAttempted bool
	)
	err = g.rt.WithEngine(func(shard.Engine) error {
		g.snapImportMu.Lock()
		defer g.snapImportMu.Unlock()

		// P0-3: Pause and drain background Apply while holding snapImportMu
		// (matching PinSnapshotWithHandle's KVGroupSnapImport -> RuntimeApplyState
		// lock order) and re-verify resetGen, follower mode/term, partition
		// eligibility, and zero pending apply entries before mutating pebblepool.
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
		// Check caller cancellation BEFORE invoking one-shot Finish so a
		// cancelled sibling fan-out leaves buf + temp SSTs intact for retry.
		if err := ctx.Err(); err != nil {
			return contextCauseOrErr(ctx)
		}
		g.partMigMu.Lock()
		attached := g.partSnapInstalls[key] == buf
		g.partMigMu.Unlock()
		if !attached {
			return ErrNeedCatchup
		}

		// Leave meta.AppliedGroupLSN = 0 until PartOpSnapInstall commits and
		// applies so restart recovery distinguishes an uncommitted local import
		// from a committed PartOpSnapInstall (P1-A).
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

		finishAttempted = true
		mutatingBuf = true
		finishCtx := context.WithoutCancel(ctx)
		var impErr error
		if buf.importer != nil {
			stats, impErr = buf.importer.Finish(finishCtx, meta, pebblepool.ImportOptions{})
		} else if buf.memImporter != nil {
			stats, impErr = buf.memImporter.Finish(finishCtx, meta, pebblepool.ImportOptions{})
		} else {
			return engine.ErrEngineClosed
		}
		if impErr != nil {
			return impErr
		}
		var openErr error
		reopened, openErr = g.reopenPartitionAfterImport(req.PartitionID, req.ExpectedEpoch, req.SnapSeq, effGen, snapDigest, false)
		return openErr
	})
	if err != nil {
		if finishAttempted {
			// Finish is one-shot and already released/closed the importer;
			// remove the dead buffer so subsequent retries do not hit ErrClosed.
			mutatingBuf = false
			detachAndAbortBuf()
		}
		return PartSnapInstallResp{}, mapKVShardErr(err)
	}
	if reopened != nil && effGen > 0 {
		reopened.mu.Lock()
		if effGen > reopened.stagingTargetGen {
			reopened.stagingTargetGen = effGen
		}
		reopened.mu.Unlock()
	}

	// Atomically transition key from in-flight partSnapInstalls to
	// partSnapCompleted ONLY after Finish + reopenPartitionAfterImport succeeded.
	g.partMigMu.Lock()
	if g.partSnapInstalls[key] == buf {
		delete(g.partSnapInstalls, key)
	}
	if g.partSnapCompleted == nil {
		g.partSnapCompleted = make(map[partSnapInstallKey]partSnapCompletedRecord)
	}
	g.partSnapCompleted[key] = partSnapCompletedRecord{
		epoch:           req.ExpectedEpoch,
		snapSeq:         req.SnapSeq,
		targetGen:       effGen,
		incarnation:     stats.Incarnation,
		digest:          snapDigest,
		lastChunk:       lastChunkMeta,
		finalChunkIndex: req.ChunkIndex,
		lastAccess:      g.clock.MonoNow(),
	}
	g.partMigMu.Unlock()
	mutatingBuf = false

	if !commitWAL {
		return PartSnapInstallResp{
			DurableSeq:    0,
			SnapInstalled: false,
		}, nil
	}

	if _, err := g.stageAndCommitControlOp(ctx, req.PartitionID, req.ExpectedEpoch, req.SnapSeq, kvPartControlOp{
		op:          kvPartOpSnapInstall,
		snapSeq:     req.SnapSeq,
		snapEpoch:   req.ExpectedEpoch,
		incarnation: stats.Incarnation,
		targetGen:   effGen,
		snapDigest:  snapDigest,
	}); err != nil {
		return PartSnapInstallResp{}, err
	}

	return PartSnapInstallResp{
		DurableSeq:    req.SnapSeq,
		SnapInstalled: true,
	}, nil
}

var (
	errTailGapNeedCatchup = errors.New("cluster: partition tail gap requires snapshot catchup")
	errTailBudgetReached  = errors.New("cluster: partition tail byte budget reached")
)

// FetchPartitionTail reads strictly committed (<= rt.CommittedLSN())
// RecPartitionBatch data records for req.PartitionID with FirstSeq > req.AfterSeq
// from the group WAL. Returns ErrNeedCatchup if the WAL was already reclaimed
// past req.AfterSeq.
func (g *KVGroup) FetchPartitionTail(ctx context.Context, req PartTailFetchReq) (PartTailFetchResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return PartTailFetchResp{}, contextCauseOrErr(ctx)
	}
	if !req.PartitionID.Valid() {
		return PartTailFetchResp{}, partition.ErrInvalidPartitionID
	}
	if !req.OwnershipEpoch.Valid() {
		return PartTailFetchResp{}, partition.ErrInvalidOwnershipEpoch
	}
	if g.rt.Closed() {
		return PartTailFetchResp{}, engine.ErrEngineClosed
	}
	if g.rt.Fenced() {
		return PartTailFetchResp{}, engine.ErrFenced
	}
	if err := g.rt.UnhealthyError(); err != nil {
		return PartTailFetchResp{}, err
	}

	part := g.partition(req.PartitionID)
	if part == nil {
		return PartTailFetchResp{}, ErrPartNotFound
	}
	part.mu.RLock()
	if part.reclaimed {
		part.mu.RUnlock()
		return PartTailFetchResp{}, ErrPartReclaimed
	}
	localEpoch := part.localEpoch
	frozen := part.frozen
	frozenAtSeq := part.frozenAtSeq
	committedSeq := part.committedSeq
	part.mu.RUnlock()

	if err := mapPartEpochErr(partition.ValidateOwner(req.OwnershipEpoch, localEpoch)); err != nil {
		return PartTailFetchResp{}, err
	}

	if req.AfterSeq >= committedSeq {
		return PartTailFetchResp{
			CommittedSeq: committedSeq,
			Frozen:       frozen,
			FrozenAtSeq:  frozenAtSeq,
		}, nil
	}

	committedLSN := g.rt.CommittedLSN()
	if g.wal == nil || committedLSN == 0 {
		return PartTailFetchResp{}, ErrNeedCatchup
	}

	fromLSN := g.wal.ShardMinRetainedLSN(g.groupID)
	if fromLSN == 0 {
		fromLSN = 1
	}
	if fromLSN > committedLSN {
		return PartTailFetchResp{}, ErrNeedCatchup
	}

	maxBytes := int(req.MaxBytes)
	if maxBytes <= 0 {
		maxBytes = defaultPartTailFetchBytes
	}

	var (
		batches      []PartTailBatch
		usedBytes    int
		expectedSeq  = req.AfterSeq + 1
		lastBatchSeq partition.PartitionSeq
	)

	err := g.wal.ReplayShardRangeContext(ctx, g.groupID, fromLSN, committedLSN, wal.ReplayLimits{}, func(rec wal.Record) error {
		if rec.Type != wal.RecPartitionBatch || rec.LSN > committedLSN {
			return nil
		}
		env, decErr := partition.DecodeEnvelope(rec.Payload, true)
		if decErr != nil {
			return decErr
		}
		if env.PartitionID != req.PartitionID || isKVPartControlPayload(env.Payload) {
			return nil
		}
		lastSeq, seqErr := env.LastSeq()
		if seqErr != nil {
			return seqErr
		}
		if lastSeq <= req.AfterSeq {
			return nil
		}
		if env.FirstSeq > expectedSeq {
			return errTailGapNeedCatchup
		}
		if env.FirstSeq < expectedSeq {
			return fmt.Errorf("%w: overlapping batch first=%d want=%d", ErrPartSeqGap, env.FirstSeq, expectedSeq)
		}
		if len(batches) > 0 && usedBytes+len(env.Payload) > maxBytes {
			return errTailBudgetReached
		}
		batches = append(batches, PartTailBatch{
			FirstSeq:   env.FirstSeq,
			BatchCount: env.BatchCount,
			Payload:    bytes.Clone(env.Payload),
		})
		usedBytes += len(env.Payload)
		expectedSeq = lastSeq + 1
		if lastSeq > lastBatchSeq {
			lastBatchSeq = lastSeq
		}
		return nil
	})
	if errors.Is(err, errTailBudgetReached) {
		err = nil
	}
	if errors.Is(err, errTailGapNeedCatchup) {
		return PartTailFetchResp{}, ErrNeedCatchup
	}
	if err != nil {
		return PartTailFetchResp{}, err
	}
	if len(batches) == 0 && req.AfterSeq < committedSeq {
		return PartTailFetchResp{}, ErrNeedCatchup
	}
	if lastBatchSeq > committedSeq {
		committedSeq = lastBatchSeq
	}

	return PartTailFetchResp{
		Batches:      batches,
		CommittedSeq: committedSeq,
		Frozen:       frozen,
		FrozenAtSeq:  frozenAtSeq,
	}, nil
}

// InstallPartitionTail validates contiguous FirstSeq on req.Batches, re-wraps
// each payload into a fresh RecPartitionBatch for the destination group WAL
// preserving original PartitionSeq, and waits for PacificA quorum commit.
func (g *KVGroup) InstallPartitionTail(ctx context.Context, req PartTailInstallReq) (PartTailInstallResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return PartTailInstallResp{}, contextCauseOrErr(ctx)
	}
	if !req.PartitionID.Valid() {
		return PartTailInstallResp{}, partition.ErrInvalidPartitionID
	}
	if !req.ExpectedEpoch.Valid() {
		return PartTailInstallResp{}, partition.ErrInvalidOwnershipEpoch
	}
	if g.rt.Closed() {
		return PartTailInstallResp{}, engine.ErrEngineClosed
	}
	if g.rt.Fenced() {
		return PartTailInstallResp{}, engine.ErrFenced
	}
	if err := g.rt.UnhealthyError(); err != nil {
		return PartTailInstallResp{}, err
	}

	migMu := g.migMuFor(req.PartitionID)
	migMu.Lock()
	defer migMu.Unlock()

	part := g.partition(req.PartitionID)
	if part == nil {
		return PartTailInstallResp{}, ErrPartNotFound
	}
	part.mu.RLock()
	if part.reclaimed {
		part.mu.RUnlock()
		return PartTailInstallResp{}, ErrPartReclaimed
	}
	// P0-5 / P1-3: Strictly staging guard — never allow tail installation onto an
	// active, frozen, freeze-fencing, CP-activated, or older-than-known-CP epoch partition.
	if part.active ||
		part.frozen ||
		part.freezeFencing ||
		(part.localEpoch.Valid() && part.cpActivatedEpoch >= part.localEpoch) {
		part.mu.RUnlock()
		return PartTailInstallResp{}, ErrPartStaleEpoch
	}
	if !part.snapInstalled {
		part.mu.RUnlock()
		return PartTailInstallResp{}, ErrNeedCatchup
	}
	if part.snapEpoch != req.ExpectedEpoch {
		part.mu.RUnlock()
		return PartTailInstallResp{}, ErrPartStaleEpoch
	}
	localEpoch := part.localEpoch
	part.mu.RUnlock()
	if req.ExpectedEpoch < g.cpKnownEpochFor(req.PartitionID) {
		return PartTailInstallResp{}, ErrPartStaleEpoch
	}
	if g.cpActivatedEpochFor(req.PartitionID) >= req.ExpectedEpoch {
		return PartTailInstallResp{}, ErrPartStaleEpoch
	}
	if err := mapPartEpochErr(partition.ValidateOwner(req.ExpectedEpoch, localEpoch)); err != nil {
		return PartTailInstallResp{}, err
	}
	if req.TargetGen > 0 {
		curGen := g.effectiveStagingGen(req.PartitionID, part)
		if curGen > 0 && req.TargetGen < curGen {
			return PartTailInstallResp{}, ErrPartStaleEpoch
		}
		if req.TargetGen > curGen {
			g.advanceStagingGen(req.PartitionID, part, req.TargetGen, true)
		}
	}

	// Pipeline tail batches in bounded windows so WAL group-commit and
	// PacificA replication coalesce contiguous tail records instead of paying
	// one serial RF3 fsync round-trip per single mutation batch.
	const tailInstallPipelineWindow = 256

	finishWindow := func(window []shard.Staged) error {
		if len(window) == 0 {
			return nil
		}
		var (
			firstErr error
			maxLSN   uint64
		)
		if len(window) == 1 {
			if err := g.rt.Finish(ctx, window[0]); err != nil {
				return mapKVShardErr(err)
			}
			maxLSN = window[0].ID.LSN
		} else {
			var (
				wg    sync.WaitGroup
				errMu sync.Mutex
			)
			wg.Add(len(window))
			for _, st := range window {
				s := st
				go func() {
					defer wg.Done()
					if fErr := g.rt.Finish(ctx, s); fErr != nil {
						errMu.Lock()
						if firstErr == nil {
							firstErr = mapKVShardErr(fErr)
						}
						errMu.Unlock()
					}
				}()
			}
			wg.Wait()
			if firstErr != nil {
				return firstErr
			}
			maxLSN = window[len(window)-1].ID.LSN
		}
		g.applyCommittedControlUpTo(maxLSN)
		if !g.deferEngineApply && !g.rt.CommitTracking() {
			if err := g.PersistAndApplyCommitted(); err != nil {
				return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, err)
			}
		}
		return nil
	}

	window := make([]shard.Staged, 0, min(len(req.Batches), tailInstallPipelineWindow))
	// Panic-safe drain: always finish any already-staged WAL records before
	// returning or unwinding so the replication Tail never sees an LSN gap.
	defer func() {
		if len(window) > 0 {
			_ = finishWindow(window)
		}
	}()

	var maxWantSeq partition.PartitionSeq
	for batchIdx, b := range req.Batches {
		if err := ctx.Err(); err != nil {
			return PartTailInstallResp{}, contextCauseOrErr(ctx)
		}
		if len(b.Payload) == 0 || isKVPartControlPayload(b.Payload) {
			return PartTailInstallResp{}, fmt.Errorf("%w: invalid tail batch payload", ErrInvalidMessage)
		}
		lastSeq, err := b.LastSeq()
		if err != nil {
			return PartTailInstallResp{}, err
		}
		if lastSeq > maxWantSeq {
			maxWantSeq = lastSeq
		}
		curSeq := part.tbl.LastPartitionSeq()
		if lastSeq <= curSeq {
			// Idempotent replay of already-installed batch.
			continue
		}
		if err := partition.ValidateContiguousNextSeq(curSeq, b.FirstSeq); err != nil {
			return PartTailInstallResp{}, fmt.Errorf("%w: tail batch first=%d after %d", ErrPartSeqGap, b.FirstSeq, curSeq)
		}

		encoded, err := partition.EncodeEnvelope(partition.MutationEnvelope{
			PartitionID:    req.PartitionID,
			OwnershipEpoch: req.ExpectedEpoch,
			FirstSeq:       b.FirstSeq,
			BatchCount:     b.BatchCount,
			Payload:        b.Payload,
		})
		if err != nil {
			return PartTailInstallResp{}, err
		}

		// P0-5: StageReplicatedEnvelope pre-validates DecodeMutations and
		// contiguity BEFORE invoking stageFn, and holds Table.rmu (rank 4)
		// BEFORE acquiring g.stageOrderMu -> Runtime.stageMu so there is ZERO
		// AB-BA deadlock with sibling writes and ZERO post-stage WAL divergence.
		var st shard.Staged
		err = g.rt.WithEngine(func(shard.Engine) error {
			_, _, stageEnvErr := part.tbl.StageReplicatedEnvelope(encoded, func(raw []byte, seq partition.PartitionSeq) (uint64, func(), error) {
				g.stageOrderMu.Lock()
				defer g.stageOrderMu.Unlock()

				var stageErr error
				st, stageErr = g.rt.Stage(raw)
				if stageErr != nil {
					return 0, nil, stageErr
				}
				ready := make(chan struct{})
				g.enqueueApplyEntry(kvGroupApplyEntry{
					lsn:          st.ID.LSN,
					partID:       req.PartitionID,
					isControl:    false,
					lastPartSeq:  seq,
					payloadBytes: int32(min(len(encoded), math.MaxInt32)),
					ready:        ready,
				})
				return st.ID.LSN, func() { close(ready) }, nil
			})
			return stageEnvErr
		})
		if err != nil {
			if errors.Is(err, partition.ErrNonContiguousSeq) {
				return PartTailInstallResp{}, fmt.Errorf("%w: %w", ErrPartSeqGap, err)
			}
			return PartTailInstallResp{}, mapKVShardErr(err)
		}
		window = append(window, st)
		if hook := g.afterTailStageHook.Load(); hook != nil {
			(*hook)(batchIdx)
		}
		if len(window) >= tailInstallPipelineWindow {
			batch := window
			window = window[:0]
			if err := finishWindow(batch); err != nil {
				return PartTailInstallResp{}, err
			}
		}
	}
	if len(window) > 0 {
		batch := window
		window = window[:0]
		if err := finishWindow(batch); err != nil {
			return PartTailInstallResp{}, err
		}
	}

	// Ensure committedSeq reflects every quorum-committed record (including
	// any idempotent replay of an earlier staged batch) and NEVER advertise an
	// uncommitted staged LastPartitionSeq as DurableSeq.
	g.applyCommittedControlUpTo(g.rt.CommittedLSN())
	part.mu.RLock()
	snapInstalled := part.snapInstalled
	durableSeq := part.committedSeq
	if snapInstalled && part.snapSeq > durableSeq {
		durableSeq = part.snapSeq
	}
	part.mu.RUnlock()
	if snapInstalled {
		if applied := part.tbl.AppliedPartitionSeq(); applied > durableSeq {
			durableSeq = applied
		}
	}
	if maxWantSeq > 0 && durableSeq < maxWantSeq {
		return PartTailInstallResp{}, fmt.Errorf("%w: tail seq %d staged but not yet quorum committed (durable=%d)",
			engine.ErrMutationOutcomeUnknown, maxWantSeq, durableSeq)
	}

	return PartTailInstallResp{
		DurableSeq: durableSeq,
	}, nil
}

// FreezePartition validates ExpectedEpoch == localEpoch, immediately blocks new
// client writes AND linearizable reads, drains in-flight writes on PartitionID,
// replicates & quorum-commits PartOpFreeze(F), and returns FrozenAtSeq = F.
func (g *KVGroup) FreezePartition(ctx context.Context, req PartFreezeReq) (PartFreezeResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return PartFreezeResp{}, contextCauseOrErr(ctx)
	}
	if !req.PartitionID.Valid() {
		return PartFreezeResp{}, partition.ErrInvalidPartitionID
	}
	if !req.ExpectedEpoch.Valid() {
		return PartFreezeResp{}, partition.ErrInvalidOwnershipEpoch
	}
	if g.rt.Closed() {
		return PartFreezeResp{}, engine.ErrEngineClosed
	}
	if g.rt.Fenced() {
		return PartFreezeResp{}, engine.ErrFenced
	}
	if err := g.rt.UnhealthyError(); err != nil {
		return PartFreezeResp{}, err
	}

	migMu := g.migMuFor(req.PartitionID)
	migMu.Lock()
	defer migMu.Unlock()

	part := g.partition(req.PartitionID)
	if part == nil {
		return PartFreezeResp{}, ErrPartNotFound
	}

	part.mu.Lock()
	if part.reclaimed {
		part.mu.Unlock()
		return PartFreezeResp{}, ErrPartReclaimed
	}
	if err := mapPartEpochErr(partition.ValidateOwner(req.ExpectedEpoch, part.localEpoch)); err != nil {
		part.mu.Unlock()
		return PartFreezeResp{}, err
	}
	if part.frozen && part.frozenEpoch == req.ExpectedEpoch {
		seq := part.frozenAtSeq
		part.mu.Unlock()
		return PartFreezeResp{FrozenAtSeq: seq, Committed: true}, nil
	}
	// Immediately block all new client writes AND linearizable reads and bump
	// stateGen so any in-flight read fails recheckKVRead with ErrPartFrozen.
	part.freezeFencing = true
	part.freezeInProgress = true
	part.stateGen.Add(1)
	var drainCh chan struct{}
	if part.inFlightWrites > 0 {
		if part.writeDrainCh == nil {
			part.writeDrainCh = make(chan struct{})
		}
		drainCh = part.writeDrainCh
	}
	part.mu.Unlock()

	stagedOrCommitted := false
	defer func() {
		part.mu.Lock()
		part.freezeInProgress = false
		if !stagedOrCommitted && !part.frozen && !part.reclaimed {
			part.freezeFencing = false
			part.stateGen.Add(1)
		}
		part.mu.Unlock()
	}()

	if drainCh != nil {
		select {
		case <-drainCh:
		case <-ctx.Done():
			return PartFreezeResp{}, contextCauseOrErr(ctx)
		}
	}

	// P1-4: Re-verify partition state after draining in-flight writes in case
	// replication/failover changed epoch or reclaimed the partition while waiting.
	part.mu.RLock()
	if part.reclaimed {
		part.mu.RUnlock()
		return PartFreezeResp{}, ErrPartReclaimed
	}
	if part.frozen && part.frozenEpoch == req.ExpectedEpoch {
		seq := part.frozenAtSeq
		part.mu.RUnlock()
		stagedOrCommitted = true
		return PartFreezeResp{FrozenAtSeq: seq, Committed: true}, nil
	}
	if err := mapPartEpochErr(partition.ValidateOwner(req.ExpectedEpoch, part.localEpoch)); err != nil {
		part.mu.RUnlock()
		return PartFreezeResp{}, err
	}
	part.mu.RUnlock()

	frozenAtSeq := part.tbl.LastPartitionSeq()
	stagedOrCommitted = true
	_, err := g.stageAndCommitControlOp(ctx, req.PartitionID, req.ExpectedEpoch, frozenAtSeq, kvPartControlOp{
		op:          kvPartOpFreeze,
		frozenEpoch: req.ExpectedEpoch,
		frozenAtSeq: frozenAtSeq,
	})
	if err != nil {
		// Only release freezeFencing if the error is guaranteed pre-stage (not
		// ErrMutationOutcomeUnknown) and PartOpFreeze was not committed.
		if !errors.Is(err, engine.ErrMutationOutcomeUnknown) {
			stagedOrCommitted = false
		}
		return PartFreezeResp{}, err
	}

	return PartFreezeResp{
		FrozenAtSeq: frozenAtSeq,
		Committed:   true,
	}, nil
}

// PartitionStatus reports this group's local durable migration and ownership
// status for req.PartitionID.
func (g *KVGroup) PartitionStatus(_ context.Context, req PartStatusReq) (PartStatusResp, error) {
	if !req.PartitionID.Valid() {
		return PartStatusResp{}, partition.ErrInvalidPartitionID
	}
	if g.rt.Closed() {
		return PartStatusResp{}, engine.ErrEngineClosed
	}

	part := g.partition(req.PartitionID)
	if part == nil {
		return PartStatusResp{}, ErrPartNotFound
	}
	part.mu.RLock()
	resp := PartStatusResp{
		LocalEpoch:    part.localEpoch,
		Active:        part.active,
		Frozen:        part.frozen,
		FrozenAtSeq:   part.frozenAtSeq,
		Reclaimed:     part.reclaimed,
		SnapInstalled: part.snapInstalled,
		DurableSeq:    part.committedSeq,
	}
	if part.snapInstalled {
		resp.SnapEpoch = part.snapEpoch
	}
	if part.active || part.snapInstalled {
		if part.tbl != nil {
			if applied := part.tbl.AppliedPartitionSeq(); applied > resp.DurableSeq {
				resp.DurableSeq = applied
			}
		}
		if part.snapInstalled && part.snapSeq > resp.DurableSeq {
			resp.DurableSeq = part.snapSeq
		}
	}
	part.mu.RUnlock()
	return resp, nil
}

// ActivatePartition verifies the CP-epoch hard fence via cpVerify, replicates &
// quorum-commits PartOpActivate(Epoch, ExpectedSeq), sets localEpoch = Epoch and
// active = true, and keeps client writes/reads fenced until SyncPartitionsFromTable
// observes row.OwnerActivated == true for this Epoch.
func (g *KVGroup) ActivatePartition(ctx context.Context, req PartActivateReq, cpVerify func() error) (PartActivateResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return PartActivateResp{}, contextCauseOrErr(ctx)
	}
	if !req.PartitionID.Valid() {
		return PartActivateResp{}, partition.ErrInvalidPartitionID
	}
	if !req.Epoch.Valid() {
		return PartActivateResp{}, partition.ErrInvalidOwnershipEpoch
	}
	if g.rt.Closed() {
		return PartActivateResp{}, engine.ErrEngineClosed
	}
	if g.rt.Fenced() {
		return PartActivateResp{}, engine.ErrFenced
	}
	if err := g.rt.UnhealthyError(); err != nil {
		return PartActivateResp{}, err
	}

	if cpVerify != nil {
		if err := cpVerify(); err != nil {
			return PartActivateResp{}, err
		}
	}

	migMu := g.migMuFor(req.PartitionID)
	migMu.Lock()
	defer migMu.Unlock()

	part := g.partition(req.PartitionID)
	if part == nil {
		if req.ExpectedSeq > 0 {
			return PartActivateResp{}, ErrPartNotFound
		}
		var err error
		part, err = g.ensurePartition(ctx, req.PartitionID, req.Epoch, false, 0)
		if err != nil {
			return PartActivateResp{}, err
		}
	}

	part.mu.RLock()
	localEpoch := part.localEpoch
	active := part.active
	frozen := part.frozen
	reclaimed := part.reclaimed
	part.mu.RUnlock()

	if reclaimed {
		return PartActivateResp{}, ErrPartReclaimed
	}
	if localEpoch > req.Epoch {
		return PartActivateResp{}, ErrPartStaleEpoch
	}
	if req.TargetGen > 0 {
		curGen := g.effectiveStagingGen(req.PartitionID, part)
		if curGen > 0 && req.TargetGen < curGen {
			return PartActivateResp{}, ErrPartStaleEpoch
		}
		if req.TargetGen > curGen {
			g.advanceStagingGen(req.PartitionID, part, req.TargetGen, true)
		}
	}
	if active && !frozen && localEpoch == req.Epoch {
		return PartActivateResp{Activated: true}, nil
	}
	curSeq := part.tbl.LastPartitionSeq()
	if curSeq != req.ExpectedSeq {
		return PartActivateResp{}, fmt.Errorf("%w: activate expected seq %d, have %d", ErrPartSeqGap, req.ExpectedSeq, curSeq)
	}

	if _, err := g.stageAndCommitControlOp(ctx, req.PartitionID, req.Epoch, req.ExpectedSeq, kvPartControlOp{
		op:          kvPartOpActivate,
		epoch:       req.Epoch,
		expectedSeq: req.ExpectedSeq,
	}); err != nil {
		return PartActivateResp{}, err
	}
	return PartActivateResp{Activated: true}, nil
}

// UnfreezePartition CAS-checks ExpectedEpoch == localEpoch and replicates &
// quorum-commits PartOpUnfreeze(ExpectedEpoch, NewEpoch).
func (g *KVGroup) UnfreezePartition(ctx context.Context, req PartUnfreezeReq) (PartUnfreezeResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return PartUnfreezeResp{}, contextCauseOrErr(ctx)
	}
	if !req.PartitionID.Valid() {
		return PartUnfreezeResp{}, partition.ErrInvalidPartitionID
	}
	if !req.ExpectedEpoch.Valid() || !req.NewEpoch.Valid() || req.NewEpoch <= req.ExpectedEpoch {
		return PartUnfreezeResp{}, partition.ErrInvalidOwnershipEpoch
	}
	if g.rt.Closed() {
		return PartUnfreezeResp{}, engine.ErrEngineClosed
	}
	if g.rt.Fenced() {
		return PartUnfreezeResp{}, engine.ErrFenced
	}
	if err := g.rt.UnhealthyError(); err != nil {
		return PartUnfreezeResp{}, err
	}

	migMu := g.migMuFor(req.PartitionID)
	migMu.Lock()
	defer migMu.Unlock()

	part := g.partition(req.PartitionID)
	if part == nil {
		return PartUnfreezeResp{}, ErrPartNotFound
	}

	part.mu.RLock()
	if part.reclaimed {
		part.mu.RUnlock()
		return PartUnfreezeResp{}, ErrPartReclaimed
	}
	if !part.frozen && !part.freezeFencing && part.active && part.localEpoch == req.NewEpoch {
		part.mu.RUnlock()
		return PartUnfreezeResp{Unfrozen: true}, nil
	}
	localEpoch := part.localEpoch
	part.mu.RUnlock()

	if err := mapPartEpochErr(partition.ValidateOwner(req.ExpectedEpoch, localEpoch)); err != nil {
		return PartUnfreezeResp{}, err
	}

	curSeq := part.tbl.LastPartitionSeq()
	if _, err := g.stageAndCommitControlOp(ctx, req.PartitionID, req.NewEpoch, curSeq, kvPartControlOp{
		op:            kvPartOpUnfreeze,
		expectedEpoch: req.ExpectedEpoch,
		newEpoch:      req.NewEpoch,
	}); err != nil {
		return PartUnfreezeResp{}, err
	}
	return PartUnfreezeResp{Unfrozen: true}, nil
}

// ReclaimPartition validates localEpoch < ReclaimBelowEpoch, replicates &
// quorum-commits PartOpReclaim, and hides & schedules async DeleteRange.
func (g *KVGroup) ReclaimPartition(ctx context.Context, req PartReclaimReq) (PartReclaimResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return PartReclaimResp{}, contextCauseOrErr(ctx)
	}
	if !req.PartitionID.Valid() {
		return PartReclaimResp{}, partition.ErrInvalidPartitionID
	}
	if !req.ReclaimBelowEpoch.Valid() {
		return PartReclaimResp{}, partition.ErrInvalidOwnershipEpoch
	}
	if g.rt.Closed() {
		return PartReclaimResp{}, engine.ErrEngineClosed
	}
	if g.rt.Fenced() {
		return PartReclaimResp{}, engine.ErrFenced
	}
	if err := g.rt.UnhealthyError(); err != nil {
		return PartReclaimResp{}, err
	}

	migMu := g.migMuFor(req.PartitionID)
	migMu.Lock()
	defer migMu.Unlock()

	part := g.partition(req.PartitionID)
	var (
		reclaimed     bool
		localEpoch    partition.OwnershipEpoch
		snapInstalled bool
		snapEpoch     partition.OwnershipEpoch
	)
	if part != nil {
		part.mu.RLock()
		reclaimed = part.reclaimed
		localEpoch = part.localEpoch
		snapInstalled = part.snapInstalled
		snapEpoch = part.snapEpoch
		part.mu.RUnlock()
	}
	if part == nil || reclaimed {
		if req.TargetGen > 0 {
			if curGen := g.effectiveStagingGen(req.PartitionID, part); curGen > 0 && req.TargetGen < curGen {
				return PartReclaimResp{}, ErrPartStaleEpoch
			}
		}
		g.partMigMu.Lock()
		aborted := g.clearPartSnapInstallsBelowEpochLocked(req.PartitionID, req.ReclaimBelowEpoch)
		detachedReads := g.detachPartSnapReadsBelowEpochLocked(req.PartitionID, req.ReclaimBelowEpoch)
		g.partMigMu.Unlock()
		abortPartSnapInstallBuffers(aborted)
		for _, rs := range detachedReads {
			rs.closeLocked()
		}
		if g.reclaimedBelowFor(req.PartitionID) < req.ReclaimBelowEpoch {
			var curSeq partition.PartitionSeq
			if part != nil && part.tbl != nil {
				curSeq = part.tbl.LastPartitionSeq()
			}
			if _, err := g.stageAndCommitControlOp(ctx, req.PartitionID, req.ReclaimBelowEpoch, curSeq, kvPartControlOp{
				op:                kvPartOpReclaim,
				reclaimBelowEpoch: req.ReclaimBelowEpoch,
			}); err != nil {
				return PartReclaimResp{}, err
			}
		}
		return PartReclaimResp{Reclaimed: true}, nil
	}

	if localEpoch >= req.ReclaimBelowEpoch {
		return PartReclaimResp{}, ErrPartStaleEpoch
	}
	if req.ExpectedLocalEpoch > 0 && localEpoch != req.ExpectedLocalEpoch {
		return PartReclaimResp{}, ErrPartStaleEpoch
	}
	if req.ExpectedSnapEpoch > 0 && (!snapInstalled || snapEpoch != req.ExpectedSnapEpoch) {
		return PartReclaimResp{}, ErrPartStaleEpoch
	}
	if req.TargetGen > 0 {
		if curGen := g.effectiveStagingGen(req.PartitionID, part); curGen > 0 && req.TargetGen < curGen {
			return PartReclaimResp{}, ErrPartStaleEpoch
		}
	}

	curSeq := part.tbl.LastPartitionSeq()
	if _, err := g.stageAndCommitControlOp(ctx, req.PartitionID, req.ReclaimBelowEpoch, curSeq, kvPartControlOp{
		op:                kvPartOpReclaim,
		reclaimBelowEpoch: req.ReclaimBelowEpoch,
	}); err != nil {
		return PartReclaimResp{}, err
	}
	g.partMigMu.Lock()
	aborted := g.clearPartSnapInstallsBelowEpochLocked(req.PartitionID, req.ReclaimBelowEpoch)
	detachedReads := g.detachPartSnapReadsBelowEpochLocked(req.PartitionID, req.ReclaimBelowEpoch)
	g.partMigMu.Unlock()
	abortPartSnapInstallBuffers(aborted)
	for _, rs := range detachedReads {
		rs.closeLocked()
	}
	// P2-3: Verify PartOpReclaim actually reclaimed the partition rather than
	// turning into a no-op because of a concurrent epoch bump.
	if cur := g.partition(req.PartitionID); cur != nil {
		cur.mu.RLock()
		reclaimed := cur.reclaimed
		ep := cur.localEpoch
		cur.mu.RUnlock()
		if !reclaimed && ep >= req.ReclaimBelowEpoch {
			return PartReclaimResp{}, ErrPartStaleEpoch
		}
	}
	return PartReclaimResp{Reclaimed: true}, nil
}

func mapPartEpochErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, partition.ErrStaleOwnershipEpoch) {
		return ErrPartStaleEpoch
	}
	if errors.Is(err, partition.ErrFutureOwnershipEpoch) {
		return ErrPartFutureEpoch
	}
	return err
}

// Ensure io import is used if needed elsewhere.
var _ = io.EOF
