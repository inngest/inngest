package cluster

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/telemetry/metrics"
	"github.com/inngest/inngest/pkg/util/errs"
)

// ClientConfig configures a Client.
type ClientConfig struct {
	Transport Transport
	// Seeds are node addresses the client asks for the table.  one that
	// answers is enough.
	Seeds []string
	// StreamsPerNode is how many streams the client keeps to each node.
	// one stream is served by one goroutine on the node.  default 4.
	StreamsPerNode int
	// MaxFrame is the most requests one frame carries.  default 512.
	MaxFrame int
	// MaxInFlight is the most frames one stream has sent and not yet got an
	// answer for.  while a stream is at this number its requests queue, and
	// the next frame carries all of them.  default 2.
	MaxInFlight int
	// RetryBackoff is the initial wait before a request is sent again after a
	// not-primary answer or a broken stream.  retries back off exponentially
	// with jitter up to 500ms.  default 10ms.
	RetryBackoff time.Duration
	// DialTimeout bounds how long a single stream dial may hold its slot.
	// default 5s.
	DialTimeout time.Duration
	// StreamStaleTimeout is how long a stream with in-flight requests may go
	// without any read progress before it is failed and replaced.  default 5s.
	StreamStaleTimeout time.Duration
	// FastSwitchTimeout is how long a call's first attempt waits before
	// refreshing the table from other peers and switching once to another node
	// if the primary moved (or hedging to an in-sync follower for read-only
	// operations).  zero uses the 25ms default; negative disables fast-switch.
	FastSwitchTimeout time.Duration
	// MaxQueue caps how many requests may wait in a single stream's unsent
	// queue before new callers are rejected with ErrQueueFull.  default is
	// max(MaxInFlight*MaxFrame*4, 4096).
	MaxQueue int
	// Protocols is the protocol versions the client speaks.  zero is the
	// range of this binary.  tests set it to act as another release.
	Protocols ProtocolRange
}

const (
	defaultClientDialTimeout = 5 * time.Second
	defaultRefreshTimeout    = 3 * time.Second
	defaultStreamStale       = 5 * time.Second
	defaultFastSwitchTimeout = 25 * time.Millisecond
	handoffRetryBackoff      = 2 * time.Millisecond
	minRefreshInterval       = 2 * time.Millisecond
	maxRetryBackoff          = 500 * time.Millisecond
	refreshFanout            = 3
	refreshWaveTimeout       = 250 * time.Millisecond
	staleConsecutiveTimeouts = 3

	// Token-bucket budget capping speculative read hedges to <= 10% of
	// completed traffic (1 credit per success, 10 credits per read hedge) so
	// a cluster-wide slowdown cannot trigger a hedge storm.  Actual primary
	// failovers (where the table moved the shard to a new node) are not gated.
	hedgeBudgetMax  = 100
	hedgeBudgetInit = 50
	hedgeBudgetCost = 10
)

var (
	_ constraintapi.CapacityManager  = (*Client)(nil)
	_ constraintapi.SemaphoreManager = (*Client)(nil)
)

var (
	errStreamDown   = errors.New("cluster: client stream is down")
	errClientClosed = errors.New("cluster: client is closed")
	// ErrQueueFull is returned when MaxQueue requests already wait to be sent
	// to the primary of the shard.  the primary is overloaded or slow, but it
	// is not down, so the client backs off and does not look for a new table.
	ErrQueueFull = errors.New("cluster: client queue to the primary is full")
)

var closedCh = func() <-chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}()

// Client sends constraint calls to the primary of each account's shard.  it
// is safe for concurrent use, and concurrent calls to one node share frames.
type Client struct {
	cfg ClientConfig

	table              atomic.Pointer[Table]
	tableChMu          sync.Mutex
	tableCh            chan struct{}
	refreshMu          sync.Mutex
	refreshCh          chan struct{}
	lastRefresh        time.Time
	lastRefreshUpdated bool

	// conns is replaced, never changed, so a request reads it with no lock.
	conns  atomic.Pointer[map[string]*clientConn]
	connMu sync.Mutex
	closed atomic.Bool

	// next is incremented on every request; isolate it on its own cache line
	// from hedgeTokens and pools to avoid cross-core false sharing.
	next        atomic.Uint64
	_           [56]byte
	hedgeTokens atomic.Int64
	calls       sync.Pool
	timers      sync.Pool

	metrics  clientMetrics
	bgCtx    context.Context
	bgCancel context.CancelFunc
	stop     chan struct{}
	stopOnce sync.Once
}

// NewClient returns a client.  it dials nothing until the first call.
func NewClient(cfg ClientConfig) (*Client, error) {
	if cfg.Transport == nil || len(cfg.Seeds) == 0 {
		return nil, errors.New("cluster: client needs a transport and a seed")
	}
	if cfg.StreamsPerNode <= 0 {
		cfg.StreamsPerNode = 4
	}
	if cfg.MaxFrame <= 0 {
		cfg.MaxFrame = 512
	}
	if cfg.MaxInFlight <= 0 {
		cfg.MaxInFlight = 2
	}
	if cfg.RetryBackoff <= 0 {
		cfg.RetryBackoff = 10 * time.Millisecond
	}
	if cfg.DialTimeout <= 0 {
		cfg.DialTimeout = defaultClientDialTimeout
	}
	if cfg.StreamStaleTimeout <= 0 {
		cfg.StreamStaleTimeout = defaultStreamStale
	}
	if cfg.FastSwitchTimeout == 0 {
		cfg.FastSwitchTimeout = defaultFastSwitchTimeout
	}
	cfg.Protocols = cfg.Protocols.orBinary()
	bgCtx, bgCancel := context.WithCancel(context.Background())
	c := &Client{
		cfg:      cfg,
		tableCh:  make(chan struct{}),
		bgCtx:    bgCtx,
		bgCancel: bgCancel,
		stop:     make(chan struct{}),
	}
	c.conns.Store(&map[string]*clientConn{})
	c.hedgeTokens.Store(hedgeBudgetInit)
	c.calls.New = func() any {
		return &call{done: make(chan struct{}, 1)}
	}
	c.metrics.prepare(context.Background())
	go c.reportMetrics()
	go c.watchStreams()
	return c, nil
}

// watchStreams periodically checks open streams for stalled/blackholed peers.
// a stream that has requests in flight with no read progress for
// StreamStaleTimeout is failed so waiting callers immediately retry and fail
// over instead of hanging until TCP retransmission timeout.
func (c *Client) watchStreams() {
	interval := max(min(c.cfg.StreamStaleTimeout/2, time.Second), 20*time.Millisecond)
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case now := <-tick.C:
			var failedAddr string
			var failedAny bool
			for addr, cn := range *c.conns.Load() {
				for i := range cn.slots {
					if st := cn.slots[i].st.Load(); st != nil && st.checkStale(now) {
						failedAny = true
						if failedAddr == "" {
							failedAddr = addr
						}
					}
				}
			}
			if failedAny {
				have := uint64(0)
				if tbl := c.table.Load(); tbl != nil {
					have = tbl.Version
				}
				c.startRefresh("", failedAddr, have)
			}
		case <-c.stop:
			return
		}
	}
}

