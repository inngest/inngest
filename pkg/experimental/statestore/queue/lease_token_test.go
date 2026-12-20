package queue

import (
	"encoding/binary"
	"errors"
	"math"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
)

func mustLocalVolatile(t *testing.T, termTag uint8, seq uint64) uint64 {
	t.Helper()
	tok, err := FormatLocalVolatileToken(termTag, seq)
	if err != nil {
		t.Fatalf("FormatLocalVolatileToken(%d, %d): %v", termTag, seq, err)
	}
	return tok
}

func mustLocalReplicated(t *testing.T, seq uint64) uint64 {
	t.Helper()
	tok, err := FormatLocalReplicatedToken(seq)
	if err != nil {
		t.Fatalf("FormatLocalReplicatedToken(%d): %v", seq, err)
	}
	return tok
}

func TestLegacyV1LeaseTokenHelpersUnchanged(t *testing.T) {
	prefix := LeaseTokenPrefixForShard(17)
	if got := ShardIDFromLeaseToken(prefix | 123); got != 17 {
		t.Fatalf("ShardIDFromLeaseToken = %d, want 17", got)
	}
	vtok := FormatVolatileLeaseToken(prefix, 0x5A, 999)
	if !IsVolatileLeaseToken(vtok) {
		t.Fatal("expected volatile legacy token")
	}
	if got := ShardIDFromLeaseToken(vtok); got != 17 {
		t.Fatalf("volatile ShardIDFromLeaseToken = %d, want 17", got)
	}
	if got := TermTagFromVolatileLeaseToken(vtok); got != 0x5A {
		t.Fatalf("TermTagFromVolatileLeaseToken = 0x%x, want 0x5A", got)
	}
	if IsVolatileLeaseToken(prefix | 999) {
		t.Fatal("replicated legacy token must not be marked volatile")
	}
}

func TestLocalLeaseTokenBitLayoutAndFailClosedBounds(t *testing.T) {
	if LocalLeaseTokenVolatileBit != uint64(1)<<63 {
		t.Fatalf("LocalLeaseTokenVolatileBit = 0x%x, want bit 63", LocalLeaseTokenVolatileBit)
	}
	if LocalLeaseTokenVolatileSeqMask != (uint64(1)<<55)-1 {
		t.Fatalf("LocalLeaseTokenVolatileSeqMask = 0x%x, want 55-bit mask", LocalLeaseTokenVolatileSeqMask)
	}

	// Valid volatile tokens: bit 63 set, 8-bit term tag in [62:55], 55-bit seq in [54:0].
	for _, tc := range []struct {
		termTag uint8
		seq     uint64
	}{
		{termTag: 0, seq: 1},
		{termTag: 1, seq: 42},
		{termTag: 0xA5, seq: uint64(1) << 40}, // exceeds v1 35-bit limit
		{termTag: 0xFF, seq: LocalLeaseTokenVolatileSeqMask},
	} {
		tok := mustLocalVolatile(t, tc.termTag, tc.seq)
		if !IsLocalVolatileToken(tok) {
			t.Fatalf("FormatLocalVolatileToken(%d, %d) not marked volatile: 0x%x", tc.termTag, tc.seq, tok)
		}
		if gotTag := TermTagFromLocalVolatileToken(tok); gotTag != tc.termTag {
			t.Fatalf("TermTag = 0x%x, want 0x%x", gotTag, tc.termTag)
		}
		if gotSeq := tok & LocalLeaseTokenVolatileSeqMask; gotSeq != tc.seq {
			t.Fatalf("seq = 0x%x, want 0x%x", gotSeq, tc.seq)
		}
	}

	// Invalid volatile sequences must fail closed with ErrInvalidLeaseToken (no 0->1 aliasing or truncation).
	for _, badSeq := range []uint64{
		0,
		LocalLeaseTokenVolatileSeqMask + 1,
		LocalLeaseTokenVolatileSeqMask + 2,
		math.MaxUint64,
	} {
		if tok, err := FormatLocalVolatileToken(0x11, badSeq); !errors.Is(err, ErrInvalidLeaseToken) || tok != 0 {
			t.Fatalf("FormatLocalVolatileToken(0x11, 0x%x) = (0x%x, %v), want (0, ErrInvalidLeaseToken)", badSeq, tok, err)
		}
	}

	// Valid replicated tokens: bit 63 clear, 63-bit seq in [62:0].
	for _, seq := range []uint64{
		1,
		uint64(1) << 50, // exceeds v1 43-bit limit
		LocalLeaseTokenReplicatedSeqMask,
	} {
		tok := mustLocalReplicated(t, seq)
		if IsLocalVolatileToken(tok) {
			t.Fatalf("FormatLocalReplicatedToken(%d) unexpectedly marked volatile: 0x%x", seq, tok)
		}
		if tok != seq {
			t.Fatalf("FormatLocalReplicatedToken(%d) = 0x%x, want 0x%x", seq, tok, seq)
		}
	}

	// Invalid replicated sequences (including 0, mask+1, and passing a volatile token) must fail closed.
	volTok := mustLocalVolatile(t, 0x22, 777)
	for _, badSeq := range []uint64{
		0,
		LocalLeaseTokenReplicatedSeqMask + 1,
		volTok,
		math.MaxUint64,
	} {
		if tok, err := FormatLocalReplicatedToken(badSeq); !errors.Is(err, ErrInvalidLeaseToken) || tok != 0 {
			t.Fatalf("FormatLocalReplicatedToken(0x%x) = (0x%x, %v), want (0, ErrInvalidLeaseToken)", badSeq, tok, err)
		}
	}
}

