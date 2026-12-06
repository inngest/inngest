package cluster

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/statestore/kvstore"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/inngest/inngest/pkg/statestore/wal"
)

func makeInternalWALRec(shardID uint32, term, lsn, prevHash uint64, payload []byte) wal.Record {
	h := wal.NextPrefixHash(prevHash, term, lsn, wal.RecSaveStep, payload)
	return wal.Record{
		Type:       wal.RecSaveStep,
		ShardID:    shardID,
		Term:       term,
		LSN:        lsn,
		PrefixHash: h,
		Payload:    payload,
	}
}

func TestReplMemoryScalingHelpers(t *testing.T) {
	// 2 GiB container vs 128 GiB host bounds.
	if got := replNodeByteBudgetForMemory(2 << 30); got != 128<<20 {
		t.Fatalf("2GiB node repl budget = %d, want %d", got, 128<<20)
	}
	if got := replNodeByteBudgetForMemory(128 << 20); got != 16<<20 {
		t.Fatalf("128MiB node repl budget = %d, want min %d", got, 16<<20)
	}
	if got := replNodeByteBudgetForMemory(128 << 30); got != 512<<20 {
		t.Fatalf("128GiB node repl budget = %d, want max %d", got, 512<<20)
	}
	if got := replOversizedSlotsForMemory(2 << 30); got != 16 {
		t.Fatalf("2GiB oversized slots = %d, want 16", got)
	}
	if got := replOversizedSlotsForMemory(32 << 20); got != 2 {
		t.Fatalf("32MiB oversized slots = %d, want min 2", got)
	}
	if got := nodeBulkRecvBudgetForMemory(512 << 20); got != 64<<20 {
		t.Fatalf("512MiB bulk recv budget = %d, want min %d", got, 64<<20)
	}
	if got := nodeBulkRecvBudgetForMemory(128 << 30); got != 512<<20 {
		t.Fatalf("128GiB bulk recv budget = %d, want max %d", got, 512<<20)
	}
	if got := perPeerReplMaxInFlightBytesForMemory(2<<30, 128); got != 1<<20 {
		t.Fatalf("2GiB/128 shards per-peer budget = %d, want min 1MiB", got)
	}
	if got := perPeerReplMaxInFlightBytesForMemory(128<<30, 16); got != 8<<20 {
		t.Fatalf("128GiB/16 shards per-peer budget = %d, want max 8MiB", got)
	}
}

