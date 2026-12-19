package engine

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/stretchr/testify/require"
)

type prefetchCountingColdStore struct {
	*coldqueue.ODirectFIFOWheelStore
	readItemsBatchCalls atomic.Int64
	readItemAtCalls     atomic.Int64
}

func (c *prefetchCountingColdStore) ReadItemsBatch(ctx context.Context, vshard coldqueue.VShardID, reqs []coldqueue.ReadItemReq) ([]coldqueue.ReadItemResult, error) {
	c.readItemsBatchCalls.Add(1)
	return c.ODirectFIFOWheelStore.ReadItemsBatch(ctx, vshard, reqs)
}

func (c *prefetchCountingColdStore) ReadItemAt(
	ctx context.Context,
	vshard coldqueue.VShardID,
	ptr coldqueue.PointerHash,
	itemIDHash queue.ItemKey,
	enqueueLSN uint64,
	mutLSN uint64,
	atMS int64,
	hint coldqueue.ColdLocHint,
) (coldqueue.ColdItem, bool, error) {
	c.readItemAtCalls.Add(1)
	return c.ODirectFIFOWheelStore.ReadItemAt(ctx, vshard, ptr, itemIDHash, enqueueLSN, mutLSN, atMS, hint)
}

func (c *prefetchCountingColdStore) resetReadCounts() {
	c.readItemsBatchCalls.Store(0)
	c.readItemAtCalls.Store(0)
}

type prefetchCountingColdIndex struct {
	*batchCountingColdIndex
	scanShallowCalls atomic.Int64
}

func (w *prefetchCountingColdIndex) ScanShallowFIFO(opts ShallowFIFOScanOptions, maxValidEpoch uint64, aborted []EpochRange) ([]ShallowFIFOItem, error) {
	w.scanShallowCalls.Add(1)
	return w.batchCountingColdIndex.ScanShallowFIFO(opts, maxValidEpoch, aborted)
}

func (w *prefetchCountingColdIndex) resetAllCounts() {
	w.resetCounts()
	w.scanShallowCalls.Store(0)
}

type followerPrefetchTestEnv struct {
	tbl     *Table
	log     *LocalLog
	clk     *sim.SimClock
	cold    *prefetchCountingColdStore
	coldIdx *prefetchCountingColdIndex
	cache   *pebble.Cache
}

func openFollowerPrefetchTestEnv(t testing.TB, disableShallow bool, asyncMode AsyncColdSpillMode, useRealClock bool) *followerPrefetchTestEnv {
	t.Helper()
	dir := t.TempDir()
	var clk sys.Clock
	var simClk *sim.SimClock
	if useRealClock {
		clk = &sys.RealClock{}
	} else {
		simClk = sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
		clk = simClk
	}
	coldFS := sim.NewSimFS(sim.NewRand(1717))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	baseCold, err := coldqueue.Open(coldqueue.Options{
		FS:                    coldFS,
		Clock:                 clk,
		SyncIO:                false,
		PromoteThresholdBytes: 4 << 10,
		MaxStagingBytes:       256 << 10,
	})
	require.NoError(t, err)
	countingCold := &prefetchCountingColdStore{ODirectFIFOWheelStore: baseCold}

	sharedCache := pebble.NewCache(4 << 20)
	baseIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           filepath.Join(dir, "coldidx"),
		Cache:         sharedCache,
		MemTableBytes: 1 << 20,
	})
	require.NoError(t, err)
	countingIdx := &prefetchCountingColdIndex{
		batchCountingColdIndex: &batchCountingColdIndex{ColdIndex: baseIdx},
	}

	log := NewLocalLog()
	log.AutoCommit = true
	log.AutoPersist = true

	tbl, err := NewTable(TableOptions{
		VShard:                 17,
		Log:                    log,
		Clock:                  clk,
		Cold:                   countingCold,
		ColdIndex:              countingIdx,
		MaxKHot:                2,
		MinKHot:                1,
		DisableShallowColdFIFO: disableShallow,
		AsyncColdSpill:         asyncMode,
	})
	require.NoError(t, err)
	log.BindTable(tbl)

	t.Cleanup(func() {
		_ = tbl.Close()
		_ = baseIdx.Close()
		_ = baseCold.Close()
		sharedCache.Unref()
	})
	return &followerPrefetchTestEnv{
		tbl:     tbl,
		log:     log,
		clk:     simClk,
		cold:    countingCold,
		coldIdx: countingIdx,
		cache:   sharedCache,
	}
}

func stageFollowerColdItems(
	t testing.TB,
	env *followerPrefetchTestEnv,
	ptr queue.PointerKey,
	gid [16]byte,
	prefix string,
	count int,
	payloadSize int,
) (coldItems []queue.StoredItem, nextLSN uint64) {
	t.Helper()
	ctx := context.Background()
	now := env.tbl.clock.NowMS()
	lsn := env.tbl.Stats().AppliedLSN

	// Enqueue via AddReplicated (simulating follower replication) and spill so
	// items live in cold storage (both ODirect and shallow depending on env).
	for i := range count {
		lsn++
		itemID := []byte(fmt.Sprintf("%s-%04d", prefix, i))
		ck := []byte(fmt.Sprintf("ck-%04d", i))
		pl := bytes.Repeat([]byte{byte('a' + (i % 26))}, payloadSize)
		mut := Mutation{
			Op:             OpEnqueue,
			Pointer:        ptr,
			GroupID:        gid,
			ItemIDHash:     queue.HashItemID(itemID),
			AtMS:           now + int64(i+1),
			NowMS:          now,
			ItemID:         itemID,
			ConstraintKeys: ck,
			Payload:        pl,
		}
		require.NoError(t, env.tbl.AddReplicated(lsn, AppendMutations(nil, []Mutation{mut})))
	}
	env.tbl.committed.Store(lsn)
	require.NoError(t, env.tbl.Apply(lsn))
	env.tbl.SetPersistedCommitLSN(lsn)
	env.tbl.DrainAsyncSpills()

	// Deterministically spill tail down to 0 or 1 hot item so plenty of items
	// reside in cold storage.
	require.NoError(t, env.tbl.spillPointerUpTo(ptr, 1, lsn))
	env.tbl.DrainAsyncSpills()

	for i := range count {
		id := []byte(fmt.Sprintf("%s-%04d", prefix, i))
		h := queue.HashItemID(id)
		it, err := env.tbl.GetItem(ctx, h)
		require.NoError(t, err)
		if it.Location == queue.ItemLocCold {
			coldItems = append(coldItems, it)
		}
	}
	require.NotEmpty(t, coldItems, "expected cold items after spill")
	return coldItems, lsn + 1
}

