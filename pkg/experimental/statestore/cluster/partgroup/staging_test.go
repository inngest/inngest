package partgroup

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

type testApplyQEntry struct {
	lsn          uint64
	partID       partition.PartitionID
	payloadBytes int32
	skip         bool
	isControl    bool
	ctrlOp       byte
	memCommitted bool
	payload      []byte
	ready        chan struct{}
}

func (e *testApplyQEntry) EntryLSN() uint64                   { return e.lsn }
func (e *testApplyQEntry) EntryPartID() partition.PartitionID { return e.partID }
func (e *testApplyQEntry) EntryPayloadBytes() int32           { return e.payloadBytes }
func (e *testApplyQEntry) EntrySkip() bool                    { return e.skip }
func (e *testApplyQEntry) SetEntrySkip(v bool)                { e.skip = v }
func (e *testApplyQEntry) EntryControlOp() (byte, bool)       { return e.ctrlOp, e.isControl }
func (e *testApplyQEntry) EntryMemCommitted() bool            { return e.memCommitted }
func (e *testApplyQEntry) SetEntryMemCommitted(v bool)        { e.memCommitted = v }

func partApplyQFuzzEnvInt(name string, def int) int {
	raw := os.Getenv(name)
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 {
		return def
	}
	return v
}

// TestPartApplyQueueFuzzer runs a fast deterministic stateful oracle fuzzer
// (24 seeds x 400 steps by default; override via PART_APPLYQ_FUZZ_{SEEDS,STEPS,TRACE})
// asserting exact slice/byte/O(1)-pendingByPart/control-op invariants at every
// step, backing-array compaction after burst-and-drain, and zero residual state
// after end-of-seed drain.
func TestPartApplyQueueFuzzer(t *testing.T) {
	seeds := partApplyQFuzzEnvInt("PART_APPLYQ_FUZZ_SEEDS", 24)
	steps := partApplyQFuzzEnvInt("PART_APPLYQ_FUZZ_STEPS", 400)
	trace := os.Getenv("PART_APPLYQ_FUZZ_TRACE") == "1"

	ctrlOps := []byte{OpInit, OpSnapInstall, OpFreeze, OpUnfreeze, OpActivate, OpReclaim}

	for seed := 1; seed <= seeds; seed++ {
		seed := seed
		t.Run(fmt.Sprintf("seed-%02d", seed), func(t *testing.T) {
			rng := rand.New(rand.NewPCG(uint64(seed)*0x9e3779b97f4a7c15, uint64(seed)^0xd1b54a32d192ed03))
			var q ApplyQueue[testApplyQEntry, *testApplyQEntry]

			var (
				ref           []testApplyQEntry
				refLastStaged uint64
				nextLSN       uint64 = 1
			)

			pickPartID := func() partition.PartitionID {
				switch rng.IntN(10) {
				case 0:
					return 0 // invalid partID (e.g. group-level barrier)
				case 1, 2:
					return partition.PartitionID(100 + rng.IntN(401)) // transient 100..500
				default:
					return partition.PartitionID(1 + rng.IntN(6)) // steady 1..6
				}
			}

			makeEntry := func(lsn uint64, pid partition.PartitionID) testApplyQEntry {
				isCtrl := rng.IntN(5) == 0
				var op byte
				if isCtrl {
					op = ctrlOps[rng.IntN(len(ctrlOps))]
				}
				skip := rng.IntN(8) == 0
				var pbytes int32
				if !isCtrl && rng.IntN(6) != 0 {
					pbytes = int32(1 + rng.IntN(4096))
				}
				var ready chan struct{}
				if rng.IntN(4) == 0 {
					ready = make(chan struct{})
				}
				return testApplyQEntry{
					lsn:          lsn,
					partID:       pid,
					payloadBytes: pbytes,
					skip:         skip,
					isControl:    isCtrl,
					ctrlOp:       op,
					payload:      []byte("p"),
					ready:        ready,
				}
			}

			checkInvariants := func(label string) {
				t.Helper()

				var (
					wantBytes   int64
					wantPending = make(map[partition.PartitionID]int)
					wantFreeze  = make(map[partition.PartitionID]bool)
					wantReclaim = make(map[partition.PartitionID]bool)
				)
				for i := range ref {
					e := &ref[i]
					if e.payloadBytes > 0 {
						wantBytes += int64(e.payloadBytes)
					}
					if !e.skip {
						if e.partID.Valid() {
							wantPending[e.partID]++
						}
						if e.isControl {
							switch e.ctrlOp {
							case OpFreeze:
								wantFreeze[e.partID] = true
							case OpReclaim:
								wantReclaim[e.partID] = true
							}
						}
					}
				}

				require.Equal(t, len(ref), q.Len(), "%s: Len mismatch", label)
				require.Equal(t, wantBytes, q.Bytes(), "%s: Bytes mismatch", label)
				require.Equal(t, refLastStaged, q.LastStagedLSN(), "%s: LastStagedLSN mismatch", label)
				require.Equal(t, false, q.HasCommittedBeyondLastStaged(refLastStaged), "%s: HasCommittedBeyondLastStaged(eq)", label)
				require.Equal(t, true, q.HasCommittedBeyondLastStaged(refLastStaged+1), "%s: HasCommittedBeyondLastStaged(+1)", label)

				// Check PeekHead and EntryAt boundaries.
				head, ok := q.PeekHead()
				if len(ref) == 0 {
					require.False(t, ok, "%s: PeekHead on empty", label)
				} else {
					require.True(t, ok, "%s: PeekHead on non-empty", label)
					require.Equal(t, ref[0], head, "%s: PeekHead value", label)
					tail, tok := q.EntryAt(len(ref) - 1)
					require.True(t, tok, "%s: EntryAt(last)", label)
					require.Equal(t, ref[len(ref)-1], tail, "%s: EntryAt(last) value", label)
				}
				_, badLow := q.EntryAt(-1)
				require.False(t, badLow, "%s: EntryAt(-1)", label)
				_, badHigh := q.EntryAt(len(ref))
				require.False(t, badHigh, "%s: EntryAt(len)", label)

				// Check PendingForPartition and PendingOrBeyond across steady + active + sampled transient IDs.
				for pid := partition.PartitionID(0); pid <= 6; pid++ {
					require.Equal(t, wantPending[pid], q.PendingForPartition(pid), "%s: PendingForPartition(%d)", label, pid)
					require.Equal(t, wantPending[pid] > 0, q.PendingOrBeyond(pid, refLastStaged), "%s: PendingOrBeyond(%d, eq)", label, pid)
					require.True(t, q.PendingOrBeyond(pid, refLastStaged+1), "%s: PendingOrBeyond(%d, +1)", label, pid)
				}
				for pid, cnt := range wantPending {
					require.Equal(t, cnt, q.PendingForPartition(pid), "%s: PendingForPartition(%d)", label, pid)
				}

				// Inspect raw internal storage invariants under lock.
				q.Lock()
				require.Equal(t, len(ref), len(q.entries), "%s: raw len", label)
				for i := range ref {
					require.Equal(t, ref[i], q.entries[i], "%s: entry[%d]", label, i)
				}
				require.Equal(t, len(wantPending), len(q.pendingByPart), "%s: pendingByPart key count (no stale zero keys)", label)
				for pid, cnt := range q.pendingByPart {
					require.Greater(t, cnt, 0, "%s: zero/negative key in pendingByPart[%d]", label, pid)
					require.Equal(t, wantPending[pid], cnt, "%s: pendingByPart[%d]", label, pid)
				}
				if len(wantPending) == 0 {
					require.Nil(t, q.pendingByPart, "%s: pendingByPart must be nil when empty", label)
				}
				if len(ref) == 0 {
					require.Nil(t, q.entries, "%s: entries must be nil on empty", label)
					require.Equal(t, 0, cap(q.entries), "%s: cap must be 0 on empty", label)
					require.Equal(t, 0, q.headDrops, "%s: headDrops must be 0 on empty", label)
					require.Equal(t, int64(0), q.bytes, "%s: bytes must be 0 on empty", label)
				} else {
					require.GreaterOrEqual(t, q.headDrops, 0, "%s: headDrops non-negative", label)
				}
				for pid := partition.PartitionID(1); pid <= 6; pid++ {
					require.Equal(t, wantFreeze[pid], q.HasPendingControlOpLocked(pid, OpFreeze), "%s: HasPendingControlOpLocked freeze pid=%d", label, pid)
					require.Equal(t, wantReclaim[pid], q.HasPendingControlOpLocked(pid, OpReclaim), "%s: HasPendingControlOpLocked reclaim pid=%d", label, pid)
				}
				q.Unlock()
			}

			for step := 0; step < steps; step++ {
				op := rng.IntN(100)
				switch {
				case op < 38:
					// Enqueue
					ent := makeEntry(nextLSN, pickPartID())
					nextLSN++
					q.Enqueue(ent)
					ref = append(ref, ent)
					if ent.lsn > refLastStaged {
						refLastStaged = ent.lsn
					}
					if trace {
						t.Logf("step=%d Enqueue lsn=%d part=%d skip=%v ctrl=%v bytes=%d", step, ent.lsn, ent.partID, ent.skip, ent.isControl, ent.payloadBytes)
					}

				case op < 58:
					// PopHeads
					n := rng.IntN(len(ref) + 4)
					q.PopHeads(n)
					if n >= len(ref) {
						ref = nil
					} else if n > 0 {
						ref = ref[n:]
					}
					if trace {
						t.Logf("step=%d PopHeads n=%d rem=%d", step, n, len(ref))
					}

				case op < 70:
					// TakeUncommittedEntries
					var upTo uint64
					if len(ref) > 0 {
						upTo = ref[rng.IntN(len(ref))].lsn
						if rng.IntN(3) == 0 {
							upTo += 5
						}
					} else {
						upTo = refLastStaged + 1
					}
					got := q.TakeUncommittedEntries(upTo, nil)
					var want []testApplyQEntry
					for i := range ref {
						if ref[i].lsn > upTo {
							break
						}
						if !ref[i].memCommitted {
							ref[i].memCommitted = true
							want = append(want, ref[i])
						}
					}
					require.Equal(t, want, got, "step=%d TakeUncommittedEntries(%d)", step, upTo)
					if trace {
						t.Logf("step=%d TakeUncommittedEntries upTo=%d count=%d", step, upTo, len(got))
					}

				case op < 80:
					// MarkSkipMatching (including already-skipped entries!)
					limit := rng.IntN(len(ref) + 3)
					mask := rng.Uint64()
					matchFn := func(i int, _ *testApplyQEntry) bool {
						return ((mask >> (uint(i) % 64)) & 1) == 1
					}
					q.MarkSkipMatching(limit, matchFn)
					for i := 0; i < min(limit, len(ref)); i++ {
						if matchFn(i, &ref[i]) {
							ref[i].skip = true
						}
					}
					if trace {
						t.Logf("step=%d MarkSkipMatching limit=%d", step, limit)
					}

				case op < 89:
					// Truncate
					var cutLSN uint64
					if len(ref) > 0 {
						switch rng.IntN(3) {
						case 0:
							cutLSN = 0
						case 1:
							cutLSN = ref[rng.IntN(len(ref))].lsn
						default:
							cutLSN = ref[len(ref)-1].lsn + 1
						}
					}
					appliedLSN := uint64(0)
					if cutLSN > 0 && rng.IntN(2) == 0 {
						appliedLSN = cutLSN + uint64(rng.IntN(3))
					}
					gotFreeze, gotReclaim := q.Truncate(cutLSN, appliedLSN)

					var kept []testApplyQEntry
					wantFreeze := make(map[partition.PartitionID]bool)
					wantReclaim := make(map[partition.PartitionID]bool)
					for _, e := range ref {
						if e.lsn <= cutLSN {
							kept = append(kept, e)
							if !e.skip && e.isControl {
								switch e.ctrlOp {
								case OpFreeze:
									wantFreeze[e.partID] = true
								case OpReclaim:
									wantReclaim[e.partID] = true
								}
							}
						}
					}
					ref = kept
					if refLastStaged > cutLSN {
						refLastStaged = max(cutLSN, appliedLSN)
					}
					if len(ref) > 0 {
						nextLSN = max(nextLSN, ref[len(ref)-1].lsn+1)
					} else {
						nextLSN = max(cutLSN, appliedLSN) + 1
					}
					for pid := partition.PartitionID(0); pid <= 500; pid++ {
						if wantFreeze[pid] || gotFreeze[pid] {
							require.Equal(t, wantFreeze[pid], gotFreeze[pid], "step=%d Truncate pendingFreeze pid=%d", step, pid)
						}
						if wantReclaim[pid] || gotReclaim[pid] {
							require.Equal(t, wantReclaim[pid], gotReclaim[pid], "step=%d Truncate pendingReclaim pid=%d", step, pid)
						}
					}
					if trace {
						t.Logf("step=%d Truncate cut=%d applied=%d rem=%d", step, cutLSN, appliedLSN, len(ref))
					}

				case op < 94:
					// Reset
					baseLSN := uint64(rng.IntN(int(nextLSN + 5)))
					q.Reset(baseLSN)
					ref = nil
					refLastStaged = baseLSN
					nextLSN = baseLSN + 1
					if trace {
						t.Logf("step=%d Reset base=%d", step, baseLSN)
					}

				default:
					// SetLastLSN
					var target uint64
					if rng.IntN(2) == 0 && refLastStaged > 0 {
						target = refLastStaged - 1
					} else {
						target = refLastStaged + uint64(rng.IntN(5))
					}
					q.SetLastLSN(target)
					if target > refLastStaged {
						refLastStaged = target
					}
					if nextLSN <= refLastStaged {
						nextLSN = refLastStaged + 1
					}
				}

				checkInvariants(fmt.Sprintf("seed=%d step=%d", seed, step))
			}

			// Burst-to-1024 -> drain-to-8 -> 2,000 steady stream ops verifying
			// compaction keeps backing capacity strictly bounded (< 256).
			q.Reset(0)
			ref = nil
			refLastStaged = 0
			nextLSN = 1
			for i := 0; i < 1024; i++ {
				pid := partition.PartitionID(100 + (i % 401))
				ent := testApplyQEntry{
					lsn:          nextLSN,
					partID:       pid,
					payloadBytes: 64,
					payload:      []byte("burst"),
				}
				nextLSN++
				q.Enqueue(ent)
				ref = append(ref, ent)
				refLastStaged = ent.lsn
			}
			checkInvariants(fmt.Sprintf("seed=%d post-burst-1024", seed))

			// Alternate bulk pop vs incremental pop vs truncate across seeds.
			switch seed % 3 {
			case 0:
				q.PopHeads(1016)
				ref = ref[1016:]
			case 1:
				for i := 0; i < 1016; i++ {
					q.PopHeads(1)
				}
				ref = ref[1016:]
			case 2:
				cutLSN := ref[7].lsn
				q.Truncate(cutLSN, cutLSN)
				ref = ref[:8]
				refLastStaged = cutLSN
				nextLSN = cutLSN + 1
			}
			checkInvariants(fmt.Sprintf("seed=%d post-drain-to-8", seed))
			q.Lock()
			require.Less(t, cap(q.entries), ApplyQueueCompactMinCap, "backing slice cap must compact below 256 after burst+drain")
			require.Less(t, cap(q.entries)+q.headDrops, ApplyQueueCompactMinCap, "total backing array capacity must stay < 256 after burst+drain")
			q.Unlock()

			// 2,000 steady stream enqueue+pop ops keeping len == 8.
			for i := 0; i < 2000; i++ {
				ent := testApplyQEntry{
					lsn:          nextLSN,
					partID:       partition.PartitionID(1 + (i % 6)),
					payloadBytes: 32,
				}
				nextLSN++
				q.Enqueue(ent)
				ref = append(ref, ent)
				refLastStaged = ent.lsn

				q.PopHeads(1)
				ref = ref[1:]
			}
			checkInvariants(fmt.Sprintf("seed=%d post-2000-steady", seed))
			q.Lock()
			require.Less(t, cap(q.entries), ApplyQueueCompactMinCap, "steady stream cap must stay < 256")
			q.Unlock()

			// End-of-seed drain & resource-return gate.
			q.PopHeads(len(ref))
			ref = nil
			checkInvariants(fmt.Sprintf("seed=%d end-of-seed-drain", seed))
			q.Lock()
			require.Equal(t, 0, len(q.entries))
			require.Nil(t, q.entries)
			require.Equal(t, 0, cap(q.entries))
			require.Equal(t, 0, q.headDrops)
			require.Equal(t, int64(0), q.bytes)
			require.Nil(t, q.pendingByPart)
			q.Unlock()
		})
	}
}

