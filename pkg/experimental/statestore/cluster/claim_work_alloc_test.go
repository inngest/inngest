package cluster

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

func openAllocTestNode(tb testing.TB, numShards int) (*Node, *Table, []uint32, sys.Clock) {
	tb.Helper()
	ctx := context.Background()
	clk := sys.NewRealClock()
	coord := NewMemCoordinator(clk)
	tb.Cleanup(func() { _ = coord.Close() })
	mt := NewMemTransport(clk)

	nodeID := "n-alloc-1"
	addr := "n-alloc-1:9000"
	tbl, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: nodeID, Addr: addr, AZ: "az-a", BootID: "boot-alloc"},
		},
		RF:             1,
		NumQueueShards: numShards,
	})
	if err != nil {
		tb.Fatalf("coord.Propose: %v", err)
	}
	n, err := NewNode(NodeConfig{
		NodeID:               nodeID,
		Addr:                 addr,
		BootID:               "boot-alloc",
		Clock:                clk,
		Coordinator:          coord,
		Transport:            mt.Client(addr),
		WALFS:                sim.NewSimFS(sim.NewRand(7701)),
		ShardFSFactory:       makeQueueSimShardFSFactory(7700),
		KeyTTL:               time.Hour,
		QueueUseMemCold:      true,
		QueueUseMemColdIndex: true,
		QueueLeaderInterval:  25 * time.Millisecond,
		QueueMaintInterval:   time.Hour,
	})
	if err != nil {
		tb.Fatalf("NewNode: %v", err)
	}
	tb.Cleanup(func() { _ = n.Close() })
	mt.Register(addr, n.HandleRPC)

	if err := n.ReconcileTable(ctx, tbl); err != nil {
		tb.Fatalf("ReconcileTable: %v", err)
	}
	for _, sid := range tbl.QueueShardIDs {
		rep := n.Replica(sid)
		if rep == nil {
			tb.Fatalf("missing replica for shard %d", sid)
		}
		sent := rep.OnReportSent()
		rep.OnReportAck(sent, 5*time.Minute, clk.NowMS())
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		allReady := true
		for _, sid := range tbl.QueueShardIDs {
			qs := n.QueueGroup(sid)
			if qs == nil || qs.ReadyHub().IsResyncing() {
				allReady = false
				break
			}
		}
		if allReady {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	return n, tbl, tbl.QueueShardIDs, clk
}

func TestNodeQueueWakeHubWait_PooledZeroAllocsAndSafeReuse(t *testing.T) {
	hub := newNodeQueueWakeHub(sys.NewRealClock())
	defer hub.Close()

	ctx := context.Background()

	// Verify pooled waiters never leak stale hints across timeout and signal cycles.
	for i := 0; i < 64; i++ {
		snap := hub.Snapshot(nil)
		hint, err := hub.Wait(ctx, snap, nil, hub.clock.NowMS(), 0, time.Millisecond)
		if err == nil || hint != 0 {
			t.Fatalf("iter %d expected timeout (0, ErrWaitTimeout), got (%d, %v)", i, hint, err)
		}
	}

	// Genuinely stress concurrent parking, wake delivery, baton-passing,
	// timeout/cancellation, channel draining, and pool reuse under -race by
	// separating waiter goroutines from signaler goroutines.
	stopSignaling := make(chan struct{})
	var sigWG sync.WaitGroup
	for s := 0; s < 3; s++ {
		sigWG.Add(1)
		go func(id uint32) {
			defer sigWG.Done()
			for i := 0; ; i++ {
				select {
				case <-stopSignaling:
					return
				default:
				}
				shardID := uint32((int(id)+i)%4 + 1)
				if i%17 == 0 {
					hub.NotifyTopologyChange(shardID)
				} else {
					hub.SignalShard(shardID, 1)
				}
				if i%5 == 0 {
					time.Sleep(100 * time.Microsecond)
				}
			}
		}(uint32(s))
	}

	var wokenCount atomic.Int64
	var waitWG sync.WaitGroup
	for g := 0; g < 8; g++ {
		waitWG.Add(1)
		go func(id int) {
			defer waitWG.Done()
			var filter map[uint32]struct{}
			if id%2 == 1 {
				watched := uint32(id%4 + 1)
				filter = map[uint32]struct{}{watched: {}}
			}
			for i := 0; i < 60; i++ {
				snap := hub.Snapshot(filter)
				wctx := ctx
				var cancel context.CancelFunc
				if i%11 == 0 {
					wctx, cancel = context.WithTimeout(ctx, 200*time.Microsecond)
				}
				hint, err := hub.Wait(wctx, snap, filter, hub.clock.NowMS(), 0, 2*time.Millisecond)
				if cancel != nil {
					cancel()
				}
				if err == nil {
					wokenCount.Add(1)
					if len(filter) > 0 && hint != 0 {
						if _, ok := filter[hint]; !ok {
							t.Errorf("filtered waiter %d got non-matching hint %d (filter=%v)", id, hint, filter)
							return
						}
					}
				} else if !errors.Is(err, queueengine.ErrWaitTimeout) && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
					t.Errorf("unexpected Wait err: %v", err)
					return
				}
			}
		}(g)
	}
	waitWG.Wait()
	close(stopSignaling)
	sigWG.Wait()
	if wokenCount.Load() == 0 {
		t.Fatalf("expected concurrent waiters to observe at least one wake")
	}

	// Measure allocs for a real Wait that parks until timeout on RealClock.
	allocs := testing.AllocsPerRun(50, func() {
		snap := hub.Snapshot(nil)
		// Park briefly until timeout (1ms) with RealClock; both waiter and timer are pooled.
		_, _ = hub.Wait(ctx, snap, nil, hub.clock.NowMS(), 0, time.Millisecond)
	})
	t.Logf("nodeQueueWakeHub.Wait(RealClock) allocs/op = %.1f (raceEnabled=%v)", allocs, raceEnabled)
	// sync.Pool randomly drops ~25% of Put calls under -race; enforce strict
	// 0 allocs/op in non-race runs.
	if !raceEnabled && allocs != 0 {
		t.Fatalf("expected 0 allocs/op in nodeQueueWakeHub.Wait on RealClock, got %.1f", allocs)
	}
}

