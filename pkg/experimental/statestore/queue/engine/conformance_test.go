package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand"
	"sort"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// ============================================================================
// Reference Ground-Truth Differential Oracle + FDB-Style Quiescence Checker
// ============================================================================

type oracleItem struct {
	Pointer          queue.PointerKey
	ItemID           []byte
	ItemIDHash       queue.ItemKey
	GroupID          [16]byte
	AtMS             int64
	EnqueueLSN       uint64
	Flags            uint16
	Payload          []byte
	Attempt          uint32
	ScavengeCount    uint32
	InProg           bool
	LeaseToken       uint64
	LeaseExpiresAtMS int64
	Provisional      bool
}

type oracleModel struct {
	items          map[queue.ItemKey]*oracleItem
	canceledGroups map[[16]byte]uint64
	canceledItems  map[queue.ItemKey]uint64
	parked         map[queue.PointerKey]int64
	sequential     map[queue.PointerKey]bool
	bulkRules      []BulkCancelRule
	maxAtMS        int64
	maxParkTTLMS   int64
}

func newOracleModel(maxParkTTLMS int64) *oracleModel {
	return &oracleModel{
		items:          make(map[queue.ItemKey]*oracleItem),
		canceledGroups: make(map[[16]byte]uint64),
		canceledItems:  make(map[queue.ItemKey]uint64),
		parked:         make(map[queue.PointerKey]int64),
		sequential:     make(map[queue.PointerKey]bool),
		maxParkTTLMS:   maxParkTTLMS,
	}
}

func (o *oracleModel) backlogCount() int64 {
	var n int64
	for _, it := range o.items {
		if !it.InProg {
			n++
		}
	}
	return n
}

func (o *oracleModel) inProgCount() int64 {
	var n int64
	for _, it := range o.items {
		if it.InProg {
			n++
		}
	}
	return n
}

func (o *oracleModel) inProgForPointer(ptr queue.PointerKey) int {
	n := 0
	for _, it := range o.items {
		if it.InProg && it.Pointer == ptr {
			n++
		}
	}
	return n
}

func (o *oracleModel) verifyParity(t *testing.T, step int, tbl *Table) {
	t.Helper()
	st := tbl.Stats()
	wantBacklog := o.backlogCount()
	if st.BacklogSize < wantBacklog || st.HotItemCount+st.L0ItemCount > wantBacklog || (st.ColdItemCount == 0 && st.BacklogSize != wantBacklog) {
		t.Fatalf("step %d: BacklogSize mismatch: table=%d oracle=%d (hot=%d l0=%d cold=%d)",
			step, st.BacklogSize, wantBacklog, st.HotItemCount, st.L0ItemCount, st.ColdItemCount)
	}
	if st.InProgCount != o.inProgCount() {
		t.Fatalf("step %d: InProgCount mismatch: table=%d oracle=%d", step, st.InProgCount, o.inProgCount())
	}
	// Check sequential pointer invariant: never > 1 in-progress per sequential pointer!
	for ptr, seq := range o.sequential {
		if seq && o.inProgForPointer(ptr) > 1 {
			t.Fatalf("step %d: sequential pointer %+v has %d in-progress items", step, ptr, o.inProgForPointer(ptr))
		}
	}
	// Check ItemsByGroup parity for every live group.
	groups := make(map[[16]byte]int)
	for _, it := range o.items {
		groups[it.GroupID]++
	}
	for gid, wantCount := range groups {
		resp, err := tbl.ItemsByGroup(context.Background(), gid)
		if err != nil {
			t.Fatalf("step %d: ItemsByGroup: %v", step, err)
		}
		if len(resp.Items) != wantCount {
			t.Fatalf("step %d: ItemsByGroup(%x) len=%d want %d", step, gid[:8], len(resp.Items), wantCount)
		}
	}
}

var (
	differentialOracleSeeds = []int64{1, 42, 1337, 2026}
	differentialOracleSteps = 350
)

func TestConformanceDifferentialOracleAndQuiescence(t *testing.T) {
	seeds, steps := oracleBudget(differentialOracleSeeds, differentialOracleSteps)
	for _, seed := range seeds {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			runDifferentialOracleSeed(t, seed, steps)
		})
	}
}

