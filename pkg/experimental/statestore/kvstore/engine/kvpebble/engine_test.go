package kvpebble

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewEngineIsEmpty(t *testing.T) {
	e := memEngine(t, Options{})
	require.Zero(t, e.AppliedLSN())

	k := mustKey(t, 1, kvstore.KindValue, "ns", "name")
	_, ok, err := e.GetMeta(k)
	require.NoError(t, err)
	require.False(t, ok)
	_, _, ok, err = e.Get(k)
	require.NoError(t, err)
	require.False(t, ok)

	next, err := e.ScanMeta(nil, 10, func(kvstore.Key, kvstore.Meta) bool {
		t.Fatal("a new engine has no meta records")
		return false
	})
	require.NoError(t, err)
	require.Nil(t, next)

	lsn, err := e.Flush()
	require.NoError(t, err)
	require.Zero(t, lsn)
}

func TestApplyPutSetMetaDelete(t *testing.T) {
	e := memEngine(t, Options{})
	k := mustKey(t, 1, kvstore.KindList, "ns", "name")
	other := mustKey(t, 1, kvstore.KindValue, "ns", "name")

	meta := kvstore.Meta{
		Version:     7,
		ExpiresAtMS: 1234,
		ValueLen:    5,
		Count:       2,
		Bytes:       5,
		LastSeq:     9,
	}
	require.NoError(t, e.Apply([]kvengine.Mutation{
		{
			Op:    kvengine.OpPut,
			Key:   k,
			Meta:  meta,
			Value: []byte("hello"),
		},
	}, 10))
	require.EqualValues(t, 10, e.AppliedLSN())

	got, ok, err := e.GetMeta(k)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, meta, got)

	got, v, ok, err := e.Get(k)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, meta, got)
	require.Equal(t, []byte("hello"), v.Bytes)
	v.Release()

	// the same tenant, namespace and name with the other kind is another key.
	_, ok, err = e.GetMeta(other)
	require.NoError(t, err)
	require.False(t, ok)

	// OpSetMeta changes the meta record and keeps the value.
	meta.ExpiresAtMS = 99999
	require.NoError(t, e.Apply([]kvengine.Mutation{
		{
			Op:   kvengine.OpSetMeta,
			Key:  k,
			Meta: meta,
		},
	}, 11))
	got, v, ok, err = e.Get(k)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, meta, got)
	require.Equal(t, []byte("hello"), v.Bytes)
	v.Release()

	// OpDelete removes both records.
	require.NoError(t, e.Apply([]kvengine.Mutation{
		{
			Op:  kvengine.OpDelete,
			Key: k,
		},
	}, 12))
	require.EqualValues(t, 12, e.AppliedLSN())
	_, ok, err = e.GetMeta(k)
	require.NoError(t, err)
	require.False(t, ok)
	_, _, ok, err = e.Get(k)
	require.NoError(t, err)
	require.False(t, ok)
	for _, suffix := range []byte{suffixMeta, suffixValue} {
		_, _, err := e.db.Get(physKey(k, suffix))
		require.ErrorIs(t, err, pebble.ErrNotFound)
	}

	// a delete of a missing key is not an error.
	require.NoError(t, e.Apply([]kvengine.Mutation{
		{
			Op:  kvengine.OpDelete,
			Key: other,
		},
	}, 13))
}

func TestApplyEmptyValueAndEmptyBatch(t *testing.T) {
	e := memEngine(t, Options{})
	k := mustKey(t, 1, kvstore.KindValue, "ns", "empty")
	require.NoError(t, e.Apply([]kvengine.Mutation{put(k, 1, nil)}, 1))
	m, v, ok, err := e.Get(k)
	require.NoError(t, err)
	require.True(t, ok)
	require.EqualValues(t, 1, m.Version)
	require.Empty(t, v.Bytes)
	v.Release()

	// an Apply with no mutations still moves the applied LSN.
	require.NoError(t, e.Apply(nil, 2))
	require.EqualValues(t, 2, e.AppliedLSN())
	lsn, err := e.Flush()
	require.NoError(t, err)
	require.EqualValues(t, 2, lsn)
}

func TestApplyOrderInOneBatch(t *testing.T) {
	e := memEngine(t, Options{})
	a := mustKey(t, 1, kvstore.KindValue, "ns", "a")
	b := mustKey(t, 1, kvstore.KindValue, "ns", "b")
	require.NoError(t, e.Apply([]kvengine.Mutation{
		put(a, 1, []byte("first")),
		put(a, 2, []byte("second")),
		put(b, 1, []byte("gone")),
		{
			Op:  kvengine.OpDelete,
			Key: b,
		},
	}, 1))

	m, v, ok, err := e.Get(a)
	require.NoError(t, err)
	require.True(t, ok)
	require.EqualValues(t, 2, m.Version)
	require.Equal(t, []byte("second"), v.Bytes)
	v.Release()
	_, ok, err = e.GetMeta(b)
	require.NoError(t, err)
	require.False(t, ok)
}

func TestFailedApplyChangesNothing(t *testing.T) {
	e := memEngine(t, Options{})
	a := mustKey(t, 1, kvstore.KindValue, "ns", "a")
	b := mustKey(t, 1, kvstore.KindValue, "ns", "b")
	require.NoError(t, e.Apply([]kvengine.Mutation{put(a, 1, []byte("one"))}, 5))

	// the batch has a good mutation before the bad one.  neither is written.
	err := e.Apply([]kvengine.Mutation{
		put(b, 1, []byte("never")),
		{
			Op:  kvengine.Op(99),
			Key: a,
		},
	}, 6)
	require.Error(t, err)
	require.EqualValues(t, 5, e.AppliedLSN())
	_, ok, err := e.GetMeta(b)
	require.NoError(t, err)
	require.False(t, ok)

	// an LSN that does not go up is refused.
	for _, lsn := range []uint64{0, 4, 5} {
		require.Error(t, e.Apply([]kvengine.Mutation{put(b, 1, []byte("never"))}, lsn))
		require.EqualValues(t, 5, e.AppliedLSN())
	}
	_, ok, err = e.GetMeta(b)
	require.NoError(t, err)
	require.False(t, ok)

	// the next good Apply does not contain a part of a failed one.
	require.NoError(t, e.Apply([]kvengine.Mutation{put(a, 2, []byte("two"))}, 6))
	require.EqualValues(t, 6, e.AppliedLSN())
	_, ok, err = e.GetMeta(b)
	require.NoError(t, err)
	require.False(t, ok)
	lsn, err := e.Flush()
	require.NoError(t, err)
	require.EqualValues(t, 6, lsn)
	marker, err := readMarker(e.db)
	require.NoError(t, err)
	require.EqualValues(t, 6, marker)
}

func TestAppliedLSNAcrossReopen(t *testing.T) {
	fs := vfs.NewMem()
	opts := Options{
		Dir:   "shard",
		FS:    fs,
		Cache: testCache(t),
	}
	k := mustKey(t, 1, kvstore.KindValue, "ns", "name")

	e := mustOpen(t, opts)
	require.NoError(t, e.Apply([]kvengine.Mutation{put(k, 1, []byte("flushed"))}, 3))
	lsn, err := e.Flush()
	require.NoError(t, err)
	require.EqualValues(t, 3, lsn)
	// Close does not flush, so this Apply is lost with its marker.
	require.NoError(t, e.Apply([]kvengine.Mutation{put(k, 2, []byte("lost"))}, 4))
	require.EqualValues(t, 4, e.AppliedLSN())
	require.NoError(t, e.Close())

	e = mustOpen(t, opts)
	require.EqualValues(t, 3, e.AppliedLSN())
	m, v, ok, err := e.Get(k)
	require.NoError(t, err)
	require.True(t, ok)
	require.EqualValues(t, 1, m.Version)
	require.Equal(t, []byte("flushed"), v.Bytes)
	v.Release()

	// the caller replays from the applied LSN.
	require.NoError(t, e.Apply([]kvengine.Mutation{put(k, 2, []byte("again"))}, 4))
	lsn, err = e.Flush()
	require.NoError(t, err)
	require.EqualValues(t, 4, lsn)
	require.NoError(t, e.Close())

	e = mustOpen(t, opts)
	require.EqualValues(t, 4, e.AppliedLSN())
	require.NoError(t, e.Close())
}