// TestPartApplyQueueSlotZeroing verifies that PopHeads and Truncate zero
// popped/dropped slots in the underlying backing array so referenced payloads
// and ready channels become immediately GC-eligible.
func TestPartApplyQueueSlotZeroing(t *testing.T) {
	var q ApplyQueue[testApplyQEntry, *testApplyQEntry]
	for i := uint64(1); i <= 10; i++ {
		q.Enqueue(testApplyQEntry{
			lsn:          i,
			partID:       1,
			payloadBytes: 16,
			payload:      []byte("keep-alive"),
			ready:        make(chan struct{}),
		})
	}

	// Capture reference to the underlying backing array BEFORE popping.
	q.Lock()
	backing := q.entries[:cap(q.entries)]
	q.Unlock()

	q.PopHeads(3)
	for i := 0; i < 3; i++ {
		require.Nil(t, backing[i].payload, "popped slot %d payload must be zeroed", i)
		require.Nil(t, backing[i].ready, "popped slot %d ready chan must be zeroed", i)
		require.Equal(t, uint64(0), backing[i].lsn, "popped slot %d lsn must be zeroed", i)
	}

	// Truncate tail (keep LSN <= 6 -> indices 3..5 remain, indices 6..9 dropped).
	q.Truncate(6, 0)
	for i := 6; i < 10; i++ {
		require.Nil(t, backing[i].payload, "truncated slot %d payload must be zeroed", i)
		require.Nil(t, backing[i].ready, "truncated slot %d ready chan must be zeroed", i)
		require.Equal(t, uint64(0), backing[i].lsn, "truncated slot %d lsn must be zeroed", i)
	}
}

