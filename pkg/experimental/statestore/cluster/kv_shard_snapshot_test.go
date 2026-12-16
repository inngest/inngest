package cluster

import (
	"encoding/binary"
	"hash/crc32"
	"strings"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/stretchr/testify/require"
)

func TestMemKVSnapshotV3DirectoryRoundTrip(t *testing.T) {
	var tenant [32]byte
	for i := range tenant {
		tenant[i] = byte(0x10 + i)
	}

	maxNS := strings.Repeat("n", kvstore.MaxNamespaceLen)
	maxDir := strings.Repeat("d", kvstore.MaxDirectoryLen-2) + ":9"
	maxNameVal := strings.Repeat("v", kvstore.MaxNameLen-2) + ":1"
	maxNameList := strings.Repeat("l", kvstore.MaxNameLen-2) + ":2"
	require.Len(t, maxNS, kvstore.MaxNamespaceLen)
	require.Len(t, maxDir, kvstore.MaxDirectoryLen)
	require.Len(t, maxNameVal, kvstore.MaxNameLen)
	require.Len(t, maxNameList, kvstore.MaxNameLen)

	flatValKey, err := kvstore.NewKey(tenant, kvstore.KindValue, "snap_ns", "flat:key")
	require.NoError(t, err)
	dirValKey, err := kvstore.NewDirKey(tenant, kvstore.KindValue, "snap_ns", "vol:short", "entry:01")
	require.NoError(t, err)
	maxDirValKey, err := kvstore.NewDirKey(tenant, kvstore.KindValue, maxNS, maxDir, maxNameVal)
	require.NoError(t, err)
	dirListKey, err := kvstore.NewDirKey(tenant, kvstore.KindList, "snap_ns", "vol:short", "list:01")
	require.NoError(t, err)
	maxDirListKey, err := kvstore.NewDirKey(tenant, kvstore.KindList, maxNS, maxDir, maxNameList)
	require.NoError(t, err)

	src := kvengine.NewMemEngine()
	defer func() { _ = src.Close() }()

	makeItemID := func(id string) ([kvstore.MaxItemIDLen]byte, uint8) {
		var buf [kvstore.MaxItemIDLen]byte
		copy(buf[:], id)
		return buf, uint8(len(id))
	}
	idA1, idA1Len := makeItemID("a1")
	idB2, idB2Len := makeItemID("b2")
	idMax1, idMax1Len := makeItemID("max-item-1")

	muts := []kvengine.Mutation{
		{
			Op:  kvengine.OpPut,
			Key: flatValKey,
			Meta: kvstore.Meta{
				Version:     10,
				ExpiresAtMS: 1_800_000_000_000,
				ValueLen:    uint32(len("flat-payload")),
			},
			Value: []byte("flat-payload"),
		},
		{
			Op:  kvengine.OpPut,
			Key: dirValKey,
			Meta: kvstore.Meta{
				Version:     11,
				ExpiresAtMS: 1_800_000_001_000,
				ValueLen:    uint32(len("dir-payload")),
			},
			Value: []byte("dir-payload"),
		},
		{
			Op:  kvengine.OpPut,
			Key: maxDirValKey,
			Meta: kvstore.Meta{
				Version:     12,
				ExpiresAtMS: 1_800_000_002_000,
				ValueLen:    uint32(len("max-dir-val-payload")),
			},
			Value: []byte("max-dir-val-payload"),
		},
		{
			Op:        kvengine.OpPutListItem,
			Key:       dirListKey,
			ItemSeq:   1,
			ItemIDLen: idA1Len,
			ItemID:    idA1,
			Value:     []byte("item-a"),
		},
		{
			Op:        kvengine.OpPutListItem,
			Key:       dirListKey,
			ItemSeq:   2,
			ItemIDLen: idB2Len,
			ItemID:    idB2,
			Value:     []byte("item-bb"),
		},
		{
			Op:  kvengine.OpSetMeta,
			Key: dirListKey,
			Meta: kvstore.Meta{
				Version:     14,
				ExpiresAtMS: 1_800_000_003_000,
				Count:       2,
				Bytes:       uint64(len("item-a") + len("item-bb")),
				LastSeq:     2,
			},
		},
		{
			Op:        kvengine.OpPutListItem,
			Key:       maxDirListKey,
			ItemSeq:   7,
			ItemIDLen: idMax1Len,
			ItemID:    idMax1,
			Value:     []byte("max-dir-list-item"),
		},
		{
			Op:  kvengine.OpSetMeta,
			Key: maxDirListKey,
			Meta: kvstore.Meta{
				Version:     15,
				ExpiresAtMS: 1_800_000_004_000,
				Count:       1,
				Bytes:       uint64(len("max-dir-list-item")),
				LastSeq:     7,
			},
		},
	}
	require.NoError(t, src.Apply(muts, 42))

	blob, err := encodeMemEngineSnapshot(src, 42)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(blob), 5)
	require.Equal(t, byte(kvMemSnapVersion), blob[4])

	dst, err := decodeMemEngineSnapshot(blob)
	require.NoError(t, err)
	defer func() { _ = dst.Close() }()
	require.Equal(t, uint64(42), dst.AppliedLSN())

	checkValue := func(k kvstore.Key, wantVer uint64, wantExp int64, wantVal string) {
		t.Helper()
		meta, pin, ok, gErr := dst.Get(k)
		require.NoError(t, gErr)
		require.True(t, ok, "missing key ns=%q dir=%q name=%q", k.Namespace(), k.Directory(), k.PartName())
		defer pin.Release()
		require.Equal(t, wantVer, meta.Version)
		require.Equal(t, wantExp, meta.ExpiresAtMS)
		require.Equal(t, wantVal, string(pin.Bytes))
	}

	checkValue(flatValKey, 10, 1_800_000_000_000, "flat-payload")
	checkValue(dirValKey, 11, 1_800_000_001_000, "dir-payload")
	checkValue(maxDirValKey, 12, 1_800_000_002_000, "max-dir-val-payload")

	// Verify short directory list key.
	meta, ok, err := dst.GetMeta(dirListKey)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, uint64(14), meta.Version)
	require.Equal(t, uint32(2), meta.Count)
	require.Equal(t, uint64(2), meta.LastSeq)

	var gotItems []kvstore.Item
	require.NoError(t, dst.ScanListItems(dirListKey, 0, kvstore.NoMaxSeq, func(seq uint64, id string, val []byte) bool {
		gotItems = append(gotItems, kvstore.Item{ID: id, Seq: seq, Value: append([]byte(nil), val...)})
		return true
	}))
	require.Equal(t, []kvstore.Item{
		{ID: "a1", Seq: 1, Value: []byte("item-a")},
		{ID: "b2", Seq: 2, Value: []byte("item-bb")},
	}, gotItems)

	// Verify max-length directory list key.
	maxListMeta, ok, err := dst.GetMeta(maxDirListKey)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, uint64(15), maxListMeta.Version)
	require.Equal(t, uint32(1), maxListMeta.Count)
	require.Equal(t, uint64(7), maxListMeta.LastSeq)

	var gotMaxItems []kvstore.Item
	require.NoError(t, dst.ScanListItems(maxDirListKey, 0, kvstore.NoMaxSeq, func(seq uint64, id string, val []byte) bool {
		gotMaxItems = append(gotMaxItems, kvstore.Item{ID: id, Seq: seq, Value: append([]byte(nil), val...)})
		return true
	}))
	require.Equal(t, []kvstore.Item{
		{ID: "max-item-1", Seq: 7, Value: []byte("max-dir-list-item")},
	}, gotMaxItems)

	// Verify directory range scan on the decoded MemEngine sees the max-length value key.
	dirRoute, err := kvstore.DirRouteKey(tenant, kvstore.KindValue, maxNS, maxDir)
	require.NoError(t, err)
	snap, err := dst.NewRangeSnapshot()
	require.NoError(t, err)
	defer func() { _ = snap.Close() }()
	var scanned []string
	require.NoError(t, snap.ScanRange(dirRoute, "", "", false, false, false, nil, func(name string, m kvstore.Meta, val []byte) bool {
		scanned = append(scanned, name)
		require.Equal(t, uint64(12), m.Version)
		require.Equal(t, "max-dir-val-payload", string(val))
		return true
	}))
	require.Equal(t, []string{maxNameVal}, scanned)

	// P2-4 regression: truncated v3 snapshot key header (32+1+1+1 bytes remaining
	// before entry decode) must be rejected cleanly with ErrInvalidMessage.
	t.Run("rejects_truncated_v3_key_header", func(t *testing.T) {
		var body []byte
		body = binary.LittleEndian.AppendUint32(body, kvMemSnapMagic)
		body = append(body, kvMemSnapVersion)
		body = binary.LittleEndian.AppendUint64(body, 1) // appliedLSN
		body = binary.LittleEndian.AppendUint32(body, 1) // count=1
		// Append only 35 bytes (32+1+1+1), missing NameLen and metadata.
		body = append(body, make([]byte, 32+1+1+1)...)
		crc := crc32.Checksum(body, kvSnapCRC32Table)
		bad := binary.LittleEndian.AppendUint32(body, crc)

		_, decErr := decodeMemEngineSnapshot(bad)
		require.ErrorIs(t, decErr, ErrInvalidMessage)
	})
}
