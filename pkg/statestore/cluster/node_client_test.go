package cluster_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution/state"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/statestore"
	"github.com/inngest/inngest/pkg/statestore/cluster"
	"github.com/inngest/inngest/pkg/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/statestore/engine"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/oklog/ulid/v2"
)

type tcpTestCluster struct {
	t          *testing.T
	coord      *cluster.MemCoordinator
	nodes      map[string]*cluster.Node
	nodeOrder  []string
	transports map[string]*tcp.Transport
	clientTr   *tcp.Transport
	client     *cluster.Client
	cancel     context.CancelFunc
}

func newTCPTestCluster(t *testing.T, numRunShards, numIdemShards int) *tcpTestCluster {
	t.Helper()

	clk := sys.NewRealClock()
	coord := cluster.NewMemCoordinator(clk)

	nodeIDs := []string{"n1", "n2", "n3"}
	azs := []string{"az-a", "az-b", "az-c"}

	transports := make(map[string]*tcp.Transport, len(nodeIDs))
	addrs := make(map[string]string, len(nodeIDs))
	nodes := make(map[string]*cluster.Node, len(nodeIDs))

	// First create each node's Transport and bind a listener with a late-bound
	// handler wrapper so we know exact loopback addresses before CmdInit.
	var handlerMu sync.RWMutex
	handlers := make(map[string]cluster.Handler, len(nodeIDs))

	for _, id := range nodeIDs {
		tr := tcp.New(tcp.Config{
			ControlStreamsPerNode: 2,
			BulkStreamsPerNode:    2,
		})
		nodeID := id
		addr, err := tr.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			handlerMu.RLock()
			h := handlers[nodeID]
			handlerMu.RUnlock()
			if h == nil {
				return 0, nil, cluster.ErrPeerUnavailable
			}
			return h(ctx, msgID, payload)
		})
		if err != nil {
			t.Fatalf("tcp listen %s: %v", id, err)
		}
		transports[id] = tr
		addrs[id] = addr
	}

	initNodes := make([]cluster.NodeRow, len(nodeIDs))
	for i, id := range nodeIDs {
		initNodes[i] = cluster.NodeRow{
			ID:     id,
			Addr:   addrs[id],
			AZ:     azs[i],
			BootID: id + "-boot-1",
			Voter:  true,
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	if _, err := coord.Propose(ctx, cluster.Command{
		Type:          cluster.CmdInit,
		Nodes:         initNodes,
		RF:            2,
		NumRunShards:  numRunShards,
		NumIdemShards: numIdemShards,
	}); err != nil {
		cancel()
		t.Fatalf("CmdInit: %v", err)
	}

	for i, id := range nodeIDs {
		node, err := cluster.NewNode(cluster.NodeConfig{
			NodeID:         id,
			Addr:           addrs[id],
			AZ:             azs[i],
			BootID:         id + "-boot-1",
			DataDir:        t.TempDir(),
			Clock:          clk,
			Coordinator:    coord,
			Transport:      transports[id],
			ReportInterval: 100 * time.Millisecond,
			EngineOpts: []engine.Option{
				engine.WithArenaBytes(16 << 20),
				engine.WithMaxOverflowBytes(32 << 20),
				engine.WithMaxRuns(1024),
				engine.WithAuxMaxEntries(2048),
			},

			KeyTTL:   24 * time.Hour,
			ClaimTTL: 24 * time.Hour,
		})
		if err != nil {
			cancel()
			t.Fatalf("NewNode %s: %v", id, err)
		}
		nodes[id] = node
		handlerMu.Lock()
		handlers[id] = node.HandleRPC
		handlerMu.Unlock()
	}

	for _, id := range nodeIDs {
		if err := nodes[id].Start(ctx); err != nil {
			cancel()
			t.Fatalf("Start %s: %v", id, err)
		}
	}

	// Wait until all shard primaries are open and term-barrier confirmed.
	waitUntil(t, 5*time.Second, "all tcp cluster primaries open", func() bool {
		tbl := coord.Table()
		for _, sr := range tbl.Shards {
			if sr.Primary == "" || sr.MinCommittedTerm < sr.Term {
				return false
			}
			rep := nodes[sr.Primary].Replica(sr.ShardID)
			if rep == nil || !rep.IsOpen() {
				return false
			}
		}
		return true
	})

	clientTr := tcp.New(tcp.Config{
		ControlStreamsPerNode: 2,
		BulkStreamsPerNode:    2,
	})
	seeds := []string{addrs["n1"], addrs["n2"], addrs["n3"]}
	client, err := cluster.NewClient(cluster.ClientConfig{
		Transport:    clientTr,
		Seeds:        seeds,
		Clock:        clk,
		MaxRetries:   8,
		RetryBackoff: 15 * time.Millisecond,
	})
	if err != nil {
		cancel()
		t.Fatalf("NewClient: %v", err)
	}

	tc := &tcpTestCluster{
		t:          t,
		coord:      coord,
		nodes:      nodes,
		nodeOrder:  nodeIDs,
		transports: transports,
		clientTr:   clientTr,
		client:     client,
		cancel:     cancel,
	}
	t.Cleanup(tc.close)
	return tc
}

func (tc *tcpTestCluster) close() {
	tc.cancel()
	_ = tc.clientTr.Close()
	for _, id := range tc.nodeOrder {
		_ = tc.nodes[id].Close()
	}
	for _, id := range tc.nodeOrder {
		_ = tc.transports[id].Close()
	}
	_ = tc.coord.Close()
}

type simTestCluster struct {
	t         *testing.T
	clk       *sim.SimClock
	mt        *cluster.MemTransport
	coord     *cluster.MemCoordinator
	nodes     map[string]*cluster.Node
	nodeOrder []string
	client    *cluster.Client
	cancel    context.CancelFunc
}

func newSimTestCluster(t *testing.T, baseMS int64, numRunShards, numIdemShards int) *simTestCluster {
	t.Helper()

	clk := sim.NewSimClock(time.UnixMilli(baseMS).UTC())
	mt := cluster.NewMemTransport(clk)
	coord := cluster.NewMemCoordinator(clk)

	nodeIDs := []string{"n1", "n2", "n3"}
	azs := []string{"az-a", "az-b", "az-c"}
	initNodes := make([]cluster.NodeRow, len(nodeIDs))
	for i, id := range nodeIDs {
		initNodes[i] = cluster.NodeRow{
			ID:     id,
			Addr:   id + ":9000",
			AZ:     azs[i],
			BootID: id + "-boot-1",
			Voter:  true,
		}
	}

	ctx, cancel := context.WithCancel(context.Background())

	// Create and register all nodes on MemTransport BEFORE CmdInit so peer
	// handlers are available as soon as shards are assigned.
	nodes := make(map[string]*cluster.Node, len(nodeIDs))
	for i, id := range nodeIDs {
		seedBase := uint64((i + 1) * 1000)
		addr := id + ":9000"
		node, err := cluster.NewNode(cluster.NodeConfig{
			NodeID:         id,
			Addr:           addr,
			AZ:             azs[i],
			BootID:         id + "-boot-1",
			WALFS:          sim.NewSimFS(sim.NewRand(seedBase)),
			ShardFSFactory: makeSimShardFSFactory(seedBase + 100),
			Clock:          clk,
			Coordinator:    coord,
			Transport:      mt.Client(addr),
			ReportInterval: 300 * time.Millisecond,
			EngineOpts: []engine.Option{
				engine.WithArenaBytes(16 << 20),
				engine.WithMaxOverflowBytes(32 << 20),
				engine.WithMaxRuns(1024),
				engine.WithAuxMaxEntries(2048),
			},

			KeyTTL:   24 * time.Hour,
			ClaimTTL: 24 * time.Hour,
		})
		if err != nil {
			cancel()
			t.Fatalf("NewNode %s: %v", id, err)
		}
		nodes[id] = node
		mt.Register(addr, node.HandleRPC)
	}

	if _, err := coord.Propose(ctx, cluster.Command{
		Type:          cluster.CmdInit,
		Nodes:         initNodes,
		RF:            2,
		NumRunShards:  numRunShards,
		NumIdemShards: numIdemShards,
	}); err != nil {
		cancel()
		t.Fatalf("CmdInit: %v", err)
	}

	for _, id := range nodeIDs {
		if err := nodes[id].Start(ctx); err != nil {
			cancel()
			t.Fatalf("Start %s: %v", id, err)
		}
	}

	waitUntil(t, 5*time.Second, "all sim cluster primaries open and barriers replicated", func() bool {
		clk.Advance(5 * time.Millisecond)
		tbl := coord.Table()
		for _, sr := range tbl.Shards {
			if sr.Primary == "" || sr.MinCommittedTerm < sr.Term {
				return false
			}
			rep := nodes[sr.Primary].Replica(sr.ShardID)
			if rep == nil || !rep.IsOpen() {
				return false
			}
			for _, peer := range sr.InSync {
				if peer == sr.Primary {
					continue
				}
				if nodes[peer].Replica(sr.ShardID) == nil {
					return false
				}
				if r := rep.Replicator(); r == nil || r.PeerAckedLSN(peer) < 1 {
					return false
				}
			}
		}
		return true
	})
	for _, id := range nodeIDs {
		if _, err := nodes[id].SendReport(ctx); err != nil {
			cancel()
			t.Fatalf("initial SendReport %s: %v", id, err)
		}
	}

	client, err := cluster.NewClient(cluster.ClientConfig{
		Transport:    mt.Client("client"),
		Seeds:        []string{"n1:9000", "n2:9000", "n3:9000"},
		Clock:        clk,
		MaxRetries:   6,
		RetryBackoff: 10 * time.Millisecond,
	})
	if err != nil {
		cancel()
		t.Fatalf("NewClient: %v", err)
	}

	sc := &simTestCluster{
		t:         t,
		clk:       clk,
		mt:        mt,
		coord:     coord,
		nodes:     nodes,
		nodeOrder: nodeIDs,
		client:    client,
		cancel:    cancel,
	}
	t.Cleanup(sc.close)
	return sc
}

func (sc *simTestCluster) sendAllReports(ctx context.Context) {
	for _, id := range sc.nodeOrder {
		if _, err := sc.nodes[id].SendReport(ctx); err != nil {
			sc.t.Fatalf("SendReport %s: %v", id, err)
		}
	}
}

func (sc *simTestCluster) close() {
	sc.cancel()
	for _, id := range sc.nodeOrder {
		_ = sc.nodes[id].Close()
	}
	_ = sc.coord.Close()
}

func makeSimShardFSFactory(seedBase uint64) cluster.ShardFSFactory {
	var seq atomic.Uint64
	return func(shardID uint32, kind cluster.ShardKind) (sys.FileStore, sys.FileStore, sys.FileStore, error) {
		n := seq.Add(1)
		base := seedBase + uint64(shardID)*31 + n*7
		catchupFS := sim.NewSimFS(sim.NewRand(base + 3))
		if kind == cluster.ShardKindIdem {
			return nil, nil, catchupFS, nil
		}
		coldFS := sim.NewSimFS(sim.NewRand(base + 1))
		auxFS := sim.NewSimFS(sim.NewRand(base + 2))
		return coldFS, auxFS, catchupFS, nil
	}
}

func makeNowRunID(tsMS uint64, entropyByte byte) statev2.ID {
	var id ulid.ULID
	_ = id.SetTime(tsMS)
	for i := 6; i < 16; i++ {
		id[i] = entropyByte + byte(i)
	}
	return statev2.ID{
		RunID:      id,
		FunctionID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fn-parity")),
		Tenant: statev2.Tenant{
			AppID:     uuid.NewSHA1(uuid.NameSpaceOID, []byte("app-parity")),
			EnvID:     uuid.NewSHA1(uuid.NameSpaceOID, []byte("env-parity")),
			AccountID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("acct-parity")),
		},
	}
}

