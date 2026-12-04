package raftcoord

import (
	"context"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/clusternet"
	"github.com/inngest/inngest/pkg/clusternet/rafttls"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/tcp"
)

// ErrLoopbackOnly is returned when LoopbackOnly is enabled and a Raft bind or
// peer address is not a loopback address.
var ErrLoopbackOnly = clusternet.ErrLoopbackOnly

// tcpTransport makes a Raft TCP transport that listens at addr and gives
// addr to the other servers.  When cfg sets Raft TLS, a Raft password or
// LoopbackOnly, it wraps Raft's network transport in rafttls.StreamLayer.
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
	layerCfg := rafttls.Config{
		ClientTLS:    cfg.RaftClientTLS,
		LoopbackOnly: cfg.LoopbackOnly,
		Logger:       cfg.Logger,
	}
	if auth.Enabled() {
		layerCfg.ServerHandshake = auth.Handshake
	}
	if cfg.RaftPassword != "" {
		pw := cfg.RaftPassword
		layerCfg.ClientHandshake = func(conn net.Conn, timeout time.Duration) error {
			return tcp.ClientAuthHandshake(context.Background(), conn, pw, timeout)
		}
	}
	layer, err := rafttls.Listen(addr, layerCfg)
	if err != nil {
		return nil, err
	}
	return raft.NewNetworkTransport(layer, 3, 10*time.Second, logOut), nil
}
