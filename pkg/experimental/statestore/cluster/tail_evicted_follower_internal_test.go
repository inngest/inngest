package cluster

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// TestExpandGuardBlocksTailEvictedPeer makes a Tail of 4 records that keeps
// LSN 7 to 10.  a peer whose nextLSN the dispatch moved to the Tail start but
// whose acked LSN is 3 must not start an expansion, because it does not have
// LSN 4 to 6.  a peer that acked LSN 6 must start one.
func TestExpandGuardBlocksTailEvictedPeer(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_762_400_000, 0))
	tail := NewTail(0, 4)
	for lsn := uint64(1); lsn <= 10; lsn++ {
		tail.Append(wal.Record{
			Type:       wal.RecUpdateMeta,
			ShardID:    1,
			Term:       1,
			LSN:        lsn,
			PrefixHash: lsn,
			Payload:    []byte("x"),
		})
	}
	if got := tail.MinLSN(); got != 7 {
		t.Fatalf("tail starts at LSN %d, want 7", got)
	}
	rep := NewReplicator(ReplicatorConfig{
		ShardID:  1,
		NodeID:   "n1",
		Epoch:    1,
		Term:     1,
		Replicas: []string{"n1"},
		InSync:   []string{"n1"},
		Clock:    clk,
		Tail:     tail,
	})
	defer rep.Stop()
	rep.committedLSN.Store(3)

	check := func(acked uint64) expandAction {
		rep.mu.Lock()
		defer rep.mu.Unlock()
		p := rep.newPeerLocked("n2", false, false, false, 7)
		p.expanding = true
		p.seenPostCatchupAck = true
		p.ackedLSN = acked
		p.nextLSN = 7
		action, _ := rep.checkExpandLocked(p, 0)
		p.cancel()
		return action
	}
	if got := check(3); got != expandActionNone {
		t.Fatalf("peer with acked LSN 3 and Tail start 7 got expand action %v, want none", got)
	}
	if got := check(6); got != expandActionBegin {
		t.Fatalf("peer with acked LSN 6 and Tail start 7 got expand action %v, want begin", got)
	}
}

// TestLeaderCommittedLSNResetsOnHigherTerm checks that the follower drops the
// commit point of an old primary.  without the reset, a commit point from the
// old term stays above the durable LSN and the stall check of the node sees
// a primary that does not feed the follower.
func TestLeaderCommittedLSNResetsOnHigherTerm(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_762_400_000, 0))
	f := NewFollower(1, nil, clk)
	f.UpdateMembership(1, 1)
	f.HandleBatch(ReplBatchMsg{
		ShardID:            1,
		Epoch:              1,
		Term:               1,
		LeaderCommittedLSN: 100,
	})
	if got := f.LeaderCommittedLSN(); got != 100 {
		t.Fatalf("term 1 commit point %d, want 100", got)
	}
	f.HandleBatch(ReplBatchMsg{
		ShardID:            1,
		Epoch:              1,
		Term:               2,
		LeaderCommittedLSN: 5,
	})
	if got := f.LeaderCommittedLSN(); got != 5 {
		t.Fatalf("commit point %d after a term 2 batch, want 5", got)
	}
	f.UpdateMembership(1, 3)
	if got := f.LeaderCommittedLSN(); got != 0 {
		t.Fatalf("commit point %d after the follower accepts term 3, want 0", got)
	}
}

