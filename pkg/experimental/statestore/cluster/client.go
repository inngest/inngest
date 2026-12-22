package cluster

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/clusternet"
	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/oklog/ulid/v2"
)

const (
	defaultClientMaxRetries         = 12
	defaultClientRetryBackoff       = 20 * time.Millisecond
	maxClientRetryBackoff           = 250 * time.Millisecond
	defaultClientFrozenRetryBudget  = 15 * time.Second
	defaultClientFrozenRetryBackoff = 25 * time.Millisecond
	maxClientFrozenRetryBackoff     = 250 * time.Millisecond
	frozenRefreshCooldown           = 50 * time.Millisecond
	defaultIdempotentAttemptTimeout    = 5 * time.Second
	defaultNonIdempotentAttemptTimeout = 10 * time.Second
	defaultSlowCallFailoverGrace       = 500 * time.Millisecond
	defaultSlowCallRefreshInterval     = 500 * time.Millisecond
	defaultRefreshCandidateTimeout     = 2 * time.Second
	unknownRefreshTimeout           = 5 * time.Second
	defaultClientWatchTimeout       = 5 * time.Second
	maxWatchTimeout                 = 30 * time.Second
	defaultClientWatchRetryBackoff  = 100 * time.Millisecond
	maxClientWatchRetryBackoff      = 1 * time.Second
)

var (
	_ record.Store = (*Client)(nil)

	clientOwnerFallbackSeq atomic.Uint64

	// ErrNoIdemShards is returned when an operation requires a global
	// idempotency key (explicit GlobalKey on CreateRecord/Migrate or LookupKey)
	// against a cluster table with zero ShardKindIdem shards configured.
	ErrNoIdemShards = errors.New("cluster: global idempotency key requires at least one IdemShard")
)

// ClientConfig configures a State Store cluster Client.
type ClientConfig struct {
	Transport         RPCTransport
	Coordinator       Coordinator
	Seeds             []string
	DNSResolver       clusternet.DNSResolver
	SeedResolveTTL    time.Duration
	BackgroundWatch   bool
	WatchTimeout      time.Duration
	WatchRetryBackoff time.Duration
	Clock             sys.Clock
	MaxRetries        int
	RetryBackoff      time.Duration
	FrozenRetryBudget time.Duration
	// NonIdempotentAttemptTimeout bounds a single RPC attempt for
	// non-idempotent mutations (e.g. QueueAckLease, QueueEnqueue, CreateRecord)
	// when the caller's context has no deadline or a longer deadline. Defaults
	// to 10s so a frozen/blackholed primary never hangs callers indefinitely.
	NonIdempotentAttemptTimeout time.Duration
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
	if c.FrozenRetryBudget <= 0 {
		c.FrozenRetryBudget = defaultClientFrozenRetryBudget
	}
	if c.NonIdempotentAttemptTimeout <= 0 {
		c.NonIdempotentAttemptTimeout = defaultNonIdempotentAttemptTimeout
	}
	if c.SeedResolveTTL <= 0 {
		c.SeedResolveTTL = defaultSeedResolveTTL
	}
	if c.WatchTimeout <= 0 {
		c.WatchTimeout = defaultClientWatchTimeout
	}
	if c.WatchRetryBackoff <= 0 {
		c.WatchRetryBackoff = defaultClientWatchRetryBackoff
	}
	return c
}

// Client is a sharded State Store cluster client. It caches the immutable
// routing Table, automatically retries on primary changes and shard routing
// mismatches, routes large payloads over the bulk transport lane, executes
// 2-step global TTL key claims with phantom-key recovery, and exposes composite
// LoadExecutionState and live Admin RPCs.
type Client struct {
	transport         RPCTransport
	coord             Coordinator
	seedRes           *seedResolver
	clock             sys.Clock
	maxRetries                  int
	retryBackoff                time.Duration
	frozenRetryBudget           time.Duration
	nonIdempotentAttemptTimeout time.Duration
	watchTimeout                time.Duration
	watchRetryBackoff           time.Duration

	table         atomic.Pointer[Table]
	tableNotifyMu sync.Mutex
	tableNotifyCh chan struct{}
	refresh       tableRefresh
	// lastTableFetchMono stores (c.clock.MonoNow() + 1) in nanoseconds when
	// fetchTable last succeeded with a non-nil table, so frozen-partition
	// retries skip redundant GetTable RPCs within frozenRefreshCooldown.
	lastTableFetchMono atomic.Int64
	// unknownRefresh is true while refreshAfterUnknown runs in the background.
	// unknownRefreshWantedVersion tracks (version + 1) of the highest unknown
	// outcome failure so a newer failure arriving while a refresh is in flight
	// causes the worker to loop until the cached table advances past it.
	unknownRefresh              atomic.Bool
	unknownRefreshWantedVersion atomic.Uint64
	unknownRefreshReqSeq        atomic.Uint64
	// slowWatchRefreshMono rate-limits background GetTable refreshes triggered
	// by slow-attempt failover watchers so N concurrent stalled RPCs coalesce
	// into O(1) coordinator fetches per cooldown window.
	slowWatchRefreshMono atomic.Int64

	bgMu     sync.Mutex
	closed   bool
	bgCtx    context.Context
	bgCancel context.CancelFunc
	bgWG     sync.WaitGroup

	leaderMu      sync.RWMutex
	leaderAddr    string
	leaderVersion uint64

	watchIdx    atomic.Uint64
	watchOnce   sync.Once
	watchCancel context.CancelFunc
	watchWG     sync.WaitGroup

	claimWorkSeq   atomic.Uint64
	controlVersion atomic.Uint64
	defaultOwnerID [16]byte
}

// NewClient constructs a cluster Client backed by cfg.Transport and either
// cfg.Coordinator or cfg.Seeds.
func NewClient(cfg ClientConfig) (*Client, error) {
	if cfg.Transport == nil {
		return nil, errors.New("cluster: ClientConfig.Transport is required")
	}
	cfg = cfg.withDefaults()
	skipHostDNS := cfg.DNSResolver == nil && isInMemoryTransport(cfg.Transport)
	seedRes := newSeedResolver(cfg.Seeds, cfg.DNSResolver, cfg.SeedResolveTTL, cfg.Clock, skipHostDNS)
	if cfg.Coordinator == nil && !seedRes.hasSeeds() {
		return nil, errors.New("cluster: ClientConfig requires Coordinator or Seeds")
	}

	var defaultOwnerID [16]byte
	if _, err := rand.Read(defaultOwnerID[:]); err != nil || defaultOwnerID == ([16]byte{}) {
		binary.LittleEndian.PutUint64(defaultOwnerID[0:8], uint64(cfg.Clock.NowMS()))
		binary.LittleEndian.PutUint64(defaultOwnerID[8:16], clientOwnerFallbackSeq.Add(1))
	}

	bgCtx, bgCancel := context.WithCancel(context.Background())
	c := &Client{
		transport:         cfg.Transport,
		coord:             cfg.Coordinator,
		seedRes:           seedRes,
		clock:             cfg.Clock,
		maxRetries:                  cfg.MaxRetries,
		retryBackoff:                cfg.RetryBackoff,
		frozenRetryBudget:           cfg.FrozenRetryBudget,
		nonIdempotentAttemptTimeout: cfg.NonIdempotentAttemptTimeout,
		watchTimeout:                cfg.WatchTimeout,
		watchRetryBackoff: cfg.WatchRetryBackoff,
		bgCtx:             bgCtx,
		bgCancel:          bgCancel,
		defaultOwnerID:    defaultOwnerID,
	}

	if cfg.Coordinator != nil {
		var initVer uint64
		if tbl := cfg.Coordinator.Table(); tbl != nil && tbl.Version > 0 {
			c.table.Store(tbl)
			initVer = tbl.Version
		}
		if addr := cfg.Coordinator.LeaderAddr(); addr != "" {
			c.leaderAddr = addr
			c.leaderVersion = initVer
		}
	}
	if cfg.BackgroundWatch {
		c.startBackgroundWatch()
	}
	return c, nil
}