func TestLogicalLeaseTokenValidationEpochFencingAndPartitionCheck(t *testing.T) {
	validRep := LogicalLeaseToken{
		PartitionID:    10,
		OwnershipEpoch: 3,
		Token:          mustLocalReplicated(t, 42),
	}
	if !validRep.Valid() {
		t.Fatal("expected replicated LogicalLeaseToken to be valid")
	}

	validVol := LogicalLeaseToken{
		PartitionID:    10,
		OwnershipEpoch: 3,
		Token:          mustLocalVolatile(t, 7, uint64(1)<<45),
	}
	if !validVol.Valid() {
		t.Fatal("expected volatile LogicalLeaseToken to be valid")
	}

	invalid := []LogicalLeaseToken{
		{PartitionID: 0, OwnershipEpoch: 1, Token: 1},
		{PartitionID: 1, OwnershipEpoch: 0, Token: 1},
		{PartitionID: 1, OwnershipEpoch: 1, Token: 0},
		{PartitionID: 1, OwnershipEpoch: 1, Token: LocalLeaseTokenVolatileBit}, // volatile bit with zero seq
		{PartitionID: 1, OwnershipEpoch: 1, Token: LocalLeaseTokenVolatileBit | (uint64(0xFF) << LocalLeaseTokenTermShift)},
	}
	for i, tok := range invalid {
		if tok.Valid() {
			t.Fatalf("case %d (%+v): Valid() = true, want false", i, tok)
		}
	}

	// Directional epoch fencing: got < want -> Stale (terminal), got > want -> Future (retryable redirect).
	if err := validRep.ValidateEpoch(3); err != nil {
		t.Fatalf("ValidateEpoch(3) unexpected error: %v", err)
	}
	staleErr := validRep.ValidateEpoch(4)
	if !errors.Is(staleErr, partition.ErrStaleOwnershipEpoch) || !errors.Is(staleErr, partition.ErrOwnershipEpochMismatch) || errors.Is(staleErr, partition.ErrFutureOwnershipEpoch) {
		t.Fatalf("ValidateEpoch(4) = %v, want ErrStaleOwnershipEpoch + ErrOwnershipEpochMismatch (not Future)", staleErr)
	}
	futureErr := validRep.ValidateEpoch(2)
	if !errors.Is(futureErr, partition.ErrFutureOwnershipEpoch) || !errors.Is(futureErr, partition.ErrOwnershipEpochMismatch) || errors.Is(futureErr, partition.ErrStaleOwnershipEpoch) {
		t.Fatalf("ValidateEpoch(2) = %v, want ErrFutureOwnershipEpoch + ErrOwnershipEpochMismatch (not Stale)", futureErr)
	}
	if err := validRep.ValidateEpoch(0); !errors.Is(err, partition.ErrInvalidOwnershipEpoch) {
		t.Fatalf("ValidateEpoch(0) = %v, want partition.ErrInvalidOwnershipEpoch", err)
	}

	// ValidateForPartition combines structural validity, PartitionID match, and directional epoch fencing.
	if err := validRep.ValidateForPartition(10, 3); err != nil {
		t.Fatalf("ValidateForPartition(10, 3) unexpected error: %v", err)
	}
	if err := validVol.ValidateForPartition(10, 3); err != nil {
		t.Fatalf("validVol.ValidateForPartition(10, 3) unexpected error: %v", err)
	}
	if err := validRep.ValidateForPartition(0, 3); !errors.Is(err, ErrInvalidLease) || !errors.Is(err, partition.ErrInvalidPartitionID) {
		t.Fatalf("ValidateForPartition(0, 3) = %v, want ErrInvalidLease + ErrInvalidPartitionID", err)
	}
	if err := (LogicalLeaseToken{PartitionID: 10, OwnershipEpoch: 3, Token: 0}).ValidateForPartition(10, 3); !errors.Is(err, ErrInvalidLease) {
		t.Fatalf("ValidateForPartition(invalid token) = %v, want ErrInvalidLease", err)
	}
	if err := validRep.ValidateForPartition(11, 3); !errors.Is(err, ErrInvalidLease) || !errors.Is(err, partition.ErrPartitionMismatch) {
		t.Fatalf("ValidateForPartition(11, 3) = %v, want ErrInvalidLease + ErrPartitionMismatch", err)
	}
	if err := validRep.ValidateForPartition(10, 4); !errors.Is(err, partition.ErrStaleOwnershipEpoch) {
		t.Fatalf("ValidateForPartition(10, 4) = %v, want ErrStaleOwnershipEpoch", err)
	}
	// Crucial P1-3 guard: a lagging server (currentEpoch < token.OwnershipEpoch)
	// must surface ErrFutureOwnershipEpoch and NOT ErrInvalidLease so callers
	// redirect/retry instead of killing a valid post-cutover lease.
	lagErr := validRep.ValidateForPartition(10, 2)
	if !errors.Is(lagErr, partition.ErrFutureOwnershipEpoch) || errors.Is(lagErr, ErrInvalidLease) {
		t.Fatalf("ValidateForPartition(10, 2) = %v, want ErrFutureOwnershipEpoch (not ErrInvalidLease)", lagErr)
	}
}

