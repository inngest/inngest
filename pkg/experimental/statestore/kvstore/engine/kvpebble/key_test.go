package kvpebble

import (
	"bytes"
	"math"
	"math/rand/v2"
	"sort"
	"strings"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/stretchr/testify/require"
)

func physKey(k kvstore.Key, suffix byte) []byte {
	var buf [maxKeyLen]byte
	n := encodeKey(&buf, k)
	buf[n] = suffix
	return bytes.Clone(buf[:n+1])
}

// randomKeys returns keys with random tenants and parts.  half of the parts
// are short and drawn from two letters, so many parts are prefixes of others.
func randomKeys(rng *rand.Rand, n int) []kvstore.Key {
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_"
	part := func() string {
		letters, max := alphabet, kvstore.MaxPartLen
		if rng.IntN(2) == 0 {
			letters, max = "ab", 4
		}
		b := make([]byte, 1+rng.IntN(max))
		for i := range b {
			b[i] = letters[rng.IntN(len(letters))]
		}
		return string(b)
	}
	keys := make([]kvstore.Key, 0, n)
	for len(keys) < n {
		var tenant [32]byte
		switch rng.IntN(3) {
		case 0:
			// the zero tenant.
		case 1:
			tenant[rng.IntN(32)] = byte(rng.IntN(256))
		default:
			for i := range tenant {
				tenant[i] = byte(rng.IntN(256))
			}
		}
		kind := kvstore.KindValue
		if rng.IntN(2) == 0 {
			kind = kvstore.KindList
		}
		var dir string
		if rng.IntN(2) == 0 {
			dir = part()
		}
		k, err := kvstore.NewDirKey(tenant, kind, part(), dir, part())
		if err != nil {
			panic(err)
		}
		keys = append(keys, k)
	}
	return keys
}

func TestKeyRoundTrip(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	keys := append(testKeys(), randomKeys(rng, 5000)...)
	for _, k := range keys {
		for _, suffix := range []byte{suffixMeta, suffixValue} {
			p := physKey(k, suffix)
			require.GreaterOrEqual(t, len(p), minKeyLen)
			require.LessOrEqual(t, len(p), maxKeyLen)
			require.Equal(t, k.Slot(), uint16(p[0])<<8|uint16(p[1]))
			require.Less(t, p[0], keysEnd[0], "a record of a key must sort before keysEnd")

			got, gotSuffix, err := decodeKey(p)
			require.NoError(t, err)
			require.Equal(t, k, got)
			require.Equal(t, suffix, gotSuffix)
		}
	}
}

func TestKeyLengthLimits(t *testing.T) {
	longNS := "abcdefghijklmnopqrstuvwxyz012345"
	longDir := strings.Repeat("abcdefghijklmnopqrstuvwxyz012345", 2)
	longName := strings.Repeat("abcdefghijklmnopqrstuvwxyz012345", 4)
	require.Len(t, longNS, kvstore.MaxNamespaceLen)
	require.Len(t, longDir, kvstore.MaxDirectoryLen)
	require.Len(t, longName, kvstore.MaxNameLen)
	var tenant [32]byte
	k, err := kvstore.NewDirKey(tenant, kvstore.KindValue, longNS, longDir, longName)
	require.NoError(t, err)
	require.Len(t, physKey(k, suffixValue), maxKeyLen)

	k, err = kvstore.NewKey(tenant, kvstore.KindValue, "a", "b")
	require.NoError(t, err)
	require.Len(t, physKey(k, suffixMeta), minKeyLen)
}

// TestKeyNoAmbiguity checks that no physical key is a prefix of another one,
// that the two records of a key are neighbors with the meta record first,
// and that the marker sorts after every record of a key.
func TestKeyNoAmbiguity(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	keys := append(testKeys(), randomKeys(rng, 20000)...)

	// these differ only in where the namespace, directory, and name boundaries lie.
	for _, triple := range [][3]string{
		{"a", "", "bc"},
		{"ab", "", "c"},
		{"a", "b", "c"},
		{"a", "bc", "d"},
		{"a", "b", "cd"},
		{"a", "", "b"},
		{"a", "", "bb"},
		{"aa", "", "b"},
		{"a", "", "a"},
		{"a", "a", "a"},
		{"a", "", "aa"},
		{"aa", "", "a"},
		{"ns", "d", "a"},
		{"ns", "d-1", "a"},
		{"ns", "d:1", "a:1"},
	} {
		for _, kind := range []kvstore.Kind{kvstore.KindValue, kvstore.KindList} {
			k, err := kvstore.NewDirKey([32]byte{}, kind, triple[0], triple[1], triple[2])
			require.NoError(t, err)
			keys = append(keys, k)
		}
	}

	seen := make(map[kvstore.Key]bool)
	var phys [][]byte
	for _, k := range keys {
		if seen[k] {
			continue
		}
		seen[k] = true
		phys = append(phys, physKey(k, suffixMeta), physKey(k, suffixValue))
	}
	phys = append(phys, markerKey)
	sort.Slice(phys, func(i, j int) bool {
		return bytes.Compare(phys[i], phys[j]) < 0
	})

	// in sorted order a key that is a prefix of another one is directly
	// before a key that starts with it.
	for i := 1; i < len(phys); i++ {
		require.NotEqual(t, phys[i-1], phys[i], "two keys with the same encoding")
		require.False(t, bytes.HasPrefix(phys[i], phys[i-1]),
			"%x is a prefix of %x", phys[i-1], phys[i])
	}

	require.Equal(t, markerKey, phys[len(phys)-1], "the marker must sort last")
	require.Positive(t, bytes.Compare(markerKey, keysEnd))
	for i := 0; i < len(phys)-1; i += 2 {
		meta, value := phys[i], phys[i+1]
		require.Equal(t, suffixMeta, meta[len(meta)-1])
		require.Equal(t, suffixValue, value[len(value)-1])
		require.Equal(t, meta[:len(meta)-1], value[:len(value)-1],
			"a meta record is not directly before its value record")
		require.Negative(t, bytes.Compare(value, keysEnd))
	}
}

