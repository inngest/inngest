package engine

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/stretchr/testify/require"
)

func TestColdIndexReady_AtomicWritesHeadMovementAndRollback(t *testing.T) {
	sharedCache := pebble.NewCache(4 << 20)
	defer sharedCache.Unref()

	for _, b := range coldIndexBackends(sharedCache) {
		t.Run(b.name, func(t *testing.T) {
			idx := b.open(t)

			ptrA := makeTestPointerKey(1, 10, 100, 1000, 1, 1, 1)
			ptrB := makeTestPointerKey(1, 10, 100, 1000, 1, 1, 2)
			ptrC := makeTestPointerKey(1, 10, 100, 1000, 1, 1, 3)
			scope := ptrA.Scope

			// Epoch 1: write ptrA at MinAtMS=2000 with ShallowTombSafeLSN in 'p', plus 's' and 'r'.
			require.NoError(t, idx.WriteSpillBatch(1, ColdSpillBatch{
				PtrMetas: []ColdPointerMeta{{
					Pointer:            ptrA,
					ColdCount:          4,
					ColdFloorMS:        2000,
					StorageTier:        ColdStorageTierPebble,
					ShallowFIFOBytes:   256,
					ShallowTombSafeLSN: 777,
				}},
				ReadyPtrs: []ColdReadyPtrEntry{{
					ScopeL4:     scope.L4,
					MinAtMS:     2000,
					PointerHash: ptrA.PointerHash(),
					ColdCount:   4,
				}},
				ReadyScopes: []ColdReadyScopeEntry{{
					Scope:   scope,
					MinAtMS: 2000,
				}},
			}))
			require.Equal(t, uint64(1), idx.MaxWrittenEpoch())

			gotMeta, ok, err := idx.GetPointerMeta(scope.L4, ptrA.PointerHash(), 1, nil)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, uint64(777), gotMeta.ShallowTombSafeLSN)

			// Epoch 2: head movement earlier (ptrB at -500, verifying signed int64 ordering).
			require.NoError(t, idx.WriteSpillBatch(2, ColdSpillBatch{
				PtrMetas: []ColdPointerMeta{{
					Pointer:            ptrB,
					ColdCount:          2,
					ColdFloorMS:        -500,
					StorageTier:        ColdStorageTierODirect,
					ShallowTombSafeLSN: 0,
				}},
				ReadyPtrs: []ColdReadyPtrEntry{{
					ScopeL4:     scope.L4,
					MinAtMS:     -500,
					PointerHash: ptrB.PointerHash(),
					ColdCount:   2,
				}},
				RetireReadyScopeKeys: []ColdReadyScopeKey{{MinAtMS: 2000, ScopeL4: scope.L4}},
				ReadyScopes:          []ColdReadyScopeEntry{{Scope: scope, MinAtMS: -500}},
			}))

			byScope, err := idx.ScanReadyPointersByScope(ColdReadyPtrListOptions{
				ScopeL4:         scope.L4,
				Limit:           2,
				MaxPhysicalKeys: 64,
			}, 2, nil)
			require.NoError(t, err)
			require.False(t, byScope.HasMore)
			require.False(t, byScope.HitPhysicalBudget)
			require.Len(t, byScope.Entries, 2)
			require.Equal(t, int64(-500), byScope.Entries[0].MinAtMS)
			require.Equal(t, ptrB.PointerHash(), byScope.Entries[0].PointerHash)
			require.Equal(t, int64(2), byScope.Entries[0].ColdCount)
			require.Equal(t, int64(2000), byScope.Entries[1].MinAtMS)
			require.Equal(t, ptrA.PointerHash(), byScope.Entries[1].PointerHash)

			// Epoch 3: equal-timestamp head tie (ptrC also at -500).
			require.NoError(t, idx.WriteSpillBatch(3, ColdSpillBatch{
				PtrMetas: []ColdPointerMeta{{
					Pointer:     ptrC,
					ColdCount:   3,
					ColdFloorMS: -500,
					StorageTier: ColdStorageTierODirect,
				}},
				ReadyPtrs: []ColdReadyPtrEntry{{
					ScopeL4:     scope.L4,
					MinAtMS:     -500,
					PointerHash: ptrC.PointerHash(),
					ColdCount:   3,
				}},
			}))

			// Derive top-2 before retiring ptrB: because ptrC shares MinAtMS=-500, 'r' stays at -500.
			top2, err := idx.ScanReadyPointersByScope(ColdReadyPtrListOptions{
				ScopeL4:         scope.L4,
				Limit:           2,
				MaxPhysicalKeys: 64,
			}, 3, nil)
			require.NoError(t, err)
			require.True(t, top2.HasMore)
			require.Len(t, top2.Entries, 2)
			require.Equal(t, int64(-500), top2.Entries[0].MinAtMS)
			require.Equal(t, int64(-500), top2.Entries[1].MinAtMS)

			// Epoch 4: retire ptrB while ptrC preserves the -500 head in 'r'.
			require.NoError(t, idx.WriteSpillBatch(4, ColdSpillBatch{
				RetirePtrRefs:      []ColdPointerKeyRef{ColdPointerKeyRefOf(ptrB)},
				RetireReadyPtrKeys: []ColdReadyPtrKey{{ScopeL4: scope.L4, MinAtMS: -500, PointerHash: ptrB.PointerHash()}},
			}))

			scan4, err := idx.ScanReadyCandidates(ColdReadyScanOptions{
				MaxScopes:           4,
				MaxPointersPerScope: 4,
				MaxTotalPointers:    8,
				MaxPhysicalKeys:     64,
			}, 4, nil)
			require.NoError(t, err)
			require.True(t, scan4.Exhausted)
			require.Len(t, scan4.Candidates, 2)
			require.Equal(t, ptrC, scan4.Candidates[0].Pointer)
			require.Equal(t, int64(-500), scan4.Candidates[0].MinAtMS)
			require.Equal(t, ptrA, scan4.Candidates[1].Pointer)
			require.Equal(t, int64(2000), scan4.Candidates[1].MinAtMS)

			// Epoch 5: head movement later (retire ptrC; next head derived from top2[1] is 2000).
			top2Before5, err := idx.ScanReadyPointersByScope(ColdReadyPtrListOptions{
				ScopeL4:         scope.L4,
				Limit:           2,
				MaxPhysicalKeys: 64,
			}, 4, nil)
			require.NoError(t, err)
			require.Len(t, top2Before5.Entries, 2)
			require.Equal(t, int64(2000), top2Before5.Entries[1].MinAtMS)

			require.NoError(t, idx.WriteSpillBatch(5, ColdSpillBatch{
				RetirePtrRefs:        []ColdPointerKeyRef{ColdPointerKeyRefOf(ptrC)},
				RetireReadyPtrKeys:   []ColdReadyPtrKey{{ScopeL4: scope.L4, MinAtMS: -500, PointerHash: ptrC.PointerHash()}},
				RetireReadyScopeKeys: []ColdReadyScopeKey{{MinAtMS: -500, ScopeL4: scope.L4}},
				ReadyScopes:          []ColdReadyScopeEntry{{Scope: scope, MinAtMS: 2000}},
			}))

			scan5, err := idx.ScanReadyCandidates(ColdReadyScanOptions{
				MaxScopes:           4,
				MaxPointersPerScope: 4,
				MaxTotalPointers:    8,
				MaxPhysicalKeys:     64,
			}, 5, nil)
			require.NoError(t, err)
			require.True(t, scan5.Exhausted)
			require.Len(t, scan5.Candidates, 1)
			require.Equal(t, ptrA, scan5.Candidates[0].Pointer)
			require.Equal(t, int64(2000), scan5.Candidates[0].MinAtMS)

			// Epoch 6 (to be aborted): last-pointer removal retiring both 's' and 'r'.
			require.NoError(t, idx.WriteSpillBatch(6, ColdSpillBatch{
				RetirePtrRefs:        []ColdPointerKeyRef{ColdPointerKeyRefOf(ptrA)},
				RetireReadyPtrKeys:   []ColdReadyPtrKey{{ScopeL4: scope.L4, MinAtMS: 2000, PointerHash: ptrA.PointerHash()}},
				RetireReadyScopeKeys: []ColdReadyScopeKey{{MinAtMS: 2000, ScopeL4: scope.L4}},
			}))

			// Visible at epoch 6 without abort: scope is completely gone.
			scan6, err := idx.ScanReadyCandidates(ColdReadyScanOptions{
				MaxScopes:           4,
				MaxPointersPerScope: 4,
				MaxTotalPointers:    8,
				MaxPhysicalKeys:     64,
			}, 6, nil)
			require.NoError(t, err)
			require.True(t, scan6.Exhausted)
			require.Empty(t, scan6.Candidates)

			// Aborting epoch 6 rolls back 'p', 's', and 'r' atomically.
			aborted6 := []EpochRange{{From: 6, To: 6}}
			scan6Aborted, err := idx.ScanReadyCandidates(ColdReadyScanOptions{
				MaxScopes:           4,
				MaxPointersPerScope: 4,
				MaxTotalPointers:    8,
				MaxPhysicalKeys:     64,
			}, 6, aborted6)
			require.NoError(t, err)
			require.True(t, scan6Aborted.Exhausted)
			require.Len(t, scan6Aborted.Candidates, 1)
			require.Equal(t, ptrA, scan6Aborted.Candidates[0].Pointer)

			// Invalid batches must be atomic no-ops without advancing MaxWrittenEpoch.
			prevMax := idx.MaxWrittenEpoch()
			require.ErrorIs(t, idx.WriteSpillBatch(99, ColdSpillBatch{
				ReadyPtrs: []ColdReadyPtrEntry{{ScopeL4: scope.L4, MinAtMS: 3000, PointerHash: ptrA.PointerHash(), ColdCount: 0}},
			}), ErrColdIndexInvalidArg)
			require.ErrorIs(t, idx.WriteSpillBatch(99, ColdSpillBatch{
				ReadyPtrs: []ColdReadyPtrEntry{{ScopeL4: scope.L4, MinAtMS: 3000, PointerHash: ptrA.PointerHash(), ColdCount: -1}},
			}), ErrColdIndexInvalidArg)
			require.ErrorIs(t, idx.WriteSpillBatch(99, ColdSpillBatch{
				ReadyPtrs:          []ColdReadyPtrEntry{{ScopeL4: scope.L4, MinAtMS: 3000, PointerHash: ptrA.PointerHash(), ColdCount: 1}},
				RetireReadyPtrKeys: []ColdReadyPtrKey{{ScopeL4: scope.L4, MinAtMS: 3000, PointerHash: ptrA.PointerHash()}},
			}), ErrColdIndexInvalidArg)
			require.ErrorIs(t, idx.WriteSpillBatch(99, ColdSpillBatch{
				ReadyScopes:          []ColdReadyScopeEntry{{Scope: scope, MinAtMS: 3000}},
				RetireReadyScopeKeys: []ColdReadyScopeKey{{MinAtMS: 3000, ScopeL4: scope.L4}},
			}), ErrColdIndexInvalidArg)
			otherParentScope := scope
			otherParentScope.L1 = makeTestScopeID(999)
			require.ErrorIs(t, idx.WriteSpillBatch(99, ColdSpillBatch{
				ReadyScopes: []ColdReadyScopeEntry{
					{Scope: scope, MinAtMS: 3000},
					{Scope: otherParentScope, MinAtMS: 3000},
				},
			}), ErrColdIndexInvalidArg)
			// Cross-batch same-epoch live-vs-retire collisions on 's' and 'r'.
			require.ErrorIs(t, idx.WriteSpillBatch(1, ColdSpillBatch{
				RetireReadyPtrKeys: []ColdReadyPtrKey{{ScopeL4: scope.L4, MinAtMS: 2000, PointerHash: ptrA.PointerHash()}},
			}), ErrColdIndexInvalidArg)
			require.ErrorIs(t, idx.WriteSpillBatch(6, ColdSpillBatch{
				ReadyPtrs: []ColdReadyPtrEntry{{ScopeL4: scope.L4, MinAtMS: 2000, PointerHash: ptrA.PointerHash(), ColdCount: 1}},
			}), ErrColdIndexInvalidArg)
			require.ErrorIs(t, idx.WriteSpillBatch(5, ColdSpillBatch{
				RetireReadyScopeKeys: []ColdReadyScopeKey{{MinAtMS: 2000, ScopeL4: scope.L4}},
			}), ErrColdIndexInvalidArg)
			require.ErrorIs(t, idx.WriteSpillBatch(6, ColdSpillBatch{
				ReadyScopes: []ColdReadyScopeEntry{{Scope: scope, MinAtMS: 2000}},
			}), ErrColdIndexInvalidArg)
			require.Equal(t, prevMax, idx.MaxWrittenEpoch())

			// DeleteReadyKeys physically removes versions <= maxEpoch without mutating MaxWrittenEpoch
			// and leaves newer epochs intact.
			require.NoError(t, idx.WriteSpillBatch(7, ColdSpillBatch{
				ReadyPtrs:   []ColdReadyPtrEntry{{ScopeL4: scope.L4, MinAtMS: 2000, PointerHash: ptrA.PointerHash(), ColdCount: 9}},
				ReadyScopes: []ColdReadyScopeEntry{{Scope: scope, MinAtMS: 2000}},
			}))
			require.NoError(t, idx.DeleteReadyKeys(
				5,
				[]ColdReadyPtrKey{{ScopeL4: scope.L4, MinAtMS: 2000, PointerHash: ptrA.PointerHash()}},
				[]ColdReadyScopeKey{{MinAtMS: 2000, ScopeL4: scope.L4}},
			))
			require.Equal(t, uint64(7), idx.MaxWrittenEpoch())

			// Versions <= 5 were physically purged, so reading at maxValidEpoch=5 sees nothing.
			emptyAt5, err := idx.ScanReadyPointersByScope(ColdReadyPtrListOptions{
				ScopeL4:         scope.L4,
				Limit:           4,
				MaxPhysicalKeys: 64,
			}, 5, nil)
			require.NoError(t, err)
			require.Empty(t, emptyAt5.Entries)

			// Epoch 7 survived physical delete at maxEpoch=5.
			liveAt7, err := idx.ScanReadyCandidates(ColdReadyScanOptions{
				MaxScopes:           4,
				MaxPointersPerScope: 4,
				MaxTotalPointers:    8,
				MaxPhysicalKeys:     64,
			}, 7, aborted6)
			require.NoError(t, err)
			require.Len(t, liveAt7.Candidates, 1)
			require.Equal(t, int64(9), liveAt7.Candidates[0].ColdCount)
			require.Equal(t, uint64(7), liveAt7.Candidates[0].SpillEpoch)
		})
	}
}

