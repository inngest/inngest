package queue

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand"
	"sort"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/coldqueue"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/wal"
)

// ============================================================================
// End-to-End SimFS Fault Injection, Reference Oracle & Quiescence Conservation
// ============================================================================

type e2eOracleItem struct {
	Pointer          PointerKey
	ItemID           []byte
	ItemIDHash       uint64
	GroupID          [16]byte
	AtMS             int64
	EnqueueLSN       uint64
	Payload          []byte
	InProg           bool
	LeaseToken       uint64
	LeaseExpiresAtMS int64
	Provisional      bool
	ClientID         string
}

type e2eZombieHandle struct {
	Pointer    PointerKey
	ItemIDHash uint64
	LeaseToken uint64
	ClientID   string
}

type e2eOracle struct {
	items           map[uint64]*e2eOracleItem
	acked           map[uint64]bool
	canceledItems   map[uint64]bool
	canceledGroups  map[[16]byte]uint64
	parked          map[PointerKey]int64
	sequential      map[PointerKey]bool
	bulkRules       []BulkCancelRule
	maxAtMS         int64
	maxParkTTLMS    int64
	totalEnqueued   int
	totalAcked      int
	totalCanceled   int
	zombies         []e2eZombieHandle
	zombieRejected  int
}

func newE2EOracle(maxParkTTLMS int64) *e2eOracle {
	return &e2eOracle{
		items:          make(map[uint64]*e2eOracleItem),
		acked:          make(map[uint64]bool),
		canceledItems:  make(map[uint64]bool),
		canceledGroups: make(map[[16]byte]uint64),
		parked:         make(map[PointerKey]int64),
		sequential:     make(map[PointerKey]bool),
		maxParkTTLMS:   maxParkTTLMS,
	}
}

func (o *e2eOracle) backlogCount() int64 {
	var n int64
	for _, it := range o.items {
		if !it.InProg {
			n++
		}
	}
	return n
}

func (o *e2eOracle) inProgCount() int64 {
	var n int64
	for _, it := range o.items {
		if it.InProg {
			n++
		}
	}
	return n
}

func (o *e2eOracle) inProgForPointer(ptr PointerKey) int {
	n := 0
	for _, it := range o.items {
		if it.InProg && it.Pointer == ptr {
			n++
		}
	}
	return n
}

func (o *e2eOracle) recordZombie(it *e2eOracleItem) {
	if it.LeaseToken == 0 {
		return
	}
	o.zombies = append(o.zombies, e2eZombieHandle{
		Pointer:    it.Pointer,
		ItemIDHash: it.ItemIDHash,
		LeaseToken: it.LeaseToken,
		ClientID:   it.ClientID,
	})
	if len(o.zombies) > 64 {
		o.zombies = o.zombies[len(o.zombies)-64:]
	}
}

func (o *e2eOracle) verifyParity(t *testing.T, label string, tbl *Table, nowMS int64) {
	t.Helper()
	st := tbl.Stats()
	if st.BacklogSize != o.backlogCount() {
		t.Fatalf("%s: BacklogSize mismatch: table=%d oracle=%d (hot=%d l0=%d cold=%d)",
			label, st.BacklogSize, o.backlogCount(), st.HotItemCount, st.L0ItemCount, st.ColdItemCount)
	}
	if st.InProgCount != o.inProgCount() {
		t.Fatalf("%s: InProgCount mismatch: table=%d oracle=%d", label, st.InProgCount, o.inProgCount())
	}
	if st.BacklogSize != st.HotItemCount+st.L0ItemCount+st.ColdItemCount {
		t.Fatalf("%s: BacklogSize %d != hot(%d)+l0(%d)+cold(%d)",
			label, st.BacklogSize, st.HotItemCount, st.L0ItemCount, st.ColdItemCount)
	}
	for ptr, seq := range o.sequential {
		if seq && o.inProgForPointer(ptr) > 1 {
			t.Fatalf("%s: sequential pointer %+v has %d in-progress items", label, ptr, o.inProgForPointer(ptr))
		}
	}
	// Verify ItemsByGroup parity for all live groups.
	groups := make(map[[16]byte]int)
	for _, it := range o.items {
		groups[it.GroupID]++
	}
	for gid, want := range groups {
		resp, err := tbl.ItemsByGroup(context.Background(), gid)
		if err != nil {
			t.Fatalf("%s: ItemsByGroup: %v", label, err)
		}
		if len(resp.Items) != want {
			t.Fatalf("%s: ItemsByGroup(%x) len=%d want %d", label, gid[:8], len(resp.Items), want)
		}
	}
	if viols := tbl.VerifyWatchdogInvariants(nowMS); len(viols) != 0 {
		t.Fatalf("%s: VerifyWatchdogInvariants failed: %+v", label, viols)
	}
}

