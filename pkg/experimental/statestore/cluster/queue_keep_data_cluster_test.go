package cluster

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/stretchr/testify/require"

	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// keepCluster is three nodes with one queue shard. Half of its jobs are above
// the checkpoint of every replica.
type keepCluster struct {
	*qv2CrashCluster
	sid  uint32
	ptr  stqueue.PointerKey
	jobs int
}

func newKeepCluster(t *testing.T) *keepCluster {
	clk := newOffsetWallClock()
	c := &keepCluster{qv2CrashCluster: newQV2CrashCluster(t, clk, nil)}
	tbl := c.coord.Table()
	c.sid = tbl.QueueShardIDs[0]
	c.ptr = makeQueuePointerForGroup(findQueueGroupForShard(t, tbl, c.sid, 0xC4A6), 1, 101)
	c.enqueue(8)
	for _, id := range c.nodeOrder {
		require.NoError(t, c.nodes[id].QueueGroup(c.sid).ReclaimWALContext(t.Context()))
		require.NotZero(t, c.nodes[id].QueueGroup(c.sid).Runtime().CheckpointLSN(),
			"node %s must advance runtime CheckpointLSN on reclaim", id)
	}
	c.enqueue(8)
	// Start the real control-plane controller loop so failover, election
	// refusal, and catchup orchestration run through the production path.
	c.ctrl.Start(c.ctx)
	t.Cleanup(c.ctrl.Stop)
	return c
}

func (c *keepCluster) enqueue(n int) {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(c.t.Context(), 30*time.Second)
	defer cancel()
	for range n {
		_, err := c.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: c.ptr,
			ItemID:  fmt.Appendf(nil, "job-%03d", c.jobs),
			AtMS:    c.clk.NowMS() + 600_000,
			Payload: qv2MakeRealisticPayload('K', uint64(c.jobs+1), 1),
		})
		require.NoError(c.t, err)
		c.jobs++
	}
	primary := c.coord.Table().Shards[c.sid].Primary
	qv2WaitAllReplicasApplied(c.t, c.nodes, c.nodeOrder, c.sid, c.nodes[primary].QueueGroup(c.sid).CommittedLSN())
}

// crashWithGap stops a node and then removes the given number of records after
// its checkpoint from its WAL.
func (c *keepCluster) crashWithGap(id string, records uint64) {
	c.t.Helper()
	lost := c.nodes[id].QueueGroup(c.sid).Runtime().CheckpointLSN() + records
	c.crashNode(id)
	dir := filepath.Join(c.dataDirs[id], "wal")
	open := func() *wal.WAL {
		fs, err := sys.NewOSFileStore(dir)
		require.NoError(c.t, err)
		w, err := wal.Open(fs, wal.WithClock(c.clk), wal.WithPerShardLSN(true))
		require.NoError(c.t, err)
		return w
	}
	w := open()
	st, ok := w.ShardState(c.sid)
	require.True(c.t, ok)
	require.Greater(c.t, st.DurableLSN, lost+1)
	committed := w.PersistedCommittedLSN(c.sid)
	var (
		base wal.Record
		tail []wal.Record
	)
	require.NoError(c.t, w.ReplayShardRange(c.sid, lost, st.DurableLSN, func(rec wal.Record) error {
		rec.Payload = bytes.Clone(rec.Payload)
		if rec.LSN == lost {
			base = rec
			return nil
		}
		tail = append(tail, rec)
		return nil
	}))
	require.NoError(c.t, w.Close())

	// The data directory format file must stay.
	segs, err := filepath.Glob(filepath.Join(dir, "wal*"))
	require.NoError(c.t, err)
	require.NotEmpty(c.t, segs)
	for _, name := range segs {
		require.NoError(c.t, os.Remove(name))
	}
	w = open()
	require.NoError(c.t, w.AppendShardReset(c.sid, base.Term, base.LSN, base.PrefixHash))
	_, err = w.AppendBatch(tail)
	require.NoError(c.t, err)
	require.NoError(c.t, w.PersistCommittedLSN(c.sid, committed))
	got, _ := w.ShardState(c.sid)
	require.Equal(c.t, st, got)
	require.NoError(c.t, w.Close())
}

func (c *keepCluster) kept(id string) *shard.KeptData {
	qg := c.nodes[id].QueueGroup(c.sid)
	if qg == nil {
		return nil
	}
	return qg.Runtime().KeptData()
}

func (c *keepCluster) waitKept(ids ...string) {
	c.t.Helper()
	queueTCPWaitUntil(c.t, 12*time.Second, "replicas report kept data", func() bool {
		reports := c.coord.LatestReports()
		for _, id := range ids {
			if c.kept(id) == nil || !reports[id].Report.Shards[c.sid].KeptData {
				return false
			}
		}
		return true
	})
}

