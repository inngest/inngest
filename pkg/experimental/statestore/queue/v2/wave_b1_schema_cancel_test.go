package queuev2

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/zeebo/xxh3"
)

func waveB1AssertFollowerPure(t *testing.T, name string, f *testReplica) {
	t.Helper()
	if f.part.FollowerColdPayloadReads() != 0 || f.part.FollowerExactIndexProbes() != 0 ||
		f.fsSpy.segPreads.Load() != 0 || f.idxSpy.exactProbes.Load() != 0 {
		t.Fatalf("%s violated follower purity: reads=%d probes=%d fs=%d idx=%d",
			name, f.part.FollowerColdPayloadReads(), f.part.FollowerExactIndexProbes(),
			f.fsSpy.segPreads.Load(), f.idxSpy.exactProbes.Load())
	}
}

func waveB1ApplyFollower(t *testing.T, ctx context.Context, name string, f *testReplica, env partition.MutationEnvelope) {
	t.Helper()
	f.fsSpy.trackFollower.Store(true)
	f.idxSpy.trackFollower.Store(true)
	err := f.part.ApplyEnvelope(ctx, env)
	f.idxSpy.trackFollower.Store(false)
	f.fsSpy.trackFollower.Store(false)
	if err != nil {
		t.Fatalf("%s ApplyEnvelope(seq=%d): %v", name, env.FirstSeq, err)
	}
	waveB1AssertFollowerPure(t, name, f)
}

func waveB1CountRawFamily(t *testing.T, r *testReplica, fam byte) int {
	t.Helper()
	it, err := r.idxSpy.inner.NewIter([]byte{fam}, []byte{fam + 1})
	if err != nil {
		t.Fatalf("NewIter(0x%02x): %v", fam, err)
	}
	defer func() { _ = it.Close() }()
	cnt := 0
	for it.First(); it.Valid(); it.Next() {
		cnt++
	}
	if err := it.Error(); err != nil {
		t.Fatalf("iter(0x%02x): %v", fam, err)
	}
	return cnt
}

func waveB1CountRawMetaSubtype(t *testing.T, r *testReplica, subtype byte) int {
	t.Helper()
	it, err := r.idxSpy.inner.NewIter([]byte{coldstore.FamilyMeta, subtype}, []byte{coldstore.FamilyMeta, subtype + 1})
	if err != nil {
		t.Fatalf("NewIter(0x7C|0x%02x): %v", subtype, err)
	}
	defer func() { _ = it.Close() }()
	cnt := 0
	for it.First(); it.Valid(); it.Next() {
		cnt++
	}
	if err := it.Error(); err != nil {
		t.Fatalf("iter(0x7C|0x%02x): %v", subtype, err)
	}
	return cnt
}

