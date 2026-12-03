package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/statestore"
	"github.com/inngest/inngest/pkg/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/statestore/engine"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/oklog/ulid/v2"
)

const (
	defaultClientMaxRetries   = 5
	defaultClientRetryBackoff = 20 * time.Millisecond
	maxClientRetryBackoff     = 250 * time.Millisecond
)

var (
	_ statev2.MetadataSizeIncrementer = (*Client)(nil)
)

// ClientConfig configures a State Store cluster Client.
type ClientConfig struct {
	Transport    RPCTransport
	Coordinator  Coordinator
	Seeds        []string
	Clock        sys.Clock
	MaxRetries   int
	RetryBackoff time.Duration
}

func (c ClientConfig) withDefaults() ClientConfig {
	if c.Clock == nil {
		c.Clock = sys.NewRealClock()
	}
	if c.MaxRetries <= 0 {
		c.MaxRetries = defaultClientMaxRetries
	}
	if c.RetryBackoff <= 0 {
		c.RetryBackoff = defaultClientRetryBackoff
	}
	return c
}

// Client is a sharded State Store cluster client. It caches the immutable
// routing Table, automatically retries on primary changes and shard routing
// mismatches, routes large payloads over the bulk transport lane, executes
// 2-step global TTL key claims with phantom-key recovery, and exposes composite
// LoadExecutionState and live Admin RPCs.
type Client struct {
	transport    RPCTransport
	coord        Coordinator
	seeds        []string
	clock        sys.Clock
	maxRetries   int
	retryBackoff time.Duration

	table atomic.Pointer[Table]

	leaderMu   sync.RWMutex
	leaderAddr string
}

// NewClient constructs a cluster Client backed by cfg.Transport and either
// cfg.Coordinator or cfg.Seeds.
func NewClient(cfg ClientConfig) (*Client, error) {
	if cfg.Transport == nil {
		return nil, errors.New("cluster: ClientConfig.Transport is required")
	}
	if cfg.Coordinator == nil && len(cfg.Seeds) == 0 {
		return nil, errors.New("cluster: ClientConfig requires Coordinator or Seeds")
	}
	cfg = cfg.withDefaults()

	c := &Client{
		transport:    cfg.Transport,
		coord:        cfg.Coordinator,
		seeds:        slices.Clone(cfg.Seeds),
		clock:        cfg.Clock,
		maxRetries:   cfg.MaxRetries,
		retryBackoff: cfg.RetryBackoff,
	}

	if cfg.Coordinator != nil {
		if tbl := cfg.Coordinator.Table(); tbl != nil && tbl.Version > 0 {
			c.table.Store(tbl)
		}
		if addr := cfg.Coordinator.LeaderAddr(); addr != "" {
			c.leaderAddr = addr
		}
	}
	return c, nil
}

// Table returns the currently cached immutable routing table, or nil if no
// table has been fetched yet.
func (c *Client) Table() *Table {
	return c.table.Load()
}

// RefreshTable fetches the latest routing table from Coordinator or seed nodes
// and updates the client's atomic table cache.
func (c *Client) RefreshTable(ctx context.Context) (*Table, error) {
	if c.coord != nil {
		var (
			tbl        *Table
			refreshErr error
		)
		if refresher, ok := c.coord.(interface {
			RefreshTable(context.Context) (*Table, error)
		}); ok {
			tbl, refreshErr = refresher.RefreshTable(ctx)
		}
		if addr := c.coord.LeaderAddr(); addr != "" {
			c.setLeaderAddr(addr)
		}
		if refreshErr == nil && tbl != nil {
			c.storeTableIfNewer(tbl)
			return c.table.Load(), nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if cached := c.coord.Table(); cached != nil && (refreshErr == nil || cached.Version > 0 || len(cached.Shards) > 0) {
			c.storeTableIfNewer(cached)
			return c.table.Load(), nil
		}
		if refreshErr != nil {
			return nil, refreshErr
		}
		return nil, errors.New("cluster: coordinator returned nil table")
	}

	var curVer uint64
	if cur := c.table.Load(); cur != nil {
		curVer = cur.Version
	}
	reqBytes := EncodeGetTableReq(GetTableReq{KnownVersion: curVer})

	candidates := c.candidateAddrs()
	var (
		lastErr  error
		emptyTbl *Table
	)
	for _, addr := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		respID, respBytes, err := c.transport.Call(ctx, addr, MsgGetTableReq, reqBytes)
		if err != nil {
			lastErr = err
			continue
		}
		if respID != MsgGetTableResp {
			lastErr = fmt.Errorf("%w: unexpected get-table response id %d", ErrInvalidMessage, respID)
			continue
		}
		tbl, leaderAddr, err := DecodeGetTableResp(respBytes)
		if leaderAddr != "" {
			c.setLeaderAddr(leaderAddr)
		}
		if err != nil {
			lastErr = err
			continue
		}
		if tbl != nil {
			if tbl.Version == 0 && len(tbl.Shards) == 0 {
				if emptyTbl == nil {
					emptyTbl = tbl
				}
				continue
			}
			c.storeTableIfNewer(tbl)
			return c.table.Load(), nil
		}
	}
	if emptyTbl != nil {
		c.storeTableIfNewer(emptyTbl)
		return c.table.Load(), nil
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, errors.New("cluster: unable to fetch routing table from any seed")
}

func (c *Client) ensureTable(ctx context.Context) (*Table, error) {
	if tbl := c.table.Load(); tbl != nil && len(tbl.Shards) > 0 {
		return tbl, nil
	}
	tbl, err := c.RefreshTable(ctx)
	if err != nil {
		return nil, err
	}
	if tbl == nil || len(tbl.Shards) == 0 {
		return nil, errors.New("cluster: routing table has no shards")
	}
	return tbl, nil
}

func (c *Client) storeTableIfNewer(tbl *Table) {
	if tbl == nil {
		return
	}
	for {
		cur := c.table.Load()
		if cur != nil && tbl.Version < cur.Version {
			return
		}
		if c.table.CompareAndSwap(cur, tbl) {
			return
		}
	}
}

func (c *Client) setLeaderAddr(addr string) {
	if addr == "" {
		return
	}
	c.leaderMu.Lock()
	c.leaderAddr = addr
	c.leaderMu.Unlock()
}

func (c *Client) getLeaderAddr() string {
	c.leaderMu.RLock()
	addr := c.leaderAddr
	c.leaderMu.RUnlock()
	return addr
}

func (c *Client) candidateAddrs() []string {
	seen := make(map[string]bool)
	out := make([]string, 0, len(c.seeds)+4)
	add := func(addr string) {
		if addr != "" && !seen[addr] {
			seen[addr] = true
			out = append(out, addr)
		}
	}
	if c.coord != nil {
		add(c.coord.LeaderAddr())
	}
	add(c.getLeaderAddr())
	for _, s := range c.seeds {
		add(s)
	}
	if tbl := c.table.Load(); tbl != nil {
		for _, n := range tbl.LiveNodes() {
			add(n.Addr)
		}
	}
	return out
}

func (c *Client) resolveNodeAddr(tbl *Table, nodeID string) string {
	if tbl != nil {
		if n, ok := tbl.Node(nodeID); ok && n.Addr != "" {
			return n.Addr
		}
	}
	return nodeID
}

func (c *Client) callNode(
	ctx context.Context,
	addr string,
	msgID uint8,
	payload []byte,
	forceBulk bool,
	idempotent bool,
) (uint8, []byte, error) {
	if forceBulk || len(payload) > MaxSmallFrameBytes {
		return c.transport.CallBulk(ctx, addr, msgID, payload)
	}
	respID, respBytes, err := c.transport.Call(ctx, addr, msgID, payload)
	if err != nil && errors.Is(err, tcp.ErrFrameTooLarge) && (idempotent || (msgID == MsgCreateRun && len(payload) <= MaxSmallFrameBytes)) {
		// Retry once on the bulk lane when a control-lane response exceeds
		// MaxSmallFrameBytes (for example oversized metadata or an existing
		// run returned on a Create collision).
		return c.transport.CallBulk(ctx, addr, msgID, payload)
	}
	return respID, respBytes, err
}

func isFatalTransportError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, tcp.ErrAuthFailed) || errors.Is(err, tcp.ErrClosed) || errors.Is(err, tcp.ErrFrameTooLarge) {
		return true
	}
	var rem *tcp.RemoteError
	return errors.As(err, &rem)
}

