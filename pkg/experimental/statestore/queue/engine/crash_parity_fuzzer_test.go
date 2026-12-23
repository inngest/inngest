package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/rand"
	randv2 "math/rand/v2"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/desc"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// Wave D — S-Fuzz-2: Upgraded queue/engine Stateful Crash/Parity Fuzzer covering:
//  1. 2-Replica Primary + Follower asymmetric-tier + failover + crash/replay parity
//     (Option A OpReplicaDigest + Option C CompareLogicalState + zero follower hydration
//     + per-step raw 4-family Pebble bijection + post-drain resource return).
//  2. Real pebblepool.DB on vfs.CrashableMemFS (PowerLossDropAll + PowerLossReorderSubset)
//     with 2 Partitions sharing 1 real Pebble DB AND 1 tight ElasticArenaBudget.
//  3. Extended op families combined with Single-Cut crashes, low-memory double crashes,
//     and GC: Singleton, CommitLease + ErrArenaFull elastic spill / duplicate rollback,
//     seenRing (IdempotencyTTLMS), PauseScope/UnpauseScope, ParkBucket/WakeGroup,
//     WithFIFOFunc (Sequential=true / PointerFlagFIFO), ENOSPC, and missing-segment
//     isolation (B4 / B5 / A7).

func sfuzz2EnvInt(name string, def int) int {
	if raw := os.Getenv(name); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			return v
		}
	}
	return def
}

func sfuzz2TraceEnabled() bool {
	return os.Getenv("QV2_SFUZZ2_TRACE") == "1"
}

type sfuzz2ObservedItem struct {
	ptr        queue.PointerKey
	qid        uint64
	itemKey    queue.ItemKey
	groupID    [16]byte
	atMS       int64
	payload    []byte
	flags      uint16
	leased     bool
	token      queue.LogicalLeaseToken
	tierSource string
}

// sfuzz2AssertRawStorageAndMeta verifies raw 4-family Pebble bijection
// (0x78 <-> 0x7B <-> 0x79 <-> 0x7A), zero legacy 0x7C|0x02 keys, exact
// StoreMeta.CheckpointSeq / AppliedCutSeq / AppliedCutGen consistency,
// qidSeq high-water monotonicity, descriptor counters, and (optionally)
// byte-for-byte payload readability & CRC across hot, cold, and inProg items.
// Works identically on MemBackend and production PebbleBackend.
func sfuzz2AssertRawStorageAndMeta(
	t *testing.T,
	ctx context.Context,
	rawIdx coldstore.IndexBackend,
	p *Partition,
	cstore *coldstore.Store,
	ptrs []queue.PointerKey,
	phase fuzzCheckPhase,
	verifyPayloads bool,
	hasAsyncBudget bool,
	where string,
) map[queue.ItemKey]sfuzz2ObservedItem {
	t.Helper()
	fail := func(format string, args ...any) {
		t.Helper()
		t.Fatalf("SFUZZ2 INVARIANT VIOLATION [%s phase=%d]: "+format, append([]any{where, phase}, args...)...)
	}

	// Acquire coldGateMu -> commitMu (matching TryReclaimBytes / Checkpoint
	// lockrank order) so async ElasticArenaBudget.reclaimLoop() cannot mutate
	// descriptors, Arena handles, or coldstore mid-inspection.
	p.coldGateMu.Lock()
	defer p.coldGateMu.Unlock()
	p.commitMu.Lock()
	defer p.commitMu.Unlock()

	type orderCoord struct {
		qid  uint64
		atMS int64
		key  queue.ItemKey
	}
	type exactCoord struct {
		qid    uint64
		key    queue.ItemKey
		enqSeq uint64
	}
	type eligCoord struct {
		atMS int64
		qid  uint64
	}
	type groupCoord struct {
		groupID [16]byte
		qid     uint64
		key     queue.ItemKey
		enqSeq  uint64
	}

	orderRows := make(map[orderCoord]coldstore.OrderValue)
	exactRows := make(map[exactCoord]coldstore.ExactItemValue)
	eligRows := make(map[eligCoord]uint32)
	orderBucketCnt := make(map[eligCoord]uint32)
	groupRows := make(map[groupCoord]struct{})
	pebbleBulkCancels := make(map[uint64]uint64)
	pebbleWinBulkCancels := make(map[uint64][]coldstore.WindowedBulkCancel)

	var (
		rawAppliedCutSeq    uint64
		rawAppliedCutGen    uint64
		hasRawAppliedCutSeq bool
		rawStoreMeta        coldstore.StoreMeta
		hasRawStoreMeta     bool
	)

	it, err := rawIdx.NewIter([]byte{coldstore.FamilyGroup}, []byte{coldstore.FamilyMeta + 1})
	if err != nil {
		fail("NewIter raw Pebble: %v", err)
	}
	for ok := it.First(); ok; ok = it.Next() {
		k := it.LogicalKey()
		if len(k) == 0 {
			_ = it.Close()
			fail("empty logical key in Pebble")
		}
		switch k[0] {
		case coldstore.FamilyGroup:
			gid, qid, ik, enqSeq, derr := coldstore.DecodeGroupItemKey(k)
			if derr != nil {
				_ = it.Close()
				fail("DecodeGroupItemKey: %v", derr)
			}
			groupRows[groupCoord{groupID: gid, qid: qid, key: ik, enqSeq: enqSeq}] = struct{}{}

		case coldstore.FamilyOrder:
			qid, atMS, ik, derr := coldstore.DecodeOrderKey(k)
			if derr != nil {
				_ = it.Close()
				fail("DecodeOrderKey: %v", derr)
			}
			ov, verr := coldstore.DecodeOrderVal(it.Value())
			if verr != nil {
				_ = it.Close()
				fail("DecodeOrderVal: %v", verr)
			}
			orderRows[orderCoord{qid: qid, atMS: atMS, key: ik}] = ov
			orderBucketCnt[eligCoord{atMS: atMS, qid: qid}]++

		case coldstore.FamilyEligibility:
			atMS, qid, derr := coldstore.DecodeEligibilityKey(k)
			if derr != nil {
				_ = it.Close()
				fail("DecodeEligibilityKey: %v", derr)
			}
			cnt, _, _, verr := coldstore.DecodeEligibilityVal(it.Value())
			if verr != nil {
				_ = it.Close()
				fail("DecodeEligibilityVal: %v", verr)
			}
			eligRows[eligCoord{atMS: atMS, qid: qid}] = cnt

		case coldstore.FamilyExactItem:
			ik, enqSeq, derr := coldstore.DecodeExactItemKey(k)
			if derr != nil {
				_ = it.Close()
				fail("DecodeExactItemKey: %v", derr)
			}
			ev, verr := coldstore.DecodeExactItemVal(it.Value())
			if verr != nil {
				_ = it.Close()
				fail("DecodeExactItemVal: %v", verr)
			}
			exactRows[exactCoord{qid: ev.QueueID, key: ik, enqSeq: enqSeq}] = ev

		case coldstore.FamilyMeta:
			if len(k) < 2 {
				continue
			}
			switch k[1] {
			case 0x02:
				_ = it.Close()
				fail("unexpected removed 0x7C|0x02 group cancel tombstone in Pebble")
			case coldstore.MetaSubtypeBulkCancel:
				qid, derr := coldstore.DecodeBulkCancelKey(k)
				if derr != nil {
					_ = it.Close()
					fail("DecodeBulkCancelKey: %v", derr)
				}
				seq, verr := coldstore.DecodeCancelVal(it.Value())
				if verr != nil {
					_ = it.Close()
					fail("DecodeCancelVal(bulk): %v", verr)
				}
				pebbleBulkCancels[qid] = seq
			case coldstore.MetaSubtypeStoreMeta:
				sm, verr := coldstore.DecodeStoreMetaVal(it.Value())
				if verr != nil {
					_ = it.Close()
					fail("DecodeStoreMetaVal(0x7C|0x04): %v", verr)
				}
				rawStoreMeta = sm
				hasRawStoreMeta = true
			case coldstore.MetaSubtypeWindowedBulkCancel:
				qid, cSeq, derr := coldstore.DecodeWindowedBulkCancelKey(k)
				if derr != nil {
					_ = it.Close()
					fail("DecodeWindowedBulkCancelKey: %v", derr)
				}
				startMS, endMS, verr := coldstore.DecodeWindowedBulkCancelVal(it.Value())
				if verr != nil {
					_ = it.Close()
					fail("DecodeWindowedBulkCancelVal: %v", verr)
				}
				pebbleWinBulkCancels[qid] = append(pebbleWinBulkCancels[qid], coldstore.WindowedBulkCancel{
					QueueID:   qid,
					CancelSeq: cSeq,
					StartMS:   startMS,
					EndMS:     endMS,
				})
			case coldstore.MetaSubtypeAppliedCutSeq:
				cutSeq, cutGen, verr := coldstore.DecodeAppliedCutMetaVal(it.Value())
				if verr != nil {
					_ = it.Close()
					fail("DecodeAppliedCutMetaVal(0x7C|0x08): %v", verr)
				}
				rawAppliedCutSeq = cutSeq
				rawAppliedCutGen = cutGen
				hasRawAppliedCutSeq = true
			}
		}
	}
	if ierr := it.Error(); ierr != nil {
		_ = it.Close()
		fail("raw Pebble iter error: %v", ierr)
	}
	_ = it.Close()

	// 1a. 0x79 -> 0x7B exact bijection.
	for oc, ov := range orderRows {
		ec := exactCoord{qid: oc.qid, key: oc.key, enqSeq: ov.EnqueueSeq}
		ev, ok := exactRows[ec]
		if !ok {
			fail("orphan 0x79 order row without 0x7B exact row: qid=%d atMS=%d key=%x enqSeq=%d",
				oc.qid, oc.atMS, oc.key[:4], ov.EnqueueSeq)
		}
		if ev.AtMS != oc.atMS || ev.Ref != ov.Ref || ev.Flags != ov.Flags || ev.GroupID != ov.GroupID {
			fail("0x79 <-> 0x7B value mismatch for qid=%d key=%x enqSeq=%d", oc.qid, oc.key[:4], ov.EnqueueSeq)
		}
	}

	// 1b. Strict 0x78 <-> 0x7B bijection.
	for ec, ev := range exactRows {
		if ev.GroupID == ([16]byte{}) {
			continue
		}
		gc := groupCoord{groupID: ev.GroupID, qid: ec.qid, key: ec.key, enqSeq: ec.enqSeq}
		if _, ok := groupRows[gc]; !ok {
			fail("missing 0x78 group row for 0x7B exact row: gid=%x qid=%d key=%x enqSeq=%d",
				ev.GroupID[:4], ec.qid, ec.key[:4], ec.enqSeq)
		}
	}
	for gc := range groupRows {
		ec := exactCoord{qid: gc.qid, key: gc.key, enqSeq: gc.enqSeq}
		ev, ok := exactRows[ec]
		if !ok || ev.GroupID != gc.groupID {
			fail("orphan 0x78 group row without matching 0x7B exact row: gid=%x qid=%d key=%x enqSeq=%d",
				gc.groupID[:4], gc.qid, gc.key[:4], gc.enqSeq)
		}
	}

	// 1c. Live (non-scope-canceled) 0x7B -> 0x79 bijection.
	isWindowedBulkCanceledRow := func(ec exactCoord, ev coldstore.ExactItemValue) bool {
		if ev.Flags&queue.ItemFlagFinalize != 0 {
			return false
		}
		for _, wbc := range pebbleWinBulkCancels[ec.qid] {
			if wbc.Matches(ev.GroupID, ec.enqSeq, ev.Flags) {
				return true
			}
		}
		if !p.tracker.hasAnyGroupOrBulkAtomic.Load() {
			return false
		}
		for _, ptr := range ptrs {
			if p.tracker.isCanceled(ec.key, ev.GroupID, ptr.Scope.L4, ec.enqSeq) {
				return true
			}
		}
		return false
	}
	for ec, ev := range exactRows {
		coveredByCancel := ev.Flags&queue.ItemFlagFinalize == 0 &&
			pebbleBulkCancels[ec.qid] >= ec.enqSeq
		oc := orderCoord{qid: ec.qid, atMS: ev.AtMS, key: ec.key}
		ov, ok := orderRows[oc]
		if !ok {
			if coveredByCancel || isWindowedBulkCanceledRow(ec, ev) {
				continue
			}
			fail("orphan 0x7B exact row without 0x79 order row: qid=%d key=%x enqSeq=%d atMS=%d",
				ec.qid, ec.key[:4], ec.enqSeq, ev.AtMS)
		}
		if ov.EnqueueSeq != ec.enqSeq {
			if !(ov.EnqueueSeq > ec.enqSeq && (coveredByCancel || isWindowedBulkCanceledRow(ec, ev))) {
				fail("0x7B exact row seq mismatch against 0x79: qid=%d key=%x exactSeq=%d orderSeq=%d",
					ec.qid, ec.key[:4], ec.enqSeq, ov.EnqueueSeq)
			}
		}
	}

	// 1d. Exact 0x7A <-> 0x79 bucket count bijection.
	for bucket, wantCnt := range orderBucketCnt {
		gotCnt, ok := eligRows[bucket]
		if !ok || gotCnt != wantCnt {
			fail("0x7A eligibility mismatch for (atMS=%d, qid=%d): got=%d (ok=%v) want=%d",
				bucket.atMS, bucket.qid, gotCnt, ok, wantCnt)
		}
	}
	for bucket, gotCnt := range eligRows {
		if wantCnt := orderBucketCnt[bucket]; wantCnt == 0 || gotCnt != wantCnt {
			fail("orphan/drifted 0x7A eligibility bucket (atMS=%d, qid=%d): got=%d want=%d",
				bucket.atMS, bucket.qid, gotCnt, wantCnt)
		}
	}

	// 2. Allocator, StoreMeta.CheckpointSeq, and AppliedCutSeq/Gen invariants.
	maxKnownQIDSeq := desc.QueueIDSeqNum(cstore.MaxKnownQueueID())
	if gotHW := p.qidSeq.HighWater(); gotHW < maxKnownQIDSeq {
		fail("qidSeq high-water regression: qidSeq.HighWater()=%d < MaxKnownQueueID seq=%d", gotHW, maxKnownQIDSeq)
	}

	ckptSeq := uint64(p.checkpointSeq)
	appliedCutSeq := cstore.AppliedCutSeq()
	appliedCutGen := cstore.AppliedCutGen()
	inMemSM := cstore.StoreMeta()
	if appliedCutSeq > ckptSeq {
		fail("AppliedCutSeq (%d) advanced ahead of checkpointSeq (%d)", appliedCutSeq, ckptSeq)
	}
	if hasRawAppliedCutSeq && (rawAppliedCutSeq != appliedCutSeq || rawAppliedCutGen != appliedCutGen) {
		fail("raw Pebble 0x7C|0x08 (seq=%d gen=%d) != coldstore (seq=%d gen=%d)",
			rawAppliedCutSeq, rawAppliedCutGen, appliedCutSeq, appliedCutGen)
	}
	if hasRawStoreMeta && rawStoreMeta.CheckpointSeq != inMemSM.CheckpointSeq {
		fail("raw Pebble 0x7C|0x04 StoreMeta.CheckpointSeq (%d) != in-memory (%d)",
			rawStoreMeta.CheckpointSeq, inMemSM.CheckpointSeq)
	}
	for qid, cseq := range pebbleBulkCancels {
		if cseq > ckptSeq {
			fail("Pebble 0x7C|0x03 bulkCancel qid=%d has seq=%d > checkpointSeq=%d", qid, cseq, ckptSeq)
		}
	}

	switch phase {
	case fuzzPhasePostReopenBeforeReplay:
		if p.hasCheckpointed {
			if appliedCutSeq != ckptSeq {
				fail("post-reopen AppliedCutSeq=%d != checkpointSeq=%d", appliedCutSeq, ckptSeq)
			}
			if max(inMemSM.CheckpointSeq, appliedCutSeq) < ckptSeq {
				fail("post-reopen max(StoreMeta.CheckpointSeq=%d, AppliedCutSeq=%d) < ckptSeq=%d",
					inMemSM.CheckpointSeq, appliedCutSeq, ckptSeq)
			}
		} else if appliedCutSeq != 0 {
			fail("post-reopen without checkpoint expected AppliedCutSeq=0, got %d", appliedCutSeq)
		}
	case fuzzPhasePostCheckpoint:
		// When an ElasticArenaBudget is attached, its background reclaimLoop
		// may invoke TryReclaimBytes in the window after Checkpoint() releases
		// coldGateMu and before our inspector re-acquires it, setting
		// p.dirtyCheckpoint=true and potentially spilling colliding rows into
		// PendingCut. Only relax PendingCutSize==0 in that exact async case.
		asyncSpilledAfterCkpt := hasAsyncBudget && p.dirtyCheckpoint
		if !asyncSpilledAfterCkpt && (p.PendingCutSize() != 0 || cstore.PendingCutSize() != 0) {
			fail("post-checkpoint PendingCutSize non-zero: part=%d cold=%d (dirtyCkpt=%v)",
				p.PendingCutSize(), cstore.PendingCutSize(), p.dirtyCheckpoint)
		}
		if p.hasCheckpointed {
			if appliedCutSeq != ckptSeq {
				fail("post-checkpoint AppliedCutSeq=%d != checkpointSeq=%d", appliedCutSeq, ckptSeq)
			}
			if inMemSM.CheckpointSeq < ckptSeq {
				fail("post-checkpoint StoreMeta.CheckpointSeq=%d < checkpointSeq=%d", inMemSM.CheckpointSeq, ckptSeq)
			}
		}
		if !asyncSpilledAfterCkpt && p.tracker.hasDirtyColdCancelQIDs() {
			fail("post-checkpoint dirtyColdCancelQIDs not empty")
		}
	}

	// 3. Descriptor counters & optional payload CRC verification.
	leases := p.inProg.SnapshotAll()
	leasesByPtr := make(map[queue.PointerKey]int)
	leaseByKey := make(map[queue.ItemKey]InProgEntry, len(leases))
	for _, e := range leases {
		leasesByPtr[e.Pointer]++
		leaseByKey[e.ItemKey] = e
	}

	dirtyCancelQIDs := make(map[uint64]bool)
	for _, packed := range p.tracker.peekDirtyColdCancelBatch(1 << 20) {
		_, qid := unpackQID(packed)
		dirtyCancelQIDs[qid] = true
	}

	type liveDescSnap struct {
		ptr       queue.PointerKey
		qid       uint64
		hotLen    uint32
		coldCount uint32
		inProgCnt uint32
		hotItems  []desc.HotItem
	}
	liveDescs := make(map[uint64]liveDescSnap)
	livePtrToQID := make(map[queue.PointerKey]uint64)

	for i := range p.stripes {
		st := &p.stripes[i]
		st.mu.Lock()
		for qid := range st.liveQIDs {
			dh, d, ok := st.store.LookupByID(qid)
			if !ok {
				st.mu.Unlock()
				fail("stripe %d liveQIDs contains qid=%d missing from desc.Store", i, qid)
			}
			ptr, ptrOK := st.store.PointerKey(dh)
			if !ptrOK {
				st.mu.Unlock()
				fail("stripe %d qid=%d missing PointerKey", i, qid)
			}
			var hotItems []desc.HotItem
			_ = st.store.ForEachHot(dh, func(hi desc.HotItem) bool {
				hotItems = append(hotItems, hi)
				return true
			})
			if uint32(len(hotItems)) != d.HotLen() {
				st.mu.Unlock()
				fail("pointer %v HotLen=%d != ForEachHot=%d", ptr.BucketID, d.HotLen(), len(hotItems))
			}
			liveDescs[qid] = liveDescSnap{
				ptr:       ptr,
				qid:       qid,
				hotLen:    d.HotLen(),
				coldCount: d.ColdCount(),
				inProgCnt: d.InProgCount(),
				hotItems:  hotItems,
			}
			livePtrToQID[ptr] = qid
		}
		st.mu.Unlock()
	}

	for ptr, wantIP := range leasesByPtr {
		qid, ok := livePtrToQID[ptr]
		if !ok {
			fail("inProg has %d leases on pointer %v with no live descriptor", wantIP, ptr.BucketID)
		}
		if gotIP := int(liveDescs[qid].inProgCnt); gotIP != wantIP {
			fail("pointer %v InProgCount=%d != actual inProg entries=%d", ptr.BucketID, gotIP, wantIP)
		}
	}
	for _, ds := range liveDescs {
		if wantIP := leasesByPtr[ds.ptr]; int(ds.inProgCnt) != wantIP {
			fail("pointer %v InProgCount=%d != actual inProg entries=%d", ds.ptr.BucketID, ds.inProgCnt, wantIP)
		}
	}

	p.tracker.mu.Lock()
	for gid, ent := range p.tracker.groupPtrs {
		if ent.firstCount > 0 {
			if _, ok := liveDescs[ent.firstQID]; !ok {
				p.tracker.mu.Unlock()
				fail("groupPtrs[%x] references dead qid=%d", gid[:4], ent.firstQID)
			}
		}
		for qid, cnt := range ent.overflow {
			if cnt > 0 {
				if _, ok := liveDescs[qid]; !ok {
					p.tracker.mu.Unlock()
					fail("groupPtrs[%x] overflow references dead qid=%d", gid[:4], qid)
				}
			}
		}
	}
	p.tracker.mu.Unlock()

	// Verify exact parkedIndex heap/atomic/descriptor bijection after every step
	// (caller already holds p.coldGateMu and p.commitMu).
	var descParkedCount int64
	var descMinWake int64 = math.MaxInt64
	for i := range p.stripes {
		st := &p.stripes[i]
		st.mu.Lock()
		for qid := range st.liveQIDs {
			h, d, ok := st.store.LookupByID(qid)
			if !ok || !d.HasFlag(desc.FlagParked) {
				continue
			}
			ptr, hasPtr := st.store.PointerKeyFor(d)
			if !hasPtr {
				st.mu.Unlock()
				fail("parked descriptor qid=%d missing PointerKey", qid)
			}
			ps, hasPark := st.store.GetParkSide(h)
			if !hasPark {
				st.mu.Unlock()
				fail("parked descriptor qid=%d missing ParkSide", qid)
			}
			heapWake, inHeap := p.parked.Lookup(ptr)
			if !inHeap || heapWake != ps.WakeAtMS {
				st.mu.Unlock()
				fail("parkedIndex mismatch for ptr=%v: inHeap=%v heapWake=%d descWake=%d", ptr.BucketID, inHeap, heapWake, ps.WakeAtMS)
			}
			descParkedCount++
			if ps.WakeAtMS < descMinWake {
				descMinWake = ps.WakeAtMS
			}
		}
		st.mu.Unlock()
	}
	heapLen := p.parked.Len()
	heapMin := p.parked.EarliestWakeMS()
	if heapLen != descParkedCount || p.liveParkedPtrs.Load() != descParkedCount {
		fail("parked count mismatch: heap=%d atomic=%d descs=%d", heapLen, p.liveParkedPtrs.Load(), descParkedCount)
	}
	if heapMin != descMinWake || p.earliestParkWakeMS.Load() != descMinWake {
		fail("earliestParkWakeMS mismatch: heap=%d atomic=%d descs=%d", heapMin, p.earliestParkWakeMS.Load(), descMinWake)
	}

	if !verifyPayloads {
		return nil
	}

	observed := make(map[queue.ItemKey]sfuzz2ObservedItem)
	recordObserved := func(obs sfuzz2ObservedItem) {
		if prev, dup := observed[obs.itemKey]; dup {
			fail("duplicate live item %x found in both %s (at=%d) and %s (at=%d)",
				obs.itemKey[:4], prev.tierSource, prev.atMS, obs.tierSource, obs.atMS)
		}
		observed[obs.itemKey] = obs
	}

	for qid, ds := range liveDescs {
		for _, hi := range ds.hotItems {
			raw, ok := p.arena.BytesCopy(ArenaHandle(hi.PayloadRef))
			if !ok {
				fail("hot item %x missing Arena bytes", hi.ItemKey[:4])
			}
			body, berr := decodeItemBody(raw)
			if berr != nil {
				fail("hot item %x decodeItemBody: %v", hi.ItemKey[:4], berr)
			}
			recordObserved(sfuzz2ObservedItem{
				ptr:        ds.ptr,
				qid:        qid,
				itemKey:    hi.ItemKey,
				groupID:    body.GroupID,
				atMS:       hi.AtMS,
				payload:    body.Payload,
				flags:      body.Flags,
				tierSource: "hot",
			})
		}

		coldItems, serr := cstore.ScanDueOrder(ctx, qid, math.MaxInt64, 1<<20)
		if serr != nil {
			fail("ScanDueOrder(qid=%d): %v", qid, serr)
		}
		leasedInVisible := 0
		windowCanceledInVisible := 0
		refs := make([]coldlog.PayloadRef, 0, len(coldItems))
		for _, ci := range coldItems {
			refs = append(refs, ci.Ref)
			if ip, isIP := leaseByKey[ci.ItemKey]; isIP && ip.IsCold && ip.QueueID == qid && ip.EnqueueSeq == ci.EnqueueSeq {
				leasedInVisible++
			}
		}
		if len(refs) > 0 {
			lease, rerr := cstore.ReadPayloadBatch(ctx, tenantIDFromL1(ds.ptr.Scope.L1), refs)
			if rerr != nil {
				fail("ReadPayloadBatch(ptr=%v qid=%d n=%d): %v", ds.ptr.BucketID, qid, len(refs), rerr)
			}
			for i, ci := range coldItems {
				body, berr := decodeItemBody(lease.Payload(i))
				if berr != nil {
					lease.Release()
					fail("cold item %x decodeItemBody: %v", ci.ItemKey[:4], berr)
				}
				if ip, isIP := leaseByKey[ci.ItemKey]; isIP && ip.IsCold && ip.QueueID == qid && ip.EnqueueSeq == ci.EnqueueSeq {
					continue
				}
				if !isFinalizeItem(body.Flags, ds.ptr, body.GroupID, ci.ItemKey) &&
					p.tracker.isCanceled(ci.ItemKey, body.GroupID, ds.ptr.Scope.L4, ci.EnqueueSeq) {
					windowCanceledInVisible++
					continue
				}
				recordObserved(sfuzz2ObservedItem{
					ptr:        ds.ptr,
					qid:        qid,
					itemKey:    ci.ItemKey,
					groupID:    body.GroupID,
					atMS:       ci.AtMS,
					payload:    bytes.Clone(body.Payload),
					flags:      body.Flags,
					tierSource: "cold",
				})
			}
			lease.Release()
		}

		visibleUnleased := len(coldItems) - leasedInVisible - windowCanceledInVisible
		if dirtyCancelQIDs[qid] {
			if int(ds.coldCount) < visibleUnleased {
				fail("dirty pointer %v qid=%d ColdCount=%d < visibleUnleased=%d", ds.ptr.BucketID, qid, ds.coldCount, visibleUnleased)
			}
		} else if windowCanceledInVisible > 0 && phase == fuzzPhasePostReopenBeforeReplay {
			if int(ds.coldCount) < visibleUnleased {
				fail("post-reopen pointer %v qid=%d ColdCount=%d < visibleUnleased=%d", ds.ptr.BucketID, qid, ds.coldCount, visibleUnleased)
			}
		} else if int(ds.coldCount) != visibleUnleased {
			fail("pointer %v qid=%d ColdCount=%d != visibleUnleased=%d (scan=%d leased=%d winCanceled=%d)",
				ds.ptr.BucketID, qid, ds.coldCount, visibleUnleased, len(coldItems), leasedInVisible, windowCanceledInVisible)
		}
	}

	for _, ip := range leases {
		if ip.IsCold {
			ref, ok, rerr := cstore.ResolveExactItem(ctx, ip.QueueID, ip.ItemKey, ip.EnqueueSeq)
			if rerr != nil || !ok {
				fail("ResolveExactItem leased cold %x: ok=%v err=%v", ip.ItemKey[:4], ok, rerr)
			}
			lease, berr := cstore.ReadPayloadBatch(ctx, tenantIDFromL1(ip.Pointer.Scope.L1), []coldlog.PayloadRef{ref})
			if berr != nil {
				fail("ReadPayloadBatch leased cold %x: %v", ip.ItemKey[:4], berr)
			}
			body, derr := decodeItemBody(lease.Payload(0))
			lease.Release()
			if derr != nil {
				fail("decodeItemBody leased cold %x: %v", ip.ItemKey[:4], derr)
			}
			recordObserved(sfuzz2ObservedItem{
				ptr:        ip.Pointer,
				qid:        ip.QueueID,
				itemKey:    ip.ItemKey,
				groupID:    ip.GroupID,
				atMS:       ip.AtMS,
				payload:    bytes.Clone(body.Payload),
				flags:      ip.Flags,
				leased:     true,
				token:      ip.Token,
				tierSource: "inProg-cold",
			})
		} else {
			payload, rerr := p.ReadLeasedPayload(ctx, ip.ItemKey)
			if rerr != nil {
				fail("ReadLeasedPayload leased hot %x: %v", ip.ItemKey[:4], rerr)
			}
			recordObserved(sfuzz2ObservedItem{
				ptr:        ip.Pointer,
				qid:        ip.QueueID,
				itemKey:    ip.ItemKey,
				groupID:    ip.GroupID,
				atMS:       ip.AtMS,
				payload:    bytes.Clone(payload),
				flags:      ip.Flags,
				leased:     true,
				token:      ip.Token,
				tierSource: "inProg-hot",
			})
		}
	}

	return observed
}

