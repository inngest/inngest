package partition

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"testing"
)

func TestIdentityValidity(t *testing.T) {
	if PartitionID(0).Valid() {
		t.Fatal("PartitionID(0).Valid() = true, want false")
	}
	if !PartitionID(1).Valid() || !PartitionID(math.MaxUint64).Valid() {
		t.Fatal("non-zero PartitionID should be valid")
	}

	if PartitionSeq(0).Valid() {
		t.Fatal("PartitionSeq(0).Valid() = true, want false")
	}
	if !PartitionSeq(1).Valid() || !PartitionSeq(math.MaxUint64).Valid() {
		t.Fatal("non-zero PartitionSeq should be valid")
	}

	if OwnershipEpoch(0).Valid() {
		t.Fatal("OwnershipEpoch(0).Valid() = true, want false")
	}
	if !OwnershipEpoch(1).Valid() || !OwnershipEpoch(math.MaxUint64).Valid() {
		t.Fatal("non-zero OwnershipEpoch should be valid")
	}

	if GroupLSN(0).Valid() {
		t.Fatal("GroupLSN(0).Valid() = true, want false")
	}
	if !GroupLSN(1).Valid() || !GroupLSN(math.MaxUint64).Valid() {
		t.Fatal("non-zero GroupLSN should be valid")
	}
}

func TestValidateOwner(t *testing.T) {
	if err := ValidateOwner(1, 1); err != nil {
		t.Fatalf("ValidateOwner(1, 1) unexpected error: %v", err)
	}
	if err := ValidateOwner(math.MaxUint64, math.MaxUint64); err != nil {
		t.Fatalf("ValidateOwner(max, max) unexpected error: %v", err)
	}

	cases := []struct {
		name         string
		got          OwnershipEpoch
		want         OwnershipEpoch
		wantErr      error
		wantMismatch bool
		forbidErr    error
	}{
		{
			name:         "stale_lower",
			got:          1,
			want:         2,
			wantErr:      ErrStaleOwnershipEpoch,
			wantMismatch: true,
			forbidErr:    ErrFutureOwnershipEpoch,
		},
		{
			name:         "future_higher",
			got:          3,
			want:         2,
			wantErr:      ErrFutureOwnershipEpoch,
			wantMismatch: true,
			forbidErr:    ErrStaleOwnershipEpoch,
		},
		{
			name:         "zero_got",
			got:          0,
			want:         1,
			wantErr:      ErrInvalidOwnershipEpoch,
			wantMismatch: false,
			forbidErr:    ErrOwnershipEpochMismatch,
		},
		{
			name:         "zero_want",
			got:          1,
			want:         0,
			wantErr:      ErrInvalidOwnershipEpoch,
			wantMismatch: false,
			forbidErr:    ErrOwnershipEpochMismatch,
		},
		{
			name:         "both_zero",
			got:          0,
			want:         0,
			wantErr:      ErrInvalidOwnershipEpoch,
			wantMismatch: false,
			forbidErr:    ErrOwnershipEpochMismatch,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateOwner(tc.got, tc.want)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("ValidateOwner(%d, %d) = %v, want errors.Is(_, %v)", tc.got, tc.want, err, tc.wantErr)
			}
			if gotMismatch := errors.Is(err, ErrOwnershipEpochMismatch); gotMismatch != tc.wantMismatch {
				t.Fatalf("ValidateOwner(%d, %d) errors.Is(ErrOwnershipEpochMismatch) = %v, want %v", tc.got, tc.want, gotMismatch, tc.wantMismatch)
			}
			if tc.forbidErr != nil && errors.Is(err, tc.forbidErr) {
				t.Fatalf("ValidateOwner(%d, %d) unexpectedly matched %v: %v", tc.got, tc.want, tc.forbidErr, err)
			}
		})
	}
}

func TestValidateLeaseEpoch(t *testing.T) {
	// Leases granted in earlier or current epochs remain valid across healthy
	// migrations and aborts (granted <= current).
	for _, pair := range [][2]OwnershipEpoch{
		{1, 1},
		{1, 2},
		{1, 100},
		{5, 5},
		{math.MaxUint64 - 1, math.MaxUint64},
		{math.MaxUint64, math.MaxUint64},
	} {
		if err := ValidateLeaseEpoch(pair[0], pair[1]); err != nil {
			t.Fatalf("ValidateLeaseEpoch(%d, %d) = %v, want nil", pair[0], pair[1], err)
		}
	}

	// Lagging local server observing a newer post-cutover lease epoch gets ErrFutureOwnershipEpoch.
	err := ValidateLeaseEpoch(5, 4)
	if !errors.Is(err, ErrFutureOwnershipEpoch) || !errors.Is(err, ErrOwnershipEpochMismatch) || errors.Is(err, ErrStaleOwnershipEpoch) {
		t.Fatalf("ValidateLeaseEpoch(5, 4) = %v, want ErrFutureOwnershipEpoch (not Stale)", err)
	}

	// Zero epochs fail closed with ErrInvalidOwnershipEpoch.
	for _, pair := range [][2]OwnershipEpoch{{0, 1}, {1, 0}, {0, 0}} {
		if err := ValidateLeaseEpoch(pair[0], pair[1]); !errors.Is(err, ErrInvalidOwnershipEpoch) {
			t.Fatalf("ValidateLeaseEpoch(%d, %d) = %v, want ErrInvalidOwnershipEpoch", pair[0], pair[1], err)
		}
	}
}

func TestValidateNextSeqAndContiguousNextSeq(t *testing.T) {
	validMonotonic := [][2]PartitionSeq{
		{0, 1},
		{1, 2},
		{5, 100},
		{math.MaxUint64 - 1, math.MaxUint64},
	}
	for _, pair := range validMonotonic {
		if err := ValidateNextSeq(pair[0], pair[1]); err != nil {
			t.Fatalf("ValidateNextSeq(%d, %d) unexpected error: %v", pair[0], pair[1], err)
		}
	}

	invalidMonotonic := [][2]PartitionSeq{
		{0, 0},
		{1, 0},
		{1, 1},
		{10, 9},
		{math.MaxUint64, math.MaxUint64},
		{math.MaxUint64, 0},
	}
	for _, pair := range invalidMonotonic {
		err := ValidateNextSeq(pair[0], pair[1])
		if !errors.Is(err, ErrNonMonotonicSeq) || !errors.Is(err, ErrNonMonotonicPartitionSeq) {
			t.Fatalf("ValidateNextSeq(%d, %d) = %v, want ErrNonMonotonicSeq", pair[0], pair[1], err)
		}
	}

	// Contiguous checks reject gaps and uint64 wraparound.
	for _, pair := range [][2]PartitionSeq{
		{0, 1},
		{1, 2},
		{99, 100},
		{math.MaxUint64 - 1, math.MaxUint64},
	} {
		if err := ValidateContiguousNextSeq(pair[0], pair[1]); err != nil {
			t.Fatalf("ValidateContiguousNextSeq(%d, %d) unexpected error: %v", pair[0], pair[1], err)
		}
	}
	for _, pair := range [][2]PartitionSeq{
		{0, 0},
		{0, 2},
		{5, 5},
		{5, 4},
		{5, 7},
	} {
		if err := ValidateContiguousNextSeq(pair[0], pair[1]); !errors.Is(err, ErrNonContiguousSeq) {
			t.Fatalf("ValidateContiguousNextSeq(%d, %d) = %v, want ErrNonContiguousSeq", pair[0], pair[1], err)
		}
	}
	for _, next := range []PartitionSeq{0, 1, math.MaxUint64} {
		if err := ValidateContiguousNextSeq(math.MaxUint64, next); !errors.Is(err, ErrPartitionSeqOverflow) {
			t.Fatalf("ValidateContiguousNextSeq(MaxUint64, %d) = %v, want ErrPartitionSeqOverflow", next, err)
		}
	}
}

