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
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func makeTestScopeID(n uint64) [16]byte {
	var id [16]byte
	binary.BigEndian.PutUint64(id[8:16], n)
	return id
}

func makeTestPointerKey(l1, l2, l3, l4 uint64, ver uint32, bucketID, keyHash uint64) queue.PointerKey {
	return queue.PointerKey{
		Scope: queue.ScopePath{
			L1: makeTestScopeID(l1),
			L2: makeTestScopeID(l2),
			L3: makeTestScopeID(l3),
			L4: makeTestScopeID(l4),
		},
		BucketVer: ver,
		BucketID:  bucketID,
		KeyHash:   keyHash,
	}
}

func makeTestShallowItem(ptr queue.PointerKey, lane coldqueue.LaneID, itemID string, groupNum uint64, atMS int64, enqLSN, lastMutLSN uint64, payload string) ShallowFIFOItem {
	idB := []byte(itemID)
	return ShallowFIFOItem{
		Lane: lane,
		Item: coldqueue.ColdItem{
			ItemIDHash:          queue.HashItemID(idB),
			GroupID:             makeTestGroupID(groupNum),
			PointerHash:         ptr.PointerHash(),
			AtMS:                atMS,
			EnqueueLSN:          enqLSN,
			LastMutLSN:          lastMutLSN,
			Flags:               0x0003,
			Attempt:             2,
			ScavengeCount:       1,
			ProvisionalExpiries: 4,
			ItemID:              idB,
			ConstraintKeys:      []byte("ck:" + itemID),
			Payload:             []byte(payload),
		},
	}
}

func TestColdIndexV2_PointerMetaAndHash_MVCCAndReadContract(t *testing.T) {
	sharedCache := pebble.NewCache(4 << 20)
	defer sharedCache.Unref()

	for _, b := range coldIndexBackends(sharedCache) {
		t.Run(b.name, func(t *testing.T) {
			idx := b.open(t)

			ptrA := makeTestPointerKey(1, 2, 3, 100, 1, 10, 1)
			ptrB := makeTestPointerKey(1, 2, 4, 100, 1, 10, 2) // same L4=100, different L3=4
			ptrOtherL4 := makeTestPointerKey(1, 2, 3, 200, 1, 10, 3)

			mA1 := ColdPointerMeta{
				Pointer:           ptrA,
				ColdCount:         10,
				ColdWheelCount:    3,
				ColdFloorMS:       1000,
				ColdTailMaxAtMS:   2000,
				ColdWheelMinAtMS:  5000,
				Parked:            true,
				WakeAtMS:          3000,
				LastUnparkedAtMS:  900,
				Sequential:        true,
				StorageTier:       ColdStorageTierPebble,
				ShallowFIFOBytes:  4096,
				NormPoppedMaxAtMS: 1100,
			}
			mB1 := ColdPointerMeta{
				Pointer:          ptrB,
				ColdCount:        5,
				ColdFloorMS:      1500,
				StorageTier:      ColdStorageTierODirect,
				ShallowFIFOBytes: 0,
			}
			mOther1 := ColdPointerMeta{
				Pointer:        ptrOtherL4,
				ColdCount:      2,
				ColdWheelCount: 2,
				StorageTier:    ColdStorageTierNone,
			}

			require.NoError(t, idx.PutPointerMeta(1, []ColdPointerMeta{mA1, mB1, mOther1}))
			require.Equal(t, uint64(1), idx.MaxWrittenEpoch())

			// Epoch 0 read returns not found.
			_, ok, err := idx.GetPointerKey(ptrA.PointerHash(), 0, nil)
			require.NoError(t, err)
			require.False(t, ok)
			_, ok, err = idx.GetPointerMeta(ptrA.Scope.L4, ptrA.PointerHash(), 0, nil)
			require.NoError(t, err)
			require.False(t, ok)

			// Exact round-trip on 'h' and 'p'.
			gotKey, ok, err := idx.GetPointerKey(ptrA.PointerHash(), 1, nil)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, ptrA, gotKey)

			gotA1, ok, err := idx.GetPointerMeta(ptrA.Scope.L4, ptrA.PointerHash(), 1, nil)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, ptrA, gotA1.Pointer)
			require.Equal(t, ptrA.PointerHash(), gotA1.PointerHash)
			require.Equal(t, uint64(1), gotA1.SpillEpoch)
			require.Equal(t, mA1.ColdCount, gotA1.ColdCount)
			require.Equal(t, mA1.ColdWheelCount, gotA1.ColdWheelCount)
			require.Equal(t, mA1.ColdFloorMS, gotA1.ColdFloorMS)
			require.Equal(t, mA1.ColdTailMaxAtMS, gotA1.ColdTailMaxAtMS)
			require.Equal(t, mA1.ColdWheelMinAtMS, gotA1.ColdWheelMinAtMS)
			require.Equal(t, mA1.Parked, gotA1.Parked)
			require.Equal(t, mA1.WakeAtMS, gotA1.WakeAtMS)
			require.Equal(t, mA1.LastUnparkedAtMS, gotA1.LastUnparkedAtMS)
			require.Equal(t, mA1.Sequential, gotA1.Sequential)
			require.Equal(t, mA1.StorageTier, gotA1.StorageTier)
			require.Equal(t, mA1.ShallowFIFOBytes, gotA1.ShallowFIFOBytes)
			require.Equal(t, mA1.NormPoppedMaxAtMS, gotA1.NormPoppedMaxAtMS)

			// MVCC updates across epochs 3 and 5, with abort rollback.
			mA3 := mA1
			mA3.ColdCount = 7
			mA3.StorageTier = ColdStorageTierODirect
			mA3.ShallowFIFOBytes = 0
			mA3.Parked = false
			require.NoError(t, idx.PutPointerMeta(3, []ColdPointerMeta{mA3}))

			mA5 := mA3
			mA5.ColdCount = 2
			mA5.ColdWheelCount = 1
			require.NoError(t, idx.PutPointerMeta(5, []ColdPointerMeta{mA5}))

			gotA, ok, err := idx.GetPointerMeta(ptrA.Scope.L4, ptrA.PointerHash(), 5, nil)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, int64(2), gotA.ColdCount)
			require.Equal(t, uint64(5), gotA.SpillEpoch)

			// Aborting [4..5] restores epoch 3 cleanly.
			gotA, ok, err = idx.GetPointerMeta(ptrA.Scope.L4, ptrA.PointerHash(), 5, []EpochRange{{From: 4, To: 5}})
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, int64(7), gotA.ColdCount)
			require.Equal(t, ColdStorageTierODirect, gotA.StorageTier)
			require.Equal(t, uint64(3), gotA.SpillEpoch)

			// MarkPointerMetaDeleted at ep=6 hides ptrB; aborting 6 resurrects ep=1; re-write at ep=7 restores.
			refB := ColdPointerKeyRef{ScopeL4: ptrB.Scope.L4, PointerHash: ptrB.PointerHash()}
			require.NoError(t, idx.MarkPointerMetaDeleted(6, []ColdPointerKeyRef{refB}, true))

			_, ok, err = idx.GetPointerMeta(ptrB.Scope.L4, ptrB.PointerHash(), 6, nil)
			require.NoError(t, err)
			require.False(t, ok)
			_, ok, err = idx.GetPointerKey(ptrB.PointerHash(), 6, nil)
			require.NoError(t, err)
			require.False(t, ok)

			gotB, ok, err := idx.GetPointerMeta(ptrB.Scope.L4, ptrB.PointerHash(), 6, []EpochRange{{From: 6, To: 6}})
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, int64(5), gotB.ColdCount)

			mB7 := mB1
			mB7.ColdCount = 99
			require.NoError(t, idx.PutPointerMeta(7, []ColdPointerMeta{mB7}))
			gotB, ok, err = idx.GetPointerMeta(ptrB.Scope.L4, ptrB.PointerHash(), 7, nil)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, int64(99), gotB.ColdCount)

			// ListPointerMetaByScope validation, L1..L3 filtering, and exact pagination.
			_, _, err = idx.ListPointerMetaByScope(ColdPointerListOptions{ScopeL4: ptrA.Scope.L4, Limit: 0}, 7, nil)
			require.ErrorIs(t, err, ErrColdIndexInvalidArg)
			_, _, err = idx.ListPointerMetaByScope(ColdPointerListOptions{ScopeL4: ptrA.Scope.L4, Limit: 10, ScopeLevel: 99}, 7, nil)
			require.ErrorIs(t, err, ErrColdIndexInvalidArg)

			// Filter L4=100 + L3=3 returns only ptrA (not ptrB which has L3=4).
			filtered, hasMore, err := idx.ListPointerMetaByScope(ColdPointerListOptions{
				ScopeL4:     ptrA.Scope.L4,
				Limit:       10,
				ScopeFilter: ptrA.Scope,
				ScopeLevel:  queue.ScopeLevelL4,
			}, 7, nil)
			require.NoError(t, err)
			require.False(t, hasMore)
			require.Len(t, filtered, 1)
			require.Equal(t, ptrA, filtered[0].Pointer)

			// Pagination across 25 pointers in L4=300 with page size 7.
			l4Pag := makeTestScopeID(300)
			pagMetas := make([]ColdPointerMeta, 25)
			for i := range pagMetas {
				p := makeTestPointerKey(1, 2, 3, 300, 1, 10, uint64(i+1))
				pagMetas[i] = ColdPointerMeta{
					Pointer:     p,
					ColdCount:   int64(i + 1),
					StorageTier: ColdStorageTierPebble,
				}
			}
			require.NoError(t, idx.PutPointerMeta(8, pagMetas))

			var collected []ColdPointerMeta
			var cursor coldqueue.PointerHash
			hasCursor := false
			pages := 0
			for {
				page, more, lErr := idx.ListPointerMetaByScope(ColdPointerListOptions{
					ScopeL4:     l4Pag,
					HasCursor:   hasCursor,
					CursorAfter: cursor,
					Limit:       7,
				}, 8, nil)
				require.NoError(t, lErr)
				pages++
				collected = append(collected, page...)
				if !more {
					break
				}
				require.Len(t, page, 7)
				cursor = page[len(page)-1].PointerHash
				hasCursor = true
				require.Less(t, pages, 20)
			}
			require.Equal(t, 4, pages)
			require.Len(t, collected, 25)
			for i := 1; i < len(collected); i++ {
				require.True(t, collected[i-1].PointerHash.Compare(collected[i].PointerHash) < 0)
			}

			// DeletePointerMetaKeys physically removes ep <= 8 without reducing MaxWrittenEpoch.
			maxBefore := idx.MaxWrittenEpoch()
			require.Equal(t, uint64(8), maxBefore)
			require.NoError(t, idx.DeletePointerMetaKeys(8, []ColdPointerKeyRef{{ScopeL4: ptrOtherL4.Scope.L4, PointerHash: ptrOtherL4.PointerHash()}}, true))
			require.Equal(t, maxBefore, idx.MaxWrittenEpoch())
			_, ok, err = idx.GetPointerMeta(ptrOtherL4.Scope.L4, ptrOtherL4.PointerHash(), 8, nil)
			require.NoError(t, err)
			require.False(t, ok)

			// Explicit HasCursor=true with all-zero CursorAfter still returns pointers > 0.
			afterZero, _, err := idx.ListPointerMetaByScope(ColdPointerListOptions{
				ScopeL4:     l4Pag,
				HasCursor:   true,
				CursorAfter: coldqueue.PointerHash{},
				Limit:       5,
			}, 8, nil)
			require.NoError(t, err)
			require.Len(t, afterZero, 5)
			require.Equal(t, collected[0].PointerHash, afterZero[0].PointerHash)
		})
	}

	// Verify missing or mismatched 'h' returns ErrColdIndexCorrupt on BOTH PebbleColdIndex and MemColdIndex.
	t.Run("MissingOrMismatchedHashReturnsCorrupt", func(t *testing.T) {
		ptr := makeTestPointerKey(1, 2, 3, 555, 1, 10, 42)
		wrongPtr := makeTestPointerKey(1, 2, 3, 999, 1, 10, 42) // different L4 & PointerHash
		ptrHash := ptr.PointerHash()

		// 1. PebbleColdIndex
		pIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir: "/corrupt-hash-test",
			FS:  vfs.NewMem(),
		})
		require.NoError(t, err)
		defer func() { _ = pIdx.Close() }()

		require.NoError(t, pIdx.PutPointerMeta(1, []ColdPointerMeta{{Pointer: ptr, ColdCount: 1}}))
		// Delete 'h' directly to simulate missing 'h' for live 'p'.
		var hk [coldIdxHashKeyLen]byte
		encodeColdIdxHashKey(&hk, ptrHash, 1)
		require.NoError(t, pIdx.db.Delete(hk[:], pebble.NoSync))

		_, _, err = pIdx.GetPointerMeta(ptr.Scope.L4, ptrHash, 1, nil)
		require.ErrorIs(t, err, ErrColdIndexCorrupt)
		_, _, err = pIdx.ListPointerMetaByScope(ColdPointerListOptions{ScopeL4: ptr.Scope.L4, Limit: 10}, 1, nil)
		require.ErrorIs(t, err, ErrColdIndexCorrupt)

		// Write a mismatched 'h' value.
		var hv [coldIdxHashLiveValLen]byte
		require.NoError(t, pIdx.db.Set(hk[:], encodeColdIdxHashVal(&hv, wrongPtr, false), pebble.NoSync))
		_, _, err = pIdx.GetPointerMeta(ptr.Scope.L4, ptrHash, 1, nil)
		require.ErrorIs(t, err, ErrColdIndexCorrupt)
		_, _, err = pIdx.ListPointerMetaByScope(ColdPointerListOptions{ScopeL4: ptr.Scope.L4, Limit: 10}, 1, nil)
		require.ErrorIs(t, err, ErrColdIndexCorrupt)

		// 2. MemColdIndex
		mIdx := NewMemColdIndex()
		defer func() { _ = mIdx.Close() }()
		require.NoError(t, mIdx.PutPointerMeta(1, []ColdPointerMeta{{Pointer: ptr, ColdCount: 1}}))
		delete(mIdx.ptrKeys, ptrHash)
		_, _, err = mIdx.GetPointerMeta(ptr.Scope.L4, ptrHash, 1, nil)
		require.ErrorIs(t, err, ErrColdIndexCorrupt)
		_, _, err = mIdx.ListPointerMetaByScope(ColdPointerListOptions{ScopeL4: ptr.Scope.L4, Limit: 10}, 1, nil)
		require.ErrorIs(t, err, ErrColdIndexCorrupt)

		mIdx.ptrKeys[ptrHash] = map[uint64]memPtrKeyEntry{1: {ptr: wrongPtr}}
		_, _, err = mIdx.GetPointerMeta(ptr.Scope.L4, ptrHash, 1, nil)
		require.ErrorIs(t, err, ErrColdIndexCorrupt)
		_, _, err = mIdx.ListPointerMetaByScope(ColdPointerListOptions{ScopeL4: ptr.Scope.L4, Limit: 10}, 1, nil)
		require.ErrorIs(t, err, ErrColdIndexCorrupt)
	})
}

