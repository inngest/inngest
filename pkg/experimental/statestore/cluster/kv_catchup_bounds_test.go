package cluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

type mockBoundShardStore struct {
	mu sync.Mutex

	shardID uint32
	term    uint64
	fenced  bool

	walTerm    uint64
	walDur     uint64
	walStaged  uint64
	walHash    uint64
	appliedLSN uint64
	commLSN    uint64

	needsCatchup bool
	unhealthyErr error

	flushPendingFn func(ctx context.Context) error

	// Pinned snapshot support.
	nextPinID     uint64
	pinData       map[uint64]map[string][]byte
	nextPinFiles  func(pinID uint64, minSnapLSN uint64) (uint64, map[string][]byte)
	wipeCount     atomic.Int32
	resetCount    atomic.Int32
	appliedRecs   []wal.Record
	applyCalls    int
	lastCommitArg uint64
}

var (
	_ shardStore               = (*mockBoundShardStore)(nil)
	_ FileSnapshotStore        = (*mockBoundShardStore)(nil)
	_ contextFlushPendingStore = (*mockBoundShardStore)(nil)
	_ healthCheckStore         = (*mockBoundShardStore)(nil)
)

func newMockBoundShardStore(shardID uint32) *mockBoundShardStore {
	return &mockBoundShardStore{
		shardID: shardID,
		pinData: make(map[uint64]map[string][]byte),
	}
}

func (m *mockBoundShardStore) EnableCommitTracking(bool)                   {}
func (m *mockBoundShardStore) SetReadCommitWaiter(engine.ReadCommitWaiter) {}
func (m *mockBoundShardStore) SetReplicationHook(engine.ReplicationHook)   {}
func (m *mockBoundShardStore) FlushWAL() error                             { return nil }
func (m *mockBoundShardStore) RebuildFromWAL(uint64) error                 { return nil }

func (m *mockBoundShardStore) WALState() (uint64, uint64, uint64, uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.walTerm, m.walDur, m.walStaged, m.walHash
}

func (m *mockBoundShardStore) AppliedLSN() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.appliedLSN
}

func (m *mockBoundShardStore) CommittedLSN() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.commLSN
}

func (m *mockBoundShardStore) SetCommittedLSN(lsn uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if lsn > m.commLSN {
		m.commLSN = lsn
	}
}

func (m *mockBoundShardStore) SetTerm(term uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.term = term
}

func (m *mockBoundShardStore) Term() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.term
}

func (m *mockBoundShardStore) IsFenced() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.fenced
}

func (m *mockBoundShardStore) Fence() (uint64, uint64, uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.fenced = true
	return m.walTerm, m.walDur, m.walHash, nil
}

func (m *mockBoundShardStore) Unfence(newTerm uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.term = newTerm
	m.fenced = false
}

func (m *mockBoundShardStore) UnfenceFollower(newTerm uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.term = newTerm
	m.fenced = false
}

func (m *mockBoundShardStore) AppendTermBarrier(term uint64) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.term = term
	m.walTerm = term
	m.walDur++
	m.walStaged = m.walDur
	m.walHash = wal.NextPrefixHash(m.walHash, term, m.walDur, wal.RecTermBarrier, nil)
	return m.walDur, nil
}

func (m *mockBoundShardStore) TruncateWAL(targetTerm, targetLSN, targetHash uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.walTerm = targetTerm
	m.walDur = targetLSN
	m.walStaged = targetLSN
	m.walHash = targetHash
	if m.appliedLSN > targetLSN {
		m.appliedLSN = targetLSN
	}
	if m.commLSN > targetLSN {
		m.commLSN = targetLSN
	}
	return nil
}

func (m *mockBoundShardStore) TruncateUnappliedSuffix(anchorLSN, anchorTerm, anchorHash uint64) error {
	return m.TruncateWAL(anchorTerm, anchorLSN, anchorHash)
}

func (m *mockBoundShardStore) ApplyReplicated(recs []wal.Record) error {
	return m.ApplyReplicatedWithCommit(recs, ^uint64(0))
}

func (m *mockBoundShardStore) ApplyReplicatedWithCommit(recs []wal.Record, leaderCommittedLSN uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.applyCalls++
	m.lastCommitArg = leaderCommittedLSN
	for _, rec := range recs {
		m.appliedRecs = append(m.appliedRecs, cloneWALRecord(rec))
		if rec.LSN > m.walDur {
			m.walDur = rec.LSN
			m.walStaged = rec.LSN
			m.walTerm = rec.Term
			m.walHash = rec.PrefixHash
		}
	}
	commitTarget := min(leaderCommittedLSN, m.walDur)
	if commitTarget > m.commLSN {
		m.commLSN = commitTarget
	}
	if commitTarget > m.appliedLSN {
		m.appliedLSN = commitTarget
	}
	return nil
}

func (m *mockBoundShardStore) FlushPendingReplicated() error {
	return m.FlushPendingReplicatedContext(context.Background())
}

func (m *mockBoundShardStore) FlushPendingReplicatedContext(ctx context.Context) error {
	m.mu.Lock()
	fn := m.flushPendingFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx)
	}
	return nil
}

func (m *mockBoundShardStore) UnhealthyError() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.unhealthyErr
}

func (m *mockBoundShardStore) setUnhealthy(err error) {
	m.mu.Lock()
	m.unhealthyErr = err
	m.mu.Unlock()
}