func TestLogicalLeaseTokenCodec(t *testing.T) {
	cases := []LogicalLeaseToken{
		{
			PartitionID:    1,
			OwnershipEpoch: 1,
			Token:          mustLocalReplicated(t, 1),
		},
		{
			PartitionID:    math.MaxUint64,
			OwnershipEpoch: math.MaxUint64,
			Token:          mustLocalVolatile(t, 0xEE, LocalLeaseTokenVolatileSeqMask),
		},
		{
			PartitionID:    0x0102030405060708,
			OwnershipEpoch: 0x1112131415161718,
			Token:          mustLocalReplicated(t, 0x2122232425262728),
		},
	}

	for i, want := range cases {
		raw, err := EncodeLogicalLeaseToken(want)
		if err != nil {
			t.Fatalf("case %d EncodeLogicalLeaseToken: %v", i, err)
		}
		if len(raw) != LogicalLeaseTokenEncodedSize {
			t.Fatalf("case %d len = %d, want %d", i, len(raw), LogicalLeaseTokenEncodedSize)
		}
		// Verify exact little-endian wire layout.
		if gotPID := binary.LittleEndian.Uint64(raw[0:8]); gotPID != uint64(want.PartitionID) {
			t.Fatalf("case %d wire PartitionID = 0x%x, want 0x%x", i, gotPID, uint64(want.PartitionID))
		}
		if gotEpoch := binary.LittleEndian.Uint64(raw[8:16]); gotEpoch != uint64(want.OwnershipEpoch) {
			t.Fatalf("case %d wire OwnershipEpoch = 0x%x, want 0x%x", i, gotEpoch, uint64(want.OwnershipEpoch))
		}
		if gotTok := binary.LittleEndian.Uint64(raw[16:24]); gotTok != want.Token {
			t.Fatalf("case %d wire Token = 0x%x, want 0x%x", i, gotTok, want.Token)
		}

		got, err := DecodeLogicalLeaseToken(raw)
		if err != nil {
			t.Fatalf("case %d DecodeLogicalLeaseToken: %v", i, err)
		}
		if got != want {
			t.Fatalf("case %d round-trip = %+v, want %+v", i, got, want)
		}
	}

	// Reject invalid encode inputs.
	if _, err := EncodeLogicalLeaseToken(LogicalLeaseToken{}); !errors.Is(err, ErrInvalidLease) {
		t.Fatalf("EncodeLogicalLeaseToken(zero) = %v, want ErrInvalidLease", err)
	}

	// Reject malformed decode inputs.
	badInputs := [][]byte{
		nil,
		make([]byte, 23),
		make([]byte, 25),
		make([]byte, 24), // all zeroes
	}
	for i, b := range badInputs {
		if _, err := DecodeLogicalLeaseToken(b); !errors.Is(err, ErrInvalidLease) {
			t.Fatalf("bad input %d DecodeLogicalLeaseToken = %v, want ErrInvalidLease", i, err)
		}
	}

	// Reject valid-length buffer with volatile bit set and zero seq.
	buf := make([]byte, LogicalLeaseTokenEncodedSize)
	binary.LittleEndian.PutUint64(buf[0:8], 1)
	binary.LittleEndian.PutUint64(buf[8:16], 1)
	binary.LittleEndian.PutUint64(buf[16:24], LocalLeaseTokenVolatileBit)
	if _, err := DecodeLogicalLeaseToken(buf); !errors.Is(err, ErrInvalidLease) {
		t.Fatalf("DecodeLogicalLeaseToken(volatile zero seq) = %v, want ErrInvalidLease", err)
	}
}