// isPreSendDialError reports whether err is a local address/dial failure that
// occurred before establishing a connection or transmitting any request bytes.
func isPreSendDialError(err error) bool {
	if err == nil {
		return false
	}
	var addrErr *net.AddrError
	if errors.As(err, &addrErr) {
		return true
	}
	var opErr *net.OpError
	return errors.As(err, &opErr) && opErr.Op == "dial"
}

func isRetryableClientError(err error) (retryable bool, hintAddr string, immediate bool) {
	if err == nil {
		return false, "", false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false, "", false
	}
	if errors.Is(err, engine.ErrMutationOutcomeUnknown) {
		return true, "", false
	}
	var npe *NotPrimaryError
	if errors.As(err, &npe) {
		return true, npe.PrimaryAddr, npe.PrimaryAddr != ""
	}
	var wse *WrongShardError
	if errors.As(err, &wse) {
		return true, "", true
	}
	if errors.Is(err, engine.ErrFenced) ||
		errors.Is(err, engine.ErrEngineClosed) ||
		errors.Is(err, ErrNotPrimary) ||
		errors.Is(err, ErrWrongShard) ||
		errors.Is(err, ErrReplicaClosed) {
		return true, "", false
	}
	if errors.Is(err, ErrPeerUnavailable) {
		return true, "", false
	}
	return false, "", false
}

// routeAndCall executes an idempotent shard-routed RPC with automatic table
// refresh and retry on primary transitions, wrong-shard responses, and
// transient transport failures. Domain errors are returned immediately without
// retrying.
func (c *Client) routeAndCall(
	ctx context.Context,
	route func(tbl *Table) (ShardRow, bool),
	msgID uint8,
	buildPayload func(dst []byte, hdr ClientHeader) ([]byte, error),
	forceBulk bool,
	decodeErr func(respBytes []byte) (wireErr error, decodeFailure error),
) ([]byte, error) {
	return c.routeAndCallWithPolicy(ctx, route, msgID, buildPayload, forceBulk, true, decodeErr)
}

func (c *Client) routeAndCallWithPolicy(
	ctx context.Context,
	route func(tbl *Table) (ShardRow, bool),
	msgID uint8,
	buildPayload func(dst []byte, hdr ClientHeader) ([]byte, error),
	forceBulk bool,
	idempotent bool,
	decodeErr func(respBytes []byte) (wireErr error, decodeFailure error),
) ([]byte, error) {
	backoff := c.retryBackoff
	var (
		hintAddr string
		lastAddr string
		lastErr  error
	)

	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		tbl, err := c.ensureTable(ctx)
		if err != nil {
			lastErr = err
			if attempt < c.maxRetries {
				if sleepErr := sleepClock(ctx, c.clock, backoff); sleepErr != nil {
					return nil, sleepErr
				}
				backoff = min(backoff*2, maxClientRetryBackoff)
			}
			continue
		}

		shard, ok := route(tbl)
		if !ok {
			tbl, err = c.RefreshTable(ctx)
			if err != nil {
				lastErr = err
				if attempt < c.maxRetries {
					if sleepErr := sleepClock(ctx, c.clock, backoff); sleepErr != nil {
						return nil, sleepErr
					}
					backoff = min(backoff*2, maxClientRetryBackoff)
				}
				continue
			}
			shard, ok = route(tbl)
			if !ok {
				return nil, ErrWrongShard
			}
		}

		targetAddr := ""
		if shard.Primary != "" {
			targetAddr = c.resolveNodeAddr(tbl, shard.Primary)
		}
		if hintAddr != "" && hintAddr != lastAddr && (targetAddr == "" || targetAddr == lastAddr) {
			targetAddr = hintAddr
		}
		hintAddr = ""
		if targetAddr == "" {
			lastErr = &NotPrimaryError{ShardID: shard.ShardID, TableVersion: tbl.Version, Reason: "no primary assigned"}
			_, _ = c.RefreshTable(ctx)
			if attempt < c.maxRetries {
				if sleepErr := sleepClock(ctx, c.clock, backoff); sleepErr != nil {
					return nil, sleepErr
				}
				backoff = min(backoff*2, maxClientRetryBackoff)
			}
			continue
		}

		hdr := ClientHeader{
			ShardID:      shard.ShardID,
			Epoch:        shard.Epoch,
			TableVersion: tbl.Version,
		}
		bp := acquireBinBuf(256)
		payload, err := buildPayload((*bp)[:0], hdr)
		if err != nil {
			releaseBinBuf(bp)
			return nil, err
		}

		lastAddr = targetAddr
		callBulk := forceBulk
		if !callBulk && msgID == MsgCreateRun && len(payload) > MaxSmallFrameBytes/2 {
			// CreateRunResp echoes the created state with initialized metadata
			// and stack entries; route requests above half MaxSmallFrameBytes
			// over the bulk lane so the response never overflows the control
			// lane post-commit.
			callBulk = true
		}
		respID, respBytes, rpcErr := c.callNode(ctx, targetAddr, msgID, payload, callBulk, idempotent)
		*bp = payload[:0]
		releaseBinBuf(bp)
		if rpcErr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if isFatalTransportError(rpcErr) {
				return nil, rpcErr
			}
			// Non-idempotent mutations (e.g. Create, IncrementMetadataSize,
			// ClaimFinalization, Inbox writes) may only retry on pre-send dial
			// failures where no request bytes were transmitted; never retry on
			// ambiguous post-send transport errors where the server may have
			// already committed the mutation.
			if !idempotent && !isPreSendDialError(rpcErr) {
				return nil, rpcErr
			}
			lastErr = rpcErr
			_, _ = c.RefreshTable(ctx)
			if attempt < c.maxRetries {
				if sleepErr := sleepClock(ctx, c.clock, backoff); sleepErr != nil {
					return nil, sleepErr
				}
				backoff = min(backoff*2, maxClientRetryBackoff)
			}
			continue
		}
		if respID != msgID {
			return nil, fmt.Errorf("%w: unexpected client response msgID %d (want %d)", ErrInvalidMessage, respID, msgID)
		}

		wireErr, decErr := decodeErr(respBytes)
		if decErr != nil {
			return nil, decErr
		}
		if wireErr == nil {
			return respBytes, nil
		}

		retryable, hint, immediate := isRetryableClientError(wireErr)
		if !idempotent && (errors.Is(wireErr, engine.ErrMutationOutcomeUnknown) || errors.Is(wireErr, ErrPeerUnavailable)) {
			retryable = false
		}
		if !retryable {
			return respBytes, nil
		}

		lastErr = wireErr
		hintAddr = hint
		_, _ = c.RefreshTable(ctx)

		if attempt < c.maxRetries {
			// Immediately follow a fresh routing hint to a different node without
			// sleeping so planned leadership transfers complete with sub-ms retry.
			if immediate && hintAddr != "" && hintAddr != lastAddr {
				continue
			}
			if sleepErr := sleepClock(ctx, c.clock, backoff); sleepErr != nil {
				return nil, sleepErr
			}
			backoff = min(backoff*2, maxClientRetryBackoff)
		}
	}

	if lastErr != nil {
		return nil, lastErr
	}
	return nil, ErrNotPrimary
}

