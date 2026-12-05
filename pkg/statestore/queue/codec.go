package queue

import (
	"encoding/binary"
	"errors"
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

	// OpEnqueue-specific flag reusing bit 0 (unused by OpEnqueue).
	mutFlagEnqueueHasAttempt uint8 = 1 << 0

	// OpClaim-specific flags reusing bits unused by OpClaim.
	mutFlagHasExpectedMutLSN uint8 = 1 << 1
	mutFlagHasLookaheadMS    uint8 = 1 << 2

	// OpRequeue / OpRequeueV2-specific flags.
	// OpRequeue (Op = 6) uses 1-byte uint8 bits (bits 0..7 only);
	// OpRequeueV2 (Op = 17) uses 2-byte uint16 bits including mutFlagRequeueHasAttempt.
	mutFlagIsScavenge              uint8  = 1 << 0
	mutFlagHasExpectedExpiry       uint8  = 1 << 1
	mutFlagHasExpectedLeaseVersion uint8  = 1 << 5
	mutFlagRequeueHasAttempt       uint16 = 1 << 8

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
		// op(1) + ptr(84) + groupID(16) + itemHash(8) + atMS(8) + nowMS(8) + flags(2) + bits(1)
		// + idLen(2) + id + ckLen(4) + ck + plLen(4) + pl + [attempt(4) if Attempt != 0]
		n := 1 + pointerKeyWireLen + 16 + 8 + 8 + 8 + 2 + 1 + 2 + len(m.ItemID) + 4 + len(m.ConstraintKeys) + 4 + len(m.Payload)
		if m.Attempt != 0 {
			n += 4
		}
		return n
	case OpClaim:
		// op(1) + ptr(84) + itemHash(8) + leaseToken(8) + leaseExp(8) + owner(16) + nowMS(8) + bits(1) + clientIDLen(1) + clientID
		// + groupID(16) + atMS(8) + enqLSN(8) + flags(2) + attempt(4) + scavCount(4) + provExp(4)
		// + idLen(2) + id + ckLen(4) + ck + plLen(4) + pl
		// + [expectedMutLSN(8) if ExpectedMutLSN != 0] + [lookaheadMS(8) if LookaheadMS != 0]
		cidLen := min(len(m.ClientID), MaxClientIDBytes)
		n := 1 + pointerKeyWireLen + 8 + 8 + 8 + 16 + 8 + 1 + 1 + cidLen +
			16 + 8 + 8 + 2 + 4 + 4 + 4 + 2 + len(m.ItemID) + 4 + len(m.ConstraintKeys) + 4 + len(m.Payload)
		if m.ExpectedMutLSN != 0 {
			n += 8
		}
		if m.LookaheadMS != 0 {
			n += 8
		}
		return n
	case OpExtendLease:
		// op(1) + itemHash(8) + leaseToken(8) + leaseExp(8) + bits(1)
		return 1 + 8 + 8 + 8 + 1
	case OpAckLease:
		// op(1) + itemHash(8) + leaseToken(8) + nowMS(8) + bits(1) + [idempotencyTTLMS(8) if > 0]
		n := 1 + 8 + 8 + 8 + 1
		if m.IdempotencyTTLMS > 0 {
			n += 8
		}
		return n
	case OpUnclaim:
		// op(1) + ptr(84) + itemHash(8) + leaseToken(8) + atMS(8) + nowMS(8)
		return 1 + pointerKeyWireLen + 8 + 8 + 8 + 8
	case OpRequeue, OpRequeueV2:
		// OpRequeue:   op(1) + itemHash(8) + leaseToken(8) + atMS(8) + nowMS(8) + bits(1)
		// OpRequeueV2: op(1) + itemHash(8) + leaseToken(8) + atMS(8) + nowMS(8) + bits(2)
		// + [ptr(84) if HasPointer] + [flags(2) if HasFlags] + [plLen(4)+pl if ReplacePayload]
		// + [expectedExpiresAtMS(8) if ExpectedExpiresAtMS != 0]
		// + [expectedLeaseVersion(4) if HasExpectedLeaseVersion]
		// + [attempt(4) if OpRequeueV2 && HasAttempt]
		useV2 := m.Op == OpRequeueV2 || m.HasAttempt
		n := 1 + 8 + 8 + 8 + 8 + 1
		if useV2 {
			n++
		}
		if m.HasPointer {
			n += pointerKeyWireLen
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
		if useV2 && m.HasAttempt {
			n += 4
		}
		return n
	case OpCancelGroup:
		// op(1) + groupID(16)
		return 1 + 16
	case OpCancelItem:
		// op(1) + ptr(84) + itemHash(8) + groupID(16)
		return 1 + pointerKeyWireLen + 8 + 16
	case OpCancelPointer:
		// op(1) + ptr(84)
		return 1 + pointerKeyWireLen
	case OpBulkCancel:
		// op(1) + groupScope(16) + startMS(8) + endMS(8)
		return 1 + 16 + 8 + 8
	case OpParkBucket:
		// op(1) + ptr(84) + wakeAtMS(8) + nowMS(8)
		return 1 + pointerKeyWireLen + 8 + 8
	case OpUnparkBucket:
		// op(1) + groupScope(16) + nowMS(8) + bits(1) + [ptr(84) if HasPointer]
		n := 1 + 16 + 8 + 1
		if m.HasPointer {
			n += pointerKeyWireLen
		}
		return n
	case OpSetScopePriority:
		// op(1) + level(1) + priority(2) + version(8) + bits(1) + (ptr(84) | scopeID(16))
		n := 1 + 1 + 2 + 8 + 1
		if m.ScopeLevel == ScopeLevelPointer {
			n += pointerKeyWireLen
		} else {
			n += 16
		}
		return n
	case OpPauseScope, OpUnpauseScope:
		// op(1) + level(1) + scopeID(16)
		return 1 + 1 + 16
	case OpMutateItemByID:
		// op(1) + itemHash(8) + nowMS(8) + bits(1) + [atMS(8)] + [idemTTL(8)] + [expectedMutLSN(8)] + [snapshot]
		n := 1 + 8 + 8 + 1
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
			n += pointerKeyWireLen + 16 + 8 + 2 + 4 + 4 + 4 + 2 + len(m.ItemID) + 4 + len(m.ConstraintKeys) + 4 + len(m.Payload)
		}
		return n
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
	var ptrBuf [pointerKeyWireLen]byte
	wireOp := m.Op
	if wireOp == OpRequeue && m.HasAttempt {
		wireOp = OpRequeueV2
	}
	dst = append(dst, byte(wireOp))
	switch wireOp {
	case OpEnqueue:
		m.Pointer.encodeCanonical(&ptrBuf)
		dst = append(dst, ptrBuf[:]...)
		dst = append(dst, m.GroupID[:]...)
		dst = binary.LittleEndian.AppendUint64(dst, m.ItemIDHash)
		dst = binary.LittleEndian.AppendUint64(dst, uint64(m.AtMS))
		dst = binary.LittleEndian.AppendUint64(dst, uint64(m.NowMS))
		dst = binary.LittleEndian.AppendUint16(dst, m.Flags)
		var enqBits uint8
		if m.Sequential {
			enqBits |= mutFlagSequential
		}
		if m.Attempt != 0 {
			enqBits |= mutFlagEnqueueHasAttempt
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
	case OpClaim:
		m.Pointer.encodeCanonical(&ptrBuf)
		dst = append(dst, ptrBuf[:]...)
		dst = binary.LittleEndian.AppendUint64(dst, m.ItemIDHash)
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
		cidLen := min(len(m.ClientID), MaxClientIDBytes)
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
		dst = binary.LittleEndian.AppendUint64(dst, m.ItemIDHash)
		dst = binary.LittleEndian.AppendUint64(dst, m.LeaseToken)
		dst = binary.LittleEndian.AppendUint64(dst, uint64(m.LeaseExpiresAt))
		var bits uint8
		if m.Confirm {
			bits |= mutFlagConfirm
		}
		dst = append(dst, bits)
	case OpAckLease:
		dst = binary.LittleEndian.AppendUint64(dst, m.ItemIDHash)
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
		m.Pointer.encodeCanonical(&ptrBuf)
		dst = append(dst, ptrBuf[:]...)
		dst = binary.LittleEndian.AppendUint64(dst, m.ItemIDHash)
		dst = binary.LittleEndian.AppendUint64(dst, m.LeaseToken)
		dst = binary.LittleEndian.AppendUint64(dst, uint64(m.AtMS))
		dst = binary.LittleEndian.AppendUint64(dst, uint64(m.NowMS))
	case OpRequeue:
		dst = binary.LittleEndian.AppendUint64(dst, m.ItemIDHash)
		dst = binary.LittleEndian.AppendUint64(dst, m.LeaseToken)
		dst = binary.LittleEndian.AppendUint64(dst, uint64(m.AtMS))
		dst = binary.LittleEndian.AppendUint64(dst, uint64(m.NowMS))
		var bits uint8
		if m.HasPointer {
			bits |= mutFlagHasPointer
		}
		if m.HasFlags {
			bits |= mutFlagHasFlags
		}
		if m.ReplacePayload {
			bits |= mutFlagReplacePayload
		}
		if m.ProvisionalExpiry {
			bits |= mutFlagProvisionalExpiry
		}
		if m.ConfirmedScavenge {
			bits |= mutFlagConfirmedScavenge
		}
		if m.IsScavenge {
			bits |= mutFlagIsScavenge
		}
		if m.ExpectedExpiresAtMS != 0 {
			bits |= mutFlagHasExpectedExpiry
		}
		if m.HasExpectedLeaseVersion {
			bits |= mutFlagHasExpectedLeaseVersion
		}
		dst = append(dst, bits)
		if m.HasPointer {
			m.Pointer.encodeCanonical(&ptrBuf)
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
	case OpRequeueV2:
		dst = binary.LittleEndian.AppendUint64(dst, m.ItemIDHash)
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
		dst = binary.LittleEndian.AppendUint16(dst, bits)
		if m.HasPointer {
			m.Pointer.encodeCanonical(&ptrBuf)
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
	case OpCancelGroup:
		dst = append(dst, m.GroupID[:]...)
	case OpCancelItem:
		m.Pointer.encodeCanonical(&ptrBuf)
		dst = append(dst, ptrBuf[:]...)
		dst = binary.LittleEndian.AppendUint64(dst, m.ItemIDHash)
		dst = append(dst, m.GroupID[:]...)
	case OpCancelPointer:
		m.Pointer.encodeCanonical(&ptrBuf)
		dst = append(dst, ptrBuf[:]...)
	case OpBulkCancel:
		dst = append(dst, m.GroupScope[:]...)
		dst = binary.LittleEndian.AppendUint64(dst, uint64(m.StartMS))
		dst = binary.LittleEndian.AppendUint64(dst, uint64(m.EndMS))
	case OpParkBucket:
		m.Pointer.encodeCanonical(&ptrBuf)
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
			m.Pointer.encodeCanonical(&ptrBuf)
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
		if m.ScopeLevel == ScopeLevelPointer {
			m.Pointer.encodeCanonical(&ptrBuf)
			dst = append(dst, ptrBuf[:]...)
		} else {
			dst = append(dst, m.ScopeID[:]...)
		}
	case OpPauseScope, OpUnpauseScope:
		dst = append(dst, m.ScopeLevel)
		dst = append(dst, m.ScopeID[:]...)
	case OpMutateItemByID:
		dst = binary.LittleEndian.AppendUint64(dst, m.ItemIDHash)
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
			m.Pointer.encodeCanonical(&ptrBuf)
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
	}
	return dst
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
		const fixed = pointerKeyWireLen + 16 + 8 + 8 + 8 + 2 + 1 + 2
		if len(p)-off < fixed {
			return 0, false
		}
		m.Pointer = decodePointerKey(p[off : off+pointerKeyWireLen])
		off += pointerKeyWireLen
		copy(m.GroupID[:], p[off:off+16])
		off += 16
		m.ItemIDHash = binary.LittleEndian.Uint64(p[off:])
		off += 8
		m.AtMS = int64(binary.LittleEndian.Uint64(p[off:]))
		off += 8
		m.NowMS = int64(binary.LittleEndian.Uint64(p[off:]))
		off += 8
		m.Flags = binary.LittleEndian.Uint16(p[off:])
		off += 2
		enqBits := p[off]
		off++
		if enqBits&^(mutFlagSequential|mutFlagEnqueueHasAttempt) != 0 {
			return 0, false
		}
		m.Sequential = enqBits&mutFlagSequential != 0
		hasAttempt := enqBits&mutFlagEnqueueHasAttempt != 0

		idLen := int(binary.LittleEndian.Uint16(p[off:]))
		off += 2
		if idLen == 0 || idLen > MaxItemIDBytes || len(p)-off < idLen+4 {
			return 0, false
		}
		m.ItemID = p[off : off+idLen : off+idLen]
		off += idLen
		if HashItemID(m.ItemID) != m.ItemIDHash {
			return 0, false
		}

		ckLen := int(binary.LittleEndian.Uint32(p[off:]))
		off += 4
		if ckLen > MaxConstraintKeysBytes || len(p)-off < ckLen+4 {
			return 0, false
		}
		if ckLen > 0 {
			m.ConstraintKeys = p[off : off+ckLen : off+ckLen]
		}
		off += ckLen

		plLen := int(binary.LittleEndian.Uint32(p[off:]))
		off += 4
		if plLen > MaxItemPayloadBytes || len(p)-off < plLen {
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
		return off, true

	case OpClaim:
		const fixed = pointerKeyWireLen + 8 + 8 + 8 + 16 + 8 + 1 + 1
		if len(p)-off < fixed {
			return 0, false
		}
		m.Pointer = decodePointerKey(p[off : off+pointerKeyWireLen])
		off += pointerKeyWireLen
		m.ItemIDHash = binary.LittleEndian.Uint64(p[off:])
		off += 8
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
		if cidLen > MaxClientIDBytes || len(p)-off < cidLen {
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
		if idLen > MaxItemIDBytes || len(p)-off < idLen+4 {
			return 0, false
		}
		if idLen > 0 {
			m.ItemID = p[off : off+idLen : off+idLen]
			off += idLen
		}
		ckLen := int(binary.LittleEndian.Uint32(p[off:]))
		off += 4
		if ckLen > MaxConstraintKeysBytes || len(p)-off < ckLen+4 {
			return 0, false
		}
		if ckLen > 0 {
			m.ConstraintKeys = p[off : off+ckLen : off+ckLen]
			off += ckLen
		}
		plLen := int(binary.LittleEndian.Uint32(p[off:]))
		off += 4
		if plLen > MaxItemPayloadBytes || len(p)-off < plLen {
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
		const fixed = 8 + 8 + 8 + 1
		if len(p)-off < fixed {
			return 0, false
		}
		m.ItemIDHash = binary.LittleEndian.Uint64(p[off:])
		off += 8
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
		const fixed = 8 + 8 + 8 + 1
		if len(p)-off < fixed {
			return 0, false
		}
		m.ItemIDHash = binary.LittleEndian.Uint64(p[off:])
		off += 8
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
		const fixed = pointerKeyWireLen + 8 + 8 + 8 + 8
		if len(p)-off < fixed {
			return 0, false
		}
		m.Pointer = decodePointerKey(p[off : off+pointerKeyWireLen])
		off += pointerKeyWireLen
		m.ItemIDHash = binary.LittleEndian.Uint64(p[off:])
		off += 8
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

	case OpRequeue, OpRequeueV2:
		isV2 := m.Op == OpRequeueV2
		m.Op = OpRequeue
		fixed := 8 + 8 + 8 + 8 + 1
		if isV2 {
			fixed = 8 + 8 + 8 + 8 + 2
		}
		if len(p)-off < fixed {
			return 0, false
		}
		m.ItemIDHash = binary.LittleEndian.Uint64(p[off:])
		off += 8
		m.LeaseToken = binary.LittleEndian.Uint64(p[off:])
		if m.LeaseToken == 0 {
			return 0, false
		}
		off += 8
		m.AtMS = int64(binary.LittleEndian.Uint64(p[off:]))
		off += 8
		m.NowMS = int64(binary.LittleEndian.Uint64(p[off:]))
		off += 8
		var bits uint16
		if isV2 {
			bits = binary.LittleEndian.Uint16(p[off:])
			off += 2
			const allowedRequeueV2Bits = uint16(mutFlagHasPointer|mutFlagHasFlags|mutFlagReplacePayload|mutFlagProvisionalExpiry|mutFlagConfirmedScavenge|mutFlagIsScavenge|mutFlagHasExpectedExpiry|mutFlagHasExpectedLeaseVersion) | mutFlagRequeueHasAttempt
			if bits&^allowedRequeueV2Bits != 0 {
				return 0, false
			}
		} else {
			bits = uint16(p[off])
			off++
		}
		m.HasPointer = bits&uint16(mutFlagHasPointer) != 0
		m.HasFlags = bits&uint16(mutFlagHasFlags) != 0
		m.ReplacePayload = bits&uint16(mutFlagReplacePayload) != 0
		m.ProvisionalExpiry = bits&uint16(mutFlagProvisionalExpiry) != 0
		m.ConfirmedScavenge = bits&uint16(mutFlagConfirmedScavenge) != 0
		m.IsScavenge = bits&uint16(mutFlagIsScavenge) != 0
		hasExpectedExpiry := bits&uint16(mutFlagHasExpectedExpiry) != 0
		m.HasExpectedLeaseVersion = bits&uint16(mutFlagHasExpectedLeaseVersion) != 0
		m.HasAttempt = isV2 && bits&mutFlagRequeueHasAttempt != 0
		if m.HasPointer {
			if len(p)-off < pointerKeyWireLen {
				return 0, false
			}
			m.Pointer = decodePointerKey(p[off : off+pointerKeyWireLen])
			off += pointerKeyWireLen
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
			if plLen > MaxItemPayloadBytes || len(p)-off < plLen {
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
		return off, true

	case OpCancelGroup:
		if len(p)-off < 16 {
			return 0, false
		}
		copy(m.GroupID[:], p[off:off+16])
		off += 16
		return off, true

	case OpCancelItem:
		const fixed = pointerKeyWireLen + 8 + 16
		if len(p)-off < fixed {
			return 0, false
		}
		m.Pointer = decodePointerKey(p[off : off+pointerKeyWireLen])
		off += pointerKeyWireLen
		m.ItemIDHash = binary.LittleEndian.Uint64(p[off:])
		off += 8
		copy(m.GroupID[:], p[off:off+16])
		off += 16
		return off, true

	case OpCancelPointer:
		if len(p)-off < pointerKeyWireLen {
			return 0, false
		}
		m.Pointer = decodePointerKey(p[off : off+pointerKeyWireLen])
		off += pointerKeyWireLen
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
		const fixed = pointerKeyWireLen + 8 + 8
		if len(p)-off < fixed {
			return 0, false
		}
		m.Pointer = decodePointerKey(p[off : off+pointerKeyWireLen])
		off += pointerKeyWireLen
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
			if len(p)-off < pointerKeyWireLen {
				return 0, false
			}
			m.Pointer = decodePointerKey(p[off : off+pointerKeyWireLen])
			off += pointerKeyWireLen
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
		if m.ScopeLevel == ScopeLevelPointer {
			if len(p)-off < pointerKeyWireLen {
				return 0, false
			}
			m.Pointer = decodePointerKey(p[off : off+pointerKeyWireLen])
			off += pointerKeyWireLen
		} else {
			if len(p)-off < 16 {
				return 0, false
			}
			copy(m.ScopeID[:], p[off:off+16])
			off += 16
		}
		return off, true

	case OpPauseScope, OpUnpauseScope:
		if len(p)-off < 1+16 {
			return 0, false
		}
		m.ScopeLevel = p[off]
		off++
		if !isValidScopeLevel(m.ScopeLevel) {
			return 0, false
		}
		copy(m.ScopeID[:], p[off:off+16])
		off += 16
		return off, true

	case OpMutateItemByID:
		const fixed = 8 + 8 + 1
		if len(p)-off < fixed {
			return 0, false
		}
		m.ItemIDHash = binary.LittleEndian.Uint64(p[off:])
		off += 8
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
			const snapFixed = pointerKeyWireLen + 16 + 8 + 2 + 4 + 4 + 4 + 2
			if len(p)-off < snapFixed {
				return 0, false
			}
			m.Pointer = decodePointerKey(p[off : off+pointerKeyWireLen])
			off += pointerKeyWireLen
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
			if idLen > MaxItemIDBytes || len(p)-off < idLen+4 {
				return 0, false
			}
			if idLen > 0 {
				m.ItemID = p[off : off+idLen : off+idLen]
				off += idLen
			}
			ckLen := int(binary.LittleEndian.Uint32(p[off:]))
			off += 4
			if ckLen > MaxConstraintKeysBytes || len(p)-off < ckLen+4 {
				return 0, false
			}
			if ckLen > 0 {
				m.ConstraintKeys = p[off : off+ckLen : off+ckLen]
				off += ckLen
			}
			plLen := int(binary.LittleEndian.Uint32(p[off:]))
			off += 4
			if plLen > MaxItemPayloadBytes || len(p)-off < plLen {
				return 0, false
			}
			if plLen > 0 {
				m.Payload = p[off : off+plLen : off+plLen]
				off += plLen
			}
		}
		return off, true

	default:
		return 0, false
	}
}
