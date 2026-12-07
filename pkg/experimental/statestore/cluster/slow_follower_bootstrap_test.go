package cluster_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func makeSlowFollowerTestDataRecord(shardID, term, lsn, prevHash uint64) wal.Record {
	payload := []byte("kv-write")
	h := wal.NextPrefixHash(prevHash, term, lsn, wal.RecKVOp, payload)
	return wal.Record{
		Type:       wal.RecKVOp,
		ShardID:    uint32(shardID),
		Term:       term,
		LSN:        lsn,
		PrefixHash: h,
		Payload:    payload,
	}
}

func makeSlowFollowerTestBarrierRecord(shardID, term, lsn, prevTerm, prevLSN, prevHash uint64) wal.Record {
	payload := wal.EncodeTermBarrier(wal.TermBarrierPayload{
		Term:     term,
		PrevTerm: prevTerm,
		PrevLSN:  prevLSN,
	})
	h := wal.NextPrefixHash(prevHash, term, lsn, wal.RecTermBarrier, payload)
	return wal.Record{
		Type:       wal.RecTermBarrier,
		ShardID:    uint32(shardID),
		Term:       term,
		LSN:        lsn,
		PrefixHash: h,
		Payload:    payload,
	}
}

type bootstrapSlowHarness struct {
	clk         *sim.SimClock
	coord       *cluster.MemCoordinator
	ctrl        *cluster.Controller
	mt          *cluster.MemTransport
	nodes       []cluster.NodeRow
	targetNode  string
	reps        map[uint32]*cluster.Replicator
	lastLSN     map[uint32]uint64
	lastHash    map[uint32]uint64
	slowEvents  atomic.Int32
	shrinkCalls atomic.Int32
	ackDelayNS  map[string]*atomic.Int64
}

