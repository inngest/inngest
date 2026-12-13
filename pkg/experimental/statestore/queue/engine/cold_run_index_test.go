package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

// makeTestRunGroupID constructs a 16-byte GroupID whose first 6 bytes encode
// tsMS (matching coldqueue.GroupTimestampMS) and trailing 8 bytes encode seq.
func makeTestRunGroupID(tsMS int64, seq uint64) [16]byte {
	var gid [16]byte
	u := uint64(tsMS)
	gid[0] = byte(u >> 40)
	gid[1] = byte(u >> 32)
	gid[2] = byte(u >> 24)
	gid[3] = byte(u >> 16)
	gid[4] = byte(u >> 8)
	gid[5] = byte(u)
	binary.BigEndian.PutUint64(gid[8:16], seq)
	return gid
}

func makeTestRunScope(l1, l2, l3, l4 uint64) queue.ScopePath {
	return queue.ScopePath{
		L1: makeTestScopeID(l1),
		L2: makeTestScopeID(l2),
		L3: makeTestScopeID(l3),
		L4: makeTestScopeID(l4),
	}
}

func makeTestRunItem(itemName string, ptrSeq uint64) ColdRunItem {
	ptr := makeTestPointerKey(1, 2, 3, 100+ptrSeq, 1, ptrSeq, ptrSeq)
	return ColdRunItem{
		ItemIDHash:  queue.HashItemID([]byte(itemName)),
		PointerHash: ptr.PointerHash(),
	}
}

func makeTestSingletonKey(n uint64) [16]byte {
	var k [16]byte
	k[0] = 0xAA
	binary.BigEndian.PutUint64(k[8:16], n)
	return k
}

func collectAllRunsByPointer(
	t *testing.T,
	idx ColdIndex,
	ptrHash coldqueue.PointerHash,
	limit, maxPhys int,
	maxValid uint64,
	aborted []EpochRange,
) (entries []ColdRunByPointerEntry, pages int, sawBudgetHit bool, sawEpochCursor bool) {
	t.Helper()
	opts := ColdRunByPointerListOptions{
		PointerHash:     ptrHash,
		Limit:           limit,
		MaxPhysicalKeys: maxPhys,
	}
	for {
		pages++
		require.LessOrEqual(t, pages, 5000, "ListColdRunsByPointer pagination did not converge")
		res, err := idx.ListColdRunsByPointer(opts, maxValid, aborted)
		require.NoError(t, err)
		if maxPhys > 0 {
			require.LessOrEqual(t, res.PhysicalKeysExamined, maxPhys)
		}
		if res.HitPhysicalBudget {
			sawBudgetHit = true
		}
		if res.HasNextEpochCursor {
			sawEpochCursor = true
		}
		entries = append(entries, res.Entries...)
		if !res.HasMore {
			break
		}
		require.True(t, res.HasNextCursor, "HasMore requires HasNextCursor")
		opts.HasCursor = true
		opts.AfterGroupID = res.NextAfterGroupID
		opts.HasEpochCursor = res.HasNextEpochCursor
		opts.BeforeEpoch = res.NextBeforeEpoch
	}
	return entries, pages, sawBudgetHit, sawEpochCursor
}

func collectAllRunsByScopeTS(
	t *testing.T,
	idx ColdIndex,
	scopeL4 [16]byte,
	hasStart bool,
	startMS int64,
	hasEnd bool,
	endMS int64,
	limit, maxPhys int,
	maxValid uint64,
	aborted []EpochRange,
) (entries []ColdRunByScopeTSEntry, pages int, sawBudgetHit bool, sawEpochCursor bool) {
	t.Helper()
	opts := ColdRunByScopeTSListOptions{
		ScopeL4:         scopeL4,
		HasStartMS:      hasStart,
		StartMS:         startMS,
		HasEndMS:        hasEnd,
		EndMS:           endMS,
		Limit:           limit,
		MaxPhysicalKeys: maxPhys,
	}
	for {
		pages++
		require.LessOrEqual(t, pages, 5000, "ListColdRunsByScopeTS pagination did not converge")
		res, err := idx.ListColdRunsByScopeTS(opts, maxValid, aborted)
		require.NoError(t, err)
		if maxPhys > 0 {
			require.LessOrEqual(t, res.PhysicalKeysExamined, maxPhys)
		}
		if res.HitPhysicalBudget {
			sawBudgetHit = true
		}
		if res.HasNextEpochCursor {
			sawEpochCursor = true
		}
		entries = append(entries, res.Entries...)
		if !res.HasMore {
			break
		}
		require.True(t, res.HasNextCursor, "HasMore requires HasNextCursor")
		opts.HasCursor = true
		opts.AfterGroupTS = res.NextAfterGroupTS
		opts.AfterGroupID = res.NextAfterGroupID
		opts.HasEpochCursor = res.HasNextEpochCursor
		opts.BeforeEpoch = res.NextBeforeEpoch
	}
	return entries, pages, sawBudgetHit, sawEpochCursor
}

func collectAllRuns(
	t *testing.T,
	idx ColdIndex,
	limit, maxPhys int,
	maxValid uint64,
	aborted []EpochRange,
) (runs []ColdRunMeta, pages int, sawBudgetHit bool, sawEpochCursor bool) {
	t.Helper()
	opts := ColdRunListAllOptions{
		Limit:           limit,
		MaxPhysicalKeys: maxPhys,
	}
	for {
		pages++
		require.LessOrEqual(t, pages, 5000, "ListColdRunsAll pagination did not converge")
		res, err := idx.ListColdRunsAll(opts, maxValid, aborted)
		require.NoError(t, err)
		if maxPhys > 0 {
			require.LessOrEqual(t, res.PhysicalKeysExamined, maxPhys)
		}
		if res.HitPhysicalBudget {
			sawBudgetHit = true
		}
		if res.HasNextEpochCursor {
			sawEpochCursor = true
		}
		runs = append(runs, res.Runs...)
		if !res.HasMore {
			break
		}
		require.True(t, res.HasNextCursor, "HasMore requires HasNextCursor")
		opts.HasCursor = true
		opts.AfterGroupID = res.NextAfterGroupID
		opts.HasEpochCursor = res.HasNextEpochCursor
		opts.BeforeEpoch = res.NextBeforeEpoch
	}
	return runs, pages, sawBudgetHit, sawEpochCursor
}

func collectAllPendingFinalizes(
	t *testing.T,
	idx ColdIndex,
	limit, maxPhys int,
	maxValid uint64,
	aborted []EpochRange,
) (entries []ColdPendingFinalize, pages int, sawBudgetHit bool, sawEpochCursor bool) {
	t.Helper()
	opts := ColdPendingFinalizeListOptions{
		Limit:           limit,
		MaxPhysicalKeys: maxPhys,
	}
	for {
		pages++
		require.LessOrEqual(t, pages, 5000, "ListColdPendingFinalizes pagination did not converge")
		res, err := idx.ListColdPendingFinalizes(opts, maxValid, aborted)
		require.NoError(t, err)
		if maxPhys > 0 {
			require.LessOrEqual(t, res.PhysicalKeysExamined, maxPhys)
		}
		if res.HitPhysicalBudget {
			sawBudgetHit = true
		}
		if res.HasNextEpochCursor {
			sawEpochCursor = true
		}
		entries = append(entries, res.Entries...)
		if !res.HasMore {
			break
		}
		require.True(t, res.HasNextCursor, "HasMore requires HasNextCursor")
		opts.HasCursor = true
		opts.AfterEnqueueLSN = res.NextAfterEnqueueLSN
		opts.AfterGroupID = res.NextAfterGroupID
		opts.HasEpochCursor = res.HasNextEpochCursor
		opts.BeforeEpoch = res.NextBeforeEpoch
	}
	return entries, pages, sawBudgetHit, sawEpochCursor
}

func TestColdRunIndex_CRUDAndDifferentialParity(t *testing.T) {
	sharedCache := pebble.NewCache(4 << 20)
	defer sharedCache.Unref()

	scopeA := makeTestRunScope(1, 10, 100, 1000)
	scopeB := makeTestRunScope(1, 10, 100, 2000)
	capturedResidentScope := makeTestRunScope(9, 90, 900, 9000)

	ptrShared := makeTestPointerKey(1, 10, 100, 1000, 1, 1, 1).PointerHash()
	ptrOther := makeTestPointerKey(1, 10, 100, 1000, 1, 1, 2).PointerHash()

	// Build a run at the exact MaxEvictableRunItems = 1024 boundary with items
	// supplied out of order and multiple items sharing ptrShared.
	gidMax := makeTestRunGroupID(1500, 1)
	maxItems := make([]ColdRunItem, MaxEvictableRunItems)
	for i := range MaxEvictableRunItems {
		ph := ptrShared
		if i%3 == 0 {
			ph = ptrOther
		}
		maxItems[MaxEvictableRunItems-1-i] = ColdRunItem{
			ItemIDHash:  queue.HashItemID([]byte(fmt.Sprintf("max-run-item-%04d", i))),
			PointerHash: ph,
		}
	}
	runMax := ColdRunMeta{
		GroupID:         gidMax,
		Scope:           scopeA,
		FinalizeOnEmpty: true,
		HasSingleton:    true,
		SingletonKey:    makeTestSingletonKey(1),
		NormalJobs:      uint32(len(maxItems)),
		Items:           maxItems,
	}

	gidSmall := makeTestRunGroupID(2500, 2)
	itemSmall1 := ColdRunItem{ItemIDHash: queue.HashItemID([]byte("small-1")), PointerHash: ptrShared}
	itemSmall2 := ColdRunItem{ItemIDHash: queue.HashItemID([]byte("small-2")), PointerHash: ptrShared}
	runSmall := ColdRunMeta{
		GroupID:         gidSmall,
		Scope:           scopeA,
		FinalizeOnEmpty: false,
		HasSingleton:    true,
		SingletonKey:    makeTestSingletonKey(2),
		NormalJobs:      2,
		Items:           []ColdRunItem{itemSmall2, itemSmall1},
	}

	gidScopeB := makeTestRunGroupID(2000, 3)
	itemB1 := ColdRunItem{ItemIDHash: queue.HashItemID([]byte("b-1")), PointerHash: ptrOther}
	runScopeB := ColdRunMeta{
		GroupID:      gidScopeB,
		Scope:        scopeB,
		HasSingleton: false,
		NormalJobs:   1,
		Items:        []ColdRunItem{itemB1},
	}

	// Resident-run pending finalize written to 'f' + 'k' with NO 't' record,
	// preserving its captured Scope.
	gidResidentFin := makeTestRunGroupID(3000, 99)
	residentFin := ColdPendingFinalize{
		EnqueueLSN: 500,
		GroupID:    gidResidentFin,
		Scope:      capturedResidentScope,
		AtMS:       3050,
	}

	gidEvictedFin := makeTestRunGroupID(3100, 100)
	evictedFinRun := ColdRunMeta{
		GroupID:                   gidEvictedFin,
		Scope:                     scopeB,
		FinalizeOnEmpty:           true,
		Finalizing:                true,
		SawEnqueueWhileFinalizing: true,
		PendingFinalize:           true,
		PendingFinLSN:             501,
		NormalJobs:                0,
	}
	evictedFin := ColdPendingFinalize{
		EnqueueLSN: 501,
		GroupID:    gidEvictedFin,
		Scope:      scopeB,
		AtMS:       3150,
	}

	type snapshotOutcome struct {
		allRuns     []ColdRunMeta
		byPtrShared []ColdRunByPointerEntry
		byPtrOther  []ColdRunByPointerEntry
		byScopeA    []ColdRunByScopeTSEntry
		byScopeARng []ColdRunByScopeTSEntry
		pendingFins []ColdPendingFinalize
	}
	outcomes := make(map[string]snapshotOutcome, 3)

	for _, b := range coldIndexBackends(sharedCache) {
		t.Run(b.name, func(t *testing.T) {
			idx := b.open(t)

			// Validate rejection of invalid ColdRunMeta inputs without mutating MaxWrittenEpoch.
			overLimit := make([]ColdRunItem, MaxEvictableRunItems+1)
			copy(overLimit, maxItems)
			overLimit[MaxEvictableRunItems] = makeTestRunItem("over-limit", 99)
			invalidRuns := []ColdRunMeta{
				// > MaxEvictableRunItems
				{GroupID: makeTestRunGroupID(100, 50), Scope: scopeA, NormalJobs: uint32(len(overLimit)), Items: overLimit},
				// Duplicate ItemIDHash
				{GroupID: makeTestRunGroupID(100, 51), Scope: scopeA, NormalJobs: 2, Items: []ColdRunItem{itemSmall1, itemSmall1}},
				// Zero GroupID
				{Scope: scopeA, NormalJobs: 1, Items: []ColdRunItem{itemSmall1}},
				// Zero Scope.L4
				{GroupID: makeTestRunGroupID(100, 52), NormalJobs: 1, Items: []ColdRunItem{itemSmall1}},
				// NormalJobs != len(Items)
				{GroupID: makeTestRunGroupID(100, 53), Scope: scopeA, NormalJobs: 2, Items: []ColdRunItem{itemSmall1}},
				// SingletonKey set when !HasSingleton
				{GroupID: makeTestRunGroupID(100, 54), Scope: scopeA, SingletonKey: makeTestSingletonKey(9), NormalJobs: 1, Items: []ColdRunItem{itemSmall1}},
				// Finalizing with HasSingleton
				{GroupID: makeTestRunGroupID(100, 55), Scope: scopeA, FinalizeOnEmpty: true, Finalizing: true, PendingFinalize: true, PendingFinLSN: 10, HasSingleton: true, SingletonKey: makeTestSingletonKey(9)},
				// Non-finalizing with 0 items
				{GroupID: makeTestRunGroupID(100, 56), Scope: scopeA, NormalJobs: 0},
			}
			for _, bad := range invalidRuns {
				require.ErrorIs(t, idx.WriteSpillBatch(1, ColdSpillBatch{Runs: []ColdRunMeta{bad}}), ErrColdIndexInvalidArg)
			}
			require.Equal(t, uint64(0), idx.MaxWrittenEpoch())

			// Write initial batch at epoch 1.
			require.NoError(t, idx.WriteSpillBatch(1, ColdSpillBatch{
				Runs:             []ColdRunMeta{runMax, runSmall, runScopeB, evictedFinRun},
				PendingFinalizes: []ColdPendingFinalize{residentFin, evictedFin},
			}))
			require.Equal(t, uint64(1), idx.MaxWrittenEpoch())

			// Verify point lookups at epoch 1.
			gotMax, ok, err := idx.GetColdRun(gidMax, 1, nil)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, uint64(1), gotMax.SpillEpoch)
			require.Equal(t, uint32(MaxEvictableRunItems), gotMax.NormalJobs)
			require.Len(t, gotMax.Items, MaxEvictableRunItems)
			for i := 1; i < len(gotMax.Items); i++ {
				require.True(t, gotMax.Items[i-1].ItemIDHash.Less(gotMax.Items[i].ItemIDHash), "items must be stored in strictly ascending ItemIDHash order")
			}

			gotLock, ok, err := idx.GetColdSingletonLock(scopeA.L4, runMax.SingletonKey, 1, nil)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, gidMax, gotLock)

			gotOwner, ok, err := idx.GetColdRunByItem(itemSmall1.ItemIDHash, 1, nil)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, gidSmall, gotOwner)

			// Resident-run pending finalize has NO 't' record, yet both 'f' and 'k' return exact captured Scope.
			_, hasResRun, err := idx.GetColdRun(gidResidentFin, 1, nil)
			require.NoError(t, err)
			require.False(t, hasResRun)

			gotFinF, ok, err := idx.GetColdPendingFinalize(residentFin.EnqueueLSN, residentFin.GroupID, 1, nil)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, capturedResidentScope, gotFinF.Scope)
			require.Equal(t, residentFin.AtMS, gotFinF.AtMS)
			require.Equal(t, uint64(1), gotFinF.SpillEpoch)

			gotFinK, ok, err := idx.GetColdPendingFinalizeByItemKey(queue.FinalizeItemKey(gidResidentFin), 1, nil)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, gotFinF, gotFinK)

			// Verify paginated scans (deduplicated 'v', inclusive 'w' [StartMS, EndMS], 't', 'f').
			byPtrShared, _, _, _ := collectAllRunsByPointer(t, idx, ptrShared, 2, 0, 1, nil)
			require.Len(t, byPtrShared, 2) // gidMax and gidSmall (deduplicated despite multiple items on ptrShared)
			byPtrOther, _, _, _ := collectAllRunsByPointer(t, idx, ptrOther, 2, 0, 1, nil)
			require.Len(t, byPtrOther, 2) // gidMax and gidScopeB

			byScopeA, _, _, _ := collectAllRunsByScopeTS(t, idx, scopeA.L4, false, 0, false, 0, 1, 0, 1, nil)
			require.Len(t, byScopeA, 2)
			require.Equal(t, int64(1500), byScopeA[0].GroupTS)
			require.Equal(t, int64(2500), byScopeA[1].GroupTS)

			// Inclusive [1500, 1500] matches only gidMax; evictedFinRun (Finalizing) has no 'w' entry.
			byScopeARng, _, _, _ := collectAllRunsByScopeTS(t, idx, scopeA.L4, true, 1500, true, 1500, 10, 0, 1, nil)
			require.Len(t, byScopeARng, 1)
			require.Equal(t, gidMax, byScopeARng[0].GroupID)

			byScopeB, _, _, _ := collectAllRunsByScopeTS(t, idx, scopeB.L4, false, 0, false, 0, 10, 0, 1, nil)
			require.Len(t, byScopeB, 1)
			require.Equal(t, gidScopeB, byScopeB[0].GroupID)

			allRuns, _, _, _ := collectAllRuns(t, idx, 2, 0, 1, nil)
			require.Len(t, allRuns, 4)

			pendingFins, _, _, _ := collectAllPendingFinalizes(t, idx, 1, 0, 1, nil)
			require.Len(t, pendingFins, 2)
			require.Equal(t, residentFin.EnqueueLSN, pendingFins[0].EnqueueLSN)
			require.Equal(t, evictedFin.EnqueueLSN, pendingFins[1].EnqueueLSN)

			outcomes[b.name] = snapshotOutcome{
				allRuns:     allRuns,
				byPtrShared: byPtrShared,
				byPtrOther:  byPtrOther,
				byScopeA:    byScopeA,
				byScopeARng: byScopeARng,
				pendingFins: pendingFins,
			}

			// Re-enqueue F_2 for gidResidentFin at epoch 2 after retiring F_1 at epoch 2 (via epoch 2 retire + epoch 3 re-enqueue),
			// then verify stale retire of F_1 at epoch 4 against RunView=3 is rejected with ErrColdIndexStaleEpoch.
			require.NoError(t, idx.WriteSpillBatch(2, ColdSpillBatch{
				RunView:                ColdMVCCView{MaxValidEpoch: 1},
				RetirePendingFinalizes: []ColdPendingFinalizeKey{{EnqueueLSN: residentFin.EnqueueLSN, GroupID: gidResidentFin}},
			}))
			_, ok, err = idx.GetColdPendingFinalize(residentFin.EnqueueLSN, gidResidentFin, 2, nil)
			require.NoError(t, err)
			require.False(t, ok)
			_, ok, err = idx.GetColdPendingFinalizeByItemKey(queue.FinalizeItemKey(gidResidentFin), 2, nil)
			require.NoError(t, err)
			require.False(t, ok)

			residentFin2 := ColdPendingFinalize{
				EnqueueLSN: 600,
				GroupID:    gidResidentFin,
				Scope:      capturedResidentScope,
				AtMS:       4000,
			}
			require.NoError(t, idx.WriteSpillBatch(3, ColdSpillBatch{
				RunView:          ColdMVCCView{MaxValidEpoch: 2},
				PendingFinalizes: []ColdPendingFinalize{residentFin2},
			}))
			// Stale retire of F_1 (LSN 500) must be rejected by 'k' fence against F_2 (LSN 600).
			require.ErrorIs(t, idx.WriteSpillBatch(4, ColdSpillBatch{
				RunView:                ColdMVCCView{MaxValidEpoch: 3},
				RetirePendingFinalizes: []ColdPendingFinalizeKey{{EnqueueLSN: residentFin.EnqueueLSN, GroupID: gidResidentFin}},
			}), ErrColdIndexStaleEpoch)
			// F_2 remains intact and MaxWrittenEpoch did not advance to 4.
			require.Equal(t, uint64(3), idx.MaxWrittenEpoch())
			gotFin2, ok, err := idx.GetColdPendingFinalizeByItemKey(queue.FinalizeItemKey(gidResidentFin), 3, nil)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, uint64(600), gotFin2.EnqueueLSN)

			// DeleteRunKeys physically purges versions <= maxSpillEpoch without modifying MaxWrittenEpoch
			// and preserves versions > maxSpillEpoch.
			require.NoError(t, idx.DeleteRunKeys(2, ColdRunDeleteKeys{
				Runs:           [][16]byte{gidSmall},
				SingletonLocks: []ColdSingletonLockDeleteKey{{ScopeL4: scopeA.L4, KeyHash: runSmall.SingletonKey, GroupID: gidSmall}},
				Items: []ColdRunItemDeleteKey{
					{ItemIDHash: itemSmall1.ItemIDHash, GroupID: gidSmall},
					{ItemIDHash: itemSmall2.ItemIDHash, GroupID: gidSmall},
				},
				Ptrs:             []ColdRunPtrKey{{PointerHash: ptrShared, GroupID: gidSmall}},
				ScopeTS:          []ColdRunScopeTSKey{{ScopeL4: scopeA.L4, GroupTS: 2500, GroupID: gidSmall}},
				PendingFinalizes: []ColdPendingFinalizeKey{{EnqueueLSN: residentFin.EnqueueLSN, GroupID: gidResidentFin}},
			}))
			require.Equal(t, uint64(3), idx.MaxWrittenEpoch())

			// Purged <=2 records are gone.
			_, ok, err = idx.GetColdRun(gidSmall, 3, nil)
			require.NoError(t, err)
			require.False(t, ok)
			_, ok, err = idx.GetColdSingletonLock(scopeA.L4, runSmall.SingletonKey, 3, nil)
			require.NoError(t, err)
			require.False(t, ok)
			_, ok, err = idx.GetColdRunByItem(itemSmall1.ItemIDHash, 3, nil)
			require.NoError(t, err)
			require.False(t, ok)
			_, ok, err = idx.GetColdPendingFinalize(residentFin.EnqueueLSN, gidResidentFin, 1, nil)
			require.NoError(t, err)
			require.False(t, ok)

			// Epoch 3 F_2 on the same derived 'k' key MUST survive DeleteRunKeys(2, ...).
			gotFin2AfterDel, ok, err := idx.GetColdPendingFinalizeByItemKey(queue.FinalizeItemKey(gidResidentFin), 3, nil)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, uint64(600), gotFin2AfterDel.EnqueueLSN)
		})
	}

	// Assert exact differential parity across PebbleDisk, PebbleMemFS, and MemColdIndex.
	require.Equal(t, outcomes["PebbleDisk"], outcomes["PebbleMemFS"])
	require.Equal(t, outcomes["PebbleDisk"], outcomes["MemColdIndex"])
}