func verifyTelemetryAndDeathsCoherent(t *testing.T, label string, tbl *Table, nowMS int64, otherTbl *Table) {
	t.Helper()
	cds := tbl.ClientDeathStats()
	for _, c := range cds.Clients {
		if c.ActiveLeases < 0 {
			t.Fatalf("%s: negative ActiveLeases for %q: %+v", label, c.ClientID, c)
		}
	}
	// Verify cross-shard merge of ClientDeathSnapshot is coherent.
	var otherCDS ClientDeathSnapshot
	if otherTbl != nil {
		otherCDS = otherTbl.ClientDeathStats()
	}
	mergedDeaths := MergeClientDeathSnapshots(cds, otherCDS)
	if len(cds.Clients) > 0 && len(mergedDeaths.Clients) == 0 {
		t.Fatalf("%s: MergeClientDeathSnapshots dropped clients", label)
	}

	snap := tbl.TelemetrySnapshot(nowMS, TopKOptions{TopN: 10})
	if snap.BacklogSize < 0 || snap.InProgCount < 0 || snap.TotalWIP != snap.BacklogSize+snap.InProgCount {
		t.Fatalf("%s: incoherent telemetry aggregate counts: %+v", label, snap)
	}
	for _, ll := range snap.FunctionLittlesLaw {
		if ll.BacklogSize < 0 || ll.InProgCount < 0 || ll.TotalWIP != ll.BacklogSize+ll.InProgCount {
			t.Fatalf("%s: incoherent Function Little's Law metrics: %+v", label, ll)
		}
	}
	for _, ll := range snap.EnvLittlesLaw {
		if ll.BacklogSize < 0 || ll.InProgCount < 0 || ll.TotalWIP != ll.BacklogSize+ll.InProgCount {
			t.Fatalf("%s: incoherent Env Little's Law metrics: %+v", label, ll)
		}
	}
	for i := range snap.BucketDepthBins {
		if snap.BucketDepthBins[i] < 0 || snap.SystemLatencyBinsMS[i] < 0 || snap.SojournLatencyBinsMS[i] < 0 || snap.ExecDurationBinsMS[i] < 0 {
			t.Fatalf("%s: negative histogram bin %d", label, i)
		}
	}
	var otherSnap TopKSnapshot
	if otherTbl != nil {
		otherSnap = otherTbl.TelemetrySnapshot(nowMS, TopKOptions{TopN: 10})
	} else {
		otherSnap = snap
	}
	mergedSnap := MergeTopKSnapshots(snap, otherSnap)
	if mergedSnap.BacklogSize != snap.BacklogSize+otherSnap.BacklogSize ||
		mergedSnap.InProgCount != snap.InProgCount+otherSnap.InProgCount ||
		mergedSnap.TotalWIP != snap.TotalWIP+otherSnap.TotalWIP {
		t.Fatalf("%s: MergeTopKSnapshots mismatch: got (%d,%d,%d) want (%d,%d,%d)",
			label,
			mergedSnap.BacklogSize, mergedSnap.InProgCount, mergedSnap.TotalWIP,
			snap.BacklogSize+otherSnap.BacklogSize, snap.InProgCount+otherSnap.InProgCount, snap.TotalWIP+otherSnap.TotalWIP)
	}
	for i := range snap.BucketDepthBins {
		if mergedSnap.BucketDepthBins[i] != snap.BucketDepthBins[i]+otherSnap.BucketDepthBins[i] {
			t.Fatalf("%s: MergeTopKSnapshots BucketDepthBins[%d] mismatch", label, i)
		}
	}
}

func TestEndToEndSimFSFaultAndQuiescence(t *testing.T) {
	modes := []struct {
		name string
		mode sim.PowerLossMode
	}{
		{"PowerLossDropAll", sim.PowerLossDropAll},
		{"PowerLossReorderSubset", sim.PowerLossReorderSubset},
		{"PowerLossTornPage", sim.PowerLossTornPage},
	}

	seeds := []int64{42, 101, 1337, 2026}

	for _, tc := range modes {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			for _, seed := range seeds {
				seed := seed
				t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
					runEndToEndFaultSeed(t, seed, tc.mode, 260)
				})
			}
		})
	}
}