func TestMutationEnvelopeIntraBatchSeq(t *testing.T) {
	env := MutationEnvelope{
		PartitionID:    7,
		OwnershipEpoch: 2,
		FirstSeq:       100,
		BatchCount:     4,
	}
	if err := env.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	last, err := env.LastSeq()
	if err != nil {
		t.Fatalf("LastSeq: %v", err)
	}
	if last != 103 {
		t.Fatalf("LastSeq = %d, want 103", last)
	}
	for i := uint32(0); i < 4; i++ {
		got, err := env.SeqAt(i)
		if err != nil {
			t.Fatalf("SeqAt(%d): %v", i, err)
		}
		want := PartitionSeq(100 + uint64(i))
		if got != want {
			t.Fatalf("SeqAt(%d) = %d, want %d", i, got, want)
		}
	}
	if _, err := env.SeqAt(4); !errors.Is(err, ErrBatchIndexOutOfRange) {
		t.Fatalf("SeqAt(4) = %v, want ErrBatchIndexOutOfRange", err)
	}

	// Exact MaxUint64 boundary must succeed.
	boundary := MutationEnvelope{
		PartitionID:    1,
		OwnershipEpoch: 1,
		FirstSeq:       math.MaxUint64 - 2,
		BatchCount:     3,
	}
	if err := boundary.Validate(); err != nil {
		t.Fatalf("boundary.Validate: %v", err)
	}
	last, err = boundary.LastSeq()
	if err != nil || last != math.MaxUint64 {
		t.Fatalf("boundary.LastSeq = (%d, %v), want (%d, nil)", last, err, uint64(math.MaxUint64))
	}
	seq2, err := boundary.SeqAt(2)
	if err != nil || seq2 != math.MaxUint64 {
		t.Fatalf("boundary.SeqAt(2) = (%d, %v), want (%d, nil)", seq2, err, uint64(math.MaxUint64))
	}

	// Overflow by 1 must fail.
	overflow := MutationEnvelope{
		PartitionID:    1,
		OwnershipEpoch: 1,
		FirstSeq:       math.MaxUint64 - 2,
		BatchCount:     4,
	}
	if err := overflow.Validate(); !errors.Is(err, ErrPartitionSeqOverflow) {
		t.Fatalf("overflow.Validate = %v, want ErrPartitionSeqOverflow", err)
	}
	if _, err := overflow.LastSeq(); !errors.Is(err, ErrPartitionSeqOverflow) {
		t.Fatalf("overflow.LastSeq = %v, want ErrPartitionSeqOverflow", err)
	}
	if _, err := overflow.SeqAt(0); !errors.Is(err, ErrPartitionSeqOverflow) {
		t.Fatalf("overflow.SeqAt(0) = %v, want ErrPartitionSeqOverflow", err)
	}

	// Zero BatchCount and zero FirstSeq fail cleanly.
	zeroCount := MutationEnvelope{PartitionID: 1, OwnershipEpoch: 1, FirstSeq: 1, BatchCount: 0}
	if _, err := zeroCount.LastSeq(); !errors.Is(err, ErrInvalidBatchCount) {
		t.Fatalf("zeroCount.LastSeq = %v, want ErrInvalidBatchCount", err)
	}
	zeroSeq := MutationEnvelope{PartitionID: 1, OwnershipEpoch: 1, FirstSeq: 0, BatchCount: 1}
	if _, err := zeroSeq.LastSeq(); !errors.Is(err, ErrInvalidPartitionSeq) {
		t.Fatalf("zeroSeq.LastSeq = %v, want ErrInvalidPartitionSeq", err)
	}

	// MaxUint32 BatchCount boundary and +1 overflow.
	maxBatchOK := MutationEnvelope{
		PartitionID:    1,
		OwnershipEpoch: 1,
		FirstSeq:       PartitionSeq(math.MaxUint64 - uint64(math.MaxUint32) + 1),
		BatchCount:     math.MaxUint32,
	}
	if err := maxBatchOK.Validate(); err != nil {
		t.Fatalf("maxBatchOK.Validate: %v", err)
	}
	last, err = maxBatchOK.LastSeq()
	if err != nil || last != math.MaxUint64 {
		t.Fatalf("maxBatchOK.LastSeq = (%d, %v), want (%d, nil)", last, err, uint64(math.MaxUint64))
	}
	gotLastIdx, err := maxBatchOK.SeqAt(math.MaxUint32 - 1)
	if err != nil || gotLastIdx != math.MaxUint64 {
		t.Fatalf("maxBatchOK.SeqAt(MaxUint32-1) = (%d, %v), want (%d, nil)", gotLastIdx, err, uint64(math.MaxUint64))
	}

	maxBatchOverflow := maxBatchOK
	maxBatchOverflow.FirstSeq++
	if err := maxBatchOverflow.Validate(); !errors.Is(err, ErrPartitionSeqOverflow) {
		t.Fatalf("maxBatchOverflow.Validate = %v, want ErrPartitionSeqOverflow", err)
	}
	if _, err := maxBatchOverflow.LastSeq(); !errors.Is(err, ErrPartitionSeqOverflow) {
		t.Fatalf("maxBatchOverflow.LastSeq = %v, want ErrPartitionSeqOverflow", err)
	}
	if _, err := maxBatchOverflow.SeqAt(0); !errors.Is(err, ErrPartitionSeqOverflow) {
		t.Fatalf("maxBatchOverflow.SeqAt(0) = %v, want ErrPartitionSeqOverflow", err)
	}
}