// sfuzz2AssertPostDrainBaseline enforces Rule #2 (Post-Drain Resource Return)
// on any Partition + IndexBackend + coldstore + coldlog: zero raw 0x78/0x79/
// 0x7A/0x7B keys, zero leaked in-memory maps/Arena/descriptors, and baseline
// coldlog segment count/bytes (0).
func sfuzz2AssertPostDrainBaseline(
	t *testing.T,
	rawIdx coldstore.IndexBackend,
	p *Partition,
	cstore *coldstore.Store,
	clog *coldlog.Store,
	where string,
) {
	t.Helper()
	if p.PendingCutSize() != 0 || cstore.PendingCutSize() != 0 {
		t.Fatalf("%s: post-drain PendingCutSize non-zero: part=%d cold=%d",
			where, p.PendingCutSize(), cstore.PendingCutSize())
	}

	it, err := rawIdx.NewIter([]byte{coldstore.FamilyGroup}, []byte{coldstore.FamilyExactItem + 1})
	if err != nil {
		t.Fatalf("%s: post-drain Pebble scan: %v", where, err)
	}
	var gN, oN, eN, xN int
	for ok := it.First(); ok; ok = it.Next() {
		switch it.LogicalKey()[0] {
		case coldstore.FamilyGroup:
			gN++
		case coldstore.FamilyOrder:
			oN++
		case coldstore.FamilyEligibility:
			eN++
		case coldstore.FamilyExactItem:
			xN++
		}
	}
	if ierr := it.Error(); ierr != nil {
		_ = it.Close()
		t.Fatalf("%s: post-drain Pebble iter err: %v", where, ierr)
	}
	_ = it.Close()
	if gN != 0 || oN != 0 || eN != 0 || xN != 0 {
		t.Fatalf("%s: post-drain raw Pebble not empty: 0x78=%d 0x79=%d 0x7A=%d 0x7B=%d",
			where, gN, oN, eN, xN)
	}

	st := p.Stats()
	if st.HotItems != 0 || st.ColdItems != 0 || st.InProgItems != 0 || st.ProvisionalItems != 0 || st.LivePointers != 0 {
		t.Fatalf("%s: post-drain Stats not empty: %+v", where, st)
	}
	as := p.Arena().Stats()
	if as.LiveItems != 0 || as.LiveBytes != 0 {
		t.Fatalf("%s: post-drain Arena not empty: LiveItems=%d LiveBytes=%d", where, as.LiveItems, as.LiveBytes)
	}

	p.tracker.mu.Lock()
	gPtrs := len(p.tracker.groupPtrs)
	pGroups := len(p.tracker.ptrGroups)
	sPtrs := len(p.tracker.scopePtrs)
	dCold := len(p.tracker.dirtyColdCancelQIDs)
	remItems := len(p.tracker.removedItems)
	fifoPtrs := len(p.tracker.fifoPointers)
	p.tracker.mu.Unlock()
	seenEntries, _ := p.seen.Snapshot()
	runsSnap := p.runs.Snapshot()

	if gPtrs != 0 || pGroups != 0 || sPtrs != 0 || dCold != 0 || remItems != 0 || fifoPtrs != 0 ||
		p.itemPtrHint.Len() != 0 || p.inProg.Len() != 0 || p.runs.PendingFinalizeCount() != 0 ||
		len(runsSnap) != 0 || len(seenEntries) != 0 || p.ParkedPointerCount() != 0 {
		t.Fatalf("%s: post-drain in-memory maps leaked: groupPtrs=%d ptrGroups=%d scopePtrs=%d dirtyCold=%d removedItems=%d fifoPtrs=%d itemPtrHint=%d inProg=%d pendingFin=%d runs=%d seen=%d parked=%d",
			where, gPtrs, pGroups, sPtrs, dCold, remItems, fifoPtrs, p.itemPtrHint.Len(), p.inProg.Len(), p.runs.PendingFinalizeCount(), len(runsSnap), len(seenEntries), p.ParkedPointerCount())
	}
	p.commitMu.Lock()
	parkedLeaked := p.parked.Len() != 0 || p.parked.byPtr != nil || p.parked.heap != nil || p.earliestParkWakeMS.Load() != math.MaxInt64
	p.commitMu.Unlock()
	if parkedLeaked {
		t.Fatalf("%s: post-drain parkedIndex did not release backing memory", where)
	}

	ds := cstore.DiskStats()
	segs := clog.ListSegments()
	if ds.SealedSegments != 0 || ds.ActiveSegments != 0 || ds.GarbageBytes != 0 || ds.TotalSegmentBytes != 0 || len(segs) != 0 {
		t.Fatalf("%s: post-drain coldlog did not return to baseline: disk=%+v segs=%d", where, ds, len(segs))
	}
}

func sfuzz2RunMaintenanceDrainGC(t *testing.T, ctx context.Context, clk *sim.SimClock, p *Partition, cstore *coldstore.Store, where string) {
	t.Helper()
	if _, err := p.Checkpoint(ctx); err != nil {
		t.Fatalf("%s: Checkpoint #1: %v", where, err)
	}
	if err := cstore.FlushAndSeal(ctx); err != nil {
		t.Fatalf("%s: FlushAndSeal: %v", where, err)
	}
	for tick := 0; tick < 16; tick++ {
		clk.Advance(10 * time.Second)
		if _, err := cstore.RunMaintenanceGC(ctx, coldstore.MaintenanceGCConfig{
			RelocateLiveRatio:   0.99,
			MaxRelocateSegments: 16,
			SealIdleAge:         time.Second,
		}); err != nil {
			t.Fatalf("%s: RunMaintenanceGC tick %d: %v", where, tick, err)
		}
		ds := cstore.DiskStats()
		if ds.SealedSegments == 0 && ds.ActiveSegments == 0 && ds.GarbageBytes == 0 {
			break
		}
	}
	if _, err := p.Checkpoint(ctx); err != nil {
		t.Fatalf("%s: Checkpoint #2: %v", where, err)
	}
	if _, err := cstore.RunMaintenanceGC(ctx, coldstore.MaintenanceGCConfig{
		RelocateLiveRatio:   0.99,
		MaxRelocateSegments: 16,
		SealIdleAge:         time.Second,
	}); err != nil {
		t.Fatalf("%s: final RunMaintenanceGC: %v", where, err)
	}
	if _, err := p.Checkpoint(ctx); err != nil {
		t.Fatalf("%s: final Checkpoint: %v", where, err)
	}
}

// =============================================================================
// Suite 1: 2-Replica Primary + Follower Asymmetric-Tier + Failover + Crash Parity
// =============================================================================

type sfuzz2ReplicaNode struct {
	name             string
	fs               *sim.SimFS
	fsSpy            *followerFSSpy
	ioPool           *sys.IOPool
	readPool         *coldlog.ReadBufferPool
	memPool          *pebblepool.MemPool
	memPart          *pebblepool.MemPartitionHandle
	rawIdx           coldstore.IndexBackend
	idxSpy           *followerIdxSpy
	clog             *coldlog.Store
	cstore           *coldstore.Store
	sink             *recordingSink
	part             *Partition
	arenaMaxBytes    int64
	hotHeadMaxItems  int
	directColdLeadMS int64
}

func newSFuzz2ReplicaNode(
	t *testing.T,
	ctx context.Context,
	name string,
	seed int64,
	clk *sim.SimClock,
	partID partition.PartitionID,
	epoch partition.OwnershipEpoch,
	role Role,
	arenaMaxBytes int64,
	hotHeadMax int,
	directLeadMS int64,
	onEnv func(partition.MutationEnvelope) error,
) *sfuzz2ReplicaNode {
	t.Helper()
	fs := sim.NewSimFS(sim.NewRand(uint64(seed)*7919 + 29))
	fs.SetRequireAlignedIO(coldlog.PageSize)
	ioPool := sys.NewIOPool(0, true)
	rp, err := coldlog.NewReadBufferPool(coldlog.ReadBufferPoolConfig{
		MaxNodeBytes:   8 << 20,
		MaxTenantBytes: 4 << 20,
	})
	if err != nil {
		t.Fatalf("%s: NewReadBufferPool: %v", name, err)
	}
	mp, err := pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, clk)
	if err != nil {
		t.Fatalf("%s: NewMemPool: %v", name, err)
	}
	mh, err := mp.CreatePartition(ctx, 1, partID, uint64(epoch))
	if err != nil {
		t.Fatalf("%s: CreatePartition: %v", name, err)
	}
	if err := mh.Close(); err != nil {
		t.Fatalf("%s: initial handle close: %v", name, err)
	}
	if err := mp.DBForGroup(1).FlushContext(ctx); err != nil {
		t.Fatalf("%s: initial FlushContext: %v", name, err)
	}

	n := &sfuzz2ReplicaNode{
		name:             name,
		fs:               fs,
		ioPool:           ioPool,
		readPool:         rp,
		memPool:          mp,
		arenaMaxBytes:    arenaMaxBytes,
		hotHeadMaxItems:  hotHeadMax,
		directColdLeadMS: directLeadMS,
	}
	if err := n.open(ctx, clk, partID, epoch, role, arenaMaxBytes, onEnv); err != nil {
		t.Fatalf("%s: initial open: %v", name, err)
	}
	return n
}

func (n *sfuzz2ReplicaNode) open(
	ctx context.Context,
	clk *sim.SimClock,
	partID partition.PartitionID,
	epoch partition.OwnershipEpoch,
	role Role,
	arenaMaxBytes int64,
	onEnv func(partition.MutationEnvelope) error,
) error {
	fsSpy := &followerFSSpy{inner: n.fs}
	clog, err := coldlog.Open(coldlog.Config{
		FS:                 fsSpy,
		Clock:              clk,
		IOPool:             n.ioPool,
		ReadPool:           n.readPool,
		PartitionID:        uint32(partID),
		Epoch:              uint64(epoch),
		SegmentTargetBytes: 32 << 10,
		FlushThreshold:     8 << 10,
		RecoveryWorkers:    1,
	})
	if err != nil {
		return fmt.Errorf("coldlog.Open: %w", err)
	}
	mh, err := n.memPool.OpenPartition(1, partID)
	if err != nil {
		_ = clog.Close()
		return fmt.Errorf("OpenPartition: %w", err)
	}
	rawIdx := coldstore.NewMemBackend(mh)
	idxSpy := &followerIdxSpy{inner: rawIdx}
	cstore, err := coldstore.Open(coldstore.Config{
		SingleCut:        true,
		ColdLog:          clog,
		Index:            idxSpy,
		Clock:            clk,
		DirectColdLeadMS: n.directColdLeadMS,
	})
	if err != nil {
		_ = clog.Close()
		_ = mh.Close()
		return fmt.Errorf("coldstore.Open: %w", err)
	}
	sink := &recordingSink{}
	p, err := Open(ctx, Config{
		PartitionID:             partID,
		OwnershipEpoch:          epoch,
		Role:                    role,
		ColdStore:               cstore,
		Index:                   idxSpy,
		FS:                      fsSpy,
		Clock:                   clk,
		ReadySink:               sink,
		ArenaMaxBytes:           arenaMaxBytes,
		HotHeadMaxItems:         n.hotHeadMaxItems,
		DirectColdLeadMS:        n.directColdLeadMS,
		DefaultLeaseTTLMS:       4_000,
		DefaultProvisionalTTLMS: 1_500,
		OnEnvelope:              onEnv,
	})
	if err != nil {
		_ = cstore.Close()
		_ = clog.Close()
		_ = mh.Close()
		return fmt.Errorf("Partition.Open: %w", err)
	}
	n.fsSpy = fsSpy
	n.clog = clog
	n.memPart = mh
	n.rawIdx = rawIdx
	n.idxSpy = idxSpy
	n.cstore = cstore
	n.sink = sink
	n.part = p
	return nil
}

func (n *sfuzz2ReplicaNode) shut() {
	if n.part != nil {
		_ = n.part.Close()
		n.part = nil
	}
	if n.cstore != nil {
		_ = n.cstore.Close()
		n.cstore = nil
	}
	if n.clog != nil {
		_ = n.clog.Close()
		n.clog = nil
	}
	if n.memPart != nil {
		_ = n.memPart.Close()
		n.memPart = nil
	}
}

func (n *sfuzz2ReplicaNode) closeAll() {
	n.shut()
	if n.memPool != nil {
		_ = n.memPool.Close()
		n.memPool = nil
	}
	if n.ioPool != nil {
		n.ioPool.Close()
		n.ioPool = nil
	}
	if n.readPool != nil {
		n.readPool.Close()
		n.readPool = nil
	}
}

func sfuzz2IsLeaseReplayEnv(env partition.MutationEnvelope) bool {
	ops, err := DecodeEnvelopeOps(env)
	if err != nil || len(ops) == 0 {
		return false
	}
	for _, o := range ops {
		switch o.Kind {
		case OpClaim, OpConfirmLease, OpExtendLease:
		default:
			return false
		}
	}
	return true
}

