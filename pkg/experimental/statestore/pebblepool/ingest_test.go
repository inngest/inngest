package pebblepool

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/stretchr/testify/require"
)

func makeQueueV2OrderKey(queueID uint64, dueAt uint64, itemID uint64) []byte {
	k := make([]byte, 1+8+8+16)
	k[0] = QueueV2OrderFamily
	binary.BigEndian.PutUint64(k[1:9], queueID)
	binary.BigEndian.PutUint64(k[9:17], dueAt)
	binary.BigEndian.PutUint64(k[17:25], itemID)
	binary.BigEndian.PutUint64(k[25:33], itemID^0x5a5a5a5a5a5a5a5a)
	return k
}

func makeQueueV2EligibilityKey(dueAt uint64, queueID uint64) []byte {
	k := make([]byte, 1+8+8)
	k[0] = QueueV2EligibilityFamily
	binary.BigEndian.PutUint64(k[1:9], dueAt)
	binary.BigEndian.PutUint64(k[9:17], queueID)
	return k
}

func makeQueueV2ItemPrefix(_ uint64, itemID uint64) []byte {
	k := make([]byte, 1+16)
	k[0] = QueueV2ItemFamily
	binary.BigEndian.PutUint64(k[1:9], itemID)
	binary.BigEndian.PutUint64(k[9:17], itemID^0xa5a5a5a5a5a5a5a5)
	return k
}

func makeQueueV2ItemKey(_ uint64, itemID uint64, enqueueSeq uint64) []byte {
	k := make([]byte, 1+16+8)
	k[0] = QueueV2ItemFamily
	binary.BigEndian.PutUint64(k[1:9], itemID)
	binary.BigEndian.PutUint64(k[9:17], itemID^0xa5a5a5a5a5a5a5a5)
	binary.BigEndian.PutUint64(k[17:25], enqueueSeq)
	return k
}

func makeQueueV2MetaKey(segID uint64) []byte {
	k := make([]byte, 1+8)
	k[0] = QueueV2MetaFamily
	binary.BigEndian.PutUint64(k[1:9], segID)
	return k
}

func assertNoLeakedTempSSTs(t *testing.T, fs vfs.FS, db *DB) {
	t.Helper()
	entries, err := fs.List(db.ingestTmpDir())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return
		}
		require.NoError(t, err)
	}
	require.Empty(t, entries, "expected 0 leaked temp SST files in %s", db.ingestTmpDir())

	rootEntries, err := fs.List(db.Dir())
	require.NoError(t, err)
	for _, name := range rootEntries {
		require.False(t, strings.HasPrefix(name, "active-ingest-"), "leaked active-ingest temp file in DB dir: %s", name)
	}
}

func TestQueueComparerV2FamilyPrefixesAndBloom(t *testing.T) {
	ctx := context.Background()
	fs := vfs.NewMem()
	pool, _ := openTestPool(t, ClassQueue, 1, fs, "/queue-v2-comparer")
	db := pool.DBForGroup(1)

	lo, err := DataLowerBound(11, 5)
	require.NoError(t, err)
	var prefix [DataPrefixLen]byte
	copy(prefix[:], lo)

	// 1. Order index (0x79): prefix split = 17 + 1 + 8 = 26 bytes.
	orderKey := makeQueueV2OrderKey(42, 1000, 7)
	orderPhys := EncodeDataKey(nil, prefix, orderKey)
	require.Equal(t, DataPrefixLen+1+8, QueueComparer.Split(orderPhys))
	orderPfx := orderPhys[:QueueComparer.Split(orderPhys)]
	orderSucc := QueueComparer.ImmediateSuccessor(nil, orderPfx)
	require.Greater(t, bytes.Compare(orderSucc, orderPhys), 0)
	require.Equal(t, len(orderSucc), QueueComparer.Split(orderSucc))

	// Carry across all-0xff QueueID bytes: must carry into family byte 0x79 -> 0x7A.
	orderMaxQueue := makeQueueV2OrderKey(^uint64(0), 1000, 9)
	orderMaxPhys := EncodeDataKey(nil, prefix, orderMaxQueue)
	splitMax := QueueComparer.Split(orderMaxPhys)
	require.Equal(t, DataPrefixLen+1+8, splitMax)
	succMax := QueueComparer.ImmediateSuccessor(nil, orderMaxPhys[:splitMax])
	require.Greater(t, bytes.Compare(succMax, orderMaxPhys), 0)
	require.Equal(t, len(succMax), QueueComparer.Split(succMax))
	require.Equal(t, DataPrefixLen+1, len(succMax))
	require.Equal(t, QueueV2EligibilityFamily, succMax[DataPrefixLen])

	// Partial carry in QueueID trailing 0xff byte.
	orderCarryKey := makeQueueV2OrderKey(0x01020304050607ff, 500, 1)
	orderCarryPhys := EncodeDataKey(nil, prefix, orderCarryKey)
	carryPfx := orderCarryPhys[:QueueComparer.Split(orderCarryPhys)]
	carrySucc := QueueComparer.ImmediateSuccessor(nil, carryPfx)
	require.Greater(t, bytes.Compare(carrySucc, orderCarryPhys), 0)
	require.Equal(t, len(carrySucc), QueueComparer.Split(carrySucc))

	// Short key under 0x79 (< 26 bytes): full-key split.
	shortOrder := EncodeDataKey(nil, prefix, []byte{QueueV2OrderFamily, 0x01, 0x02})
	require.Equal(t, len(shortOrder), QueueComparer.Split(shortOrder))

	// 2. Eligibility index (0x7A): full-key split.
	eligPhys := EncodeDataKey(nil, prefix, makeQueueV2EligibilityKey(2000, 42))
	require.Equal(t, len(eligPhys), QueueComparer.Split(eligPhys))
	eligSucc := QueueComparer.ImmediateSuccessor(nil, eligPhys)
	require.Greater(t, bytes.Compare(eligSucc, eligPhys), 0)
	require.Equal(t, len(eligSucc), QueueComparer.Split(eligSucc))

	// 3. Exact item index (0x7B): prefix split = 17 + 1 + 16 = 34 bytes (prefix and full key with EnqueueSeq).
	itemPrefixPhys := EncodeDataKey(nil, prefix, makeQueueV2ItemPrefix(42, 99))
	require.Equal(t, DataPrefixLen+1+16, QueueComparer.Split(itemPrefixPhys))
	itemFullPhys := EncodeDataKey(nil, prefix, makeQueueV2ItemKey(42, 99, 7))
	require.Equal(t, DataPrefixLen+1+16, QueueComparer.Split(itemFullPhys))
	itemPfx := itemFullPhys[:QueueComparer.Split(itemFullPhys)]
	itemSucc := QueueComparer.ImmediateSuccessor(nil, itemPfx)
	require.Greater(t, bytes.Compare(itemSucc, itemFullPhys), 0)
	require.Equal(t, len(itemSucc), QueueComparer.Split(itemSucc))

	// Carry across all-0xff ItemKey bytes: must carry into family byte 0x7B -> 0x7C.
	itemAllFF := make([]byte, 1+16)
	itemAllFF[0] = QueueV2ItemFamily
	for i := 1; i < len(itemAllFF); i++ {
		itemAllFF[i] = 0xff
	}
	itemAllFFPhys := EncodeDataKey(nil, prefix, itemAllFF)
	itemAllFFSucc := QueueComparer.ImmediateSuccessor(nil, itemAllFFPhys[:QueueComparer.Split(itemAllFFPhys)])
	require.Greater(t, bytes.Compare(itemAllFFSucc, itemAllFFPhys), 0)
	require.Equal(t, len(itemAllFFSucc), QueueComparer.Split(itemAllFFSucc))
	require.Equal(t, QueueV2MetaFamily, itemAllFFSucc[DataPrefixLen])

	// 3b. Group index (0x78): prefix split = 17 + 1 + 16 = 34 bytes (family + GroupID).
	groupKey := make([]byte, 1+16+8+16+8)
	groupKey[0] = QueueV2GroupFamily
	groupKey[16] = 0x42
	groupPhys := EncodeDataKey(nil, prefix, groupKey)
	require.Equal(t, DataPrefixLen+1+16, QueueComparer.Split(groupPhys))
	groupPfx := groupPhys[:QueueComparer.Split(groupPhys)]
	groupSucc := QueueComparer.ImmediateSuccessor(nil, groupPfx)
	require.Greater(t, bytes.Compare(groupSucc, groupPhys), 0)
	require.Equal(t, len(groupSucc), QueueComparer.Split(groupSucc))

	// 4. Meta family (0x7C): full-key split.
	metaPhys := EncodeDataKey(nil, prefix, makeQueueV2MetaKey(7))
	require.Equal(t, len(metaPhys), QueueComparer.Split(metaPhys))

	// 5. Real Pebble SST prefix-Bloom hits and misses for 0x79 and 0x7B via IngestSortedSST.
	// Use even IDs for present keys so odd absent IDs lie strictly inside the SST key bounds
	// and are rejected by the 10-bit prefix Bloom filter rather than manifest table bounds.
	h, err := db.CreatePartition(ctx, 1, 11, 1)
	require.NoError(t, err)
	defer func() { _ = h.Close() }()

	var entries []Entry
	for qid := uint64(2); qid <= 200; qid += 2 {
		for seq := uint64(1); seq <= 4; seq++ {
			entries = append(entries, Entry{
				Key:   makeQueueV2OrderKey(qid, seq*100, qid*1000+seq),
				Value: []byte(fmt.Sprintf("order-%d-%d", qid, seq)),
			})
		}
	}
	for id := uint64(2); id <= 400; id += 2 {
		entries = append(entries, Entry{
			Key:   makeQueueV2ItemKey(42, id, id*10),
			Value: []byte(fmt.Sprintf("item-%d", id)),
		})
	}
	slices.SortFunc(entries, func(a, b Entry) int { return bytes.Compare(a.Key, b.Key) })

	st, err := h.IngestSortedSST(ctx, NewSliceEntryIterator(entries), IngestOptions{})
	require.NoError(t, err)
	require.Equal(t, 1, st.SSTCount)
	require.Equal(t, uint64(len(entries)), st.KeyCount)

	it, err := h.NewIter(nil, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, it.Close()) }()

	// Existing QueueID prefix lookup on 0x79.
	beforeOrder := db.pebble.Metrics().Filter
	var pfxOrder [1 + 8]byte
	pfxOrder[0] = QueueV2OrderFamily
	binary.BigEndian.PutUint64(pfxOrder[1:9], 14)
	require.True(t, it.SeekPrefixGE(pfxOrder[:]))
	require.Equal(t, "order-14-1", string(it.Value()))

	// Absent odd QueueID prefixes strictly inside [2, 200] should be rejected by the Bloom filter.
	for missingQID := uint64(3); missingQID < 200; missingQID += 2 {
		binary.BigEndian.PutUint64(pfxOrder[1:9], missingQID)
		require.False(t, it.SeekPrefixGE(pfxOrder[:]))
	}
	afterOrder := db.pebble.Metrics().Filter
	orderFilterHits := afterOrder.Hits - beforeOrder.Hits
	orderFilterMisses := afterOrder.Misses - beforeOrder.Misses
	require.Greater(t, orderFilterHits, int64(80), "expected 0x79 prefix Bloom rejections")
	require.Positive(t, orderFilterMisses, "expected 0x79 prefix Bloom match for existing QueueID")

	// Existing and absent odd 0x7B exact item lookups strictly inside [2, 400].
	// Clean IngestSortedSST lands directly at L6; PartitionIter sets UseL6Filters=true
	// so SeekPrefixGE exercises the 42-byte (family + QueueID + ItemKey) L6 Bloom filter.
	beforeItem := db.pebble.Metrics().Filter
	v, ok, err := h.Get(makeQueueV2ItemKey(42, 42, 420))
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "item-42", string(v))

	require.True(t, it.SeekPrefixGE(makeQueueV2ItemPrefix(42, 42)))
	require.Equal(t, "item-42", string(it.Value()))

	for missingItem := uint64(3); missingItem < 400; missingItem += 2 {
		require.False(t, it.SeekPrefixGE(makeQueueV2ItemPrefix(42, missingItem)))
	}
	afterItem := db.pebble.Metrics().Filter
	itemFilterHits := afterItem.Hits - beforeItem.Hits
	itemFilterMisses := afterItem.Misses - beforeItem.Misses
	require.Greater(t, itemFilterHits, int64(150), "expected 0x7B prefix Bloom rejections")
	require.Positive(t, itemFilterMisses, "expected 0x7B prefix Bloom match for existing ItemKey")
	t.Logf("QueueComparer v2 Bloom stats: order(0x79) rejected=%d matched=%d, item(0x7B) rejected=%d matched=%d",
		orderFilterHits, orderFilterMisses, itemFilterHits, itemFilterMisses)
}

