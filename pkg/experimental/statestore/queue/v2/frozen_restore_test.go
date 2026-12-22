package queuev2

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

func TestArenaAllocBypassCapAccounting(t *testing.T) {
	t.Run("slab_and_jumbo_mixed_with_budget_and_maxBytes", func(t *testing.T) {
		budget := NewElasticArenaBudget(ArenaBudgetConfig{
			TotalBytes:         4096,
			TenantHardCapBytes: 2048,
		})
		defer budget.Close()

		a := NewArena(ArenaConfig{
			Budget:             budget,
			MaxBytes:           2048,
			IdleSlabHysteresis: -1,
		})
		defer a.Close()

		l1 := [16]byte{1, 2, 3}
		slabPayload := bytes.Repeat([]byte{'A'}, 1024)
		jumboPayload := bytes.Repeat([]byte{'J'}, 40<<10)

		// 1 normal allocation consumes general credits.
		hNorm, err := a.Alloc(l1, slabPayload)
		require.NoError(t, err)
		require.Equal(t, int64(1024), budget.L1Bytes(l1))

		// Bypass cap for both slab and jumbo payloads well above MaxBytes,
		// TenantHardCapBytes, and ElasticArenaBudget.TotalBytes.
		hBypassSlab, err := a.AllocBypassCap(l1, slabPayload)
		require.NoError(t, err)
		hBypassJumbo, err := a.AllocBypassCap(l1, jumboPayload)
		require.NoError(t, err)

		// Normal Alloc must observe totalUsed (including usedBypassBytes) against MaxBytes.
		_, err = a.Alloc(l1, slabPayload)
		require.ErrorIs(t, err, queue.ErrArenaFull)

		// Budget L1 tracking must only reflect the normal allocation.
		require.Equal(t, int64(1024), budget.L1Bytes(l1))
		require.NoError(t, budget.CheckConservation())

		// Verify payloads intact.
		gotSlab, ok := a.BytesCopy(hBypassSlab)
		require.True(t, ok)
		require.Equal(t, slabPayload, gotSlab)
		gotJumbo, ok := a.BytesCopy(hBypassJumbo)
		require.True(t, ok)
		require.Equal(t, jumboPayload, gotJumbo)

		// Free normal handle FIRST, then bypassed handles (including via snapshot pin).
		require.True(t, a.Free(hNorm))
		require.Equal(t, int64(0), budget.L1Bytes(l1))

		a.BeginSnapshotPin()
		require.True(t, a.Free(hBypassSlab))
		require.True(t, a.Free(hBypassJumbo))
		a.EndSnapshotPin()

		// All Arena and ElasticArenaBudget counters must return to exact 0 baseline.
		st := a.Stats()
		require.Zero(t, st.LiveItems)
		require.Zero(t, st.LiveBytes)
		require.Zero(t, st.AllocatedBytes)
		require.Zero(t, st.AllocatedChunks)
		require.Zero(t, st.GrantedBytes)
		require.Zero(t, st.HeadroomBytes)

		bst := budget.Stats()
		require.Zero(t, bst.GrantedGeneralBytes)
		require.Zero(t, bst.UsedGeneralBytes)
		require.Zero(t, bst.UsedHeadroomBytes)
		require.Zero(t, bst.ActiveArenas)
		require.Equal(t, bst.GeneralPoolBytes, bst.FreeGeneralBytes)
		require.Equal(t, bst.ReservedHeadroomBytes, bst.FreeHeadroomBytes)
		require.NoError(t, budget.CheckConservation())
	})

	t.Run("detach_and_close_with_live_bypassed_handles", func(t *testing.T) {
		budget := NewElasticArenaBudget(ArenaBudgetConfig{
			TotalBytes:         4096,
			TenantHardCapBytes: 2048,
		})
		defer budget.Close()

		a := NewArena(ArenaConfig{
			Budget:             budget,
			MaxBytes:           1024,
			IdleSlabHysteresis: -1,
		})

		l1 := [16]byte{9}
		hNorm, err := a.Alloc(l1, bytes.Repeat([]byte{'N'}, 512))
		require.NoError(t, err)
		hByp, err := a.AllocBypassCap(l1, bytes.Repeat([]byte{'B'}, 2048))
		require.NoError(t, err)

		// Unregister while both normal and bypassed handles are live.
		budget.Unregister(a)
		require.Zero(t, budget.L1Bytes(l1))
		require.NoError(t, budget.CheckConservation())

		// Free both handles while detached: must not underflow.
		require.True(t, a.Free(hByp))
		require.True(t, a.Free(hNorm))
		st := a.Stats()
		require.Zero(t, st.LiveItems)
		require.Zero(t, st.LiveBytes)
		require.Zero(t, st.AllocatedBytes)

		// Close with live bypassed handle must also leave budget conserved.
		a2 := NewArena(ArenaConfig{Budget: budget, MaxBytes: 512})
		_, err = a2.AllocBypassCap(l1, bytes.Repeat([]byte{'C'}, 4096))
		require.NoError(t, err)
		a2.Close()
		require.NoError(t, budget.CheckConservation())
		require.Zero(t, budget.Stats().UsedGeneralBytes)
		require.Zero(t, budget.Stats().GrantedGeneralBytes)
	})
}

