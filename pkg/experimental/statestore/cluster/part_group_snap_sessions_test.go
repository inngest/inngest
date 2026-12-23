package cluster

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/stretchr/testify/require"
)

type fakeSnapReadHandle struct {
	partSnapReadBase
	closeCount atomic.Int64
	onClose    func(*fakeSnapReadHandle)
}

func (h *fakeSnapReadHandle) closeReadSession() {
	n := h.closeCount.Add(1)
	if n != 1 {
		panic(fmt.Sprintf("fakeSnapReadHandle id=%d closed %d times", h.id, n))
	}
	if h.onClose != nil {
		h.onClose(h)
	}
}

type fakeSnapInstallHandle struct {
	partSnapInstallBase
	id           uint64
	abortCount   atomic.Int64
	ownerInUse   atomic.Bool
	ownerDone    atomic.Bool
	payloadMut   uint64 // non-atomic field mutated while inUse == true to catch races under -race
	onAbort      func(*fakeSnapInstallHandle)
	extraLastKey []byte
}

func (h *fakeSnapInstallHandle) abortInstall() {
	if h.ownerInUse.Load() {
		panic(fmt.Sprintf("fakeSnapInstallHandle id=%d aborted while inUse", h.id))
	}
	if h.ownerDone.Load() {
		panic(fmt.Sprintf("fakeSnapInstallHandle id=%d aborted after CompleteInstall", h.id))
	}
	n := h.abortCount.Add(1)
	if n != 1 {
		panic(fmt.Sprintf("fakeSnapInstallHandle id=%d aborted %d times", h.id, n))
	}
	// Mutate non-atomic field inside abortInstall so any concurrent mutation
	// while inUse triggers the Go race detector immediately.
	h.payloadMut ^= 0xDEAD
	if h.onAbort != nil {
		h.onAbort(h)
	}
}

func fuzzMakeEntries(partID partition.PartitionID, chunkSeq uint64, variant uint64, count int) []PartSnapEntry {
	if count <= 0 {
		return nil
	}
	out := make([]PartSnapEntry, count)
	for i := range count {
		var k [24]byte
		binary.BigEndian.PutUint64(k[0:8], uint64(partID))
		binary.BigEndian.PutUint64(k[8:16], chunkSeq)
		binary.BigEndian.PutUint64(k[16:24], uint64(i))
		var v [16]byte
		binary.BigEndian.PutUint64(v[0:8], variant)
		binary.BigEndian.PutUint64(v[8:16], uint64(i))
		out[i] = PartSnapEntry{Key: bytes.Clone(k[:]), Value: bytes.Clone(v[:])}
	}
	return out
}

func fuzzEnvInt(name string, def int) int {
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

// TestPartSnapSessionTableFuzzer runs an always-on 24-seed deterministic
// stateful fuzzer over partSnapSessionTable exercising 3 partitions, epochs
// 1..4, targetGens 0..4, indexed and unindexed chunk streams, duplicate
// retries, mismatches, out-of-order rejection, cap saturation, CloseOnly,
// AdvanceStagingGen, ClearInstalls*, CloseReads*, EvictExpired, CloseAll, and
// ReleaseInstall with strict per-step invariants and end-of-seed drain gates.
func TestPartSnapSessionTableFuzzer(t *testing.T) {
	seeds := fuzzEnvInt("PARTSNAP_FUZZ_SEEDS", 24)
	steps := fuzzEnvInt("PARTSNAP_FUZZ_STEPS", 220)
	trace := os.Getenv("PARTSNAP_FUZZ_TRACE") == "1"

	for seed := 1; seed <= seeds; seed++ {
		seed := seed
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			runPartSnapSessionTableFuzzSeed(t, int64(seed*9176+13), steps, trace)
		})
	}
}