func makeReplicatedClaimPayload(ptr queue.PointerKey, it queue.StoredItem, nowMS int64, leaseTok uint64, expectedMutLSN uint64) []byte {
	mut := Mutation{
		Op:             OpClaim,
		Pointer:        ptr,
		ItemIDHash:     it.ItemIDHash,
		GroupID:        it.GroupID,
		AtMS:           it.AtMS,
		EnqueueLSN:     it.EnqueueLSN,
		ExpectedMutLSN: expectedMutLSN,
		NowMS:          nowMS,
		LeaseToken:     leaseTok,
		LeaseExpiresAt: nowMS + 60_000,
		OwnerID:        [16]byte{0x42},
	}
	return AppendMutations(nil, []Mutation{mut})
}

func TestFollowerPrefetch_EndToEndODirectAndShallowZeroSyncReads(t *testing.T) {
	for _, tc := range []struct {
		name           string
		disableShallow bool
	}{
		{name: "ODirect", disableShallow: true},
		{name: "ShallowPebble", disableShallow: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := openFollowerPrefetchTestEnv(t, tc.disableShallow, AsyncColdSpillEnabled, false)
			require.NotNil(t, env.tbl.followerPrefetch)

			ptr := makeTestPointerKey(1, 2, 3, 4, 1, 101, 1)
			gid := makeGroupIDWithTS(env.clk.NowMS(), 101)

			coldItems, lsn := stageFollowerColdItems(t, env, ptr, gid, "pf-"+tc.name, 20, 512)
			require.GreaterOrEqual(t, len(coldItems), 10)

			env.clk.Advance(time.Second)
			claimNow := env.clk.NowMS()

			// Enqueue replicated OpClaim records for every cold item.
			type claimMeta struct {
				item  queue.StoredItem
				token uint64
			}
			claims := make([]claimMeta, 0, len(coldItems))
			lastLSN := lsn - 1
			for i, it := range coldItems {
				tok := env.tbl.leaseTokenPrefix | uint64(5000+i)
				payload := makeReplicatedClaimPayload(ptr, it, claimNow, tok, it.EnqueueLSN)
				require.NoError(t, env.tbl.AddReplicated(lsn, payload))
				claims = append(claims, claimMeta{item: it, token: tok})
				lastLSN = lsn
				lsn++
			}

			// Raise committed and wake prefetcher, then deterministically wait
			// for the background prefetch pass to finish BEFORE Apply runs.
			env.tbl.committed.Store(lastLSN)
			env.tbl.maybeWakeFollowerPrefetch()
			env.tbl.DrainFollowerPrefetch()

			require.GreaterOrEqual(t, env.tbl.followerPrefetch.prefetchedItems.Load(), uint64(len(claims)),
				"prefetcher must warm all cold OpClaim items")

			// Reset counters right before Apply to verify ZERO synchronous
			// Pebble / ODirect reads happen on runApplier!
			env.cold.resetReadCounts()
			env.coldIdx.resetAllCounts()

			require.NoError(t, env.tbl.Apply(lastLSN))

			require.Zero(t, env.cold.readItemsBatchCalls.Load(), "Apply must perform 0 synchronous ReadItemsBatch calls on warm prefetch")
			require.Zero(t, env.cold.readItemAtCalls.Load(), "Apply must perform 0 synchronous ReadItemAt calls on warm prefetch")
			require.Zero(t, env.coldIdx.getItemsBatchCalls.Load(), "Apply must perform 0 synchronous GetItemsBatch calls on warm prefetch")
			require.Zero(t, env.coldIdx.scanShallowCalls.Load(), "Apply must perform 0 synchronous ScanShallowFIFO calls on warm prefetch")
			require.Equal(t, uint64(len(claims)), env.tbl.followerPrefetch.cacheHits.Load(), "every cold OpClaim must hit prefetch cache")

			// Verify every item landed in InProg with exact ItemID, ConstraintKeys,
			// and Payload, and that AckLease succeeds cleanly.
			ctx := context.Background()
			for _, cl := range claims {
				got, err := env.tbl.GetItem(ctx, cl.item.ItemIDHash)
				require.NoError(t, err)
				require.Equal(t, queue.ItemLocInProg, got.Location)
				require.Equal(t, cl.item.ItemID, got.ItemID)
				require.Equal(t, cl.item.ConstraintKeys, got.ConstraintKeys)
				require.Equal(t, cl.item.Payload, got.Payload)

				// Ack via replicated OpAckLease.
				ackPayload := AppendMutations(nil, []Mutation{{
					Op:         OpAckLease,
					ItemIDHash: cl.item.ItemIDHash,
					LeaseToken: cl.token,
					NowMS:      claimNow + 10,
				}})
				require.NoError(t, env.tbl.AddReplicated(lsn, ackPayload))
				env.tbl.committed.Store(lsn)
				require.NoError(t, env.tbl.Apply(lsn))
				lsn++

				_, err = env.tbl.GetItem(ctx, cl.item.ItemIDHash)
				require.ErrorIs(t, err, queue.ErrNotFound)
			}
			require.Zero(t, env.tbl.Stats().InProgCount)
		})
	}
}

