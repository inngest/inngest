package cluster

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

const (
	// kvPartControlTag distinguishes replicated partition control ops from KV
	// data mutation batches (whose first opcode byte is kvengine.OpPut..OpDeleteListItems, 1..6)
	// inside wal.RecPartitionBatch envelopes.
	kvPartControlTag byte = 0xF0

	kvPartOpInit        byte = 1 // [tag:1][op:1][epoch:8] = 10B
	kvPartOpSnapInstall byte = 2 // [tag:1][op:1][snapSeq:8][snapEpoch:8][incarnation:8] = 26B
	kvPartOpFreeze      byte = 3 // [tag:1][op:1][frozenEpoch:8][frozenAtSeq:8] = 18B
	kvPartOpUnfreeze    byte = 4 // [tag:1][op:1][expectedEpoch:8][newEpoch:8] = 18B
	kvPartOpActivate    byte = 5 // [tag:1][op:1][epoch:8][expectedSeq:8] = 18B
	kvPartOpReclaim     byte = 6 // [tag:1][op:1][reclaimBelowEpoch:8] = 10B

	defaultPartSnapChunkBytes = 1 << 20
	defaultPartTailFetchBytes = 1 << 20

	maxPartSnapReadSessions = 64
	maxPartSnapInstallBytes = 64 << 20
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
		buf := make([]byte, 26)
		buf[0] = kvPartControlTag
		buf[1] = kvPartOpSnapInstall
		binary.BigEndian.PutUint64(buf[2:10], uint64(op.snapSeq))
		binary.BigEndian.PutUint64(buf[10:18], uint64(op.snapEpoch))
		binary.BigEndian.PutUint64(buf[18:26], op.incarnation)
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
		if len(payload) != 26 {
			return kvPartControlOp{}, fmt.Errorf("%w: kv PartOpSnapInstall length %d != 26", ErrInvalidMessage, len(payload))
		}
		out.snapSeq = partition.PartitionSeq(binary.BigEndian.Uint64(payload[2:10]))
		out.snapEpoch = partition.OwnershipEpoch(binary.BigEndian.Uint64(payload[10:18]))
		out.incarnation = binary.BigEndian.Uint64(payload[18:26])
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
	migMu := g.migMuFor(partID)
	migMu.Lock()
	defer migMu.Unlock()

	p, err := g.ensurePartition(ctx, partID, epoch, false, 0)
	if err != nil {
		return err
	}
	var curSeq partition.PartitionSeq
	if p != nil && p.tbl != nil {
		curSeq = p.tbl.LastPartitionSeq()
	}
	_, err = g.stageAndCommitControlOp(ctx, partID, epoch, curSeq, kvPartControlOp{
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

type partSnapInstallBuffer struct {
	epoch      partition.OwnershipEpoch
	lastAccess time.Duration
	bytes      int64
	entries    []pebblepool.Entry
	lastKey    []byte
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

func (g *KVGroup) evictExpiredPartSnapInstallsLocked(now time.Duration) {
	for k, b := range g.partSnapInstalls {
		if now-b.lastAccess >= partSnapSessionIdleTTL {
			g.partSnapInstallBytes -= b.bytes
			if g.partSnapInstallBytes < 0 {
				g.partSnapInstallBytes = 0
			}
			delete(g.partSnapInstalls, k)
		}
	}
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

	var sess *partSnapReadSession
	if req.SnapID == 0 {
		// Ensure all committed writes on this group are applied to pebblepool
		// before opening the consistent snapshot cut.
		if err := g.FlushPendingReplicatedContext(ctx); err != nil {
			return PartSnapReadResp{}, err
		}

		g.partMigMu.Lock()
		evicted := g.evictExpiredPartSnapReadsLocked(now)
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
		err := g.rt.WithEngine(func(shard.Engine) error {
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
				return nil
			}
			if p.memHandle != nil {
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
				return nil
			}
			return ErrPartNotFound
		})
		if err != nil {
			return PartSnapReadResp{}, mapKVShardErr(err)
		}
		g.partMigMu.Lock()
		if len(g.partSnapReads) >= maxPartSnapReadSessions {
			g.partMigMu.Unlock()
			s.closeLocked()
			return PartSnapReadResp{}, fmt.Errorf("%w: too many active partition snapshot sessions", ErrCatchupAborted)
		}
		g.nextPartSnapID++
		s.id = g.nextPartSnapID
		if g.partSnapReads == nil {
			g.partSnapReads = make(map[uint64]*partSnapReadSession)
		}
		g.partSnapReads[s.id] = s
		g.partMigMu.Unlock()
		sess = s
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
			for ok := it.First(); ok; ok = it.Next() {
				if err := ctx.Err(); err != nil {
					_ = it.Close()
					return contextCauseOrErr(ctx)
				}
				v, verr := it.ValueAndErr()
				if verr != nil {
					_ = it.Close()
					return verr
				}
				if !collect(it.LogicalKey(), v) {
					break
				}
			}
			ierr := it.Error()
			cerr := it.Close()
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
			for ok := it.First(); ok; ok = it.Next() {
				if err := ctx.Err(); err != nil {
					_ = it.Close()
					return contextCauseOrErr(ctx)
				}
				if !collect(it.LogicalKey(), it.Value()) {
					break
				}
			}
			if err := it.Close(); err != nil {
				return err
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
// destination group. When req.Final is true, it flushes any pending prior-epoch
// apply entries, imports the partition into pebblepool in StateStaging under a
// fresh monotonic incarnation, reopens the staging handle/table, and
// quorum-commits PartOpSnapInstall via PacificA WAL.
func (g *KVGroup) InstallPartitionSnapshotChunk(ctx context.Context, req PartSnapInstallReq) (PartSnapInstallResp, error) {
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
	if g.rt.Fenced() {
		return PartSnapInstallResp{}, engine.ErrFenced
	}
	if err := g.rt.UnhealthyError(); err != nil {
		return PartSnapInstallResp{}, err
	}

	migMu := g.migMuFor(req.PartitionID)
	migMu.Lock()
	defer migMu.Unlock()

	if req.ExpectedEpoch < g.reclaimedBelowFor(req.PartitionID) {
		return PartSnapInstallResp{}, ErrPartReclaimed
	}
	if existing := g.partition(req.PartitionID); existing != nil {
		existing.mu.RLock()
		localEpoch := existing.localEpoch
		active := existing.active
		frozen := existing.frozen
		freezeFencing := existing.freezeFencing
		reclaimed := existing.reclaimed
		existing.mu.RUnlock()
		if !reclaimed && (localEpoch > req.ExpectedEpoch || active || frozen || freezeFencing) {
			return PartSnapInstallResp{}, ErrPartStaleEpoch
		}
	}

	key := partSnapInstallKey{partID: req.PartitionID, snapID: req.SnapID}
	now := g.clock.MonoNow()
	g.partMigMu.Lock()
	g.evictExpiredPartSnapInstallsLocked(now)
	if g.partSnapInstalls == nil {
		g.partSnapInstalls = make(map[partSnapInstallKey]*partSnapInstallBuffer)
	}
	buf := g.partSnapInstalls[key]
	if buf == nil {
		buf = &partSnapInstallBuffer{epoch: req.ExpectedEpoch, lastAccess: now}
		g.partSnapInstalls[key] = buf
	} else if buf.epoch != req.ExpectedEpoch {
		g.partSnapInstallBytes -= buf.bytes
		if g.partSnapInstallBytes < 0 {
			g.partSnapInstallBytes = 0
		}
		delete(g.partSnapInstalls, key)
		g.partMigMu.Unlock()
		return PartSnapInstallResp{}, ErrPartStaleEpoch
	}
	buf.lastAccess = now
	var chunkBytes int64
	for _, ent := range req.Entries {
		chunkBytes += int64(len(ent.Key)) + int64(len(ent.Value))
	}
	if g.partSnapInstallBytes+chunkBytes > maxPartSnapInstallBytes {
		g.partSnapInstallBytes -= buf.bytes
		if g.partSnapInstallBytes < 0 {
			g.partSnapInstallBytes = 0
		}
		delete(g.partSnapInstalls, key)
		g.partMigMu.Unlock()
		return PartSnapInstallResp{}, fmt.Errorf("%w: partition snapshot install buffer budget exceeded", ErrCatchupAborted)
	}
	for _, ent := range req.Entries {
		if len(buf.lastKey) > 0 && bytes.Compare(buf.lastKey, ent.Key) >= 0 {
			g.partSnapInstallBytes -= buf.bytes
			if g.partSnapInstallBytes < 0 {
				g.partSnapInstallBytes = 0
			}
			delete(g.partSnapInstalls, key)
			g.partMigMu.Unlock()
			return PartSnapInstallResp{}, pebblepool.ErrUnsortedKeys
		}
		kCopy := bytes.Clone(ent.Key)
		vCopy := bytes.Clone(ent.Value)
		buf.entries = append(buf.entries, pebblepool.Entry{Key: kCopy, Value: vCopy})
		buf.lastKey = kCopy
		entSize := int64(len(kCopy)) + int64(len(vCopy))
		buf.bytes += entSize
		g.partSnapInstallBytes += entSize
	}
	if !req.Final {
		g.partMigMu.Unlock()
		return PartSnapInstallResp{DurableSeq: 0, SnapInstalled: false}, nil
	}
	entries := buf.entries
	g.partSnapInstallBytes -= buf.bytes
	if g.partSnapInstallBytes < 0 {
		g.partSnapInstallBytes = 0
	}
	delete(g.partSnapInstalls, key)
	g.partMigMu.Unlock()

	// P0-3: Drain any previously committed deferred apply entries (e.g. an
	// earlier epoch's PartOpFreeze / PartOpReclaim on a G1->G2->G1 bounce-back)
	// BEFORE importing the new epoch's snapshot into pebblepool.
	if err := g.FlushPendingReplicatedContext(ctx); err != nil {
		return PartSnapInstallResp{}, err
	}

	// Leave meta.AppliedGroupLSN = 0 until PartOpSnapInstall commits and applies
	// so restart recovery can distinguish an uncommitted local import from a
	// committed PartOpSnapInstall (P1-A).
	meta := pebblepool.PartitionMeta{
		Version:             pebblepool.PartitionMetaVersion,
		State:               pebblepool.StateStaging,
		AppliedGroupLSN:     0,
		AppliedPartitionSeq: uint64(req.SnapSeq),
		OwnershipEpoch:      uint64(req.ExpectedEpoch),
		ReclaimedBelowEpoch: uint64(g.reclaimedBelowFor(req.PartitionID)),
	}
	iter := pebblepool.NewSliceEntryIterator(entries)

	var stats pebblepool.ImportStats
	err := g.rt.WithEngine(func(shard.Engine) error {
		g.snapImportMu.Lock()
		defer g.snapImportMu.Unlock()

		var impErr error
		if g.pebbleDB != nil {
			stats, impErr = pebblepool.ImportPartition(ctx, g.pebbleDB, g.groupID, req.PartitionID, meta, iter)
		} else if g.memDB != nil {
			stats, impErr = pebblepool.ImportMemPartition(ctx, g.memDB, g.groupID, req.PartitionID, meta, iter)
		} else {
			return engine.ErrEngineClosed
		}
		if impErr != nil {
			return impErr
		}
		_, openErr := g.reopenPartitionAfterImport(req.PartitionID, req.ExpectedEpoch, req.SnapSeq, false)
		return openErr
	})
	if err != nil {
		return PartSnapInstallResp{}, mapKVShardErr(err)
	}

	if _, err := g.stageAndCommitControlOp(ctx, req.PartitionID, req.ExpectedEpoch, req.SnapSeq, kvPartControlOp{
		op:          kvPartOpSnapInstall,
		snapSeq:     req.SnapSeq,
		snapEpoch:   req.ExpectedEpoch,
		incarnation: stats.Incarnation,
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
	// P0-5: Strictly staging guard — never allow tail installation onto an
	// active, frozen, freeze-fencing, or CP-activated partition.
	if part.active || part.frozen || part.freezeFencing || (part.localEpoch.Valid() && part.cpActivatedEpoch >= part.localEpoch) {
		part.mu.RUnlock()
		return PartTailInstallResp{}, ErrPartStaleEpoch
	}
	localEpoch := part.localEpoch
	part.mu.RUnlock()
	if err := mapPartEpochErr(partition.ValidateOwner(req.ExpectedEpoch, localEpoch)); err != nil {
		return PartTailInstallResp{}, err
	}

	for _, b := range req.Batches {
		if len(b.Payload) == 0 || isKVPartControlPayload(b.Payload) {
			return PartTailInstallResp{}, fmt.Errorf("%w: invalid tail batch payload", ErrInvalidMessage)
		}
		lastSeq, err := b.LastSeq()
		if err != nil {
			return PartTailInstallResp{}, err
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
					lsn:         st.ID.LSN,
					partID:      req.PartitionID,
					isControl:   false,
					lastPartSeq: seq,
					ready:       ready,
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
		if err := g.rt.Finish(ctx, st); err != nil {
			return PartTailInstallResp{}, mapKVShardErr(err)
		}
		g.applyCommittedControlUpTo(st.ID.LSN)
		if !g.deferEngineApply && !g.rt.CommitTracking() {
			if err := g.PersistAndApplyCommitted(); err != nil {
				return PartTailInstallResp{}, fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, err)
			}
		}
	}

	return PartTailInstallResp{
		DurableSeq: part.tbl.LastPartitionSeq(),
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
		if !stagedOrCommitted && !part.frozen {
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
		SnapEpoch:     part.snapEpoch,
		DurableSeq:    part.committedSeq,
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
	if part == nil {
		return PartReclaimResp{Reclaimed: true}, nil
	}

	part.mu.RLock()
	if part.reclaimed {
		part.mu.RUnlock()
		return PartReclaimResp{Reclaimed: true}, nil
	}
	localEpoch := part.localEpoch
	part.mu.RUnlock()

	if localEpoch >= req.ReclaimBelowEpoch {
		return PartReclaimResp{}, ErrPartStaleEpoch
	}

	curSeq := part.tbl.LastPartitionSeq()
	if _, err := g.stageAndCommitControlOp(ctx, req.PartitionID, req.ReclaimBelowEpoch, curSeq, kvPartControlOp{
		op:                kvPartOpReclaim,
		reclaimBelowEpoch: req.ReclaimBelowEpoch,
	}); err != nil {
		return PartReclaimResp{}, err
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