func TestSequencerAndReset(t *testing.T) {
	var seq Sequencer
	if seq.Last() != 0 {
		t.Fatalf("zero Sequencer.Last() = %d, want 0", seq.Last())
	}

	if _, err := seq.NextRange(0); !errors.Is(err, ErrInvalidBatchCount) {
		t.Fatalf("NextRange(0) = %v, want ErrInvalidBatchCount", err)
	}
	if seq.Last() != 0 {
		t.Fatalf("Last mutated after failed NextRange(0): %d", seq.Last())
	}

	first, err := seq.NextRange(1)
	if err != nil || first != 1 || seq.Last() != 1 {
		t.Fatalf("NextRange(1) = (%d, %v), last=%d; want (1, nil), last=1", first, err, seq.Last())
	}

	first, err = seq.NextRange(5)
	if err != nil || first != 2 || seq.Last() != 6 {
		t.Fatalf("NextRange(5) = (%d, %v), last=%d; want (2, nil), last=6", first, err, seq.Last())
	}

	// AdvanceFloor never regresses.
	seq.AdvanceFloor(3)
	if seq.Last() != 6 {
		t.Fatalf("AdvanceFloor(3) regressed Last to %d", seq.Last())
	}
	seq.AdvanceFloor(6)
	if seq.Last() != 6 {
		t.Fatalf("AdvanceFloor(6) changed Last to %d", seq.Last())
	}

	// Reset rewinds uncommitted reservations back to committed watermark on truncation/failover.
	seq.Reset(2)
	if seq.Last() != 2 {
		t.Fatalf("Reset(2) Last = %d, want 2", seq.Last())
	}
	first, err = seq.NextRange(3)
	if err != nil || first != 3 || seq.Last() != 5 {
		t.Fatalf("post-Reset NextRange(3) = (%d, %v), last=%d; want (3, nil), last=5", first, err, seq.Last())
	}
	seq.Reset(0)
	if seq.Last() != 0 {
		t.Fatalf("Reset(0) Last = %d, want 0", seq.Last())
	}

	// Simulate migration cutover / snapshot install at F = 500.
	seq.AdvanceFloor(500)
	if seq.Last() != 500 {
		t.Fatalf("AdvanceFloor(500) Last = %d, want 500", seq.Last())
	}
	first, err = seq.NextRange(3)
	if err != nil || first != 501 || seq.Last() != 503 {
		t.Fatalf("post-cutover NextRange(3) = (%d, %v), last=%d; want (501, nil), last=503", first, err, seq.Last())
	}

	// Exact uint64 boundary and overflow safety.
	edge := NewSequencer(math.MaxUint64 - 2)
	if _, err := edge.NextRange(3); !errors.Is(err, ErrPartitionSeqOverflow) {
		t.Fatalf("overflow NextRange(3) = %v, want ErrPartitionSeqOverflow", err)
	}
	if edge.Last() != math.MaxUint64-2 {
		t.Fatalf("Last mutated on overflow: got %d, want %d", edge.Last(), uint64(math.MaxUint64-2))
	}

	first, err = edge.NextRange(2)
	if err != nil || first != math.MaxUint64-1 || edge.Last() != math.MaxUint64 {
		t.Fatalf("boundary NextRange(2) = (%d, %v), last=%d", first, err, edge.Last())
	}
	if _, err := edge.NextRange(1); !errors.Is(err, ErrPartitionSeqOverflow) {
		t.Fatalf("at-max NextRange(1) = %v, want ErrPartitionSeqOverflow", err)
	}

	// MaxUint32 NextRange boundary and overflow.
	maxBatchSeq := NewSequencer(PartitionSeq(math.MaxUint64 - uint64(math.MaxUint32) + 1))
	if _, err := maxBatchSeq.NextRange(math.MaxUint32); !errors.Is(err, ErrPartitionSeqOverflow) {
		t.Fatalf("NextRange(MaxUint32) overflow = %v, want ErrPartitionSeqOverflow", err)
	}
	if maxBatchSeq.Last() != PartitionSeq(math.MaxUint64-uint64(math.MaxUint32)+1) {
		t.Fatalf("Last mutated on MaxUint32 overflow: %d", maxBatchSeq.Last())
	}
	maxBatchExact := NewSequencer(PartitionSeq(math.MaxUint64 - uint64(math.MaxUint32)))
	first, err = maxBatchExact.NextRange(math.MaxUint32)
	if err != nil || first != PartitionSeq(math.MaxUint64-uint64(math.MaxUint32)+1) || maxBatchExact.Last() != math.MaxUint64 {
		t.Fatalf("NextRange(MaxUint32) exact = (%d, %v), last=%d", first, err, maxBatchExact.Last())
	}
}

func TestEnvelopeCompactHeaderLayoutAndPutHeader(t *testing.T) {
	if EnvelopeHeaderSize != 29 {
		t.Fatalf("EnvelopeHeaderSize = %d, want 29", EnvelopeHeaderSize)
	}

	env := MutationEnvelope{
		GroupLSN:       999,
		PartitionID:    0x0102030405060708,
		OwnershipEpoch: 0x1112131415161718,
		FirstSeq:       0x2122232425262728,
		BatchCount:     0x31323334,
		Payload:        []byte("single-buffer-body"),
	}

	// Single-buffer direct encode: reserve 29 bytes, serialize payload, stamp header in place.
	buf := make([]byte, EnvelopeHeaderSize+len(env.Payload))
	copy(buf[EnvelopeHeaderSize:], env.Payload)
	if err := PutEnvelopeHeader(buf, env); err != nil {
		t.Fatalf("PutEnvelopeHeader: %v", err)
	}

	// Verify exact big-endian 29-byte layout.
	if buf[0] != EnvelopeVersion {
		t.Fatalf("wire version = %d, want %d", buf[0], EnvelopeVersion)
	}
	if got := binary.BigEndian.Uint64(buf[1:9]); got != uint64(env.PartitionID) {
		t.Fatalf("wire PartitionID = 0x%x, want 0x%x", got, uint64(env.PartitionID))
	}
	if got := binary.BigEndian.Uint64(buf[9:17]); got != uint64(env.OwnershipEpoch) {
		t.Fatalf("wire OwnershipEpoch = 0x%x, want 0x%x", got, uint64(env.OwnershipEpoch))
	}
	if got := binary.BigEndian.Uint64(buf[17:25]); got != uint64(env.FirstSeq) {
		t.Fatalf("wire FirstSeq = 0x%x, want 0x%x", got, uint64(env.FirstSeq))
	}
	if got := binary.BigEndian.Uint32(buf[25:29]); got != env.BatchCount {
		t.Fatalf("wire BatchCount = 0x%x, want 0x%x", got, env.BatchCount)
	}

	// Must match EncodeEnvelope byte-for-byte.
	encoded, err := EncodeEnvelope(env)
	if err != nil {
		t.Fatalf("EncodeEnvelope: %v", err)
	}
	if !bytes.Equal(buf, encoded) {
		t.Fatalf("PutEnvelopeHeader buffer differs from EncodeEnvelope:\n got: %x\nwant: %x", buf, encoded)
	}

	// DecodeEnvelopeHeader reads only the 29-byte header.
	hdr, err := DecodeEnvelopeHeader(buf)
	if err != nil {
		t.Fatalf("DecodeEnvelopeHeader: %v", err)
	}
	if hdr.PartitionID != env.PartitionID || hdr.OwnershipEpoch != env.OwnershipEpoch || hdr.FirstSeq != env.FirstSeq || hdr.BatchCount != env.BatchCount || hdr.Payload != nil || hdr.GroupLSN != 0 {
		t.Fatalf("DecodeEnvelopeHeader mismatch: got %+v", hdr)
	}

	// Short buffer rejected with ErrShortBuffer and leaves dst untouched.
	shortBuf := bytes.Repeat([]byte{0xAB}, EnvelopeHeaderSize-1)
	wantShort := append([]byte(nil), shortBuf...)
	if err := PutEnvelopeHeader(shortBuf, env); !errors.Is(err, ErrShortBuffer) {
		t.Fatalf("PutEnvelopeHeader(short) = %v, want ErrShortBuffer", err)
	}
	if !bytes.Equal(shortBuf, wantShort) {
		t.Fatalf("PutEnvelopeHeader(short) mutated dst: got %x, want %x", shortBuf, wantShort)
	}

	// Invalid envelope rejected and leaves dst untouched.
	guardBuf := bytes.Repeat([]byte{0xCD}, EnvelopeHeaderSize)
	wantGuard := append([]byte(nil), guardBuf...)
	if err := PutEnvelopeHeader(guardBuf, MutationEnvelope{}); !errors.Is(err, ErrInvalidEnvelope) {
		t.Fatalf("PutEnvelopeHeader(invalid) = %v, want ErrInvalidEnvelope", err)
	}
	if !bytes.Equal(guardBuf, wantGuard) {
		t.Fatalf("PutEnvelopeHeader(invalid) mutated dst: got %x, want %x", guardBuf, wantGuard)
	}
}

