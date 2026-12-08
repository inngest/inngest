package cluster

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine/kvpebble"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// TestSeedTailFromWALBoundedMemoryProbe verifies Fix #7: seedTailFromWAL
// enforces tail.MaxBytes() during WAL replay so large KV records never buffer
// gigabytes in a temporary slice before populating Tail, while still retaining
// the exact contiguous suffix ending at walPrevLSN.
func TestSeedTailFromWALBoundedMemoryProbe(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(9107))
	clk := sim.NewSimClock(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))

	w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithLZ4(false))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	coord := wal.NewNodeWALCoordinator(w, clk)

	const (
		shardID   uint32 = 9
		recCount         = 24
		recSize          = 64 << 10 // 64 KiB each => ~1.5 MiB total in WAL
		tailLimit        = 200 << 10
	)

	var lastLSN uint64
	payloads := make([][]byte, recCount+1)
	for i := 1; i <= recCount; i++ {
		p := bytes.Repeat([]byte{byte(i)}, recSize)
		payloads[i] = p
		lsn, err := w.Append(wal.Record{
			ShardID: shardID,
			Term:    1,
			Type:    wal.RecKVOp,
			Payload: p,
		})
		if err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
		lastLSN = lsn
	}
	st, ok := w.ShardState(shardID)
	if !ok || st.DurableLSN != lastLSN {
		t.Fatalf("ShardState = (%+v, %v), want DurableLSN=%d", st, ok, lastLSN)
	}

	rep := &Replica{
		shardID: shardID,
		cfg:     ReplicaConfig{WALCoord: coord},
		tail:    NewTail(tailLimit, 1024),
	}

	peakBytes := rep.seedTailFromWALWithStats(st.LastTerm, st.DurableLSN, st.PrefixHash)
	if peakBytes > tailLimit {
		t.Fatalf("seedTailFromWAL peak buffered bytes = %d, exceeds tail.MaxBytes %d", peakBytes, tailLimit)
	}
	ts := rep.tail.Stats()
	if ts.Bytes > tailLimit {
		t.Fatalf("Tail.Stats().Bytes = %d, exceeds tailLimit %d", ts.Bytes, tailLimit)
	}
	if ts.MaxLSN != lastLSN {
		t.Fatalf("Tail.MaxLSN = %d, want %d", ts.MaxLSN, lastLSN)
	}
	// Each record costs 64KiB + 64B = 65600B; 200KiB = 204800B fits exactly 3 records (196800B).
	if ts.Records != 3 {
		t.Fatalf("Tail.Records = %d, want 3", ts.Records)
	}
	if ts.MinLSN != lastLSN-2 {
		t.Fatalf("Tail.MinLSN = %d, want %d", ts.MinLSN, lastLSN-2)
	}
	gotRecs, ok := rep.tail.Range(ts.MinLSN, 1<<20)
	if !ok || len(gotRecs) != 3 {
		t.Fatalf("Tail.Range = (%d recs, %v), want (3, true)", len(gotRecs), ok)
	}
	for i, rec := range gotRecs {
		wantLSN := ts.MinLSN + uint64(i)
		if rec.LSN != wantLSN || !bytes.Equal(rec.Payload, payloads[wantLSN]) {
			t.Fatalf("record %d mismatch: got LSN=%d len=%d, want LSN=%d", i, rec.LSN, len(rec.Payload), wantLSN)
		}
	}

	// Verify RecShardReset mid-stream resets anchor cleanly and retains only post-reset suffix.
	resetLSN := lastLSN + 10
	if err := w.AppendShardReset(shardID, 2, resetLSN, 0xCAFE); err != nil {
		t.Fatalf("AppendShardReset: %v", err)
	}
	pAfter := bytes.Repeat([]byte{0xEE}, 32<<10)
	lsnAfter, err := w.Append(wal.Record{
		ShardID: shardID,
		Term:    2,
		Type:    wal.RecKVOp,
		Payload: pAfter,
	})
	if err != nil {
		t.Fatalf("Append after reset: %v", err)
	}
	st2, _ := w.ShardState(shardID)
	peak2 := rep.seedTailFromWALWithStats(st2.LastTerm, st2.DurableLSN, st2.PrefixHash)
	if peak2 > tailLimit {
		t.Fatalf("post-reset peak buffered bytes = %d, exceeds tailLimit %d", peak2, tailLimit)
	}
	ts2 := rep.tail.Stats()
	if ts2.Records != 1 || ts2.MinLSN != lsnAfter || ts2.MaxLSN != lsnAfter {
		t.Fatalf("post-reset Tail stats = %+v, want 1 record at LSN %d", ts2, lsnAfter)
	}
}

