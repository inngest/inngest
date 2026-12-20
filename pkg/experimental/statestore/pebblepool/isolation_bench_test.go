package pebblepool

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math/rand"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/pebblecompaction"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/stretchr/testify/require"
)

func percentileDuration(sorted []time.Duration, pct float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(float64(len(sorted)-1) * pct)
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

// TestCompactionIsolation_NoisyVsQuietKV measures quiet-partition Get p50/p95/p99
// latency while a sibling noisy partition inside the same pebblepool-kv DB
// performs heavy overwrite and delete churn.
func TestCompactionIsolation_NoisyVsQuietKV(t *testing.T) {
	ctx := context.Background()
	cache := pebble.NewCache(128 << 20)
	defer cache.Unref()
	sched := pebblecompaction.New(4, 0)

	pool, err := Open(PoolConfig{
		Dir:                t.TempDir(),
		Class:              ClassKV,
		NumDBs:             1,
		Cache:              cache,
		Compactions:        sched,
		MemTableBytes:      8 << 20,
		DisableAutoReclaim: true,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, pool.Close()) }()

	db := pool.DBForGroup(1)

	quiet, err := db.CreatePartition(ctx, 1, 1, 1)
	require.NoError(t, err)
	defer func() { _ = quiet.Close() }()

	noisy, err := db.CreatePartition(ctx, 1, 2, 1)
	require.NoError(t, err)
	defer func() { _ = noisy.Close() }()

	const quietKeys = 2000
	quietVal := bytes.Repeat([]byte("q"), 256)
	require.NoError(t, quiet.Apply(func(w *PartitionWriter) error {
		for i := range quietKeys {
			if err := w.Set([]byte(fmt.Sprintf("quiet-%06d", i)), quietVal); err != nil {
				return err
			}
		}
		return nil
	}, PartitionMeta{AppliedPartitionSeq: 1, OwnershipEpoch: 1}, 1))
	require.NoError(t, db.FlushContext(ctx))

	stopChurn := make(chan struct{})
	var noisyOps atomic.Uint64
	var noisyWG sync.WaitGroup
	noisyWG.Add(1)
	go func() {
		defer noisyWG.Done()
		rng := rand.New(rand.NewSource(42))
		val := make([]byte, 1024)
		for i := range val {
			val[i] = byte(i * 13)
		}
		var seq uint64
		for {
			select {
			case <-stopChurn:
				return
			default:
			}
			seq++
			_ = noisy.Apply(func(w *PartitionWriter) error {
				for range 64 {
					k := fmt.Sprintf("noisy-%05d", rng.Intn(4096))
					if rng.Intn(3) == 0 {
						if err := w.Delete([]byte(k)); err != nil {
							return err
						}
					} else {
						val[0] = byte(seq)
						if err := w.Set([]byte(k), val); err != nil {
							return err
						}
					}
				}
				return nil
			}, PartitionMeta{AppliedPartitionSeq: seq, OwnershipEpoch: 1}, 0)
			noisyOps.Add(64)
			if seq%16 == 0 {
				_ = db.FlushContext(ctx)
			}
		}
	}()

	// Let noisy churn warm up briefly.
	time.Sleep(25 * time.Millisecond)

	const numReads = 2000
	latencies := make([]time.Duration, numReads)
	rng := rand.New(rand.NewSource(7))
	for i := range numReads {
		k := []byte(fmt.Sprintf("quiet-%06d", rng.Intn(quietKeys)))
		start := time.Now()
		v, ok, gerr := quiet.Get(k)
		latencies[i] = time.Since(start)
		require.NoError(t, gerr)
		require.True(t, ok)
		require.Len(t, v, len(quietVal))
	}

	close(stopChurn)
	noisyWG.Wait()

	slices.Sort(latencies)
	p50 := percentileDuration(latencies, 0.50)
	p95 := percentileDuration(latencies, 0.95)
	p99 := percentileDuration(latencies, 0.99)
	maxLat := latencies[len(latencies)-1]
	hs := pool.HealthStats()
	cs := pool.CompactionStats()

	t.Logf("NoisyVsQuietKV: quiet_reads=%d p50=%s p95=%s p99=%s max=%s noisy_ops=%d kv_l0_files=%d kv_l0_stalls=%d kv_write_stalls=%d",
		numReads, p50, p95, p99, maxLat, noisyOps.Load(), cs.L0Files, hs.L0StallCount, hs.WriteStallCount)
	require.Equal(t, uint64(0), hs.CompactionErrors)
	require.Equal(t, uint64(0), hs.FlushErrors)
}

// TestCompactionIsolation_QueueChurnVsKVForeground runs heavy random 16-byte
// hash churn inside pebblepool-queue concurrently with foreground KV Get/Put in
// pebblepool-kv sharing one *pebble.Cache and one *pebblecompaction.Scheduler,
// asserting 0 L0 write stalls in pebblepool-kv.
func TestCompactionIsolation_QueueChurnVsKVForeground(t *testing.T) {
	ctx := context.Background()
	cache := pebble.NewCache(128 << 20)
	defer cache.Unref()
	sched := pebblecompaction.New(4, 0)

	kvPool, err := Open(PoolConfig{
		Dir:                t.TempDir(),
		Class:              ClassKV,
		NumDBs:             1,
		Cache:              cache,
		Compactions:        sched,
		MemTableBytes:      16 << 20,
		DisableAutoReclaim: true,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, kvPool.Close()) }()

	queuePool, err := Open(PoolConfig{
		Dir:                t.TempDir(),
		Class:              ClassQueue,
		NumDBs:             1,
		Cache:              cache,
		Compactions:        sched,
		MemTableBytes:      4 << 20,
		DisableAutoReclaim: true,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, queuePool.Close()) }()

	kvDB := kvPool.DBForGroup(1)
	qDB := queuePool.DBForGroup(1)

	kvHandle, err := kvDB.CreatePartition(ctx, 1, 1, 1)
	require.NoError(t, err)
	defer func() { _ = kvHandle.Close() }()

	qHandle, err := qDB.CreatePartition(ctx, 1, 100, 1)
	require.NoError(t, err)
	defer func() { _ = qHandle.Close() }()

	// Seed KV partition with initial dataset and flush.
	const kvKeySpace = 1000
	kvSeedVal := bytes.Repeat([]byte("k"), 512)
	require.NoError(t, kvHandle.Apply(func(w *PartitionWriter) error {
		for i := range kvKeySpace {
			if err := w.Set([]byte(fmt.Sprintf("kv-%06d", i)), kvSeedVal); err != nil {
				return err
			}
		}
		return nil
	}, PartitionMeta{AppliedPartitionSeq: 1, OwnershipEpoch: 1}, 1))
	require.NoError(t, kvDB.FlushContext(ctx))

	// Hammer pebblepool-queue with heavy random 16-byte hash 'i' keys and deletes.
	stopQueue := make(chan struct{})
	var queueOps atomic.Uint64
	var queueFlushes atomic.Uint64
	var qWG sync.WaitGroup
	qWG.Add(1)
	go func() {
		defer qWG.Done()
		rng := rand.New(rand.NewSource(99))
		val := make([]byte, 96)
		var seq uint64
		var keyBuf [25]byte
		keyBuf[0] = 'i'
		for {
			select {
			case <-stopQueue:
				return
			default:
			}
			seq++
			_ = qHandle.Apply(func(w *PartitionWriter) error {
				for range 256 {
					binary.BigEndian.PutUint64(keyBuf[1:9], rng.Uint64())
					binary.BigEndian.PutUint64(keyBuf[9:17], rng.Uint64())
					binary.BigEndian.PutUint64(keyBuf[17:25], ^seq)
					if err := w.Set(keyBuf[:], val); err != nil {
						return err
					}
				}
				return nil
			}, PartitionMeta{AppliedPartitionSeq: seq, OwnershipEpoch: 1}, seq)
			queueOps.Add(256)
			if seq%24 == 0 {
				if err := qDB.FlushContext(ctx); err == nil {
					queueFlushes.Add(1)
				}
			}
		}
	}()

	// Wait until queue churn has triggered at least one flush/compaction wave.
	require.Eventually(t, func() bool {
		return queueFlushes.Load() >= 2
	}, 5*time.Second, 10*time.Millisecond)

	// Run foreground KV Put + Get workload concurrently with queue churn.
	const fgOps = 1000
	getLat := make([]time.Duration, fgOps)
	putLat := make([]time.Duration, fgOps)
	fgRng := rand.New(rand.NewSource(123))
	fgVal := bytes.Repeat([]byte("v"), 512)
	for i := range fgOps {
		k := []byte(fmt.Sprintf("kv-%06d", fgRng.Intn(kvKeySpace)))
		pStart := time.Now()
		err := kvHandle.Apply(func(w *PartitionWriter) error {
			return w.Set(k, fgVal)
		}, PartitionMeta{AppliedPartitionSeq: uint64(i + 2), OwnershipEpoch: 1}, uint64(i+2))
		putLat[i] = time.Since(pStart)
		require.NoError(t, err)

		gStart := time.Now()
		got, ok, gerr := kvHandle.Get(k)
		getLat[i] = time.Since(gStart)
		require.NoError(t, gerr)
		require.True(t, ok)
		require.Len(t, got, len(fgVal))
	}

	close(stopQueue)
	qWG.Wait()

	slices.Sort(getLat)
	slices.Sort(putLat)
	kvHealth := kvPool.HealthStats()
	kvComp := kvPool.CompactionStats()
	qHealth := queuePool.HealthStats()
	qComp := queuePool.CompactionStats()

	t.Logf("QueueChurnVsKVForeground: kv_get_p50=%s kv_get_p99=%s kv_put_p50=%s kv_put_p99=%s kv_l0_stalls=%d kv_write_stalls=%d kv_l0_files=%d | queue_ops=%d queue_flushes=%d queue_l0_files=%d queue_write_stalls=%d",
		percentileDuration(getLat, 0.50),
		percentileDuration(getLat, 0.99),
		percentileDuration(putLat, 0.50),
		percentileDuration(putLat, 0.99),
		kvHealth.L0StallCount,
		kvHealth.WriteStallCount,
		kvComp.L0Files,
		queueOps.Load(),
		queueFlushes.Load(),
		qComp.L0Files,
		qHealth.WriteStallCount,
	)

	// Critical workload-class isolation invariant: 0 L0 write stalls in pebblepool-kv.
	require.Equal(t, uint64(0), kvHealth.L0StallCount, "expected 0 L0 write stalls in pebblepool-kv under heavy queue churn")
	require.Equal(t, uint64(0), kvHealth.WriteStallCount, "expected 0 write stalls in pebblepool-kv under heavy queue churn")
	require.Equal(t, uint64(0), kvHealth.CompactionErrors)
	require.Equal(t, uint64(0), kvHealth.FlushErrors)
}

// TestCompactionIsolation_LogicalHideVsPhysicalReclaim measures logical hide
// latency vs physical DeleteRange (+ Compact) reclaim time on a multi-MiB
// partition and verifies separate metric reporting.
func TestCompactionIsolation_LogicalHideVsPhysicalReclaim(t *testing.T) {
	ctx := context.Background()
	cache := pebble.NewCache(64 << 20)
	defer cache.Unref()

	pool, err := Open(PoolConfig{
		Dir:                t.TempDir(),
		Class:              ClassKV,
		NumDBs:             1,
		Cache:              cache,
		MemTableBytes:      16 << 20,
		DisableAutoReclaim: true,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, pool.Close()) }()

	db := pool.DBForGroup(1)
	h, err := db.CreatePartition(ctx, 1, 500, 1)
	require.NoError(t, err)
	oldInc := h.Incarnation()

	// Write ~16 MiB (4000 keys * 4 KiB) and flush + compact to L6.
	const numKeys = 4000
	val := make([]byte, 4096)
	rng := rand.New(rand.NewSource(777))
	_, _ = rng.Read(val)

	for batch := range 8 {
		require.NoError(t, h.Apply(func(w *PartitionWriter) error {
			for i := range numKeys / 8 {
				idx := batch*(numKeys/8) + i
				if err := w.Set([]byte(fmt.Sprintf("reclaim-key-%06d", idx)), val); err != nil {
					return err
				}
			}
			return nil
		}, PartitionMeta{AppliedPartitionSeq: uint64(batch + 1), OwnershipEpoch: 1}, uint64(batch+1)))
	}
	require.NoError(t, db.FlushContext(ctx))
	lo, err := DataLowerBound(500, oldInc)
	require.NoError(t, err)
	hi, err := DataUpperBound(500, oldInc)
	require.NoError(t, err)
	require.NoError(t, db.pebble.Compact(ctx, lo, hi, false))

	// Measure logical hide latency.
	hideStart := time.Now()
	require.NoError(t, h.HideAndScheduleReclaim(ctx))
	hideWall := time.Since(hideStart)
	require.NoError(t, h.Close())

	// Partition is immediately invisible.
	_, err = db.OpenPartition(1, 500)
	require.ErrorIs(t, err, ErrPartitionNotFound)

	// Measure physical reclaim (DeleteRange + Flush + Compact) latency.
	reclaimStart := time.Now()
	rs, err := db.RunReclaimOnce(ctx, true)
	reclaimWall := time.Since(reclaimStart)
	require.NoError(t, err)
	require.Equal(t, 1, rs.Reclaimed)
	require.Equal(t, 1, rs.Compacted)
	require.Equal(t, 0, countRawKeysInRange(t, db, lo, hi))

	rm := db.ReclaimMetrics()
	require.Equal(t, uint64(1), rm.LogicalHides)
	require.Equal(t, uint64(1), rm.PhysicalReclaims)
	require.Equal(t, int64(0), rm.PendingReclaims)

	t.Logf("LogicalHideVsPhysicalReclaim (16 MiB partition): logical_hide=%s (metric=%s) | physical_reclaim_with_compact=%s (metric=%s)",
		hideWall,
		time.Duration(rm.LastLogicalHideNS),
		reclaimWall,
		time.Duration(rm.LastPhysicalReclaimNS),
	)
}

func BenchmarkNoisyVsQuietKVGet(b *testing.B) {
	ctx := context.Background()
	cache := pebble.NewCache(128 << 20)
	defer cache.Unref()
	sched := pebblecompaction.New(4, 0)

	pool, err := Open(PoolConfig{
		Dir:                b.TempDir(),
		Class:              ClassKV,
		NumDBs:             1,
		Cache:              cache,
		Compactions:        sched,
		MemTableBytes:      8 << 20,
		DisableAutoReclaim: true,
	})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = pool.Close() }()

	db := pool.DBForGroup(1)
	quiet, err := db.CreatePartition(ctx, 1, 1, 1)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = quiet.Close() }()
	noisy, err := db.CreatePartition(ctx, 1, 2, 1)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = noisy.Close() }()

	const quietKeys = 2000
	quietVal := bytes.Repeat([]byte("q"), 256)
	if err := quiet.Apply(func(w *PartitionWriter) error {
		for i := range quietKeys {
			if err := w.Set([]byte(fmt.Sprintf("quiet-%06d", i)), quietVal); err != nil {
				return err
			}
		}
		return nil
	}, PartitionMeta{AppliedPartitionSeq: 1, OwnershipEpoch: 1}, 1); err != nil {
		b.Fatal(err)
	}
	if err := db.FlushContext(ctx); err != nil {
		b.Fatal(err)
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		rng := rand.New(rand.NewSource(42))
		val := make([]byte, 1024)
		var seq uint64
		for {
			select {
			case <-stop:
				return
			default:
			}
			seq++
			_ = noisy.Apply(func(w *PartitionWriter) error {
				for range 32 {
					k := fmt.Sprintf("noisy-%05d", rng.Intn(4096))
					_ = w.Set([]byte(k), val)
				}
				return nil
			}, PartitionMeta{AppliedPartitionSeq: seq, OwnershipEpoch: 1}, 0)
		}
	}()
	defer func() {
		close(stop)
		wg.Wait()
	}()

	keys := make([][]byte, quietKeys)
	for i := range quietKeys {
		keys[i] = []byte(fmt.Sprintf("quiet-%06d", i))
	}

	b.ResetTimer()
	for i := range b.N {
		v, ok, err := quiet.Get(keys[i%quietKeys])
		if err != nil || !ok || len(v) != len(quietVal) {
			b.Fatalf("quiet.Get failed: ok=%v err=%v", ok, err)
		}
	}
	b.StopTimer()
}