// TestQueueFuzz_PrimaryFollowerAsymmetricParityAndFailover runs a
// multi-seed stateful crash/failover/parity fuzzer driving Primary and
// Follower with intentionally mismatched hot/cold tiers, periodic role
// failovers, and un-flushed PowerLossDropAll / PowerLossReorderSubset crashes
// + WAL replays, asserting:
//   - Option C CompareLogicalState(pri, flw) == nil (IncludePayloads: true CRCs
//     and incremental == full recompute enumerable digest),
//   - Option A DigestMismatches == 0 (with DigestChecks > 0),
//   - Zero follower cold payload reads & zero follower exact-index probes on
//     WAL apply and recovery replay,
//   - Per-step raw 4-family Pebble bijection (0x78 <-> 0x7B <-> 0x79 <-> 0x7A),
//   - Full post-drain resource return on BOTH replicas.
func TestQueueFuzz_PrimaryFollowerAsymmetricParityAndFailover(t *testing.T) {
	seeds := sfuzz2EnvInt("QV2_SFUZZ2_SEEDS", 8)
	steps := sfuzz2EnvInt("QV2_SFUZZ2_STEPS", 75)
	if lockrank.Enabled {
		seeds = sfuzz2EnvInt("QV2_SFUZZ2_SEEDS", 4)
		steps = sfuzz2EnvInt("QV2_SFUZZ2_STEPS", 40)
	}
	trace := sfuzz2TraceEnabled()

	modes := []struct {
		name string
		mode sim.PowerLossMode
	}{
		{"dropall", sim.PowerLossDropAll},
		{"reorder", sim.PowerLossReorderSubset},
	}

	for s := 0; s < seeds; s++ {
		seed := int64(2001 + s)
		m := modes[s%len(modes)]
		t.Run(fmt.Sprintf("seed_%02d_%s", seed, m.name), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			rng := rand.New(rand.NewSource(seed*2654435761 + 11))
			clk := sim.NewSimClock(time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC))

			const partID partition.PartitionID = 141
			const epoch partition.OwnershipEpoch = 1

			var (
				walLog   []partition.MutationEnvelope
				pri, flw *sfuzz2ReplicaNode
			)

			assertFollowerZeroHydration := func(f *sfuzz2ReplicaNode, env partition.MutationEnvelope, where string) {
				t.Helper()
				if f.part.FollowerColdPayloadReads() != 0 || f.part.FollowerExactIndexProbes() != 0 ||
					f.fsSpy.segPreads.Load() != 0 || f.idxSpy.exactProbes.Load() != 0 || f.idxSpy.leaseOrderProbes.Load() != 0 {
					ops, _ := DecodeEnvelopeOps(env)
					var kinds []OpKind
					for _, o := range ops {
						kinds = append(kinds, o.Kind)
					}
					t.Fatalf("seed=%d %s: follower %s hydrated at seq=%d kinds=%v: partReads=%d partProbes=%d fsPreads=%d exactProbes=%d leaseOrderProbes=%d",
						seed, where, f.name, env.FirstSeq, kinds,
						f.part.FollowerColdPayloadReads(), f.part.FollowerExactIndexProbes(),
						f.fsSpy.segPreads.Load(), f.idxSpy.exactProbes.Load(), f.idxSpy.leaseOrderProbes.Load())
				}
			}

			applyToFollower := func(f *sfuzz2ReplicaNode, env partition.MutationEnvelope, recovery bool, where string) {
				t.Helper()
				leaseOp := sfuzz2IsLeaseReplayEnv(env)
				f.fsSpy.trackFollower.Store(true)
				f.idxSpy.trackFollower.Store(true)
				if leaseOp {
					f.idxSpy.trackLeaseOp.Store(true)
				}
				var err error
				if recovery {
					err = f.part.ApplyEnvelopeForRecovery(ctx, env)
				} else {
					err = f.part.ApplyEnvelope(ctx, env)
				}
				if leaseOp {
					f.idxSpy.trackLeaseOp.Store(false)
				}
				f.idxSpy.trackFollower.Store(false)
				f.fsSpy.trackFollower.Store(false)
				if err != nil {
					t.Fatalf("seed=%d %s: follower %s apply(recovery=%v seq=%d): %v",
						seed, where, f.name, recovery, env.FirstSeq, err)
				}
				assertFollowerZeroHydration(f, env, where)
			}

			onPrimaryEnv := func(env partition.MutationEnvelope) error {
				cp := env
				cp.Payload = bytes.Clone(env.Payload)
				walLog = append(walLog, cp)
				if flw != nil && flw.part != nil {
					applyToFollower(flw, cp, false, "live-apply")
				}
				return nil
			}

			// Deliberately asymmetric hot/cold tiers:
			//   Node A: larger Arena (32 KiB), HotHeadMaxItems=10, DirectColdLeadMS=60s
			//   Node B: tight Arena (8 KiB), HotHeadMaxItems=2, DirectColdLeadMS=10s
			nodeA := newSFuzz2ReplicaNode(t, ctx, "nodeA", seed, clk, partID, epoch, RolePrimary, 32<<10, 10, 60_000, onPrimaryEnv)
			nodeB := newSFuzz2ReplicaNode(t, ctx, "nodeB", seed+5000, clk, partID, epoch, RoleFollower, 8<<10, 2, 10_000, nil)
			t.Cleanup(func() {
				nodeA.closeAll()
				nodeB.closeAll()
			})
			pri, flw = nodeA, nodeB

			// 4 normal pointers across 2 L4 scopes + 1 FIFO pointer + 2 finalize pointers.
			ptrs := []queue.PointerKey{
				makePtr(1, 10, 1),
				makePtr(1, 10, 2),
				makePtr(1, 20, 3),
				makePtr(1, 20, 4),
			}
			fifoPtr := ptrs[1]
			finPtrs := []queue.PointerKey{
				queue.FinalizePointer(ptrs[0].Scope),
				queue.FinalizePointer(ptrs[2].Scope),
			}
			allPtrs := append(append([]queue.PointerKey(nil), ptrs...), finPtrs...)

			now0 := clk.NowMS()
			groups := [][16]byte{
				makeGroupID(now0-4_000, 1),
				makeGroupID(now0-1_000, 2),
				makeGroupID(now0, 3),
			}
			var singKeys []struct{ l4, key [16]byte }
			for i := 0; i < 4; i++ {
				var sk [16]byte
				binary.BigEndian.PutUint64(sk[0:8], uint64(seed))
				binary.BigEndian.PutUint64(sk[8:16], uint64(i+1))
				l4 := ptrs[0].Scope.L4
				if i >= 2 {
					l4 = ptrs[2].Scope.L4
				}
				singKeys = append(singKeys, struct{ l4, key [16]byte }{l4: l4, key: sk})
			}

			type trackedLease struct {
				ptr   queue.PointerKey
				key   queue.ItemKey
				gid   [16]byte
				token queue.LogicalLeaseToken
				prov  bool
			}
			var (
				itemSeq      uint64
				pauseVer     uint64
				prioVer      uint64
				enqReqs      []queue.EnqueueReq
				leases       []trackedLease
				failoverCnt  int
				crashCnt     int
				digestEmits  int
				activePaused = make(map[[16]byte]bool)
			)

			makePay := func(tag string) []byte {
				sz := 512 + rng.Intn(1800)
				buf := make([]byte, sz)
				fill := byte('A' + rng.Intn(26))
				for i := range buf {
					buf[i] = fill ^ byte(i&0x1f)
				}
				copy(buf, tag)
				return buf
			}

			checkParity := func(where string, fullPayloads bool) {
				t.Helper()
				sfuzz2AssertRawStorageAndMeta(t, ctx, pri.rawIdx, pri.part, pri.cstore, allPtrs, fuzzPhaseSteady, false, false, where+"/pri-raw")
				sfuzz2AssertRawStorageAndMeta(t, ctx, flw.rawIdx, flw.part, flw.cstore, allPtrs, fuzzPhaseSteady, false, false, where+"/flw-raw")

				if pri.part.DigestMismatches() != 0 || flw.part.DigestMismatches() != 0 {
					t.Fatalf("seed=%d %s: Option A DigestMismatches non-zero: pri=%d flw=%d",
						seed, where, pri.part.DigestMismatches(), flw.part.DigestMismatches())
				}

				// Option C SnapshotLogicalState also verifies incremental == full recompute digest!
				pSnap, err := pri.part.SnapshotLogicalState(ctx, LogicalSnapshotOpts{IncludePayloads: fullPayloads})
				if err != nil {
					t.Fatalf("seed=%d %s: pri SnapshotLogicalState: %v", seed, where, err)
				}
				fSnap, err := flw.part.SnapshotLogicalState(ctx, LogicalSnapshotOpts{IncludePayloads: fullPayloads})
				if err != nil {
					t.Fatalf("seed=%d %s: flw SnapshotLogicalState: %v", seed, where, err)
				}
				if diffs := CompareLogicalState(pSnap, fSnap); diffs != nil {
					t.Fatalf("seed=%d %s: Option C CompareLogicalState mismatch (%d diffs):\n  %v",
						seed, where, len(diffs), diffs[:min(len(diffs), 10)])
				}
				if pSnap.Digest() != fSnap.Digest() {
					t.Fatalf("seed=%d %s: Option C full Digest mismatch: pri=%x flw=%x", seed, where, pSnap.Digest(), fSnap.Digest())
				}
			}

			replayToNode := func(n *sfuzz2ReplicaNode, asFollower bool, where string) {
				t.Helper()
				startSeq := n.part.AppliedSeq() + 1
				if rng.Intn(2) == 0 && startSeq > 3 {
					// Occasionally replay a few already-applied seqs to test idempotence.
					startSeq -= 2
				}
				for _, env := range walLog {
					if env.FirstSeq < startSeq {
						continue
					}
					if asFollower {
						applyToFollower(n, env, true, where)
					} else {
						if err := n.part.ApplyEnvelopeForRecovery(ctx, env); err != nil {
							t.Fatalf("seed=%d %s: %s recovery replay seq=%d: %v", seed, where, n.name, env.FirstSeq, err)
						}
					}
				}
			}

			crashAndRecoverNode := func(n *sfuzz2ReplicaNode, role Role, lowMem bool, midCut bool, where string) {
				t.Helper()
				if midCut {
					hookFired := false
					n.part.beforeCommitCutHook = func() error {
						hookFired = true
						return errFuzzBeforeCommitCut
					}
					_, err := n.part.Checkpoint(ctx)
					n.part.beforeCommitCutHook = nil
					if hookFired && !errors.Is(err, errFuzzBeforeCommitCut) {
						t.Fatalf("seed=%d %s: %s expected errFuzzBeforeCommitCut, got %v", seed, where, n.name, err)
					}
				}
				n.shut()
				n.fs.Crash(m.mode)
				if err := n.memPool.DBForGroup(1).Crash(); err != nil {
					t.Fatalf("seed=%d %s: %s MemDB.Crash: %v", seed, where, n.name, err)
				}
				arenaMax := n.arenaMaxBytes
				if lowMem {
					arenaMax = 1
				}
				var onEnv func(partition.MutationEnvelope) error
				if role == RolePrimary {
					onEnv = onPrimaryEnv
				}
				if err := n.open(ctx, clk, partID, epoch, role, arenaMax, onEnv); err != nil {
					t.Fatalf("seed=%d %s: %s reopen(role=%d lowMem=%v): %v", seed, where, n.name, role, lowMem, err)
				}
				sfuzz2AssertRawStorageAndMeta(t, ctx, n.rawIdx, n.part, n.cstore, allPtrs, fuzzPhasePostReopenBeforeReplay, false, false, where+"/post-reopen")
				replayToNode(n, role == RoleFollower, where+"/replay")
			}

			for step := 1; step <= steps; step++ {
				now := clk.NowMS()
				op := rng.Intn(100)
				if trace {
					t.Logf("[seed=%d step=%d] pri=%s flw=%s applied=%d/%d op=%d",
						seed, step, pri.name, flw.name, pri.part.AppliedSeq(), flw.part.AppliedSeq(), op)
				}

				switch {
				case op < 24: // Enqueue (hot, direct-cold, FIFO, Singleton, FinalizeOnEmpty)
					itemSeq++
					ptr := ptrs[rng.Intn(len(ptrs))]
					gid := groups[rng.Intn(len(groups))]
					freshGroup := false
					if rng.Intn(4) == 0 && len(groups) < 12 {
						gid = makeGroupID(now, 100+itemSeq)
						groups = append(groups, gid)
						freshGroup = true
					}
					atMS := now + int64(rng.Intn(3_000))
					switch rng.Intn(3) {
					case 1:
						// Hits Follower's 10s DirectColdLeadMS while staying hot on Primary's 60s!
						atMS = now + 20_000 + int64(rng.Intn(10_000))
					case 2:
						// Direct-cold on BOTH replicas (>60s).
						atMS = now + 90_000 + int64(rng.Intn(30_000))
					}
					req := queue.EnqueueReq{
						Pointer:    ptr,
						ItemID:     fmt.Appendf(nil, "pf-%d-%05d", seed, itemSeq),
						GroupID:    gid,
						AtMS:       atMS,
						Payload:    makePay(fmt.Sprintf("pf:%d:", itemSeq)),
						Sequential: ptr == fifoPtr && rng.Intn(2) == 0,
					}
					if freshGroup && rng.Intn(3) == 0 {
						req.FinalizeOnEmpty = true
						if rng.Intn(2) == 0 {
							sk := singKeys[rng.Intn(2)]
							if ptr.Scope.L4 == ptrs[2].Scope.L4 {
								sk = singKeys[2+rng.Intn(2)]
							}
							req.HasSingletonKey = true
							req.TrackSingleton = true
							req.SingletonKeyHash = sk.key
						}
					}
					if _, err := pri.part.Enqueue(ctx, req); err == nil {
						enqReqs = append(enqReqs, req)
					} else if !errors.Is(err, queue.ErrDuplicateItem) && !errors.Is(err, queue.ErrSingletonExists) &&
						!errors.Is(err, queue.ErrIdempotentDuplicate) && !errors.Is(err, queue.ErrCanceled) {
						t.Fatalf("seed=%d step=%d Enqueue: %v", seed, step, err)
					}

				case op < 30: // EnqueueBatch or commit-timeout duplicate Enqueue retry
					if rng.Intn(3) == 0 && len(enqReqs) > 0 {
						orig := enqReqs[rng.Intn(len(enqReqs))]
						_, _ = pri.part.Enqueue(ctx, orig)
						if len(walLog) > 0 {
							replayEnv := walLog[rng.Intn(len(walLog))]
							if err := pri.part.ApplyEnvelope(ctx, replayEnv); err != nil {
								t.Fatalf("seed=%d step=%d pri idempotent replay seq=%d: %v", seed, step, replayEnv.FirstSeq, err)
							}
							applyToFollower(flw, replayEnv, false, "dup-replay")
						}
						break
					}
					nBatch := 2 + rng.Intn(2)
					reqs := make([]queue.EnqueueReq, 0, nBatch)
					for i := 0; i < nBatch; i++ {
						itemSeq++
						ptr := ptrs[rng.Intn(len(ptrs))]
						gid := groups[rng.Intn(len(groups))]
						atMS := now + int64(rng.Intn(2_000))
						if i%2 == 1 {
							atMS = now + 25_000 + int64(rng.Intn(60_000))
						}
						reqs = append(reqs, queue.EnqueueReq{
							Pointer: ptr,
							ItemID:  fmt.Appendf(nil, "pfb-%d-%05d", seed, itemSeq),
							GroupID: gid,
							AtMS:    atMS,
							Payload: makePay(fmt.Sprintf("pfb:%d:", itemSeq)),
						})
					}
					if _, err := pri.part.EnqueueBatch(ctx, reqs); err == nil {
						enqReqs = append(enqReqs, reqs...)
					} else if !errors.Is(err, queue.ErrDuplicateItem) && !errors.Is(err, queue.ErrSingletonExists) &&
						!errors.Is(err, queue.ErrIdempotentDuplicate) {
						t.Fatalf("seed=%d step=%d EnqueueBatch: %v", seed, step, err)
					}

				case op < 42: // ClaimBatch (including FIFO and finalize pointers)
					ptr := allPtrs[rng.Intn(len(allPtrs))]
					prov := !queue.IsFinalizePointer(ptr) && rng.Intn(4) == 0
					cl, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{
						Pointer:     ptr,
						MaxItems:    1 + rng.Intn(3),
						LookaheadMS: []int64{0, 5_000, 120_000}[rng.Intn(3)],
						LeaseTTLMS:  4_000,
						Provisional: prov,
						ClientID:    "w1",
					})
					if err != nil {
						t.Fatalf("seed=%d step=%d ClaimBatch: %v", seed, step, err)
					}
					if ptr == fifoPtr && pri.part.tracker.isFIFO(fifoPtr) && len(cl.Items) > 1 {
						t.Fatalf("seed=%d step=%d FIFO pointer returned %d items (>1)!", seed, step, len(cl.Items))
					}
					for _, it := range cl.Items {
						leases = append(leases, trackedLease{
							ptr:   it.Pointer,
							key:   it.ItemKey,
							gid:   it.GroupID,
							token: it.Token,
							prov:  it.Provisional,
						})
					}

				case op < 49 && len(leases) > 0: // ConfirmLease or ExtendLease
					idx := rng.Intn(len(leases))
					l := leases[idx]
					if l.prov {
						resp, err := pri.part.ConfirmLease(ctx, ConfirmLeaseReq{
							ItemKey: l.key, Token: l.token, LeaseTTLMS: 4_000, ClientID: "w1",
						})
						if err == nil {
							leases[idx].prov = false
							leases[idx].token = resp.Token
						} else {
							leases = slices.Delete(leases, idx, idx+1)
						}
					} else {
						if err := pri.part.ExtendLease(ctx, ExtendLeaseReq{
							ItemKey: l.key, Token: l.token, NewLeaseTTLMS: 5_000, ClientID: "w1",
						}); err != nil {
							leases = slices.Delete(leases, idx, idx+1)
						}
					}

				case op < 58 && len(leases) > 0: // AckLease / AckLeaseBatch / CommitLease (with optional IdempotencyTTLMS)
					idx := rng.Intn(len(leases))
					l := leases[idx]
					if !l.prov {
						ttl := int64(0)
						if rng.Intn(3) == 0 {
							ttl = 8_000
						}
						switch rng.Intn(3) {
						case 0:
							_ = pri.part.AckLease(ctx, AckLeaseReq{
								ItemKey: l.key, Token: l.token, ClientID: "w1", IdempotencyTTLMS: ttl,
							})
						case 1:
							_, _ = pri.part.AckLeaseBatch(ctx, queue.AckLeaseBatchReq{
								Items: []queue.AckLeaseReq{{
									ItemIDHash:       l.key,
									LeaseToken:       l.token.Token,
									LogicalToken:     l.token,
									ClientID:         "w1",
									IdempotencyTTLMS: ttl,
								}},
							})
						case 2:
							itemSeq++
							nextReq := queue.EnqueueReq{
								Pointer: ptrs[rng.Intn(len(ptrs))],
								ItemID:  fmt.Appendf(nil, "pfcl-%d-%05d", seed, itemSeq),
								GroupID: l.gid,
								AtMS:    now + int64(rng.Intn(30_000)),
								Payload: makePay(fmt.Sprintf("cl:%d:", itemSeq)),
							}
							if _, err := pri.part.CommitLease(ctx, CommitLeaseReq{
								Ack:  AckLeaseReq{ItemKey: l.key, Token: l.token, ClientID: "w1", IdempotencyTTLMS: ttl},
								Next: []queue.EnqueueReq{nextReq},
							}); err == nil {
								enqReqs = append(enqReqs, nextReq)
							}
						}
						leases = slices.Delete(leases, idx, idx+1)
					}

				case op < 65 && len(leases) > 0: // Requeue or UnclaimAndPark
					idx := rng.Intn(len(leases))
					l := leases[idx]
					if !l.prov {
						if rng.Intn(2) == 0 {
							req := RequeueReq{
								ItemKey:        l.key,
								Token:          l.token,
								NewAtMS:        now + int64(rng.Intn(90_000)),
								ReplacePayload: rng.Intn(2) == 0,
								ClientID:       "w1",
							}
							if req.ReplacePayload {
								req.Payload = makePay(fmt.Sprintf("rq:%d:", step))
							}
							_ = pri.part.Requeue(ctx, req)
						} else {
							_ = pri.part.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
								Pointer:   l.ptr,
								Items:     []queue.AckLeaseReq{{ItemIDHash: l.key, LeaseToken: l.token.Token, LogicalToken: l.token, ClientID: "w1"}},
								ParkTTLMS: 2_000,
								ClientID:  "w1",
							})
						}
						leases = slices.Delete(leases, idx, idx+1)
					}

				case op < 73: // Cancels & MutateItemByID
					switch rng.Intn(5) {
					case 0:
						if len(enqReqs) > 0 {
							req := enqReqs[rng.Intn(len(enqReqs))]
							_ = pri.part.CancelItem(ctx, queue.CancelItemReq{
								Pointer:    req.Pointer,
								ItemIDHash: queue.HashItemID(req.ItemID),
								GroupID:    req.GroupID,
							})
						}
					case 1:
						_ = pri.part.CancelGroup(ctx, queue.CancelGroupReq{
							GroupID: groups[rng.Intn(len(groups))],
						})
					case 2:
						_ = pri.part.CancelPointer(ctx, ptrs[rng.Intn(len(ptrs))])
					case 3:
						scopeL4 := ptrs[rng.Intn(len(ptrs))].Scope.L4
						startMS, endMS := int64(0), int64(math.MaxInt64)
						if rng.Intn(2) == 0 {
							startMS = now - 5_000
							endMS = now + 500
						}
						_ = pri.part.BulkCancel(ctx, queue.BulkCancelReq{
							GroupScope: scopeL4, StartMS: startMS, EndMS: endMS,
						})
					case 4:
						if len(enqReqs) > 0 {
							req := enqReqs[rng.Intn(len(enqReqs))]
							_ = pri.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
								ItemIDHash:   queue.HashItemID(req.ItemID),
								Pointer:      &req.Pointer,
								UnleasedOnly: true,
								HasAtMS:      true,
								NewAtMS:      now + int64(rng.Intn(80_000)),
							})
						}
					}

				case op < 80: // PauseScope / UnpauseScope / ParkBucket / WakeGroup / UnparkExpired / SetScopePriority / ReleaseSingleton
					switch rng.Intn(6) {
					case 0:
						l4 := ptrs[rng.Intn(len(ptrs))].Scope.L4
						pauseVer++
						if activePaused[l4] {
							_ = pri.part.UnpauseScope(ctx, queue.PauseScopeReq{Level: queue.ScopeLevelL4, ScopeID: l4, Version: pauseVer})
							activePaused[l4] = false
						} else {
							_ = pri.part.PauseScope(ctx, queue.PauseScopeReq{Level: queue.ScopeLevelL4, ScopeID: l4, Version: pauseVer})
							activePaused[l4] = true
						}
					case 1:
						ptr := ptrs[rng.Intn(len(ptrs))]
						ttl := int64(500 + rng.Intn(3_000))
						_ = pri.part.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptr, TTLMS: ttl})
					case 2:
						ptr := ptrs[rng.Intn(len(ptrs))]
						if rng.Intn(2) == 0 {
							_ = pri.part.WakeGroup(ctx, queue.WakeGroupReq{Pointer: &ptr})
						} else {
							_ = pri.part.WakeGroup(ctx, queue.WakeGroupReq{GroupScope: ptr.Scope.L4})
						}
					case 3:
						prioVer++
						_ = pri.part.SetScopePriority(ctx, queue.SetScopePriorityReq{
							Level: queue.ScopeLevelL4, ScopeID: ptrs[rng.Intn(len(ptrs))].Scope.L4,
							Priority: uint16(1 + rng.Intn(100)), Version: prioVer,
						})
					case 4:
						sk := singKeys[rng.Intn(len(singKeys))]
						_, _, _ = pri.part.ReleaseSingleton(ctx, queue.ReleaseSingletonReq{ScopeL4: sk.l4, KeyHash: sk.key})
					case 5:
						_, _, _ = pri.part.UnparkExpiredLimit(ctx, clk.NowMS(), 64)
					}

				case op < 85: // Scavenge + UnparkExpired + clock advance
					clk.Advance(time.Duration(1_500+rng.Intn(3_500)) * time.Millisecond)
					if _, err := pri.part.Scavenge(ctx, queue.ScavengeReq{MaxItems: 64}); err != nil {
						t.Fatalf("seed=%d step=%d Scavenge: %v", seed, step, err)
					}
					if _, _, err := pri.part.UnparkExpiredLimit(ctx, clk.NowMS(), 64); err != nil {
						t.Fatalf("seed=%d step=%d UnparkExpiredLimit: %v", seed, step, err)
					}

				case op < 90: // Asymmetric TryReclaimBytes + asymmetric Checkpoint/GC + EmitReplicaDigest!
					switch rng.Intn(4) {
					case 0:
						flw.part.TryReclaimBytes(8 << 10)
					case 1:
						pri.part.TryReclaimBytes(8 << 10)
					case 2:
						// Checkpoint + GC on one replica only!
						target := flw
						if rng.Intn(2) == 0 {
							target = pri
						}
						if _, err := target.part.Checkpoint(ctx); err != nil {
							t.Fatalf("seed=%d step=%d asymmetric Checkpoint(%s): %v", seed, step, target.name, err)
						}
						if err := target.cstore.FlushAndSeal(ctx); err != nil {
							t.Fatalf("seed=%d step=%d FlushAndSeal(%s): %v", seed, step, target.name, err)
						}
						if _, err := target.cstore.RunMaintenanceGC(ctx, coldstore.MaintenanceGCConfig{
							RelocateLiveRatio:   0.99,
							MaxRelocateSegments: 8,
							SealIdleAge:         time.Second,
						}); err != nil {
							t.Fatalf("seed=%d step=%d RunMaintenanceGC(%s): %v", seed, step, target.name, err)
						}
					case 3:
						if err := pri.part.EmitReplicaDigest(ctx); err != nil {
							t.Fatalf("seed=%d step=%d EmitReplicaDigest: %v", seed, step, err)
						}
						digestEmits++
					}

				case op < 95: // Role Failover! Swap Primary <-> Follower cleanly.
					failoverCnt++
					pri.part.cfg.OnEnvelope = nil
					pri.part.SetRole(RoleFollower)
					flw.part.SetRole(RolePrimary)
					pri, flw = flw, pri
					pri.part.cfg.OnEnvelope = onPrimaryEnv
					// Drop volatile provisionals from our tracker on role change.
					leases = slices.DeleteFunc(leases, func(l trackedLease) bool { return l.prov })
					if err := pri.part.EmitReplicaDigest(ctx); err != nil {
						t.Fatalf("seed=%d step=%d post-failover EmitReplicaDigest: %v", seed, step, err)
					}
					digestEmits++
					checkParity(fmt.Sprintf("step%d-failover-%d", step, failoverCnt), true)

				default: // Crash + Reopen Primary, Follower, or BOTH!
					crashCnt++
					lowMem := rng.Intn(3) == 0
					midCut := rng.Intn(2) == 0
					switch rng.Intn(3) {
					case 0: // Crash Primary only
						leases = slices.DeleteFunc(leases, func(l trackedLease) bool { return l.prov })
						crashAndRecoverNode(pri, RolePrimary, lowMem, midCut, fmt.Sprintf("step%d-crash-pri", step))
					case 1: // Crash Follower only
						crashAndRecoverNode(flw, RoleFollower, lowMem, midCut, fmt.Sprintf("step%d-crash-flw", step))
					case 2: // Crash BOTH simultaneously
						leases = slices.DeleteFunc(leases, func(l trackedLease) bool { return l.prov })
						crashAndRecoverNode(pri, RolePrimary, lowMem, midCut, fmt.Sprintf("step%d-crash-both-pri", step))
						crashAndRecoverNode(flw, RoleFollower, !lowMem, midCut, fmt.Sprintf("step%d-crash-both-flw", step))
					}
					if err := pri.part.EmitReplicaDigest(ctx); err != nil {
						t.Fatalf("seed=%d step=%d post-crash EmitReplicaDigest: %v", seed, step, err)
					}
					digestEmits++
					checkParity(fmt.Sprintf("step%d-crash-%d", step, crashCnt), true)
				}

				// Every step: raw 4-family Pebble bijection on BOTH replicas + periodic full Option C parity.
				if step%5 == 0 {
					if err := pri.part.EmitReplicaDigest(ctx); err != nil {
						t.Fatalf("seed=%d step=%d periodic EmitReplicaDigest: %v", seed, step, err)
					}
					digestEmits++
					checkParity(fmt.Sprintf("step%d-periodic", step), true)
				} else {
					sfuzz2AssertRawStorageAndMeta(t, ctx, pri.rawIdx, pri.part, pri.cstore, allPtrs, fuzzPhaseSteady, false, false, fmt.Sprintf("step%d/pri", step))
					sfuzz2AssertRawStorageAndMeta(t, ctx, flw.rawIdx, flw.part, flw.cstore, allPtrs, fuzzPhaseSteady, false, false, fmt.Sprintf("step%d/flw", step))
				}
			}

			// Guarantee at least 1 failover + 1 crash occurred even on short step budgets.
			if failoverCnt == 0 {
				failoverCnt++
				pri.part.cfg.OnEnvelope = nil
				pri.part.SetRole(RoleFollower)
				flw.part.SetRole(RolePrimary)
				pri, flw = flw, pri
				pri.part.cfg.OnEnvelope = onPrimaryEnv
				leases = slices.DeleteFunc(leases, func(l trackedLease) bool { return l.prov })
				checkParity("guaranteed-failover", true)
			}
			if crashCnt == 0 {
				crashCnt++
				leases = slices.DeleteFunc(leases, func(l trackedLease) bool { return l.prov })
				crashAndRecoverNode(pri, RolePrimary, false, true, "guaranteed-crash-pri")
				crashAndRecoverNode(flw, RoleFollower, true, false, "guaranteed-crash-flw")
				checkParity("guaranteed-crash", true)
			}

			// Ensure at least 2 digest rounds occurred so DigestChecks > 0 on both replicas.
			if err := pri.part.EmitReplicaDigest(ctx); err != nil {
				t.Fatalf("seed=%d final EmitReplicaDigest #1: %v", seed, err)
			}
			if err := pri.part.EmitReplicaDigest(ctx); err != nil {
				t.Fatalf("seed=%d final EmitReplicaDigest #2: %v", seed, err)
			}
			checkParity("pre-drain", true)
			if pri.part.DigestChecks() == 0 || flw.part.DigestChecks() == 0 {
				t.Fatalf("seed=%d expected DigestChecks > 0 on both replicas, got pri=%d flw=%d",
					seed, pri.part.DigestChecks(), flw.part.DigestChecks())
			}

			// Full post-drain on Primary (replicated to Follower!) + resource return on BOTH replicas!
			for l4 := range activePaused {
				pauseVer++
				if err := pri.part.UnpauseScope(ctx, queue.PauseScopeReq{Level: queue.ScopeLevelL4, ScopeID: l4, Version: pauseVer}); err != nil {
					t.Fatalf("seed=%d drain UnpauseScope: %v", seed, err)
				}
			}
			for _, ptr := range ptrs {
				if err := pri.part.WakeGroup(ctx, queue.WakeGroupReq{Pointer: &ptr}); err != nil {
					t.Fatalf("seed=%d drain WakeGroup: %v", seed, err)
				}
			}
			clk.Advance(20 * time.Minute)
			for {
				sc, err := pri.part.Scavenge(ctx, queue.ScavengeReq{MaxItems: 256})
				if err != nil {
					t.Fatalf("seed=%d drain Scavenge: %v", seed, err)
				}
				if sc.Requeued == 0 && sc.DroppedCanceled == 0 && sc.ScavengeDropped == 0 {
					break
				}
			}
			for round := 0; round < 32; round++ {
				claimedAny := false
				for _, ptr := range allPtrs {
					for {
						cl, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{
							Pointer:    ptr,
							MaxItems:   32,
							LeaseTTLMS: 60_000,
							ClientID:   "drain",
						})
						if err != nil {
							t.Fatalf("seed=%d drain ClaimBatch: %v", seed, err)
						}
						if len(cl.Items) == 0 {
							break
						}
						claimedAny = true
						for _, it := range cl.Items {
							if err := pri.part.AckLease(ctx, AckLeaseReq{
								ItemKey:  it.ItemKey,
								Token:    it.Token,
								ClientID: "drain",
							}); err != nil {
								t.Fatalf("seed=%d drain AckLease: %v", seed, err)
							}
						}
					}
				}
				if !claimedAny {
					break
				}
			}
			// Release any lingering singleton locks if somehow still held.
			for _, sk := range singKeys {
				_, _, _ = pri.part.ReleaseSingleton(ctx, queue.ReleaseSingletonReq{ScopeL4: sk.l4, KeyHash: sk.key})
			}

			// Advance replicated clock past FIFO idle TTL + idempotency TTL and prune both replicas!
			clk.Advance(35 * time.Minute)
			if err := pri.part.WakeGroup(ctx, queue.WakeGroupReq{}); err != nil {
				t.Fatalf("seed=%d post-drain WakeGroup clock advance: %v", seed, err)
			}
			pri.part.seen.Prune(msToSec(clk.NowMS()))
			flw.part.seen.Prune(msToSec(clk.NowMS()))
			if err := pri.part.EmitReplicaDigest(ctx); err != nil {
				t.Fatalf("seed=%d post-drain EmitReplicaDigest #1: %v", seed, err)
			}
			if err := pri.part.EmitReplicaDigest(ctx); err != nil {
				t.Fatalf("seed=%d post-drain EmitReplicaDigest #2: %v", seed, err)
			}

			sfuzz2RunMaintenanceDrainGC(t, ctx, clk, pri.part, pri.cstore, fmt.Sprintf("seed=%d/pri-drain", seed))
			sfuzz2RunMaintenanceDrainGC(t, ctx, clk, flw.part, flw.cstore, fmt.Sprintf("seed=%d/flw-drain", seed))

			checkParity("post-drain-final", true)
			sfuzz2AssertPostDrainBaseline(t, pri.rawIdx, pri.part, pri.cstore, pri.clog, fmt.Sprintf("seed=%d/pri", seed))
			sfuzz2AssertPostDrainBaseline(t, flw.rawIdx, flw.part, flw.cstore, flw.clog, fmt.Sprintf("seed=%d/flw", seed))
		})
	}
}