// runDifferentialOracleSeed returns the count of every op in the committed
// LocalLog records, which TestOpCoverageGate reads.
func runDifferentialOracleSeed(t *testing.T, seed int64, steps int) *opCounts {
	ctx := context.Background()
	rng := rand.New(rand.NewSource(seed))
	// xrng drives the scope, mutate and lease-variant operations.  it is a
	// separate stream, so the base workload of each seed does not change.
	xrng := rand.New(rand.NewSource(seed*7919 + 1))
	scopes := newScopeControlModel()
	var prioVersion uint64
	clk := sim.NewSimClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	log := NewLocalLog()
	cold := newFakeColdQueueStore()
	coldIdxFS := vfs.NewMem()
	openColdIdx := func() *PebbleColdIndex {
		idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           "/coldidx",
			FS:            coldIdxFS,
			MemTableBytes: 1 << 20,
		})
		if err != nil {
			t.Fatalf("OpenPebbleColdIndex: %v", err)
		}
		return idx
	}
	coldIdx := openColdIdx()
	obs := &recordingObserver{}

	const maxParkTTLMS int64 = 5000
	newOpts := func(l *LocalLog, c *fakeColdQueueStore, idx ColdIndex) TableOptions {
		return TableOptions{
			VShard:         1,
			Log:            l,
			Clock:          clk,
			Cold:           c,
			ColdIndex:      idx,
			Observer:       obs,
			MaxKHot:        6, // low K_hot so cold spilling/refilling triggers heavily!
			MinKHot:        2,
			L0SlotMaxBytes: 1024,
			MaxParkTTLMS:   maxParkTTLMS,
			PoisonOnFree:   true,
		}
	}

	tbl, err := NewTable(newOpts(log, cold, coldIdx))
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	log.BindTable(tbl)
	defer func() {
		_ = tbl.Close()
		if coldIdx != nil {
			_ = coldIdx.Close()
		}
		_ = cold.Close()
	}()

	oracle := newOracleModel(maxParkTTLMS)

	// 6 pointers across 3 groups: pointers 0 and 3 are opt-in Sequential FIFO;
	// pointers 1, 2, 4, 5 are default parallel FIFO.
	ptrs := []queue.PointerKey{
		makePtr(1, 0, 10),
		makePtr(1, 1, 11),
		makePtr(2, 0, 20),
		makePtr(2, 1, 21),
		makePtr(3, 0, 30),
		makePtr(3, 1, 31),
	}
	seqPtr := map[queue.PointerKey]bool{
		ptrs[0]: true,
		ptrs[3]: true,
	}

	itemSeq := 0
	groupSeq := uint64(0)
	var liveGroups [][16]byte
	nextGroup := func() [16]byte {
		if len(liveGroups) > 0 && rng.Intn(3) != 0 {
			return liveGroups[rng.Intn(len(liveGroups))]
		}
		groupSeq++
		g := makeGroupIDWithTS(clk.NowMS(), groupSeq)
		liveGroups = append(liveGroups, g)
		return g
	}

	pickLeased := func() *oracleItem {
		var list []*oracleItem
		for _, it := range oracle.items {
			if it.InProg {
				list = append(list, it)
			}
		}
		if len(list) == 0 {
			return nil
		}
		sort.Slice(list, func(i, j int) bool { return list[i].ItemIDHash.Less(list[j].ItemIDHash) })
		return list[rng.Intn(len(list))]
	}

	pickConfirmed := func() *oracleItem {
		var list []*oracleItem
		for _, it := range oracle.items {
			if it.InProg && !it.Provisional {
				list = append(list, it)
			}
		}
		if len(list) == 0 {
			return nil
		}
		sort.Slice(list, func(i, j int) bool { return list[i].ItemIDHash.Less(list[j].ItemIDHash) })
		return list[rng.Intn(len(list))]
	}

	pickX := func(leased bool, preferCold bool) *oracleItem {
		var all, cold []*oracleItem
		for _, it := range oracle.items {
			if it.InProg != leased {
				continue
			}
			all = append(all, it)
			if preferCold {
				if gi, err := tbl.GetItem(ctx, it.ItemIDHash); err == nil && gi.Location == queue.ItemLocCold {
					cold = append(cold, it)
				}
			}
		}
		if len(cold) > 0 {
			all = cold
		}
		if len(all) == 0 {
			return nil
		}
		sort.Slice(all, func(i, j int) bool { return all[i].ItemIDHash.Less(all[j].ItemIDHash) })
		return all[xrng.Intn(len(all))]
	}

	var lastCheckpoint coldqueue.CheckpointData
	hasCheckpoint := false

	for step := 0; step < steps; step++ {
		// Advance virtual clock stochastically.
		clk.Advance(time.Duration(rng.Intn(1500)) * time.Millisecond)
		now := clk.NowMS()

		switch x := xrng.Intn(100); {
		case x < 18: // MutateItemByID, mostly on a cold item, then a spill so the item goes back to cold
			leased := x >= 15
			oi := pickX(leased, !leased)
			if oi == nil {
				break
			}
			wasCold := false
			if gi, err := tbl.GetItem(ctx, oi.ItemIDHash); err == nil && gi.Location == queue.ItemLocCold {
				wasCold = true
			}
			req := randomMutateReq(xrng, oi.ItemIDHash, func() int64 { return now + int64(xrng.Intn(4000)) - 500 })
			if !leased {
				req.UnleasedOnly = true
			}
			err := tbl.MutateItemByID(ctx, req)
			if leased && req.UnleasedOnly {
				if !errors.Is(err, queue.ErrItemLeased) {
					t.Fatalf("step %d: UnleasedOnly MutateItemByID on leased %q: got %v, want ErrItemLeased", step, oi.ItemID, err)
				}
				break
			}
			if err != nil {
				t.Fatalf("step %d: MutateItemByID(%q, %+v): %v", step, oi.ItemID, req, err)
			}
			if req.Delete {
				delete(oracle.items, oi.ItemIDHash)
				if req.IdempotencyTTLMS > 0 {
					_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
						Pointer: oi.Pointer,
						ItemID:  oi.ItemID,
						GroupID: oi.GroupID,
						AtMS:    now,
						Payload: oi.Payload,
					})
					if !errors.Is(err, queue.ErrIdempotentDuplicate) {
						t.Fatalf("step %d: Enqueue after delete with IdempotencyTTLMS: got %v, want ErrIdempotentDuplicate", step, err)
					}
				}
				break
			}
			if oi.InProg && oi.Provisional {
				// Any hot MutateItemByID clears a primary-local volatile reservation.
				oi.InProg = false
				oi.LeaseToken = 0
				oi.Provisional = false
			}
			if req.HasAtMS {
				oi.AtMS = req.NewAtMS
				oracle.maxAtMS = max(oracle.maxAtMS, oi.AtMS)
				if oi.InProg {
					oi.InProg = false
					oi.LeaseToken = 0
					oi.Provisional = false
				}
			}
			if req.ResetAttempt {
				oi.Attempt = 0
			}
			if wasCold && xrng.Intn(2) == 0 {
				ckpt, ok, err := tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN)
				if err != nil {
					t.Fatalf("step %d: SpillAndCheckpoint after mutate: %v", step, err)
				}
				if ok {
					lastCheckpoint = ckpt
					hasCheckpoint = true
				}
			}

		case x < 22: // PauseScope or UnpauseScope
			scopes.pauseOrUnpause(t, fmt.Sprintf("step %d", step), tbl, ptrs[xrng.Intn(len(ptrs))], xrng.Intn(8))

		case x < 25: // explicit SetScopePriority, or a clear
			prioVersion++
			prio := uint16(1 + xrng.Intn(300))
			if xrng.Intn(5) == 0 {
				prio = 0
			}
			scopes.setRandomPriority(t, fmt.Sprintf("step %d", step), tbl, ptrs[xrng.Intn(len(ptrs))], prio, prioVersion, xrng.Intn(3) == 0)
		}

		op := rng.Intn(100)
		switch {
		case op < 26: // Enqueue (immediate, L0 mid-future, or far-future)
			ptr := ptrs[rng.Intn(len(ptrs))]
			gid := nextGroup()
			itemSeq++
			id := []byte(fmt.Sprintf("s%d-item-%d", seed, itemSeq))
			payload := []byte(fmt.Sprintf("payload-%d", itemSeq))
			var atMS int64
			switch rng.Intn(3) {
			case 0:
				atMS = now + int64(rng.Intn(500))
			case 1:
				atMS = now + 7_000 + int64(rng.Intn(10_000)) // L0
			case 2:
				atMS = now + 70_000 + int64(rng.Intn(30_000)) // far-future
			}
			isSeq := seqPtr[ptr]
			req := queue.EnqueueReq{
				Pointer:    ptr,
				ItemID:     id,
				GroupID:    gid,
				AtMS:       atMS,
				Sequential: isSeq,
				Payload:    payload,
			}
			if xrng.Intn(3) == 0 {
				req.PriorityHint, req.PriorityVersion = randomPriorityHint(xrng, &prioVersion)
			}
			resp, err := tbl.Enqueue(ctx, req)
			_, grpCanceled := oracle.canceledGroups[gid]
			if grpCanceled {
				if err != queue.ErrCanceled {
					t.Fatalf("step %d: expected ErrCanceled for canceled group, got %v", step, err)
				}
				break
			}
			if err != nil {
				t.Fatalf("step %d: Enqueue: %v", step, err)
			}
			if req.PriorityHint > 0 {
				scopes.setPriority(queue.ScopeLevelL4, ptr.Scope.L4, ptr, req.PriorityHint, req.PriorityVersion, false)
			}
			if isSeq {
				oracle.sequential[ptr] = true
			}
			if atMS > oracle.maxAtMS {
				oracle.maxAtMS = atMS
			}
			oracle.items[resp.ItemIDHash] = &oracleItem{
				Pointer:    ptr,
				ItemID:     id,
				ItemIDHash: resp.ItemIDHash,
				GroupID:    gid,
				AtMS:       atMS,
				EnqueueLSN: resp.LSN,
				Payload:    payload,
			}

		case op < 46: // ClaimBatch
			ptr := ptrs[rng.Intn(len(ptrs))]
			maxItems := 1 + rng.Intn(4)
			prov := rng.Intn(2) == 0
			ttl := int64(1500 + rng.Intn(4000))
			resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:     ptr,
				MaxItems:    maxItems,
				Provisional: prov,
				LeaseTTLMS:  ttl,
			})
			if err != nil {
				t.Fatalf("step %d: ClaimBatch: %v", step, err)
			}
			if scopes.pointerPaused(ptr) {
				if len(resp.Items) != 0 {
					t.Fatalf("step %d: ClaimBatch returned %d items from a paused scope", step, len(resp.Items))
				}
				break
			}
			if wake, parked := oracle.parked[ptr]; parked {
				if now < wake {
					if !resp.Parked || len(resp.Items) != 0 {
						t.Fatalf("step %d: claimed from parked pointer before wakeAtMS", step)
					}
					break
				}
				if len(resp.Items) > 0 {
					delete(oracle.parked, ptr)
				}
			}
			if oracle.sequential[ptr] {
				if len(resp.Items) > 1 {
					t.Fatalf("step %d: sequential pointer returned %d items", step, len(resp.Items))
				}
				if oracle.inProgForPointer(ptr) > 0 && len(resp.Items) > 0 {
					t.Fatalf("step %d: sequential pointer claimed while busy", step)
				}
			}
			for _, ci := range resp.Items {
				oi, ok := oracle.items[ci.ItemIDHash]
				if !ok || oi.InProg {
					t.Fatalf("step %d: ClaimBatch returned unknown or already-inprog item %x", step, ci.ItemIDHash)
				}
				if !bytes.Equal(oi.Payload, ci.Payload) {
					t.Fatalf("step %d: payload mismatch on claim: got %q want %q", step, ci.Payload, oi.Payload)
				}
				oi.InProg = true
				oi.LeaseToken = ci.LeaseToken
				oi.LeaseExpiresAtMS = ci.LeaseExpiresAtMS
				oi.Provisional = ci.Provisional
			}

		case op < 54: // ExtendLease
			oi := pickLeased()
			if oi == nil {
				break
			}
			newTTL := int64(2000 + rng.Intn(5000))
			var err error
			if oi.Provisional && xrng.Intn(2) == 0 {
				err = tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{
					ItemIDHash: oi.ItemIDHash,
					LeaseToken: oi.LeaseToken,
					LeaseTTLMS: newTTL,
				})
			} else {
				err = tbl.ExtendLease(ctx, queue.ExtendLeaseReq{
					ItemIDHash:    oi.ItemIDHash,
					LeaseToken:    oi.LeaseToken,
					NewLeaseTTLMS: newTTL,
					Confirm:       true,
				})
			}
			if oi.Provisional && scopes.pointerPaused(oi.Pointer) {
				if !errors.Is(err, queue.ErrInvalidLease) {
					t.Fatalf("step %d: ConfirmLease on paused scope: got %v, want ErrInvalidLease", step, err)
				}
				oi.InProg = false
				oi.Provisional = false
				oi.LeaseToken = 0
				oi.LeaseExpiresAtMS = 0
				break
			}
			if err != nil {
				t.Fatalf("step %d: ExtendLease/ConfirmLease: %v", step, err)
			}
			oi.LeaseExpiresAtMS = now + newTTL
			oi.Provisional = false

		case op < 64: // AckLease
			oi := pickConfirmed()
			if oi == nil {
				break
			}
			var idemTTL int64
			if xrng.Intn(3) == 0 {
				idemTTL = 60_000
			}
			if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: oi.ItemIDHash, LeaseToken: oi.LeaseToken, IdempotencyTTLMS: idemTTL}); err != nil {
				t.Fatalf("step %d: AckLease: %v", step, err)
			}
			delete(oracle.items, oi.ItemIDHash)
			delete(oracle.parked, oi.Pointer) // auto-unpark on AckLease
			if idemTTL > 0 {
				_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
					Pointer: oi.Pointer,
					ItemID:  oi.ItemID,
					GroupID: oi.GroupID,
					AtMS:    now,
					Payload: oi.Payload,
				})
				if !errors.Is(err, queue.ErrIdempotentDuplicate) {
					t.Fatalf("step %d: Enqueue after ack with IdempotencyTTLMS: got %v, want ErrIdempotentDuplicate", step, err)
				}
			}

		case op < 72: // CommitLease (atomic ack + enqueue next)
			oi := pickConfirmed()
			if oi == nil {
				break
			}
			nextPtr := ptrs[rng.Intn(len(ptrs))]
			nextGID := nextGroup()
			if _, canceled := oracle.canceledGroups[nextGID]; canceled {
				break
			}
			itemSeq++
			id := []byte(fmt.Sprintf("s%d-commit-%d", seed, itemSeq))
			pl := []byte(fmt.Sprintf("commit-pl-%d", itemSeq))
			atMS := now + int64(rng.Intn(3000))
			isSeq := seqPtr[nextPtr]
			resps, err := tbl.CommitLease(ctx, queue.CommitLeaseReq{
				Ack: queue.AckLeaseReq{ItemIDHash: oi.ItemIDHash, LeaseToken: oi.LeaseToken},
				Next: []queue.EnqueueReq{{
					Pointer:    nextPtr,
					ItemID:     id,
					GroupID:    nextGID,
					AtMS:       atMS,
					Sequential: isSeq,
					Payload:    pl,
				}},
			})
			if err != nil || len(resps) != 1 {
				t.Fatalf("step %d: CommitLease: %v", step, err)
			}
			delete(oracle.items, oi.ItemIDHash)
			delete(oracle.parked, oi.Pointer)
			if isSeq {
				oracle.sequential[nextPtr] = true
			}
			if atMS > oracle.maxAtMS {
				oracle.maxAtMS = atMS
			}
			oracle.items[resps[0].ItemIDHash] = &oracleItem{
				Pointer:    nextPtr,
				ItemID:     id,
				ItemIDHash: resps[0].ItemIDHash,
				GroupID:    nextGID,
				AtMS:       atMS,
				EnqueueLSN: resps[0].LSN,
				Payload:    pl,
			}

		case op < 78: // UnclaimAndPark
			oi := pickLeased()
			if oi == nil {
				break
			}
			parkTTL := int64(500 + rng.Intn(8000))
			if err := tbl.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
				Pointer:   oi.Pointer,
				Items:     []queue.AckLeaseReq{{ItemIDHash: oi.ItemIDHash, LeaseToken: oi.LeaseToken}},
				ParkTTLMS: parkTTL,
			}); err != nil {
				t.Fatalf("step %d: UnclaimAndPark: %v", step, err)
			}
			oi.InProg = false
			oi.LeaseToken = 0
			oi.Attempt++
			oracle.parked[oi.Pointer] = clampParkWakeAtMS(now, 0, parkTTL, maxParkTTLMS)

		case op < 83: // Requeue
			oi := pickConfirmed()
			if oi == nil {
				break
			}
			newAt := now + int64(rng.Intn(4000))
			newPl := []byte(fmt.Sprintf("requeued-%d", step))
			req := queue.RequeueReq{
				ItemIDHash:     oi.ItemIDHash,
				LeaseToken:     oi.LeaseToken,
				NewAtMS:        newAt,
				Payload:        newPl,
				ReplacePayload: true,
			}
			if xrng.Intn(3) == 0 {
				a := uint32(xrng.Intn(5))
				req.Attempt = &a
			}
			if err := tbl.Requeue(ctx, req); err != nil {
				t.Fatalf("step %d: Requeue: %v", step, err)
			}
			oi.InProg = false
			oi.LeaseToken = 0
			oi.AtMS = newAt
			oi.Payload = newPl
			oi.Attempt++
			if req.Attempt != nil {
				oi.Attempt = *req.Attempt
			}
			if newAt > oracle.maxAtMS {
				oracle.maxAtMS = newAt
			}

		case op < 87: // Scavenge
			scav, err := tbl.Scavenge(ctx, queue.ScavengeReq{MaxItems: 64})
			if err != nil {
				t.Fatalf("step %d: Scavenge: %v", step, err)
			}
			expectedRequeued := 0
			for _, it := range oracle.items {
				if it.InProg && it.LeaseExpiresAtMS <= now {
					it.InProg = false
					it.LeaseToken = 0
					if !it.Provisional && !oracle.sequential[it.Pointer] {
						it.AtMS = now
					}
					if !it.Provisional {
						var dropped bool
						it.Attempt, it.ScavengeCount, dropped = scavengeConfirmed(it.Attempt, it.ScavengeCount)
						if dropped {
							delete(oracle.items, it.ItemIDHash)
							continue
						}
					}
					it.Provisional = false
					expectedRequeued++
				}
			}
			if scav.Requeued != expectedRequeued {
				t.Fatalf("step %d: Scavenge requeued=%d want %d", step, scav.Requeued, expectedRequeued)
			}

		case op < 90: // CancelGroup or CancelItem
			if rng.Intn(2) == 0 && len(liveGroups) > 0 {
				gid := liveGroups[rng.Intn(len(liveGroups))]
				if err := tbl.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gid}); err != nil {
					t.Fatalf("step %d: CancelGroup: %v", step, err)
				}
				lsn := log.LastLSN()
				oracle.canceledGroups[gid] = lsn
				for h, it := range oracle.items {
					if it.GroupID == gid {
						delete(oracle.items, h)
					}
				}
			} else if len(oracle.items) > 0 {
				var pick *oracleItem
				for _, it := range oracle.items {
					if pick == nil || it.ItemIDHash.Less(pick.ItemIDHash) {
						pick = it
					}
				}
				if err := tbl.CancelItem(ctx, queue.CancelItemReq{Pointer: pick.Pointer, ItemIDHash: pick.ItemIDHash, GroupID: pick.GroupID}); err != nil {
					t.Fatalf("step %d: CancelItem: %v", step, err)
				}
				oracle.canceledItems[pick.ItemIDHash] = log.LastLSN()
				delete(oracle.items, pick.ItemIDHash)
			}

		case op < 93: // BulkCancel
			ptr := ptrs[rng.Intn(len(ptrs))]
			startMS := now - 5000
			endMS := now - 500
			if err := tbl.BulkCancel(ctx, queue.BulkCancelReq{GroupScope: ptr.Scope.L4, StartMS: startMS, EndMS: endMS}); err != nil {
				t.Fatalf("step %d: BulkCancel: %v", step, err)
			}
			cancelLSN := log.LastLSN()
			oracle.bulkRules = append(oracle.bulkRules, BulkCancelRule{
				GroupScope: ptr.Scope.L4,
				StartMS:    startMS,
				EndMS:      endMS,
				CancelLSN:  cancelLSN,
			})
			for h, it := range oracle.items {
				ts := coldqueue.GroupTimestampMS(it.GroupID)
				if it.Pointer.Scope.L4 == ptr.Scope.L4 && it.EnqueueLSN <= cancelLSN && ts >= startMS && ts <= endMS {
					delete(oracle.items, h)
				}
			}

		case op < 95: // WakeGroup + PromoteDue
			ptr := ptrs[rng.Intn(len(ptrs))]
			if err := tbl.WakeGroup(ctx, queue.WakeGroupReq{GroupScope: ptr.Scope.L4}); err != nil {
				t.Fatalf("step %d: WakeGroup: %v", step, err)
			}
			for p := range oracle.parked {
				if p.Scope.L4 == ptr.Scope.L4 {
					delete(oracle.parked, p)
				}
			}
			if _, err := tbl.PromoteDue(ctx, now); err != nil {
				t.Fatalf("step %d: PromoteDue: %v", step, err)
			}

		case op < 97: // Uncommitted overlay staging + Truncate rollback (must not mutate oracle!)
			savedLSN := log.LastLSN()
			log.AutoCommit = false
			log.AutoPersist = false
			_, _ = tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptrs[0],
				ItemID:  []byte(fmt.Sprintf("uncommitted-%d", step)),
				GroupID: makeGroupIDWithTS(now, uint64(999999+step)),
				AtMS:    now,
				Payload: []byte("rollback-me"),
			})
			log.TruncateTo(savedLSN)
			log.AutoCommit = true
			log.AutoPersist = true

		default: // Checkpoint + Simulated Crash + RestoreFromCheckpoint + WAL Replay!
			if !hasCheckpoint || rng.Intn(2) == 0 {
				ckpt, ok, err := tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN)
				if err != nil {
					t.Fatalf("step %d: SpillAndCheckpoint: %v", step, err)
				}
				if ok {
					lastCheckpoint = ckpt
					hasCheckpoint = true
				}
			} else {
				// Simulate full process crash and recovery from lastCheckpoint + WAL tail!
				recs := log.RecordsAfter(lastCheckpoint.CheckpointLSN)
				_ = tbl.Close()
				if coldIdx != nil {
					_ = coldIdx.Close()
				}
				if err := cold.Recover(ctx); err != nil {
					t.Fatalf("step %d: cold.Recover: %v", step, err)
				}
				coldIdx = openColdIdx()

				newTbl, err := NewTable(newOpts(log, cold, coldIdx))
				if err != nil {
					t.Fatalf("step %d: NewTable recovery: %v", step, err)
				}
				if err := newTbl.RestoreFromCheckpoint(lastCheckpoint); err != nil {
					t.Fatalf("step %d: RestoreFromCheckpoint: %v", step, err)
				}
				for _, r := range recs {
					if err := newTbl.AddReplicated(r.LSN, r.Payload); err != nil {
						t.Fatalf("step %d: replay AddReplicated(%d): %v", step, r.LSN, err)
					}
					if err := newTbl.Commit(r.LSN); err != nil {
						t.Fatalf("step %d: replay Commit(%d): %v", step, r.LSN, err)
					}
					newTbl.SetPersistedCommitLSN(r.LSN)
				}
				tbl = newTbl
				log.BindTable(tbl)
				// Volatile provisional reservations are primary-local DRAM state and
				// are intentionally dropped on process crash / restart.
				for _, it := range oracle.items {
					if it.InProg && it.Provisional {
						it.InProg = false
						it.Provisional = false
						it.LeaseToken = 0
						it.LeaseExpiresAtMS = 0
					}
				}
			}
		}

		// Verify strict oracle parity after every single step.
		oracle.verifyParity(t, step, tbl)
		scopes.verify(t, fmt.Sprintf("step %d", step), tbl, ptrs)
		requireColdCopies(t, ctx, tbl, step)
	}

	// ========================================================================
	// FDB-Style Quiescence Checker
	// ========================================================================
	// Advance SimClock past max(AtMS) + MaxParkTTL + max lease TTL, promote all
	// L0/cold future items, unpark expired buckets, scavenge expired leases,
	// drain every remaining item, and verify zero resource leaks!
	advanceTo := oracle.maxAtMS + 120_000
	if cur := clk.NowMS(); advanceTo > cur {
		clk.Advance(time.Duration(advanceTo-cur) * time.Millisecond)
	}
	now := clk.NowMS()

	// a paused scope keeps its items out of ClaimBatch, so the drain below
	// would leave them behind.
	scopes.unpauseAll(t, "quiescence", tbl)
	if _, err := tbl.PromoteDue(ctx, now); err != nil {
		t.Fatalf("quiescence PromoteDue: %v", err)
	}
	if _, err := tbl.UnparkExpired(ctx, now); err != nil {
		t.Fatalf("quiescence UnparkExpired: %v", err)
	}
	if _, err := tbl.Scavenge(ctx, queue.ScavengeReq{MaxItems: 10000}); err != nil {
		t.Fatalf("quiescence Scavenge: %v", err)
	}
	// Verify watchdog invariants before draining.
	if viols := tbl.VerifyWatchdogInvariants(now); len(viols) != 0 {
		t.Fatalf("quiescence watchdog violations before drain: %+v", viols)
	}
	requireColdCopiesAt(t, ctx, tbl, "quiescence pre-drain")

	// Drain every pointer until empty.
	for _, ptr := range ptrs {
		for {
			c, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 32})
			if err != nil {
				t.Fatalf("quiescence ClaimBatch: %v", err)
			}
			if len(c.Items) == 0 {
				break
			}
			for _, it := range c.Items {
				if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
					t.Fatalf("quiescence AckLease: %v", err)
				}
			}
		}
	}
	if _, err := tbl.MaintainCold(ctx, now+120_000, 0, 0); err != nil {
		t.Fatalf("quiescence MaintainCold: %v", err)
	}
	requireColdCopiesAt(t, ctx, tbl, "quiescence post-drain")

	st := tbl.Stats()
	if st.BacklogSize != 0 || st.InProgCount != 0 || st.ReadyPointerCount != 0 ||
		st.HotItemCount != 0 || st.L0ItemCount != 0 || st.ColdItemCount != 0 ||
		st.AllocatedHotChunks != 0 || st.AllocatedHotBytes != 0 {
		t.Fatalf("quiescence conservation FAILED: table=%+v cold=%+v", st, cold.Stats())
	}
	if cs := cold.Stats(); cs.LiveItems != 0 {
		t.Fatalf("quiescence conservation FAILED: cold LiveItems=%d", cs.LiveItems)
	}
	if viols := tbl.VerifyWatchdogInvariants(clk.NowMS()); len(viols) != 0 {
		t.Fatalf("quiescence watchdog violations after drain: %+v", viols)
	}
	ops := &opCounts{}
	for _, r := range log.RecordsAfter(0) {
		ops.addPayload(r.Payload)
	}
	return ops
}

