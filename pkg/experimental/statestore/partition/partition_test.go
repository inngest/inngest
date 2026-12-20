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

func TestValidateNextSeq(t *testing.T) {
	valid := [][2]PartitionSeq{
		{0, 1},
		{1, 2},
		{5, 100},
		{math.MaxUint64 - 1, math.MaxUint64},
	}
	for _, pair := range valid {
		if err := ValidateNextSeq(pair[0], pair[1]); err != nil {
			t.Fatalf("ValidateNextSeq(%d, %d) unexpected error: %v", pair[0], pair[1], err)
		}
	}

	invalid := [][2]PartitionSeq{
		{0, 0},
		{1, 0},
		{1, 1},
		{10, 9},
		{math.MaxUint64, math.MaxUint64},
		{math.MaxUint64, 0},
	}
	for _, pair := range invalid {
		err := ValidateNextSeq(pair[0], pair[1])
		if !errors.Is(err, ErrNonMonotonicPartitionSeq) {
			t.Fatalf("ValidateNextSeq(%d, %d) = %v, want ErrNonMonotonicPartitionSeq", pair[0], pair[1], err)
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

func TestSequencer(t *testing.T) {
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
		{name: "empty", raw: func() []byte { return nil }, wantErr: ErrInvalidEnvelope},
		{name: "truncated_header", raw: func() []byte { return clone(validRaw[:EnvelopeHeaderSize-1]) }, wantErr: ErrInvalidEnvelope},
		{name: "bad_magic", raw: func() []byte { b := clone(validRaw); b[0] = 'X'; return b }, wantErr: ErrInvalidEnvelope},
		{name: "version_zero", raw: func() []byte { b := clone(validRaw); b[4] = 0; return b }, wantErr: ErrInvalidEnvelope},
		{name: "future_version", raw: func() []byte { b := clone(validRaw); b[4] = 2; return b }, wantErr: ErrInvalidEnvelope},
		{name: "reserved_byte_5", raw: func() []byte { b := clone(validRaw); b[5] = 1; return b }, wantErr: ErrInvalidEnvelope},
		{name: "reserved_byte_6", raw: func() []byte { b := clone(validRaw); b[6] = 1; return b }, wantErr: ErrInvalidEnvelope},
		{name: "reserved_byte_7", raw: func() []byte { b := clone(validRaw); b[7] = 1; return b }, wantErr: ErrInvalidEnvelope},
		{name: "truncated_payload", raw: func() []byte { return clone(validRaw[:len(validRaw)-1]) }, wantErr: ErrInvalidEnvelope},
		{name: "trailing_garbage", raw: func() []byte { return append(clone(validRaw), 0x00) }, wantErr: ErrInvalidEnvelope},
		{name: "payload_len_too_large", raw: func() []byte {
			b := clone(validRaw)
			binary.LittleEndian.PutUint32(b[36:40], uint32(len(validEnv.Payload)+1))
			return b
		}, wantErr: ErrInvalidEnvelope},
		{name: "zero_partition_id", raw: func() []byte {
			b := clone(validRaw)
			binary.LittleEndian.PutUint64(b[8:16], 0)
			return b
		}, wantErr: ErrInvalidPartitionID},
		{name: "zero_epoch", raw: func() []byte {
			b := clone(validRaw)
			binary.LittleEndian.PutUint64(b[16:24], 0)
			return b
		}, wantErr: ErrInvalidOwnershipEpoch},
		{name: "zero_first_seq", raw: func() []byte {
			b := clone(validRaw)
			binary.LittleEndian.PutUint64(b[24:32], 0)
			return b
		}, wantErr: ErrInvalidPartitionSeq},
		{name: "zero_batch_count", raw: func() []byte {
			b := clone(validRaw)
			binary.LittleEndian.PutUint32(b[32:36], 0)
			return b
		}, wantErr: ErrInvalidBatchCount},
		{name: "seq_overflow", raw: func() []byte {
			b := clone(validRaw)
			binary.LittleEndian.PutUint64(b[24:32], math.MaxUint64-1)
			binary.LittleEndian.PutUint32(b[32:36], 3)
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

func TestEnvelopeHotCodecZeroAllocs(t *testing.T) {
	env := MutationEnvelope{
		PartitionID:    123,
		OwnershipEpoch: 4,
		FirstSeq:       5678,
		BatchCount:     8,
		Payload:        []byte("steady-state-hot-batch-payload"),
	}
	dst := make([]byte, 0, EnvelopeHeaderSize+len(env.Payload))

	appendAllocs := testing.AllocsPerRun(1000, func() {
		var err error
		dst, err = AppendEnvelope(dst[:0], env)
		if err != nil {
			t.Fatal(err)
		}
	})
	if appendAllocs != 0 {
		t.Fatalf("AppendEnvelope allocs/op = %v, want 0", appendAllocs)
	}

	raw, err := EncodeEnvelope(env)
	if err != nil {
		t.Fatalf("EncodeEnvelope: %v", err)
	}
	decodeAllocs := testing.AllocsPerRun(1000, func() {
		got, err := DecodeEnvelope(raw, true)
		if err != nil {
			t.Fatal(err)
		}
		if got.FirstSeq != env.FirstSeq {
			t.Fatal("unexpected seq")
		}
	})
	if decodeAllocs != 0 {
		t.Fatalf("DecodeEnvelope(zeroCopy=true) allocs/op = %v, want 0", decodeAllocs)
	}
}