func TestRealTCPPipelinedTemporaryGapAndOverlayFullRecovery(t *testing.T) {
	t.Run("delayed predecessor over real TCP never latches needsCatchup", func(t *testing.T) {
		clk := sys.NewRealClock()
		const shardID = uint32(11)
		follower := NewFollower(shardID, nil, clk)
		follower.UpdateMembership(1, 1)

		var (
			delayedOnce    atomic.Bool
			b2Entered      = make(chan struct{}, 1)
			releaseB1      = make(chan struct{})
			catchupNotified atomic.Int32
		)

		srv := tcp.New(tcp.Config{})
		addr, err := srv.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			batch, err := DecodeReplBatch(payload)
			if err != nil {
				return 0, nil, err
			}
			// Delay the very first data batch (LSN 1) longer than the small
			// 50ms reorder wait so pipelined B2 (LSN 2) times out and retries
			// while B1 is delayed.
			if len(batch.Records) > 0 && batch.Records[0].LSN == 1 && delayedOnce.CompareAndSwap(false, true) {
				select {
				case <-b2Entered:
				case <-time.After(300 * time.Millisecond):
				}
				time.Sleep(80 * time.Millisecond)
				select {
				case <-releaseB1:
				default:
				}
			}
			if batch.Pipelined && len(batch.Records) > 0 {
				select {
				case b2Entered <- struct{}{}:
				default:
				}
			}
			ack := follower.HandleBatchWithToken(ctx, batch, follower.AbortGen())
			return MsgReplAck, EncodeReplAck(ack), nil
		})
		if err != nil {
			t.Fatalf("Listen: %v", err)
		}
		defer func() { _ = srv.Close() }()

		cli := tcp.New(tcp.Config{})
		defer func() { _ = cli.Close() }()

		tail := NewTail(0, 0)
		// Each payload is 180 KiB so every record is its own Control batch (<= 256 KiB)
		// and 4 records generate 4 pipelined Control batches!
		p180 := bytes.Repeat([]byte("x"), 180<<10)
		var ph uint64
		for lsn := uint64(1); lsn <= 4; lsn++ {
			rec := makeInternalWALRec(shardID, 1, lsn, ph, p180)
			ph = rec.PrefixHash
			tail.Append(rec)
		}

		rep := NewReplicator(ReplicatorConfig{
			ShardID:                shardID,
			NodeID:                 "node-1",
			Epoch:                  1,
			Term:                   1,
			Replicas:               []string{"node-1", "node-2"},
			InSync:                 []string{"node-1", "node-2"},
			Clock:                  clk,
			Transport:              cli,
			Tail:                   tail,
			MaxInFlightBatches:     4,
			MaxInFlightBulkBatches: 2,
			AckTimeout:             500 * time.Millisecond,
			ResolveAddr:            func(string) string { return addr },
			OnPeerNeedCatchup: func(string, ReplAckMsg) {
				catchupNotified.Add(1)
			},
		})
		defer rep.Stop()
		rep.SetHeadLSN(4)
		close(releaseB1)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := rep.WaitCommitted(ctx, 4); err != nil {
			t.Fatalf("WaitCommitted(4): %v", err)
		}
		if follower.NeedsCatchup() {
			t.Fatal("follower.NeedsCatchup() latched true on delayed pipelined predecessor")
		}
		if got := catchupNotified.Load(); got != 0 {
			t.Fatalf("OnPeerNeedCatchup called %d times, want 0", got)
		}
		_, durLSN, _, _ := follower.State()
		if durLSN != 4 {
			t.Fatalf("follower durableLSN = %d, want 4", durLSN)
		}
	})

	t.Run("ErrOverlayFull rejected predecessor over real TCP recovers without catchup", func(t *testing.T) {
		clk := sys.NewRealClock()
		const shardID = uint32(12)
		var rejectOnce atomic.Bool
		st := &overlayRejectOnceStore{
			rejectLSN: 1,
			rejectHit: &rejectOnce,
		}
		follower := NewFollower(shardID, st, clk)
		follower.UpdateMembership(1, 1)

		var catchupNotified atomic.Int32
		srv := tcp.New(tcp.Config{})
		addr, err := srv.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			batch, err := DecodeReplBatch(payload)
			if err != nil {
				return 0, nil, err
			}
			ack := follower.HandleBatchWithToken(ctx, batch, follower.AbortGen())
			return MsgReplAck, EncodeReplAck(ack), nil
		})
		if err != nil {
			t.Fatalf("Listen: %v", err)
		}
		defer func() { _ = srv.Close() }()

		cli := tcp.New(tcp.Config{})
		defer func() { _ = cli.Close() }()

		tail := NewTail(0, 0)
		p180 := bytes.Repeat([]byte("y"), 180<<10)
		var ph uint64
		for lsn := uint64(1); lsn <= 4; lsn++ {
			rec := makeInternalWALRec(shardID, 1, lsn, ph, p180)
			ph = rec.PrefixHash
			tail.Append(rec)
		}

		rep := NewReplicator(ReplicatorConfig{
			ShardID:                shardID,
			NodeID:                 "node-1",
			Epoch:                  1,
			Term:                   1,
			Replicas:               []string{"node-1", "node-2"},
			InSync:                 []string{"node-1", "node-2"},
			Clock:                  clk,
			Transport:              cli,
			Tail:                   tail,
			MaxInFlightBatches:     4,
			MaxInFlightBulkBatches: 2,
			AckTimeout:             500 * time.Millisecond,
			ResolveAddr:            func(string) string { return addr },
			OnPeerNeedCatchup: func(string, ReplAckMsg) {
				catchupNotified.Add(1)
			},
		})
		defer rep.Stop()
		rep.SetHeadLSN(4)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := rep.WaitCommitted(ctx, 4); err != nil {
			t.Fatalf("WaitCommitted(4): %v", err)
		}
		if !rejectOnce.Load() {
			t.Fatal("expected ErrOverlayFull to be injected on LSN 1")
		}
		if follower.NeedsCatchup() {
			t.Fatal("follower.NeedsCatchup() latched true after ErrOverlayFull on pipelined predecessor")
		}
		if got := catchupNotified.Load(); got != 0 {
			t.Fatalf("OnPeerNeedCatchup called %d times, want 0", got)
		}
		_, durLSN, _, _ := follower.State()
		if durLSN != 4 {
			t.Fatalf("follower durableLSN = %d, want 4", durLSN)
		}
	})
}