func (c *Client) routeRunFunc(runID ulid.ULID) func(*Table) (ShardRow, bool) {
	return func(tbl *Table) (ShardRow, bool) {
		sr, _, ok := tbl.RouteRun(runID)
		return sr, ok
	}
}

func (c *Client) routeIdemFunc(accountID, idemKey string) func(*Table) (ShardRow, bool) {
	return func(tbl *Table) (ShardRow, bool) {
		return tbl.RouteIdem(accountID, idemKey)
	}
}

// --- Record operations ---

// Create executes a 2-step idempotent record creation across IdemShards[]
// (when keys.GlobalKey is non-nil) and RunShards[] with phantom-key recovery
// and tombstone defense-in-depth.
func (c *Client) Create(ctx context.Context, s statev2.CreateState, keys statestore.RecordKeys, itemTags map[string]string) (statev2.State, error) {
	if len(s.Events) > 0 && s.SerializedEvents.Len() > 0 {
		return statev2.State{}, errors.New("cluster: CreateState must not specify both Events and SerializedEvents")
	}

	cs := s
	cs.MaterializeEvents()

	tbl, err := c.ensureTable(ctx)
	if err != nil {
		return statev2.State{}, err
	}

	forceBulk := false
	if keys.GlobalKey != nil && keys.GlobalKey.Key != "" && len(tbl.IdemShardIDs) > 0 {
		ns := keys.GlobalKey.Namespace
		gk := keys.GlobalKey.Key
		var claimResp IdemClaimResp
		_, err := c.routeAndCall(
			ctx,
			c.routeIdemFunc(ns, gk),
			MsgIdemClaim,
			func(_ []byte, hdr ClientHeader) ([]byte, error) {
				return EncodeIdemClaimReq(IdemClaimReq{
					Header:    hdr,
					AccountID: ns,
					IdemKey:   gk,
					RunID:     cs.Metadata.ID.RunID,
				}), nil
			},
			false,
			func(b []byte) (error, error) {
				var decErr error
				claimResp, decErr = DecodeIdemClaimResp(b)
				if decErr != nil {
					return nil, decErr
				}
				return DecodeWireError(claimResp.Err), nil
			},
		)
		if err != nil {
			return statev2.State{}, err
		}
		if claimErr := DecodeWireError(claimResp.Err); claimErr != nil {
			return statev2.State{}, claimErr
		}

		switch claimResp.Status {
		case IdemClaimTombstone:
			return clientTombstoneState(cs.Metadata, claimResp.RunID), statestore.ErrTombstoned
		case IdemClaimExists:
			// Switch target RunID to the previously claimed RunID and proceed to
			// RunShard Create so phantom claims are recovered and live/deleted
			// runs return their authoritative ErrAlreadyExists or
			// ErrTombstoned response. Use the bulk lane because the
			// existing run's metadata may exceed MaxSmallFrameBytes.
			cs.Metadata.ID.RunID = claimResp.RunID
			forceBulk = true
		case IdemClaimCreated:
			// Claim acquired for cs.Metadata.ID.RunID; proceed to RunShard Create.
		}
	}

	var resp CreateRunResp
	_, err = c.routeAndCallWithPolicy(
		ctx,
		c.routeRunFunc(cs.Metadata.ID.RunID),
		MsgCreateRun,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendCreateRunReq(dst, CreateRunReq{
				Header:      hdr,
				IfNotExists: true,
				State:       cs,
				Keys:        keys,
				ItemTags:    itemTags,
			})
		},
		forceBulk,
		false,
		func(b []byte) (error, error) {
			var decErr error
			resp, decErr = DecodeCreateRunResp(b)
			if decErr != nil {
				return nil, decErr
			}
			return DecodeWireError(resp.Err), nil
		},
	)
	if err != nil {
		return statev2.State{}, err
	}
	return resp.State, DecodeWireError(resp.Err)
}

func clientTombstoneState(md statev2.Metadata, origRunID ulid.ULID) statev2.State {
	out := md
	if origRunID != (ulid.ULID{}) {
		out.ID.RunID = origRunID
	}
	statev2.InitConfig(&out.Config)
	return statev2.State{Metadata: out}
}