// TestTCPClusterRunServiceParity verifies full statev2.RunService,
// FinalizationClaimAdapter, MetadataSizeIncrementer, and LoadExecutionState
// parity over a 3-node loopback TCP cluster (RF=2, 8 run shards, 4 idem shards).
func TestTCPClusterRunServiceParity(t *testing.T) {
	tc := newTCPTestCluster(t, 8, 4)
	ctx := context.Background()
	c := tc.client
	svc := extSvc(c)

	nowMS := uint64(time.Now().UnixMilli())
	id := makeNowRunID(nowMS, 1)

	cfg := statev2.Config{
		FunctionVersion: 3,
		RequestVersion:  2,
		Idempotency:     "parity-idem-key-1",
		StartedAt:       time.Unix(int64(nowMS/1000), 0).UTC(),
		EventIDs:        []ulid.ULID{id.RunID},
		Context:         map[string]any{"__fnslug": "app-fn", "custom": "value"},
	}
	statev2.InitConfig(&cfg)

	cs := statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     id,
			Config: cfg,
		},
		Events: []json.RawMessage{
			json.RawMessage(`{"name":"order/created","data":{"amount":42}}`),
		},
		Steps: []state.MemoizedStep{
			{ID: "init-step", Data: map[string]any{"seeded": true}},
		},
		StepInputs: []state.MemoizedStep{
			{ID: "input-step", Data: map[string]any{"prompt": "hello"}},
		},
	}

	// Create + Exists.
	created, err := extCreate(ctx, c, cs)
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if created.Metadata.ID.RunID != id.RunID {
		t.Fatalf("created RunID mismatch: got %s want %s", created.Metadata.ID.RunID, id.RunID)
	}
	if created.Metadata.Config.EventID() != id.RunID {
		t.Fatalf("created EventID mismatch: got %s want %s", created.Metadata.Config.EventID(), id.RunID)
	}

	exists, err := c.RecordExists(ctx, id.RunID)
	if err != nil || !exists {
		t.Fatalf("Exists: got (%v, %v), want (true, nil)", exists, err)
	}

	// LoadMetadata (normal and OmitStackAndStepMetrics).
	md, err := svc.LoadMetadata(ctx, id)
	if err != nil {
		t.Fatalf("LoadMetadata: %v", err)
	}
	if md.Config.FunctionVersion != 3 || md.Config.FunctionSlug() != "app-fn" {
		t.Fatalf("LoadMetadata config mismatch: %+v", md.Config)
	}
	mdOmit, err := svc.LoadMetadata(ctx, id, statev2.OmitStackAndStepMetrics())
	if err != nil {
		t.Fatalf("LoadMetadata(OmitStackAndStepMetrics): %v", err)
	}
	if len(mdOmit.Stack) != 0 {
		t.Fatalf("expected empty stack with OmitStackAndStepMetrics, got %v", mdOmit.Stack)
	}

	// LoadEvents, LoadStepInputs, LoadSteps.
	evts, err := svc.LoadEvents(ctx, id)
	if err != nil || len(evts) != 1 {
		t.Fatalf("LoadEvents: got len=%d err=%v", len(evts), err)
	}
	inputs, err := svc.LoadStepInputs(ctx, id)
	if err != nil || len(inputs) != 1 || string(inputs["input-step"]) != `{"prompt":"hello"}` {
		t.Fatalf("LoadStepInputs: got %v err=%v", inputs, err)
	}

	// SavePending + LoadPending.
	if err := svc.SavePending(ctx, id, []string{"step-small", "step-bulk"}); err != nil {
		t.Fatalf("SavePending: %v", err)
	}
	pending, err := svc.LoadPending(ctx, id)
	if err != nil || !slices.Contains(pending, "step-small") || !slices.Contains(pending, "step-bulk") {
		t.Fatalf("LoadPending mismatch: %v err=%v", pending, err)
	}

	// AppendItem small + idempotent retry + duplicate conflict + bulk (>256 KiB).
	smallRes, err := c.AppendItem(ctx, statestore.AppendItemReq{ID: id.RunID, ItemID: "step-small", Data: []byte(`{"result":"ok"}`)})
	if err != nil || !smallRes.HasPending {
		t.Fatalf("SaveStep small: got (%v, %v), want (true, nil)", smallRes.HasPending, err)
	}
	dupRes, err := c.AppendItem(ctx, statestore.AppendItemReq{ID: id.RunID, ItemID: "step-small", Data: []byte(`{"result":"ok"}`)})
	if !errors.Is(err, statestore.ErrIdempotentItem) || !dupRes.HasPending {
		t.Fatalf("SaveStep idempotent retry: got (%v, %v), want (true, ErrIdempotentItem)", dupRes.HasPending, err)
	}
	if _, err := c.AppendItem(ctx, statestore.AppendItemReq{ID: id.RunID, ItemID: "step-small", Data: []byte(`{"result":"conflict"}`)}); !errors.Is(err, statestore.ErrDuplicateItem) {
		t.Fatalf("SaveStep duplicate conflict: got %v, want ErrDuplicateItem", err)
	}

	// Bulk step (>256 KiB) exercises CallBulk over TCP.
	bigText := bytes.Repeat([]byte("A"), 300<<10)
	bulkJSON := append(append([]byte(`{"blob":"`), bigText...), []byte(`"}`)...)
	bulkRes, err := c.AppendItem(ctx, statestore.AppendItemReq{ID: id.RunID, ItemID: "step-bulk", Data: bulkJSON})
	if err != nil || bulkRes.HasPending {
		t.Fatalf("SaveStep bulk: got (%v, %v), want (false, nil)", bulkRes.HasPending, err)
	}
	if tc.clientTr.Stats().BulkRequests == 0 {
		t.Fatalf("expected BulkRequests > 0 after >256KiB SaveStep")
	}

	// LoadSteps, LoadStepsWithIDs, LoadStack, LoadState.
	allSteps, err := svc.LoadSteps(ctx, id)
	if err != nil {
		t.Fatalf("LoadSteps: %v", err)
	}
	if !bytes.Equal(allSteps["step-bulk"], bulkJSON) {
		t.Fatalf("bulk step payload mismatch: got %d bytes want %d", len(allSteps["step-bulk"]), len(bulkJSON))
	}
	subset, err := svc.LoadStepsWithIDs(ctx, id, []string{"step-small"})
	if err != nil || len(subset) != 1 || string(subset["step-small"]) != `{"result":"ok"}` {
		t.Fatalf("LoadStepsWithIDs: got %v err=%v", subset, err)
	}
	stack, err := svc.LoadStack(ctx, id)
	if err != nil || !slices.Contains(stack, "step-small") || !slices.Contains(stack, "step-bulk") {
		t.Fatalf("LoadStack: got %v err=%v", stack, err)
	}
	fullState, err := svc.LoadState(ctx, id)
	if err != nil || len(fullState.Events) != 1 || len(fullState.Steps) < 3 {
		t.Fatalf("LoadState: got events=%d steps=%d err=%v", len(fullState.Events), len(fullState.Steps), err)
	}

	// UpdateMetadata + IncrementMetadataSize.
	newStart := time.Unix(int64(nowMS/1000)+5, 0).UTC()
	if err := svc.UpdateMetadata(ctx, id, statev2.MutableConfig{
		StartedAt:      newStart,
		RequestVersion: 3,
		ForceStepPlan:  true,
		HasAI:          true,
	}); err != nil {
		t.Fatalf("UpdateMetadata: %v", err)
	}
	if err := svc.IncrementMetadataSize(ctx, id, 128); err != nil {
		t.Fatalf("IncrementMetadataSize: %v", err)
	}
	md2, err := svc.LoadMetadata(ctx, id)
	if err != nil {
		t.Fatalf("LoadMetadata after update: %v", err)
	}
	if md2.Config.RequestVersion != 3 || !md2.Config.ForceStepPlan || !md2.Config.HasAI || md2.Metrics.MetadataSize != 128 {
		t.Fatalf("updated metadata mismatch: cfg=%+v metrics=%+v", md2.Config, md2.Metrics)
	}

	// ConsumePause.
	pauseRes, err := extConsumePause(ctx, c, state.Pause{
		WorkspaceID: id.Tenant.EnvID,
		Identifier:  statev2.NewPauseIdentifier(id),
		DataKey:     "pause-step-1",
	}, state.ConsumePauseOpts{Data: map[string]any{"resumed": true}})
	if err != nil || !pauseRes.DidConsume {
		t.Fatalf("ConsumePause: got (%+v, %v)", pauseRes, err)
	}

	// SubRecord lifecycle.
	if err := c.PutSubRecord(ctx, id.RunID, statestore.PutSubRecordReq{
		Record: statestore.SubRecord{
			Label:   "app-on-defer",
			Key:     "defer-hash-1",
			Status:  uint8(enums.DeferStatusAfterRun),
			Payload: []byte(`{"x":1}`),
			Meta:    []byte(`{"layer":"a"}`),
		},
		MaxCount:         20,
		MaxAggPayload:    4 << 20,
		OverflowStatus:   uint8(enums.DeferStatusRejected),
		RejectOnOverflow: true,
	}); err != nil {
		t.Fatalf("PutSubRecord: %v", err)
	}
	subSec, err := c.LoadSections(ctx, id.RunID, statestore.SectionSubRecords)
	if err != nil || len(subSec.SubRecords) != 1 || subSec.SubRecords[0].Key != "defer-hash-1" || string(subSec.SubRecords[0].Payload) != `{"x":1}` {
		t.Fatalf("LoadSubRecords: got %+v err=%v", subSec.SubRecords, err)
	}
	if err := c.SetSubRecordStatus(ctx, id.RunID, "defer-hash-1", uint8(enums.DeferStatusAborted), true); err != nil {
		t.Fatalf("SetSubRecordStatus: %v", err)
	}
	if err := c.PutSubRecord(ctx, id.RunID, statestore.PutSubRecordReq{
		Record: statestore.SubRecord{
			Label:  "app-on-defer",
			Key:    "defer-hash-rej",
			Status: uint8(enums.DeferStatusRejected),
		},
		MaxCount: 20,
	}); err != nil {
		t.Fatalf("PutSubRecord rejected: %v", err)
	}
	subMetaSec, err := c.LoadSections(ctx, id.RunID, statestore.SectionSubRecordsMeta)
	subsMeta := make(map[string]statestore.SubRecordMeta, len(subMetaSec.SubRecordsMeta))
	for _, sm := range subMetaSec.SubRecordsMeta {
		subsMeta[sm.Key] = sm
	}
	if err != nil || len(subsMeta) != 2 ||
		subsMeta["defer-hash-1"].Status != uint8(enums.DeferStatusAborted) ||
		subsMeta["defer-hash-rej"].Status != uint8(enums.DeferStatusRejected) {
		t.Fatalf("LoadSubRecordsMeta: got %+v err=%v", subsMeta, err)
	}

	// Mailbox lifecycle.
	wake, err := c.RecordMailboxWait(ctx, id.RunID, statestore.MailboxWait{
		WaitID:     "wait-1",
		Mailbox:    "inbox-1",
		SeenItemID: "pause-step-1",
		Meta:       []byte(`{"inc":"in-1","gid":"grp-1"}`),
	})
	if err != nil || wake != nil {
		t.Fatalf("RecordMailboxWait: got (%+v, %v), want (nil, nil)", wake, err)
	}
	waitSec, err := c.LoadSections(ctx, id.RunID, statestore.SectionMailboxWaits)
	if err != nil || len(waitSec.MailboxWaits.Waits) != 1 {
		t.Fatalf("LoadMailboxWaits: got %+v err=%v", waitSec.MailboxWaits, err)
	}
	msgWake, err := c.SaveMailboxItem(ctx, id.RunID, statestore.MailboxAppendReq{
		ItemID:  "inbox-msg-1",
		Mailbox: "inbox-1",
		Value:   []byte(`{"inngest/inbox":"inbox-1","event":{"name":"ping"}}`),
		ItemTag: "inbox-1",
	})
	if err != nil || msgWake == nil || msgWake.ItemID != "inbox-msg-1" {
		t.Fatalf("SaveMailboxItem: got (%+v, %v)", msgWake, err)
	}
	if err := c.DeleteMailboxWait(ctx, id.RunID, "inbox-1", "wait-1"); err != nil {
		t.Fatalf("DeleteMailboxWait: %v", err)
	}
	// TimeoutMailboxWait on a fresh wait.
	if _, err := c.RecordMailboxWait(ctx, id.RunID, statestore.MailboxWait{
		WaitID:     "wait-2",
		Mailbox:    "inbox-2",
		SeenItemID: "inbox-msg-1",
		Meta:       []byte(`{"t":true,"inc":"in-2","gid":"grp-2"}`),
	}); err != nil {
		t.Fatalf("RecordMailboxWait wait-2: %v", err)
	}
	toWake, err := c.TimeoutMailboxWait(ctx, id.RunID, "inbox-2", "wait-2", []byte(`{"timedOut":true}`))
	if err != nil || toWake == nil || !toWake.TimedOut {
		t.Fatalf("TimeoutMailboxWait: got (%+v, %v)", toWake, err)
	}
	// CloseMailbox + ErrMailboxClosed parity.
	if _, _, err := c.CloseMailbox(ctx, id.RunID, statestore.MailboxClose{ItemID: "close-inbox-1", Mailbox: "inbox-1"}); err != nil {
		t.Fatalf("CloseMailbox: %v", err)
	}
	if _, err := c.SaveMailboxItem(ctx, id.RunID, statestore.MailboxAppendReq{
		ItemID:  "inbox-msg-after-close",
		Mailbox: "inbox-1",
		Value:   []byte(`{"late":true}`),
	}); !errors.Is(err, statestore.ErrMailboxClosed) {
		t.Fatalf("SaveMailboxItem on closed mailbox: got %v, want ErrMailboxClosed", err)
	}

	// Composite LoadExecutionState with subset masks + RunLSN monotonicity.
	esPartial, err := svc.LoadExecutionState(ctx, id, cluster.MaskMetadata|cluster.MaskSubRecordsMeta|cluster.MaskMailboxWaits)
	if err != nil {
		t.Fatalf("LoadExecutionState partial: %v", err)
	}
	if esPartial.RunLSN == 0 {
		t.Fatalf("expected RunLSN > 0")
	}
	if esPartial.Metadata.ID.RunID != id.RunID || len(esPartial.SubRecordsMeta) != 2 || len(esPartial.MailboxWaits.Closed) != 1 {
		t.Fatalf("partial ExecutionState mismatch: %+v", esPartial)
	}
	if esPartial.Events != nil || esPartial.Steps != nil {
		t.Fatalf("unrequested fields should be nil in partial ExecutionState")
	}

	if _, err := svc.SaveStep(ctx, id, "step-after-lsn", []byte(`{"v":2}`)); err != nil {
		t.Fatalf("SaveStep after lsn: %v", err)
	}
	esFull, err := svc.LoadExecutionState(ctx, id, cluster.MaskAll)
	if err != nil {
		t.Fatalf("LoadExecutionState full: %v", err)
	}
	if esFull.RunLSN <= esPartial.RunLSN {
		t.Fatalf("expected RunLSN to advance: before=%d after=%d", esPartial.RunLSN, esFull.RunLSN)
	}
	if len(esFull.Events) != 1 || len(esFull.Steps) < 4 || len(esFull.Stack) < 4 {
		t.Fatalf("full ExecutionState incomplete: events=%d steps=%d stack=%d", len(esFull.Events), len(esFull.Steps), len(esFull.Stack))
	}

	// FinalizationClaim: acquire -> duplicate blocked -> survives Delete -> release -> re-acquire succeeds.
	claim1, err := extClaim(ctx, c, md2)
	if err != nil || !claim1.Claimed() {
		t.Fatalf("ClaimFinalization #1: got (%v, %v), want (true, nil)", claim1.Claimed(), err)
	}
	claimDup, err := extClaim(ctx, c, md2)
	if err != nil || claimDup.Claimed() {
		t.Fatalf("ClaimFinalization duplicate: got (%v, %v), want (false, nil)", claimDup.Claimed(), err)
	}

	// Delete the run and verify finalization claim survives Delete.
	if err := svc.Delete(ctx, id); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	existsAfterDel, err := c.RecordExists(ctx, id.RunID)
	if err != nil || existsAfterDel {
		t.Fatalf("Exists after Delete: got (%v, %v), want (false, nil)", existsAfterDel, err)
	}
	claimAfterDel, err := extClaim(ctx, c, md2)
	if err != nil || claimAfterDel.Claimed() {
		t.Fatalf("ClaimFinalization after Delete should remain claimed: got (%v, %v)", claimAfterDel.Claimed(), err)
	}
	if err := claim1.Release(ctx); err != nil {
		t.Fatalf("claim1.Release: %v", err)
	}
	claimReacquired, err := extClaim(ctx, c, md2)
	if err != nil || !claimReacquired.Claimed() {
		t.Fatalf("ClaimFinalization after Release: got (%v, %v), want (true, nil)", claimReacquired.Claimed(), err)
	}
	_ = claimReacquired.Release(ctx)

	// Migrate + Delete(WithIsMigration).
	migID := makeNowRunID(nowMS+1, 9)
	migCfg := statev2.Config{
		FunctionVersion: 2,
		RequestVersion:  2,
		Idempotency:     "mig-idem-key",
	}
	statev2.InitConfig(&migCfg)
	if err := extMigrate(ctx, c, statev2.MigrateState{
		Metadata: statev2.Metadata{
			ID:     migID,
			Config: migCfg,
		},
		Events:       []json.RawMessage{json.RawMessage(`{"name":"migrated/event"}`)},
		Steps:        map[string]json.RawMessage{"m1": json.RawMessage(`{"ok":1}`)},
		StepInputs:   map[string]json.RawMessage{"mi1": json.RawMessage(`{"in":1}`)},
		Stack:        []string{"m1"},
		PendingSteps: []string{"m2"},
		Defers: map[string]statev2.Defer{
			"md1": {
				FnSlug:         "app-mig-defer",
				HashedID:       "md1",
				ScheduleStatus: enums.DeferStatusAfterRun,
				Input:          json.RawMessage(`{"d":1}`),
			},
		},
	}); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	migLoaded, err := svc.LoadState(ctx, migID)
	if err != nil || string(migLoaded.Steps["m1"]) != `{"ok":1}` {
		t.Fatalf("LoadState after Migrate: %+v err=%v", migLoaded, err)
	}
	if err := svc.Delete(ctx, migID, statev2.WithIsMigration()); err != nil {
		t.Fatalf("Delete(WithIsMigration): %v", err)
	}
	if ok, err := c.RecordExists(ctx, migID.RunID); err != nil || ok {
		t.Fatalf("Exists after migration delete: got (%v, %v), want (false, nil)", ok, err)
	}
}

