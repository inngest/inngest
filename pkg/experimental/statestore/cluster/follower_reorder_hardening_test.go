package cluster

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

func TestReplCodecPipelinedAndQueueWaitBackwardCompat(t *testing.T) {
	t.Run("ReplBatchMsg emits fixed layout for Pipelined=false and Pipelined=true", func(t *testing.T) {
		base := ReplBatchMsg{
			ShardID:            7,
			Epoch:              2,
			Term:               3,
			PrevLSN:            10,
			PrevPrefixHash:     0xabc,
			LeaderCommittedLSN: 9,
			Records: []wal.Record{
				{Type: wal.RecSaveStep, ShardID: 7, Term: 3, LSN: 11, PrefixHash: 0xdef, Payload: []byte("hi")},
			},
			Pipelined: false,
		}
		encFalse := EncodeReplBatch(base)
		decFalse, err := DecodeReplBatch(encFalse)
		if err != nil {
			t.Fatalf("DecodeReplBatch(false): %v", err)
		}
		if decFalse.Pipelined {
			t.Fatal("expected Pipelined=false")
		}

		pipelined := base
		pipelined.Pipelined = true
		encTrue := EncodeReplBatch(pipelined)
		if len(encTrue) != len(encFalse) {
			t.Fatalf("expected Pipelined=false and Pipelined=true to have equal wire length: false=%d true=%d", len(encFalse), len(encTrue))
		}
		if !bytes.Equal(encTrue[:len(encTrue)-1], encFalse[:len(encFalse)-1]) {
			t.Fatal("expected Pipelined=true prefix to be byte-identical to Pipelined=false")
		}
		if encFalse[len(encFalse)-1] != 0 || encTrue[len(encTrue)-1] != 1 {
			t.Fatalf("expected trailing Pipelined byte 0 vs 1, got %d vs %d", encFalse[len(encFalse)-1], encTrue[len(encTrue)-1])
		}
		decTrue, err := DecodeReplBatch(encTrue)
		if err != nil {
			t.Fatalf("DecodeReplBatch(true): %v", err)
		}
		if !decTrue.Pipelined {
			t.Fatal("expected Pipelined=true after round-trip")
		}
	})

	t.Run("ReplAckMsg QueueWaitLatencyUS=0 keeps legacy wire format and >0 round-trips", func(t *testing.T) {
		ackZero := ReplAckMsg{
			ShardID:        3,
			Epoch:          4,
			Term:           5,
			OK:             true,
			LastTerm:       5,
			DurableLSN:     12,
			AppliedLSN:     12,
			PrefixHash:     0x999,
			ApplyLatencyUS: 1200,
			BootID:         "boot-1",
		}
		encZero := EncodeReplAck(ackZero)
		decZero, err := DecodeReplAck(encZero)
		if err != nil {
			t.Fatalf("DecodeReplAck(zero): %v", err)
		}
		if decZero.QueueWaitLatencyUS != 0 || decZero.BootID != "boot-1" {
			t.Fatalf("unexpected decZero: %+v", decZero)
		}

		ackWait := ackZero
		ackWait.QueueWaitLatencyUS = 4567
		encWait := EncodeReplAck(ackWait)
		decWait, err := DecodeReplAck(encWait)
		if err != nil {
			t.Fatalf("DecodeReplAck(wait): %v", err)
		}
		if decWait.QueueWaitLatencyUS != 4567 || decWait.ApplyLatencyUS != 1200 || decWait.BootID != "boot-1" || decWait.NeedTruncate {
			t.Fatalf("unexpected decWait: %+v", decWait)
		}

		// Also verify with empty BootID and non-empty Anchors.
		ackAnchors := ReplAckMsg{
			ShardID:            3,
			Term:               5,
			OK:                 false,
			NeedTruncate:       true,
			QueueWaitLatencyUS: 890,
			Anchors:            []LogAnchor{{LSN: 10, Term: 4, PrefixHash: 0x11}},
		}
		decAnchors, err := DecodeReplAck(EncodeReplAck(ackAnchors))
		if err != nil {
			t.Fatalf("DecodeReplAck(anchors): %v", err)
		}
		if decAnchors.QueueWaitLatencyUS != 890 || !decAnchors.NeedTruncate || len(decAnchors.Anchors) != 1 {
			t.Fatalf("unexpected decAnchors: %+v", decAnchors)
		}
	})
}