func TestColdIndexReady_SingleViewScanBudgetsPaginationAndFilters(t *testing.T) {
	sharedCache := pebble.NewCache(4 << 20)
	defer sharedCache.Unref()

	backends := coldIndexBackends(sharedCache)
	idxs := make([]ColdIndex, len(backends))
	for i, b := range backends {
		idxs[i] = b.open(t)
	}

	// Seed 6 scopes across L1..L4 with multiple pointers, MVCC history, paused scopes,
	// deleted scopes, aborted epochs, and future scopes beyond cutoff.
	// Scopes 1..4 are due at 1000, 1100, 1200, 1300; Scope 5 is future (paused) at 2000;
	// Scope 6 is future (active) at 3000; Scope 7 is deleted at 1050; Scope 8 is aborted at 900.
	type scopeSpec struct {
		l1, l2, l3, l4 uint64
		baseAtMS       int64
		ptrs           []queue.PointerKey
	}
	specs := []scopeSpec{
		{l1: 1, l2: 10, l3: 100, l4: 1001, baseAtMS: 1000}, // active due (3 ptrs: 1000, 1010, 1020)
		{l1: 2, l2: 20, l3: 200, l4: 1002, baseAtMS: 1100}, // paused by L1=2
		{l1: 1, l2: 30, l3: 300, l4: 1003, baseAtMS: 1200}, // paused by L2=30
		{l1: 1, l2: 10, l3: 400, l4: 1004, baseAtMS: 1250}, // paused by L3=400
		{l1: 1, l2: 10, l3: 100, l4: 1005, baseAtMS: 1280}, // paused by L4=1005
		{l1: 1, l2: 10, l3: 100, l4: 1006, baseAtMS: 1300}, // active due (2 ptrs: 1300, 1350)
		{l1: 1, l2: 10, l3: 100, l4: 1007, baseAtMS: 1400}, // active due (2 ptrs: 1400, 2500 > cutoff)
		{l1: 1, l2: 10, l3: 100, l4: 1008, baseAtMS: 2000}, // paused future (must not set NextWakeAtMS)
		{l1: 1, l2: 10, l3: 100, l4: 1009, baseAtMS: 3000}, // active future (sets NextWakeAtMS=3000)
	}
	for i := range specs {
		count := 2
		if i == 0 {
			count = 3
		}
		for p := 0; p < count; p++ {
			specs[i].ptrs = append(specs[i].ptrs, makeTestPointerKey(specs[i].l1, specs[i].l2, specs[i].l3, specs[i].l4, 1, uint64(p+1), uint64(p+1)))
		}
	}
	deletedPtr := makeTestPointerKey(1, 10, 100, 1050, 1, 1, 1)
	abortedPtr := makeTestPointerKey(1, 10, 100, 1060, 1, 1, 1)

	applyAll := func(ep uint64, batch ColdSpillBatch) {
		for _, idx := range idxs {
			require.NoError(t, idx.WriteSpillBatch(ep, batch))
		}
	}

	// Epoch 1: baseline write of all scopes plus the soon-to-be-deleted scope.
	var ep1 ColdSpillBatch
	for i, sp := range specs {
		ep1.ReadyScopes = append(ep1.ReadyScopes, ColdReadyScopeEntry{Scope: sp.ptrs[0].Scope, MinAtMS: sp.baseAtMS})
		for pIdx, ptr := range sp.ptrs {
			atMS := sp.baseAtMS + int64(pIdx*10)
			if i == 6 && pIdx == 1 {
				atMS = 2500 // second pointer in scope 1007 exceeds CutoffMS=1500
			}
			ep1.PtrMetas = append(ep1.PtrMetas, ColdPointerMeta{Pointer: ptr, ColdCount: int64(pIdx + 1), ColdFloorMS: atMS})
			ep1.ReadyPtrs = append(ep1.ReadyPtrs, ColdReadyPtrEntry{
				ScopeL4:     ptr.Scope.L4,
				MinAtMS:     atMS,
				PointerHash: ptr.PointerHash(),
				ColdCount:   int64(pIdx + 1),
			})
		}
	}
	ep1.PtrMetas = append(ep1.PtrMetas, ColdPointerMeta{Pointer: deletedPtr, ColdCount: 1, ColdFloorMS: 1050})
	ep1.ReadyPtrs = append(ep1.ReadyPtrs, ColdReadyPtrEntry{ScopeL4: deletedPtr.Scope.L4, MinAtMS: 1050, PointerHash: deletedPtr.PointerHash(), ColdCount: 1})
	ep1.ReadyScopes = append(ep1.ReadyScopes, ColdReadyScopeEntry{Scope: deletedPtr.Scope, MinAtMS: 1050})
	applyAll(1, ep1)

	// Epoch 2: shadow updates on scope 0 & retire deletedPtr's scope.
	applyAll(2, ColdSpillBatch{
		ReadyScopes:          []ColdReadyScopeEntry{{Scope: specs[0].ptrs[0].Scope, MinAtMS: specs[0].baseAtMS}},
		ReadyPtrs:            []ColdReadyPtrEntry{{ScopeL4: specs[0].ptrs[0].Scope.L4, MinAtMS: specs[0].baseAtMS, PointerHash: specs[0].ptrs[0].PointerHash(), ColdCount: 11}},
		RetireReadyPtrKeys:   []ColdReadyPtrKey{{ScopeL4: deletedPtr.Scope.L4, MinAtMS: 1050, PointerHash: deletedPtr.PointerHash()}},
		RetireReadyScopeKeys: []ColdReadyScopeKey{{MinAtMS: 1050, ScopeL4: deletedPtr.Scope.L4}},
	})

	// Epochs 3..5 (aborted): create MVCC noise on early scopes and an aborted scope at 900.
	for ep := uint64(3); ep <= 5; ep++ {
		applyAll(ep, ColdSpillBatch{
			PtrMetas:    []ColdPointerMeta{{Pointer: abortedPtr, ColdCount: 1, ColdFloorMS: 900}},
			ReadyPtrs:   []ColdReadyPtrEntry{{ScopeL4: abortedPtr.Scope.L4, MinAtMS: 900, PointerHash: abortedPtr.PointerHash(), ColdCount: 1}},
			ReadyScopes: []ColdReadyScopeEntry{{Scope: abortedPtr.Scope, MinAtMS: 900}},
		})
	}
	aborted := []EpochRange{{From: 3, To: 5}}

	// Epoch 6 (> maxValidEpoch=5 in reads below): future uncommitted write must be invisible.
	futureUncommitted := makeTestPointerKey(1, 10, 100, 1070, 1, 1, 1)
	applyAll(6, ColdSpillBatch{
		PtrMetas:    []ColdPointerMeta{{Pointer: futureUncommitted, ColdCount: 1, ColdFloorMS: 500}},
		ReadyPtrs:   []ColdReadyPtrEntry{{ScopeL4: futureUncommitted.Scope.L4, MinAtMS: 500, PointerHash: futureUncommitted.PointerHash(), ColdCount: 1}},
		ReadyScopes: []ColdReadyScopeEntry{{Scope: futureUncommitted.Scope, MinAtMS: 500}},
	})

	const maxValid uint64 = 5

	// Invalid option guards.
	for _, idx := range idxs {
		_, err := idx.ScanReadyPointersByScope(ColdReadyPtrListOptions{Limit: 0, MaxPhysicalKeys: 10}, maxValid, aborted)
		require.ErrorIs(t, err, ErrColdIndexInvalidArg)
		_, err = idx.ScanReadyPointersByScope(ColdReadyPtrListOptions{Limit: 1, MaxPhysicalKeys: 0}, maxValid, aborted)
		require.ErrorIs(t, err, ErrColdIndexInvalidArg)
		_, err = idx.ScanReadyCandidates(ColdReadyScanOptions{MaxScopes: 0, MaxPointersPerScope: 1, MaxTotalPointers: 1, MaxPhysicalKeys: 1}, maxValid, aborted)
		require.ErrorIs(t, err, ErrColdIndexInvalidArg)
		_, err = idx.ScanReadyCandidates(ColdReadyScanOptions{MaxScopes: 1, MaxPointersPerScope: 0, MaxTotalPointers: 1, MaxPhysicalKeys: 1}, maxValid, aborted)
		require.ErrorIs(t, err, ErrColdIndexInvalidArg)
		_, err = idx.ScanReadyCandidates(ColdReadyScanOptions{MaxScopes: 1, MaxPointersPerScope: 1, MaxTotalPointers: 0, MaxPhysicalKeys: 1}, maxValid, aborted)
		require.ErrorIs(t, err, ErrColdIndexInvalidArg)
		_, err = idx.ScanReadyCandidates(ColdReadyScanOptions{MaxScopes: 1, MaxPointersPerScope: 1, MaxTotalPointers: 1, MaxPhysicalKeys: 0}, maxValid, aborted)
		require.ErrorIs(t, err, ErrColdIndexInvalidArg)
		_, err = idx.ScanReadyCandidates(ColdReadyScanOptions{HasPtrCursor: true, MaxScopes: 1, MaxPointersPerScope: 1, MaxTotalPointers: 1, MaxPhysicalKeys: 1}, maxValid, aborted)
		require.ErrorIs(t, err, ErrColdIndexInvalidArg)
		_, err = idx.ScanReadyPointersByScope(ColdReadyPtrListOptions{HasEpochCursor: true, BeforeEpoch: 2, Limit: 1, MaxPhysicalKeys: 1}, maxValid, aborted)
		require.ErrorIs(t, err, ErrColdIndexInvalidArg)
		_, err = idx.ScanReadyPointersByScope(ColdReadyPtrListOptions{HasCursor: true, HasEpochCursor: true, BeforeEpoch: 0, Limit: 1, MaxPhysicalKeys: 1}, maxValid, aborted)
		require.ErrorIs(t, err, ErrColdIndexInvalidArg)
		_, err = idx.ScanReadyCandidates(ColdReadyScanOptions{HasCursor: true, ResumeStage: ColdReadyScanStage(99), MaxScopes: 1, MaxPointersPerScope: 1, MaxTotalPointers: 1, MaxPhysicalKeys: 1}, maxValid, aborted)
		require.ErrorIs(t, err, ErrColdIndexInvalidArg)
		_, err = idx.ScanReadyCandidates(ColdReadyScanOptions{ResumeStage: ColdReadyScanStageReadyScope, BeforeEpoch: 2, MaxScopes: 1, MaxPointersPerScope: 1, MaxTotalPointers: 1, MaxPhysicalKeys: 1}, maxValid, aborted)
		require.ErrorIs(t, err, ErrColdIndexInvalidArg)
		_, err = idx.ScanReadyCandidates(ColdReadyScanOptions{HasCursor: true, HasPtrCursor: true, ResumeStage: ColdReadyScanStageReadyScope, BeforeEpoch: 2, MaxScopes: 1, MaxPointersPerScope: 1, MaxTotalPointers: 1, MaxPhysicalKeys: 1}, maxValid, aborted)
		require.ErrorIs(t, err, ErrColdIndexInvalidArg)
		_, err = idx.ScanReadyCandidates(ColdReadyScanOptions{HasCursor: true, ResumeStage: ColdReadyScanStageReadyScope, BeforeEpoch: 0, MaxScopes: 1, MaxPointersPerScope: 1, MaxTotalPointers: 1, MaxPhysicalKeys: 1}, maxValid, aborted)
		require.ErrorIs(t, err, ErrColdIndexInvalidArg)
		_, err = idx.ScanReadyCandidates(ColdReadyScanOptions{HasCursor: true, ResumeStage: ColdReadyScanStageReadyPtr, BeforeEpoch: 2, MaxScopes: 1, MaxPointersPerScope: 1, MaxTotalPointers: 1, MaxPhysicalKeys: 1}, maxValid, aborted)
		require.ErrorIs(t, err, ErrColdIndexInvalidArg)
		_, err = idx.ScanReadyCandidates(ColdReadyScanOptions{HasCursor: true, HasPtrCursor: true, ResumeStage: ColdReadyScanStageReadyPtr, BeforeEpoch: 0, MaxScopes: 1, MaxPointersPerScope: 1, MaxTotalPointers: 1, MaxPhysicalKeys: 1}, maxValid, aborted)
		require.ErrorIs(t, err, ErrColdIndexInvalidArg)
		_, err = idx.ScanReadyCandidates(ColdReadyScanOptions{HasCursor: true, ResumeStage: ColdReadyScanStagePtrHash, ResumeColdCount: 1, ResumeSpillEpoch: 1, MaxScopes: 1, MaxPointersPerScope: 1, MaxTotalPointers: 1, MaxPhysicalKeys: 1}, maxValid, aborted)
		require.ErrorIs(t, err, ErrColdIndexInvalidArg)
		_, err = idx.ScanReadyCandidates(ColdReadyScanOptions{HasCursor: true, HasPtrCursor: true, ResumeStage: ColdReadyScanStagePtrHash, ResumeColdCount: 0, ResumeSpillEpoch: 1, MaxScopes: 1, MaxPointersPerScope: 1, MaxTotalPointers: 1, MaxPhysicalKeys: 1}, maxValid, aborted)
		require.ErrorIs(t, err, ErrColdIndexInvalidArg)
		_, err = idx.ScanReadyCandidates(ColdReadyScanOptions{HasCursor: true, HasPtrCursor: true, ResumeStage: ColdReadyScanStagePtrHash, ResumeColdCount: 1, ResumeSpillEpoch: 0, MaxScopes: 1, MaxPointersPerScope: 1, MaxTotalPointers: 1, MaxPhysicalKeys: 1}, maxValid, aborted)
		require.ErrorIs(t, err, ErrColdIndexInvalidArg)

		zeroRes, err := idx.ScanReadyCandidates(ColdReadyScanOptions{MaxScopes: 1, MaxPointersPerScope: 1, MaxTotalPointers: 1, MaxPhysicalKeys: 1}, 0, aborted)
		require.NoError(t, err)
		require.True(t, zeroRes.Exhausted)
		require.False(t, zeroRes.HasNextWakeAtMS)
		require.Empty(t, zeroRes.Candidates)

		zeroList, err := idx.ScanReadyPointersByScope(ColdReadyPtrListOptions{ScopeL4: specs[0].ptrs[0].Scope.L4, Limit: 4, MaxPhysicalKeys: 10}, 0, aborted)
		require.NoError(t, err)
		require.False(t, zeroList.HasMore)
		require.False(t, zeroList.HasNextCursor)
		require.Empty(t, zeroList.Entries)
	}

	// Verify ScanReadyPointersByScope cursor pagination + physical budget parity across all 3 backends.
	t.Run("ScanReadyPointersByScope_ParityAndBudget", func(t *testing.T) {
		var baseline []ColdReadyPtrEntry
		for i, idx := range idxs {
			var collected []ColdReadyPtrEntry
			var hasCursor bool
			var afterMS int64
			var afterHash coldqueue.PointerHash
			for {
				res, err := idx.ScanReadyPointersByScope(ColdReadyPtrListOptions{
					ScopeL4:          specs[0].ptrs[0].Scope.L4,
					HasCursor:        hasCursor,
					AfterMinAtMS:     afterMS,
					AfterPointerHash: afterHash,
					Limit:            1,
					MaxPhysicalKeys:  16,
				}, maxValid, aborted)
				require.NoError(t, err)
				require.False(t, res.HitPhysicalBudget)
				collected = append(collected, res.Entries...)
				if !res.HasMore {
					break
				}
				last := res.Entries[len(res.Entries)-1]
				hasCursor = true
				afterMS = last.MinAtMS
				afterHash = last.PointerHash
			}
			require.Len(t, collected, 3)
			require.Equal(t, int64(11), collected[0].ColdCount)
			require.Equal(t, uint64(2), collected[0].SpillEpoch)
			if i == 0 {
				baseline = collected
			} else {
				require.Equal(t, baseline, collected, "backend %s diverged", backends[i].name)
			}

			// Tight physical budget (1 key) terminates cleanly with HitPhysicalBudget=true.
			tight, err := idx.ScanReadyPointersByScope(ColdReadyPtrListOptions{
				ScopeL4:         specs[0].ptrs[0].Scope.L4,
				Limit:           10,
				MaxPhysicalKeys: 1,
			}, maxValid, aborted)
			require.NoError(t, err)
			require.True(t, tight.HitPhysicalBudget)
			require.True(t, tight.HasMore)
			require.Equal(t, 1, tight.PhysicalKeysExamined)
		}
	})

	pausedL1 := makeTestScopeID(2)
	pausedL2 := makeTestScopeID(30)
	pausedL3 := makeTestScopeID(400)
	pausedL4a := makeTestScopeID(1005)
	pausedL4b := makeTestScopeID(1008)

	// Full cutoff + L1-L4 SkipScope + NextWakeAtMS parity across all 3 backends.
	t.Run("ScanReadyCandidates_CutoffSkipScopeAndNextWakeParity", func(t *testing.T) {
		var baseline ColdReadyScanResult
		for i, idx := range idxs {
			skip := func(s queue.ScopePath) bool {
				// Re-enter ColdIndex inside SkipScope to verify MemColdIndex does not hold m.mu.
				_, _, gErr := idx.GetCheckpointCut(1)
				require.NoError(t, gErr)
				return s.L1 == pausedL1 || s.L2 == pausedL2 || s.L3 == pausedL3 || s.L4 == pausedL4a || s.L4 == pausedL4b
			}
			res, err := idx.ScanReadyCandidates(ColdReadyScanOptions{
				HasCutoffMS:         true,
				CutoffMS:            1500,
				MaxScopes:           10,
				MaxPointersPerScope: 2, // caps scope 0 from 3 ptrs down to 2
				MaxTotalPointers:    20,
				MaxPhysicalKeys:     256,
				SkipScope:           skip,
			}, maxValid, aborted)
			require.NoError(t, err)
			require.True(t, res.Exhausted)
			require.False(t, res.HitPhysicalBudget)
			require.False(t, res.HasNextCursor)
			require.False(t, res.HasNextPtrCursor)
			require.True(t, res.HasNextWakeAtMS)
			require.Equal(t, int64(2500), res.NextWakeAtMS, "paused future scope 2000 must be skipped and unpaused scope 1007 future ptr 2500 preserved for NextWakeAtMS")

			// Expected candidates: scope 0 (2 ptrs due to MaxPointersPerScope=2),
			// scope 1006 (2 ptrs), scope 1007 (1 ptr <= 1500; second ptr at 2500 filtered).
			require.Len(t, res.Candidates, 5)
			require.Equal(t, specs[0].ptrs[0], res.Candidates[0].Pointer)
			require.Equal(t, int64(11), res.Candidates[0].ColdCount)
			require.Equal(t, specs[0].ptrs[1], res.Candidates[1].Pointer)
			require.Equal(t, specs[5].ptrs[0], res.Candidates[2].Pointer)
			require.Equal(t, specs[5].ptrs[1], res.Candidates[3].Pointer)
			require.Equal(t, specs[6].ptrs[0], res.Candidates[4].Pointer)

			if i == 0 {
				baseline = res
			} else {
				require.Equal(t, baseline, res, "backend %s diverged on ScanReadyCandidates", backends[i].name)
			}
		}
	})

	// Cursor pagination under tight MaxScopes=1, MaxTotalPointers=2, and tight MaxPhysicalKeys.
	t.Run("ScanReadyCandidates_PaginationWrapAndPhysicalBudgetProgress", func(t *testing.T) {
		skip := func(s queue.ScopePath) bool {
			return s.L1 == pausedL1 || s.L2 == pausedL2 || s.L3 == pausedL3 || s.L4 == pausedL4a || s.L4 == pausedL4b
		}
		for _, cfg := range []struct {
			name            string
			maxScopes       int
			maxPtrsPerScope int
			maxTotal        int
			maxPhysical     int
		}{
			{name: "MaxScopes1", maxScopes: 1, maxPtrsPerScope: 4, maxTotal: 10, maxPhysical: 256},
			{name: "MaxTotal2", maxScopes: 10, maxPtrsPerScope: 4, maxTotal: 2, maxPhysical: 256},
			{name: "TightPhysicalBudget", maxScopes: 10, maxPtrsPerScope: 4, maxTotal: 10, maxPhysical: 6},
		} {
			t.Run(cfg.name, func(t *testing.T) {
				var basePages []ColdReadyScanResult
				for i, idx := range idxs {
					var pages []ColdReadyScanResult
					var all []ColdReadyCandidate
					var hasCursor bool
					var afterMS int64
					var afterL4 [16]byte
					var hasPtrCursor bool
					var afterPtrMS int64
					var afterPtrHash coldqueue.PointerHash
					var resumeStage ColdReadyScanStage
					var beforeEpoch uint64
					var resumeColdCount int64
					var resumeSpillEpoch uint64
					var hasWake bool
					var wakeMS int64
					for step := 0; step < 32; step++ {
						res, err := idx.ScanReadyCandidates(ColdReadyScanOptions{
							HasCutoffMS:         true,
							CutoffMS:            1500,
							HasCursor:           hasCursor,
							AfterMinAtMS:        afterMS,
							AfterScopeL4:        afterL4,
							HasPtrCursor:        hasPtrCursor,
							AfterPtrMinAtMS:     afterPtrMS,
							AfterPointerHash:    afterPtrHash,
							ResumeStage:         resumeStage,
							BeforeEpoch:         beforeEpoch,
							ResumeColdCount:     resumeColdCount,
							ResumeSpillEpoch:    resumeSpillEpoch,
							MaxScopes:           cfg.maxScopes,
							MaxPointersPerScope: cfg.maxPtrsPerScope,
							MaxTotalPointers:    cfg.maxTotal,
							MaxPhysicalKeys:     cfg.maxPhysical,
							SkipScope:           skip,
						}, maxValid, aborted)
						require.NoError(t, err)
						require.LessOrEqual(t, res.PhysicalKeysExamined, cfg.maxPhysical)
						pages = append(pages, res)
						all = append(all, res.Candidates...)
						if res.HasNextWakeAtMS && (!hasWake || res.NextWakeAtMS < wakeMS) {
							hasWake = true
							wakeMS = res.NextWakeAtMS
						}
						if res.Exhausted {
							break
						}
						require.True(t, res.HasNextCursor, "non-exhausted scan must return cursor")
						hasCursor = true
						afterMS = res.NextAfterMinAtMS
						afterL4 = res.NextAfterScopeL4
						hasPtrCursor = res.HasNextPtrCursor
						afterPtrMS = res.NextAfterPtrMinAtMS
						afterPtrHash = res.NextAfterPointerHash
						resumeStage = res.NextResumeStage
						beforeEpoch = res.NextBeforeEpoch
						resumeColdCount = res.NextResumeColdCount
						resumeSpillEpoch = res.NextResumeSpillEpoch
					}
					require.True(t, hasWake)
					require.Equal(t, int64(2500), wakeMS)
					// Verify no duplicate and no dropped pointers across pages.
					seen := make(map[queue.PointerKey]bool, len(all))
					for _, c := range all {
						require.False(t, seen[c.Pointer], "duplicate candidate %+v", c.Pointer)
						seen[c.Pointer] = true
					}
					require.Len(t, seen, 6)
					require.True(t, seen[specs[0].ptrs[0]])
					require.True(t, seen[specs[0].ptrs[1]])
					require.True(t, seen[specs[0].ptrs[2]])
					require.True(t, seen[specs[5].ptrs[0]])
					require.True(t, seen[specs[5].ptrs[1]])
					require.True(t, seen[specs[6].ptrs[0]])
					if i == 0 {
						basePages = pages
					} else {
						require.Equal(t, basePages, pages, "backend %s diverged on %s", backends[i].name, cfg.name)
					}
				}
			})
		}
	})

	// Missing / mismatched 'h' returns ErrColdIndexCorrupt, while physical budget
	// exhaustion mid-'h' lookup returns HitPhysicalBudget (NOT ErrColdIndexCorrupt).
	t.Run("ScanReadyCandidates_CorruptHashAndHashBudget", func(t *testing.T) {
		for _, b := range backends {
			t.Run(b.name, func(t *testing.T) {
				// Case 1: missing 'h' for live 's'.
				idx1 := b.open(t)
				ptr := makeTestPointerKey(1, 2, 3, 4000, 1, 1, 1)
				require.NoError(t, idx1.WriteSpillBatch(1, ColdSpillBatch{
					ReadyPtrs:   []ColdReadyPtrEntry{{ScopeL4: ptr.Scope.L4, MinAtMS: 100, PointerHash: ptr.PointerHash(), ColdCount: 1}},
					ReadyScopes: []ColdReadyScopeEntry{{Scope: ptr.Scope, MinAtMS: 100}},
				}))
				_, err := idx1.ScanReadyCandidates(ColdReadyScanOptions{
					MaxScopes: 4, MaxPointersPerScope: 4, MaxTotalPointers: 4, MaxPhysicalKeys: 32,
				}, 1, nil)
				require.ErrorIs(t, err, ErrColdIndexCorrupt)

				// Case 2: mismatched 'h' (pointer's Scope.L4 differs from 's' ScopeL4).
				idx2 := b.open(t)
				otherPtr := makeTestPointerKey(1, 2, 3, 4001, 1, 1, 1)
				require.NoError(t, idx2.WriteSpillBatch(1, ColdSpillBatch{
					PtrMetas:    []ColdPointerMeta{{Pointer: otherPtr, ColdCount: 1, ColdFloorMS: 100}},
					ReadyPtrs:   []ColdReadyPtrEntry{{ScopeL4: ptr.Scope.L4, MinAtMS: 100, PointerHash: otherPtr.PointerHash(), ColdCount: 1}},
					ReadyScopes: []ColdReadyScopeEntry{{Scope: ptr.Scope, MinAtMS: 100}},
				}))
				_, err = idx2.ScanReadyCandidates(ColdReadyScanOptions{
					MaxScopes: 4, MaxPointersPerScope: 4, MaxTotalPointers: 4, MaxPhysicalKeys: 32,
				}, 1, nil)
				require.ErrorIs(t, err, ErrColdIndexCorrupt)

				// Case 3: budget runs out right before reading 'h' (1 'r' + 1 's' = 2 keys).
				idx3 := b.open(t)
				require.NoError(t, idx3.WriteSpillBatch(1, ColdSpillBatch{
					PtrMetas:    []ColdPointerMeta{{Pointer: ptr, ColdCount: 1, ColdFloorMS: 100}},
					ReadyPtrs:   []ColdReadyPtrEntry{{ScopeL4: ptr.Scope.L4, MinAtMS: 100, PointerHash: ptr.PointerHash(), ColdCount: 1}},
					ReadyScopes: []ColdReadyScopeEntry{{Scope: ptr.Scope, MinAtMS: 100}},
				}))
				budgetRes, err := idx3.ScanReadyCandidates(ColdReadyScanOptions{
					MaxScopes: 4, MaxPointersPerScope: 4, MaxTotalPointers: 4, MaxPhysicalKeys: 2,
				}, 1, nil)
				require.NoError(t, err)
				require.True(t, budgetRes.HitPhysicalBudget)
				require.False(t, budgetRes.Exhausted)
				require.Equal(t, 2, budgetRes.PhysicalKeysExamined)
				require.Empty(t, budgetRes.Candidates)
			})
		}
	})
}