func (m *mockBoundShardStore) SnapshotEngineTag() string { return "mock-kv/1" }

func (m *mockBoundShardStore) NeedsCatchup() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.needsCatchup
}

func (m *mockBoundShardStore) FlushForSnapshot(context.Context, uint64, int64) error { return nil }

func (m *mockBoundShardStore) PinSnapshotWithHandle(minSnapLSN uint64) (uint64, uint64, []SnapshotFile, func(), error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextPinID++
	pinID := m.nextPinID
	actualLSN := minSnapLSN
	var fileMap map[string][]byte
	if m.nextPinFiles != nil {
		actualLSN, fileMap = m.nextPinFiles(pinID, minSnapLSN)
	} else {
		fileMap = map[string][]byte{
			"kv.snap": []byte(fmt.Sprintf("snapshot-pin-%d-lsn-%d", pinID, minSnapLSN)),
		}
	}
	m.pinData[pinID] = fileMap
	files := make([]SnapshotFile, 0, len(fileMap))
	for name, data := range fileMap {
		files = append(files, SnapshotFile{
			Family: SnapshotFamilyBlock,
			Name:   name,
			Size:   int64(len(data)),
		})
	}
	unpin := func() {
		m.mu.Lock()
		delete(m.pinData, pinID)
		m.mu.Unlock()
	}
	return pinID, actualLSN, files, unpin, nil
}

func (m *mockBoundShardStore) ReadSnapshotChunkForPin(pinID uint64, _ SnapshotFileFamily, name string, off int64, buf []byte) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.readFromPinLocked(pinID, name, off, buf)
}

func (m *mockBoundShardStore) readFromPinLocked(pinID uint64, name string, off int64, buf []byte) (int, error) {
	files, ok := m.pinData[pinID]
	if !ok {
		return 0, fmt.Errorf("pin %d not found", pinID)
	}
	data, ok := files[name]
	if !ok {
		return 0, fmt.Errorf("file %q not in pin %d", name, pinID)
	}
	if off >= int64(len(data)) {
		return 0, io.EOF
	}
	n := copy(buf, data[off:])
	if off+int64(n) >= int64(len(data)) {
		return n, io.EOF
	}
	return n, nil
}

func (m *mockBoundShardStore) WipeForInstall() error {
	m.wipeCount.Add(1)
	m.mu.Lock()
	m.needsCatchup = true
	m.mu.Unlock()
	return nil
}

func (m *mockBoundShardStore) WriteSnapshotChunk(SnapshotFileFamily, string, int64, []byte) error {
	return nil
}

func (m *mockBoundShardStore) FinalizeSnapshotFile(SnapshotFileFamily, string, uint32) error {
	return nil
}

func (m *mockBoundShardStore) ResetFromSnapshot(term, snapLSN, prefixHash uint64) error {
	m.resetCount.Add(1)
	m.mu.Lock()
	m.needsCatchup = false
	m.term = term
	m.walTerm = term
	m.walDur = snapLSN
	m.walStaged = snapLSN
	m.walHash = prefixHash
	m.appliedLSN = snapLSN
	m.commLSN = snapLSN
	m.mu.Unlock()
	return nil
}

func (m *mockBoundShardStore) AbortSnapshotInstall() {}

// makePrimaryTable returns a table with one kv shard.  no term of the shard is
// confirmed, so a replica with an empty WAL can become its primary.
func makePrimaryTable(shardID uint32, primary string, replicas, inSync []string, term, epoch uint64) *Table {
	nodes := make(map[string]NodeRow, len(replicas))
	for _, id := range replicas {
		nodes[id] = NodeRow{ID: id, Addr: id, BootID: "boot-" + id}
	}
	return &Table{
		Version: epoch,
		Nodes:   nodes,
		Shards: map[uint32]ShardRow{
			shardID: {
				ShardID:          shardID,
				Kind:             ShardKindKV,
				Epoch:            epoch,
				Term:             term,
				Primary:          primary,
				PrimaryBootID:    "boot-" + primary,
				MinCommittedTerm: 0,
				Replicas:         replicas,
				InSync:           inSync,
			},
		},
	}
}

