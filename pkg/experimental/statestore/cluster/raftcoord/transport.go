package raftcoord

import (
	"bytes"
	"cmp"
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
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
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

// ValidateRaftMTLS verifies that when TLS is enabled for Raft, both sides are
// configured for mutual TLS (server requires and verifies client certificates,
// and client presents a certificate). A nil/nil pair disables Raft TLS and is
// valid.
func ValidateRaftMTLS(serverTLS, clientTLS *tls.Config) error {
	if serverTLS == nil && clientTLS == nil {
		return nil
	}
	if serverTLS == nil || clientTLS == nil {
		return fmt.Errorf("raftcoord: raft TLS requires both server and client mTLS configs")
	}
	if serverTLS.ClientAuth != tls.RequireAndVerifyClientCert {
		return fmt.Errorf("raftcoord: raft TLS requires mutual TLS (ClientAuth must be RequireAndVerifyClientCert)")
	}
	if serverTLS.ClientCAs == nil && serverTLS.GetConfigForClient == nil {
		return fmt.Errorf("raftcoord: raft server mTLS config requires ClientCAs or GetConfigForClient")
	}
	if len(clientTLS.Certificates) == 0 && clientTLS.GetClientCertificate == nil {
		return fmt.Errorf("raftcoord: raft client mTLS config requires Certificates or GetClientCertificate")
	}
	return nil
}

// effectiveRaftTLS resolves the cloned server and client TLS configurations
// from cfg, falling back to cfg.TLSConfig when either side is unset, enforcing
// TLS 1.3 minimum when MinVersion is zero, and requiring mutual TLS whenever
// TLS is enabled.
func effectiveRaftTLS(cfg Config) (serverTLS, clientTLS *tls.Config, err error) {
	srv := cfg.RaftServerTLS
	if srv == nil {
		srv = cfg.TLSConfig
	}
	cli := cfg.RaftClientTLS
	if cli == nil {
		cli = cfg.TLSConfig
	}
	serverTLS = tcp.CloneTLSConfig(srv)
	clientTLS = tcp.CloneTLSConfig(cli)
	if err := ValidateRaftMTLS(serverTLS, clientTLS); err != nil {
		return nil, nil, err
	}
	return serverTLS, clientTLS, nil
}

// tcpTransport builds a HashiCorp Raft TCP transport listening at bindAddr and
// advertising cfg.RaftAdvertiseAddr (defaulting to the bound bindAddr). When
// TLS, LoopbackOnly, a DNS hostname RaftAdvertiseAddr, or a port-0
// RaftAdvertiseAddr is configured, it wraps Raft's network transport in a
// rafttls.StreamLayer so DNS hostnames are preserved verbatim across restarts;
// otherwise it uses raft.NewTCPTransport directly.
func tcpTransport(bindAddr string, timeout time.Duration, logOut io.Writer, cfg Config) (raft.Transport, error) {
	advStr := cmp.Or(cfg.RaftAdvertiseAddr, bindAddr)
	if cfg.LoopbackOnly && !IsLoopbackAddr(bindAddr) {
		return nil, fmt.Errorf("%w: raft address %q", ErrLoopbackOnly, bindAddr)
	}
	if cfg.LoopbackOnly && !IsLoopbackAddr(advStr) {
		return nil, fmt.Errorf("%w: raft advertise address %q", ErrLoopbackOnly, advStr)
	}
	if logOut == nil {
		logOut = io.Discard
	}
	if timeout <= 0 {
		timeout = defaultApplyTimeout
	}

	serverTLS, clientTLS, err := effectiveRaftTLS(cfg)
	if err != nil {
		return nil, err
	}
	if serverTLS == nil && clientTLS == nil && !cfg.LoopbackOnly && !rafttls.IsHostnameAdvertiseAddr(cfg.RaftAdvertiseAddr) {
		// Reject invalid non-IP advertise strings through rafttls.Listen
		// instead of letting net.ResolveTCPAddr accept legacy shorthands like
		// "0:9002" or "0.0:9002".
		if cfg.RaftAdvertiseAddr == "" || isLiteralIPAddr(cfg.RaftAdvertiseAddr) {
			advertise, err := net.ResolveTCPAddr("tcp", advStr)
			if err != nil {
				return nil, err
			}
			if cfg.RaftAdvertiseAddr == "" {
				var adv net.Addr = advertise
				if advertise.Port == 0 {
					adv = nil
				}
				return raft.NewTCPTransport(bindAddr, adv, 3, timeout, logOut)
			}
			if advertise.Port != 0 {
				return raft.NewTCPTransport(bindAddr, advertise, 3, timeout, logOut)
			}
		}
		// AdvertiseAddr uses port 0 or needs strict hostname validation: fall
		// through to rafttls.Listen.
	}

	layer, err := rafttls.Listen(bindAddr, rafttls.Config{
		AdvertiseAddr:    cfg.RaftAdvertiseAddr,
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

func isLiteralIPAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil || host == "" {
		return false
	}
	if i := strings.IndexByte(host, '%'); i >= 0 {
		host = host[:i]
	}
	return net.ParseIP(host) != nil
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
