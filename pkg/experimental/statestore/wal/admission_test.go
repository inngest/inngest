package wal_test

import (
	"bytes"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

func TestWALPendingBytesLockFree(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(1001))
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	w, err := wal.Open(fs,
		wal.WithClock(clk),
		wal.WithWALDelay(10*time.Second),
		wal.WithMaxBatchBytes(1<<20),
		wal.WithPerShardLSN(true),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	coord := wal.NewNodeWALCoordinator(w, clk)

	if got := w.PendingBytes(); got != 0 {
		t.Fatalf("initial PendingBytes = %d, want 0", got)
	}
	if got := coord.WALPendingBytes(); got != 0 {
		t.Fatalf("initial coordinator WALPendingBytes = %d, want 0", got)
	}
	if w.FileStore() != fs {
		t.Fatalf("FileStore() did not return backing SimFS")
	}

	// Single buffered Append updates PendingBytes atomically and matches Stats().
	p1 := bytes.Repeat([]byte("a"), 512)
	if _, err := w.Append(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 1,
		Term:    1,
		Payload: p1,
	}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	pb1 := w.PendingBytes()
	st1 := w.Stats()
	if pb1 <= int64(len(p1)) {
		t.Fatalf("after Append: PendingBytes = %d, expected > %d", pb1, len(p1))
	}
	if pb1 != int64(st1.PendingBytes) {
		t.Fatalf("after Append: PendingBytes() = %d != Stats().PendingBytes = %d", pb1, st1.PendingBytes)
	}
	if coord.WALPendingBytes() != pb1 {
		t.Fatalf("coordinator WALPendingBytes = %d, want %d", coord.WALPendingBytes(), pb1)
	}

	// Buffered AppendBatch increases PendingBytes further and matches Stats().
	p2 := bytes.Repeat([]byte("b"), 1024)
	p3 := bytes.Repeat([]byte("c"), 2048)
	if _, err := w.AppendBatch([]wal.Record{
		{Type: wal.RecSaveStep, ShardID: 1, Term: 1, Payload: p2},
		{Type: wal.RecSaveStep, ShardID: 2, Term: 1, Payload: p3},
	}); err != nil {
		t.Fatalf("AppendBatch: %v", err)
	}
	pb2 := w.PendingBytes()
	st2 := w.Stats()
	if pb2 <= pb1+int64(len(p2)+len(p3)) {
		t.Fatalf("after AppendBatch: PendingBytes = %d, expected > %d", pb2, pb1+int64(len(p2)+len(p3)))
	}
	if pb2 != int64(st2.PendingBytes) {
		t.Fatalf("after AppendBatch: PendingBytes() = %d != Stats().PendingBytes = %d", pb2, st2.PendingBytes)
	}

	// Concurrent lock-free readers while appending and flushing must be race-free.
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					if pb := coord.WALPendingBytes(); pb < 0 {
						t.Errorf("negative PendingBytes: %d", pb)
						return
					}
				}
			}
		}()
	}

	if err := w.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if got := w.PendingBytes(); got != 0 {
		t.Fatalf("after Flush: PendingBytes = %d, want 0", got)
	}
	if got := w.Stats().PendingBytes; got != 0 {
		t.Fatalf("after Flush: Stats().PendingBytes = %d, want 0", got)
	}

	// Stage one more record and close (which flushes & clears pendingBytes).
	if _, err := w.Append(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 1,
		Term:    1,
		Payload: bytes.Repeat([]byte("d"), 256),
	}); err != nil {
		t.Fatalf("Append before Close: %v", err)
	}
	if w.PendingBytes() <= 0 {
		t.Fatalf("expected PendingBytes > 0 before Close")
	}

	close(stop)
	wg.Wait()

	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := w.PendingBytes(); got != 0 {
		t.Fatalf("after Close: PendingBytes = %d, want 0", got)
	}
}

