package engine

import (
	"encoding/binary"
	"fmt"
	"math"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// OpKind identifies one deterministic partition-scoped Queue WAL mutation.
type OpKind uint8

const (
	OpEnqueue OpKind = iota + 1
	OpEnqueueBatch
	OpClaim
	OpConfirmLease
	OpExtendLease
	OpRequeue
	OpAckLease
	OpCommitLease
	OpCancelItem
	OpCancelGroup
	OpBulkCancel
	OpParkBucket
	OpWakeGroup
	OpScavenge
	OpSetScopePriority
	OpPauseScope
	OpUnpauseScope
	OpUnclaim
	OpCancelPointer
	OpMutateItemByID
	OpReleaseSingleton
	OpReplicaDigest
)

const (
	walBatchVersion uint8 = 1
	itemBodyVersion uint8 = 2
	itemBodyHdrLen        = 1 + 2 + 4 + 4 + 4 + 16 + 2 + 2 + 4 // 39 bytes
)

// WALOp represents one logical partition-scoped queue mutation replicated inside
// a partition.MutationEnvelope (wal.RecPartitionBatch). It carries strictly
// logical identity and never embeds physical coldlog PayloadRefs.
type WALOp struct {
	Kind OpKind

	NowMS int64

	Pointer             queue.PointerKey
	HasWakePointer      bool
	WakePointer         queue.PointerKey
	ConditionalOnExpiry bool

	ItemID         []byte
	ItemKey        queue.ItemKey
	GroupID        [16]byte
	AtMS           int64
	EnqueueSeq     uint64
	Flags          uint16
	HasFlags       bool
	Attempt        uint32
	HasAttempt     bool
	PointerFlags   uint16
	Sequential     bool
	ConstraintKeys []byte
	Payload        []byte

	ReplacePayload    bool
	HasCarriedPayload bool

	HasToken         bool
	Token            queue.LogicalLeaseToken
	TokenEpoch       partition.OwnershipEpoch
	LeaseExpiresAtMS int64
	ClientID         string

	ScavengeCount       uint32
	ProvisionalExpiries uint32
	IsScavenge          bool
	DropItem            bool

	ParkWakeAtMS int64

	ScopeLevel uint8
	ScopeID    [16]byte
	Priority   uint16
	Version    uint64
	Explicit   bool

	StartMS int64
	EndMS   int64

	// Extension fields encoded conditionally via opBitHasExt.
	SingletonKeyHash   [16]byte
	HasSingletonKey    bool
	TrackSingleton     bool
	FinalizeOnEmpty    bool
	IdempotencyTTLMS   int64
	MutateDelete       bool
	MutateHasAtMS      bool
	MutateResetAttempt bool
	MutateUnleasedOnly bool
	OldAtMS            int64
	HasOldAtMS         bool
	PriorityHint       uint16
	PriorityVersion    uint64
	PriorityScopeLevel uint8

	// Items stores child OpEnqueue records for OpEnqueueBatch and OpCommitLease.
	Items []WALOp
}

// EncodeBatchOps encodes a non-empty slice of WALOp values into deterministic
// binary format.
func EncodeBatchOps(ops []WALOp) ([]byte, error) {
	if len(ops) == 0 {
		return nil, fmt.Errorf("%w: empty op batch", ErrCorruptOp)
	}
	if len(ops) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: too many ops", ErrCorruptOp)
	}
	estimate := 5
	for i := range ops {
		estimate += estimateWALOpSize(&ops[i])
		for j := range ops[i].Items {
			estimate += estimateWALOpSize(&ops[i].Items[j])
		}
	}
	out := make([]byte, 0, estimate)
	out = append(out, walBatchVersion)
	out = binary.BigEndian.AppendUint32(out, uint32(len(ops)))
	for i := range ops {
		var err error
		out, err = appendWALOp(out, &ops[i])
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// DecodeBatchOps decodes a binary WALOp batch produced by EncodeBatchOps.
func DecodeBatchOps(raw []byte) ([]WALOp, error) {
	return decodeBatchOps(raw, false)
}

// ValidateEnvelopeOps checks the full WAL encoding during follower admission.
// the follower keeps the envelope for apply, so it needs no copy of the items here.
func ValidateEnvelopeOps(env partition.MutationEnvelope) error {
	if err := env.Validate(); err != nil {
		return err
	}
	if _, err := decodeBatchOps(env.Payload, true); err != nil {
		return err
	}
	if n := binary.BigEndian.Uint32(env.Payload[1:5]); n != env.BatchCount {
		return fmt.Errorf("%w: batch count %d != decoded ops %d", ErrCorruptOp, env.BatchCount, n)
	}
	return nil
}

func decodeBatchOps(raw []byte, validateOnly bool) ([]WALOp, error) {
	if len(raw) < 5 {
		return nil, fmt.Errorf("%w: truncated batch header", ErrCorruptOp)
	}
	if raw[0] != walBatchVersion {
		return nil, fmt.Errorf("%w: unsupported batch version %d", ErrCorruptOp, raw[0])
	}
	count := binary.BigEndian.Uint32(raw[1:5])
	if count == 0 {
		return nil, fmt.Errorf("%w: zero op count", ErrCorruptOp)
	}
	off := 5
	var ops []WALOp
	if !validateOnly {
		ops = make([]WALOp, 0, min(int(count), 64))
	}
	for i := uint32(0); i < count; i++ {
		op, nextOff, err := decodeWALOp(raw, off, 0, validateOnly)
		if err != nil {
			return nil, err
		}
		if !validateOnly {
			ops = append(ops, op)
		}
		off = nextOff
	}
	if off != len(raw) {
		return nil, fmt.Errorf("%w: trailing %d bytes in batch", ErrCorruptOp, len(raw)-off)
	}
	return ops, nil
}

// EncodeEnvelope validates and wraps ops into a partition.MutationEnvelope.
func EncodeEnvelope(
	partID partition.PartitionID,
	epoch partition.OwnershipEpoch,
	firstSeq partition.PartitionSeq,
	ops []WALOp,
) (partition.MutationEnvelope, error) {
	payload, err := EncodeBatchOps(ops)
	if err != nil {
		return partition.MutationEnvelope{}, err
	}
	env := partition.MutationEnvelope{
		PartitionID:    partID,
		OwnershipEpoch: epoch,
		FirstSeq:       firstSeq,
		BatchCount:     uint32(len(ops)),
		Payload:        payload,
	}
	if err := env.Validate(); err != nil {
		return partition.MutationEnvelope{}, err
	}
	return env, nil
}

// ForEachStagedEnqueueItem includes child items so duplicate checks
// can find their keys before apply.
func ForEachStagedEnqueueItem(env partition.MutationEnvelope, fn func(itemKey queue.ItemKey, groupID [16]byte)) {
	ForEachStagedEnqueue(env, func(op *WALOp) { fn(op.ItemKey, op.GroupID) })
}

// ForEachStagedEnqueue includes child enqueues.  the next claim needs
// to know if one of these records changes the pointer to sequential.
func ForEachStagedEnqueue(env partition.MutationEnvelope, fn func(*WALOp)) {
	if len(env.Payload) < 6 || env.Payload[0] != walBatchVersion {
		return
	}
	// a mixed batch can start with a lease.  skip its body so a
	// later enqueue still protects the pointer until apply.
	for raw := env.Payload[5:]; ; {
		if len(raw) < 5 {
			return
		}
		kind := OpKind(raw[0])
		if kind == OpEnqueue || kind == OpEnqueueBatch || kind == OpCommitLease {
			break
		}
		n := binary.BigEndian.Uint32(raw[1:5])
		if uint64(n) > uint64(len(raw)-5) {
			return
		}
		raw = raw[5+int(n):]
	}
	ops, err := DecodeEnvelopeOps(env)
	if err != nil {
		return
	}
	for i := range ops {
		switch ops[i].Kind {
		case OpEnqueue:
			fn(&ops[i])
		case OpEnqueueBatch, OpCommitLease:
			for j := range ops[i].Items {
				fn(&ops[i].Items[j])
			}
		}
	}
}

// EncodeWALRecord wraps env into a wal.Record of type wal.RecPartitionBatch.
func EncodeWALRecord(shardID uint32, term uint64, env partition.MutationEnvelope) (wal.Record, error) {
	return wal.NewPartitionBatchRecord(shardID, term, env)
}

// DecodeEnvelopeOps decodes the WALOp slice inside env.Payload and verifies
// that len(ops) matches env.BatchCount.
func DecodeEnvelopeOps(env partition.MutationEnvelope) ([]WALOp, error) {
	if err := env.Validate(); err != nil {
		return nil, err
	}
	ops, err := DecodeBatchOps(env.Payload)
	if err != nil {
		return nil, err
	}
	if uint32(len(ops)) != env.BatchCount {
		return nil, fmt.Errorf("%w: batch count %d != decoded ops %d", ErrCorruptOp, env.BatchCount, len(ops))
	}
	return ops, nil
}

const (
	opBitHasWakePointer uint16 = 1 << iota
	opBitHasFlags
	opBitHasAttempt
	opBitSequential
	opBitReplacePayload
	opBitHasCarriedPayload
	opBitHasToken
	opBitIsScavenge
	opBitDropItem
	opBitExplicit
	opBitHasTokenEpoch
	opBitHasExt
	opBitConditionalOnExpiry

	opKnownBitsMask = opBitHasWakePointer |
		opBitHasFlags |
		opBitHasAttempt |
		opBitSequential |
		opBitReplacePayload |
		opBitHasCarriedPayload |
		opBitHasToken |
		opBitIsScavenge |
		opBitDropItem |
		opBitExplicit |
		opBitHasTokenEpoch |
		opBitHasExt |
		opBitConditionalOnExpiry
)

const (
	extBitHasSingletonKey uint16 = 1 << iota
	extBitTrackSingleton
	extBitFinalizeOnEmpty
	extBitHasIdempotencyTTL
	extBitMutateDelete
	extBitMutateHasAtMS
	extBitMutateResetAttempt
	extBitMutateUnleasedOnly
	extBitHasOldAtMS
	extBitHasPriorityHint

	extKnownBitsMask = extBitHasSingletonKey |
		extBitTrackSingleton |
		extBitFinalizeOnEmpty |
		extBitHasIdempotencyTTL |
		extBitMutateDelete |
		extBitMutateHasAtMS |
		extBitMutateResetAttempt |
		extBitMutateUnleasedOnly |
		extBitHasOldAtMS |
		extBitHasPriorityHint
)

func estimateWALOpSize(op *WALOp) int {
	// reserve space for the fixed fields and the usual extensions.
	// append handles larger extensions without changing the wire format.
	n := 176 + queue.PointerKeyWireLen + len(op.ItemID) + len(op.ConstraintKeys) + len(op.Payload) + len(op.ClientID)
	if op.HasWakePointer {
		n += queue.PointerKeyWireLen
	}
	if op.HasToken {
		n += queue.LogicalLeaseTokenWireSize
	}
	return n
}

func appendWALOp(dst []byte, op *WALOp) ([]byte, error) {
	if op.Kind < OpEnqueue || op.Kind > OpReplicaDigest {
		return nil, fmt.Errorf("%w: unknown op kind %d", ErrCorruptOp, op.Kind)
	}
	start := len(dst)
	body := append(dst, byte(op.Kind), 0, 0, 0, 0)
	var bits uint16
	if op.HasWakePointer {
		if op.Kind != OpWakeGroup {
			return nil, fmt.Errorf("%w: wake pointer only valid on OpWakeGroup (kind=%d)", ErrCorruptOp, op.Kind)
		}
		bits |= opBitHasWakePointer
	}
	if op.ConditionalOnExpiry {
		if op.Kind != OpWakeGroup || !op.HasWakePointer {
			return nil, fmt.Errorf("%w: conditional expiry only valid on pointer-scoped OpWakeGroup (kind=%d, hasWakePtr=%v)", ErrCorruptOp, op.Kind, op.HasWakePointer)
		}
		bits |= opBitConditionalOnExpiry
	}
	if op.HasFlags {
		bits |= opBitHasFlags
	}
	if op.HasAttempt {
		bits |= opBitHasAttempt
	}
	if op.Sequential {
		bits |= opBitSequential
	}
	if op.ReplacePayload {
		bits |= opBitReplacePayload
	}
	if op.HasCarriedPayload {
		bits |= opBitHasCarriedPayload
	}
	if op.HasToken {
		bits |= opBitHasToken
	}
	if op.IsScavenge {
		bits |= opBitIsScavenge
	}
	if op.DropItem {
		bits |= opBitDropItem
	}
	if op.Explicit {
		bits |= opBitExplicit
	}
	if op.TokenEpoch.Valid() {
		bits |= opBitHasTokenEpoch
	}

	var extBits uint16
	if op.HasSingletonKey || op.Kind == OpReleaseSingleton {
		extBits |= extBitHasSingletonKey
	}
	if op.TrackSingleton {
		extBits |= extBitTrackSingleton
	}
	if op.FinalizeOnEmpty {
		extBits |= extBitFinalizeOnEmpty
	}
	if op.IdempotencyTTLMS > 0 {
		extBits |= extBitHasIdempotencyTTL
	}
	if op.MutateDelete {
		extBits |= extBitMutateDelete
	}
	if op.MutateHasAtMS {
		extBits |= extBitMutateHasAtMS
	}
	if op.MutateResetAttempt {
		extBits |= extBitMutateResetAttempt
	}
	if op.MutateUnleasedOnly {
		extBits |= extBitMutateUnleasedOnly
	}
	if op.HasOldAtMS {
		extBits |= extBitHasOldAtMS
	}
	if op.PriorityHint > 0 {
		extBits |= extBitHasPriorityHint
	}
	if extBits != 0 {
		bits |= opBitHasExt
	}

	body = binary.BigEndian.AppendUint16(body, bits)
	body = binary.BigEndian.AppendUint64(body, uint64(op.NowMS))

	var ptrBuf [queue.PointerKeyWireLen]byte
	op.Pointer.EncodeCanonical(&ptrBuf)
	body = append(body, ptrBuf[:]...)
	if op.HasWakePointer {
		op.WakePointer.EncodeCanonical(&ptrBuf)
		body = append(body, ptrBuf[:]...)
	}

	body = appendBytes32(body, op.ItemID)
	body = append(body, op.ItemKey[:]...)
	body = append(body, op.GroupID[:]...)
	body = binary.BigEndian.AppendUint64(body, uint64(op.AtMS))
	body = binary.BigEndian.AppendUint64(body, op.EnqueueSeq)
	body = binary.BigEndian.AppendUint16(body, op.Flags)
	body = binary.BigEndian.AppendUint32(body, op.Attempt)
	body = binary.BigEndian.AppendUint16(body, op.PointerFlags)
	body = appendBytes32(body, op.ConstraintKeys)
	body = appendBytes32(body, op.Payload)

	if op.HasToken {
		var err error
		body, err = queue.AppendLogicalLeaseToken(body, op.Token)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid token: %w", ErrCorruptOp, err)
		}
	}
	if op.TokenEpoch.Valid() {
		body = binary.BigEndian.AppendUint64(body, uint64(op.TokenEpoch))
	}

	body = binary.BigEndian.AppendUint64(body, uint64(op.LeaseExpiresAtMS))
	body = appendBytes32(body, []byte(op.ClientID))
	body = binary.BigEndian.AppendUint32(body, op.ScavengeCount)
	body = binary.BigEndian.AppendUint32(body, op.ProvisionalExpiries)
	body = binary.BigEndian.AppendUint64(body, uint64(op.ParkWakeAtMS))
	body = append(body, op.ScopeLevel)
	body = append(body, op.ScopeID[:]...)
	body = binary.BigEndian.AppendUint16(body, op.Priority)
	body = binary.BigEndian.AppendUint64(body, op.Version)
	body = binary.BigEndian.AppendUint64(body, uint64(op.StartMS))
	body = binary.BigEndian.AppendUint64(body, uint64(op.EndMS))

	if extBits != 0 {
		body = binary.BigEndian.AppendUint16(body, extBits)
		if extBits&extBitHasSingletonKey != 0 {
			body = append(body, op.SingletonKeyHash[:]...)
		}
		if extBits&extBitHasIdempotencyTTL != 0 {
			body = binary.BigEndian.AppendUint64(body, uint64(op.IdempotencyTTLMS))
		}
		if extBits&extBitHasOldAtMS != 0 {
			body = binary.BigEndian.AppendUint64(body, uint64(op.OldAtMS))
		}
		if extBits&extBitHasPriorityHint != 0 {
			body = binary.BigEndian.AppendUint16(body, op.PriorityHint)
			body = binary.BigEndian.AppendUint64(body, op.PriorityVersion)
			body = append(body, op.PriorityScopeLevel)
		}
	}

	body = binary.BigEndian.AppendUint32(body, uint32(len(op.Items)))
	for i := range op.Items {
		var err error
		body, err = appendWALOp(body, &op.Items[i])
		if err != nil {
			return nil, err
		}
	}

	binary.BigEndian.PutUint32(body[start+1:start+5], uint32(len(body)-start-5))
	return body, nil
}

func decodeWALOp(raw []byte, off int, depth int, validateOnly bool) (WALOp, int, error) {
	if depth > 1 {
		return WALOp{}, 0, fmt.Errorf("%w: nested op depth exceeded", ErrCorruptOp)
	}
	if off+5 > len(raw) {
		return WALOp{}, 0, fmt.Errorf("%w: truncated op header", ErrCorruptOp)
	}
	kind := OpKind(raw[off])
	if kind < OpEnqueue || kind > OpReplicaDigest {
		return WALOp{}, 0, fmt.Errorf("%w: unknown op kind %d", ErrCorruptOp, kind)
	}
	bodyLenU := binary.BigEndian.Uint32(raw[off+1 : off+5])
	start := off + 5
	if uint64(bodyLenU) > uint64(len(raw)-start) {
		return WALOp{}, 0, fmt.Errorf("%w: truncated op body", ErrCorruptOp)
	}
	end := start + int(bodyLenU)

	b := raw[start:end:end]
	pos := 0
	readU16 := func() (uint16, error) {
		if pos+2 > len(b) {
			return 0, fmt.Errorf("%w: short u16", ErrCorruptOp)
		}
		v := binary.BigEndian.Uint16(b[pos : pos+2])
		pos += 2
		return v, nil
	}
	readU32 := func() (uint32, error) {
		if pos+4 > len(b) {
			return 0, fmt.Errorf("%w: short u32", ErrCorruptOp)
		}
		v := binary.BigEndian.Uint32(b[pos : pos+4])
		pos += 4
		return v, nil
	}
	readU64 := func() (uint64, error) {
		if pos+8 > len(b) {
			return 0, fmt.Errorf("%w: short u64", ErrCorruptOp)
		}
		v := binary.BigEndian.Uint64(b[pos : pos+8])
		pos += 8
		return v, nil
	}
	readBytes := func(maxLen int) ([]byte, error) {
		n, err := readU32()
		if err != nil {
			return nil, err
		}
		if int64(n) > int64(len(b)-pos) {
			return nil, fmt.Errorf("%w: short bytes len=%d", ErrCorruptOp, n)
		}
		if maxLen > 0 && int64(n) > int64(maxLen) {
			return nil, fmt.Errorf("%w: bytes len=%d exceeds max %d", ErrCorruptOp, n, maxLen)
		}
		if n == 0 || validateOnly {
			pos += int(n)
			return nil, nil
		}
		cp := make([]byte, n)
		copy(cp, b[pos:pos+int(n)])
		pos += int(n)
		return cp, nil
	}

	bits, err := readU16()
	if err != nil {
		return WALOp{}, 0, err
	}
	if bits&^opKnownBitsMask != 0 {
		return WALOp{}, 0, fmt.Errorf("%w: unknown op bits 0x%x", ErrCorruptOp, bits)
	}
	nowU, err := readU64()
	if err != nil {
		return WALOp{}, 0, err
	}

	if pos+queue.PointerKeyWireLen > len(b) {
		return WALOp{}, 0, fmt.Errorf("%w: short pointer", ErrCorruptOp)
	}
	ptr := queue.DecodePointerKey(b[pos : pos+queue.PointerKeyWireLen])
	pos += queue.PointerKeyWireLen

	var wakePtr queue.PointerKey
	hasWakePtr := bits&opBitHasWakePointer != 0
	if hasWakePtr {
		if kind != OpWakeGroup {
			return WALOp{}, 0, fmt.Errorf("%w: wake pointer bit invalid on op kind %d", ErrCorruptOp, kind)
		}
		if pos+queue.PointerKeyWireLen > len(b) {
			return WALOp{}, 0, fmt.Errorf("%w: short wake pointer", ErrCorruptOp)
		}
		wakePtr = queue.DecodePointerKey(b[pos : pos+queue.PointerKeyWireLen])
		pos += queue.PointerKeyWireLen
	}
	conditionalOnExpiry := bits&opBitConditionalOnExpiry != 0
	if conditionalOnExpiry && (kind != OpWakeGroup || !hasWakePtr) {
		return WALOp{}, 0, fmt.Errorf("%w: conditional expiry bit invalid on op kind %d (hasWakePtr=%v)", ErrCorruptOp, kind, hasWakePtr)
	}

	itemID, err := readBytes(queue.MaxItemIDBytes)
	if err != nil {
		return WALOp{}, 0, err
	}
	if pos+32 > len(b) {
		return WALOp{}, 0, fmt.Errorf("%w: short keys", ErrCorruptOp)
	}
	var itemKey queue.ItemKey
	var groupID [16]byte
	copy(itemKey[:], b[pos:pos+16])
	pos += 16
	copy(groupID[:], b[pos:pos+16])
	pos += 16

	atU, err := readU64()
	if err != nil {
		return WALOp{}, 0, err
	}
	enqSeq, err := readU64()
	if err != nil {
		return WALOp{}, 0, err
	}
	flags, err := readU16()
	if err != nil {
		return WALOp{}, 0, err
	}
	attempt, err := readU32()
	if err != nil {
		return WALOp{}, 0, err
	}
	ptrFlags, err := readU16()
	if err != nil {
		return WALOp{}, 0, err
	}
	ck, err := readBytes(queue.MaxConstraintKeysBytes)
	if err != nil {
		return WALOp{}, 0, err
	}
	payload, err := readBytes(queue.MaxItemPayloadBytes)
	if err != nil {
		return WALOp{}, 0, err
	}

	var tok queue.LogicalLeaseToken
	hasTok := bits&opBitHasToken != 0
	if hasTok {
		if pos+queue.LogicalLeaseTokenWireSize > len(b) {
			return WALOp{}, 0, fmt.Errorf("%w: short lease token", ErrCorruptOp)
		}
		tok, err = queue.DecodeLogicalLeaseToken(b[pos : pos+queue.LogicalLeaseTokenWireSize])
		if err != nil {
			return WALOp{}, 0, fmt.Errorf("%w: %w", ErrCorruptOp, err)
		}
		pos += queue.LogicalLeaseTokenWireSize
	}
	var tokenEpoch partition.OwnershipEpoch
	if bits&opBitHasTokenEpoch != 0 {
		epU, epErr := readU64()
		if epErr != nil {
			return WALOp{}, 0, epErr
		}
		tokenEpoch = partition.OwnershipEpoch(epU)
	}

	expU, err := readU64()
	if err != nil {
		return WALOp{}, 0, err
	}
	clientBytes, err := readBytes(queue.MaxClientIDBytes)
	if err != nil {
		return WALOp{}, 0, err
	}
	scavCnt, err := readU32()
	if err != nil {
		return WALOp{}, 0, err
	}
	provExp, err := readU32()
	if err != nil {
		return WALOp{}, 0, err
	}
	parkWakeU, err := readU64()
	if err != nil {
		return WALOp{}, 0, err
	}
	if pos+1+16 > len(b) {
		return WALOp{}, 0, fmt.Errorf("%w: short scope", ErrCorruptOp)
	}
	scopeLevel := b[pos]
	pos++
	var scopeID [16]byte
	copy(scopeID[:], b[pos:pos+16])
	pos += 16

	prio, err := readU16()
	if err != nil {
		return WALOp{}, 0, err
	}
	ver, err := readU64()
	if err != nil {
		return WALOp{}, 0, err
	}
	startU, err := readU64()
	if err != nil {
		return WALOp{}, 0, err
	}
	endU, err := readU64()
	if err != nil {
		return WALOp{}, 0, err
	}

	var (
		extBits            uint16
		singletonKeyHash   [16]byte
		idempotencyTTLMS   int64
		oldAtMS            int64
		priorityHint       uint16
		priorityVersion    uint64
		priorityScopeLevel uint8
	)
	if bits&opBitHasExt != 0 {
		extBits, err = readU16()
		if err != nil {
			return WALOp{}, 0, err
		}
		if extBits&^extKnownBitsMask != 0 {
			return WALOp{}, 0, fmt.Errorf("%w: unknown ext op bits 0x%x", ErrCorruptOp, extBits)
		}
		if extBits&extBitHasSingletonKey != 0 {
			if pos+16 > len(b) {
				return WALOp{}, 0, fmt.Errorf("%w: short singleton key", ErrCorruptOp)
			}
			copy(singletonKeyHash[:], b[pos:pos+16])
			pos += 16
		}
		if extBits&extBitHasIdempotencyTTL != 0 {
			ttlU, tErr := readU64()
			if tErr != nil {
				return WALOp{}, 0, tErr
			}
			idempotencyTTLMS = int64(ttlU)
		}
		if extBits&extBitHasOldAtMS != 0 {
			oldU, oErr := readU64()
			if oErr != nil {
				return WALOp{}, 0, oErr
			}
			oldAtMS = int64(oldU)
		}
		if extBits&extBitHasPriorityHint != 0 {
			priorityHint, err = readU16()
			if err != nil {
				return WALOp{}, 0, err
			}
			priorityVersion, err = readU64()
			if err != nil {
				return WALOp{}, 0, err
			}
			if pos+1 > len(b) {
				return WALOp{}, 0, fmt.Errorf("%w: short priority scope level", ErrCorruptOp)
			}
			priorityScopeLevel = b[pos]
			pos++
		}
	}

	childCount, err := readU32()
	if err != nil {
		return WALOp{}, 0, err
	}
	if childCount > 0 && kind != OpEnqueueBatch && kind != OpCommitLease {
		return WALOp{}, 0, fmt.Errorf("%w: unexpected child ops on kind %d", ErrCorruptOp, kind)
	}
	var children []WALOp
	if childCount > 0 {
		if !validateOnly {
			children = make([]WALOp, 0, min(int(childCount), 64))
		}
		for i := uint32(0); i < childCount; i++ {
			ch, nextPos, cerr := decodeWALOp(b, pos, depth+1, validateOnly)
			if cerr != nil {
				return WALOp{}, 0, cerr
			}
			if ch.Kind != OpEnqueue {
				return WALOp{}, 0, fmt.Errorf("%w: invalid child op kind %d", ErrCorruptOp, ch.Kind)
			}
			if !validateOnly {
				children = append(children, ch)
			}
			pos = nextPos
		}
	}
	if pos != len(b) {
		return WALOp{}, 0, fmt.Errorf("%w: trailing %d bytes in op", ErrCorruptOp, len(b)-pos)
	}

	if validateOnly {
		return WALOp{Kind: kind}, end, nil
	}
	op := WALOp{
		Kind:                kind,
		NowMS:               int64(nowU),
		Pointer:             ptr,
		HasWakePointer:      hasWakePtr,
		WakePointer:         wakePtr,
		ConditionalOnExpiry: conditionalOnExpiry,
		ItemID:              itemID,
		ItemKey:             itemKey,
		GroupID:             groupID,
		AtMS:                int64(atU),
		EnqueueSeq:          enqSeq,
		Flags:               flags,
		HasFlags:            bits&opBitHasFlags != 0,
		Attempt:             attempt,
		HasAttempt:          bits&opBitHasAttempt != 0,
		PointerFlags:        ptrFlags,
		Sequential:          bits&opBitSequential != 0,
		ConstraintKeys:      ck,
		Payload:             payload,
		ReplacePayload:      bits&opBitReplacePayload != 0,
		HasCarriedPayload:   bits&opBitHasCarriedPayload != 0,
		HasToken:            hasTok,
		Token:               tok,
		TokenEpoch:          tokenEpoch,
		LeaseExpiresAtMS:    int64(expU),
		ClientID:            string(clientBytes),
		ScavengeCount:       scavCnt,
		ProvisionalExpiries: provExp,
		IsScavenge:          bits&opBitIsScavenge != 0,
		DropItem:            bits&opBitDropItem != 0,
		ParkWakeAtMS:        int64(parkWakeU),
		ScopeLevel:          scopeLevel,
		ScopeID:             scopeID,
		Priority:            prio,
		Version:             ver,
		Explicit:            bits&opBitExplicit != 0,
		StartMS:             int64(startU),
		EndMS:               int64(endU),
		SingletonKeyHash:    singletonKeyHash,
		HasSingletonKey:     extBits&extBitHasSingletonKey != 0 && kind != OpReleaseSingleton,
		TrackSingleton:      extBits&extBitTrackSingleton != 0,
		FinalizeOnEmpty:     extBits&extBitFinalizeOnEmpty != 0,
		IdempotencyTTLMS:    idempotencyTTLMS,
		MutateDelete:        extBits&extBitMutateDelete != 0,
		MutateHasAtMS:       extBits&extBitMutateHasAtMS != 0,
		MutateResetAttempt:  extBits&extBitMutateResetAttempt != 0,
		MutateUnleasedOnly:  extBits&extBitMutateUnleasedOnly != 0,
		OldAtMS:             oldAtMS,
		HasOldAtMS:          extBits&extBitHasOldAtMS != 0,
		PriorityHint:        priorityHint,
		PriorityVersion:     priorityVersion,
		PriorityScopeLevel:  priorityScopeLevel,
		Items:               children,
	}
	return op, end, nil
}

func appendBytes32(dst, b []byte) []byte {
	dst = binary.BigEndian.AppendUint32(dst, uint32(len(b)))
	return append(dst, b...)
}

// itemBody is the self-describing payload envelope stored identically in hot
// Arena slots and coldlog records so spills and cold reads share one codec.
type itemBody struct {
	Flags               uint16
	Attempt             uint32
	ScavengeCount       uint32
	ProvisionalExpiries uint32
	GroupID             [16]byte
	ItemID              []byte
	ConstraintKeys      []byte
	Payload             []byte
}

// dataLen is the number of bytes that a claim response copies from the body.
func (b *itemBody) dataLen() int64 {
	return int64(len(b.ItemID)) + int64(len(b.ConstraintKeys)) + int64(len(b.Payload))
}

func encodeItemBody(b itemBody) []byte {
	idLen := min(len(b.ItemID), math.MaxUint16)
	ckLen := min(len(b.ConstraintKeys), math.MaxUint16)
	total := itemBodyHdrLen + idLen + ckLen + len(b.Payload)
	buf := make([]byte, total)
	buf[0] = itemBodyVersion
	binary.BigEndian.PutUint16(buf[1:3], b.Flags)
	binary.BigEndian.PutUint32(buf[3:7], b.Attempt)
	binary.BigEndian.PutUint32(buf[7:11], b.ScavengeCount)
	binary.BigEndian.PutUint32(buf[11:15], b.ProvisionalExpiries)
	copy(buf[15:31], b.GroupID[:])
	binary.BigEndian.PutUint16(buf[31:33], uint16(idLen))
	binary.BigEndian.PutUint16(buf[33:35], uint16(ckLen))
	binary.BigEndian.PutUint32(buf[35:39], uint32(len(b.Payload)))
	off := itemBodyHdrLen
	off += copy(buf[off:], b.ItemID[:idLen])
	off += copy(buf[off:], b.ConstraintKeys[:ckLen])
	copy(buf[off:], b.Payload)
	return buf
}

func decodeItemBodyHeader(raw []byte) (flags uint16, groupID [16]byte, err error) {
	if len(raw) < itemBodyHdrLen {
		return 0, [16]byte{}, fmt.Errorf("%w: short item body len=%d", ErrCorruptOp, len(raw))
	}
	if raw[0] != itemBodyVersion {
		return 0, [16]byte{}, fmt.Errorf("%w: unknown item body version %d", ErrCorruptOp, raw[0])
	}
	flags = binary.BigEndian.Uint16(raw[1:3])
	copy(groupID[:], raw[15:31])
	return flags, groupID, nil
}

func decodeItemBody(raw []byte) (itemBody, error) {
	if len(raw) < itemBodyHdrLen {
		return itemBody{}, fmt.Errorf("%w: short item body len=%d", ErrCorruptOp, len(raw))
	}
	if raw[0] != itemBodyVersion {
		return itemBody{}, fmt.Errorf("%w: unknown item body version %d", ErrCorruptOp, raw[0])
	}
	flags := binary.BigEndian.Uint16(raw[1:3])
	attempt := binary.BigEndian.Uint32(raw[3:7])
	scavCnt := binary.BigEndian.Uint32(raw[7:11])
	provExp := binary.BigEndian.Uint32(raw[11:15])
	var groupID [16]byte
	copy(groupID[:], raw[15:31])
	idLen := int(binary.BigEndian.Uint16(raw[31:33]))
	ckLen := int(binary.BigEndian.Uint16(raw[33:35]))
	payLenU := binary.BigEndian.Uint32(raw[35:39])
	if int64(itemBodyHdrLen)+int64(idLen)+int64(ckLen)+int64(payLenU) != int64(len(raw)) {
		return itemBody{}, fmt.Errorf("%w: item body length mismatch", ErrCorruptOp)
	}
	payLen := int(payLenU)
	total := idLen + ckLen + payLen
	var itemID, ck, payload []byte
	if total > 0 {
		buf := make([]byte, total)
		copy(buf, raw[itemBodyHdrLen:])
		off := 0
		if idLen > 0 {
			itemID = buf[off : off+idLen : off+idLen]
			off += idLen
		}
		if ckLen > 0 {
			ck = buf[off : off+ckLen : off+ckLen]
			off += ckLen
		}
		if payLen > 0 {
			payload = buf[off : off+payLen : off+payLen]
		}
	}
	return itemBody{
		Flags:               flags,
		Attempt:             attempt,
		ScavengeCount:       scavCnt,
		ProvisionalExpiries: provExp,
		GroupID:             groupID,
		ItemID:              itemID,
		ConstraintKeys:      ck,
		Payload:             payload,
	}, nil
}

// IsSingleEnqueueEnvelope checks the header for grouping consecutive enqueues.
// apply still validates the complete record before it advances the partition.
func IsSingleEnqueueEnvelope(env partition.MutationEnvelope) bool {
	return env.BatchCount == 1 && len(env.Payload) >= 6 && env.Payload[0] == walBatchVersion &&
		binary.BigEndian.Uint32(env.Payload[1:5]) == 1 && OpKind(env.Payload[5]) == OpEnqueue
}

// IsDrainEnvelope reports whether every op in env runs or finishes work that is
// already in the queue.  a full disk must still admit these ops, else a finished
// job cannot be acked and runs again when its lease expires.  an op that adds an
// item or a new payload makes the whole envelope false.
func IsDrainEnvelope(env partition.MutationEnvelope) bool {
	ops, err := DecodeEnvelopeOps(env)
	if err != nil {
		return false
	}
	for i := range ops {
		switch op := &ops[i]; op.Kind {
		case OpClaim, OpConfirmLease, OpExtendLease, OpAckLease, OpUnclaim, OpScavenge,
			OpCancelItem, OpCancelGroup, OpBulkCancel, OpCancelPointer,
			OpParkBucket, OpWakeGroup, OpReleaseSingleton:
		case OpRequeue:
			if op.ReplacePayload {
				return false
			}
		case OpCommitLease:
			if len(op.Items) > 0 {
				return false
			}
		case OpMutateItemByID:
			if !op.MutateDelete {
				return false
			}
		default:
			return false
		}
	}
	return true
}
