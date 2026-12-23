package cluster

import (
	"bytes"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
)

// partSnapInstallKey uniquely identifies one active or recently completed
// per-partition live migration snapshot install stream on a destination group.
type partSnapInstallKey struct {
	partID partition.PartitionID
	snapID uint64
}

// partSnapCompletedMeta records the final import metadata of a completed live
// partition snapshot install so idempotent retries of the Final chunk succeed
// without re-streaming or re-importing.
type partSnapCompletedMeta struct {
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

// MatchesFinalRetry reports whether req is an idempotent retry of the final
// chunk that produced c.
func (c partSnapCompletedMeta) MatchesFinalRetry(req PartSnapInstallReq) bool {
	return c.epoch == req.ExpectedEpoch &&
		c.snapSeq == req.SnapSeq &&
		(req.TargetGen == 0 || c.targetGen == 0 || c.targetGen == req.TargetGen) &&
		(c.finalChunkIndex == 0 || req.ChunkIndex == c.finalChunkIndex) &&
		c.lastChunk.matches(req.Entries)
}

// partSnapReadHandle is implemented by group-specific partition snapshot read
// sessions (*partSnapReadSession, *qPartSnapReadSession, future RunGroup).
// closeReadSession is guaranteed to be invoked at most once per registered
// session and strictly outside partSnapSessionTable.mu.
type partSnapReadHandle interface {
	comparable
	snapReadID() uint64
	setSnapReadID(id uint64)
	snapReadPartID() partition.PartitionID
	snapReadEpoch() partition.OwnershipEpoch
	snapReadLastAccess() time.Duration
	setSnapReadLastAccess(now time.Duration)
	closeReadSession()
}

// partSnapInstallHandle is implemented by group-specific partition snapshot
// install buffers (*partSnapInstallBuffer, *qPartSnapInstallBuffer, future RunGroup).
// abortInstall is guaranteed to be invoked at most once, strictly outside
// partSnapSessionTable.mu, and never while inUse == true or completed == true.
type partSnapInstallHandle interface {
	comparable
	installBase() *partSnapInstallBase
	abortInstall()
}

// partSnapReadBase provides the common metadata fields for partSnapReadHandle
// implementations.
type partSnapReadBase struct {
	id         uint64
	partID     partition.PartitionID
	epoch      partition.OwnershipEpoch
	lastAccess time.Duration
}

func (b *partSnapReadBase) snapReadID() uint64                      { return b.id }
func (b *partSnapReadBase) setSnapReadID(id uint64)                 { b.id = id }
func (b *partSnapReadBase) snapReadPartID() partition.PartitionID   { return b.partID }
func (b *partSnapReadBase) snapReadEpoch() partition.OwnershipEpoch { return b.epoch }
func (b *partSnapReadBase) snapReadLastAccess() time.Duration       { return b.lastAccess }
func (b *partSnapReadBase) setSnapReadLastAccess(now time.Duration) { b.lastAccess = now }

// partSnapInstallBase provides the shared lifecycle, chunk-ordering, and
// one-shot abort/complete state guarded by partSnapSessionTable.mu.
type partSnapInstallBase struct {
	epoch          partition.OwnershipEpoch
	targetGen      uint64
	nextChunkIndex uint64
	chunkIndexed   bool
	lastAccess     time.Duration
	inUse          bool
	aborted        bool
	completed      bool

	// O(1) RAM idempotent retry tracking for the most recent chunk.
	hasLastChunk      bool
	lastChunkFirstKey []byte
	lastChunkLastKey  []byte
	lastChunkCount    uint64
	lastChunkHash     uint64
}

func (b *partSnapInstallBase) installBase() *partSnapInstallBase { return b }

// MatchesLastChunk strictly checks whether entries match the immediately
// preceding chunk. For an empty slice it returns true only when the preceding
// chunk was also empty (!b.hasLastChunk).
func (b *partSnapInstallBase) MatchesLastChunk(entries []PartSnapEntry) bool {
	if len(entries) == 0 {
		return !b.hasLastChunk
	}
	if !b.hasLastChunk || b.lastChunkCount != uint64(len(entries)) {
		return false
	}
	if !bytes.Equal(b.lastChunkFirstKey, entries[0].Key) ||
		!bytes.Equal(b.lastChunkLastKey, entries[len(entries)-1].Key) {
		return false
	}
	return b.lastChunkHash == computePartSnapChunkDigest(entries)
}

// CheckChunkIndex enforces contiguous zero-based chunk ordering on an active
// staging buffer, rejecting gaps or out-of-order chunks with ErrCatchupAborted
// while allowing idempotent duplicate retries of the immediately preceding
// chunk (including unindexed multi-chunk streams with ChunkIndex == 0).
func (b *partSnapInstallBase) CheckChunkIndex(req PartSnapInstallReq) (isDuplicate bool, err error) {
	if !b.chunkIndexed && req.ChunkIndex == 0 {
		if b.nextChunkIndex >= 1 && b.MatchesLastChunk(req.Entries) {
			return true, nil
		}
		return false, nil
	}
	if req.ChunkIndex == b.nextChunkIndex {
		return false, nil
	}
	if b.nextChunkIndex > 0 && req.ChunkIndex == b.nextChunkIndex-1 {
		if b.MatchesLastChunk(req.Entries) {
			return true, nil
		}
		return false, fmt.Errorf("%w: snapshot chunk %d retry payload mismatch", ErrCatchupAborted, req.ChunkIndex)
	}
	return false, fmt.Errorf("%w: out-of-order snapshot chunk %d (want %d)", ErrCatchupAborted, req.ChunkIndex, b.nextChunkIndex)
}

// RecordLastChunk updates O(1) retry tracking metadata and advances the
// expected chunk index after a non-duplicate chunk is applied.
func (b *partSnapInstallBase) RecordLastChunk(req PartSnapInstallReq, meta partSnapChunkMeta) {
	if len(req.Entries) > 0 {
		b.hasLastChunk = true
		b.lastChunkFirstKey = bytes.Clone(req.Entries[0].Key)
		b.lastChunkLastKey = bytes.Clone(req.Entries[len(req.Entries)-1].Key)
		b.lastChunkCount = uint64(len(req.Entries))
		b.lastChunkHash = meta.digest
	} else {
		b.hasLastChunk = false
		b.lastChunkFirstKey = nil
		b.lastChunkLastKey = nil
		b.lastChunkCount = 0
		b.lastChunkHash = 0
	}
	if req.ChunkIndex > 0 {
		b.chunkIndexed = true
	}
	b.nextChunkIndex++
}

// partSnapSessionTable manages per-partition live migration snapshot read
// sessions, streaming install buffers, completed-install retry records, and
// monotonic per-partition staging target generations.
//
// Invariants:
//  1. Holds NO sys.Clock: RPC and maintenance callers pass monotonic `now`
//     explicitly; replicated Apply/Rebuild/Reset callers invoke clock-free
//     cleanup methods (ClearInstallsBelowEpoch, CloseReadsBelowEpoch, CloseAll,
//     AdvanceStagingGen) and never trigger onActivity.
//  2. One-shot off-lock teardown: closeReadSession() and abortInstall() are
//     NEVER called while holding mu (PartGroupPartMig [25]). Every install
//     buffer has abortInstall() called at most once and never while inUse == true
//     or completed == true.
//  3. Lock-free O(1) idle checks: activeCount always equals
//     len(reads) + len(installs) + len(completed).
type partSnapSessionTable[R partSnapReadHandle, B partSnapInstallHandle] struct {
	mu          lockrank.Mutex[lockrank.PartGroupPartMig]
	salt        uint64
	nextSnapID  uint64
	reads       map[uint64]R
	installs    map[partSnapInstallKey]B
	completed   map[partSnapInstallKey]partSnapCompletedMeta
	stagingGen  map[partition.PartitionID]uint64
	activeCount atomic.Int64
	onActivity  func()
}

func newPartSnapSessionTable[R partSnapReadHandle, B partSnapInstallHandle](
	salt uint64,
	onActivity func(),
) partSnapSessionTable[R, B] {
	return partSnapSessionTable[R, B]{
		salt:       salt,
		onActivity: onActivity,
	}
}

func (t *partSnapSessionTable[R, B]) syncActiveCountLocked() {
	t.activeCount.Store(int64(len(t.reads) + len(t.installs) + len(t.completed)))
}

func (t *partSnapSessionTable[R, B]) notifyActivity() {
	if t.onActivity != nil {
		t.onActivity()
	}
}

func closePartSnapReadHandles[R partSnapReadHandle](reads []R) {
	for _, r := range reads {
		r.closeReadSession()
	}
}

func abortPartSnapInstallHandles[B partSnapInstallHandle](bufs []B) {
	for _, b := range bufs {
		b.abortInstall()
	}
}

func (t *partSnapSessionTable[R, B]) claimIdleAbortLocked(b B) bool {
	base := b.installBase()
	if base == nil || base.inUse || base.aborted || base.completed {
		return false
	}
	base.aborted = true
	return true
}

// HasActive reports in O(1) without locking whether any read session,
// in-flight install buffer, or completed-install retry record is present.
func (t *partSnapSessionTable[R, B]) HasActive() bool {
	return t.activeCount.Load() > 0
}

// Counts returns the exact counts of active read sessions, in-flight install
// buffers, and completed-install retry records.
func (t *partSnapSessionTable[R, B]) Counts() (reads, installs, completed int) {
	t.mu.Lock()
	reads = len(t.reads)
	installs = len(t.installs)
	completed = len(t.completed)
	t.mu.Unlock()
	return reads, installs, completed
}

// HasActiveReadsOrInstalls reports whether any read session or in-flight
// install buffer is currently tracked (excluding completed retry metadata).
func (t *partSnapSessionTable[R, B]) HasActiveReadsOrInstalls() bool {
	if !t.HasActive() {
		return false
	}
	t.mu.Lock()
	active := len(t.reads) > 0 || len(t.installs) > 0
	t.mu.Unlock()
	return active
}

// HasExpired reports whether any tracked read session, idle install buffer, or
// completed-install retry record has exceeded partSnapSessionIdleTTL at now.
func (t *partSnapSessionTable[R, B]) HasExpired(now time.Duration) bool {
	if !t.HasActive() {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, s := range t.reads {
		if now-s.snapReadLastAccess() >= partSnapSessionIdleTTL {
			return true
		}
	}
	for _, b := range t.installs {
		base := b.installBase()
		if base != nil && !base.inUse && now-base.lastAccess >= partSnapSessionIdleTTL {
			return true
		}
	}
	for _, c := range t.completed {
		if now-c.lastAccess >= partSnapSessionIdleTTL {
			return true
		}
	}
	return false
}

// StagingGen returns the highest recorded staging TargetGen for partID.
func (t *partSnapSessionTable[R, B]) StagingGen(partID partition.PartitionID) uint64 {
	t.mu.Lock()
	gen := t.stagingGen[partID]
	t.mu.Unlock()
	return gen
}

// IsInstallAttached reports whether buf is still the active entry for key.
func (t *partSnapSessionTable[R, B]) IsInstallAttached(key partSnapInstallKey, buf B) bool {
	t.mu.Lock()
	cur, ok := t.installs[key]
	t.mu.Unlock()
	return ok && cur == buf
}

// -----------------------------------------------------------------------------
// Read session lifecycle
// -----------------------------------------------------------------------------

func (t *partSnapSessionTable[R, B]) evictExpiredReadsLocked(now time.Duration) []R {
	var evicted []R
	for id, s := range t.reads {
		if now-s.snapReadLastAccess() >= partSnapSessionIdleTTL {
			delete(t.reads, id)
			evicted = append(evicted, s)
		}
	}
	return evicted
}

func (t *partSnapSessionTable[R, B]) detachReadsForPartitionLocked(partID partition.PartitionID) []R {
	var detached []R
	for id, s := range t.reads {
		if s.snapReadPartID() == partID {
			delete(t.reads, id)
			detached = append(detached, s)
		}
	}
	return detached
}

func (t *partSnapSessionTable[R, B]) detachReadsBelowEpochLocked(partID partition.PartitionID, belowEpoch partition.OwnershipEpoch) []R {
	var detached []R
	for id, s := range t.reads {
		if s.snapReadPartID() == partID && s.snapReadEpoch() < belowEpoch {
			delete(t.reads, id)
			detached = append(detached, s)
		}
	}
	return detached
}

// PrepareNewRead evicts expired read sessions, detaches any existing read
// sessions for partID, closes them off-lock, and reports whether the active
// read-session cap is still saturated.
func (t *partSnapSessionTable[R, B]) PrepareNewRead(partID partition.PartitionID, now time.Duration) (atCap bool) {
	t.mu.Lock()
	evicted := t.evictExpiredReadsLocked(now)
	evicted = append(evicted, t.detachReadsForPartitionLocked(partID)...)
	atCap = len(t.reads) >= maxPartSnapReadSessions
	t.syncActiveCountLocked()
	t.mu.Unlock()
	closePartSnapReadHandles(evicted)
	return atCap
}

// RegisterRead validates caller invariants via validateLocked under mu,
// detaches any prior read sessions for sess's partition, enforces the global
// read-session cap, allocates a non-zero term/salt-tagged SnapID, registers
// sess, closes any replaced sessions off-lock, and invokes onActivity off-lock.
// On error, sess is NOT registered and the caller retains responsibility for
// closing sess.
func (t *partSnapSessionTable[R, B]) RegisterRead(
	sess R,
	term uint64,
	now time.Duration,
	validateLocked func() error,
) (uint64, error) {
	t.mu.Lock()
	locked := true
	defer func() {
		if locked {
			t.syncActiveCountLocked()
			t.mu.Unlock()
		}
	}()
	if validateLocked != nil {
		if err := validateLocked(); err != nil {
			return 0, err
		}
	}
	replaced := t.detachReadsForPartitionLocked(sess.snapReadPartID())
	if len(t.reads) >= maxPartSnapReadSessions {
		t.syncActiveCountLocked()
		locked = false
		t.mu.Unlock()
		closePartSnapReadHandles(replaced)
		return 0, fmt.Errorf("%w: too many active partition snapshot sessions", ErrCatchupAborted)
	}
	var id uint64
	for {
		t.nextSnapID++
		termPrefix := (term & 0xFFFF) << 48
		saltPrefix := (t.salt & 0xFFFF) << 32
		seqPart := t.nextSnapID & 0xFFFFFFFF
		if seqPart == 0 {
			t.nextSnapID++
			seqPart = t.nextSnapID & 0xFFFFFFFF
		}
		id = termPrefix | saltPrefix | seqPart
		if id == 0 {
			id = 1
		}
		if _, exists := t.reads[id]; !exists {
			break
		}
	}
	sess.setSnapReadID(id)
	sess.setSnapReadLastAccess(now)
	if t.reads == nil {
		t.reads = make(map[uint64]R)
	}
	t.reads[id] = sess
	t.syncActiveCountLocked()
	locked = false
	t.mu.Unlock()

	closePartSnapReadHandles(replaced)
	t.notifyActivity()
	return id, nil
}

// LookupAndTouchRead evicts expired reads, looks up snapID, updates its
// lastAccess to now when found, and closes expired reads off-lock.
func (t *partSnapSessionTable[R, B]) LookupAndTouchRead(snapID uint64, now time.Duration) (R, bool) {
	var zero R
	t.mu.Lock()
	evicted := t.evictExpiredReadsLocked(now)
	sess, ok := t.reads[snapID]
	if ok {
		sess.setSnapReadLastAccess(now)
	}
	t.syncActiveCountLocked()
	t.mu.Unlock()
	closePartSnapReadHandles(evicted)
	if !ok {
		return zero, false
	}
	return sess, true
}

// TouchRead updates lastAccess on snapID iff sess is still the registered
// handle for snapID.
func (t *partSnapSessionTable[R, B]) TouchRead(snapID uint64, sess R, now time.Duration) bool {
	t.mu.Lock()
	cur, ok := t.reads[snapID]
	matched := ok && cur == sess
	if matched {
		sess.setSnapReadLastAccess(now)
	}
	t.mu.Unlock()
	return matched
}

// CloseRead detaches and closes snapID off-lock (no-op if absent or 0).
func (t *partSnapSessionTable[R, B]) CloseRead(snapID uint64) {
	if snapID == 0 {
		return
	}
	t.mu.Lock()
	sess, ok := t.reads[snapID]
	if ok {
		delete(t.reads, snapID)
		t.syncActiveCountLocked()
	}
	t.mu.Unlock()
	if ok {
		sess.closeReadSession()
	}
}

// DetachAndCloseReadIfMatch detaches sess iff it is still registered under
// snapID, and closes it off-lock only when this call performed the detach so
// closeReadSession is never called twice for the same registered handle.
func (t *partSnapSessionTable[R, B]) DetachAndCloseReadIfMatch(snapID uint64, sess R) bool {
	t.mu.Lock()
	cur, ok := t.reads[snapID]
	matched := ok && cur == sess
	if matched {
		delete(t.reads, snapID)
		t.syncActiveCountLocked()
	}
	t.mu.Unlock()
	if matched {
		sess.closeReadSession()
	}
	return matched
}

// CloseReadsForReq implements uniform CloseOnly read-session teardown for both
// SnapID != 0 (specific session) and SnapID == 0 (all sessions matching
// PartitionID and optional OwnershipEpoch).
func (t *partSnapSessionTable[R, B]) CloseReadsForReq(req PartSnapReadReq) {
	var closed []R
	t.mu.Lock()
	if req.SnapID != 0 {
		if s, ok := t.reads[req.SnapID]; ok && s.snapReadPartID() == req.PartitionID &&
			(!req.OwnershipEpoch.Valid() || s.snapReadEpoch() == req.OwnershipEpoch) {
			delete(t.reads, req.SnapID)
			closed = append(closed, s)
		}
	} else {
		for id, s := range t.reads {
			if s.snapReadPartID() == req.PartitionID &&
				(!req.OwnershipEpoch.Valid() || s.snapReadEpoch() == req.OwnershipEpoch) {
				delete(t.reads, id)
				closed = append(closed, s)
			}
		}
	}
	t.syncActiveCountLocked()
	t.mu.Unlock()
	closePartSnapReadHandles(closed)
}

// CloseReadsForPartition detaches and closes all read sessions for partID.
func (t *partSnapSessionTable[R, B]) CloseReadsForPartition(partID partition.PartitionID) {
	t.mu.Lock()
	detached := t.detachReadsForPartitionLocked(partID)
	t.syncActiveCountLocked()
	t.mu.Unlock()
	closePartSnapReadHandles(detached)
}

// CloseReadsBelowEpoch detaches and closes all read sessions for partID whose
// ownership epoch is strictly less than belowEpoch.
func (t *partSnapSessionTable[R, B]) CloseReadsBelowEpoch(partID partition.PartitionID, belowEpoch partition.OwnershipEpoch) {
	t.mu.Lock()
	detached := t.detachReadsBelowEpochLocked(partID, belowEpoch)
	t.syncActiveCountLocked()
	t.mu.Unlock()
	closePartSnapReadHandles(detached)
}

// CloseAllReads detaches and closes all active read sessions off-lock.
func (t *partSnapSessionTable[R, B]) CloseAllReads() {
	t.mu.Lock()
	reads := t.reads
	t.reads = nil
	t.syncActiveCountLocked()
	t.mu.Unlock()
	for _, s := range reads {
		s.closeReadSession()
	}
}

// -----------------------------------------------------------------------------
// Install buffer lifecycle
// -----------------------------------------------------------------------------

func (t *partSnapSessionTable[R, B]) clearInstallsForPartitionLocked(partID partition.PartitionID) []B {
	var aborted []B
	for k, b := range t.installs {
		if k.partID != partID {
			continue
		}
		delete(t.installs, k)
		if t.claimIdleAbortLocked(b) {
			aborted = append(aborted, b)
		}
	}
	for k := range t.completed {
		if k.partID == partID {
			delete(t.completed, k)
		}
	}
	return aborted
}

func (t *partSnapSessionTable[R, B]) clearInstallsBelowEpochLocked(partID partition.PartitionID, belowEpoch partition.OwnershipEpoch) []B {
	var aborted []B
	for k, b := range t.installs {
		base := b.installBase()
		if k.partID != partID || (base != nil && base.epoch >= belowEpoch) {
			continue
		}
		delete(t.installs, k)
		if t.claimIdleAbortLocked(b) {
			aborted = append(aborted, b)
		}
	}
	for k, c := range t.completed {
		if k.partID == partID && c.epoch < belowEpoch {
			delete(t.completed, k)
		}
	}
	return aborted
}

func (t *partSnapSessionTable[R, B]) clearInstallsBelowGenLocked(partID partition.PartitionID, belowGen uint64) []B {
	var aborted []B
	for k, b := range t.installs {
		base := b.installBase()
		if k.partID != partID || (base != nil && base.targetGen >= belowGen) {
			continue
		}
		delete(t.installs, k)
		if t.claimIdleAbortLocked(b) {
			aborted = append(aborted, b)
		}
	}
	for k, c := range t.completed {
		if k.partID == partID && c.targetGen < belowGen {
			delete(t.completed, k)
		}
	}
	return aborted
}

func (t *partSnapSessionTable[R, B]) detachOtherInstallsLocked(partID partition.PartitionID, keepSnapID uint64) []B {
	var aborted []B
	for k, b := range t.installs {
		base := b.installBase()
		if k.partID != partID || k.snapID == keepSnapID || (base != nil && base.inUse) {
			continue
		}
		delete(t.installs, k)
		if t.claimIdleAbortLocked(b) {
			aborted = append(aborted, b)
		}
	}
	return aborted
}

func (t *partSnapSessionTable[R, B]) evictExpiredInstallsLocked(now time.Duration) []B {
	var evicted []B
	for k, b := range t.installs {
		base := b.installBase()
		if base != nil && !base.inUse && now-base.lastAccess >= partSnapSessionIdleTTL {
			delete(t.installs, k)
			if t.claimIdleAbortLocked(b) {
				evicted = append(evicted, b)
			}
		}
	}
	for k, c := range t.completed {
		if now-c.lastAccess >= partSnapSessionIdleTTL {
			delete(t.completed, k)
		}
	}
	return evicted
}

// ClearInstallsForPartition detaches all install buffers and completed records
// for partID and aborts idle buffers off-lock (inUse buffers self-abort on
// ReleaseInstall).
func (t *partSnapSessionTable[R, B]) ClearInstallsForPartition(partID partition.PartitionID) {
	t.mu.Lock()
	aborted := t.clearInstallsForPartitionLocked(partID)
	t.syncActiveCountLocked()
	t.mu.Unlock()
	abortPartSnapInstallHandles(aborted)
}

// ClearInstallsBelowEpoch detaches all install buffers and completed records
// for partID with epoch < belowEpoch, aborting idle buffers off-lock.
func (t *partSnapSessionTable[R, B]) ClearInstallsBelowEpoch(partID partition.PartitionID, belowEpoch partition.OwnershipEpoch) {
	t.mu.Lock()
	aborted := t.clearInstallsBelowEpochLocked(partID, belowEpoch)
	t.syncActiveCountLocked()
	t.mu.Unlock()
	abortPartSnapInstallHandles(aborted)
}

// ClearInstallsBelowGen detaches all install buffers and completed records for
// partID with targetGen < belowGen, aborting idle buffers off-lock.
func (t *partSnapSessionTable[R, B]) ClearInstallsBelowGen(partID partition.PartitionID, belowGen uint64) {
	t.mu.Lock()
	aborted := t.clearInstallsBelowGenLocked(partID, belowGen)
	t.syncActiveCountLocked()
	t.mu.Unlock()
	abortPartSnapInstallHandles(aborted)
}

// DetachOtherInstalls detaches and aborts idle install buffers for partID with
// snapID != keepSnapID.
func (t *partSnapSessionTable[R, B]) DetachOtherInstalls(partID partition.PartitionID, keepSnapID uint64) {
	t.mu.Lock()
	aborted := t.detachOtherInstallsLocked(partID, keepSnapID)
	t.syncActiveCountLocked()
	t.mu.Unlock()
	abortPartSnapInstallHandles(aborted)
}

// AdvanceStagingGen monotonically advances the recorded staging TargetGen for
// partID. When gen strictly advances and clearBuffers is true, only installs
// belonging to strictly older target generations (< gen) are detached and idle
// ones aborted off-lock (preserving installs at targetGen >= gen and letting
// inUse buffers self-abort on ReleaseInstall).
func (t *partSnapSessionTable[R, B]) AdvanceStagingGen(partID partition.PartitionID, gen uint64, clearBuffers bool) {
	if gen == 0 {
		return
	}
	var aborted []B
	t.mu.Lock()
	if t.stagingGen == nil {
		t.stagingGen = make(map[partition.PartitionID]uint64)
	}
	if gen > t.stagingGen[partID] {
		t.stagingGen[partID] = gen
		if clearBuffers {
			aborted = t.clearInstallsBelowGenLocked(partID, gen)
		}
		t.syncActiveCountLocked()
	}
	t.mu.Unlock()
	abortPartSnapInstallHandles(aborted)
}

// PreValidateInstall checks TargetGen, idempotent final-chunk completion, and
// active install buffer compatibility BEFORE fanning out to followers or
// mutating local state. Explicitly rejects inUse == true with ErrCatchupAborted
// without deleting or aborting the active buffer.
func (t *partSnapSessionTable[R, B]) PreValidateInstall(
	req PartSnapInstallReq,
	existingGen uint64,
	now time.Duration,
	extraValidateLocked func(buf B, isDup bool) error,
) (preCompleted partSnapCompletedMeta, hasPreCompleted bool, curGen uint64, err error) {
	key := partSnapInstallKey{partID: req.PartitionID, snapID: req.SnapID}
	var toAbort []B

	t.mu.Lock()
	locked := true
	defer func() {
		if locked {
			t.syncActiveCountLocked()
			t.mu.Unlock()
			abortPartSnapInstallHandles(toAbort)
		}
	}()
	toAbort = t.evictExpiredInstallsLocked(now)
	curGen = max(t.stagingGen[req.PartitionID], existingGen)
	if req.TargetGen > 0 && req.TargetGen < curGen {
		err = ErrPartStaleEpoch
	}
	if err == nil && req.Final && (req.TargetGen == 0 || req.TargetGen <= curGen) {
		if comp, ok := t.completed[key]; ok && comp.MatchesFinalRetry(req) {
			preCompleted = comp
			hasPreCompleted = true
		}
	}
	if err == nil && !hasPreCompleted {
		if req.TargetGen > curGen {
			if req.ChunkIndex > 0 {
				err = fmt.Errorf("%w: non-zero snapshot chunk %d without staging buffer", ErrCatchupAborted, req.ChunkIndex)
			}
		} else if buf, ok := t.installs[key]; ok {
			base := buf.installBase()
			if base == nil {
				delete(t.installs, key)
				err = fmt.Errorf("%w: invalid snapshot install buffer", ErrCatchupAborted)
			} else if base.inUse {
				// Self-contained concurrency guard: never touch or abort an inUse buffer.
				err = fmt.Errorf("%w: snapshot install session %d in use", ErrCatchupAborted, req.SnapID)
			} else if base.epoch != req.ExpectedEpoch || (req.TargetGen > 0 && base.targetGen != 0 && base.targetGen != req.TargetGen) {
				delete(t.installs, key)
				if t.claimIdleAbortLocked(buf) {
					toAbort = append(toAbort, buf)
				}
				err = ErrPartStaleEpoch
			} else if isDup, idxErr := base.CheckChunkIndex(req); idxErr != nil {
				delete(t.installs, key)
				if t.claimIdleAbortLocked(buf) {
					toAbort = append(toAbort, buf)
				}
				err = idxErr
			} else if extraValidateLocked != nil {
				if extraErr := extraValidateLocked(buf, isDup); extraErr != nil {
					delete(t.installs, key)
					if t.claimIdleAbortLocked(buf) {
						toAbort = append(toAbort, buf)
					}
					err = extraErr
				}
			}
		} else if req.ChunkIndex > 0 {
			err = fmt.Errorf("%w: non-zero snapshot chunk %d without staging buffer", ErrCatchupAborted, req.ChunkIndex)
		}
	}
	t.syncActiveCountLocked()
	locked = false
	t.mu.Unlock()

	abortPartSnapInstallHandles(toAbort)
	return preCompleted, hasPreCompleted, curGen, err
}

// CheckoutOrPrepareInstall checks out an existing idle install buffer (marking
// inUse = true so no concurrent cleanup can abort it) or prepares state for
// opening a fresh ChunkIndex == 0 staging buffer. Explicitly rejects inUse == true
// with ErrCatchupAborted.
func (t *partSnapSessionTable[R, B]) CheckoutOrPrepareInstall(
	req PartSnapInstallReq,
	existingGen uint64,
	now time.Duration,
) (buf B, found bool, effGen uint64, updateExistingGen bool, isDuplicateChunk bool, err error) {
	key := partSnapInstallKey{partID: req.PartitionID, snapID: req.SnapID}
	var toAbort []B

	t.mu.Lock()
	locked := true
	defer func() {
		if locked {
			t.syncActiveCountLocked()
			t.mu.Unlock()
			abortPartSnapInstallHandles(toAbort)
		}
	}()
	toAbort = t.evictExpiredInstallsLocked(now)
	if t.stagingGen == nil {
		t.stagingGen = make(map[partition.PartitionID]uint64)
	}
	curGen := max(t.stagingGen[req.PartitionID], existingGen)
	if req.TargetGen > 0 {
		if req.TargetGen < curGen {
			err = ErrPartStaleEpoch
		} else if req.TargetGen > curGen {
			if req.ChunkIndex > 0 {
				err = fmt.Errorf("%w: non-zero snapshot chunk %d without staging buffer", ErrCatchupAborted, req.ChunkIndex)
			} else {
				toAbort = append(toAbort, t.clearInstallsForPartitionLocked(req.PartitionID)...)
				t.stagingGen[req.PartitionID] = req.TargetGen
				curGen = req.TargetGen
				updateExistingGen = true
			}
		}
	}
	if err == nil {
		if b, ok := t.installs[key]; ok {
			base := b.installBase()
			if base == nil {
				delete(t.installs, key)
				err = fmt.Errorf("%w: invalid snapshot install buffer", ErrCatchupAborted)
			} else if base.inUse {
				// Self-contained concurrency guard: never overwrite or abort an inUse buffer.
				err = fmt.Errorf("%w: snapshot install session %d in use", ErrCatchupAborted, req.SnapID)
			} else if base.epoch != req.ExpectedEpoch || (req.TargetGen > 0 && base.targetGen != 0 && base.targetGen != req.TargetGen) {
				delete(t.installs, key)
				if t.claimIdleAbortLocked(b) {
					toAbort = append(toAbort, b)
				}
				err = ErrPartStaleEpoch
			} else if isDup, idxErr := base.CheckChunkIndex(req); idxErr != nil {
				delete(t.installs, key)
				if t.claimIdleAbortLocked(b) {
					toAbort = append(toAbort, b)
				}
				err = idxErr
			} else {
				isDuplicateChunk = isDup
				if req.TargetGen > base.targetGen {
					base.targetGen = req.TargetGen
				}
				base.lastAccess = now
				base.inUse = true
				effGen = max(curGen, max(req.TargetGen, base.targetGen))
				buf = b
				found = true
			}
		} else if req.ChunkIndex > 0 {
			err = fmt.Errorf("%w: non-zero snapshot chunk %d without staging buffer", ErrCatchupAborted, req.ChunkIndex)
		} else {
			toAbort = append(toAbort, t.detachOtherInstallsLocked(req.PartitionID, req.SnapID)...)
			effGen = max(curGen, req.TargetGen)
		}
	}
	t.syncActiveCountLocked()
	locked = false
	t.mu.Unlock()

	abortPartSnapInstallHandles(toAbort)
	return buf, found, effGen, updateExistingGen, isDuplicateChunk, err
}

// RegisterInstall validates caller invariants under mu and inserts cand under
// key with inUse = true. If validateLocked fails or key is already occupied,
// cand is aborted once off-lock and an error is returned.
func (t *partSnapSessionTable[R, B]) RegisterInstall(
	key partSnapInstallKey,
	cand B,
	now time.Duration,
	validateLocked func() error,
) error {
	base := cand.installBase()
	t.mu.Lock()
	locked := true
	defer func() {
		if !locked {
			return
		}
		shouldAbort := false
		if base != nil {
			base.inUse = false
			if !base.aborted && !base.completed {
				base.aborted = true
				shouldAbort = true
			}
		}
		t.syncActiveCountLocked()
		t.mu.Unlock()
		if shouldAbort {
			cand.abortInstall()
		}
	}()
	var regErr error
	if validateLocked != nil {
		regErr = validateLocked()
	}
	if regErr == nil {
		if _, exists := t.installs[key]; exists {
			regErr = fmt.Errorf("%w: snapshot install session %d already registered", ErrCatchupAborted, key.snapID)
		}
	}
	if regErr != nil {
		return regErr
	}
	if base != nil {
		base.inUse = true
		base.lastAccess = now
	}
	if t.installs == nil {
		t.installs = make(map[partSnapInstallKey]B)
	}
	t.installs[key] = cand
	t.syncActiveCountLocked()
	locked = false
	t.mu.Unlock()

	t.notifyActivity()
	return nil
}

// DetachAndAbortInstall is called by the active owner of buf (or on an idle
// buf) to remove buf from installs (if still attached), clear inUse, and abort
// it at most once strictly off-lock (never aborting a completed buffer).
func (t *partSnapSessionTable[R, B]) DetachAndAbortInstall(key partSnapInstallKey, buf B) {
	t.mu.Lock()
	if cur, ok := t.installs[key]; ok && cur == buf {
		delete(t.installs, key)
		t.syncActiveCountLocked()
	}
	base := buf.installBase()
	shouldAbort := false
	if base != nil {
		base.inUse = false
		if !base.aborted && !base.completed {
			base.aborted = true
			shouldAbort = true
		}
	}
	t.mu.Unlock()
	if shouldAbort {
		buf.abortInstall()
	}
}

// CompleteInstall atomically transitions key from in-flight installs to
// completed retry metadata, marking buf.completed = true and buf.aborted = true
// so ReleaseInstall never aborts a completed buffer.
func (t *partSnapSessionTable[R, B]) CompleteInstall(key partSnapInstallKey, buf B, meta partSnapCompletedMeta) {
	t.mu.Lock()
	if cur, ok := t.installs[key]; ok && cur == buf {
		delete(t.installs, key)
	}
	if base := buf.installBase(); base != nil {
		base.completed = true
		base.aborted = true
	}
	if t.completed == nil {
		t.completed = make(map[partSnapInstallKey]partSnapCompletedMeta)
	}
	t.completed[key] = meta
	t.syncActiveCountLocked()
	t.mu.Unlock()

	t.notifyActivity()
}

// ReleaseInstall is intended for a panic-safe defer immediately after acquiring
// or registering an inUse install buffer. It clears inUse, refreshes lastAccess,
// and—iff forceAbort is true or buf was concurrently detached while inUse—
// detaches and aborts buf at most once off-lock (never aborting completed or
// already-aborted buffers).
func (t *partSnapSessionTable[R, B]) ReleaseInstall(key partSnapInstallKey, buf B, now time.Duration, forceAbort bool) {
	t.mu.Lock()
	base := buf.installBase()
	if base != nil {
		base.inUse = false
		base.lastAccess = now
	}
	cur, attached := t.installs[key]
	detached := !attached || cur != buf
	if forceAbort && !detached {
		delete(t.installs, key)
		t.syncActiveCountLocked()
		detached = true
	}
	shouldAbort := (forceAbort || detached) && base != nil && !base.aborted && !base.completed
	if shouldAbort {
		base.aborted = true
	}
	t.mu.Unlock()
	if shouldAbort {
		buf.abortInstall()
	}
}

// -----------------------------------------------------------------------------
// Eviction & teardown
// -----------------------------------------------------------------------------

// EvictExpired closes expired read sessions and aborts expired idle install
// buffers strictly off-lock. O(1) lock-free no-op when HasActive() is false.
func (t *partSnapSessionTable[R, B]) EvictExpired(now time.Duration) {
	if !t.HasActive() {
		return
	}
	t.mu.Lock()
	evictedReads := t.evictExpiredReadsLocked(now)
	evictedInstalls := t.evictExpiredInstallsLocked(now)
	t.syncActiveCountLocked()
	t.mu.Unlock()

	closePartSnapReadHandles(evictedReads)
	abortPartSnapInstallHandles(evictedInstalls)
}

// CloseAll detaches all migration sessions, resets staging generations and
// activeCount to zero, and closes all reads plus ONLY idle install buffers
// off-lock. In-use install buffers are detached without aborting so their
// active installers detect detachment in ReleaseInstall and self-abort
// race-free.
func (t *partSnapSessionTable[R, B]) CloseAll() {
	t.mu.Lock()
	reads := t.reads
	installs := t.installs
	t.reads = nil
	t.installs = nil
	t.completed = nil
	t.stagingGen = nil
	idle := make([]B, 0, len(installs))
	for _, b := range installs {
		if t.claimIdleAbortLocked(b) {
			idle = append(idle, b)
		}
	}
	t.activeCount.Store(0)
	t.mu.Unlock()

	for _, s := range reads {
		s.closeReadSession()
	}
	abortPartSnapInstallHandles(idle)
}