func TestFollowerPrefetch_InvalidationCancelItemPointerBulk(t *testing.T) {
	for _, kind := range []string{"CancelItem", "CancelPointer", "BulkCancel"} {
		t.Run(kind, func(t *testing.T) {
			env := openFollowerPrefetchTestEnv(t, true, AsyncColdSpillEnabled, false)
			ptr := makeTestPointerKey(1, 2, 3, 4, 1, 202, 1)
			gid := makeGroupIDWithTS(env.clk.NowMS(), 202)
			otherPtr := makeTestPointerKey(1, 2, 3, 4, 1, 203, 1)
			otherGID := makeGroupIDWithTS(env.clk.NowMS(), 203)

			// Seed a second cold pointer so coldItemCount stays > 0 even after
			// OpCancelPointer(ptr), forcing OpClaim through resolveApplyColdOffLock.
			_, _ = stageFollowerColdItems(t, env, otherPtr, otherGID, "other-"+kind, 4, 128)
			coldItems, lsn := stageFollowerColdItems(t, env, ptr, gid, "cancel-"+kind, 8, 256)
			target := coldItems[0]

			env.clk.Advance(time.Second)
			now := env.clk.NowMS()

			// Stage cancel first, then OpClaim after it. Prefetcher scans ahead
			// and caches target BEFORE cancel applies!
			var cancelMut Mutation
			switch kind {
			case "CancelItem":
				cancelMut = Mutation{
					Op:         OpCancelItem,
					Pointer:    ptr,
					ItemIDHash: target.ItemIDHash,
					GroupID:    target.GroupID,
				}
			case "CancelPointer":
				cancelMut = Mutation{
					Op:      OpCancelPointer,
					Pointer: ptr,
				}
			case "BulkCancel":
				cancelMut = Mutation{
					Op:         OpBulkCancel,
					GroupScope: ptr.Scope.L4,
					StartMS:    0,
					EndMS:      target.AtMS + 10_000,
				}
			}
			cancelLSN := lsn
			claimLSN := lsn + 1
			tok := env.tbl.leaseTokenPrefix | 9001

			require.NoError(t, env.tbl.AddReplicated(cancelLSN, AppendMutations(nil, []Mutation{cancelMut})))
			require.NoError(t, env.tbl.AddReplicated(claimLSN, makeReplicatedClaimPayload(ptr, target, now, tok, target.EnqueueLSN)))

			// Commit both records and let prefetcher warm the cache BEFORE Apply runs.
			env.tbl.committed.Store(claimLSN)
			env.tbl.maybeWakeFollowerPrefetch()
			env.tbl.DrainFollowerPrefetch()

			entries, _ := env.tbl.followerPrefetch.stats()
			require.Equal(t, 1, entries, "target OpClaim must be prefetched before cancel applies")

			// Apply cancel + claim: cancel runs first, recording tombstone;
			// claim's resolveApplyColdOffLock must reject the prefetched entry!
			require.NoError(t, env.tbl.Apply(claimLSN))

			require.GreaterOrEqual(t, env.tbl.followerPrefetch.cacheRejects.Load(), uint64(1),
				"canceled prefetched item must be rejected by IsColdItemDead")
			require.Zero(t, env.tbl.followerPrefetch.cacheHits.Load(),
				"canceled prefetched item must never be accepted as a cache hit")
			require.Zero(t, env.tbl.Stats().InProgCount, "canceled item must not be leased")
			_, err := env.tbl.GetItem(context.Background(), target.ItemIDHash)
			require.ErrorIs(t, err, queue.ErrNotFound)
		})
	}
}

func TestFollowerPrefetch_InvalidationMutateItemByID(t *testing.T) {
	env := openFollowerPrefetchTestEnv(t, true, AsyncColdSpillEnabled, false)
	ptr := makeTestPointerKey(1, 2, 3, 4, 1, 303, 1)
	gid := makeGroupIDWithTS(env.clk.NowMS(), 303)

	coldItems, lsn := stageFollowerColdItems(t, env, ptr, gid, "mutate", 10, 256)
	target := coldItems[0]

	env.clk.Advance(time.Second)
	now := env.clk.NowMS()

	// Warm the prefetch cache with the OLD cold version (MutLSN = target.EnqueueLSN)
	// via a replicated OpClaim that we'll truncate after prefetching, or by
	// applying OpMutateItemByID + re-spilling before applying the OpClaim.
	mutLSN := lsn
	newPayload := []byte("fresh-mutated-payload-v2-abcdef")
	newAtMS := now - 50
	mutRec := Mutation{
		Op:                 OpMutateItemByID,
		ItemIDHash:         target.ItemIDHash,
		NowMS:              now,
		AtMS:               newAtMS,
		MutateHasAtMS:      true,
		MutateHasSnapshot:  true,
		ExpectedMutLSN:     target.EnqueueLSN,
		Pointer:            ptr,
		GroupID:            target.GroupID,
		EnqueueLSN:         target.EnqueueLSN,
		ItemID:             target.ItemID,
		ConstraintKeys:     target.ConstraintKeys,
		Payload:            newPayload,
	}
	claimLSN := mutLSN + 1
	tok := env.tbl.leaseTokenPrefix | 9101
	// ExpectedMutLSN = 0 so if a stale prefetch were accepted, it would lease v1!
	claimMut := Mutation{
		Op:             OpClaim,
		Pointer:        ptr,
		ItemIDHash:     target.ItemIDHash,
		GroupID:        target.GroupID,
		AtMS:           newAtMS,
		EnqueueLSN:     target.EnqueueLSN,
		ExpectedMutLSN: 0,
		NowMS:          now,
		LeaseToken:     tok,
		LeaseExpiresAt: now + 60_000,
		OwnerID:        [16]byte{0x77},
	}

	require.NoError(t, env.tbl.AddReplicated(mutLSN, AppendMutations(nil, []Mutation{mutRec})))
	require.NoError(t, env.tbl.AddReplicated(claimLSN, AppendMutations(nil, []Mutation{claimMut})))
	env.tbl.committed.Store(claimLSN)
	env.tbl.maybeWakeFollowerPrefetch()
	env.tbl.DrainFollowerPrefetch()

	// Verify old v1 was prefetched before OpMutateItemByID applies.
	entries, _ := env.tbl.followerPrefetch.stats()
	require.Equal(t, 1, entries)

	// Apply ONLY OpMutateItemByID first, then spill the fresh v2 back to cold
	// so the upcoming OpClaim resolves from cold storage!
	require.NoError(t, env.tbl.Apply(mutLSN))
	env.tbl.SetPersistedCommitLSN(mutLSN)
	// Ensure v2 is spilled to cold (keep kHot=0 on ptr so v2 moves to cold).
	require.NoError(t, env.tbl.spillPointerUpTo(ptr, 0, mutLSN))
	env.tbl.DrainAsyncSpills()

	gotBeforeClaim, err := env.tbl.GetItem(context.Background(), target.ItemIDHash)
	require.NoError(t, err)
	require.Equal(t, queue.ItemLocCold, gotBeforeClaim.Location)
	require.Equal(t, newPayload, gotBeforeClaim.Payload)

	// Now apply OpClaim: stale v1 prefetch must be rejected by coldSuperseded,
	// and fresh v2 must be resolved from cold and leased!
	require.NoError(t, env.tbl.Apply(claimLSN))

	require.GreaterOrEqual(t, env.tbl.followerPrefetch.cacheRejects.Load(), uint64(1),
		"stale pre-mutation prefetched entry must be rejected")
	require.Zero(t, env.tbl.followerPrefetch.cacheHits.Load(),
		"stale pre-mutation prefetched entry must not count as a hit")

	got, err := env.tbl.GetItem(context.Background(), target.ItemIDHash)
	require.NoError(t, err)
	require.Equal(t, queue.ItemLocInProg, got.Location)
	require.Equal(t, newPayload, got.Payload, "leased item must have fresh mutated v2 payload, never stale v1")
}

