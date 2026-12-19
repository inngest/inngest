package engine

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

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func TestDefaultBudgetConstants(t *testing.T) {
	require.Equal(t, int64(1<<30), DefaultQueueArenaMaxBytes)
	require.Equal(t, 500_000, DefaultReadyHubMaxEntries)
	require.Equal(t, 2_500, DefaultReadyHubMaxEntriesPerScope)
	require.Equal(t, 10_000, DefaultReadyHubMaxEntriesPerL1)
}

func TestTinyArenaCapSpillAndRecover(t *testing.T) {
	ctx := context.Background()
	const tinyCap int64 = 1 << 20 // 1 MiB off-heap arena cap

	coldIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/budget-tiny-arena-coldidx",
		FS:            vfs.NewMem(),
		MemTableBytes: 256 << 10,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = coldIdx.Close() })

	_, _, clk, _, _, _, sh := openTestShardEnv(t, 6501, true, func(o *ShardOptions) {
		o.ColdIndex = coldIdx
		o.AutoPersistInWAL = true
		o.ArenaMaxBytes = tinyCap
		o.MaxHotDRAMBytes = tinyCap
		o.MaxKHot = 16
		o.MinKHot = 1
	})

	tbl := sh.Table()
	require.NotNil(t, tbl)
	require.Equal(t, tinyCap, sh.ArenaMaxBytes())
	require.Equal(t, tinyCap, tbl.ArenaMaxBytes())

	// Enqueue 220 items x ~14 KiB (each uses a 16 KiB class-4 chunk => ~3.5 MiB total,
	// >3.4x the 1 MiB arena cap) across 8 pointers to force repeated arena-cap spills.
	const (
		numPtrs        = 8
		itemsPerPtr    = 28
		payloadByteLen = 14 << 10
	)
	nowMS := clk.NowMS()
	gid := makeULIDGroupID(nowMS, 1)
	expected := make(map[string][]byte, numPtrs*itemsPerPtr)
	ptrs := make([]queue.PointerKey, numPtrs)
	for p := 0; p < numPtrs; p++ {
		ptrs[p] = makeScopedPointer(uint32(p+1), 1, uint64(p+1))
	}

	for i := 0; i < itemsPerPtr; i++ {
		for p := 0; p < numPtrs; p++ {
			id := fmt.Sprintf("tiny-p%d-i%03d", p, i)
			pl := bytes.Repeat([]byte{byte((p*31 + i) & 0xFF)}, payloadByteLen)
			expected[id] = pl
			resp, enqErr := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptrs[p],
				ItemID:  []byte(id),
				GroupID: gid,
				AtMS:    nowMS - 1000 + int64(i),
				Payload: pl,
			})
			require.NoError(t, enqErr, "enqueue %s must spill cleanly without OOM stall", id)
			require.Greater(t, resp.LSN, uint64(0))
			require.LessOrEqual(t, tbl.ArenaAllocatedBytes(), tinyCap,
				"allocated arena bytes must stay within tiny cap")
		}
	}

	st := tbl.Stats()
	require.Greater(t, st.ColdItemCount, int64(0), "tiny arena cap must spill backlog to cold storage")
	require.Equal(t, int64(len(expected)), st.BacklogSize)

	// Drain every pointer via ClaimBatch + AckLease and verify exact payload integrity.
	claimed := make(map[string]struct{}, len(expected))
	owner := [16]byte{6, 5, 1}
	for _, ptr := range ptrs {
		for {
			resp, cErr := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:  ptr,
				MaxItems: 8,
				OwnerID:  owner,
			})
			require.NoError(t, cErr)
			if len(resp.Items) == 0 {
				break
			}
			for _, it := range resp.Items {
				id := string(it.ItemID)
				want, ok := expected[id]
				require.True(t, ok, "unexpected claimed item %q", id)
				require.Equal(t, want, it.Payload, "payload corruption on %q", id)
				_, dup := claimed[id]
				require.False(t, dup, "duplicate claim on %q", id)
				claimed[id] = struct{}{}
				require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
					ItemIDHash: it.ItemIDHash,
					LeaseToken: it.LeaseToken,
				}))
			}
		}
	}

	require.Len(t, claimed, len(expected), "every enqueued item must be recovered and acked")
	require.Equal(t, int64(0), tbl.Stats().BacklogSize)
	require.Equal(t, int64(0), tbl.ArenaAllocatedBytes())
}

func TestDynamicSetArenaMaxBytesTightening(t *testing.T) {
	ctx := context.Background()
	const (
		initialCap   int64 = 16 << 20 // 16 MiB
		tightenedCap int64 = 2 << 20  // 2 MiB
	)

	coldIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/budget-dynamic-cap-coldidx",
		FS:            vfs.NewMem(),
		MemTableBytes: 256 << 10,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = coldIdx.Close() })

	_, _, clk, _, _, _, sh := openTestShardEnv(t, 6502, true, func(o *ShardOptions) {
		o.ColdIndex = coldIdx
		o.AutoPersistInWAL = true
		o.ArenaMaxBytes = initialCap
		o.MaxHotDRAMBytes = initialCap
		o.MaxKHot = 128
		o.MinKHot = 2
	})

	tbl := sh.Table()
	require.NotNil(t, tbl)
	require.Equal(t, initialCap, sh.ArenaMaxBytes())
	require.Equal(t, initialCap, tbl.MaxHotDRAMBytes())

	// Populate ~4.5 MiB of live hot items (288 x 16 KiB chunks) while cap is 16 MiB.
	const (
		numPtrs        = 6
		initialPerPtr  = 48
		payloadByteLen = 14 << 10
	)
	nowMS := clk.NowMS()
	gid := makeULIDGroupID(nowMS, 2)
	expected := make(map[string][]byte, numPtrs*(initialPerPtr+16))
	ptrs := make([]queue.PointerKey, numPtrs)
	for p := 0; p < numPtrs; p++ {
		ptrs[p] = makeScopedPointer(uint32(10+p), 1, uint64(p+1))
	}

	for p := 0; p < numPtrs; p++ {
		for i := 0; i < initialPerPtr; i++ {
			id := fmt.Sprintf("pre-p%d-i%03d", p, i)
			pl := bytes.Repeat([]byte{byte((p*17 + i + 1) & 0xFF)}, payloadByteLen)
			expected[id] = pl
			_, enqErr := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptrs[p],
				ItemID:  []byte(id),
				GroupID: gid,
				AtMS:    nowMS - 2000 + int64(i),
				Payload: pl,
			})
			require.NoError(t, enqErr)
		}
	}

	allocBeforeTighten := tbl.ArenaAllocatedBytes()
	require.Greater(t, allocBeforeTighten, tightenedCap,
		"test requires live allocations (%d) > tightened cap (%d)", allocBeforeTighten, tightenedCap)

	// Tighten cap dynamically from 16 MiB down to 2 MiB while hot items remain live.
	sh.SetArenaMaxBytes(tightenedCap)
	require.Equal(t, tightenedCap, sh.ArenaMaxBytes())
	require.Equal(t, tightenedCap, tbl.ArenaMaxBytes())
	require.Equal(t, tightenedCap, tbl.MaxHotDRAMBytes())
	require.Equal(t, int64(0), tbl.arena.AvailableBytes(),
		"AvailableBytes must clamp to 0 when live allocations exceed tightened cap")
	require.Equal(t, tbl.minKHot, tbl.AdaptiveKHot(),
		"AdaptiveKHot must drop to MinKHot immediately under tightened budget")

	// Spot-check a pre-existing hot item is still completely intact after tightening.
	sampleID := "pre-p0-i000"
	gotSample, gErr := sh.GetItem(ctx, queue.HashItemID([]byte(sampleID)))
	require.NoError(t, gErr)
	require.Equal(t, expected[sampleID], gotSample.Payload)

	// Concurrently adjust arena cap within [1.5 MiB, 2 MiB] while enqueuing more
	// items to exercise spill-on-tighten + race freedom.
	var capWG sync.WaitGroup
	stopCap := make(chan struct{})
	capWG.Add(1)
	go func() {
		defer capWG.Done()
		for {
			select {
			case <-stopCap:
				return
			default:
				sh.SetArenaMaxBytes(tightenedCap - (256 << 10))
				_ = tbl.AdaptiveKHot()
				_ = tbl.arena.AvailableBytes()
				sh.SetArenaMaxBytes(tightenedCap)
			}
		}
	}()

	for p := 0; p < numPtrs; p++ {
		for i := 0; i < 16; i++ {
			id := fmt.Sprintf("post-p%d-i%03d", p, i)
			pl := bytes.Repeat([]byte{byte((p*29 + i + 7) & 0xFF)}, payloadByteLen)
			expected[id] = pl
			_, enqErr := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptrs[p],
				ItemID:  []byte(id),
				GroupID: gid,
				AtMS:    nowMS - 1000 + int64(i),
				Payload: pl,
			})
			require.NoError(t, enqErr, "enqueue %s after tightening must spill cleanly", id)
		}
	}
	close(stopCap)
	capWG.Wait()
	sh.SetArenaMaxBytes(tightenedCap)

	require.Greater(t, tbl.Stats().ColdItemCount, int64(0),
		"tightening cap + enqueues must spill hot items to cold storage")
	require.LessOrEqual(t, tbl.ArenaAllocatedBytes(), tightenedCap,
		"after spilling for headroom, live arena bytes must drop within tightened cap")

	// Drain every single item (pre- and post-tightening) and verify exact integrity.
	claimed := make(map[string]struct{}, len(expected))
	owner := [16]byte{6, 5, 2}
	for _, ptr := range ptrs {
		for {
			resp, cErr := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:  ptr,
				MaxItems: 16,
				OwnerID:  owner,
			})
			require.NoError(t, cErr)
			if len(resp.Items) == 0 {
				break
			}
			for _, it := range resp.Items {
				id := string(it.ItemID)
				want, ok := expected[id]
				require.True(t, ok, "unexpected item %q", id)
				require.Equal(t, want, it.Payload, "corrupted payload for %q", id)
				_, dup := claimed[id]
				require.False(t, dup, "duplicate claim for %q", id)
				claimed[id] = struct{}{}
				require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
					ItemIDHash: it.ItemIDHash,
					LeaseToken: it.LeaseToken,
				}))
			}
		}
	}

	require.Len(t, claimed, len(expected))
	require.Equal(t, int64(0), tbl.ArenaAllocatedBytes())
	require.Equal(t, int64(0), tbl.Stats().BacklogSize)

	// Reclaim empty slabs after full drain; mapped bytes must remain bounded.
	tbl.arena.ReclaimEmptySlabs(0)
	require.LessOrEqual(t, tbl.arena.MappedBytes(), int64(arenaMaxWarmEmptySlabsPerClass)*int64(slabSizeForClass(4)))
}

