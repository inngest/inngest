package engine_test

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/sim"
)

// fixQuarantineLog keeps the log records that mention data ahead of the WAL.
type fixQuarantineLog struct {
	mu   sync.Mutex
	recs []slog.Record
}

func (h *fixQuarantineLog) Enabled(context.Context, slog.Level) bool { return true }
func (h *fixQuarantineLog) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *fixQuarantineLog) WithGroup(string) slog.Handler            { return h }

func (h *fixQuarantineLog) Handle(_ context.Context, r slog.Record) error {
	if strings.Contains(r.Message, "ahead of the WAL") {
		h.mu.Lock()
		h.recs = append(h.recs, r.Clone())
		h.mu.Unlock()
	}
	return nil
}

// the WAL directory of a node is lost.  cold blocks with no WAL state for
// the shard are deleted with an error alert, and the engine reports
// NeedsCatchup instead of serving the cold runs.
func TestFixQuarantineEngineWALLostDeletesColdAndNeedsCatchup(t *testing.T) {
	logs := &fixQuarantineLog{}
	prev := slog.Default()
	slog.SetDefault(slog.New(logs))
	defer slog.SetDefault(prev)

	clk := sim.NewSimClock(time.Unix(1_760_400_000, 0))
	id := makeRepRunID(4401)
	recs := fixCommitRecords(t, clk, id)
	coldFS := sim.NewSimFS(sim.NewRand(4402))
	fol := openFixCommitFollower(t, clk, sim.NewSimFS(sim.NewRand(4403)), coldFS)
	if err := fol.ApplyReplicatedWithCommit(recs, 3); err != nil {
		t.Fatalf("ApplyReplicatedWithCommit: %v", err)
	}
	if err := fol.FlushRun(id.RunID); err != nil {
		t.Fatalf("FlushRun: %v", err)
	}
	_ = fol.Close()

	re := openFixCommitFollower(t, clk, sim.NewSimFS(sim.NewRand(4404)), coldFS)
	defer func() { _ = re.Close() }()
	if !re.NeedsCatchup() {
		t.Fatalf("NeedsCatchup = false after open with cold blocks and an empty WAL")
	}
	names, _ := coldFS.List()
	for _, n := range names {
		if strings.HasPrefix(n, "blk-") {
			t.Fatalf("cold block %s was kept over an empty WAL", n)
		}
	}
	if _, err := re.LoadMetadata(context.Background(), id); err == nil {
		t.Fatalf("run from the cold blocks is still readable")
	}
	logs.mu.Lock()
	defer logs.mu.Unlock()
	if len(logs.recs) != 1 || logs.recs[0].Level != slog.LevelError {
		t.Fatalf("alerts = %v, want one at error level", logs.recs)
	}
	attrs := make(map[string]any)
	logs.recs[0].Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.Any()
		return true
	})
	if attrs["cause"] != "wal_lost_or_damaged" || attrs["snapshot_lsn"] != uint64(3) || attrs["shard_id"] != uint64(1) {
		t.Fatalf("alert attributes = %v", attrs)
	}
}