// =============================================================================
// Suite 2: Real pebblepool.DB on vfs.CrashableMemFS + Shared 2-Partition DB & Arena
// =============================================================================

type sfuzz2SharedPartState struct {
	name            string
	partID          partition.PartitionID
	epoch           partition.OwnershipEpoch
	coldFS          *sim.SimFS
	pebHandle       *pebblepool.PartitionHandle
	rawIdx          coldstore.IndexBackend
	clog            *coldlog.Store
	cstore          *coldstore.Store
	part            *Partition
	ptrs            []queue.PointerKey
	finPtrs         []queue.PointerKey
	allPtrs         []queue.PointerKey
	groupsByL4      map[[16]byte][][16]byte
	allGroups       [][16]byte
	wal             []partition.MutationEnvelope
	oracle          map[queue.ItemKey]*fuzzOracleItem
	runs            map[[16]byte]*fuzzOracleRun
	runItems        map[queue.ItemKey][16]byte
	deadHistory     []fuzzDeadRecord
	nextItemSeq     uint64
	failNextCkptRen bool
}

func (s *sfuzz2SharedPartState) clearOracleProvisionals() {
	for _, it := range s.oracle {
		if it.prov {
			it.leased = false
			it.prov = false
			it.token = queue.LogicalLeaseToken{}
			it.expiresMS = 0
		}
	}
}

func (s *sfuzz2SharedPartState) sortedOracle(keep func(*fuzzOracleItem) bool) []*fuzzOracleItem {
	var out []*fuzzOracleItem
	for _, it := range s.oracle {
		if keep == nil || keep(it) {
			out = append(out, it)
		}
	}
	slices.SortFunc(out, func(a, b *fuzzOracleItem) int {
		return bytes.Compare(a.itemID, b.itemID)
	})
	return out
}

func (s *sfuzz2SharedPartState) pickOracle(rng *rand.Rand, keep func(*fuzzOracleItem) bool) *fuzzOracleItem {
	all := s.sortedOracle(keep)
	if len(all) == 0 {
		return nil
	}
	return all[rng.Intn(len(all))]
}

func (s *sfuzz2SharedPartState) recordDead(it *fuzzOracleItem, cause string) {
	if it.isFinalize {
		return
	}
	if len(s.deadHistory) >= 32 {
		s.deadHistory = s.deadHistory[1:]
	}
	s.deadHistory = append(s.deadHistory, fuzzDeadRecord{
		itemID:  bytes.Clone(it.itemID),
		itemKey: it.itemKey,
		ptr:     it.ptr,
		groupID: it.groupID,
		atMS:    it.atMS,
		cause:   cause,
	})
}

func (s *sfuzz2SharedPartState) oracleOnEnqueue(t *testing.T, req queue.EnqueueReq, seq uint64) {
	t.Helper()
	key := queue.HashItemID(req.ItemID)
	if _, exists := s.oracle[key]; exists {
		t.Fatalf("%s: oracle already has live item %s", s.name, req.ItemID)
	}
	flags := req.Flags &^ queue.ItemFlagFinalize
	if req.FinalizeOnEmpty {
		flags |= queue.ItemFlagFinalizeOnEmpty
	}
	s.oracle[key] = &fuzzOracleItem{
		ptr:     req.Pointer,
		itemID:  bytes.Clone(req.ItemID),
		itemKey: key,
		groupID: req.GroupID,
		atMS:    req.AtMS,
		payload: bytes.Clone(req.Payload),
		flags:   flags,
		enqSeq:  seq,
	}
	if run, ok := s.runs[req.GroupID]; ok && run.armed && run.scope.L4 == req.Pointer.Scope.L4 {
		run.items[key] = req.Pointer.PointerHash()
		s.runItems[key] = req.GroupID
		if run.finalizing {
			run.sawEnqueueWhileFin = true
		}
	}
}

func (s *sfuzz2SharedPartState) oracleOnConfirmFOE(it *fuzzOracleItem) {
	if it.isFinalize || it.flags&queue.ItemFlagFinalizeOnEmpty == 0 || it.groupID == ([16]byte{}) {
		return
	}
	if run, ok := s.runs[it.groupID]; ok {
		if run.scope.L4 != it.ptr.Scope.L4 || run.armed {
			return
		}
		run.armed = true
		if _, exists := s.runItems[it.itemKey]; !exists {
			run.items[it.itemKey] = it.ptr.PointerHash()
			s.runItems[it.itemKey] = it.groupID
		}
		return
	}
	s.runs[it.groupID] = &fuzzOracleRun{
		groupID: it.groupID,
		scope:   it.ptr.Scope,
		armed:   true,
		items:   map[queue.ItemKey]queue.PointerHash{it.itemKey: it.ptr.PointerHash()},
	}
	s.runItems[it.itemKey] = it.groupID
}

func (s *sfuzz2SharedPartState) oracleEmitFinalize(run *fuzzOracleRun, nowMS int64) {
	finPtr := queue.FinalizePointer(run.scope)
	finKey := queue.FinalizeItemKey(run.groupID)
	finID := queue.FinalizeItemID(run.groupID)
	if cur, exists := s.oracle[finKey]; exists && cur != nil {
		return
	}
	s.oracle[finKey] = &fuzzOracleItem{
		ptr:        finPtr,
		itemID:     finID,
		itemKey:    finKey,
		groupID:    run.groupID,
		atMS:       nowMS,
		payload:    nil,
		flags:      queue.ItemFlagFinalize,
		isFinalize: true,
	}
}

func (s *sfuzz2SharedPartState) oracleOnRunReachedZero(run *fuzzOracleRun, nowMS int64) {
	if run.armed {
		if !run.finalizing {
			run.finalizing = true
			run.sawEnqueueWhileFin = false
			s.oracleEmitFinalize(run, nowMS)
		}
		return
	}
	if !run.finalizing {
		delete(s.runs, run.groupID)
	}
}

func (s *sfuzz2SharedPartState) oracleOnItemRemoved(it *fuzzOracleItem, nowMS int64, cause string) {
	delete(s.oracle, it.itemKey)
	if !it.isFinalize {
		s.recordDead(it, cause)
		if gid, ok := s.runItems[it.itemKey]; ok {
			delete(s.runItems, it.itemKey)
			if run, rok := s.runs[gid]; rok {
				delete(run.items, it.itemKey)
				if len(run.items) == 0 {
					s.oracleOnRunReachedZero(run, nowMS)
				}
			}
		}
		return
	}
	run, ok := s.runs[it.groupID]
	if !ok || !run.finalizing {
		return
	}
	saw := run.sawEnqueueWhileFin
	run.sawEnqueueWhileFin = false
	if len(run.items) == 0 {
		if saw && run.armed {
			s.oracleEmitFinalize(run, nowMS)
			return
		}
		run.finalizing = false
		delete(s.runs, it.groupID)
		return
	}
	run.finalizing = false
}

func (s *sfuzz2SharedPartState) oracleOnCancelGroup(gid [16]byte, nowMS int64) {
	for _, it := range s.sortedOracle(func(it *fuzzOracleItem) bool {
		return !it.isFinalize && it.groupID == gid
	}) {
		delete(s.oracle, it.itemKey)
		s.recordDead(it, "cancelgroup")
	}
	if run, ok := s.runs[gid]; ok {
		for k := range run.items {
			delete(s.runItems, k)
		}
		clear(run.items)
		s.oracleOnRunReachedZero(run, nowMS)
	}
}

func (s *sfuzz2SharedPartState) oracleOnCancelPointer(ptr queue.PointerKey, nowMS int64) {
	if queue.IsFinalizePointer(ptr) {
		return
	}
	ptrHash := ptr.PointerHash()
	for _, it := range s.sortedOracle(func(it *fuzzOracleItem) bool {
		return !it.isFinalize && it.ptr == ptr
	}) {
		delete(s.oracle, it.itemKey)
		s.recordDead(it, "cancelptr")
	}
	var keys []queue.ItemKey
	for k, gid := range s.runItems {
		if run, ok := s.runs[gid]; ok {
			if ph, has := run.items[k]; has && ph == ptrHash {
				keys = append(keys, k)
			}
		}
	}
	slices.SortFunc(keys, func(a, b queue.ItemKey) int { return a.Compare(b) })
	for _, k := range keys {
		gid := s.runItems[k]
		delete(s.runItems, k)
		if run, ok := s.runs[gid]; ok {
			delete(run.items, k)
			if len(run.items) == 0 {
				s.oracleOnRunReachedZero(run, nowMS)
			}
		}
	}
}

func (s *sfuzz2SharedPartState) assertOracleMatches(t *testing.T, observed map[queue.ItemKey]sfuzz2ObservedItem, where string) {
	t.Helper()
	for key, obs := range observed {
		want, ok := s.oracle[key]
		if !ok {
			t.Fatalf("%s [%s]: ghost item %x in %s (ptr=%v at=%d)", s.name, where, key[:4], obs.tierSource, obs.ptr.BucketID, obs.atMS)
		}
		if obs.ptr != want.ptr || obs.atMS != want.atMS || obs.groupID != want.groupID ||
			(obs.flags&queue.ItemFlagFinalize) != (want.flags&queue.ItemFlagFinalize) ||
			!bytes.Equal(obs.payload, want.payload) {
			t.Fatalf("%s [%s]: item %s content mismatch (tier=%s)", s.name, where, want.itemID, obs.tierSource)
		}
		wantFirm := want.leased && !want.prov
		if obs.leased != wantFirm || (wantFirm && obs.token != want.token) {
			t.Fatalf("%s [%s]: item %s lease mismatch: got=(%v,%+v) want=(%v,%+v)",
				s.name, where, want.itemID, obs.leased, obs.token, wantFirm, want.token)
		}
	}
	for key, want := range s.oracle {
		if _, ok := observed[key]; !ok {
			t.Fatalf("%s [%s]: LOST item %s (key=%x ptr=%v at=%d)", s.name, where, want.itemID, key[:4], want.ptr.BucketID, want.atMS)
		}
	}
}