// ============================================================================
// Real-Cold + Real-WAL Exact-Order & Counter Differential Oracle + Crash/Defrag
// ============================================================================

type ledgerState uint8

const (
	ledgerQueued ledgerState = iota
	ledgerInProg
	ledgerDone
	ledgerCanceled
)

func (s ledgerState) String() string {
	switch s {
	case ledgerQueued:
		return "queued"
	case ledgerInProg:
		return "inprog"
	case ledgerDone:
		return "done"
	case ledgerCanceled:
		return "canceled"
	default:
		return fmt.Sprintf("unknown(%d)", s)
	}
}

type realColdLedgerItem struct {
	Pointer             queue.PointerKey
	ItemID              []byte
	ItemIDHash          queue.ItemKey
	GroupID             [16]byte
	AtMS                int64
	EnqueueOrder        uint64
	EnqueueLSN          uint64
	Payload             []byte
	State               ledgerState
	LeaseToken          uint64
	ExpiresAtMS         int64
	Provisional         bool
	Attempt                    uint32
	ScavengeCount              uint32
	ProvisionalExpiries        uint32
	DurableProvisionalExpiries uint32
}

type realColdLedger struct {
	items               map[queue.ItemKey]*realColdLedgerItem
	canceledGroups      map[[16]byte]bool
	parked              map[queue.PointerKey]int64
	sequential          map[queue.PointerKey]bool
	nextEnqOrder        uint64
	lastReplicatedToken uint64
	lastVolatileToken   uint64
	maxAtMS             int64
	maxParkTTLMS        int64
	scopes              *scopeControlModel
}