type hookEntryIterator struct {
	entries []Entry
	idx     int
	onStep  func(step int)
	err     error
}

func (h *hookEntryIterator) Next() bool {
	h.idx++
	if h.idx >= len(h.entries) {
		return false
	}
	if h.onStep != nil {
		h.onStep(h.idx)
	}
	return true
}

func (h *hookEntryIterator) Key() []byte   { return h.entries[h.idx].Key }
func (h *hookEntryIterator) Value() []byte { return h.entries[h.idx].Value }
func (h *hookEntryIterator) Err() error    { return h.err }

func makeSortedEntries(prefix string, count int, valSize int) []Entry {
	entries := make([]Entry, count)
	pad := bytes.Repeat([]byte("v"), valSize)
	for i := range count {
		k := fmt.Appendf(nil, "%s-%08d", prefix, i)
		v := make([]byte, len(pad))
		copy(v, pad)
		binary.BigEndian.PutUint64(v[:min(8, len(v))], uint64(i))
		entries[i] = Entry{Key: k, Value: v}
	}
	return entries
}

func TestIngestSortedSSTUnitAndParity(t *testing.T) {
	type backend interface {
		ingest(ctx context.Context, iter EntryIterator, opts IngestOptions) (IngestStats, error)
		applySet(k, v []byte) error
		applyDelete(k []byte) error
		get(k []byte) ([]byte, bool, error)
		freeze() error
		hide(ctx context.Context) error
		closeHandle() error
		assertClean(t *testing.T)
	}

	makePebbleBackend := func(t *testing.T, class WorkloadClass) backend {
		t.Helper()
		fs := vfs.NewMem()
		pool, _ := openTestPool(t, class, 1, fs, "/ingest-unit-"+class.String())
		db := pool.DBForGroup(1)
		h, err := db.CreatePartition(context.Background(), 1, 10, 1)
		require.NoError(t, err)
		t.Cleanup(func() { _ = h.Close() })
		return &pebbleTestBackend{class: class, fs: fs, db: db, h: h}
	}

	makeMemBackend := func(t *testing.T) backend {
		t.Helper()
		mp, err := NewMemPool(ClassQueue, 1, 0, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = mp.Close() })
		h, err := mp.CreatePartition(context.Background(), 1, 10, 1)
		require.NoError(t, err)
		t.Cleanup(func() { _ = h.Close() })
		return &memTestBackend{h: h}
	}

	backends := []struct {
		label string
		make  func(t *testing.T) backend
	}{
		{"pebble-queue", func(t *testing.T) backend { return makePebbleBackend(t, ClassQueue) }},
		{"pebble-kv", func(t *testing.T) backend { return makePebbleBackend(t, ClassKV) }},
		{"mempool", makeMemBackend},
	}

	for _, tc := range backends {
		t.Run(tc.label, func(t *testing.T) {
			ctx := context.Background()

			// 1. Happy path + multi-SST rotation.
			b := tc.make(t)
			entries := makeSortedEntries("k", 200, 256)
			st, err := b.ingest(ctx, NewSliceEntryIterator(entries), IngestOptions{MaxSSTBytes: 8 << 10})
			require.NoError(t, err)
			require.Greater(t, st.SSTCount, 1, "expected multi-SST rotation")
			require.Equal(t, uint64(len(entries)), st.KeyCount)
			require.Positive(t, st.BytesWritten)
			require.Zero(t, st.FilteredDeletes)
			b.assertClean(t)

			for _, e := range entries {
				got, ok, gerr := b.get(e.Key)
				require.NoError(t, gerr)
				require.True(t, ok)
				require.Equal(t, e.Value, got)
			}

			// 2. Empty iterator is a clean no-op.
			stEmpty, err := b.ingest(ctx, NewSliceEntryIterator(nil), IngestOptions{})
			require.NoError(t, err)
			require.Zero(t, stEmpty.SSTCount)
			require.Zero(t, stEmpty.KeyCount)
			b.assertClean(t)

			// 3. Invalid arguments: nil iterator, negative MaxSSTBytes, empty key.
			_, err = b.ingest(ctx, nil, IngestOptions{})
			require.ErrorIs(t, err, ErrInvalidArg)
			_, err = b.ingest(ctx, NewSliceEntryIterator(entries), IngestOptions{MaxSSTBytes: -1})
			require.ErrorIs(t, err, ErrInvalidArg)
			_, err = b.ingest(ctx, NewSliceEntryIterator([]Entry{{Key: nil, Value: []byte("x")}}), IngestOptions{})
			require.ErrorIs(t, err, ErrInvalidArg)
			b.assertClean(t)

			// 4. Out-of-order and duplicate keys rejected with ErrOutOfOrderKey + 0 leaked temp files.
			unsorted := []Entry{
				{Key: []byte("b"), Value: []byte("1")},
				{Key: []byte("a"), Value: []byte("2")},
			}
			_, err = b.ingest(ctx, NewSliceEntryIterator(unsorted), IngestOptions{})
			require.ErrorIs(t, err, ErrOutOfOrderKey)
			require.ErrorIs(t, err, ErrInvalidArg)
			b.assertClean(t)

			dup := []Entry{
				{Key: []byte("a"), Value: []byte("1")},
				{Key: []byte("a"), Value: []byte("2")},
			}
			_, err = b.ingest(ctx, NewSliceEntryIterator(dup), IngestOptions{})
			require.ErrorIs(t, err, ErrOutOfOrderKey)
			b.assertClean(t)

			// 5. Context cancellation during build cleans up temp SSTs.
			cctx, cancel := context.WithCancel(ctx)
			cancelIter := &hookEntryIterator{
				entries: makeSortedEntries("c", 150, 128),
				idx:     -1,
				onStep: func(step int) {
					if step == 70 {
						cancel()
					}
				},
			}
			_, err = b.ingest(cctx, cancelIter, IngestOptions{MaxSSTBytes: 2 << 10})
			require.ErrorIs(t, err, context.Canceled)
			b.assertClean(t)

			// 6. PostBuildDeletes filtering:
			//    - excludes deleted keys (including 100% elision of an SST)
			//    - preserves a concurrent Delete(k)+Set(k, newVal) when ApplyPostBuildDeletesToDB == false
			//    - deletes older-SST versions when ApplyPostBuildDeletesToDB == true
			bFilt := tc.make(t)
			require.NoError(t, bFilt.applySet([]byte("f-00000001"), []byte("older-sst-val")))
			filtEntries := makeSortedEntries("f", 40, 128)
			// Pre-commit a newer value on f-00000005 simulating Delete + re-insert during build.
			require.NoError(t, bFilt.applySet([]byte("f-00000005"), []byte("re-inserted-newer")))

			stFilt, err := bFilt.ingest(ctx, NewSliceEntryIterator(filtEntries), IngestOptions{
				MaxSSTBytes: 1024, // multiple small SSTs
				PostBuildDeletes: func() [][]byte {
					// Delete keys 0..9 (wiping out first SST completely) plus key 5 (re-inserted).
					var dels [][]byte
					for i := range 10 {
						dels = append(dels, fmt.Appendf(nil, "f-%08d", i))
					}
					// Duplicate & out-of-order entries in PostBuildDeletes must be handled cleanly.
					dels = append(dels, []byte("f-00000000"), []byte("f-00000025"))
					return dels
				},
			})
			require.NoError(t, err)
			require.Equal(t, uint64(11), stFilt.FilteredDeletes)
			require.Equal(t, uint64(40-11), stFilt.KeyCount)
			bFilt.assertClean(t)

			// Re-inserted key 5 must not have been clobbered.
			got5, ok5, err := bFilt.get([]byte("f-00000005"))
			require.NoError(t, err)
			require.True(t, ok5)
			require.Equal(t, []byte("re-inserted-newer"), got5)

			// Key 25 was filtered out and never existed before -> absent.
			_, ok25, err := bFilt.get([]byte("f-00000025"))
			require.NoError(t, err)
			require.False(t, ok25)

			// Key 20 was kept -> present with ingested value.
			got20, ok20, err := bFilt.get([]byte("f-00000020"))
			require.NoError(t, err)
			require.True(t, ok20)
			require.Equal(t, filtEntries[20].Value, got20)

			// Now test ApplyPostBuildDeletesToDB=true removing all keys from ingest + older DB version.
			stAllDel, err := bFilt.ingest(ctx, NewSliceEntryIterator([]Entry{
				{Key: []byte("f-00000001"), Value: []byte("stale")},
			}), IngestOptions{
				PostBuildDeletes: func() [][]byte {
					return [][]byte{[]byte("f-00000001")}
				},
				ApplyPostBuildDeletesToDB: true,
			})
			require.NoError(t, err)
			require.Equal(t, 0, stAllDel.SSTCount)
			require.Equal(t, uint64(0), stAllDel.KeyCount)
			require.Equal(t, uint64(1), stAllDel.FilteredDeletes)
			_, ok1, err := bFilt.get([]byte("f-00000001"))
			require.NoError(t, err)
			require.False(t, ok1, "ApplyPostBuildDeletesToDB must remove older-SST copy too")
			bFilt.assertClean(t)

			// 7. Frozen partition rejection (both pre-build AND mid-build) with 0 leaked temp SSTs.
			bFrozen := tc.make(t)
			midFreezeIter := &hookEntryIterator{
				entries: makeSortedEntries("fr", 30, 128),
				idx:     -1,
				onStep: func(step int) {
					if step == 10 {
						require.NoError(t, bFrozen.freeze())
					}
				},
			}
			_, err = bFrozen.ingest(ctx, midFreezeIter, IngestOptions{MaxSSTBytes: 1024})
			require.ErrorIs(t, err, ErrPartitionFrozen)
			bFrozen.assertClean(t)

			_, err = bFrozen.ingest(ctx, NewSliceEntryIterator(makeSortedEntries("fr2", 5, 32)), IngestOptions{})
			require.ErrorIs(t, err, ErrPartitionFrozen)
			bFrozen.assertClean(t)

			// 8. Hidden/deleted partition rejection (both mid-build AND pre-build) with 0 leaked temp SSTs.
			bHidden := tc.make(t)
			midHideIter := &hookEntryIterator{
				entries: makeSortedEntries("hd", 30, 128),
				idx:     -1,
				onStep: func(step int) {
					if step == 10 {
						require.NoError(t, bHidden.hide(ctx))
					}
				},
			}
			_, err = bHidden.ingest(ctx, midHideIter, IngestOptions{MaxSSTBytes: 1024})
			require.ErrorIs(t, err, ErrPartitionDeleted)
			bHidden.assertClean(t)

			_, err = bHidden.ingest(ctx, NewSliceEntryIterator(makeSortedEntries("hd2", 5, 32)), IngestOptions{})
			require.ErrorIs(t, err, ErrPartitionDeleted)
			bHidden.assertClean(t)

			// 9. Closed partition rejection (both mid-build AND pre-build) with 0 leaked temp SSTs.
			bClosed := tc.make(t)
			midCloseIter := &hookEntryIterator{
				entries: makeSortedEntries("cl", 30, 128),
				idx:     -1,
				onStep: func(step int) {
					if step == 10 {
						require.NoError(t, bClosed.closeHandle())
					}
				},
			}
			_, err = bClosed.ingest(ctx, midCloseIter, IngestOptions{MaxSSTBytes: 1024})
			require.ErrorIs(t, err, ErrPartitionClosed)
			require.ErrorIs(t, err, ErrClosed)
			bClosed.assertClean(t)

			_, err = bClosed.ingest(ctx, NewSliceEntryIterator(makeSortedEntries("cl2", 5, 32)), IngestOptions{})
			require.ErrorIs(t, err, ErrPartitionClosed)
			bClosed.assertClean(t)
		})
	}
}