func TestColdRunIndex_OwnerFencedUpdatesAndRetirements(t *testing.T) {
	sharedCache := pebble.NewCache(4 << 20)
	defer sharedCache.Unref()

	for _, b := range coldIndexBackends(sharedCache) {
		t.Run(b.name, func(t *testing.T) {
			idx := b.open(t)

			scope := makeTestRunScope(1, 2, 3, 400)
			otherScope := makeTestRunScope(1, 2, 3, 401)
			lockKey := makeTestSingletonKey(77)
			p1 := makeTestPointerKey(1, 2, 3, 400, 1, 1, 1).PointerHash()
			p2 := makeTestPointerKey(1, 2, 3, 400, 1, 1, 2).PointerHash()

			// 1. Stale RetireRuns / UpdateRuns after singleton lock reassignment must be rejected
			// with ErrColdIndexStaleEpoch and NEVER hide the reassigned lock.
			gidR1 := makeTestRunGroupID(1000, 1)
			gidR2 := makeTestRunGroupID(2000, 2)
			r1Item := ColdRunItem{ItemIDHash: queue.HashItemID([]byte("r1-item")), PointerHash: p1}
			r2Item := ColdRunItem{ItemIDHash: queue.HashItemID([]byte("r2-item")), PointerHash: p1}

			r1 := ColdRunMeta{
				GroupID:      gidR1,
				Scope:        scope,
				HasSingleton: true,
				SingletonKey: lockKey,
				NormalJobs:   1,
				Items:        []ColdRunItem{r1Item},
			}
			require.NoError(t, idx.WriteSpillBatch(5, ColdSpillBatch{Runs: []ColdRunMeta{r1}}))

			// Retire R1 at epoch 6.
			require.NoError(t, idx.WriteSpillBatch(6, ColdSpillBatch{
				RunView:    ColdMVCCView{MaxValidEpoch: 5},
				RetireRuns: []ColdRunMeta{{GroupID: gidR1, SpillEpoch: 5}},
			}))
			_, ok, err := idx.GetColdSingletonLock(scope.L4, lockKey, 6, nil)
			require.NoError(t, err)
			require.False(t, ok)

			// R2 acquires the same singleton lock at epoch 7.
			r2 := ColdRunMeta{
				GroupID:      gidR2,
				Scope:        scope,
				HasSingleton: true,
				SingletonKey: lockKey,
				NormalJobs:   1,
				Items:        []ColdRunItem{r2Item},
			}
			require.NoError(t, idx.WriteSpillBatch(7, ColdSpillBatch{
				RunView: ColdMVCCView{MaxValidEpoch: 6},
				Runs:    []ColdRunMeta{r2},
			}))

			// Stale RetireRuns retry for R1 at epoch 8 against RunView=7 -> ErrColdIndexStaleEpoch.
			require.ErrorIs(t, idx.WriteSpillBatch(8, ColdSpillBatch{
				RunView:    ColdMVCCView{MaxValidEpoch: 7},
				RetireRuns: []ColdRunMeta{{GroupID: gidR1, SpillEpoch: 5}},
			}), ErrColdIndexStaleEpoch)
			// Stale UpdateRuns for R2 with wrong ExpectedPriorEpoch -> ErrColdIndexStaleEpoch.
			require.ErrorIs(t, idx.WriteSpillBatch(8, ColdSpillBatch{
				RunView: ColdMVCCView{MaxValidEpoch: 7},
				UpdateRuns: []ColdRunUpdate{{
					ExpectedPriorEpoch: 5,
					New: ColdRunMeta{
						GroupID:      gidR2,
						Scope:        scope,
						HasSingleton: true,
						SingletonKey: lockKey,
						NormalJobs:   1,
						Items:        []ColdRunItem{r2Item},
					},
				}},
			}), ErrColdIndexStaleEpoch)
			// New run attempting to steal R2's live singleton lock or item under RunView=7 -> ErrColdIndexStaleEpoch.
			gidSteal := makeTestRunGroupID(2500, 3)
			require.ErrorIs(t, idx.WriteSpillBatch(8, ColdSpillBatch{
				RunView: ColdMVCCView{MaxValidEpoch: 7},
				Runs: []ColdRunMeta{{
					GroupID:      gidSteal,
					Scope:        scope,
					HasSingleton: true,
					SingletonKey: lockKey,
					NormalJobs:   1,
					Items:        []ColdRunItem{{ItemIDHash: queue.HashItemID([]byte("steal-item")), PointerHash: p2}},
				}},
			}), ErrColdIndexStaleEpoch)
			require.ErrorIs(t, idx.WriteSpillBatch(8, ColdSpillBatch{
				RunView: ColdMVCCView{MaxValidEpoch: 7},
				Runs: []ColdRunMeta{{
					GroupID:    gidSteal,
					Scope:      scope,
					NormalJobs: 1,
					Items:      []ColdRunItem{r2Item},
				}},
			}), ErrColdIndexStaleEpoch)

			// Verify R2's lock was NEVER hidden and MaxWrittenEpoch stayed 7.
			require.Equal(t, uint64(7), idx.MaxWrittenEpoch())
			owner, ok, err := idx.GetColdSingletonLock(scope.L4, lockKey, 8, nil)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, gidR2, owner)

			// 2. Multi-item same-pointer partial cancel + shrink-only enforcement + FinalizeOnEmpty zero-transition.
			gidR3 := makeTestRunGroupID(3000, 10)
			r3Lock := makeTestSingletonKey(88)
			i1 := ColdRunItem{ItemIDHash: queue.HashItemID([]byte("r3-p1-a")), PointerHash: p1}
			i2 := ColdRunItem{ItemIDHash: queue.HashItemID([]byte("r3-p1-b")), PointerHash: p1}
			i3 := ColdRunItem{ItemIDHash: queue.HashItemID([]byte("r3-p2-a")), PointerHash: p2}
			r3 := ColdRunMeta{
				GroupID:         gidR3,
				Scope:           scope,
				FinalizeOnEmpty: true,
				HasSingleton:    true,
				SingletonKey:    r3Lock,
				NormalJobs:      3,
				Items:           []ColdRunItem{i1, i2, i3},
			}
			require.NoError(t, idx.WriteSpillBatch(8, ColdSpillBatch{
				RunView: ColdMVCCView{MaxValidEpoch: 7},
				Runs:    []ColdRunMeta{r3},
			}))

			// Shrink-only rejection cases against RunView=8:
			// a) Adding a new item
			iNew := ColdRunItem{ItemIDHash: queue.HashItemID([]byte("r3-new")), PointerHash: p2}
			require.ErrorIs(t, idx.WriteSpillBatch(9, ColdSpillBatch{
				RunView: ColdMVCCView{MaxValidEpoch: 8},
				UpdateRuns: []ColdRunUpdate{{
					ExpectedPriorEpoch: 8,
					New: ColdRunMeta{
						GroupID: gidR3, Scope: scope, FinalizeOnEmpty: true,
						HasSingleton: true, SingletonKey: r3Lock,
						NormalJobs: 2, Items: []ColdRunItem{i1, iNew},
					},
				}},
			}), ErrColdIndexInvalidArg)
			// b) Not strictly shrinking (same 3 items)
			require.ErrorIs(t, idx.WriteSpillBatch(9, ColdSpillBatch{
				RunView: ColdMVCCView{MaxValidEpoch: 8},
				UpdateRuns: []ColdRunUpdate{{
					ExpectedPriorEpoch: 8,
					New:                r3,
				}},
			}), ErrColdIndexInvalidArg)
			// c) Changing Scope.L4
			require.ErrorIs(t, idx.WriteSpillBatch(9, ColdSpillBatch{
				RunView: ColdMVCCView{MaxValidEpoch: 8},
				UpdateRuns: []ColdRunUpdate{{
					ExpectedPriorEpoch: 8,
					New: ColdRunMeta{
						GroupID: gidR3, Scope: otherScope, FinalizeOnEmpty: true,
						HasSingleton: true, SingletonKey: r3Lock,
						NormalJobs: 2, Items: []ColdRunItem{i2, i3},
					},
				}},
			}), ErrColdIndexInvalidArg)
			// d) Changing SingletonKey while non-finalizing
			require.ErrorIs(t, idx.WriteSpillBatch(9, ColdSpillBatch{
				RunView: ColdMVCCView{MaxValidEpoch: 8},
				UpdateRuns: []ColdRunUpdate{{
					ExpectedPriorEpoch: 8,
					New: ColdRunMeta{
						GroupID: gidR3, Scope: scope, FinalizeOnEmpty: true,
						HasSingleton: true, SingletonKey: makeTestSingletonKey(999),
						NormalJobs: 2, Items: []ColdRunItem{i2, i3},
					},
				}},
			}), ErrColdIndexInvalidArg)
			// e) Changing PointerHash of an existing item
			require.ErrorIs(t, idx.WriteSpillBatch(9, ColdSpillBatch{
				RunView: ColdMVCCView{MaxValidEpoch: 8},
				UpdateRuns: []ColdRunUpdate{{
					ExpectedPriorEpoch: 8,
					New: ColdRunMeta{
						GroupID: gidR3, Scope: scope, FinalizeOnEmpty: true,
						HasSingleton: true, SingletonKey: r3Lock,
						NormalJobs: 2, Items: []ColdRunItem{{ItemIDHash: i2.ItemIDHash, PointerHash: p2}, i3},
					},
				}},
			}), ErrColdIndexInvalidArg)

			// Step A (epoch 9): remove i1 (1 of 2 items on p1). 'v'(p1, R3) MUST remain live!
			require.NoError(t, idx.WriteSpillBatch(9, ColdSpillBatch{
				RunView: ColdMVCCView{MaxValidEpoch: 8},
				UpdateRuns: []ColdRunUpdate{{
					ExpectedPriorEpoch: 8,
					New: ColdRunMeta{
						GroupID: gidR3, Scope: scope, FinalizeOnEmpty: true,
						HasSingleton: true, SingletonKey: r3Lock,
						NormalJobs: 2, Items: []ColdRunItem{i2, i3},
					},
				}},
			}))
			_, ok, err = idx.GetColdRunByItem(i1.ItemIDHash, 9, nil)
			require.NoError(t, err)
			require.False(t, ok)
			gotI2Owner, ok, err := idx.GetColdRunByItem(i2.ItemIDHash, 9, nil)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, gidR3, gotI2Owner)

			p1Runs, _, _, _ := collectAllRunsByPointer(t, idx, p1, 10, 0, 9, nil)
			foundR3OnPtrA := false
			for _, e := range p1Runs {
				if e.GroupID == gidR3 {
					foundR3OnPtrA = true
				}
			}
			require.True(t, foundR3OnPtrA, "'v'(p1, R3) must remain live while i2 is still on p1")

			// Step B (epoch 10): remove i2 (last item on p1). 'v'(p1, R3) MUST retire, 'v'(p2, R3) stays live!
			require.NoError(t, idx.WriteSpillBatch(10, ColdSpillBatch{
				RunView: ColdMVCCView{MaxValidEpoch: 9},
				UpdateRuns: []ColdRunUpdate{{
					ExpectedPriorEpoch: 9,
					New: ColdRunMeta{
						GroupID: gidR3, Scope: scope, FinalizeOnEmpty: true,
						HasSingleton: true, SingletonKey: r3Lock,
						NormalJobs: 1, Items: []ColdRunItem{i3},
					},
				}},
			}))
			_, ok, err = idx.GetColdRunByItem(i2.ItemIDHash, 10, nil)
			require.NoError(t, err)
			require.False(t, ok)
			p1Runs, _, _, _ = collectAllRunsByPointer(t, idx, p1, 10, 0, 10, nil)
			for _, e := range p1Runs {
				require.NotEqual(t, gidR3, e.GroupID, "'v'(p1, R3) must be retired once last item on p1 is removed")
			}
			p2Runs, _, _, _ := collectAllRunsByPointer(t, idx, p2, 10, 0, 10, nil)
			require.Len(t, p2Runs, 1)
			require.Equal(t, gidR3, p2Runs[0].GroupID)

			// Step C (epoch 11): zero-transition FinalizeOnEmpty run -> 't'(Finalizing+PendingFinalize) + 'f' + 'k',
			// automatically retiring 'l', 'u'(i3), 'v'(p2, R3), 'w'.
			r3Fin := ColdPendingFinalize{
				EnqueueLSN: 777,
				GroupID:    gidR3,
				Scope:      scope,
				AtMS:       3500,
			}
			require.NoError(t, idx.WriteSpillBatch(11, ColdSpillBatch{
				RunView: ColdMVCCView{MaxValidEpoch: 10},
				UpdateRuns: []ColdRunUpdate{{
					ExpectedPriorEpoch: 10,
					New: ColdRunMeta{
						GroupID:         gidR3,
						Scope:           scope,
						FinalizeOnEmpty: true,
						Finalizing:      true,
						PendingFinalize: true,
						PendingFinLSN:   r3Fin.EnqueueLSN,
						HasSingleton:    false,
						NormalJobs:      0,
					},
				}},
				PendingFinalizes: []ColdPendingFinalize{r3Fin},
			}))

			gotR3, ok, err := idx.GetColdRun(gidR3, 11, nil)
			require.NoError(t, err)
			require.True(t, ok)
			require.True(t, gotR3.Finalizing)
			require.True(t, gotR3.PendingFinalize)
			require.Equal(t, uint64(777), gotR3.PendingFinLSN)
			require.False(t, gotR3.HasSingleton)
			require.Empty(t, gotR3.Items)

			_, ok, err = idx.GetColdSingletonLock(scope.L4, r3Lock, 11, nil)
			require.NoError(t, err)
			require.False(t, ok)
			_, ok, err = idx.GetColdRunByItem(i3.ItemIDHash, 11, nil)
			require.NoError(t, err)
			require.False(t, ok)
			p2Runs, _, _, _ = collectAllRunsByPointer(t, idx, p2, 10, 0, 11, nil)
			require.Empty(t, p2Runs)
			wRuns, _, _, _ := collectAllRunsByScopeTS(t, idx, scope.L4, true, 3000, true, 3000, 10, 0, 11, nil)
			require.Empty(t, wRuns)

			gotF, ok, err := idx.GetColdPendingFinalize(r3Fin.EnqueueLSN, gidR3, 11, nil)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, scope, gotF.Scope)
			gotK, ok, err := idx.GetColdPendingFinalizeByItemKey(queue.FinalizeItemKey(gidR3), 11, nil)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, gotF, gotK)

			// Cannot shrink-update an already-Finalizing run.
			require.ErrorIs(t, idx.WriteSpillBatch(12, ColdSpillBatch{
				RunView: ColdMVCCView{MaxValidEpoch: 11},
				UpdateRuns: []ColdRunUpdate{{
					ExpectedPriorEpoch: 11,
					New: ColdRunMeta{
						GroupID: gidR3, Scope: scope, FinalizeOnEmpty: true,
						Finalizing: true, PendingFinalize: true, PendingFinLSN: 778,
					},
				}},
			}), ErrColdIndexInvalidArg)
		})
	}
}

func TestColdRunIndex_MultiChunkStagedEpochReadFence(t *testing.T) {
	sharedCache := pebble.NewCache(4 << 20)
	defer sharedCache.Unref()
	ctx := context.Background()

	scope := makeTestRunScope(1, 2, 3, 500)
	ptr := makeTestPointerKey(1, 2, 3, 500, 1, 1, 1).PointerHash()

	// Create 6 runs across 3 chunks (2 per chunk): even runs are FinalizeOnEmpty
	// (transition to Finalizing + 'f'/'k'), odd runs are retired completely.
	type chunkRun struct {
		meta ColdRunMeta
		fin  ColdPendingFinalize
	}
	runs := make([]chunkRun, 6)
	for i := range 6 {
		gid := makeTestRunGroupID(1000+int64(i)*100, uint64(i+1))
		item := ColdRunItem{
			ItemIDHash:  queue.HashItemID([]byte(fmt.Sprintf("chunk-item-%d", i))),
			PointerHash: ptr,
		}
		foe := i%2 == 0
		runs[i] = chunkRun{
			meta: ColdRunMeta{
				GroupID:         gid,
				Scope:           scope,
				FinalizeOnEmpty: foe,
				HasSingleton:    true,
				SingletonKey:    makeTestSingletonKey(uint64(100 + i)),
				NormalJobs:      1,
				Items:           []ColdRunItem{item},
			},
			fin: ColdPendingFinalize{
				EnqueueLSN: uint64(900 + i),
				GroupID:    gid,
				Scope:      scope,
				AtMS:       2000 + int64(i),
			},
		}
	}

	makeChunkBatch := func(chunkIdx int, view ColdMVCCView) ColdSpillBatch {
		a := runs[chunkIdx*2]
		b := runs[chunkIdx*2+1]
		return ColdSpillBatch{
			RunView: view,
			UpdateRuns: []ColdRunUpdate{{
				ExpectedPriorEpoch: 9,
				New: ColdRunMeta{
					GroupID:         a.meta.GroupID,
					Scope:           scope,
					FinalizeOnEmpty: true,
					Finalizing:      true,
					PendingFinalize: true,
					PendingFinLSN:   a.fin.EnqueueLSN,
					HasSingleton:    false,
					NormalJobs:      0,
				},
			}},
			PendingFinalizes: []ColdPendingFinalize{a.fin},
			RetireRuns:       []ColdRunMeta{{GroupID: b.meta.GroupID, SpillEpoch: 9}},
		}
	}

	assertBaseViewUntouched := func(t *testing.T, idx ColdIndex, maxValid uint64, aborted []EpochRange) {
		t.Helper()
		for i := range runs {
			owner, ok, err := idx.GetColdSingletonLock(scope.L4, runs[i].meta.SingletonKey, maxValid, aborted)
			require.NoError(t, err)
			require.True(t, ok, "lock %d must remain visible in base view", i)
			require.Equal(t, runs[i].meta.GroupID, owner)

			if runs[i].meta.FinalizeOnEmpty {
				_, ok, err = idx.GetColdPendingFinalizeByItemKey(queue.FinalizeItemKey(runs[i].meta.GroupID), maxValid, aborted)
				require.NoError(t, err)
				require.False(t, ok, "pending finalize %d must be invisible before staged epoch publishes", i)
			}
		}
		fins, _, _, _ := collectAllPendingFinalizes(t, idx, 10, 0, maxValid, aborted)
		require.Empty(t, fins)
	}

	for _, b := range coldIndexBackends(sharedCache) {
		t.Run(b.name, func(t *testing.T) {
			var idx ColdIndex
			var diskDir string
			if b.name == "PebbleDisk" {
				diskDir = filepath.Join(t.TempDir(), "staged-fence")
				pIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: diskDir})
				require.NoError(t, err)
				idx = pIdx
				t.Cleanup(func() { _ = idx.Close() })
			} else {
				idx = b.open(t)
			}

			// Seed all 6 runs at epoch 9 (committed base view).
			seed := make([]ColdRunMeta, len(runs))
			for i := range runs {
				seed[i] = runs[i].meta
			}
			require.NoError(t, idx.WriteSpillBatch(9, ColdSpillBatch{Runs: seed}))
			require.NoError(t, idx.RecordCommittedEpoch(9))
			require.NoError(t, idx.Flush(ctx))

			baseView := ColdMVCCView{MaxValidEpoch: 9}

			// Stage chunk 0 and chunk 1 at unpublished stageEp = 10 against baseView = 9.
			require.NoError(t, idx.WriteSpillBatch(10, makeChunkBatch(0, baseView)))
			assertBaseViewUntouched(t, idx, 9, nil)

			// Same-epoch duplicate write to chunk 0 must be rejected cleanly.
			require.ErrorIs(t, idx.WriteSpillBatch(10, makeChunkBatch(0, baseView)), ErrColdIndexInvalidArg)

			require.NoError(t, idx.WriteSpillBatch(10, makeChunkBatch(1, baseView)))
			assertBaseViewUntouched(t, idx, 9, nil)

			// Simulate crash/abort after chunk 1 before chunk 2 runs!
			if diskDir != "" {
				require.NoError(t, idx.Flush(ctx))
				require.NoError(t, idx.Close())
				reopened, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: diskDir})
				require.NoError(t, err)
				idx = reopened
				require.Equal(t, uint64(9), idx.CommittedEpoch())
				require.Equal(t, uint64(10), idx.MaxWrittenEpoch())
			}

			// Mark [10, 10] aborted and verify zero partial cancel state leaks.
			aborted := []EpochRange{{From: 10, To: 10}}
			assertBaseViewUntouched(t, idx, 10, aborted)

			// Replay all 3 chunks at stageEp = 11 against baseViewWithAbort.
			replayView := ColdMVCCView{MaxValidEpoch: 10, Aborted: aborted}
			require.NoError(t, idx.WriteSpillBatch(11, makeChunkBatch(0, replayView)))
			assertBaseViewUntouched(t, idx, 10, aborted)
			require.NoError(t, idx.WriteSpillBatch(11, makeChunkBatch(1, replayView)))
			assertBaseViewUntouched(t, idx, 10, aborted)
			require.NoError(t, idx.WriteSpillBatch(11, makeChunkBatch(2, replayView)))
			assertBaseViewUntouched(t, idx, 10, aborted)

			// Publish stageEp = 11 atomically by advancing maxValidEpoch to 11.
			for i := range runs {
				_, ok, err := idx.GetColdSingletonLock(scope.L4, runs[i].meta.SingletonKey, 11, aborted)
				require.NoError(t, err)
				require.False(t, ok, "lock %d must be released atomically at epoch 11", i)

				if runs[i].meta.FinalizeOnEmpty {
					gotRun, ok, err := idx.GetColdRun(runs[i].meta.GroupID, 11, aborted)
					require.NoError(t, err)
					require.True(t, ok)
					require.True(t, gotRun.Finalizing)
					require.Equal(t, uint64(11), gotRun.SpillEpoch)

					gotFin, ok, err := idx.GetColdPendingFinalizeByItemKey(queue.FinalizeItemKey(runs[i].meta.GroupID), 11, aborted)
					require.NoError(t, err)
					require.True(t, ok)
					require.Equal(t, runs[i].fin.EnqueueLSN, gotFin.EnqueueLSN)
				} else {
					_, ok, err := idx.GetColdRun(runs[i].meta.GroupID, 11, aborted)
					require.NoError(t, err)
					require.False(t, ok)
				}
			}
			fins, _, _, _ := collectAllPendingFinalizes(t, idx, 10, 0, 11, aborted)
			require.Len(t, fins, 3)
			byPtr, _, _, _ := collectAllRunsByPointer(t, idx, ptr, 10, 0, 11, aborted)
			require.Empty(t, byPtr)
			byTS, _, _, _ := collectAllRunsByScopeTS(t, idx, scope.L4, false, 0, false, 0, 10, 0, 11, aborted)
			require.Empty(t, byTS)
		})
	}
}

