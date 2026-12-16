package kvpebble

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
)

// run the benchmarks with a count for -benchtime, for example
//
//	go test ./pkg/experimental/statestore/kvstore/engine/kvpebble/ -run '^$' -bench . -benchtime=2000x -cpu 8
//
// every benchmark writes to b.TempDir() on the file system of the operating
// system.

func benchEngine(b *testing.B, valueSeparation bool) *Engine {
	b.Helper()
	return benchEngineWithCache(b, valueSeparation, 1<<30)
}

func benchEngineWithCache(b *testing.B, valueSeparation bool, cacheBytes int64) *Engine {
	b.Helper()
	cache := pebble.NewCache(cacheBytes)
	e, err := Open(Options{
		Dir:                    b.TempDir(),
		Cache:                  cache,
		MemTableBytes:          64 << 20,
		DisableValueSeparation: !valueSeparation,
	})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		if err := e.Close(); err != nil {
			b.Error(err)
		}
		cache.Unref()
	})
	return e
}

func benchKeys(b *testing.B, n int) []kvstore.Key {
	b.Helper()
	keys := make([]kvstore.Key, n)
	for i := range keys {
		var tenant [32]byte
		binary.BigEndian.PutUint64(tenant[:], uint64(i%64))
		k, err := kvstore.NewKey(tenant, kvstore.KindValue, "loops", fmt.Sprintf("loop-%012d", i))
		if err != nil {
			b.Fatal(err)
		}
		keys[i] = k
	}
	return keys
}

// valuePool is 32 MiB of bytes that a block compressor cannot make smaller.
// benchValue cuts values out of it, so the bytes on disk are close to the
// value sizes.
var valuePool = sync.OnceValue(func() []byte {
	v := make([]byte, 32<<20)
	x := uint64(0x9e3779b97f4a7c15)
	for i := 0; i+8 <= len(v); i += 8 {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		binary.LittleEndian.PutUint64(v[i:], x)
	}
	return v
})

// benchValue returns the value number i of size bytes.  two values with
// different numbers do not have the same bytes.  the caller must not change
// them.
func benchValue(i, size int) []byte {
	pool := valuePool()
	off := (i * 104729) % (len(pool) - size)
	return pool[off : off+size : off+size]
}

// fill writes one value of size bytes to every key, in batches of at most
// 4 MiB, and flushes.
func fill(b *testing.B, e *Engine, keys []kvstore.Key, size int) {
	b.Helper()
	lsn := e.AppliedLSN()
	var muts []kvengine.Mutation
	pending := 0
	apply := func() {
		if len(muts) == 0 {
			return
		}
		lsn++
		if err := e.Apply(muts, lsn); err != nil {
			b.Fatal(err)
		}
		muts, pending = muts[:0], 0
	}
	for i, k := range keys {
		muts = append(muts, put(k, 1, benchValue(i, size)))
		pending += size
		if pending >= 4<<20 {
			apply()
		}
	}
	apply()
	if _, err := e.Flush(); err != nil {
		b.Fatal(err)
	}
}

func compactAll(b *testing.B, e *Engine) {
	b.Helper()
	if err := e.db.Compact(context.Background(), []byte{0}, []byte{0xff, 0xff}, false); err != nil {
		b.Fatal(err)
	}
}

// BenchmarkApply measures one Apply with one OpPut.  the time contains the
// memtable flushes and the write stalls that the stream of Apply calls
// causes, because Apply waits when Pebble is behind.
func BenchmarkApply(b *testing.B) {
	for _, c := range []struct {
		name string
		size int
		keys int
	}{
		{"512B", 512, 100000},
		{"64KiB", 64 << 10, 4096},
		{"8MiB", 8 << 20, 32},
	} {
		for _, sep := range []bool{false, true} {
			b.Run(fmt.Sprintf("%s/valueSeparation=%t", c.name, sep), func(b *testing.B) {
				e := benchEngine(b, sep)
				keys := benchKeys(b, c.keys)
				valuePool()
				muts := make([]kvengine.Mutation, 1)
				b.SetBytes(int64(c.size))
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					muts[0] = put(keys[i%len(keys)], uint64(i+1), benchValue(i, c.size))
					if err := e.Apply(muts, uint64(i+1)); err != nil {
						b.Fatal(err)
					}
				}
				b.StopTimer()
				m := e.db.Metrics()
				b.ReportMetric(float64(m.Flush.Count), "flushes")
			})
		}
	}
}