func TestColdIndexV2_ShallowFIFO_OrderingBoundsAndMutationFence(t *testing.T) {
	sharedCache := pebble.NewCache(4 << 20)
	defer sharedCache.Unref()

	for _, b := range coldIndexBackends(sharedCache) {
		t.Run(b.name, func(t *testing.T) {
			idx := b.open(t)
			ptr := makeTestPointerKey(1, 1, 1, 77, 1, 1, 1)
			ptrHash := ptr.PointerHash()

			// 1. Equal-AtMS items across separate appends + signed int64 extremes.
			itMin := makeTestShallowItem(ptr, coldqueue.LaneNormal, "at-min", 1, math.MinInt64, 1, 0, "min")
			itNeg := makeTestShallowItem(ptr, coldqueue.LaneNormal, "at-neg", 1, -1, 2, 0, "neg")
			itZero := makeTestShallowItem(ptr, coldqueue.LaneNormal, "at-zero", 1, 0, 3, 0, "zero")
			itEqA := makeTestShallowItem(ptr, coldqueue.LaneNormal, "eq-a", 1, 500, 4, 0, "a")
			itEqB := makeTestShallowItem(ptr, coldqueue.LaneNormal, "eq-b", 1, 500, 5, 0, "b")
			itEqC := makeTestShallowItem(ptr, coldqueue.LaneNormal, "eq-c", 1, 500, 6, 0, "c")
			itMax := makeTestShallowItem(ptr, coldqueue.LaneNormal, "at-max", 1, math.MaxInt64, 7, 0, "max")
			itPrio := makeTestShallowItem(ptr, coldqueue.LanePriority, "prio-1", 1, 500, 8, 0, "prio")

			// Append equal-AtMS items across separate calls/epochs in reverse ItemIDHash order.
			require.NoError(t, idx.PutShallowFIFO(1, []ShallowFIFOItem{itMax, itEqC, itZero, itPrio}))
			require.NoError(t, idx.PutShallowFIFO(2, []ShallowFIFOItem{itMin, itEqA, itNeg, itEqB}))

			// Mutating caller's input slice after write must not alias internal state.
			itZero.Item.Payload[0] ^= 0xff

			// Scan all normal lane items: must be strictly (AtMS ASC, ItemIDHash ASC).
			gotAll, err := idx.ScanShallowFIFO(ShallowFIFOScanOptions{
				PointerHash: ptrHash,
				Lane:        coldqueue.LaneNormal,
				Limit:       20,
			}, 2, nil)
			require.NoError(t, err)
			require.Len(t, gotAll, 7)
			require.Equal(t, int64(math.MinInt64), gotAll[0].Item.AtMS)
			require.Equal(t, int64(-1), gotAll[1].Item.AtMS)
			require.Equal(t, int64(0), gotAll[2].Item.AtMS)
			require.Equal(t, []byte("zero"), gotAll[2].Item.Payload)
			require.Equal(t, int64(500), gotAll[3].Item.AtMS)
			require.Equal(t, int64(500), gotAll[4].Item.AtMS)
			require.Equal(t, int64(500), gotAll[5].Item.AtMS)
			require.True(t, gotAll[3].Item.ItemIDHash.Less(gotAll[4].Item.ItemIDHash))
			require.True(t, gotAll[4].Item.ItemIDHash.Less(gotAll[5].Item.ItemIDHash))
			require.Equal(t, int64(math.MaxInt64), gotAll[6].Item.AtMS)

			// Mutating returned output slice must not alias internal state.
			gotAll[2].Item.Payload[0] ^= 0xff
			gotZeroOnly, err := idx.ScanShallowFIFO(ShallowFIFOScanOptions{
				PointerHash: ptrHash,
				Lane:        coldqueue.LaneNormal,
				HasFromMS:   true,
				FromMS:      0,
				HasUntilMS:  true,
				UntilMS:     0,
				Limit:       10,
			}, 2, nil)
			require.NoError(t, err)
			require.Len(t, gotZeroOnly, 1)
			require.Equal(t, []byte("zero"), gotZeroOnly[0].Item.Payload)

			// Inclusive extreme bounds and empty reversed range.
			gotExtremes, err := idx.ScanShallowFIFO(ShallowFIFOScanOptions{
				PointerHash: ptrHash,
				Lane:        coldqueue.LaneNormal,
				HasFromMS:   true,
				FromMS:      math.MinInt64,
				HasUntilMS:  true,
				UntilMS:     math.MaxInt64,
				Limit:       100,
			}, 2, nil)
			require.NoError(t, err)
			require.Len(t, gotExtremes, 7)

			gotEmpty, err := idx.ScanShallowFIFO(ShallowFIFOScanOptions{
				PointerHash: ptrHash,
				Lane:        coldqueue.LaneNormal,
				HasFromMS:   true,
				FromMS:      100,
				HasUntilMS:  true,
				UntilMS:     50,
				Limit:       10,
			}, 2, nil)
			require.NoError(t, err)
			require.Empty(t, gotEmpty)

			// Limit <= 0 and invalid lane validation.
			_, err = idx.ScanShallowFIFO(ShallowFIFOScanOptions{PointerHash: ptrHash, Lane: coldqueue.LaneNormal, Limit: 0}, 2, nil)
			require.ErrorIs(t, err, ErrColdIndexInvalidArg)
			_, err = idx.ScanShallowFIFO(ShallowFIFOScanOptions{PointerHash: ptrHash, Lane: coldqueue.LaneID(9), Limit: 10}, 2, nil)
			require.ErrorIs(t, err, ErrColdIndexInvalidArg)

			// 2. Queue size limits enforced before mutating state or MaxWrittenEpoch.
			badID := makeTestShallowItem(ptr, coldqueue.LaneNormal, "ok", 1, 1000, 9, 0, "p")
			badID.Item.ItemID = make([]byte, queue.MaxItemIDBytes+1)
			require.ErrorIs(t, idx.PutShallowFIFO(99, []ShallowFIFOItem{badID}), ErrColdIndexInvalidArg)
			require.Equal(t, uint64(2), idx.MaxWrittenEpoch())

			badCK := makeTestShallowItem(ptr, coldqueue.LaneNormal, "ok2", 1, 1000, 9, 0, "p")
			badCK.Item.ConstraintKeys = make([]byte, queue.MaxConstraintKeysBytes+1)
			require.ErrorIs(t, idx.PutShallowFIFO(99, []ShallowFIFOItem{badCK}), ErrColdIndexInvalidArg)
			require.Equal(t, uint64(2), idx.MaxWrittenEpoch())

			badPL := makeTestShallowItem(ptr, coldqueue.LaneNormal, "ok3", 1, 1000, 9, 0, "p")
			badPL.Item.Payload = make([]byte, queue.MaxItemPayloadBytes+1)
			require.ErrorIs(t, idx.PutShallowFIFO(99, []ShallowFIFOItem{badPL}), ErrColdIndexInvalidArg)
			require.Equal(t, uint64(2), idx.MaxWrittenEpoch())

			// 3. Write-time + read-time mutation fence (effectiveMutLSN = max(EnqueueLSN, LastMutLSN)).
			slotItemV1 := makeTestShallowItem(ptr, coldqueue.LanePriority, "fenced-item", 2, 2000, 10, 0, "v1")
			slotItemV2 := makeTestShallowItem(ptr, coldqueue.LanePriority, "fenced-item", 2, 2000, 10, 25, "v2")
			require.NoError(t, idx.PutShallowFIFO(3, []ShallowFIFOItem{slotItemV1}))
			require.NoError(t, idx.PutShallowFIFO(4, []ShallowFIFOItem{slotItemV2}))

			// Write-time collision guard: cannot write delete marker at same epoch 4 as live record!
			fKey := ShallowFIFOKey{
				PointerHash: ptrHash,
				Lane:        coldqueue.LanePriority,
				AtMS:        2000,
				ItemIDHash:  slotItemV1.Item.ItemIDHash,
				MaxMutLSN:   15,
			}
			require.ErrorIs(t, idx.MarkShallowFIFODeleted(4, []ShallowFIFOKey{fKey}), ErrColdIndexInvalidArg)

			// Strictly later retireEpoch=5 with MaxMutLSN=15 masks v1 (eff=10) but keeps v2 (eff=25)!
			require.NoError(t, idx.MarkShallowFIFODeleted(5, []ShallowFIFOKey{fKey}))

			// Cannot overwrite delete marker at ep=5 with a live record!
			require.ErrorIs(t, idx.PutShallowFIFO(5, []ShallowFIFOItem{slotItemV2}), ErrColdIndexInvalidArg)

			gotPrio, err := idx.ScanShallowFIFO(ShallowFIFOScanOptions{
				PointerHash: ptrHash,
				Lane:        coldqueue.LanePriority,
				HasFromMS:   true,
				FromMS:      2000,
				HasUntilMS:  true,
				UntilMS:     2000,
				Limit:       10,
			}, 5, nil)
			require.NoError(t, err)
			require.Len(t, gotPrio, 1)
			require.Equal(t, []byte("v2"), gotPrio[0].Item.Payload)
			require.Equal(t, uint64(25), gotPrio[0].Item.LastMutLSN)

			// If ep=4 is aborted, ep=5 marker (MaxMutLSN=15) masks v1 (eff=10) -> empty!
			gotMasked, err := idx.ScanShallowFIFO(ShallowFIFOScanOptions{
				PointerHash: ptrHash,
				Lane:        coldqueue.LanePriority,
				HasFromMS:   true,
				FromMS:      2000,
				HasUntilMS:  true,
				UntilMS:     2000,
				Limit:       10,
			}, 5, []EpochRange{{From: 4, To: 4}})
			require.NoError(t, err)
			require.Empty(t, gotMasked)

			// Retries at the same retireEpoch=6 preserve the broadest fence (including 0 = delete-all).
			fKey30 := fKey
			fKey30.MaxMutLSN = 30
			require.NoError(t, idx.MarkShallowFIFODeleted(6, []ShallowFIFOKey{fKey30}))
			// Retry with narrower MaxMutLSN=10 at same ep=6 must NOT narrow 30 -> 10!
			fKey10 := fKey
			fKey10.MaxMutLSN = 10
			require.NoError(t, idx.MarkShallowFIFODeleted(6, []ShallowFIFOKey{fKey10}))

			gotAfterRetry, err := idx.ScanShallowFIFO(ShallowFIFOScanOptions{
				PointerHash: ptrHash,
				Lane:        coldqueue.LanePriority,
				HasFromMS:   true,
				FromMS:      2000,
				HasUntilMS:  true,
				UntilMS:     2000,
				Limit:       10,
			}, 6, nil)
			require.NoError(t, err)
			require.Empty(t, gotAfterRetry, "narrow retry must not uncover v2 (eff=25)")

			// Retry with MaxMutLSN=0 (delete-all), then retry with MaxMutLSN=5 must keep delete-all!
			fKeyAll := fKey
			fKeyAll.MaxMutLSN = 0
			require.NoError(t, idx.MarkShallowFIFODeleted(6, []ShallowFIFOKey{fKeyAll}))
			fKey5 := fKey
			fKey5.MaxMutLSN = 5
			require.NoError(t, idx.MarkShallowFIFODeleted(6, []ShallowFIFOKey{fKey5}))

			// DeleteShallowFIFOKeys with narrow MaxMutLSN=15 strips ep=3 (v1) and ep=5 (marker 15),
			// while keeping ep=4 (v2, eff=25) and ep=6 (delete-all marker 0) and preserving MaxWrittenEpoch.
			require.NoError(t, idx.DeleteShallowFIFOKeys(6, []ShallowFIFOKey{fKey}))
			require.Equal(t, uint64(6), idx.MaxWrittenEpoch())

			// Under aborted=[6..6], v2 (ep=4) is still intact, whereas v1 (ep=3) was physically purged!
			gotAfterDel, err := idx.ScanShallowFIFO(ShallowFIFOScanOptions{
				PointerHash: ptrHash,
				Lane:        coldqueue.LanePriority,
				HasFromMS:   true,
				FromMS:      2000,
				HasUntilMS:  true,
				UntilMS:     2000,
				Limit:       10,
			}, 6, []EpochRange{{From: 6, To: 6}})
			require.NoError(t, err)
			require.Len(t, gotAfterDel, 1)
			require.Equal(t, []byte("v2"), gotAfterDel[0].Item.Payload)

			// Under maxValid=3, v1 was physically deleted.
			gotV1Gone, err := idx.ScanShallowFIFO(ShallowFIFOScanOptions{
				PointerHash: ptrHash,
				Lane:        coldqueue.LanePriority,
				HasFromMS:   true,
				FromMS:      2000,
				HasUntilMS:  true,
				UntilMS:     2000,
				Limit:       10,
			}, 3, nil)
			require.NoError(t, err)
			require.Empty(t, gotV1Gone)

			// Under maxValid=6 (no aborts), delete-all marker at ep=6 was preserved and still hides v2!
			gotStillHidden, err := idx.ScanShallowFIFO(ShallowFIFOScanOptions{
				PointerHash: ptrHash,
				Lane:        coldqueue.LanePriority,
				HasFromMS:   true,
				FromMS:      2000,
				HasUntilMS:  true,
				UntilMS:     2000,
				Limit:       10,
			}, 6, nil)
			require.NoError(t, err)
			require.Empty(t, gotStillHidden)
		})
	}
}

