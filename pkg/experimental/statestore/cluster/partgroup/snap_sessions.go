package partgroup

import (
	"bytes"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/wire"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
)

// SnapInstallKey uniquely identifies one active or recently completed
// per-partition live migration snapshot install stream on a destination group.
type SnapInstallKey struct {
	PartID partition.PartitionID
	SnapID uint64
}

// SnapCompletedMeta records the final import metadata of a completed live
// partition snapshot install so idempotent retries of the Final chunk succeed
// without re-streaming or re-importing.
type SnapCompletedMeta struct {
	Epoch           partition.OwnershipEpoch
	SnapSeq         partition.PartitionSeq
	TargetGen       uint64
	Incarnation     uint64
	Digest          uint64
	ColdLogDigest   uint64
	LastChunk       SnapChunkMeta
	FinalChunkIndex uint64
	LastAccess      time.Duration
}

// MatchesFinalRetry reports whether req is an idempotent retry of the final
// chunk that produced c.
func (c SnapCompletedMeta) MatchesFinalRetry(req wire.PartSnapInstallReq) bool {
	return c.Epoch == req.ExpectedEpoch &&
		c.SnapSeq == req.SnapSeq &&
		(req.TargetGen == 0 || c.TargetGen == 0 || c.TargetGen == req.TargetGen) &&
		(c.FinalChunkIndex == 0 || req.ChunkIndex == c.FinalChunkIndex) &&
		c.LastChunk.Matches(req.Entries)
}

// SnapReadHandle is implemented by group-specific partition snapshot read
// sessions (*partSnapReadSession, *qPartSnapReadSession, future RunGroup).
// CloseReadSession is guaranteed to be invoked at most once per registered
// session and strictly outside SnapSessionTable.mu.
type SnapReadHandle interface {
	comparable
	SnapReadID() uint64
	SetSnapReadID(id uint64)
	SnapReadPartID() partition.PartitionID
	SnapReadEpoch() partition.OwnershipEpoch
	SnapReadLastAccess() time.Duration
	SetSnapReadLastAccess(now time.Duration)
	CloseReadSession()
}

// SnapInstallHandle is implemented by group-specific partition snapshot
// install buffers (*partSnapInstallBuffer, *qPartSnapInstallBuffer, future RunGroup).
// AbortInstall is guaranteed to be invoked at most once, strictly outside
// SnapSessionTable.mu, and never while InUse == true or Completed == true.
type SnapInstallHandle interface {
	comparable
	InstallBase() *SnapInstallBase
	AbortInstall()
}

// SnapReadBase provides the common metadata fields for SnapReadHandle
// implementations.
type SnapReadBase struct {
	ID         uint64
	PartID     partition.PartitionID
	Epoch      partition.OwnershipEpoch
	LastAccess time.Duration
}

func (b *SnapReadBase) SnapReadID() uint64                      { return b.ID }
func (b *SnapReadBase) SetSnapReadID(id uint64)                 { b.ID = id }
func (b *SnapReadBase) SnapReadPartID() partition.PartitionID   { return b.PartID }
func (b *SnapReadBase) SnapReadEpoch() partition.OwnershipEpoch { return b.Epoch }
func (b *SnapReadBase) SnapReadLastAccess() time.Duration       { return b.LastAccess }
func (b *SnapReadBase) SetSnapReadLastAccess(now time.Duration) { b.LastAccess = now }

// SnapInstallBase provides the shared lifecycle, chunk-ordering, and
// one-shot abort/complete state guarded by SnapSessionTable.mu.
type SnapInstallBase struct {
	Epoch          partition.OwnershipEpoch
	TargetGen      uint64
	NextChunkIndex uint64
	ChunkIndexed   bool
	LastAccess     time.Duration
	InUse          bool
	Aborted        bool
	Completed      bool

	// O(1) RAM idempotent retry tracking for the most recent chunk.
	hasLastChunk      bool
	lastChunkFirstKey []byte
	lastChunkLastKey  []byte
	lastChunkCount    uint64
	lastChunkHash     uint64
}

func (b *SnapInstallBase) InstallBase() *SnapInstallBase { return b }

// MatchesLastChunk strictly checks whether entries match the immediately
// preceding chunk. For an empty slice it returns true only when the preceding
// chunk was also empty (!b.hasLastChunk).
func (b *SnapInstallBase) MatchesLastChunk(entries []wire.PartSnapEntry) bool {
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
	return b.lastChunkHash == ComputeSnapChunkDigest(entries)
}