// BenchmarkApplyBatch measures one Apply of 64 OpPut mutations of 512 B.
func BenchmarkApplyBatch(b *testing.B) {
	e := benchEngine(b, true)
	keys := benchKeys(b, 100000)
	valuePool()
	muts := make([]kvengine.Mutation, 64)
	b.SetBytes(int64(len(muts) * 512))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for j := range muts {
			n := i*len(muts) + j
			muts[j] = put(keys[n%len(keys)], uint64(i+1), benchValue(n, 512))
		}
		if err := e.Apply(muts, uint64(i+1)); err != nil {
			b.Fatal(err)
		}
	}
}

type benchState struct {
	name string
	// prepare leaves the records of keys in the named place.
	prepare func(b *testing.B, e *Engine, keys []kvstore.Key, size int)
}

var benchStates = []benchState{
	{
		// every record is in the memtable.
		name: "memtable",
		prepare: func(b *testing.B, e *Engine, keys []kvstore.Key, size int) {
			lsn := e.AppliedLSN()
			for i, k := range keys {
				lsn++
				if err := e.Apply([]kvengine.Mutation{put(k, 1, benchValue(i, size))}, lsn); err != nil {
					b.Fatal(err)
				}
			}
		},
	},
	{
		// every record is in the last level, in the block cache.
		name: "sstable",
		prepare: func(b *testing.B, e *Engine, keys []kvstore.Key, size int) {
			fill(b, e, keys, size)
			compactAll(b, e)
		},
	},
	{
		// most records are in the last level.  one key in eight is also in
		// each of three newer sstables that are not compacted.
		name: "levels",
		prepare: func(b *testing.B, e *Engine, keys []kvstore.Key, size int) {
			fill(b, e, keys, size)
			compactAll(b, e)
			for round := 0; round < 3; round++ {
				var newer []kvstore.Key
				for i := round; i < len(keys); i += 8 {
					newer = append(newer, keys[i])
				}
				fill(b, e, newer, size)
			}
		},
	},
}

// warm reads every key once, so that the benchmark reads from the block
// cache.
func warm(b *testing.B, e *Engine, keys []kvstore.Key) {
	b.Helper()
	for _, k := range keys {
		_, v, ok, err := e.Get(k)
		if err != nil || !ok {
			b.Fatalf("warm: found %t, error %v", ok, err)
		}
		v.Release()
	}
}

func BenchmarkGetMeta(b *testing.B) {
	for _, st := range benchStates {
		b.Run(st.name, func(b *testing.B) {
			e := benchEngine(b, true)
			keys := benchKeys(b, 20000)
			st.prepare(b, e, keys, 512)
			warm(b, e, keys)
			var next atomic.Uint64
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				i := next.Add(1) * 7919
				for pb.Next() {
					i++
					m, ok, err := e.GetMeta(keys[i%uint64(len(keys))])
					if err != nil || !ok || m.ValueLen != 512 {
						b.Errorf("GetMeta: found %t, error %v", ok, err)
						return
					}
				}
			})
		})
	}
}

func BenchmarkGet(b *testing.B) {
	for _, c := range []struct {
		name string
		size int
		keys int
	}{
		{"512B", 512, 20000},
		{"64KiB", 64 << 10, 2048},
		{"8MiB", 8 << 20, 16},
	} {
		for _, st := range benchStates {
			if c.size == 8<<20 && st.name == "levels" {
				continue
			}
			b.Run(c.name+"/"+st.name, func(b *testing.B) {
				e := benchEngine(b, true)
				keys := benchKeys(b, c.keys)
				st.prepare(b, e, keys, c.size)
				warm(b, e, keys)
				var next atomic.Uint64
				b.ReportAllocs()
				b.ResetTimer()
				b.RunParallel(func(pb *testing.PB) {
					i := next.Add(1) * 7919
					for pb.Next() {
						i++
						m, v, ok, err := e.Get(keys[i%uint64(len(keys))])
						if err != nil || !ok || int(m.ValueLen) != len(v.Bytes) {
							b.Errorf("Get: found %t, error %v", ok, err)
							return
						}
						v.Release()
					}
				})
			})
		}
	}
}