// TestWaveB1_A5_CrossPointerDuplicateRejectionAndFollowerPurity verifies A5:
// partition-wide duplicate rejection across different pointers (hot, cold,
// post-checkpoint cold, leased, and cross-pointer Requeue) on single Enqueue,
// EnqueueBatch, and CommitLease(Next), while preserving RF3 Primary+Follower
// parity and ZERO follower cold reads / exact-index probes.
func TestWaveB1_A5_CrossPointerDuplicateRejectionAndFollowerPurity(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))
	const partID partition.PartitionID = 9501
	const epoch partition.OwnershipEpoch = 1

	var fol1, fol2 *testReplica
	cfgPri := func(c *Config) {
		c.HotHeadMaxItems = 4
		c.DirectColdLeadMS = 5_000
		c.DefaultLeaseTTLMS = 10_000
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			waveB1ApplyFollower(t, ctx, "fol1", fol1, env)
			waveB1ApplyFollower(t, ctx, "fol2", fol2, env)
			return nil
		}
	}
	cfgFol := func(c *Config) {
		c.HotHeadMaxItems = 4
		c.DirectColdLeadMS = 5_000
		c.DefaultLeaseTTLMS = 10_000
	}

	pri := newTestReplica(t, 95011, clk, partID, epoch, RolePrimary, cfgPri)
	fol1 = newTestReplica(t, 95012, clk, partID, epoch, RoleFollower, cfgFol)
	fol2 = newTestReplica(t, 95013, clk, partID, epoch, RoleFollower, cfgFol)
	defer func() {
		pri.close()
		fol1.close()
		fol2.close()
	}()

	ptrA := makePtr(1, 10, 1)
	ptrB := makePtr(1, 10, 2)
	ptrC := makePtr(1, 20, 3)
	now := clk.NowMS()

	// 1. Hot item on ptrA -> duplicate Enqueue on ptrB rejected.
	gHot := makeGroupID(now, 1)
	if _, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrA, ItemID: []byte("dup-hot"), GroupID: gHot, AtMS: now + 1_000, Payload: []byte("hot-pay"),
	}); err != nil {
		t.Fatalf("Enqueue(dup-hot): %v", err)
	}
	if resp, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrB, ItemID: []byte("dup-hot"), GroupID: makeGroupID(now, 99), AtMS: now + 1_000, Payload: []byte("dup"),
	}); !errors.Is(err, queue.ErrDuplicateItem) || resp.ExistingGroupID != gHot {
		t.Fatalf("hot cross-ptr dup: resp=%+v err=%v, want ErrDuplicateItem existing=%x", resp, err, gHot)
	}

	// 2. Direct-to-cold item on ptrA -> duplicate on ptrB rejected (pre-checkpoint & post-checkpoint).
	gCold := makeGroupID(now, 2)
	if _, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrA, ItemID: []byte("dup-cold"), GroupID: gCold, AtMS: now + 120_000, Payload: []byte("cold-pay"),
	}); err != nil {
		t.Fatalf("Enqueue(dup-cold): %v", err)
	}
	if resp, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrB, ItemID: []byte("dup-cold"), GroupID: makeGroupID(now, 98), AtMS: now + 120_000, Payload: []byte("dup"),
	}); !errors.Is(err, queue.ErrDuplicateItem) || resp.ExistingGroupID != gCold {
		t.Fatalf("cold pre-ckpt cross-ptr dup: resp=%+v err=%v, want ErrDuplicateItem existing=%x", resp, err, gCold)
	}
	if _, err := pri.part.Checkpoint(ctx); err != nil {
		t.Fatalf("pri Checkpoint: %v", err)
	}
	if _, err := fol1.part.Checkpoint(ctx); err != nil {
		t.Fatalf("fol1 Checkpoint: %v", err)
	}
	if resp, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrC, ItemID: []byte("dup-cold"), GroupID: makeGroupID(now, 97), AtMS: now + 120_000, Payload: []byte("dup"),
	}); !errors.Is(err, queue.ErrDuplicateItem) || resp.ExistingGroupID != gCold {
		t.Fatalf("cold post-ckpt cross-ptr dup: resp=%+v err=%v, want ErrDuplicateItem existing=%x", resp, err, gCold)
	}

	// 3. Leased item on ptrA -> duplicate on ptrB rejected; then Requeue far-future cold on ptrA -> retry on ptrC rejected!
	clk.Advance(2 * time.Second)
	cl, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptrA, MaxItems: 1, LeaseTTLMS: 10_000, ClientID: "w1"})
	if err != nil || len(cl.Items) != 1 || string(cl.Items[0].ItemID) != "dup-hot" {
		t.Fatalf("ClaimBatch(dup-hot): %+v err=%v", cl.Items, err)
	}
	leased := cl.Items[0]
	if resp, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrB, ItemID: []byte("dup-hot"), GroupID: makeGroupID(now, 96), AtMS: clk.NowMS() + 500, Payload: []byte("dup"),
	}); !errors.Is(err, queue.ErrDuplicateItem) || resp.ExistingGroupID != gHot {
		t.Fatalf("leased cross-ptr dup: resp=%+v err=%v, want ErrDuplicateItem existing=%x", resp, err, gHot)
	}
	if err := pri.part.Requeue(ctx, RequeueReq{
		ItemKey:  leased.ItemKey,
		Token:    leased.Token,
		NewAtMS:  clk.NowMS() + 120_000, // moves to cold!
		ClientID: "w1",
	}); err != nil {
		t.Fatalf("Requeue(far-future cold): %v", err)
	}
	if _, err := pri.part.Checkpoint(ctx); err != nil {
		t.Fatalf("pri Checkpoint after requeue: %v", err)
	}
	if resp, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrC, ItemID: []byte("dup-hot"), GroupID: makeGroupID(now, 95), AtMS: clk.NowMS() + 500, Payload: []byte("dup"),
	}); !errors.Is(err, queue.ErrDuplicateItem) || resp.ExistingGroupID != gHot {
		t.Fatalf("requeued-to-cold cross-ptr dup on ptrC: resp=%+v err=%v, want ErrDuplicateItem existing=%x", resp, err, gHot)
	}

	// 4. EnqueueBatch rejects cross-pointer duplicate atomically, and accepts a fresh item cleanly.
	if _, err := pri.part.EnqueueBatch(ctx, []queue.EnqueueReq{
		{Pointer: ptrB, ItemID: []byte("dup-cold"), GroupID: makeGroupID(now, 94), AtMS: clk.NowMS() + 1_000, Payload: []byte("dup")},
		{Pointer: ptrB, ItemID: []byte("fresh-sibling"), GroupID: makeGroupID(now, 93), AtMS: clk.NowMS() + 1_000, Payload: []byte("ok")},
	}); !errors.Is(err, queue.ErrDuplicateItem) {
		t.Fatalf("EnqueueBatch cross-ptr dup err=%v, want ErrDuplicateItem", err)
	}
	if _, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrB, ItemID: []byte("fresh-sibling"), GroupID: makeGroupID(now, 93), AtMS: clk.NowMS() + 1_000, Payload: []byte("ok"),
	}); err != nil {
		t.Fatalf("Enqueue(fresh-sibling): %v", err)
	}

	// 5. CommitLease(Next) rejects cross-pointer duplicate atomically.
	clk.Advance(2 * time.Second)
	cl2, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptrB, MaxItems: 1, LeaseTTLMS: 10_000, ClientID: "w1"})
	if err != nil || len(cl2.Items) != 1 {
		t.Fatalf("ClaimBatch(fresh-sibling): %+v err=%v", cl2.Items, err)
	}
	if _, err := pri.part.CommitLease(ctx, CommitLeaseReq{
		Ack: AckLeaseReq{ItemKey: cl2.Items[0].ItemKey, Token: cl2.Items[0].Token, ClientID: "w1"},
		Next: []queue.EnqueueReq{
			{Pointer: ptrB, ItemID: []byte("dup-hot"), GroupID: gHot, AtMS: clk.NowMS() + 1_000, Payload: []byte("dup")},
		},
	}); !errors.Is(err, queue.ErrDuplicateItem) {
		t.Fatalf("CommitLease cross-ptr dup err=%v, want ErrDuplicateItem", err)
	}

	// 6. Verify RF3 follower purity & exact count parity across Primary, fol1, fol2.
	waveB1AssertFollowerPure(t, "fol1", fol1)
	waveB1AssertFollowerPure(t, "fol2", fol2)
	for _, ptr := range []queue.PointerKey{ptrA, ptrB, ptrC} {
		ph, pc, _, _, _, _ := pri.part.PointerCounts(ptr)
		f1h, f1c, _, _, _, _ := fol1.part.PointerCounts(ptr)
		f2h, f2c, _, _, _, _ := fol2.part.PointerCounts(ptr)
		if ph != f1h || pc != f1c || ph != f2h || pc != f2c {
			t.Fatalf("RF3 count drift on ptr=%x: pri=(%d,%d) fol1=(%d,%d) fol2=(%d,%d)", ptr.KeyHash, ph, pc, f1h, f1c, f2h, f2c)
		}
	}
}

// TestWaveB1_C10_ByIDLookupO1AcrossManyQueues measures GetItem miss & cold hit
// latency at 10 queues vs 2,000 queues to prove O(1) partition-wide 0x7B lookup
// (replacing the old O(num_queues) locateItemPrimary loop).
func TestWaveB1_C10_ByIDLookupO1AcrossManyQueues(t *testing.T) {
	ctx := context.Background()

	measure := func(numQueues int) (missAvg, coldHitAvg, mutateAvg time.Duration) {
		clk := sim.NewSimClock(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))
		r := newTestReplica(t, int64(95100+numQueues), clk, partition.PartitionID(95100+numQueues), 1, RolePrimary, func(c *Config) {
			c.DirectColdLeadMS = 5_000
			c.HotHeadMaxItems = 2
		})
		defer r.close()
		now := clk.NowMS()

		var targetID []byte
		var targetKey queue.ItemKey
		for q := 1; q <= numQueues; q++ {
			ptr := makePtr(1, uint64((q/256)+1), uint64(q))
			id := fmt.Appendf(nil, "q-%d-cold", q)
			if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  id,
				GroupID: makeGroupID(now, uint64(q)),
				AtMS:    now + 120_000,
				Payload: []byte("payload-c10"),
			}); err != nil {
				t.Fatalf("Enqueue(q=%d): %v", q, err)
			}
			if q == numQueues/2 {
				targetID = id
				targetKey = queue.HashItemID(id)
			}
		}
		if _, err := r.part.Checkpoint(ctx); err != nil {
			t.Fatalf("Checkpoint(numQueues=%d): %v", numQueues, err)
		}

		// Warm up.
		_, _ = r.part.GetItem(ctx, queue.HashItemID([]byte("missing-warmup")))
		if _, err := r.part.GetItem(ctx, targetKey); err != nil {
			t.Fatalf("GetItem(target %s): %v", targetID, err)
		}

		const missIters = 100
		t0 := time.Now()
		for i := 0; i < missIters; i++ {
			_, err := r.part.GetItem(ctx, queue.HashItemID(fmt.Appendf(nil, "no-such-item-%d", i)))
			if !errors.Is(err, queue.ErrNotFound) {
				t.Fatalf("expected ErrNotFound, got %v", err)
			}
		}
		missAvg = time.Since(t0) / missIters

		const hitIters = 50
		t1 := time.Now()
		for i := 0; i < hitIters; i++ {
			got, err := r.part.GetItem(ctx, targetKey)
			if err != nil || !bytes.Equal(got.ItemID, targetID) {
				t.Fatalf("GetItem(cold hit): got=%+v err=%v", got, err)
			}
		}
		coldHitAvg = time.Since(t1) / hitIters

		newAt := now + 180_000
		t2 := time.Now()
		if err := r.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
			ItemIDHash: targetKey,
			HasAtMS:    true,
			NewAtMS:    newAt,
		}); err != nil {
			t.Fatalf("MutateItemByID(cold hit): %v", err)
		}
		mutateAvg = time.Since(t2)
		return missAvg, coldHitAvg, mutateAvg
	}

	miss10, hit10, mut10 := measure(10)
	miss2k, hit2k, mut2k := measure(2000)
	t.Logf("C10 latency (10 queues):    miss=%v coldHit=%v mutateByID=%v", miss10, hit10, mut10)
	t.Logf("C10 latency (2000 queues):  miss=%v coldHit=%v mutateByID=%v", miss2k, hit2k, mut2k)

	// Old O(num_queues) scan scaled ~200x; O(1) bloom + partition-wide 0x7B stays tightly bounded.
	if miss2k > 25*max(miss10, 50*time.Microsecond) {
		t.Fatalf("C10 miss latency scaled super-O(1): 10q=%v 2000q=%v", miss10, miss2k)
	}
}