// Exists checks whether a live run exists for id.
func (c *Client) Exists(ctx context.Context, id statev2.ID) (bool, error) {
	var (
		out    bool
		outErr error
	)
	_, err := c.routeAndCall(
		ctx,
		c.routeRunFunc(id.RunID),
		MsgExists,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendRunIDReq(dst, RunIDReq{Header: hdr, ID: id}), nil
		},
		false,
		func(b []byte) (error, error) {
			out, outErr = DecodeBoolResp(b)
			return outErr, nil
		},
	)
	if err != nil {
		return false, err
	}
	return out, outErr
}

// LoadMetadata loads run metadata for id.
func (c *Client) LoadMetadata(ctx context.Context, id statev2.ID, opts ...statev2.LoadMetadataOption) (statev2.Metadata, error) {
	lopts := statev2.ApplyLoadMetadataOpts(opts)
	var (
		out    statev2.Metadata
		outErr error
	)
	_, err := c.routeAndCall(
		ctx,
		c.routeRunFunc(id.RunID),
		MsgLoadMetadata,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendLoadMetadataReq(dst, LoadMetadataReq{
				Header:                  hdr,
				ID:                      id,
				OmitStackAndStepMetrics: lopts.OmitStackAndStepMetrics,
			}), nil
		},
		false,
		func(b []byte) (error, error) {
			out, outErr = DecodeMetadataResp(b)
			return outErr, nil
		},
	)
	if err != nil {
		return statev2.Metadata{}, err
	}
	return out, outErr
}

// LoadEvents loads the triggering events for id.
func (c *Client) LoadEvents(ctx context.Context, id statev2.ID) ([]json.RawMessage, error) {
	var (
		out    []json.RawMessage
		outErr error
	)
	_, err := c.routeAndCall(
		ctx,
		c.routeRunFunc(id.RunID),
		MsgLoadEvents,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendRunIDReq(dst, RunIDReq{Header: hdr, ID: id}), nil
		},
		true,
		func(b []byte) (error, error) {
			out, outErr = DecodeRawMessagesResp(b)
			return outErr, nil
		},
	)
	if err != nil {
		return nil, err
	}
	return out, outErr
}

// LoadSteps loads all step inputs and outputs for id.
func (c *Client) LoadSteps(ctx context.Context, id statev2.ID) (map[string]json.RawMessage, error) {
	var (
		out    map[string]json.RawMessage
		outErr error
	)
	_, err := c.routeAndCall(
		ctx,
		c.routeRunFunc(id.RunID),
		MsgLoadSteps,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendRunIDReq(dst, RunIDReq{Header: hdr, ID: id}), nil
		},
		true,
		func(b []byte) (error, error) {
			out, outErr = DecodeRawMessageMapResp(b)
			return outErr, nil
		},
	)
	if err != nil {
		return nil, err
	}
	return out, outErr
}

// LoadStepInputs loads only step inputs for id.
func (c *Client) LoadStepInputs(ctx context.Context, id statev2.ID) (map[string]json.RawMessage, error) {
	var (
		out    map[string]json.RawMessage
		outErr error
	)
	_, err := c.routeAndCall(
		ctx,
		c.routeRunFunc(id.RunID),
		MsgLoadStepInputs,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendRunIDReq(dst, RunIDReq{Header: hdr, ID: id}), nil
		},
		true,
		func(b []byte) (error, error) {
			out, outErr = DecodeRawMessageMapResp(b)
			return outErr, nil
		},
	)
	if err != nil {
		return nil, err
	}
	return out, outErr
}

// LoadStepsWithIDs loads the requested subset of steps for id.
func (c *Client) LoadStepsWithIDs(ctx context.Context, id statev2.ID, stepIDs []string) (map[string]json.RawMessage, error) {
	var (
		out    map[string]json.RawMessage
		outErr error
	)
	_, err := c.routeAndCall(
		ctx,
		c.routeRunFunc(id.RunID),
		MsgLoadStepsWithIDs,
		func(_ []byte, hdr ClientHeader) ([]byte, error) {
			return EncodeLoadStepsWithIDsReq(LoadStepsWithIDsReq{
				Header:  hdr,
				ID:      id,
				StepIDs: stepIDs,
			}), nil
		},
		true,
		func(b []byte) (error, error) {
			out, outErr = DecodeRawMessageMapResp(b)
			return outErr, nil
		},
	)
	if err != nil {
		return nil, err
	}
	return out, outErr
}

// LoadStack loads the ordered step execution stack for id.
func (c *Client) LoadStack(ctx context.Context, id statev2.ID) ([]string, error) {
	var (
		out    []string
		outErr error
	)
	_, err := c.routeAndCall(
		ctx,
		c.routeRunFunc(id.RunID),
		MsgLoadStack,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendRunIDReq(dst, RunIDReq{Header: hdr, ID: id}), nil
		},
		false,
		func(b []byte) (error, error) {
			out, outErr = DecodeStringSliceResp(b)
			return outErr, nil
		},
	)
	if err != nil {
		return nil, err
	}
	return out, outErr
}

// LoadPending loads the set of pending step IDs for id.
func (c *Client) LoadPending(ctx context.Context, id statev2.ID) ([]string, error) {
	var (
		out    []string
		outErr error
	)
	_, err := c.routeAndCall(
		ctx,
		c.routeRunFunc(id.RunID),
		MsgLoadPending,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendRunIDReq(dst, RunIDReq{Header: hdr, ID: id}), nil
		},
		false,
		func(b []byte) (error, error) {
			out, outErr = DecodeStringSliceResp(b)
			return outErr, nil
		},
	)
	if err != nil {
		return nil, err
	}
	return out, outErr
}

// LoadState loads metadata, events, and all steps for id over the bulk lane.
func (c *Client) LoadState(ctx context.Context, id statev2.ID) (statev2.State, error) {
	var (
		out    statev2.State
		outErr error
	)
	_, err := c.routeAndCall(
		ctx,
		c.routeRunFunc(id.RunID),
		MsgLoadState,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendRunIDReq(dst, RunIDReq{Header: hdr, ID: id}), nil
		},
		true,
		func(b []byte) (error, error) {
			out, outErr = DecodeLoadStateResp(b)
			return outErr, nil
		},
	)
	if err != nil {
		return statev2.State{}, err
	}
	return out, outErr
}