// the two functions below are the other ways to read a meta record and its
// value.  BenchmarkGetVariants compares them with Engine.Get.

// getTwoGets reads the two records with two calls of pebble.DB.Get.
//
// WARNING: the two calls do not read one state.  an Apply between them
// gives the meta record of one Apply with the value of another one.
func getTwoGets(e *Engine, k kvstore.Key) (kvstore.Meta, []byte, io.Closer, error) {
	var key [maxKeyLen]byte
	n := encodeKey(&key, k)
	key[n] = suffixMeta
	mv, mc, err := e.db.Get(key[:n+1])
	if err != nil {
		return kvstore.Meta{}, nil, nil, err
	}
	m, err := decodeMeta(mv)
	_ = mc.Close()
	if err != nil {
		return kvstore.Meta{}, nil, nil, err
	}
	key[n] = suffixValue
	v, vc, err := e.db.Get(key[:n+1])
	if err != nil {
		return kvstore.Meta{}, nil, nil, err
	}
	return m, v, vc, nil
}

// getSeekNext reads the two records with one iterator, a seek to the meta
// record and a step to the value record.  the seek does not use the bloom
// filters.
func getSeekNext(e *Engine, k kvstore.Key) (kvstore.Meta, []byte, io.Closer, error) {
	var key [maxKeyLen]byte
	n := encodeKey(&key, k)
	key[n] = suffixMeta
	it, err := e.db.NewIter(nil)
	if err != nil {
		return kvstore.Meta{}, nil, nil, err
	}
	if !it.SeekGE(key[:n+1]) || !bytes.Equal(it.Key(), key[:n+1]) {
		_ = it.Close()
		return kvstore.Meta{}, nil, nil, pebble.ErrNotFound
	}
	mv, err := it.ValueAndErr()
	if err != nil {
		_ = it.Close()
		return kvstore.Meta{}, nil, nil, err
	}
	m, err := decodeMeta(mv)
	if err != nil {
		_ = it.Close()
		return kvstore.Meta{}, nil, nil, err
	}
	key[n] = suffixValue
	if !it.Next() || !bytes.Equal(it.Key(), key[:n+1]) {
		_ = it.Close()
		return kvstore.Meta{}, nil, nil, errNoValue
	}
	v, err := it.ValueAndErr()
	if err != nil {
		_ = it.Close()
		return kvstore.Meta{}, nil, nil, err
	}
	return m, v, it, nil
}

type pinnedCloser struct {
	p kvengine.Pinned
}

func (c pinnedCloser) Close() error {
	c.p.Release()
	return nil
}

type getVariant struct {
	name string
	get  func(e *Engine, k kvstore.Key) (kvstore.Meta, []byte, io.Closer, error)
}

var getVariants = []getVariant{
	{"twoGets", getTwoGets},
	{"seekNext", getSeekNext},
	{
		// this is Engine.Get.
		"twoPrefixSeeks",
		func(e *Engine, k kvstore.Key) (kvstore.Meta, []byte, io.Closer, error) {
			m, v, ok, err := e.Get(k)
			if err == nil && !ok {
				err = pebble.ErrNotFound
			}
			return m, v.Bytes, pinnedCloser{v}, err
		},
	},
}

// BenchmarkGetVariantsCold reads 100000 keys of 4 KiB, which is 400 MiB of
// values, through a block cache of 256 MiB.  one memtable takes 64 MiB of
// that.  the rest is enough for every index block and filter block and for
// less than half of the data blocks.  it reports how many blocks one read
// loads from the file.
func BenchmarkGetVariantsCold(b *testing.B) {
	for _, v := range getVariants {
		b.Run(v.name, func(b *testing.B) {
			e := benchEngineWithCache(b, true, 256<<20)
			keys := benchKeys(b, 100000)
			benchStates[2].prepare(b, e, keys, 4<<10)
			warm(b, e, keys)
			before := e.db.Metrics()
			var next atomic.Uint64
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				i := next.Add(1) * 7919
				for pb.Next() {
					i += 104729
					m, val, closer, err := v.get(e, keys[i%uint64(len(keys))])
					if err != nil || int(m.ValueLen) != len(val) {
						b.Errorf("%s: %v", v.name, err)
						return
					}
					_ = closer.Close()
				}
			})
			b.StopTimer()
			after := e.db.Metrics()
			misses := after.BlockCache.Misses - before.BlockCache.Misses
			b.ReportMetric(float64(misses)/float64(b.N), "block-loads/op")
			b.ReportMetric(float64(after.BlockCache.Size)/(1<<20), "cached-MiB")
			b.ReportMetric(float64(after.DiskSpaceUsage())/(1<<20), "disk-MiB")
		})
	}
}