func TestPebbleWALIsOff(t *testing.T) {
	fs := vfs.NewMem()
	e := memEngine(t, Options{
		FS: fs,
	})
	k := mustKey(t, 1, kvstore.KindValue, "ns", "name")
	require.NoError(t, e.Apply([]kvengine.Mutation{put(k, 1, []byte("v"))}, 1))
	_, err := e.Flush()
	require.NoError(t, err)
	require.NoError(t, e.Apply([]kvengine.Mutation{put(k, 2, []byte("w"))}, 2))

	// Pebble makes one WAL file at every open and never writes to it.
	names, err := fs.List("shard")
	require.NoError(t, err)
	for _, name := range names {
		if !strings.HasSuffix(name, ".log") {
			continue
		}
		info, err := fs.Stat(fs.PathJoin("shard", name))
		require.NoError(t, err)
		require.Zero(t, info.Size(), "Pebble wrote to its WAL file %s", name)
	}
	require.Zero(t, e.db.Metrics().WAL.BytesIn)
}

// TestFlushWithNothingNew checks that a Flush with no Apply after the last
// one does not start a Pebble flush.
func TestFlushWithNothingNew(t *testing.T) {
	e := memEngine(t, Options{})
	k := mustKey(t, 1, kvstore.KindValue, "ns", "name")

	lsn, err := e.Flush()
	require.NoError(t, err)
	require.Zero(t, lsn)
	require.Zero(t, e.db.Metrics().Flush.Count)

	require.NoError(t, e.Apply([]kvengine.Mutation{put(k, 1, []byte("v"))}, 8))
	lsn, err = e.Flush()
	require.NoError(t, err)
	require.EqualValues(t, 8, lsn)
	require.EqualValues(t, 1, e.db.Metrics().Flush.Count)

	for i := 0; i < 3; i++ {
		lsn, err = e.Flush()
		require.NoError(t, err)
		require.EqualValues(t, 8, lsn)
	}
	require.EqualValues(t, 1, e.db.Metrics().Flush.Count)
}

// TestFlushAfterBackgroundFlush checks Flush when Pebble already flushed the
// memtable on its own and the memtable is empty.
func TestFlushAfterBackgroundFlush(t *testing.T) {
	e := memEngine(t, Options{})
	k := mustKey(t, 1, kvstore.KindValue, "ns", "name")
	require.NoError(t, e.Apply([]kvengine.Mutation{put(k, 1, []byte("v"))}, 1))
	require.NoError(t, e.db.Flush())

	lsn, err := e.Flush()
	require.NoError(t, err)
	require.EqualValues(t, 1, lsn)
	marker, err := readMarker(e.db)
	require.NoError(t, err)
	require.EqualValues(t, 1, marker)
}

// faultFS fails the creation of sstables while fail is set.
type faultFS struct {
	vfs.FS
	fail atomic.Bool
}

var errInjected = errors.New("injected disk error")

func (f *faultFS) Create(name string, category vfs.DiskWriteCategory) (vfs.File, error) {
	if f.fail.Load() && strings.HasSuffix(name, ".sst") {
		return nil, errInjected
	}
	return f.FS.Create(name, category)
}

func TestFlushReturnsDiskError(t *testing.T) {
	fs := &faultFS{
		FS: vfs.NewMem(),
	}
	e := memEngine(t, Options{
		FS: fs,
	})
	k := mustKey(t, 1, kvstore.KindValue, "ns", "name")
	require.NoError(t, e.Apply([]kvengine.Mutation{put(k, 1, []byte("one"))}, 1))
	lsn, err := e.Flush()
	require.NoError(t, err)
	require.EqualValues(t, 1, lsn)

	fs.fail.Store(true)
	require.NoError(t, e.Apply([]kvengine.Mutation{put(k, 2, []byte("two"))}, 2))
	lsn, err = e.Flush()
	require.ErrorIs(t, err, errInjected)
	require.EqualValues(t, 1, lsn, "a failed Flush must return the LSN that is on disk")
	require.EqualValues(t, 2, e.AppliedLSN())

	// a checkpoint needs the flush, so it fails too and writes nothing.
	_, err = e.Checkpoint("checkpoint")
	require.ErrorIs(t, err, errInjected)
	_, err = fs.Stat("checkpoint")
	require.Error(t, err)

	// reads still see the Apply that is not on disk.
	m, ok, err := e.GetMeta(k)
	require.NoError(t, err)
	require.True(t, ok)
	require.EqualValues(t, 2, m.Version)

	// Pebble tries the flush again on its own.  a Flush can still return the
	// error of a try that started before the disk worked again.
	fs.fail.Store(false)
	require.Eventually(t, func() bool {
		lsn, err = e.Flush()
		return err == nil
	}, 10*time.Second, time.Millisecond)
	require.EqualValues(t, 2, lsn)
	marker, err := readMarker(e.db)
	require.NoError(t, err)
	require.EqualValues(t, 2, marker)
}

func TestGetPinsBytesUntilRelease(t *testing.T) {
	e := memEngine(t, Options{
		MemTableBytes: 256 << 10,
	})
	k := mustKey(t, 1, kvstore.KindValue, "ns", "pinned")
	want := bytes.Repeat([]byte("pinned-value-"), 1000)
	require.NoError(t, e.Apply([]kvengine.Mutation{put(k, 1, want)}, 1))

	_, v, ok, err := e.Get(k)
	require.NoError(t, err)
	require.True(t, ok)

	// overwrite the key, flush and compact while the value is pinned.
	lsn := uint64(1)
	for i := 0; i < 50; i++ {
		lsn++
		require.NoError(t, e.Apply([]kvengine.Mutation{
			put(k, lsn, bytes.Repeat([]byte{byte(i)}, 20<<10)),
		}, lsn))
		if i%10 == 0 {
			_, err := e.Flush()
			require.NoError(t, err)
		}
	}
	require.NoError(t, e.db.Compact(context.Background(), []byte{0}, []byte{0xff, 0xff}, false))
	require.Equal(t, want, v.Bytes)
	v.Release()

	m, v, ok, err := e.Get(k)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, lsn, m.Version)
	require.Len(t, v.Bytes, 20<<10)
	v.Release()
}

func TestGetMetaWithoutValueRecord(t *testing.T) {
	e := memEngine(t, Options{})
	k := mustKey(t, 1, kvstore.KindValue, "ns", "name")
	// the Table never writes a meta record for a key with no value record.
	require.NoError(t, e.Apply([]kvengine.Mutation{
		{
			Op:  kvengine.OpSetMeta,
			Key: k,
			Meta: kvstore.Meta{
				Version: 1,
			},
		},
	}, 1))
	_, ok, err := e.GetMeta(k)
	require.NoError(t, err)
	require.True(t, ok)
	_, _, ok, err = e.Get(k)
	require.ErrorIs(t, err, errNoValue)
	require.False(t, ok)
}

