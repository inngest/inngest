package tcp

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/clusternet"
	"github.com/inngest/inngest/pkg/logger"
)

const refusalLogMessage = "tcp: refused a connection; check the auth token and TLS certificates of the peer"

// Handler processes an inbound RPC request and returns the response message ID
// and payload (or an error that is sent back to the caller as a RemoteError).
// The input payload slice is only valid until Handler returns and must be
// cloned if retained past return.
type Handler func(ctx context.Context, msgID uint8, payload []byte) (respMsgID uint8, respPayload []byte, err error)

// PooledHandler processes an inbound RPC request and may return a pooled
// response buffer (respBuf) paired with a release callback (typically a
// package-level pool release function to avoid closure allocations).
// Transport invokes release(respBuf) after respPayload has been copied into
// the outbound frame buffer (or immediately if the request is canceled or
// errors out). The input payload slice is only valid until PooledHandler
// returns.
type PooledHandler func(ctx context.Context, msgID uint8, payload []byte) (respMsgID uint8, respPayload []byte, respBuf *[]byte, release func(*[]byte), err error)

// Config configures a Transport instance. Zero values use safe defaults.
type Config struct {
	ControlStreamsPerNode      int
	BulkStreamsPerNode         int
	DialTimeout                time.Duration
	ReadTimeout                time.Duration
	WriteTimeout               time.Duration
	MaxSmallFrameBytes         int
	MaxBulkFrameBytes          int
	BulkChunkThreshold         int
	BulkChunkSize              int
	TLSConfig                  *tls.Config
	ServerTLSConfig            *tls.Config
	ClientTLSConfig            *tls.Config
	AuthToken                  string
	AcceptedAuthTokens         []string
	LoopbackOnly               bool
	Logger                     logger.Logger
	MaxConcurrentHandlers      int
	MaxConcurrentReplHandlers  int
	MaxConcurrentCoordHandlers int
	MaxConcurrentWatchHandlers int
	MaxConcurrentBulkHandlers  int
	// MaxNodeBulkRecvBytes bounds total in-flight bulk receive memory
	// (reassembly + pending + active handlers) across all server streams and
	// peers on this Transport. Zero uses defaultMaxNodeBulkRecvBytes (256 MiB).
	MaxNodeBulkRecvBytes int64
	// MinProtocolVersion and MaxProtocolVersion bound the wire protocol version
	// range advertised and accepted during stream handshakes. Zero defaults to
	// MinProtocolVersion and MaxProtocolVersion respectively.
	MinProtocolVersion uint8
	MaxProtocolVersion uint8
	// Capabilities is the 64-bit capability bitmask advertised during stream
	// handshakes. Zero defaults to DefaultCapabilities unless
	// DisableDefaultCapabilities is true.
	Capabilities               uint64
	DisableDefaultCapabilities bool
}

func (c Config) withDefaults() Config {
	if c.ControlStreamsPerNode <= 0 {
		c.ControlStreamsPerNode = DefaultControlStreamsPerNode
	}
	if c.BulkStreamsPerNode <= 0 {
		c.BulkStreamsPerNode = DefaultBulkStreamsPerNode
	}
	if c.DialTimeout <= 0 {
		c.DialTimeout = defaultDialTimeout
	}
	if c.ReadTimeout <= 0 {
		c.ReadTimeout = defaultReadTimeout
	}
	if c.WriteTimeout <= 0 {
		c.WriteTimeout = defaultWriteTimeout
	}
	if c.MaxSmallFrameBytes <= 0 {
		c.MaxSmallFrameBytes = MaxSmallFrameBytes
	}
	if c.MaxBulkFrameBytes <= 0 {
		c.MaxBulkFrameBytes = MaxBulkFrameBytes
	}
	if c.BulkChunkThreshold <= 0 {
		c.BulkChunkThreshold = BulkChunkThreshold
	}
	if c.BulkChunkSize <= 0 {
		c.BulkChunkSize = BulkChunkSize
	}
	if c.MaxConcurrentHandlers <= 0 {
		c.MaxConcurrentHandlers = defaultMaxConcurrentHandlers
	}
	if c.MaxConcurrentReplHandlers <= 0 {
		c.MaxConcurrentReplHandlers = max(defaultMaxConcurrentReplHandlers, c.MaxConcurrentHandlers/4)
	}
	if c.MaxConcurrentCoordHandlers <= 0 {
		c.MaxConcurrentCoordHandlers = defaultMaxConcurrentCoordHandlers
	}
	if c.MaxConcurrentWatchHandlers <= 0 {
		c.MaxConcurrentWatchHandlers = defaultMaxConcurrentHandlers
	}
	if c.MaxConcurrentBulkHandlers <= 0 {
		c.MaxConcurrentBulkHandlers = min(c.MaxConcurrentHandlers, defaultMaxConcurrentBulkHandlers)
	}
	if c.MaxNodeBulkRecvBytes <= 0 {
		c.MaxNodeBulkRecvBytes = defaultMaxNodeBulkRecvBytes
	}
	if c.MinProtocolVersion == 0 {
		c.MinProtocolVersion = MinProtocolVersion
	}
	if c.MaxProtocolVersion == 0 {
		c.MaxProtocolVersion = max(MaxProtocolVersion, c.MinProtocolVersion)
	}
	if c.Capabilities == 0 && !c.DisableDefaultCapabilities {
		c.Capabilities = DefaultCapabilities
	}
	return c
}