func BenchmarkGetVariants(b *testing.B) {
	variants := getVariants
	for _, size := range []int{512, 64 << 10} {
		for _, st := range benchStates {
			for _, v := range variants {
				b.Run(fmt.Sprintf("%dB/%s/%s", size, st.name, v.name), func(b *testing.B) {
					e := benchEngine(b, true)
					n := 20000
					if size > 512 {
						n = 2048
					}
					keys := benchKeys(b, n)
					st.prepare(b, e, keys, size)
					warm(b, e, keys)
					var next atomic.Uint64
					b.ReportAllocs()
					b.ResetTimer()
					b.RunParallel(func(pb *testing.PB) {
						i := next.Add(1) * 7919
						for pb.Next() {
							i++
							m, val, closer, err := v.get(e, keys[i%uint64(len(keys))])
							if err != nil || int(m.ValueLen) != len(val) {
								b.Errorf("%s: %v", v.name, err)
								return
							}
							_ = closer.Close()
						}
					})
				})
			}
		}
	}
}

// BenchmarkGetMiss reads keys that the engine does not contain.
func BenchmarkGetMiss(b *testing.B) {
	e := benchEngine(b, true)
	keys := benchKeys(b, 40000)
	benchStates[2].prepare(b, e, keys[:20000], 512)
	warm(b, e, keys[:20000])
	missing := keys[20000:]
	var next atomic.Uint64
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := next.Add(1) * 7919
		for pb.Next() {
			i++
			_, _, ok, err := e.Get(missing[i%uint64(len(missing))])
			if err != nil || ok {
				b.Errorf("Get of a missing key: found %t, error %v", ok, err)
				return
			}
		}
	})
}

// BenchmarkSetMetaBigValue measures OpSetMeta on a key with an 8 MiB value.
// it reports the size of the Pebble batch of one Apply, the bytes that the
// flushes wrote for each Apply, and the bytes of blocks that Pebble read
// from disk, which shows that the value is not read and not written again.
func BenchmarkSetMetaBigValue(b *testing.B) {
	for _, sep := range []bool{false, true} {
		b.Run(fmt.Sprintf("valueSeparation=%t", sep), func(b *testing.B) {
			e := benchEngine(b, sep)
			keys := benchKeys(b, 8)
			fill(b, e, keys, 8<<20)
			compactAll(b, e)

			before := e.db.Metrics()
			muts := make([]kvengine.Mutation, 1)
			lsn := e.AppliedLSN()
			batchBytes := 0
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				lsn++
				muts[0] = kvengine.Mutation{
					Op:  kvengine.OpSetMeta,
					Key: keys[i%len(keys)],
					Meta: kvstore.Meta{
						Version:     1,
						ExpiresAtMS: int64(i),
						ValueLen:    8 << 20,
					},
				}
				if err := e.Apply(muts, lsn); err != nil {
					b.Fatal(err)
				}
				batchBytes += e.batch.Len()
			}
			if _, err := e.Flush(); err != nil {
				b.Fatal(err)
			}
			b.StopTimer()

			after := e.db.Metrics()
			// Pebble v2.1.4 adds the blob bytes of a flush to BlobBytesCompacted
			// too, so they are taken out of the compaction count here.
			var flushed, compacted uint64
			for i := range after.Levels {
				blobFlushed := after.Levels[i].BlobBytesFlushed - before.Levels[i].BlobBytesFlushed
				flushed += after.Levels[i].TableBytesFlushed - before.Levels[i].TableBytesFlushed
				flushed += blobFlushed
				compacted += after.Levels[i].TableBytesCompacted - before.Levels[i].TableBytesCompacted
				compacted += after.Levels[i].BlobBytesCompacted - before.Levels[i].BlobBytesCompacted - blobFlushed
			}
			b.ReportMetric(float64(batchBytes)/float64(b.N), "batch-B/op")
			b.ReportMetric(float64(flushed)/float64(b.N), "flushed-B/op")
			b.ReportMetric(float64(compacted)/float64(b.N), "compacted-B/op")
			b.ReportMetric(float64(after.BlockCache.Misses-before.BlockCache.Misses), "block-reads")

			// the value is still there and still 8 MiB.
			m, v, ok, err := e.Get(keys[0])
			if err != nil || !ok || len(v.Bytes) != 8<<20 || m.ValueLen != 8<<20 {
				b.Fatalf("Get after the meta writes: found %t, error %v", ok, err)
			}
			v.Release()
			if errors.Is(err, pebble.ErrNotFound) {
				b.Fatal(err)
			}
		})
	}
}

