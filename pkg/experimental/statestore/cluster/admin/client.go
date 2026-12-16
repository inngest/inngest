package admin

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
)

const (
	defaultRPCTimeout           = 5 * time.Second
	defaultDiscoverTimeout      = 12 * time.Second
	defaultMaxFanoutConcurrency = 16
)

// Client sends Admin RPCs (both read-only Debug/Table RPCs and mutating
// coordinator control RPCs) to a single node, coordinator leader, or fanned out
// across all discovered cluster nodes with bounded concurrency.
type Client struct {
	tr             cluster.RPCTransport
	ownsTransport  bool
	seeds          []string
	rpcTimeout     time.Duration
	maxConcurrency int

	ccMu sync.Mutex
	cc   *cluster.Client
}

// NewClient constructs a Client over an existing cluster.RPCTransport (such as
// *tcp.Transport or *cluster.MemTransport). Optional seed addresses are used as
// fallbacks when a method is called with an empty addr or during cluster-wide
// discovery.
func NewClient(tr cluster.RPCTransport, seeds ...string) *Client {
	return &Client{
		tr:             tr,
		seeds:          dedupeNonEmpty(seeds),
		rpcTimeout:     defaultRPCTimeout,
		maxConcurrency: defaultMaxFanoutConcurrency,
	}
}

// NewTCPClient constructs a Client backed by a dedicated dual-lane TCP
// transport configured by cfg. Callers should call Close when done.
func NewTCPClient(cfg tcp.Config, seeds ...string) *Client {
	tr := tcp.New(cfg)
	return &Client{
		tr:             tr,
		ownsTransport:  true,
		seeds:          dedupeNonEmpty(seeds),
		rpcTimeout:     defaultRPCTimeout,
		maxConcurrency: defaultMaxFanoutConcurrency,
	}
}

// Close releases the underlying TCP transport if it was created by NewTCPClient.
func (c *Client) Close() error {
	if c == nil || !c.ownsTransport || c.tr == nil {
		return nil
	}
	if closer, ok := c.tr.(interface{ Close() error }); ok {
		return closer.Close()
	}
	return nil
}

// SetRPCTimeout overrides the per-node RPC timeout used by this client.
func (c *Client) SetRPCTimeout(d time.Duration) {
	if c == nil || d <= 0 {
		return
	}
	c.rpcTimeout = d
}

// SetMaxConcurrency overrides the maximum number of concurrent per-node RPCs
// during cluster fan-out.
func (c *Client) SetMaxConcurrency(n int) {
	if c == nil || n <= 0 {
		return
	}
	c.maxConcurrency = n
}