// Stats reports cumulative counters and live stream counts for a Transport.
type Stats struct {
	ControlRequests uint64
	BulkRequests    uint64
	ChunksSent      uint64
	ChunksRecv      uint64
	BytesSent       uint64
	BytesRecv       uint64
	ActiveStreams   int64
	Errors          uint64
}

type dialAttempt struct {
	done   chan struct{}
	cs     *clientStream
	err    error
	ctxErr bool
}

type streamSlot struct {
	mu      sync.Mutex
	stream  atomic.Pointer[clientStream]
	dialing *dialAttempt
}

type peerPool struct {
	control []streamSlot
	bulk    []streamSlot
	ctrlIdx atomic.Uint64
	bulkIdx atomic.Uint64

	failMu        sync.Mutex
	cooldownUntil time.Time
	lastDialErr   error
}

func newPeerPool(controlStreams, bulkStreams int) *peerPool {
	return &peerPool{
		control: make([]streamSlot, controlStreams),
		bulk:    make([]streamSlot, bulkStreams),
	}
}

func (p *peerPool) recordDialFailure(err error) {
	p.failMu.Lock()
	p.cooldownUntil = time.Now().Add(dialFailureCooldown)
	p.lastDialErr = err
	p.failMu.Unlock()
}

func (p *peerPool) clearDialFailure() {
	p.failMu.Lock()
	p.cooldownUntil = time.Time{}
	p.lastDialErr = nil
	p.failMu.Unlock()
}

func (p *peerPool) checkDialCooldown() error {
	p.failMu.Lock()
	var err error
	if !p.cooldownUntil.IsZero() && time.Now().Before(p.cooldownUntil) {
		err = p.lastDialErr
	}
	p.failMu.Unlock()
	return err
}

// Transport manages a dual-lane TCP server listener and per-peer client stream
// pools for control and bulk traffic.
type Transport struct {
	cfg                Config
	serverTLSCfg       *tls.Config
	clientTLSCfg       *tls.Config
	authDigests        [][sha256.Size]byte
	refusals           *clusternet.RefusalLog
	controlHandlerSem  chan struct{}
	replHandlerSem     chan struct{}
	coordHandlerSem    chan struct{}
	watches            watchPool
	bulkHandlerSem     chan struct{}
	replBulkHandlerSem chan struct{}
	nodeBulkRecvBudget *nodeBulkRecvBudget
	handlers           *handlerPool

	baseCtx    context.Context
	baseCancel context.CancelFunc
	closed     atomic.Bool
	closeOnce  sync.Once

	stats transportStats

	peersMu sync.RWMutex
	peers   map[string]*peerPool

	srvMu             sync.Mutex
	ln                net.Listener
	lnDone            chan struct{}
	preHandshakeConns map[net.Conn]struct{}
	srvStreams        map[*serverStream]struct{}

	wg sync.WaitGroup
}