func TestLogicalLeaseTokenCodecZeroAllocs(t *testing.T) {
	tok := LogicalLeaseToken{
		PartitionID:    42,
		OwnershipEpoch: 9,
		Token:          mustLocalVolatile(t, 3, 123456),
	}
	dst := make([]byte, 0, LogicalLeaseTokenEncodedSize)

	appendAllocs := testing.AllocsPerRun(1000, func() {
		var err error
		dst, err = AppendLogicalLeaseToken(dst[:0], tok)
		if err != nil {
			t.Fatal(err)
		}
	})
	if appendAllocs != 0 {
		t.Fatalf("AppendLogicalLeaseToken allocs/op = %v, want 0", appendAllocs)
	}

	decodeAllocs := testing.AllocsPerRun(1000, func() {
		got, err := DecodeLogicalLeaseToken(dst)
		if err != nil {
			t.Fatal(err)
		}
		if got != tok {
			t.Fatal("mismatch")
		}
	})
	if decodeAllocs != 0 {
		t.Fatalf("DecodeLogicalLeaseToken allocs/op = %v, want 0", decodeAllocs)
	}
}

func TestLegacyShardLeaseTokenBridge(t *testing.T) {
	// Shard 0, middle shard, and max 20-bit shard must all round-trip cleanly
	// for both replicated and volatile tokens.
	shards := []uint32{0, 17, uint32(MaxLeaseTokenShardID)}
	for _, shardID := range shards {
		prefix := LeaseTokenPrefixForShard(shardID)
		partID := partition.PartitionID(uint64(shardID) + 1)
		const epoch partition.OwnershipEpoch = 5

		// Replicated round-trip (including max 43-bit seq).
		for _, seq := range []uint64{1, 987654321, LeaseTokenReplicatedSeqMask} {
			legacy := prefix | seq
			logical, err := FromLegacyShardLeaseToken(legacy, partID, epoch)
			if err != nil {
				t.Fatalf("shard %d replicated seq %d FromLegacy: %v", shardID, seq, err)
			}
			if logical.PartitionID != partID || logical.OwnershipEpoch != epoch {
				t.Fatalf("unexpected logical identity: %+v", logical)
			}
			if IsLocalVolatileToken(logical.Token) || logical.Token != seq {
				t.Fatalf("unexpected local replicated token: 0x%x, want 0x%x", logical.Token, seq)
			}
			back, err := ToLegacyShardLeaseToken(logical, shardID)
			if err != nil {
				t.Fatalf("shard %d replicated seq %d ToLegacy: %v", shardID, seq, err)
			}
			if back != legacy {
				t.Fatalf("shard %d replicated round-trip = 0x%x, want 0x%x", shardID, back, legacy)
			}
		}

		// Volatile round-trip (including max 35-bit seq and full 8-bit term tag).
		for _, tc := range []struct {
			tag uint8
			seq uint64
		}{
			{tag: 0, seq: 1},
			{tag: 0x5C, seq: 123456789},
			{tag: 0xFF, seq: LeaseTokenVolatileSeqMask},
		} {
			legacy := FormatVolatileLeaseToken(prefix, tc.tag, tc.seq)
			logical, err := FromLegacyShardLeaseToken(legacy, partID, epoch)
			if err != nil {
				t.Fatalf("shard %d volatile (%d,%d) FromLegacy: %v", shardID, tc.tag, tc.seq, err)
			}
			if !IsLocalVolatileToken(logical.Token) {
				t.Fatalf("expected volatile local token")
			}
			if gotTag := TermTagFromLocalVolatileToken(logical.Token); gotTag != tc.tag {
				t.Fatalf("termTag = 0x%x, want 0x%x", gotTag, tc.tag)
			}
			if gotSeq := logical.Token & LocalLeaseTokenVolatileSeqMask; gotSeq != tc.seq {
				t.Fatalf("seq = 0x%x, want 0x%x", gotSeq, tc.seq)
			}
			back, err := ToLegacyShardLeaseToken(logical, shardID)
			if err != nil {
				t.Fatalf("shard %d volatile (%d,%d) ToLegacy: %v", shardID, tc.tag, tc.seq, err)
			}
			if back != legacy {
				t.Fatalf("shard %d volatile round-trip = 0x%x, want 0x%x", shardID, back, legacy)
			}
		}
	}

	// Error cases for FromLegacyShardLeaseToken.
	if _, err := FromLegacyShardLeaseToken(1, 0, 1); !errors.Is(err, ErrInvalidLease) || !errors.Is(err, partition.ErrInvalidPartitionID) {
		t.Fatalf("FromLegacy(zero partitionID) = %v, want ErrInvalidLease + ErrInvalidPartitionID", err)
	}
	if _, err := FromLegacyShardLeaseToken(1, 1, 0); !errors.Is(err, ErrInvalidLease) || !errors.Is(err, partition.ErrInvalidOwnershipEpoch) {
		t.Fatalf("FromLegacy(zero epoch) = %v, want ErrInvalidLease + ErrInvalidOwnershipEpoch", err)
	}
	if _, err := FromLegacyShardLeaseToken(LeaseTokenPrefixForShard(5), 1, 1); !errors.Is(err, ErrInvalidLease) {
		t.Fatalf("FromLegacy(zero replicated seq) = %v, want ErrInvalidLease", err)
	}
	if _, err := FromLegacyShardLeaseToken(LeaseTokenPrefixForShard(5)|LeaseTokenVolatileBit, 1, 1); !errors.Is(err, ErrInvalidLease) {
		t.Fatalf("FromLegacy(zero volatile seq) = %v, want ErrInvalidLease", err)
	}

	// Error cases for ToLegacyShardLeaseToken (must fail closed without truncating).
	if _, err := ToLegacyShardLeaseToken(LogicalLeaseToken{}, 1); !errors.Is(err, ErrInvalidLease) {
		t.Fatalf("ToLegacy(invalid token) = %v, want ErrInvalidLease", err)
	}
	validTok := LogicalLeaseToken{PartitionID: 1, OwnershipEpoch: 1, Token: mustLocalReplicated(t, 1)}
	if _, err := ToLegacyShardLeaseToken(validTok, uint32(MaxLeaseTokenShardID+1)); !errors.Is(err, ErrInvalidLease) {
		t.Fatalf("ToLegacy(shardID overflow) = %v, want ErrInvalidLease", err)
	}
	wideVol := LogicalLeaseToken{
		PartitionID:    1,
		OwnershipEpoch: 1,
		Token:          mustLocalVolatile(t, 1, LeaseTokenVolatileSeqMask+1),
	}
	if _, err := ToLegacyShardLeaseToken(wideVol, 1); !errors.Is(err, ErrInvalidLease) {
		t.Fatalf("ToLegacy(volatile seq > 35 bits) = %v, want ErrInvalidLease", err)
	}
	wideRep := LogicalLeaseToken{
		PartitionID:    1,
		OwnershipEpoch: 1,
		Token:          mustLocalReplicated(t, LeaseTokenReplicatedSeqMask+1),
	}
	if _, err := ToLegacyShardLeaseToken(wideRep, 1); !errors.Is(err, ErrInvalidLease) {
		t.Fatalf("ToLegacy(replicated seq > 43 bits) = %v, want ErrInvalidLease", err)
	}
}
