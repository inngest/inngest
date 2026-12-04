package raftcoord

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/statestore/cluster/tcp"
)

const (
	defaultRaftHandshakeTimeout = 5 * time.Second
	refusalLogInterval          = 10 * time.Second
)

// ErrLoopbackOnly is returned when LoopbackOnly is enabled and a Raft bind or
// peer address is not a loopback address.
var ErrLoopbackOnly = errors.New("raftcoord: non-loopback address rejected")

// IsLoopbackAddr reports whether addr is a host:port whose host is a loopback
// IP (127.0.0.0/8, ::1) or "localhost". Empty hosts, wildcards ("0.0.0.0:7000",
// "[::]:7000"), and non-loopback hosts return false.
func IsLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil || host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func isLoopbackNetAddr(addr net.Addr) bool {
	if addr == nil {
		return false
	}
	if ta, ok := addr.(*net.TCPAddr); ok {
		return ta.IP != nil && ta.IP.IsLoopback()
	}
	return IsLoopbackAddr(addr.String())
}

// effectiveRaftTLS resolves the cloned server and client TLS configurations
// from cfg, falling back to cfg.TLSConfig when either side is unset and
// enforcing TLS 1.3 minimum when MinVersion is zero.
func effectiveRaftTLS(cfg Config) (serverTLS, clientTLS *tls.Config) {
	srv := cfg.RaftServerTLS
	if srv == nil {
		srv = cfg.TLSConfig
	}
	cli := cfg.RaftClientTLS
	if cli == nil {
		cli = cfg.TLSConfig
	}
	return tcp.CloneTLSConfig(srv), tcp.CloneTLSConfig(cli)
}

// tcpTransport builds a HashiCorp Raft TCP transport listening at addr. When
// TLS or LoopbackOnly is configured, it wraps Raft's network transport in a
// tlsStreamLayer; otherwise it uses raft.NewTCPTransport directly.
func tcpTransport(addr string, timeout time.Duration, logOut io.Writer, cfg Config) (raft.Transport, error) {
	if cfg.LoopbackOnly && !IsLoopbackAddr(addr) {
		return nil, fmt.Errorf("%w: raft address %q", ErrLoopbackOnly, addr)
	}
	advertise, err := net.ResolveTCPAddr("tcp", addr)
	if err != nil {
		return nil, err
	}
	if logOut == nil {
		logOut = io.Discard
	}
	if timeout <= 0 {
		timeout = defaultApplyTimeout
	}

	serverTLS, clientTLS := effectiveRaftTLS(cfg)
	if serverTLS == nil && clientTLS == nil && !cfg.LoopbackOnly {
		return raft.NewTCPTransport(addr, advertise, 3, timeout, logOut)
	}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	var advAddr net.Addr = advertise
	if advertise.Port == 0 {
		advAddr = ln.Addr()
	}

	handshakeTimeout := cfg.RaftHandshakeTimeout
	if handshakeTimeout <= 0 {
		handshakeTimeout = defaultRaftHandshakeTimeout
	}
	layer := &tlsStreamLayer{
		ln:               ln,
		advertise:        advAddr,
		serverTLS:        serverTLS,
		clientTLS:        clientTLS,
		loopbackOnly:     cfg.LoopbackOnly,
		handshakeTimeout: handshakeTimeout,
		refusals:         refusalLog{logr: cfg.Logger},
	}
	return raft.NewNetworkTransport(layer, 3, timeout, logOut), nil
}

// tlsStreamLayer implements raft.StreamLayer with optional TLS 1.3 transport
// encryption, mutual TLS client verification, and loopback-only enforcement.
type tlsStreamLayer struct {
	ln               net.Listener
	advertise        net.Addr
	serverTLS        *tls.Config
	clientTLS        *tls.Config
	loopbackOnly     bool
	handshakeTimeout time.Duration
	refusals         refusalLog
}

var _ raft.StreamLayer = (*tlsStreamLayer)(nil)

func (s *tlsStreamLayer) Accept() (net.Conn, error) {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return nil, err
		}
		if s.loopbackOnly && !isLoopbackNetAddr(conn.RemoteAddr()) {
			_ = conn.Close()
			continue
		}
		if s.serverTLS != nil {
			return &tlsHandshakeConn{
				Conn:     conn,
				tlsCfg:   s.serverTLS,
				timeout:  s.handshakeTimeout,
				refusals: &s.refusals,
			}, nil
		}
		return conn, nil
	}
}