type pebbleTestBackend struct {
	class WorkloadClass
	fs    vfs.FS
	db    *DB
	h     *PartitionHandle
	seq   uint64
}

func (b *pebbleTestBackend) ingest(ctx context.Context, iter EntryIterator, opts IngestOptions) (IngestStats, error) {
	return b.h.IngestSortedSST(ctx, iter, opts)
}
func (b *pebbleTestBackend) applySet(k, v []byte) error {
	b.seq++
	return b.h.Apply(func(w *PartitionWriter) error {
		return w.Set(k, v)
	}, PartitionMeta{AppliedPartitionSeq: b.seq, OwnershipEpoch: 1}, b.seq)
}
func (b *pebbleTestBackend) applyDelete(k []byte) error {
	b.seq++
	return b.h.Apply(func(w *PartitionWriter) error {
		return w.Delete(k)
	}, PartitionMeta{AppliedPartitionSeq: b.seq, OwnershipEpoch: 1}, b.seq)
}
func (b *pebbleTestBackend) get(k []byte) ([]byte, bool, error) { return b.h.Get(k) }
func (b *pebbleTestBackend) freeze() error {
	return b.h.ApplyControlMeta(PartitionMeta{
		State:          StateFrozen,
		OwnershipEpoch: 1,
		FrozenAtSeq:    b.seq,
		FrozenEpoch:    1,
	}, 0)
}
func (b *pebbleTestBackend) hide(ctx context.Context) error { return b.h.HideAndScheduleReclaim(ctx) }
func (b *pebbleTestBackend) closeHandle() error             { return b.h.Close() }
func (b *pebbleTestBackend) assertClean(t *testing.T)       { assertNoLeakedTempSSTs(t, b.fs, b.db) }