// CheckChunkIndex enforces contiguous zero-based chunk ordering on an active
// staging buffer, rejecting gaps or out-of-order chunks with ErrCatchupAborted
// while allowing idempotent duplicate retries of the immediately preceding
// chunk (including unindexed multi-chunk streams with ChunkIndex == 0).
func (b *SnapInstallBase) CheckChunkIndex(req wire.PartSnapInstallReq) (isDuplicate bool, err error) {
	if !b.ChunkIndexed && req.ChunkIndex == 0 {
		if b.NextChunkIndex >= 1 && b.MatchesLastChunk(req.Entries) {
			return true, nil
		}
		return false, nil
	}
	if req.ChunkIndex == b.NextChunkIndex {
		return false, nil
	}
	if b.NextChunkIndex > 0 && req.ChunkIndex == b.NextChunkIndex-1 {
		if b.MatchesLastChunk(req.Entries) {
			return true, nil
		}
		return false, fmt.Errorf("%w: snapshot chunk %d retry payload mismatch", wire.ErrCatchupAborted, req.ChunkIndex)
	}
	return false, fmt.Errorf("%w: out-of-order snapshot chunk %d (want %d)", wire.ErrCatchupAborted, req.ChunkIndex, b.NextChunkIndex)
}

// RecordLastChunk updates O(1) retry tracking metadata and advances the
// expected chunk index after a non-duplicate chunk is applied.
func (b *SnapInstallBase) RecordLastChunk(req wire.PartSnapInstallReq, meta SnapChunkMeta) {
	if len(req.Entries) > 0 {
		b.hasLastChunk = true
		b.lastChunkFirstKey = bytes.Clone(req.Entries[0].Key)
		b.lastChunkLastKey = bytes.Clone(req.Entries[len(req.Entries)-1].Key)
		b.lastChunkCount = uint64(len(req.Entries))
		b.lastChunkHash = meta.Digest
	} else {
		b.hasLastChunk = false
		b.lastChunkFirstKey = nil
		b.lastChunkLastKey = nil
		b.lastChunkCount = 0
		b.lastChunkHash = 0
	}
	if req.ChunkIndex > 0 {
		b.ChunkIndexed = true
	}
	b.NextChunkIndex++
}

// SnapSessionTable manages per-partition live migration snapshot read
// sessions, streaming install buffers, completed-install retry records, and
// monotonic per-partition staging target generations.
//
// Invariants:
//  1. Holds NO sys.Clock: RPC and maintenance callers pass monotonic `now`
//     explicitly; replicated Apply/Rebuild/Reset callers invoke clock-free
//     cleanup methods (ClearInstallsBelowEpoch, CloseReadsBelowEpoch, CloseAll,
//     AdvanceStagingGen) and never trigger onActivity.
//  2. One-shot off-lock teardown: CloseReadSession() and AbortInstall() are
//     NEVER called while holding mu (PartGroupPartMig [25]). Every install
//     buffer has AbortInstall() called at most once and never while InUse == true
//     or Completed == true.
//  3. Lock-free O(1) idle checks: activeCount always equals
//     len(reads) + len(installs) + len(completed).
type SnapSessionTable[R SnapReadHandle, B SnapInstallHandle] struct {
	mu          lockrank.Mutex[lockrank.PartGroupPartMig]
	salt        uint64
	nextSnapID  uint64
	reads       map[uint64]R
	installs    map[SnapInstallKey]B
	completed   map[SnapInstallKey]SnapCompletedMeta
	stagingGen  map[partition.PartitionID]uint64
	activeCount atomic.Int64
	onActivity  func()
}

func NewSnapSessionTable[R SnapReadHandle, B SnapInstallHandle](
	salt uint64,
	onActivity func(),
) SnapSessionTable[R, B] {
	return SnapSessionTable[R, B]{
		salt:       salt,
		onActivity: onActivity,
	}
}

func (t *SnapSessionTable[R, B]) syncActiveCountLocked() {
	t.activeCount.Store(int64(len(t.reads) + len(t.installs) + len(t.completed)))
}

func (t *SnapSessionTable[R, B]) notifyActivity() {
	if t.onActivity != nil {
		t.onActivity()
	}
}

func closeSnapReadHandles[R SnapReadHandle](reads []R) {
	for _, r := range reads {
		r.CloseReadSession()
	}
}