func runPartSnapSessionTableFuzzSeed(t *testing.T, seed int64, steps int, trace bool) {
	t.Helper()
	rng := rand.New(rand.NewSource(seed))

	var activityCount atomic.Int64
	var tbl partSnapSessionTable[*fakeSnapReadHandle, *fakeSnapInstallHandle]
	tbl = newPartSnapSessionTable[*fakeSnapReadHandle, *fakeSnapInstallHandle](uint64(seed), func() {
		// Prove onActivity is strictly called off tbl.mu.
		_, _, _ = tbl.Counts()
		activityCount.Add(1)
	})

	type inUseEntry struct {
		key partSnapInstallKey
		buf *fakeSnapInstallHandle
	}

	var (
		now               time.Duration = 10 * time.Second
		nextHandleID      uint64
		allReads          []*fakeSnapReadHandle
		registeredReads   = make(map[*fakeSnapReadHandle]bool)
		allInstalls       []*fakeSnapInstallHandle
		inUseList         []inUseEntry
		lastStagingGen    = make(map[partition.PartitionID]uint64)
		knownReadIDs      []uint64
		knownInstallKeys  []partSnapInstallKey
		lastReqByKey      = make(map[partSnapInstallKey]PartSnapInstallReq)
		lastChunkSeqByKey = make(map[partSnapInstallKey]uint64)
	)

	assertOffLock := func() {
		// Acquiring tbl.Counts() inside closeReadSession/abortInstall proves
		// tbl.mu (PartGroupPartMig) is NOT held during teardown.
		_, _, _ = tbl.Counts()
	}

	checkInvariants := func(step int, op string) {
		t.Helper()
		tbl.mu.Lock()
		rCount := len(tbl.reads)
		iCount := len(tbl.installs)
		cCount := len(tbl.completed)
		activeReadSet := make(map[*fakeSnapReadHandle]bool, rCount)
		for _, r := range tbl.reads {
			activeReadSet[r] = true
		}
		activeInstallSet := make(map[*fakeSnapInstallHandle]bool, iCount)
		for _, b := range tbl.installs {
			activeInstallSet[b] = true
		}
		genSnap := make(map[partition.PartitionID]uint64, 3)
		for p := partition.PartitionID(1); p <= 3; p++ {
			genSnap[p] = tbl.stagingGen[p]
		}
		tbl.mu.Unlock()

		wantActive := int64(rCount + iCount + cCount)
		require.Equal(t, wantActive, tbl.activeCount.Load(), "seed=%d step=%d op=%s activeCount drift", seed, step, op)
		require.Equal(t, wantActive > 0, tbl.HasActive(), "seed=%d step=%d op=%s HasActive drift", seed, step, op)
		require.LessOrEqual(t, rCount, maxPartSnapReadSessions, "seed=%d step=%d op=%s read cap exceeded", seed, step, op)

		for p := partition.PartitionID(1); p <= 3; p++ {
			require.GreaterOrEqual(t, genSnap[p], lastStagingGen[p],
				"seed=%d step=%d op=%s stagingGen regressed on part %d", seed, step, op, p)
			lastStagingGen[p] = genSnap[p]
		}

		for _, r := range allReads {
			cc := r.closeCount.Load()
			require.LessOrEqual(t, cc, int64(1), "seed=%d step=%d op=%s read double-closed", seed, step, op)
			if activeReadSet[r] {
				require.Equal(t, int64(0), cc, "seed=%d step=%d op=%s active read was closed", seed, step, op)
			} else if registeredReads[r] {
				require.Equal(t, int64(1), cc, "seed=%d step=%d op=%s detached read was not closed", seed, step, op)
			}
		}

		inUseSet := make(map[*fakeSnapInstallHandle]bool, len(inUseList))
		for _, u := range inUseList {
			inUseSet[u.buf] = true
		}
		for _, b := range allInstalls {
			ac := b.abortCount.Load()
			require.LessOrEqual(t, ac, int64(1), "seed=%d step=%d op=%s install double-aborted", seed, step, op)
			if inUseSet[b] {
				require.Equal(t, int64(0), ac, "seed=%d step=%d op=%s inUse install aborted", seed, step, op)
			}
			if b.ownerDone.Load() {
				require.Equal(t, int64(0), ac, "seed=%d step=%d op=%s completed install aborted", seed, step, op)
			}
			if !activeInstallSet[b] && !inUseSet[b] && !b.ownerDone.Load() {
				require.Equal(t, int64(1), ac, "seed=%d step=%d op=%s detached idle install leaked without abort", seed, step, op)
			}
		}
	}

	randPart := func() partition.PartitionID { return partition.PartitionID(rng.Intn(3) + 1) }
	randEpoch := func() partition.OwnershipEpoch { return partition.OwnershipEpoch(rng.Intn(4) + 1) }
	randGen := func() uint64 { return uint64(rng.Intn(5)) }

	releaseOneInUse := func(idx int, forceAbort bool) {
		u := inUseList[idx]
		inUseList = append(inUseList[:idx], inUseList[idx+1:]...)
		u.buf.ownerInUse.Store(false)
		tbl.ReleaseInstall(u.key, u.buf, now, forceAbort)
	}

	for step := range steps {
		// Advance clock occasionally, including jumps past idle TTL.
		switch rng.Intn(10) {
		case 0:
			now += partSnapSessionIdleTTL + time.Second
		case 1, 2:
			now += 15 * time.Second
		default:
			now += time.Second
		}

		opNum := rng.Intn(20)
		opName := ""
		switch opNum {
		case 0, 1: // RegisterRead (with optional PrepareNewRead or validateLocked failure)
			opName = "RegisterRead"
			p := randPart()
			ep := randEpoch()
			if rng.Intn(2) == 0 {
				_ = tbl.PrepareNewRead(p, now)
			}
			h := &fakeSnapReadHandle{
				partSnapReadBase: partSnapReadBase{partID: p, epoch: ep, lastAccess: now},
				onClose:          func(*fakeSnapReadHandle) { assertOffLock() },
			}
			allReads = append(allReads, h)
			failVal := rng.Intn(6) == 0
			id, err := tbl.RegisterRead(h, uint64(rng.Intn(4)+1), now, func() error {
				if failVal {
					return ErrPartStaleEpoch
				}
				return nil
			})
			if err != nil {
				h.closeReadSession()
			} else {
				registeredReads[h] = true
				knownReadIDs = append(knownReadIDs, id)
				require.NotZero(t, id)
			}

		case 2: // LookupAndTouchRead + TouchRead
			opName = "LookupAndTouchRead"
			var id uint64 = 999999
			if len(knownReadIDs) > 0 && rng.Intn(4) != 0 {
				id = knownReadIDs[rng.Intn(len(knownReadIDs))]
			}
			if sess, ok := tbl.LookupAndTouchRead(id, now); ok {
				require.True(t, tbl.TouchRead(id, sess, now))
			}

		case 3: // CloseRead / DetachAndCloseReadIfMatch / CloseReadsForReq
			opName = "CloseRead"
			switch rng.Intn(3) {
			case 0:
				if len(knownReadIDs) > 0 {
					tbl.CloseRead(knownReadIDs[rng.Intn(len(knownReadIDs))])
				}
			case 1:
				if len(allReads) > 0 {
					r := allReads[rng.Intn(len(allReads))]
					tbl.DetachAndCloseReadIfMatch(r.id, r)
				}
			case 2:
				req := PartSnapReadReq{
					PartitionID: randPart(),
					CloseOnly:   true,
				}
				if rng.Intn(2) == 0 && len(knownReadIDs) > 0 {
					req.SnapID = knownReadIDs[rng.Intn(len(knownReadIDs))]
				}
				if rng.Intn(2) == 0 {
					req.OwnershipEpoch = randEpoch()
				}
				tbl.CloseReadsForReq(req)
			}

		case 4: // CloseReadsForPartition / CloseReadsBelowEpoch / CloseAllReads
			opName = "CloseReadsScope"
			switch rng.Intn(3) {
			case 0:
				tbl.CloseReadsForPartition(randPart())
			case 1:
				tbl.CloseReadsBelowEpoch(randPart(), randEpoch())
			case 2:
				tbl.CloseAllReads()
			}

		case 5, 6, 7, 8: // Install chunk step (PreValidate -> CheckoutOrPrepare -> Register -> Record/Complete/Release)
			opName = "InstallChunk"
			var key partSnapInstallKey
			if len(knownInstallKeys) > 0 && rng.Intn(3) != 0 {
				key = knownInstallKeys[rng.Intn(len(knownInstallKeys))]
			} else {
				key = partSnapInstallKey{partID: randPart(), snapID: uint64(rng.Intn(8) + 1)}
				knownInstallKeys = append(knownInstallKeys, key)
			}

			var req PartSnapInstallReq
			prevReq, hasPrev := lastReqByKey[key]
			mode := rng.Intn(7)
			switch {
			case mode == 0 && hasPrev: // Exact duplicate retry (indexed or unindexed)
				req = prevReq
			case mode == 1 && hasPrev: // Retry with payload mismatch
				req = prevReq
				req.Entries = fuzzMakeEntries(key.partID, lastChunkSeqByKey[key], 99999+uint64(step), 2)
			case mode == 2 && hasPrev: // Out-of-order chunk skip
				req = prevReq
				req.ChunkIndex = prevReq.ChunkIndex + 2
				req.Entries = fuzzMakeEntries(key.partID, lastChunkSeqByKey[key]+2, uint64(step), 2)
			case mode == 3 && hasPrev: // Next contiguous indexed chunk
				nextSeq := lastChunkSeqByKey[key] + 1
				req = PartSnapInstallReq{
					PartitionID:   key.partID,
					ExpectedEpoch: prevReq.ExpectedEpoch,
					SnapID:        key.snapID,
					SnapSeq:       prevReq.SnapSeq,
					TargetGen:     prevReq.TargetGen,
					ChunkIndex:    prevReq.ChunkIndex + 1,
					Entries:       fuzzMakeEntries(key.partID, nextSeq, uint64(step), rng.Intn(3)),
					Final:         rng.Intn(3) == 0,
				}
			case mode == 4 && hasPrev && prevReq.ChunkIndex == 0: // Unindexed next chunk (ChunkIndex == 0)
				nextSeq := lastChunkSeqByKey[key] + 1
				req = PartSnapInstallReq{
					PartitionID:   key.partID,
					ExpectedEpoch: prevReq.ExpectedEpoch,
					SnapID:        key.snapID,
					SnapSeq:       prevReq.SnapSeq,
					TargetGen:     prevReq.TargetGen,
					ChunkIndex:    0,
					Entries:       fuzzMakeEntries(key.partID, nextSeq, uint64(step), rng.Intn(3)+1),
					Final:         rng.Intn(3) == 0,
				}
			default: // Fresh chunk 0 (or occasional non-zero chunk 0 test)
				ci := uint64(0)
				if rng.Intn(8) == 0 {
					ci = uint64(rng.Intn(3) + 1)
				}
				req = PartSnapInstallReq{
					PartitionID:   key.partID,
					ExpectedEpoch: randEpoch(),
					SnapID:        key.snapID,
					SnapSeq:       partition.PartitionSeq(rng.Intn(10) + 1),
					TargetGen:     randGen(),
					ChunkIndex:    ci,
					Entries:       fuzzMakeEntries(key.partID, 1, uint64(step), rng.Intn(3)),
					Final:         rng.Intn(4) == 0,
				}
			}

			existingGen := uint64(rng.Intn(4))
			_, hasPreComp, _, preErr := tbl.PreValidateInstall(req, existingGen, now, func(buf *fakeSnapInstallHandle, isDup bool) error {
				if !isDup && len(req.Entries) > 0 && len(buf.extraLastKey) > 0 && bytes.Compare(buf.extraLastKey, req.Entries[0].Key) >= 0 {
					return ErrInvalidMessage
				}
				return nil
			})
			if preErr != nil || hasPreComp {
				break
			}

			buf, found, effGen, _, isDup, err := tbl.CheckoutOrPrepareInstall(req, existingGen, now)
			if err != nil {
				break
			}
			if !found {
				nextHandleID++
				cand := &fakeSnapInstallHandle{
					partSnapInstallBase: partSnapInstallBase{
						epoch:      req.ExpectedEpoch,
						targetGen:  req.TargetGen,
						lastAccess: now,
						inUse:      true,
					},
					id:      nextHandleID,
					onAbort: func(*fakeSnapInstallHandle) { assertOffLock() },
				}
				allInstalls = append(allInstalls, cand)
				failReg := rng.Intn(8) == 0
				if rErr := tbl.RegisterInstall(key, cand, now, func() error {
					if failReg {
						return ErrNeedCatchup
					}
					return nil
				}); rErr != nil {
					break
				}
				buf = cand
			}

			buf.ownerInUse.Store(true)
			buf.payloadMut++
			lastMeta := makePartSnapChunkMeta(req.Entries)
			if !isDup {
				buf.RecordLastChunk(req, lastMeta)
				if len(req.Entries) > 0 {
					buf.extraLastKey = bytes.Clone(req.Entries[len(req.Entries)-1].Key)
				}
				lastChunkSeqByKey[key]++
				lastReqByKey[key] = req
			}

			// Either keep inUse across subsequent fuzz steps (to test concurrent
			// disruptors against inUse buffers!), complete it, abort it, or
			// release it idle.
			action := rng.Intn(5)
			switch {
			case req.Final && action != 0:
				buf.ownerDone.Store(true)
				tbl.CompleteInstall(key, buf, partSnapCompletedMeta{
					epoch:           req.ExpectedEpoch,
					snapSeq:         req.SnapSeq,
					targetGen:       effGen,
					incarnation:     1,
					digest:          123,
					lastChunk:       lastMeta,
					finalChunkIndex: req.ChunkIndex,
					lastAccess:      now,
				})
				buf.ownerInUse.Store(false)
				tbl.ReleaseInstall(key, buf, now, false)
			case action == 0 && len(inUseList) < 4:
				// Hold inUse across future steps so Clear/AdvanceStagingGen/CloseAll
				// and PreValidate/CheckoutOrPrepare hit an active inUse buffer!
				inUseList = append(inUseList, inUseEntry{key: key, buf: buf})
			case action == 1:
				buf.ownerInUse.Store(false)
				tbl.DetachAndAbortInstall(key, buf)
				tbl.ReleaseInstall(key, buf, now, false)
			case action == 2:
				// Simulate panic unwind with forceAbort=true.
				buf.ownerInUse.Store(false)
				tbl.ReleaseInstall(key, buf, now, true)
			default:
				buf.ownerInUse.Store(false)
				tbl.ReleaseInstall(key, buf, now, false)
			}

		case 9, 10: // Release an inUse install buffer (normal, CompleteInstall, or forceAbort)
			opName = "ReleaseInUse"
			if len(inUseList) > 0 {
				idx := rng.Intn(len(inUseList))
				releaseOneInUse(idx, rng.Intn(3) == 0)
			}

		case 11: // AdvanceStagingGen
			opName = "AdvanceStagingGen"
			tbl.AdvanceStagingGen(randPart(), randGen(), rng.Intn(2) == 0)

		case 12: // ClearInstallsForPartition
			opName = "ClearInstallsForPartition"
			tbl.ClearInstallsForPartition(randPart())

		case 13: // ClearInstallsBelowEpoch
			opName = "ClearInstallsBelowEpoch"
			tbl.ClearInstallsBelowEpoch(randPart(), randEpoch())

		case 14: // ClearInstallsBelowGen
			opName = "ClearInstallsBelowGen"
			tbl.ClearInstallsBelowGen(randPart(), randGen())

		case 15: // DetachOtherInstalls
			opName = "DetachOtherInstalls"
			tbl.DetachOtherInstalls(randPart(), uint64(rng.Intn(8)+1))

		case 16: // EvictExpired
			opName = "EvictExpired"
			_ = tbl.HasExpired(now)
			tbl.EvictExpired(now)

		case 17: // CloseAll (resets stagingGen monotonically tracking)
			opName = "CloseAll"
			tbl.CloseAll()
			for p := partition.PartitionID(1); p <= 3; p++ {
				lastStagingGen[p] = 0
			}

		case 18: // Cap saturation check on reads (fill and verify cap)
			opName = "CapSaturationCheck"
			if step%50 == 0 {
				// Register up to cap on unique synthetic partitions > 100 then close them.
				var capIDs []uint64
				for k := range maxPartSnapReadSessions + 2 {
					h := &fakeSnapReadHandle{
						partSnapReadBase: partSnapReadBase{
							partID:     partition.PartitionID(1000 + k),
							epoch:      1,
							lastAccess: now,
						},
						onClose: func(*fakeSnapReadHandle) { assertOffLock() },
					}
					allReads = append(allReads, h)
					id, err := tbl.RegisterRead(h, 1, now, nil)
					if err != nil {
						require.ErrorIs(t, err, ErrCatchupAborted)
						h.closeReadSession()
						break
					}
					registeredReads[h] = true
					capIDs = append(capIDs, id)
				}
				for _, id := range capIDs {
					tbl.CloseRead(id)
				}
			}

		case 19: // Query helpers
			opName = "Queries"
			_ = tbl.HasActiveReadsOrInstalls()
			_ = tbl.HasExpired(now)
			_ = tbl.StagingGen(randPart())
		}

		if trace {
			r, i, c := tbl.Counts()
			t.Logf("seed=%d step=%d op=%s counts=(%d,%d,%d) inUse=%d", seed, step, opName, r, i, c, len(inUseList))
		}
		checkInvariants(step, opName)
	}

	// End-of-seed drain & resource-return gate.
	for len(inUseList) > 0 {
		releaseOneInUse(len(inUseList)-1, false)
	}
	now += partSnapSessionIdleTTL + time.Second
	tbl.EvictExpired(now)

	r, i, c := tbl.Counts()
	require.Equal(t, 0, r, "seed=%d leaked reads after drain", seed)
	require.Equal(t, 0, i, "seed=%d leaked installs after drain", seed)
	require.Equal(t, 0, c, "seed=%d leaked completed records after drain", seed)
	require.False(t, tbl.HasActive())
	require.False(t, tbl.HasActiveReadsOrInstalls())
	require.False(t, tbl.HasExpired(now))

	for _, rh := range allReads {
		require.Equal(t, int64(1), rh.closeCount.Load(), "seed=%d read handle must be closed exactly once", seed)
	}
	for _, ih := range allInstalls {
		if ih.ownerDone.Load() {
			require.Equal(t, int64(0), ih.abortCount.Load(), "seed=%d completed install must never be aborted", seed)
		} else {
			require.Equal(t, int64(1), ih.abortCount.Load(), "seed=%d incomplete install must be aborted exactly once", seed)
		}
	}
}