// -----------------------------------------------------------------------------
// Concurrent stress test for ApplyQueue + StageCoord + ApplyNotify
// -----------------------------------------------------------------------------

type stressPartHarness struct {
	rt           *shard.Runtime
	stageOrderMu lockrank.Mutex[lockrank.PartGroupStageOrder]
	ctrlApplyMu  lockrank.Mutex[lockrank.PartGroupControlApply]
	applyQ       ApplyQueue[testApplyQEntry, *testApplyQEntry]
	StageCoord
	ApplyNotify

	// Track every LSN successfully enqueued in applyQ vs applied by Apply,
	// verifying zero skipped un-enqueued LSNs!
	checkMu        sync.Mutex
	expectedByLSN  map[uint64]partition.PartitionID
	observedByLSN  map[uint64]partition.PartitionID
	skippedErr     error
	lastApplyErrMu sync.Mutex
	lastApplyErr   error
}

type stressPartEngine struct {
	h       *stressPartHarness
	staging *stressPartStaging
}

func (e *stressPartEngine) Staging() shard.Staging                         { return e.staging }
func (e *stressPartEngine) SpillForHeadroom(context.Context, uint64) error { return nil }
func (e *stressPartEngine) Checkpoint(context.Context, uint64, func(uint64) (uint64, error)) shard.CheckpointResult {
	return shard.CheckpointResult{CoveredLSN: e.h.AppliedGroupLSN.Load()}
}
func (e *stressPartEngine) Recover(context.Context) (uint64, error) { return 0, nil }
func (e *stressPartEngine) WipeLocal() error {
	e.h.applyQ.Reset(0)
	e.h.ResetStageCoord()
	e.h.ResetAllWatermarks()
	return nil
}
func (e *stressPartEngine) Close() error { return nil }
func (e *stressPartEngine) ClassifyError(error) (shard.ErrorClass, bool) {
	return shard.ClassNone, false
}