func TestNodeWALCoordinatorDiskSpacePercentageHysteresis(t *testing.T) {
	coord := wal.NewNodeWALCoordinator(nil, sim.NewSimClock(time.Unix(1_700_000_000, 0)))

	// Verify nil-WAL helpers and default limits.
	if coord.WALPendingBytes() != 0 {
		t.Fatalf("expected WALPendingBytes() == 0 for nil WAL")
	}
	if coord.DiskFull() {
		t.Fatalf("expected initial DiskFull() == false")
	}
	coord.SetMaxWALPendingBytes(64 << 20)
	if got := coord.MaxWALPendingBytes(); got != 64<<20 {
		t.Fatalf("MaxWALPendingBytes = %d, want %d", got, 64<<20)
	}

	const total uint64 = 1000

	// 89% used (11% free) -> below 90% reject threshold.
	if full := coord.UpdateDiskSpace(110, total); full {
		t.Fatalf("89%% used: expected diskFull=false")
	}

	// 90% used (10% free) -> trips at 90%.
	if full := coord.UpdateDiskSpace(100, total); !full {
		t.Fatalf("90%% used: expected diskFull=true")
	}
	if free, tot, full := coord.DiskSpaceSnapshot(); free != 100 || tot != total || !full {
		t.Fatalf("DiskSpaceSnapshot = (%d, %d, %v), want (100, %d, true)", free, tot, full, total)
	}

	// 88% used (12% free) -> stays tripped (hysteresis).
	if full := coord.UpdateDiskSpace(120, total); !full {
		t.Fatalf("88%% used: expected diskFull=true (hysteresis)")
	}

	// 86% used (14% free) -> stays tripped (hysteresis).
	if full := coord.UpdateDiskSpace(140, total); !full {
		t.Fatalf("86%% used: expected diskFull=true (hysteresis)")
	}

	// 85.1% used (149 free / 1000) -> still > 85% used, stays tripped.
	if full := coord.UpdateDiskSpace(149, total); !full {
		t.Fatalf("85.1%% used: expected diskFull=true")
	}

	// 85% used (15% free) -> recovers!
	if full := coord.UpdateDiskSpace(150, total); full {
		t.Fatalf("85%% used: expected diskFull=false (recovered)")
	}
	if coord.DiskFull() {
		t.Fatalf("DiskFull() = true after recovery, want false")
	}

	// Huge 64-bit disk must not overflow percentage math.
	const hugeTotal uint64 = math.MaxUint64
	if full := coord.UpdateDiskSpace(hugeTotal/10, hugeTotal); !full {
		t.Fatalf("huge 64-bit disk at 90%% used: expected diskFull=true")
	}
	if full := coord.UpdateDiskSpace(hugeTotal/8, hugeTotal); !full {
		t.Fatalf("huge 64-bit disk at 87.5%% used: expected diskFull=true")
	}
	if full := coord.UpdateDiskSpace(hugeTotal/5, hugeTotal); full {
		t.Fatalf("huge 64-bit disk at 80%% used: expected diskFull=false")
	}
}

