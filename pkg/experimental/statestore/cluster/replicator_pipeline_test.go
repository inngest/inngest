package cluster_test

import (
	"bytes"
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

func TestReplicatorLargeBatchCoalescingAndSmallFrameSLA(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	mt := cluster.NewMemTransport(clk)

	const shardID = uint32(1)
	follower := cluster.NewFollower(shardID, nil, clk)
	follower.UpdateMembership(1, 1)

	var (
		mu             sync.Mutex
		batchSizes     []int
		batchByteSizes []int
		bulkCalls      int
	)
	mt.Register("node-2", func(_ context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if msgID != cluster.MsgReplBatch {
			t.Errorf("unexpected msgID %d", msgID)
			return 0, nil, cluster.ErrInvalidMessage
		}
		batch, err := cluster.DecodeReplBatch(payload)
		if err != nil {
			return 0, nil, err
		}
		if len(batch.Records) > 0 {
			mu.Lock()
			batchSizes = append(batchSizes, len(batch.Records))
			batchByteSizes = append(batchByteSizes, len(payload))
			mu.Unlock()
		}
		ack := follower.HandleBatch(batch)
		return cluster.MsgReplAck, cluster.EncodeReplAck(ack), nil
	})

	mt.SetDropHook(func(_, _ string, _ uint8, _ []byte, isBulk bool) error {
		if isBulk {
			mu.Lock()
			bulkCalls++
			mu.Unlock()
		}
		return nil
	})

	tail := cluster.NewTail(0, 0)
	// Pre-populate 512 small records (~200 B payload each -> ~120 KiB total, well
	// under MaxSmallFrameBytes = 256 KiB) BEFORE starting Replicator so the very
	// first replication batch must coalesce all 512 records into a single RPC.
	payload := bytes.Repeat([]byte("a"), 200)
	var ph uint64
	for lsn := uint64(1); lsn <= 512; lsn++ {
		rec := makeTestWALRec(shardID, 1, lsn, ph, payload)
		ph = rec.PrefixHash
		tail.Append(rec)
	}

	rep := cluster.NewReplicator(cluster.ReplicatorConfig{
		ShardID:   shardID,
		NodeID:    "node-1",
		Epoch:     1,
		Term:      1,
		Replicas:  []string{"node-1", "node-2"},
		InSync:    []string{"node-1", "node-2"},
		Clock:     clk,
		Transport: mt,
		Tail:      tail,
	})
	defer rep.Stop()
	rep.SetHeadLSN(512)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := rep.WaitCommitted(ctx, 512); err != nil {
		t.Fatalf("WaitCommitted(512): %v", err)
	}

	mu.Lock()
	firstBatchCount := 0
	if len(batchSizes) > 0 {
		firstBatchCount = batchSizes[0]
	}
	firstBatchBytes := 0
	if len(batchByteSizes) > 0 {
		firstBatchBytes = batchByteSizes[0]
	}
	gotBulk := bulkCalls
	mu.Unlock()

	if firstBatchCount != 512 {
		t.Fatalf("first batch coalesced %d records, want 512 (single RTT)", firstBatchCount)
	}
	if firstBatchBytes > cluster.MaxSmallFrameBytes {
		t.Fatalf("first batch frame size = %d, exceeds MaxSmallFrameBytes (%d)", firstBatchBytes, cluster.MaxSmallFrameBytes)
	}
	if gotBulk != 0 {
		t.Fatalf("expected 0 bulk calls for small coalesced writes, got %d", gotBulk)
	}

	// Now enqueue 2000 more small records (~466 KiB total) while partitioned so
	// they backlog, then heal and verify all batches stay <= MaxSmallFrameBytes
	// and <= 1024 records and commit cleanly in strict order.
	mt.Partition("node-1", "node-2")
	for lsn := uint64(513); lsn <= 2512; lsn++ {
		rec := makeTestWALRec(shardID, 1, lsn, ph, payload)
		ph = rec.PrefixHash
		tail.Append(rec)
	}
	rep.SetHeadLSN(2512)
	mt.Heal("node-1", "node-2")

	// Wake peer out of any backoff with a membership refresh (same epoch/term is fine,
	// or advance clock slightly so backoff fires promptly).
	done := make(chan error, 1)
	go func() {
		done <- rep.WaitCommitted(ctx, 2512)
	}()
	for {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("WaitCommitted(2512): %v", err)
			}
			goto verify
		default:
			clk.Advance(10 * time.Millisecond)
			time.Sleep(time.Millisecond)
		}
	}