// TestQueueFuzz_RealPebbleSharedDBAndArenaCrashFuzzer runs 2 queuev2.Partition
// instances sharing 1 REAL pebblepool.DB (on vfs.CrashableMemFS with both
// PowerLossDropAll and PowerLossReorderSubset CrashClones) AND 1 tight shared
// ElasticArenaBudget, exercising coupled memtable flushes, cross-partition
// budget reclaim, Single-Cut deferred deletes/rewrites, GC/RelocateSegment,
// very-first-checkpoint & mid-cut double crashes, and post-drain resource
// return on BOTH partitions.
func TestQueueFuzz_RealPebbleSharedDBAndArenaCrashFuzzer(t *testing.T) {
	seeds := sfuzz2EnvInt("QV2_SFUZZ2_SEEDS", 6)
	steps := sfuzz2EnvInt("QV2_SFUZZ2_STEPS", 60)
	if lockrank.Enabled {
		seeds = sfuzz2EnvInt("QV2_SFUZZ2_SEEDS", 4)
		steps = sfuzz2EnvInt("QV2_SFUZZ2_STEPS", 35)
	}
	trace := sfuzz2TraceEnabled()

	modes := []struct {
		name        string
		coldMode    sim.PowerLossMode
		unsyncedPct int
	}{
		{"dropall", sim.PowerLossDropAll, 0},
		{"reorder", sim.PowerLossReorderSubset, 50},
	}

	for s := 0; s < seeds; s++ {
		seed := int64(3001 + s)
		m := modes[s%len(modes)]
		t.Run(fmt.Sprintf("seed_%02d_%s", seed, m.name), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			rng := rand.New(rand.NewSource(seed*1140071481 + 19))
			clk := sim.NewSimClock(time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC))

			pebFS := vfs.NewCrashableMem()
			ioPool := sys.NewIOPool(0, true)
			t.Cleanup(func() { ioPool.Close() })
			rp, err := coldlog.NewReadBufferPool(coldlog.ReadBufferPoolConfig{
				MaxNodeBytes:   8 << 20,
				MaxTenantBytes: 4 << 20,
			})
			if err != nil {
				t.Fatalf("NewReadBufferPool: %v", err)
			}
			t.Cleanup(func() { rp.Close() })

			// Tight shared ElasticArenaBudget (48 KiB total across BOTH partitions!)
			// forces cross-partition TryReclaimBytes spills and couples Pebble writes.
			budget := NewElasticArenaBudget(ArenaBudgetConfig{
				TotalBytes:            48 << 10,
				ReservedHeadroomBytes: 8 << 10,
				TenantSoftCapBytes:    8 << 10,
				ChunkBytes:            4 << 10,
				PerArenaFloorBytes:    4 << 10,
			})
			t.Cleanup(func() { budget.Close() })

			now0 := clk.NowMS()
			makePartState := func(name string, partID partition.PartitionID, l1Base uint64, fsSeed uint64) *sfuzz2SharedPartState {
				coldFS := sim.NewSimFS(sim.NewRand(fsSeed))
				coldFS.SetRequireAlignedIO(coldlog.PageSize)
				p0 := makePtr(l1Base, l1Base*10+1, 1)
				p1 := makePtr(l1Base, l1Base*10+1, 2)
				p2 := makePtr(l1Base, l1Base*10+2, 3)
				g0 := makeGroupID(now0-3_000, l1Base*100+1)
				g1 := makeGroupID(now0-1_000, l1Base*100+2)
				g2 := makeGroupID(now0, l1Base*100+3)
				ptrs := []queue.PointerKey{p0, p1, p2}
				finPtrs := []queue.PointerKey{
					queue.FinalizePointer(p0.Scope),
					queue.FinalizePointer(p2.Scope),
				}
				return &sfuzz2SharedPartState{
					name:    name,
					partID:  partID,
					epoch:   1,
					coldFS:  coldFS,
					ptrs:    ptrs,
					finPtrs: finPtrs,
					allPtrs: append(append([]queue.PointerKey(nil), ptrs...), finPtrs...),
					groupsByL4: map[[16]byte][][16]byte{
						p0.Scope.L4: {g0, g1},
						p2.Scope.L4: {g2},
					},
					allGroups: [][16]byte{g0, g1, g2},
					oracle:    make(map[queue.ItemKey]*fuzzOracleItem),
					runs:      make(map[[16]byte]*fuzzOracleRun),
					runItems:  make(map[queue.ItemKey][16]byte),
				}
			}

			parts := []*sfuzz2SharedPartState{
				makePartState("partA", 201, 1, uint64(seed)*7919+1),
				makePartState("partB", 202, 2, uint64(seed)*7919+2),
			}

			var (
				pool  *pebblepool.Pool
				cache *pebble.Cache
			)

			shutAll := func() {
				for _, ps := range parts {
					if ps.part != nil {
						_ = ps.part.Close()
						ps.part = nil
					}
					if ps.cstore != nil {
						_ = ps.cstore.Close()
						ps.cstore = nil
					}
					if ps.clog != nil {
						_ = ps.clog.Close()
						ps.clog = nil
					}
					if ps.pebHandle != nil {
						_ = ps.pebHandle.Close()
						ps.pebHandle = nil
					}
				}
				if pool != nil {
					_ = pool.Close()
					pool = nil
				}
				if cache != nil {
					cache.Unref()
					cache = nil
				}
			}
			t.Cleanup(shutAll)

			openAll := func(create bool, lowMemIdx int) {
				t.Helper()
				cache = pebble.NewCache(4 << 20)
				var err error
				pool, err = pebblepool.Open(pebblepool.PoolConfig{
					Dir:                "/sfuzz2-shared-pebble",
					FS:                 pebFS,
					Class:              pebblepool.ClassQueue,
					NumDBs:             1,
					Cache:              cache,
					MemTableBytes:      512 << 10, // Small memtable triggers real coupled Pebble flushes!
					DisableAutoReclaim: true,
				})
				if err != nil {
					t.Fatalf("seed=%d pebblepool.Open(create=%v): %v", seed, create, err)
				}
				for idx, ps := range parts {
					if create {
						ps.pebHandle, err = pool.DBForGroup(1).CreatePartition(ctx, 1, ps.partID, uint64(ps.epoch))
						if err != nil {
							t.Fatalf("seed=%d CreatePartition(%s): %v", seed, ps.name, err)
						}
					} else {
						ps.pebHandle, err = pool.DBForGroup(1).OpenPartition(1, ps.partID)
						if err != nil {
							t.Fatalf("seed=%d OpenPartition(%s): %v", seed, ps.name, err)
						}
					}
					wrappedFS := &fuzzFileStore{
						FileStore:          ps.coldFS,
						failNextCkptRename: &ps.failNextCkptRen,
					}
					ps.clog, err = coldlog.Open(coldlog.Config{
						FS:                 wrappedFS,
						Clock:              clk,
						IOPool:             ioPool,
						ReadPool:           rp,
						PartitionID:        uint32(ps.partID),
						Epoch:              uint64(ps.epoch),
						SegmentTargetBytes: 32 << 10,
						FlushThreshold:     8 << 10,
						RecoveryWorkers:    1,
					})
					if err != nil {
						t.Fatalf("seed=%d coldlog.Open(%s): %v", seed, ps.name, err)
					}
					ps.rawIdx = coldstore.NewPebbleBackend(ps.pebHandle)
					ps.cstore, err = coldstore.Open(coldstore.Config{
						SingleCut:        true,
						ColdLog:          ps.clog,
						Index:            ps.rawIdx,
						Clock:            clk,
						DirectColdLeadMS: fuzzDirectLead,
					})
					if err != nil {
						t.Fatalf("seed=%d coldstore.Open(%s): %v", seed, ps.name, err)
					}
					curPS := ps
					cfg := Config{
						PartitionID:             ps.partID,
						OwnershipEpoch:          ps.epoch,
						Role:                    RolePrimary,
						ColdStore:               ps.cstore,
						Index:                   ps.rawIdx,
						FS:                      wrappedFS,
						Clock:                   clk,
						ReadySink:               &recordingSink{},
						HotHeadMaxItems:         6,
						DirectColdLeadMS:        fuzzDirectLead,
						DefaultLeaseTTLMS:       fuzzLeaseMS,
						DefaultProvisionalTTLMS: fuzzProvMS,
						OnEnvelope: func(env partition.MutationEnvelope) error {
							env.Payload = bytes.Clone(env.Payload)
							curPS.wal = append(curPS.wal, env)
							return nil
						},
					}
					if idx == lowMemIdx {
						cfg.ArenaMaxBytes = 1 // Low-memory restore spill on this partition!
					} else {
						cfg.Budget = budget // Shared tight ElasticArenaBudget!
					}
					ps.part, err = Open(ctx, cfg)
					if err != nil {
						t.Fatalf("seed=%d Partition.Open(%s): %v", seed, ps.name, err)
					}
				}
				if create {
					if err := pool.DBForGroup(1).FlushContext(ctx); err != nil {
						t.Fatalf("seed=%d initial FlushContext: %v", seed, err)
					}
				}
			}

			openAll(true, -1)

			assertBothSteady := func(where string) {
				t.Helper()
				for _, ps := range parts {
					obs := sfuzz2AssertRawStorageAndMeta(t, ctx, ps.rawIdx, ps.part, ps.cstore, ps.allPtrs, fuzzPhaseSteady, true, true, where+"/"+ps.name)
					ps.assertOracleMatches(t, obs, where)
				}
			}

			crashBothAndReopen := func(doubleCrash bool, lowMemIdx int, where string) {
				t.Helper()
				for _, ps := range parts {
					ps.clearOracleProvisionals()
				}
				// Capture real Pebble CrashClone BEFORE closing the old pool so
				// Close()'s flush does not mask power loss!
				crashedPebFS := pebFS.CrashClone(vfs.CrashCloneCfg{
					UnsyncedDataPercent: m.unsyncedPct,
					RNG:                 randv2.New(randv2.NewPCG(uint64(rng.Int63()), uint64(rng.Int63()))),
				})
				shutAll()
				for _, ps := range parts {
					ps.coldFS.Crash(m.coldMode)
				}
				pebFS = crashedPebFS

				openAll(false, lowMemIdx)
				for _, ps := range parts {
					sfuzz2AssertRawStorageAndMeta(t, ctx, ps.rawIdx, ps.part, ps.cstore, ps.allPtrs, fuzzPhasePostReopenBeforeReplay, true, true, where+"/reopen1/"+ps.name)
				}

				if doubleCrash {
					// Optionally flush one partition before Crash #2 without checkpointing.
					if rng.Intn(2) == 0 {
						_ = parts[0].cstore.FlushIndex(ctx)
					}
					crashedPebFS2 := pebFS.CrashClone(vfs.CrashCloneCfg{
						UnsyncedDataPercent: m.unsyncedPct,
						RNG:                 randv2.New(randv2.NewPCG(uint64(rng.Int63()), uint64(rng.Int63()))),
					})
					shutAll()
					for _, ps := range parts {
						ps.coldFS.Crash(m.coldMode)
					}
					pebFS = crashedPebFS2
					openAll(false, -1)
					for _, ps := range parts {
						sfuzz2AssertRawStorageAndMeta(t, ctx, ps.rawIdx, ps.part, ps.cstore, ps.allPtrs, fuzzPhasePostReopenBeforeReplay, true, true, where+"/reopen2/"+ps.name)
					}
				}

				for _, ps := range parts {
					startSeq := ps.part.AppliedSeq() + 1
					for _, env := range ps.wal {
						if env.FirstSeq < startSeq {
							continue
						}
						if err := ps.part.ApplyEnvelopeForRecovery(ctx, env); err != nil {
							t.Fatalf("seed=%d %s: %s replay seq=%d: %v", seed, where, ps.name, env.FirstSeq, err)
						}
					}
				}
				assertBothSteady(where + "/post-replay")
			}

			makePay := func(tag string) []byte {
				sz := 1024 + rng.Intn(2048)
				buf := make([]byte, sz)
				fill := byte('a' + rng.Intn(26))
				for i := range buf {
					buf[i] = fill ^ byte(i&0x1f)
				}
				copy(buf, tag)
				return buf
			}

			// Guarantee a very-first-checkpoint (appliedCutSeq == 0) mid-cut double
			// crash on real Pebble early in every seed before any clean checkpoint!
			{
				ps0 := parts[0]
				ps1 := parts[1]
				nowInit := clk.NowMS()
				for i := range 2 {
					ps0.nextItemSeq++
					req := queue.EnqueueReq{
						Pointer: ps0.ptrs[i%len(ps0.ptrs)],
						ItemID:  fmt.Appendf(nil, "first-ckpt-a-%d", i),
						GroupID: ps0.allGroups[0],
						AtMS:    nowInit + fuzzDirectLead + int64(5_000+i*1_000),
						Payload: makePay(fmt.Sprintf("initA:%d:", i)),
					}
					resp, err := ps0.part.Enqueue(ctx, req)
					if err != nil {
						t.Fatalf("seed=%d initA Enqueue: %v", seed, err)
					}
					ps0.oracleOnEnqueue(t, req, uint64(resp.Seq))

					ps1.nextItemSeq++
					reqB := queue.EnqueueReq{
						Pointer: ps1.ptrs[i%len(ps1.ptrs)],
						ItemID:  fmt.Appendf(nil, "first-ckpt-b-%d", i),
						GroupID: ps1.allGroups[0],
						AtMS:    nowInit + int64(i*100),
						Payload: makePay(fmt.Sprintf("initB:%d:", i)),
					}
					respB, err := ps1.part.Enqueue(ctx, reqB)
					if err != nil {
						t.Fatalf("seed=%d initB Enqueue: %v", seed, err)
					}
					ps1.oracleOnEnqueue(t, reqB, uint64(respB.Seq))
				}
				if err := ps0.cstore.FlushAndSeal(ctx); err != nil {
					t.Fatalf("seed=%d initA FlushAndSeal: %v", seed, err)
				}
				if err := ps0.part.CancelGroup(ctx, queue.CancelGroupReq{GroupID: ps0.allGroups[0]}); err != nil {
					t.Fatalf("seed=%d initA CancelGroup: %v", seed, err)
				}
				ps0.oracleOnCancelGroup(ps0.allGroups[0], nowInit)
				// Re-enqueue colliding ID at exact same AtMS before very first Checkpoint!
				reReq := queue.EnqueueReq{
					Pointer: ps0.ptrs[0],
					ItemID:  []byte("first-ckpt-a-0"),
					GroupID: ps0.allGroups[0],
					AtMS:    nowInit + fuzzDirectLead + 5_000,
					Payload: makePay("initA-rewrite:"),
				}
				reResp, err := ps0.part.Enqueue(ctx, reReq)
				if err != nil {
					t.Fatalf("seed=%d initA colliding rewrite Enqueue: %v", seed, err)
				}
				ps0.oracleOnEnqueue(t, reReq, uint64(reResp.Seq))
				if err := ps0.cstore.FlushAndSeal(ctx); err != nil {
					t.Fatalf("seed=%d initA rewrite FlushAndSeal: %v", seed, err)
				}
				// Very-first-checkpoint (appliedCutSeq==0) mid-cut crash + double crash!
				ps0.part.beforeCommitCutHook = func() error { return errFuzzBeforeCommitCut }
				_, err = ps0.part.Checkpoint(ctx)
				ps0.part.beforeCommitCutHook = nil
				if !errors.Is(err, errFuzzBeforeCommitCut) {
					t.Fatalf("seed=%d first-ckpt mid-cut expected errFuzzBeforeCommitCut, got %v", seed, err)
				}
				crashBothAndReopen(true, 1, "first-ckpt-double-crash")
			}

			for step := 1; step <= steps; step++ {
				ps := parts[rng.Intn(len(parts))]
				now := clk.NowMS()
				op := rng.Intn(100)
				if trace {
					t.Logf("[seed=%d step=%d part=%s] op=%d ckpt=%d appliedCut=%d smCkpt=%d",
						seed, step, ps.name, op, ps.part.CheckpointSeq(), ps.cstore.AppliedCutSeq(), ps.cstore.StoreMeta().CheckpointSeq)
				}

				switch {
				case op < 26: // Enqueue (hot + direct-cold + FOE + repeated dead IDs)
					var req queue.EnqueueReq
					if len(ps.deadHistory) > 0 && rng.Intn(3) == 0 {
						d := ps.deadHistory[rng.Intn(len(ps.deadHistory))]
						if _, live := ps.oracle[d.itemKey]; !live {
							atMS := d.atMS
							if rng.Intn(2) == 0 {
								atMS = now + fuzzDirectLead + int64(1_000+rng.Intn(20_000))
							}
							req = queue.EnqueueReq{
								Pointer: d.ptr,
								ItemID:  bytes.Clone(d.itemID),
								GroupID: d.groupID,
								AtMS:    atMS,
								Payload: makePay(fmt.Sprintf("%s-re:%d:", ps.name, step)),
							}
						}
					}
					if len(req.ItemID) == 0 {
						ps.nextItemSeq++
						ptr := ps.ptrs[rng.Intn(len(ps.ptrs))]
						gs := ps.groupsByL4[ptr.Scope.L4]
						gid := gs[rng.Intn(len(gs))]
						atMS := now + int64(rng.Intn(2_000))
						if rng.Intn(2) == 0 {
							atMS = now + fuzzDirectLead + int64(1_000+rng.Intn(25_000))
						}
						req = queue.EnqueueReq{
							Pointer:         ptr,
							ItemID:          fmt.Appendf(nil, "%s-job-%05d", ps.name, ps.nextItemSeq),
							GroupID:         gid,
							AtMS:            atMS,
							Payload:         makePay(fmt.Sprintf("%s:%d:", ps.name, ps.nextItemSeq)),
							FinalizeOnEmpty: ptr == ps.ptrs[0] && gid == gs[0] && rng.Intn(4) == 0,
						}
					}
					resp, err := ps.part.Enqueue(ctx, req)
					if err != nil {
						t.Fatalf("seed=%d step=%d %s Enqueue: %v", seed, step, ps.name, err)
					}
					ps.oracleOnEnqueue(t, req, uint64(resp.Seq))

				case op < 42: // ClaimBatch
					ptr := ps.allPtrs[rng.Intn(len(ps.allPtrs))]
					if it := ps.pickOracle(rng, func(it *fuzzOracleItem) bool { return !it.leased }); it != nil && rng.Intn(3) > 0 {
						ptr = it.ptr
					}
					prov := !queue.IsFinalizePointer(ptr) && rng.Intn(5) == 0
					cl, err := ps.part.ClaimBatch(ctx, ClaimBatchReq{
						Pointer:     ptr,
						MaxItems:    1 + rng.Intn(3),
						LookaheadMS: []int64{0, 5_000, 120_000}[rng.Intn(3)],
						LeaseTTLMS:  fuzzLeaseMS,
						Provisional: prov,
						ClientID:    "w1",
					})
					if err != nil {
						t.Fatalf("seed=%d step=%d %s ClaimBatch: %v", seed, step, ps.name, err)
					}
					for _, got := range cl.Items {
						it := ps.oracle[got.ItemKey]
						if it == nil {
							t.Fatalf("seed=%d step=%d %s ClaimBatch ghost %s", seed, step, ps.name, got.ItemID)
						}
						if !bytes.Equal(got.Payload, it.payload) {
							t.Fatalf("seed=%d step=%d %s ClaimBatch payload mismatch", seed, step, ps.name)
						}
						it.leased = true
						it.prov = got.Provisional
						it.token = got.Token
						it.expiresMS = got.LeaseExpiresAtMS
						if !got.Provisional {
							ps.oracleOnConfirmFOE(it)
						}
					}

				case op < 54: // AckLease or Requeue (deferred delete / rewrite!)
					it := ps.pickOracle(rng, func(it *fuzzOracleItem) bool { return it.leased && !it.prov })
					if it != nil {
						if rng.Intn(2) == 0 {
							if err := ps.part.AckLease(ctx, AckLeaseReq{
								ItemKey: it.itemKey, Token: it.token, ClientID: "w1",
							}); err == nil {
								ps.oracleOnItemRemoved(it, now, "ack")
							} else if it.expiresMS > now {
								t.Fatalf("seed=%d step=%d %s AckLease: %v", seed, step, ps.name, err)
							}
						} else {
							newAt := now + fuzzDirectLead + int64(1_000+rng.Intn(20_000))
							if rng.Intn(3) == 0 {
								newAt = it.atMS
							}
							newPay := it.payload
							req := RequeueReq{
								ItemKey: it.itemKey, Token: it.token, NewAtMS: newAt, ClientID: "w1",
							}
							if !it.isFinalize && rng.Intn(2) == 0 {
								newPay = makePay(fmt.Sprintf("%s-rq:%d:", ps.name, step))
								req.ReplacePayload = true
								req.Payload = newPay
							}
							if err := ps.part.Requeue(ctx, req); err == nil {
								it.leased = false
								it.atMS = newAt
								it.payload = newPay
							} else if it.expiresMS > now {
								t.Fatalf("seed=%d step=%d %s Requeue: %v", seed, step, ps.name, err)
							}
						}
					}

				case op < 64: // CancelGroup / CancelPointer / MutateItemByID
					switch rng.Intn(3) {
					case 0:
						gid := ps.allGroups[rng.Intn(len(ps.allGroups))]
						if err := ps.part.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gid}); err != nil {
							t.Fatalf("seed=%d step=%d %s CancelGroup: %v", seed, step, ps.name, err)
						}
						ps.oracleOnCancelGroup(gid, now)
					case 1:
						ptr := ps.ptrs[rng.Intn(len(ps.ptrs))]
						if err := ps.part.CancelPointer(ctx, ptr); err != nil {
							t.Fatalf("seed=%d step=%d %s CancelPointer: %v", seed, step, ps.name, err)
						}
						ps.oracleOnCancelPointer(ptr, now)
					case 2:
						if it := ps.pickOracle(rng, func(it *fuzzOracleItem) bool { return !it.leased && !it.isFinalize }); it != nil {
							newAt := now + fuzzDirectLead + int64(2_000+rng.Intn(15_000))
							if newAt == it.atMS {
								newAt += 500
							}
							if err := ps.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
								ItemIDHash: it.itemKey, Pointer: &it.ptr, UnleasedOnly: true, HasAtMS: true, NewAtMS: newAt,
							}); err != nil {
								t.Fatalf("seed=%d step=%d %s MutateItemByID: %v", seed, step, ps.name, err)
							}
							it.atMS = newAt
						}
					}

				case op < 72: // Advance clock + Scavenge on BOTH partitions
					clk.Advance(time.Duration(1_500+rng.Intn(3_500)) * time.Millisecond)
					now = clk.NowMS()
					for _, p2 := range parts {
						if _, err := p2.part.Scavenge(ctx, queue.ScavengeReq{MaxItems: 100_000}); err != nil {
							t.Fatalf("seed=%d step=%d %s Scavenge: %v", seed, step, p2.name, err)
						}
						for _, it := range p2.sortedOracle(func(it *fuzzOracleItem) bool { return it.leased }) {
							if it.expiresMS > now {
								continue
							}
							if !it.prov {
								it.atMS = now
							}
							it.leased = false
							it.prov = false
						}
					}

				case op < 80: // FlushAndSeal + RunMaintenanceGC / RelocateSegment (before OR after Checkpoint!)
					if err := ps.cstore.FlushAndSeal(ctx); err != nil {
						t.Fatalf("seed=%d step=%d %s FlushAndSeal: %v", seed, step, ps.name, err)
					}
					clk.Advance(2 * time.Second)
					if _, err := ps.cstore.RunMaintenanceGC(ctx, coldstore.MaintenanceGCConfig{
						RelocateLiveRatio:   0.99,
						MaxRelocateSegments: 8,
						SealIdleAge:         time.Second,
					}); err != nil {
						t.Fatalf("seed=%d step=%d %s RunMaintenanceGC: %v", seed, step, ps.name, err)
					}

				case op < 88: // Checkpoint on one partition (coupling sibling Pebble DB flush!)
					if _, err := ps.part.Checkpoint(ctx); err != nil {
						t.Fatalf("seed=%d step=%d %s Checkpoint: %v", seed, step, ps.name, err)
					}
					obs := sfuzz2AssertRawStorageAndMeta(t, ctx, ps.rawIdx, ps.part, ps.cstore, ps.allPtrs, fuzzPhasePostCheckpoint, true, true, fmt.Sprintf("step%d-ckpt/%s", step, ps.name))
					ps.assertOracleMatches(t, obs, fmt.Sprintf("step%d-ckpt", step))

				case op < 94: // Mid-cut crash (Phase 2b->2c OR Phase 2a->2b rename abort) -> real Pebble CrashClone of BOTH!
					if rng.Intn(3) == 0 {
						ps.failNextCkptRen = true
						_, err := ps.part.Checkpoint(ctx)
						ps.failNextCkptRen = false
						if err != nil && !errors.Is(err, errFuzzBeforeCkptRename) {
							t.Fatalf("seed=%d step=%d %s Phase 2a->2b rename abort err: %v", seed, step, ps.name, err)
						}
					} else {
						hookFired := false
						ps.part.beforeCommitCutHook = func() error {
							hookFired = true
							return errFuzzBeforeCommitCut
						}
						_, err := ps.part.Checkpoint(ctx)
						ps.part.beforeCommitCutHook = nil
						if hookFired && !errors.Is(err, errFuzzBeforeCommitCut) {
							t.Fatalf("seed=%d step=%d %s mid-cut Checkpoint err: %v", seed, step, ps.name, err)
						}
					}
					lowMemIdx := -1
					if rng.Intn(2) == 0 {
						lowMemIdx = rng.Intn(len(parts))
					}
					crashBothAndReopen(rng.Intn(2) == 0, lowMemIdx, fmt.Sprintf("step%d-midcut-%s", step, ps.name))

				default: // Abrupt un-flushed real Pebble CrashClone (single or double crash) of BOTH partitions!
					lowMemIdx := -1
					if rng.Intn(3) == 0 {
						lowMemIdx = rng.Intn(len(parts))
					}
					crashBothAndReopen(rng.Intn(2) == 0, lowMemIdx, fmt.Sprintf("step%d-crash", step))
				}

				if op < 88 {
					assertBothSteady(fmt.Sprintf("step%d", step))
				}
			}

			// Full drain + post-drain resource return on BOTH partitions sharing the real Pebble DB!
			clk.Advance(20 * time.Minute)
			for _, ps := range parts {
				if _, err := ps.part.Scavenge(ctx, queue.ScavengeReq{MaxItems: 100_000}); err != nil {
					t.Fatalf("seed=%d %s drain Scavenge: %v", seed, ps.name, err)
				}
				for _, it := range ps.oracle {
					if it.leased {
						if !it.prov {
							it.atMS = clk.NowMS()
						}
						it.leased = false
						it.prov = false
					}
				}
				for round := 0; round < 32; round++ {
					claimedAny := false
					for _, ptr := range ps.allPtrs {
						for {
							cl, err := ps.part.ClaimBatch(ctx, ClaimBatchReq{
								Pointer: ptr, MaxItems: 32, LeaseTTLMS: 60_000, ClientID: "drain",
							})
							if err != nil {
								t.Fatalf("seed=%d %s drain ClaimBatch: %v", seed, ps.name, err)
							}
							if len(cl.Items) == 0 {
								break
							}
							claimedAny = true
							for _, got := range cl.Items {
								it := ps.oracle[got.ItemKey]
								if it == nil || !bytes.Equal(got.Payload, it.payload) {
									t.Fatalf("seed=%d %s drain payload/oracle mismatch for %s", seed, ps.name, got.ItemID)
								}
								it.leased = true
								it.prov = false
								it.token = got.Token
								ps.oracleOnConfirmFOE(it)
								if err := ps.part.AckLease(ctx, AckLeaseReq{
									ItemKey: got.ItemKey, Token: got.Token, ClientID: "drain",
								}); err != nil {
									t.Fatalf("seed=%d %s drain AckLease: %v", seed, ps.name, err)
								}
								ps.oracleOnItemRemoved(it, clk.NowMS(), "drain")
							}
						}
					}
					if !claimedAny {
						break
					}
				}
				if len(ps.oracle) != 0 {
					t.Fatalf("seed=%d %s drain finished with %d undelivered oracle items", seed, ps.name, len(ps.oracle))
				}
			}

			clk.Advance(35 * time.Minute)
			for _, ps := range parts {
				if err := ps.part.WakeGroup(ctx, queue.WakeGroupReq{}); err != nil {
					t.Fatalf("seed=%d %s post-drain WakeGroup: %v", seed, ps.name, err)
				}
				ps.part.seen.Prune(msToSec(clk.NowMS()))
				sfuzz2RunMaintenanceDrainGC(t, ctx, clk, ps.part, ps.cstore, fmt.Sprintf("seed=%d/%s-drain", seed, ps.name))
				sfuzz2AssertRawStorageAndMeta(t, ctx, ps.rawIdx, ps.part, ps.cstore, ps.allPtrs, fuzzPhasePostCheckpoint, true, false, fmt.Sprintf("seed=%d/%s-final", seed, ps.name))
				sfuzz2AssertPostDrainBaseline(t, ps.rawIdx, ps.part, ps.cstore, ps.clog, fmt.Sprintf("seed=%d/%s", seed, ps.name))
			}
			if err := budget.CheckConservation(); err != nil {
				t.Fatalf("seed=%d shared ElasticArenaBudget CheckConservation failed after drain: %v", seed, err)
			}
		})
	}
}

