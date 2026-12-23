package engine

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"fmt"
	"log/slog"
	"math"
	"slices"

	"github.com/zeebo/xxh3"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/desc"
)

// Domain separation tags for the 128-bit additive multiset replica digest.
const (
	digestTagInProg      byte = 1
	digestTagRun         byte = 2
	digestTagRunItem     byte = 3
	digestTagScopePause  byte = 4
	digestTagScopePrio   byte = 5
	digestTagPtrPrio     byte = 6
	digestTagFIFOPtr     byte = 7
	digestTagParkedPtr   byte = 8
	digestTagLogicalItem byte = 9
)

// logicalDigest is an order-independent 128-bit additive multiset hash
// combining two independent uint64 limbs modulo 2^64.
type logicalDigest [2]uint64

func (d *logicalDigest) add(h logicalDigest) {
	d[0] += h[0]
	d[1] += h[1]
}

func (d *logicalDigest) sub(h logicalDigest) {
	d[0] -= h[0]
	d[1] -= h[1]
}

func (d logicalDigest) bytes() [16]byte {
	var b [16]byte
	binary.LittleEndian.PutUint64(b[0:8], d[0])
	binary.LittleEndian.PutUint64(b[8:16], d[1])
	return b
}

func logicalDigestFromBytes(b [16]byte) logicalDigest {
	return logicalDigest{
		binary.LittleEndian.Uint64(b[0:8]),
		binary.LittleEndian.Uint64(b[8:16]),
	}
}

func hash128Bytes(b []byte) logicalDigest {
	u := xxh3.Hash128(b)
	return logicalDigest{u.Lo, u.Hi}
}

// canonicalItemPayloadHash hashes strictly the canonical user payload fields
// (ItemID, ConstraintKeys, Payload) with explicit length prefixes, excluding
// internal itemBody header metadata such as ProvisionalExpiries that can differ
// between hot Arena re-encodes and preserved coldlog records.
func canonicalItemPayloadHash(b *itemBody) logicalDigest {
	totalLen := 4 + len(b.ItemID) + 4 + len(b.ConstraintKeys) + 4 + len(b.Payload)
	var stackBuf [256]byte
	var buf []byte
	if totalLen <= len(stackBuf) {
		buf = stackBuf[:totalLen]
	} else {
		buf = make([]byte, totalLen)
	}
	pos := 0
	binary.LittleEndian.PutUint32(buf[pos:pos+4], uint32(len(b.ItemID)))
	pos += 4
	pos += copy(buf[pos:], b.ItemID)
	binary.LittleEndian.PutUint32(buf[pos:pos+4], uint32(len(b.ConstraintKeys)))
	pos += 4
	pos += copy(buf[pos:], b.ConstraintKeys)
	binary.LittleEndian.PutUint32(buf[pos:pos+4], uint32(len(b.Payload)))
	pos += 4
	copy(buf[pos:], b.Payload)
	return hash128Bytes(buf)
}

// inProgEntryDigest hashes strictly the replicated logical fields of one
// confirmed lease, excluding replica-local placement/cache metadata (QueueID,
// HotHandle, IsCold, EncodedLen, LastMutSeq, BodyDirty, cached metadata, and
// transient recovery flags).
func inProgEntryDigest(e *InProgEntry) logicalDigest {
	ptrHash := e.Pointer.PointerHash()
	return logicalLeaseDigest(
		ptrHash,
		e.ItemKey,
		e.EnqueueSeq,
		e.GroupID,
		e.AtMS,
		e.Flags,
		e.Attempt,
		e.ScavengeCount,
		e.ProvisionalExpiries,
		e.Token,
		e.ProvToken,
		e.ClaimedAtMS,
		e.LeaseExpiresAtMS,
		e.ClientID,
	)
}

func logicalLeaseDigest(
	ptrHash queue.PointerHash,
	itemKey queue.ItemKey,
	enqueueSeq uint64,
	groupID [16]byte,
	atMS int64,
	flags uint16,
	attempt uint32,
	scavengeCount uint32,
	provisionalExpiries uint32,
	tok queue.LogicalLeaseToken,
	provToken uint64,
	claimedAtMS int64,
	leaseExpiresAtMS int64,
	clientID string,
) logicalDigest {
	// Fixed header size: 1 + 16 + 16 + 8 + 16 + 8 + 2 + 4 + 4 + 4 + 4 + 8 + 8 + 8 + 8 + 8 + 4 = 127 bytes.
	const fixedLen = 127
	var stackBuf [256]byte
	var buf []byte
	totalLen := fixedLen + len(clientID)
	if totalLen <= len(stackBuf) {
		buf = stackBuf[:totalLen]
	} else {
		buf = make([]byte, totalLen)
	}
	pos := 0
	buf[pos] = digestTagInProg
	pos++
	copy(buf[pos:pos+16], ptrHash[:])
	pos += 16
	copy(buf[pos:pos+16], itemKey[:])
	pos += 16
	binary.LittleEndian.PutUint64(buf[pos:pos+8], enqueueSeq)
	pos += 8
	copy(buf[pos:pos+16], groupID[:])
	pos += 16
	binary.LittleEndian.PutUint64(buf[pos:pos+8], uint64(atMS))
	pos += 8
	binary.LittleEndian.PutUint16(buf[pos:pos+2], flags)
	pos += 2
	binary.LittleEndian.PutUint32(buf[pos:pos+4], attempt)
	pos += 4
	binary.LittleEndian.PutUint32(buf[pos:pos+4], scavengeCount)
	pos += 4
	binary.LittleEndian.PutUint32(buf[pos:pos+4], provisionalExpiries)
	pos += 4
	binary.LittleEndian.PutUint32(buf[pos:pos+4], uint32(tok.PartitionID))
	pos += 4
	binary.LittleEndian.PutUint64(buf[pos:pos+8], uint64(tok.OwnershipEpoch))
	pos += 8
	binary.LittleEndian.PutUint64(buf[pos:pos+8], tok.Token)
	pos += 8
	binary.LittleEndian.PutUint64(buf[pos:pos+8], provToken)
	pos += 8
	binary.LittleEndian.PutUint64(buf[pos:pos+8], uint64(claimedAtMS))
	pos += 8
	binary.LittleEndian.PutUint64(buf[pos:pos+8], uint64(leaseExpiresAtMS))
	pos += 8
	binary.LittleEndian.PutUint32(buf[pos:pos+4], uint32(len(clientID)))
	pos += 4
	copy(buf[pos:], clientID)
	return hash128Bytes(buf)
}

