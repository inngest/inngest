package queue

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
)

// ErrInvalidLeaseToken is returned when constructing a v2 partition-local lease
// token with a zero or out-of-range sequence (failing closed instead of
// silently truncating or aliasing 0 -> 1).
var ErrInvalidLeaseToken = errors.New("statestore/queue: invalid lease token")

// Legacy v1 shard-ID bit-packed lease token layout (to be retired in Phase 9).
// Keep all v1 constants and helpers intact while mixed-version callers exist;
// new v2 paths must use LogicalLeaseToken and partition-local tokens below.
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

// LeaseTokenPrefixForShard returns the upper 20-bit lease token prefix for shardID.
//
// Legacy v1 shard-ID bit-packing (to be retired in Phase 9).
func LeaseTokenPrefixForShard(shardID uint32) uint64 {
	return (uint64(shardID) & MaxLeaseTokenShardID) << LeaseTokenShardShift
}

// ShardIDFromLeaseToken extracts the 20-bit ShardID prefix from tok.
//
// Legacy v1 shard-ID bit-packing (to be retired in Phase 9).
func ShardIDFromLeaseToken(tok uint64) uint32 {
	return uint32((tok & LeaseTokenShardMask) >> LeaseTokenShardShift)
}

// IsVolatileLeaseToken reports whether tok was allocated in the primary-local
// volatile provisional token space (bit 43 set).
//
// Legacy v1 shard-ID bit-packing (to be retired in Phase 9).
func IsVolatileLeaseToken(tok uint64) bool {
	return tok&LeaseTokenVolatileBit != 0
}

