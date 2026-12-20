package queue

import (
	"encoding/binary"
	"math"
	"slices"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
)

type leaseWrappedErr struct {
	msg    string
	parent error
}

func (e *leaseWrappedErr) Error() string { return e.msg }
func (e *leaseWrappedErr) Unwrap() error { return e.parent }

type leasePairErr struct {
	msg  string
	errs [2]error
}

func (e *leasePairErr) Error() string   { return e.msg }
func (e *leasePairErr) Unwrap() []error { return e.errs[:] }

var (
	// ErrInvalidLeaseToken is returned when constructing, decoding, or validating
	// a versioned partition-local lease token that violates tag, range, or
	// non-zero invariants. It wraps ErrInvalidLease and allocates nothing.
	ErrInvalidLeaseToken error = &leaseWrappedErr{
		msg:    "statestore/queue: invalid lease token",
		parent: ErrInvalidLease,
	}

	errLeaseInvalidPartitionID error = &leasePairErr{
		msg:  "statestore/queue: invalid lease partition ID",
		errs: [2]error{ErrInvalidLease, partition.ErrInvalidPartitionID},
	}
	errLeaseWrongPartition error = &leasePairErr{
		msg:  "statestore/queue: lease targets wrong partition",
		errs: [2]error{ErrInvalidLease, partition.ErrWrongPartition},
	}
	errLeaseShortBuffer error = &leasePairErr{
		msg:  "statestore/queue: logical lease token wire buffer too short",
		errs: [2]error{ErrInvalidLeaseToken, partition.ErrShortBuffer},
	}
	errLeaseOversizedWire error = &leaseWrappedErr{
		msg:    "statestore/queue: logical lease token wire buffer oversized",
		parent: ErrInvalidLeaseToken,
	}
)

// Temporary shard-ID bit-packed lease token layout used by existing queue
// callers until Queue migrates to LogicalLeaseToken (removed in Phase 9 cleanup).
const (
	// LeaseTokenShardShift is the bit offset of the 20-bit ShardID prefix
	// embedded in lease tokens when TableOptions.LeaseTokenPrefix is set.
	LeaseTokenShardShift = 44
	// LeaseTokenShardMask selects the upper 20-bit ShardID prefix of a lease token.
	LeaseTokenShardMask = uint64(0xFFFFF) << LeaseTokenShardShift
	// LeaseTokenSeqMask selects the lower 44-bit shard-local payload (volatile
	// bit + term/seq or replicated seq).
	LeaseTokenSeqMask = (uint64(1) << LeaseTokenShardShift) - 1
	// MaxLeaseTokenShardID is the maximum ShardID representable in the 20-bit prefix.
	MaxLeaseTokenShardID = (uint64(1) << 20) - 1
	// MaxLegacyLeaseShardID is the maximum ShardID permitted for legacy v1
	// shard-prefixed lease token helpers (16-bit, 0xFFFF). Restricting legacy
	// shard IDs to [0..0xFFFF] keeps bits [63:60] strictly 0x0, guaranteeing
	// all legacy v1 tokens produced by LeaseTokenPrefixForShard /
	// FormatVolatileLeaseToken are 100% disjoint from versioned v2
	// partition-local tokens whose top nibble [63:60] is 0x1 (replicated) or
	// 0x2 (volatile).
	MaxLegacyLeaseShardID = (uint64(1) << 16) - 1

	// LeaseTokenVolatileBit partitions primary-local volatile provisional tokens
	// (bit 43 = 1) from replicated non-provisional lease tokens (bit 43 = 0).
	// Both share the upper 20-bit ShardID prefix so RouteQueueLease routes both
	// identically.
	LeaseTokenVolatileBit = uint64(1) << 43
	// LeaseTokenReplicatedSeqMask selects the lower 43-bit replicated monotonic
	// sequence space (strictly below LeaseTokenVolatileBit).
	LeaseTokenReplicatedSeqMask = LeaseTokenVolatileBit - 1

	// Volatile lease token layout below bit 43:
	//   [42:35] 8-bit primary term tag (changes on every promotion to fence
	//           stale ConfirmLease retries across failover)
	//   [34:0]  35-bit random-seeded per-term monotonic sequence
	LeaseTokenTermShift       = 35
	LeaseTokenTermMask        = uint64(0xFF) << LeaseTokenTermShift
	LeaseTokenVolatileSeqMask = (uint64(1) << LeaseTokenTermShift) - 1
)