func newRealColdLedger(maxParkTTLMS int64) *realColdLedger {
	return &realColdLedger{
		items:          make(map[queue.ItemKey]*realColdLedgerItem),
		canceledGroups: make(map[[16]byte]bool),
		parked:         make(map[queue.PointerKey]int64),
		sequential:     make(map[queue.PointerKey]bool),
		maxParkTTLMS:   maxParkTTLMS,
		scopes:         newScopeControlModel(),
	}
}

func (l *realColdLedger) backlogCount() int64 {
	var n int64
	for _, it := range l.items {
		if it.State == ledgerQueued {
			n++
		}
	}
	return n
}

func (l *realColdLedger) inProgCount() int64 {
	var n int64
	for _, it := range l.items {
		if it.State == ledgerInProg {
			n++
		}
	}
	return n
}

func (l *realColdLedger) inProgForPointer(ptr queue.PointerKey) int {
	n := 0
	for _, it := range l.items {
		if it.State == ledgerInProg && it.Pointer == ptr {
			n++
		}
	}
	return n
}

func (l *realColdLedger) eligibleForPointer(ptr queue.PointerKey, nowMS int64) []*realColdLedgerItem {
	var out []*realColdLedgerItem
	for _, it := range l.items {
		if it.State == ledgerQueued && it.Pointer == ptr && it.AtMS <= nowMS {
			out = append(out, it)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].AtMS != out[j].AtMS {
			return out[i].AtMS < out[j].AtMS
		}
		return out[i].ItemIDHash.Less(out[j].ItemIDHash)
	})
	return out
}

func (l *realColdLedger) verifyParity(t *testing.T, label string, nowMS int64, tbl *Table) {
	t.Helper()
	st := tbl.Stats()
	wantBacklog := l.backlogCount()
	if st.BacklogSize < wantBacklog || st.HotItemCount+st.L0ItemCount > wantBacklog || (st.ColdItemCount == 0 && st.BacklogSize != wantBacklog) {
		t.Fatalf("%s: BacklogSize mismatch: table=%d ledger=%d (hot=%d l0=%d cold=%d)",
			label, st.BacklogSize, wantBacklog, st.HotItemCount, st.L0ItemCount, st.ColdItemCount)
	}
	if st.InProgCount != l.inProgCount() {
		t.Fatalf("%s: InProgCount mismatch: table=%d ledger=%d", label, st.InProgCount, l.inProgCount())
	}
	for ptr, seq := range l.sequential {
		if seq && l.inProgForPointer(ptr) > 1 {
			t.Fatalf("%s: sequential pointer %+v has %d in-progress items", label, ptr, l.inProgForPointer(ptr))
		}
	}
	groups := make(map[[16]byte]int)
	for _, it := range l.items {
		if it.State == ledgerQueued || it.State == ledgerInProg {
			groups[it.GroupID]++
		}
	}
	for gid, wantCount := range groups {
		resp, err := tbl.ItemsByGroup(context.Background(), gid)
		if err != nil {
			t.Fatalf("%s: ItemsByGroup: %v", label, err)
		}
		if len(resp.Items) != wantCount {
			var extra []string
			for _, gi := range resp.Items {
				li := l.items[gi.ItemIDHash]
				if li == nil || (li.State != ledgerQueued && li.State != ledgerInProg) {
					stName := "nil"
					if li != nil {
						stName = fmt.Sprintf("state=%d enq=%d", li.State, li.EnqueueLSN)
					}
					maxV, ab := tbl.coldIdxReadState()
					ciEnt, ciFound, _ := tbl.coldIdx.GetItem(gi.ItemIDHash, maxV, ab)
					sup := tbl.tombstones.IsSuperseded(gi.ItemIDHash, ciEnt.MutLSN)
					ret := tbl.isColdIdxEntryRetired(gi.ItemIDHash, ciEnt.SpillEpoch, ciEnt.MutLSN)
					coldItem, coldFound, _ := tbl.cold.(coldInspectionStore).ReadItemAt(context.Background(), tbl.vshard, ciEnt.PointerHash, gi.ItemIDHash, ciEnt.EnqueueLSN, ciEnt.MutLSN, ciEnt.AtMS, ciEnt.ColdLoc)
					extra = append(extra, fmt.Sprintf("key=%s inCold=%v enq=%d ciFound=%v ciEp=%d ciMut=%d isWheel=%v sup=%v ret=%v coldFound=%v coldMut=%d maxV=%d ab=%v ledger=(%s)",
						gi.ItemIDHash.String()[:12], gi.InCold, gi.EnqueueLSN, ciFound, ciEnt.SpillEpoch, ciEnt.MutLSN, ciEnt.IsWheel, sup, ret, coldFound, coldItem.LastMutLSN, maxV, ab, stName))
				}
			}
			t.Fatalf("%s: ItemsByGroup(%x) len=%d want %d extra=%v", label, gid[:8], len(resp.Items), wantCount, extra)
		}
	}
	if viols := tbl.VerifyWatchdogInvariants(nowMS); len(viols) != 0 {
		t.Fatalf("%s: watchdog invariant violations: %+v", label, viols)
	}
}

func (l *realColdLedger) verifyAndApplyClaimBatch(
	t *testing.T,
	label string,
	ptr queue.PointerKey,
	nowMS int64,
	maxItems int,
	provisional bool,
	resp queue.ClaimBatchResp,
	tbl *Table,
	cold *coldqueue.ODirectFIFOWheelStore,
) int {
	t.Helper()

	dumpDiag := func(targetHash queue.ItemKey) string {
		st := tbl.stripeOf(ptr)
		st.mu.Lock()
		ps := st.ptrs[ptr]
		var hwItems []string
		var coldCnt int64
		var coldFloor, coldTailMax int64
		if ps != nil {
			coldCnt = ps.coldCount
			coldFloor = ps.hw.coldFloorMS
			coldTailMax = ps.hw.coldTailMaxAtMS
			ps.hw.ForEach(func(e hotEntry) bool {
				hwItems = append(hwItems, fmt.Sprintf("(at=%d hash=%x)", e.AtMS, e.ItemIDHash))
				return true
			})
		}
		st.mu.Unlock()
		tbl.trackerMu.Lock()
		ref, _, tracked := tbl.tracker.GetByItem(targetHash)
		tbl.trackerMu.Unlock()
		inL0 := tbl.l0.Has(targetHash)
		_, inProg := tbl.inProg.Get(targetHash)
		ph := ptr.PointerHash()
		wmPrio := cold.ColdWatermarkMS(17, ph, coldqueue.LanePriority)
		wmNorm := cold.ColdWatermarkMS(17, ph, coldqueue.LaneNormal)
		return fmt.Sprintf("diag[target=%x tracked=%v flags=0x%x refAt=%d inL0=%v inProg=%v hw=%v coldCnt=%d coldFloor=%d coldTailMax=%d wmPrio=%d wmNorm=%d]",
			targetHash, tracked, ref.StateFlags, ref.AtMS, inL0, inProg, hwItems, coldCnt, coldFloor, coldTailMax, wmPrio, wmNorm)
	}

	if l.scopes.pointerPaused(ptr) {
		if len(resp.Items) != 0 {
			t.Fatalf("%s: ClaimBatch returned %d items from a paused scope", label, len(resp.Items))
		}
		return 0
	}

	if wake, parked := l.parked[ptr]; parked {
		if nowMS < wake {
			if !resp.Parked || len(resp.Items) != 0 {
				t.Fatalf("%s: claimed from parked pointer before wakeAtMS=%d (now=%d): resp=%+v",
					label, wake, nowMS, resp)
			}
			return 0
		}
	}

	if l.sequential[ptr] && l.inProgForPointer(ptr) > 0 {
		if len(resp.Items) != 0 {
			t.Fatalf("%s: sequential pointer claimed while busy: got %d items", label, len(resp.Items))
		}
		return 0
	}

	wantLimit := maxItems
	if l.sequential[ptr] && wantLimit > 1 {
		wantLimit = 1
	}
	eligible := l.eligibleForPointer(ptr, nowMS)
	if len(eligible) > wantLimit {
		eligible = eligible[:wantLimit]
	}

	if len(resp.Items) != len(eligible) {
		var gotDesc, wantDesc []string
		for _, ci := range resp.Items {
			gotDesc = append(gotDesc, fmt.Sprintf("(%s at=%d hash=%x)", ci.ItemID, ci.AtMS, ci.ItemIDHash))
		}
		for _, wi := range eligible {
			wantDesc = append(wantDesc, fmt.Sprintf("(%s at=%d hash=%x)", wi.ItemID, wi.AtMS, wi.ItemIDHash))
		}
		var targetHash queue.ItemKey
		if len(eligible) > len(resp.Items) {
			targetHash = eligible[len(resp.Items)].ItemIDHash
		}
		t.Fatalf("%s: ClaimBatch count mismatch on ptr=%+v at now=%d: got %d %v, want %d %v | %s",
			label, ptr, nowMS, len(resp.Items), gotDesc, len(eligible), wantDesc, dumpDiag(targetHash))
	}

	if len(resp.Items) > 0 {
		delete(l.parked, ptr)
	}

	for i, ci := range resp.Items {
		want := eligible[i]
		if ci.ItemIDHash != want.ItemIDHash || !bytes.Equal(ci.ItemID, want.ItemID) {
			t.Fatalf("%s: ClaimBatch[%d] exact order mismatch: got id=%q (at=%d hash=%x), want earliest eligible id=%q (at=%d hash=%x) | %s",
				label, i, ci.ItemID, ci.AtMS, ci.ItemIDHash, want.ItemID, want.AtMS, want.ItemIDHash, dumpDiag(want.ItemIDHash))
		}
		if ci.AtMS != want.AtMS {
			t.Fatalf("%s: ClaimBatch[%d] (%s) AtMS mismatch: got %d want %d",
				label, i, ci.ItemID, ci.AtMS, want.AtMS)
		}
		if !bytes.Equal(ci.Payload, want.Payload) {
			t.Fatalf("%s: ClaimBatch[%d] (%s) Payload mismatch (stale cold revert?): got %q want %q",
				label, i, ci.ItemID, ci.Payload, want.Payload)
		}
		if ci.Attempt != want.Attempt || ci.ScavengeCount != want.ScavengeCount ||
			ci.ProvisionalExpiries < want.DurableProvisionalExpiries || ci.ProvisionalExpiries > want.ProvisionalExpiries {
			t.Fatalf("%s: ClaimBatch[%d] (%s) counters mismatch: got (Attempt=%d Scavenge=%d ProvExp=%d) want (Attempt=%d Scavenge=%d ProvExp=[%d..%d])",
				label, i, ci.ItemID,
				ci.Attempt, ci.ScavengeCount, ci.ProvisionalExpiries,
				want.Attempt, want.ScavengeCount, want.DurableProvisionalExpiries, want.ProvisionalExpiries)
		}
		want.ProvisionalExpiries = ci.ProvisionalExpiries
		want.DurableProvisionalExpiries = ci.ProvisionalExpiries
		if ci.Provisional != provisional {
			t.Fatalf("%s: ClaimBatch[%d] (%s) Provisional=%v want %v",
				label, i, ci.ItemID, ci.Provisional, provisional)
		}
		if queue.IsVolatileLeaseToken(ci.LeaseToken) {
			if ci.LeaseToken <= l.lastVolatileToken {
				t.Fatalf("%s: ClaimBatch[%d] (%s) non-monotonic volatile LeaseToken=%#x <= last=%#x",
					label, i, ci.ItemID, ci.LeaseToken, l.lastVolatileToken)
			}
			l.lastVolatileToken = ci.LeaseToken
		} else {
			if ci.LeaseToken <= l.lastReplicatedToken {
				t.Fatalf("%s: ClaimBatch[%d] (%s) non-monotonic replicated LeaseToken=%d <= last=%d",
					label, i, ci.ItemID, ci.LeaseToken, l.lastReplicatedToken)
			}
			l.lastReplicatedToken = ci.LeaseToken
		}

		want.State = ledgerInProg
		want.LeaseToken = ci.LeaseToken
		want.ExpiresAtMS = ci.LeaseExpiresAtMS
		want.Provisional = ci.Provisional
	}
	return len(resp.Items)
}