func TestTinyReadyHubBoundedRotationRecovery(t *testing.T) {
	ctx := context.Background()
	var hub *ReadyHub

	_, _, clk, _, _, _, sh := openTestShardEnv(t, 6503, true, func(o *ShardOptions) {
		hub = NewReadyHubWithOptions(ReadyHubOptions{
			Clock:                    o.Clock,
			TopN:                     4,
			ScopeCap:                 2,
			MaxEntries:               4,
			MaxEntriesPerScope:       2,
			OverflowProbeInterval:    2,
			RotationDispatchInterval: 2,
		})
		t.Cleanup(hub.Close)
		o.Observer = hub
		o.AutoPersistInWAL = true
	})

	tbl := sh.Table()
	require.NotNil(t, tbl)
	require.Equal(t, 4, hub.MaxEntries())
	require.Equal(t, 2, hub.MaxEntriesPerScope())

	// Enqueue 6 scopes x 4 pointers x 2 items = 48 items (>6x hub global cap 4,
	// 2x per-scope cap 2).
	const (
		numScopes      = 6
		ptrsPerScope   = 4
		itemsPerPtr    = 2
		totalItemCount = numScopes * ptrsPerScope * itemsPerPtr
	)
	nowMS := clk.NowMS()
	gid := makeULIDGroupID(nowMS, 3)
	expected := make(map[string]struct{}, totalItemCount)

	for s := uint32(1); s <= numScopes; s++ {
		for p := uint64(1); p <= ptrsPerScope; p++ {
			ptr := makeScopedPointer(s, 1, p)
			for i := 0; i < itemsPerPtr; i++ {
				id := fmt.Sprintf("hub-s%d-p%d-i%d", s, p, i)
				expected[id] = struct{}{}
				_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptr,
					ItemID:  []byte(id),
					GroupID: gid,
					AtMS:    nowMS - 500 + int64(s*10) + int64(p) + int64(i),
					Payload: []byte(id),
				})
				require.NoError(t, err)
				require.LessOrEqual(t, hub.Len(), 4, "ReadyHub entry count must stay <= MaxEntries(4)")
			}
		}
	}

	require.True(t, hub.IsOverflowed(), "24 ready pointers must overflow MaxEntries=4")
	require.NoError(t, hub.VerifyInvariants())

	deps := ClaimWorkDeps{
		Hub:   hub,
		Clock: clk,
		WithTable: func(fn func(*Table) error) error {
			return sh.WithTable(fn)
		},
	}

	claimed := make(map[string]struct{}, totalItemCount)
	owner := [16]byte{6, 5, 3}
	for iter := 0; iter < totalItemCount*4 && len(claimed) < totalItemCount; iter++ {
		resp, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
			MaxItems: 1,
			MaxWait:  0,
			OwnerID:  owner,
		})
		require.NoError(t, err)
		require.LessOrEqual(t, hub.Len(), 4, "ReadyHub must remain bounded at <= 4 entries")
		require.NoError(t, hub.VerifyInvariants())

		if len(resp.Items) == 0 {
			_, pErr := tbl.ProbeOverflowIntoHub(hub, clk.NowMS(), 0, false)
			require.NoError(t, pErr)
			require.LessOrEqual(t, hub.Len(), 4)
			continue
		}
		for _, it := range resp.Items {
			id := string(it.ItemID)
			_, ok := expected[id]
			require.True(t, ok, "unexpected item %q", id)
			_, dup := claimed[id]
			require.False(t, dup, "duplicate claim for %q", id)
			claimed[id] = struct{}{}
			require.Equal(t, []byte(id), it.Payload)
			require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: it.LeaseToken,
			}))
		}
	}

	require.Len(t, claimed, totalItemCount, "every item across all overflowed scopes/pointers must be claimed and acked")
	require.Equal(t, int64(0), tbl.Stats().BacklogSize)
	require.NoError(t, hub.VerifyInvariants())
}

func TestPebbleColdIndexCompactionStats(t *testing.T) {
	ctx := context.Background()

	// Nil receivers and non-Pebble ColdIndex must return safely.
	var nilIdx *PebbleColdIndex
	require.Equal(t, ColdIndexCompactionStats{}, nilIdx.CompactionStats())
	var nilShard *Shard
	cs, ok := nilShard.ColdIndexCompactionStats()
	require.False(t, ok)
	require.Equal(t, ColdIndexCompactionStats{}, cs)

	memIdx := NewMemColdIndex()
	_, _, _, _, _, _, memShard := openTestShardEnv(t, 6504, false, func(o *ShardOptions) {
		o.ColdIndex = memIdx
	})
	cs, ok = memShard.ColdIndexCompactionStats()
	require.False(t, ok, "MemColdIndex does not implement CompactionStatsProvider")
	require.Equal(t, ColdIndexCompactionStats{}, cs)

	// Open PebbleColdIndex, wire into Shard, perform writes + flushes, and verify stats.
	pIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/budget-coldidx-compaction",
		FS:            vfs.NewMem(),
		MemTableBytes: 256 << 10,
	})
	require.NoError(t, err)

	_, _, clk, _, _, _, sh := openTestShardEnv(t, 6505, false, func(o *ShardOptions) {
		o.ColdIndex = pIdx
	})

	nowMS := clk.NowMS()
	gid := makeULIDGroupID(nowMS, 4)
	ptrHash := makeScopedPointer(42, 1, 1).PointerHash()

	for epoch := uint64(1); epoch <= 3; epoch++ {
		entries := make([]ColdIndexEntry, 0, 32)
		for i := 0; i < 32; i++ {
			id := []byte(fmt.Sprintf("coldidx-e%d-i%03d", epoch, i))
			entries = append(entries, ColdIndexEntry{
				ItemIDHash:  queue.HashItemID(id),
				GroupID:     gid,
				PointerHash: ptrHash,
				AtMS:        nowMS + int64(epoch*100+uint64(i)),
				EnqueueLSN:  epoch*100 + uint64(i) + 1,
				MutLSN:      epoch*100 + uint64(i) + 1,
				ColdLoc:     coldqueue.ColdLocHint{BlockID: uint32(epoch), BlockEpoch: epoch, Valid: true},
				SpillEpoch:  epoch,
				ItemID:      id,
			})
		}
		require.NoError(t, pIdx.PutBatch(epoch, entries))
		require.NoError(t, pIdx.Flush(ctx))
	}

	directStats := pIdx.CompactionStats()
	require.GreaterOrEqual(t, directStats.InProgressBytes, int64(0))
	require.GreaterOrEqual(t, directStats.NumInProgress, int64(0))
	require.GreaterOrEqual(t, directStats.L0Files, int64(0))
	require.GreaterOrEqual(t, directStats.L0Sublevels, int32(0))
	require.GreaterOrEqual(t, directStats.L0Bytes, int64(0))
	if directStats.L0Files > 0 {
		require.Greater(t, directStats.L0Bytes, int64(0))
		require.GreaterOrEqual(t, directStats.L0Sublevels, int32(1))
	}

	shardStats, ok := sh.ColdIndexCompactionStats()
	require.True(t, ok)
	require.GreaterOrEqual(t, shardStats.InProgressBytes, int64(0))
	require.GreaterOrEqual(t, shardStats.NumInProgress, int64(0))
	require.GreaterOrEqual(t, shardStats.L0Files, int64(0))
	require.GreaterOrEqual(t, shardStats.L0Sublevels, int32(0))
	require.GreaterOrEqual(t, shardStats.L0Bytes, int64(0))

	// Exercise concurrent CompactionStats() racing with Close() under -race.
	start := make(chan struct{})
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for i := 0; i < 200; i++ {
				s, provided := sh.ColdIndexCompactionStats()
				if !provided || s.InProgressBytes < 0 || s.NumInProgress < 0 || s.L0Files < 0 || s.L0Sublevels < 0 || s.L0Bytes < 0 {
					t.Errorf("invalid ColdIndexCompactionStats: %+v provided=%v", s, provided)
					return
				}
			}
		}()
	}
	close(start)
	require.NoError(t, pIdx.Close())
	wg.Wait()

	// After Close(), CompactionStats() returns zero safely.
	require.Equal(t, ColdIndexCompactionStats{}, pIdx.CompactionStats())
	closedStats, ok := sh.ColdIndexCompactionStats()
	require.True(t, ok)
	require.Equal(t, ColdIndexCompactionStats{}, closedStats)
}