// LoadExecutionState fetches the components selected by mask alongside the
// shard's observed RunLSN in a single round trip.
func (c *Client) LoadExecutionState(ctx context.Context, id statev2.ID, mask ExecutionStateMask) (ExecutionState, error) {
	forceBulk := mask&(MaskEvents|MaskSteps|MaskStepInputs|MaskSubRecordsMeta) != 0
	var (
		out    ExecutionState
		outErr error
	)
	_, err := c.routeAndCall(
		ctx,
		c.routeRunFunc(id.RunID),
		MsgLoadExecutionState,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendLoadExecutionStateReq(dst, LoadExecutionStateReq{
				Header: hdr,
				ID:     id,
				Mask:   mask,
			}), nil
		},
		forceBulk,
		func(b []byte) (error, error) {
			out, outErr = DecodeLoadExecutionStateResp(b)
			return outErr, nil
		},
	)
	if err != nil {
		return ExecutionState{}, err
	}
	return out, outErr
}

// SaveStep persists step output for id. Payloads exceeding MaxSmallFrameBytes
// automatically travel over CallBulk.
func (c *Client) SaveStep(ctx context.Context, id statev2.ID, stepID string, data []byte, metaSizeDelta int64, itemTag string) (bool, error) {
	forceBulk := len(data) > MaxSmallFrameBytes
	var (
		out    bool
		outErr error
	)
	_, err := c.routeAndCall(
		ctx,
		c.routeRunFunc(id.RunID),
		MsgSaveStep,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendSaveStepReq(dst, SaveStepReq{
				Header:            hdr,
				ID:                id,
				StepID:            stepID,
				Data:              data,
				MetadataSizeDelta: metaSizeDelta,
				ItemTag:           itemTag,
			}), nil
		},
		forceBulk,
		func(b []byte) (error, error) {
			out, outErr = DecodeBoolResp(b)
			return outErr, nil
		},
	)
	if err != nil {
		return false, err
	}
	return out, outErr
}

// SavePending records pending step IDs for id.
func (c *Client) SavePending(ctx context.Context, id statev2.ID, pending []string) error {
	var outErr error
	_, err := c.routeAndCall(
		ctx,
		c.routeRunFunc(id.RunID),
		MsgSavePending,
		func(_ []byte, hdr ClientHeader) ([]byte, error) {
			return EncodeSavePendingReq(SavePendingReq{
				Header:  hdr,
				ID:      id,
				Pending: pending,
			}), nil
		},
		false,
		func(b []byte) (error, error) {
			outErr = DecodeErrorResp(b)
			return outErr, nil
		},
	)
	if err != nil {
		return err
	}
	return outErr
}

// UpdateMetadata updates mutable configuration fields for id.
func (c *Client) UpdateMetadata(ctx context.Context, id statev2.ID, config statev2.MutableConfig) error {
	var outErr error
	_, err := c.routeAndCall(
		ctx,
		c.routeRunFunc(id.RunID),
		MsgUpdateMetadata,
		func(_ []byte, hdr ClientHeader) ([]byte, error) {
			return EncodeUpdateMetadataReq(UpdateMetadataReq{
				Header: hdr,
				ID:     id,
				Config: config,
			}), nil
		},
		false,
		func(b []byte) (error, error) {
			outErr = DecodeErrorResp(b)
			return outErr, nil
		},
	)
	if err != nil {
		return err
	}
	return outErr
}

// IncrementMetadataSize atomically increments the cumulative metadata size
// counter for id.
func (c *Client) IncrementMetadataSize(ctx context.Context, id statev2.ID, delta int) error {
	var outErr error
	_, err := c.routeAndCallWithPolicy(
		ctx,
		c.routeRunFunc(id.RunID),
		MsgIncrementMetadataSize,
		func(_ []byte, hdr ClientHeader) ([]byte, error) {
			return EncodeIncrementMetadataSizeReq(IncrementMetadataSizeReq{
				Header: hdr,
				ID:     id,
				Delta:  delta,
			}), nil
		},
		false,
		false,
		func(b []byte) (error, error) {
			outErr = DecodeErrorResp(b)
			return outErr, nil
		},
	)
	if err != nil {
		return err
	}
	return outErr
}

// Delete removes run state for id and triggers asynchronous idempotency
// tombstone propagation when not called with WithIsMigration.
func (c *Client) Delete(ctx context.Context, id statev2.ID, opts ...statev2.DeleteOption) error {
	dopts := statev2.ApplyDeleteOpts(opts)
	var outErr error
	_, err := c.routeAndCall(
		ctx,
		c.routeRunFunc(id.RunID),
		MsgDeleteRun,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendDeleteRunReq(dst, DeleteRunReq{
				Header:      hdr,
				ID:          id,
				IsMigration: dopts.IsMigration,
			}), nil
		},
		false,
		func(b []byte) (error, error) {
			outErr = DecodeErrorResp(b)
			return outErr, nil
		},
	)
	if err != nil {
		return err
	}
	return outErr
}

// Migrate atomically installs a full record snapshot on the target run shard
// over the bulk lane without claiming on IdemShard.
func (c *Client) Migrate(
	ctx context.Context,
	s statev2.MigrateState,
	keys statestore.RecordKeys,
	subRecords []statestore.SubRecord,
	mailboxWaits statestore.MailboxWaitSet,
	itemTags map[string]string,
) error {
	var outErr error
	_, err := c.routeAndCall(
		ctx,
		c.routeRunFunc(s.Metadata.ID.RunID),
		MsgMigrateRun,
		func(_ []byte, hdr ClientHeader) ([]byte, error) {
			return EncodeMigrateRunReq(MigrateRunReq{
				Header:       hdr,
				State:        s,
				Keys:         keys,
				SubRecords:   subRecords,
				MailboxWaits: mailboxWaits,
				ItemTags:     itemTags,
			})
		},
		true,
		func(b []byte) (error, error) {
			outErr = DecodeErrorResp(b)
			return outErr, nil
		},
	)
	if err != nil {
		return err
	}
	return outErr
}