// Close breaks every stream.  calls in flight return a retryable error.
func (c *Client) Close() error {
	c.stopOnce.Do(func() {
		c.bgCancel()
		close(c.stop)
	})
	c.connMu.Lock()
	defer c.connMu.Unlock()
	c.closed.Store(true)
	for _, cn := range *c.conns.Load() {
		for i := range cn.slots {
			if st := cn.slots[i].st.Load(); st != nil {
				st.fail()
			}
		}
	}
	return nil
}

// call is one request waiting for its answer.  calls are pooled.  a call
// whose caller gave up is marked canceled and is not put back, because the
// stream may still inspect or write to it.
type call struct {
	req  Request
	resp Response
	// down is true when the stream broke before the answer arrived.
	down bool
	// canceled is set when the caller's context ends before done fires.
	// the writer skips canceled calls so they are not sent on the wire.
	canceled atomic.Bool
	// done gets one signal, after resp or down is set.
	done chan struct{}
}

// clientConn is the streams to one node.
type clientConn struct {
	slots []clientSlot
}

type clientSlot struct {
	mu sync.Mutex
	st atomic.Pointer[clientStream]
}

// clientStream is one stream to a node.  callers append to queue, and the
// writer sends everything queued as one frame of at most max requests.  the
// writer sends while fewer than maxInFlight batches are outstanding and total
// in-flight requests are below the stream cap.  under load a frame then
// carries every request that arrived during a round trip, and an idle stream
// sends the first request at once.  the server may answer requests from a
// frame in multiple ResponseFrames and out of order across shards, so the
// reader matches each response to its call by Request.ID.
type clientStream struct {
	s            Stream
	max          int
	maxInFlight  int
	maxReqs      int
	maxQueue     int
	staleTimeout time.Duration
	// wake has room for one signal.  only the goroutine that set waiting to
	// false sends on it, so the send never blocks.
	wake chan struct{}
	// dead is set once, with mu locked.  after that no call enters queue.
	dead atomic.Bool

	// lastProgress is the UnixNano timestamp of when inflight became
	// non-empty or when the last ResponseFrame was received, whichever is
	// newer.  used to detect wedged/blackholed streams.
	lastProgress atomic.Int64
	// consecutiveTimeouts counts caller DeadlineExceeded events since the
	// last ResponseFrame was received on this stream.
	consecutiveTimeouts atomic.Int32

	mu sync.Mutex
	// queue is the calls that no frame carries yet, oldest first.
	queue []*call
	// inflight maps Request.ID to the call awaiting its response.
	inflight map[uint64]*call
	// outstanding counts request frames the server has not yet acknowledged
	// serving.  it bounds round trips through the server reader so frames
	// coalesce under load without a stalled shard blocking the stream.
	outstanding int
	// waiting is true while the writer sleeps on wake.
	waiting bool
	// spare is a reusable call slice for take().
	spare []*call
}

// failCalls ends every call with a broken stream.
func failCalls(calls []*call) {
	for _, cl := range calls {
		cl.down = true
		cl.done <- struct{}{}
	}
}

// fail closes the stream and ends every call that has no answer.  without
// it a caller with a context that never ends waits forever.
func (st *clientStream) fail() {
	st.mu.Lock()
	if st.dead.Load() {
		st.mu.Unlock()
		return
	}
	st.dead.Store(true)
	queue, inflight := st.queue, st.inflight
	st.queue, st.inflight = nil, nil
	wake := st.waiting
	st.waiting = false
	st.mu.Unlock()
	if wake {
		st.wake <- struct{}{}
	}
	_ = st.s.Close()
	failCalls(queue)
	for _, cl := range inflight {
		cl.down = true
		cl.done <- struct{}{}
	}
}

func (st *clientStream) canSendLocked() bool {
	return len(st.queue) > 0 && st.outstanding < st.maxInFlight && len(st.inflight) < st.maxReqs
}

// checkStale fails the stream if it has requests in flight and has made no
// read progress for at least staleTimeout.
func (st *clientStream) checkStale(now time.Time) bool {
	if st.dead.Load() {
		return false
	}
	st.mu.Lock()
	stale := !st.dead.Load() && len(st.inflight) > 0 && now.Sub(time.Unix(0, st.lastProgress.Load())) >= st.staleTimeout
	st.mu.Unlock()
	if stale {
		st.fail()
		return true
	}
	return false
}

// recordTimeout notes a caller deadline expiration on this stream and fails
// the stream if it has in-flight requests and has made no read progress for
// too long.
func (st *clientStream) recordTimeout(now time.Time) bool {
	st.mu.Lock()
	hasInflight := len(st.inflight) > 0
	st.mu.Unlock()
	if !hasInflight {
		return false
	}
	n := st.consecutiveTimeouts.Add(1)
	since := now.Sub(time.Unix(0, st.lastProgress.Load()))
	if since >= st.staleTimeout || (n >= staleConsecutiveTimeouts && since >= min(st.staleTimeout, time.Second)) {
		st.fail()
		return true
	}
	return false
}

// enqueue adds a call to the next frame.  it returns errStreamDown when the
// stream is down or stale, and ErrQueueFull when its queue is full.  the call
// is then not queued and gets no signal.
func (st *clientStream) enqueue(cl *call) error {
	st.mu.Lock()
	if st.dead.Load() {
		st.mu.Unlock()
		return errStreamDown
	}
	if len(st.inflight) > 0 && time.Since(time.Unix(0, st.lastProgress.Load())) >= st.staleTimeout {
		st.mu.Unlock()
		st.fail()
		return errStreamDown
	}
	if len(st.queue) >= st.maxQueue {
		// Drop canceled calls before rejecting for backpressure.
		n := 0
		for _, q := range st.queue {
			if !q.canceled.Load() {
				st.queue[n] = q
				n++
			}
		}
		clear(st.queue[n:])
		st.queue = st.queue[:n]
		if n := len(st.queue); n >= st.maxQueue {
			st.mu.Unlock()
			return fmt.Errorf("%w: %d requests wait to be sent", ErrQueueFull, n)
		}
	}
	st.queue = append(st.queue, cl)
	wake := st.waiting && st.canSendLocked()
	if wake {
		st.waiting = false
	}
	st.mu.Unlock()
	if wake {
		st.wake <- struct{}{}
	}
	return nil
}

