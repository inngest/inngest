package cluster

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/statestore"
	"github.com/inngest/inngest/pkg/statestore/engine"
	"github.com/inngest/inngest/pkg/statestore/sys"
)

const (
	embeddedNodeID   = "embedded-1"
	embeddedNodeAddr = "embedded-1:local"
	embeddedRunID    = uint32(1)
	embeddedIdemID   = uint32(2)
)

// EmbeddedConfig configures a single-node in-process Run + Idem cluster.
// When DataDir is empty, the cluster runs purely in memory with no WAL, cold
// storage, or disk snapshots. When DataDir is set, shared WAL, cold blocks,
// and idem.snap persist under DataDir.
type EmbeddedConfig struct {
	DataDir    string
	KeyTTL     time.Duration
	Clock      sys.Clock
	EngineOpts []engine.Option
}

// directNodeTransport dispatches RPCs directly to a single in-process *Node
// without opening TCP sockets or ports.
type directNodeTransport struct {
	node atomic.Pointer[Node]
}

func (t *directNodeTransport) Call(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	n := t.node.Load()
	if n == nil {
		return 0, nil, ErrPeerUnavailable
	}
	if addr != "" && addr != n.Addr() && addr != n.ID() {
		return 0, nil, fmt.Errorf("%w: unknown embedded addr %q", ErrPeerUnavailable, addr)
	}
	return n.HandleRPC(ctx, msgID, payload)
}

func (t *directNodeTransport) CallBulk(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	return t.Call(ctx, addr, msgID, payload)
}

// Embedded wraps a single-node in-process Statestore cluster with 1 Run shard
// and 1 Idem shard (RF=1) over an in-process RPCTransport.
type Embedded struct {
	coord  *MemCoordinator
	node   *Node
	client *Client
	tr     *directNodeTransport

	closeOnce sync.Once
	closeErr  error
}

// NewEmbedded starts a single-node in-process Run + Idem cluster and blocks
// until both shards are mounted and open primaries (or ctx expires).
func NewEmbedded(ctx context.Context, cfg EmbeddedConfig) (*Embedded, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if cfg.KeyTTL <= 0 || cfg.KeyTTL.Milliseconds() <= 0 {
		return nil, fmt.Errorf("cluster: EmbeddedConfig.KeyTTL must be > 0 (got %v): %w", cfg.KeyTTL, statestore.ErrInvalidArg)
	}
	clk := cfg.Clock
	if clk == nil {
		clk = sys.NewRealClock()
	}

	bootID := fmt.Sprintf("%s-boot-%d-%d", embeddedNodeID, clk.NowMS(), bootIDSeq.Add(1))
	tr := &directNodeTransport{}
	coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   embeddedNodeID,
		LeaderAddr: embeddedNodeAddr,
	})

	if _, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{{
			ID:     embeddedNodeID,
			Addr:   embeddedNodeAddr,
			AZ:     "local",
			BootID: bootID,
			Voter:  true,
		}},
		NumRunShards:  1,
		NumIdemShards: 1,
		RF:            1,
		LeaseTTLMS:    (365 * 24 * time.Hour).Milliseconds(),
	}); err != nil {
		_ = coord.Close()
		return nil, fmt.Errorf("cluster: init embedded table: %w", err)
	}

	node, err := NewNode(NodeConfig{
		NodeID:      embeddedNodeID,
		Addr:        embeddedNodeAddr,
		AZ:          "local",
		BootID:      bootID,
		Voter:       true,
		RF:          1,
		DataDir:     cfg.DataDir,
		InMemory:    cfg.DataDir == "",
		Clock:       clk,
		Coordinator: coord,
		Transport:   tr,
		KeyTTL:      cfg.KeyTTL,
		EngineOpts:  cfg.EngineOpts,
	})
	if err != nil {
		_ = coord.Close()
		return nil, fmt.Errorf("cluster: create embedded node: %w", err)
	}
	tr.node.Store(node)

	if err := node.Start(ctx); err != nil {
		tr.node.Store(nil)
		_ = node.Close()
		_ = coord.Close()
		return nil, fmt.Errorf("cluster: start embedded node: %w", err)
	}

	client, err := NewClient(ClientConfig{
		Transport:   tr,
		Coordinator: coord,
		Clock:       clk,
	})
	if err != nil {
		tr.node.Store(nil)
		_ = node.Close()
		_ = coord.Close()
		return nil, fmt.Errorf("cluster: create embedded client: %w", err)
	}

	emb := &Embedded{
		coord:  coord,
		node:   node,
		client: client,
		tr:     tr,
	}

	if err := emb.waitReady(ctx); err != nil {
		_ = emb.Close()
		return nil, err
	}
	if _, err := client.RefreshTable(ctx); err != nil {
		_ = emb.Close()
		return nil, fmt.Errorf("cluster: refresh embedded client table: %w", err)
	}
	return emb, nil
}

func (e *Embedded) waitReady(ctx context.Context) error {
	deadline := time.Now().Add(10 * time.Second)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		runRep := e.node.Replica(embeddedRunID)
		idemRep := e.node.Replica(embeddedIdemID)
		if runRep != nil && runRep.Mode() == ModePrimary && runRep.IsOpen() &&
			idemRep != nil && idemRep.Mode() == ModePrimary && idemRep.IsOpen() {
			return nil
		}
		// Pump a report in case a shard finished promotion after the initial
		// Start() report and needs its lease grant refreshed immediately.
		_, _ = e.node.SendReport(ctx)
		if runRep != nil && runRep.Mode() == ModePrimary && runRep.IsOpen() &&
			idemRep != nil && idemRep.Mode() == ModePrimary && idemRep.IsOpen() {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("cluster: timed out waiting for embedded shards to open")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// Client returns the cluster Client bound to the embedded node.
func (e *Embedded) Client() *Client { return e.client }

// Node returns the embedded storage Node.
func (e *Embedded) Node() *Node { return e.node }

// RunEngine returns the mounted *engine.Engine for the embedded Run shard.
func (e *Embedded) RunEngine() *engine.Engine { return e.node.Engine(embeddedRunID) }

// IdemStore returns the mounted *IdemStore for the embedded Idem shard.
func (e *Embedded) IdemStore() *IdemStore { return e.node.IdemStore(embeddedIdemID) }

// Close cleanly shuts down the embedded node and coordinator.
func (e *Embedded) Close() error {
	e.closeOnce.Do(func() {
		if e.tr != nil {
			e.tr.node.Store(nil)
		}
		var firstErr error
		if e.node != nil {
			if err := e.node.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		if e.coord != nil {
			if err := e.coord.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		e.closeErr = firstErr
	})
	return e.closeErr
}