type memTestBackend struct {
	h   *MemPartitionHandle
	seq uint64
}

func (b *memTestBackend) ingest(ctx context.Context, iter EntryIterator, opts IngestOptions) (IngestStats, error) {
	return b.h.IngestSortedSST(ctx, iter, opts)
}
func (b *memTestBackend) applySet(k, v []byte) error {
	b.seq++
	return b.h.Apply(func(w *MemPartitionWriter) error {
		return w.Set(k, v)
	}, PartitionMeta{AppliedPartitionSeq: b.seq, OwnershipEpoch: 1}, b.seq)
}
func (b *memTestBackend) applyDelete(k []byte) error {
	b.seq++
	return b.h.Apply(func(w *MemPartitionWriter) error {
		return w.Delete(k)
	}, PartitionMeta{AppliedPartitionSeq: b.seq, OwnershipEpoch: 1}, b.seq)
}
func (b *memTestBackend) get(k []byte) ([]byte, bool, error) { return b.h.Get(k) }
func (b *memTestBackend) freeze() error {
	return b.h.ApplyControlMeta(PartitionMeta{
		State:          StateFrozen,
		OwnershipEpoch: 1,
		FrozenAtSeq:    b.seq,
		FrozenEpoch:    1,
	}, 0)
}
func (b *memTestBackend) hide(ctx context.Context) error { return b.h.HideAndScheduleReclaim(ctx) }
func (b *memTestBackend) closeHandle() error             { return b.h.Close() }
func (b *memTestBackend) assertClean(_ *testing.T)       {}

