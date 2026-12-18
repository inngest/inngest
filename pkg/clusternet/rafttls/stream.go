// Package rafttls implements a HashiCorp Raft StreamLayer with optional TLS
// 1.3 encryption, mutual TLS authentication, loopback-only address enforcement,
// and non-blocking server-side handshakes.
package rafttls

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/clusternet"
	"github.com/inngest/inngest/pkg/logger"
)

// ErrNotAdvertisable is returned when the resolved Raft advertise address has
// no IP or an unspecified IP (such as 0.0.0.0 or ::).
var ErrNotAdvertisable = errors.New("rafttls: advertise address is not advertisable")

// DefaultHandshakeTimeout is the default deadline for server-side TLS
// handshakes on accepted Raft connections.
const DefaultHandshakeTimeout = 5 * time.Second

const defaultRefusalMessage = "rafttls: refused inbound Raft connection"

// Config configures a StreamLayer.
type Config struct {
	// AdvertiseAddr, when non-empty, overrides the routable Raft TCP address
	// advertised to peers instead of the bound listener address. If its port
	// is 0, the bound listener port is substituted.
	AdvertiseAddr string
	// ServerTLS, when non-nil, wraps accepted connections with TLS (cloned,
	// enforcing TLS 1.3 minimum when MinVersion is zero). Ignored when
	// ServerHandshake is set.
	ServerTLS *tls.Config
	// ClientTLS, when non-nil, dials peers over TLS (cloned, enforcing TLS 1.3
	// minimum when MinVersion is zero).
	ClientTLS *tls.Config
	// LoopbackOnly restricts listening, dialing, and accepted peer connections
	// to loopback addresses.
	LoopbackOnly bool
	// HandshakeTimeout bounds server-side TLS handshakes on accepted
	// connections. Defaults to DefaultHandshakeTimeout when zero.
	HandshakeTimeout time.Duration
	// Logger receives rate-limited warning logs when inbound Raft connections
	// fail TLS handshakes. When nil, refusal logs are discarded.
	Logger logger.Logger

	// ServerHandshake optionally replaces the built-in TLS server handshake
	// with a custom handshake (for example, TLS followed by a shared-password
	// exchange). It runs lazily on the first Read or Write of an accepted
	// connection, off the Accept goroutine, and must close conn on failure.
	ServerHandshake func(conn net.Conn) (net.Conn, error)
	// ClientHandshake optionally runs after dialing (and after ClientTLS
	// handshake if configured) before returning the connection to Raft. On
	// error the StreamLayer closes the connection and returns the error.
	ClientHandshake func(conn net.Conn, timeout time.Duration) error
}

// StreamLayer implements raft.StreamLayer with optional TLS 1.3 transport
// encryption, mutual TLS client verification, loopback-only enforcement, and
// optional custom handshake hooks.
type StreamLayer struct {
	ln               net.Listener
	advertise        net.Addr
	serverTLS        *tls.Config
	clientTLS        *tls.Config
	loopbackOnly     bool
	handshakeTimeout time.Duration
	refusals         *clusternet.RefusalLog
	serverHandshake  func(net.Conn) (net.Conn, error)
	clientHandshake  func(net.Conn, time.Duration) error
}

var _ raft.StreamLayer = (*StreamLayer)(nil)

// hostPortAddr is a net.Addr that preserves a DNS hostname and port (such as a
// Kubernetes StatefulSet pod DNS name) instead of baking a startup-resolved IP
// into HashiCorp Raft's persisted configuration.
type hostPortAddr struct {
	addr string
}

func (a hostPortAddr) Network() string { return "tcp" }
func (a hostPortAddr) String() string  { return a.addr }

// IsHostnameAdvertiseAddr reports whether raw is a non-empty host:port whose
// host is a valid RFC 1123 DNS hostname (not a literal IP, unspecified
// shorthand such as "0" or "0.0", or empty host). Callers use this to decide
// whether to preserve raw verbatim across pod IP changes.
func IsHostnameAdvertiseAddr(raw string) bool {
	_, _, isHostname, err := parseHostnameAdvertiseAddr(raw)
	return err == nil && isHostname
}