// New creates a new dual-lane TCP Transport with defaults applied to zero
// fields of cfg.
func New(cfg Config) *Transport {
	cfg = cfg.withDefaults()
	ctx, cancel := context.WithCancel(context.Background())
	serverTLS := cfg.ServerTLSConfig
	if serverTLS == nil {
		serverTLS = cfg.TLSConfig
	}
	clientTLS := cfg.ClientTLSConfig
	if clientTLS == nil {
		clientTLS = cfg.TLSConfig
	}
	replBulkCap := min(cfg.MaxConcurrentReplHandlers, cfg.MaxConcurrentBulkHandlers)
	t := &Transport{
		cfg:                cfg,
		serverTLSCfg:       CloneTLSConfig(serverTLS),
		clientTLSCfg:       CloneTLSConfig(clientTLS),
		authDigests:        clusternet.PasswordDigests(cfg.AuthToken, cfg.AcceptedAuthTokens),
		refusals:           clusternet.NewRefusalLogWithMessage(cfg.Logger, clusternet.DefaultRefusalLogInterval, refusalLogMessage),
		controlHandlerSem:  make(chan struct{}, cfg.MaxConcurrentHandlers),
		replHandlerSem:     make(chan struct{}, cfg.MaxConcurrentReplHandlers),
		coordHandlerSem:    make(chan struct{}, cfg.MaxConcurrentCoordHandlers),
		bulkHandlerSem:     make(chan struct{}, cfg.MaxConcurrentBulkHandlers),
		replBulkHandlerSem: make(chan struct{}, replBulkCap),
		nodeBulkRecvBudget: newNodeBulkRecvBudget(cfg.MaxNodeBulkRecvBytes),
		handlers:           newHandlerPool(cfg.MaxConcurrentHandlers),
		watches: watchPool{
			slots: make(chan struct{}, cfg.MaxConcurrentWatchHandlers),
			pending: pendingBudget{
				maxCount: cfg.MaxConcurrentWatchHandlers,
				maxBytes: max(4<<20, 16*cfg.MaxSmallFrameBytes),
			},
		},
		baseCtx:           ctx,
		baseCancel:        cancel,
		peers:             make(map[string]*peerPool),
		preHandshakeConns: make(map[net.Conn]struct{}),
		srvStreams:        make(map[*serverStream]struct{}),
	}
	return t
}

func (t *Transport) warnLog(msg string, args ...any) {
	if t.cfg.Logger != nil {
		t.cfg.Logger.Warn(msg, args...)
		return
	}
	slog.Default().Warn(msg, args...)
}

// Listen binds a TCP listener on addr, accepts incoming control and bulk
// streams, performs optional TLS and auth handshakes, and dispatches requests
// concurrently to handler.
func (t *Transport) Listen(addr string, handler Handler) (string, error) {
	if handler == nil {
		return "", errors.New("tcp: handler must not be nil")
	}
	return t.listen(addr, handler, nil)
}

// ListenPooled binds a TCP listener like Listen, dispatching requests to
// handler and invoking its returned release callback after the response bytes
// have been copied onto the wire.
func (t *Transport) ListenPooled(addr string, handler PooledHandler) (string, error) {
	if handler == nil {
		return "", errors.New("tcp: handler must not be nil")
	}
	return t.listen(addr, nil, handler)
}

func (t *Transport) listen(addr string, handler Handler, pooledHandler PooledHandler) (string, error) {
	if t.cfg.LoopbackOnly && !IsLoopbackAddr(addr) {
		return "", fmt.Errorf("%w: listen address %q", ErrLoopbackOnly, addr)
	}
	if t.closed.Load() {
		return "", ErrClosed
	}

	t.srvMu.Lock()
	defer t.srvMu.Unlock()
	if t.closed.Load() {
		return "", ErrClosed
	}
	if t.ln != nil {
		return "", errors.New("tcp: transport is already listening")
	}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return "", err
	}
	t.ln = ln
	t.lnDone = make(chan struct{})

	go t.acceptLoopWithPooled(ln, handler, pooledHandler)
	return ln.Addr().String(), nil
}

const (
	acceptBackoffMin = 10 * time.Millisecond
	acceptBackoffMax = 500 * time.Millisecond
)

func (t *Transport) acceptLoop(ln net.Listener, handler Handler) {
	t.acceptLoopWithPooled(ln, handler, nil)
}