// TestIngestSortedSSTZeroResurrectionAndStallStats exercises active-partition
// SST ingestion under concurrent Apply(Delete) writers and continuous lock-free
// Get() readers across 25,000 keys (5 rounds x 5,000 keys), asserting zero
// visible or final delete resurrections, zero lost live keys, and recording
// full compaction/flush/stall statistics (including an explicit memtable-overlap
// scenario).
func TestIngestSortedSSTZeroResurrectionAndStallStats(t *testing.T) {
	ctx := context.Background()
	fs := vfs.NewMem()
	pool, _ := openTestPool(t, ClassQueue, 1, fs, "/ingest-resurrection-torture")
	db := pool.DBForGroup(1)

	h, err := db.CreatePartition(ctx, 1, 21, 1)
	require.NoError(t, err)
	defer func() { _ = h.Close() }()

	const (
		rounds       = 5
		keysPerRound = 5000 // 25,000 total keys
		numReaders   = 4
		numDeleters  = 4
		valSize      = 96
	)

	var (
		delMu            sync.Mutex
		pendingDeletes   [][]byte // deletes committed since round start, read by PostBuildDeletes under applyMu
		allDeleted       = make(map[string]struct{})
		confirmedMu      sync.RWMutex
		confirmedDeleted [][]byte // keys whose Apply(Delete) has already returned; readers must never see them alive
		resurrections    atomic.Int64
		readerReads      atomic.Int64
		applySeq         atomic.Uint64
		stopReaders      atomic.Bool
		readerWG         sync.WaitGroup
	)

	// Launch continuous lock-free Get() reader goroutines watching all confirmed-deleted keys.
	for r := range numReaders {
		readerWG.Add(1)
		go func(id int) {
			defer readerWG.Done()
			cursor := id * 17
			for !stopReaders.Load() {
				confirmedMu.RLock()
				n := len(confirmedDeleted)
				if n == 0 {
					confirmedMu.RUnlock()
					continue
				}
				// Sample up to 64 recently deleted keys per pass.
				start := max(0, n-256)
				batch := make([][]byte, 0, 64)
				for i := range 64 {
					idx := start + ((cursor + i*7) % (n - start))
					batch = append(batch, confirmedDeleted[idx])
				}
				confirmedMu.RUnlock()
				cursor += 13

				for _, k := range batch {
					_, found, gerr := h.Get(k)
					readerReads.Add(1)
					if gerr != nil {
						resurrections.Add(1)
						return
					}
					if found {
						resurrections.Add(1)
					}
				}
			}
		}(r)
	}

	allEntries := make([]Entry, 0, rounds*keysPerRound)
	var (
		totalFiltered    uint64
		totalSSTs        int
		totalBytes       uint64
		totalFlushes     uint64
		totalStallsDelta uint64
		maxL0Sublevels   int32
		maxDebtBytes     uint64
	)

	for round := range rounds {
		roundEntries := make([]Entry, keysPerRound)
		for i := range keysPerRound {
			itemID := uint64(round*keysPerRound + i + 1)
			k := makeQueueV2OrderKey(uint64(round+1), uint64(i*10), itemID)
			v := bytes.Repeat([]byte{byte('a' + round)}, valSize)
			binary.BigEndian.PutUint64(v[:8], itemID)
			roundEntries[i] = Entry{Key: k, Value: v}
		}
		allEntries = append(allEntries, roundEntries...)

		delMu.Lock()
		pendingDeletes = pendingDeletes[:0]
		delMu.Unlock()

		// Spawn concurrent deleters firing Apply(Delete) across ~20% of this round's keys
		// while IngestSortedSST builds SSTs off-lock and acquires applyMu.
		buildStarted := make(chan struct{})
		var startOnce sync.Once
		var delWG sync.WaitGroup
		for d := range numDeleters {
			delWG.Add(1)
			go func(worker int) {
				defer delWG.Done()
				<-buildStarted
				for i := worker; i < keysPerRound; i += numDeleters * 5 {
					k := roundEntries[i].Key
					// Record k in pendingDeletes inside h.Apply's fn (while applyMu is held!)
					// so PostBuildDeletes is strictly linearizable with Apply(Delete).
					err := h.Apply(func(w *PartitionWriter) error {
						if err := w.Delete(k); err != nil {
							return err
						}
						delMu.Lock()
						pendingDeletes = append(pendingDeletes, k)
						allDeleted[string(k)] = struct{}{}
						delMu.Unlock()
						return nil
					}, PartitionMeta{OwnershipEpoch: 1}, 0)
					if err != nil {
						t.Errorf("concurrent Apply(Delete) failed: %v", err)
						return
					}
					applySeq.Add(1)

					confirmedMu.Lock()
					confirmedDeleted = append(confirmedDeleted, k)
					confirmedMu.Unlock()
				}
			}(d)
		}

		hookIter := &hookEntryIterator{
			entries: roundEntries,
			idx:     -1,
			onStep: func(step int) {
				if step == 0 {
					startOnce.Do(func() { close(buildStarted) })
				}
			},
		}

		st, err := h.IngestSortedSST(ctx, hookIter, IngestOptions{
			MaxSSTBytes: 128 << 10, // rotate into multiple SSTs per round
			PostBuildDeletes: func() [][]byte {
				delMu.Lock()
				out := slices.Clone(pendingDeletes)
				delMu.Unlock()
				return out
			},
		})
		require.NoError(t, err)
		delWG.Wait()

		totalFiltered += st.FilteredDeletes
		totalSSTs += st.SSTCount
		totalBytes += st.BytesWritten
		totalFlushes += st.MemtableFlushes
		totalStallsDelta += st.WriteStallsDelta
		if st.L0Sublevels > maxL0Sublevels {
			maxL0Sublevels = st.L0Sublevels
		}
		if st.CompactionDebtBytes > maxDebtBytes {
			maxDebtBytes = st.CompactionDebtBytes
		}
		t.Logf("round=%d sstCount=%d keyCount=%d bytes=%d filteredDeletes=%d memOverlaps=%d memFlushes=%d l0Sublevels=%d debtBytes=%d writeStallsDelta=%d",
			round, st.SSTCount, st.KeyCount, st.BytesWritten, st.FilteredDeletes,
			st.MemtableOverlaps, st.MemtableFlushes, st.L0Sublevels, st.CompactionDebtBytes, st.WriteStallsDelta)
	}

	stopReaders.Store(true)
	readerWG.Wait()

	require.Zero(t, resurrections.Load(), "concurrent lock-free readers must never observe a resurrected key")
	require.Positive(t, readerReads.Load(), "expected concurrent readers to execute Get loops")
	require.Positive(t, totalFiltered, "expected concurrent deletes to trigger SST filtering")
	assertNoLeakedTempSSTs(t, fs, db)

	// Verify final post-ingest state: 0 resurrected keys, 0 lost live keys!
	delMu.Lock()
	deletedSnapshot := make(map[string]struct{}, len(allDeleted))
	for k := range allDeleted {
		deletedSnapshot[k] = struct{}{}
	}
	delMu.Unlock()

	liveChecked := 0
	deletedChecked := 0
	for _, e := range allEntries {
		got, found, gerr := h.Get(e.Key)
		require.NoError(t, gerr)
		if _, wasDeleted := deletedSnapshot[string(e.Key)]; wasDeleted {
			require.False(t, found, "deleted key %x was resurrected after ingest", e.Key)
			deletedChecked++
		} else {
			require.True(t, found, "live key %x was lost after ingest", e.Key)
			require.Equal(t, e.Value, got)
			liveChecked++
		}
	}
	require.Positive(t, deletedChecked)
	require.Equal(t, rounds*keysPerRound, liveChecked+deletedChecked)

	t.Logf("Torture summary: totalKeys=%d live=%d deleted=%d filteredInSST=%d readerGets=%d resurrections=%d totalSSTs=%d totalBytes=%d totalFlushes=%d maxL0Sublevels=%d maxDebtBytes=%d writeStallsDelta=%d",
		len(allEntries), liveChecked, deletedChecked, totalFiltered, readerReads.Load(), resurrections.Load(),
		totalSSTs, totalBytes, totalFlushes, maxL0Sublevels, maxDebtBytes, totalStallsDelta)

	// Explicit memtable-overlap subtest: write live keys into the active memtable
	// within the exact ingested key range, then ingest an SST overlapping them.
	t.Run("MemtableOverlapFlushAndStallStats", func(t *testing.T) {
		h2, err := db.CreatePartition(ctx, 1, 22, 1)
		require.NoError(t, err)
		defer func() { _ = h2.Close() }()
		// Flush partition creation so the subsequent Apply stays in the active
		// memtable and exercises Pebble's memtable-overlap ingest path.
		require.NoError(t, db.FlushContext(ctx))

		// Put live keys in memtable without flushing.
		require.NoError(t, h2.Apply(func(w *PartitionWriter) error {
			for i := 0; i < 200; i += 2 {
				k := makeQueueV2ItemKey(1, uint64(i+1), uint64(i+1))
				if err := w.Set(k, []byte("from-memtable")); err != nil {
					return err
				}
			}
			return nil
		}, PartitionMeta{AppliedPartitionSeq: 1, OwnershipEpoch: 1}, 1))

		// Build sorted SST covering odd keys in the same range [1..200].
		var overlapEntries []Entry
		for i := 1; i < 200; i += 2 {
			overlapEntries = append(overlapEntries, Entry{
				Key:   makeQueueV2ItemKey(1, uint64(i+1), uint64(i+1)),
				Value: []byte("from-ingested-sst"),
			})
		}
		slices.SortFunc(overlapEntries, func(a, b Entry) int { return bytes.Compare(a.Key, b.Key) })

		st, err := h2.IngestSortedSST(ctx, NewSliceEntryIterator(overlapEntries), IngestOptions{})
		require.NoError(t, err)
		require.Equal(t, 1, st.SSTCount)
		require.Equal(t, uint64(len(overlapEntries)), st.KeyCount)
		require.Positive(t, st.MemtableOverlaps, "expected Pebble to report memtable overlap")
		require.Positive(t, st.MemtableFlushes, "expected memtable flush for overlapping ingest")
		assertNoLeakedTempSSTs(t, fs, db)

		for i := range 200 {
			got, ok, gerr := h2.Get(makeQueueV2ItemKey(1, uint64(i+1), uint64(i+1)))
			require.NoError(t, gerr)
			require.True(t, ok)
			if i%2 == 0 {
				require.Equal(t, []byte("from-memtable"), got)
			} else {
				require.Equal(t, []byte("from-ingested-sst"), got)
			}
		}
		t.Logf("Memtable-overlap ingest stats: sst=%d keys=%d bytes=%d memOverlaps=%d memFlushes=%d approxL0Bytes=%d l0Sublevels=%d debtBytes=%d writeStallsDelta=%d",
			st.SSTCount, st.KeyCount, st.BytesWritten, st.MemtableOverlaps, st.MemtableFlushes,
			st.ApproxIngestedIntoL0Bytes, st.L0Sublevels, st.CompactionDebtBytes, st.WriteStallsDelta)
	})
}