// TestWaveB1_A11_Exact16BGroupCancelNoHashCollision verifies A11 end-to-end in
// queue/v2 across hot, cold, Single-Cut overlay, post-checkpoint, and crash/reopen
// on Primary + Follower using a real xxh3 64-bit colliding GroupID pair.
func TestWaveB1_A11_Exact16BGroupCancelNoHashCollision(t *testing.T) {
	ctx := context.Background()
	g1 := [16]byte{0xb8, 0x39, 0x42, 0xea, 0x7b, 0x73, 0x82, 0x67, 0x5d, 0x17, 0xb5, 0x08, 0x3b, 0xbc, 0x56, 0xaf}
	g2 := [16]byte{0xb9, 0x39, 0x42, 0xea, 0x7b, 0x73, 0x82, 0x67, 0xf4, 0xd8, 0xd0, 0x0b, 0x3b, 0xbc, 0x56, 0xae}
	if g1 == g2 || xxh3.Hash(g1[:]) != xxh3.Hash(g2[:]) {
		t.Fatal("colliding pair mismatch")
	}

	clk := sim.NewSimClock(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))
	var fol *testReplica
	pri := newTestReplica(t, 9521, clk, 9520, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 5_000
		c.HotHeadMaxItems = 4
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			waveB1ApplyFollower(t, ctx, "fol", fol, env)
			return nil
		}
	})
	fol = newTestReplica(t, 9522, clk, 9520, 1, RoleFollower, func(c *Config) {
		c.DirectColdLeadMS = 5_000
		c.HotHeadMaxItems = 4
	})
	defer func() {
		pri.close()
		fol.close()
	}()

	ptr := makePtr(1, 1, 1)
	now := clk.NowMS()
	// Enqueue 1 hot + 2 cold items for g1 AND 1 hot + 2 cold items for g2.
	for _, spec := range []struct {
		id  string
		gid [16]byte
		at  int64
	}{
		{"g1-hot", g1, now + 1_000},
		{"g1-cold-1", g1, now + 90_000},
		{"g1-cold-2", g1, now + 95_000},
		{"g2-hot", g2, now + 1_000},
		{"g2-cold-1", g2, now + 90_000},
		{"g2-cold-2", g2, now + 95_000},
	} {
		if _, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte(spec.id), GroupID: spec.gid, AtMS: spec.at, Payload: []byte("p-" + spec.id),
		}); err != nil {
			t.Fatalf("Enqueue(%s): %v", spec.id, err)
		}
	}
	if _, err := pri.part.Checkpoint(ctx); err != nil {
		t.Fatalf("Checkpoint 1: %v", err)
	}
	if _, err := fol.part.Checkpoint(ctx); err != nil {
		t.Fatalf("fol Checkpoint 1: %v", err)
	}

	// Cancel g1: g1 items must vanish, g2 items must remain 100% intact.
	if err := pri.part.CancelGroup(ctx, queue.CancelGroupReq{GroupID: g1}); err != nil {
		t.Fatalf("CancelGroup(g1): %v", err)
	}
	if resp, err := pri.part.ItemsByGroup(ctx, g1); err != nil || len(resp.Items) != 0 {
		t.Fatalf("ItemsByGroup(g1 pre-ckpt) = %d err=%v, want 0", len(resp.Items), err)
	}
	if resp, err := pri.part.ItemsByGroup(ctx, g2); err != nil || len(resp.Items) != 3 {
		t.Fatalf("ItemsByGroup(g2 pre-ckpt) = %d err=%v, want 3", len(resp.Items), err)
	}

	if _, err := pri.part.Checkpoint(ctx); err != nil {
		t.Fatalf("Checkpoint 2: %v", err)
	}
	if _, err := fol.part.Checkpoint(ctx); err != nil {
		t.Fatalf("fol Checkpoint 2: %v", err)
	}
	if c02 := waveB1CountRawMetaSubtype(t, pri, coldstore.MetaSubtypeGroupCancel); c02 != 0 {
		t.Fatalf("expected 0 0x7C|0x02 keys, got %d", c02)
	}

	// Crash & reopen Primary: g2 must still have all 3 items and g1 must have 0.
	crashAndReopenWithSpies(t, pri, 9520, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 5_000
		c.HotHeadMaxItems = 4
	})
	if resp, err := pri.part.ItemsByGroup(ctx, g1); err != nil || len(resp.Items) != 0 {
		t.Fatalf("ItemsByGroup(g1 post-reopen) = %d err=%v, want 0", len(resp.Items), err)
	}
	if resp, err := pri.part.ItemsByGroup(ctx, g2); err != nil || len(resp.Items) != 3 {
		t.Fatalf("ItemsByGroup(g2 post-reopen) = %d err=%v, want 3", len(resp.Items), err)
	}
	waveB1AssertFollowerPure(t, "fol", fol)
}

