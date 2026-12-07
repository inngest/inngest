package cluster_test

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
)

const (
	// tailEvictedTailRecords is the TailMaxRecords of every replica.  the
	// writer adds twice this number of records while the follower gets no
	// batch, so the next record of the follower leaves the primary Tail.
	tailEvictedTailRecords = 32
	// tailEvictedReportInterval is the report interval of every node.  the
	// node starts a catchup on a report tick.
	tailEvictedReportInterval = 100 * time.Millisecond
	// tailEvictedStep is the sim time between two writes.
	tailEvictedStep = tailEvictedReportInterval / 4
	// tailEvictedShard is the run shard that the tests stop on one follower.
	tailEvictedShard uint32 = 1
)

// drop modes of tailEvictedCluster.  tailEvictedDropAll drops every
// MsgReplBatch from the primary to the follower.  tailEvictedDropRecords drops
// only the batches with records, so heartbeats still tell the follower the
// commit point.
// tailEvictedOneHeartbeat drops the batches with records, lets the next
// heartbeat through and then switches to tailEvictedDropAll.
const (
	tailEvictedDropNone int32 = iota
	tailEvictedDropAll
	tailEvictedDropRecords
	tailEvictedOneHeartbeat
)

// tailEvictedCluster is three nodes with one run shard.  one follower of the
// shard runs a catchup, and the MsgReplBatch messages to it stop right when it
// sends CatchupDone.  the primary then registers the follower, but the
// follower is not in InSync or Expanding.
type tailEvictedCluster struct {
	t        *testing.T
	gc       *gateCluster
	primary  string
	follower string
	fAddr    string
	seq      uint64

	// armed is set by the CatchupDone of the follower.  dropMode applies
	// only after that.
	armed    atomic.Bool
	dropMode atomic.Int32
	// catchupStarts counts the CatchupStart requests that the follower sends
	// after armed is set.  fullStarts counts the ones that ask for a full
	// snapshot.
	catchupStarts atomic.Int32
	fullStarts    atomic.Int32
}

func newTailEvictedCluster(t *testing.T) *tailEvictedCluster {
	t.Helper()
	gc := newGateCluster(t, gateClusterOpts{
		nodes: []gateNodeSpec{
			{
				ID: "n1",
				AZ: "az-a",
			},
			{
				ID: "n2",
				AZ: "az-b",
			},
			{
				ID: "n3",
				AZ: "az-c",
			},
		},
		rf:             3,
		numRunShards:   1,
		numIdemShards:  1,
		reportInterval: tailEvictedReportInterval,
		tailMaxRecords: tailEvictedTailRecords,
	})
	ids := []uint32{tailEvictedShard}
	for _, id := range gc.nodeOrder {
		gc.applyReplicaLimits(gc.nodes[id], ids)
	}
	row, ok := gc.coord.Table().Shard(tailEvictedShard)
	if !ok {
		t.Fatalf("shard %d not in table", tailEvictedShard)
	}
	te := &tailEvictedCluster{
		t:       t,
		gc:      gc,
		primary: row.Primary,
	}
	for _, id := range row.Replicas {
		if id != row.Primary {
			te.follower = id
			break
		}
	}
	te.fAddr = gc.nodeSpecs[te.follower].Addr
	gc.mt.SetDropHook(te.dropHook)
	return te
}

