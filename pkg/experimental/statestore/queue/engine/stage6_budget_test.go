package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func TestStage6DefaultBudgetConstants(t *testing.T) {
	require.Equal(t, int64(256<<20), DefaultQueueArenaMaxBytes)
	require.Equal(t, 100_000, DefaultReadyHubMaxEntries)
	require.Equal(t, 10_000, DefaultReadyHubMaxEntriesPerScope)
}

func TestStage6TinyArenaCapSpillAndRecover(t *testing.T) {
	ctx := context.Background()
	const tinyCap int64 = 1 << 20 // 1 MiB off-heap arena cap

	coldIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/stage6-tiny-arena-coldidx",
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

func TestStage6DynamicSetArenaMaxBytesTightening(t *testing.T) {
	ctx := context.Background()
	const (
		initialCap   int64 = 16 << 20 // 16 MiB
		tightenedCap int64 = 2 << 20  // 2 MiB
	)

	coldIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/stage6-dynamic-cap-coldidx",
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

func TestStage6TinyReadyHubBoundedRotationRecovery(t *testing.T) {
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

func TestStage6PebbleColdIndexCompactionStats(t *testing.T) {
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
		Dir:           "/stage6-coldidx-compaction",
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

func TestStage6CheckpointRestoreAndSnapshotInstallExceedingShrunkArenaCap(t *testing.T) {
	ctx := context.Background()
	const (
		primaryCap  int64 = 16 << 20 // 16 MiB
		shrunkCap   int64 = 1 << 20  // 1 MiB
		numPtrs           = 6
		itemsPerPtr       = 32 // 192 items * 16 KiB class-4 chunk = 3 MiB hot items
		payloadLen        = 14 << 10
	)

	primaryColdIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/stage6-shrunk-restore-primary-coldidx",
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
		"primary must hold >= 3 MiB of hot items before checkpoint")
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
		Dir:           "/stage6-shrunk-restore-recv-coldidx",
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