verify:
	mu.Lock()
	defer mu.Unlock()
	totalRecs := 0
	maxSeenBatch := 0
	for i, sz := range batchSizes {
		totalRecs += sz
		if sz > maxSeenBatch {
			maxSeenBatch = sz
		}
		if sz > 1024 {
			t.Fatalf("batch[%d] had %d records, exceeds defaultMaxBatchRecords=1024", i, sz)
		}
		if batchByteSizes[i] > cluster.MaxSmallFrameBytes {
			t.Fatalf("batch[%d] had %d bytes, exceeds MaxSmallFrameBytes=%d", i, batchByteSizes[i], cluster.MaxSmallFrameBytes)
		}
	}
	if totalRecs < 2512 {
		t.Fatalf("total replicated records = %d, want >= 2512", totalRecs)
	}
	if maxSeenBatch <= 64 {
		t.Fatalf("max batch size = %d, expected > 64 after raising defaultMaxBatchRecords", maxSeenBatch)
	}
	if bulkCalls != 0 {
		t.Fatalf("expected 0 bulk calls for small records, got %d", bulkCalls)
	}
	_, durLSN, _, _ := follower.State()
	if durLSN != 2512 {
		t.Fatalf("follower durableLSN = %d, want 2512", durLSN)
	}
	if got := rep.CommittedLSN(); got != 2512 {
		t.Fatalf("replicator CommittedLSN = %d, want 2512", got)
	}
	if rec, ok := tail.Range(2512, 1024); !ok || len(rec) != 1 || rec[0].LSN != 2512 {
		t.Fatalf("unexpected tail tip after replication: len=%d ok=%v", len(rec), ok)
	}
	_ = wal.Record{}
}

