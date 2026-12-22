// Package partition defines logical partition identity, monotonic per-partition
// sequence numbers, ownership fencing epochs, and the WAL mutation envelope
// used to decouple logical state versions from physical WAL group LSNs.
package partition

import (
	"encoding/binary"
	"errors"
	"math"
	"slices"
)

// PartitionID is the stable logical ownership and routing identity of a
// partition. It survives live migration across physical replication groups.
// Zero is reserved as unset/invalid. Control-plane IDs are assigned
// sequentially from 1; compact queue lease tokens encode PartitionID within
// uint32 wire bounds (1..math.MaxUint32).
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
// so stale primaries and writers are fenced. Zero is invalid. Epochs are
// assigned sequentially from 1; compact queue lease tokens encode
// OwnershipEpoch within uint32 wire bounds (1..math.MaxUint32).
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

type wrappedSentinel struct {
	msg    string
	parent error
}

func (e *wrappedSentinel) Error() string { return e.msg }
func (e *wrappedSentinel) Unwrap() error { return e.parent }

type pairSentinel struct {
	msg  string
	errs [2]error
}

func (e *pairSentinel) Error() string   { return e.msg }
func (e *pairSentinel) Unwrap() []error { return e.errs[:] }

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
	ErrStaleOwnershipEpoch error = &wrappedSentinel{
		msg:    "statestore/partition: stale ownership epoch",
		parent: ErrOwnershipEpochMismatch,
	}
	// ErrFutureOwnershipEpoch is returned when an observed OwnershipEpoch is strictly greater than the local server's epoch (lagging server; retryable redirect).
	ErrFutureOwnershipEpoch error = &wrappedSentinel{
		msg:    "statestore/partition: future ownership epoch",
		parent: ErrOwnershipEpochMismatch,
	}
	// ErrWrongPartition is returned when an operation or lease targets a different PartitionID than the local partition.
	ErrWrongPartition = errors.New("statestore/partition: wrong partition ID")
	// ErrPartitionMismatch is an alias for ErrWrongPartition.
	ErrPartitionMismatch = ErrWrongPartition
	// ErrNonMonotonicSeq is returned when a next PartitionSeq is not strictly greater than the previous sequence.
	ErrNonMonotonicSeq = errors.New("statestore/partition: non-monotonic partition sequence")
	// ErrNonMonotonicPartitionSeq is an alias for ErrNonMonotonicSeq.
	ErrNonMonotonicPartitionSeq = ErrNonMonotonicSeq
	// ErrNonContiguousSeq is returned when a next PartitionSeq is not strictly prev + 1.
	ErrNonContiguousSeq = errors.New("statestore/partition: non-contiguous partition sequence")
	// ErrShortBuffer is returned when a destination or source buffer is too small for the envelope header.
	ErrShortBuffer = errors.New("statestore/partition: short buffer")
	// ErrInvalidEnvelope is returned when an encoded MutationEnvelope fails version, bounds, or field validation.
	ErrInvalidEnvelope = errors.New("statestore/partition: invalid mutation envelope")
	// ErrUnsupportedEnvelopeVersion is returned when an encoded MutationEnvelope carries an unsupported format version.
	ErrUnsupportedEnvelopeVersion error = &wrappedSentinel{
		msg:    "statestore/partition: unsupported envelope version",
		parent: ErrInvalidEnvelope,
	}
	// ErrPayloadTooLarge is returned when an envelope payload exceeds uint32 or buffer bounds.
	ErrPayloadTooLarge error = &wrappedSentinel{
		msg:    "statestore/partition: envelope payload too large",
		parent: ErrInvalidEnvelope,
	}

	// Preallocated composite sentinels keep all hot rejection paths zero-alloc
	// while preserving errors.Is matching against both ErrInvalidEnvelope and
	// the underlying cause sentinel.
	errEnvShortBuffer error = &pairSentinel{
		msg:  "statestore/partition: invalid mutation envelope: short buffer",
		errs: [2]error{ErrInvalidEnvelope, ErrShortBuffer},
	}
	errEnvInvalidPartitionID error = &pairSentinel{
		msg:  "statestore/partition: invalid mutation envelope: invalid partition ID",
		errs: [2]error{ErrInvalidEnvelope, ErrInvalidPartitionID},
	}
	errEnvInvalidOwnershipEpoch error = &pairSentinel{
		msg:  "statestore/partition: invalid mutation envelope: invalid ownership epoch",
		errs: [2]error{ErrInvalidEnvelope, ErrInvalidOwnershipEpoch},
	}
	errEnvInvalidPartitionSeq error = &pairSentinel{
		msg:  "statestore/partition: invalid mutation envelope: invalid partition sequence",
		errs: [2]error{ErrInvalidEnvelope, ErrInvalidPartitionSeq},
	}
	errEnvInvalidBatchCount error = &pairSentinel{
		msg:  "statestore/partition: invalid mutation envelope: batch count must be >= 1",
		errs: [2]error{ErrInvalidEnvelope, ErrInvalidBatchCount},
	}
	errEnvPartitionSeqOverflow error = &pairSentinel{
		msg:  "statestore/partition: invalid mutation envelope: partition sequence overflow",
		errs: [2]error{ErrInvalidEnvelope, ErrPartitionSeqOverflow},
	}
)