// LeaseTokenPrefixForShard returns the upper lease token prefix for shardID.
// Panics if shardID > MaxLegacyLeaseShardID (0xFFFF) so bits [63:60] remain
// 0x0 and can never collide with v2 LocalLeaseTokenKind tags (0x1 / 0x2).
func LeaseTokenPrefixForShard(shardID uint32) uint64 {
	if uint64(shardID) > MaxLegacyLeaseShardID {
		panic("statestore/queue: legacy lease token shardID exceeds MaxLegacyLeaseShardID (0xFFFF)")
	}
	return uint64(shardID) << LeaseTokenShardShift
}

// ShardIDFromLeaseToken extracts the 20-bit ShardID prefix from tok.
func ShardIDFromLeaseToken(tok uint64) uint32 {
	return uint32((tok & LeaseTokenShardMask) >> LeaseTokenShardShift)
}

// IsVolatileLeaseToken reports whether tok was allocated in the primary-local
// volatile provisional token space (bit 43 set).
func IsVolatileLeaseToken(tok uint64) bool {
	return tok&LeaseTokenVolatileBit != 0
}

// FormatVolatileLeaseToken constructs a volatile provisional lease token with
// the upper shard prefix, bit 43 set, 8-bit termTag, and 35-bit seq.
// Panics if prefix sets any bits in [63:60] (LocalLeaseTokenKindMask), ensuring
// legacy volatile tokens never collide with v2 versioned local tokens.
func FormatVolatileLeaseToken(prefix uint64, termTag uint8, seq uint64) uint64 {
	if prefix&LocalLeaseTokenKindMask != 0 {
		panic("statestore/queue: legacy volatile lease token prefix collides with v2 kind tag bits [63:60]")
	}
	s := seq & LeaseTokenVolatileSeqMask
	if s == 0 {
		s = 1
	}
	return (prefix & LeaseTokenShardMask) |
		LeaseTokenVolatileBit |
		(uint64(termTag) << LeaseTokenTermShift) |
		s
}

// TermTagFromVolatileLeaseToken extracts the 8-bit term tag from a volatile
// lease token.
func TermTagFromVolatileLeaseToken(tok uint64) uint8 {
	return uint8((tok & LeaseTokenTermMask) >> LeaseTokenTermShift)
}

// Versioned partition-local lease token layout (zero physical shardID bits).
//
// The upper 4 bits [63:60] hold an explicit version/kind tag so unversioned
// legacy tokens (tag 0x0, including shard-0 tokens) and uninitialized/corrupt
// all-0xFF buffers (tag 0xF) fail closed:
//
//   - Replicated (tag 0x1):
//     [63:60] 0x1 (LocalLeaseTokenKindReplicated)
//     [59:0]  60-bit non-zero PartitionSeq of the claim mutation (1 .. (1<<60)-1)
//
//   - Volatile provisional (tag 0x2):
//     [63:60] 0x2 (LocalLeaseTokenKindVolatile)
//     [59:52] 8-bit primary term tag (changes on promotion to fence stale ConfirmLease retries)
//     [51:0]  52-bit random-seeded per-term monotonic sequence (1 .. (1<<52)-1)
//
//   - Tags 0x0 and 0x3..0xF are invalid and fail closed everywhere.
const (
	// LocalLeaseTokenKindShift is the bit offset of the 4-bit version/kind tag.
	LocalLeaseTokenKindShift = 60
	// LocalLeaseTokenKindMask selects the upper 4-bit version/kind tag [63:60].
	LocalLeaseTokenKindMask = uint64(0xF) << LocalLeaseTokenKindShift
	// LocalLeaseTokenKindReplicated marks replicated lease tokens keyed by claim PartitionSeq (tag 0x1).
	LocalLeaseTokenKindReplicated = uint64(0x1) << LocalLeaseTokenKindShift
	// LocalLeaseTokenKindVolatile marks primary-local volatile provisional tokens (tag 0x2).
	LocalLeaseTokenKindVolatile = uint64(0x2) << LocalLeaseTokenKindShift

	// LocalLeaseTokenReplicatedSeqMask selects the lower 60-bit PartitionSeq space of a replicated token.
	LocalLeaseTokenReplicatedSeqMask = (uint64(1) << LocalLeaseTokenKindShift) - 1
	// LocalLeaseTokenTermShift is the bit offset of the 8-bit term tag inside a volatile local token.
	LocalLeaseTokenTermShift = 52
	// LocalLeaseTokenTermMask selects bits [59:52] (8-bit term tag) of a volatile local token.
	LocalLeaseTokenTermMask = uint64(0xFF) << LocalLeaseTokenTermShift
	// LocalLeaseTokenVolatileSeqMask selects bits [51:0] (52-bit sequence) of a volatile local token.
	LocalLeaseTokenVolatileSeqMask = (uint64(1) << LocalLeaseTokenTermShift) - 1

	// LogicalLeaseTokenWireSize is the compact fixed 16-byte big-endian wire size of LogicalLeaseToken:
	//   [0..4)  PartitionID    uint32 BE (1 .. MaxLogicalLeasePartitionID)
	//   [4..8)  OwnershipEpoch uint32 BE (1 .. MaxLogicalLeaseOwnershipEpoch)
	//   [8..16) Token          uint64 BE (tagged 0x1 replicated or 0x2 volatile, non-zero payload)
	LogicalLeaseTokenWireSize = 16

	// MaxLogicalLeasePartitionID is the maximum PartitionID representable in
	// the compact 16-byte LogicalLeaseToken wire encoding (uint32).
	MaxLogicalLeasePartitionID partition.PartitionID = math.MaxUint32
	// MaxLogicalLeaseOwnershipEpoch is the maximum OwnershipEpoch representable
	// in the compact 16-byte LogicalLeaseToken wire encoding (uint32).
	MaxLogicalLeaseOwnershipEpoch partition.OwnershipEpoch = math.MaxUint32
)

