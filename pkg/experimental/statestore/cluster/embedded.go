package cluster

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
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
	cfg    EmbeddedConfig
	clk    sys.Clock
	bootID string
	coord  *MemCoordinator
	node   *Node
	client *Client
	tr     *directNodeTransport

	mu      sync.Mutex
	started bool
	closed  bool

	closeOnce sync.Once
	closeErr  error
}

// NewEmbeddedStopped constructs an Embedded cluster and its Client without
// initializing on-disk state, opening WAL locks, or starting background
// goroutines. Call Start(ctx) (for example from an Fx OnStart hook) to open
// storage and bring the embedded Run + Idem primaries online.
func NewEmbeddedStopped(cfg EmbeddedConfig) (*Embedded, error) {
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

	client, err := NewClient(ClientConfig{
		Transport:   tr,
		Coordinator: coord,
		Clock:       clk,
	})
	if err != nil {
		_ = coord.Close()
		return nil, fmt.Errorf("cluster: create embedded client: %w", err)
	}

	return &Embedded{
		cfg:    cfg,
		clk:    clk,
		bootID: bootID,
		coord:  coord,
		client: client,
		tr:     tr,
	}, nil
}

// Start initializes the embedded table, opens storage, starts the embedded
// Node, and blocks until both Run and Idem shards are open primaries (or ctx
// expires).
func (e *Embedded) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return engine.ErrEngineClosed
	}
	if e.started {
		e.mu.Unlock()
		return nil
	}
	e.started = true
	e.mu.Unlock()

	if _, err := e.coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{{
			ID:     embeddedNodeID,
			Addr:   embeddedNodeAddr,
			AZ:     "local",
			BootID: e.bootID,
			Voter:  true,
		}},
		NumRunShards:  1,
		NumIdemShards: 1,
		RF:            1,
		LeaseTTLMS:    (365 * 24 * time.Hour).Milliseconds(),
	}); err != nil {
		return fmt.Errorf("cluster: init embedded table: %w", err)
	}

	node, err := NewNode(NodeConfig{
		NodeID:      embeddedNodeID,
		Addr:        embeddedNodeAddr,
		AZ:          "local",
		BootID:      e.bootID,
		Voter:       true,
		RF:          1,
		DataDir:     e.cfg.DataDir,
		InMemory:    e.cfg.DataDir == "",
		Clock:       e.clk,
		Coordinator: e.coord,
		Transport:   e.tr,
		KeyTTL:      e.cfg.KeyTTL,
		EngineOpts:  e.cfg.EngineOpts,
	})
	if err != nil {
		return fmt.Errorf("cluster: create embedded node: %w", err)
	}
	e.mu.Lock()
	e.node = node
	e.mu.Unlock()
	e.tr.node.Store(node)

	if err := node.Start(ctx); err != nil {
		e.tr.node.Store(nil)
		_ = node.Close()
		return fmt.Errorf("cluster: start embedded node: %w", err)
	}
	if err := e.waitReady(ctx); err != nil {
		return err
	}
	if _, err := e.client.RefreshTable(ctx); err != nil {
		return fmt.Errorf("cluster: refresh embedded client table: %w", err)
	}
	return nil
}

// NewEmbedded starts a single-node in-process Run + Idem cluster and blocks
// until both shards are mounted and open primaries (or ctx expires).
func NewEmbedded(ctx context.Context, cfg EmbeddedConfig) (*Embedded, error) {
	emb, err := NewEmbeddedStopped(cfg)
	if err != nil {
		return nil, err
	}
	if err := emb.Start(ctx); err != nil {
		_ = emb.Close()
		return nil, err
	}
	return emb, nil
}

func (e *Embedded) waitReady(ctx context.Context) error {
	deadline := time.Now().Add(10 * time.Second)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		node := e.Node()
		runRep := node.Replica(embeddedRunID)
		idemRep := node.Replica(embeddedIdemID)
		if runRep != nil && runRep.Mode() == ModePrimary && runRep.IsOpen() &&
			idemRep != nil && idemRep.Mode() == ModePrimary && idemRep.IsOpen() {
			return nil
		}
		// Pump a report in case a shard finished promotion after the initial
		// Start() report and needs its lease grant refreshed immediately.
		_, _ = node.SendReport(ctx)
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

// Node returns the embedded storage Node (nil until Start is called).
func (e *Embedded) Node() *Node {
	e.mu.Lock()
	n := e.node
	e.mu.Unlock()
	return n
}

// RunEngine returns the mounted *engine.Engine for the embedded Run shard.
func (e *Embedded) RunEngine() *engine.Engine {
	if n := e.Node(); n != nil {
		return n.Engine(embeddedRunID)
	}
	return nil
}

// IdemStore returns the mounted *IdemStore for the embedded Idem shard.
func (e *Embedded) IdemStore() *IdemStore {
	if n := e.Node(); n != nil {
		return n.IdemStore(embeddedIdemID)
	}
	return nil
}

// Close drains queued async Delete -> IdemShard tombstones while the embedded
// transport and IdemShard remain live, then cleanly shuts down the node and
// coordinator.
func (e *Embedded) Close() error {
	e.closeOnce.Do(func() {
		e.mu.Lock()
		e.closed = true
		node := e.node
		e.mu.Unlock()

		if node != nil {
			drainCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = node.DrainTombstones(drainCtx)
			cancel()
		}
		if e.tr != nil {
			e.tr.node.Store(nil)
		}
		var firstErr error
		if node != nil {
			if err := node.Close(); err != nil && firstErr == nil {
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