func TestEnvelopeCodecRoundTripAndGroupLSNOmitted(t *testing.T) {
	cases := []struct {
		name string
		env  MutationEnvelope
	}{
		{
			name: "empty_payload",
			env: MutationEnvelope{
				GroupLSN:       99, // must not be encoded in payload
				PartitionID:    1,
				OwnershipEpoch: 1,
				FirstSeq:       1,
				BatchCount:     1,
				Payload:        nil,
			},
		},
		{
			name: "multi_mutation_batch",
			env: MutationEnvelope{
				GroupLSN:       12345,
				PartitionID:    42,
				OwnershipEpoch: 7,
				FirstSeq:       9001,
				BatchCount:     16,
				Payload:        []byte("engine-encoded-mutation-batch"),
			},
		},
		{
			name: "max_seq_boundary",
			env: MutationEnvelope{
				GroupLSN:       math.MaxUint64,
				PartitionID:    math.MaxUint64,
				OwnershipEpoch: math.MaxUint64,
				FirstSeq:       math.MaxUint64 - 1,
				BatchCount:     2,
				Payload:        []byte{0x00, 0xFF, 0x01, 0xFE},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw1, err := EncodeEnvelope(tc.env)
			if err != nil {
				t.Fatalf("EncodeEnvelope: %v", err)
			}
			if len(raw1) != EnvelopeHeaderSize+len(tc.env.Payload) {
				t.Fatalf("encoded len = %d, want %d", len(raw1), EnvelopeHeaderSize+len(tc.env.Payload))
			}

			// Changing GroupLSN must produce byte-identical encoded payload.
			envDiffLSN := tc.env
			envDiffLSN.GroupLSN ^= 0x55AA55AA
			raw2, err := EncodeEnvelope(envDiffLSN)
			if err != nil {
				t.Fatalf("EncodeEnvelope(diff GroupLSN): %v", err)
			}
			if !bytes.Equal(raw1, raw2) {
				t.Fatal("GroupLSN leaked into encoded envelope payload")
			}

			for _, zeroCopy := range []bool{false, true} {
				got, err := DecodeEnvelope(raw1, zeroCopy)
				if err != nil {
					t.Fatalf("DecodeEnvelope(zeroCopy=%v): %v", zeroCopy, err)
				}
				if got.GroupLSN != 0 {
					t.Fatalf("decoded GroupLSN = %d, want 0 (stamped by WAL layer)", got.GroupLSN)
				}
				if got.PartitionID != tc.env.PartitionID ||
					got.OwnershipEpoch != tc.env.OwnershipEpoch ||
					got.FirstSeq != tc.env.FirstSeq ||
					got.BatchCount != tc.env.BatchCount {
					t.Fatalf("decoded metadata mismatch: got %+v, want %+v", got, tc.env)
				}
				if !bytes.Equal(got.Payload, tc.env.Payload) {
					t.Fatalf("decoded payload = %x, want %x", got.Payload, tc.env.Payload)
				}
				if len(tc.env.Payload) == 0 && got.Payload != nil {
					t.Fatalf("empty payload decoded as non-nil slice")
				}
			}
		})
	}
}

// TestAppendEnvelopeOverlapSafety exercises >300 aliasing/overlap combinations
// (raw[:0] exact reuse, non-empty prefixes, arbitrary payload offsets before,
// inside, and past base+EnvelopeHeaderSize, empty payloads, and forced growth)
// to verify AppendEnvelope never corrupts env.Payload or existing dst prefix.
func TestAppendEnvelopeOverlapSafety(t *testing.T) {
	// Direct regression for the exact bug caught in review: AppendEnvelope(raw[:0], env)
	// where env.Payload aliases raw with spare capacity.
	raw := make([]byte, 5, 128)
	copy(raw, "hello")
	env := MutationEnvelope{
		PartitionID:    7,
		OwnershipEpoch: 3,
		FirstSeq:       11,
		BatchCount:     2,
		Payload:        raw,
	}
	encoded, err := AppendEnvelope(raw[:0], env)
	if err != nil {
		t.Fatalf("AppendEnvelope(raw[:0]): %v", err)
	}
	got, err := DecodeEnvelope(encoded, false)
	if err != nil {
		t.Fatalf("DecodeEnvelope: %v", err)
	}
	if string(got.Payload) != "hello" {
		t.Fatalf("decoded payload = %q, want %q", got.Payload, "hello")
	}

	// Exhaustive matrix covering 400+ combinations of prefixLen, payloadOff,
	// payloadLen, and spare capacity (both in-place reuse and forced growth).
	prefixLens := []int{0, 1, 7, 29, 40}
	payloadOffs := []int{0, 1, 5, 13, 28, 29, 30, 45}
	payloadLens := []int{0, 1, 5, 29, 64}
	extraCaps := []int{0, 16, 128}

	casesRun := 0
	for _, prefixLen := range prefixLens {
		for _, payloadOff := range payloadOffs {
			for _, payloadLen := range payloadLens {
				for _, extraCap := range extraCaps {
					casesRun++
					minInit := prefixLen
					if payloadOff+payloadLen > minInit {
						minInit = payloadOff + payloadLen
					}
					backingCap := minInit + extraCap
					backing := make([]byte, backingCap)
					for i := range backing {
						backing[i] = byte((i*31 + casesRun) & 0xFF)
					}

					wantPrefix := append([]byte(nil), backing[:prefixLen]...)
					wantPayload := append([]byte(nil), backing[payloadOff:payloadOff+payloadLen]...)

					dst := backing[:prefixLen:backingCap]
					e := MutationEnvelope{
						PartitionID:    PartitionID(casesRun),
						OwnershipEpoch: 4,
						FirstSeq:       PartitionSeq(casesRun * 10),
						BatchCount:     3,
						Payload:        backing[payloadOff : payloadOff+payloadLen],
					}

					out, err := AppendEnvelope(dst, e)
					if err != nil {
						t.Fatalf("case %d (prefix=%d off=%d len=%d extraCap=%d): AppendEnvelope: %v",
							casesRun, prefixLen, payloadOff, payloadLen, extraCap, err)
					}
					if len(out) != prefixLen+EnvelopeHeaderSize+payloadLen {
						t.Fatalf("case %d: len(out)=%d, want %d", casesRun, len(out), prefixLen+EnvelopeHeaderSize+payloadLen)
					}
					if !bytes.Equal(out[:prefixLen], wantPrefix) {
						t.Fatalf("case %d: prefix corrupted: got %x, want %x", casesRun, out[:prefixLen], wantPrefix)
					}
					dec, err := DecodeEnvelope(out[prefixLen:], false)
					if err != nil {
						t.Fatalf("case %d: DecodeEnvelope: %v", casesRun, err)
					}
					if dec.PartitionID != e.PartitionID || dec.OwnershipEpoch != e.OwnershipEpoch || dec.FirstSeq != e.FirstSeq || dec.BatchCount != e.BatchCount {
						t.Fatalf("case %d: header mismatch: got %+v, want %+v", casesRun, dec, e)
					}
					if !bytes.Equal(dec.Payload, wantPayload) {
						t.Fatalf("case %d (prefix=%d off=%d len=%d extraCap=%d): payload corrupted: got %x, want %x",
							casesRun, prefixLen, payloadOff, payloadLen, extraCap, dec.Payload, wantPayload)
					}
				}
			}
		}
	}
	if casesRun < 300 {
		t.Fatalf("expected >= 300 overlap cases, ran %d", casesRun)
	}
}

