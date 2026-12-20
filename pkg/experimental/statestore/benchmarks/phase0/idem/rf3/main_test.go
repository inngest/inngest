package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/clusterfx"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type local struct {
	peers   []clusterfx.PeerConfig
	dirs    []string
	servers [3]*clusterfx.Store
	cfg     config
	ttl     time.Duration
}

func setup(t *testing.T, ttl time.Duration) *local {
	// all three stores share one disk.  sustained sync delays can evict a
	// follower before the next owner check.
	l := &local{ttl: ttl, cfg: config{workers: 32, clients: 3, creates: 64, duplicates: 4, rf: 3, stripes: 4}}
	if s := os.Getenv("IDEM_RF3_CREATES"); s != "" {
		n, err := strconv.Atoi(s)
		require.NoError(t, err)
		require.Greater(t, n, 0)
		l.cfg.creates = n
	}
	for i := range l.servers {
		choose := func() string {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			defer ln.Close()
			return ln.Addr().String()
		}
		peer := clusterfx.PeerConfig{ID: fmt.Sprintf("n%d", i), AZ: fmt.Sprintf("az%d", i), Addr: choose(), RaftAddr: choose(), Voter: true}
		l.peers = append(l.peers, peer)
		l.dirs = append(l.dirs, t.TempDir())
		l.cfg.seeds = append(l.cfg.seeds, peer.Addr)
	}
	t.Cleanup(func() { l.stop(t) })
	l.start(t)
	return l
}
func (l *local) start(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	for i, p := range l.peers {
		s, err := clusterfx.New(clusterfx.Config{
			NodeID: p.ID, AZ: p.AZ, BindAddr: p.Addr, AdvertiseAddr: p.Addr, RaftAddr: p.RaftAddr,
			ShardKinds: cluster.NewShardKindSet(cluster.ShardKindRun, cluster.ShardKindIdem, cluster.ShardKindKV),
			DataDir:    l.dirs[i], Peers: l.peers, ShardCount: 2, IdemShardCount: 2, KVShardCount: 2, ReplicationFactor: 3, BootstrapExpect: 3, KeyTTL: l.ttl,
			Security: clusterfx.SecurityConfig{LoopbackOnly: true}, Observability: clusterfx.ObservabilityConfig{Metrics: clusterfx.MetricsNone},
			Admission: clusterfx.AdmissionConfig{DisableDiskAdmission: true},
			Tuning: clusterfx.TuningConfig{
				WALStripes: l.cfg.stripes, WALDelay: time.Millisecond, SkipDrain: true,
				ReportInterval: 50 * time.Millisecond, StepInterval: 100 * time.Millisecond,
				EngineOpts: []engine.Option{engine.WithArenaBytes(16 << 20), engine.WithMaxOverflowBytes(16 << 20), engine.WithMaxRuns(32768)},
				TuneRaft: func(c *raft.Config) {
					c.HeartbeatTimeout = 150 * time.Millisecond
					c.ElectionTimeout = 150 * time.Millisecond
					c.LeaderLeaseTimeout = 150 * time.Millisecond
					c.CommitTimeout = 10 * time.Millisecond
				},
			}, Logger: logger.VoidLogger(),
		})
		require.NoError(t, err)
		require.NoError(t, s.Start(ctx))
		l.servers[i] = s
	}
	for _, s := range l.servers {
		require.NoError(t, s.WaitReady(ctx))
	}
}
func (l *local) stop(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for i, s := range l.servers {
		if s == nil {
			continue
		}
		wg.Go(func() {
			if err := s.Stop(ctx); err != nil {
				t.Errorf("stop %d: %v", i, err)
			}
		})
		l.servers[i] = nil
	}
	wg.Wait()
}
func (l *local) client(t *testing.T) *pool {
	p, err := connect(t.Context(), l.cfg)
	require.NoError(t, err)
	t.Cleanup(p.close)
	return p
}

var modes = []string{"dedicated", "kv", "colocated"}

func TestRF3(t *testing.T) {
	l := setup(t, time.Hour)
	p := l.client(t)
	ctx := t.Context()
	// WaitReady permits a quorum.  the measurements require all three replicas.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		_, err := p.snapshot(ctx)
		assert.NoError(c, err)
	}, 15*time.Second, 100*time.Millisecond)
	for _, m := range modes {
		t.Run(m, func(t *testing.T) {
			v := variant{m, "test", l.ttl, true}
			fast := v
			fast.guarded = false
			require.NoError(t, p.bench(ctx, fast))
			if v.mode == "colocated" {
				guarded := v
				guarded.run = "guarded"
				require.NoError(t, p.bench(ctx, guarded))
			}
			require.NoError(t, p.race(ctx, v))
			require.NoError(t, p.fixtures(ctx, v, true))
		})
	}
	if t.Failed() {
		return
	}
	p.close()
	l.stop(t)
	l.start(t)
	p = l.client(t)
	for _, m := range modes {
		require.NoError(t, p.fixtures(ctx, variant{m, "test", l.ttl, true}, false))
	}
	t.Log("all owners rediscovered after reopening all three data directories")
}
func TestExpiry(t *testing.T) {
	l := setup(t, 3*time.Second)
	p := l.client(t)
	for _, m := range modes {
		t.Run(m, func(t *testing.T) { require.NoError(t, p.expiry(t.Context(), variant{m, "short", l.ttl, true})) })
	}
}

func TestFailover(t *testing.T) {
	l := setup(t, time.Hour)
	p := l.client(t)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
	defer cancel()
	for _, m := range modes {
		require.NoError(t, p.fixtures(ctx, variant{m, "fail", l.ttl, true}, true))
	}
	key := variant{mode: "colocated", run: "fail"}.key("fixture-1")
	row, _, ok := p.clients[0].Table().RouteRun(id(key, -1))
	require.True(t, ok)
	p.close()
	for i, s := range l.servers {
		if s.NodeID() != row.Primary {
			continue
		}
		require.NoError(t, s.Stop(ctx))
		l.servers[i] = nil
		l.cfg.seeds = append(l.cfg.seeds[:i], l.cfg.seeds[i+1:]...)
		break
	}
	require.Len(t, l.cfg.seeds, 2)
	next := l.client(t)
	require.Eventually(t, func() bool {
		tbl, err := next.clients[0].RefreshTable(ctx)
		if err != nil {
			return false
		}
		sr, ok := tbl.Shard(row.ShardID)
		return ok && sr.Primary != "" && sr.Primary != row.Primary && sr.Term > row.Term
	}, 30*time.Second, 200*time.Millisecond)
	for _, m := range modes {
		require.NoError(t, next.fixtures(ctx, variant{m, "fail", l.ttl, true}, false))
	}
	t.Logf("all owners rediscovered after stopping %s without drain and promoting shard %d", row.Primary, row.ShardID)
}