// Table returns the currently cached immutable routing table, or nil if no
// table has been fetched yet.
func (c *Client) Table() *Table {
	return c.table.Load()
}

func (c *Client) recordTableFetch() {
	if c.clock == nil {
		return
	}
	now := int64(c.clock.MonoNow()) + 1
	for {
		prev := c.lastTableFetchMono.Load()
		if now <= prev {
			return
		}
		if c.lastTableFetchMono.CompareAndSwap(prev, now) {
			return
		}
	}
}

// RefreshTable fetches the latest routing table from Coordinator or seed nodes
// and updates the client's atomic table cache.
func (c *Client) RefreshTable(ctx context.Context) (*Table, error) {
	return c.refresh.do(ctx, func(fetchCtx context.Context) (*Table, error) {
		tbl, err := c.fetchTable(fetchCtx)
		if err == nil && tbl != nil {
			c.recordTableFetch()
		}
		return tbl, err
	})
}

func (c *Client) refreshAfter(ctx context.Context, version uint64) (*Table, error) {
	if tbl := c.table.Load(); tbl != nil && tbl.Version > version {
		return tbl, nil
	}
	return c.RefreshTable(ctx)
}

// refreshAfterFrozen skips redundant table fetches during a live partition
// move freeze/activation window when a fetch already completed within
// frozenRefreshCooldown. Jittered frozen retries spread callers across time
// and would otherwise defeat singleflight coalescing while the table version
// has not yet advanced.
func (c *Client) refreshAfterFrozen(ctx context.Context, version uint64) (*Table, error) {
	if tbl := c.table.Load(); tbl != nil && tbl.Version > version {
		return tbl, nil
	}
	if c.clock != nil {
		cooldown := frozenRefreshCooldown
		if c.frozenRetryBudget > 0 {
			cooldown = min(cooldown, c.frozenRetryBudget/2)
		}
		if last := c.lastTableFetchMono.Load(); last > 0 && cooldown > 0 {
			lastMono := time.Duration(last - 1)
			nowMono := c.clock.MonoNow()
			if nowMono >= lastMono && nowMono-lastMono < cooldown {
				return c.table.Load(), nil
			}
		}
	}
	return c.RefreshTable(ctx)
}

func (c *Client) recordUnknownRefreshWanted(version uint64) {
	minWanted := version + 1
	for {
		cur := c.unknownRefreshWantedVersion.Load()
		if cur >= minWanted {
			return
		}
		if c.unknownRefreshWantedVersion.CompareAndSwap(cur, minWanted) {
			return
		}
	}
}

// refreshAfterUnknown updates the table after a call that ends without a reply
// and without a retry. Without this refresh, a caller that sends only such
// calls stays on a dead primary. The refresh always runs in the background so
// a hung table server never delays the caller, and is canceled/awaited by Close.
func (c *Client) refreshAfterUnknown(version uint64) {
	if tbl := c.table.Load(); tbl != nil && tbl.Version > version {
		return
	}
	c.recordUnknownRefreshWanted(version)
	c.unknownRefreshReqSeq.Add(1)
	if !c.unknownRefresh.CompareAndSwap(false, true) {
		return
	}
	c.bgMu.Lock()
	if c.closed {
		c.bgMu.Unlock()
		c.unknownRefresh.Store(false)
		return
	}
	baseCtx := c.bgCtx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	c.bgWG.Add(1)
	c.bgMu.Unlock()

	go func() {
		defer c.bgWG.Done()
		holding := true
		defer func() {
			if holding {
				c.unknownRefresh.Store(false)
			}
		}()
		clk := c.clock
		if clk == nil {
			clk = sys.NewRealClock()
		}
		for {
			reqSeq := c.unknownRefreshReqSeq.Load()
			minWanted := c.unknownRefreshWantedVersion.Load()
			if minWanted == 0 || baseCtx.Err() != nil {
				return
			}
			targetVer := minWanted - 1
			if tbl := c.table.Load(); tbl == nil || tbl.Version <= targetVer {
				refreshCtx, cancel := withClockTimeout(baseCtx, clk, unknownRefreshTimeout)
				_, _ = c.refreshAfter(refreshCtx, targetVer)
				cancel()
			}
			if baseCtx.Err() != nil {
				return
			}
			needsAnother := func() bool {
				curWanted := c.unknownRefreshWantedVersion.Load()
				if curWanted > minWanted {
					return true
				}
				curTbl := c.table.Load()
				stillStale := curTbl == nil || curTbl.Version < curWanted
				return stillStale && c.unknownRefreshReqSeq.Load() > reqSeq
			}
			if needsAnother() {
				continue
			}
			holding = false
			c.unknownRefresh.Store(false)
			if needsAnother() && c.unknownRefresh.CompareAndSwap(false, true) {
				holding = true
				continue
			}
			return
		}
	}()
}

func (c *Client) fetchTable(ctx context.Context) (*Table, error) {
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
		if refreshErr == nil && tbl != nil {
			c.maybeSetLeaderAddr(c.coord.LeaderAddr(), tbl)
			c.storeTableIfNewer(tbl)
			return c.table.Load(), nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if cached := c.coord.Table(); cached != nil && (refreshErr == nil || cached.Version > 0 || len(cached.Shards) > 0) {
			c.maybeSetLeaderAddr(c.coord.LeaderAddr(), cached)
			c.storeTableIfNewer(cached)
			return c.table.Load(), nil
		}
		if refreshErr != nil {
			return nil, refreshErr
		}
		return nil, errors.New("cluster: coordinator returned nil table")
	}

	reqBytes := EncodeGetTableReq(GetTableReq{KnownVersion: c.currentTableVersion()})

	tried := make(map[string]bool)
	var (
		lastErr  error
		emptyTbl *Table
		sawStale bool
	)
	tryAddrs := func(addrs []string) (*Table, bool, error) {
		for _, addr := range addrs {
			if addr == "" || tried[addr] {
				continue
			}
			tried[addr] = true
			if err := ctx.Err(); err != nil {
				return nil, false, err
			}
			candCtx, candCancel := withClockTimeout(ctx, c.clock, defaultRefreshCandidateTimeout)
			respID, respBytes, err := c.transport.CallBulk(candCtx, addr, MsgGetTableReq, reqBytes)
			candCancel()
			if err != nil {
				lastErr = err
				continue
			}
			if respID != MsgGetTableResp {
				lastErr = fmt.Errorf("%w: unexpected get-table response id %d", ErrInvalidMessage, respID)
				continue
			}
			tbl, leaderAddr, err := DecodeGetTableResp(respBytes)
			if err != nil {
				lastErr = err
				continue
			}
			c.maybeSetLeaderAddr(leaderAddr, tbl)
			if tbl != nil {
				if tbl.Version == 0 && len(tbl.Shards) == 0 {
					if emptyTbl == nil {
						emptyTbl = tbl
					}
					continue
				}
				if tbl.Version < c.currentTableVersion() {
					sawStale = true
					continue
				}
				c.storeTableIfNewer(tbl)
				return c.table.Load(), true, nil
			}
		}
		return nil, false, nil
	}

	if tbl, ok, err := tryAddrs(c.candidateAddrs(ctx, false)); err != nil {
		return nil, err
	} else if ok {
		return tbl, nil
	}

	if c.seedRes.hasDynamicSeeds() && ctx.Err() == nil {
		if tbl, ok, err := tryAddrs(c.seedRes.resolve(ctx, true)); err != nil {
			return nil, err
		} else if ok {
			return tbl, nil
		}
	}

	if sawStale {
		return c.table.Load(), nil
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
		if cur != nil {
			if tbl.Version < cur.Version {
				return
			}
			if tbl.Version == cur.Version {
				if cur.Version > 0 {
					return
				}
				// Do not overwrite a populated V0 table with an empty V0 table.
				if len(tbl.Shards) == 0 && len(cur.Shards) > 0 {
					return
				}
			}
		}
		if c.table.CompareAndSwap(cur, tbl) {
			c.notifyTableUpdate()
			return
		}
	}
}

