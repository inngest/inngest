package engine

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

type testKVShardEngine struct {
	tbl *Table
	eng *MemEngine
	st  shard.Staging
}

func (e *testKVShardEngine) Staging() shard.Staging { return e.st }
func (e *testKVShardEngine) Recover(context.Context) (uint64, error) {
	return e.eng.AppliedLSN(), nil
}
func (e *testKVShardEngine) SpillForHeadroom(context.Context, uint64) error { return nil }
func (e *testKVShardEngine) Checkpoint(_ context.Context, _ uint64, _ func(uint64) (uint64, error)) shard.CheckpointResult {
	return shard.CheckpointResult{CoveredLSN: e.eng.AppliedLSN()}
}
func (e *testKVShardEngine) WipeLocal() error { return nil }
func (e *testKVShardEngine) ClassifyError(err error) (shard.ErrorClass, bool) {
	return ClassifyError(err)
}
func (e *testKVShardEngine) Close() error { return nil }

func openTestKVRuntimeTable(t *testing.T, diskFull *atomic.Bool, clk *sim.SimClock) (*Table, *MemEngine, *shard.Runtime, *ShardStaging) {
	t.Helper()
	fs := sim.NewSimFS(sim.NewRand(7701))
	w, err := wal.Open(fs, wal.WithClock(clk))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })

	eng := NewMemEngine()
	var logAdapter ShardLogAdapter
	tbl, err := NewTable(TableOptions{
		Engine:       eng,
		Log:          &logAdapter,
		Clock:        clk,
		OverlayBytes: 4 << 20,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	st := NewShardStaging(tbl, eng, 0).(*ShardStaging)

	rt, err := shard.OpenRuntime(context.Background(), shard.RuntimeConfig{
		ShardID:    77,
		RecordType: wal.RecKVOp,
		WAL:        w,
		Engine:     &testKVShardEngine{tbl: tbl, eng: eng, st: st},
		DiskFull:   diskFull,
	})
	if err != nil {
		t.Fatalf("shard.OpenRuntime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	logAdapter.rt = rt
	return tbl, eng, rt, st
}

func TestKVAdmissionAndRolePriority(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	var diskFull atomic.Bool

	tbl, _, rt, _ := openTestKVRuntimeTable(t, &diskFull, clk)

	kVal := valueKey(t, 1, "val-1")
	kExp := valueKey(t, 1, "val-exp")
	kNX := valueKey(t, 1, "val-nx")
	kListRem := listKey(t, 1, "list-rem")
	kListClr := listKey(t, 1, "list-clr")

	// Seed baseline keys and lists while diskFull == false.
	meta1, err := tbl.Set(ctx, kvstore.SetReq{
		Key:   kVal,
		Value: []byte("hello"),
		TTL:   time.Hour,
	})
	if err != nil {
		t.Fatalf("seed Set(kVal): %v", err)
	}
	if _, err := tbl.Set(ctx, kvstore.SetReq{
		Key:   kExp,
		Value: []byte("ephemeral"),
		TTL:   5 * time.Second,
	}); err != nil {
		t.Fatalf("seed Set(kExp): %v", err)
	}
	if _, err := tbl.Push(ctx, kvstore.PushReq{
		Key:  kListRem,
		Item: kvstore.Item{ID: "item-1", Value: []byte("a")},
	}); err != nil {
		t.Fatalf("seed Push(kListRem, item-1): %v", err)
	}
	if _, err := tbl.Push(ctx, kvstore.PushReq{
		Key:  kListRem,
		Item: kvstore.Item{ID: "item-2", Value: []byte("b")},
	}); err != nil {
		t.Fatalf("seed Push(kListRem, item-2): %v", err)
	}
	if _, err := tbl.Push(ctx, kvstore.PushReq{
		Key:  kListClr,
		Item: kvstore.Item{ID: "item-c1", Value: []byte("c")},
	}); err != nil {
		t.Fatalf("seed Push(kListClr): %v", err)
	}

	// Flush seeded records into MemEngine so Sweep sees kExp via ScanMeta.
	if err := tbl.Commit(rt.CommittedLSN()); err != nil {
		t.Fatalf("Commit seeded records: %v", err)
	}

	// Advance clock so kExp is expired, then trip diskFull = true.
	clk.Advance(10 * time.Second)
	diskFull.Store(true)

	requireDiskFull := func(op string, err error) {
		t.Helper()
		oe, ok := shard.IsOverload(err)
		if !ok || oe.Reason != shard.OverloadDiskFull {
			t.Fatalf("%s under diskFull = %v, want *shard.OverloadError{OverloadDiskFull}", op, err)
		}
	}

	// Growth writes MUST reject with OverloadDiskFull:
	// 1. Set
	_, err = tbl.Set(ctx, kvstore.SetReq{Key: kVal, Value: []byte("updated")})
	requireDiskFull("Set", err)
	// 2. SetNX (Expected == 0)
	zero := uint64(0)
	_, err = tbl.Set(ctx, kvstore.SetReq{Key: kNX, Value: []byte("nx"), Expected: &zero})
	requireDiskFull("SetNX", err)
	// 3. SetIfMatch (Expected == meta1.Version)
	ver := meta1.Version
	_, err = tbl.Set(ctx, kvstore.SetReq{Key: kVal, Value: []byte("cas"), Expected: &ver})
	requireDiskFull("SetIfMatch", err)
	// 4. Extend
	err = tbl.Extend(ctx, kVal, clk.NowMS()+int64((2*time.Hour)/time.Millisecond))
	requireDiskFull("Extend", err)
	// 5. ListPush
	_, err = tbl.Push(ctx, kvstore.PushReq{Key: kListRem, Item: kvstore.Item{ID: "item-3", Value: []byte("z")}})
	requireDiskFull("ListPush", err)

	// Space-reclaiming writes MUST SUCCEED under diskFull == true:
	// 1. Delete
	if err := tbl.Delete(ctx, kvstore.DeleteReq{Key: kVal}); err != nil {
		t.Fatalf("Delete under diskFull must succeed: %v", err)
	}
	if _, _, err := tbl.Get(ctx, kVal, nil); !errors.Is(err, kvstore.ErrNotFound) {
		t.Fatalf("Get(kVal) after Delete = %v, want ErrNotFound", err)
	}
	// 2. ListRemove
	if err := tbl.Remove(ctx, kvstore.RemoveReq{Key: kListRem, IDs: []string{"item-1"}}); err != nil {
		t.Fatalf("ListRemove under diskFull must succeed: %v", err)
	}
	stRem, err := tbl.Stat(ctx, kListRem)
	if err != nil || stRem.Count != 1 {
		t.Fatalf("Stat(kListRem) after Remove = (%+v, %v), want Count=1", stRem, err)
	}
	// 3. ListClear
	if err := tbl.Clear(ctx, kListClr); err != nil {
		t.Fatalf("ListClear under diskFull must succeed: %v", err)
	}
	stClr, err := tbl.Stat(ctx, kListClr)
	if err != nil || stClr.Count != 0 {
		t.Fatalf("Stat(kListClr) after Clear = (%+v, %v), want Count=0", stClr, err)
	}
	// 4. SweepExpired
	_, deleted, err := tbl.Sweep(ctx, nil, 100)
	if err != nil || deleted != 1 {
		t.Fatalf("Sweep under diskFull = (deleted=%d, err=%v), want (1, nil)", deleted, err)
	}

	// Fenced / ReplicaOnly MUST take priority over OverloadDiskFull:
	if _, _, _, err := rt.Fence(); err != nil {
		t.Fatalf("Fence: %v", err)
	}
	if _, err := tbl.Set(ctx, kvstore.SetReq{Key: kNX, Value: []byte("fenced")}); !errors.Is(err, shard.ErrFenced) {
		t.Fatalf("Set while fenced + diskFull = %v, want shard.ErrFenced", err)
	}
	if err := tbl.Clear(ctx, kListRem); !errors.Is(err, shard.ErrFenced) {
		t.Fatalf("Clear while fenced + diskFull = %v, want shard.ErrFenced", err)
	}
	if err := rt.UnfenceFollower(rt.Term() + 1); err != nil {
		t.Fatalf("UnfenceFollower: %v", err)
	}
	if _, err := tbl.Set(ctx, kvstore.SetReq{Key: kNX, Value: []byte("replica")}); !errors.Is(err, shard.ErrNotPrimary) {
		t.Fatalf("Set while replicaOnly + diskFull = %v, want shard.ErrNotPrimary", err)
	}
}

func TestKVShardAdapterDynamicMaxOverlayBytes(t *testing.T) {
	tbl, _, _, stIface := newTestKVStaging(t, 64<<10, 4<<20, 4000)
	st := stIface.(*ShardStaging)

	if got := st.MaxOverlayBytes(); got != 4000 {
		t.Fatalf("initial MaxOverlayBytes = %d, want 4000", got)
	}

	k := valueKey(t, 1, "dyn")
	p := encodePutPayload(k, 1, make([]byte, 2000)) // cost = 512 + 2048 = 2560

	ok, err := st.Admit([]shard.AdmitItem{{Kind: shard.AdmitEngineRecord, LSN: 1, Payload: p}})
	if err != nil || !ok {
		t.Fatalf("Admit at 4000 budget = (%v, %v), want (true, nil)", ok, err)
	}

	// Shrink below single-record cost -> Admit must reject.
	st.SetMaxOverlayBytes(1024)
	if got := st.MaxOverlayBytes(); got != 1024 {
		t.Fatalf("MaxOverlayBytes after shrink = %d, want 1024", got)
	}
	ok, err = st.Admit([]shard.AdmitItem{{Kind: shard.AdmitEngineRecord, LSN: 1, Payload: p}})
	if err != nil || ok {
		t.Fatalf("Admit at 1024 budget = (%v, %v), want (false, nil)", ok, err)
	}

	// Zero selects Table.OverlayBudget().
	tbl.SetOverlayBudget(8192)
	if got := tbl.OverlayBudget(); got != 8192 {
		t.Fatalf("Table.OverlayBudget after SetOverlayBudget = %d, want 8192", got)
	}
	st.SetMaxOverlayBytes(0)
	if got := st.MaxOverlayBytes(); got != 8192 {
		t.Fatalf("MaxOverlayBytes(0) = %d, want Table.OverlayBudget 8192", got)
	}
	ok, err = st.Admit([]shard.AdmitItem{{Kind: shard.AdmitEngineRecord, LSN: 1, Payload: p}})
	if err != nil || !ok {
		t.Fatalf("Admit at 8192 budget = (%v, %v), want (true, nil)", ok, err)
	}

	// Negative disables the size cap.
	st.SetMaxOverlayBytes(-1)
	if got := st.MaxOverlayBytes(); got != -1 {
		t.Fatalf("MaxOverlayBytes(-1) = %d, want -1", got)
	}
	ok, err = st.Admit([]shard.AdmitItem{{Kind: shard.AdmitEngineRecord, LSN: 1, Payload: p}})
	if err != nil || !ok {
		t.Fatalf("Admit with negative budget = (%v, %v), want (true, nil)", ok, err)
	}

	// Concurrent SetMaxOverlayBytes + MaxOverlayBytes + Admit + SetOverlayBudget must be race-free.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			st.SetMaxOverlayBytes(1024)
			st.SetMaxOverlayBytes(8192)
			st.SetMaxOverlayBytes(0)
			tbl.SetOverlayBudget(16384)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			_ = st.MaxOverlayBytes()
			_, _ = st.Admit([]shard.AdmitItem{{Kind: shard.AdmitEngineRecord, LSN: 1, Payload: p}})
		}
	}()
	wg.Wait()
}