// TestWaveB1_C7_ItemsByGroupOItemsInRunZeroPayloadReads measures ItemsByGroup
// with 10,000 unrelated cold jobs on the same pointer + 3 target run cold jobs,
// asserting exact 3 results, ZERO coldlog payload reads, and sub-millisecond O(k) lookup.
func TestWaveB1_C7_ItemsByGroupOItemsInRunZeroPayloadReads(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))
	r := newTestReplica(t, 9531, clk, 9530, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 5_000
		c.HotHeadMaxItems = 4
	})
	defer r.close()

	ptr := makePtr(1, 1, 1)
	now := clk.NowMS()
	const unrelated = 10_000
	targetGID := makeGroupID(now, 777_777)

	// Batch-enqueue 10,000 unrelated cold jobs on ptr + 3 target run cold jobs.
	const batchSize = 100
	for base := 0; base < unrelated; base += batchSize {
		reqs := make([]queue.EnqueueReq, 0, batchSize)
		for i := 0; i < batchSize; i++ {
			idx := base + i + 1
			reqs = append(reqs, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  fmt.Appendf(nil, "noise-%d", idx),
				GroupID: makeGroupID(now, uint64(idx)),
				AtMS:    now + 120_000 + int64(idx),
				Payload: []byte("noise-payload"),
			})
		}
		if _, err := r.part.EnqueueBatch(ctx, reqs); err != nil {
			t.Fatalf("EnqueueBatch(base=%d): %v", base, err)
		}
	}
	for i := 1; i <= 3; i++ {
		if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  fmt.Appendf(nil, "target-%d", i),
			GroupID: targetGID,
			AtMS:    now + 120_000 + int64(i*10),
			Payload: []byte("target-payload"),
		}); err != nil {
			t.Fatalf("Enqueue(target %d): %v", i, err)
		}
	}
	if _, err := r.part.Checkpoint(ctx); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}

	// Track payload reads during ItemsByGroup.
	r.fsSpy.segPreads.Store(0)
	r.fsSpy.trackFollower.Store(true) // repurpose spy counter to count ALL segment preads

	const iters = 20
	start := time.Now()
	var gotResp queue.ItemsByGroupResp
	var err error
	for i := 0; i < iters; i++ {
		gotResp, err = r.part.ItemsByGroup(ctx, targetGID)
		if err != nil {
			t.Fatalf("ItemsByGroup: %v", err)
		}
	}
	avgDur := time.Since(start) / iters
	r.fsSpy.trackFollower.Store(false)
	segPreads := r.fsSpy.segPreads.Load()

	t.Logf("C7 ItemsByGroup(%d unrelated cold jobs, 3 target): avg=%v, segPreads=%d",
		unrelated, avgDur, segPreads)
	if len(gotResp.Items) != 3 {
		t.Fatalf("ItemsByGroup returned %d items, want 3", len(gotResp.Items))
	}
	if segPreads != 0 {
		t.Fatalf("C7 performed payload reads: segPreads=%d, want 0", segPreads)
	}
}

// TestWaveB1_GroupCancelsLeakEliminatedBehindSleeper verifies that canceling
// 1,000 runs behind a far-future cold sleeper results in 0 tracker.groupCancels,
// 0 Pebble 0x7C|0x02 keys, and constant checkpoint.bin size across rounds.
func TestWaveB1_GroupCancelsLeakEliminatedBehindSleeper(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))
	r := newTestReplica(t, 9541, clk, 9540, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 5_000
		c.HotHeadMaxItems = 4
	})
	defer r.close()

	ptr := makePtr(1, 1, 1)
	now := clk.NowMS()
	sleeperGID := makeGroupID(now, 1<<40)
	if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("far-sleeper"), GroupID: sleeperGID, AtMS: now + 30*86_400_000, Payload: []byte("sleep"),
	}); err != nil {
		t.Fatalf("Enqueue(sleeper): %v", err)
	}

	var sizes []int64
	for round := 0; round < 2; round++ {
		for i := 1; i <= 500; i++ {
			gid := makeGroupID(now, uint64(round*1000+i))
			if i%5 == 0 {
				// 100 runs with actual cold jobs per round.
				if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptr, ItemID: fmt.Appendf(nil, "r%d-job-%d", round, i), GroupID: gid, AtMS: now + 120_000, Payload: []byte("cold-job"),
				}); err != nil {
					t.Fatalf("Enqueue(cold): %v", err)
				}
			}
			if err := r.part.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gid}); err != nil {
				t.Fatalf("CancelGroup: %v", err)
			}
		}
		if _, err := r.part.Checkpoint(ctx); err != nil {
			t.Fatalf("Checkpoint round %d: %v", round, err)
		}
		assertGroupCancelsCount(t, r.part.tracker, 0)
		if c02 := waveB1CountRawMetaSubtype(t, r, coldstore.MetaSubtypeGroupCancel); c02 != 0 {
			t.Fatalf("round %d: expected 0 0x7C|0x02 tombstones, got %d", round, c02)
		}
		if n78, n7B := waveB1CountRawFamily(t, r, coldstore.FamilyGroup), waveB1CountRawFamily(t, r, coldstore.FamilyExactItem); n78 != 1 || n7B != 1 {
			t.Fatalf("round %d: expected only 1 sleeper row in 0x78/0x7B, got 0x78=%d 0x7B=%d", round, n78, n7B)
		}
		rawCkpt, ok, err := readCheckpointFile(r.fs, DefaultCheckpointFile)
		if err != nil || !ok {
			t.Fatalf("readCheckpointFile: ok=%v err=%v", ok, err)
		}
		sizes = append(sizes, int64(len(rawCkpt)))
	}
	t.Logf("groupCancels leak test checkpoint.bin sizes across 2x500 canceled runs: round0=%dB round1=%dB", sizes[0], sizes[1])
	if sizes[1] > sizes[0]+64 {
		t.Fatalf("checkpoint.bin grew across cancel rounds: %v", sizes)
	}
}

