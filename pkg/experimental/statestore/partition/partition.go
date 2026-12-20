// Package partition defines logical partition identity, monotonic per-partition
// sequence numbers, ownership fencing epochs, and the WAL mutation envelope
// used to decouple logical state versions from physical WAL group LSNs.
package partition

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
)

// PartitionID is the stable logical ownership and routing identity of a
// partition. It survives live migration across physical replication groups.
// Zero is reserved as unset/invalid.
type PartitionID uint64

// Valid reports whether id is a valid non-zero partition identifier.
func (id PartitionID) Valid() bool {
	return id != 0
}

// PartitionSeq is the strictly monotonic logical mutation sequence number
// within a partition (KV versions, queue EnqueueSeq/MutSeq/ExpectedMutSeq,
// cancel tombstones, payload supersession). It continues monotonically across
// live partition migration even when the underlying physical GroupLSN resets.
// Zero represents the empty state prior to any mutation.
type PartitionSeq uint64

// Valid reports whether seq is a valid assigned non-zero sequence number.
func (seq PartitionSeq) Valid() bool {
	return seq != 0
}

// OwnershipEpoch is the strictly monotonically increasing fencing epoch for a
// partition. Every migration cutover or post-freeze abort increments the epoch
// so stale primaries, clients, and leases are rejected. Zero is invalid.
type OwnershipEpoch uint64

// Valid reports whether epoch is a valid non-zero ownership epoch.
func (epoch OwnershipEpoch) Valid() bool {
	return epoch != 0
}

// GroupLSN is the physical PacificA replication and WAL durability sequence
// number within a replication group. Unlike PartitionSeq, GroupLSN resets to
// the destination group's LSN space when a partition migrates.
type GroupLSN uint64

// Valid reports whether lsn is a valid non-zero physical WAL LSN.
func (lsn GroupLSN) Valid() bool {
	return lsn != 0
}

var (
	// ErrInvalidPartitionID is returned when a PartitionID is zero.
	ErrInvalidPartitionID = errors.New("statestore/partition: invalid partition ID")
	// ErrInvalidOwnershipEpoch is returned when an OwnershipEpoch is zero.
	ErrInvalidOwnershipEpoch = errors.New("statestore/partition: invalid ownership epoch")
	// ErrInvalidPartitionSeq is returned when a PartitionSeq is zero where an assigned sequence is required.
	ErrInvalidPartitionSeq = errors.New("statestore/partition: invalid partition sequence")
	// ErrInvalidBatchCount is returned when a MutationEnvelope or Sequencer batch count is zero.
	ErrInvalidBatchCount = errors.New("statestore/partition: batch count must be >= 1")
	// ErrPartitionSeqOverflow is returned when assigning or validating a sequence range overflows uint64.
	ErrPartitionSeqOverflow = errors.New("statestore/partition: partition sequence overflow")
	// ErrBatchIndexOutOfRange is returned when SeqAt requests an index >= BatchCount.
	ErrBatchIndexOutOfRange = errors.New("statestore/partition: batch index out of range")
	// ErrOwnershipEpochMismatch is the umbrella sentinel returned whenever two valid OwnershipEpochs differ.
	ErrOwnershipEpochMismatch = errors.New("statestore/partition: ownership epoch mismatch")
	// ErrStaleOwnershipEpoch is returned when an observed OwnershipEpoch is strictly less than the authoritative owner epoch (terminal fencing).
	ErrStaleOwnershipEpoch = errors.New("statestore/partition: stale ownership epoch")
	// ErrFutureOwnershipEpoch is returned when an observed OwnershipEpoch is strictly greater than the local server's epoch (lagging server; retryable redirect).
	ErrFutureOwnershipEpoch = errors.New("statestore/partition: future ownership epoch")
	// ErrPartitionMismatch is returned when an operation or lease targets a different PartitionID than the local partition.
	ErrPartitionMismatch = errors.New("statestore/partition: partition ID mismatch")
	// ErrNonMonotonicPartitionSeq is returned when a next PartitionSeq is not strictly greater than the previous sequence.
	ErrNonMonotonicPartitionSeq = errors.New("statestore/partition: non-monotonic partition sequence")
	// ErrInvalidEnvelope is returned when an encoded MutationEnvelope fails framing, magic, version, or bounds validation.
	ErrInvalidEnvelope = errors.New("statestore/partition: invalid mutation envelope")
)

