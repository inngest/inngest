package sim

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"sync"
	"testing"
	"time"

	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
)

func TestSimClockDeterminismSkewDriftAndPause(t *testing.T) {
	run := func(seed uint64) []string {
		clk := NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
		rng := NewRand(seed)
		var out []string

		for i := 0; i < 20; i++ {
			id := i
			d := rng.DurationRange(0, 10*time.Millisecond)
			clk.AfterFunc(d, func() {
				out = append(out, fmt.Sprintf("%d@%d", id, clk.MonoNow()))
			})
		}
		// Advance 366 days virtually in <1ms!
		clk.Advance(366 * 24 * time.Hour)
		return out
	}

	a := run(42)
	b := run(42)
	if fmt.Sprint(a) != fmt.Sprint(b) || len(a) != 20 {
		t.Fatalf("SimClock not deterministic:\na=%v\nb=%v", a, b)
	}

	// Verify per-node wall-clock skew, monotonic drift, and OS pause stall.
	clk := NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	n1 := clk.NodeClock("exec-1")
	n1.SetWallSkew(40 * time.Second)
	if got := n1.NowMS() - clk.NowMS(); got != 40_000 {
		t.Fatalf("wall skew = %dms, want 40000ms", got)
	}

	// +1% monotonic drift: 1000ms real -> 1010ms node-local monotonic.
	n1.SetMonoDriftPPM(10_000)
	clk.Advance(time.Second)
	if got := n1.MonoNow(); got != 1010*time.Millisecond {
		t.Fatalf("drifted MonoNow = %v, want 1010ms", got)
	}

	// Injected OS pause delays timer firing until after pause ends.
	n1.InjectPause(500 * time.Millisecond)
	fired := false
	n1.AfterFunc(10*time.Millisecond, func() { fired = true })
	clk.Advance(200 * time.Millisecond)
	if fired {
		t.Fatalf("timer fired during injected OS pause")
	}
	clk.Advance(400 * time.Millisecond)
	if !fired {
		t.Fatalf("timer did not fire after OS pause ended")
	}
}

func TestSimFSPowerLossModesBitRotAndENOSPC(t *testing.T) {
	t.Run("DropAllDropsUnfdatasyncedAndUnSyncDired", func(t *testing.T) {
		fs := NewSimFS(NewRand(7))
		f, err := fs.Open("wal-0001")
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if _, err := f.Pwrite([]byte("durable-prefix"), 0); err != nil {
			t.Fatalf("Pwrite 1: %v", err)
		}
		if err := f.Fdatasync(); err != nil {
			t.Fatalf("Fdatasync: %v", err)
		}
		if err := fs.SyncDir(); err != nil {
			t.Fatalf("SyncDir: %v", err)
		}
		// Un-fdatasynced write + un-SyncDir'd new file must vanish on DropAll.
		if _, err := f.Pwrite([]byte("volatile-tail"), 14); err != nil {
			t.Fatalf("Pwrite 2: %v", err)
		}
		f2, _ := fs.Open("unlinked-on-crash")
		_, _ = f2.Pwrite([]byte("ghost"), 0)
		_ = f2.Fdatasync() // No SyncDir!

		fs.Crash(PowerLossDropAll)

		names, _ := fs.List()
		if len(names) != 1 || names[0] != "wal-0001" {
			t.Fatalf("List after crash = %v, want [wal-0001]", names)
		}
		f, _ = fs.Open("wal-0001")
		buf := make([]byte, 32)
		n, err := f.Pread(buf, 0)
		if !errors.Is(err, io.EOF) || string(buf[:n]) != "durable-prefix" {
			t.Fatalf("Pread after crash = (%q, %v), want (%q, EOF)", buf[:n], err, "durable-prefix")
		}
	})

	t.Run("ReorderSubsetAndTornPageSeedDeterministic", func(t *testing.T) {
		runCrash := func(mode PowerLossMode, seed uint64) []byte {
			fs := NewSimFS(NewRand(seed))
			f, _ := fs.Open("blk-0")
			_, _ = f.Pwrite(bytes.Repeat([]byte("A"), 4096), 0)
			_ = f.Fdatasync()
			_ = fs.SyncDir()
			for i := 1; i <= 4; i++ {
				_, _ = f.Pwrite(bytes.Repeat([]byte{byte('A' + i)}, 4096), int64(i*4096))
			}
			fs.Crash(mode)
			return fs.DurableSnapshot()["blk-0"]
		}
		// ReorderSubset is identical for the same seed.
		r1 := runCrash(PowerLossReorderSubset, 99)
		r2 := runCrash(PowerLossReorderSubset, 99)
		if !bytes.Equal(r1, r2) {
			t.Fatalf("PowerLossReorderSubset not seed-deterministic")
		}
		// TornPage is identical for the same seed and extends beyond page 0
		// with a realistic mix of new sectors and unwritten 0x00 sectors.
		t1 := runCrash(PowerLossTornPage, 99)
		t2 := runCrash(PowerLossTornPage, 99)
		if !bytes.Equal(t1, t2) {
			t.Fatalf("PowerLossTornPage not seed-deterministic")
		}
		if len(t1) <= 4096 {
			t.Fatalf("expected torn pending page to extend beyond page 0, got len=%d", len(t1))
		}
		// Inspect the last 4096-byte torn page: every 512B sector must be
		// either all the written byte ('B'..'E') or all 0x00 (no random noise),
		// with at least one new sector and at least one zero sector.
		tornPage := t1[len(t1)-4096:]
		var newSec, zeroSec int
		var writtenByte byte
		for sec := 0; sec < 8; sec++ {
			chunk := tornPage[sec*512 : (sec+1)*512]
			b0 := chunk[0]
			for _, b := range chunk[1:] {
				if b != b0 {
					t.Fatalf("torn append sector %d had mixed/random bytes: %x vs %x", sec, b0, b)
				}
			}
			switch b0 {
			case 0x00:
				zeroSec++
			case 'B', 'C', 'D', 'E':
				if writtenByte == 0 {
					writtenByte = b0
				} else if b0 != writtenByte {
					t.Fatalf("torn append page mixed different write bytes: %c vs %c", writtenByte, b0)
				}
				newSec++
			default:
				t.Fatalf("torn append sector %d contained unexpected garbage byte 0x%02x", sec, b0)
			}
		}
		if newSec == 0 || zeroSec == 0 {
			t.Fatalf("expected mix of new and zero sectors in torn append page, got new=%d zero=%d", newSec, zeroSec)
		}

		// Overwriting an existing durable 4 KiB page of 'A' with 'B' under
		// PowerLossTornPage must leave a strict mix of old ('A') and new ('B')
		// 512-byte sectors with zero random garbage bytes.
		fsOv := NewSimFS(NewRand(123))
		fOv, _ := fsOv.Open("page")
		_, _ = fOv.Pwrite(bytes.Repeat([]byte{'A'}, 4096), 0)
		_ = fOv.Fdatasync()
		_ = fsOv.SyncDir()
		_, _ = fOv.Pwrite(bytes.Repeat([]byte{'B'}, 4096), 0)
		fsOv.Crash(PowerLossTornPage)
		ovSnap := fsOv.DurableSnapshot()["page"]
		if len(ovSnap) != 4096 {
			t.Fatalf("torn overwrite len = %d, want 4096", len(ovSnap))
		}
		var oldSec, updSec int
		for sec := 0; sec < 8; sec++ {
			chunk := ovSnap[sec*512 : (sec+1)*512]
			b0 := chunk[0]
			for _, b := range chunk[1:] {
				if b != b0 {
					t.Fatalf("torn overwrite sector %d had mixed bytes: %x vs %x", sec, b0, b)
				}
			}
			switch b0 {
			case 'A':
				oldSec++
			case 'B':
				updSec++
			default:
				t.Fatalf("torn overwrite sector %d contained garbage byte 0x%02x", sec, b0)
			}
		}
		if oldSec == 0 || updSec == 0 {
			t.Fatalf("expected mix of old ('A') and new ('B') sectors, got old=%d new=%d", oldSec, updSec)
		}
	})

	t.Run("BitRotAndENOSPC", func(t *testing.T) {
		fs := NewSimFS(NewRand(11))
		fs.SetCapacityLimit(1024)
		f, _ := fs.Open("b1")
		if _, err := f.Pwrite(bytes.Repeat([]byte{0x55}, 512), 0); err != nil {
			t.Fatalf("Pwrite 512: %v", err)
		}
		if _, err := f.Pwrite(bytes.Repeat([]byte{0x55}, 1024), 512); !errors.Is(err, ErrNoSpace) {
			t.Fatalf("Pwrite past limit err = %v, want ErrNoSpace", err)
		}
		fs.InjectBitRot("b1", 10, 0xFF)
		buf := make([]byte, 32)
		_, _ = f.Pread(buf, 0)
		if buf[10] != (0x55 ^ 0xFF) || buf[9] != 0x55 {
			t.Fatalf("BitRot did not flip exact target byte: buf[9]=%x buf[10]=%x", buf[9], buf[10])
		}
		if err := fs.Remove("nonexistent"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("Remove(nonexistent) err = %v, want os.ErrNotExist", err)
		}
	})

	t.Run("RenamePowerLossSemanticsAndOSFileStore", func(t *testing.T) {
		fs := NewSimFS(NewRand(21))
		// Persist v1 checkpoint.
		f1, _ := fs.Open("ckpt.bin")
		_, _ = f1.Pwrite([]byte("v1-durable"), 0)
		_ = f1.Fdatasync()
		_ = fs.SyncDir()

		// Write v2 to tmp + Fdatasync + Rename WITHOUT SyncDir -> must roll back to v1 on crash.
		f2, _ := fs.Open("ckpt.tmp")
		_, _ = f2.Pwrite([]byte("v2-unsyncdired"), 0)
		_ = f2.Fdatasync()
		if err := fs.Rename("ckpt.tmp", "ckpt.bin"); err != nil {
			t.Fatalf("Rename 1: %v", err)
		}
		fs.Crash(PowerLossDropAll)
		snap := fs.DurableSnapshot()
		if string(snap["ckpt.bin"]) != "v1-durable" || len(snap) != 1 {
			t.Fatalf("un-SyncDired Rename did not roll back: %+v", snap)
		}

		// Write v3 + Fdatasync + Rename + SyncDir -> survives crash atomically.
		f3, _ := fs.Open("ckpt.tmp")
		_, _ = f3.Pwrite([]byte("v3-durable"), 0)
		_ = f3.Fdatasync()
		_ = fs.Rename("ckpt.tmp", "ckpt.bin")
		_ = fs.SyncDir()
		fs.Crash(PowerLossDropAll)
		snap = fs.DurableSnapshot()
		if string(snap["ckpt.bin"]) != "v3-durable" || len(snap) != 1 {
			t.Fatalf("SyncDired Rename did not persist: %+v", snap)
		}

		// Write v4 WITHOUT Fdatasync + Rename + SyncDir -> target exists with 0 bytes on DropAll.
		f4, _ := fs.Open("ckpt.tmp")
		_, _ = f4.Pwrite([]byte("v4-no-fdatasync"), 0)
		_ = fs.Rename("ckpt.tmp", "ckpt.bin")
		_ = fs.SyncDir()
		fs.Crash(PowerLossDropAll)
		snap = fs.DurableSnapshot()
		if len(snap["ckpt.bin"]) != 0 {
			t.Fatalf("un-Fdatasynced Rename unexpectedly persisted bytes: %q", snap["ckpt.bin"])
		}

		// Rename of missing file returns os.ErrNotExist.
		if err := fs.Rename("missing", "dst"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("Rename(missing) err = %v, want os.ErrNotExist", err)
		}

		// Smoke test OSFileStore.Rename on real filesystem.
		osfs, err := NewOSFileStore(t.TempDir())
		if err != nil {
			t.Fatalf("NewOSFileStore: %v", err)
		}
		of, err := osfs.Open("a.tmp")
		if err != nil {
			t.Fatalf("osfs.Open: %v", err)
		}
		_, _ = of.Pwrite([]byte("hello"), 0)
		_ = of.Fdatasync()
		_ = of.Close()
		if err := osfs.Rename("a.tmp", "a.bin"); err != nil {
			t.Fatalf("osfs.Rename: %v", err)
		}
		_ = osfs.SyncDir()
		names, err := osfs.List()
		if err != nil || len(names) != 1 || names[0] != "a.bin" {
			t.Fatalf("osfs.List = (%v, %v), want [a.bin]", names, err)
		}
	})
}