func TestCatchupLiveStreamRespectsBulkFrameCap(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	mt := NewMemTransport(clk)

	const shardID = uint32(7)
	store := newMockBoundShardStore(shardID)
	primary, err := NewReplica(ReplicaConfig{
		ShardID:     shardID,
		Kind:        ShardKindKV,
		NodeID:      "node-1",
		BootID:      "boot-node-1",
		SelfAddr:    "node-1",
		Clock:       clk,
		Transport:   mt,
		Store:       store,
		ResolveAddr: func(id string) string { return id },
	})
	if err != nil {
		t.Fatalf("NewReplica: %v", err)
	}
	defer primary.Stop()

	tbl := makePrimaryTable(shardID, "node-1", []string{"node-1"}, []string{"node-1"}, 1, 1)
	if err := primary.ApplyTable(ctx, tbl); err != nil {
		t.Fatalf("ApplyTable primary: %v", err)
	}

	var (
		mu             sync.Mutex
		maxFrameBytes  int
		batchCount     int
		receivedLSNs   []uint64
		receivedDigest []byte
	)
	gate := make(chan struct{})
	var gateOnce sync.Once
	mt.Register("node-2", func(_ context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if msgID != MsgCatchupLiveBatch {
			return 0, nil, ErrInvalidMessage
		}
		// Pause on the very first batch until all 6 x 8 MiB records are queued
		// in liveCh, forcing drainLoop to encounter a 40+ MiB backlog.
		<-gate
		if len(payload) > tcp.MaxBulkFrameBytes {
			t.Errorf("CatchupLiveBatch wire frame = %d bytes, exceeds MaxBulkFrameBytes (%d)", len(payload), tcp.MaxBulkFrameBytes)
		}
		msg, decErr := DecodeCatchupLiveBatch(payload)
		if decErr != nil {
			return 0, nil, decErr
		}
		mu.Lock()
		batchCount++
		if len(payload) > maxFrameBytes {
			maxFrameBytes = len(payload)
		}
		for _, rec := range msg.Records {
			receivedLSNs = append(receivedLSNs, rec.LSN)
			receivedDigest = append(receivedDigest, rec.Payload[0])
		}
		mu.Unlock()
		return MsgCatchupLiveAck, EncodeCatchupLiveAck(CatchupLiveAckMsg{
			ShardID:   shardID,
			SessionID: msg.SessionID,
			OK:        true,
			LastLSN:   msg.Records[len(msg.Records)-1].LSN,
		}), nil
	})

	startResp := primary.HandleCatchupStart(ctx, CatchupStartReqMsg{
		ShardID:           shardID,
		Epoch:             1,
		Term:              1,
		SessionID:         42,
		FollowerID:        "node-2",
		FollowerAddr:      "node-2",
		NeedsFullSnapshot: true,
	})
	if !startResp.OK {
		t.Fatalf("HandleCatchupStart failed: %s", startResp.ErrMsg)
	}
	defer primary.HandleCatchupDone(CatchupDoneReqMsg{
		ShardID:    shardID,
		SessionID:  42,
		FollowerID: "node-2",
		Abort:      true,
	})

	// Push 6 x 8 MiB records (48 MiB > 40 MiB MaxBulkFrameBytes).
	// Record 1 enters the blocked handler; records 2..6 queue up (40 MiB) in liveCh.
	baseLSN := startResp.SnapLSN
	_, _, _, ph := store.WALState()
	const numRecs = 6
	for i := 1; i <= numRecs; i++ {
		lsn := baseLSN + uint64(i)
		buf := bytes.Repeat([]byte{byte('A' + i - 1)}, 8<<20)
		ph = wal.NextPrefixHash(ph, 1, lsn, wal.RecKVOp, buf)
		primary.Tail().Append(wal.Record{
			Type:       wal.RecKVOp,
			ShardID:    shardID,
			Term:       1,
			LSN:        lsn,
			PrefixHash: ph,
			Payload:    buf,
		})
	}
	// Release the gate once all 6 records are queued.
	gateOnce.Do(func() { close(gate) })

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		got := len(receivedLSNs)
		mu.Unlock()
		if got == numRecs {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(receivedLSNs) != numRecs {
		t.Fatalf("received %d live records, want %d", len(receivedLSNs), numRecs)
	}
	if maxFrameBytes > maxCatchupLiveBatchBytes || maxFrameBytes > tcp.MaxBulkFrameBytes {
		t.Fatalf("max wire frame = %d bytes, want <= %d", maxFrameBytes, maxCatchupLiveBatchBytes)
	}
	if batchCount < 2 {
		t.Fatalf("expected 48 MiB backlog to split across >= 2 batches, got %d", batchCount)
	}
	for i := range numRecs {
		wantLSN := baseLSN + uint64(i+1)
		if receivedLSNs[i] != wantLSN {
			t.Fatalf("record[%d].LSN = %d, want %d (dropped or reordered)", i, receivedLSNs[i], wantLSN)
		}
		if wantTag := byte('A' + i); receivedDigest[i] != wantTag {
			t.Fatalf("record[%d].tag = %c, want %c", i, receivedDigest[i], wantTag)
		}
	}
}

func TestCatchupSessionPinnedSnapshotReads(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	mt := NewMemTransport(clk)

	const shardID = uint32(9)
	store := newMockBoundShardStore(shardID)
	store.nextPinFiles = func(pinID uint64, minSnapLSN uint64) (uint64, map[string][]byte) {
		return minSnapLSN, map[string][]byte{
			"CURRENT": []byte(fmt.Sprintf("MANIFEST-00000%d\n", pinID)),
			"kv.snap": []byte(fmt.Sprintf("payload-for-pin-%d", pinID)),
		}
	}

	primary, err := NewReplica(ReplicaConfig{
		ShardID:     shardID,
		Kind:        ShardKindKV,
		NodeID:      "node-1",
		BootID:      "boot-node-1",
		SelfAddr:    "node-1",
		Clock:       clk,
		Transport:   mt,
		Store:       store,
		ResolveAddr: func(id string) string { return id },
	})
	if err != nil {
		t.Fatalf("NewReplica: %v", err)
	}
	defer primary.Stop()

	tbl := makePrimaryTable(shardID, "node-1", []string{"node-1"}, []string{"node-1"}, 1, 1)
	if err := primary.ApplyTable(ctx, tbl); err != nil {
		t.Fatalf("ApplyTable primary: %v", err)
	}

	// Start two overlapping catchup sessions on the same shard. Both snapshots
	// expose identical filenames ("CURRENT", "kv.snap") with distinct contents.
	resp1 := primary.HandleCatchupStart(ctx, CatchupStartReqMsg{
		ShardID:           shardID,
		Epoch:             1,
		Term:              1,
		SessionID:         101,
		FollowerID:        "node-2",
		FollowerAddr:      "node-2",
		NeedsFullSnapshot: true,
	})
	if !resp1.OK {
		t.Fatalf("session 1 start failed: %s", resp1.ErrMsg)
	}
	defer primary.HandleCatchupDone(CatchupDoneReqMsg{ShardID: shardID, SessionID: 101, FollowerID: "node-2", Abort: true})

	resp2 := primary.HandleCatchupStart(ctx, CatchupStartReqMsg{
		ShardID:           shardID,
		Epoch:             1,
		Term:              1,
		SessionID:         102,
		FollowerID:        "node-3",
		FollowerAddr:      "node-3",
		NeedsFullSnapshot: true,
	})
	if !resp2.OK {
		t.Fatalf("session 2 start failed: %s", resp2.ErrMsg)
	}
	defer primary.HandleCatchupDone(CatchupDoneReqMsg{ShardID: shardID, SessionID: 102, FollowerID: "node-3", Abort: true})

	// Interleave chunk reads from session 1 AFTER session 2 has pinned a newer snapshot.
	c1 := primary.HandleCatchupBlockChunk(CatchupChunkReqMsg{
		ShardID:   shardID,
		SessionID: 101,
		Filename:  "CURRENT",
		Offset:    0,
		Length:    1024,
	})
	if !c1.OK {
		t.Fatalf("session 1 CURRENT chunk failed: %s", c1.ErrMsg)
	}
	if string(c1.Data) != "MANIFEST-000001\n" {
		t.Fatalf("session 1 CURRENT = %q, want pin 1 manifest (cross-session read!)", string(c1.Data))
	}

	c2 := primary.HandleCatchupBlockChunk(CatchupChunkReqMsg{
		ShardID:   shardID,
		SessionID: 102,
		Filename:  "CURRENT",
		Offset:    0,
		Length:    1024,
	})
	if !c2.OK {
		t.Fatalf("session 2 CURRENT chunk failed: %s", c2.ErrMsg)
	}
	if string(c2.Data) != "MANIFEST-000002\n" {
		t.Fatalf("session 2 CURRENT = %q, want pin 2 manifest", string(c2.Data))
	}

	k1 := primary.HandleCatchupBlockChunk(CatchupChunkReqMsg{
		ShardID:   shardID,
		SessionID: 101,
		Filename:  "kv.snap",
		Offset:    0,
		Length:    1024,
	})
	if !k1.OK || string(k1.Data) != "payload-for-pin-1" {
		t.Fatalf("session 1 kv.snap = (%v, %q), want payload-for-pin-1", k1.OK, string(k1.Data))
	}
}

func TestCatchupRollingRestartDeltaCatchup(t *testing.T) {
	t.Run("matching_uncommitted_tail_uses_delta", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		mt := NewMemTransport(clk)

		const shardID = uint32(11)
		primStore := newMockBoundShardStore(shardID)
		primary, err := NewReplica(ReplicaConfig{
			ShardID:     shardID,
			Kind:        ShardKindKV,
			NodeID:      "node-1",
			BootID:      "boot-node-1",
			SelfAddr:    "node-1",
			Clock:       clk,
			Transport:   mt,
			Store:       primStore,
			ResolveAddr: func(id string) string { return id },
		})
		if err != nil {
			t.Fatalf("primary NewReplica: %v", err)
		}
		defer primary.Stop()

		tbl := makePrimaryTable(shardID, "node-1", []string{"node-1", "node-2"}, []string{"node-1"}, 1, 1)
		if err := primary.ApplyTable(ctx, tbl); err != nil {
			t.Fatalf("primary ApplyTable: %v", err)
		}

		// Populate primary with LSNs 1..15 (barriers/records) in Tail and commit all 15.
		_, baseLSN, _, ph := primStore.WALState()
		var hashAt10 uint64
		for lsn := baseLSN + 1; lsn <= baseLSN+15; lsn++ {
			payload := []byte(fmt.Sprintf("kv-val-%d", lsn))
			ph = wal.NextPrefixHash(ph, 1, lsn, wal.RecKVOp, payload)
			rec := wal.Record{
				Type:       wal.RecKVOp,
				ShardID:    shardID,
				Term:       1,
				LSN:        lsn,
				PrefixHash: ph,
				Payload:    payload,
			}
			primStore.mu.Lock()
			primStore.walDur = lsn
			primStore.walStaged = lsn
			primStore.walTerm = 1
			primStore.walHash = ph
			primStore.appliedLSN = lsn
			primStore.commLSN = lsn
			primStore.mu.Unlock()
			primary.Tail().Append(rec)
			if lsn == baseLSN+10 {
				hashAt10 = ph
			}
		}
		primary.Replicator().SetHeadLSN(baseLSN + 15)
		if err := primary.WaitCommitted(ctx, baseLSN+15); err != nil {
			t.Fatalf("primary WaitCommitted: %v", err)
		}

		// Follower restarted with durable WAL up to baseLSN+10, while persisted
		// AppliedLSN & CommittedLSN trail at baseLSN+7 (uncommitted suffix 8..10
		// recovered into WAL/overlay).
		fStore := newMockBoundShardStore(shardID)
		fStore.walTerm = 1
		fStore.walDur = baseLSN + 10
		fStore.walStaged = baseLSN + 10
		fStore.walHash = hashAt10
		fStore.appliedLSN = baseLSN + 7
		fStore.commLSN = baseLSN + 7

		follower, err := NewReplica(ReplicaConfig{
			ShardID:     shardID,
			Kind:        ShardKindKV,
			NodeID:      "node-2",
			BootID:      "boot-node-2",
			SelfAddr:    "node-2",
			Clock:       clk,
			Transport:   mt,
			Store:       fStore,
			ResolveAddr: func(id string) string { return id },
		})
		if err != nil {
			t.Fatalf("follower NewReplica: %v", err)
		}
		defer follower.Stop()
		if err := follower.ApplyTable(ctx, tbl); err != nil {
			t.Fatalf("follower ApplyTable: %v", err)
		}

		// Simulate a benign LSN-gap latch (beyond the reorder wait window)
		// before catchup begins.
		gapLSN := baseLSN + 10 + maxFollowerReorderGapLSN + 2
		_ = follower.Follower().HandleBatch(ReplBatchMsg{
			ShardID: shardID,
			Epoch:   1,
			Term:    1,
			Records: []wal.Record{{
				Type:       wal.RecKVOp,
				ShardID:    shardID,
				Term:       1,
				LSN:        gapLSN,
				PrefixHash: wal.NextPrefixHash(0, 1, gapLSN, wal.RecKVOp, nil),
			}},
		})
		if !follower.Follower().NeedsCatchup() || follower.Follower().HasFatalDivergence() {
			t.Fatal("expected benign gap NeedsCatchup without fatal divergence")
		}

		var gotDeltaMode atomic.Bool
		mt.Register("node-1", func(rpcCtx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			respID, respPayload, rerr := primary.HandleRPC(rpcCtx, msgID, payload)
			if rerr == nil && respID == MsgCatchupStartResp {
				if sr, derr := DecodeCatchupStartResp(respPayload); derr == nil {
					gotDeltaMode.Store(sr.DeltaMode)
				}
			}
			return respID, respPayload, rerr
		})
		mt.Register("node-2", follower.HandleRPC)

		catchupFS := sim.NewSimFS(sim.NewRand(1234))
		if err := follower.RunCatchup(ctx, "node-1", catchupFS); err != nil {
			t.Fatalf("RunCatchup: %v", err)
		}

		if !gotDeltaMode.Load() {
			t.Fatal("expected rolling restart with stComm < stDur and matching prefix to use DeltaMode=true")
		}
		if got := fStore.wipeCount.Load(); got != 0 {
			t.Fatalf("expected 0 WipeForInstall calls on delta catchup, got %d", got)
		}
		if got := fStore.CommittedLSN(); got != baseLSN+15 {
			t.Fatalf("follower CommittedLSN = %d, want %d", got, baseLSN+15)
		}
		if got := fStore.AppliedLSN(); got != baseLSN+15 {
			t.Fatalf("follower AppliedLSN = %d, want %d", got, baseLSN+15)
		}
	})

	t.Run("matching_tip_zero_delta_commits_uncommitted_tail", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		mt := NewMemTransport(clk)

		const shardID = uint32(12)
		primStore := newMockBoundShardStore(shardID)
		primary, err := NewReplica(ReplicaConfig{
			ShardID:     shardID,
			Kind:        ShardKindKV,
			NodeID:      "node-1",
			BootID:      "boot-node-1",
			SelfAddr:    "node-1",
			Clock:       clk,
			Transport:   mt,
			Store:       primStore,
			ResolveAddr: func(id string) string { return id },
		})
		if err != nil {
			t.Fatalf("primary NewReplica: %v", err)
		}
		defer primary.Stop()

		tbl := makePrimaryTable(shardID, "node-1", []string{"node-1", "node-2"}, []string{"node-1"}, 1, 1)
		if err := primary.ApplyTable(ctx, tbl); err != nil {
			t.Fatalf("primary ApplyTable: %v", err)
		}

		_, baseLSN, _, ph := primStore.WALState()
		for lsn := baseLSN + 1; lsn <= baseLSN+5; lsn++ {
			payload := []byte(fmt.Sprintf("same-tip-%d", lsn))
			ph = wal.NextPrefixHash(ph, 1, lsn, wal.RecKVOp, payload)
			rec := wal.Record{
				Type:       wal.RecKVOp,
				ShardID:    shardID,
				Term:       1,
				LSN:        lsn,
				PrefixHash: ph,
				Payload:    payload,
			}
			primStore.mu.Lock()
			primStore.walDur = lsn
			primStore.walStaged = lsn
			primStore.walTerm = 1
			primStore.walHash = ph
			primStore.appliedLSN = lsn
			primStore.commLSN = lsn
			primStore.mu.Unlock()
			primary.Tail().Append(rec)
		}
		primary.Replicator().SetHeadLSN(baseLSN + 5)
		if err := primary.WaitCommitted(ctx, baseLSN+5); err != nil {
			t.Fatalf("primary WaitCommitted: %v", err)
		}

		// Follower already has all records up to baseLSN+5, but its commit point trails at baseLSN+2.
		fStore := newMockBoundShardStore(shardID)
		fStore.walTerm = 1
		fStore.walDur = baseLSN + 5
		fStore.walStaged = baseLSN + 5
		fStore.walHash = ph
		fStore.appliedLSN = baseLSN + 2
		fStore.commLSN = baseLSN + 2

		follower, err := NewReplica(ReplicaConfig{
			ShardID:     shardID,
			Kind:        ShardKindKV,
			NodeID:      "node-2",
			BootID:      "boot-node-2",
			SelfAddr:    "node-2",
			Clock:       clk,
			Transport:   mt,
			Store:       fStore,
			ResolveAddr: func(id string) string { return id },
		})
		if err != nil {
			t.Fatalf("follower NewReplica: %v", err)
		}
		defer follower.Stop()
		if err := follower.ApplyTable(ctx, tbl); err != nil {
			t.Fatalf("follower ApplyTable: %v", err)
		}

		var gotDeltaMode atomic.Bool
		mt.Register("node-1", func(rpcCtx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			respID, respPayload, rerr := primary.HandleRPC(rpcCtx, msgID, payload)
			if rerr == nil && respID == MsgCatchupStartResp {
				if sr, derr := DecodeCatchupStartResp(respPayload); derr == nil {
					gotDeltaMode.Store(sr.DeltaMode)
				}
			}
			return respID, respPayload, rerr
		})
		mt.Register("node-2", follower.HandleRPC)

		catchupFS := sim.NewSimFS(sim.NewRand(2234))
		if err := follower.RunCatchup(ctx, "node-1", catchupFS); err != nil {
			t.Fatalf("RunCatchup: %v", err)
		}
		if !gotDeltaMode.Load() {
			t.Fatal("expected DeltaMode=true when follower tip matches primary snapLSN")
		}
		if got := fStore.CommittedLSN(); got != baseLSN+5 {
			t.Fatalf("follower CommittedLSN = %d, want %d after empty-delta catchup", got, baseLSN+5)
		}
		if got := fStore.AppliedLSN(); got != baseLSN+5 {
			t.Fatalf("follower AppliedLSN = %d, want %d after empty-delta catchup", got, baseLSN+5)
		}
	})

	t.Run("diverged_uncommitted_tail_falls_back_to_full_snapshot", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		mt := NewMemTransport(clk)

		const shardID = uint32(13)
		primStore := newMockBoundShardStore(shardID)
		primary, err := NewReplica(ReplicaConfig{
			ShardID:     shardID,
			Kind:        ShardKindKV,
			NodeID:      "node-1",
			BootID:      "boot-node-1",
			SelfAddr:    "node-1",
			Clock:       clk,
			Transport:   mt,
			Store:       primStore,
			ResolveAddr: func(id string) string { return id },
		})
		if err != nil {
			t.Fatalf("primary NewReplica: %v", err)
		}
		defer primary.Stop()

		tbl := makePrimaryTable(shardID, "node-1", []string{"node-1", "node-2"}, []string{"node-1"}, 1, 1)
		if err := primary.ApplyTable(ctx, tbl); err != nil {
			t.Fatalf("primary ApplyTable: %v", err)
		}

		_, baseLSN, _, ph := primStore.WALState()
		for lsn := baseLSN + 1; lsn <= baseLSN+10; lsn++ {
			payload := []byte(fmt.Sprintf("primary-rec-%d", lsn))
			ph = wal.NextPrefixHash(ph, 1, lsn, wal.RecKVOp, payload)
			rec := wal.Record{
				Type:       wal.RecKVOp,
				ShardID:    shardID,
				Term:       1,
				LSN:        lsn,
				PrefixHash: ph,
				Payload:    payload,
			}
			primStore.mu.Lock()
			primStore.walDur = lsn
			primStore.walStaged = lsn
			primStore.walTerm = 1
			primStore.walHash = ph
			primStore.appliedLSN = lsn
			primStore.commLSN = lsn
			primStore.mu.Unlock()
			primary.Tail().Append(rec)
		}
		primary.Replicator().SetHeadLSN(baseLSN + 10)
		if err := primary.WaitCommitted(ctx, baseLSN+10); err != nil {
			t.Fatalf("primary WaitCommitted: %v", err)
		}

		// Follower has a diverged prefix hash at baseLSN+8 with stComm < stDur.
		fStore := newMockBoundShardStore(shardID)
		fStore.walTerm = 1
		fStore.walDur = baseLSN + 8
		fStore.walStaged = baseLSN + 8
		fStore.walHash = 0xdeadbeefcafebabe
		fStore.appliedLSN = baseLSN + 5
		fStore.commLSN = baseLSN + 5

		follower, err := NewReplica(ReplicaConfig{
			ShardID:     shardID,
			Kind:        ShardKindKV,
			NodeID:      "node-2",
			BootID:      "boot-node-2",
			SelfAddr:    "node-2",
			Clock:       clk,
			Transport:   mt,
			Store:       fStore,
			ResolveAddr: func(id string) string { return id },
		})
		if err != nil {
			t.Fatalf("follower NewReplica: %v", err)
		}
		defer follower.Stop()
		if err := follower.ApplyTable(ctx, tbl); err != nil {
			t.Fatalf("follower ApplyTable: %v", err)
		}

		var gotDeltaMode atomic.Bool
		mt.Register("node-1", func(rpcCtx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			respID, respPayload, rerr := primary.HandleRPC(rpcCtx, msgID, payload)
			if rerr == nil && respID == MsgCatchupStartResp {
				if sr, derr := DecodeCatchupStartResp(respPayload); derr == nil {
					gotDeltaMode.Store(sr.DeltaMode)
				}
			}
			return respID, respPayload, rerr
		})
		mt.Register("node-2", follower.HandleRPC)

		catchupFS := sim.NewSimFS(sim.NewRand(3234))
		if err := follower.RunCatchup(ctx, "node-1", catchupFS); err != nil {
			t.Fatalf("RunCatchup fallback: %v", err)
		}
		if gotDeltaMode.Load() {
			t.Fatal("expected diverged uncommitted tail to fall back to DeltaMode=false")
		}
		if got := fStore.wipeCount.Load(); got != 1 {
			t.Fatalf("expected 1 WipeForInstall call on fallback full snapshot, got %d", got)
		}
		if got := fStore.resetCount.Load(); got != 1 {
			t.Fatalf("expected 1 ResetFromSnapshot call on fallback full snapshot, got %d", got)
		}
		if got := fStore.CommittedLSN(); got != baseLSN+10 {
			t.Fatalf("follower CommittedLSN = %d, want %d", got, baseLSN+10)
		}
	})
}