func TestFollowerPrefetch_InvalidationRestoreTruncateAndPrefetchGen(t *testing.T) {
	env := openFollowerPrefetchTestEnv(t, true, AsyncColdSpillEnabled, false)
	ptr := makeTestPointerKey(1, 2, 3, 4, 1, 404, 1)
	gid := makeGroupIDWithTS(env.clk.NowMS(), 404)

	coldItems, lsn := stageFollowerColdItems(t, env, ptr, gid, "inv", 8, 256)
	baseApplied := env.tbl.AppliedLSN()

	// 1. Truncate clears cache and resets lastScannedLSN so a re-replicated
	//    OpClaim at the same LSN is scanned & prefetched cleanly.
	env.clk.Advance(time.Second)
	now := env.clk.NowMS()
	tok1 := env.tbl.leaseTokenPrefix | 9201
	require.NoError(t, env.tbl.AddReplicated(lsn, makeReplicatedClaimPayload(ptr, coldItems[0], now, tok1, coldItems[0].EnqueueLSN)))
	env.tbl.committed.Store(lsn)
	env.tbl.maybeWakeFollowerPrefetch()
	env.tbl.DrainFollowerPrefetch()

	entries, _ := env.tbl.followerPrefetch.stats()
	require.Equal(t, 1, entries)

	env.tbl.Truncate(baseApplied)
	entries, usedBytes := env.tbl.followerPrefetch.stats()
	require.Zero(t, entries, "Truncate must clear prefetch cache")
	require.Zero(t, usedBytes)

	// Re-replicate at the same LSN with a different cold item and verify scan works.
	tok2 := env.tbl.leaseTokenPrefix | 9202
	require.NoError(t, env.tbl.AddReplicated(lsn, makeReplicatedClaimPayload(ptr, coldItems[1], now, tok2, coldItems[1].EnqueueLSN)))
	env.tbl.committed.Store(lsn)
	env.tbl.maybeWakeFollowerPrefetch()
	env.tbl.DrainFollowerPrefetch()

	entries, _ = env.tbl.followerPrefetch.stats()
	require.Equal(t, 1, entries, "re-replicated OpClaim at truncated LSN must be scanned and prefetched")

	// 2. Bumping coldPrefetchGen (as done by releaseIdxMasksLocked / gcTombstonesAt)
	//    rejects stale cached entries inside resolveApplyColdOffLock.
	env.tbl.coldPrefetchGen.Add(1)
	rejectsBefore := env.tbl.followerPrefetch.cacheRejects.Load()
	resolved, err := env.tbl.resolveApplyColdOffLock(
		[]queue.ItemKey{coldItems[1].ItemIDHash},
		map[queue.ItemKey]struct{}{coldItems[1].ItemIDHash: {}},
		nil,
	)
	require.NoError(t, err)
	require.Equal(t, rejectsBefore+1, env.tbl.followerPrefetch.cacheRejects.Load(),
		"stale coldPrefetchGen entry must be rejected and resolved synchronously")
	require.True(t, resolved.items[coldItems[1].ItemIDHash].found)
	require.True(t, resolved.items[coldItems[1].ItemIDHash].hasPayload)

	// 3. RestoreFromCheckpoint clears cache and bumps restoreGen.
	ckptBytes, wrote, err := env.tbl.SpillAndCheckpoint(context.Background(), baseApplied)
	require.NoError(t, err)
	require.True(t, wrote)

	// Warm cache again before restore.
	env.tbl.Truncate(baseApplied)
	require.NoError(t, env.tbl.AddReplicated(lsn, makeReplicatedClaimPayload(ptr, coldItems[2], now, tok2, coldItems[2].EnqueueLSN)))
	env.tbl.committed.Store(lsn)
	env.tbl.maybeWakeFollowerPrefetch()
	env.tbl.DrainFollowerPrefetch()
	entries, _ = env.tbl.followerPrefetch.stats()
	require.Equal(t, 1, entries)

	oldGen := env.tbl.restoreGen.Load()
	require.NoError(t, env.tbl.RestoreFromCheckpoint(ckptBytes))
	require.Greater(t, env.tbl.restoreGen.Load(), oldGen)
	entries, usedBytes = env.tbl.followerPrefetch.stats()
	require.Zero(t, entries, "RestoreFromCheckpoint must clear prefetch cache")
	require.Zero(t, usedBytes)

	// Verify stale restoreGen entry cannot be taken even if manually inserted.
	staleClaim := &prefetchedColdClaim{
		key:        coldItems[2].ItemIDHash,
		restoreGen: oldGen,
		sizeBytes:  256,
	}
	env.tbl.followerPrefetch.mu.Lock()
	if env.tbl.followerPrefetch.entries == nil {
		env.tbl.followerPrefetch.entries = make(map[queue.ItemKey]*prefetchedColdClaim)
	}
	env.tbl.followerPrefetch.entries[staleClaim.key] = staleClaim
	env.tbl.followerPrefetch.appendTailLocked(staleClaim)
	env.tbl.followerPrefetch.entryCount.Store(int64(len(env.tbl.followerPrefetch.entries)))
	env.tbl.followerPrefetch.mu.Unlock()

	gotPF, ok := env.tbl.followerPrefetch.take(staleClaim.key, env.tbl.restoreGen.Load())
	require.False(t, ok, "stale restoreGen entry must be rejected by take()")
	require.Nil(t, gotPF)
}