func TestIngestSortedSSTCrashClone(t *testing.T) {
	ctx := context.Background()
	fs := vfs.NewCrashableMem()
	const dir = "/ingest-crash-clone"

	reopenAndVerify := func(t *testing.T, crashedFS vfs.FS, expected map[string][]byte) {
		t.Helper()
		p, _ := openTestPool(t, ClassQueue, 1, crashedFS, dir)
		db := p.DBForGroup(1)
		assertNoLeakedTempSSTs(t, crashedFS, db)

		h, err := db.OpenPartition(1, 30)
		require.NoError(t, err)
		defer func() { _ = h.Close() }()

		it, err := h.NewIter(nil, nil)
		require.NoError(t, err)
		defer func() { require.NoError(t, it.Close()) }()

		got := make(map[string][]byte)
		for ok := it.First(); ok; ok = it.Next() {
			got[string(it.LogicalKey())] = slices.Clone(it.Value())
		}
		require.NoError(t, it.Error())
		require.Equal(t, len(expected), len(got))
		for k, wantV := range expected {
			require.Equal(t, wantV, got[k], "mismatch for key %x", []byte(k))
		}
	}

	pool, _ := openTestPool(t, ClassQueue, 1, fs, dir)
	db := pool.DBForGroup(1)
	h, err := db.CreatePartition(ctx, 1, 30, 1)
	require.NoError(t, err)
	defer func() { _ = h.Close() }()

	// Baseline flushed keys before any ingest.
	preExpected := make(map[string][]byte)
	require.NoError(t, h.Apply(func(w *PartitionWriter) error {
		for i := uint64(1); i <= 20; i++ {
			k := makeQueueV2MetaKey(i)
			v := fmt.Appendf(nil, "pre-%d", i)
			preExpected[string(k)] = v
			if err := w.Set(k, v); err != nil {
				return err
			}
		}
		return nil
	}, PartitionMeta{AppliedPartitionSeq: 1, OwnershipEpoch: 1}, 1))
	require.NoError(t, db.FlushContext(ctx))

	// Crash point 1: Crash before ingest (captured inside PostBuildDeletes while
	// temp SST files are already written in ingest-tmp/).
	batch1 := makeSortedEntries("ing1", 200, 64)
	var crashBeforeIngest vfs.FS
	st1, err := h.IngestSortedSST(ctx, NewSliceEntryIterator(batch1), IngestOptions{
		MaxSSTBytes: 8 << 10,
		PostBuildDeletes: func() [][]byte {
			// Verify temp SST files exist right now before crash clone.
			tmpList, lerr := fs.List(db.ingestTmpDir())
			require.NoError(t, lerr)
			require.NotEmpty(t, tmpList)
			crashBeforeIngest = fs.CrashClone(vfs.CrashCloneCfg{})
			return nil
		},
	})
	require.NoError(t, err)
	require.Equal(t, uint64(len(batch1)), st1.KeyCount)

	// Crash point 2: Crash right after clean ingest (no explicit db.Flush()).
	crashAfterCleanIngest := fs.CrashClone(vfs.CrashCloneCfg{})

	afterCleanExpected := make(map[string][]byte, len(preExpected)+len(batch1))
	for k, v := range preExpected {
		afterCleanExpected[k] = v
	}
	for _, e := range batch1 {
		afterCleanExpected[string(e.Key)] = e.Value
	}

	// Crash point 3: Overlapping ingest (live memtable keys inside ingested range),
	// crash right after IngestSortedSST returns (no explicit db.Flush()).
	overlapExpected := make(map[string][]byte, len(afterCleanExpected)+200)
	for k, v := range afterCleanExpected {
		overlapExpected[k] = v
	}
	require.NoError(t, h.Apply(func(w *PartitionWriter) error {
		for i := 0; i < 100; i += 2 {
			k := fmt.Appendf(nil, "ing2-%08d", i)
			v := []byte("mem-live")
			overlapExpected[string(k)] = v
			if err := w.Set(k, v); err != nil {
				return err
			}
		}
		return nil
	}, PartitionMeta{AppliedPartitionSeq: 2, OwnershipEpoch: 1}, 2))

	var batch2 []Entry
	for i := 1; i < 100; i += 2 {
		k := fmt.Appendf(nil, "ing2-%08d", i)
		v := []byte("sst-overlap")
		batch2 = append(batch2, Entry{Key: k, Value: v})
		overlapExpected[string(k)] = v
	}
	st2, err := h.IngestSortedSST(ctx, NewSliceEntryIterator(batch2), IngestOptions{})
	require.NoError(t, err)
	require.Positive(t, st2.MemtableOverlaps)
	crashAfterOverlapIngest := fs.CrashClone(vfs.CrashCloneCfg{})

	// Crash point 4: Post-ingest Apply(Delete) + FlushContext, then crash.
	afterDeleteExpected := make(map[string][]byte, len(overlapExpected))
	for k, v := range overlapExpected {
		afterDeleteExpected[k] = v
	}
	require.NoError(t, h.Apply(func(w *PartitionWriter) error {
		for i := range 50 {
			k := batch1[i].Key
			delete(afterDeleteExpected, string(k))
			if err := w.Delete(k); err != nil {
				return err
			}
		}
		return nil
	}, PartitionMeta{AppliedPartitionSeq: 3, OwnershipEpoch: 1}, 3))
	require.NoError(t, db.FlushContext(ctx))
	crashAfterPostDelete := fs.CrashClone(vfs.CrashCloneCfg{})

	t.Run("BeforeIngest", func(t *testing.T) {
		reopenAndVerify(t, crashBeforeIngest, preExpected)
	})
	t.Run("RightAfterCleanIngest", func(t *testing.T) {
		reopenAndVerify(t, crashAfterCleanIngest, afterCleanExpected)
	})
	t.Run("RightAfterOverlapIngest", func(t *testing.T) {
		reopenAndVerify(t, crashAfterOverlapIngest, overlapExpected)
	})
	t.Run("AfterPostIngestDelete", func(t *testing.T) {
		reopenAndVerify(t, crashAfterPostDelete, afterDeleteExpected)
	})
}

func TestIngestSortedSSTExportImportG1G2G1(t *testing.T) {
	ctx := context.Background()

	// Build a rich dataset spanning all four Queue v2 key families (0x79..0x7C).
	var dataset []Entry
	for qid := uint64(1); qid <= 15; qid++ {
		dataset = append(dataset, Entry{
			Key:   makeQueueV2EligibilityKey(qid*1000, qid),
			Value: fmt.Appendf(nil, "elig-%d", qid),
		})
		for seq := uint64(1); seq <= 20; seq++ {
			itemID := qid*100 + seq
			dataset = append(dataset, Entry{
				Key:   makeQueueV2OrderKey(qid, seq*50, itemID),
				Value: fmt.Appendf(nil, "order-%d-%d", qid, seq),
			})
			dataset = append(dataset, Entry{
				Key:   makeQueueV2ItemKey(qid, itemID, seq),
				Value: bytes.Repeat([]byte{byte(qid)}, 64),
			})
		}
	}
	for seg := uint64(1); seg <= 10; seg++ {
		dataset = append(dataset, Entry{
			Key:   makeQueueV2MetaKey(seg),
			Value: fmt.Appendf(nil, "seg-meta-%d", seg),
		})
	}
	slices.SortFunc(dataset, func(a, b Entry) int { return bytes.Compare(a.Key, b.Key) })

	t.Run("PebblePool", func(t *testing.T) {
		fs := vfs.NewMem()
		pool, _ := openTestPool(t, ClassQueue, 2, fs, "/ingest-g1-g2-g1")
		const (
			g1     uint32                = 1
			g2     uint32                = 2
			partID partition.PartitionID = 77
		)

		hG1, err := pool.CreatePartition(ctx, g1, partID, 1)
		require.NoError(t, err)
		defer func() { _ = hG1.Close() }()

		st, err := hG1.IngestSortedSST(ctx, NewSliceEntryIterator(dataset), IngestOptions{MaxSSTBytes: 16 << 10})
		require.NoError(t, err)
		require.Greater(t, st.SSTCount, 1)
		require.Equal(t, uint64(len(dataset)), st.KeyCount)

		// Export G1 -> Import G2.
		var exportedG1 []Entry
		metaG1, err := ExportPartition(ctx, hG1, func(lk, val []byte) error {
			exportedG1 = append(exportedG1, Entry{Key: slices.Clone(lk), Value: slices.Clone(val)})
			return nil
		})
		require.NoError(t, err)
		require.Equal(t, len(dataset), len(exportedG1))

		metaG2 := metaG1
		metaG2.OwnershipEpoch = 2
		_, err = ImportPartition(ctx, pool.DBForGroup(g2), g2, partID, metaG2, NewSliceEntryIterator(exportedG1))
		require.NoError(t, err)

		hG2, err := pool.OpenPartition(g2, partID)
		require.NoError(t, err)
		defer func() { _ = hG2.Close() }()

		// Export G2 -> Import back onto G1 (new incarnation replacing G1).
		var exportedG2 []Entry
		metaFromG2, err := ExportPartition(ctx, hG2, func(lk, val []byte) error {
			exportedG2 = append(exportedG2, Entry{Key: slices.Clone(lk), Value: slices.Clone(val)})
			return nil
		})
		require.NoError(t, err)
		require.Equal(t, len(dataset), len(exportedG2))

		metaBackG1 := metaFromG2
		metaBackG1.OwnershipEpoch = 3
		_, err = ImportPartition(ctx, pool.DBForGroup(g1), g1, partID, metaBackG1, NewSliceEntryIterator(exportedG2))
		require.NoError(t, err)

		hG1New, err := pool.OpenPartition(g1, partID)
		require.NoError(t, err)
		defer func() { _ = hG1New.Close() }()

		// Assert byte-for-byte identical keys & values after G1 -> G2 -> G1 roundtrip.
		it, err := hG1New.NewIter(nil, nil)
		require.NoError(t, err)
		defer func() { require.NoError(t, it.Close()) }()

		idx := 0
		for ok := it.First(); ok; ok = it.Next() {
			require.Less(t, idx, len(dataset))
			require.Equal(t, dataset[idx].Key, it.LogicalKey())
			require.Equal(t, dataset[idx].Value, it.Value())
			idx++
		}
		require.NoError(t, it.Error())
		require.Equal(t, len(dataset), idx)
	})

	t.Run("MemPool", func(t *testing.T) {
		mp, err := NewMemPool(ClassQueue, 2, 0, nil)
		require.NoError(t, err)
		defer func() { _ = mp.Close() }()
		const (
			g1     uint32                = 1
			g2     uint32                = 2
			partID partition.PartitionID = 77
		)

		hG1, err := mp.CreatePartition(ctx, g1, partID, 1)
		require.NoError(t, err)
		defer func() { _ = hG1.Close() }()

		st, err := hG1.IngestSortedSST(ctx, NewSliceEntryIterator(dataset), IngestOptions{MaxSSTBytes: 16 << 10})
		require.NoError(t, err)
		require.Greater(t, st.SSTCount, 1)
		require.Equal(t, uint64(len(dataset)), st.KeyCount)

		var exportedG1 []Entry
		metaG1, err := ExportMemPartition(ctx, hG1, func(lk, val []byte) error {
			exportedG1 = append(exportedG1, Entry{Key: slices.Clone(lk), Value: slices.Clone(val)})
			return nil
		})
		require.NoError(t, err)

		metaG2 := metaG1
		metaG2.OwnershipEpoch = 2
		_, err = ImportMemPartition(ctx, mp.DBForGroup(g2), g2, partID, metaG2, NewSliceEntryIterator(exportedG1))
		require.NoError(t, err)

		hG2, err := mp.OpenPartition(g2, partID)
		require.NoError(t, err)
		defer func() { _ = hG2.Close() }()

		var exportedG2 []Entry
		metaFromG2, err := ExportMemPartition(ctx, hG2, func(lk, val []byte) error {
			exportedG2 = append(exportedG2, Entry{Key: slices.Clone(lk), Value: slices.Clone(val)})
			return nil
		})
		require.NoError(t, err)

		metaBackG1 := metaFromG2
		metaBackG1.OwnershipEpoch = 3
		_, err = ImportMemPartition(ctx, mp.DBForGroup(g1), g1, partID, metaBackG1, NewSliceEntryIterator(exportedG2))
		require.NoError(t, err)

		hG1New, err := mp.OpenPartition(g1, partID)
		require.NoError(t, err)
		defer func() { _ = hG1New.Close() }()

		it, err := hG1New.NewIter(nil, nil)
		require.NoError(t, err)
		defer func() { require.NoError(t, it.Close()) }()

		idx := 0
		for ok := it.First(); ok; ok = it.Next() {
			require.Less(t, idx, len(dataset))
			require.Equal(t, dataset[idx].Key, it.LogicalKey())
			require.Equal(t, dataset[idx].Value, it.Value())
			idx++
		}
		require.NoError(t, it.Error())
		require.Equal(t, len(dataset), idx)
	})
}