func TestReplicatorPipeliningConcurrencyOrderAndLatency(t *testing.T) {
	const (
		shardID   = uint32(7)
		numRecs   = 12
		rpcDelay  = 10 * time.Millisecond
		batchSize = 1
	)

	runMode := func(t *testing.T, maxInFlight int, injectReorder bool) (elapsed time.Duration, maxObservedInFlight int32, needCatchupCount int32) {
		t.Helper()
		clk := sys.NewRealClock()
		mt := cluster.NewMemTransport(clk)
		follower := cluster.NewFollower(shardID, nil, clk)
		follower.UpdateMembership(1, 1)

		var (
			curInFlight atomic.Int32
			maxInF      atomic.Int32
			catchups    atomic.Int32
		)

		mt.Register("node-2", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			if msgID != cluster.MsgReplBatch {
				return 0, nil, cluster.ErrInvalidMessage
			}
			batch, err := cluster.DecodeReplBatch(payload)
			if err != nil {
				return 0, nil, err
			}
			if len(batch.Records) > 0 {
				cur := curInFlight.Add(1)
				defer curInFlight.Add(-1)
				for {
					prev := maxInF.Load()
					if cur <= prev || maxInF.CompareAndSwap(prev, cur) {
						break
					}
				}
				// Simulate network RTT + follower WAL fsync latency, and optionally
				// delay odd-LSN batches slightly longer so even-LSN batches arrive
				// out of order at Follower.HandleBatch.
				delay := rpcDelay
				if injectReorder && batch.Records[0].LSN%2 == 1 {
					delay += 6 * time.Millisecond
				}
				timer := time.NewTimer(delay)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
					return 0, nil, ctx.Err()
				}
			}
			ack := follower.HandleBatch(batch)
			if ack.NeedCatchup {
				catchups.Add(1)
			}
			return cluster.MsgReplAck, cluster.EncodeReplAck(ack), nil
		})

		tail := cluster.NewTail(0, 0)
		var ph uint64
		for lsn := uint64(1); lsn <= numRecs; lsn++ {
			rec := makeTestWALRec(shardID, 1, lsn, ph, []byte("pipeline-payload"))
			ph = rec.PrefixHash
			tail.Append(rec)
		}

		start := time.Now()
		rep := cluster.NewReplicator(cluster.ReplicatorConfig{
			ShardID:            shardID,
			NodeID:             "node-1",
			Epoch:              1,
			Term:               1,
			Replicas:           []string{"node-1", "node-2"},
			InSync:             []string{"node-1", "node-2"},
			Clock:              clk,
			Transport:          mt,
			Tail:               tail,
			MaxBatchRecords:    batchSize,
			MaxInFlightBatches: maxInFlight,
			AckTimeout:         2 * time.Second,
		})
		defer rep.Stop()
		rep.SetHeadLSN(numRecs)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := rep.WaitCommitted(ctx, numRecs); err != nil {
			t.Fatalf("WaitCommitted(%d) with maxInFlight=%d: %v", numRecs, maxInFlight, err)
		}
		elapsed = time.Since(start)

		_, durLSN, appLSN, gotPH := follower.State()
		if durLSN != numRecs || appLSN != numRecs {
			t.Fatalf("follower state = (dur=%d, app=%d), want (%d, %d)", durLSN, appLSN, numRecs, numRecs)
		}
		if gotPH != ph {
			t.Fatalf("follower prefixHash = 0x%x, want 0x%x", gotPH, ph)
		}
		if rep.CommittedLSN() != numRecs {
			t.Fatalf("replicator CommittedLSN = %d, want %d", rep.CommittedLSN(), numRecs)
		}
		return elapsed, maxInF.Load(), catchups.Load()
	}

	stopAndWaitDur, maxSW, _ := runMode(t, 1, false)
	if maxSW != 1 {
		t.Fatalf("stop-and-wait maxInFlight = %d, want 1", maxSW)
	}

	pipelinedDur, maxPipe, catchups := runMode(t, 4, true)
	if maxPipe < 2 || maxPipe > 4 {
		t.Fatalf("pipelined maxInFlight = %d, want in [2, 4]", maxPipe)
	}
	if catchups != 0 {
		t.Fatalf("out-of-order pipelined batches triggered %d NeedCatchup replies, want 0", catchups)
	}
	// With 12 batches @ 10ms each: stop-and-wait takes ~120ms, pipelined (4 in flight
	// even with +6ms reorder skew on half the batches) should be at least 30% faster.
	t.Logf("stop-and-wait=%v (maxInFlight=%d) vs pipelined=%v (maxInFlight=%d, catchups=%d)",
		stopAndWaitDur, maxSW, pipelinedDur, maxPipe, catchups)
	maxAllowed := time.Duration(float64(stopAndWaitDur) * 0.70)
	if pipelinedDur > maxAllowed {
		t.Fatalf("pipelined duration %v did not reduce latency by >=30%% vs stop-and-wait %v (maxAllowed=%v)",
			pipelinedDur, stopAndWaitDur, maxAllowed)
	}
}