func TestColdIndexV2_WriteSpillBatch_AtomicMoveAndInvalidBatchNoOp(t *testing.T) {
	sharedCache := pebble.NewCache(4 << 20)
	defer sharedCache.Unref()

	for _, b := range coldIndexBackends(sharedCache) {
		t.Run(b.name, func(t *testing.T) {
			idx := b.open(t)
			ptr := makeTestPointerKey(1, 2, 3, 400, 1, 5, 9)
			ptrHash := ptr.PointerHash()

			// Epoch 1: seed item in LaneNormal @ AtMS=1000 across 'i'/'g', 'h'/'p', 'q'.
			oldQ := makeTestShallowItem(ptr, coldqueue.LaneNormal, "movable-1", 40, 1000, 10, 10, "p1")
			oldIdx := ColdIndexEntry{
				ItemIDHash:  oldQ.Item.ItemIDHash,
				GroupID:     oldQ.Item.GroupID,
				PointerHash: ptrHash,
				AtMS:        1000,
				EnqueueLSN:  10,
				MutLSN:      10,
				ItemID:      oldQ.Item.ItemID,
			}
			oldMeta := ColdPointerMeta{
				Pointer:          ptr,
				ColdCount:        1,
				ColdFloorMS:      1000,
				StorageTier:      ColdStorageTierPebble,
				ShallowFIFOBytes: 100,
			}
			require.NoError(t, idx.WriteSpillBatch(1, ColdSpillBatch{
				Items:        []ColdIndexEntry{oldIdx},
				PtrMetas:     []ColdPointerMeta{oldMeta},
				ShallowItems: []ShallowFIFOItem{oldQ},
			}))

			// Epoch 2: atomically move item from LaneNormal@1000 -> LanePriority@500.
			newQ := makeTestShallowItem(ptr, coldqueue.LanePriority, "movable-1", 40, 500, 10, 20, "p1-moved")
			newIdx := oldIdx
			newIdx.AtMS = 500
			newIdx.MutLSN = 20
			newMeta := oldMeta
			newMeta.ColdFloorMS = 500

			require.NoError(t, idx.WriteSpillBatch(2, ColdSpillBatch{
				Items:        []ColdIndexEntry{newIdx},
				PtrMetas:     []ColdPointerMeta{newMeta},
				ShallowItems: []ShallowFIFOItem{newQ},
				RetireShallowKeys: []ShallowFIFOKey{{
					PointerHash: ptrHash,
					Lane:        coldqueue.LaneNormal,
					AtMS:        1000,
					ItemIDHash:  oldQ.Item.ItemIDHash,
					MaxMutLSN:   10,
				}},
			}))

			// Live read at ep=2 sees ONLY the new slot in LanePriority and 0 in LaneNormal.
			norm2, err := idx.ScanShallowFIFO(ShallowFIFOScanOptions{PointerHash: ptrHash, Lane: coldqueue.LaneNormal, Limit: 10}, 2, nil)
			require.NoError(t, err)
			require.Empty(t, norm2)
			prio2, err := idx.ScanShallowFIFO(ShallowFIFOScanOptions{PointerHash: ptrHash, Lane: coldqueue.LanePriority, Limit: 10}, 2, nil)
			require.NoError(t, err)
			require.Len(t, prio2, 1)
			require.Equal(t, int64(500), prio2[0].Item.AtMS)
			require.Equal(t, []byte("p1-moved"), prio2[0].Item.Payload)
			meta2, ok, err := idx.GetPointerMeta(ptr.Scope.L4, ptrHash, 2, nil)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, int64(500), meta2.ColdFloorMS)

			// Aborting ep=2 restores ONLY the old slot in LaneNormal and 0 in LanePriority!
			aborted2 := []EpochRange{{From: 2, To: 2}}
			normAbort, err := idx.ScanShallowFIFO(ShallowFIFOScanOptions{PointerHash: ptrHash, Lane: coldqueue.LaneNormal, Limit: 10}, 2, aborted2)
			require.NoError(t, err)
			require.Len(t, normAbort, 1)
			require.Equal(t, int64(1000), normAbort[0].Item.AtMS)
			require.Equal(t, []byte("p1"), normAbort[0].Item.Payload)
			prioAbort, err := idx.ScanShallowFIFO(ShallowFIFOScanOptions{PointerHash: ptrHash, Lane: coldqueue.LanePriority, Limit: 10}, 2, aborted2)
			require.NoError(t, err)
			require.Empty(t, prioAbort)
			metaAbort, ok, err := idx.GetPointerMeta(ptr.Scope.L4, ptrHash, 2, aborted2)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, int64(1000), metaAbort.ColdFloorMS)

			// Invalid mixed batch at ep=9 must leave EVERY family and MaxWrittenEpoch unchanged!
			otherPtr := makeTestPointerKey(1, 2, 3, 401, 1, 5, 10)
			goodQ := makeTestShallowItem(otherPtr, coldqueue.LaneNormal, "good-in-bad-batch", 41, 700, 30, 30, "ok")
			badQ := makeTestShallowItem(otherPtr, coldqueue.LaneNormal, "oversized-in-bad-batch", 41, 701, 31, 31, "x")
			badQ.Item.Payload = make([]byte, queue.MaxItemPayloadBytes+1)

			err = idx.WriteSpillBatch(9, ColdSpillBatch{
				Items:        []ColdIndexEntry{{ItemIDHash: goodQ.Item.ItemIDHash, GroupID: goodQ.Item.GroupID, PointerHash: otherPtr.PointerHash(), AtMS: 700, EnqueueLSN: 30, MutLSN: 30, ItemID: goodQ.Item.ItemID}},
				PtrMetas:     []ColdPointerMeta{{Pointer: otherPtr, ColdCount: 1, StorageTier: ColdStorageTierPebble}},
				ShallowItems: []ShallowFIFOItem{goodQ, badQ},
			})
			require.ErrorIs(t, err, ErrColdIndexInvalidArg)
			require.Equal(t, uint64(2), idx.MaxWrittenEpoch())

			// Also test same-epoch collision with existing DB key at ep=2 inside a mixed batch.
			err = idx.WriteSpillBatch(2, ColdSpillBatch{
				PtrMetas: []ColdPointerMeta{{Pointer: otherPtr, ColdCount: 1, StorageTier: ColdStorageTierPebble}},
				RetireShallowKeys: []ShallowFIFOKey{{
					PointerHash: ptrHash,
					Lane:        coldqueue.LanePriority,
					AtMS:        500,
					ItemIDHash:  newQ.Item.ItemIDHash,
					MaxMutLSN:   0,
				}},
			})
			require.ErrorIs(t, err, ErrColdIndexInvalidArg)
			_, ok, err = idx.GetPointerMeta(otherPtr.Scope.L4, otherPtr.PointerHash(), 9, nil)
			require.NoError(t, err)
			require.False(t, ok)
			_, ok, err = idx.GetItem(goodQ.Item.ItemIDHash, 9, nil)
			require.NoError(t, err)
			require.False(t, ok)
			gotOtherQ, err := idx.ScanShallowFIFO(ShallowFIFOScanOptions{PointerHash: otherPtr.PointerHash(), Lane: coldqueue.LaneNormal, Limit: 10}, 9, nil)
			require.NoError(t, err)
			require.Empty(t, gotOtherQ)
		})
	}
}

