package topk

import (
	"encoding/json"
	"fmt"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestHeavyHitterAccuracy(t *testing.T) {
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	tr := NewTracker(TrackerOptions{Now: t0})

	const (
		giantWriter = "tenant-giant-writer"
		hotReader   = "tenant-hot-reader"
		errTenant   = "tenant-overlay-errors"
	)

	// 100 background noisy tenants exceeding topKCapacity (64) to exercise
	// Space-Saving evictions across all sketches.
	for i := 0; i < 100; i++ {
		tenant := fmt.Sprintf("tenant-noise-%03d", i)
		for j := 0; j < 5; j++ {
			tr.Record(t0.Add(time.Duration(j)*time.Second), Event{
				Tenant:     tenant,
				Namespace:  "ns-noise",
				Key:        fmt.Sprintf("noise-key-%d-%d", i, j),
				ShardKind:  "kv",
				Op:         "kv_get",
				IsWrite:    false,
				ReadBytes:  128,
				WriteBytes: 0,
			})
			tr.Record(t0.Add(time.Duration(j)*time.Second), Event{
				Tenant:     tenant,
				Namespace:  "ns-noise",
				Key:        fmt.Sprintf("noise-wkey-%d-%d", i, j),
				ShardKind:  "kv",
				Op:         "kv_set",
				IsWrite:    true,
				WriteBytes: 256,
			})
		}
		if i < 70 {
			tr.Record(t0.Add(time.Second), Event{
				Tenant:    tenant,
				Namespace: "ns-noise",
				Key:       fmt.Sprintf("noise-err-%d", i),
				ShardKind: "kv",
				Op:        "kv_set",
				IsWrite:   true,
				IsError:   true,
				ErrReason: "timeout",
			})
		}
	}

	// 1 tenant doing 10 giant 8 MiB writes (80 MiB total, tiny op count).
	const eightMiB = 8 << 20
	for i := 0; i < 10; i++ {
		tr.Record(t0.Add(10*time.Second), Event{
			Tenant:     giantWriter,
			Namespace:  "blobs",
			Key:        fmt.Sprintf("blob-%d", i),
			ShardKind:  "kv",
			Op:         "kv_set",
			IsWrite:    true,
			WriteBytes: eightMiB,
		})
	}

	// 1 tenant doing 5,000 tiny 512B reads (dominates ops and read bytes).
	for i := 0; i < 5000; i++ {
		key := "super-hot-key"
		if i%5 != 0 {
			key = fmt.Sprintf("read-key-%d", i%50)
		}
		tr.Record(t0.Add(20*time.Second), Event{
			Tenant:    hotReader,
			Namespace: "cache",
			Key:       key,
			ShardKind: "kv",
			Op:        "kv_get",
			IsWrite:   false,
			ReadBytes: 512,
		})
	}

	// 1 tenant hitting overlay_full errors 250 times.
	for i := 0; i < 250; i++ {
		tr.Record(t0.Add(30*time.Second), Event{
			Tenant:     errTenant,
			Namespace:  "state",
			Key:        fmt.Sprintf("err-key-%d", i%10),
			ShardKind:  "kv",
			Op:         "kv_set",
			IsWrite:    true,
			IsError:    true,
			ErrReason:  "overlay_full",
			WriteBytes: 1024,
		})
	}

	snap := tr.Snapshot(t0.Add(60*time.Second), TopKOptions{TopN: 10})
	require.InDelta(t, 60.0, snap.WindowSeconds, 0.01)

	// Verify exact window totals.
	expectedOps := int64(100*10 + 70 + 10 + 5000 + 250)
	require.Equal(t, expectedOps, snap.TotalOps)
	require.Equal(t, snap.TotalOps, snap.TotalReads+snap.TotalWrites)
	require.Equal(t, int64(70+250), snap.TotalErrors)
	require.Equal(t, int64(eightMiB), snap.MaxPayloadBytes)
	require.InDelta(t, float64(expectedOps)/60.0, snap.EstRPS, 1e-6)

	// TopTenantsByWriteBytes #1 must be giantWriter even though hotReader has 500x more ops.
	require.NotEmpty(t, snap.TopTenantsByWriteBytes)
	topWB := snap.TopTenantsByWriteBytes[0]
	require.Equal(t, giantWriter, topWB.Tenant)
	require.Equal(t, "kv", topWB.ShardKind)
	require.Equal(t, int64(10*eightMiB), topWB.EstWriteBytes)
	require.Greater(t, topWB.EstWriteBytesError, int64(0))
	require.Equal(t, topWB.EstOps, topWB.EstReads+topWB.EstWrites)
	require.Equal(t, int64(eightMiB), topWB.MaxPayloadBytes)
	require.InDelta(t, float64(10*eightMiB)/60.0, topWB.EstWriteBytesPerSec, 1e-6)

	// TopTenantsByOps #1 must be hotReader.
	require.NotEmpty(t, snap.TopTenantsByOps)
	topOps := snap.TopTenantsByOps[0]
	require.Equal(t, hotReader, topOps.Tenant)
	require.Equal(t, int64(5000), topOps.EstOps)
	require.Greater(t, topOps.EstOpsError, int64(0))
	require.Equal(t, int64(5000), topOps.EstReads)
	require.Equal(t, topOps.EstOps, topOps.EstReads+topOps.EstWrites)
	require.InDelta(t, float64(topOps.EstOps)/60.0, topOps.EstRPS, 1e-6)

	// TopTenantsByReadBytes #1 must be hotReader.
	require.NotEmpty(t, snap.TopTenantsByReadBytes)
	topRB := snap.TopTenantsByReadBytes[0]
	require.Equal(t, hotReader, topRB.Tenant)
	require.Equal(t, int64(5000*512), topRB.EstReadBytes)
	require.Greater(t, topRB.EstReadBytesError, int64(0))
	require.Equal(t, topRB.EstOps, topRB.EstReads+topRB.EstWrites)

	// TopTenantsByErrors #1 must be errTenant with LastErrReason == "overlay_full".
	require.NotEmpty(t, snap.TopTenantsByErrors)
	topErr := snap.TopTenantsByErrors[0]
	require.Equal(t, errTenant, topErr.Tenant)
	require.Equal(t, int64(250), topErr.EstErrors)
	require.Greater(t, topErr.EstErrorsError, int64(0))
	require.Equal(t, "overlay_full", topErr.LastErrReason)
	require.InDelta(t, 250.0/60.0, topErr.EstErrorRPS, 1e-6)

	// TopHotKeys #1 must be super-hot-key (1000 hits vs 80 hits for other read keys).
	require.NotEmpty(t, snap.TopHotKeys)
	topKey := snap.TopHotKeys[0]
	require.Equal(t, hotReader, topKey.Tenant)
	require.Equal(t, "cache", topKey.Namespace)
	require.Equal(t, "super-hot-key", topKey.Key)
	require.Equal(t, int64(1000), topKey.EstOps)
	require.Greater(t, topKey.EstOpsError, int64(0))
	require.InDelta(t, 1000.0/60.0, topKey.EstRPS, 1e-6)

	// Verify JSON marshaling round-trips cleanly.
	raw, err := json.Marshal(snap)
	require.NoError(t, err)
	var decoded TopKSnapshot
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.Equal(t, snap.TotalOps, decoded.TotalOps)
	require.Equal(t, snap.TopTenantsByWriteBytes[0].Tenant, decoded.TopTenantsByWriteBytes[0].Tenant)
}

func TestWindowRotation(t *testing.T) {
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	tr := NewTracker(TrackerOptions{Window: DefaultWindow, Now: t0})

	// Window 1 (t=0..1m): tenantA active.
	for i := 0; i < 100; i++ {
		tr.Record(t0.Add(time.Duration(i)*100*time.Millisecond), Event{
			Tenant:     "tenant-A",
			Namespace:  "ns",
			Key:        fmt.Sprintf("kA-%d", i%10),
			ShardKind:  "kv",
			Op:         "kv_set",
			IsWrite:    true,
			WriteBytes: 4096,
		})
	}

	snap1 := tr.Snapshot(t0.Add(time.Minute), TopKOptions{TopN: 10})
	require.InDelta(t, 60.0, snap1.WindowSeconds, 0.01)
	require.Equal(t, int64(100), snap1.TotalOps)
	require.GreaterOrEqual(t, snap1.RollingUniqueKeys, uint64(9))
	require.Len(t, snap1.TopTenantsByOps, 1)
	require.Equal(t, "tenant-A", snap1.TopTenantsByOps[0].Tenant)

	// Advance past 5m boundary (t=5m30s): tenantA rotates into prev, cur is fresh.
	t1 := t0.Add(5*time.Minute + 30*time.Second)
	for i := 0; i < 60; i++ {
		tr.Record(t1, Event{
			Tenant:    "tenant-B",
			Namespace: "ns",
			Key:       fmt.Sprintf("kB-%d", i%10),
			ShardKind: "kv",
			Op:        "kv_get",
			ReadBytes: 2048,
		})
	}

	snap2 := tr.Snapshot(t1, TopKOptions{TopN: 10})
	// Effective window = 5m (prev) + 30s (cur) = 330s.
	require.InDelta(t, 330.0, snap2.WindowSeconds, 0.01)
	require.Equal(t, int64(160), snap2.TotalOps)
	seen := map[string]bool{}
	for _, e := range snap2.TopTenantsByOps {
		seen[e.Tenant] = true
	}
	require.True(t, seen["tenant-A"], "tenant-A from prev window should remain visible")
	require.True(t, seen["tenant-B"], "tenant-B from cur window should be visible")
	require.GreaterOrEqual(t, snap2.RollingUniqueKeys, uint64(18))

	// Advance another 5m (t=10m30s): tenantA ages out completely; tenantB rotates to prev.
	t2 := t1.Add(5 * time.Minute)
	snap3 := tr.Snapshot(t2, TopKOptions{TopN: 10})
	require.InDelta(t, 330.0, snap3.WindowSeconds, 0.01)
	require.Equal(t, int64(60), snap3.TotalOps)
	seen = map[string]bool{}
	for _, e := range snap3.TopTenantsByOps {
		seen[e.Tenant] = true
	}
	require.False(t, seen["tenant-A"], "tenant-A must age out after 2 windows")
	require.True(t, seen["tenant-B"], "tenant-B must remain in prev window")

	// Advance 12m (> 2 windows): both cur and prev reset completely.
	t3 := t2.Add(12 * time.Minute)
	snap4 := tr.Snapshot(t3, TopKOptions{TopN: 10})
	require.InDelta(t, 1.0, snap4.WindowSeconds, 0.01)
	require.Zero(t, snap4.TotalOps)
	require.Zero(t, snap4.RollingUniqueKeys)
	require.Empty(t, snap4.TopTenantsByOps)
	require.Empty(t, snap4.TopHotKeys)
}

func TestHLL12Accuracy(t *testing.T) {
	for _, n := range []int{10, 1_000, 10_000} {
		t.Run(fmt.Sprintf("n=%d", n), func(t *testing.T) {
			var h hll12
			for i := 0; i < n; i++ {
				h.add(splitmix64(uint64(i + 1)))
			}
			got := h.count()
			relErr := math.Abs(float64(got)-float64(n)) / float64(n)
			maxErr := 0.05
			if n == 10 {
				maxErr = 0.15
			}
			require.LessOrEqualf(t, relErr, maxErr, "n=%d got=%d relErr=%.4f", n, got, relErr)
		})
	}

	// Merge of two disjoint HLLs should approximate their union.
	var a, b hll12
	for i := 0; i < 2500; i++ {
		a.add(splitmix64(uint64(i + 1)))
	}
	for i := 2500; i < 5000; i++ {
		b.add(splitmix64(uint64(i + 1)))
	}
	a.mergeFrom(&b)
	got := a.count()
	relErr := math.Abs(float64(got)-5000.0) / 5000.0
	require.LessOrEqual(t, relErr, 0.05, "merged got=%d", got)

	// Tracker auto-hashing (KeyHash == 0) should also estimate cardinality accurately.
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	tr := NewTracker(TrackerOptions{Now: t0})
	for i := 0; i < 2000; i++ {
		tr.Record(t0, Event{
			Tenant:    "t1",
			Namespace: "ns",
			Key:       fmt.Sprintf("unique-key-%d", i),
			ShardKind: "kv",
			Op:        "kv_get",
		})
	}
	snap := tr.Snapshot(t0.Add(10*time.Second), TopKOptions{})
	relErr = math.Abs(float64(snap.RollingUniqueKeys)-2000.0) / 2000.0
	require.LessOrEqual(t, relErr, 0.05, "tracker RollingUniqueKeys=%d", snap.RollingUniqueKeys)
}

func TestPayloadBytesBins(t *testing.T) {
	cases := []struct {
		bytes int64
		bin   int
		label string
	}{
		{-5, 0, "0B"},
		{0, 0, "0B"},
		{1, 1, "1-64B"},
		{64, 1, "1-64B"},
		{65, 2, "65-256B"},
		{256, 2, "65-256B"},
		{257, 3, "257B-1K"},
		{1024, 3, "257B-1K"},
		{1025, 4, "1K-4K"},
		{4096, 4, "1K-4K"},
		{4097, 5, "4K-16K"},
		{16384, 5, "4K-16K"},
		{16385, 6, "16K-64K"},
		{65536, 6, "16K-64K"},
		{65537, 7, "64K-256K"},
		{262144, 7, "64K-256K"},
		{262145, 8, "256K-512K"},
		{524288, 8, "256K-512K"},
		{524289, 9, "512K-1M"},
		{1 << 20, 9, "512K-1M"},
		{(1 << 20) + 1, 10, "1M-2M"},
		{2 << 20, 10, "1M-2M"},
		{(2 << 20) + 1, 11, "2M-4M"},
		{4 << 20, 11, "2M-4M"},
		{(4 << 20) + 1, 12, "4M-8M"},
		{8 << 20, 12, "4M-8M"},
		{(8 << 20) + 1, 13, "8M-16M"},
		{16 << 20, 13, "8M-16M"},
		{(16 << 20) + 1, 14, "16M-32M"},
		{32 << 20, 14, "16M-32M"},
		{(32 << 20) + 1, 15, ">32M"},
		{100 << 20, 15, ">32M"},
	}

	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	tr := NewTracker(TrackerOptions{Now: t0})
	expectedBins := [16]int64{}

	for _, tc := range cases {
		got := PayloadBytesBin(tc.bytes)
		require.Equal(t, tc.bin, got, "bytes=%d", tc.bytes)
		require.Equal(t, tc.label, PayloadBytesBinLabels[got], "bytes=%d", tc.bytes)

		tr.Record(t0, Event{
			Tenant:     "t1",
			ShardKind:  "kv",
			IsWrite:    true,
			WriteBytes: tc.bytes,
		})
		expectedBins[tc.bin]++
	}

	snap := tr.Snapshot(t0.Add(10*time.Second), TopKOptions{})
	require.Equal(t, expectedBins, snap.PayloadBytesBins)
	require.Equal(t, int64(100<<20), snap.MaxPayloadBytes)
}

func TestMergeTopKAcrossNodesAndShardsWithFiltering(t *testing.T) {
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	shardKinds := []string{"run", "run", "idem", "idem", "kv", "kv"}

	// Simulate 3 nodes x 6 shards = 18 shard trackers.
	const numNodes = 3
	snaps := make([]TopKSnapshot, 0, numNodes*len(shardKinds))

	for node := 0; node < numNodes; node++ {
		for sIdx, kind := range shardKinds {
			tr := NewTracker(TrackerOptions{Now: t0})

			// Shared hot tenant across all nodes/shards of each kind.
			for i := 0; i < 20; i++ {
				tr.Record(t0.Add(10*time.Second), Event{
					Tenant:     "tenant-global-hot",
					Namespace:  kind,
					Key:        fmt.Sprintf("key-n%d-s%d-%d", node, sIdx, i%5),
					ShardKind:  kind,
					Op:         kind + "_set",
					IsWrite:    true,
					WriteBytes: 4096,
				})
			}

			// A tenant with heavy reads only on KV shards.
			if kind == "kv" {
				for i := 0; i < 50; i++ {
					tr.Record(t0.Add(20*time.Second), Event{
						Tenant:    "tenant-kv-reader",
						Namespace: "cache",
						Key:       "shared-hot-kv-key",
						ShardKind: "kv",
						Op:        "kv_get",
						IsWrite:   false,
						ReadBytes: 65536,
					})
				}
			}

			// A tenant with errors only on run shards.
			if kind == "run" {
				for i := 0; i < 10; i++ {
					tr.Record(t0.Add(30*time.Second), Event{
						Tenant:    "tenant-run-err",
						Namespace: "run",
						Key:       fmt.Sprintf("run-n%d-s%d-%d", node, sIdx, i),
						ShardKind: "run",
						Op:        "create_run",
						IsWrite:   true,
						IsError:   true,
						ErrReason: "limit_exceeded",
					})
				}
			}

			snaps = append(snaps, tr.Snapshot(t0.Add(60*time.Second), TopKOptions{TopN: 20}))
		}
	}

	require.Len(t, snaps, 18)

	merged := MergeTopK(snaps, TopKOptions{TopN: 10})
	require.InDelta(t, 60.0, merged.WindowSeconds, 0.01)

	// 18 shards * 20 global writes + 6 kv shards * 50 reads + 6 run shards * 10 errors = 360 + 300 + 60 = 720
	require.Equal(t, int64(720), merged.TotalOps)
	require.Equal(t, int64(300), merged.TotalReads)
	require.Equal(t, int64(420), merged.TotalWrites)
	require.Equal(t, int64(60), merged.TotalErrors)
	require.Equal(t, int64(300*65536), merged.TotalReadBytes)
	require.Equal(t, int64(360*4096), merged.TotalWriteBytes)
	require.Equal(t, int64(65536), merged.MaxPayloadBytes)
	require.InDelta(t, 720.0/60.0, merged.EstRPS, 1e-6)
	require.InDelta(t, float64(360*4096)/60.0, merged.EstWriteBytesPerSec, 1e-6)
	require.InDelta(t, float64(300*65536)/60.0, merged.EstReadBytesPerSec, 1e-6)
	require.InDelta(t, 1.0, merged.EstErrorRPS, 1e-6)

	// Payload bins: 60 ops of 0B (bin 0), 360 ops of 4096B (bin 4), 300 ops of 65536B (bin 6).
	require.Equal(t, int64(60), merged.PayloadBytesBins[0])
	require.Equal(t, int64(360), merged.PayloadBytesBins[4])
	require.Equal(t, int64(300), merged.PayloadBytesBins[6])

	// TopTenantsByOps #1 should be tenant-kv-reader (300 ops across 6 kv shards).
	require.NotEmpty(t, merged.TopTenantsByOps)
	require.Equal(t, "tenant-kv-reader", merged.TopTenantsByOps[0].Tenant)
	require.Equal(t, "kv", merged.TopTenantsByOps[0].ShardKind)
	require.Equal(t, int64(300), merged.TopTenantsByOps[0].EstOps)

	// TopHotKeys #1 should be shared-hot-kv-key (merged across all 6 kv shards = 300 ops).
	require.NotEmpty(t, merged.TopHotKeys)
	require.Equal(t, "shared-hot-kv-key", merged.TopHotKeys[0].Key)
	require.Equal(t, int64(300), merged.TopHotKeys[0].EstOps)
	require.Equal(t, int64(300*65536), merged.TopHotKeys[0].EstReadBytes)

	// TopTenantsByErrors #1 should be tenant-run-err (60 errors across 6 run shards).
	require.Len(t, merged.TopTenantsByErrors, 1)
	require.Equal(t, "tenant-run-err", merged.TopTenantsByErrors[0].Tenant)
	require.Equal(t, int64(60), merged.TopTenantsByErrors[0].EstErrors)
	require.Equal(t, "limit_exceeded", merged.TopTenantsByErrors[0].LastErrReason)

	// Filter by ShardKind == "kv".
	kvOnly := MergeTopK(snaps, TopKOptions{TopN: 10, ShardKind: "kv"})
	for _, e := range kvOnly.TopTenantsByOps {
		require.Equal(t, "kv", e.ShardKind)
	}
	require.Empty(t, kvOnly.TopTenantsByErrors)

	// Filter by Tenant == "tenant-global-hot" AND ShardKind == "idem".
	filtered := MergeTopK(snaps, TopKOptions{TopN: 10, Tenant: "tenant-global-hot", ShardKind: "idem"})
	require.Len(t, filtered.TopTenantsByOps, 1)
	require.Equal(t, "tenant-global-hot", filtered.TopTenantsByOps[0].Tenant)
	require.Equal(t, "idem", filtered.TopTenantsByOps[0].ShardKind)
	require.Equal(t, int64(120), filtered.TopTenantsByOps[0].EstOps)

	// Truncation to TopN == 1.
	top1 := MergeTopK(snaps, TopKOptions{TopN: 1})
	require.Len(t, top1.TopTenantsByOps, 1)
	require.Len(t, top1.TopHotKeys, 1)

	// Snapshot-level filtering on a mixed-kind tracker.
	mixed := NewTracker(TrackerOptions{Now: t0})
	mixed.Record(t0, Event{Tenant: "tA", Key: "k1", ShardKind: "kv", IsWrite: true, WriteBytes: 100})
	mixed.Record(t0, Event{Tenant: "tB", Key: "k2", ShardKind: "run", IsWrite: true, WriteBytes: 200})
	snapFilt := mixed.Snapshot(t0.Add(10*time.Second), TopKOptions{Tenant: "tA", ShardKind: "kv"})
	require.Len(t, snapFilt.TopTenantsByOps, 1)
	require.Equal(t, "tA", snapFilt.TopTenantsByOps[0].Tenant)
	require.Len(t, snapFilt.TopHotKeys, 1)
	require.Equal(t, "k1", snapFilt.TopHotKeys[0].Key)
}

func TestSamplingAndErrorsAlwaysRecorded(t *testing.T) {
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	tr := NewTracker(TrackerOptions{
		Now:             t0,
		SampleRate:      8,
		ErrorSampleRate: 1,
	})

	// 80 non-error reads -> 10 sampled with weight 8 = 80 est ops, 10 raw samples.
	for i := 0; i < 80; i++ {
		tr.Record(t0, Event{
			Tenant:    "t-sampled",
			Key:       "k1",
			ShardKind: "kv",
			ReadBytes: 100,
		})
	}
	// 3 rare errors -> all 3 recorded with weight 1.
	for i := 0; i < 3; i++ {
		tr.Record(t0, Event{
			Tenant:    "t-sampled",
			Key:       "k1",
			ShardKind: "kv",
			IsWrite:   true,
			IsError:   true,
			ErrReason: "too_large",
		})
	}

	snap := tr.Snapshot(t0.Add(10*time.Second), TopKOptions{})
	require.Equal(t, int64(83), snap.TotalOps)
	require.Equal(t, int64(80), snap.TotalReads)
	require.Equal(t, int64(3), snap.TotalWrites)
	require.Equal(t, int64(3), snap.TotalErrors)
	require.Equal(t, int64(8000), snap.TotalReadBytes)
	require.Len(t, snap.TopTenantsByOps, 1)
	require.Equal(t, int64(13), snap.TopTenantsByOps[0].Samples)
	require.Len(t, snap.TopTenantsByErrors, 1)
	require.Equal(t, int64(3), snap.TopTenantsByErrors[0].EstErrors)
	require.Equal(t, int64(3), snap.TopTenantsByErrors[0].Samples)
	require.Equal(t, "too_large", snap.TopTenantsByErrors[0].LastErrReason)
}

func TestFormatTenantBytes(t *testing.T) {
	// All zero -> "".
	require.Equal(t, "", FormatTenantBytes([32]byte{}))

	// Printable ASCII with trailing zeros.
	var ascii [32]byte
	copy(ascii[:], "acct-prod-42")
	require.Equal(t, "acct-prod-42", FormatTenantBytes(ascii))

	// Full 32-byte printable ASCII.
	var fullASCII [32]byte
	copy(fullASCII[:], "0123456789abcdef0123456789abcdef")
	require.Equal(t, "0123456789abcdef0123456789abcdef", FormatTenantBytes(fullASCII))

	// Standard 16-byte binary UUIDv4 in b[0:16], trailing zeros in b[16:32].
	var uuidV4 [32]byte
	copy(uuidV4[:16], []byte{
		0x55, 0x0e, 0x84, 0x00, 0xe2, 0x9b, 0x41, 0xd4,
		0xa7, 0x16, 0x44, 0x66, 0x55, 0x44, 0x00, 0x00,
	})
	require.Equal(t, "550e8400-e29b-41d4-a716-446655440000", FormatTenantBytes(uuidV4))

	// 16-byte binary UUID ending in non-zero byte (non-RFC version/variant).
	var uuidRaw [32]byte
	uuidRaw[15] = 0x01
	require.Equal(t, "00000000-0000-0000-0000-000000000001", FormatTenantBytes(uuidRaw))

	// Short non-UUID binary identifier -> lowercase hex without trailing zeros.
	var shortBin [32]byte
	copy(shortBin[:4], []byte{0xde, 0xad, 0xbe, 0xef})
	require.Equal(t, "deadbeef", FormatTenantBytes(shortBin))

	// 20-byte binary hash -> lowercase hex without trailing zeros.
	var sha1Bin [32]byte
	for i := 0; i < 20; i++ {
		sha1Bin[i] = byte(0xa0 + i)
	}
	require.Equal(t, "a0a1a2a3a4a5a6a7a8a9aaabacadaeafb0b1b2b3", FormatTenantBytes(sha1Bin))
}

func TestNilAndEmptyEdgeCases(t *testing.T) {
	var nilTr *Tracker
	nilTr.Record(time.Now(), Event{Tenant: "t1", Key: "k1"})
	require.Equal(t, TopKSnapshot{}, nilTr.Snapshot(time.Now(), TopKOptions{}))

	require.Equal(t, TopKSnapshot{}, MergeTopK(nil, TopKOptions{}))
	require.Equal(t, TopKSnapshot{}, MergeTopK([]TopKSnapshot{}, TopKOptions{}))

	// Unseeded tracker initializes window from first Record timestamp.
	tr := NewTracker(TrackerOptions{})
	t0 := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	tr.Record(t0, Event{Tenant: "t1", Key: "k1", ShardKind: "kv", ReadBytes: -100, WriteBytes: -50})
	snap := tr.Snapshot(t0.Add(30*time.Second), TopKOptions{TopN: 500})
	require.InDelta(t, 30.0, snap.WindowSeconds, 0.01)
	require.Equal(t, int64(0), snap.TotalReadBytes)
	require.Equal(t, int64(0), snap.TotalWriteBytes)
	require.Equal(t, int64(1), snap.PayloadBytesBins[0])
}

func TestConcurrentRaceStress(t *testing.T) {
	tr := NewTracker(TrackerOptions{Window: 50 * time.Millisecond})

	var wg sync.WaitGroup
	stop := make(chan struct{})

	// Concurrent writers hitting Record across window rotations.
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				isWrite := i%2 == 0
				isErr := i%17 == 0
				var rb, wb int64
				if isWrite {
					wb = int64((i%16 + 1) * 1024)
				} else {
					rb = int64((i%16 + 1) * 512)
				}
				tr.Record(time.Now(), Event{
					Tenant:     fmt.Sprintf("tenant-%d", (gid*31+i)%80),
					Namespace:  "ns",
					Key:        fmt.Sprintf("key-%d", i%120),
					ShardKind:  "kv",
					Op:         "op",
					IsWrite:    isWrite,
					IsError:    isErr,
					ErrReason:  "overlay_full",
					ReadBytes:  rb,
					WriteBytes: wb,
				})
			}
		}(g)
	}

	// Concurrent readers taking Snapshots and merging them.
	for g := 0; g < 2; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				s1 := tr.Snapshot(time.Now(), TopKOptions{TopN: 10})
				s2 := tr.Snapshot(time.Now(), TopKOptions{TopN: 10, ShardKind: "kv", IncludeLatency: true})
				_ = MergeTopK([]TopKSnapshot{s1, s2}, TopKOptions{TopN: 5, IncludeLatency: true})
			}
		}()
	}

	time.Sleep(250 * time.Millisecond)
	close(stop)
	wg.Wait()

	snap := tr.Snapshot(time.Now(), TopKOptions{TopN: 10})
	require.GreaterOrEqual(t, snap.WindowSeconds, 0.0)
}