func (c *Client) tableChangedCh() <-chan struct{} {
	c.tableNotifyMu.Lock()
	if c.tableNotifyCh == nil {
		c.tableNotifyCh = make(chan struct{})
	}
	ch := c.tableNotifyCh
	c.tableNotifyMu.Unlock()
	return ch
}

func (c *Client) notifyTableUpdate() {
	c.tableNotifyMu.Lock()
	if c.tableNotifyCh != nil {
		close(c.tableNotifyCh)
		c.tableNotifyCh = nil
	}
	c.tableNotifyMu.Unlock()
}

// shardPrimarySuperseded reports whether latest has moved shard away from the
// primary/term/address targeted by an in-flight RPC attempt. ISR-only epoch
// bumps that preserve Primary, Term, and address return false so healthy
// primaries are never aborted prematurely.
func (c *Client) shardPrimarySuperseded(latest *Table, shard ShardRow, targetAddr string) bool {
	if latest == nil {
		return false
	}
	next, ok := latest.Shard(shard.ShardID)
	if !ok {
		return true
	}
	if next.Term > shard.Term {
		return true
	}
	if shard.Primary != "" && next.Primary != shard.Primary {
		return true
	}
	if next.Primary != "" && c.resolveNodeAddr(latest, next.Primary) != targetAddr {
		return true
	}
	return false
}

// watchSlowAttemptFailover arms a grace-period timer so fast healthy RPCs incur
// zero goroutine or mutex overhead. If an attempt remains blocked past the
// grace period (e.g. a frozen/blackholed primary), it checks for primary
// failover, triggers a singleflight background table refresh, and cancels
// callCtx with ErrNotPrimary as soon as the shard's primary/term changes.
func (c *Client) watchSlowAttemptFailover(
	callCtx context.Context,
	cancelFailover context.CancelCauseFunc,
	tableVer uint64,
	shard ShardRow,
	targetAddr string,
	usedHint bool,
	perAttemptTimeout time.Duration,
) func() {
	grace := min(defaultSlowCallFailoverGrace, perAttemptTimeout/4)
	if grace <= 0 {
		return func() {
			cancelFailover(nil)
		}
	}
	var (
		mu      sync.Mutex
		stopped bool
		doneCh  chan struct{}
	)
	timer := time.AfterFunc(grace, func() {
		mu.Lock()
		if stopped || callCtx.Err() != nil {
			mu.Unlock()
			return
		}
		ch := make(chan struct{})
		doneCh = ch
		mu.Unlock()
		defer close(ch)
		c.runSlowAttemptFailoverWatch(callCtx, cancelFailover, tableVer, shard, targetAddr, usedHint, perAttemptTimeout)
	})
	return func() {
		cancelFailover(nil)
		if timer.Stop() {
			return
		}
		mu.Lock()
		stopped = true
		ch := doneCh
		mu.Unlock()
		if ch != nil {
			<-ch
		}
	}
}

func (c *Client) runSlowAttemptFailoverWatch(
	callCtx context.Context,
	cancelFailover context.CancelCauseFunc,
	tableVer uint64,
	shard ShardRow,
	targetAddr string,
	usedHint bool,
	perAttemptTimeout time.Duration,
) {
	refreshInterval := min(defaultSlowCallRefreshInterval, max(perAttemptTimeout/4, 25*time.Millisecond))
	refreshCooldown := min(refreshInterval/2, 100*time.Millisecond)
	check := func() bool {
		latest := c.table.Load()
		if latest == nil || latest.Version <= tableVer {
			return false
		}
		if usedHint {
			next, ok := latest.Shard(shard.ShardID)
			if !ok {
				cancelFailover(ErrNotPrimary)
				return true
			}
			if next.Primary != "" {
				if c.resolveNodeAddr(latest, next.Primary) == targetAddr {
					// The refreshed table confirmed targetAddr as the new
					// primary; re-baseline so only a subsequent failover away
					// from next cancels this healthy in-flight attempt.
					shard = next
					tableVer = latest.Version
					usedHint = false
					return false
				}
				cancelFailover(ErrNotPrimary)
				return true
			}
			return false
		}
		if c.shardPrimarySuperseded(latest, shard, targetAddr) {
			cancelFailover(ErrNotPrimary)
			return true
		}
		return false
	}
	triggerRefresh := func() {
		if c.clock != nil && refreshCooldown > 0 {
			nowVal := c.clock.MonoNow().Nanoseconds() + 1
			for {
				prev := c.slowWatchRefreshMono.Load()
				if prev > 0 && time.Duration(nowVal-prev) < refreshCooldown {
					return
				}
				if c.slowWatchRefreshMono.CompareAndSwap(prev, nowVal) {
					break
				}
			}
		}
		curVer := tableVer
		if latest := c.table.Load(); latest != nil && latest.Version > curVer {
			curVer = latest.Version
		}
		c.refreshAfterUnknown(curVer)
	}
	if check() {
		return
	}
	triggerRefresh()

	ticker := time.NewTicker(refreshInterval)
	defer ticker.Stop()

	for {
		tableCh := c.tableChangedCh()
		if check() {
			return
		}
		select {
		case <-callCtx.Done():
			return
		case <-tableCh:
			if check() {
				return
			}
		case <-ticker.C:
			if check() {
				return
			}
			triggerRefresh()
		}
	}
}

func (c *Client) currentTableVersion() uint64 {
	if cur := c.table.Load(); cur != nil {
		return cur.Version
	}
	return 0
}

func (c *Client) maybeSetLeaderAddr(leaderAddr string, tbl *Table) {
	if leaderAddr == "" {
		return
	}
	c.leaderMu.Lock()
	defer c.leaderMu.Unlock()
	if tbl != nil {
		curVer := c.currentTableVersion()
		if tbl.Version < curVer || tbl.Version < c.leaderVersion {
			return
		}
		c.leaderAddr = leaderAddr
		c.leaderVersion = tbl.Version
		return
	}
	// Version-less nil-table reply (e.g. Watch timeout): only accept as a
	// bootstrap hint when no leader is known yet so a lagging voter cannot
	// overwrite a known newer leader.
	if c.leaderAddr == "" {
		c.leaderAddr = leaderAddr
	}
}

func (c *Client) setLeaderAddr(addr string) {
	if addr == "" {
		return
	}
	c.leaderMu.Lock()
	c.leaderAddr = addr
	if curVer := c.currentTableVersion(); curVer > c.leaderVersion {
		c.leaderVersion = curVer
	}
	c.leaderMu.Unlock()
}

func (c *Client) getLeaderAddr() string {
	c.leaderMu.RLock()
	addr := c.leaderAddr
	c.leaderMu.RUnlock()
	return addr
}

func (c *Client) candidateAddrs(ctx context.Context, forceSeeds bool) []string {
	var (
		coordLeader string
		voters      []string
		nonVoters   []string
	)
	if c.coord != nil {
		coordLeader = c.coord.LeaderAddr()
	}
	leader := c.getLeaderAddr()
	if tbl := c.table.Load(); tbl != nil {
		for _, n := range tbl.LiveNodes() {
			if n.Addr == "" {
				continue
			}
			if n.Voter {
				voters = append(voters, n.Addr)
			} else {
				nonVoters = append(nonVoters, n.Addr)
			}
		}
	}

	var resolvedSeeds []string
	hasKnownVoters := coordLeader != "" || leader != "" || len(voters) > 0
	if !forceSeeds && hasKnownVoters {
		resolvedSeeds = c.seedRes.cachedSeeds()
	} else {
		resolvedSeeds = c.seedRes.resolve(ctx, forceSeeds)
	}

	seen := make(map[string]bool, len(resolvedSeeds)+len(voters)+len(nonVoters)+2)
	out := make([]string, 0, len(resolvedSeeds)+len(voters)+len(nonVoters)+2)
	add := func(addr string) {
		if addr != "" && !seen[addr] {
			seen[addr] = true
			out = append(out, addr)
		}
	}
	add(coordLeader)
	if forceSeeds {
		for _, s := range resolvedSeeds {
			add(s)
		}
		add(leader)
		for _, v := range voters {
			add(v)
		}
		for _, nv := range nonVoters {
			add(nv)
		}
		return out
	}
	add(leader)
	for _, v := range voters {
		add(v)
	}
	for _, nv := range nonVoters {
		add(nv)
	}
	for _, s := range resolvedSeeds {
		add(s)
	}
	return out
}