func TestSimNetAsymmetricPartitionZoneBrownoutAndFIFO(t *testing.T) {
	clk := NewSimClock(time.Time{})
	net := NewSimNet(clk, NewRand(2026))

	var recvA, recvB []string
	net.RegisterNode("A", "az-1", func(from string, stream uint32, msg any) {
		recvA = append(recvA, fmt.Sprintf("%s:%d:%v@%d", from, stream, msg, clk.MonoNow()))
	})
	net.RegisterNode("B", "az-2", func(from string, stream uint32, msg any) {
		recvB = append(recvB, fmt.Sprintf("%s:%d:%v@%d", from, stream, msg, clk.MonoNow()))
	})

	// Asymmetric partition: A->B blocked, B->A open.
	net.PartitionOneWay("A", "B")
	if err := net.Send("A", "B", 1, "blocked"); !errors.Is(err, ErrLinkPartitioned) {
		t.Fatalf("A->B err = %v, want ErrLinkPartitioned", err)
	}
	if err := net.Send("B", "A", 1, "allowed"); err != nil {
		t.Fatalf("B->A err = %v, want nil", err)
	}
	clk.Advance(10 * time.Millisecond)
	if len(recvA) != 1 || len(recvB) != 0 {
		t.Fatalf("asymmetric partition failed: recvA=%v recvB=%v", recvA, recvB)
	}

	// Heal + inject cross-AZ brownout (15ms) and verify per-stream FIFO.
	net.HealOneWay("A", "B")
	net.SetZoneDelay("az-1", "az-2", 15*time.Millisecond, 5*time.Millisecond)
	for i := 0; i < 5; i++ {
		if err := net.Send("A", "B", 7, i); err != nil {
			t.Fatalf("Send %d: %v", i, err)
		}
	}
	// At +10ms nothing should have arrived yet (15ms base zone brownout).
	clk.Advance(10 * time.Millisecond)
	if len(recvB) != 0 {
		t.Fatalf("delivered before 15ms cross-AZ brownout: %v", recvB)
	}
	clk.Advance(50 * time.Millisecond)
	if len(recvB) != 5 {
		t.Fatalf("expected 5 FIFO messages, got %v", recvB)
	}

	// Stall & Unstall releases buffered packets cleanly without deadlock.
	net.StallLink("A", "B")
	_ = net.Send("A", "B", 7, "stalled-1")
	clk.Advance(50 * time.Millisecond)
	if len(recvB) != 5 {
		t.Fatalf("delivered while stalled: %v", recvB)
	}
	net.UnstallLink("A", "B")
	clk.Advance(50 * time.Millisecond)
	if len(recvB) != 6 {
		t.Fatalf("not delivered after UnstallLink: %v", recvB)
	}
}

func TestPoisonFillAndCheck(t *testing.T) {
	buf := make([]byte, 64)
	PoisonFill(buf)
	if !IsPoisoned(buf) {
		t.Fatalf("expected IsPoisoned == true after PoisonFill")
	}
	buf[17] = 0x00
	if IsPoisoned(buf) {
		t.Fatalf("expected IsPoisoned == false after overwrite")
	}
}

func TestOracleConformance(t *testing.T) {
	RunConformance(t, func(_ *testing.T, clock *SimClock, rng *Rand, pd PauseDeleteRecorder) statev2.RunService {
		return NewOracle(clock, rng, WithPauseDeleter(pd))
	})
}

func TestDifferentialFuzzDeterministic(t *testing.T) {
	// Verify Oracle against an independent Oracle across multiple seeds, and
	// prove that running the same seed twice yields bit-for-bit identical traces.
	for _, seed := range []uint64{1, 42, 1337, 987654321} {
		h1 := RunDifferentialFuzz(t, FuzzConfig{
			Seed:    seed,
			Ops:     400,
			MaxRuns: 12,
		}, func(_ *testing.T, clock *SimClock, rng *Rand, pd PauseDeleteRecorder) statev2.RunService {
			return NewOracle(clock, rng, WithPauseDeleter(pd))
		})
		h2 := RunDifferentialFuzz(t, FuzzConfig{
			Seed:    seed,
			Ops:     400,
			MaxRuns: 12,
		}, func(_ *testing.T, clock *SimClock, rng *Rand, pd PauseDeleteRecorder) statev2.RunService {
			return NewOracle(clock, rng, WithPauseDeleter(pd))
		})
		if h1 != h2 {
			t.Fatalf("seed=%d non-deterministic transcript hash: %s vs %s", seed, h1, h2)
		}
	}
}