func TestSpaceSavingObservedVsUpperBoundHighCardinality(t *testing.T) {
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	const (
		numShards         = 18
		backgroundTenants = 160 // > 2x topKCapacity (64) to trigger heavy evictions on every shard
		heavyReadsPerShd  = 200
		heavyWritesPerShd = 100
		heavyOpsPerShd    = heavyReadsPerShd + heavyWritesPerShd
		heavyTenant       = "tenant-heavy-steady"
		heavyKey          = "hot-key-steady"
	)

	snaps := make([]TopKSnapshot, 0, numShards)
	for s := 0; s < numShards; s++ {
		tr := NewTracker(TrackerOptions{Now: t0})

		// First saturate the 64-slot sketches with 160 distinct background tenants
		// doing 50 ops each so evictions accumulate substantial Space-Saving error.
		for i := 0; i < backgroundTenants; i++ {
			tenant := fmt.Sprintf("bg-tenant-%03d", i)
			for j := 0; j < 25; j++ {
				tr.Record(t0.Add(time.Second), Event{
					Tenant:    tenant,
					Namespace: "ns",
					Key:       fmt.Sprintf("bg-rkey-%03d", i),
					ShardKind: "kv",
					Op:        "kv_get",
					IsWrite:   false,
					ReadBytes: 128,
				})
				tr.Record(t0.Add(time.Second), Event{
					Tenant:     tenant,
					Namespace:  "ns",
					Key:        fmt.Sprintf("bg-wkey-%03d", i),
					ShardKind:  "kv",
					Op:         "kv_set",
					IsWrite:    true,
					WriteBytes: 256,
				})
			}
		}

		// Now add the heavy tenant AFTER evictions are active so it inherits a
		// non-zero Space-Saving upper-bound error on every single shard.
		for j := 0; j < heavyReadsPerShd; j++ {
			tr.Record(t0.Add(10*time.Second), Event{
				Tenant:    heavyTenant,
				Namespace: "cache",
				Key:       heavyKey,
				ShardKind: "kv",
				Op:        "kv_get",
				IsWrite:   false,
				ReadBytes: 512,
			})
		}
		for j := 0; j < heavyWritesPerShd; j++ {
			tr.Record(t0.Add(10*time.Second), Event{
				Tenant:     heavyTenant,
				Namespace:  "cache",
				Key:        heavyKey,
				ShardKind:  "kv",
				Op:         "kv_set",
				IsWrite:    true,
				WriteBytes: 1024,
			})
		}

		snap := tr.Snapshot(t0.Add(60*time.Second), TopKOptions{TopN: 20})
		for _, e := range snap.TopTenantsByOps {
			require.Equal(t, e.EstReads+e.EstWrites, e.EstOps, "shard %d tenant %s: EstOps must equal EstReads+EstWrites", s, e.Tenant)
			require.InDelta(t, float64(e.EstOps)/60.0, e.EstRPS, 1e-6)
		}
		for _, e := range snap.TopTenantsByWriteBytes {
			require.Equal(t, e.EstReads+e.EstWrites, e.EstOps)
			require.InDelta(t, float64(e.EstWriteBytes)/60.0, e.EstWriteBytesPerSec, 1e-6)
		}
		for _, e := range snap.TopTenantsByReadBytes {
			require.Equal(t, e.EstReads+e.EstWrites, e.EstOps)
			require.InDelta(t, float64(e.EstReadBytes)/60.0, e.EstReadBytesPerSec, 1e-6)
		}
		require.NotEmpty(t, snap.TopTenantsByOps)
		require.Equal(t, heavyTenant, snap.TopTenantsByOps[0].Tenant)
		require.Equal(t, int64(heavyOpsPerShd), snap.TopTenantsByOps[0].EstOps)
		require.Greater(t, snap.TopTenantsByOps[0].EstOpsError, int64(0))

		require.NotEmpty(t, snap.TopHotKeys)
		require.Equal(t, heavyKey, snap.TopHotKeys[0].Key)
		require.Equal(t, int64(heavyOpsPerShd), snap.TopHotKeys[0].EstOps)
		require.Greater(t, snap.TopHotKeys[0].EstOpsError, int64(0))

		snaps = append(snaps, snap)
	}

	merged := MergeTopK(snaps, TopKOptions{TopN: 20})
	require.NotEmpty(t, merged.TopTenantsByOps)
	for _, e := range merged.TopTenantsByOps {
		require.Equal(t, e.EstReads+e.EstWrites, e.EstOps, "merged tenant %s: EstOps must equal EstReads+EstWrites", e.Tenant)
		require.InDelta(t, float64(e.EstOps)/60.0, e.EstRPS, 1e-6)
	}

	top := merged.TopTenantsByOps[0]
	expectedHeavyOps := int64(numShards * heavyOpsPerShd)
	require.Equal(t, heavyTenant, top.Tenant)
	// Merged observed ops must match the true 5,400 ops without eviction error inflation.
	require.Equal(t, expectedHeavyOps, top.EstOps)
	require.Equal(t, int64(numShards*heavyReadsPerShd), top.EstReads)
	require.Equal(t, int64(numShards*heavyWritesPerShd), top.EstWrites)
	require.Greater(t, top.EstOpsError, int64(0))
	require.InDelta(t, float64(expectedHeavyOps)/60.0, top.EstRPS, 1e-6)
	require.LessOrEqual(t, top.EstOps, merged.TotalOps)

	// True count lies in [EstOps, EstOps + EstOpsError] for hot keys too.
	require.NotEmpty(t, merged.TopHotKeys)
	topKey := merged.TopHotKeys[0]
	require.Equal(t, heavyKey, topKey.Key)
	require.Equal(t, expectedHeavyOps, topKey.EstOps)
	require.Greater(t, topKey.EstOpsError, int64(0))
	require.InDelta(t, float64(expectedHeavyOps)/60.0, topKey.EstRPS, 1e-6)
}

