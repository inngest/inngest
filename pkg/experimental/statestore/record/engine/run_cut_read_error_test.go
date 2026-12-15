package engine

import (
	"context"
	"syscall"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/stretchr/testify/require"
)

// cutReadErrorFS fails every open of run.cut with err.
type cutReadErrorFS struct {
	sys.FileStore
	err error
}

func (f *cutReadErrorFS) Open(name string) (sys.File, error) {
	if name == runCutFileName {
		return nil, f.err
	}
	return f.FileStore.Open(name)
}

// an I/O error on run.cut at startup fails the open of the engine.  if the
// engine reads it as a missing run.cut, a transient disk error quarantines
// cold data that the run.cut file covers.
func TestRunCutReadErrorFailsOpen(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_930_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(7451))
	coldFS := sim.NewSimFS(sim.NewRand(7452))
	e := newCutTestEngine(t, clk, 78, walFS, coldFS)
	id := makeFenceTestRunID(7453)
	_, err := e.CreateRecord(ctx, makeFenceTestCreateState(id, "cut-eio"))
	require.NoError(t, err)
	require.NoError(t, e.FlushRun(id))
	require.NoError(t, e.SealActiveColdBlock())
	require.NoError(t, e.Close())

	cut := encodeRunSnapshotCut(runSnapshotCut{
		ShardID:       78,
		SnapLSN:       1,
		MaxFlushedLSN: 1,
		BlockCount:    1,
	})
	f, err := coldFS.Open(runCutFileName)
	require.NoError(t, err)
	_, err = f.Pwrite(cut, 0)
	require.NoError(t, err)
	require.NoError(t, f.Fdatasync())
	require.NoError(t, f.Close())
	require.NoError(t, coldFS.SyncDir())

	re, err := New(
		WithShardID(78),
		WithClock(clk),
		WithWALStore(walFS),
		WithColdStore(&cutReadErrorFS{
			FileStore: coldFS,
			err:       syscall.EIO,
		}),
		WithKeyTTL(time.Hour),
		WithArenaBytes(4<<20),
	)
	if err == nil {
		_ = re.Close()
	}
	require.ErrorIs(t, err, syscall.EIO)
}