func TestCheckpointRestoreAndSnapshotInstallExceedingShrunkArenaCap(t *testing.T) {
	ctx := context.Background()
	const (
		primaryCap  int64 = 16 << 20 // 16 MiB
		shrunkCap   int64 = 1 << 20  // 1 MiB
		numPtrs           = 6
		itemsPerPtr       = 32 // 192 items * 16 KiB class-4 chunk = 3 MiB hot items
		payloadLen        = 14 << 10
	)

	primaryColdIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/budget-shrunk-restore-primary-coldidx",
		FS:            vfs.NewMem(),
		MemTableBytes: 256 << 10,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = primaryColdIdx.Close() })

	primaryWALFS, primaryColdFS, clk, primaryW, _, primaryCold, primary := openTestShardEnv(t, 6506, true, func(o *ShardOptions) {
		o.ColdIndex = primaryColdIdx
		o.AutoPersistInWAL = true
		o.ArenaMaxBytes = primaryCap
		o.MaxHotDRAMBytes = primaryCap
		o.MaxKHot = 128
		o.MinKHot = 2
	})

	nowMS := clk.NowMS()
	gid := makeULIDGroupID(nowMS, 6)
	ptrs := make([]queue.PointerKey, numPtrs)
	for p := 0; p < numPtrs; p++ {
		ptrs[p] = makeScopedPointer(uint32(20+p), 1, uint64(p+1))
	}

	expected := make(map[string][]byte, numPtrs*(itemsPerPtr+8))
	var lastLSN uint64
	for p := 0; p < numPtrs; p++ {
		for i := 0; i < itemsPerPtr; i++ {
			id := fmt.Sprintf("ckpt-p%d-i%03d", p, i)
			pl := bytes.Repeat([]byte{byte((p*37 + i + 3) & 0xFF)}, payloadLen)
			expected[id] = pl
			resp, enqErr := primary.Table().Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptrs[p],
				ItemID:  []byte(id),
				GroupID: gid,
				AtMS:    nowMS - 2000 + int64(i),
				Payload: pl,
			})
			require.NoError(t, enqErr)
			lastLSN = resp.LSN
		}
	}

	require.GreaterOrEqual(t, primary.Table().ArenaAllocatedBytes(), int64(3<<20),
		"primary must store >= 3 MiB of hot items before checkpoint")
	require.NoError(t, primary.PersistCommit(lastLSN))
	ckptLSN, err := primary.FlushAndCheckpoint(ctx)
	require.NoError(t, err)
	require.Equal(t, lastLSN, ckptLSN)

	pinID, actualLSN, files, unpin, err := primary.PinSnapshotWithHandle(lastLSN)
	require.NoError(t, err)
	defer unpin()
	require.Equal(t, lastLSN, actualLSN)
	require.NotEmpty(t, files)

	// Open a receiver shard and dynamically shrink its ArenaMaxBytes to 1 MiB
	// (< 1/3 of the ~3 MiB hot state in the primary's checkpoint).
	recvColdIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/budget-shrunk-restore-recv-coldidx",
		FS:            vfs.NewMem(),
		MemTableBytes: 256 << 10,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = recvColdIdx.Close() })

	_, _, _, _, _, _, recv := openTestShardEnv(t, 6507, true, func(o *ShardOptions) {
		o.ColdIndex = recvColdIdx
		o.AutoPersistInWAL = true
		o.ArenaMaxBytes = primaryCap
		o.MaxHotDRAMBytes = primaryCap
		o.MaxKHot = 16
		o.MinKHot = 1
	})
	recv.SetArenaMaxBytes(shrunkCap)
	require.Equal(t, shrunkCap, recv.ArenaMaxBytes())

	// Install the primary's snapshot onto the shrunk receiver shard.
	require.NoError(t, recv.WipeForInstall())
	// the old table is gone.  the replacement must use limits set during the install.
	recv.SetFinalizePoolMaxBytes(1 << 20)
	recv.SetMaxOverlayBytes(8 << 20)
	require.Equal(t, shrunkCap, recv.ArenaMaxBytes())
	require.Zero(t, recv.ArenaOverLimitBytes())
	require.Equal(t, int64(1<<20), recv.FinalizePoolMaxBytes())
	require.Equal(t, int64(8<<20), recv.MaxOverlayBytes())
	buf := make([]byte, 64<<10)
	for _, f := range files {
		for off := int64(0); off < f.Size; {
			n, rErr := primary.ReadSnapshotChunkForPin(pinID, f.Family, f.Name, off, buf)
			if rErr != nil && !errors.Is(rErr, io.EOF) {
				require.NoError(t, rErr)
			}
			if n > 0 {
				require.NoError(t, recv.WriteSnapshotChunk(f.Family, f.Name, off, buf[:n]))
				off += int64(n)
			}
			if errors.Is(rErr, io.EOF) {
				break
			}
		}
		require.NoError(t, recv.FinalizeSnapshotFile(f.Family, f.Name, f.Checksum))
	}

	require.NoError(t, recv.ResetFromSnapshot(ctx, 2, actualLSN, 0xBEEF),
		"snapshot install onto shrunk 1 MiB arena MUST NOT fail with ErrArenaFull")
	recv.Unfence(0)

	recvTbl := recv.Table()
	require.Equal(t, shrunkCap, recvTbl.ArenaMaxBytes())
	require.Equal(t, int64(1<<20), recvTbl.FinalizePoolMaxBytes())
	require.Equal(t, int64(8<<20), recvTbl.OverlayBudget())
	require.Equal(t, int64(numPtrs*itemsPerPtr), recvTbl.Stats().BacklogSize)
	require.Greater(t, recvTbl.ArenaAllocatedBytes(), shrunkCap,
		"restored hot state temporarily exceeds shrunk 1 MiB cap until spill/drain")

	// Verify all restored items are readable and intact before spilling.
	for id, wantPl := range expected {
		got, gErr := recv.GetItem(ctx, queue.HashItemID([]byte(id)))
		require.NoError(t, gErr, "restored item %q must be readable", id)
		require.Equal(t, wantPl, got.Payload, "restored payload mismatch for %q", id)
	}

	// Subsequent enqueues on the shrunk receiver MUST spill excess hot items to
	// cold storage and drain live arena bytes back under the 1 MiB cap.
	for p := 0; p < numPtrs; p++ {
		for i := 0; i < 8; i++ {
			id := fmt.Sprintf("post-restore-p%d-i%03d", p, i)
			pl := bytes.Repeat([]byte{byte((p*41 + i + 9) & 0xFF)}, payloadLen)
			expected[id] = pl
			_, enqErr := recvTbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptrs[p],
				ItemID:  []byte(id),
				GroupID: gid,
				AtMS:    nowMS - 1000 + int64(i),
				Payload: pl,
			})
			require.NoError(t, enqErr, "post-restore enqueue %q must spill cleanly", id)
		}
	}

	require.Greater(t, recvTbl.Stats().ColdItemCount, int64(0),
		"post-restore enqueues must spill excess hot items to cold")
	require.LessOrEqual(t, recvTbl.ArenaAllocatedBytes(), shrunkCap,
		"live arena bytes must drain back under the 1 MiB shrunk cap")

	// Drain every single item (restored + newly enqueued) and verify exact payloads.
	claimed := make(map[string]struct{}, len(expected))
	owner := [16]byte{6, 5, 7}
	for _, ptr := range ptrs {
		for {
			resp, cErr := recvTbl.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:  ptr,
				MaxItems: 16,
				OwnerID:  owner,
			})
			require.NoError(t, cErr)
			if len(resp.Items) == 0 {
				break
			}
			for _, it := range resp.Items {
				id := string(it.ItemID)
				want, ok := expected[id]
				require.True(t, ok, "unexpected claimed item %q", id)
				require.Equal(t, want, it.Payload, "payload corruption on %q", id)
				_, dup := claimed[id]
				require.False(t, dup, "duplicate claim on %q", id)
				claimed[id] = struct{}{}
				require.NoError(t, recvTbl.AckLease(ctx, queue.AckLeaseReq{
					ItemIDHash: it.ItemIDHash,
					LeaseToken: it.LeaseToken,
				}))
			}
		}
	}

	require.Len(t, claimed, len(expected))
	require.Equal(t, int64(0), recvTbl.Stats().BacklogSize)
	require.Equal(t, int64(0), recvTbl.ArenaAllocatedBytes())

	// Also verify crash-recovery OpenShard checkpoint restore when reopened with
	// a shrunk 1 MiB ArenaMaxBytes (< primary's ~3 MiB checkpointed hot state).
	unpin()
	require.NoError(t, primary.Close())
	require.NoError(t, primaryCold.Close())
	require.NoError(t, primaryW.Close())

	reopenW, err := wal.Open(primaryWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopenW.Close() })
	reopenCoord := wal.NewNodeWALCoordinator(reopenW, clk)
	reopenCold, err := coldqueue.Open(coldqueue.Options{
		FS:                    primaryColdFS,
		Clock:                 clk,
		SyncIO:                true,
		PromoteThresholdBytes: 64 << 10,
		MaxStagingBytes:       256 << 10,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopenCold.Close() })

	reopenSh, err := OpenShard(ctx, ShardOptions{
		ShardID:                 7,
		VShard:                  7,
		WAL:                     reopenW,
		WALCoord:                reopenCoord,
		Cold:                    reopenCold,
		ColdIndex:               primaryColdIdx,
		Clock:                   clk,
		AutoPersistInWAL:        true,
		ArenaMaxBytes:           shrunkCap,
		MaxHotDRAMBytes:         shrunkCap,
		MaxKHot:                 16,
		MinKHot:                 1,
		L0SlotMaxBytes:          512,
		DefaultProvisionalTTLMS: 1000,
		DefaultLeaseTTLMS:       5000,
		PoisonOnFree:            true,
	})
	require.NoError(t, err, "OpenShard checkpoint restore with shrunk 1 MiB ArenaMaxBytes MUST NOT fail with ErrArenaFull")
	t.Cleanup(func() { _ = reopenSh.Close() })

	require.Equal(t, int64(numPtrs*itemsPerPtr), reopenSh.Table().Stats().BacklogSize)
	require.Greater(t, reopenSh.Table().ArenaAllocatedBytes(), shrunkCap)
	for p := 0; p < numPtrs; p++ {
		for i := 0; i < itemsPerPtr; i++ {
			id := fmt.Sprintf("ckpt-p%d-i%03d", p, i)
			got, gErr := reopenSh.GetItem(ctx, queue.HashItemID([]byte(id)))
			require.NoError(t, gErr, "crash-recovered item %q must be readable", id)
			require.Equal(t, expected[id], got.Payload, "crash-recovered payload mismatch for %q", id)
		}
	}
}