func newBootstrapSlowHarness(t *testing.T, numShards int) *bootstrapSlowHarness {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_768_000_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	t.Cleanup(func() { _ = coord.Close() })
	mt := cluster.NewMemTransport(clk)

	nodes := []cluster.NodeRow{
		{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "boot-1"},
		{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "boot-2"},
		{ID: "n3", Addr: "n3:9000", AZ: "az-c", BootID: "boot-3"},
	}

	tbl, err := coord.Propose(ctx, cluster.Command{
		Type:         cluster.CmdInit,
		Nodes:        nodes,
		RF:           3,
		NumRunShards: numShards,
	})
	require.NoError(t, err)

	// Force n1 to be primary on every shard so n2 is an in-sync follower on all
	// numShards shards (allowing a false-positive cascade across >= 3 shards to
	// trip AntiFlapMaxShrinks = 3 and mark n2 Degraded).
	for _, sid := range tbl.RunShardIDs {
		sh, ok := tbl.Shard(sid)
		require.True(t, ok)
		if sh.Primary != "n1" {
			tbl, err = coord.Propose(ctx, cluster.Command{
				Type:            cluster.CmdElectPrimary,
				ShardID:         sid,
				ExpectedEpoch:   sh.Epoch,
				ExpectedTerm:    sh.Term,
				NodeID:          "n1",
				CandidateBootID: "boot-1",
				CandidateTerm:   sh.Term,
				NewInSync:       []string{"n1", "n2", "n3"},
			})
			require.NoError(t, err)
			sh, _ = tbl.Shard(sid)
		}
		tbl, err = coord.Propose(ctx, cluster.Command{
			Type:           cluster.CmdConfirmTermBarrier,
			ShardID:        sid,
			ExpectedEpoch:  sh.Epoch,
			ExpectedTerm:   sh.Term,
			NodeID:         sh.Primary,
			ProposerNodeID: sh.Primary,
			ProposerBootID: sh.PrimaryBootID,
			Term:           sh.Term,
		})
		require.NoError(t, err)
	}

	h := &bootstrapSlowHarness{
		clk:        clk,
		coord:      coord,
		mt:         mt,
		nodes:      nodes,
		targetNode: "n2",
		reps:       make(map[uint32]*cluster.Replicator, numShards),
		lastLSN:    make(map[uint32]uint64, numShards),
		lastHash:   make(map[uint32]uint64, numShards),
		ackDelayNS: map[string]*atomic.Int64{
			"n2": new(atomic.Int64),
			"n3": new(atomic.Int64),
		},
	}

	// Register mock follower RPC handlers for n2 and n3.
	for _, peerID := range []string{"n2", "n3"} {
		pid := peerID
		peerDur := make(map[uint32]*atomic.Uint64, numShards)
		for _, sid := range tbl.RunShardIDs {
			peerDur[sid] = new(atomic.Uint64)
		}
		mt.Register(pid+":9000", func(_ context.Context, _ uint8, payload []byte) (uint8, []byte, error) {
			batch, decErr := cluster.DecodeReplBatch(payload)
			if decErr != nil {
				return 0, nil, decErr
			}
			if d := time.Duration(h.ackDelayNS[pid].Load()); d > 0 {
				if pid == "n2" && h.ackDelayNS["n3"].Load() == 0 && len(batch.Records) > 0 {
					// Let fast peer n3 complete its RPC and record 0ms RTT before
					// advancing the shared SimClock, preventing -race scheduling
					// from attributing n2's simulated delay to n3 as well.
					last := batch.Records[len(batch.Records)-1].LSN
					if rep := h.reps[batch.ShardID]; rep != nil {
						for range 1000 {
							if rep.PeerAckedLSN("n3") >= last {
								break
							}
							time.Sleep(50 * time.Microsecond)
						}
					}
				}
				clk.Advance(d)
			}
			dur := peerDur[batch.ShardID]
			if n := len(batch.Records); n > 0 {
				last := batch.Records[n-1].LSN
				for {
					prev := dur.Load()
					if last <= prev || dur.CompareAndSwap(prev, last) {
						break
					}
				}
			}
			cur := dur.Load()
			return cluster.MsgReplAck, cluster.EncodeReplAck(cluster.ReplAckMsg{
				ShardID:    batch.ShardID,
				Epoch:      batch.Epoch,
				Term:       batch.Term,
				OK:         true,
				LastTerm:   batch.Term,
				DurableLSN: cur,
				AppliedLSN: cur,
			}), nil
		})
	}

	h.ctrl = cluster.NewController(coord, cluster.ControllerConfig{
		Clock:                         clk,
		SlowFollowerThresholdUS:       8000,
		SlowFollowerDuration:          3 * time.Second,
		AntiFlapMaxShrinks:            3,
		RF1CircuitBreakerRatio:        0.50,
		CorrelatedAZBrownoutThreshold: 100, // disable AZ brownout guard so only slow-follower detection gates shrinks
		PrimaryShrinkFunc: func(pctx context.Context, primaryNodeID string, shardID uint32, targetNodeID string, expectedTerm, expectedEpoch uint64) error {
			h.shrinkCalls.Add(1)
			sh, _ := coord.Table().Shard(shardID)
			updated, pErr := coord.Propose(pctx, cluster.Command{
				Type:           cluster.CmdShrinkInSync,
				ShardID:        shardID,
				ExpectedEpoch:  expectedEpoch,
				ExpectedTerm:   expectedTerm,
				ProposerNodeID: primaryNodeID,
				ProposerBootID: sh.PrimaryBootID,
				NodeID:         targetNodeID,
			})
			if pErr == nil && updated != nil {
				if row, ok := updated.Shard(shardID); ok {
					h.reps[shardID].UpdateMembers(row.Epoch, row.Term, row.Replicas, row.InSync, row.Expanding)
				}
			}
			return pErr
		},
	})

	for _, sid := range tbl.RunShardIDs {
		sh, _ := tbl.Shard(sid)
		rep := cluster.NewReplicator(cluster.ReplicatorConfig{
			ShardID:                 sid,
			NodeID:                  "n1",
			Epoch:                   sh.Epoch,
			Term:                    sh.Term,
			Replicas:                sh.Replicas,
			InSync:                  sh.InSync,
			Clock:                   clk,
			Transport:               mt.Client("n1:9000"),
			Tail:                    cluster.NewTail(0, 0),
			AckTimeout:              100 * time.Millisecond,
			SlowFollowerThresholdUS: 8000,
			SlowFollowerDuration:    3 * time.Second,
			ResolveAddr:             func(id string) string { return id + ":9000" },
			OnSlowFollower: func(peerID string, _ bool, _ uint64) {
				if peerID == h.targetNode {
					h.slowEvents.Add(1)
				}
			},
		})
		t.Cleanup(rep.Stop)
		h.reps[sid] = rep
	}

	return h
}