func TestFollowerPrefetch_RestoreRaceNoStaleAdmitOrPoisonLastScannedLSN(t *testing.T) {
	env := openFollowerPrefetchTestEnv(t, true, AsyncColdSpillEnabled, false)
	ptr := makeTestPointerKey(1, 2, 3, 4, 1, 455, 1)
	gid := makeGroupIDWithTS(env.clk.NowMS(), 455)

	coldItems, lsn := stageFollowerColdItems(t, env, ptr, gid, "restore-race", 8, 256)
	baseApplied := env.tbl.AppliedLSN()

	ckptBytes, wrote, err := env.tbl.SpillAndCheckpoint(context.Background(), baseApplied)
	require.NoError(t, err)
	require.True(t, wrote)

	// Block runPass() mid-flight inside GetItemsBatch AFTER it has scanned the
	// pre-restore overlay and sampled (restoreGen, clearGen, invalGen).
	inGetBatch := make(chan struct{})
	releaseGetBatch := make(chan struct{})
	var hookedOnce atomic.Bool
	env.coldIdx.onGetItemsBatch = func(_ []queue.ItemKey) {
		if hookedOnce.CompareAndSwap(false, true) {
			close(inGetBatch)
			<-releaseGetBatch
		}
	}

	env.clk.Advance(time.Second)
	now := env.clk.NowMS()
	claimLSN := lsn
	tok1 := env.tbl.leaseTokenPrefix | 9301
	require.NoError(t, env.tbl.AddReplicated(claimLSN, makeReplicatedClaimPayload(ptr, coldItems[0], now, tok1, coldItems[0].EnqueueLSN)))
	env.tbl.committed.Store(claimLSN)
	env.tbl.maybeWakeFollowerPrefetch()

	select {
	case <-inGetBatch:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for prefetcher to enter GetItemsBatch")
	}

	// Run full RestoreFromCheckpoint while runPass() is paused mid-flight.
	require.NoError(t, env.tbl.RestoreFromCheckpoint(ckptBytes))

	// Release paused pre-restore runPass() and wait for it to exit.
	close(releaseGetBatch)
	env.tbl.DrainFollowerPrefetch()
	env.coldIdx.onGetItemsBatch = nil

	// Verify pre-restore runPass() admitted ZERO entries and did NOT poison lastScannedLSN.
	entries, usedBytes := env.tbl.followerPrefetch.stats()
	require.Zero(t, entries, "racing pre-restore runPass must not admit stale entries")
	require.Zero(t, usedBytes)
	env.tbl.followerPrefetch.mu.Lock()
	scannedLSN := env.tbl.followerPrefetch.lastScannedLSN
	env.tbl.followerPrefetch.mu.Unlock()
	require.Zero(t, scannedLSN, "racing pre-restore runPass must not poison lastScannedLSN")

	// Also stress concurrent wake() loops racing directly with RestoreFromCheckpoint.
	stopWake := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stopWake:
				return
			default:
				env.tbl.followerPrefetch.wake()
			}
		}
	}()
	for range 5 {
		require.NoError(t, env.tbl.RestoreFromCheckpoint(ckptBytes))
	}
	close(stopWake)
	wg.Wait()
	env.tbl.DrainFollowerPrefetch()

	entries, _ = env.tbl.followerPrefetch.stats()
	require.Zero(t, entries, "cache must remain empty after restore race stress")

	// Now replicate a post-restore OpClaim at the SAME claimLSN and verify
	// prefetcher scans, warms, and hits RAM cleanly with 0 sync reads on Apply!
	tok2 := env.tbl.leaseTokenPrefix | 9302
	require.NoError(t, env.tbl.AddReplicated(claimLSN, makeReplicatedClaimPayload(ptr, coldItems[1], now, tok2, coldItems[1].EnqueueLSN)))
	env.tbl.committed.Store(claimLSN)
	env.tbl.maybeWakeFollowerPrefetch()
	env.tbl.DrainFollowerPrefetch()

	entries, _ = env.tbl.followerPrefetch.stats()
	require.Equal(t, 1, entries, "post-restore OpClaim at claimLSN must be scanned and cached")

	env.cold.resetReadCounts()
	env.coldIdx.resetAllCounts()
	require.NoError(t, env.tbl.Apply(claimLSN))
	require.Zero(t, env.cold.readItemsBatchCalls.Load())
	require.Zero(t, env.coldIdx.getItemsBatchCalls.Load())
	require.GreaterOrEqual(t, env.tbl.followerPrefetch.cacheHits.Load(), uint64(1))
}

