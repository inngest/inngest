package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
)

// mutableSkewClock is a concurrency-safe clock that supports forward ticks and
// simulated backward wall-clock skew (e.g. NTP step or leader failover skew).
type mutableSkewClock struct {
	mu      sync.Mutex
	wall    time.Time
	mono    time.Duration
	realClk sys.Clock
}

func newMutableSkewClock(start time.Time) *mutableSkewClock {
	return &mutableSkewClock{
		wall:    start,
		realClk: sys.NewRealClock(),
	}
}

func (c *mutableSkewClock) Now() time.Time {
	c.mu.Lock()
	t := c.wall
	c.mu.Unlock()
	return t
}

func (c *mutableSkewClock) MonoNow() time.Duration {
	c.mu.Lock()
	m := c.mono
	c.mu.Unlock()
	return m
}

func (c *mutableSkewClock) AdvanceWall(d time.Duration) {
	c.mu.Lock()
	c.wall = c.wall.Add(d)
	if d > 0 {
		c.mono += d
	}
	c.mu.Unlock()
}

func (c *mutableSkewClock) NowMS() int64 {
	return c.Now().UnixMilli()
}

func (c *mutableSkewClock) AfterFunc(d time.Duration, fn func()) sys.Timer {
	return c.realClk.AfterFunc(d, fn)
}