type realColdOracleEnv struct {
	t         *testing.T
	walFS     *sim.SimFS
	coldFS    *sim.SimFS
	coldIdxFS vfs.FS
	clk       *sim.SimClock
	w         *wal.WAL
	cold      *coldqueue.ODirectFIFOWheelStore
	coldIdx   *PebbleColdIndex
	sh        *Shard
	coldOpts  coldqueue.Options
	shOpts    ShardOptions
}

func openRealColdOracleEnv(t *testing.T, seed int64, maxParkTTLMS int64) *realColdOracleEnv {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(uint64(seed)*19 + 3))
	coldFS := sim.NewSimFS(sim.NewRand(uint64(seed)*37 + 5))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	coldIdxFS := vfs.NewMem()

	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	cOpts := coldqueue.Options{
		FS:                    coldFS,
		Clock:                 clk,
		SyncIO:                true,
		PromoteThresholdBytes: 32 << 10,
		MaxStagingBytes:       128 << 10,
	}
	cold, err := coldqueue.Open(cOpts)
	if err != nil {
		_ = w.Close()
		t.Fatalf("coldqueue.Open: %v", err)
	}
	coldIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/coldidx",
		FS:            coldIdxFS,
		MemTableBytes: 1 << 20,
	})
	if err != nil {
		_ = cold.Close()
		_ = w.Close()
		t.Fatalf("OpenPebbleColdIndex: %v", err)
	}
	sOpts := ShardOptions{
		ShardID:                 17,
		VShard:                  17,
		WAL:                     w,
		Cold:                    cold,
		ColdIndex:               coldIdx,
		Clock:                   clk,
		MaxKHot:                 2, // tiny K_hot forces constant Tier-1 0x11 & LanePriority/LaneNormal spills
		MinKHot:                 1,
		ShallowColdMaxBytes:     384, // exercises both Pebble 'q' shallow FIFO and promotion to ODirect lanes
		L0SlotMaxBytes:          512,
		MaxParkTTLMS:            maxParkTTLMS,
		DefaultProvisionalTTLMS: 1000,
		DefaultLeaseTTLMS:       4000,
		PoisonOnFree:            true,
		AutoPersist:             true,
	}
	sh, err := OpenShard(ctx, sOpts)
	if err != nil {
		_ = coldIdx.Close()
		_ = cold.Close()
		_ = w.Close()
		t.Fatalf("OpenShard: %v", err)
	}
	env := &realColdOracleEnv{
		t:         t,
		walFS:     walFS,
		coldFS:    coldFS,
		coldIdxFS: coldIdxFS,
		clk:       clk,
		w:         w,
		cold:      cold,
		coldIdx:   coldIdx,
		sh:        sh,
		coldOpts:  cOpts,
		shOpts:    sOpts,
	}
	t.Cleanup(func() {
		if env.sh != nil {
			_ = env.sh.Close()
		}
		if env.coldIdx != nil {
			_ = env.coldIdx.Close()
		}
		if env.cold != nil {
			_ = env.cold.Close()
		}
		if env.w != nil {
			_ = env.w.Close()
		}
	})
	return env
}

// crashAndReopen simulates abrupt power loss (SimFS.Crash(PowerLossDropAll)
// without graceful WAL/Cold Close) followed by full OpenShard recovery.
func (e *realColdOracleEnv) crashAndReopen(ctx context.Context) {
	e.t.Helper()
	e.walFS.Crash(sim.PowerLossDropAll)
	e.coldFS.Crash(sim.PowerLossDropAll)

	// Release old off-heap arena mmaps only; SimFS already dropped unsynced pages.
	if e.sh != nil {
		if tbl := e.sh.Table(); tbl != nil {
			_ = tbl.Close()
		}
	}
	if e.coldIdx != nil {
		_ = e.coldIdx.Close()
	}
	e.sh = nil
	e.coldIdx = nil
	e.cold = nil
	e.w = nil

	w, err := wal.Open(e.walFS, wal.WithClock(e.clk), wal.WithPerShardLSN(true))
	if err != nil {
		e.t.Fatalf("reopen wal.Open: %v", err)
	}
	cOpts := e.coldOpts
	cOpts.FS = e.coldFS
	cOpts.Clock = e.clk
	cold, err := coldqueue.Open(cOpts)
	if err != nil {
		_ = w.Close()
		e.t.Fatalf("reopen coldqueue.Open: %v", err)
	}
	coldIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/coldidx",
		FS:            e.coldIdxFS,
		MemTableBytes: 1 << 20,
	})
	if err != nil {
		_ = cold.Close()
		_ = w.Close()
		e.t.Fatalf("reopen OpenPebbleColdIndex: %v", err)
	}
	sOpts := e.shOpts
	sOpts.WAL = w
	sOpts.Cold = cold
	sOpts.ColdIndex = coldIdx
	sOpts.Clock = e.clk
	sh, err := OpenShard(ctx, sOpts)
	if err != nil {
		_ = coldIdx.Close()
		_ = cold.Close()
		_ = w.Close()
		e.t.Fatalf("reopen OpenShard: %v", err)
	}
	e.w = w
	e.cold = cold
	e.coldIdx = coldIdx
	e.sh = sh
}

var (
	realColdOracleSeeds = []int64{1, 42, 1337, 2026, 9001}
	realColdOracleSteps = 320
)

func TestConformanceRealColdOracleExactOrderAndCounters(t *testing.T) {
	seeds, steps := oracleBudget(realColdOracleSeeds, realColdOracleSteps)
	for _, seed := range seeds {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			runRealColdOracleSeed(t, seed, steps)
		})
	}
}