// parseHostnameAdvertiseAddr checks whether raw is an explicit host:port whose
// host is a valid RFC 1123 DNS hostname rather than a literal IP or empty
// wildcard. When it is a valid hostname, it validates the port (0..65535 or
// named TCP port) and returns (host, port, true, nil). Literal IPs return
// ("", 0, false, nil).
func parseHostnameAdvertiseAddr(raw string) (host string, port int, isHostname bool, err error) {
	if raw == "" {
		return "", 0, false, nil
	}
	h, portStr, splitErr := net.SplitHostPort(raw)
	if splitErr != nil {
		return "", 0, false, splitErr
	}
	if h == "" {
		return "", 0, false, fmt.Errorf("%w: %q", ErrNotAdvertisable, raw)
	}
	if isLiteralIP(h) {
		return "", 0, false, nil
	}
	// Bracketed non-IP hosts (e.g. "[foo.svc]:9002") are never valid hostnames.
	if strings.HasPrefix(raw, "[") {
		return "", 0, false, fmt.Errorf("%w: bracketed non-IP host in %q", ErrNotAdvertisable, raw)
	}
	if !isValidDNSHostname(h) {
		return "", 0, false, fmt.Errorf("%w: invalid hostname in %q", ErrNotAdvertisable, raw)
	}
	p, convErr := strconv.Atoi(portStr)
	if convErr != nil {
		p, convErr = net.LookupPort("tcp", portStr)
		if convErr != nil {
			return "", 0, false, convErr
		}
	}
	if p < 0 || p > 65535 {
		return "", 0, false, fmt.Errorf("%w: invalid port %d in %q", ErrNotAdvertisable, p, raw)
	}
	return h, p, true, nil
}

// isValidDNSHostname validates RFC 1123 DNS hostnames (with optional single
// trailing dot) while rejecting legacy numeric/hex IPv4 shorthands (such as
// "0", "0.0", "0x0", "127.1") that glibc getaddrinfo can interpret as IPs.
func isValidDNSHostname(host string) bool {
	trimmed := strings.TrimSuffix(host, ".")
	if len(trimmed) == 0 || len(trimmed) > 253 {
		return false
	}
	labels := strings.Split(trimmed, ".")
	allNumericOrHex := true
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := range len(label) {
			c := label[i]
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-') {
				return false
			}
		}
		if !isNumericOrHexLabel(label) {
			allNumericOrHex = false
		}
	}
	// Reject all-numeric TLDs (RFC 3696) and legacy numeric/hex IP shorthands.
	if allNumericOrHex || isAllDigits(labels[len(labels)-1]) {
		return false
	}
	return true
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isNumericOrHexLabel(s string) bool {
	if isAllDigits(s) {
		return true
	}
	if len(s) > 2 && s[0] == '0' && (s[1] == 'x' || s[1] == 'X') {
		for i := 2; i < len(s); i++ {
			c := s[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
				return false
			}
		}
		return true
	}
	return false
}

func isLiteralIP(host string) bool {
	if i := strings.IndexByte(host, '%'); i >= 0 {
		host = host[:i]
	}
	return net.ParseIP(host) != nil
}

// Listen binds a TCP listener on addr (enforcing LoopbackOnly when enabled)
// and wraps it in a StreamLayer. When cfg.AdvertiseAddr is non-empty, it is
// advertised to peers instead of addr (and validated against LoopbackOnly);
// when the advertised address uses port 0, the bound listener port is
// substituted. DNS hostnames in cfg.AdvertiseAddr are preserved verbatim in
// Addr() so peers resolve them dynamically on dial (surviving pod IP churn);
// literal IP advertise addresses reject nil or unspecified IPs (such as
// 0.0.0.0 or ::).
func Listen(addr string, cfg Config) (*StreamLayer, error) {
	return listenWith(addr, cfg, net.ResolveTCPAddr, net.Listen)
}