func TestColdIndexV2_ScrubStep_EpochSealingSupersededAndPreScrubPin(t *testing.T) {
	sharedCache := pebble.NewCache(4 << 20)
	defer sharedCache.Unref()

	for _, b := range coldIndexBackends(sharedCache) {
		t.Run(b.name, func(t *testing.T) {
			idx := b.open(t)
			ptrLive := makeTestPointerKey(1, 1, 1, 800, 1, 1, 1)
			ptrDead := makeTestPointerKey(1, 1, 1, 800, 1, 1, 2)
			ptrRetired := makeTestPointerKey(1, 1, 1, 800, 1, 1, 3)

			// Multiple 'p'/'h' versions: ep=1, ep=2, ep=3(aborted), ep=4(committed cut), ep=6(future).
			require.NoError(t, idx.PutPointerMeta(1, []ColdPointerMeta{
				{Pointer: ptrLive, ColdCount: 10, StorageTier: ColdStorageTierPebble},
				{Pointer: ptrRetired, ColdCount: 5, StorageTier: ColdStorageTierPebble},
			}))
			require.NoError(t, idx.PutPointerMeta(2, []ColdPointerMeta{
				{Pointer: ptrLive, ColdCount: 8, StorageTier: ColdStorageTierPebble},
			}))
			require.NoError(t, idx.PutPointerMeta(3, []ColdPointerMeta{
				{Pointer: ptrLive, ColdCount: 999, StorageTier: ColdStorageTierODirect}, // aborted
			}))
			require.NoError(t, idx.PutPointerMeta(4, []ColdPointerMeta{
				{Pointer: ptrLive, ColdCount: 6, StorageTier: ColdStorageTierPebble},
			}))
			require.NoError(t, idx.MarkPointerMetaDeleted(4, []ColdPointerKeyRef{
				{ScopeL4: ptrRetired.Scope.L4, PointerHash: ptrRetired.PointerHash()},
			}, true))
			require.NoError(t, idx.PutPointerMeta(6, []ColdPointerMeta{
				{Pointer: ptrLive, ColdCount: 3, StorageTier: ColdStorageTierPebble},
			}))

			// 'q' items: live kept, superseded older version, aborted, retired, isDead, and above-cut.
			qLive1 := makeTestShallowItem(ptrLive, coldqueue.LaneNormal, "q-live", 1, 100, 1, 1, "old-live")
			qLive4 := makeTestShallowItem(ptrLive, coldqueue.LaneNormal, "q-live", 1, 100, 1, 4, "new-live")
			qDead := makeTestShallowItem(ptrDead, coldqueue.LaneNormal, "q-dead", 2, 200, 2, 2, "dead")
			qFut := makeTestShallowItem(ptrLive, coldqueue.LaneNormal, "q-fut", 1, 300, 3, 3, "fut")
			require.NoError(t, idx.PutShallowFIFO(1, []ShallowFIFOItem{qLive1, qDead}))
			require.NoError(t, idx.PutShallowFIFO(3, []ShallowFIFOItem{qLive1})) // aborted
			require.NoError(t, idx.PutShallowFIFO(4, []ShallowFIFOItem{qLive4}))
			require.NoError(t, idx.PutShallowFIFO(6, []ShallowFIFOItem{qFut}))

			// Pin an immutable snapshot BEFORE scrub!
			pinID, snapFiles, unpin, err := idx.PinSnapshotWithHandle()
			require.NoError(t, err)
			defer unpin()

			// Scrub up to durable cut maxEpoch=4 with aborted=[3..3].
			aborted := []EpochRange{{From: 3, To: 3}}
			var cur ColdIndexScrubCursor
			isDead := func(e ColdIndexEntry) bool {
				return e.PointerHash == ptrDead.PointerHash()
			}
			steps := 0
			totalDeleted := 0
			for {
				st, sErr := idx.ScrubStep(context.Background(), &cur, 2, 4, aborted, isDead)
				require.NoError(t, sErr)
				steps++
				totalDeleted += st.Deleted
				if st.Done {
					break
				}
				require.Less(t, steps, 100)
			}
			require.Equal(t, coldIdxScrubPhaseDone, cur.Phase)
			require.Greater(t, totalDeleted, 0)
			// MaxWrittenEpoch must stay at 6!
			require.Equal(t, uint64(6), idx.MaxWrittenEpoch())

			// Epoch sealing: writes at <= 4 must be rejected; writes at 7 must succeed.
			require.ErrorIs(t, idx.PutPointerMeta(4, []ColdPointerMeta{{Pointer: ptrLive, ColdCount: 1}}), ErrColdIndexInvalidArg)
			require.ErrorIs(t, idx.PutShallowFIFO(2, []ShallowFIFOItem{qLive4}), ErrColdIndexInvalidArg)
			require.ErrorIs(t, idx.PutBatch(4, []ColdIndexEntry{makeTestColdEntry("sealed", 1, 1, 1, 1, 1, 1, 1, 0, coldqueue.BlockTypeFIFODedicated, true, false)}), ErrColdIndexInvalidArg)
			require.NoError(t, idx.PutPointerMeta(7, []ColdPointerMeta{{Pointer: ptrLive, ColdCount: 2}}))

			// Oldest supported live read after scrub is maxEpoch=4:
			// p@1 and p@2 were physically reclaimed, so live read at ep=1 returns not found,
			// while live read at ep=4 returns p@4 (ColdCount=6) and ep=7 returns p@7 (ColdCount=2).
			_, ok, err := idx.GetPointerMeta(ptrLive.Scope.L4, ptrLive.PointerHash(), 1, nil)
			require.NoError(t, err)
			require.False(t, ok, "superseded p@1 must be physically reclaimed by scrub")

			got4, ok, err := idx.GetPointerMeta(ptrLive.Scope.L4, ptrLive.PointerHash(), 4, nil)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, int64(6), got4.ColdCount)

			got7, ok, err := idx.GetPointerMeta(ptrLive.Scope.L4, ptrLive.PointerHash(), 7, nil)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, int64(2), got7.ColdCount)

			// Retired ptrRetired and dead qDead are gone; qLive4 and qFut survive.
			_, ok, err = idx.GetPointerMeta(ptrRetired.Scope.L4, ptrRetired.PointerHash(), 7, nil)
			require.NoError(t, err)
			require.False(t, ok)

			gotDeadQ, err := idx.ScanShallowFIFO(ShallowFIFOScanOptions{PointerHash: ptrDead.PointerHash(), Lane: coldqueue.LaneNormal, Limit: 10}, 7, nil)
			require.NoError(t, err)
			require.Empty(t, gotDeadQ)

			gotLiveQ, err := idx.ScanShallowFIFO(ShallowFIFOScanOptions{PointerHash: ptrLive.PointerHash(), Lane: coldqueue.LaneNormal, Limit: 10}, 7, nil)
			require.NoError(t, err)
			require.Len(t, gotLiveQ, 2)
			require.Equal(t, []byte("new-live"), gotLiveQ[0].Item.Payload)
			require.Equal(t, []byte("fut"), gotLiveQ[1].Item.Payload)

			// Pre-scrub pinned snapshot installed into a fresh index STILL recovers p@1 and p@2!
			dst := b.open(t)
			transferColdIdxSnapshot(t, idx, pinID, snapFiles, dst)

			snapP1, ok, err := dst.GetPointerMeta(ptrLive.Scope.L4, ptrLive.PointerHash(), 1, nil)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, int64(10), snapP1.ColdCount)

			snapP2, ok, err := dst.GetPointerMeta(ptrLive.Scope.L4, ptrLive.PointerHash(), 2, nil)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, int64(8), snapP2.ColdCount)
		})
	}
}

func transferColdIdxSnapshot(t *testing.T, src ColdIndex, pinID uint64, files []ColdIndexSnapshotFile, dst ColdIndex) {
	t.Helper()
	require.NoError(t, dst.WipeForInstall())
	buf := make([]byte, 4096)
	for _, f := range files {
		var off int64
		for {
			n, rErr := src.ReadSnapshotChunkForPin(pinID, f.Name, off, buf)
			if n > 0 {
				require.NoError(t, dst.WriteSnapshotChunk(f.Name, off, buf[:n]))
				off += int64(n)
			}
			if rErr == io.EOF {
				break
			}
			require.NoError(t, rErr)
		}
		require.NoError(t, dst.FinalizeSnapshotFile(f.Name, f.Checksum))
	}
	require.NoError(t, dst.CommitSnapshotInstall())
}

