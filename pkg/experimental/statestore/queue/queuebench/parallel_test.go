package queuebench

import (
	"context"
	"encoding/binary"
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
)

// BenchmarkQueueParallel measures the shard's background worker without disk
// or replication delays.  each mixed worker owns one pointer so a claim cannot
// take another worker's item.
func BenchmarkQueueParallel(b *testing.B) {
	b.Run("Hot", func(b *testing.B) {
		// hot items stay in the arena.  close each shard after at most
		// 256 MiB of 4 KiB chunks so longer runs cannot exhaust memory.
		const batch = 1 << 16
		b.StopTimer()
		b.ResetTimer()
		for left := b.N; left > 0; left -= batch {
			runParallelQueue(b, 1, min(left, batch), false)
		}
	})
	for _, n := range []int{1, 4, 8} {
		b.Run(fmt.Sprintf("Mixed/%d", n), func(b *testing.B) {
			b.StopTimer()
			b.ResetTimer()
			runParallelQueue(b, n, b.N, true)
		})
	}
}

type parallelQueueTarget struct {
	ptr     queue.PointerKey
	shardID uint32
}

func parallelQueueTargets(tb testing.TB, ids []uint32, workers int, mixed bool) []parallelQueueTarget {
	tb.Helper()
	slots := cluster.NewEvenSlotTable(ids)
	targets := make([]parallelQueueTarget, workers)
	for worker := range workers {
		group := uint32(1)
		if mixed {
			group = uint32(worker + 1)
		}
		ptr := MakePointerKey(1, 1, 1, group, uint64(group), uint64(group))
		id, ok := slots.Route(cluster.QueueSlot(ptr.Scope.L4))
		if !ok {
			tb.Fatal("missing queue slot")
		}
		targets[worker] = parallelQueueTarget{ptr: ptr, shardID: id}
	}
	return targets
}

func TestParallelQueueRouting(t *testing.T) {
	ids := []uint32{1, 2, 3, 4, 5, 6, 7, 8}
	table := cluster.Table{QueueSlots: cluster.NewEvenSlotTable(ids), Shards: make(map[uint32]cluster.ShardRow)}
	for _, id := range ids {
		table.Shards[id] = cluster.ShardRow{ShardID: id, Kind: cluster.ShardKindQueue}
	}
	const workers = 64
	scopes := make(map[[16]byte]bool)
	used := make(map[uint32]bool)
	for _, target := range parallelQueueTargets(t, ids, workers, true) {
		scope := target.ptr.Scope.L4
		row, ok := table.RouteQueueGroup(scope)
		if !ok || row.ShardID != target.shardID {
			t.Fatalf("scope %x sent to shard %d, cluster returned %d", scope, target.shardID, row.ShardID)
		}
		scopes[scope] = true
		used[target.shardID] = true
	}
	if len(scopes) != workers || len(used) != len(ids) {
		t.Fatalf("mixed workload reached %d scopes and %d shards", len(scopes), len(used))
	}
}

func runParallelQueue(b *testing.B, count, jobs int, mixed bool) {
	ctx := b.Context()
	ids := make([]uint32, count)
	shards := make(map[uint32]*engine.Shard, count)
	for i := range ids {
		id := uint32(i + 1)
		ids[i] = id
		sh, err := engine.OpenShard(ctx, engine.ShardOptions{
			ShardID:       id,
			VShard:        coldqueue.VShardID(id),
			ArenaMaxBytes: engine.DefaultQueueArenaMaxBytes,
			DeferApply:    true,
		})
		if err != nil {
			b.Fatal(err)
		}
		defer sh.Close()
		shards[id] = sh
	}
	payload := make([]byte, 1200)
	workers := min(jobs, 4*runtime.GOMAXPROCS(0))
	targets := parallelQueueTargets(b, ids, workers, mixed)
	var wg sync.WaitGroup
	b.ReportAllocs()
	b.StartTimer()
	for worker, target := range targets {
		ptr, sh := target.ptr, shards[target.shardID]
		wg.Go(func() {
			// Give each worker its own cancelable context (matching per-RPC
			// contexts in TCP handlers) so workers across shards do not
			// contend on b.Context().Done()'s single internal channel lock.
			workerCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			var buf [8]byte
			// give each scope the same share of the work even when several
			// scopes route to one shard.
			for i := worker; i < jobs; i += workers {
				seq := uint64(i + 1)
				binary.LittleEndian.PutUint64(buf[:], seq)
				now := time.Now().UnixMilli()
				err := sh.WithTable(func(t *engine.Table) error {
					_, err := t.Enqueue(workerCtx, queue.EnqueueReq{
						Pointer: ptr, ItemID: buf[:], GroupID: MakeGroupID(now, seq), AtMS: now, Payload: payload,
					})
					return err
				})
				if err != nil {
					b.Error(err)
					return
				}
				if !mixed {
					continue
				}
				var claim queue.ClaimBatchResp
				err = sh.WithTable(func(t *engine.Table) error {
					var err error
					claim, err = t.ClaimBatch(workerCtx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1})
					return err
				})
				if err != nil || len(claim.Items) != 1 {
					b.Errorf("claim returned %d items, err %v", len(claim.Items), err)
					return
				}
				it := claim.Items[0]
				if err := sh.WithTable(func(t *engine.Table) error {
					return t.AckLease(workerCtx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken})
				}); err != nil {
					b.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	b.StopTimer()
}
