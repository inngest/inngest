package cluster

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"hash/crc32"
	"io"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

var benchCRC32CTable = crc32.MakeTable(crc32.Castagnoli)

func fillIncompressible(rng *rand.Rand, dst []byte) {
	i := 0
	for ; i+8 <= len(dst); i += 8 {
		binary.LittleEndian.PutUint64(dst[i:i+8], rng.Uint64())
	}
	if i < len(dst) {
		var tail [8]byte
		binary.LittleEndian.PutUint64(tail[:], rng.Uint64())
		copy(dst[i:], tail[:len(dst)-i])
	}
}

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

// runForegroundP99DuringSnapshotSend measures real foreground write latency
// (p50, p99, max in microseconds) while another goroutine executes the real
// PinSnapshotWithHandle + full ReadSnapshotChunkForPin transfer loop
// (including CRC32C verification on every file) and unpin.
func runForegroundP99DuringSnapshotSend(
	b *testing.B,
	fss FileSnapshotStore,
	minSnapLSN uint64,
	minSnapBytes int64,
	doForegroundWrite func(ctx context.Context, seq uint64) error,
) {
	b.Helper()
	ctx := context.Background()
	chunkBuf := make([]byte, DefaultCatchupChunkBytes)

	var (
		allLatencies []time.Duration
		totalSendDur time.Duration
		lastSnapSize int64
		seq          atomic.Uint64
	)

	b.ResetTimer()
	for iter := 0; iter < b.N; iter++ {
		const numWriters = 4
		var (
			stopWriter atomic.Bool
			recording  atomic.Bool
			readyCount atomic.Int32
			readyCh    = make(chan struct{})
			readyOnce  sync.Once
			errMu      sync.Mutex
			writerErr  error
			latMu      sync.Mutex
			iterLats   = make([]time.Duration, 0, 8192)
			wg         sync.WaitGroup
		)

		for range numWriters {
			wg.Add(1)
			go func() {
				defer wg.Done()
				const warmupOps = 8
				doneWarmup := 0
				signaledReady := false
				localLats := make([]time.Duration, 0, 2048)
				for !stopWriter.Load() {
					opSeq := seq.Add(1)
					t0 := time.Now()
					err := doForegroundWrite(ctx, opSeq)
					d := time.Since(t0)
					if err != nil {
						errMu.Lock()
						if writerErr == nil {
							writerErr = err
						}
						errMu.Unlock()
						readyOnce.Do(func() { close(readyCh) })
						return
					}
					if recording.Load() {
						localLats = append(localLats, d)
					}
					doneWarmup++
					if !signaledReady && doneWarmup >= warmupOps {
						signaledReady = true
						if readyCount.Add(1) >= numWriters {
							readyOnce.Do(func() { close(readyCh) })
						}
					}
				}
				latMu.Lock()
				iterLats = append(iterLats, localLats...)
				latMu.Unlock()
			}()
		}

		<-readyCh
		recording.Store(true)

		sendStart := time.Now()
		pinID, _, files, unpin, err := fss.PinSnapshotWithHandle(minSnapLSN)
		require.NoError(b, err)

		var snapBytes int64
		for _, f := range files {
			snapBytes += f.Size
			if f.Size == 0 {
				continue
			}
			h := crc32.New(benchCRC32CTable)
			var off int64
			for off < f.Size {
				n, rErr := fss.ReadSnapshotChunkForPin(pinID, f.Family, f.Name, off, chunkBuf)
				if n > 0 {
					_, _ = h.Write(chunkBuf[:n])
					off += int64(n)
				}
				if rErr == io.EOF {
					break
				}
				require.NoError(b, rErr)
				if n == 0 {
					break
				}
			}
			require.Equal(b, f.Size, off, "short read on snapshot file %q", f.Name)
			require.Equal(b, f.Checksum, h.Sum32(), "CRC32C mismatch on snapshot file %q", f.Name)
		}
		unpin()
		sendDur := time.Since(sendStart)

		recording.Store(false)
		stopWriter.Store(true)
		wg.Wait()
		require.NoError(b, writerErr)

		require.GreaterOrEqual(b, snapBytes, minSnapBytes,
			"benchmark snapshot size %d bytes must be >= %d bytes", snapBytes, minSnapBytes)
		require.NotEmpty(b, iterLats, "expected concurrent foreground writes during snapshot send")

		allLatencies = append(allLatencies, iterLats...)
		totalSendDur += sendDur
		lastSnapSize = snapBytes
	}
	b.StopTimer()

	slices.Sort(allLatencies)
	p50 := percentileDuration(allLatencies, 0.50)
	p99 := percentileDuration(allLatencies, 0.99)
	maxLat := allLatencies[len(allLatencies)-1]
	avgSendMS := float64(totalSendDur.Nanoseconds()) / float64(b.N) / 1e6

	b.ReportMetric(float64(p50.Nanoseconds())/1000.0, "fg-p50-us")
	b.ReportMetric(float64(p99.Nanoseconds())/1000.0, "fg-p99-us")
	b.ReportMetric(float64(maxLat.Nanoseconds())/1000.0, "fg-max-us")
	b.ReportMetric(avgSendMS, "send-ms")
	b.ReportMetric(float64(lastSnapSize)/(1<<20), "snap-mib")
	b.ReportMetric(float64(len(allLatencies))/float64(b.N), "fg-ops")
}