func benchDirKeys(b *testing.B, dir string, n int) (kvstore.Key, []kvstore.Key) {
	b.Helper()
	var tenant [32]byte
	tenant[0] = 1
	dirKey, err := kvstore.DirRouteKey(tenant, kvstore.KindValue, "bench", dir)
	if err != nil {
		b.Fatal(err)
	}
	keys := make([]kvstore.Key, n)
	for i := range keys {
		k, err := kvstore.NewDirKey(tenant, kvstore.KindValue, "bench", dir, fmt.Sprintf("k-%06d", i))
		if err != nil {
			b.Fatal(err)
		}
		keys[i] = k
	}
	return dirKey, keys
}

// BenchmarkScanRange measures Pebble NewRangeSnapshot + ScanRange for a 50-key
// page across memtable and compacted sstable states, comparing KeysOnly vs full
// values (512 B and 64 KiB with value separation) and reporting blob reads/op.
func BenchmarkScanRange(b *testing.B) {
	const pageSize = 50
	for _, c := range []struct {
		name      string
		size      int
		totalKeys int
		keysOnly  bool
		reverse   bool
	}{
		// 512 * 64 KiB = 32 MiB fits cleanly inside MemTableBytes (64 MiB) so
		// the memtable sub-benchmark does not spill to L0 SSTables.
		{"KeysOnly/64KiB/Forward", 64 << 10, 512, true, false},
		{"KeysOnly/64KiB/Reverse", 64 << 10, 512, true, true},
		{"Values/512B/Forward", 512, 2000, false, false},
		{"Values/512B/Reverse", 512, 2000, false, true},
		{"Values/64KiB/Forward", 64 << 10, 512, false, false},
	} {
		for _, st := range benchStates[:2] { // memtable, sstable
			b.Run(c.name+"/"+st.name, func(b *testing.B) {
				e := benchEngine(b, true)
				dirKey, keys := benchDirKeys(b, "range-dir", c.totalKeys)
				st.prepare(b, e, keys, c.size)

				// Warm the block cache with one untimed scan so sstable runs
				// match BenchmarkGet's warm-cache convention.
				warmSnap, err := e.NewRangeSnapshot()
				if err != nil {
					b.Fatal(err)
				}
				if err := warmSnap.ScanRange(dirKey, "", "", false, c.keysOnly, c.reverse, nil, func(_ string, _ kvstore.Meta, _ []byte) bool {
					return true
				}); err != nil {
					_ = warmSnap.Close()
					b.Fatal(err)
				}
				if err := warmSnap.Close(); err != nil {
					b.Fatal(err)
				}

				beforeReads := e.valueReads.Load()
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					snap, err := e.NewRangeSnapshot()
					if err != nil {
						b.Fatal(err)
					}
					count := 0
					err = snap.ScanRange(dirKey, "", "", false, c.keysOnly, c.reverse, nil, func(_ string, _ kvstore.Meta, _ []byte) bool {
						count++
						return count < pageSize
					})
					closeErr := snap.Close()
					if err != nil {
						b.Fatal(err)
					}
					if closeErr != nil {
						b.Fatal(closeErr)
					}
					if count != pageSize {
						b.Fatalf("scanned %d entries, want %d", count, pageSize)
					}
				}
				b.StopTimer()
				reads := e.valueReads.Load() - beforeReads
				b.ReportMetric(float64(reads)/float64(max(b.N, 1)), "val-reads/op")
			})
		}
	}
}
