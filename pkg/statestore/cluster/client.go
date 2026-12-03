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

	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution/state"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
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
	_ statev2.RunService               = (*Client)(nil)
	_ statev2.FinalizationClaimAdapter = (*Client)(nil)
	_ statev2.MetadataSizeIncrementer  = (*Client)(nil)
)

// ClientConfig configures a State Store cluster Client.
type ClientConfig struct {
	Transport    RPCTransport
	Coordinator  Coordinator
	Seeds        []string
	Clock        sys.Clock
	MaxRetries   int
	RetryBackoff time.Duration
	IdemTTL      time.Duration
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
	if c.IdemTTL <= 0 {
		c.IdemTTL = consts.FunctionIdempotencyPeriod
	}
	return c
}

// Client is a drop-in statev2.RunService client for a sharded State Store
// cluster. It caches the immutable routing Table, automatically retries on
// primary changes and shard routing mismatches, routes large payloads over the
// bulk transport lane, executes 2-step idempotency claims with phantom-key
// recovery, and exposes composite LoadExecutionState and live Admin RPCs.
type Client struct {
	transport    RPCTransport
	coord        Coordinator
	seeds        []string
	clock        sys.Clock
	maxRetries   int
	retryBackoff time.Duration
	idemTTL      time.Duration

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
		idemTTL:      cfg.IdemTTL,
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

// --- statev2.RunService implementation ---

// Create executes a 2-step idempotent run creation across IdemShards[] and
// RunShards[] with phantom-key recovery and tombstone defense-in-depth.
func (c *Client) Create(ctx context.Context, s statev2.CreateState) (statev2.State, error) {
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
	idemKey := cs.Metadata.Config.Idempotency
	if idemKey != "" && len(tbl.IdemShardIDs) > 0 {
		acctStr := cs.Metadata.ID.Tenant.AccountID.String()
		var claimResp IdemClaimResp
		_, err := c.routeAndCall(
			ctx,
			c.routeIdemFunc(acctStr, idemKey),
			MsgIdemClaim,
			func(_ []byte, hdr ClientHeader) ([]byte, error) {
				return EncodeIdemClaimReq(IdemClaimReq{
					Header:    hdr,
					AccountID: acctStr,
					IdemKey:   idemKey,
					RunID:     cs.Metadata.ID.RunID,
					TTLMS:     c.idemTTL.Milliseconds(),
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
			return clientTombstoneState(cs.Metadata, claimResp.RunID), state.ErrIdentifierTombstone
		case IdemClaimExists:
			// Switch target RunID to the previously claimed RunID and proceed to
			// RunShard Create so phantom claims are recovered and live/deleted
			// runs return their authoritative ErrIdentifierExists or
			// ErrIdentifierTombstone response. Use the bulk lane because the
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
	forceBulk := mask&(MaskEvents|MaskSteps|MaskStepInputs|MaskDefersMeta) != 0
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
func (c *Client) SaveStep(ctx context.Context, id statev2.ID, stepID string, data []byte) (bool, error) {
	forceBulk := len(data) > MaxSmallFrameBytes
	metaDelta := int64(state.MetadataSizeDeltaFromContext(ctx))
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
				MetadataSizeDelta: metaDelta,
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

// Migrate atomically installs a full run-state snapshot on the target run shard
// over the bulk lane.
func (c *Client) Migrate(ctx context.Context, s statev2.MigrateState) error {
	var outErr error
	_, err := c.routeAndCall(
		ctx,
		c.routeRunFunc(s.Metadata.ID.RunID),
		MsgMigrateRun,
		func(_ []byte, hdr ClientHeader) ([]byte, error) {
			return EncodeMigrateRunReq(MigrateRunReq{
				Header: hdr,
				State:  s,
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

// LookupIdempotency queries the authoritative IdemShard (when configured) or
// falls back to the RunShard to return any active idempotency entry or
// tombstone for (id.Tenant.AccountID, key).
func (c *Client) LookupIdempotency(ctx context.Context, id statev2.ID, key string) (*statev2.IdempotencyEntry, error) {
	tbl, err := c.ensureTable(ctx)
	if err != nil {
		return nil, err
	}

	acctStr := id.Tenant.AccountID.String()
	if key != "" && len(tbl.IdemShardIDs) > 0 {
		var resp IdemClaimResp
		_, err := c.routeAndCall(
			ctx,
			c.routeIdemFunc(acctStr, key),
			MsgIdemLookup,
			func(_ []byte, hdr ClientHeader) ([]byte, error) {
				return EncodeIdemLookupReq(IdemLookupReq{
					Header:    hdr,
					ID:        id,
					AccountID: acctStr,
					IdemKey:   key,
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
			return nil, err
		}
		if wErr := DecodeWireError(resp.Err); wErr != nil {
			return nil, wErr
		}
		switch resp.Status {
		case IdemClaimExists:
			return &statev2.IdempotencyEntry{RunID: resp.RunID, IsTombstone: false}, nil
		case IdemClaimTombstone:
			return &statev2.IdempotencyEntry{RunID: resp.RunID, IsTombstone: true}, nil
		case IdemClaimNotFound:
			if id.RunID == (ulid.ULID{}) {
				return nil, nil
			}
		}
	}

	if id.RunID == (ulid.ULID{}) {
		return nil, nil
	}

	var resp IdemClaimResp
	_, err = c.routeAndCall(
		ctx,
		c.routeRunFunc(id.RunID),
		MsgIdemLookup,
		func(_ []byte, hdr ClientHeader) ([]byte, error) {
			return EncodeIdemLookupReq(IdemLookupReq{
				Header:    hdr,
				ID:        id,
				AccountID: acctStr,
				IdemKey:   key,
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
		return nil, err
	}
	if wErr := DecodeWireError(resp.Err); wErr != nil {
		return nil, wErr
	}
	switch resp.Status {
	case IdemClaimExists:
		return &statev2.IdempotencyEntry{RunID: resp.RunID, IsTombstone: false}, nil
	case IdemClaimTombstone:
		return &statev2.IdempotencyEntry{RunID: resp.RunID, IsTombstone: true}, nil
	default:
		return nil, nil
	}
}

// ConsumePause writes pause data into the run's step state on the owning shard.
func (c *Client) ConsumePause(ctx context.Context, p state.Pause, opts state.ConsumePauseOpts) (state.ConsumePauseResult, error) {
	if p.DataKey == "" {
		return state.ConsumePauseResult{DidConsume: true}, nil
	}
	id := statev2.IDFromPause(p)
	var raw []byte
	if b, ok := opts.Data.([]byte); ok && json.Valid(b) {
		raw = b
	} else {
		var err error
		raw, err = json.Marshal(opts.Data)
		if err != nil {
			return state.ConsumePauseResult{}, fmt.Errorf("cluster: marshal pause data: %w", err)
		}
	}

	var (
		out    state.ConsumePauseResult
		outErr error
	)
	_, err := c.routeAndCall(
		ctx,
		c.routeRunFunc(id.RunID),
		MsgConsumePause,
		func(_ []byte, hdr ClientHeader) ([]byte, error) {
			return EncodeConsumePauseReq(ConsumePauseReq{
				Header:  hdr,
				ID:      id,
				DataKey: p.DataKey,
				Data:    raw,
			}), nil
		},
		len(raw) > MaxSmallFrameBytes,
		func(b []byte) (error, error) {
			out, outErr = DecodeConsumePauseResp(b)
			return outErr, nil
		},
	)
	if err != nil {
		return state.ConsumePauseResult{}, err
	}
	return out, outErr
}

// --- Defer operations ---

func (c *Client) callDeferOp(ctx context.Context, req DeferOpReq, forceBulk bool) (DeferOpResp, error) {
	var resp DeferOpResp
	_, err := c.routeAndCall(
		ctx,
		c.routeRunFunc(req.ID.RunID),
		MsgDeferOp,
		func(_ []byte, hdr ClientHeader) ([]byte, error) {
			r := req
			r.Header = hdr
			return EncodeDeferOpReq(r), nil
		},
		forceBulk,
		func(b []byte) (error, error) {
			var decErr error
			resp, decErr = DecodeDeferOpResp(b)
			if decErr != nil {
				return nil, decErr
			}
			return DecodeWireError(resp.Err), nil
		},
	)
	if err != nil {
		return DeferOpResp{}, err
	}
	return resp, nil
}

// SaveDefer persists or updates a deferred run entry on the owning run shard.
func (c *Client) SaveDefer(ctx context.Context, id statev2.ID, d statev2.Defer) error {
	resp, err := c.callDeferOp(ctx, DeferOpReq{
		SubOp: DeferOpSave,
		ID:    id,
		Defer: d,
	}, len(d.Input)+len(d.Meta) > MaxSmallFrameBytes)
	if err != nil {
		return err
	}
	return DecodeWireError(resp.Err)
}

// SetDeferStatus updates a defer entry's ScheduleStatus atomically.
func (c *Client) SetDeferStatus(ctx context.Context, id statev2.ID, hashedID string, status enums.DeferStatus) error {
	resp, err := c.callDeferOp(ctx, DeferOpReq{
		SubOp:    DeferOpSetStatus,
		ID:       id,
		HashedID: hashedID,
		Status:   status,
	}, false)
	if err != nil {
		return err
	}
	return DecodeWireError(resp.Err)
}

// SaveRejectedDefer idempotently records a rejected defer sentinel.
func (c *Client) SaveRejectedDefer(ctx context.Context, id statev2.ID, fnSlug string, hashedID string) error {
	resp, err := c.callDeferOp(ctx, DeferOpReq{
		SubOp:    DeferOpSaveRejected,
		ID:       id,
		FnSlug:   fnSlug,
		HashedID: hashedID,
	}, false)
	if err != nil {
		return err
	}
	return DecodeWireError(resp.Err)
}

// LoadDefers loads all defer entries (including payloads) for id.
func (c *Client) LoadDefers(ctx context.Context, id statev2.ID) (map[string]statev2.Defer, error) {
	resp, err := c.callDeferOp(ctx, DeferOpReq{
		SubOp: DeferOpLoad,
		ID:    id,
	}, true)
	if err != nil {
		return nil, err
	}
	return resp.Defers, DecodeWireError(resp.Err)
}

// LoadDefersMeta loads defer metadata without Input payloads for id.
func (c *Client) LoadDefersMeta(ctx context.Context, id statev2.ID) (map[string]statev2.DeferMeta, error) {
	resp, err := c.callDeferOp(ctx, DeferOpReq{
		SubOp: DeferOpLoadMeta,
		ID:    id,
	}, true)
	if err != nil {
		return nil, err
	}
	return resp.DefersMeta, DecodeWireError(resp.Err)
}

// --- Inbox operations ---

func (c *Client) callInboxOp(ctx context.Context, req InboxOpReq, forceBulk bool, idempotent bool) (InboxOpResp, error) {
	var resp InboxOpResp
	_, err := c.routeAndCallWithPolicy(
		ctx,
		c.routeRunFunc(req.ID.RunID),
		MsgInboxOp,
		func(_ []byte, hdr ClientHeader) ([]byte, error) {
			r := req
			r.Header = hdr
			return EncodeInboxOpReq(r)
		},
		forceBulk,
		idempotent,
		func(b []byte) (error, error) {
			var decErr error
			resp, decErr = DecodeInboxOpResp(b)
			if decErr != nil {
				return nil, decErr
			}
			return DecodeWireError(resp.Err), nil
		},
	)
	if err != nil {
		return InboxOpResp{}, err
	}
	return resp, nil
}

// SaveInboxMessage saves an inbox message step and returns any satisfied wait.
func (c *Client) SaveInboxMessage(ctx context.Context, id statev2.ID, msg statev2.InboxMessage) (*statev2.InboxWake, error) {
	resp, err := c.callInboxOp(ctx, InboxOpReq{
		SubOp:   InboxOpSaveMessage,
		ID:      id,
		Message: msg,
	}, len(msg.Value) > MaxSmallFrameBytes, false)
	if err != nil {
		return nil, err
	}
	return resp.Wake, DecodeWireError(resp.Err)
}

// RecordInboxWait records a waiting inbox read and returns any immediate wake.
func (c *Client) RecordInboxWait(ctx context.Context, id statev2.ID, wait statev2.InboxWait) (*statev2.InboxWake, error) {
	resp, err := c.callInboxOp(ctx, InboxOpReq{
		SubOp: InboxOpRecordWait,
		ID:    id,
		Wait:  wait,
	}, false, false)
	if err != nil {
		return nil, err
	}
	return resp.Wake, DecodeWireError(resp.Err)
}

// TimeoutInboxWait times out an inbox wait and saves its timeout result.
func (c *Client) TimeoutInboxWait(ctx context.Context, id statev2.ID, inbox string, waitID string, data []byte) (*statev2.InboxWake, error) {
	resp, err := c.callInboxOp(ctx, InboxOpReq{
		SubOp:  InboxOpTimeoutWait,
		ID:     id,
		Inbox:  inbox,
		WaitID: waitID,
		Data:   data,
	}, len(data) > MaxSmallFrameBytes, true)
	if err != nil {
		return nil, err
	}
	return resp.Wake, DecodeWireError(resp.Err)
}

// CloseInbox closes an inbox and returns any satisfied wait and remaining pending flag.
func (c *Client) CloseInbox(ctx context.Context, id statev2.ID, closing statev2.InboxClose) (*statev2.InboxWake, bool, error) {
	resp, err := c.callInboxOp(ctx, InboxOpReq{
		SubOp:   InboxOpClose,
		ID:      id,
		Closing: closing,
	}, false, false)
	if err != nil {
		return nil, false, err
	}
	return resp.Wake, resp.HasPending, DecodeWireError(resp.Err)
}

// DeleteInboxWait removes a recorded inbox wait.
func (c *Client) DeleteInboxWait(ctx context.Context, id statev2.ID, inbox string, waitID string) error {
	resp, err := c.callInboxOp(ctx, InboxOpReq{
		SubOp:  InboxOpDeleteWait,
		ID:     id,
		Inbox:  inbox,
		WaitID: waitID,
	}, false, true)
	if err != nil {
		return err
	}
	return DecodeWireError(resp.Err)
}

// LoadInboxWaits loads all recorded inbox waits, closed inboxes, and answers.
func (c *Client) LoadInboxWaits(ctx context.Context, id statev2.ID) (statev2.InboxWaitSet, error) {
	resp, err := c.callInboxOp(ctx, InboxOpReq{
		SubOp: InboxOpLoadWaits,
		ID:    id,
	}, true, true)
	if err != nil {
		return statev2.InboxWaitSet{}, err
	}
	return resp.WaitSet, DecodeWireError(resp.Err)
}

// --- FinalizationClaimAdapter implementation ---

// ClaimFinalization acquires a first-writer-wins finalization claim on the
// owning run shard. The claim survives run Delete until released or expired.
func (c *Client) ClaimFinalization(ctx context.Context, md statev2.Metadata) (statev2.FinalizationClaim, error) {
	var resp FinalizationClaimResp
	_, err := c.routeAndCallWithPolicy(
		ctx,
		c.routeRunFunc(md.ID.RunID),
		MsgFinalizationClaim,
		func(_ []byte, hdr ClientHeader) ([]byte, error) {
			return EncodeFinalizationClaimReq(FinalizationClaimReq{
				Header:   hdr,
				SubOp:    FinalizationClaimAcquire,
				Metadata: md,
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
		return statev2.FinalizationClaim{}, err
	}
	if wErr := DecodeWireError(resp.Err); wErr != nil {
		return statev2.FinalizationClaim{}, wErr
	}
	if !resp.Claimed {
		return statev2.NewFinalizationClaim(false, nil), nil
	}

	handleID := resp.HandleID
	return statev2.NewFinalizationClaim(true, func(relCtx context.Context) error {
		return c.releaseFinalizationClaim(relCtx, md, handleID)
	}), nil
}

func (c *Client) releaseFinalizationClaim(ctx context.Context, md statev2.Metadata, handleID uint64) error {
	var resp FinalizationClaimResp
	_, err := c.routeAndCall(
		ctx,
		c.routeRunFunc(md.ID.RunID),
		MsgFinalizationClaim,
		func(_ []byte, hdr ClientHeader) ([]byte, error) {
			return EncodeFinalizationClaimReq(FinalizationClaimReq{
				Header:   hdr,
				SubOp:    FinalizationClaimRelease,
				Metadata: md,
				HandleID: handleID,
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