func TestColdRunIndex_BoundedPaginationAndViewChange(t *testing.T) {
	sharedCache := pebble.NewCache(4 << 20)
	defer sharedCache.Unref()

	scope := makeTestRunScope(1, 2, 3, 600)
	ptr := makeTestPointerKey(1, 2, 3, 600, 1, 1, 1).PointerHash()

	type paritySnap struct {
		v []ColdRunByPointerEntry
		w []ColdRunByScopeTSEntry
		t []ColdRunMeta
		f []ColdPendingFinalize
	}
	snaps := make(map[string]paritySnap, 3)

	for _, b := range coldIndexBackends(sharedCache) {
		t.Run(b.name, func(t *testing.T) {
			idx := b.open(t)

			// Invalid option checks.
			_, err := idx.ListColdRunsByPointer(ColdRunByPointerListOptions{PointerHash: ptr, Limit: 0}, 1, nil)
			require.ErrorIs(t, err, ErrColdIndexInvalidArg)
			_, err = idx.ListColdRunsByPointer(ColdRunByPointerListOptions{PointerHash: ptr, Limit: 1, HasEpochCursor: true}, 1, nil)
			require.ErrorIs(t, err, ErrColdIndexInvalidArg)
			_, err = idx.ListColdRunsByScopeTS(ColdRunByScopeTSListOptions{ScopeL4: scope.L4, Limit: 0}, 1, nil)
			require.ErrorIs(t, err, ErrColdIndexInvalidArg)
			_, err = idx.ListColdRunsAll(ColdRunListAllOptions{Limit: 0}, 1, nil)
			require.ErrorIs(t, err, ErrColdIndexInvalidArg)
			_, err = idx.ListColdPendingFinalizes(ColdPendingFinalizeListOptions{Limit: 0}, 1, nil)
			require.ErrorIs(t, err, ErrColdIndexInvalidArg)

			// Seed 4 live runs + 1 retired run + 4 live pending finalizes + 1 retired pending finalize.
			gids := make([][16]byte, 5)
			for i := range 5 {
				gids[i] = makeTestRunGroupID(1000+int64(i)*100, uint64(i+1))
			}

			var liveRuns []ColdRunMeta
			var liveFins []ColdPendingFinalize
			g4ItemA := ColdRunItem{ItemIDHash: queue.HashItemID([]byte("pg-item-4-a")), PointerHash: ptr}
			g4ItemB := ColdRunItem{ItemIDHash: queue.HashItemID([]byte("pg-item-4-b")), PointerHash: ptr}
			for i := range 5 {
				items := []ColdRunItem{{
					ItemIDHash:  queue.HashItemID([]byte(fmt.Sprintf("pg-item-%d", i))),
					PointerHash: ptr,
				}}
				if i == 4 {
					items = []ColdRunItem{g4ItemA, g4ItemB}
				}
				liveRuns = append(liveRuns, ColdRunMeta{
					GroupID:    gids[i],
					Scope:      scope,
					NormalJobs: uint32(len(items)),
					Items:      items,
				})
				liveFins = append(liveFins, ColdPendingFinalize{
					EnqueueLSN: uint64(100 + i),
					GroupID:    gids[i],
					Scope:      scope,
					AtMS:       2000 + int64(i),
				})
			}
			require.NoError(t, idx.WriteSpillBatch(1, ColdSpillBatch{
				Runs:             liveRuns,
				PendingFinalizes: liveFins,
			}))

			// Retire slot 2 at epoch 2.
			require.NoError(t, idx.WriteSpillBatch(2, ColdSpillBatch{
				RunView:                ColdMVCCView{MaxValidEpoch: 1},
				RetireRuns:             []ColdRunMeta{{GroupID: gids[2], SpillEpoch: 1}},
				RetirePendingFinalizes: []ColdPendingFinalizeKey{{EnqueueLSN: 102, GroupID: gids[2]}},
			}))

			// Stack 12 aborted retirement versions (epochs 20..31) in front of slot 0 and slot 3 across 'v', 'w', 't', 'f'.
			for ep := uint64(20); ep <= 31; ep++ {
				var abortedSoFar []EpochRange
				if ep > 20 {
					abortedSoFar = []EpochRange{{From: 20, To: ep - 1}}
				}
				require.NoError(t, idx.WriteSpillBatch(ep, ColdSpillBatch{
					RunView: ColdMVCCView{MaxValidEpoch: ep - 1, Aborted: abortedSoFar},
					RetireRuns: []ColdRunMeta{
						{GroupID: gids[0], SpillEpoch: 1},
						{GroupID: gids[3], SpillEpoch: 1},
					},
					RetirePendingFinalizes: []ColdPendingFinalizeKey{
						{EnqueueLSN: 100, GroupID: gids[0]},
						{EnqueueLSN: 103, GroupID: gids[3]},
					},
				}))
			}

			aborted := []EpochRange{{From: 20, To: 31}}
			maxValid := uint64(31)

			// Compare MaxPhysicalKeys == 1, Limit == 1 against unbounded scans across all 4 APIs.
			vBounded, _, vBudget, vEpCur := collectAllRunsByPointer(t, idx, ptr, 1, 1, maxValid, aborted)
			vUnbounded, _, _, _ := collectAllRunsByPointer(t, idx, ptr, 100, 0, maxValid, aborted)
			require.True(t, vBudget)
			require.True(t, vEpCur)
			require.Equal(t, vUnbounded, vBounded)
			require.Len(t, vBounded, 4)

			wBounded, _, wBudget, wEpCur := collectAllRunsByScopeTS(t, idx, scope.L4, true, 1000, true, 1400, 1, 1, maxValid, aborted)
			wUnbounded, _, _, _ := collectAllRunsByScopeTS(t, idx, scope.L4, true, 1000, true, 1400, 100, 0, maxValid, aborted)
			require.True(t, wBudget)
			require.True(t, wEpCur)
			require.Equal(t, wUnbounded, wBounded)
			require.Len(t, wBounded, 4)

			tBounded, _, tBudget, tEpCur := collectAllRuns(t, idx, 1, 1, maxValid, aborted)
			tUnbounded, _, _, _ := collectAllRuns(t, idx, 100, 0, maxValid, aborted)
			require.True(t, tBudget)
			require.True(t, tEpCur)
			require.Equal(t, tUnbounded, tBounded)
			require.Len(t, tBounded, 4)

			fBounded, _, fBudget, fEpCur := collectAllPendingFinalizes(t, idx, 1, 1, maxValid, aborted)
			fUnbounded, _, _, _ := collectAllPendingFinalizes(t, idx, 100, 0, maxValid, aborted)
			require.True(t, fBudget)
			require.True(t, fEpCur)
			require.Equal(t, fUnbounded, fBounded)
			require.Len(t, fBounded, 4)

			snaps[b.name] = paritySnap{v: vBounded, w: wBounded, t: tBounded, f: fBounded}

			// View-change between pages: write a shrink-updated version at epoch 35 and an aborted retire at 36,
			// then resume an in-flight cursor after switching (maxValidEpoch, aborted).
			// Must never panic, never infinite-loop, and never return out-of-view records.
			require.NoError(t, idx.WriteSpillBatch(35, ColdSpillBatch{
				RunView: ColdMVCCView{MaxValidEpoch: maxValid, Aborted: aborted},
				UpdateRuns: []ColdRunUpdate{{
					ExpectedPriorEpoch: 1,
					New: ColdRunMeta{
						GroupID:    gids[4],
						Scope:      scope,
						NormalJobs: 1,
						Items:      []ColdRunItem{g4ItemA},
					},
				}},
			}))
			require.NoError(t, idx.WriteSpillBatch(36, ColdSpillBatch{
				RunView:    ColdMVCCView{MaxValidEpoch: 35, Aborted: aborted},
				RetireRuns: []ColdRunMeta{{GroupID: gids[4], SpillEpoch: 35}},
			}))

			opts := ColdRunListAllOptions{Limit: 1, MaxPhysicalKeys: 1}
			page1, err := idx.ListColdRunsAll(opts, maxValid, aborted)
			require.NoError(t, err)
			require.True(t, page1.HasMore)

			// Switch view mid-scan to maxValid=36, aborted=[20..31, 36..36] and drain to completion.
			newAborted := []EpochRange{{From: 20, To: 31}, {From: 36, To: 36}}
			opts.HasCursor = true
			opts.AfterGroupID = page1.NextAfterGroupID
			opts.HasEpochCursor = page1.HasNextEpochCursor
			opts.BeforeEpoch = page1.NextBeforeEpoch

			steps := 0
			for {
				steps++
				require.LessOrEqual(t, steps, 200, "view-change pagination must terminate cleanly")
				res, err := idx.ListColdRunsAll(opts, 36, newAborted)
				require.NoError(t, err)
				for _, r := range res.Runs {
					require.True(t, IsValidColdIdxEpoch(r.SpillEpoch, 36, newAborted), "returned run epoch %d must be in active view", r.SpillEpoch)
				}
				if !res.HasMore {
					break
				}
				opts.HasCursor = true
				opts.AfterGroupID = res.NextAfterGroupID
				opts.HasEpochCursor = res.HasNextEpochCursor
				opts.BeforeEpoch = res.NextBeforeEpoch
			}
		})
	}

	require.Equal(t, snaps["PebbleDisk"], snaps["PebbleMemFS"])
	require.Equal(t, snaps["PebbleDisk"], snaps["MemColdIndex"])
}

func TestColdRunIndex_CrashSafeMultiStepScrub(t *testing.T) {
	sharedCache := pebble.NewCache(4 << 20)
	defer sharedCache.Unref()
	ctx := context.Background()

	scope := makeTestRunScope(1, 2, 3, 700)
	ptr := makeTestPointerKey(1, 2, 3, 700, 1, 1, 1).PointerHash()

	gidDead := makeTestRunGroupID(1000, 1)
	gidLive := makeTestRunGroupID(2000, 2)
	gidFuture := makeTestRunGroupID(3000, 3)

	deadLock := makeTestSingletonKey(1)
	liveLock := makeTestSingletonKey(2)
	futureLock := makeTestSingletonKey(3)

	deadItem := ColdRunItem{ItemIDHash: queue.HashItemID([]byte("scrub-dead-item")), PointerHash: ptr}
	liveItem := ColdRunItem{ItemIDHash: queue.HashItemID([]byte("scrub-live-item")), PointerHash: ptr}
	futureItem := ColdRunItem{ItemIDHash: queue.HashItemID([]byte("scrub-future-item")), PointerHash: ptr}

	deadFinLSN := uint64(801)
	liveFinLSN := uint64(802)
	futureFinLSN := uint64(803)

	const (
		stackVersions = 20
		retireEpoch   = uint64(25) // delete marker epoch
		maxEpoch      = uint64(26) // scrub seals <= 26
		futureEpoch   = uint64(30) // > maxEpoch, must survive scrub
	)
	aborted := []EpochRange{{From: 2, To: 2}, {From: 5, To: 6}, {From: 26, To: 26}}

	for _, maxKeys := range []int{1, 3} {
		for _, b := range coldIndexBackends(sharedCache) {
			t.Run(fmt.Sprintf("%s/maxKeys=%d", b.name, maxKeys), func(t *testing.T) {
				var idx ColdIndex
				var diskDir string
				if b.name == "PebbleDisk" {
					diskDir = filepath.Join(t.TempDir(), "scrub-crash")
					pIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: diskDir})
					require.NoError(t, err)
					idx = pIdx
					t.Cleanup(func() { _ = idx.Close() })
				} else {
					idx = b.open(t)
				}

				// Write 20 versions (epochs 1..20) for gidDead and gidLive across ALL 7 prefixes
				// ('t', 'l', 'u', 'v', 'w', 'f', 'k') using fenced live/retire transitions.
				writeBothLive := func(ep uint64, view ColdMVCCView) {
					require.NoError(t, idx.WriteSpillBatch(ep, ColdSpillBatch{
						RunView: view,
						Runs: []ColdRunMeta{
							{
								GroupID:      gidDead,
								Scope:        scope,
								HasSingleton: true,
								SingletonKey: deadLock,
								NormalJobs:   1,
								Items:        []ColdRunItem{deadItem},
							},
							{
								GroupID:      gidLive,
								Scope:        scope,
								HasSingleton: true,
								SingletonKey: liveLock,
								NormalJobs:   1,
								Items:        []ColdRunItem{liveItem},
							},
						},
						PendingFinalizes: []ColdPendingFinalize{
							{EnqueueLSN: deadFinLSN, GroupID: gidDead, Scope: scope, AtMS: 1000 + int64(ep)},
							{EnqueueLSN: liveFinLSN, GroupID: gidLive, Scope: scope, AtMS: 2000 + int64(ep)},
						},
					}))
				}
				retireBoth := func(ep, priorEp uint64, view ColdMVCCView) {
					require.NoError(t, idx.WriteSpillBatch(ep, ColdSpillBatch{
						RunView: view,
						RetireRuns: []ColdRunMeta{
							{GroupID: gidDead, SpillEpoch: priorEp},
							{GroupID: gidLive, SpillEpoch: priorEp},
						},
						RetirePendingFinalizes: []ColdPendingFinalizeKey{
							{EnqueueLSN: deadFinLSN, GroupID: gidDead},
							{EnqueueLSN: liveFinLSN, GroupID: gidLive},
						},
					}))
				}

				abortedPre20 := []EpochRange{{From: 2, To: 2}, {From: 5, To: 6}}
				// ep=1: initial live write on empty index.
				writeBothLive(1, ColdMVCCView{})
				// ep=2 (aborted): retire attempt against ep=1.
				retireBoth(2, 1, ColdMVCCView{MaxValidEpoch: 1})
				// ep=3: committed retire against ep=1 (with ep=2 aborted).
				retireBoth(3, 1, ColdMVCCView{MaxValidEpoch: 2, Aborted: []EpochRange{{From: 2, To: 2}}})
				// ep=4: re-write live after ep=3 retire.
				writeBothLive(4, ColdMVCCView{MaxValidEpoch: 3, Aborted: []EpochRange{{From: 2, To: 2}}})
				// ep=5, 6 (aborted): retire attempts against ep=4.
				retireBoth(5, 4, ColdMVCCView{MaxValidEpoch: 4, Aborted: []EpochRange{{From: 2, To: 2}}})
				retireBoth(6, 4, ColdMVCCView{MaxValidEpoch: 5, Aborted: []EpochRange{{From: 2, To: 2}, {From: 5, To: 5}}})
				// ep=7: committed retire against ep=4 (with ep=2, 5..6 aborted).
				retireBoth(7, 4, ColdMVCCView{MaxValidEpoch: 6, Aborted: abortedPre20})
				// ep=8..20: alternating live (even) and retire (odd), ending live at ep=20.
				for ep := uint64(8); ep <= stackVersions; ep++ {
					view := ColdMVCCView{MaxValidEpoch: ep - 1, Aborted: abortedPre20}
					if ep%2 == 0 {
						writeBothLive(ep, view)
					} else {
						retireBoth(ep, ep-1, view)
					}
				}

				// Write committed delete markers at retireEpoch = 25 for gidDead across all 7 prefixes.
				require.NoError(t, idx.WriteSpillBatch(retireEpoch, ColdSpillBatch{
					RunView:                ColdMVCCView{MaxValidEpoch: stackVersions, Aborted: abortedPre20},
					RetireRuns:             []ColdRunMeta{{GroupID: gidDead, SpillEpoch: stackVersions}},
					RetirePendingFinalizes: []ColdPendingFinalizeKey{{EnqueueLSN: deadFinLSN, GroupID: gidDead}},
				}))

				// Add an aborted live write at epoch 26 right on top of the delete marker.
				require.NoError(t, idx.WriteSpillBatch(26, ColdSpillBatch{
					RunView: ColdMVCCView{MaxValidEpoch: retireEpoch, Aborted: abortedPre20},
					Runs: []ColdRunMeta{{
						GroupID:      gidDead,
						Scope:        scope,
						HasSingleton: true,
						SingletonKey: deadLock,
						NormalJobs:   1,
						Items:        []ColdRunItem{deadItem},
					}},
					PendingFinalizes: []ColdPendingFinalize{
						{EnqueueLSN: deadFinLSN, GroupID: gidDead, Scope: scope, AtMS: 9999},
					},
				}))

				// Add a > maxEpoch (epoch 30) record on gidFuture across all 7 prefixes.
				require.NoError(t, idx.WriteSpillBatch(futureEpoch, ColdSpillBatch{
					RunView: ColdMVCCView{MaxValidEpoch: maxEpoch, Aborted: aborted},
					Runs: []ColdRunMeta{{
						GroupID:      gidFuture,
						Scope:        scope,
						HasSingleton: true,
						SingletonKey: futureLock,
						NormalJobs:   1,
						Items:        []ColdRunItem{futureItem},
					}},
					PendingFinalizes: []ColdPendingFinalize{
						{EnqueueLSN: futureFinLSN, GroupID: gidFuture, Scope: scope, AtMS: 3000},
					},
				}))
				require.NoError(t, idx.Flush(ctx))

				assertInvariants := func(cur ColdIndex) {
					// gidDead must NEVER resurrect on ANY of the 7 prefixes!
					_, ok, err := cur.GetColdRun(gidDead, maxEpoch, aborted)
					require.NoError(t, err)
					require.False(t, ok, "'t' resurrected for gidDead")

					_, ok, err = cur.GetColdSingletonLock(scope.L4, deadLock, maxEpoch, aborted)
					require.NoError(t, err)
					require.False(t, ok, "'l' resurrected for gidDead")

					_, ok, err = cur.GetColdRunByItem(deadItem.ItemIDHash, maxEpoch, aborted)
					require.NoError(t, err)
					require.False(t, ok, "'u' resurrected for gidDead")

					byPtr, _, _, _ := collectAllRunsByPointer(t, cur, ptr, 10, 0, maxEpoch, aborted)
					for _, e := range byPtr {
						require.NotEqual(t, gidDead, e.GroupID, "'v' resurrected for gidDead")
					}
					byTS, _, _, _ := collectAllRunsByScopeTS(t, cur, scope.L4, false, 0, false, 0, 10, 0, maxEpoch, aborted)
					for _, e := range byTS {
						require.NotEqual(t, gidDead, e.GroupID, "'w' resurrected for gidDead")
					}

					_, ok, err = cur.GetColdPendingFinalize(deadFinLSN, gidDead, maxEpoch, aborted)
					require.NoError(t, err)
					require.False(t, ok, "'f' resurrected for gidDead")

					_, ok, err = cur.GetColdPendingFinalizeByItemKey(queue.FinalizeItemKey(gidDead), maxEpoch, aborted)
					require.NoError(t, err)
					require.False(t, ok, "'k' resurrected for gidDead")

					// gidLive must remain live on all 7 prefixes!
					gotLive, ok, err := cur.GetColdRun(gidLive, maxEpoch, aborted)
					require.NoError(t, err)
					require.True(t, ok)
					require.Equal(t, uint64(stackVersions), gotLive.SpillEpoch)

					gotLiveLock, ok, err := cur.GetColdSingletonLock(scope.L4, liveLock, maxEpoch, aborted)
					require.NoError(t, err)
					require.True(t, ok)
					require.Equal(t, gidLive, gotLiveLock)

					gotLiveItem, ok, err := cur.GetColdRunByItem(liveItem.ItemIDHash, maxEpoch, aborted)
					require.NoError(t, err)
					require.True(t, ok)
					require.Equal(t, gidLive, gotLiveItem)

					gotLiveFin, ok, err := cur.GetColdPendingFinalize(liveFinLSN, gidLive, maxEpoch, aborted)
					require.NoError(t, err)
					require.True(t, ok)
					require.Equal(t, uint64(stackVersions), gotLiveFin.SpillEpoch)

					gotLiveFinK, ok, err := cur.GetColdPendingFinalizeByItemKey(queue.FinalizeItemKey(gidLive), maxEpoch, aborted)
					require.NoError(t, err)
					require.True(t, ok)
					require.Equal(t, gotLiveFin, gotLiveFinK)

					// gidFuture (> maxEpoch) must remain intact at futureEpoch.
					gotFut, ok, err := cur.GetColdRun(gidFuture, futureEpoch, aborted)
					require.NoError(t, err)
					require.True(t, ok)
					require.Equal(t, futureEpoch, gotFut.SpillEpoch)
				}

				cur := ColdIndexScrubCursor{}
				steps := 0
				totalDeleted := 0
				reopenedMidScrub := false
				for {
					steps++
					require.LessOrEqual(t, steps, 1000, "scrub must make strict forward progress and finish")
					st, err := idx.ScrubStepWithPtrMeta(ctx, &cur, maxKeys, maxEpoch, aborted, nil)
					require.NoError(t, err)
					totalDeleted += st.Deleted

					// Simulate crash/reopen on PebbleDisk mid-scrub across multiple steps!
					if diskDir != "" && !st.Done && st.Deleted > 0 && steps%5 == 1 {
						require.NoError(t, idx.Flush(ctx))
						require.NoError(t, idx.Close())
						reopened, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: diskDir})
						require.NoError(t, err)
						idx = reopened
						reopenedMidScrub = true
					}

					assertInvariants(idx)
					if st.Done {
						break
					}
				}
				require.Equal(t, coldIdxScrubPhaseDone, cur.Phase)
				require.Greater(t, totalDeleted, 7*stackVersions)
				if diskDir != "" {
					require.True(t, reopenedMidScrub, "expected PebbleDisk crash/reopen during multi-step scrub")
				}

				// Verify physical reclamation: zero keys remain for gidDead; exactly 1 version
				// remains for gidLive and gidFuture on each of the 7 prefixes.
				switch impl := idx.(type) {
				case *MemColdIndex:
					impl.mu.Lock()
					require.Equal(t, 2, impl.runs.totalVersions())
					require.Equal(t, 2, impl.singletonLocks.totalVersions())
					require.Equal(t, 2, impl.runItems.totalVersions())
					require.Equal(t, 2, impl.runPtrs.totalVersions())
					require.Equal(t, 2, impl.runScopeTS.totalVersions())
					require.Equal(t, 2, impl.pendingFins.totalVersions())
					require.Equal(t, 2, impl.pendingFinItems.totalVersions())
					require.Equal(t, 2, impl.pendingFinScopes.totalVersions())
					impl.mu.Unlock()
				case *PebbleColdIndex:
					for _, prefix := range []byte{
						coldIdxPrefixRun,
						coldIdxPrefixSingletonLock,
						coldIdxPrefixRunItem,
						coldIdxPrefixRunPtr,
						coldIdxPrefixRunScopeTS,
						coldIdxPrefixPendingFin,
						coldIdxPrefixPendingFinItem,
						coldIdxPrefixPendingFinScope,
					} {
						it, err := impl.db.NewIter(&pebble.IterOptions{
							LowerBound: []byte{prefix},
							UpperBound: []byte{prefix + 1},
						})
						require.NoError(t, err)
						count := 0
						for ok := it.First(); ok; ok = it.Next() {
							count++
						}
						require.NoError(t, it.Close())
						require.Equal(t, 2, count, "prefix %q must retain only gidLive(ep=20) and gidFuture(ep=30)", prefix)
					}
				}
			})
		}
	}
}