func TestShouldSampleRecordSampledAndSummaryOnly(t *testing.T) {
	var nilTr *Tracker
	w, ok := nilTr.ShouldSample(false)
	require.False(t, ok)
	require.Zero(t, w)
	nilTr.RecordSampled(time.Now(), Event{Tenant: "t"}, 1)

	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	tr := NewTracker(TrackerOptions{
		Now:             t0,
		SampleRate:      16,
		ErrorSampleRate: 1,
	})

	sampled := 0
	for i := 0; i < 64; i++ {
		weight, selected := tr.ShouldSample(false)
		if selected {
			require.Equal(t, int64(16), weight)
			sampled++
			tr.RecordSampled(t0.Add(time.Second), Event{
				Tenant:     "t-fast",
				Namespace:  "ns",
				Key:        "k1",
				ShardKind:  "kv",
				IsWrite:    true,
				WriteBytes: 256,
			}, weight)
		} else {
			require.Zero(t, weight)
		}
	}
	require.Equal(t, 4, sampled)

	// Errors are always sampled with weight 1 when ErrorSampleRate == 1.
	for i := 0; i < 5; i++ {
		weight, selected := tr.ShouldSample(true)
		require.True(t, selected)
		require.Equal(t, int64(1), weight)
		tr.RecordSampled(t0.Add(2*time.Second), Event{
			Tenant:    "t-fast",
			Namespace: "ns",
			Key:       "k1",
			ShardKind: "kv",
			IsWrite:   true,
			IsError:   true,
			ErrReason: "overlay_full",
		}, weight)
	}

	full := tr.Snapshot(t0.Add(10*time.Second), TopKOptions{TopN: 10})
	require.Equal(t, int64(69), full.TotalOps)
	require.Equal(t, int64(5), full.TotalErrors)
	require.Equal(t, int64(64*256), full.TotalWriteBytes)
	require.Len(t, full.TopTenantsByOps, 1)
	require.Equal(t, int64(69), full.TopTenantsByOps[0].EstOps)
	require.Equal(t, int64(9), full.TopTenantsByOps[0].Samples)

	// SummaryOnly preserves totals, rates, bins, and cardinality while omitting lists.
	summary := tr.Snapshot(t0.Add(10*time.Second), TopKOptions{SummaryOnly: true})
	require.Equal(t, full.TotalOps, summary.TotalOps)
	require.Equal(t, full.TotalWrites, summary.TotalWrites)
	require.Equal(t, full.TotalErrors, summary.TotalErrors)
	require.Equal(t, full.TotalWriteBytes, summary.TotalWriteBytes)
	require.Equal(t, full.RollingUniqueKeys, summary.RollingUniqueKeys)
	require.Equal(t, full.PayloadBytesBins, summary.PayloadBytesBins)
	require.Nil(t, summary.TopTenantsByOps)
	require.Nil(t, summary.TopTenantsByWriteBytes)
	require.Nil(t, summary.TopTenantsByReadBytes)
	require.Nil(t, summary.TopTenantsByErrors)
	require.Nil(t, summary.TopHotKeys)

	mergedSummary := MergeTopK([]TopKSnapshot{full, full}, TopKOptions{SummaryOnly: true})
	require.Equal(t, 2*full.TotalOps, mergedSummary.TotalOps)
	require.Nil(t, mergedSummary.TopTenantsByOps)
	require.Nil(t, mergedSummary.TopHotKeys)

	// Verify ShouldSample allocates zero memory.
	allocs := testing.AllocsPerRun(1000, func() {
		_, _ = tr.ShouldSample(false)
	})
	require.Zero(t, allocs)
}

