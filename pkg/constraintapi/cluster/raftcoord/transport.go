package raftcoord

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/tcp"
)

// ErrLoopbackOnly is returned when LoopbackOnly is enabled and a Raft bind or
// peer address is not a loopback address.
var ErrLoopbackOnly = errors.New("raftcoord: non-loopback address rejected")

// tcpTransport makes a Raft TCP transport that listens at addr and gives
// addr to the other servers.  When cfg sets Raft TLS, a Raft password or
// LoopbackOnly, it wraps Raft's network transport in tlsStreamLayer.
func tcpTransport(addr string, logOut io.Writer, cfg Config) (raft.Transport, error) {
	if cfg.LoopbackOnly && !tcp.IsLoopbackAddr(addr) {
		return nil, fmt.Errorf("%w: raft address %q", ErrLoopbackOnly, addr)
	}
	advertise, err := net.ResolveTCPAddr("tcp", addr)
	if err != nil {
		return nil, err
	}
	if logOut == nil {
		logOut = io.Discard
	}
	auth := tcp.NewServerAuth(cfg.RaftServerTLS, cfg.RaftPassword, cfg.RaftAcceptedPasswords, cfg.Logger)
	if !auth.Enabled() && cfg.RaftClientTLS == nil && cfg.RaftPassword == "" && !cfg.LoopbackOnly {
		return raft.NewTCPTransport(addr, advertise, 3, 10*time.Second, logOut)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	layer := &tlsStreamLayer{
		ln:           ln,
		advertise:    advertise,
		auth:         auth,
		clientTLS:    tcp.CloneTLSConfig(cfg.RaftClientTLS),
		password:     cfg.RaftPassword,
		loopbackOnly: cfg.LoopbackOnly,
	}
	return raft.NewNetworkTransport(layer, 3, 10*time.Second, logOut), nil
}

// tlsStreamLayer implements raft.StreamLayer with optional TLS 1.3, a
// shared password and loopback-only address enforcement.
type tlsStreamLayer struct {
	ln           net.Listener
	advertise    net.Addr
	auth         *tcp.ServerAuth
	clientTLS    *tls.Config
	password     string
	loopbackOnly bool
}

var _ raft.StreamLayer = (*tlsStreamLayer)(nil)

func (s *tlsStreamLayer) Accept() (net.Conn, error) {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return nil, err
		}
		if s.loopbackOnly && !tcp.IsLoopbackNetAddr(conn.RemoteAddr()) {
			_ = conn.Close()
			continue
		}
		if s.auth.Enabled() {
			return &authConn{
				Conn: conn,
				auth: s.auth,
			}, nil
		}
		return conn, nil
	}
}

func (s *tlsStreamLayer) Dial(address raft.ServerAddress, timeout time.Duration) (net.Conn, error) {
	addr := string(address)
	if s.loopbackOnly && !tcp.IsLoopbackAddr(addr) {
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
	if s.loopbackOnly && !tcp.IsLoopbackNetAddr(conn.RemoteAddr()) {
		_ = conn.Close()
		return nil, fmt.Errorf("%w: raft peer %q resolved to %s", ErrLoopbackOnly, addr, conn.RemoteAddr())
	}
	if s.password != "" {
		if err := tcp.ClientAuthHandshake(context.Background(), conn, s.password, timeout); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("raft peer %q: %w", addr, err)
		}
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

// authConn is a Raft connection that a peer opened.  its first Read or Write
// runs the TLS handshake and the password check.  Raft calls Accept from one
// goroutine and reads each connection on a goroutine of its own, so a peer
// that stalls the checks delays only its own connection.
type authConn struct {
	// Conn is the TCP connection.  Close closes it, also while the checks run.
	net.Conn
	auth *tcp.ServerAuth

	once sync.Once
	// conn is the connection after the checks.  it is a *tls.Conn when the
	// listener uses TLS.
	conn net.Conn
	err  error
}

func (c *authConn) handshake() error {
	c.once.Do(func() {
		c.conn, c.err = c.auth.Handshake(c.Conn)
	})
	return c.err
}

func (c *authConn) Read(p []byte) (int, error) {
	if c.handshake() != nil {
		// Raft writes each read error except io.EOF to its log for each
		// connection.  ServerAuth already wrote the refusal to a log with a
		// rate limit.
		return 0, io.EOF
	}
	return c.conn.Read(p)
}

func (c *authConn) Write(p []byte) (int, error) {
	if err := c.handshake(); err != nil {
		return 0, err
	}
	return c.conn.Write(p)
}