type stressPartStaging struct {
	h *stressPartHarness
}

var _ shard.Staging = (*stressPartStaging)(nil)
var _ shard.StagingResetter = (*stressPartStaging)(nil)

func (s *stressPartStaging) Admit([]shard.AdmitItem) (bool, error) { return true, nil }
func (s *stressPartStaging) Add(lsn uint64, payload []byte) error {
	s.h.applyQ.Enqueue(testApplyQEntry{
		lsn:          lsn,
		partID:       1,
		payloadBytes: int32(len(payload)),
	})
	return nil
}
func (s *stressPartStaging) SetLastLSN(lsn uint64)            { s.h.applyQ.SetLastLSN(lsn) }
func (s *stressPartStaging) SetPersistedCommitLSN(lsn uint64) { s.h.SetPersistedCommitLSN(lsn) }
func (s *stressPartStaging) MinNonTruncatableLSN() uint64     { return s.h.MinNonTruncatableLSN() }
func (s *stressPartStaging) AdvanceCommit(lsn uint64) {
	s.h.AdvanceCommittedLSN(lsn)
	s.h.ctrlApplyMu.Lock()
	_ = s.h.applyQ.TakeUncommittedEntries(lsn, nil)
	s.h.ctrlApplyMu.Unlock()
}
func (s *stressPartStaging) Bytes() int64 { return s.h.applyQ.Bytes() }

