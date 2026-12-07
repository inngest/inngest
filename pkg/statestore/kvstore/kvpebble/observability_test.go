package kvpebble

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/cockroachdb/pebble/v2"
)

type pebbleLogBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *pebbleLogBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *pebbleLogBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestPebbleHealthStatsAndEventLogging(t *testing.T) {
	var logBuf pebbleLogBuf
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	eng, err := Open(Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if hs := eng.HealthStats(); hs != (PebbleHealthStats{}) {
		t.Fatalf("initial HealthStats = %+v, want zero", hs)
	}

	// Compaction errors: trigger 3 rapid failures -> count == 3, rate-limited to 1 log.
	compErr := errors.New("injected compaction EIO")
	for i := 1; i <= 3; i++ {
		eng.onCompactionEnd(pebble.CompactionInfo{JobID: i, Err: compErr})
		// Pebble also delivers the same error to BackgroundError; must not double-count as OtherBgErrors.
		eng.onBackgroundError(compErr)
	}

	// Ignored compaction cancellation must not count.
	eng.onCompactionEnd(pebble.CompactionInfo{JobID: 99, Err: pebble.ErrCancelledCompaction})

	// Flush error.
	flushErr := errors.New("injected flush ENOSPC")
	eng.onFlushEnd(pebble.FlushInfo{JobID: 10, Err: flushErr})
	eng.onBackgroundError(flushErr)

	// Uncategorized background error.
	bgErr := errors.New("injected background corruption")
	eng.onBackgroundError(bgErr)

	// Write stalls: 2 begins, 1 end -> total 2, active 1.
	eng.onWriteStallBegin(pebble.WriteStallBeginInfo{Reason: "L0 count"})
	eng.onWriteStallBegin(pebble.WriteStallBeginInfo{Reason: "memtable count"})
	eng.onWriteStallEnd()

	hs := eng.HealthStats()
	if hs.CompactionErrors != 3 {
		t.Fatalf("CompactionErrors = %d, want 3", hs.CompactionErrors)
	}
	if hs.FlushErrors != 1 {
		t.Fatalf("FlushErrors = %d, want 1", hs.FlushErrors)
	}
	if hs.OtherBgErrors != 1 {
		t.Fatalf("OtherBgErrors = %d, want 1", hs.OtherBgErrors)
	}
	if hs.WriteStallCount != 2 {
		t.Fatalf("WriteStallCount = %d, want 2", hs.WriteStallCount)
	}
	if hs.WriteStallsActive != 1 {
		t.Fatalf("WriteStallsActive = %d, want 1", hs.WriteStallsActive)
	}
	if hs.LastBgErr != bgErr.Error() {
		t.Fatalf("LastBgErr = %q, want %q", hs.LastBgErr, bgErr.Error())
	}

	// End final write stall -> active 0, total remains 2.
	eng.onWriteStallEnd()
	hs = eng.HealthStats()
	if hs.WriteStallsActive != 0 || hs.WriteStallCount != 2 {
		t.Fatalf("after final WriteStallEnd: active=%d total=%d, want 0/2", hs.WriteStallsActive, hs.WriteStallCount)
	}

	logs := logBuf.String()
	if got := strings.Count(logs, "kvpebble: compaction error"); got != 1 {
		t.Fatalf("compaction error log count = %d, want 1 (rate-limited); logs:\n%s", got, logs)
	}
	if got := strings.Count(logs, "kvpebble: flush error"); got != 1 {
		t.Fatalf("flush error log count = %d, want 1; logs:\n%s", got, logs)
	}
	if got := strings.Count(logs, "kvpebble: background error"); got != 1 {
		t.Fatalf("background error log count = %d, want 1; logs:\n%s", got, logs)
	}
	if got := strings.Count(logs, "kvpebble: write stall begin"); got != 1 {
		t.Fatalf("write stall warn log count = %d, want 1 (rate-limited); logs:\n%s", got, logs)
	}
}