func (c *Client) startBackgroundWatch() {
	watchCtx, cancel := context.WithCancel(context.Background())
	c.watchCancel = cancel
	c.watchWG.Add(1)
	go func() {
		defer c.watchWG.Done()
		c.runBackgroundWatch(watchCtx)
	}()
}

func (c *Client) runBackgroundWatch(watchCtx context.Context) {
	if c.coord != nil {
		c.runCoordinatorBackgroundWatch(watchCtx)
		return
	}

	backoff := c.watchRetryBackoff
	maxBackoff := max(c.watchRetryBackoff, maxClientWatchRetryBackoff)
	forceNextSeeds := false
	idleTimeouts := 0
	watchTimeout := min(c.watchTimeout, maxWatchTimeout)
	timeoutMS := max(watchTimeout.Milliseconds(), 1)
	callTimeout := watchTimeout + max(watchTimeout/2, 2*time.Second)

	for {
		if watchCtx.Err() != nil {
			return
		}
		curVer := c.currentTableVersion()
		reqBytes := EncodeWatchTableReq(WatchTableReq{
			AfterVersion: curVer,
			TimeoutMS:    timeoutMS,
		})

		forceThisRound := forceNextSeeds
		if !forceThisRound && c.seedRes.hasDynamicSeeds() &&
			(idleTimeouts >= 2 || (idleTimeouts >= 1 && c.seedRes.isExpired())) {
			forceThisRound = true
		}

		targets := c.watchTargets(watchCtx, forceThisRound)
		hadSuccess := false
		for _, addr := range targets {
			if watchCtx.Err() != nil {
				return
			}
			callStart := c.clock.MonoNow()
			callCtx, cancel := withClockTimeout(watchCtx, c.clock, callTimeout)
			respID, respBytes, err := c.transport.CallBulk(callCtx, addr, MsgWatchTableReq, reqBytes)
			cancel()
			if err != nil {
				if watchCtx.Err() != nil {
					return
				}
				continue
			}
			if respID != MsgWatchTableResp {
				continue
			}
			tbl, leaderAddr, decErr := DecodeWatchTableResp(respBytes)
			if decErr != nil {
				continue
			}
			c.maybeSetLeaderAddr(leaderAddr, tbl)
			if tbl != nil {
				if tbl.Version <= curVer {
					// Stale or non-advancing table from a lagging node: try
					// remaining targets instead of treating as a clean watch.
					continue
				}
				c.storeTableIfNewer(tbl)
				hadSuccess = true
				forceNextSeeds = false
				idleTimeouts = 0
				backoff = c.watchRetryBackoff
				break
			}
			// tbl == nil: only treat as a genuine clean long-poll timeout if the
			// call actually waited at least half of watchTimeout; fast nil
			// replies fall through to backoff so a misbehaving peer cannot spin.
			if c.clock.MonoNow()-callStart >= watchTimeout/2 {
				hadSuccess = true
				forceNextSeeds = false
				backoff = c.watchRetryBackoff
				if forceThisRound {
					idleTimeouts = 0
				} else {
					idleTimeouts++
				}
				break
			}
		}

		if !hadSuccess {
			if watchCtx.Err() != nil {
				return
			}
			if c.seedRes.hasDynamicSeeds() {
				forceNextSeeds = true
			}
			if sleepClock(watchCtx, c.clock, backoff) != nil {
				return
			}
			backoff = min(backoff*2, maxBackoff)
		}
	}
}

func (c *Client) runCoordinatorBackgroundWatch(watchCtx context.Context) {
	backoff := c.watchRetryBackoff
	maxBackoff := max(c.watchRetryBackoff, maxClientWatchRetryBackoff)
	for {
		if watchCtx.Err() != nil {
			return
		}
		curVer := c.currentTableVersion()
		tbl, err := c.coord.Watch(watchCtx, curVer)
		if watchCtx.Err() != nil {
			return
		}
		if err != nil {
			if sleepClock(watchCtx, c.clock, backoff) != nil {
				return
			}
			backoff = min(backoff*2, maxBackoff)
			continue
		}
		backoff = c.watchRetryBackoff
		c.maybeSetLeaderAddr(c.coord.LeaderAddr(), tbl)
		if tbl != nil && tbl.Version > curVer {
			c.storeTableIfNewer(tbl)
			continue
		}
		if tbl != nil {
			c.storeTableIfNewer(tbl)
		}
		// Guard against a mock coordinator returning immediately without
		// advancing the table version.
		if sleepClock(watchCtx, c.clock, c.watchRetryBackoff) != nil {
			return
		}
	}
}

func (c *Client) watchTargets(ctx context.Context, forceSeeds bool) []string {
	var (
		voters    []string
		nonVoters []string
	)
	if tbl := c.table.Load(); tbl != nil {
		for _, n := range tbl.LiveNodes() {
			if n.Addr == "" {
				continue
			}
			if n.Voter {
				if !slices.Contains(voters, n.Addr) {
					voters = append(voters, n.Addr)
				}
			} else {
				if !slices.Contains(nonVoters, n.Addr) {
					nonVoters = append(nonVoters, n.Addr)
				}
			}
		}
	}

	var resolvedSeeds []string
	if !forceSeeds && len(voters) > 0 {
		resolvedSeeds = c.seedRes.cachedSeeds()
	} else {
		resolvedSeeds = c.seedRes.resolve(ctx, forceSeeds)
	}
	idx := c.watchIdx.Add(1) - 1

	voters = rotateStrings(voters, idx)
	if forceSeeds {
		resolvedSeeds = rotateStrings(resolvedSeeds, idx)
	} else if len(voters) == 0 {
		nonVoters = rotateStrings(nonVoters, idx)
		if len(nonVoters) == 0 {
			resolvedSeeds = rotateStrings(resolvedSeeds, idx)
		}
	}

	seen := make(map[string]bool, len(voters)+len(nonVoters)+len(resolvedSeeds))
	out := make([]string, 0, len(voters)+len(nonVoters)+len(resolvedSeeds))
	add := func(addr string) {
		if addr != "" && !seen[addr] {
			seen[addr] = true
			out = append(out, addr)
		}
	}

	if forceSeeds {
		for _, s := range resolvedSeeds {
			add(s)
		}
		for _, v := range voters {
			add(v)
		}
		for _, nv := range nonVoters {
			add(nv)
		}
		return out
	}

	for _, v := range voters {
		add(v)
	}
	for _, nv := range nonVoters {
		add(nv)
	}
	for _, s := range resolvedSeeds {
		add(s)
	}
	return out
}

func rotateStrings(in []string, offset uint64) []string {
	if len(in) <= 1 {
		return in
	}
	start := int(offset % uint64(len(in)))
	if start == 0 {
		return in
	}
	out := make([]string, 0, len(in))
	out = append(out, in[start:]...)
	out = append(out, in[:start]...)
	return out
}

func (c *Client) resolveNodeAddr(tbl *Table, nodeID string) string {
	if addr := tbl.nodeAddr(nodeID); addr != "" {
		return addr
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
		recordClientRetry(ctx, msgID, "bulk_fallback")
		return c.transport.CallBulk(ctx, addr, msgID, payload)
	}
	return respID, respBytes, err
}

