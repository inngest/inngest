package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/statestore"
	"github.com/inngest/inngest/pkg/statestore/cold"
	"github.com/inngest/inngest/pkg/statestore/engine"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/inngest/inngest/pkg/statestore/wal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// openFailFS fails the next Open after failNext is set.
type openFailFS struct {
	sys.FileStore
	failNext atomic.Bool
}

func (f *openFailFS) Open(name string) (sys.File, error) {
	if f.failNext.CompareAndSwap(true, false) {
		return nil, errors.New("injected open error")
	}
	return f.FileStore.Open(name)
}

// unmountShard must keep the shard when the wipe of cold and aux fails before
// it writes its install marker.  without that, the RecShardReset and the
// forget remove the WAL records of a run that is only in the WAL, and the next
// start of the shard does not catch up.
func TestUnmountKeepsShardWhenWipeFails(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	coldFS := &openFailFS{
		FileStore: sim.NewSimFS(sim.NewRand(5602)),
	}
	auxFS := sim.NewSimFS(sim.NewRand(5603))
	w, err := wal.Open(sim.NewSimFS(sim.NewRand(5601)), wal.WithPerShardLSN(true), wal.WithClock(clk))
	require.NoError(t, err)
	walCoord := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = walCoord.Close() }()
	open := func() *engine.Engine {
		eng, err := engine.New(
			engine.WithClock(clk),
			engine.WithShardID(1),
			engine.WithSharedWAL(walCoord),
			engine.WithCommitTracking(true),
			engine.WithStartFenced(true),
			engine.WithColdStore(coldFS, cold.WithSyncIO(true)),
			engine.WithAuxSpillStore(auxFS),

			engine.WithKeyTTL(24*time.Hour),
			engine.WithClaimTTL(24*time.Hour),
		)
		require.NoError(t, err)
		return eng
	}

	eng := open()
	eng.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
		eng.SetCommittedLSN(rec.LSN)
		return nil
	}))
	eng.Unfence(1)
	id := statev2.ID{RunID: ulid.MustNew(1_766_000_000_000, nil)}
	cfg := statev2.Config{FunctionVersion: 1}
	statev2.InitConfig(&cfg)
	_, err = eng.Create(ctx, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     id,
			Config: cfg,
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"test/event","data":{}}`)},
	}, statestore.RecordKeys{}, nil)
	require.NoError(t, err)
	_, durable, _, _ := eng.WALState()
	require.NotZero(t, durable)

	memCoord := NewMemCoordinator(clk)
	defer func() { _ = memCoord.Close() }()
	rep, err := NewReplica(ReplicaConfig{
		ShardID:     1,
		Kind:        ShardKindRun,
		NodeID:      "n1",
		BootID:      "n1-boot-1",
		SelfAddr:    "n1:9000",
		Clock:       clk,
		WALCoord:    walCoord,
		Coordinator: memCoord,
		Engine:      eng,
	})
	require.NoError(t, err)
	ms := &mountedShard{
		shardID: 1,
		kind:    ShardKindRun,
		eng:     eng,
		replica: rep,
	}
	n := &Node{
		walCoord: walCoord,
		replicas: map[uint32]*mountedShard{
			1: ms,
		},
	}

	// the open of the install marker fails, so WipeColdAndAuxForInstall fails.
	coldFS.failNext.Store(true)
	n.unmountShard(ms, true)

	st, ok := w.ShardState(1)
	require.True(t, ok)
	require.Equal(t, durable, st.DurableLSN, "the shard WAL was reset after a failed wipe")
	reopened := open()
	defer func() { _ = reopened.Close() }()
	require.False(t, reopened.NeedsCatchup())
	reopened.SetCommittedLSN(durable)
	reopened.Unfence(1)
	exists, err := reopened.Exists(ctx, id)
	require.NoError(t, err)
	require.True(t, exists, "the run is gone after a failed wipe")
}