func TestScanMeta(t *testing.T) {
	e := memEngine(t, Options{
		MemTableBytes: 256 << 10,
	})
	keys := testKeys()
	want := make(map[kvstore.Key]kvstore.Meta)
	lsn := uint64(0)
	for i, k := range keys {
		lsn++
		mut := put(k, uint64(i+1), bytes.Repeat([]byte{byte(i)}, 1+i*37))
		mut.Meta.ExpiresAtMS = int64(i) * 1000
		want[k] = mut.Meta
		require.NoError(t, e.Apply([]kvengine.Mutation{mut}, lsn))
		// leave records in sstables and in the memtable.
		if i == len(keys)/2 {
			_, err := e.Flush()
			require.NoError(t, err)
		}
	}
	// a deleted key is not in the scan.
	lsn++
	require.NoError(t, e.Apply([]kvengine.Mutation{
		{
			Op:  kvengine.OpDelete,
			Key: keys[3],
		},
	}, lsn))
	delete(want, keys[3])

	t.Run("all in physical key order", func(t *testing.T) {
		var got []kvstore.Key
		next, err := e.ScanMeta(nil, len(keys)+1, func(k kvstore.Key, m kvstore.Meta) bool {
			require.Equal(t, want[k], m)
			got = append(got, k)
			return true
		})
		require.NoError(t, err)
		require.Nil(t, next)
		require.Len(t, got, len(want))
		require.True(t, sort.SliceIsSorted(got, func(i, j int) bool {
			return bytes.Compare(physKey(got[i], suffixMeta), physKey(got[j], suffixMeta)) < 0
		}))
	})

	t.Run("pages", func(t *testing.T) {
		for _, limit := range []int{1, 2, 7, len(want) - 1, len(want), len(want) + 1} {
			require.Equal(t, want, scanAll(t, e, limit), "limit %d", limit)
		}
	})

	t.Run("cursor is the last key read", func(t *testing.T) {
		var last kvstore.Key
		next, err := e.ScanMeta(nil, 3, func(k kvstore.Key, _ kvstore.Meta) bool {
			last = k
			return true
		})
		require.NoError(t, err)
		require.Equal(t, physKey(last, suffixMeta), next)
	})

	t.Run("fn stops the scan", func(t *testing.T) {
		var first []kvstore.Key
		next, err := e.ScanMeta(nil, 100, func(k kvstore.Key, _ kvstore.Meta) bool {
			first = append(first, k)
			return len(first) < 4
		})
		require.NoError(t, err)
		require.Len(t, first, 4)
		require.NotNil(t, next)

		// the next call starts after the record on which fn stopped.
		got := make(map[kvstore.Key]bool)
		for _, k := range first {
			got[k] = true
		}
		for next != nil {
			next, err = e.ScanMeta(next, 5, func(k kvstore.Key, _ kvstore.Meta) bool {
				require.False(t, got[k])
				got[k] = true
				return true
			})
			require.NoError(t, err)
		}
		require.Len(t, got, len(want))
	})

	t.Run("a cursor of a deleted key", func(t *testing.T) {
		cursor := physKey(keys[3], suffixMeta)
		n := 0
		_, err := e.ScanMeta(cursor, 1000, func(k kvstore.Key, _ kvstore.Meta) bool {
			require.Positive(t, bytes.Compare(physKey(k, suffixMeta), cursor))
			n++
			return true
		})
		require.NoError(t, err)
		require.Positive(t, n)
	})

	t.Run("bad arguments", func(t *testing.T) {
		fn := func(kvstore.Key, kvstore.Meta) bool { return true }
		_, err := e.ScanMeta(nil, 0, fn)
		require.Error(t, err)
		_, err = e.ScanMeta([]byte("not a key"), 1, fn)
		require.ErrorIs(t, err, errBadKey)
		_, err = e.ScanMeta(physKey(keys[0], suffixValue), 1, fn)
		require.ErrorIs(t, err, errBadKey)
		_, err = e.ScanMeta(markerKey, 1, fn)
		require.ErrorIs(t, err, errBadKey)
	})
}

// TestMaxValueStaysInMemtable checks that with the default memtable size one
// value of kvstore.MaxValueBytes is copied into the memtable.  Pebble gives a
// larger batch its own place in the flush queue and starts a flush at once.
func TestMaxValueStaysInMemtable(t *testing.T) {
	k := mustKey(t, 1, kvstore.KindValue, "ns", "big")
	small := mustKey(t, 1, kvstore.KindValue, "ns", "small")
	value := bytes.Repeat([]byte("0123456789abcdef"), kvstore.MaxValueBytes/16)
	require.Len(t, value, kvstore.MaxValueBytes)

	t.Run("default memtable", func(t *testing.T) {
		e := memEngine(t, Options{})
		require.NoError(t, e.Apply([]kvengine.Mutation{
			put(small, 1, []byte("s")),
			put(k, 1, value),
		}, 1))
		// Pebble takes the buffer of a batch that it does not copy into the
		// memtable, and the batch is then empty.
		require.Greater(t, e.batch.Len(), kvstore.MaxValueBytes, "the batch was not copied into the memtable")
		m := e.db.Metrics()
		require.Zero(t, m.Flush.Count)
		require.Zero(t, m.Flush.NumInProgress)

		checkBig := func(e *Engine) {
			meta, ok, err := e.GetMeta(k)
			require.NoError(t, err)
			require.True(t, ok)
			require.EqualValues(t, kvstore.MaxValueBytes, meta.ValueLen)
			_, v, ok, err := e.Get(k)
			require.NoError(t, err)
			require.True(t, ok)
			require.True(t, bytes.Equal(value, v.Bytes))
			v.Release()
		}
		checkBig(e)
		lsn, err := e.Flush()
		require.NoError(t, err)
		require.EqualValues(t, 1, lsn)
		checkBig(e)
	})

	t.Run("memtable of 16 MiB", func(t *testing.T) {
		// this shows what the check above detects.  the same Apply with a
		// memtable that is too small is not copied into the memtable.
		e := memEngine(t, Options{
			MemTableBytes: 16 << 20,
		})
		require.NoError(t, e.Apply([]kvengine.Mutation{put(k, 1, value)}, 1))
		require.Less(t, e.batch.Len(), 1<<10)
		_, v, ok, err := e.Get(k)
		require.NoError(t, err)
		require.True(t, ok)
		require.True(t, bytes.Equal(value, v.Bytes))
		v.Release()
	})
}

// TestValueSeparation checks which values go to blob files.
func TestValueSeparation(t *testing.T) {
	blobFiles := func(t *testing.T, disable bool, size int) int {
		fs := vfs.NewMem()
		e := memEngine(t, Options{
			FS:                     fs,
			DisableValueSeparation: disable,
		})
		k := mustKey(t, 1, kvstore.KindValue, "ns", "name")
		tiny := mustKey(t, 1, kvstore.KindValue, "ns", "tiny")
		value := bytes.Repeat([]byte("v"), size)
		require.NoError(t, e.Apply([]kvengine.Mutation{
			put(k, 1, value),
			put(tiny, 1, []byte("t")),
		}, 1))
		_, err := e.Flush()
		require.NoError(t, err)

		_, v, ok, err := e.Get(k)
		require.NoError(t, err)
		require.True(t, ok)
		require.True(t, bytes.Equal(value, v.Bytes))
		v.Release()
		require.Len(t, scanAll(t, e, 1), 2)

		names, err := fs.List("shard")
		require.NoError(t, err)
		blobs := 0
		for _, name := range names {
			if strings.HasSuffix(name, ".blob") {
				blobs++
			}
		}
		return blobs
	}

	require.Equal(t, 1, blobFiles(t, false, valueSeparationMinBytes),
		"a value of the minimum size must go to a blob file")
	require.Zero(t, blobFiles(t, false, valueSeparationMinBytes-1),
		"a value under the minimum size must stay in the sstable")
	require.Zero(t, blobFiles(t, true, 4*valueSeparationMinBytes),
		"value separation is disabled and a blob file was written")
}

// TestReadsDuringApply runs Get, GetMeta, ScanMeta and Flush while Apply
// overwrites the same keys.  each value is made from the version in its meta
// record, so a Get that returns the meta of one Apply with the value of
// another one fails.
func TestReadsDuringApply(t *testing.T) {
	e := memEngine(t, Options{
		MemTableBytes: 256 << 10,
	})
	keys := testKeys()[:16]
	const rounds = 1500

	valueFor := func(version uint64) []byte {
		return bytes.Repeat([]byte{byte(version)}, 1+int(version%700))
	}
	require.NoError(t, e.Apply([]kvengine.Mutation{}, 1))

	var applied atomic.Uint64
	var stop atomic.Bool
	var wg sync.WaitGroup
	fail := make(chan string, 64)
	report := func(msg string) {
		select {
		case fail <- msg:
		default:
		}
	}

	for r := 0; r < 6; r++ {
		wg.Add(1)
		go func(r int) {
			defer wg.Done()
			for i := 0; !stop.Load(); i++ {
				k := keys[(i+r)%len(keys)]
				before := applied.Load()
				m, v, ok, err := e.Get(k)
				if err != nil {
					report("Get: " + err.Error())
					return
				}
				if ok {
					if !bytes.Equal(v.Bytes, valueFor(m.Version)) || int(m.ValueLen) != len(v.Bytes) {
						report("Get returned the meta of one Apply and the value of another")
					}
					if m.Version < before/uint64(len(keys)) {
						report("Get returned a version older than a completed Apply")
					}
					v.Release()
				}
				if _, _, err := e.GetMeta(k); err != nil {
					report("GetMeta: " + err.Error())
					return
				}
				if i%50 == 0 {
					_, err := e.ScanMeta(nil, 8, func(kvstore.Key, kvstore.Meta) bool { return true })
					if err != nil {
						report("ScanMeta: " + err.Error())
						return
					}
				}
			}
		}(r)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		last := uint64(0)
		for !stop.Load() {
			lsn, err := e.Flush()
			if err != nil {
				report("Flush: " + err.Error())
				return
			}
			if lsn < last || lsn > e.AppliedLSN() {
				report("Flush returned an LSN out of range")
			}
			last = lsn
		}
	}()

	// each round writes every key with the round number as its version.
	lsn := uint64(1)
	for round := uint64(1); round <= rounds; round++ {
		muts := make([]kvengine.Mutation, 0, len(keys))
		for _, k := range keys {
			muts = append(muts, put(k, round, valueFor(round)))
		}
		lsn++
		require.NoError(t, e.Apply(muts, lsn))
		applied.Store(round * uint64(len(keys)))
	}
	stop.Store(true)
	wg.Wait()
	close(fail)
	for msg := range fail {
		t.Error(msg)
	}

	for _, k := range keys {
		m, ok, err := e.GetMeta(k)
		require.NoError(t, err)
		require.True(t, ok)
		require.EqualValues(t, rounds, m.Version)
	}
}