func runHeaderDigestFields(
	groupID [16]byte,
	scope queue.ScopePath,
	finalizeOnEmpty, finalizing, sawEnqueueWhileFinalizing, hasSingleton bool,
	singletonKey [16]byte,
) logicalDigest {
	var buf [1 + 16 + 64 + 1 + 16]byte
	buf[0] = digestTagRun
	copy(buf[1:17], groupID[:])
	copy(buf[17:33], scope.L1[:])
	copy(buf[33:49], scope.L2[:])
	copy(buf[49:65], scope.L3[:])
	copy(buf[65:81], scope.L4[:])
	var flags byte
	if finalizeOnEmpty {
		flags |= 1 << 0
	}
	if finalizing {
		flags |= 1 << 1
	}
	if sawEnqueueWhileFinalizing {
		flags |= 1 << 2
	}
	if hasSingleton {
		flags |= 1 << 3
		copy(buf[82:98], singletonKey[:])
	}
	buf[81] = flags
	return hash128Bytes(buf[:])
}

func runHeaderDigest(run *trackedRunEntry) logicalDigest {
	return runHeaderDigestFields(
		run.GroupID,
		run.Scope,
		run.FinalizeOnEmpty,
		run.Finalizing,
		run.SawEnqueueWhileFinalizing,
		run.HasSingleton,
		run.SingletonKey,
	)
}

func runItemDigest(groupID [16]byte, itemKey queue.ItemKey, ptrHash queue.PointerHash) logicalDigest {
	var buf [1 + 16 + 16 + 16]byte
	buf[0] = digestTagRunItem
	copy(buf[1:17], groupID[:])
	copy(buf[17:33], itemKey[:])
	copy(buf[33:49], ptrHash[:])
	return hash128Bytes(buf[:])
}

func scopePauseDigest(k scopeKey, e scopePauseEntry) logicalDigest {
	var buf [1 + 1 + 16 + 1 + 8]byte
	buf[0] = digestTagScopePause
	buf[1] = k.level
	copy(buf[2:18], k.scopeID[:])
	if e.paused {
		buf[18] = 1
	}
	binary.LittleEndian.PutUint64(buf[19:27], e.version)
	return hash128Bytes(buf[:])
}

func scopePriorityDigest(k scopeKey, e scopePriorityEntry) logicalDigest {
	var buf [1 + 1 + 16 + 2 + 8 + 1]byte
	buf[0] = digestTagScopePrio
	buf[1] = k.level
	copy(buf[2:18], k.scopeID[:])
	binary.LittleEndian.PutUint16(buf[18:20], e.priority)
	binary.LittleEndian.PutUint64(buf[20:28], e.version)
	if e.explicit {
		buf[28] = 1
	}
	return hash128Bytes(buf[:])
}

func pointerPriorityDigest(ptrHash queue.PointerHash, e scopePriorityEntry) logicalDigest {
	var buf [1 + 16 + 2 + 8 + 1]byte
	buf[0] = digestTagPtrPrio
	copy(buf[1:17], ptrHash[:])
	binary.LittleEndian.PutUint16(buf[17:19], e.priority)
	binary.LittleEndian.PutUint64(buf[19:27], e.version)
	if e.explicit {
		buf[27] = 1
	}
	return hash128Bytes(buf[:])
}

func fifoPointerDigest(ptrHash queue.PointerHash, expSec uint32) logicalDigest {
	var buf [1 + 16 + 4]byte
	buf[0] = digestTagFIFOPtr
	copy(buf[1:17], ptrHash[:])
	binary.LittleEndian.PutUint32(buf[17:21], expSec)
	return hash128Bytes(buf[:])
}

func parkedPointerDigest(ptrHash queue.PointerHash, wakeAtMS int64) logicalDigest {
	var buf [1 + 16 + 8]byte
	buf[0] = digestTagParkedPtr
	copy(buf[1:17], ptrHash[:])
	binary.LittleEndian.PutUint64(buf[17:25], uint64(wakeAtMS))
	return hash128Bytes(buf[:])
}

func logicalItemSnapshotDigest(it *LogicalItemSnapshot) logicalDigest {
	var buf [1 + 16 + 16 + 8 + 16 + 8 + 2 + 4 + 4 + 1 + 16]byte
	pos := 0
	buf[pos] = digestTagLogicalItem
	pos++
	copy(buf[pos:pos+16], it.PointerHash[:])
	pos += 16
	copy(buf[pos:pos+16], it.ItemKey[:])
	pos += 16
	binary.LittleEndian.PutUint64(buf[pos:pos+8], it.EnqueueSeq)
	pos += 8
	copy(buf[pos:pos+16], it.GroupID[:])
	pos += 16
	binary.LittleEndian.PutUint64(buf[pos:pos+8], uint64(it.AtMS))
	pos += 8
	binary.LittleEndian.PutUint16(buf[pos:pos+2], it.Flags)
	pos += 2
	binary.LittleEndian.PutUint32(buf[pos:pos+4], it.Attempt)
	pos += 4
	binary.LittleEndian.PutUint32(buf[pos:pos+4], it.ScavengeCount)
	pos += 4
	if it.HasPayloadHash {
		buf[pos] = 1
		pos++
		binary.LittleEndian.PutUint64(buf[pos:pos+8], it.PayloadHash[0])
		binary.LittleEndian.PutUint64(buf[pos+8:pos+16], it.PayloadHash[1])
		pos += 16
	} else {
		pos++
	}
	return hash128Bytes(buf[:pos])
}

// enumerableDigestLocked returns the O(1) incremental 128-bit digest across
// all 4 enumerable logical domains (confirmed leases, tracked runs &
// singletons, pauses/priorities/active FIFO pointers, and parked pointers).
// Caller holds p.commitMu.
func (p *Partition) enumerableDigestLocked() logicalDigest {
	var out logicalDigest
	out.add(p.inProg.Digest())
	out.add(p.runs.Digest())
	out.add(p.tracker.DigestAt(msToSec(p.lastAppliedNowMS)))
	out.add(p.parkedDigest)
	return out
}