func TestAppendLocalPrimaryQueueShards_ZeroAllocs(t *testing.T) {
	node, _, _, _ := openAllocTestNode(t, 4)
	var buf [16]*mountedShard

	got := node.appendLocalPrimaryQueueShards(buf[:0], nil)
	if len(got) != 4 {
		t.Fatalf("expected 4 primaries, got %d", len(got))
	}
	for i := 1; i < len(got); i++ {
		if got[i-1].shardID >= got[i].shardID {
			t.Fatalf("primaries not sorted: %d >= %d", got[i-1].shardID, got[i].shardID)
		}
	}

	allocs := testing.AllocsPerRun(200, func() {
		var stackBuf [16]*mountedShard
		primaries := node.appendLocalPrimaryQueueShards(stackBuf[:0], nil)
		if len(primaries) != 4 {
			t.Fatalf("unexpected len %d", len(primaries))
		}
	})
	t.Logf("appendLocalPrimaryQueueShards (stack-backed) allocs/op = %.1f", allocs)
	if allocs != 0 {
		t.Fatalf("expected 0 allocs/op, got %.1f", allocs)
	}
}

func BenchmarkLocalPrimaryQueueShards(b *testing.B) {
	node, _, _, _ := openAllocTestNode(b, 8)

	b.Run("StackBacked", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			var stackBuf [16]*mountedShard
			primaries := node.appendLocalPrimaryQueueShards(stackBuf[:0], nil)
			if len(primaries) != 8 {
				b.Fatalf("len=%d", len(primaries))
			}
		}
	})

	b.Run("HeapSlice", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			primaries := node.localPrimaryQueueShards(nil)
			if len(primaries) != 8 {
				b.Fatalf("len=%d", len(primaries))
			}
		}
	})
}

func sampleQueueEnqueueReq() QueueEnqueueReq {
	return QueueEnqueueReq{
		Header: ClientHeader{ShardID: 1, Epoch: 2, TableVersion: 3},
		Req: stqueue.EnqueueReq{
			Pointer: stqueue.PointerKey{
				Scope:     stqueue.ScopePath{L1: [16]byte{1}, L2: [16]byte{2}, L3: [16]byte{3}, L4: [16]byte{4}},
				BucketVer: 1,
				BucketID:  42,
				KeyHash:   99,
			},
			ItemID:         []byte("item-0123456789abcdef-0123456789"),
			GroupID:        [16]byte{7, 8, 9},
			AtMS:           1_700_000_000_000,
			ConstraintKeys: []byte("ck-account:12345;ck-fn:67890"),
			Payload:        bytes.Repeat([]byte("payload-bytes-"), 128),
			KeySample:      []byte("tenant-hot-key-sample"),
		},
	}
}

func slicesAlias(a, b []byte) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	aStart := uintptr(unsafe.Pointer(&a[0]))
	bStart := uintptr(unsafe.Pointer(&b[0]))
	bEnd := bStart + uintptr(len(b))
	return aStart >= bStart && aStart < bEnd
}