func TestSimWorldSeedReproducibility(t *testing.T) {
	runWorld := func(seed uint64) string {
		w := NewSimWorld(seed, time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
		for _, spec := range []struct{ id, az string }{
			{"n1", "az-1"}, {"n2", "az-2"}, {"n3", "az-3"},
		} {
			nodeID := spec.id
			w.AddNode(nodeID, spec.az, func(from string, stream uint32, msg any) {
				w.Record("recv node=%s from=%s s=%d msg=%v", nodeID, from, stream, msg)
			})
		}
		w.ScheduleFault(FaultEvent{At: 10 * time.Millisecond, Kind: FaultPartitionOneWay, NodeA: "n1", NodeB: "n2"})
		w.ScheduleFault(FaultEvent{At: 20 * time.Millisecond, Kind: FaultZoneBrownout, ZoneA: "az-1", ZoneB: "az-3", Duration: 15 * time.Millisecond, Jitter: 5 * time.Millisecond})
		w.ScheduleFault(FaultEvent{At: 25 * time.Millisecond, Kind: FaultDiskCrash, NodeA: "n2", Crash: PowerLossTornPage})
		w.ScheduleFault(FaultEvent{At: 30 * time.Millisecond, Kind: FaultHealAll})

		f, _ := w.Node("n2").FS.Open("wal-0")
		_, _ = f.Pwrite(bytes.Repeat([]byte("X"), 4096), 0)
		_ = f.Fdatasync()
		_ = w.Node("n2").FS.SyncDir()
		_, _ = f.Pwrite(bytes.Repeat([]byte("Y"), 4096), 4096)

		for i := 0; i < 8; i++ {
			_ = w.Net.Send("n1", "n2", 1, i)
			_ = w.Net.Send("n1", "n3", 1, i)
			w.Clock.Advance(5 * time.Millisecond)
		}
		w.Clock.Advance(100 * time.Millisecond)
		w.Record("n2_wal_len=%d", len(w.Node("n2").FS.DurableSnapshot()["wal-0"]))
		return w.TranscriptHash()
	}

	h1 := runWorld(20260401)
	h2 := runWorld(20260401)
	h3 := runWorld(20260402)
	if h1 != h2 {
		t.Fatalf("SimWorld same seed diverged: %s vs %s", h1, h2)
	}
	if h1 == h3 {
		t.Fatalf("SimWorld different seeds produced identical hash %s", h1)
	}
}

func TestOracleVerifyConservation(t *testing.T) {
	o := NewOracle(NewSimClock(time.Time{}), NewRand(7))
	ctx := context.Background()
	id := makeRunID(NewRand(7), NewSimClock(time.Time{}))
	if _, err := o.Create(ctx, basicCreateState(id, NewSimClock(time.Time{}))); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if o.ResourceStats().LiveRuns != 1 {
		t.Fatalf("LiveRuns = %d, want 1", o.ResourceStats().LiveRuns)
	}
	_ = o.Delete(ctx, id)
	if err := VerifyConservation(o); err != nil {
		t.Fatalf("VerifyConservation: %v", err)
	}
}

func TestNodeClockOverflowFreeLongDurations(t *testing.T) {
	clk := NewSimClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	n0 := clk.NodeClock("n0")
	nFast := clk.NodeClock("nFast")
	nSlow := clk.NodeClock("nSlow")
	nFast.SetMonoDriftPPM(10_000)  // +1%
	nSlow.SetMonoDriftPPM(-10_000) // -1%

	var fired0At, firedFastAt time.Duration
	n0.AfterFunc(24*time.Hour, func() { fired0At = clk.MonoNow() })
	nFast.AfterFunc(24*time.Hour, func() { firedFastAt = clk.MonoNow() })

	// neither 24h timer fires at t=0 or at 23h.  if the drift scaling overflows
	// int64, they fire early.
	clk.Advance(23 * time.Hour)
	if fired0At != 0 || firedFastAt != 0 {
		t.Fatalf("24h timer fired prematurely: n0=%v nFast=%v", fired0At, firedFastAt)
	}
	clk.Advance(2 * time.Hour)
	if fired0At != 24*time.Hour {
		t.Fatalf("n0 24h timer fired at %v, want 24h", fired0At)
	}
	// At +1% drift, 24h node-local time is 24h / 1.01 ≈ 23h45m44.55s parent time.
	wantFast := time.Duration(scaleDuration(int64(24*time.Hour), 1_000_000, 1_010_000))
	if firedFastAt != wantFast {
		t.Fatalf("nFast 24h timer fired at %v, want %v", firedFastAt, wantFast)
	}

	// Advance across 366 virtual days and verify MonoNow never wraps.
	prevFast := nFast.MonoNow()
	prevSlow := nSlow.MonoNow()
	for day := 0; day < 366; day++ {
		clk.Advance(24 * time.Hour)
		curFast := nFast.MonoNow()
		curSlow := nSlow.MonoNow()
		if curFast <= prevFast {
			t.Fatalf("day %d: nFast.MonoNow wrapped or stalled: %v -> %v", day, prevFast, curFast)
		}
		if curSlow <= prevSlow {
			t.Fatalf("day %d: nSlow.MonoNow wrapped or stalled: %v -> %v", day, prevSlow, curSlow)
		}
		prevFast = curFast
		prevSlow = curSlow
	}
	totalParent := clk.MonoNow()
	wantFastTotal := time.Duration(scaleDuration(int64(totalParent), 1_010_000, 1_000_000))
	if got := nFast.MonoNow(); got != wantFastTotal {
		t.Fatalf("nFast.MonoNow after 366d+25h = %v, want %v", got, wantFastTotal)
	}
}

func TestNodeClockTimerResetAndPreExistingPause(t *testing.T) {
	t.Run("ResetRespectsDriftAndPause", func(t *testing.T) {
		clk := NewSimClock(time.Time{})
		n := clk.NodeClock("n1")
		n.SetMonoDriftPPM(100_000) // +10% fast: 110ms local == 100ms parent

		var firedAt time.Duration
		tm := n.AfterFunc(time.Hour, func() { firedAt = clk.MonoNow() })
		if !tm.Reset(110 * time.Millisecond) {
			t.Fatalf("Reset on active timer returned false")
		}
		clk.Advance(99 * time.Millisecond)
		if firedAt != 0 {
			t.Fatalf("reset timer fired too early at %v", firedAt)
		}
		clk.Advance(2 * time.Millisecond)
		if firedAt != 100*time.Millisecond {
			t.Fatalf("reset timer fired at %v, want 100ms (110ms @ +10%% drift)", firedAt)
		}

		// Reset during an active pause must not fire before pause ends.
		firedAt = 0
		n.InjectPause(200 * time.Millisecond)
		tm.Reset(10 * time.Millisecond)
		clk.Advance(150 * time.Millisecond)
		if firedAt != 0 {
			t.Fatalf("reset timer fired during pause at %v", firedAt)
		}
		clk.Advance(100 * time.Millisecond)
		if firedAt != 301*time.Millisecond {
			t.Fatalf("reset timer after pause fired at %v, want 301ms", firedAt)
		}
	})

	t.Run("PreExistingTimerDeferredByInjectPause", func(t *testing.T) {
		clk := NewSimClock(time.Time{})
		n := clk.NodeClock("n1")

		var firedEarlyAt, firedAfterShortPauseAt time.Duration
		n.AfterFunc(100*time.Millisecond, func() { firedEarlyAt = clk.MonoNow() })
		n.AfterFunc(500*time.Millisecond, func() { firedAfterShortPauseAt = clk.MonoNow() })

		clk.Advance(50 * time.Millisecond)
		// Pause from t=50ms until t=250ms: covers the 100ms timer, ends before the 500ms timer.
		n.InjectPause(200 * time.Millisecond)

		clk.Advance(150 * time.Millisecond) // t=200ms (still paused)
		if firedEarlyAt != 0 {
			t.Fatalf("pre-existing timer fired during pause at %v", firedEarlyAt)
		}

		// Step should advance to t=250ms and fire the deferred timer.
		if !clk.Step() {
			t.Fatalf("Step returned false, expected deferred timer")
		}
		if firedEarlyAt != 250*time.Millisecond {
			t.Fatalf("deferred timer fired at %v, want 250ms", firedEarlyAt)
		}

		// Second timer at 500ms must NOT have been pulled backward to 250ms.
		if firedAfterShortPauseAt != 0 {
			t.Fatalf("later timer fired prematurely at %v", firedAfterShortPauseAt)
		}
		if !clk.Step() {
			t.Fatalf("Step returned false, expected 500ms timer")
		}
		if firedAfterShortPauseAt != 500*time.Millisecond {
			t.Fatalf("later timer fired at %v, want 500ms", firedAfterShortPauseAt)
		}
	})
}

func TestSimClockOnAdvanceLockstep(t *testing.T) {
	clk := NewSimClock(time.Time{})
	var hookTotal time.Duration
	clk.OnAdvance(func(d time.Duration) {
		hookTotal += d
	})

	var seenInCallbacks []time.Duration
	clk.AfterFunc(30*time.Millisecond, func() {
		if hookTotal != clk.MonoNow() {
			t.Errorf("at 30ms callback: hookTotal=%v != MonoNow=%v", hookTotal, clk.MonoNow())
		}
		seenInCallbacks = append(seenInCallbacks, hookTotal)
	})
	clk.AfterFunc(70*time.Millisecond, func() {
		if hookTotal != clk.MonoNow() {
			t.Errorf("at 70ms callback: hookTotal=%v != MonoNow=%v", hookTotal, clk.MonoNow())
		}
		seenInCallbacks = append(seenInCallbacks, hookTotal)
	})

	clk.Advance(100 * time.Millisecond)
	if hookTotal != 100*time.Millisecond {
		t.Fatalf("after Advance(100ms): hookTotal=%v, want 100ms", hookTotal)
	}
	if len(seenInCallbacks) != 2 || seenInCallbacks[0] != 30*time.Millisecond || seenInCallbacks[1] != 70*time.Millisecond {
		t.Fatalf("callback lockstep deltas = %v, want [30ms 70ms]", seenInCallbacks)
	}

	// Step and Drain must also keep OnAdvance hooks in lockstep.
	clk.AfterFunc(25*time.Millisecond, func() {
		if hookTotal != clk.MonoNow() {
			t.Errorf("in Step callback: hookTotal=%v != MonoNow=%v", hookTotal, clk.MonoNow())
		}
	})
	clk.AfterFunc(60*time.Millisecond, func() {
		if hookTotal != clk.MonoNow() {
			t.Errorf("in Drain callback: hookTotal=%v != MonoNow=%v", hookTotal, clk.MonoNow())
		}
	})
	if !clk.Step() {
		t.Fatalf("Step returned false")
	}
	if hookTotal != 125*time.Millisecond {
		t.Fatalf("after Step: hookTotal=%v, want 125ms", hookTotal)
	}
	if n := clk.Drain(10); n != 1 {
		t.Fatalf("Drain fired %d, want 1", n)
	}
	if hookTotal != 160*time.Millisecond {
		t.Fatalf("after Drain: hookTotal=%v, want 160ms", hookTotal)
	}
}

func TestSimFSOrderedPendingLogAndTruncateFaults(t *testing.T) {
	t.Run("OrderedPendingLogReorderAndTornPage", func(t *testing.T) {
		sawTruncated := false
		for seed := uint64(1); seed <= 32; seed++ {
			fs := NewSimFS(NewRand(seed))
			f, _ := fs.Open("seg")
			_, _ = f.Pwrite([]byte("initial-data"), 0)
			_ = f.Fdatasync()
			_ = fs.SyncDir()

			// Pending write followed by pending truncate to 4 bytes.
			_, _ = f.Pwrite([]byte("XXXXXXXXXXXX"), 0)
			_ = f.Truncate(4)

			fs.Crash(PowerLossReorderSubset)
			snap := fs.DurableSnapshot()["seg"]
			// Because opTrunc comes after opWrite, if length is 4 the earlier
			// 12-byte write cannot have resurfaced past it.
			if len(snap) == 4 {
				sawTruncated = true
			} else if len(snap) != 12 {
				t.Fatalf("seed=%d unexpected length after ReorderSubset: %d", seed, len(snap))
			}
		}
		if !sawTruncated {
			t.Fatalf("expected at least one seed to apply pending truncate")
		}

		// PowerLossTornPage with only a pending truncate must not panic or corrupt.
		fs := NewSimFS(NewRand(5))
		f, _ := fs.Open("trunc-only")
		_, _ = f.Pwrite([]byte("hello"), 0)
		_ = f.Fdatasync()
		_ = fs.SyncDir()
		_ = f.Truncate(2)
		fs.Crash(PowerLossTornPage)
		if got := string(fs.DurableSnapshot()["trunc-only"]); got != "hello" {
			t.Fatalf("trunc-only TornPage snapshot = %q, want %q", got, "hello")
		}
	})

	t.Run("TruncateWriteFaultAndCapacity", func(t *testing.T) {
		fs := NewSimFS(NewRand(3))
		fs.SetCapacityLimit(64)
		f, _ := fs.Open("t")
		_, _ = f.Pwrite(bytes.Repeat([]byte("a"), 32), 0)

		fs.InjectWriteError(ErrInjectedIO, 1)
		if err := f.Truncate(16); !errors.Is(err, ErrInjectedIO) {
			t.Fatalf("Truncate with write fault = %v, want ErrInjectedIO", err)
		}
		if err := f.Truncate(128); !errors.Is(err, ErrNoSpace) {
			t.Fatalf("extending Truncate past cap = %v, want ErrNoSpace", err)
		}
		if err := f.Truncate(64); err != nil {
			t.Fatalf("extending Truncate to exact cap = %v, want nil", err)
		}
		if err := f.Truncate(8); err != nil {
			t.Fatalf("shrinking Truncate = %v, want nil", err)
		}
	})
}

func TestSimFSZeroLenPwriteAndUnlinkedCapacity(t *testing.T) {
	fs := NewSimFS(NewRand(9))
	fs.SetCapacityLimit(1024)

	f, _ := fs.Open("empty")
	if n, err := f.Pwrite(nil, 4096); err != nil || n != 0 {
		t.Fatalf("zero-len Pwrite = (%d, %v), want (0, nil)", n, err)
	}
	sz, err := f.Size()
	if err != nil || sz != 0 {
		t.Fatalf("Size after zero-len Pwrite = (%d, %v), want (0, nil)", sz, err)
	}
	// Zero-len Pwrite still respects injected write errors.
	fs.InjectWriteError(ErrInjectedIO, 1)
	if _, err := f.Pwrite(nil, 0); !errors.Is(err, ErrInjectedIO) {
		t.Fatalf("zero-len Pwrite with write error = %v, want ErrInjectedIO", err)
	}
	_ = f.Close()

	// Unlinked open inode must continue counting toward SetCapacityLimit until closed.
	fa, _ := fs.Open("a")
	if _, err := fa.Pwrite(bytes.Repeat([]byte{1}, 600), 0); err != nil {
		t.Fatalf("Pwrite a: %v", err)
	}
	if err := fs.Remove("a"); err != nil {
		t.Fatalf("Remove a: %v", err)
	}
	fb, _ := fs.Open("b")
	if _, err := fb.Pwrite(bytes.Repeat([]byte{2}, 600), 0); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("Pwrite b while unlinked a is open = %v, want ErrNoSpace", err)
	}
	_ = fa.Close()
	if _, err := fb.Pwrite(bytes.Repeat([]byte{2}, 600), 0); err != nil {
		t.Fatalf("Pwrite b after closing unlinked a = %v, want nil", err)
	}
}