// TestIdemShardsTwoStepCreateAndRecovery exercises 2-step Create across
// IdemShards[] and RunShards[], phantom-key recovery, async IdemShard tombstone
// delivery on Delete, and RunShard DeletedTombstone defense-in-depth when the
// IdemShard tombstone RPC is blocked.
func TestIdemShardsTwoStepCreateAndRecovery(t *testing.T) {
	const baseMS int64 = 1_750_000_000_000
	sc := newSimTestCluster(t, baseMS, 8, 4)
	ctx := context.Background()
	c := sc.client

	// 1. Normal create -> duplicate returns ErrIdentifierExists with original RunID.
	id1 := makeNowRunID(uint64(baseMS), 10)
	cs1 := makeClusterCreateState(id1, "idem-dup-key")
	st1, err := extCreate(ctx, c, cs1)
	if err != nil {
		t.Fatalf("Create #1: %v", err)
	}
	if st1.Metadata.ID.RunID != id1.RunID {
		t.Fatalf("Create #1 RunID mismatch")
	}

	id1Dup := makeNowRunID(uint64(baseMS+1), 11)
	stDup, err := extCreate(ctx, c, makeClusterCreateState(id1Dup, "idem-dup-key"))
	if !errors.Is(err, statestore.ErrAlreadyExists) {
		t.Fatalf("duplicate Create: got err=%v, want ErrAlreadyExists", err)
	}
	if stDup.Metadata.ID.RunID != id1.RunID {
		t.Fatalf("duplicate Create returned RunID %s, want original %s", stDup.Metadata.ID.RunID, id1.RunID)
	}

	entry, err := extLookupIdem(ctx, c, id1, "idem-dup-key")
	if err != nil || entry == nil || entry.RunID != id1.RunID || entry.IsTombstone {
		t.Fatalf("LookupIdempotency live: got (%+v, %v)", entry, err)
	}

	// 2. Phantom-key recovery: claim exists on IdemShard with NO run on RunShard.
	phantomRunID := makeNowRunID(uint64(baseMS+2), 20)
	acctStr := phantomRunID.Tenant.AccountID.String()
	tbl := sc.coord.Table()
	idemRow, ok := tbl.RouteIdem(acctStr, "idem-phantom-key")
	if !ok {
		t.Fatalf("RouteIdem failed")
	}
	idemStore := sc.nodes[idemRow.Primary].IdemStore(idemRow.ShardID)
	if idemStore == nil {
		t.Fatalf("expected IdemStore on primary %s for shard %d", idemRow.Primary, idemRow.ShardID)
	}
	if _, status, err := idemStore.Claim(ctx, acctStr, "idem-phantom-key", phantomRunID.RunID, 24*time.Hour); err != nil || status != cluster.IdemClaimCreated {
		t.Fatalf("direct IdemStore.Claim: status=%v err=%v", status, err)
	}

	// Client attempts Create with a brand-new RunID and the same key; it must
	// recover the phantom claim and create the run under phantomRunID.RunID.
	callerID := makeNowRunID(uint64(baseMS+3), 21)
	recovered, err := extCreate(ctx, c, makeClusterCreateState(callerID, "idem-phantom-key"))
	if err != nil {
		t.Fatalf("phantom-key recovery Create failed: %v", err)
	}
	if recovered.Metadata.ID.RunID != phantomRunID.RunID {
		t.Fatalf("phantom recovery RunID=%s, want %s", recovered.Metadata.ID.RunID, phantomRunID.RunID)
	}
	if exists, err := c.RecordExists(ctx, phantomRunID.RunID); err != nil || !exists {
		t.Fatalf("recovered phantom run should exist on RunShard: (%v, %v)", exists, err)
	}
	// A subsequent Create with the same key now returns ErrIdentifierExists with phantomRunID.
	callerID2 := makeNowRunID(uint64(baseMS+4), 22)
	dupPhantom, err := extCreate(ctx, c, makeClusterCreateState(callerID2, "idem-phantom-key"))
	if !errors.Is(err, statestore.ErrAlreadyExists) || dupPhantom.Metadata.ID.RunID != phantomRunID.RunID {
		t.Fatalf("post-recovery duplicate Create: got (%s, %v), want (%s, ErrAlreadyExists)",
			dupPhantom.Metadata.ID.RunID, err, phantomRunID.RunID)
	}

	// 3. Delete -> async IdemTombstone propagated to IdemShard -> Create returns ErrTombstoned.
	if err := extSvc(c).Delete(ctx, id1); err != nil {
		t.Fatalf("Delete id1: %v", err)
	}
	idemRow1, _ := tbl.RouteIdem(acctStr, "idem-dup-key")
	idemStore1 := sc.nodes[idemRow1.Primary].IdemStore(idemRow1.ShardID)
	waitUntil(t, 3*time.Second, "idem shard receives async tombstone", func() bool {
		_, st := idemStore1.Lookup(acctStr, "idem-dup-key")
		return st == cluster.IdemClaimTombstone
	})

	idAfterDel := makeNowRunID(uint64(baseMS+5), 30)
	if _, err := extCreate(ctx, c, makeClusterCreateState(idAfterDel, "idem-dup-key")); !errors.Is(err, statestore.ErrTombstoned) {
		t.Fatalf("Create after Delete: got err=%v, want ErrTombstoned", err)
	}

	// 4. Defense-in-depth: block MsgIdemTombstoneReq so IdemShard retains live
	// claim; RunShard DeletedTombstone must still return ErrTombstoned.
	idDef := makeNowRunID(uint64(baseMS+6), 40)
	if _, err := extCreate(ctx, c, makeClusterCreateState(idDef, "idem-defense-key")); err != nil {
		t.Fatalf("Create idDef: %v", err)
	}
	sc.mt.SetDropHook(func(_, _ string, msgID uint8, _ []byte, _ bool) error {
		if msgID == cluster.MsgIdemTombstoneReq {
			return cluster.ErrPeerUnavailable
		}
		return nil
	})
	if err := extSvc(c).Delete(ctx, idDef); err != nil {
		t.Fatalf("Delete idDef: %v", err)
	}

	// Confirm IdemShard still has a live (non-tombstoned) claim.
	idemRowDef, _ := tbl.RouteIdem(acctStr, "idem-defense-key")
	idemStoreDef := sc.nodes[idemRowDef.Primary].IdemStore(idemRowDef.ShardID)
	if gotRunID, st := idemStoreDef.Lookup(acctStr, "idem-defense-key"); st != cluster.IdemClaimExists || gotRunID != idDef.RunID {
		t.Fatalf("expected live claim on blocked IdemShard, got (%s, %v)", gotRunID, st)
	}

	// Create with a fresh RunID and the same key must STILL be rejected with
	// ErrTombstoned by RunShard's 24h DeletedTombstone defense-in-depth.
	idDefRetry := makeNowRunID(uint64(baseMS+7), 41)
	if _, err := extCreate(ctx, c, makeClusterCreateState(idDefRetry, "idem-defense-key")); !errors.Is(err, statestore.ErrTombstoned) {
		t.Fatalf("defense-in-depth Create: got err=%v, want ErrTombstoned", err)
	}
	sc.mt.SetDropHook(nil)
}