// runRealColdOracleSeed returns the count of every op in the queue records of
// the real WAL, which TestOpCoverageGate reads.
func runRealColdOracleSeed(t *testing.T, seed int64, steps int) *opCounts {
	ctx := context.Background()
	rng := rand.New(rand.NewSource(seed))
	enableOraclePlacementBuggify(t, seed)
	// xrng drives the scope, mutate and lease-variant operations.  it is a
	// separate stream, so the base workload of each seed does not change.
	xrng := rand.New(rand.NewSource(seed*7919 + 1))
	const maxParkTTLMS int64 = 4000

	env := openRealColdOracleEnv(t, seed, maxParkTTLMS)
	ledger := newRealColdLedger(maxParkTTLMS)
	scopes := ledger.scopes
	var prioVersion uint64
	ops := &opCounts{}
	var tail walOpTail

	// 4 pointers across 2 groups: pointers 0 & 2 are sequential FIFO;
	// pointers 1 & 3 are parallel FIFO. Small pointer count + MaxKHot=2 ensures
	// constant Tier-1 (0x11 LaneNormal & LanePriority) and Tier-2 (0x10) spills.
	ptrs := []queue.PointerKey{
		makePtr(1, 0, 100),
		makePtr(1, 1, 101),
		makePtr(2, 0, 200),
		makePtr(2, 1, 201),
	}
	seqPtr := map[queue.PointerKey]bool{
		ptrs[0]: true,
		ptrs[2]: true,
	}

	itemSeq := 0
	groupSeq := uint64(0)
	var liveGroups [][16]byte
	nextGroup := func() [16]byte {
		if len(liveGroups) > 0 && rng.Intn(3) != 0 {
			return liveGroups[rng.Intn(len(liveGroups))]
		}
		groupSeq++
		g := makeGroupIDWithTS(env.clk.NowMS(), groupSeq)
		liveGroups = append(liveGroups, g)
		return g
	}

	pickInProg := func() *realColdLedgerItem {
		var list []*realColdLedgerItem
		for _, it := range ledger.items {
			if it.State == ledgerInProg {
				list = append(list, it)
			}
		}
		if len(list) == 0 {
			return nil
		}
		sort.Slice(list, func(i, j int) bool { return list[i].ItemIDHash.Less(list[j].ItemIDHash) })
		return list[rng.Intn(len(list))]
	}

	pickConfirmedInProg := func() *realColdLedgerItem {
		var list []*realColdLedgerItem
		for _, it := range ledger.items {
			if it.State == ledgerInProg && !it.Provisional {
				list = append(list, it)
			}
		}
		if len(list) == 0 {
			return nil
		}
		sort.Slice(list, func(i, j int) bool { return list[i].ItemIDHash.Less(list[j].ItemIDHash) })
		return list[rng.Intn(len(list))]
	}

	pickLive := func() *realColdLedgerItem {
		var list []*realColdLedgerItem
		for _, it := range ledger.items {
			if it.State == ledgerQueued || it.State == ledgerInProg {
				list = append(list, it)
			}
		}
		if len(list) == 0 {
			return nil
		}
		sort.Slice(list, func(i, j int) bool { return list[i].ItemIDHash.Less(list[j].ItemIDHash) })
		return list[rng.Intn(len(list))]
	}

	var (
		totalClaimsVerified int
		totalRequeues       int
		totalCheckpoints    int
		totalDefrags        int
		totalCrashes        int
		totalMutates        int
		sawColdSpill        bool
		sawPriorityLane     bool
		sawNormalLane       bool
		sawTier2Wheel       bool
	)

	recordColdCoverage := func() {
		cs := env.cold.Stats()
		if cs.LiveItems > 0 || env.sh.Table().Stats().ColdItemCount > 0 {
			sawColdSpill = true
		}
		if cs.WheelBlocks > 0 {
			sawTier2Wheel = true
		}
		for _, p := range ptrs {
			ph := p.PointerHash()
			if env.cold.ColdWatermarkMS(17, ph, coldqueue.LanePriority) != coldqueue.EmptyWatermarkMS {
				sawPriorityLane = true
			}
			if env.cold.ColdWatermarkMS(17, ph, coldqueue.LaneNormal) != coldqueue.EmptyWatermarkMS {
				sawNormalLane = true
			}
		}
	}

	for step := 0; step < steps; step++ {
		// Advance virtual clock stochastically and promote due L0 + Tier-2 cold items
		// so every due ledger item across all tiers is eligible for exact-order ClaimBatch.
		env.clk.Advance(time.Duration(rng.Intn(1200)) * time.Millisecond)
		now := env.clk.NowMS()
		tbl := env.sh.Table()

		if _, err := tbl.PromoteDue(ctx, now); err != nil {
			t.Fatalf("step %d: PromoteDue: %v", step, err)
		}

		switch x := xrng.Intn(100); {
		case x < 14: // MutateItemByID, mostly on a cold item
			leased := x >= 11
			it := pickLedgerX(xrng, tbl, ledger, leased, !leased)
			if it == nil {
				break
			}
			req := randomMutateReq(xrng, it.ItemIDHash, func() int64 {
				switch xrng.Intn(4) {
				case 0:
					return now - int64(1+xrng.Intn(600))
				case 1:
					return now + int64(xrng.Intn(2500))
				case 2:
					return now + 7_000 + int64(xrng.Intn(8_000))
				default:
					return now + 65_000 + int64(xrng.Intn(20_000))
				}
			})
			if !leased {
				req.UnleasedOnly = true
			}
			err := tbl.MutateItemByID(ctx, req)
			if leased && req.UnleasedOnly {
				if !errors.Is(err, queue.ErrItemLeased) {
					t.Fatalf("step %d: UnleasedOnly MutateItemByID on leased %q: got %v, want ErrItemLeased", step, it.ItemID, err)
				}
				break
			}
			if err != nil {
				t.Fatalf("step %d: MutateItemByID(%q, %+v): %v", step, it.ItemID, req, err)
			}
			totalMutates++
			ledger.applyMutate(it, req)
			if req.Delete && req.IdempotencyTTLMS > 0 {
				_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
					Pointer: it.Pointer,
					ItemID:  it.ItemID,
					GroupID: it.GroupID,
					AtMS:    now,
					Payload: it.Payload,
				})
				if !errors.Is(err, queue.ErrIdempotentDuplicate) {
					t.Fatalf("step %d: Enqueue after delete with IdempotencyTTLMS: got %v, want ErrIdempotentDuplicate", step, err)
				}
			}

		case x < 18: // PauseScope or UnpauseScope
			scopes.pauseOrUnpause(t, fmt.Sprintf("step %d", step), tbl, ptrs[xrng.Intn(len(ptrs))], xrng.Intn(8))

		case x < 21: // explicit SetScopePriority, or a clear
			prioVersion++
			prio := uint16(1 + xrng.Intn(300))
			if xrng.Intn(5) == 0 {
				prio = 0
			}
			scopes.setRandomPriority(t, fmt.Sprintf("step %d", step), tbl, ptrs[xrng.Intn(len(ptrs))], prio, prioVersion, xrng.Intn(3) == 0)
		}

		op := rng.Intn(100)
		switch {
		case op < 30: // Enqueue with out-of-order AtMS deadlines (backdated, immediate, L0, far-future Tier-2)
			ptr := ptrs[rng.Intn(len(ptrs))]
			gid := nextGroup()
			itemSeq++
			id := []byte(fmt.Sprintf("rc-s%d-item-%04d", seed, itemSeq))
			payload := []byte(fmt.Sprintf("v1-payload-s%d-%04d", seed, itemSeq))
			var atMS int64
			switch rng.Intn(4) {
			case 0: // backdated / urgent out-of-order -> forces LanePriority spills when coldCount > 0!
				atMS = now - int64(1+rng.Intn(600))
			case 1: // immediate / near-term jittered -> overflows MaxKHot=2 into LaneNormal & LanePriority
				atMS = now + int64(rng.Intn(2500))
			case 2: // L0 mid-future
				atMS = now + 7_000 + int64(rng.Intn(8_000))
			case 3: // far-future -> spills to Tier-2 (0x10) wheel on FlushAndCheckpoint!
				atMS = now + 65_000 + int64(rng.Intn(20_000))
			}
			isSeq := seqPtr[ptr]
			req := queue.EnqueueReq{
				Pointer:    ptr,
				ItemID:     id,
				GroupID:    gid,
				AtMS:       atMS,
				Sequential: isSeq,
				Payload:    payload,
			}
			if xrng.Intn(3) == 0 {
				req.PriorityHint, req.PriorityVersion = randomPriorityHint(xrng, &prioVersion)
			}
			resp, err := tbl.Enqueue(ctx, req)
			if ledger.canceledGroups[gid] {
				if err != queue.ErrCanceled {
					t.Fatalf("step %d: expected ErrCanceled for canceled group, got %v", step, err)
				}
				break
			}
			if err != nil {
				t.Fatalf("step %d: Enqueue: %v", step, err)
			}
			if req.PriorityHint > 0 {
				scopes.setPriority(queue.ScopeLevelL4, ptr.Scope.L4, ptr, req.PriorityHint, req.PriorityVersion, false)
			}
			if isSeq {
				ledger.sequential[ptr] = true
			}
			if atMS > ledger.maxAtMS {
				ledger.maxAtMS = atMS
			}
			ledger.nextEnqOrder++
			ledger.items[resp.ItemIDHash] = &realColdLedgerItem{
				Pointer:      ptr,
				ItemID:       append([]byte(nil), id...),
				ItemIDHash:   resp.ItemIDHash,
				GroupID:      gid,
				AtMS:         atMS,
				EnqueueOrder: ledger.nextEnqOrder,
				EnqueueLSN:   resp.LSN,
				Payload:      append([]byte(nil), payload...),
				State:        ledgerQueued,
			}

		case op < 50: // ClaimBatch (provisional or confirmed) with EXACT order, payload, and counter checks!
			ptr := ptrs[rng.Intn(len(ptrs))]
			maxItems := 1 + rng.Intn(3)
			prov := rng.Intn(2) == 0
			ttl := int64(1000 + rng.Intn(3000))
			resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:     ptr,
				MaxItems:    maxItems,
				Provisional: prov,
				LeaseTTLMS:  ttl,
				ClientID:    fmt.Sprintf("w%d", 1+rng.Intn(3)),
			})
			if err != nil {
				t.Fatalf("step %d: ClaimBatch: %v", step, err)
			}
			n := ledger.verifyAndApplyClaimBatch(t, fmt.Sprintf("step %d", step), ptr, now, maxItems, prov, resp, tbl, env.cold)
			totalClaimsVerified += n

		case op < 57: // ExtendLease (both provisional confirmation and confirmed extension)
			it := pickInProg()
			if it == nil {
				break
			}
			newTTL := int64(1500 + rng.Intn(4000))
			confirm := it.Provisional && rng.Intn(2) == 0
			if it.Provisional && !confirm {
				// Decision 1: ExtendLease(Confirm: false) on an unconfirmed volatile lease must reject.
				if err := tbl.ExtendLease(ctx, queue.ExtendLeaseReq{
					ItemIDHash:    it.ItemIDHash,
					LeaseToken:    it.LeaseToken,
					NewLeaseTTLMS: newTTL,
					Confirm:       false,
				}); !errors.Is(err, queue.ErrInvalidLease) {
					t.Fatalf("step %d: ExtendLease(Confirm=false) on volatile lease: got %v, want ErrInvalidLease", step, err)
				}
				break
			}
			var err error
			if confirm && xrng.Intn(2) == 0 {
				err = tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{
					ItemIDHash: it.ItemIDHash,
					LeaseToken: it.LeaseToken,
					LeaseTTLMS: newTTL,
				})
			} else {
				err = tbl.ExtendLease(ctx, queue.ExtendLeaseReq{
					ItemIDHash:    it.ItemIDHash,
					LeaseToken:    it.LeaseToken,
					NewLeaseTTLMS: newTTL,
					Confirm:       confirm,
				})
			}
			if it.Provisional && scopes.pointerPaused(it.Pointer) {
				if !errors.Is(err, queue.ErrInvalidLease) {
					t.Fatalf("step %d: ConfirmLease on paused scope: got %v, want ErrInvalidLease", step, err)
				}
				it.State = ledgerQueued
				it.LeaseToken = 0
				it.ExpiresAtMS = 0
				it.Provisional = false
				break
			}
			if err != nil {
				t.Fatalf("step %d: ExtendLease/ConfirmLease: %v", step, err)
			}
			it.ExpiresAtMS = now + newTTL
			if confirm {
				it.Provisional = false
			}

		case op < 64: // AckLease
			it := pickConfirmedInProg()
			if it == nil {
				break
			}
			var idemTTL int64
			if xrng.Intn(3) == 0 {
				idemTTL = 60_000
			}
			if err := tbl.AckLease(ctx, queue.AckLeaseReq{
				ItemIDHash:       it.ItemIDHash,
				LeaseToken:       it.LeaseToken,
				IdempotencyTTLMS: idemTTL,
			}); err != nil {
				t.Fatalf("step %d: AckLease: %v", step, err)
			}
			it.State = ledgerDone
			it.LeaseToken = 0
			it.ExpiresAtMS = 0
			it.Provisional = false
			delete(ledger.parked, it.Pointer)
			if idemTTL > 0 {
				_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
					Pointer: it.Pointer,
					ItemID:  it.ItemID,
					GroupID: it.GroupID,
					AtMS:    now,
					Payload: it.Payload,
				})
				if !errors.Is(err, queue.ErrIdempotentDuplicate) {
					t.Fatalf("step %d: Enqueue after ack with IdempotencyTTLMS: got %v, want ErrIdempotentDuplicate", step, err)
				}
			}

		case op < 70: // CommitLease (atomic ack + enqueue successor)
			it := pickConfirmedInProg()
			if it == nil {
				break
			}
			nextPtr := ptrs[rng.Intn(len(ptrs))]
			nextGID := nextGroup()
			if ledger.canceledGroups[nextGID] {
				break
			}
			itemSeq++
			id := []byte(fmt.Sprintf("rc-s%d-commit-%04d", seed, itemSeq))
			pl := []byte(fmt.Sprintf("commit-v1-s%d-%04d", seed, itemSeq))
			atMS := now + int64(rng.Intn(2000)) - 200
			isSeq := seqPtr[nextPtr]
			resps, err := tbl.CommitLease(ctx, queue.CommitLeaseReq{
				Ack: queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken},
				Next: []queue.EnqueueReq{{
					Pointer:    nextPtr,
					ItemID:     id,
					GroupID:    nextGID,
					AtMS:       atMS,
					Sequential: isSeq,
					Payload:    pl,
				}},
			})
			if err != nil || len(resps) != 1 {
				t.Fatalf("step %d: CommitLease: resps=%d err=%v", step, len(resps), err)
			}
			it.State = ledgerDone
			it.LeaseToken = 0
			it.ExpiresAtMS = 0
			it.Provisional = false
			delete(ledger.parked, it.Pointer)
			if isSeq {
				ledger.sequential[nextPtr] = true
			}
			if atMS > ledger.maxAtMS {
				ledger.maxAtMS = atMS
			}
			ledger.nextEnqOrder++
			ledger.items[resps[0].ItemIDHash] = &realColdLedgerItem{
				Pointer:      nextPtr,
				ItemID:       append([]byte(nil), id...),
				ItemIDHash:   resps[0].ItemIDHash,
				GroupID:      nextGID,
				AtMS:         atMS,
				EnqueueOrder: ledger.nextEnqOrder,
				EnqueueLSN:   resps[0].LSN,
				Payload:      append([]byte(nil), pl...),
				State:        ledgerQueued,
			}

		case op < 75: // UnclaimAndPark (preserves Attempt/ScavengeCount/ProvisionalExpiries and AtMS!)
			it := pickInProg()
			if it == nil {
				break
			}
			parkTTL := int64(400 + rng.Intn(6000))
			if err := tbl.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
				Pointer:   it.Pointer,
				Items:     []queue.AckLeaseReq{{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}},
				ParkTTLMS: parkTTL,
			}); err != nil {
				t.Fatalf("step %d: UnclaimAndPark: %v", step, err)
			}
			it.State = ledgerQueued
			it.LeaseToken = 0
			it.ExpiresAtMS = 0
			it.Provisional = false
			ledger.parked[it.Pointer] = clampParkWakeAtMS(now, 0, parkTTL, maxParkTTLMS)

		case op < 82: // Requeue with ReplacePayload: true (bumps Attempt, updates AtMS & Payload!)
			it := pickConfirmedInProg()
			if it == nil {
				break
			}
			var newAt int64
			switch rng.Intn(3) {
			case 0: // earlier out-of-order deadline -> exercises LanePriority + v2 payload over stale v1!
				newAt = now - int64(1+rng.Intn(400))
			case 1:
				newAt = now + int64(rng.Intn(2000))
			case 2:
				newAt = now + 70_000 + int64(rng.Intn(10_000)) // far-future requeue into L0/Tier-2!
			}
			newPl := []byte(fmt.Sprintf("v%d-requeued-step-%d", it.Attempt+2, step))
			req := queue.RequeueReq{
				ItemIDHash:     it.ItemIDHash,
				LeaseToken:     it.LeaseToken,
				NewAtMS:        newAt,
				Payload:        newPl,
				ReplacePayload: true,
			}
			if xrng.Intn(3) == 0 {
				a := uint32(xrng.Intn(5))
				req.Attempt = &a
			}
			if err := tbl.Requeue(ctx, req); err != nil {
				t.Fatalf("step %d: Requeue: %v", step, err)
			}
			it.State = ledgerQueued
			it.LeaseToken = 0
			it.ExpiresAtMS = 0
			it.Provisional = false
			it.AtMS = newAt
			it.Payload = append([]byte(nil), newPl...)
			it.Attempt++
			if req.Attempt != nil {
				it.Attempt = *req.Attempt
			}
			if newAt > ledger.maxAtMS {
				ledger.maxAtMS = newAt
			}
			totalRequeues++

		case op < 87: // Scavenge (verifies exact ProvisionalRequeued & ConfirmedRequeued!)
			scav, err := tbl.Scavenge(ctx, queue.ScavengeReq{MaxItems: 512})
			if err != nil {
				t.Fatalf("step %d: Scavenge: %v", step, err)
			}
			wantProv, wantConf := 0, 0
			for _, it := range ledger.items {
				if it.State == ledgerInProg && it.ExpiresAtMS <= now {
					it.State = ledgerQueued
					it.LeaseToken = 0
					it.ExpiresAtMS = 0
					if it.Provisional {
						it.Provisional = false
						it.ProvisionalExpiries++
						wantProv++
					} else {
						var dropped bool
						it.Attempt, it.ScavengeCount, dropped = scavengeConfirmed(it.Attempt, it.ScavengeCount)
						if dropped {
							it.State = ledgerDone
							continue
						}
						if !ledger.sequential[it.Pointer] {
							it.AtMS = now
						}
						wantConf++
					}
				}
			}
			if scav.ProvisionalRequeued != wantProv || scav.ConfirmedRequeued != wantConf || scav.Requeued != wantProv+wantConf {
				t.Fatalf("step %d: Scavenge mismatch: got %+v want prov=%d conf=%d", step, scav, wantProv, wantConf)
			}

		case op < 90: // CancelItem or CancelGroup
			if rng.Intn(2) == 0 && len(liveGroups) > 0 {
				gid := liveGroups[rng.Intn(len(liveGroups))]
				if err := tbl.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gid}); err != nil {
					t.Fatalf("step %d: CancelGroup: %v", step, err)
				}
				ledger.canceledGroups[gid] = true
				for _, it := range ledger.items {
					if it.GroupID == gid && (it.State == ledgerQueued || it.State == ledgerInProg) {
						it.State = ledgerCanceled
						it.LeaseToken = 0
						it.ExpiresAtMS = 0
						it.Provisional = false
					}
				}
			} else if pick := pickLive(); pick != nil {
				if err := tbl.CancelItem(ctx, queue.CancelItemReq{
					Pointer:    pick.Pointer,
					ItemIDHash: pick.ItemIDHash,
					GroupID:    pick.GroupID,
				}); err != nil {
					t.Fatalf("step %d: CancelItem: %v", step, err)
				}
				pick.State = ledgerCanceled
				pick.LeaseToken = 0
				pick.ExpiresAtMS = 0
				pick.Provisional = false
			}

		case op < 93: // BulkCancel
			ptr := ptrs[rng.Intn(len(ptrs))]
			startMS := now - 5000
			endMS := now - 500
			if err := tbl.BulkCancel(ctx, queue.BulkCancelReq{
				GroupScope: ptr.Scope.L4,
				StartMS:    startMS,
				EndMS:      endMS,
			}); err != nil {
				t.Fatalf("step %d: BulkCancel: %v", step, err)
			}
			cancelLSN := env.sh.CommittedLSN()
			for _, it := range ledger.items {
				if it.State != ledgerQueued && it.State != ledgerInProg {
					continue
				}
				ts := coldqueue.GroupTimestampMS(it.GroupID)
				if it.Pointer.Scope.L4 == ptr.Scope.L4 && it.EnqueueLSN <= cancelLSN && ts >= startMS && ts <= endMS {
					it.State = ledgerCanceled
					it.LeaseToken = 0
					it.ExpiresAtMS = 0
					it.Provisional = false
				}
			}

		case op < 97: // FlushAndCheckpoint + MaintainCold
			tail.drain(env.w, env.shOpts.ShardID, ops)
			l0Before := tbl.Stats().L0ItemCount
			if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
				t.Fatalf("step %d: FlushAndCheckpoint: %v", step, err)
			}
			if tbl.Stats().L0ItemCount < l0Before {
				sawTier2Wheel = true
			}
			totalCheckpoints++
			recordColdCoverage()
			if _, err := env.sh.MaintainCold(ctx, now, 0); err != nil {
				t.Fatalf("step %d: MaintainCold: %v", step, err)
			}
			totalDefrags++
			ledger.verifyParity(t, fmt.Sprintf("step %d post-checkpoint+defrag", step), now, tbl)
			requireColdCopiesAt(t, ctx, tbl, fmt.Sprintf("step %d post-checkpoint+defrag", step))

		default: // Abrupt SimFS.Crash(PowerLossDropAll) + OpenShard recovery!
			tail.drain(env.w, env.shOpts.ShardID, ops)
			if rng.Intn(2) == 0 {
				l0Before := tbl.Stats().L0ItemCount
				if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
					t.Fatalf("step %d: pre-crash FlushAndCheckpoint: %v", step, err)
				}
				if tbl.Stats().L0ItemCount < l0Before {
					sawTier2Wheel = true
				}
				totalCheckpoints++
				recordColdCoverage()
			}
			env.crashAndReopen(ctx)
			totalCrashes++
			tbl = env.sh.Table()
			ledger.lastVolatileToken = 0
			for _, it := range ledger.items {
				// Volatile provisional scavenge increments ProvisionalExpiries in DRAM
				// only (0 WAL), so an abrupt crash may revert it to its durable value.
				it.DurableProvisionalExpiries = 0
				if it.State == ledgerInProg && it.Provisional {
					it.State = ledgerQueued
					it.LeaseToken = 0
					it.ExpiresAtMS = 0
					it.Provisional = false
				}
			}
			ledger.verifyParity(t, fmt.Sprintf("step %d post-crash-recovery", step), now, tbl)
			requireLaneNormalMonotonicAndUnique(t, ctx, fmt.Sprintf("step %d post-crash-recovery", step), tbl, env.cold, env.shOpts.VShard, ptrs)
			requireColdCopiesAt(t, ctx, tbl, fmt.Sprintf("step %d post-crash-recovery", step))
		}

		recordColdCoverage()
		ledger.verifyParity(t, fmt.Sprintf("step %d", step), now, env.sh.Table())
		requireLaneNormalMonotonicAndUnique(t, ctx, fmt.Sprintf("step %d", step), env.sh.Table(), env.cold, env.shOpts.VShard, ptrs)
		scopes.verify(t, fmt.Sprintf("step %d", step), env.sh.Table(), ptrs)
		requireColdCopies(t, ctx, env.sh.Table(), step)
		tail.drain(env.w, env.shOpts.ShardID, ops)
	}

	if !sawColdSpill || !sawNormalLane || !sawPriorityLane || !sawTier2Wheel {
		t.Fatalf("seed=%d insufficient cold coverage: coldSpill=%v normalLane=%v priorityLane=%v tier2Wheel=%v",
			seed, sawColdSpill, sawNormalLane, sawPriorityLane, sawTier2Wheel)
	}
	if totalClaimsVerified == 0 || totalRequeues == 0 || totalCheckpoints == 0 || totalDefrags == 0 || totalCrashes == 0 {
		t.Fatalf("seed=%d insufficient operation coverage: claims=%d requeues=%d ckpts=%d defrags=%d crashes=%d",
			seed, totalClaimsVerified, totalRequeues, totalCheckpoints, totalDefrags, totalCrashes)
	}

	// ========================================================================
	// FDB-Style Quiescence Conservation & Exact-Order Full Drain
	// ========================================================================
	advanceTo := ledger.maxAtMS + 120_000
	if cur := env.clk.NowMS(); advanceTo > cur {
		env.clk.Advance(time.Duration(advanceTo-cur) * time.Millisecond)
	}
	now := env.clk.NowMS()
	tbl := env.sh.Table()

	// a paused scope keeps its items out of ClaimBatch, so the drain below
	// would leave them behind.
	scopes.unpauseAll(t, "quiescence", tbl)
	if _, err := tbl.PromoteDue(ctx, now); err != nil {
		t.Fatalf("quiescence PromoteDue: %v", err)
	}
	if _, err := tbl.UnparkExpired(ctx, now); err != nil {
		t.Fatalf("quiescence UnparkExpired: %v", err)
	}
	for ptr := range ledger.parked {
		delete(ledger.parked, ptr)
	}
	scav, err := tbl.Scavenge(ctx, queue.ScavengeReq{MaxItems: 10000})
	if err != nil {
		t.Fatalf("quiescence Scavenge: %v", err)
	}
	wantProv, wantConf := 0, 0
	for _, it := range ledger.items {
		if it.State == ledgerInProg && it.ExpiresAtMS <= now {
			it.State = ledgerQueued
			it.LeaseToken = 0
			it.ExpiresAtMS = 0
			if it.Provisional {
				it.Provisional = false
				it.ProvisionalExpiries++
				it.DurableProvisionalExpiries++
				wantProv++
			} else {
				var dropped bool
				it.Attempt, it.ScavengeCount, dropped = scavengeConfirmed(it.Attempt, it.ScavengeCount)
				if dropped {
					it.State = ledgerDone
					continue
				}
				if !ledger.sequential[it.Pointer] {
					it.AtMS = now
				}
				wantConf++
			}
		}
	}
	if scav.ProvisionalRequeued != wantProv || scav.ConfirmedRequeued != wantConf {
		t.Fatalf("quiescence Scavenge mismatch: got %+v want prov=%d conf=%d", scav, wantProv, wantConf)
	}

	ledger.verifyParity(t, "quiescence pre-drain", now, tbl)
	requireColdCopiesAt(t, ctx, tbl, "quiescence pre-drain")

	// Drain EVERY pointer to completion while verifying exact (AtMS, ItemIDHash)
	// order, exact Payload, and exact Attempt/ScavengeCount/ProvisionalExpiries!
	for _, ptr := range ptrs {
		for {
			resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:    ptr,
				MaxItems:   16,
				LeaseTTLMS: 4000,
				ClientID:   "drain",
			})
			if err != nil {
				t.Fatalf("quiescence ClaimBatch: %v", err)
			}
			n := ledger.verifyAndApplyClaimBatch(t, "quiescence-drain", ptr, now, 16, false, resp, tbl, env.cold)
			totalClaimsVerified += n
			if n == 0 {
				break
			}
			for _, ci := range resp.Items {
				if err := tbl.AckLease(ctx, queue.AckLeaseReq{
					ItemIDHash: ci.ItemIDHash,
					LeaseToken: ci.LeaseToken,
					ClientID:   "drain",
				}); err != nil {
					t.Fatalf("quiescence AckLease: %v", err)
				}
				it := ledger.items[ci.ItemIDHash]
				it.State = ledgerDone
				it.LeaseToken = 0
				it.ExpiresAtMS = 0
				it.Provisional = false
			}
		}
	}

	// Reclaim any dirty/sparse/tombstoned cold blocks and checkpoint quiescent empty state.
	if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("quiescence pre-maintain FlushAndCheckpoint: %v", err)
	}
	for i := 0; i < 16; i++ {
		ms, err := env.sh.MaintainCold(ctx, now+120_000, 0)
		if err != nil {
			t.Fatalf("quiescence MaintainCold: %v", err)
		}
		if ms.FIFOItemsTrimmed == 0 && ms.WheelItemsTrimmed == 0 && ms.DefragReclaimed == 0 && ms.BlocksFreed == 0 {
			break
		}
	}
	if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("quiescence FlushAndCheckpoint: %v", err)
	}
	if _, err := env.sh.MaintainCold(ctx, now+120_000, 0); err != nil {
		t.Fatalf("quiescence post-checkpoint MaintainCold: %v", err)
	}

	st := tbl.Stats()
	cs := env.cold.Stats()
	if st.BacklogSize != 0 || st.InProgCount != 0 || st.ReadyPointerCount != 0 ||
		st.HotItemCount != 0 || st.L0ItemCount != 0 || st.ColdItemCount != 0 ||
		st.AllocatedHotChunks != 0 || st.AllocatedHotBytes != 0 {
		t.Fatalf("quiescence conservation FAILED: table=%+v cold=%+v", st, cs)
	}
	if cs.LiveItems != 0 {
		t.Fatalf("quiescence conservation FAILED: cold LiveItems=%d (stats=%+v)", cs.LiveItems, cs)
	}
	if ledger.backlogCount() != 0 || ledger.inProgCount() != 0 {
		t.Fatalf("quiescence ledger non-empty: backlog=%d inProg=%d", ledger.backlogCount(), ledger.inProgCount())
	}
	if viols := tbl.VerifyWatchdogInvariants(env.clk.NowMS()); len(viols) != 0 {
		t.Fatalf("quiescence watchdog violations after drain: %+v", viols)
	}

	tail.drain(env.w, env.shOpts.ShardID, ops)
	t.Logf("seed=%d PASSED: claims_verified=%d requeues=%d mutates=%d ckpts=%d defrags=%d crashes=%d",
		seed, totalClaimsVerified, totalRequeues, totalMutates, totalCheckpoints, totalDefrags, totalCrashes)
	return ops
}