func TestColdIndexV2_PebbleCrashableVFS_AllCrashCuts(t *testing.T) {
	ctx := context.Background()
	const dir = "/crash-coldidx"

	ptr1 := makeTestPointerKey(1, 2, 3, 500, 1, 1, 1)
	ptr2 := makeTestPointerKey(1, 2, 3, 500, 1, 1, 2)
	ptr3 := makeTestPointerKey(1, 2, 3, 500, 1, 1, 3)

	makeBatch := func(ptr queue.PointerKey, id string, count int64, atMS int64, lsn uint64) ColdSpillBatch {
		q := makeTestShallowItem(ptr, coldqueue.LaneNormal, id, lsn, atMS, lsn, lsn, "pl-"+id)
		return ColdSpillBatch{
			Items: []ColdIndexEntry{{
				ItemIDHash:  q.Item.ItemIDHash,
				GroupID:     q.Item.GroupID,
				PointerHash: ptr.PointerHash(),
				AtMS:        atMS,
				EnqueueLSN:  lsn,
				MutLSN:      lsn,
				ItemID:      q.Item.ItemID,
			}},
			PtrMetas: []ColdPointerMeta{{
				Pointer:          ptr,
				ColdCount:        count,
				ColdFloorMS:      atMS,
				StorageTier:      ColdStorageTierPebble,
				ShallowFIFOBytes: 128,
			}},
			ShallowItems: []ShallowFIFOItem{q},
		}
	}

	// Cut 1: Unflushed mixed WriteSpillBatch lost on power loss.
	fs1 := vfs.NewCrashableMem()
	idx1, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: dir, FS: fs1, MemTableBytes: 2 << 20})
	require.NoError(t, err)
	b1 := makeBatch(ptr1, "item-ep1", 1, 1000, 10)
	require.NoError(t, idx1.WriteSpillBatch(1, b1))

	// Crash BEFORE Flush!
	crashed1 := fs1.CrashClone(vfs.CrashCloneCfg{UnsyncedDataPercent: 0})
	_ = idx1.Close()

	rec1, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: dir, FS: crashed1, MemTableBytes: 2 << 20})
	require.NoError(t, err)
	require.Equal(t, uint64(0), rec1.MaxWrittenEpoch())
	_, ok, err := rec1.GetItem(b1.Items[0].ItemIDHash, 1, nil)
	require.NoError(t, err)
	require.False(t, ok)
	_, ok, err = rec1.GetPointerMeta(ptr1.Scope.L4, ptr1.PointerHash(), 1, nil)
	require.NoError(t, err)
	require.False(t, ok)
	gotQ1, err := rec1.ScanShallowFIFO(ShallowFIFOScanOptions{PointerHash: ptr1.PointerHash(), Lane: coldqueue.LaneNormal, Limit: 10}, 1, nil)
	require.NoError(t, err)
	require.Empty(t, gotQ1)
	require.NoError(t, rec1.Close())

	// Cut 2: Flush ep=1 + commit 0x13 (committedEpoch=1), then Flush ep=2 WITHOUT 0x13 commit -> crash!
	fs2 := vfs.NewCrashableMem()
	idx2, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: dir, FS: fs2, MemTableBytes: 2 << 20})
	require.NoError(t, err)
	require.NoError(t, idx2.WriteSpillBatch(1, b1))
	require.NoError(t, idx2.RecordCommittedEpoch(1))
	require.NoError(t, idx2.Flush(ctx))

	b2 := makeBatch(ptr2, "item-ep2-uncommitted", 2, 2000, 20)
	require.NoError(t, idx2.WriteSpillBatch(2, b2))
	require.NoError(t, idx2.Flush(ctx)) // flushed to disk, but 0x13 did NOT commit ep=2

	crashed2 := fs2.CrashClone(vfs.CrashCloneCfg{UnsyncedDataPercent: 0})
	_ = idx2.Close()

	rec2, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: dir, FS: crashed2, MemTableBytes: 2 << 20})
	require.NoError(t, err)
	require.Equal(t, uint64(2), rec2.MaxWrittenEpoch())
	// Recovery detects MaxWrittenEpoch(2) > committedEpoch(1) => aborts [2..2], writes new epoch 3!
	aborted := []EpochRange{{From: 2, To: 2}}
	b3 := makeBatch(ptr3, "item-ep3-committed", 3, 3000, 30)
	require.NoError(t, rec2.WriteSpillBatch(3, b3))
	require.NoError(t, rec2.RecordCommittedEpoch(3))
	require.NoError(t, rec2.Flush(ctx))

	// Cut 3: Crash AFTER ep=3 flush + 0x13 commit.
	crashed3 := crashed2.CrashClone(vfs.CrashCloneCfg{UnsyncedDataPercent: 0})
	require.NoError(t, rec2.Close())

	rec3, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: dir, FS: crashed3, MemTableBytes: 2 << 20})
	require.NoError(t, err)
	defer func() { _ = rec3.Close() }()
	require.Equal(t, uint64(3), rec3.MaxWrittenEpoch())

	// ep=1 and ep=3 visible across all 5 families; aborted ep=2 stays completely invisible!
	for _, tc := range []struct {
		batch ColdSpillBatch
		want  bool
	}{
		{b1, true},
		{b2, false},
		{b3, true},
	} {
		it := tc.batch.Items[0]
		pm := tc.batch.PtrMetas[0]
		_, gotI, err := rec3.GetItem(it.ItemIDHash, 3, aborted)
		require.NoError(t, err)
		require.Equal(t, tc.want, gotI)

		gList, err := rec3.ItemsByGroup(it.GroupID, 3, aborted)
		require.NoError(t, err)
		require.Equal(t, tc.want, len(gList) == 1)

		_, gotH, err := rec3.GetPointerKey(pm.Pointer.PointerHash(), 3, aborted)
		require.NoError(t, err)
		require.Equal(t, tc.want, gotH)

		_, gotP, err := rec3.GetPointerMeta(pm.Pointer.Scope.L4, pm.Pointer.PointerHash(), 3, aborted)
		require.NoError(t, err)
		require.Equal(t, tc.want, gotP)

		gotQ, err := rec3.ScanShallowFIFO(ShallowFIFOScanOptions{PointerHash: pm.Pointer.PointerHash(), Lane: coldqueue.LaneNormal, Limit: 10}, 3, aborted)
		require.NoError(t, err)
		require.Equal(t, tc.want, len(gotQ) == 1)
	}
}

func TestColdIndexV2_FormatFixturesAndDowngradePolicy(t *testing.T) {
	ctx := context.Background()

	// 1. MemColdIndex V1 snapshot export/install clears stale maps on WipeForInstall
	//    and rejects unknown snapshot versions with ErrColdIndexCorrupt.
	t.Run("MemColdIndex_SnapshotRoundTripAndUnknownVersionGuard", func(t *testing.T) {
		v1Src := NewMemColdIndex()
		defer func() { _ = v1Src.Close() }()
		e1 := makeTestColdEntry("v1-item", 1, 10, 1000, 1, 1, 1, 1, 0, coldqueue.BlockTypeFIFODedicated, true, false)
		require.NoError(t, v1Src.PutBatch(1, []ColdIndexEntry{e1}))
		require.NoError(t, v1Src.RecordCommittedEpoch(1))

		pinID, files, unpin, err := v1Src.PinSnapshotWithHandle()
		require.NoError(t, err)
		defer unpin()
		rawSnap := make([]byte, files[0].Size)
		n, rErr := v1Src.ReadSnapshotChunkForPin(pinID, files[0].Name, 0, rawSnap)
		require.True(t, rErr == nil || rErr == io.EOF)
		require.Equal(t, int(files[0].Size), n)
		require.Equal(t, memColdIndexSnapVersionV1, rawSnap[4], "expected v1 snapshot format version")

		// Seed dst with 'h'/'p'/'q' data, then install clean snapshot -> WipeForInstall must clear all maps!
		dst := NewMemColdIndex()
		defer func() { _ = dst.Close() }()
		stalePtr := makeTestPointerKey(1, 1, 1, 900, 1, 1, 1)
		staleQ := makeTestShallowItem(stalePtr, coldqueue.LaneNormal, "stale-q", 9, 900, 9, 9, "stale")
		require.NoError(t, dst.WriteSpillBatch(5, ColdSpillBatch{
			PtrMetas:     []ColdPointerMeta{{Pointer: stalePtr, ColdCount: 1, StorageTier: ColdStorageTierPebble}},
			ShallowItems: []ShallowFIFOItem{staleQ},
		}))

		transferColdIdxSnapshot(t, v1Src, pinID, files, dst)
		gotE1, ok, err := dst.GetItem(e1.ItemIDHash, 1, nil)
		require.NoError(t, err)
		require.True(t, ok)
		assertColdEntryEqual(t, e1, gotE1, 1, true)

		_, ok, err = dst.GetPointerKey(stalePtr.PointerHash(), 99, nil)
		require.NoError(t, err)
		require.False(t, ok, "WipeForInstall must clear stale 'h' map")
		_, ok, err = dst.GetPointerMeta(stalePtr.Scope.L4, stalePtr.PointerHash(), 99, nil)
		require.NoError(t, err)
		require.False(t, ok, "WipeForInstall must clear stale 'p' map")
		gotStaleQ, err := dst.ScanShallowFIFO(ShallowFIFOScanOptions{PointerHash: stalePtr.PointerHash(), Lane: coldqueue.LaneNormal, Limit: 10}, 99, nil)
		require.NoError(t, err)
		require.Empty(t, gotStaleQ, "WipeForInstall must clear stale 'q' map")

		// Unknown snapshot format version (with valid CRC32C) must be rejected with ErrColdIndexCorrupt.
		badVerSnap := bytes.Clone(rawSnap)
		badVerSnap[4] = 99
		binary.LittleEndian.PutUint32(badVerSnap[len(badVerSnap)-4:], crc32.Checksum(badVerSnap[:len(badVerSnap)-4], memColdIndexCRC32Table))
		_, err = decodeMemColdIndexSnapshot(badVerSnap)
		require.ErrorIs(t, err, ErrColdIndexCorrupt)
		badDst := NewMemColdIndex()
		defer func() { _ = badDst.Close() }()
		require.NoError(t, badDst.WipeForInstall())
		require.NoError(t, badDst.WriteSnapshotChunk(files[0].Name, 0, badVerSnap))
		require.NoError(t, badDst.FinalizeSnapshotFile(files[0].Name, crc32.Checksum(badVerSnap, memColdIndexCRC32Table)))
		require.ErrorIs(t, badDst.CommitSnapshotInstall(), ErrColdIndexCorrupt)
	})

	// 2. PebbleColdIndex persists V1 25-byte 'm' metadata and rejects unknown
	//    comparers, unknown format versions, and corrupt metadata widths on open.
	t.Run("PebbleColdIndex_V1FormatAndUnknownVersionRejection", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "pebble-v1-guard")
		e1 := makeTestColdEntry("pebble-v1-item", 1, 20, 2000, 5, 5, 1, 1, 0, coldqueue.BlockTypeFIFODedicated, true, false)
		ptr := makeTestPointerKey(1, 2, 3, 600, 1, 2, 3)
		qItem := makeTestShallowItem(ptr, coldqueue.LaneNormal, "v1-q-item", 2, 3000, 6, 6, "v1-payload")

		idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: dir})
		require.NoError(t, err)
		require.NoError(t, idx.WriteSpillBatch(2, ColdSpillBatch{
			Items:        []ColdIndexEntry{e1},
			PtrMetas:     []ColdPointerMeta{{Pointer: ptr, ColdCount: 1, ColdFloorMS: 3000, StorageTier: ColdStorageTierPebble, ShallowFIFOBytes: 64}},
			ShallowItems: []ShallowFIFOItem{qItem},
		}))
		require.NoError(t, idx.RecordCommittedEpoch(2))
		require.NoError(t, idx.Flush(ctx))
		require.NoError(t, idx.Close())

		// Opening with a mismatched comparer name must fail inside pebble.Open.
		otherCmp := *coldIndexComparer
		otherCmp.Name = "statestore.queue.coldidx/v99"
		badDB, openErr := pebble.Open(dir, &pebble.Options{
			Comparer:           &otherCmp,
			DisableWAL:         true,
			FormatMajorVersion: pebble.FormatNewest,
			Logger:             quietColdIndexLogger{},
		})
		require.Error(t, openErr, "mismatched comparer must be rejected inside pebble.Open")
		if badDB != nil {
			_ = badDB.Close()
		}

		// Inspect raw 'm' key: must be 25-byte V1 format.
		rawDB, err := pebble.Open(dir, &pebble.Options{Comparer: coldIndexComparer, DisableWAL: true, Logger: quietColdIndexLogger{}})
		require.NoError(t, err)
		mVal, closer, err := rawDB.Get(coldIdxMetaKey)
		require.NoError(t, err)
		require.Len(t, mVal, coldIdxMetaValLen)
		require.Equal(t, coldIdxFormatV1, mVal[16])
		origMeta := bytes.Clone(mVal)
		require.NoError(t, closer.Close())

		// Mutate FormatVersion to 99 -> OpenPebbleColdIndex must reject with ErrColdIndexCorrupt.
		badVerMeta := bytes.Clone(origMeta)
		badVerMeta[16] = 99
		require.NoError(t, rawDB.Set(coldIdxMetaKey, badVerMeta, pebble.NoSync))
		require.NoError(t, rawDB.Flush())
		require.NoError(t, rawDB.Close())

		_, openErr = OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: dir})
		require.ErrorIs(t, openErr, ErrColdIndexCorrupt)

		// Truncated 16-byte 'm' metadata must be rejected with ErrColdIndexCorrupt.
		rawDB, err = pebble.Open(dir, &pebble.Options{Comparer: coldIndexComparer, DisableWAL: true, Logger: quietColdIndexLogger{}})
		require.NoError(t, err)
		require.NoError(t, rawDB.Set(coldIdxMetaKey, origMeta[:16], pebble.NoSync))
		require.NoError(t, rawDB.Flush())
		require.NoError(t, rawDB.Close())

		_, openErr = OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: dir})
		require.ErrorIs(t, openErr, ErrColdIndexCorrupt)

		// Restore valid meta and verify all data remains readable.
		rawDB, err = pebble.Open(dir, &pebble.Options{Comparer: coldIndexComparer, DisableWAL: true, Logger: quietColdIndexLogger{}})
		require.NoError(t, err)
		require.NoError(t, rawDB.Set(coldIdxMetaKey, origMeta, pebble.NoSync))
		require.NoError(t, rawDB.Flush())
		require.NoError(t, rawDB.Close())

		idxReopen, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: dir})
		require.NoError(t, err)
		defer func() { _ = idxReopen.Close() }()
		gotE1, ok, err := idxReopen.GetItem(e1.ItemIDHash, 2, nil)
		require.NoError(t, err)
		require.True(t, ok)
		assertColdEntryEqual(t, e1, gotE1, 2, true)
		gotQ, err := idxReopen.ScanShallowFIFO(ShallowFIFOScanOptions{PointerHash: ptr.PointerHash(), Lane: coldqueue.LaneNormal, Limit: 10}, 2, nil)
		require.NoError(t, err)
		require.Len(t, gotQ, 1)
		require.Equal(t, []byte("v1-payload"), gotQ[0].Item.Payload)
	})
}