// FormatLocalReplicatedToken constructs a versioned partition-local replicated
// lease token (tag 0x1) directly from the claim mutation's monotonic
// PartitionSeq. Because PartitionSeq is strictly monotonic per partition across
// failovers and live migrations, replicated tokens are globally unique within
// the partition without any physical shardID prefix.
//
// Fails closed with ErrInvalidLeaseToken (0 allocs) if claimSeq == 0 or
// claimSeq > LocalLeaseTokenReplicatedSeqMask.
func FormatLocalReplicatedToken(claimSeq partition.PartitionSeq) (uint64, error) {
	if claimSeq == 0 || uint64(claimSeq) > LocalLeaseTokenReplicatedSeqMask {
		return 0, ErrInvalidLeaseToken
	}
	return LocalLeaseTokenKindReplicated | uint64(claimSeq), nil
}

// ParseLocalReplicatedToken extracts the claim mutation's PartitionSeq from a
// tag-0x1 replicated partition-local token. Returns (0, false) for volatile
// tokens, tag-0x0 unversioned tokens, tags 0x3..0xF (including all-0xFF), or
// zero-sequence tokens.
func ParseLocalReplicatedToken(tok uint64) (partition.PartitionSeq, bool) {
	if tok&LocalLeaseTokenKindMask != LocalLeaseTokenKindReplicated {
		return 0, false
	}
	seq := tok & LocalLeaseTokenReplicatedSeqMask
	if seq == 0 {
		return 0, false
	}
	return partition.PartitionSeq(seq), true
}

// FormatLocalVolatileToken constructs a versioned partition-local volatile
// provisional token (tag 0x2) with 8-bit termTag in bits [59:52] and 52-bit
// non-zero seq in bits [51:0]. Zero physical shardID bits are embedded.
//
// Fails closed with ErrInvalidLeaseToken (0 allocs) if seq == 0 or
// seq > LocalLeaseTokenVolatileSeqMask.
func FormatLocalVolatileToken(termTag uint8, seq uint64) (uint64, error) {
	if seq == 0 || seq > LocalLeaseTokenVolatileSeqMask {
		return 0, ErrInvalidLeaseToken
	}
	return LocalLeaseTokenKindVolatile |
		(uint64(termTag) << LocalLeaseTokenTermShift) |
		seq, nil
}

// ParseLocalVolatileToken extracts (termTag, seq) from a tag-0x2 volatile
// partition-local token. Returns (0, 0, false) for replicated tokens, tag-0x0
// unversioned tokens, tags 0x3..0xF (including all-0xFF), or zero-sequence tokens.
func ParseLocalVolatileToken(tok uint64) (termTag uint8, seq uint64, ok bool) {
	if tok&LocalLeaseTokenKindMask != LocalLeaseTokenKindVolatile {
		return 0, 0, false
	}
	seq = tok & LocalLeaseTokenVolatileSeqMask
	if seq == 0 {
		return 0, 0, false
	}
	termTag = uint8((tok & LocalLeaseTokenTermMask) >> LocalLeaseTokenTermShift)
	return termTag, seq, true
}