// applyMutate updates the ledger for a MutateItemByID request that the table
// accepted.  a delete finishes the item.  a reschedule of a leased item ends
// the lease and queues the item at the new time.
func (l *realColdLedger) applyMutate(it *realColdLedgerItem, req queue.MutateItemByIDReq) {
	if req.Delete {
		it.State = ledgerDone
		it.LeaseToken = 0
		it.ExpiresAtMS = 0
		it.Provisional = false
		return
	}
	if it.State == ledgerInProg && it.Provisional {
		it.State = ledgerQueued
		it.LeaseToken = 0
		it.ExpiresAtMS = 0
		it.Provisional = false
	}
	if req.HasAtMS {
		it.AtMS = req.NewAtMS
		l.maxAtMS = max(l.maxAtMS, it.AtMS)
		if it.State == ledgerInProg {
			it.State = ledgerQueued
			it.LeaseToken = 0
			it.ExpiresAtMS = 0
			it.Provisional = false
		}
	}
	if req.ResetAttempt {
		it.Attempt = 0
	}
}

// pickLedgerX returns a random live item that is confirmed-leased or unleased as asked.
// with preferCold it picks from the items that GetItem reports in the cold
// tier when there are any.
func pickLedgerX(r *rand.Rand, tbl *Table, l *realColdLedger, leased, preferCold bool) *realColdLedgerItem {
	want := ledgerQueued
	if leased {
		want = ledgerInProg
	}
	var all, cold []*realColdLedgerItem
	for _, it := range l.items {
		if it.State != want {
			continue
		}
		all = append(all, it)
		if preferCold {
			if gi, err := tbl.GetItem(context.Background(), it.ItemIDHash); err == nil && gi.Location == queue.ItemLocCold {
				cold = append(cold, it)
			}
		}
	}
	if len(cold) > 0 {
		all = cold
	}
	if len(all) == 0 {
		return nil
	}
	sort.Slice(all, func(i, j int) bool { return all[i].ItemIDHash.Less(all[j].ItemIDHash) })
	return all[r.Intn(len(all))]
}