// applyReplicaDigestLocked compares the primary's previous enumerable digest
// carried in op against this replica's saved digest at the same PartitionSeq,
// then snapshots the current O(1) enumerable digest for the next comparison.
// It never returns an error so a detected divergence never halts WAL apply.
// Caller holds p.commitMu.
func (p *Partition) applyReplicaDigestLocked(opSeq partition.PartitionSeq, op *WALOp) {
	prevSeq, prevDigest := p.digestSeq, p.digestAt
	cur := p.enumerableDigestLocked()
	p.digestSeq = uint64(opSeq)
	p.digestSeqAtomic.Store(uint64(opSeq))
	p.digestAt = cur

	if op.EnqueueSeq == 0 || op.EnqueueSeq != prevSeq {
		return
	}
	p.lastVerifiedDigestSeq.Store(prevSeq)
	p.digestChecks.Add(1)
	want := logicalDigestFromBytes(op.GroupID)
	if want == prevDigest {
		return
	}
	n := p.digestMismatches.Add(1)
	if n&(n-1) == 0 {
		log := p.cfg.Logger
		if log == nil {
			log = slog.Default()
		}
		log.Error("statestore/queue/engine: replica enumerable digest differs from primary",
			"partition_id", p.partID,
			"digest_seq", prevSeq,
			"op_seq", opSeq,
			"primary_digest", fmt.Sprintf("%016x%016x", want[0], want[1]),
			"local_digest", fmt.Sprintf("%016x%016x", prevDigest[0], prevDigest[1]),
			"mismatches", n,
		)
	}
}

// EmitReplicaDigest stages one replicated OpReplicaDigest carrying the
// primary's previously captured (digestSeq, digestAt) so every replica can
// verify its enumerable logical state at that exact PartitionSeq.
func (p *Partition) EmitReplicaDigest(ctx context.Context) error {
	if p.closedAtomic.Load() {
		return queue.ErrClosed
	}
	if p.Role() != RolePrimary {
		return ErrNotPrimary
	}
	p.commitMu.Lock()
	if p.closed {
		p.commitMu.Unlock()
		return queue.ErrClosed
	}
	prevSeq := p.digestSeq
	prevDigest := p.digestAt
	p.commitMu.Unlock()

	op := WALOp{
		Kind:       OpReplicaDigest,
		EnqueueSeq: prevSeq,
		GroupID:    prevDigest.bytes(),
	}
	out, err := p.submitPrimaryOps(ctx, []WALOp{op})
	if err != nil {
		return err
	}
	if out != nil && out.err != nil {
		return out.err
	}
	return nil
}

// DigestSeq returns the PartitionSeq of the last applied OpReplicaDigest (0 if
// none has been applied since Open/RestoreFromCheckpoint).
func (p *Partition) DigestSeq() uint64 {
	return p.digestSeqAtomic.Load()
}

// DigestChecks returns the total number of OpReplicaDigest comparisons executed
// on this replica.
func (p *Partition) DigestChecks() uint64 {
	return p.digestChecks.Load()
}

// DigestMismatches returns the total number of OpReplicaDigest mismatches
// detected on this replica.
func (p *Partition) DigestMismatches() uint64 {
	return p.digestMismatches.Load()
}

// LastNonDigestSeq returns the highest non-digest PartitionSeq applied on this
// replica (0 if no non-digest mutation has been applied). Lock-free O(1).
func (p *Partition) LastNonDigestSeq() uint64 {
	return p.lastNonDigestSeqAtomic.Load()
}

// HasUnverifiedDigestWork reports whether any non-digest mutation has been
// applied at a PartitionSeq greater than the last verified OpReplicaDigest seq.
func (p *Partition) HasUnverifiedDigestWork() bool {
	lastNon := p.lastNonDigestSeqAtomic.Load()
	if lastNon == 0 {
		return false
	}
	return p.lastVerifiedDigestSeq.Load() < lastNon
}

// --- Option C: Reusable Full-State Logical Parity Comparator ---

// LogicalSnapshotOpts controls optional payload verification in
// Partition.SnapshotLogicalState.
type LogicalSnapshotOpts struct {
	// IncludePayloads reads and CRC-verifies every live queued item's payload
	// from hot Arena or coldlog and records a 128-bit xxh3 hash of the
	// canonical user payload fields (ItemID, ConstraintKeys, Payload) in
	// LogicalItemSnapshot.PayloadHash along with exact Attempt and
	// ScavengeCount.
	IncludePayloads bool
}

// LogicalItemSnapshot captures the tier-independent logical state of one live
// queued (unclaimed, uncanceled) item.
type LogicalItemSnapshot struct {
	PointerHash    queue.PointerHash
	ItemKey        queue.ItemKey
	EnqueueSeq     uint64
	GroupID        [16]byte
	AtMS           int64
	Flags          uint16
	Attempt        uint32
	ScavengeCount  uint32
	HasPayloadHash bool
	PayloadHash    [2]uint64
}

// LogicalLeaseSnapshot captures the tier-independent logical state of one
// confirmed in-progress lease.
type LogicalLeaseSnapshot struct {
	PointerHash         queue.PointerHash
	ItemKey             queue.ItemKey
	EnqueueSeq          uint64
	GroupID             [16]byte
	AtMS                int64
	Flags               uint16
	Attempt             uint32
	ScavengeCount       uint32
	ProvisionalExpiries uint32
	Token               queue.LogicalLeaseToken
	ProvToken           uint64
	ClaimedAtMS         int64
	LeaseExpiresAtMS    int64
	ClientID            string
}

// LogicalRunItemSnapshot is one tracked normal item belonging to a tracked run.
type LogicalRunItemSnapshot struct {
	ItemKey     queue.ItemKey
	PointerHash queue.PointerHash
}