func TestFollowerPrefetch_CopyCapReWakeAndSaturatedWindow(t *testing.T) {
	t.Run("CopyCapReWakesAndDrainsEntireWindow", func(t *testing.T) {
		env := openFollowerPrefetchTestEnv(t, true, AsyncColdSpillEnabled, false)
		ptr := makeTestPointerKey(1, 2, 3, 4, 1, 466, 1)
		gid := makeGroupIDWithTS(env.clk.NowMS(), 466)

		// Stage 20 cold items, then construct 4 multi-claim records (>256 KiB total)
		// using 380 OpClaims per record (~80 KiB each, referencing coldItems) so
		// scan pass 1 hits maxFollowerPrefetchScanCopyBytes (256 KiB) after 3 records
		// and MUST re-wake to scan record 4 (which holds the last 5 distinct cold items)!
		coldItems, lsn := stageFollowerColdItems(t, env, ptr, gid, "copycap", 20, 256)
		require.GreaterOrEqual(t, len(coldItems), 16)

		env.clk.Advance(time.Second)
		now := env.clk.NowMS()

		buildBigBatch := func(items []queue.StoredItem, repeatCount int, baseTok uint64) []byte {
			muts := make([]Mutation, 0, repeatCount)
			for i := range repeatCount {
				it := items[i%len(items)]
				muts = append(muts, Mutation{
					Op:             OpClaim,
					Pointer:        ptr,
					ItemIDHash:     it.ItemIDHash,
					GroupID:        it.GroupID,
					AtMS:           it.AtMS,
					EnqueueLSN:     it.EnqueueLSN,
					ExpectedMutLSN: it.EnqueueLSN,
					NowMS:          now,
					LeaseToken:     baseTok + uint64(i),
					LeaseExpiresAt: now + 60_000,
					OwnerID:        [16]byte{0x55},
				})
			}
			return AppendMutations(nil, muts)
		}

		// Records 1..3 reference coldItems[0..10], ~90 KiB each (~270 KiB > 256 KiB).
		// Record 4 references coldItems[11..15], ~90 KiB -> only reachable if re-wake fires!
		lastLSN := lsn - 1
		for r := range 3 {
			p := buildBigBatch(coldItems[:11], 480, env.tbl.leaseTokenPrefix|uint64(10000+r*1000))
			require.Greater(t, len(p), 90<<10)
			require.Less(t, len(p), maxFollowerPrefetchScanCopyBytes)
			require.NoError(t, env.tbl.AddReplicated(lsn, p))
			lastLSN = lsn
			lsn++
		}
		tailItems := coldItems[11:16]
		pTail := buildBigBatch(tailItems, 480, env.tbl.leaseTokenPrefix|20000)
		require.NoError(t, env.tbl.AddReplicated(lsn, pTail))
		lastLSN = lsn

		env.tbl.committed.Store(lastLSN)
		env.tbl.maybeWakeFollowerPrefetch()
		env.tbl.DrainFollowerPrefetch()

		// All 16 distinct cold items (including tailItems from record 4) must be cached!
		entries, _ := env.tbl.followerPrefetch.stats()
		require.Equal(t, 16, entries, "copy-cap re-wake must drain remaining records in lookahead window")
		require.GreaterOrEqual(t, env.tbl.followerPrefetch.passes.Load(), uint64(2),
			"copy-cap hit must trigger a continuation pass")
	})

	t.Run("SaturatedWindowSuppressesRedundantScansAndResumesOnPop", func(t *testing.T) {
		env := openFollowerPrefetchTestEnv(t, true, AsyncColdSpillEnabled, false)
		ptr := makeTestPointerKey(1, 2, 3, 4, 1, 467, 1)
		gid := makeGroupIDWithTS(env.clk.NowMS(), 467)

		coldItems, lsn := stageFollowerColdItems(t, env, ptr, gid, "sat", 10, 256)
		require.GreaterOrEqual(t, len(coldItems), 6)

		env.clk.Advance(time.Second)
		now := env.clk.NowMS()
		firstOverlayLSN := lsn

		// Enqueue 280 committed records (> maxFollowerPrefetchLookaheadRecs = 256):
		// first 260 are lightweight OpExtendLease (no-op), record 270 is a cold OpClaim.
		var claimLSN uint64
		for i := range 280 {
			var payload []byte
			if i == 270 {
				tok := env.tbl.leaseTokenPrefix | 30001
				payload = makeReplicatedClaimPayload(ptr, coldItems[0], now, tok, coldItems[0].EnqueueLSN)
				claimLSN = lsn
			} else {
				payload = AppendMutations(nil, []Mutation{{
					Op:             OpExtendLease,
					ItemIDHash:     queue.HashItemID([]byte(fmt.Sprintf("nonexistent-%d", i))),
					LeaseToken:     1,
					LeaseExpiresAt: now + 10_000,
				}})
			}
			require.NoError(t, env.tbl.AddReplicated(lsn, payload))
			lsn++
		}
		lastLSN := lsn - 1
		env.tbl.committed.Store(lastLSN)
		env.tbl.maybeWakeFollowerPrefetch()
		env.tbl.DrainFollowerPrefetch()

		// Window is saturated at firstOverlayLSN (256 records scanned).
		require.Equal(t, firstOverlayLSN, env.tbl.followerPrefetch.saturatedHeadLSN.Load(),
			"lookahead window must record saturatedHeadLSN")
		passesAtSat := env.tbl.followerPrefetch.passes.Load()

		// Repeated wake attempts while overlayHead hasn't moved must be suppressed!
		for range 10 {
			env.tbl.maybeWakeFollowerPrefetch()
		}
		env.tbl.DrainFollowerPrefetch()
		require.Equal(t, passesAtSat, env.tbl.followerPrefetch.passes.Load(),
			"saturated lookahead window must suppress redundant scans until overlayHead advances")

		// Apply first 100 records (popping firstOverlayLSN) -> clears saturatedHeadLSN
		// and automatically wakes prefetcher to scan past record 270 (claimLSN)!
		require.NoError(t, env.tbl.Apply(firstOverlayLSN+99))
		env.tbl.DrainFollowerPrefetch()

		entries, _ := env.tbl.followerPrefetch.stats()
		require.Equal(t, 1, entries, "advancing overlayHead past saturatedHeadLSN must prefetch newly exposed OpClaim")

		// Now apply through claimLSN and verify warm RAM hit (0 sync reads)!
		env.cold.resetReadCounts()
		env.coldIdx.resetAllCounts()
		require.NoError(t, env.tbl.Apply(claimLSN))
		require.Zero(t, env.cold.readItemsBatchCalls.Load())
		require.Zero(t, env.coldIdx.getItemsBatchCalls.Load())
		require.Equal(t, uint64(1), env.tbl.followerPrefetch.cacheHits.Load())
	})
}

func TestFollowerPrefetch_SimClockDisabledAndPrimarySkipped(t *testing.T) {
	t.Run("SimClockAutoDisablesPrefetcher", func(t *testing.T) {
		env := openFollowerPrefetchTestEnv(t, true, AsyncColdSpillAuto, false)
		require.Nil(t, env.tbl.asyncSpill)
		require.Nil(t, env.tbl.followerPrefetch, "SimClock + AsyncColdSpillAuto must not start followerPrefetch")
	})

	t.Run("ExplicitDisabledDisablesPrefetcherOnRealClock", func(t *testing.T) {
		env := openFollowerPrefetchTestEnv(t, true, AsyncColdSpillDisabled, true)
		require.Nil(t, env.tbl.asyncSpill)
		require.Nil(t, env.tbl.followerPrefetch, "AsyncColdSpillDisabled must not start followerPrefetch")
	})

	t.Run("RealClockAutoEnablesPrefetcher", func(t *testing.T) {
		env := openFollowerPrefetchTestEnv(t, true, AsyncColdSpillAuto, true)
		require.NotNil(t, env.tbl.asyncSpill)
		require.NotNil(t, env.tbl.followerPrefetch, "RealClock + AsyncColdSpillAuto must start followerPrefetch")
	})

	t.Run("PrimaryLocalWritesSkipPrefetcherCompletely", func(t *testing.T) {
		env := openFollowerPrefetchTestEnv(t, true, AsyncColdSpillEnabled, false)
		require.NotNil(t, env.tbl.followerPrefetch)

		ctx := context.Background()
		ptr := makeTestPointerKey(1, 2, 3, 4, 1, 505, 1)
		gid := makeGroupIDWithTS(env.clk.NowMS(), 505)
		now := env.clk.NowMS()

		// Primary enqueues via public Enqueue API (r.hasCaller == true).
		for i := range 10 {
			_, err := env.tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				GroupID: gid,
				ItemID:  []byte(fmt.Sprintf("primary-item-%02d", i)),
				AtMS:    now + int64(i+1),
				Payload: []byte("primary-payload"),
			})
			require.NoError(t, err)
		}
		require.NoError(t, env.tbl.spillPointerUpTo(ptr, 2, env.tbl.AppliedLSN()))
		env.tbl.DrainAsyncSpills()

		// Primary claims via ClaimBatch (r.hasCaller == true).
		env.clk.Advance(time.Second)
		cl, err := env.tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    ptr,
			MaxItems:   2,
			OwnerID:    [16]byte{1},
			LeaseTTLMS: 30_000,
		})
		require.NoError(t, err)
		require.Len(t, cl.Items, 2)

		// Even if manually woken with a caller-staged overlayRec present,
		// hasCaller records are skipped completely.
		env.tbl.followerPrefetch.wake()
		env.tbl.DrainFollowerPrefetch()
		require.Zero(t, env.tbl.followerPrefetch.prefetchedItems.Load(), "primary local writes must never be prefetched")
		require.Zero(t, env.tbl.maxReplicatedClaimLSN.Load(), "primary ClaimBatch must not bump maxReplicatedClaimLSN")
	})
}