// TestCreateRecordTombstoneBackwardSkewAndConcurrentClockProbe verifies Fix #1:
// backward wall-clock skew or stale timestamps across a 1-second boundary must
// NEVER treat an unexpired tombstone as expired.
func TestCreateRecordTombstoneBackwardSkewAndConcurrentClockProbe(t *testing.T) {
	ctx := context.Background()
	clk := newMutableSkewClock(time.Unix(1_760_000_100, 0).UTC())
	eng, err := New(
		WithClock(clk),
		WithArenaBytes(16<<20),
		WithMaxRuns(512),
		WithNumSprigs(4),
		WithTombstoneTTL(300*time.Second),
		WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// Deterministic backward clock skew (-2s) after DeleteRecord.
	r1 := ulid.MustNew(uint64(clk.Now().UnixMilli()), bytes.NewReader([]byte("0123456789abcdef")))
	req1 := record.CreateRecordReq{
		ID:     r1,
		Meta:   record.RecordMeta{ID: r1, Body: []byte(`{"step":1}`)},
		Events: [][]byte{[]byte(`{"e":1}`)},
	}
	if _, err := eng.CreateRecord(ctx, req1); err != nil {
		t.Fatalf("CreateRecord r1: %v", err)
	}
	if err := eng.DeleteRecord(ctx, record.DeleteRecordReq{ID: r1}); err != nil {
		t.Fatalf("DeleteRecord r1: %v", err)
	}

	// Simulate -2s leader failover / NTP backward jump.
	clk.AdvanceWall(-2 * time.Second)
	if _, err := eng.CreateRecord(ctx, req1); !errors.Is(err, statestore.ErrTombstoned) {
		t.Fatalf("CreateRecord after -2s backward skew = %v, want ErrTombstoned", err)
	}

	// Still tombstoned at +299s from delete time (clock is currently -2s, so +301s -> +299s).
	clk.AdvanceWall(301 * time.Second)
	if _, err := eng.CreateRecord(ctx, req1); !errors.Is(err, statestore.ErrTombstoned) {
		t.Fatalf("CreateRecord at +299s = %v, want ErrTombstoned", err)
	}

	// Once >= 300s has elapsed past LastTouchSec, slot reuse succeeds.
	clk.AdvanceWall(1 * time.Second)
	if _, err := eng.CreateRecord(ctx, req1); err != nil {
		t.Fatalf("CreateRecord at +300s = %v, want nil", err)
	}

	// Concurrent Create vs Delete across ticking 1-second boundaries + backward skews.
	const numIDs = 16
	ids := make([]ulid.ULID, numIDs)
	for i := 0; i < numIDs; i++ {
		var ent [16]byte
		ent[0] = byte(i + 1)
		ent[1] = 0x5A
		ids[i] = ulid.MustNew(uint64(clk.Now().UnixMilli())+uint64(i), bytes.NewReader(ent[:]))
	}

	var (
		deleted   [numIDs]atomic.Bool
		violated  atomic.Bool
		stopClock atomic.Bool
		wg        sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for step := 0; !stopClock.Load(); step++ {
			if step%5 == 0 {
				clk.AdvanceWall(-2 * time.Second)
			} else {
				clk.AdvanceWall(time.Second)
			}
			time.Sleep(100 * time.Microsecond)
		}
	}()

	// Pre-create and delete all IDs while clock ticks +/- around 1s boundaries;
	// because total simulated advancement stays well under 300s, NO Create after
	// Delete may ever succeed!
	startWall := clk.Now()
	for i := 0; i < numIDs; i++ {
		id := ids[i]
		req := record.CreateRecordReq{
			ID:     id,
			Meta:   record.RecordMeta{ID: id, Body: []byte(`{"v":1}`)},
			Events: [][]byte{[]byte(`{"e":1}`)},
		}
		if _, err := eng.CreateRecord(ctx, req); err != nil {
			t.Fatalf("pre-Create %d: %v", i, err)
		}
	}

	var workers sync.WaitGroup
	for i := 0; i < numIDs; i++ {
		i := i
		id := ids[i]
		req := record.CreateRecordReq{
			ID:     id,
			Meta:   record.RecordMeta{ID: id, Body: []byte(`{"v":2}`)},
			Events: [][]byte{[]byte(`{"e":2}`)},
		}
		workers.Add(2)
		go func() {
			defer workers.Done()
			for j := 0; j < 20; j++ {
				if clk.Now().Sub(startWall) >= 200*time.Second {
					return
				}
				_, err := eng.CreateRecord(ctx, req)
				if err == nil && deleted[i].Load() {
					violated.Store(true)
				}
			}
		}()
		go func() {
			defer workers.Done()
			time.Sleep(200 * time.Microsecond)
			if err := eng.DeleteRecord(ctx, record.DeleteRecordReq{ID: id}); err == nil {
				deleted[i].Store(true)
			}
		}()
	}
	workers.Wait()
	stopClock.Store(true)
	wg.Wait()

	if violated.Load() {
		t.Fatal("CreateRecord overwrote an unexpired tombstone under concurrent clock skew/ticks")
	}
}

// TestBuildMigrateIdemExpiredAndFreshTTL verifies Fix #3: expired old global
// keys are not carried forward on migrate, and a newly migrated global key
// always receives at least a full keyTTL expiry window.
func TestBuildMigrateIdemExpiredAndFreshTTL(t *testing.T) {
	ctx := context.Background()
	start := time.UnixMilli(1_760_000_000_000).UTC()
	clk := sim.NewSimClock(start)
	keyTTL := time.Hour

	eng, err := New(
		WithClock(clk),
		WithArenaBytes(16<<20),
		WithMaxRuns(128),
		WithKeyTTL(keyTTL),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// Case 1: Migrate after original global key has already expired.
	r1 := ulid.MustNew(uint64(start.UnixMilli()), bytes.NewReader([]byte("mig-expired-0001")))
	globalA := record.GlobalKeyRef{Namespace: "ns", Key: "old-expired"}
	globalB := record.GlobalKeyRef{Namespace: "ns", Key: "fresh-after-expiry"}

	if _, err := eng.CreateRecord(ctx, record.CreateRecordReq{
		ID:     r1,
		Meta:   record.RecordMeta{ID: r1, Body: []byte(`{"step":1}`)},
		Events: [][]byte{[]byte(`{"e":1}`)},
		Keys:   record.RecordKeys{GlobalKey: &globalA},
	}); err != nil {
		t.Fatalf("Create r1: %v", err)
	}

	// Advance past keyTTL (1h -> 2h) so globalA is expired.
	clk.Advance(2 * time.Hour)
	migrateTimeMS := clk.Now().UnixMilli()
	if _, err := eng.CreateRecord(ctx, record.CreateRecordReq{
		ID:              r1,
		Meta:            record.RecordMeta{ID: r1, Body: []byte(`{"step":2}`)},
		Events:          [][]byte{[]byte(`{"e":1}`)},
		Keys:            record.RecordKeys{GlobalKey: &globalB},
		ReplaceIfExists: true,
	}); err != nil {
		t.Fatalf("Migrate r1: %v", err)
	}

	clk.Advance(time.Minute)
	infos, err := eng.DeleteRecordWithInfo(ctx, record.DeleteRecordReq{ID: r1})
	if err != nil {
		t.Fatalf("DeleteRecordWithInfo r1: %v", err)
	}
	if len(infos) != 1 {
		t.Fatalf("infos len = %d, want 1", len(infos))
	}
	if infos[0].GlobalKey != globalB {
		t.Fatalf("GlobalKey = %+v, want %+v", infos[0].GlobalKey, globalB)
	}
	if len(infos[0].PrevGlobalKeys) != 0 {
		t.Fatalf("PrevGlobalKeys = %+v, want empty (expired key must not carry forward)", infos[0].PrevGlobalKeys)
	}
	wantExp := migrateTimeMS + keyTTL.Milliseconds()
	if infos[0].ExpiresAtMS != wantExp {
		t.Fatalf("ExpiresAtMS = %d, want %d (full fresh keyTTL)", infos[0].ExpiresAtMS, wantExp)
	}

	// Case 2: Migrate while old key is still unexpired -> carry old key AND extend expiry to full fresh keyTTL.
	r2 := ulid.MustNew(uint64(clk.Now().UnixMilli()), bytes.NewReader([]byte("mig-unexpired-02")))
	globalC := record.GlobalKeyRef{Namespace: "ns", Key: "unexpired-c"}
	globalD := record.GlobalKeyRef{Namespace: "ns", Key: "fresh-d"}
	if _, err := eng.CreateRecord(ctx, record.CreateRecordReq{
		ID:     r2,
		Meta:   record.RecordMeta{ID: r2, Body: []byte(`{"step":1}`)},
		Events: [][]byte{[]byte(`{"e":1}`)},
		Keys:   record.RecordKeys{GlobalKey: &globalC},
	}); err != nil {
		t.Fatalf("Create r2: %v", err)
	}
	clk.Advance(30 * time.Minute)
	mig2TimeMS := clk.Now().UnixMilli()
	if _, err := eng.CreateRecord(ctx, record.CreateRecordReq{
		ID:              r2,
		Meta:            record.RecordMeta{ID: r2, Body: []byte(`{"step":2}`)},
		Events:          [][]byte{[]byte(`{"e":1}`)},
		Keys:            record.RecordKeys{GlobalKey: &globalD},
		ReplaceIfExists: true,
	}); err != nil {
		t.Fatalf("Migrate r2: %v", err)
	}
	infos2, err := eng.DeleteRecordWithInfo(ctx, record.DeleteRecordReq{ID: r2})
	if err != nil {
		t.Fatalf("DeleteRecordWithInfo r2: %v", err)
	}
	if len(infos2) != 1 || infos2[0].GlobalKey != globalD {
		t.Fatalf("r2 delete info = %+v, want GlobalKey=%+v", infos2, globalD)
	}
	if len(infos2[0].PrevGlobalKeys) != 1 || infos2[0].PrevGlobalKeys[0] != globalC {
		t.Fatalf("r2 PrevGlobalKeys = %+v, want [%+v]", infos2[0].PrevGlobalKeys, globalC)
	}
	wantExp2 := mig2TimeMS + keyTTL.Milliseconds()
	if infos2[0].ExpiresAtMS != wantExp2 {
		t.Fatalf("r2 ExpiresAtMS = %d, want %d (fresh keyTTL for new key)", infos2[0].ExpiresAtMS, wantExp2)
	}
}

// TestSharedWALMaintenancePostReclaimNoThrashAndPerShardSealedLSN verifies Fix #5:
//  1. walRetainedBytes uses current on-disk WAL bytes (CurrentDiskBytes), not
//     cumulative DiskBytesWritten, even when e.walFS == nil (shared WAL mode).
//  2. FlushForWALBudget uses the shard's own ShardSealedMaxLSN rather than
//     WAL-wide SealedMaxLSN, so an unrelated shard filling the shared WAL does
//     not flush another shard's active-segment hot runs.
func TestSharedWALMaintenancePostReclaimNoThrashAndPerShardSealedLSN(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(8805)
	walFS := sim.NewSimFS(rng)
	coldFS1 := sim.NewSimFS(sim.NewRand(8806))
	coldFS2 := sim.NewSimFS(sim.NewRand(8807))

	sharedW, err := wal.Open(walFS,
		wal.WithClock(clk),
		wal.WithPerShardLSN(true),
		wal.WithSegmentBytes(16<<10),
		wal.WithLZ4(false),
	)
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = sharedW.Close() }()

	coord := wal.NewNodeWALCoordinator(sharedW, clk)

	const budget = int64(48 << 10)
	eng1, err := New(
		WithClock(clk),
		WithShardID(1),
		WithSharedWAL(coord),
		WithColdStore(coldFS1, cold.WithSyncIO(true)),
		WithArenaBytes(16<<20),
		WithMaxRuns(512),
		WithFlushAge(10*time.Minute),
		WithWALCheckpointBudget(budget),
		WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("New eng1: %v", err)
	}
	defer func() { _ = eng1.Close() }()

	eng2, err := New(
		WithClock(clk),
		WithShardID(2),
		WithSharedWAL(coord),
		WithColdStore(coldFS2, cold.WithSyncIO(true)),
		WithArenaBytes(16<<20),
		WithMaxRuns(512),
		WithFlushAge(10*time.Minute),
		WithWALCheckpointBudget(budget),
		WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("New eng2: %v", err)
	}
	defer func() { _ = eng2.Close() }()

	if eng1.walFS != nil || eng2.walFS != nil {
		t.Fatalf("expected nil walFS in shared WAL coordinator mode")
	}

	// Push shard 1 past 2x WAL checkpoint budget across multiple sealed segments.
	blob := bytes.Repeat([]byte("X"), 6<<10)
	for i := 0; i < 18; i++ {
		id := ulid.MustNew(uint64(clk.Now().UnixMilli())+uint64(i), bytes.NewReader([]byte(fmt.Sprintf("s1-churn-%08d", i))))
		if _, err := eng1.CreateRecord(ctx, record.CreateRecordReq{
			ID:     id,
			Meta:   record.RecordMeta{ID: id, Body: []byte(`{"s":1}`)},
			Events: [][]byte{blob},
		}); err != nil {
			t.Fatalf("Create churn %d: %v", i, err)
		}
		if err := eng1.DeleteRecord(ctx, record.DeleteRecordReq{ID: id}); err != nil {
			t.Fatalf("Delete churn %d: %v", i, err)
		}
	}

	// Now create a brand-new hot run on shard 2 in the active segment (shard 2
	// has ZERO records in any sealed segment: ShardSealedMaxLSN(2) == 0).
	r2 := ulid.MustNew(uint64(clk.Now().UnixMilli())+1000, bytes.NewReader([]byte("s2-active-run-01")))
	if _, err := eng2.CreateRecord(ctx, record.CreateRecordReq{
		ID:     r2,
		Meta:   record.RecordMeta{ID: r2, Body: []byte(`{"s":2}`)},
		Events: [][]byte{[]byte(`{"ok":true}`)},
	}); err != nil {
		t.Fatalf("Create r2 on shard 2: %v", err)
	}

	wst := sharedW.Stats()
	if wst.CurrentDiskBytes <= budget || wst.SealedSegments < 2 {
		t.Fatalf("expected shared WAL > budget with sealed segments, got disk=%d sealed=%d", wst.CurrentDiskBytes, wst.SealedSegments)
	}
	if sharedW.ShardSealedMaxLSN(2) != 0 {
		t.Fatalf("expected ShardSealedMaxLSN(2) == 0, got %d", sharedW.ShardSealedMaxLSN(2))
	}

	// Shard 2 must NOT flush its active hot run just because shard 1 filled the shared WAL.
	if flushed, err := eng2.FlushForWALBudget(); err != nil || flushed != 0 {
		t.Fatalf("eng2.FlushForWALBudget() = (%d, %v), want (0, nil)", flushed, err)
	}
	if ent, ok := eng2.IndexLookup(r2); !ok || ent.TierState() != TierHot {
		t.Fatalf("r2 should remain TierHot, found=%v tier=%d", ok, ent.TierState())
	}

	// Reclaim shard 1's sealed segments so CurrentDiskBytes drops well below budget
	// while cumulative DiskBytesWritten stays >> budget.
	if _, err := eng1.ReclaimWAL(0); err != nil {
		t.Fatalf("eng1.ReclaimWAL: %v", err)
	}
	if _, err := eng2.ReclaimWAL(0); err != nil {
		t.Fatalf("eng2.ReclaimWAL: %v", err)
	}
	if reclaimed, err := coord.Reclaim(0); err != nil || reclaimed == 0 {
		t.Fatalf("coord.Reclaim = (%d, %v), want (>0, nil)", reclaimed, err)
	}

	postReclaim := sharedW.Stats()
	if postReclaim.ReclaimedSegments == 0 {
		t.Fatal("expected ReclaimedSegments > 0")
	}
	if postReclaim.DiskBytesWritten <= budget {
		t.Fatalf("expected cumulative DiskBytesWritten (%d) > budget (%d)", postReclaim.DiskBytesWritten, budget)
	}
	if postReclaim.CurrentDiskBytes > budget {
		t.Fatalf("expected CurrentDiskBytes (%d) <= budget (%d) after reclaim", postReclaim.CurrentDiskBytes, budget)
	}
	if got := eng1.walRetainedBytes(postReclaim); got != postReclaim.CurrentDiskBytes {
		t.Fatalf("walRetainedBytes = %d, want CurrentDiskBytes=%d (not DiskBytesWritten %d)", got, postReclaim.CurrentDiskBytes, postReclaim.DiskBytesWritten)
	}

	// Create a new hot run on shard 1 and run maintenance ticks: zero spurious
	// flushes or active-segment seals must happen.
	r1 := ulid.MustNew(uint64(clk.Now().UnixMilli())+2000, bytes.NewReader([]byte("s1-steady-run-01")))
	if _, err := eng1.CreateRecord(ctx, record.CreateRecordReq{
		ID:     r1,
		Meta:   record.RecordMeta{ID: r1, Body: []byte(`{"s":1}`)},
		Events: [][]byte{[]byte(`{"steady":true}`)},
	}); err != nil {
		t.Fatalf("Create r1: %v", err)
	}
	sealedBefore := sharedW.Stats().SealedSegments
	for i := 0; i < 3; i++ {
		if flushed, err := eng1.FlushForWALBudget(); err != nil || flushed != 0 {
			t.Fatalf("tick %d: FlushForWALBudget = (%d, %v), want (0, nil)", i, flushed, err)
		}
		eng1.runMaintenanceOnce()
	}
	if ent, ok := eng1.IndexLookup(r1); !ok || ent.TierState() != TierHot {
		t.Fatalf("r1 should remain TierHot during steady state, found=%v tier=%d", ok, ent.TierState())
	}
	if sharedW.Stats().SealedSegments != sealedBefore {
		t.Fatalf("maintenance spuriously sealed WAL segments: before=%d after=%d", sealedBefore, sharedW.Stats().SealedSegments)
	}
}

// TestCommitTrackingGuardSymmetry verifies Fix #17:
//  1. Enabling commit tracking syncs existing committedLSN into WAL.
//  2. RebuildFromWALAll does not write committedLSN to WAL when commit tracking is disabled.
func TestCommitTrackingGuardSymmetry(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(8817))

	eng, err := New(
		WithClock(clk),
		WithShardID(3),
		WithWALStore(walFS, wal.WithPerShardLSN(true)),
		WithArenaBytes(16<<20),
		WithMaxRuns(128),
		WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	id := ulid.MustNew(uint64(clk.Now().UnixMilli()), bytes.NewReader([]byte("commit-track-001")))
	if _, err := eng.CreateRecord(ctx, record.CreateRecordReq{
		ID:     id,
		Meta:   record.RecordMeta{ID: id, Body: []byte(`{"a":1}`)},
		Events: [][]byte{[]byte(`{"e":1}`)},
	}); err != nil {
		t.Fatalf("CreateRecord: %v", err)
	}
	// Commit tracking is disabled by default; WAL must not have a recorded commit LSN yet.
	if got := eng.rt.WAL().CommittedLSN(3); got != 0 {
		t.Fatalf("WAL CommittedLSN before EnableCommitTracking = %d, want 0", got)
	}

	// RebuildFromWALAll with commit tracking disabled must NOT record committed LSN into WAL.
	if err := eng.RebuildFromWALAll(); err != nil {
		t.Fatalf("RebuildFromWALAll: %v", err)
	}
	if got := eng.rt.WAL().CommittedLSN(3); got != 0 {
		t.Fatalf("WAL CommittedLSN after RebuildFromWALAll (tracking disabled) = %d, want 0", got)
	}

	// Enabling commit tracking must immediately sync the existing committedLSN into WAL.
	wantLSN := eng.CommittedLSN()
	if wantLSN == 0 {
		t.Fatal("expected non-zero engine CommittedLSN")
	}
	eng.EnableCommitTracking(true)
	if got := eng.rt.WAL().CommittedLSN(3); got != wantLSN {
		t.Fatalf("WAL CommittedLSN after EnableCommitTracking(true) = %d, want %d", got, wantLSN)
	}
}

// TestRunIndexZeroMaxRunsMatchesEstimate verifies Fix #18: NewRunIndex(0, ...),
// WithMaxRuns(0), and EstimateRunIndexBytes(0, ...) all normalize 0 to DefaultMaxRuns.
func TestRunIndexZeroMaxRunsMatchesEstimate(t *testing.T) {
	estBytes, err := EstimateRunIndexBytes(0, 1)
	if err != nil {
		t.Fatalf("EstimateRunIndexBytes(0, 1): %v", err)
	}
	idx, err := NewRunIndex(0, 1, 300)
	if err != nil {
		t.Fatalf("NewRunIndex(0, 1): %v", err)
	}
	defer func() { _ = idx.Close() }()

	st := idx.Stats()
	if st.AllocatedBytes != estBytes {
		t.Fatalf("NewRunIndex(0, 1).AllocatedBytes = %d, want EstimateRunIndexBytes %d", st.AllocatedBytes, estBytes)
	}
	if st.Capacity < DefaultMaxRuns {
		t.Fatalf("NewRunIndex(0, 1).Capacity = %d, want >= DefaultMaxRuns (%d)", st.Capacity, DefaultMaxRuns)
	}

	eng, err := New(
		WithArenaBytes(4<<20),
		WithMaxRuns(0),
		WithNumSprigs(1),
		WithKeyTTL(time.Hour),
	)
	if err != nil {
		t.Fatalf("New(WithMaxRuns(0)): %v", err)
	}
	defer func() { _ = eng.Close() }()
	if got := eng.IndexStats().AllocatedBytes; got != estBytes {
		t.Fatalf("Engine(WithMaxRuns(0)).AllocatedBytes = %d, want %d", got, estBytes)
	}
}

type inlineReleaseSyncHook struct {
	onLocalSync func(ctx context.Context, rec wal.Record, waitLocal func() error) error
}

func makeReclaimTestULID(ms int64, tag byte) ulid.ULID {
	var ent [16]byte
	for i := range ent {
		ent[i] = tag
	}
	return ulid.MustNew(uint64(ms), bytes.NewReader(ent[:]))
}

func makeReclaimTestReq(id ulid.ULID, key string, evt []byte) record.CreateRecordReq {
	return record.CreateRecordReq{
		ID:     id,
		Meta:   record.RecordMeta{ID: id, Body: []byte(`{"step":1}`)},
		Events: [][]byte{evt},
		Keys: record.RecordKeys{
			GlobalKey: &record.GlobalKeyRef{Namespace: "acct", Key: key},
		},
	}
}

func (h *inlineReleaseSyncHook) OnMutation(context.Context, wal.Record) error { return nil }

func (h *inlineReleaseSyncHook) OnMutationWithLocalSync(ctx context.Context, rec wal.Record, waitLocal func() error) error {
	if h.onLocalSync != nil {
		return h.onLocalSync(ctx, rec, waitLocal)
	}
	if waitLocal != nil {
		return waitLocal()
	}
	return nil
}

// TestReclaimReleaseInlineDuringFinishWALNoDeadlockWithLockAll reproduces the
// deadlock between an inline deferred slab release() inside
// OnMutationWithLocalSync (called from finishWAL while locking a stripe of
// e.lifecycleMu.RLock) and a concurrent e.lifecycleMu.LockAll() caller
// (Close or RebuildFromWALAll).
func TestReclaimReleaseInlineDuringFinishWALNoDeadlockWithLockAll(t *testing.T) {
	for _, tc := range []struct {
		name  string
		op    func(eng *Engine) error
		close bool
	}{
		{
			name:  "Close",
			op:    func(eng *Engine) error { return eng.Close() },
			close: true,
		},
		{
			name:  "RebuildFromWALAll",
			op:    func(eng *Engine) error { return eng.RebuildFromWALAll() },
			close: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
			walFS := sim.NewSimFS(sim.NewRand(7701))

			var (
				relMu      sync.Mutex
				deferredFn func()
			)
			eng, err := New(
				WithClock(clk),
				WithShardID(1),
				WithArenaBytes(4<<20),
				WithMaxRuns(256),
				WithNumSprigs(1), // force Run A and Run B onto the exact same lifecycleMu stripe
				WithWALStore(walFS, wal.WithPerShardLSN(true)),
				WithReclaimHookWithLSN(func(_ ulid.ULID, _ uint32, _ uint64, release func()) {
					relMu.Lock()
					deferredFn = release
					relMu.Unlock()
				}),
				WithKeyTTL(time.Hour),
			)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if !tc.close {
				defer func() { _ = eng.Close() }()
			}

			// Create and delete run A so its hot chunks are queued for deferred reclaim.
			idA := makeReclaimTestULID(clk.NowMS(), 0x51)
			if _, err := eng.CreateRecord(ctx, makeReclaimTestReq(idA, "k-a", []byte(`{"n":1}`))); err != nil {
				t.Fatalf("Create A: %v", err)
			}
			if err := eng.DeleteRecord(ctx, record.DeleteRecordReq{ID: idA}); err != nil {
				t.Fatalf("Delete A: %v", err)
			}
			if err := eng.FlushPendingReplicatedContext(ctx); err != nil {
				t.Fatalf("FlushPendingReplicatedContext: %v", err)
			}
			relMu.Lock()
			releaseA := deferredFn
			relMu.Unlock()
			if releaseA == nil {
				t.Fatal("expected deferred release callback for deleted run A")
			}

			// Install a LocalSyncReplicationHook that simulates Replicator.OnMutationWithLocalSync:
			// pause while using the mutation's lifecycleMu.RLock stripe so Close/Rebuild
			// blocks inside lifecycleMu.LockAll, then invoke releaseA() inline.
			enteredHook := make(chan struct{})
			proceedInlineRelease := make(chan struct{})
			eng.SetReplicationHook(&inlineReleaseSyncHook{
				onLocalSync: func(_ context.Context, _ wal.Record, waitLocal func() error) error {
					if waitLocal != nil {
						if err := waitLocal(); err != nil {
							return err
						}
					}
					close(enteredHook)
					<-proceedInlineRelease
					releaseA()
					return nil
				},
			})

			mutDone := make(chan error, 1)
			go func() {
				idB := makeReclaimTestULID(clk.NowMS()+1, 0x52)
				_, err := eng.CreateRecord(ctx, makeReclaimTestReq(idB, "k-b", []byte(`{"n":2}`)))
				mutDone <- err
			}()

			select {
			case <-enteredHook:
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for mutation to enter OnMutationWithLocalSync")
			}

			lockAllStarted := make(chan struct{})
			lockAllDone := make(chan error, 1)
			go func() {
				close(lockAllStarted)
				lockAllDone <- tc.op(eng)
			}()
			<-lockAllStarted
			// Give the LockAll goroutine time to enter e.lifecycleMu.LockAll() and
			// queue as a waiting writer on the same stripe held by the mutation.
			time.Sleep(30 * time.Millisecond)

			close(proceedInlineRelease)

			select {
			case err := <-mutDone:
				if err != nil {
					if !errors.Is(err, ErrMutationOutcomeUnknown) {
						t.Fatalf("Create B failed with unexpected error: %v", err)
					}
					if tc.close && !errors.Is(err, ErrEngineClosed) && !errors.Is(err, ErrArenaClosed) {
						t.Fatalf("Create B during Close failed with unexpected error: %v", err)
					}
					if !tc.close && !errors.Is(err, ErrFenced) {
						t.Fatalf("Create B during RebuildFromWALAll failed with unexpected error: %v", err)
					}
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("DEADLOCK: inline release() during OnMutationWithLocalSync blocked against %s", tc.name)
			}

			select {
			case err := <-lockAllDone:
				if err != nil {
					t.Fatalf("%s failed: %v", tc.name, err)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("DEADLOCK: %s did not complete after inline release()", tc.name)
			}
		})
	}
}

// TestReclaimReleaseConcurrentWithCloseAndRebuildSafe stresses deferred release()
// closures running concurrently with RebuildFromWALAll and Close to verify
// origAlloc.lifecycleMu prevents use-after-munmap / SIGSEGV without Engine.lifecycleMu.
func TestReclaimReleaseConcurrentWithCloseAndRebuildSafe(t *testing.T) {
	ctx := context.Background()
	for iter := 0; iter < 10; iter++ {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(uint64(8800 + iter)))

		var (
			mu       sync.Mutex
			releases []func()
		)
		eng, err := New(
			WithClock(clk),
			WithShardID(1),
			WithArenaBytes(16<<20),
			WithMaxRuns(256),
			WithNumSprigs(4),
			WithWALStore(walFS, wal.WithPerShardLSN(true)),
			WithReclaimHookWithLSN(func(_ ulid.ULID, _ uint32, _ uint64, release func()) {
				mu.Lock()
				releases = append(releases, release)
				mu.Unlock()
			}),
			WithKeyTTL(time.Hour),
		)
		if err != nil {
			t.Fatalf("iter %d New: %v", iter, err)
		}

		bigEvt := bytes.Repeat([]byte("a"), 8192)
		for i := 0; i < 32; i++ {
			id := makeReclaimTestULID(clk.NowMS()+int64(i), byte(i+1))
			req := makeReclaimTestReq(id, fmt.Sprintf("k-%d", i), bigEvt)
			req.Items = []record.KeyedBlob{{ID: "step-1", Data: bytes.Repeat([]byte("b"), 4096)}}
			if _, err := eng.CreateRecord(ctx, req); err != nil {
				t.Fatalf("iter %d Create %d: %v", iter, i, err)
			}
			if err := eng.DeleteRecord(ctx, record.DeleteRecordReq{ID: id}); err != nil {
				t.Fatalf("iter %d Delete %d: %v", iter, i, err)
			}
		}

		mu.Lock()
		fns := append([]func(){}, releases...)
		mu.Unlock()

		var wg sync.WaitGroup
		start := make(chan struct{})
		for _, fn := range fns {
			fn := fn
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				fn()
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if iter%2 == 0 {
				_ = eng.Close()
			} else {
				_ = eng.RebuildFromWALAll()
				_ = eng.Close()
			}
		}()
		close(start)
		wg.Wait()
	}
}
