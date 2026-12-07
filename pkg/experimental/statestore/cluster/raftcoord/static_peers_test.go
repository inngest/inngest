package raftcoord

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/stretchr/testify/require"
)

// StaticNet carries the discovery and join RPCs of the coordinators of one
// test.  a coordinator with static Peers learns the Raft server IDs of the
// other peers through them, so New refuses static Peers without a transport.
// the tests of package raftcoord_test use it too.
type StaticNet struct {
	net *cluster.MemTransport
}

func NewStaticNet(clk sys.Clock) *StaticNet {
	return &StaticNet{
		net: cluster.NewMemTransport(clk),
	}
}

// Start starts a coordinator for cfg and serves its discovery RPCs at
// cfg.Addr.
func (s *StaticNet) Start(cfg Config) (*RaftCoordinator, error) {
	cfg.Transport = s.net.Client(cfg.Addr)
	c, err := New(cfg)
	if err != nil {
		return nil, err
	}
	s.net.Register(cfg.Addr, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		respID, resp, handled, rpcErr := c.HandleDiscoveryRPC(ctx, msgID, payload)
		if !handled {
			return 0, nil, errors.New("unhandled rpc")
		}
		return respID, resp, rpcErr
	})
	return c, nil
}

func TestStaticPeersConfigValidation(t *testing.T) {
	t.Run("peer needs Addr", func(t *testing.T) {
		_, trans := NewInmemTransport("raft-n1")
		_, err := New(Config{
			ID:       "n1",
			Addr:     "10.0.0.1:7000",
			RaftAddr: "raft-n1",
			Peers: []Peer{
				{
					ID:       "n1",
					RaftAddr: "raft-n1",
					Addr:     "10.0.0.1:7000",
					Voter:    true,
				},
				{
					ID:       "n2",
					RaftAddr: "raft-n2",
					Addr:     "",
					Voter:    true,
				},
			},
			InMemory:      true,
			RaftTransport: trans,
			TuneRaft:      fastInternalRaft,
		})
		require.ErrorContains(t, err, "needs Addr")
	})

	t.Run("static Peers needs Transport or DiscoveryClient", func(t *testing.T) {
		_, trans := NewInmemTransport("raft-n1")
		_, err := New(Config{
			ID:       "n1",
			Addr:     "10.0.0.1:7000",
			RaftAddr: "raft-n1",
			Peers: []Peer{
				{
					ID:       "n1",
					RaftAddr: "raft-n1",
					Addr:     "10.0.0.1:7000",
					Voter:    true,
				},
				{
					ID:       "n2",
					RaftAddr: "raft-n2",
					Addr:     "10.0.0.2:7000",
					Voter:    true,
				},
			},
			InMemory:      true,
			RaftTransport: trans,
			TuneRaft:      fastInternalRaft,
		})
		require.ErrorContains(t, err, "Transport or DiscoveryClient")
	})

	t.Run("discovery mode needs Transport or DiscoveryClient", func(t *testing.T) {
		_, trans := NewInmemTransport("raft-n1")
		_, err := New(Config{
			ID:              "n1",
			Addr:            "10.0.0.1:7000",
			RaftAddr:        "raft-n1",
			Join:            []string{"10.0.0.2:7000"},
			BootstrapExpect: 3,
			InMemory:        true,
			RaftTransport:   trans,
			TuneRaft:        fastInternalRaft,
		})
		require.ErrorContains(t, err, "Transport or DiscoveryClient")
	})

	t.Run("Peers + BootstrapExpect without Join", func(t *testing.T) {
		net := NewStaticNet(sys.NewRealClock())
		_, trans := NewInmemTransport("raft-n1")
		_, err := New(Config{
			ID:       "n1",
			Addr:     "10.0.0.1:7000",
			RaftAddr: "raft-n1",
			Peers: []Peer{
				{
					ID:       "n1",
					RaftAddr: "raft-n1",
					Addr:     "10.0.0.1:7000",
					Voter:    true,
				},
				{
					ID:       "n2",
					RaftAddr: "raft-n2",
					Addr:     "10.0.0.2:7000",
					Voter:    true,
				},
			},
			BootstrapExpect: 2,
			Transport:       net.net.Client("10.0.0.1:7000"),
			InMemory:        true,
			RaftTransport:   trans,
			TuneRaft:        fastInternalRaft,
		})
		require.ErrorContains(t, err, "BootstrapExpect")
	})

	t.Run("single-node Peers falls back to bound RaftAddr", func(t *testing.T) {
		_, trans := NewInmemTransport("raft-single")
		c, err := New(Config{
			ID:       "n1",
			Addr:     "10.0.0.1:7000",
			RaftAddr: "raft-single",
			Peers: []Peer{
				{
					ID:       "n1",
					RaftAddr: "",
					Addr:     "10.0.0.1:7000",
					Voter:    true,
				},
			},
			InMemory:      true,
			RaftTransport: trans,
			TuneRaft:      fastInternalRaft,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = c.Close() })
		require.Eventually(t, c.IsLeader, 5*time.Second, 10*time.Millisecond)
		cfg, err := c.Configuration()
		require.NoError(t, err)
		require.Len(t, cfg.Servers, 1)
		require.Equal(t, "raft-single", string(cfg.Servers[0].Address))
	})
}

func TestHandleJoinRejectsInvalidIDs(t *testing.T) {
	ctx := context.Background()
	_, trans := NewInmemTransport("raft-n1")
	c, err := New(Config{
		ID:       "n1",
		Addr:     "10.0.0.1:7000",
		RaftAddr: "raft-n1",
		Peers: []Peer{
			{
				ID:       "n1",
				RaftAddr: "raft-n1",
				Addr:     "10.0.0.1:7000",
				Voter:    true,
			},
		},
		InMemory:      true,
		RaftTransport: trans,
		TuneRaft:      fastInternalRaft,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	require.Eventually(t, c.IsLeader, 5*time.Second, 10*time.Millisecond)

	cases := []struct {
		name string
		req  JoinRequest
	}{
		{
			name: "at sign in node ID",
			req: JoinRequest{
				ID:       "bad@node",
				RaftID:   "bad@node@g1",
				RaftAddr: "raft-bad",
				Addr:     "10.0.0.9:7000",
			},
		},
		{
			name: "bare generation-less RaftID",
			req: JoinRequest{
				ID:       "n2",
				RaftID:   "n2",
				RaftAddr: "raft-n2",
				Addr:     "10.0.0.2:7000",
			},
		},
		{
			name: "mismatched RaftID",
			req: JoinRequest{
				ID:       "n2",
				RaftID:   "n3@g1",
				RaftAddr: "raft-n2",
				Addr:     "10.0.0.2:7000",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reply := c.HandleJoin(ctx, tc.req)
			require.False(t, reply.OK)
			require.True(t, reply.Rejected)
			require.NotEmpty(t, reply.Error)
		})
	}
}