// readCountFS counts the bytes that Pebble reads from files.
type readCountFS struct {
	vfs.FS
	bytes atomic.Int64
}

func (f *readCountFS) Open(name string, opts ...vfs.OpenOption) (vfs.File, error) {
	file, err := f.FS.Open(name, opts...)
	if err != nil {
		return nil, err
	}
	return &readCountFile{
		File: file,
		fs:   f,
	}, nil
}

type readCountFile struct {
	vfs.File
	fs *readCountFS
}

func (f *readCountFile) Read(p []byte) (int, error) {
	n, err := f.File.Read(p)
	f.fs.bytes.Add(int64(n))
	return n, err
}

func (f *readCountFile) ReadAt(p []byte, off int64) (int, error) {
	n, err := f.File.ReadAt(p, off)
	f.fs.bytes.Add(int64(n))
	return n, err
}

// TestScanMetaReadsNoBlobValues checks that a scan with an empty block cache
// does not read the values that are in blob files.  with value separation
// disabled the values are in the same sstable blocks as the meta records,
// and the scan reads them from the file.
func TestScanMetaReadsNoBlobValues(t *testing.T) {
	const keys, size = 32, 1 << 20
	scanBytes := func(t *testing.T, disable bool) int64 {
		fs := &readCountFS{
			FS: vfs.NewMem(),
		}
		opts := Options{
			Dir:                    "shard",
			FS:                     fs,
			Cache:                  testCache(t),
			DisableValueSeparation: disable,
		}
		e := mustOpen(t, opts)
		for i := 0; i < keys; i++ {
			k := mustKey(t, 1, kvstore.KindValue, "ns", fmt.Sprintf("key-%d", i))
			value := fillBytes(rand.New(rand.NewPCG(uint64(i), 1)), size)
			require.NoError(t, e.Apply([]kvengine.Mutation{put(k, 1, value)}, uint64(i+1)))
		}
		_, err := e.Flush()
		require.NoError(t, err)
		require.NoError(t, e.Close())

		// a new cache, so every block the scan needs comes from a file.
		opts.Cache = testCache(t)
		e = mustOpen(t, opts)
		defer func() {
			require.NoError(t, e.Close())
		}()
		before := fs.bytes.Load()
		require.Len(t, scanAll(t, e, 7), keys)
		return fs.bytes.Load() - before
	}

	on := scanBytes(t, false)
	off := scanBytes(t, true)
	t.Logf("a scan of %d keys with %d MiB of values read %d bytes with blob files and %d bytes without",
		keys, keys*size>>20, on, off)
	require.Less(t, on, int64(256<<10))
	require.Greater(t, off, int64(keys*size))
}

type pebbleTestLog struct {
	mu   sync.Mutex
	next uint64
}

func (l *pebbleTestLog) Stage([]byte) (kvengine.Staged, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.next++
	return kvengine.Staged{LSN: l.next}, nil
}

func (l *pebbleTestLog) Finish(context.Context, kvengine.Staged) error { return nil }

func (l *pebbleTestLog) WaitCommitted(context.Context, uint64) error { return nil }

func TestExtendPreservesValueLenAndEmptySuffixApplyAcrossRestart(t *testing.T) {
	fs := vfs.NewMem()
	opts := Options{
		Dir:   "shard",
		FS:    fs,
		Cache: testCache(t),
	}
	e := mustOpen(t, opts)
	log := &pebbleTestLog{}
	clk := sys.NewRealClock()
	tbl, err := kvengine.NewTable(kvengine.TableOptions{
		Engine: e,
		Log:    log,
		Clock:  clk,
	})
	require.NoError(t, err)

	ctx := context.Background()
	k := mustKey(t, 1, kvstore.KindValue, "ns", "ext")
	val := bytes.Repeat([]byte("pebble-val-"), 50)
	m1, err := tbl.Set(ctx, kvstore.SetReq{Key: k, Value: val, TTL: time.Minute})
	require.NoError(t, err)
	require.Equal(t, uint32(len(val)), m1.ValueLen)

	require.NoError(t, tbl.Extend(ctx, k, clk.NowMS()+(2*time.Hour).Milliseconds()))
	require.NoError(t, tbl.Commit(2))

	gotMeta, ok, err := e.GetMeta(k)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, uint32(len(val)), gotMeta.ValueLen)
	require.Greater(t, gotMeta.ExpiresAtMS, m1.ExpiresAtMS)

	// Advance commit past LSN 2 with no KV overlay records (trailing non-KV records).
	tbl.AdvanceCommit(6)
	require.NoError(t, tbl.Apply(6))
	require.EqualValues(t, 6, e.AppliedLSN())

	flushed, err := e.Flush()
	require.NoError(t, err)
	require.EqualValues(t, 6, flushed)
	require.NoError(t, e.Close())

	// Reopen and verify both ValueLen after OpSetMeta and marker after empty-suffix Apply survived.
	e2 := mustOpen(t, opts)
	defer func() { require.NoError(t, e2.Close()) }()
	require.EqualValues(t, 6, e2.AppliedLSN())

	reMeta, ok, err := e2.GetMeta(k)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, gotMeta, reMeta)

	reGetMeta, pin, ok, err := e2.Get(k)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, gotMeta, reGetMeta)
	require.Equal(t, val, pin.Bytes)
	pin.Release()
}

func TestListItemsDeleteRangeAndScanMetaSkip(t *testing.T) {
	e := memEngine(t, Options{})
	foo := mustKey(t, 1, kvstore.KindList, "ns", "foo")
	fooBar := mustKey(t, 1, kvstore.KindList, "ns", "foo_bar")
	vk := mustKey(t, 1, kvstore.KindValue, "ns", "foo")

	bigVal := bytes.Repeat([]byte("LARGE-LIST-ITEM-"), 2048) // 32 KiB -> blob separated
	putItem := func(k kvstore.Key, seq uint64, id string, val []byte) kvengine.Mutation {
		m := kvengine.Mutation{Op: kvengine.OpPutListItem, Key: k, ItemSeq: seq, Value: val}
		m.SetItemID(id)
		return m
	}

	require.NoError(t, e.Apply([]kvengine.Mutation{
		put(vk, 1, []byte("val")),
		putItem(foo, 10, "a", []byte("alpha")),
		putItem(foo, 20, "b", bigVal),
		putItem(foo, 30, "", []byte("trace")),
		{Op: kvengine.OpSetMeta, Key: foo, Meta: kvstore.Meta{Version: 1, Count: 3, Bytes: uint64(10 + len(bigVal)), LastSeq: 30}},
		putItem(fooBar, 1, "x", []byte("keep-me")),
		{Op: kvengine.OpSetMeta, Key: fooBar, Meta: kvstore.Meta{Version: 1, Count: 1, Bytes: 7, LastSeq: 1}},
	}, 1))
	_, err := e.Flush()
	require.NoError(t, err)

	// ScanMeta with small page size returns all 3 meta keys without visiting items.
	scanned := scanAll(t, e, 1)
	require.Len(t, scanned, 3)
	require.Contains(t, scanned, vk)
	require.Contains(t, scanned, foo)
	require.Contains(t, scanned, fooBar)

	// ScanListItems respects minSeq, maxSeq, and ascending order.
	var gotSeqs []uint64
	require.NoError(t, e.ScanListItems(foo, 0, 20, func(seq uint64, id string, val []byte) bool {
		gotSeqs = append(gotSeqs, seq)
		if seq == 20 {
			require.Equal(t, "b", id)
			require.Equal(t, bigVal, val)
		}
		return true
	}))
	require.Equal(t, []uint64{10, 20}, gotSeqs)

	gotSeqs = gotSeqs[:0]
	require.NoError(t, e.ScanListItems(foo, 15, kvstore.NoMaxSeq, func(seq uint64, id string, val []byte) bool {
		gotSeqs = append(gotSeqs, seq)
		if seq == 30 {
			require.Equal(t, "", id)
			require.Equal(t, []byte("trace"), val)
		}
		return true
	}))
	require.Equal(t, []uint64{20, 30}, gotSeqs)

	// maxSeq == 0 or minSeq > maxSeq returns nothing.
	for _, bounds := range [][2]uint64{{0, 0}, {21, 20}} {
		called := false
		require.NoError(t, e.ScanListItems(foo, bounds[0], bounds[1], func(uint64, string, []byte) bool {
			called = true
			return true
		}))
		require.False(t, called)
	}

	// GetListItemSeq returns both seq and value byte length.
	seqB, lenB, ok, err := e.GetListItemSeq(foo, "b")
	require.NoError(t, err)
	require.True(t, ok)
	require.EqualValues(t, 20, seqB)
	require.EqualValues(t, len(bigVal), lenB)

	// OpDeleteListItems on foo deletes foo's items & IDs without touching
	// foo's meta (until OpDelete) or fooBar's items.
	require.NoError(t, e.Apply([]kvengine.Mutation{
		{Op: kvengine.OpDeleteListItems, Key: foo},
	}, 2))
	_, ok, err = e.GetMeta(foo)
	require.NoError(t, err)
	require.True(t, ok, "OpDeleteListItems must not delete list header meta")
	_, _, ok, err = e.GetListItemSeq(foo, "a")
	require.NoError(t, err)
	require.False(t, ok)
	var remaining []uint64
	require.NoError(t, e.ScanListItems(foo, 0, kvstore.NoMaxSeq, func(seq uint64, _ string, _ []byte) bool {
		remaining = append(remaining, seq)
		return true
	}))
	require.Empty(t, remaining)

	// Adjacent list foo_bar is completely intact.
	seq, valLen, ok, err := e.GetListItemSeq(fooBar, "x")
	require.NoError(t, err)
	require.True(t, ok)
	require.EqualValues(t, 1, seq)
	require.EqualValues(t, len("keep-me"), valLen)
	var fooBarItems []kvstore.Item
	require.NoError(t, e.ScanListItems(fooBar, 0, kvstore.NoMaxSeq, func(seq uint64, id string, val []byte) bool {
		fooBarItems = append(fooBarItems, kvstore.Item{ID: id, Seq: seq, Value: bytes.Clone(val)})
		return true
	}))
	require.Equal(t, []kvstore.Item{{ID: "x", Seq: 1, Value: []byte("keep-me")}}, fooBarItems)
}