// take removes the non-canceled calls of the next frame from queue.  the
// caller has mu.
func (st *clientStream) take() []*call {
	limit := min(st.max, st.maxReqs-len(st.inflight))
	calls := st.spare[:0]
	st.spare = nil
	i := 0
	for i < len(st.queue) && len(calls) < limit {
		cl := st.queue[i]
		i++
		if cl.canceled.Load() {
			continue
		}
		calls = append(calls, cl)
	}
	if i == len(st.queue) {
		clear(st.queue)
		st.queue = st.queue[:0]
	} else {
		n := copy(st.queue, st.queue[i:])
		clear(st.queue[n:])
		st.queue = st.queue[:n]
	}
	return calls
}

func (st *clientStream) write() {
	var id uint64
	for {
		st.mu.Lock()
		for !st.canSendLocked() {
			if st.dead.Load() {
				st.mu.Unlock()
				return
			}
			st.waiting = true
			st.mu.Unlock()
			<-st.wake
			st.mu.Lock()
		}
		// the requests are copied with mu locked.  after the calls are in
		// inflight, fail can end them, and their callers put them back in
		// the pool.
		calls := st.take()
		if len(calls) == 0 {
			st.spare = calls[:0]
			st.mu.Unlock()
			continue
		}
		if len(st.inflight) == 0 {
			st.lastProgress.Store(time.Now().UnixNano())
		}
		reqs := make([]Request, len(calls))
		for i, cl := range calls {
			id++
			cl.req.ID = id
			reqs[i] = cl.req
			st.inflight[id] = cl
		}
		st.outstanding++
		clear(calls)
		st.spare = calls[:0]
		st.mu.Unlock()
		if err := st.s.Send(RequestFrame{Reqs: reqs}); err != nil {
			st.fail()
			return
		}
	}
}

func (st *clientStream) read() {
	defer st.fail()
	var matched []*call
	for {
		m, err := st.s.Recv()
		if err != nil {
			return
		}
		f, ok := m.(ResponseFrame)
		if !ok {
			return
		}
		st.lastProgress.Store(time.Now().UnixNano())
		st.consecutiveTimeouts.Store(0)
		matched = matched[:0]
		st.mu.Lock()
		if st.dead.Load() {
			st.mu.Unlock()
			return
		}
		for i := range f.Resps {
			if _, ok := st.inflight[f.Resps[i].ID]; !ok {
				st.mu.Unlock()
				return
			}
		}
		for i := range f.Resps {
			id := f.Resps[i].ID
			cl := st.inflight[id]
			delete(st.inflight, id)
			matched = append(matched, cl)
		}
		if f.Ack && st.outstanding > 0 {
			st.outstanding--
		}
		// the writer goes first, so the next frame is on its way while this
		// one is handed to its callers.
		wake := st.waiting && st.canSendLocked()
		if wake {
			st.waiting = false
		}
		st.mu.Unlock()
		if wake {
			st.wake <- struct{}{}
		}
		for i, cl := range matched {
			cl.resp = f.Resps[i]
			cl.done <- struct{}{}
		}
		clear(matched)
	}
}

// stream returns a live stream to addr, dialing one when the slot is empty
// or its stream broke.  peer is the protocol range the table has for the
// node at addr.  only a dial checks it.
func (c *Client) stream(ctx context.Context, addr string, peer ProtocolRange) (*clientStream, error) {
	return c.streamWithTimeout(ctx, addr, peer, 0)
}

func (c *Client) streamWithTimeout(ctx context.Context, addr string, peer ProtocolRange, dialTimeout time.Duration) (*clientStream, error) {
	cn := (*c.conns.Load())[addr]
	if cn == nil {
		c.connMu.Lock()
		old := *c.conns.Load()
		if cn = old[addr]; cn == nil {
			cn = &clientConn{slots: make([]clientSlot, c.cfg.StreamsPerNode)}
			grown := make(map[string]*clientConn, len(old)+1)
			for k, v := range old {
				grown[k] = v
			}
			grown[addr] = cn
			c.conns.Store(&grown)
		}
		c.connMu.Unlock()
	}
	slot := &cn.slots[c.next.Add(1)%uint64(len(cn.slots))]
	if st := slot.st.Load(); st != nil && !st.dead.Load() {
		return st, nil
	}
	slot.mu.Lock()
	defer slot.mu.Unlock()
	if st := slot.st.Load(); st != nil && !st.dead.Load() {
		return st, nil
	}
	if c.closed.Load() {
		return nil, errClientClosed
	}
	if err := checkSend(RequestFrame{}, c.cfg.Protocols, peer); err != nil {
		return nil, err
	}
	timeout := c.cfg.DialTimeout
	if dialTimeout > 0 && dialTimeout < timeout {
		timeout = dialTimeout
	}
	dialCtx, cancel := context.WithTimeout(ctx, timeout)
	s, err := c.cfg.Transport.Dial(dialCtx, addr)
	cancel()
	if err != nil {
		return nil, err
	}
	maxReqs := max(c.cfg.MaxInFlight*c.cfg.MaxFrame, 1024)
	maxQueue := c.cfg.MaxQueue
	if maxQueue <= 0 {
		maxQueue = max(maxReqs*4, 4096)
	}
	st := &clientStream{
		s:            s,
		max:          c.cfg.MaxFrame,
		maxInFlight:  c.cfg.MaxInFlight,
		maxReqs:      maxReqs,
		maxQueue:     maxQueue,
		staleTimeout: c.cfg.StreamStaleTimeout,
		wake:         make(chan struct{}, 1),
		inflight:     make(map[uint64]*call, c.cfg.MaxFrame),
	}
	st.lastProgress.Store(time.Now().UnixNano())
	go st.write()
	go st.read()
	slot.st.Store(st)
	if c.closed.Load() {
		st.fail()
	}
	return st, nil
}

// send queues one request on a stream to addr and waits for its answer.
func (c *Client) send(ctx context.Context, addr string, peer ProtocolRange, req *Request) (Response, error) {
	// done is nil for a context that never ends.
	done := ctx.Done()
	if done != nil {
		select {
		case <-done:
			return Response{}, ctx.Err()
		default:
		}
	}
	st, err := c.stream(ctx, addr, peer)
	if err != nil {
		return Response{}, err
	}
	cl := c.calls.Get().(*call)
	cl.canceled.Store(false)
	cl.req = *req
	if err := st.enqueue(cl); err != nil {
		c.put(cl)
		return Response{}, err
	}
	if done == nil {
		<-cl.done
	} else {
		select {
		case <-cl.done:
		case <-done:
			cl.canceled.Store(true)
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				st.recordTimeout(time.Now())
			}
			// Do not return cl to the pool: st still owns it and may write to it.
			return Response{}, ctx.Err()
		}
	}
	return c.finishCall(cl)
}

func (c *Client) getTimer(d time.Duration) *time.Timer {
	if v := c.timers.Get(); v != nil {
		t := v.(*time.Timer)
		t.Reset(d)
		return t
	}
	return time.NewTimer(d)
}

