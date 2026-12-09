package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand"
	"sort"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// ============================================================================
// 1. Live-Load Maintenance Convergence (NO Stopped-World Quiescence)
// ============================================================================

// TestSim_LiveLoadMaintenanceConvergence_BulkCancelAndCancelPointer proves that
// under continuous concurrent foreground traffic (appliedLSN > ckptLSN without
// stopped-world quiescence) and while a live cold anchor pointer keeps cold
// storage non-empty throughout:
//   - ColdIndex.ScrubStep converges unscrubbedDropLSN to 0 without livelock,
//   - Age-based DefragStepItems scrubs far-future canceled L3 wheel items and
//     rewrites the live cold anchor with ScrubBarrierLSN so MinLiveSegmentLSN
//     advances past the cancel LSNs,
//   - GCTombstones reclaims all PointerTombstones and BulkCancelRules to 0
//     while foreground traffic is still actively running, and
//   - After advancing virtual time +31 days and draining, ZERO canceled FIFO or
//     L3 wheel items resurrect while P_anchor drains 100% of its 6 live items.
func TestSim_LiveLoadMaintenanceConvergence_BulkCancelAndCancelPointer(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 6, 16, 0, 0, 0, time.UTC))

	walFS := sim.NewSimFS(sim.NewRand(91001))
	coldFS := sim.NewSimFS(sim.NewRand(91002))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)

	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	cold, err := coldqueue.Open(coldqueue.Options{
		FS:                    coldFS,
		Clock:                 clk,
		SyncIO:                true,
		PromoteThresholdBytes: 4096,
		MaxStagingBytes:       256 << 10,
	})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = cold.Close() }()

	idxFS := vfs.NewMem()
	idxCache := pebble.NewCache(4 << 20)
	defer idxCache.Unref()
	coldIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/sim-liveload-maint-idx",
		FS:            idxFS,
		Cache:         idxCache,
		MemTableBytes: 1 << 20,
	})
	if err != nil {
		t.Fatalf("OpenPebbleColdIndex: %v", err)
	}
	defer func() { _ = coldIdx.Close() }()

	const (
		shardID uint32             = 31
		vshard  coldqueue.VShardID = 31
	)
	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:                 shardID,
		VShard:                  vshard,
		WAL:                     w,
		Cold:                    cold,
		ColdIndex:               coldIdx,
		Clock:                   clk,
		AutoPersist:             true,
		MaxKHot:                 2,
		MinKHot:                 1,
		L0SlotMaxBytes:          1024,
		DefaultProvisionalTTLMS: 2000,
		DefaultLeaseTTLMS:       30_000,
		PoisonOnFree:            true,
		DisableShallowColdFIFO:  true,
	})
	if err != nil {
		t.Fatalf("OpenShard: %v", err)
	}
	defer func() { _ = sh.Close() }()

	tbl := sh.Table()
	// Set small DefragAgeRewriteLSNWindow before launching background goroutines
	// so live cold blocks (P_anchor) and far-future L3 wheel blocks (P_cancel_l3)
	// get age-rewritten/scrubbed promptly under live load.
	tbl.defragAgeRewriteLSNWindow = 30

	// Distinct scopes: S1 (cancel FIFO + L3), S2 (bulk cancel), S_anchor, S_live.
	pCancelFIFO := perfTestPtr(1, 1, 1, 1, 1)
	pCancelL3 := perfTestPtr(1, 1, 1, 1, 2)
	pBulk := perfTestPtr(1, 1, 1, 2, 1)
	pAnchor := perfTestPtr(1, 1, 1, 3, 1)
	livePtrs := []queue.PointerKey{
		perfTestPtr(1, 1, 1, 4, 1),
		perfTestPtr(1, 1, 1, 4, 2),
		perfTestPtr(1, 1, 1, 4, 3),
		perfTestPtr(1, 1, 1, 4, 4),
	}

	baseNow := clk.NowMS()
	gidCancelFIFO := makeGroupIDWithTS(baseNow-40_000, 1)
	gidCancelL3 := makeGroupIDWithTS(baseNow-35_000, 2)
	gidBulk := makeGroupIDWithTS(baseNow-20_000, 3)
	gidAnchor := makeGroupIDWithTS(baseNow-5_000, 4)

	payload := bytes.Repeat([]byte("live-maint-payload-"), 16)

	var canceledKeys []queue.ItemKey
	// Pre-spill P_cancel_fifo (8 FIFO items).
	for i := range 8 {
		resp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: pCancelFIFO,
			GroupID: gidCancelFIFO,
			ItemID:  []byte(fmt.Sprintf("cancel-fifo-%02d", i)),
			AtMS:    baseNow + int64(i)*10,
			Payload: payload,
		})
		if err != nil {
			t.Fatalf("Enqueue P_cancel_fifo[%d]: %v", i, err)
		}
		canceledKeys = append(canceledKeys, resp.ItemIDHash)
	}

	// Pre-spill P_cancel_l3 (4 far-future L3 wheel items scheduled +30 days).
	l3AtMS := baseNow + (30 * 24 * time.Hour).Milliseconds()
	for i := range 4 {
		resp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: pCancelL3,
			GroupID: gidCancelL3,
			ItemID:  []byte(fmt.Sprintf("cancel-l3-%02d", i)),
			AtMS:    l3AtMS + int64(i)*1000,
			Payload: payload,
		})
		if err != nil {
			t.Fatalf("Enqueue P_cancel_l3[%d]: %v", i, err)
		}
		canceledKeys = append(canceledKeys, resp.ItemIDHash)
	}

	// Pre-spill P_bulk (8 FIFO items) in scope S2.
	for i := range 8 {
		resp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: pBulk,
			GroupID: gidBulk,
			ItemID:  []byte(fmt.Sprintf("bulk-fifo-%02d", i)),
			AtMS:    baseNow + int64(i)*10,
			Payload: payload,
		})
		if err != nil {
			t.Fatalf("Enqueue P_bulk[%d]: %v", i, err)
		}
		canceledKeys = append(canceledKeys, resp.ItemIDHash)
	}

	// Pre-spill P_anchor (6 live FIFO items; stays live in cold throughout).
	anchorWant := make(map[string][]byte, 6)
	for i := range 6 {
		id := fmt.Sprintf("anchor-fifo-%02d", i)
		pl := []byte(fmt.Sprintf("anchor-payload-%02d-%s", i, payload[:32]))
		anchorWant[id] = pl
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: pAnchor,
			GroupID: gidAnchor,
			ItemID:  []byte(id),
			AtMS:    baseNow + int64(i)*10,
			Payload: pl,
		}); err != nil {
			t.Fatalf("Enqueue P_anchor[%d]: %v", i, err)
		}
	}

	// Spill all four sets to cold storage + PebbleColdIndex.
	if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("initial FlushAndCheckpoint: %v", err)
	}
	if st := tbl.Stats(); st.ColdItemCount == 0 || cold.Stats().LiveItems == 0 {
		t.Fatalf("expected spilled cold items before cancel: tblCold=%d coldLive=%d", st.ColdItemCount, cold.Stats().LiveItems)
	}
	if wheelCnt, ok := pointerColdWheelCount(tbl, pCancelL3); !ok || wheelCnt != 4 {
		t.Fatalf("expected P_cancel_l3 coldWheelCount=4 after spill, got ok=%v cnt=%d", ok, wheelCnt)
	}

	// Issue CancelPointer(P_cancel_fifo), CancelPointer(P_cancel_l3), and BulkCancel(S2).
	if err := tbl.CancelPointer(ctx, pCancelFIFO); err != nil {
		t.Fatalf("CancelPointer(P_cancel_fifo): %v", err)
	}
	if err := tbl.CancelPointer(ctx, pCancelL3); err != nil {
		t.Fatalf("CancelPointer(P_cancel_l3): %v", err)
	}
	if err := tbl.BulkCancel(ctx, queue.BulkCancelReq{
		GroupScope: pBulk.Scope.L4,
		StartMS:    baseNow - 25_000,
		EndMS:      baseNow - 15_000,
	}); err != nil {
		t.Fatalf("BulkCancel(S2): %v", err)
	}

	if _, _, pt, rl, _ := tbl.tombstones.Counts(); pt != 2 || rl != 1 {
		t.Fatalf("expected 2 pointer tombstones and 1 bulk rule after cancels, got ptrTombs=%d rules=%d", pt, rl)
	}

	// Launch continuous foreground traffic on P_live_0..P_live_3 keeping
	// appliedLSN > ckptLSN continuously (NO stopped-world quiescence!).
	stopCh := make(chan struct{})
	fgDone := make(chan struct{})
	fgErrCh := make(chan error, 1)
	var fgOps atomic.Int64

	go func() {
		defer close(fgDone)
		var seq uint64
		for {
			select {
			case <-stopCh:
				return
			default:
			}
			seq++
			ptr := livePtrs[seq%uint64(len(livePtrs))]
			now := clk.NowMS()
			gid := makeGroupIDWithTS(now, 1000+seq)
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				GroupID: gid,
				ItemID:  []byte(fmt.Sprintf("live-%d", seq)),
				AtMS:    now,
				Payload: []byte("live-traffic"),
			}); err != nil {
				select {
				case fgErrCh <- fmt.Errorf("fg Enqueue seq=%d: %w", seq, err):
				default:
				}
				return
			}
			cResp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:    ptr,
				MaxItems:   4,
				LeaseTTLMS: 30_000,
				ClientID:   "fg-worker",
			})
			if err != nil {
				select {
				case fgErrCh <- fmt.Errorf("fg ClaimBatch seq=%d: %w", seq, err):
				default:
				}
				return
			}
			for _, it := range cResp.Items {
				if err := tbl.AckLease(ctx, queue.AckLeaseReq{
					ItemIDHash: it.ItemIDHash,
					LeaseToken: it.LeaseToken,
					ClientID:   "fg-worker",
				}); err != nil {
					select {
					case fgErrCh <- fmt.Errorf("fg AckLease seq=%d: %w", seq, err):
					default:
					}
					return
				}
			}
			fgOps.Add(1)
			// Yield briefly so maintenance ticks interleave smoothly under -race -tags lockrank
			// while foreground traffic continuously advances appliedLSN.
			time.Sleep(200 * time.Microsecond)
		}
	}()

	// Ensure foreground traffic is actively running before maintenance begins.
	waitStart := time.Now()
	for fgOps.Load() < 5 {
		select {
		case fgErr := <-fgErrCh:
			close(stopCh)
			<-fgDone
			t.Fatalf("foreground traffic failed early: %v", fgErr)
		default:
		}
		if time.Since(waitStart) > 5*time.Second {
			close(stopCh)
			<-fgDone
			t.Fatalf("foreground traffic failed to start")
		}
		time.Sleep(1 * time.Millisecond)
	}

	// Run bounded maintenance ticks WHILE foreground traffic is actively running.
	const maxTicks = 160
	converged := false
	sawUnscrubbedZero := false
	sawLiveAppliedAhead := false
	totalScrubPasses := 0
	totalScrubbedKeys := 0
	totalTombstonesGCd := 0
	ticksUsed := 0

	for tick := 1; tick <= maxTicks; tick++ {
		ticksUsed = tick
		select {
		case fgErr := <-fgErrCh:
			close(stopCh)
			<-fgDone
			t.Fatalf("foreground traffic failed at tick %d: %v", tick, fgErr)
		default:
		}

		if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
			close(stopCh)
			<-fgDone
			t.Fatalf("tick %d FlushAndCheckpoint: %v", tick, err)
		}
		if err := sh.ReclaimWAL(ctx); err != nil {
			close(stopCh)
			<-fgDone
			t.Fatalf("tick %d ReclaimWAL: %v", tick, err)
		}
		mStats, err := sh.MaintainCold(ctx, clk.NowMS(), 0)
		if err != nil {
			close(stopCh)
			<-fgDone
			t.Fatalf("tick %d MaintainCold: %v", tick, err)
		}
		totalScrubPasses += mStats.ColdIdxScrubPasses
		totalScrubbedKeys += mStats.ColdIdxScrubbedKeys
		totalTombstonesGCd += mStats.TombstonesGCd

		if tbl.appliedLSN.Load() > tbl.CheckpointLSN() {
			sawLiveAppliedAhead = true
		}

		// Cold MUST remain non-empty throughout because P_anchor stays live in cold!
		if tbl.Stats().ColdItemCount == 0 || cold.Stats().LiveItems == 0 {
			close(stopCh)
			<-fgDone
			t.Fatalf("tick %d: cold became empty unexpectedly while P_anchor must stay live (tblCold=%d coldLive=%d)",
				tick, tbl.Stats().ColdItemCount, cold.Stats().LiveItems)
		}

		unscrubbed := tbl.unscrubbedDropLSN.Load()
		_, _, ptrTombs, rules, _ := tbl.tombstones.Counts()
		if unscrubbed == 0 {
			sawUnscrubbedZero = true
		}
		if unscrubbed == 0 && ptrTombs == 0 && rules == 0 {
			converged = true
			break
		}

		// Let foreground traffic advance several more LSNs before next maintenance tick.
		opsBefore := fgOps.Load()
		waitOp := time.Now()
		for fgOps.Load() < opsBefore+3 && time.Since(waitOp) < 50*time.Millisecond {
			time.Sleep(500 * time.Microsecond)
		}
	}

	// Confirm foreground traffic is STILL actively running after convergence!
	opsAtConvergence := fgOps.Load()
	waitMore := time.Now()
	for fgOps.Load() <= opsAtConvergence && time.Since(waitMore) < 2*time.Second {
		time.Sleep(500 * time.Microsecond)
	}
	opsAfterWait := fgOps.Load()
	if tbl.appliedLSN.Load() > tbl.CheckpointLSN() {
		sawLiveAppliedAhead = true
	}

	// Stop foreground traffic cleanly.
	close(stopCh)
	<-fgDone
	select {
	case fgErr := <-fgErrCh:
		t.Fatalf("foreground traffic error: %v", fgErr)
	default:
	}

	if err := tbl.LastApplyError(); err != nil {
		t.Fatalf("unexpected LastApplyError: %v", err)
	}
	if err := tbl.LastColdIdxError(); err != nil {
		t.Fatalf("unexpected LastColdIdxError: %v", err)
	}
	if !converged {
		_, _, pt, rl, _ := tbl.tombstones.Counts()
		t.Fatalf("maintenance did NOT converge under live load within %d ticks: unscrubbedDropLSN=%d ptrTombs=%d rules=%d minLiveSeg=%d walCkpt=%d applied=%d ckpt=%d fgOps=%d",
			maxTicks, tbl.unscrubbedDropLSN.Load(), pt, rl,
			cold.MinLiveSegmentLSN(vshard), w.Checkpoint(shardID),
			tbl.appliedLSN.Load(), tbl.CheckpointLSN(), fgOps.Load())
	}
	if !sawUnscrubbedZero || totalScrubPasses == 0 || totalScrubbedKeys == 0 {
		t.Fatalf("expected ColdIndex.ScrubStep to scrub dead keys and clear unscrubbedDropLSN: sawZero=%v passes=%d scrubbedKeys=%d",
			sawUnscrubbedZero, totalScrubPasses, totalScrubbedKeys)
	}
	if totalTombstonesGCd < 3 {
		t.Fatalf("expected GCTombstones to reclaim >= 3 tombstones/rules, got %d", totalTombstonesGCd)
	}
	if cs := cold.Stats(); cs.WheelBlocks != 0 {
		t.Fatalf("expected canceled L3 wheel block to be scrubbed/reclaimed before tombstone GC, got WheelBlocks=%d (stats=%+v)", cs.WheelBlocks, cs)
	}
	if opsAfterWait <= opsAtConvergence {
		t.Fatalf("expected foreground traffic to still be actively running at convergence: before=%d after=%d", opsAtConvergence, opsAfterWait)
	}
	if !sawLiveAppliedAhead {
		t.Fatalf("expected appliedLSN > ckptLSN under live foreground traffic (no stopped-world quiescence)")
	}

	// Advance SimClock by +31 days, promote due wheel items, and drain ALL pointers.
	clk.Advance(31 * 24 * time.Hour)
	nowAfter := clk.NowMS()
	for range 32 {
		p, err := tbl.PromoteDue(ctx, nowAfter)
		if err != nil {
			t.Fatalf("PromoteDue(+31d): %v", err)
		}
		if p == 0 {
			p2, err := tbl.PromoteDue(ctx, nowAfter)
			if err != nil {
				t.Fatalf("PromoteDue(+31d confirm): %v", err)
			}
			if p2 == 0 {
				break
			}
		}
	}

	// Assert ZERO canceled FIFO/L3 wheel items resurrect!
	for _, canceledPtr := range []queue.PointerKey{pCancelFIFO, pCancelL3, pBulk} {
		resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    canceledPtr,
			MaxItems:   32,
			LeaseTTLMS: 60_000,
			ClientID:   "verify-drainer",
		})
		if err != nil {
			t.Fatalf("ClaimBatch(canceled %+v): %v", canceledPtr, err)
		}
		if len(resp.Items) != 0 {
			t.Fatalf("RESURRECTION: canceled pointer %+v claimed %d items after tombstone GC + 31d advance!", canceledPtr, len(resp.Items))
		}
	}
	for _, k := range canceledKeys {
		if gi, err := tbl.GetItem(ctx, k); !errors.Is(err, queue.ErrNotFound) {
			t.Fatalf("RESURRECTION: GetItem(%x) returned item=%+v err=%v, want ErrNotFound", k, gi, err)
		}
	}
	for _, gid := range [][16]byte{gidCancelFIFO, gidCancelL3, gidBulk} {
		grp, err := tbl.ItemsByGroup(ctx, gid)
		if err != nil {
			t.Fatalf("ItemsByGroup(canceled %x): %v", gid[:8], err)
		}
		if len(grp.Items) != 0 {
			t.Fatalf("RESURRECTION: ItemsByGroup(%x) returned %d canceled items", gid[:8], len(grp.Items))
		}
	}

	// Assert P_anchor drains 100% of its 6 live items intact!
	anchorGot := make(map[string][]byte, len(anchorWant))
	for {
		resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    pAnchor,
			MaxItems:   16,
			LeaseTTLMS: 60_000,
			ClientID:   "anchor-drainer",
		})
		if err != nil {
			t.Fatalf("ClaimBatch(P_anchor): %v", err)
		}
		if len(resp.Items) == 0 {
			break
		}
		for _, it := range resp.Items {
			id := string(it.ItemID)
			wantPL, ok := anchorWant[id]
			if !ok {
				t.Fatalf("P_anchor claimed unexpected item %q", id)
			}
			if _, dup := anchorGot[id]; dup {
				t.Fatalf("P_anchor claimed duplicate item %q", id)
			}
			if !bytes.Equal(it.Payload, wantPL) {
				t.Fatalf("P_anchor payload mismatch for %q", id)
			}
			if it.GroupID != gidAnchor {
				t.Fatalf("P_anchor group mismatch for %q", id)
			}
			anchorGot[id] = append([]byte(nil), it.Payload...)
			if err := tbl.AckLease(ctx, queue.AckLeaseReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: it.LeaseToken,
				ClientID:   "anchor-drainer",
			}); err != nil {
				t.Fatalf("AckLease(P_anchor %q): %v", id, err)
			}
		}
	}
	if len(anchorGot) != len(anchorWant) {
		t.Fatalf("P_anchor drained %d/%d items", len(anchorGot), len(anchorWant))
	}

	// Drain any leftover live items from P_live_0..P_live_3 and verify invariants.
	for _, ptr := range livePtrs {
		for {
			resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:    ptr,
				MaxItems:   32,
				LeaseTTLMS: 60_000,
				ClientID:   "live-drainer",
			})
			if err != nil {
				t.Fatalf("ClaimBatch(live %+v): %v", ptr, err)
			}
			if len(resp.Items) == 0 {
				break
			}
			for _, it := range resp.Items {
				if err := tbl.AckLease(ctx, queue.AckLeaseReq{
					ItemIDHash: it.ItemIDHash,
					LeaseToken: it.LeaseToken,
					ClientID:   "live-drainer",
				}); err != nil {
					t.Fatalf("AckLease(live): %v", err)
				}
			}
		}
	}
	if viols := tbl.VerifyWatchdogInvariants(clk.NowMS()); len(viols) != 0 {
		t.Fatalf("VerifyWatchdogInvariants failed: %+v", viols)
	}

	t.Logf("live-load convergence succeeded in %d ticks (scrubPasses=%d scrubbedKeys=%d tombsGCd=%d) while fgOps=%d->%d, P_anchor=6/6 intact, 0 resurrected",
		ticksUsed, totalScrubPasses, totalScrubbedKeys, totalTombstonesGCd, opsAtConvergence, opsAfterWait)
}

