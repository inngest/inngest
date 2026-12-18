package cluster

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/clusternet"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/storemetrics"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/telemetry/metrics"
)

const (
	defaultRemoteWatchTimeout = 2 * time.Second
	defaultRemoteRetryBackoff = 50 * time.Millisecond
	maxRemoteRetryBackoff     = 500 * time.Millisecond
	defaultRemoteMaxAttempts  = 5
)

var _ Coordinator = (*RemoteCoordinator)(nil)

// RemoteCoordinatorConfig configures a RemoteCoordinator used by non-voter
// storage nodes to observe and communicate with voter coordinator nodes over
// RPCTransport without embedding a local Raft member.
type RemoteCoordinatorConfig struct {
	Transport      RPCTransport
	Seeds          []string
	DNSResolver    clusternet.DNSResolver
	SeedResolveTTL time.Duration
	Clock          sys.Clock
	WatchTimeout   time.Duration
	RetryBackoff   time.Duration
	MaxAttempts    int
	Logger         *slog.Logger
}

func (c RemoteCoordinatorConfig) withDefaults() RemoteCoordinatorConfig {
	if c.Clock == nil {
		c.Clock = sys.NewRealClock()
	}
	if c.SeedResolveTTL <= 0 {
		c.SeedResolveTTL = defaultSeedResolveTTL
	}
	if c.WatchTimeout <= 0 {
		c.WatchTimeout = defaultRemoteWatchTimeout
	}
	if c.RetryBackoff <= 0 {
		c.RetryBackoff = defaultRemoteRetryBackoff
	}
	if c.MaxAttempts <= 0 {
		c.MaxAttempts = defaultRemoteMaxAttempts
	}
	return c
}

// RemoteCoordinator implements Coordinator by talking to remote voter nodes
// over RPCTransport using MsgWatchTableReq, MsgProposeReq, MsgReportReq, and
// MsgGetTableReq.
type RemoteCoordinator struct {
	transport    RPCTransport
	seedRes      *seedResolver
	clock        sys.Clock
	logger       *slog.Logger
	watchTimeout time.Duration
	retryBackoff time.Duration
	maxAttempts  int

	table   atomic.Pointer[Table]
	refresh tableRefresh

	mu            sync.RWMutex
	leaderAddr    string
	leaderVersion uint64
	seedIdx       int
	closed        bool
	closeCh       chan struct{}

	watchWarn storemetrics.WarnLimiter
}

// NewRemoteCoordinator constructs a RemoteCoordinator backed by cfg.Transport
// and cfg.Seeds.
func NewRemoteCoordinator(cfg RemoteCoordinatorConfig) (*RemoteCoordinator, error) {
	if cfg.Transport == nil {
		return nil, errors.New("cluster: RemoteCoordinatorConfig.Transport is required")
	}
	cfg = cfg.withDefaults()
	skipHostDNS := cfg.DNSResolver == nil && isInMemoryTransport(cfg.Transport)
	seedRes := newSeedResolver(cfg.Seeds, cfg.DNSResolver, cfg.SeedResolveTTL, cfg.Clock, skipHostDNS)
	if !seedRes.hasSeeds() {
		return nil, errors.New("cluster: RemoteCoordinatorConfig.Seeds must not be empty")
	}

	rc := &RemoteCoordinator{
		transport:    cfg.Transport,
		seedRes:      seedRes,
		clock:        cfg.Clock,
		logger:       cfg.Logger,
		watchTimeout: cfg.WatchTimeout,
		retryBackoff: cfg.RetryBackoff,
		maxAttempts:  cfg.MaxAttempts,
		closeCh:      make(chan struct{}),
	}
	rc.table.Store(NewTable())
	return rc, nil
}

func (rc *RemoteCoordinator) log() *slog.Logger {
	return defaultLogger(rc.logger)
}

// Table returns the latest cached immutable routing table.
func (rc *RemoteCoordinator) Table() *Table {
	return rc.table.Load()
}

// RefreshTable fetches the latest routing table from a voter seed using
// MsgGetTableReq and updates the local cache.
func (rc *RemoteCoordinator) RefreshTable(ctx context.Context) (*Table, error) {
	return rc.refresh.do(ctx, rc.fetchTable)
}