func listenWith(
	addr string,
	cfg Config,
	resolveTCP func(network, address string) (*net.TCPAddr, error),
	listen func(network, address string) (net.Listener, error),
) (*StreamLayer, error) {
	if cfg.LoopbackOnly && !clusternet.IsLoopbackAddr(addr) {
		return nil, fmt.Errorf("%w: raft address %q", clusternet.ErrLoopbackOnly, addr)
	}
	advStr := addr
	if cfg.AdvertiseAddr != "" {
		if cfg.LoopbackOnly && !clusternet.IsLoopbackAddr(cfg.AdvertiseAddr) {
			return nil, fmt.Errorf("%w: raft advertise address %q", clusternet.ErrLoopbackOnly, cfg.AdvertiseAddr)
		}
		advStr = cfg.AdvertiseAddr
	}

	advHost, advPort, advIsHostname, err := parseHostnameAdvertiseAddr(cfg.AdvertiseAddr)
	if err != nil {
		return nil, err
	}

	var resolvedAdv *net.TCPAddr
	if !advIsHostname || cfg.LoopbackOnly {
		// Always resolve literal IPs, empty AdvertiseAddr, or LoopbackOnly
		// hostnames ("localhost") so unspecified or non-loopback targets fail
		// before binding. Non-loopback explicit DNS hostnames (such as K8s
		// StatefulSet pod DNS) are preserved without requiring startup DNS
		// propagation.
		resolvedAdv, err = resolveTCP("tcp", advStr)
		if err != nil {
			return nil, err
		}
		if err := validateAdvertisableAddr(resolvedAdv, advStr, cfg.LoopbackOnly); err != nil {
			return nil, err
		}
	}

	ln, err := listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	if cfg.LoopbackOnly && !clusternet.IsLoopbackNetAddr(ln.Addr()) {
		_ = ln.Close()
		return nil, fmt.Errorf("%w: raft address %q resolved to %s", clusternet.ErrLoopbackOnly, addr, ln.Addr())
	}

	var advAddr net.Addr
	if advIsHostname {
		port := advPort
		if port == 0 {
			tcpAddr, ok := ln.Addr().(*net.TCPAddr)
			if !ok || tcpAddr == nil || tcpAddr.Port == 0 {
				_ = ln.Close()
				return nil, fmt.Errorf("%w: cannot substitute listener port for %q from %v", ErrNotAdvertisable, advStr, ln.Addr())
			}
			port = tcpAddr.Port
		}
		advAddr = hostPortAddr{addr: net.JoinHostPort(advHost, strconv.Itoa(port))}
	} else {
		advAddr = resolvedAdv
		if resolvedAdv.Port == 0 {
			if cfg.AdvertiseAddr != "" {
				if tcpAddr, ok := ln.Addr().(*net.TCPAddr); ok {
					cp := *resolvedAdv
					cp.Port = tcpAddr.Port
					advAddr = &cp
				} else {
					advAddr = ln.Addr()
				}
			} else {
				advAddr = ln.Addr()
			}
		}
		if err := validateAdvertisableAddr(advAddr, advStr, cfg.LoopbackOnly); err != nil {
			_ = ln.Close()
			return nil, err
		}
	}
	return NewStreamLayer(ln, advAddr, cfg), nil
}

func validateAdvertisableAddr(addr net.Addr, raw string, loopbackOnly bool) error {
	if loopbackOnly && !clusternet.IsLoopbackNetAddr(addr) {
		return fmt.Errorf("%w: raft advertise address %q resolved to %v", clusternet.ErrLoopbackOnly, raw, addr)
	}
	tcpAddr, ok := addr.(*net.TCPAddr)
	if !ok || tcpAddr == nil {
		return fmt.Errorf("%w: %q resolved to non-TCP address %v", ErrNotAdvertisable, raw, addr)
	}
	if tcpAddr.IP == nil || tcpAddr.IP.IsUnspecified() {
		return fmt.Errorf("%w: %q", ErrNotAdvertisable, raw)
	}
	return nil
}