// TestKeyOrder checks that physical keys sort by slot, kind, tenant,
// namespace and name, with a part before every part it is a prefix of.
func TestKeyOrder(t *testing.T) {
	rng := rand.New(rand.NewPCG(5, 6))
	keys := append(testKeys(), randomKeys(rng, 5000)...)
	logical := func(a, b kvstore.Key) int {
		if a.Slot() != b.Slot() {
			if a.Slot() < b.Slot() {
				return -1
			}
			return 1
		}
		if a.Kind != b.Kind {
			if a.Kind < b.Kind {
				return -1
			}
			return 1
		}
		if c := bytes.Compare(a.Tenant[:], b.Tenant[:]); c != 0 {
			return c
		}
		if c := bytes.Compare(a.NS[:a.NSLen], b.NS[:b.NSLen]); c != 0 {
			return c
		}
		if c := bytes.Compare(a.Dir[:a.DirLen], b.Dir[:b.DirLen]); c != 0 {
			return c
		}
		return bytes.Compare(a.Name[:a.NameLen], b.Name[:b.NameLen])
	}
	for i := 0; i < 200000; i++ {
		a, b := keys[rng.IntN(len(keys))], keys[rng.IntN(len(keys))]
		want := logical(a, b)
		got := bytes.Compare(physKey(a, suffixMeta), physKey(b, suffixMeta))
		require.Equal(t, want, got, "keys %v and %v", a, b)
	}
}

func TestDecodeKeyRejectsMalformed(t *testing.T) {
	k, err := kvstore.NewKey([32]byte{}, kvstore.KindValue, "ns", "name")
	require.NoError(t, err)
	good := physKey(k, suffixMeta)
	_, _, err = decodeKey(good)
	require.NoError(t, err)

	bad := map[string][]byte{
		"empty":            nil,
		"marker":           markerKey,
		"too short":        good[:minKeyLen-1],
		"no suffix":        good[:len(good)-1],
		"unknown suffix":   append(bytes.Clone(good[:len(good)-1]), 2),
		"extra byte":       append(bytes.Clone(good), 0),
		"empty namespace":  append(append(bytes.Clone(good[:keyHeaderLen]), 0), good[keyHeaderLen:]...),
		"dir is too long":  append(append(bytes.Clone(good[:keyHeaderLen+3]), bytes.Repeat([]byte{'d'}, kvstore.MaxDirectoryLen+1)...), 0, 'n', 0, suffixMeta),
		"no name end":      append(bytes.Clone(good[:len(good)-2]), 'x', suffixMeta),
		"too long":         append(bytes.Clone(good), make([]byte, maxKeyLen)...),
		"name is too long": append(append(bytes.Clone(good[:len(good)-2]), bytes.Repeat([]byte{'n'}, kvstore.MaxNameLen+1)...), 0, suffixMeta),
	}
	for name, p := range bad {
		_, _, err := decodeKey(p)
		require.ErrorIs(t, err, errBadKey, name)
	}
}

func TestMetaRoundTrip(t *testing.T) {
	metas := []kvstore.Meta{
		{},
		{
			Version:     1,
			ExpiresAtMS: 1,
			ValueLen:    1,
			Count:       1,
			Bytes:       1,
			LastSeq:     1,
		},
		{
			Version:     math.MaxUint64,
			ExpiresAtMS: math.MaxInt64,
			ValueLen:    math.MaxUint32,
			Count:       math.MaxUint32,
			Bytes:       math.MaxUint64,
			LastSeq:     math.MaxUint64,
		},
		{
			Version:     0x0102030405060708,
			ExpiresAtMS: math.MinInt64,
			ValueLen:    0x11121314,
			Count:       0x21222324,
			Bytes:       0x3132333435363738,
			LastSeq:     0x4142434445464748,
		},
	}
	for _, m := range metas {
		var buf [metaLen]byte
		encodeMeta(&buf, m)
		got, err := decodeMeta(buf[:])
		require.NoError(t, err)
		require.Equal(t, m, got)
	}

	// each field has its own bytes, in the documented order.
	var buf [metaLen]byte
	encodeMeta(&buf, metas[3])
	require.Equal(t, []byte{
		0x08, 0x07, 0x06, 0x05, 0x04, 0x03, 0x02, 0x01,
		0, 0, 0, 0, 0, 0, 0, 0x80,
		0x14, 0x13, 0x12, 0x11,
		0x24, 0x23, 0x22, 0x21,
		0x38, 0x37, 0x36, 0x35, 0x34, 0x33, 0x32, 0x31,
		0x48, 0x47, 0x46, 0x45, 0x44, 0x43, 0x42, 0x41,
	}, buf[:])

	_, err := decodeMeta(buf[:metaLen-1])
	require.ErrorIs(t, err, errBadMeta)
	_, err = decodeMeta(append(buf[:], 0))
	require.ErrorIs(t, err, errBadMeta)
}