func (h *bootstrapSlowHarness) replicateBarrier(t *testing.T, shardID uint32) {
	t.Helper()
	sh, _ := h.coord.Table().Shard(shardID)
	prevLSN := h.lastLSN[shardID]
	lsn := prevLSN + 1
	rec := makeSlowFollowerTestBarrierRecord(uint64(shardID), sh.Term, lsn, sh.Term, prevLSN, h.lastHash[shardID])
	require.NoError(t, h.reps[shardID].Replicate(context.Background(), rec))
	h.lastLSN[shardID] = lsn
	h.lastHash[shardID] = rec.PrefixHash
}

func (h *bootstrapSlowHarness) replicateData(t *testing.T, shardID uint32) {
	t.Helper()
	sh, _ := h.coord.Table().Shard(shardID)
	lsn := h.lastLSN[shardID] + 1
	rec := makeSlowFollowerTestDataRecord(uint64(shardID), sh.Term, lsn, h.lastHash[shardID])
	require.NoError(t, h.reps[shardID].Replicate(context.Background(), rec))
	h.lastLSN[shardID] = lsn
	h.lastHash[shardID] = rec.PrefixHash
}

func (h *bootstrapSlowHarness) reportAndStep(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	tbl := h.coord.Table()
	for _, n := range h.nodes {
		shards := make(map[uint32]cluster.ShardReport, len(tbl.RunShardIDs))
		for _, sid := range tbl.RunShardIDs {
			sh := tbl.Shards[sid]
			committed := h.reps[sid].CommittedLSN()
			if n.ID == "n1" {
				shards[sid] = cluster.ShardReport{
					ShardID:          sid,
					Term:             sh.Term,
					Role:             "primary",
					Open:             true,
					DurableLSN:       committed,
					AppliedLSN:       committed,
					CommittedLSN:     committed,
					FollowerAckP99US: h.reps[sid].FollowerAckP99US(),
				}
			} else {
				acked := h.reps[sid].PeerAckedLSN(n.ID)
				shards[sid] = cluster.ShardReport{
					ShardID:      sid,
					Term:         sh.Term,
					Role:         "follower",
					Open:         true,
					DurableLSN:   acked,
					AppliedLSN:   acked,
					CommittedLSN: committed,
				}
			}
		}
		_, err := h.coord.Report(ctx, cluster.NodeReport{
			NodeID: n.ID,
			BootID: n.BootID,
			Shards: shards,
		})
		require.NoError(t, err)
	}
	require.NoError(t, h.ctrl.Step(ctx))
}

