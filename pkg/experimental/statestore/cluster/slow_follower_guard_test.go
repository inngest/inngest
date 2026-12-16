package cluster

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

type capturedSlogRecord struct {
	level slog.Level
	msg   string
	attrs map[string]any
}

type testSlogCapture struct {
	mu   sync.Mutex
	recs []capturedSlogRecord
}

func (c *testSlogCapture) Enabled(context.Context, slog.Level) bool { return true }
func (c *testSlogCapture) WithAttrs([]slog.Attr) slog.Handler       { return c }
func (c *testSlogCapture) WithGroup(string) slog.Handler            { return c }
func (c *testSlogCapture) Handle(_ context.Context, r slog.Record) error {
	attrs := make(map[string]any, r.NumAttrs())
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.Any()
		return true
	})
	c.mu.Lock()
	c.recs = append(c.recs, capturedSlogRecord{
		level: r.Level,
		msg:   r.Message,
		attrs: attrs,
	})
	c.mu.Unlock()
	return nil
}

func (c *testSlogCapture) records() []capturedSlogRecord {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]capturedSlogRecord, len(c.recs))
	copy(out, c.recs)
	return out
}

func TestQueueSlowFollowerThresholds(t *testing.T) {
	ctrl := &Controller{cfg: ControllerConfig{}.withDefaults()}
	require.Equal(t, uint64(500_000), ctrl.slowFollowerThresholdUS(ShardKindQueue))
	require.Equal(t, 10*time.Second, ctrl.slowFollowerDuration(ShardKindQueue))

	cfg := ReplicaConfig{Kind: ShardKindQueue}.withDefaults()
	require.Equal(t, ctrl.slowFollowerThresholdUS(ShardKindQueue), cfg.SlowFollowerThresholdUS)
	require.Equal(t, ctrl.slowFollowerDuration(ShardKindQueue), cfg.SlowFollowerDuration)

	cfg.SlowFollowerThresholdUS = 300_000
	cfg.SlowFollowerDuration = 7 * time.Second
	cfg = cfg.withDefaults()
	require.Equal(t, uint64(300_000), cfg.SlowFollowerThresholdUS)
	require.Equal(t, 7*time.Second, cfg.SlowFollowerDuration)
}