func TestSimFSSyncDirErrorInjection(t *testing.T) {
	fs := NewSimFS(NewRand(12))
	f, _ := fs.Open("newfile")
	_, _ = f.Pwrite([]byte("data"), 0)
	_ = f.Fdatasync()

	fs.InjectSyncError(ErrInjectedIO, 1)
	if err := fs.SyncDir(); !errors.Is(err, ErrInjectedIO) {
		t.Fatalf("SyncDir with sync error = %v, want ErrInjectedIO", err)
	}
	// Failed SyncDir must not have persisted the directory entry.
	fs.Crash(PowerLossDropAll)
	names, _ := fs.List()
	if len(names) != 0 {
		t.Fatalf("List after failed SyncDir + Crash = %v, want empty", names)
	}
}

func TestSimFSInodeScopedBitRotAndCrashEpoch(t *testing.T) {
	fs := NewSimFS(NewRand(13))
	f, _ := fs.Open("orig")
	_, _ = f.Pwrite(bytes.Repeat([]byte{0xAA}, 32), 0)
	_ = f.Fdatasync()
	_ = fs.SyncDir()

	// Bit-rot follows Rename onto the same inode.
	fs.InjectBitRot("orig", 5, 0xFF)
	if err := fs.Rename("orig", "moved"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	fm, _ := fs.Open("moved")
	buf := make([]byte, 32)
	if _, err := fm.Pread(buf, 0); err != nil {
		t.Fatalf("Pread moved: %v", err)
	}
	if buf[5] != (0xAA ^ 0xFF) {
		t.Fatalf("bit-rot did not follow Rename: got %x", buf[5])
	}

	// Removing and creating a new file with the same name must NOT inherit old bit-rot.
	_ = fs.Remove("moved")
	fn, _ := fs.Open("moved")
	_, _ = fn.Pwrite(bytes.Repeat([]byte{0xAA}, 32), 0)
	if _, err := fn.Pread(buf, 0); err != nil {
		t.Fatalf("Pread recreated: %v", err)
	}
	if buf[5] != 0xAA {
		t.Fatalf("bit-rot leaked onto recreated file: got %x", buf[5])
	}

	// Crash invalidates pre-crash handles and protects OpenHandles count.
	fs.Crash(PowerLossDropAll)
	if _, err := f.Pread(buf, 0); !errors.Is(err, ErrFileClosed) {
		t.Fatalf("pre-crash Pread = %v, want ErrFileClosed", err)
	}
	if _, err := f.Pwrite([]byte("x"), 0); !errors.Is(err, ErrFileClosed) {
		t.Fatalf("pre-crash Pwrite = %v, want ErrFileClosed", err)
	}
	if err := f.Fdatasync(); !errors.Is(err, ErrFileClosed) {
		t.Fatalf("pre-crash Fdatasync = %v, want ErrFileClosed", err)
	}
	if err := f.Truncate(1); !errors.Is(err, ErrFileClosed) {
		t.Fatalf("pre-crash Truncate = %v, want ErrFileClosed", err)
	}
	if _, err := f.Size(); !errors.Is(err, ErrFileClosed) {
		t.Fatalf("pre-crash Size = %v, want ErrFileClosed", err)
	}

	post, _ := fs.Open("orig")
	_ = f.Close() // Closing stale pre-crash handle must not decrement post-crash OpenHandles.
	if got := fs.Stats().OpenHandles; got != 1 {
		t.Fatalf("OpenHandles after stale Close = %d, want 1", got)
	}
	// ClearBitRot clears mask on live inode.
	fs.ClearBitRot("orig")
	if _, err := post.Pread(buf, 0); err != nil {
		t.Fatalf("post-crash Pread after ClearBitRot: %v", err)
	}
	if buf[5] != 0xAA {
		t.Fatalf("ClearBitRot did not clear bit-rot: got %x", buf[5])
	}
	_ = post.Close()
}

func TestSimFSAlignedIO(t *testing.T) {
	fs := NewSimFS(NewRand(14))
	fs.SetRequireAlignedIO(4096)
	f, _ := fs.Open("direct")

	page := bytes.Repeat([]byte{0x42}, 4096)
	if _, err := f.Pwrite(page[:512], 0); !errors.Is(err, ErrUnalignedIO) {
		t.Fatalf("unaligned len Pwrite = %v, want ErrUnalignedIO", err)
	}
	if _, err := f.Pwrite(page, 512); !errors.Is(err, ErrUnalignedIO) {
		t.Fatalf("unaligned off Pwrite = %v, want ErrUnalignedIO", err)
	}
	if _, err := f.Pwrite(page, 4096); err != nil {
		t.Fatalf("aligned Pwrite = %v, want nil", err)
	}

	buf := make([]byte, 4096)
	if _, err := f.Pread(buf[:512], 4096); !errors.Is(err, ErrUnalignedIO) {
		t.Fatalf("unaligned len Pread = %v, want ErrUnalignedIO", err)
	}
	if _, err := f.Pread(buf, 512); !errors.Is(err, ErrUnalignedIO) {
		t.Fatalf("unaligned off Pread = %v, want ErrUnalignedIO", err)
	}
	if _, err := f.Pread(buf, 4096); err != nil || !bytes.Equal(buf, page) {
		t.Fatalf("aligned Pread failed: err=%v", err)
	}

	// Disabling alignment allows unaligned reads/writes again.
	fs.SetRequireAlignedIO(0)
	if _, err := f.Pwrite([]byte("ok"), 3); err != nil {
		t.Fatalf("unaligned Pwrite after disabling = %v, want nil", err)
	}
}

func TestSimNetIncarnationZeroDelayAndConcurrentSend(t *testing.T) {
	t.Run("IncarnationDropsStalePacketsOnRestart", func(t *testing.T) {
		clk := NewSimClock(time.Time{})
		net := NewSimNet(clk, NewRand(101))
		var recvB []any
		net.RegisterNode("A", "az-1", nil)
		net.RegisterNode("B", "az-2", func(_ string, _ uint32, msg any) {
			recvB = append(recvB, msg)
		})
		net.SetLinkDelay("A", "B", 10*time.Millisecond, 0)

		// 1. Receiver killed & restarted while packet is in flight.
		if err := net.Send("A", "B", 1, "stale-for-B"); err != nil {
			t.Fatalf("Send 1: %v", err)
		}
		clk.Advance(2 * time.Millisecond)
		net.KillNode("B")
		net.RestartNode("B", func(_ string, _ uint32, msg any) {
			recvB = append(recvB, msg)
		})
		net.SetLinkDelay("A", "B", 1*time.Millisecond, 0)
		if err := net.Send("A", "B", 1, "fresh-for-B"); err != nil {
			t.Fatalf("Send 2: %v", err)
		}
		clk.Advance(50 * time.Millisecond)
		if len(recvB) != 1 || recvB[0] != "fresh-for-B" {
			t.Fatalf("receiver restart got %v, want [fresh-for-B]", recvB)
		}

		// 2. Sender killed & restarted while packet is in flight: already-emitted
		// packets on the wire can still reach a live receiver, alongside new packets.
		recvB = nil
		net.SetLinkDelay("A", "B", 10*time.Millisecond, 0)
		if err := net.Send("A", "B", 1, "in-flight-from-A"); err != nil {
			t.Fatalf("Send 3: %v", err)
		}
		clk.Advance(2 * time.Millisecond)
		net.KillNode("A")
		net.RestartNode("A", nil)
		net.SetLinkDelay("A", "B", 1*time.Millisecond, 0)
		if err := net.Send("A", "B", 1, "fresh-from-A"); err != nil {
			t.Fatalf("Send 4: %v", err)
		}
		clk.Advance(50 * time.Millisecond)
		if len(recvB) != 2 || recvB[0] != "fresh-from-A" || recvB[1] != "in-flight-from-A" {
			t.Fatalf("sender restart got %v, want [fresh-from-A in-flight-from-A]", recvB)
		}
	})

	t.Run("SetLinkDelayZeroOverridesZoneAndDefault", func(t *testing.T) {
		clk := NewSimClock(time.Time{})
		net := NewSimNet(clk, NewRand(102))
		var deliveredAt time.Duration = -1
		net.RegisterNode("A", "az-1", nil)
		net.RegisterNode("B", "az-2", func(_ string, _ uint32, _ any) {
			deliveredAt = clk.MonoNow()
		})
		net.SetZoneDelay("az-1", "az-2", 50*time.Millisecond, 10*time.Millisecond)
		net.SetLinkDelay("A", "B", 0, 0)
		if err := net.Send("A", "B", 1, "instant"); err != nil {
			t.Fatalf("Send: %v", err)
		}
		clk.Advance(0)
		if deliveredAt != 0 {
			t.Fatalf("zero link delay override delivered at %v, want 0", deliveredAt)
		}
	})

	t.Run("ConcurrentSendNoRaceOrDeadlock", func(t *testing.T) {
		clk := NewSimClock(time.Time{})
		net := NewSimNet(clk, NewRand(103))
		var count int
		net.RegisterNode("A", "az-1", nil)
		net.RegisterNode("B", "az-1", func(_ string, _ uint32, _ any) {
			count++
		})
		net.SetLinkDelay("A", "B", time.Millisecond, 0)

		var wg sync.WaitGroup
		for g := 0; g < 4; g++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for i := 0; i < 25; i++ {
					_ = net.Send("A", "B", 1, id*100+i)
				}
			}(g)
		}
		wg.Wait()
		clk.Advance(10 * time.Millisecond)
		if count != 100 {
			t.Fatalf("concurrent Send delivered %d, want 100", count)
		}
	})
}