func TestColdRunIndex_BloomPrefixSplitAndV1CollapseGuards(t *testing.T) {
	ctx := context.Background()

	// 1. Comparer Split & ImmediateSuccessor across all 15 prefixes (+ 'm') and 0xFF edge bytes.
	t.Run("ComparerPrefixSplitAndImmediateSuccessor", func(t *testing.T) {
		cmp := coldIndexComparer
		require.Equal(t, "statestore.queue.coldidx.run/v1", cmp.Name)

		var ff16 [16]byte
		for i := range ff16 {
			ff16[i] = 0xff
		}
		var ffKey queue.ItemKey
		copy(ffKey[:], ff16[:])
		var ffPtr coldqueue.PointerHash
		copy(ffPtr[:], ff16[:])

		var (
			itemKey      [coldIdxItemKeyLen]byte
			groupKey     [coldIdxGroupKeyLen]byte
			hashKey      [coldIdxHashKeyLen]byte
			ptrKey       [coldIdxPtrKeyLen]byte
			queueKey     [coldIdxQueueKeyLen]byte
			readyPtrKey  [coldIdxReadyPtrKeyLen]byte
			readyScopeK  [coldIdxReadyScopeKeyLen]byte
			runKey       [coldIdxRunKeyLen]byte
			lockKey      [coldIdxSingletonLockKeyLen]byte
			runItemKey   [coldIdxRunItemKeyLen]byte
			runPtrKey    [coldIdxRunPtrKeyLen]byte
			runScopeTSK  [coldIdxRunScopeTSKeyLen]byte
			pendFinKey   [coldIdxPendingFinKeyLen]byte
			pendFinItemK [coldIdxPendingFinItemKeyLen]byte
			cutBindKey   [coldIdxCutBindingKeyLen]byte
		)
		encodeColdIdxItemKey(&itemKey, ffKey, 1)
		encodeColdIdxGroupKey(&groupKey, ff16, ffKey, 1)
		encodeColdIdxHashKey(&hashKey, ffPtr, 1)
		encodeColdIdxPtrKey(&ptrKey, ff16, ffPtr, 1)
		encodeColdIdxQueueKey(&queueKey, ffPtr, coldqueue.LaneNormal, math.MaxInt64, ffKey, 1)
		encodeColdIdxReadyPtrKey(&readyPtrKey, ff16, math.MaxInt64, ffPtr, 1)
		encodeColdIdxReadyScopeKey(&readyScopeK, math.MaxInt64, ff16, 1)
		encodeColdIdxRunKey(&runKey, ff16, 1)
		encodeColdIdxSingletonLockKey(&lockKey, ff16, ff16, 1)
		encodeColdIdxRunItemKey(&runItemKey, ffKey, 1)
		encodeColdIdxRunPtrKey(&runPtrKey, ffPtr, ff16, 1)
		encodeColdIdxRunScopeTSKey(&runScopeTSK, ff16, math.MaxInt64, ff16, 1)
		encodeColdIdxPendingFinKey(&pendFinKey, math.MaxUint64, ff16, 1)
		encodeColdIdxPendingFinItemKey(&pendFinItemK, ffKey, 1)
		encodeColdIdxCutBindingKey(&cutBindKey, 1)

		cases := []struct {
			name      string
			key       []byte
			wantSplit int
		}{
			{"item", itemKey[:], 17},
			{"group", groupKey[:], 17},
			{"hash", hashKey[:], 17},
			{"ptr", ptrKey[:], 17},
			{"queue", queueKey[:], 17},
			{"readyPtr", readyPtrKey[:], 17},
			{"readyScope", readyScopeK[:], len(readyScopeK)},
			{"run", runKey[:], 17},
			{"singletonLock", lockKey[:], 33},
			{"runItem", runItemKey[:], 17},
			{"runPtr", runPtrKey[:], 17},
			{"runScopeTS", runScopeTSK[:], 17},
			{"pendingFin", pendFinKey[:], len(pendFinKey)},
			{"pendingFinItem", pendFinItemK[:], 17},
			{"cutBinding", cutBindKey[:], len(cutBindKey)},
			{"meta", coldIdxMetaKey, len(coldIdxMetaKey)},
		}

		for _, tc := range cases {
			n := cmp.Split(tc.key)
			require.Equal(t, tc.wantSplit, n, "Split(%s)", tc.name)
			prefix := tc.key[:n]
			require.Equal(t, len(prefix), cmp.Split(prefix), "Split(prefix) idempotence for %s", tc.name)
			succ := cmp.ImmediateSuccessor(nil, prefix)
			require.Equal(t, len(succ), cmp.Split(succ), "ImmediateSuccessor must be a prefix key for %s", tc.name)
			require.Less(t, cmp.Compare(prefix, succ), 0, "ImmediateSuccessor > prefix for %s", tc.name)
			require.Less(t, cmp.Compare(tc.key, succ), 0, "ImmediateSuccessor > full key for %s", tc.name)
		}

		// Verify 0xFF edge byte carry on 33-byte 'l' prefix: ['l', 0xFF...0xFF] -> ['m'].
		require.Equal(t, []byte{coldIdxPrefixSingletonLock + 1}, cmp.ImmediateSuccessor(nil, lockKey[:33]))
		// Verify non-FF carry on 33-byte 'l' prefix.
		var lockMid [coldIdxSingletonLockKeyLen]byte
		encodeColdIdxSingletonLockKey(&lockMid, makeTestScopeID(1), makeTestScopeID(2), 5)
		midSucc := cmp.ImmediateSuccessor(nil, lockMid[:33])
		require.Len(t, midSucc, 33)
		require.Equal(t, byte(3), midSucc[32])
	})

	// 2. ColdCheckpointCutBinding (152 B + EvictedRunDigest) validation, reopen, and
	// full snapshot export/install round-trip across all 3 backends (with all 7 run prefixes).
	t.Run("CutBindingAndSnapshotRoundTripAllBackends", func(t *testing.T) {
		sharedCache := pebble.NewCache(4 << 20)
		defer sharedCache.Unref()

		var cutID [16]byte
		copy(cutID[:], "run-cut-id-00001")
		var digest [16]byte
		copy(digest[:], "evicted-run-dig1")

		validCut := ColdCheckpointCutBinding{
			CutEpoch:                   5,
			CheckpointLSN:              12345,
			EvictedPtrCount:            4,
			EvictedItemCount:           20,
			EvictedWheelCount:          5,
			ShallowFIFOPtrCount:        2,
			ShallowFIFOItemCount:       10,
			CutID:                      cutID,
			EvictedReadyPtrCount:       3,
			EvictedShallowPtrCount:     2,
			EvictedShallowItemCount:    10,
			EvictedRunCount:            3,
			EvictedRunItemCount:        7,
			EvictedRunFOECount:         2,
			EvictedRunUnfinalizedCount: 1,
			EvictedSingletonLockCount:  2,
			EvictedPendingFinCount:     2,
			EvictedRunDigest:           digest,
		}

		// Resident finalizing run with EvictedRunCount == 0 and EvictedPendingFinCount > 0 is valid!
		residentOnlyCut := ColdCheckpointCutBinding{
			CutEpoch:               6,
			CheckpointLSN:          12346,
			EvictedPendingFinCount: 4,
		}

		// Invalid run cut binding counts must be rejected on both RecordCheckpointCut and decode.
		invalidCuts := []ColdCheckpointCutBinding{
			{CutEpoch: 1, EvictedRunCount: -1},
			{CutEpoch: 1, EvictedRunItemCount: -1},
			{CutEpoch: 1, EvictedRunFOECount: -1},
			{CutEpoch: 1, EvictedRunUnfinalizedCount: -1},
			{CutEpoch: 1, EvictedSingletonLockCount: -1},
			{CutEpoch: 1, EvictedPendingFinCount: -1},
			{CutEpoch: 1, EvictedRunCount: 2, EvictedRunFOECount: 3},
			{CutEpoch: 1, EvictedRunCount: 2, EvictedRunFOECount: 1, EvictedRunUnfinalizedCount: 2},
			{CutEpoch: 1, EvictedRunCount: 2, EvictedSingletonLockCount: 3},
			{CutEpoch: 1, EvictedRunCount: 0, EvictedRunItemCount: 1},
			{CutEpoch: 1, EvictedRunCount: 0, EvictedRunDigest: digest},
		}

		scope := makeTestRunScope(1, 2, 3, 800)
		ptr := makeTestPointerKey(1, 2, 3, 800, 1, 1, 1).PointerHash()
		gid := makeTestRunGroupID(4000, 1)
		item := ColdRunItem{ItemIDHash: queue.HashItemID([]byte("snap-item")), PointerHash: ptr}
		run := ColdRunMeta{
			GroupID:         gid,
			Scope:           scope,
			FinalizeOnEmpty: true,
			HasSingleton:    true,
			SingletonKey:    makeTestSingletonKey(55),
			NormalJobs:      1,
			Items:           []ColdRunItem{item},
		}
		fin := ColdPendingFinalize{
			EnqueueLSN: 999,
			GroupID:    makeTestRunGroupID(4100, 2),
			Scope:      scope,
			AtMS:       4150,
		}

		for _, b := range coldIndexBackends(sharedCache) {
			t.Run(b.name, func(t *testing.T) {
				var src ColdIndex
				var srcDir string
				if b.name == "PebbleDisk" {
					srcDir = filepath.Join(t.TempDir(), "snap-src")
					pIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: srcDir})
					require.NoError(t, err)
					src = pIdx
					t.Cleanup(func() { _ = src.Close() })
				} else {
					src = b.open(t)
				}

				for _, bad := range invalidCuts {
					require.ErrorIs(t, src.RecordCheckpointCut(bad), ErrColdIndexInvalidArg)
					var raw [coldIdxCutBindingValLen]byte
					encodeColdIdxCutBindingVal(&raw, bad)
					_, decErr := decodeColdIdxCutBindingVal(bad.CutEpoch, raw[:])
					require.ErrorIs(t, decErr, ErrColdIndexCorrupt)
				}

				require.NoError(t, src.WriteSpillBatch(5, ColdSpillBatch{
					Runs:             []ColdRunMeta{run},
					PendingFinalizes: []ColdPendingFinalize{fin},
				}))
				require.NoError(t, src.RecordCheckpointCut(validCut))
				require.NoError(t, src.RecordCheckpointCut(residentOnlyCut))
				require.NoError(t, src.Flush(ctx))

				// Verify reopen persistence on PebbleDisk.
				if srcDir != "" {
					require.NoError(t, src.Close())
					reopened, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: srcDir})
					require.NoError(t, err)
					src = reopened
				}

				gotCut, ok, err := src.GetCheckpointCut(5)
				require.NoError(t, err)
				require.True(t, ok)
				require.Equal(t, validCut, gotCut)

				gotResCut, ok, err := src.GetCheckpointCut(6)
				require.NoError(t, err)
				require.True(t, ok)
				require.Equal(t, residentOnlyCut, gotResCut)

				// Snapshot export -> WipeForInstall -> CommitSnapshotInstall on destination backend.
				pinID, files, unpin, err := src.PinSnapshotWithHandle()
				require.NoError(t, err)
				dst := b.open(t)
				transferColdIdxSnapshot(t, src, pinID, files, dst)
				unpin()

				dstCut, ok, err := dst.GetCheckpointCut(5)
				require.NoError(t, err)
				require.True(t, ok)
				require.Equal(t, validCut, dstCut)

				dstRun, ok, err := dst.GetColdRun(gid, 5, nil)
				require.NoError(t, err)
				require.True(t, ok)
				require.Equal(t, run.SingletonKey, dstRun.SingletonKey)
				require.Equal(t, run.Items, dstRun.Items)

				dstLock, ok, err := dst.GetColdSingletonLock(scope.L4, run.SingletonKey, 5, nil)
				require.NoError(t, err)
				require.True(t, ok)
				require.Equal(t, gid, dstLock)

				dstItemOwner, ok, err := dst.GetColdRunByItem(item.ItemIDHash, 5, nil)
				require.NoError(t, err)
				require.True(t, ok)
				require.Equal(t, gid, dstItemOwner)

				dstByPtr, _, _, _ := collectAllRunsByPointer(t, dst, ptr, 10, 0, 5, nil)
				require.Len(t, dstByPtr, 1)
				dstByTS, _, _, _ := collectAllRunsByScopeTS(t, dst, scope.L4, false, 0, false, 0, 10, 0, 5, nil)
				require.Len(t, dstByTS, 1)

				dstFinF, ok, err := dst.GetColdPendingFinalize(fin.EnqueueLSN, fin.GroupID, 5, nil)
				require.NoError(t, err)
				require.True(t, ok)
				require.Equal(t, scope, dstFinF.Scope)

				dstFinK, ok, err := dst.GetColdPendingFinalizeByItemKey(queue.FinalizeItemKey(fin.GroupID), 5, nil)
				require.NoError(t, err)
				require.True(t, ok)
				require.Equal(t, dstFinF, dstFinK)
			})
		}
	})

	// 3. Unknown Pebble FormatVersion = 99, unknown MemColdIndex snapshot version 99,
	// and mismatched SnapshotEngineTag rejection.
	t.Run("UnknownVersionAndMismatchedTagGuards", func(t *testing.T) {
		// a) Pebble FormatVersion = 99 -> ErrColdIndexCorrupt.
		dir := filepath.Join(t.TempDir(), "pebble-bad-ver")
		pIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: dir})
		require.NoError(t, err)
		require.NoError(t, pIdx.RecordCommittedEpoch(1))
		require.NoError(t, pIdx.Flush(ctx))
		require.NoError(t, pIdx.Close())

		rawDB, err := pebble.Open(dir, &pebble.Options{Comparer: coldIndexComparer, DisableWAL: true, Logger: quietColdIndexLogger{}})
		require.NoError(t, err)
		var badMeta [coldIdxMetaValLen]byte
		require.NoError(t, rawDB.Set(coldIdxMetaKey, encodeColdIdxMeta(&badMeta, 1, 1, 99, 0), pebble.NoSync))
		require.NoError(t, rawDB.Flush())
		require.NoError(t, rawDB.Close())

		_, err = OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: dir})
		require.ErrorIs(t, err, ErrColdIndexCorrupt)

		// b) MemColdIndex snapshot version = 99 (with valid CRC32C), truncated payload, and trailing bytes -> ErrColdIndexCorrupt.
		memSrc := NewMemColdIndex()
		defer func() { _ = memSrc.Close() }()
		require.NoError(t, memSrc.RecordCommittedEpoch(1))
		pinID, files, unpin, err := memSrc.PinSnapshotWithHandle()
		require.NoError(t, err)
		rawSnap := make([]byte, files[0].Size)
		_, rErr := memSrc.ReadSnapshotChunkForPin(pinID, files[0].Name, 0, rawSnap)
		require.True(t, rErr == nil || rErr == io.EOF)
		unpin()
		require.Equal(t, memColdIndexSnapVersionV1, rawSnap[4])

		rewrapCRC := func(blob []byte) []byte {
			out := bytes.Clone(blob)
			crc := crc32.Checksum(out[:len(out)-4], crc32.MakeTable(crc32.Castagnoli))
			binary.LittleEndian.PutUint32(out[len(out)-4:], crc)
			return out
		}

		// Unknown version 99
		badVerSnap := bytes.Clone(rawSnap)
		badVerSnap[4] = 99
		badVerSnap = rewrapCRC(badVerSnap)
		_, err = decodeMemColdIndexSnapshot(badVerSnap)
		require.ErrorIs(t, err, ErrColdIndexCorrupt)

		// Truncated payload
		_, err = decodeMemColdIndexSnapshot(rawSnap[:len(rawSnap)-10])
		require.ErrorIs(t, err, ErrColdIndexCorrupt)

		// Trailing extra byte before CRC
		trailing := make([]byte, 0, len(rawSnap)+1)
		trailing = append(trailing, rawSnap[:len(rawSnap)-4]...)
		trailing = append(trailing, 0x00)
		trailing = append(trailing, 0, 0, 0, 0)
		trailing = rewrapCRC(trailing)
		_, err = decodeMemColdIndexSnapshot(trailing)
		require.ErrorIs(t, err, ErrColdIndexCorrupt)

		// c) Shard SnapshotEngineTag V1 exact-match acceptance & pre-wipe rejection.
		clk := sim.NewSimClock(time.Unix(1_700_090_000, 0))
		coldStore, err := coldqueue.Open(coldqueue.Options{FS: sim.NewSimFS(sim.NewRand(8801)), Clock: clk, SyncIO: true})
		require.NoError(t, err)
		pIdx2, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: filepath.Join(t.TempDir(), "tag-check")})
		require.NoError(t, err)
		sh, err := OpenShard(ctx, ShardOptions{ShardID: 1, VShard: 1, Cold: coldStore, ColdIndex: pIdx2, Clock: clk})
		require.NoError(t, err)
		defer func() { _ = sh.Close() }()

		require.Equal(t, SnapshotEngineTagColdIndex, sh.SnapshotEngineTag())
		require.True(t, sh.AcceptsSnapshotEngineTag(SnapshotEngineTagColdIndex))
		for _, badTag := range []string{
			"coldqueue-odirect+pebbleidx/v2",
			"coldqueue-odirect+pebbleidx/v99",
			SnapshotEngineTagODirectMemIdx,
			SnapshotEngineTagMemMemIdx,
			coldqueue.SnapshotEngineTagODirect,
			"",
		} {
			require.False(t, sh.AcceptsSnapshotEngineTag(badTag), "shard must reject mismatched tag %q", badTag)
		}
	})
}