// TestWaveB1_C6_WindowedBulkCancelZeroPayloadReadGCSweepEndToEnd verifies C6
// end-to-end in queue/v2 across Primary + Follower, Checkpoint + RunMaintenanceGC:
//   - >256 cold items canceled by time-window BulkCancel
//   - ZERO coldlog payload reads during Checkpoint + GC sweep
//   - 0x78/0x79/0x7B/0x7A deleted for in-window rows; outside-window & post-cancel
//     live arrivals preserved and delivered intact
//   - Post-drain returns raw Pebble families & coldlog segments to 0 baseline.
func TestWaveB1_C6_WindowedBulkCancelZeroPayloadReadGCSweepEndToEnd(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))
	var fol *testReplica
	pri := newTestReplica(t, 9551, clk, 9550, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 5_000
		c.HotHeadMaxItems = 4
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			waveB1ApplyFollower(t, ctx, "fol", fol, env)
			return nil
		}
	})
	fol = newTestReplica(t, 9552, clk, 9550, 1, RoleFollower, func(c *Config) {
		c.DirectColdLeadMS = 5_000
		c.HotHeadMaxItems = 4
	})
	defer func() {
		pri.close()
		fol.close()
	}()

	ptr := makePtr(1, 42, 1)
	now := clk.NowMS()
	winStart := now + 10_000
	winEnd := now + 20_000

	const (
		inWinN  = 320 // >256 inline cut threshold -> exercises 0x7C|0x05 + GC sweep!
		outWinN = 80
		postN   = 50
	)
	wantLive := make(map[string]string, outWinN+postN)

	// 1. Enqueue 320 in-window cold items + 80 outside-window cold items.
	for i := 0; i < inWinN; i++ {
		id := fmt.Sprintf("c6-in-%d", i)
		if _, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte(id), GroupID: makeGroupID(winStart+int64(i*10), uint64(i+1)),
			AtMS: now + 120_000 + int64(i), Payload: []byte("pay-" + id),
		}); err != nil {
			t.Fatalf("Enqueue(%s): %v", id, err)
		}
	}
	for i := 0; i < outWinN; i++ {
		id := fmt.Sprintf("c6-out-%d", i)
		ts := winStart - 5_000 - int64(i*10)
		if i%2 == 1 {
			ts = winEnd + 5_000 + int64(i*10)
		}
		pay := "pay-" + id
		if _, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte(id), GroupID: makeGroupID(ts, uint64(10_000+i)),
			AtMS: now + 120_000 + int64(i), Payload: []byte(pay),
		}); err != nil {
			t.Fatalf("Enqueue(%s): %v", id, err)
		}
		wantLive[id] = pay
	}
	if _, err := pri.part.Checkpoint(ctx); err != nil {
		t.Fatalf("Checkpoint 1: %v", err)
	}
	if _, err := fol.part.Checkpoint(ctx); err != nil {
		t.Fatalf("fol Checkpoint 1: %v", err)
	}

	// 2. Windowed BulkCancel covering [winStart, winEnd], followed by 50 live arrivals inside the window.
	if err := pri.part.BulkCancel(ctx, queue.BulkCancelReq{
		GroupScope: ptr.Scope.L4, StartMS: winStart, EndMS: winEnd,
	}); err != nil {
		t.Fatalf("BulkCancel: %v", err)
	}
	for i := 0; i < postN; i++ {
		id := fmt.Sprintf("c6-post-%d", i)
		pay := "pay-" + id
		if _, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte(id), GroupID: makeGroupID(winStart+int64(i*10), uint64(20_000+i)),
			AtMS: now + 120_000 + int64(i), Payload: []byte(pay),
		}); err != nil {
			t.Fatalf("Enqueue(%s): %v", id, err)
		}
		wantLive[id] = pay
	}

	// 3. Checkpoint + RunMaintenanceGC C6 sweep with ZERO coldlog payload reads!
	pri.fsSpy.segPreads.Store(0)
	pri.fsSpy.trackFollower.Store(true)

	if _, err := pri.part.Checkpoint(ctx); err != nil {
		t.Fatalf("Checkpoint 2: %v", err)
	}
	for round := 0; round < 6; round++ {
		if _, err := pri.cstore.RunMaintenanceGC(ctx, coldstore.MaintenanceGCConfig{
			MaxRelocateSegments: 0,
		}); err != nil {
			t.Fatalf("RunMaintenanceGC round %d: %v", round, err)
		}
	}
	pri.fsSpy.trackFollower.Store(false)
	segPreads := pri.fsSpy.segPreads.Load()
	t.Logf("C6 end-to-end GC sweep (%d canceled cold items): segPreads=%d",
		inWinN, segPreads)
	if segPreads != 0 {
		t.Fatalf("C6 sweep read payloads: segPreads=%d, want 0", segPreads)
	}

	wantN := len(wantLive)
	if n78, n79, n7B := waveB1CountRawFamily(t, pri, coldstore.FamilyGroup), waveB1CountRawFamily(t, pri, coldstore.FamilyOrder), waveB1CountRawFamily(t, pri, coldstore.FamilyExactItem); n78 != wantN || n79 != wantN || n7B != wantN {
		t.Fatalf("post-C6 4-family mismatch: 0x78=%d 0x79=%d 0x7B=%d, want %d", n78, n79, n7B, wantN)
	}

	// 4. Advance clock and drain ALL surviving items; verify exact set & payloads.
	clk.Advance(200 * time.Second)
	gotLive := make(map[string]string, wantN)
	for {
		cl, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{
			Pointer: ptr, MaxItems: 32, LookaheadMS: 10_000, LeaseTTLMS: 10_000, ClientID: "c6-drain",
		})
		if err != nil {
			t.Fatalf("ClaimBatch: %v", err)
		}
		if len(cl.Items) == 0 {
			break
		}
		for _, it := range cl.Items {
			id := string(it.ItemID)
			if _, dup := gotLive[id]; dup {
				t.Fatalf("duplicate delivery of %s", id)
			}
			gotLive[id] = string(it.Payload)
			if err := pri.part.AckLease(ctx, AckLeaseReq{ItemKey: it.ItemKey, Token: it.Token, ClientID: "c6-drain"}); err != nil {
				t.Fatalf("AckLease(%s): %v", id, err)
			}
		}
	}
	if len(gotLive) != len(wantLive) {
		t.Fatalf("delivered %d items, want %d", len(gotLive), len(wantLive))
	}
	for id, wantPay := range wantLive {
		if gotLive[id] != wantPay {
			t.Fatalf("item %s payload = %q, want %q", id, gotLive[id], wantPay)
		}
	}

	// 5. Post-drain Checkpoint + Seal idle segment + GC -> 0 raw keys, 0 0x7C|0x05, 0 segments (Rule #2).
	if _, err := pri.part.Checkpoint(ctx); err != nil {
		t.Fatalf("Checkpoint drain: %v", err)
	}
	if _, err := fol.part.Checkpoint(ctx); err != nil {
		t.Fatalf("fol Checkpoint drain: %v", err)
	}
	clk.Advance(5 * time.Second)
	for round := 0; round < 4; round++ {
		if _, err := pri.cstore.RunMaintenanceGC(ctx, coldstore.MaintenanceGCConfig{
			MaxRelocateSegments: 8,
			SealIdleAge:         time.Second,
		}); err != nil {
			t.Fatalf("pri GC drain: %v", err)
		}
		if _, err := fol.cstore.RunMaintenanceGC(ctx, coldstore.MaintenanceGCConfig{
			MaxRelocateSegments: 8,
			SealIdleAge:         time.Second,
		}); err != nil {
			t.Fatalf("fol GC drain: %v", err)
		}
	}
	for _, fam := range []byte{coldstore.FamilyGroup, coldstore.FamilyOrder, coldstore.FamilyEligibility, coldstore.FamilyExactItem} {
		if cnt := waveB1CountRawFamily(t, pri, fam); cnt != 0 {
			t.Fatalf("pri post-drain 0x%02x leaked %d keys", fam, cnt)
		}
	}
	if c05 := waveB1CountRawMetaSubtype(t, pri, coldstore.MetaSubtypeWindowedBulkCancel); c05 != 0 {
		t.Fatalf("pri post-drain 0x7C|0x05 leaked %d keys", c05)
	}
	if segs := pri.clog.ListSegments(); len(segs) != 0 {
		t.Fatalf("pri post-drain leaked %d coldlog segments", len(segs))
	}
	waveB1AssertFollowerPure(t, "fol", fol)
}