func isFatalTransportError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, tcp.ErrOverloaded) {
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
	if errors.Is(err, engine.ErrMutationOutcomeUnknown) || errors.Is(err, stqueue.ErrMutationOutcomeUnknown) {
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
	var pme *PartitionMovedError
	if errors.As(err, &pme) {
		return true, pme.PrimaryAddr, pme.PrimaryAddr != ""
	}
	if errors.Is(err, ErrPartitionMoved) ||
		errors.Is(err, ErrPartFrozen) ||
		errors.Is(err, ErrPartStaleEpoch) ||
		errors.Is(err, ErrPartFutureEpoch) ||
		errors.Is(err, ErrPartReclaimed) ||
		errors.Is(err, ErrPartNotFound) {
		return true, "", false
	}
	if errors.Is(err, engine.ErrFenced) ||
		errors.Is(err, engine.ErrEngineClosed) ||
		errors.Is(err, stqueue.ErrFenced) ||
		errors.Is(err, stqueue.ErrClosed) ||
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
	return c.routeAndCallWithAttemptTimeout(ctx, route, msgID, buildPayload, forceBulk, idempotent, nil, decodeErr)
}

func (c *Client) routeAndCallWithAttemptTimeout(
	ctx context.Context,
	route func(tbl *Table) (ShardRow, bool),
	msgID uint8,
	buildPayload func(dst []byte, hdr ClientHeader) ([]byte, error),
	forceBulk bool,
	idempotent bool,
	attemptTimeoutFn func() time.Duration,
	decodeErr func(respBytes []byte) (wireErr error, decodeFailure error),
) ([]byte, error) {
	attribution := attributionFromContext(ctx)
	backoff := c.retryBackoff
	frozenBackoff := min(c.retryBackoff, maxClientFrozenRetryBackoff)
	if frozenBackoff <= 0 {
		frozenBackoff = defaultClientFrozenRetryBackoff
	}
	var (
		hintAddr          string
		lastAddr          string
		lastErr           error
		unknownErr        error
		frozenStarted     bool
		frozenDeadline    time.Duration
		lastFrozenSkipVer uint64
	)
	recordUnknown := func(err error) {
		if unknownErr == nil && (errors.Is(err, engine.ErrMutationOutcomeUnknown) || errors.Is(err, stqueue.ErrMutationOutcomeUnknown)) {
			unknownErr = err
		}
	}
	wrapUnknown := func(err error) error {
		if unknownErr == nil {
			return err
		}
		if err == nil {
			return unknownErr
		}
		if errors.Is(err, engine.ErrMutationOutcomeUnknown) || errors.Is(err, stqueue.ErrMutationOutcomeUnknown) {
			return err
		}
		return fmt.Errorf("%w: %w", unknownErr, err)
	}
	shardLimits := queueShardLimitsFromContext(ctx)

	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, wrapUnknown(err)
		}

		tbl, err := c.ensureTable(ctx)
		if err != nil {
			lastErr = err
			if attempt < c.maxRetries {
				recordClientRetry(ctx, msgID, "transport")
				if sleepErr := sleepClock(ctx, c.clock, backoff); sleepErr != nil {
					return nil, wrapUnknown(sleepErr)
				}
				backoff = min(backoff*2, maxClientRetryBackoff)
			}
			continue
		}

		shard, ok := route(tbl)
		if !ok {
			tbl, err = c.refreshAfter(ctx, tbl.Version)
			if err != nil {
				lastErr = err
				if attempt < c.maxRetries {
					recordClientRetry(ctx, msgID, "transport")
					if sleepErr := sleepClock(ctx, c.clock, backoff); sleepErr != nil {
						return nil, wrapUnknown(sleepErr)
					}
					backoff = min(backoff*2, maxClientRetryBackoff)
				}
				continue
			}
			shard, ok = route(tbl)
			if !ok {
				return nil, wrapUnknown(ErrWrongShard)
			}
		}

		targetAddr := ""
		if shard.Primary != "" {
			targetAddr = c.resolveNodeAddr(tbl, shard.Primary)
		}
		usedHint := false
		if hintAddr != "" && hintAddr != lastAddr && (targetAddr == "" || targetAddr == lastAddr) {
			targetAddr = hintAddr
			usedHint = true
		}
		hintAddr = ""
		if targetAddr == "" {
			lastErr = &NotPrimaryError{ShardID: shard.ShardID, TableVersion: tbl.Version, Reason: "no primary assigned"}
			_, _ = c.refreshAfter(ctx, tbl.Version)
			if attempt < c.maxRetries {
				recordClientRetry(ctx, msgID, "not_primary")
				if sleepErr := sleepClock(ctx, c.clock, backoff); sleepErr != nil {
					return nil, wrapUnknown(sleepErr)
				}
				backoff = min(backoff*2, maxClientRetryBackoff)
			}
			continue
		}

		hdr := ClientHeader{
			Attribution:  attribution,
			ShardID:      shard.ShardID,
			Epoch:        shard.Epoch,
			TableVersion: tbl.Version,
		}

		var (
			respID       uint8
			respBytes    []byte
			rpcErr       error
			attemptCause error
			setupErr     error
			rerouteShard bool
		)
		func() {
			if shardLimits != nil {
				release, acqErr := shardLimits.acquire(ctx, shard.ShardID)
				if acqErr != nil {
					setupErr = acqErr
					return
				}
				defer release()
				// If a sibling refreshed the table while we waited for a slot,
				// release the slot and re-route against the newer table so we
				// never hold a stale shard's slot or send a stale-epoch RPC.
				if latest := c.table.Load(); latest != nil && latest.Version > tbl.Version {
					rerouteShard = true
					return
				}
			}

			bp := acquireBinBuf(256)
			payload, buildErr := buildPayload((*bp)[:0], hdr)
			if buildErr != nil {
				releaseBinBuf(bp)
				setupErr = buildErr
				return
			}
			defer func() {
				*bp = payload[:0]
				releaseBinBuf(bp)
			}()

			lastAddr = targetAddr
			callBulk := forceBulk
			if !callBulk && msgID == MsgCreateRun && len(payload) > MaxSmallFrameBytes/2 {
				// CreateRunResp echoes the created state with initialized metadata
				// and stack entries; route requests above half MaxSmallFrameBytes
				// over the bulk lane so the response never overflows the control
				// lane post-commit.
				callBulk = true
			}

			callCtx := ctx
			var cancelAttempt context.CancelFunc
			var cancelFailover context.CancelCauseFunc
			var perAttemptTimeout time.Duration
			if attemptTimeoutFn != nil {
				perAttemptTimeout = attemptTimeoutFn()
			} else if idempotent {
				if msgID != MsgQueueClaimWork && c.maxRetries > 1 {
					perAttemptTimeout = defaultIdempotentAttemptTimeout
				}
			} else {
				perAttemptTimeout = c.nonIdempotentAttemptTimeout
				if perAttemptTimeout <= 0 {
					perAttemptTimeout = defaultNonIdempotentAttemptTimeout
				}
			}
			if perAttemptTimeout > 0 {
				callCtx, cancelAttempt = context.WithTimeout(ctx, perAttemptTimeout)
				defer cancelAttempt()
			}
			if perAttemptTimeout > 0 && msgID != MsgQueueClaimWork && attemptTimeoutFn == nil {
				callCtx, cancelFailover = context.WithCancelCause(callCtx)
				stopWatch := c.watchSlowAttemptFailover(callCtx, cancelFailover, tbl.Version, shard, targetAddr, usedHint, perAttemptTimeout)
				defer stopWatch()
			}
			respID, respBytes, rpcErr = c.callNode(callCtx, targetAddr, msgID, payload, callBulk, idempotent)
			if (cancelAttempt != nil || cancelFailover != nil) && callCtx.Err() != nil && ctx.Err() == nil {
				attemptCause = context.Cause(callCtx)
			}
		}()
		if rerouteShard {
			attempt--
			continue
		}
		if setupErr != nil {
			return nil, wrapUnknown(setupErr)
		}
		if rpcErr != nil {
			recordUnknown(rpcErr)
			if ctx.Err() != nil {
				if !idempotent && !isPreSendDialError(rpcErr) && !errors.Is(rpcErr, tcp.ErrOverloaded) {
					c.refreshAfterUnknown(tbl.Version)
					causeErr := rpcErr
					if !errors.Is(causeErr, ctx.Err()) {
						causeErr = fmt.Errorf("%w: %w", ctx.Err(), rpcErr)
					}
					if !errors.Is(causeErr, engine.ErrMutationOutcomeUnknown) {
						return nil, fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, causeErr)
					}
					return nil, causeErr
				}
				if errors.Is(ctx.Err(), context.DeadlineExceeded) && !errors.Is(rpcErr, tcp.ErrOverloaded) {
					c.refreshAfterUnknown(tbl.Version)
				}
				return nil, wrapUnknown(ctx.Err())
			}
			// Non-idempotent mutations (e.g. Create, IncrementMetadataSize,
			// ClaimFinalization, Inbox writes, QueueEnqueue, etc.) may only
			// retry on errors guaranteed to occur before handler execution
			// (pre-send dial failures or server-side overload rejection); never
			// retry on ambiguous post-send transport errors (including
			// tcp.ErrClosed, tcp.ErrFrameTooLarge on response, or RemoteError)
			// where the server may have already committed the mutation.
			if !idempotent && !isPreSendDialError(rpcErr) && !errors.Is(rpcErr, tcp.ErrOverloaded) {
				c.refreshAfterUnknown(tbl.Version)
				causeErr := rpcErr
				if attemptCause != nil {
					if errors.Is(rpcErr, context.Canceled) || errors.Is(rpcErr, context.DeadlineExceeded) {
						causeErr = attemptCause
					} else if !errors.Is(causeErr, attemptCause) {
						causeErr = fmt.Errorf("%w: %w", attemptCause, rpcErr)
					}
				}
				if !errors.Is(causeErr, engine.ErrMutationOutcomeUnknown) {
					return nil, fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, causeErr)
				}
				return nil, causeErr
			}
			if isFatalTransportError(rpcErr) {
				return nil, wrapUnknown(rpcErr)
			}
			if attemptCause != nil && (errors.Is(attemptCause, context.DeadlineExceeded) || errors.Is(attemptCause, ErrNotPrimary)) {
				rpcErr = attemptCause
			}
			lastErr = rpcErr
			if !errors.Is(rpcErr, tcp.ErrOverloaded) {
				if _, refErr := c.refreshAfter(ctx, tbl.Version); refErr != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
					c.refreshAfterUnknown(tbl.Version)
				}
			}
			if attempt < c.maxRetries {
				recordClientRetry(ctx, msgID, "transport")
				if sleepErr := sleepClock(ctx, c.clock, backoff); sleepErr != nil {
					return nil, wrapUnknown(sleepErr)
				}
				backoff = min(backoff*2, maxClientRetryBackoff)
			}
			continue
		}
		if respID != msgID {
			return nil, wrapUnknown(fmt.Errorf("%w: unexpected client response msgID %d (want %d)", ErrInvalidMessage, respID, msgID))
		}

		wireErr, decErr := decodeErr(respBytes)
		if decErr != nil {
			return nil, wrapUnknown(decErr)
		}
		if wireErr == nil {
			return respBytes, nil
		}

		recordUnknown(wireErr)
		retryable, hint, immediate := isRetryableClientError(wireErr)
		if !idempotent && (errors.Is(wireErr, engine.ErrMutationOutcomeUnknown) || errors.Is(wireErr, stqueue.ErrMutationOutcomeUnknown) || errors.Is(wireErr, ErrPeerUnavailable)) {
			c.refreshAfterUnknown(tbl.Version)
			retryable = false
		}
		if !retryable {
			return respBytes, nil
		}

		lastErr = wireErr
		hintAddr = hint
		isFrozenWait := errors.Is(wireErr, ErrPartFrozen) || errors.Is(wireErr, ErrPartFutureEpoch)
		var refreshedTbl *Table
		if isFrozenWait {
			refreshedTbl, _ = c.refreshAfterFrozen(ctx, tbl.Version)
		} else {
			refreshedTbl, _ = c.refreshAfter(ctx, tbl.Version)
		}

		// ErrPartFrozen indicates a live partition migration freeze window;
		// wait within the dedicated frozen budget without consuming maxRetries
		// and redirect immediately once a newer table moves the partition.
		// ErrPartFutureEpoch is the end of the same window.  the new owner is
		// published but not active yet, and no group accepts the request.
		if isFrozenWait {
			nowMono := c.clock.MonoNow()
			if !frozenStarted {
				frozenStarted = true
				frozenDeadline = nowMono + c.frozenRetryBudget
			}
			rem := frozenDeadline - nowMono
			if rem <= 0 {
				return nil, wrapUnknown(lastErr)
			}
			recordClientRetry(ctx, msgID, "partition_frozen")
			if refreshedTbl != nil && refreshedTbl.Version > tbl.Version && refreshedTbl.Version > lastFrozenSkipVer {
				if nextShard, ok := route(refreshedTbl); ok {
					nextAddr := ""
					if nextShard.Primary != "" {
						nextAddr = c.resolveNodeAddr(refreshedTbl, nextShard.Primary)
					}
					if nextShard.ShardID != shard.ShardID || (nextAddr != "" && nextAddr != lastAddr) {
						lastFrozenSkipVer = refreshedTbl.Version
						attempt--
						continue
					}
				}
			}
			sleepDur := min(jitteredKVRetryBackoff(c.clock, frozenBackoff), rem)
			if sleepErr := sleepClock(ctx, c.clock, sleepDur); sleepErr != nil {
				return nil, wrapUnknown(sleepErr)
			}
			frozenBackoff = min(frozenBackoff*2, maxClientFrozenRetryBackoff)
			attempt--
			continue
		}

		if attempt < c.maxRetries {
			reason := "transport"
			switch {
			case errors.Is(wireErr, ErrWrongShard):
				reason = "wrong_shard"
			case errors.Is(wireErr, ErrPartitionMoved),
				errors.Is(wireErr, ErrPartReclaimed),
				errors.Is(wireErr, ErrPartNotFound):
				reason = "partition_moved"
			case errors.Is(wireErr, ErrPartStaleEpoch):
				reason = "partition_epoch"
			case errors.Is(wireErr, ErrNotPrimary),
				errors.Is(wireErr, engine.ErrFenced),
				errors.Is(wireErr, engine.ErrEngineClosed),
				errors.Is(wireErr, ErrReplicaClosed):
				reason = "not_primary"
			}
			recordClientRetry(ctx, msgID, reason)
			// Immediately follow a fresh routing hint to a different node without
			// sleeping so planned leadership transfers complete with sub-ms retry.
			if immediate && hintAddr != "" && hintAddr != lastAddr {
				continue
			}
			if sleepErr := sleepClock(ctx, c.clock, backoff); sleepErr != nil {
				return nil, wrapUnknown(sleepErr)
			}
			backoff = min(backoff*2, maxClientRetryBackoff)
		}
	}

	if lastErr != nil {
		return nil, wrapUnknown(lastErr)
	}
	return nil, wrapUnknown(ErrNotPrimary)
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