func TestColdIndexReady_WireCompatibilityAndMemSnapshots(t *testing.T) {
	// 1. 'p' v1 (74 B) and v2 (82 B with ShallowTombSafeLSN) decode cleanly.
	t.Run("PtrMetaV1AndV2Decode", func(t *testing.T) {
		ptr := makeTestPointerKey(1, 2, 3, 500, 1, 1, 1)
		ph := ptr.PointerHash()

		// Synthesize legacy 74-byte v1 'p' value.
		var v1 [coldIdxPtrLiveValLenV1]byte
		v1[0] = coldIdxPtrFlagParked | (uint8(ColdStorageTierPebble) << coldIdxPtrFlagTierShift)
		v1[1] = coldIdxPtrValVersionV1
		binary.LittleEndian.PutUint64(v1[2:10], 7)
		binary.LittleEndian.PutUint64(v1[10:18], 2)
		binary.LittleEndian.PutUint64(v1[18:26], 1000)
		binary.LittleEndian.PutUint64(v1[58:66], 512)
		m1, err := decodeColdIdxPtrVal(ph, 4, v1[:])
		require.NoError(t, err)
		require.True(t, m1.Parked)
		require.Equal(t, ColdStorageTierPebble, m1.StorageTier)
		require.Equal(t, int64(7), m1.ColdCount)
		require.Equal(t, int64(2), m1.ColdWheelCount)
		require.Equal(t, int64(512), m1.ShallowFIFOBytes)
		require.Equal(t, uint64(0), m1.ShallowTombSafeLSN)

		// Encode and decode v2 (82 B) with non-zero ShallowTombSafeLSN.
		m1.ShallowTombSafeLSN = 98765
		var v2 [coldIdxPtrLiveValLen]byte
		enc := encodeColdIdxPtrVal(&v2, &m1)
		require.Len(t, enc, coldIdxPtrLiveValLen)
		require.Equal(t, coldIdxPtrValVersion, enc[1])
		m2, err := decodeColdIdxPtrVal(ph, 4, enc)
		require.NoError(t, err)
		require.Equal(t, m1, m2)

		// Corrupt length / version / cross-version length / reserved flag bits rejected.
		_, err = decodeColdIdxPtrVal(ph, 4, v1[:70])
		require.ErrorIs(t, err, ErrColdIndexCorrupt)
		badVer := v2
		badVer[1] = 99
		_, err = decodeColdIdxPtrVal(ph, 4, badVer[:])
		require.ErrorIs(t, err, ErrColdIndexCorrupt)

		// Cross-version length mismatches: v1 header with 82B body and v2 header with 74B body.
		v1Long := v2
		v1Long[1] = coldIdxPtrValVersionV1
		_, err = decodeColdIdxPtrVal(ph, 4, v1Long[:])
		require.ErrorIs(t, err, ErrColdIndexCorrupt)
		v2Short := v1
		v2Short[1] = coldIdxPtrValVersion
		_, err = decodeColdIdxPtrVal(ph, 4, v2Short[:])
		require.ErrorIs(t, err, ErrColdIndexCorrupt)

		// Reserved upper flag bits and delete bit on live 'p', plus extra bits on 1-byte 'p' delete marker.
		for _, badFlags := range []byte{0x20, 0x40, 0x80, coldIdxPtrFlagDeleted} {
			badLive := v2
			badLive[0] = badFlags
			_, err = decodeColdIdxPtrVal(ph, 4, badLive[:])
			require.ErrorIs(t, err, ErrColdIndexCorrupt)
		}
		for _, badDel := range []byte{0x00, 0x01, coldIdxPtrFlagDeleted | 0x01, coldIdxPtrFlagDeleted | 0x80} {
			_, err = decodeColdIdxPtrVal(ph, 4, []byte{badDel})
			require.ErrorIs(t, err, ErrColdIndexCorrupt)
		}
		delMeta, err := decodeColdIdxPtrVal(ph, 4, []byte{coldIdxPtrFlagDeleted})
		require.NoError(t, err)
		require.True(t, delMeta.deleted)

		// Corrupt flag bits on 's' and 'r' live values and 1-byte delete markers.
		var sLive [coldIdxReadyPtrLiveValLen]byte
		encodeColdIdxReadyPtrVal(&sLive, 3, false)
		for _, badFlags := range []byte{0x01, 0x02, coldIdxFlagDeleted, 0x80} {
			badS := sLive
			badS[0] = badFlags
			_, _, err = decodeColdIdxReadyPtrVal(badS[:])
			require.ErrorIs(t, err, ErrColdIndexCorrupt)
		}
		for _, badDel := range []byte{0x00, 0x01, coldIdxFlagDeleted | 0x01, coldIdxFlagDeleted | 0x80} {
			_, _, err = decodeColdIdxReadyPtrVal([]byte{badDel})
			require.ErrorIs(t, err, ErrColdIndexCorrupt)
		}
		_, isDel, err := decodeColdIdxReadyPtrVal([]byte{coldIdxFlagDeleted})
		require.NoError(t, err)
		require.True(t, isDel)

		var rLive [coldIdxReadyScopeLiveValLen]byte
		encodeColdIdxReadyScopeVal(&rLive, ptr.Scope, false)
		for _, badFlags := range []byte{0x01, 0x02, coldIdxFlagDeleted, 0x80} {
			badR := rLive
			badR[0] = badFlags
			_, _, err = decodeColdIdxReadyScopeVal(ptr.Scope.L4, badR[:])
			require.ErrorIs(t, err, ErrColdIndexCorrupt)
		}
		for _, badDel := range []byte{0x00, 0x01, coldIdxFlagDeleted | 0x01, coldIdxFlagDeleted | 0x80} {
			_, _, err = decodeColdIdxReadyScopeVal(ptr.Scope.L4, []byte{badDel})
			require.ErrorIs(t, err, ErrColdIndexCorrupt)
		}
		_, isDel, err = decodeColdIdxReadyScopeVal(ptr.Scope.L4, []byte{coldIdxFlagDeleted})
		require.NoError(t, err)
		require.True(t, isDel)
	})

	// 2. 'b' cut binding v1 (32 B), v2 (48 B), v3 (64 B), v4 (88 B) decode and validation.
	t.Run("CutBindingV1ToV4DecodeAndValidation", func(t *testing.T) {
		var cutID [16]byte
		copy(cutID[:], "cut-id-123456789")
		full := ColdCheckpointCutBinding{
			CutEpoch:                12,
			CheckpointLSN:           5000,
			EvictedPtrCount:         10,
			EvictedItemCount:        100,
			EvictedWheelCount:       20,
			ShallowFIFOPtrCount:     6,
			ShallowFIFOItemCount:    60,
			CutID:                   cutID,
			EvictedReadyPtrCount:    7,
			EvictedShallowPtrCount:  4,
			EvictedShallowItemCount: 40,
		}
		var raw [coldIdxCutBindingValLen]byte
		encodeColdIdxCutBindingVal(&raw, full)

		bV1, err := decodeColdIdxCutBindingVal(12, raw[:coldIdxCutBindingValLenV1])
		require.NoError(t, err)
		require.Equal(t, int64(10), bV1.EvictedPtrCount)
		require.Equal(t, int64(0), bV1.ShallowFIFOPtrCount)
		require.Equal(t, int64(0), bV1.EvictedReadyPtrCount)

		bV2, err := decodeColdIdxCutBindingVal(12, raw[:coldIdxCutBindingValLenV2])
		require.NoError(t, err)
		require.Equal(t, int64(6), bV2.ShallowFIFOPtrCount)
		require.Equal(t, [16]byte{}, bV2.CutID)

		bV3, err := decodeColdIdxCutBindingVal(12, raw[:coldIdxCutBindingValLenV3])
		require.NoError(t, err)
		require.Equal(t, cutID, bV3.CutID)
		require.Equal(t, int64(0), bV3.EvictedReadyPtrCount)

		bV4, err := decodeColdIdxCutBindingVal(12, raw[:coldIdxCutBindingValLen])
		require.NoError(t, err)
		require.Equal(t, full, bV4)

		// Invalid counts rejected on RecordCheckpointCut (ErrColdIndexInvalidArg)
		// and decodeColdIdxCutBindingVal (ErrColdIndexCorrupt).
		invalidCases := []ColdCheckpointCutBinding{
			{CutEpoch: 1, EvictedPtrCount: 2, EvictedItemCount: 5, EvictedReadyPtrCount: 3},
			{CutEpoch: 1, EvictedPtrCount: 2, EvictedItemCount: 5, EvictedShallowPtrCount: 3},
			{CutEpoch: 1, EvictedPtrCount: 2, EvictedItemCount: 5, EvictedShallowPtrCount: 1, EvictedShallowItemCount: 6},
			{CutEpoch: 1, EvictedPtrCount: 5, EvictedItemCount: 10, EvictedWheelCount: 6, EvictedShallowPtrCount: 2, EvictedShallowItemCount: 5},
			{CutEpoch: 1, EvictedPtrCount: 2, EvictedItemCount: 5, EvictedShallowPtrCount: 0, EvictedShallowItemCount: 1},
			{CutEpoch: 1, EvictedPtrCount: 2, EvictedItemCount: 5, EvictedReadyPtrCount: -1},
			{CutEpoch: 1, EvictedPtrCount: 2, EvictedItemCount: 5, EvictedShallowPtrCount: -1},
			{CutEpoch: 1, EvictedPtrCount: 2, EvictedItemCount: 5, EvictedShallowItemCount: -1},
		}
		mem := NewMemColdIndex()
		defer func() { _ = mem.Close() }()
		pebFS := vfs.NewMem()
		peb, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: "/cut-val", FS: pebFS})
		require.NoError(t, err)
		defer func() { _ = peb.Close() }()
		for _, bad := range invalidCases {
			require.ErrorIs(t, mem.RecordCheckpointCut(bad), ErrColdIndexInvalidArg)
			require.ErrorIs(t, peb.RecordCheckpointCut(bad), ErrColdIndexInvalidArg)
			var badRaw [coldIdxCutBindingValLen]byte
			encodeColdIdxCutBindingVal(&badRaw, bad)
			_, decErr := decodeColdIdxCutBindingVal(bad.CutEpoch, badRaw[:])
			require.ErrorIs(t, decErr, ErrColdIndexCorrupt)
		}

		// Exact disjoint boundary (EvictedWheelCount + EvictedShallowItemCount == EvictedItemCount) succeeds,
		// and PebbleColdIndex.RecordCheckpointCut bumps persisted formatVersion to v3.
		exactDisjoint := ColdCheckpointCutBinding{
			CutEpoch:                2,
			CheckpointLSN:           200,
			EvictedPtrCount:         5,
			EvictedItemCount:        10,
			EvictedWheelCount:       6,
			EvictedShallowPtrCount:  2,
			EvictedShallowItemCount: 4,
		}
		require.NoError(t, mem.RecordCheckpointCut(exactDisjoint))
		require.NoError(t, peb.RecordCheckpointCut(exactDisjoint))
		require.Equal(t, coldIdxFormatV3, peb.formatVersion)
		require.NoError(t, peb.Flush(context.Background()))
		require.NoError(t, peb.Close())

		pebReopened, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: "/cut-val", FS: pebFS})
		require.NoError(t, err)
		defer func() { _ = pebReopened.Close() }()
		require.Equal(t, coldIdxFormatV3, pebReopened.formatVersion)
		gotCut, ok, err := pebReopened.GetCheckpointCut(2)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, exactDisjoint, gotCut)
	})

	// 3. MemColdIndex v4 snapshot export/install round-trip + v1/v2/v3 compatibility + Wipe/Quarantine clearing.
	t.Run("MemColdIndex_V4SnapshotRoundTripAndCleanup", func(t *testing.T) {
		src := NewMemColdIndex()
		defer func() { _ = src.Close() }()

		ptr1 := makeTestPointerKey(1, 2, 3, 600, 1, 1, 1)
		ptr2 := makeTestPointerKey(1, 2, 3, 601, 1, 1, 2)
		require.NoError(t, src.WriteSpillBatch(1, ColdSpillBatch{
			PtrMetas: []ColdPointerMeta{
				{Pointer: ptr1, ColdCount: 3, ColdFloorMS: 1000, StorageTier: ColdStorageTierPebble, ShallowFIFOBytes: 128, ShallowTombSafeLSN: 42},
				{Pointer: ptr2, ColdCount: 5, ColdFloorMS: 2000, StorageTier: ColdStorageTierODirect},
			},
			ReadyPtrs: []ColdReadyPtrEntry{
				{ScopeL4: ptr1.Scope.L4, MinAtMS: 1000, PointerHash: ptr1.PointerHash(), ColdCount: 3},
				{ScopeL4: ptr2.Scope.L4, MinAtMS: 2000, PointerHash: ptr2.PointerHash(), ColdCount: 5},
			},
			ReadyScopes: []ColdReadyScopeEntry{
				{Scope: ptr1.Scope, MinAtMS: 1000},
				{Scope: ptr2.Scope, MinAtMS: 2000},
			},
		}))
		// Also include a delete marker in 's'/'r' at epoch 2.
		require.NoError(t, src.WriteSpillBatch(2, ColdSpillBatch{
			RetireReadyPtrKeys:   []ColdReadyPtrKey{{ScopeL4: ptr2.Scope.L4, MinAtMS: 2000, PointerHash: ptr2.PointerHash()}},
			RetireReadyScopeKeys: []ColdReadyScopeKey{{MinAtMS: 2000, ScopeL4: ptr2.Scope.L4}},
		}))

		// First pin with empty cutBindings -> still v4 because readyPtrs/readyScopes are non-empty.
		pinEmptyB, filesEmptyB, unpinEmptyB, err := src.PinSnapshotWithHandle()
		require.NoError(t, err)
		rawEmptyB := make([]byte, filesEmptyB[0].Size)
		_, rErr := src.ReadSnapshotChunkForPin(pinEmptyB, filesEmptyB[0].Name, 0, rawEmptyB)
		require.True(t, rErr == nil || rErr == io.EOF)
		require.Equal(t, memColdIndexSnapVersionV4, rawEmptyB[4])

		dst1 := NewMemColdIndex()
		defer func() { _ = dst1.Close() }()
		transferColdIdxSnapshot(t, src, pinEmptyB, filesEmptyB, dst1)
		unpinEmptyB()

		gotRes1, err := dst1.ScanReadyCandidates(ColdReadyScanOptions{
			MaxScopes: 4, MaxPointersPerScope: 4, MaxTotalPointers: 4, MaxPhysicalKeys: 64,
		}, 2, nil)
		require.NoError(t, err)
		require.Len(t, gotRes1.Candidates, 1)
		require.Equal(t, ptr1, gotRes1.Candidates[0].Pointer)

		// Now add cutBinding + scrub sealing, pin v4 again, and transfer to dst2.
		cut := ColdCheckpointCutBinding{
			CutEpoch:                2,
			CheckpointLSN:           900,
			EvictedPtrCount:         2,
			EvictedItemCount:        8,
			EvictedReadyPtrCount:    1,
			EvictedShallowPtrCount:  1,
			EvictedShallowItemCount: 3,
		}
		require.NoError(t, src.RecordCheckpointCut(cut))
		cur := ColdIndexScrubCursor{}
		_, err = src.ScrubStep(context.Background(), &cur, 1000, 1, nil, nil)
		require.NoError(t, err)

		pinFull, filesFull, unpinFull, err := src.PinSnapshotWithHandle()
		require.NoError(t, err)
		dst2 := NewMemColdIndex()
		defer func() { _ = dst2.Close() }()
		transferColdIdxSnapshot(t, src, pinFull, filesFull, dst2)
		unpinFull()

		gotCut, ok, err := dst2.GetCheckpointCut(2)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, cut, gotCut)

		gotPM, ok, err := dst2.GetPointerMeta(ptr1.Scope.L4, ptr1.PointerHash(), 2, nil)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, uint64(42), gotPM.ShallowTombSafeLSN)

		// Installing a v1 snapshot onto dst2 must clear 's' and 'r' via WipeForInstall.
		v1Src := NewMemColdIndex()
		defer func() { _ = v1Src.Close() }()
		e1 := makeTestColdEntry("v1-only", 1, 10, 1000, 1, 1, 1, 1, 0, coldqueue.BlockTypeFIFODedicated, true, false)
		require.NoError(t, v1Src.PutBatch(1, []ColdIndexEntry{e1}))
		pinV1, filesV1, unpinV1, err := v1Src.PinSnapshotWithHandle()
		require.NoError(t, err)
		transferColdIdxSnapshot(t, v1Src, pinV1, filesV1, dst2)
		unpinV1()

		afterWipe, err := dst2.ScanReadyCandidates(ColdReadyScanOptions{
			MaxScopes: 4, MaxPointersPerScope: 4, MaxTotalPointers: 4, MaxPhysicalKeys: 64,
		}, 99, nil)
		require.NoError(t, err)
		require.True(t, afterWipe.Exhausted)
		require.Empty(t, afterWipe.Candidates)

		// Quarantine clears 's' and 'r' on dst1.
		require.NoError(t, dst1.Quarantine(100, time.Unix(1000, 0), slog.LevelWarn))
		afterQuar, err := dst1.ScanReadyCandidates(ColdReadyScanOptions{
			MaxScopes: 4, MaxPointersPerScope: 4, MaxTotalPointers: 4, MaxPhysicalKeys: 64,
		}, 99, nil)
		require.NoError(t, err)
		require.True(t, afterQuar.Exhausted)
		require.Empty(t, afterQuar.Candidates)
	})
}