// LogicalRunSnapshot captures the deterministic logical state of one tracked
// run (Singleton and/or FinalizeOnEmpty).
type LogicalRunSnapshot struct {
	GroupID                   [16]byte
	Scope                     queue.ScopePath
	FinalizeOnEmpty           bool
	Finalizing                bool
	SawEnqueueWhileFinalizing bool
	HasSingleton              bool
	SingletonKey              [16]byte
	Items                     []LogicalRunItemSnapshot
}

// LogicalScopePauseSnapshot captures one scope pause entry.
type LogicalScopePauseSnapshot struct {
	Level   uint8
	ScopeID [16]byte
	Paused  bool
	Version uint64
}

// LogicalScopePrioritySnapshot captures one scope-level priority entry.
type LogicalScopePrioritySnapshot struct {
	Level    uint8
	ScopeID  [16]byte
	Priority uint16
	Version  uint64
	Explicit bool
}

// LogicalPointerPrioritySnapshot captures one pointer-level priority entry.
type LogicalPointerPrioritySnapshot struct {
	PointerHash queue.PointerHash
	Priority    uint16
	Version     uint64
	Explicit    bool
}

// LogicalParkedPointerSnapshot captures one parked pointer entry.
type LogicalParkedPointerSnapshot struct {
	PointerHash queue.PointerHash
	WakeAtMS    int64
}

// LogicalFIFOPointerSnapshot captures one active FIFO pointer entry.
type LogicalFIFOPointerSnapshot struct {
	PointerHash queue.PointerHash
	ExpireAtSec uint32
}

// LogicalStateSnapshot is a canonical, sorted, tier-independent snapshot of a
// Partition's complete logical state at AppliedSeq.
type LogicalStateSnapshot struct {
	AppliedSeq        partition.PartitionSeq
	EnumerableDigest  [2]uint64
	Items             []LogicalItemSnapshot
	Leases            []LogicalLeaseSnapshot
	Runs              []LogicalRunSnapshot
	ScopePauses       []LogicalScopePauseSnapshot
	ScopePriorities   []LogicalScopePrioritySnapshot
	PointerPriorities []LogicalPointerPrioritySnapshot
	ParkedPointers    []LogicalParkedPointerSnapshot
	FIFOPointers      []LogicalFIFOPointerSnapshot
}

// Digest returns a deterministic 128-bit xxh3 multiset digest over all logical
// state captured in s (queued items + all 4 enumerable domains).
func (s LogicalStateSnapshot) Digest() [2]uint64 {
	var out logicalDigest
	for i := range s.Items {
		out.add(logicalItemSnapshotDigest(&s.Items[i]))
	}
	for i := range s.Leases {
		l := &s.Leases[i]
		out.add(logicalLeaseDigest(
			l.PointerHash,
			l.ItemKey,
			l.EnqueueSeq,
			l.GroupID,
			l.AtMS,
			l.Flags,
			l.Attempt,
			l.ScavengeCount,
			l.ProvisionalExpiries,
			l.Token,
			l.ProvToken,
			l.ClaimedAtMS,
			l.LeaseExpiresAtMS,
			l.ClientID,
		))
	}
	for i := range s.Runs {
		r := &s.Runs[i]
		out.add(runHeaderDigestFields(
			r.GroupID,
			r.Scope,
			r.FinalizeOnEmpty,
			r.Finalizing,
			r.SawEnqueueWhileFinalizing,
			r.HasSingleton,
			r.SingletonKey,
		))
		for _, it := range r.Items {
			out.add(runItemDigest(r.GroupID, it.ItemKey, it.PointerHash))
		}
	}
	for _, sp := range s.ScopePauses {
		out.add(scopePauseDigest(
			scopeKey{level: sp.Level, scopeID: sp.ScopeID},
			scopePauseEntry{paused: sp.Paused, version: sp.Version},
		))
	}
	for _, sp := range s.ScopePriorities {
		out.add(scopePriorityDigest(
			scopeKey{level: sp.Level, scopeID: sp.ScopeID},
			scopePriorityEntry{priority: sp.Priority, version: sp.Version, explicit: sp.Explicit},
		))
	}
	for _, pp := range s.PointerPriorities {
		out.add(pointerPriorityDigest(
			pp.PointerHash,
			scopePriorityEntry{priority: pp.Priority, version: pp.Version, explicit: pp.Explicit},
		))
	}
	for _, fp := range s.FIFOPointers {
		out.add(fifoPointerDigest(fp.PointerHash, fp.ExpireAtSec))
	}
	for _, pk := range s.ParkedPointers {
		out.add(parkedPointerDigest(pk.PointerHash, pk.WakeAtMS))
	}
	return out
}