func TestIngestSortedSSTExcludeKeysRangesAndCancelParity(t *testing.T) {
	type parityBackend interface {
		ingest(ctx context.Context, iter EntryIterator, opts IngestOptions) (IngestStats, error)
		applySet(k, v []byte) error
		applyDeleteRange(start, end []byte) error
		get(k []byte) ([]byte, bool, error)
		flush(ctx context.Context) error
		assertClean(t *testing.T)
	}

	makePebble := func(t *testing.T) parityBackend {
		t.Helper()
		fs := vfs.NewMem()
		pool, _ := openTestPool(t, ClassQueue, 1, fs, "/ingest-exclude-parity")
		db := pool.DBForGroup(1)
		h, err := db.CreatePartition(context.Background(), 1, 88, 1)
		require.NoError(t, err)
		t.Cleanup(func() { _ = h.Close() })
		return &excludeParityPebble{fs: fs, db: db, h: h}
	}

	makeMem := func(t *testing.T) (parityBackend, *MemDB) {
		t.Helper()
		mp, err := NewMemPool(ClassQueue, 1, 0, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = mp.Close() })
		h, err := mp.CreatePartition(context.Background(), 1, 88, 1)
		require.NoError(t, err)
		t.Cleanup(func() { _ = h.Close() })
		return &excludeParityMem{h: h}, mp.DBForGroup(1)
	}

	runCommon := func(t *testing.T, newBackend func(t *testing.T) parityBackend) {
		ctx := context.Background()

		// 1. P1 regression: concurrent Apply(Set(k, "newer-val")) during SST build
		// must preserve "newer-val" via PostBuildExcludeKeys, even when
		// ApplyPostBuildDeletesToDB=true is simultaneously active for a separate key.
		t.Run("ConcurrentOverwritePreserved", func(t *testing.T) {
			b := newBackend(t)
			require.NoError(t, b.applySet([]byte("ow-00000001"), []byte("old-db-to-delete")))
			require.NoError(t, b.flush(ctx))

			entries := makeSortedEntries("ow", 60, 64)
			overwrittenKey := slices.Clone(entries[20].Key)
			overwrittenKey2 := slices.Clone(entries[45].Key)
			dbDeleteKey := []byte("ow-00000001")

			it := &hookEntryIterator{
				entries: entries,
				idx:     -1,
				onStep: func(step int) {
					if step == 30 {
						// Mid-build concurrent overwrites that must survive SST ingestion.
						require.NoError(t, b.applySet(overwrittenKey, []byte("newer-val-20")))
						require.NoError(t, b.applySet(overwrittenKey2, []byte("newer-val-45")))
					}
				},
			}

			st, err := b.ingest(ctx, it, IngestOptions{
				MaxSSTBytes: 2 << 10,
				PostBuildExcludeKeys: func() [][]byte {
					return [][]byte{overwrittenKey2, overwrittenKey, overwrittenKey}
				},
				PostBuildDeletes: func() [][]byte {
					return [][]byte{dbDeleteKey}
				},
				ApplyPostBuildDeletesToDB: true,
			})
			require.NoError(t, err)
			require.Equal(t, uint64(3), st.FilteredDeletes)
			require.Equal(t, uint64(len(entries)-3), st.KeyCount)
			require.Positive(t, st.MemtableFlushes)
			b.assertClean(t)

			// Both concurrently overwritten keys must retain their newer values.
			got20, ok20, err := b.get(overwrittenKey)
			require.NoError(t, err)
			require.True(t, ok20)
			require.Equal(t, []byte("newer-val-20"), got20)

			got45, ok45, err := b.get(overwrittenKey2)
			require.NoError(t, err)
			require.True(t, ok45)
			require.Equal(t, []byte("newer-val-45"), got45)

			// The PostBuildDeletes key must be deleted from DB (including older flushed version).
			_, ok1, err := b.get(dbDeleteKey)
			require.NoError(t, err)
			require.False(t, ok1)

			// Unmodified SST keys must be present.
			got10, ok10, err := b.get(entries[10].Key)
			require.NoError(t, err)
			require.True(t, ok10)
			require.Equal(t, entries[10].Value, got10)
		})

		// 2. P1 regression: concurrent Apply(DeleteRange(start, end)) during SST build
		// must never resurrect keys in [start, end) (including overlapping, adjacent,
		// empty, and unbounded upper ranges).
		t.Run("ConcurrentDeleteRangeZeroResurrection", func(t *testing.T) {
			b := newBackend(t)
			entries := makeSortedEntries("rg", 100, 64)
			// Pre-populate some keys in [10, 30) and [85, 100) so DeleteRange hits live data too.
			for _, i := range []int{10, 15, 29, 85, 99} {
				require.NoError(t, b.applySet(entries[i].Key, []byte("pre-existing")))
			}
			require.NoError(t, b.flush(ctx))

			range1Start := entries[10].Key // inclusive
			range1End := entries[30].Key   // exclusive
			range2Start := entries[25].Key // overlaps range1 -> coalesced to [10, 40)
			range2End := entries[40].Key
			range3Start := entries[85].Key // unbounded [85, nil)

			it := &hookEntryIterator{
				entries: entries,
				idx:     -1,
				onStep: func(step int) {
					if step == 50 {
						require.NoError(t, b.applyDeleteRange(range1Start, range1End))
						require.NoError(t, b.applyDeleteRange(range2Start, range2End))
						require.NoError(t, b.applyDeleteRange(range3Start, nil))
					}
				},
			}

			st, err := b.ingest(ctx, it, IngestOptions{
				MaxSSTBytes: 2 << 10,
				PostBuildExcludeRanges: func() []KeyRange {
					return []KeyRange{
						// Empty/inverted ranges must be ignored cleanly.
						{Start: entries[5].Key, End: entries[5].Key},
						{Start: entries[8].Key, End: entries[3].Key},
						// Unordered overlapping & unbounded ranges.
						{Start: range3Start, End: nil},
						{Start: range2Start, End: range2End},
						{Start: range1Start, End: range1End},
					}
				},
			})
			require.NoError(t, err)
			// Excluded: [10, 40) = 30 keys, [85, 100) = 15 keys -> 45 total.
			require.Equal(t, uint64(45), st.FilteredDeletes)
			require.Equal(t, uint64(55), st.KeyCount)
			b.assertClean(t)

			for i, e := range entries {
				got, ok, gerr := b.get(e.Key)
				require.NoError(t, gerr)
				inDeletedRange := (i >= 10 && i < 40) || i >= 85
				if inDeletedRange {
					require.False(t, ok, "key %d (%s) resurrected despite PostBuildExcludeRanges", i, e.Key)
				} else {
					require.True(t, ok, "live key %d (%s) unexpectedly missing", i, e.Key)
					require.Equal(t, e.Value, got)
				}
			}
		})

		// 3. P2-2 regression: ctx.Canceled right before ingest with ApplyPostBuildDeletesToDB=true
		// must leave DB state completely untouched (no partial deletes, no ingested keys, 0 leaked SSTs).
		t.Run("CanceledContextSideEffectFree", func(t *testing.T) {
			b := newBackend(t)
			keepKey := []byte("cn-00000001")
			require.NoError(t, b.applySet(keepKey, []byte("must-survive-cancel")))
			require.NoError(t, b.flush(ctx))

			cctx, cancel := context.WithCancel(ctx)
			entries := makeSortedEntries("cn", 30, 64)
			_, err := b.ingest(cctx, NewSliceEntryIterator(entries), IngestOptions{
				MaxSSTBytes: 2 << 10,
				PostBuildDeletes: func() [][]byte {
					cancel()
					return [][]byte{keepKey}
				},
				ApplyPostBuildDeletesToDB: true,
			})
			require.ErrorIs(t, err, context.Canceled)
			b.assertClean(t)

			// keepKey must not have been deleted.
			got, ok, gerr := b.get(keepKey)
			require.NoError(t, gerr)
			require.True(t, ok, "canceled IngestSortedSST must not apply DB deletes")
			require.Equal(t, []byte("must-survive-cancel"), got)

			// New SST keys must not have been ingested.
			_, okNew, gerr := b.get(entries[15].Key)
			require.NoError(t, gerr)
			require.False(t, okNew, "canceled IngestSortedSST must not ingest keys")
		})
	}

	t.Run("PebblePool", func(t *testing.T) {
		runCommon(t, makePebble)
	})

	t.Run("MemPool", func(t *testing.T) {
		runCommon(t, func(t *testing.T) parityBackend {
			b, _ := makeMem(t)
			return b
		})

		// P2-1 regression: MemPartitionHandle crash durability & MemtableFlushes parity
		// when ApplyPostBuildDeletesToDB=true removes an older flushed key.
		t.Run("CrashDurabilityWithApplyPostBuildDeletesToDB", func(t *testing.T) {
			ctx := context.Background()
			b, memDB := makeMem(t)
			delKey := []byte("md-00000000")
			require.NoError(t, b.applySet(delKey, []byte("flushed-old")))
			require.NoError(t, b.flush(ctx))

			entries := makeSortedEntries("md", 20, 64)
			st, err := b.ingest(ctx, NewSliceEntryIterator(entries), IngestOptions{
				PostBuildDeletes: func() [][]byte {
					return [][]byte{delKey}
				},
				ApplyPostBuildDeletesToDB: true,
			})
			require.NoError(t, err)
			require.Equal(t, uint64(1), st.FilteredDeletes)
			require.Equal(t, uint64(19), st.KeyCount)
			require.Equal(t, uint64(1), st.MemtableFlushes)

			// Crash MemDB immediately without calling Flush; both ingested keys and
			// applied DB delete must survive recovery.
			require.NoError(t, memDB.Crash())
			hAfter, err := memDB.OpenPartition(1, 88)
			require.NoError(t, err)
			defer func() { _ = hAfter.Close() }()

			_, okDel, err := hAfter.Get(delKey)
			require.NoError(t, err)
			require.False(t, okDel, "ApplyPostBuildDeletesToDB delete must survive MemDB.Crash")

			got5, ok5, err := hAfter.Get(entries[5].Key)
			require.NoError(t, err)
			require.True(t, ok5)
			require.Equal(t, entries[5].Value, got5)
		})
	})
}

