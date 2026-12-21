package outbox

import (
	"bytes"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/stretchr/testify/require"
)

func TestLogicalPrefixDisjointness(t *testing.T) {
	t.Parallel()

	type prefixRange struct {
		name  string
		start byte
		end   byte // inclusive
	}
	ranges := []prefixRange{
		{name: "kv", start: 0x00, end: 0x0F},
		{name: "run_reserved", start: 0x30, end: 0x3F},
		{name: "idem", start: 0x40, end: 0x41},
		{name: "outbox", start: prefixSrcPending, end: prefixDstOutcome},
	}

	// Verify exact outbox range 0x50..0x55.
	require.Equal(t, byte(0x50), prefixSrcPending)
	require.Equal(t, byte(0x51), prefixSrcAnchor)
	require.Equal(t, byte(0x52), prefixSrcAckedThrough)
	require.Equal(t, byte(0x53), prefixSrcResolvedSparse)
	require.Equal(t, byte(0x54), prefixDstRetiredThrough)
	require.Equal(t, byte(0x55), prefixDstOutcome)

	owner := make(map[byte]string)
	for _, r := range ranges {
		require.LessOrEqual(t, r.start, r.end, "invalid range %s", r.name)
		for b := int(r.start); b <= int(r.end); b++ {
			if prev, exists := owner[byte(b)]; exists {
				t.Fatalf("prefix byte 0x%02x overlaps between %s and %s", b, prev, r.name)
			}
			owner[byte(b)] = r.name
		}
	}
}

func TestKeyCodecsAndOrdering(t *testing.T) {
	t.Parallel()

	// Big-endian numeric ordering for pending intent keys (destPartID, opID).
	var b1, b2, b3, b4 [pendingIntentKeyLen]byte
	k1 := encodePendingKey(&b1, 1, 1)
	k2 := encodePendingKey(&b2, 1, 255)
	k3 := encodePendingKey(&b3, 1, 256)
	k4 := encodePendingKey(&b4, 2, 1)
	require.Less(t, bytes.Compare(k1, k2), 0)
	require.Less(t, bytes.Compare(k2, k3), 0)
	require.Less(t, bytes.Compare(k3, k4), 0)

	destID, opID, err := decodePendingKey(k3)
	require.NoError(t, err)
	require.Equal(t, partition.PartitionID(1), destID)
	require.Equal(t, partition.PartitionSeq(256), opID)

	// Reject malformed pending intent keys.
	_, _, err = decodePendingKey([]byte{prefixSrcPending})
	require.ErrorIs(t, err, ErrCorruptRecord)
	var bZero [pendingIntentKeyLen]byte
	_, _, err = decodePendingKey(encodePendingKey(&bZero, 1, 0))
	require.ErrorIs(t, err, ErrCorruptRecord)
	_, _, err = decodePendingKey(encodePendingKey(&bZero, 0, 1))
	require.ErrorIs(t, err, ErrCorruptRecord)
	badPrefix := append([]byte(nil), k1...)
	badPrefix[0] = 0x51
	_, _, err = decodePendingKey(badPrefix)
	require.ErrorIs(t, err, ErrCorruptRecord)

	// AckedThrough key round-trip.
	var akBuf [ackedThroughKeyLen]byte
	ak := encodeAckedThroughKey(&akBuf, 42)
	gotDest, err := decodeAckedThroughKey(ak)
	require.NoError(t, err)
	require.Equal(t, partition.PartitionID(42), gotDest)
	_, err = decodeAckedThroughKey(encodeAckedThroughKey(&akBuf, 0))
	require.ErrorIs(t, err, ErrCorruptRecord)

	// Sparse resolved key round-trip & ordering.
	var sk1Buf, sk2Buf [srcResolvedSparseKeyLen]byte
	sk1 := encodeSrcResolvedSparseKey(&sk1Buf, 7, 10)
	sk2 := encodeSrcResolvedSparseKey(&sk2Buf, 7, 300)
	require.Less(t, bytes.Compare(sk1, sk2), 0)
	dID, rOp, err := decodeSrcResolvedSparseKey(sk2)
	require.NoError(t, err)
	require.Equal(t, partition.PartitionID(7), dID)
	require.Equal(t, partition.PartitionSeq(300), rOp)
	_, _, err = decodeSrcResolvedSparseKey(encodeSrcResolvedSparseKey(&sk1Buf, 0, 1))
	require.ErrorIs(t, err, ErrCorruptRecord)

	// RetiredThrough key round-trip.
	var rkBuf [dstRetiredThroughKeyLen]byte
	rk := encodeDstRetiredThroughKey(&rkBuf, 99)
	srcID, err := decodeDstRetiredThroughKey(rk)
	require.NoError(t, err)
	require.Equal(t, partition.PartitionID(99), srcID)
	_, err = decodeDstRetiredThroughKey(encodeDstRetiredThroughKey(&rkBuf, 0))
	require.ErrorIs(t, err, ErrCorruptRecord)

	// Destination outcome key round-trip & ordering.
	var ok1Buf, ok2Buf [dstOutcomeKeyLen]byte
	ok1 := encodeDstOutcomeKey(&ok1Buf, 5, 1)
	ok2 := encodeDstOutcomeKey(&ok2Buf, 5, 1000)
	require.Less(t, bytes.Compare(ok1, ok2), 0)
	sID, oOp, err := decodeDstOutcomeKey(ok2)
	require.NoError(t, err)
	require.Equal(t, partition.PartitionID(5), sID)
	require.Equal(t, partition.PartitionSeq(1000), oOp)
	_, _, err = decodeDstOutcomeKey(encodeDstOutcomeKey(&ok1Buf, 5, 0))
	require.ErrorIs(t, err, ErrCorruptRecord)

	// Seq value round-trip.
	var svBuf [seqValueLen]byte
	sv := encodeSeqValue(&svBuf, 123456789)
	gotSeq, err := decodeSeqValue(sv)
	require.NoError(t, err)
	require.Equal(t, partition.PartitionSeq(123456789), gotSeq)
	_, err = decodeSeqValue([]byte{1, 2, 3})
	require.ErrorIs(t, err, ErrCorruptRecord)
}