// TestFollowerSmallerArenaCapNeverStallsOnLeasedItems checks that a follower with a smaller ArenaMaxBytes (8 KiB) than the primary
// (64 KiB) MUST apply every committed record (Enqueue, Claim, CommitLease with
// successors, Requeue with growing payload, MutateItemByID) even when 32+ KiB
// of items are leased and unspillable, converging to identical AppliedLSN with
// ApplyStalled() == false and ArenaOverLimitBytes() > 0.
func TestFollowerSmallerArenaCapNeverStallsOnLeasedItems(t *testing.T) {
	ctx := context.Background()

	for _, withCold := range []bool{true, false} {
		name := "WithCold"
		if !withCold {
			name = "WithoutCold"
		}
		t.Run(name, func(t *testing.T) {
			const (
				shardID    uint32 = 66
				primaryCap int64  = 64 << 10 // 64 KiB
				folCap     int64  = 8 << 10  // 8 KiB
			)
			clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
			seedBase := uint64(6600)
			if !withCold {
				seedBase = 6700
			}

			priWALFS := sim.NewSimFS(sim.NewRand(seedBase + 1))
			priW, err := wal.Open(priWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			t.Cleanup(func() { _ = priW.Close() })

			folWALFS := sim.NewSimFS(sim.NewRand(seedBase + 2))
			folW, err := wal.Open(folWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			t.Cleanup(func() { _ = folW.Close() })

			var priCold, folCold coldqueue.ColdQueueStore
			var priIdx, folIdx ColdIndex
			var folColdFS *sim.SimFS
			var folIdxFS vfs.FS
			if withCold {
				priColdFS := sim.NewSimFS(sim.NewRand(seedBase + 3))
				priCold, err = coldqueue.Open(coldqueue.Options{FS: priColdFS, Clock: clk, SyncIO: true})
				require.NoError(t, err)
				t.Cleanup(func() { _ = priCold.Close() })
				priIdx, err = OpenPebbleColdIndex(PebbleColdIndexOptions{
					Dir:           "/p01-pri-idx",
					FS:            vfs.NewMem(),
					MemTableBytes: 256 << 10,
				})
				require.NoError(t, err)
				t.Cleanup(func() { _ = priIdx.Close() })

				folColdFS = sim.NewSimFS(sim.NewRand(seedBase + 4))
				folCold, err = coldqueue.Open(coldqueue.Options{FS: folColdFS, Clock: clk, SyncIO: true})
				require.NoError(t, err)
				t.Cleanup(func() { _ = folCold.Close() })
				folIdxFS = vfs.NewMem()
				folIdx, err = OpenPebbleColdIndex(PebbleColdIndexOptions{
					Dir:           "/p01-fol-idx",
					FS:            folIdxFS,
					MemTableBytes: 256 << 10,
				})
				require.NoError(t, err)
				t.Cleanup(func() { _ = folIdx.Close() })
			}

			primary, err := OpenShard(ctx, ShardOptions{
				ShardID:          shardID,
				VShard:           coldqueue.VShardID(shardID),
				WAL:              priW,
				Cold:             priCold,
				ColdIndex:        priIdx,
				Clock:            clk,
				Term:             1,
				AutoPersistInWAL: true,
				ArenaMaxBytes:    primaryCap,
				MaxHotDRAMBytes:  primaryCap,
				MaxKHot:          32,
				MinKHot:          1,
				PoisonOnFree:     true,
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = primary.Close() })

			follower, err := OpenShard(ctx, ShardOptions{
				ShardID:         shardID,
				VShard:          coldqueue.VShardID(shardID),
				WAL:             folW,
				Cold:            folCold,
				ColdIndex:       folIdx,
				Clock:           clk,
				Term:            1,
				StartFenced:     true,
				DeferApply:      true,
				OverlayBytes:    2 << 20,
				ArenaMaxBytes:   folCap,
				MaxHotDRAMBytes: folCap,
				MaxKHot:         4,
				MinKHot:         1,
				PoisonOnFree:    true,
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = follower.Close() })
			follower.UnfenceFollower(1)

			var replicatedLSN uint64
			replicateAndConverge := func(step string) {
				t.Helper()
				targetLSN := primary.CommittedLSN()
				if targetLSN > replicatedLSN {
					var recs []wal.Record
					rErr := priW.ReplayShardRange(shardID, replicatedLSN+1, targetLSN, func(rec wal.Record) error {
						recs = append(recs, rec)
						return nil
					})
					require.NoError(t, rErr, "%s: ReplayShardRange", step)
					require.NotEmpty(t, recs, "%s: expected replicated records", step)
					require.NoError(t, follower.ApplyReplicatedWithCommit(recs, targetLSN), "%s: ApplyReplicatedWithCommit", step)
					replicatedLSN = targetLSN
				}
				waitUntil(t, 5*time.Second, func() {
					clk.Advance(5 * time.Millisecond)
				}, func() bool {
					return follower.AppliedLSN() == targetLSN && !follower.HasPendingApply()
				}, fmt.Sprintf("%s: follower converge (applied=%d want=%d stalled=%v err=%v)",
					step, follower.AppliedLSN(), targetLSN, follower.ApplyStalled(), follower.Table().LastApplyError()))
				require.Equal(t, primary.AppliedLSN(), follower.AppliedLSN(), "%s: AppliedLSN mismatch", step)
				require.False(t, follower.ApplyStalled(), "%s: follower must NEVER stall on ArenaMaxBytes", step)
				require.NoError(t, follower.UnhealthyError(), "%s: follower UnhealthyError", step)
				require.NoError(t, follower.Table().LastApplyError(), "%s: follower LastApplyError", step)
			}

			ptr := makeScopedPointer(66, 1, 1)
			nowMS := clk.NowMS()
			gid := makeULIDGroupID(nowMS, 66)
			pl3k := bytes.Repeat([]byte("L"), 3000) // 4 KiB class-3 chunk

			// 1. Primary enqueues 8 x 4 KiB = 32 KiB and leases ALL 8 items so NOTHING is spillable!
			for i := 0; i < 8; i++ {
				_, enqErr := primary.Table().Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptr,
					ItemID:  []byte(fmt.Sprintf("leased-%02d", i)),
					GroupID: gid,
					AtMS:    nowMS - 100 + int64(i),
					Payload: pl3k,
				})
				require.NoError(t, enqErr)
			}
			clm, err := primary.Table().ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:    ptr,
				MaxItems:   8,
				LeaseTTLMS: 600_000,
			})
			require.NoError(t, err)
			require.Len(t, clm.Items, 8)
			leases := append([]queue.ClaimedItem(nil), clm.Items...)

			replicateAndConverge("enqueue-and-lease-32KiB")
			require.Equal(t, int64(8), follower.Table().Stats().InProgCount)
			require.Greater(t, follower.ArenaOverLimitBytes(), int64(0),
				"follower with 32 KiB leased under 8 KiB cap must report ArenaOverLimitBytes > 0")
			require.Equal(t, int64(32<<10)-folCap, follower.ArenaOverLimitBytes())

			// 2. Primary CommitLease item 0 with 2 successors (+8 KiB - 4 KiB = 36 KiB live),
			//    then claim both successors so all remain leased & unspillable.
			_, err = primary.Table().CommitLease(ctx, queue.CommitLeaseReq{
				Ack: queue.AckLeaseReq{
					ItemIDHash: leases[0].ItemIDHash,
					LeaseToken: leases[0].LeaseToken,
				},
				Next: []queue.EnqueueReq{
					{Pointer: ptr, ItemID: []byte("succ-a"), GroupID: gid, AtMS: nowMS - 50, Payload: pl3k},
					{Pointer: ptr, ItemID: []byte("succ-b"), GroupID: gid, AtMS: nowMS - 49, Payload: pl3k},
				},
			})
			require.NoError(t, err)
			succClm, err := primary.Table().ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:    ptr,
				MaxItems:   4,
				LeaseTTLMS: 600_000,
			})
			require.NoError(t, err)
			require.Len(t, succClm.Items, 2)
			leases = append(leases[1:], succClm.Items...)

			replicateAndConverge("commit-lease-successors")
			require.Equal(t, int64(9), follower.Table().Stats().InProgCount)
			require.Greater(t, follower.ArenaOverLimitBytes(), int64(0))

			// 3. Primary Requeue item 1 with ReplacePayload growing from 4 KiB class -> 16 KiB class!
			pl14k := bytes.Repeat([]byte("R"), 14<<10)
			requeuedHash := leases[0].ItemIDHash
			err = primary.Table().Requeue(ctx, queue.RequeueReq{
				ItemIDHash:     requeuedHash,
				LeaseToken:     leases[0].LeaseToken,
				NewAtMS:        nowMS + 1000,
				ReplacePayload: true,
				Payload:        pl14k,
			})
			require.NoError(t, err)
			leases = leases[1:]

			replicateAndConverge("requeue-grow-payload")
			gotRequeued, err := follower.GetItem(ctx, requeuedHash)
			require.NoError(t, err)
			require.Equal(t, pl14k, gotRequeued.Payload)
			require.Greater(t, follower.ArenaOverLimitBytes(), int64(0))

			// 4. Primary MutateItemByID on the requeued item (reschedule AtMS).
			//    With cold storage enabled, the follower may have spilled it; either way
			//    cold->hot promotion (apply_mutate.go:517) or hot mutate must converge cleanly.
			err = primary.Table().MutateItemByID(ctx, queue.MutateItemByIDReq{
				ItemIDHash: requeuedHash,
				HasAtMS:    true,
				NewAtMS:    nowMS + 2000,
			})
			require.NoError(t, err)
			replicateAndConverge("mutate-item")
			gotMut, err := follower.GetItem(ctx, requeuedHash)
			require.NoError(t, err)
			require.Equal(t, nowMS+2000, gotMut.AtMS)
			require.Equal(t, pl14k, gotMut.Payload)

			// 5. Verify WAL replay on crash-reopen with tiny 8 KiB cap ALSO succeeds without stalling!
			expectedApplied := follower.AppliedLSN()
			require.NoError(t, follower.PersistCommit(expectedApplied))
			require.NoError(t, follower.Close())
			require.NoError(t, folW.Close())
			if withCold {
				require.NoError(t, folCold.Close())
				require.NoError(t, folIdx.Close())
			}

			folW2, err := wal.Open(folWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			t.Cleanup(func() { _ = folW2.Close() })
			var folCold2 coldqueue.ColdQueueStore
			var folIdx2 ColdIndex
			if withCold {
				folCold2, err = coldqueue.Open(coldqueue.Options{FS: folColdFS, Clock: clk, SyncIO: true})
				require.NoError(t, err)
				t.Cleanup(func() { _ = folCold2.Close() })
				folIdx2, err = OpenPebbleColdIndex(PebbleColdIndexOptions{
					Dir:           "/p01-fol-idx",
					FS:            folIdxFS,
					MemTableBytes: 256 << 10,
				})
				require.NoError(t, err)
				t.Cleanup(func() { _ = folIdx2.Close() })
			}
			follower2, err := OpenShard(ctx, ShardOptions{
				ShardID:         shardID,
				VShard:          coldqueue.VShardID(shardID),
				WAL:             folW2,
				Cold:            folCold2,
				ColdIndex:       folIdx2,
				Clock:           clk,
				Term:            1,
				StartFenced:     true,
				DeferApply:      true,
				OverlayBytes:    2 << 20,
				ArenaMaxBytes:   folCap,
				MaxHotDRAMBytes: folCap,
				MaxKHot:         4,
				MinKHot:         1,
				PoisonOnFree:    true,
			})
			require.NoError(t, err, "WAL replay with tiny 8 KiB cap and 32+ KiB leased items MUST NOT fail")
			t.Cleanup(func() { _ = follower2.Close() })
			follower2.UnfenceFollower(1)
			require.Equal(t, expectedApplied, follower2.AppliedLSN())
			require.Greater(t, follower2.ArenaOverLimitBytes(), int64(0))

			// 6. Ack all remaining leases + delete requeued item on primary -> replicate to follower2
			//    and verify ArenaOverLimitBytes drains cleanly back to 0.
			for _, le := range leases {
				require.NoError(t, primary.Table().AckLease(ctx, queue.AckLeaseReq{
					ItemIDHash: le.ItemIDHash,
					LeaseToken: le.LeaseToken,
				}))
			}
			require.NoError(t, primary.Table().MutateItemByID(ctx, queue.MutateItemByIDReq{
				ItemIDHash: requeuedHash,
				Delete:     true,
			}))
			follower = follower2
			replicateAndConverge("drain-all")
			require.Equal(t, int64(0), follower2.ArenaOverLimitBytes())
			require.Equal(t, int64(0), follower2.Table().ArenaAllocatedBytes())
		})
	}
}