func BenchmarkQueueChurnVsKVForeground(b *testing.B) {
	ctx := context.Background()
	cache := pebble.NewCache(128 << 20)
	defer cache.Unref()
	sched := pebblecompaction.New(4, 0)

	kvPool, err := Open(PoolConfig{
		Dir:                b.TempDir(),
		Class:              ClassKV,
		NumDBs:             1,
		Cache:              cache,
		Compactions:        sched,
		MemTableBytes:      16 << 20,
		DisableAutoReclaim: true,
	})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = kvPool.Close() }()

	qPool, err := Open(PoolConfig{
		Dir:                b.TempDir(),
		Class:              ClassQueue,
		NumDBs:             1,
		Cache:              cache,
		Compactions:        sched,
		MemTableBytes:      4 << 20,
		DisableAutoReclaim: true,
	})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = qPool.Close() }()

	kvH, err := kvPool.CreatePartition(ctx, 1, 1, 1)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = kvH.Close() }()
	qH, err := qPool.CreatePartition(ctx, 1, 2, 1)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = qH.Close() }()

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		rng := rand.New(rand.NewSource(99))
		val := make([]byte, 96)
		var keyBuf [25]byte
		keyBuf[0] = 'i'
		var seq uint64
		for {
			select {
			case <-stop:
				return
			default:
			}
			seq++
			_ = qH.Apply(func(w *PartitionWriter) error {
				for range 128 {
					binary.BigEndian.PutUint64(keyBuf[1:9], rng.Uint64())
					binary.BigEndian.PutUint64(keyBuf[9:17], rng.Uint64())
					binary.BigEndian.PutUint64(keyBuf[17:25], ^seq)
					_ = w.Set(keyBuf[:], val)
				}
				return nil
			}, PartitionMeta{AppliedPartitionSeq: seq, OwnershipEpoch: 1}, seq)
		}
	}()
	defer func() {
		close(stop)
		wg.Wait()
	}()

	kvVal := bytes.Repeat([]byte("v"), 512)
	b.ResetTimer()
	for i := range b.N {
		k := []byte(fmt.Sprintf("fg-%06d", i%1024))
		if err := kvH.Apply(func(w *PartitionWriter) error {
			return w.Set(k, kvVal)
		}, PartitionMeta{AppliedPartitionSeq: uint64(i + 1), OwnershipEpoch: 1}, uint64(i+1)); err != nil {
			b.Fatal(err)
		}
		if _, ok, err := kvH.Get(k); err != nil || !ok {
			b.Fatalf("kvH.Get failed: ok=%v err=%v", ok, err)
		}
	}
	b.StopTimer()
	hs := kvPool.HealthStats()
	b.ReportMetric(float64(hs.L0StallCount), "kv_l0_stalls")
}