func TestColdIndexReady_PebbleMigrationV1V2ToV3AndDowngradeGuard(t *testing.T) {
	ctx := context.Background()

	// Build a genuine v2 Pebble directory ("statestore.queue.coldidx/v2") containing
	// 'i', 'g', 'h', v1-format 74 B 'p', 'q', 64 B 'b', and non-zero ScrubSealedEpoch,
	// then open it with current v3 OpenPebbleColdIndex.
	dir := filepath.Join(t.TempDir(), "pebble-v2-to-v3")
	ptr := makeTestPointerKey(1, 2, 3, 700, 1, 2, 3)
	ph := ptr.PointerHash()
	e1 := makeTestColdEntry("v2-item", 1, 10, 1000, 5, 5, 1, 1, 0, coldqueue.BlockTypeFIFODedicated, true, false)
	q1 := makeTestShallowItem(ptr, coldqueue.LaneNormal, "v2-shallow", 10, 1500, 6, 6, "v2-pl")
	var cutID [16]byte
	copy(cutID[:], "v2-cut-binding!!")
	v2Cut := ColdCheckpointCutBinding{
		CutEpoch:             3,
		CheckpointLSN:        400,
		EvictedPtrCount:      1,
		EvictedItemCount:     2,
		EvictedWheelCount:    1,
		ShallowFIFOPtrCount:  1,
		ShallowFIFOItemCount: 1,
		CutID:                cutID,
	}

	v2DB, err := pebble.Open(dir, &pebble.Options{
		Comparer:           coldIndexComparerV2,
		DisableWAL:         true,
		FormatMajorVersion: pebble.FormatNewest,
		Logger:             quietColdIndexLogger{},
	})
	require.NoError(t, err)

	var ik [coldIdxItemKeyLen]byte
	var gk [coldIdxGroupKeyLen]byte
	var gv [coldIdxGroupValLen]byte
	var hk [coldIdxHashKeyLen]byte
	var hv [coldIdxHashLiveValLen]byte
	var pk [coldIdxPtrKeyLen]byte
	var qk [coldIdxQueueKeyLen]byte
	var bk [coldIdxCutBindingKeyLen]byte
	var bvFull [coldIdxCutBindingValLen]byte
	var mBuf [coldIdxMetaValLenV2]byte

	encodeColdIdxItemKey(&ik, e1.ItemIDHash, 3)
	encodeColdIdxGroupKey(&gk, e1.GroupID, e1.ItemIDHash, 3)
	encodeColdIdxGroupVal(&gv, &e1)
	encodeColdIdxHashKey(&hk, ph, 3)
	encodeColdIdxPtrKey(&pk, ptr.Scope.L4, ph, 3)
	encodeColdIdxQueueKey(&qk, ph, q1.Lane, q1.Item.AtMS, q1.Item.ItemIDHash, 3)
	encodeColdIdxCutBindingKey(&bk, v2Cut.CutEpoch)
	encodeColdIdxCutBindingVal(&bvFull, v2Cut)

	// Encode legacy 74-byte v1 'p' value.
	var pv1 [coldIdxPtrLiveValLenV1]byte
	pv1[0] = uint8(ColdStorageTierPebble) << coldIdxPtrFlagTierShift
	pv1[1] = coldIdxPtrValVersionV1
	binary.LittleEndian.PutUint64(pv1[2:10], 2)
	binary.LittleEndian.PutUint64(pv1[18:26], 1500)
	binary.LittleEndian.PutUint64(pv1[58:66], 96)

	require.NoError(t, v2DB.Set(ik[:], encodeColdIdxItemVal(nil, &e1), pebble.NoSync))
	require.NoError(t, v2DB.Set(gk[:], gv[:], pebble.NoSync))
	require.NoError(t, v2DB.Set(hk[:], encodeColdIdxHashVal(&hv, ptr, false), pebble.NoSync))
	require.NoError(t, v2DB.Set(pk[:], pv1[:], pebble.NoSync))
	require.NoError(t, v2DB.Set(qk[:], encodeColdIdxQueueLiveVal(nil, &q1.Item), pebble.NoSync))
	require.NoError(t, v2DB.Set(bk[:], bvFull[:coldIdxCutBindingValLenV3], pebble.NoSync))
	// Persist v2 meta with non-zero ScrubSealedEpoch = 2.
	require.NoError(t, v2DB.Set(coldIdxMetaKey, encodeColdIdxMeta(&mBuf, 3, 3, coldIdxFormatV2, 2), pebble.NoSync))
	require.NoError(t, v2DB.Flush())
	require.NoError(t, v2DB.Close())

	// Open v2 directory with current v3 OpenPebbleColdIndex -> read-only migration to v3!
	idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: dir})
	require.NoError(t, err)
	require.Equal(t, uint64(3), idx.MaxWrittenEpoch())
	require.Equal(t, uint64(3), idx.CommittedEpoch())

	// Verify ScrubSealedEpoch=2 survived migration: writes at epoch <= 2 are rejected.
	require.ErrorIs(t, idx.PutBatch(2, []ColdIndexEntry{e1}), ErrColdIndexInvalidArg)

	// Verify all migrated records ('i', 'g', 'h', v1 'p', 'q', 64 B 'b') are intact.
	gotI, ok, err := idx.GetItem(e1.ItemIDHash, 3, nil)
	require.NoError(t, err)
	require.True(t, ok)
	assertColdEntryEqual(t, e1, gotI, 3, true)

	gotG, err := idx.ItemsByGroup(e1.GroupID, 3, nil)
	require.NoError(t, err)
	require.Len(t, gotG, 1)

	gotP, ok, err := idx.GetPointerMeta(ptr.Scope.L4, ph, 3, nil)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, ptr, gotP.Pointer)
	require.Equal(t, int64(2), gotP.ColdCount)
	require.Equal(t, uint64(0), gotP.ShallowTombSafeLSN)

	gotQ, err := idx.ScanShallowFIFO(ShallowFIFOScanOptions{PointerHash: ph, Lane: coldqueue.LaneNormal, Limit: 10}, 3, nil)
	require.NoError(t, err)
	require.Len(t, gotQ, 1)
	require.Equal(t, []byte("v2-pl"), gotQ[0].Item.Payload)

	gotB, ok, err := idx.GetCheckpointCut(3)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, v2Cut, gotB)

	// Write new v3 's'/'r' + v2 'p' records, flush, and close.
	require.NoError(t, idx.WriteSpillBatch(4, ColdSpillBatch{
		PtrMetas:    []ColdPointerMeta{{Pointer: ptr, ColdCount: 2, ColdFloorMS: 1500, StorageTier: ColdStorageTierPebble, ShallowFIFOBytes: 96, ShallowTombSafeLSN: 555}},
		ReadyPtrs:   []ColdReadyPtrEntry{{ScopeL4: ptr.Scope.L4, MinAtMS: 1500, PointerHash: ph, ColdCount: 2}},
		ReadyScopes: []ColdReadyScopeEntry{{Scope: ptr.Scope, MinAtMS: 1500}},
	}))
	require.NoError(t, idx.Flush(ctx))
	require.NoError(t, idx.Close())

	// Failed downgrade onto v2 and v1 comparers must be rejected BEFORE SST compaction.
	for _, legacyCmp := range []*pebble.Comparer{coldIndexComparerV2, coldIndexComparerV1} {
		badDB, openErr := pebble.Open(dir, &pebble.Options{
			Comparer:           legacyCmp,
			DisableWAL:         true,
			FormatMajorVersion: pebble.FormatNewest,
			Logger:             quietColdIndexLogger{},
		})
		require.Error(t, openErr, "downgrade to %s must be rejected", legacyCmp.Name)
		if badDB != nil {
			_ = badDB.Close()
		}
	}

	// Reopen on v3 after failed downgrades and verify all data including 's'/'r' and v2 'p' remain readable.
	reopened, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: dir})
	require.NoError(t, err)
	defer func() { _ = reopened.Close() }()

	gotP4, ok, err := reopened.GetPointerMeta(ptr.Scope.L4, ph, 4, nil)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, uint64(555), gotP4.ShallowTombSafeLSN)

	gotReady, err := reopened.ScanReadyCandidates(ColdReadyScanOptions{
		MaxScopes: 4, MaxPointersPerScope: 4, MaxTotalPointers: 4, MaxPhysicalKeys: 32,
	}, 4, nil)
	require.NoError(t, err)
	require.Len(t, gotReady.Candidates, 1)
	require.Equal(t, ptr, gotReady.Candidates[0].Pointer)
	require.Equal(t, int64(1500), gotReady.Candidates[0].MinAtMS)
}

func TestColdIndexReady_PebbleCrashableVFS_CrashCuts(t *testing.T) {
	ctx := context.Background()
	const dir = "/crash-ready-coldidx"

	ptr1 := makeTestPointerKey(1, 2, 3, 800, 1, 1, 1)
	ptr2 := makeTestPointerKey(1, 2, 3, 800, 1, 1, 2)
	ptr3 := makeTestPointerKey(1, 2, 3, 801, 1, 1, 1)

	// Cut 1: unflushed 's'/'r' batch is lost on power loss.
	fs1 := vfs.NewCrashableMem()
	idx1, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: dir, FS: fs1, MemTableBytes: 2 << 20})
	require.NoError(t, err)
	require.NoError(t, idx1.WriteSpillBatch(1, ColdSpillBatch{
		PtrMetas:    []ColdPointerMeta{{Pointer: ptr1, ColdCount: 2, ColdFloorMS: 1000}},
		ReadyPtrs:   []ColdReadyPtrEntry{{ScopeL4: ptr1.Scope.L4, MinAtMS: 1000, PointerHash: ptr1.PointerHash(), ColdCount: 2}},
		ReadyScopes: []ColdReadyScopeEntry{{Scope: ptr1.Scope, MinAtMS: 1000}},
	}))
	crashed1 := fs1.CrashClone(vfs.CrashCloneCfg{UnsyncedDataPercent: 0})
	_ = idx1.Close()

	rec1, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: dir, FS: crashed1, MemTableBytes: 2 << 20})
	require.NoError(t, err)
	require.Equal(t, uint64(0), rec1.MaxWrittenEpoch())
	res1, err := rec1.ScanReadyCandidates(ColdReadyScanOptions{MaxScopes: 4, MaxPointersPerScope: 4, MaxTotalPointers: 4, MaxPhysicalKeys: 32}, 1, nil)
	require.NoError(t, err)
	require.Empty(t, res1.Candidates)
	require.NoError(t, rec1.Close())

	// Cut 2: committed ep=1 + flushed pre-checkpoint uncommitted ep=2 + invalid mixed batch rejection.
	fs2 := vfs.NewCrashableMem()
	idx2, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: dir, FS: fs2, MemTableBytes: 2 << 20})
	require.NoError(t, err)
	require.NoError(t, idx2.WriteSpillBatch(1, ColdSpillBatch{
		PtrMetas:    []ColdPointerMeta{{Pointer: ptr1, ColdCount: 2, ColdFloorMS: 1000, ShallowTombSafeLSN: 11}},
		ReadyPtrs:   []ColdReadyPtrEntry{{ScopeL4: ptr1.Scope.L4, MinAtMS: 1000, PointerHash: ptr1.PointerHash(), ColdCount: 2}},
		ReadyScopes: []ColdReadyScopeEntry{{Scope: ptr1.Scope, MinAtMS: 1000}},
	}))
	require.NoError(t, idx2.RecordCheckpointCut(ColdCheckpointCutBinding{
		CutEpoch:             1,
		CheckpointLSN:        100,
		EvictedPtrCount:      1,
		EvictedItemCount:     2,
		EvictedReadyPtrCount: 1,
	}))
	require.NoError(t, idx2.Flush(ctx))

	// Invalid mixed live+retire batch on 's' and 'r' at epoch 99 must not mutate state or MaxWrittenEpoch.
	require.ErrorIs(t, idx2.WriteSpillBatch(99, ColdSpillBatch{
		ReadyPtrs:          []ColdReadyPtrEntry{{ScopeL4: ptr2.Scope.L4, MinAtMS: 500, PointerHash: ptr2.PointerHash(), ColdCount: 1}},
		RetireReadyPtrKeys: []ColdReadyPtrKey{{ScopeL4: ptr2.Scope.L4, MinAtMS: 500, PointerHash: ptr2.PointerHash()}},
	}), ErrColdIndexInvalidArg)
	require.Equal(t, uint64(1), idx2.MaxWrittenEpoch())

	// Flush ep=2 WITHOUT 0x13 commit (moves head to 500) -> crash.
	require.NoError(t, idx2.WriteSpillBatch(2, ColdSpillBatch{
		PtrMetas:             []ColdPointerMeta{{Pointer: ptr2, ColdCount: 1, ColdFloorMS: 500}},
		ReadyPtrs:            []ColdReadyPtrEntry{{ScopeL4: ptr2.Scope.L4, MinAtMS: 500, PointerHash: ptr2.PointerHash(), ColdCount: 1}},
		RetireReadyScopeKeys: []ColdReadyScopeKey{{MinAtMS: 1000, ScopeL4: ptr1.Scope.L4}},
		ReadyScopes:          []ColdReadyScopeEntry{{Scope: ptr2.Scope, MinAtMS: 500}},
	}))
	require.NoError(t, idx2.Flush(ctx))

	crashed2 := fs2.CrashClone(vfs.CrashCloneCfg{UnsyncedDataPercent: 0})
	_ = idx2.Close()

	// Recovery aborts [2..2], writes ep=3 + commits 0x13 cut binding, flushes, and crashes again.
	rec2, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: dir, FS: crashed2, MemTableBytes: 2 << 20})
	require.NoError(t, err)
	require.Equal(t, uint64(2), rec2.MaxWrittenEpoch())
	aborted := []EpochRange{{From: 2, To: 2}}

	require.NoError(t, rec2.WriteSpillBatch(3, ColdSpillBatch{
		PtrMetas:    []ColdPointerMeta{{Pointer: ptr3, ColdCount: 4, ColdFloorMS: 1500, ShallowTombSafeLSN: 33}},
		ReadyPtrs:   []ColdReadyPtrEntry{{ScopeL4: ptr3.Scope.L4, MinAtMS: 1500, PointerHash: ptr3.PointerHash(), ColdCount: 4}},
		ReadyScopes: []ColdReadyScopeEntry{{Scope: ptr3.Scope, MinAtMS: 1500}},
	}))
	require.NoError(t, rec2.RecordCheckpointCut(ColdCheckpointCutBinding{
		CutEpoch:                3,
		CheckpointLSN:           300,
		EvictedPtrCount:         2,
		EvictedItemCount:        6,
		EvictedReadyPtrCount:    2,
		EvictedShallowPtrCount:  1,
		EvictedShallowItemCount: 4,
	}))
	require.NoError(t, rec2.Flush(ctx))

	crashed3 := crashed2.CrashClone(vfs.CrashCloneCfg{UnsyncedDataPercent: 0})
	require.NoError(t, rec2.Close())

	// Cut 3: post-commit recovery sees ep=1 and ep=3, while aborted ep=2 is invisible.
	rec3, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: dir, FS: crashed3, MemTableBytes: 2 << 20})
	require.NoError(t, err)
	defer func() { _ = rec3.Close() }()

	res3, err := rec3.ScanReadyCandidates(ColdReadyScanOptions{
		MaxScopes: 4, MaxPointersPerScope: 4, MaxTotalPointers: 8, MaxPhysicalKeys: 64,
	}, 3, aborted)
	require.NoError(t, err)
	require.True(t, res3.Exhausted)
	require.Len(t, res3.Candidates, 2)
	require.Equal(t, ptr1, res3.Candidates[0].Pointer)
	require.Equal(t, int64(1000), res3.Candidates[0].MinAtMS)
	require.Equal(t, ptr3, res3.Candidates[1].Pointer)
	require.Equal(t, int64(1500), res3.Candidates[1].MinAtMS)

	gotCut3, ok, err := rec3.GetCheckpointCut(3)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, int64(2), gotCut3.EvictedReadyPtrCount)
	require.Equal(t, int64(1), gotCut3.EvictedShallowPtrCount)
	require.Equal(t, int64(4), gotCut3.EvictedShallowItemCount)
}