// lowering ArenaMaxBytes on a primary while writes are already reserved/staged
// (both with active caller reservation AND when the caller cancels post-stage)
// and while leased items occupy more than the new cap MUST let the in-flight
// writes commit and apply cleanly without ErrMutationOutcomeUnknown or wedging,
// reject subsequent new Enqueues with ErrArenaFull, and let AckLease drain space.
func TestPrimaryShrinkArenaMaxBytesWithInFlightWritesNoWedge(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_100_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(6801))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })

	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:        68,
		VShard:         68,
		WAL:            w,
		Cold:           nil, // pure DRAM so any arena apply failure would immediately wedge
		Clock:          clk,
		Term:           1,
		CommitTracking: true,
		DeferApply:     true,
		ArenaMaxBytes:  64 << 10, // 64 KiB initial cap
		PoisonOnFree:   true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sh.Close() })

	tbl := sh.Table()
	ptr := makeScopedPointer(68, 1, 1)
	nowMS := clk.NowMS()
	gid := makeULIDGroupID(nowMS, 68)
	pl3k := bytes.Repeat([]byte("A"), 3000)    // 4 KiB class-3 chunk
	pl14k := bytes.Repeat([]byte("B"), 14<<10) // 16 KiB class-4 chunk

	// Helper to run an op asynchronously and advance commit once staged.
	autoCommitUntil := func(done <-chan struct{}) {
		for {
			select {
			case <-done:
				return
			default:
				if d := sh.DurableLSN(); d > sh.CommittedLSN() {
					sh.AdvanceCommit(d)
				}
				time.Sleep(time.Millisecond)
			}
		}
	}

	// 1. Occupy 16 KiB with 4 leased items (4 x 4 KiB).
	setupDone := make(chan struct{})
	go autoCommitUntil(setupDone)
	for i := 0; i < 4; i++ {
		_, enqErr := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("leased-p02-%d", i)),
			GroupID: gid,
			AtMS:    nowMS - 10 + int64(i),
			Payload: pl3k,
		})
		require.NoError(t, enqErr)
	}
	clm, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:    ptr,
		MaxItems:   4,
		LeaseTTLMS: 600_000,
	})
	require.NoError(t, err)
	require.Len(t, clm.Items, 4)
	close(setupDone)
	require.Equal(t, int64(16<<10), tbl.ArenaAllocatedBytes())

	// 2. Subcase A: Start an in-flight 16 KiB Enqueue; wait until reserved + staged in WAL,
	//    then shrink ArenaMaxBytes to 4 KiB while reservation is held.
	durableBeforeA := sh.DurableLSN()
	resA := make(chan error, 1)
	go func() {
		_, enqErr := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("inflight-held"),
			GroupID: gid,
			AtMS:    nowMS + 100,
			Payload: pl14k,
		})
		resA <- enqErr
	}()

	waitUntil(t, 5*time.Second, nil, func() bool {
		return sh.DurableLSN() > durableBeforeA && tbl.arena.ReservedBytes() == 16<<10
	}, "wait for in-flight write A to reserve and stage")
	inFlightLSNA := sh.DurableLSN()

	// Lower ArenaMaxBytes to 4 KiB while 16 KiB is leased and 16 KiB is reserved in flight!
	sh.SetArenaMaxBytes(4 << 10)
	require.Equal(t, int64(4<<10), sh.ArenaMaxBytes())

	// Subsequent new Enqueue MUST be rejected cleanly with ErrArenaFull before WAL append.
	_, rejErr := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("rejected-after-shrink-a"),
		GroupID: gid,
		AtMS:    nowMS + 101,
		Payload: pl3k,
	})
	require.ErrorIs(t, rejErr, queue.ErrArenaFull)
	require.Equal(t, inFlightLSNA, sh.DurableLSN(), "rejected Enqueue must not append to WAL")

	// Commit in-flight write A: MUST apply cleanly with NO ErrMutationOutcomeUnknown and NO wedge!
	sh.AdvanceCommit(inFlightLSNA)
	select {
	case enqErr := <-resA:
		require.NoError(t, enqErr, "in-flight reserved write MUST NOT fail with ErrMutationOutcomeUnknown after shrink")
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for in-flight write A")
	}
	require.Equal(t, inFlightLSNA, sh.AppliedLSN())
	require.NoError(t, tbl.LastApplyError())
	require.NoError(t, sh.UnhealthyError())
	require.Equal(t, int64(0), tbl.arena.ReservedBytes())
	require.Equal(t, int64(32<<10), tbl.ArenaAllocatedBytes())
	require.Equal(t, int64(28<<10), sh.ArenaOverLimitBytes())

	// 3. Subcase B: Raise cap back to 64 KiB, start an in-flight Enqueue whose caller cancels
	//    POST-STAGE, shrink cap to 4 KiB, then commit the WAL record.
	sh.SetArenaMaxBytes(64 << 10)
	durableBeforeB := sh.DurableLSN()
	cancelCtx, cancelCall := context.WithCancel(ctx)
	resB := make(chan error, 1)
	go func() {
		_, enqErr := tbl.Enqueue(cancelCtx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("inflight-canceled-post-stage"),
			GroupID: gid,
			AtMS:    nowMS + 102,
			Payload: pl14k,
		})
		resB <- enqErr
	}()

	waitUntil(t, 5*time.Second, nil, func() bool {
		return sh.DurableLSN() > durableBeforeB
	}, "wait for in-flight write B to stage")
	inFlightLSNB := sh.DurableLSN()

	// Caller cancels post-stage before commit, then cap shrinks to 4 KiB!
	cancelCall()
	select {
	case cErr := <-resB:
		require.Error(t, cErr)
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for canceled caller B")
	}
	sh.SetArenaMaxBytes(4 << 10)

	// Commit and drain the canceled caller's WAL record: MUST apply cleanly without wedging!
	sh.AdvanceCommit(inFlightLSNB)
	require.NoError(t, sh.Runtime().DrainApply(ctx))
	require.Equal(t, inFlightLSNB, sh.AppliedLSN())
	require.NoError(t, tbl.LastApplyError())
	require.NoError(t, sh.UnhealthyError())
	require.Equal(t, int64(0), tbl.arena.ReservedBytes())
	gotB, err := sh.GetItem(ctx, queue.HashItemID([]byte("inflight-canceled-post-stage")))
	require.NoError(t, err)
	require.Equal(t, pl14k, gotB.Payload)

	// New Enqueue while still over shrunk 4 KiB cap MUST reject with ErrArenaFull.
	_, rejErr2 := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("rejected-after-shrink-b"),
		GroupID: gid,
		AtMS:    nowMS + 103,
		Payload: pl3k,
	})
	require.ErrorIs(t, rejErr2, queue.ErrArenaFull)

	// AckLease on all 4 leased items MUST succeed and free space!
	ackDone := make(chan struct{})
	go autoCommitUntil(ackDone)
	for _, it := range clm.Items {
		require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: it.ItemIDHash,
			LeaseToken: it.LeaseToken,
		}))
	}
	close(ackDone)
	require.Equal(t, int64(32<<10), tbl.ArenaAllocatedBytes(), "4 x 4 KiB leased items freed (48 KiB -> 32 KiB)")
	require.NoError(t, sh.UnhealthyError())
}

