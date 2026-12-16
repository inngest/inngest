package cluster

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/stretchr/testify/require"
)

func metadataTable(t *testing.T, count int) *MemCoordinator {
	t.Helper()
	coord := NewMemCoordinator(nil)
	t.Cleanup(func() { _ = coord.Close() })
	cmd := Command{
		Type: CmdInit, RF: 3,
		NumRunShards: count / 4, NumIdemShards: count / 4,
		NumKVShards: count / 4, NumQueueShards: count / 4,
	}
	for i := range 3 {
		cmd.Nodes = append(cmd.Nodes, NodeRow{
			ID: fmt.Sprintf("storage-node-%d", i), BootID: fmt.Sprintf("boot-%d", i),
			AZ: fmt.Sprintf("az-%d", i), Addr: fmt.Sprintf("127.0.0.1:%d", 9000+i), Voter: true,
		})
	}
	tbl, err := coord.Propose(t.Context(), cmd)
	require.NoError(t, err)
	raw, err := tbl.MarshalBinary()
	require.NoError(t, err)
	require.Greater(t, len(raw), tcp.MaxSmallFrameBytes)
	require.Less(t, len(raw), tcp.MaxBulkFrameBytes)
	t.Logf("%d shards, %d table bytes", count, len(raw))
	return coord
}

func metadataTCP(t *testing.T, coord *MemCoordinator, cfg tcp.Config, handle func(context.Context, uint8)) (*tcp.Transport, string) {
	t.Helper()
	node := &Node{coord: coord, clock: coord.clock}
	server := tcp.New(cfg)
	t.Cleanup(func() { _ = server.Close() })
	addr, err := server.Listen("127.0.0.1:0", func(ctx context.Context, id uint8, payload []byte) (uint8, []byte, error) {
		handle(ctx, id)
		return node.handleCoordinatorRPC(ctx, id, payload)
	})
	require.NoError(t, err)
	coord.mu.Lock()
	coord.leaderAddr = addr
	coord.mu.Unlock()
	tr := tcp.New(cfg)
	t.Cleanup(func() { _ = tr.Close() })
	return tr, addr
}

func TestMetadataTCPTableReplies(t *testing.T) {
	for _, count := range []int{1024, 4096} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			coord := metadataTable(t, count)
			var proposals atomic.Int32
			tr, addr := metadataTCP(t, coord, tcp.Config{}, func(_ context.Context, id uint8) {
				if id == MsgProposeReq {
					proposals.Add(1)
				}
			})
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			seeds := []string{addr}
			client, err := NewClient(ClientConfig{Transport: tr, Seeds: seeds})
			require.NoError(t, err)
			tbl, err := client.RefreshTable(ctx)
			require.NoError(t, err)
			require.Len(t, tbl.Shards, count)

			rc, err := NewRemoteCoordinator(RemoteCoordinatorConfig{Transport: tr, Seeds: seeds})
			require.NoError(t, err)
			defer rc.Close()
			got, err := rc.RefreshTable(ctx)
			require.NoError(t, err)
			require.Len(t, got.Shards, count)
			reply, err := rc.Report(ctx, NodeReport{NodeID: "storage-node-0", BootID: "boot-0"})
			require.NoError(t, err)
			require.Positive(t, reply.LeaseTTL)
			require.NotNil(t, reply.Table)
			require.Len(t, reply.Table.Shards, count)

			next, err := rc.Propose(ctx, Command{Type: CmdRegisterNode, Node: NodeRow{ID: "joining", BootID: "b1"}})
			require.NoError(t, err)
			require.Len(t, next.Shards, count)
			require.Equal(t, tbl.Version+1, next.Version)
			require.Equal(t, int32(1), proposals.Load())

			// a fresh watcher cannot satisfy the request from the proposal reply.
			watcher, err := NewRemoteCoordinator(RemoteCoordinatorConfig{Transport: tr, Seeds: seeds})
			require.NoError(t, err)
			defer watcher.Close()
			changed, err := watcher.Watch(ctx, tbl.Version)
			require.NoError(t, err)
			require.Equal(t, next.Version, changed.Version)
			require.Len(t, changed.Shards, count)
			require.Zero(t, tr.Stats().ControlRequests)
			require.EqualValues(t, 5, tr.Stats().BulkRequests)
			if count == 4096 {
				require.Positive(t, tr.Stats().ChunksRecv)
			}
		})
	}
}

