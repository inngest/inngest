package tcp

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"syscall"
	"time"

	"github.com/inngest/inngest/pkg/clusternet"
	"github.com/inngest/inngest/pkg/logger"
)

const refusalLogMessage = "tcp: refused a connection.  check the password and the TLS certificates of the peer"

var (
	errNoPassword    = errors.New("the client sent no password")
	errWrongPassword = errors.New("wrong password")
)

// ServerAuth checks each connection that a listener accepts.  it runs the
// TLS handshake and then reads the password.  it closes a connection that
// fails a check and writes the refusal to the log.
type ServerAuth struct {
	tls      *tls.Config
	digests  [][sha256.Size]byte
	timeout  time.Duration
	logr     logger.Logger
	refusals *clusternet.RefusalLog
}

// NewServerAuth returns the checks for a listener.  a nil serverTLS turns
// TLS off.  an empty password with no accepted passwords turns the password
// check off.  a nil logr means the stdlib logger.
func NewServerAuth(serverTLS *tls.Config, password string, accepted []string, logr logger.Logger) *ServerAuth {
	if logr == nil {
		logr = logger.StdlibLogger(context.Background())
	}
	return &ServerAuth{
		tls:      CloneTLSConfig(serverTLS),
		digests:  clusternet.PasswordDigests(password, accepted),
		timeout:  defaultAuthTimeout,
		logr:     logr,
		refusals: clusternet.NewRefusalLogWithMessage(logr, clusternet.DefaultRefusalLogInterval, refusalLogMessage),
	}
}

// Enabled reports whether Handshake checks anything.
func (a *ServerAuth) Enabled() bool {
	return a.tls != nil || len(a.digests) > 0
}

// Handshake runs the TLS handshake and the password check on conn and
// returns the connection to use after them.  both checks must end before
// the auth timeout.  on failure it closes conn and returns the reason.
func (a *ServerAuth) Handshake(conn net.Conn) (net.Conn, error) {
	if !a.Enabled() {
		return conn, nil
	}
	_ = conn.SetDeadline(time.Now().Add(a.timeout))
	out := conn
	if a.tls != nil {
		tc := tls.Server(conn, a.tls)
		if err := tc.Handshake(); err != nil {
			return nil, a.refuse(conn, fmt.Errorf("TLS handshake: %w", err))
		}
		out = tc
	}
	if len(a.digests) > 0 {
		if err := serverAuthHandshake(out, a.digests); err != nil {
			return nil, a.refuse(conn, err)
		}
	}
	_ = conn.SetDeadline(time.Time{})
	return out, nil
}

func (a *ServerAuth) refuse(conn net.Conn, reason error) error {
	_ = conn.Close()
	if isPeerAbort(reason) {
		addr := ""
		if remote := conn.RemoteAddr(); remote != nil {
			addr = remote.String()
		}
		if a.logr != nil {
			a.logr.Debug("tcp: peer closed connection during handshake",
				"remote", addr,
				"reason", reason.Error(),
			)
		}
	} else {
		a.refusals.Add(conn.RemoteAddr(), reason)
	}
	return fmt.Errorf("%w: %w", ErrAuthFailed, reason)
}

// isPeerAbort reports whether err happened because the peer closed or reset
// the TCP socket before finishing the handshake (for example, a cancelled
// discovery probe), rather than a certificate or password mismatch.
func isPeerAbort(err error) bool {
	return errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, net.ErrClosed)
}
// failedDial returns the dial result for a dial that failed with err and
// was not canceled.
func failedDial(err error) int {
	var (
		verify *tls.CertificateVerificationError
		header tls.RecordHeaderError
		op     *net.OpError
	)
	switch {
	case errors.Is(err, ErrAuthFailed),
		errors.As(err, &verify),
		errors.As(err, &header),
		errors.As(err, &op) && op.Op == "remote error":
		return dialAuthFailed
	}
	return dialFailed
}