// TestDiskFullAdmissionValveGatesGrowthOnly checks that when
// diskFull == true on a queue shard, growth writes (Enqueue, CommitLease with
// successors, Requeue with ReplacePayload, non-delete MutateItemByID) reject
// with OverloadDiskFull, while drain/cleanup/maintenance operations (ClaimWork,
// AckLease, CommitLease with 0 successors, Requeue without ReplacePayload,
// Cancel*, MutateItemByID(Delete), Scavenge, Unpark*, PromoteDue,
// MaterializePendingFinalizes, ReconcileRunTrackerTick) ALL succeed.
func TestDiskFullAdmissionValveGatesGrowthOnly(t *testing.T) {
	ctx := context.Background()
	var diskFull atomic.Bool
	var hub *ReadyHub

	_, _, clk, _, _, _, sh := openTestShardEnv(t, 6510, true, func(o *ShardOptions) {
		hub = NewReadyHubWithOptions(ReadyHubOptions{
			Clock: o.Clock,
			TopN:  16,
		})
		t.Cleanup(hub.Close)
		o.Observer = hub
		o.AutoPersistInWAL = true
		o.DiskFull = &diskFull
		o.FinalizePoolMaxBytes = arenaFinalizeChunkSize // 1 slot so extra finalize jobs stay pending
	})

	tbl := sh.Table()
	nowMS := clk.NowMS()
	ptrA := makeScopedPointer(70, 1, 1) // ClaimWork + AckLease + CommitLease + Requeue
	ptrB := makeScopedPointer(70, 1, 2) // Cancel + Delete
	ptrC := makeScopedPointer(70, 1, 3) // Scavenge
	ptrD := makeScopedPointer(70, 1, 4) // Park + Unpark
	ptrE := makeScopedPointer(70, 1, 5) // L0 PromoteDue
	ptrF := makeScopedPointer(70, 1, 6) // FinalizeOnEmpty -> MaterializePendingFinalizes

	gidA := makeULIDGroupID(nowMS, 1)
	gidB := makeULIDGroupID(nowMS, 2)
	gidC := makeULIDGroupID(nowMS, 3)
	gidD := makeULIDGroupID(nowMS, 4)
	gidE := makeULIDGroupID(nowMS, 5)
	gidF1 := makeULIDGroupID(nowMS, 6)
	gidF2 := makeULIDGroupID(nowMS, 7)

	// Seed queue state while diskFull == false.
	for i, id := range []string{"a-1", "a-2", "a-3", "a-4"} {
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrA, ItemID: []byte(id), GroupID: gidA, AtMS: nowMS - 1000 + int64(i), Payload: []byte("p"),
		})
		require.NoError(t, err)
	}
	clmA, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrA, MaxItems: 3, LeaseTTLMS: 60_000})
	require.NoError(t, err)
	require.Len(t, clmA.Items, 3)

	enqB1, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrB, ItemID: []byte("b-cancel"), GroupID: gidB, AtMS: nowMS - 10, Payload: []byte("p"),
	})
	require.NoError(t, err)
	enqB2, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrB, ItemID: []byte("b-delete"), GroupID: gidB, AtMS: nowMS - 9, Payload: []byte("p"),
	})
	require.NoError(t, err)
	enqB3, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrB, ItemID: []byte("b-mutate"), GroupID: gidB, AtMS: nowMS - 8, Payload: []byte("p"),
	})
	require.NoError(t, err)

	_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrC, ItemID: []byte("c-scav"), GroupID: gidC, AtMS: nowMS - 10, Payload: []byte("p"),
	})
	require.NoError(t, err)
	clmC, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrC, MaxItems: 1, LeaseTTLMS: 50})
	require.NoError(t, err)
	require.Len(t, clmC.Items, 1)

	_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrD, ItemID: []byte("d-park"), GroupID: gidD, AtMS: nowMS - 10, Payload: []byte("p"),
	})
	require.NoError(t, err)
	require.NoError(t, tbl.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptrD, TTLMS: 50}))

	// Future item in L0 wheel (> L0ImmediateHorizonMS).
	_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrE, ItemID: []byte("e-l0"), GroupID: gidE, AtMS: nowMS + L0ImmediateHorizonMS + 500, Payload: []byte("p"),
	})
	require.NoError(t, err)
	require.Equal(t, int64(1), tbl.Stats().L0ItemCount)

	// Two FinalizeOnEmpty runs (with 1-slot finalize pool so the second stays pending until materialized).
	// Claim both non-provisionally to arm FinalizeOnEmpty before flipping diskFull=true.
	_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrF, ItemID: []byte("f-1"), GroupID: gidF1, AtMS: nowMS - 10, Payload: []byte("p"), FinalizeOnEmpty: true,
	})
	require.NoError(t, err)
	_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrF, ItemID: []byte("f-2"), GroupID: gidF2, AtMS: nowMS - 9, Payload: []byte("p"), FinalizeOnEmpty: true,
	})
	require.NoError(t, err)
	clmF, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrF, MaxItems: 2, LeaseTTLMS: 600_000})
	require.NoError(t, err)
	require.Len(t, clmF.Items, 2)

	// Advance clock past scavenge lease expiry, park expiry, L0 due time, and tracker digest interval.
	clk.Advance(time.Duration(L0ImmediateHorizonMS+15_000) * time.Millisecond)

	// Flip node disk-full valve ON!
	diskFull.Store(true)

	assertDiskFullReject := func(opName string, err error) {
		t.Helper()
		require.Error(t, err, "%s must reject under diskFull", opName)
		var oe *shard.OverloadError
		require.ErrorAs(t, err, &oe, "%s must return OverloadError, got %v", opName, err)
		require.Equal(t, shard.OverloadDiskFull, oe.Reason, "%s OverloadError reason", opName)
	}

	// --- GATED growth writes MUST reject with OverloadDiskFull ---
	_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrA, ItemID: []byte("grow-enq"), GroupID: gidA, AtMS: clk.NowMS(), Payload: []byte("grow"),
	})
	assertDiskFullReject("Enqueue", err)

	_, err = tbl.CommitLease(ctx, queue.CommitLeaseReq{
		Ack: queue.AckLeaseReq{ItemIDHash: clmA.Items[0].ItemIDHash, LeaseToken: clmA.Items[0].LeaseToken},
		Next: []queue.EnqueueReq{
			{Pointer: ptrA, ItemID: []byte("grow-succ"), GroupID: gidA, AtMS: clk.NowMS(), Payload: []byte("grow")},
		},
	})
	assertDiskFullReject("CommitLease(with successors)", err)

	err = tbl.Requeue(ctx, queue.RequeueReq{
		ItemIDHash:     clmA.Items[0].ItemIDHash,
		LeaseToken:     clmA.Items[0].LeaseToken,
		NewAtMS:        clk.NowMS(),
		ReplacePayload: true,
		Payload:        []byte("grow-payload"),
	})
	assertDiskFullReject("Requeue(ReplacePayload:true)", err)

	err = tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
		ItemIDHash: enqB3.ItemIDHash,
		HasAtMS:    true,
		NewAtMS:    clk.NowMS() + 5000,
	})
	assertDiskFullReject("MutateItemByID(non-delete)", err)

	// --- BYPASS drain/cleanup/maintenance ops MUST ALL SUCCEED under diskFull ---
	// 1. ClaimWork (leases remaining ready item a-4 so workers can drain!).
	cwResp, err := RunClaimWork(ctx, ClaimWorkDeps{
		Hub:   hub,
		Clock: clk,
		WithTable: func(fn func(*Table) error) error {
			return sh.WithTable(fn)
		},
	}, queue.ClaimWorkReq{MaxItems: 1})
	require.NoError(t, err, "ClaimWork must bypass diskFull admission")
	require.NotEmpty(t, cwResp.Items)

	// 2. AckLease
	require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: clmA.Items[0].ItemIDHash,
		LeaseToken: clmA.Items[0].LeaseToken,
	}), "AckLease must bypass diskFull admission")

	// 3. CommitLease with 0 successors (pure ack)
	_, err = tbl.CommitLease(ctx, queue.CommitLeaseReq{
		Ack: queue.AckLeaseReq{ItemIDHash: clmA.Items[1].ItemIDHash, LeaseToken: clmA.Items[1].LeaseToken},
	})
	require.NoError(t, err, "CommitLease(0 successors) must bypass diskFull admission")

	// 4. Requeue without ReplacePayload
	require.NoError(t, tbl.Requeue(ctx, queue.RequeueReq{
		ItemIDHash: clmA.Items[2].ItemIDHash,
		LeaseToken: clmA.Items[2].LeaseToken,
		NewAtMS:    clk.NowMS(),
	}), "Requeue(ReplacePayload:false) must bypass diskFull admission")

	// 5. CancelItem + MutateItemByID(Delete:true)
	require.NoError(t, tbl.CancelItem(ctx, queue.CancelItemReq{
		Pointer: ptrB, ItemIDHash: enqB1.ItemIDHash, GroupID: gidB,
	}), "CancelItem must bypass diskFull admission")
	require.NoError(t, tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
		ItemIDHash: enqB2.ItemIDHash, Delete: true,
	}), "MutateItemByID(Delete) must bypass diskFull admission")

	// 6. Scavenge expired lease on ptrC
	scavResp, err := tbl.Scavenge(ctx, queue.ScavengeReq{MaxItems: 16})
	require.NoError(t, err, "Scavenge must bypass diskFull admission")
	require.Equal(t, 1, scavResp.Requeued)

	// 7. UnparkExpired on ptrD
	unparked, err := tbl.UnparkExpired(ctx, clk.NowMS())
	require.NoError(t, err, "UnparkExpired must bypass diskFull admission")
	require.Equal(t, 1, unparked)

	// 8. PromoteDue on ptrE (L0 -> HeadWindow)
	promoted, err := tbl.PromoteDue(ctx, clk.NowMS())
	require.NoError(t, err, "PromoteDue must bypass diskFull admission")
	require.GreaterOrEqual(t, promoted, 1)

	// 9. MaterializePendingFinalizes: ack armed runs f-1 and f-2 so F1 fills the 1-slot pool
	//    and F2 stages into pendingFinalizes; claim & ack F1, then MaterializePendingFinalizes materializes F2!
	require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: clmF.Items[0].ItemIDHash, LeaseToken: clmF.Items[0].LeaseToken}))
	require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: clmF.Items[1].ItemIDHash, LeaseToken: clmF.Items[1].LeaseToken}))
	require.Equal(t, 1, tbl.PendingFinalizeCount())
	finPtr := queue.FinalizePointer(ptrF.Scope)
	finClm, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: finPtr, MaxItems: 1})
	require.NoError(t, err)
	require.Len(t, finClm.Items, 1)
	require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: finClm.Items[0].ItemIDHash,
		LeaseToken: finClm.Items[0].LeaseToken,
	}))
	_, err = tbl.MaterializePendingFinalizes(16)
	require.NoError(t, err, "MaterializePendingFinalizes must succeed under diskFull")
	require.Equal(t, 0, tbl.PendingFinalizeCount())

	// 10. ReconcileRunTrackerTick (stages OpTrackerDigest into WAL!)
	durableBeforeRecon := sh.DurableLSN()
	_, err = tbl.ReconcileRunTrackerTick(ctx, clk.NowMS())
	require.NoError(t, err, "ReconcileRunTrackerTick must bypass diskFull admission")
	require.Greater(t, sh.DurableLSN(), durableBeforeRecon, "ReconcileRunTrackerTick must have staged digest record to WAL")

	dfRejects, _ := sh.Runtime().AdmissionRejectCounts()
	require.GreaterOrEqual(t, dfRejects, uint64(4))
	require.NoError(t, sh.UnhealthyError())
}

