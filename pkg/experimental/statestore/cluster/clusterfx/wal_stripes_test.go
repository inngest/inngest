package clusterfx

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/stretchr/testify/require"
)

func TestWALStripeReadiness(t *testing.T) {
	dataDir := t.TempDir()
	cfg := Config{
		NodeID: "striped-node", AZ: "az-a", ShardKinds: cluster.NewShardKindSet(cluster.ShardKindKV),
		BindAddr: "127.0.0.1:0", RaftAddr: reserveTCPAddr(t), HTTPAddr: "127.0.0.1:0",
		DataDir: dataDir, WALDir: filepath.Join(dataDir, "wal"), KVShardCount: 2, ReplicationFactor: 1, KeyTTL: time.Hour,
		Observability: ObservabilityConfig{Metrics: MetricsNone},
		Admission:     AdmissionConfig{DisableDiskAdmission: true},
		Tuning: TuningConfig{
			KVUseMemEngine: true, ReportInterval: 50 * time.Millisecond, StepInterval: 100 * time.Millisecond, TuneRaft: fastTestRaft,
		},
		Logger: logger.VoidLogger(),
	}
	require.Equal(t, 1, cfg.withDefaults().Tuning.WALStripes)
	cfg.Tuning.WALStripes = cluster.MaxWALStripes + 1
	require.ErrorContains(t, cfg.Validate(), "WALStripes")
	cfg.Tuning.WALStripes = 2
	s, err := New(cfg)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	require.NoError(t, s.Start(ctx))
	t.Cleanup(func() { s.CutDrain(); _ = s.Stop(context.Background()) })
	require.NoError(t, s.WaitReady(ctx))
	node := s.Node()
	coords := node.WALCoordinators()
	require.Len(t, coords, 2)
	tr := s.ClientTransport()
	defer tr.Close()
	client, err := cluster.NewClient(cluster.ClientConfig{Transport: tr, Seeds: []string{s.AdvertiseAddr()}})
	require.NoError(t, err)
	tbl, err := client.RefreshTable(ctx)
	require.NoError(t, err)
	keys := map[int]kvstore.Key{}
	for i := 0; i < 100 && len(keys) < len(coords); i++ {
		key, _ := makeDebugKVKey(t, fmt.Sprintf("tenant-%d", i), "ns", "key")
		id, ok := tbl.KVSlots.Route(cluster.KVSlot(key))
		require.True(t, ok)
		sd, ok := node.ShardDebug(id)
		require.True(t, ok)
		require.Same(t, coords[sd.WALStripe], node.WALCoordinatorForShard(id))
		keys[sd.WALStripe] = key
	}
	require.Len(t, keys, 2)
	write := func(i int) {
		t.Helper()
		w := coords[i].WAL()
		before := w.Stats().RecordsWritten
		_, err := client.KVSet(ctx, kvstore.SetReq{Key: keys[i], Value: fmt.Appendf(nil, "value-%d", before), TTL: time.Hour})
		require.NoError(t, err)
		require.Greater(t, w.Stats().RecordsWritten, before)
	}
	write(0)
	write(1)
	// a directory at the next segment path fails rotation on one stripe.
	// the other stripe still needs the WAL directory for its checkpoints.
	halt := func(i int) {
		t.Helper()
		prefix := fmt.Sprintf("wal-striped-%02d-wal-", i)
		paths, err := filepath.Glob(filepath.Join(cfg.WALDir, prefix+"*.seg"))
		require.NoError(t, err)
		require.NotEmpty(t, paths)
		var id uint64
		_, err = fmt.Sscanf(filepath.Base(paths[len(paths)-1]), prefix+"%d.seg", &id)
		require.NoError(t, err)
		next := filepath.Join(cfg.WALDir, fmt.Sprintf("%s%08d.seg", prefix, id+1))
		require.NoError(t, os.Mkdir(next, 0o700))
		err = coords[i].WAL().SealActiveSegment()
		require.NoError(t, os.Remove(next))
		require.Error(t, err)
		require.True(t, coords[i].WAL().Halted())
	}
	halt(1)
	require.False(t, coords[0].WAL().Halted())
	write(0)
	st := node.Status()
	require.True(t, st.WAL.Halted)
	require.False(t, st.WALStripes[0].Halted)
	require.True(t, st.WALStripes[1].Halted)
	for _, id := range tbl.KVShardIDs {
		sd, ok := node.ShardDebug(id)
		require.True(t, ok)
		require.Equal(t, sd.WALStripe == 1, sd.WALHalted)
	}
	check := func(code int, halted ...int) {
		t.Helper()
		for _, path := range []string{"/health", "/ready"} {
			got, status := fetchJSONStatus(t, "http://"+s.HTTPAddr()+path)
			require.Equal(t, code, got, "%s %s", path, status.Reason)
			require.Equal(t, 2, status.WALStripes)
			require.Equal(t, halted, status.HaltedWALStripes)
			require.True(t, status.WALHalted)
			require.Equal(t, len(halted), status.UnhealthyShards)
		}
		ready, details := s.readySnapshot()
		require.Equal(t, code == http.StatusOK, ready)
		require.Equal(t, halted, details["halted_wal_stripes"])
	}
	check(http.StatusOK, 1)
	halt(0)
	check(http.StatusServiceUnavailable, 0, 1)
}

func TestReadyWaitsForCurrentBootWithoutAssignments(t *testing.T) {
	coord := cluster.NewMemCoordinatorWithConfig(cluster.MemCoordinatorConfig{})
	defer coord.Close()
	register := func(id, boot string) {
		_, err := coord.Propose(t.Context(), cluster.Command{Type: cluster.CmdRegisterNode, Node: cluster.NodeRow{ID: id, Addr: id, AZ: "a", BootID: boot, Voter: true}})
		require.NoError(t, err)
	}
	register("other", "first")
	_, err := coord.Propose(t.Context(), cluster.Command{Type: cluster.CmdInit, RF: 1, NumRunShards: 1})
	require.NoError(t, err)
	register("n3", "previous")
	node, err := cluster.NewNode(cluster.NodeConfig{NodeID: "n3", BootID: "current", InMemory: true, KeyTTL: time.Hour})
	require.NoError(t, err)
	defer node.Close()
	s := &Store{cfg: Config{NodeID: "n3"}, coord: coord}
	s.startedFlag.Store(true)
	s.nodePtr.Store(node)
	require.Empty(t, coord.Table().ShardsForNode("n3"))
	require.Equal(t, statusNotReady, s.ReadyStatus().Status)
	register("n3", "current")
	require.Equal(t, statusReady, s.ReadyStatus().Status)
}