type excludeParityPebble struct {
	fs  vfs.FS
	db  *DB
	h   *PartitionHandle
	seq uint64
}

func (b *excludeParityPebble) ingest(ctx context.Context, iter EntryIterator, opts IngestOptions) (IngestStats, error) {
	return b.h.IngestSortedSST(ctx, iter, opts)
}
func (b *excludeParityPebble) applySet(k, v []byte) error {
	b.seq++
	return b.h.Apply(func(w *PartitionWriter) error {
		return w.Set(k, v)
	}, PartitionMeta{AppliedPartitionSeq: b.seq, OwnershipEpoch: 1}, b.seq)
}
func (b *excludeParityPebble) applyDeleteRange(start, end []byte) error {
	b.seq++
	return b.h.Apply(func(w *PartitionWriter) error {
		return w.DeleteRange(start, end)
	}, PartitionMeta{AppliedPartitionSeq: b.seq, OwnershipEpoch: 1}, b.seq)
}
func (b *excludeParityPebble) get(k []byte) ([]byte, bool, error) { return b.h.Get(k) }
func (b *excludeParityPebble) flush(ctx context.Context) error    { return b.db.FlushContext(ctx) }
func (b *excludeParityPebble) assertClean(t *testing.T)           { assertNoLeakedTempSSTs(t, b.fs, b.db) }

type excludeParityMem struct {
	h   *MemPartitionHandle
	seq uint64
}

func (b *excludeParityMem) ingest(ctx context.Context, iter EntryIterator, opts IngestOptions) (IngestStats, error) {
	return b.h.IngestSortedSST(ctx, iter, opts)
}
func (b *excludeParityMem) applySet(k, v []byte) error {
	b.seq++
	return b.h.Apply(func(w *MemPartitionWriter) error {
		return w.Set(k, v)
	}, PartitionMeta{AppliedPartitionSeq: b.seq, OwnershipEpoch: 1}, b.seq)
}
func (b *excludeParityMem) applyDeleteRange(start, end []byte) error {
	b.seq++
	return b.h.Apply(func(w *MemPartitionWriter) error {
		return w.DeleteRange(start, end)
	}, PartitionMeta{AppliedPartitionSeq: b.seq, OwnershipEpoch: 1}, b.seq)
}
func (b *excludeParityMem) get(k []byte) ([]byte, bool, error) { return b.h.Get(k) }
func (b *excludeParityMem) flush(ctx context.Context) error    { return b.h.DB().FlushContext(ctx) }
func (b *excludeParityMem) assertClean(_ *testing.T)           {}