// stallFS stalls creation of sstables until unblock is closed while stall is set.
type stallFS struct {
	vfs.FS
	stall    atomic.Bool
	entered  chan struct{}
	unblock  chan struct{}
	signaled sync.Once
}

func (f *stallFS) Create(name string, category vfs.DiskWriteCategory) (vfs.File, error) {
	if f.stall.Load() && strings.HasSuffix(name, ".sst") {
		f.signaled.Do(func() { close(f.entered) })
		<-f.unblock
	}
	return f.FS.Create(name, category)
}

func TestFlushContextTimeoutAndRecovery(t *testing.T) {
	fs := &stallFS{
		FS:      vfs.NewMem(),
		entered: make(chan struct{}),
		unblock: make(chan struct{}),
	}
	var unblockOnce sync.Once
	releaseStall := func() {
		unblockOnce.Do(func() {
			fs.stall.Store(false)
			close(fs.unblock)
		})
	}
	defer releaseStall()

	e := memEngine(t, Options{
		FS: fs,
	})
	k := mustKey(t, 1, kvstore.KindValue, "ns", "name")
	require.NoError(t, e.Apply([]kvengine.Mutation{put(k, 1, []byte("one"))}, 1))
	lsn, err := e.FlushContext(context.Background())
	require.NoError(t, err)
	require.EqualValues(t, 1, lsn)

	// Stall SST creation so Pebble's background flush blocks.
	fs.stall.Store(true)
	require.NoError(t, e.Apply([]kvengine.Mutation{put(k, 2, []byte("two"))}, 2))

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	lsn, err = e.FlushContext(ctx)
	elapsed := time.Since(start)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.EqualValues(t, 1, lsn, "timed-out FlushContext must return last durable LSN")
	require.Less(t, elapsed, time.Second, "FlushContext must return promptly on deadline")

	// Wait until Pebble actually reached the stalled Create call, then verify a
	// second FlushContext respects ctx.Done() even if another Flush is blocked
	// serializing flushes.
	select {
	case <-fs.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for stalled SST Create")
	}

	blockerDone := make(chan error, 1)
	go func() {
		_, ferr := e.Flush()
		blockerDone <- ferr
	}()
	// Give the blocking Flush a moment to acquire flushSem, then ensure a
	// concurrent FlushContext still times out promptly instead of deadlocking.
	ctx2, cancel2 := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel2()
	start2 := time.Now()
	lsn2, err2 := e.FlushContext(ctx2)
	require.ErrorIs(t, err2, context.DeadlineExceeded)
	require.EqualValues(t, 1, lsn2)
	require.Less(t, time.Since(start2), time.Second)

	// Lift the stall and verify both the blocked Flush and subsequent FlushContext succeed.
	releaseStall()
	select {
	case ferr := <-blockerDone:
		require.NoError(t, ferr)
	case <-time.After(5 * time.Second):
		t.Fatal("blocked Flush did not complete after stall was lifted")
	}
	lsn, err = e.FlushContext(context.Background())
	require.NoError(t, err)
	require.EqualValues(t, 2, lsn)
}

func TestBackgroundErrorVisibility(t *testing.T) {
	fs := &faultFS{
		FS: vfs.NewMem(),
	}
	e := memEngine(t, Options{
		FS: fs,
	})
	require.NoError(t, e.BackgroundError())

	k := mustKey(t, 1, kvstore.KindValue, "ns", "name")
	fs.fail.Store(true)
	require.NoError(t, e.Apply([]kvengine.Mutation{put(k, 1, []byte("one"))}, 1))
	_, err := e.Flush()
	require.ErrorIs(t, err, errInjected)
	require.ErrorIs(t, e.BackgroundError(), errInjected)

	// Once the disk recovers and a flush completes without new background errors,
	// BackgroundError clears.
	fs.fail.Store(false)
	require.Eventually(t, func() bool {
		lsn, ferr := e.Flush()
		return ferr == nil && lsn == 1
	}, 10*time.Second, time.Millisecond)
	require.NoError(t, e.BackgroundError())
}

func TestScanMetaSweepStartCursor(t *testing.T) {
	e := memEngine(t, Options{})
	keys := testKeys()
	for i, k := range keys {
		require.NoError(t, e.Apply([]kvengine.Mutation{put(k, uint64(i+1), []byte("v"))}, uint64(i+1)))
	}

	for _, seed := range []uint64{0, 1, 777, kvstore.SlotCount / 2, kvstore.SlotCount - 1, 1<<40 + 123} {
		cursor := kvengine.SweepStartCursor(seed)
		seen := make(map[kvstore.Key]int)

		// First pass: from seeded cursor to end of keyspace.
		for {
			next, err := e.ScanMeta(cursor, 3, func(k kvstore.Key, _ kvstore.Meta) bool {
				seen[k]++
				return true
			})
			require.NoError(t, err, "seed %d", seed)
			if next == nil {
				break
			}
			cursor = next
		}
		// Wrap-around pass from nil covers every key before the start cursor.
		cursor = nil
		for {
			next, err := e.ScanMeta(cursor, 3, func(k kvstore.Key, _ kvstore.Meta) bool {
				seen[k]++
				return true
			})
			require.NoError(t, err, "seed %d wrap", seed)
			if next == nil {
				break
			}
			cursor = next
		}
		require.Len(t, seen, len(keys), "seed %d must cover all keys across wrap-around", seed)
	}
}