// =============================================================================
// Suite 3: Extended Op Families Crash Fuzzer
//   (Singleton, CommitLease + ErrArenaFull/dup rollback, seenRing TTL,
//    PauseScope/UnpauseScope, ParkBucket/WakeGroup, WithFIFOFunc/Sequential,
//    ENOSPC, and Missing-Segment B4/B5/A7 isolation)
// =============================================================================

type sfuzz2ExtHarness struct {
	t        *testing.T
	ctx      context.Context
	seed     int64
	mode     sim.PowerLossMode
	rng      *rand.Rand
	clk      *sim.SimClock
	fs       *sim.SimFS
	ioPool   *sys.IOPool
	readPool *coldlog.ReadBufferPool
	memPool  *pebblepool.MemPool
	memPart  *pebblepool.MemPartitionHandle
	rawIdx   coldstore.IndexBackend
	clog     *coldlog.Store
	cstore   *coldstore.Store
	part     *Partition

	ptrs         []queue.PointerKey // ptrs[0] normal, ptrs[1] FIFO (Sequential=true), ptrs[2] normal L4=20
	fifoPtr      queue.PointerKey
	finPtrs      []queue.PointerKey
	allPtrs      []queue.PointerKey
	singKeys     []struct{ l4, key [16]byte }
	wal          []partition.MutationEnvelope
	oracle       map[queue.ItemKey]*fuzzOracleItem
	runs         map[[16]byte]*fuzzOracleRun
	runItems     map[queue.ItemKey][16]byte
	seenExpiry   map[queue.ItemKey]uint32 // exact seenRing expiry seconds
	seenIDByKey  map[queue.ItemKey]queue.EnqueueReq
	parkWakeAt   map[queue.PointerKey]int64
	pausedL4     map[[16]byte]bool
	pauseVer     uint64
	nextItemSeq  uint64
	nextGroupSeq uint64
	stepNum      int
	trace        bool
}

func newSFuzz2ExtHarness(t *testing.T, seed int64, mode sim.PowerLossMode) *sfuzz2ExtHarness {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC))
	fs := sim.NewSimFS(sim.NewRand(uint64(seed)*7919 + 41))
	fs.SetRequireAlignedIO(coldlog.PageSize)
	ioPool := sys.NewIOPool(0, true)
	rp, err := coldlog.NewReadBufferPool(coldlog.ReadBufferPoolConfig{
		MaxNodeBytes:   8 << 20,
		MaxTenantBytes: 4 << 20,
	})
	if err != nil {
		t.Fatalf("NewReadBufferPool: %v", err)
	}
	mp, err := pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, clk)
	if err != nil {
		t.Fatalf("NewMemPool: %v", err)
	}
	const partID partition.PartitionID = 301
	mh, err := mp.CreatePartition(ctx, 1, partID, 1)
	if err != nil {
		t.Fatalf("CreatePartition: %v", err)
	}
	_ = mh.Close()
	if err := mp.DBForGroup(1).FlushContext(ctx); err != nil {
		t.Fatalf("initial FlushContext: %v", err)
	}

	p0 := makePtr(1, 310, 1)
	pFIFO := makePtr(1, 310, 2)
	p2 := makePtr(1, 320, 3)
	ptrs := []queue.PointerKey{p0, pFIFO, p2}
	finPtrs := []queue.PointerKey{
		queue.FinalizePointer(p0.Scope),
		queue.FinalizePointer(p2.Scope),
	}

	var singKeys []struct{ l4, key [16]byte }
	for i := 0; i < 4; i++ {
		var sk [16]byte
		binary.BigEndian.PutUint64(sk[0:8], uint64(seed))
		binary.BigEndian.PutUint64(sk[8:16], uint64(i+1))
		l4 := p0.Scope.L4
		if i >= 2 {
			l4 = p2.Scope.L4
		}
		singKeys = append(singKeys, struct{ l4, key [16]byte }{l4: l4, key: sk})
	}

	h := &sfuzz2ExtHarness{
		t:           t,
		ctx:         ctx,
		seed:        seed,
		mode:        mode,
		rng:         rand.New(rand.NewSource(seed*6364136223846793005 + 1)),
		clk:         clk,
		fs:          fs,
		ioPool:      ioPool,
		readPool:    rp,
		memPool:     mp,
		ptrs:        ptrs,
		fifoPtr:     pFIFO,
		finPtrs:     finPtrs,
		allPtrs:     append(append([]queue.PointerKey(nil), ptrs...), finPtrs...),
		singKeys:    singKeys,
		oracle:      make(map[queue.ItemKey]*fuzzOracleItem),
		runs:        make(map[[16]byte]*fuzzOracleRun),
		runItems:    make(map[queue.ItemKey][16]byte),
		seenExpiry:  make(map[queue.ItemKey]uint32),
		seenIDByKey: make(map[queue.ItemKey]queue.EnqueueReq),
		parkWakeAt:  make(map[queue.PointerKey]int64),
		pausedL4:    make(map[[16]byte]bool),
		trace:       sfuzz2TraceEnabled(),
	}
	if err := h.open(64 << 10); err != nil {
		t.Fatalf("seed=%d initial open: %v", seed, err)
	}
	t.Cleanup(h.closeAll)
	return h
}

func (h *sfuzz2ExtHarness) open(arenaMaxBytes int64) error {
	const partID partition.PartitionID = 301
	var err error
	if h.clog, err = coldlog.Open(coldlog.Config{
		FS:                 h.fs,
		Clock:              h.clk,
		IOPool:             h.ioPool,
		ReadPool:           h.readPool,
		PartitionID:        uint32(partID),
		Epoch:              1,
		SegmentTargetBytes: 32 << 10,
		FlushThreshold:     8 << 10,
		RecoveryWorkers:    1,
	}); err != nil {
		return err
	}
	if h.memPart, err = h.memPool.OpenPartition(1, partID); err != nil {
		_ = h.clog.Close()
		h.clog = nil
		return err
	}
	h.rawIdx = coldstore.NewMemBackend(h.memPart)
	if h.cstore, err = coldstore.Open(coldstore.Config{
		SingleCut:        true,
		ColdLog:          h.clog,
		Index:            h.rawIdx,
		Clock:            h.clk,
		DirectColdLeadMS: fuzzDirectLead,
	}); err != nil {
		_ = h.clog.Close()
		_ = h.memPart.Close()
		h.clog = nil
		h.memPart = nil
		return err
	}
	if h.part, err = Open(h.ctx, Config{
		PartitionID:             partID,
		OwnershipEpoch:          1,
		Role:                    RolePrimary,
		ColdStore:               h.cstore,
		Index:                   h.rawIdx,
		FS:                      h.fs,
		Clock:                   h.clk,
		ReadySink:               &recordingSink{},
		ArenaMaxBytes:           arenaMaxBytes,
		HotHeadMaxItems:         6,
		DirectColdLeadMS:        fuzzDirectLead,
		DefaultLeaseTTLMS:       4_000,
		DefaultProvisionalTTLMS: 1_500,
		OnEnvelope: func(env partition.MutationEnvelope) error {
			env.Payload = bytes.Clone(env.Payload)
			h.wal = append(h.wal, env)
			return nil
		},
	}); err != nil {
		_ = h.cstore.Close()
		_ = h.clog.Close()
		_ = h.memPart.Close()
		h.cstore = nil
		h.clog = nil
		h.memPart = nil
		return err
	}
	return nil
}

func (h *sfuzz2ExtHarness) shut() {
	if h.part != nil {
		_ = h.part.Close()
		h.part = nil
	}
	if h.cstore != nil {
		_ = h.cstore.Close()
		h.cstore = nil
	}
	if h.clog != nil {
		_ = h.clog.Close()
		h.clog = nil
	}
	if h.memPart != nil {
		_ = h.memPart.Close()
		h.memPart = nil
	}
}

func (h *sfuzz2ExtHarness) closeAll() {
	h.shut()
	if h.memPool != nil {
		_ = h.memPool.Close()
		h.memPool = nil
	}
	if h.ioPool != nil {
		h.ioPool.Close()
		h.ioPool = nil
	}
	if h.readPool != nil {
		h.readPool.Close()
		h.readPool = nil
	}
}

func (h *sfuzz2ExtHarness) crashAndReopen(lowMem bool, doubleCrash bool, midCut bool, tag string) {
	h.t.Helper()
	if midCut {
		hookFired := false
		h.part.beforeCommitCutHook = func() error {
			hookFired = true
			return errFuzzBeforeCommitCut
		}
		_, err := h.part.Checkpoint(h.ctx)
		h.part.beforeCommitCutHook = nil
		if hookFired && !errors.Is(err, errFuzzBeforeCommitCut) {
			h.t.Fatalf("seed=%d %s: midCut Checkpoint err=%v", h.seed, tag, err)
		}
	}
	for _, it := range h.oracle {
		if it.prov {
			it.leased = false
			it.prov = false
			it.token = queue.LogicalLeaseToken{}
			it.expiresMS = 0
		}
	}
	h.shut()
	h.fs.Crash(h.mode)
	if err := h.memPool.DBForGroup(1).Crash(); err != nil {
		h.t.Fatalf("seed=%d %s: MemDB.Crash #1: %v", h.seed, tag, err)
	}
	arenaMax := int64(64 << 10)
	if lowMem {
		arenaMax = 1
	}
	if err := h.open(arenaMax); err != nil {
		h.t.Fatalf("seed=%d %s: reopen #1: %v", h.seed, tag, err)
	}
	sfuzz2AssertRawStorageAndMeta(h.t, h.ctx, h.rawIdx, h.part, h.cstore, h.allPtrs, fuzzPhasePostReopenBeforeReplay, true, false, tag+"/reopen1")

	if doubleCrash {
		if h.rng.Intn(2) == 0 {
			_ = h.cstore.FlushIndex(h.ctx)
		}
		h.shut()
		h.fs.Crash(h.mode)
		if err := h.memPool.DBForGroup(1).Crash(); err != nil {
			h.t.Fatalf("seed=%d %s: MemDB.Crash #2: %v", h.seed, tag, err)
		}
		if err := h.open(64 << 10); err != nil {
			h.t.Fatalf("seed=%d %s: reopen #2: %v", h.seed, tag, err)
		}
		sfuzz2AssertRawStorageAndMeta(h.t, h.ctx, h.rawIdx, h.part, h.cstore, h.allPtrs, fuzzPhasePostReopenBeforeReplay, true, false, tag+"/reopen2")
	}

	startSeq := h.part.AppliedSeq() + 1
	for _, env := range h.wal {
		if env.FirstSeq < startSeq {
			continue
		}
		if err := h.part.ApplyEnvelopeForRecovery(h.ctx, env); err != nil {
			h.t.Fatalf("seed=%d %s: replay seq=%d: %v", h.seed, tag, env.FirstSeq, err)
		}
	}
	sfuzz2AssertRawStorageAndMeta(h.t, h.ctx, h.rawIdx, h.part, h.cstore, h.allPtrs, fuzzPhaseSteady, true, false, tag+"/post-replay")
}

func (h *sfuzz2ExtHarness) makePay(tag string, sz int) []byte {
	buf := make([]byte, sz)
	fill := byte('a' + h.rng.Intn(26))
	for i := range buf {
		buf[i] = fill ^ byte(i&0x1f)
	}
	copy(buf, tag)
	return buf
}

func (h *sfuzz2ExtHarness) sortedOracle(keep func(*fuzzOracleItem) bool) []*fuzzOracleItem {
	var out []*fuzzOracleItem
	for _, it := range h.oracle {
		if keep == nil || keep(it) {
			out = append(out, it)
		}
	}
	slices.SortFunc(out, func(a, b *fuzzOracleItem) int {
		return bytes.Compare(a.itemID, b.itemID)
	})
	return out
}

func (h *sfuzz2ExtHarness) pickOracle(keep func(*fuzzOracleItem) bool) *fuzzOracleItem {
	all := h.sortedOracle(keep)
	if len(all) == 0 {
		return nil
	}
	return all[h.rng.Intn(len(all))]
}

func (h *sfuzz2ExtHarness) oracleOnEnqueue(req queue.EnqueueReq, seq uint64) {
	key := queue.HashItemID(req.ItemID)
	flags := req.Flags &^ queue.ItemFlagFinalize
	if req.FinalizeOnEmpty {
		flags |= queue.ItemFlagFinalizeOnEmpty
	}
	h.oracle[key] = &fuzzOracleItem{
		ptr:     req.Pointer,
		itemID:  bytes.Clone(req.ItemID),
		itemKey: key,
		groupID: req.GroupID,
		atMS:    req.AtMS,
		payload: bytes.Clone(req.Payload),
		flags:   flags,
		enqSeq:  seq,
	}
}

func (h *sfuzz2ExtHarness) recordSeen(it *fuzzOracleItem, nowMS, ttlMS int64) {
	if expSec, ok := seenExpirySec(nowMS, ttlMS); ok {
		h.seenExpiry[it.itemKey] = expSec
		h.seenIDByKey[it.itemKey] = queue.EnqueueReq{
			Pointer: it.ptr,
			ItemID:  bytes.Clone(it.itemID),
			GroupID: it.groupID,
			AtMS:    nowMS + 1_000,
			Payload: h.makePay("seen-retry:", 512),
		}
	}
}