func TestQueueCodecBorrowed_AliasingAndCopySemantics(t *testing.T) {
	orig := sampleQueueEnqueueReq()
	wire, err := EncodeQueueEnqueueReq(orig)
	if err != nil {
		t.Fatalf("EncodeQueueEnqueueReq: %v", err)
	}

	borrowed, err := decodeQueueEnqueueReqBorrowed(wire)
	if err != nil {
		t.Fatalf("decodeQueueEnqueueReqBorrowed: %v", err)
	}
	if !slicesAlias(borrowed.Req.ItemID, wire) ||
		!slicesAlias(borrowed.Req.ConstraintKeys, wire) ||
		!slicesAlias(borrowed.Req.Payload, wire) ||
		!slicesAlias(borrowed.Req.KeySample, wire) {
		t.Fatalf("decodeQueueEnqueueReqBorrowed must alias input wire buffer for byte slices")
	}

	copied, err := DecodeQueueEnqueueReq(wire)
	if err != nil {
		t.Fatalf("DecodeQueueEnqueueReq: %v", err)
	}
	if slicesAlias(copied.Req.ItemID, wire) ||
		slicesAlias(copied.Req.ConstraintKeys, wire) ||
		slicesAlias(copied.Req.Payload, wire) ||
		slicesAlias(copied.Req.KeySample, wire) {
		t.Fatalf("DecodeQueueEnqueueReq must copy byte slices")
	}

	// Requeue borrowed vs copied.
	requeueWire, err := EncodeQueueRequeueReq(QueueRequeueReq{
		Header: ClientHeader{ShardID: 1},
		Req: stqueue.RequeueReq{
			ItemIDHash:     stqueue.ItemKey{1, 2, 3},
			LeaseToken:     99,
			NewAtMS:        1234,
			ReplacePayload: true,
			Payload:        []byte("requeue-payload-bytes"),
			ClientID:       "worker-1",
		},
	})
	if err != nil {
		t.Fatalf("EncodeQueueRequeueReq: %v", err)
	}
	reqBorrowed, err := decodeQueueRequeueReqBorrowed(requeueWire)
	if err != nil {
		t.Fatalf("decodeQueueRequeueReqBorrowed: %v", err)
	}
	if !slicesAlias(reqBorrowed.Req.Payload, requeueWire) {
		t.Fatalf("decodeQueueRequeueReqBorrowed must alias input wire buffer")
	}
	reqCopied, err := DecodeQueueRequeueReq(requeueWire)
	if err != nil {
		t.Fatalf("DecodeQueueRequeueReq: %v", err)
	}
	if slicesAlias(reqCopied.Req.Payload, requeueWire) {
		t.Fatalf("DecodeQueueRequeueReq must copy Payload")
	}

	// CommitLease borrowed vs copied.
	commitWire, err := EncodeQueueCommitLeaseReq(QueueCommitLeaseReq{
		Header: ClientHeader{ShardID: 1},
		Req: stqueue.CommitLeaseReq{
			Ack:  stqueue.AckLeaseReq{ItemIDHash: stqueue.ItemKey{1}, LeaseToken: 7},
			Next: []stqueue.EnqueueReq{orig.Req},
		},
	})
	if err != nil {
		t.Fatalf("EncodeQueueCommitLeaseReq: %v", err)
	}
	comBorrowed, err := decodeQueueCommitLeaseReqBorrowed(commitWire)
	if err != nil {
		t.Fatalf("decodeQueueCommitLeaseReqBorrowed: %v", err)
	}
	if !slicesAlias(comBorrowed.Req.Next[0].Payload, commitWire) || !slicesAlias(comBorrowed.Req.Next[0].ItemID, commitWire) {
		t.Fatalf("decodeQueueCommitLeaseReqBorrowed must alias input wire buffer")
	}
	comCopied, err := DecodeQueueCommitLeaseReq(commitWire)
	if err != nil {
		t.Fatalf("DecodeQueueCommitLeaseReq: %v", err)
	}
	if slicesAlias(comCopied.Req.Next[0].Payload, commitWire) {
		t.Fatalf("DecodeQueueCommitLeaseReq must copy Next Payload")
	}
}