func (c *Client) putTimer(t *time.Timer) {
	t.Stop()
	c.timers.Put(t)
}

func (c *Client) storeTable(tbl *Table) {
	c.table.Store(tbl)
	c.tableChMu.Lock()
	close(c.tableCh)
	c.tableCh = make(chan struct{})
	c.tableChMu.Unlock()
}

func (c *Client) tableUpdatedCh(haveVersion uint64) <-chan struct{} {
	c.tableChMu.Lock()
	defer c.tableChMu.Unlock()
	if cur := c.table.Load(); cur != nil && cur.Version > haveVersion {
		return closedCh
	}
	return c.tableCh
}

// sendFastSwitch behaves like send on the fast path (< FastSwitchTimeout) with
// no extra goroutines.  When the first attempt takes longer than
// FastSwitchTimeout on a multi-node cluster, it refreshes the table from other
// peers and switches once if the primary moved (or hedges read-only ops to a
// follower replica), racing the alternate node against the original call.
func (c *Client) sendFastSwitch(ctx context.Context, account uuid.UUID, tbl *Table, addr string, peer ProtocolRange, req *Request) (Response, bool, error) {
	fastSwitch := c.cfg.FastSwitchTimeout
	if fastSwitch <= 0 || tbl == nil || len(tbl.Nodes) <= 1 {
		resp, err := c.send(ctx, addr, peer, req)
		return resp, false, err
	}
	done := ctx.Done()
	if done != nil {
		select {
		case <-done:
			return Response{}, false, ctx.Err()
		default:
		}
	}
	// Bound new-stream dials so a blackholed pod does not hold callers for the
	// full 5s DialTimeout, while leaving enough headroom (>= 200ms) for cold
	// TLS 1.3 + auth handshakes.  Do not consume the fast-switch budget on a
	// dial error before fastSwitch has run.
	dialTimeout := min(c.cfg.DialTimeout, max(200*time.Millisecond, 4*fastSwitch))
	st, err := c.streamWithTimeout(ctx, addr, peer, dialTimeout)
	if err != nil {
		return Response{}, false, err
	}
	cl := c.calls.Get().(*call)
	cl.canceled.Store(false)
	cl.req = *req
	if err := st.enqueue(cl); err != nil {
		c.put(cl)
		return Response{}, false, err
	}
	timer := c.getTimer(fastSwitch)
	select {
	case <-cl.done:
		c.putTimer(timer)
		resp, err := c.finishCall(cl)
		return resp, false, err
	case <-done:
		c.putTimer(timer)
		cl.canceled.Store(true)
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			st.recordTimeout(time.Now())
		}
		return Response{}, false, ctx.Err()
	case <-timer.C:
		c.putTimer(timer)
		resp, err := c.fastSwitch(ctx, account, addr, req, tbl, st, cl)
		return resp, true, err
	}
}

func (c *Client) fastSwitch(ctx context.Context, account uuid.UUID, addr string, req *Request, tbl *Table, st *clientStream, cl *call) (Response, error) {
	done := ctx.Done()
	refreshCh := c.startRefresh("", addr, tbl.Version)
	var refreshWait <-chan struct{}
	// For read-only operations, do not wait for the entire table refresh to
	// finish before hedging to a follower (e.g., if a healthy follower already
	// has the same table version while other peers time out).  Keep watching
	// refreshWait and tableWait in the select loop so if refresh (or another
	// caller) discovers a healthy new primary, we switch immediately instead
	// of stranding the call on the blackholed primary.
	if !isReadOnlyOp(req.Op) {
		if refreshCh != nil {
			select {
			case <-cl.done:
				return c.finishCall(cl)
			case <-done:
				cl.canceled.Store(true)
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					st.recordTimeout(time.Now())
				}
				return Response{}, ctx.Err()
			case <-refreshCh:
			}
		}
	} else {
		refreshWait = refreshCh
	}

	hasNewPrimary := func(skipAddr string) bool {
		cur := c.table.Load()
		if cur == nil || cur.Version <= tbl.Version {
			return false
		}
		shard := cur.ShardOf(account)
		if shard < 0 {
			return false
		}
		pAddr := cur.Nodes[cur.Shards[shard].Primary].Addr
		return pAddr != "" && pAddr != addr && pAddr != skipAddr
	}

	seenVersion := tbl.Version
	if cur := c.table.Load(); cur != nil && cur.Version > seenVersion {
		seenVersion = cur.Version
	}
	tableWait := c.tableUpdatedCh(seenVersion)

	altAddr, altPeer, isFailover, ok := c.fastSwitchTarget(c.table.Load(), tbl.Version, account, req.Op, addr)
	if ok && !isFailover && !c.takeHedgeToken() {
		ok = false
	}
	if !ok {
		for {
			if hasNewPrimary("") {
				cl.canceled.Store(true)
				return Response{}, errStreamDown
			}
			select {
			case <-cl.done:
				return c.finishCall(cl)
			case <-refreshWait:
				refreshWait = nil
				if hasNewPrimary("") {
					cl.canceled.Store(true)
					return Response{}, errStreamDown
				}
			case <-tableWait:
				if cur := c.table.Load(); cur != nil && cur.Version > seenVersion {
					seenVersion = cur.Version
				}
				tableWait = c.tableUpdatedCh(seenVersion)
				if hasNewPrimary("") {
					cl.canceled.Store(true)
					return Response{}, errStreamDown
				}
			case <-done:
				cl.canceled.Store(true)
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					st.recordTimeout(time.Now())
				}
				return Response{}, ctx.Err()
			}
		}
	}

	c.metrics.retries[retryFastSwitch].Add(1)

	// Clone only on the <0.01% hedged path so the fast path pays zero extra
	// allocations while a losing hedged attempt can never race caller reuse.
	altReq := cloneRequest(req)

	type sendResult struct {
		resp Response
		err  error
	}
	altCtx, altCancel := context.WithCancel(ctx)
	defer altCancel()
	altCh := make(chan sendResult, 1)
	go func() {
		resp, err := c.send(altCtx, altAddr, altPeer, &altReq)
		altCh <- sendResult{resp: resp, err: err}
	}()

	clDone := cl.done
	var clErr error
	var altWait <-chan sendResult = altCh
	for {
		select {
		case <-clDone:
			clDone = nil
			resp, err := c.finishCall(cl)
			if isUsableResponse(resp, err) || altWait == nil {
				altCancel()
				return resp, err
			}
			clErr = err
		case alt := <-altWait:
			altWait = nil
			if isUsableResponse(alt.resp, alt.err) {
				if clDone != nil {
					cl.canceled.Store(true)
				}
				return alt.resp, nil
			}
			// If the alternate peer explicitly redirects us to a different
			// primary, return that hint immediately so do() follows it.
			if alt.err == nil && alt.resp.Err != nil && alt.resp.Err.NotPrimary != nil &&
				alt.resp.Err.NotPrimary.Addr != "" && alt.resp.Err.NotPrimary.Addr != addr {
				if clDone != nil {
					cl.canceled.Store(true)
				}
				return alt.resp, nil
			}
			if clDone == nil {
				// Preserve a primary stream error over an alternate's ErrQueueFull
				// so do() still refreshes the table on the next attempt.
				if errors.Is(alt.err, ErrQueueFull) && clErr != nil && !errors.Is(clErr, ErrQueueFull) {
					return Response{}, clErr
				}
				return alt.resp, alt.err
			}
			// Alternate failed while original is still pending: if refresh
			// already found a new primary (even altAddr, which may just need a
			// fresh stream), return so do() retries it immediately.
			if hasNewPrimary("") {
				cl.canceled.Store(true)
				return Response{}, errStreamDown
			}
		case <-refreshWait:
			refreshWait = nil
			// Refresh finished with a new primary distinct from addr (and
			// distinct from altAddr if alt is still running): hand back to
			// do() to send immediately to the newly discovered primary.
			skip := ""
			if altWait != nil {
				skip = altAddr
			}
			if hasNewPrimary(skip) {
				altCancel()
				if clDone != nil {
					cl.canceled.Store(true)
				}
				return Response{}, errStreamDown
			}
		case <-tableWait:
			if cur := c.table.Load(); cur != nil && cur.Version > seenVersion {
				seenVersion = cur.Version
			}
			tableWait = c.tableUpdatedCh(seenVersion)
			skip := ""
			if altWait != nil {
				skip = altAddr
			}
			if hasNewPrimary(skip) {
				altCancel()
				if clDone != nil {
					cl.canceled.Store(true)
				}
				return Response{}, errStreamDown
			}
		case <-done:
			altCancel()
			if clDone != nil {
				cl.canceled.Store(true)
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					st.recordTimeout(time.Now())
				}
			}
			return Response{}, ctx.Err()
		}
	}
}