func TestSimWorldAddNodeDeduplicatesNodeOrder(t *testing.T) {
	w := NewSimWorld(77, time.Time{})
	w.AddNode("n2", "az-2", nil)
	n1 := w.AddNode("n1", "az-1", nil)
	f, err := n1.FS.Open("wal-0")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := f.Pwrite([]byte("persisted-wal"), 0); err != nil {
		t.Fatalf("Pwrite: %v", err)
	}
	if err := f.Fdatasync(); err != nil {
		t.Fatalf("Fdatasync: %v", err)
	}
	if err := n1.FS.SyncDir(); err != nil {
		t.Fatalf("SyncDir: %v", err)
	}

	// Re-adding an existing nodeID must preserve its FS, Clock, and Rand.
	n1Again := w.AddNode("n1", "az-3", nil)
	if n1Again != n1 || n1Again.FS != n1.FS || n1Again.Clock != n1.Clock || n1Again.Rand != n1.Rand {
		t.Fatalf("AddNode on existing ID replaced NodeEnv/FS/Clock/Rand")
	}
	if n1Again.Zone != "az-3" {
		t.Fatalf("AddNode did not update Zone: got %q, want %q", n1Again.Zone, "az-3")
	}
	if got := string(w.Node("n1").FS.DurableSnapshot()["wal-0"]); got != "persisted-wal" {
		t.Fatalf("AddNode wiped existing FS contents: got %q, want %q", got, "persisted-wal")
	}
	ids := w.NodeIDs()
	if len(ids) != 2 || ids[0] != "n1" || ids[1] != "n2" {
		t.Fatalf("NodeIDs = %v, want [n1 n2]", ids)
	}
}