func BenchmarkLogicalHideVsPhysicalReclaim(b *testing.B) {
	ctx := context.Background()
	cache := pebble.NewCache(64 << 20)
	defer cache.Unref()

	pool, err := Open(PoolConfig{
		Dir:                b.TempDir(),
		Class:              ClassKV,
		NumDBs:             1,
		Cache:              cache,
		MemTableBytes:      16 << 20,
		DisableAutoReclaim: true,
	})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = pool.Close() }()

	db := pool.DBForGroup(1)
	val := bytes.Repeat([]byte("x"), 2048)

	var totalHideNS, totalReclaimNS int64
	b.ResetTimer()
	for i := range b.N {
		b.StopTimer()
		pid := partition.PartitionID(i + 1)
		h, err := db.CreatePartition(ctx, 1, pid, 1)
		if err != nil {
			b.Fatal(err)
		}
		if err := h.Apply(func(w *PartitionWriter) error {
			for k := range 512 {
				if err := w.Set([]byte(fmt.Sprintf("k-%05d", k)), val); err != nil {
					return err
				}
			}
			return nil
		}, PartitionMeta{AppliedPartitionSeq: 1, OwnershipEpoch: 1}, 1); err != nil {
			b.Fatal(err)
		}
		if err := db.FlushContext(ctx); err != nil {
			b.Fatal(err)
		}

		b.StartTimer()
		hStart := time.Now()
		if err := h.HideAndScheduleReclaim(ctx); err != nil {
			b.Fatal(err)
		}
		totalHideNS += time.Since(hStart).Nanoseconds()
		_ = h.Close()

		rStart := time.Now()
		if _, err := db.RunReclaimOnce(ctx, true); err != nil {
			b.Fatal(err)
		}
		totalReclaimNS += time.Since(rStart).Nanoseconds()
	}
	b.StopTimer()
	if b.N > 0 {
		b.ReportMetric(float64(totalHideNS)/float64(b.N)/1e6, "hide_ms/op")
		b.ReportMetric(float64(totalReclaimNS)/float64(b.N)/1e6, "reclaim_ms/op")
	}
}