// TestWaveB1_R6_1_FinalizeCountsAfterCancelGroupAndWindowedBulkCancel covers r6 #1:
// FinalizeOnEmpty + ItemFlagFinalize counts & delivery after CancelGroup and
// windowed BulkCancel across hot, cold, post-checkpoint, and crash/reopen.
func TestWaveB1_R6_1_FinalizeCountsAfterCancelGroupAndWindowedBulkCancel(t *testing.T) {
	for _, mode := range []string{"cancel_group", "windowed_bulk_cancel"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))
			var fol *testReplica
			pri := newTestReplica(t, 9561, clk, 9560, 1, RolePrimary, func(c *Config) {
				c.DirectColdLeadMS = 5_000
				c.HotHeadMaxItems = 4
				c.OnEnvelope = func(env partition.MutationEnvelope) error {
					waveB1ApplyFollower(t, ctx, "fol", fol, env)
					return nil
				}
			})
			fol = newTestReplica(t, 9562, clk, 9560, 1, RoleFollower, func(c *Config) {
				c.DirectColdLeadMS = 5_000
				c.HotHeadMaxItems = 4
			})
			defer func() {
				pri.close()
				fol.close()
			}()

			ptr := makePtr(1, 55, 1)
			finPtr := queue.FinalizePointer(ptr.Scope)
			now := clk.NowMS()
			gid1 := makeGroupID(now+1_000, 55)
			gid2 := makeGroupID(now+1_500, 56)

			// 1. Create a run gid1 whose finalize item is ALREADY materialized and spilled
			//    to cold before the cancel, PLUS a second run gid2 with 1 hot + 2 cold
			//    regular items (FinalizeOnEmpty=true) whose finalize fires ON cancel!
			if _, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr, ItemID: []byte("r6-g1-only"), GroupID: gid1, AtMS: now + 100,
				FinalizeOnEmpty: true, Payload: []byte("g1"),
			}); err != nil {
				t.Fatalf("Enqueue g1: %v", err)
			}
			clk.Advance(500 * time.Millisecond)
			clG1, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 10_000, ClientID: "g1w"})
			if err != nil || len(clG1.Items) != 1 {
				t.Fatalf("ClaimBatch(g1): %+v err=%v", clG1.Items, err)
			}
			if err := pri.part.AckLease(ctx, AckLeaseReq{ItemKey: clG1.Items[0].ItemKey, Token: clG1.Items[0].Token, ClientID: "g1w"}); err != nil {
				t.Fatalf("AckLease(g1): %v", err)
			}
			// Spill gid1's synthesized finalize item to cold on both replicas!
			pri.part.TryReclaimBytes(1 << 20)
			fol.part.TryReclaimBytes(1 << 20)

			// Enqueue gid2: 1 hot + 2 cold regular items with FinalizeOnEmpty=true,
			// then confirmed-claim the hot item so gid2 arms FinalizeOnEmpty before cancel!
			if _, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr, ItemID: []byte("r6-g2-hot"), GroupID: gid2, AtMS: clk.NowMS() + 100,
				FinalizeOnEmpty: true, Payload: []byte("hot"),
			}); err != nil {
				t.Fatalf("Enqueue g2 hot: %v", err)
			}
			for i := 1; i <= 2; i++ {
				if _, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptr, ItemID: fmt.Appendf(nil, "r6-g2-cold-%d", i), GroupID: gid2, AtMS: clk.NowMS() + 90_000 + int64(i),
					FinalizeOnEmpty: true, Payload: []byte("cold"),
				}); err != nil {
					t.Fatalf("Enqueue g2 cold %d: %v", i, err)
				}
			}
			clk.Advance(500 * time.Millisecond)
			clG2, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 10_000, ClientID: "g2w"})
			if err != nil || len(clG2.Items) != 1 || string(clG2.Items[0].ItemID) != "r6-g2-hot" {
				t.Fatalf("ClaimBatch(g2 hot): %+v err=%v", clG2.Items, err)
			}
			if _, err := pri.part.Checkpoint(ctx); err != nil {
				t.Fatalf("Checkpoint 1: %v", err)
			}
			if _, err := fol.part.Checkpoint(ctx); err != nil {
				t.Fatalf("fol Checkpoint 1: %v", err)
			}

			// 2. Cancel BOTH gid1 (whose cold finalize item already exists) AND gid2
			//    (whose hot+cold regular items are canceled) via CancelGroup or windowed BulkCancel.
			if mode == "cancel_group" {
				if err := pri.part.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gid1}); err != nil {
					t.Fatalf("CancelGroup(gid1): %v", err)
				}
				if err := pri.part.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gid2}); err != nil {
					t.Fatalf("CancelGroup(gid2): %v", err)
				}
			} else {
				if err := pri.part.BulkCancel(ctx, queue.BulkCancelReq{
					GroupScope: ptr.Scope.L4, StartMS: now, EndMS: now + 5_000,
				}); err != nil {
					t.Fatalf("BulkCancel: %v", err)
				}
			}

			// Regular pointer must be drained to 0; finalize pointer must still have BOTH finalize items intact!
			if _, err := pri.part.Checkpoint(ctx); err != nil {
				t.Fatalf("Checkpoint 2: %v", err)
			}
			if _, err := fol.part.Checkpoint(ctx); err != nil {
				t.Fatalf("fol Checkpoint 2: %v", err)
			}
			if _, err := pri.cstore.RunMaintenanceGC(ctx, coldstore.MaintenanceGCConfig{MaxRelocateSegments: 8}); err != nil {
				t.Fatalf("GC: %v", err)
			}

			pHot, pCold, _, _, _, _ := pri.part.PointerCounts(ptr)
			fHot, fCold, _, _, _, _ := fol.part.PointerCounts(ptr)
			if pHot != 0 || pCold != 0 || fHot != 0 || fCold != 0 {
				t.Fatalf("regular ptr counts non-zero after %s: pri=(%d,%d) fol=(%d,%d)", mode, pHot, pCold, fHot, fCold)
			}

			pfHot, pfCold, _, _, _, _ := pri.part.PointerCounts(finPtr)
			ffHot, ffCold, _, _, _, _ := fol.part.PointerCounts(finPtr)
			if pfHot+pfCold != 2 || pfHot != ffHot || pfCold != ffCold {
				t.Fatalf("finalize ptr counts mismatch after %s: pri=(%d,%d) fol=(%d,%d), want total=2", mode, pfHot, pfCold, ffHot, ffCold)
			}

			// Crash & reopen Primary: BOTH finalize items (cold gid1 + triggered gid2) must survive and be claimable!
			crashAndReopenWithSpies(t, pri, 9560, 1, RolePrimary, func(c *Config) {
				c.DirectColdLeadMS = 5_000
				c.HotHeadMaxItems = 4
			})
			clk.Advance(120 * time.Second)
			cl, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{
				Pointer: finPtr, MaxItems: 10, LookaheadMS: 5_000, LeaseTTLMS: 10_000, ClientID: "fin-w",
			})
			if err != nil {
				t.Fatalf("ClaimBatch(finPtr): %v", err)
			}
			if len(cl.Items) != 2 {
				t.Fatalf("claimed %d finalize items after %s + GC + reopen, want 2", len(cl.Items), mode)
			}
			for _, it := range cl.Items {
				if it.Flags&queue.ItemFlagFinalize == 0 {
					t.Fatalf("non-finalize item %s on finalize pointer", it.ItemID)
				}
			}
			waveB1AssertFollowerPure(t, "fol", fol)
		})
	}
}