// TestPartSnapSessionTableConcurrentRaceStress hammers partSnapSessionTable
// with 12 concurrent goroutines (4 installers mutating non-atomic fields +
// panics/aborts/completes, 4 readers acquiring simulated PartGroupMu ->
// PartGroupPartMu inside RegisterRead validateLocked, and 4 disruptors calling
// AdvanceStagingGen/ClearInstalls*/CloseReads*/EvictExpired/CloseAll) under
// -race and -tags=lockrank, proving zero races, zero rank inversions, off-lock
// one-shot teardown, and zero leaked handles.
func TestPartSnapSessionTableConcurrentRaceStress(t *testing.T) {
	var (
		groupMu lockrank.RWMutex[lockrank.PartGroupMu]
		partMu  lockrank.RWMutex[lockrank.PartGroupPartMu]
		dirty   shard.DirtySet
		clockNS atomic.Int64
	)
	const stressShardID uint32 = 1
	clockNS.Store(int64(10 * time.Second))
	monoNow := func() time.Duration {
		return time.Duration(clockNS.Add(int64(250 * time.Millisecond)))
	}

	var tbl partSnapSessionTable[*fakeSnapReadHandle, *fakeSnapInstallHandle]
	tbl = newPartSnapSessionTable[*fakeSnapReadHandle, *fakeSnapInstallHandle](4242, func() {
		// Verify onActivity is never invoked while holding tbl.mu and mirror
		// production Node.partMigDirty.MarkDirty wiring.
		_, _, _ = tbl.Counts()
		dirty.MarkDirty(stressShardID)
	})

	var (
		trackMu     sync.Mutex
		allReads    []*fakeSnapReadHandle
		allInstalls []*fakeSnapInstallHandle
		nextID      atomic.Uint64
	)
	recordRead := func(h *fakeSnapReadHandle) {
		trackMu.Lock()
		allReads = append(allReads, h)
		trackMu.Unlock()
	}
	recordInstall := func(h *fakeSnapInstallHandle) {
		trackMu.Lock()
		allInstalls = append(allInstalls, h)
		trackMu.Unlock()
	}

	var wg sync.WaitGroup
	const itersPerWorker = 150

	// 4 installer goroutines
	for w := range 4 {
		w := w
		wg.Add(1)
		go func() {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(1000 + w)))
			for range itersPerWorker {
				p := partition.PartitionID(rng.Intn(3) + 1)
				snapID := uint64(rng.Intn(6) + 1)
				key := partSnapInstallKey{partID: p, snapID: snapID}
				now := monoNow()
				req := PartSnapInstallReq{
					PartitionID:   p,
					ExpectedEpoch: partition.OwnershipEpoch(rng.Intn(3) + 1),
					SnapID:        snapID,
					SnapSeq:       partition.PartitionSeq(rng.Intn(5) + 1),
					TargetGen:     uint64(rng.Intn(4)),
					ChunkIndex:    0,
					Entries:       fuzzMakeEntries(p, 1, uint64(rng.Intn(10)), 2),
					Final:         rng.Intn(3) == 0,
				}
				_, hasComp, _, preErr := tbl.PreValidateInstall(req, 0, now, nil)
				if preErr != nil || hasComp {
					continue
				}
				buf, found, effGen, _, isDup, err := tbl.CheckoutOrPrepareInstall(req, 0, now)
				if err != nil {
					continue
				}
				if !found {
					cand := &fakeSnapInstallHandle{
						partSnapInstallBase: partSnapInstallBase{
							epoch:      req.ExpectedEpoch,
							targetGen:  req.TargetGen,
							lastAccess: now,
							inUse:      true,
						},
						id: nextID.Add(1),
						onAbort: func(*fakeSnapInstallHandle) {
							_, _, _ = tbl.Counts()
						},
					}
					recordInstall(cand)
					if rErr := tbl.RegisterInstall(key, cand, now, nil); rErr != nil {
						continue
					}
					buf = cand
				}

				func() {
					defer func() {
						_ = recover()
					}()
					forceAbort := false
					buf.ownerInUse.Store(true)
					defer func() {
						buf.ownerInUse.Store(false)
						tbl.ReleaseInstall(key, buf, monoNow(), forceAbort)
					}()

					// Mutate non-atomic fields while inUse == true; any concurrent
					// abortInstall() would trigger -race AND panic!
					buf.payloadMut++
					lastMeta := makePartSnapChunkMeta(req.Entries)
					if !isDup {
						buf.RecordLastChunk(req, lastMeta)
					}

					switch rng.Intn(5) {
					case 0: // Simulated panic unwind
						forceAbort = true
						panic("simulated installer panic")
					case 1: // Explicit DetachAndAbortInstall
						buf.ownerInUse.Store(false)
						tbl.DetachAndAbortInstall(key, buf)
					case 2: // CompleteInstall
						buf.ownerDone.Store(true)
						tbl.CompleteInstall(key, buf, partSnapCompletedMeta{
							epoch:           req.ExpectedEpoch,
							snapSeq:         req.SnapSeq,
							targetGen:       effGen,
							incarnation:     1,
							digest:          77,
							lastChunk:       lastMeta,
							finalChunkIndex: req.ChunkIndex,
							lastAccess:      monoNow(),
						})
					default:
						// Leave idle in table for next chunk or disruptor.
					}
				}()
			}
		}()
	}

	// 4 reader goroutines (exercising PartGroupPartMig -> PartGroupMu -> PartGroupPartMu)
	for w := range 4 {
		w := w
		wg.Add(1)
		go func() {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(2000 + w)))
			for range itersPerWorker {
				p := partition.PartitionID(rng.Intn(3) + 1)
				ep := partition.OwnershipEpoch(rng.Intn(3) + 1)
				now := monoNow()
				_ = tbl.PrepareNewRead(p, now)
				h := &fakeSnapReadHandle{
					partSnapReadBase: partSnapReadBase{partID: p, epoch: ep, lastAccess: now},
					onClose: func(*fakeSnapReadHandle) {
						_, _, _ = tbl.Counts()
					},
				}
				recordRead(h)
				id, err := tbl.RegisterRead(h, uint64(rng.Intn(3)+1), now, func() error {
					// Simulate KVGroup/QueueGroup Phase-3 lock chain under -tags=lockrank.
					groupMu.RLock()
					partMu.RLock()
					partMu.RUnlock()
					groupMu.RUnlock()
					if rng.Intn(7) == 0 {
						return ErrPartStaleEpoch
					}
					return nil
				})
				if err != nil {
					h.closeReadSession()
					continue
				}
				if got, ok := tbl.LookupAndTouchRead(id, monoNow()); ok {
					_ = tbl.TouchRead(id, got, monoNow())
				}
				switch rng.Intn(4) {
				case 0:
					tbl.DetachAndCloseReadIfMatch(id, h)
				case 1:
					tbl.CloseRead(id)
				case 2:
					tbl.CloseReadsForReq(PartSnapReadReq{
						PartitionID:    p,
						OwnershipEpoch: ep,
						SnapID:         id,
						CloseOnly:      true,
					})
				default:
					// Leave open for disruptors or final CloseAll.
				}
			}
		}()
	}

	// 4 disruptor goroutines
	for w := range 4 {
		w := w
		wg.Add(1)
		go func() {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(3000 + w)))
			for range itersPerWorker {
				p := partition.PartitionID(rng.Intn(3) + 1)
				ep := partition.OwnershipEpoch(rng.Intn(4) + 1)
				gen := uint64(rng.Intn(5))
				switch rng.Intn(10) {
				case 0:
					tbl.AdvanceStagingGen(p, gen, true)
				case 1:
					tbl.ClearInstallsForPartition(p)
				case 2:
					tbl.ClearInstallsBelowEpoch(p, ep)
				case 3:
					tbl.ClearInstallsBelowGen(p, gen)
				case 4:
					tbl.DetachOtherInstalls(p, uint64(rng.Intn(6)+1))
				case 5:
					tbl.CloseReadsForPartition(p)
				case 6:
					tbl.CloseReadsBelowEpoch(p, ep)
				case 7:
					if rng.Intn(4) == 0 {
						clockNS.Add(int64(partSnapSessionIdleTTL + time.Second))
					}
					tbl.EvictExpired(monoNow())
				case 8:
					if rng.Intn(3) == 0 {
						tbl.CloseAll()
					} else {
						tbl.CloseAllReads()
					}
				case 9:
					// Exercise the exact production Node.evictExpiredPartMigrationSessions
					// DirtySet cycle concurrently with active writers/readers.
					if ids := dirty.TakeDirty(nil); len(ids) > 0 {
						tbl.EvictExpired(monoNow())
						if tbl.HasActive() {
							dirty.MarkDirty(stressShardID)
						}
					}
				}
			}
		}()
	}

	wg.Wait()
	tbl.CloseAll()
	if ids := dirty.TakeDirty(nil); len(ids) > 0 {
		tbl.EvictExpired(monoNow())
		if tbl.HasActive() {
			dirty.MarkDirty(stressShardID)
		}
	}

	r, i, c := tbl.Counts()
	require.Equal(t, 0, r)
	require.Equal(t, 0, i)
	require.Equal(t, 0, c)
	require.False(t, tbl.HasActive())
	require.Zero(t, dirty.Len())

	for _, rh := range allReads {
		require.Equal(t, int64(1), rh.closeCount.Load(), "every read handle must be closed exactly once")
	}
	for _, ih := range allInstalls {
		if ih.ownerDone.Load() {
			require.Equal(t, int64(0), ih.abortCount.Load(), "completed install must never be aborted")
		} else {
			require.Equal(t, int64(1), ih.abortCount.Load(), "incomplete install must be aborted exactly once")
		}
	}
}