// under tiny arena caps (8 KiB / 16 KiB), leased items never spill to cold,
// new writes respect the cap, acks free space cleanly, dynamic
// SetFinalizePoolMaxBytes/SetMaxOverlayBytes work race-freely, and
// PebbleColdIndex.CompactionStats() reports non-zero L0Files & L0Bytes after
// uncompacted writes.
func TestTinyArenaLeasedItemsNoSpillAndPebbleL0Stats(t *testing.T) {
	ctx := context.Background()

	pIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/budget-tiny-leased-l0",
		FS:            vfs.NewMem(),
		MemTableBytes: 64 << 10,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pIdx.Close() })

	_, _, clk, _, _, _, sh := openTestShardEnv(t, 6511, true, func(o *ShardOptions) {
		o.ColdIndex = pIdx
		o.AutoPersistInWAL = true
		o.ArenaMaxBytes = 16 << 10 // 16 KiB = 4 x 4 KiB chunks
		o.MaxHotDRAMBytes = 16 << 10
		o.MaxKHot = 4
		o.MinKHot = 1
	})

	tbl := sh.Table()
	ptr := makeScopedPointer(71, 1, 1)
	nowMS := clk.NowMS()
	gid := makeULIDGroupID(nowMS, 71)
	pl3k := bytes.Repeat([]byte("T"), 3000) // 4 KiB chunk

	// Enqueue 4 items (16 KiB) and lease all 4 -> leased items MUST NOT spill.
	for i := 0; i < 4; i++ {
		_, enqErr := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte(fmt.Sprintf("tiny-lease-%d", i)), GroupID: gid, AtMS: nowMS - 100 + int64(i), Payload: pl3k,
		})
		require.NoError(t, enqErr)
	}
	clm, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 4, LeaseTTLMS: 60_000})
	require.NoError(t, err)
	require.Len(t, clm.Items, 4)
	require.Equal(t, int64(0), tbl.Stats().ColdItemCount, "leased items must not spill")
	require.Equal(t, int64(16<<10), tbl.ArenaAllocatedBytes())

	// New Enqueue while all 16 KiB are leased MUST reject with ErrArenaFull (cannot spill leased items!).
	_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("blocked-by-leased"), GroupID: gid, AtMS: nowMS, Payload: pl3k,
	})
	require.ErrorIs(t, err, queue.ErrArenaFull)
	require.Equal(t, int64(0), tbl.Stats().ColdItemCount)

	// Ack 2 leased items -> frees 8 KiB -> new Enqueues succeed within 16 KiB cap, then shrink to 8 KiB!
	for i := 0; i < 2; i++ {
		require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: clm.Items[i].ItemIDHash,
			LeaseToken: clm.Items[i].LeaseToken,
		}))
	}
	require.Equal(t, int64(8<<10), tbl.ArenaAllocatedBytes())

	sh.SetArenaMaxBytes(8 << 10)
	// Still 8 KiB leased -> new Enqueue rejected under 8 KiB cap!
	_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("blocked-at-8k"), GroupID: gid, AtMS: nowMS, Payload: pl3k,
	})
	require.ErrorIs(t, err, queue.ErrArenaFull)

	// Ack remaining 2 leased items -> frees all 8 KiB!
	for i := 2; i < 4; i++ {
		require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: clm.Items[i].ItemIDHash,
			LeaseToken: clm.Items[i].LeaseToken,
		}))
	}
	require.Equal(t, int64(0), tbl.ArenaAllocatedBytes())

	// Exercise dynamic SetFinalizePoolMaxBytes and SetMaxOverlayBytes race-freely.
	sh.SetFinalizePoolMaxBytes(128)
	require.Equal(t, int64(128), sh.FinalizePoolMaxBytes())
	sh.SetFinalizePoolMaxBytes(1) // clamps to arenaFinalizeChunkSize (64)
	require.Equal(t, int64(arenaFinalizeChunkSize), sh.FinalizePoolMaxBytes())
	sh.SetFinalizePoolMaxBytes(0) // unlimited
	require.Equal(t, int64(0), sh.FinalizePoolMaxBytes())

	sh.SetMaxOverlayBytes(512 << 10)
	require.Equal(t, int64(512<<10), sh.MaxOverlayBytes())
	require.Equal(t, int64(512<<10), tbl.OverlayBudget())
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			sh.SetMaxOverlayBytes(256 << 10)
			sh.SetMaxOverlayBytes(512 << 10)
			sh.SetFinalizePoolMaxBytes(128)
			sh.SetFinalizePoolMaxBytes(256)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			_ = sh.MaxOverlayBytes()
			_ = tbl.OverlayBudget()
			_ = sh.FinalizePoolMaxBytes()
		}
	}()
	wg.Wait()

	// Write uncompacted batches to PebbleColdIndex (2 flushed L0 tables < Pebble's L0
	// compaction trigger of 4) and assert CompactionStats() returns non-zero L0Files & L0Bytes.
	sh.SetArenaMaxBytes(16 << 10)
	ptrHash := ptr.PointerHash()
	for epoch := uint64(1); epoch <= 2; epoch++ {
		entries := make([]ColdIndexEntry, 0, 64)
		for i := 0; i < 64; i++ {
			id := []byte(fmt.Sprintf("l0-e%d-i%03d", epoch, i))
			entries = append(entries, ColdIndexEntry{
				ItemIDHash:  queue.HashItemID(id),
				GroupID:     gid,
				PointerHash: ptrHash,
				AtMS:        nowMS + int64(epoch*1000+uint64(i)),
				EnqueueLSN:  epoch*1000 + uint64(i) + 1,
				MutLSN:      epoch*1000 + uint64(i) + 1,
				ColdLoc:     coldqueue.ColdLocHint{BlockID: uint32(epoch), BlockEpoch: epoch, Valid: true},
				SpillEpoch:  epoch,
				ItemID:      id,
			})
		}
		require.NoError(t, pIdx.PutBatch(epoch, entries))
		require.NoError(t, pIdx.Flush(ctx))
	}

	cs := pIdx.CompactionStats()
	require.Greater(t, cs.L0Files, int64(0), "PebbleColdIndex.CompactionStats must report non-zero L0Files after uncompacted writes")
	require.Greater(t, cs.L0Bytes, int64(0), "PebbleColdIndex.CompactionStats must report non-zero L0Bytes after uncompacted writes")
	require.GreaterOrEqual(t, cs.L0Sublevels, int32(1))

	shCS, ok := sh.ColdIndexCompactionStats()
	require.True(t, ok)
	require.Greater(t, shCS.L0Files, int64(0))
	require.Greater(t, shCS.L0Bytes, int64(0))
}