func TestSlowFollowerDefaultThresholdsAndDuration(t *testing.T) {
	require.Equal(t, uint64(50_000), DefaultSlowFollowerThresholdUS)
	require.Equal(t, 5*time.Second, DefaultSlowFollowerDuration)

	repCfg := ReplicatorConfig{}.withDefaults()
	require.Equal(t, uint64(50_000), repCfg.SlowFollowerThresholdUS)
	require.Equal(t, 5*time.Second, repCfg.SlowFollowerDuration)

	ctrlCfg := ControllerConfig{}.withDefaults()
	require.Equal(t, uint64(50_000), ctrlCfg.SlowFollowerThresholdUS)
	require.Equal(t, 5*time.Second, ctrlCfg.SlowFollowerDuration)
	require.Equal(t, DefaultSlowFollowerThresholdUS, ctrlCfg.SlowPrimaryThresholdUS)
	require.Equal(t, DefaultSlowFollowerDuration, ctrlCfg.SlowPrimaryDuration)
	require.Equal(t, DefaultSlowFollowerThresholdUS/2, ctrlCfg.SlowPrimaryHealthyFollowerUS)
	require.Equal(t, DefaultSlowFollowerThresholdUS/2, ctrlCfg.AntiFlapHealthyLatencyUS)

	// KV shard defaults remain intact (500ms / 10s, with 250ms 50% hysteresis).
	require.Equal(t, uint64(500_000), ctrlCfg.KVSlowFollowerThresholdUS)
	require.Equal(t, 10*time.Second, ctrlCfg.KVSlowFollowerDuration)
	require.Equal(t, DefaultKVSlowFollowerThresholdUS, ctrlCfg.KVSlowPrimaryThresholdUS)
	require.Equal(t, DefaultKVSlowFollowerThresholdUS/2, ctrlCfg.KVSlowPrimaryHealthyFollowerUS)
	require.Equal(t, DefaultKVSlowFollowerThresholdUS/2, ctrlCfg.KVAntiFlapHealthyLatencyUS)

	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
	coord := NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	nodes := []NodeRow{
		{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1", Voter: true},
		{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2", Voter: true},
		{ID: "n3", Addr: "n3:9000", AZ: "az-c", BootID: "b3", Voter: true},
	}
	tbl, err := coord.Propose(ctx, Command{
		Type:          CmdInit,
		Nodes:         nodes,
		RF:            3,
		NumRunShards:  1,
		NumIdemShards: 1,
	})
	require.NoError(t, err)
	for sid, sh := range tbl.Shards {
		_, err = coord.Propose(ctx, Command{
			Type:           CmdConfirmTermBarrier,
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

	ctrl := NewController(coord, ControllerConfig{
		Clock:                         clk,
		CorrelatedAZBrownoutThreshold: 100,
	})

	runSID := coord.Table().RunShardIDs[0]
	idemSID := coord.Table().IdemShardIDs[0]
	runSh, _ := coord.Table().Shard(runSID)
	idemSh, _ := coord.Table().Shard(idemSID)

	pickFollower := func(sh ShardRow) string {
		for _, id := range sh.InSync {
			if id != sh.Primary {
				return id
			}
		}
		t.Fatalf("no follower in %v", sh.InSync)
		return ""
	}
	runSlowFollower := pickFollower(runSh)
	idemSlowFollower := pickFollower(idemSh)

	reportAll := func(tick uint64, runAckUS, idemAckUS uint64) {
		cur := coord.Table()
		for _, n := range nodes {
			shards := make(map[uint32]ShardReport, len(cur.Shards))
			for sid, sh := range cur.Shards {
				if sh.Primary == n.ID {
					acks := map[string]uint64{}
					for _, peer := range sh.InSync {
						if peer == n.ID {
							continue
						}
						switch {
						case sid == runSID && peer == runSlowFollower:
							acks[peer] = runAckUS
						case sid == idemSID && peer == idemSlowFollower:
							acks[peer] = idemAckUS
						default:
							acks[peer] = 2_000
						}
					}
					shards[sid] = ShardReport{
						ShardID:          sid,
						Term:             sh.Term,
						Role:             "primary",
						Open:             true,
						DurableLSN:       tick * 10,
						CommittedLSN:     tick * 10,
						AppliedLSN:       tick * 10,
						FollowerAckP99US: acks,
					}
				} else {
					shards[sid] = ShardReport{
						ShardID:      sid,
						Term:         sh.Term,
						Role:         "follower",
						Open:         true,
						DurableLSN:   tick * 10,
						CommittedLSN: tick * 10,
						AppliedLSN:   tick * 10,
					}
				}
			}
			_, rErr := coord.Report(ctx, NodeReport{NodeID: n.ID, BootID: n.BootID, Shards: shards})
			require.NoError(t, rErr)
		}
	}

	// Sustained 25ms latency (above old 8ms default, below new 50ms default)
	// for 8s must NOT trigger a latency shrink on either Run or Idem shards.
	var tick uint64
	for range 16 {
		tick++
		clk.Advance(500 * time.Millisecond)
		reportAll(tick, 25_000, 25_000)
		require.NoError(t, ctrl.Step(ctx))
	}
	require.Len(t, coord.Table().Shards[runSID].InSync, 3, "run shard must not shrink at 25ms (< 50ms default)")
	require.Len(t, coord.Table().Shards[idemSID].InSync, 3, "idem shard must not shrink at 25ms (< 50ms default)")

	// Sustained 60ms latency (> 50ms default) for 4s (< 5s default duration)
	// must NOT shrink yet on either Run or Idem shards.
	for range 8 {
		tick++
		clk.Advance(500 * time.Millisecond)
		reportAll(tick, 60_000, 60_000)
		require.NoError(t, ctrl.Step(ctx))
	}
	require.Len(t, coord.Table().Shards[runSID].InSync, 3, "run shard must not shrink before 5s default duration")
	require.Len(t, coord.Table().Shards[idemSID].InSync, 3, "idem shard must not shrink before 5s default duration")

	// Crossing 5s default duration shrinks RF=3 -> RF=2 on both Run and Idem
	// (test one shard at a time so cluster-wide multi-node spike guard does not
	// suppress single-node outlier detection when runSlowFollower != idemSlowFollower).
	for _, tc := range []struct {
		name      string
		sid       uint32
		follower  string
		runAckUS  uint64
		idemAckUS uint64
	}{
		{name: "run", sid: runSID, follower: runSlowFollower, runAckUS: 60_000, idemAckUS: 2_000},
		{name: "idem", sid: idemSID, follower: idemSlowFollower, runAckUS: 2_000, idemAckUS: 60_000},
	} {
		for range 12 {
			tick++
			clk.Advance(500 * time.Millisecond)
			reportAll(tick, tc.runAckUS, tc.idemAckUS)
			require.NoError(t, ctrl.Step(ctx))
		}
		sh := coord.Table().Shards[tc.sid]
		require.Len(t, sh.InSync, 2, "%s shard should shrink RF=3 -> RF=2 after >5s at 60ms", tc.name)
		require.NotContains(t, sh.InSync, tc.follower)
	}
}

func TestSlowFollowerLatencySLANeverShrinksToRF1RunAndIdem(t *testing.T) {
	for _, kind := range []ShardKind{ShardKindRun, ShardKindIdem} {
		t.Run(kind.String()+"_controller", func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
			coord := NewMemCoordinator(clk)
			defer func() { _ = coord.Close() }()

			nodes := []NodeRow{
				{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1", Voter: true},
				{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2", Voter: true},
				{ID: "n3", Addr: "n3:9000", AZ: "az-c", BootID: "b3", Voter: true},
			}
			initCmd := Command{
				Type:  CmdInit,
				Nodes: nodes,
				RF:    3,
			}
			if kind == ShardKindRun {
				initCmd.NumRunShards = 1
			} else {
				initCmd.NumIdemShards = 1
			}
			tbl, err := coord.Propose(ctx, initCmd)
			require.NoError(t, err)

			var sid uint32
			if kind == ShardKindRun {
				sid = tbl.RunShardIDs[0]
			} else {
				sid = tbl.IdemShardIDs[0]
			}
			sh, ok := tbl.Shard(sid)
			require.True(t, ok)
			require.Equal(t, kind, sh.Kind)
			require.Len(t, sh.InSync, 3)

			_, err = coord.Propose(ctx, Command{
				Type:           CmdConfirmTermBarrier,
				ShardID:        sid,
				ExpectedEpoch:  sh.Epoch,
				ExpectedTerm:   sh.Term,
				NodeID:         sh.Primary,
				ProposerNodeID: sh.Primary,
				ProposerBootID: sh.PrimaryBootID,
				Term:           sh.Term,
			})
			require.NoError(t, err)

			ctrl := NewController(coord, ControllerConfig{
				Clock:                         clk,
				RF1CircuitBreakerRatio:        1.0, // even with 100% breaker headroom, latency_sla must never drop to RF=1
				CorrelatedAZBrownoutThreshold: 100,
			})

			sh, _ = coord.Table().Shard(sid)
			var f1, f2 string
			for _, id := range sh.InSync {
				if id == sh.Primary {
					continue
				}
				if f1 == "" {
					f1 = id
				} else {
					f2 = id
				}
			}

			reportLive := func(deadNode string, tick uint64, slowPeer string, slowAckUS uint64) {
				cur := coord.Table()
				curSh := cur.Shards[sid]
				for _, n := range nodes {
					if n.ID == deadNode {
						continue
					}
					var sr ShardReport
					if n.ID == curSh.Primary {
						acks := map[string]uint64{}
						for _, p := range curSh.InSync {
							if p == n.ID {
								continue
							}
							if p == slowPeer {
								acks[p] = slowAckUS
							} else {
								acks[p] = 1_000
							}
						}
						sr = ShardReport{
							ShardID:          sid,
							Term:             curSh.Term,
							Role:             "primary",
							Open:             true,
							DurableLSN:       tick * 10,
							CommittedLSN:     tick * 10,
							AppliedLSN:       tick * 10,
							FollowerAckP99US: acks,
						}
					} else {
						sr = ShardReport{
							ShardID:      sid,
							Term:         curSh.Term,
							Role:         "follower",
							Open:         true,
							DurableLSN:   tick * 10,
							CommittedLSN: tick * 10,
							AppliedLSN:   tick * 10,
						}
					}
					_, rErr := coord.Report(ctx, NodeReport{
						NodeID: n.ID,
						BootID: n.BootID,
						Shards: map[uint32]ShardReport{sid: sr},
					})
					require.NoError(t, rErr)
				}
			}
			reportLive("", 1, f1, 80_000)

			// 1. latency_sla shrinks RF=3 (len(InSync)==3) -> RF=2.
			sh, _ = coord.Table().Shard(sid)
			require.True(t, ctrl.AllowLatencyShrink(coord.Table(), sid, f1, clk.MonoNow()))
			require.NoError(t, ctrl.ProposeLatencyShrink(ctx, sid, f1, sh.Primary, sh.PrimaryBootID, sh.Term, sh.Epoch))
			sh, _ = coord.Table().Shard(sid)
			require.Len(t, sh.InSync, 2)
			require.ElementsMatch(t, []string{sh.Primary, f2}, sh.InSync)

			// 2. latency_sla MUST refuse to shrink RF=2 (len(InSync)==2) -> RF=1,
			//    both via direct ProposeLatencyShrink and via sustained Controller.Step!
			require.False(t, ctrl.AllowLatencyShrink(coord.Table(), sid, f2, clk.MonoNow()))
			err = ctrl.ProposeLatencyShrink(ctx, sid, f2, sh.Primary, sh.PrimaryBootID, sh.Term, sh.Epoch)
			require.ErrorIs(t, err, ErrCircuitBreakerOpen)
			sh, _ = coord.Table().Shard(sid)
			require.Len(t, sh.InSync, 2)

			for tick := uint64(2); tick <= 20; tick++ {
				clk.Advance(500 * time.Millisecond)
				reportLive("", tick, f2, 90_000)
				require.NoError(t, ctrl.Step(ctx))
			}
			sh, _ = coord.Table().Shard(sid)
			require.Len(t, sh.InSync, 2, "Controller.Step must never latency-shrink %s shard down to RF=1", kind)

			// 3. hard_timeout (ProposeTimeoutShrink) MUST still shrink RF=2 -> RF=1
			//    when f2 dies to preserve write availability!
			clk.Advance(3 * time.Second)
			reportLive(f2, 21, "", 0)
			sh, _ = coord.Table().Shard(sid)
			require.NoError(t, ctrl.ProposeTimeoutShrink(ctx, sid, f2, sh.Primary, sh.PrimaryBootID, sh.Term, sh.Epoch))
			sh, _ = coord.Table().Shard(sid)
			require.Equal(t, []string{sh.Primary}, sh.InSync, "hard_timeout must still shrink dead peer from RF=2 to RF=1")
		})

		t.Run(kind.String()+"_replica_handleSlowFollower", func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
			coord := NewMemCoordinator(clk)
			defer func() { _ = coord.Close() }()
			mt := NewMemTransport(clk)

			nodes := []NodeRow{
				{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1", Voter: true},
				{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2", Voter: true},
				{ID: "n3", Addr: "n3:9000", AZ: "az-c", BootID: "b3", Voter: true},
			}
			initCmd := Command{
				Type:  CmdInit,
				Nodes: nodes,
				RF:    3,
			}
			if kind == ShardKindRun {
				initCmd.NumRunShards = 1
			} else {
				initCmd.NumIdemShards = 1
			}
			tbl, err := coord.Propose(ctx, initCmd)
			require.NoError(t, err)

			var sid uint32
			if kind == ShardKindRun {
				sid = tbl.RunShardIDs[0]
			} else {
				sid = tbl.IdemShardIDs[0]
			}
			sh, _ := tbl.Shard(sid)
			primaryID := sh.Primary
			var f1, f2 string
			for _, id := range sh.InSync {
				if id == primaryID {
					continue
				}
				if f1 == "" {
					f1 = id
				} else {
					f2 = id
				}
			}

			ctrl := NewController(coord, ControllerConfig{
				Clock:                         clk,
				RF1CircuitBreakerRatio:        1.0,
				CorrelatedAZBrownoutThreshold: 100,
			})

			replicas := make(map[string]*Replica, len(nodes))
			for idx, n := range nodes {
				walFS := sim.NewSimFS(sim.NewRand(uint64(5000 + idx)))
				coldFS := sim.NewSimFS(sim.NewRand(uint64(6000 + idx)))
				w, wErr := wal.Open(walFS,
					wal.WithClock(clk),
					wal.WithPerShardLSN(true),
					wal.WithSegmentBytes(64<<10),
				)
				require.NoError(t, wErr)
				wc := wal.NewNodeWALCoordinator(w, clk)
				t.Cleanup(func() { _ = wc.Close() })

				repCfg := ReplicaConfig{
					ShardID:     sid,
					Kind:        kind,
					NodeID:      n.ID,
					BootID:      n.BootID,
					SelfAddr:    n.Addr,
					Clock:       clk,
					WALCoord:    wc,
					Transport:   mt.Client(n.Addr),
					Coordinator: coord,
					Controller:  ctrl,
				}
				if kind == ShardKindRun {
					reclaimer := NewDeferredReclaimer()
					eng, eErr := engine.New(
						engine.WithClock(clk),
						engine.WithShardID(sid),
						engine.WithArenaBytes(4<<20),
						engine.WithMaxOverflowBytes(32<<20),
						engine.WithMaxRuns(1024),
						engine.WithColdStore(coldFS, cold.WithSyncIO(true)),
						engine.WithSharedWAL(wc),
						engine.WithReclaimHookWithLSN(reclaimer.Hook),
						engine.WithCommitTracking(true),
						engine.WithStartFenced(true),
						engine.WithKeyTTL(24*time.Hour),
					)
					require.NoError(t, eErr)
					t.Cleanup(func() { _ = eng.Close() })
					repCfg.Engine = eng
					repCfg.DeferredReclaimer = reclaimer
				} else {
					idem, iErr := NewIdemStore(IdemStoreConfig{
						ShardID:        sid,
						Clock:          clk,
						WALCoord:       wc,
						DefaultTTL:     24 * time.Hour,
						CommitTracking: true,
						StartFenced:    true,
					})
					require.NoError(t, iErr)
					t.Cleanup(func() { _ = idem.Close() })
					repCfg.IdemStore = idem
				}

				rep, rErr := NewReplica(repCfg)
				require.NoError(t, rErr)
				t.Cleanup(rep.Stop)
				mt.Register(n.Addr, rep.HandleRPC)
				replicas[n.ID] = rep
			}

			grantReplicaLease := func(r *Replica, ttl time.Duration) {
				sent := r.OnReportSent()
				r.OnReportAck(sent, ttl, clk.NowMS())
			}

			// Apply initial table to followers first, then primary, and grant lease.
			for _, id := range []string{f1, f2, primaryID} {
				require.NoError(t, replicas[id].ApplyTable(ctx, tbl))
			}
			grantReplicaLease(replicas[primaryID], 30*time.Second)

			require.Eventually(t, func() bool {
				cur, ok := coord.Table().Shard(sid)
				return ok && cur.MinCommittedTerm == cur.Term && replicas[primaryID].IsOpen()
			}, 3*time.Second, 5*time.Millisecond, "primary must confirm barrier and open")

			reportCluster := func(deadID string) {
				for _, n := range nodes {
					if n.ID == deadID {
						continue
					}
					_, rErr := coord.Report(ctx, NodeReport{
						NodeID: n.ID,
						BootID: n.BootID,
						Shards: map[uint32]ShardReport{
							sid: replicas[n.ID].BuildReport(),
						},
					})
					require.NoError(t, rErr)
				}
			}
			reportCluster("")

			// 1. latency_sla (isHardTimeout=false) shrinks RF=3 -> RF=2.
			replicas[primaryID].handleSlowFollower(f1, false, 80_000)
			require.Eventually(t, func() bool {
				cur, _ := coord.Table().Shard(sid)
				return len(cur.InSync) == 2 && !slices.Contains(cur.InSync, f1)
			}, 3*time.Second, 5*time.Millisecond, "latency_sla must shrink RF=3 -> RF=2 on %s", kind)

			// Apply updated RF=2 table to primary so its snapshot matches.
			require.NoError(t, replicas[primaryID].ApplyTable(ctx, coord.Table()))
			reportCluster("")

			// 2. latency_sla (isHardTimeout=false) MUST NOT shrink RF=2 -> RF=1.
			replicas[primaryID].handleSlowFollower(f2, false, 80_000)
			// Wait for the background goroutine spawned by handleSlowFollower to finish.
			require.Eventually(t, func() bool {
				replicas[primaryID].slowShrinkMu.Lock()
				_, active := replicas[primaryID].slowShrinkInFlight[slowShrinkKey{peerID: f2, hard: false}]
				replicas[primaryID].slowShrinkMu.Unlock()
				return !active
			}, 2*time.Second, 5*time.Millisecond)
			cur, _ := coord.Table().Shard(sid)
			require.Len(t, cur.InSync, 2, "handleSlowFollower(latency_sla) must NEVER shrink RF=2 -> RF=1 on %s", kind)
			require.Contains(t, cur.InSync, f2)

			// 3. hard_timeout (isHardTimeout=true) MUST shrink dead f2 from RF=2 -> RF=1.
			clk.Advance(3 * time.Second)
			grantReplicaLease(replicas[primaryID], 30*time.Second)
			reportCluster(f2)
			replicas[primaryID].handleSlowFollower(f2, true, 150_000)
			require.Eventually(t, func() bool {
				cur, _ := coord.Table().Shard(sid)
				return slices.Equal(cur.InSync, []string{primaryID})
			}, 3*time.Second, 5*time.Millisecond, "handleSlowFollower(hard_timeout) must shrink dead peer from RF=2 -> RF=1 on %s", kind)
		})
	}
}

func TestWipedSoleISRPrimaryAlertAndNoStaleFailoverRunAndIdem(t *testing.T) {
	for _, kind := range []ShardKind{ShardKindRun, ShardKindIdem} {
		t.Run(kind.String(), func(t *testing.T) {
			capHandler := &testSlogCapture{}
			prevLogger := slog.Default()
			slog.SetDefault(slog.New(capHandler))
			t.Cleanup(func() { slog.SetDefault(prevLogger) })

			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
			coord := NewMemCoordinator(clk)
			defer func() { _ = coord.Close() }()

			nodes := []NodeRow{
				{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1-old", Voter: true},
				{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2", Voter: true},
				{ID: "n3", Addr: "n3:9000", AZ: "az-c", BootID: "b3", Voter: true},
			}
			initCmd := Command{
				Type:  CmdInit,
				Nodes: nodes,
				RF:    3,
			}
			if kind == ShardKindRun {
				initCmd.NumRunShards = 1
			} else {
				initCmd.NumIdemShards = 1
			}
			tbl, err := coord.Propose(ctx, initCmd)
			require.NoError(t, err)

			var sid uint32
			if kind == ShardKindRun {
				sid = tbl.RunShardIDs[0]
			} else {
				sid = tbl.IdemShardIDs[0]
			}
			sh, _ := tbl.Shard(sid)
			primaryID := sh.Primary
			var followers []string
			for _, id := range sh.InSync {
				if id != primaryID {
					followers = append(followers, id)
				}
			}

			// Confirm Term 1 barrier so MinCommittedTerm == 1.
			_, err = coord.Propose(ctx, Command{
				Type:           CmdConfirmTermBarrier,
				ShardID:        sid,
				ExpectedEpoch:  sh.Epoch,
				ExpectedTerm:   sh.Term,
				NodeID:         primaryID,
				ProposerNodeID: primaryID,
				ProposerBootID: sh.PrimaryBootID,
				Term:           sh.Term,
			})
			require.NoError(t, err)

			// Shrink both followers out so primaryID is the sole ISR member (RF=1).
			for _, fID := range followers {
				sh, _ = coord.Table().Shard(sid)
				_, err = coord.Propose(ctx, Command{
					Type:           CmdShrinkInSync,
					ShardID:        sid,
					ExpectedEpoch:  sh.Epoch,
					ExpectedTerm:   sh.Term,
					ProposerNodeID: primaryID,
					ProposerBootID: sh.PrimaryBootID,
					NodeID:         fID,
				})
				require.NoError(t, err)
			}
			sh, _ = coord.Table().Shard(sid)
			require.Equal(t, []string{primaryID}, sh.InSync)
			require.Equal(t, uint64(1), sh.MinCommittedTerm)

			// Simulate sole-ISR primary disk wipe + reboot with fresh BootID.
			newPrimaryBoot := "b-wiped-new"
			regNode := coord.Table().Nodes[primaryID]
			regNode.BootID = newPrimaryBoot
			_, err = coord.Propose(ctx, Command{
				Type: CmdRegisterNode,
				Node: regNode,
			})
			require.NoError(t, err)

			// Report wiped primary in mode="init" with LastTerm=0 (< MinCommittedTerm=1),
			// while non-ISR peers still have stale LastTerm=1 data from before they were shrunk.
			reportAll := func() {
				cur := coord.Table()
				for _, n := range cur.Nodes {
					sr := ShardReport{
						ShardID:    sid,
						Term:       1,
						LastTerm:   1,
						DurableLSN: 50,
						AppliedLSN: 50,
						Role:       "follower",
					}
					if n.ID == primaryID {
						sr = ShardReport{
							ShardID:    sid,
							Term:       0,
							LastTerm:   0,
							DurableLSN: 0,
							AppliedLSN: 0,
							Role:       "init",
						}
					}
					_, rErr := coord.Report(ctx, NodeReport{
						NodeID: n.ID,
						BootID: n.BootID,
						Shards: map[uint32]ShardReport{sid: sr},
					})
					require.NoError(t, rErr)
				}
			}
			reportAll()

			ctrl := NewController(coord, ControllerConfig{Clock: clk})

			// Must NOT elect any stale non-ISR peer, and must emit a clear slog.Error!
			curTbl := coord.Table()
			curSh, _ := curTbl.Shard(sid)
			_, ok := ctrl.SelectElectCandidate(curTbl, curSh, coord.LatestReports(), clk.MonoNow())
			require.False(t, ok, "stale non-ISR peers must not be elected when sole-ISR primary is wiped")

			cmds := ctrl.PlanElect(ctx, curTbl, coord.LatestReports(), clk.MonoNow())
			require.Empty(t, cmds, "PlanElect must return no election commands for wiped sole-ISR %s shard", kind)

			recs := capHandler.records()
			require.Len(t, recs, 1, "expected exactly 1 wiped sole-ISR slog.Error on first PlanElect")
			require.Equal(t, slog.LevelError, recs[0].level)
			require.Equal(t, uint64(sid), recs[0].attrs["shard_id"])
			require.Equal(t, kind.String(), recs[0].attrs["shard_kind"])
			require.Equal(t, primaryID, recs[0].attrs["primary"])
			require.Equal(t, uint64(0), recs[0].attrs["last_term"])
			require.Equal(t, uint64(1), recs[0].attrs["min_committed_term"])
			require.Equal(t, []string{primaryID}, recs[0].attrs["in_sync"])

			// Repeated ticks within the 30s rate-limit window must NOT spam logs or panic.
			for range 10 {
				clk.Advance(time.Second)
				reportAll()
				require.NoError(t, ctrl.Step(ctx))
			}
			require.Len(t, capHandler.records(), 1, "wiped sole-ISR alert must be rate-limited within 30s")

			// After 30s, the alert is emitted again so operators still see the wedged shard.
			clk.Advance(25 * time.Second)
			reportAll()
			require.NoError(t, ctrl.Step(ctx))
			require.Len(t, capHandler.records(), 2, "wiped sole-ISR alert should re-emit after rate-limit interval")

			// Primary must remain unchanged (no illegal election of non-ISR peer).
			afterSh, _ := coord.Table().Shard(sid)
			require.Equal(t, primaryID, afterSh.Primary)
			require.Equal(t, uint64(1), afterSh.Term)
		})
	}
}

func TestRunIdemPrimaryRebalanceUnderLoadedLatency(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_750_000_000, 0))
	coord := NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	nodes := []NodeRow{
		{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1", Voter: true},
		{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2", Voter: true},
		{ID: "n3", Addr: "n3:9000", AZ: "az-c", BootID: "b3", Voter: true},
	}
	tbl, err := coord.Propose(ctx, Command{
		Type:          CmdInit,
		Nodes:         nodes,
		RF:            3,
		NumRunShards:  6,
		NumIdemShards: 6,
	})
	require.NoError(t, err)

	// Skew all Run and Idem primaries onto n1 so n2/n3 have 0 primaries.
	bootByID := map[string]string{"n1": "b1", "n2": "b2", "n3": "b3"}
	for _, sid := range append(slices.Clone(tbl.RunShardIDs), tbl.IdemShardIDs...) {
		sh, ok := coord.Table().Shard(sid)
		require.True(t, ok)
		_, err = coord.Propose(ctx, Command{
			Type:           CmdConfirmTermBarrier,
			ShardID:        sid,
			ExpectedEpoch:  sh.Epoch,
			ExpectedTerm:   sh.Term,
			NodeID:         sh.Primary,
			ProposerNodeID: sh.Primary,
			ProposerBootID: sh.PrimaryBootID,
			Term:           sh.Term,
		})
		require.NoError(t, err)
		sh, _ = coord.Table().Shard(sid)
		if sh.Primary != "n1" {
			_, err = coord.Propose(ctx, Command{
				Type:            CmdTransferPrimary,
				ShardID:         sid,
				ExpectedEpoch:   sh.Epoch,
				ExpectedTerm:    sh.Term,
				ProposerNodeID:  sh.Primary,
				ProposerBootID:  sh.PrimaryBootID,
				FromNode:        sh.Primary,
				ToNode:          "n1",
				CandidateBootID: bootByID["n1"],
			})
			require.NoError(t, err)
			sh, _ = coord.Table().Shard(sid)
			_, err = coord.Propose(ctx, Command{
				Type:           CmdConfirmTermBarrier,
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
	}

	var transfers int
	ctrl := NewController(coord, ControllerConfig{
		Clock: clk,
		TransferPrimaryFunc: func(ctx context.Context, fromNodeID string, shardID uint32, toNodeID string, expectedTerm uint64) error {
			sh, ok := coord.Table().Shard(shardID)
			require.True(t, ok)
			require.Equal(t, fromNodeID, sh.Primary)
			require.Equal(t, expectedTerm, sh.Term)
			_, pErr := coord.Propose(ctx, Command{
				Type:            CmdTransferPrimary,
				ShardID:         shardID,
				ExpectedEpoch:   sh.Epoch,
				ExpectedTerm:    expectedTerm,
				ProposerNodeID:  sh.Primary,
				ProposerBootID:  sh.PrimaryBootID,
				FromNode:        fromNodeID,
				ToNode:          toNodeID,
				CandidateBootID: bootByID[toNodeID],
			})
			if pErr != nil {
				return pErr
			}
			newSh, _ := coord.Table().Shard(shardID)
			_, pErr = coord.Propose(ctx, Command{
				Type:           CmdConfirmTermBarrier,
				ShardID:        shardID,
				ExpectedEpoch:  newSh.Epoch,
				ExpectedTerm:   newSh.Term,
				NodeID:         newSh.Primary,
				ProposerNodeID: newSh.Primary,
				ProposerBootID: newSh.PrimaryBootID,
				Term:           newSh.Term,
			})
			if pErr == nil {
				transfers++
			}
			return pErr
		},
	})

	reportAll := func(applyUS uint64) {
		cur := coord.Table()
		for _, n := range nodes {
			sr := make(map[uint32]ShardReport, len(cur.Shards))
			for sid, sh := range cur.Shards {
				role := "follower"
				open := false
				if sh.Primary == n.ID {
					role = "primary"
					open = true
				}
				sr[sid] = ShardReport{
					ShardID:         sid,
					Term:            sh.Term,
					LastTerm:        sh.Term,
					Role:            role,
					Open:            open,
					DurableLSN:      100,
					CommittedLSN:    100,
					AppliedLSN:      100,
					LocalApplyP99US: applyUS,
					DiskReadP99US:   applyUS,
				}
			}
			_, rErr := coord.Report(ctx, NodeReport{NodeID: n.ID, BootID: n.BootID, Shards: sr})
			require.NoError(t, rErr)
		}
	}

	// First confirm that genuinely slow followers (>= DefaultSlowPrimaryHealthyFollowerUS)
	// are NOT chosen as rebalance targets.
	for range 20 {
		clk.Advance(time.Second)
		reportAll(DefaultSlowPrimaryHealthyFollowerUS + 5_000)
		require.NoError(t, ctrl.Step(ctx))
	}
	require.Zero(t, transfers, "followers at >= DefaultSlowPrimaryHealthyFollowerUS must not receive voluntary primary transfers")

	// Under realistic loaded NVMe apply latency (10ms — well above the old stale 2ms
	// cap, well below DefaultSlowPrimaryHealthyFollowerUS = 25ms), both Run and Idem
	// primaries must rebalance cleanly to 2/2/2 across n1/n2/n3.
	for range 60 {
		clk.Advance(time.Second)
		reportAll(10_000)
		require.NoError(t, ctrl.Step(ctx))
	}

	finalTbl := coord.Table()
	runCounts := map[string]int{}
	for _, sid := range finalTbl.RunShardIDs {
		sh, _ := finalTbl.Shard(sid)
		runCounts[sh.Primary]++
	}
	idemCounts := map[string]int{}
	for _, sid := range finalTbl.IdemShardIDs {
		sh, _ := finalTbl.Shard(sid)
		idemCounts[sh.Primary]++
	}
	require.Equal(t, map[string]int{"n1": 2, "n2": 2, "n3": 2}, runCounts)
	require.Equal(t, map[string]int{"n1": 2, "n2": 2, "n3": 2}, idemCounts)
}