func (t *Transport) acceptLoopWithPooled(ln net.Listener, handler Handler, pooledHandler PooledHandler) {
	defer close(t.lnDone)
	backoff := acceptBackoffMin
	for {
		conn, err := ln.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			if t.closed.Load() {
				return
			}
			t.stats.errors.Add(1)
			t.stats.acceptErrors.Add(1)
			t.stats.setLastAcceptErr(err)
			if allow, suppressed := t.stats.acceptErrLog.allow(tcpWarnLogInterval); allow {
				t.warnLog("tcp: accept failed", "err", err, "backoff", backoff, "suppressed", suppressed)
			}
			timer := time.NewTimer(backoff)
			select {
			case <-timer.C:
			case <-t.baseCtx.Done():
				timer.Stop()
				return
			}
			backoff = min(backoff*2, acceptBackoffMax)
			continue
		}
		backoff = acceptBackoffMin
		if t.cfg.LoopbackOnly && !IsLoopbackNetAddr(conn.RemoteAddr()) {
			_ = conn.Close()
			continue
		}
		t.wg.Add(1)
		go func(c net.Conn) {
			defer t.wg.Done()
			t.handleAcceptedConnWithPooled(c, handler, pooledHandler)
		}(conn)
	}
}

func (t *Transport) handleAcceptedConn(conn net.Conn, handler Handler) {
	t.handleAcceptedConnWithPooled(conn, handler, nil)
}

func (t *Transport) handleAcceptedConnWithPooled(conn net.Conn, handler Handler, pooledHandler PooledHandler) {
	tuneTCPConn(conn, defaultKeepAlivePeriod)

	t.srvMu.Lock()
	if t.closed.Load() {
		t.srvMu.Unlock()
		_ = conn.Close()
		return
	}
	t.preHandshakeConns[conn] = struct{}{}
	t.srvMu.Unlock()

	promoted := false
	defer func() {
		if !promoted {
			t.srvMu.Lock()
			delete(t.preHandshakeConns, conn)
			t.srvMu.Unlock()
		}
	}()

	handshakeTimeout := defaultAuthTimeout
	if t.cfg.DialTimeout > 0 && t.cfg.DialTimeout < handshakeTimeout {
		handshakeTimeout = t.cfg.DialTimeout
	}
	_ = conn.SetDeadline(time.Now().Add(handshakeTimeout))

	out := conn
	if t.serverTLSCfg != nil {
		tc := tls.Server(conn, t.serverTLSCfg)
		if err := tc.HandshakeContext(t.baseCtx); err != nil {
			if !t.closed.Load() {
				t.stats.errors.Add(1)
				t.refusals.Add(conn.RemoteAddr(), fmt.Errorf("TLS handshake: %w", err))
			}
			_ = conn.Close()
			return
		}
		out = tc
	}

	lane, hs, err := serverHandshake(out, t.authDigests, t.cfg.MinProtocolVersion, t.cfg.MaxProtocolVersion, t.cfg.Capabilities)
	if err != nil {
		if !t.closed.Load() {
			t.stats.errors.Add(1)
			t.refusals.Add(conn.RemoteAddr(), err)
		}
		_ = out.Close()
		return
	}
	_ = out.SetDeadline(time.Time{})

	t.srvMu.Lock()
	delete(t.preHandshakeConns, conn)
	promoted = true
	if t.closed.Load() {
		t.srvMu.Unlock()
		_ = out.Close()
		return
	}
	handlerSem := t.controlHandlerSem
	replHandlerSem := t.replHandlerSem
	var bulkRecvBudget *nodeBulkRecvBudget
	if lane == laneBulk {
		handlerSem = t.bulkHandlerSem
		replHandlerSem = t.replBulkHandlerSem
		bulkRecvBudget = t.nodeBulkRecvBudget
	}
	ss := newServerStreamWithPooled(
		out,
		lane,
		hs,
		t.cfg,
		&t.stats,
		handler,
		pooledHandler,
		handlerSem,
		replHandlerSem,
		t.coordHandlerSem,
		&t.watches,
		t.handlers,
		bulkRecvBudget,
		t.removeServerStream,
		&t.wg,
	)
	t.srvStreams[ss] = struct{}{}
	t.srvMu.Unlock()
}

func (t *Transport) removeServerStream(ss *serverStream) {
	t.srvMu.Lock()
	delete(t.srvStreams, ss)
	t.srvMu.Unlock()
}