// TestPartSnapSessionTableCallbackPanicRecovery verifies that a recovered panic
// inside RegisterRead.validateLocked, PreValidateInstall.extraValidateLocked,
// or RegisterInstall.validateLocked never leaves partMigMu locked, keeps
// activeCount exact, and aborts any evicted/candidate install handles off-lock.
func TestPartSnapSessionTableCallbackPanicRecovery(t *testing.T) {
	var tbl partSnapSessionTable[*fakeSnapReadHandle, *fakeSnapInstallHandle]
	tbl = newPartSnapSessionTable[*fakeSnapReadHandle, *fakeSnapInstallHandle](99, nil)
	now := 10 * time.Second

	// 1. RegisterRead validateLocked panic leaves mu unlocked and activeCount == 0.
	readH := &fakeSnapReadHandle{
		partSnapReadBase: partSnapReadBase{partID: 1, epoch: 1, lastAccess: now},
	}
	require.Panics(t, func() {
		_, _ = tbl.RegisterRead(readH, 1, now, func() error {
			panic("boom-register-read")
		})
	})
	r, i, c := tbl.Counts()
	require.Equal(t, [3]int{0, 0, 0}, [3]int{r, i, c})
	require.False(t, tbl.HasActive())

	// 2. RegisterInstall validateLocked panic leaves mu unlocked and aborts cand off-lock.
	cand := &fakeSnapInstallHandle{
		partSnapInstallBase: partSnapInstallBase{epoch: 1, targetGen: 1, lastAccess: now, inUse: true},
		id:                  1,
		onAbort: func(*fakeSnapInstallHandle) {
			// Proves mu is NOT held during panic-path abort.
			_, _, _ = tbl.Counts()
		},
	}
	require.Panics(t, func() {
		_ = tbl.RegisterInstall(partSnapInstallKey{partID: 1, snapID: 10}, cand, now, func() error {
			panic("boom-register-install")
		})
	})
	require.Equal(t, int64(1), cand.abortCount.Load(), "candidate must be aborted once on validateLocked panic")
	r, i, c = tbl.Counts()
	require.Equal(t, [3]int{0, 0, 0}, [3]int{r, i, c})
	require.False(t, tbl.HasActive())

	// 3. PreValidateInstall extraValidateLocked panic unlocks mu, syncs activeCount,
	//    and aborts expired buffers collected in toAbort before the panic.
	expiredKey := partSnapInstallKey{partID: 2, snapID: 20}
	expiredBuf := &fakeSnapInstallHandle{
		partSnapInstallBase: partSnapInstallBase{epoch: 1, targetGen: 1, lastAccess: now},
		id:                  2,
		onAbort:             func(*fakeSnapInstallHandle) { _, _, _ = tbl.Counts() },
	}
	require.NoError(t, tbl.RegisterInstall(expiredKey, expiredBuf, now, nil))
	tbl.ReleaseInstall(expiredKey, expiredBuf, now, false)

	freshNow := now + partSnapSessionIdleTTL + time.Second
	liveKey := partSnapInstallKey{partID: 1, snapID: 30}
	liveBuf := &fakeSnapInstallHandle{
		partSnapInstallBase: partSnapInstallBase{epoch: 1, targetGen: 1, lastAccess: freshNow},
		id:                  3,
		onAbort:             func(*fakeSnapInstallHandle) { _, _, _ = tbl.Counts() },
	}
	require.NoError(t, tbl.RegisterInstall(liveKey, liveBuf, freshNow, nil))
	tbl.ReleaseInstall(liveKey, liveBuf, freshNow, false)

	require.Panics(t, func() {
		_, _, _, _ = tbl.PreValidateInstall(PartSnapInstallReq{
			PartitionID:   1,
			ExpectedEpoch: 1,
			SnapID:        30,
			ChunkIndex:    0,
		}, 0, freshNow, func(*fakeSnapInstallHandle, bool) error {
			panic("boom-extra-validate")
		})
	})
	require.Equal(t, int64(1), expiredBuf.abortCount.Load(), "expired buffer must still be aborted off-lock on panic")
	require.Equal(t, int64(0), liveBuf.abortCount.Load(), "non-expired buffer must stay attached")
	r, i, c = tbl.Counts()
	require.Equal(t, [3]int{0, 1, 0}, [3]int{r, i, c})
	require.Equal(t, int64(1), tbl.activeCount.Load())

	tbl.CloseAll()
	require.Equal(t, int64(1), liveBuf.abortCount.Load())
}