func TestDecodeEnvelopeZeroCopyThreeIndexSliceSafety(t *testing.T) {
	env := MutationEnvelope{
		PartitionID:    11,
		OwnershipEpoch: 3,
		FirstSeq:       50,
		BatchCount:     2,
		Payload:        []byte("payload-bytes"),
	}
	encoded, err := EncodeEnvelope(env)
	if err != nil {
		t.Fatalf("EncodeEnvelope: %v", err)
	}

	// Embed encoded envelope inside a larger buffer with trailing sentinel bytes.
	sentinel := []byte("DO_NOT_OVERWRITE")
	backing := make([]byte, 0, len(encoded)+len(sentinel))
	backing = append(backing, encoded...)
	backing = append(backing, sentinel...)
	rawSlice := backing[:len(encoded)] // cap(rawSlice) > len(rawSlice)

	// Zero-copy decode must cap Payload capacity to its exact length.
	zc, err := DecodeEnvelope(rawSlice, true)
	if err != nil {
		t.Fatalf("DecodeEnvelope(zeroCopy=true): %v", err)
	}
	if cap(zc.Payload) != len(zc.Payload) {
		t.Fatalf("zero-copy cap(Payload) = %d, want len %d", cap(zc.Payload), len(zc.Payload))
	}
	_ = append(zc.Payload, "EXTRA"...)
	if !bytes.Equal(backing[len(encoded):], sentinel) {
		t.Fatalf("append to zero-copy payload corrupted trailing sentinel: got %q, want %q", backing[len(encoded):], sentinel)
	}

	// Copy decode must be completely isolated from backing buffer mutations.
	cp, err := DecodeEnvelope(rawSlice, false)
	if err != nil {
		t.Fatalf("DecodeEnvelope(zeroCopy=false): %v", err)
	}
	rawSlice[EnvelopeHeaderSize] ^= 0xFF
	if !bytes.Equal(cp.Payload, env.Payload) {
		t.Fatalf("copy-decoded payload mutated when source buffer changed: got %q, want %q", cp.Payload, env.Payload)
	}

	// Empty-payload zero-copy decode must return nil Payload and never alias
	// trailing sentinel bytes in raw's backing array.
	emptyEnv := MutationEnvelope{
		PartitionID:    12,
		OwnershipEpoch: 3,
		FirstSeq:       51,
		BatchCount:     1,
		Payload:        nil,
	}
	emptyEncoded, err := EncodeEnvelope(emptyEnv)
	if err != nil {
		t.Fatalf("EncodeEnvelope(empty): %v", err)
	}
	emptyBacking := make([]byte, 0, len(emptyEncoded)+len(sentinel))
	emptyBacking = append(emptyBacking, emptyEncoded...)
	emptyBacking = append(emptyBacking, sentinel...)
	emptySlice := emptyBacking[:len(emptyEncoded)]

	emptyZC, err := DecodeEnvelope(emptySlice, true)
	if err != nil {
		t.Fatalf("DecodeEnvelope(empty, zeroCopy=true): %v", err)
	}
	if emptyZC.Payload != nil || cap(emptyZC.Payload) != 0 {
		t.Fatalf("empty zero-copy payload = %v (cap=%d), want nil (cap=0)", emptyZC.Payload, cap(emptyZC.Payload))
	}
	_ = append(emptyZC.Payload, "EXTRA"...)
	if !bytes.Equal(emptyBacking[len(emptyEncoded):], sentinel) {
		t.Fatalf("append to empty zero-copy payload corrupted trailing sentinel: got %q, want %q", emptyBacking[len(emptyEncoded):], sentinel)
	}
}