// TestCreateClockSkewGuard verifies that RunIDs with timestamps more than 10s
// ahead of RaftLeaderNowMS are rejected with ErrClockSkewTooHigh.
func TestCreateClockSkewGuard(t *testing.T) {
	const baseMS int64 = 1_750_000_000_000
	sc := newSimTestCluster(t, baseMS, 4, 2)
	ctx := context.Background()
	c := sc.client

	// +15s in the future (exceeds MaxAllowedClockSkewMS = 10s), without idem key.
	futureID := makeNowRunID(uint64(baseMS+15_000), 1)
	if _, err := extCreate(ctx, c, makeClusterCreateState(futureID, "")); !errors.Is(err, cluster.ErrClockSkewTooHigh) {
		t.Fatalf("future Create (no idem key): got %v, want ErrClockSkewTooHigh", err)
	}

	// +15s in the future with idem key must also reject with ErrClockSkewTooHigh
	// and must not pollute IdemStore.
	futureID2 := makeNowRunID(uint64(baseMS+15_000), 2)
	if _, err := extCreate(ctx, c, makeClusterCreateState(futureID2, "skew-idem-key")); !errors.Is(err, cluster.ErrClockSkewTooHigh) {
		t.Fatalf("future Create (with idem key): got %v, want ErrClockSkewTooHigh", err)
	}
	if ent, err := extLookupIdem(ctx, c, futureID2, "skew-idem-key"); err != nil || ent != nil {
		t.Fatalf("rejected future Create should not leave claim in IdemShard: got (%+v, %v)", ent, err)
	}

	// +5s in the future is within the 10s skew window and succeeds.
	validID := makeNowRunID(uint64(baseMS+5_000), 3)
	if _, err := extCreate(ctx, c, makeClusterCreateState(validID, "valid-skew-key")); err != nil {
		t.Fatalf("within-skew Create failed: %v", err)
	}
}

