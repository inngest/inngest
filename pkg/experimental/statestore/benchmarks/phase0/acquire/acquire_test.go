package acquire_test

import (
	"context"
	"encoding/binary"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	api "github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/tcp"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

const width = 32

// measure only frames from the client.  replication traffic uses a separate transport.
type meteredTransport struct {
	*tcp.Transport
	frames atomic.Int64
}

type meteredStream struct {
	cluster.Stream
	frames *atomic.Int64
}

func (m *meteredTransport) Dial(ctx context.Context, addr string) (cluster.Stream, error) {
	s, err := m.Transport.Dial(ctx, addr)
	if err != nil {
		return nil, err
	}
	return &meteredStream{s, &m.frames}, nil
}

func (s *meteredStream) Send(msg cluster.Message) error {
	if _, ok := msg.(cluster.RequestFrame); ok {
		s.frames.Add(1)
	}
	return s.Stream.Send(msg)
}

type fixture struct {
	ctx       context.Context
	client    *cluster.Client
	wire      cluster.Stream
	transport *meteredTransport
}

func start(t testing.TB) *fixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	t.Cleanup(cancel)
	primaryAddr := startNodes(t, ctx)
	meter := &meteredTransport{Transport: tcp.New()}
	client, err := cluster.NewClient(cluster.ClientConfig{Seeds: []string{primaryAddr}, Transport: meter})
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	wire, err := meter.Dial(ctx, primaryAddr)
	require.NoError(t, err)
	stop := context.AfterFunc(ctx, func() { _ = wire.Close() })
	t.Cleanup(func() { stop(); _ = wire.Close() })
	return &fixture{ctx, client, wire, meter}
}

func startNodes(t testing.TB, ctx context.Context) string {
	t.Helper()
	co := cluster.NewMemCoordinator(20*time.Millisecond, 30*time.Second)
	t.Cleanup(func() { _ = co.Close() })
	tr := tcp.New()
	nodes := map[string]*cluster.Node{}
	addresses := map[string]string{}
	names := []string{"n0", "n1", "n2"}
	for _, name := range names {
		mux := cluster.NewMux()
		ln, err := tr.Listen("127.0.0.1:0", mux.Accept)
		require.NoError(t, err)
		t.Cleanup(func() { _ = ln.Close() })
		addr := ln.(*tcp.Listener).Addr().String()
		node, err := cluster.NewNode(cluster.Config{
			Name: name, Addr: addr, Transport: tr, Coordinator: co.Node(name), Mux: mux,
			AckTimeout: 30 * time.Second, HeartbeatInterval: 50 * time.Millisecond,
			DialBackoff: 5 * time.Millisecond,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = node.Close() })
		nodes[name], addresses[name] = node, addr
	}
	coord := co.Node("bench")
	require.NoError(t, coord.Propose(ctx, cluster.Init{Shards: 1, RF: len(names), Nodes: names}))
	var primary string
	require.Eventually(t, func() bool {
		tab, _ := coord.Table()
		if len(tab.Shards) != 1 || len(tab.Shards[0].InSync) != len(names) {
			return false
		}
		primary = tab.Shards[0].Primary
		if nodes[primary] == nil {
			return false
		}
		_, err := nodes[primary].Primary(0)
		return err == nil
	}, 10*time.Second, 5*time.Millisecond)
	return addresses[primary]
}

func requests(seq, limit int) []cluster.Request {
	now := time.Now()
	reqs := make([]cluster.Request, width)
	for i := range reqs {
		id := uint64(seq*width + i + 1)
		key := fmt.Sprintf("item-%016x", id)
		var run ulid.ULID
		binary.BigEndian.PutUint64(run[8:], id)
		const expr = "event.data.account_id"
		req := &api.CapacityAcquireRequest{
			AccountID: uuid.UUID{1}, EnvID: uuid.UUID{2}, AppID: uuid.UUID{3}, FunctionID: uuid.UUID{4},
			IdempotencyKey:       key,
			LeaseIdempotencyKeys: []string{key},
			LeaseRunIDs:          map[string]ulid.ULID{key: run},
			Amount:               1,
			CurrentTime:          now,
			Duration:             30 * time.Second,
			MaximumLifetime:      consts.MaxFunctionTimeout + 30*time.Minute,
			Source: api.LeaseSource{
				Service:           api.ServiceExecutor,
				Location:          api.CallerLocationItemLease,
				RunProcessingMode: api.RunProcessingModeBackground,
			},
			Configuration: api.ConstraintConfig{
				FunctionVersion: 1,
				Concurrency: api.ConcurrencyConfig{
					AccountConcurrency:  1 << 30,
					FunctionConcurrency: 1 << 30,
					CustomConcurrencyKeys: []api.CustomConcurrencyLimit{{
						Mode:              enums.ConcurrencyModeStep,
						Scope:             enums.ConcurrencyScopeFn,
						Limit:             limit,
						KeyExpressionHash: expr,
					}},
				},
			},
			Constraints: []api.ConstraintItem{
				{Kind: api.ConstraintKindConcurrency, Concurrency: &api.ConcurrencyConstraint{
					Mode: enums.ConcurrencyModeStep, Scope: enums.ConcurrencyScopeAccount,
				}},
				{Kind: api.ConstraintKindConcurrency, Concurrency: &api.ConcurrencyConstraint{
					Mode: enums.ConcurrencyModeStep, Scope: enums.ConcurrencyScopeFn,
				}},
				{Kind: api.ConstraintKindConcurrency, Concurrency: &api.ConcurrencyConstraint{
					Mode: enums.ConcurrencyModeStep, Scope: enums.ConcurrencyScopeFn,
					KeyExpressionHash: expr, EvaluatedKeyHash: fmt.Sprintf("customer-%02d", i),
				}},
			},
		}
		reqs[i] = cluster.Request{ID: id, Op: cluster.OpAcquire, Acquire: req}
	}
	return reqs
}

