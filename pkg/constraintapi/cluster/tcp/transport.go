// Package tcp is the TCP implementation of cluster.Transport.  the wire
// encoding of every message is in the package that owns the message.
// Connections optionally use TLS 1.3, shared-password authentication, and
// loopback-only address enforcement.
package tcp

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/inngest/inngest/pkg/logger"
)

const (
	// maxFrame is the largest message body in bytes.  Send and Recv refuse a
	// larger one and the stream ends.
	maxFrame = 64 << 20
	// maxKept is the largest buffer a stream or the pool keeps for the next
	// message.  one large state part then does not pin its memory.
	maxKept = 1 << 20
	// headerSize is the big endian body length in front of every message.
	headerSize = 4

	defaultDialTimeout     = 5 * time.Second
	defaultWriteTimeout    = 10 * time.Second
	defaultKeepAlivePeriod = 15 * time.Second
	defaultMaxConns        = 10_000

	// Auth handshake wire framing: 4-byte magic + 2-byte big-endian password
	// length + password bytes; server responds with 1-byte ack (0x01 or 0x00).
	authMagic          = "CSAU"
	authMaxPassLen     = 4096
	authAckOK          = 0x01
	authAckFail        = 0x00
	defaultAuthTimeout = 5 * time.Second
)

var sendBufs = sync.Pool{
	New: func() any { return new([]byte) },
}

// Transport opens one TCP connection per stream.  zero-value fields use
// safe defaults.
type Transport struct {
	// DialTimeout bounds TCP dials.  default 5s.
	DialTimeout time.Duration
	// WriteTimeout bounds each Send write call so a stalled peer cannot
	// block a writer goroutine indefinitely.  default 10s.
	WriteTimeout time.Duration
	// KeepAlivePeriod is the TCP keepalive period.  default 15s.
	KeepAlivePeriod time.Duration
	// MaxConns caps concurrent accepted connections per Listener.  default 10000.
	MaxConns int

	// ServerTLS, when non-nil, wraps accepted connections with TLS (cloned,
	// enforcing TLS 1.3 minimum if MinVersion is zero).
	ServerTLS *tls.Config
	// ClientTLS, when non-nil, dials peers over TLS (cloned, enforcing
	// TLS 1.3 minimum if MinVersion is zero).
	ClientTLS *tls.Config
	// Password is the shared password sent by Dial on new connections and
	// accepted by Listen (alongside AcceptedPasswords).  When neither Password
	// nor AcceptedPasswords is set, no auth handshake bytes are sent or read.
	Password string
	// AcceptedPasswords lists additional passwords accepted by Listen for
	// zero-downtime password rotation.
	AcceptedPasswords []string
	// LoopbackOnly restricts Listen and Dial to loopback addresses and rejects
	// accepted connections from non-loopback remote IPs.
	LoopbackOnly bool
	// Logger receives a line when the listener refuses a connection for a
	// failed TLS handshake or a wrong password.  nil means the stdlib logger.
	Logger logger.Logger
}

// New returns a transport.  it has no state and is safe for concurrent use.
func New() *Transport {
	return &Transport{}
}

func (t *Transport) dialTimeout() time.Duration {
	if t.DialTimeout > 0 {
		return t.DialTimeout
	}
	return defaultDialTimeout
}

func (t *Transport) writeTimeout() time.Duration {
	if t.WriteTimeout > 0 {
		return t.WriteTimeout
	}
	return defaultWriteTimeout
}

func (t *Transport) keepAlivePeriod() time.Duration {
	if t.KeepAlivePeriod > 0 {
		return t.KeepAlivePeriod
	}
	return defaultKeepAlivePeriod
}

func (t *Transport) maxConns() int {
	if t.MaxConns > 0 {
		return t.MaxConns
	}
	return defaultMaxConns
}

// passwordDigests returns the SHA-256 digest of password and of each
// accepted password, without empty passwords and duplicates.  the server
// compares digests, so the time of a check does not show the length of an
// accepted password.
func passwordDigests(password string, accepted []string) [][sha256.Size]byte {
	var out [][sha256.Size]byte
	for _, p := range append([]string{password}, accepted...) {
		if p == "" {
			continue
		}
		d := sha256.Sum256([]byte(p))
		if !slices.Contains(out, d) {
			out = append(out, d)
		}
	}
	return out
}

var _ cluster.Transport = (*Transport)(nil)