// SnapshotLogicalState captures a non-destructive, tier-independent canonical
// snapshot of p's complete logical state under commitMu. It also verifies that
// p's O(1) incremental enumerable digest matches a fresh full recompute from
// scratch across all 4 enumerable domains.
func (p *Partition) SnapshotLogicalState(ctx context.Context, opts LogicalSnapshotOpts) (LogicalStateSnapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if p.closedAtomic.Load() {
		return LogicalStateSnapshot{}, queue.ErrClosed
	}

	p.commitMu.Lock()
	defer p.commitMu.Unlock()
	if p.closed {
		return LogicalStateSnapshot{}, queue.ErrClosed
	}

	appliedSeq := p.appliedSeq
	nowSec := msToSec(p.lastAppliedNowMS)

	// 1. Verify incremental enumerable digest against fresh full recompute.
	incInProg := p.inProg.Digest()
	recInProg := p.inProg.RecomputeDigest()
	if incInProg != recInProg {
		return LogicalStateSnapshot{}, fmt.Errorf("queue/engine: inProg incremental digest mismatch: inc=%016x%016x rec=%016x%016x",
			incInProg[0], incInProg[1], recInProg[0], recInProg[1])
	}
	incRuns := p.runs.Digest()
	recRuns := p.runs.RecomputeDigest()
	if incRuns != recRuns {
		return LogicalStateSnapshot{}, fmt.Errorf("queue/engine: runs incremental digest mismatch: inc=%016x%016x rec=%016x%016x",
			incRuns[0], incRuns[1], recRuns[0], recRuns[1])
	}
	if err := p.tracker.VerifyDigest(); err != nil {
		return LogicalStateSnapshot{}, err
	}
	incTracker := p.tracker.DigestAt(nowSec)
	recTracker := p.tracker.RecomputeDigestAt(nowSec)
	if incTracker != recTracker {
		return LogicalStateSnapshot{}, fmt.Errorf("queue/engine: tracker incremental digest mismatch: inc=%016x%016x rec=%016x%016x",
			incTracker[0], incTracker[1], recTracker[0], recTracker[1])
	}

	// 2. Capture confirmed leases (logical fields only).
	rawLeases := p.inProg.SnapshotAll()
	leases := make([]LogicalLeaseSnapshot, 0, len(rawLeases))
	inProgByKey := make(map[queue.ItemKey]uint64, len(rawLeases))
	for i := range rawLeases {
		e := &rawLeases[i]
		inProgByKey[e.ItemKey] = e.EnqueueSeq
		leases = append(leases, LogicalLeaseSnapshot{
			PointerHash:         e.Pointer.PointerHash(),
			ItemKey:             e.ItemKey,
			EnqueueSeq:          e.EnqueueSeq,
			GroupID:             e.GroupID,
			AtMS:                e.AtMS,
			Flags:               e.Flags,
			Attempt:             e.Attempt,
			ScavengeCount:       e.ScavengeCount,
			ProvisionalExpiries: e.ProvisionalExpiries,
			Token:               e.Token,
			ProvToken:           e.ProvToken,
			ClaimedAtMS:         e.ClaimedAtMS,
			LeaseExpiresAtMS:    e.LeaseExpiresAtMS,
			ClientID:            e.ClientID,
		})
	}
	slices.SortFunc(leases, func(a, b LogicalLeaseSnapshot) int {
		return a.ItemKey.Compare(b.ItemKey)
	})

	// 3. Capture tracked runs & singletons.
	runSnaps := p.runs.Snapshot()
	runs := make([]LogicalRunSnapshot, 0, len(runSnaps))
	for _, rs := range runSnaps {
		items := make([]LogicalRunItemSnapshot, 0, len(rs.Items))
		for _, it := range rs.Items {
			items = append(items, LogicalRunItemSnapshot{
				ItemKey:     it.ItemKey,
				PointerHash: it.PointerHash,
			})
		}
		runs = append(runs, LogicalRunSnapshot{
			GroupID:                   rs.GroupID,
			Scope:                     rs.Scope,
			FinalizeOnEmpty:           rs.FinalizeOnEmpty,
			Finalizing:                rs.Finalizing,
			SawEnqueueWhileFinalizing: rs.SawEnqueueWhileFinalizing,
			HasSingleton:              rs.HasSingleton,
			SingletonKey:              rs.SingletonKey,
			Items:                     items,
		})
	}

	// 4. Capture pauses, priorities, and active FIFO pointers.
	scopePauses, scopePrios, ptrPrios, fifoPtrs := p.tracker.snapshotLogicalMeta(nowSec)

	// 5. Scan all stripes for parked pointers, hot items, and cold pointers.
	type coldScanTarget struct {
		ptr     queue.PointerKey
		ptrHash queue.PointerHash
		qid     uint64
	}
	var (
		parkedPtrs   []LogicalParkedPointerSnapshot
		recParked    logicalDigest
		items        []LogicalItemSnapshot
		coldTargets  []coldScanTarget
		hotRawBuf    []byte
		arenaReadErr error
	)

	for i := range p.stripes {
		st := &p.stripes[i]
		st.mu.Lock()
		for qid := range st.liveQIDs {
			h, d, ok := st.store.LookupByID(qid)
			if !ok {
				continue
			}
			ptr, hasPtr := st.store.PointerKeyFor(d)
			if !hasPtr {
				continue
			}
			ptrHash := ptr.PointerHash()

			if d.HasFlag(desc.FlagParked) {
				ps, hasPark := st.store.GetParkSide(h)
				if !hasPark {
					st.mu.Unlock()
					return LogicalStateSnapshot{}, fmt.Errorf("queue/engine: parked descriptor %x missing ParkSide", ptrHash)
				}
				wakeAtMS := ps.WakeAtMS
				if heapWake, inHeap := p.parked.Lookup(ptr); !inHeap || heapWake != wakeAtMS {
					st.mu.Unlock()
					return LogicalStateSnapshot{}, fmt.Errorf("queue/engine: parked heap mismatch for %x: inHeap=%v heapWake=%d descWake=%d",
						ptrHash, inHeap, heapWake, wakeAtMS)
				}
				parkedPtrs = append(parkedPtrs, LogicalParkedPointerSnapshot{
					PointerHash: ptrHash,
					WakeAtMS:    wakeAtMS,
				})
				recParked.add(parkedPointerDigest(ptrHash, wakeAtMS))
			}

			if d.HotLen() > 0 {
				_ = st.store.ForEachHot(h, func(hi desc.HotItem) bool {
					if ipSeq, leased := inProgByKey[hi.ItemKey]; leased && ipSeq == hi.EnqueueSeq {
						return true
					}
					if !isFinalizeHotItem(ptr, hi) &&
						(p.tracker.isCanceled(hi.ItemKey, hi.GroupID, ptr.Scope.L4, hi.EnqueueSeq) ||
							p.tracker.isPointerCanceledAt(ptr, hi.EnqueueSeq) ||
							p.tracker.isItemRemovedAt(hi.ItemKey, hi.EnqueueSeq, uint64(appliedSeq), nowSec)) {
						return true
					}
					raw, okRead := p.arena.ReadInto(ArenaHandle(hi.PayloadRef), hotRawBuf[:0])
					if !okRead {
						arenaReadErr = fmt.Errorf("queue/engine: snapshot missing hot Arena payload for key=%x", hi.ItemKey)
						return false
					}
					hotRawBuf = raw
					body, derr := decodeItemBody(raw)
					if derr != nil {
						arenaReadErr = fmt.Errorf("queue/engine: snapshot decode hot item body: %w", derr)
						return false
					}
					snapItem := LogicalItemSnapshot{
						PointerHash: ptrHash,
						ItemKey:     hi.ItemKey,
						EnqueueSeq:  hi.EnqueueSeq,
						GroupID:     body.GroupID,
						AtMS:        hi.AtMS,
						Flags:       body.Flags,
						Attempt:     uint32(minUint16Attempt(body.Attempt)),
					}
					if opts.IncludePayloads {
						snapItem.Attempt = body.Attempt
						snapItem.ScavengeCount = body.ScavengeCount
						snapItem.HasPayloadHash = true
						snapItem.PayloadHash = canonicalItemPayloadHash(&body)
					}
					items = append(items, snapItem)
					return true
				})
				if arenaReadErr != nil {
					st.mu.Unlock()
					return LogicalStateSnapshot{}, arenaReadErr
				}
			}

			if d.ColdCount() > 0 {
				coldTargets = append(coldTargets, coldScanTarget{
					ptr:     ptr,
					ptrHash: ptrHash,
					qid:     qid,
				})
			}
		}
		st.mu.Unlock()
	}

	if p.parkedDigest != recParked {
		return LogicalStateSnapshot{}, fmt.Errorf("queue/engine: parked incremental digest mismatch: inc=%016x%016x rec=%016x%016x",
			p.parkedDigest[0], p.parkedDigest[1], recParked[0], recParked[1])
	}
	if p.parked.Len() != int64(len(parkedPtrs)) || p.liveParkedPtrs.Load() != int64(len(parkedPtrs)) {
		return LogicalStateSnapshot{}, fmt.Errorf("queue/engine: parked index count mismatch: heap=%d atomic=%d descriptors=%d",
			p.parked.Len(), p.liveParkedPtrs.Load(), len(parkedPtrs))
	}
	if p.earliestParkWakeMS.Load() != p.parked.EarliestWakeMS() {
		return LogicalStateSnapshot{}, fmt.Errorf("queue/engine: earliestParkWakeMS mismatch: atomic=%d heap=%d",
			p.earliestParkWakeMS.Load(), p.parked.EarliestWakeMS())
	}

	incTotal := p.enumerableDigestLocked()
	var recTotal logicalDigest
	recTotal.add(recInProg)
	recTotal.add(recRuns)
	recTotal.add(recTracker)
	recTotal.add(recParked)
	if incTotal != recTotal {
		return LogicalStateSnapshot{}, fmt.Errorf("queue/engine: total enumerable digest mismatch: inc=%016x%016x rec=%016x%016x",
			incTotal[0], incTotal[1], recTotal[0], recTotal[1])
	}

	slices.SortFunc(parkedPtrs, func(a, b LogicalParkedPointerSnapshot) int {
		return bytes.Compare(a.PointerHash[:], b.PointerHash[:])
	})

	// 6. Scan coldstore for every pointer with ColdCount > 0 (off stripe locks).
	if p.cold != nil && len(coldTargets) > 0 {
		const pageSize = 1024
		var scanBuf []coldstore.ColdItem
		var filteredBuf []coldstore.ColdItem
		var liveCold []coldstore.ColdItem

		for _, target := range coldTargets {
			if err := ctx.Err(); err != nil {
				return LogicalStateSnapshot{}, err
			}
			var cursorAtMS int64
			var cursorKey queue.ItemKey
			hasCursor := false
			liveCold = liveCold[:0]

			for {
				var err error
				scanBuf, err = p.cold.ScanDueOrderAfterInto(
					ctx,
					target.qid,
					cursorAtMS,
					cursorKey,
					hasCursor,
					math.MaxInt64,
					pageSize,
					scanBuf[:0],
				)
				if err != nil {
					return LogicalStateSnapshot{}, err
				}
				if len(scanBuf) == 0 {
					break
				}
				last := scanBuf[len(scanBuf)-1]
				cursorAtMS = last.AtMS
				cursorKey = last.ItemKey
				hasCursor = true

				filteredBuf, _ = p.tracker.filterColdCandidatesMeta(target.ptr, scanBuf, filteredBuf[:0])
				for _, ci := range filteredBuf {
					if ipSeq, leased := inProgByKey[ci.ItemKey]; leased && ipSeq == ci.EnqueueSeq {
						continue
					}
					if !isFinalizeItem(ci.Flags, target.ptr, ci.GroupID, ci.ItemKey) &&
						p.tracker.isItemRemovedAt(ci.ItemKey, ci.EnqueueSeq, uint64(appliedSeq), nowSec) {
						continue
					}
					liveCold = append(liveCold, ci)
				}
				if len(scanBuf) < pageSize {
					break
				}
			}

			if len(liveCold) == 0 {
				continue
			}

			if !opts.IncludePayloads {
				for _, ci := range liveCold {
					items = append(items, LogicalItemSnapshot{
						PointerHash: target.ptrHash,
						ItemKey:     ci.ItemKey,
						EnqueueSeq:  ci.EnqueueSeq,
						GroupID:     ci.GroupID,
						AtMS:        ci.AtMS,
						Flags:       ci.Flags,
						Attempt:     uint32(ci.Attempt),
					})
				}
				continue
			}

			// Batch-read and CRC-verify coldlog payloads.
			const readChunk = 256
			refs := make([]coldlog.PayloadRef, 0, min(len(liveCold), readChunk))
			for off := 0; off < len(liveCold); off += readChunk {
				end := min(off+readChunk, len(liveCold))
				refs = refs[:0]
				for _, ci := range liveCold[off:end] {
					refs = append(refs, ci.Ref)
				}
				lease, rerr := p.cold.ReadPayloadBatch(ctx, tenantIDFromL1(target.ptr.Scope.L1), refs)
				if rerr != nil {
					return LogicalStateSnapshot{}, fmt.Errorf("queue/engine: snapshot read cold payloads: %w", rerr)
				}
				for j, ci := range liveCold[off:end] {
					raw := lease.Payload(j)
					body, derr := decodeItemBody(raw)
					if derr != nil {
						lease.Release()
						return LogicalStateSnapshot{}, fmt.Errorf("queue/engine: snapshot decode cold item body (key=%x): %w", ci.ItemKey, derr)
					}
					items = append(items, LogicalItemSnapshot{
						PointerHash:    target.ptrHash,
						ItemKey:        ci.ItemKey,
						EnqueueSeq:     ci.EnqueueSeq,
						GroupID:        body.GroupID,
						AtMS:           ci.AtMS,
						Flags:          body.Flags,
						Attempt:        body.Attempt,
						ScavengeCount:  body.ScavengeCount,
						HasPayloadHash: true,
						PayloadHash:    canonicalItemPayloadHash(&body),
					})
				}
				lease.Release()
			}
		}
	}

	slices.SortFunc(items, compareLogicalItemSnapshot)

	return LogicalStateSnapshot{
		AppliedSeq:        appliedSeq,
		EnumerableDigest:  incTotal,
		Items:             items,
		Leases:            leases,
		Runs:              runs,
		ScopePauses:       scopePauses,
		ScopePriorities:   scopePrios,
		PointerPriorities: ptrPrios,
		ParkedPointers:    parkedPtrs,
		FIFOPointers:      fifoPtrs,
	}, nil
}