// TestAdminDrainAndAddEpoch verifies DrainNode toggles, AddEpoch future
// lead-time enforcement, and epoch-based routing across SimClock jumps.
func TestAdminDrainAndAddEpoch(t *testing.T) {
	const baseMS int64 = 1_750_000_000_000
	sc := newSimTestCluster(t, baseMS, 4, 2)
	ctx := context.Background()
	c := sc.client

	// 1. DrainNode toggle.
	if err := c.DrainNode(ctx, "n3", true); err != nil {
		t.Fatalf("DrainNode(true): %v", err)
	}
	if row, ok := sc.coord.Table().Node("n3"); !ok || !row.Drain {
		t.Fatalf("expected n3 Drain=true, got %+v", row)
	}
	if err := c.DrainNode(ctx, "n3", false); err != nil {
		t.Fatalf("DrainNode(false): %v", err)
	}
	if row, ok := sc.coord.Table().Node("n3"); !ok || row.Drain {
		t.Fatalf("expected n3 Drain=false, got %+v", row)
	}

	// 3. Create an old run in epoch 1.
	oldRunID := makeNowRunID(uint64(baseMS), 50)
	if _, err := extCreate(ctx, c, makeClusterCreateState(oldRunID, "epoch-old-key")); err != nil {
		t.Fatalf("Create oldRunID: %v", err)
	}
	oldShard, oldEpoch, ok := sc.coord.Table().RouteRun(oldRunID.RunID)
	if !ok || oldEpoch.EpochID != 1 {
		t.Fatalf("oldRunID routing mismatch: shard=%d epoch=%d ok=%v", oldShard.ShardID, oldEpoch.EpochID, ok)
	}

	// Add 2 new run shards for epoch 2.
	tblWithNewShards, err := sc.coord.Propose(ctx, cluster.Command{
		Type:      cluster.CmdAddShards,
		Count:     2,
		ShardKind: cluster.ShardKindRun,
	})
	if err != nil {
		t.Fatalf("CmdAddShards: %v", err)
	}
	newShardIDs := tblWithNewShards.RunShardIDs[len(tblWithNewShards.RunShardIDs)-2:]
	waitUntil(t, 5*time.Second, "new shards mounted and open", func() bool {
		sc.clk.Advance(5 * time.Millisecond)
		tbl := sc.coord.Table()
		for _, sid := range newShardIDs {
			sr, ok := tbl.Shard(sid)
			if !ok || sr.Primary == "" || sr.MinCommittedTerm < sr.Term {
				return false
			}
			rep := sc.nodes[sr.Primary].Replica(sid)
			if rep == nil || !rep.IsOpen() {
				return false
			}
			for _, peer := range sr.InSync {
				if peer == sr.Primary {
					continue
				}
				if sc.nodes[peer].Replica(sid) == nil {
					return false
				}
				if r := rep.Replicator(); r == nil || r.PeerAckedLSN(peer) < 1 {
					return false
				}
			}
		}
		return true
	})
	sc.sendAllReports(ctx)

	epoch2Shards := []cluster.WeightedShard{
		{ShardID: newShardIDs[0], Weight: 100},
		{ShardID: newShardIDs[1], Weight: 100},
	}

	// AddEpoch with StartMS < now + 60s must be rejected with ErrClockSkewTooHigh.
	nowEpochMS := sc.clk.NowMS()
	if _, err := c.AddEpoch(ctx, nowEpochMS+30_000, epoch2Shards); !errors.Is(err, cluster.ErrClockSkewTooHigh) {
		t.Fatalf("AddEpoch too soon: got %v, want ErrClockSkewTooHigh", err)
	}

	// AddEpoch with StartMS = now + 60s succeeds.
	epoch2StartMS := nowEpochMS + cluster.MinEpochLeadMS
	updatedTbl, err := c.AddEpoch(ctx, epoch2StartMS, epoch2Shards)
	if err != nil {
		t.Fatalf("AddEpoch(+60s): %v", err)
	}
	if len(updatedTbl.Epochs) != 2 || updatedTbl.Epochs[1].StartMS != epoch2StartMS {
		t.Fatalf("unexpected epochs after AddEpoch: %+v", updatedTbl.Epochs)
	}

	// Advance SimClock past epoch2StartMS and renew node reports so leases &
	// RaftLeaderNowMS reflect the new time.
	sc.clk.Advance(65 * time.Second)
	sc.sendAllReports(ctx)

	newRunID := makeNowRunID(uint64(sc.clk.NowMS()), 60)
	if _, err := extCreate(ctx, c, makeClusterCreateState(newRunID, "epoch-new-key")); err != nil {
		t.Fatalf("Create newRunID in epoch 2: %v", err)
	}
	newShard, newEpoch, ok := c.Table().RouteRun(newRunID.RunID)
	if !ok || newEpoch.EpochID != 2 || !slices.Contains(newShardIDs, newShard.ShardID) {
		t.Fatalf("newRunID should route to epoch 2 new shards %v, got shard=%d epoch=%d", newShardIDs, newShard.ShardID, newEpoch.EpochID)
	}

	// Verify oldRunID still routes to epoch 1 and remains readable.
	if gotShard, gotEp, ok := c.Table().RouteRun(oldRunID.RunID); !ok || gotEp.EpochID != 1 || gotShard.ShardID != oldShard.ShardID {
		t.Fatalf("oldRunID routing changed unexpectedly: shard=%d epoch=%d", gotShard.ShardID, gotEp.EpochID)
	}
	if ok, err := c.RecordExists(ctx, oldRunID.RunID); err != nil || !ok {
		t.Fatalf("oldRunID should remain readable after epoch 2 activation: (%v, %v)", ok, err)
	}
	if ok, err := c.RecordExists(ctx, newRunID.RunID); err != nil || !ok {
		t.Fatalf("newRunID should exist on epoch 2 shard: (%v, %v)", ok, err)
	}
}

