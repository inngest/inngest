package clusterfx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/admin"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/tcp"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
)

// testWait bounds every wait of the tests.  a Raft election with the default
// Raft timeouts takes some seconds under the race detector.
const testWait = 60 * time.Second

// freeAddrs returns n loopback addresses with ports that were free when the
// call returned.
func freeAddrs(t *testing.T, n int) []string {
	t.Helper()
	var out []string
	var lns []net.Listener
	for range n {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		lns = append(lns, ln)
		out = append(out, ln.Addr().String())
	}
	for _, ln := range lns {
		_ = ln.Close()
	}
	return out
}

// testConfigs returns the configs of n nodes on loopback.  every node has
// the cluster addresses of all of them as seeds.
func testConfigs(t *testing.T, n, expect, shards, rf int) []Config {
	t.Helper()
	addrs := freeAddrs(t, 3*n)
	var seeds []string
	for i := range n {
		seeds = append(seeds, addrs[3*i])
	}
	var out []Config
	for i := range n {
		out = append(out, Config{
			NamePrefix:        fmt.Sprintf("n%d", i),
			Addr:              addrs[3*i],
			RaftAddr:          addrs[3*i+1],
			HealthAddr:        addrs[3*i+2],
			Seeds:             seeds,
			BootstrapExpect:   expect,
			Shards:            shards,
			RF:                rf,
			AckTimeout:        time.Second,
			DialBackoff:       10 * time.Millisecond,
			HeartbeatInterval: 50 * time.Millisecond,
			HeartbeatTimeout:  time.Second,
			ReplaceAfter:      time.Second,
			DrainTimeout:      20 * time.Second,
			Logger:            logger.VoidLogger(),
		})
	}
	return out
}

// testNode is one call of run on its own goroutine.
type testNode struct {
	t       *testing.T
	cfg     Config
	name    string
	signals chan os.Signal
	done    chan error
	err     error
	exited  bool
}

// startNode calls run with cfg.  it returns when the app is built.
func startNode(t *testing.T, cfg Config) *testNode {
	t.Helper()
	n := &testNode{
		t:       t,
		cfg:     cfg,
		signals: make(chan os.Signal, 2),
		done:    make(chan error, 1),
	}
	stores := make(chan *Store, 1)
	go func() {
		n.done <- run(context.Background(), cfg, n.signals, fx.Invoke(func(s *Store) { stores <- s }))
	}()
	select {
	case s := <-stores:
		n.name = s.Name()
	case err := <-n.done:
		t.Fatalf("node %s did not start: %v", cfg.Addr, err)
	}
	t.Cleanup(func() {
		if !n.exited {
			_ = n.stop(2)
		}
	})
	return n
}

// stop sends signals and returns the error of run.  one signal stops the
// node with a drain.  two signals stop it with no drain.
func (n *testNode) stop(signals int) error {
	n.t.Helper()
	for range signals {
		n.signals <- syscall.SIGTERM
	}
	return n.wait()
}

// wait returns the error of run.
func (n *testNode) wait() error {
	n.t.Helper()
	if n.exited {
		return n.err
	}
	select {
	case n.err = <-n.done:
		n.exited = true
		return n.err
	case <-time.After(testWait):
		n.t.Fatalf("node %s did not stop in %s", n.name, testWait)
		return nil
	}
}