func (te *tailEvictedCluster) dropHook(from, to string, msgID uint8, payload []byte, _ bool) error {
	if from == te.fAddr && (msgID == cluster.MsgCatchupDoneReq || msgID == cluster.MsgCatchupStartReq) {
		if msgID == cluster.MsgCatchupStartReq && te.armed.Load() {
			if req, err := cluster.DecodeCatchupStartReq(payload); err == nil && req.ShardID == tailEvictedShard {
				te.catchupStarts.Add(1)
				if req.NeedsFullSnapshot {
					te.fullStarts.Add(1)
				}
			}
		}
		if msgID == cluster.MsgCatchupDoneReq {
			if req, err := cluster.DecodeCatchupDoneReq(payload); err == nil && req.ShardID == tailEvictedShard && !req.Abort {
				te.armed.Store(true)
			}
		}
		return nil
	}
	if to != te.fAddr || msgID != cluster.MsgReplBatch || !te.armed.Load() {
		return nil
	}
	batch, err := cluster.DecodeReplBatch(payload)
	if err != nil || batch.ShardID != tailEvictedShard {
		return nil
	}
	switch te.dropMode.Load() {
	case tailEvictedDropAll:
		return fmt.Errorf("test drops replication batches to %s", te.follower)
	case tailEvictedDropRecords:
		if len(batch.Records) > 0 {
			return fmt.Errorf("test drops replication records to %s", te.follower)
		}
	case tailEvictedOneHeartbeat:
		if len(batch.Records) > 0 || !te.dropMode.CompareAndSwap(tailEvictedOneHeartbeat, tailEvictedDropAll) {
			return fmt.Errorf("test drops replication batches to %s", te.follower)
		}
	}
	return nil
}

func (te *tailEvictedCluster) write() {
	te.t.Helper()
	te.seq++
	ctx, cancel := context.WithTimeout(te.gc.ctx, 10*time.Second)
	defer cancel()
	id := gateRunID(uint64(te.gc.clk.NowMS()), te.seq)
	if _, err := te.gc.svc.Create(ctx, gateCreateState(id, "", 0)); err != nil {
		te.t.Fatalf("create run %d: %v", te.seq, err)
	}
}

func (te *tailEvictedCluster) row() cluster.ShardRow {
	row, _ := te.gc.coord.Table().Shard(tailEvictedShard)
	return row
}

func (te *tailEvictedCluster) replica(id string) *cluster.Replica {
	return te.gc.nodes[id].Replica(tailEvictedShard)
}

func (te *tailEvictedCluster) durable(id string) uint64 {
	_, lsn, _, _ := te.replica(id).Engine().WALState()
	return lsn
}

func (te *tailEvictedCluster) diag() string {
	row := te.row()
	return fmt.Sprintf("primary %s, follower %s, InSync %v, Expanding %v, epoch %d, follower lsn %d, primary lsn %d, tail min %d, follower NeedsCatchup %v, catchup starts %d\n%s",
		te.primary, te.follower, row.InSync, row.Expanding, row.Epoch,
		te.durable(te.follower), te.durable(te.primary), te.replica(te.primary).Tail().MinLSN(),
		te.replica(te.follower).NeedsCatchup(), te.catchupStarts.Load(), te.gc.shardDiag())
}

// pump moves the sim clock in steps of tailEvictedStep until cond is true.  it
// writes one run per step when writes is true.  it fails after simBudget of
// sim time.
func (te *tailEvictedCluster) pump(simBudget time.Duration, desc string, writes bool, cond func() bool) time.Duration {
	te.t.Helper()
	start := te.gc.clk.MonoNow()
	waitUntilSim(te.t, te.gc.clk, simBudget, desc, func() bool {
		if cond() {
			return true
		}
		if writes {
			te.write()
		}
		te.gc.advanceClock(tailEvictedStep)
		time.Sleep(time.Millisecond)
		return cond()
	}, te.diag)
	return te.gc.clk.MonoNow() - start
}

// stall removes the follower from InSync, lets its catchup finish and then
// drops its replication batches while the writer moves the primary Tail past
// the next record of the follower.  it returns the primary LSN at the end.
func (te *tailEvictedCluster) stall() uint64 {
	te.t.Helper()
	te.dropMode.Store(tailEvictedDropAll)
	row := te.row()
	if _, err := te.gc.coord.Propose(te.gc.ctx, cluster.Command{
		Type:           cluster.CmdShrinkInSync,
		ShardID:        tailEvictedShard,
		ExpectedEpoch:  row.Epoch,
		ExpectedTerm:   row.Term,
		ProposerNodeID: row.Primary,
		ProposerBootID: row.PrimaryBootID,
		NodeID:         te.follower,
	}); err != nil {
		te.t.Fatalf("CmdShrinkInSync: %v", err)
	}
	te.pump(4*cluster.DefaultSlowFollowerDuration, "follower catchup done", false, func() bool {
		return te.armed.Load() && te.replica(te.follower).Mode() == cluster.ModeFollower
	})
	joined := te.durable(te.follower)
	for range 2 * tailEvictedTailRecords {
		te.write()
	}
	if min := te.replica(te.primary).Tail().MinLSN(); min <= joined+1 {
		te.t.Fatalf("tail starts at lsn %d, want the follower next lsn %d evicted\n%s", min, joined+1, te.diag())
	}
	row = te.row()
	if slices.Contains(row.InSync, te.follower) || slices.Contains(row.Expanding, te.follower) {
		te.t.Fatalf("follower is in the commit quorum before the test heals it\n%s", te.diag())
	}
	return te.durable(te.primary)
}