func TestFollowerPrefetch_BoundedCacheEviction(t *testing.T) {
	env := openFollowerPrefetchTestEnv(t, true, AsyncColdSpillDisabled, false)
	// Create a standalone bounded prefetcher (not running background loop) to
	// deterministically verify entry-count cap, byte cap, and O(1) FIFO eviction.
	p := &followerColdPrefetcher{
		tbl:        env.tbl,
		maxEntries: 4,
		maxBytes:   2048,
	}
	restoreGen := env.tbl.restoreGen.Load()

	makeItem := func(id string, size int64) *prefetchedColdClaim {
		return &prefetchedColdClaim{
			key:        queue.HashItemID([]byte(id)),
			restoreGen: restoreGen,
			sizeBytes:  size,
		}
	}

	// 1. Entry count cap: inserting 6 items of 300B each into maxEntries=4
	//    must evict the oldest 2 (k0, k1) and retain k2..k5.
	batch := make([]*prefetchedColdClaim, 6)
	for i := range 6 {
		batch[i] = makeItem(fmt.Sprintf("k-%d", i), 300)
	}
	p.putBatch(batch, 0, restoreGen)
	entries, usedBytes := p.stats()
	require.Equal(t, 4, entries)
	require.Equal(t, int64(1200), usedBytes)
	require.Equal(t, uint64(2), p.cacheEvictions.Load())

	_, ok := p.take(batch[0].key, restoreGen)
	require.False(t, ok, "oldest item k-0 must have been evicted")
	_, ok = p.take(batch[1].key, restoreGen)
	require.False(t, ok, "second-oldest item k-1 must have been evicted")

	// 2. Byte cap: cache currently has k-2..k-5 (1200 B). Inserting a 1400 B
	//    item into maxBytes=2048 must evict k-2 and k-3 (leaving k-4, k-5 = 600 B + 1400 B = 2000 B).
	big := makeItem("big", 1400)
	p.putBatch([]*prefetchedColdClaim{big}, 0, restoreGen)
	entries, usedBytes = p.stats()
	require.Equal(t, 3, entries)
	require.Equal(t, int64(2000), usedBytes)

	// 3. Oversized single item (> maxBytes) must be ignored without wiping cache.
	huge := makeItem("huge", 4096)
	p.putBatch([]*prefetchedColdClaim{huge}, 0, restoreGen)
	entries, usedBytes = p.stats()
	require.Equal(t, 3, entries)
	require.Equal(t, int64(2000), usedBytes)

	// 4. Duplicate key replacement must not leak usedBytes.
	bigSmaller := makeItem("big", 500)
	p.putBatch([]*prefetchedColdClaim{bigSmaller}, 0, restoreGen)
	entries, usedBytes = p.stats()
	require.Equal(t, 3, entries)
	require.Equal(t, int64(1100), usedBytes)

	// 5. Draining all remaining entries via take() must drop usedBytes to 0.
	for _, k := range []queue.ItemKey{batch[4].key, batch[5].key, bigSmaller.key} {
		got, ok := p.take(k, restoreGen)
		require.True(t, ok)
		require.NotNil(t, got)
	}
	entries, usedBytes = p.stats()
	require.Zero(t, entries)
	require.Zero(t, usedBytes)
}