func abortSnapInstallHandles[B SnapInstallHandle](bufs []B) {
	for _, b := range bufs {
		b.AbortInstall()
	}
}

func (t *SnapSessionTable[R, B]) claimIdleAbortLocked(b B) bool {
	base := b.InstallBase()
	if base == nil || base.InUse || base.Aborted || base.Completed {
		return false
	}
	base.Aborted = true
	return true
}

// HasActive reports in O(1) without locking whether any read session,
// in-flight install buffer, or completed-install retry record is present.
func (t *SnapSessionTable[R, B]) HasActive() bool {
	return t.activeCount.Load() > 0
}

// Counts returns the exact counts of active read sessions, in-flight install
// buffers, and completed-install retry records.
func (t *SnapSessionTable[R, B]) Counts() (reads, installs, completed int) {
	t.mu.Lock()
	reads = len(t.reads)
	installs = len(t.installs)
	completed = len(t.completed)
	t.mu.Unlock()
	return reads, installs, completed
}

// HasActiveReadsOrInstalls reports whether any read session or in-flight
// install buffer is currently tracked (excluding completed retry metadata).
func (t *SnapSessionTable[R, B]) HasActiveReadsOrInstalls() bool {
	if !t.HasActive() {
		return false
	}
	t.mu.Lock()
	active := len(t.reads) > 0 || len(t.installs) > 0
	t.mu.Unlock()
	return active
}