// ValidateOwner verifies that got and want are valid non-zero epochs and match
// exactly. Directional sentinels distinguish terminal stale fencing (got < want
// -> ErrStaleOwnershipEpoch) from a lagging local server observing a newer
// post-cutover epoch (got > want -> ErrFutureOwnershipEpoch). Both wrap
// ErrOwnershipEpochMismatch.
func ValidateOwner(got, want OwnershipEpoch) error {
	if !want.Valid() {
		return fmt.Errorf("%w: expected epoch is 0", ErrInvalidOwnershipEpoch)
	}
	if !got.Valid() {
		return fmt.Errorf("%w: got epoch 0, want %d", ErrInvalidOwnershipEpoch, want)
	}
	if got < want {
		return fmt.Errorf("%w: %w: got epoch %d < want %d", ErrOwnershipEpochMismatch, ErrStaleOwnershipEpoch, got, want)
	}
	if got > want {
		return fmt.Errorf("%w: %w: got epoch %d > want %d", ErrOwnershipEpochMismatch, ErrFutureOwnershipEpoch, got, want)
	}
	return nil
}

// ValidateNextSeq verifies that next is strictly greater than prev.
// prev may be 0 before the first mutation on a partition; next must always be > prev (and thus >= 1).
func ValidateNextSeq(prev, next PartitionSeq) error {
	if next <= prev {
		return fmt.Errorf("%w: next seq %d <= prev seq %d", ErrNonMonotonicPartitionSeq, next, prev)
	}
	return nil
}

// MutationEnvelope wraps an engine-specific MutationBatch with its logical
// partition identity, fencing epoch, and deterministic intra-batch sequence
// range [FirstSeq, FirstSeq+BatchCount-1].
type MutationEnvelope struct {
	GroupLSN       GroupLSN       // physical WAL LSN (stamped on WAL append/decode, not duplicated inside payload)
	PartitionID    PartitionID    // stable logical partition identity
	OwnershipEpoch OwnershipEpoch // fencing epoch of the authoritative owner
	FirstSeq       PartitionSeq   // first intra-batch logical PartitionSeq
	BatchCount     uint32         // number of logical mutations in batch (>= 1; occupies [FirstSeq, FirstSeq+BatchCount-1])
	Payload        []byte         // engine-specific encoded MutationBatch
}

// Validate checks that all logical envelope invariants hold: non-zero IDs,
// non-zero epoch, non-zero FirstSeq, BatchCount >= 1, and no uint64 overflow
// across [FirstSeq, FirstSeq+BatchCount-1].
func (e MutationEnvelope) Validate() error {
	if !e.PartitionID.Valid() {
		return ErrInvalidPartitionID
	}
	if !e.OwnershipEpoch.Valid() {
		return ErrInvalidOwnershipEpoch
	}
	if !e.FirstSeq.Valid() {
		return ErrInvalidPartitionSeq
	}
	if e.BatchCount == 0 {
		return ErrInvalidBatchCount
	}
	if uint64(e.BatchCount-1) > math.MaxUint64-uint64(e.FirstSeq) {
		return fmt.Errorf("%w: first=%d count=%d", ErrPartitionSeqOverflow, e.FirstSeq, e.BatchCount)
	}
	return nil
}

// LastSeq returns the inclusive final PartitionSeq assigned to the batch:
// FirstSeq + BatchCount - 1.
func (e MutationEnvelope) LastSeq() (PartitionSeq, error) {
	if !e.FirstSeq.Valid() {
		return 0, ErrInvalidPartitionSeq
	}
	if e.BatchCount == 0 {
		return 0, ErrInvalidBatchCount
	}
	delta := uint64(e.BatchCount - 1)
	if delta > math.MaxUint64-uint64(e.FirstSeq) {
		return 0, fmt.Errorf("%w: first=%d count=%d", ErrPartitionSeqOverflow, e.FirstSeq, e.BatchCount)
	}
	return e.FirstSeq + PartitionSeq(delta), nil
}