func TestColdRunIndex_MVCCFencingAndPendingFinalizePurge(t *testing.T) {
	sharedCache := pebble.NewCache(4 << 20)
	defer sharedCache.Unref()

	scope := makeTestRunScope(1, 2, 3, 910)
	ptr1 := makeTestPointerKey(1, 2, 3, 910, 1, 1, 1).PointerHash()
	ptr2 := makeTestPointerKey(1, 2, 3, 910, 1, 1, 2).PointerHash()

	for _, b := range coldIndexBackends(sharedCache) {
		t.Run(b.name, func(t *testing.T) {
			idx := b.open(t)

			gid1 := makeTestRunGroupID(1000, 1)
			gid2 := makeTestRunGroupID(2000, 2)
			gid3 := makeTestRunGroupID(3000, 3)
			gid4 := makeTestRunGroupID(4000, 4)

			item1A := ColdRunItem{ItemIDHash: queue.HashItemID([]byte("fence-1a")), PointerHash: ptr1}
			item1B := ColdRunItem{ItemIDHash: queue.HashItemID([]byte("fence-1b")), PointerHash: ptr2}
			itemOther := ColdRunItem{ItemIDHash: queue.HashItemID([]byte("fence-other")), PointerHash: ptr1}

			// RetirePendingFinalizes with RunView.MaxValidEpoch == 0 is rejected even on an empty index.
			require.ErrorIs(t, idx.WriteSpillBatch(1, ColdSpillBatch{
				RetirePendingFinalizes: []ColdPendingFinalizeKey{{EnqueueLSN: 500, GroupID: gid1}},
			}), ErrColdIndexInvalidArg)
			require.Equal(t, uint64(0), idx.MaxWrittenEpoch())

			// Seed initial run and pending finalize on empty index (RunView.MaxValidEpoch == 0 permitted when maxWrittenEpoch == 0).
			run1 := ColdRunMeta{
				GroupID:         gid1,
				Scope:           scope,
				FinalizeOnEmpty: true,
				HasSingleton:    true,
				SingletonKey:    makeTestSingletonKey(11),
				NormalJobs:      2,
				Items:           []ColdRunItem{item1A, item1B},
			}
			fin1 := ColdPendingFinalize{
				EnqueueLSN: 500,
				GroupID:    gid2,
				Scope:      scope,
				AtMS:       2100,
			}
			require.NoError(t, idx.WriteSpillBatch(1, ColdSpillBatch{
				Runs:             []ColdRunMeta{run1},
				PendingFinalizes: []ColdPendingFinalize{fin1},
			}))
			require.Equal(t, uint64(1), idx.MaxWrittenEpoch())

			// Once maxWrittenEpoch > 0, RunView.MaxValidEpoch == 0 is rejected for Runs, PendingFinalizes, and RetirePendingFinalizes.
			require.ErrorIs(t, idx.WriteSpillBatch(2, ColdSpillBatch{
				Runs: []ColdRunMeta{{
					GroupID: gid3, Scope: scope, NormalJobs: 1, Items: []ColdRunItem{itemOther},
				}},
			}), ErrColdIndexInvalidArg)
			require.ErrorIs(t, idx.WriteSpillBatch(2, ColdSpillBatch{
				PendingFinalizes: []ColdPendingFinalize{{EnqueueLSN: 700, GroupID: gid3, Scope: scope, AtMS: 3100}},
			}), ErrColdIndexInvalidArg)
			require.ErrorIs(t, idx.WriteSpillBatch(2, ColdSpillBatch{
				RetirePendingFinalizes: []ColdPendingFinalizeKey{{EnqueueLSN: 500, GroupID: gid2}},
			}), ErrColdIndexInvalidArg)
			require.Equal(t, uint64(1), idx.MaxWrittenEpoch())

			// spillEpoch <= RunView.MaxValidEpoch is rejected for both == and <.
			require.ErrorIs(t, idx.WriteSpillBatch(1, ColdSpillBatch{
				RunView: ColdMVCCView{MaxValidEpoch: 1},
				Runs: []ColdRunMeta{{
					GroupID: gid3, Scope: scope, NormalJobs: 1, Items: []ColdRunItem{itemOther},
				}},
			}), ErrColdIndexInvalidArg)
			require.ErrorIs(t, idx.WriteSpillBatch(1, ColdSpillBatch{
				RunView: ColdMVCCView{MaxValidEpoch: 2},
				Runs: []ColdRunMeta{{
					GroupID: gid3, Scope: scope, NormalJobs: 1, Items: []ColdRunItem{itemOther},
				}},
			}), ErrColdIndexInvalidArg)
			require.Equal(t, uint64(1), idx.MaxWrittenEpoch())

			// batch.Runs cannot overwrite an already-live GroupID in RunView.
			require.ErrorIs(t, idx.WriteSpillBatch(2, ColdSpillBatch{
				RunView: ColdMVCCView{MaxValidEpoch: 1},
				Runs: []ColdRunMeta{{
					GroupID:    gid1,
					Scope:      scope,
					NormalJobs: 1,
					Items:      []ColdRunItem{itemOther},
				}},
			}), ErrColdIndexStaleEpoch)
			require.Equal(t, uint64(1), idx.MaxWrittenEpoch())

			// batch.PendingFinalizes cannot write (600, gid2) while (500, gid2) is still live in 'k'.
			require.ErrorIs(t, idx.WriteSpillBatch(2, ColdSpillBatch{
				RunView: ColdMVCCView{MaxValidEpoch: 1},
				PendingFinalizes: []ColdPendingFinalize{{
					EnqueueLSN: 600,
					GroupID:    gid2,
					Scope:      scope,
					AtMS:       2200,
				}},
			}), ErrColdIndexStaleEpoch)
			require.Equal(t, uint64(1), idx.MaxWrittenEpoch())

			// UpdateRuns mutating Scope.L1, Scope.L2, or Scope.L3 (same Scope.L4) must be rejected.
			for _, badScope := range []queue.ScopePath{
				makeTestRunScope(99, 2, 3, 910),
				makeTestRunScope(1, 99, 3, 910),
				makeTestRunScope(1, 2, 99, 910),
			} {
				require.ErrorIs(t, idx.WriteSpillBatch(2, ColdSpillBatch{
					RunView: ColdMVCCView{MaxValidEpoch: 1},
					UpdateRuns: []ColdRunUpdate{{
						ExpectedPriorEpoch: 1,
						New: ColdRunMeta{
							GroupID:         gid1,
							Scope:           badScope,
							FinalizeOnEmpty: true,
							HasSingleton:    true,
							SingletonKey:    run1.SingletonKey,
							NormalJobs:      1,
							Items:           []ColdRunItem{item1A},
						},
					}},
				}), ErrColdIndexInvalidArg)
			}

			// UpdateRuns setting SawEnqueueWhileFinalizing == true on a shrink-only transition out of !old.Finalizing must be rejected.
			require.ErrorIs(t, idx.WriteSpillBatch(2, ColdSpillBatch{
				RunView: ColdMVCCView{MaxValidEpoch: 1},
				UpdateRuns: []ColdRunUpdate{{
					ExpectedPriorEpoch: 1,
					New: ColdRunMeta{
						GroupID:                   gid1,
						Scope:                     scope,
						FinalizeOnEmpty:           true,
						Finalizing:                true,
						SawEnqueueWhileFinalizing: true,
						PendingFinalize:           true,
						PendingFinLSN:             888,
						HasSingleton:              false,
						NormalJobs:                0,
					},
				}},
			}), ErrColdIndexInvalidArg)
			require.Equal(t, uint64(1), idx.MaxWrittenEpoch())

			// DeleteRunKeys EnqueueLSN-scoped derived 'k' purge:
			// F1=(500, gid2) at ep 1 -> retire F1 at ep 2 -> F2=(600, gid2) at ep 3.
			require.NoError(t, idx.WriteSpillBatch(2, ColdSpillBatch{
				RunView:                ColdMVCCView{MaxValidEpoch: 1},
				RetirePendingFinalizes: []ColdPendingFinalizeKey{{EnqueueLSN: 500, GroupID: gid2}},
			}))
			fin2 := ColdPendingFinalize{
				EnqueueLSN: 600,
				GroupID:    gid2,
				Scope:      scope,
				AtMS:       2600,
			}
			require.NoError(t, idx.WriteSpillBatch(3, ColdSpillBatch{
				RunView:          ColdMVCCView{MaxValidEpoch: 2},
				PendingFinalizes: []ColdPendingFinalize{fin2},
			}))

			// Purging retired F1=(500, gid2) up to maxSpillEpoch=3 removes 'f'(500, gid2) and its
			// 'k' versions while leaving live F2=(600, gid2) intact in BOTH 'f' and 'k'.
			require.NoError(t, idx.DeleteRunKeys(3, ColdRunDeleteKeys{
				PendingFinalizes: []ColdPendingFinalizeKey{{EnqueueLSN: 500, GroupID: gid2}},
			}))
			_, ok, err := idx.GetColdPendingFinalize(500, gid2, 1, nil)
			require.NoError(t, err)
			require.False(t, ok, "'f'(500, gid2) must be purged")
			_, ok, err = idx.GetColdPendingFinalizeByItemKey(queue.FinalizeItemKey(gid2), 1, nil)
			require.NoError(t, err)
			require.False(t, ok, "purged F1 'k' version at ep 1 must be removed")

			gotF2, ok, err := idx.GetColdPendingFinalize(600, gid2, 3, nil)
			require.NoError(t, err)
			require.True(t, ok, "live F2 must survive in 'f'")
			require.Equal(t, uint64(600), gotF2.EnqueueLSN)
			require.Equal(t, uint64(3), gotF2.SpillEpoch)

			gotK2, ok, err := idx.GetColdPendingFinalizeByItemKey(queue.FinalizeItemKey(gid2), 3, nil)
			require.NoError(t, err)
			require.True(t, ok, "live F2 must survive in derived 'k'")
			require.Equal(t, gotF2, gotK2)

			// Marker retention when an older un-purged different-LSN live 'k' lies beneath:
			// For gid3: F1=(500, gid3) ep 4 -> retire ep 5 -> F2=(600, gid3) ep 6 -> retire ep 7.
			// Purging ONLY F2=(600, gid3) up to ep 7 must retain the 'k' delete markers above F1
			// so reading 'k' at ep 7 never resurrects un-purged F1=(500, gid3)!
			require.NoError(t, idx.WriteSpillBatch(4, ColdSpillBatch{
				RunView:          ColdMVCCView{MaxValidEpoch: 3},
				PendingFinalizes: []ColdPendingFinalize{{EnqueueLSN: 500, GroupID: gid3, Scope: scope, AtMS: 3400}},
			}))
			require.NoError(t, idx.WriteSpillBatch(5, ColdSpillBatch{
				RunView:                ColdMVCCView{MaxValidEpoch: 4},
				RetirePendingFinalizes: []ColdPendingFinalizeKey{{EnqueueLSN: 500, GroupID: gid3}},
			}))
			require.NoError(t, idx.WriteSpillBatch(6, ColdSpillBatch{
				RunView:          ColdMVCCView{MaxValidEpoch: 5},
				PendingFinalizes: []ColdPendingFinalize{{EnqueueLSN: 600, GroupID: gid3, Scope: scope, AtMS: 3600}},
			}))
			require.NoError(t, idx.WriteSpillBatch(7, ColdSpillBatch{
				RunView:                ColdMVCCView{MaxValidEpoch: 6},
				RetirePendingFinalizes: []ColdPendingFinalizeKey{{EnqueueLSN: 600, GroupID: gid3}},
			}))

			require.NoError(t, idx.DeleteRunKeys(7, ColdRunDeleteKeys{
				PendingFinalizes: []ColdPendingFinalizeKey{{EnqueueLSN: 600, GroupID: gid3}},
			}))
			// 'f'(600, gid3) is purged.
			_, ok, err = idx.GetColdPendingFinalize(600, gid3, 6, nil)
			require.NoError(t, err)
			require.False(t, ok)
			// 'k' at ep 6 and ep 7 MUST stay deleted (never resurrect F1=(500, gid3)!).
			_, ok, err = idx.GetColdPendingFinalizeByItemKey(queue.FinalizeItemKey(gid3), 6, nil)
			require.NoError(t, err)
			require.False(t, ok, "retaining ep 5 marker prevents resurrecting F1 at ep 6")
			_, ok, err = idx.GetColdPendingFinalizeByItemKey(queue.FinalizeItemKey(gid3), 7, nil)
			require.NoError(t, err)
			require.False(t, ok, "retaining delete marker prevents resurrecting F1 at ep 7")
			// Older un-purged F1=(500, gid3) still exists at ep 4.
			gotOldF1, ok, err := idx.GetColdPendingFinalizeByItemKey(queue.FinalizeItemKey(gid3), 4, nil)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, uint64(500), gotOldF1.EnqueueLSN)

			// Multi-LSN purge for the same GroupID in a single DeleteRunKeys call cleans everything.
			require.NoError(t, idx.WriteSpillBatch(8, ColdSpillBatch{
				RunView:          ColdMVCCView{MaxValidEpoch: 7},
				PendingFinalizes: []ColdPendingFinalize{{EnqueueLSN: 500, GroupID: gid4, Scope: scope, AtMS: 4100}},
			}))
			require.NoError(t, idx.WriteSpillBatch(9, ColdSpillBatch{
				RunView:                ColdMVCCView{MaxValidEpoch: 8},
				RetirePendingFinalizes: []ColdPendingFinalizeKey{{EnqueueLSN: 500, GroupID: gid4}},
			}))
			require.NoError(t, idx.WriteSpillBatch(10, ColdSpillBatch{
				RunView:          ColdMVCCView{MaxValidEpoch: 9},
				PendingFinalizes: []ColdPendingFinalize{{EnqueueLSN: 600, GroupID: gid4, Scope: scope, AtMS: 4200}},
			}))
			require.NoError(t, idx.WriteSpillBatch(11, ColdSpillBatch{
				RunView:                ColdMVCCView{MaxValidEpoch: 10},
				RetirePendingFinalizes: []ColdPendingFinalizeKey{{EnqueueLSN: 600, GroupID: gid4}},
			}))
			require.NoError(t, idx.DeleteRunKeys(11, ColdRunDeleteKeys{
				PendingFinalizes: []ColdPendingFinalizeKey{
					{EnqueueLSN: 500, GroupID: gid4},
					{EnqueueLSN: 600, GroupID: gid4},
				},
			}))
			for _, ep := range []uint64{8, 9, 10, 11} {
				_, ok, err = idx.GetColdPendingFinalizeByItemKey(queue.FinalizeItemKey(gid4), ep, nil)
				require.NoError(t, err)
				require.False(t, ok)
			}
		})
	}
}

func TestColdRunIndex_PerPageDifferentialParity(t *testing.T) {
	sharedCache := pebble.NewCache(4 << 20)
	defer sharedCache.Unref()

	scope := makeTestRunScope(1, 2, 3, 920)
	ptr := makeTestPointerKey(1, 2, 3, 920, 1, 1, 1).PointerHash()

	gids := [4][16]byte{
		makeTestRunGroupID(1000, 1),
		makeTestRunGroupID(2000, 2),
		makeTestRunGroupID(3000, 3),
		makeTestRunGroupID(4000, 4),
	}
	items := [4]ColdRunItem{
		{ItemIDHash: queue.HashItemID([]byte("pp-0")), PointerHash: ptr},
		{ItemIDHash: queue.HashItemID([]byte("pp-1")), PointerHash: ptr},
		{ItemIDHash: queue.HashItemID([]byte("pp-2")), PointerHash: ptr},
		{ItemIDHash: queue.HashItemID([]byte("pp-3")), PointerHash: ptr},
	}

	type perPageBundle struct {
		vPages []ColdRunByPointerListResult
		wPages []ColdRunByScopeTSListResult
		tPages []ColdRunListAllResult
		fPages []ColdPendingFinalizeListResult
	}

	configs := []struct {
		name    string
		limit   int
		maxPhys int
	}{
		{"Limit1_MaxPhys1", 1, 1},
		{"Limit10_MaxPhys2", 10, 2},
		{"Limit2_MaxPhys3", 2, 3},
	}

	for _, cfg := range configs {
		t.Run(cfg.name, func(t *testing.T) {
			bundles := make(map[string]perPageBundle, 3)

			for _, b := range coldIndexBackends(sharedCache) {
				idx := b.open(t)

				makeRun := func(i int) ColdRunMeta {
					return ColdRunMeta{
						GroupID:    gids[i],
						Scope:      scope,
						NormalJobs: 1,
						Items:      []ColdRunItem{items[i]},
					}
				}
				makeFin := func(i int, atMS int64) ColdPendingFinalize {
					return ColdPendingFinalize{
						EnqueueLSN: uint64(100 + i),
						GroupID:    gids[i],
						Scope:      scope,
						AtMS:       atMS,
					}
				}

				// Epoch 1: seed all 4 slots live.
				require.NoError(t, idx.WriteSpillBatch(1, ColdSpillBatch{
					Runs:             []ColdRunMeta{makeRun(0), makeRun(1), makeRun(2), makeRun(3)},
					PendingFinalizes: []ColdPendingFinalize{makeFin(0, 1001), makeFin(1, 2001), makeFin(2, 3001), makeFin(3, 4001)},
				}))
				// Epoch 2: retire slots 0, 1, 2 (shadowing ep 1).
				require.NoError(t, idx.WriteSpillBatch(2, ColdSpillBatch{
					RunView: ColdMVCCView{MaxValidEpoch: 1},
					RetireRuns: []ColdRunMeta{
						{GroupID: gids[0], SpillEpoch: 1},
						{GroupID: gids[1], SpillEpoch: 1},
						{GroupID: gids[2], SpillEpoch: 1},
					},
					RetirePendingFinalizes: []ColdPendingFinalizeKey{
						{EnqueueLSN: 100, GroupID: gids[0]},
						{EnqueueLSN: 101, GroupID: gids[1]},
						{EnqueueLSN: 102, GroupID: gids[2]},
					},
				}))
				// Epoch 3: re-write slots 0 and 2 live (each now has 3 physical versions: live@3, del@2, live@1;
				// slot 1 remains deleted with 2 physical versions: del@2, live@1).
				require.NoError(t, idx.WriteSpillBatch(3, ColdSpillBatch{
					RunView:          ColdMVCCView{MaxValidEpoch: 2},
					Runs:             []ColdRunMeta{makeRun(0), makeRun(2)},
					PendingFinalizes: []ColdPendingFinalize{makeFin(0, 1003), makeFin(2, 3003)},
				}))
				// Epochs 4 & 5 (aborted): retire attempts on slots 2 and 3.
				require.NoError(t, idx.WriteSpillBatch(4, ColdSpillBatch{
					RunView: ColdMVCCView{MaxValidEpoch: 3},
					RetireRuns: []ColdRunMeta{
						{GroupID: gids[2], SpillEpoch: 3},
						{GroupID: gids[3], SpillEpoch: 1},
					},
					RetirePendingFinalizes: []ColdPendingFinalizeKey{
						{EnqueueLSN: 102, GroupID: gids[2]},
						{EnqueueLSN: 103, GroupID: gids[3]},
					},
				}))
				require.NoError(t, idx.WriteSpillBatch(5, ColdSpillBatch{
					RunView: ColdMVCCView{MaxValidEpoch: 4, Aborted: []EpochRange{{From: 4, To: 4}}},
					RetireRuns: []ColdRunMeta{
						{GroupID: gids[2], SpillEpoch: 3},
						{GroupID: gids[3], SpillEpoch: 1},
					},
					RetirePendingFinalizes: []ColdPendingFinalizeKey{
						{EnqueueLSN: 102, GroupID: gids[2]},
						{EnqueueLSN: 103, GroupID: gids[3]},
					},
				}))

				aborted := []EpochRange{{From: 4, To: 5}}
				const maxValid = uint64(5)

				var bundle perPageBundle

				// Paginate 'v'
				vOpts := ColdRunByPointerListOptions{PointerHash: ptr, Limit: cfg.limit, MaxPhysicalKeys: cfg.maxPhys}
				var vAll []ColdRunByPointerEntry
				for {
					page, err := idx.ListColdRunsByPointer(vOpts, maxValid, aborted)
					require.NoError(t, err)
					bundle.vPages = append(bundle.vPages, page)
					vAll = append(vAll, page.Entries...)
					if !page.HasMore {
						break
					}
					vOpts.HasCursor = true
					vOpts.AfterGroupID = page.NextAfterGroupID
					vOpts.HasEpochCursor = page.HasNextEpochCursor
					vOpts.BeforeEpoch = page.NextBeforeEpoch
				}
				vUnb, _, _, _ := collectAllRunsByPointer(t, idx, ptr, 100, 0, maxValid, aborted)
				require.Equal(t, vUnb, vAll)

				// Paginate 'w'
				wOpts := ColdRunByScopeTSListOptions{ScopeL4: scope.L4, Limit: cfg.limit, MaxPhysicalKeys: cfg.maxPhys}
				var wAll []ColdRunByScopeTSEntry
				for {
					page, err := idx.ListColdRunsByScopeTS(wOpts, maxValid, aborted)
					require.NoError(t, err)
					bundle.wPages = append(bundle.wPages, page)
					wAll = append(wAll, page.Entries...)
					if !page.HasMore {
						break
					}
					wOpts.HasCursor = true
					wOpts.AfterGroupTS = page.NextAfterGroupTS
					wOpts.AfterGroupID = page.NextAfterGroupID
					wOpts.HasEpochCursor = page.HasNextEpochCursor
					wOpts.BeforeEpoch = page.NextBeforeEpoch
				}
				wUnb, _, _, _ := collectAllRunsByScopeTS(t, idx, scope.L4, false, 0, false, 0, 100, 0, maxValid, aborted)
				require.Equal(t, wUnb, wAll)

				// Paginate 't'
				tOpts := ColdRunListAllOptions{Limit: cfg.limit, MaxPhysicalKeys: cfg.maxPhys}
				var tAll []ColdRunMeta
				for {
					page, err := idx.ListColdRunsAll(tOpts, maxValid, aborted)
					require.NoError(t, err)
					bundle.tPages = append(bundle.tPages, page)
					tAll = append(tAll, page.Runs...)
					if !page.HasMore {
						break
					}
					tOpts.HasCursor = true
					tOpts.AfterGroupID = page.NextAfterGroupID
					tOpts.HasEpochCursor = page.HasNextEpochCursor
					tOpts.BeforeEpoch = page.NextBeforeEpoch
				}
				tUnb, _, _, _ := collectAllRuns(t, idx, 100, 0, maxValid, aborted)
				require.Equal(t, tUnb, tAll)

				// Paginate 'f'
				fOpts := ColdPendingFinalizeListOptions{Limit: cfg.limit, MaxPhysicalKeys: cfg.maxPhys}
				var fAll []ColdPendingFinalize
				for {
					page, err := idx.ListColdPendingFinalizes(fOpts, maxValid, aborted)
					require.NoError(t, err)
					bundle.fPages = append(bundle.fPages, page)
					fAll = append(fAll, page.Entries...)
					if !page.HasMore {
						break
					}
					fOpts.HasCursor = true
					fOpts.AfterEnqueueLSN = page.NextAfterEnqueueLSN
					fOpts.AfterGroupID = page.NextAfterGroupID
					fOpts.HasEpochCursor = page.HasNextEpochCursor
					fOpts.BeforeEpoch = page.NextBeforeEpoch
				}
				fUnb, _, _, _ := collectAllPendingFinalizes(t, idx, 100, 0, maxValid, aborted)
				require.Equal(t, fUnb, fAll)

				bundles[b.name] = bundle
			}

			// Every single page's full result struct must match identically across all 3 backends.
			require.Equal(t, bundles["PebbleDisk"], bundles["PebbleMemFS"])
			require.Equal(t, bundles["PebbleDisk"], bundles["MemColdIndex"])
		})
	}
}

func assertMemOrderedMVCCInvariants[K comparable, V any](t *testing.T, name string, o *memOrderedMVCC[K, V]) {
	t.Helper()
	require.NoError(t, o.verifyInvariants(), "%s: memOrderedMVCC B-tree invariants violated", name)
}

func assertAllMemRunMVCCInvariants(t *testing.T, m *MemColdIndex) {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	assertMemOrderedMVCCInvariants(t, "runs", &m.runs)
	assertMemOrderedMVCCInvariants(t, "singletonLocks", &m.singletonLocks)
	assertMemOrderedMVCCInvariants(t, "runItems", &m.runItems)
	assertMemOrderedMVCCInvariants(t, "runPtrs", &m.runPtrs)
	assertMemOrderedMVCCInvariants(t, "runScopeTS", &m.runScopeTS)
	assertMemOrderedMVCCInvariants(t, "pendingFins", &m.pendingFins)
	assertMemOrderedMVCCInvariants(t, "pendingFinItems", &m.pendingFinItems)
	assertMemOrderedMVCCInvariants(t, "pendingFinScopes", &m.pendingFinScopes)
}