func (rc *RemoteCoordinator) fetchTable(ctx context.Context) (*Table, error) {
	reqBytes := EncodeGetTableReq(GetTableReq{KnownVersion: rc.currentTableVersion()})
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
			respID, respBytes, err := rc.call(ctx, addr, MsgGetTableReq, reqBytes, 0)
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
			rc.maybeSetLeaderAddr(leaderAddr, tbl)
			if tbl != nil {
				if tbl.Version == 0 && len(tbl.Shards) == 0 {
					if emptyTbl == nil {
						emptyTbl = tbl
					}
					continue
				}
				if tbl.Version < rc.currentTableVersion() {
					sawStale = true
					continue
				}
				rc.storeTableIfNewer(tbl)
				return rc.table.Load(), true, nil
			}
		}
		return nil, false, nil
	}

	if tbl, ok, err := tryAddrs(rc.candidateAddrsCtx(ctx, false)); err != nil {
		return nil, err
	} else if ok {
		return tbl, nil
	}

	if rc.seedRes.hasDynamicSeeds() && ctx.Err() == nil {
		if tbl, ok, err := tryAddrs(rc.seedRes.resolve(ctx, true)); err != nil {
			return nil, err
		} else if ok {
			return tbl, nil
		}
	}

	if sawStale {
		return rc.table.Load(), nil
	}
	if emptyTbl != nil {
		rc.storeTableIfNewer(emptyTbl)
		return rc.table.Load(), nil
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return rc.table.Load(), errors.New("cluster: unable to fetch routing table from any coordinator seed")
}

// Watch long-polls remote coordinator nodes via MsgWatchTableReq until the
// committed routing table version exceeds afterVersion, ctx is cancelled, or
// the RemoteCoordinator is closed. Seeds are rotated automatically on failure.
func (rc *RemoteCoordinator) Watch(ctx context.Context, afterVersion uint64) (*Table, error) {
	if cur := rc.table.Load(); cur != nil && cur.Version > afterVersion {
		return cur, nil
	}

	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopClose := make(chan struct{})
	go func() {
		select {
		case <-rc.closeCh:
			cancel()
		case <-stopClose:
		}
	}()
	defer close(stopClose)

	backoff := rc.retryBackoff
	maxBackoff := max(rc.retryBackoff, maxRemoteRetryBackoff)
	watchTimeout := min(rc.watchTimeout, maxWatchTimeout)
	timeoutMS := max(watchTimeout.Milliseconds(), 1)
	forceNextSeeds := false
	idleTimeouts := 0
	for {
		if rc.isClosed() {
			return nil, context.Canceled
		}
		if err := watchCtx.Err(); err != nil {
			return nil, err
		}
		if cur := rc.table.Load(); cur != nil && cur.Version > afterVersion {
			return cur, nil
		}

		reqBytes := EncodeWatchTableReq(WatchTableReq{
			AfterVersion: afterVersion,
			TimeoutMS:    timeoutMS,
		})

		forceThisRound := forceNextSeeds
		if !forceThisRound && rc.seedRes.hasDynamicSeeds() &&
			(idleTimeouts >= 2 || (idleTimeouts >= 1 && rc.seedRes.isExpired())) {
			forceThisRound = true
		}

		addrs := rc.rotatedWatchAddrs(watchCtx, forceThisRound)
		hadSuccess := false
		var (
			lastErr  error
			lastAddr string
		)
		for _, addr := range addrs {
			if rc.isClosed() {
				return nil, context.Canceled
			}
			if err := watchCtx.Err(); err != nil {
				return nil, err
			}

			callStart := rc.clock.MonoNow()
			respID, respBytes, err := rc.call(watchCtx, addr, MsgWatchTableReq, reqBytes, watchTimeout)
			if err != nil {
				if rc.isClosed() {
					return nil, context.Canceled
				}
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				lastErr = err
				lastAddr = addr
				metrics.IncrStatestoreRemoteCoordWatchErrorsCounter(watchCtx, 1, metrics.CounterOpt{
					PkgName: storemetrics.PkgName,
				})
				continue
			}
			if respID != MsgWatchTableResp {
				lastErr = fmt.Errorf("%w: unexpected watch response id %d", ErrInvalidMessage, respID)
				lastAddr = addr
				metrics.IncrStatestoreRemoteCoordWatchErrorsCounter(watchCtx, 1, metrics.CounterOpt{
					PkgName: storemetrics.PkgName,
				})
				continue
			}
			tbl, leaderAddr, decErr := DecodeWatchTableResp(respBytes)
			if decErr != nil {
				lastErr = decErr
				lastAddr = addr
				metrics.IncrStatestoreRemoteCoordWatchErrorsCounter(watchCtx, 1, metrics.CounterOpt{
					PkgName: storemetrics.PkgName,
				})
				continue
			}
			rc.maybeSetLeaderAddr(leaderAddr, tbl)
			if tbl != nil {
				if tbl.Version <= afterVersion {
					lastErr = fmt.Errorf("stale watch table version %d <= %d", tbl.Version, afterVersion)
					lastAddr = addr
					continue
				}
				rc.storeTableIfNewer(tbl)
				if recovered, prevConsec, suppressed := rc.watchWarn.Succeed(); recovered {
					rc.log().Info("remote_coordinator: watch reconnected",
						"addr", addr,
						"after_version", afterVersion,
						"prev_consecutive_errs", prevConsec,
						"suppressed_warns", suppressed,
					)
				}
				return tbl, nil
			}
			// Long-poll returned nil table: only renew immediately if the call
			// actually waited at least half of watchTimeout; fast nil replies
			// fall through to backoff so a misbehaving peer cannot busy-spin.
			if rc.clock.MonoNow()-callStart < watchTimeout/2 {
				lastErr = errors.New("watch returned empty reply before timeout")
				lastAddr = addr
				continue
			}
			hadSuccess = true
			forceNextSeeds = false
			if forceThisRound {
				idleTimeouts = 0
			} else {
				idleTimeouts++
			}
			if recovered, prevConsec, suppressed := rc.watchWarn.Succeed(); recovered {
				rc.log().Info("remote_coordinator: watch reconnected",
					"addr", addr,
					"after_version", afterVersion,
					"prev_consecutive_errs", prevConsec,
					"suppressed_warns", suppressed,
				)
			}
			backoff = rc.retryBackoff
			break
		}

		if !hadSuccess {
			if rc.seedRes.hasDynamicSeeds() {
				forceNextSeeds = true
			}
			if lastErr == nil {
				lastErr = errors.New("no coordinator seeds available")
			}
			if shouldLog, consec, suppressed := rc.watchWarn.Fail(rc.clock.MonoNow(), rc.clock.Now(), lastErr); shouldLog {
				rc.log().Warn("remote_coordinator: watch failed across all seeds",
					"last_addr", lastAddr,
					"seeds_tried", len(addrs),
					"after_version", afterVersion,
					"err", lastErr,
					"consecutive_errs", consec,
					"suppressed_warns", suppressed,
				)
			}
			if err := sleepClock(watchCtx, rc.clock, backoff); err != nil {
				if rc.isClosed() {
					return nil, context.Canceled
				}
				return nil, err
			}
			backoff = min(backoff*2, maxBackoff)
		}
	}
}