func TestFollowerPrefetch_ConcurrentRaceStress(t *testing.T) {
	env := openFollowerPrefetchTestEnv(t, false, AsyncColdSpillEnabled, true)
	require.NotNil(t, env.tbl.followerPrefetch)
	require.NotNil(t, env.tbl.asyncSpill)

	const numPtrs = 4
	ptrs := make([]queue.PointerKey, numPtrs)
	gids := make([][16]byte, numPtrs)
	now := env.tbl.clock.NowMS()
	for i := range numPtrs {
		ptrs[i] = makeTestPointerKey(1, 2, 3, 4, 1, uint64(600+i), 1)
		gids[i] = makeGroupIDWithTS(now, uint64(600+i))
	}

	// Seed 48 items across 4 pointers and spill to cold.
	type seededItem struct {
		ptr  queue.PointerKey
		item queue.StoredItem
	}
	var seeded []seededItem
	lsn := uint64(0)
	for i := range 48 {
		lsn++
		pIdx := i % numPtrs
		id := []byte(fmt.Sprintf("stress-item-%04d", i))
		mut := Mutation{
			Op:             OpEnqueue,
			Pointer:        ptrs[pIdx],
			GroupID:        gids[pIdx],
			ItemIDHash:     queue.HashItemID(id),
			AtMS:           now - 1000 + int64(i),
			NowMS:          now,
			ItemID:         id,
			ConstraintKeys: []byte("ck"),
			Payload:        bytes.Repeat([]byte("z"), 384),
		}
		require.NoError(t, env.tbl.AddReplicated(lsn, AppendMutations(nil, []Mutation{mut})))
	}
	env.tbl.committed.Store(lsn)
	require.NoError(t, env.tbl.Apply(lsn))
	env.tbl.SetPersistedCommitLSN(lsn)
	for _, ptr := range ptrs {
		require.NoError(t, env.tbl.spillPointerUpTo(ptr, 1, lsn))
	}
	env.tbl.DrainAsyncSpills()

	ctx := context.Background()
	for i := range 48 {
		id := []byte(fmt.Sprintf("stress-item-%04d", i))
		it, err := env.tbl.GetItem(ctx, queue.HashItemID(id))
		require.NoError(t, err)
		if it.Location == queue.ItemLocCold {
			seeded = append(seeded, seededItem{ptr: ptrs[i%numPtrs], item: it})
		}
	}
	require.NotEmpty(t, seeded)

	// Cut a checkpoint we can restore mid-stress.
	ckptLSN := lsn
	ckptBytes, wrote, err := env.tbl.SpillAndCheckpoint(ctx, ckptLSN)
	require.NoError(t, err)
	require.True(t, wrote)

	// Run 2 rounds: round 0 exercises concurrent AddReplicated + Apply +
	// asyncSpill + followerPrefetch + Cancel; then RestoreFromCheckpoint resets
	// cleanly; round 1 replays claims again and closes cleanly.
	for round := range 2 {
		if round == 1 {
			require.NoError(t, env.tbl.RestoreFromCheckpoint(ckptBytes))
			lsn = ckptLSN
		}

		var (
			wg        sync.WaitGroup
			doneStage atomic.Bool
			lastLSN   atomic.Uint64
		)
		lastLSN.Store(lsn)

		// Replicator goroutine: feeds interleaved OpCancelItem (every 5th item)
		// and OpClaim records, advancing committed and waking prefetcher.
		wg.Add(1)
		go func() {
			defer wg.Done()
			curLSN := lsn
			claimNow := env.tbl.clock.NowMS() + 5000
			for i, s := range seeded {
				if i%5 == 0 {
					curLSN++
					cancelPayload := AppendMutations(nil, []Mutation{{
						Op:         OpCancelItem,
						Pointer:    s.ptr,
						ItemIDHash: s.item.ItemIDHash,
						GroupID:    s.item.GroupID,
					}})
					if err := env.tbl.AddReplicated(curLSN, cancelPayload); err != nil {
						return
					}
				}
				curLSN++
				tok := env.tbl.leaseTokenPrefix | uint64(round*10000+i+1)
				claimPayload := makeReplicatedClaimPayload(s.ptr, s.item, claimNow, tok, s.item.EnqueueLSN)
				if err := env.tbl.AddReplicated(curLSN, claimPayload); err != nil {
					return
				}
				env.tbl.committed.Store(curLSN)
				lastLSN.Store(curLSN)
				env.tbl.maybeWakeFollowerPrefetch()
			}
			doneStage.Store(true)
		}()

		// Applier goroutine: continuously drains committed records in parallel
		// with background prefetcher and async spill worker.
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				target := lastLSN.Load()
				if target > env.tbl.AppliedLSN() {
					_ = env.tbl.Apply(target)
					env.tbl.SetPersistedCommitLSNNoDrain(env.tbl.AppliedLSN())
				}
				if doneStage.Load() && env.tbl.AppliedLSN() >= lastLSN.Load() {
					return
				}
				time.Sleep(100 * time.Microsecond)
			}
		}()

		wg.Wait()
		env.tbl.DrainFollowerPrefetch()
		env.tbl.DrainAsyncSpills()

		// Verify determinism: every canceled item (i%5 == 0) is NOT leased,
		// and every non-canceled item IS leased in InProg with exact payload!
		for i, s := range seeded {
			got, gErr := env.tbl.GetItem(ctx, s.item.ItemIDHash)
			if i%5 == 0 {
				require.ErrorIs(t, gErr, queue.ErrNotFound, "round %d canceled item %d must not be leased", round, i)
			} else {
				require.NoError(t, gErr, "round %d live item %d must exist", round, i)
				require.Equal(t, queue.ItemLocInProg, got.Location, "round %d live item %d must be leased", round, i)
				require.Equal(t, s.item.Payload, got.Payload)
			}
		}
	}
}

func BenchmarkFollowerPrefetch_ResolveApplyColdOffLock32Claims(b *testing.B) {
	const numClaims = 32
	env := openFollowerPrefetchTestEnv(b, true, AsyncColdSpillEnabled, false)
	ptr := makeTestPointerKey(1, 2, 3, 4, 1, 707, 1)
	gid := makeGroupIDWithTS(env.clk.NowMS(), 707)

	coldItems, _ := stageFollowerColdItems(b, env, ptr, gid, "bench-pf", numClaims+4, 1024)
	require.GreaterOrEqual(b, len(coldItems), numClaims)
	coldItems = coldItems[:numClaims]

	needItems := make([]queue.ItemKey, numClaims)
	needPayloads := make(map[queue.ItemKey]struct{}, numClaims)
	for i, it := range coldItems {
		needItems[i] = it.ItemIDHash
		needPayloads[it.ItemIDHash] = struct{}{}
	}

	b.Run("ColdMiss_ODirect", func(b *testing.B) {
		env.tbl.followerPrefetch.clear()
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			cache, err := env.tbl.resolveApplyColdOffLock(needItems, needPayloads, nil)
			if err != nil {
				b.Fatalf("resolveApplyColdOffLock: %v", err)
			}
			if len(cache.items) != numClaims {
				b.Fatalf("got %d items, want %d", len(cache.items), numClaims)
			}
		}
	})

	b.Run("PrefetchHit_RAM", func(b *testing.B) {
		// Pre-resolve the 32 entries once so each benchmark iteration seeds the
		// prefetch cache off-timer and measures only resolveApplyColdOffLock's
		// warm-hit path (RAM validation, 0 Pebble, 0 ODirect).
		baseCache, err := env.tbl.resolveApplyColdOffLock(needItems, needPayloads, nil)
		require.NoError(b, err)
		restoreGen := env.tbl.restoreGen.Load()
		invalGen := env.tbl.coldPrefetchGen.Load()
		seed := make([]*prefetchedColdClaim, numClaims)
		for i, k := range needItems {
			iv := baseCache.items[k]
			require.True(b, iv.found && iv.hasPayload)
			seed[i] = &prefetchedColdClaim{
				key:            k,
				entry:          iv.entry,
				ptr:            iv.ptr,
				itemID:         iv.itemID,
				constraintKeys: iv.constraintKeys,
				payload:        iv.payload,
				restoreGen:     restoreGen,
				invalGen:       invalGen,
				sizeBytes:      int64(prefetchedColdClaimOverhead + len(iv.itemID) + len(iv.constraintKeys) + len(iv.payload)),
			}
		}

		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			b.StopTimer()
			env.tbl.followerPrefetch.clear()
			p := env.tbl.followerPrefetch
			p.mu.Lock()
			cGen := p.clearGen
			p.mu.Unlock()
			p.putBatch(seed, cGen, restoreGen)
			b.StartTimer()

			cache, err := env.tbl.resolveApplyColdOffLock(needItems, needPayloads, nil)
			if err != nil {
				b.Fatalf("resolveApplyColdOffLock: %v", err)
			}
			if len(cache.items) != numClaims {
				b.Fatalf("got %d items, want %d", len(cache.items), numClaims)
			}
		}
	})
}
