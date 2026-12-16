package kvpebble

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func mustDecodeKVHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	require.NoError(t, err)
	return b
}

func goldenKVTenant() [32]byte {
	var tb [32]byte
	copy(tb[:], "tenant-golden-kv-01")
	tb[31] = 0x7f
	return tb
}

// Frozen on-disk Pebble physical key, meta value, and RecKVOp WAL fixtures.
const (
	goldenKeySuffixMetaHex       = "0d330174656e616e742d676f6c64656e2d6b762d30310000000000000000000000007f6e732d616c70686100006b65792d6f6e650000"
	goldenKeySuffixValueHex      = "0d330174656e616e742d676f6c64656e2d6b762d30310000000000000000000000007f6e732d616c70686100006b65792d6f6e650001"
	goldenDirKeySuffixMetaHex    = "09420174656e616e742d676f6c64656e2d6b762d30310000000000000000000000007f6e732d616c706861006469723a6f6e65006b65792d6f6e650000"
	goldenDirKeySuffixValueHex   = "09420174656e616e742d676f6c64656e2d6b762d30310000000000000000000000007f6e732d616c706861006469723a6f6e65006b65792d6f6e650001"
	goldenKeySuffixListItemHex   = "07a40274656e616e742d676f6c64656e2d6b762d30310000000000000000000000007f6e732d6265746100006c6973742d6f6e650002000000000000002a6974656d2d3031"
	goldenKeySuffixListIDHex     = "07a40274656e616e742d676f6c64656e2d6b762d30310000000000000000000000007f6e732d6265746100006c6973742d6f6e650003076974656d2d3031"
	goldenListIDValueHex         = "000000000000002a00000080"
	goldenKeyMarkerHex           = "ff6170706c6965642d6c736e"
	goldenMetaValueHex           = "070000000000000000c40bd58b010000000100000300000000040000000000002a00000000000000"
	goldenWALOpPutHex            = "010174656e616e742d676f6c64656e2d6b762d30310000000000000000000000007f086e732d616c70686100076b65792d6f6e65030000000000000000c40bd58b010000010000000b0000000000000000000000000000000b00000068656c6c6f2d776f726c64"
	goldenWALOpPutDirHex         = "010174656e616e742d676f6c64656e2d6b762d30310000000000000000000000007f086e732d616c706861076469723a6f6e65076b65792d6f6e65030000000000000000c40bd58b010000010000000b0000000000000000000000000000000b00000068656c6c6f2d776f726c64"
	goldenWALOpDeleteHex         = "020174656e616e742d676f6c64656e2d6b762d30310000000000000000000000007f086e732d616c70686100076b65792d6f6e65"
	goldenWALOpPutListItemHex    = "040274656e616e742d676f6c64656e2d6b762d30310000000000000000000000007f076e732d6265746100086c6973742d6f6e650c00000000000000076974656d2d31320b0000007b226974656d223a31327d"
	goldenWALOpDeleteListItemHex = "050274656e616e742d676f6c64656e2d6b762d30310000000000000000000000007f076e732d6265746100086c6973742d6f6e650c00000000000000076974656d2d3132"
)