// LookupKey queries the authoritative IdemShard (when configured) for ref or
// falls back to the RunShard specified in fallback to return any active TTL
// key entry or tombstone.
func (c *Client) LookupKey(ctx context.Context, ref statestore.GlobalKeyRef, fallback *statestore.LocalKeyFallback) (statestore.TTLKeyResult, error) {
	tbl, err := c.ensureTable(ctx)
	if err != nil {
		return statestore.TTLKeyResult{}, err
	}

	if ref.Key != "" && len(tbl.IdemShardIDs) > 0 {
		var resp IdemClaimResp
		_, err := c.routeAndCall(
			ctx,
			c.routeIdemFunc(ref.Namespace, ref.Key),
			MsgIdemLookup,
			func(_ []byte, hdr ClientHeader) ([]byte, error) {
				return EncodeIdemLookupReq(IdemLookupReq{
					Header:    hdr,
					Namespace: ref.Namespace,
					Key:       ref.Key,
				}), nil
			},
			false,
			func(b []byte) (error, error) {
				var decErr error
				resp, decErr = DecodeIdemClaimResp(b)
				if decErr != nil {
					return nil, decErr
				}
				return DecodeWireError(resp.Err), nil
			},
		)
		if err != nil {
			return statestore.TTLKeyResult{}, err
		}
		if wErr := DecodeWireError(resp.Err); wErr != nil {
			return statestore.TTLKeyResult{}, wErr
		}
		switch resp.Status {
		case IdemClaimExists:
			return statestore.TTLKeyResult{Status: statestore.TTLKeyExists, Value: resp.RunID}, nil
		case IdemClaimTombstone:
			return statestore.TTLKeyResult{Status: statestore.TTLKeyTombstone, Value: resp.RunID}, nil
		case IdemClaimNotFound:
			if fallback == nil || fallback.RouteID == (ulid.ULID{}) {
				return statestore.TTLKeyResult{Status: statestore.TTLKeyNotFound}, nil
			}
		}
	}

	if fallback == nil || fallback.RouteID == (ulid.ULID{}) {
		return statestore.TTLKeyResult{Status: statestore.TTLKeyNotFound}, nil
	}

	var resp IdemClaimResp
	_, err = c.routeAndCall(
		ctx,
		c.routeRunFunc(fallback.RouteID),
		MsgIdemLookup,
		func(_ []byte, hdr ClientHeader) ([]byte, error) {
			return EncodeIdemLookupReq(IdemLookupReq{
				Header:    hdr,
				RouteID:   fallback.RouteID,
				LocalKey:  fallback.Key,
				Namespace: ref.Namespace,
				Key:       ref.Key,
			}), nil
		},
		false,
		func(b []byte) (error, error) {
			var decErr error
			resp, decErr = DecodeIdemClaimResp(b)
			if decErr != nil {
				return nil, decErr
			}
			return DecodeWireError(resp.Err), nil
		},
	)
	if err != nil {
		return statestore.TTLKeyResult{}, err
	}
	if wErr := DecodeWireError(resp.Err); wErr != nil {
		return statestore.TTLKeyResult{}, wErr
	}
	return statestore.TTLKeyResult{
		Status: statestore.TTLKeyStatus(resp.Status),
		Value:  resp.RunID,
	}, nil
}

// --- SubRecord operations ---

func (c *Client) callSubRecordOp(ctx context.Context, req SubRecordOpReq, forceBulk bool) (SubRecordOpResp, error) {
	var resp SubRecordOpResp
	_, err := c.routeAndCall(
		ctx,
		c.routeRunFunc(req.ID.RunID),
		MsgDeferOp,
		func(_ []byte, hdr ClientHeader) ([]byte, error) {
			r := req
			r.Header = hdr
			return EncodeSubRecordOpReq(r), nil
		},
		forceBulk,
		func(b []byte) (error, error) {
			var decErr error
			resp, decErr = DecodeSubRecordOpResp(b)
			if decErr != nil {
				return nil, decErr
			}
			return DecodeWireError(resp.Err), nil
		},
	)
	if err != nil {
		return SubRecordOpResp{}, err
	}
	return resp, nil
}

// PutSubRecord persists a sub-record on the owning run shard under explicit caps.
func (c *Client) PutSubRecord(ctx context.Context, id statev2.ID, req statestore.PutSubRecordReq) error {
	resp, err := c.callSubRecordOp(ctx, SubRecordOpReq{
		SubOp: SubRecordOpPut,
		ID:    id,
		Put:   req,
	}, len(req.Record.Payload)+len(req.Record.Meta) > MaxSmallFrameBytes)
	if err != nil {
		return err
	}
	return DecodeWireError(resp.Err)
}

// SetSubRecordStatus updates a sub-record's status byte atomically, optionally
// freeing its payload blob chain when dropPayload is true.
func (c *Client) SetSubRecordStatus(ctx context.Context, id statev2.ID, key string, status uint8, dropPayload bool) error {
	resp, err := c.callSubRecordOp(ctx, SubRecordOpReq{
		SubOp:       SubRecordOpSetStatus,
		ID:          id,
		Key:         key,
		Status:      status,
		DropPayload: dropPayload,
	}, false)
	if err != nil {
		return err
	}
	return DecodeWireError(resp.Err)
}

// LoadSubRecords loads all sub-records (including payloads) for id.
func (c *Client) LoadSubRecords(ctx context.Context, id statev2.ID) (map[string]statestore.SubRecord, error) {
	resp, err := c.callSubRecordOp(ctx, SubRecordOpReq{
		SubOp: SubRecordOpLoad,
		ID:    id,
	}, true)
	if err != nil {
		return nil, err
	}
	return resp.SubRecords, DecodeWireError(resp.Err)
}

// LoadSubRecordsMeta loads sub-record metadata without payloads for id.
func (c *Client) LoadSubRecordsMeta(ctx context.Context, id statev2.ID) (map[string]statestore.SubRecordMeta, error) {
	resp, err := c.callSubRecordOp(ctx, SubRecordOpReq{
		SubOp: SubRecordOpLoadMeta,
		ID:    id,
	}, true)
	if err != nil {
		return nil, err
	}
	return resp.SubRecordsMeta, DecodeWireError(resp.Err)
}

// --- Mailbox operations ---

func (c *Client) callMailboxOp(ctx context.Context, req MailboxOpReq, forceBulk bool, idempotent bool) (MailboxOpResp, error) {
	var resp MailboxOpResp
	_, err := c.routeAndCallWithPolicy(
		ctx,
		c.routeRunFunc(req.ID.RunID),
		MsgInboxOp,
		func(_ []byte, hdr ClientHeader) ([]byte, error) {
			r := req
			r.Header = hdr
			return EncodeMailboxOpReq(r)
		},
		forceBulk,
		idempotent,
		func(b []byte) (error, error) {
			var decErr error
			resp, decErr = DecodeMailboxOpResp(b)
			if decErr != nil {
				return nil, decErr
			}
			return DecodeWireError(resp.Err), nil
		},
	)
	if err != nil {
		return MailboxOpResp{}, err
	}
	return resp, nil
}

// SaveMailboxItem appends an item to a mailbox and returns any satisfied wait.
func (c *Client) SaveMailboxItem(ctx context.Context, id statev2.ID, req statestore.MailboxAppendReq) (*statestore.MailboxWake, error) {
	resp, err := c.callMailboxOp(ctx, MailboxOpReq{
		SubOp:  MailboxOpSaveItem,
		ID:     id,
		Append: req,
	}, len(req.Value) > MaxSmallFrameBytes, false)
	if err != nil {
		return nil, err
	}
	return resp.Wake, DecodeWireError(resp.Err)
}