func TestSimFSFsyncgateRetryLosesData(t *testing.T) {
	fs := NewSimFS(NewRand(55))
	f, err := fs.Open("wal")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := f.Pwrite([]byte("header"), 0); err != nil {
		t.Fatalf("Pwrite header: %v", err)
	}
	if err := f.Fdatasync(); err != nil {
		t.Fatalf("Fdatasync header: %v", err)
	}
	if err := fs.SyncDir(); err != nil {
		t.Fatalf("SyncDir: %v", err)
	}

	// Write new data, fail Fdatasync once (Linux fsyncgate clears dirty pages),
	// then retry Fdatasync (returns nil!) and crash: the write MUST be lost.
	if _, err := f.Pwrite([]byte("-lost-entry"), 6); err != nil {
		t.Fatalf("Pwrite entry: %v", err)
	}
	fs.InjectSyncError(ErrInjectedIO, 1)
	if err := f.Fdatasync(); !errors.Is(err, ErrInjectedIO) {
		t.Fatalf("first Fdatasync = %v, want ErrInjectedIO", err)
	}
	if err := f.Fdatasync(); err != nil {
		t.Fatalf("retry Fdatasync = %v, want nil (fsyncgate false success)", err)
	}
	fs.Crash(PowerLossDropAll)

	if got := string(fs.DurableSnapshot()["wal"]); got != "header" {
		t.Fatalf("after fsyncgate retry + crash: wal = %q, want %q (write must be lost)", got, "header")
	}
}

func TestSimFSOverflowZeroPreadAndLatencySpike(t *testing.T) {
	t.Run("PwriteMaxInt64Overflow", func(t *testing.T) {
		fs := NewSimFS(NewRand(61))
		f, err := fs.Open("ovf")
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if _, err := f.Pwrite([]byte("abcd"), math.MaxInt64-1); !errors.Is(err, ErrNoSpace) {
			t.Fatalf("Pwrite overflow err = %v, want ErrNoSpace", err)
		}
		if _, err := f.Pwrite([]byte("a"), math.MaxInt64); !errors.Is(err, ErrNoSpace) {
			t.Fatalf("Pwrite at MaxInt64 err = %v, want ErrNoSpace", err)
		}
		sz, err := f.Size()
		if err != nil || sz != 0 {
			t.Fatalf("Size after overflow = (%d, %v), want (0, nil)", sz, err)
		}
	})

	t.Run("ZeroBytePreadParity", func(t *testing.T) {
		fs := NewSimFS(NewRand(62))
		f, err := fs.Open("zread")
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		// Zero-byte Pread on empty file and past EOF must return (0, nil).
		if n, err := f.Pread(nil, 0); err != nil || n != 0 {
			t.Fatalf("Pread(nil, 0) = (%d, %v), want (0, nil)", n, err)
		}
		if n, err := f.Pread([]byte{}, 4096); err != nil || n != 0 {
			t.Fatalf("Pread(empty, 4096) = (%d, %v), want (0, nil)", n, err)
		}
		// Still respects injected read errors, alignment, and closed handle.
		fs.InjectReadError(ErrInjectedIO, 1)
		if _, err := f.Pread(nil, 0); !errors.Is(err, ErrInjectedIO) {
			t.Fatalf("zero-byte Pread with readErr = %v, want ErrInjectedIO", err)
		}
		fs.SetRequireAlignedIO(4096)
		if _, err := f.Pread(nil, 512); !errors.Is(err, ErrUnalignedIO) {
			t.Fatalf("unaligned zero-byte Pread = %v, want ErrUnalignedIO", err)
		}
		fs.SetRequireAlignedIO(0)
		_ = f.Close()
		if _, err := f.Pread(nil, 0); !errors.Is(err, ErrFileClosed) {
			t.Fatalf("closed zero-byte Pread = %v, want ErrFileClosed", err)
		}
	})

	t.Run("FTLLatencySpikeHook", func(t *testing.T) {
		fs := NewSimFS(NewRand(63))
		f, _ := fs.Open("ftl")

		// Without a clock attached, InjectLatencySpike must be a safe no-op.
		fs.InjectLatencySpike(25*time.Millisecond, 2)
		if _, err := f.Pwrite([]byte("hello"), 0); err != nil {
			t.Fatalf("Pwrite without clock: %v", err)
		}
		if got := fs.Stats().InjectedLatencyNS; got != 0 {
			t.Fatalf("InjectedLatencyNS without clock = %d, want 0", got)
		}

		// Attach SimClock and register a timer callback that inspects fs.Stats()
		// to verify Advance runs after releasing SimFS.mu (no deadlock).
		clk := NewSimClock(time.Time{})
		fs.SetClock(clk)
		var callbackRan bool
		clk.AfterFunc(10*time.Millisecond, func() {
			_ = fs.Stats()
			callbackRan = true
		})

		fs.InjectLatencySpike(25*time.Millisecond, 3)
		if _, err := f.Pwrite([]byte("world"), 5); err != nil {
			t.Fatalf("Pwrite with spike: %v", err)
		}
		if err := f.Fdatasync(); err != nil {
			t.Fatalf("Fdatasync with spike: %v", err)
		}
		buf := make([]byte, 10)
		if _, err := f.Pread(buf, 0); err != nil {
			t.Fatalf("Pread with spike: %v", err)
		}
		// 4th op has exhausted count=3 and must not add further latency.
		if err := f.Fdatasync(); err != nil {
			t.Fatalf("4th Fdatasync: %v", err)
		}

		if !callbackRan {
			t.Fatalf("clock timer callback did not fire during FTL latency spike")
		}
		want := 75 * time.Millisecond
		if clk.MonoNow() != want {
			t.Fatalf("MonoNow = %v, want %v", clk.MonoNow(), want)
		}
		if got := time.Duration(fs.Stats().InjectedLatencyNS); got != want {
			t.Fatalf("InjectedLatencyNS = %v, want %v", got, want)
		}
	})
}