// IsLocalVolatileToken reports whether tok is a valid tag-0x2 partition-local
// volatile provisional token with a non-zero sequence.
func IsLocalVolatileToken(tok uint64) bool {
	return tok&LocalLeaseTokenKindMask == LocalLeaseTokenKindVolatile &&
		tok&LocalLeaseTokenVolatileSeqMask != 0
}

// IsLocalReplicatedToken reports whether tok is a valid tag-0x1 partition-local
// replicated lease token with a non-zero claim PartitionSeq.
func IsLocalReplicatedToken(tok uint64) bool {
	return tok&LocalLeaseTokenKindMask == LocalLeaseTokenKindReplicated &&
		tok&LocalLeaseTokenReplicatedSeqMask != 0
}

// TermTagFromLocalVolatileToken extracts the 8-bit primary term tag from a
// valid tag-0x2 partition-local volatile token (returning 0 if tok is not a
// valid volatile token, including tag-0x2 with zero sequence).
func TermTagFromLocalVolatileToken(tok uint64) uint8 {
	if !IsLocalVolatileToken(tok) {
		return 0
	}
	return uint8((tok & LocalLeaseTokenTermMask) >> LocalLeaseTokenTermShift)
}

// IsValidLocalToken reports whether tok carries a valid version/kind tag
// (0x1 replicated or 0x2 volatile) and a non-zero sequence payload.
func IsValidLocalToken(tok uint64) bool {
	switch tok & LocalLeaseTokenKindMask {
	case LocalLeaseTokenKindReplicated:
		return tok&LocalLeaseTokenReplicatedSeqMask != 0
	case LocalLeaseTokenKindVolatile:
		return tok&LocalLeaseTokenVolatileSeqMask != 0
	default:
		return false
	}
}

// LogicalLeaseToken decouples client-visible lease routing and ownership epoch
// checks from physical replication-group shard IDs. Routing uses PartitionID,
// OwnershipEpoch records the epoch in which the lease was granted ("granted in"
// semantics: granted <= current remains valid across healthy migrations and
// aborts), and Token holds a versioned partition-local token without shardID
// bit-packing.
type LogicalLeaseToken struct {
	PartitionID    partition.PartitionID
	OwnershipEpoch partition.OwnershipEpoch
	Token          uint64 // versioned partition-local token (tag 0x1 replicated PartitionSeq or tag 0x2 volatile termTag+seq)
}

// IsValid reports whether t carries wire-representable non-zero PartitionID
// (1..MaxLogicalLeasePartitionID), non-zero OwnershipEpoch
// (1..MaxLogicalLeaseOwnershipEpoch), and a valid versioned partition-local
// Token (tag 0x1 or 0x2 with non-zero sequence).
func (t LogicalLeaseToken) IsValid() bool {
	if !t.PartitionID.Valid() || t.PartitionID > MaxLogicalLeasePartitionID {
		return false
	}
	if !t.OwnershipEpoch.Valid() || t.OwnershipEpoch > MaxLogicalLeaseOwnershipEpoch {
		return false
	}
	return IsValidLocalToken(t.Token)
}

// Valid is an alias for IsValid.
func (t LogicalLeaseToken) Valid() bool {
	return t.IsValid()
}

// ValidateEpoch validates the lease's issuance epoch against the partition's
// current authoritative OwnershipEpoch via partition.ValidateLeaseEpoch:
//   - granted <= current -> nil (preserves in-flight leases across healthy
//     migrations and post-freeze aborts)
//   - granted > current  -> partition.ErrFutureOwnershipEpoch (lagging server;
//     retryable redirect)
//   - zero or > MaxLogicalLeaseOwnershipEpoch -> partition.ErrInvalidOwnershipEpoch
func (t LogicalLeaseToken) ValidateEpoch(current partition.OwnershipEpoch) error {
	if t.OwnershipEpoch > MaxLogicalLeaseOwnershipEpoch || current > MaxLogicalLeaseOwnershipEpoch {
		return partition.ErrInvalidOwnershipEpoch
	}
	return partition.ValidateLeaseEpoch(t.OwnershipEpoch, current)
}