// runMissingSegmentIsolationPhase exercises B4, B5, and A7 isolation on the
// live partition and then cleans up the lost jobs via B4 so full bijection and
// post-drain baseline checks remain 100% strict!
func (h *sfuzz2ExtHarness) runMissingSegmentIsolationPhase(tag string) {
	h.t.Helper()
	ctx := h.ctx
	// Use a dedicated isolated pointer & groups for missing-segment fault injection
	// so existing healthy jobs on h.ptrs remain completely undisturbed!
	isoPtr := makePtr(1, 399, uint64(h.stepNum+1))
	base := h.clk.NowMS()
	gidMixed := makeGroupID(base, 900_000+uint64(h.stepNum)*10+1)
	gidOnlyLost := makeGroupID(base, 900_000+uint64(h.stepNum)*10+2)

	// Flush/seal any pre-existing cold items first so we only lose the newly-sealed
	// missing-segment batch!
	if err := h.cstore.FlushAndSeal(ctx); err != nil {
		h.t.Fatalf("seed=%d %s: pre-iso FlushAndSeal: %v", h.seed, tag, err)
	}
	beforeSegs := make(map[uint64]bool)
	for _, seg := range h.clog.ListSegments() {
		beforeSegs[seg.SegmentID] = true
	}

	lostUnleasedID := fmt.Appendf(nil, "iso-lost-u-%d", h.stepNum)
	lostLeasedID := fmt.Appendf(nil, "iso-lost-l-%d", h.stepNum)
	lostOnlyID := fmt.Appendf(nil, "iso-lost-only-%d", h.stepNum)

	uResp, err := h.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: isoPtr, ItemID: lostUnleasedID, GroupID: gidMixed,
		AtMS: base + fuzzDirectLead + 10_000, Payload: h.makePay("lost-u:", 1024),
	})
	if err != nil {
		h.t.Fatalf("seed=%d %s: enqueue lostUnleased: %v", h.seed, tag, err)
	}
	lResp, err := h.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: isoPtr, ItemID: lostLeasedID, GroupID: gidMixed,
		AtMS: base + fuzzDirectLead + 5_000, Payload: h.makePay("lost-l:", 1024),
	})
	if err != nil {
		h.t.Fatalf("seed=%d %s: enqueue lostLeased: %v", h.seed, tag, err)
	}
	onlyResp, err := h.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: isoPtr, ItemID: lostOnlyID, GroupID: gidOnlyLost,
		AtMS: base + fuzzDirectLead + 12_000, Payload: h.makePay("lost-only:", 1024),
	})
	if err != nil {
		h.t.Fatalf("seed=%d %s: enqueue lostOnly: %v", h.seed, tag, err)
	}
	if err := h.cstore.FlushAndSync(ctx); err != nil {
		h.t.Fatalf("seed=%d %s: FlushAndSync: %v", h.seed, tag, err)
	}

	// Claim lostLeased BEFORE losing its segment so we can exercise A7 Scavenge!
	clLost, err := h.part.ClaimBatch(ctx, ClaimBatchReq{
		Pointer: isoPtr, MaxItems: 1, LookaheadMS: fuzzDirectLead + 6_000, LeaseTTLMS: 2_000, ClientID: "a7-w",
	})
	if err != nil || len(clLost.Items) != 1 || clLost.Items[0].ItemKey != lResp.ItemKey {
		h.t.Fatalf("seed=%d %s: claim lostLeased got=%+v err=%v", h.seed, tag, clLost.Items, err)
	}

	// Seal and recycle ONLY the new segment(s) holding the 3 lost jobs!
	if err := h.cstore.FlushAndSeal(ctx); err != nil {
		h.t.Fatalf("seed=%d %s: FlushAndSeal lost seg: %v", h.seed, tag, err)
	}
	if _, err := h.cstore.FlushPendingSST(ctx); err != nil {
		h.t.Fatalf("seed=%d %s: FlushPendingSST lost seg: %v", h.seed, tag, err)
	}
	recycled := 0
	for _, seg := range h.clog.ListSegments() {
		if beforeSegs[seg.SegmentID] {
			continue
		}
		ok, rerr := h.clog.MarkEligibleForRecycle(seg.SegmentID)
		if rerr != nil || !ok {
			h.t.Fatalf("seed=%d %s: MarkEligibleForRecycle(%d) = %v, %v", h.seed, tag, seg.SegmentID, ok, rerr)
		}
		recycled++
	}
	if recycled == 0 {
		h.t.Fatalf("seed=%d %s: expected >= 1 new segment to recycle", h.seed, tag)
	}

	// Enqueue healthy jobs behind the lost jobs on isoPtr (both hot and cold in gidMixed)!
	healthyCold, err := h.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: isoPtr, ItemID: fmt.Appendf(nil, "iso-healthy-cold-%d", h.stepNum), GroupID: gidMixed,
		AtMS: base + fuzzDirectLead + 20_000, Payload: h.makePay("healthy-cold:", 1024),
	})
	if err != nil {
		h.t.Fatalf("seed=%d %s: enqueue healthyCold: %v", h.seed, tag, err)
	}
	healthyHot, err := h.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: isoPtr, ItemID: fmt.Appendf(nil, "iso-healthy-hot-%d", h.stepNum), GroupID: gidMixed,
		AtMS: base + 100, Payload: h.makePay("healthy-hot:", 512),
	})
	if err != nil {
		h.t.Fatalf("seed=%d %s: enqueue healthyHot: %v", h.seed, tag, err)
	}

	// B5-1: Duplicate enqueue of lost job returns ErrDuplicateItem (never ErrColdSegmentMissing!).
	if _, err := h.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: isoPtr, ItemID: lostUnleasedID, GroupID: gidMixed,
		AtMS: base + fuzzDirectLead + 30_000, Payload: []byte("dup"),
	}); !errors.Is(err, queue.ErrDuplicateItem) {
		h.t.Fatalf("seed=%d %s: B5 dup Enqueue(lost) = %v, want ErrDuplicateItem", h.seed, tag, err)
	}

	// B5-2: MutateItemByID(reschedule) on lost job returns ErrColdSegmentMissing without corrupting ColdCount.
	_, coldBefore, _, _, _, _ := h.part.PointerCounts(isoPtr)
	if err := h.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
		ItemIDHash: uResp.ItemKey, Pointer: &isoPtr, HasAtMS: true, NewAtMS: base + fuzzDirectLead + 40_000,
	}); !errors.Is(err, ErrColdSegmentMissing) {
		h.t.Fatalf("seed=%d %s: B5 MutateItemByID(reschedule lost) = %v, want ErrColdSegmentMissing", h.seed, tag, err)
	}
	_, coldAfter, _, _, _, _ := h.part.PointerCounts(isoPtr)
	if coldAfter != coldBefore {
		h.t.Fatalf("seed=%d %s: B5 ColdCount changed after failed MutateItemByID: %d -> %d", h.seed, tag, coldBefore, coldAfter)
	}

	// B5-3: ItemsByGroup isolates lost items and returns healthy items in gidMixed,
	// while returning ErrColdSegmentMissing for gidOnlyLost!
	mixedResp, err := h.part.ItemsByGroup(ctx, gidMixed)
	if err != nil {
		h.t.Fatalf("seed=%d %s: B5 ItemsByGroup(gidMixed) failed: %v", h.seed, tag, err)
	}
	if len(mixedResp.Items) < 2 {
		h.t.Fatalf("seed=%d %s: B5 ItemsByGroup(gidMixed) expected >=2 healthy items, got %d", h.seed, tag, len(mixedResp.Items))
	}
	if _, err := h.part.ItemsByGroup(ctx, gidOnlyLost); !errors.Is(err, ErrColdSegmentMissing) {
		h.t.Fatalf("seed=%d %s: B5 ItemsByGroup(gidOnlyLost) = %v, want ErrColdSegmentMissing", h.seed, tag, err)
	}

	// A7: Advance clock past lostLeased TTL -> Scavenge ends expired lease cleanly in-place!
	h.clk.Advance(5 * time.Second)
	if _, err := h.part.Scavenge(ctx, queue.ScavengeReq{MaxItems: 100_000}); err != nil {
		h.t.Fatalf("seed=%d %s: A7 Scavenge: %v", h.seed, tag, err)
	}
	// Sync oracle lease expiry for other pointers too!
	now := h.clk.NowMS()
	for _, it := range h.oracle {
		if it.leased && it.expiresMS <= now {
			if !it.prov {
				it.atMS = now
			}
			it.leased = false
			it.prov = false
		}
	}
	if h.part.inProg.Contains(lResp.ItemKey) {
		h.t.Fatalf("seed=%d %s: A7 Scavenge failed to end expired lease of lost job", h.seed, tag)
	}

	// B5-4: ClaimBatch skips all lost jobs and delivers BOTH healthy jobs cleanly!
	delivered := make(map[queue.ItemKey]bool)
	for range 4 {
		cl, cerr := h.part.ClaimBatch(ctx, ClaimBatchReq{
			Pointer: isoPtr, MaxItems: 4, LookaheadMS: fuzzDirectLead + 30_000, LeaseTTLMS: 30_000, ClientID: "b5-w",
		})
		if errors.Is(cerr, ErrColdSegmentMissing) {
			break
		}
		if cerr != nil {
			h.t.Fatalf("seed=%d %s: B5 ClaimBatch healthy behind lost: %v", h.seed, tag, cerr)
		}
		for _, it := range cl.Items {
			delivered[it.ItemKey] = true
			if err := h.part.AckLease(ctx, AckLeaseReq{ItemKey: it.ItemKey, Token: it.Token, ClientID: "b5-w"}); err != nil {
				h.t.Fatalf("seed=%d %s: AckLease healthy: %v", h.seed, tag, err)
			}
		}
	}
	if !delivered[healthyHot.ItemKey] || !delivered[healthyCold.ItemKey] {
		h.t.Fatalf("seed=%d %s: B5 did not deliver both healthy jobs behind lost segment: got=%v", h.seed, tag, delivered)
	}

	// B4: Cancel/Delete all 3 lost jobs (both with & without itemPtrHint!) cleanly!
	if err := h.part.CancelItem(ctx, queue.CancelItemReq{Pointer: isoPtr, ItemIDHash: uResp.ItemKey}); err != nil {
		h.t.Fatalf("seed=%d %s: B4 CancelItem(lostUnleased): %v", h.seed, tag, err)
	}
	h.part.itemPtrHint.Delete(lResp.ItemKey)
	if err := h.part.MutateItemByID(ctx, queue.MutateItemByIDReq{ItemIDHash: lResp.ItemKey, Delete: true}); err != nil {
		h.t.Fatalf("seed=%d %s: B4 MutateItemByID(Delete lostLeased without hint): %v", h.seed, tag, err)
	}
	h.part.itemPtrHint.Delete(onlyResp.ItemKey)
	if err := h.part.CancelItem(ctx, queue.CancelItemReq{ItemIDHash: onlyResp.ItemKey}); err != nil {
		h.t.Fatalf("seed=%d %s: B4 CancelItem(lostOnly without hint): %v", h.seed, tag, err)
	}
	// isoPtr must now be completely empty and released!
	if _, exists := h.part.LookupQueueID(isoPtr); exists {
		h.t.Fatalf("seed=%d %s: B4 expected isoPtr descriptor released after canceling all lost jobs", h.seed, tag)
	}
}