// ============================================================================
// 2. Randomized CancelPointer + BulkCancel + MaintainCold + Inter-Checkpoint Crash Oracle
// ============================================================================

type cancelOracleState uint8

const (
	cancelOracleQueued cancelOracleState = iota
	cancelOracleLeased
	cancelOracleDead
)

type cancelOracleItem struct {
	Pointer    queue.PointerKey
	ItemID     []byte
	ItemIDHash queue.ItemKey
	GroupID    [16]byte
	AtMS       int64
	EnqueueLSN uint64
	Payload    []byte
	State      cancelOracleState
	LeaseToken uint64
	ClientID   string
}

type cancelCrashOracle struct {
	items          map[queue.ItemKey]*cancelOracleItem
	canceledGroups map[[16]byte]bool
	canceledPtrs   map[queue.PointerKey]bool
	allGroups      [][16]byte
	groupSet       map[[16]byte]bool
	maxAtMS        int64
}

func newCancelCrashOracle() *cancelCrashOracle {
	return &cancelCrashOracle{
		items:          make(map[queue.ItemKey]*cancelOracleItem),
		canceledGroups: make(map[[16]byte]bool),
		canceledPtrs:   make(map[queue.PointerKey]bool),
		groupSet:       make(map[[16]byte]bool),
	}
}