// Listener is the closer that Listen returns.
type Listener struct {
	ln              net.Listener
	done            chan struct{}
	maxConns        int
	writeTimeout    time.Duration
	keepAlivePeriod time.Duration
	auth            *ServerAuth
	loopbackOnly    bool
	active          atomic.Int64
}

// Listen accepts TCP connections at addr and calls accept on a new goroutine
// for each one.  the result is a *Listener.
func (t *Transport) Listen(addr string, accept func(cluster.Stream)) (io.Closer, error) {
	if t.LoopbackOnly && !IsLoopbackAddr(addr) {
		return nil, fmt.Errorf("%w: listen address %q", ErrLoopbackOnly, addr)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	l := &Listener{
		ln:              ln,
		done:            make(chan struct{}),
		maxConns:        t.maxConns(),
		writeTimeout:    t.writeTimeout(),
		keepAlivePeriod: t.keepAlivePeriod(),
		auth:            NewServerAuth(t.ServerTLS, t.Password, t.AcceptedPasswords, t.Logger),
		loopbackOnly:    t.LoopbackOnly,
	}
	go l.serve(accept)
	return l, nil
}

func (l *Listener) serve(accept func(cluster.Stream)) {
	defer close(l.done)
	for {
		conn, err := l.ln.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			// the process is out of file descriptors or the peer went away
			// during the handshake.  the listener stays up.
			time.Sleep(10 * time.Millisecond)
			continue
		}
		if l.loopbackOnly && !IsLoopbackNetAddr(conn.RemoteAddr()) {
			_ = conn.Close()
			continue
		}
		if l.active.Add(1) > int64(l.maxConns) {
			l.active.Add(-1)
			_ = conn.Close()
			continue
		}
		// Run TLS and auth handshakes in the per-connection goroutine so a
		// stalled client cannot block Accept() for other peers.
		go l.handleConn(conn, accept)
	}
}

func (l *Listener) handleConn(conn net.Conn, accept func(cluster.Stream)) {
	tuneTCPConn(conn, l.keepAlivePeriod)
	conn, err := l.auth.Handshake(conn)
	if err != nil {
		l.active.Add(-1)
		return
	}
	s := newStream(conn, l.writeTimeout, l.keepAlivePeriod, func() {
		l.active.Add(-1)
	})
	accept(s)
}

// Addr returns the address the listener is bound to.  it carries the real
// port when the listen address had port 0.
func (l *Listener) Addr() net.Addr {
	return l.ln.Addr()
}

// Close stops new dials.  open streams stay open.
func (l *Listener) Close() error {
	err := l.ln.Close()
	<-l.done
	return err
}

// Dial opens a connection to addr.  the error wraps cluster.ErrDialRefused
// and the error of the dial unless ctx ended first.
func (t *Transport) Dial(ctx context.Context, addr string) (cluster.Stream, error) {
	stats.start()
	if t.LoopbackOnly && !IsLoopbackAddr(addr) {
		stats.dials[dialFailed].Add(1)
		return nil, fmt.Errorf("%w: %w: %q", cluster.ErrDialRefused, ErrLoopbackOnly, addr)
	}
	d := net.Dialer{
		Timeout:   t.dialTimeout(),
		KeepAlive: t.keepAlivePeriod(),
	}
	var (
		conn net.Conn
		err  error
	)
	if t.ClientTLS != nil {
		td := tls.Dialer{
			NetDialer: &d,
			Config:    CloneTLSConfig(t.ClientTLS),
		}
		conn, err = td.DialContext(ctx, "tcp", addr)
	} else {
		conn, err = d.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		if ctx.Err() != nil {
			stats.dials[dialCanceled].Add(1)
			return nil, ctx.Err()
		}
		stats.dials[failedDial(err)].Add(1)
		return nil, fmt.Errorf("%w: %w", cluster.ErrDialRefused, err)
	}
	if t.LoopbackOnly && !IsLoopbackNetAddr(conn.RemoteAddr()) {
		_ = conn.Close()
		stats.dials[dialFailed].Add(1)
		return nil, fmt.Errorf("%w: %w: %q resolved to %s", cluster.ErrDialRefused, ErrLoopbackOnly, addr, conn.RemoteAddr())
	}
	if tc, ok := conn.(*tls.Conn); ok {
		tuneTCPConn(tc.NetConn(), t.keepAlivePeriod())
	} else {
		tuneTCPConn(conn, t.keepAlivePeriod())
	}
	if t.Password != "" {
		if err := ClientAuthHandshake(ctx, conn, t.Password, t.writeTimeout()); err != nil {
			_ = conn.Close()
			if ctx.Err() != nil {
				stats.dials[dialCanceled].Add(1)
				return nil, ctx.Err()
			}
			stats.dials[dialAuthFailed].Add(1)
			return nil, err
		}
	}
	stats.dials[dialOK].Add(1)
	return newStream(conn, t.writeTimeout(), t.keepAlivePeriod(), nil), nil
}

