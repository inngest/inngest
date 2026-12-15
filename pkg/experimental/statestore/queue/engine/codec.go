package engine

import (
	"encoding/binary"
	"errors"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

// ErrBadPayload is returned by DecodeMutations when a WAL record is empty,
// truncated, uses an unknown op, or violates size/structural limits.
var ErrBadPayload = errors.New("statestore/queue: malformed mutation payload")

const (
	mutFlagProvisional       uint8 = 1 << 0
	mutFlagConfirm           uint8 = 1 << 1
	mutFlagHasPointer        uint8 = 1 << 2
	mutFlagHasFlags          uint8 = 1 << 3
	mutFlagReplacePayload    uint8 = 1 << 4
	mutFlagSequential        uint8 = 1 << 5
	mutFlagProvisionalExpiry uint8 = 1 << 6
	mutFlagConfirmedScavenge uint8 = 1 << 7

	// OpEnqueue-specific flags reusing bits unused by OpEnqueue.
	mutFlagEnqueueHasAttempt      uint8 = 1 << 0
	mutFlagEnqueueHasSingletonKey uint8 = 1 << 1
	mutFlagEnqueueTrackSingleton  uint8 = 1 << 2
	mutFlagEnqueueCanceled        uint8 = 1 << 3

	// OpReleaseSingleton-specific flag.
	mutFlagReleaseHasExpected uint8 = 1 << 0

	// OpClaim-specific flags reusing bits unused by OpClaim.
	mutFlagHasExpectedMutLSN uint8 = 1 << 1
	mutFlagHasLookaheadMS    uint8 = 1 << 2

	// OpRequeue-specific flags (2-byte uint16 bits field).
	mutFlagIsScavenge              uint8  = 1 << 0
	mutFlagHasExpectedExpiry       uint8  = 1 << 1
	mutFlagHasExpectedLeaseVersion uint8  = 1 << 5
	mutFlagRequeueHasAttempt       uint16 = 1 << 8
	mutFlagRequeueHasSupersedeLSN  uint16 = 1 << 9
	mutFlagRequeueDropCanceled     uint16 = 1 << 10

	// opEnqueueSupersedeLSNOffset is the byte offset of SupersedeTombstoneLSN
	// in an encoded OpEnqueue mutation.  the fields before it are op(1),
	// ptr(PointerKeyWireLen), groupID(16), itemHash(16), atMS(8) and nowMS(8).
	opEnqueueSupersedeLSNOffset = 1 + queue.PointerKeyWireLen + 16 + 16 + 8 + 8

	// OpUnparkBucket-specific flag reusing bit 0 (unused by OpUnparkBucket).
	mutFlagConditionalOnExpiry uint8 = 1 << 0

	// OpAckLease-specific flag reusing bit 1 (unused by OpAckLease).
	mutFlagHasIdempotencyTTL uint8 = 1 << 1

	// OpSetScopePriority-specific flag.
	mutFlagExplicit uint8 = 1 << 0

	// OpMutateItemByID-specific flags.
	mutFlagMutateDelete            uint8 = 1 << 0
	mutFlagMutateHasAtMS           uint8 = 1 << 1
	mutFlagMutateResetAttempt      uint8 = 1 << 2
	mutFlagMutateHasIdempotencyTTL uint8 = 1 << 3
	mutFlagMutateHasSnapshot       uint8 = 1 << 4
	mutFlagMutateHasExpectedMutLSN uint8 = 1 << 5
	mutFlagMutateUnleasedOnly      uint8 = 1 << 6
)

// mutationWireLen returns the exact encoded byte length of m.
func mutationWireLen(m *Mutation) int {
	switch m.Op {
	case OpEnqueue:
		// op(1) + ptr(84) + groupID(16) + itemHash(16) + atMS(8) + nowMS(8) + supersedeTombLSN(8) + flags(2) + bits(1)
		// + idLen(2) + id + ckLen(4) + ck + plLen(4) + pl
		// + [attempt(4) if Attempt != 0] + [singletonKeyHash(16) if HasSingletonKey]
		n := 1 + queue.PointerKeyWireLen + 16 + 16 + 8 + 8 + 8 + 2 + 1 + 2 + len(m.ItemID) + 4 + len(m.ConstraintKeys) + 4 + len(m.Payload)
		if m.Attempt != 0 {
			n += 4
		}
		if m.HasSingletonKey {
			n += 16
		}
		return n
	case OpClaim:
		// op(1) + ptr(84) + itemHash(16) + leaseToken(8) + leaseExp(8) + owner(16) + nowMS(8) + bits(1) + clientIDLen(1) + clientID
		// + groupID(16) + atMS(8) + enqLSN(8) + flags(2) + attempt(4) + scavCount(4) + provExp(4)
		// + idLen(2) + id + ckLen(4) + ck + plLen(4) + pl
		// + [expectedMutLSN(8) if ExpectedMutLSN != 0] + [lookaheadMS(8) if LookaheadMS != 0]
		cidLen := min(len(m.ClientID), queue.MaxClientIDBytes)
		n := 1 + queue.PointerKeyWireLen + 16 + 8 + 8 + 16 + 8 + 1 + 1 + cidLen +
			16 + 8 + 8 + 2 + 4 + 4 + 4 + 2 + len(m.ItemID) + 4 + len(m.ConstraintKeys) + 4 + len(m.Payload)
		if m.ExpectedMutLSN != 0 {
			n += 8
		}
		if m.LookaheadMS != 0 {
			n += 8
		}
		return n
	case OpExtendLease:
		// op(1) + itemHash(16) + leaseToken(8) + leaseExp(8) + bits(1)
		return 1 + 16 + 8 + 8 + 1
	case OpAckLease:
		// op(1) + itemHash(16) + leaseToken(8) + nowMS(8) + bits(1) + [idempotencyTTLMS(8) if > 0]
		n := 1 + 16 + 8 + 8 + 1
		if m.IdempotencyTTLMS > 0 {
			n += 8
		}
		return n
	case OpUnclaim:
		// op(1) + ptr(84) + itemHash(16) + leaseToken(8) + atMS(8) + nowMS(8)
		return 1 + queue.PointerKeyWireLen + 16 + 8 + 8 + 8
	case OpRequeue:
		// op(1) + itemHash(16) + leaseToken(8) + atMS(8) + nowMS(8) + bits(2)
		// + [ptr(84) if HasPointer] + [flags(2) if HasFlags] + [plLen(4)+pl if ReplacePayload]
		// + [expectedExpiresAtMS(8) if ExpectedExpiresAtMS != 0]
		// + [expectedLeaseVersion(4) if HasExpectedLeaseVersion]
		// + [attempt(4) if HasAttempt]
		n := 1 + 16 + 8 + 8 + 8 + 2
		if m.HasPointer {
			n += queue.PointerKeyWireLen
		}
		if m.HasFlags {
			n += 2
		}
		if m.ReplacePayload {
			n += 4 + len(m.Payload)
		}
		if m.ExpectedExpiresAtMS != 0 {
			n += 8
		}
		if m.HasExpectedLeaseVersion {
			n += 4
		}
		if m.HasAttempt {
			n += 4
		}
		if m.HasPointer || m.SupersedeTombstoneLSN != 0 {
			n += 8
		}
		return n
	case OpCancelGroup:
		// op(1) + groupID(16)
		return 1 + 16
	case OpCancelItem:
		// op(1) + ptr(84) + itemHash(16) + groupID(16)
		return 1 + queue.PointerKeyWireLen + 16 + 16
	case OpCancelPointer:
		// op(1) + ptr(84)
		return 1 + queue.PointerKeyWireLen
	case OpBulkCancel:
		// op(1) + groupScope(16) + startMS(8) + endMS(8)
		return 1 + 16 + 8 + 8
	case OpParkBucket:
		// op(1) + ptr(84) + wakeAtMS(8) + nowMS(8)
		return 1 + queue.PointerKeyWireLen + 8 + 8
	case OpUnparkBucket:
		// op(1) + groupScope(16) + nowMS(8) + bits(1) + [ptr(84) if HasPointer]
		n := 1 + 16 + 8 + 1
		if m.HasPointer {
			n += queue.PointerKeyWireLen
		}
		return n
	case OpSetScopePriority:
		// op(1) + level(1) + priority(2) + version(8) + bits(1) + (ptr(84) | scopeID(16))
		n := 1 + 1 + 2 + 8 + 1
		if m.ScopeLevel == queue.ScopeLevelPointer {
			n += queue.PointerKeyWireLen
		} else {
			n += 16
		}
		return n
	case OpPauseScope, OpUnpauseScope:
		// op(1) + level(1) + scopeID(16) + version(8)
		return 1 + 1 + 16 + 8
	case OpMutateItemByID:
		// op(1) + itemHash(16) + nowMS(8) + bits(1) + [atMS(8)] + [idemTTL(8)] + [expectedMutLSN(8)] + [snapshot]
		n := 1 + 16 + 8 + 1
		if m.MutateHasAtMS {
			n += 8
		}
		if m.IdempotencyTTLMS > 0 {
			n += 8
		}
		if m.ExpectedMutLSN != 0 {
			n += 8
		}
		if m.MutateHasSnapshot {
			n += queue.PointerKeyWireLen + 16 + 8 + 2 + 4 + 4 + 4 + 2 + len(m.ItemID) + 4 + len(m.ConstraintKeys) + 4 + len(m.Payload)
		}
		return n
	case OpReleaseSingleton:
		// op(1) + scopeL4(16) + keyHash(16) + bits(1) + [expectedGroupID(16) if non-zero]
		n := 1 + 16 + 16 + 1
		var zero [16]byte
		if m.GroupID != zero {
			n += 16
		}
		return n
	case OpReconcileRun:
		// op(1) + kind(1) + groupID(16) + ptr(84) + nowMS(8) + keyCount(2) + keys(16 each)
		return 1 + 1 + 16 + queue.PointerKeyWireLen + 8 + 2 + len(m.Payload)
	case OpTrackerDigest:
		// op(1) + digestLSN(8) + digest(16)
		return 1 + 8 + 16
	default:
		return 1
	}
}

// AppendMutations encodes muts sequentially onto dst with zero allocations when
// dst has sufficient capacity.
func AppendMutations(dst []byte, muts []Mutation) []byte {
	for i := range muts {
		dst = AppendMutation(dst, &muts[i])
	}
	return dst
}

// AppendMutation encodes a single Mutation onto dst with zero allocations when
// dst has sufficient capacity.
func AppendMutation(dst []byte, m *Mutation) []byte {
	var ptrBuf [queue.PointerKeyWireLen]byte
	dst = append(dst, byte(m.Op))
	switch m.Op {
	case OpEnqueue:
		m.Pointer.EncodeCanonical(&ptrBuf)
		dst = append(dst, ptrBuf[:]...)
		dst = append(dst, m.GroupID[:]...)
		dst = append(dst, m.ItemIDHash[:]...)
		dst = binary.LittleEndian.AppendUint64(dst, uint64(m.AtMS))
		dst = binary.LittleEndian.AppendUint64(dst, uint64(m.NowMS))
		dst = binary.LittleEndian.AppendUint64(dst, m.SupersedeTombstoneLSN)
		dst = binary.LittleEndian.AppendUint16(dst, m.Flags)
		var enqBits uint8
		if m.Sequential {
			enqBits |= mutFlagSequential
		}
		if m.Attempt != 0 {
			enqBits |= mutFlagEnqueueHasAttempt
		}
		if m.HasSingletonKey {
			enqBits |= mutFlagEnqueueHasSingletonKey
		}
		if m.TrackSingleton {
			enqBits |= mutFlagEnqueueTrackSingleton
		}
		if m.DropCanceled {
			enqBits |= mutFlagEnqueueCanceled
		}
		dst = append(dst, enqBits)
		dst = binary.LittleEndian.AppendUint16(dst, uint16(len(m.ItemID)))
		dst = append(dst, m.ItemID...)
		dst = binary.LittleEndian.AppendUint32(dst, uint32(len(m.ConstraintKeys)))
		dst = append(dst, m.ConstraintKeys...)
		dst = binary.LittleEndian.AppendUint32(dst, uint32(len(m.Payload)))
		dst = append(dst, m.Payload...)
		if m.Attempt != 0 {
			dst = binary.LittleEndian.AppendUint32(dst, m.Attempt)
		}
		if m.HasSingletonKey {
			dst = append(dst, m.SingletonKeyHash[:]...)
		}
	case OpClaim:
		m.Pointer.EncodeCanonical(&ptrBuf)
		dst = append(dst, ptrBuf[:]...)
		dst = append(dst, m.ItemIDHash[:]...)
		dst = binary.LittleEndian.AppendUint64(dst, m.LeaseToken)
		dst = binary.LittleEndian.AppendUint64(dst, uint64(m.LeaseExpiresAt))
		dst = append(dst, m.OwnerID[:]...)
		dst = binary.LittleEndian.AppendUint64(dst, uint64(m.NowMS))
		var bits uint8
		if m.Provisional {
			bits |= mutFlagProvisional
		}
		if m.Sequential {
			bits |= mutFlagSequential
		}
		if m.ExpectedMutLSN != 0 {
			bits |= mutFlagHasExpectedMutLSN
		}
		if m.LookaheadMS != 0 {
			bits |= mutFlagHasLookaheadMS
		}
		dst = append(dst, bits)
		cidLen := min(len(m.ClientID), queue.MaxClientIDBytes)
		dst = append(dst, uint8(cidLen))
		dst = append(dst, m.ClientID[:cidLen]...)
		dst = append(dst, m.GroupID[:]...)
		dst = binary.LittleEndian.AppendUint64(dst, uint64(m.AtMS))
		dst = binary.LittleEndian.AppendUint64(dst, m.EnqueueLSN)
		dst = binary.LittleEndian.AppendUint16(dst, m.Flags)
		dst = binary.LittleEndian.AppendUint32(dst, m.Attempt)
		dst = binary.LittleEndian.AppendUint32(dst, m.ScavengeCount)
		dst = binary.LittleEndian.AppendUint32(dst, m.ProvisionalExpiries)
		dst = binary.LittleEndian.AppendUint16(dst, uint16(len(m.ItemID)))
		dst = append(dst, m.ItemID...)
		dst = binary.LittleEndian.AppendUint32(dst, uint32(len(m.ConstraintKeys)))
		dst = append(dst, m.ConstraintKeys...)
		dst = binary.LittleEndian.AppendUint32(dst, uint32(len(m.Payload)))
		dst = append(dst, m.Payload...)
		if m.ExpectedMutLSN != 0 {
			dst = binary.LittleEndian.AppendUint64(dst, m.ExpectedMutLSN)
		}
		if m.LookaheadMS != 0 {
			dst = binary.LittleEndian.AppendUint64(dst, uint64(m.LookaheadMS))
		}
	case OpExtendLease:
		dst = append(dst, m.ItemIDHash[:]...)
		dst = binary.LittleEndian.AppendUint64(dst, m.LeaseToken)
		dst = binary.LittleEndian.AppendUint64(dst, uint64(m.LeaseExpiresAt))
		var bits uint8
		if m.Confirm {
			bits |= mutFlagConfirm
		}
		dst = append(dst, bits)
	case OpAckLease:
		dst = append(dst, m.ItemIDHash[:]...)
		dst = binary.LittleEndian.AppendUint64(dst, m.LeaseToken)
		dst = binary.LittleEndian.AppendUint64(dst, uint64(m.NowMS))
		var bits uint8
		if m.IsScavenge {
			bits |= mutFlagIsScavenge
		}
		if m.IdempotencyTTLMS > 0 {
			bits |= mutFlagHasIdempotencyTTL
		}
		dst = append(dst, bits)
		if m.IdempotencyTTLMS > 0 {
			dst = binary.LittleEndian.AppendUint64(dst, uint64(m.IdempotencyTTLMS))
		}
	case OpUnclaim:
		m.Pointer.EncodeCanonical(&ptrBuf)
		dst = append(dst, ptrBuf[:]...)
		dst = append(dst, m.ItemIDHash[:]...)
		dst = binary.LittleEndian.AppendUint64(dst, m.LeaseToken)
		dst = binary.LittleEndian.AppendUint64(dst, uint64(m.AtMS))
		dst = binary.LittleEndian.AppendUint64(dst, uint64(m.NowMS))
	case OpRequeue:
		dst = append(dst, m.ItemIDHash[:]...)
		dst = binary.LittleEndian.AppendUint64(dst, m.LeaseToken)
		dst = binary.LittleEndian.AppendUint64(dst, uint64(m.AtMS))
		dst = binary.LittleEndian.AppendUint64(dst, uint64(m.NowMS))
		var bits uint16
		if m.HasPointer {
			bits |= uint16(mutFlagHasPointer)
		}
		if m.HasFlags {
			bits |= uint16(mutFlagHasFlags)
		}
		if m.ReplacePayload {
			bits |= uint16(mutFlagReplacePayload)
		}
		if m.ProvisionalExpiry {
			bits |= uint16(mutFlagProvisionalExpiry)
		}
		if m.ConfirmedScavenge {
			bits |= uint16(mutFlagConfirmedScavenge)
		}
		if m.IsScavenge {
			bits |= uint16(mutFlagIsScavenge)
		}
		if m.ExpectedExpiresAtMS != 0 {
			bits |= uint16(mutFlagHasExpectedExpiry)
		}
		if m.HasExpectedLeaseVersion {
			bits |= uint16(mutFlagHasExpectedLeaseVersion)
		}
		if m.HasAttempt {
			bits |= mutFlagRequeueHasAttempt
		}
		if m.HasPointer || m.SupersedeTombstoneLSN != 0 {
			bits |= mutFlagRequeueHasSupersedeLSN
		}
		if m.DropCanceled {
			bits |= mutFlagRequeueDropCanceled
		}
		dst = binary.LittleEndian.AppendUint16(dst, bits)
		if m.HasPointer {
			m.Pointer.EncodeCanonical(&ptrBuf)
			dst = append(dst, ptrBuf[:]...)
		}
		if m.HasFlags {
			dst = binary.LittleEndian.AppendUint16(dst, m.Flags)
		}
		if m.ReplacePayload {
			dst = binary.LittleEndian.AppendUint32(dst, uint32(len(m.Payload)))
			dst = append(dst, m.Payload...)
		}
		if m.ExpectedExpiresAtMS != 0 {
			dst = binary.LittleEndian.AppendUint64(dst, uint64(m.ExpectedExpiresAtMS))
		}
		if m.HasExpectedLeaseVersion {
			dst = binary.LittleEndian.AppendUint32(dst, m.ExpectedLeaseVersion)
		}
		if m.HasAttempt {
			dst = binary.LittleEndian.AppendUint32(dst, m.Attempt)
		}
		if m.HasPointer || m.SupersedeTombstoneLSN != 0 {
			dst = binary.LittleEndian.AppendUint64(dst, m.SupersedeTombstoneLSN)
		}
	case OpCancelGroup:
		dst = append(dst, m.GroupID[:]...)
	case OpCancelItem:
		m.Pointer.EncodeCanonical(&ptrBuf)
		dst = append(dst, ptrBuf[:]...)
		dst = append(dst, m.ItemIDHash[:]...)
		dst = append(dst, m.GroupID[:]...)
	case OpCancelPointer:
		m.Pointer.EncodeCanonical(&ptrBuf)
		dst = append(dst, ptrBuf[:]...)
	case OpBulkCancel:
		dst = append(dst, m.GroupScope[:]...)
		dst = binary.LittleEndian.AppendUint64(dst, uint64(m.StartMS))
		dst = binary.LittleEndian.AppendUint64(dst, uint64(m.EndMS))
	case OpParkBucket:
		m.Pointer.EncodeCanonical(&ptrBuf)
		dst = append(dst, ptrBuf[:]...)
		dst = binary.LittleEndian.AppendUint64(dst, uint64(m.WakeAtMS))
		dst = binary.LittleEndian.AppendUint64(dst, uint64(m.NowMS))
	case OpUnparkBucket:
		dst = append(dst, m.GroupScope[:]...)
		dst = binary.LittleEndian.AppendUint64(dst, uint64(m.NowMS))
		var bits uint8
		if m.HasPointer {
			bits |= mutFlagHasPointer
		}
		if m.ConditionalOnExpiry {
			bits |= mutFlagConditionalOnExpiry
		}
		dst = append(dst, bits)
		if m.HasPointer {
			m.Pointer.EncodeCanonical(&ptrBuf)
			dst = append(dst, ptrBuf[:]...)
		}
	case OpSetScopePriority:
		dst = append(dst, m.ScopeLevel)
		dst = binary.LittleEndian.AppendUint16(dst, m.Priority)
		dst = binary.LittleEndian.AppendUint64(dst, m.PriorityVersion)
		var bits uint8
		if m.Explicit {
			bits |= mutFlagExplicit
		}
		dst = append(dst, bits)
		if m.ScopeLevel == queue.ScopeLevelPointer {
			m.Pointer.EncodeCanonical(&ptrBuf)
			dst = append(dst, ptrBuf[:]...)
		} else {
			dst = append(dst, m.ScopeID[:]...)
		}
	case OpPauseScope, OpUnpauseScope:
		dst = append(dst, m.ScopeLevel)
		dst = append(dst, m.ScopeID[:]...)
		dst = binary.LittleEndian.AppendUint64(dst, m.PauseVersion)
	case OpMutateItemByID:
		dst = append(dst, m.ItemIDHash[:]...)
		dst = binary.LittleEndian.AppendUint64(dst, uint64(m.NowMS))
		var bits uint8
		if m.MutateDelete {
			bits |= mutFlagMutateDelete
		}
		if m.MutateHasAtMS {
			bits |= mutFlagMutateHasAtMS
		}
		if m.MutateResetAttempt {
			bits |= mutFlagMutateResetAttempt
		}
		if m.IdempotencyTTLMS > 0 {
			bits |= mutFlagMutateHasIdempotencyTTL
		}
		if m.MutateHasSnapshot {
			bits |= mutFlagMutateHasSnapshot
		}
		if m.ExpectedMutLSN != 0 {
			bits |= mutFlagMutateHasExpectedMutLSN
		}
		if m.MutateUnleasedOnly {
			bits |= mutFlagMutateUnleasedOnly
		}
		dst = append(dst, bits)
		if m.MutateHasAtMS {
			dst = binary.LittleEndian.AppendUint64(dst, uint64(m.AtMS))
		}
		if m.IdempotencyTTLMS > 0 {
			dst = binary.LittleEndian.AppendUint64(dst, uint64(m.IdempotencyTTLMS))
		}
		if m.ExpectedMutLSN != 0 {
			dst = binary.LittleEndian.AppendUint64(dst, m.ExpectedMutLSN)
		}
		if m.MutateHasSnapshot {
			m.Pointer.EncodeCanonical(&ptrBuf)
			dst = append(dst, ptrBuf[:]...)
			dst = append(dst, m.GroupID[:]...)
			dst = binary.LittleEndian.AppendUint64(dst, m.EnqueueLSN)
			dst = binary.LittleEndian.AppendUint16(dst, m.Flags)
			dst = binary.LittleEndian.AppendUint32(dst, m.Attempt)
			dst = binary.LittleEndian.AppendUint32(dst, m.ScavengeCount)
			dst = binary.LittleEndian.AppendUint32(dst, m.ProvisionalExpiries)
			dst = binary.LittleEndian.AppendUint16(dst, uint16(len(m.ItemID)))
			dst = append(dst, m.ItemID...)
			dst = binary.LittleEndian.AppendUint32(dst, uint32(len(m.ConstraintKeys)))
			dst = append(dst, m.ConstraintKeys...)
			dst = binary.LittleEndian.AppendUint32(dst, uint32(len(m.Payload)))
			dst = append(dst, m.Payload...)
		}
	case OpReleaseSingleton:
		dst = append(dst, m.GroupScope[:]...)
		dst = append(dst, m.SingletonKeyHash[:]...)
		var bits uint8
		var zero [16]byte
		if m.GroupID != zero {
			bits |= mutFlagReleaseHasExpected
		}
		dst = append(dst, bits)
		if m.GroupID != zero {
			dst = append(dst, m.GroupID[:]...)
		}
	case OpReconcileRun:
		dst = append(dst, m.ReconcileKind)
		dst = append(dst, m.GroupID[:]...)
		m.Pointer.EncodeCanonical(&ptrBuf)
		dst = append(dst, ptrBuf[:]...)
		dst = binary.LittleEndian.AppendUint64(dst, uint64(m.NowMS))
		dst = binary.LittleEndian.AppendUint16(dst, uint16(len(m.Payload)/16))
		dst = append(dst, m.Payload...)
	case OpTrackerDigest:
		dst = binary.LittleEndian.AppendUint64(dst, m.EnqueueLSN)
		dst = append(dst, m.GroupID[:]...)
	}
	return dst
}

// patchEnqueueDecision updates only the fixed fields so the queue order
// lock need not cover the copy of the payload.
func patchEnqueueDecision(payload []byte, opOff int, through uint64, canceled bool) {
	pos := opOff + opEnqueueSupersedeLSNOffset
	binary.LittleEndian.PutUint64(payload[pos:pos+8], through)
	if canceled {
		payload[pos+8+2] |= mutFlagEnqueueCanceled
	}
}

// patchMoveDecision requires one OpRequeue with a pointer.  the last eight
// bytes store the LSN even when the destination has no tombstone.
func patchMoveDecision(payload []byte, through uint64, canceled bool) {
	const flags = 1 + 16 + 8 + 8 + 8
	binary.LittleEndian.PutUint64(payload[len(payload)-8:], through)
	if canceled {
		bits := binary.LittleEndian.Uint16(payload[flags:])
		binary.LittleEndian.PutUint16(payload[flags:], bits|mutFlagRequeueDropCanceled)
	}
}

// DecodeMutations decodes one WAL payload into dst with zero heap allocations
// when dst has room. Returned byte slices reference payload directly.
func DecodeMutations(dst []Mutation, payload []byte) ([]Mutation, error) {
	start := len(dst)
	if len(payload) == 0 {
		return dst, ErrBadPayload
	}
	for len(payload) > 0 {
		dst = append(dst, Mutation{})
		n, ok := decodeMutation(&dst[len(dst)-1], payload)
		if !ok {
			clear(dst[start:])
			return dst[:start], ErrBadPayload
		}
		payload = payload[n:]
	}
	return dst, nil
}

func decodeMutation(m *Mutation, p []byte) (int, bool) {
	if len(p) < 1 {
		return 0, false
	}
	m.Op = Op(p[0])
	off := 1
	switch m.Op {
	case OpEnqueue:
		const fixed = queue.PointerKeyWireLen + 16 + 16 + 8 + 8 + 8 + 2 + 1 + 2
		if len(p)-off < fixed {
			return 0, false
		}
		m.Pointer = queue.DecodePointerKey(p[off : off+queue.PointerKeyWireLen])
		off += queue.PointerKeyWireLen
		copy(m.GroupID[:], p[off:off+16])
		off += 16
		copy(m.ItemIDHash[:], p[off:off+16])
		off += 16
		m.AtMS = int64(binary.LittleEndian.Uint64(p[off:]))
		off += 8
		m.NowMS = int64(binary.LittleEndian.Uint64(p[off:]))
		off += 8
		m.SupersedeTombstoneLSN = binary.LittleEndian.Uint64(p[off:])
		off += 8
		m.Flags = binary.LittleEndian.Uint16(p[off:])
		off += 2
		enqBits := p[off]
		off++
		if enqBits&^(mutFlagSequential|mutFlagEnqueueHasAttempt|mutFlagEnqueueHasSingletonKey|mutFlagEnqueueTrackSingleton|mutFlagEnqueueCanceled) != 0 {
			return 0, false
		}
		m.Sequential = enqBits&mutFlagSequential != 0
		hasAttempt := enqBits&mutFlagEnqueueHasAttempt != 0
		m.HasSingletonKey = enqBits&mutFlagEnqueueHasSingletonKey != 0
		m.TrackSingleton = enqBits&mutFlagEnqueueTrackSingleton != 0
		m.DropCanceled = enqBits&mutFlagEnqueueCanceled != 0

		idLen := int(binary.LittleEndian.Uint16(p[off:]))
		off += 2
		if idLen == 0 || idLen > queue.MaxItemIDBytes || len(p)-off < idLen+4 {
			return 0, false
		}
		m.ItemID = p[off : off+idLen : off+idLen]
		off += idLen
		if queue.HashItemID(m.ItemID) != m.ItemIDHash {
			return 0, false
		}

		ckLen := int(binary.LittleEndian.Uint32(p[off:]))
		off += 4
		if ckLen > queue.MaxConstraintKeysBytes || len(p)-off < ckLen+4 {
			return 0, false
		}
		if ckLen > 0 {
			m.ConstraintKeys = p[off : off+ckLen : off+ckLen]
		}
		off += ckLen

		plLen := int(binary.LittleEndian.Uint32(p[off:]))
		off += 4
		if plLen > queue.MaxItemPayloadBytes || len(p)-off < plLen {
			return 0, false
		}
		if plLen > 0 {
			m.Payload = p[off : off+plLen : off+plLen]
		}
		off += plLen
		if hasAttempt {
			if len(p)-off < 4 {
				return 0, false
			}
			m.Attempt = binary.LittleEndian.Uint32(p[off:])
			off += 4
		}
		if m.HasSingletonKey {
			if len(p)-off < 16 {
				return 0, false
			}
			copy(m.SingletonKeyHash[:], p[off:off+16])
			off += 16
		}
		return off, true

	case OpClaim:
		const fixed = queue.PointerKeyWireLen + 16 + 8 + 8 + 16 + 8 + 1 + 1
		if len(p)-off < fixed {
			return 0, false
		}
		m.Pointer = queue.DecodePointerKey(p[off : off+queue.PointerKeyWireLen])
		off += queue.PointerKeyWireLen
		copy(m.ItemIDHash[:], p[off:off+16])
		off += 16
		m.LeaseToken = binary.LittleEndian.Uint64(p[off:])
		if m.LeaseToken == 0 {
			return 0, false
		}
		off += 8
		m.LeaseExpiresAt = int64(binary.LittleEndian.Uint64(p[off:]))
		off += 8
		copy(m.OwnerID[:], p[off:off+16])
		off += 16
		m.NowMS = int64(binary.LittleEndian.Uint64(p[off:]))
		off += 8
		bits := p[off]
		off++
		if bits&^(mutFlagProvisional|mutFlagSequential|mutFlagHasExpectedMutLSN|mutFlagHasLookaheadMS) != 0 {
			return 0, false
		}
		m.Provisional = bits&mutFlagProvisional != 0
		m.Sequential = bits&mutFlagSequential != 0
		hasExpectedMutLSN := bits&mutFlagHasExpectedMutLSN != 0
		hasLookaheadMS := bits&mutFlagHasLookaheadMS != 0
		cidLen := int(p[off])
		off++
		if cidLen > queue.MaxClientIDBytes || len(p)-off < cidLen {
			return 0, false
		}
		if cidLen > 0 {
			m.ClientID = p[off : off+cidLen : off+cidLen]
			off += cidLen
		}
		const tailFixed = 16 + 8 + 8 + 2 + 4 + 4 + 4 + 2
		if len(p)-off < tailFixed {
			return 0, false
		}
		copy(m.GroupID[:], p[off:off+16])
		off += 16
		m.AtMS = int64(binary.LittleEndian.Uint64(p[off:]))
		off += 8
		m.EnqueueLSN = binary.LittleEndian.Uint64(p[off:])
		off += 8
		m.Flags = binary.LittleEndian.Uint16(p[off:])
		off += 2
		m.Attempt = binary.LittleEndian.Uint32(p[off:])
		off += 4
		m.ScavengeCount = binary.LittleEndian.Uint32(p[off:])
		off += 4
		m.ProvisionalExpiries = binary.LittleEndian.Uint32(p[off:])
		off += 4
		idLen := int(binary.LittleEndian.Uint16(p[off:]))
		off += 2
		if idLen > queue.MaxItemIDBytes || len(p)-off < idLen+4 {
			return 0, false
		}
		if idLen > 0 {
			m.ItemID = p[off : off+idLen : off+idLen]
			off += idLen
		}
		ckLen := int(binary.LittleEndian.Uint32(p[off:]))
		off += 4
		if ckLen > queue.MaxConstraintKeysBytes || len(p)-off < ckLen+4 {
			return 0, false
		}
		if ckLen > 0 {
			m.ConstraintKeys = p[off : off+ckLen : off+ckLen]
			off += ckLen
		}
		plLen := int(binary.LittleEndian.Uint32(p[off:]))
		off += 4
		if plLen > queue.MaxItemPayloadBytes || len(p)-off < plLen {
			return 0, false
		}
		if plLen > 0 {
			m.Payload = p[off : off+plLen : off+plLen]
			off += plLen
		}
		if hasExpectedMutLSN {
			if len(p)-off < 8 {
				return 0, false
			}
			m.ExpectedMutLSN = binary.LittleEndian.Uint64(p[off:])
			off += 8
		}
		if hasLookaheadMS {
			if len(p)-off < 8 {
				return 0, false
			}
			m.LookaheadMS = int64(binary.LittleEndian.Uint64(p[off:]))
			off += 8
		}
		return off, true

	case OpExtendLease:
		const fixed = 16 + 8 + 8 + 1
		if len(p)-off < fixed {
			return 0, false
		}
		copy(m.ItemIDHash[:], p[off:off+16])
		off += 16
		m.LeaseToken = binary.LittleEndian.Uint64(p[off:])
		if m.LeaseToken == 0 {
			return 0, false
		}
		off += 8
		m.LeaseExpiresAt = int64(binary.LittleEndian.Uint64(p[off:]))
		off += 8
		bits := p[off]
		off++
		if bits&^mutFlagConfirm != 0 {
			return 0, false
		}
		m.Confirm = bits&mutFlagConfirm != 0
		return off, true

	case OpAckLease:
		const fixed = 16 + 8 + 8 + 1
		if len(p)-off < fixed {
			return 0, false
		}
		copy(m.ItemIDHash[:], p[off:off+16])
		off += 16
		m.LeaseToken = binary.LittleEndian.Uint64(p[off:])
		if m.LeaseToken == 0 {
			return 0, false
		}
		off += 8
		m.NowMS = int64(binary.LittleEndian.Uint64(p[off:]))
		off += 8
		bits := p[off]
		off++
		if bits&^(mutFlagIsScavenge|mutFlagHasIdempotencyTTL) != 0 {
			return 0, false
		}
		m.IsScavenge = bits&mutFlagIsScavenge != 0
		if bits&mutFlagHasIdempotencyTTL != 0 {
			if len(p)-off < 8 {
				return 0, false
			}
			m.IdempotencyTTLMS = int64(binary.LittleEndian.Uint64(p[off:]))
			off += 8
			if m.IdempotencyTTLMS <= 0 {
				return 0, false
			}
		}
		return off, true

	case OpUnclaim:
		const fixed = queue.PointerKeyWireLen + 16 + 8 + 8 + 8
		if len(p)-off < fixed {
			return 0, false
		}
		m.Pointer = queue.DecodePointerKey(p[off : off+queue.PointerKeyWireLen])
		off += queue.PointerKeyWireLen
		copy(m.ItemIDHash[:], p[off:off+16])
		off += 16
		m.LeaseToken = binary.LittleEndian.Uint64(p[off:])
		if m.LeaseToken == 0 {
			return 0, false
		}
		off += 8
		m.AtMS = int64(binary.LittleEndian.Uint64(p[off:]))
		off += 8
		m.NowMS = int64(binary.LittleEndian.Uint64(p[off:]))
		off += 8
		return off, true

	case OpRequeue:
		const fixed = 16 + 8 + 8 + 8 + 2
		if len(p)-off < fixed {
			return 0, false
		}
		copy(m.ItemIDHash[:], p[off:off+16])
		off += 16
		m.LeaseToken = binary.LittleEndian.Uint64(p[off:])
		if m.LeaseToken == 0 {
			return 0, false
		}
		off += 8
		m.AtMS = int64(binary.LittleEndian.Uint64(p[off:]))
		off += 8
		m.NowMS = int64(binary.LittleEndian.Uint64(p[off:]))
		off += 8
		bits := binary.LittleEndian.Uint16(p[off:])
		off += 2
		const allowedRequeueBits = uint16(mutFlagHasPointer|mutFlagHasFlags|mutFlagReplacePayload|mutFlagProvisionalExpiry|mutFlagConfirmedScavenge|mutFlagIsScavenge|mutFlagHasExpectedExpiry|mutFlagHasExpectedLeaseVersion) |
			mutFlagRequeueHasAttempt | mutFlagRequeueHasSupersedeLSN | mutFlagRequeueDropCanceled
		if bits&^allowedRequeueBits != 0 {
			return 0, false
		}
		m.HasPointer = bits&uint16(mutFlagHasPointer) != 0
		m.HasFlags = bits&uint16(mutFlagHasFlags) != 0
		m.ReplacePayload = bits&uint16(mutFlagReplacePayload) != 0
		m.ProvisionalExpiry = bits&uint16(mutFlagProvisionalExpiry) != 0
		m.ConfirmedScavenge = bits&uint16(mutFlagConfirmedScavenge) != 0
		m.IsScavenge = bits&uint16(mutFlagIsScavenge) != 0
		hasExpectedExpiry := bits&uint16(mutFlagHasExpectedExpiry) != 0
		m.HasExpectedLeaseVersion = bits&uint16(mutFlagHasExpectedLeaseVersion) != 0
		m.HasAttempt = bits&mutFlagRequeueHasAttempt != 0
		hasSupersedeLSN := bits&mutFlagRequeueHasSupersedeLSN != 0
		m.DropCanceled = bits&mutFlagRequeueDropCanceled != 0
		if m.HasPointer {
			if len(p)-off < queue.PointerKeyWireLen {
				return 0, false
			}
			m.Pointer = queue.DecodePointerKey(p[off : off+queue.PointerKeyWireLen])
			off += queue.PointerKeyWireLen
		}
		if m.HasFlags {
			if len(p)-off < 2 {
				return 0, false
			}
			m.Flags = binary.LittleEndian.Uint16(p[off:])
			off += 2
		}
		if m.ReplacePayload {
			if len(p)-off < 4 {
				return 0, false
			}
			plLen := int(binary.LittleEndian.Uint32(p[off:]))
			off += 4
			if plLen > queue.MaxItemPayloadBytes || len(p)-off < plLen {
				return 0, false
			}
			if plLen > 0 {
				m.Payload = p[off : off+plLen : off+plLen]
			}
			off += plLen
		}
		if hasExpectedExpiry {
			if len(p)-off < 8 {
				return 0, false
			}
			m.ExpectedExpiresAtMS = int64(binary.LittleEndian.Uint64(p[off:]))
			off += 8
		}
		if m.HasExpectedLeaseVersion {
			if len(p)-off < 4 {
				return 0, false
			}
			m.ExpectedLeaseVersion = binary.LittleEndian.Uint32(p[off:])
			off += 4
		}
		if m.HasAttempt {
			if len(p)-off < 4 {
				return 0, false
			}
			m.Attempt = binary.LittleEndian.Uint32(p[off:])
			off += 4
		}
		if hasSupersedeLSN {
			if len(p)-off < 8 {
				return 0, false
			}
			m.SupersedeTombstoneLSN = binary.LittleEndian.Uint64(p[off:])
			off += 8
		}
		return off, true

	case OpCancelGroup:
		if len(p)-off < 16 {
			return 0, false
		}
		copy(m.GroupID[:], p[off:off+16])
		off += 16
		return off, true

	case OpCancelItem:
		const fixed = queue.PointerKeyWireLen + 16 + 16
		if len(p)-off < fixed {
			return 0, false
		}
		m.Pointer = queue.DecodePointerKey(p[off : off+queue.PointerKeyWireLen])
		off += queue.PointerKeyWireLen
		copy(m.ItemIDHash[:], p[off:off+16])
		off += 16
		copy(m.GroupID[:], p[off:off+16])
		off += 16
		return off, true

	case OpCancelPointer:
		if len(p)-off < queue.PointerKeyWireLen {
			return 0, false
		}
		m.Pointer = queue.DecodePointerKey(p[off : off+queue.PointerKeyWireLen])
		off += queue.PointerKeyWireLen
		return off, true

	case OpBulkCancel:
		const fixed = 16 + 8 + 8
		if len(p)-off < fixed {
			return 0, false
		}
		copy(m.GroupScope[:], p[off:off+16])
		off += 16
		m.StartMS = int64(binary.LittleEndian.Uint64(p[off:]))
		off += 8
		m.EndMS = int64(binary.LittleEndian.Uint64(p[off:]))
		off += 8
		if m.EndMS < m.StartMS {
			return 0, false
		}
		return off, true

	case OpParkBucket:
		const fixed = queue.PointerKeyWireLen + 8 + 8
		if len(p)-off < fixed {
			return 0, false
		}
		m.Pointer = queue.DecodePointerKey(p[off : off+queue.PointerKeyWireLen])
		off += queue.PointerKeyWireLen
		m.WakeAtMS = int64(binary.LittleEndian.Uint64(p[off:]))
		off += 8
		m.NowMS = int64(binary.LittleEndian.Uint64(p[off:]))
		off += 8
		return off, true

	case OpUnparkBucket:
		const fixed = 16 + 8 + 1
		if len(p)-off < fixed {
			return 0, false
		}
		copy(m.GroupScope[:], p[off:off+16])
		off += 16
		m.NowMS = int64(binary.LittleEndian.Uint64(p[off:]))
		off += 8
		bits := p[off]
		off++
		if bits&^(mutFlagHasPointer|mutFlagConditionalOnExpiry) != 0 {
			return 0, false
		}
		m.HasPointer = bits&mutFlagHasPointer != 0
		m.ConditionalOnExpiry = bits&mutFlagConditionalOnExpiry != 0
		if m.HasPointer {
			if len(p)-off < queue.PointerKeyWireLen {
				return 0, false
			}
			m.Pointer = queue.DecodePointerKey(p[off : off+queue.PointerKeyWireLen])
			off += queue.PointerKeyWireLen
		}
		return off, true

	case OpSetScopePriority:
		const fixed = 1 + 2 + 8 + 1
		if len(p)-off < fixed {
			return 0, false
		}
		m.ScopeLevel = p[off]
		off++
		if !isValidPriorityLevel(m.ScopeLevel) {
			return 0, false
		}
		m.Priority = binary.LittleEndian.Uint16(p[off:])
		off += 2
		m.PriorityVersion = binary.LittleEndian.Uint64(p[off:])
		off += 8
		bits := p[off]
		off++
		if bits&^mutFlagExplicit != 0 {
			return 0, false
		}
		m.Explicit = bits&mutFlagExplicit != 0
		if m.ScopeLevel == queue.ScopeLevelPointer {
			if len(p)-off < queue.PointerKeyWireLen {
				return 0, false
			}
			m.Pointer = queue.DecodePointerKey(p[off : off+queue.PointerKeyWireLen])
			off += queue.PointerKeyWireLen
		} else {
			if len(p)-off < 16 {
				return 0, false
			}
			copy(m.ScopeID[:], p[off:off+16])
			off += 16
		}
		return off, true

	case OpPauseScope, OpUnpauseScope:
		if len(p)-off < 1+16+8 {
			return 0, false
		}
		m.ScopeLevel = p[off]
		off++
		if !isValidScopeLevel(m.ScopeLevel) {
			return 0, false
		}
		copy(m.ScopeID[:], p[off:off+16])
		off += 16
		m.PauseVersion = binary.LittleEndian.Uint64(p[off:])
		off += 8
		return off, true

	case OpMutateItemByID:
		const fixed = 16 + 8 + 1
		if len(p)-off < fixed {
			return 0, false
		}
		copy(m.ItemIDHash[:], p[off:off+16])
		off += 16
		m.NowMS = int64(binary.LittleEndian.Uint64(p[off:]))
		off += 8
		bits := p[off]
		off++
		if bits&^(mutFlagMutateDelete|mutFlagMutateHasAtMS|mutFlagMutateResetAttempt|mutFlagMutateHasIdempotencyTTL|mutFlagMutateHasSnapshot|mutFlagMutateHasExpectedMutLSN|mutFlagMutateUnleasedOnly) != 0 {
			return 0, false
		}
		m.MutateDelete = bits&mutFlagMutateDelete != 0
		m.MutateHasAtMS = bits&mutFlagMutateHasAtMS != 0
		m.MutateResetAttempt = bits&mutFlagMutateResetAttempt != 0
		hasIdemTTL := bits&mutFlagMutateHasIdempotencyTTL != 0
		m.MutateHasSnapshot = bits&mutFlagMutateHasSnapshot != 0
		hasExpectedMutLSN := bits&mutFlagMutateHasExpectedMutLSN != 0
		m.MutateUnleasedOnly = bits&mutFlagMutateUnleasedOnly != 0
		if m.MutateHasAtMS {
			if len(p)-off < 8 {
				return 0, false
			}
			m.AtMS = int64(binary.LittleEndian.Uint64(p[off:]))
			off += 8
		}
		if hasIdemTTL {
			if len(p)-off < 8 {
				return 0, false
			}
			m.IdempotencyTTLMS = int64(binary.LittleEndian.Uint64(p[off:]))
			off += 8
			if m.IdempotencyTTLMS <= 0 {
				return 0, false
			}
		}
		if hasExpectedMutLSN {
			if len(p)-off < 8 {
				return 0, false
			}
			m.ExpectedMutLSN = binary.LittleEndian.Uint64(p[off:])
			off += 8
		}
		if m.MutateHasSnapshot {
			const snapFixed = queue.PointerKeyWireLen + 16 + 8 + 2 + 4 + 4 + 4 + 2
			if len(p)-off < snapFixed {
				return 0, false
			}
			m.Pointer = queue.DecodePointerKey(p[off : off+queue.PointerKeyWireLen])
			off += queue.PointerKeyWireLen
			copy(m.GroupID[:], p[off:off+16])
			off += 16
			m.EnqueueLSN = binary.LittleEndian.Uint64(p[off:])
			off += 8
			m.Flags = binary.LittleEndian.Uint16(p[off:])
			off += 2
			m.Attempt = binary.LittleEndian.Uint32(p[off:])
			off += 4
			m.ScavengeCount = binary.LittleEndian.Uint32(p[off:])
			off += 4
			m.ProvisionalExpiries = binary.LittleEndian.Uint32(p[off:])
			off += 4
			idLen := int(binary.LittleEndian.Uint16(p[off:]))
			off += 2
			if idLen > queue.MaxItemIDBytes || len(p)-off < idLen+4 {
				return 0, false
			}
			if idLen > 0 {
				m.ItemID = p[off : off+idLen : off+idLen]
				off += idLen
			}
			ckLen := int(binary.LittleEndian.Uint32(p[off:]))
			off += 4
			if ckLen > queue.MaxConstraintKeysBytes || len(p)-off < ckLen+4 {
				return 0, false
			}
			if ckLen > 0 {
				m.ConstraintKeys = p[off : off+ckLen : off+ckLen]
				off += ckLen
			}
			plLen := int(binary.LittleEndian.Uint32(p[off:]))
			off += 4
			if plLen > queue.MaxItemPayloadBytes || len(p)-off < plLen {
				return 0, false
			}
			if plLen > 0 {
				m.Payload = p[off : off+plLen : off+plLen]
				off += plLen
			}
		}
		return off, true

	case OpReleaseSingleton:
		const fixed = 16 + 16 + 1
		if len(p)-off < fixed {
			return 0, false
		}
		copy(m.GroupScope[:], p[off:off+16])
		off += 16
		copy(m.SingletonKeyHash[:], p[off:off+16])
		off += 16
		bits := p[off]
		off++
		if bits&^mutFlagReleaseHasExpected != 0 {
			return 0, false
		}
		if bits&mutFlagReleaseHasExpected != 0 {
			if len(p)-off < 16 {
				return 0, false
			}
			copy(m.GroupID[:], p[off:off+16])
			off += 16
		}
		return off, true

	case OpReconcileRun:
		const fixed = 1 + 16 + queue.PointerKeyWireLen + 8 + 2
		if len(p)-off < fixed {
			return 0, false
		}
		m.ReconcileKind = p[off]
		off++
		if m.ReconcileKind == 0 || m.ReconcileKind >= reconcileKindCount {
			return 0, false
		}
		copy(m.GroupID[:], p[off:off+16])
		off += 16
		m.Pointer = queue.DecodePointerKey(p[off : off+queue.PointerKeyWireLen])
		off += queue.PointerKeyWireLen
		m.NowMS = int64(binary.LittleEndian.Uint64(p[off:]))
		off += 8
		n := int(binary.LittleEndian.Uint16(p[off:]))
		off += 2
		if n > maxReconcileKeys || len(p)-off < n*16 {
			return 0, false
		}
		if m.ReconcileKind == ReconcileKindAddMissing && n%2 != 0 {
			return 0, false
		}
		if n > 0 {
			m.Payload = p[off : off+n*16 : off+n*16]
			off += n * 16
		}
		return off, true

	case OpTrackerDigest:
		if len(p)-off < 8+16 {
			return 0, false
		}
		m.EnqueueLSN = binary.LittleEndian.Uint64(p[off:])
		off += 8
		copy(m.GroupID[:], p[off:off+16])
		off += 16
		return off, true

	default:
		return 0, false
	}
}