// TestWriteIsolation_NoisyVsQuietKV verifies P2-23: measures quiet-partition
// Apply p50/p95/p99 write latency while a sibling noisy partition inside the
// same pebblepool-kv DB performs heavy overwrite and delete churn.
func TestWriteIsolation_NoisyVsQuietKV(t *testing.T) {
	ctx := context.Background()
	cache := pebble.NewCache(128 << 20)
	defer cache.Unref()
	sched := pebblecompaction.New(4, 0)

	pool, err := Open(PoolConfig{
		Dir:                t.TempDir(),
		Class:              ClassKV,
		NumDBs:             1,
		Cache:              cache,
		Compactions:        sched,
		MemTableBytes:      8 << 20,
		DisableAutoReclaim: true,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, pool.Close()) }()

	db := pool.DBForGroup(1)

	quiet, err := db.CreatePartition(ctx, 1, 1, 1)
	require.NoError(t, err)
	defer func() { _ = quiet.Close() }()

	noisy, err := db.CreatePartition(ctx, 1, 2, 1)
	require.NoError(t, err)
	defer func() { _ = noisy.Close() }()

	stopChurn := make(chan struct{})
	var noisyOps atomic.Uint64
	var noisyWG sync.WaitGroup
	noisyWG.Add(1)
	go func() {
		defer noisyWG.Done()
		rng := rand.New(rand.NewSource(42))
		val := make([]byte, 1024)
		for i := range val {
			val[i] = byte(i * 17)
		}
		var seq uint64
		for {
			select {
			case <-stopChurn:
				return
			default:
			}
			seq++
			_ = noisy.Apply(func(w *PartitionWriter) error {
				for range 64 {
					k := fmt.Sprintf("noisy-%05d", rng.Intn(4096))
					if rng.Intn(3) == 0 {
						if err := w.Delete([]byte(k)); err != nil {
							return err
						}
					} else {
						val[0] = byte(seq)
						if err := w.Set([]byte(k), val); err != nil {
							return err
						}
					}
				}
				return nil
			}, PartitionMeta{AppliedPartitionSeq: seq, OwnershipEpoch: 1}, 0)
			noisyOps.Add(64)
			if seq%16 == 0 {
				_ = db.FlushContext(ctx)
			}
		}
	}()

	// Warm up noisy churn briefly.
	time.Sleep(25 * time.Millisecond)

	const numWrites = 2000
	latencies := make([]time.Duration, numWrites)
	quietVal := bytes.Repeat([]byte("w"), 256)
	for i := range numWrites {
		k := []byte(fmt.Sprintf("quiet-w-%06d", i))
		start := time.Now()
		err := quiet.Apply(func(w *PartitionWriter) error {
			return w.Set(k, quietVal)
		}, PartitionMeta{AppliedPartitionSeq: uint64(i + 1), OwnershipEpoch: 1}, 0)
		latencies[i] = time.Since(start)
		require.NoError(t, err)
	}

	close(stopChurn)
	noisyWG.Wait()

	slices.Sort(latencies)
	p50 := percentileDuration(latencies, 0.50)
	p95 := percentileDuration(latencies, 0.95)
	p99 := percentileDuration(latencies, 0.99)
	maxLat := latencies[len(latencies)-1]
	hs := pool.HealthStats()
	cs := pool.CompactionStats()

	t.Logf("WriteIsolation_NoisyVsQuietKV: quiet_writes=%d p50=%s p95=%s p99=%s max=%s noisy_ops=%d kv_l0_files=%d kv_l0_stalls=%d kv_write_stalls=%d",
		numWrites, p50, p95, p99, maxLat, noisyOps.Load(), cs.L0Files, hs.L0StallCount, hs.WriteStallCount)
	require.Equal(t, uint64(0), hs.CompactionErrors)
	require.Equal(t, uint64(0), hs.FlushErrors)

	// Verify final quiet write persisted intact.
	got, ok, err := quiet.Get([]byte(fmt.Sprintf("quiet-w-%06d", numWrites-1)))
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, quietVal, got)
}

