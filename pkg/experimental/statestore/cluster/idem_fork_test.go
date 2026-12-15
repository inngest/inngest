package cluster

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// a bounded rebuild after a truncate finds the idem Pebble DB above the WAL
// tip.  the DB must move to the quarantine directory with fork=true and key K
// must be gone.  without the move the follower keeps a claim that the new
// primary never wrote.
func TestQuarantineIdemPebbleTruncateLogsFork(t *testing.T) {
	logs := captureQuarantineLog(t)
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	pebbleDir := filepath.Join(t.TempDir(), "idem-pebble")
	walFS := sim.NewSimFS(sim.NewRand(2))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	f, err := NewIdemStore(IdemStoreConfig{
		ShardID:        idemTestShard,
		Clock:          clk,
		WALCoord:       coord,
		DefaultTTL:     24 * time.Hour,
		CommitTracking: true,
		StartFenced:    true,
		PebbleDir:      pebbleDir,
	})
	require.NoError(t, err)
	defer func() {
		_ = f.Close()
		_ = coord.Close()
	}()

	recs := idemPrimaryRecords(t, clk, []idemTestClaim{
		{key: "K", run: idemTestRun(1)},
	}, nil)
	_, err = f.AppendTermBarrier(1)
	require.NoError(t, err)
	f.Unfence(1)
	require.NoError(t, f.ApplyReplicatedWithCommit(recs, 2))
	require.NoError(t, f.ReclaimWAL())

	require.NoError(t, f.wal.AppendShardReset(idemTestShard, 1, 1, 0))
	require.ErrorIs(t, f.RebuildFromWAL(1), ErrNeedCatchup)

	require.True(t, f.NeedsCatchup())
	require.True(t, f.IsFenced())
	quarEntries, err := os.ReadDir(pebbleDir + ".quarantine")
	require.NoError(t, err)
	require.NotEmpty(t, quarEntries)
	level, attrs := logs.last(t)
	require.Equal(t, slog.LevelError, level)
	require.Equal(t, "truncate", attrs["cause"])
	require.Equal(t, true, attrs["fork"])

	f.Unfence(0)
	require.True(t, f.IsFenced())
	_, _, err = f.LookupContext(ctx, "acct", "K")
	require.ErrorIs(t, err, engine.ErrFenced)
	_, found, err := f.pebble.get(idemMapKey{
		accountID: "acct",
		key:       "K",
	})
	require.NoError(t, err)
	require.False(t, found)
}