func TestQueueEnqueueBorrowed_WireBufferMutationAfterHandleRPCDoesNotCorruptStoredItem(t *testing.T) {
	node, _, shards, clk := openAllocTestNode(t, 1)
	ctx := context.Background()
	sid := shards[0]
	ptr := testQueuePointer(1)

	wantItemID := []byte("immutable-item-id-1")
	wantCK := []byte("immutable-ck-1")
	wantPayload := []byte("immutable-payload-body-for-borrowed-slice-safety-test")
	wantSample := []byte("immutable-key-sample")

	reqWire, err := EncodeQueueEnqueueReq(QueueEnqueueReq{
		Header: ClientHeader{ShardID: sid},
		Req: stqueue.EnqueueReq{
			Pointer:        ptr,
			ItemID:         wantItemID,
			GroupID:        ptr.Scope.L4,
			AtMS:           clk.NowMS(),
			ConstraintKeys: wantCK,
			Payload:        wantPayload,
			KeySample:      wantSample,
		},
	})
	if err != nil {
		t.Fatalf("EncodeQueueEnqueueReq: %v", err)
	}

	_, respBytes, respBP, rel, rpcErr := node.HandleRPCPooled(ctx, MsgQueueEnqueue, reqWire)
	if rpcErr != nil {
		t.Fatalf("HandleRPCPooled(MsgQueueEnqueue): %v", rpcErr)
	}
	enqResp, decErr := DecodeQueueEnqueueResp(respBytes)
	if respBP != nil && rel != nil {
		rel(respBP)
	}
	if decErr != nil {
		t.Fatalf("DecodeQueueEnqueueResp: %v", decErr)
	}
	if enqResp.Err.Code != WireErrNone {
		t.Fatalf("Enqueue wire err: %+v", enqResp.Err)
	}

	// Simulate immediate pooled TCP receive buffer reuse by clobbering every byte.
	for i := range reqWire {
		reqWire[i] = 0xAA
	}

	// Verify initial Enqueue KeySample was copied intact into bucket telemetry before
	// CommitLease later drains and recreates the pointer descriptor.
	qgInit := node.QueueGroup(sid)
	initPIDs := qgInit.PrimaryPartitionIDs()
	if len(initPIDs) == 0 {
		t.Fatalf("no primary partitions on shard %d", sid)
	}
	initEp, _ := qgInit.PartitionEpoch(initPIDs[0])
	initInsp, initOK, initErr := qgInit.InspectBucket(ctx, initPIDs[0], initEp, ptr)
	if initErr != nil || !initOK {
		t.Fatalf("InspectBucket(initial %+v) not found (err=%v)", ptr, initErr)
	}
	initSamples := map[string]bool{}
	for _, tk := range initInsp.TopKeys {
		initSamples[string(tk.KeySample)] = true
	}
	if !initSamples[string(wantSample)] {
		t.Fatalf("expected initial KeySample %q in bucket telemetry TopKeys, got %+v", string(wantSample), initSamples)
	}

	// Claim the item back and verify every field is completely intact.
	claimWire, err := EncodeQueueClaimWorkNodeReq(QueueClaimWorkNodeReq{
		Req: stqueue.ClaimWorkNodeReq{
			OwnerID:     [16]byte{9, 9},
			Seq:         1,
			MaxItems:    1,
			LeaseTTLMS:  5000,
			Provisional: true,
			LookaheadMS: 100,
		},
	})
	if err != nil {
		t.Fatalf("EncodeQueueClaimWorkNodeReq: %v", err)
	}
	_, claimRespBytes, claimBP, claimRel, rpcErr := node.HandleRPCPooled(ctx, MsgQueueClaimWorkNode, claimWire)
	if rpcErr != nil {
		t.Fatalf("HandleRPCPooled(MsgQueueClaimWorkNode): %v", rpcErr)
	}
	claimResp, decErr := DecodeQueueClaimWorkNodeResp(claimRespBytes)
	if claimBP != nil && claimRel != nil {
		claimRel(claimBP)
	}
	if decErr != nil {
		t.Fatalf("DecodeQueueClaimWorkNodeResp: %v", decErr)
	}
	if len(claimResp.Resp.Resp.Items) != 1 {
		t.Fatalf("expected 1 claimed item, got %d", len(claimResp.Resp.Resp.Items))
	}
	got := claimResp.Resp.Resp.Items[0]
	if !bytes.Equal(got.ItemID, wantItemID) ||
		!bytes.Equal(got.ConstraintKeys, wantCK) ||
		!bytes.Equal(got.Payload, wantPayload) {
		t.Fatalf("claimed item corrupted after wire buffer overwrite: id=%q ck=%q payload=%q",
			got.ItemID, got.ConstraintKeys, got.Payload)
	}

	// Confirm the provisional lease so we can test Requeue(ReplacePayload=true)
	// and CommitLease(single + multi-successor) against post-RPC buffer clobber.
	confirmWire, err := EncodeQueueConfirmLeaseReq(QueueConfirmLeaseReq{
		Header: ClientHeader{ShardID: sid},
		Req: stqueue.ConfirmLeaseReq{
			ItemIDHash: got.ItemIDHash,
			LeaseToken: got.LeaseToken,
			LeaseTTLMS: 10_000,
			ClientID:   "worker-1",
		},
	})
	if err != nil {
		t.Fatalf("EncodeQueueConfirmLeaseReq: %v", err)
	}
	_, confBytes, confBP, confRel, rpcErr := node.HandleRPCPooled(ctx, MsgQueueConfirmLease, confirmWire)
	if rpcErr != nil {
		t.Fatalf("HandleRPCPooled(MsgQueueConfirmLease): %v", rpcErr)
	}
	confResp, decErr := DecodeQueueConfirmLeaseResp(confBytes)
	if confBP != nil && confRel != nil {
		confRel(confBP)
	}
	if decErr != nil || confResp.Err.Code != WireErrNone {
		t.Fatalf("ConfirmLease failed: decErr=%v wireErr=%+v", decErr, confResp.Err)
	}

	// Requeue with ReplacePayload=true, clobber request buffer, and verify stored payload.
	wantRequeuedPayload := []byte("requeued-immutable-payload-body-xyz")
	requeueWire, err := EncodeQueueRequeueReq(QueueRequeueReq{
		Header: ClientHeader{ShardID: sid},
		Req: stqueue.RequeueReq{
			ItemIDHash:     got.ItemIDHash,
			LeaseToken:     got.LeaseToken,
			NewAtMS:        clk.NowMS(),
			ReplacePayload: true,
			Payload:        wantRequeuedPayload,
			ClientID:       "worker-1",
		},
	})
	if err != nil {
		t.Fatalf("EncodeQueueRequeueReq: %v", err)
	}
	_, reqRespBytes, reqBP, reqRel, rpcErr := node.HandleRPCPooled(ctx, MsgQueueRequeue, requeueWire)
	if rpcErr != nil {
		t.Fatalf("HandleRPCPooled(MsgQueueRequeue): %v", rpcErr)
	}
	reqResp, decErr := DecodeQueueRequeueResp(reqRespBytes)
	if reqBP != nil && reqRel != nil {
		reqRel(reqBP)
	}
	if decErr != nil || reqResp.Err.Code != WireErrNone {
		t.Fatalf("Requeue failed: decErr=%v wireErr=%+v", decErr, reqResp.Err)
	}
	for i := range requeueWire {
		requeueWire[i] = 0xBB
	}

	// Claim requeued item and verify replaced payload survived buffer clobber.
	claim2Wire, err := EncodeQueueClaimWorkNodeReq(QueueClaimWorkNodeReq{
		Req: stqueue.ClaimWorkNodeReq{
			OwnerID:     [16]byte{9, 9},
			Seq:         2,
			MaxItems:    1,
			LeaseTTLMS:  10_000,
			Provisional: true,
			LookaheadMS: 100,
		},
	})
	if err != nil {
		t.Fatalf("EncodeQueueClaimWorkNodeReq(2): %v", err)
	}
	_, claim2Bytes, claim2BP, claim2Rel, rpcErr := node.HandleRPCPooled(ctx, MsgQueueClaimWorkNode, claim2Wire)
	if rpcErr != nil {
		t.Fatalf("HandleRPCPooled(ClaimWorkNode 2): %v", rpcErr)
	}
	claim2Resp, decErr := DecodeQueueClaimWorkNodeResp(claim2Bytes)
	if claim2BP != nil && claim2Rel != nil {
		claim2Rel(claim2BP)
	}
	if decErr != nil || len(claim2Resp.Resp.Resp.Items) != 1 {
		t.Fatalf("Claim 2 failed: decErr=%v items=%d", decErr, len(claim2Resp.Resp.Resp.Items))
	}
	got2 := claim2Resp.Resp.Resp.Items[0]
	if !bytes.Equal(got2.Payload, wantRequeuedPayload) {
		t.Fatalf("requeued payload corrupted after wire buffer overwrite: got %q want %q", got2.Payload, wantRequeuedPayload)
	}

	// Confirm lease 2 so we can CommitLease with multiple successors + KeySamples.
	confirm2Wire, err := EncodeQueueConfirmLeaseReq(QueueConfirmLeaseReq{
		Header: ClientHeader{ShardID: sid},
		Req: stqueue.ConfirmLeaseReq{
			ItemIDHash: got2.ItemIDHash,
			LeaseToken: got2.LeaseToken,
			LeaseTTLMS: 10_000,
			ClientID:   "worker-1",
		},
	})
	if err != nil {
		t.Fatalf("EncodeQueueConfirmLeaseReq(2): %v", err)
	}
	_, conf2Bytes, conf2BP, conf2Rel, rpcErr := node.HandleRPCPooled(ctx, MsgQueueConfirmLease, confirm2Wire)
	if rpcErr != nil {
		t.Fatalf("HandleRPCPooled(ConfirmLease 2): %v", rpcErr)
	}
	conf2Resp, decErr := DecodeQueueConfirmLeaseResp(conf2Bytes)
	if conf2BP != nil && conf2Rel != nil {
		conf2Rel(conf2BP)
	}
	if decErr != nil || conf2Resp.Err.Code != WireErrNone {
		t.Fatalf("ConfirmLease 2 failed: decErr=%v wireErr=%+v", decErr, conf2Resp.Err)
	}

	// CommitLease with 2 successors (exercises multi-successor obsMulti + KeySample copy).
	succ1ID := []byte("commit-succ-1")
	succ1CK := []byte("succ-ck-1")
	succ1Payload := []byte("commit-succ-1-immutable-payload")
	succ1Sample := []byte("succ-sample-alpha")
	succ2ID := []byte("commit-succ-2")
	succ2CK := []byte("succ-ck-2")
	succ2Payload := []byte("commit-succ-2-immutable-payload")
	succ2Sample := []byte("succ-sample-beta")

	commitWire, err := EncodeQueueCommitLeaseReq(QueueCommitLeaseReq{
		Header: ClientHeader{ShardID: sid},
		Req: stqueue.CommitLeaseReq{
			Ack: stqueue.AckLeaseReq{
				ItemIDHash: got2.ItemIDHash,
				LeaseToken: got2.LeaseToken,
				ClientID:   "worker-1",
			},
			Next: []stqueue.EnqueueReq{
				{
					Pointer:        ptr,
					ItemID:         succ1ID,
					GroupID:        ptr.Scope.L4,
					AtMS:           clk.NowMS(),
					ConstraintKeys: succ1CK,
					Payload:        succ1Payload,
					KeySample:      succ1Sample,
				},
				{
					Pointer:        ptr,
					ItemID:         succ2ID,
					GroupID:        ptr.Scope.L4,
					AtMS:           clk.NowMS(),
					ConstraintKeys: succ2CK,
					Payload:        succ2Payload,
					KeySample:      succ2Sample,
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("EncodeQueueCommitLeaseReq: %v", err)
	}
	_, commitRespBytes, commitBP, commitRel, rpcErr := node.HandleRPCPooled(ctx, MsgQueueCommitLease, commitWire)
	if rpcErr != nil {
		t.Fatalf("HandleRPCPooled(MsgQueueCommitLease): %v", rpcErr)
	}
	commitResp, decErr := DecodeQueueCommitLeaseResp(commitRespBytes)
	if commitBP != nil && commitRel != nil {
		commitRel(commitBP)
	}
	if decErr != nil || commitResp.Err.Code != WireErrNone || len(commitResp.Results) != 2 {
		t.Fatalf("CommitLease failed: decErr=%v wireErr=%+v results=%d", decErr, commitResp.Err, len(commitResp.Results))
	}
	for i := range commitWire {
		commitWire[i] = 0xCC
	}

	// Claim both successors and verify ItemID, ConstraintKeys, Payload are intact.
	claim3Wire, err := EncodeQueueClaimWorkNodeReq(QueueClaimWorkNodeReq{
		Req: stqueue.ClaimWorkNodeReq{
			OwnerID:     [16]byte{9, 9},
			Seq:         3,
			MaxItems:    4,
			LeaseTTLMS:  10_000,
			Provisional: true,
			LookaheadMS: 100,
		},
	})
	if err != nil {
		t.Fatalf("EncodeQueueClaimWorkNodeReq(3): %v", err)
	}
	_, claim3Bytes, claim3BP, claim3Rel, rpcErr := node.HandleRPCPooled(ctx, MsgQueueClaimWorkNode, claim3Wire)
	if rpcErr != nil {
		t.Fatalf("HandleRPCPooled(ClaimWorkNode 3): %v", rpcErr)
	}
	claim3Resp, decErr := DecodeQueueClaimWorkNodeResp(claim3Bytes)
	if claim3BP != nil && claim3Rel != nil {
		claim3Rel(claim3BP)
	}
	if decErr != nil || len(claim3Resp.Resp.Resp.Items) != 2 {
		t.Fatalf("Claim 3 failed: decErr=%v items=%d", decErr, len(claim3Resp.Resp.Resp.Items))
	}
	for _, it := range claim3Resp.Resp.Resp.Items {
		switch {
		case bytes.Equal(it.ItemID, succ1ID):
			if !bytes.Equal(it.ConstraintKeys, succ1CK) || !bytes.Equal(it.Payload, succ1Payload) {
				t.Fatalf("succ1 corrupted: ck=%q payload=%q", it.ConstraintKeys, it.Payload)
			}
		case bytes.Equal(it.ItemID, succ2ID):
			if !bytes.Equal(it.ConstraintKeys, succ2CK) || !bytes.Equal(it.Payload, succ2Payload) {
				t.Fatalf("succ2 corrupted: ck=%q payload=%q", it.ConstraintKeys, it.Payload)
			}
		default:
			t.Fatalf("unexpected successor ItemID %q", it.ItemID)
		}
	}

	// Also test single-successor CommitLease (setSingleEnqueueObs path) against buffer clobber.
	singleBase := claim3Resp.Resp.Resp.Items[0]
	confirm3Wire, err := EncodeQueueConfirmLeaseReq(QueueConfirmLeaseReq{
		Header: ClientHeader{ShardID: sid},
		Req: stqueue.ConfirmLeaseReq{
			ItemIDHash: singleBase.ItemIDHash,
			LeaseToken: singleBase.LeaseToken,
			LeaseTTLMS: 10_000,
			ClientID:   "worker-1",
		},
	})
	if err != nil {
		t.Fatalf("EncodeQueueConfirmLeaseReq(3): %v", err)
	}
	_, conf3Bytes, conf3BP, conf3Rel, rpcErr := node.HandleRPCPooled(ctx, MsgQueueConfirmLease, confirm3Wire)
	if rpcErr != nil {
		t.Fatalf("HandleRPCPooled(ConfirmLease 3): %v", rpcErr)
	}
	conf3Resp, decErr := DecodeQueueConfirmLeaseResp(conf3Bytes)
	if conf3BP != nil && conf3Rel != nil {
		conf3Rel(conf3BP)
	}
	if decErr != nil || conf3Resp.Err.Code != WireErrNone {
		t.Fatalf("ConfirmLease 3 failed: decErr=%v wireErr=%+v", decErr, conf3Resp.Err)
	}

	singleSuccID := []byte("commit-single-succ")
	singleSuccCK := []byte("single-succ-ck")
	singleSuccPayload := []byte("commit-single-succ-immutable-payload")
	singleSuccSample := []byte("succ-sample-single")
	singleCommitWire, err := EncodeQueueCommitLeaseReq(QueueCommitLeaseReq{
		Header: ClientHeader{ShardID: sid},
		Req: stqueue.CommitLeaseReq{
			Ack: stqueue.AckLeaseReq{
				ItemIDHash: singleBase.ItemIDHash,
				LeaseToken: singleBase.LeaseToken,
				ClientID:   "worker-1",
			},
			Next: []stqueue.EnqueueReq{
				{
					Pointer:        ptr,
					ItemID:         singleSuccID,
					GroupID:        ptr.Scope.L4,
					AtMS:           clk.NowMS(),
					ConstraintKeys: singleSuccCK,
					Payload:        singleSuccPayload,
					KeySample:      singleSuccSample,
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("EncodeQueueCommitLeaseReq(single): %v", err)
	}
	_, sComBytes, sComBP, sComRel, rpcErr := node.HandleRPCPooled(ctx, MsgQueueCommitLease, singleCommitWire)
	if rpcErr != nil {
		t.Fatalf("HandleRPCPooled(MsgQueueCommitLease single): %v", rpcErr)
	}
	sComResp, decErr := DecodeQueueCommitLeaseResp(sComBytes)
	if sComBP != nil && sComRel != nil {
		sComRel(sComBP)
	}
	if decErr != nil || sComResp.Err.Code != WireErrNone || len(sComResp.Results) != 1 {
		t.Fatalf("CommitLease(single) failed: decErr=%v wireErr=%+v results=%d", decErr, sComResp.Err, len(sComResp.Results))
	}
	for i := range singleCommitWire {
		singleCommitWire[i] = 0xDD
	}

	claim4Wire, err := EncodeQueueClaimWorkNodeReq(QueueClaimWorkNodeReq{
		Req: stqueue.ClaimWorkNodeReq{
			OwnerID:     [16]byte{9, 9},
			Seq:         4,
			MaxItems:    1,
			LeaseTTLMS:  10_000,
			Provisional: true,
			LookaheadMS: 100,
		},
	})
	if err != nil {
		t.Fatalf("EncodeQueueClaimWorkNodeReq(4): %v", err)
	}
	_, claim4Bytes, claim4BP, claim4Rel, rpcErr := node.HandleRPCPooled(ctx, MsgQueueClaimWorkNode, claim4Wire)
	if rpcErr != nil {
		t.Fatalf("HandleRPCPooled(ClaimWorkNode 4): %v", rpcErr)
	}
	claim4Resp, decErr := DecodeQueueClaimWorkNodeResp(claim4Bytes)
	if claim4BP != nil && claim4Rel != nil {
		claim4Rel(claim4BP)
	}
	if decErr != nil || len(claim4Resp.Resp.Resp.Items) != 1 {
		t.Fatalf("Claim 4 failed: decErr=%v items=%d", decErr, len(claim4Resp.Resp.Resp.Items))
	}
	got4 := claim4Resp.Resp.Resp.Items[0]
	if !bytes.Equal(got4.ItemID, singleSuccID) || !bytes.Equal(got4.ConstraintKeys, singleSuccCK) || !bytes.Equal(got4.Payload, singleSuccPayload) {
		t.Fatalf("single successor corrupted: id=%q ck=%q payload=%q", got4.ItemID, got4.ConstraintKeys, got4.Payload)
	}

	// Verify KeySample values stored in bucket telemetry were also copied intact.
	qg := node.QueueGroup(sid)
	pids := qg.PrimaryPartitionIDs()
	if len(pids) == 0 {
		t.Fatalf("no primary partitions on shard %d", sid)
	}
	ep, _ := qg.PartitionEpoch(pids[0])
	insp, ok, iErr := qg.InspectBucket(ctx, pids[0], ep, ptr)
	if iErr != nil || !ok {
		t.Fatalf("InspectBucket(%+v) not found (err=%v)", ptr, iErr)
	}
	foundSamples := map[string]bool{}
	for _, tk := range insp.TopKeys {
		foundSamples[string(tk.KeySample)] = true
	}
	for _, want := range []string{string(succ1Sample), string(succ2Sample), string(singleSuccSample)} {
		if !foundSamples[want] {
			t.Fatalf("expected KeySample %q in bucket telemetry TopKeys, got %+v", want, foundSamples)
		}
	}
}

func BenchmarkDecodeQueueEnqueueReq(b *testing.B) {
	wire, err := EncodeQueueEnqueueReq(sampleQueueEnqueueReq())
	if err != nil {
		b.Fatalf("EncodeQueueEnqueueReq: %v", err)
	}

	b.Run("Borrowed", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(wire)))
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := decodeQueueEnqueueReqBorrowed(wire); err != nil {
				b.Fatalf("decode: %v", err)
			}
		}
	})

	b.Run("Copying", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(wire)))
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := DecodeQueueEnqueueReq(wire); err != nil {
				b.Fatalf("decode: %v", err)
			}
		}
	})
}