func TestApplyRecordsMemTableStall(t *testing.T) {
	fs := &stallFS{FS: vfs.NewMem(), entered: make(chan struct{}), unblock: make(chan struct{})}
	e := memEngine(t, Options{FS: fs, MemTableBytes: 256 << 10, DisableValueSeparation: true})
	k := mustKey(t, 1, kvstore.KindValue, "ns", "stall-stats")
	payload := bytes.Repeat([]byte("a"), 100<<10)
	fs.stall.Store(true)
	done := make(chan error, 1)
	go func() {
		for lsn := uint64(1); lsn <= 8; lsn++ {
			if err := e.Apply([]kvengine.Mutation{put(k, lsn, payload)}, lsn); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	assert.Eventually(t, func() bool {
		return e.HealthStats().WriteStallsActive > 0
	}, 2*time.Second, time.Millisecond)
	close(fs.unblock)
	require.NoError(t, <-done)
	hs := e.HealthStats()
	require.Positive(t, hs.MemTableStalledBatches)
	require.Positive(t, hs.MemTableStallUS)
}

func TestBatchStallStats(t *testing.T) {
	e := &Engine{}
	e.recordBatchStalls(pebble.BatchCommitStats{
		MemTableWriteStallDuration:  1600 * time.Nanosecond,
		L0ReadAmpWriteStallDuration: 42 * time.Microsecond,
	})
	e.recordBatchStalls(pebble.BatchCommitStats{MemTableWriteStallDuration: 600 * time.Nanosecond})
	e.recordBatchStalls(pebble.BatchCommitStats{})
	hs := e.HealthStats()
	require.Equal(t, uint64(2), hs.MemTableStalledBatches)
	require.Equal(t, uint64(2), hs.MemTableStallUS)
	require.Equal(t, uint64(1), hs.L0StalledBatches)
	require.Equal(t, uint64(42), hs.L0StallUS)
	require.Zero(t, hs.WriteStallCount)
}

func TestFlushContextRespectsDeadlineUnderWriteStall(t *testing.T) {
	t.Run("repeated timed out FlushContext calls join single active flush without hanging", func(t *testing.T) {
		fs := &stallFS{
			FS:      vfs.NewMem(),
			entered: make(chan struct{}),
			unblock: make(chan struct{}),
		}
		var unblockOnce sync.Once
		releaseStall := func() {
			unblockOnce.Do(func() {
				fs.stall.Store(false)
				close(fs.unblock)
			})
		}
		defer releaseStall()

		const memBytes = 256 << 10
		e := memEngine(t, Options{
			FS:                     fs,
			MemTableBytes:          memBytes,
			DisableValueSeparation: true,
		})
		k := mustKey(t, 1, kvstore.KindValue, "ns", "stall-join")
		// Warm up memtable size to full MemTableBytes so two memtables reach
		// Pebble's MemTableStopWritesThreshold.
		payload := bytes.Repeat([]byte("a"), 100<<10)
		var lsn uint64
		for range 4 {
			lsn++
			require.NoError(t, e.Apply([]kvengine.Mutation{put(k, lsn, payload)}, lsn))
		}
		flushed, err := e.FlushContext(context.Background())
		require.NoError(t, err)
		require.Equal(t, lsn, flushed)

		fs.stall.Store(true)
		lsn++
		require.NoError(t, e.Apply([]kvengine.Mutation{put(k, lsn, payload)}, lsn))

		// First timed-out FlushContext starts the active flush and returns promptly.
		ctx1, cancel1 := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel1()
		start1 := time.Now()
		gotLSN, err := e.FlushContext(ctx1)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, flushed, gotLSN)
		require.Less(t, time.Since(start1), 500*time.Millisecond)

		select {
		case <-fs.entered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for stalled SST Create")
		}

		// Subsequent FlushContext calls while stalled join the single active
		// flush and respect their own deadlines without rotating extra memtables.
		for range 3 {
			ctxN, cancelN := context.WithTimeout(context.Background(), 50*time.Millisecond)
			startN := time.Now()
			gotN, errN := e.FlushContext(ctxN)
			cancelN()
			require.ErrorIs(t, errN, context.DeadlineExceeded)
			require.Equal(t, flushed, gotN)
			require.Less(t, time.Since(startN), 500*time.Millisecond)
		}

		releaseStall()
		gotLSN, err = e.FlushContext(context.Background())
		require.NoError(t, err)
		require.Equal(t, lsn, gotLSN)
	})

	t.Run("AsyncFlush blocked inside Pebble write stall still honors FlushContext deadline", func(t *testing.T) {
		fs := &stallFS{
			FS:      vfs.NewMem(),
			entered: make(chan struct{}),
			unblock: make(chan struct{}),
		}
		var unblockOnce sync.Once
		releaseStall := func() {
			unblockOnce.Do(func() {
				fs.stall.Store(false)
				close(fs.unblock)
			})
		}
		defer releaseStall()

		const memBytes = 256 << 10
		e := memEngine(t, Options{
			FS:                     fs,
			MemTableBytes:          memBytes,
			DisableValueSeparation: true,
		})
		k := mustKey(t, 1, kvstore.KindValue, "ns", "stall-asyncflush")
		payload := bytes.Repeat([]byte("b"), 100<<10)
		var lsn uint64
		for range 4 {
			lsn++
			require.NoError(t, e.Apply([]kvengine.Mutation{put(k, lsn, payload)}, lsn))
		}
		flushed, err := e.FlushContext(context.Background())
		require.NoError(t, err)
		require.Equal(t, lsn, flushed)

		// Fill a full memtable with SST creation stalled so Pebble starts a
		// background flush on its own, leaving the memtable queue at the write
		// stall threshold before FlushContext even runs.
		fs.stall.Store(true)
		for range 3 {
			lsn++
			require.NoError(t, e.Apply([]kvengine.Mutation{put(k, lsn, payload)}, lsn))
		}
		select {
		case <-fs.entered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for background flush SST Create")
		}

		// Even when e.db.AsyncFlush() blocks inside Pebble's write stall,
		// FlushContext returns context.DeadlineExceeded promptly.
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		start := time.Now()
		gotLSN, err := e.FlushContext(ctx)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, flushed, gotLSN)
		require.Less(t, time.Since(start), 500*time.Millisecond)

		releaseStall()
		gotLSN, err = e.FlushContext(context.Background())
		require.NoError(t, err)
		require.Equal(t, lsn, gotLSN)
	})
}

func TestBackgroundErrorClearsAfterRecoveredCompactionAndIdleFlush(t *testing.T) {
	t.Run("recovered compaction clears BackgroundError without Flush", func(t *testing.T) {
		fs := &faultFS{FS: vfs.NewMem()}
		e := memEngine(t, Options{
			FS:                     fs,
			MemTableBytes:          64 << 10,
			DisableValueSeparation: true,
		})
		// Seed one L6 table and one overlapping L0 table for the same key so
		// L0 stays below Pebble's automatic compaction threshold while manual
		// Compact must merge and write a new sstable.
		k := mustKey(t, 1, kvstore.KindValue, "ns", "compact-key")
		require.NoError(t, e.Apply([]kvengine.Mutation{put(k, 1, bytes.Repeat([]byte("a"), 4<<10))}, 1))
		flushed, err := e.Flush()
		require.NoError(t, err)
		require.EqualValues(t, 1, flushed)
		require.NoError(t, e.db.Compact(context.Background(), []byte{0x00}, []byte{0xff}, false))

		require.NoError(t, e.Apply([]kvengine.Mutation{put(k, 2, bytes.Repeat([]byte("b"), 4<<10))}, 2))
		flushed, err = e.Flush()
		require.NoError(t, err)
		require.EqualValues(t, 2, flushed)

		fs.fail.Store(true)
		err = e.db.Compact(context.Background(), []byte{0x00}, []byte{0xff}, false)
		require.Error(t, err)
		require.ErrorIs(t, e.BackgroundError(), errInjected)

		// Recovery compaction succeeds and clears BackgroundError even though
		// lsn == flushed and no new Apply or Flush occurred.
		fs.fail.Store(false)
		require.NoError(t, e.db.Compact(context.Background(), []byte{0x00}, []byte{0xff}, false))
		require.NoError(t, e.BackgroundError())
	})

	t.Run("idle FlushContext does not call AsyncFlush while compaction error is latched", func(t *testing.T) {
		fs := &faultFS{FS: vfs.NewMem()}
		e := memEngine(t, Options{
			FS:                     fs,
			MemTableBytes:          64 << 10,
			DisableValueSeparation: true,
		})
		k := mustKey(t, 1, kvstore.KindValue, "ns", "idle-compact-key")
		require.NoError(t, e.Apply([]kvengine.Mutation{put(k, 1, bytes.Repeat([]byte("w"), 4<<10))}, 1))
		flushed, err := e.Flush()
		require.NoError(t, err)
		require.EqualValues(t, 1, flushed)
		require.NoError(t, e.db.Compact(context.Background(), []byte{0x00}, []byte{0xff}, false))

		require.NoError(t, e.Apply([]kvengine.Mutation{put(k, 2, bytes.Repeat([]byte("x"), 4<<10))}, 2))
		flushed, err = e.Flush()
		require.NoError(t, err)
		require.EqualValues(t, 2, flushed)

		// Inject a transient compaction error while lsn == flushed.
		fs.fail.Store(true)
		err = e.db.Compact(context.Background(), []byte{0x00}, []byte{0xff}, false)
		require.Error(t, err)
		require.ErrorIs(t, e.BackgroundError(), errInjected)
		require.Equal(t, e.AppliedLSN(), e.flushed.Load())

		// Idle FlushContext must not call AsyncFlush as a health probe; it
		// surfaces the active background error without rotating memtables.
		flushesBefore := e.db.Metrics().Flush.Count
		flushed, err = e.FlushContext(context.Background())
		require.ErrorIs(t, err, errInjected)
		require.EqualValues(t, 2, flushed)
		require.Equal(t, flushesBefore, e.db.Metrics().Flush.Count)

		// Recovery compaction clears the compaction error via CompactionEnd,
		// after which idle FlushContext succeeds without calling AsyncFlush.
		fs.fail.Store(false)
		require.NoError(t, e.db.Compact(context.Background(), []byte{0x00}, []byte{0xff}, false))
		require.NoError(t, e.BackgroundError())

		flushed, err = e.FlushContext(context.Background())
		require.NoError(t, err)
		require.EqualValues(t, 2, flushed)
		require.Equal(t, flushesBefore, e.db.Metrics().Flush.Count)
	})

	t.Run("older job completion does not clobber newer BackgroundError", func(t *testing.T) {
		e := memEngine(t, Options{})
		errOld := errors.New("old error")
		errNew := errors.New("new error")

		e.recordFlushError(errOld)
		e.bgJobMu.Lock()
		oldFlushSeq := e.bgErrSeq
		e.bgJobMu.Unlock()

		e.recordFlushError(errNew)
		e.clearFlushErrorBefore(oldFlushSeq)
		require.ErrorIs(t, e.BackgroundError(), errNew)

		e.bgJobMu.Lock()
		newFlushSeq := e.bgErrSeq
		e.bgJobMu.Unlock()
		e.clearFlushErrorBefore(newFlushSeq)
		require.NoError(t, e.BackgroundError())

		e.recordCompactionError(errOld)
		e.bgJobMu.Lock()
		oldCompactSeq := e.bgErrSeq
		e.bgJobMu.Unlock()

		e.recordCompactionError(errNew)
		e.clearCompactionErrorBefore(oldCompactSeq)
		require.ErrorIs(t, e.BackgroundError(), errNew)

		e.bgJobMu.Lock()
		newCompactSeq := e.bgErrSeq
		e.bgJobMu.Unlock()
		e.clearCompactionErrorBefore(newCompactSeq)
		require.NoError(t, e.BackgroundError())

		e.recordOtherBgError(errOld)
		e.bgJobMu.Lock()
		oldOtherSeq := e.bgErrSeq
		e.bgJobMu.Unlock()

		e.recordOtherBgError(errNew)
		e.clearOtherBgErrorBefore(oldOtherSeq)
		require.ErrorIs(t, e.BackgroundError(), errNew)

		e.bgJobMu.Lock()
		newOtherSeq := e.bgErrSeq
		e.bgJobMu.Unlock()
		e.clearOtherBgErrorBefore(newOtherSeq)
		require.NoError(t, e.BackgroundError())
	})
}