// Propose submits cmd to the remote coordinator leader via MsgProposeReq,
// following NotLeaderError hints across seeds.
func (rc *RemoteCoordinator) Propose(ctx context.Context, cmd Command) (*Table, error) {
	if rc.isClosed() {
		return nil, context.Canceled
	}
	reqBytes, err := EncodeProposeReq(cmd)
	if err != nil {
		return nil, err
	}

	backoff := rc.retryBackoff
	maxBackoff := max(rc.retryBackoff, maxRemoteRetryBackoff)
	seenHints := make(map[string]bool)
	var (
		hintLeader   string
		hintRepeated bool
		lastErr      error
	)

	for attempt := range rc.maxAttempts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		hadHint := hintLeader != ""
		forceSeeds := attempt > 0 && rc.seedRes.hasDynamicSeeds() && (!hadHint || hintRepeated || attempt >= 2)
		targets := rc.targetsWithHint(ctx, hintLeader, forceSeeds)
		hintLeader = ""
		hintRepeated = false

		for _, addr := range targets {
			respID, respBytes, rpcErr := rc.call(ctx, addr, MsgProposeReq, reqBytes, 0)
			if rpcErr != nil {
				// the leader can commit the command before TCP rejects the reply.
				// sending it to another seed can apply the same command twice.
				if errors.Is(rpcErr, tcp.ErrFrameTooLarge) {
					return nil, rpcErr
				}
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				lastErr = rpcErr
				continue
			}
			if respID != MsgProposeResp {
				lastErr = fmt.Errorf("%w: unexpected propose response id %d", ErrInvalidMessage, respID)
				continue
			}
			tbl, respErr := DecodeProposeResp(respBytes)
			if respErr == nil {
				rc.setLeaderAddr(addr)
				if tbl != nil {
					rc.storeTableIfNewer(tbl)
				}
				return tbl, nil
			}
			var nle *NotLeaderError
			if errors.As(respErr, &nle) {
				lastErr = respErr
				if nle.LeaderAddr != "" {
					rc.setLeaderAddr(nle.LeaderAddr)
					if seenHints[nle.LeaderAddr] {
						hintRepeated = true
					}
					seenHints[nle.LeaderAddr] = true
					hintLeader = nle.LeaderAddr
				}
				continue
			}
			return nil, respErr
		}

		if attempt+1 < rc.maxAttempts {
			if sleepErr := sleepClock(ctx, rc.clock, backoff); sleepErr != nil {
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

// Report submits a node heartbeat to the remote coordinator leader via
// MsgReportReq, following NotLeaderError hints across seeds.
func (rc *RemoteCoordinator) Report(ctx context.Context, rep NodeReport) (ReportReply, error) {
	if rc.isClosed() {
		return ReportReply{}, context.Canceled
	}
	reqBytes, err := EncodeReportReq(rep)
	if err != nil {
		return ReportReply{}, err
	}

	backoff := rc.retryBackoff
	maxBackoff := max(rc.retryBackoff, maxRemoteRetryBackoff)
	seenHints := make(map[string]bool)
	var (
		hintLeader   string
		hintRepeated bool
		lastErr      error
	)

	for attempt := range rc.maxAttempts {
		if err := ctx.Err(); err != nil {
			return ReportReply{}, err
		}
		hadHint := hintLeader != ""
		forceSeeds := attempt > 0 && rc.seedRes.hasDynamicSeeds() && (!hadHint || hintRepeated || attempt >= 2)
		targets := rc.targetsWithHint(ctx, hintLeader, forceSeeds)
		hintLeader = ""
		hintRepeated = false

		for _, addr := range targets {
			respID, respBytes, rpcErr := rc.call(ctx, addr, MsgReportReq, reqBytes, 0)
			if rpcErr != nil {
				if ctx.Err() != nil {
					return ReportReply{}, ctx.Err()
				}
				lastErr = rpcErr
				continue
			}
			if respID != MsgReportResp {
				lastErr = fmt.Errorf("%w: unexpected report response id %d", ErrInvalidMessage, respID)
				continue
			}
			reply, respErr := DecodeReportResp(respBytes)
			if respErr == nil {
				rc.setLeaderAddr(addr)
				if reply.Table != nil {
					rc.storeTableIfNewer(reply.Table)
				}
				return reply, nil
			}
			var nle *NotLeaderError
			if errors.As(respErr, &nle) {
				lastErr = respErr
				if nle.LeaderAddr != "" {
					rc.setLeaderAddr(nle.LeaderAddr)
					if seenHints[nle.LeaderAddr] {
						hintRepeated = true
					}
					seenHints[nle.LeaderAddr] = true
					hintLeader = nle.LeaderAddr
				}
				continue
			}
			return ReportReply{}, respErr
		}

		if attempt+1 < rc.maxAttempts {
			if sleepErr := sleepClock(ctx, rc.clock, backoff); sleepErr != nil {
				return ReportReply{}, sleepErr
			}
			backoff = min(backoff*2, maxBackoff)
		}
	}

	if lastErr != nil {
		return ReportReply{}, lastErr
	}
	return ReportReply{}, ErrNotLeader
}

// LatestReports returns nil because a RemoteCoordinator is never the
// coordinator leader.
func (rc *RemoteCoordinator) LatestReports() map[string]NodeReportState {
	return nil
}

// IsLeader always returns false for a non-voter RemoteCoordinator.
func (rc *RemoteCoordinator) IsLeader() bool {
	return false
}

// LeaderAddr returns the most recently observed coordinator leader address.
func (rc *RemoteCoordinator) LeaderAddr() string {
	rc.mu.RLock()
	addr := rc.leaderAddr
	rc.mu.RUnlock()
	return addr
}

// LeaderGraceUntil returns 0 because leadership grace windows apply only on the
// active coordinator leader.
func (rc *RemoteCoordinator) LeaderGraceUntil() time.Duration {
	return 0
}

// Close marks the RemoteCoordinator closed and unblocks any active Watch calls.
func (rc *RemoteCoordinator) Close() error {
	rc.mu.Lock()
	if !rc.closed {
		rc.closed = true
		close(rc.closeCh)
	}
	rc.mu.Unlock()
	return nil
}

func (rc *RemoteCoordinator) isClosed() bool {
	rc.mu.RLock()
	closed := rc.closed
	rc.mu.RUnlock()
	return closed
}

func (rc *RemoteCoordinator) currentTableVersion() uint64 {
	if cur := rc.table.Load(); cur != nil {
		return cur.Version
	}
	return 0
}

func (rc *RemoteCoordinator) maybeSetLeaderAddr(leaderAddr string, tbl *Table) {
	if leaderAddr == "" {
		return
	}
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if tbl != nil {
		curVer := rc.currentTableVersion()
		if tbl.Version < curVer || tbl.Version < rc.leaderVersion {
			return
		}
		rc.leaderAddr = leaderAddr
		rc.leaderVersion = tbl.Version
		return
	}
	// Version-less nil-table reply (e.g. Watch timeout): only accept as a
	// bootstrap hint when no leader is known yet so a lagging voter cannot
	// overwrite a known newer leader.
	if rc.leaderAddr == "" {
		rc.leaderAddr = leaderAddr
	}
}

func (rc *RemoteCoordinator) setLeaderAddr(addr string) {
	if addr == "" {
		return
	}
	rc.mu.Lock()
	rc.leaderAddr = addr
	if curVer := rc.currentTableVersion(); curVer > rc.leaderVersion {
		rc.leaderVersion = curVer
	}
	rc.mu.Unlock()
}

func (rc *RemoteCoordinator) storeTableIfNewer(tbl *Table) {
	if tbl == nil {
		return
	}
	for {
		cur := rc.table.Load()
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
		if rc.table.CompareAndSwap(cur, tbl) {
			return
		}
	}
}

// call sends one request to one coordinator address.  the call ends after
// wait plus a third of LeaseTTL.  a frozen Raft leader keeps its TCP stream
// open and does not answer.  without this limit the caller waits for the TCP
// read timeout, and every lease on this node ends before the next address
// gets the request.
func (rc *RemoteCoordinator) call(ctx context.Context, addr string, msgID uint8, req []byte, wait time.Duration) (uint8, []byte, error) {
	callCtx, cancel := withClockTimeout(ctx, rc.clock, wait+rc.table.Load().LeaseTTL()/3)
	defer cancel()
	// even a small request can return the entire routing table.
	return rc.transport.CallBulk(callCtx, addr, msgID, req)
}

func (rc *RemoteCoordinator) candidateAddrsCtx(ctx context.Context, forceSeeds bool) []string {
	leader := rc.LeaderAddr()
	var voters []string
	if tbl := rc.table.Load(); tbl != nil {
		for _, n := range tbl.LiveNodes() {
			if n.Voter && n.Addr != "" {
				voters = append(voters, n.Addr)
			}
		}
	}

	var resolvedSeeds []string
	hasKnownVoters := leader != "" || len(voters) > 0
	if !forceSeeds && hasKnownVoters {
		resolvedSeeds = rc.seedRes.cachedSeeds()
	} else {
		resolvedSeeds = rc.seedRes.resolve(ctx, forceSeeds)
	}

	seen := make(map[string]bool, len(resolvedSeeds)+len(voters)+2)
	out := make([]string, 0, len(resolvedSeeds)+len(voters)+2)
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
		add(leader)
		for _, v := range voters {
			add(v)
		}
		return out
	}
	add(leader)
	for _, v := range voters {
		add(v)
	}
	for _, s := range resolvedSeeds {
		add(s)
	}
	return out
}

func (rc *RemoteCoordinator) rotatedWatchAddrs(ctx context.Context, forceSeeds bool) []string {
	if forceSeeds {
		freshSeeds := rc.seedRes.resolve(ctx, true)
		rc.mu.Lock()
		idx := uint64(rc.seedIdx)
		rc.seedIdx++
		leader := rc.leaderAddr
		rc.mu.Unlock()

		freshSeeds = rotateStrings(freshSeeds, idx)
		seen := make(map[string]bool, len(freshSeeds)+4)
		out := make([]string, 0, len(freshSeeds)+4)
		add := func(addr string) {
			if addr != "" && !seen[addr] {
				seen[addr] = true
				out = append(out, addr)
			}
		}
		for _, s := range freshSeeds {
			add(s)
		}
		add(leader)
		if tbl := rc.table.Load(); tbl != nil {
			for _, n := range tbl.LiveNodes() {
				if n.Voter {
					add(n.Addr)
				}
			}
		}
		return out
	}
	base := rc.candidateAddrsCtx(ctx, false)
	if len(base) <= 1 {
		return base
	}
	rc.mu.Lock()
	start := rc.seedIdx % len(base)
	rc.seedIdx++
	rc.mu.Unlock()

	out := make([]string, 0, len(base))
	for i := range len(base) {
		out = append(out, base[(start+i)%len(base)])
	}
	return out
}

func (rc *RemoteCoordinator) targetsWithHint(ctx context.Context, hint string, forceSeeds bool) []string {
	base := rc.candidateAddrsCtx(ctx, forceSeeds)
	if hint == "" {
		return base
	}
	out := make([]string, 0, len(base)+1)
	out = append(out, hint)
	for _, a := range base {
		if a != hint {
			out = append(out, a)
		}
	}
	return out
}