func BenchmarkNoisyVsQuietKVWrite(b *testing.B) {
	ctx := context.Background()
	cache := pebble.NewCache(128 << 20)
	defer cache.Unref()
	sched := pebblecompaction.New(4, 0)

	pool, err := Open(PoolConfig{
		Dir:                b.TempDir(),
		Class:              ClassKV,
		NumDBs:             1,
		Cache:              cache,
		Compactions:        sched,
		MemTableBytes:      8 << 20,
		DisableAutoReclaim: true,
	})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = pool.Close() }()

	db := pool.DBForGroup(1)
	quiet, err := db.CreatePartition(ctx, 1, 1, 1)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = quiet.Close() }()
	noisy, err := db.CreatePartition(ctx, 1, 2, 1)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = noisy.Close() }()

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		rng := rand.New(rand.NewSource(42))
		val := make([]byte, 1024)
		var seq uint64
		for {
			select {
			case <-stop:
				return
			default:
			}
			seq++
			_ = noisy.Apply(func(w *PartitionWriter) error {
				for range 32 {
					k := fmt.Sprintf("noisy-%05d", rng.Intn(4096))
					_ = w.Set([]byte(k), val)
				}
				return nil
			}, PartitionMeta{AppliedPartitionSeq: seq, OwnershipEpoch: 1}, 0)
		}
	}()
	defer func() {
		close(stop)
		wg.Wait()
	}()

	const keySpace = 2000
	keys := make([][]byte, keySpace)
	for i := range keySpace {
		keys[i] = []byte(fmt.Sprintf("quiet-w-%06d", i))
	}
	quietVal := bytes.Repeat([]byte("w"), 256)

	b.ResetTimer()
	for i := range b.N {
		if err := quiet.Apply(func(w *PartitionWriter) error {
			return w.Set(keys[i%keySpace], quietVal)
		}, PartitionMeta{AppliedPartitionSeq: uint64(i + 1), OwnershipEpoch: 1}, 0); err != nil {
			b.Fatalf("quiet.Apply failed: %v", err)
		}
	}
	b.StopTimer()
}