func TestAttributionAcrossWindowsAndShards(t *testing.T) {
	now := time.Unix(100, 0)
	later := now.Add(DefaultWindow)
	tr := NewTracker(TrackerOptions{Now: now})
	ev := Event{Tenant: "a", ShardKind: "run", Key: "run", FunctionID: "fn1", AppID: "app", ReadBytes: 21}
	tr.RecordSampled(now, ev, 4)
	tr.RecordSampled(later, Event{Tenant: "a", ShardKind: "run", Key: "run", FunctionID: "fn2", AppID: "app", IsWrite: true, WriteBytes: 10}, 8)
	tr.Record(later, Event{Tenant: "a", ShardKind: "run", Key: "run", FunctionID: "fn1", IsError: true, ErrReason: "missing"})
	tr.Record(later, Event{Tenant: "a", ShardKind: "run", Key: "run"})
	s := tr.Snapshot(later, TopKOptions{})
	require.Equal(t, int64(14), s.TotalOps)
	require.Len(t, s.TopTenantsByOps, 1)
	require.Equal(t, s.TotalOps, s.TopTenantsByOps[0].EstOps)
	require.Len(t, s.TopHotKeys, 1)
	require.Equal(t, s.TotalOps, s.TopHotKeys[0].EstOps)
	require.Len(t, s.TopFunctionsByOps, 2)
	require.Equal(t, "fn2", s.TopFunctionsByOps[0].FunctionID)
	require.Equal(t, int64(5), s.TopFunctionsByOps[1].EstOps)
	require.Equal(t, "missing", s.TopFunctionsByOps[1].LastErrReason)
	require.Len(t, s.TopAppsByOps, 1)
	require.Equal(t, int64(12), s.TopAppsByOps[0].EstOps)
	require.Equal(t, int64(80), s.TopAppsByOps[0].EstWriteBytes)
	require.Equal(t, int64(84), s.TopAppsByOps[0].EstReadBytes)

	other := NewTracker(TrackerOptions{Now: later})
	other.Record(later, ev)
	other.Record(later, Event{Tenant: "b", ShardKind: "run", FunctionID: "fn1", AppID: "app"})
	other.Record(later, Event{Tenant: "a", ShardKind: "idem", FunctionID: "fn1", AppID: "app"})
	snaps := []TopKSnapshot{s, other.Snapshot(later, TopKOptions{})}
	opts := TopKOptions{Tenant: "a", ShardKind: "run", TopN: 1, FunctionID: "fn1", AppID: "unknown"}
	for _, got := range []TopKSnapshot{tr.Snapshot(later, opts), MergeTopK(snaps, opts)} {
		require.Len(t, got.TopFunctionsByOps, 1)
		require.Equal(t, "fn1", got.TopFunctionsByOps[0].FunctionID)
		require.Empty(t, got.TopAppsByOps)
	}
	opts.AppID = "app"
	merged := MergeTopK(snaps, opts)
	require.Equal(t, int64(6), merged.TopFunctionsByOps[0].EstOps)
	require.Equal(t, int64(13), merged.TopAppsByOps[0].EstOps)
	require.Equal(t, int64(15), merged.TopTenantsByOps[0].EstOps)
	require.Equal(t, int64(17), merged.TotalOps)
	opts.SummaryOnly = true
	for _, got := range []TopKSnapshot{tr.Snapshot(later, opts), MergeTopK(snaps, opts)} {
		require.Empty(t, got.TopFunctionsByOps)
		require.Empty(t, got.TopAppsByOps)
	}
}