func TestReplicatorBulkCoalescingCapsAndReservationLifetime(t *testing.T) {
	t.Run("4x512KiB coalesces into 1 bulk batch under 4MiB/8MiB caps", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		mt := NewMemTransport(clk)
		const shardID = uint32(21)
		follower := NewFollower(shardID, nil, clk)
		follower.UpdateMembership(1, 1)

		var (
			mu         sync.Mutex
			batchRecs  []int
			bulkCalls  int
			smallCalls int
		)
		mt.Register("node-2", func(_ context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			batch, err := DecodeReplBatch(payload)
			if err != nil {
				return 0, nil, err
			}
			if len(batch.Records) > 0 {
				mu.Lock()
				batchRecs = append(batchRecs, len(batch.Records))
				mu.Unlock()
			}
			ack := follower.HandleBatch(batch)
			return MsgReplAck, EncodeReplAck(ack), nil
		})
		mt.SetDropHook(func(_, _ string, _ uint8, _ []byte, isBulk bool) error {
			mu.Lock()
			if isBulk {
				bulkCalls++
			} else {
				smallCalls++
			}
			mu.Unlock()
			return nil
		})

		tail := NewTail(16<<20, 0)
		p512 := bytes.Repeat([]byte("A"), 512<<10)
		var ph uint64
		for lsn := uint64(1); lsn <= 4; lsn++ {
			rec := makeInternalWALRec(shardID, 1, lsn, ph, p512)
			ph = rec.PrefixHash
			tail.Append(rec)
		}

		budget := NewReplByteBudget(16<<20, 4)
		rep := NewReplicator(ReplicatorConfig{
			ShardID:                shardID,
			NodeID:                 "node-1",
			Epoch:                  1,
			Term:                   1,
			Replicas:               []string{"node-1", "node-2"},
			InSync:                 []string{"node-1", "node-2"},
			Clock:                  clk,
			Transport:              mt,
			Tail:                   tail,
			MaxInFlightBatches:     4,
			MaxInFlightBulkBatches: 2,
			MaxInFlightBytes:       8 << 20,
			MaxBulkBatchBytes:      4 << 20,
			NodeByteBudget:         budget,
		})
		defer rep.Stop()
		rep.SetHeadLSN(4)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := rep.WaitCommitted(ctx, 4); err != nil {
			t.Fatalf("WaitCommitted(4): %v", err)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(batchRecs) != 1 || batchRecs[0] != 4 {
			t.Fatalf("expected 4x512KiB to coalesce into 1 batch of 4 records, got %v", batchRecs)
		}
		if bulkCalls != 1 {
			t.Fatalf("expected 1 bulk RPC call, got %d", bulkCalls)
		}
		if budget.UsedBytes() != 0 || budget.OversizedInUse() != 0 {
			t.Fatalf("budget leaked: used=%d oversized=%d", budget.UsedBytes(), budget.OversizedInUse())
		}
	})

	t.Run("1MiB MaxInFlightBytes never coalesces 4MiB and routes 3MiB record via oversizedSem", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		mt := NewMemTransport(clk)
		const shardID = uint32(22)
		follower := NewFollower(shardID, nil, clk)
		follower.UpdateMembership(1, 1)

		budget := NewReplByteBudget(16<<20, 2)
		var (
			mu                   sync.Mutex
			batchSizes           []int
			sawOversizedSlotUsed bool
		)
		mt.Register("node-2", func(_ context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			batch, err := DecodeReplBatch(payload)
			if err != nil {
				return 0, nil, err
			}
			if len(batch.Records) > 0 {
				mu.Lock()
				batchSizes = append(batchSizes, len(payload))
				if len(payload) > 2<<20 && budget.OversizedInUse() == 1 {
					sawOversizedSlotUsed = true
				}
				mu.Unlock()
			}
			ack := follower.HandleBatch(batch)
			return MsgReplAck, EncodeReplAck(ack), nil
		})

		tail := NewTail(16<<20, 0)
		p400 := bytes.Repeat([]byte("C"), 400<<10)
		var ph uint64
		// 4 records of 400 KiB: with MaxInFlightBytes = 1 MiB, at most 2 fit per batch (800 KiB <= 1 MiB).
		for lsn := uint64(1); lsn <= 4; lsn++ {
			rec := makeInternalWALRec(shardID, 1, lsn, ph, p400)
			ph = rec.PrefixHash
			tail.Append(rec)
		}
		// 5th record is a single oversized 3 MiB record (> 1 MiB MaxInFlightBytes).
		p3M := bytes.Repeat([]byte("O"), 3<<20)
		rec5 := makeInternalWALRec(shardID, 1, 5, ph, p3M)
		tail.Append(rec5)

		rep := NewReplicator(ReplicatorConfig{
			ShardID:                shardID,
			NodeID:                 "node-1",
			Epoch:                  1,
			Term:                   1,
			Replicas:               []string{"node-1", "node-2"},
			InSync:                 []string{"node-1", "node-2"},
			Clock:                  clk,
			Transport:              mt,
			Tail:                   tail,
			MaxInFlightBatches:     4,
			MaxInFlightBulkBatches: 2,
			MaxInFlightBytes:       1 << 20, // 1 MiB peer cap
			MaxBulkBatchBytes:      4 << 20, // 4 MiB bulk cap -> effective cap must be min(4M, 1M) = 1 MiB!
			NodeByteBudget:         budget,
		})
		defer rep.Stop()
		rep.SetHeadLSN(5)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := rep.WaitCommitted(ctx, 5); err != nil {
			t.Fatalf("WaitCommitted(5): %v", err)
		}

		mu.Lock()
		defer mu.Unlock()
		// Every multi-record coalesced batch (before the 3 MiB single record) must be <= 1 MiB.
		for i, sz := range batchSizes {
			if i < len(batchSizes)-1 && sz > 1<<20 {
				t.Fatalf("batch[%d] coalesced to %d bytes, exceeding MaxInFlightBytes (1 MiB)", i, sz)
			}
		}
		if !sawOversizedSlotUsed {
			t.Fatal("expected single 3 MiB oversized record to acquire bounded oversizedSem slot")
		}
		if budget.UsedBytes() != 0 || budget.OversizedInUse() != 0 {
			t.Fatalf("budget leaked after completion: used=%d oversized=%d", budget.UsedBytes(), budget.OversizedInUse())
		}
	})

	t.Run("pipeline reset holds physical and node reservations until canceled RPC releases bp", func(t *testing.T) {
		clk := sys.NewRealClock()
		mt := NewMemTransport(clk)
		const shardID = uint32(23)
		follower := NewFollower(shardID, nil, clk)
		follower.UpdateMembership(1, 1)

		entered := make(chan struct{}, 1)
		releaseBlocked := make(chan struct{})
		var blockOnce atomic.Bool

		mt.Register("node-2", func(_ context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			batch, err := DecodeReplBatch(payload)
			if err != nil {
				return 0, nil, err
			}
			if len(batch.Records) > 0 && blockOnce.CompareAndSwap(false, true) {
				entered <- struct{}{}
				// Ignore ctx cancellation to simulate a transport call whose goroutine
				// is still unwinding and hasn't released bp yet.
				<-releaseBlocked
				return 0, nil, errors.New("aborted")
			}
			ack := follower.HandleBatch(batch)
			return MsgReplAck, EncodeReplAck(ack), nil
		})

		tail := NewTail(16<<20, 0)
		p512 := bytes.Repeat([]byte("R"), 512<<10)
		rec1 := makeInternalWALRec(shardID, 1, 1, 0, p512)
		tail.Append(rec1)

		budget := NewReplByteBudget(16<<20, 4)
		rep := NewReplicator(ReplicatorConfig{
			ShardID:                shardID,
			NodeID:                 "node-1",
			Epoch:                  1,
			Term:                   1,
			Replicas:               []string{"node-1", "node-2"},
			InSync:                 []string{"node-1", "node-2"},
			Clock:                  clk,
			Transport:              mt,
			Tail:                   tail,
			MaxInFlightBatches:     4,
			MaxInFlightBulkBatches: 2,
			MaxInFlightBytes:       2 << 20,
			NodeByteBudget:         budget,
		})
		defer rep.Stop()
		rep.SetHeadLSN(1)

		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("first RPC never entered handler")
		}

		// Force a pipeline reset (RegisterExpanding bumps resetGen, triggering
		// clearInFlightLocked while the blocked RPC still holds bp).
		rep.RegisterExpanding("node-2", "", 1)
		time.Sleep(25 * time.Millisecond)

		// Verify clearInFlightLocked zeroed logical bytes while physical and
		// node byte reservations MUST STILL be held (>= 512 KiB) until the
		// canceled RPC goroutine returns and releases bp!
		if used := budget.UsedBytes(); used < 512<<10 {
			t.Fatalf("NodeByteBudget dropped to %d before canceled RPC released bp", used)
		}
		rep.mu.Lock()
		p := rep.peers["node-2"]
		rep.mu.Unlock()
		p.mu.Lock()
		logical := p.logicalInFlightBytes
		phys := p.physicalInFlightBytes
		p.mu.Unlock()
		if phys < 512<<10 {
			t.Fatalf("peer physicalInFlightBytes dropped to %d before canceled RPC released bp", phys)
		}
		_ = logical

		// Release the blocked RPC goroutine and verify clean recovery & zero leak.
		close(releaseBlocked)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := rep.WaitCommitted(ctx, 1); err != nil {
			t.Fatalf("WaitCommitted(1): %v", err)
		}
		deadline := time.Now().Add(2 * time.Second)
		for budget.UsedBytes() != 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if used := budget.UsedBytes(); used != 0 {
			t.Fatalf("NodeByteBudget leaked after completion: %d", used)
		}
	})
}