func TestEnvelopeCodecRejectsMalformedInputs(t *testing.T) {
	validEnv := MutationEnvelope{
		PartitionID:    5,
		OwnershipEpoch: 2,
		FirstSeq:       10,
		BatchCount:     3,
		Payload:        []byte("hello"),
	}
	validRaw, err := EncodeEnvelope(validEnv)
	if err != nil {
		t.Fatalf("EncodeEnvelope: %v", err)
	}

	// Encode validation errors.
	encodeCases := []struct {
		name    string
		mutate  func(*MutationEnvelope)
		wantErr error
	}{
		{name: "zero_partition_id", mutate: func(e *MutationEnvelope) { e.PartitionID = 0 }, wantErr: ErrInvalidPartitionID},
		{name: "zero_epoch", mutate: func(e *MutationEnvelope) { e.OwnershipEpoch = 0 }, wantErr: ErrInvalidOwnershipEpoch},
		{name: "zero_first_seq", mutate: func(e *MutationEnvelope) { e.FirstSeq = 0 }, wantErr: ErrInvalidPartitionSeq},
		{name: "zero_batch_count", mutate: func(e *MutationEnvelope) { e.BatchCount = 0 }, wantErr: ErrInvalidBatchCount},
		{name: "seq_overflow", mutate: func(e *MutationEnvelope) { e.FirstSeq = math.MaxUint64; e.BatchCount = 2 }, wantErr: ErrPartitionSeqOverflow},
	}
	for _, tc := range encodeCases {
		t.Run("encode_"+tc.name, func(t *testing.T) {
			e := validEnv
			tc.mutate(&e)
			_, err := EncodeEnvelope(e)
			if !errors.Is(err, ErrInvalidEnvelope) || !errors.Is(err, tc.wantErr) {
				t.Fatalf("EncodeEnvelope = %v, want ErrInvalidEnvelope + %v", err, tc.wantErr)
			}
		})
	}

	clone := func(src []byte) []byte {
		out := make([]byte, len(src))
		copy(out, src)
		return out
	}

	decodeCases := []struct {
		name    string
		raw     func() []byte
		wantErr error
	}{
		{name: "empty", raw: func() []byte { return nil }, wantErr: ErrShortBuffer},
		{name: "truncated_header", raw: func() []byte { return clone(validRaw[:EnvelopeHeaderSize-1]) }, wantErr: ErrShortBuffer},
		{name: "version_zero", raw: func() []byte { b := clone(validRaw); b[0] = 0; return b }, wantErr: ErrUnsupportedEnvelopeVersion},
		{name: "future_version", raw: func() []byte { b := clone(validRaw); b[0] = 2; return b }, wantErr: ErrUnsupportedEnvelopeVersion},
		{name: "all_0xff", raw: func() []byte { return bytes.Repeat([]byte{0xFF}, EnvelopeHeaderSize+4) }, wantErr: ErrUnsupportedEnvelopeVersion},
		{name: "zero_partition_id", raw: func() []byte {
			b := clone(validRaw)
			binary.BigEndian.PutUint64(b[1:9], 0)
			return b
		}, wantErr: ErrInvalidPartitionID},
		{name: "zero_epoch", raw: func() []byte {
			b := clone(validRaw)
			binary.BigEndian.PutUint64(b[9:17], 0)
			return b
		}, wantErr: ErrInvalidOwnershipEpoch},
		{name: "zero_first_seq", raw: func() []byte {
			b := clone(validRaw)
			binary.BigEndian.PutUint64(b[17:25], 0)
			return b
		}, wantErr: ErrInvalidPartitionSeq},
		{name: "zero_batch_count", raw: func() []byte {
			b := clone(validRaw)
			binary.BigEndian.PutUint32(b[25:29], 0)
			return b
		}, wantErr: ErrInvalidBatchCount},
		{name: "seq_overflow", raw: func() []byte {
			b := clone(validRaw)
			binary.BigEndian.PutUint64(b[17:25], math.MaxUint64-1)
			binary.BigEndian.PutUint32(b[25:29], 3)
			return b
		}, wantErr: ErrPartitionSeqOverflow},
	}

	for _, tc := range decodeCases {
		t.Run("decode_"+tc.name, func(t *testing.T) {
			for _, zeroCopy := range []bool{false, true} {
				_, err := DecodeEnvelope(tc.raw(), zeroCopy)
				if !errors.Is(err, ErrInvalidEnvelope) || !errors.Is(err, tc.wantErr) {
					t.Fatalf("DecodeEnvelope(zeroCopy=%v) = %v, want ErrInvalidEnvelope + %v", zeroCopy, err, tc.wantErr)
				}
			}
		})
	}
}

func TestPatchEnvelopeFirstSeq(t *testing.T) {
	cases := []struct {
		name       string
		partID     PartitionID
		epoch      OwnershipEpoch
		batchCount uint32
		payload    []byte
		seqs       []PartitionSeq
	}{
		{
			name:       "single_op_empty_payload",
			partID:     1,
			epoch:      1,
			batchCount: 1,
			payload:    nil,
			seqs:       []PartitionSeq{1, 2, 42, math.MaxUint64 - 1, math.MaxUint64},
		},
		{
			name:       "multi_op_with_payload",
			partID:     0x0102030405060708,
			epoch:      0x1112131415161718,
			batchCount: 16,
			payload:    []byte("deferred-enqueue-batch-payload-bytes"),
			seqs:       []PartitionSeq{1, 7, 100000, math.MaxUint64 - 15},
		},
		{
			name:       "max_batch_boundary",
			partID:     99,
			epoch:      3,
			batchCount: math.MaxUint32,
			payload:    []byte{0x00, 0xFF, 0xAA, 0x55},
			seqs:       []PartitionSeq{1, 500, PartitionSeq(math.MaxUint64 - uint64(math.MaxUint32) + 1)},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			placeholder := MutationEnvelope{
				PartitionID:    tc.partID,
				OwnershipEpoch: tc.epoch,
				FirstSeq:       1,
				BatchCount:     tc.batchCount,
				Payload:        tc.payload,
			}
			raw, err := EncodeEnvelope(placeholder)
			if err != nil {
				t.Fatalf("EncodeEnvelope(placeholder): %v", err)
			}

			for _, seq := range tc.seqs {
				if err := PatchEnvelopeFirstSeq(raw, seq); err != nil {
					t.Fatalf("PatchEnvelopeFirstSeq(%d): %v", seq, err)
				}
				wantEnv := placeholder
				wantEnv.FirstSeq = seq
				wantRaw, err := EncodeEnvelope(wantEnv)
				if err != nil {
					t.Fatalf("EncodeEnvelope(want seq=%d): %v", seq, err)
				}
				if !bytes.Equal(raw, wantRaw) {
					t.Fatalf("patched bytes for seq=%d differ from EncodeEnvelope:\n got: %x\nwant: %x", seq, raw, wantRaw)
				}
				dec, err := DecodeEnvelope(raw, false)
				if err != nil {
					t.Fatalf("DecodeEnvelope(seq=%d): %v", seq, err)
				}
				if dec.PartitionID != wantEnv.PartitionID ||
					dec.OwnershipEpoch != wantEnv.OwnershipEpoch ||
					dec.FirstSeq != wantEnv.FirstSeq ||
					dec.BatchCount != wantEnv.BatchCount ||
					!bytes.Equal(dec.Payload, wantEnv.Payload) {
					t.Fatalf("decoded patched envelope mismatch: got %+v, want %+v", dec, wantEnv)
				}
			}
		})
	}

	// Reject malformed buffers, invalid FirstSeq, and FirstSeq + BatchCount - 1
	// overflow without mutating raw.
	validEnv := MutationEnvelope{
		PartitionID:    7,
		OwnershipEpoch: 3,
		FirstSeq:       10,
		BatchCount:     4,
		Payload:        []byte("payload"),
	}
	validRaw, err := EncodeEnvelope(validEnv)
	if err != nil {
		t.Fatalf("EncodeEnvelope: %v", err)
	}
	clone := func(src []byte) []byte {
		out := make([]byte, len(src))
		copy(out, src)
		return out
	}

	errCases := []struct {
		name    string
		raw     func() []byte
		seq     PartitionSeq
		wantErr error
	}{
		{name: "nil_raw", raw: func() []byte { return nil }, seq: 5, wantErr: ErrShortBuffer},
		{name: "short_raw", raw: func() []byte { return clone(validRaw[:EnvelopeHeaderSize-1]) }, seq: 5, wantErr: ErrShortBuffer},
		{name: "version_zero", raw: func() []byte { b := clone(validRaw); b[0] = 0; return b }, seq: 5, wantErr: ErrUnsupportedEnvelopeVersion},
		{name: "future_version", raw: func() []byte { b := clone(validRaw); b[0] = EnvelopeVersion + 1; return b }, seq: 5, wantErr: ErrUnsupportedEnvelopeVersion},
		{name: "zero_partition_id", raw: func() []byte { b := clone(validRaw); binary.BigEndian.PutUint64(b[1:9], 0); return b }, seq: 5, wantErr: ErrInvalidPartitionID},
		{name: "zero_epoch", raw: func() []byte { b := clone(validRaw); binary.BigEndian.PutUint64(b[9:17], 0); return b }, seq: 5, wantErr: ErrInvalidOwnershipEpoch},
		{name: "zero_first_seq", raw: func() []byte { return clone(validRaw) }, seq: 0, wantErr: ErrInvalidPartitionSeq},
		{name: "zero_batch_count", raw: func() []byte { b := clone(validRaw); binary.BigEndian.PutUint32(b[25:29], 0); return b }, seq: 5, wantErr: ErrInvalidBatchCount},
		{name: "overflow_by_1", raw: func() []byte { return clone(validRaw) }, seq: math.MaxUint64 - 2, wantErr: ErrPartitionSeqOverflow},
		{name: "overflow_max_seq_batch2", raw: func() []byte {
			b := clone(validRaw)
			binary.BigEndian.PutUint32(b[25:29], 2)
			return b
		}, seq: math.MaxUint64, wantErr: ErrPartitionSeqOverflow},
		{name: "overflow_max_uint32_batch", raw: func() []byte {
			b := clone(validRaw)
			binary.BigEndian.PutUint32(b[25:29], math.MaxUint32)
			return b
		}, seq: PartitionSeq(math.MaxUint64 - uint64(math.MaxUint32) + 2), wantErr: ErrPartitionSeqOverflow},
	}

	for _, tc := range errCases {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			buf := tc.raw()
			before := clone(buf)
			err := PatchEnvelopeFirstSeq(buf, tc.seq)
			if !errors.Is(err, ErrInvalidEnvelope) || !errors.Is(err, tc.wantErr) {
				t.Fatalf("PatchEnvelopeFirstSeq = %v, want ErrInvalidEnvelope + %v", err, tc.wantErr)
			}
			if !bytes.Equal(buf, before) {
				t.Fatalf("PatchEnvelopeFirstSeq mutated raw on error:\n got: %x\nwant: %x", buf, before)
			}
		})
	}
}