func TestColdRunIndex_BoundaryCasesAndLifecycle(t *testing.T) {
	sharedCache := pebble.NewCache(4 << 20)
	defer sharedCache.Unref()
	ctx := context.Background()

	scope := makeTestRunScope(1, 2, 3, 930)
	ptr := makeTestPointerKey(1, 2, 3, 930, 1, 1, 1).PointerHash()

	gid1 := makeTestRunGroupID(1000, 1)
	gid2 := makeTestRunGroupID(2000, 2)
	gid3 := makeTestRunGroupID(3000, 3)

	item1 := ColdRunItem{ItemIDHash: queue.HashItemID([]byte("bnd-1")), PointerHash: ptr}
	item2 := ColdRunItem{ItemIDHash: queue.HashItemID([]byte("bnd-2")), PointerHash: ptr}
	item3 := ColdRunItem{ItemIDHash: queue.HashItemID([]byte("bnd-3")), PointerHash: ptr}

	type boundaryParity struct {
		beforeEp1V ColdRunByPointerListResult
		beforeEp1W ColdRunByScopeTSListResult
		beforeEp1T ColdRunListAllResult
		beforeEp1F ColdPendingFinalizeListResult
		gtMaxV     ColdRunByPointerListResult
		gtMaxW     ColdRunByScopeTSListResult
		gtMaxT     ColdRunListAllResult
		gtMaxF     ColdPendingFinalizeListResult
		termV      []ColdRunByPointerListResult
		termW      []ColdRunByScopeTSListResult
		termT      []ColdRunListAllResult
		termF      []ColdPendingFinalizeListResult
	}
	parityByBackend := make(map[string]boundaryParity, 3)

	for _, b := range coldIndexBackends(sharedCache) {
		t.Run(b.name, func(t *testing.T) {
			idx := b.open(t)

			// Seed 1 live run + 1 live pending finalize first to test Limit=1 with 0 trailing keys.
			inputItems := []ColdRunItem{item1}
			run1 := ColdRunMeta{
				GroupID:      gid1,
				Scope:        scope,
				HasSingleton: true,
				SingletonKey: makeTestSingletonKey(31),
				NormalJobs:   1,
				Items:        inputItems,
			}
			fin1 := ColdPendingFinalize{EnqueueLSN: 10, GroupID: gid1, Scope: scope, AtMS: 1000}
			require.NoError(t, idx.WriteSpillBatch(1, ColdSpillBatch{
				Runs:             []ColdRunMeta{run1},
				PendingFinalizes: []ColdPendingFinalize{fin1},
			}))

			// Input slice non-aliasing: mutating inputItems after write must not affect stored state.
			inputItems[0].ItemIDHash = queue.HashItemID([]byte("mutated-input"))
			got1, ok, err := idx.GetColdRun(gid1, 1, nil)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, []ColdRunItem{item1}, got1.Items)

			// Output slice non-aliasing on GetColdRun and ListColdRunsAll.
			got1.Items[0].ItemIDHash = queue.HashItemID([]byte("mutated-get"))
			got1Again, ok, err := idx.GetColdRun(gid1, 1, nil)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, []ColdRunItem{item1}, got1Again.Items)

			list1, err := idx.ListColdRunsAll(ColdRunListAllOptions{Limit: 1}, 1, nil)
			require.NoError(t, err)
			require.False(t, list1.HasMore, "Limit=1 on single live run with 0 trailing keys must have HasMore=false")
			require.Len(t, list1.Runs, 1)
			list1.Runs[0].Items[0].ItemIDHash = queue.HashItemID([]byte("mutated-list"))
			got1Again, ok, err = idx.GetColdRun(gid1, 1, nil)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, []ColdRunItem{item1}, got1Again.Items)

			vSingle, err := idx.ListColdRunsByPointer(ColdRunByPointerListOptions{PointerHash: ptr, Limit: 1}, 1, nil)
			require.NoError(t, err)
			require.False(t, vSingle.HasMore)
			require.Len(t, vSingle.Entries, 1)

			wSingle, err := idx.ListColdRunsByScopeTS(ColdRunByScopeTSListOptions{ScopeL4: scope.L4, Limit: 1}, 1, nil)
			require.NoError(t, err)
			require.False(t, wSingle.HasMore)
			require.Len(t, wSingle.Entries, 1)

			fSingle, err := idx.ListColdPendingFinalizes(ColdPendingFinalizeListOptions{Limit: 1}, 1, nil)
			require.NoError(t, err)
			require.False(t, fSingle.HasMore)
			require.Len(t, fSingle.Entries, 1)

			// Add trailing deleted key (gid2) and trailing aborted key (gid3).
			require.NoError(t, idx.WriteSpillBatch(2, ColdSpillBatch{
				RunView: ColdMVCCView{MaxValidEpoch: 1},
				Runs: []ColdRunMeta{{
					GroupID: gid2, Scope: scope, NormalJobs: 1, Items: []ColdRunItem{item2},
				}},
				PendingFinalizes: []ColdPendingFinalize{{EnqueueLSN: 20, GroupID: gid2, Scope: scope, AtMS: 2000}},
			}))
			require.NoError(t, idx.WriteSpillBatch(3, ColdSpillBatch{
				RunView:                ColdMVCCView{MaxValidEpoch: 2},
				RetireRuns:             []ColdRunMeta{{GroupID: gid2, SpillEpoch: 2}},
				RetirePendingFinalizes: []ColdPendingFinalizeKey{{EnqueueLSN: 20, GroupID: gid2}},
			}))
			// Epoch 4 (aborted): gid3 only exists in aborted epoch 4.
			require.NoError(t, idx.WriteSpillBatch(4, ColdSpillBatch{
				RunView: ColdMVCCView{MaxValidEpoch: 3},
				Runs: []ColdRunMeta{{
					GroupID: gid3, Scope: scope, NormalJobs: 1, Items: []ColdRunItem{item3},
				}},
				PendingFinalizes: []ColdPendingFinalize{{EnqueueLSN: 30, GroupID: gid3, Scope: scope, AtMS: 3000}},
			}))

			aborted4 := []EpochRange{{From: 4, To: 4}}
			const maxValid4 = uint64(4)

			// Limit=1 on last live key with trailing deleted + aborted keys must STILL return HasMore=false!
			vTrail, err := idx.ListColdRunsByPointer(ColdRunByPointerListOptions{PointerHash: ptr, Limit: 1}, maxValid4, aborted4)
			require.NoError(t, err)
			require.False(t, vTrail.HasMore)
			require.Len(t, vTrail.Entries, 1)

			wTrail, err := idx.ListColdRunsByScopeTS(ColdRunByScopeTSListOptions{ScopeL4: scope.L4, Limit: 1}, maxValid4, aborted4)
			require.NoError(t, err)
			require.False(t, wTrail.HasMore)
			require.Len(t, wTrail.Entries, 1)

			tTrail, err := idx.ListColdRunsAll(ColdRunListAllOptions{Limit: 1}, maxValid4, aborted4)
			require.NoError(t, err)
			require.False(t, tTrail.HasMore)
			require.Len(t, tTrail.Runs, 1)

			fTrail, err := idx.ListColdPendingFinalizes(ColdPendingFinalizeListOptions{Limit: 1}, maxValid4, aborted4)
			require.NoError(t, err)
			require.False(t, fTrail.HasMore)
			require.Len(t, fTrail.Entries, 1)

			// Time-bound edge cases on ListColdRunsByScopeTS:
			// 1) StartMS > EndMS returns empty, HasMore=false.
			wRev, err := idx.ListColdRunsByScopeTS(ColdRunByScopeTSListOptions{
				ScopeL4: scope.L4, HasStartMS: true, StartMS: 5000, HasEndMS: true, EndMS: 1000, Limit: 10,
			}, maxValid4, aborted4)
			require.NoError(t, err)
			require.Empty(t, wRev.Entries)
			require.False(t, wRev.HasMore)

			// 2) math.MinInt64..math.MaxInt64 includes gid1; math.MinInt64..-1 is empty.
			wMinMax, err := idx.ListColdRunsByScopeTS(ColdRunByScopeTSListOptions{
				ScopeL4: scope.L4, HasStartMS: true, StartMS: math.MinInt64, HasEndMS: true, EndMS: math.MaxInt64, Limit: 10,
			}, maxValid4, aborted4)
			require.NoError(t, err)
			require.Len(t, wMinMax.Entries, 1)
			require.Equal(t, gid1, wMinMax.Entries[0].GroupID)

			wNeg, err := idx.ListColdRunsByScopeTS(ColdRunByScopeTSListOptions{
				ScopeL4: scope.L4, HasStartMS: true, StartMS: math.MinInt64, HasEndMS: true, EndMS: -1, Limit: 10,
			}, maxValid4, aborted4)
			require.NoError(t, err)
			require.Empty(t, wNeg.Entries)

			// 3) AfterGroupTS < StartMS with HasCursor=true starts cleanly at StartMS.
			wBeforeStart, err := idx.ListColdRunsByScopeTS(ColdRunByScopeTSListOptions{
				ScopeL4: scope.L4, HasStartMS: true, StartMS: 1000, HasCursor: true, AfterGroupTS: 500, AfterGroupID: gid1, Limit: 10,
			}, maxValid4, aborted4)
			require.NoError(t, err)
			require.Len(t, wBeforeStart.Entries, 1)
			require.Equal(t, gid1, wBeforeStart.Entries[0].GroupID)

			// BeforeEpoch == 0 with HasCursor=true, HasEpochCursor=true -> ErrColdIndexInvalidArg on all 4 APIs.
			_, err = idx.ListColdRunsByPointer(ColdRunByPointerListOptions{PointerHash: ptr, HasCursor: true, AfterGroupID: gid1, HasEpochCursor: true, BeforeEpoch: 0, Limit: 10}, maxValid4, aborted4)
			require.ErrorIs(t, err, ErrColdIndexInvalidArg)
			_, err = idx.ListColdRunsByScopeTS(ColdRunByScopeTSListOptions{ScopeL4: scope.L4, HasCursor: true, AfterGroupTS: 1000, AfterGroupID: gid1, HasEpochCursor: true, BeforeEpoch: 0, Limit: 10}, maxValid4, aborted4)
			require.ErrorIs(t, err, ErrColdIndexInvalidArg)
			_, err = idx.ListColdRunsAll(ColdRunListAllOptions{HasCursor: true, AfterGroupID: gid1, HasEpochCursor: true, BeforeEpoch: 0, Limit: 10}, maxValid4, aborted4)
			require.ErrorIs(t, err, ErrColdIndexInvalidArg)
			_, err = idx.ListColdPendingFinalizes(ColdPendingFinalizeListOptions{HasCursor: true, AfterEnqueueLSN: 10, AfterGroupID: gid1, HasEpochCursor: true, BeforeEpoch: 0, Limit: 10}, maxValid4, aborted4)
			require.ErrorIs(t, err, ErrColdIndexInvalidArg)

			// BeforeEpoch == 1 advances strictly past the cursor slot across all 4 APIs.
			var bp boundaryParity
			bp.beforeEp1V, err = idx.ListColdRunsByPointer(ColdRunByPointerListOptions{PointerHash: ptr, HasCursor: true, AfterGroupID: gid1, HasEpochCursor: true, BeforeEpoch: 1, Limit: 10}, 2, nil)
			require.NoError(t, err)
			require.Len(t, bp.beforeEp1V.Entries, 1)
			require.Equal(t, gid2, bp.beforeEp1V.Entries[0].GroupID)

			bp.beforeEp1W, err = idx.ListColdRunsByScopeTS(ColdRunByScopeTSListOptions{ScopeL4: scope.L4, HasCursor: true, AfterGroupTS: 1000, AfterGroupID: gid1, HasEpochCursor: true, BeforeEpoch: 1, Limit: 10}, 2, nil)
			require.NoError(t, err)
			require.Len(t, bp.beforeEp1W.Entries, 1)
			require.Equal(t, gid2, bp.beforeEp1W.Entries[0].GroupID)

			bp.beforeEp1T, err = idx.ListColdRunsAll(ColdRunListAllOptions{HasCursor: true, AfterGroupID: gid1, HasEpochCursor: true, BeforeEpoch: 1, Limit: 10}, 2, nil)
			require.NoError(t, err)
			require.Len(t, bp.beforeEp1T.Runs, 1)
			require.Equal(t, gid2, bp.beforeEp1T.Runs[0].GroupID)

			bp.beforeEp1F, err = idx.ListColdPendingFinalizes(ColdPendingFinalizeListOptions{HasCursor: true, AfterEnqueueLSN: 10, AfterGroupID: gid1, HasEpochCursor: true, BeforeEpoch: 1, Limit: 10}, 2, nil)
			require.NoError(t, err)
			require.Len(t, bp.beforeEp1F.Entries, 1)
			require.Equal(t, gid2, bp.beforeEp1F.Entries[0].GroupID)

			// BeforeEpoch > maxValidEpoch resolves cleanly across all 4 APIs.
			bp.gtMaxV, err = idx.ListColdRunsByPointer(ColdRunByPointerListOptions{PointerHash: ptr, HasCursor: true, AfterGroupID: gid1, HasEpochCursor: true, BeforeEpoch: 100, Limit: 10}, 2, nil)
			require.NoError(t, err)
			require.Len(t, bp.gtMaxV.Entries, 2)

			bp.gtMaxW, err = idx.ListColdRunsByScopeTS(ColdRunByScopeTSListOptions{ScopeL4: scope.L4, HasCursor: true, AfterGroupTS: 1000, AfterGroupID: gid1, HasEpochCursor: true, BeforeEpoch: 100, Limit: 10}, 2, nil)
			require.NoError(t, err)
			require.Len(t, bp.gtMaxW.Entries, 2)

			bp.gtMaxT, err = idx.ListColdRunsAll(ColdRunListAllOptions{HasCursor: true, AfterGroupID: gid1, HasEpochCursor: true, BeforeEpoch: 100, Limit: 10}, 2, nil)
			require.NoError(t, err)
			require.Len(t, bp.gtMaxT.Runs, 2)

			bp.gtMaxF, err = idx.ListColdPendingFinalizes(ColdPendingFinalizeListOptions{HasCursor: true, AfterEnqueueLSN: 10, AfterGroupID: gid1, HasEpochCursor: true, BeforeEpoch: 100, Limit: 10}, 2, nil)
			require.NoError(t, err)
			require.Len(t, bp.gtMaxF.Entries, 2)

			// Terminal deleted (gid2) + aborted (gid3) keys with MaxPhysicalKeys == 1 starting after gid1.
			{
				opts := ColdRunByPointerListOptions{PointerHash: ptr, HasCursor: true, AfterGroupID: gid1, Limit: 10, MaxPhysicalKeys: 1}
				for {
					p, pErr := idx.ListColdRunsByPointer(opts, maxValid4, aborted4)
					require.NoError(t, pErr)
					require.Empty(t, p.Entries)
					bp.termV = append(bp.termV, p)
					if !p.HasMore {
						break
					}
					opts.AfterGroupID = p.NextAfterGroupID
					opts.HasEpochCursor = p.HasNextEpochCursor
					opts.BeforeEpoch = p.NextBeforeEpoch
				}
			}
			{
				opts := ColdRunByScopeTSListOptions{ScopeL4: scope.L4, HasCursor: true, AfterGroupTS: 1000, AfterGroupID: gid1, Limit: 10, MaxPhysicalKeys: 1}
				for {
					p, pErr := idx.ListColdRunsByScopeTS(opts, maxValid4, aborted4)
					require.NoError(t, pErr)
					require.Empty(t, p.Entries)
					bp.termW = append(bp.termW, p)
					if !p.HasMore {
						break
					}
					opts.AfterGroupTS = p.NextAfterGroupTS
					opts.AfterGroupID = p.NextAfterGroupID
					opts.HasEpochCursor = p.HasNextEpochCursor
					opts.BeforeEpoch = p.NextBeforeEpoch
				}
			}
			{
				opts := ColdRunListAllOptions{HasCursor: true, AfterGroupID: gid1, Limit: 10, MaxPhysicalKeys: 1}
				for {
					p, pErr := idx.ListColdRunsAll(opts, maxValid4, aborted4)
					require.NoError(t, pErr)
					require.Empty(t, p.Runs)
					bp.termT = append(bp.termT, p)
					if !p.HasMore {
						break
					}
					opts.AfterGroupID = p.NextAfterGroupID
					opts.HasEpochCursor = p.HasNextEpochCursor
					opts.BeforeEpoch = p.NextBeforeEpoch
				}
			}
			{
				opts := ColdPendingFinalizeListOptions{HasCursor: true, AfterEnqueueLSN: 10, AfterGroupID: gid1, Limit: 10, MaxPhysicalKeys: 1}
				for {
					p, pErr := idx.ListColdPendingFinalizes(opts, maxValid4, aborted4)
					require.NoError(t, pErr)
					require.Empty(t, p.Entries)
					bp.termF = append(bp.termF, p)
					if !p.HasMore {
						break
					}
					opts.AfterEnqueueLSN = p.NextAfterEnqueueLSN
					opts.AfterGroupID = p.NextAfterGroupID
					opts.HasEpochCursor = p.HasNextEpochCursor
					opts.BeforeEpoch = p.NextBeforeEpoch
				}
			}
			parityByBackend[b.name] = bp

			// maxValidEpoch == 0 returns empty/not-found across all 9 read/list methods.
			_, ok, err = idx.GetColdRun(gid1, 0, nil)
			require.NoError(t, err)
			require.False(t, ok)
			_, ok, err = idx.GetColdSingletonLock(scope.L4, run1.SingletonKey, 0, nil)
			require.NoError(t, err)
			require.False(t, ok)
			_, ok, err = idx.GetColdRunByItem(item1.ItemIDHash, 0, nil)
			require.NoError(t, err)
			require.False(t, ok)
			_, ok, err = idx.GetColdPendingFinalize(10, gid1, 0, nil)
			require.NoError(t, err)
			require.False(t, ok)
			_, ok, err = idx.GetColdPendingFinalizeByItemKey(queue.FinalizeItemKey(gid1), 0, nil)
			require.NoError(t, err)
			require.False(t, ok)
			v0, err := idx.ListColdRunsByPointer(ColdRunByPointerListOptions{PointerHash: ptr, Limit: 10}, 0, nil)
			require.NoError(t, err)
			require.Empty(t, v0.Entries)
			w0, err := idx.ListColdRunsByScopeTS(ColdRunByScopeTSListOptions{ScopeL4: scope.L4, Limit: 10}, 0, nil)
			require.NoError(t, err)
			require.Empty(t, w0.Entries)
			t0, err := idx.ListColdRunsAll(ColdRunListAllOptions{Limit: 10}, 0, nil)
			require.NoError(t, err)
			require.Empty(t, t0.Runs)
			f0, err := idx.ListColdPendingFinalizes(ColdPendingFinalizeListOptions{Limit: 10}, 0, nil)
			require.NoError(t, err)
			require.Empty(t, f0.Entries)

			// WipeForInstall clears all stale 't'..'k' state when installing an empty snapshot.
			emptySrc := b.open(t)
			pinID, snapFiles, unpin, err := emptySrc.PinSnapshotWithHandle()
			require.NoError(t, err)
			transferColdIdxSnapshot(t, emptySrc, pinID, snapFiles, idx)
			unpin()

			_, ok, err = idx.GetColdRun(gid1, 10, nil)
			require.NoError(t, err)
			require.False(t, ok)
			_, ok, err = idx.GetColdSingletonLock(scope.L4, run1.SingletonKey, 10, nil)
			require.NoError(t, err)
			require.False(t, ok)
			_, ok, err = idx.GetColdRunByItem(item1.ItemIDHash, 10, nil)
			require.NoError(t, err)
			require.False(t, ok)
			_, ok, err = idx.GetColdPendingFinalize(10, gid1, 10, nil)
			require.NoError(t, err)
			require.False(t, ok)
			_, ok, err = idx.GetColdPendingFinalizeByItemKey(queue.FinalizeItemKey(gid1), 10, nil)
			require.NoError(t, err)
			require.False(t, ok)
			vEmpty, err := idx.ListColdRunsByPointer(ColdRunByPointerListOptions{PointerHash: ptr, Limit: 10}, 10, nil)
			require.NoError(t, err)
			require.Empty(t, vEmpty.Entries)
			wEmpty, err := idx.ListColdRunsByScopeTS(ColdRunByScopeTSListOptions{ScopeL4: scope.L4, Limit: 10}, 10, nil)
			require.NoError(t, err)
			require.Empty(t, wEmpty.Entries)
			tEmpty, err := idx.ListColdRunsAll(ColdRunListAllOptions{Limit: 10}, 10, nil)
			require.NoError(t, err)
			require.Empty(t, tEmpty.Runs)
			fEmpty, err := idx.ListColdPendingFinalizes(ColdPendingFinalizeListOptions{Limit: 10}, 10, nil)
			require.NoError(t, err)
			require.Empty(t, fEmpty.Entries)

			// Close() returns ErrColdIndexClosed across all 10 run/pending-finalize methods.
			require.NoError(t, idx.Close())
			require.ErrorIs(t, idx.DeleteRunKeys(1, ColdRunDeleteKeys{Runs: [][16]byte{gid1}}), ErrColdIndexClosed)
			_, _, err = idx.GetColdRun(gid1, 1, nil)
			require.ErrorIs(t, err, ErrColdIndexClosed)
			_, _, err = idx.GetColdSingletonLock(scope.L4, run1.SingletonKey, 1, nil)
			require.ErrorIs(t, err, ErrColdIndexClosed)
			_, _, err = idx.GetColdRunByItem(item1.ItemIDHash, 1, nil)
			require.ErrorIs(t, err, ErrColdIndexClosed)
			_, _, err = idx.GetColdPendingFinalize(10, gid1, 1, nil)
			require.ErrorIs(t, err, ErrColdIndexClosed)
			_, _, err = idx.GetColdPendingFinalizeByItemKey(queue.FinalizeItemKey(gid1), 1, nil)
			require.ErrorIs(t, err, ErrColdIndexClosed)
			_, err = idx.ListColdRunsByPointer(ColdRunByPointerListOptions{PointerHash: ptr, Limit: 10}, 1, nil)
			require.ErrorIs(t, err, ErrColdIndexClosed)
			_, err = idx.ListColdRunsByScopeTS(ColdRunByScopeTSListOptions{ScopeL4: scope.L4, Limit: 10}, 1, nil)
			require.ErrorIs(t, err, ErrColdIndexClosed)
			_, err = idx.ListColdRunsAll(ColdRunListAllOptions{Limit: 10}, 1, nil)
			require.ErrorIs(t, err, ErrColdIndexClosed)
			_, err = idx.ListColdPendingFinalizes(ColdPendingFinalizeListOptions{Limit: 10}, 1, nil)
			require.ErrorIs(t, err, ErrColdIndexClosed)
		})
	}

	require.Equal(t, parityByBackend["PebbleDisk"], parityByBackend["PebbleMemFS"])
	require.Equal(t, parityByBackend["PebbleDisk"], parityByBackend["MemColdIndex"])

	// Quarantine clears 't'..'k' on MemColdIndex (in-place) and PebbleColdIndex (on reopen).
	t.Run("QuarantineClearsRunPrefixes", func(t *testing.T) {
		seedRun := ColdRunMeta{
			GroupID:      gid1,
			Scope:        scope,
			HasSingleton: true,
			SingletonKey: makeTestSingletonKey(44),
			NormalJobs:   1,
			Items:        []ColdRunItem{item1},
		}
		seedFin := ColdPendingFinalize{EnqueueLSN: 55, GroupID: gid1, Scope: scope, AtMS: 1000}

		assertRunStateCleared := func(t *testing.T, idx ColdIndex) {
			t.Helper()
			require.Equal(t, uint64(0), idx.MaxWrittenEpoch())
			_, ok, err := idx.GetColdRun(gid1, 10, nil)
			require.NoError(t, err)
			require.False(t, ok)
			_, ok, err = idx.GetColdSingletonLock(scope.L4, seedRun.SingletonKey, 10, nil)
			require.NoError(t, err)
			require.False(t, ok)
			_, ok, err = idx.GetColdRunByItem(item1.ItemIDHash, 10, nil)
			require.NoError(t, err)
			require.False(t, ok)
			_, ok, err = idx.GetColdPendingFinalize(55, gid1, 10, nil)
			require.NoError(t, err)
			require.False(t, ok)
			_, ok, err = idx.GetColdPendingFinalizeByItemKey(queue.FinalizeItemKey(gid1), 10, nil)
			require.NoError(t, err)
			require.False(t, ok)
			vRes, err := idx.ListColdRunsByPointer(ColdRunByPointerListOptions{PointerHash: ptr, Limit: 10}, 10, nil)
			require.NoError(t, err)
			require.Empty(t, vRes.Entries)
			wRes, err := idx.ListColdRunsByScopeTS(ColdRunByScopeTSListOptions{ScopeL4: scope.L4, Limit: 10}, 10, nil)
			require.NoError(t, err)
			require.Empty(t, wRes.Entries)
			tRes, err := idx.ListColdRunsAll(ColdRunListAllOptions{Limit: 10}, 10, nil)
			require.NoError(t, err)
			require.Empty(t, tRes.Runs)
			fRes, err := idx.ListColdPendingFinalizes(ColdPendingFinalizeListOptions{Limit: 10}, 10, nil)
			require.NoError(t, err)
			require.Empty(t, fRes.Entries)
		}

		// MemColdIndex
		mIdx := NewMemColdIndex()
		defer func() { _ = mIdx.Close() }()
		require.NoError(t, mIdx.WriteSpillBatch(1, ColdSpillBatch{
			Runs:             []ColdRunMeta{seedRun},
			PendingFinalizes: []ColdPendingFinalize{seedFin},
		}))
		require.NoError(t, mIdx.Quarantine(1, time.Now(), slog.LevelInfo))
		assertRunStateCleared(t, mIdx)
		assertAllMemRunMVCCInvariants(t, mIdx)

		// PebbleColdIndex (MemFS + Disk)
		for _, tc := range []struct {
			name string
			dir  string
			fs   vfs.FS
		}{
			{"PebbleDisk", filepath.Join(t.TempDir(), "quar-run"), nil},
			{"PebbleMemFS", "/quar-run-memfs", vfs.NewMem()},
		} {
			t.Run(tc.name, func(t *testing.T) {
				pIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: tc.dir, FS: tc.fs})
				require.NoError(t, err)
				require.NoError(t, pIdx.WriteSpillBatch(1, ColdSpillBatch{
					Runs:             []ColdRunMeta{seedRun},
					PendingFinalizes: []ColdPendingFinalize{seedFin},
				}))
				require.NoError(t, pIdx.Flush(ctx))
				require.NoError(t, pIdx.Quarantine(1, time.Now(), slog.LevelInfo))
				require.NoError(t, pIdx.Close())

				reopened, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: tc.dir, FS: tc.fs})
				require.NoError(t, err)
				defer func() { _ = reopened.Close() }()
				assertRunStateCleared(t, reopened)
			})
		}
	})

	// White-box memOrderedMVCC invariant check across mixed writes, updates, retirements,
	// DeleteRunKeys, and bounded ScrubStep.
	t.Run("MemOrderedMVCCInvariantsAfterMixedOps", func(t *testing.T) {
		m := NewMemColdIndex()
		defer func() { _ = m.Close() }()

		item1B := ColdRunItem{ItemIDHash: queue.HashItemID([]byte("inv-1b")), PointerHash: ptr}
		lock1 := makeTestSingletonKey(61)
		lock2 := makeTestSingletonKey(62)

		require.NoError(t, m.WriteSpillBatch(1, ColdSpillBatch{
			Runs: []ColdRunMeta{
				{GroupID: gid1, Scope: scope, FinalizeOnEmpty: true, HasSingleton: true, SingletonKey: lock1, NormalJobs: 2, Items: []ColdRunItem{item1, item1B}},
				{GroupID: gid2, Scope: scope, HasSingleton: true, SingletonKey: lock2, NormalJobs: 1, Items: []ColdRunItem{item2}},
			},
			PendingFinalizes: []ColdPendingFinalize{
				{EnqueueLSN: 100, GroupID: gid3, Scope: scope, AtMS: 3000},
			},
		}))
		assertAllMemRunMVCCInvariants(t, m)

		// Shrink-update gid1 and retire gid2 + gid3 pending finalize.
		require.NoError(t, m.WriteSpillBatch(2, ColdSpillBatch{
			RunView: ColdMVCCView{MaxValidEpoch: 1},
			UpdateRuns: []ColdRunUpdate{{
				ExpectedPriorEpoch: 1,
				New: ColdRunMeta{
					GroupID: gid1, Scope: scope, FinalizeOnEmpty: true, HasSingleton: true, SingletonKey: lock1,
					NormalJobs: 1, Items: []ColdRunItem{item1},
				},
			}},
			RetireRuns:             []ColdRunMeta{{GroupID: gid2, SpillEpoch: 1}},
			RetirePendingFinalizes: []ColdPendingFinalizeKey{{EnqueueLSN: 100, GroupID: gid3}},
		}))
		assertAllMemRunMVCCInvariants(t, m)

		// Re-write gid3 pending finalize at ep 3, then physically delete gid2 and gid3 LSN 100.
		require.NoError(t, m.WriteSpillBatch(3, ColdSpillBatch{
			RunView:          ColdMVCCView{MaxValidEpoch: 2},
			PendingFinalizes: []ColdPendingFinalize{{EnqueueLSN: 200, GroupID: gid3, Scope: scope, AtMS: 3100}},
		}))
		assertAllMemRunMVCCInvariants(t, m)

		require.NoError(t, m.DeleteRunKeys(3, ColdRunDeleteKeys{
			Runs:             [][16]byte{gid2},
			SingletonLocks:   []ColdSingletonLockDeleteKey{{ScopeL4: scope.L4, KeyHash: lock2, GroupID: gid2}},
			Items:            []ColdRunItemDeleteKey{{ItemIDHash: item2.ItemIDHash, GroupID: gid2}},
			Ptrs:             []ColdRunPtrKey{{PointerHash: ptr, GroupID: gid2}},
			ScopeTS:          []ColdRunScopeTSKey{{ScopeL4: scope.L4, GroupTS: 2000, GroupID: gid2}},
			PendingFinalizes: []ColdPendingFinalizeKey{{EnqueueLSN: 100, GroupID: gid3}},
		}))
		assertAllMemRunMVCCInvariants(t, m)

		// Bounded ScrubStep with maxKeys=1 down to completion, verifying invariants after every step.
		var cur ColdIndexScrubCursor
		for {
			st, err := m.ScrubStepWithPtrMeta(ctx, &cur, 1, 3, nil, nil)
			require.NoError(t, err)
			assertAllMemRunMVCCInvariants(t, m)
			if st.Done {
				break
			}
		}

		// Corrupt scrub cursor prefix/length must be rejected cleanly with ErrColdIndexCorrupt.
		badCur := ColdIndexScrubCursor{Phase: coldIdxScrubPhaseRun, NextKey: []byte{'x', 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}}
		_, err := m.ScrubStepWithPtrMeta(ctx, &badCur, 10, 3, nil, nil)
		require.ErrorIs(t, err, ErrColdIndexCorrupt)
		badLenCur := ColdIndexScrubCursor{Phase: coldIdxScrubPhaseRun, NextKey: make([]byte, 20)}
		badLenCur.NextKey[0] = coldIdxPrefixRun
		_, err = m.ScrubStepWithPtrMeta(ctx, &badLenCur, 10, 3, nil, nil)
		require.ErrorIs(t, err, ErrColdIndexCorrupt)
	})
}