func TestReplicatorSameLanePipeliningSeparation(t *testing.T) {
	clk := sys.NewRealClock()
	mt := NewMemTransport(clk)
	const shardID = uint32(31)
	follower := NewFollower(shardID, nil, clk)
	follower.UpdateMembership(1, 1)

	var (
		mu             sync.Mutex
		inFlightCtrl   int
		inFlightBulk   int
		maxCtrlInFlight int
		maxBulkInFlight int
		mixedLanes     bool
	)
	mt.Register("node-2", func(_ context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		batch, err := DecodeReplBatch(payload)
		if err != nil {
			return 0, nil, err
		}
		if len(batch.Records) > 0 {
			isBulk := len(payload) > MaxSmallFrameBytes
			mu.Lock()
			if isBulk {
				inFlightBulk++
				if inFlightBulk > maxBulkInFlight {
					maxBulkInFlight = inFlightBulk
				}
			} else {
				inFlightCtrl++
				if inFlightCtrl > maxCtrlInFlight {
					maxCtrlInFlight = inFlightCtrl
				}
			}
			if inFlightCtrl > 0 && inFlightBulk > 0 {
				mixedLanes = true
			}
			mu.Unlock()
			time.Sleep(15 * time.Millisecond)
			mu.Lock()
			if isBulk {
				inFlightBulk--
			} else {
				inFlightCtrl--
			}
			mu.Unlock()
		}
		ack := follower.HandleBatch(batch)
		return MsgReplAck, EncodeReplAck(ack), nil
	})

	tail := NewTail(32<<20, 0)
	var ph uint64
	// 3 small Control records (180 KiB each -> 3 Control batches)
	pSmall := bytes.Repeat([]byte("s"), 180<<10)
	for lsn := uint64(1); lsn <= 3; lsn++ {
		rec := makeInternalWALRec(shardID, 1, lsn, ph, pSmall)
		ph = rec.PrefixHash
		tail.Append(rec)
	}
	// Followed by 2 large Bulk records (1.5 MiB each -> 2 Bulk batches under 2 MiB MaxBulkBatchBytes)
	pBulk := bytes.Repeat([]byte("B"), 1536<<10)
	for lsn := uint64(4); lsn <= 5; lsn++ {
		rec := makeInternalWALRec(shardID, 1, lsn, ph, pBulk)
		ph = rec.PrefixHash
		tail.Append(rec)
	}
	// Followed by 2 more small Control records
	for lsn := uint64(6); lsn <= 7; lsn++ {
		rec := makeInternalWALRec(shardID, 1, lsn, ph, pSmall)
		ph = rec.PrefixHash
		tail.Append(rec)
	}

	rep := NewReplicator(ReplicatorConfig{
		ShardID:                shardID,
		NodeID:                 "node-1",
		Epoch:                  1,
		Term:                   1,
		Replicas:               []string{"node-1", "node-2"},
		InSync:                 []string{"node-1", "node-2"},
		Clock:                  clk,
		Transport:              mt,
		Tail:                   tail,
		MaxInFlightBatches:     4,
		MaxInFlightBulkBatches: 2,
		MaxInFlightBytes:       8 << 20,
		MaxBulkBatchBytes:      2 << 20,
		AckTimeout:             500 * time.Millisecond,
	})
	defer rep.Stop()
	rep.SetHeadLSN(7)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := rep.WaitCommitted(ctx, 7); err != nil {
		t.Fatalf("WaitCommitted(7): %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if mixedLanes {
		t.Fatal("Control and Bulk batches were simultaneously in flight (lane mixing violation)")
	}
	if maxCtrlInFlight < 2 {
		t.Fatalf("expected concurrent Control pipelining (>=2), got max=%d", maxCtrlInFlight)
	}
	if maxBulkInFlight < 2 {
		t.Fatalf("expected concurrent Bulk pipelining (>=2), got max=%d", maxBulkInFlight)
	}
}

func TestReplicatorFollowerMeasuredSLA(t *testing.T) {
	newTestRep := func(clk *sim.SimClock) (*Replicator, *peerState, *atomic.Int32) {
		var slowCount atomic.Int32
		rep := NewReplicator(ReplicatorConfig{
			ShardID:                      41,
			NodeID:                       "node-1",
			Epoch:                        1,
			Term:                         1,
			Replicas:                     []string{"node-1", "node-2"},
			InSync:                       []string{"node-1", "node-2"},
			Clock:                        clk,
			Tail:                         NewTail(0, 0),
			SlowFollowerThresholdUS:      50_000, // 50 ms
			SlowFollowerDuration:         100 * time.Millisecond,
			SlowFollowerFloorBytesPerSec: DefaultSlowFollowerFloorBytesPerSec, // 64 MiB/s
			OnSlowFollower: func(string, bool, uint64) {
				slowCount.Add(1)
			},
		})
		t.Cleanup(rep.Stop)
		rep.mu.Lock()
		p := rep.peers["node-2"]
		rep.mu.Unlock()
		return rep, p, &slowCount
	}

	feedAck := func(rep *Replicator, p *peerState, lsn uint64, encodedBytes int, isPipelined bool, rawRTTUS, applyUS, queueWaitUS uint64) {
		p.mu.Lock()
		gen := p.resetGen
		p.mu.Unlock()
		ack := ReplAckMsg{
			ShardID:            41,
			Epoch:              1,
			Term:               1,
			OK:                 true,
			LastTerm:           1,
			DurableLSN:         lsn,
			AppliedLSN:         lsn,
			ApplyLatencyUS:     applyUS,
			QueueWaitLatencyUS: queueWaitUS,
		}
		b := &inFlightBatch{
			sentGen:      gen,
			term:         1,
			firstLSN:     lsn,
			lastLSN:      lsn,
			encodedBytes: encodedBytes,
			isPipelined:  isPipelined,
			rttUS:        rawRTTUS,
			respID:       MsgReplAck,
			respPayload:  EncodeReplAck(ack),
		}
		ok, _ := rep.handleDataBatchResult(p, b)
		if !ok {
			t.Fatalf("handleDataBatchResult(lsn=%d) returned false", lsn)
		}
	}

	t.Run("healthy 4-deep pipeline stays ~5ms SLA while preserving raw RTT", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		rep, p, slowCount := newTestRep(clk)

		// B1..B4: RTT=2ms, apply=3ms, 4 KiB each; queueWait = 0, 3ms, 6ms, 9ms; rawRTT = 5, 8, 11, 14ms.
		feedAck(rep, p, 1, 4<<10, false, 5_000, 3_000, 0)
		clk.Advance(1 * time.Millisecond)
		feedAck(rep, p, 2, 4<<10, true, 8_000, 3_000, 3_000)
		clk.Advance(1 * time.Millisecond)
		feedAck(rep, p, 3, 4<<10, true, 11_000, 3_000, 6_000)
		clk.Advance(1 * time.Millisecond)
		feedAck(rep, p, 4, 4<<10, true, 14_000, 3_000, 9_000)

		slaP99 := rep.FollowerAckP99US()["node-2"]
		rawP99 := rep.FollowerRawAckP99US()["node-2"]
		if slaP99 > 6_000 {
			t.Fatalf("healthy 4-deep pipeline SLA P99 inflated to %d us, want ~5000 us", slaP99)
		}
		if rawP99 < 14_000 {
			t.Fatalf("raw RTT P99 was not preserved: got %d us, want >= 14000 us", rawP99)
		}
		if slowCount.Load() != 0 {
			t.Fatalf("unexpected slow follower notification on healthy pipeline")
		}
	})

	t.Run("delayed return-path ACK on B1 does not hide slowness on B2", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		rep, p, _ := newTestRep(clk)

		// B1 delayed 50ms on return path; B2 arrived after B1 finished applying
		// so follower reports QueueWaitLatencyUS=0 while rawRTT=55ms.
		feedAck(rep, p, 1, 4<<10, false, 55_000, 3_000, 0)
		clk.Advance(50 * time.Millisecond)
		feedAck(rep, p, 2, 4<<10, true, 55_000, 3_000, 0)

		slaP99 := rep.FollowerAckP99US()["node-2"]
		if slaP99 <= 50_000 {
			t.Fatalf("delayed return path on B1 hid slowness on B2: slaP99=%d us, want > 50000 us", slaP99)
		}
	})

	t.Run("slow follower disk (51ms on 256KiB) is NOT masked below 50ms by sizeAllowanceUS", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		rep, p, slowCount := newTestRep(clk)

		// 256 KiB batch: sizeAllowance ≈ 3906 us (~4ms), rawRTT = 52ms, apply = 51ms.
		// Disk floor applied AFTER sizeAllowance: max(52000 - 3906, 51000) = 51000 > 50000!
		feedAck(rep, p, 1, 256<<10, false, 52_000, 51_000, 0)
		clk.Advance(60 * time.Millisecond)
		feedAck(rep, p, 2, 256<<10, false, 52_000, 51_000, 0)
		clk.Advance(60 * time.Millisecond)
		feedAck(rep, p, 3, 256<<10, false, 52_000, 51_000, 0)
		clk.Advance(60 * time.Millisecond)
		feedAck(rep, p, 4, 256<<10, false, 52_000, 51_000, 0)

		slaP99 := rep.FollowerAckP99US()["node-2"]
		if slaP99 != 51_000 {
			t.Fatalf("slow disk 51ms on 256KiB batch masked: slaP99=%d us, want 51000 us", slaP99)
		}
		if slowCount.Load() == 0 {
			t.Fatal("expected slow follower SLA trigger for 51ms disk apply")
		}
	})

	t.Run("healthy 256KiB Control batch gets linear wire transfer allowance", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		rep, p, slowCount := newTestRep(clk)

		// 256 KiB batch: rawRTT=10ms, apply=4ms, sizeAllowance ≈ 3906us -> max(6094, 4000) = 6094us.
		feedAck(rep, p, 1, 256<<10, false, 10_000, 4_000, 0)
		clk.Advance(10 * time.Millisecond)
		feedAck(rep, p, 2, 256<<10, false, 10_000, 4_000, 0)

		slaP99 := rep.FollowerAckP99US()["node-2"]
		if slaP99 < 6_000 || slaP99 > 6_200 {
			t.Fatalf("healthy 256KiB SLA P99 = %d us, want ~6094 us", slaP99)
		}
		if slowCount.Load() != 0 {
			t.Fatal("unexpected slow follower notification on healthy 256KiB batch")
		}
	})
}