func TestColdIndexReady_ScrubReclaimsReadyPrefixes(t *testing.T) {
	sharedCache := pebble.NewCache(4 << 20)
	defer sharedCache.Unref()

	type rawReadyKeys struct {
		readyPtrs   map[ColdReadyPtrKey][]uint64
		readyScopes map[ColdReadyScopeKey][]uint64
		cutBindings []uint64
	}
	inspectRaw := func(t *testing.T, idx ColdIndex) rawReadyKeys {
		t.Helper()
		res := rawReadyKeys{
			readyPtrs:   make(map[ColdReadyPtrKey][]uint64),
			readyScopes: make(map[ColdReadyScopeKey][]uint64),
		}
		switch ci := idx.(type) {
		case *MemColdIndex:
			ci.mu.Lock()
			defer ci.mu.Unlock()
			for _, byKey := range ci.readyPtrs {
				for k, byEp := range byKey {
					for ep := range byEp {
						res.readyPtrs[k] = append(res.readyPtrs[k], ep)
					}
					sort.Slice(res.readyPtrs[k], func(i, j int) bool { return res.readyPtrs[k][i] < res.readyPtrs[k][j] })
				}
			}
			for k, byEp := range ci.readyScopes {
				for ep := range byEp {
					res.readyScopes[k] = append(res.readyScopes[k], ep)
				}
				sort.Slice(res.readyScopes[k], func(i, j int) bool { return res.readyScopes[k][i] < res.readyScopes[k][j] })
			}
			for ep := range ci.cutBindings {
				res.cutBindings = append(res.cutBindings, ep)
			}
		case *PebbleColdIndex:
			ci.mu.RLock()
			defer ci.mu.RUnlock()
			it, err := ci.db.NewIter(nil)
			require.NoError(t, err)
			defer func() { require.NoError(t, it.Close()) }()
			for ok := it.First(); ok; ok = it.Next() {
				pk := it.Key()
				switch pk[0] {
				case coldIdxPrefixReadyPtr:
					require.Len(t, pk, coldIdxReadyPtrKeyLen)
					var k ColdReadyPtrKey
					copy(k.ScopeL4[:], pk[1:17])
					k.MinAtMS = decodeOrderInt64(pk[17:25])
					copy(k.PointerHash[:], pk[25:41])
					ep := ^binary.BigEndian.Uint64(pk[41:49])
					res.readyPtrs[k] = append(res.readyPtrs[k], ep)
				case coldIdxPrefixReadyScope:
					require.Len(t, pk, coldIdxReadyScopeKeyLen)
					var k ColdReadyScopeKey
					k.MinAtMS = decodeOrderInt64(pk[1:9])
					copy(k.ScopeL4[:], pk[9:25])
					ep := ^binary.BigEndian.Uint64(pk[25:33])
					res.readyScopes[k] = append(res.readyScopes[k], ep)
				case coldIdxPrefixCutBinding:
					require.Len(t, pk, coldIdxCutBindingKeyLen)
					ep := ^binary.BigEndian.Uint64(pk[1:9])
					res.cutBindings = append(res.cutBindings, ep)
				}
			}
			require.NoError(t, it.Error())
			for k := range res.readyPtrs {
				sort.Slice(res.readyPtrs[k], func(i, j int) bool { return res.readyPtrs[k][i] < res.readyPtrs[k][j] })
			}
			for k := range res.readyScopes {
				sort.Slice(res.readyScopes[k], func(i, j int) bool { return res.readyScopes[k][i] < res.readyScopes[k][j] })
			}
		default:
			t.Fatalf("unexpected ColdIndex type %T", idx)
		}
		sort.Slice(res.cutBindings, func(i, j int) bool { return res.cutBindings[i] < res.cutBindings[j] })
		return res
	}

	ptrLive := makeTestPointerKey(1, 2, 3, 900, 1, 1, 1)
	ptrRetired := makeTestPointerKey(1, 2, 3, 901, 1, 1, 1)
	ptrAborted := makeTestPointerKey(1, 2, 3, 902, 1, 1, 1)
	ptrFuture := makeTestPointerKey(1, 2, 3, 903, 1, 1, 1)

	const maxEpoch uint64 = 5
	aborted := []EpochRange{{From: 2, To: 2}}

	for _, maxKeys := range []int{1, 2, 100} {
		for _, b := range coldIndexBackends(sharedCache) {
			t.Run(b.name+"_maxKeys_"+string(rune('0'+min(maxKeys, 9))), func(t *testing.T) {
				idx := b.open(t)

				// Epoch 1: baseline live records for ptrLive and ptrRetired.
				require.NoError(t, idx.WriteSpillBatch(1, ColdSpillBatch{
					PtrMetas: []ColdPointerMeta{
						{Pointer: ptrLive, ColdCount: 1, ColdFloorMS: 1000},
						{Pointer: ptrRetired, ColdCount: 1, ColdFloorMS: 1100},
					},
					ReadyPtrs: []ColdReadyPtrEntry{
						{ScopeL4: ptrLive.Scope.L4, MinAtMS: 1000, PointerHash: ptrLive.PointerHash(), ColdCount: 1},
						{ScopeL4: ptrRetired.Scope.L4, MinAtMS: 1100, PointerHash: ptrRetired.PointerHash(), ColdCount: 1},
					},
					ReadyScopes: []ColdReadyScopeEntry{
						{Scope: ptrLive.Scope, MinAtMS: 1000},
						{Scope: ptrRetired.Scope, MinAtMS: 1100},
					},
				}))
				require.NoError(t, idx.RecordCheckpointCut(ColdCheckpointCutBinding{CutEpoch: 1, CheckpointLSN: 10}))

				// Epoch 2 (aborted): stale writes on ptrLive and ptrAborted.
				require.NoError(t, idx.WriteSpillBatch(2, ColdSpillBatch{
					PtrMetas: []ColdPointerMeta{{Pointer: ptrAborted, ColdCount: 1, ColdFloorMS: 1200}},
					ReadyPtrs: []ColdReadyPtrEntry{
						{ScopeL4: ptrLive.Scope.L4, MinAtMS: 1000, PointerHash: ptrLive.PointerHash(), ColdCount: 99},
						{ScopeL4: ptrAborted.Scope.L4, MinAtMS: 1200, PointerHash: ptrAborted.PointerHash(), ColdCount: 1},
					},
					ReadyScopes: []ColdReadyScopeEntry{
						{Scope: ptrLive.Scope, MinAtMS: 1000},
						{Scope: ptrAborted.Scope, MinAtMS: 1200},
					},
				}))

				// Epoch 4: retire ptrRetired in 's' and 'r'.
				require.NoError(t, idx.WriteSpillBatch(4, ColdSpillBatch{
					RetireReadyPtrKeys:   []ColdReadyPtrKey{{ScopeL4: ptrRetired.Scope.L4, MinAtMS: 1100, PointerHash: ptrRetired.PointerHash()}},
					RetireReadyScopeKeys: []ColdReadyScopeKey{{MinAtMS: 1100, ScopeL4: ptrRetired.Scope.L4}},
				}))

				// Epoch 5 (== maxEpoch): newer live version of ptrLive (shadows ep=1).
				require.NoError(t, idx.WriteSpillBatch(5, ColdSpillBatch{
					ReadyPtrs:   []ColdReadyPtrEntry{{ScopeL4: ptrLive.Scope.L4, MinAtMS: 1000, PointerHash: ptrLive.PointerHash(), ColdCount: 5}},
					ReadyScopes: []ColdReadyScopeEntry{{Scope: ptrLive.Scope, MinAtMS: 1000}},
				}))
				require.NoError(t, idx.RecordCheckpointCut(ColdCheckpointCutBinding{CutEpoch: 5, CheckpointLSN: 50}))

				// Epoch 6 (> maxEpoch): future uncommitted write must survive scrub untouched.
				require.NoError(t, idx.WriteSpillBatch(6, ColdSpillBatch{
					PtrMetas: []ColdPointerMeta{{Pointer: ptrFuture, ColdCount: 1, ColdFloorMS: 1300}},
					ReadyPtrs: []ColdReadyPtrEntry{
						{ScopeL4: ptrLive.Scope.L4, MinAtMS: 1000, PointerHash: ptrLive.PointerHash(), ColdCount: 6},
						{ScopeL4: ptrFuture.Scope.L4, MinAtMS: 1300, PointerHash: ptrFuture.PointerHash(), ColdCount: 1},
					},
					ReadyScopes: []ColdReadyScopeEntry{
						{Scope: ptrLive.Scope, MinAtMS: 1000},
						{Scope: ptrFuture.Scope, MinAtMS: 1300},
					},
				}))

				var cur ColdIndexScrubCursor
				steps := 0
				for {
					st, err := idx.ScrubStepWithPtrMeta(context.Background(), &cur, maxKeys, maxEpoch, aborted, nil)
					require.NoError(t, err)
					steps++
					if st.Done {
						break
					}
					require.Less(t, steps, 200, "scrub must make strict progress")
				}
				require.Equal(t, coldIdxScrubPhaseDone, cur.Phase)
				if maxKeys == 1 {
					require.Greater(t, steps, 5, "small maxKeys should exercise multi-step cursor resumption")
				}

				raw := inspectRaw(t, idx)
				livePtrKey := ColdReadyPtrKey{ScopeL4: ptrLive.Scope.L4, MinAtMS: 1000, PointerHash: ptrLive.PointerHash()}
				liveScopeKey := ColdReadyScopeKey{MinAtMS: 1000, ScopeL4: ptrLive.Scope.L4}
				futurePtrKey := ColdReadyPtrKey{ScopeL4: ptrFuture.Scope.L4, MinAtMS: 1300, PointerHash: ptrFuture.PointerHash()}
				futureScopeKey := ColdReadyScopeKey{MinAtMS: 1300, ScopeL4: ptrFuture.Scope.L4}

				// Only ep=5 (live at maxEpoch) and ep=6 (future > maxEpoch) remain for ptrLive;
				// ep=1 (shadowed), ep=2 (aborted), and retired ptrRetired (ep=1 & ep=4) are gone!
				require.Equal(t, map[ColdReadyPtrKey][]uint64{
					livePtrKey:   {5, 6},
					futurePtrKey: {6},
				}, raw.readyPtrs)
				require.Equal(t, map[ColdReadyScopeKey][]uint64{
					liveScopeKey:   {5, 6},
					futureScopeKey: {6},
				}, raw.readyScopes)
				// Cut binding < maxEpoch (1) pruned; cut binding == maxEpoch (5) preserved.
				require.Equal(t, []uint64{5}, raw.cutBindings)

				// Logical scan at maxEpoch=5 returns ptrLive with ColdCount=5.
				res5, err := idx.ScanReadyCandidates(ColdReadyScanOptions{
					MaxScopes: 4, MaxPointersPerScope: 4, MaxTotalPointers: 4, MaxPhysicalKeys: 32,
				}, maxEpoch, aborted)
				require.NoError(t, err)
				require.Len(t, res5.Candidates, 1)
				require.Equal(t, ptrLive, res5.Candidates[0].Pointer)
				require.Equal(t, int64(5), res5.Candidates[0].ColdCount)
				require.Equal(t, uint64(5), res5.Candidates[0].SpillEpoch)

				// Logical scan at epoch=6 returns both ptrLive (ColdCount=6) and ptrFuture.
				res6, err := idx.ScanReadyCandidates(ColdReadyScanOptions{
					MaxScopes: 4, MaxPointersPerScope: 4, MaxTotalPointers: 4, MaxPhysicalKeys: 32,
				}, 6, aborted)
				require.NoError(t, err)
				require.Len(t, res6.Candidates, 2)
				require.Equal(t, int64(6), res6.Candidates[0].ColdCount)
				require.Equal(t, ptrFuture, res6.Candidates[1].Pointer)
			})
		}
	}
}

func TestColdIndexReady_PreScrubTombstonesSeekAndCursorProgress(t *testing.T) {
	sharedCache := pebble.NewCache(4 << 20)
	defer sharedCache.Unref()

	t.Run("PreScrubOlderTombstonesBypassed", func(t *testing.T) {
		backends := coldIndexBackends(sharedCache)
		var baseline ColdReadyScanResult

		scopePtrA := makeTestPointerKey(1, 10, 100, 2100, 1, 1, 100)
		scopePtrB := makeTestPointerKey(1, 10, 100, 2100, 1, 1, 101)
		scope := scopePtrA.Scope

		for bi, b := range backends {
			idx := b.open(t)

			// Seed 50 pointers at timestamps 100..149 plus 2 pointers at 500 and 510.
			var ep1 ColdSpillBatch
			var retireOld []ColdReadyPtrKey
			for i := 0; i < 50; i++ {
				p := makeTestPointerKey(1, 10, 100, 2100, 1, 1, uint64(i+1))
				at := int64(100 + i)
				ep1.PtrMetas = append(ep1.PtrMetas, ColdPointerMeta{Pointer: p, ColdCount: 1, ColdFloorMS: at})
				ep1.ReadyPtrs = append(ep1.ReadyPtrs, ColdReadyPtrEntry{
					ScopeL4:     scope.L4,
					MinAtMS:     at,
					PointerHash: p.PointerHash(),
					ColdCount:   1,
				})
				retireOld = append(retireOld, ColdReadyPtrKey{
					ScopeL4:     scope.L4,
					MinAtMS:     at,
					PointerHash: p.PointerHash(),
				})
			}
			ep1.PtrMetas = append(ep1.PtrMetas,
				ColdPointerMeta{Pointer: scopePtrA, ColdCount: 2, ColdFloorMS: 500},
				ColdPointerMeta{Pointer: scopePtrB, ColdCount: 3, ColdFloorMS: 510},
			)
			ep1.ReadyPtrs = append(ep1.ReadyPtrs,
				ColdReadyPtrEntry{ScopeL4: scope.L4, MinAtMS: 500, PointerHash: scopePtrA.PointerHash(), ColdCount: 2},
				ColdReadyPtrEntry{ScopeL4: scope.L4, MinAtMS: 510, PointerHash: scopePtrB.PointerHash(), ColdCount: 3},
			)
			ep1.ReadyScopes = []ColdReadyScopeEntry{{Scope: scope, MinAtMS: 100}}
			require.NoError(t, idx.WriteSpillBatch(1, ep1))

			// Epoch 2: retire all 50 earlier 's' entries and advance 'r' head to 500 (no scrub yet).
			require.NoError(t, idx.WriteSpillBatch(2, ColdSpillBatch{
				RetireReadyPtrKeys:   retireOld,
				RetireReadyScopeKeys: []ColdReadyScopeKey{{MinAtMS: 100, ScopeL4: scope.L4}},
				ReadyScopes:          []ColdReadyScopeEntry{{Scope: scope, MinAtMS: 500}},
			}))

			// With MaxPhysicalKeys=8 (far below 50*2=100 retired 's' keys), ScanReadyCandidates must
			// seek 's' directly to rMinAtMS=500 and finish without exhausting budget.
			res, err := idx.ScanReadyCandidates(ColdReadyScanOptions{
				MaxScopes:           4,
				MaxPointersPerScope: 4,
				MaxTotalPointers:    4,
				MaxPhysicalKeys:     8,
			}, 2, nil)
			require.NoError(t, err)
			require.True(t, res.Exhausted)
			require.False(t, res.HitPhysicalBudget)
			require.False(t, res.HasNextCursor)
			require.False(t, res.HasNextPtrCursor)
			require.Len(t, res.Candidates, 2)
			require.Equal(t, scopePtrA, res.Candidates[0].Pointer)
			require.Equal(t, int64(500), res.Candidates[0].MinAtMS)
			require.Equal(t, scopePtrB, res.Candidates[1].Pointer)
			require.Equal(t, int64(510), res.Candidates[1].MinAtMS)
			require.LessOrEqual(t, res.PhysicalKeysExamined, 8)

			if bi == 0 {
				baseline = res
			} else {
				require.Equal(t, baseline, res, "backend %s diverged", b.name)
			}
		}
	})

	t.Run("RetiredTombstonesAtOrAfterHeadAdvanceWithoutLivelock", func(t *testing.T) {
		backends := coldIndexBackends(sharedCache)

		firstPtr := makeTestPointerKey(1, 10, 100, 2200, 1, 1, 1)
		latePtr := makeTestPointerKey(1, 10, 100, 2200, 1, 1, 99)
		nextScopePtr := makeTestPointerKey(1, 10, 100, 2201, 1, 1, 1)
		scope := firstPtr.Scope

		var baseCandPages []ColdReadyScanResult
		var baseListPages []ColdReadyPtrListResult

		for bi, b := range backends {
			idx := b.open(t)

			var ep1 ColdSpillBatch
			var retireMid []ColdReadyPtrKey
			ep1.PtrMetas = append(ep1.PtrMetas,
				ColdPointerMeta{Pointer: firstPtr, ColdCount: 1, ColdFloorMS: 1000},
				ColdPointerMeta{Pointer: latePtr, ColdCount: 4, ColdFloorMS: 1200},
				ColdPointerMeta{Pointer: nextScopePtr, ColdCount: 5, ColdFloorMS: 1300},
			)
			ep1.ReadyPtrs = append(ep1.ReadyPtrs,
				ColdReadyPtrEntry{ScopeL4: scope.L4, MinAtMS: 1000, PointerHash: firstPtr.PointerHash(), ColdCount: 1},
				ColdReadyPtrEntry{ScopeL4: scope.L4, MinAtMS: 1200, PointerHash: latePtr.PointerHash(), ColdCount: 4},
				ColdReadyPtrEntry{ScopeL4: nextScopePtr.Scope.L4, MinAtMS: 1300, PointerHash: nextScopePtr.PointerHash(), ColdCount: 5},
			)
			ep1.ReadyScopes = append(ep1.ReadyScopes,
				ColdReadyScopeEntry{Scope: scope, MinAtMS: 1000},
				ColdReadyScopeEntry{Scope: nextScopePtr.Scope, MinAtMS: 1300},
			)
			// 12 intermediate 's' keys between 1010 and 1120 that will be retired in epoch 2.
			for i := 0; i < 12; i++ {
				p := makeTestPointerKey(1, 10, 100, 2200, 1, 1, uint64(10+i))
				at := int64(1010 + i*10)
				ep1.PtrMetas = append(ep1.PtrMetas, ColdPointerMeta{Pointer: p, ColdCount: 1, ColdFloorMS: at})
				ep1.ReadyPtrs = append(ep1.ReadyPtrs, ColdReadyPtrEntry{
					ScopeL4:     scope.L4,
					MinAtMS:     at,
					PointerHash: p.PointerHash(),
					ColdCount:   1,
				})
				retireMid = append(retireMid, ColdReadyPtrKey{
					ScopeL4:     scope.L4,
					MinAtMS:     at,
					PointerHash: p.PointerHash(),
				})
			}
			require.NoError(t, idx.WriteSpillBatch(1, ep1))
			require.NoError(t, idx.WriteSpillBatch(2, ColdSpillBatch{
				RetireReadyPtrKeys: retireMid,
			}))

			// 1. ScanReadyCandidates with MaxPhysicalKeys=4 must advance across all 12 tombstones
			// via in-scope pointer cursor without livelocking, reaching latePtr and nextScopePtr.
			var candPages []ColdReadyScanResult
			var gotCands []ColdReadyCandidate
			var (
				hasCur           bool
				afterMS          int64
				afterL4          [16]byte
				hasPtrCur        bool
				afterPMS         int64
				afterPH          coldqueue.PointerHash
				resumeStage      ColdReadyScanStage
				beforeEp         uint64
				resumeColdCount  int64
				resumeSpillEpoch uint64
				sawBudget        bool
				exhausted        bool
			)
			for step := 0; step < 32; step++ {
				res, err := idx.ScanReadyCandidates(ColdReadyScanOptions{
					HasCursor:           hasCur,
					AfterMinAtMS:        afterMS,
					AfterScopeL4:        afterL4,
					HasPtrCursor:        hasPtrCur,
					AfterPtrMinAtMS:     afterPMS,
					AfterPointerHash:    afterPH,
					ResumeStage:         resumeStage,
					BeforeEpoch:         beforeEp,
					ResumeColdCount:     resumeColdCount,
					ResumeSpillEpoch:    resumeSpillEpoch,
					MaxScopes:           10,
					MaxPointersPerScope: 10,
					MaxTotalPointers:    10,
					MaxPhysicalKeys:     4,
				}, 2, nil)
				require.NoError(t, err)
				require.LessOrEqual(t, res.PhysicalKeysExamined, 4)
				candPages = append(candPages, res)
				gotCands = append(gotCands, res.Candidates...)
				if res.HitPhysicalBudget {
					sawBudget = true
				}
				if res.Exhausted {
					exhausted = true
					break
				}
				require.True(t, res.HasNextCursor)
				hasCur = true
				afterMS = res.NextAfterMinAtMS
				afterL4 = res.NextAfterScopeL4
				hasPtrCur = res.HasNextPtrCursor
				afterPMS = res.NextAfterPtrMinAtMS
				afterPH = res.NextAfterPointerHash
				resumeStage = res.NextResumeStage
				beforeEp = res.NextBeforeEpoch
				resumeColdCount = res.NextResumeColdCount
				resumeSpillEpoch = res.NextResumeSpillEpoch
			}
			require.True(t, exhausted, "ScanReadyCandidates must terminate without livelock")
			require.True(t, sawBudget, "tight MaxPhysicalKeys should trigger HitPhysicalBudget")
			require.Len(t, gotCands, 3)
			require.Equal(t, firstPtr, gotCands[0].Pointer)
			require.Equal(t, latePtr, gotCands[1].Pointer)
			require.Equal(t, nextScopePtr, gotCands[2].Pointer)

			// 2. ScanReadyPointersByScope with MaxPhysicalKeys=4 must advance via NextAfter cursor
			// across tombstone-only pages and return [firstPtr, latePtr].
			var listPages []ColdReadyPtrListResult
			var gotList []ColdReadyPtrEntry
			var (
				listHasCur      bool
				listAfterMS     int64
				listAfterHash   coldqueue.PointerHash
				listHasEpochCur bool
				listBeforeEp    uint64
				listSawBudget   bool
				listDone        bool
			)
			for step := 0; step < 32; step++ {
				res, err := idx.ScanReadyPointersByScope(ColdReadyPtrListOptions{
					ScopeL4:          scope.L4,
					HasCursor:        listHasCur,
					AfterMinAtMS:     listAfterMS,
					AfterPointerHash: listAfterHash,
					HasEpochCursor:   listHasEpochCur,
					BeforeEpoch:      listBeforeEp,
					Limit:            10,
					MaxPhysicalKeys:  4,
				}, 2, nil)
				require.NoError(t, err)
				require.LessOrEqual(t, res.PhysicalKeysExamined, 4)
				listPages = append(listPages, res)
				gotList = append(gotList, res.Entries...)
				if res.HitPhysicalBudget {
					listSawBudget = true
				}
				if !res.HasMore {
					listDone = true
					break
				}
				require.True(t, res.HasNextCursor, "HasMore=true must carry a resume cursor")
				listHasCur = true
				listAfterMS = res.NextAfterMinAtMS
				listAfterHash = res.NextAfterPointerHash
				listHasEpochCur = res.HasNextEpochCursor
				listBeforeEp = res.NextBeforeEpoch
			}
			require.True(t, listDone, "ScanReadyPointersByScope must terminate without livelock")
			require.True(t, listSawBudget)
			require.Len(t, gotList, 2)
			require.Equal(t, firstPtr.PointerHash(), gotList[0].PointerHash)
			require.Equal(t, latePtr.PointerHash(), gotList[1].PointerHash)

			if bi == 0 {
				baseCandPages = candPages
				baseListPages = listPages
			} else {
				require.Equal(t, baseCandPages, candPages, "backend %s diverged on ScanReadyCandidates pages", b.name)
				require.Equal(t, baseListPages, listPages, "backend %s diverged on ScanReadyPointersByScope pages", b.name)
			}
		}
	})

	t.Run("MidScopeMaxTotalPointersResumeZeroDrops", func(t *testing.T) {
		backends := coldIndexBackends(sharedCache)

		p1 := makeTestPointerKey(1, 10, 100, 2300, 1, 1, 1)
		p2 := makeTestPointerKey(1, 10, 100, 2300, 1, 1, 2)
		p3 := makeTestPointerKey(1, 10, 100, 2300, 1, 1, 3)
		scope := p1.Scope

		var baseP1, baseP2, baseQuotaSingle, baseQuotaMulti ColdReadyScanResult

		for bi, b := range backends {
			idx := b.open(t)
			require.NoError(t, idx.WriteSpillBatch(1, ColdSpillBatch{
				PtrMetas: []ColdPointerMeta{
					{Pointer: p1, ColdCount: 1, ColdFloorMS: 1000},
					{Pointer: p2, ColdCount: 2, ColdFloorMS: 1010},
					{Pointer: p3, ColdCount: 3, ColdFloorMS: 1020},
				},
				ReadyPtrs: []ColdReadyPtrEntry{
					{ScopeL4: scope.L4, MinAtMS: 1000, PointerHash: p1.PointerHash(), ColdCount: 1},
					{ScopeL4: scope.L4, MinAtMS: 1010, PointerHash: p2.PointerHash(), ColdCount: 2},
					{ScopeL4: scope.L4, MinAtMS: 1020, PointerHash: p3.PointerHash(), ColdCount: 3},
				},
				ReadyScopes: []ColdReadyScopeEntry{{Scope: scope, MinAtMS: 1000}},
			}))

			// MaxTotalPointers=2 < MaxPointersPerScope=4 stops mid-scope on the only scope.
			page1, err := idx.ScanReadyCandidates(ColdReadyScanOptions{
				MaxScopes:           4,
				MaxPointersPerScope: 4,
				MaxTotalPointers:    2,
				MaxPhysicalKeys:     64,
			}, 1, nil)
			require.NoError(t, err)
			require.False(t, page1.Exhausted)
			require.True(t, page1.HasNextCursor)
			require.Equal(t, int64(1000), page1.NextAfterMinAtMS)
			require.Equal(t, scope.L4, page1.NextAfterScopeL4)
			require.True(t, page1.HasNextPtrCursor)
			require.Equal(t, int64(1010), page1.NextAfterPtrMinAtMS)
			require.Equal(t, p2.PointerHash(), page1.NextAfterPointerHash)
			require.Len(t, page1.Candidates, 2)
			require.Equal(t, p1, page1.Candidates[0].Pointer)
			require.Equal(t, p2, page1.Candidates[1].Pointer)

			page2, err := idx.ScanReadyCandidates(ColdReadyScanOptions{
				HasCursor:           page1.HasNextCursor,
				AfterMinAtMS:        page1.NextAfterMinAtMS,
				AfterScopeL4:        page1.NextAfterScopeL4,
				HasPtrCursor:        page1.HasNextPtrCursor,
				AfterPtrMinAtMS:     page1.NextAfterPtrMinAtMS,
				AfterPointerHash:    page1.NextAfterPointerHash,
				MaxScopes:           4,
				MaxPointersPerScope: 4,
				MaxTotalPointers:    2,
				MaxPhysicalKeys:     64,
			}, 1, nil)
			require.NoError(t, err)
			require.True(t, page2.Exhausted)
			require.False(t, page2.HasNextCursor)
			require.False(t, page2.HasNextPtrCursor)
			require.Len(t, page2.Candidates, 1)
			require.Equal(t, p3, page2.Candidates[0].Pointer)

			// When MaxPointersPerScope == MaxTotalPointers == 2 on a single scope, per-scope quota
			// completes and Exhausted becomes true with no next cursor.
			quotaSingle, err := idx.ScanReadyCandidates(ColdReadyScanOptions{
				MaxScopes:           4,
				MaxPointersPerScope: 2,
				MaxTotalPointers:    2,
				MaxPhysicalKeys:     64,
			}, 1, nil)
			require.NoError(t, err)
			require.True(t, quotaSingle.Exhausted)
			require.False(t, quotaSingle.HasNextCursor)
			require.False(t, quotaSingle.HasNextPtrCursor)
			require.Len(t, quotaSingle.Candidates, 2)

			// Add a second live due scope: MaxPointersPerScope == MaxTotalPointers == 2 completes
			// scope 1 and returns a scope-level cursor (HasNextPtrCursor=false) to scope 2.
			pOther := makeTestPointerKey(1, 10, 100, 2301, 1, 1, 1)
			require.NoError(t, idx.WriteSpillBatch(2, ColdSpillBatch{
				PtrMetas:    []ColdPointerMeta{{Pointer: pOther, ColdCount: 1, ColdFloorMS: 2000}},
				ReadyPtrs:   []ColdReadyPtrEntry{{ScopeL4: pOther.Scope.L4, MinAtMS: 2000, PointerHash: pOther.PointerHash(), ColdCount: 1}},
				ReadyScopes: []ColdReadyScopeEntry{{Scope: pOther.Scope, MinAtMS: 2000}},
			}))
			quotaMulti, err := idx.ScanReadyCandidates(ColdReadyScanOptions{
				MaxScopes:           4,
				MaxPointersPerScope: 2,
				MaxTotalPointers:    2,
				MaxPhysicalKeys:     64,
			}, 2, nil)
			require.NoError(t, err)
			require.False(t, quotaMulti.Exhausted)
			require.True(t, quotaMulti.HasNextCursor)
			require.False(t, quotaMulti.HasNextPtrCursor)
			require.Equal(t, int64(1000), quotaMulti.NextAfterMinAtMS)
			require.Equal(t, scope.L4, quotaMulti.NextAfterScopeL4)

			if bi == 0 {
				baseP1 = page1
				baseP2 = page2
				baseQuotaSingle = quotaSingle
				baseQuotaMulti = quotaMulti
			} else {
				require.Equal(t, baseP1, page1, "backend %s diverged on page1", b.name)
				require.Equal(t, baseP2, page2, "backend %s diverged on page2", b.name)
				require.Equal(t, baseQuotaSingle, quotaSingle, "backend %s diverged on quotaSingle", b.name)
				require.Equal(t, baseQuotaMulti, quotaMulti, "backend %s diverged on quotaMulti", b.name)
			}
		}
	})

	t.Run("HasNextWakeAtMSZeroAndNegativeTimestamps", func(t *testing.T) {
		backends := coldIndexBackends(sharedCache)

		for _, tc := range []struct {
			name        string
			futureAtMS  int64
			hasFuture   bool
			cutoffMS    int64
			wantHasWake bool
			wantWakeMS  int64
		}{
			{name: "FutureAtZero", futureAtMS: 0, hasFuture: true, cutoffMS: -100, wantHasWake: true, wantWakeMS: 0},
			{name: "FutureAtNegative", futureAtMS: -50, hasFuture: true, cutoffMS: -100, wantHasWake: true, wantWakeMS: -50},
			{name: "NoFutureScope", hasFuture: false, cutoffMS: -100, wantHasWake: false, wantWakeMS: 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var baseline ColdReadyScanResult
				duePtr := makeTestPointerKey(1, 10, 100, 2400, 1, 1, 1)
				futurePtr := makeTestPointerKey(1, 10, 100, 2401, 1, 1, 1)
				for bi, b := range backends {
					idx := b.open(t)
					batch := ColdSpillBatch{
						PtrMetas:    []ColdPointerMeta{{Pointer: duePtr, ColdCount: 1, ColdFloorMS: -200}},
						ReadyPtrs:   []ColdReadyPtrEntry{{ScopeL4: duePtr.Scope.L4, MinAtMS: -200, PointerHash: duePtr.PointerHash(), ColdCount: 1}},
						ReadyScopes: []ColdReadyScopeEntry{{Scope: duePtr.Scope, MinAtMS: -200}},
					}
					if tc.hasFuture {
						batch.PtrMetas = append(batch.PtrMetas, ColdPointerMeta{Pointer: futurePtr, ColdCount: 1, ColdFloorMS: tc.futureAtMS})
						batch.ReadyPtrs = append(batch.ReadyPtrs, ColdReadyPtrEntry{ScopeL4: futurePtr.Scope.L4, MinAtMS: tc.futureAtMS, PointerHash: futurePtr.PointerHash(), ColdCount: 1})
						batch.ReadyScopes = append(batch.ReadyScopes, ColdReadyScopeEntry{Scope: futurePtr.Scope, MinAtMS: tc.futureAtMS})
					}
					require.NoError(t, idx.WriteSpillBatch(1, batch))

					res, err := idx.ScanReadyCandidates(ColdReadyScanOptions{
						HasCutoffMS:         true,
						CutoffMS:            tc.cutoffMS,
						MaxScopes:           4,
						MaxPointersPerScope: 4,
						MaxTotalPointers:    4,
						MaxPhysicalKeys:     64,
					}, 1, nil)
					require.NoError(t, err)
					require.True(t, res.Exhausted)
					require.Equal(t, tc.wantHasWake, res.HasNextWakeAtMS)
					require.Equal(t, tc.wantWakeMS, res.NextWakeAtMS)
					require.Len(t, res.Candidates, 1)
					require.Equal(t, duePtr, res.Candidates[0].Pointer)

					if bi == 0 {
						baseline = res
					} else {
						require.Equal(t, baseline, res, "backend %s diverged", b.name)
					}
				}
			})
		}
	})
}