func TestMetadataTCPProposalReplyTooLarge(t *testing.T) {
	coord := metadataTable(t, 1024)
	var proposals atomic.Int32
	tr, addr := metadataTCP(t, coord, tcp.Config{MaxBulkFrameBytes: tcp.MaxSmallFrameBytes}, func(_ context.Context, id uint8) {
		if id == MsgProposeReq {
			proposals.Add(1)
		}
	})
	rc, err := NewRemoteCoordinator(RemoteCoordinatorConfig{Transport: tr, Seeds: []string{addr}})
	require.NoError(t, err)
	defer rc.Close()
	before := coord.Table().Version
	_, err = rc.Propose(t.Context(), Command{Type: CmdRegisterNode, Node: NodeRow{ID: "joining", BootID: "b1"}})
	require.ErrorIs(t, err, tcp.ErrFrameTooLarge)
	require.Equal(t, before+1, coord.Table().Version)
	require.Equal(t, int32(1), proposals.Load())
}

func TestMetadataTCPLeaseDuringWatchAndTransfer(t *testing.T) {
	coord := metadataTable(t, 4096)
	tbl := coord.Table()
	version := tbl.Version
	rep := NodeReport{NodeID: "storage-node-0", BootID: "boot-0", KnownTableVersion: version, Shards: make(map[uint32]ShardReport)}
	for id, row := range tbl.Shards {
		rep.Shards[id] = ShardReport{ShardID: id, Epoch: row.Epoch, Term: row.Term, Open: true}
	}
	payload, err := EncodeReportReq(rep)
	require.NoError(t, err)
	require.Greater(t, len(payload), tcp.MaxSmallFrameBytes)
	watching := make(chan struct{}, 1)
	getting := make(chan struct{}, 1)
	release := make(chan struct{})
	tr, addr := metadataTCP(t, coord, tcp.Config{
		BulkStreamsPerNode: 1, MaxConcurrentBulkHandlers: 1,
		MaxConcurrentWatchHandlers: 1, MaxConcurrentCoordHandlers: 2,
	}, func(ctx context.Context, id uint8) {
		switch id {
		case MsgWatchTableReq:
			watching <- struct{}{}
		case MsgGetTableReq:
			getting <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
	})
	rc, err := NewRemoteCoordinator(RemoteCoordinatorConfig{
		Transport: tr, Seeds: []string{addr}, WatchTimeout: 15 * time.Second,
	})
	require.NoError(t, err)
	defer rc.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	watchDone := make(chan error, 1)
	go func() {
		_, err := rc.Watch(ctx, version)
		watchDone <- err
	}()
	select {
	case <-watching:
	case <-ctx.Done():
		t.Fatal("watch did not start")
	}

	// hold a table request open on the same stream as the lease renewal.
	getDone := make(chan error, 1)
	go func() {
		_, _, err := tr.CallBulk(ctx, addr, MsgGetTableReq, EncodeGetTableReq(GetTableReq{}))
		getDone <- err
	}()
	select {
	case <-getting:
	case <-ctx.Done():
		t.Fatal("table request did not start")
	}
	renew := func() {
		t.Helper()
		rep.SentMono++
		leaseCtx, stop := context.WithTimeout(ctx, DefaultLeaseTTL)
		defer stop()
		reply, err := rc.Report(leaseCtx, rep)
		require.NoError(t, err)
		require.Positive(t, reply.LeaseTTL)
		require.NotEmpty(t, reply.GrantedShards)
		require.Nil(t, reply.Table)
	}
	renew()
	close(release)
	renew()
	require.NoError(t, <-getDone)
	cancel()
	require.ErrorIs(t, <-watchDone, context.Canceled)
}

func TestMetadataTCPVoterForwarding(t *testing.T) {
	coord := metadataTable(t, 1024)
	tr, addr := metadataTCP(t, coord, tcp.Config{}, func(context.Context, uint8) {})
	local := NewMemCoordinatorWithConfig(MemCoordinatorConfig{LeaderAddr: addr})
	defer local.Close()
	local.SetLeader(false)
	n, err := NewNode(NodeConfig{
		NodeID: "voter", BootID: "boot", Addr: "127.0.0.1:9999", KeyTTL: time.Hour,
		DataDir: t.TempDir(), Coordinator: local, Transport: tr,
	})
	require.NoError(t, err)
	defer n.Close()
	// the first report forwards registration and then the heartbeat.
	reply, err := n.SendReport(t.Context())
	require.NoError(t, err)
	require.Positive(t, reply.LeaseTTL)
	require.EqualValues(t, 2, tr.Stats().BulkRequests)
	require.Zero(t, tr.Stats().ControlRequests)
}
