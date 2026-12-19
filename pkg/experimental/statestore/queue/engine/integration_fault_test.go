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

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// ============================================================================
// End-to-End SimFS Fault Injection, Reference Oracle & Quiescence Conservation
// ============================================================================

type e2eOracleItem struct {
	Pointer             queue.PointerKey
	ItemID              []byte
	ItemIDHash          queue.ItemKey
	GroupID             [16]byte
	AtMS                int64
	EnqueueLSN          uint64
	Payload             []byte
	Attempt             uint32
	ScavengeCount       uint32
	ProvisionalExpiries        uint32
	DurableProvisionalExpiries uint32
	InProg                     bool
	LeaseToken          uint64
	LeaseExpiresAtMS    int64
	Provisional         bool
	ClientID            string
}

type e2eZombieHandle struct {
	Pointer    queue.PointerKey
	ItemIDHash queue.ItemKey
	LeaseToken uint64
	ClientID   string
}

type e2eOracle struct {
	items          map[queue.ItemKey]*e2eOracleItem
	acked          map[queue.ItemKey]bool
	canceledItems  map[queue.ItemKey]bool
	canceledGroups map[[16]byte]uint64
	parked         map[queue.PointerKey]int64
	sequential     map[queue.PointerKey]bool
	bulkRules      []BulkCancelRule
	maxAtMS        int64
	maxParkTTLMS   int64
	totalEnqueued  int
	totalAcked     int
	totalCanceled  int
	totalDeleted   int
	deleted        map[queue.ItemKey]bool
	totalDropped   int
	dropped        map[queue.ItemKey]bool
	scopes         *scopeControlModel
	zombies        []e2eZombieHandle
	zombieRejected int
}