func (c *Client) finishCall(cl *call) (Response, error) {
	if cl.down {
		c.put(cl)
		return Response{}, errStreamDown
	}
	resp := cl.resp
	c.put(cl)
	return resp, nil
}

func isUsableResponse(resp Response, err error) bool {
	return err == nil && (resp.Err == nil || resp.Err.NotPrimary == nil)
}

func isReadOnlyOp(op Op) bool {
	return op == OpCheck || op == OpGetCapacity
}

// fastSwitchTarget picks an alternate node for a stalled call: the new primary
// if the table advanced past prevVersion and moved the shard off primaryAddr
// (isFailover=true), or an in-sync follower replica for read-only operations
// (isFailover=false).  Mutations never hedge to a non-primary or back to the
// same primary so overload cannot amplify traffic.
func (c *Client) fastSwitchTarget(tbl *Table, prevVersion uint64, account uuid.UUID, op Op, primaryAddr string) (addr string, peer ProtocolRange, isFailover bool, ok bool) {
	if tbl == nil {
		return "", ProtocolRange{}, false, false
	}
	shard := tbl.ShardOf(account)
	if shard < 0 {
		return "", ProtocolRange{}, false, false
	}
	row := tbl.Shards[shard]
	if tbl.Version > prevVersion {
		if info := tbl.Nodes[row.Primary]; info.Addr != "" && info.Addr != primaryAddr {
			return info.Addr, info.Protocols, true, true
		}
	}
	if !isReadOnlyOp(op) {
		return "", ProtocolRange{}, false, false
	}
	if len(row.InSync) > 0 {
		start := int(c.next.Add(1) % uint64(len(row.InSync)))
		for i := range row.InSync {
			name := row.InSync[(start+i)%len(row.InSync)]
			if info := tbl.Nodes[name]; info.Addr != "" && info.Addr != primaryAddr {
				return info.Addr, info.Protocols, false, true
			}
		}
	}
	return "", ProtocolRange{}, false, false
}

func (c *Client) creditHedgeBudget() {
	for {
		cur := c.hedgeTokens.Load()
		if cur >= hedgeBudgetMax {
			return
		}
		if c.hedgeTokens.CompareAndSwap(cur, cur+1) {
			return
		}
	}
}

func (c *Client) takeHedgeToken() bool {
	for {
		cur := c.hedgeTokens.Load()
		if cur < hedgeBudgetCost {
			return false
		}
		if c.hedgeTokens.CompareAndSwap(cur, cur-hedgeBudgetCost) {
			return true
		}
	}
}

func (c *Client) put(cl *call) {
	cl.req, cl.resp, cl.down = Request{}, Response{}, false
	c.calls.Put(cl)
}

// fetchTable asks one node for its table.
func (c *Client) fetchTable(ctx context.Context, addr string) (*Table, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	s, err := c.cfg.Transport.Dial(ctx, addr)
	if err != nil {
		return nil, err
	}
	// the close also ends the receive when ctx ends first.
	stop := context.AfterFunc(ctx, func() { _ = s.Close() })
	defer stop()
	defer s.Close()
	if err := s.Send(TableRequest{}); err != nil {
		return nil, err
	}
	m, err := s.Recv()
	if err != nil {
		return nil, err
	}
	r, ok := m.(TableReply)
	if !ok || r.Table == nil {
		return nil, fmt.Errorf("cluster: %s sent no table", addr)
	}
	return r.Table, nil
}

// startRefresh kicks off an asynchronous singleflight table refresh on a
// bounded detached context and returns a channel closed when it finishes, or
// nil if no refresh was started.
func (c *Client) startRefresh(hint, failedAddr string, have uint64) <-chan struct{} {
	if c.closed.Load() {
		return nil
	}
	if cur := c.table.Load(); cur != nil && cur.Version > have {
		return nil
	}
	c.refreshMu.Lock()
	cur := c.table.Load()
	if cur != nil && cur.Version > have {
		c.refreshMu.Unlock()
		return nil
	}
	if c.refreshCh == nil {
		// After a refresh that found no newer table, enforce the full
		// RetryBackoff cooldown so repeated NotPrimary/stale misses cannot
		// storm peers with TableRequests.  When the table IS actively
		// advancing during a rolling deploy, still keep a small 2ms floor.
		cooldown := c.cfg.RetryBackoff
		if c.lastRefreshUpdated {
			cooldown = min(cooldown, minRefreshInterval)
		}
		if time.Since(c.lastRefresh) < cooldown {
			c.refreshMu.Unlock()
			return nil
		}
		ch := make(chan struct{})
		c.refreshCh = ch
		prevVersion := uint64(0)
		if cur != nil {
			prevVersion = cur.Version
		}
		go func() {
			defer func() {
				c.refreshMu.Lock()
				if c.bgCtx.Err() == nil {
					c.lastRefresh = time.Now()
					after := c.table.Load()
					c.lastRefreshUpdated = after != nil && after.Version > prevVersion
				}
				c.refreshCh = nil
				c.refreshMu.Unlock()
				close(ch)
			}()
			rctx, cancel := context.WithTimeout(c.bgCtx, defaultRefreshTimeout)
			defer cancel()
			c.doRefresh(rctx, hint, failedAddr, cur)
		}()
	}
	ch := c.refreshCh
	c.refreshMu.Unlock()
	return ch
}