func wrapEnvelopeErr(err error) error {
	switch err {
	case ErrInvalidPartitionID:
		return errEnvInvalidPartitionID
	case ErrInvalidOwnershipEpoch:
		return errEnvInvalidOwnershipEpoch
	case ErrInvalidPartitionSeq:
		return errEnvInvalidPartitionSeq
	case ErrInvalidBatchCount:
		return errEnvInvalidBatchCount
	case ErrPartitionSeqOverflow:
		return errEnvPartitionSeqOverflow
	default:
		return ErrInvalidEnvelope
	}
}

// ValidateOwner verifies strict owner/write fencing: got and want must be valid
// non-zero epochs and match exactly. Directional sentinels distinguish terminal
// stale fencing (got < want -> ErrStaleOwnershipEpoch) from a lagging local
// server observing a newer post-cutover epoch (got > want -> ErrFutureOwnershipEpoch).
// Both wrap ErrOwnershipEpochMismatch and allocate nothing.
func ValidateOwner(got, want OwnershipEpoch) error {
	if !want.Valid() || !got.Valid() {
		return ErrInvalidOwnershipEpoch
	}
	if got < want {
		return ErrStaleOwnershipEpoch
	}
	if got > want {
		return ErrFutureOwnershipEpoch
	}
	return nil
}

// ValidateLeaseEpoch validates a lease's issuance epoch against the partition's
// current authoritative OwnershipEpoch.
//
// Unlike ValidateOwner (strict equality for writes), leases granted in an
// earlier epoch remain valid after healthy partition migration or abort
// (granted <= current -> nil), because the durable freeze prevents mutations on
// the old owner and the destination verifies (item, token) against the migrated
// live lease table. A lease minted in a newer epoch than this node has observed
// (granted > current) returns ErrFutureOwnershipEpoch (retryable redirect).
func ValidateLeaseEpoch(granted, current OwnershipEpoch) error {
	if !current.Valid() || !granted.Valid() {
		return ErrInvalidOwnershipEpoch
	}
	if granted > current {
		return ErrFutureOwnershipEpoch
	}
	return nil
}

// ValidateNextSeq verifies that next is strictly greater than prev.
// prev may be 0 before the first mutation on a partition; next must always be > prev (and thus >= 1).
func ValidateNextSeq(prev, next PartitionSeq) error {
	if next <= prev {
		return ErrNonMonotonicSeq
	}
	return nil
}

// ValidateContiguousNextSeq verifies that next == prev + 1 without uint64
// wraparound. Callers streaming migration tails or applying ordered partition
// batches use this where any sequence gap must fail closed.
func ValidateContiguousNextSeq(prev, next PartitionSeq) error {
	if prev == math.MaxUint64 {
		return ErrPartitionSeqOverflow
	}
	if next != prev+1 {
		return ErrNonContiguousSeq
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
		return ErrPartitionSeqOverflow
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
		return 0, ErrPartitionSeqOverflow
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
		return 0, ErrBatchIndexOutOfRange
	}
	return e.FirstSeq + PartitionSeq(index), nil
}

// Sequencer assigns strictly monotonic, contiguous intra-batch PartitionSeq
// ranges for a single partition. The zero value starts at sequence 0 (so the
// first NextRange call starts at 1).
//
// Commit-uniqueness contract: assigned PartitionSeq values are unique ONLY once
// committed. Uncommitted NextRange reservations do not roll back automatically
// and may be reissued by a newly promoted primary after failover or WAL
// truncation; callers must invoke Reset(committed) on WAL truncation or
// failover fencing to rewind uncommitted reservations back to the committed
// watermark.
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