// probe returns "" when GET path on the health server answers 200, or why
// not.
func (n *testNode) probe(path string) string {
	cl := http.Client{
		Timeout: time.Second,
	}
	resp, err := cl.Get("http://" + n.cfg.HealthAddr + path)
	if err != nil {
		return err.Error()
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Sprintf("%d %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return ""
}

// waitReady fails the test when a node does not answer 200 on /ready in
// time.  it returns how long the wait took.
func waitReady(t *testing.T, step string, nodes []*testNode) time.Duration {
	t.Helper()
	started := time.Now()
	deadline := started.Add(testWait)
	for {
		var why []string
		for _, n := range nodes {
			if r := n.probe("/ready"); r != "" {
				why = append(why, n.name+": "+r)
			}
		}
		if len(why) == 0 {
			return time.Since(started)
		}
		if time.Now().After(deadline) {
			t.Fatalf("step %q: not ready after %s, %s, status %s", step, testWait, strings.Join(why, ", "), statusJSON(nodes))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// statusJSON returns the admin status of the cluster as JSON for a failure
// message.
func statusJSON(nodes []*testNode) string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := admin.NewClient(tcp.New(), seedsOf(nodes)).Status(ctx)
	if err != nil {
		return err.Error()
	}
	out, _ := json.Marshal(st)
	return string(out)
}

func seedsOf(nodes []*testNode) []string {
	var out []string
	for _, n := range nodes {
		out = append(out, n.cfg.Addr)
	}
	return out
}

// tableOf returns the table of the first of nodes that answers.
func tableOf(ctx context.Context, t *testing.T, nodes []*testNode) *cluster.Table {
	t.Helper()
	st, err := admin.NewClient(tcp.New(), seedsOf(nodes)).Status(ctx)
	require.NoError(t, err)
	return st.Table
}

// waitDrained fails the test when the table of the first of nodes that
// answers does not show node out of every in-sync set and every primary
// seat in time.  the table of another node can be some commands behind the
// table of the node that drained.
func waitDrained(t *testing.T, step string, nodes []*testNode, node string) {
	t.Helper()
	deadline := time.Now().Add(testWait)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		tbl := tableOf(ctx, t, nodes)
		cancel()
		drained := true
		for _, row := range tbl.Shards {
			if row.Primary == node || slices.Contains(row.InSync, node) {
				drained = false
			}
		}
		if drained {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("step %q: node %s is still in a row of the table %+v", step, node, tbl)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// account is one account with one function and a concurrency limit.
type account struct {
	id    uuid.UUID
	env   uuid.UUID
	fn    uuid.UUID
	shard int
	n     int
}

// grant is one lease the client was given.  lease is the ID of the newest
// extend.
type grant struct {
	account *account
	lease   ulid.ULID
}

func source() constraintapi.LeaseSource {
	return constraintapi.LeaseSource{
		Service:           constraintapi.ServiceExecutor,
		Location:          constraintapi.CallerLocationItemLease,
		RunProcessingMode: constraintapi.RunProcessingModeBackground,
	}
}

// acquire asks for one lease at level all through the client.
func (a *account) acquire(ctx context.Context, cl *cluster.Client) (ulid.ULID, error) {
	a.n++
	key := fmt.Sprintf("%s-%d", a.id, a.n)
	resp, err := cl.Acquire(ctx, &constraintapi.CapacityAcquireRequest{
		IdempotencyKey: key + "-acquire",
		AccountID:      a.id,
		EnvID:          a.env,
		FunctionID:     a.fn,
		Configuration: constraintapi.ConstraintConfig{
			FunctionVersion: 1,
			Concurrency: constraintapi.ConcurrencyConfig{
				FunctionConcurrency: 100,
			},
		},
		Constraints: []constraintapi.ConstraintItem{
			{
				Kind: constraintapi.ConstraintKindConcurrency,
				Concurrency: &constraintapi.ConcurrencyConstraint{
					Mode:  enums.ConcurrencyModeStep,
					Scope: enums.ConcurrencyScopeFn,
				},
			},
		},
		Amount:               1,
		LeaseIdempotencyKeys: []string{key},
		LeaseRunIDs:          map[string]ulid.ULID{},
		CurrentTime:          time.Now(),
		Duration:             constraintapi.MaximumDuration,
		MaximumLifetime:      time.Hour,
		Source:               source(),
		CommitLevel:          constraintapi.CommitLevelAll,
	})
	if err != nil {
		return ulid.ULID{}, err
	}
	if len(resp.Leases) != 1 {
		return ulid.ULID{}, fmt.Errorf("the acquire was denied, got %d leases", len(resp.Leases))
	}
	return resp.Leases[0].LeaseID, nil
}

// extend extends a lease at level all through the client.  the error says so
// when the store no longer has the lease.
func (a *account) extend(ctx context.Context, cl *cluster.Client, lease ulid.ULID) (ulid.ULID, error) {
	a.n++
	resp, err := cl.ExtendLease(ctx, &constraintapi.CapacityExtendLeaseRequest{
		IdempotencyKey: fmt.Sprintf("%s-%d-extend", a.id, a.n),
		AccountID:      a.id,
		LeaseID:        lease,
		Duration:       constraintapi.MaximumDuration,
		Source:         source(),
		CommitLevel:    constraintapi.CommitLevelAll,
	})
	if err != nil {
		return ulid.ULID{}, err
	}
	if resp.LeaseID == nil {
		return ulid.ULID{}, errors.New("the store no longer has the lease")
	}
	return *resp.LeaseID, nil
}

// accounts returns perShard accounts for every shard of tbl.
func accounts(tbl *cluster.Table, perShard int) []*account {
	count := make([]int, len(tbl.Shards))
	var out []*account
	for len(out) < len(tbl.Shards)*perShard {
		id := uuid.New()
		shard := tbl.ShardOf(id)
		if count[shard] == perShard {
			continue
		}
		count[shard]++
		out = append(out, &account{
			id:    id,
			env:   uuid.New(),
			fn:    uuid.New(),
			shard: shard,
		})
	}
	return out
}

// extendAll extends every grant and keeps the new lease IDs.  a lease lives
// for constraintapi.MaximumDuration, so the test extends after every step.
func extendAll(ctx context.Context, t *testing.T, step string, cl *cluster.Client, grants []grant) {
	t.Helper()
	for i := range grants {
		g := &grants[i]
		lease, err := g.account.extend(ctx, cl, g.lease)
		require.NoError(t, err, "step %q: shard %d, account %s, lease %s", step, g.account.shard, g.account.id, g.lease)
		g.lease = lease
	}
}