// Close stops any background table watch and background refresh goroutines and
// waits for them to exit. Close is idempotent and leaves the transport and
// coordinator open for their owner to close.
func (c *Client) Close() error {
	c.bgMu.Lock()
	c.closed = true
	cancelBg := c.bgCancel
	c.bgMu.Unlock()
	if cancelBg != nil {
		cancelBg()
	}
	c.watchOnce.Do(func() {
		if c.watchCancel != nil {
			c.watchCancel()
		}
	})
	c.watchWG.Wait()
	c.bgWG.Wait()
	return nil
}

// --- Record operations ---

// CreateRecord creates a new record (ReplaceIfExists == false) or atomically
// replaces an existing record snapshot (ReplaceIfExists == true).
//
// When ReplaceIfExists is false and req.Keys.GlobalKey is non-nil on a cluster
// with IdemShards[], CreateRecord runs the 2-step global TTL key claim with
// phantom-key recovery before routing to the owning record shard. When
// ReplaceIfExists is true, CreateRecord claims the global key for req.ID,
// returns ErrTombstoned when the key belongs to a deleted run, and installs
// the full record snapshot over the bulk lane.
func (c *Client) CreateRecord(ctx context.Context, req record.CreateRecordReq) (record.RecordSections, error) {
	if req.ID == (ulid.ULID{}) {
		req.ID = req.Meta.ID
	}
	req.Meta.ID = req.ID

	tbl, err := c.ensureTable(ctx)
	if err != nil {
		return record.RecordSections{}, err
	}

	hasGlobalKey := req.Keys.GlobalKey != nil && req.Keys.GlobalKey.Key != ""
	if hasGlobalKey && len(tbl.IdemShardIDs) == 0 {
		return record.RecordSections{}, fmt.Errorf("%w: %w", ErrNoIdemShards, statestore.ErrInvalidArg)
	}

	if req.ReplaceIfExists {
		if hasGlobalKey {
			ns := req.Keys.GlobalKey.Namespace
			gk := req.Keys.GlobalKey.Key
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
						RunID:     req.ID,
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
				return record.RecordSections{}, err
			}
			if claimErr := DecodeWireError(claimResp.Err); claimErr != nil {
				return record.RecordSections{}, claimErr
			}
			// a Migrate onto a tombstoned key brings a deleted run back.  a key
			// that another live run owns stays with that run, and deleting the
			// migrated run does not tombstone it.
			if claimResp.Status == IdemClaimTombstone {
				return record.RecordSections{TombstoneID: claimResp.RunID}, statestore.ErrTombstoned
			}
		}

		var outErr error
		_, err := c.routeAndCall(
			ctx,
			c.routeRunFunc(req.ID),
			MsgMigrateRun,
			func(dst []byte, hdr ClientHeader) ([]byte, error) {
				return appendCreateRunReq(dst, CreateRunReq{
					Header: hdr,
					Req:    req,
				}), nil
			},
			true,
			func(b []byte) (error, error) {
				outErr = DecodeErrorResp(b)
				return outErr, nil
			},
		)
		if err != nil {
			return record.RecordSections{}, err
		}
		return record.RecordSections{}, outErr
	}

	forceBulk := false
	if hasGlobalKey {
		ns := req.Keys.GlobalKey.Namespace
		gk := req.Keys.GlobalKey.Key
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
					RunID:     req.ID,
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
			return record.RecordSections{}, err
		}
		if claimErr := DecodeWireError(claimResp.Err); claimErr != nil {
			return record.RecordSections{}, claimErr
		}

		switch claimResp.Status {
		case IdemClaimTombstone:
			return record.RecordSections{TombstoneID: claimResp.RunID}, statestore.ErrTombstoned
		case IdemClaimExists:
			// Switch target ID to the previously claimed ID and proceed to
			// RunShard CreateRecord so phantom claims are recovered and
			// live/deleted records return their authoritative ErrAlreadyExists
			// or ErrTombstoned response. Use the bulk lane because the
			// existing record's metadata may exceed MaxSmallFrameBytes.
			req.ID = claimResp.RunID
			req.Meta.ID = claimResp.RunID
			forceBulk = true
		case IdemClaimCreated:
			// Claim acquired for req.ID; proceed to RunShard CreateRecord.
		}
	}

	var resp CreateRunResp
	_, err = c.routeAndCallWithPolicy(
		ctx,
		c.routeRunFunc(req.ID),
		MsgCreateRun,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendCreateRunReq(dst, CreateRunReq{
				Header: hdr,
				Req:    req,
			}), nil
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
		return record.RecordSections{}, err
	}
	return resp.Sections, DecodeWireError(resp.Err)
}