// FormatVolatileLeaseToken constructs a volatile provisional lease token with
// the upper 20-bit shard prefix, bit 43 set, 8-bit termTag, and 35-bit seq.
//
// Legacy v1 shard-ID bit-packing (to be retired in Phase 9).
func FormatVolatileLeaseToken(prefix uint64, termTag uint8, seq uint64) uint64 {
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
//
// Legacy v1 shard-ID bit-packing (to be retired in Phase 9).
func TermTagFromVolatileLeaseToken(tok uint64) uint8 {
	return uint8((tok & LeaseTokenTermMask) >> LeaseTokenTermShift)
}

// v2 partition-local lease token layout (zero physical shardID bits).
//
// Bit 63 partitions primary-local volatile provisional tokens (bit 63 = 1)
// from replicated lease tokens (bit 63 = 0):
//
//   - Replicated (bit 63 = 0):
//     [62:0]  63-bit partition-local monotonic sequence (non-zero)
//
//   - Volatile (bit 63 = 1):
//     [62:55] 8-bit primary term tag (changes on promotion to fence stale ConfirmLease retries)
//     [54:0]  55-bit random-seeded per-term monotonic sequence (non-zero)
const (
	// LocalLeaseTokenVolatileBit marks primary-local volatile provisional tokens (bit 63 = 1).
	LocalLeaseTokenVolatileBit = uint64(1) << 63
	// LocalLeaseTokenReplicatedSeqMask selects the lower 63-bit replicated sequence space.
	LocalLeaseTokenReplicatedSeqMask = LocalLeaseTokenVolatileBit - 1
	// LocalLeaseTokenTermShift is the bit offset of the 8-bit term tag inside a volatile local token.
	LocalLeaseTokenTermShift = 55
	// LocalLeaseTokenTermMask selects bits [62:55] (8-bit term tag) of a volatile local token.
	LocalLeaseTokenTermMask = uint64(0xFF) << LocalLeaseTokenTermShift
	// LocalLeaseTokenVolatileSeqMask selects bits [54:0] (55-bit sequence) of a volatile local token.
	LocalLeaseTokenVolatileSeqMask = (uint64(1) << LocalLeaseTokenTermShift) - 1

	// LogicalLeaseTokenEncodedSize is the fixed little-endian binary size of LogicalLeaseToken.
	LogicalLeaseTokenEncodedSize = 24
)

// FormatLocalVolatileToken constructs a v2 partition-local volatile provisional
// token with bit 63 set, 8-bit termTag in bits [62:55], and 55-bit non-zero seq
// in bits [54:0]. Zero physical shardID bits are embedded.
//
// It fails closed with ErrInvalidLeaseToken if seq == 0 or exceeds the 55-bit
// LocalLeaseTokenVolatileSeqMask (never silently truncating or aliasing 0 -> 1).
func FormatLocalVolatileToken(termTag uint8, seq uint64) (uint64, error) {
	if seq == 0 || seq > LocalLeaseTokenVolatileSeqMask {
		return 0, fmt.Errorf("%w: volatile sequence %d out of range [1, %d]", ErrInvalidLeaseToken, seq, LocalLeaseTokenVolatileSeqMask)
	}
	return LocalLeaseTokenVolatileBit |
		(uint64(termTag) << LocalLeaseTokenTermShift) |
		seq, nil
}

// FormatLocalReplicatedToken constructs a v2 partition-local replicated lease
// token with bit 63 clear and a 63-bit non-zero sequence in bits [62:0].
//
// It fails closed with ErrInvalidLeaseToken if seq == 0 or exceeds the 63-bit
// LocalLeaseTokenReplicatedSeqMask (including any volatile token with bit 63 set).
func FormatLocalReplicatedToken(seq uint64) (uint64, error) {
	if seq == 0 || seq > LocalLeaseTokenReplicatedSeqMask {
		return 0, fmt.Errorf("%w: replicated sequence %d out of range [1, %d]", ErrInvalidLeaseToken, seq, LocalLeaseTokenReplicatedSeqMask)
	}
	return seq, nil
}

// IsLocalVolatileToken reports whether tok is a v2 partition-local volatile
// provisional token (bit 63 set).
func IsLocalVolatileToken(tok uint64) bool {
	return tok&LocalLeaseTokenVolatileBit != 0
}

// TermTagFromLocalVolatileToken extracts the 8-bit primary term tag from a v2
// partition-local volatile token.
func TermTagFromLocalVolatileToken(tok uint64) uint8 {
	return uint8((tok & LocalLeaseTokenTermMask) >> LocalLeaseTokenTermShift)
}

// LogicalLeaseToken decouples client-visible lease routing and ownership
// fencing from physical replication-group shard IDs. Routing uses PartitionID,
// fencing across live partition migration uses OwnershipEpoch, and Token holds
// a partition-local volatile or replicated token without shardID bit-packing.
type LogicalLeaseToken struct {
	PartitionID    partition.PartitionID
	OwnershipEpoch partition.OwnershipEpoch
	Token          uint64 // partition-local token (no shardID bit-packing; volatile bit + termTag + seq OR replicated seq)
}

// Valid reports whether t carries a non-zero PartitionID, a non-zero
// OwnershipEpoch, and a well-formed non-zero partition-local Token sequence.
func (t LogicalLeaseToken) Valid() bool {
	if !t.PartitionID.Valid() || !t.OwnershipEpoch.Valid() {
		return false
	}
	if IsLocalVolatileToken(t.Token) {
		return t.Token&LocalLeaseTokenVolatileSeqMask != 0
	}
	return t.Token != 0
}

// ValidateEpoch verifies that t.OwnershipEpoch matches the partition's current
// authoritative OwnershipEpoch. Stale epochs (got < current) return
// partition.ErrStaleOwnershipEpoch (terminal fencing), while future epochs
// (got > current) return partition.ErrFutureOwnershipEpoch (lagging server;
// retryable redirect).
func (t LogicalLeaseToken) ValidateEpoch(current partition.OwnershipEpoch) error {
	return partition.ValidateOwner(t.OwnershipEpoch, current)
}

// ValidateForPartition verifies that t is structurally valid, targets wantPart,
// and matches currentEpoch. Epoch errors are returned unwrapped from
// ErrInvalidLease so callers can distinguish terminal fencing
// (partition.ErrStaleOwnershipEpoch) from a retryable redirect on a lagging
// server (partition.ErrFutureOwnershipEpoch).
func (t LogicalLeaseToken) ValidateForPartition(wantPart partition.PartitionID, currentEpoch partition.OwnershipEpoch) error {
	if !wantPart.Valid() {
		return fmt.Errorf("%w: %w", ErrInvalidLease, partition.ErrInvalidPartitionID)
	}
	if !t.Valid() {
		return fmt.Errorf("%w: invalid logical lease token", ErrInvalidLease)
	}
	if t.PartitionID != wantPart {
		return fmt.Errorf("%w: %w: got partition %d, want %d", ErrInvalidLease, partition.ErrPartitionMismatch, t.PartitionID, wantPart)
	}
	return t.ValidateEpoch(currentEpoch)
}

// AppendLogicalLeaseToken validates tok and appends its fixed 24-byte
// little-endian encoding (PartitionID || OwnershipEpoch || Token) to dst.
func AppendLogicalLeaseToken(dst []byte, tok LogicalLeaseToken) ([]byte, error) {
	if !tok.Valid() {
		return dst, fmt.Errorf("%w: invalid logical lease token", ErrInvalidLease)
	}
	var buf [LogicalLeaseTokenEncodedSize]byte
	binary.LittleEndian.PutUint64(buf[0:8], uint64(tok.PartitionID))
	binary.LittleEndian.PutUint64(buf[8:16], uint64(tok.OwnershipEpoch))
	binary.LittleEndian.PutUint64(buf[16:24], tok.Token)
	return append(dst, buf[:]...), nil
}

// EncodeLogicalLeaseToken validates and encodes tok into a 24-byte little-endian slice.
func EncodeLogicalLeaseToken(tok LogicalLeaseToken) ([]byte, error) {
	return AppendLogicalLeaseToken(make([]byte, 0, LogicalLeaseTokenEncodedSize), tok)
}

// DecodeLogicalLeaseToken decodes and validates a 24-byte little-endian LogicalLeaseToken.
func DecodeLogicalLeaseToken(b []byte) (LogicalLeaseToken, error) {
	if len(b) != LogicalLeaseTokenEncodedSize {
		return LogicalLeaseToken{}, fmt.Errorf("%w: logical lease token length %d, want %d", ErrInvalidLease, len(b), LogicalLeaseTokenEncodedSize)
	}
	tok := LogicalLeaseToken{
		PartitionID:    partition.PartitionID(binary.LittleEndian.Uint64(b[0:8])),
		OwnershipEpoch: partition.OwnershipEpoch(binary.LittleEndian.Uint64(b[8:16])),
		Token:          binary.LittleEndian.Uint64(b[16:24]),
	}
	if !tok.Valid() {
		return LogicalLeaseToken{}, fmt.Errorf("%w: invalid logical lease token fields", ErrInvalidLease)
	}
	return tok, nil
}

// FromLegacyShardLeaseToken translates a legacy v1 shard-ID bit-packed uint64
// lease token into a LogicalLeaseToken scoped to (partitionID, epoch) for
// Phase 9 mixed-version compatibility.
func FromLegacyShardLeaseToken(legacy uint64, partitionID partition.PartitionID, epoch partition.OwnershipEpoch) (LogicalLeaseToken, error) {
	if !partitionID.Valid() {
		return LogicalLeaseToken{}, fmt.Errorf("%w: %w", ErrInvalidLease, partition.ErrInvalidPartitionID)
	}
	if !epoch.Valid() {
		return LogicalLeaseToken{}, fmt.Errorf("%w: %w", ErrInvalidLease, partition.ErrInvalidOwnershipEpoch)
	}
	var (
		local uint64
		err   error
	)
	if IsVolatileLeaseToken(legacy) {
		seq := legacy & LeaseTokenVolatileSeqMask
		if seq == 0 {
			return LogicalLeaseToken{}, fmt.Errorf("%w: legacy volatile lease token has zero sequence", ErrInvalidLease)
		}
		local, err = FormatLocalVolatileToken(TermTagFromVolatileLeaseToken(legacy), seq)
	} else {
		seq := legacy & LeaseTokenReplicatedSeqMask
		if seq == 0 {
			return LogicalLeaseToken{}, fmt.Errorf("%w: legacy replicated lease token has zero sequence", ErrInvalidLease)
		}
		local, err = FormatLocalReplicatedToken(seq)
	}
	if err != nil {
		return LogicalLeaseToken{}, fmt.Errorf("%w: %w", ErrInvalidLease, err)
	}
	return LogicalLeaseToken{
		PartitionID:    partitionID,
		OwnershipEpoch: epoch,
		Token:          local,
	}, nil
}

// ToLegacyShardLeaseToken translates a LogicalLeaseToken back into a legacy v1
// shard-ID bit-packed uint64 lease token for Phase 9 mixed-version compatibility.
// It fails closed without truncating if shardID exceeds 20 bits or if the
// partition-local sequence exceeds the narrower legacy v1 bit-width (35-bit
// volatile or 43-bit replicated).
func ToLegacyShardLeaseToken(tok LogicalLeaseToken, shardID uint32) (uint64, error) {
	if !tok.Valid() {
		return 0, fmt.Errorf("%w: invalid logical lease token", ErrInvalidLease)
	}
	if uint64(shardID) > MaxLeaseTokenShardID {
		return 0, fmt.Errorf("%w: shard ID %d exceeds legacy 20-bit max %d", ErrInvalidLease, shardID, MaxLeaseTokenShardID)
	}
	prefix := LeaseTokenPrefixForShard(shardID)
	if IsLocalVolatileToken(tok.Token) {
		seq := tok.Token & LocalLeaseTokenVolatileSeqMask
		if seq > LeaseTokenVolatileSeqMask {
			return 0, fmt.Errorf("%w: volatile sequence %d exceeds legacy 35-bit max", ErrInvalidLease, seq)
		}
		return FormatVolatileLeaseToken(prefix, TermTagFromLocalVolatileToken(tok.Token), seq), nil
	}
	seq := tok.Token & LocalLeaseTokenReplicatedSeqMask
	if seq > LeaseTokenReplicatedSeqMask {
		return 0, fmt.Errorf("%w: replicated sequence %d exceeds legacy 43-bit max", ErrInvalidLease, seq)
	}
	return prefix | seq, nil
}