// delayedFaultFS delays and then fails sstable creation while fail is set.
type delayedFaultFS struct {
	vfs.FS
	fail  atomic.Bool
	delay time.Duration
}

func (f *delayedFaultFS) Create(name string, category vfs.DiskWriteCategory) (vfs.File, error) {
	if f.fail.Load() && strings.HasSuffix(name, ".sst") {
		if f.delay > 0 {
			time.Sleep(f.delay)
		}
		return nil, errInjected
	}
	return f.FS.Create(name, category)
}

func TestEngineCloseDoesNotDeadlockUnderPermanentWriteStall(t *testing.T) {
	t.Run("permanent SST failure at write stall threshold", func(t *testing.T) {
		fs := &faultFS{FS: vfs.NewMem()}
		const memBytes = 256 << 10
		e := mustOpen(t, Options{
			Dir:                    "shard",
			FS:                     fs,
			Cache:                  testCache(t),
			MemTableBytes:          memBytes,
			DisableValueSeparation: true,
		})
		k := mustKey(t, 1, kvstore.KindValue, "ns", "perm-stall")
		payload := bytes.Repeat([]byte("p"), 100<<10)

		var lsn uint64
		for range 4 {
			lsn++
			require.NoError(t, e.Apply([]kvengine.Mutation{put(k, lsn, payload)}, lsn))
		}
		flushed, err := e.FlushContext(context.Background())
		require.NoError(t, err)
		require.Equal(t, lsn, flushed)

		// Permanently break SST creation and fill memtables to Pebble's write
		// stall threshold so AsyncFlush would block forever in maybeInduceWriteStall.
		fs.fail.Store(true)
		for range 3 {
			lsn++
			require.NoError(t, e.Apply([]kvengine.Mutation{put(k, lsn, payload)}, lsn))
		}

		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		start := time.Now()
		gotLSN, err := e.FlushContext(ctx)
		require.Error(t, err)
		require.Equal(t, flushed, gotLSN)
		require.Less(t, time.Since(start), 500*time.Millisecond)

		// Checkpoint must also fail fast rather than hanging.
		_, ckptErr := e.Checkpoint("ckpt-stalled")
		require.Error(t, ckptErr)

		// Close must complete promptly while the disk fault is still active.
		closeDone := make(chan error, 1)
		go func() {
			closeDone <- e.Close()
		}()
		select {
		case cerr := <-closeDone:
			require.NoError(t, cerr)
		case <-time.After(2 * time.Second):
			t.Fatal("Engine.Close deadlocked under permanent write stall")
		}
	})

	t.Run("timed out FlushContext during delayed permanent SST failure", func(t *testing.T) {
		fs := &delayedFaultFS{
			FS:    vfs.NewMem(),
			delay: 80 * time.Millisecond,
		}
		const memBytes = 256 << 10
		e := mustOpen(t, Options{
			Dir:                    "shard-delayed",
			FS:                     fs,
			Cache:                  testCache(t),
			MemTableBytes:          memBytes,
			DisableValueSeparation: true,
		})
		k := mustKey(t, 1, kvstore.KindValue, "ns", "delayed-stall")
		payload := bytes.Repeat([]byte("d"), 100<<10)

		var lsn uint64
		for range 4 {
			lsn++
			require.NoError(t, e.Apply([]kvengine.Mutation{put(k, lsn, payload)}, lsn))
		}
		flushed, err := e.FlushContext(context.Background())
		require.NoError(t, err)
		require.Equal(t, lsn, flushed)

		fs.fail.Store(true)
		for range 3 {
			lsn++
			require.NoError(t, e.Apply([]kvengine.Mutation{put(k, lsn, payload)}, lsn))
		}

		// FlushContext times out before the delayed SST error returns, leaving
		// runFlush waiting in the stall loop while Close is called.
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		gotLSN, err := e.FlushContext(ctx)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, flushed, gotLSN)

		closeDone := make(chan error, 1)
		go func() {
			closeDone <- e.Close()
		}()
		select {
		case cerr := <-closeDone:
			require.NoError(t, cerr)
		case <-time.After(2 * time.Second):
			t.Fatal("Engine.Close deadlocked after timed-out FlushContext under permanent write stall")
		}
	})
}

// categoryFaultFS injects disk errors selectively for memtable flushes and/or
// compactions based on Pebble's DiskWriteCategory.
type categoryFaultFS struct {
	vfs.FS
	failFlush      atomic.Bool
	failCompaction atomic.Bool
}

var (
	errFlushInjected      = errors.New("injected flush error")
	errCompactionInjected = errors.New("injected compaction error")
)

func (f *categoryFaultFS) Create(name string, category vfs.DiskWriteCategory) (vfs.File, error) {
	if strings.HasSuffix(name, ".sst") {
		if category == "pebble-memtable-flush" {
			if f.failFlush.Load() {
				return nil, errFlushInjected
			}
		} else if f.failCompaction.Load() {
			return nil, errCompactionInjected
		}
	}
	return f.FS.Create(name, category)
}