func (s *stressPartStaging) Truncate(lsn uint64) {
	_, _ = s.h.applyQ.Truncate(lsn, s.h.AppliedGroupLSN.Load())
	s.h.TruncateCommittedLSN(lsn)
	s.h.NotifyApplied()
}

func (s *stressPartStaging) Reset(baseLSN uint64) {
	s.h.applyQ.Reset(baseLSN)
	s.h.ResetStageCoord()
	s.h.ResetAppliedAndWatermarks(baseLSN)
}

func (s *stressPartStaging) Apply(upTo uint64) shard.ApplyResult {
	h := s.h
	reqUpTo := upTo
	upTo, waiting := h.ClampUpToByInFlight(upTo)
	if upTo <= h.AppliedGroupLSN.Load() {
		return shard.ApplyResult{
			AppliedThrough: h.AppliedGroupLSN.Load(),
			WaitingOnStage: waiting && h.AppliedGroupLSN.Load() < reqUpTo,
		}
	}

	h.ctrlApplyMu.Lock()
	_ = h.applyQ.TakeUncommittedEntries(upTo, nil)
	h.ctrlApplyMu.Unlock()

	for {
		h.applyQ.Lock()
		if clamped, w := h.ClampUpToByInFlight(upTo); w {
			upTo = clamped
			waiting = true
		}
		entries := h.applyQ.EntriesLocked()
		if len(entries) == 0 || entries[0].lsn > upTo {
			h.applyQ.Unlock()
			break
		}
		head := entries[0]
		h.applyQ.Unlock()

		h.checkMu.Lock()
		if h.observedByLSN == nil {
			h.observedByLSN = make(map[uint64]partition.PartitionID)
		}
		h.observedByLSN[head.lsn] = head.partID
		h.checkMu.Unlock()

		h.AdvanceAppliedGroupLSN(head.lsn)
		h.applyQ.PopHeads(1)
	}

	if clamped, w := h.ClampUpToByInFlight(upTo); w {
		upTo = clamped
		waiting = true
	}
	if prev := h.AppliedGroupLSN.Load(); prev < upTo {
		// Verify no expected staged LSN in (prev, upTo] was skipped!
		h.checkMu.Lock()
		for lsn := prev + 1; lsn <= upTo; lsn++ {
			if pid, ok := h.expectedByLSN[lsn]; ok {
				if _, seen := h.observedByLSN[lsn]; !seen && h.skippedErr == nil {
					h.skippedErr = fmt.Errorf("apply skipped un-enqueued staged LSN=%d (part=%d) while advancing %d -> %d", lsn, pid, prev, upTo)
				}
			}
		}
		h.checkMu.Unlock()
		h.AdvanceAppliedGroupLSN(upTo)
	}
	return shard.ApplyResult{
		AppliedThrough: h.AppliedGroupLSN.Load(),
		WaitingOnStage: waiting && h.AppliedGroupLSN.Load() < reqUpTo,
	}
}