// TestTCPAdminTransferPrimaryAndMoveShard verifies zero-RF-dip planned primary
// transfer with concurrent transparent client retries AND RF+1 replica move
// over a real 3-node loopback TCP cluster.
func TestTCPAdminTransferPrimaryAndMoveShard(t *testing.T) {
	tc := newTCPTestCluster(t, 4, 2)
	ctx := context.Background()
	c := tc.client

	nowMS := uint64(time.Now().UnixMilli())

	// Seed runs across all shards so every run shard has real data.
	runsByShard := make(map[uint32][]statev2.ID)
	tbl := tc.coord.Table()
	for i := range 24 {
		id := makeNowRunID(nowMS+uint64(i), byte(i+1))
		if _, err := extCreate(ctx, c, makeClusterCreateState(id, fmt.Sprintf("admin-seed-%d", i))); err != nil {
			t.Fatalf("seed Create %d: %v", i, err)
		}
		if _, err := extSvc(c).SaveStep(ctx, id, "s1", []byte(fmt.Sprintf(`{"idx":%d}`, i))); err != nil {
			t.Fatalf("seed SaveStep %d: %v", i, err)
		}
		sr, _, _ := tbl.RouteRun(id.RunID)
		runsByShard[sr.ShardID] = append(runsByShard[sr.ShardID], id)
	}

	// Pick a run shard that has seeded runs.
	var targetShard uint32
	for _, sid := range tbl.RunShardIDs {
		if len(runsByShard[sid]) > 0 {
			targetShard = sid
			break
		}
	}
	if targetShard == 0 {
		t.Fatalf("no populated run shard found")
	}

	origRow, _ := tc.coord.Table().Shard(targetShard)
	var followerID string
	for _, r := range origRow.InSync {
		if r != origRow.Primary {
			followerID = r
			break
		}
	}
	var thirdNodeID string
	for _, nid := range tc.nodeOrder {
		if !slices.Contains(origRow.Replicas, nid) {
			thirdNodeID = nid
			break
		}
	}
	if followerID == "" || thirdNodeID == "" {
		t.Fatalf("unexpected shard placement: %+v", origRow)
	}

	// Watch every committed Table version during TransferPrimary and MoveShard
	// to prove InSync NEVER dips below RF=2 and RF+1 (3 replicas) occurs during move.
	watchCtx, cancelWatch := context.WithCancel(ctx)
	var (
		minInSyncObserved atomic.Int32
		maxReplObserved   atomic.Int32
		watchDone         = make(chan struct{})
	)
	minInSyncObserved.Store(int32(len(origRow.InSync)))
	maxReplObserved.Store(int32(len(origRow.Replicas)))
	go func() {
		defer close(watchDone)
		ver := tc.coord.Table().Version
		for {
			next, err := tc.coord.Watch(watchCtx, ver)
			if err != nil || next == nil {
				return
			}
			ver = next.Version
			if sr, ok := next.Shard(targetShard); ok {
				for {
					cur := minInSyncObserved.Load()
					if int32(len(sr.InSync)) >= cur || minInSyncObserved.CompareAndSwap(cur, int32(len(sr.InSync))) {
						break
					}
				}
				for {
					cur := maxReplObserved.Load()
					if int32(len(sr.Replicas)) <= cur || maxReplObserved.CompareAndSwap(cur, int32(len(sr.Replicas))) {
						break
					}
				}
			}
		}
	}()

	// 1. TransferPrimary with concurrent client reads & writes: client must see ZERO errors.
	targetRun := runsByShard[targetShard][0]
	var (
		clientErrMu sync.Mutex
		clientErrs  []error
		stopTraffic = make(chan struct{})
		trafficWG   sync.WaitGroup
	)
	trafficWG.Add(1)
	go func() {
		defer trafficWG.Done()
		stepNum := 0
		for {
			select {
			case <-stopTraffic:
				return
			default:
			}
			stepNum++
			if _, err := extSvc(c).LoadMetadata(ctx, targetRun); err != nil {
				clientErrMu.Lock()
				clientErrs = append(clientErrs, fmt.Errorf("LoadMetadata #%d: %w", stepNum, err))
				clientErrMu.Unlock()
			}
			if _, err := c.AppendItem(ctx, statestore.AppendItemReq{ID: targetRun.RunID, ItemID: fmt.Sprintf("transfer-step-%d", stepNum), Data: []byte(`{"ok":true}`)}); err != nil && !errors.Is(err, statestore.ErrIdempotentItem) {
				clientErrMu.Lock()
				clientErrs = append(clientErrs, fmt.Errorf("SaveStep #%d: %w", stepNum, err))
				clientErrMu.Unlock()
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()

	if err := c.TransferPrimary(ctx, targetShard, followerID); err != nil {
		close(stopTraffic)
		trafficWG.Wait()
		cancelWatch()
		<-watchDone
		t.Fatalf("TransferPrimary(%d -> %s): %v", targetShard, followerID, err)
	}

	// Let traffic hit the new primary for a moment before stopping.
	time.Sleep(40 * time.Millisecond)
	close(stopTraffic)
	trafficWG.Wait()

	clientErrMu.Lock()
	errsCopy := slices.Clone(clientErrs)
	clientErrMu.Unlock()
	if len(errsCopy) > 0 {
		cancelWatch()
		<-watchDone
		t.Fatalf("expected zero client-visible errors during TransferPrimary, got %d (first: %v)", len(errsCopy), errsCopy[0])
	}

	afterTransfer, _ := tc.coord.Table().Shard(targetShard)
	if afterTransfer.Primary != followerID {
		cancelWatch()
		<-watchDone
		t.Fatalf("expected primary=%s after TransferPrimary, got %s", followerID, afterTransfer.Primary)
	}
	if len(afterTransfer.InSync) != 2 {
		cancelWatch()
		<-watchDone
		t.Fatalf("expected InSync len=2 (zero RF dip) after TransferPrimary, got %v", afterTransfer.InSync)
	}

	// 2. MoveShard (RF+1 move): move current primary (followerID) onto thirdNodeID.
	moveCtx, moveCancel := context.WithTimeout(ctx, 10*time.Second)
	defer moveCancel()
	if err := c.MoveShard(moveCtx, targetShard, followerID, thirdNodeID); err != nil {
		cancelWatch()
		<-watchDone
		t.Fatalf("MoveShard(%d: %s -> %s): %v", targetShard, followerID, thirdNodeID, err)
	}

	cancelWatch()
	<-watchDone

	if minInSyncObserved.Load() < 2 {
		t.Fatalf("RF dipped below 2 during TransferPrimary/MoveShard: min InSync=%d", minInSyncObserved.Load())
	}
	if maxReplObserved.Load() < 3 {
		t.Fatalf("expected temporary RF+1 (3 replicas) during MoveShard, max Replicas=%d", maxReplObserved.Load())
	}

	afterMove, _ := tc.coord.Table().Shard(targetShard)
	if afterMove.Primary != thirdNodeID {
		t.Fatalf("expected primary=%s after MoveShard, got %s", thirdNodeID, afterMove.Primary)
	}
	if slices.Contains(afterMove.Replicas, followerID) || !slices.Contains(afterMove.Replicas, thirdNodeID) || len(afterMove.Replicas) != 2 {
		t.Fatalf("unexpected replicas after MoveShard: %v", afterMove.Replicas)
	}
	if len(afterMove.InSync) != 2 || !slices.Contains(afterMove.InSync, thirdNodeID) {
		t.Fatalf("unexpected InSync after MoveShard: %v", afterMove.InSync)
	}

	// Wait until old replica is unmounted on followerID.
	waitUntil(t, 3*time.Second, "removed replica unmounted", func() bool {
		return tc.nodes[followerID].Replica(targetShard) == nil
	})

	// Verify EVERY run seeded on targetShard is readable after the move!
	for _, rid := range runsByShard[targetShard] {
		st, err := extSvc(c).LoadState(ctx, rid)
		if err != nil {
			t.Fatalf("LoadState(%s) after MoveShard: %v", rid.RunID, err)
		}
		if _, ok := st.Steps["s1"]; !ok {
			t.Fatalf("step s1 missing on run %s after MoveShard", rid.RunID)
		}
	}
}

// TestClientCodecRoundTrip verifies structured wire error parity and
// coordinator/admin codec round-trips.
func TestClientCodecRoundTrip(t *testing.T) {
	sentinels := []error{
		statestore.ErrNotFound,
		statestore.ErrAlreadyExists,
		statestore.ErrTombstoned,
		statestore.ErrDuplicateItem,
		statestore.ErrIdempotentItem,
		statestore.ErrLimitExceeded,
		statestore.ErrAggregateExceeded,
		statestore.ErrSubRecordNotFound,
		statestore.ErrMailboxClosed,
		statestore.ErrInvalidArg,
		engine.ErrEngineClosed,
		engine.ErrFenced,
		engine.ErrIdemFull,
		engine.ErrClaimFull,
		cluster.ErrClockSkewTooHigh,
		cluster.ErrEpochMismatch,
		cluster.ErrInvalidCommand,
	}
	for _, want := range sentinels {
		b := cluster.EncodeErrorResp(want)
		got := cluster.DecodeErrorResp(b)
		if !errors.Is(got, want) {
			t.Fatalf("WireError round-trip for %v failed: got %v", want, got)
		}
	}

	// Typed routing errors preserve fields and errors.Is.
	npe := &cluster.NotPrimaryError{
		ShardID:      7,
		PrimaryNode:  "n2",
		PrimaryAddr:  "127.0.0.1:9002",
		Epoch:        4,
		Term:         3,
		TableVersion: 12,
		Reason:       "not open",
	}
	gotNPE := cluster.DecodeErrorResp(cluster.EncodeErrorResp(npe))
	var decodedNPE *cluster.NotPrimaryError
	if !errors.As(gotNPE, &decodedNPE) || !errors.Is(gotNPE, cluster.ErrNotPrimary) {
		t.Fatalf("NotPrimaryError round-trip failed: %v", gotNPE)
	}
	if decodedNPE.PrimaryAddr != npe.PrimaryAddr || decodedNPE.ShardID != npe.ShardID || decodedNPE.TableVersion != npe.TableVersion {
		t.Fatalf("NotPrimaryError fields mismatch: got %+v want %+v", decodedNPE, npe)
	}

	wse := &cluster.WrongShardError{
		ShardID:         3,
		ExpectedShardID: 5,
		TableVersion:    9,
		Reason:          "moved",
	}
	gotWSE := cluster.DecodeErrorResp(cluster.EncodeErrorResp(wse))
	var decodedWSE *cluster.WrongShardError
	if !errors.As(gotWSE, &decodedWSE) || !errors.Is(gotWSE, cluster.ErrWrongShard) {
		t.Fatalf("WrongShardError round-trip failed: %v", gotWSE)
	}
	if decodedWSE.ExpectedShardID != 5 || decodedWSE.TableVersion != 9 {
		t.Fatalf("WrongShardError fields mismatch: got %+v", decodedWSE)
	}

	nle := &cluster.NotLeaderError{LeaderAddr: "127.0.0.1:9001", Reason: "follower"}
	gotNLE := cluster.DecodeErrorResp(cluster.EncodeErrorResp(nle))
	var decodedNLE *cluster.NotLeaderError
	if !errors.As(gotNLE, &decodedNLE) || !errors.Is(gotNLE, cluster.ErrNotLeader) || decodedNLE.LeaderAddr != "127.0.0.1:9001" {
		t.Fatalf("NotLeaderError round-trip failed: %v", gotNLE)
	}

	// Coordinator GetTable / Propose / Report codecs.
	tbl := cluster.NewTable()
	tbl, err := tbl.Apply(cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "127.0.0.1:1", BootID: "b1"},
			{ID: "n2", Addr: "127.0.0.1:2", BootID: "b2"},
		},
		RF:            2,
		NumRunShards:  2,
		NumIdemShards: 1,
	})
	if err != nil {
		t.Fatalf("table init: %v", err)
	}
	gtBytes, err := cluster.EncodeGetTableResp(tbl, "127.0.0.1:1", nil)
	if err != nil {
		t.Fatalf("EncodeGetTableResp: %v", err)
	}
	gtTbl, gtLeader, err := cluster.DecodeGetTableResp(gtBytes)
	if err != nil || gtLeader != "127.0.0.1:1" || gtTbl.Version != tbl.Version || len(gtTbl.Shards) != len(tbl.Shards) {
		t.Fatalf("DecodeGetTableResp mismatch: tbl=%+v leader=%q err=%v", gtTbl, gtLeader, err)
	}

	rep := cluster.NodeReport{
		NodeID:            "n1",
		BootID:            "b1",
		KnownTableVersion: 1,
		Shards:            map[uint32]cluster.ShardReport{1: {ShardID: 1, DurableLSN: 42}},
	}
	repReqBytes, err := cluster.EncodeReportReq(rep)
	if err != nil {
		t.Fatalf("EncodeReportReq: %v", err)
	}
	gotRep, err := cluster.DecodeReportReq(repReqBytes)
	if err != nil || gotRep.Shards[1].DurableLSN != 42 {
		t.Fatalf("DecodeReportReq mismatch: %+v err=%v", gotRep, err)
	}

	// UpdateStack codec.
	usReq := cluster.UpdateStackReq{
		Header: cluster.ClientHeader{ShardID: 2, Epoch: 1, TableVersion: 3},
		ID:     makeNowRunID(1_750_000_000_000, 7).RunID,
		Stack:  []string{"a", "b"},
	}
	gotUS, err := cluster.DecodeUpdateStackReq(cluster.EncodeUpdateStackReq(usReq))
	if err != nil || !slices.Equal(gotUS.Stack, usReq.Stack) || gotUS.ID != usReq.ID {
		t.Fatalf("UpdateStackReq round-trip mismatch: %+v err=%v", gotUS, err)
	}
}

