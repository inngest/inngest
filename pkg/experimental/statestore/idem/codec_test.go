package idem

import (
	"bytes"
	"math"
	"strings"
	"testing"

	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func testULID(n byte) ulid.ULID {
	var id ulid.ULID
	id[0] = 0x01
	id[15] = n
	return id
}

func TestKeyCodecsAndExpiryOrdering(t *testing.T) {
	t.Parallel()

	k := Key{AccountID: "acct-1", Key: "idem-key-1"}
	pk, err := EncodePrimaryKey(k)
	require.NoError(t, err)
	require.Equal(t, prefixPrimary, pk[0])

	gotKey, err := DecodePrimaryKey(pk)
	require.NoError(t, err)
	require.Equal(t, k, gotKey)

	// Distinct account/key splits never collide (acctLen framing).
	pkA, err := EncodePrimaryKey(Key{AccountID: "ab", Key: "c"})
	require.NoError(t, err)
	pkB, err := EncodePrimaryKey(Key{AccountID: "a", Key: "bc"})
	require.NoError(t, err)
	require.False(t, bytes.Equal(pkA, pkB))

	// Invalid key validation.
	_, err = EncodePrimaryKey(Key{AccountID: "", Key: "k"})
	require.ErrorIs(t, err, ErrInvalidKey)
	_, err = EncodePrimaryKey(Key{AccountID: "a", Key: ""})
	require.ErrorIs(t, err, ErrInvalidKey)
	_, err = EncodePrimaryKey(Key{AccountID: strings.Repeat("a", MaxAccountIDLen+1), Key: "k"})
	require.ErrorIs(t, err, ErrInvalidKey)
	_, err = EncodePrimaryKey(Key{AccountID: "a", Key: strings.Repeat("k", MaxKeyLen+1)})
	require.ErrorIs(t, err, ErrInvalidKey)

	// Corrupt primary keys rejected.
	_, err = DecodePrimaryKey(nil)
	require.ErrorIs(t, err, ErrCorruptRecord)
	badPrefix := append([]byte(nil), pk...)
	badPrefix[0] = prefixExpiry
	_, err = DecodePrimaryKey(badPrefix)
	require.ErrorIs(t, err, ErrCorruptRecord)
	_, err = DecodePrimaryKey([]byte{prefixPrimary, 0x00, 0x10, 'a'})
	require.ErrorIs(t, err, ErrCorruptRecord)

	// Expiry index ordering across MinInt64, negative, zero, positive, MaxInt64.
	timestamps := []int64{
		math.MinInt64,
		math.MinInt64 + 1,
		-1_000_000,
		-1,
		0,
		1,
		1_000_000,
		math.MaxInt64 - 1,
		math.MaxInt64,
	}
	encoded := make([][]byte, len(timestamps))
	for i, ts := range timestamps {
		ek, encErr := EncodeExpiryKey(ts, k)
		require.NoError(t, encErr)
		require.Equal(t, prefixExpiry, ek[0])
		encoded[i] = ek

		gotTS, gotK, decErr := DecodeExpiryKey(ek)
		require.NoError(t, decErr)
		require.Equal(t, ts, gotTS)
		require.Equal(t, k, gotK)
	}
	for i := 1; i < len(encoded); i++ {
		require.Less(t, bytes.Compare(encoded[i-1], encoded[i]), 0,
			"expected ts %d < ts %d in byte order", timestamps[i-1], timestamps[i])
	}

	// Corrupt expiry keys rejected.
	_, _, err = DecodeExpiryKey([]byte{prefixExpiry, 0, 1, 2})
	require.ErrorIs(t, err, ErrCorruptRecord)
	badExpPrefix := append([]byte(nil), encoded[0]...)
	badExpPrefix[0] = prefixPrimary
	_, _, err = DecodeExpiryKey(badExpPrefix)
	require.ErrorIs(t, err, ErrCorruptRecord)
}

func TestEntryAndExternalCreatePayloadCodecs(t *testing.T) {
	t.Parallel()

	active := Entry{
		Status:          StatusActive,
		RunID:           testULID(1),
		ExpiresAtMS:     5000,
		OrigExpiresAtMS: 5000,
		PartitionSeq:    7,
	}
	raw, err := EncodeEntry(active)
	require.NoError(t, err)
	require.Len(t, raw, entryEncodedLen)

	got, err := DecodeEntry(raw)
	require.NoError(t, err)
	require.Equal(t, active, got)

	// Shortened tombstone round-trips with OrigExpiresAtMS preserved.
	tomb := Entry{
		Status:          StatusTombstone,
		RunID:           testULID(2),
		ExpiresAtMS:     3000,
		OrigExpiresAtMS: 5000,
		PartitionSeq:    8,
	}
	rawTomb, err := EncodeEntry(tomb)
	require.NoError(t, err)
	gotTomb, err := DecodeEntry(rawTomb)
	require.NoError(t, err)
	require.Equal(t, tomb, gotTomb)

	// Reject tombstone extending expiry.
	_, err = EncodeEntry(Entry{
		Status:          StatusTombstone,
		RunID:           testULID(2),
		ExpiresAtMS:     6000,
		OrigExpiresAtMS: 5000,
		PartitionSeq:    8,
	})
	require.ErrorIs(t, err, ErrCorruptRecord)

	// Reject trailing bytes, truncated, bad version.
	_, err = DecodeEntry(append(append([]byte(nil), raw...), 0x00))
	require.ErrorIs(t, err, ErrCorruptRecord)
	_, err = DecodeEntry(raw[:len(raw)-1])
	require.ErrorIs(t, err, ErrCorruptRecord)
	badVer := append([]byte(nil), raw...)
	badVer[0] = 99
	_, err = DecodeEntry(badVer)
	require.ErrorIs(t, err, ErrCorruptRecord)

	// ExternalCreatePayload round-trip (with and without RunPayload).
	for _, payload := range [][]byte{nil, {0xDE, 0xAD, 0xBE, 0xEF}} {
		p := ExternalCreatePayload{
			RunID:      testULID(3),
			AccountID:  "acct-ext",
			IdemKey:    "key-ext",
			RunPayload: payload,
		}
		b, encErr := EncodeExternalCreatePayload(p)
		require.NoError(t, encErr)
		dec, decErr := DecodeExternalCreatePayload(b)
		require.NoError(t, decErr)
		require.Equal(t, p, dec)

		// Mutating raw buffer must not alias decoded RunPayload.
		if len(payload) > 0 {
			b[len(b)-1] ^= 0xFF
			require.Equal(t, byte(0xEF), dec.RunPayload[len(dec.RunPayload)-1])
		}

		// Trailing byte rejected.
		b2, _ := EncodeExternalCreatePayload(p)
		_, decErr = DecodeExternalCreatePayload(append(b2, 0x01))
		require.ErrorIs(t, decErr, ErrCorruptRecord)
	}
}

func FuzzDecodeEntry(f *testing.F) {
	seed1, err := EncodeEntry(Entry{
		Status:          StatusActive,
		RunID:           testULID(1),
		ExpiresAtMS:     1000,
		OrigExpiresAtMS: 1000,
		PartitionSeq:    1,
	})
	if err != nil {
		f.Fatal(err)
	}
	seed2, err := EncodeEntry(Entry{
		Status:          StatusTombstone,
		RunID:           testULID(2),
		ExpiresAtMS:     800,
		OrigExpiresAtMS: 1000,
		PartitionSeq:    2,
	})
	if err != nil {
		f.Fatal(err)
	}
	f.Add(seed1)
	f.Add(seed2)
	f.Add([]byte{})
	f.Add(seed1[:len(seed1)-1])
	f.Add(append(append([]byte(nil), seed1...), 0xFF))

	f.Fuzz(func(t *testing.T, data []byte) {
		ent, decErr := DecodeEntry(data)
		if decErr != nil {
			return
		}
		reencoded, encErr := EncodeEntry(ent)
		if encErr != nil {
			t.Fatalf("re-encode decoded entry failed: %v", encErr)
		}
		if !bytes.Equal(data, reencoded) {
			t.Fatalf("non-canonical entry round-trip: in=%x out=%x", data, reencoded)
		}
		ent2, decErr2 := DecodeEntry(reencoded)
		if decErr2 != nil {
			t.Fatalf("second decode failed: %v", decErr2)
		}
		if ent2 != ent {
			t.Fatalf("entry mismatch after round-trip: %+v != %+v", ent2, ent)
		}
	})
}

func FuzzDecodeExternalCreatePayload(f *testing.F) {
	seed1, err := EncodeExternalCreatePayload(ExternalCreatePayload{
		RunID:      testULID(1),
		AccountID:  "acct-1",
		IdemKey:    "idem-1",
		RunPayload: []byte("run-payload"),
	})
	if err != nil {
		f.Fatal(err)
	}
	seed2, err := EncodeExternalCreatePayload(ExternalCreatePayload{
		RunID:     testULID(2),
		AccountID: "acct-2",
		IdemKey:   "idem-2",
	})
	if err != nil {
		f.Fatal(err)
	}
	f.Add(seed1)
	f.Add(seed2)
	f.Add([]byte{})
	f.Add(seed1[:len(seed1)-1])
	f.Add(append(append([]byte(nil), seed2...), 0x00))

	f.Fuzz(func(t *testing.T, data []byte) {
		p, decErr := DecodeExternalCreatePayload(data)
		if decErr != nil {
			return
		}
		reencoded, encErr := EncodeExternalCreatePayload(p)
		if encErr != nil {
			t.Fatalf("re-encode decoded external create payload failed: %v", encErr)
		}
		if !bytes.Equal(data, reencoded) {
			t.Fatalf("non-canonical external create payload round-trip: in=%x out=%x", data, reencoded)
		}
		p2, decErr2 := DecodeExternalCreatePayload(reencoded)
		if decErr2 != nil {
			t.Fatalf("second decode failed: %v", decErr2)
		}
		if p2.RunID != p.RunID ||
			p2.AccountID != p.AccountID ||
			p2.IdemKey != p.IdemKey ||
			!bytes.Equal(p2.RunPayload, p.RunPayload) {
			t.Fatalf("external create payload mismatch after round-trip: %+v != %+v", p2, p)
		}
	})
}