// BenchmarkForegroundP99DuringSnapshotSend measures real foreground
// write p50/p99/max latency during a real multi-MiB PinSnapshotWithHandle +
// ReadSnapshotChunkForPin snapshot transfer across KV_Pebble, Queue, and
// Idem_Pebble on real OS storage.
func BenchmarkForegroundP99DuringSnapshotSend(b *testing.B) {
	const minSnapBytes = 16 << 20 // 16 MiB minimum real snapshot size on disk

	b.Run("KV_Pebble", func(b *testing.B) {
		ctx := context.Background()
		dir := b.TempDir()
		clk := sys.NewRealClock()

		walFS, err := sys.NewOSFileStore(filepath.Join(dir, "wal"))
		require.NoError(b, err)
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithWALDelay(2*time.Millisecond))
		require.NoError(b, err)
		coord := wal.NewNodeWALCoordinator(w, clk)
		defer func() { _ = coord.Close() }()

		const shardID uint32 = 7101
		pool, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:           filepath.Join(dir, "kv-pebble"),
			FS:            vfs.Default,
			Class:         pebblepool.ClassKV,
			NumDBs:        1,
			MemTableBytes: 2 << 20,
			Clock:         clk,
		})
		require.NoError(b, err)
		defer func() { _ = pool.Close() }()

		kvs, err := OpenKVGroup(KVGroupConfig{
			GroupID:          shardID,
			Clock:            clk,
			WAL:              w,
			WALCoord:         coord,
			PebbleDB:         pool.DBForGroup(shardID),
			PebbleFS:         vfs.Default,
			SnapshotDir:      filepath.Join(dir, "kv-snap"),
			DeferEngineApply: false,
		})
		require.NoError(b, err)
		defer func() { _ = kvs.Close() }()

		// Populate ~24 MiB of incompressible KV values on disk.
		rng := rand.New(rand.NewPCG(7101, 1))
		valBuf := make([]byte, 16<<10)
		var tenant [32]byte
		tenant[0] = 0x42
		for i := range 1536 {
			fillIncompressible(rng, valBuf)
			k, kErr := kvstore.NewKey(tenant, kvstore.KindValue, "bench", fmt.Sprintf("seed-%06d", i))
			require.NoError(b, kErr)
			_, sErr := kvs.Table().Set(ctx, kvstore.SetReq{
				Key:   k,
				Value: valBuf,
				TTL:   time.Hour,
			})
			require.NoError(b, sErr)
		}

		_, snapLSN, _, _ := kvs.WALState()
		require.NoError(b, kvs.FlushForSnapshot(ctx, snapLSN, 0))

		fgVal := make([]byte, 512)
		fillIncompressible(rng, fgVal)
		runForegroundP99DuringSnapshotSend(b, kvs, snapLSN, minSnapBytes, func(ctx context.Context, seq uint64) error {
			k, kErr := kvstore.NewKey(tenant, kvstore.KindValue, "fg", fmt.Sprintf("w-%08d", seq))
			if kErr != nil {
				return kErr
			}
			_, err := kvs.Table().Set(ctx, kvstore.SetReq{
				Key:   k,
				Value: fgVal,
				TTL:   time.Hour,
			})
			return err
		})
	})

	b.Run("Queue", func(b *testing.B) {
		ctx := context.Background()
		dir := b.TempDir()
		clk := sys.NewRealClock()

		walFS, err := sys.NewOSFileStore(filepath.Join(dir, "wal"))
		require.NoError(b, err)
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithWALDelay(2*time.Millisecond))
		require.NoError(b, err)
		coord := wal.NewNodeWALCoordinator(w, clk)
		defer func() { _ = coord.Close() }()

		pool, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:               filepath.Join(dir, "q-pool"),
			FS:                vfs.Default,
			NumDBs:            1,
			Class:             pebblepool.ClassQueue,
			MemTableBytes: 2 << 20,
		})
		require.NoError(b, err)
		defer func() { _ = pool.Close() }()

		const shardID uint32 = 7102
		const partID partition.PartitionID = 1
		const epoch partition.OwnershipEpoch = 1
		qs, err := OpenQueueGroup(QueueGroupConfig{
			GroupID:          shardID,
			Clock:            clk,
			WAL:              w,
			WALCoord:         coord,
			PebbleDB:         pool.DBForGroup(shardID),
			PebbleFS:         vfs.Default,
			SnapshotDir:      filepath.Join(dir, "pebble-snap"),
			DeferEngineApply: false,
			ColdLogFSFactory: func(pid partition.PartitionID) (sys.FileStore, error) {
				return sys.NewOSFileStore(filepath.Join(dir, "q-cold", fmt.Sprintf("part-%d", pid)))
			},
		})
		require.NoError(b, err)
		defer func() { _ = qs.Close() }()
		require.NoError(b, syncTestDefaultQueuePartition(qs))
		qs.Unfence(1)

		var scope stqueue.ScopePath
		scope.L1[0] = 7
		ptr := stqueue.PointerKey{Scope: scope, BucketID: 1, KeyHash: 1}
		var gid [16]byte
		gid[15] = 1
		nowMS := clk.NowMS()

		// populate ~24 MiB of incompressible queue items across 6 flush batches so
		// items spill cleanly into real coldlog segments + Pebble SSTs.
		rng := rand.New(rand.NewPCG(7102, 2))
		payload := make([]byte, 16<<10)
		for i := range 1536 {
			fillIncompressible(rng, payload)
			_, eErr := qs.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
				Pointer: ptr,
				GroupID: gid,
				ItemID:  []byte(fmt.Sprintf("seed-%06d", i)),
				AtMS:    nowMS + 3_600_000 + int64(i),
				Payload: payload,
			})
			require.NoError(b, eErr)
			if (i+1)%256 == 0 {
				_, curLSN, _, _ := qs.WALState()
				require.NoError(b, qs.FlushForSnapshot(ctx, curLSN, 0))
			}
		}

		_, snapLSN, _, _ := qs.WALState()
		require.NoError(b, qs.FlushForSnapshot(ctx, snapLSN, 0))

		fgPayload := make([]byte, 512)
		fillIncompressible(rng, fgPayload)
		runForegroundP99DuringSnapshotSend(b, qs, snapLSN, minSnapBytes, func(ctx context.Context, seq uint64) error {
			_, err := qs.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
				Pointer: ptr,
				GroupID: gid,
				ItemID:  []byte(fmt.Sprintf("fg-%08d", seq)),
				AtMS:    nowMS + 3_600_000 + int64(seq),
				Payload: fgPayload,
			})
			return err
		})
	})

	b.Run("Idem_Pebble", func(b *testing.B) {
		ctx := context.Background()
		dir := b.TempDir()
		clk := sys.NewRealClock()

		walFS, err := sys.NewOSFileStore(filepath.Join(dir, "wal"))
		require.NoError(b, err)
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithWALDelay(2*time.Millisecond))
		require.NoError(b, err)
		coord := wal.NewNodeWALCoordinator(w, clk)
		defer func() { _ = coord.Close() }()

		const shardID uint32 = 7103
		idem, err := NewIdemStore(IdemStoreConfig{
			ShardID:                   shardID,
			Clock:                     clk,
			WAL:                       w,
			WALCoord:                  coord,
			DefaultTTL:                time.Hour,
			PebbleDir:                 filepath.Join(dir, "idem-pebble"),
			PebbleFS:                  vfs.Default,
			PebbleOverlayMaxItems:     1024,
			PebbleHardOverlayMaxItems: 8192,
		})
		require.NoError(b, err)
		defer func() { _ = idem.Close() }()

		// Populate ~20 MiB of incompressible idempotency keys (5120 × 4 KiB hex keys).
		rng := rand.New(rand.NewPCG(7103, 3))
		rawKey := make([]byte, 2048)
		hexKey := make([]byte, 4096)
		for i := range 5120 {
			fillIncompressible(rng, rawKey)
			hex.Encode(hexKey, rawKey)
			var runID ulid.ULID
			binary.BigEndian.PutUint64(runID[:8], uint64(i+1))
			runID[15] = 1
			_, _, cErr := idem.Claim(ctx, "acct-bench", string(hexKey), runID, time.Hour)
			require.NoError(b, cErr)
		}

		_, snapLSN, _, _ := idem.WALState()
		fss := idem.FileSnapshotStore()
		require.NoError(b, fss.FlushForSnapshot(ctx, snapLSN, 0))

		runForegroundP99DuringSnapshotSend(b, fss, snapLSN, minSnapBytes, func(ctx context.Context, seq uint64) error {
			var runID ulid.ULID
			binary.BigEndian.PutUint64(runID[:8], 1_000_000+seq)
			runID[15] = 2
			_, _, err := idem.Claim(ctx, "acct-fg", fmt.Sprintf("fg-key-%08d", seq), runID, time.Hour)
			return err
		})
	})
}
