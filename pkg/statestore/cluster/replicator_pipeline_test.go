package cluster_test

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/cluster"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/wal"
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