func BenchmarkEncodeQueueClaimWorkNodeResp(b *testing.B) {
	payload := bytes.Repeat([]byte("claimed-item-payload-"), 128)
	resp := QueueClaimWorkNodeResp{
		Resp: stqueue.ClaimWorkNodeResp{
			ShardID:           1,
			PrimaryShardCount: 8,
			Resp: stqueue.ClaimWorkResp{
				Items: []stqueue.ClaimedItem{
					{
						ItemID:         []byte("item-1"),
						ConstraintKeys: []byte("ck-1"),
						Payload:        payload,
						ClientID:       "worker-1",
						LeaseToken:     12345,
					},
					{
						ItemID:         []byte("item-2"),
						ConstraintKeys: []byte("ck-2"),
						Payload:        payload,
						ClientID:       "worker-1",
						LeaseToken:     12346,
					},
				},
			},
		},
	}

	b.Run("Pooled", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			out, bp, err := encodeQueueClaimWorkNodeRespMaybePooled(true, resp)
			if err != nil || len(out) == 0 {
				b.Fatalf("encode: err=%v len=%d", err, len(out))
			}
			releaseBinBuf(bp)
		}
	})

	b.Run("Unpooled", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			out, err := EncodeQueueClaimWorkNodeResp(resp)
			if err != nil || len(out) == 0 {
				b.Fatalf("encode: err=%v len=%d", err, len(out))
			}
		}
	})
}