// TestPartStageAndApplyConcurrencyStress races 4 StageWithApplyHook writers
// (including injected onStaged errors and recovered panics), the background
// applier (ClampUpToByInFlight -> TakeUncommittedEntries -> PopHeads ->
// AdvanceAppliedGroupLSN), periodic Truncate + FlushReplicated
// (plus post-drain Reset verification), and 4 WaitApplied /
// FlushUpTo waiters under -race, -tags=lockrank, and
// -tags=invariants.
func TestPartStageAndApplyConcurrencyStress(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Phase 1: Injected onStaged error & panic-recovery unit pin proving
	// StagingInFlightLSN is ALWAYS cleared and WakeApplier is ALWAYS called
	// so runApplier never stalls in applyWaitingOnStage.
	t.Run("StageWithApplyHookErrorAndPanicSafe", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_767_600_000, 0))
		h := &stressPartHarness{
			expectedByLSN: make(map[uint64]partition.PartitionID),
		}
		eng := &stressPartEngine{h: h, staging: &stressPartStaging{h: h}}
		rt, err := shard.OpenRuntime(ctx, shard.RuntimeConfig{
			ShardID:                   7701,
			RecordType:                wal.RecPartitionBatch,
			VisibilityMode:            shard.VisibilityCommitOverlay,
			ApplyNeedsPersistedCommit: true,
			ApplyMode:                 shard.ApplyModeBackground,
			Engine:                    eng,
			Clock:                     clk,
			LocalCommitPolicy:         shard.LocalCommitDeferred,
		})
		require.NoError(t, err)
		defer func() { _ = rt.Close() }()
		h.rt = rt
		rt.SetTerm(1)

		// Stage one healthy record first.
		h.stageOrderMu.Lock()
		st1, err := h.StageWithApplyHook(rt, []byte("ok-1"), false, func(id shard.RecordID, _ uint64) error {
			h.checkMu.Lock()
			h.expectedByLSN[id.LSN] = 1
			h.checkMu.Unlock()
			h.applyQ.Enqueue(testApplyQEntry{lsn: id.LSN, partID: 1, payloadBytes: 4})
			return nil
		})
		h.stageOrderMu.Unlock()
		require.NoError(t, err)
		require.NoError(t, rt.Finish(ctx, st1))
		require.NoError(t, h.WaitApplied(ctx, rt, false, true, st1, nil, nil))
		require.Equal(t, uint64(0), h.StagingInFlightLSN.Load())

		// Inject an onStaged error (WAL == nil so Runtime doesn't latch fatal health).
		wantErr := errors.New("injected onStaged failure")
		h.stageOrderMu.Lock()
		_, err = h.StageWithApplyHook(rt, []byte("err-2"), false, func(id shard.RecordID, _ uint64) error {
			require.Equal(t, id.LSN, h.StagingInFlightLSN.Load(), "StagingInFlightLSN must be pinned inside onStaged")
			return wantErr
		})
		h.stageOrderMu.Unlock()
		require.ErrorIs(t, err, wantErr)
		require.Equal(t, uint64(0), h.StagingInFlightLSN.Load(), "StagingInFlightLSN must clear on onStaged error")

		// Inject a panic inside onStaged while an applier could observe pinned LSN.
		panicked := false
		func() {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			h.stageOrderMu.Lock()
			defer h.stageOrderMu.Unlock()
			_, _ = h.StageWithApplyHook(rt, []byte("panic-3"), false, func(id shard.RecordID, _ uint64) error {
				require.Equal(t, id.LSN, h.StagingInFlightLSN.Load())
				panic("injected onStaged panic")
			})
		}()
		require.True(t, panicked)
		require.Equal(t, uint64(0), h.StagingInFlightLSN.Load(), "StagingInFlightLSN must clear on panic")

		// Subsequent normal stage + WaitApplied must succeed without stalling.
		h.stageOrderMu.Lock()
		stNext, err := h.StageWithApplyHook(rt, []byte("ok-after-panic"), false, func(id shard.RecordID, _ uint64) error {
			h.checkMu.Lock()
			h.expectedByLSN[id.LSN] = 1
			h.checkMu.Unlock()
			h.applyQ.Enqueue(testApplyQEntry{lsn: id.LSN, partID: 1, payloadBytes: 14})
			return nil
		})
		h.stageOrderMu.Unlock()
		require.NoError(t, err)
		require.NoError(t, rt.Finish(ctx, stNext))
		require.NoError(t, h.WaitApplied(ctx, rt, false, true, stNext, nil, nil))
		require.Equal(t, stNext.ID.LSN, h.AppliedGroupLSN.Load())
		require.Equal(t, 0, h.applyQ.Len())
	})

	// Phase 2: Full concurrent stress (4 writers + background applier + 4 waiters + periodic Truncate/Reset).
	t.Run("ConcurrentWritersApplierWaitersAndTruncateReset", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_767_600_100, 0))
		h := &stressPartHarness{
			expectedByLSN: make(map[uint64]partition.PartitionID),
		}
		eng := &stressPartEngine{h: h, staging: &stressPartStaging{h: h}}
		rt, err := shard.OpenRuntime(ctx, shard.RuntimeConfig{
			ShardID:                   7702,
			RecordType:                wal.RecPartitionBatch,
			VisibilityMode:            shard.VisibilityCommitOverlay,
			ApplyNeedsPersistedCommit: true,
			ApplyMode:                 shard.ApplyModeBackground,
			Engine:                    eng,
			Clock:                     clk,
			LocalCommitPolicy:         shard.LocalCommitDeferred,
		})
		require.NoError(t, err)
		defer func() { _ = rt.Close() }()
		h.rt = rt
		rt.SetTerm(1)

		const (
			numWriters      = 4
			writesPerWriter = 40
			numWaiters      = 4
		)

		var (
			stagedCh   = make(chan shard.Staged, numWriters*writesPerWriter)
			writersEnd atomic.Bool
			writerWG   sync.WaitGroup
			waiterWG   sync.WaitGroup
			errMu      sync.Mutex
			firstErr   error
		)
		recordErr := func(e error) {
			if e == nil {
				return
			}
			errMu.Lock()
			if firstErr == nil {
				firstErr = e
			}
			errMu.Unlock()
		}

		// Launch 4 concurrent waiters racing WaitApplied & FlushUpTo.
		for w := 0; w < numWaiters; w++ {
			waiterID := w
			waiterWG.Add(1)
			go func() {
				defer waiterWG.Done()
				for {
					select {
					case st, ok := <-stagedCh:
						if !ok {
							return
						}
						var werr error
						if waiterID%2 == 0 {
							werr = h.WaitApplied(ctx, rt, false, true, st, nil, nil)
						} else {
							werr = h.FlushUpTo(ctx, rt, false, true, st.ID.LSN, nil, nil)
						}
						if werr != nil &&
							!errors.Is(werr, shard.ErrFenced) &&
							!errors.Is(werr, engine.ErrFenced) &&
							!errors.Is(werr, engine.ErrMutationOutcomeUnknown) &&
							!errors.Is(werr, context.Canceled) &&
							!errors.Is(werr, context.DeadlineExceeded) {
							recordErr(fmt.Errorf("unexpected waiter error: %w", werr))
						}
					case <-ctx.Done():
						return
					}
				}
			}()
		}

		// Launch 4 concurrent StageWithApplyHook writers (including injected
		// onStaged errors and recovered panics).
		for w := 0; w < numWriters; w++ {
			wid := w
			pid := partition.PartitionID(wid + 1)
			writerWG.Add(1)
			go func() {
				defer writerWG.Done()
				for i := 0; i < writesPerWriter; i++ {
					// Inject an onStaged error on every 17th write and a recovered panic on every 23rd.
					if (wid*writesPerWriter+i)%17 == 16 {
						h.stageOrderMu.Lock()
						_, _ = h.StageWithApplyHook(rt, []byte("err"), false, func(shard.RecordID, uint64) error {
							return errors.New("transient hook err")
						})
						h.stageOrderMu.Unlock()
						continue
					}
					if (wid*writesPerWriter+i)%23 == 22 {
						func() {
							defer func() { _ = recover() }()
							h.stageOrderMu.Lock()
							defer h.stageOrderMu.Unlock()
							_, _ = h.StageWithApplyHook(rt, []byte("panic"), false, func(shard.RecordID, uint64) error {
								panic("transient hook panic")
							})
						}()
						continue
					}

					payload := []byte(fmt.Sprintf("w%d-i%d", wid, i))
					h.stageOrderMu.Lock()
					st, serr := h.StageWithApplyHook(rt, payload, false, func(id shard.RecordID, _ uint64) error {
						h.checkMu.Lock()
						h.expectedByLSN[id.LSN] = pid
						h.checkMu.Unlock()
						h.applyQ.Enqueue(testApplyQEntry{
							lsn:          id.LSN,
							partID:       pid,
							payloadBytes: int32(len(payload)),
						})
						return nil
					})
					h.stageOrderMu.Unlock()
					if serr != nil {
						if !errors.Is(serr, shard.ErrFenced) {
							recordErr(serr)
						}
						continue
					}
					if ferr := rt.Finish(ctx, st); ferr != nil {
						continue
					}
					select {
					case stagedCh <- st:
					case <-ctx.Done():
						return
					}
				}
			}()
		}

		// Periodically exercise Truncate and FlushReplicated while
		// writers/waiters are active.
		maintDone := make(chan struct{})
		go func() {
			defer close(maintDone)
			for i := 0; i < 4 && !writersEnd.Load(); i++ {
				time.Sleep(5 * time.Millisecond)
				if i%2 == 0 {
					// Serialize Truncate against writers via stageOrderMu (matching
					// Runtime.Truncate's exclusive stageMu.Lock), inject a synthetic
					// uncommitted orphan above safeCut, and verify Truncate drops it
					// cleanly without touching live staged records.
					rt.PauseAndDrainApply()
					h.stageOrderMu.Lock()
					safeCut := max(h.AppliedGroupLSN.Load(), max(rt.CommittedLSN(), h.applyQ.LastStagedLSN()))
					h.applyQ.Enqueue(testApplyQEntry{lsn: safeCut + 1000, partID: 99, payloadBytes: 16})
					eng.staging.Truncate(safeCut)
					h.stageOrderMu.Unlock()
					rt.ResumeApply()
				} else {
					// Exercise FlushReplicated concurrently.
					_ = h.FlushReplicated(ctx, rt, func() error {
						return rt.PersistCommitAndApply(ctx, rt.CommittedLSN())
					}, nil)
				}
			}
		}()

		writerWG.Wait()
		writersEnd.Store(true)
		<-maintDone
		close(stagedCh)
		waiterWG.Wait()

		require.NoError(t, firstErr)
		require.Equal(t, uint64(0), h.StagingInFlightLSN.Load(), "StagingInFlightLSN must be 0 after all writers exit")

		// Final drain to committed and assert zero skipped LSNs and empty applyQ.
		require.NoError(t, h.FlushUpTo(ctx, rt, false, true, rt.CommittedLSN(), nil, nil))
		require.Equal(t, rt.CommittedLSN(), h.AppliedGroupLSN.Load())

		h.checkMu.Lock()
		skipErr := h.skippedErr
		h.checkMu.Unlock()
		require.NoError(t, skipErr, "applier must NEVER skip an un-enqueued staged LSN")

		// Exercise StagingResetter.Reset at the drained boundary and verify
		// subsequent stage + WaitApplied completes cleanly.
		rt.PauseAndDrainApply()
		baseAfterDrain := h.AppliedGroupLSN.Load()
		eng.staging.Reset(baseAfterDrain)
		require.Equal(t, baseAfterDrain, h.MinNonTruncatableLSN())
		rt.ResumeApply()

		h.stageOrderMu.Lock()
		stPostReset, err := h.StageWithApplyHook(rt, []byte("post-reset"), false, func(id shard.RecordID, _ uint64) error {
			h.applyQ.Enqueue(testApplyQEntry{lsn: id.LSN, partID: 1, payloadBytes: 10})
			return nil
		})
		h.stageOrderMu.Unlock()
		require.NoError(t, err)
		require.NoError(t, rt.Finish(ctx, stPostReset))
		require.NoError(t, h.WaitApplied(ctx, rt, false, true, stPostReset, nil, nil))
		require.Equal(t, stPostReset.ID.LSN, h.AppliedGroupLSN.Load())

		// Resource-return check.
		h.applyQ.Lock()
		require.Equal(t, 0, len(h.applyQ.entries))
		require.Nil(t, h.applyQ.entries)
		require.Equal(t, 0, cap(h.applyQ.entries))
		require.Equal(t, 0, h.applyQ.headDrops)
		require.Equal(t, int64(0), h.applyQ.bytes)
		require.Nil(t, h.applyQ.pendingByPart)
		h.applyQ.Unlock()
	})
}