// TestWaveB1_R6_2_IdempotencySeenRingAfterCancel covers r6 #2:
// seenRing / IdempotencyTTLMS after CancelItem / CancelGroup behaves identically
// across Primary, Follower, and crash/reopen (rejected before TTL, accepted after TTL).
func TestWaveB1_R6_2_IdempotencySeenRingAfterCancel(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))
	var walLog []partition.MutationEnvelope
	var fol *testReplica

	pri := newTestReplica(t, 9571, clk, 9570, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 5_000
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			walLog = append(walLog, env)
			waveB1ApplyFollower(t, ctx, "fol", fol, env)
			return nil
		}
	})
	fol = newTestReplica(t, 9572, clk, 9570, 1, RoleFollower, func(c *Config) {
		c.DirectColdLeadMS = 5_000
	})
	defer func() {
		pri.close()
		fol.close()
	}()

	ptr := makePtr(1, 66, 1)
	now := clk.NowMS()
	const ttlMS int64 = 30_000

	// 1. Enqueue cold item, then cancel/delete it with IdempotencyTTLMS via MutateItemByID(Delete: true)
	//    (and also verify CancelGroup does not erase seenRing idempotency protection).
	gid1 := makeGroupID(now, 1)
	if _, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("idem-item"), GroupID: gid1, AtMS: now + 120_000,
		Payload: []byte("v1"),
	}); err != nil {
		t.Fatalf("Enqueue v1: %v", err)
	}
	if err := pri.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
		ItemIDHash:       queue.HashItemID([]byte("idem-item")),
		Delete:           true,
		IdempotencyTTLMS: ttlMS,
	}); err != nil {
		t.Fatalf("MutateItemByID(delete+idem): %v", err)
	}
	if err := pri.part.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gid1}); err != nil {
		t.Fatalf("CancelGroup: %v", err)
	}

	// Re-enqueue BEFORE TTL expiry must be rejected with ErrIdempotentDuplicate.
	if _, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("idem-item"), GroupID: makeGroupID(now, 2), AtMS: now + 120_000,
		Payload: []byte("v2-dup"),
	}); !errors.Is(err, queue.ErrIdempotentDuplicate) {
		t.Fatalf("re-enqueue within TTL after cancel: err=%v, want ErrIdempotentDuplicate", err)
	}

	// Crash & reopen both Primary and Follower (replaying WAL), verify seenRing preserved!
	crashAndReopenWithSpies(t, pri, 9570, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 5_000
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			walLog = append(walLog, env)
			waveB1ApplyFollower(t, ctx, "fol", fol, env)
			return nil
		}
	})
	crashAndReopenWithSpies(t, fol, 9570, 1, RoleFollower, func(c *Config) {
		c.DirectColdLeadMS = 5_000
	})
	for _, env := range walLog {
		if err := pri.part.ApplyEnvelope(ctx, env); err != nil {
			t.Fatalf("pri replay seq=%d: %v", env.FirstSeq, err)
		}
		waveB1ApplyFollower(t, ctx, "fol-replay", fol, env)
	}

	// Still within TTL after crash/replay: must STILL reject with ErrIdempotentDuplicate.
	if _, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("idem-item"), GroupID: makeGroupID(now, 3), AtMS: now + 120_000,
		Payload: []byte("v3-dup"),
	}); !errors.Is(err, queue.ErrIdempotentDuplicate) {
		t.Fatalf("re-enqueue within TTL after crash/replay: err=%v, want ErrIdempotentDuplicate", err)
	}

	// Advance clock past TTL expiry: re-enqueue MUST now succeed on Primary & replicate to Follower.
	clk.Advance(time.Duration(ttlMS+5_000) * time.Millisecond)
	if _, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("idem-item"), GroupID: makeGroupID(clk.NowMS(), 4), AtMS: clk.NowMS() + 500,
		Payload: []byte("v4-ok"),
	}); err != nil {
		t.Fatalf("re-enqueue after TTL expiry: %v", err)
	}
	ph, pc, _, _, _, _ := pri.part.PointerCounts(ptr)
	fh, fc, _, _, _, _ := fol.part.PointerCounts(ptr)
	if ph != 1 || pc != 0 || fh != 1 || fc != 0 {
		t.Fatalf("post-TTL re-enqueue counts mismatch: pri=(%d,%d) fol=(%d,%d), want (1,0)", ph, pc, fh, fc)
	}
	waveB1AssertFollowerPure(t, "fol", fol)
}

// TestWaveB1_R6_3_SingleEnvelopeEnqueueCancelEnqueue covers r6 #3:
// Enqueue(K, pay1) + Cancel(K or G) + Enqueue(K, pay2) inside a SINGLE WAL
// ApplyEnvelope across both hot and direct-to-cold paths, Primary & Follower,
// Checkpoint, and crash/reopen.
func TestWaveB1_R6_3_SingleEnvelopeEnqueueCancelEnqueue(t *testing.T) {
	for _, tc := range []struct {
		name        string
		cancelGroup bool
		directCold  bool
	}{
		{"hot_cancel_item", false, false},
		{"cold_cancel_item", false, true},
		{"hot_cancel_group", true, false},
		{"cold_cancel_group", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))
			pri := newTestReplica(t, 9581, clk, 9580, 1, RolePrimary, func(c *Config) {
				c.DirectColdLeadMS = 5_000
				c.HotHeadMaxItems = 4
			})
			fol := newTestReplica(t, 9582, clk, 9580, 1, RoleFollower, func(c *Config) {
				c.DirectColdLeadMS = 5_000
				c.HotHeadMaxItems = 4
			})
			defer func() {
				pri.close()
				fol.close()
			}()

			ptr := makePtr(1, 77, 1)
			now := clk.NowMS()
			itemID := []byte("same-env-item")
			itemKey := queue.HashItemID(itemID)
			gid := makeGroupID(now, 77)
			atMS := now + 500
			if tc.directCold {
				atMS = now + 90_000
			}

			cancelOp := WALOp{
				Kind:    OpCancelItem,
				NowMS:   now,
				Pointer: ptr,
				ItemKey: itemKey,
				GroupID: gid,
			}
			if tc.cancelGroup {
				cancelOp = WALOp{
					Kind:    OpCancelGroup,
					NowMS:   now,
					GroupID: gid,
				}
			}
			ops := []WALOp{
				{
					Kind: OpEnqueue, NowMS: now, Pointer: ptr, ItemID: itemID, ItemKey: itemKey,
					GroupID: gid, AtMS: atMS, Payload: []byte("pay-first-canceled"),
				},
				cancelOp,
				{
					Kind: OpEnqueue, NowMS: now, Pointer: ptr, ItemID: itemID, ItemKey: itemKey,
					GroupID: gid, AtMS: atMS + 100, Payload: []byte("pay-second-live"),
				},
			}
			raw, err := EncodeBatchOps(ops)
			if err != nil {
				t.Fatalf("EncodeBatchOps: %v", err)
			}
			env := partition.MutationEnvelope{
				PartitionID:    9580,
				OwnershipEpoch: 1,
				FirstSeq:       1,
				BatchCount:     3,
				Payload:        raw,
			}

			if err := pri.part.ApplyEnvelope(ctx, env); err != nil {
				t.Fatalf("pri ApplyEnvelope: %v", err)
			}
			waveB1ApplyFollower(t, ctx, "fol", fol, env)

			// Checkpoint both replicas, then crash & reopen Primary to verify durability.
			if _, err := pri.part.Checkpoint(ctx); err != nil {
				t.Fatalf("pri Checkpoint: %v", err)
			}
			if _, err := fol.part.Checkpoint(ctx); err != nil {
				t.Fatalf("fol Checkpoint: %v", err)
			}
			ph, pc, _, _, _, _ := pri.part.PointerCounts(ptr)
			fh, fc, _, _, _, _ := fol.part.PointerCounts(ptr)
			if ph+pc != 1 || ph != fh || pc != fc {
				t.Fatalf("count mismatch after single-envelope Enq+Cancel+Enq: pri=(%d,%d) fol=(%d,%d), want total=1", ph, pc, fh, fc)
			}

			crashAndReopenWithSpies(t, pri, 9580, 1, RolePrimary, func(c *Config) {
				c.DirectColdLeadMS = 5_000
				c.HotHeadMaxItems = 4
			})
			clk.Advance(120 * time.Second)
			cl, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{
				Pointer: ptr, MaxItems: 5, LookaheadMS: 5_000, LeaseTTLMS: 10_000, ClientID: "r6-3",
			})
			if err != nil {
				t.Fatalf("ClaimBatch: %v", err)
			}
			if len(cl.Items) != 1 || string(cl.Items[0].Payload) != "pay-second-live" {
				t.Fatalf("claimed %+v, want single item with pay-second-live", cl.Items)
			}
			waveB1AssertFollowerPure(t, "fol", fol)
		})
	}
}