func TestFrozenPartitionLowMemoryRestore(t *testing.T) {
	ctx := context.Background()

	type testCase struct {
		name             string
		usePebble        bool
		reopenMaxBytes   int64
		reopenBudgetSize int64
		reopenHardCap    int64
	}
	cases := []testCase{
		{
			name:           "pebble_tiny_arena_max_bytes",
			usePebble:      true,
			reopenMaxBytes: 256,
		},
		{
			name:             "pebble_tiny_elastic_budget_and_tenant_cap",
			usePebble:        true,
			reopenBudgetSize: 2048,
			reopenHardCap:    1024,
		},
		{
			name:             "pebble_tiny_elastic_budget_no_tenant_cap",
			usePebble:        true,
			reopenBudgetSize: 2048,
			reopenHardCap:    0,
		},
		{
			name:           "mempool_tiny_arena_max_bytes",
			usePebble:      false,
			reopenMaxBytes: 256,
		},
		{
			name:             "mempool_tiny_elastic_budget_and_tenant_cap",
			usePebble:        false,
			reopenBudgetSize: 2048,
			reopenHardCap:    1024,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clk := sim.NewSimClock(time.Unix(1_769_000_000, 0))
			fs := sim.NewSimFS(sim.NewRand(12345))
			fs.SetRequireAlignedIO(coldlog.PageSize)
			coldFS := sim.NewSimFS(sim.NewRand(54321))
			coldFS.SetRequireAlignedIO(coldlog.PageSize)
			ioPool := sys.NewIOPool(0, true)
			defer ioPool.Close()
			readPool, err := coldlog.NewReadBufferPool(coldlog.ReadBufferPoolConfig{
				MaxNodeBytes:   8 << 20,
				MaxTenantBytes: 4 << 20,
			})
			require.NoError(t, err)

			const (
				groupID uint32                   = 77
				partID  partition.PartitionID    = 11
				epoch1  partition.OwnershipEpoch = 1
				epoch2  partition.OwnershipEpoch = 2
			)

			var (
				pool    *pebblepool.Pool
				memPool *pebblepool.MemPool
			)
			if tc.usePebble {
				pool, err = pebblepool.Open(pebblepool.PoolConfig{
					Dir:           t.TempDir(),
					Class:         pebblepool.ClassQueue,
					NumDBs:        1,
					MemTableBytes: 1 << 20,
					Clock:         clk,
				})
				require.NoError(t, err)
				defer func() { _ = pool.Close() }()
			} else {
				memPool, err = pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, clk)
				require.NoError(t, err)
			}

			openHandles := func(create bool, arenaMaxBytes int64, budget *ElasticArenaBudget) (
				*Partition,
				*coldstore.Store,
				*coldlog.Store,
				*pebblepool.PartitionHandle,
				*pebblepool.MemPartitionHandle,
			) {
				cl, err := coldlog.Open(coldlog.Config{
					FS:                 coldFS,
					Clock:              clk,
					IOPool:             ioPool,
					ReadPool:           readPool,
					PartitionID:        uint32(partID),
					Epoch:              uint64(epoch1),
					SegmentTargetBytes: 16 << 10,
					FlushThreshold:     8 << 10,
				})
				require.NoError(t, err)

				var (
					ph  *pebblepool.PartitionHandle
					mh  *pebblepool.MemPartitionHandle
					idx coldstore.IndexBackend
				)
				if tc.usePebble {
					if create {
						ph, err = pool.DBForGroup(groupID).CreatePartition(ctx, groupID, partID, uint64(epoch1))
					} else {
						ph, err = pool.DBForGroup(groupID).OpenPartition(groupID, partID)
					}
					require.NoError(t, err)
					idx = coldstore.NewPebbleBackend(ph)
				} else {
					if create {
						mh, err = memPool.CreatePartition(ctx, groupID, partID, uint64(epoch1))
					} else {
						mh, err = memPool.OpenPartition(groupID, partID)
					}
					require.NoError(t, err)
					idx = coldstore.NewMemBackend(mh)
				}

				cs, err := coldstore.Open(coldstore.Config{
					ColdLog:   cl,
					Index:     idx,
					Pebble:    ph,
					Mem:       mh,
					Clock:     clk,
					SingleCut: true,
				})
				require.NoError(t, err)

				p, err := Open(ctx, Config{
					PartitionID:      partID,
					OwnershipEpoch:   epoch1,
					ColdStore:        cs,
					Index:            idx,
					FS:               fs,
					Clock:            clk,
					Budget:           budget,
					ArenaMaxBytes:    arenaMaxBytes,
					DirectColdLeadMS: 60_000,
					HotHeadMaxItems:  32,
				})
				require.NoError(t, err)
				return p, cs, cl, ph, mh
			}

			closeHandles := func(
				p *Partition,
				cs *coldstore.Store,
				cl *coldlog.Store,
				ph *pebblepool.PartitionHandle,
				mh *pebblepool.MemPartitionHandle,
			) {
				require.NoError(t, p.Close())
				require.NoError(t, cs.Close())
				require.NoError(t, cl.Close())
				if ph != nil {
					require.NoError(t, ph.Close())
				}
				if mh != nil {
					require.NoError(t, mh.Close())
				}
			}

			// Step 1: Open with generous memory, enqueue hot items (slab + jumbo),
			// cold items, and lease 2 hot items into inProg.
			initBudget := NewElasticArenaBudget(ArenaBudgetConfig{TotalBytes: 4 << 20})
			p1, cs1, cl1, ph1, mh1 := openHandles(true, 0, initBudget)

			var ptr queue.PointerKey
			ptr.Scope.L1 = [16]byte{1}
			ptr.Scope.L2 = [16]byte{2}
			ptr.Scope.L3 = [16]byte{3}
			ptr.Scope.L4 = [16]byte{4}
			ptr.BucketVer = 1
			ptr.BucketID = 101
			ptr.KeyHash = 202

			nowMS := clk.NowMS()
			expectedPayloads := make(map[string][]byte)

			// 6 hot items (including 2 that will be leased, plus 1 jumbo > 32 KiB).
			for i := range 6 {
				id := fmt.Sprintf("hot-%02d", i)
				payload := bytes.Repeat([]byte{byte('A' + i)}, 2048)
				if i == 5 {
					payload = bytes.Repeat([]byte{'J'}, 40<<10)
				}
				_, err := p1.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptr,
					ItemID:  []byte(id),
					AtMS:    nowMS + int64(i*10),
					Payload: payload,
				})
				require.NoError(t, err)
				expectedPayloads[id] = payload
			}

			// 2 cold items (beyond DirectColdLeadMS).
			for i := range 2 {
				id := fmt.Sprintf("cold-%02d", i)
				payload := bytes.Repeat([]byte{byte('a' + i)}, 2048)
				_, err := p1.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptr,
					ItemID:  []byte(id),
					AtMS:    nowMS + 120_000 + int64(i*10),
					Payload: payload,
				})
				require.NoError(t, err)
				expectedPayloads[id] = payload
			}

			// Claim & confirm 2 hot items into inProg.
			clk.Advance(100 * time.Millisecond)
			claimResp, err := p1.ClaimBatch(ctx, ClaimBatchReq{
				Pointer:     ptr,
				MaxItems:    2,
				LeaseTTLMS:  30_000,
				Provisional: true,
				ClientID:    "w1",
			})
			require.NoError(t, err)
			require.Len(t, claimResp.Items, 2)
			var leasedTokens []struct {
				itemKey queue.ItemKey
				token   queue.LogicalLeaseToken
			}
			for _, ci := range claimResp.Items {
				require.False(t, ci.IsCold)
				conf, cerr := p1.ConfirmLease(ctx, ConfirmLeaseReq{
					ItemKey:    ci.ItemKey,
					Token:      ci.Token,
					LeaseTTLMS: 30_000,
					ClientID:   "w1",
				})
				require.NoError(t, cerr)
				leasedTokens = append(leasedTokens, struct {
					itemKey queue.ItemKey
					token   queue.LogicalLeaseToken
				}{itemKey: ci.ItemKey, token: conf.Token})
			}

			// Step 2: Checkpoint and freeze the pebblepool partition (StateFrozen).
			ckptInfo, err := p1.Checkpoint(ctx)
			require.NoError(t, err)
			require.Equal(t, int64(4), p1.Stats().HotItems)
			require.Equal(t, int64(2), p1.Stats().InProgItems)
			require.Equal(t, int64(2), p1.Stats().ColdItems)

			freezeMeta := pebblepool.PartitionMeta{
				State:          pebblepool.StateFrozen,
				OwnershipEpoch: uint64(epoch1),
				FrozenAtSeq:    uint64(ckptInfo.CheckpointSeq),
				FrozenEpoch:    uint64(epoch1),
			}
			if ph1 != nil {
				require.NoError(t, ph1.ApplyControlMeta(freezeMeta, 0))
			} else {
				require.NoError(t, mh1.ApplyControlMeta(freezeMeta, 0))
			}
			require.True(t, cs1.IsFrozen())
			segsBefore := cl1.ListSegments()

			closeHandles(p1, cs1, cl1, ph1, mh1)
			initBudget.Close()

			// Step 3: Reopen under tiny ArenaMaxBytes OR tiny ElasticArenaBudget!
			var reopenBudget *ElasticArenaBudget
			if tc.reopenBudgetSize > 0 {
				reopenBudget = NewElasticArenaBudget(ArenaBudgetConfig{
					TotalBytes:         tc.reopenBudgetSize,
					TenantHardCapBytes: tc.reopenHardCap,
				})
				defer reopenBudget.Close()
			}
			p2, cs2, cl2, ph2, mh2 := openHandles(false, tc.reopenMaxBytes, reopenBudget)
			defer func() {
				closeHandles(p2, cs2, cl2, ph2, mh2)
				if reopenBudget != nil {
					require.NoError(t, reopenBudget.CheckConservation())
					bst := reopenBudget.Stats()
					require.Zero(t, bst.GrantedGeneralBytes)
					require.Zero(t, bst.UsedGeneralBytes)
					require.Zero(t, bst.UsedHeadroomBytes)
					require.Zero(t, bst.ActiveArenas)
				}
			}()

			// Verify frozen partition opened cleanly without mutating coldlog or coldstore!
			require.True(t, cs2.IsFrozen())
			require.Equal(t, segsBefore, cl2.ListSegments(), "frozen reopen must not create or mutate coldlog segments")
			require.Zero(t, cs2.Stats().SpillPoolInUseBytes, "frozen reopen must not buffer spill writes")
			require.Equal(t, int64(4), p2.Stats().HotItems)
			require.Equal(t, int64(2), p2.Stats().InProgItems)
			require.Equal(t, int64(2), p2.Stats().ColdItems)

			// Verify frozen partition neither draws/leaks shared ElasticArenaBudget
			// credits/demand nor allows TryReclaimBytes or PutDirectCold to mutate coldlog!
			require.Zero(t, p2.TryReclaimBytes(1<<20), "frozen partition must refuse TryReclaimBytes")
			_, putErr := cs2.PutDirectCold(ctx, coldstore.SpillEntry{
				QueueID:    1,
				AtMS:       clk.NowMS() + 10_000,
				ItemKey:    queue.HashItemID([]byte("frozen-reject")),
				EnqueueSeq: 999,
				WALSeq:     999,
				Payload:    []byte("must-reject"),
			})
			require.ErrorIs(t, putErr, pebblepool.ErrPartitionFrozen, "PutDirectCold must fail closed on frozen store")
			require.Equal(t, segsBefore, cl2.ListSegments(), "rejected TryReclaimBytes/PutDirectCold must not mutate coldlog")
			if reopenBudget != nil {
				require.NoError(t, reopenBudget.CheckConservation())
				bst := reopenBudget.Stats()
				require.Zero(t, bst.GrantedGeneralBytes, "frozen reopen must not draw shared general credits")
				require.Zero(t, bst.UsedHeadroomBytes, "frozen reopen must not draw shared headroom credits")
				require.Zero(t, bst.ActiveArenas, "frozen reopen must not mark frozen arena active in shared budget")
				require.Zero(t, reopenBudget.floorNeedCount.Load(), "frozen reopen must not leak floorNeedCount")
				require.Zero(t, reopenBudget.fairNeedCount.Load(), "frozen reopen must not leak fairNeedCount")
			}

			// Verify every hot, leased inProg, and cold item payload is intact!
			for id, wantPayload := range expectedPayloads {
				it, gerr := p2.GetItem(ctx, queue.HashItemID([]byte(id)))
				require.NoError(t, gerr, "missing item %s after frozen low-memory reopen", id)
				require.Equal(t, wantPayload, it.Payload, "payload mismatch for %s", id)
			}

			// Step 4: Unfreeze back to StateActive, drain all items (AckLease +
			// CancelItem), and assert Arena + ElasticArenaBudget return to exact 0!
			if ph2 != nil {
				require.NoError(t, ph2.Unfreeze(uint64(epoch2), 0))
			} else {
				require.NoError(t, mh2.Unfreeze(uint64(epoch2), 0))
			}
			require.False(t, cs2.IsFrozen())

			// Verify PauseReclaim blocks TryReclaimBytes while active (preventing
			// freeze-window spills between Checkpoint and applyPoolMeta(StateFrozen)).
			p2.PauseReclaim()
			require.Zero(t, p2.TryReclaimBytes(1<<20), "PauseReclaim must suppress TryReclaimBytes")
			p2.ResumeReclaim()

			for _, lt := range leasedTokens {
				require.NoError(t, p2.AckLease(ctx, AckLeaseReq{
					ItemKey:  lt.itemKey,
					Token:    lt.token,
					ClientID: "w1",
				}))
			}
			for id := range expectedPayloads {
				ik := queue.HashItemID([]byte(id))
				err := p2.CancelItem(ctx, queue.CancelItemReq{
					Pointer:    ptr,
					ItemIDHash: ik,
				})
				if err != nil {
					require.ErrorIs(t, err, queue.ErrNotFound)
				}
			}

			require.Equal(t, int64(0), p2.Stats().HotItems)
			require.Equal(t, int64(0), p2.Stats().InProgItems)
			require.Equal(t, int64(0), p2.Stats().ColdItems)

			p2.arena.ReclaimIdleSlabs()
			ast := p2.arena.Stats()
			require.Zero(t, ast.LiveItems)
			require.Zero(t, ast.LiveBytes)
			require.Zero(t, ast.AllocatedBytes)
			require.Zero(t, ast.AllocatedChunks)
			require.Zero(t, ast.GrantedBytes)
			require.Zero(t, ast.HeadroomBytes)
			if reopenBudget != nil {
				require.Zero(t, reopenBudget.L1Bytes(ptr.Scope.L1))
				require.NoError(t, reopenBudget.CheckConservation())
				bst := reopenBudget.Stats()
				require.Zero(t, bst.GrantedGeneralBytes)
				require.Zero(t, bst.UsedGeneralBytes)
				require.Zero(t, bst.UsedHeadroomBytes)
				require.Zero(t, bst.ActiveArenas)
			}
		})
	}
}