func TestZeroAllocHotPathsAndRejections(t *testing.T) {
	env := MutationEnvelope{
		PartitionID:    123,
		OwnershipEpoch: 4,
		FirstSeq:       5678,
		BatchCount:     8,
		Payload:        []byte("steady-state-hot-batch-payload"),
	}
	dst := make([]byte, 0, EnvelopeHeaderSize+len(env.Payload))
	hdrBuf := make([]byte, EnvelopeHeaderSize)
	shortBuf := make([]byte, EnvelopeHeaderSize-1)

	raw, err := EncodeEnvelope(env)
	if err != nil {
		t.Fatalf("EncodeEnvelope: %v", err)
	}
	badVer := append([]byte(nil), raw...)
	badVer[0] = 99
	badPart := append([]byte(nil), raw...)
	binary.BigEndian.PutUint64(badPart[1:9], 0)

	checks := []struct {
		name string
		fn   func()
	}{
		{name: "ValidateOwner_ok", fn: func() { _ = ValidateOwner(4, 4) }},
		{name: "ValidateOwner_stale", fn: func() { _ = ValidateOwner(3, 4) }},
		{name: "ValidateOwner_future", fn: func() { _ = ValidateOwner(5, 4) }},
		{name: "ValidateOwner_invalid", fn: func() { _ = ValidateOwner(0, 4) }},
		{name: "ValidateLeaseEpoch_ok", fn: func() { _ = ValidateLeaseEpoch(2, 4) }},
		{name: "ValidateLeaseEpoch_future", fn: func() { _ = ValidateLeaseEpoch(5, 4) }},
		{name: "ValidateLeaseEpoch_invalid", fn: func() { _ = ValidateLeaseEpoch(0, 4) }},
		{name: "ValidateNextSeq_ok", fn: func() { _ = ValidateNextSeq(5, 6) }},
		{name: "ValidateNextSeq_reject", fn: func() { _ = ValidateNextSeq(5, 5) }},
		{name: "ValidateContiguousNextSeq_ok", fn: func() { _ = ValidateContiguousNextSeq(5, 6) }},
		{name: "ValidateContiguousNextSeq_gap", fn: func() { _ = ValidateContiguousNextSeq(5, 7) }},
		{name: "ValidateContiguousNextSeq_overflow", fn: func() { _ = ValidateContiguousNextSeq(math.MaxUint64, 0) }},
		{name: "PutEnvelopeHeader_ok", fn: func() { _ = PutEnvelopeHeader(hdrBuf, env) }},
		{name: "PutEnvelopeHeader_short", fn: func() { _ = PutEnvelopeHeader(shortBuf, env) }},
		{name: "PutEnvelopeHeader_invalid", fn: func() { _ = PutEnvelopeHeader(hdrBuf, MutationEnvelope{}) }},
		{name: "DecodeEnvelopeHeader_ok", fn: func() { _, _ = DecodeEnvelopeHeader(raw) }},
		{name: "DecodeEnvelopeHeader_short", fn: func() { _, _ = DecodeEnvelopeHeader(shortBuf) }},
		{name: "DecodeEnvelopeHeader_badver", fn: func() { _, _ = DecodeEnvelopeHeader(badVer) }},
		{name: "DecodeEnvelopeHeader_badpart", fn: func() { _, _ = DecodeEnvelopeHeader(badPart) }},
		{name: "AppendEnvelope_ok", fn: func() {
			var err error
			dst, err = AppendEnvelope(dst[:0], env)
			if err != nil {
				t.Fatal(err)
			}
		}},
		{name: "AppendEnvelope_invalid", fn: func() {
			_, _ = AppendEnvelope(dst[:0], MutationEnvelope{})
		}},
		{name: "DecodeEnvelope_zeroCopy_ok", fn: func() {
			got, err := DecodeEnvelope(raw, true)
			if err != nil || got.FirstSeq != env.FirstSeq {
				t.Fatal("unexpected decode result")
			}
		}},
		{name: "DecodeEnvelope_zeroCopy_reject", fn: func() {
			_, _ = DecodeEnvelope(badPart, true)
		}},
		{name: "PatchEnvelopeFirstSeq_ok", fn: func() {
			if err := PatchEnvelopeFirstSeq(raw, env.FirstSeq); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "PatchEnvelopeFirstSeq_short", fn: func() {
			_ = PatchEnvelopeFirstSeq(shortBuf, 1)
		}},
		{name: "PatchEnvelopeFirstSeq_badver", fn: func() {
			_ = PatchEnvelopeFirstSeq(badVer, 1)
		}},
		{name: "PatchEnvelopeFirstSeq_zero_seq", fn: func() {
			_ = PatchEnvelopeFirstSeq(raw, 0)
		}},
		{name: "PatchEnvelopeFirstSeq_overflow", fn: func() {
			_ = PatchEnvelopeFirstSeq(raw, math.MaxUint64)
		}},
	}

	for _, tc := range checks {
		t.Run(tc.name, func(t *testing.T) {
			allocs := testing.AllocsPerRun(1000, tc.fn)
			if allocs != 0 {
				t.Fatalf("%s allocs/op = %v, want 0", tc.name, allocs)
			}
		})
	}
}

func FuzzDecodeEnvelope(f *testing.F) {
	// Seed valid envelopes (empty, small, max boundary, binary).
	for _, env := range []MutationEnvelope{
		{PartitionID: 1, OwnershipEpoch: 1, FirstSeq: 1, BatchCount: 1, Payload: nil},
		{PartitionID: 42, OwnershipEpoch: 7, FirstSeq: 9001, BatchCount: 16, Payload: []byte("hello-world")},
		{PartitionID: math.MaxUint64, OwnershipEpoch: math.MaxUint64, FirstSeq: math.MaxUint64 - 1, BatchCount: 2, Payload: []byte{0x00, 0xFF, 0x01, 0xFE}},
		{PartitionID: 9, OwnershipEpoch: 3, FirstSeq: PartitionSeq(math.MaxUint64 - uint64(math.MaxUint32) + 1), BatchCount: math.MaxUint32, Payload: []byte("max-batch")},
	} {
		raw, err := EncodeEnvelope(env)
		if err != nil {
			f.Fatalf("seed EncodeEnvelope: %v", err)
		}
		f.Add(raw)
	}

	// Seed malformed / edge inputs: empty, truncated, bad versions, all-0x00,
	// all-0xFF, oversized batch count overflow, zero fields.
	f.Add([]byte{})
	f.Add(make([]byte, EnvelopeHeaderSize-1))
	f.Add(make([]byte, EnvelopeHeaderSize))
	f.Add(bytes.Repeat([]byte{0xFF}, EnvelopeHeaderSize))
	f.Add(bytes.Repeat([]byte{0xFF}, EnvelopeHeaderSize+16))

	badVer := make([]byte, EnvelopeHeaderSize+4)
	badVer[0] = 2
	binary.BigEndian.PutUint64(badVer[1:9], 1)
	binary.BigEndian.PutUint64(badVer[9:17], 1)
	binary.BigEndian.PutUint64(badVer[17:25], 1)
	binary.BigEndian.PutUint32(badVer[25:29], 1)
	f.Add(badVer)

	overflow := make([]byte, EnvelopeHeaderSize+2)
	overflow[0] = EnvelopeVersion
	binary.BigEndian.PutUint64(overflow[1:9], 1)
	binary.BigEndian.PutUint64(overflow[9:17], 1)
	binary.BigEndian.PutUint64(overflow[17:25], math.MaxUint64)
	binary.BigEndian.PutUint32(overflow[25:29], math.MaxUint32)
	f.Add(overflow)

	f.Fuzz(func(t *testing.T, data []byte) {
		hdr, hdrErr := DecodeEnvelopeHeader(data)
		zc, zcErr := DecodeEnvelope(data, true)
		cp, cpErr := DecodeEnvelope(data, false)

		if (hdrErr == nil) != (zcErr == nil) || (zcErr == nil) != (cpErr == nil) {
			t.Fatalf("inconsistent error states: hdrErr=%v zcErr=%v cpErr=%v", hdrErr, zcErr, cpErr)
		}
		if zcErr != nil {
			if !errors.Is(zcErr, ErrInvalidEnvelope) {
				t.Fatalf("error %v does not wrap ErrInvalidEnvelope", zcErr)
			}
			return
		}

		if hdr.PartitionID != zc.PartitionID || hdr.OwnershipEpoch != zc.OwnershipEpoch || hdr.FirstSeq != zc.FirstSeq || hdr.BatchCount != zc.BatchCount {
			t.Fatalf("header vs decode mismatch: %+v vs %+v", hdr, zc)
		}
		if zc.GroupLSN != 0 || cp.GroupLSN != 0 {
			t.Fatalf("decoded GroupLSN must be 0")
		}
		if !bytes.Equal(zc.Payload, cp.Payload) {
			t.Fatalf("zeroCopy vs copy payload mismatch")
		}
		if len(zc.Payload) > 0 && cap(zc.Payload) != len(zc.Payload) {
			t.Fatalf("zeroCopy cap(Payload)=%d != len=%d", cap(zc.Payload), len(zc.Payload))
		}
		if _, err := zc.LastSeq(); err != nil {
			t.Fatalf("valid decoded envelope failed LastSeq: %v", err)
		}

		reencoded, err := EncodeEnvelope(zc)
		if err != nil {
			t.Fatalf("EncodeEnvelope on decoded envelope failed: %v", err)
		}
		if !bytes.Equal(reencoded, data) {
			t.Fatalf("round-trip mismatch:\n got: %x\nwant: %x", reencoded, data)
		}

		// Verify overlap-safe AppendEnvelope on a mutable copy of data.
		scratch := append([]byte(nil), data...)
		reappended, err := AppendEnvelope(scratch[:0], MutationEnvelope{
			PartitionID:    zc.PartitionID,
			OwnershipEpoch: zc.OwnershipEpoch,
			FirstSeq:       zc.FirstSeq,
			BatchCount:     zc.BatchCount,
			Payload:        scratch[EnvelopeHeaderSize:],
		})
		if err != nil {
			t.Fatalf("overlap AppendEnvelope failed: %v", err)
		}
		if !bytes.Equal(reappended, data) {
			t.Fatalf("overlap AppendEnvelope mismatch:\n got: %x\nwant: %x", reappended, data)
		}
	})
}

func BenchmarkPartitionHotValidatorsAndCodecs(b *testing.B) {
	env := MutationEnvelope{
		PartitionID:    42,
		OwnershipEpoch: 7,
		FirstSeq:       1001,
		BatchCount:     4,
		Payload:        []byte("hot-mutation-batch-payload-64-bytes-0123456789abcdefghijklmnopqr"),
	}
	raw, err := EncodeEnvelope(env)
	if err != nil {
		b.Fatal(err)
	}
	hdrBuf := make([]byte, EnvelopeHeaderSize)
	appendDst := make([]byte, 0, len(raw))

	b.Run("ValidateOwner_RejectStale", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = ValidateOwner(6, 7)
		}
	})
	b.Run("ValidateLeaseEpoch_AllowEarlier", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = ValidateLeaseEpoch(5, 7)
		}
	})
	b.Run("ValidateLeaseEpoch_RejectFuture", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = ValidateLeaseEpoch(8, 7)
		}
	})
	b.Run("ValidateContiguousNextSeq_RejectGap", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = ValidateContiguousNextSeq(10, 12)
		}
	})
	b.Run("PutEnvelopeHeader", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = PutEnvelopeHeader(hdrBuf, env)
		}
	})
	b.Run("DecodeEnvelopeHeader", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, _ = DecodeEnvelopeHeader(raw)
		}
	})
	b.Run("AppendEnvelope_Reuse", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			appendDst, _ = AppendEnvelope(appendDst[:0], env)
		}
	})
	b.Run("DecodeEnvelope_ZeroCopy", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, _ = DecodeEnvelope(raw, true)
		}
	})
	b.Run("PatchEnvelopeFirstSeq", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = PatchEnvelopeFirstSeq(raw, env.FirstSeq)
		}
	})
}