func newE2EOracle(maxParkTTLMS int64) *e2eOracle {
	return &e2eOracle{
		items:          make(map[queue.ItemKey]*e2eOracleItem),
		acked:          make(map[queue.ItemKey]bool),
		canceledItems:  make(map[queue.ItemKey]bool),
		canceledGroups: make(map[[16]byte]uint64),
		parked:         make(map[queue.PointerKey]int64),
		sequential:     make(map[queue.PointerKey]bool),
		maxParkTTLMS:   maxParkTTLMS,
		deleted:        make(map[queue.ItemKey]bool),
		dropped:        make(map[queue.ItemKey]bool),
		scopes:         newScopeControlModel(),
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

func (o *e2eOracle) inProgForPointer(ptr queue.PointerKey) int {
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

// drop removes an item that Scavenge deleted after its ScavengeCount reached
// scavengeDropLimit.  the item counts as finished in the conservation check.
func (o *e2eOracle) drop(it *e2eOracleItem) {
	o.dropped[it.ItemIDHash] = true
	o.totalDropped++
	delete(o.items, it.ItemIDHash)
}

func (o *e2eOracle) verifyParity(t *testing.T, label string, sh *Shard, nowMS int64) {
	t.Helper()
	if sh.NeedsCatchup() {
		t.Fatalf("%s: Shard unexpectedly entered NeedsCatchup", label)
	}
	tbl := sh.Table()
	st := tbl.Stats()
	wantBacklog := o.backlogCount()
	// Single-accounting-point invariant: cold cancels/deletes/mutates defer
	// decrementing ColdItemCount until PopFIFO/AdvanceWheel/MaintainCold
	// physically removes the dead copy from coldqueue. BacklogSize therefore
	// upper-bounds oracle live backlog whenever ColdItemCount > 0, must never
	// undercount, and must match exactly when ColdItemCount == 0.
	if st.BacklogSize < wantBacklog {
		t.Fatalf("%s: BacklogSize undercount: table=%d oracle=%d (hot=%d l0=%d cold=%d)",
			label, st.BacklogSize, wantBacklog, st.HotItemCount, st.L0ItemCount, st.ColdItemCount)
	}
	if st.HotItemCount+st.L0ItemCount > wantBacklog {
		t.Fatalf("%s: Hot+L0 exceeds oracle backlog: hot(%d)+l0(%d) > oracle(%d) (cold=%d)",
			label, st.HotItemCount, st.L0ItemCount, wantBacklog, st.ColdItemCount)
	}
	if st.ColdItemCount == 0 && st.BacklogSize != wantBacklog {
		t.Fatalf("%s: BacklogSize mismatch with cold=0: table=%d oracle=%d (hot=%d l0=%d)",
			label, st.BacklogSize, wantBacklog, st.HotItemCount, st.L0ItemCount)
	}
	if st.InProgCount != o.inProgCount() {
		t.Fatalf("%s: InProgCount mismatch: table=%d oracle=%d", label, st.InProgCount, o.inProgCount())
	}
	if st.BacklogSize != st.HotItemCount+st.L0ItemCount+st.ColdItemCount+st.PendingFinalizeCount {
		t.Fatalf("%s: BacklogSize %d != hot(%d)+l0(%d)+cold(%d)+pendingFin(%d)",
			label, st.BacklogSize, st.HotItemCount, st.L0ItemCount, st.ColdItemCount, st.PendingFinalizeCount)
	}
	for ptr, seq := range o.sequential {
		if seq && o.inProgForPointer(ptr) > 1 {
			t.Fatalf("%s: sequential pointer %+v has %d in-progress items", label, ptr, o.inProgForPointer(ptr))
		}
	}
	// Verify exact ItemsByGroup parity (exact item IDs, pointers, AtMS, EnqueueLSN, InProg).
	groupItems := make(map[[16]byte]map[queue.ItemKey]*e2eOracleItem)
	for _, it := range o.items {
		m := groupItems[it.GroupID]
		if m == nil {
			m = make(map[queue.ItemKey]*e2eOracleItem)
			groupItems[it.GroupID] = m
		}
		m[it.ItemIDHash] = it
	}
	for gid, wantMap := range groupItems {
		resp, err := tbl.ItemsByGroup(context.Background(), gid)
		if err != nil {
			t.Fatalf("%s: ItemsByGroup: %v", label, err)
		}
		if len(resp.Items) != len(wantMap) {
			t.Fatalf("%s: ItemsByGroup(%x) len=%d want %d", label, gid[:8], len(resp.Items), len(wantMap))
		}
		seen := make(map[queue.ItemKey]bool, len(resp.Items))
		for _, got := range resp.Items {
			if seen[got.ItemIDHash] {
				t.Fatalf("%s: ItemsByGroup(%x) duplicate item %x", label, gid[:8], got.ItemIDHash)
			}
			seen[got.ItemIDHash] = true
			want, ok := wantMap[got.ItemIDHash]
			if !ok {
				t.Fatalf("%s: ItemsByGroup(%x) returned unexpected item %x", label, gid[:8], got.ItemIDHash)
			}
			if got.Pointer != want.Pointer {
				t.Fatalf("%s: item %x pointer mismatch: got %+v want %+v", label, got.ItemIDHash, got.Pointer, want.Pointer)
			}
			if got.AtMS != want.AtMS {
				t.Fatalf("%s: item %x AtMS mismatch: got %d want %d", label, got.ItemIDHash, got.AtMS, want.AtMS)
			}
			if got.EnqueueLSN != want.EnqueueLSN {
				t.Fatalf("%s: item %x EnqueueLSN mismatch: got %d want %d", label, got.ItemIDHash, got.EnqueueLSN, want.EnqueueLSN)
			}
			wantInProg := want.InProg && !want.Provisional
			if got.InProg != wantInProg {
				t.Fatalf("%s: item %x InProg mismatch: got %v want %v (provisional=%v)", label, got.ItemIDHash, got.InProg, wantInProg, want.Provisional)
			}
		}
	}
	// Verify exact recovered revisions, item IDs, and payloads for every live
	// hot/in-progress item directly against the oracle.
	for _, oi := range o.items {
		if oi.InProg {
			if oi.Provisional {
				// Volatile provisional reservations live in provStore (not inProg) and
				// do not survive restart/failover.
				continue
			}
			ip, ok := tbl.inProg.Get(oi.ItemIDHash)
			if !ok {
				t.Fatalf("%s: oracle InProg item %x missing from table.inProg", label, oi.ItemIDHash)
			}
			if ip.Pointer != oi.Pointer || ip.GroupID != oi.GroupID || ip.LeaseToken != oi.LeaseToken ||
				ip.AtMS != oi.AtMS ||
				ip.Attempt != oi.Attempt || ip.ScavengeCount != oi.ScavengeCount ||
				ip.ProvisionalExpiries < oi.DurableProvisionalExpiries || ip.ProvisionalExpiries > oi.ProvisionalExpiries {
				t.Fatalf("%s: InProg item %x metadata mismatch: got(ptr=%v tok=%d at=%d att=%d scav=%d pexp=%d) want(ptr=%v tok=%d at=%d att=%d scav=%d pexp=[%d..%d])",
					label, oi.ItemIDHash,
					ip.Pointer, ip.LeaseToken, ip.AtMS, ip.Attempt, ip.ScavengeCount, ip.ProvisionalExpiries,
					oi.Pointer, oi.LeaseToken, oi.AtMS, oi.Attempt, oi.ScavengeCount, oi.DurableProvisionalExpiries, oi.ProvisionalExpiries)
			}
			oi.ProvisionalExpiries = ip.ProvisionalExpiries
			idB, _, plB, err := tbl.arena.ReadPackedItemCopy(ip.ArenaHandle, ip.EncodedLen)
			if err != nil {
				t.Fatalf("%s: ReadPackedItemCopy(InProg %x): %v", label, oi.ItemIDHash, err)
			}
			if !bytes.Equal(idB, oi.ItemID) || !bytes.Equal(plB, oi.Payload) {
				t.Fatalf("%s: InProg item %x content mismatch: got(id=%q pl=%q) want(id=%q pl=%q)",
					label, oi.ItemIDHash, idB, plB, oi.ItemID, oi.Payload)
			}
			continue
		}
		stripe := tbl.stripeOf(oi.Pointer)
		stripe.mu.Lock()
		ps := stripe.ptrs[oi.Pointer]
		var hot hotEntry
		var inHot bool
		if ps != nil {
			hot, inHot = ps.hw.GetByID(oi.ItemIDHash)
		}
		stripe.mu.Unlock()
		if inHot {
			if hot.AtMS != oi.AtMS || hot.GroupID != oi.GroupID ||
				hot.Attempt != oi.Attempt || hot.ScavengeCount != oi.ScavengeCount ||
				hot.ProvisionalExpiries < oi.DurableProvisionalExpiries || hot.ProvisionalExpiries > oi.ProvisionalExpiries {
				t.Fatalf("%s: Hot item %x metadata mismatch: got(at=%d att=%d scav=%d pexp=%d) want(at=%d att=%d scav=%d pexp=[%d..%d])",
					label, oi.ItemIDHash,
					hot.AtMS, hot.Attempt, hot.ScavengeCount, hot.ProvisionalExpiries,
					oi.AtMS, oi.Attempt, oi.ScavengeCount, oi.DurableProvisionalExpiries, oi.ProvisionalExpiries)
			}
			oi.ProvisionalExpiries = hot.ProvisionalExpiries
			idB, _, plB, err := tbl.arena.ReadPackedItemCopy(hot.ArenaHandle, hot.EncodedLen)
			if err != nil {
				t.Fatalf("%s: ReadPackedItemCopy(Hot %x): %v", label, oi.ItemIDHash, err)
			}
			if !bytes.Equal(idB, oi.ItemID) || !bytes.Equal(plB, oi.Payload) {
				t.Fatalf("%s: Hot item %x content mismatch: got(id=%q pl=%q) want(id=%q pl=%q)",
					label, oi.ItemIDHash, idB, plB, oi.ItemID, oi.Payload)
			}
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
	var otherCDS queue.ClientDeathSnapshot
	if otherTbl != nil {
		otherCDS = otherTbl.ClientDeathStats()
	}
	mergedDeaths := MergeClientDeathSnapshots(cds, otherCDS)
	if len(cds.Clients) > 0 && len(mergedDeaths.Clients) == 0 {
		t.Fatalf("%s: MergeClientDeathSnapshots dropped clients", label)
	}

	snap := tbl.TelemetrySnapshot(nowMS, queue.TopKOptions{TopN: 10})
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
	var otherSnap queue.TopKSnapshot
	if otherTbl != nil {
		otherSnap = otherTbl.TelemetrySnapshot(nowMS, queue.TopKOptions{TopN: 10})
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

	for _, tc := range modes {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			seeds, steps := oracleBudget(endToEndFaultSeeds, endToEndFaultSteps)
			for _, seed := range seeds {
				seed := seed
				t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
					runEndToEndFaultSeed(t, seed, tc.mode, steps)
				})
			}
		})
	}
}

var (
	endToEndFaultSeeds = []int64{42, 101, 1337, 2026}
	endToEndFaultSteps = 260
)

// runEndToEndFaultSeed returns the count of every op in the queue records of
// the real WAL, which TestOpCoverageGate reads.
func runEndToEndFaultSeed(t *testing.T, seed int64, crashMode sim.PowerLossMode, steps int) *opCounts {
	ctx := context.Background()
	rng := rand.New(rand.NewSource(seed))
	enableOraclePlacementBuggify(t, seed)
	// xrng drives the scope, mutate and lease-variant operations.  it is a
	// separate stream, so the base workload of each seed does not change.
	xrng := rand.New(rand.NewSource(seed*7919 + int64(crashMode)))
	ops := &opCounts{}
	var tail walOpTail
	var prioVersion uint64
	mutates, coldMutates := 0, 0
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))

	walFS := sim.NewSimFS(sim.NewRand(uint64(seed)*31337 + uint64(crashMode) + 1))
	coldFS := sim.NewSimFS(sim.NewRand(uint64(seed)*65537 + uint64(crashMode) + 2))
	// Enforce strict 4 KiB O_DIRECT alignment on every single coldqueue disk I/O!
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	// Durable PebbleColdIndex backed by an in-memory VFS so ColdIndex persists
	// across simulated crashes and reopens just like in production.
	coldIdxFS := vfs.NewMem()
	coldIdxCache := pebble.NewCache(2 << 20)
	defer coldIdxCache.Unref()

	const (
		shardID      uint32             = 11
		vshard       coldqueue.VShardID = 11
		maxParkTTLMS int64              = 5000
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
			PromoteThresholdBytes: 64 << 10,
			MaxStagingBytes:       256 << 10,
		})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		coldIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           "/coldidx",
			FS:            coldIdxFS,
			Cache:         coldIdxCache,
			MemTableBytes: 1 << 20,
		})
		if err != nil {
			t.Fatalf("OpenPebbleColdIndex: %v", err)
		}
		obs := &recordingObserver{}
		sh, err := OpenShard(ctx, ShardOptions{
			ShardID:                 shardID,
			VShard:                  vshard,
			WAL:                     w,
			Cold:                    cold,
			ColdIndex:               coldIdx,
			Clock:                   clk,
			Observer:                obs,
			Term:                    1,
			AutoPersist:             true,
			MaxKHot:                 5,
			MinKHot:                 2,
			L0SlotMaxBytes:          1024,
			MaxParkTTLMS:            maxParkTTLMS,
			DefaultProvisionalTTLMS: 1500,
			DefaultLeaseTTLMS:       4000,
			PoisonOnFree:            true,
		})
		if err != nil {
			t.Fatalf("OpenShard: %v", err)
		}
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

	oracle := newE2EOracle(maxParkTTLMS)
	scopes := oracle.scopes

	ptrs := []queue.PointerKey{
		makePtr(1, 0, 10), // sequential
		makePtr(1, 1, 11),
		makePtr(2, 0, 20),
		makePtr(2, 1, 21), // sequential
		makePtr(3, 0, 30),
		makePtr(3, 1, 31),
	}
	seqPtr := map[queue.PointerKey]bool{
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
		sort.Slice(list, func(i, j int) bool { return list[i].ItemIDHash.Less(list[j].ItemIDHash) })
		return list[rng.Intn(len(list))]
	}

	pickConfirmed := func() *e2eOracleItem {
		var list []*e2eOracleItem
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

	crashAndReplay := func(step int) {
		t.Helper()
		tail.drain(w, shardID, ops)
		// Abrupt power loss without calling Close on Shard, WAL, or ColdQueueStore!
		walFS.Crash(crashMode)
		coldFS.Crash(crashMode)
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

		// Real queue.Shard recovery: ColdQueueStore.Recover + install-marker/WAL-loss
		// checks + 0x13 checkpoint restore + ColdIndex epoch reconciliation +
		// bounded WAL replay strictly > ckptLSN.
		w, cold, coldIdx, sh = openStack()
		tbl = sh.Table()
		// Volatile provisional reservations are primary-local DRAM state and
		// are intentionally dropped on process crash / restart.
		for _, it := range oracle.items {
			it.DurableProvisionalExpiries = 0
			if it.InProg && it.Provisional {
				oracle.recordZombie(it)
				it.InProg = false
				it.Provisional = false
				it.LeaseToken = 0
				it.LeaseExpiresAtMS = 0
			}
		}
		oracle.verifyParity(t, fmt.Sprintf("step=%d(post-crash)", step), sh, clk.NowMS())
		requireColdCopiesAt(t, ctx, tbl, fmt.Sprintf("step=%d(post-crash)", step))
	}

	crashes := 0
	checkpoints := 0
	defrags := 0

	for step := 0; step < steps; step++ {
		clk.Advance(time.Duration(250+rng.Intn(1200)) * time.Millisecond)
		now := clk.NowMS()

		switch x := xrng.Intn(100); {
		case x < 14: // MutateItemByID, mostly on a cold item
			leased := x >= 11
			oi := pickE2EX(xrng, tbl, oracle, leased, !leased)
			if oi == nil {
				break
			}
			wasCold := false
			if gi, err := tbl.GetItem(ctx, oi.ItemIDHash); err == nil && gi.Location == queue.ItemLocCold {
				wasCold = true
			}
			req := randomMutateReq(xrng, oi.ItemIDHash, func() int64 {
				switch xrng.Intn(3) {
				case 0:
					return now + int64(xrng.Intn(400))
				case 1:
					return now + 7_000 + int64(xrng.Intn(15_000))
				default:
					return now + 90_000 + int64(xrng.Intn(180_000))
				}
			})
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
			mutates++
			if wasCold {
				coldMutates++
			}
			if req.Delete {
				oracle.recordZombie(oi)
				oracle.deleted[oi.ItemIDHash] = true
				oracle.totalDeleted++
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
				oracle.recordZombie(oi)
				oi.InProg = false
				oi.LeaseToken = 0
				oi.Provisional = false
			}
			if req.HasAtMS {
				oi.AtMS = req.NewAtMS
				oracle.maxAtMS = max(oracle.maxAtMS, oi.AtMS)
				if oi.InProg {
					oracle.recordZombie(oi)
					oi.InProg = false
					oi.LeaseToken = 0
					oi.Provisional = false
				}
			}
			if req.ResetAttempt {
				oi.Attempt = 0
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
				if !errors.Is(err, queue.ErrCanceled) {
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
			resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:     ptr,
				MaxItems:    1 + rng.Intn(3),
				Provisional: prov,
				LeaseTTLMS:  ttl,
				ClientID:    cid,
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
					t.Fatalf("step %d: sequential pointer overlapped in-progress item", step)
				}
			}
			for idx, ci := range resp.Items {
				if idx > 0 {
					prev := resp.Items[idx-1]
					if ci.AtMS < prev.AtMS || (ci.AtMS == prev.AtMS && ci.ItemIDHash.Compare(prev.ItemIDHash) <= 0) {
						t.Fatalf("step %d: ClaimBatch out-of-order: prev=(%d,%x) cur=(%d,%x)",
							step, prev.AtMS, prev.ItemIDHash, ci.AtMS, ci.ItemIDHash)
					}
				}
				if oracle.canceledItems[ci.ItemIDHash] || oracle.acked[ci.ItemIDHash] || oracle.deleted[ci.ItemIDHash] || oracle.dropped[ci.ItemIDHash] {
					t.Fatalf("step %d: canceled, deleted, dropped or already-acked item %x was claimed!", step, ci.ItemIDHash)
				}
				oi, ok := oracle.items[ci.ItemIDHash]
				if !ok || oi.InProg {
					t.Fatalf("step %d: ClaimBatch returned unknown or already-inprog item %x", step, ci.ItemIDHash)
				}
				if !bytes.Equal(oi.ItemID, ci.ItemID) {
					t.Fatalf("step %d: ItemID mismatch: got %q want %q", step, ci.ItemID, oi.ItemID)
				}
				if !bytes.Equal(oi.Payload, ci.Payload) {
					t.Fatalf("step %d: payload mismatch: got %q want %q", step, ci.Payload, oi.Payload)
				}
				if ci.GroupID != oi.GroupID || ci.AtMS != oi.AtMS || ci.EnqueueLSN != oi.EnqueueLSN ||
					ci.Attempt != oi.Attempt || ci.ScavengeCount != oi.ScavengeCount ||
					ci.ProvisionalExpiries < oi.DurableProvisionalExpiries || ci.ProvisionalExpiries > oi.ProvisionalExpiries {
					t.Fatalf("step %d: claimed item %x revision/meta mismatch: got(at=%d lsn=%d att=%d scav=%d pexp=%d) want(at=%d lsn=%d att=%d scav=%d pexp=[%d..%d])",
						step, ci.ItemIDHash,
						ci.AtMS, ci.EnqueueLSN, ci.Attempt, ci.ScavengeCount, ci.ProvisionalExpiries,
						oi.AtMS, oi.EnqueueLSN, oi.Attempt, oi.ScavengeCount, oi.DurableProvisionalExpiries, oi.ProvisionalExpiries)
				}
				oi.ProvisionalExpiries = ci.ProvisionalExpiries
				oi.InProg = true
				oi.LeaseToken = ci.LeaseToken
				oi.LeaseExpiresAtMS = ci.LeaseExpiresAtMS
				oi.Provisional = ci.Provisional
				oi.ClientID = cid
			}

		case op < 51: // ExtendLease / ConfirmLease / Requeue (with payload replacement)
			oi := pickLeased()
			if oi == nil {
				break
			}
			if op == 50 && !oi.Provisional {
				newPayload := []byte(fmt.Sprintf("requeued-pl-%d-%d-att%d", seed, step, oi.Attempt+1))
				newAt := now + int64(rng.Intn(1000))
				if oracle.sequential[oi.Pointer] {
					newAt = oi.AtMS
				}
				req := queue.RequeueReq{
					ItemIDHash:     oi.ItemIDHash,
					LeaseToken:     oi.LeaseToken,
					NewAtMS:        newAt,
					Payload:        newPayload,
					ReplacePayload: true,
					ClientID:       oi.ClientID,
				}
				if xrng.Intn(2) == 0 {
					a := uint32(xrng.Intn(5))
					req.Attempt = &a
				}
				if err := tbl.Requeue(ctx, req); err != nil {
					t.Fatalf("step %d: Requeue: %v", step, err)
				}
				oracle.recordZombie(oi)
				oi.InProg = false
				oi.LeaseToken = 0
				oi.Provisional = false
				oi.Attempt++
				if req.Attempt != nil {
					oi.Attempt = *req.Attempt
				}
				oi.AtMS = newAt
				oi.Payload = newPayload
				if newAt > oracle.maxAtMS {
					oracle.maxAtMS = newAt
				}
				break
			}
			newTTL := int64(2500 + rng.Intn(4000))
			var err error
			if oi.Provisional && rng.Intn(2) == 0 {
				err = tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{
					ItemIDHash: oi.ItemIDHash,
					LeaseToken: oi.LeaseToken,
					LeaseTTLMS: newTTL,
					ClientID:   oi.ClientID,
				})
			} else {
				err = tbl.ExtendLease(ctx, queue.ExtendLeaseReq{
					ItemIDHash:    oi.ItemIDHash,
					LeaseToken:    oi.LeaseToken,
					NewLeaseTTLMS: newTTL,
					Confirm:       true,
					ClientID:      oi.ClientID,
				})
			}
			if oi.Provisional && scopes.pointerPaused(oi.Pointer) {
				if !errors.Is(err, queue.ErrInvalidLease) {
					t.Fatalf("step %d: ConfirmLease on paused scope: got %v, want ErrInvalidLease", step, err)
				}
				oracle.recordZombie(oi)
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

		case op < 60: // AckLease
			oi := pickConfirmed()
			if oi == nil {
				break
			}
			if oracle.acked[oi.ItemIDHash] {
				t.Fatalf("step %d: duplicate ack attempt on %x", step, oi.ItemIDHash)
			}
			var idemTTL int64
			if xrng.Intn(3) == 0 {
				idemTTL = 60_000
			}
			if err := tbl.AckLease(ctx, queue.AckLeaseReq{
				ItemIDHash:       oi.ItemIDHash,
				LeaseToken:       oi.LeaseToken,
				ClientID:         oi.ClientID,
				IdempotencyTTLMS: idemTTL,
			}); err != nil {
				t.Fatalf("step %d: AckLease: %v", step, err)
			}
			oracle.recordZombie(oi)
			oracle.acked[oi.ItemIDHash] = true
			oracle.totalAcked++
			delete(oracle.items, oi.ItemIDHash)
			delete(oracle.parked, oi.Pointer)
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

		case op < 67: // CommitLease (atomic ack + enqueue follow-up)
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
			id := []byte(fmt.Sprintf("e2e-commit-%d-%d", seed, itemSeq))
			pl := []byte(fmt.Sprintf("commit-pl-%d", itemSeq))
			atMS := now + int64(rng.Intn(2000))
			isSeq := seqPtr[nextPtr]
			resps, err := tbl.CommitLease(ctx, queue.CommitLeaseReq{
				Ack: queue.AckLeaseReq{ItemIDHash: oi.ItemIDHash, LeaseToken: oi.LeaseToken, ClientID: oi.ClientID},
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
			if err := tbl.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
				Pointer:   oi.Pointer,
				Items:     []queue.AckLeaseReq{{ItemIDHash: oi.ItemIDHash, LeaseToken: oi.LeaseToken, ClientID: oi.ClientID}},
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
			scav, err := tbl.Scavenge(ctx, queue.ScavengeReq{MaxItems: 64})
			if err != nil {
				t.Fatalf("step %d: Scavenge: %v", step, err)
			}
			wantRequeued := 0
			for _, it := range oracle.items {
				if it.InProg && it.LeaseExpiresAtMS <= now {
					oracle.recordZombie(it)
					it.InProg = false
					it.LeaseToken = 0
					if it.Provisional {
						it.ProvisionalExpiries++
					} else {
						var dropped bool
						it.Attempt, it.ScavengeCount, dropped = scavengeConfirmed(it.Attempt, it.ScavengeCount)
						if dropped {
							oracle.drop(it)
							continue
						}
						if !oracle.sequential[it.Pointer] {
							it.AtMS = now
						}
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
				err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: z.ItemIDHash, LeaseToken: z.LeaseToken, ClientID: z.ClientID})
				if !errors.Is(err, queue.ErrInvalidLease) {
					t.Fatalf("step %d: zombie AckLease expected ErrInvalidLease, got %v", step, err)
				}
			case 1:
				err := tbl.ExtendLease(ctx, queue.ExtendLeaseReq{ItemIDHash: z.ItemIDHash, LeaseToken: z.LeaseToken, NewLeaseTTLMS: 2000, ClientID: z.ClientID})
				if !errors.Is(err, queue.ErrInvalidLease) && !errors.Is(err, queue.ErrCanceled) {
					t.Fatalf("step %d: zombie ExtendLease expected ErrInvalidLease/ErrCanceled, got %v", step, err)
				}
			case 2:
				err := tbl.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
					Pointer:   z.Pointer,
					Items:     []queue.AckLeaseReq{{ItemIDHash: z.ItemIDHash, LeaseToken: z.LeaseToken, ClientID: z.ClientID}},
					ParkTTLMS: 1000,
					ClientID:  z.ClientID,
				})
				if !errors.Is(err, queue.ErrInvalidLease) {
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
				if err := tbl.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gid}); err != nil {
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
					if pick == nil || it.ItemIDHash.Less(pick.ItemIDHash) {
						pick = it
					}
				}
				if err := tbl.CancelItem(ctx, queue.CancelItemReq{Pointer: pick.Pointer, ItemIDHash: pick.ItemIDHash, GroupID: pick.GroupID}); err != nil {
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
				if err := tbl.BulkCancel(ctx, queue.BulkCancelReq{GroupScope: ptr.Scope.L4, StartMS: startMS, EndMS: endMS}); err != nil {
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

		case op < 92: // PromoteDue + UnparkExpired + MaintainCold (TrimDeadHead/Wheel + DefragStepItems + GCTombstones)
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
			// Pin minCatchupSnapLSN=1 mid-workload so group tombstones aren't
			// GC'd out from under oracle.canceledGroups while still exercising
			// TrimDeadHead, TrimDeadWheel, and DefragStepItems. Quiescence runs
			// MaintainCold with minCatchupSnapLSN=0 for full tombstone GC.
			if _, err := sh.MaintainCold(ctx, now+120_000, 1); err != nil {
				t.Fatalf("step %d: MaintainCold: %v", step, err)
			}
			defrags++

		case op < 96: // Shard.FlushAndCheckpoint (0x13 checkpoint) + ReclaimWAL + coherence check
			tail.drain(w, shardID, ops)
			ckptLSN, err := sh.FlushAndCheckpoint(ctx)
			if err != nil {
				t.Fatalf("step %d: FlushAndCheckpoint: %v", step, err)
			}
			if ckptLSN > 0 {
				for _, it := range oracle.items {
					it.DurableProvisionalExpiries = it.ProvisionalExpiries
				}
				checkpoints++
				if err := sh.ReclaimWAL(ctx); err != nil {
					t.Fatalf("step %d: ReclaimWAL: %v", step, err)
				}
				oracle.verifyParity(t, fmt.Sprintf("step=%d(checkpoint)", step), sh, now)
				requireColdCopiesAt(t, ctx, tbl, fmt.Sprintf("step=%d(checkpoint)", step))
				verifyTelemetryAndDeathsCoherent(t, fmt.Sprintf("step=%d(checkpoint)", step), tbl, now, nil)
			}

		default: // Abrupt SimFS Crash + Reopen via queue.Shard + Exact Oracle Verification!
			crashAndReplay(step)
			crashes++
		}

		oracle.verifyParity(t, fmt.Sprintf("step=%d", step), sh, clk.NowMS())
		scopes.verify(t, fmt.Sprintf("step=%d", step), tbl, ptrs)
		requireColdCopies(t, ctx, tbl, step)
		tail.drain(w, shardID, ops)
	}

	// Ensure at least one mid-workload checkpoint, defrag, and crash executed for every seed.
	if ckptLSN, err := sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("pre-quiescence FlushAndCheckpoint: %v", err)
	} else if ckptLSN > 0 {
		if err := sh.ReclaimWAL(ctx); err != nil {
			t.Fatalf("pre-quiescence ReclaimWAL: %v", err)
		}
		checkpoints++
	}
	if crashes == 0 {
		crashAndReplay(steps)
		crashes++
	}

	// ========================================================================
	// FDB-Style Quiescence Conservation & Exact Order/Revision/Payload Check
	// ========================================================================
	// Advance SimClock past max(AtMS) + 2 days so L3 (1d) -> L2 (1h) -> L1 (1m) -> L0
	// cascades, parks, and leases all expire completely!
	advanceTo := oracle.maxAtMS + int64(48*time.Hour/time.Millisecond)
	if cur := clk.NowMS(); advanceTo > cur {
		clk.Advance(time.Duration(advanceTo-cur) * time.Millisecond)
	}
	now := clk.NowMS()

	// a paused scope keeps its items out of ClaimBatch, so the drain below
	// would leave them behind.
	scopes.unpauseAll(t, "quiescence", tbl)

	// Promote ALL due L0 + cold wheel items, unpark all buckets, and scavenge all
	// expired leases BEFORE draining so every live item is claimable and we can
	// verify exact global (AtMS, ItemIDHash) claim order and backlog count parity.
	for pass := 0; pass < 64; pass++ {
		p, err := tbl.PromoteDue(ctx, now)
		if err != nil {
			t.Fatalf("quiescence PromoteDue pass %d: %v", pass, err)
		}
		if _, err := tbl.UnparkExpired(ctx, now); err != nil {
			t.Fatalf("quiescence UnparkExpired pass %d: %v", pass, err)
		}
		for ptr := range oracle.parked {
			delete(oracle.parked, ptr)
		}
		if _, err := tbl.Scavenge(ctx, queue.ScavengeReq{MaxItems: 10000}); err != nil {
			t.Fatalf("quiescence Scavenge pass %d: %v", pass, err)
		}
		for _, it := range oracle.items {
			if it.InProg && it.LeaseExpiresAtMS <= now {
				it.InProg = false
				it.LeaseToken = 0
				if it.Provisional {
					it.ProvisionalExpiries++
				} else {
					var dropped bool
					it.Attempt, it.ScavengeCount, dropped = scavengeConfirmed(it.Attempt, it.ScavengeCount)
					if dropped {
						oracle.drop(it)
						continue
					}
					if !oracle.sequential[it.Pointer] {
						it.AtMS = now
					}
				}
				it.Provisional = false
			}
		}
		if p == 0 && tbl.Stats().InProgCount == 0 {
			p2, err := tbl.PromoteDue(ctx, now)
			if err != nil {
				t.Fatalf("quiescence PromoteDue confirm pass %d: %v", pass, err)
			}
			if p2 == 0 {
				break
			}
		}
	}

	oracle.verifyParity(t, "quiescence(pre-drain)", sh, now)
	requireColdCopiesAt(t, ctx, tbl, "quiescence(pre-drain)")
	preDrainStats := tbl.Stats()
	wantDrain := int64(len(oracle.items))
	if preDrainStats.InProgCount != 0 {
		t.Fatalf("quiescence(pre-drain): expected 0 in-progress items, got %d", preDrainStats.InProgCount)
	}
	if preDrainStats.BacklogSize < wantDrain {
		t.Fatalf("quiescence(pre-drain): BacklogSize=%d < claimable oracle items=%d",
			preDrainStats.BacklogSize, wantDrain)
	}
	if preDrainStats.ColdItemCount == 0 && preDrainStats.BacklogSize != wantDrain {
		t.Fatalf("quiescence(pre-drain): BacklogSize=%d != claimable oracle items=%d with cold=0",
			preDrainStats.BacklogSize, wantDrain)
	}

	// Drain every pointer and verify exact ascending (AtMS, ItemIDHash) order,
	// exact ItemID, exact Payload, exact Attempt/ScavengeCount/ProvisionalExpiries,
	// and exact claimable count matching preDrainStats.BacklogSize.
	var totalClaimedDuringDrain int64
	for _, ptr := range ptrs {
		var wantOrder []*e2eOracleItem
		for _, it := range oracle.items {
			if it.Pointer == ptr {
				wantOrder = append(wantOrder, it)
			}
		}
		sort.Slice(wantOrder, func(i, j int) bool {
			if wantOrder[i].AtMS != wantOrder[j].AtMS {
				return wantOrder[i].AtMS < wantOrder[j].AtMS
			}
			return wantOrder[i].ItemIDHash.Less(wantOrder[j].ItemIDHash)
		})

		gotIdx := 0
		for {
			c, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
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
			for _, it := range c.Items {
				if oracle.canceledItems[it.ItemIDHash] {
					t.Fatalf("quiescence: canceled item %x was claimed!", it.ItemIDHash)
				}
				if oracle.acked[it.ItemIDHash] || oracle.deleted[it.ItemIDHash] || oracle.dropped[it.ItemIDHash] {
					t.Fatalf("quiescence: duplicate claim/ack or deleted or dropped item %x!", it.ItemIDHash)
				}
				if gotIdx >= len(wantOrder) {
					t.Fatalf("quiescence: pointer %+v claimed extra item %x beyond wantOrder(%d)", ptr, it.ItemIDHash, len(wantOrder))
				}
				want := wantOrder[gotIdx]
				gotIdx++
				if it.ItemIDHash != want.ItemIDHash || it.AtMS != want.AtMS {
					t.Fatalf("quiescence: pointer %+v claim order mismatch at idx %d: got(id=%q hash=%x at=%d) want(id=%q hash=%x at=%d)",
						ptr, gotIdx-1, it.ItemID, it.ItemIDHash, it.AtMS, want.ItemID, want.ItemIDHash, want.AtMS)
				}
				if !bytes.Equal(want.ItemID, it.ItemID) {
					t.Fatalf("quiescence: ItemID mismatch for %x: got %q want %q", it.ItemIDHash, it.ItemID, want.ItemID)
				}
				if !bytes.Equal(want.Payload, it.Payload) {
					t.Fatalf("quiescence: payload mismatch for %x: got %q want %q", it.ItemIDHash, it.Payload, want.Payload)
				}
				if it.GroupID != want.GroupID || it.EnqueueLSN != want.EnqueueLSN ||
					it.Attempt != want.Attempt || it.ScavengeCount != want.ScavengeCount ||
					it.ProvisionalExpiries != want.ProvisionalExpiries {
					t.Fatalf("quiescence: item %x revision mismatch: got(lsn=%d att=%d scav=%d pexp=%d) want(lsn=%d att=%d scav=%d pexp=%d)",
						it.ItemIDHash,
						it.EnqueueLSN, it.Attempt, it.ScavengeCount, it.ProvisionalExpiries,
						want.EnqueueLSN, want.Attempt, want.ScavengeCount, want.ProvisionalExpiries)
				}
				if err := tbl.AckLease(ctx, queue.AckLeaseReq{
					ItemIDHash: it.ItemIDHash,
					LeaseToken: it.LeaseToken,
					ClientID:   "quiescence-drainer",
				}); err != nil {
					t.Fatalf("quiescence AckLease: %v", err)
				}
				oracle.acked[it.ItemIDHash] = true
				oracle.totalAcked++
				totalClaimedDuringDrain++
				delete(oracle.items, it.ItemIDHash)
			}
		}
		if gotIdx != len(wantOrder) {
			t.Fatalf("quiescence: pointer %+v claimed %d items, want %d", ptr, gotIdx, len(wantOrder))
		}
	}
	if totalClaimedDuringDrain != wantDrain {
		t.Fatalf("quiescence: actual claimable jobs (%d) != oracle live items (%d)",
			totalClaimedDuringDrain, wantDrain)
	}
	if totalClaimedDuringDrain > preDrainStats.BacklogSize {
		t.Fatalf("quiescence: actual claimable jobs (%d) > pre-drain BacklogSize (%d)",
			totalClaimedDuringDrain, preDrainStats.BacklogSize)
	}

	// Exact oracle conservation: every committed non-canceled item completed, zero
	// canceled items executed, zero duplicate acks!
	if len(oracle.items) != 0 {
		for _, it := range oracle.items {
			tbl.trackerMu.Lock()
			ref, _, tracked := tbl.tracker.GetByItem(it.ItemIDHash)
			tbl.trackerMu.Unlock()
			coldEnt, inCold := coldCopyEntryOf(tbl, it.ItemIDHash)
			t.Logf("STUCK item id=%s hash=%x enqLSN=%d atMS=%d now=%d inProg=%v tracked=%v ref=%+v inCold=%v coldEnt=%+v",
				it.ItemID, it.ItemIDHash, it.EnqueueLSN, it.AtMS, now, it.InProg, tracked, ref, inCold, coldEnt)
		}
		t.Fatalf("quiescence: %d oracle items never completed! tblStats=%+v coldStats=%+v", len(oracle.items), tbl.Stats(), cold.Stats())
	}
	if oracle.totalAcked+oracle.totalCanceled+oracle.totalDeleted+oracle.totalDropped != oracle.totalEnqueued {
		t.Fatalf("item conservation violation: acked(%d)+canceled(%d)+deleted(%d)+dropped(%d) != enqueued(%d)",
			oracle.totalAcked, oracle.totalCanceled, oracle.totalDeleted, oracle.totalDropped, oracle.totalEnqueued)
	}

	// Sweep any lazily-canceled or superseded cold entries through Shard.MaintainCold
	// (TrimDeadHead + TrimDeadWheel + DefragStepItems + GCTombstones) so single-
	// accounting-point coldCount, BacklogSize, and ColdQueueStore all converge to 0.
	for pass := 0; pass < 64; pass++ {
		if _, err := tbl.PromoteDue(ctx, now); err != nil {
			t.Fatalf("quiescence post-drain PromoteDue pass %d: %v", pass, err)
		}
		ms, err := sh.MaintainCold(ctx, now+120_000, 0)
		if err != nil {
			t.Fatalf("quiescence MaintainCold pass %d: %v", pass, err)
		}
		if tbl.Stats().ColdItemCount == 0 && cold.Stats().LiveItems == 0 &&
			ms.FIFOItemsTrimmed == 0 && ms.WheelItemsTrimmed == 0 && ms.DefragReclaimed == 0 && ms.BlocksFreed == 0 {
			break
		}
	}
	tail.drain(w, shardID, ops)
	if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("quiescence final FlushAndCheckpoint: %v", err)
	}
	if err := sh.ReclaimWAL(ctx); err != nil {
		t.Fatalf("quiescence final ReclaimWAL: %v", err)
	}
	if _, err := sh.MaintainCold(ctx, now+120_000, 0); err != nil {
		t.Fatalf("quiescence final MaintainCold: %v", err)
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

	t.Logf("seed=%d mode=%v: enqueued=%d acked=%d canceled=%d deleted=%d mutates=%d(cold=%d) zombiesRejected=%d checkpoints=%d defrags=%d crashes=%d coldLiveBlocks=%d(ckpt=%d)",
		seed, crashMode, oracle.totalEnqueued, oracle.totalAcked, oracle.totalCanceled, oracle.totalDeleted,
		mutates, coldMutates, oracle.zombieRejected, checkpoints, defrags, crashes, cs.LiveBlocks, cs.CheckpointBlocks)
	return ops
}

// pickE2EX returns a random oracle item that is leased or queued as asked.
// with preferCold it picks from the items that GetItem reports in the cold
// tier when there are any.
func pickE2EX(r *rand.Rand, tbl *Table, o *e2eOracle, leased, preferCold bool) *e2eOracleItem {
	var all, cold []*e2eOracleItem
	for _, it := range o.items {
		if it.InProg != leased {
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