func TestGoldenKVPebbleKeysAndMeta(t *testing.T) {
	tenant := goldenKVTenant()
	valKey, err := kvstore.NewKey(tenant, kvstore.KindValue, "ns-alpha", "key-one")
	require.NoError(t, err)
	dirValKey, err := kvstore.NewDirKey(tenant, kvstore.KindValue, "ns-alpha", "dir:one", "key-one")
	require.NoError(t, err)
	listKey, err := kvstore.NewKey(tenant, kvstore.KindList, "ns-beta", "list-one")
	require.NoError(t, err)

	t.Run("suffixMeta", func(t *testing.T) {
		var buf [maxKeyLen]byte
		n := encodeKey(&buf, valKey)
		buf[n] = suffixMeta
		encoded := bytes.Clone(buf[:n+1])

		frozen := mustDecodeKVHex(t, goldenKeySuffixMetaHex)
		gotKey, gotSuffix, err := decodeKey(frozen)
		require.NoError(t, err)
		require.Equal(t, valKey, gotKey)
		require.Equal(t, suffixMeta, gotSuffix)
		require.Equal(t, frozen, encoded)
	})

	t.Run("suffixValue", func(t *testing.T) {
		var buf [maxKeyLen]byte
		n := encodeKey(&buf, valKey)
		buf[n] = suffixValue
		encoded := bytes.Clone(buf[:n+1])

		frozen := mustDecodeKVHex(t, goldenKeySuffixValueHex)
		gotKey, gotSuffix, err := decodeKey(frozen)
		require.NoError(t, err)
		require.Equal(t, valKey, gotKey)
		require.Equal(t, suffixValue, gotSuffix)
		require.Equal(t, frozen, encoded)
	})

	t.Run("dirSuffixMeta", func(t *testing.T) {
		var buf [maxKeyLen]byte
		n := encodeKey(&buf, dirValKey)
		buf[n] = suffixMeta
		encoded := bytes.Clone(buf[:n+1])

		frozen := mustDecodeKVHex(t, goldenDirKeySuffixMetaHex)
		gotKey, gotSuffix, err := decodeKey(frozen)
		require.NoError(t, err)
		require.Equal(t, dirValKey, gotKey)
		require.Equal(t, suffixMeta, gotSuffix)
		require.Equal(t, frozen, encoded)
	})

	t.Run("dirSuffixValue", func(t *testing.T) {
		var buf [maxKeyLen]byte
		n := encodeKey(&buf, dirValKey)
		buf[n] = suffixValue
		encoded := bytes.Clone(buf[:n+1])

		frozen := mustDecodeKVHex(t, goldenDirKeySuffixValueHex)
		gotKey, gotSuffix, err := decodeKey(frozen)
		require.NoError(t, err)
		require.Equal(t, dirValKey, gotKey)
		require.Equal(t, suffixValue, gotSuffix)
		require.Equal(t, frozen, encoded)
	})

	t.Run("suffixListItem", func(t *testing.T) {
		const seq uint64 = 42
		itemID := []byte("item-01")
		var buf [maxPhysKeyLen]byte
		encoded := bytes.Clone(encodeListItemKey(&buf, listKey, seq, itemID))

		frozen := mustDecodeKVHex(t, goldenKeySuffixListItemHex)
		gotKey, prefixLen, gotSuffix, err := decodeKeyPrefix(frozen)
		require.NoError(t, err)
		require.Equal(t, listKey, gotKey)
		require.Equal(t, suffixListItem, gotSuffix)
		gotSeq := binary.BigEndian.Uint64(frozen[prefixLen+1 : prefixLen+1+seqLen])
		gotID := frozen[prefixLen+1+seqLen:]
		require.Equal(t, seq, gotSeq)
		require.Equal(t, itemID, gotID)
		require.Equal(t, frozen, encoded)
	})

	t.Run("suffixListID", func(t *testing.T) {
		const (
			seq    uint64 = 42
			valLen uint32 = 128
		)
		itemID := []byte("item-01")
		var keyBuf [maxPhysKeyLen]byte
		encodedKey := bytes.Clone(encodeListIDKey(&keyBuf, listKey, itemID))
		var valBuf [listIDValLen]byte
		encodeListIDValue(&valBuf, seq, valLen)

		frozenKey := mustDecodeKVHex(t, goldenKeySuffixListIDHex)
		gotKey, prefixLen, gotSuffix, err := decodeKeyPrefix(frozenKey)
		require.NoError(t, err)
		require.Equal(t, listKey, gotKey)
		require.Equal(t, suffixListID, gotSuffix)
		idLen := int(frozenKey[prefixLen+1])
		require.Equal(t, len(itemID), idLen)
		require.Equal(t, itemID, frozenKey[prefixLen+2:prefixLen+2+idLen])
		require.Equal(t, frozenKey, encodedKey)

		frozenVal := mustDecodeKVHex(t, goldenListIDValueHex)
		gotSeq, gotValLen, err := decodeListIDValue(frozenVal)
		require.NoError(t, err)
		require.Equal(t, seq, gotSeq)
		require.Equal(t, valLen, gotValLen)
		require.Equal(t, frozenVal, valBuf[:])
	})

	t.Run("suffixMarker", func(t *testing.T) {
		frozenMarker := mustDecodeKVHex(t, goldenKeyMarkerHex)
		require.Equal(t, frozenMarker, markerKey)
		require.Greater(t, frozenMarker[0], keysEnd[0])
	})

	t.Run("metaValue", func(t *testing.T) {
		wantMeta := kvstore.Meta{
			Version:     7,
			ExpiresAtMS: 1_700_086_400_000,
			ValueLen:    256,
			Count:       3,
			Bytes:       1024,
			LastSeq:     42,
		}
		var buf [metaLen]byte
		encodeMeta(&buf, wantMeta)

		frozen := mustDecodeKVHex(t, goldenMetaValueHex)
		got, err := decodeMeta(frozen)
		require.NoError(t, err)
		require.Equal(t, wantMeta, got)
		require.Equal(t, frozen, buf[:])
	})
}