// RecordExists checks whether a live record exists for id.
func (c *Client) RecordExists(ctx context.Context, id ulid.ULID) (bool, error) {
	var (
		out    bool
		outErr error
	)
	_, err := c.routeAndCall(
		ctx,
		c.routeRunFunc(id),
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

// LoadSections fetches the sections selected by mask alongside the shard's
// observed RunLSN in a single round trip.
func (c *Client) LoadSections(ctx context.Context, id ulid.ULID, mask record.SectionMask) (record.RecordSections, error) {
	forceBulk := mask&(record.SectionEvents|record.SectionItems|record.SectionItemInputs|record.SectionSubRecords|record.SectionSubRecordsMeta) != 0
	var (
		out    record.RecordSections
		outErr error
	)
	_, err := c.routeAndCall(
		ctx,
		c.routeRunFunc(id),
		MsgLoadExecutionState,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendLoadSectionsReq(dst, LoadSectionsReq{
				Header: hdr,
				ID:     id,
				Mask:   mask,
			}), nil
		},
		forceBulk,
		func(b []byte) (error, error) {
			out, outErr = DecodeLoadSectionsResp(b)
			return outErr, nil
		},
	)
	if err != nil {
		return record.RecordSections{}, err
	}
	return out, outErr
}

// LoadItemsByID loads the requested subset of items for id.
func (c *Client) LoadItemsByID(ctx context.Context, id ulid.ULID, itemIDs []string) (map[string][]byte, error) {
	var (
		out    map[string][]byte
		outErr error
	)
	_, err := c.routeAndCall(
		ctx,
		c.routeRunFunc(id),
		MsgLoadStepsWithIDs,
		func(_ []byte, hdr ClientHeader) ([]byte, error) {
			return EncodeLoadStepsWithIDsReq(LoadStepsWithIDsReq{
				Header:  hdr,
				ID:      id,
				ItemIDs: itemIDs,
			}), nil
		},
		true,
		func(b []byte) (error, error) {
			out, outErr = DecodeByteMapResp(b)
			return outErr, nil
		},
	)
	if err != nil {
		return nil, err
	}
	return out, outErr
}

// AppendItem persists an item for req.ID. Payloads exceeding MaxSmallFrameBytes
// automatically travel over CallBulk.
func (c *Client) AppendItem(ctx context.Context, req record.AppendItemReq) (record.AppendItemResult, error) {
	forceBulk := len(req.Data) > MaxSmallFrameBytes
	var (
		out    bool
		outErr error
	)
	_, err := c.routeAndCall(
		ctx,
		c.routeRunFunc(req.ID),
		MsgSaveStep,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendSaveStepReq(dst, SaveStepReq{
				Header: hdr,
				Req:    req,
			}), nil
		},
		forceBulk,
		func(b []byte) (error, error) {
			out, outErr = DecodeBoolResp(b)
			return outErr, nil
		},
	)
	if err != nil {
		return record.AppendItemResult{}, err
	}
	return record.AppendItemResult{HasPending: out}, outErr
}

