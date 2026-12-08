package cold_test

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/oklog/ulid/v2"
)

type coldLogBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *coldLogBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *coldLogBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func sumU64Slice(s []uint64) uint64 {
	var total uint64
	for _, v := range s {
		total += v
	}
	return total
}

func TestColdObservabilityDurationsErrorsAndHalt(t *testing.T) {
	var logBuf coldLogBuf
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	rng := sim.NewRand(8101)
	fs := sim.NewSimFS(rng)
	clk := sim.NewSimClock(time.UnixMilli(1700000000000))

	st, err := cold.Open(fs, cold.WithClock(clk))
	if err != nil {
		t.Fatalf("cold.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Defrag with no eligible blocks must not record an error or duration.
	if _, err := st.DefragOneBlock(cold.DefragCallbacks{}); !errors.Is(err, cold.ErrNoEligibleBlock) {
		t.Fatalf("expected ErrNoEligibleBlock, got %v", err)
	}
	if stats := st.Stats(); stats.DefragErrors != 0 || sumU64Slice(stats.DefragDurationBuckets[:]) != 0 {
		t.Fatalf("unexpected defrag stats on ErrNoEligibleBlock: errors=%d buckets=%d", stats.DefragErrors, sumU64Slice(stats.DefragDurationBuckets[:]))
	}

	// Write a run, read it, and trigger an invalid read error.
	runID := ulid.MustNew(uint64(clk.NowMS()), bytes.NewReader(rng.Bytes(16)))
	loc, err := st.WriteRun(&cold.ColdRunData{
		RunID:      runID,
		Generation: 1,
		MetaBytes:  []byte(`{"ok":true}`),
	})
	if err != nil {
		t.Fatalf("WriteRun: %v", err)
	}
	if _, err := st.ReadMetadata(loc); err != nil {
		t.Fatalf("ReadMetadata: %v", err)
	}
	if _, err := st.ReadMetadata(0); !errors.Is(err, cold.ErrInvalidColdLoc) {
		t.Fatalf("expected ErrInvalidColdLoc, got %v", err)
	}

	stats := st.Stats()
	if stats.ReadErrors != 1 {
		t.Fatalf("ReadErrors = %d, want 1", stats.ReadErrors)
	}
	if sumU64Slice(stats.ReadDurationBuckets[:]) != 1 {
		t.Fatalf("ReadDurationBuckets sum = %d, want 1", sumU64Slice(stats.ReadDurationBuckets[:]))
	}
	if sumU64Slice(stats.ReadErrDurationBuckets[:]) != 1 {
		t.Fatalf("ReadErrDurationBuckets sum = %d, want 1", sumU64Slice(stats.ReadErrDurationBuckets[:]))
	}
	if sumU64Slice(stats.FlushDurationBuckets[:]) != 1 {
		t.Fatalf("FlushDurationBuckets sum = %d, want 1", sumU64Slice(stats.FlushDurationBuckets[:]))
	}

	drained := st.DrainOpDurations()
	if sumU64Slice(drained.ReadOK[:]) != 1 || sumU64Slice(drained.ReadErr[:]) != 1 || sumU64Slice(drained.Flush[:]) != 1 {
		t.Fatalf("unexpected drained buckets: %+v", drained)
	}
	drained2 := st.DrainOpDurations()
	if sumU64Slice(drained2.ReadOK[:]) != 0 || sumU64Slice(drained2.ReadErr[:]) != 0 || sumU64Slice(drained2.Flush[:]) != 0 {
		t.Fatalf("second DrainOpDurations must be zero, got %+v", drained2)
	}

	// Inject permanent sync failure to trigger halt on WriteRun.
	fs.InjectPermanentSyncError(sim.ErrInjectedIO)
	runID2 := ulid.MustNew(uint64(clk.NowMS()+1), bytes.NewReader(rng.Bytes(16)))
	if _, err := st.WriteRun(&cold.ColdRunData{
		RunID:      runID2,
		Generation: 1,
		MetaBytes:  []byte(`{"boom":true}`),
	}); !errors.Is(err, cold.ErrColdHalted) {
		t.Fatalf("expected ErrColdHalted, got %v", err)
	}

	stats = st.Stats()
	if !stats.Halted {
		t.Fatalf("Stats.Halted = false, want true")
	}
	if stats.HaltErr == "" {
		t.Fatalf("Stats.HaltErr is empty, want non-empty")
	}
	if stats.WriteErrors < 1 {
		t.Fatalf("Stats.WriteErrors = %d, want >= 1", stats.WriteErrors)
	}
	if !strings.Contains(logBuf.String(), "cold: permanently halted on I/O error") {
		t.Fatalf("missing halt slog error in: %s", logBuf.String())
	}
}