// TestKVGetLargeReadSinglePebbleValueLoadOverTCP verifies Fix #10 end-to-end:
// when a client reads a KV value larger than the control-lane frame cap, the
// initial control-lane probe rejects via metadata size WITHOUT loading the
// Pebble value blob, so the entire control->bulk read performs only ONE Pebble
// value read (not two).
func TestKVGetLargeReadSinglePebbleValueLoadOverTCP(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	clk := sys.NewRealClock()
	coord := NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	var handlerMu sync.RWMutex
	var handler Handler

	serverTr := tcp.New(tcp.Config{
		ControlStreamsPerNode: 2,
		BulkStreamsPerNode:    2,
	})
	addr, err := serverTr.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		handlerMu.RLock()
		h := handler
		handlerMu.RUnlock()
		if h == nil {
			return 0, nil, ErrPeerUnavailable
		}
		return h(ctx, msgID, payload)
	})
	if err != nil {
		t.Fatalf("serverTr.Listen: %v", err)
	}
	defer func() { _ = serverTr.Close() }()

	if _, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{{
			ID:         "n1",
			Addr:       addr,
			AZ:         "az-a",
			BootID:     "n1-boot",
			Voter:      true,
			ShardKinds: NewShardKindSet(ShardKindKV),
		}},
		NumKVShards: 1,
		RF:          1,
		LeaseTTLMS:  (10 * time.Minute).Milliseconds(),
	}); err != nil {
		t.Fatalf("CmdInit: %v", err)
	}

	node, err := NewNode(NodeConfig{
		NodeID:                  "n1",
		Addr:                    addr,
		AZ:                      "az-a",
		BootID:                  "n1-boot",
		Voter:                   true,
		RF:                      1,
		ShardKinds:              NewShardKindSet(ShardKindKV),
		DataDir:                 t.TempDir(),
		Clock:                   clk,
		Coordinator:             coord,
		Transport:               serverTr,
		KeyTTL:                  24 * time.Hour,
		KVUseMemEngine:          false, // real Pebble!
		KVCommitPersistInterval: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}
	handlerMu.Lock()
	handler = node.HandleRPC
	handlerMu.Unlock()

	if err := node.Start(ctx); err != nil {
		t.Fatalf("node.Start: %v", err)
	}
	defer func() { _ = node.Close() }()

	// Wait for KV shard primary to open.
	var kvShardID uint32
	deadline := time.Now().Add(10 * time.Second)
	for {
		tbl := coord.Table()
		ready := false
		for _, sr := range tbl.Shards {
			if sr.Kind == ShardKindKV {
				kvShardID = sr.ShardID
				if rep := node.Replica(sr.ShardID); rep != nil && rep.IsOpen() {
					ready = true
				}
			}
		}
		if ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for KV shard primary to open")
		}
		time.Sleep(15 * time.Millisecond)
	}

	clientTr := tcp.New(tcp.Config{
		ControlStreamsPerNode: 2,
		BulkStreamsPerNode:    2,
	})
	defer func() { _ = clientTr.Close() }()

	client, err := NewClient(ClientConfig{
		Transport:   clientTr,
		Coordinator: coord,
		Clock:       clk,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	var tenant [32]byte
	tenant[0] = 0xAB
	kBig, err := kvstore.NewKey(tenant, kvstore.KindValue, "large", "single-load")
	if err != nil {
		t.Fatalf("NewKey: %v", err)
	}
	payload := bytes.Repeat([]byte("L"), 128<<10) // > 64 KiB control-lane cap
	if _, err := client.KVSet(ctx, kvstore.SetReq{
		Key:   kBig,
		Value: payload,
		TTL:   time.Hour,
	}); err != nil {
		t.Fatalf("KVSet: %v", err)
	}

	node.mu.RLock()
	ms := node.replicas[kvShardID]
	node.mu.RUnlock()
	if ms == nil || ms.kv == nil {
		t.Fatalf("KVShard %d not mounted", kvShardID)
	}
	pebEng, ok := ms.kv.eng.(*kvpebble.Engine)
	if !ok {
		t.Fatalf("expected *kvpebble.Engine, got %T", ms.kv.eng)
	}

	// Wait for background apply to drain the overlay into Pebble.
	drainDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(drainDeadline) {
		var overlayBytes int64
		_ = ms.kv.WithTable(func(tbl *kvengine.Table) error {
			overlayBytes = tbl.OverlayBytes()
			return nil
		})
		if overlayBytes == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	beforeReads := pebEng.ValueReads()
	meta, gotVal, err := client.KVGet(ctx, kBig)
	if err != nil {
		t.Fatalf("KVGet(128KiB): %v", err)
	}
	if !bytes.Equal(gotVal, payload) {
		t.Fatalf("KVGet payload mismatch (len=%d, want %d)", len(gotVal), len(payload))
	}
	if meta.ValueLen != uint32(len(payload)) {
		t.Fatalf("meta.ValueLen = %d, want %d", meta.ValueLen, len(payload))
	}
	if delta := pebEng.ValueReads() - beforeReads; delta != 1 {
		t.Fatalf("large KVGet over TCP performed %d Pebble value reads, want 1 (control-lane probe must not load value blob)", delta)
	}
}