// TestKVFollowerLateApplyNoStallCatchup writes to a KV shard with a
// KVCommitPersistInterval of twice DefaultSlowFollowerDuration.  the KV
// follower writes each record to its WAL at once, but its applied LSN stays
// below the primary commit point for longer than DefaultSlowFollowerDuration.
// the stall check of the follower node must not start a catchup for it.
func TestKVFollowerLateApplyNoStallCatchup(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const reportInterval = 100 * time.Millisecond
	const step = reportInterval / 4
	bound := DefaultSlowFollowerDuration

	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	mt := NewMemTransport(clk)
	coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   "n1",
		LeaderAddr: "n1:9000",
		LeaseTTL:   30 * time.Second,
		MaxDrift:   time.Second,
	})
	defer func() { _ = coord.Close() }()
	_, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{
				ID:     "n1",
				Addr:   "n1:9000",
				AZ:     "az-a",
				BootID: "n1-boot-1",
				Voter:  true,
			},
			{
				ID:     "n2",
				Addr:   "n2:9000",
				AZ:     "az-b",
				BootID: "n2-boot-1",
				Voter:  true,
			},
		},
		RF:           2,
		NumRunShards: 1,
		NumKVShards:  1,
		LeaseTTLMS:   int64((30 * time.Second) / time.Millisecond),
		MaxDriftMS:   int64(time.Second / time.Millisecond),
	})
	require.NoError(t, err)

	tbl := coord.Table()
	var sid uint32
	var primaryID, followerID string
	for id, sr := range tbl.Shards {
		if sr.Kind != ShardKindKV {
			continue
		}
		sid = id
		primaryID = sr.Primary
		for _, r := range sr.Replicas {
			if r != primaryID {
				followerID = r
			}
		}
	}
	require.NotZero(t, sid)
	require.NotEmpty(t, followerID)

	makeNode := func(id string, seed uint64) *Node {
		disk := newKVGateNodeDisk(seed)
		n, err := NewNode(NodeConfig{
			NodeID:                  id,
			BootID:                  id + "-boot-1",
			Addr:                    id + ":9000",
			AZ:                      "az-a",
			Voter:                   true,
			Clock:                   clk,
			WALFS:                   disk.walFS,
			ShardFSFactory:          disk.shardFactory(),
			KVPebbleFS:              vfs.NewMem(),
			Coordinator:             coord,
			Transport:               mt,
			ReportInterval:          reportInterval,
			KVCommitPersistInterval: 2 * bound,
			KeyTTL:                  time.Hour,
			ClaimTTL:                30 * time.Second,
		})
		require.NoError(t, err)
		mt.Register(id+":9000", n.HandleRPC)
		return n
	}
	fNode := makeNode(followerID, 9302)
	pNode := makeNode(primaryID, 9201)
	require.NoError(t, fNode.Start(ctx))
	require.NoError(t, pNode.Start(ctx))
	defer func() {
		_ = pNode.Close()
		_ = fNode.Close()
	}()
	require.NoError(t, fNode.ReconcileTable(ctx, tbl))
	require.NoError(t, pNode.ReconcileTable(ctx, tbl))

	report := func() {
		_, _ = pNode.SendReport(ctx)
		_, _ = fNode.SendReport(ctx)
	}
	require.Eventually(t, func() bool {
		clk.Advance(reportInterval)
		report()
		pRep := pNode.Replica(sid)
		fRep := fNode.Replica(sid)
		return pRep != nil && pRep.IsOpen() && fRep != nil && fRep.Mode() == ModeFollower
	}, 5*time.Second, 20*time.Millisecond, "primary must open and follower must be in ModeFollower")

	pKV := pNode.KVShard(sid)
	require.NotNil(t, pKV)
	f := fNode.Replica(sid).Follower()
	// maxStill is the longest time that the applied LSN stays below the commit
	// point and does not move.
	var lastApplied uint64
	var stillSince, maxStill time.Duration
	for elapsed := time.Duration(0); elapsed < 3*bound; elapsed += step {
		key := kvTestKey(t, kvstore.KindValue, "late-apply", fmt.Sprintf("k%d", elapsed/step))
		_, err := pKV.Table().Set(ctx, kvstore.SetReq{
			Key:   key,
			Value: []byte("v"),
		})
		require.NoError(t, err)
		clk.Advance(step)
		if elapsed%reportInterval == 0 {
			report()
		}
		_, _, applied, _, _, _ := f.ReportStats()
		if applied != lastApplied || applied >= f.LeaderCommittedLSN() {
			lastApplied = applied
			stillSince = elapsed
		}
		maxStill = max(maxStill, elapsed-stillSince)
		require.False(t, fNode.Replica(sid).NeedsCatchup(), "KV follower needs catchup after %v of writes", elapsed)
	}
	_, durable, _, _, _, _ := f.ReportStats()
	t.Logf("applied LSN %d, durable LSN %d, longest still applied LSN %v", lastApplied, durable, maxStill)
	require.GreaterOrEqual(t, maxStill, bound, "the KV follower applied LSN never stayed below the commit point for %v", bound)
	require.False(t, fNode.Replica(sid).NeedsCatchup())
}