func TestNodeWALCoordinatorDiskSpaceByteFloorHysteresis(t *testing.T) {
	coord := wal.NewNodeWALCoordinator(nil, sim.NewSimClock(time.Unix(1_700_000_000, 0)))

	// Total disk 100 GiB, minFree = 4 GiB (4% <= 5% cap) -> effMinFree = 4 GiB, recoverMinFree = 6 GiB.
	// Use reject=98%, recover=97% (2 GiB / 3 GiB free) so the byte floor is the active trigger.
	const (
		total   uint64 = 100 << 30
		minFree uint64 = 4 << 30
	)
	coord.SetDiskSpaceLimits(minFree, 98, 97)

	// At 4 GiB free (96% used, >= effMinFree) -> healthy.
	if full := coord.UpdateDiskSpace(minFree, total); full {
		t.Fatalf("free == minFree: expected diskFull=false")
	}

	// Drop 1 byte below effMinFree -> trips even though used% is ~96% (< 98%).
	if full := coord.UpdateDiskSpace(minFree-1, total); !full {
		t.Fatalf("free == minFree-1: expected diskFull=true")
	}

	// Recovering to minFree (4 GiB) or 6 GiB - 1 (< 1.5x = 6 GiB) stays tripped.
	if full := coord.UpdateDiskSpace(minFree, total); !full {
		t.Fatalf("free == minFree after trip: expected diskFull=true (1.5x hysteresis)")
	}
	if full := coord.UpdateDiskSpace((6<<30)-1, total); !full {
		t.Fatalf("free == 1.5*minFree-1: expected diskFull=true")
	}

	// At 1.5x minFree (6 GiB free, 94% used <= 97%) -> recovers.
	if full := coord.UpdateDiskSpace(6<<30, total); full {
		t.Fatalf("free == 1.5*minFree: expected diskFull=false (recovered)")
	}

	// both percentage AND byte-floor recovery must be met to resume writes.
	// Configure minFree = 4 GiB (recoverMinFree = 6 GiB) with reject=95%, recover=92% (8 GiB free).
	coord.SetDiskSpaceLimits(4<<30, 95, 92)
	if full := coord.UpdateDiskSpace(3<<30, total); !full {
		t.Fatalf("expected trip at 3 GiB free")
	}
	// 6 GiB free satisfies 1.5x minFree (6 GiB), but used=94% > 92% recoverPct -> stays tripped!
	if full := coord.UpdateDiskSpace(6<<30, total); !full {
		t.Fatalf("6 GiB free (94%% used > 92%% recover): expected diskFull=true")
	}
	// 8 GiB free satisfies both 1.5x minFree (6 GiB) and 92% used -> recovers!
	if full := coord.UpdateDiskSpace(8<<30, total); full {
		t.Fatalf("8 GiB free (92%% used): expected diskFull=false")
	}

	// When minFree exceeds 5% of totalBytes (e.g. minFree=800 on total=1000),
	// effMinFree is capped at 5% (50) with recoverMinFree = 75.
	coord.SetDiskSpaceLimits(800, 99, 98)
	if full := coord.UpdateDiskSpace(50, 1000); full {
		t.Fatalf("expected healthy when free=50 == capped effMinFree=50")
	}
	if full := coord.UpdateDiskSpace(49, 1000); !full {
		t.Fatalf("expected trip when free=49 < capped effMinFree=50")
	}
	if full := coord.UpdateDiskSpace(74, 1000); !full {
		t.Fatalf("expected stay tripped when free=74 < recoverMinFree=75")
	}
	if full := coord.UpdateDiskSpace(75, 1000); full {
		t.Fatalf("expected recovery when free=75 >= recoverMinFree=75")
	}

	// Normalization of invalid percentages: reject=0/100 defaults to 90; recover>=reject defaults to reject-5.
	coord.SetDiskSpaceLimits(0, 0, 0)
	if full := coord.UpdateDiskSpace(100, 1000); !full {
		t.Fatalf("normalized default reject=90: expected trip at 90%%")
	}
	if full := coord.UpdateDiskSpace(140, 1000); !full {
		t.Fatalf("normalized default recover=85: expected stay tripped at 86%%")
	}
	if full := coord.UpdateDiskSpace(150, 1000); full {
		t.Fatalf("normalized default recover=85: expected recover at 85%%")
	}
}

func TestNodeWALCoordinatorSmallDiskByteFloorCap(t *testing.T) {
	const defaultMinFree uint64 = 2 << 30 // 2 GiB

	volumes := []struct {
		name           string
		total          uint64
		wantEffMinFree uint64
	}{
		{name: "1GiB", total: 1 << 30, wantEffMinFree: (1 << 30) / 20},
		{name: "2.5GiB", total: 2560 << 20, wantEffMinFree: (2560 << 20) / 20},
		{name: "10GiB", total: 10 << 30, wantEffMinFree: (10 << 30) / 20},
		{name: "100GiB", total: 100 << 30, wantEffMinFree: defaultMinFree},
	}

	// With default 90%/85% limits and 2 GiB byte floor, every volume size admits
	// at 50% used, trips at 90% used, stays active at 86%, and recovers at 85%.
	for _, tc := range volumes {
		t.Run("pct90_85_"+tc.name, func(t *testing.T) {
			coord := wal.NewNodeWALCoordinator(nil, sim.NewSimClock(time.Unix(1_700_000_000, 0)))
			coord.SetDiskSpaceLimits(defaultMinFree, 90, 85)

			// 50% used -> admitted.
			if full := coord.UpdateDiskSpace(tc.total/2, tc.total); full {
				t.Fatalf("%s at 50%% used: expected diskFull=false", tc.name)
			}
			// 90% used (10% free) -> trips.
			if full := coord.UpdateDiskSpace(tc.total/10, tc.total); !full {
				t.Fatalf("%s at 90%% used: expected diskFull=true", tc.name)
			}
			// 86% used (14% free) -> stays tripped (hysteresis).
			if full := coord.UpdateDiskSpace((tc.total*14)/100, tc.total); !full {
				t.Fatalf("%s at 86%% used: expected diskFull=true (hysteresis)", tc.name)
			}
			// 85% used (15% free, rounded up by 1 if indivisible) -> recovers.
			free85 := (tc.total*15 + 99) / 100
			if full := coord.UpdateDiskSpace(free85, tc.total); full {
				t.Fatalf("%s at 85%% used (free=%d): expected diskFull=false (recovered)", tc.name, free85)
			}
		})
	}

	// With rejectPct=99, recoverPct=98, the effective byte floor min(2 GiB, 5% of total)
	// is the active trigger and recovers cleanly at 1.5x effMinFree.
	for _, tc := range volumes {
		t.Run("floor99_98_"+tc.name, func(t *testing.T) {
			coord := wal.NewNodeWALCoordinator(nil, sim.NewSimClock(time.Unix(1_700_000_000, 0)))
			coord.SetDiskSpaceLimits(defaultMinFree, 99, 98)

			effMin := tc.wantEffMinFree
			recoverMin := effMin + effMin/2

			// At effMin free -> healthy.
			if full := coord.UpdateDiskSpace(effMin, tc.total); full {
				t.Fatalf("%s at free=effMin (%d): expected diskFull=false", tc.name, effMin)
			}
			// 1 byte below effMin -> trips on byte floor (well below 99% used).
			if full := coord.UpdateDiskSpace(effMin-1, tc.total); !full {
				t.Fatalf("%s at free=effMin-1 (%d): expected diskFull=true", tc.name, effMin-1)
			}
			// Just below 1.5x effMin -> stays tripped.
			if full := coord.UpdateDiskSpace(recoverMin-1, tc.total); !full {
				t.Fatalf("%s at free=recoverMin-1 (%d): expected diskFull=true", tc.name, recoverMin-1)
			}
			// At 1.5x effMin -> recovers cleanly.
			if full := coord.UpdateDiskSpace(recoverMin, tc.total); full {
				t.Fatalf("%s at free=recoverMin (%d): expected diskFull=false (recovered)", tc.name, recoverMin)
			}
		})
	}
}