// serverAuthHandshake reads the password frame from conn and answers with
// one ack byte.  it returns nil when the SHA-256 digest of the password is
// in digests.
func serverAuthHandshake(conn net.Conn, digests [][sha256.Size]byte) error {
	var hdr [len(authMagic) + 2]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return fmt.Errorf("read the password: %w", err)
	}
	if string(hdr[:len(authMagic)]) != authMagic {
		_, _ = conn.Write([]byte{authAckFail})
		return errNoPassword
	}
	n := int(binary.BigEndian.Uint16(hdr[len(authMagic):]))
	if n == 0 || n > authMaxPassLen {
		_, _ = conn.Write([]byte{authAckFail})
		return errNoPassword
	}
	got := make([]byte, n)
	if _, err := io.ReadFull(conn, got); err != nil {
		return fmt.Errorf("read the password: %w", err)
	}
	// the loop compares with every digest and does not stop at a match.  the
	// time of the check then does not show which password matched.
	sum := sha256.Sum256(got)
	matched := 0
	for _, want := range digests {
		matched |= subtle.ConstantTimeCompare(sum[:], want[:])
	}
	if matched != 1 {
		_, _ = conn.Write([]byte{authAckFail})
		return errWrongPassword
	}
	if _, err := conn.Write([]byte{authAckOK}); err != nil {
		return fmt.Errorf("write the ack: %w", err)
	}
	return nil
}