func TestIntentAndOutcomeCodecs(t *testing.T) {
	t.Parallel()

	intent := Intent{
		Key:        OpKey{SourcePartID: 11, SourceOpID: 22},
		DestPartID: 33,
		Kind:       OpKindNoop,
		AnchorKey:  []byte("run-abc"),
		Payload:    []byte{1, 2, 3, 4, 5, 6, 7, 8},
	}
	raw, err := EncodeIntent(intent)
	require.NoError(t, err)

	decoded, err := DecodeIntent(raw)
	require.NoError(t, err)
	require.Equal(t, intent, decoded)

	// Mutating raw must not alias decoded slices.
	raw[len(raw)-1] ^= 0xFF
	require.Equal(t, byte(8), decoded.Payload[7])

	// Trailing bytes must be rejected.
	raw2, err := EncodeIntent(intent)
	require.NoError(t, err)
	_, err = DecodeIntent(append(raw2, 0x00))
	require.ErrorIs(t, err, ErrCorruptRecord)

	// Bad version rejected.
	badVer := append([]byte(nil), raw2...)
	badVer[0] = 99
	_, err = DecodeIntent(badVer)
	require.ErrorIs(t, err, ErrCorruptRecord)

	// Invalid intent rejected on encode (including AnchorKey > MaxAnchorKeyBytes).
	_, err = EncodeIntent(Intent{Key: OpKey{SourcePartID: 0, SourceOpID: 1}, DestPartID: 2, Kind: 1})
	require.ErrorIs(t, err, ErrInvalidOpKey)
	_, err = EncodeIntent(Intent{Key: OpKey{SourcePartID: 1, SourceOpID: 1}, DestPartID: 0, Kind: 1})
	require.ErrorIs(t, err, ErrInvalidIntent)
	_, err = EncodeIntent(Intent{Key: OpKey{SourcePartID: 1, SourceOpID: 1}, DestPartID: 2, Kind: 0})
	require.ErrorIs(t, err, ErrInvalidIntent)
	_, err = EncodeIntent(Intent{
		Key:        OpKey{SourcePartID: 1, SourceOpID: 1},
		DestPartID: 2,
		Kind:       OpKindNoop,
		AnchorKey:  make([]byte, MaxAnchorKeyBytes+1),
	})
	require.ErrorIs(t, err, ErrInvalidIntent)

	// Outcome round-trip (Accepted & Rejected).
	for _, out := range []Outcome{
		Accepted(),
		Accepted([]byte("meta-1")),
		Rejected(7),
		Rejected(42, []byte("owner-run-9")),
	} {
		b, encErr := EncodeOutcome(out)
		require.NoError(t, encErr)
		got, decErr := DecodeOutcome(b)
		require.NoError(t, decErr)
		require.Equal(t, out, got)

		// Trailing byte rejected.
		_, decErr = DecodeOutcome(append(b, 0x01))
		require.ErrorIs(t, decErr, ErrCorruptRecord)
	}

	// Invalid outcome code rejected.
	_, err = EncodeOutcome(Outcome{Code: 0})
	require.ErrorIs(t, err, ErrInvalidOutcome)
}