func (te *tailEvictedCluster) recovered(healLSN uint64) func() bool {
	return func() bool {
		return slices.Contains(te.row().InSync, te.follower) && te.durable(te.follower) >= healLSN
	}
}

// TestTailEvictedFollowerPushedToCatchup stops the replication batches to a
// follower right after its CatchupDone, so the follower is outside InSync and
// Expanding.  the primary Tail then drops the next record of the follower.
// after the batches flow again the primary must make the follower start a
// catchup, and the follower must be back in InSync within half of
// DefaultSlowFollowerDuration.  that is before the follower stall check of the
// node can start the catchup.
func TestTailEvictedFollowerPushedToCatchup(t *testing.T) {
	te := newTailEvictedCluster(t)
	healLSN := te.stall()
	te.dropMode.Store(tailEvictedDropNone)
	took := te.pump(cluster.DefaultSlowFollowerDuration/2, "follower back in InSync", true, te.recovered(healLSN))
	t.Logf("follower back in InSync after %v of sim time and %d catchup starts", took, te.catchupStarts.Load())
}

// TestTailEvictedFollowerPullsCatchup is TestTailEvictedFollowerPushedToCatchup
// with the batches that carry records still dropped, so the batch with the
// LSN gap never reaches the follower.  heartbeats still tell the follower that
// the primary commit point moves.  the stall check of the follower node must
// start a delta catchup within DefaultSlowFollowerDuration and a few report
// intervals.  the primary must not log a recovery of the follower before that
// catchup starts, because until then the follower gets no records.  the test
// lets records through again when that catchup starts, and the follower must
// then be back in InSync.
func TestTailEvictedFollowerPullsCatchup(t *testing.T) {
	te := newTailEvictedCluster(t)
	healLSN := te.stall()
	before := te.catchupStarts.Load()
	fullBefore := te.fullStarts.Load()
	recovered := countRecoveryLogs(t, te.follower, func() bool {
		return te.catchupStarts.Load() == before
	})
	te.dropMode.Store(tailEvictedDropRecords)
	took := te.pump(cluster.DefaultSlowFollowerDuration+8*tailEvictedReportInterval, "follower starts a catchup", true, func() bool {
		return te.catchupStarts.Load() > before
	})
	t.Logf("follower started a catchup after %v of sim time", took)
	if n := te.fullStarts.Load() - fullBefore; n != 0 {
		t.Fatalf("follower asked for %d full snapshot catchups, want a delta catchup\n%s", n, te.diag())
	}
	if n := recovered.Load(); n != 0 {
		t.Fatalf("primary logged %d recoveries of the follower before its catchup\n%s", n, te.diag())
	}
	te.dropMode.Store(tailEvictedDropNone)
	te.pump(cluster.DefaultSlowFollowerDuration/2, "follower back in InSync", true, te.recovered(healLSN))
}

// countRecoveryLogs counts the "peer replication recovered" logs for peerID
// on tailEvictedShard while counting returns true.
func countRecoveryLogs(t *testing.T, peerID string, counting func() bool) *atomic.Int32 {
	t.Helper()
	var n atomic.Int32
	prev := slog.Default()
	// the default handler writes through the log package, which SetDefault
	// sends back to slog.  a new text handler avoids that loop.
	slog.SetDefault(slog.New(&recoveryLogCounter{
		Handler:  slog.NewTextHandler(os.Stderr, nil),
		peerID:   peerID,
		counting: counting,
		n:        &n,
	}))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &n
}