func compareLogicalItemSnapshot(a, b LogicalItemSnapshot) int {
	if c := bytes.Compare(a.PointerHash[:], b.PointerHash[:]); c != 0 {
		return c
	}
	if c := a.ItemKey.Compare(b.ItemKey); c != 0 {
		return c
	}
	if c := cmp.Compare(a.EnqueueSeq, b.EnqueueSeq); c != 0 {
		return c
	}
	return cmp.Compare(a.AtMS, b.AtMS)
}

func compareLogicalItemKey(a, b LogicalItemSnapshot) int {
	if c := bytes.Compare(a.PointerHash[:], b.PointerHash[:]); c != 0 {
		return c
	}
	if c := a.ItemKey.Compare(b.ItemKey); c != 0 {
		return c
	}
	return cmp.Compare(a.EnqueueSeq, b.EnqueueSeq)
}

// CompareLogicalState compares two LogicalStateSnapshots and returns a sorted
// list of human-readable differences (or nil when both snapshots are logically
// identical).
func CompareLogicalState(a, b LogicalStateSnapshot) []string {
	var diffs []string
	if a.AppliedSeq != b.AppliedSeq {
		diffs = append(diffs, fmt.Sprintf("applied_seq: a=%d b=%d", a.AppliedSeq, b.AppliedSeq))
	}
	if a.EnumerableDigest != b.EnumerableDigest {
		diffs = append(diffs, fmt.Sprintf("enumerable_digest: a=%016x%016x b=%016x%016x",
			a.EnumerableDigest[0], a.EnumerableDigest[1], b.EnumerableDigest[0], b.EnumerableDigest[1]))
	}

	// 1. Live queued items.
	for i, j := 0, 0; i < len(a.Items) || j < len(b.Items); {
		switch {
		case j >= len(b.Items) || (i < len(a.Items) && compareLogicalItemKey(a.Items[i], b.Items[j]) < 0):
			it := a.Items[i]
			diffs = append(diffs, fmt.Sprintf("item only in a: ptr=%x key=%x seq=%d at=%d group=%x",
				it.PointerHash, it.ItemKey, it.EnqueueSeq, it.AtMS, it.GroupID))
			i++
		case i >= len(a.Items) || compareLogicalItemKey(a.Items[i], b.Items[j]) > 0:
			it := b.Items[j]
			diffs = append(diffs, fmt.Sprintf("item only in b: ptr=%x key=%x seq=%d at=%d group=%x",
				it.PointerHash, it.ItemKey, it.EnqueueSeq, it.AtMS, it.GroupID))
			j++
		default:
			if a.Items[i] != b.Items[j] {
				diffs = append(diffs, fmt.Sprintf("item differs ptr=%x key=%x seq=%d: a=%+v b=%+v",
					a.Items[i].PointerHash, a.Items[i].ItemKey, a.Items[i].EnqueueSeq, a.Items[i], b.Items[j]))
			}
			i++
			j++
		}
	}

	// 2. Confirmed leases.
	for i, j := 0, 0; i < len(a.Leases) || j < len(b.Leases); {
		switch {
		case j >= len(b.Leases) || (i < len(a.Leases) && a.Leases[i].ItemKey.Compare(b.Leases[j].ItemKey) < 0):
			l := a.Leases[i]
			diffs = append(diffs, fmt.Sprintf("lease only in a: key=%x ptr=%x seq=%d client=%q",
				l.ItemKey, l.PointerHash, l.EnqueueSeq, l.ClientID))
			i++
		case i >= len(a.Leases) || a.Leases[i].ItemKey.Compare(b.Leases[j].ItemKey) > 0:
			l := b.Leases[j]
			diffs = append(diffs, fmt.Sprintf("lease only in b: key=%x ptr=%x seq=%d client=%q",
				l.ItemKey, l.PointerHash, l.EnqueueSeq, l.ClientID))
			j++
		default:
			if a.Leases[i] != b.Leases[j] {
				diffs = append(diffs, fmt.Sprintf("lease differs key=%x: a=%+v b=%+v",
					a.Leases[i].ItemKey, a.Leases[i], b.Leases[j]))
			}
			i++
			j++
		}
	}

	// 3. Tracked runs & singletons.
	for i, j := 0, 0; i < len(a.Runs) || j < len(b.Runs); {
		switch {
		case j >= len(b.Runs) || (i < len(a.Runs) && bytes.Compare(a.Runs[i].GroupID[:], b.Runs[j].GroupID[:]) < 0):
			diffs = append(diffs, fmt.Sprintf("run only in a: group=%x %+v", a.Runs[i].GroupID, a.Runs[i]))
			i++
		case i >= len(a.Runs) || bytes.Compare(a.Runs[i].GroupID[:], b.Runs[j].GroupID[:]) > 0:
			diffs = append(diffs, fmt.Sprintf("run only in b: group=%x %+v", b.Runs[j].GroupID, b.Runs[j]))
			j++
		default:
			ra, rb := a.Runs[i], b.Runs[j]
			if ra.Scope != rb.Scope ||
				ra.FinalizeOnEmpty != rb.FinalizeOnEmpty ||
				ra.Finalizing != rb.Finalizing ||
				ra.SawEnqueueWhileFinalizing != rb.SawEnqueueWhileFinalizing ||
				ra.HasSingleton != rb.HasSingleton ||
				ra.SingletonKey != rb.SingletonKey ||
				!slices.Equal(ra.Items, rb.Items) {
				diffs = append(diffs, fmt.Sprintf("run differs group=%x: a=%+v b=%+v", ra.GroupID, ra, rb))
			}
			i++
			j++
		}
	}

	// 4. Scope pauses.
	cmpScopePauseKey := func(x, y LogicalScopePauseSnapshot) int {
		if c := cmp.Compare(x.Level, y.Level); c != 0 {
			return c
		}
		return bytes.Compare(x.ScopeID[:], y.ScopeID[:])
	}
	for i, j := 0, 0; i < len(a.ScopePauses) || j < len(b.ScopePauses); {
		switch {
		case j >= len(b.ScopePauses) || (i < len(a.ScopePauses) && cmpScopePauseKey(a.ScopePauses[i], b.ScopePauses[j]) < 0):
			diffs = append(diffs, fmt.Sprintf("scope_pause only in a: %+v", a.ScopePauses[i]))
			i++
		case i >= len(a.ScopePauses) || cmpScopePauseKey(a.ScopePauses[i], b.ScopePauses[j]) > 0:
			diffs = append(diffs, fmt.Sprintf("scope_pause only in b: %+v", b.ScopePauses[j]))
			j++
		default:
			if a.ScopePauses[i] != b.ScopePauses[j] {
				diffs = append(diffs, fmt.Sprintf("scope_pause differs: a=%+v b=%+v", a.ScopePauses[i], b.ScopePauses[j]))
			}
			i++
			j++
		}
	}

	// 5. Scope priorities.
	cmpScopePrioKey := func(x, y LogicalScopePrioritySnapshot) int {
		if c := cmp.Compare(x.Level, y.Level); c != 0 {
			return c
		}
		return bytes.Compare(x.ScopeID[:], y.ScopeID[:])
	}
	for i, j := 0, 0; i < len(a.ScopePriorities) || j < len(b.ScopePriorities); {
		switch {
		case j >= len(b.ScopePriorities) || (i < len(a.ScopePriorities) && cmpScopePrioKey(a.ScopePriorities[i], b.ScopePriorities[j]) < 0):
			diffs = append(diffs, fmt.Sprintf("scope_priority only in a: %+v", a.ScopePriorities[i]))
			i++
		case i >= len(a.ScopePriorities) || cmpScopePrioKey(a.ScopePriorities[i], b.ScopePriorities[j]) > 0:
			diffs = append(diffs, fmt.Sprintf("scope_priority only in b: %+v", b.ScopePriorities[j]))
			j++
		default:
			if a.ScopePriorities[i] != b.ScopePriorities[j] {
				diffs = append(diffs, fmt.Sprintf("scope_priority differs: a=%+v b=%+v", a.ScopePriorities[i], b.ScopePriorities[j]))
			}
			i++
			j++
		}
	}

	// 6. Pointer priorities.
	for i, j := 0, 0; i < len(a.PointerPriorities) || j < len(b.PointerPriorities); {
		switch {
		case j >= len(b.PointerPriorities) || (i < len(a.PointerPriorities) && bytes.Compare(a.PointerPriorities[i].PointerHash[:], b.PointerPriorities[j].PointerHash[:]) < 0):
			diffs = append(diffs, fmt.Sprintf("pointer_priority only in a: %+v", a.PointerPriorities[i]))
			i++
		case i >= len(a.PointerPriorities) || bytes.Compare(a.PointerPriorities[i].PointerHash[:], b.PointerPriorities[j].PointerHash[:]) > 0:
			diffs = append(diffs, fmt.Sprintf("pointer_priority only in b: %+v", b.PointerPriorities[j]))
			j++
		default:
			if a.PointerPriorities[i] != b.PointerPriorities[j] {
				diffs = append(diffs, fmt.Sprintf("pointer_priority differs: a=%+v b=%+v", a.PointerPriorities[i], b.PointerPriorities[j]))
			}
			i++
			j++
		}
	}

	// 7. Parked pointers.
	for i, j := 0, 0; i < len(a.ParkedPointers) || j < len(b.ParkedPointers); {
		switch {
		case j >= len(b.ParkedPointers) || (i < len(a.ParkedPointers) && bytes.Compare(a.ParkedPointers[i].PointerHash[:], b.ParkedPointers[j].PointerHash[:]) < 0):
			diffs = append(diffs, fmt.Sprintf("parked_pointer only in a: %+v", a.ParkedPointers[i]))
			i++
		case i >= len(a.ParkedPointers) || bytes.Compare(a.ParkedPointers[i].PointerHash[:], b.ParkedPointers[j].PointerHash[:]) > 0:
			diffs = append(diffs, fmt.Sprintf("parked_pointer only in b: %+v", b.ParkedPointers[j]))
			j++
		default:
			if a.ParkedPointers[i] != b.ParkedPointers[j] {
				diffs = append(diffs, fmt.Sprintf("parked_pointer differs: a=%+v b=%+v", a.ParkedPointers[i], b.ParkedPointers[j]))
			}
			i++
			j++
		}
	}

	// 8. Active FIFO pointers.
	for i, j := 0, 0; i < len(a.FIFOPointers) || j < len(b.FIFOPointers); {
		switch {
		case j >= len(b.FIFOPointers) || (i < len(a.FIFOPointers) && bytes.Compare(a.FIFOPointers[i].PointerHash[:], b.FIFOPointers[j].PointerHash[:]) < 0):
			diffs = append(diffs, fmt.Sprintf("fifo_pointer only in a: %+v", a.FIFOPointers[i]))
			i++
		case i >= len(a.FIFOPointers) || bytes.Compare(a.FIFOPointers[i].PointerHash[:], b.FIFOPointers[j].PointerHash[:]) > 0:
			diffs = append(diffs, fmt.Sprintf("fifo_pointer only in b: %+v", b.FIFOPointers[j]))
			j++
		default:
			if a.FIFOPointers[i] != b.FIFOPointers[j] {
				diffs = append(diffs, fmt.Sprintf("fifo_pointer differs: a=%+v b=%+v", a.FIFOPointers[i], b.FIFOPointers[j]))
			}
			i++
			j++
		}
	}

	if len(diffs) == 0 {
		return nil
	}
	slices.Sort(diffs)
	return diffs
}
