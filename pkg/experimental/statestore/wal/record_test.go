package wal

import (
	"encoding/binary"
	"encoding/hex"
	"math"
	"testing"

	"github.com/cespare/xxhash/v2"
)

// TestNextPrefixHashZeroSentinelMapping verifies that nextPrefixHashWithPayloadHash
// and NextPrefixHash follow the exact 33-byte xxhash64 specification, never
// return 0 (reserved as the absent-hash sentinel on replicated records), and
// map raw hash 0 -> 1.
func TestNextPrefixHashZeroSentinelMapping(t *testing.T) {
	refHash := func(prevHash, term, lsn uint64, recType RecordType, payloadHash uint64) uint64 {
		var buf [33]byte
		binary.LittleEndian.PutUint64(buf[0:8], prevHash)
		binary.LittleEndian.PutUint64(buf[8:16], term)
		binary.LittleEndian.PutUint64(buf[16:24], lsn)
		buf[24] = byte(recType)
		binary.LittleEndian.PutUint64(buf[25:33], payloadHash)
		if h := xxhash.Sum64(buf[:]); h != 0 {
			return h
		}
		return 1
	}

	edgeInputs := []struct {
		prev, term, lsn uint64
		recType         RecordType
		payloadHash     uint64
	}{
		{0, 0, 0, 0, 0},
		{0, 1, 1, RecCreateRun, 0},
		{0, 1, 1, RecKVOp, xxhash.Sum64(nil)},
		{0, 1, 1, RecQueueOp, xxhash.Sum64([]byte{})},
		{math.MaxUint64, math.MaxUint64, math.MaxUint64, RecQueueOp, math.MaxUint64},
		{1, 1, 1, RecTermBarrier, 1},
	}
	for _, tc := range edgeInputs {
		got := nextPrefixHashWithPayloadHash(tc.prev, tc.term, tc.lsn, tc.recType, tc.payloadHash)
		if got == 0 {
			t.Fatalf("nextPrefixHashWithPayloadHash(%+v) returned reserved 0", tc)
		}
		want := refHash(tc.prev, tc.term, tc.lsn, tc.recType, tc.payloadHash)
		if got != want {
			t.Fatalf("nextPrefixHashWithPayloadHash(%+v) = 0x%016x, want 0x%016x", tc, got, want)
		}
	}

	// Verify across all RecordTypes and a 4096-step rolling chain.
	prev := uint64(0)
	for i := uint64(1); i <= 4096; i++ {
		rt := RecordType((i % uint64(RecQueueOp)) + 1)
		payload := make([]byte, 8)
		binary.LittleEndian.PutUint64(payload, i)
		got := NextPrefixHash(prev, 1+(i/64), i, rt, payload)
		if got == 0 {
			t.Fatalf("step %d: NextPrefixHash returned reserved 0", i)
		}
		want := refHash(prev, 1+(i/64), i, rt, xxhash.Sum64(payload))
		if got != want {
			t.Fatalf("step %d: NextPrefixHash = 0x%016x, want 0x%016x", i, got, want)
		}
		prev = got
	}
}

// TestNextPrefixHashMapsRawZeroToOne uses a 33-byte input whose raw xxhash64
// is 0.  nextPrefixHashWithPayloadHash must return 1 for it, because a prefix
// hash of 0 marks a replicated record that has no prefix hash.
func TestNextPrefixHashMapsRawZeroToOne(t *testing.T) {
	raw, err := hex.DecodeString("c100c301d6cc4a2b37d129fd91b19d2b2fadbe4ff98679aecef4473a1bd524ca00")
	if err != nil {
		t.Fatalf("decode input: %v", err)
	}
	if len(raw) != 33 {
		t.Fatalf("input length %d, want 33", len(raw))
	}
	if h := xxhash.Sum64(raw); h != 0 {
		t.Fatalf("raw xxhash64 = 0x%016x, want 0", h)
	}
	prev := binary.LittleEndian.Uint64(raw[0:8])
	term := binary.LittleEndian.Uint64(raw[8:16])
	lsn := binary.LittleEndian.Uint64(raw[16:24])
	recType := RecordType(raw[24])
	payloadHash := binary.LittleEndian.Uint64(raw[25:33])
	if got := nextPrefixHashWithPayloadHash(prev, term, lsn, recType, payloadHash); got != 1 {
		t.Fatalf("nextPrefixHashWithPayloadHash for a raw hash of 0 = 0x%016x, want 1", got)
	}
}