type recoveryLogCounter struct {
	slog.Handler
	peerID   string
	counting func() bool
	n        *atomic.Int32
}

func (h *recoveryLogCounter) Handle(ctx context.Context, rec slog.Record) error {
	if rec.Message == "replicator: peer replication recovered" && h.counting() {
		var peer string
		var shard uint64
		rec.Attrs(func(a slog.Attr) bool {
			switch a.Key {
			case "peer_id":
				peer = a.Value.String()
			case "shard_id":
				shard = a.Value.Uint64()
			}
			return true
		})
		if peer == h.peerID && shard == uint64(tailEvictedShard) {
			h.n.Add(1)
		}
	}
	return h.Handler.Handle(ctx, rec)
}

// TestTailEvictedFollowerStaleCommitNoCatchup lets one heartbeat with a commit
// point above the follower WAL reach the stopped follower, and then drops
// every batch to it, as if the primary stopped.  the commit point that the
// follower knows then does not move, so the stall check must not start a
// catchup within three times DefaultSlowFollowerDuration.
func TestTailEvictedFollowerStaleCommitNoCatchup(t *testing.T) {
	te := newTailEvictedCluster(t)
	te.stall()
	before := te.catchupStarts.Load()
	te.dropMode.Store(tailEvictedOneHeartbeat)
	te.pump(4*tailEvictedReportInterval, "one heartbeat reaches the follower", true, func() bool {
		return te.dropMode.Load() == tailEvictedDropAll
	})
	f := te.replica(te.follower).Follower()
	if c, d := f.LeaderCommittedLSN(), te.durable(te.follower); c <= d {
		t.Fatalf("follower knows commit point %d, want it above its WAL lsn %d\n%s", c, d, te.diag())
	}
	idle := 3 * cluster.DefaultSlowFollowerDuration
	for elapsed := time.Duration(0); elapsed < idle; elapsed += tailEvictedStep {
		te.gc.advanceClock(tailEvictedStep)
		time.Sleep(time.Millisecond)
	}
	if te.replica(te.follower).NeedsCatchup() || te.catchupStarts.Load() != before {
		t.Fatalf("follower started a catchup for a commit point that does not move\n%s", te.diag())
	}
}

// TestTailEvictedFollowerIdleShardNoCatchup keeps the cluster idle for three
// times DefaultSlowFollowerDuration.  the durable LSN of each follower does
// not move, but neither does the commit point of the primary, so no follower
// may start a catchup.
func TestTailEvictedFollowerIdleShardNoCatchup(t *testing.T) {
	te := newTailEvictedCluster(t)
	for range 4 {
		te.write()
	}
	te.pump(4*cluster.DefaultSlowFollowerDuration, "every replica in InSync", false, func() bool {
		return len(te.row().InSync) == 3
	})
	var starts atomic.Int32
	te.gc.mt.SetDropHook(func(_, _ string, msgID uint8, _ []byte, _ bool) error {
		if msgID == cluster.MsgCatchupStartReq {
			starts.Add(1)
		}
		return nil
	})
	idle := 3 * cluster.DefaultSlowFollowerDuration
	for elapsed := time.Duration(0); elapsed < idle; elapsed += tailEvictedStep {
		te.gc.advanceClock(tailEvictedStep)
		time.Sleep(time.Millisecond)
	}
	for _, id := range te.row().Replicas {
		if te.replica(id).NeedsCatchup() {
			t.Fatalf("node %s needs catchup on an idle shard\n%s", id, te.diag())
		}
	}
	if n := starts.Load(); n != 0 {
		t.Fatalf("%d catchups started on an idle shard\n%s", n, te.diag())
	}
	if row := te.row(); len(row.InSync) != 3 {
		t.Fatalf("InSync %v after the idle time, want all three replicas\n%s", row.InSync, te.diag())
	}
}