// refresh looks for a table newer than version have, at hint first, then live
// nodes from the current table, then static seeds (deferring failedAddr to
// last).  the lookup runs on a bounded detached context so refreshMu is never
// held across network dials and short-deadline callers cannot abort or poison
// the refresh for others.
func (c *Client) refresh(ctx context.Context, hint, failedAddr string, have uint64) {
	ch := c.startRefresh(hint, failedAddr, have)
	if ch == nil {
		return
	}
	select {
	case <-ch:
	case <-ctx.Done():
	}
}

func (c *Client) doRefresh(ctx context.Context, hint, failedAddr string, cur *Table) {
	asked := make(map[string]bool, len(c.cfg.Seeds)+4)
	addUnique := func(dst []string, addr string) []string {
		if addr == "" || addr == failedAddr || asked[addr] {
			return dst
		}
		asked[addr] = true
		return append(dst, addr)
	}

	// Prefer live addresses from the current table before static seeds so
	// rotated/dead seed IPs cannot stall refreshes on long-lived clients.
	liveAddrs := make([]string, 0, 8)
	liveAddrs = addUnique(liveAddrs, hint)
	if cur != nil {
		for _, n := range cur.Nodes {
			liveAddrs = addUnique(liveAddrs, n.Addr)
		}
	}
	seedAddrs := make([]string, 0, len(c.cfg.Seeds))
	for _, s := range c.cfg.Seeds {
		seedAddrs = addUnique(seedAddrs, s)
	}

	anyAnswered := false
	probeList := func(addrs []string, hasMoreLists bool) bool {
		for start := 0; start < len(addrs); start += refreshFanout {
			if ctx.Err() != nil {
				return false
			}
			end := min(start+refreshFanout, len(addrs))
			wave := addrs[start:end]
			waveTimeout := time.Second
			if anyAnswered || end < len(addrs) || hasMoreLists {
				waveTimeout = refreshWaveTimeout
			}
			if len(wave) == 1 {
				wctx, cancel := context.WithTimeout(ctx, waveTimeout)
				tbl, err := c.fetchTable(wctx, wave[0])
				cancel()
				if err == nil && len(tbl.Shards) > 0 {
					anyAnswered = true
					if cur == nil || tbl.Version > cur.Version {
						c.storeTable(tbl)
						c.pruneConns(tbl)
						c.metrics.refreshes[refreshUpdated].Add(1)
						return true
					}
				}
				continue
			}

			waveCtx, cancel := context.WithTimeout(ctx, waveTimeout)
			resCh := make(chan *Table, len(wave))
			for _, addr := range wave {
				go func(addr string) {
					tbl, err := c.fetchTable(waveCtx, addr)
					if err != nil || len(tbl.Shards) == 0 {
						resCh <- nil
						return
					}
					resCh <- tbl
				}(addr)
			}
			var answeredTimer *time.Timer
			var answeredC <-chan time.Time
			for range len(wave) {
				select {
				case tbl := <-resCh:
					if tbl != nil {
						anyAnswered = true
						if cur == nil || tbl.Version > cur.Version {
							if answeredTimer != nil {
								answeredTimer.Stop()
							}
							cancel()
							c.storeTable(tbl)
							c.pruneConns(tbl)
							c.metrics.refreshes[refreshUpdated].Add(1)
							return true
						}
						// Once a peer has answered with a valid table, bound
						// waiting on any remaining slow/blackholed peers in
						// this wave to refreshWaveTimeout instead of 1s.
						if answeredTimer == nil && waveTimeout > refreshWaveTimeout {
							answeredTimer = time.NewTimer(refreshWaveTimeout)
							answeredC = answeredTimer.C
						}
					}
				case <-answeredC:
					goto nextWave
				case <-waveCtx.Done():
					goto nextWave
				}
			}
		nextWave:
			if answeredTimer != nil {
				answeredTimer.Stop()
			}
			cancel()
		}
		return false
	}

	if probeList(liveAddrs, len(seedAddrs) > 0) {
		return
	}
	// Only probe static seeds or failedAddr when no live peer in cur.Nodes
	// answered at all, so dead static seeds cannot stall singleflight refreshes.
	if !anyAnswered && probeList(seedAddrs, false) {
		return
	}
	if !anyAnswered && failedAddr != "" && ctx.Err() == nil {
		if tbl, err := c.fetchTable(ctx, failedAddr); err == nil && len(tbl.Shards) > 0 && (cur == nil || tbl.Version > cur.Version) {
			c.storeTable(tbl)
			c.pruneConns(tbl)
			c.metrics.refreshes[refreshUpdated].Add(1)
			return
		}
	}
	c.metrics.refreshes[refreshNotFound].Add(1)
}

// pruneConns removes cached connection pools for addresses that are no longer
// in tbl.Nodes and closes any open streams on them.
func (c *Client) pruneConns(tbl *Table) {
	if tbl == nil || len(tbl.Nodes) == 0 {
		return
	}
	live := make(map[string]struct{}, len(tbl.Nodes))
	for _, n := range tbl.Nodes {
		if n.Addr != "" {
			live[n.Addr] = struct{}{}
		}
	}
	var removed []*clientConn
	c.connMu.Lock()
	old := *c.conns.Load()
	for addr := range old {
		if _, ok := live[addr]; !ok {
			removed = append(removed, old[addr])
		}
	}
	if len(removed) > 0 {
		kept := make(map[string]*clientConn, len(old)-len(removed))
		for addr, cn := range old {
			if _, ok := live[addr]; ok {
				kept[addr] = cn
			}
		}
		c.conns.Store(&kept)
	}
	c.connMu.Unlock()
	for _, cn := range removed {
		for i := range cn.slots {
			if st := cn.slots[i].st.Load(); st != nil {
				st.fail()
			}
		}
	}
}