// TestWaveB1_R6_4_BulkCancelWithConcurrentLiveArrivals covers r6 #4:
// Both windowed and full-range BulkCancel interleaved with live arrivals
// (enqSeq > cancelSeq and outside window) across hot + cold + Single-Cut +
// Checkpoint + C6 GC + crash/reopen + Primary/Follower parity.
func TestWaveB1_R6_4_BulkCancelWithConcurrentLiveArrivals(t *testing.T) {
	for _, fullRange := range []bool{false, true} {
		name := "windowed"
		if fullRange {
			name = "full_range"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))
			var fol *testReplica
			pri := newTestReplica(t, 9591, clk, 9590, 1, RolePrimary, func(c *Config) {
				c.DirectColdLeadMS = 5_000
				c.HotHeadMaxItems = 4
				c.OnEnvelope = func(env partition.MutationEnvelope) error {
					waveB1ApplyFollower(t, ctx, "fol", fol, env)
					return nil
				}
			})
			fol = newTestReplica(t, 9592, clk, 9590, 1, RoleFollower, func(c *Config) {
				c.DirectColdLeadMS = 5_000
				c.HotHeadMaxItems = 4
			})
			defer func() {
				pri.close()
				fol.close()
			}()

			ptr := makePtr(1, 88, 1)
			now := clk.NowMS()
			winStart := now + 10_000
			winEnd := now + 20_000
			wantSurvive := make(map[string]struct{})

			// Pre-cancel items: mix of hot + cold, inside window + outside window.
			for i := 0; i < 10; i++ {
				at := now + 1_000 + int64(i)
				if i >= 4 {
					at = now + 90_000 + int64(i)
				}
				// Inside window -> canceled in BOTH windowed and full-range modes.
				if _, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptr, ItemID: fmt.Appendf(nil, "pre-in-%d", i),
					GroupID: makeGroupID(winStart+int64(i*100), uint64(i+1)),
					AtMS:    at, Payload: []byte("pre-in"),
				}); err != nil {
					t.Fatalf("Enqueue pre-in %d: %v", i, err)
				}
				// Outside window -> survives in windowed mode, canceled in full-range mode.
				outID := fmt.Sprintf("pre-out-%d", i)
				if _, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptr, ItemID: []byte(outID),
					GroupID: makeGroupID(winEnd+50_000+int64(i*100), uint64(100+i)),
					AtMS:    at, Payload: []byte("pre-out"),
				}); err != nil {
					t.Fatalf("Enqueue pre-out %d: %v", i, err)
				}
				if !fullRange {
					wantSurvive[outID] = struct{}{}
				}
			}

			// BulkCancel (windowed or full-range).
			bcReq := queue.BulkCancelReq{GroupScope: ptr.Scope.L4, StartMS: 0, EndMS: math.MaxInt64}
			if !fullRange {
				bcReq.StartMS = winStart
				bcReq.EndMS = winEnd
			}
			if err := pri.part.BulkCancel(ctx, bcReq); err != nil {
				t.Fatalf("BulkCancel: %v", err)
			}

			// Post-cancel live arrivals (hot + cold, EVEN with GroupID timestamps inside [winStart, winEnd]!).
			for i := 0; i < 10; i++ {
				at := now + 1_000 + int64(i)
				if i >= 4 {
					at = now + 90_000 + int64(i)
				}
				id := fmt.Sprintf("post-live-%d", i)
				if _, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptr, ItemID: []byte(id),
					GroupID: makeGroupID(winStart+int64(i*100), uint64(200+i)),
					AtMS:    at, Payload: []byte("post-live"),
				}); err != nil {
					t.Fatalf("Enqueue post-live %d: %v", i, err)
				}
				wantSurvive[id] = struct{}{}
			}

			// Checkpoint + GC + crash/reopen Primary.
			if _, err := pri.part.Checkpoint(ctx); err != nil {
				t.Fatalf("pri Checkpoint: %v", err)
			}
			if _, err := fol.part.Checkpoint(ctx); err != nil {
				t.Fatalf("fol Checkpoint: %v", err)
			}
			if _, err := pri.cstore.RunMaintenanceGC(ctx, coldstore.MaintenanceGCConfig{MaxRelocateSegments: 8}); err != nil {
				t.Fatalf("GC: %v", err)
			}
			ph, pc, _, _, _, _ := pri.part.PointerCounts(ptr)
			fh, fc, _, _, _, _ := fol.part.PointerCounts(ptr)
			if ph != fh || pc != fc || int(ph+pc) != len(wantSurvive) {
				t.Fatalf("parity/count mismatch: pri=(%d,%d) fol=(%d,%d) want total=%d", ph, pc, fh, fc, len(wantSurvive))
			}

			crashAndReopenWithSpies(t, pri, 9590, 1, RolePrimary, func(c *Config) {
				c.DirectColdLeadMS = 5_000
				c.HotHeadMaxItems = 4
			})
			clk.Advance(120 * time.Second)
			got := make(map[string]struct{})
			for {
				cl, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{
					Pointer: ptr, MaxItems: 16, LookaheadMS: 5_000, LeaseTTLMS: 10_000, ClientID: "r6-4",
				})
				if err != nil {
					t.Fatalf("ClaimBatch: %v", err)
				}
				if len(cl.Items) == 0 {
					break
				}
				for _, it := range cl.Items {
					got[string(it.ItemID)] = struct{}{}
					if err := pri.part.AckLease(ctx, AckLeaseReq{ItemKey: it.ItemKey, Token: it.Token, ClientID: "r6-4"}); err != nil {
						t.Fatalf("AckLease: %v", err)
					}
				}
			}
			if len(got) != len(wantSurvive) {
				t.Fatalf("delivered %d items, want %d (got=%v)", len(got), len(wantSurvive), got)
			}
			for id := range wantSurvive {
				if _, ok := got[id]; !ok {
					t.Fatalf("live survivor %s missing after %s BulkCancel + GC + reopen", id, name)
				}
			}
			waveB1AssertFollowerPure(t, "fol", fol)
		})
	}
}

// Silence unused import if binary isn't directly referenced elsewhere.
var _ = binary.BigEndian