type overlayRejectOnceStore struct {
	rejectLSN uint64
	rejectHit *atomic.Bool

	mu        sync.Mutex
	term      uint64
	durable   uint64
	applied   uint64
	committed uint64
	hash      uint64
}

func (s *overlayRejectOnceStore) ApplyReplicated(recs []wal.Record) error {
	return s.ApplyReplicatedWithCommit(recs, ^uint64(0))
}

func (s *overlayRejectOnceStore) ApplyReplicatedWithCommit(recs []wal.Record, leaderCommittedLSN uint64) error {
	if len(recs) > 0 && recs[0].LSN == s.rejectLSN && s.rejectHit.CompareAndSwap(false, true) {
		return kvstore.ErrOverlayFull
	}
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

func (s *overlayRejectOnceStore) FlushPendingReplicated() error                { return nil }
func (s *overlayRejectOnceStore) TruncateUnappliedSuffix(_, _, _ uint64) error { return nil }
func (s *overlayRejectOnceStore) WALState() (uint64, uint64, uint64, uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.term, s.durable, s.durable, s.hash
}
func (s *overlayRejectOnceStore) AppliedLSN() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.applied
}
func (s *overlayRejectOnceStore) CommittedLSN() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.committed
}
func (s *overlayRejectOnceStore) SetCommittedLSN(lsn uint64) {
	s.mu.Lock()
	s.committed = lsn
	s.mu.Unlock()
}