// do sends one request to the primary of the account's shard.  a broken
// stream, a refused dial and a not-primary answer make it look for a newer
// table and send again, until ctx ends.  every other answer is returned.
func (c *Client) do(ctx context.Context, account uuid.UUID, req *Request) (Response, errs.InternalError) {
	last := errors.New("no table")
	var start time.Time
	if rand.Uint32()%clientSampleEvery == 0 {
		start = time.Now()
	}
	op := min(int(req.Op), len(opNames)-1)
	backoff := c.cfg.RetryBackoff
	notPrimaryBackoff := min(c.cfg.RetryBackoff, handoffRetryBackoff)
	maxBackoff := max(c.cfg.RetryBackoff, maxRetryBackoff)
	switched := false
	var hintAddr string
	var hintPeer ProtocolRange
	usedHint := false
	for {
		if c.closed.Load() {
			c.metrics.unavailable[op].Add(1)
			return Response{}, errs.Wrap(0, true, "%w", errClientClosed)
		}
		var have uint64
		hint := ""
		failedAddr := ""
		retry := retryNoTable
		tbl := c.table.Load()
		if tbl != nil && req.Op == OpAddLeaseConstraints && tbl.ActiveProtocol() < leaseConstraintsProtocol {
			// Refresh in the background so dispatch can use the existing path during rollout.
			c.startRefresh("", "", tbl.Version)
			return Response{}, errs.Wrap(0, false, "%w", constraintapi.ErrAddLeaseConstraintsUnsupported)
		}
		var targetAddr string
		var targetPeer ProtocolRange
		if tbl != nil {
			have = tbl.Version
		}
		fromHint := false
		if hintAddr != "" {
			targetAddr, targetPeer = hintAddr, hintPeer
			hintAddr = ""
			fromHint = true
		} else if tbl != nil {
			if shard := tbl.ShardOf(account); shard >= 0 {
				row := tbl.Shards[shard]
				if info := tbl.Nodes[row.Primary]; info.Addr != "" {
					targetAddr, targetPeer = info.Addr, info.Protocols
				} else {
					last = fmt.Errorf("shard %d has no primary", shard)
					retry = retryNoPrimary
				}
			}
		}
		if targetAddr != "" {
			var resp Response
			var err error
			if !switched && !fromHint {
				var didSwitch bool
				resp, didSwitch, err = c.sendFastSwitch(ctx, account, tbl, targetAddr, targetPeer, req)
				if didSwitch {
					switched = true
				}
			} else {
				resp, err = c.send(ctx, targetAddr, targetPeer, req)
			}
			switch {
			case errors.Is(err, ErrQueueFull):
				last = err
				retry = retryQueueFull
			case err != nil:
				last = err
				failedAddr = targetAddr
				retry = retrySendFailed
			case resp.Err == nil || resp.Err.NotPrimary == nil:
				c.creditHedgeBudget()
				if !start.IsZero() {
					c.metrics.duration[op].Observe(metrics.ConstraintStoreLatencyBoundaries, time.Since(start).Microseconds())
				}
				return resp, nil
			default:
				last = resp.Err.NotPrimary
				retry = retryNotPrimary
				if npAddr := resp.Err.NotPrimary.Addr; npAddr != "" && npAddr != targetAddr {
					hint = npAddr
					// Allow at most one immediate redirect per table version
					// before falling back to normal refresh + backoff so two
					// peers cannot ping-pong A -> B -> A during a handoff.
					if ctx.Err() == nil && !usedHint {
						if npPeer, ok := nodeProtocolsByAddr(tbl, npAddr); ok {
							c.metrics.retries[retryNotPrimary].Add(1)
							c.startRefresh(npAddr, "", have)
							hintAddr, hintPeer = npAddr, npPeer
							usedHint = true
							continue
						}
					}
				}
			}
		}
		c.metrics.retries[retry].Add(1)
		switch {
		case retry == retryQueueFull:
			// the table is right.  a refresh only adds load.
		case ctx.Err() == nil:
			c.refresh(ctx, hint, failedAddr, have)
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			// Kick off a detached refresh so subsequent callers discover a
			// failover even when individual callers time out.
			c.startRefresh(hint, failedAddr, have)
		}
		if ctx.Err() == nil {
			if tbl := c.table.Load(); tbl != nil && tbl.Version > have {
				backoff = c.cfg.RetryBackoff
				notPrimaryBackoff = min(c.cfg.RetryBackoff, handoffRetryBackoff)
				usedHint = false
				continue
			}
		}
		curBackoff := backoff
		if retry == retryNotPrimary {
			curBackoff = notPrimaryBackoff
			notPrimaryBackoff = min(notPrimaryBackoff*2, maxBackoff)
		} else {
			backoff = min(backoff*2, maxBackoff)
		}
		half := curBackoff / 2
		wait := half + time.Duration(rand.Int64N(int64(curBackoff-half)+1))
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			c.metrics.unavailable[op].Add(1)
			if retry == retryQueueFull {
				return Response{}, errs.Wrap(0, true, "cluster: the primary is overloaded: %w: %w", ctx.Err(), last)
			}
			return Response{}, errs.Wrap(0, true, "cluster: no answer from a primary: %w: last error: %v", ctx.Err(), last)
		}
	}
}

func nodeProtocolsByAddr(tbl *Table, addr string) (ProtocolRange, bool) {
	if tbl == nil {
		return ProtocolRange{}, false
	}
	for _, n := range tbl.Nodes {
		if n.Addr == addr {
			return n.Protocols, true
		}
	}
	return ProtocolRange{}, false
}

func cloneRequest(req *Request) Request {
	if req == nil {
		return Request{}
	}
	cp := *req
	if req.Acquire != nil {
		a := *req.Acquire
		a.Configuration = cloneConstraintConfig(a.Configuration)
		a.Constraints = cloneConstraintItems(a.Constraints)
		a.LeaseIdempotencyKeys = slices.Clone(a.LeaseIdempotencyKeys)
		a.LeaseRunIDs = maps.Clone(a.LeaseRunIDs)
		cp.Acquire = &a
	}
	if req.Extend != nil {
		e := *req.Extend
		cp.Extend = &e
		cp.LeaseConstraints = cloneConstraintItems(req.LeaseConstraints)
	}
	if req.Release != nil {
		r := *req.Release
		cp.Release = &r
	}
	if req.Check != nil {
		ch := *req.Check
		ch.Configuration = cloneConstraintConfig(ch.Configuration)
		ch.Constraints = cloneConstraintItems(ch.Constraints)
		cp.Check = &ch
	}
	if req.Semaphore != nil {
		s := *req.Semaphore
		cp.Semaphore = &s
	}
	return cp
}

func cloneConstraintConfig(cfg constraintapi.ConstraintConfig) constraintapi.ConstraintConfig {
	cfg.RateLimit = slices.Clone(cfg.RateLimit)
	cfg.Concurrency.CustomConcurrencyKeys = slices.Clone(cfg.Concurrency.CustomConcurrencyKeys)
	cfg.Throttle = slices.Clone(cfg.Throttle)
	cfg.Semaphores = slices.Clone(cfg.Semaphores)
	return cfg
}

func cloneConstraintItems(items []constraintapi.ConstraintItem) []constraintapi.ConstraintItem {
	if len(items) == 0 {
		return nil
	}
	out := make([]constraintapi.ConstraintItem, len(items))
	for i, ci := range items {
		if ci.Concurrency != nil {
			v := *ci.Concurrency
			ci.Concurrency = &v
		}
		if ci.Throttle != nil {
			v := *ci.Throttle
			ci.Throttle = &v
		}
		if ci.RateLimit != nil {
			v := *ci.RateLimit
			ci.RateLimit = &v
		}
		if ci.Semaphore != nil {
			v := *ci.Semaphore
			ci.Semaphore = &v
		}
		out[i] = ci
	}
	return out
}