func TestSimNetUnstallFIFOKillClearStallAndDupOrder(t *testing.T) {
	t.Run("UnstallLinkFIFOUnderConcurrentSend", func(t *testing.T) {
		for iter := 0; iter < 50; iter++ {
			clk := NewSimClock(time.Time{})
			net := NewSimNet(clk, NewRand(uint64(300+iter)))
			var recv []int
			net.RegisterNode("A", "az-1", nil)
			net.RegisterNode("B", "az-1", func(_ string, _ uint32, msg any) {
				recv = append(recv, msg.(int))
			})
			net.SetLinkDelay("A", "B", time.Millisecond, 2*time.Millisecond)

			net.StallLink("A", "B")
			const stalledN = 20
			const concN = 20
			for i := 0; i < stalledN; i++ {
				if err := net.Send("A", "B", 1, i); err != nil {
					t.Fatalf("Send stalled %d: %v", i, err)
				}
			}

			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				net.UnstallLink("A", "B")
			}()
			go func() {
				defer wg.Done()
				<-start
				for i := 0; i < concN; i++ {
					_ = net.Send("A", "B", 1, 100+i)
				}
			}()
			close(start)
			wg.Wait()

			clk.Advance(time.Second)
			if len(recv) != stalledN+concN {
				t.Fatalf("iter=%d delivered %d, want %d", iter, len(recv), stalledN+concN)
			}
			// Every pre-stalled packet 0..19 MUST arrive in exact FIFO order
			// before any concurrently sent packet 100..119 (and 100..119 in order).
			for i := 0; i < stalledN; i++ {
				if recv[i] != i {
					t.Fatalf("iter=%d FIFO broken at idx=%d: got %d, want %d (all=%v)", iter, i, recv[i], i, recv)
				}
			}
			for i := 0; i < concN; i++ {
				if recv[stalledN+i] != 100+i {
					t.Fatalf("iter=%d concurrent FIFO broken at idx=%d: got %d, want %d", iter, stalledN+i, recv[stalledN+i], 100+i)
				}
			}
		}
	})

	t.Run("KillNodeClearsStalledLinkState", func(t *testing.T) {
		clk := NewSimClock(time.Time{})
		net := NewSimNet(clk, NewRand(350))
		var recvB []any
		net.RegisterNode("A", "az-1", nil)
		net.RegisterNode("B", "az-1", func(_ string, _ uint32, msg any) {
			recvB = append(recvB, msg)
		})
		net.SetLinkDelay("A", "B", time.Millisecond, 0)

		net.StallLink("A", "B")
		if err := net.Send("A", "B", 1, "dropped-on-kill"); err != nil {
			t.Fatalf("Send while stalled: %v", err)
		}
		net.KillNode("A")
		net.RestartNode("A", nil)

		// Link A->B must no longer be stalled after KillNode("A").
		if err := net.Send("A", "B", 1, "post-restart"); err != nil {
			t.Fatalf("Send after restart: %v", err)
		}
		clk.Advance(10 * time.Millisecond)
		if len(recvB) != 1 || recvB[0] != "post-restart" {
			t.Fatalf("recvB after KillNode+Restart = %v, want [post-restart]", recvB)
		}
	})

	t.Run("DuplicateNeverOvertakesOriginal", func(t *testing.T) {
		clk := NewSimClock(time.Time{})
		net := NewSimNet(clk, NewRand(351))
		type delivery struct {
			id int
			at time.Duration
		}
		var got []delivery
		net.RegisterNode("A", "az-1", nil)
		net.RegisterNode("B", "az-1", func(_ string, _ uint32, msg any) {
			got = append(got, delivery{id: msg.(int), at: clk.MonoNow()})
		})
		net.SetLinkDelay("A", "B", 5*time.Millisecond, 3*time.Millisecond)
		net.SetDupRate("A", "B", 1.0)

		const n = 25
		for i := 0; i < n; i++ {
			if err := net.Send("A", "B", 1, i); err != nil {
				t.Fatalf("Send %d: %v", i, err)
			}
		}
		clk.Advance(time.Second)
		if len(got) != 2*n {
			t.Fatalf("delivered %d messages, want %d", len(got), 2*n)
		}
		firstSeen := make(map[int]time.Duration, n)
		firstOrder := make([]int, 0, n)
		dupSeen := make(map[int]int, n)
		for _, d := range got {
			if origAt, ok := firstSeen[d.id]; !ok {
				firstSeen[d.id] = d.at
				firstOrder = append(firstOrder, d.id)
			} else {
				if d.at < origAt {
					t.Fatalf("duplicate of msg %d arrived before original: dup=%v orig=%v", d.id, d.at, origAt)
				}
				dupSeen[d.id]++
			}
		}
		// Originals must arrive in exact FIFO order 0..n-1, and every message
		// must have exactly one duplicate arriving at or after its original.
		for i := 0; i < n; i++ {
			if firstOrder[i] != i {
				t.Fatalf("original delivery order[%d] = %d, want %d", i, firstOrder[i], i)
			}
			if dupSeen[i] != 1 {
				t.Fatalf("duplicate count for msg %d = %d, want 1", i, dupSeen[i])
			}
		}
	})
}

func TestRandDurationRangeAndClockSaturatingOverflow(t *testing.T) {
	rng := NewRand(404)
	for i := 0; i < 100; i++ {
		d := rng.DurationRange(0, math.MaxInt64)
		if d < 0 {
			t.Fatalf("DurationRange(0, MaxInt64) returned negative duration %d", d)
		}
		_ = rng.DurationRange(math.MinInt64, math.MaxInt64)
	}
	if d := rng.DurationRange(5*time.Second, 5*time.Second); d != 5*time.Second {
		t.Fatalf("DurationRange equal bounds = %v, want 5s", d)
	}

	clk := NewSimClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	clk.Advance(time.Duration(math.MaxInt64))
	if got := clk.NowMS(); got != math.MaxInt64/int64(time.Millisecond) {
		t.Fatalf("saturated NowMS = %d, want %d", got, math.MaxInt64/int64(time.Millisecond))
	}
	if clk.Now().UnixNano() != math.MaxInt64 {
		t.Fatalf("saturated Now().UnixNano() = %d, want MaxInt64", clk.Now().UnixNano())
	}
}

func TestSimFSUnsyncedRenameCanPersistUnderReorderSubset(t *testing.T) {
	runScenario := func(mode PowerLossMode, seed uint64) map[string][]byte {
		fs := NewSimFS(NewRand(seed))
		f1, err := fs.Open("ckpt.bin")
		if err != nil {
			t.Fatalf("Open ckpt.bin: %v", err)
		}
		if _, err := f1.Pwrite([]byte("v1-durable"), 0); err != nil {
			t.Fatalf("Pwrite v1: %v", err)
		}
		if err := f1.Fdatasync(); err != nil {
			t.Fatalf("Fdatasync v1: %v", err)
		}
		if err := fs.SyncDir(); err != nil {
			t.Fatalf("SyncDir v1: %v", err)
		}

		// Buggy writer: Pwrite -> Rename omitting BOTH Fdatasync and SyncDir.
		f2, err := fs.Open("ckpt.tmp")
		if err != nil {
			t.Fatalf("Open ckpt.tmp: %v", err)
		}
		if _, err := f2.Pwrite([]byte("v2-no-fdatasync"), 0); err != nil {
			t.Fatalf("Pwrite v2: %v", err)
		}
		if err := fs.Rename("ckpt.tmp", "ckpt.bin"); err != nil {
			t.Fatalf("Rename: %v", err)
		}
		fs.Crash(mode)
		return fs.DurableSnapshot()
	}

	// PowerLossDropAll always rolls back the unsynced rename cleanly.
	dropSnap := runScenario(PowerLossDropAll, 1)
	if got := string(dropSnap["ckpt.bin"]); got != "v1-durable" {
		t.Fatalf("DropAll ckpt.bin = %q, want %q", got, "v1-durable")
	}

	// PowerLossReorderSubset probabilistically persists the unsynced rename
	// while dropping the un-Fdatasynced write, exposing a 0-byte destination!
	var zeroByteSeed uint64
	var sawRolledBack, sawPersistedWrite bool
	for seed := uint64(1); seed <= 64; seed++ {
		snap := runScenario(PowerLossReorderSubset, seed)
		data, exists := snap["ckpt.bin"]
		if !exists {
			t.Fatalf("seed=%d ckpt.bin missing after crash", seed)
		}
		switch string(data) {
		case "":
			if zeroByteSeed == 0 {
				zeroByteSeed = seed
			}
		case "v1-durable":
			sawRolledBack = true
		case "v2-no-fdatasync":
			sawPersistedWrite = true
		default:
			t.Fatalf("seed=%d unexpected ckpt.bin bytes %q", seed, data)
		}
	}
	if zeroByteSeed == 0 {
		t.Fatalf("expected at least one seed to leave a 0-byte destination on unsynced Rename without Fdatasync")
	}
	if !sawRolledBack || !sawPersistedWrite {
		t.Fatalf("expected all three reorder outcomes across 64 seeds: rolledBack=%v persistedWrite=%v", sawRolledBack, sawPersistedWrite)
	}
	// Seed determinism check on the 0-byte reproduction seed.
	repro := runScenario(PowerLossReorderSubset, zeroByteSeed)
	if len(repro["ckpt.bin"]) != 0 {
		t.Fatalf("seed=%d not deterministic: got %q, want empty", zeroByteSeed, repro["ckpt.bin"])
	}
}

