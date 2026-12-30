package raftcoord

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/stretchr/testify/require"
)

// syncBuffer is a log that tests read while the transport writes it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// raftServer is a Raft transport that answers each AppendEntries and counts
// the RPCs it got.
type raftServer struct {
	addr string
	rpcs atomic.Int64
}

func startRaftServer(t *testing.T, cfg Config) *raftServer {
	t.Helper()
	addr := freeLoopbackAddrs(t, 1)[0]
	cfg.LoopbackOnly = true
	if cfg.Logger == nil {
		cfg.Logger = logger.VoidLogger()
	}
	trans, err := tcpTransport(addr, nil, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = trans.(raft.WithClose).Close() })
	s := &raftServer{addr: addr}
	go func() {
		for rpc := range trans.Consumer() {
			s.rpcs.Add(1)
			rpc.Respond(&raft.AppendEntriesResponse{Term: 1}, nil)
		}
	}()
	return s
}

// raftProbe sends one AppendEntries to addr from a new transport with cfg.
func raftProbe(t *testing.T, addr string, cfg Config) error {
	t.Helper()
	cfg.LoopbackOnly = true
	trans, err := tcpTransport(freeLoopbackAddrs(t, 1)[0], nil, cfg)
	require.NoError(t, err)
	defer func() { _ = trans.(raft.WithClose).Close() }()
	var resp raft.AppendEntriesResponse
	return trans.AppendEntries("server", raft.ServerAddress(addr), &raft.AppendEntriesRequest{
		RPCHeader: raft.RPCHeader{
			ProtocolVersion: raft.ProtocolVersionMax,
		},
	}, &resp)
}

func raftTestTLS(t *testing.T) (serverTLS, clientTLS *tls.Config) {
	t.Helper()
	caPEM, certPEM, keyPEM := generateTestRaftPKI(t, "constraint-raft")
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	require.NoError(t, err)
	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(caPEM))
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
	}, &tls.Config{
		RootCAs:    pool,
		ServerName: "constraint-raft",
	}
}

// TestRaftPasswordRefusesPeer checks that a Raft listener with a password
// processes no RPC from a peer without the password or with a wrong one,
// over TCP and over TLS.  it closes a raw connection that sends no
// password.
func TestRaftPasswordRefusesPeer(t *testing.T) {
	serverTLS, clientTLS := raftTestTLS(t)
	for _, tc := range []struct {
		name   string
		server Config
		client Config
	}{
		{
			name: "tcp",
			server: Config{
				RaftPassword: "right",
			},
		},
		{
			name: "tls",
			server: Config{
				RaftServerTLS: serverTLS,
				RaftPassword:  "right",
			},
			client: Config{
				RaftClientTLS: clientTLS,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs syncBuffer
			tc.server.Logger = logger.FromSlog(slog.New(slog.NewTextHandler(&logs, nil)), slog.LevelInfo)
			s := startRaftServer(t, tc.server)

			require.Error(t, raftProbe(t, s.addr, tc.client), "no password")
			wrong := tc.client
			wrong.RaftPassword = "wrong"
			require.Error(t, raftProbe(t, s.addr, wrong), "wrong password")
			require.Zero(t, s.rpcs.Load())
			require.Eventually(t, func() bool {
				return strings.Contains(logs.String(), "refused a connection")
			}, 5*time.Second, 10*time.Millisecond)

			right := tc.client
			right.RaftPassword = "right"
			require.NoError(t, raftProbe(t, s.addr, right))
			require.Equal(t, int64(1), s.rpcs.Load())

			// a raw connection that sends the start of a Raft RPC with no
			// password gets the refusal byte and is closed.  it sends as
			// many bytes as the server reads, so the close is not a reset.
			var raw net.Conn
			var err error
			if tc.client.RaftClientTLS != nil {
				raw, err = tls.Dial("tcp", s.addr, tc.client.RaftClientTLS)
			} else {
				raw, err = net.Dial("tcp", s.addr)
			}
			require.NoError(t, err)
			defer raw.Close()
			_, err = raw.Write([]byte{0, 0x85, 0xa4, 'T', 'e', 'r'})
			require.NoError(t, err)
			require.NoError(t, raw.SetReadDeadline(time.Now().Add(10*time.Second)))
			got, err := io.ReadAll(raw)
			require.NoError(t, err, "the server closes the connection")
			require.Equal(t, []byte{0}, got)
			require.Equal(t, int64(1), s.rpcs.Load())
		})
	}
}

