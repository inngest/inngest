package queue

import (
	"bytes"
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

func mustLocalReplicated(t *testing.T, claimSeq partition.PartitionSeq) uint64 {
	t.Helper()
	tok, err := FormatLocalReplicatedToken(claimSeq)
	if err != nil {
		t.Fatalf("FormatLocalReplicatedToken(%d): %v", claimSeq, err)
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

func TestLegacyShardTokensDisjointFromV2LocalTokens(t *testing.T) {
	if MaxLegacyLeaseShardID != 0xFFFF {
		t.Fatalf("MaxLegacyLeaseShardID = 0x%x, want 0xFFFF", MaxLegacyLeaseShardID)
	}
	if MaxLegacyLeaseShardID > MaxLeaseTokenShardID {
		t.Fatalf("MaxLegacyLeaseShardID (0x%x) > MaxLeaseTokenShardID (0x%x)", MaxLegacyLeaseShardID, MaxLeaseTokenShardID)
	}

	// Exhaustively verify every valid legacy shardID (0..0xFFFF) produces bits
	// [63:60] == 0x0 and can NEVER pass any v2 local token predicate/parser.
	for sid := uint32(0); uint64(sid) <= MaxLegacyLeaseShardID; sid++ {
		prefix := LeaseTokenPrefixForShard(sid)
		if prefix&LocalLeaseTokenKindMask != 0 {
			t.Fatalf("shard %d prefix 0x%016x has non-zero v2 kind nibble", sid, prefix)
		}

		samples := [...]uint64{
			prefix | 1,
			prefix | LeaseTokenReplicatedSeqMask,
			prefix | LeaseTokenSeqMask,
			FormatVolatileLeaseToken(prefix, 0x00, 1),
			FormatVolatileLeaseToken(prefix, 0xFF, LeaseTokenVolatileSeqMask),
		}
		for _, tok := range samples {
			if gotSID := ShardIDFromLeaseToken(tok); gotSID != sid {
				t.Fatalf("ShardIDFromLeaseToken(0x%016x) = %d, want %d", tok, gotSID, sid)
			}
			if IsValidLocalToken(tok) || IsLocalReplicatedToken(tok) || IsLocalVolatileToken(tok) {
				t.Fatalf("legacy token 0x%016x (shard %d) unexpectedly passed v2 local token predicate", tok, sid)
			}
			if _, ok := ParseLocalReplicatedToken(tok); ok {
				t.Fatalf("ParseLocalReplicatedToken unexpectedly accepted legacy token 0x%016x (shard %d)", tok, sid)
			}
			if _, _, ok := ParseLocalVolatileToken(tok); ok {
				t.Fatalf("ParseLocalVolatileToken unexpectedly accepted legacy token 0x%016x (shard %d)", tok, sid)
			}
		}
	}

	// Out-of-range legacy shardIDs (including 0x10000..0x2FFFF that would collide
	// with v2 tags 0x1 and 0x2) must panic rather than silently aliasing.
	for _, badShard := range []uint32{0x10000, 0x10001, 0x1FFFF, 0x20000, 0x2FFFF, 0xFFFFF, math.MaxUint32} {
		func() {
			defer func() {
				if r := recover(); r == nil {
					t.Fatalf("LeaseTokenPrefixForShard(0x%x) did not panic", badShard)
				}
			}()
			_ = LeaseTokenPrefixForShard(badShard)
		}()
	}

	// FormatVolatileLeaseToken must panic if caller supplies a prefix with v2
	// tag bits [63:60] set.
	for _, badPrefix := range []uint64{
		LocalLeaseTokenKindReplicated,
		LocalLeaseTokenKindVolatile,
		uint64(0xF) << LocalLeaseTokenKindShift,
	} {
		func() {
			defer func() {
				if r := recover(); r == nil {
					t.Fatalf("FormatVolatileLeaseToken(0x%016x, ...) did not panic", badPrefix)
				}
			}()
			_ = FormatVolatileLeaseToken(badPrefix, 1, 1)
		}()
	}

	// Conversely, valid v2 local tokens always extract ShardID > MaxLegacyLeaseShardID,
	// so legacy shard routers can never confuse a v2 token with a valid legacy shard.
	for _, v2Tok := range []uint64{
		mustLocalReplicated(t, 1),
		mustLocalReplicated(t, partition.PartitionSeq(LocalLeaseTokenReplicatedSeqMask)),
		mustLocalVolatile(t, 0, 1),
		mustLocalVolatile(t, 0xFF, LocalLeaseTokenVolatileSeqMask),
	} {
		if sid := ShardIDFromLeaseToken(v2Tok); uint64(sid) <= MaxLegacyLeaseShardID {
			t.Fatalf("v2 token 0x%016x aliased to valid legacy shardID 0x%x", v2Tok, sid)
		}
	}
}

func TestLocalLeaseTokenVersionTagsAndBounds(t *testing.T) {
	if LocalLeaseTokenKindShift != 60 || LocalLeaseTokenKindMask != uint64(0xF)<<60 {
		t.Fatalf("unexpected kind shift/mask: %d / 0x%x", LocalLeaseTokenKindShift, LocalLeaseTokenKindMask)
	}
	if LocalLeaseTokenReplicatedSeqMask != (uint64(1)<<60)-1 {
		t.Fatalf("LocalLeaseTokenReplicatedSeqMask = 0x%x, want 60-bit mask", LocalLeaseTokenReplicatedSeqMask)
	}
	if LocalLeaseTokenVolatileSeqMask != (uint64(1)<<52)-1 {
		t.Fatalf("LocalLeaseTokenVolatileSeqMask = 0x%x, want 52-bit mask", LocalLeaseTokenVolatileSeqMask)
	}

	// Replicated tokens (tag 0x1): [63:60] = 0x1, [59:0] = non-zero PartitionSeq.
	for _, claimSeq := range []partition.PartitionSeq{
		1,
		42,
		partition.PartitionSeq(uint64(1) << 50), // exceeds legacy 43-bit limit
		partition.PartitionSeq(LocalLeaseTokenReplicatedSeqMask),
	} {
		tok := mustLocalReplicated(t, claimSeq)
		if tok&LocalLeaseTokenKindMask != LocalLeaseTokenKindReplicated {
			t.Fatalf("replicated token tag = 0x%x, want 0x1", tok>>LocalLeaseTokenKindShift)
		}
		if !IsLocalReplicatedToken(tok) || IsLocalVolatileToken(tok) || !IsValidLocalToken(tok) {
			t.Fatalf("unexpected predicates for replicated token 0x%x", tok)
		}
		gotSeq, ok := ParseLocalReplicatedToken(tok)
		if !ok || gotSeq != claimSeq {
			t.Fatalf("ParseLocalReplicatedToken(0x%x) = (%d, %v), want (%d, true)", tok, gotSeq, ok, claimSeq)
		}
		if _, _, ok := ParseLocalVolatileToken(tok); ok {
			t.Fatalf("ParseLocalVolatileToken unexpectedly accepted replicated token 0x%x", tok)
		}
		if gotTag := TermTagFromLocalVolatileToken(tok); gotTag != 0 {
			t.Fatalf("TermTagFromLocalVolatileToken(replicated) = %d, want 0", gotTag)
		}
	}

	// Volatile tokens (tag 0x2): [63:60] = 0x2, [59:52] = 8-bit termTag, [51:0] = non-zero seq.
	for _, tc := range []struct {
		termTag uint8
		seq     uint64
	}{
		{termTag: 0, seq: 1},
		{termTag: 1, seq: 42},
		{termTag: 0xA5, seq: uint64(1) << 40}, // exceeds legacy 35-bit limit
		{termTag: 0xFF, seq: LocalLeaseTokenVolatileSeqMask},
	} {
		tok := mustLocalVolatile(t, tc.termTag, tc.seq)
		if tok&LocalLeaseTokenKindMask != LocalLeaseTokenKindVolatile {
			t.Fatalf("volatile token tag = 0x%x, want 0x2", tok>>LocalLeaseTokenKindShift)
		}
		if !IsLocalVolatileToken(tok) || IsLocalReplicatedToken(tok) || !IsValidLocalToken(tok) {
			t.Fatalf("unexpected predicates for volatile token 0x%x", tok)
		}
		gotTag, gotSeq, ok := ParseLocalVolatileToken(tok)
		if !ok || gotTag != tc.termTag || gotSeq != tc.seq {
			t.Fatalf("ParseLocalVolatileToken(0x%x) = (0x%x, 0x%x, %v), want (0x%x, 0x%x, true)",
				tok, gotTag, gotSeq, ok, tc.termTag, tc.seq)
		}
		if TermTagFromLocalVolatileToken(tok) != tc.termTag {
			t.Fatalf("TermTagFromLocalVolatileToken(0x%x) = 0x%x, want 0x%x", tok, TermTagFromLocalVolatileToken(tok), tc.termTag)
		}
		if _, ok := ParseLocalReplicatedToken(tok); ok {
			t.Fatalf("ParseLocalReplicatedToken unexpectedly accepted volatile token 0x%x", tok)
		}
	}

	// Out-of-range replicated claimSeq must fail closed (including passing a volatile token).
	volTok := mustLocalVolatile(t, 0x22, 777)
	for _, badSeq := range []partition.PartitionSeq{
		0,
		partition.PartitionSeq(LocalLeaseTokenReplicatedSeqMask + 1),
		partition.PartitionSeq(volTok),
		math.MaxUint64,
	} {
		if tok, err := FormatLocalReplicatedToken(badSeq); !errors.Is(err, ErrInvalidLeaseToken) || !errors.Is(err, ErrInvalidLease) || tok != 0 {
			t.Fatalf("FormatLocalReplicatedToken(0x%x) = (0x%x, %v), want (0, ErrInvalidLeaseToken)", uint64(badSeq), tok, err)
		}
	}

	// Out-of-range volatile seq must fail closed (no 0->1 aliasing or truncation).
	for _, badSeq := range []uint64{
		0,
		LocalLeaseTokenVolatileSeqMask + 1,
		LocalLeaseTokenVolatileSeqMask + 2,
		math.MaxUint64,
	} {
		if tok, err := FormatLocalVolatileToken(0x11, badSeq); !errors.Is(err, ErrInvalidLeaseToken) || !errors.Is(err, ErrInvalidLease) || tok != 0 {
			t.Fatalf("FormatLocalVolatileToken(0x11, 0x%x) = (0x%x, %v), want (0, ErrInvalidLeaseToken)", badSeq, tok, err)
		}
	}

	// Tag 0x0 (unversioned / shard-0 legacy tokens) and tags 0x3..0xF (including all-0xFF)
	// plus zero-sequence tagged tokens must fail closed everywhere.
	var invalidRaw []uint64
	invalidRaw = append(invalidRaw,
		0,
		1,                                     // unversioned tag 0x0
		LeaseTokenPrefixForShard(0)|99,        // legacy shard-0 replicated token (tag 0x0)
		FormatVolatileLeaseToken(0, 0x5A, 99), // legacy shard-0 volatile token (tag 0x0)
		LocalLeaseTokenKindReplicated,         // tag 0x1 with zero seq
		LocalLeaseTokenKindVolatile,           // tag 0x2 with zero seq
		LocalLeaseTokenKindVolatile|(uint64(0xFF)<<LocalLeaseTokenTermShift), // tag 0x2 with termTag but zero seq
		math.MaxUint64, // all-0xFF (tag 0xF)
	)
	for tag := uint64(0x3); tag <= 0xF; tag++ {
		invalidRaw = append(invalidRaw, (tag<<LocalLeaseTokenKindShift)|1)
	}
	for _, raw := range invalidRaw {
		if IsValidLocalToken(raw) || IsLocalReplicatedToken(raw) || IsLocalVolatileToken(raw) {
			t.Fatalf("invalid token 0x%016x unexpectedly passed validity predicate", raw)
		}
		if _, ok := ParseLocalReplicatedToken(raw); ok {
			t.Fatalf("ParseLocalReplicatedToken(0x%016x) = ok, want false", raw)
		}
		if _, _, ok := ParseLocalVolatileToken(raw); ok {
			t.Fatalf("ParseLocalVolatileToken(0x%016x) = ok, want false", raw)
		}
		if gotTag := TermTagFromLocalVolatileToken(raw); gotTag != 0 {
			t.Fatalf("TermTagFromLocalVolatileToken(invalid 0x%016x) = 0x%x, want 0", raw, gotTag)
		}
		lt := LogicalLeaseToken{PartitionID: 1, OwnershipEpoch: 1, Token: raw}
		if lt.IsValid() || lt.Valid() {
			t.Fatalf("LogicalLeaseToken with raw 0x%016x unexpectedly IsValid", raw)
		}
		if err := lt.ValidateForPartition(1, 1); !errors.Is(err, ErrInvalidLeaseToken) {
			t.Fatalf("ValidateForPartition(raw 0x%016x) = %v, want ErrInvalidLeaseToken", raw, err)
		}
	}
}

func TestLogicalLeaseTokenEpochGrantedInSemanticsAndPartitionCheck(t *testing.T) {
	validRep := LogicalLeaseToken{
		PartitionID:    10,
		OwnershipEpoch: 3,
		Token:          mustLocalReplicated(t, 42),
	}
	validVol := LogicalLeaseToken{
		PartitionID:    10,
		OwnershipEpoch: 3,
		Token:          mustLocalVolatile(t, 7, uint64(1)<<45),
	}
	if !validRep.IsValid() || !validVol.IsValid() {
		t.Fatal("expected replicated and volatile LogicalLeaseTokens to be valid")
	}

	// Out-of-range uint32 PartitionID / OwnershipEpoch fail closed in IsValid.
	for i, bad := range []LogicalLeaseToken{
		{PartitionID: 0, OwnershipEpoch: 1, Token: validRep.Token},
		{PartitionID: partition.PartitionID(math.MaxUint32) + 1, OwnershipEpoch: 1, Token: validRep.Token},
		{PartitionID: 1, OwnershipEpoch: 0, Token: validRep.Token},
		{PartitionID: 1, OwnershipEpoch: partition.OwnershipEpoch(math.MaxUint32) + 1, Token: validRep.Token},
		{PartitionID: 1, OwnershipEpoch: 1, Token: 0},
	} {
		if bad.IsValid() {
			t.Fatalf("invalid case %d (%+v): IsValid() = true, want false", i, bad)
		}
	}

	// CRITICAL semantic contract (#3): OwnershipEpoch is "granted in".
	// granted <= current is VALID so healthy migrations and aborts preserve
	// all in-flight leases with zero duplicate dispatch.
	if err := validRep.ValidateEpoch(3); err != nil {
		t.Fatalf("ValidateEpoch(equal=3) = %v, want nil", err)
	}
	if err := validRep.ValidateEpoch(4); err != nil {
		t.Fatalf("ValidateEpoch(newer=4) = %v, want nil (granted <= current must survive migration)", err)
	}
	if err := validRep.ValidateEpoch(100); err != nil {
		t.Fatalf("ValidateEpoch(much newer=100) = %v, want nil", err)
	}

	// granted > current -> ErrFutureOwnershipEpoch (retryable redirect on lagging node, NOT ErrInvalidLease).
	futureErr := validRep.ValidateEpoch(2)
	if !errors.Is(futureErr, partition.ErrFutureOwnershipEpoch) || !errors.Is(futureErr, partition.ErrOwnershipEpochMismatch) || errors.Is(futureErr, partition.ErrStaleOwnershipEpoch) {
		t.Fatalf("ValidateEpoch(lagging=2) = %v, want ErrFutureOwnershipEpoch", futureErr)
	}
	if err := validRep.ValidateEpoch(0); !errors.Is(err, partition.ErrInvalidOwnershipEpoch) {
		t.Fatalf("ValidateEpoch(0) = %v, want ErrInvalidOwnershipEpoch", err)
	}
	if err := validRep.ValidateEpoch(MaxLogicalLeaseOwnershipEpoch + 1); !errors.Is(err, partition.ErrInvalidOwnershipEpoch) {
		t.Fatalf("ValidateEpoch(>MaxUint32) = %v, want ErrInvalidOwnershipEpoch", err)
	}
	oversizedEpochTok := LogicalLeaseToken{
		PartitionID:    10,
		OwnershipEpoch: MaxLogicalLeaseOwnershipEpoch + 1,
		Token:          validRep.Token,
	}
	if err := oversizedEpochTok.ValidateEpoch(3); !errors.Is(err, partition.ErrInvalidOwnershipEpoch) {
		t.Fatalf("oversizedEpochTok.ValidateEpoch(3) = %v, want ErrInvalidOwnershipEpoch", err)
	}

	// ValidateForPartition combines validity, PartitionID match, and granted <= current check.
	if err := validRep.ValidateForPartition(10, 3); err != nil {
		t.Fatalf("ValidateForPartition(10, 3) = %v, want nil", err)
	}
	if err := validRep.ValidateForPartition(10, 5); err != nil {
		t.Fatalf("ValidateForPartition(10, 5) = %v, want nil (granted 3 <= current 5)", err)
	}
	if err := validVol.ValidateForPartition(10, 4); err != nil {
		t.Fatalf("validVol.ValidateForPartition(10, 4) = %v, want nil", err)
	}
	if err := validRep.ValidateForPartition(0, 3); !errors.Is(err, ErrInvalidLease) || !errors.Is(err, partition.ErrInvalidPartitionID) {
		t.Fatalf("ValidateForPartition(0, 3) = %v, want ErrInvalidLease + ErrInvalidPartitionID", err)
	}
	if err := (LogicalLeaseToken{PartitionID: 10, OwnershipEpoch: 3, Token: 0}).ValidateForPartition(10, 3); !errors.Is(err, ErrInvalidLeaseToken) {
		t.Fatalf("ValidateForPartition(invalid token) = %v, want ErrInvalidLeaseToken", err)
	}
	if err := validRep.ValidateForPartition(11, 3); !errors.Is(err, ErrInvalidLease) || !errors.Is(err, partition.ErrWrongPartition) || !errors.Is(err, partition.ErrPartitionMismatch) {
		t.Fatalf("ValidateForPartition(11, 3) = %v, want ErrInvalidLease + ErrWrongPartition", err)
	}
	// Lagging server (currentEpoch 2 < granted 3) returns ErrFutureOwnershipEpoch and NOT ErrInvalidLease.
	lagErr := validRep.ValidateForPartition(10, 2)
	if !errors.Is(lagErr, partition.ErrFutureOwnershipEpoch) || errors.Is(lagErr, ErrInvalidLease) {
		t.Fatalf("ValidateForPartition(10, 2) = %v, want ErrFutureOwnershipEpoch (not ErrInvalidLease)", lagErr)
	}
}

func TestLogicalLeaseTokenCompact16ByteWireCodec(t *testing.T) {
	if LogicalLeaseTokenWireSize != 16 {
		t.Fatalf("LogicalLeaseTokenWireSize = %d, want 16", LogicalLeaseTokenWireSize)
	}
	if MaxLogicalLeasePartitionID != math.MaxUint32 || MaxLogicalLeaseOwnershipEpoch != math.MaxUint32 {
		t.Fatalf("unexpected max wire bounds: part=%d epoch=%d", MaxLogicalLeasePartitionID, MaxLogicalLeaseOwnershipEpoch)
	}

	cases := []LogicalLeaseToken{
		{
			PartitionID:    1,
			OwnershipEpoch: 1,
			Token:          mustLocalReplicated(t, 1),
		},
		{
			PartitionID:    math.MaxUint32,
			OwnershipEpoch: math.MaxUint32,
			Token:          mustLocalVolatile(t, 0xEE, LocalLeaseTokenVolatileSeqMask),
		},
		{
			PartitionID:    0x01020304,
			OwnershipEpoch: 0x11121314,
			Token:          mustLocalReplicated(t, 0x0522232425262728),
		},
	}

	for i, want := range cases {
		raw, err := want.MarshalBinary()
		if err != nil {
			t.Fatalf("case %d MarshalBinary: %v", i, err)
		}
		if len(raw) != LogicalLeaseTokenWireSize {
			t.Fatalf("case %d len = %d, want %d", i, len(raw), LogicalLeaseTokenWireSize)
		}
		// Verify exact big-endian 16-byte layout.
		if gotPID := binary.BigEndian.Uint32(raw[0:4]); uint64(gotPID) != uint64(want.PartitionID) {
			t.Fatalf("case %d wire PartitionID = 0x%x, want 0x%x", i, gotPID, uint64(want.PartitionID))
		}
		if gotEpoch := binary.BigEndian.Uint32(raw[4:8]); uint64(gotEpoch) != uint64(want.OwnershipEpoch) {
			t.Fatalf("case %d wire OwnershipEpoch = 0x%x, want 0x%x", i, gotEpoch, uint64(want.OwnershipEpoch))
		}
		if gotTok := binary.BigEndian.Uint64(raw[8:16]); gotTok != want.Token {
			t.Fatalf("case %d wire Token = 0x%x, want 0x%x", i, gotTok, want.Token)
		}

		// EncodeBinary / MarshalBinaryTo / AppendLogicalLeaseToken must match byte-for-byte.
		var buf [LogicalLeaseTokenWireSize]byte
		if err := want.EncodeBinary(buf[:]); err != nil {
			t.Fatalf("case %d EncodeBinary: %v", i, err)
		}
		if !bytes.Equal(buf[:], raw) {
			t.Fatalf("case %d EncodeBinary mismatch", i)
		}
		appended, err := AppendLogicalLeaseToken(nil, want)
		if err != nil || !bytes.Equal(appended, raw) {
			t.Fatalf("case %d AppendLogicalLeaseToken = (%x, %v), want %x", i, appended, err, raw)
		}

		var got LogicalLeaseToken
		if err := got.UnmarshalBinary(raw); err != nil {
			t.Fatalf("case %d UnmarshalBinary: %v", i, err)
		}
		if got != want {
			t.Fatalf("case %d round-trip = %+v, want %+v", i, got, want)
		}

		got2, err := DecodeLogicalLeaseToken(raw)
		if err != nil || got2 != want {
			t.Fatalf("case %d DecodeLogicalLeaseToken = (%+v, %v), want %+v", i, got2, err, want)
		}
	}

	// Reject invalid encode inputs (zero fields, > MaxUint32 ID/epoch, short dst).
	validTok := cases[0]
	for i, bad := range []LogicalLeaseToken{
		{},
		{PartitionID: partition.PartitionID(math.MaxUint32) + 1, OwnershipEpoch: 1, Token: validTok.Token},
		{PartitionID: 1, OwnershipEpoch: partition.OwnershipEpoch(math.MaxUint32) + 1, Token: validTok.Token},
		{PartitionID: 1, OwnershipEpoch: 1, Token: math.MaxUint64},
	} {
		if _, err := bad.MarshalBinary(); !errors.Is(err, ErrInvalidLeaseToken) {
			t.Fatalf("bad encode %d MarshalBinary = %v, want ErrInvalidLeaseToken", i, err)
		}
		var dst [LogicalLeaseTokenWireSize]byte
		if err := bad.MarshalBinaryTo(dst[:]); !errors.Is(err, ErrInvalidLeaseToken) {
			t.Fatalf("bad encode %d MarshalBinaryTo = %v, want ErrInvalidLeaseToken", i, err)
		}
	}
	if err := validTok.MarshalBinaryTo(make([]byte, LogicalLeaseTokenWireSize-1)); !errors.Is(err, partition.ErrShortBuffer) {
		t.Fatalf("MarshalBinaryTo(short) = %v, want ErrShortBuffer", err)
	}

	// Short (<16B) unwraps to both ErrInvalidLeaseToken and partition.ErrShortBuffer;
	// oversized (>16B) unwraps to ErrInvalidLeaseToken and MUST NOT match partition.ErrShortBuffer.
	var probe LogicalLeaseToken
	if err := probe.UnmarshalBinary(make([]byte, 15)); !errors.Is(err, ErrInvalidLeaseToken) || !errors.Is(err, partition.ErrShortBuffer) {
		t.Fatalf("UnmarshalBinary(len=15) = %v, want ErrInvalidLeaseToken + partition.ErrShortBuffer", err)
	}
	if err := probe.UnmarshalBinary(make([]byte, 17)); !errors.Is(err, ErrInvalidLeaseToken) || errors.Is(err, partition.ErrShortBuffer) {
		t.Fatalf("UnmarshalBinary(len=17) = %v, want ErrInvalidLeaseToken and !ErrShortBuffer", err)
	}

	// Reject malformed wire buffers: wrong lengths, all-0x00, all-0xFF, tag 0x0, tags 0x3..0xF, zero seq.
	badWire := [][]byte{
		nil,
		make([]byte, 15),
		make([]byte, 17),
		make([]byte, 24),
		make([]byte, 16),               // all 0x00
		bytes.Repeat([]byte{0xFF}, 16), // all 0xFF (tag 0xF must fail closed!)
	}
	for _, tokVal := range []uint64{
		0,
		1,                             // tag 0x0
		LocalLeaseTokenKindReplicated, // tag 0x1, seq 0
		LocalLeaseTokenKindVolatile,   // tag 0x2, seq 0
		(uint64(0x3) << LocalLeaseTokenKindShift) | 1,
		(uint64(0xF) << LocalLeaseTokenKindShift) | 1,
	} {
		b := make([]byte, 16)
		binary.BigEndian.PutUint32(b[0:4], 1)
		binary.BigEndian.PutUint32(b[4:8], 1)
		binary.BigEndian.PutUint64(b[8:16], tokVal)
		badWire = append(badWire, b)
	}
	for i, b := range badWire {
		dst := validTok // verify failed UnmarshalBinary does NOT mutate receiver
		if err := dst.UnmarshalBinary(b); !errors.Is(err, ErrInvalidLeaseToken) || !errors.Is(err, ErrInvalidLease) {
			t.Fatalf("bad wire %d UnmarshalBinary = %v, want ErrInvalidLeaseToken", i, err)
		}
		if dst != validTok {
			t.Fatalf("bad wire %d mutated receiver on failed UnmarshalBinary", i)
		}
	}
}

func TestLogicalLeaseTokenZeroAllocs(t *testing.T) {
	tok := LogicalLeaseToken{
		PartitionID:    42,
		OwnershipEpoch: 9,
		Token:          mustLocalVolatile(t, 3, 123456),
	}
	var wire [LogicalLeaseTokenWireSize]byte
	if err := tok.MarshalBinaryTo(wire[:]); err != nil {
		t.Fatalf("MarshalBinaryTo: %v", err)
	}
	allFF := bytes.Repeat([]byte{0xFF}, LogicalLeaseTokenWireSize)
	shortDst := make([]byte, LogicalLeaseTokenWireSize-1)
	oversizedWire := make([]byte, LogicalLeaseTokenWireSize+1)
	appendDst := make([]byte, 0, LogicalLeaseTokenWireSize)
	badTok := LogicalLeaseToken{PartitionID: 42, OwnershipEpoch: 9, Token: math.MaxUint64}

	checks := []struct {
		name string
		fn   func()
	}{
		{name: "FormatLocalReplicatedToken_ok", fn: func() { _, _ = FormatLocalReplicatedToken(100) }},
		{name: "FormatLocalReplicatedToken_reject", fn: func() { _, _ = FormatLocalReplicatedToken(0) }},
		{name: "FormatLocalVolatileToken_ok", fn: func() { _, _ = FormatLocalVolatileToken(3, 100) }},
		{name: "FormatLocalVolatileToken_reject", fn: func() { _, _ = FormatLocalVolatileToken(3, 0) }},
		{name: "ValidateForPartition_ok_same_epoch", fn: func() { _ = tok.ValidateForPartition(42, 9) }},
		{name: "ValidateForPartition_ok_later_epoch", fn: func() { _ = tok.ValidateForPartition(42, 12) }},
		{name: "ValidateForPartition_reject_future_epoch", fn: func() { _ = tok.ValidateForPartition(42, 8) }},
		{name: "ValidateForPartition_reject_wrong_part", fn: func() { _ = tok.ValidateForPartition(99, 9) }},
		{name: "ValidateForPartition_reject_zero_part", fn: func() { _ = tok.ValidateForPartition(0, 9) }},
		{name: "ValidateForPartition_reject_invalid_tok", fn: func() { _ = badTok.ValidateForPartition(42, 9) }},
		{name: "MarshalBinaryTo_ok", fn: func() { _ = tok.MarshalBinaryTo(wire[:]) }},
		{name: "MarshalBinaryTo_short", fn: func() { _ = tok.MarshalBinaryTo(shortDst) }},
		{name: "MarshalBinaryTo_invalid", fn: func() { _ = badTok.MarshalBinaryTo(wire[:]) }},
		{name: "UnmarshalBinary_ok", fn: func() {
			var out LogicalLeaseToken
			if err := out.UnmarshalBinary(wire[:]); err != nil || out != tok {
				t.Fatal("unexpected unmarshal")
			}
		}},
		{name: "UnmarshalBinary_allFF", fn: func() {
			var out LogicalLeaseToken
			_ = out.UnmarshalBinary(allFF)
		}},
		{name: "UnmarshalBinary_short", fn: func() {
			var out LogicalLeaseToken
			_ = out.UnmarshalBinary(shortDst)
		}},
		{name: "UnmarshalBinary_oversized", fn: func() {
			var out LogicalLeaseToken
			_ = out.UnmarshalBinary(oversizedWire)
		}},
		{name: "AppendLogicalLeaseToken_ok", fn: func() {
			var err error
			appendDst, err = AppendLogicalLeaseToken(appendDst[:0], tok)
			if err != nil {
				t.Fatal(err)
			}
		}},
		{name: "DecodeLogicalLeaseToken_ok", fn: func() {
			got, err := DecodeLogicalLeaseToken(wire[:])
			if err != nil || got != tok {
				t.Fatal("mismatch")
			}
		}},
		{name: "DecodeLogicalLeaseToken_reject", fn: func() {
			_, _ = DecodeLogicalLeaseToken(allFF)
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

func BenchmarkLogicalLeaseTokenHotPaths(b *testing.B) {
	repTok, err := FormatLocalReplicatedToken(123456)
	if err != nil {
		b.Fatal(err)
	}
	tok := LogicalLeaseToken{
		PartitionID:    42,
		OwnershipEpoch: 9,
		Token:          repTok,
	}
	var wire [LogicalLeaseTokenWireSize]byte
	if err := tok.MarshalBinaryTo(wire[:]); err != nil {
		b.Fatal(err)
	}
	allFF := bytes.Repeat([]byte{0xFF}, LogicalLeaseTokenWireSize)

	b.Run("ValidateForPartition_OK", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = tok.ValidateForPartition(42, 11)
		}
	})
	b.Run("ValidateForPartition_RejectWrongPart", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = tok.ValidateForPartition(99, 9)
		}
	})
	b.Run("ValidateForPartition_RejectFutureEpoch", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = tok.ValidateForPartition(42, 8)
		}
	})
	b.Run("MarshalBinaryTo", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = tok.MarshalBinaryTo(wire[:])
		}
	})
	b.Run("UnmarshalBinary_OK", func(b *testing.B) {
		b.ReportAllocs()
		var out LogicalLeaseToken
		for b.Loop() {
			_ = out.UnmarshalBinary(wire[:])
		}
	})
	b.Run("UnmarshalBinary_RejectAllFF", func(b *testing.B) {
		b.ReportAllocs()
		var out LogicalLeaseToken
		for b.Loop() {
			_ = out.UnmarshalBinary(allFF)
		}
	})
}