// Call sends an RPC request to addr, automatically selecting the control lane
// when len(payload) <= MaxSmallFrameBytes and the bulk lane otherwise.
func (t *Transport) Call(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	if t.closed.Load() {
		return 0, nil, ErrClosed
	}
	if len(payload) > t.cfg.MaxBulkFrameBytes {
		return 0, nil, ErrFrameTooLarge
	}
	lane := laneControl
	if len(payload) > t.cfg.MaxSmallFrameBytes {
		lane = laneBulk
		t.stats.bulkRequests.Add(1)
	} else {
		t.stats.controlRequests.Add(1)
	}
	respID, respPayload, _, err := t.callLane(ctx, addr, lane, false, 0, msgID, payload, false, nil)
	return respID, respPayload, err
}

// CallKeyed sends an RPC request to addr using a stream deterministically
// selected from key so pipelined RPCs sharing a key (e.g. ShardID) preserve
// stream affinity. Payloads > MaxSmallFrameBytes are routed over the bulk lane.
func (t *Transport) CallKeyed(ctx context.Context, addr string, key uint64, msgID uint8, payload []byte) (uint8, []byte, error) {
	return t.CallKeyedOrdered(ctx, addr, key, msgID, payload, nil)
}

// CallKeyedOrdered is like CallKeyed, invoking onEnqueued (if non-nil) once the
// request frames have been committed to the underlying stream's send queue.
func (t *Transport) CallKeyedOrdered(ctx context.Context, addr string, key uint64, msgID uint8, payload []byte, onEnqueued func()) (uint8, []byte, error) {
	if t.closed.Load() {
		return 0, nil, ErrClosed
	}
	if len(payload) > t.cfg.MaxBulkFrameBytes {
		return 0, nil, ErrFrameTooLarge
	}
	lane := laneControl
	if len(payload) > t.cfg.MaxSmallFrameBytes {
		lane = laneBulk
		t.stats.bulkRequests.Add(1)
	} else {
		t.stats.controlRequests.Add(1)
	}
	respID, respPayload, _, err := t.callLane(ctx, addr, lane, true, key, msgID, payload, false, onEnqueued)
	return respID, respPayload, err
}

// CallBulk sends an RPC request explicitly over the bulk lane so large
// requests and large responses never share or head-of-line block control streams.
func (t *Transport) CallBulk(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	if t.closed.Load() {
		return 0, nil, ErrClosed
	}
	if len(payload) > t.cfg.MaxBulkFrameBytes {
		return 0, nil, ErrFrameTooLarge
	}
	t.stats.bulkRequests.Add(1)
	respID, respPayload, _, err := t.callLane(ctx, addr, laneBulk, false, 0, msgID, payload, false, nil)
	return respID, respPayload, err
}

// CallBulkKeyed sends an RPC request explicitly over a bulk stream selected
// deterministically from key.
func (t *Transport) CallBulkKeyed(ctx context.Context, addr string, key uint64, msgID uint8, payload []byte) (uint8, []byte, error) {
	return t.CallBulkKeyedOrdered(ctx, addr, key, msgID, payload, nil)
}

// CallBulkKeyedOrdered is like CallBulkKeyed, invoking onEnqueued (if non-nil)
// once the request frames have been committed to the underlying stream's send queue.
func (t *Transport) CallBulkKeyedOrdered(ctx context.Context, addr string, key uint64, msgID uint8, payload []byte, onEnqueued func()) (uint8, []byte, error) {
	if t.closed.Load() {
		return 0, nil, ErrClosed
	}
	if len(payload) > t.cfg.MaxBulkFrameBytes {
		return 0, nil, ErrFrameTooLarge
	}
	t.stats.bulkRequests.Add(1)
	respID, respPayload, _, err := t.callLane(ctx, addr, laneBulk, true, key, msgID, payload, false, onEnqueued)
	return respID, respPayload, err
}

// CallBulkPooled sends an RPC request over the bulk lane and returns a release
// callback that recycles any pooled chunk-reassembly buffer backing respPayload.
// Callers must invoke release (safe to call multiple times, always non-nil)
// once they are done reading respPayload.
func (t *Transport) CallBulkPooled(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, func(), error) {
	if t.closed.Load() {
		return 0, nil, noopRelease, ErrClosed
	}
	if len(payload) > t.cfg.MaxBulkFrameBytes {
		return 0, nil, noopRelease, ErrFrameTooLarge
	}
	t.stats.bulkRequests.Add(1)
	return t.callLane(ctx, addr, laneBulk, false, 0, msgID, payload, true, nil)
}