// internalError is the error of an answered request.
func internalError(e *ResponseError) errs.InternalError {
	return errs.Wrap(0, e.Retryable, "%s", e.Message)
}

// Check implements constraintapi.CapacityManager.
func (c *Client) Check(ctx context.Context, req *constraintapi.CapacityCheckRequest) (*constraintapi.CapacityCheckResponse, errs.UserError, errs.InternalError) {
	resp, err := c.do(ctx, req.AccountID, &Request{
		Op:    OpCheck,
		Check: req,
	})
	if err != nil {
		return nil, nil, err
	}
	if e := resp.Err; e != nil {
		if e.User {
			return nil, errs.WrapUser(0, e.Retryable, "%s", e.Message), nil
		}
		return nil, nil, internalError(e)
	}
	return resp.Check, nil, nil
}

// Acquire implements constraintapi.CapacityManager.
func (c *Client) Acquire(ctx context.Context, req *constraintapi.CapacityAcquireRequest) (*constraintapi.CapacityAcquireResponse, errs.InternalError) {
	resp, err := c.do(ctx, req.AccountID, &Request{
		Op:      OpAcquire,
		Acquire: req,
	})
	if err != nil {
		return nil, err
	}
	if resp.Err != nil {
		return nil, internalError(resp.Err)
	}
	return resp.Acquire, nil
}

// ExtendLease implements constraintapi.CapacityManager.
func (c *Client) ExtendLease(ctx context.Context, req *constraintapi.CapacityExtendLeaseRequest) (*constraintapi.CapacityExtendLeaseResponse, errs.InternalError) {
	resp, err := c.do(ctx, req.AccountID, &Request{
		Op:     OpExtend,
		Extend: req,
	})
	if err != nil {
		return nil, err
	}
	if resp.Err != nil {
		return nil, internalError(resp.Err)
	}
	return resp.Extend, nil
}

// AddLeaseConstraints implements constraintapi.LeaseConstraintAdder.
func (c *Client) AddLeaseConstraints(ctx context.Context, req *constraintapi.CapacityExtendLeaseRequest, constraints []constraintapi.ConstraintItem) (*constraintapi.CapacityExtendLeaseResponse, []constraintapi.ConstraintItem, errs.InternalError) {
	if err := constraintapi.ValidateLeaseConstraints(req.AccountID, constraints); err != nil {
		return nil, nil, errs.Wrap(0, false, "%w", err)
	}
	resp, err := c.do(ctx, req.AccountID, &Request{
		Op:               OpAddLeaseConstraints,
		Extend:           req,
		LeaseConstraints: constraints,
	})
	if err != nil {
		return nil, nil, err
	}
	if resp.Err != nil {
		if resp.Err.Message == constraintapi.ErrAddLeaseConstraintsUnsupported.Error() {
			return nil, nil, errs.Wrap(0, false, "%w", constraintapi.ErrAddLeaseConstraintsUnsupported)
		}
		return nil, nil, internalError(resp.Err)
	}
	return resp.Extend, resp.ExhaustedLeaseConstraints, nil
}

// Release implements constraintapi.CapacityManager.
func (c *Client) Release(ctx context.Context, req *constraintapi.CapacityReleaseRequest) (*constraintapi.CapacityReleaseResponse, errs.InternalError) {
	resp, err := c.do(ctx, req.AccountID, &Request{
		Op:      OpRelease,
		Release: req,
	})
	if err != nil {
		return nil, err
	}
	if resp.Err != nil {
		return nil, internalError(resp.Err)
	}
	return resp.Release, nil
}

// semaphore runs one SemaphoreManager call.
func (c *Client) semaphore(ctx context.Context, op Op, args *SemaphoreArgs) (*SemaphoreResult, error) {
	resp, err := c.do(ctx, args.AccountID, &Request{
		Op:        op,
		Semaphore: args,
	})
	if err != nil {
		return nil, err
	}
	if resp.Err != nil {
		return nil, internalError(resp.Err)
	}
	if resp.Semaphore == nil {
		return nil, errs.Wrap(0, false, "cluster: semaphore answer has no body")
	}
	return resp.Semaphore, nil
}

// SetCapacity implements constraintapi.SemaphoreManager.
func (c *Client) SetCapacity(ctx context.Context, accountID uuid.UUID, name, idempotencyKey string, capacity int64) (constraintapi.SetResult, error) {
	res, err := c.semaphore(ctx, OpSetCapacity, &SemaphoreArgs{
		AccountID:      accountID,
		Name:           name,
		IdempotencyKey: idempotencyKey,
		Value:          capacity,
	})
	if err != nil {
		return constraintapi.SetResult{}, err
	}
	return constraintapi.SetResult{
		Applied:  res.Applied,
		Capacity: res.Capacity,
	}, nil
}

// AdjustCapacity implements constraintapi.SemaphoreManager.
func (c *Client) AdjustCapacity(ctx context.Context, accountID uuid.UUID, name, idempotencyKey string, delta int64) (constraintapi.AdjustResult, error) {
	res, err := c.semaphore(ctx, OpAdjustCapacity, &SemaphoreArgs{
		AccountID:      accountID,
		Name:           name,
		IdempotencyKey: idempotencyKey,
		Value:          delta,
	})
	if err != nil {
		return constraintapi.AdjustResult{}, err
	}
	return constraintapi.AdjustResult{
		Applied:  res.Applied,
		Capacity: res.Capacity,
	}, nil
}

// GetCapacity implements constraintapi.SemaphoreManager.
func (c *Client) GetCapacity(ctx context.Context, accountID uuid.UUID, name, evaluatedKeyHash string) (capacity int64, usage int64, err error) {
	res, err := c.semaphore(ctx, OpGetCapacity, &SemaphoreArgs{
		AccountID:        accountID,
		Name:             name,
		EvaluatedKeyHash: evaluatedKeyHash,
	})
	if err != nil {
		return 0, 0, err
	}
	return res.Capacity, res.Usage, nil
}

// ReleaseSemaphore implements constraintapi.SemaphoreManager.
func (c *Client) ReleaseSemaphore(ctx context.Context, accountID uuid.UUID, name, evaluatedKeyHash, idempotencyKey string, weight int64) error {
	_, err := c.semaphore(ctx, OpReleaseSemaphore, &SemaphoreArgs{
		AccountID:        accountID,
		Name:             name,
		EvaluatedKeyHash: evaluatedKeyHash,
		IdempotencyKey:   idempotencyKey,
		Value:            weight,
	})
	return err
}
