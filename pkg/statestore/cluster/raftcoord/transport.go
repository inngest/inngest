package raftcoord

import (
	"bytes"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/clusternet"
	"github.com/inngest/inngest/pkg/clusternet/rafttls"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/statestore/cluster/tcp"
)

// ErrLoopbackOnly is returned when LoopbackOnly is enabled and a Raft bind or
// peer address is not a loopback address.
var ErrLoopbackOnly = clusternet.ErrLoopbackOnly

// IsLoopbackAddr reports whether addr is a host:port whose host is a loopback
// IP (127.0.0.0/8, ::1) or "localhost". Empty hosts, wildcards ("0.0.0.0:7000",
// "[::]:7000"), and non-loopback hosts return false.
func IsLoopbackAddr(addr string) bool {
	return clusternet.IsLoopbackAddr(addr)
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
// rafttls.StreamLayer; otherwise it uses raft.NewTCPTransport directly.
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

	layer, err := rafttls.Listen(addr, rafttls.Config{
		ServerTLS:        serverTLS,
		ClientTLS:        clientTLS,
		LoopbackOnly:     cfg.LoopbackOnly,
		HandshakeTimeout: cfg.RaftHandshakeTimeout,
		Logger:           cfg.Logger,
	})
	if err != nil {
		return nil, err
	}
	return raft.NewNetworkTransport(layer, 3, timeout, logOut), nil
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