// TestRaftStalledPeerDoesNotBlockAccept checks that a connection that sends
// nothing does not delay a peer with the password.  the stalled connection
// waits for the auth timeout of 5 seconds.
func TestRaftStalledPeerDoesNotBlockAccept(t *testing.T) {
	s := startRaftServer(t, Config{
		RaftPassword: "right",
	})
	for range 3 {
		stalled, err := net.Dial("tcp", s.addr)
		require.NoError(t, err)
		defer stalled.Close()
	}
	time.Sleep(100 * time.Millisecond)
	start := time.Now()
	require.NoError(t, raftProbe(t, s.addr, Config{
		RaftPassword: "right",
	}))
	require.Less(t, time.Since(start), 3*time.Second)
}

// TestRaftPasswordCluster forms a cluster of three nodes over Raft TCP with
// passwords.  two nodes send the old password and one sends the new one.
// each node accepts both.
func TestRaftPasswordCluster(t *testing.T) {
	raftAddrs := freeLoopbackAddrs(t, 3)
	netw := cluster.NewMemNetwork()
	var peers []Peer
	for i := range 3 {
		id := fmt.Sprintf("n%d", i)
		peers = append(peers, Peer{
			ID:       id,
			RaftAddr: raftAddrs[i],
			Addr:     id,
			Voter:    true,
		})
	}
	passwords := []string{"old", "old", "new"}
	coords := make([]*Coordinator, 3)
	for i, p := range peers {
		mux := cluster.NewMux()
		tr := netw.Transport(p.ID)
		_, err := tr.Listen(p.Addr, mux.Accept)
		require.NoError(t, err)
		accepted := "new"
		if passwords[i] == "new" {
			accepted = "old"
		}
		c, err := New(Config{
			ID:                p.ID,
			Addr:              p.Addr,
			Peers:             peers,
			Transport:         tr,
			Mux:               mux,
			HeartbeatInterval: 20 * time.Millisecond,
			HeartbeatTimeout:  200 * time.Millisecond,
			RaftPassword:      passwords[i],
			RaftAcceptedPasswords: []string{
				accepted,
			},
			LoopbackOnly: true,
			InMemory:     true,
			tune:         fastRaft,
		})
		require.NoError(t, err)
		coords[i] = c
	}
	t.Cleanup(func() {
		for _, c := range coords {
			_ = c.Close()
		}
	})

	eventually(t, func() bool {
		for _, c := range coords {
			if c.Leader() == "" {
				return false
			}
		}
		return true
	})
	ctx, cancel := context.WithTimeout(context.Background(), waitFor)
	defer cancel()
	for _, p := range peers {
		require.NoError(t, coords[0].Propose(ctx, cluster.RegisterNode{
			ID:     p.ID,
			Addr:   p.Addr,
			BootID: "boot-" + p.ID,
		}))
	}
	for _, c := range coords {
		waitTable(t, c, func(tbl *cluster.Table) bool {
			return len(tbl.Nodes) == 3
		})
	}
	require.Error(t, raftProbe(t, raftAddrs[0], Config{}))
}

// TestRestartAloneKeepsRaftPassword checks that the Raft transport that a
// recovery starts still asks for the password.
func TestRestartAloneKeepsRaftPassword(t *testing.T) {
	raftAddr := freeLoopbackAddrs(t, 1)[0]
	netw := cluster.NewMemNetwork()
	mux := cluster.NewMux()
	tr := netw.Transport("solo")
	_, err := tr.Listen("solo", mux.Accept)
	require.NoError(t, err)
	c, err := New(Config{
		ID:   "solo",
		Addr: "solo",
		Peers: []Peer{{
			ID:       "solo",
			RaftAddr: raftAddr,
			Addr:     "solo",
			Voter:    true,
		}},
		Transport:         tr,
		Mux:               mux,
		HeartbeatInterval: 20 * time.Millisecond,
		HeartbeatTimeout:  200 * time.Millisecond,
		RaftPassword:      "right",
		LoopbackOnly:      true,
		InMemory:          true,
		tune:              fastRaft,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	eventually(t, func() bool {
		return c.raft().State() == raft.Leader
	})

	c.raftMu.Lock()
	err = c.restartAlone()
	c.raftMu.Unlock()
	require.NoError(t, err)
	eventually(t, func() bool {
		return c.raft().State() == raft.Leader
	})
	require.Error(t, raftProbe(t, raftAddr, Config{}))
	require.NoError(t, raftProbe(t, raftAddr, Config{
		RaftPassword: "right",
	}))
}