// Table fetches the cluster routing table from addr (or the first reachable
// seed when addr is empty) via MsgGetTableReq.
func (c *Client) Table(ctx context.Context, addr string) (*cluster.Table, error) {
	if c == nil || c.tr == nil {
		return nil, errors.New("admin: client transport is nil")
	}
	targets := c.candidateAddrs(addr)
	if len(targets) == 0 {
		return nil, errors.New("admin: no node address or seeds configured")
	}

	var lastErr error
	for _, target := range targets {
		tbl, err := c.fetchTableOne(ctx, target)
		if err == nil {
			return tbl, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

type bulkCaller interface {
	CallBulk(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error)
}

func (c *Client) callRPC(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	respID, respBytes, err := c.tr.Call(ctx, addr, msgID, payload)
	if err != nil && errors.Is(err, tcp.ErrFrameTooLarge) {
		if bc, ok := c.tr.(bulkCaller); ok {
			return bc.CallBulk(ctx, addr, msgID, payload)
		}
	}
	return respID, respBytes, err
}

func (c *Client) fetchTableOne(ctx context.Context, addr string) (*cluster.Table, error) {
	callCtx, cancel := withTimeout(ctx, c.timeout())
	defer cancel()

	reqBytes := cluster.EncodeGetTableReq(cluster.GetTableReq{})
	respID, respBytes, err := c.tr.CallBulk(callCtx, addr, cluster.MsgGetTableReq, reqBytes)
	if err != nil {
		return nil, fmt.Errorf("admin: get table from %s: %w", addr, err)
	}
	if respID != cluster.MsgGetTableResp {
		return nil, fmt.Errorf("admin: get table from %s: unexpected response msgID %d", addr, respID)
	}
	tbl, _, err := cluster.DecodeGetTableResp(respBytes)
	if err != nil {
		return nil, fmt.Errorf("admin: get table from %s: %w", addr, err)
	}
	if tbl == nil {
		return nil, fmt.Errorf("admin: %s returned nil table", addr)
	}
	return tbl, nil
}

func (c *Client) timeout() time.Duration {
	if c != nil && c.rpcTimeout > 0 {
		return c.rpcTimeout
	}
	return defaultRPCTimeout
}

func (c *Client) concurrencyLimit() int {
	if c != nil && c.maxConcurrency > 0 {
		return c.maxConcurrency
	}
	return defaultMaxFanoutConcurrency
}

func (c *Client) candidateAddrs(addr string) []string {
	if addr != "" {
		return []string{addr}
	}
	return slices.Clone(c.seeds)
}

func (c *Client) resolveTarget(addr string) (string, error) {
	if addr != "" {
		return addr, nil
	}
	if len(c.seeds) > 0 {
		return c.seeds[0], nil
	}
	return "", errors.New("admin: no node address or seeds configured")
}

func callJSON[Resp any](
	ctx context.Context,
	c *Client,
	addr string,
	msgID uint8,
	req any,
	timeout time.Duration,
) (Resp, error) {
	var zero Resp
	if c == nil || c.tr == nil {
		return zero, errors.New("admin: client transport is nil")
	}
	if addr == "" {
		return zero, errors.New("admin: target address is empty")
	}

	var payload []byte
	if req != nil {
		var err error
		payload, err = json.Marshal(req)
		if err != nil {
			return zero, fmt.Errorf("admin: marshal request for msgID %d: %w", msgID, err)
		}
	}

	callCtx, cancel := withTimeout(ctx, timeout)
	defer cancel()

	respID, respBytes, err := c.callRPC(callCtx, addr, msgID, payload)
	if err != nil {
		return zero, fmt.Errorf("admin: rpc %d to %s: %w", msgID, addr, err)
	}
	if respID != msgID {
		return zero, fmt.Errorf("admin: rpc %d to %s: unexpected response msgID %d", msgID, addr, respID)
	}

	var out Resp
	if err := json.Unmarshal(respBytes, &out); err != nil {
		// Unregistered admin debug handlers return a binary ErrorResp frame.
		if wireErr := cluster.DecodeErrorResp(respBytes); wireErr != nil {
			return zero, fmt.Errorf("admin: rpc %d to %s: %w", msgID, addr, wireErr)
		}
		return zero, fmt.Errorf("admin: rpc %d to %s: decode response: %w", msgID, addr, err)
	}
	return out, nil
}

type peerTarget struct {
	NodeID string
	Addr   string
}

// discoverPeers discovers cluster nodes starting from addr (and configured
// seeds) via the routing table first, falling back to Raft membership and seed
// addresses.
func (c *Client) discoverPeers(ctx context.Context, addr string) ([]peerTarget, *cluster.Table, error) {
	candidates := dedupeNonEmpty(append([]string{addr}, c.seeds...))
	if len(candidates) == 0 {
		return nil, nil, errors.New("admin: no node address or seeds configured")
	}

	var tbl *cluster.Table
	for _, target := range candidates {
		t, err := c.fetchTableOne(ctx, target)
		if err == nil && t != nil {
			tbl = t
			break
		}
	}

	byAddr := make(map[string]peerTarget)
	if tbl != nil {
		for _, id := range slices.Sorted(maps.Keys(tbl.Nodes)) {
			row := tbl.Nodes[id]
			if row.Removed || row.Addr == "" {
				continue
			}
			byAddr[row.Addr] = peerTarget{
				NodeID: id,
				Addr:   row.Addr,
			}
		}
	}

	// Fallback to Raft membership if the table has no nodes yet.
	if len(byAddr) == 0 {
		for _, target := range candidates {
			resp, err := c.Raft(ctx, target)
			if err != nil {
				continue
			}
			for _, m := range resp.Members {
				if m.Addr == "" {
					continue
				}
				byAddr[m.Addr] = peerTarget{
					NodeID: m.ID,
					Addr:   m.Addr,
				}
			}
			if len(byAddr) > 0 {
				break
			}
		}
	}

	// Final fallback: query the caller-supplied target / seeds directly.
	if len(byAddr) == 0 {
		for _, target := range candidates {
			byAddr[target] = peerTarget{
				NodeID: target,
				Addr:   target,
			}
		}
	}

	peers := make([]peerTarget, 0, len(byAddr))
	for _, p := range byAddr {
		peers = append(peers, p)
	}
	slices.SortFunc(peers, func(a, b peerTarget) int {
		if c := cmp.Compare(a.NodeID, b.NodeID); c != 0 {
			return c
		}
		return cmp.Compare(a.Addr, b.Addr)
	})
	return peers, tbl, nil
}

type fanoutOutcome[T any] struct {
	peer peerTarget
	val  T
	err  error
}

func fanoutPeers[T any](
	ctx context.Context,
	maxConcurrency int,
	peers []peerTarget,
	fn func(ctx context.Context, p peerTarget) (T, error),
) []fanoutOutcome[T] {
	outcomes := make([]fanoutOutcome[T], len(peers))
	if len(peers) == 0 {
		return outcomes
	}
	limit := maxConcurrency
	if limit <= 0 {
		limit = defaultMaxFanoutConcurrency
	}
	if limit > len(peers) {
		limit = len(peers)
	}

	sem := make(chan struct{}, limit)
	var wg sync.WaitGroup
	for i, p := range peers {
		wg.Add(1)
		go func(idx int, peer peerTarget) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				outcomes[idx] = fanoutOutcome[T]{peer: peer, err: ctx.Err()}
				return
			}
			v, err := fn(ctx, peer)
			outcomes[idx] = fanoutOutcome[T]{
				peer: peer,
				val:  v,
				err:  err,
			}
		}(i, p)
	}
	wg.Wait()
	return outcomes
}

func withTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if d <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, d)
}

func dedupeNonEmpty(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}