// HasExpired reports whether any tracked read session, idle install buffer, or
// completed-install retry record has exceeded SnapSessionIdleTTL at now.
func (t *SnapSessionTable[R, B]) HasExpired(now time.Duration) bool {
	if !t.HasActive() {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, s := range t.reads {
		if now-s.SnapReadLastAccess() >= SnapSessionIdleTTL {
			return true
		}
	}
	for _, b := range t.installs {
		base := b.InstallBase()
		if base != nil && !base.InUse && now-base.LastAccess >= SnapSessionIdleTTL {
			return true
		}
	}
	for _, c := range t.completed {
		if now-c.LastAccess >= SnapSessionIdleTTL {
			return true
		}
	}
	return false
}

// StagingGen returns the highest recorded staging TargetGen for partID.
func (t *SnapSessionTable[R, B]) StagingGen(partID partition.PartitionID) uint64 {
	t.mu.Lock()
	gen := t.stagingGen[partID]
	t.mu.Unlock()
	return gen
}

// IsInstallAttached reports whether buf is still the active entry for key.
func (t *SnapSessionTable[R, B]) IsInstallAttached(key SnapInstallKey, buf B) bool {
	t.mu.Lock()
	cur, ok := t.installs[key]
	t.mu.Unlock()
	return ok && cur == buf
}

// -----------------------------------------------------------------------------
// Read session lifecycle
// -----------------------------------------------------------------------------

func (t *SnapSessionTable[R, B]) evictExpiredReadsLocked(now time.Duration) []R {
	var evicted []R
	for id, s := range t.reads {
		if now-s.SnapReadLastAccess() >= SnapSessionIdleTTL {
			delete(t.reads, id)
			evicted = append(evicted, s)
		}
	}
	return evicted
}

func (t *SnapSessionTable[R, B]) detachReadsForPartitionLocked(partID partition.PartitionID) []R {
	var detached []R
	for id, s := range t.reads {
		if s.SnapReadPartID() == partID {
			delete(t.reads, id)
			detached = append(detached, s)
		}
	}
	return detached
}

func (t *SnapSessionTable[R, B]) detachReadsBelowEpochLocked(partID partition.PartitionID, belowEpoch partition.OwnershipEpoch) []R {
	var detached []R
	for id, s := range t.reads {
		if s.SnapReadPartID() == partID && s.SnapReadEpoch() < belowEpoch {
			delete(t.reads, id)
			detached = append(detached, s)
		}
	}
	return detached
}

// PrepareNewRead evicts expired read sessions, detaches any existing read
// sessions for partID, closes them off-lock, and reports whether the active
// read-session cap is still saturated.
func (t *SnapSessionTable[R, B]) PrepareNewRead(partID partition.PartitionID, now time.Duration) (atCap bool) {
	t.mu.Lock()
	evicted := t.evictExpiredReadsLocked(now)
	evicted = append(evicted, t.detachReadsForPartitionLocked(partID)...)
	atCap = len(t.reads) >= MaxSnapReadSessions
	t.syncActiveCountLocked()
	t.mu.Unlock()
	closeSnapReadHandles(evicted)
	return atCap
}

// RegisterRead validates caller invariants via validateLocked under mu,
// detaches any prior read sessions for sess's partition, enforces the global
// read-session cap, allocates a non-zero term/salt-tagged SnapID, registers
// sess, closes any replaced sessions off-lock, and invokes onActivity off-lock.
// On error, sess is NOT registered and the caller retains responsibility for
// closing sess.
func (t *SnapSessionTable[R, B]) RegisterRead(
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
	replaced := t.detachReadsForPartitionLocked(sess.SnapReadPartID())
	if len(t.reads) >= MaxSnapReadSessions {
		t.syncActiveCountLocked()
		locked = false
		t.mu.Unlock()
		closeSnapReadHandles(replaced)
		return 0, fmt.Errorf("%w: too many active partition snapshot sessions", wire.ErrCatchupAborted)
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
	sess.SetSnapReadID(id)
	sess.SetSnapReadLastAccess(now)
	if t.reads == nil {
		t.reads = make(map[uint64]R)
	}
	t.reads[id] = sess
	t.syncActiveCountLocked()
	locked = false
	t.mu.Unlock()

	closeSnapReadHandles(replaced)
	t.notifyActivity()
	return id, nil
}

// LookupAndTouchRead evicts expired reads, looks up snapID, updates its
// LastAccess to now when found, and closes expired reads off-lock.
func (t *SnapSessionTable[R, B]) LookupAndTouchRead(snapID uint64, now time.Duration) (R, bool) {
	var zero R
	t.mu.Lock()
	evicted := t.evictExpiredReadsLocked(now)
	sess, ok := t.reads[snapID]
	if ok {
		sess.SetSnapReadLastAccess(now)
	}
	t.syncActiveCountLocked()
	t.mu.Unlock()
	closeSnapReadHandles(evicted)
	if !ok {
		return zero, false
	}
	return sess, true
}

// TouchRead updates LastAccess on snapID iff sess is still the registered
// handle for snapID.
func (t *SnapSessionTable[R, B]) TouchRead(snapID uint64, sess R, now time.Duration) bool {
	t.mu.Lock()
	cur, ok := t.reads[snapID]
	matched := ok && cur == sess
	if matched {
		sess.SetSnapReadLastAccess(now)
	}
	t.mu.Unlock()
	return matched
}

// CloseRead detaches and closes snapID off-lock (no-op if absent or 0).
func (t *SnapSessionTable[R, B]) CloseRead(snapID uint64) {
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
		sess.CloseReadSession()
	}
}

// DetachAndCloseReadIfMatch detaches sess iff it is still registered under
// snapID, and closes it off-lock only when this call performed the detach so
// CloseReadSession is never called twice for the same registered handle.
func (t *SnapSessionTable[R, B]) DetachAndCloseReadIfMatch(snapID uint64, sess R) bool {
	t.mu.Lock()
	cur, ok := t.reads[snapID]
	matched := ok && cur == sess
	if matched {
		delete(t.reads, snapID)
		t.syncActiveCountLocked()
	}
	t.mu.Unlock()
	if matched {
		sess.CloseReadSession()
	}
	return matched
}

// CloseReadsForReq implements uniform CloseOnly read-session teardown for both
// SnapID != 0 (specific session) and SnapID == 0 (all sessions matching
// PartitionID and optional OwnershipEpoch).
func (t *SnapSessionTable[R, B]) CloseReadsForReq(req wire.PartSnapReadReq) {
	var closed []R
	t.mu.Lock()
	if req.SnapID != 0 {
		if s, ok := t.reads[req.SnapID]; ok && s.SnapReadPartID() == req.PartitionID &&
			(!req.OwnershipEpoch.Valid() || s.SnapReadEpoch() == req.OwnershipEpoch) {
			delete(t.reads, req.SnapID)
			closed = append(closed, s)
		}
	} else {
		for id, s := range t.reads {
			if s.SnapReadPartID() == req.PartitionID &&
				(!req.OwnershipEpoch.Valid() || s.SnapReadEpoch() == req.OwnershipEpoch) {
				delete(t.reads, id)
				closed = append(closed, s)
			}
		}
	}
	t.syncActiveCountLocked()
	t.mu.Unlock()
	closeSnapReadHandles(closed)
}

// CloseReadsForPartition detaches and closes all read sessions for partID.
func (t *SnapSessionTable[R, B]) CloseReadsForPartition(partID partition.PartitionID) {
	t.mu.Lock()
	detached := t.detachReadsForPartitionLocked(partID)
	t.syncActiveCountLocked()
	t.mu.Unlock()
	closeSnapReadHandles(detached)
}

// CloseReadsBelowEpoch detaches and closes all read sessions for partID whose
// ownership epoch is strictly less than belowEpoch.
func (t *SnapSessionTable[R, B]) CloseReadsBelowEpoch(partID partition.PartitionID, belowEpoch partition.OwnershipEpoch) {
	t.mu.Lock()
	detached := t.detachReadsBelowEpochLocked(partID, belowEpoch)
	t.syncActiveCountLocked()
	t.mu.Unlock()
	closeSnapReadHandles(detached)
}

// CloseAllReads detaches and closes all active read sessions off-lock.
func (t *SnapSessionTable[R, B]) CloseAllReads() {
	t.mu.Lock()
	reads := t.reads
	t.reads = nil
	t.syncActiveCountLocked()
	t.mu.Unlock()
	for _, s := range reads {
		s.CloseReadSession()
	}
}

// -----------------------------------------------------------------------------
// Install buffer lifecycle
// -----------------------------------------------------------------------------

func (t *SnapSessionTable[R, B]) clearInstallsForPartitionLocked(partID partition.PartitionID) []B {
	var aborted []B
	for k, b := range t.installs {
		if k.PartID != partID {
			continue
		}
		delete(t.installs, k)
		if t.claimIdleAbortLocked(b) {
			aborted = append(aborted, b)
		}
	}
	for k := range t.completed {
		if k.PartID == partID {
			delete(t.completed, k)
		}
	}
	return aborted
}

func (t *SnapSessionTable[R, B]) clearInstallsBelowEpochLocked(partID partition.PartitionID, belowEpoch partition.OwnershipEpoch) []B {
	var aborted []B
	for k, b := range t.installs {
		base := b.InstallBase()
		if k.PartID != partID || (base != nil && base.Epoch >= belowEpoch) {
			continue
		}
		delete(t.installs, k)
		if t.claimIdleAbortLocked(b) {
			aborted = append(aborted, b)
		}
	}
	for k, c := range t.completed {
		if k.PartID == partID && c.Epoch < belowEpoch {
			delete(t.completed, k)
		}
	}
	return aborted
}

func (t *SnapSessionTable[R, B]) clearInstallsBelowGenLocked(partID partition.PartitionID, belowGen uint64) []B {
	var aborted []B
	for k, b := range t.installs {
		base := b.InstallBase()
		if k.PartID != partID || (base != nil && base.TargetGen >= belowGen) {
			continue
		}
		delete(t.installs, k)
		if t.claimIdleAbortLocked(b) {
			aborted = append(aborted, b)
		}
	}
	for k, c := range t.completed {
		if k.PartID == partID && c.TargetGen < belowGen {
			delete(t.completed, k)
		}
	}
	return aborted
}

func (t *SnapSessionTable[R, B]) detachOtherInstallsLocked(partID partition.PartitionID, keepSnapID uint64) []B {
	var aborted []B
	for k, b := range t.installs {
		base := b.InstallBase()
		if k.PartID != partID || k.SnapID == keepSnapID || (base != nil && base.InUse) {
			continue
		}
		delete(t.installs, k)
		if t.claimIdleAbortLocked(b) {
			aborted = append(aborted, b)
		}
	}
	return aborted
}

func (t *SnapSessionTable[R, B]) evictExpiredInstallsLocked(now time.Duration) []B {
	var evicted []B
	for k, b := range t.installs {
		base := b.InstallBase()
		if base != nil && !base.InUse && now-base.LastAccess >= SnapSessionIdleTTL {
			delete(t.installs, k)
			if t.claimIdleAbortLocked(b) {
				evicted = append(evicted, b)
			}
		}
	}
	for k, c := range t.completed {
		if now-c.LastAccess >= SnapSessionIdleTTL {
			delete(t.completed, k)
		}
	}
	return evicted
}

// ClearInstallsForPartition detaches all install buffers and completed records
// for partID and aborts idle buffers off-lock (InUse buffers self-abort on
// ReleaseInstall).
func (t *SnapSessionTable[R, B]) ClearInstallsForPartition(partID partition.PartitionID) {
	t.mu.Lock()
	aborted := t.clearInstallsForPartitionLocked(partID)
	t.syncActiveCountLocked()
	t.mu.Unlock()
	abortSnapInstallHandles(aborted)
}

// ClearInstallsBelowEpoch detaches all install buffers and completed records
// for partID with Epoch < belowEpoch, aborting idle buffers off-lock.
func (t *SnapSessionTable[R, B]) ClearInstallsBelowEpoch(partID partition.PartitionID, belowEpoch partition.OwnershipEpoch) {
	t.mu.Lock()
	aborted := t.clearInstallsBelowEpochLocked(partID, belowEpoch)
	t.syncActiveCountLocked()
	t.mu.Unlock()
	abortSnapInstallHandles(aborted)
}

// ClearInstallsBelowGen detaches all install buffers and completed records for
// partID with TargetGen < belowGen, aborting idle buffers off-lock.
func (t *SnapSessionTable[R, B]) ClearInstallsBelowGen(partID partition.PartitionID, belowGen uint64) {
	t.mu.Lock()
	aborted := t.clearInstallsBelowGenLocked(partID, belowGen)
	t.syncActiveCountLocked()
	t.mu.Unlock()
	abortSnapInstallHandles(aborted)
}

// DetachOtherInstalls detaches and aborts idle install buffers for partID with
// SnapID != keepSnapID.
func (t *SnapSessionTable[R, B]) DetachOtherInstalls(partID partition.PartitionID, keepSnapID uint64) {
	t.mu.Lock()
	aborted := t.detachOtherInstallsLocked(partID, keepSnapID)
	t.syncActiveCountLocked()
	t.mu.Unlock()
	abortSnapInstallHandles(aborted)
}

// AdvanceStagingGen monotonically advances the recorded staging TargetGen for
// partID. When gen strictly advances and clearBuffers is true, only installs
// belonging to strictly older target generations (< gen) are detached and idle
// ones aborted off-lock (preserving installs at TargetGen >= gen and letting
// InUse buffers self-abort on ReleaseInstall).
func (t *SnapSessionTable[R, B]) AdvanceStagingGen(partID partition.PartitionID, gen uint64, clearBuffers bool) {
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
	abortSnapInstallHandles(aborted)
}

// PreValidateInstall checks TargetGen, idempotent final-chunk completion, and
// active install buffer compatibility BEFORE fanning out to followers or
// mutating local state. Explicitly rejects InUse == true with ErrCatchupAborted
// without deleting or aborting the active buffer.
func (t *SnapSessionTable[R, B]) PreValidateInstall(
	req wire.PartSnapInstallReq,
	existingGen uint64,
	now time.Duration,
	extraValidateLocked func(buf B, isDup bool) error,
) (preCompleted SnapCompletedMeta, hasPreCompleted bool, curGen uint64, err error) {
	key := SnapInstallKey{PartID: req.PartitionID, SnapID: req.SnapID}
	var toAbort []B

	t.mu.Lock()
	locked := true
	defer func() {
		if locked {
			t.syncActiveCountLocked()
			t.mu.Unlock()
			abortSnapInstallHandles(toAbort)
		}
	}()
	toAbort = t.evictExpiredInstallsLocked(now)
	curGen = max(t.stagingGen[req.PartitionID], existingGen)
	if req.TargetGen > 0 && req.TargetGen < curGen {
		err = wire.ErrPartStaleEpoch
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
				err = fmt.Errorf("%w: non-zero snapshot chunk %d without staging buffer", wire.ErrCatchupAborted, req.ChunkIndex)
			}
		} else if buf, ok := t.installs[key]; ok {
			base := buf.InstallBase()
			if base == nil {
				delete(t.installs, key)
				err = fmt.Errorf("%w: invalid snapshot install buffer", wire.ErrCatchupAborted)
			} else if base.InUse {
				// Self-contained concurrency guard: never touch or abort an InUse buffer.
				err = fmt.Errorf("%w: snapshot install session %d in use", wire.ErrCatchupAborted, req.SnapID)
			} else if base.Epoch != req.ExpectedEpoch || (req.TargetGen > 0 && base.TargetGen != 0 && base.TargetGen != req.TargetGen) {
				delete(t.installs, key)
				if t.claimIdleAbortLocked(buf) {
					toAbort = append(toAbort, buf)
				}
				err = wire.ErrPartStaleEpoch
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
			err = fmt.Errorf("%w: non-zero snapshot chunk %d without staging buffer", wire.ErrCatchupAborted, req.ChunkIndex)
		}
	}
	t.syncActiveCountLocked()
	locked = false
	t.mu.Unlock()

	abortSnapInstallHandles(toAbort)
	return preCompleted, hasPreCompleted, curGen, err
}