// NewStreamLayer wraps an existing net.Listener in a StreamLayer.
func NewStreamLayer(ln net.Listener, advertise net.Addr, cfg Config) *StreamLayer {
	timeout := cfg.HandshakeTimeout
	if timeout <= 0 {
		timeout = DefaultHandshakeTimeout
	}
	return &StreamLayer{
		ln:               ln,
		advertise:        advertise,
		serverTLS:        clusternet.CloneTLSConfig(cfg.ServerTLS),
		clientTLS:        clusternet.CloneTLSConfig(cfg.ClientTLS),
		loopbackOnly:     cfg.LoopbackOnly,
		handshakeTimeout: timeout,
		refusals:         clusternet.NewRefusalLogWithMessage(cfg.Logger, clusternet.DefaultRefusalLogInterval, defaultRefusalMessage),
		serverHandshake:  cfg.ServerHandshake,
		clientHandshake:  cfg.ClientHandshake,
	}
}

// Accept accepts the next Raft peer connection, rejecting non-loopback peers
// when LoopbackOnly is enabled and deferring TLS/auth handshakes off the
// Accept goroutine so stalled peers cannot block other peers.
func (s *StreamLayer) Accept() (net.Conn, error) {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return nil, err
		}
		if s.loopbackOnly && !clusternet.IsLoopbackNetAddr(conn.RemoteAddr()) {
			_ = conn.Close()
			continue
		}
		if s.serverHandshake != nil {
			return &handshakeConn{
				Conn: conn,
				fn:   s.serverHandshake,
			}, nil
		}
		if s.serverTLS != nil {
			return &handshakeConn{
				Conn: conn,
				fn:   s.tlsServerHandshake,
			}, nil
		}
		return conn, nil
	}
}

func (s *StreamLayer) tlsServerHandshake(conn net.Conn) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), s.handshakeTimeout)
	defer cancel()
	tc := tls.Server(conn, s.serverTLS)
	if err := tc.HandshakeContext(ctx); err != nil {
		_ = conn.Close()
		s.refusals.Add(conn.RemoteAddr(), err)
		return nil, fmt.Errorf("rafttls: TLS handshake: %w", err)
	}
	return tc, nil
}

// Dial opens a Raft peer connection to address with optional TLS,
// loopback-only validation, and custom client handshake.
func (s *StreamLayer) Dial(address raft.ServerAddress, timeout time.Duration) (net.Conn, error) {
	addr := string(address)
	if s.loopbackOnly && !clusternet.IsLoopbackAddr(addr) {
		return nil, fmt.Errorf("%w: raft peer %q", clusternet.ErrLoopbackOnly, addr)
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
	if s.loopbackOnly && !clusternet.IsLoopbackNetAddr(conn.RemoteAddr()) {
		_ = conn.Close()
		return nil, fmt.Errorf("%w: raft peer %q resolved to %s", clusternet.ErrLoopbackOnly, addr, conn.RemoteAddr())
	}
	if s.clientHandshake != nil {
		if err := s.clientHandshake(conn, timeout); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("raft peer %q: %w", addr, err)
		}
	}
	return conn, nil
}

// Close closes the underlying listener.
func (s *StreamLayer) Close() error {
	return s.ln.Close()
}

// Addr returns the advertised address, falling back to the listener address.
func (s *StreamLayer) Addr() net.Addr {
	if s.advertise != nil {
		return s.advertise
	}
	return s.ln.Addr()
}

// handshakeConn defers the server-side TLS/auth handshake until the first Read
// or Write. HashiCorp Raft calls Accept from a single goroutine and spawns one
// goroutine per accepted connection, so deferring the handshake ensures a
// stalled peer cannot block Accept for other peers.
type handshakeConn struct {
	net.Conn
	fn func(net.Conn) (net.Conn, error)

	once sync.Once
	conn net.Conn
	err  error
}

func (c *handshakeConn) handshake() error {
	c.once.Do(func() {
		c.conn, c.err = c.fn(c.Conn)
	})
	return c.err
}

func (c *handshakeConn) Read(p []byte) (int, error) {
	if c.handshake() != nil {
		// Return io.EOF so HashiCorp Raft treats rejected peers cleanly
		// without flooding its own read error log; RefusalLog emits a
		// rate-limited warning when a logger is configured.
		return 0, io.EOF
	}
	return c.conn.Read(p)
}

func (c *handshakeConn) Write(p []byte) (int, error) {
	if err := c.handshake(); err != nil {
		return 0, err
	}
	return c.conn.Write(p)
}