// ClientAuthHandshake sends password on conn and reads the server's ack.
// the error wraps ErrAuthFailed when the server refuses the password or the
// exchange fails.
func ClientAuthHandshake(ctx context.Context, conn net.Conn, password string, writeTimeout time.Duration) error {
	if len(password) > authMaxPassLen {
		return fmt.Errorf("%w: %w: password exceeds %d bytes", cluster.ErrDialRefused, ErrAuthFailed, authMaxPassLen)
	}
	timeout := defaultAuthTimeout
	if writeTimeout > 0 && writeTimeout < timeout {
		timeout = writeTimeout
	}
	deadline := time.Now().Add(timeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = conn.SetDeadline(deadline)
	stopCancel := context.AfterFunc(ctx, func() {
		_ = conn.SetDeadline(time.Now())
	})
	defer stopCancel()

	frame := make([]byte, len(authMagic)+2+len(password))
	copy(frame, authMagic)
	binary.BigEndian.PutUint16(frame[len(authMagic):], uint16(len(password)))
	copy(frame[len(authMagic)+2:], password)
	if _, err := conn.Write(frame); err != nil {
		return fmt.Errorf("%w: %w: %v", cluster.ErrDialRefused, ErrAuthFailed, err)
	}
	var ack [1]byte
	if _, err := io.ReadFull(conn, ack[:]); err != nil {
		return fmt.Errorf("%w: %w: %v", cluster.ErrDialRefused, ErrAuthFailed, err)
	}
	_ = conn.SetDeadline(time.Time{})
	if ack[0] != authAckOK {
		return fmt.Errorf("%w: %w", cluster.ErrDialRefused, ErrAuthFailed)
	}
	return nil
}

func tuneTCPConn(conn net.Conn, keepAlivePeriod time.Duration) {
	if tc, ok := conn.(*net.TCPConn); ok {
		// a small message such as an Ack goes out at once and does not wait
		// for more bytes.
		_ = tc.SetNoDelay(true)
		_ = tc.SetKeepAlive(true)
		if keepAlivePeriod > 0 {
			_ = tc.SetKeepAlivePeriod(keepAlivePeriod)
		}
	}
}

// stream is one end of a connection.
type stream struct {
	conn         net.Conn
	writeTimeout time.Duration
	onClose      func()
	// failed is the first error of the stream.  the connection is closed
	// when it is set, and every later Send and Recv returns it.
	failed atomic.Pointer[error]

	wmu              sync.Mutex
	lastWriteDeadSet time.Time

	rmu sync.Mutex
	br  *bufio.Reader
	buf []byte

	// counter is this stream's byte counters in stats.
	counter *byteCounter
}

func newStream(conn net.Conn, writeTimeout, keepAlivePeriod time.Duration, onClose func()) *stream {
	tuneTCPConn(conn, keepAlivePeriod)
	stats.start()
	stats.connections.Add(1)
	return &stream{
		conn:         conn,
		writeTimeout: writeTimeout,
		onClose:      onClose,
		br:           bufio.NewReaderSize(conn, 64<<10),
		counter:      stats.counter(),
	}
}

// SetReadDeadline sets the deadline for future Recv calls.  a zero value
// clears the deadline.
func (s *stream) SetReadDeadline(t time.Time) error {
	return s.conn.SetReadDeadline(t)
}

// fail ends the stream with err unless it has ended already.  it returns
// the error the stream ended with.
func (s *stream) fail(err error) error {
	if s.failed.CompareAndSwap(nil, &err) {
		_ = s.conn.Close()
		stats.connections.Add(-1)
		if s.onClose != nil {
			s.onClose()
		}
	}
	return *s.failed.Load()
}

func broken(err error) error {
	return fmt.Errorf("%w: %v", cluster.ErrStreamBroken, err)
}

// Send writes one message with one write call, so messages of concurrent
// senders do not mix.  it blocks while the peer does not read.
func (s *stream) Send(m cluster.Message) error {
	if err := s.failed.Load(); err != nil {
		return *err
	}
	bp := sendBufs.Get().(*[]byte)
	b, err := cluster.EncodeMessage(append((*bp)[:0], 0, 0, 0, 0), m)
	if n := len(b) - headerSize; err == nil && n > maxFrame {
		err = fmt.Errorf("tcp: message of %d bytes is above the limit of %d", n, maxFrame)
	}
	if err == nil {
		binary.BigEndian.PutUint32(b, uint32(len(b)-headerSize))
		s.wmu.Lock()
		// Refresh the write deadline at most once per writeTimeout/4 so hot
		// streams avoid modifying Go's netpoll timer heap on every frame while
		// still bounding any stalled write within writeTimeout.
		if s.writeTimeout > 0 {
			now := time.Now()
			if s.lastWriteDeadSet.IsZero() || now.Sub(s.lastWriteDeadSet) >= s.writeTimeout/4 {
				_ = s.conn.SetWriteDeadline(now.Add(s.writeTimeout))
				s.lastWriteDeadSet = now
			}
		}
		_, err = s.conn.Write(b)
		s.wmu.Unlock()
		if err != nil {
			err = broken(err)
		} else {
			s.counter.sent.Add(int64(len(b)))
		}
	}
	if cap(b) <= maxKept {
		*bp = b
		sendBufs.Put(bp)
	}
	if err != nil {
		return s.fail(err)
	}
	return nil
}

// Recv reads one message.  the message does not alias the read buffer.
// after the peer closed, it returns what the peer sent before the close and
// then cluster.ErrStreamClosed.
func (s *stream) Recv() (cluster.Message, error) {
	s.rmu.Lock()
	defer s.rmu.Unlock()
	if err := s.failed.Load(); err != nil {
		return nil, *err
	}
	m, err := s.read()
	if err != nil {
		return nil, s.fail(err)
	}
	return m, nil
}

func (s *stream) read() (cluster.Message, error) {
	head, err := s.br.Peek(headerSize)
	if err == io.EOF && len(head) == 0 {
		return nil, cluster.ErrStreamClosed
	}
	if err != nil {
		return nil, broken(err)
	}
	n := int(binary.BigEndian.Uint32(head))
	if n > maxFrame {
		return nil, broken(fmt.Errorf("tcp: message of %d bytes is above the limit of %d", n, maxFrame))
	}
	_, _ = s.br.Discard(headerSize)
	if cap(s.buf) < n {
		s.buf = make([]byte, n)
	}
	b := s.buf[:n]
	if _, err := io.ReadFull(s.br, b); err != nil {
		return nil, broken(err)
	}
	s.counter.received.Add(int64(headerSize + n))
	if cap(s.buf) > maxKept {
		s.buf = nil
	}
	m, err := cluster.DecodeMessage(b)
	if err != nil {
		return nil, broken(err)
	}
	return m, nil
}

// Close closes the connection.  a Send or Recv that is blocked on this end
// returns cluster.ErrStreamClosed.
func (s *stream) Close() error {
	_ = s.fail(cluster.ErrStreamClosed)
	return nil
}