// Last returns the highest PartitionSeq assigned or observed via AdvanceFloor/Reset.
func (s *Sequencer) Last() PartitionSeq {
	return s.last
}

// NextRange reserves count contiguous PartitionSeq values [first, first+count-1]
// and advances the sequencer's watermark to first+count-1. On error (zero count
// or uint64 overflow), the sequencer state is left unchanged.
//
// Reservations are unique only once committed: if a staged batch fails to commit
// or is truncated on failover, the caller must call Reset(committed) so the
// sequence space rewinds cleanly without leaving uncommitted gaps.
func (s *Sequencer) NextRange(count uint32) (first PartitionSeq, err error) {
	if count == 0 {
		return 0, ErrInvalidBatchCount
	}
	if uint64(count) > math.MaxUint64-uint64(s.last) {
		return 0, ErrPartitionSeqOverflow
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

// Reset sets the sequencer's watermark to committed. Callers invoke Reset on
// WAL truncation or failover fencing to rewind uncommitted NextRange
// reservations back to the durable committed watermark.
func (s *Sequencer) Reset(committed PartitionSeq) {
	s.last = committed
}

// Compact 29-byte binary layout of an encoded MutationEnvelope (fields already
// carried by wal.Record — RecordType, Record.LSN, Record.PayloadLen — are
// intentionally not duplicated):
//
//	[0]       Version        uint8  (EnvelopeVersion = 1)
//	[1..9)    PartitionID    uint64 BE
//	[9..17)   OwnershipEpoch uint64 BE
//	[17..25)  FirstSeq       uint64 BE
//	[25..29)  BatchCount     uint32 BE
//	[29..]    Payload        []byte (length = len(raw) - EnvelopeHeaderSize)
const (
	// EnvelopeHeaderSize is the fixed 29-byte binary header size of an encoded MutationEnvelope.
	EnvelopeHeaderSize = 29
	// EnvelopeVersion is the current binary format version for MutationEnvelope.
	EnvelopeVersion uint8 = 1
)

// PutEnvelopeHeader validates env and writes the compact 29-byte big-endian
// header into dst[:EnvelopeHeaderSize] without allocating. Engines can reserve
// EnvelopeHeaderSize bytes at the start of their encode buffer, serialize the
// mutation payload into dst[EnvelopeHeaderSize:], and stamp the header in place.
func PutEnvelopeHeader(dst []byte, env MutationEnvelope) error {
	if err := env.Validate(); err != nil {
		return wrapEnvelopeErr(err)
	}
	if len(dst) < EnvelopeHeaderSize {
		return ErrShortBuffer
	}
	dst[0] = EnvelopeVersion
	binary.BigEndian.PutUint64(dst[1:9], uint64(env.PartitionID))
	binary.BigEndian.PutUint64(dst[9:17], uint64(env.OwnershipEpoch))
	binary.BigEndian.PutUint64(dst[17:25], uint64(env.FirstSeq))
	binary.BigEndian.PutUint32(dst[25:29], env.BatchCount)
	return nil
}

// AppendEnvelope validates env and appends its binary encoding to dst without
// extra allocations when dst has sufficient capacity. GroupLSN is not written
// into the encoded bytes.
//
// AppendEnvelope is safe even when env.Payload aliases dst's backing array
// (e.g. AppendEnvelope(raw[:0], env) where env.Payload aliases raw): it grows
// dst once, moves env.Payload into dst[base+EnvelopeHeaderSize:total] first via
// overlap-safe copy, and writes the 29-byte header into dst[base:base+EnvelopeHeaderSize].
func AppendEnvelope(dst []byte, env MutationEnvelope) ([]byte, error) {
	if err := env.Validate(); err != nil {
		return dst, wrapEnvelopeErr(err)
	}
	payloadLen := len(env.Payload)
	if uint64(payloadLen) > math.MaxUint32 || payloadLen > math.MaxInt-EnvelopeHeaderSize {
		return dst, ErrPayloadTooLarge
	}
	base := len(dst)
	needed := EnvelopeHeaderSize + payloadLen
	if base > math.MaxInt-needed {
		return dst, ErrPayloadTooLarge
	}
	total := base + needed

	dst = slices.Grow(dst, needed)
	dst = dst[:total]
	// Copy payload BEFORE writing the header so overlapping dst/env.Payload
	// slices (such as AppendEnvelope(raw[:0], env)) are never corrupted.
	copy(dst[base+EnvelopeHeaderSize:total], env.Payload)
	dst[base] = EnvelopeVersion
	binary.BigEndian.PutUint64(dst[base+1:base+9], uint64(env.PartitionID))
	binary.BigEndian.PutUint64(dst[base+9:base+17], uint64(env.OwnershipEpoch))
	binary.BigEndian.PutUint64(dst[base+17:base+25], uint64(env.FirstSeq))
	binary.BigEndian.PutUint32(dst[base+25:base+29], env.BatchCount)
	return dst, nil
}

// EncodeEnvelope validates and encodes env into a newly allocated byte slice.
func EncodeEnvelope(env MutationEnvelope) ([]byte, error) {
	if err := env.Validate(); err != nil {
		return nil, wrapEnvelopeErr(err)
	}
	if uint64(len(env.Payload)) > math.MaxUint32 || len(env.Payload) > math.MaxInt-EnvelopeHeaderSize {
		return nil, ErrPayloadTooLarge
	}
	buf := make([]byte, 0, EnvelopeHeaderSize+len(env.Payload))
	return AppendEnvelope(buf, env)
}

// PatchEnvelopeFirstSeq validates raw's header and firstSeq (including
// firstSeq + BatchCount - 1 uint64 overflow) and overwrites the encoded
// FirstSeq field in raw[17:25] in place without allocating. On error, raw is
// left unmodified.
//
// Callers may pre-encode an envelope off-lock with a placeholder FirstSeq (for
// example FirstSeq: 1) and stamp the assigned sequence under the staging lock
// before handing raw to WAL/replication. Callers must never call
// PatchEnvelopeFirstSeq on a slice that has already been published to WAL,
// replication, or any concurrent reader.
func PatchEnvelopeFirstSeq(raw []byte, firstSeq PartitionSeq) error {
	if len(raw) < EnvelopeHeaderSize {
		return errEnvShortBuffer
	}
	if raw[0] != EnvelopeVersion {
		return ErrUnsupportedEnvelopeVersion
	}
	if binary.BigEndian.Uint64(raw[1:9]) == 0 {
		return errEnvInvalidPartitionID
	}
	if binary.BigEndian.Uint64(raw[9:17]) == 0 {
		return errEnvInvalidOwnershipEpoch
	}
	if !firstSeq.Valid() {
		return errEnvInvalidPartitionSeq
	}
	batchCount := binary.BigEndian.Uint32(raw[25:29])
	if batchCount == 0 {
		return errEnvInvalidBatchCount
	}
	if uint64(batchCount-1) > math.MaxUint64-uint64(firstSeq) {
		return errEnvPartitionSeqOverflow
	}
	binary.BigEndian.PutUint64(raw[17:25], uint64(firstSeq))
	return nil
}

// DecodeEnvelopeHeader parses and validates the compact 29-byte header at the
// start of raw without inspecting or slicing the payload body. It allocates
// nothing on either success or error.
func DecodeEnvelopeHeader(raw []byte) (MutationEnvelope, error) {
	if len(raw) < EnvelopeHeaderSize {
		return MutationEnvelope{}, errEnvShortBuffer
	}
	if raw[0] != EnvelopeVersion {
		return MutationEnvelope{}, ErrUnsupportedEnvelopeVersion
	}
	env := MutationEnvelope{
		PartitionID:    PartitionID(binary.BigEndian.Uint64(raw[1:9])),
		OwnershipEpoch: OwnershipEpoch(binary.BigEndian.Uint64(raw[9:17])),
		FirstSeq:       PartitionSeq(binary.BigEndian.Uint64(raw[17:25])),
		BatchCount:     binary.BigEndian.Uint32(raw[25:29]),
	}
	if err := env.Validate(); err != nil {
		return MutationEnvelope{}, wrapEnvelopeErr(err)
	}
	return env, nil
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
	env, err := DecodeEnvelopeHeader(raw)
	if err != nil {
		return MutationEnvelope{}, err
	}
	payloadLen := len(raw) - EnvelopeHeaderSize
	if uint64(payloadLen) > math.MaxUint32 {
		return MutationEnvelope{}, ErrPayloadTooLarge
	}
	if payloadLen > 0 {
		if zeroCopy {
			// Full 3-index slice caps capacity to payloadLen so callers cannot
			// corrupt trailing bytes in raw's backing array via append.
			end := len(raw)
			env.Payload = raw[EnvelopeHeaderSize:end:end]
		} else {
			payload := make([]byte, payloadLen)
			copy(payload, raw[EnvelopeHeaderSize:])
			env.Payload = payload
		}
	}
	return env, nil
}