func TestColdIndexV2_ShardTwoFamilySnapshotInstall(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))

	openPair := func(prefix string) (*Shard, *PebbleColdIndex, func()) {
		walFS := sim.NewSimFS(sim.NewRand(101))
		coldFS := sim.NewSimFS(sim.NewRand(202))
		coldFS.SetRequireAlignedIO(coldqueue.PageSize)

		w, err := wal.Open(walFS)
		require.NoError(t, err)
		c, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: false})
		require.NoError(t, err)
		idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           "/" + prefix + "-idx",
			FS:            vfs.NewMem(),
			MemTableBytes: 2 << 20,
		})
		require.NoError(t, err)

		sh, err := OpenShard(ctx, ShardOptions{
			ShardID:          1,
			VShard:           1,
			WAL:              w,
			Cold:             c,
			ColdIndex:        idx,
			Clock:            clk,
			AutoPersist:      true,
			AutoPersistInWAL: true,
			MaxKHot:          2,
			MinKHot:          2,
		})
		require.NoError(t, err)
		cleanup := func() {
			_ = sh.Close()
			_ = idx.Close()
			_ = c.Close()
			_ = w.Close()
		}
		return sh, idx, cleanup
	}

	srcShard, srcIdx, srcCleanup := openPair("src")
	defer srcCleanup()
	dstShard, dstIdx, dstCleanup := openPair("dst")
	defer dstCleanup()

	ptr := makeTestPointerKey(1, 1, 1, 700, 1, 1, 1)
	now := clk.NowMS()
	for i := range 6 {
		_, err := srcShard.Table().Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			GroupID: makeTestGroupID(uint64(i + 1)),
			ItemID:  []byte(fmt.Sprintf("twofam-item-%d", i)),
			AtMS:    now + int64(i),
			Payload: []byte("payload"),
		})
		require.NoError(t, err)
	}

	// Write matching v2 'h'/'p'/'q' entries at currentSpillEpoch before cutting 0x13 checkpoint.
	cutEp := srcShard.Table().currentSpillEpoch.Load()
	extraPtr := makeTestPointerKey(1, 1, 1, 701, 1, 1, 9)
	extraQ := makeTestShallowItem(extraPtr, coldqueue.LaneNormal, "twofam-q", 99, now+500, 1, 1, "twofam-shallow")
	require.NoError(t, srcIdx.WriteSpillBatch(cutEp, ColdSpillBatch{
		PtrMetas:     []ColdPointerMeta{{Pointer: extraPtr, ColdCount: 1, ColdFloorMS: now + 500, StorageTier: ColdStorageTierPebble, ShallowFIFOBytes: 64}},
		ShallowItems: []ShallowFIFOItem{extraQ},
	}))

	ckptLSN, err := srcShard.FlushAndCheckpoint(ctx)
	require.NoError(t, err)
	require.Greater(t, ckptLSN, uint64(0))
	committedEp := srcShard.Table().committedSpillEpoch.Load()
	require.GreaterOrEqual(t, committedEp, cutEp)

	// Pin full 2-family snapshot (SnapshotFamilyBlock + SnapshotFamilyAux).
	pinID, snapLSN, files, unpin, err := srcShard.PinSnapshotWithHandle(0)
	require.NoError(t, err)
	defer unpin()
	require.Greater(t, snapLSN, uint64(0))

	hasBlock := false
	hasAux := false
	for _, f := range files {
		if f.Family == SnapshotFamilyBlock {
			hasBlock = true
		}
		if f.Family == SnapshotFamilyAux {
			hasAux = true
		}
	}
	require.True(t, hasBlock && hasAux, "expected both Block and Aux snapshot families")

	// Mutate source's 'p'/'q' AFTER pinning to prove pinned snapshot isolation.
	postEp := srcShard.Table().currentSpillEpoch.Load() + 1
	require.NoError(t, srcIdx.MarkPointerMetaDeleted(postEp, []ColdPointerKeyRef{{ScopeL4: extraPtr.Scope.L4, PointerHash: extraPtr.PointerHash()}}, true))
	require.NoError(t, srcIdx.Flush(ctx))

	// Install BOTH families into dstShard and call ResetFromSnapshot.
	require.NoError(t, dstShard.WipeForInstall())
	buf := make([]byte, 16<<10)
	for _, f := range files {
		var off int64
		for {
			n, rErr := srcShard.ReadSnapshotChunkForPin(pinID, f.Family, f.Name, off, buf)
			if n > 0 {
				require.NoError(t, dstShard.WriteSnapshotChunk(f.Family, f.Name, off, buf[:n]))
				off += int64(n)
			}
			if rErr == io.EOF {
				break
			}
			require.NoError(t, rErr)
		}
		require.NoError(t, dstShard.FinalizeSnapshotFile(f.Family, f.Name, f.Checksum))
	}
	require.NoError(t, dstShard.ResetFromSnapshot(ctx, 1, snapLSN, 0x1234))

	// Verify BOTH the restored 0x13 queue state AND the pinned v2 'h'/'p'/'q' state on dst!
	require.Equal(t, int64(6), dstShard.Table().Stats().BacklogSize)
	dstCommitted := dstShard.Table().committedSpillEpoch.Load()
	require.Equal(t, committedEp, dstCommitted)

	gotMeta, ok, err := dstIdx.GetPointerMeta(extraPtr.Scope.L4, extraPtr.PointerHash(), dstCommitted, nil)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, extraPtr, gotMeta.Pointer)
	require.Equal(t, int64(1), gotMeta.ColdCount)

	gotQ, err := dstIdx.ScanShallowFIFO(ShallowFIFOScanOptions{PointerHash: extraPtr.PointerHash(), Lane: coldqueue.LaneNormal, Limit: 10}, dstCommitted, nil)
	require.NoError(t, err)
	require.Len(t, gotQ, 1)
	require.Equal(t, []byte("twofam-shallow"), gotQ[0].Item.Payload)
}