// SeqAt returns the deterministic PartitionSeq for the mutation at 0-based
// index within the batch (FirstSeq + index).
func (e MutationEnvelope) SeqAt(index uint32) (PartitionSeq, error) {
	if _, err := e.LastSeq(); err != nil {
		return 0, err
	}
	if index >= e.BatchCount {
		return 0, fmt.Errorf("%w: index %d >= batch count %d", ErrBatchIndexOutOfRange, index, e.BatchCount)
	}
	return e.FirstSeq + PartitionSeq(index), nil
}

// Sequencer assigns strictly monotonic, contiguous intra-batch PartitionSeq
// ranges for a single partition. The zero value starts at sequence 0 (so the
// first NextRange call starts at 1).
//
// Sequencer is not concurrency-safe; callers synchronize access under the
// partition's staging/apply lock.
type Sequencer struct {
	last PartitionSeq
}

// NewSequencer constructs a Sequencer initialized to initialLast.
func NewSequencer(initialLast PartitionSeq) *Sequencer {
	return &Sequencer{last: initialLast}
}

// Last returns the highest PartitionSeq assigned or observed via AdvanceFloor.
func (s *Sequencer) Last() PartitionSeq {
	return s.last
}

// NextRange reserves count contiguous PartitionSeq values [first, first+count-1]
// and advances the sequencer's watermark to first+count-1. On error (zero count
// or uint64 overflow), the sequencer state is left unchanged.
func (s *Sequencer) NextRange(count uint32) (first PartitionSeq, err error) {
	if count == 0 {
		return 0, ErrInvalidBatchCount
	}
	if uint64(count) > math.MaxUint64-uint64(s.last) {
		return 0, fmt.Errorf("%w: last=%d count=%d", ErrPartitionSeqOverflow, s.last, count)
	}
	first = s.last + 1
	s.last += PartitionSeq(count)
	return first, nil
}

// AdvanceFloor raises the sequencer's watermark to at least seq. It never
// regresses when seq <= s.last. Callers use this during WAL recovery, snapshot
// install, and migration cutover so subsequent mutations continue monotonically.
func (s *Sequencer) AdvanceFloor(seq PartitionSeq) {
	if seq > s.last {
		s.last = seq
	}
}

// Binary layout of an encoded MutationEnvelope (GroupLSN is intentionally
// omitted because it is carried by the enclosing WAL Record.LSN):
//
//	[0..4)    Magic          [4]byte ("PENV")
//	[4..5)    Version        uint8   (EnvelopeVersion = 1)
//	[5..8)    Reserved       [3]byte (must be zero; fails closed if non-zero)
//	[8..16)   PartitionID    uint64 LE
//	[16..24)  OwnershipEpoch uint64 LE
//	[24..32)  FirstSeq       uint64 LE
//	[32..36)  BatchCount     uint32 LE
//	[36..40)  PayloadLen     uint32 LE
//	[40..40+PayloadLen)      Payload
const (
	// EnvelopeHeaderSize is the fixed binary header size of an encoded MutationEnvelope.
	EnvelopeHeaderSize = 40
	// EnvelopeVersion is the current binary format version for MutationEnvelope.
	EnvelopeVersion uint8 = 1
)

var envelopeMagic = [4]byte{'P', 'E', 'N', 'V'}

// AppendEnvelope validates env and appends its binary encoding to dst without
// extra allocations when dst has sufficient capacity. GroupLSN is not written
// into the encoded bytes.
func AppendEnvelope(dst []byte, env MutationEnvelope) ([]byte, error) {
	if err := env.Validate(); err != nil {
		return dst, fmt.Errorf("%w: %w", ErrInvalidEnvelope, err)
	}
	if uint64(len(env.Payload)) > math.MaxUint32 || len(env.Payload) > math.MaxInt-EnvelopeHeaderSize {
		return dst, fmt.Errorf("%w: payload length %d exceeds maximum", ErrInvalidEnvelope, len(env.Payload))
	}

	var hdr [EnvelopeHeaderSize]byte
	copy(hdr[0:4], envelopeMagic[:])
	hdr[4] = EnvelopeVersion
	// hdr[5:8] reserved zero
	binary.LittleEndian.PutUint64(hdr[8:16], uint64(env.PartitionID))
	binary.LittleEndian.PutUint64(hdr[16:24], uint64(env.OwnershipEpoch))
	binary.LittleEndian.PutUint64(hdr[24:32], uint64(env.FirstSeq))
	binary.LittleEndian.PutUint32(hdr[32:36], env.BatchCount)
	binary.LittleEndian.PutUint32(hdr[36:40], uint32(len(env.Payload)))

	dst = slices.Grow(dst, EnvelopeHeaderSize+len(env.Payload))
	dst = append(dst, hdr[:]...)
	dst = append(dst, env.Payload...)
	return dst, nil
}