func TestNodeWALCoordinatorDualVolumeIndependentHysteresis(t *testing.T) {
	coord := wal.NewNodeWALCoordinator(nil, sim.NewSimClock(time.Unix(1_700_000_000, 0)))
	coord.SetDiskSpaceLimits(0, 90, 85)

	const (
		walTotal  uint64 = 100 << 30
		dataTotal uint64 = 50 << 30
	)

	// 1. WAL 90% free + DataDir 91% used (9% free) -> DiskFull() == true, snapshot reports DataDir.
	if full := coord.UpdateDiskSpace((walTotal*90)/100, walTotal); full {
		t.Fatalf("WAL 90%% free alone: expected diskFull=false")
	}
	dataFree9 := (dataTotal * 9) / 100
	if full := coord.UpdateDataDiskSpace(dataFree9, dataTotal); !full {
		t.Fatalf("DataDir 91%% used: expected combined diskFull=true")
	}
	if !coord.DiskFull() {
		t.Fatalf("expected DiskFull() == true")
	}
	if free, tot, full := coord.DiskSpaceSnapshot(); free != dataFree9 || tot != dataTotal || !full {
		t.Fatalf("DiskSpaceSnapshot = (%d, %d, %v), want DataDir (%d, %d, true)", free, tot, full, dataFree9, dataTotal)
	}
	if free, tot, full := coord.DataDiskSpaceSnapshot(); free != dataFree9 || tot != dataTotal || !full {
		t.Fatalf("DataDiskSpaceSnapshot = (%d, %d, %v), want (%d, %d, true)", free, tot, full, dataFree9, dataTotal)
	}
	walVol, dataVol := coord.DiskSpaceByVolume()
	if !walVol.Known || walVol.FreeBytes != (walTotal*90)/100 || walVol.TotalBytes != walTotal || walVol.DiskFull {
		t.Fatalf("DiskSpaceByVolume walVol = %+v, want known healthy WAL", walVol)
	}
	if !dataVol.Known || dataVol.FreeBytes != dataFree9 || dataVol.TotalBytes != dataTotal || !dataVol.DiskFull {
		t.Fatalf("DiskSpaceByVolume dataVol = %+v, want known full data", dataVol)
	}

	// Updating healthy WAL again must NOT clear DataDir's tripped state (no cross-flapping).
	if full := coord.UpdateDiskSpace((walTotal*90)/100, walTotal); !full {
		t.Fatalf("healthy WAL update must not clear tripped DataDir")
	}
	if free, tot, full := coord.DiskSpaceSnapshot(); free != dataFree9 || tot != dataTotal || !full {
		t.Fatalf("DiskSpaceSnapshot after healthy WAL = (%d, %d, %v), want DataDir (%d, %d, true)", free, tot, full, dataFree9, dataTotal)
	}

	// DataDir improves to 87% used (13% free) -> still inside DataDir hysteresis band (> 85%).
	dataFree13 := (dataTotal * 13) / 100
	if full := coord.UpdateDataDiskSpace(dataFree13, dataTotal); !full {
		t.Fatalf("DataDir 87%% used: expected combined diskFull=true (independent hysteresis)")
	}

	// DataDir recovers to 84% used (16% free) -> combined DiskFull() == false.
	dataFree16 := (dataTotal * 16) / 100
	if full := coord.UpdateDataDiskSpace(dataFree16, dataTotal); full {
		t.Fatalf("DataDir 84%% used: expected combined diskFull=false")
	}
	if coord.DiskFull() {
		t.Fatalf("expected DiskFull() == false after DataDir recovery")
	}
	if free, tot, full := coord.DataDiskSpaceSnapshot(); free != dataFree16 || tot != dataTotal || full {
		t.Fatalf("DataDiskSpaceSnapshot after recovery = (%d, %d, %v), want (%d, %d, false)", free, tot, full, dataFree16, dataTotal)
	}

	// 2. WAL 91% used (9% free) + DataDir 90% free -> DiskFull() == true, snapshot reports WAL.
	walFree9 := (walTotal * 9) / 100
	dataFree90 := (dataTotal * 90) / 100
	if full := coord.UpdateDataDiskSpace(dataFree90, dataTotal); full {
		t.Fatalf("DataDir 90%% free: expected diskFull=false")
	}
	if full := coord.UpdateDiskSpace(walFree9, walTotal); !full {
		t.Fatalf("WAL 91%% used: expected combined diskFull=true")
	}
	if free, tot, full := coord.DiskSpaceSnapshot(); free != walFree9 || tot != walTotal || !full {
		t.Fatalf("DiskSpaceSnapshot = (%d, %d, %v), want WAL (%d, %d, true)", free, tot, full, walFree9, walTotal)
	}

	// Updating healthy DataDir must NOT clear WAL's tripped state.
	if full := coord.UpdateDataDiskSpace(dataFree90, dataTotal); !full {
		t.Fatalf("healthy DataDir update must not clear tripped WAL")
	}

	// Both trip simultaneously; recovering only WAL must keep DiskFull() == true until DataDir also recovers.
	if full := coord.UpdateDataDiskSpace(dataFree9, dataTotal); !full {
		t.Fatalf("both tripped: expected diskFull=true")
	}
	if full := coord.UpdateDiskSpace((walTotal*90)/100, walTotal); !full {
		t.Fatalf("WAL recovered while DataDir still tripped: expected diskFull=true")
	}
	if full := coord.UpdateDataDiskSpace(dataFree16, dataTotal); full {
		t.Fatalf("both recovered: expected diskFull=false")
	}
}