func TestColdRunIndex_InterveningVersionFencing(t *testing.T) {
	sharedCache := pebble.NewCache(4 << 20)
	defer sharedCache.Unref()

	scope := makeTestRunScope(1, 2, 3, 940)
	ptr1 := makeTestPointerKey(1, 2, 3, 940, 1, 1, 1).PointerHash()
	ptr2 := makeTestPointerKey(1, 2, 3, 940, 1, 1, 2).PointerHash()

	for _, b := range coldIndexBackends(sharedCache) {
		t.Run(b.name, func(t *testing.T) {
			idx := b.open(t)

			gidA := makeTestRunGroupID(1000, 1)
			gidB := makeTestRunGroupID(2000, 2)
			gidFin := makeTestRunGroupID(3000, 3)

			sharedLock := makeTestSingletonKey(77)
			itemShared := ColdRunItem{ItemIDHash: queue.HashItemID([]byte("intervene-shared")), PointerHash: ptr1}
			itemExtraA := ColdRunItem{ItemIDHash: queue.HashItemID([]byte("intervene-extra-a")), PointerHash: ptr2}

			runA := ColdRunMeta{
				GroupID:      gidA,
				Scope:        scope,
				HasSingleton: true,
				SingletonKey: sharedLock,
				NormalJobs:   2,
				Items:        []ColdRunItem{itemShared, itemExtraA},
			}
			runB := ColdRunMeta{
				GroupID:      gidB,
				Scope:        scope,
				HasSingleton: true,
				SingletonKey: sharedLock,
				NormalJobs:   1,
				Items:        []ColdRunItem{itemShared},
			}

			// Epoch 1: Run A owns lock L and items U_shared, U_extra.
			require.NoError(t, idx.WriteSpillBatch(1, ColdSpillBatch{
				Runs: []ColdRunMeta{runA},
			}))

			// Epoch 2: Run A retires cleanly.
			require.NoError(t, idx.WriteSpillBatch(2, ColdSpillBatch{
				RunView:    ColdMVCCView{MaxValidEpoch: 1},
				RetireRuns: []ColdRunMeta{{GroupID: gidA, SpillEpoch: 1}},
			}))

			// Epoch 3: Run B acquires lock L and item U_shared.
			require.NoError(t, idx.WriteSpillBatch(3, ColdSpillBatch{
				RunView: ColdMVCCView{MaxValidEpoch: 2},
				Runs:    []ColdRunMeta{runB},
			}))

			// Epoch 4: Retrying Run A's retirement with stale RunView.MaxValidEpoch=1
			// MUST fail with ErrColdIndexStaleEpoch and leave Run B's lock & item live.
			require.ErrorIs(t, idx.WriteSpillBatch(4, ColdSpillBatch{
				RunView:    ColdMVCCView{MaxValidEpoch: 1},
				RetireRuns: []ColdRunMeta{{GroupID: gidA, SpillEpoch: 1}},
			}), ErrColdIndexStaleEpoch)
			require.Equal(t, uint64(3), idx.MaxWrittenEpoch())

			// Epoch 4: Retrying shrink UpdateRuns on Run A with stale RunView.MaxValidEpoch=1
			// MUST also fail with ErrColdIndexStaleEpoch and zero mutations.
			require.ErrorIs(t, idx.WriteSpillBatch(4, ColdSpillBatch{
				RunView: ColdMVCCView{MaxValidEpoch: 1},
				UpdateRuns: []ColdRunUpdate{{
					ExpectedPriorEpoch: 1,
					New: ColdRunMeta{
						GroupID:      gidA,
						Scope:        scope,
						HasSingleton: true,
						SingletonKey: sharedLock,
						NormalJobs:   1,
						Items:        []ColdRunItem{itemExtraA},
					},
				}},
			}), ErrColdIndexStaleEpoch)
			require.Equal(t, uint64(3), idx.MaxWrittenEpoch())

			// Run B's run, lock L, and item U_shared MUST remain intact at ep 3 and ep 4.
			for _, viewEp := range []uint64{3, 4} {
				gotB, ok, err := idx.GetColdRun(gidB, viewEp, nil)
				require.NoError(t, err)
				require.True(t, ok)
				require.Equal(t, uint64(3), gotB.SpillEpoch)

				lockOwner, ok, err := idx.GetColdSingletonLock(scope.L4, sharedLock, viewEp, nil)
				require.NoError(t, err)
				require.True(t, ok)
				require.Equal(t, gidB, lockOwner)

				itemOwner, ok, err := idx.GetColdRunByItem(itemShared.ItemIDHash, viewEp, nil)
				require.NoError(t, err)
				require.True(t, ok)
				require.Equal(t, gidB, itemOwner)
			}

			// Intervening retirement on 'f'/'k' blocks stale eviction of a Finalizing run
			// referencing that 'k' record, as well as stale RetirePendingFinalizes retries.
			fin := ColdPendingFinalize{EnqueueLSN: 901, GroupID: gidFin, Scope: scope, AtMS: 3100}
			require.NoError(t, idx.WriteSpillBatch(5, ColdSpillBatch{
				RunView:          ColdMVCCView{MaxValidEpoch: 3},
				PendingFinalizes: []ColdPendingFinalize{fin},
			}))
			require.NoError(t, idx.WriteSpillBatch(6, ColdSpillBatch{
				RunView:                ColdMVCCView{MaxValidEpoch: 5},
				RetirePendingFinalizes: []ColdPendingFinalizeKey{{EnqueueLSN: fin.EnqueueLSN, GroupID: gidFin}},
			}))
			require.ErrorIs(t, idx.WriteSpillBatch(7, ColdSpillBatch{
				RunView: ColdMVCCView{MaxValidEpoch: 5},
				Runs: []ColdRunMeta{{
					GroupID:         gidFin,
					Scope:           scope,
					FinalizeOnEmpty: true,
					Finalizing:      true,
					PendingFinalize: true,
					PendingFinLSN:   fin.EnqueueLSN,
					NormalJobs:      0,
				}},
			}), ErrColdIndexStaleEpoch)
			require.ErrorIs(t, idx.WriteSpillBatch(7, ColdSpillBatch{
				RunView:                ColdMVCCView{MaxValidEpoch: 5},
				RetirePendingFinalizes: []ColdPendingFinalizeKey{{EnqueueLSN: fin.EnqueueLSN, GroupID: gidFin}},
			}), ErrColdIndexStaleEpoch)
			require.Equal(t, uint64(6), idx.MaxWrittenEpoch())

			// Disjoint chunks sharing baseView=9 at spillEpoch=10, followed by abort replay
			// at spillEpoch=11 with Aborted=[10..10], continue to pass cleanly.
			gidC1 := makeTestRunGroupID(4000, 11)
			gidC2 := makeTestRunGroupID(4100, 12)
			itemC1 := ColdRunItem{ItemIDHash: queue.HashItemID([]byte("intervene-c1")), PointerHash: ptr1}
			itemC2 := ColdRunItem{ItemIDHash: queue.HashItemID([]byte("intervene-c2")), PointerHash: ptr2}
			require.NoError(t, idx.WriteSpillBatch(9, ColdSpillBatch{
				RunView: ColdMVCCView{MaxValidEpoch: 6},
				Runs: []ColdRunMeta{
					{GroupID: gidC1, Scope: scope, NormalJobs: 1, Items: []ColdRunItem{itemC1}},
					{GroupID: gidC2, Scope: scope, NormalJobs: 1, Items: []ColdRunItem{itemC2}},
				},
			}))
			// Chunk 1 and Chunk 2 share baseView=9 at spillEpoch=10 (O(1) short-circuit).
			require.NoError(t, idx.WriteSpillBatch(10, ColdSpillBatch{
				RunView:    ColdMVCCView{MaxValidEpoch: 9},
				RetireRuns: []ColdRunMeta{{GroupID: gidC1, SpillEpoch: 9}},
			}))
			require.NoError(t, idx.WriteSpillBatch(10, ColdSpillBatch{
				RunView:    ColdMVCCView{MaxValidEpoch: 9},
				RetireRuns: []ColdRunMeta{{GroupID: gidC2, SpillEpoch: 9}},
			}))
			// Crash/abort replay at spillEpoch=11 with Aborted=[10..10] skips aborted ep 10.
			abortView := ColdMVCCView{MaxValidEpoch: 9, Aborted: []EpochRange{{From: 10, To: 10}}}
			require.NoError(t, idx.WriteSpillBatch(11, ColdSpillBatch{
				RunView:    abortView,
				RetireRuns: []ColdRunMeta{{GroupID: gidC1, SpillEpoch: 9}},
			}))
			require.NoError(t, idx.WriteSpillBatch(11, ColdSpillBatch{
				RunView:    abortView,
				RetireRuns: []ColdRunMeta{{GroupID: gidC2, SpillEpoch: 9}},
			}))
			_, ok, err := idx.GetColdRun(gidC1, 11, abortView.Aborted)
			require.NoError(t, err)
			require.False(t, ok)
			_, ok, err = idx.GetColdRun(gidC2, 11, abortView.Aborted)
			require.NoError(t, err)
			require.False(t, ok)
		})
	}
}

func TestColdRunIndex_FinalizingPendingFinalizePairing(t *testing.T) {
	sharedCache := pebble.NewCache(4 << 20)
	defer sharedCache.Unref()

	scopeA := makeTestRunScope(1, 2, 3, 950)
	scopeOther := makeTestRunScope(1, 2, 3, 951)
	ptr := makeTestPointerKey(1, 2, 3, 950, 1, 1, 1).PointerHash()

	for _, b := range coldIndexBackends(sharedCache) {
		t.Run(b.name, func(t *testing.T) {
			idx := b.open(t)

			gidUpdate := makeTestRunGroupID(1000, 1)
			gidNewFin := makeTestRunGroupID(2000, 2)
			gidResident := makeTestRunGroupID(3000, 3)

			item1 := ColdRunItem{ItemIDHash: queue.HashItemID([]byte("pair-item-1")), PointerHash: ptr}

			// Finalizing + PendingFinalize in Runs without a matching PendingFinalizes
			// on an empty index MUST fail with ErrColdIndexInvalidArg.
			require.ErrorIs(t, idx.WriteSpillBatch(1, ColdSpillBatch{
				Runs: []ColdRunMeta{{
					GroupID:         gidNewFin,
					Scope:           scopeA,
					FinalizeOnEmpty: true,
					Finalizing:      true,
					PendingFinalize: true,
					PendingFinLSN:   500,
					NormalJobs:      0,
				}},
			}), ErrColdIndexInvalidArg)
			require.Equal(t, uint64(0), idx.MaxWrittenEpoch())

			// Seed an active FinalizeOnEmpty run at epoch 1.
			require.NoError(t, idx.WriteSpillBatch(1, ColdSpillBatch{
				Runs: []ColdRunMeta{{
					GroupID:         gidUpdate,
					Scope:           scopeA,
					FinalizeOnEmpty: true,
					HasSingleton:    true,
					SingletonKey:    makeTestSingletonKey(81),
					NormalJobs:      1,
					Items:           []ColdRunItem{item1},
				}},
			}))

			// UpdateRuns transitioning to Finalizing + PendingFinalize WITHOUT a matching
			// PendingFinalizes record in the same batch MUST fail with ErrColdIndexInvalidArg.
			finNext := ColdRunMeta{
				GroupID:         gidUpdate,
				Scope:           scopeA,
				FinalizeOnEmpty: true,
				Finalizing:      true,
				PendingFinalize: true,
				PendingFinLSN:   600,
				NormalJobs:      0,
			}
			require.ErrorIs(t, idx.WriteSpillBatch(2, ColdSpillBatch{
				RunView:    ColdMVCCView{MaxValidEpoch: 1},
				UpdateRuns: []ColdRunUpdate{{ExpectedPriorEpoch: 1, New: finNext}},
			}), ErrColdIndexInvalidArg)

			// Mismatched EnqueueLSN in PendingFinalizes MUST fail with ErrColdIndexInvalidArg.
			require.ErrorIs(t, idx.WriteSpillBatch(2, ColdSpillBatch{
				RunView:          ColdMVCCView{MaxValidEpoch: 1},
				UpdateRuns:       []ColdRunUpdate{{ExpectedPriorEpoch: 1, New: finNext}},
				PendingFinalizes: []ColdPendingFinalize{{EnqueueLSN: 601, GroupID: gidUpdate, Scope: scopeA, AtMS: 1200}},
			}), ErrColdIndexInvalidArg)

			// Mismatched Scope in PendingFinalizes MUST fail with ErrColdIndexInvalidArg.
			require.ErrorIs(t, idx.WriteSpillBatch(2, ColdSpillBatch{
				RunView:          ColdMVCCView{MaxValidEpoch: 1},
				UpdateRuns:       []ColdRunUpdate{{ExpectedPriorEpoch: 1, New: finNext}},
				PendingFinalizes: []ColdPendingFinalize{{EnqueueLSN: 600, GroupID: gidUpdate, Scope: scopeOther, AtMS: 1200}},
			}), ErrColdIndexInvalidArg)

			// Runs with Finalizing + PendingFinalize and no matching PendingFinalizes or live 'k'
			// in RunView MUST fail with ErrColdIndexInvalidArg.
			require.ErrorIs(t, idx.WriteSpillBatch(2, ColdSpillBatch{
				RunView: ColdMVCCView{MaxValidEpoch: 1},
				Runs: []ColdRunMeta{{
					GroupID:         gidNewFin,
					Scope:           scopeA,
					FinalizeOnEmpty: true,
					Finalizing:      true,
					PendingFinalize: true,
					PendingFinLSN:   650,
					NormalJobs:      0,
				}},
			}), ErrColdIndexInvalidArg)
			require.Equal(t, uint64(1), idx.MaxWrittenEpoch())

			// Standalone PendingFinalizes (no 't' record) remains allowed for DRAM-resident runs.
			residentFin := ColdPendingFinalize{
				EnqueueLSN: 700,
				GroupID:    gidResident,
				Scope:      scopeA,
				AtMS:       3100,
			}
			require.NoError(t, idx.WriteSpillBatch(2, ColdSpillBatch{
				RunView:          ColdMVCCView{MaxValidEpoch: 1},
				PendingFinalizes: []ColdPendingFinalize{residentFin},
			}))

			// Evicting gidResident via Runs with mismatched LSN, mismatched Scope, or while
			// retiring its 'f'/'k' in the same batch MUST fail with ErrColdIndexInvalidArg.
			require.ErrorIs(t, idx.WriteSpillBatch(3, ColdSpillBatch{
				RunView: ColdMVCCView{MaxValidEpoch: 2},
				Runs: []ColdRunMeta{{
					GroupID:         gidResident,
					Scope:           scopeA,
					FinalizeOnEmpty: true,
					Finalizing:      true,
					PendingFinalize: true,
					PendingFinLSN:   701,
					NormalJobs:      0,
				}},
			}), ErrColdIndexInvalidArg)
			require.ErrorIs(t, idx.WriteSpillBatch(3, ColdSpillBatch{
				RunView: ColdMVCCView{MaxValidEpoch: 2},
				Runs: []ColdRunMeta{{
					GroupID:         gidResident,
					Scope:           scopeOther,
					FinalizeOnEmpty: true,
					Finalizing:      true,
					PendingFinalize: true,
					PendingFinLSN:   700,
					NormalJobs:      0,
				}},
			}), ErrColdIndexInvalidArg)
			require.ErrorIs(t, idx.WriteSpillBatch(3, ColdSpillBatch{
				RunView: ColdMVCCView{MaxValidEpoch: 2},
				Runs: []ColdRunMeta{{
					GroupID:         gidResident,
					Scope:           scopeA,
					FinalizeOnEmpty: true,
					Finalizing:      true,
					PendingFinalize: true,
					PendingFinLSN:   700,
					NormalJobs:      0,
				}},
				RetirePendingFinalizes: []ColdPendingFinalizeKey{{EnqueueLSN: 700, GroupID: gidResident}},
			}), ErrColdIndexInvalidArg)
			require.Equal(t, uint64(2), idx.MaxWrittenEpoch())

			// Evicting gidResident via Runs pairing with its already-live 'k' in RunView succeeds.
			require.NoError(t, idx.WriteSpillBatch(3, ColdSpillBatch{
				RunView: ColdMVCCView{MaxValidEpoch: 2},
				Runs: []ColdRunMeta{{
					GroupID:         gidResident,
					Scope:           scopeA,
					FinalizeOnEmpty: true,
					Finalizing:      true,
					PendingFinalize: true,
					PendingFinLSN:   700,
					NormalJobs:      0,
				}},
			}))

			// Properly paired UpdateRuns + PendingFinalizes succeeds.
			require.NoError(t, idx.WriteSpillBatch(4, ColdSpillBatch{
				RunView:          ColdMVCCView{MaxValidEpoch: 3},
				UpdateRuns:       []ColdRunUpdate{{ExpectedPriorEpoch: 1, New: finNext}},
				PendingFinalizes: []ColdPendingFinalize{{EnqueueLSN: 600, GroupID: gidUpdate, Scope: scopeA, AtMS: 1400}},
			}))
			gotR, ok, err := idx.GetColdRun(gidUpdate, 4, nil)
			require.NoError(t, err)
			require.True(t, ok)
			require.True(t, gotR.Finalizing)
			require.True(t, gotR.PendingFinalize)
			require.Equal(t, uint64(600), gotR.PendingFinLSN)
		})
	}
}