// TestQueueFuzz_ExtendedOpFamiliesCrashFuzzer explicitly fuzzes Singleton,
// CommitLease + ErrArenaFull elastic spill & duplicate rollback, seenRing
// (IdempotencyTTLMS) across crash/replay/clock advance, PauseScope/UnpauseScope,
// ParkBucket/WakeGroup, WithFIFOFunc (Sequential=true / PointerFlagFIFO),
// transient ENOSPC injection, and missing-segment B4/B5/A7 isolation combined
// with Single-Cut crashes, low-memory double crashes, and GC.
func TestQueueFuzz_ExtendedOpFamiliesCrashFuzzer(t *testing.T) {
	seeds := sfuzz2EnvInt("QV2_SFUZZ2_SEEDS", 8)
	steps := sfuzz2EnvInt("QV2_SFUZZ2_STEPS", 75)
	if lockrank.Enabled {
		seeds = sfuzz2EnvInt("QV2_SFUZZ2_SEEDS", 4)
		steps = sfuzz2EnvInt("QV2_SFUZZ2_STEPS", 40)
	}

	modes := []struct {
		name string
		mode sim.PowerLossMode
	}{
		{"dropall", sim.PowerLossDropAll},
		{"reorder", sim.PowerLossReorderSubset},
	}

	for s := 0; s < seeds; s++ {
		seed := int64(4001 + s)
		m := modes[s%len(modes)]
		t.Run(fmt.Sprintf("seed_%02d_%s", seed, m.name), func(t *testing.T) {
			t.Parallel()
			h := newSFuzz2ExtHarness(t, seed, m.mode)
			ctx := h.ctx

			// Guarantee FIFO pointer is opted in early via Sequential=true (WithFIFOFunc).
			fifoOptedIn := false
			ranMissingSeg := false
			ranENOSPC := false
			ranErrArenaFull := false
			ranDupRollback := false

			for step := 1; step <= steps; step++ {
				h.stepNum = step
				now := h.clk.NowMS()
				op := h.rng.Intn(100)
				if h.trace {
					t.Logf("[seed=%d step=%d] op=%d now=%d liveOracle=%d", seed, step, op, now, len(h.oracle))
				}

				switch {
				case op < 20: // Enqueue with Singleton / FIFO / FinalizeOnEmpty / hot+cold
					h.nextItemSeq++
					ptr := h.ptrs[h.rng.Intn(len(h.ptrs))]
					h.nextGroupSeq++
					gid := makeGroupID(now, h.nextGroupSeq)
					atMS := now + int64(h.rng.Intn(2_000))
					if h.rng.Intn(2) == 0 {
						atMS = now + fuzzDirectLead + int64(1_000+h.rng.Intn(25_000))
					}
					req := queue.EnqueueReq{
						Pointer: ptr,
						ItemID:  fmt.Appendf(nil, "ext-%d-%05d", seed, h.nextItemSeq),
						GroupID: gid,
						AtMS:    atMS,
						Payload: h.makePay(fmt.Sprintf("ext:%d:", h.nextItemSeq), 512+h.rng.Intn(1500)),
					}
					if ptr == h.fifoPtr {
						if !fifoOptedIn {
							req.Sequential = true
							fifoOptedIn = true
						} else if h.rng.Intn(3) == 0 {
							// Exercise PointerFlagFIFO and Sequential=false inheritance!
							req.PointerFlags = queue.PointerFlagFIFO
						}
					}
					if h.rng.Intn(3) == 0 {
						sk := h.singKeys[h.rng.Intn(2)]
						if ptr.Scope.L4 == h.ptrs[2].Scope.L4 {
							sk = h.singKeys[2+h.rng.Intn(2)]
						}
						req.HasSingletonKey = true
						req.TrackSingleton = true
						req.SingletonKeyHash = sk.key
						if h.rng.Intn(2) == 0 {
							req.FinalizeOnEmpty = true
						}
						existingOwner, hasOwner, gerr := h.part.GetSingletonRunID(sk.l4, sk.key)
						if gerr != nil {
							t.Fatalf("seed=%d step=%d GetSingletonRunID: %v", seed, step, gerr)
						}
						resp, err := h.part.Enqueue(ctx, req)
						if hasOwner && existingOwner != gid {
							if !errors.Is(err, queue.ErrSingletonExists) {
								t.Fatalf("seed=%d step=%d expected ErrSingletonExists (owner=%x), got %v", seed, step, existingOwner[:4], err)
							}
						} else {
							if err != nil {
								t.Fatalf("seed=%d step=%d singleton Enqueue: %v", seed, step, err)
							}
							h.oracleOnEnqueue(req, uint64(resp.Seq))
							gotOwner, gotHas, _ := h.part.GetSingletonRunID(sk.l4, sk.key)
							if !gotHas || gotOwner != gid {
								t.Fatalf("seed=%d step=%d GetSingletonRunID after enqueue = (%x,%v), want (%x,true)", seed, step, gotOwner[:4], gotHas, gid[:4])
							}
						}
					} else {
						resp, err := h.part.Enqueue(ctx, req)
						if err != nil {
							t.Fatalf("seed=%d step=%d Enqueue: %v", seed, step, err)
						}
						h.oracleOnEnqueue(req, uint64(resp.Seq))
					}

				case op < 30: // seenRing (IdempotencyTTLMS) verification: before expiry -> ErrIdempotentDuplicate, after expiry -> succeeds!
					var keys []queue.ItemKey
					for k := range h.seenExpiry {
						keys = append(keys, k)
					}
					if len(keys) > 0 {
						slices.SortFunc(keys, func(a, b queue.ItemKey) int { return a.Compare(b) })
						k := keys[h.rng.Intn(len(keys))]
						expSec := h.seenExpiry[k]
						req := h.seenIDByKey[k]
						req.AtMS = now + int64(h.rng.Intn(2_000))
						h.nextGroupSeq++
						req.GroupID = makeGroupID(now, h.nextGroupSeq)
						nowSec := msToSec(now)
						resp, err := h.part.Enqueue(ctx, req)
						if nowSec < expSec {
							if !errors.Is(err, queue.ErrIdempotentDuplicate) {
								t.Fatalf("seed=%d step=%d seenRing re-enqueue BEFORE expiry (nowSec=%d < expSec=%d): got %v, want ErrIdempotentDuplicate",
									seed, step, nowSec, expSec, err)
							}
						} else {
							if err != nil {
								t.Fatalf("seed=%d step=%d seenRing re-enqueue AFTER expiry (nowSec=%d >= expSec=%d): got %v, want nil",
									seed, step, nowSec, expSec, err)
							}
							delete(h.seenExpiry, k)
							delete(h.seenIDByKey, k)
							h.oracleOnEnqueue(req, uint64(resp.Seq))
						}
					}

				case op < 45: // ClaimBatch (verifying ParkBucket & FIFO head exclusivity!)
					ptr := h.allPtrs[h.rng.Intn(len(h.allPtrs))]
					if it := h.pickOracle(func(it *fuzzOracleItem) bool { return !it.leased }); it != nil && h.rng.Intn(3) > 0 {
						ptr = it.ptr
					}
					prov := !queue.IsFinalizePointer(ptr) && h.rng.Intn(5) == 0
					cl, err := h.part.ClaimBatch(ctx, ClaimBatchReq{
						Pointer:     ptr,
						MaxItems:    4,
						LookaheadMS: []int64{0, 5_000, 120_000}[h.rng.Intn(3)],
						LeaseTTLMS:  4_000,
						Provisional: prov,
						ClientID:    "w1",
					})
					if err != nil {
						t.Fatalf("seed=%d step=%d ClaimBatch: %v", seed, step, err)
					}
					// Verify ParkBucket enforcement (finalize pointers are immune!).
					if !queue.IsFinalizePointer(ptr) {
						if wakeAt, parked := h.parkWakeAt[ptr]; parked && now < wakeAt {
							if len(cl.Items) != 0 {
								t.Fatalf("seed=%d step=%d ClaimBatch claimed %d items from parked pointer (now=%d < wakeAt=%d)",
									seed, step, len(cl.Items), now, wakeAt)
							}
						}
					}
					// Verify WithFIFOFunc / FIFO head exclusivity!
					if ptr == h.fifoPtr && fifoOptedIn && h.part.tracker.isFIFO(h.fifoPtr) {
						if len(cl.Items) > 1 {
							t.Fatalf("seed=%d step=%d FIFO pointer returned %d items (>1)!", seed, step, len(cl.Items))
						}
						if len(cl.Items) == 1 {
							// Overlapping claim MUST return 0 items while head is leased!
							overlap, oerr := h.part.ClaimBatch(ctx, ClaimBatchReq{
								Pointer:     h.fifoPtr,
								MaxItems:    4,
								LookaheadMS: 120_000,
								LeaseTTLMS:  4_000,
								ClientID:    "w-overlap",
							})
							if oerr != nil {
								t.Fatalf("seed=%d step=%d FIFO overlap ClaimBatch: %v", seed, step, oerr)
							}
							if len(overlap.Items) != 0 {
								t.Fatalf("seed=%d step=%d FIFO pointer allowed overlapping claim (%d items)!", seed, step, len(overlap.Items))
							}
						}
					}
					for _, got := range cl.Items {
						if it := h.oracle[got.ItemKey]; it != nil {
							if !bytes.Equal(got.Payload, it.payload) {
								t.Fatalf("seed=%d step=%d ClaimBatch payload mismatch for %s", seed, step, got.ItemID)
							}
							it.leased = true
							it.prov = got.Provisional
							it.token = got.Token
							it.expiresMS = got.LeaseExpiresAtMS
						}
					}

				case op < 55: // AckLease with IdempotencyTTLMS (populating seenRing!)
					it := h.pickOracle(func(it *fuzzOracleItem) bool { return it.leased && !it.prov && !it.isFinalize })
					if it != nil {
						ttlMS := int64(8_000 + h.rng.Intn(12_000))
						err := h.part.AckLease(ctx, AckLeaseReq{
							ItemKey:          it.itemKey,
							Token:            it.token,
							ClientID:         "w1",
							IdempotencyTTLMS: ttlMS,
						})
						if err == nil {
							delete(h.oracle, it.itemKey)
							h.recordSeen(it, now, ttlMS)
						} else if it.expiresMS > now {
							t.Fatalf("seed=%d step=%d AckLease: %v", seed, step, err)
						}
					}

				case op < 65: // CommitLease: ErrArenaFull elastic cold spill OR duplicate rollback!
					it := h.pickOracle(func(it *fuzzOracleItem) bool { return it.leased && !it.prov && !it.isFinalize })
					if it != nil && it.expiresMS > now {
						if h.rng.Intn(2) == 0 {
							// Mode A: Duplicate rollback — include an existing live item ID as 2nd successor!
							dup := h.pickOracle(func(o *fuzzOracleItem) bool { return o.itemKey != it.itemKey && !o.isFinalize })
							if dup != nil {
								liveBefore := h.part.Arena().Stats().LiveItems
								h.nextItemSeq++
								_, cerr := h.part.CommitLease(ctx, CommitLeaseReq{
									Ack: AckLeaseReq{ItemKey: it.itemKey, Token: it.token, ClientID: "w1"},
									Next: []queue.EnqueueReq{
										{
											Pointer: it.ptr,
											ItemID:  fmt.Appendf(nil, "cl-aborted-%d-%d", seed, h.nextItemSeq),
											GroupID: it.groupID,
											AtMS:    now,
											Payload: h.makePay("aborted:", 1024),
										},
										{
											Pointer: dup.ptr,
											ItemID:  bytes.Clone(dup.itemID),
											GroupID: dup.groupID,
											AtMS:    now,
											Payload: []byte("dup"),
										},
									},
								})
								if !errors.Is(cerr, queue.ErrDuplicateItem) {
									t.Fatalf("seed=%d step=%d CommitLease dup rollback got %v, want ErrDuplicateItem", seed, step, cerr)
								}
								if !h.part.inProg.Contains(it.itemKey) {
									t.Fatalf("seed=%d step=%d CommitLease dup rollback dropped acked lease!", seed, step)
								}
								if h.part.Arena().Stats().LiveItems != liveBefore {
									t.Fatalf("seed=%d step=%d CommitLease dup rollback leaked Arena items: %d -> %d",
										seed, step, liveBefore, h.part.Arena().Stats().LiveItems)
								}
								ranDupRollback = true
							}
						} else {
							// Mode B: ErrArenaFull elastic cold spill! Fill Arena slack temporarily with 2x28KiB successors.
							h.nextItemSeq++
							s1ID := fmt.Appendf(nil, "cl-big1-%d-%d", seed, h.nextItemSeq)
							h.nextItemSeq++
							s2ID := fmt.Appendf(nil, "cl-big2-%d-%d", seed, h.nextItemSeq)
							bigPay := h.makePay(fmt.Sprintf("big:%d:", step), 28<<10)
							ttlMS := int64(10_000)
							s1 := queue.EnqueueReq{Pointer: it.ptr, ItemID: s1ID, GroupID: it.groupID, AtMS: now, Payload: bigPay}
							s2 := queue.EnqueueReq{Pointer: it.ptr, ItemID: s2ID, GroupID: it.groupID, AtMS: now + 10, Payload: bytes.Clone(bigPay)}
							resps, cerr := h.part.CommitLease(ctx, CommitLeaseReq{
								Ack:  AckLeaseReq{ItemKey: it.itemKey, Token: it.token, ClientID: "w1", IdempotencyTTLMS: ttlMS},
								Next: []queue.EnqueueReq{s1, s2},
							})
							if cerr != nil {
								t.Fatalf("seed=%d step=%d CommitLease elastic spill: %v", seed, step, cerr)
							}
							delete(h.oracle, it.itemKey)
							h.recordSeen(it, now, ttlMS)
							h.oracleOnEnqueue(s1, uint64(resps[0].Seq))
							h.oracleOnEnqueue(s2, uint64(resps[1].Seq))
							ranErrArenaFull = true
						}
					}

				case op < 74: // PauseScope / UnpauseScope & ParkBucket / WakeGroup / UnparkExpired
					switch h.rng.Intn(5) {
					case 0:
						l4 := h.ptrs[h.rng.Intn(len(h.ptrs))].Scope.L4
						h.pauseVer++
						if err := h.part.PauseScope(ctx, queue.PauseScopeReq{Level: queue.ScopeLevelL4, ScopeID: l4, Version: h.pauseVer}); err != nil {
							t.Fatalf("seed=%d step=%d PauseScope: %v", seed, step, err)
						}
						h.pausedL4[l4] = true
						// Stale-version UnpauseScope must be ignored cleanly.
						if h.pauseVer > 1 {
							_ = h.part.UnpauseScope(ctx, queue.PauseScopeReq{Level: queue.ScopeLevelL4, ScopeID: l4, Version: h.pauseVer - 1})
						}
					case 1:
						l4 := h.ptrs[h.rng.Intn(len(h.ptrs))].Scope.L4
						h.pauseVer++
						if err := h.part.UnpauseScope(ctx, queue.PauseScopeReq{Level: queue.ScopeLevelL4, ScopeID: l4, Version: h.pauseVer}); err != nil {
							t.Fatalf("seed=%d step=%d UnpauseScope: %v", seed, step, err)
						}
						h.pausedL4[l4] = false
					case 2:
						ptr := h.ptrs[h.rng.Intn(len(h.ptrs))]
						ttl := int64(500 + h.rng.Intn(4_000))
						if err := h.part.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptr, TTLMS: ttl}); err != nil {
							t.Fatalf("seed=%d step=%d ParkBucket: %v", seed, step, err)
						}
						h.parkWakeAt[ptr] = now + ttl
					case 3:
						ptr := h.ptrs[h.rng.Intn(len(h.ptrs))]
						if h.rng.Intn(2) == 0 {
							if err := h.part.WakeGroup(ctx, queue.WakeGroupReq{Pointer: &ptr}); err != nil {
								t.Fatalf("seed=%d step=%d WakeGroup(ptr): %v", seed, step, err)
							}
							delete(h.parkWakeAt, ptr)
						} else {
							if err := h.part.WakeGroup(ctx, queue.WakeGroupReq{GroupScope: ptr.Scope.L4}); err != nil {
								t.Fatalf("seed=%d step=%d WakeGroup(scope): %v", seed, step, err)
							}
							for p2 := range h.parkWakeAt {
								if p2.Scope.L4 == ptr.Scope.L4 {
									delete(h.parkWakeAt, p2)
								}
							}
						}
					case 4:
						if _, _, err := h.part.UnparkExpiredLimit(ctx, now, 64); err != nil {
							t.Fatalf("seed=%d step=%d UnparkExpiredLimit: %v", seed, step, err)
						}
						for p2, wakeAt := range h.parkWakeAt {
							if wakeAt <= now {
								delete(h.parkWakeAt, p2)
							}
						}
					}

				case op < 80: // ReleaseSingleton / CancelGroup / MutateItemByID(Delete + IdempotencyTTLMS)
					switch h.rng.Intn(3) {
					case 0:
						sk := h.singKeys[h.rng.Intn(len(h.singKeys))]
						_, _, err := h.part.ReleaseSingleton(ctx, queue.ReleaseSingletonReq{ScopeL4: sk.l4, KeyHash: sk.key})
						if err != nil {
							t.Fatalf("seed=%d step=%d ReleaseSingleton: %v", seed, step, err)
						}
					case 1:
						it := h.pickOracle(func(it *fuzzOracleItem) bool { return !it.leased && !it.isFinalize })
						if it != nil {
							ttlMS := int64(10_000)
							if err := h.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
								ItemIDHash:       it.itemKey,
								Pointer:          &it.ptr,
								UnleasedOnly:     true,
								Delete:           true,
								IdempotencyTTLMS: ttlMS,
							}); err != nil {
								t.Fatalf("seed=%d step=%d MutateItemByID(Delete+TTL): %v", seed, step, err)
							}
							delete(h.oracle, it.itemKey)
							h.recordSeen(it, now, ttlMS)
						}
					case 2:
						if it := h.pickOracle(func(it *fuzzOracleItem) bool { return !it.isFinalize }); it != nil {
							if err := h.part.CancelGroup(ctx, queue.CancelGroupReq{GroupID: it.groupID}); err != nil {
								t.Fatalf("seed=%d step=%d CancelGroup: %v", seed, step, err)
							}
							for _, o := range h.sortedOracle(func(o *fuzzOracleItem) bool { return !o.isFinalize && o.groupID == it.groupID }) {
								delete(h.oracle, o.itemKey)
							}
						}
					}

				case op < 86: // Clock advance + Scavenge + GC
					h.clk.Advance(time.Duration(3_000+h.rng.Intn(7_000)) * time.Millisecond)
					now = h.clk.NowMS()
					if _, err := h.part.Scavenge(ctx, queue.ScavengeReq{MaxItems: 100_000}); err != nil {
						t.Fatalf("seed=%d step=%d Scavenge: %v", seed, step, err)
					}
					for _, it := range h.oracle {
						if it.leased && it.expiresMS <= now {
							if !it.prov {
								it.atMS = now
							}
							it.leased = false
							it.prov = false
						}
					}
					if h.rng.Intn(2) == 0 {
						_ = h.cstore.FlushAndSeal(ctx)
						if _, err := h.cstore.RunMaintenanceGC(ctx, coldstore.MaintenanceGCConfig{
							RelocateLiveRatio: 0.99, MaxRelocateSegments: 8, SealIdleAge: time.Second,
						}); err != nil {
							t.Fatalf("seed=%d step=%d RunMaintenanceGC: %v", seed, step, err)
						}
					}

				case op < 91: // Transient ENOSPC fault injection on Checkpoint -> clear -> live retry!
					ckptBefore := h.part.CheckpointSeq()
					h.fs.InjectWriteError(sim.ErrNoSpace, 1)
					_, err := h.part.Checkpoint(ctx)
					h.fs.ClearFaults()
					if err != nil {
						if !errors.Is(err, sim.ErrNoSpace) {
							t.Fatalf("seed=%d step=%d ENOSPC Checkpoint unexpected err=%v", seed, step, err)
						}
						if h.part.CheckpointSeq() != ckptBefore {
							t.Fatalf("seed=%d step=%d ENOSPC Checkpoint advanced CheckpointSeq: %d -> %d",
								seed, step, ckptBefore, h.part.CheckpointSeq())
						}
						ranENOSPC = true
					}
					// Live retry after ENOSPC clears MUST succeed cleanly!
					if _, rerr := h.part.Checkpoint(ctx); rerr != nil {
						t.Fatalf("seed=%d step=%d live retry Checkpoint after ENOSPC: %v", seed, step, rerr)
					}

				case op < 94 && !ranMissingSeg: // Missing-segment B4/B5/A7 isolation phase!
					h.runMissingSegmentIsolationPhase(fmt.Sprintf("step%d-missing-seg", step))
					ranMissingSeg = true

				default: // Single-Cut crash / mid-cut crash / low-memory double crash!
					h.crashAndReopen(h.rng.Intn(3) == 0, h.rng.Intn(2) == 0, h.rng.Intn(2) == 0, fmt.Sprintf("step%d-crash", step))
				}

				sfuzz2AssertRawStorageAndMeta(t, ctx, h.rawIdx, h.part, h.cstore, h.allPtrs, fuzzPhaseSteady, true, false, fmt.Sprintf("step%d", step))
			}

			// Guarantee missing-segment B4/B5/A7 isolation runs at least once per seed!
			if !ranMissingSeg {
				h.runMissingSegmentIsolationPhase("final-missing-seg")
			}
			// Guarantee ENOSPC injection runs at least once per seed!
			if !ranENOSPC {
				// Enqueue a cold item so Checkpoint has real disk I/O to hit ENOSPC on.
				h.nextItemSeq++
				h.nextGroupSeq++
				req := queue.EnqueueReq{
					Pointer: h.ptrs[0],
					ItemID:  fmt.Appendf(nil, "enospc-probe-%d", seed),
					GroupID: makeGroupID(h.clk.NowMS(), h.nextGroupSeq),
					AtMS:    h.clk.NowMS() + fuzzDirectLead + 5_000,
					Payload: h.makePay("enospc:", 1024),
				}
				if resp, err := h.part.Enqueue(ctx, req); err == nil {
					h.oracleOnEnqueue(req, uint64(resp.Seq))
				}
				h.fs.InjectWriteError(sim.ErrNoSpace, 1)
				_, err := h.part.Checkpoint(ctx)
				h.fs.ClearFaults()
				if err != nil && !errors.Is(err, sim.ErrNoSpace) {
					t.Fatalf("seed=%d final ENOSPC unexpected err: %v", seed, err)
				}
				if _, err := h.part.Checkpoint(ctx); err != nil {
					t.Fatalf("seed=%d final ENOSPC retry Checkpoint: %v", seed, err)
				}
			}
			// Guarantee seenRing (IdempotencyTTLMS) across crash/replay + TTL expiry runs on every seed!
			{
				ttlMS := int64(15_000)
				h.nextItemSeq++
				h.nextGroupSeq++
				seenID := fmt.Appendf(nil, "seen-crash-%d", seed)
				seenPtr := h.ptrs[0]
				_ = h.part.WakeGroup(ctx, queue.WakeGroupReq{Pointer: &seenPtr})
				delete(h.parkWakeAt, seenPtr)
				enqReq := queue.EnqueueReq{
					Pointer: seenPtr,
					ItemID:  seenID,
					GroupID: makeGroupID(h.clk.NowMS(), h.nextGroupSeq),
					AtMS:    h.clk.NowMS(),
					Payload: h.makePay("seen-crash:", 512),
				}
				if _, err := h.part.Enqueue(ctx, enqReq); err != nil {
					t.Fatalf("seed=%d seen-crash Enqueue: %v", seed, err)
				}
				cl, err := h.part.ClaimBatch(ctx, ClaimBatchReq{
					Pointer: seenPtr, MaxItems: 16, LeaseTTLMS: 10_000, ClientID: "seen-w",
				})
				if err != nil {
					t.Fatalf("seed=%d seen-crash ClaimBatch: %v", seed, err)
				}
				var ackedSeen bool
				for _, it := range cl.Items {
					if bytes.Equal(it.ItemID, seenID) {
						if err := h.part.AckLease(ctx, AckLeaseReq{
							ItemKey: it.ItemKey, Token: it.Token, ClientID: "seen-w", IdempotencyTTLMS: ttlMS,
						}); err != nil {
							t.Fatalf("seed=%d seen-crash AckLease: %v", seed, err)
						}
						ackedSeen = true
					} else {
						// Return other claimed items cleanly via UnclaimAndPark (TTL=0).
						_ = h.part.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
							Pointer: seenPtr,
							Items:   []queue.AckLeaseReq{{ItemIDHash: it.ItemKey, LeaseToken: it.Token.Token, LogicalToken: it.Token, ClientID: "seen-w"}},
						})
					}
				}
				if ackedSeen {
					// Crash + reopen + replay WAL (without Checkpoint!), verify ErrIdempotentDuplicate survives!
					h.crashAndReopen(false, false, false, "seen-crash-verify")
					if _, err := h.part.Enqueue(ctx, enqReq); !errors.Is(err, queue.ErrIdempotentDuplicate) {
						t.Fatalf("seed=%d seen-crash re-enqueue after crash+replay: got %v, want ErrIdempotentDuplicate", seed, err)
					}
					// Advance replicated clock past TTL -> re-enqueue MUST succeed!
					h.clk.Advance(time.Duration(ttlMS+3_000) * time.Millisecond)
					if err := h.part.WakeGroup(ctx, queue.WakeGroupReq{}); err != nil {
						t.Fatalf("seed=%d seen-crash clock advance: %v", seed, err)
					}
					enqReq.AtMS = h.clk.NowMS()
					if _, err := h.part.Enqueue(ctx, enqReq); err != nil {
						t.Fatalf("seed=%d seen-crash re-enqueue after TTL expiry: got %v, want nil", seed, err)
					}
				}
			}

			// Guarantee CommitLease ErrArenaFull elastic spill + duplicate rollback ran on every seed!
			if !ranErrArenaFull || !ranDupRollback {
				clPtr := h.ptrs[2]
				_ = h.part.WakeGroup(ctx, queue.WakeGroupReq{Pointer: &clPtr})
				delete(h.parkWakeAt, clPtr)
				h.nextItemSeq++
				h.nextGroupSeq++
				gid := makeGroupID(h.clk.NowMS(), h.nextGroupSeq)
				pID := fmt.Appendf(nil, "cl-guard-p-%d", seed)
				dupID := fmt.Appendf(nil, "cl-guard-dup-%d", seed)
				_, err := h.part.Enqueue(ctx, queue.EnqueueReq{Pointer: clPtr, ItemID: pID, GroupID: gid, AtMS: h.clk.NowMS(), Payload: h.makePay("p:", 28<<10)})
				if err != nil {
					t.Fatalf("seed=%d cl-guard Enqueue P: %v", seed, err)
				}
				_, err = h.part.Enqueue(ctx, queue.EnqueueReq{Pointer: clPtr, ItemID: dupID, GroupID: gid, AtMS: h.clk.NowMS() + 5_000, Payload: []byte("dup")})
				if err != nil {
					t.Fatalf("seed=%d cl-guard Enqueue dup: %v", seed, err)
				}
				cl, err := h.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: clPtr, MaxItems: 16, LeaseTTLMS: 30_000, ClientID: "cl-g"})
				if err != nil {
					t.Fatalf("seed=%d cl-guard ClaimBatch: %v", seed, err)
				}
				for _, it := range cl.Items {
					if bytes.Equal(it.ItemID, pID) {
						liveBefore := h.part.Arena().Stats().LiveItems
						_, derr := h.part.CommitLease(ctx, CommitLeaseReq{
							Ack: AckLeaseReq{ItemKey: it.ItemKey, Token: it.Token, ClientID: "cl-g"},
							Next: []queue.EnqueueReq{
								{Pointer: clPtr, ItemID: fmt.Appendf(nil, "cl-g-abort-%d", seed), GroupID: gid, AtMS: h.clk.NowMS(), Payload: h.makePay("ab:", 1024)},
								{Pointer: clPtr, ItemID: dupID, GroupID: gid, AtMS: h.clk.NowMS(), Payload: []byte("dup")},
							},
						})
						if !errors.Is(derr, queue.ErrDuplicateItem) {
							t.Fatalf("seed=%d cl-guard dup rollback got %v, want ErrDuplicateItem", seed, derr)
						}
						if h.part.Arena().Stats().LiveItems != liveBefore {
							t.Fatalf("seed=%d cl-guard dup rollback leaked Arena items", seed)
						}
						// Elastic ErrArenaFull spill with 2x28KiB successors on 64KiB Arena!
						big := h.makePay("cl-g-big:", 28<<10)
						resps, serr := h.part.CommitLease(ctx, CommitLeaseReq{
							Ack: AckLeaseReq{ItemKey: it.ItemKey, Token: it.Token, ClientID: "cl-g"},
							Next: []queue.EnqueueReq{
								{Pointer: clPtr, ItemID: fmt.Appendf(nil, "cl-g-s1-%d", seed), GroupID: gid, AtMS: h.clk.NowMS(), Payload: big},
								{Pointer: clPtr, ItemID: fmt.Appendf(nil, "cl-g-s2-%d", seed), GroupID: gid, AtMS: h.clk.NowMS() + 10, Payload: bytes.Clone(big)},
							},
						})
						if serr != nil || len(resps) != 2 {
							t.Fatalf("seed=%d cl-guard elastic CommitLease: resps=%d err=%v", seed, len(resps), serr)
						}
					} else {
						_ = h.part.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
							Pointer: clPtr,
							Items:   []queue.AckLeaseReq{{ItemIDHash: it.ItemKey, LeaseToken: it.Token.Token, LogicalToken: it.Token, ClientID: "cl-g"}},
						})
					}
				}
			}

			// Full end-of-seed drain: unpause all scopes, wake all buckets, advance
			// replicated clock past TTLs, drain all live + finalize items, checkpoint + GC!
			for l4 := range h.pausedL4 {
				h.pauseVer++
				if err := h.part.UnpauseScope(ctx, queue.PauseScopeReq{Level: queue.ScopeLevelL4, ScopeID: l4, Version: h.pauseVer}); err != nil {
					t.Fatalf("seed=%d drain UnpauseScope: %v", seed, err)
				}
			}
			for _, ptr := range h.ptrs {
				if err := h.part.WakeGroup(ctx, queue.WakeGroupReq{Pointer: &ptr}); err != nil {
					t.Fatalf("seed=%d drain WakeGroup: %v", seed, err)
				}
			}
			h.clk.Advance(20 * time.Minute)
			for {
				sc, err := h.part.Scavenge(ctx, queue.ScavengeReq{MaxItems: 256})
				if err != nil {
					t.Fatalf("seed=%d drain Scavenge: %v", seed, err)
				}
				if sc.Requeued == 0 && sc.DroppedCanceled == 0 && sc.ScavengeDropped == 0 {
					break
				}
			}
			for round := 0; round < 32; round++ {
				claimedAny := false
				for _, ptr := range h.allPtrs {
					for {
						cl, err := h.part.ClaimBatch(ctx, ClaimBatchReq{
							Pointer: ptr, MaxItems: 32, LeaseTTLMS: 60_000, ClientID: "drain",
						})
						if err != nil {
							t.Fatalf("seed=%d drain ClaimBatch: %v", seed, err)
						}
						if len(cl.Items) == 0 {
							break
						}
						claimedAny = true
						for _, it := range cl.Items {
							if err := h.part.AckLease(ctx, AckLeaseReq{
								ItemKey: it.ItemKey, Token: it.Token, ClientID: "drain",
							}); err != nil {
								t.Fatalf("seed=%d drain AckLease: %v", seed, err)
							}
						}
					}
				}
				if !claimedAny {
					break
				}
			}
			for _, sk := range h.singKeys {
				_, _, _ = h.part.ReleaseSingleton(ctx, queue.ReleaseSingletonReq{ScopeL4: sk.l4, KeyHash: sk.key})
			}

			// Advance replicated clock past defaultFIFOIdleTTLSec (30m) + seenRing TTL!
			h.clk.Advance(35 * time.Minute)
			if err := h.part.WakeGroup(ctx, queue.WakeGroupReq{}); err != nil {
				t.Fatalf("seed=%d drain clock advance WakeGroup: %v", seed, err)
			}
			h.part.seen.Prune(msToSec(h.clk.NowMS()))

			sfuzz2RunMaintenanceDrainGC(t, ctx, h.clk, h.part, h.cstore, fmt.Sprintf("seed=%d/ext-drain", seed))
			sfuzz2AssertRawStorageAndMeta(t, ctx, h.rawIdx, h.part, h.cstore, h.allPtrs, fuzzPhasePostCheckpoint, true, false, fmt.Sprintf("seed=%d/ext-final", seed))
			sfuzz2AssertPostDrainBaseline(t, h.rawIdx, h.part, h.cstore, h.clog, fmt.Sprintf("seed=%d/ext", seed))
		})
	}
}