// CheckoutOrPrepareInstall checks out an existing idle install buffer (marking
// InUse = true so no concurrent cleanup can abort it) or prepares state for
// opening a fresh ChunkIndex == 0 staging buffer. Explicitly rejects InUse == true
// with ErrCatchupAborted.
func (t *SnapSessionTable[R, B]) CheckoutOrPrepareInstall(
	req wire.PartSnapInstallReq,
	existingGen uint64,
	now time.Duration,
) (buf B, found bool, effGen uint64, updateExistingGen bool, isDuplicateChunk bool, err error) {
	key := SnapInstallKey{PartID: req.PartitionID, SnapID: req.SnapID}
	var toAbort []B

	t.mu.Lock()
	locked := true
	defer func() {
		if locked {
			t.syncActiveCountLocked()
			t.mu.Unlock()
			abortSnapInstallHandles(toAbort)
		}
	}()
	toAbort = t.evictExpiredInstallsLocked(now)
	if t.stagingGen == nil {
		t.stagingGen = make(map[partition.PartitionID]uint64)
	}
	curGen := max(t.stagingGen[req.PartitionID], existingGen)
	if req.TargetGen > 0 {
		if req.TargetGen < curGen {
			err = wire.ErrPartStaleEpoch
		} else if req.TargetGen > curGen {
			if req.ChunkIndex > 0 {
				err = fmt.Errorf("%w: non-zero snapshot chunk %d without staging buffer", wire.ErrCatchupAborted, req.ChunkIndex)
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
			base := b.InstallBase()
			if base == nil {
				delete(t.installs, key)
				err = fmt.Errorf("%w: invalid snapshot install buffer", wire.ErrCatchupAborted)
			} else if base.InUse {
				// Self-contained concurrency guard: never overwrite or abort an InUse buffer.
				err = fmt.Errorf("%w: snapshot install session %d in use", wire.ErrCatchupAborted, req.SnapID)
			} else if base.Epoch != req.ExpectedEpoch || (req.TargetGen > 0 && base.TargetGen != 0 && base.TargetGen != req.TargetGen) {
				delete(t.installs, key)
				if t.claimIdleAbortLocked(b) {
					toAbort = append(toAbort, b)
				}
				err = wire.ErrPartStaleEpoch
			} else if isDup, idxErr := base.CheckChunkIndex(req); idxErr != nil {
				delete(t.installs, key)
				if t.claimIdleAbortLocked(b) {
					toAbort = append(toAbort, b)
				}
				err = idxErr
			} else {
				isDuplicateChunk = isDup
				if req.TargetGen > base.TargetGen {
					base.TargetGen = req.TargetGen
				}
				base.LastAccess = now
				base.InUse = true
				effGen = max(curGen, max(req.TargetGen, base.TargetGen))
				buf = b
				found = true
			}
		} else if req.ChunkIndex > 0 {
			err = fmt.Errorf("%w: non-zero snapshot chunk %d without staging buffer", wire.ErrCatchupAborted, req.ChunkIndex)
		} else {
			toAbort = append(toAbort, t.detachOtherInstallsLocked(req.PartitionID, req.SnapID)...)
			effGen = max(curGen, req.TargetGen)
		}
	}
	t.syncActiveCountLocked()
	locked = false
	t.mu.Unlock()

	abortSnapInstallHandles(toAbort)
	return buf, found, effGen, updateExistingGen, isDuplicateChunk, err
}

// RegisterInstall validates caller invariants under mu and inserts cand under
// key with InUse = true. If validateLocked fails or key is already occupied,
// cand is aborted once off-lock and an error is returned.
func (t *SnapSessionTable[R, B]) RegisterInstall(
	key SnapInstallKey,
	cand B,
	now time.Duration,
	validateLocked func() error,
) error {
	base := cand.InstallBase()
	t.mu.Lock()
	locked := true
	defer func() {
		if !locked {
			return
		}
		shouldAbort := false
		if base != nil {
			base.InUse = false
			if !base.Aborted && !base.Completed {
				base.Aborted = true
				shouldAbort = true
			}
		}
		t.syncActiveCountLocked()
		t.mu.Unlock()
		if shouldAbort {
			cand.AbortInstall()
		}
	}()
	var regErr error
	if validateLocked != nil {
		regErr = validateLocked()
	}
	if regErr == nil {
		if _, exists := t.installs[key]; exists {
			regErr = fmt.Errorf("%w: snapshot install session %d already registered", wire.ErrCatchupAborted, key.SnapID)
		}
	}
	if regErr != nil {
		return regErr
	}
	if base != nil {
		base.InUse = true
		base.LastAccess = now
	}
	if t.installs == nil {
		t.installs = make(map[SnapInstallKey]B)
	}
	t.installs[key] = cand
	t.syncActiveCountLocked()
	locked = false
	t.mu.Unlock()

	t.notifyActivity()
	return nil
}

// DetachAndAbortInstall is called by the active owner of buf (or on an idle
// buf) to remove buf from installs (if still attached), clear InUse, and abort
// it at most once strictly off-lock (never aborting a completed buffer).
func (t *SnapSessionTable[R, B]) DetachAndAbortInstall(key SnapInstallKey, buf B) {
	t.mu.Lock()
	if cur, ok := t.installs[key]; ok && cur == buf {
		delete(t.installs, key)
		t.syncActiveCountLocked()
	}
	base := buf.InstallBase()
	shouldAbort := false
	if base != nil {
		base.InUse = false
		if !base.Aborted && !base.Completed {
			base.Aborted = true
			shouldAbort = true
		}
	}
	t.mu.Unlock()
	if shouldAbort {
		buf.AbortInstall()
	}
}

// CompleteInstall atomically transitions key from in-flight installs to
// completed retry metadata, marking buf.Completed = true and buf.Aborted = true
// so ReleaseInstall never aborts a completed buffer.
func (t *SnapSessionTable[R, B]) CompleteInstall(key SnapInstallKey, buf B, meta SnapCompletedMeta) {
	t.mu.Lock()
	if cur, ok := t.installs[key]; ok && cur == buf {
		delete(t.installs, key)
	}
	if base := buf.InstallBase(); base != nil {
		base.Completed = true
		base.Aborted = true
	}
	if t.completed == nil {
		t.completed = make(map[SnapInstallKey]SnapCompletedMeta)
	}
	t.completed[key] = meta
	t.syncActiveCountLocked()
	t.mu.Unlock()

	t.notifyActivity()
}

// ReleaseInstall is intended for a panic-safe defer immediately after acquiring
// or registering an InUse install buffer. It clears InUse, refreshes LastAccess,
// and—iff forceAbort is true or buf was concurrently detached while InUse—
// detaches and aborts buf at most once off-lock (never aborting completed or
// already-aborted buffers).
func (t *SnapSessionTable[R, B]) ReleaseInstall(key SnapInstallKey, buf B, now time.Duration, forceAbort bool) {
	t.mu.Lock()
	base := buf.InstallBase()
	if base != nil {
		base.InUse = false
		base.LastAccess = now
	}
	cur, attached := t.installs[key]
	detached := !attached || cur != buf
	if forceAbort && !detached {
		delete(t.installs, key)
		t.syncActiveCountLocked()
		detached = true
	}
	shouldAbort := (forceAbort || detached) && base != nil && !base.Aborted && !base.Completed
	if shouldAbort {
		base.Aborted = true
	}
	t.mu.Unlock()
	if shouldAbort {
		buf.AbortInstall()
	}
}

// -----------------------------------------------------------------------------
// Eviction & teardown
// -----------------------------------------------------------------------------

// EvictExpired closes expired read sessions and aborts expired idle install
// buffers strictly off-lock. O(1) lock-free no-op when HasActive() is false.
func (t *SnapSessionTable[R, B]) EvictExpired(now time.Duration) {
	if !t.HasActive() {
		return
	}
	t.mu.Lock()
	evictedReads := t.evictExpiredReadsLocked(now)
	evictedInstalls := t.evictExpiredInstallsLocked(now)
	t.syncActiveCountLocked()
	t.mu.Unlock()

	closeSnapReadHandles(evictedReads)
	abortSnapInstallHandles(evictedInstalls)
}

// CloseAll detaches all migration sessions, resets staging generations and
// activeCount to zero, and closes all reads plus ONLY idle install buffers
// off-lock. In-use install buffers are detached without aborting so their
// active installers detect detachment in ReleaseInstall and self-abort
// race-free.
func (t *SnapSessionTable[R, B]) CloseAll() {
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
		s.CloseReadSession()
	}
	abortSnapInstallHandles(idle)
}