// requireNoPrimaryFor gives the controller time to elect a replica by mistake.
func (c *keepCluster) requireNoPrimaryFor(d time.Duration) {
	c.t.Helper()
	deadline := time.Now().Add(d)
	for {
		c.closedMu.Lock()
		for _, id := range c.nodeOrder {
			if n := c.nodes[id]; n != nil {
				if rep := n.Replica(c.sid); rep != nil && rep.IsOpen() && rep.Mode() == ModePrimary {
					c.closedMu.Unlock()
					c.t.Fatalf("a replica without its data became primary (%s)", id)
				}
			}
		}
		c.closedMu.Unlock()
		if time.Now().After(deadline) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (c *keepCluster) requireJobs() {
	c.t.Helper()
	tbl := c.coord.Table()
	qv2AssertRF3LogicalParity(c.t, c.t.Context(), "after install", c.nodes, c.nodeOrder, c.sid,
		tbl.PartitionsForGroup(c.sid)[0].PartitionID, tbl.Shards[c.sid].Primary, []stqueue.PointerKey{c.ptr}, nil, true)
	p := c.nodes[tbl.Shards[c.sid].Primary].QueueGroup(c.sid).Partition(tbl.PartitionsForGroup(c.sid)[0].PartitionID)
	items, err := p.PeekPointer(c.t.Context(), stqueue.PeekPointerReq{
		Pointer:  c.ptr,
		MaxItems: 512,
	})
	require.NoError(c.t, err)
	require.Len(c.t, items, c.jobs)
}

// The same fault stops all replicas at once. No replica may delete its files,
// because there is no healthy replica to copy from.
func TestQueueClusterKeepsAllCopiesWhenEveryReplicaHasGap(t *testing.T) {
	c := newKeepCluster(t)
	for _, id := range c.nodeOrder {
		c.crashWithGap(id, 2)
	}
	first := make(map[string]shard.KeptData)
	for round := range 2 {
		for _, id := range c.nodeOrder {
			c.reopenNode(id)
		}
		c.waitKept(c.nodeOrder...)
		c.requireNoPrimaryFor(1500 * time.Millisecond)
		for _, id := range c.nodeOrder {
			kept := c.kept(id)
			require.NotNil(t, kept)
			if round == 0 {
				first[id] = *kept
			}
			require.Equal(t, first[id], *kept, "a restart changed the kept data of %s", id)
			require.Equal(t, kept.CommittedLSN, kept.DurableLSN)
			require.Len(t, kept.Partitions, 1)

			// Verify A1+A2 interaction: kept-data replicas MUST report HasLocalData == true
			// so a primary's A2 wipe-admission guard serializes wipes across them.
			rep := c.nodes[id].Replica(c.sid)
			require.NotNil(t, rep)
			require.True(t, rep.HasLocalData(), "%s with kept data must report HasLocalData=true", id)
			sr := c.coord.LatestReports()[id].Report.Shards[c.sid]
			require.True(t, sr.KeptData)
			require.True(t, sr.LocalDataPresent(), "%s ShardReport.LocalDataPresent must be true while keeping data", id)

			ents, err := c.nodes[id].QueueGroup(c.sid).pebbleDB.ListPartitions(c.sid)
			require.NoError(t, err)
			require.Len(t, ents, 1, "%s deleted its partition", id)
		}
		if round == 0 {
			for _, id := range c.nodeOrder {
				c.crashNode(id)
			}
		}
	}
}

func TestQueueClusterInstallsOverKeptDataFromHealthyReplica(t *testing.T) {
	c := newKeepCluster(t)
	healthy := c.nodeOrder[1]
	keptNodes := []string{c.nodeOrder[0], c.nodeOrder[2]}
	for _, id := range c.nodeOrder {
		if id == healthy {
			c.crashNode(id)
		} else {
			c.crashWithGap(id, 2)
		}
	}

	// Reopen the two kept-data followers first so we can confirm BOTH report
	// KeptData=true and HasLocalData=true (A1+A2 contract) before the healthy
	// primary returns and serializes their full-snapshot installs.
	for _, id := range keptNodes {
		c.reopenNode(id)
	}
	c.waitKept(keptNodes...)
	for _, id := range keptNodes {
		require.True(t, c.nodes[id].Replica(c.sid).HasLocalData(),
			"kept-data follower %s must report HasLocalData=true for A2 wipe serialization", id)
	}

	// Now bring back the healthy replica; A2 serializes full-snapshot installs
	// across the two kept-data followers and both converge cleanly.
	c.reopenNode(healthy)
	c.waitAllOpenAndSynced(30 * time.Second)
	require.Equal(t, healthy, c.coord.Table().Shards[c.sid].Primary)
	for _, id := range c.nodeOrder {
		require.Nil(t, c.kept(id))
		require.False(t, c.nodes[id].QueueGroup(c.sid).NeedsCatchup())
	}
	c.enqueue(4)
	c.requireJobs()
}

// One replica lost its disk and the others have different gaps. An operator
// must be able to compare the two, and Client.ForceElectAllowDataLoss RPC must
// refuse to elect the empty replica while any non-removed replica reports kept
// data, and succeed once the kept-data replicas are explicitly removed.
func TestQueueClusterEmptyReplicaCannotReplaceKeptData(t *testing.T) {
	c := newKeepCluster(t)
	a, b, empty := c.nodeOrder[0], c.nodeOrder[1], c.nodeOrder[2]
	c.crashWithGap(a, 1)
	c.crashWithGap(b, 3)
	c.crashNode(empty)
	require.NoError(t, os.RemoveAll(c.dataDirs[empty]))
	require.NoError(t, os.MkdirAll(c.dataDirs[empty], 0o755))
	c.pebbleFS[empty] = vfs.NewCrashableMem()
	for _, id := range c.nodeOrder {
		c.reopenNode(id)
	}
	c.waitKept(a, b)
	c.requireNoPrimaryFor(1500 * time.Millisecond)
	require.Nil(t, c.kept(empty))
	ka, kb := c.kept(a), c.kept(b)
	require.Equal(t, uint64(1), ka.GapEnd-ka.GapStart+1)
	require.Equal(t, uint64(3), kb.GapEnd-kb.GapStart+1)
	require.Equal(t, ka.DurableLSN, kb.DurableLSN)

	// Drive A14 through the REAL Client.ForceElectAllowDataLoss RPC!
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	// Regression test for P2-2: ForceElectAllowDataLoss on a kept-data candidate
	// must be rejected with ErrInvalidCommand referencing RB-13.
	err := c.client.ForceElectAllowDataLoss(ctx, c.sid, a)
	require.ErrorIs(t, err, ErrInvalidCommand)
	require.ErrorContains(t, err, "RB-13")

	err = c.client.ForceElectAllowDataLoss(ctx, c.sid, empty)
	require.ErrorIs(t, err, ErrInvalidCommand)
	require.True(t,
		err != nil && (bytes.Contains([]byte(err.Error()), []byte(a)) || bytes.Contains([]byte(err.Error()), []byte(b))),
		"expected A14 error to name a kept-data replica (%s or %s), got: %v", a, b, err)
	c.requireNoPrimaryFor(500 * time.Millisecond)
	require.Equal(t, ka, c.kept(a))
	require.Equal(t, kb, c.kept(b))

	// Explicitly accept the loss of kept-data replicas via ForceRemoveMember +
	// RemoveNode(Force: true), verifying that ForceElectAllowDataLoss still
	// rejects while one kept-data replica remains, and succeeds once both are removed.
	tbl := c.coord.Table()
	sr, ok := tbl.Shard(c.sid)
	require.True(t, ok)
	nonPrimaryKept, primaryKept := b, a
	if sr.Primary == b {
		nonPrimaryKept, primaryKept = a, b
	}
	if slices.Contains(sr.InSync, nonPrimaryKept) {
		require.NoError(t, c.client.ForceRemoveMember(ctx, c.sid, nonPrimaryKept))
	}
	tbl = c.coord.Table()
	sr, ok = tbl.Shard(c.sid)
	require.True(t, ok)
	_, err = c.coord.Propose(ctx, Command{
		Type:          CmdRemoveReplica,
		ShardID:       c.sid,
		ExpectedEpoch: sr.Epoch,
		NodeID:        nonPrimaryKept,
	})
	require.NoError(t, err)

	// Still one non-removed kept-data replica left -> MUST still reject!
	err = c.client.ForceElectAllowDataLoss(ctx, c.sid, empty)
	require.ErrorIs(t, err, ErrInvalidCommand)
	require.ErrorContains(t, err, primaryKept)

	// Remove the last kept-data replica -> ForceElectAllowDataLoss now succeeds!
	_, err = c.coord.Propose(ctx, Command{
		Type:   CmdRemoveNode,
		NodeID: primaryKept,
		Force:  true,
	})
	require.NoError(t, err)
	require.NoError(t, c.client.ForceElectAllowDataLoss(ctx, c.sid, empty))
}

// Unmounting a shard that holds kept data must NOT wipe its kept files
// (kept.json, private WAL, and Pebble partitions stay intact on disk).
func TestQueueClusterUnmountPreservesKeptData(t *testing.T) {
	c := newKeepCluster(t)
	target := c.nodeOrder[0]
	for _, id := range c.nodeOrder {
		c.crashWithGap(id, 2)
	}
	for _, id := range c.nodeOrder {
		c.reopenNode(id)
	}
	c.waitKept(c.nodeOrder...)

	node := c.nodes[target]
	node.mu.RLock()
	ms := node.replicas[c.sid]
	node.mu.RUnlock()
	require.NotNil(t, ms)
	require.NotNil(t, ms.queueGroup.Runtime().KeptData())

	// Capture kept directory files and Pebble partitions before unmountShard(..., forgetWAL=true).
	metaFS := ms.queueGroup.metaFS
	beforeMeta, err := metaFS.List()
	require.NoError(t, err)
	require.Contains(t, beforeMeta, "kept.json")
	pebbleDB := ms.queueGroup.pebbleDB

	node.unmountShard(ms, true)

	// Kept files and Pebble partitions MUST survive unmountShard!
	afterMeta, err := metaFS.List()
	require.NoError(t, err)
	require.Contains(t, afterMeta, "kept.json")
	require.NotContains(t, afterMeta, "wipe.started")
	ents, err := pebbleDB.ListPartitions(c.sid)
	require.NoError(t, err)
	require.Len(t, ents, 1, "unmountShard must preserve Pebble partitions of a kept-data replica")
}

// Regression test for P2-B: when EVERY replica of a shard holds KeptData (no
// healthy or empty replica exists), ForceElectAllowDataLoss must still reject
// while other replicas remain in the shard (protecting their kept files under
// A14/RB-13), and once the operator removes the other replicas from the shard
// (without removing any node from the cluster), ForceElectAllowDataLoss on the
// sole remaining kept replica must succeed, reset its kept state cleanly, open
// as primary, and serve new traffic.
func TestQueueClusterAllKeptShardRecoverableViaForceElectAllowDataLoss(t *testing.T) {
	c := newKeepCluster(t)
	for _, id := range c.nodeOrder {
		c.crashWithGap(id, 2)
	}
	for _, id := range c.nodeOrder {
		c.reopenNode(id)
	}
	c.waitKept(c.nodeOrder...)
	c.requireNoPrimaryFor(1000 * time.Millisecond)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	tbl := c.coord.Table()
	sr, ok := tbl.Shard(c.sid)
	require.True(t, ok)
	survivor := sr.Primary
	var others []string
	for _, id := range sr.Replicas {
		if id != survivor {
			others = append(others, id)
		}
	}
	require.Len(t, others, 2)

	// While other replicas remain in the shard, ForceElectAllowDataLoss on a
	// kept-data candidate MUST still be rejected with an RB-13 error.
	err := c.client.ForceElectAllowDataLoss(ctx, c.sid, survivor)
	require.ErrorIs(t, err, ErrInvalidCommand)
	require.ErrorContains(t, err, "RB-13")

	// Remove the two non-primary kept replicas from the shard (NO CmdRemoveNode).
	for _, id := range others {
		cur, exists := c.coord.Table().Shard(c.sid)
		require.True(t, exists)
		if slices.Contains(cur.InSync, id) {
			require.NoError(t, c.client.ForceRemoveMember(ctx, c.sid, id))
		}
		cur, exists = c.coord.Table().Shard(c.sid)
		require.True(t, exists)
		_, err = c.coord.Propose(ctx, Command{
			Type:          CmdRemoveReplica,
			ShardID:       c.sid,
			ExpectedEpoch: cur.Epoch,
			NodeID:        id,
		})
		require.NoError(t, err)
	}

	// Non-lossy ForceElect on the sole remaining kept replica MUST still fail.
	err = c.client.ForceElect(ctx, c.sid, survivor)
	require.ErrorIs(t, err, ErrInvalidCommand)
	require.ErrorContains(t, err, "RB-13")

	// ForceElectAllowDataLoss on the sole remaining kept replica MUST succeed!
	require.NoError(t, c.client.ForceElectAllowDataLoss(ctx, c.sid, survivor))

	// Wait for survivor to clear its kept state, promote, confirm term barrier, and open.
	queueTCPWaitUntil(t, 20*time.Second, "sole kept replica resets and opens as primary", func() bool {
		rep := c.nodes[survivor].Replica(c.sid)
		return rep != nil && rep.Mode() == ModePrimary && rep.IsOpen() && c.kept(survivor) == nil
	})

	// Survivor must now serve live writes cleanly!
	_, err = c.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: c.ptr,
		ItemID:  []byte("post-all-kept-recovery-job"),
		AtMS:    c.clk.NowMS() + 600_000,
		Payload: qv2MakeRealisticPayload('R', 999, 1),
	})
	require.NoError(t, err)
}