func TestColdIndexReady_EdgeCasesConcurrencyAndPebbleSnapshot(t *testing.T) {
	sharedCache := pebble.NewCache(4 << 20)
	defer sharedCache.Unref()

	t.Run("ClosedAndDrainingGuards", func(t *testing.T) {
		for _, b := range coldIndexBackends(sharedCache) {
			t.Run(b.name, func(t *testing.T) {
				idx := b.open(t)
				ptr := makeTestPointerKey(1, 2, 3, 3100, 1, 1, 1)
				require.NoError(t, idx.Close())

				require.ErrorIs(t, idx.WriteSpillBatch(1, ColdSpillBatch{
					ReadyScopes: []ColdReadyScopeEntry{{Scope: ptr.Scope, MinAtMS: 100}},
				}), ErrColdIndexClosed)
				require.ErrorIs(t, idx.DeleteReadyKeys(1, nil, []ColdReadyScopeKey{{MinAtMS: 100, ScopeL4: ptr.Scope.L4}}), ErrColdIndexClosed)
				_, err := idx.ScanReadyPointersByScope(ColdReadyPtrListOptions{ScopeL4: ptr.Scope.L4, Limit: 4, MaxPhysicalKeys: 10}, 1, nil)
				require.ErrorIs(t, err, ErrColdIndexClosed)
				_, err = idx.ScanReadyCandidates(ColdReadyScanOptions{MaxScopes: 1, MaxPointersPerScope: 1, MaxTotalPointers: 1, MaxPhysicalKeys: 10}, 1, nil)
				require.ErrorIs(t, err, ErrColdIndexClosed)
			})
		}

		// Pebble ErrColdIndexDraining on ScanReadyPointersByScope and ScanReadyCandidates.
		peb, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: "/drain-ready", FS: vfs.NewMem()})
		require.NoError(t, err)
		defer func() { _ = peb.Close() }()
		ptr := makeTestPointerKey(1, 2, 3, 3101, 1, 1, 1)

		peb.mu.Lock()
		peb.beginReadDrainLocked()
		peb.mu.Unlock()

		_, err = peb.ScanReadyPointersByScope(ColdReadyPtrListOptions{ScopeL4: ptr.Scope.L4, Limit: 4, MaxPhysicalKeys: 10}, 1, nil)
		require.ErrorIs(t, err, ErrColdIndexDraining)
		_, err = peb.ScanReadyCandidates(ColdReadyScanOptions{MaxScopes: 1, MaxPointersPerScope: 1, MaxTotalPointers: 1, MaxPhysicalKeys: 10}, 1, nil)
		require.ErrorIs(t, err, ErrColdIndexDraining)

		peb.mu.Lock()
		peb.endReadDrainLocked()
		peb.mu.Unlock()
	})

	t.Run("AbortedNewerDeleteAndLiveFallback", func(t *testing.T) {
		backends := coldIndexBackends(sharedCache)
		ptrDel := makeTestPointerKey(1, 10, 100, 3200, 1, 1, 1)
		ptrUpd := makeTestPointerKey(1, 10, 100, 3201, 1, 1, 1)
		var baseline ColdReadyScanResult

		for bi, b := range backends {
			idx := b.open(t)
			// Epoch 1: live baseline for both scopes.
			require.NoError(t, idx.WriteSpillBatch(1, ColdSpillBatch{
				PtrMetas: []ColdPointerMeta{
					{Pointer: ptrDel, ColdCount: 2, ColdFloorMS: 1000},
					{Pointer: ptrUpd, ColdCount: 3, ColdFloorMS: 1100},
				},
				ReadyPtrs: []ColdReadyPtrEntry{
					{ScopeL4: ptrDel.Scope.L4, MinAtMS: 1000, PointerHash: ptrDel.PointerHash(), ColdCount: 2},
					{ScopeL4: ptrUpd.Scope.L4, MinAtMS: 1100, PointerHash: ptrUpd.PointerHash(), ColdCount: 3},
				},
				ReadyScopes: []ColdReadyScopeEntry{
					{Scope: ptrDel.Scope, MinAtMS: 1000},
					{Scope: ptrUpd.Scope, MinAtMS: 1100},
				},
			}))
			// Epoch 2 (will be aborted): delete ptrDel in 's' and 'r', and overwrite ptrUpd with a newer live version.
			altScope := ptrUpd.Scope
			altScope.L1 = makeTestScopeID(999)
			require.NoError(t, idx.WriteSpillBatch(2, ColdSpillBatch{
				RetireReadyPtrKeys:   []ColdReadyPtrKey{{ScopeL4: ptrDel.Scope.L4, MinAtMS: 1000, PointerHash: ptrDel.PointerHash()}},
				RetireReadyScopeKeys: []ColdReadyScopeKey{{MinAtMS: 1000, ScopeL4: ptrDel.Scope.L4}},
				ReadyPtrs:            []ColdReadyPtrEntry{{ScopeL4: ptrUpd.Scope.L4, MinAtMS: 1100, PointerHash: ptrUpd.PointerHash(), ColdCount: 99}},
				ReadyScopes:          []ColdReadyScopeEntry{{Scope: altScope, MinAtMS: 1100}},
			}))

			aborted := []EpochRange{{From: 2, To: 2}}
			var seenScopes []queue.ScopePath
			res, err := idx.ScanReadyCandidates(ColdReadyScanOptions{
				MaxScopes:           4,
				MaxPointersPerScope: 4,
				MaxTotalPointers:    4,
				MaxPhysicalKeys:     64,
				SkipScope: func(s queue.ScopePath) bool {
					seenScopes = append(seenScopes, s)
					return false
				},
			}, 2, aborted)
			require.NoError(t, err)
			require.True(t, res.Exhausted)
			require.Len(t, res.Candidates, 2)
			require.Equal(t, ptrDel, res.Candidates[0].Pointer)
			require.Equal(t, int64(2), res.Candidates[0].ColdCount)
			require.Equal(t, uint64(1), res.Candidates[0].SpillEpoch)
			require.Equal(t, ptrUpd, res.Candidates[1].Pointer)
			require.Equal(t, int64(3), res.Candidates[1].ColdCount)
			require.Equal(t, uint64(1), res.Candidates[1].SpillEpoch)
			require.Equal(t, []queue.ScopePath{ptrDel.Scope, ptrUpd.Scope}, seenScopes)

			if bi == 0 {
				baseline = res
			} else {
				require.Equal(t, baseline, res, "backend %s diverged", b.name)
			}
		}
	})

	t.Run("AllSkippedAllFutureEmptyReadyScopeAndTiedScopePagination", func(t *testing.T) {
		backends := coldIndexBackends(sharedCache)

		// Build three scopes sharing MinAtMS=1000 with distinct L4 IDs plus one empty-s scope at 900.
		emptyScopePtr := makeTestPointerKey(1, 10, 100, 3300, 1, 1, 1)
		tiedA := makeTestPointerKey(1, 10, 100, 3301, 1, 1, 1)
		tiedB := makeTestPointerKey(1, 10, 100, 3302, 1, 1, 1)
		tiedC := makeTestPointerKey(1, 10, 100, 3303, 1, 1, 1)

		var baseTiedPages []ColdReadyScanResult

		for bi, b := range backends {
			idx := b.open(t)
			require.NoError(t, idx.WriteSpillBatch(1, ColdSpillBatch{
				PtrMetas: []ColdPointerMeta{
					{Pointer: tiedA, ColdCount: 1, ColdFloorMS: 1000},
					{Pointer: tiedB, ColdCount: 2, ColdFloorMS: 1000},
					{Pointer: tiedC, ColdCount: 3, ColdFloorMS: 1000},
				},
				ReadyPtrs: []ColdReadyPtrEntry{
					{ScopeL4: tiedA.Scope.L4, MinAtMS: 1000, PointerHash: tiedA.PointerHash(), ColdCount: 1},
					{ScopeL4: tiedB.Scope.L4, MinAtMS: 1000, PointerHash: tiedB.PointerHash(), ColdCount: 2},
					{ScopeL4: tiedC.Scope.L4, MinAtMS: 1000, PointerHash: tiedC.PointerHash(), ColdCount: 3},
				},
				ReadyScopes: []ColdReadyScopeEntry{
					{Scope: emptyScopePtr.Scope, MinAtMS: 900}, // live 'r' with zero live 's'
					{Scope: tiedA.Scope, MinAtMS: 1000},
					{Scope: tiedB.Scope, MinAtMS: 1000},
					{Scope: tiedC.Scope, MinAtMS: 1000},
				},
			}))

			// All scopes skipped by SkipScope.
			allSkipped, err := idx.ScanReadyCandidates(ColdReadyScanOptions{
				MaxScopes: 10, MaxPointersPerScope: 4, MaxTotalPointers: 10, MaxPhysicalKeys: 64,
				SkipScope: func(queue.ScopePath) bool { return true },
			}, 1, nil)
			require.NoError(t, err)
			require.True(t, allSkipped.Exhausted)
			require.Empty(t, allSkipped.Candidates)
			require.False(t, allSkipped.HasNextWakeAtMS)

			// All scopes excluded by CutoffMS=500.
			allFuture, err := idx.ScanReadyCandidates(ColdReadyScanOptions{
				HasCutoffMS: true, CutoffMS: 500,
				MaxScopes: 10, MaxPointersPerScope: 4, MaxTotalPointers: 10, MaxPhysicalKeys: 64,
			}, 1, nil)
			require.NoError(t, err)
			require.True(t, allFuture.Exhausted)
			require.Empty(t, allFuture.Candidates)
			require.True(t, allFuture.HasNextWakeAtMS)
			require.Equal(t, int64(900), allFuture.NextWakeAtMS)

			// Paginate MaxScopes=1 across the empty-'s' scope and the three equal-timestamp tied scopes.
			var pages []ColdReadyScanResult
			var gotPtrs []queue.PointerKey
			var (
				hasCur    bool
				afterMS   int64
				afterL4   [16]byte
				hasPtrCur bool
				afterPMS  int64
				afterPH   coldqueue.PointerHash
			)
			for step := 0; step < 16; step++ {
				res, err := idx.ScanReadyCandidates(ColdReadyScanOptions{
					HasCursor:           hasCur,
					AfterMinAtMS:        afterMS,
					AfterScopeL4:        afterL4,
					HasPtrCursor:        hasPtrCur,
					AfterPtrMinAtMS:     afterPMS,
					AfterPointerHash:    afterPH,
					MaxScopes:           1,
					MaxPointersPerScope: 4,
					MaxTotalPointers:    4,
					MaxPhysicalKeys:     64,
				}, 1, nil)
				require.NoError(t, err)
				pages = append(pages, res)
				for _, c := range res.Candidates {
					gotPtrs = append(gotPtrs, c.Pointer)
				}
				if res.Exhausted {
					break
				}
				require.True(t, res.HasNextCursor)
				hasCur = true
				afterMS = res.NextAfterMinAtMS
				afterL4 = res.NextAfterScopeL4
				hasPtrCur = res.HasNextPtrCursor
				afterPMS = res.NextAfterPtrMinAtMS
				afterPH = res.NextAfterPointerHash
			}
			require.Len(t, gotPtrs, 3)
			// Tied scopes must appear in ascending ScopeL4 byte order.
			wantOrder := []queue.PointerKey{tiedA, tiedB, tiedC}
			sort.Slice(wantOrder, func(i, j int) bool {
				return compareReadyScopeSlot(1000, wantOrder[i].Scope.L4, 1000, wantOrder[j].Scope.L4) < 0
			})
			require.Equal(t, wantOrder, gotPtrs)

			if bi == 0 {
				baseTiedPages = pages
			} else {
				require.Equal(t, baseTiedPages, pages, "backend %s diverged on tied scope pagination", b.name)
			}
		}
	})

	t.Run("EpochSealedRejectionAndEmptyBatch", func(t *testing.T) {
		for _, b := range coldIndexBackends(sharedCache) {
			t.Run(b.name, func(t *testing.T) {
				idx := b.open(t)
				ptr := makeTestPointerKey(1, 10, 100, 3400, 1, 1, 1)

				// Empty batch with spillEpoch==0 fails; valid epoch returns nil without advancing MaxWrittenEpoch.
				require.ErrorIs(t, idx.WriteSpillBatch(0, ColdSpillBatch{}), ErrColdIndexInvalidArg)
				require.NoError(t, idx.WriteSpillBatch(5, ColdSpillBatch{}))
				require.Equal(t, uint64(0), idx.MaxWrittenEpoch())

				// Seal epoch 3 via ScrubStep.
				var cur ColdIndexScrubCursor
				_, err := idx.ScrubStep(context.Background(), &cur, 100, 3, nil, nil)
				require.NoError(t, err)

				// Writes and retirements on 's' and 'r' (and even empty batches) at epoch <= 3 are rejected.
				require.ErrorIs(t, idx.WriteSpillBatch(3, ColdSpillBatch{}), ErrColdIndexInvalidArg)
				require.ErrorIs(t, idx.WriteSpillBatch(3, ColdSpillBatch{
					ReadyPtrs: []ColdReadyPtrEntry{{ScopeL4: ptr.Scope.L4, MinAtMS: 100, PointerHash: ptr.PointerHash(), ColdCount: 1}},
				}), ErrColdIndexInvalidArg)
				require.ErrorIs(t, idx.WriteSpillBatch(2, ColdSpillBatch{
					RetireReadyPtrKeys: []ColdReadyPtrKey{{ScopeL4: ptr.Scope.L4, MinAtMS: 100, PointerHash: ptr.PointerHash()}},
				}), ErrColdIndexInvalidArg)
				require.ErrorIs(t, idx.WriteSpillBatch(3, ColdSpillBatch{
					ReadyScopes: []ColdReadyScopeEntry{{Scope: ptr.Scope, MinAtMS: 100}},
				}), ErrColdIndexInvalidArg)
				require.ErrorIs(t, idx.WriteSpillBatch(1, ColdSpillBatch{
					RetireReadyScopeKeys: []ColdReadyScopeKey{{MinAtMS: 100, ScopeL4: ptr.Scope.L4}},
				}), ErrColdIndexInvalidArg)

				// Writes at epoch 4 (> sealed 3) succeed.
				require.NoError(t, idx.WriteSpillBatch(4, ColdSpillBatch{
					PtrMetas:    []ColdPointerMeta{{Pointer: ptr, ColdCount: 1, ColdFloorMS: 100}},
					ReadyPtrs:   []ColdReadyPtrEntry{{ScopeL4: ptr.Scope.L4, MinAtMS: 100, PointerHash: ptr.PointerHash(), ColdCount: 1}},
					ReadyScopes: []ColdReadyScopeEntry{{Scope: ptr.Scope, MinAtMS: 100}},
				}))
				require.Equal(t, uint64(4), idx.MaxWrittenEpoch())
			})
		}
	})

	t.Run("SingleViewConsistencyUnderConcurrentWrites", func(t *testing.T) {
		for _, b := range coldIndexBackends(sharedCache) {
			t.Run(b.name, func(t *testing.T) {
				idx := b.open(t)
				ptr1 := makeTestPointerKey(1, 10, 100, 3500, 1, 1, 1)
				ptr2 := makeTestPointerKey(1, 10, 100, 3501, 1, 1, 1)

				require.NoError(t, idx.WriteSpillBatch(1, ColdSpillBatch{
					PtrMetas: []ColdPointerMeta{
						{Pointer: ptr1, ColdCount: 1, ColdFloorMS: 1000},
						{Pointer: ptr2, ColdCount: 2, ColdFloorMS: 1100},
					},
					ReadyPtrs: []ColdReadyPtrEntry{
						{ScopeL4: ptr1.Scope.L4, MinAtMS: 1000, PointerHash: ptr1.PointerHash(), ColdCount: 1},
						{ScopeL4: ptr2.Scope.L4, MinAtMS: 1100, PointerHash: ptr2.PointerHash(), ColdCount: 2},
					},
					ReadyScopes: []ColdReadyScopeEntry{
						{Scope: ptr1.Scope, MinAtMS: 1000},
						{Scope: ptr2.Scope, MinAtMS: 1100},
					},
				}))

				// Deterministic single-view check: while SkipScope runs on scope 1, write epoch 2
				// retiring ptr2 (including 'h') and moving it — the active scan's read view must
				// still resolve ptr2 from epoch 1 cleanly with zero ErrColdIndexCorrupt.
				mutated := false
				res, err := idx.ScanReadyCandidates(ColdReadyScanOptions{
					MaxScopes:           4,
					MaxPointersPerScope: 4,
					MaxTotalPointers:    4,
					MaxPhysicalKeys:     64,
					SkipScope: func(s queue.ScopePath) bool {
						if !mutated && s == ptr1.Scope {
							mutated = true
							require.NoError(t, idx.WriteSpillBatch(2, ColdSpillBatch{
								RetirePtrRefs:        []ColdPointerKeyRef{ColdPointerKeyRefOf(ptr2)},
								RetirePtrHash:        true,
								RetireReadyPtrKeys:   []ColdReadyPtrKey{{ScopeL4: ptr2.Scope.L4, MinAtMS: 1100, PointerHash: ptr2.PointerHash()}},
								RetireReadyScopeKeys: []ColdReadyScopeKey{{MinAtMS: 1100, ScopeL4: ptr2.Scope.L4}},
							}))
						}
						return false
					},
				}, 2, nil)
				require.NoError(t, err)
				require.True(t, mutated)
				require.True(t, res.Exhausted)
				require.Len(t, res.Candidates, 2)
				require.Equal(t, ptr1, res.Candidates[0].Pointer)
				require.Equal(t, ptr2, res.Candidates[1].Pointer)

				// Concurrent reader/writer stress under -race.
				var wg sync.WaitGroup
				wg.Add(2)
				go func() {
					defer wg.Done()
					for i := uint64(3); i <= 40; i++ {
						at := int64(2000 + i)
						p := makeTestPointerKey(1, 10, 100, 3500+i, 1, 1, 1)
						require.NoError(t, idx.WriteSpillBatch(i, ColdSpillBatch{
							PtrMetas:    []ColdPointerMeta{{Pointer: p, ColdCount: 1, ColdFloorMS: at}},
							ReadyPtrs:   []ColdReadyPtrEntry{{ScopeL4: p.Scope.L4, MinAtMS: at, PointerHash: p.PointerHash(), ColdCount: 1}},
							ReadyScopes: []ColdReadyScopeEntry{{Scope: p.Scope, MinAtMS: at}},
						}))
					}
				}()
				go func() {
					defer wg.Done()
					for i := 0; i < 40; i++ {
						maxEp := idx.MaxWrittenEpoch()
						if maxEp == 0 {
							maxEp = 1
						}
						_, sErr := idx.ScanReadyCandidates(ColdReadyScanOptions{
							MaxScopes:           8,
							MaxPointersPerScope: 4,
							MaxTotalPointers:    16,
							MaxPhysicalKeys:     128,
						}, maxEp, nil)
						require.NoError(t, sErr)
					}
				}()
				wg.Wait()
			})
		}
	})

	t.Run("StepByStepScrubCursorParityAndFutureEpochInteractions", func(t *testing.T) {
		ptrLiveWithFutureDel := makeTestPointerKey(1, 10, 100, 3600, 1, 1, 1)
		ptrRetiredWithFutureLive := makeTestPointerKey(1, 10, 100, 3601, 1, 1, 1)
		ptrShadowed := makeTestPointerKey(1, 10, 100, 3602, 1, 1, 1)

		const maxEpoch uint64 = 5
		aborted := []EpochRange{{From: 2, To: 2}}

		type scrubStepRecord struct {
			phase   uint8
			nextKey []byte
			stats   ColdIndexScrubStats
		}

		for _, maxKeys := range []int{1, 2, 3} {
			t.Run("maxKeys_"+string(rune('0'+maxKeys)), func(t *testing.T) {
				backends := coldIndexBackends(sharedCache)
				var baseSteps []scrubStepRecord

				for bi, b := range backends {
					idx := b.open(t)

					// Epoch 1: live baseline for all three pointers.
					require.NoError(t, idx.WriteSpillBatch(1, ColdSpillBatch{
						PtrMetas: []ColdPointerMeta{
							{Pointer: ptrLiveWithFutureDel, ColdCount: 1, ColdFloorMS: 1000},
							{Pointer: ptrRetiredWithFutureLive, ColdCount: 1, ColdFloorMS: 1100},
							{Pointer: ptrShadowed, ColdCount: 1, ColdFloorMS: 1200},
						},
						ReadyPtrs: []ColdReadyPtrEntry{
							{ScopeL4: ptrLiveWithFutureDel.Scope.L4, MinAtMS: 1000, PointerHash: ptrLiveWithFutureDel.PointerHash(), ColdCount: 1},
							{ScopeL4: ptrRetiredWithFutureLive.Scope.L4, MinAtMS: 1100, PointerHash: ptrRetiredWithFutureLive.PointerHash(), ColdCount: 1},
							{ScopeL4: ptrShadowed.Scope.L4, MinAtMS: 1200, PointerHash: ptrShadowed.PointerHash(), ColdCount: 1},
						},
						ReadyScopes: []ColdReadyScopeEntry{
							{Scope: ptrLiveWithFutureDel.Scope, MinAtMS: 1000},
							{Scope: ptrRetiredWithFutureLive.Scope, MinAtMS: 1100},
							{Scope: ptrShadowed.Scope, MinAtMS: 1200},
						},
					}))
					require.NoError(t, idx.RecordCheckpointCut(ColdCheckpointCutBinding{CutEpoch: 1, CheckpointLSN: 10}))

					// Epoch 2 (aborted): aborted updates.
					require.NoError(t, idx.WriteSpillBatch(2, ColdSpillBatch{
						ReadyPtrs:   []ColdReadyPtrEntry{{ScopeL4: ptrShadowed.Scope.L4, MinAtMS: 1200, PointerHash: ptrShadowed.PointerHash(), ColdCount: 99}},
						ReadyScopes: []ColdReadyScopeEntry{{Scope: ptrShadowed.Scope, MinAtMS: 1200}},
					}))

					// Epoch 4: retire ptrRetiredWithFutureLive (<= maxEpoch), update ptrShadowed.
					require.NoError(t, idx.WriteSpillBatch(4, ColdSpillBatch{
						RetireReadyPtrKeys:   []ColdReadyPtrKey{{ScopeL4: ptrRetiredWithFutureLive.Scope.L4, MinAtMS: 1100, PointerHash: ptrRetiredWithFutureLive.PointerHash()}},
						RetireReadyScopeKeys: []ColdReadyScopeKey{{MinAtMS: 1100, ScopeL4: ptrRetiredWithFutureLive.Scope.L4}},
						ReadyPtrs:            []ColdReadyPtrEntry{{ScopeL4: ptrShadowed.Scope.L4, MinAtMS: 1200, PointerHash: ptrShadowed.PointerHash(), ColdCount: 4}},
						ReadyScopes:          []ColdReadyScopeEntry{{Scope: ptrShadowed.Scope, MinAtMS: 1200}},
					}))
					require.NoError(t, idx.RecordCheckpointCut(ColdCheckpointCutBinding{CutEpoch: 5, CheckpointLSN: 50}))

					// Epoch 6 (> maxEpoch):
					// - future delete over live ep=1 (ptrLiveWithFutureDel): BOTH ep=6 delete AND ep=1 live must survive scrub!
					// - future live over retired ep=1+4 (ptrRetiredWithFutureLive): ep=1+4 reclaimed while ep=6 live survives!
					require.NoError(t, idx.WriteSpillBatch(6, ColdSpillBatch{
						RetireReadyPtrKeys:   []ColdReadyPtrKey{{ScopeL4: ptrLiveWithFutureDel.Scope.L4, MinAtMS: 1000, PointerHash: ptrLiveWithFutureDel.PointerHash()}},
						RetireReadyScopeKeys: []ColdReadyScopeKey{{MinAtMS: 1000, ScopeL4: ptrLiveWithFutureDel.Scope.L4}},
						ReadyPtrs:            []ColdReadyPtrEntry{{ScopeL4: ptrRetiredWithFutureLive.Scope.L4, MinAtMS: 1100, PointerHash: ptrRetiredWithFutureLive.PointerHash(), ColdCount: 6}},
						ReadyScopes:          []ColdReadyScopeEntry{{Scope: ptrRetiredWithFutureLive.Scope, MinAtMS: 1100}},
					}))

					var cur ColdIndexScrubCursor
					var steps []scrubStepRecord
					for i := 0; i < 200; i++ {
						st, err := idx.ScrubStepWithPtrMeta(context.Background(), &cur, maxKeys, maxEpoch, aborted, nil)
						require.NoError(t, err)
						var nkCopy []byte
						if len(cur.NextKey) > 0 {
							nkCopy = append([]byte(nil), cur.NextKey...)
						}
						steps = append(steps, scrubStepRecord{
							phase:   cur.Phase,
							nextKey: nkCopy,
							stats:   st,
						})
						if st.Done {
							break
						}
					}
					require.Equal(t, coldIdxScrubPhaseDone, cur.Phase)

					// Verify semantics at maxEpoch=5:
					// - ptrLiveWithFutureDel is still LIVE (future ep=6 delete did not kill ep=1 live during scrub).
					// - ptrRetiredWithFutureLive is ABSENT (retired at ep=4, ep=6 is > maxEpoch).
					// - ptrShadowed is LIVE with ColdCount=4.
					at5, err := idx.ScanReadyCandidates(ColdReadyScanOptions{
						MaxScopes: 10, MaxPointersPerScope: 4, MaxTotalPointers: 10, MaxPhysicalKeys: 64,
					}, maxEpoch, aborted)
					require.NoError(t, err)
					require.Len(t, at5.Candidates, 2)
					require.Equal(t, ptrLiveWithFutureDel, at5.Candidates[0].Pointer)
					require.Equal(t, ptrShadowed, at5.Candidates[1].Pointer)
					require.Equal(t, int64(4), at5.Candidates[1].ColdCount)

					// Verify semantics at epoch=6:
					// - ptrLiveWithFutureDel is DELETED (future ep=6 delete survived scrub).
					// - ptrRetiredWithFutureLive is LIVE with ColdCount=6 (future ep=6 live survived scrub).
					// - ptrShadowed is LIVE with ColdCount=4.
					at6, err := idx.ScanReadyCandidates(ColdReadyScanOptions{
						MaxScopes: 10, MaxPointersPerScope: 4, MaxTotalPointers: 10, MaxPhysicalKeys: 64,
					}, 6, aborted)
					require.NoError(t, err)
					require.Len(t, at6.Candidates, 2)
					require.Equal(t, ptrRetiredWithFutureLive, at6.Candidates[0].Pointer)
					require.Equal(t, int64(6), at6.Candidates[0].ColdCount)
					require.Equal(t, ptrShadowed, at6.Candidates[1].Pointer)

					if bi == 0 {
						baseSteps = steps
					} else {
						require.Equal(t, baseSteps, steps, "backend %s diverged step-by-step scrub trace", b.name)
					}
				}
			})
		}
	})

	t.Run("PebbleSnapshotPinAndInstallRoundTrip", func(t *testing.T) {
		src, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: "/snap-src", FS: vfs.NewMem()})
		require.NoError(t, err)
		defer func() { _ = src.Close() }()

		dst, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: "/snap-dst", FS: vfs.NewMem()})
		require.NoError(t, err)
		defer func() { _ = dst.Close() }()

		ptr1 := makeTestPointerKey(1, 10, 100, 3700, 1, 1, 1)
		ptr2 := makeTestPointerKey(1, 10, 100, 3701, 1, 1, 2)
		var cutID [16]byte
		copy(cutID[:], "pebble-snap-cut!")
		cut := ColdCheckpointCutBinding{
			CutEpoch:                2,
			CheckpointLSN:           1234,
			EvictedPtrCount:         2,
			EvictedItemCount:        10,
			EvictedWheelCount:       3,
			ShallowFIFOPtrCount:     1,
			ShallowFIFOItemCount:    5,
			CutID:                   cutID,
			EvictedReadyPtrCount:    1,
			EvictedShallowPtrCount:  1,
			EvictedShallowItemCount: 5,
		}

		require.NoError(t, src.WriteSpillBatch(1, ColdSpillBatch{
			PtrMetas: []ColdPointerMeta{
				{Pointer: ptr1, ColdCount: 5, ColdFloorMS: 1000, StorageTier: ColdStorageTierPebble, ShallowFIFOBytes: 256, ShallowTombSafeLSN: 888},
				{Pointer: ptr2, ColdCount: 3, ColdFloorMS: 2000, StorageTier: ColdStorageTierODirect},
			},
			ReadyPtrs: []ColdReadyPtrEntry{
				{ScopeL4: ptr1.Scope.L4, MinAtMS: 1000, PointerHash: ptr1.PointerHash(), ColdCount: 5},
				{ScopeL4: ptr2.Scope.L4, MinAtMS: 2000, PointerHash: ptr2.PointerHash(), ColdCount: 3},
			},
			ReadyScopes: []ColdReadyScopeEntry{
				{Scope: ptr1.Scope, MinAtMS: 1000},
				{Scope: ptr2.Scope, MinAtMS: 2000},
			},
		}))
		require.NoError(t, src.WriteSpillBatch(2, ColdSpillBatch{
			RetireReadyPtrKeys:   []ColdReadyPtrKey{{ScopeL4: ptr2.Scope.L4, MinAtMS: 2000, PointerHash: ptr2.PointerHash()}},
			RetireReadyScopeKeys: []ColdReadyScopeKey{{MinAtMS: 2000, ScopeL4: ptr2.Scope.L4}},
		}))
		require.NoError(t, src.RecordCheckpointCut(cut))

		pinID, files, unpin, err := src.PinSnapshotWithHandle()
		require.NoError(t, err)
		transferColdIdxSnapshot(t, src, pinID, files, dst)
		unpin()

		require.Equal(t, uint64(2), dst.MaxWrittenEpoch())
		require.Equal(t, uint64(2), dst.CommittedEpoch())

		gotMeta, ok, err := dst.GetPointerMeta(ptr1.Scope.L4, ptr1.PointerHash(), 2, nil)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, uint64(888), gotMeta.ShallowTombSafeLSN)

		gotCut, ok, err := dst.GetCheckpointCut(2)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, cut, gotCut)

		gotReady, err := dst.ScanReadyCandidates(ColdReadyScanOptions{
			MaxScopes: 4, MaxPointersPerScope: 4, MaxTotalPointers: 4, MaxPhysicalKeys: 64,
		}, 2, nil)
		require.NoError(t, err)
		require.True(t, gotReady.Exhausted)
		require.Len(t, gotReady.Candidates, 1)
		require.Equal(t, ptr1, gotReady.Candidates[0].Pointer)
		require.Equal(t, int64(5), gotReady.Candidates[0].ColdCount)
	})
}