// ValidateForPartition checks structural validity, partition routing match, and
// lease issuance epoch (granted <= current) with zero allocations.
//
// Security/correctness contract: ValidateForPartition does NOT by itself
// authenticate an arbitrary token. Callers MUST additionally verify that
// (item, t.Token) matches an active entry in the partition's live lease table
// (which migrates atomically with the partition state).
//
// Epoch errors are returned unwrapped from ErrInvalidLease so callers can
// redirect/retry on partition.ErrFutureOwnershipEpoch (lagging node) instead of
// terminating a valid post-cutover lease.
func (t LogicalLeaseToken) ValidateForPartition(wantPart partition.PartitionID, currentEpoch partition.OwnershipEpoch) error {
	if !wantPart.Valid() {
		return errLeaseInvalidPartitionID
	}
	if !t.IsValid() {
		return ErrInvalidLeaseToken
	}
	if t.PartitionID != wantPart {
		return errLeaseWrongPartition
	}
	return t.ValidateEpoch(currentEpoch)
}

// MarshalBinaryTo validates t and writes its compact 16-byte big-endian wire
// representation into dst[:LogicalLeaseTokenWireSize] with zero allocations.
func (t LogicalLeaseToken) MarshalBinaryTo(dst []byte) error {
	if !t.IsValid() {
		return ErrInvalidLeaseToken
	}
	if len(dst) < LogicalLeaseTokenWireSize {
		return partition.ErrShortBuffer
	}
	binary.BigEndian.PutUint32(dst[0:4], uint32(t.PartitionID))
	binary.BigEndian.PutUint32(dst[4:8], uint32(t.OwnershipEpoch))
	binary.BigEndian.PutUint64(dst[8:16], t.Token)
	return nil
}

// EncodeBinary is an alias for MarshalBinaryTo.
func (t LogicalLeaseToken) EncodeBinary(dst []byte) error {
	return t.MarshalBinaryTo(dst)
}

// MarshalBinary validates t and returns its compact 16-byte big-endian wire
// encoding (implements encoding.BinaryMarshaler).
func (t LogicalLeaseToken) MarshalBinary() ([]byte, error) {
	if !t.IsValid() {
		return nil, ErrInvalidLeaseToken
	}
	buf := make([]byte, LogicalLeaseTokenWireSize)
	binary.BigEndian.PutUint32(buf[0:4], uint32(t.PartitionID))
	binary.BigEndian.PutUint32(buf[4:8], uint32(t.OwnershipEpoch))
	binary.BigEndian.PutUint64(buf[8:16], t.Token)
	return buf, nil
}

// UnmarshalBinary decodes and validates a compact 16-byte big-endian
// LogicalLeaseToken (implements encoding.BinaryUnmarshaler) with zero
// allocations. On error, *t is left unchanged. All-0x00 and all-0xFF buffers
// fail closed with ErrInvalidLeaseToken.
func (t *LogicalLeaseToken) UnmarshalBinary(data []byte) error {
	if len(data) < LogicalLeaseTokenWireSize {
		return errLeaseShortBuffer
	}
	if len(data) > LogicalLeaseTokenWireSize {
		return errLeaseOversizedWire
	}
	cand := LogicalLeaseToken{
		PartitionID:    partition.PartitionID(binary.BigEndian.Uint32(data[0:4])),
		OwnershipEpoch: partition.OwnershipEpoch(binary.BigEndian.Uint32(data[4:8])),
		Token:          binary.BigEndian.Uint64(data[8:16]),
	}
	if !cand.IsValid() {
		return ErrInvalidLeaseToken
	}
	*t = cand
	return nil
}

// AppendLogicalLeaseToken validates tok and appends its 16-byte big-endian
// encoding to dst without allocations when dst has at least 16 bytes spare cap.
func AppendLogicalLeaseToken(dst []byte, tok LogicalLeaseToken) ([]byte, error) {
	if !tok.IsValid() {
		return dst, ErrInvalidLeaseToken
	}
	base := len(dst)
	dst = slices.Grow(dst, LogicalLeaseTokenWireSize)
	dst = dst[:base+LogicalLeaseTokenWireSize]
	_ = tok.MarshalBinaryTo(dst[base:])
	return dst, nil
}

// EncodeLogicalLeaseToken validates and encodes tok into a 16-byte big-endian slice.
func EncodeLogicalLeaseToken(tok LogicalLeaseToken) ([]byte, error) {
	return tok.MarshalBinary()
}

// DecodeLogicalLeaseToken decodes and validates a 16-byte big-endian LogicalLeaseToken
// with zero allocations.
func DecodeLogicalLeaseToken(b []byte) (LogicalLeaseToken, error) {
	var tok LogicalLeaseToken
	if err := tok.UnmarshalBinary(b); err != nil {
		return LogicalLeaseToken{}, err
	}
	return tok, nil
}