func TestSlowFollowerBootstrapIdleShardsDoNotLatchDegraded(t *testing.T) {
	t.Run("bootstrap RecTermBarrier 15ms ack across 4 idle shards causes zero shrinks and Degraded remains false", func(t *testing.T) {
		h := newBootstrapSlowHarness(t, 4)

		// Simulate simultaneous Pebble DB open causing a one-time 15ms
		// RecTermBarrier replication ack on n2 across all 4 shards.
		h.ackDelayNS["n2"].Store(int64(15 * time.Millisecond))
		for _, sid := range h.coord.Table().RunShardIDs {
			h.replicateBarrier(t, sid)
		}
		h.ackDelayNS["n2"].Store(0)

		// Verify FollowerAckP99US never latches >8ms from term barriers.
		for _, sid := range h.coord.Table().RunShardIDs {
			p99 := h.reps[sid].FollowerAckP99US()
			require.LessOrEqual(t, p99["n2"], uint64(8000), "shard %d RecTermBarrier must not pollute FollowerAckP99US", sid)
		}

		// Keep all 4 shards idle for 5+ seconds across periodic 300ms reports.
		for range 20 {
			h.reportAndStep(t)
			h.clk.Advance(300 * time.Millisecond)
		}
		h.reportAndStep(t)

		require.Zero(t, h.slowEvents.Load(), "idle shards must not fire OnSlowFollower")
		require.Zero(t, h.shrinkCalls.Load(), "controller must perform 0 shrinks on idle shards")
		tbl := h.coord.Table()
		require.False(t, tbl.Nodes["n2"].Degraded, "healthy follower n2 must remain Degraded == false")
		for _, sid := range tbl.RunShardIDs {
			sh := tbl.Shards[sid]
			require.Contains(t, sh.InSync, "n2", "shard %d must keep n2 in InSync", sid)
		}
	})

	t.Run("single 15ms data-batch spike followed by 5s idle causes zero shrinks and Degraded remains false", func(t *testing.T) {
		h := newBootstrapSlowHarness(t, 4)

		// One 15ms data-batch spike on each of the 4 shards, then 5+ seconds idle.
		h.ackDelayNS["n2"].Store(int64(15 * time.Millisecond))
		for _, sid := range h.coord.Table().RunShardIDs {
			h.replicateData(t, sid)
		}
		h.ackDelayNS["n2"].Store(0)

		for range 20 {
			for _, sid := range h.coord.Table().RunShardIDs {
				p99 := h.reps[sid].FollowerAckP99US()
				require.LessOrEqual(t, p99["n2"], uint64(8000), "single data-batch spike must not latch FollowerAckP99US > 8ms on shard %d", sid)
			}
			h.reportAndStep(t)
			h.clk.Advance(300 * time.Millisecond)
		}
		h.reportAndStep(t)

		require.Zero(t, h.slowEvents.Load())
		require.Zero(t, h.shrinkCalls.Load())
		require.False(t, h.coord.Table().Nodes["n2"].Degraded)
		for _, sid := range h.coord.Table().RunShardIDs {
			require.Contains(t, h.coord.Table().Shards[sid].InSync, "n2")
		}
	})

	t.Run("single 15ms data-batch spike followed by low-traffic fast writes causes zero shrinks", func(t *testing.T) {
		h := newBootstrapSlowHarness(t, 4)

		// One 15ms data-batch spike, then 20 fast (500us) batches spread over 5s
		// (< 100 batches, so naive P99 over a 10s window would stay latched at 15ms).
		h.ackDelayNS["n2"].Store(int64(15 * time.Millisecond))
		for _, sid := range h.coord.Table().RunShardIDs {
			h.replicateData(t, sid)
		}
		h.ackDelayNS["n2"].Store(int64(500 * time.Microsecond))

		for range 20 {
			h.clk.Advance(250 * time.Millisecond)
			for _, sid := range h.coord.Table().RunShardIDs {
				h.replicateData(t, sid)
				p99 := h.reps[sid].FollowerAckP99US()
				require.LessOrEqual(t, p99["n2"], uint64(8000), "single outlier followed by fast writes must not latch FollowerAckP99US > 8ms on shard %d", sid)
			}
			h.reportAndStep(t)
		}

		require.Zero(t, h.slowEvents.Load())
		require.Zero(t, h.shrinkCalls.Load())
		require.False(t, h.coord.Table().Nodes["n2"].Degraded)
	})

	t.Run("short 2-batch 15ms startup burst followed by 5s idle clears before SlowFollowerDuration", func(t *testing.T) {
		h := newBootstrapSlowHarness(t, 4)

		h.ackDelayNS["n2"].Store(int64(15 * time.Millisecond))
		for _, sid := range h.coord.Table().RunShardIDs {
			h.replicateData(t, sid)
			h.replicateData(t, sid)
		}
		h.ackDelayNS["n2"].Store(0)

		for range 20 {
			h.reportAndStep(t)
			h.clk.Advance(300 * time.Millisecond)
		}
		h.reportAndStep(t)

		// After going idle, FollowerAckP99US must have cleared.
		for _, sid := range h.coord.Table().RunShardIDs {
			p99 := h.reps[sid].FollowerAckP99US()
			require.LessOrEqual(t, p99["n2"], uint64(8000))
		}
		require.Zero(t, h.slowEvents.Load())
		require.Zero(t, h.shrinkCalls.Load())
		require.False(t, h.coord.Table().Nodes["n2"].Degraded)
	})

	t.Run("controller refuses to latency-shrink an idle shard with frozen LSN", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_768_100_000, 0))
		coord := cluster.NewMemCoordinator(clk)
		defer func() { _ = coord.Close() }()

		nodes := []cluster.NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "boot-1"},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "boot-2"},
			{ID: "n3", Addr: "n3:9000", AZ: "az-c", BootID: "boot-3"},
		}
		tbl, err := coord.Propose(ctx, cluster.Command{
			Type:         cluster.CmdInit,
			Nodes:        nodes,
			RF:           3,
			NumRunShards: 4,
		})
		require.NoError(t, err)
		for _, sid := range tbl.RunShardIDs {
			sh := tbl.Shards[sid]
			tbl, err = coord.Propose(ctx, cluster.Command{
				Type:           cluster.CmdConfirmTermBarrier,
				ShardID:        sid,
				ExpectedEpoch:  sh.Epoch,
				ExpectedTerm:   sh.Term,
				NodeID:         sh.Primary,
				ProposerNodeID: sh.Primary,
				ProposerBootID: sh.PrimaryBootID,
				Term:           sh.Term,
			})
			require.NoError(t, err)
		}

		ctrl := cluster.NewController(coord, cluster.ControllerConfig{
			Clock:                         clk,
			SlowFollowerThresholdUS:       8000,
			SlowFollowerDuration:          3 * time.Second,
			AntiFlapMaxShrinks:            3,
			RF1CircuitBreakerRatio:        0.50,
			CorrelatedAZBrownoutThreshold: 100,
		})

		// Report a stale >8ms FollowerAckP99US for 5s while every shard's LSN stays frozen at 1.
		for range 20 {
			cur := coord.Table()
			for _, n := range nodes {
				shards := make(map[uint32]cluster.ShardReport, len(cur.RunShardIDs))
				for _, sid := range cur.RunShardIDs {
					sh := cur.Shards[sid]
					if sh.Primary == n.ID {
						shards[sid] = cluster.ShardReport{
							ShardID:          sid,
							Term:             sh.Term,
							Role:             "primary",
							Open:             true,
							DurableLSN:       1,
							AppliedLSN:       1,
							CommittedLSN:     1,
							FollowerAckP99US: map[string]uint64{"n2": 15_000},
						}
					} else {
						shards[sid] = cluster.ShardReport{
							ShardID:      sid,
							Term:         sh.Term,
							Role:         "follower",
							Open:         true,
							DurableLSN:   1,
							AppliedLSN:   1,
							CommittedLSN: 1,
						}
					}
				}
				_, rErr := coord.Report(ctx, cluster.NodeReport{NodeID: n.ID, BootID: n.BootID, Shards: shards})
				require.NoError(t, rErr)
			}
			require.NoError(t, ctrl.Step(ctx))
			clk.Advance(300 * time.Millisecond)
		}

		cur := coord.Table()
		require.False(t, cur.Nodes["n2"].Degraded)
		for _, sid := range cur.RunShardIDs {
			require.Len(t, cur.Shards[sid].InSync, 3, "idle shard %d with frozen LSN must not be shrunk", sid)
		}
	})

	t.Run("sustained 15ms data batches for >3s still detects and shrinks slow follower", func(t *testing.T) {
		h := newBootstrapSlowHarness(t, 1)
		sid := h.coord.Table().RunShardIDs[0]

		h.ackDelayNS["n2"].Store(int64(15 * time.Millisecond))

		// Drive sustained 15ms data writes every 250ms for > 4s (> 3s SlowFollowerDuration).
		shrunk := false
		for range 20 {
			h.replicateData(t, sid)
			h.reportAndStep(t)
			sh := h.coord.Table().Shards[sid]
			if len(sh.InSync) == 2 {
				shrunk = true
				break
			}
			h.clk.Advance(250 * time.Millisecond)
		}

		require.True(t, shrunk, "follower sustaining 15ms data batches for >3s must be shrunk out of InSync")
		require.GreaterOrEqual(t, h.shrinkCalls.Load(), int32(1))
		require.GreaterOrEqual(t, h.slowEvents.Load(), int32(1))
		sh := h.coord.Table().Shards[sid]
		require.NotContains(t, sh.InSync, "n2")
		require.ElementsMatch(t, []string{"n1", "n3"}, sh.InSync)
	})
}