func (o *cancelCrashOracle) recordGroup(gid [16]byte) {
	if !o.groupSet[gid] {
		o.groupSet[gid] = true
		o.allGroups = append(o.allGroups, gid)
	}
}

func (o *cancelCrashOracle) sortedLiveKeys(stateFilter *cancelOracleState) []queue.ItemKey {
	keys := make([]queue.ItemKey, 0, len(o.items))
	for k, it := range o.items {
		if it.State == cancelOracleDead {
			continue
		}
		if stateFilter != nil && it.State != *stateFilter {
			continue
		}
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].Less(keys[j]) })
	return keys
}

func (o *cancelCrashOracle) verifyExact(t *testing.T, ctx context.Context, label string, sh *Shard, nowMS int64) {
	t.Helper()
	if sh.NeedsCatchup() {
		t.Fatalf("%s: shard unexpectedly entered NeedsCatchup", label)
	}
	tbl := sh.Table()
	if err := tbl.LastApplyError(); err != nil {
		t.Fatalf("%s: unexpected LastApplyError: %v", label, err)
	}
	if err := tbl.LastColdIdxError(); err != nil {
		t.Fatalf("%s: unexpected LastColdIdxError: %v", label, err)
	}

	// 1. Verify GetItem for EVERY known item (both live and dead!).
	allKeys := make([]queue.ItemKey, 0, len(o.items))
	for k := range o.items {
		allKeys = append(allKeys, k)
	}
	sort.Slice(allKeys, func(i, j int) bool { return allKeys[i].Less(allKeys[j]) })

	liveByGroup := make(map[[16]byte]map[queue.ItemKey]*cancelOracleItem)
	for _, k := range allKeys {
		want := o.items[k]
		got, err := tbl.GetItem(ctx, k)
		if want.State == cancelOracleDead {
			if !errors.Is(err, queue.ErrNotFound) {
				t.Fatalf("%s: dead item %q (%x) resurrected in GetItem: got=%+v err=%v", label, want.ItemID, k, got, err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: live item %q (%x, state=%d) missing from GetItem: %v", label, want.ItemID, k, want.State, err)
		}
		if got.Pointer != want.Pointer {
			t.Fatalf("%s: GetItem(%q) pointer mismatch: got=%+v want=%+v", label, want.ItemID, got.Pointer, want.Pointer)
		}
		if got.GroupID != want.GroupID {
			t.Fatalf("%s: GetItem(%q) GroupID mismatch: got=%x want=%x", label, want.ItemID, got.GroupID[:8], want.GroupID[:8])
		}
		if got.AtMS != want.AtMS {
			t.Fatalf("%s: GetItem(%q) AtMS mismatch: got=%d want=%d", label, want.ItemID, got.AtMS, want.AtMS)
		}
		if got.EnqueueLSN != want.EnqueueLSN {
			t.Fatalf("%s: GetItem(%q) EnqueueLSN mismatch: got=%d want=%d", label, want.ItemID, got.EnqueueLSN, want.EnqueueLSN)
		}
		if !bytes.Equal(got.ItemID, want.ItemID) || !bytes.Equal(got.Payload, want.Payload) {
			t.Fatalf("%s: GetItem(%q) content mismatch: got(id=%q pl=%q) want(id=%q pl=%q)",
				label, want.ItemID, got.ItemID, got.Payload, want.ItemID, want.Payload)
		}
		wantInProg := want.State == cancelOracleLeased
		if got.InProgress != wantInProg {
			t.Fatalf("%s: GetItem(%q) InProgress=%v want %v", label, want.ItemID, got.InProgress, wantInProg)
		}

		m := liveByGroup[want.GroupID]
		if m == nil {
			m = make(map[queue.ItemKey]*cancelOracleItem)
			liveByGroup[want.GroupID] = m
		}
		m[k] = want
	}

	// 2. Verify ItemsByGroup for EVERY group ever created (including empty/canceled ones!).
	for _, gid := range o.allGroups {
		wantMap := liveByGroup[gid]
		resp, err := tbl.ItemsByGroup(ctx, gid)
		if err != nil {
			t.Fatalf("%s: ItemsByGroup(%x): %v", label, gid[:8], err)
		}
		if len(resp.Items) != len(wantMap) {
			t.Fatalf("%s: ItemsByGroup(%x) len=%d want %d", label, gid[:8], len(resp.Items), len(wantMap))
		}
		seen := make(map[queue.ItemKey]bool, len(resp.Items))
		for _, gi := range resp.Items {
			if seen[gi.ItemIDHash] {
				t.Fatalf("%s: ItemsByGroup(%x) duplicate item %x", label, gid[:8], gi.ItemIDHash)
			}
			seen[gi.ItemIDHash] = true
			want, ok := wantMap[gi.ItemIDHash]
			if !ok {
				t.Fatalf("%s: ItemsByGroup(%x) unexpected/resurrected item %x", label, gid[:8], gi.ItemIDHash)
			}
			if gi.Pointer != want.Pointer || gi.AtMS != want.AtMS || gi.EnqueueLSN != want.EnqueueLSN || gi.InProg != (want.State == cancelOracleLeased) {
				t.Fatalf("%s: ItemsByGroup(%x) item %x mismatch: got(ptr=%+v at=%d lsn=%d ip=%v) want(ptr=%+v at=%d lsn=%d ip=%v)",
					label, gid[:8], gi.ItemIDHash,
					gi.Pointer, gi.AtMS, gi.EnqueueLSN, gi.InProg,
					want.Pointer, want.AtMS, want.EnqueueLSN, want.State == cancelOracleLeased)
			}
		}
	}

	if viols := tbl.VerifyWatchdogInvariants(nowMS); len(viols) != 0 {
		t.Fatalf("%s: VerifyWatchdogInvariants failed: %+v", label, viols)
	}
}

// TestSim_RandomizedCancelPointerBulkCancelCrashOracle runs a deterministic
// seeded randomized fault oracle closing the OpCancelPointer waiver blind spot:
// it mixes Enqueue (FIFO + L1/L2/L3 wheel), ClaimBatch/AckLease, MutateItemByID
// (reschedule + delete), CancelItem, CancelGroup, CancelPointer, BulkCancel,
// PromoteDue, MaintainCold, FlushAndCheckpoint, ReclaimWAL, and explicit
// inter-checkpoint SimFS.Crash(PowerLossDropAll) right after MaintainCold and
// mutations WITHOUT checkpointing first.
func TestSim_RandomizedCancelPointerBulkCancelCrashOracle(t *testing.T) {
	seeds := []uint64{1001, 2027, 4099}
	const stepsPerSeed = 140

	for _, seed := range seeds {
		seed := seed
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			runRandomizedCancelCrashSeed(t, seed, stepsPerSeed)
		})
	}
}