func TestWALSwapWindowMaxFsyncUS(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	baseFS := sim.NewSimFS(sim.NewRand(8801))
	fs := &clockAdvancingFS{FileStore: baseFS, clk: clk}

	w, err := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(false))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	// Initial window before any fsync is 0.
	if got := w.SwapWindowMaxFsyncUS(); got != 0 {
		t.Fatalf("initial SwapWindowMaxFsyncUS = %d, want 0", got)
	}

	// Window 1: fsyncs of 500 us, 3000 us, 200 us -> window peak = 3000 us, lifetime peak = 3000 us.
	for _, us := range []int64{500, 3000, 200} {
		fs.delayNS.Store(us * int64(time.Microsecond))
		if _, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: []byte("window1"),
		}); err != nil {
			t.Fatalf("Append(us=%d): %v", us, err)
		}
	}
	if got := w.SwapWindowMaxFsyncUS(); got != 3000 {
		t.Fatalf("window 1 SwapWindowMaxFsyncUS = %d, want 3000", got)
	}
	if got := w.Stats().MaxFsyncUS; got != 3000 {
		t.Fatalf("Stats().MaxFsyncUS after window 1 = %d, want 3000", got)
	}

	// Idle window: returns 0 without altering lifetime MaxFsyncUS.
	if got := w.SwapWindowMaxFsyncUS(); got != 0 {
		t.Fatalf("idle window SwapWindowMaxFsyncUS = %d, want 0", got)
	}
	if got := w.Stats().MaxFsyncUS; got != 3000 {
		t.Fatalf("Stats().MaxFsyncUS after idle window = %d, want 3000", got)
	}

	// Window 2: smaller fsyncs (150 us, 400 us, 100 us) -> returns lower peak 400 us,
	// while lifetime Stats().MaxFsyncUS remains 3000 us.
	for _, us := range []int64{150, 400, 100} {
		fs.delayNS.Store(us * int64(time.Microsecond))
		if _, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: []byte("window2"),
		}); err != nil {
			t.Fatalf("Append(us=%d): %v", us, err)
		}
	}
	if got := w.SwapWindowMaxFsyncUS(); got != 400 {
		t.Fatalf("window 2 SwapWindowMaxFsyncUS = %d, want 400", got)
	}
	if got := w.Stats().MaxFsyncUS; got != 3000 {
		t.Fatalf("Stats().MaxFsyncUS after window 2 = %d, want 3000", got)
	}
	if got := w.SwapWindowMaxFsyncUS(); got != 0 {
		t.Fatalf("post-window-2 idle SwapWindowMaxFsyncUS = %d, want 0", got)
	}
}