type migrationFaultVFS struct {
	vfs.FS
	failRenameOnce   bool
	failRenameSrc    string
	failRenameDst    string
	failStatPath     string
	failStatErr      error
	renameFaultCount int
}

func (f *migrationFaultVFS) Rename(oldname, newname string) error {
	if f.failRenameOnce && oldname == f.failRenameSrc && newname == f.failRenameDst {
		f.failRenameOnce = false
		f.renameFaultCount++
		return errors.New("injected rename fault")
	}
	return f.FS.Rename(oldname, newname)
}

func (f *migrationFaultVFS) Stat(name string) (vfs.FileInfo, error) {
	if f.failStatErr != nil && name == f.failStatPath {
		return nil, f.failStatErr
	}
	return f.FS.Stat(name)
}

func TestColdIndex_MigrationBackupRecoveryFaults(t *testing.T) {
	ctx := context.Background()

	t.Run("RenameFailurePreservesBackupAndNextOpenRecoversCommittedEpoch", func(t *testing.T) {
		baseFS := vfs.NewMem()
		const dir = "/coldidx-mig-fault"
		bakDir := dir + ".migrate-bak"

		ptr := makeTestPointerKey(1, 10, 100, 4100, 1, 1, 1)
		ph := ptr.PointerHash()

		// Create a valid Pebble DB at committed epoch 7 with ready and pointer data.
		idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           dir,
			FS:            baseFS,
			MemTableBytes: 1 << 20,
		})
		require.NoError(t, err)
		require.NoError(t, idx.WriteSpillBatch(7, ColdSpillBatch{
			PtrMetas: []ColdPointerMeta{{
				Pointer:            ptr,
				ColdCount:          4,
				ColdFloorMS:        1200,
				StorageTier:        ColdStorageTierPebble,
				ShallowTombSafeLSN: 77,
			}},
			ReadyPtrs:   []ColdReadyPtrEntry{{ScopeL4: ptr.Scope.L4, MinAtMS: 1200, PointerHash: ph, ColdCount: 4}},
			ReadyScopes: []ColdReadyScopeEntry{{Scope: ptr.Scope, MinAtMS: 1200}},
		}))
		require.NoError(t, idx.RecordCommittedEpoch(7))
		require.NoError(t, idx.Flush(ctx))
		require.NoError(t, idx.Close())

		// Simulate an interrupted migration where the live directory is absent
		// and the valid database sits in .migrate-bak.
		require.NoError(t, baseFS.Rename(dir, bakDir))

		faultFS := &migrationFaultVFS{
			FS:             baseFS,
			failRenameOnce: true,
			failRenameSrc:  bakDir,
			failRenameDst:  dir,
		}

		// First open must propagate the rename failure rather than creating an
		// empty live DB at epoch 0, and must leave .migrate-bak intact.
		_, err = OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           dir,
			FS:            faultFS,
			MemTableBytes: 1 << 20,
		})
		require.Error(t, err)
		require.Equal(t, 1, faultFS.renameFaultCount)

		_, liveStatErr := baseFS.Stat(dir)
		require.True(t, errors.Is(liveStatErr, os.ErrNotExist), "failed backup restore must not create an empty live directory")
		_, bakStatErr := baseFS.Stat(bakDir)
		require.NoError(t, bakStatErr, "migration backup must remain intact after failed restore")

		// Second open (with fault cleared) must restore .migrate-bak and open at
		// committed epoch 7 with all data intact.
		recovered, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           dir,
			FS:            faultFS,
			MemTableBytes: 1 << 20,
		})
		require.NoError(t, err)
		defer func() { _ = recovered.Close() }()

		require.Equal(t, uint64(7), recovered.CommittedEpoch())
		require.Equal(t, uint64(7), recovered.MaxWrittenEpoch())

		gotMeta, ok, err := recovered.GetPointerMeta(ptr.Scope.L4, ph, 7, nil)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, uint64(77), gotMeta.ShallowTombSafeLSN)

		gotReady, err := recovered.ScanReadyCandidates(ColdReadyScanOptions{
			MaxScopes: 4, MaxPointersPerScope: 4, MaxTotalPointers: 4, MaxPhysicalKeys: 32,
		}, 7, nil)
		require.NoError(t, err)
		require.Len(t, gotReady.Candidates, 1)
		require.Equal(t, ptr, gotReady.Candidates[0].Pointer)
		require.Equal(t, int64(4), gotReady.Candidates[0].ColdCount)

		_, bakAfterErr := baseFS.Stat(bakDir)
		require.True(t, errors.Is(bakAfterErr, os.ErrNotExist), "backup should be gone after clean open")
	})

	t.Run("LiveOpenFailurePreservesBackupUntilOpenSucceeds", func(t *testing.T) {
		baseFS := vfs.NewMem()
		const dir = "/coldidx-live-corrupt"
		bakDir := dir + ".migrate-bak"

		// Create a valid DB at committed epoch 5 and stash it temporarily.
		idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           dir,
			FS:            baseFS,
			MemTableBytes: 1 << 20,
		})
		require.NoError(t, err)
		require.NoError(t, idx.RecordCommittedEpoch(5))
		require.NoError(t, idx.Flush(ctx))
		require.NoError(t, idx.Close())
		savedBak := dir + ".saved"
		require.NoError(t, baseFS.Rename(dir, savedBak))

		// Create a second live DB at dir and corrupt its MANIFEST so openDB fails,
		// then place the valid backup at .migrate-bak alongside it.
		liveDB, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           dir,
			FS:            baseFS,
			MemTableBytes: 1 << 20,
		})
		require.NoError(t, err)
		require.NoError(t, liveDB.Close())
		liveNames, err := baseFS.List(dir)
		require.NoError(t, err)
		corruptedManifest := false
		for _, name := range liveNames {
			if len(name) >= len("MANIFEST-") && name[:len("MANIFEST-")] == "MANIFEST-" {
				mf, cErr := baseFS.Create(baseFS.PathJoin(dir, name), vfs.WriteCategoryUnspecified)
				require.NoError(t, cErr)
				_, wErr := mf.Write([]byte("corrupt-manifest-bytes"))
				require.NoError(t, wErr)
				require.NoError(t, mf.Close())
				corruptedManifest = true
			}
		}
		require.True(t, corruptedManifest, "expected MANIFEST file in live Pebble dir")
		require.NoError(t, baseFS.Rename(savedBak, bakDir))

		// Open must fail AND preserve .migrate-bak untouched.
		_, err = OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           dir,
			FS:            baseFS,
			MemTableBytes: 1 << 20,
		})
		require.Error(t, err)

		_, bakStatErr := baseFS.Stat(bakDir)
		require.NoError(t, bakStatErr, "backup must not be deleted when opening live dir fails")

		// Non-ErrNotExist Stat error on live dir must also propagate without deleting backup.
		statFaultFS := &migrationFaultVFS{
			FS:           baseFS,
			failStatPath: dir,
			failStatErr:  errors.New("injected stat io error"),
		}
		_, err = OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           dir,
			FS:            statFaultFS,
			MemTableBytes: 1 << 20,
		})
		require.Error(t, err)
		_, bakStatErr = baseFS.Stat(bakDir)
		require.NoError(t, bakStatErr, "backup must not be deleted on live dir Stat error")

		// Removing the broken live dir lets the next open recover .migrate-bak cleanly.
		require.NoError(t, baseFS.RemoveAll(dir))
		recovered, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           dir,
			FS:            baseFS,
			MemTableBytes: 1 << 20,
		})
		require.NoError(t, err)
		defer func() { _ = recovered.Close() }()
		require.Equal(t, uint64(5), recovered.CommittedEpoch())
	})
}