func TestReplicaBoundedPromotionDrainAndUnhealthyStore(t *testing.T) {
	t.Run("bounded_promotion_drain_times_out_instead_of_hanging", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		mt := NewMemTransport(clk)

		const shardID = uint32(21)
		store := newMockBoundShardStore(shardID)
		flushStarted := make(chan struct{})
		store.flushPendingFn = func(ctx context.Context) error {
			close(flushStarted)
			<-ctx.Done()
			return ctx.Err()
		}

		rep, err := NewReplica(ReplicaConfig{
			ShardID:     shardID,
			Kind:        ShardKindKV,
			NodeID:      "node-1",
			BootID:      "boot-node-1",
			SelfAddr:    "node-1",
			Clock:       clk,
			Transport:   mt,
			Store:       store,
			ResolveAddr: func(id string) string { return id },
		})
		if err != nil {
			t.Fatalf("NewReplica: %v", err)
		}
		defer rep.Stop()

		tbl := makePrimaryTable(shardID, "node-1", []string{"node-1"}, []string{"node-1"}, 1, 1)
		errCh := make(chan error, 1)
		go func() {
			errCh <- rep.ApplyTable(context.Background(), tbl)
		}()

		select {
		case <-flushStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for FlushPendingReplicatedContext to start")
		}

		// Advance simulated clock past defaultPromoteFlushTimeout (10s).
		clk.Advance(defaultPromoteFlushTimeout + time.Second)

		select {
		case promoErr := <-errCh:
			if !errors.Is(promoErr, context.DeadlineExceeded) {
				t.Fatalf("promotion error = %v, want context.DeadlineExceeded", promoErr)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("promotion hung instead of aborting after defaultPromoteFlushTimeout")
		}
		if rep.IsOpen() {
			t.Fatal("replica must remain closed after promotion flush timeout")
		}
	})

	t.Run("unhealthy_store_surfaces_on_primary_and_follower", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		coord := NewMemCoordinator(clk)
		defer func() { _ = coord.Close() }()
		mt := NewMemTransport(clk)

		const shardID = uint32(22)
		pStore := newMockBoundShardStore(shardID)
		fStore := newMockBoundShardStore(shardID)
		// the coordinator has no row for this shard and cannot confirm a
		// term.  the table below confirms term 1, so both WALs have the
		// barrier of that term.
		for _, st := range []*mockBoundShardStore{pStore, fStore} {
			lsn, err := st.AppendTermBarrier(1)
			if err != nil {
				t.Fatalf("AppendTermBarrier: %v", err)
			}
			st.SetCommittedLSN(lsn)
		}

		primary, err := NewReplica(ReplicaConfig{
			ShardID:     shardID,
			Kind:        ShardKindKV,
			NodeID:      "node-1",
			BootID:      "boot-node-1",
			SelfAddr:    "node-1",
			Clock:       clk,
			Coordinator: coord,
			Transport:   mt,
			Store:       pStore,
			ResolveAddr: func(id string) string { return id },
		})
		if err != nil {
			t.Fatalf("primary NewReplica: %v", err)
		}
		defer primary.Stop()

		follower, err := NewReplica(ReplicaConfig{
			ShardID:     shardID,
			Kind:        ShardKindKV,
			NodeID:      "node-2",
			BootID:      "boot-node-2",
			SelfAddr:    "node-2",
			Clock:       clk,
			Coordinator: coord,
			Transport:   mt,
			Store:       fStore,
			ResolveAddr: func(id string) string { return id },
		})
		if err != nil {
			t.Fatalf("follower NewReplica: %v", err)
		}
		defer follower.Stop()

		tbl := makePrimaryTable(shardID, "node-1", []string{"node-1", "node-2"}, []string{"node-1", "node-2"}, 1, 1)
		sr := tbl.Shards[shardID]
		sr.MinCommittedTerm = 1
		tbl.Shards[shardID] = sr
		if err := follower.ApplyTable(ctx, tbl); err != nil {
			t.Fatalf("follower ApplyTable: %v", err)
		}
		mt.Register("node-2", follower.HandleRPC)
		if err := primary.ApplyTable(ctx, tbl); err != nil {
			t.Fatalf("primary ApplyTable: %v", err)
		}
		primary.OnReportAckTagged(1, 1, clk.MonoNow(), DefaultLeaseTTL, clk.NowMS())
		if !primary.IsOpen() {
			t.Fatal("healthy primary should be open after lease renewal")
		}

		// Latch a permanent storage error on the follower store.
		fStore.setUnhealthy(errors.New("pebble disk I/O error"))
		if !follower.NeedsCatchup() {
			t.Fatal("unhealthy follower must report NeedsCatchup=true")
		}
		fRep := follower.BuildReport()
		if !fRep.NeedsCatchup {
			t.Fatal("unhealthy follower BuildReport must set NeedsCatchup=true")
		}
		respID, respBytes, rpcErr := follower.HandleRPC(ctx, MsgReplBatch, EncodeReplBatch(ReplBatchMsg{
			ShardID: shardID,
			Epoch:   1,
			Term:    1,
		}))
		if rpcErr != nil || respID != MsgReplAck {
			t.Fatalf("follower HandleRPC = (%d, %v), want MsgReplAck", respID, rpcErr)
		}
		ack, decErr := DecodeReplAck(respBytes)
		if decErr != nil {
			t.Fatalf("DecodeReplAck: %v", decErr)
		}
		if ack.OK || !ack.NeedCatchup {
			t.Fatalf("unhealthy follower ReplAck = %+v, want OK=false NeedCatchup=true", ack)
		}

		// Latch a permanent storage error on the primary store.
		pStore.setUnhealthy(errors.New("pebble corruption"))
		if primary.IsOpen() {
			t.Fatal("unhealthy primary must report IsOpen=false")
		}
		if err := primary.CheckPrimaryWrite(); err == nil {
			t.Fatal("unhealthy primary must reject CheckPrimaryWrite")
		}
		if err := primary.CheckPrimaryRead(); err == nil {
			t.Fatal("unhealthy primary must reject CheckPrimaryRead")
		}
		pRep := primary.BuildReport()
		if pRep.Open || !pRep.NeedsCatchup {
			t.Fatalf("unhealthy primary BuildReport = (Open=%v, NeedsCatchup=%v), want (false, true)", pRep.Open, pRep.NeedsCatchup)
		}
		// Lease renewal must revoke the lease and keep the primary closed.
		primary.OnReportAckTagged(1, 1, clk.MonoNow(), DefaultLeaseTTL, clk.NowMS())
		if primary.Lease().Valid(clk.MonoNow()) {
			t.Fatal("OnReportAck on unhealthy primary must revoke lease")
		}
	})

	t.Run("promotion_hands_off_when_insync_peer_evicted_from_tail", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		coord := NewMemCoordinator(clk)
		defer func() { _ = coord.Close() }()
		mt := NewMemTransport(clk)

		const shardID = uint32(23)
		pStore := newMockBoundShardStore(shardID)
		fStore := newMockBoundShardStore(shardID)
		// Leave the term-1 barrier uncommitted (CommittedLSN == 0) with no
		// WAL/tail backing so promotion enters WaitCommittedOrPeerFailure(lsn=1)
		// and the InSync peer hits the "evicted from tail" dispatch path.
		for _, st := range []*mockBoundShardStore{pStore, fStore} {
			if _, err := st.AppendTermBarrier(1); err != nil {
				t.Fatalf("AppendTermBarrier: %v", err)
			}
		}

		primary, err := NewReplica(ReplicaConfig{
			ShardID:     shardID,
			Kind:        ShardKindKV,
			NodeID:      "node-1",
			BootID:      "boot-node-1",
			SelfAddr:    "node-1",
			Clock:       clk,
			Coordinator: coord,
			Transport:   mt,
			Store:       pStore,
			ResolveAddr: func(id string) string { return id },
		})
		if err != nil {
			t.Fatalf("primary NewReplica: %v", err)
		}
		defer primary.Stop()

		follower, err := NewReplica(ReplicaConfig{
			ShardID:     shardID,
			Kind:        ShardKindKV,
			NodeID:      "node-2",
			BootID:      "boot-node-2",
			SelfAddr:    "node-2",
			Clock:       clk,
			Coordinator: coord,
			Transport:   mt,
			Store:       fStore,
			ResolveAddr: func(id string) string { return id },
		})
		if err != nil {
			t.Fatalf("follower NewReplica: %v", err)
		}
		defer follower.Stop()

		tbl := makePrimaryTable(shardID, "node-1", []string{"node-1", "node-2"}, []string{"node-1", "node-2"}, 1, 1)
		sr := tbl.Shards[shardID]
		sr.MinCommittedTerm = 1
		tbl.Shards[shardID] = sr
		if err := follower.ApplyTable(context.Background(), tbl); err != nil {
			t.Fatalf("follower ApplyTable: %v", err)
		}
		mt.Register("node-2", follower.HandleRPC)

		done := make(chan error, 1)
		go func() {
			done <- primary.ApplyTable(context.Background(), tbl)
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("primary ApplyTable returned error: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("primary ApplyTable hung when InSync peer nextLSN was evicted from tail")
		}
		if primary.IsOpen() {
			t.Fatal("primary must not open before barrier commits")
		}
	})
}