func TestListKeyLayoutAndRangeBounds(t *testing.T) {
	var ffTenant [32]byte
	for i := range ffTenant {
		ffTenant[i] = 0xff
	}
	foo, err := kvstore.NewKey(ffTenant, kvstore.KindList, "ns", "foo")
	require.NoError(t, err)
	fooBar, err := kvstore.NewKey(ffTenant, kvstore.KindList, "ns", "foo_bar")
	require.NoError(t, err)
	nsA, err := kvstore.NewKey(ffTenant, kvstore.KindList, "a", "z")
	require.NoError(t, err)
	nsAB, err := kvstore.NewKey(ffTenant, kvstore.KindList, "ab", "a")
	require.NoError(t, err)

	// Item keys sort in ascending arrival order regardless of itemID.
	seqs := []uint64{1, 2, 255, 256, 65535, 65536, 1 << 32, math.MaxUint64}
	ids := []string{"", "z", "a", "item-256", "zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz", "b", "mid", "last"}
	var prev []byte
	for i, seq := range seqs {
		var buf [maxPhysKeyLen]byte
		k := bytes.Clone(encodeListItemKey(&buf, foo, seq, []byte(ids[i])))
		if prev != nil {
			require.Negative(t, bytes.Compare(prev, k), "seq %d did not sort after previous", seq)
		}
		prev = k
	}

	// Range delete bounds for foo cover every item and ID of foo, never touch
	// foo's meta, and never overlap adjacent lists (even with 0xFF tenant).
	var sBuf, eBuf [maxPhysKeyLen]byte
	start, end := encodeListItemsRange(&sBuf, &eBuf, foo)
	require.Negative(t, bytes.Compare(start, end))
	require.Negative(t, bytes.Compare(end, keysEnd))

	inRange := func(p []byte) bool {
		return bytes.Compare(p, start) >= 0 && bytes.Compare(p, end) < 0
	}

	require.False(t, inRange(physKey(foo, suffixMeta)), "range must not touch list header meta")
	for i, seq := range seqs {
		var buf [maxPhysKeyLen]byte
		require.True(t, inRange(encodeListItemKey(&buf, foo, seq, []byte(ids[i]))), "item seq %d must be in range", seq)
	}
	for _, id := range []string{"a", "ab", "item-1", "zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz"} {
		var buf [maxPhysKeyLen]byte
		require.True(t, inRange(encodeListIDKeyString(&buf, foo, id)), "id %q must be in range", id)
	}

	for _, other := range []kvstore.Key{fooBar, nsA, nsAB} {
		require.False(t, inRange(physKey(other, suffixMeta)))
		var buf [maxPhysKeyLen]byte
		require.False(t, inRange(encodeListItemKey(&buf, other, 1, []byte("a"))))
		require.False(t, inRange(encodeListIDKeyString(&buf, other, "a")))
	}

	// No physical key across all 4 families is a prefix of another (each seq is unique per list).
	var all [][]byte
	for _, k := range []kvstore.Key{foo, fooBar, nsA, nsAB} {
		all = append(all, physKey(k, suffixMeta))
		for i, seq := range []uint64{1, 2, math.MaxUint64} {
			var buf [maxPhysKeyLen]byte
			all = append(all, bytes.Clone(encodeListItemKey(&buf, k, seq, []byte(ids[i]))))
		}
		for _, id := range []string{"a", "ab", "abc", "b"} {
			var buf [maxPhysKeyLen]byte
			all = append(all, bytes.Clone(encodeListIDKeyString(&buf, k, id)))
		}
	}
	sort.Slice(all, func(i, j int) bool { return bytes.Compare(all[i], all[j]) < 0 })
	for i := 1; i < len(all); i++ {
		require.NotEqual(t, all[i-1], all[i])
		require.False(t, bytes.HasPrefix(all[i], all[i-1]), "%x is a prefix of %x", all[i-1], all[i])
	}

	// List ID index value round-trip (seq + valLen).
	var idVal [listIDValLen]byte
	encodeListIDValue(&idVal, 0x0102030405060708, 0x11223344)
	gotSeq, gotLen, err := decodeListIDValue(idVal[:])
	require.NoError(t, err)
	require.EqualValues(t, 0x0102030405060708, gotSeq)
	require.EqualValues(t, 0x11223344, gotLen)
	_, _, err = decodeListIDValue(idVal[:listIDValLen-1])
	require.ErrorIs(t, err, errBadListSeq)
}