func TestFollowerReorderWaitHardeningAndAdmissionToken(t *testing.T) {
	bulkPayload := bytes.Repeat([]byte("B"), MaxSmallFrameBytes+4096)

	t.Run("parked bulk reorder waiter aborts promptly on AbortOrderWaiters without latching catchup", func(t *testing.T) {
		f := NewFollower(1, nil, sys.NewRealClock())
		// Seed LSN 1 so term=1 is established.
		h1 := wal.NextPrefixHash(0, 1, 1, wal.RecSaveStep, []byte("r1"))
		if ack := f.HandleBatch(ReplBatchMsg{
			ShardID: 1, Epoch: 1, Term: 1,
			Records: []wal.Record{{Type: wal.RecSaveStep, ShardID: 1, Term: 1, LSN: 1, PrefixHash: h1, Payload: []byte("r1")}},
		}); !ack.OK {
			t.Fatalf("seed LSN 1 failed: %+v", ack)
		}

		token := f.AbortGen()
		ackCh := make(chan ReplAckMsg, 1)
		start := time.Now()
		go func() {
			// Bulk batch at LSN 3 (gap over LSN 2) would normally wait 300ms.
			ackCh <- f.HandleBatchWithToken(context.Background(), ReplBatchMsg{
				ShardID: 1, Epoch: 1, Term: 1, Pipelined: true,
				Records: []wal.Record{{Type: wal.RecSaveStep, ShardID: 1, Term: 1, LSN: 3, PrefixHash: 0x3, Payload: bulkPayload}},
			}, token)
		}()

		// Give the goroutine a brief moment to park inside waitForReorderLocked.
		time.Sleep(15 * time.Millisecond)
		abortAt := time.Now()
		f.AbortOrderWaiters()

		select {
		case ack := <-ackCh:
			abortLatency := time.Since(abortAt)
			totalElapsed := time.Since(start)
			if ack.OK || ack.NeedCatchup {
				t.Fatalf("expected OK=false NeedCatchup=false on role change abort, got %+v", ack)
			}
			if !strings.Contains(ack.ErrMsg, "role changing") {
				t.Fatalf("unexpected ErrMsg: %q", ack.ErrMsg)
			}
			if abortLatency > 25*time.Millisecond || totalElapsed >= defaultFollowerBulkReorderWait/2 {
				t.Fatalf("bulk reorder waiter did not abort promptly: abortLatency=%v total=%v", abortLatency, totalElapsed)
			}
			if f.NeedsCatchup() {
				t.Fatal("AbortOrderWaiters must never latch f.needsCatchup")
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for aborted bulk reorder waiter")
		}
	})

	t.Run("handler paused between admission and waitForReorderLocked aborts immediately via token", func(t *testing.T) {
		f := NewFollower(1, nil, sys.NewRealClock())
		h1 := wal.NextPrefixHash(0, 1, 1, wal.RecSaveStep, []byte("r1"))
		if ack := f.HandleBatch(ReplBatchMsg{
			ShardID: 1, Epoch: 1, Term: 1,
			Records: []wal.Record{{Type: wal.RecSaveStep, ShardID: 1, Term: 1, LSN: 1, PrefixHash: h1, Payload: []byte("r1")}},
		}); !ack.OK {
			t.Fatalf("seed LSN 1 failed: %+v", ack)
		}

		// Simulate admission under token G before transition, then transition
		// bumps abortGen to G+1 BEFORE the paused handler enters HandleBatchWithToken.
		admittedToken := f.AbortGen()
		f.AbortOrderWaiters()

		start := time.Now()
		ack := f.HandleBatchWithToken(context.Background(), ReplBatchMsg{
			ShardID: 1, Epoch: 1, Term: 1, Pipelined: true,
			Records: []wal.Record{{Type: wal.RecSaveStep, ShardID: 1, Term: 1, LSN: 3, PrefixHash: 0x3, Payload: bulkPayload}},
		}, admittedToken)
		elapsed := time.Since(start)

		if ack.OK || ack.NeedCatchup {
			t.Fatalf("expected OK=false NeedCatchup=false for stale admission token, got %+v", ack)
		}
		if !strings.Contains(ack.ErrMsg, "role changing") {
			t.Fatalf("unexpected ErrMsg: %q", ack.ErrMsg)
		}
		if elapsed > 10*time.Millisecond {
			t.Fatalf("stale admission token should abort with 0ms wait, took %v", elapsed)
		}
		if f.NeedsCatchup() {
			t.Fatal("stale admission token abort must never latch f.needsCatchup")
		}
	})

	t.Run("ctx cancellation during reorder wait never latches needsCatchup", func(t *testing.T) {
		f := NewFollower(1, nil, sys.NewRealClock())
		h1 := wal.NextPrefixHash(0, 1, 1, wal.RecSaveStep, []byte("r1"))
		if ack := f.HandleBatch(ReplBatchMsg{
			ShardID: 1, Epoch: 1, Term: 1,
			Records: []wal.Record{{Type: wal.RecSaveStep, ShardID: 1, Term: 1, LSN: 1, PrefixHash: h1, Payload: []byte("r1")}},
		}); !ack.OK {
			t.Fatalf("seed LSN 1 failed: %+v", ack)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
		defer cancel()

		start := time.Now()
		ack := f.HandleBatchWithToken(ctx, ReplBatchMsg{
			ShardID: 1, Epoch: 1, Term: 1, Pipelined: false,
			Records: []wal.Record{{Type: wal.RecSaveStep, ShardID: 1, Term: 1, LSN: 3, PrefixHash: 0x3, Payload: bulkPayload}},
		}, f.AbortGen())
		elapsed := time.Since(start)

		if ack.OK || ack.NeedCatchup {
			t.Fatalf("expected OK=false NeedCatchup=false on ctx cancel, got %+v", ack)
		}
		if elapsed > 100*time.Millisecond {
			t.Fatalf("ctx cancel took too long: %v", elapsed)
		}
		if f.NeedsCatchup() {
			t.Fatal("ctx cancellation must never latch f.needsCatchup")
		}
	})

	t.Run("Pipelined=true gap timeout returns retryable error while Pipelined=false latches NeedCatchup", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		f := NewFollower(1, nil, clk)
		h1 := wal.NextPrefixHash(0, 1, 1, wal.RecSaveStep, []byte("r1"))
		if ack := f.HandleBatch(ReplBatchMsg{
			ShardID: 1, Epoch: 1, Term: 1,
			Records: []wal.Record{{Type: wal.RecSaveStep, ShardID: 1, Term: 1, LSN: 1, PrefixHash: h1, Payload: []byte("r1")}},
		}); !ack.OK {
			t.Fatalf("seed LSN 1 failed: %+v", ack)
		}

		runWithSimTimeout := func(msg ReplBatchMsg) ReplAckMsg {
			ackCh := make(chan ReplAckMsg, 1)
			go func() {
				ackCh <- f.HandleBatchWithToken(context.Background(), msg, f.AbortGen())
			}()
			deadline := time.Now().Add(time.Second)
			for clk.Pending() == 0 && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if clk.Pending() == 0 {
				t.Fatal("reorder waiter did not schedule SimClock timer")
			}
			clk.Advance(defaultFollowerReorderWait)
			select {
			case ack := <-ackCh:
				return ack
			case <-time.After(time.Second):
				t.Fatal("timed out waiting for SimClock-driven reorder timeout")
				return ReplAckMsg{}
			}
		}

		// Pipelined=true batch with missing LSN 2 times out without latching needsCatchup.
		ackPipe := runWithSimTimeout(ReplBatchMsg{
			ShardID: 1, Epoch: 1, Term: 1, Pipelined: true,
			Records: []wal.Record{{Type: wal.RecSaveStep, ShardID: 1, Term: 1, LSN: 3, PrefixHash: 0x3, Payload: []byte("r3")}},
		})
		if ackPipe.OK || ackPipe.NeedCatchup {
			t.Fatalf("expected Pipelined=true gap to return OK=false NeedCatchup=false, got %+v", ackPipe)
		}
		if f.NeedsCatchup() {
			t.Fatal("Pipelined=true gap timeout must NOT latch f.needsCatchup")
		}

		// Non-pipelined head batch (Pipelined=false) with genuine gap MUST still latch NeedCatchup=true.
		ackHead := runWithSimTimeout(ReplBatchMsg{
			ShardID: 1, Epoch: 1, Term: 1, Pipelined: false,
			Records: []wal.Record{{Type: wal.RecSaveStep, ShardID: 1, Term: 1, LSN: 3, PrefixHash: 0x3, Payload: []byte("r3")}},
		})
		if ackHead.OK || !ackHead.NeedCatchup {
			t.Fatalf("expected Pipelined=false deliberate gap to return NeedCatchup=true, got %+v", ackHead)
		}
		if !f.NeedsCatchup() {
			t.Fatal("Pipelined=false deliberate gap must latch f.needsCatchup")
		}
	})

	t.Run("QueueWaitLatencyUS accurately reports wait before ApplyReplicatedWithCommit", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		st := &clockAdvancingStore{
			clk:          clk,
			applyAdvance: 3 * time.Millisecond,
			enteredB1:    make(chan struct{}, 1),
			releaseB1:    make(chan struct{}),
		}
		f := NewFollower(1, st, clk)

		h1 := wal.NextPrefixHash(0, 1, 1, wal.RecSaveStep, []byte("r1"))
		h2 := wal.NextPrefixHash(h1, 1, 2, wal.RecSaveStep, []byte("r2"))

		ack1Ch := make(chan ReplAckMsg, 1)
		go func() {
			ack1Ch <- f.HandleBatchWithToken(context.Background(), ReplBatchMsg{
				ShardID: 1, Epoch: 1, Term: 1,
				Records: []wal.Record{{Type: wal.RecSaveStep, ShardID: 1, Term: 1, LSN: 1, PrefixHash: h1, Payload: []byte("r1")}},
			}, f.AbortGen())
		}()
		<-st.enteredB1

		// launch B2 while B1 owns f.mu inside ApplyReplicatedWithCommit.
		ack2Ch := make(chan ReplAckMsg, 1)
		go func() {
			ack2Ch <- f.HandleBatchWithToken(context.Background(), ReplBatchMsg{
				ShardID: 1, Epoch: 1, Term: 1, PrevLSN: 1, PrevPrefixHash: h1, Pipelined: true,
				Records: []wal.Record{{Type: wal.RecSaveStep, ShardID: 1, Term: 1, LSN: 2, PrefixHash: h2, Payload: []byte("r2")}},
			}, f.AbortGen())
		}()

		// Give B2 time to record enterMono and block on f.mu.Lock(), then
		// advance clock 7ms while B1 is applying and release B1.
		time.Sleep(15 * time.Millisecond)
		clk.Advance(7 * time.Millisecond)
		close(st.releaseB1)

		ack1 := <-ack1Ch
		ack2 := <-ack2Ch
		if !ack1.OK || !ack2.OK {
			t.Fatalf("expected both batches OK, got ack1=%+v ack2=%+v", ack1, ack2)
		}
		if ack1.QueueWaitLatencyUS != 0 {
			t.Fatalf("expected B1 QueueWaitLatencyUS=0, got %d", ack1.QueueWaitLatencyUS)
		}
		// B2 recorded enterMono before clk.Advance(7ms) + B1's 3ms applyAdvance = 10ms = 10000us.
		if ack2.QueueWaitLatencyUS < 7000 {
			t.Fatalf("expected B2 QueueWaitLatencyUS >= 7000us, got %d", ack2.QueueWaitLatencyUS)
		}
		if ack2.ApplyLatencyUS != 3000 {
			t.Fatalf("expected B2 ApplyLatencyUS = 3000us, got %d", ack2.ApplyLatencyUS)
		}
	})

	t.Run("non-pipelined batch omits QueueWaitLatencyUS for legacy wire compatibility", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		st := &clockAdvancingStore{
			clk:          clk,
			applyAdvance: 2 * time.Millisecond,
			enteredB1:    make(chan struct{}, 1),
			releaseB1:    make(chan struct{}),
		}
		f := NewFollower(1, st, clk)

		h1 := wal.NextPrefixHash(0, 1, 1, wal.RecSaveStep, []byte("r1"))
		h2 := wal.NextPrefixHash(h1, 1, 2, wal.RecSaveStep, []byte("r2"))

		ack1Ch := make(chan ReplAckMsg, 1)
		go func() {
			ack1Ch <- f.HandleBatchWithToken(context.Background(), ReplBatchMsg{
				ShardID: 1, Epoch: 1, Term: 1,
				Records: []wal.Record{{Type: wal.RecSaveStep, ShardID: 1, Term: 1, LSN: 1, PrefixHash: h1, Payload: []byte("r1")}},
			}, f.AbortGen())
		}()
		<-st.enteredB1

		// launch B2 with Pipelined=false while B1 owns f.mu (simulating a
		// legacy primary that expects no trailing QueueWaitLatencyUS bytes).
		ack2Ch := make(chan ReplAckMsg, 1)
		go func() {
			ack2Ch <- f.HandleBatchWithToken(context.Background(), ReplBatchMsg{
				ShardID: 1, Epoch: 1, Term: 1, PrevLSN: 1, PrevPrefixHash: h1, Pipelined: false,
				Records: []wal.Record{{Type: wal.RecSaveStep, ShardID: 1, Term: 1, LSN: 2, PrefixHash: h2, Payload: []byte("r2")}},
			}, f.AbortGen())
		}()

		time.Sleep(15 * time.Millisecond)
		clk.Advance(7 * time.Millisecond)
		close(st.releaseB1)

		ack1 := <-ack1Ch
		ack2 := <-ack2Ch
		if !ack1.OK || !ack2.OK {
			t.Fatalf("expected both batches OK, got ack1=%+v ack2=%+v", ack1, ack2)
		}
		if ack2.QueueWaitLatencyUS != 0 {
			t.Fatalf("non-pipelined batch must omit QueueWaitLatencyUS for rolling-upgrade wire compat, got %d", ack2.QueueWaitLatencyUS)
		}

		// Verify wire encoding matches zero QueueWaitLatencyUS with fixed layout
		// (so future trailing extensions can be safely appended).
		encActual := EncodeReplAck(ack2)
		zeroWait := ack2
		zeroWait.QueueWaitLatencyUS = 0
		encZeroWait := EncodeReplAck(zeroWait)
		if !bytes.Equal(encActual, encZeroWait) {
			t.Fatalf("non-pipelined ack wire bytes diverged from zero-wait format: len=%d vs %d", len(encActual), len(encZeroWait))
		}
		withWait := ack2
		withWait.QueueWaitLatencyUS = 7000
		encWithWait := EncodeReplAck(withWait)
		if len(encActual) != len(encWithWait) {
			t.Fatalf("expected fixed-layout encoding length (%d bytes) to equal with-wait encoding (%d bytes)", len(encActual), len(encWithWait))
		}
	})
}