func (s *tlsStreamLayer) Dial(address raft.ServerAddress, timeout time.Duration) (net.Conn, error) {
	addr := string(address)
	if s.loopbackOnly && !IsLoopbackAddr(addr) {
		return nil, fmt.Errorf("%w: raft peer %q", ErrLoopbackOnly, addr)
	}
	d := &net.Dialer{Timeout: timeout}
	var (
		conn net.Conn
		err  error
	)
	if s.clientTLS != nil {
		conn, err = tls.DialWithDialer(d, "tcp", addr, s.clientTLS)
	} else {
		conn, err = d.Dial("tcp", addr)
	}
	if err != nil {
		return nil, err
	}
	if s.loopbackOnly && !isLoopbackNetAddr(conn.RemoteAddr()) {
		_ = conn.Close()
		return nil, fmt.Errorf("%w: raft peer %q resolved to %s", ErrLoopbackOnly, addr, conn.RemoteAddr())
	}
	return conn, nil
}

func (s *tlsStreamLayer) Close() error {
	return s.ln.Close()
}

func (s *tlsStreamLayer) Addr() net.Addr {
	if s.advertise != nil {
		return s.advertise
	}
	return s.ln.Addr()
}

// tlsHandshakeConn defers the server-side TLS handshake until the first Read
// or Write. HashiCorp Raft calls Accept from a single goroutine and spawns one
// goroutine per accepted connection, so deferring the handshake ensures a
// stalled peer cannot block Accept for other peers.
type tlsHandshakeConn struct {
	net.Conn
	tlsCfg   *tls.Config
	timeout  time.Duration
	refusals *refusalLog

	once sync.Once
	conn net.Conn
	err  error
}

func (c *tlsHandshakeConn) handshake() error {
	c.once.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
		defer cancel()
		tc := tls.Server(c.Conn, c.tlsCfg)
		if err := tc.HandshakeContext(ctx); err != nil {
			_ = c.Conn.Close()
			if c.refusals != nil {
				c.refusals.add(c.Conn.RemoteAddr(), err)
			}
			c.err = fmt.Errorf("raftcoord: TLS handshake: %w", err)
			return
		}
		c.conn = tc
	})
	return c.err
}

func (c *tlsHandshakeConn) Read(p []byte) (int, error) {
	if c.handshake() != nil {
		// Return io.EOF so HashiCorp Raft treats rejected peers cleanly
		// without flooding its own read error log; refusalLog emits a
		// rate-limited warning when a logger is configured.
		return 0, io.EOF
	}
	return c.conn.Read(p)
}

func (c *tlsHandshakeConn) Write(p []byte) (int, error) {
	if err := c.handshake(); err != nil {
		return 0, err
	}
	return c.conn.Write(p)
}

// refusalLog rate-limits warning logs emitted when inbound Raft connections
// fail TLS authentication.
type refusalLog struct {
	logr    logger.Logger
	mu      sync.Mutex
	last    time.Time
	skipped int
}

func (r *refusalLog) add(remote net.Addr, reason error) {
	if r.logr == nil {
		return
	}
	r.mu.Lock()
	now := time.Now()
	if !r.last.IsZero() && now.Sub(r.last) < refusalLogInterval {
		r.skipped++
		r.mu.Unlock()
		return
	}
	skipped := r.skipped
	r.skipped = 0
	r.last = now
	r.mu.Unlock()

	addr := ""
	if remote != nil {
		addr = remote.String()
	}
	r.logr.Warn("raftcoord: refused inbound Raft connection",
		"remote", addr,
		"reason", reason.Error(),
		"refused_without_log", skipped,
	)
}

// raftLogWriter bridges HashiCorp Raft's io.Writer log sink to logger.Logger.
type raftLogWriter struct {
	logr logger.Logger
}

func (w raftLogWriter) Write(p []byte) (int, error) {
	line := string(bytes.TrimSpace(p))
	if line == "" {
		return len(p), nil
	}
	switch {
	case strings.Contains(line, "[ERROR]"):
		w.logr.Error(line)
	case strings.Contains(line, "[WARN]"):
		w.logr.Warn(line)
	case strings.Contains(line, "[DEBUG]"), strings.Contains(line, "[TRACE]"):
		w.logr.Debug(line)
	default:
		w.logr.Info(line)
	}
	return len(p), nil
}