// RecordMailboxWait records a single-reader mailbox wait and returns any immediate wake.
func (c *Client) RecordMailboxWait(ctx context.Context, id statev2.ID, wait statestore.MailboxWait) (*statestore.MailboxWake, error) {
	resp, err := c.callMailboxOp(ctx, MailboxOpReq{
		SubOp: MailboxOpRecordWait,
		ID:    id,
		Wait:  wait,
	}, len(wait.Meta) > MaxSmallFrameBytes, false)
	if err != nil {
		return nil, err
	}
	return resp.Wake, DecodeWireError(resp.Err)
}

// TimeoutMailboxWait times out a mailbox wait and saves its timeout payload.
func (c *Client) TimeoutMailboxWait(ctx context.Context, id statev2.ID, mailbox string, waitID string, data []byte) (*statestore.MailboxWake, error) {
	resp, err := c.callMailboxOp(ctx, MailboxOpReq{
		SubOp:   MailboxOpTimeoutWait,
		ID:      id,
		Mailbox: mailbox,
		WaitID:  waitID,
		Data:    data,
	}, len(data) > MaxSmallFrameBytes, true)
	if err != nil {
		return nil, err
	}
	return resp.Wake, DecodeWireError(resp.Err)
}

// CloseMailbox closes a mailbox and returns any satisfied wait and remaining pending flag.
func (c *Client) CloseMailbox(ctx context.Context, id statev2.ID, closing statestore.MailboxClose) (*statestore.MailboxWake, bool, error) {
	resp, err := c.callMailboxOp(ctx, MailboxOpReq{
		SubOp:   MailboxOpClose,
		ID:      id,
		Closing: closing,
	}, false, false)
	if err != nil {
		return nil, false, err
	}
	return resp.Wake, resp.HasPending, DecodeWireError(resp.Err)
}

// DeleteMailboxWait removes a recorded mailbox wait and any pending answer.
func (c *Client) DeleteMailboxWait(ctx context.Context, id statev2.ID, mailbox string, waitID string) error {
	resp, err := c.callMailboxOp(ctx, MailboxOpReq{
		SubOp:   MailboxOpDeleteWait,
		ID:      id,
		Mailbox: mailbox,
		WaitID:  waitID,
	}, false, true)
	if err != nil {
		return err
	}
	return DecodeWireError(resp.Err)
}

// LoadMailboxWaits loads all recorded mailbox waits, closed mailboxes, and answers.
func (c *Client) LoadMailboxWaits(ctx context.Context, id statev2.ID) (statestore.MailboxWaitSet, error) {
	resp, err := c.callMailboxOp(ctx, MailboxOpReq{
		SubOp: MailboxOpLoadWaits,
		ID:    id,
	}, true, true)
	if err != nil {
		return statestore.MailboxWaitSet{}, err
	}
	return resp.WaitSet, DecodeWireError(resp.Err)
}

// --- Fencing Lease operations ---

// AcquireLease acquires a first-writer-wins fencing lease for key on the shard
// owning routeID. The lease survives record Delete until released or expired.
func (c *Client) AcquireLease(ctx context.Context, routeID ulid.ULID, key statestore.Key128) (statestore.Lease, error) {
	var resp FinalizationClaimResp
	_, err := c.routeAndCallWithPolicy(
		ctx,
		c.routeRunFunc(routeID),
		MsgFinalizationClaim,
		func(_ []byte, hdr ClientHeader) ([]byte, error) {
			return EncodeFinalizationClaimReq(FinalizationClaimReq{
				Header:  hdr,
				SubOp:   FinalizationClaimAcquire,
				RouteID: routeID,
				Key:     key,
			})
		},
		false,
		false,
		func(b []byte) (error, error) {
			var decErr error
			resp, decErr = DecodeFinalizationClaimResp(b)
			if decErr != nil {
				return nil, decErr
			}
			return DecodeWireError(resp.Err), nil
		},
	)
	if err != nil {
		return statestore.Lease{}, err
	}
	if wErr := DecodeWireError(resp.Err); wErr != nil {
		return statestore.Lease{}, wErr
	}
	return statestore.Lease{
		Token:       resp.HandleID,
		Acquired:    resp.Claimed,
		ExpiresAtMS: resp.ExpiresAtMS,
	}, nil
}

// ReleaseLease durably releases the fencing lease identified by (routeID, key)
// if its active fencing token matches token.
func (c *Client) ReleaseLease(ctx context.Context, routeID ulid.ULID, key statestore.Key128, token uint64) error {
	if token == 0 {
		return nil
	}
	var resp FinalizationClaimResp
	_, err := c.routeAndCall(
		ctx,
		c.routeRunFunc(routeID),
		MsgFinalizationClaim,
		func(_ []byte, hdr ClientHeader) ([]byte, error) {
			return EncodeFinalizationClaimReq(FinalizationClaimReq{
				Header:   hdr,
				SubOp:    FinalizationClaimRelease,
				RouteID:  routeID,
				Key:      key,
				HandleID: token,
			})
		},
		false,
		func(b []byte) (error, error) {
			var decErr error
			resp, decErr = DecodeFinalizationClaimResp(b)
			if decErr != nil {
				return nil, decErr
			}
			return DecodeWireError(resp.Err), nil
		},
	)
	if err != nil {
		return err
	}
	return DecodeWireError(resp.Err)
}

// --- Live Admin RPCs ---

func (c *Client) callCoordinatorAdmin(
	ctx context.Context,
	msgID uint8,
	payload []byte,
	decodeErr func(respBytes []byte) (error, error),
) ([]byte, error) {
	return c.callCoordinatorAdminWithPolicy(ctx, msgID, payload, true, decodeErr)
}