func TestReplicaModeInitBindsAbortGenAndAbortsBulkReorderWaiter(t *testing.T) {
	clk := sys.NewRealClock()
	walFS := sim.NewSimFS(sim.NewRand(1))
	coldFS := sim.NewSimFS(sim.NewRand(2))
	w, err := wal.Open(walFS,
		wal.WithClock(clk),
		wal.WithPerShardLSN(true),
		wal.WithSegmentBytes(64<<10),
	)
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	walCoord := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = walCoord.Close() }()

	eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxOverflowBytes(16<<20),
		engine.WithMaxRuns(128),
		engine.WithColdStore(coldFS, cold.WithSyncIO(true)),
		engine.WithSharedWAL(walCoord),
		engine.WithCommitTracking(true),
		engine.WithStartFenced(true),
		engine.WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	mt := NewMemTransport(clk)
	rep, err := NewReplica(ReplicaConfig{
		ShardID:   1,
		Kind:      ShardKindRun,
		NodeID:    "node-2",
		BootID:    "boot-2",
		SelfAddr:  "node-2:9000",
		Clock:     clk,
		WALCoord:  walCoord,
		Transport: mt.Client("node-2:9000"),
		Engine:    eng,
	})
	if err != nil {
		t.Fatalf("NewReplica: %v", err)
	}
	defer rep.Stop()

	// ModeInit must publish a non-zero batchAbortGen so MsgReplBatch admitted
	// while in ModeInit is bound to AbortOrderWaiters().
	ps := rep.primarySnap.Load()
	if ps == nil || ps.mode != ModeInit {
		t.Fatalf("expected ModeInit snapshot, got %+v", ps)
	}
	if ps.batchAbortGen == 0 {
		t.Fatal("ModeInit published batchAbortGen=0, bypassing AbortOrderWaiters()")
	}

	// Seed LSN 1 while in ModeInit so term=1 and durableLSN=1 are established.
	tbPayload := wal.EncodeTermBarrier(wal.TermBarrierPayload{Term: 1})
	h1 := wal.NextPrefixHash(0, 1, 1, wal.RecTermBarrier, tbPayload)
	seedBytes := EncodeReplBatch(ReplBatchMsg{
		ShardID: 1, Epoch: 1, Term: 1,
		Records: []wal.Record{{Type: wal.RecTermBarrier, ShardID: 1, Term: 1, LSN: 1, PrefixHash: h1, Payload: tbPayload}},
	})
	respID, respBytes, err := rep.HandleRPC(context.Background(), MsgReplBatch, seedBytes)
	if err != nil || respID != MsgReplAck {
		t.Fatalf("seed ModeInit batch RPC failed: respID=%d err=%v", respID, err)
	}
	seedAck, err := DecodeReplAck(respBytes)
	if err != nil || !seedAck.OK {
		t.Fatalf("seed ModeInit batch ack failed: ack=%+v err=%v", seedAck, err)
	}

	// Send a pipelined bulk batch at LSN 3 (gap over LSN 2) while still in ModeInit.
	// Without a live batchAbortGen, this would park for 300ms through promotion.
	bulkPayload := bytes.Repeat([]byte("M"), MaxSmallFrameBytes+4096)
	gapBytes := EncodeReplBatch(ReplBatchMsg{
		ShardID: 1, Epoch: 1, Term: 1, Pipelined: true,
		Records: []wal.Record{{Type: wal.RecSaveStep, ShardID: 1, Term: 1, LSN: 3, PrefixHash: 0x3, Payload: bulkPayload}},
	})
	ackCh := make(chan ReplAckMsg, 1)
	errCh := make(chan error, 1)
	start := time.Now()
	go func() {
		id, b, rErr := rep.HandleRPC(context.Background(), MsgReplBatch, gapBytes)
		if rErr != nil {
			errCh <- rErr
			return
		}
		if id != MsgReplAck {
			errCh <- context.DeadlineExceeded
			return
		}
		ack, dErr := DecodeReplAck(b)
		if dErr != nil {
			errCh <- dErr
			return
		}
		ackCh <- ack
	}()

	// Give the goroutine a moment to park inside waitForReorderLocked, then
	// transition the ModeInit replica to Primary via table update.
	time.Sleep(15 * time.Millisecond)
	abortAt := time.Now()
	tbl := &Table{
		Version: 1,
		Nodes: map[string]NodeRow{
			"node-2": {ID: "node-2", Addr: "node-2:9000", BootID: "boot-2"},
		},
		Shards: map[uint32]ShardRow{
			1: {
				ShardID:       1,
				Kind:          ShardKindRun,
				Epoch:         2,
				Term:          2,
				Primary:       "node-2",
				PrimaryBootID: "boot-2",
				Replicas:      []string{"node-2"},
				InSync:        []string{"node-2"},
			},
		},
	}
	go func() {
		_ = rep.ApplyTable(context.Background(), tbl)
	}()

	select {
	case rErr := <-errCh:
		t.Fatalf("gap HandleRPC returned error: %v", rErr)
	case ack := <-ackCh:
		abortLatency := time.Since(abortAt)
		totalElapsed := time.Since(start)
		if ack.OK || ack.NeedCatchup {
			t.Fatalf("expected OK=false NeedCatchup=false on ModeInit->Primary transition, got %+v", ack)
		}
		if !strings.Contains(ack.ErrMsg, "role changing") {
			t.Fatalf("unexpected ErrMsg: %q", ack.ErrMsg)
		}
		if abortLatency > 50*time.Millisecond || totalElapsed >= defaultFollowerBulkReorderWait/2 {
			t.Fatalf("ModeInit bulk reorder waiter did not abort promptly on promotion: abortLatency=%v total=%v", abortLatency, totalElapsed)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for ModeInit bulk reorder waiter to abort")
	}
}