func TestNodeWALCoordinatorRefreshDiskSpaceWithSimFS(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(2002))
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	w, err := wal.Open(fs,
		wal.WithClock(clk),
		wal.WithPerShardLSN(true),
		wal.WithSegmentBytes(4096),
		wal.WithLZ4(false),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	coord := wal.NewNodeWALCoordinator(w, clk)

	// Unlimited SimFS reports ok=false and never trips DiskFull.
	if free, total, full, ok := coord.RefreshDiskSpace(); ok || full || free != 0 || total != 0 {
		t.Fatalf("unlimited SimFS: RefreshDiskSpace = (%d, %d, %v, %v), want (0, 0, false, false)", free, total, full, ok)
	}
	if coord.DiskFull() {
		t.Fatalf("unlimited SimFS must not trip DiskFull")
	}

	// Configure a 100 KiB simulated disk capacity.
	const capBytes = 100 << 10
	fs.SetCapacityLimit(capBytes)
	coord.SetDiskSpaceLimits(0, 90, 85)

	free, total, full, ok := coord.RefreshDiskSpace()
	if !ok || total != capBytes || full || free == 0 {
		t.Fatalf("initial limited SimFS: RefreshDiskSpace = (%d, %d, %v, %v)", free, total, full, ok)
	}

	// Append WAL records and write a sibling file to push usage past 90% (> 90 KiB used).
	payload := bytes.Repeat([]byte("z"), 1024)
	for i := 0; i < 4; i++ {
		if _, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: payload,
		}); err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
	}

	// Measure current free space and fill a data file so usage reaches ~92% (8 KiB free).
	freeNow, _, _, ok := coord.RefreshDiskSpace()
	if !ok {
		t.Fatalf("expected ok=true with capacity limit")
	}
	fillTarget := int64(freeNow) - (8 << 10)
	if fillTarget <= 0 {
		t.Fatalf("unexpected fillTarget=%d (freeNow=%d)", fillTarget, freeNow)
	}
	filler, err := fs.Open("cold-filler.dat")
	if err != nil {
		t.Fatalf("Open cold-filler.dat: %v", err)
	}
	if _, err := filler.Pwrite(make([]byte, fillTarget), 0); err != nil {
		t.Fatalf("Pwrite cold-filler.dat: %v", err)
	}

	// At ~92% used, RefreshDiskSpace must trip diskFull=true.
	free, total, full, ok = coord.RefreshDiskSpace()
	if !ok || total != capBytes || !full {
		t.Fatalf("at ~92%% used: RefreshDiskSpace = (%d, %d, %v, %v), want full=true ok=true", free, total, full, ok)
	}
	if !coord.DiskFull() {
		t.Fatalf("expected DiskFull() == true")
	}

	// Free 4 KiB (now ~88% used, 12 KiB free): still above 85% recover threshold, must stay tripped.
	if err := filler.Truncate(fillTarget - (4 << 10)); err != nil {
		t.Fatalf("Truncate to ~88%%: %v", err)
	}
	free, total, full, ok = coord.RefreshDiskSpace()
	if !ok || total != capBytes || !full {
		t.Fatalf("at ~88%% used: RefreshDiskSpace = (%d, %d, %v, %v), want full=true (hysteresis)", free, total, full, ok)
	}

	// Close & remove filler (drops usage well below 85%): RefreshDiskSpace must recover.
	if err := filler.Close(); err != nil {
		t.Fatalf("Close cold-filler.dat: %v", err)
	}
	if err := fs.Remove("cold-filler.dat"); err != nil {
		t.Fatalf("Remove cold-filler.dat: %v", err)
	}
	free, total, full, ok = coord.RefreshDiskSpace()
	if !ok || total != capBytes || full {
		t.Fatalf("after removing filler: RefreshDiskSpace = (%d, %d, %v, %v), want full=false ok=true", free, total, full, ok)
	}
	if coord.DiskFull() {
		t.Fatalf("expected DiskFull() == false after recovery")
	}
}