func TestColdRunIndex_OwnerScopedLockAndItemPurge(t *testing.T) {
	sharedCache := pebble.NewCache(4 << 20)
	defer sharedCache.Unref()

	scope := makeTestRunScope(1, 2, 3, 960)
	ptr := makeTestPointerKey(1, 2, 3, 960, 1, 1, 1).PointerHash()

	for _, b := range coldIndexBackends(sharedCache) {
		t.Run(b.name, func(t *testing.T) {
			idx := b.open(t)

			gidA := makeTestRunGroupID(1000, 1)
			gidB := makeTestRunGroupID(2000, 2)
			gidC := makeTestRunGroupID(3000, 3)
			gidD := makeTestRunGroupID(4000, 4)
			gidE := makeTestRunGroupID(5000, 5)
			gidF := makeTestRunGroupID(6000, 6)

			lock1 := makeTestSingletonKey(91)
			lock2 := makeTestSingletonKey(92)
			lock3 := makeTestSingletonKey(93)
			item1 := ColdRunItem{ItemIDHash: queue.HashItemID([]byte("owner-purge-1")), PointerHash: ptr}
			item2 := ColdRunItem{ItemIDHash: queue.HashItemID([]byte("owner-purge-2")), PointerHash: ptr}
			item3 := ColdRunItem{ItemIDHash: queue.HashItemID([]byte("owner-purge-3")), PointerHash: ptr}

			// Zero GroupID in SingletonLocks or Items MUST be rejected with ErrColdIndexInvalidArg.
			require.ErrorIs(t, idx.DeleteRunKeys(1, ColdRunDeleteKeys{
				SingletonLocks: []ColdSingletonLockDeleteKey{{ScopeL4: scope.L4, KeyHash: lock1}},
			}), ErrColdIndexInvalidArg)
			require.ErrorIs(t, idx.DeleteRunKeys(1, ColdRunDeleteKeys{
				Items: []ColdRunItemDeleteKey{{ItemIDHash: item1.ItemIDHash}},
			}), ErrColdIndexInvalidArg)

			// 1. Replacement owner survival:
			// Run A owns lock1 & item1 at ep 1 -> retires at ep 2 -> Run B acquires both at ep 3.
			require.NoError(t, idx.WriteSpillBatch(1, ColdSpillBatch{
				Runs: []ColdRunMeta{{
					GroupID: gidA, Scope: scope, HasSingleton: true, SingletonKey: lock1,
					NormalJobs: 1, Items: []ColdRunItem{item1},
				}},
			}))
			require.NoError(t, idx.WriteSpillBatch(2, ColdSpillBatch{
				RunView:    ColdMVCCView{MaxValidEpoch: 1},
				RetireRuns: []ColdRunMeta{{GroupID: gidA, SpillEpoch: 1}},
			}))
			require.NoError(t, idx.WriteSpillBatch(3, ColdSpillBatch{
				RunView: ColdMVCCView{MaxValidEpoch: 2},
				Runs: []ColdRunMeta{{
					GroupID: gidB, Scope: scope, HasSingleton: true, SingletonKey: lock1,
					NormalJobs: 1, Items: []ColdRunItem{item1},
				}},
			}))

			// Purging A's keys with maxSpillEpoch=3 removes A's versions (ep 1 & ep 2)
			// while preserving B's live 'l' and 'u' at ep 3!
			require.NoError(t, idx.DeleteRunKeys(3, ColdRunDeleteKeys{
				Runs:           [][16]byte{gidA},
				SingletonLocks: []ColdSingletonLockDeleteKey{{ScopeL4: scope.L4, KeyHash: lock1, GroupID: gidA}},
				Items:          []ColdRunItemDeleteKey{{ItemIDHash: item1.ItemIDHash, GroupID: gidA}},
				Ptrs:           []ColdRunPtrKey{{PointerHash: ptr, GroupID: gidA}},
				ScopeTS:        []ColdRunScopeTSKey{{ScopeL4: scope.L4, GroupTS: 1000, GroupID: gidA}},
			}))

			// A's purged versions at ep 1 are gone.
			_, ok, err := idx.GetColdSingletonLock(scope.L4, lock1, 1, nil)
			require.NoError(t, err)
			require.False(t, ok, "purged A lock version at ep 1 must be removed")
			_, ok, err = idx.GetColdRunByItem(item1.ItemIDHash, 1, nil)
			require.NoError(t, err)
			require.False(t, ok, "purged A item version at ep 1 must be removed")

			// B's live 'l' and 'u' at ep 3 MUST survive intact.
			gotLockB, ok, err := idx.GetColdSingletonLock(scope.L4, lock1, 3, nil)
			require.NoError(t, err)
			require.True(t, ok, "live B lock at ep 3 must survive A's purge")
			require.Equal(t, gidB, gotLockB)
			gotItemB, ok, err := idx.GetColdRunByItem(item1.ItemIDHash, 3, nil)
			require.NoError(t, err)
			require.True(t, ok, "live B item at ep 3 must survive A's purge")
			require.Equal(t, gidB, gotItemB)

			// 2. Delete-marker retention when an older unmatched live owner sits below:
			// Run C owns lock2 & item2 at ep 4 -> retires at ep 5 -> Run D owns both at ep 6 -> retires at ep 7.
			require.NoError(t, idx.WriteSpillBatch(4, ColdSpillBatch{
				RunView: ColdMVCCView{MaxValidEpoch: 3},
				Runs: []ColdRunMeta{{
					GroupID: gidC, Scope: scope, HasSingleton: true, SingletonKey: lock2,
					NormalJobs: 1, Items: []ColdRunItem{item2},
				}},
			}))
			require.NoError(t, idx.WriteSpillBatch(5, ColdSpillBatch{
				RunView:    ColdMVCCView{MaxValidEpoch: 4},
				RetireRuns: []ColdRunMeta{{GroupID: gidC, SpillEpoch: 4}},
			}))
			require.NoError(t, idx.WriteSpillBatch(6, ColdSpillBatch{
				RunView: ColdMVCCView{MaxValidEpoch: 5},
				Runs: []ColdRunMeta{{
					GroupID: gidD, Scope: scope, HasSingleton: true, SingletonKey: lock2,
					NormalJobs: 1, Items: []ColdRunItem{item2},
				}},
			}))
			require.NoError(t, idx.WriteSpillBatch(7, ColdSpillBatch{
				RunView:    ColdMVCCView{MaxValidEpoch: 6},
				RetireRuns: []ColdRunMeta{{GroupID: gidD, SpillEpoch: 6}},
			}))

			// Purging ONLY D up to ep 7 MUST retain the delete markers above C so neither
			// ep 6 nor ep 7 resurrects un-purged C!
			require.NoError(t, idx.DeleteRunKeys(7, ColdRunDeleteKeys{
				Runs:           [][16]byte{gidD},
				SingletonLocks: []ColdSingletonLockDeleteKey{{ScopeL4: scope.L4, KeyHash: lock2, GroupID: gidD}},
				Items:          []ColdRunItemDeleteKey{{ItemIDHash: item2.ItemIDHash, GroupID: gidD}},
			}))
			for _, ep := range []uint64{6, 7} {
				_, ok, err = idx.GetColdSingletonLock(scope.L4, lock2, ep, nil)
				require.NoError(t, err)
				require.False(t, ok, "retaining delete marker must prevent resurrecting C lock at ep %d", ep)
				_, ok, err = idx.GetColdRunByItem(item2.ItemIDHash, ep, nil)
				require.NoError(t, err)
				require.False(t, ok, "retaining delete marker must prevent resurrecting C item at ep %d", ep)
			}
			// Older un-purged C remains visible at ep 4.
			gotLockC, ok, err := idx.GetColdSingletonLock(scope.L4, lock2, 4, nil)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, gidC, gotLockC)
			gotItemC, ok, err := idx.GetColdRunByItem(item2.ItemIDHash, 4, nil)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, gidC, gotItemC)

			// 3. Multi-owner purge for the same lock & item in one DeleteRunKeys call cleans everything.
			require.NoError(t, idx.WriteSpillBatch(8, ColdSpillBatch{
				RunView: ColdMVCCView{MaxValidEpoch: 7},
				Runs: []ColdRunMeta{{
					GroupID: gidE, Scope: scope, HasSingleton: true, SingletonKey: lock3,
					NormalJobs: 1, Items: []ColdRunItem{item3},
				}},
			}))
			require.NoError(t, idx.WriteSpillBatch(9, ColdSpillBatch{
				RunView:    ColdMVCCView{MaxValidEpoch: 8},
				RetireRuns: []ColdRunMeta{{GroupID: gidE, SpillEpoch: 8}},
			}))
			require.NoError(t, idx.WriteSpillBatch(10, ColdSpillBatch{
				RunView: ColdMVCCView{MaxValidEpoch: 9},
				Runs: []ColdRunMeta{{
					GroupID: gidF, Scope: scope, HasSingleton: true, SingletonKey: lock3,
					NormalJobs: 1, Items: []ColdRunItem{item3},
				}},
			}))
			require.NoError(t, idx.WriteSpillBatch(11, ColdSpillBatch{
				RunView:    ColdMVCCView{MaxValidEpoch: 10},
				RetireRuns: []ColdRunMeta{{GroupID: gidF, SpillEpoch: 10}},
			}))
			require.NoError(t, idx.DeleteRunKeys(11, ColdRunDeleteKeys{
				Runs: [][16]byte{gidE, gidF},
				SingletonLocks: []ColdSingletonLockDeleteKey{
					{ScopeL4: scope.L4, KeyHash: lock3, GroupID: gidE},
					{ScopeL4: scope.L4, KeyHash: lock3, GroupID: gidF},
				},
				Items: []ColdRunItemDeleteKey{
					{ItemIDHash: item3.ItemIDHash, GroupID: gidE},
					{ItemIDHash: item3.ItemIDHash, GroupID: gidF},
				},
			}))
			for _, ep := range []uint64{8, 9, 10, 11} {
				_, ok, err = idx.GetColdSingletonLock(scope.L4, lock3, ep, nil)
				require.NoError(t, err)
				require.False(t, ok)
				_, ok, err = idx.GetColdRunByItem(item3.ItemIDHash, ep, nil)
				require.NoError(t, err)
				require.False(t, ok)
			}
		})
	}
}

func snapshotVFSDirBytes(t *testing.T, fs vfs.FS, dir string) map[string][]byte {
	t.Helper()
	out := make(map[string][]byte)
	var walk func(rel string)
	walk = func(rel string) {
		cur := dir
		if rel != "" {
			cur = fs.PathJoin(dir, rel)
		}
		names, err := fs.List(cur)
		require.NoError(t, err)
		for _, name := range names {
			childRel := name
			if rel != "" {
				childRel = rel + "/" + name
			}
			full := fs.PathJoin(cur, name)
			info, err := fs.Stat(full)
			require.NoError(t, err)
			if info.IsDir() {
				walk(childRel)
				continue
			}
			f, err := fs.Open(full)
			require.NoError(t, err)
			data, err := io.ReadAll(f)
			require.NoError(t, f.Close())
			require.NoError(t, err)
			out[childRel] = data
		}
	}
	walk("")
	return out
}

func TestColdRunIndex_ReadOnlyRejectNoDirMutation(t *testing.T) {
	ctx := context.Background()

	type fsCase struct {
		name  string
		newFS func(t *testing.T) (vfs.FS, string)
	}
	cases := []fsCase{
		{
			name: "PebbleDisk",
			newFS: func(t *testing.T) (vfs.FS, string) {
				return vfs.Default, filepath.Join(t.TempDir(), "ro-guard")
			},
		},
		{
			name: "PebbleMemFS",
			newFS: func(t *testing.T) (vfs.FS, string) {
				return vfs.NewMem(), "/ro-guard"
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// 1. Legacy "statestore.queue.coldidx/v1" fixture MUST be rejected without
			// modifying a single byte in the directory.
			t.Run("LegacyComparerNoMutation", func(t *testing.T) {
				fs, dir := tc.newFS(t)
				legacyCmp := *coldIndexComparer
				legacyCmp.Name = "statestore.queue.coldidx/v1"

				rawDB, err := pebble.Open(dir, &pebble.Options{
					FS:                 fs,
					Comparer:           &legacyCmp,
					DisableWAL:         true,
					FormatMajorVersion: pebble.FormatNewest,
					Logger:             quietColdIndexLogger{},
				})
				require.NoError(t, err)
				var metaBuf [coldIdxMetaValLen]byte
				require.NoError(t, rawDB.Set(coldIdxMetaKey, encodeColdIdxMeta(&metaBuf, 3, 2, coldIdxFormatV1, 0), pebble.NoSync))
				require.NoError(t, rawDB.Flush())
				require.NoError(t, rawDB.Close())

				before := snapshotVFSDirBytes(t, fs, dir)
				require.NotEmpty(t, before)

				_, openErr := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: dir, FS: fs})
				require.Error(t, openErr, "legacy comparer directory must be rejected")

				after := snapshotVFSDirBytes(t, fs, dir)
				require.Equal(t, before, after, "rejected legacy directory must not be modified by even one byte")
			})

			// 2. Unknown FormatVersion=99 fixture MUST be rejected with ErrColdIndexCorrupt
			// and zero directory byte modifications.
			t.Run("UnknownFormatVersionNoMutation", func(t *testing.T) {
				fs, dir := tc.newFS(t)
				pIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: dir, FS: fs})
				require.NoError(t, err)
				require.NoError(t, pIdx.RecordCommittedEpoch(2))
				require.NoError(t, pIdx.Flush(ctx))
				require.NoError(t, pIdx.Close())

				rawDB, err := pebble.Open(dir, &pebble.Options{
					FS:                 fs,
					Comparer:           coldIndexComparer,
					DisableWAL:         true,
					FormatMajorVersion: pebble.FormatNewest,
					Logger:             quietColdIndexLogger{},
				})
				require.NoError(t, err)
				var badMeta [coldIdxMetaValLen]byte
				require.NoError(t, rawDB.Set(coldIdxMetaKey, encodeColdIdxMeta(&badMeta, 2, 2, 99, 0), pebble.NoSync))
				require.NoError(t, rawDB.Flush())
				require.NoError(t, rawDB.Close())

				before := snapshotVFSDirBytes(t, fs, dir)
				require.NotEmpty(t, before)

				_, openErr := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: dir, FS: fs})
				require.ErrorIs(t, openErr, ErrColdIndexCorrupt)

				after := snapshotVFSDirBytes(t, fs, dir)
				require.Equal(t, before, after, "rejected FormatVersion=99 directory must not be modified by even one byte")
			})

			// 3. Truncated 'm' metadata fixture MUST be rejected with ErrColdIndexCorrupt
			// and zero directory byte modifications.
			t.Run("TruncatedMetaNoMutation", func(t *testing.T) {
				fs, dir := tc.newFS(t)
				pIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: dir, FS: fs})
				require.NoError(t, err)
				require.NoError(t, pIdx.RecordCommittedEpoch(2))
				require.NoError(t, pIdx.Flush(ctx))
				require.NoError(t, pIdx.Close())

				rawDB, err := pebble.Open(dir, &pebble.Options{
					FS:                 fs,
					Comparer:           coldIndexComparer,
					DisableWAL:         true,
					FormatMajorVersion: pebble.FormatNewest,
					Logger:             quietColdIndexLogger{},
				})
				require.NoError(t, err)
				var truncMeta [16]byte
				require.NoError(t, rawDB.Set(coldIdxMetaKey, truncMeta[:], pebble.NoSync))
				require.NoError(t, rawDB.Flush())
				require.NoError(t, rawDB.Close())

				before := snapshotVFSDirBytes(t, fs, dir)
				require.NotEmpty(t, before)

				_, openErr := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: dir, FS: fs})
				require.ErrorIs(t, openErr, ErrColdIndexCorrupt)

				after := snapshotVFSDirBytes(t, fs, dir)
				require.Equal(t, before, after, "rejected truncated-meta directory must not be modified by even one byte")
			})
		})
	}

	// Verify brand-new directory creation still works cleanly on disk.
	freshDir := filepath.Join(t.TempDir(), "fresh-new-dir")
	_, statErr := os.Stat(freshDir)
	require.ErrorIs(t, statErr, os.ErrNotExist)
	freshIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: freshDir})
	require.NoError(t, err)
	require.NoError(t, freshIdx.Close())
}

func TestColdRunIndex_MemBTreeDeepStackScrubAndInvariants(t *testing.T) {
	ctx := context.Background()

	t.Run("GenericBTreeOperationsAndInvariants", func(t *testing.T) {
		cmpU64 := func(a, b uint64) int {
			if a < b {
				return -1
			}
			if a > b {
				return 1
			}
			return 0
		}
		tr := newMemBTree[uint64, uint64](cmpU64)
		oracle := make(map[uint64]uint64)
		rng := sim.NewRand(4242)

		// Insert 1,200 random keys with overwrites.
		const totalOps = 1500
		inserted := make([]uint64, 0, totalOps)
		for i := range totalOps {
			k := uint64(rng.IntN(1200)) + 1
			v := uint64(i + 1)
			_, existed := oracle[k]
			replaced := tr.Set(k, v)
			require.Equal(t, existed, replaced)
			oracle[k] = v
			if !existed {
				inserted = append(inserted, k)
			}
			if i%50 == 0 {
				require.NoError(t, tr.verifyInvariants())
			}
		}
		require.NoError(t, tr.verifyInvariants())
		require.Equal(t, len(oracle), tr.Len())

		// Verify Get, SeekGE, SeekGT across all keys and gaps.
		for k, wantV := range oracle {
			gotV, ok := tr.Get(k)
			require.True(t, ok)
			require.Equal(t, wantV, gotV)

			var it memBTreeIter[uint64, uint64]
			it.init(tr)
			require.True(t, it.SeekGE(k))
			require.Equal(t, k, it.Key())
			require.Equal(t, wantV, it.Value())
		}

		// Delete keys in shuffled order to exercise leaf deletes, internal predecessor/
		// successor swaps, borrow-left, borrow-right, merges, and root collapse.
		for i := len(inserted) - 1; i > 0; i-- {
			j := rng.IntN(i + 1)
			inserted[i], inserted[j] = inserted[j], inserted[i]
		}
		for i, k := range inserted {
			require.True(t, tr.Delete(k))
			delete(oracle, k)
			require.False(t, tr.Delete(k))
			_, ok := tr.Get(k)
			require.False(t, ok)
			if i%25 == 0 || len(oracle) < 40 {
				require.NoError(t, tr.verifyInvariants())
			}
		}
		require.Equal(t, 0, tr.Len())
		require.NoError(t, tr.verifyInvariants())
	})

	t.Run("DeepVersionStackAndManyKeysScrubMaxKeys1", func(t *testing.T) {
		m := NewMemColdIndex()
		defer func() { _ = m.Close() }()

		scope := makeTestRunScope(1, 2, 3, 970)
		ptr := makeTestPointerKey(1, 2, 3, 970, 1, 1, 1).PointerHash()

		const (
			deepVersions = 2000
			extraKeys    = 500
		)
		gidHot := makeTestRunGroupID(1000, 1)
		lockHot := makeTestSingletonKey(1)
		itemHot := ColdRunItem{ItemIDHash: queue.HashItemID([]byte("deep-hot-item")), PointerHash: ptr}

		// Populate one logical key with 2,000 MVCC versions (ep 1..1999 live, ep 2000 delete marker)
		// plus 500 additional retired logical keys so both deep-stack version deletes and many-key
		// removals are exercised under maxKeys=1.
		m.mu.Lock()
		for ep := uint64(1); ep < deepVersions; ep++ {
			meta := ColdRunMeta{
				GroupID:      gidHot,
				Scope:        scope,
				HasSingleton: true,
				SingletonKey: lockHot,
				NormalJobs:   1,
				Items:        []ColdRunItem{itemHot},
				SpillEpoch:   ep,
			}
			m.runs.put(gidHot, ep, meta, false)
			m.singletonLocks.put(ColdSingletonLockKey{ScopeL4: scope.L4, KeyHash: lockHot}, ep, gidHot, false)
			m.runItems.put(itemHot.ItemIDHash, ep, gidHot, false)
		}
		m.runs.put(gidHot, deepVersions, ColdRunMeta{}, true)
		m.singletonLocks.put(ColdSingletonLockKey{ScopeL4: scope.L4, KeyHash: lockHot}, deepVersions, [16]byte{}, true)
		m.runItems.put(itemHot.ItemIDHash, deepVersions, [16]byte{}, true)

		for i := range extraKeys {
			gid := makeTestRunGroupID(2000+int64(i), uint64(i+2))
			item := ColdRunItem{ItemIDHash: queue.HashItemID([]byte(fmt.Sprintf("extra-item-%d", i))), PointerHash: ptr}
			meta := ColdRunMeta{
				GroupID:    gid,
				Scope:      scope,
				NormalJobs: 1,
				Items:      []ColdRunItem{item},
				SpillEpoch: 1,
			}
			m.runs.put(gid, 1, meta, false)
			m.runs.put(gid, 2, ColdRunMeta{}, true)
			m.runItems.put(item.ItemIDHash, 1, gid, false)
			m.runItems.put(item.ItemIDHash, 2, [16]byte{}, true)
		}
		m.maxWrittenEpoch = deepVersions
		m.maxWrittenEpochAtomic.Store(deepVersions)
		m.mu.Unlock()

		assertAllMemRunMVCCInvariants(t, m)

		// Scrub everything with maxKeys=1 to completion, verifying B-tree invariants
		// repeatedly during the scrub and ensuring the masking delete marker at ep 2000
		// is never dropped prematurely (so gidHot stays deleted after every single step).
		var cur ColdIndexScrubCursor
		steps := 0
		totalDeleted := 0
		for {
			st, err := m.ScrubStepWithPtrMeta(ctx, &cur, 1, deepVersions, nil, nil)
			require.NoError(t, err)
			steps++
			totalDeleted += st.Deleted
			if steps%250 == 0 || st.Done {
				assertAllMemRunMVCCInvariants(t, m)
				_, ok, gErr := m.GetColdRun(gidHot, deepVersions, nil)
				require.NoError(t, gErr)
				require.False(t, ok, "deep-stack delete marker must keep gidHot invisible mid-scrub")
			}
			if st.Done {
				break
			}
			require.LessOrEqual(t, steps, 20000, "bounded maxKeys=1 scrub must converge cleanly")
		}

		// Total physical records deleted:
		//   runs: 2000 (gidHot) + 500*2 (extra) = 3000
		//   singletonLocks: 2000 (lockHot)
		//   runItems: 2000 (itemHot) + 500*2 (extra) = 3000
		require.Equal(t, 8000, totalDeleted)

		m.mu.Lock()
		require.Equal(t, 0, m.runs.lenKeys())
		require.Equal(t, 0, m.runs.totalVersions())
		require.Equal(t, 0, m.singletonLocks.lenKeys())
		require.Equal(t, 0, m.singletonLocks.totalVersions())
		require.Equal(t, 0, m.runItems.lenKeys())
		require.Equal(t, 0, m.runItems.totalVersions())
		m.mu.Unlock()
		assertAllMemRunMVCCInvariants(t, m)
	})
}