type clockAdvancingStore struct {
	clk          *sim.SimClock
	applyAdvance time.Duration
	enteredB1    chan struct{}
	releaseB1    chan struct{}

	mu        sync.Mutex
	term      uint64
	durable   uint64
	applied   uint64
	committed uint64
	hash      uint64
}

func (s *clockAdvancingStore) ApplyReplicated(recs []wal.Record) error {
	return s.ApplyReplicatedWithCommit(recs, ^uint64(0))
}

func (s *clockAdvancingStore) ApplyReplicatedWithCommit(recs []wal.Record, leaderCommittedLSN uint64) error {
	if len(recs) > 0 && recs[0].LSN == 1 {
		s.enteredB1 <- struct{}{}
		<-s.releaseB1
	}
	s.clk.Advance(s.applyAdvance)
	s.mu.Lock()
	for _, r := range recs {
		s.term = r.Term
		s.durable = r.LSN
		s.applied = r.LSN
		s.hash = r.PrefixHash
	}
	if leaderCommittedLSN < s.applied && leaderCommittedLSN > s.committed {
		s.committed = leaderCommittedLSN
	}
	s.mu.Unlock()
	return nil
}

func (s *clockAdvancingStore) FlushPendingReplicated() error                { return nil }
func (s *clockAdvancingStore) TruncateUnappliedSuffix(_, _, _ uint64) error { return nil }
func (s *clockAdvancingStore) WALState() (uint64, uint64, uint64, uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.term, s.durable, s.durable, s.hash
}
func (s *clockAdvancingStore) AppliedLSN() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.applied
}
func (s *clockAdvancingStore) CommittedLSN() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.committed
}
func (s *clockAdvancingStore) SetCommittedLSN(lsn uint64) {
	s.mu.Lock()
	s.committed = lsn
	s.mu.Unlock()
}