func (t *Transport) callLane(ctx context.Context, addr string, lane uint8, keyed bool, key uint64, msgID uint8, payload []byte, wantPooled bool, onEnqueued func()) (uint8, []byte, func(), error) {
	if t.cfg.LoopbackOnly && !IsLoopbackAddr(addr) {
		return 0, nil, noopRelease, fmt.Errorf("%w: dial address %q", ErrLoopbackOnly, addr)
	}
	pool, err := t.getOrCreatePool(addr)
	if err != nil {
		return 0, nil, noopRelease, err
	}
	var slot *streamSlot
	if lane == laneControl {
		var idx uint64
		if keyed {
			idx = key % uint64(len(pool.control))
		} else {
			idx = (pool.ctrlIdx.Add(1) - 1) % uint64(len(pool.control))
		}
		slot = &pool.control[idx]
	} else {
		var idx uint64
		if keyed {
			idx = key % uint64(len(pool.bulk))
		} else {
			idx = (pool.bulkIdx.Add(1) - 1) % uint64(len(pool.bulk))
		}
		slot = &pool.bulk[idx]
	}

	// Retry once only if the pooled stream was already closed before any bytes
	// of this request were queued on it.
	for attempt := 0; attempt < 2; attempt++ {
		cs, err := t.acquireStream(ctx, addr, lane, slot, pool)
		if err != nil {
			return 0, nil, noopRelease, err
		}
		respMsgID, respPayload, release, sentAny, err := cs.call(ctx, msgID, payload, wantPooled, onEnqueued)
		if err == nil {
			return respMsgID, respPayload, release, nil
		}
		release()
		if sentAny || attempt == 1 || ctx.Err() != nil || t.closed.Load() {
			return 0, nil, noopRelease, err
		}
	}
	return 0, nil, noopRelease, ErrStreamBroken
}

func (t *Transport) getOrCreatePool(addr string) (*peerPool, error) {
	t.peersMu.RLock()
	pool := t.peers[addr]
	t.peersMu.RUnlock()
	if pool != nil {
		return pool, nil
	}

	t.peersMu.Lock()
	defer t.peersMu.Unlock()
	if t.closed.Load() {
		return nil, ErrClosed
	}
	if pool = t.peers[addr]; pool != nil {
		return pool, nil
	}
	pool = newPeerPool(t.cfg.ControlStreamsPerNode, t.cfg.BulkStreamsPerNode)
	t.peers[addr] = pool
	return pool, nil
}