func TestFinalizationClaimReleaseSurvivesTransferPrimary(t *testing.T) {
	ctx := context.Background()
	tc := newTCPTestCluster(t, 1, 1)
	c := tc.client

	nowMS := uint64(time.Now().UnixMilli())
	id := makeNowRunID(nowMS, 71)
	cfg := statev2.Config{
		Idempotency: "claim-failover-key",
		StartedAt:   time.Unix(int64(nowMS/1000), 0).UTC(),
		EventIDs:    []ulid.ULID{id.RunID},
	}
	statev2.InitConfig(&cfg)
	if _, err := extCreate(ctx, c, statev2.CreateState{
		Metadata: statev2.Metadata{ID: id, Config: cfg},
		Events:   []json.RawMessage{json.RawMessage(`{"name":"claim/test"}`)},
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	md, err := extSvc(c).LoadMetadata(ctx, id)
	if err != nil {
		t.Fatalf("LoadMetadata: %v", err)
	}

	// Acquire finalization claim on initial primary.
	claim1, err := extClaim(ctx, c, md)
	if err != nil || !claim1.Claimed() {
		t.Fatalf("ClaimFinalization 1: claimed=%v err=%v", claim1.Claimed(), err)
	}

	// Competing acquire must see Claimed == false.
	claimDup, err := extClaim(ctx, c, md)
	if err != nil || claimDup.Claimed() {
		t.Fatalf("ClaimFinalization dup: claimed=%v err=%v", claimDup.Claimed(), err)
	}

	// Planned TransferPrimary to the follower node.
	sr, _ := tc.coord.Table().Shard(1)
	target := sr.Replicas[1]
	if target == sr.Primary {
		target = sr.Replicas[0]
	}
	if err := c.TransferPrimary(ctx, 1, target); err != nil {
		t.Fatalf("TransferPrimary: %v", err)
	}

	// Claim must still be held on the new primary.
	claimAfterTransfer, err := extClaim(ctx, c, md)
	if err != nil || claimAfterTransfer.Claimed() {
		t.Fatalf("ClaimFinalization after transfer should still be held: claimed=%v err=%v", claimAfterTransfer.Claimed(), err)
	}

	// Releasing the original claim handle routes to the new primary using the
	// durable WAL-replicated token and succeeds cleanly!
	if err := claim1.Release(ctx); err != nil {
		t.Fatalf("claim1.Release after TransferPrimary: %v", err)
	}

	// A new finalization claim must now succeed on the new primary.
	claim2, err := extClaim(ctx, c, md)
	if err != nil || !claim2.Claimed() {
		t.Fatalf("ClaimFinalization after Release on new primary: claimed=%v err=%v", claim2.Claimed(), err)
	}
	if err := claim2.Release(ctx); err != nil {
		t.Fatalf("claim2.Release: %v", err)
	}

	// Verify Delete propagates the original RunID to the IdemShard tombstone so
	// recreating the same idempotency key returns ErrIdentifierTombstone with
	// the original deleted RunID.
	if err := extSvc(c).Delete(ctx, id); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	waitUntil(t, 3*time.Second, "idem tombstone propagated with original RunID", func() bool {
		ent, err := extLookupIdem(ctx, c, statev2.ID{Tenant: id.Tenant}, "claim-failover-key")
		return err == nil && ent != nil && ent.IsTombstone && ent.RunID == id.RunID
	})
	dupID := makeNowRunID(nowMS+1, 72)
	dupCfg := statev2.Config{
		Idempotency: "claim-failover-key",
		StartedAt:   time.Unix(int64(nowMS/1000), 0).UTC(),
		EventIDs:    []ulid.ULID{dupID.RunID},
	}
	statev2.InitConfig(&dupCfg)
	tombState, err := extCreate(ctx, c, statev2.CreateState{
		Metadata: statev2.Metadata{ID: dupID, Config: dupCfg},
		Events:   []json.RawMessage{json.RawMessage(`{"name":"claim/dup"}`)},
	})
	if !errors.Is(err, statestore.ErrTombstoned) {
		t.Fatalf("recreate tombstoned key err=%v, want ErrTombstoned", err)
	}
	if tombState.Metadata.ID.RunID != id.RunID {
		t.Fatalf("tombstone state RunID=%s, want original deleted RunID=%s", tombState.Metadata.ID.RunID, id.RunID)
	}
}

func TestSaveStepMetadataSizeDeltaAndOversizedResponseBulkFallback(t *testing.T) {
	ctx := context.Background()
	tc := newTCPTestCluster(t, 1, 0)
	c := tc.client

	nowMS := uint64(time.Now().UnixMilli())
	id := makeNowRunID(nowMS, 73)
	cfg := statev2.Config{
		Idempotency: "delta-and-bulk-key",
		StartedAt:   time.Unix(int64(nowMS/1000), 0).UTC(),
		EventIDs:    []ulid.ULID{id.RunID},
	}
	statev2.InitConfig(&cfg)
	if _, err := extCreate(ctx, c, statev2.CreateState{
		Metadata: statev2.Metadata{ID: id, Config: cfg},
		Events:   []json.RawMessage{json.RawMessage(`{"name":"delta/test"}`)},
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	mdBefore, err := extSvc(c).LoadMetadata(ctx, id)
	if err != nil {
		t.Fatalf("LoadMetadata before: %v", err)
	}

	const delta = 1234
	if _, err := c.AppendItem(ctx, statestore.AppendItemReq{ID: id.RunID, ItemID: "step-delta", Data: []byte(`{"ok":true}`), MetaSizeDelta: delta}); err != nil {
		t.Fatalf("SaveStep with MetadataSizeDelta: %v", err)
	}

	mdAfter, err := extSvc(c).LoadMetadata(ctx, id)
	if err != nil {
		t.Fatalf("LoadMetadata after: %v", err)
	}
	if mdAfter.Metrics.MetadataSize != mdBefore.Metrics.MetadataSize+delta {
		t.Fatalf("MetadataSize = %d, want %d (before=%d + delta=%d)",
			mdAfter.Metrics.MetadataSize, mdBefore.Metrics.MetadataSize+delta, mdBefore.Metrics.MetadataSize, delta)
	}

	// Oversized response (>256 KiB) on a Control-lane RPC (LoadMetadata) over
	// real TCP transport must transparently fall back once to CallBulk!
	bigID := makeNowRunID(nowMS+1, 74)
	bigCfg := statev2.Config{
		Idempotency: "oversized-meta-key",
		StartedAt:   time.Unix(int64(nowMS/1000), 0).UTC(),
		EventIDs:    []ulid.ULID{bigID.RunID},
		Context: map[string]any{
			"blob": strings.Repeat("Z", 300<<10), // > 256 KiB MaxSmallFrameBytes
		},
	}
	statev2.InitConfig(&bigCfg)
	if _, err := extCreate(ctx, c, statev2.CreateState{
		Metadata: statev2.Metadata{ID: bigID, Config: bigCfg},
		Events:   []json.RawMessage{json.RawMessage(`{"name":"oversized/meta"}`)},
	}); err != nil {
		t.Fatalf("Create (>256 KiB metadata): %v", err)
	}
	gotMD, err := extSvc(c).LoadMetadata(ctx, bigID)
	if err != nil {
		t.Fatalf("LoadMetadata (>256 KiB bulk fallback): %v", err)
	}
	if gotBlob, ok := gotMD.Config.Context["blob"].(string); !ok || len(gotBlob) != 300<<10 {
		t.Fatalf("LoadMetadata oversized blob mismatch: ok=%v len=%d", ok, len(gotBlob))
	}
}

type mockRefreshingCoord struct {
	cluster.Coordinator
	refreshFn func(ctx context.Context) (*cluster.Table, error)
	tableFn   func() *cluster.Table
}

func (m *mockRefreshingCoord) RefreshTable(ctx context.Context) (*cluster.Table, error) {
	return m.refreshFn(ctx)
}

func (m *mockRefreshingCoord) Table() *cluster.Table {
	if m.tableFn != nil {
		return m.tableFn()
	}
	return m.Coordinator.Table()
}

func TestClientRefreshTableUsesRemoteCoordinator(t *testing.T) {
	ctx := context.Background()
	tc := newTCPTestCluster(t, 1, 0)

	// Construct a fresh RemoteCoordinator (starts with empty Version 0 table)
	// and pass it to a standalone Client without calling rc.RefreshTable first.
	n1Row, ok := tc.coord.Table().Node("n1")
	if !ok {
		t.Fatal("missing n1 in coordinator table")
	}
	seedAddr := n1Row.Addr
	rc, err := cluster.NewRemoteCoordinator(cluster.RemoteCoordinatorConfig{
		Transport: tc.clientTr,
		Seeds:     []string{seedAddr},
	})
	if err != nil {
		t.Fatalf("NewRemoteCoordinator: %v", err)
	}
	defer func() { _ = rc.Close() }()

	if rc.Table().Version != 0 {
		t.Fatalf("fresh RemoteCoordinator version = %d, want 0", rc.Table().Version)
	}

	cli, err := cluster.NewClient(cluster.ClientConfig{
		Transport:   tc.clientTr,
		Coordinator: rc,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	// Client.RefreshTable must invoke RemoteCoordinator.RefreshTable instead of
	// staying pinned at the initial Version 0 table.
	tbl, err := cli.RefreshTable(ctx)
	if err != nil {
		t.Fatalf("Client.RefreshTable: %v", err)
	}
	if tbl == nil || tbl.Version == 0 || len(tbl.Shards) == 0 {
		t.Fatalf("Client.RefreshTable returned stale/empty table: %+v", tbl)
	}
	if rc.Table().Version != tbl.Version {
		t.Fatalf("RemoteCoordinator table version = %d, want %d", rc.Table().Version, tbl.Version)
	}

	// Verify a normal Client operation also succeeds using the refreshed table.
	id := makeNowRunID(uint64(time.Now().UnixMilli()), 81)
	if _, err := extCreate(ctx, cli, makeClusterCreateState(id, "remote-coord-refresh")); err != nil {
		t.Fatalf("Create via RemoteCoordinator-backed client: %v", err)
	}

	// Verify fallback behavior when RefreshTable fails:
	// 1. With no populated cached table -> returns refresh error.
	// 2. With a populated cached table -> falls back to cached table.
	wantErr := errors.New("seed unreachable")
	emptyMock := &mockRefreshingCoord{
		Coordinator: tc.coord,
		refreshFn:   func(context.Context) (*cluster.Table, error) { return nil, wantErr },
		tableFn:     func() *cluster.Table { return cluster.NewTable() },
	}
	cliErr, err := cluster.NewClient(cluster.ClientConfig{
		Transport:   tc.clientTr,
		Coordinator: emptyMock,
	})
	if err != nil {
		t.Fatalf("NewClient(emptyMock): %v", err)
	}
	if _, err := cliErr.RefreshTable(ctx); !errors.Is(err, wantErr) {
		t.Fatalf("RefreshTable(empty cached + refresh err) = %v, want %v", err, wantErr)
	}

	cachedMock := &mockRefreshingCoord{
		Coordinator: tc.coord,
		refreshFn:   func(context.Context) (*cluster.Table, error) { return nil, wantErr },
		tableFn:     func() *cluster.Table { return tbl },
	}
	cliCached, err := cluster.NewClient(cluster.ClientConfig{
		Transport:   tc.clientTr,
		Coordinator: cachedMock,
	})
	if err != nil {
		t.Fatalf("NewClient(cachedMock): %v", err)
	}
	gotCached, err := cliCached.RefreshTable(ctx)
	if err != nil {
		t.Fatalf("RefreshTable(populated cached + refresh err) unexpected err: %v", err)
	}
	if gotCached == nil || gotCached.Version != tbl.Version {
		t.Fatalf("RefreshTable fallback version = %v, want %d", gotCached, tbl.Version)
	}
}

func TestClientCreateLargeResponseUsesBulkLane(t *testing.T) {
	ctx := context.Background()

	t.Run("fresh create with large steps expanding response past MaxSmallFrameBytes", func(t *testing.T) {
		tc := newTCPTestCluster(t, 1, 1)
		c := tc.client
		nowMS := uint64(time.Now().UnixMilli())

		// Fresh Create with ~150 KiB of Steps whose IDs are duplicated into
		// Metadata.Stack in CreateRunResp, pushing the encoded response above
		// MaxSmallFrameBytes (256 KiB) while the request stays under 224 KiB.
		// Proactive bulk routing (> MaxSmallFrameBytes/2) must handle this cleanly
		// over real tcp.Transport without hitting ErrFrameTooLarge post-commit.
		idSteps := makeNowRunID(nowMS, 85)
		steps := make([]state.MemoizedStep, 0, 150)
		for i := range 150 {
			stepID := fmt.Sprintf("step-%03d-%s", i, strings.Repeat("k", 960))
			steps = append(steps, state.MemoizedStep{
				ID:   stepID,
				Data: json.RawMessage(`"ok"`),
			})
		}
		csSteps := makeClusterCreateState(idSteps, "large-steps-create")
		csSteps.Steps = steps
		stSteps, err := extCreate(ctx, c, csSteps)
		if err != nil {
			t.Fatalf("Create with ~150 KiB steps (response >256 KiB): %v", err)
		}
		if len(stSteps.Steps) != len(steps) || len(stSteps.Metadata.Stack) != len(steps) {
			t.Fatalf("Create returned steps=%d stack=%d, want %d", len(stSteps.Steps), len(stSteps.Metadata.Stack), len(steps))
		}
	})

	t.Run("duplicate create against existing run with >256 KiB metadata", func(t *testing.T) {
		tc := newTCPTestCluster(t, 1, 1)
		c := tc.client
		nowMS := uint64(time.Now().UnixMilli())

		// (a) Via IdemShard collision (IdemClaimExists routes directly over CallBulk).
		// (b) Via direct RunID collision without IdemKey (control-lane response hits
		//     ErrFrameTooLarge and falls back once to CallBulk).
		origID := makeNowRunID(nowMS+1, 86)
		bigCfg := statev2.Config{
			Idempotency: "huge-meta-dup-key",
			StartedAt:   time.Unix(int64(nowMS/1000), 0).UTC(),
			EventIDs:    []ulid.ULID{origID.RunID},
			Context: map[string]any{
				"blob": strings.Repeat("M", 300<<10),
			},
		}
		statev2.InitConfig(&bigCfg)
		if _, err := extCreate(ctx, c, statev2.CreateState{
			Metadata: statev2.Metadata{ID: origID, Config: bigCfg},
			Events:   []json.RawMessage{json.RawMessage(`{"name":"huge/meta"}`)},
		}); err != nil {
			t.Fatalf("Create initial huge-metadata run: %v", err)
		}

		// (a) Small duplicate Create using the same Idempotency key.
		dupIdemID := makeNowRunID(nowMS+2, 87)
		stDupIdem, err := extCreate(ctx, c, makeClusterCreateState(dupIdemID, "huge-meta-dup-key"))
		if !errors.Is(err, statestore.ErrAlreadyExists) {
			t.Fatalf("duplicate Create (idem collision on >300 KiB metadata) err = %v, want ErrAlreadyExists", err)
		}
		if stDupIdem.Metadata.ID.RunID != origID.RunID {
			t.Fatalf("duplicate Create (idem) RunID = %s, want %s", stDupIdem.Metadata.ID.RunID, origID.RunID)
		}

		// (b) Small duplicate Create targeting origID directly without Idempotency key.
		directDupCfg := statev2.Config{
			StartedAt: time.Unix(int64(nowMS/1000), 0).UTC(),
			EventIDs:  []ulid.ULID{origID.RunID},
		}
		statev2.InitConfig(&directDupCfg)
		stDupDirect, err := extCreate(ctx, c, statev2.CreateState{
			Metadata: statev2.Metadata{ID: origID, Config: directDupCfg},
			Events:   []json.RawMessage{json.RawMessage(`{"name":"direct/dup"}`)},
		})
		if !errors.Is(err, statestore.ErrAlreadyExists) {
			t.Fatalf("duplicate Create (direct RunID collision on >300 KiB metadata) err = %v, want ErrAlreadyExists", err)
		}
		if gotBlob, ok := stDupDirect.Metadata.Config.Context["blob"].(string); !ok || len(gotBlob) != 300<<10 {
			t.Fatalf("duplicate Create (direct) metadata blob mismatch: ok=%v len=%d", ok, len(gotBlob))
		}
	})
}