func TestSimNetPausedNodeDefersIncomingDelivery(t *testing.T) {
	clk := NewSimClock(time.Time{})
	net := NewSimNet(clk, NewRand(501))

	if got := clk.ExistingNodeClock("B"); got != nil {
		t.Fatalf("ExistingNodeClock before NodeClock = %v, want nil", got)
	}
	ncB := clk.NodeClock("B")
	if got := clk.ExistingNodeClock("B"); got != ncB {
		t.Fatalf("ExistingNodeClock after NodeClock = %v, want %v", got, ncB)
	}
	if got := clk.ExistingNodeClock("A"); got != nil {
		t.Fatalf("ExistingNodeClock(A) = %v, want nil (must not create)", got)
	}

	type delivery struct {
		msg any
		at  time.Duration
	}
	var recv []delivery
	net.RegisterNode("A", "az-1", nil)
	net.RegisterNode("B", "az-1", func(_ string, _ uint32, msg any) {
		recv = append(recv, delivery{msg: msg, at: clk.MonoNow()})
	})
	net.SetLinkDelay("A", "B", 219*time.Microsecond, 0)

	// Pause destination B for 1s; incoming packets due at 219µs must be deferred
	// until the 1s pause finishes.
	ncB.InjectPause(time.Second)
	if err := net.Send("A", "B", 1, "m1"); err != nil {
		t.Fatalf("Send m1: %v", err)
	}
	if err := net.Send("A", "B", 1, "m2"); err != nil {
		t.Fatalf("Send m2: %v", err)
	}

	clk.Advance(219 * time.Microsecond)
	if len(recv) != 0 {
		t.Fatalf("paused node B received message at 219µs: %+v", recv)
	}
	clk.Advance(999*time.Millisecond - 219*time.Microsecond)
	if len(recv) != 0 {
		t.Fatalf("paused node B received message at 999ms: %+v", recv)
	}
	clk.Advance(2 * time.Millisecond)
	if len(recv) != 2 || recv[0].msg != "m1" || recv[1].msg != "m2" {
		t.Fatalf("deferred deliveries = %+v, want [m1, m2] in FIFO order", recv)
	}
	if recv[0].at != time.Second || recv[1].at != time.Second {
		t.Fatalf("deferred delivery times = (%v, %v), want (1s, 1s)", recv[0].at, recv[1].at)
	}

	// A pause injected AFTER Send (while packet is already in flight) must also
	// defer delivery until the pause ends.
	recv = nil
	net.SetLinkDelay("A", "B", 5*time.Millisecond, 0)
	if err := net.Send("A", "B", 1, "in-flight"); err != nil {
		t.Fatalf("Send in-flight: %v", err)
	}
	clk.Advance(2 * time.Millisecond)
	pauseStart := clk.MonoNow()
	ncB.InjectPause(time.Second)
	clk.Advance(500 * time.Millisecond)
	if len(recv) != 0 {
		t.Fatalf("in-flight message delivered during post-Send pause: %+v", recv)
	}
	clk.Advance(600 * time.Millisecond)
	if len(recv) != 1 || recv[0].msg != "in-flight" {
		t.Fatalf("in-flight message not delivered after pause ended: %+v", recv)
	}
	wantAt := pauseStart + time.Second
	if recv[0].at != wantAt {
		t.Fatalf("in-flight deferred delivery at %v, want %v", recv[0].at, wantAt)
	}
}

func TestSimNetKilledSenderInFlightDeliveredReceiverRestartDropsStale(t *testing.T) {
	clk := NewSimClock(time.Time{})
	net := NewSimNet(clk, NewRand(502))

	var recvB []any
	net.RegisterNode("A", "az-1", nil)
	net.RegisterNode("B", "az-1", func(_ string, _ uint32, msg any) {
		recvB = append(recvB, msg)
	})
	net.SetLinkDelay("A", "B", 10*time.Millisecond, 0)

	// Sender A emits a packet onto the wire and then dies mid-flight (stays dead):
	// live receiver B MUST still receive the already-emitted packet.
	if err := net.Send("A", "B", 1, "from-dying-sender"); err != nil {
		t.Fatalf("Send from A: %v", err)
	}
	clk.Advance(2 * time.Millisecond)
	net.KillNode("A")
	clk.Advance(20 * time.Millisecond)
	if len(recvB) != 1 || recvB[0] != "from-dying-sender" {
		t.Fatalf("live receiver B got %v, want [from-dying-sender]", recvB)
	}

	// Restart A, then kill + restart receiver B while a packet is in flight:
	// stale pre-crash packet to B MUST be dropped!
	recvB = nil
	net.RestartNode("A", nil)
	if err := net.Send("A", "B", 1, "stale-pre-crash-B"); err != nil {
		t.Fatalf("Send stale to B: %v", err)
	}
	clk.Advance(2 * time.Millisecond)
	net.KillNode("B")
	net.RestartNode("B", func(_ string, _ uint32, msg any) {
		recvB = append(recvB, msg)
	})
	net.SetLinkDelay("A", "B", 1*time.Millisecond, 0)
	if err := net.Send("A", "B", 1, "fresh-post-restart-B"); err != nil {
		t.Fatalf("Send fresh to B: %v", err)
	}
	clk.Advance(20 * time.Millisecond)
	if len(recvB) != 1 || recvB[0] != "fresh-post-restart-B" {
		t.Fatalf("restarted receiver B got %v, want [fresh-post-restart-B]", recvB)
	}
}

func TestSimNetDuplicatesStayOrderedOnStream(t *testing.T) {
	clk := NewSimClock(time.Time{})
	net := NewSimNet(clk, NewRand(503))

	type delivery struct {
		msg int
		at  time.Duration
	}
	var got []delivery
	net.RegisterNode("A", "az-1", nil)
	net.RegisterNode("B", "az-1", func(_ string, _ uint32, msg any) {
		got = append(got, delivery{msg: msg.(int), at: clk.MonoNow()})
	})
	net.SetLinkDelay("A", "B", 5*time.Millisecond, 3*time.Millisecond)
	net.SetDupRate("A", "B", 1.0)

	const n = 20
	for i := 0; i < n; i++ {
		if err := net.Send("A", "B", 1, i); err != nil {
			t.Fatalf("Send %d: %v", i, err)
		}
	}
	clk.Advance(time.Second)

	if len(got) != 2*n {
		t.Fatalf("delivered %d messages, want %d", len(got), 2*n)
	}
	// Every message and its duplicate must arrive strictly before the next message
	// on the same stream: [0, 0, 1, 1, 2, 2, ...] with monotonic timestamps.
	for i := 0; i < n; i++ {
		orig := got[2*i]
		dup := got[2*i+1]
		if orig.msg != i || dup.msg != i {
			t.Fatalf("out-of-order stream delivery at pair %d: got (%d, %d), want (%d, %d) (all=%v)",
				i, orig.msg, dup.msg, i, i, got)
		}
		if dup.at < orig.at {
			t.Fatalf("duplicate of %d arrived before original: %v < %v", i, dup.at, orig.at)
		}
		if i > 0 && orig.at < got[2*i-1].at {
			t.Fatalf("msg %d arrived before previous duplicate %d: %v < %v", i, i-1, orig.at, got[2*i-1].at)
		}
	}
}

func TestSimNetSilentDropsBlackholeMode(t *testing.T) {
	clk := NewSimClock(time.Time{})
	net := NewSimNet(clk, NewRand(504))

	var recvB []any
	net.RegisterNode("A", "az-1", nil)
	net.RegisterNode("B", "az-1", func(_ string, _ uint32, msg any) {
		recvB = append(recvB, msg)
	})
	net.RegisterNode("C", "az-1", nil)

	// Default (false) returns explicit errors.
	net.PartitionOneWay("A", "B")
	if err := net.Send("A", "B", 1, "p1"); !errors.Is(err, ErrLinkPartitioned) {
		t.Fatalf("default partitioned Send = %v, want ErrLinkPartitioned", err)
	}
	net.KillNode("C")
	if err := net.Send("A", "C", 1, "d1"); !errors.Is(err, ErrNodeDead) {
		t.Fatalf("default dead-dst Send = %v, want ErrNodeDead", err)
	}
	if err := net.Send("A", "unknown", 1, "u1"); !errors.Is(err, ErrNodeNotFound) {
		t.Fatalf("default unknown-dst Send = %v, want ErrNodeNotFound", err)
	}

	// Enable TCP-blackhole silent drops: partitioned, dead-dst, and unknown-dst
	// return nil and silently drop packets.
	net.SetSilentDrops(true)
	droppedBefore := net.Stats().Dropped
	if err := net.Send("A", "B", 1, "p2"); err != nil {
		t.Fatalf("silent partitioned Send = %v, want nil", err)
	}
	if err := net.Send("A", "C", 1, "d2"); err != nil {
		t.Fatalf("silent dead-dst Send = %v, want nil", err)
	}
	if err := net.Send("A", "unknown", 1, "u2"); err != nil {
		t.Fatalf("silent unknown-dst Send = %v, want nil", err)
	}
	if got := net.Stats().Dropped - droppedBefore; got != 3 {
		t.Fatalf("silent Dropped delta = %d, want 3", got)
	}
	// Dead sender still errors even in silent-drop mode.
	if err := net.Send("C", "A", 1, "from-dead"); !errors.Is(err, ErrNodeDead) {
		t.Fatalf("dead-src Send in silent mode = %v, want ErrNodeDead", err)
	}
	clk.Advance(time.Second)
	if len(recvB) != 0 {
		t.Fatalf("silently dropped packets unexpectedly delivered: %v", recvB)
	}

	// Disabling silent drops restores explicit errors.
	net.SetSilentDrops(false)
	if err := net.Send("A", "B", 1, "p3"); !errors.Is(err, ErrLinkPartitioned) {
		t.Fatalf("re-disabled partitioned Send = %v, want ErrLinkPartitioned", err)
	}
}