// SetPending replaces the pending item IDs for id.
func (c *Client) SetPending(ctx context.Context, id ulid.ULID, pending []string) error {
	var outErr error
	_, err := c.routeAndCall(
		ctx,
		c.routeRunFunc(id),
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

// UpdateRecordMeta applies a MetaPatch to id.
func (c *Client) UpdateRecordMeta(ctx context.Context, id ulid.ULID, patch record.MetaPatch) error {
	forceBulk := len(patch.Body) > MaxSmallFrameBytes
	var outErr error
	_, err := c.routeAndCall(
		ctx,
		c.routeRunFunc(id),
		MsgUpdateMetadata,
		func(_ []byte, hdr ClientHeader) ([]byte, error) {
			return EncodeUpdateMetadataReq(UpdateMetadataReq{
				Header: hdr,
				ID:     id,
				Patch:  patch,
			}), nil
		},
		forceBulk,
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

// IncrementMetaSize atomically increments the cumulative metadata size counter
// for id.
func (c *Client) IncrementMetaSize(ctx context.Context, id ulid.ULID, delta int64) error {
	var outErr error
	_, err := c.routeAndCallWithPolicy(
		ctx,
		c.routeRunFunc(id),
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

// DeleteRecord removes record state for req.ID and triggers asynchronous global
// key tombstone propagation when req.SkipOutbox is false.
func (c *Client) DeleteRecord(ctx context.Context, req record.DeleteRecordReq) error {
	var outErr error
	_, err := c.routeAndCall(
		ctx,
		c.routeRunFunc(req.ID),
		MsgDeleteRun,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendDeleteRunReq(dst, DeleteRunReq{
				Header: hdr,
				Req:    req,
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

// LookupKey queries the authoritative IdemShard (when configured) for ref to
// return any active TTL key entry or tombstone.
func (c *Client) LookupKey(ctx context.Context, ref record.GlobalKeyRef, _ *record.LocalKeyFallback) (record.TTLKeyResult, error) {
	if ref.Key == "" {
		return record.TTLKeyResult{Status: record.TTLKeyNotFound}, nil
	}
	tbl, err := c.ensureTable(ctx)
	if err != nil {
		return record.TTLKeyResult{}, err
	}
	if len(tbl.IdemShardIDs) == 0 {
		return record.TTLKeyResult{}, fmt.Errorf("%w: %w", ErrNoIdemShards, statestore.ErrInvalidArg)
	}

	var resp IdemClaimResp
	_, err = c.routeAndCall(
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
		return record.TTLKeyResult{}, err
	}
	if wErr := DecodeWireError(resp.Err); wErr != nil {
		return record.TTLKeyResult{}, wErr
	}
	switch resp.Status {
	case IdemClaimExists:
		return record.TTLKeyResult{Status: record.TTLKeyExists, Value: resp.RunID}, nil
	case IdemClaimTombstone:
		return record.TTLKeyResult{Status: record.TTLKeyTombstone, Value: resp.RunID}, nil
	default:
		return record.TTLKeyResult{Status: record.TTLKeyNotFound}, nil
	}
}

// --- SubRecord operations ---

func (c *Client) callSubRecordOp(ctx context.Context, req SubRecordOpReq, forceBulk bool) (SubRecordOpResp, error) {
	var resp SubRecordOpResp
	_, err := c.routeAndCall(
		ctx,
		c.routeRunFunc(req.ID),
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

// PutSubRecord persists a sub-record on the owning record shard under explicit caps.
func (c *Client) PutSubRecord(ctx context.Context, id ulid.ULID, req record.PutSubRecordReq) error {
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
func (c *Client) SetSubRecordStatus(ctx context.Context, id ulid.ULID, key string, status uint8, dropPayload bool) error {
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

// --- Mailbox operations ---

func (c *Client) callMailboxOp(ctx context.Context, req MailboxOpReq, forceBulk bool, idempotent bool) (MailboxOpResp, error) {
	var resp MailboxOpResp
	_, err := c.routeAndCallWithPolicy(
		ctx,
		c.routeRunFunc(req.ID),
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
func (c *Client) SaveMailboxItem(ctx context.Context, id ulid.ULID, req record.MailboxAppendReq) (*record.MailboxWake, error) {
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
func (c *Client) RecordMailboxWait(ctx context.Context, id ulid.ULID, wait record.MailboxWait) (*record.MailboxWake, error) {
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
func (c *Client) TimeoutMailboxWait(ctx context.Context, id ulid.ULID, mailbox string, waitID string, data []byte) (*record.MailboxWake, error) {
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
func (c *Client) CloseMailbox(ctx context.Context, id ulid.ULID, closing record.MailboxClose) (*record.MailboxWake, bool, error) {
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
func (c *Client) DeleteMailboxWait(ctx context.Context, id ulid.ULID, mailbox string, waitID string) error {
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

// --- Fencing Lease operations ---

// AcquireLease is a documented no-op retained for executor compatibility.
// Finalization is at-least-once and durable per-run claim leases
// (claimStore/auxSpill) were removed from the Run engine to eliminate off-heap
// memory bloat and WAL checkpoint complexity.
func (c *Client) AcquireLease(_ context.Context, _ ulid.ULID, _ record.Key128) (record.Lease, error) {
	return record.Lease{Acquired: true}, nil
}

// ReleaseLease is a documented no-op paired with AcquireLease.
func (c *Client) ReleaseLease(_ context.Context, _ ulid.ULID, _ record.Key128, _ uint64) error {
	return nil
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
	maxBackoff := max(c.retryBackoff, maxClientRetryBackoff)
	seenHints := make(map[string]bool)
	var (
		hintLeader   string
		hintRepeated bool
		lastErr      error
	)

	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		hadHint := hintLeader != ""
		var targets []string
		if hadHint {
			targets = append(targets, hintLeader)
			hintLeader = ""
		}
		forceSeeds := attempt > 0 && c.seedRes.hasDynamicSeeds() && (!hadHint || hintRepeated || attempt >= 2)
		hintRepeated = false
		for _, a := range c.candidateAddrs(ctx, forceSeeds) {
			if !slices.Contains(targets, a) {
				targets = append(targets, a)
			}
		}

		for _, addr := range targets {
			// Use the bulk lane so admin RPCs returning a full JSON routing
			// Table (such as MsgAdminAddEpoch and MsgAdminRemoveNode) never hit
			// the 256 KiB control-lane frame cap at large shard counts.
			respID, respBytes, rpcErr := c.transport.CallBulk(ctx, addr, msgID, payload)
			if rpcErr != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if isFatalTransportError(rpcErr) {
					return nil, rpcErr
				}
				if !idempotent && !isPreSendDialError(rpcErr) && !errors.Is(rpcErr, tcp.ErrOverloaded) {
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
					if seenHints[nle.LeaderAddr] {
						hintRepeated = true
					}
					seenHints[nle.LeaderAddr] = true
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
			backoff = min(backoff*2, maxBackoff)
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

// AdminMovePartition initiates a live migration of partID onto targetGroupID
// via MsgAdminMovePartition (following coordinator leader redirects) and
// refreshes the client's routing table.
func (c *Client) AdminMovePartition(ctx context.Context, partID partition.PartitionID, targetGroupID uint32) error {
	payload := EncodeAdminMovePartitionReq(AdminMovePartitionReq{
		PartitionID:   partID,
		TargetGroupID: targetGroupID,
	})
	respBytes, err := c.callCoordinatorAdminWithPolicy(ctx, MsgAdminMovePartition, payload, false, func(b []byte) (error, error) {
		resp, decErr := DecodeAdminMovePartitionResp(b)
		if decErr != nil {
			return nil, decErr
		}
		return DecodeWireError(resp.Err), nil
	})
	if err != nil {
		return err
	}
	resp, err := DecodeAdminMovePartitionResp(respBytes)
	if err != nil {
		return err
	}
	if wErr := DecodeWireError(resp.Err); wErr != nil {
		return wErr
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

// RemoveNode marks an empty node as removed in the routing table via
// CmdRemoveNode and updates the client's cached table.
func (c *Client) RemoveNode(ctx context.Context, nodeID string) (*Table, error) {
	payload := EncodeAdminRemoveNodeReq(AdminRemoveNodeReq{
		NodeID: nodeID,
	})
	respBytes, err := c.callCoordinatorAdmin(ctx, MsgAdminRemoveNode, payload, func(b []byte) (error, error) {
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

// ClearNodeDegraded clears the Degraded flag for nodeID in the routing table
// (idempotent; preserves Drain and DrainBootID) via MsgAdminClearNodeDegraded
// and updates the client's cached table.
func (c *Client) ClearNodeDegraded(ctx context.Context, nodeID string) (*Table, error) {
	payload := EncodeAdminClearNodeDegradedReq(AdminClearNodeDegradedReq{
		NodeID: nodeID,
	})
	respBytes, err := c.callCoordinatorAdmin(ctx, MsgAdminClearNodeDegraded, payload, func(b []byte) (error, error) {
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