// EncodeEnvelope validates and encodes env into a newly allocated byte slice.
func EncodeEnvelope(env MutationEnvelope) ([]byte, error) {
	if err := env.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidEnvelope, err)
	}
	if uint64(len(env.Payload)) > math.MaxUint32 || len(env.Payload) > math.MaxInt-EnvelopeHeaderSize {
		return nil, fmt.Errorf("%w: payload length %d exceeds maximum", ErrInvalidEnvelope, len(env.Payload))
	}
	buf := make([]byte, 0, EnvelopeHeaderSize+len(env.Payload))
	return AppendEnvelope(buf, env)
}

// DecodeEnvelope parses and validates an encoded MutationEnvelope.
//
// When zeroCopy is true and the payload is non-empty, env.Payload aliases raw
// via a 3-index slice (cap == len) so callers cannot overwrite adjacent backing
// bytes via append. The caller must not retain env.Payload past the lifetime of
// raw. When zeroCopy is false, env.Payload is copied into an owned slice.
//
// GroupLSN is returned as 0; callers decoding from a WAL Record stamp GroupLSN
// from Record.LSN.
func DecodeEnvelope(raw []byte, zeroCopy bool) (MutationEnvelope, error) {
	if len(raw) < EnvelopeHeaderSize {
		return MutationEnvelope{}, fmt.Errorf("%w: truncated header length %d, want at least %d", ErrInvalidEnvelope, len(raw), EnvelopeHeaderSize)
	}
	if raw[0] != envelopeMagic[0] || raw[1] != envelopeMagic[1] || raw[2] != envelopeMagic[2] || raw[3] != envelopeMagic[3] {
		return MutationEnvelope{}, fmt.Errorf("%w: bad magic %q", ErrInvalidEnvelope, raw[0:4])
	}
	if raw[4] != EnvelopeVersion {
		return MutationEnvelope{}, fmt.Errorf("%w: unsupported version %d", ErrInvalidEnvelope, raw[4])
	}
	if raw[5] != 0 || raw[6] != 0 || raw[7] != 0 {
		return MutationEnvelope{}, fmt.Errorf("%w: non-zero reserved header bytes", ErrInvalidEnvelope)
	}

	payloadLen := binary.LittleEndian.Uint32(raw[36:40])
	avail := uint64(len(raw) - EnvelopeHeaderSize)
	if uint64(payloadLen) != avail {
		return MutationEnvelope{}, fmt.Errorf("%w: payload length mismatch: header=%d actual=%d", ErrInvalidEnvelope, payloadLen, avail)
	}

	env := MutationEnvelope{
		PartitionID:    PartitionID(binary.LittleEndian.Uint64(raw[8:16])),
		OwnershipEpoch: OwnershipEpoch(binary.LittleEndian.Uint64(raw[16:24])),
		FirstSeq:       PartitionSeq(binary.LittleEndian.Uint64(raw[24:32])),
		BatchCount:     binary.LittleEndian.Uint32(raw[32:36]),
	}
	if err := env.Validate(); err != nil {
		return MutationEnvelope{}, fmt.Errorf("%w: %w", ErrInvalidEnvelope, err)
	}

	if payloadLen > 0 {
		end := EnvelopeHeaderSize + int(payloadLen)
		if zeroCopy {
			// Full 3-index slice caps capacity to payloadLen so callers cannot
			// corrupt trailing bytes in raw's backing array via append.
			env.Payload = raw[EnvelopeHeaderSize:end:end]
		} else {
			payload := make([]byte, int(payloadLen))
			copy(payload, raw[EnvelopeHeaderSize:end])
			env.Payload = payload
		}
	}
	return env, nil
}