func TestConcurrentBudgetSettersRemainConsistent(t *testing.T) {
	_, _, _, _, _, _, sh := openTestShardEnv(t, 6512, false, func(o *ShardOptions) {
		o.ArenaMaxBytes = 8 << 20
		o.FinalizePoolMaxBytes = 256 << 10
		o.OverlayBytes = 4 << 20
	})

	tbl := sh.Table()
	require.NotNil(t, tbl)

	const (
		rounds     = 16
		writers    = 8
		iterations = 80
	)
	for round := 0; round < rounds; round++ {
		start := make(chan struct{})
		var wg sync.WaitGroup
		for g := 0; g < writers; g++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				<-start
				for i := 0; i < iterations; i++ {
					seq := int64((round*writers+id)*iterations + i + 1)
					sh.SetArenaMaxBytes((seq%64 + 1) << 16)
					sh.SetFinalizePoolMaxBytes((seq%32 + 1) * arenaFinalizeChunkSize)
					sh.SetMaxOverlayBytes((seq%64 + 1) << 15)
				}
			}(g)
		}
		for r := 0; r < 2; r++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				for i := 0; i < iterations; i++ {
					_ = sh.ArenaMaxBytes()
					_ = sh.FinalizePoolMaxBytes()
					_ = sh.MaxOverlayBytes()
					_ = tbl.ArenaMaxBytes()
					_ = tbl.FinalizePoolMaxBytes()
					_ = tbl.OverlayBudget()
				}
			}()
		}
		close(start)
		wg.Wait()

		arenaOv := sh.adapter.arenaMaxOverride.Load()
		require.True(t, sh.adapter.hasArenaMaxOverride.Load())
		require.Equal(t, arenaOv, tbl.ArenaMaxBytes(), "round %d: arena override diverged from Table", round)
		require.Equal(t, arenaOv, sh.ArenaMaxBytes(), "round %d: arena override diverged from Shard getter", round)
		if arenaOv > 0 {
			require.Equal(t, arenaOv, tbl.MaxHotDRAMBytes(), "round %d: arena override diverged from MaxHotDRAMBytes", round)
		}

		finOv := sh.adapter.finalizeMaxOverride.Load()
		require.True(t, sh.adapter.hasFinalizeMaxOverride.Load())
		require.Equal(t, finOv, tbl.FinalizePoolMaxBytes(), "round %d: finalize override diverged from Table", round)
		require.Equal(t, finOv, sh.FinalizePoolMaxBytes(), "round %d: finalize override diverged from Shard getter", round)

		ovlOv := sh.adapter.maxOverlayOverride.Load()
		require.True(t, sh.adapter.hasMaxOverlayOverride.Load())
		require.Equal(t, ovlOv, sh.adapter.staging.maxOverlayBytes.Load(), "round %d: overlay override diverged from staging", round)
		require.Equal(t, ovlOv, tbl.OverlayBudget(), "round %d: overlay override diverged from Table", round)
		require.Equal(t, ovlOv, sh.MaxOverlayBytes(), "round %d: overlay override diverged from Shard getter", round)
	}

	// Verify defensive nil-staging guard on ShardEngineAdapter.maxOverlayBytes and Shard.SetMaxOverlayBytes.
	nilStagingAdapter := &ShardEngineAdapter{
		baseOpts: TableOptions{OverlayBytes: 2 << 20},
	}
	require.Equal(t, int64(2<<20), nilStagingAdapter.maxOverlayBytes(nil))
	nilStagingShard := &Shard{
		adapter: nilStagingAdapter,
		rt:      sh.Runtime(),
	}
	nilStagingShard.SetMaxOverlayBytes(5 << 20)
	require.Equal(t, int64(5<<20), nilStagingAdapter.maxOverlayOverride.Load())
	require.Equal(t, int64(5<<20), nilStagingAdapter.maxOverlayBytes(nil))
}

type blockingInstallMarkerColdStore struct {
	coldqueue.ColdQueueStore
	entered chan struct{}
	release chan struct{}
	err     error
}

func (b *blockingInstallMarkerColdStore) WriteInstallMarker() error {
	close(b.entered)
	<-b.release
	return b.err
}

func TestBudgetSettersDuringAbortedWipeForInstallAndPausedOps(t *testing.T) {
	ctx := context.Background()

	t.Run("AbortedWipeForInstallUpdatesSurvivingTable", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_766_200_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(6513))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		t.Cleanup(func() { _ = w.Close() })

		coldFS := sim.NewSimFS(sim.NewRand(6514))
		rawCold, err := coldqueue.Open(coldqueue.Options{
			FS:     coldFS,
			Clock:  clk,
			SyncIO: true,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = rawCold.Close() })

		markerErr := errors.New("injected non-indeterminate install marker error")
		cold := &blockingInstallMarkerColdStore{
			ColdQueueStore: rawCold,
			entered:        make(chan struct{}),
			release:        make(chan struct{}),
			err:            markerErr,
		}

		sh, err := OpenShard(ctx, ShardOptions{
			ShardID:              69,
			VShard:               69,
			WAL:                  w,
			Cold:                 cold,
			Clock:                clk,
			Term:                 1,
			ArenaMaxBytes:        16 << 20,
			MaxHotDRAMBytes:      16 << 20,
			FinalizePoolMaxBytes: 1 << 20,
			OverlayBytes:         12 << 20,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = sh.Close() })

		origTbl := sh.Table()
		require.NotNil(t, origTbl)

		wipeDone := make(chan error, 1)
		go func() {
			wipeDone <- sh.WipeForInstall()
		}()

		select {
		case <-cold.entered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for WipeForInstall to enter WriteInstallMarker")
		}
		require.True(t, sh.Runtime().Wiping(), "Runtime.Wiping() must be true during WriteInstallMarker")

		const (
			wantArena    int64 = 3 << 20
			wantFinalize int64 = 512 << 10
			wantOverlay  int64 = 6 << 20
		)
		sh.SetArenaMaxBytes(wantArena)
		sh.SetFinalizePoolMaxBytes(wantFinalize)
		sh.SetMaxOverlayBytes(wantOverlay)

		close(cold.release)
		select {
		case wErr := <-wipeDone:
			require.ErrorIs(t, wErr, markerErr)
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for aborted WipeForInstall to return")
		}

		require.False(t, sh.Runtime().Wiping())
		require.False(t, sh.Runtime().NeedsCatchup())
		require.Same(t, origTbl, sh.Table(), "aborted WipeForInstall must retain the original Table")

		require.Equal(t, wantArena, origTbl.ArenaMaxBytes())
		require.Equal(t, wantArena, origTbl.MaxHotDRAMBytes())
		require.Equal(t, wantArena, sh.ArenaMaxBytes())
		require.Equal(t, wantArena, sh.adapter.arenaMaxOverride.Load())

		require.Equal(t, wantFinalize, origTbl.FinalizePoolMaxBytes())
		require.Equal(t, wantFinalize, sh.FinalizePoolMaxBytes())
		require.Equal(t, wantFinalize, sh.adapter.finalizeMaxOverride.Load())

		require.Equal(t, wantOverlay, origTbl.OverlayBudget())
		require.Equal(t, wantOverlay, sh.MaxOverlayBytes())
		require.Equal(t, wantOverlay, sh.adapter.maxOverlayOverride.Load())
		require.Equal(t, wantOverlay, sh.adapter.staging.maxOverlayBytes.Load())
	})

	t.Run("WaitsThroughPauseAndDrainOps", func(t *testing.T) {
		_, _, _, _, _, _, sh := openTestShardEnv(t, 6515, false, func(o *ShardOptions) {
			o.ArenaMaxBytes = 16 << 20
			o.FinalizePoolMaxBytes = 1 << 20
			o.OverlayBytes = 12 << 20
		})
		tbl := sh.Table()
		require.NotNil(t, tbl)

		const (
			wantArena    int64 = 4 << 20
			wantFinalize int64 = 256 << 10
			wantOverlay  int64 = 7 << 20
		)

		sh.Runtime().PauseAndDrainOps()
		resumed := false
		defer func() {
			if !resumed {
				sh.Runtime().ResumeOps()
			}
		}()

		done := make(chan struct{}, 3)
		go func() {
			sh.SetArenaMaxBytes(wantArena)
			done <- struct{}{}
		}()
		go func() {
			sh.SetFinalizePoolMaxBytes(wantFinalize)
			done <- struct{}{}
		}()
		go func() {
			sh.SetMaxOverlayBytes(wantOverlay)
			done <- struct{}{}
		}()

		waitUntil(t, 2*time.Second, nil, func() bool {
			return sh.adapter.hasArenaMaxOverride.Load() &&
				sh.adapter.hasFinalizeMaxOverride.Load() &&
				sh.adapter.hasMaxOverlayOverride.Load()
		}, "wait for budget overrides to be stored while ops are paused")

		// Non-waiting budget readers immediately reflect stored overrides while paused.
		require.Equal(t, wantArena, sh.ArenaMaxBytes())
		require.Equal(t, wantFinalize, sh.FinalizePoolMaxBytes())
		require.Equal(t, wantOverlay, sh.MaxOverlayBytes())

		select {
		case <-done:
			t.Fatal("budget setter returned while PauseAndDrainOps was still active")
		default:
		}

		resumed = true
		sh.Runtime().ResumeOps()

		for range 3 {
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for budget setter after ResumeOps")
			}
		}

		require.Equal(t, wantArena, tbl.ArenaMaxBytes())
		require.Equal(t, wantFinalize, tbl.FinalizePoolMaxBytes())
		require.Equal(t, wantOverlay, tbl.OverlayBudget())
		require.Equal(t, wantOverlay, sh.adapter.staging.maxOverlayBytes.Load())
	})
}

// a record has a WAL LSN before it is in the overlay, and lastLSN goes up
// only at the overlay insert.  a smaller cap must not apply to that record,
// so the shrink barrier must cover the WAL staged LSN.
func TestShardShrinkArenaMaxBytesCoversWALStagedLSN(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_100_000, 0))
	w, err := wal.Open(sim.NewSimFS(sim.NewRand(6901)), wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })
	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:        69,
		VShard:         69,
		WAL:            w,
		Clock:          clk,
		Term:           1,
		CommitTracking: true,
		DeferApply:     true,
		ArenaMaxBytes:  64 << 10,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sh.Close() })

	// a stage that has its WAL LSN and did not insert into the overlay.
	st, err := sh.Stage([]byte("staged-not-in-overlay"))
	require.NoError(t, err)
	tbl := sh.Table()
	require.Less(t, tbl.lastLSN.Load(), st.LSN)

	sh.SetArenaMaxBytes(4 << 10)
	require.GreaterOrEqual(t, tbl.arenaShrinkBarrierLSN.Load(), st.LSN)

	// a larger cap does not move the barrier.
	before := tbl.arenaShrinkBarrierLSN.Load()
	st2, err := sh.Stage([]byte("staged-after-shrink"))
	require.NoError(t, err)
	sh.SetArenaMaxBytes(64 << 10)
	require.Equal(t, before, tbl.arenaShrinkBarrierLSN.Load())
	require.Less(t, before, st2.LSN)
}