func TestSeparateFlushAndCompactionBackgroundErrors(t *testing.T) {
	fs := &categoryFaultFS{FS: vfs.NewMem()}
	e := memEngine(t, Options{
		FS:                     fs,
		MemTableBytes:          64 << 10,
		DisableValueSeparation: true,
	})

	// Seed one L6 table and one overlapping L0 table so manual Compact merges
	// and writes a new sstable without triggering automatic L0 compaction.
	kCompact := mustKey(t, 1, kvstore.KindValue, "ns", "sep-compact")
	lsn := uint64(1)
	require.NoError(t, e.Apply([]kvengine.Mutation{put(kCompact, lsn, bytes.Repeat([]byte("a"), 4<<10))}, lsn))
	flushed, err := e.Flush()
	require.NoError(t, err)
	require.Equal(t, lsn, flushed)
	require.NoError(t, e.db.Compact(context.Background(), []byte{0x00}, []byte{0xff}, false))

	lsn++
	require.NoError(t, e.Apply([]kvengine.Mutation{put(kCompact, lsn, bytes.Repeat([]byte("b"), 4<<10))}, lsn))
	flushed, err = e.Flush()
	require.NoError(t, err)
	require.Equal(t, lsn, flushed)

	// Inject a persistent compaction error while flushes stay healthy.
	fs.failCompaction.Store(true)
	err = e.db.Compact(context.Background(), []byte{0x00}, []byte{0xff}, false)
	require.ErrorIs(t, err, errCompactionInjected)
	require.ErrorIs(t, e.BackgroundError(), errCompactionInjected)

	// A successful small memtable flush must NOT clear the active compaction error.
	kSmall := mustKey(t, 1, kvstore.KindValue, "ns", "small-flush")
	lsn++
	require.NoError(t, e.Apply([]kvengine.Mutation{put(kSmall, lsn, []byte("ok"))}, lsn))
	flushed, err = e.FlushContext(context.Background())
	require.NoError(t, err)
	require.Equal(t, lsn, flushed)
	require.ErrorIs(t, e.BackgroundError(), errCompactionInjected)

	// Once compaction succeeds, the compaction error clears.
	fs.failCompaction.Store(false)
	require.NoError(t, e.db.Compact(context.Background(), []byte{0x00}, []byte{0xff}, false))
	require.NoError(t, e.BackgroundError())

	// Also verify the reverse: a healthy compaction on a disjoint key range must
	// not clear an active flush error until a subsequent flush succeeds.
	kLow := mustKey(t, 1, kvstore.KindValue, "ns", "rev-a")
	kHigh := mustKey(t, 1, kvstore.KindValue, "ns", "rev-b")
	if bytes.Compare(physKey(kLow, suffixMeta), physKey(kHigh, suffixMeta)) > 0 {
		kLow, kHigh = kHigh, kLow
	}
	lsn++
	require.NoError(t, e.Apply([]kvengine.Mutation{put(kLow, lsn, bytes.Repeat([]byte("r"), 4<<10))}, lsn))
	flushed, err = e.Flush()
	require.NoError(t, err)
	require.Equal(t, lsn, flushed)
	require.NoError(t, e.db.Compact(context.Background(), []byte{0x00}, []byte{0xff}, false))

	lsn++
	require.NoError(t, e.Apply([]kvengine.Mutation{put(kLow, lsn, bytes.Repeat([]byte("s"), 4<<10))}, lsn))
	flushed, err = e.Flush()
	require.NoError(t, err)
	require.Equal(t, lsn, flushed)

	fs.failFlush.Store(true)
	lsn++
	require.NoError(t, e.Apply([]kvengine.Mutation{put(kHigh, lsn, []byte("fail-flush"))}, lsn))
	_, err = e.Flush()
	require.ErrorIs(t, err, errFlushInjected)
	require.ErrorIs(t, e.BackgroundError(), errFlushInjected)

	// Compact only kLow's physical key range so DB.Compact does not block on
	// kHigh's failing memtable flush.
	compactStart := physKey(kLow, suffixMeta)
	compactEnd := physKey(kLow, suffixValue+1)
	require.NoError(t, e.db.Compact(context.Background(), compactStart, compactEnd, false))
	require.ErrorIs(t, e.BackgroundError(), errFlushInjected)

	fs.failFlush.Store(false)
	require.Eventually(t, func() bool {
		got, ferr := e.Flush()
		return ferr == nil && got == lsn
	}, 10*time.Second, time.Millisecond)
	require.NoError(t, e.BackgroundError())
}

func TestScanListWithMeta(t *testing.T) {
	e := memEngine(t, Options{
		MemTableBytes:          64 << 10,
		DisableValueSeparation: true,
	})
	lk := mustKey(t, 1, kvstore.KindList, "ns", "list-snap")

	// Missing key returns found=false without invoking callbacks.
	meta, found, err := e.ScanListWithMeta(lk, 0, kvstore.NoMaxSeq, func(kvstore.Meta) bool {
		t.Fatal("checkMeta should not be called for missing key")
		return true
	}, func(uint64, string, []byte) bool {
		t.Fatal("fn should not be called for missing key")
		return true
	})
	require.NoError(t, err)
	require.False(t, found)
	require.Zero(t, meta)

	putItem := func(seq uint64, id, val string) kvengine.Mutation {
		m := kvengine.Mutation{
			Op:      kvengine.OpPutListItem,
			Key:     lk,
			ItemSeq: seq,
			Value:   []byte(val),
		}
		m.SetItemID(id)
		return m
	}

	wantMeta := kvstore.Meta{Version: 1, ExpiresAtMS: 20_000, Count: 3, Bytes: 6, LastSeq: math.MaxUint64}
	require.NoError(t, e.Apply([]kvengine.Mutation{
		putItem(5, "a", "va"),
		putItem(10, "b", "vb"),
		putItem(math.MaxUint64, "z", "vz"),
		{Op: kvengine.OpSetMeta, Key: lk, Meta: wantMeta},
	}, 1))

	// checkMeta returning false skips item scanning.
	gotMeta, found, err := e.ScanListWithMeta(lk, 0, kvstore.NoMaxSeq, func(m kvstore.Meta) bool {
		require.Equal(t, wantMeta, m)
		return false
	}, func(uint64, string, []byte) bool {
		t.Fatal("fn should not run when checkMeta returns false")
		return true
	})
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, wantMeta, gotMeta)

	// Full scan including math.MaxUint64 arrival number.
	var seqs []uint64
	var ids []string
	gotMeta, found, err = e.ScanListWithMeta(lk, 0, math.MaxUint64, func(kvstore.Meta) bool {
		return true
	}, func(seq uint64, id string, val []byte) bool {
		seqs = append(seqs, seq)
		ids = append(ids, id)
		require.Equal(t, "v"+id, string(val))
		return true
	})
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, wantMeta, gotMeta)
	require.Equal(t, []uint64{5, 10, math.MaxUint64}, seqs)
	require.Equal(t, []string{"a", "b", "z"}, ids)

	// Sub-range scan [6, 10].
	seqs = nil
	gotMeta, found, err = e.ScanListWithMeta(lk, 6, 10, nil, func(seq uint64, _ string, _ []byte) bool {
		seqs = append(seqs, seq)
		return true
	})
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, wantMeta, gotMeta)
	require.Equal(t, []uint64{10}, seqs)

	// Concurrent writer alternates between a live list and an expired overwrite;
	// ScanListWithMeta must never observe items from an expired commit.
	const nowMS int64 = 50_000
	var stop atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		var lsn uint64 = 2
		for i := 0; !stop.Load() && i < 400; i++ {
			if i%2 == 0 {
				lsn++
				_ = e.Apply([]kvengine.Mutation{
					{Op: kvengine.OpDeleteListItems, Key: lk},
					putItem(lsn, "expired", "bad"),
					{Op: kvengine.OpSetMeta, Key: lk, Meta: kvstore.Meta{
						Version:     lsn,
						ExpiresAtMS: nowMS - 1,
						Count:       1,
						Bytes:       3,
						LastSeq:     lsn,
					}},
				}, lsn)
			} else {
				lsn++
				_ = e.Apply([]kvengine.Mutation{
					{Op: kvengine.OpDeleteListItems, Key: lk},
					putItem(lsn, "live", "ok"),
					{Op: kvengine.OpSetMeta, Key: lk, Meta: kvstore.Meta{
						Version:     lsn,
						ExpiresAtMS: nowMS + 60_000,
						Count:       1,
						Bytes:       2,
						LastSeq:     lsn,
					}},
				}, lsn)
			}
		}
		stop.Store(true)
	}()

	for !stop.Load() {
		_, _, err := e.ScanListWithMeta(lk, 0, math.MaxUint64, func(m kvstore.Meta) bool {
			return m.ExpiresAtMS == 0 || nowMS < m.ExpiresAtMS
		}, func(_ uint64, id string, _ []byte) bool {
			require.NotEqual(t, "expired", id, "ScanListWithMeta observed item from an expired snapshot")
			return true
		})
		require.NoError(t, err)
	}
	wg.Wait()
}