func TestColdIndexReady_BoundedSubSlotAbortedVersionResume(t *testing.T) {
	sharedCache := pebble.NewCache(4 << 20)
	defer sharedCache.Unref()

	const (
		liveEpoch       uint64 = 1
		maxAbortedEpoch uint64 = 10
	)
	aborted := []EpochRange{{From: 2, To: maxAbortedEpoch}}

	t.Run("ScanReadyPointersByScope_AbortedStackParity", func(t *testing.T) {
		backends := coldIndexBackends(sharedCache)

		ptrLive := makeTestPointerKey(1, 10, 100, 4200, 1, 1, 1)
		ptrAllAborted := makeTestPointerKey(1, 10, 100, 4200, 1, 1, 2)
		ptrAfter := makeTestPointerKey(1, 10, 100, 4200, 1, 1, 3)
		scopeL4 := ptrLive.Scope.L4

		for _, budget := range []int{1, 2, 3} {
			t.Run(fmt.Sprintf("MaxPhysicalKeys_%d", budget), func(t *testing.T) {
				var basePages []ColdReadyPtrListResult

				for bi, b := range backends {
					idx := b.open(t)

					// Epoch 1: live version for ptrLive (1000) and ptrAfter (1200).
					require.NoError(t, idx.WriteSpillBatch(liveEpoch, ColdSpillBatch{
						PtrMetas: []ColdPointerMeta{
							{Pointer: ptrLive, ColdCount: 7, ColdFloorMS: 1000},
							{Pointer: ptrAfter, ColdCount: 9, ColdFloorMS: 1200},
						},
						ReadyPtrs: []ColdReadyPtrEntry{
							{ScopeL4: scopeL4, MinAtMS: 1000, PointerHash: ptrLive.PointerHash(), ColdCount: 7},
							{ScopeL4: scopeL4, MinAtMS: 1200, PointerHash: ptrAfter.PointerHash(), ColdCount: 9},
						},
					}))

					// Epochs 2..10 (9 aborted versions ahead of epoch 1 on ptrLive,
					// plus an all-aborted intermediate slot ptrAllAborted at 1100).
					for ep := uint64(2); ep <= maxAbortedEpoch; ep++ {
						require.NoError(t, idx.WriteSpillBatch(ep, ColdSpillBatch{
							ReadyPtrs: []ColdReadyPtrEntry{
								{ScopeL4: scopeL4, MinAtMS: 1000, PointerHash: ptrLive.PointerHash(), ColdCount: int64(ep * 10)},
								{ScopeL4: scopeL4, MinAtMS: 1100, PointerHash: ptrAllAborted.PointerHash(), ColdCount: 1},
							},
						}))
					}

					var (
						pages          []ColdReadyPtrListResult
						got            []ColdReadyPtrEntry
						hasCur         bool
						afterMS        int64
						afterHash      coldqueue.PointerHash
						hasEpochCur    bool
						beforeEp       uint64
						totalPhysKeys  int
						sawEpochCursor bool
						done           bool
					)
					for step := 0; step < 64; step++ {
						res, err := idx.ScanReadyPointersByScope(ColdReadyPtrListOptions{
							ScopeL4:          scopeL4,
							HasCursor:        hasCur,
							AfterMinAtMS:     afterMS,
							AfterPointerHash: afterHash,
							HasEpochCursor:   hasEpochCur,
							BeforeEpoch:      beforeEp,
							Limit:            10,
							MaxPhysicalKeys:  budget,
						}, maxAbortedEpoch, aborted)
						require.NoError(t, err)
						require.LessOrEqual(t, res.PhysicalKeysExamined, budget)
						totalPhysKeys += res.PhysicalKeysExamined
						pages = append(pages, res)
						got = append(got, res.Entries...)
						if res.HasNextEpochCursor {
							sawEpochCursor = true
						}
						if !res.HasMore {
							done = true
							break
						}
						require.True(t, res.HasNextCursor, "HasMore=true must emit resume cursor")
						hasCur = true
						afterMS = res.NextAfterMinAtMS
						afterHash = res.NextAfterPointerHash
						hasEpochCur = res.HasNextEpochCursor
						beforeEp = res.NextBeforeEpoch
					}
					require.True(t, done, "ScanReadyPointersByScope must terminate without livelock")
					require.True(t, sawEpochCursor, "aborted MVCC stack must trigger intra-slot epoch cursor")
					require.Len(t, got, 2)
					require.Equal(t, ptrLive.PointerHash(), got[0].PointerHash)
					require.Equal(t, int64(7), got[0].ColdCount)
					require.Equal(t, liveEpoch, got[0].SpillEpoch)
					require.Equal(t, ptrAfter.PointerHash(), got[1].PointerHash)
					require.Equal(t, int64(9), got[1].ColdCount)
					require.Equal(t, liveEpoch, got[1].SpillEpoch)
					// 10 keys on ptrLive + 9 keys on ptrAllAborted + 1 key on ptrAfter = 20 physical keys total.
					require.Equal(t, 20, totalPhysKeys, "every physical key must be examined at most once")

					if bi == 0 {
						basePages = pages
					} else {
						require.Equal(t, basePages, pages, "backend %s diverged on ScanReadyPointersByScope", b.name)
					}
				}
			})
		}
	})

	t.Run("ScanReadyCandidates_AbortedStacksAcrossRSHParity", func(t *testing.T) {
		backends := coldIndexBackends(sharedCache)

		ptrLive := makeTestPointerKey(1, 10, 100, 4300, 1, 1, 1)
		ph := ptrLive.PointerHash()

		for _, budget := range []int{1, 2, 3} {
			t.Run(fmt.Sprintf("MaxPhysicalKeys_%d", budget), func(t *testing.T) {
				var basePages []ColdReadyScanResult

				for bi, b := range backends {
					idx := b.open(t)

					// Epoch 1: live versions on 'h'/'p', 's', and 'r'.
					require.NoError(t, idx.WriteSpillBatch(liveEpoch, ColdSpillBatch{
						PtrMetas:    []ColdPointerMeta{{Pointer: ptrLive, ColdCount: 11, ColdFloorMS: 1000}},
						ReadyPtrs:   []ColdReadyPtrEntry{{ScopeL4: ptrLive.Scope.L4, MinAtMS: 1000, PointerHash: ph, ColdCount: 11}},
						ReadyScopes: []ColdReadyScopeEntry{{Scope: ptrLive.Scope, MinAtMS: 1000}},
					}))

					// Epochs 2..10: 9 aborted versions on 'h', 9 aborted versions on 's',
					// AND 9 aborted versions on 'r'.
					for ep := uint64(2); ep <= maxAbortedEpoch; ep++ {
						require.NoError(t, idx.WriteSpillBatch(ep, ColdSpillBatch{
							PtrMetas:    []ColdPointerMeta{{Pointer: ptrLive, ColdCount: int64(ep * 10), ColdFloorMS: 1000}},
							ReadyPtrs:   []ColdReadyPtrEntry{{ScopeL4: ptrLive.Scope.L4, MinAtMS: 1000, PointerHash: ph, ColdCount: int64(ep * 10)}},
							ReadyScopes: []ColdReadyScopeEntry{{Scope: ptrLive.Scope, MinAtMS: 1000}},
						}))
					}

					var (
						pages            []ColdReadyScanResult
						got              []ColdReadyCandidate
						hasCur           bool
						afterMS          int64
						afterL4          [16]byte
						hasPtrCur        bool
						afterPMS         int64
						afterPH          coldqueue.PointerHash
						resumeStage      ColdReadyScanStage
						beforeEp         uint64
						resumeColdCount  int64
						resumeSpillEpoch uint64
						totalPhysKeys    int
						sawStages        = make(map[ColdReadyScanStage]bool)
						exhausted        bool
					)
					for step := 0; step < 64; step++ {
						res, err := idx.ScanReadyCandidates(ColdReadyScanOptions{
							HasCursor:           hasCur,
							AfterMinAtMS:        afterMS,
							AfterScopeL4:        afterL4,
							HasPtrCursor:        hasPtrCur,
							AfterPtrMinAtMS:     afterPMS,
							AfterPointerHash:    afterPH,
							ResumeStage:         resumeStage,
							BeforeEpoch:         beforeEp,
							ResumeColdCount:     resumeColdCount,
							ResumeSpillEpoch:    resumeSpillEpoch,
							MaxScopes:           4,
							MaxPointersPerScope: 4,
							MaxTotalPointers:    4,
							MaxPhysicalKeys:     budget,
						}, maxAbortedEpoch, aborted)
						require.NoError(t, err)
						require.LessOrEqual(t, res.PhysicalKeysExamined, budget)
						totalPhysKeys += res.PhysicalKeysExamined
						pages = append(pages, res)
						got = append(got, res.Candidates...)
						if res.NextResumeStage != ColdReadyScanStageNone {
							sawStages[res.NextResumeStage] = true
						}
						if res.Exhausted {
							exhausted = true
							break
						}
						require.True(t, res.HasNextCursor, "non-exhausted scan must emit resume cursor")
						hasCur = true
						afterMS = res.NextAfterMinAtMS
						afterL4 = res.NextAfterScopeL4
						hasPtrCur = res.HasNextPtrCursor
						afterPMS = res.NextAfterPtrMinAtMS
						afterPH = res.NextAfterPointerHash
						resumeStage = res.NextResumeStage
						beforeEp = res.NextBeforeEpoch
						resumeColdCount = res.NextResumeColdCount
						resumeSpillEpoch = res.NextResumeSpillEpoch
					}
					require.True(t, exhausted, "ScanReadyCandidates must terminate without livelock")
					require.True(t, sawStages[ColdReadyScanStageReadyScope], "expected ReadyScope sub-slot resume")
					require.True(t, sawStages[ColdReadyScanStageReadyPtr], "expected ReadyPtr sub-slot resume")
					require.True(t, sawStages[ColdReadyScanStagePtrHash], "expected PtrHash sub-slot resume")
					require.Len(t, got, 1)
					require.Equal(t, ptrLive, got[0].Pointer)
					require.Equal(t, int64(11), got[0].ColdCount)
					require.Equal(t, liveEpoch, got[0].SpillEpoch)
					// 10 'r' + 10 's' + 10 'h' = 30 physical keys examined across all pages, zero re-scans!
					require.Equal(t, 30, totalPhysKeys, "every physical key across 'r', 's', 'h' must be examined at most once")

					if bi == 0 {
						basePages = pages
					} else {
						require.Equal(t, basePages, pages, "backend %s diverged on ScanReadyCandidates", b.name)
					}
				}
			})
		}
	})
}