func runRandomizedCancelCrashSeed(t *testing.T, seed uint64, steps int) {
	ctx := context.Background()
	rng := rand.New(rand.NewSource(int64(seed)))
	clk := sim.NewSimClock(time.Date(2026, 12, 6, 18, 0, 0, 0, time.UTC))

	walFS := sim.NewSimFS(sim.NewRand(seed*31337 + 1))
	coldFS := sim.NewSimFS(sim.NewRand(seed*65537 + 2))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)

	coldIdxFS := vfs.NewMem()
	coldIdxCache := pebble.NewCache(2 << 20)
	defer coldIdxCache.Unref()

	const (
		shardID uint32             = 41
		vshard  coldqueue.VShardID = 41
		// Long lease TTL during the workload so clock advances for wheel promotion
		// never spuriously expire leases mid-workload; all leased items are acked
		// explicitly before final quiescence drain.
		workloadLeaseTTLMS int64 = int64((30 * 24 * time.Hour) / time.Millisecond)
	)

	openStack := func() (*wal.WAL, *coldqueue.ODirectFIFOWheelStore, *PebbleColdIndex, *Shard) {
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		cold, err := coldqueue.Open(coldqueue.Options{
			FS:                    coldFS,
			Clock:                 clk,
			SyncIO:                true,
			PromoteThresholdBytes: 4096,
			MaxStagingBytes:       256 << 10,
		})
		if err != nil {
			_ = w.Close()
			t.Fatalf("coldqueue.Open: %v", err)
		}
		coldIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           "/coldidx-cancel-oracle",
			FS:            coldIdxFS,
			Cache:         coldIdxCache,
			MemTableBytes: 1 << 20,
		})
		if err != nil {
			_ = cold.Close()
			_ = w.Close()
			t.Fatalf("OpenPebbleColdIndex: %v", err)
		}
		sh, err := OpenShard(ctx, ShardOptions{
			ShardID:                 shardID,
			VShard:                  vshard,
			WAL:                     w,
			Cold:                    cold,
			ColdIndex:               coldIdx,
			Clock:                   clk,
			AutoPersist:             true,
			MaxKHot:                 2,
			MinKHot:                 1,
			L0SlotMaxBytes:          1024,
			DefaultProvisionalTTLMS: 5000,
			DefaultLeaseTTLMS:       workloadLeaseTTLMS,
			PoisonOnFree:            true,
		})
		if err != nil {
			_ = coldIdx.Close()
			_ = cold.Close()
			_ = w.Close()
			t.Fatalf("OpenShard: %v", err)
		}
		sh.Table().defragAgeRewriteLSNWindow = 25
		return w, cold, coldIdx, sh
	}

	w, cold, coldIdx, sh := openStack()
	tbl := sh.Table()
	defer func() {
		if sh != nil {
			_ = sh.Close()
		}
		if coldIdx != nil {
			_ = coldIdx.Close()
		}
		if cold != nil {
			_ = cold.Close()
		}
		if w != nil {
			_ = w.Close()
		}
	}()

	oracle := newCancelCrashOracle()

	// Rotating pool of 6 active pointers across 3 scopes (S0, S1, S2).
	scopeIDs := []uint64{1, 2, 3}
	var nextBucket uint64 = 1
	var allPtrs []queue.PointerKey
	ptrSeen := make(map[queue.PointerKey]bool)
	newPtrInScope := func(scopeNum uint64) queue.PointerKey {
		b := nextBucket
		nextBucket++
		p := perfTestPtr(1, 1, 1, scopeNum, b)
		if !ptrSeen[p] {
			ptrSeen[p] = true
			allPtrs = append(allPtrs, p)
		}
		return p
	}
	activePtrs := make([]queue.PointerKey, 0, 6)
	activePtrScope := make([]uint64, 0, 6)
	for _, sc := range scopeIDs {
		for range 2 {
			activePtrs = append(activePtrs, newPtrInScope(sc))
			activePtrScope = append(activePtrScope, sc)
		}
	}
	var retiredCanceledPtrs []queue.PointerKey

	var liveGroups [][16]byte
	var groupSeq uint64
	nextGroup := func() [16]byte {
		if len(liveGroups) > 0 && rng.Intn(3) != 0 {
			return liveGroups[rng.Intn(len(liveGroups))]
		}
		groupSeq++
		g := makeGroupIDWithTS(clk.NowMS(), groupSeq)
		liveGroups = append(liveGroups, g)
		oracle.recordGroup(g)
		return g
	}

	crashAndReopen := func(label string) {
		t.Helper()
		// Exact integration_fault_test.go crash-reopen pattern:
		// abrupt power loss WITHOUT calling Close on Shard, WAL, or ColdQueueStore!
		walFS.Crash(sim.PowerLossDropAll)
		coldFS.Crash(sim.PowerLossDropAll)
		// Release off-heap mmaps and Pebble LOCK before reopening from durable state.
		if tbl != nil {
			_ = tbl.Close()
		}
		if coldIdx != nil {
			_ = coldIdx.Close()
		}
		sh = nil
		tbl = nil
		coldIdx = nil
		cold = nil
		w = nil

		w, cold, coldIdx, sh = openStack()
		tbl = sh.Table()
		oracle.verifyExact(t, ctx, label, sh, clk.NowMS())
	}

	pickColdOrQueued := func() *cancelOracleItem {
		st := cancelOracleQueued
		keys := oracle.sortedLiveKeys(&st)
		if len(keys) == 0 {
			return nil
		}
		var coldKeys []queue.ItemKey
		for _, k := range keys {
			if gi, err := tbl.GetItem(ctx, k); err == nil && gi.Location == queue.ItemLocCold {
				coldKeys = append(coldKeys, k)
			}
		}
		if len(coldKeys) > 0 && rng.Intn(4) != 0 {
			return oracle.items[coldKeys[rng.Intn(len(coldKeys))]]
		}
		return oracle.items[keys[rng.Intn(len(keys))]]
	}

	pickLeased := func() *cancelOracleItem {
		st := cancelOracleLeased
		keys := oracle.sortedLiveKeys(&st)
		if len(keys) == 0 {
			return nil
		}
		return oracle.items[keys[rng.Intn(len(keys))]]
	}

	pickAnyLive := func() *cancelOracleItem {
		keys := oracle.sortedLiveKeys(nil)
		if len(keys) == 0 {
			return nil
		}
		return oracle.items[keys[rng.Intn(len(keys))]]
	}

	var (
		itemSeq          int
		enqCount         int
		mutateCount      int
		cancelPtrCount   int
		bulkCancelCount  int
		maintCount       int
		ckptCount        int
		interCkptCrashes int
	)

	doEnqueue := func(step int, forcePtr *queue.PointerKey, forceWheel bool) {
		now := clk.NowMS()
		var ptr queue.PointerKey
		if forcePtr != nil {
			ptr = *forcePtr
		} else if len(retiredCanceledPtrs) > 0 && rng.Intn(10) == 0 {
			// Periodically attempt re-enqueue on a previously canceled pointer to
			// exercise both active PointerTombstone rejection and post-GC reuse.
			ptr = retiredCanceledPtrs[rng.Intn(len(retiredCanceledPtrs))]
		} else {
			ptr = activePtrs[rng.Intn(len(activePtrs))]
		}
		gid := nextGroup()
		itemSeq++
		id := []byte(fmt.Sprintf("rc-s%d-i%04d", seed, itemSeq))
		payload := []byte(fmt.Sprintf("rc-payload-s%d-i%04d", seed, itemSeq))

		var atMS int64
		if forceWheel {
			switch rng.Intn(3) {
			case 0:
				atMS = now + 90_000 + int64(rng.Intn(120_000)) // L1 (1m)
			case 1:
				atMS = now + 4_000_000 + int64(rng.Intn(1_800_000)) // L2 (1h)
			default:
				atMS = now + 95_000_000 + int64(rng.Intn(3_600_000)) // L3 (1d)
			}
		} else {
			switch rng.Intn(10) {
			case 0, 1, 2, 3, 4:
				atMS = now + int64(rng.Intn(200)) // immediate FIFO
			case 5:
				atMS = now + 8_000 + int64(rng.Intn(15_000)) // L0
			case 6, 7:
				atMS = now + 90_000 + int64(rng.Intn(120_000)) // L1
			case 8:
				atMS = now + 4_000_000 + int64(rng.Intn(1_800_000)) // L2
			default:
				atMS = now + 95_000_000 + int64(rng.Intn(3_600_000)) // L3
			}
		}

		resp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			GroupID: gid,
			ItemID:  id,
			AtMS:    atMS,
			Payload: payload,
		})
		if errors.Is(err, queue.ErrCanceled) {
			if !oracle.canceledGroups[gid] && !oracle.canceledPtrs[ptr] {
				t.Fatalf("step %d: unexpected ErrCanceled on uncanceled ptr=%+v gid=%x", step, ptr, gid[:8])
			}
			return
		}
		if err != nil {
			t.Fatalf("step %d: Enqueue: %v", step, err)
		}
		enqCount++
		if atMS > oracle.maxAtMS {
			oracle.maxAtMS = atMS
		}
		oracle.items[resp.ItemIDHash] = &cancelOracleItem{
			Pointer:    ptr,
			ItemID:     id,
			ItemIDHash: resp.ItemIDHash,
			GroupID:    gid,
			AtMS:       atMS,
			EnqueueLSN: resp.LSN,
			Payload:    payload,
			State:      cancelOracleQueued,
		}
	}

	doMutate := func(step int) bool {
		oi := pickColdOrQueued()
		if oi == nil {
			oi = pickAnyLive()
		}
		if oi == nil {
			return false
		}
		now := clk.NowMS()
		req := queue.MutateItemByIDReq{ItemIDHash: oi.ItemIDHash}
		if oi.State == cancelOracleQueued && rng.Intn(2) == 0 {
			req.UnleasedOnly = true
		}
		if rng.Intn(3) == 0 {
			req.Delete = true
		} else {
			req.HasAtMS = true
			switch rng.Intn(4) {
			case 0:
				req.NewAtMS = now + int64(rng.Intn(300))
			case 1:
				req.NewAtMS = now + 90_000 + int64(rng.Intn(90_000))
			case 2:
				req.NewAtMS = now + 4_200_000 + int64(rng.Intn(1_000_000))
			default:
				req.NewAtMS = now + 95_000_000 + int64(rng.Intn(2_000_000))
			}
		}
		if err := tbl.MutateItemByID(ctx, req); err != nil {
			t.Fatalf("step %d: MutateItemByID(%q, %+v): %v", step, oi.ItemID, req, err)
		}
		mutateCount++
		if req.Delete {
			oi.State = cancelOracleDead
			oi.LeaseToken = 0
		} else if req.HasAtMS {
			oi.AtMS = req.NewAtMS
			if oi.AtMS > oracle.maxAtMS {
				oracle.maxAtMS = oi.AtMS
			}
			if oi.State == cancelOracleLeased {
				oi.State = cancelOracleQueued
				oi.LeaseToken = 0
			}
		}
		return true
	}

	doCancelPointer := func(step int) {
		// Prefer an active pointer that currently has live items so CancelPointer
		// actually cancels real hot/L0/cold FIFO/wheel/inProg state.
		bestIdx := rng.Intn(len(activePtrs))
		for idx, p := range activePtrs {
			hasLive := false
			for _, it := range oracle.items {
				if it.State != cancelOracleDead && it.Pointer == p {
					hasLive = true
					break
				}
			}
			if hasLive && rng.Intn(2) == 0 {
				bestIdx = idx
				break
			}
		}
		ptr := activePtrs[bestIdx]
		if err := tbl.CancelPointer(ctx, ptr); err != nil {
			t.Fatalf("step %d: CancelPointer(%+v): %v", step, ptr, err)
		}
		cancelPtrCount++
		oracle.canceledPtrs[ptr] = true
		for _, it := range oracle.items {
			if it.State != cancelOracleDead && it.Pointer == ptr {
				it.State = cancelOracleDead
				it.LeaseToken = 0
			}
		}
		retiredCanceledPtrs = append(retiredCanceledPtrs, ptr)
		// Rotate a fresh pointer in the same scope into the active pool!
		activePtrs[bestIdx] = newPtrInScope(activePtrScope[bestIdx])
	}

	doBulkCancel := func(step int) {
		now := clk.NowMS()
		idx := rng.Intn(len(activePtrs))
		scope := activePtrs[idx].Scope.L4
		startMS := now - int64(5_000+rng.Intn(90_000))
		endMS := now - int64(rng.Intn(2_000))
		if endMS < startMS {
			endMS = now
		}
		if err := tbl.BulkCancel(ctx, queue.BulkCancelReq{
			GroupScope: scope,
			StartMS:    startMS,
			EndMS:      endMS,
		}); err != nil {
			t.Fatalf("step %d: BulkCancel: %v", step, err)
		}
		cancelLSN := w.ShardDurableLSN(shardID)
		bulkCancelCount++
		for _, it := range oracle.items {
			if it.State == cancelOracleDead {
				continue
			}
			ts := coldqueue.GroupTimestampMS(it.GroupID)
			if it.Pointer.Scope.L4 == scope && it.EnqueueLSN <= cancelLSN && ts >= startMS && ts <= endMS {
				it.State = cancelOracleDead
				it.LeaseToken = 0
			}
		}
	}

	// Seed initial items across all active pointers (both FIFO and wheel) + initial checkpoint
	// so cold storage and PebbleColdIndex have rich state from step 0.
	for i := range activePtrs {
		p := activePtrs[i]
		for j := range 4 {
			doEnqueue(-1, &p, j == 3)
		}
	}
	if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("seed FlushAndCheckpoint: %v", err)
	}
	ckptCount++

	for step := 0; step < steps; step++ {
		clk.Advance(time.Duration(250+rng.Intn(2_500)) * time.Millisecond)
		now := clk.NowMS()

		op := rng.Intn(100)
		switch {
		case op < 30: // Enqueue (FIFO + L0/L1/L2/L3 wheel)
			doEnqueue(step, nil, false)
			// Occasionally enqueue a burst of 3 items on one pointer to force cold spills.
			if rng.Intn(3) == 0 {
				p := activePtrs[rng.Intn(len(activePtrs))]
				doEnqueue(step, &p, false)
				doEnqueue(step, &p, rng.Intn(2) == 0)
			}

		case op < 44: // ClaimBatch
			ptr := activePtrs[rng.Intn(len(activePtrs))]
			cid := fmt.Sprintf("w-%d", rng.Intn(3))
			resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:    ptr,
				MaxItems:   1 + rng.Intn(3),
				LeaseTTLMS: workloadLeaseTTLMS,
				ClientID:   cid,
			})
			if err != nil {
				t.Fatalf("step %d: ClaimBatch: %v", step, err)
			}
			for _, ci := range resp.Items {
				oi, ok := oracle.items[ci.ItemIDHash]
				if !ok || oi.State != cancelOracleQueued {
					t.Fatalf("step %d: ClaimBatch returned non-queued item %q (%x) state=%v", step, ci.ItemID, ci.ItemIDHash, oi)
				}
				if oi.Pointer != ptr || oi.GroupID != ci.GroupID || oi.AtMS != ci.AtMS ||
					oi.EnqueueLSN != ci.EnqueueLSN || !bytes.Equal(oi.ItemID, ci.ItemID) || !bytes.Equal(oi.Payload, ci.Payload) {
					t.Fatalf("step %d: ClaimBatch item %q metadata/payload mismatch", step, ci.ItemID)
				}
				oi.State = cancelOracleLeased
				oi.LeaseToken = ci.LeaseToken
				oi.ClientID = cid
			}

		case op < 54: // AckLease
			oi := pickLeased()
			if oi == nil {
				break
			}
			if err := tbl.AckLease(ctx, queue.AckLeaseReq{
				ItemIDHash: oi.ItemIDHash,
				LeaseToken: oi.LeaseToken,
				ClientID:   oi.ClientID,
			}); err != nil {
				t.Fatalf("step %d: AckLease(%q): %v", step, oi.ItemID, err)
			}
			oi.State = cancelOracleDead
			oi.LeaseToken = 0

		case op < 65: // MutateItemByID (reschedule + delete, preferring cold)
			doMutate(step)

		case op < 70: // CancelItem
			oi := pickAnyLive()
			if oi == nil {
				break
			}
			if err := tbl.CancelItem(ctx, queue.CancelItemReq{
				Pointer:    oi.Pointer,
				ItemIDHash: oi.ItemIDHash,
				GroupID:    oi.GroupID,
			}); err != nil {
				t.Fatalf("step %d: CancelItem(%q): %v", step, oi.ItemID, err)
			}
			oi.State = cancelOracleDead
			oi.LeaseToken = 0

		case op < 74: // CancelGroup
			if len(liveGroups) == 0 {
				break
			}
			gid := liveGroups[rng.Intn(len(liveGroups))]
			if err := tbl.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gid}); err != nil {
				t.Fatalf("step %d: CancelGroup: %v", step, err)
			}
			oracle.canceledGroups[gid] = true
			for _, it := range oracle.items {
				if it.State != cancelOracleDead && it.GroupID == gid {
					it.State = cancelOracleDead
					it.LeaseToken = 0
				}
			}

		case op < 80: // CancelPointer (with rotating fresh pointer pool!)
			doCancelPointer(step)

		case op < 85: // BulkCancel
			doBulkCancel(step)

		case op < 89: // PromoteDue (occasionally advancing SimClock)
			if rng.Intn(2) == 0 {
				clk.Advance(time.Duration(10+rng.Intn(120)) * time.Second)
			}
			if _, err := tbl.PromoteDue(ctx, clk.NowMS()); err != nil {
				t.Fatalf("step %d: PromoteDue: %v", step, err)
			}

		case op < 93: // MaintainCold
			if _, err := sh.MaintainCold(ctx, now, 0); err != nil {
				t.Fatalf("step %d: MaintainCold: %v", step, err)
			}
			maintCount++

		case op < 95: // FlushAndCheckpoint + ReclaimWAL
			if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
				t.Fatalf("step %d: FlushAndCheckpoint: %v", step, err)
			}
			if err := sh.ReclaimWAL(ctx); err != nil {
				t.Fatalf("step %d: ReclaimWAL: %v", step, err)
			}
			ckptCount++

		default: // Explicit inter-checkpoint mutation + MaintainCold + PowerLossDropAll WITHOUT checkpointing!
			switch rng.Intn(3) {
			case 0:
				doMutate(step)
			case 1:
				doCancelPointer(step)
			default:
				doBulkCancel(step)
			}
			if _, err := sh.MaintainCold(ctx, clk.NowMS(), 0); err != nil {
				t.Fatalf("step %d: pre-crash MaintainCold: %v", step, err)
			}
			maintCount++
			// Optionally issue one more uncheckpointed mutation right after MaintainCold!
			if rng.Intn(2) == 0 {
				doMutate(step)
			}
			crashAndReopen(fmt.Sprintf("seed=%d/step=%d(inter-ckpt-crash)", seed, step))
			interCkptCrashes++
		}
	}

	// Guarantee at least one explicit inter-checkpoint crash after CancelPointer +
	// BulkCancel + Mutate + MaintainCold for every seed.
	if interCkptCrashes == 0 {
		doCancelPointer(steps)
		doBulkCancel(steps)
		doMutate(steps)
		if _, err := sh.MaintainCold(ctx, clk.NowMS(), 0); err != nil {
			t.Fatalf("final pre-crash MaintainCold: %v", err)
		}
		crashAndReopen(fmt.Sprintf("seed=%d/final-inter-ckpt-crash", seed))
		interCkptCrashes++
	}

	// ========================================================================
	// Final Quiescence: Ack leased items, advance clock past all far-future
	// wheel items, promote, drain ALL pointers, sweep cold, assert exact parity.
	// ========================================================================
	// 1. Ack all currently leased oracle items (verifying leases survived all crashes).
	leasedState := cancelOracleLeased
	for _, k := range oracle.sortedLiveKeys(&leasedState) {
		oi := oracle.items[k]
		if err := tbl.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: oi.ItemIDHash,
			LeaseToken: oi.LeaseToken,
			ClientID:   oi.ClientID,
		}); err != nil {
			t.Fatalf("quiescence AckLease(%q): %v", oi.ItemID, err)
		}
		oi.State = cancelOracleDead
		oi.LeaseToken = 0
	}

	// 2. Advance clock past all far-future wheel items (+48h buffer) and promote all due items.
	advanceTo := oracle.maxAtMS + (48 * time.Hour).Milliseconds()
	if cur := clk.NowMS(); advanceTo > cur {
		clk.Advance(time.Duration(advanceTo-cur) * time.Millisecond)
	}
	nowFinal := clk.NowMS()
	for pass := 0; pass < 64; pass++ {
		p, err := tbl.PromoteDue(ctx, nowFinal)
		if err != nil {
			t.Fatalf("quiescence PromoteDue pass %d: %v", pass, err)
		}
		if p == 0 {
			p2, err := tbl.PromoteDue(ctx, nowFinal)
			if err != nil {
				t.Fatalf("quiescence PromoteDue confirm pass %d: %v", pass, err)
			}
			if p2 == 0 {
				break
			}
		}
	}

	// Verify GetItem and ItemsByGroup match oracle 100% before draining.
	oracle.verifyExact(t, ctx, fmt.Sprintf("seed=%d/quiescence-pre-drain", seed), sh, nowFinal)

	queuedState := cancelOracleQueued
	wantDrainCount := len(oracle.sortedLiveKeys(&queuedState))

	// 3. Drain EVERY pointer ever created and verify EXACT set of live oracle items.
	drained := make(map[queue.ItemKey]bool, wantDrainCount)
	for _, ptr := range allPtrs {
		for {
			resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:    ptr,
				MaxItems:   32,
				LeaseTTLMS: 60_000,
				ClientID:   "quiescence-drainer",
			})
			if err != nil {
				t.Fatalf("quiescence ClaimBatch(%+v): %v", ptr, err)
			}
			if len(resp.Items) == 0 {
				break
			}
			for _, ci := range resp.Items {
				if drained[ci.ItemIDHash] {
					t.Fatalf("quiescence: DUPLICATE item claimed %q (%x)", ci.ItemID, ci.ItemIDHash)
				}
				oi, ok := oracle.items[ci.ItemIDHash]
				if !ok || oi.State != cancelOracleQueued {
					t.Fatalf("quiescence: RESURRECTED/unexpected item claimed %q (%x), oracle=%+v", ci.ItemID, ci.ItemIDHash, oi)
				}
				if oi.Pointer != ptr || oi.GroupID != ci.GroupID || oi.AtMS != ci.AtMS ||
					oi.EnqueueLSN != ci.EnqueueLSN || !bytes.Equal(oi.ItemID, ci.ItemID) || !bytes.Equal(oi.Payload, ci.Payload) {
					t.Fatalf("quiescence: claimed item %q content/meta mismatch", ci.ItemID)
				}
				if err := tbl.AckLease(ctx, queue.AckLeaseReq{
					ItemIDHash: ci.ItemIDHash,
					LeaseToken: ci.LeaseToken,
					ClientID:   "quiescence-drainer",
				}); err != nil {
					t.Fatalf("quiescence AckLease(%q): %v", ci.ItemID, err)
				}
				drained[ci.ItemIDHash] = true
				oi.State = cancelOracleDead
				oi.LeaseToken = 0
			}
		}
	}

	if len(drained) != wantDrainCount {
		t.Fatalf("quiescence: drained %d items, want %d (lost items!)", len(drained), wantDrainCount)
	}
	if rem := oracle.sortedLiveKeys(nil); len(rem) != 0 {
		t.Fatalf("quiescence: %d live oracle items were never drained!", len(rem))
	}

	// 4. Sweep all lazily-canceled/superseded cold copies to zero.
	for pass := 0; pass < 64; pass++ {
		if _, err := tbl.PromoteDue(ctx, nowFinal); err != nil {
			t.Fatalf("quiescence sweep PromoteDue pass %d: %v", pass, err)
		}
		ms, err := sh.MaintainCold(ctx, nowFinal+120_000, 0)
		if err != nil {
			t.Fatalf("quiescence sweep MaintainCold pass %d: %v", pass, err)
		}
		if tbl.Stats().ColdItemCount == 0 && cold.Stats().LiveItems == 0 &&
			ms.FIFOItemsTrimmed == 0 && ms.WheelItemsTrimmed == 0 && ms.DefragReclaimed == 0 && ms.BlocksFreed == 0 {
			break
		}
	}
	if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("quiescence final FlushAndCheckpoint: %v", err)
	}
	if err := sh.ReclaimWAL(ctx); err != nil {
		t.Fatalf("quiescence final ReclaimWAL: %v", err)
	}
	if _, err := sh.MaintainCold(ctx, nowFinal+120_000, 0); err != nil {
		t.Fatalf("quiescence final MaintainCold: %v", err)
	}

	// 5. Final exact oracle parity (every item dead) + full conservation check!
	oracle.verifyExact(t, ctx, fmt.Sprintf("seed=%d/quiescence-final", seed), sh, nowFinal)
	st := tbl.Stats()
	cs := cold.Stats()
	if st.ColdItemCount != 0 || st.BacklogSize != 0 || st.InProgCount != 0 || cs.LiveItems != 0 {
		t.Fatalf("quiescence conservation FAILED: ColdItemCount=%d BacklogSize=%d InProgCount=%d cold.LiveItems=%d (tbl=%+v cold=%+v)",
			st.ColdItemCount, st.BacklogSize, st.InProgCount, cs.LiveItems, st, cs)
	}

	t.Logf("seed=%d: enq=%d mut=%d cancelPtr=%d bulkCancel=%d maint=%d ckpt=%d interCkptCrashes=%d drained=%d ptrs=%d",
		seed, enqCount, mutateCount, cancelPtrCount, bulkCancelCount, maintCount, ckptCount, interCkptCrashes, len(drained), len(allPtrs))
}