func runEndToEndFaultSeed(t *testing.T, seed int64, crashMode sim.PowerLossMode, steps int) {
	ctx := context.Background()
	rng := rand.New(rand.NewSource(seed))
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))

	walFS := sim.NewSimFS(sim.NewRand(uint64(seed)*31337 + uint64(crashMode) + 1))
	coldFS := sim.NewSimFS(sim.NewRand(uint64(seed)*65537 + uint64(crashMode) + 2))
	// Enforce strict 4 KiB O_DIRECT alignment on every single coldqueue disk I/O!
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)

	const (
		shardID      uint32             = 11
		vshard       coldqueue.VShardID = 11
		maxParkTTLMS int64              = 5000
	)

	openStack := func() (*wal.WAL, *coldqueue.ODirectFIFOWheelStore, *walQueueLog, *Table) {
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		cold, err := coldqueue.Open(coldqueue.Options{
			FS:                    coldFS,
			Clock:                 clk,
			SyncIO:                true,
			PromoteThresholdBytes: 64 << 10,
			MaxStagingBytes:       256 << 10,
		})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		if err := cold.Recover(ctx); err != nil {
			t.Fatalf("cold.Recover: %v", err)
		}
		qlog := newWALQueueLog(w, shardID, 1, true, true)
		obs := &recordingObserver{}
		tbl, err := NewTable(TableOptions{
			VShard:                  vshard,
			Log:                     qlog,
			Clock:                   clk,
			Cold:                    cold,
			Observer:                obs,
			MaxKHot:                 5,
			MinKHot:                 2,
			L0SlotMaxBytes:          1024,
			MaxParkTTLMS:            maxParkTTLMS,
			DefaultProvisionalTTLMS: 1500,
			DefaultLeaseTTLMS:       4000,
			PoisonOnFree:            true,
		})
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}
		qlog.BindTable(tbl)
		return w, cold, qlog, tbl
	}

	w, cold, qlog, tbl := openStack()
	defer func() {
		if tbl != nil {
			_ = tbl.Close()
		}
		if cold != nil {
			_ = cold.Close()
		}
		if w != nil {
			_ = w.Close()
		}
	}()

	oracle := newE2EOracle(maxParkTTLMS)

	ptrs := []PointerKey{
		makePtr(1, 0, 10), // sequential
		makePtr(1, 1, 11),
		makePtr(2, 0, 20),
		makePtr(2, 1, 21), // sequential
		makePtr(3, 0, 30),
		makePtr(3, 1, 31),
	}
	seqPtr := map[PointerKey]bool{
		ptrs[0]: true,
		ptrs[3]: true,
	}
	clients := []string{"worker-a", "worker-b", "worker-c", "worker-d"}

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

	pickLeased := func() *e2eOracleItem {
		var list []*e2eOracleItem
		for _, it := range oracle.items {
			if it.InProg {
				list = append(list, it)
			}
		}
		if len(list) == 0 {
			return nil
		}
		sort.Slice(list, func(i, j int) bool { return list[i].ItemIDHash < list[j].ItemIDHash })
		return list[rng.Intn(len(list))]
	}

	crashAndReplay := func(step int) {
		t.Helper()
		// Abrupt power loss without calling Close on WAL or ColdQueueStore!
		walFS.Crash(crashMode)
		coldFS.Crash(crashMode)
		tbl = nil
		cold = nil
		w = nil

		w, cold, qlog, tbl = openStack()

		var ckptLSN uint64
		if ckpt, ok := cold.LatestCheckpoint(vshard); ok {
			if err := tbl.RestoreFromCheckpoint(ckpt); err != nil {
				t.Fatalf("step %d: RestoreFromCheckpoint: %v", step, err)
			}
			ckptLSN = ckpt.CheckpointLSN
		}

		persisted := w.PersistedCommittedLSN(shardID)
		durable := w.ShardDurableLSN(shardID)
		replayEnd := min(persisted, durable)
		if replayEnd > ckptLSN {
			err := w.ReplayShardRange(shardID, ckptLSN+1, replayEnd, func(rec wal.Record) error {
				if rec.Type != recQueueOp {
					return nil
				}
				if err := tbl.AddReplicated(rec.LSN, rec.Payload); err != nil {
					return err
				}
				if err := tbl.Commit(rec.LSN); err != nil {
					return err
				}
				tbl.SetPersistedCommitLSN(rec.LSN)
				return nil
			})
			if err != nil {
				t.Fatalf("step %d: WAL replay (%d..%d): %v", step, ckptLSN+1, replayEnd, err)
			}
		}
		oracle.verifyParity(t, fmt.Sprintf("step=%d(post-crash)", step), tbl, clk.NowMS())
	}

	crashes := 0
	checkpoints := 0
	defrags := 0

	for step := 0; step < steps; step++ {
		clk.Advance(time.Duration(250+rng.Intn(1200)) * time.Millisecond)
		now := clk.NowMS()

		op := rng.Intn(100)
		switch {
		case op < 26: // Mixed Enqueue: immediate, L0, L1 (1m), L2 (1h), L3 (1d)
			ptr := ptrs[rng.Intn(len(ptrs))]
			gid := nextGroup()
			itemSeq++
			id := []byte(fmt.Sprintf("e2e-s%d-m%d-i%d", seed, crashMode, itemSeq))
			payload := []byte(fmt.Sprintf("payload-%d-%d", seed, itemSeq))

			var atMS int64
			switch rng.Intn(10) {
			case 0, 1, 2, 3:
				atMS = now + int64(rng.Intn(400)) // immediate / headWindow -> cold FIFO
			case 4, 5:
				atMS = now + 7_000 + int64(rng.Intn(15_000)) // DRAM L0 wheel
			case 6, 7:
				atMS = now + 90_000 + int64(rng.Intn(180_000)) // Cold L1 wheel (1m)
			case 8:
				atMS = now + 4_000_000 + int64(rng.Intn(1_800_000)) // Cold L2 wheel (1h)
			case 9:
				atMS = now + 90_000_000 + int64(rng.Intn(3_600_000)) // Cold L3 wheel (1d)
			}

			isSeq := seqPtr[ptr]
			resp, err := tbl.Enqueue(ctx, EnqueueReq{
				Pointer:    ptr,
				ItemID:     id,
				GroupID:    gid,
				AtMS:       atMS,
				Sequential: isSeq,
				Payload:    payload,
			})
			_, grpCanceled := oracle.canceledGroups[gid]
			if grpCanceled {
				if !errors.Is(err, ErrCanceled) {
					t.Fatalf("step %d: expected ErrCanceled for canceled group, got %v", step, err)
				}
				break
			}
			if err != nil {
				t.Fatalf("step %d: Enqueue: %v", step, err)
			}
			if isSeq {
				oracle.sequential[ptr] = true
			}
			if atMS > oracle.maxAtMS {
				oracle.maxAtMS = atMS
			}
			oracle.totalEnqueued++
			oracle.items[resp.ItemIDHash] = &e2eOracleItem{
				Pointer:    ptr,
				ItemID:     id,
				ItemIDHash: resp.ItemIDHash,
				GroupID:    gid,
				AtMS:       atMS,
				EnqueueLSN: resp.LSN,
				Payload:    payload,
			}

		case op < 44: // ClaimBatch (provisional & confirmed across multiple ClientIDs)
			ptr := ptrs[rng.Intn(len(ptrs))]
			cid := clients[rng.Intn(len(clients))]
			prov := rng.Intn(2) == 0
			ttl := int64(1500 + rng.Intn(3500))
			resp, err := tbl.ClaimBatch(ctx, ClaimBatchReq{
				Pointer:     ptr,
				MaxItems:    1 + rng.Intn(3),
				Provisional: prov,
				LeaseTTLMS:  ttl,
				ClientID:    cid,
			})
			if err != nil {
				t.Fatalf("step %d: ClaimBatch: %v", step, err)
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
					t.Fatalf("step %d: sequential pointer overlapped in-progress item", step)
				}
			}
			for _, ci := range resp.Items {
				if oracle.canceledItems[ci.ItemIDHash] || oracle.acked[ci.ItemIDHash] {
					t.Fatalf("step %d: canceled or already-acked item %x was claimed!", step, ci.ItemIDHash)
				}
				oi, ok := oracle.items[ci.ItemIDHash]
				if !ok || oi.InProg {
					t.Fatalf("step %d: ClaimBatch returned unknown or already-inprog item %x", step, ci.ItemIDHash)
				}
				if !bytes.Equal(oi.Payload, ci.Payload) {
					t.Fatalf("step %d: payload mismatch: got %q want %q", step, ci.Payload, oi.Payload)
				}
				oi.InProg = true
				oi.LeaseToken = ci.LeaseToken
				oi.LeaseExpiresAtMS = ci.LeaseExpiresAtMS
				oi.Provisional = ci.Provisional
				oi.ClientID = cid
			}

		case op < 51: // ExtendLease / ConfirmLease
			oi := pickLeased()
			if oi == nil {
				break
			}
			newTTL := int64(2500 + rng.Intn(4000))
			if oi.Provisional && rng.Intn(2) == 0 {
				if err := tbl.ConfirmLease(ctx, ConfirmLeaseReq{
					ItemIDHash: oi.ItemIDHash,
					LeaseToken: oi.LeaseToken,
					LeaseTTLMS: newTTL,
					ClientID:   oi.ClientID,
				}); err != nil {
					t.Fatalf("step %d: ConfirmLease: %v", step, err)
				}
			} else {
				if err := tbl.ExtendLease(ctx, ExtendLeaseReq{
					ItemIDHash:    oi.ItemIDHash,
					LeaseToken:    oi.LeaseToken,
					NewLeaseTTLMS: newTTL,
					Confirm:       true,
					ClientID:      oi.ClientID,
				}); err != nil {
					t.Fatalf("step %d: ExtendLease: %v", step, err)
				}
			}
			oi.LeaseExpiresAtMS = now + newTTL
			oi.Provisional = false

		case op < 60: // AckLease
			oi := pickLeased()
			if oi == nil {
				break
			}
			if oracle.acked[oi.ItemIDHash] {
				t.Fatalf("step %d: duplicate ack attempt on %x", step, oi.ItemIDHash)
			}
			if err := tbl.AckLease(ctx, AckLeaseReq{
				ItemIDHash: oi.ItemIDHash,
				LeaseToken: oi.LeaseToken,
				ClientID:   oi.ClientID,
			}); err != nil {
				t.Fatalf("step %d: AckLease: %v", step, err)
			}
			oracle.recordZombie(oi)
			oracle.acked[oi.ItemIDHash] = true
			oracle.totalAcked++
			delete(oracle.items, oi.ItemIDHash)
			delete(oracle.parked, oi.Pointer)

		case op < 67: // CommitLease (atomic ack + enqueue follow-up)
			oi := pickLeased()
			if oi == nil {
				break
			}
			nextPtr := ptrs[rng.Intn(len(ptrs))]
			nextGID := nextGroup()
			if _, canceled := oracle.canceledGroups[nextGID]; canceled {
				break
			}
			itemSeq++
			id := []byte(fmt.Sprintf("e2e-commit-%d-%d", seed, itemSeq))
			pl := []byte(fmt.Sprintf("commit-pl-%d", itemSeq))
			atMS := now + int64(rng.Intn(2000))
			isSeq := seqPtr[nextPtr]
			resps, err := tbl.CommitLease(ctx, CommitLeaseReq{
				Ack: AckLeaseReq{ItemIDHash: oi.ItemIDHash, LeaseToken: oi.LeaseToken, ClientID: oi.ClientID},
				Next: []EnqueueReq{{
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
			oracle.recordZombie(oi)
			oracle.acked[oi.ItemIDHash] = true
			oracle.totalAcked++
			delete(oracle.items, oi.ItemIDHash)
			delete(oracle.parked, oi.Pointer)
			if isSeq {
				oracle.sequential[nextPtr] = true
			}
			if atMS > oracle.maxAtMS {
				oracle.maxAtMS = atMS
			}
			oracle.totalEnqueued++
			oracle.items[resps[0].ItemIDHash] = &e2eOracleItem{
				Pointer:    nextPtr,
				ItemID:     id,
				ItemIDHash: resps[0].ItemIDHash,
				GroupID:    nextGID,
				AtMS:       atMS,
				EnqueueLSN: resps[0].LSN,
				Payload:    pl,
			}

		case op < 72: // UnclaimAndPark
			oi := pickLeased()
			if oi == nil {
				break
			}
			parkTTL := int64(500 + rng.Intn(9000))
			if err := tbl.UnclaimAndPark(ctx, UnclaimAndParkReq{
				Pointer:   oi.Pointer,
				Items:     []AckLeaseReq{{ItemIDHash: oi.ItemIDHash, LeaseToken: oi.LeaseToken, ClientID: oi.ClientID}},
				ParkTTLMS: parkTTL,
				ClientID:  oi.ClientID,
			}); err != nil {
				t.Fatalf("step %d: UnclaimAndPark: %v", step, err)
			}
			oracle.recordZombie(oi)
			oi.InProg = false
			oi.LeaseToken = 0
			oracle.parked[oi.Pointer] = clampParkWakeAtMS(now, 0, parkTTL, maxParkTTLMS)

		case op < 78: // Scavenge (executor deaths!)
			scav, err := tbl.Scavenge(ctx, ScavengeReq{MaxItems: 64})
			if err != nil {
				t.Fatalf("step %d: Scavenge: %v", step, err)
			}
			wantRequeued := 0
			for _, it := range oracle.items {
				if it.InProg && it.LeaseExpiresAtMS <= now {
					oracle.recordZombie(it)
					it.InProg = false
					it.LeaseToken = 0
					if !it.Provisional && !oracle.sequential[it.Pointer] {
						it.AtMS = now
					}
					it.Provisional = false
					wantRequeued++
				}
			}
			if scav.Requeued != wantRequeued {
				t.Fatalf("step %d: Scavenge requeued=%d want %d", step, scav.Requeued, wantRequeued)
			}

		case op < 83: // Zombie stale-token retries (Ack / Extend / Unclaim MUST fail!)
			if len(oracle.zombies) == 0 {
				break
			}
			z := oracle.zombies[rng.Intn(len(oracle.zombies))]
			switch rng.Intn(3) {
			case 0:
				err := tbl.AckLease(ctx, AckLeaseReq{ItemIDHash: z.ItemIDHash, LeaseToken: z.LeaseToken, ClientID: z.ClientID})
				if !errors.Is(err, ErrInvalidLease) {
					t.Fatalf("step %d: zombie AckLease expected ErrInvalidLease, got %v", step, err)
				}
			case 1:
				err := tbl.ExtendLease(ctx, ExtendLeaseReq{ItemIDHash: z.ItemIDHash, LeaseToken: z.LeaseToken, NewLeaseTTLMS: 2000, ClientID: z.ClientID})
				if !errors.Is(err, ErrInvalidLease) && !errors.Is(err, ErrCanceled) {
					t.Fatalf("step %d: zombie ExtendLease expected ErrInvalidLease/ErrCanceled, got %v", step, err)
				}
			case 2:
				err := tbl.UnclaimAndPark(ctx, UnclaimAndParkReq{
					Pointer:   z.Pointer,
					Items:     []AckLeaseReq{{ItemIDHash: z.ItemIDHash, LeaseToken: z.LeaseToken, ClientID: z.ClientID}},
					ParkTTLMS: 1000,
					ClientID:  z.ClientID,
				})
				if !errors.Is(err, ErrInvalidLease) {
					t.Fatalf("step %d: zombie UnclaimAndPark expected ErrInvalidLease, got %v", step, err)
				}
			}
			oracle.zombieRejected++

		case op < 88: // CancelGroup, CancelItem, or BulkCancel
			switch rng.Intn(3) {
			case 0: // CancelGroup
				if len(liveGroups) == 0 {
					break
				}
				gid := liveGroups[rng.Intn(len(liveGroups))]
				if err := tbl.CancelGroup(ctx, CancelGroupReq{GroupID: gid}); err != nil {
					t.Fatalf("step %d: CancelGroup: %v", step, err)
				}
				oracle.canceledGroups[gid] = w.ShardDurableLSN(shardID)
				for h, it := range oracle.items {
					if it.GroupID == gid {
						oracle.recordZombie(it)
						oracle.canceledItems[h] = true
						oracle.totalCanceled++
						delete(oracle.items, h)
					}
				}
			case 1: // CancelItem
				if len(oracle.items) == 0 {
					break
				}
				var pick *e2eOracleItem
				for _, it := range oracle.items {
					if pick == nil || it.ItemIDHash < pick.ItemIDHash {
						pick = it
					}
				}
				if err := tbl.CancelItem(ctx, CancelItemReq{Pointer: pick.Pointer, ItemIDHash: pick.ItemIDHash, GroupID: pick.GroupID}); err != nil {
					t.Fatalf("step %d: CancelItem: %v", step, err)
				}
				oracle.recordZombie(pick)
				oracle.canceledItems[pick.ItemIDHash] = true
				oracle.totalCanceled++
				delete(oracle.items, pick.ItemIDHash)
			case 2: // BulkCancel
				ptr := ptrs[rng.Intn(len(ptrs))]
				startMS := now - 8000
				endMS := now - 500
				if err := tbl.BulkCancel(ctx, BulkCancelReq{GroupScope: ptr.Scope.L4, StartMS: startMS, EndMS: endMS}); err != nil {
					t.Fatalf("step %d: BulkCancel: %v", step, err)
				}
				cancelLSN := w.ShardDurableLSN(shardID)
				oracle.bulkRules = append(oracle.bulkRules, BulkCancelRule{
					GroupScope: ptr.Scope.L4,
					StartMS:    startMS,
					EndMS:      endMS,
					CancelLSN:  cancelLSN,
				})
				for h, it := range oracle.items {
					ts := coldqueue.GroupTimestampMS(it.GroupID)
					if it.Pointer.Scope.L4 == ptr.Scope.L4 && it.EnqueueLSN <= cancelLSN && ts >= startMS && ts <= endMS {
						oracle.recordZombie(it)
						oracle.canceledItems[h] = true
						oracle.totalCanceled++
						delete(oracle.items, h)
					}
				}
			}

		case op < 92: // PromoteDue + UnparkExpired + DefragStep
			if _, err := tbl.PromoteDue(ctx, now); err != nil {
				t.Fatalf("step %d: PromoteDue: %v", step, err)
			}
			if _, err := tbl.UnparkExpired(ctx, now); err != nil {
				t.Fatalf("step %d: UnparkExpired: %v", step, err)
			}
			for p, wake := range oracle.parked {
				if now >= wake {
					delete(oracle.parked, p)
				}
			}
			if _, err := cold.DefragStep(ctx, now+120_000, tbl.makeColdTombstoneCheck()); err != nil {
				t.Fatalf("step %d: DefragStep: %v", step, err)
			}
			defrags++

		case op < 96: // SpillAndCheckpoint (0x13 checkpoint) + coherence check
			pLSN := w.PersistedCommittedLSN(shardID)
			if pLSN > 0 {
				ckpt, wrote, err := tbl.SpillAndCheckpoint(ctx, pLSN)
				if err != nil {
					t.Fatalf("step %d: SpillAndCheckpoint: %v", step, err)
				}
				if wrote {
					checkpoints++
					gen := w.ShardResetGen(shardID)
					if err := qlog.ReclaimWAL(ckpt.CheckpointLSN, gen); err != nil {
						t.Fatalf("step %d: ReclaimWAL: %v", step, err)
					}
					oracle.verifyParity(t, fmt.Sprintf("step=%d(checkpoint)", step), tbl, now)
					verifyTelemetryAndDeathsCoherent(t, fmt.Sprintf("step=%d(checkpoint)", step), tbl, now, nil)
				}
			}

		default: // Abrupt SimFS Crash + Reopen + RestoreFromCheckpoint + WAL Replay!
			crashAndReplay(step)
			crashes++
		}

		oracle.verifyParity(t, fmt.Sprintf("step=%d", step), tbl, clk.NowMS())
	}

	// Ensure at least one mid-workload checkpoint, defrag, and crash executed for every seed.
	if pLSN := w.PersistedCommittedLSN(shardID); pLSN > 0 {
		if _, _, err := tbl.SpillAndCheckpoint(ctx, pLSN); err != nil {
			t.Fatalf("pre-quiescence SpillAndCheckpoint: %v", err)
		}
		checkpoints++
	}
	if crashes == 0 {
		crashAndReplay(steps)
		crashes++
	}

	// ========================================================================
	// FDB-Style Quiescence Conservation Check
	// ========================================================================
	// Advance SimClock past max(AtMS) + 2 days so L3 (1d) -> L2 (1h) -> L1 (1m) -> L0
	// cascades, parks, and leases all expire completely!
	advanceTo := oracle.maxAtMS + int64(48*time.Hour/time.Millisecond)
	if cur := clk.NowMS(); advanceTo > cur {
		clk.Advance(time.Duration(advanceTo-cur) * time.Millisecond)
	}
	now := clk.NowMS()

	// Repeatedly promote due items (cascading L3 -> L2 -> L1 -> head), unpark, scavenge,
	// and drain every pointer until completely quiescent.
	for pass := 0; pass < 32; pass++ {
		if _, err := tbl.PromoteDue(ctx, now); err != nil {
			t.Fatalf("quiescence PromoteDue pass %d: %v", pass, err)
		}
		if _, err := tbl.UnparkExpired(ctx, now); err != nil {
			t.Fatalf("quiescence UnparkExpired pass %d: %v", pass, err)
		}
		for p := range oracle.parked {
			delete(oracle.parked, p)
		}
		if _, err := tbl.Scavenge(ctx, ScavengeReq{MaxItems: 10000}); err != nil {
			t.Fatalf("quiescence Scavenge pass %d: %v", pass, err)
		}
		for _, it := range oracle.items {
			if it.InProg && it.LeaseExpiresAtMS <= now {
				it.InProg = false
				it.LeaseToken = 0
				it.Provisional = false
			}
		}

		if viols := tbl.VerifyWatchdogInvariants(now); len(viols) != 0 {
			t.Fatalf("quiescence watchdog violations pass %d: %+v", pass, viols)
		}

		drainedAny := false
		for _, ptr := range ptrs {
			for {
				c, err := tbl.ClaimBatch(ctx, ClaimBatchReq{
					Pointer:    ptr,
					MaxItems:   32,
					LeaseTTLMS: 60_000,
					ClientID:   "quiescence-drainer",
				})
				if err != nil {
					t.Fatalf("quiescence ClaimBatch: %v", err)
				}
				if len(c.Items) == 0 {
					break
				}
				drainedAny = true
				for _, it := range c.Items {
					if oracle.canceledItems[it.ItemIDHash] {
						t.Fatalf("quiescence: canceled item %x was claimed!", it.ItemIDHash)
					}
					if oracle.acked[it.ItemIDHash] {
						t.Fatalf("quiescence: duplicate claim/ack for item %x!", it.ItemIDHash)
					}
					oi, ok := oracle.items[it.ItemIDHash]
					if !ok {
						t.Fatalf("quiescence: unknown item %x claimed!", it.ItemIDHash)
					}
					if !bytes.Equal(oi.Payload, it.Payload) {
						t.Fatalf("quiescence: payload mismatch for %x", it.ItemIDHash)
					}
					if err := tbl.AckLease(ctx, AckLeaseReq{
						ItemIDHash: it.ItemIDHash,
						LeaseToken: it.LeaseToken,
						ClientID:   "quiescence-drainer",
					}); err != nil {
						t.Fatalf("quiescence AckLease: %v", err)
					}
					oracle.acked[it.ItemIDHash] = true
					oracle.totalAcked++
					delete(oracle.items, it.ItemIDHash)
				}
			}
		}

		st := tbl.Stats()
		if !drainedAny && st.BacklogSize == 0 && st.InProgCount == 0 {
			break
		}
	}

	// Exact oracle conservation: every committed non-canceled item completed, zero
	// canceled items executed, zero duplicate acks!
	if len(oracle.items) != 0 {
		for _, it := range oracle.items {
			tbl.trackerMu.Lock()
			ref, _, tracked := tbl.tracker.GetByItem(it.ItemIDHash)
			tbl.trackerMu.Unlock()
			t.Logf("STUCK item id=%s hash=%x enqLSN=%d atMS=%d now=%d inProg=%v tracked=%v ref=%+v",
				it.ItemID, it.ItemIDHash, it.EnqueueLSN, it.AtMS, now, it.InProg, tracked, ref)
		}
		t.Fatalf("quiescence: %d oracle items never completed! tblStats=%+v coldStats=%+v", len(oracle.items), tbl.Stats(), cold.Stats())
	}
	if oracle.totalAcked+oracle.totalCanceled != oracle.totalEnqueued {
		t.Fatalf("item conservation violation: acked(%d)+canceled(%d) != enqueued(%d)",
			oracle.totalAcked, oracle.totalCanceled, oracle.totalEnqueued)
	}

	// Sweep any lazily-canceled or pre-crash orphaned cold entries via PopFIFO +
	// AdvanceWheel + DefragStep + final empty 0x13 checkpoint.
	tombCheck := tbl.makeColdTombstoneCheck()
	for _, ptr := range ptrs {
		for _, lane := range []coldqueue.LaneID{coldqueue.LanePriority, coldqueue.LaneNormal} {
			for {
				var dummy []coldqueue.ColdItem
				ps, err := cold.PopFIFO(ctx, vshard, ptr.PointerHash(), lane, 256, 16<<20, tombCheck, &dummy)
				if err != nil {
					t.Fatalf("quiescence cold drain PopFIFO: %v", err)
				}
				if len(dummy) != 0 {
					t.Fatalf("quiescence cold drain unexpectedly returned %d live items!", len(dummy))
				}
				if ps.ColdEmpty {
					break
				}
			}
		}
	}
	if _, _, err := cold.AdvanceWheel(ctx, vshard, now, coldqueue.CascadeBudget{
		MaxItems:          10000,
		MaxBytes:          64 << 20,
		PromoteDeadlineMS: now,
	}, tombCheck, func(batch []coldqueue.ColdItem, _ bool) error {
		if len(batch) > 0 {
			return fmt.Errorf("unexpected %d live wheel items at quiescence", len(batch))
		}
		return nil
	}); err != nil {
		t.Fatalf("quiescence AdvanceWheel: %v", err)
	}
	if _, err := cold.DefragStep(ctx, now+120_000, tombCheck); err != nil {
		t.Fatalf("quiescence DefragStep: %v", err)
	}
	if pLSN := w.PersistedCommittedLSN(shardID); pLSN > 0 {
		if _, _, err := tbl.SpillAndCheckpoint(ctx, pLSN); err != nil {
			t.Fatalf("quiescence final SpillAndCheckpoint: %v", err)
		}
	}

	// Verify final Table + ColdQueueStore FDB-style Quiescence Conservation!
	st := tbl.Stats()
	cs := cold.Stats()
	if st.BacklogSize != 0 || st.InProgCount != 0 || st.ReadyPointerCount != 0 ||
		st.HotItemCount != 0 || st.L0ItemCount != 0 || st.ColdItemCount != 0 ||
		st.AllocatedHotChunks != 0 || st.AllocatedHotBytes != 0 {
		t.Fatalf("quiescence Table conservation FAILED: %+v", st)
	}
	if cs.LiveItems != 0 || cs.AllocatedStagingSlabs != 0 || cs.PinnedBlocks != 0 ||
		cs.DedicatedBlocks != 0 || cs.SharedSlabBlocks != 0 || cs.WheelBlocks != 0 ||
		cs.LiveBlocks > 1 || cs.CheckpointBlocks > 1 || cs.LiveBlocks != cs.CheckpointBlocks {
		t.Fatalf("quiescence ColdQueueStore conservation FAILED: %+v", cs)
	}
	if viols := tbl.VerifyWatchdogInvariants(now); len(viols) != 0 {
		t.Fatalf("quiescence post-drain watchdog violations: %+v", viols)
	}
	verifyTelemetryAndDeathsCoherent(t, "quiescence", tbl, now, nil)

	t.Logf("seed=%d mode=%v: enqueued=%d acked=%d canceled=%d zombiesRejected=%d checkpoints=%d defrags=%d crashes=%d coldLiveBlocks=%d(ckpt=%d)",
		seed, crashMode, oracle.totalEnqueued, oracle.totalAcked, oracle.totalCanceled,
		oracle.zombieRejected, checkpoints, defrags, crashes, cs.LiveBlocks, cs.CheckpointBlocks)
}
