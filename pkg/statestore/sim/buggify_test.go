package sim

import (
	"sync"
	"testing"
	"time"
)

func TestBuggifyDisabledIsAlwaysFalse(t *testing.T) {
	DisableBuggify()
	if BuggifyEnabled() {
		t.Fatalf("expected BuggifyEnabled() == false when disabled")
	}
	for i := 0; i < 64; i++ {
		if BuggifyHit("p.disabled", 1.0) {
			t.Fatalf("BuggifyHit returned true while disabled")
		}
		if BuggifyShouldCancel("p.cancel", 1.0) {
			t.Fatalf("BuggifyShouldCancel returned true while disabled")
		}
	}
	// Yield and Delay must be safe no-ops when disabled.
	BuggifyYield("p.yield")
	BuggifyDelay(nil, "p.delay", time.Millisecond)
	BuggifyDelay(NewSimClock(time.Unix(1_700_000_000, 0)), "p.delay", time.Millisecond)
}

func TestBuggifyDeterministicBySeed(t *testing.T) {
	record := func(seed uint64) []bool {
		cleanup := EnableBuggify(seed)
		defer cleanup()
		if !BuggifyEnabled() {
			t.Fatalf("expected BuggifyEnabled() == true after EnableBuggify")
		}
		out := make([]bool, 0, 128)
		for i := 0; i < 64; i++ {
			out = append(out, BuggifyHit("wal.flush", 0.5))
			out = append(out, BuggifyShouldCancel("rep.append", 0.35))
		}
		return out
	}

	run1 := record(123456789)
	if BuggifyEnabled() {
		t.Fatalf("expected BuggifyEnabled() == false after cleanup")
	}
	run2 := record(123456789)
	if len(run1) != len(run2) {
		t.Fatalf("length mismatch: %d vs %d", len(run1), len(run2))
	}
	trueCount := 0
	for i := range run1 {
		if run1[i] != run2[i] {
			t.Fatalf("nondeterministic result at idx %d: %v vs %v", i, run1[i], run2[i])
		}
		if run1[i] {
			trueCount++
		}
	}
	if trueCount == 0 || trueCount == len(run1) {
		t.Fatalf("expected mixed true/false outcomes, got %d/%d true", trueCount, len(run1))
	}

	// Different seed should produce a distinct sequence.
	run3 := record(987654321)
	same := true
	for i := range run1 {
		if run1[i] != run3[i] {
			same = false
			break
		}
	}
	if same {
		t.Fatalf("expected different seeds to produce different sequences")
	}
}

func TestBuggifyConcurrentRaceSafety(t *testing.T) {
	cleanup := EnableBuggify(4242)
	defer cleanup()

	simClk := NewSimClock(time.Unix(1_700_000_000, 0))
	realClk := NewRealClock()

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				_ = BuggifyEnabled()
				_ = BuggifyHit("concurrent.point", 0.5)
				_ = BuggifyShouldCancel("concurrent.cancel", 0.25)
				BuggifyYield("concurrent.yield")
				BuggifyDelay(simClk, "concurrent.simdelay", time.Millisecond)
				if id == 0 && i < 3 {
					BuggifyDelay(realClk, "concurrent.realdelay", 50*time.Microsecond)
				}
			}
		}(g)
	}
	wg.Wait()
}