func TestGoldenKVWALMutations(t *testing.T) {
	require.Equal(t, wal.RecordType(17), wal.RecKVOp)

	tenant := goldenKVTenant()
	valKey, err := kvstore.NewKey(tenant, kvstore.KindValue, "ns-alpha", "key-one")
	require.NoError(t, err)
	dirValKey, err := kvstore.NewDirKey(tenant, kvstore.KindValue, "ns-alpha", "dir:one", "key-one")
	require.NoError(t, err)
	listKey, err := kvstore.NewKey(tenant, kvstore.KindList, "ns-beta", "list-one")
	require.NoError(t, err)

	putMut := kvengine.Mutation{
		Op:  kvengine.OpPut,
		Key: valKey,
		Meta: kvstore.Meta{
			Version:     3,
			ExpiresAtMS: 1_700_086_400_000,
			ValueLen:    11,
			Count:       1,
			Bytes:       11,
			LastSeq:     0,
		},
		Value: []byte("hello-world"),
	}
	putDirMut := putMut
	putDirMut.Key = dirValKey
	delMut := kvengine.Mutation{
		Op:  kvengine.OpDelete,
		Key: valKey,
	}
	putListMut := kvengine.Mutation{
		Op:      kvengine.OpPutListItem,
		Key:     listKey,
		ItemSeq: 12,
		Value:   []byte(`{"item":12}`),
	}
	putListMut.SetItemID("item-12")
	delListMut := kvengine.Mutation{
		Op:      kvengine.OpDeleteListItem,
		Key:     listKey,
		ItemSeq: 12,
	}
	delListMut.SetItemID("item-12")

	cases := []struct {
		name      string
		want      kvengine.Mutation
		frozenHex string
	}{
		{name: "OpPut", want: putMut, frozenHex: goldenWALOpPutHex},
		{name: "OpPutDir", want: putDirMut, frozenHex: goldenWALOpPutDirHex},
		{name: "OpDelete", want: delMut, frozenHex: goldenWALOpDeleteHex},
		{name: "OpPutListItem", want: putListMut, frozenHex: goldenWALOpPutListItemHex},
		{name: "OpDeleteListItem", want: delListMut, frozenHex: goldenWALOpDeleteListItemHex},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			encoded := kvengine.AppendMutation(nil, tc.want)

			frozen := mustDecodeKVHex(t, tc.frozenHex)
			decoded, err := kvengine.DecodeMutations(nil, frozen)
			require.NoError(t, err)
			require.Len(t, decoded, 1)
			require.Equal(t, tc.want, decoded[0])
			require.Equal(t, frozen, encoded)
		})
	}
}