func TestReplicatorPipelineAbortAndRecovery(t *testing.T) {
	t.Run("MidPipelineErrorRewindsAndAbortsLaterBatches", func(t *testing.T) {
		clk := sys.NewRealClock()
		mt := cluster.NewMemTransport(clk)
		const shardID = uint32(11)
		follower := cluster.NewFollower(shardID, nil, clk)
		follower.UpdateMembership(1, 1)

		var (
			failLSN2Once  atomic.Bool
			lsn3Cancelled atomic.Bool
			batch2Gate    = make(chan struct{})
			batch3Entered = make(chan struct{}, 4)
			failErrCount  atomic.Int32
		)
		failLSN2Once.Store(true)

		mt.Register("node-2", func(ctx context.Context, _ uint8, payload []byte) (uint8, []byte, error) {
			batch, err := cluster.DecodeReplBatch(payload)
			if err != nil {
				return 0, nil, err
			}
			if len(batch.Records) > 0 {
				first := batch.Records[0].LSN
				if first == 2 && failLSN2Once.CompareAndSwap(true, false) {
					// Wait briefly for batch 3 to be in flight concurrently, then fail batch 2.
					select {
					case <-batch3Entered:
					case <-time.After(200 * time.Millisecond):
					}
					close(batch2Gate)
					failErrCount.Add(1)
					return 0, nil, cluster.ErrPeerUnavailable
				}
				if first >= 3 && failErrCount.Load() == 0 {
					select {
					case batch3Entered <- struct{}{}:
					default:
					}
					select {
					case <-ctx.Done():
						lsn3Cancelled.Store(true)
						return 0, nil, ctx.Err()
					case <-batch2Gate:
						// Wait for generation cancel triggered by batch 2's error.
						select {
						case <-ctx.Done():
							lsn3Cancelled.Store(true)
							return 0, nil, ctx.Err()
						case <-time.After(100 * time.Millisecond):
						}
					}
				}
			}
			ack := follower.HandleBatch(batch)
			return cluster.MsgReplAck, cluster.EncodeReplAck(ack), nil
		})

		tail := cluster.NewTail(0, 0)
		var ph uint64
		for lsn := uint64(1); lsn <= 4; lsn++ {
			rec := makeTestWALRec(shardID, 1, lsn, ph, []byte("err-abort"))
			ph = rec.PrefixHash
			tail.Append(rec)
		}

		rep := cluster.NewReplicator(cluster.ReplicatorConfig{
			ShardID:            shardID,
			NodeID:             "node-1",
			Epoch:              1,
			Term:               1,
			Replicas:           []string{"node-1", "node-2"},
			InSync:             []string{"node-1", "node-2"},
			Clock:              clk,
			Transport:          mt,
			Tail:               tail,
			MaxBatchRecords:    1,
			MaxInFlightBatches: 4,
			RetryBackoff:       2 * time.Millisecond,
			AckTimeout:         time.Second,
		})
		defer rep.Stop()
		rep.SetHeadLSN(4)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := rep.WaitCommitted(ctx, 4); err != nil {
			t.Fatalf("WaitCommitted(4): %v", err)
		}
		_, durLSN, _, gotPH := follower.State()
		if durLSN != 4 || gotPH != ph {
			t.Fatalf("follower state = (dur=%d, ph=0x%x), want (4, 0x%x)", durLSN, gotPH, ph)
		}
		if !lsn3Cancelled.Load() {
			t.Fatalf("expected in-flight batch >= 3 to be cancelled when batch 2 failed")
		}
	})

	t.Run("MidPipelinePartialAckRewindsNextLSN", func(t *testing.T) {
		clk := sys.NewRealClock()
		mt := cluster.NewMemTransport(clk)
		const shardID = uint32(12)
		follower := cluster.NewFollower(shardID, nil, clk)
		follower.UpdateMembership(1, 1)

		var (
			partialOnce   atomic.Bool
			batch2Entered = make(chan struct{}, 4)
		)
		partialOnce.Store(true)

		mt.Register("node-2", func(ctx context.Context, _ uint8, payload []byte) (uint8, []byte, error) {
			batch, err := cluster.DecodeReplBatch(payload)
			if err != nil {
				return 0, nil, err
			}
			if len(batch.Records) > 0 && batch.Records[0].LSN == 1 && partialOnce.CompareAndSwap(true, false) {
				// Wait briefly so batch 2 (LSN 3..4) is already in flight.
				select {
				case <-batch2Entered:
				case <-time.After(200 * time.Millisecond):
				}
				// Persist only LSN 1 and return partial durable ack.
				partialBatch := batch
				partialBatch.Records = batch.Records[:1]
				ack := follower.HandleBatch(partialBatch)
				return cluster.MsgReplAck, cluster.EncodeReplAck(ack), nil
			}
			if len(batch.Records) > 0 && batch.Records[0].LSN == 3 {
				select {
				case batch2Entered <- struct{}{}:
				default:
				}
			}
			ack := follower.HandleBatch(batch)
			return cluster.MsgReplAck, cluster.EncodeReplAck(ack), nil
		})

		tail := cluster.NewTail(0, 0)
		var ph uint64
		for lsn := uint64(1); lsn <= 4; lsn++ {
			rec := makeTestWALRec(shardID, 1, lsn, ph, []byte("partial-ack"))
			ph = rec.PrefixHash
			tail.Append(rec)
		}

		rep := cluster.NewReplicator(cluster.ReplicatorConfig{
			ShardID:            shardID,
			NodeID:             "node-1",
			Epoch:              1,
			Term:               1,
			Replicas:           []string{"node-1", "node-2"},
			InSync:             []string{"node-1", "node-2"},
			Clock:              clk,
			Transport:          mt,
			Tail:               tail,
			MaxBatchRecords:    2,
			MaxInFlightBatches: 4,
			RetryBackoff:       2 * time.Millisecond,
			AckTimeout:         time.Second,
		})
		defer rep.Stop()
		rep.SetHeadLSN(4)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := rep.WaitCommitted(ctx, 4); err != nil {
			t.Fatalf("WaitCommitted(4): %v", err)
		}
		_, durLSN, _, gotPH := follower.State()
		if durLSN != 4 || gotPH != ph {
			t.Fatalf("follower state = (dur=%d, ph=0x%x), want (4, 0x%x)", durLSN, gotPH, ph)
		}
	})

	t.Run("MidPipelineTruncateAbortsLaterBatches", func(t *testing.T) {
		clk := sys.NewRealClock()
		mt := cluster.NewMemTransport(clk)
		const shardID = uint32(13)

		tail := cluster.NewTail(0, 0)
		var ph uint64
		recs := make([]wal.Record, 4)
		for i := range 4 {
			recs[i] = makeTestWALRec(shardID, 1, uint64(i+1), ph, []byte("trunc-pipe"))
			ph = recs[i].PrefixHash
			tail.Append(recs[i])
		}

		var (
			needTruncOnce  atomic.Bool
			blockLSN3Once  atomic.Bool
			sawTruncate    atomic.Bool
			batch3Canceled atomic.Bool
			batch2Entered  = make(chan struct{}, 4)
			durable        atomic.Uint64
		)
		needTruncOnce.Store(true)
		blockLSN3Once.Store(true)

		mt.Register("node-2", func(ctx context.Context, _ uint8, payload []byte) (uint8, []byte, error) {
			batch, err := cluster.DecodeReplBatch(payload)
			if err != nil {
				return 0, nil, err
			}
			if len(batch.Records) > 0 && batch.Records[0].LSN == 2 && needTruncOnce.CompareAndSwap(true, false) {
				select {
				case <-batch2Entered:
				case <-time.After(200 * time.Millisecond):
				}
				return cluster.MsgReplAck, cluster.EncodeReplAck(cluster.ReplAckMsg{
					ShardID:      shardID,
					Epoch:        batch.Epoch,
					Term:         batch.Term,
					OK:           false,
					NeedTruncate: true,
					LastTerm:     1,
					DurableLSN:   1,
					AppliedLSN:   1,
					PrefixHash:   recs[0].PrefixHash,
					Anchors: []cluster.LogAnchor{
						{LSN: 1, Term: 1, PrefixHash: recs[0].PrefixHash},
					},
				}), nil
			}
			if len(batch.Records) > 0 && batch.Records[0].LSN == 3 && blockLSN3Once.CompareAndSwap(true, false) {
				select {
				case batch2Entered <- struct{}{}:
				default:
				}
				<-ctx.Done()
				batch3Canceled.Store(true)
				return 0, nil, ctx.Err()
			}
			if batch.TruncateToLSN == 1 {
				sawTruncate.Store(true)
			}
			if len(batch.Records) > 0 {
				last := batch.Records[len(batch.Records)-1].LSN
				for {
					cur := durable.Load()
					if last <= cur || durable.CompareAndSwap(cur, last) {
						break
					}
				}
			}
			d := durable.Load()
			return cluster.MsgReplAck, cluster.EncodeReplAck(cluster.ReplAckMsg{
				ShardID:    shardID,
				Epoch:      batch.Epoch,
				Term:       batch.Term,
				OK:         true,
				LastTerm:   1,
				DurableLSN: d,
				AppliedLSN: d,
			}), nil
		})

		rep := cluster.NewReplicator(cluster.ReplicatorConfig{
			ShardID:            shardID,
			NodeID:             "node-1",
			Epoch:              1,
			Term:               1,
			Replicas:           []string{"node-1", "node-2"},
			InSync:             []string{"node-1", "node-2"},
			Clock:              clk,
			Transport:          mt,
			Tail:               tail,
			MaxBatchRecords:    1,
			MaxInFlightBatches: 4,
			RetryBackoff:       2 * time.Millisecond,
			AckTimeout:         time.Second,
		})
		defer rep.Stop()
		rep.SetHeadLSN(4)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := rep.WaitCommitted(ctx, 4); err != nil {
			t.Fatalf("WaitCommitted(4): %v", err)
		}
		if !sawTruncate.Load() {
			t.Fatalf("expected truncate batch to be sent after NeedTruncate")
		}
		if !batch3Canceled.Load() {
			t.Fatalf("expected pipelined batch 3 to be cancelled after NeedTruncate on batch 2")
		}
	})

	t.Run("StopUpdateMembersAndRegisterExpandingNoGoroutineLeak", func(t *testing.T) {
		clk := sys.NewRealClock()
		mt := cluster.NewMemTransport(clk)
		const shardID = uint32(14)

		var (
			activeNode2 atomic.Int32
			activeNode3 atomic.Int32
			blockNode2  atomic.Bool
			blockNode3  atomic.Bool
			node2Ready  = make(chan struct{}, 16)
			node3Ready  = make(chan struct{}, 16)
		)
		blockNode2.Store(true)
		blockNode3.Store(true)

		mt.Register("node-2", func(ctx context.Context, _ uint8, payload []byte) (uint8, []byte, error) {
			activeNode2.Add(1)
			defer activeNode2.Add(-1)
			batch, err := cluster.DecodeReplBatch(payload)
			if err != nil {
				return 0, nil, err
			}
			if blockNode2.Load() && len(batch.Records) > 0 {
				select {
				case node2Ready <- struct{}{}:
				default:
				}
				<-ctx.Done()
				return 0, nil, ctx.Err()
			}
			var last uint64
			if len(batch.Records) > 0 {
				last = batch.Records[len(batch.Records)-1].LSN
			}
			return cluster.MsgReplAck, cluster.EncodeReplAck(cluster.ReplAckMsg{
				ShardID:    shardID,
				Epoch:      batch.Epoch,
				Term:       batch.Term,
				OK:         true,
				LastTerm:   1,
				DurableLSN: last,
				AppliedLSN: last,
				BootID:     "boot-2",
			}), nil
		})
		mt.Register("node-3", func(ctx context.Context, _ uint8, _ []byte) (uint8, []byte, error) {
			activeNode3.Add(1)
			defer activeNode3.Add(-1)
			if blockNode3.Load() {
				select {
				case node3Ready <- struct{}{}:
				default:
				}
				<-ctx.Done()
				return 0, nil, ctx.Err()
			}
			return 0, nil, cluster.ErrPeerUnavailable
		})

		tail := cluster.NewTail(0, 0)
		var ph uint64
		for lsn := uint64(1); lsn <= 8; lsn++ {
			rec := makeTestWALRec(shardID, 1, lsn, ph, []byte("lifecycle-pipe"))
			ph = rec.PrefixHash
			tail.Append(rec)
		}

		rep := cluster.NewReplicator(cluster.ReplicatorConfig{
			ShardID:            shardID,
			NodeID:             "node-1",
			Epoch:              1,
			Term:               1,
			Replicas:           []string{"node-1", "node-2", "node-3"},
			InSync:             []string{"node-1", "node-2", "node-3"},
			Clock:              clk,
			Transport:          mt,
			Tail:               tail,
			MaxBatchRecords:    1,
			MaxInFlightBatches: 4,
			AckTimeout:         5 * time.Second,
		})
		rep.SetHeadLSN(8)

		waitForCount := func(ch <-chan struct{}, n int, label string) {
			deadline := time.After(3 * time.Second)
			for i := range n {
				select {
				case <-ch:
				case <-deadline:
					t.Fatalf("timed out waiting for %s (%d/%d)", label, i, n)
				}
			}
		}
		waitForCount(node2Ready, 4, "4 pipelined RPCs on node-2")
		waitForCount(node3Ready, 4, "4 pipelined RPCs on node-3")

		// 1. RegisterExpanding resets peer generation, cancelling blocked in-flight
		// RPCs on node-2 and streaming cleanly from the new fromLSN.
		blockNode2.Store(false)
		if !rep.RegisterExpanding("node-2", "boot-2", 5) {
			t.Fatalf("RegisterExpanding(node-2) returned false")
		}
		deadline := time.Now().Add(3 * time.Second)
		for rep.PeerAckedLSN("node-2") < 8 {
			if time.Now().After(deadline) {
				t.Fatalf("node-2 ackedLSN = %d, want 8 after RegisterExpanding", rep.PeerAckedLSN("node-2"))
			}
			time.Sleep(5 * time.Millisecond)
		}

		// 2. UpdateMembers removing node-3 must cancel all 4 in-flight RPCs and wait
		// for every goroutine to exit before returning.
		rep.UpdateMembers(2, 1, []string{"node-1", "node-2"}, []string{"node-1"}, nil)
		if got := activeNode3.Load(); got != 0 {
			t.Fatalf("active node-3 RPC goroutines after UpdateMembers removal = %d, want 0", got)
		}

		// 3. Re-block node-2 with new records, then Stop() must wait for all in-flight
		// RPC goroutines to exit with zero leaks.
		blockNode2.Store(true)
		for lsn := uint64(9); lsn <= 12; lsn++ {
			rec := makeTestWALRec(shardID, 1, lsn, ph, []byte("stop-pipe"))
			ph = rec.PrefixHash
			tail.Append(rec)
		}
		rep.SetHeadLSN(12)
		waitForCount(node2Ready, 4, "4 pipelined RPCs on node-2 before Stop")

		rep.Stop()
		if got := activeNode2.Load(); got != 0 {
			t.Fatalf("active node-2 RPC goroutines after Stop = %d, want 0", got)
		}
		if got := activeNode3.Load(); got != 0 {
			t.Fatalf("active node-3 RPC goroutines after Stop = %d, want 0", got)
		}
	})
}