func (t *Transport) acquireStream(ctx context.Context, addr string, lane uint8, slot *streamSlot, pool *peerPool) (*clientStream, error) {
	if cs := slot.stream.Load(); cs != nil && !cs.isFailed() {
		return cs, nil
	}

	for {
		if t.closed.Load() {
			return nil, ErrClosed
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if cs := slot.stream.Load(); cs != nil && !cs.isFailed() {
			return cs, nil
		}

		slot.mu.Lock()
		if t.closed.Load() {
			slot.mu.Unlock()
			return nil, ErrClosed
		}
		if cs := slot.stream.Load(); cs != nil && !cs.isFailed() {
			slot.mu.Unlock()
			return cs, nil
		}
		if attempt := slot.dialing; attempt != nil {
			slot.mu.Unlock()
			select {
			case <-attempt.done:
				if attempt.err == nil && attempt.cs != nil && !attempt.cs.isFailed() {
					return attempt.cs, nil
				}
				if t.closed.Load() {
					return nil, ErrClosed
				}
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if attempt.err != nil {
					if attempt.ctxErr {
						continue
					}
					return nil, attempt.err
				}
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-t.baseCtx.Done():
				return nil, ErrClosed
			}
		}

		if err := pool.checkDialCooldown(); err != nil {
			slot.mu.Unlock()
			return nil, err
		}

		attempt := &dialAttempt{done: make(chan struct{})}
		slot.dialing = attempt
		slot.mu.Unlock()

		conn, hs, err := t.dialStream(ctx, addr, lane)
		leaderCtxErr := ctx.Err() != nil

		if err != nil {
			if !leaderCtxErr && !t.closed.Load() {
				pool.recordDialFailure(err)
			}
			slot.mu.Lock()
			attempt.err = err
			attempt.ctxErr = leaderCtxErr
			slot.dialing = nil
			close(attempt.done)
			slot.mu.Unlock()
			return nil, err
		}

		slot.mu.Lock()
		if t.closed.Load() {
			attempt.err = ErrClosed
			slot.dialing = nil
			close(attempt.done)
			slot.mu.Unlock()
			_ = conn.Close()
			return nil, ErrClosed
		}

		cs := newClientStream(conn, lane, hs, t.cfg, &t.stats, &t.wg)
		slot.stream.Store(cs)
		attempt.cs = cs
		slot.dialing = nil
		close(attempt.done)
		slot.mu.Unlock()

		pool.clearDialFailure()
		return cs, nil
	}
}

func dialLaneName(lane uint8) string {
	if lane == laneBulk {
		return OverloadLaneNames[OverloadLaneBulk]
	}
	return OverloadLaneNames[OverloadLaneControl]
}

func (t *Transport) recordDialFailureLog(addr string, lane uint8, err error) {
	t.stats.setLastDialErr(err)
	if allow, suppressed := t.stats.dialErrLog.allow(tcpWarnLogInterval); allow {
		t.warnLog("tcp: outbound dial failed", "addr", addr, "lane", dialLaneName(lane), "err", err, "suppressed", suppressed)
	}
}

func (t *Transport) dialStream(ctx context.Context, addr string, lane uint8) (net.Conn, HandshakeInfo, error) {
	if ctx.Err() != nil {
		t.stats.dials[dialCanceled].Add(1)
		return nil, HandshakeInfo{}, ctx.Err()
	}
	if t.cfg.LoopbackOnly && !IsLoopbackAddr(addr) {
		err := fmt.Errorf("%w: dial address %q", ErrLoopbackOnly, addr)
		t.stats.dials[dialFailed].Add(1)
		t.recordDialFailureLog(addr, lane, err)
		return nil, HandshakeInfo{}, err
	}

	dialCtx, cancel := context.WithCancel(ctx)
	stopBase := context.AfterFunc(t.baseCtx, cancel)
	defer func() {
		stopBase()
		cancel()
	}()

	d := net.Dialer{
		Timeout:   t.cfg.DialTimeout,
		KeepAlive: defaultKeepAlivePeriod,
	}

	var (
		conn net.Conn
		err  error
	)
	if t.clientTLSCfg != nil {
		td := tls.Dialer{
			NetDialer: &d,
			Config:    t.clientTLSCfg,
		}
		conn, err = td.DialContext(dialCtx, "tcp", addr)
	} else {
		conn, err = d.DialContext(dialCtx, "tcp", addr)
	}
	if err != nil {
		if t.closed.Load() {
			t.stats.dials[dialCanceled].Add(1)
			return nil, HandshakeInfo{}, ErrClosed
		}
		if ctx.Err() != nil {
			t.stats.dials[dialCanceled].Add(1)
			return nil, HandshakeInfo{}, ctx.Err()
		}
		t.stats.dials[classifyDialError(err)].Add(1)
		t.stats.errors.Add(1)
		t.recordDialFailureLog(addr, lane, err)
		return nil, HandshakeInfo{}, err
	}
	if t.cfg.LoopbackOnly && !IsLoopbackNetAddr(conn.RemoteAddr()) {
		err := fmt.Errorf("%w: dial address %q resolved to %s", ErrLoopbackOnly, addr, conn.RemoteAddr())
		_ = conn.Close()
		t.stats.dials[dialFailed].Add(1)
		t.stats.errors.Add(1)
		t.recordDialFailureLog(addr, lane, err)
		return nil, HandshakeInfo{}, err
	}

	if tc, ok := conn.(*tls.Conn); ok {
		tuneTCPConn(tc.NetConn(), defaultKeepAlivePeriod)
	} else {
		tuneTCPConn(conn, defaultKeepAlivePeriod)
	}

	hs, err := clientHandshake(
		dialCtx,
		conn,
		lane,
		t.cfg.AuthToken,
		t.cfg.MinProtocolVersion,
		t.cfg.MaxProtocolVersion,
		t.cfg.Capabilities,
		t.cfg.DialTimeout,
	)
	if err != nil {
		_ = conn.Close()
		if t.closed.Load() {
			t.stats.dials[dialCanceled].Add(1)
			return nil, HandshakeInfo{}, ErrClosed
		}
		if ctx.Err() != nil {
			t.stats.dials[dialCanceled].Add(1)
			return nil, HandshakeInfo{}, ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) {
			if ctxD, ok := ctx.Deadline(); ok {
				if dialD, dok := dialCtx.Deadline(); dok && !ctxD.After(dialD) {
					t.stats.dials[dialCanceled].Add(1)
					return nil, HandshakeInfo{}, context.DeadlineExceeded
				}
			}
		}
		t.stats.dials[classifyDialError(err)].Add(1)
		t.stats.errors.Add(1)
		t.recordDialFailureLog(addr, lane, err)
		return nil, HandshakeInfo{}, err
	}
	if t.closed.Load() {
		_ = conn.Close()
		t.stats.dials[dialCanceled].Add(1)
		return nil, HandshakeInfo{}, ErrClosed
	}
	if ctx.Err() != nil {
		_ = conn.Close()
		t.stats.dials[dialCanceled].Add(1)
		return nil, HandshakeInfo{}, ctx.Err()
	}
	t.stats.dials[dialOK].Add(1)
	return conn, hs, nil
}

// Stats returns a snapshot of transport counters.
func (t *Transport) Stats() Stats {
	sent, recv := t.stats.totalBytes()
	return Stats{
		ControlRequests: t.stats.controlRequests.Load(),
		BulkRequests:    t.stats.bulkRequests.Load(),
		ChunksSent:      t.stats.chunksSent.Load(),
		ChunksRecv:      t.stats.chunksRecv.Load(),
		BytesSent:       uint64(sent),
		BytesRecv:       uint64(recv),
		ActiveStreams:   t.stats.connections.Load(),
		Errors:          t.stats.errors.Load(),
	}
}

// Close shuts down the listener, closes all pooled client streams and active
// server connections, and waits for all background goroutines to exit.
func (t *Transport) Close() error {
	var closeErr error
	t.closeOnce.Do(func() {
		t.closed.Store(true)
		t.baseCancel()

		// Close listener first and wait for acceptLoop so no new connections
		// can add to t.wg after this point.
		t.srvMu.Lock()
		ln := t.ln
		lnDone := t.lnDone
		t.srvMu.Unlock()

		if ln != nil {
			closeErr = ln.Close()
			<-lnDone
		}

		// Close all pooled client streams.
		t.peersMu.Lock()
		pools := make([]*peerPool, 0, len(t.peers))
		for _, p := range t.peers {
			pools = append(pools, p)
		}
		t.peers = make(map[string]*peerPool)
		t.peersMu.Unlock()

		for _, p := range pools {
			for i := range p.control {
				p.control[i].mu.Lock()
				cs := p.control[i].stream.Swap(nil)
				p.control[i].mu.Unlock()
				if cs != nil {
					cs.fail(ErrClosed)
				}
			}
			for i := range p.bulk {
				p.bulk[i].mu.Lock()
				cs := p.bulk[i].stream.Swap(nil)
				p.bulk[i].mu.Unlock()
				if cs != nil {
					cs.fail(ErrClosed)
				}
			}
		}

		// Close all pre-handshake accepted sockets and active server streams.
		t.srvMu.Lock()
		preConns := make([]net.Conn, 0, len(t.preHandshakeConns))
		for c := range t.preHandshakeConns {
			preConns = append(preConns, c)
		}
		t.preHandshakeConns = make(map[net.Conn]struct{})

		streams := make([]*serverStream, 0, len(t.srvStreams))
		for ss := range t.srvStreams {
			streams = append(streams, ss)
		}
		t.srvMu.Unlock()

		for _, c := range preConns {
			_ = c.Close()
		}
		for _, ss := range streams {
			ss.closeStream()
		}

		t.wg.Wait()
		// every server stream has returned, so no request can reach the pool now.
		t.handlers.close()
	})
	return closeErr
}