func TestNodeWALCoordinatorSetDiskSpaceLimitsHysteresisAndConcurrency(t *testing.T) {
	coord := wal.NewNodeWALCoordinator(nil, sim.NewSimClock(time.Unix(1_700_000_000, 0)))

	// rejectUsedPct == 1 must clamp to [2, 99] (specifically 2) with recoverUsedPct == 1
	// so recover < reject strictly and hysteresis never collapses.
	const total uint64 = 1000
	for _, tc := range []struct {
		name          string
		reject, recov int
	}{
		{"reject1_recover0", 1, 0},
		{"reject1_recover1", 1, 1},
		{"reject2_recover2", 2, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			coord.SetDiskSpaceLimits(0, tc.reject, tc.recov)
			// Reset latch cleanly with 0% used.
			if full := coord.UpdateDiskSpace(total, total); full {
				t.Fatalf("0%% used: expected diskFull=false")
			}
			// 1.5% used (985 free) is below reject=2% -> must not trip.
			if full := coord.UpdateDiskSpace(985, total); full {
				t.Fatalf("1.5%% used: expected diskFull=false (reject clamped to 2%%)")
			}
			// 2% used (980 free) -> trips at reject=2%.
			if full := coord.UpdateDiskSpace(980, total); !full {
				t.Fatalf("2%% used: expected diskFull=true")
			}
			// 1.5% used (985 free) -> strictly between recover=1% and reject=2%, MUST stay tripped!
			if full := coord.UpdateDiskSpace(985, total); !full {
				t.Fatalf("1.5%% used after trip: expected diskFull=true (strict hysteresis recover=1%% < reject=2%%)")
			}
			// 1% used (990 free) -> recovers at recover=1%.
			if full := coord.UpdateDiskSpace(990, total); full {
				t.Fatalf("1%% used after trip: expected diskFull=false (recovered)")
			}
		})
	}

	// Concurrent SetDiskSpaceLimits + UpdateDiskSpace + readers must be race-free
	// and never observe torn threshold sets.
	//
	// Config A: minFree=0, reject=90, recover=85.
	// Config B: minFree=200, reject=50, recover=40.
	// At free=150, total=1000 (85% used):
	//   - Under Config A, free=150 is NOT tripped and recovers (85% <= 85%).
	//   - Under Config B, free=150 IS tripped (150 < 200 and 85% >= 50%).
	// Both configs are self-consistent; diskMu guarantees atomic updates across
	// all three threshold fields under -race.
	var writersWG, readersWG sync.WaitGroup
	stop := make(chan struct{})
	for g := 0; g < 2; g++ {
		readersWG.Add(1)
		go func() {
			defer readersWG.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_ = coord.UpdateDiskSpace(150, total)
					_ = coord.UpdateDiskSpace(900, total)
					_ = coord.UpdateDataDiskSpace(150, total)
					_ = coord.UpdateDataDiskSpace(900, total)
					_ = coord.DiskFull()
					_, _, _ = coord.DiskSpaceSnapshot()
					_, _, _ = coord.DataDiskSpaceSnapshot()
					_, _ = coord.DiskSpaceByVolume()
				}
			}
		}()
	}
	for g := 0; g < 2; g++ {
		writersWG.Add(1)
		go func(id int) {
			defer writersWG.Done()
			for i := 0; i < 2000; i++ {
				if (i+id)%2 == 0 {
					coord.SetDiskSpaceLimits(0, 90, 85)
				} else {
					coord.SetDiskSpaceLimits(200, 50, 40)
				}
			}
		}(g)
	}

	writersWG.Wait()
	close(stop)
	readersWG.Wait()
}