// one frame can return denials before grants.  match every answer by ID so a
// slow grant cannot change the result for a different backlog.
func acquireBatch(s cluster.Stream, reqs []cluster.Request, results []*api.CapacityAcquireResponse) error {
	if err := s.Send(cluster.RequestFrame{Reqs: reqs}); err != nil {
		return err
	}
	remaining := len(reqs)
	for remaining > 0 {
		msg, err := s.Recv()
		if err != nil {
			return err
		}
		frame, ok := msg.(cluster.ResponseFrame)
		if !ok {
			return fmt.Errorf("unexpected message %T", msg)
		}
		for _, r := range frame.Resps {
			if r.Err != nil {
				return fmt.Errorf("request %d failed with %s", r.ID, r.Err.Message)
			}
			offset := r.ID - reqs[0].ID
			if offset >= uint64(len(reqs)) || reqs[offset].ID != r.ID || results[offset] != nil || r.Acquire == nil {
				return fmt.Errorf("invalid result for request %d", r.ID)
			}
			results[offset] = r.Acquire
			remaining--
		}
	}
	return nil
}

func (f *fixture) acquire(mode string, reqs []cluster.Request) ([]*api.CapacityAcquireResponse, error) {
	out := make([]*api.CapacityAcquireResponse, len(reqs))
	switch mode {
	case "client_serial":
		for i, r := range reqs {
			result, err := f.client.Acquire(f.ctx, r.Acquire)
			if err != nil {
				return nil, err
			}
			out[i] = result
		}
	case "client_concurrent":
		var wg sync.WaitGroup
		failures := make([]error, len(reqs))
		for i, r := range reqs {
			wg.Go(func() { out[i], failures[i] = f.client.Acquire(f.ctx, r.Acquire) })
		}
		wg.Wait()
		for _, err := range failures {
			if err != nil {
				return nil, err
			}
		}
	case "wire_serial":
		for i := range reqs {
			if err := acquireBatch(f.wire, reqs[i:i+1], out[i:i+1]); err != nil {
				return nil, err
			}
		}
	case "wire_batch":
		if err := acquireBatch(f.wire, reqs, out); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("unknown mode %q", mode)
	}
	return out, nil
}

func TestMixedDecisionsAndRetry(t *testing.T) {
	f := start(t)
	prefill := requests(0, 1)
	for i := 0; i < width; i += 2 {
		r, err := f.client.Acquire(f.ctx, prefill[i].Acquire)
		require.NoError(t, err)
		require.Len(t, r.Leases, 1)
	}
	reqs := requests(1, 1)
	before := f.transport.frames.Load()
	got, err := f.acquire("wire_batch", reqs)
	require.NoError(t, err)
	require.Equal(t, int64(1), f.transport.frames.Load()-before)
	for _, mode := range []string{"client_concurrent", "client_serial", "wire_serial", "wire_batch"} {
		retry, err := f.acquire(mode, reqs)
		require.NoError(t, err)
		for i, r := range got {
			require.Len(t, r.Leases, i%2)
			if i%2 == 0 {
				require.NotEmpty(t, r.ExhaustedConstraints)
			} else {
				require.Equal(t, reqs[i].Acquire.IdempotencyKey, r.Leases[0].IdempotencyKey)
			}
			require.Equal(t, r.Leases, retry[i].Leases)
		}
	}
}

func BenchmarkAcquire32(b *testing.B) {
	for _, mode := range []string{"client_serial", "client_concurrent", "wire_serial", "wire_batch"} {
		b.Run(mode, func(b *testing.B) {
			f := start(b)
			const limit = 1 << 30
			for i := range 10 {
				_, err := f.acquire(mode, requests(i, limit))
				require.NoError(b, err)
			}
			samples := make([]time.Duration, b.N)
			before := f.transport.frames.Load()
			b.ResetTimer()
			for i := range b.N {
				reqs := requests(i+10, limit)
				start := time.Now()
				got, err := f.acquire(mode, reqs)
				samples[i] = time.Since(start)
				if err != nil {
					b.Fatal(err)
				}
				for j, r := range got {
					if r == nil || len(r.Leases) != 1 || r.Leases[0].IdempotencyKey != reqs[j].Acquire.IdempotencyKey {
						b.Fatalf("invalid grant in group %d request %d", i, j)
					}
				}
			}
			b.StopTimer()
			slices.Sort(samples)
			b.ReportMetric(float64(samples[(b.N*50-1)/100])/1e3, "p50-us")
			b.ReportMetric(float64(samples[(b.N*99-1)/100])/1e3, "p99-us")
			b.ReportMetric(float64(f.transport.frames.Load()-before)/float64(b.N), "frames/group")
			b.ReportMetric(float64(width*b.N)/b.Elapsed().Seconds(), "grants/s")
		})
	}
}