func (c *Client) callCoordinatorAdminWithPolicy(
	ctx context.Context,
	msgID uint8,
	payload []byte,
	idempotent bool,
	decodeErr func(respBytes []byte) (error, error),
) ([]byte, error) {
	backoff := c.retryBackoff
	var (
		hintLeader string
		lastErr    error
	)

	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		var targets []string
		if hintLeader != "" {
			targets = append(targets, hintLeader)
			hintLeader = ""
		}
		for _, a := range c.candidateAddrs() {
			if !slices.Contains(targets, a) {
				targets = append(targets, a)
			}
		}

		for _, addr := range targets {
			respID, respBytes, rpcErr := c.transport.Call(ctx, addr, msgID, payload)
			if rpcErr != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if isFatalTransportError(rpcErr) {
					return nil, rpcErr
				}
				if !idempotent && !isPreSendDialError(rpcErr) {
					return nil, rpcErr
				}
				lastErr = rpcErr
				continue
			}
			if respID != msgID {
				return nil, fmt.Errorf("%w: unexpected admin response msgID %d (want %d)", ErrInvalidMessage, respID, msgID)
			}
			wErr, decErr := decodeErr(respBytes)
			if decErr != nil {
				return nil, decErr
			}
			if wErr == nil {
				c.setLeaderAddr(addr)
				return respBytes, nil
			}
			var nle *NotLeaderError
			if errors.As(wErr, &nle) {
				lastErr = wErr
				if nle.LeaderAddr != "" {
					c.setLeaderAddr(nle.LeaderAddr)
					hintLeader = nle.LeaderAddr
				}
				continue
			}
			return respBytes, nil
		}

		if attempt < c.maxRetries {
			if sleepErr := sleepClock(ctx, c.clock, backoff); sleepErr != nil {
				return nil, sleepErr
			}
			backoff = min(backoff*2, maxClientRetryBackoff)
		}
	}

	if lastErr != nil {
		return nil, lastErr
	}
	return nil, ErrNotLeader
}

// AddEpoch schedules a new future placement epoch starting at startMS (enforcing
// startMS >= leader clock + MinEpochLeadMS) and updates the client's cached table.
func (c *Client) AddEpoch(ctx context.Context, startMS int64, shards []WeightedShard) (*Table, error) {
	payload := EncodeAdminAddEpochReq(AdminAddEpochReq{
		StartMS: startMS,
		Shards:  shards,
	})
	respBytes, err := c.callCoordinatorAdmin(ctx, MsgAdminAddEpoch, payload, func(b []byte) (error, error) {
		_, wErr := DecodeProposeResp(b)
		return wErr, nil
	})
	if err != nil {
		return nil, err
	}
	tbl, err := DecodeProposeResp(respBytes)
	if err != nil {
		return nil, err
	}
	if tbl != nil {
		c.storeTableIfNewer(tbl)
	}
	return tbl, nil
}

// TransferPrimary executes a zero-RF-dip planned primary transfer for shardID
// onto toNodeID and refreshes the client's routing table.
func (c *Client) TransferPrimary(ctx context.Context, shardID uint32, toNodeID string) error {
	payload := EncodeAdminTransferPrimaryReq(AdminTransferPrimaryReq{
		ShardID:  shardID,
		ToNodeID: toNodeID,
	})
	respBytes, err := c.callCoordinatorAdmin(ctx, MsgAdminTransferPrimary, payload, func(b []byte) (error, error) {
		return DecodeErrorResp(b), nil
	})
	if err != nil {
		return err
	}
	if err := DecodeErrorResp(respBytes); err != nil {
		return err
	}
	_, _ = c.RefreshTable(ctx)
	return nil
}

// MoveShard performs a zero-RF-dip RF+1 replica move of shardID from fromNodeID
// to toNodeID and refreshes the client's routing table.
func (c *Client) MoveShard(ctx context.Context, shardID uint32, fromNodeID, toNodeID string) error {
	payload := EncodeAdminMoveShardReq(AdminMoveShardReq{
		ShardID:    shardID,
		FromNodeID: fromNodeID,
		ToNodeID:   toNodeID,
	})
	respBytes, err := c.callCoordinatorAdminWithPolicy(ctx, MsgAdminMoveShard, payload, false, func(b []byte) (error, error) {
		return DecodeErrorResp(b), nil
	})
	if err != nil {
		return err
	}
	if err := DecodeErrorResp(respBytes); err != nil {
		return err
	}
	_, _ = c.RefreshTable(ctx)
	return nil
}

// DrainNode toggles the drain flag for nodeID in the routing table.
func (c *Client) DrainNode(ctx context.Context, nodeID string, drain bool) error {
	payload := EncodeAdminDrainNodeReq(AdminDrainNodeReq{
		NodeID: nodeID,
		Drain:  drain,
	})
	respBytes, err := c.callCoordinatorAdmin(ctx, MsgAdminDrainNode, payload, func(b []byte) (error, error) {
		return DecodeErrorResp(b), nil
	})
	if err != nil {
		return err
	}
	if err := DecodeErrorResp(respBytes); err != nil {
		return err
	}
	_, _ = c.RefreshTable(ctx)
	return nil
}

// ForceRemoveMember forcibly removes a dead non-primary member from shardID's
// InSync set without primary participation (operator escape hatch) and
// refreshes the client's routing table.
func (c *Client) ForceRemoveMember(ctx context.Context, shardID uint32, nodeID string) error {
	payload := EncodeAdminForceRemoveMemberReq(AdminForceRemoveMemberReq{
		ShardID: shardID,
		NodeID:  nodeID,
	})
	respBytes, err := c.callCoordinatorAdminWithPolicy(ctx, MsgAdminForceRemoveMember, payload, false, func(b []byte) (error, error) {
		return DecodeErrorResp(b), nil
	})
	if err != nil {
		return err
	}
	if err := DecodeErrorResp(respBytes); err != nil {
		return err
	}
	_, _ = c.RefreshTable(ctx)
	return nil
}

// ForceElect forcibly elects candidateNodeID (which must be in InSync or
// PreBarrierInSync) as primary for shardID with InSync reset to
// [candidateNodeID] and WaitLeaseBeforeOpen enabled, then refreshes the
// client's routing table.
func (c *Client) ForceElect(ctx context.Context, shardID uint32, candidateNodeID string) error {
	return c.forceElect(ctx, shardID, candidateNodeID, false)
}

// ForceElectAllowDataLoss forcibly elects any non-removed replica
// candidateNodeID (including out-of-sync replicas, explicitly permitting data
// loss) as primary for shardID with InSync reset to [candidateNodeID] and
// WaitLeaseBeforeOpen enabled, then refreshes the client's routing table.
func (c *Client) ForceElectAllowDataLoss(ctx context.Context, shardID uint32, candidateNodeID string) error {
	return c.forceElect(ctx, shardID, candidateNodeID, true)
}

func (c *Client) forceElect(ctx context.Context, shardID uint32, candidateNodeID string, allowDataLoss bool) error {
	payload := EncodeAdminForceElectReq(AdminForceElectReq{
		ShardID:         shardID,
		CandidateNodeID: candidateNodeID,
		AllowDataLoss:   allowDataLoss,
	})
	respBytes, err := c.callCoordinatorAdminWithPolicy(ctx, MsgAdminForceElect, payload, false, func(b []byte) (error, error) {
		return DecodeErrorResp(b), nil
	})
	if err != nil {
		return err
	}
	if err := DecodeErrorResp(respBytes); err != nil {
		return err
	}
	_, _ = c.RefreshTable(ctx)
	return nil
}