func TestFollowerReorderWaitOutOfOrderAndTimeout(t *testing.T) {
	t.Run("Reversed4PipelinedBatchesApplyInOrder", func(t *testing.T) {
		clk := sys.NewRealClock()
		const shardID = uint32(21)
		f := cluster.NewFollower(shardID, nil, clk)
		f.UpdateMembership(1, 1)

		var ph uint64
		recs := make([]wal.Record, 4)
		prevHashes := make([]uint64, 4)
		for i := range 4 {
			prevHashes[i] = ph
			recs[i] = makeTestWALRec(shardID, 1, uint64(i+1), ph, []byte("ooo"))
			ph = recs[i].PrefixHash
		}

		acks := make([]cluster.ReplAckMsg, 4)
		var wg sync.WaitGroup
		// Launch B4, B3, B2 first, then B1 after a short delay so all 3 later batches
		// enter HandleBatch out of order and wait on orderWaitCh.
		for idx := 3; idx >= 1; idx-- {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				acks[i] = f.HandleBatch(cluster.ReplBatchMsg{
					ShardID:        shardID,
					Epoch:          1,
					Term:           1,
					PrevLSN:        uint64(i),
					PrevPrefixHash: prevHashes[i],
					Records:        []wal.Record{recs[i]},
				})
			}(idx)
		}
		time.Sleep(5 * time.Millisecond)
		acks[0] = f.HandleBatch(cluster.ReplBatchMsg{
			ShardID: shardID,
			Epoch:   1,
			Term:    1,
			Records: []wal.Record{recs[0]},
		})
		wg.Wait()

		for i, ack := range acks {
			if !ack.OK || ack.NeedCatchup {
				t.Fatalf("batch %d ack = %+v, want OK=true NeedCatchup=false", i+1, ack)
			}
		}
		_, durLSN, _, gotPH := f.State()
		if durLSN != 4 || gotPH != ph {
			t.Fatalf("follower state = (dur=%d, ph=0x%x), want (4, 0x%x)", durLSN, gotPH, ph)
		}
	})

	t.Run("SimClockDeliberateGapExpiresOnClockAdvance", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		const shardID = uint32(22)
		f := cluster.NewFollower(shardID, nil, clk)
		f.UpdateMembership(1, 1)

		ackCh := make(chan cluster.ReplAckMsg, 1)
		go func() {
			ackCh <- f.HandleBatch(cluster.ReplBatchMsg{
				ShardID: shardID,
				Epoch:   1,
				Term:    1,
				Records: []wal.Record{{
					Type:       wal.RecSaveStep,
					ShardID:    shardID,
					Term:       1,
					LSN:        10,
					PrefixHash: wal.NextPrefixHash(0, 1, 10, wal.RecSaveStep, nil),
				}},
			})
		}()
		deadline := time.Now().Add(time.Second)
		for clk.Pending() == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if clk.Pending() == 0 {
			t.Fatal("reorder waiter did not register SimClock timer")
		}
		// Must not fire early on real wall time while SimClock is frozen.
		select {
		case ack := <-ackCh:
			t.Fatalf("reorder waiter returned early while SimClock was frozen: %+v", ack)
		case <-time.After(25 * time.Millisecond):
		}

		clk.Advance(60 * time.Millisecond)
		select {
		case ack := <-ackCh:
			if ack.OK || !ack.NeedCatchup {
				t.Fatalf("expected NeedCatchup for deliberate gap, got %+v", ack)
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for SimClock-driven deliberate gap timeout")
		}
	})

	t.Run("HigherTermUpdateMembershipWakesWaiterWithErrTermStale", func(t *testing.T) {
		clk := sys.NewRealClock()
		const shardID = uint32(23)
		f := cluster.NewFollower(shardID, nil, clk)
		f.UpdateMembership(1, 1)

		done := make(chan cluster.ReplAckMsg, 1)
		go func() {
			done <- f.HandleBatch(cluster.ReplBatchMsg{
				ShardID: shardID,
				Epoch:   1,
				Term:    1,
				Records: []wal.Record{{
					Type:       wal.RecSaveStep,
					ShardID:    shardID,
					Term:       1,
					LSN:        5,
					PrefixHash: wal.NextPrefixHash(0, 1, 5, wal.RecSaveStep, nil),
				}},
			})
		}()
		time.Sleep(5 * time.Millisecond)
		f.UpdateMembership(2, 2)

		select {
		case ack := <-done:
			if ack.OK || ack.ErrMsg != cluster.ErrTermStale.Error() {
				t.Fatalf("expected ErrTermStale after term advance, got %+v", ack)
			}
		case <-time.After(time.Second):
			t.Fatal("waiter did not wake after UpdateMembership term bump")
		}
	})
}