func FuzzDecodeIntent(f *testing.F) {
	seed, err := EncodeIntent(Intent{
		Key:        OpKey{SourcePartID: 1, SourceOpID: 2},
		DestPartID: 3,
		Kind:       OpKindNoop,
		AnchorKey:  []byte("anchor"),
		Payload:    []byte("payload"),
	})
	if err != nil {
		f.Fatal(err)
	}
	f.Add(seed)
	f.Add([]byte{})
	f.Add(seed[:len(seed)-1])
	f.Add(append(append([]byte(nil), seed...), 0xFF))

	f.Fuzz(func(t *testing.T, data []byte) {
		intent, decErr := DecodeIntent(data)
		if decErr != nil {
			return
		}
		reencoded, encErr := EncodeIntent(intent)
		if encErr != nil {
			t.Fatalf("re-encode decoded intent failed: %v", encErr)
		}
		if !bytes.Equal(data, reencoded) {
			t.Fatalf("non-canonical intent round-trip: in=%x out=%x", data, reencoded)
		}
		roundTripped, decErr2 := DecodeIntent(reencoded)
		if decErr2 != nil {
			t.Fatalf("second decode failed: %v", decErr2)
		}
		if roundTripped.Key != intent.Key ||
			roundTripped.DestPartID != intent.DestPartID ||
			roundTripped.Kind != intent.Kind ||
			!bytes.Equal(roundTripped.AnchorKey, intent.AnchorKey) ||
			!bytes.Equal(roundTripped.Payload, intent.Payload) {
			t.Fatalf("intent mismatch after round-trip: %+v != %+v", roundTripped, intent)
		}
	})
}

func FuzzDecodeOutcome(f *testing.F) {
	seed1, err := EncodeOutcome(Accepted([]byte("ok")))
	if err != nil {
		f.Fatal(err)
	}
	seed2, err := EncodeOutcome(Rejected(17, []byte("dup")))
	if err != nil {
		f.Fatal(err)
	}
	f.Add(seed1)
	f.Add(seed2)
	f.Add([]byte{})
	f.Add(seed1[:len(seed1)-1])
	f.Add(append(append([]byte(nil), seed2...), 0x00))

	f.Fuzz(func(t *testing.T, data []byte) {
		out, decErr := DecodeOutcome(data)
		if decErr != nil {
			return
		}
		reencoded, encErr := EncodeOutcome(out)
		if encErr != nil {
			t.Fatalf("re-encode decoded outcome failed: %v", encErr)
		}
		if !bytes.Equal(data, reencoded) {
			t.Fatalf("non-canonical outcome round-trip: in=%x out=%x", data, reencoded)
		}
		roundTripped, decErr2 := DecodeOutcome(reencoded)
		if decErr2 != nil {
			t.Fatalf("second decode failed: %v", decErr2)
		}
		if roundTripped.Code != out.Code ||
			roundTripped.Reason != out.Reason ||
			!bytes.Equal(roundTripped.Meta, out.Meta) {
			t.Fatalf("outcome mismatch after round-trip: %+v != %+v", roundTripped, out)
		}
	})
}