// TestColdIndexV2_AdversarialRegressions covers all findings and edge cases
// surfaced by adversarial review:
//   - Finding 1: Concurrent ScrubStep vs Flush / PinSnapshot / WriteSpillBatch / Reads
//   - Finding 2: PutBatch/MarkDeleted same-epoch collisions & MarkDeleted retry fence merge
//   - Finding 3: 'q' scrub must never resurrect older shadowed version when isDead kills newest
//   - Finding 4: DeleteKeys with finite MaxMutLSN preserves delete-all / broader markers
//   - Finding 5: scrubSealedEpoch persists across Pebble reopen AND snapshot install
//   - Edge cases: effectiveMutLSN with MaxMutLSN < EnqueueLSN, CursorAfter==all-0xFF,
//     ScopeLevel L1..L3 filtering, hasMore==false with trailing dead/filtered rows,
//     LanePriority boundary, Quarantine v2 reset, and corrupt 'm' / Mem v2 snapshots.
func TestColdIndexV2_AdversarialRegressions(t *testing.T) {
	sharedCache := pebble.NewCache(4 << 20)
	defer sharedCache.Unref()

	// Findings 2, 3, 4 + effectiveMutLSN + Quarantine + List/Scan edge cases across all 3 backends.
	for _, b := range coldIndexBackends(sharedCache) {
		t.Run(b.name, func(t *testing.T) {
			idx := b.open(t)
			ptr := makeTestPointerKey(10, 20, 30, 999, 1, 1, 1)
			ptrHash := ptr.PointerHash()

			// --- Finding 2: PutBatch & MarkDeleted same-epoch collisions + retry fence merge ---
			eV1 := makeTestColdEntry("f2-item", 1, 1, 1000, 10, 10, 1, 1, 0, coldqueue.BlockTypeFIFODedicated, true, false)
			eV2 := makeTestColdEntry("f2-item", 1, 1, 1000, 10, 30, 1, 2, 0, coldqueue.BlockTypeFIFODedicated, true, false)
			require.NoError(t, idx.PutBatch(1, []ColdIndexEntry{eV1}))
			require.NoError(t, idx.PutBatch(2, []ColdIndexEntry{eV2}))

			// Same-epoch MarkDeleted against live item at ep=2 must fail!
			require.ErrorIs(t, idx.MarkDeleted(2, []ColdIndexDeleteKey{{ItemIDHash: eV2.ItemIDHash, GroupID: eV2.GroupID, MaxMutLSN: 0}}), ErrColdIndexInvalidArg)

			// MarkDeleted at ep=3 with delete-all (0), then retry with narrower 15 must NOT narrow 0 -> 15!
			require.NoError(t, idx.MarkDeleted(3, []ColdIndexDeleteKey{{ItemIDHash: eV2.ItemIDHash, GroupID: eV2.GroupID, MaxMutLSN: 0}}))
			require.NoError(t, idx.MarkDeleted(3, []ColdIndexDeleteKey{{ItemIDHash: eV2.ItemIDHash, GroupID: eV2.GroupID, MaxMutLSN: 15}}))

			// Same-epoch PutBatch against delete marker at ep=3 must fail!
			require.ErrorIs(t, idx.PutBatch(3, []ColdIndexEntry{eV2}), ErrColdIndexInvalidArg)

			// Item must remain hidden at ep=3 (delete-all preserved!).
			_, ok, err := idx.GetItem(eV2.ItemIDHash, 3, nil)
			require.NoError(t, err)
			require.False(t, ok, "narrow MarkDeleted retry must not resurrect item masked by delete-all")

			// --- Finding 4: DeleteKeys with finite MaxMutLSN=15 must NOT strip ep=3 delete-all marker ---
			require.NoError(t, idx.DeleteKeys(3, []ColdIndexDeleteKey{{ItemIDHash: eV2.ItemIDHash, GroupID: eV2.GroupID, MaxMutLSN: 15}}))
			// ep=2 (MutLSN=30) still exists under aborted=[3..3], while ep=3 delete-all marker still hides it at ep=3!
			_, ok, err = idx.GetItem(eV2.ItemIDHash, 3, nil)
			require.NoError(t, err)
			require.False(t, ok, "DeleteKeys(MaxMutLSN=15) must preserve ep=3 delete-all marker")
			gotF4, ok, err := idx.GetItem(eV2.ItemIDHash, 3, []EpochRange{{From: 3, To: 3}})
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, uint64(30), gotF4.MutLSN)

			// --- effectiveMutLSN when LastMutLSN == 0 or LastMutLSN < EnqueueLSN ---
			qEnqOnly := makeTestShallowItem(ptr, coldqueue.LaneNormal, "enq-only", 2, 100, 20, 0, "enq20")
			qLowerMut := makeTestShallowItem(ptr, coldqueue.LaneNormal, "lower-mut", 2, 101, 20, 5, "enq20-low5")
			require.NoError(t, idx.PutShallowFIFO(4, []ShallowFIFOItem{qEnqOnly, qLowerMut}))
			// Delete marker with MaxMutLSN=15 (< EnqueueLSN=20) must NOT mask either item!
			require.NoError(t, idx.MarkShallowFIFODeleted(5, []ShallowFIFOKey{
				{PointerHash: ptrHash, Lane: coldqueue.LaneNormal, AtMS: 100, ItemIDHash: qEnqOnly.Item.ItemIDHash, MaxMutLSN: 15},
				{PointerHash: ptrHash, Lane: coldqueue.LaneNormal, AtMS: 101, ItemIDHash: qLowerMut.Item.ItemIDHash, MaxMutLSN: 15},
			}))
			gotEff, err := idx.ScanShallowFIFO(ShallowFIFOScanOptions{PointerHash: ptrHash, Lane: coldqueue.LaneNormal, Limit: 10}, 5, nil)
			require.NoError(t, err)
			require.Len(t, gotEff, 2, "MaxMutLSN=15 must not mask items with EnqueueLSN=20")

			// LanePriority scan when only LaneNormal has items must return empty (never bleed into LaneNormal!).
			gotPrioEmpty, err := idx.ScanShallowFIFO(ShallowFIFOScanOptions{PointerHash: ptrHash, Lane: coldqueue.LanePriority, Limit: 10}, 5, nil)
			require.NoError(t, err)
			require.Empty(t, gotPrioEmpty)

			// --- Finding 3: 'q' scrub must NOT resurrect older shadowed live copy when isDead kills newest ---
			qShadowV1 := makeTestShallowItem(ptr, coldqueue.LanePriority, "shadow-q", 3, 500, 10, 10, "stale-v1")
			qShadowV2 := makeTestShallowItem(ptr, coldqueue.LanePriority, "shadow-q", 3, 500, 10, 40, "dead-v2")
			require.NoError(t, idx.PutShallowFIFO(6, []ShallowFIFOItem{qShadowV1}))
			require.NoError(t, idx.PutShallowFIFO(7, []ShallowFIFOItem{qShadowV2}))

			var cur ColdIndexScrubCursor
			// Predicate kills ONLY V2 (MutLSN==40), returning false for V1 (MutLSN==10).
			isDeadNewestOnly := func(e ColdIndexEntry) bool {
				return e.ItemIDHash == qShadowV2.Item.ItemIDHash && e.MutLSN == 40
			}
			for {
				st, sErr := idx.ScrubStep(context.Background(), &cur, 1, 7, nil, isDeadNewestOnly)
				require.NoError(t, sErr)
				if st.Done {
					break
				}
			}
			gotAfterShadowScrub, err := idx.ScanShallowFIFO(ShallowFIFOScanOptions{PointerHash: ptrHash, Lane: coldqueue.LanePriority, Limit: 10}, 7, nil)
			require.NoError(t, err)
			require.Empty(t, gotAfterShadowScrub, "stale shadowed V1 must NOT be resurrected when isDead kills newest V2")

			// --- Finding 5: scrubSealedEpoch persists across snapshot install ---
			pinID, snapFiles, unpin, err := idx.PinSnapshotWithHandle()
			require.NoError(t, err)
			defer unpin()
			dst := b.open(t)
			transferColdIdxSnapshot(t, idx, pinID, snapFiles, dst)
			require.ErrorIs(t, dst.PutPointerMeta(7, []ColdPointerMeta{{Pointer: ptr, ColdCount: 1}}), ErrColdIndexInvalidArg, "scrubSealedEpoch=7 must persist across snapshot install")
			require.NoError(t, dst.PutPointerMeta(8, []ColdPointerMeta{{Pointer: ptr, ColdCount: 1}}))

			// --- ListPointerMetaByScope: CursorAfter==all-0xFF, L1/L2/L3 filters, exact hasMore with trailing deleted/filtered ---
			l4Edge := makeTestScopeID(888)
			pL1A := makeTestPointerKey(1, 10, 100, 888, 1, 1, 1)
			pL1B := makeTestPointerKey(2, 20, 200, 888, 1, 1, 2)
			pDel := makeTestPointerKey(1, 10, 100, 888, 1, 1, 3)
			require.NoError(t, dst.PutPointerMeta(9, []ColdPointerMeta{
				{Pointer: pL1A, ColdCount: 1},
				{Pointer: pL1B, ColdCount: 1},
				{Pointer: pDel, ColdCount: 1},
			}))
			require.NoError(t, dst.MarkPointerMetaDeleted(10, []ColdPointerKeyRef{{ScopeL4: l4Edge, PointerHash: pDel.PointerHash()}}, false))

			// ScopeLevelL1=1 matches ONLY pL1A (pL1B has L1=2, pDel is deleted) => Limit=1 returns hasMore=false!
			gotL1, more, err := dst.ListPointerMetaByScope(ColdPointerListOptions{
				ScopeL4:     l4Edge,
				Limit:       1,
				ScopeFilter: queue.ScopePath{L1: makeTestScopeID(1)},
				ScopeLevel:  queue.ScopeLevelL1,
			}, 10, nil)
			require.NoError(t, err)
			require.False(t, more, "hasMore must be false when only filtered/deleted pointers trail")
			require.Len(t, gotL1, 1)
			require.Equal(t, pL1A, gotL1[0].Pointer)

			// CursorAfter == all-0xFF returns empty, hasMore=false cleanly.
			var allFF coldqueue.PointerHash
			for i := range allFF {
				allFF[i] = 0xff
			}
			gotFF, moreFF, err := dst.ListPointerMetaByScope(ColdPointerListOptions{
				ScopeL4:     l4Edge,
				HasCursor:   true,
				CursorAfter: allFF,
				Limit:       10,
			}, 10, nil)
			require.NoError(t, err)
			require.False(t, moreFF)
			require.Empty(t, gotFF)

			// --- Quarantine resets v2 state and scrubSealedEpoch ---
			if qIdx, ok := dst.(interface {
				Quarantine(uint64, time.Time, slog.Level, ...any) error
			}); ok {
				require.NoError(t, qIdx.Quarantine(1, time.Now(), slog.LevelInfo))
				require.Equal(t, uint64(0), dst.MaxWrittenEpoch())
			}
		})
	}

	// Finding 5: PebbleDisk scrubSealedEpoch persists across Flush + Close + Reopen!
	t.Run("PebbleDisk_ScrubSealedEpochPersistsAcrossReopen", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "sealed-reopen")
		idx1, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: dir})
		require.NoError(t, err)
		ptr := makeTestPointerKey(1, 1, 1, 111, 1, 1, 1)
		require.NoError(t, idx1.PutPointerMeta(1, []ColdPointerMeta{{Pointer: ptr, ColdCount: 5}}))
		require.NoError(t, idx1.PutPointerMeta(4, []ColdPointerMeta{{Pointer: ptr, ColdCount: 2}}))

		var cur ColdIndexScrubCursor
		for {
			st, sErr := idx1.ScrubStep(context.Background(), &cur, 10, 4, nil, nil)
			require.NoError(t, sErr)
			if st.Done {
				break
			}
		}
		require.NoError(t, idx1.Flush(context.Background()))
		require.NoError(t, idx1.Close())

		idx2, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: dir})
		require.NoError(t, err)
		defer func() { _ = idx2.Close() }()
		require.ErrorIs(t, idx2.PutPointerMeta(4, []ColdPointerMeta{{Pointer: ptr, ColdCount: 1}}), ErrColdIndexInvalidArg)
		require.NoError(t, idx2.PutPointerMeta(5, []ColdPointerMeta{{Pointer: ptr, ColdCount: 1}}))
	})

	// Finding 1: Concurrent ScrubStep + WriteSpillBatch + Flush + PinSnapshotWithHandle + Reads under -race.
	t.Run("PebbleMemFS_ConcurrentScrubFlushPinAndWrites", func(t *testing.T) {
		ctx := context.Background()
		idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           "/concurrent-scrub",
			FS:            vfs.NewMem(),
			Cache:         sharedCache,
			MemTableBytes: 1 << 20,
		})
		require.NoError(t, err)
		defer func() { _ = idx.Close() }()

		const numPtrs = 20
		ptrs := make([]queue.PointerKey, numPtrs)
		for i := range ptrs {
			ptrs[i] = makeTestPointerKey(1, 1, 1, 500, 1, 1, uint64(i+1))
		}
		// Seed epochs 1..4 so ScrubStep(maxEpoch=4) has real deletions to apply.
		for ep := uint64(1); ep <= 4; ep++ {
			metas := make([]ColdPointerMeta, numPtrs)
			qs := make([]ShallowFIFOItem, numPtrs)
			for i, p := range ptrs {
				metas[i] = ColdPointerMeta{Pointer: p, ColdCount: int64(10 - ep), StorageTier: ColdStorageTierPebble}
				qs[i] = makeTestShallowItem(p, coldqueue.LaneNormal, fmt.Sprintf("it-%d", i), uint64(i+1), int64(100+i), ep, ep, "pl")
			}
			require.NoError(t, idx.WriteSpillBatch(ep, ColdSpillBatch{PtrMetas: metas, ShallowItems: qs}))
		}
		require.NoError(t, idx.Flush(ctx))

		var wg sync.WaitGroup
		wg.Add(4)
		// Goroutine 1: scrub <= 4 in small steps.
		go func() {
			defer wg.Done()
			var cur ColdIndexScrubCursor
			for {
				st, sErr := idx.ScrubStep(ctx, &cur, 3, 4, nil, nil)
				require.NoError(t, sErr)
				if st.Done {
					break
				}
			}
		}()
		// Goroutine 2: concurrent writes at epochs > 4.
		go func() {
			defer wg.Done()
			for ep := uint64(5); ep <= 15; ep++ {
				p := ptrs[int(ep)%numPtrs]
				require.NoError(t, idx.WriteSpillBatch(ep, ColdSpillBatch{
					PtrMetas: []ColdPointerMeta{{Pointer: p, ColdCount: 1, StorageTier: ColdStorageTierPebble}},
				}))
			}
		}()
		// Goroutine 3: concurrent Flush + PinSnapshotWithHandle.
		go func() {
			defer wg.Done()
			for range 5 {
				require.NoError(t, idx.Flush(ctx))
				_, _, unpin, pErr := idx.PinSnapshotWithHandle()
				require.NoError(t, pErr)
				unpin()
			}
		}()
		// Goroutine 4: concurrent GetPointerMeta / ListPointerMetaByScope / ScanShallowFIFO.
		go func() {
			defer wg.Done()
			for range 15 {
				_, _, gErr := idx.GetPointerMeta(ptrs[0].Scope.L4, ptrs[0].PointerHash(), 15, nil)
				require.NoError(t, gErr)
				_, _, lErr := idx.ListPointerMetaByScope(ColdPointerListOptions{ScopeL4: ptrs[0].Scope.L4, Limit: 5}, 15, nil)
				require.NoError(t, lErr)
				_, sErr := idx.ScanShallowFIFO(ShallowFIFOScanOptions{PointerHash: ptrs[0].PointerHash(), Lane: coldqueue.LaneNormal, Limit: 5}, 15, nil)
				require.NoError(t, sErr)
			}
		}()
		wg.Wait()
	})

	// Corrupt 'm' lengths / unsupported format version rejected cleanly.
	t.Run("Pebble_CorruptMetaRejected", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			val  []byte
		}{
			{"len15", make([]byte, 15)},
			{"len17_legacy_short_v2", make([]byte, 17)},
			{"len25_bad_ver", func() []byte { b := make([]byte, 25); b[16] = 99; return b }()},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir := filepath.Join(t.TempDir(), tc.name)
				raw, err := pebble.Open(dir, &pebble.Options{Comparer: coldIndexComparer, DisableWAL: true, Logger: quietColdIndexLogger{}})
				require.NoError(t, err)
				require.NoError(t, raw.Set(coldIdxMetaKey, tc.val, pebble.NoSync))
				require.NoError(t, raw.Flush())
				require.NoError(t, raw.Close())

				_, err = OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: dir})
				require.ErrorIs(t, err, ErrColdIndexCorrupt)
			})
		}
	})

	// Duplicate ItemIDHash with conflicting GroupIDs in WriteSpillBatch rejected atomically.
	t.Run("WriteSpillBatch_ConflictingDuplicateItemGroupRejected", func(t *testing.T) {
		idx := NewMemColdIndex()
		defer func() { _ = idx.Close() }()
		e1 := makeTestColdEntry("dup-id", 1, 1, 100, 1, 1, 1, 1, 0, coldqueue.BlockTypeFIFODedicated, true, false)
		e2 := makeTestColdEntry("dup-id", 2, 1, 100, 1, 1, 1, 1, 0, coldqueue.BlockTypeFIFODedicated, true, false)
		require.ErrorIs(t, idx.WriteSpillBatch(1, ColdSpillBatch{Items: []ColdIndexEntry{e1, e2}}), ErrColdIndexInvalidArg)
		require.Equal(t, uint64(0), idx.MaxWrittenEpoch())
	})

	// P1 #1: Scrub must preserve an older 'q' version with strictly higher effMut
	// that a later finite retirement fence can expose (exact equivalence with unscrubbed DB).
	t.Run("ScrubPreservesHigherMutLSNForLaterFence", func(t *testing.T) {
		for _, b := range coldIndexBackends(sharedCache) {
			t.Run(b.name, func(t *testing.T) {
				idx := b.open(t)
				ptr := makeTestPointerKey(1, 1, 1, 710, 1, 1, 1)
				ptrHash := ptr.PointerHash()

				qHigh := makeTestShallowItem(ptr, coldqueue.LaneNormal, "fence-order", 1, 1000, 100, 100, "mut-100")
				qLow := makeTestShallowItem(ptr, coldqueue.LaneNormal, "fence-order", 1, 1000, 50, 50, "mut-50")
				require.NoError(t, idx.PutShallowFIFO(1, []ShallowFIFOItem{qHigh}))
				require.NoError(t, idx.PutShallowFIFO(2, []ShallowFIFOItem{qLow}))

				// Scrub through epoch 2.
				var cur ColdIndexScrubCursor
				for {
					st, sErr := idx.ScrubStep(context.Background(), &cur, 10, 2, nil, nil)
					require.NoError(t, sErr)
					if st.Done {
						break
					}
				}

				// Retire at epoch 3 capped at MaxMutLSN=50 -> must STILL expose the ep=1 MutLSN=100 copy!
				require.NoError(t, idx.MarkShallowFIFODeleted(3, []ShallowFIFOKey{{
					PointerHash: ptrHash,
					Lane:        coldqueue.LaneNormal,
					AtMS:        1000,
					ItemIDHash:  qHigh.Item.ItemIDHash,
					MaxMutLSN:   50,
				}}))
				got, err := idx.ScanShallowFIFO(ShallowFIFOScanOptions{PointerHash: ptrHash, Lane: coldqueue.LaneNormal, Limit: 10}, 3, nil)
				require.NoError(t, err)
				require.Len(t, got, 1, "older higher-MutLSN copy must survive scrub and be exposed by narrow fence")
				require.Equal(t, []byte("mut-100"), got[0].Item.Payload)
				require.Equal(t, uint64(100), got[0].Item.LastMutLSN)
			})
		}
	})

	// P2 #3: Mismatched ScopeL4 with includeHash=true must be rejected before
	// retiring or deleting either 'p' or 'h', preventing orphaned live 'p' records.
	t.Run("MismatchedScopeL4CannotOrphanHashOnRetireOrPurge", func(t *testing.T) {
		for _, b := range coldIndexBackends(sharedCache) {
			t.Run(b.name, func(t *testing.T) {
				idx := b.open(t)
				realPtr := makeTestPointerKey(1, 1, 1, 720, 1, 1, 1)
				wrongScope := makeTestScopeID(9999)
				wrongRef := ColdPointerKeyRef{ScopeL4: wrongScope, PointerHash: realPtr.PointerHash()}

				require.NoError(t, idx.PutPointerMeta(1, []ColdPointerMeta{{
					Pointer:     realPtr,
					ColdCount:   5,
					StorageTier: ColdStorageTierPebble,
				}}))

				// MarkPointerMetaDeleted with wrong ScopeL4 + includeHash=true must fail atomically.
				require.ErrorIs(t, idx.MarkPointerMetaDeleted(2, []ColdPointerKeyRef{wrongRef}, true), ErrColdIndexInvalidArg)
				require.Equal(t, uint64(1), idx.MaxWrittenEpoch())

				// DeletePointerMetaKeys with wrong ScopeL4 + includeHash=true must fail atomically.
				require.ErrorIs(t, idx.DeletePointerMetaKeys(1, []ColdPointerKeyRef{wrongRef}, true), ErrColdIndexInvalidArg)

				// Real pointer under real ScopeL4 must remain 100% readable (no ErrColdIndexCorrupt!).
				got, ok, err := idx.GetPointerMeta(realPtr.Scope.L4, realPtr.PointerHash(), 2, nil)
				require.NoError(t, err)
				require.True(t, ok)
				require.Equal(t, realPtr, got.Pointer)
				require.Equal(t, int64(5), got.ColdCount)

				// Canonical ref via ColdPointerKeyRefOf succeeds cleanly.
				canonRef := ColdPointerKeyRefOf(realPtr)
				require.NoError(t, idx.MarkPointerMetaDeleted(2, []ColdPointerKeyRef{canonRef}, true))
				_, ok, err = idx.GetPointerMeta(realPtr.Scope.L4, realPtr.PointerHash(), 2, nil)
				require.NoError(t, err)
				require.False(t, ok)
			})
		}
	})

	// Lock-free reader I/O (activeReadIO) + Snapshot atomicity under concurrent
	// DeletePointerMetaKeys(includeHash=true) and Close() draining.
	t.Run("PebbleMemFS_ConcurrentReadsDeleteAndCloseDrain", func(t *testing.T) {
		idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           "/concurrent-read-drain",
			FS:            vfs.NewMem(),
			Cache:         sharedCache,
			MemTableBytes: 1 << 20,
		})
		require.NoError(t, err)

		const numPtrs = 64
		ptrs := make([]queue.PointerKey, numPtrs)
		refs := make([]ColdPointerKeyRef, numPtrs)
		metas := make([]ColdPointerMeta, numPtrs)
		for i := range ptrs {
			ptrs[i] = makeTestPointerKey(1, 1, 1, 777, 1, 1, uint64(i+1))
			refs[i] = ColdPointerKeyRefOf(ptrs[i])
			metas[i] = ColdPointerMeta{
				Pointer:     ptrs[i],
				ColdCount:   1,
				StorageTier: ColdStorageTierPebble,
			}
		}
		require.NoError(t, idx.PutPointerMeta(1, metas))
		require.NoError(t, idx.Flush(context.Background()))

		scopeL4 := ptrs[0].Scope.L4
		stopCh := make(chan struct{})
		var wg sync.WaitGroup
		errCh := make(chan error, 8)

		for r := range 4 {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for i := 0; ; i++ {
					select {
					case <-stopCh:
						return
					default:
					}
					p := ptrs[(i+id)%numPtrs]
					if _, _, gErr := idx.GetPointerMeta(scopeL4, p.PointerHash(), 1, nil); gErr != nil {
						if gErr == ErrColdIndexClosed {
							return
						}
						select {
						case errCh <- fmt.Errorf("GetPointerMeta: %w", gErr):
						default:
						}
						return
					}
					if _, _, lErr := idx.ListPointerMetaByScope(ColdPointerListOptions{
						ScopeL4: scopeL4,
						Limit:   16,
					}, 1, nil); lErr != nil {
						if lErr == ErrColdIndexClosed {
							return
						}
						select {
						case errCh <- fmt.Errorf("ListPointerMetaByScope: %w", lErr):
						default:
						}
						return
					}
				}
			}(r)
		}

		// Concurrently purge half the pointers (both 'p' and 'h') one by one
		// while readers run; Snapshot atomicity must prevent any ErrColdIndexCorrupt.
		for i := 0; i < numPtrs/2; i++ {
			require.NoError(t, idx.DeletePointerMetaKeys(1, refs[i:i+1], true))
		}

		// Close while readers are still hammering activeReadIO; Close must drain
		// cleanly without racing or deadlocking.
		require.NoError(t, idx.Close())
		close(stopCh)
		wg.Wait()
		close(errCh)
		for rErr := range errCh {
			require.NoError(t, rErr)
		}
	})

	// Regression: WipeForInstall draining while ScrubStep holds activeIO and its
	// isDead callback reads the index (GetItem / GetPointerKey) must fail fast
	// with ErrColdIndexDraining instead of deadlocking.
	t.Run("PebbleMemFS_WipeForInstallDuringScrubCallbackReadDoesNotDeadlock", func(t *testing.T) {
		idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           "/scrub-callback-wipe-drain",
			FS:            vfs.NewMem(),
			Cache:         sharedCache,
			MemTableBytes: 1 << 20,
		})
		require.NoError(t, err)
		defer func() { _ = idx.Close() }()

		ptr := makeTestPointerKey(1, 1, 1, 778, 1, 1, 1)
		entry := makeTestColdEntry("item-drain-1", 1, 1, 1000, 1, 1, 1, 1, 0, coldqueue.BlockType(0x11), true, false)
		entry.PointerHash = ptr.PointerHash()
		require.NoError(t, idx.WriteSpillBatch(1, ColdSpillBatch{
			Items:    []ColdIndexEntry{entry},
			PtrMetas: []ColdPointerMeta{{Pointer: ptr, ColdCount: 1, StorageTier: ColdStorageTierPebble}},
		}))

		inCallback := make(chan struct{})
		wipeDraining := make(chan struct{})
		wipeDone := make(chan error, 1)
		var getItemErr, getPtrErr error

		go func() {
			<-inCallback
			wipeDone <- idx.WipeForInstall()
		}()

		go func() {
			<-inCallback
			// Wait until WipeForInstall has entered its drain loop.
			for !idx.drainingReadIO.Load() {
				time.Sleep(time.Millisecond)
			}
			close(wipeDraining)
		}()

		var cur ColdIndexScrubCursor
		scrubErrCh := make(chan error, 1)
		go func() {
			once := false
			_, sErr := idx.ScrubStep(context.Background(), &cur, 10, 1, nil, func(e ColdIndexEntry) bool {
				if !once {
					once = true
					close(inCallback)
					<-wipeDraining
					_, _, getItemErr = idx.GetItem(e.ItemIDHash, 1, nil)
					_, _, getPtrErr = idx.GetPointerKey(e.PointerHash, 1, nil)
				}
				return false
			})
			scrubErrCh <- sErr
		}()

		select {
		case sErr := <-scrubErrCh:
			require.NoError(t, sErr)
		case <-time.After(5 * time.Second):
			t.Fatal("deadlock: ScrubStep blocked while WipeForInstall was draining")
		}
		select {
		case wErr := <-wipeDone:
			require.NoError(t, wErr)
		case <-time.After(5 * time.Second):
			t.Fatal("deadlock: WipeForInstall blocked waiting for ScrubStep")
		}
		require.ErrorIs(t, getItemErr, ErrColdIndexDraining)
		require.ErrorIs(t, getPtrErr, ErrColdIndexDraining)
		require.NotEqual(t, shard.ClassFatalStorage, shard.Classify(ErrColdIndexDraining))
	})
}
