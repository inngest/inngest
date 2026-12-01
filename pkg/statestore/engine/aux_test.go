package engine

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
	"unsafe"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/consts"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/oklog/ulid/v2"
)

// Compile-time layout and cache-line alignment assertions.
var (
	_ [64]byte = [unsafe.Sizeof(idemEntry{})]byte{}
	_ [64]byte = [unsafe.Sizeof(claimEntry{})]byte{}
	_ [0]byte  = [unsafe.Sizeof(idemStripe{}) % 64]byte{}
	_ [0]byte  = [unsafe.Sizeof(claimStripe{}) % 64]byte{}
)

func TestAuxLayoutAndAlignment(t *testing.T) {
	if got := unsafe.Sizeof(idemEntry{}); got != 64 {
		t.Fatalf("unsafe.Sizeof(idemEntry{}) = %d, want 64", got)
	}
	if got := unsafe.Sizeof(claimEntry{}); got != 64 {
		t.Fatalf("unsafe.Sizeof(claimEntry{}) = %d, want 64", got)
	}
	if got := unsafe.Sizeof(idemStripe{}); got%64 != 0 {
		t.Fatalf("unsafe.Sizeof(idemStripe{}) = %d, want multiple of 64", got)
	}
	if got := unsafe.Sizeof(claimStripe{}); got%64 != 0 {
		t.Fatalf("unsafe.Sizeof(claimStripe{}) = %d, want multiple of 64", got)
	}
}

func TestIdemStoreFIFOExpiryAndBoundedO1Sweep(t *testing.T) {
	store := newIdemStore()
	defer func() { _ = store.Close() }()

	rng := sim.NewRand(700)
	acct := rng.NewUUID()
	ttlMS := consts.FunctionIdempotencyPeriod.Milliseconds()

	// Insert 60 entries directly into stripe 0 so we can observe exact O(1)
	// bounded popping (at most auxMaxSweepPop = 8 per op).
	st := &store.stripes[0]
	st.mu.Lock()
	const total = 60
	const baseMS int64 = 1_700_000_000_000
	keys := make([]idemKey, total)
	for i := 0; i < total; i++ {
		k := explicitIdemKey(acct, fmt.Sprintf("k-%03d", i))
		keys[i] = k
		// First 30 expire at baseMS + ttlMS + i*1000; last 30 expire 2 hours later.
		ts := baseMS + int64(i)*1000
		if i >= 30 {
			ts += 2 * 3600 * 1000
		}
		st.putLocked(k, rng.NewULID(uint64(ts)), false, ts)
	}
	if st.liveCount.Load() != total {
		st.mu.Unlock()
		t.Fatalf("st.liveCount = %d, want %d", st.liveCount.Load(), total)
	}

	// Advance past TTL for the first 30 entries (baseMS + ttlMS + 60_000).
	nowMS := baseMS + ttlMS + 60_000
	popped := st.sweepExpiredLocked(nowMS, auxMaxSweepPop)
	if popped != auxMaxSweepPop {
		st.mu.Unlock()
		t.Fatalf("single O(1) sweep popped %d, want %d", popped, auxMaxSweepPop)
	}
	if st.liveCount.Load() != total-auxMaxSweepPop {
		st.mu.Unlock()
		t.Fatalf("st.liveCount after 1 sweep = %d, want %d", st.liveCount.Load(), total-auxMaxSweepPop)
	}

	// Repeat bounded sweeps until all 30 expired entries are drained; the 30
	// live entries must remain untouched and head/tail invariants must hold.
	totalPopped := popped
	for i := 0; i < 10; i++ {
		n := st.sweepExpiredLocked(nowMS, auxMaxSweepPop)
		totalPopped += n
		if n == 0 {
			break
		}
	}
	if totalPopped != 30 {
		st.mu.Unlock()
		t.Fatalf("total popped = %d, want 30", totalPopped)
	}
	if st.liveCount.Load() != 30 {
		st.mu.Unlock()
		t.Fatalf("remaining entries = %d, want 30", st.liveCount.Load())
	}
	// Verify remaining FIFO list matches exact count (30) and monotonic expiresAtMS.
	listCount := 0
	var prevExp int64
	for cur := st.fifoHead; cur != NilSlot; {
		ent := &st.slots[cur]
		if !ent.occupied {
			st.mu.Unlock()
			t.Fatalf("FIFO list contains unoccupied slot %d", cur)
		}
		if ent.expiresAtMS < prevExp {
			st.mu.Unlock()
			t.Fatalf("FIFO list not ordered by expiry: %d < %d", ent.expiresAtMS, prevExp)
		}
		prevExp = ent.expiresAtMS
		listCount++
		if ent.fifoNext == 0 {
			break
		}
		cur = ent.fifoNext - 1
	}
	if listCount != 30 {
		st.mu.Unlock()
		t.Fatalf("FIFO list len = %d, want 30", listCount)
	}
	st.mu.Unlock()
}

func TestIdemStoreEmptyKeyNamespaceAndAtomicTombstone(t *testing.T) {
	store := newIdemStore()
	defer func() { _ = store.Close() }()

	rng := sim.NewRand(701)
	acct := rng.NewUUID()
	fn1 := rng.NewUUID()
	fn2 := rng.NewUUID()
	runID := rng.NewULID(1_700_000_000_000)
	otherRunID := rng.NewULID(1_700_000_001_000)
	nowMS := int64(1_700_000_000_000)
	ttlMS := consts.FunctionIdempotencyPeriod.Milliseconds()

	// Insert empty-key entry for (acct, fn1, runID).
	stEmpty, ek := store.lockEmptyStripe(acct, fn1, runID)
	stEmpty.putLocked(ek, runID, false, nowMS)
	stEmpty.mu.Unlock()

	// lookup with explicit "" MUST always return nil.
	if got := store.lookup(acct, "", nowMS); got != nil {
		t.Fatalf("lookup with empty key returned %+v, want nil", got)
	}

	// Explicit key equal to runID.String() MUST NOT collide with empty-key namespace!
	stExp, ik := store.lockStripe(acct, runID.String())
	stExp.putLocked(ik, otherRunID, false, nowMS)
	stExp.mu.Unlock()

	if got := store.lookup(acct, runID.String(), nowMS); got == nil || got.RunID != otherRunID || got.IsTombstone {
		t.Fatalf("explicit key = runID.String() lookup = %+v, want live otherRunID", got)
	}

	// Tombstoning the empty-key entry via atomic lock helper preserves original
	// 24h expiry and does NOT affect the explicit key or a different FunctionID.
	stEmpty, ek = store.lockEmptyStripe(acct, fn1, runID)
	if store.tombstoneEmptyLocked(stEmpty, acct, fn1, otherRunID, nowMS+5000) {
		stEmpty.mu.Unlock()
		t.Fatalf("tombstoneEmptyLocked should reject mismatched runID")
	}
	if !store.tombstoneEmptyLocked(stEmpty, acct, fn1, runID, nowMS+5000) {
		stEmpty.mu.Unlock()
		t.Fatalf("tombstoneEmptyLocked should succeed for matching runID")
	}
	ent := stEmpty.getActiveLocked(ek, nowMS+ttlMS-1)
	if ent == nil || !ent.isTombstone || ent.expiresAtMS != nowMS+ttlMS {
		stEmpty.mu.Unlock()
		t.Fatalf("empty-key tombstone entry = %+v, want isTombstone=true expiresAtMS=%d", ent, nowMS+ttlMS)
	}
	// After original 24h expires (even though tombstoned at nowMS+5000), it expires!
	if ent := stEmpty.getActiveLocked(ek, nowMS+ttlMS); ent != nil {
		stEmpty.mu.Unlock()
		t.Fatalf("empty-key tombstone should expire at original 24h boundary, got %+v", ent)
	}
	stEmpty.mu.Unlock()

	// Different function with same (acct, runID) in empty-key namespace is unaffected.
	stFn2, ek2 := store.lockEmptyStripe(acct, fn2, runID)
	if ent := stFn2.getActiveLocked(ek2, nowMS+1000); ent != nil {
		stFn2.mu.Unlock()
		t.Fatalf("different fnID collided in empty-key namespace: %+v", ent)
	}
	stFn2.mu.Unlock()

	// Explicit key entry is still live and untouched, and atomic explicit tombstone works.
	if got := store.lookup(acct, runID.String(), nowMS+5000); got == nil || got.IsTombstone {
		t.Fatalf("explicit key should remain live after empty-key tombstone: %+v", got)
	}
	stExp, _ = store.lockStripe(acct, runID.String())
	if !store.tombstoneLocked(stExp, acct, runID.String(), otherRunID, nowMS+6000) {
		stExp.mu.Unlock()
		t.Fatalf("tombstoneLocked explicit key failed")
	}
	stExp.mu.Unlock()
	if got := store.lookup(acct, runID.String(), nowMS+6000); got == nil || !got.IsTombstone || got.RunID != otherRunID {
		t.Fatalf("explicit key after atomic tombstone = %+v, want tombstoned otherRunID", got)
	}
}

func TestClaimStoreKeyScopingParityAndFIFOExpiry(t *testing.T) {
	cs := newClaimStore()
	defer func() { _ = cs.Close() }()

	rng := sim.NewRand(702)
	ctx := context.Background()

	acct1 := rng.NewUUID()
	acct2 := rng.NewUUID()
	fn1 := rng.NewUUID()
	fn2 := rng.NewUUID()
	run1 := rng.NewULID(1_700_000_000_000)
	run2 := rng.NewULID(1_700_000_001_000)
	nowMS := int64(1_700_000_000_000)
	ttlMS := consts.FunctionIdempotencyPeriod.Milliseconds()

	makeMD := func(acct, fn uuid.UUID, run ulid.ULID, idem string) statev2.Metadata {
		return statev2.Metadata{
			ID: statev2.ID{
				RunID:      run,
				FunctionID: fn,
				Tenant:     statev2.Tenant{AccountID: acct},
			},
			Config: statev2.Config{Idempotency: idem},
		}
	}

	// 1. Explicit key scoping: (AccountID, key) WITHOUT FunctionID (Redis parity).
	// Two different functions in the SAME AccountID with the SAME explicit key MUST collide.
	c1 := cs.claim(makeMD(acct1, fn1, run1, "shared-key"), nowMS)
	if !c1.Claimed() {
		t.Fatalf("expected initial explicit claim to acquire")
	}
	c2 := cs.claim(makeMD(acct1, fn2, run2, "shared-key"), nowMS+10)
	if c2.Claimed() {
		t.Fatalf("same AccountID + same explicit Idempotency across different FunctionIDs MUST collide")
	}
	// Different AccountID with same explicit key MUST NOT collide.
	cOtherAcct := cs.claim(makeMD(acct2, fn1, run1, "shared-key"), nowMS+10)
	if !cOtherAcct.Claimed() {
		t.Fatalf("different AccountID with same explicit key should acquire")
	}
	_ = cOtherAcct.Release(ctx)
	_ = c1.Release(ctx)

	// After release, fn2 can acquire.
	c2Retry := cs.claim(makeMD(acct1, fn2, run2, "shared-key"), nowMS+20)
	if !c2Retry.Claimed() {
		t.Fatalf("claim after release should acquire")
	}
	_ = c2Retry.Release(ctx)

	// 2. Empty key scoping: (AccountID, hasExplicit=false, FunctionID, RunID).
	// Same AccountID + same RunID + DIFFERENT FunctionID MUST NOT collide.
	ce1 := cs.claim(makeMD(acct1, fn1, run1, ""), nowMS)
	if !ce1.Claimed() {
		t.Fatalf("expected empty-key claim for fn1 to acquire")
	}
	ce2 := cs.claim(makeMD(acct1, fn2, run1, ""), nowMS)
	if !ce2.Claimed() {
		t.Fatalf("empty-key claims for different FunctionIDs with same RunID must not collide")
	}
	// Explicit Config.Idempotency == run1.String() MUST NOT collide with empty-key claim for run1!
	ceExplicitSameStr := cs.claim(makeMD(acct1, fn1, run1, run1.String()), nowMS)
	if !ceExplicitSameStr.Claimed() {
		t.Fatalf("explicit Idempotency == RunID.String() must not collide with empty-key claim")
	}
	_ = ce1.Release(ctx)
	_ = ce2.Release(ctx)
	_ = ceExplicitSameStr.Release(ctx)

	// 3. Token-fenced Release: late release of expired claim must NOT clobber newer claim.
	oldClaim := cs.claim(makeMD(acct1, fn1, run1, "fenced-k"), nowMS)
	if !oldClaim.Claimed() {
		t.Fatalf("expected oldClaim to acquire")
	}
	newClaim := cs.claim(makeMD(acct1, fn1, run1, "fenced-k"), nowMS+ttlMS)
	if !newClaim.Claimed() {
		t.Fatalf("expected newClaim after 24h TTL expiry to acquire")
	}
	// Late release of oldClaim must be a no-op.
	_ = oldClaim.Release(ctx)
	competing := cs.claim(makeMD(acct1, fn1, run1, "fenced-k"), nowMS+ttlMS+100)
	if competing.Claimed() {
		t.Fatalf("late Release of expired claim wrongly clobbered active newClaim")
	}
	_ = newClaim.Release(ctx)

	// 4. O(1) FIFO expiry sweep in claimStore.
	st := &cs.stripes[0]
	st.mu.Lock()
	for i := 0; i < 40; i++ {
		ck := explicitClaimKey(acct1, fmt.Sprintf("fifo-claim-%02d", i))
		st.putLocked(ck, cs.nextToken.Add(1), nowMS+ttlMS+int64(i)*1000, nowMS)
	}
	popped := st.sweepExpiredLocked(nowMS+ttlMS+100_000, auxMaxSweepPop)
	if popped != auxMaxSweepPop {
		st.mu.Unlock()
		t.Fatalf("claimStore single O(1) sweep popped %d, want %d", popped, auxMaxSweepPop)
	}
	st.mu.Unlock()
}

func TestAuxDigestDomainSeparation(t *testing.T) {
	rng := sim.NewRand(704)
	acct := rng.NewUUID()
	fn := rng.NewUUID()
	runID := rng.NewULID(1_700_000_000_000)

	// Craft an explicit key whose raw bytes equal fnID || runID, and one equal to runID.String().
	rawOverlap := string(append(append([]byte(nil), fn[:]...), runID[:]...))
	dIdemExpRaw := digestExplicitKey(auxDomainIdemExplicit, acct, rawOverlap)
	dIdemExpStr := digestExplicitKey(auxDomainIdemExplicit, acct, runID.String())
	dIdemImp := digestImplicitKey(auxDomainIdemImplicit, acct, fn, runID)
	dClaimExpRaw := digestExplicitKey(auxDomainClaimExplicit, acct, rawOverlap)
	dClaimExpStr := digestExplicitKey(auxDomainClaimExplicit, acct, runID.String())
	dClaimImp := digestImplicitKey(auxDomainClaimImplicit, acct, fn, runID)
	dDeletedRun := digestDeletedRunKey(domainDeletedRun, runID)

	digests := map[[16]byte]string{
		dIdemExpRaw:  "idem-explicit-raw",
		dIdemExpStr:  "idem-explicit-runstr",
		dIdemImp:     "idem-implicit",
		dClaimExpRaw: "claim-explicit-raw",
		dClaimExpStr: "claim-explicit-runstr",
		dClaimImp:    "claim-implicit",
		dDeletedRun:  "deleted-run",
	}
	if len(digests) != 7 {
		t.Fatalf("expected 7 distinct domain-separated digests, got %d", len(digests))
	}

	// Verify >256B key fallback path produces distinct, deterministic digests.
	longKeyA := strings.Repeat("a", 512) + "-1"
	longKeyB := strings.Repeat("a", 512) + "-2"
	dLongA1 := explicitIdemKey(acct, longKeyA)
	dLongA2 := explicitIdemKey(acct, longKeyA)
	dLongB := explicitIdemKey(acct, longKeyB)
	if dLongA1 != dLongA2 {
		t.Fatalf("long key digest not deterministic")
	}
	if dLongA1 == dLongB {
		t.Fatalf("distinct long keys produced identical digests")
	}

	// Verify zero Go heap allocations for typical (<= 256B) explicit, implicit, & deleted-run digests.
	if allocs := testing.AllocsPerRun(100, func() {
		_ = explicitIdemKey(acct, "typical-idempotency-key-12345")
		_ = implicitIdemKey(acct, fn, runID)
		_ = deletedRunIdemKey(runID)
		_ = explicitClaimKey(acct, "typical-claim-key-12345")
		_ = implicitClaimKey(acct, fn, runID)
	}); allocs != 0 {
		t.Fatalf("digest functions allocated %.1f times per run, want 0", allocs)
	}
}

func TestAuxRefusesWhenFullNeverEvictsUnexpired(t *testing.T) {
	rng := sim.NewRand(705)
	acct := rng.NewUUID()
	fn := rng.NewUUID()
	ttlMS := consts.FunctionIdempotencyPeriod.Milliseconds()
	const baseMS int64 = 1_700_000_000_000

	// 1. idemStore MUST fail closed (ErrIdemFull) and NEVER evict unexpired entries.
	// Size > auxMaxSweepPop (8) per stripe so expiry reclamation also proves
	// uncapped sweepAllExpiredLocked reclaims every expired slot cleanly.
	idem, err := newIdemStoreWithCap(numAuxStripes * 12)
	if err != nil {
		t.Fatalf("newIdemStoreWithCap: %v", err)
	}
	defer func() { _ = idem.Close() }()

	st := &idem.stripes[0]
	st.mu.Lock()
	capSlots := len(st.slots)
	if capSlots <= auxMaxSweepPop {
		st.mu.Unlock()
		t.Fatalf("stripe capacity = %d, want > %d", capSlots, auxMaxSweepPop)
	}

	keys := make([]idemKey, capSlots+4)
	runs := make([]ulid.ULID, capSlots)
	for i := range keys {
		keys[i] = explicitIdemKey(acct, fmt.Sprintf("failclosed-idem-%d", i))
	}

	// Fill stripe 0 to 100% of capacity with unexpired entries.
	for i := 0; i < capSlots; i++ {
		runs[i] = rng.NewULID(uint64(baseMS + int64(i)))
		ent, err := st.tryPutLocked(keys[i], runs[i], false, baseMS+int64(i)*10)
		if err != nil || ent == nil {
			st.mu.Unlock()
			t.Fatalf("tryPutLocked %d failed: ent=%v err=%v", i, ent, err)
		}
	}
	stats := idem.Stats()
	if st.liveCount.Load() != uint32(capSlots) || stats.LiveEntries != int64(capSlots) || stats.RejectedFull != 0 || stats.Capacity != int64(idem.Capacity()) {
		st.mu.Unlock()
		t.Fatalf("after fill: count=%d stats=%+v, want count=%d LiveEntries=%d RejectedFull=0", st.liveCount.Load(), stats, capSlots, capSlots)
	}

	// Updating an existing key in a 100% full stripe must reuse its slot in place with 0 rejections.
	updatedRun0 := rng.NewULID(uint64(baseMS + 999))
	if ent, err := st.tryPutLocked(keys[0], updatedRun0, true, baseMS+500); err != nil || ent == nil {
		st.mu.Unlock()
		t.Fatalf("updating existing key in full stripe failed: ent=%v err=%v", ent, err)
	}
	runs[0] = updatedRun0
	if idem.Stats().RejectedFull != 0 || st.liveCount.Load() != uint32(capSlots) || idem.Stats().LiveEntries != int64(capSlots) {
		st.mu.Unlock()
		t.Fatalf("updating existing key caused rejection or count drift: count=%d stats=%+v", st.liveCount.Load(), idem.Stats())
	}

	// Attempt to insert 3 additional new keys -> MUST fail closed with ErrIdemFull.
	for i := capSlots; i < capSlots+3; i++ {
		ent, err := st.tryPutLocked(keys[i], rng.NewULID(uint64(baseMS+1000+int64(i))), false, baseMS+1000+int64(i)*10)
		if !errors.Is(err, ErrIdemFull) || ent != nil {
			st.mu.Unlock()
			t.Fatalf("tryPutLocked overflow %d = (%v, %v), want (nil, ErrIdemFull)", i, ent, err)
		}
	}
	// Backwards-compatible putLocked must also fail closed (return nil) and increment RejectedFull.
	if ent := st.putLocked(keys[capSlots+3], rng.NewULID(uint64(baseMS+2000)), false, baseMS+2000); ent != nil {
		st.mu.Unlock()
		t.Fatalf("putLocked on full stripe = %+v, want nil", ent)
	}
	if stats := idem.Stats(); stats.RejectedFull != 4 || idem.RejectedFull() != 4 || stats.LiveEntries != int64(capSlots) || st.liveCount.Load() != uint32(capSlots) {
		st.mu.Unlock()
		t.Fatalf("after 4 rejected inserts: count=%d stats=%+v, want count=%d RejectedFull=4", st.liveCount.Load(), stats, capSlots)
	}

	// Verify 100% of previously inserted unexpired keys are STILL present and active!
	for i := 0; i < capSlots; i++ {
		got := st.getActiveLocked(keys[i], baseMS+2500)
		if got == nil || got.runID != runs[i] {
			st.mu.Unlock()
			t.Fatalf("unexpired keys[%d] was evicted or corrupted: got=%+v want runID=%s", i, got, runs[i])
		}
		if i == 0 && !got.isTombstone {
			st.mu.Unlock()
			t.Fatalf("refreshed keys[0] lost isTombstone flag: %+v", got)
		}
	}
	// Rejected overflow keys MUST NOT have been inserted.
	for i := capSlots; i < capSlots+4; i++ {
		if got := st.getActiveLocked(keys[i], baseMS+2500); got != nil {
			st.mu.Unlock()
			t.Fatalf("rejected overflow keys[%d] unexpectedly present: %+v", i, got)
		}
	}

	// Advance nowMS by 24h + 1s past the newest entry (baseMS+500): subsequent inserts
	// MUST reclaim ALL expired slots cleanly (including > auxMaxSweepPop) and succeed.
	afterTTL := baseMS + 500 + ttlMS + 1000
	for i := 0; i < capSlots; i++ {
		freshKey := explicitIdemKey(acct, fmt.Sprintf("post-ttl-idem-%d", i))
		freshRun := rng.NewULID(uint64(afterTTL + int64(i)))
		ent, err := st.tryPutLocked(freshKey, freshRun, false, afterTTL+int64(i))
		if err != nil || ent == nil {
			st.mu.Unlock()
			t.Fatalf("post-TTL tryPutLocked %d failed: ent=%v err=%v", i, ent, err)
		}
	}
	if stats := idem.Stats(); stats.RejectedFull != 4 || stats.LiveEntries != int64(capSlots) || st.liveCount.Load() != uint32(capSlots) {
		st.mu.Unlock()
		t.Fatalf("after post-TTL refill: count=%d stats=%+v, want count=%d RejectedFull=4", st.liveCount.Load(), stats, capSlots)
	}
	st.mu.Unlock()

	// 2. claimStore MUST fail closed (ErrClaimFull) and NEVER evict unexpired claims.
	cs, err := newClaimStoreWithCap(numAuxStripes * 12)
	if err != nil {
		t.Fatalf("newClaimStoreWithCap: %v", err)
	}
	defer func() { _ = cs.Close() }()

	cCap := len(cs.stripes[0].slots)
	if cCap <= auxMaxSweepPop {
		t.Fatalf("claim stripe capacity = %d, want > %d", cCap, auxMaxSweepPop)
	}

	// Find cCap*2 + 4 explicit keys that all route to stripe 0 so we test
	// claimStore.tryClaim / claimStore.claim end-to-end under full stripe pressure.
	stripe0Keys := make([]string, 0, cCap*2+4)
	for i := 0; len(stripe0Keys) < cCap*2+4; i++ {
		k := fmt.Sprintf("failclosed-claim-%d", i)
		if auxStripeIndex(explicitClaimKey(acct, k)) == 0 {
			stripe0Keys = append(stripe0Keys, k)
		}
	}
	makeMD := func(idx int, ts int64) statev2.Metadata {
		return statev2.Metadata{
			ID: statev2.ID{
				RunID:      rng.NewULID(uint64(ts)),
				FunctionID: fn,
				Tenant:     statev2.Tenant{AccountID: acct},
			},
			Config: statev2.Config{Idempotency: stripe0Keys[idx]},
		}
	}

	// Fill stripe 0 to 100% of capacity with unexpired claims (not released).
	for i := 0; i < cCap; i++ {
		now := baseMS + int64(i)*10
		c, err := cs.tryClaim(makeMD(i, now), now)
		if err != nil || !c.Claimed() {
			t.Fatalf("tryClaim %d failed: claimed=%v err=%v", i, c.Claimed(), err)
		}
	}
	if stats := cs.Stats(); stats.LiveEntries != int64(cCap) || stats.RejectedFull != 0 || stats.Capacity != int64(cs.Capacity()) {
		t.Fatalf("claimStore after fill: stats=%+v, want LiveEntries=%d RejectedFull=0", stats, cCap)
	}

	// Attempt to claim 3 additional keys in full stripe 0 -> MUST fail closed with ErrClaimFull.
	for i := cCap; i < cCap+3; i++ {
		now := baseMS + 1000 + int64(i)*10
		c, err := cs.tryClaim(makeMD(i, now), now)
		if !errors.Is(err, ErrClaimFull) || c.Claimed() {
			t.Fatalf("tryClaim overflow %d = (claimed=%v, err=%v), want (false, ErrClaimFull)", i, c.Claimed(), err)
		}
	}
	// Backwards-compatible claim() wrapper must also fail closed without evicting.
	if c := cs.claim(makeMD(cCap+3, baseMS+2000), baseMS+2000); c.Claimed() {
		t.Fatalf("claim() on full stripe acquired unexpectedly")
	}
	if stats := cs.Stats(); stats.RejectedFull != 4 || cs.RejectedFull() != 4 || stats.LiveEntries != int64(cCap) {
		t.Fatalf("claimStore after 4 rejections: stats=%+v, want LiveEntries=%d RejectedFull=4", stats, cCap)
	}

	// Verify 100% of previously acquired unexpired claims are STILL active!
	// Re-claiming each must return (Claimed()==false, err==nil) — NOT ErrClaimFull and NOT re-acquired.
	for i := 0; i < cCap; i++ {
		c, err := cs.tryClaim(makeMD(i, baseMS+2500), baseMS+2500)
		if err != nil || c.Claimed() {
			t.Fatalf("unexpired claim %d was evicted or errored: claimed=%v err=%v", i, c.Claimed(), err)
		}
	}
	if cs.Stats().RejectedFull != 4 {
		t.Fatalf("checking existing claims incremented RejectedFull to %d, want 4", cs.Stats().RejectedFull)
	}

	// Advance nowMS by 24h + 1s past the newest claim: new claims MUST reclaim
	// ALL expired slots cleanly and succeed without incrementing RejectedFull.
	claimAfterTTL := baseMS + int64(cCap)*10 + ttlMS + 1000
	for i := 0; i < cCap; i++ {
		idx := cCap + 4 + i
		now := claimAfterTTL + int64(i)
		c, err := cs.tryClaim(makeMD(idx, now), now)
		if err != nil || !c.Claimed() {
			t.Fatalf("post-TTL tryClaim %d failed: claimed=%v err=%v", i, c.Claimed(), err)
		}
	}
	if stats := cs.Stats(); stats.RejectedFull != 4 || stats.LiveEntries != int64(cCap) {
		t.Fatalf("claimStore after post-TTL refill: stats=%+v, want LiveEntries=%d RejectedFull=4", stats, cCap)
	}

	// Also verify direct stripe tryPutLocked triggers uncapped sweepAllExpiredLocked
	// on a full stripe where all cCap (> auxMaxSweepPop) entries have expired.
	cst := &cs.stripes[0]
	cst.mu.Lock()
	directAfterTTL := claimAfterTTL + int64(cCap) + ttlMS + 1000
	freshCK := explicitClaimKey(acct, "direct-uncapped-reclaim")
	if ent, err := cst.tryPutLocked(freshCK, cs.nextToken.Add(1), directAfterTTL+ttlMS, directAfterTTL); err != nil || ent == nil {
		cst.mu.Unlock()
		t.Fatalf("direct post-TTL tryPutLocked failed: ent=%v err=%v", ent, err)
	}
	if cst.liveCount.Load() != 1 || cs.Stats().LiveEntries != 1 || cs.Stats().RejectedFull != 4 {
		cst.mu.Unlock()
		t.Fatalf("after uncapped claim reclaim: count=%d stats=%+v, want count=1 LiveEntries=1 RejectedFull=4", cst.liveCount.Load(), cs.Stats())
	}
	cst.mu.Unlock()
}

func TestIdemStoreDeletedRunMarkerAndEnsureTombstone(t *testing.T) {
	rng := sim.NewRand(709)
	acct := rng.NewUUID()
	fn := rng.NewUUID()
	ttlMS := consts.FunctionIdempotencyPeriod.Milliseconds()
	const baseMS int64 = 1_700_000_000_000

	store, err := newIdemStoreWithCap(64 * 4)
	if err != nil {
		t.Fatalf("newIdemStoreWithCap: %v", err)
	}
	defer func() { _ = store.Close() }()

	// 1. recordDeletedRun & isRunDeleted lifecycle, domain separation, idempotency, and 24h expiry.
	deletedRun := rng.NewULID(uint64(baseMS))
	otherRun := rng.NewULID(uint64(baseMS + 1000))

	if store.isRunDeleted(deletedRun, baseMS) {
		t.Fatalf("isRunDeleted returned true before recordDeletedRun")
	}
	if err := store.recordDeletedRun(deletedRun, baseMS); err != nil {
		t.Fatalf("recordDeletedRun failed: %v", err)
	}
	if !store.isRunDeleted(deletedRun, baseMS) {
		t.Fatalf("isRunDeleted returned false immediately after recordDeletedRun")
	}
	if store.isRunDeleted(otherRun, baseMS) {
		t.Fatalf("isRunDeleted returned true for unrelated runID")
	}
	// Domain 0x05 must not collide with explicit lookup(runID.String()) or implicit empty-key namespace.
	if got := store.lookup(acct, deletedRun.String(), baseMS); got != nil {
		t.Fatalf("deleted-run marker collided with explicit lookup: %+v", got)
	}
	stImp, impKey := store.lockEmptyStripe(acct, fn, deletedRun)
	if got := stImp.getActiveLocked(impKey, baseMS); got != nil {
		stImp.mu.Unlock()
		t.Fatalf("deleted-run marker collided with implicit empty-key namespace: %+v", got)
	}
	stImp.mu.Unlock()

	// Calling recordDeletedRun again while unexpired is idempotent and preserves original 24h expiry.
	if err := store.recordDeletedRun(deletedRun, baseMS+60_000); err != nil {
		t.Fatalf("second recordDeletedRun failed: %v", err)
	}
	if !store.isRunDeleted(deletedRun, baseMS+ttlMS-1) {
		t.Fatalf("isRunDeleted returned false just before 24h boundary")
	}
	if store.isRunDeleted(deletedRun, baseMS+ttlMS) {
		t.Fatalf("isRunDeleted returned true at original 24h expiry boundary")
	}
	if store.Stats().LiveEntries != 0 {
		t.Fatalf("expired deleted-run marker was not freed: LiveEntries=%d", store.Stats().LiveEntries)
	}

	// 2. ensureTombstoneKeyLocked: existing live key matching runID vs different runID vs migrated (missing) run.
	liveRun := rng.NewULID(uint64(baseMS + 2000))
	migratedRun := rng.NewULID(uint64(baseMS + 3000))
	foreignRun := rng.NewULID(uint64(baseMS + 4000))

	// Case A: Existing live entry matching runID -> marks isTombstone=true in place, preserving original expiresAtMS.
	stLive, liveIK := store.lockStripe(acct, "live-key")
	if _, err := stLive.tryPutLocked(liveIK, liveRun, false, baseMS); err != nil {
		stLive.mu.Unlock()
		t.Fatalf("tryPutLocked live-key: %v", err)
	}
	if err := store.ensureTombstoneKeyLocked(stLive, liveIK, liveRun, baseMS+10_000); err != nil {
		stLive.mu.Unlock()
		t.Fatalf("ensureTombstoneKeyLocked existing live key: %v", err)
	}
	ent := stLive.getActiveLocked(liveIK, baseMS+ttlMS-1)
	if ent == nil || !ent.isTombstone || ent.runID != liveRun || ent.expiresAtMS != baseMS+ttlMS {
		stLive.mu.Unlock()
		t.Fatalf("after ensureTombstoneKeyLocked(live): ent=%+v, want isTombstone=true expiresAtMS=%d", ent, baseMS+ttlMS)
	}
	stLive.mu.Unlock()

	// Case B: Missing key (e.g., migrated run never created via Create on this node) -> inserts 24h tombstone!
	stMig, migIK := store.lockStripe(acct, "migrated-key")
	if err := store.ensureTombstoneKeyLocked(stMig, migIK, migratedRun, baseMS+5000); err != nil {
		stMig.mu.Unlock()
		t.Fatalf("ensureTombstoneKeyLocked migrated key: %v", err)
	}
	ent = stMig.getActiveLocked(migIK, baseMS+5000+ttlMS-1)
	if ent == nil || !ent.isTombstone || ent.runID != migratedRun || ent.expiresAtMS != baseMS+5000+ttlMS {
		stMig.mu.Unlock()
		t.Fatalf("after ensureTombstoneKeyLocked(migrated): ent=%+v, want isTombstone=true runID=%s expiresAtMS=%d",
			ent, migratedRun, baseMS+5000+ttlMS)
	}
	stMig.mu.Unlock()

	// Case C: Existing unexpired key owned by a different runID -> must NOT clobber the owner's entry.
	stOther, otherIK := store.lockStripe(acct, "owned-by-other")
	if _, err := stOther.tryPutLocked(otherIK, foreignRun, false, baseMS); err != nil {
		stOther.mu.Unlock()
		t.Fatalf("tryPutLocked owned-by-other: %v", err)
	}
	if err := store.ensureTombstoneKeyLocked(stOther, otherIK, migratedRun, baseMS+1000); err != nil {
		stOther.mu.Unlock()
		t.Fatalf("ensureTombstoneKeyLocked mismatched runID returned err: %v", err)
	}
	ent = stOther.getActiveLocked(otherIK, baseMS+1000)
	if ent == nil || ent.isTombstone || ent.runID != foreignRun {
		stOther.mu.Unlock()
		t.Fatalf("mismatched ensureTombstoneKeyLocked clobbered other run's entry: %+v", ent)
	}
	stOther.mu.Unlock()

	// 3. Full stripe fail-closed behavior for ensureTombstoneKeyLocked & recordDeletedRun.
	small, err := newIdemStoreWithCap(64 * 4)
	if err != nil {
		t.Fatalf("newIdemStoreWithCap small: %v", err)
	}
	defer func() { _ = small.Close() }()

	// Find a runID whose deletedRunIdemKey maps to stripe 0.
	var stripe0Run ulid.ULID
	for i := 0; ; i++ {
		cand := rng.NewULID(uint64(baseMS + 50_000 + int64(i)))
		if auxStripeIndex(deletedRunIdemKey(cand)) == 0 {
			stripe0Run = cand
			break
		}
	}

	st0 := &small.stripes[0]
	st0.mu.Lock()
	cap0 := len(st0.slots)
	filledKeys := make([]idemKey, cap0)
	filledRuns := make([]ulid.ULID, cap0)
	for i := 0; i < cap0; i++ {
		filledKeys[i] = explicitIdemKey(acct, fmt.Sprintf("full-s0-%d", i))
		filledRuns[i] = rng.NewULID(uint64(baseMS + int64(i)))
		if _, err := st0.tryPutLocked(filledKeys[i], filledRuns[i], false, baseMS+int64(i)); err != nil {
			st0.mu.Unlock()
			t.Fatalf("fill stripe 0 slot %d: %v", i, err)
		}
	}

	// Updating an existing live entry in a 100% full stripe via ensureTombstoneKeyLocked MUST succeed in place!
	if err := small.ensureTombstoneKeyLocked(st0, filledKeys[0], filledRuns[0], baseMS+500); err != nil {
		st0.mu.Unlock()
		t.Fatalf("ensureTombstoneKeyLocked existing entry on full stripe failed: %v", err)
	}
	if ent := st0.getActiveLocked(filledKeys[0], baseMS+500); ent == nil || !ent.isTombstone {
		st0.mu.Unlock()
		t.Fatalf("existing entry was not tombstoned in place on full stripe: %+v", ent)
	}

	// Inserting a missing tombstone for a migrated run on a 100% full stripe MUST fail closed with ErrIdemFull!
	missingMigKey := explicitIdemKey(acct, "full-s0-migrated-missing")
	if err := small.ensureTombstoneKeyLocked(st0, missingMigKey, migratedRun, baseMS+500); !errors.Is(err, ErrIdemFull) {
		st0.mu.Unlock()
		t.Fatalf("ensureTombstoneKeyLocked missing key on full stripe = %v, want ErrIdemFull", err)
	}
	st0.mu.Unlock()

	// recordDeletedRun targeting full stripe 0 MUST fail closed with ErrIdemFull without evicting any entry!
	if err := small.recordDeletedRun(stripe0Run, baseMS+500); !errors.Is(err, ErrIdemFull) {
		t.Fatalf("recordDeletedRun on full stripe = %v, want ErrIdemFull", err)
	}
	if small.isRunDeleted(stripe0Run, baseMS+500) {
		t.Fatalf("rejected deleted-run marker unexpectedly marked deleted")
	}
	if stats := small.Stats(); stats.RejectedFull != 2 || stats.LiveEntries != int64(cap0) {
		t.Fatalf("small stats after 2 full rejections = %+v, want LiveEntries=%d RejectedFull=2", stats, cap0)
	}
	st0.mu.Lock()
	for i := 0; i < cap0; i++ {
		if got := st0.getActiveLocked(filledKeys[i], baseMS+600); got == nil || got.runID != filledRuns[i] {
			st0.mu.Unlock()
			t.Fatalf("unexpired slot %d evicted by failed tombstone/deleted-run insert: %+v", i, got)
		}
	}
	st0.mu.Unlock()

	// Post-close safety for recordDeletedRun, isRunDeleted, and ensureTombstoneKeyLocked.
	if err := small.Close(); err != nil {
		t.Fatalf("small.Close: %v", err)
	}
	if err := small.recordDeletedRun(stripe0Run, baseMS+700); !errors.Is(err, ErrArenaClosed) {
		t.Fatalf("post-close recordDeletedRun = %v, want ErrArenaClosed", err)
	}
	if small.isRunDeleted(stripe0Run, baseMS+700) {
		t.Fatalf("post-close isRunDeleted = true, want false")
	}
	st0.mu.Lock()
	if err := small.ensureTombstoneKeyLocked(st0, missingMigKey, migratedRun, baseMS+700); !errors.Is(err, ErrArenaClosed) {
		st0.mu.Unlock()
		t.Fatalf("post-close ensureTombstoneKeyLocked = %v, want ErrArenaClosed", err)
	}
	st0.mu.Unlock()
}

func TestAuxHashCollisionsAndBucketUnlinking(t *testing.T) {
	rng := sim.NewRand(706)
	acct := rng.NewUUID()
	const nowMS int64 = 1_700_000_000_000
	ttlMS := consts.FunctionIdempotencyPeriod.Milliseconds()

	// Use a small store so bucketMask is small and finding colliding bucket keys is instant.
	idem, err := newIdemStoreWithCap(64 * 4)
	if err != nil {
		t.Fatalf("newIdemStoreWithCap: %v", err)
	}
	defer func() { _ = idem.Close() }()

	st := &idem.stripes[0]
	st.mu.Lock()
	// Find 4 distinct keys that all hash to bucket 0 in st.
	var colliding [4]idemKey
	found := 0
	for i := 0; found < len(colliding); i++ {
		k := explicitIdemKey(acct, fmt.Sprintf("collide-%d", i))
		if auxBucketIndex(k, st.bucketMask) == 0 {
			colliding[found] = k
			found++
		}
	}

	var runs [4]ulid.ULID
	var ents [4]*idemEntry
	for i := range colliding {
		runs[i] = rng.NewULID(uint64(nowMS + int64(i)))
		ents[i] = st.putLocked(colliding[i], runs[i], false, nowMS+int64(i))
		if ents[i] == nil {
			st.mu.Unlock()
			t.Fatalf("putLocked colliding[%d] returned nil", i)
		}
	}
	// Bucket chain order (LIFO head insertion): 3 -> 2 -> 1 -> 0.
	// Unlink middle (1), then head (3), then tail (0), verifying remaining entries after each step.
	st.unlinkLocked(ents[1])
	delete(st.entries, colliding[1]) // mirrors engine.go compat call site
	if st.liveCount.Load() != 3 || st.getActiveLocked(colliding[1], nowMS+10) != nil {
		st.mu.Unlock()
		t.Fatalf("middle unlink failed: count=%d", st.liveCount.Load())
	}
	for _, idx := range []int{0, 2, 3} {
		if got := st.getActiveLocked(colliding[idx], nowMS+10); got == nil || got.runID != runs[idx] {
			st.mu.Unlock()
			t.Fatalf("colliding[%d] corrupted after middle unlink: %+v", idx, got)
		}
	}

	// Unlink head (3).
	st.unlinkLocked(ents[3])
	if st.liveCount.Load() != 2 || st.getActiveLocked(colliding[3], nowMS+10) != nil {
		st.mu.Unlock()
		t.Fatalf("head unlink failed: count=%d", st.liveCount.Load())
	}
	for _, idx := range []int{0, 2} {
		if got := st.getActiveLocked(colliding[idx], nowMS+10); got == nil || got.runID != runs[idx] {
			st.mu.Unlock()
			t.Fatalf("colliding[%d] corrupted after head unlink: %+v", idx, got)
		}
	}

	// Unlink tail (0) via deleteLocked.
	if !st.deleteLocked(colliding[0]) {
		st.mu.Unlock()
		t.Fatalf("deleteLocked tail failed")
	}
	if st.liveCount.Load() != 1 || st.getActiveLocked(colliding[0], nowMS+10) != nil {
		st.mu.Unlock()
		t.Fatalf("tail unlink failed: count=%d", st.liveCount.Load())
	}
	if got := st.getActiveLocked(colliding[2], nowMS+10); got == nil || got.runID != runs[2] {
		st.mu.Unlock()
		t.Fatalf("last remaining colliding[2] corrupted: %+v", got)
	}
	// Unlink last remaining (2) and verify bucket 0 is empty (0).
	st.unlinkLocked(ents[2])
	if st.liveCount.Load() != 0 || st.buckets[0] != 0 || st.fifoHead != NilSlot || st.fifoTail != NilSlot {
		st.mu.Unlock()
		t.Fatalf("expected clean empty state: count=%d bucket0=%d head=%d tail=%d",
			st.liveCount.Load(), st.buckets[0], st.fifoHead, st.fifoTail)
	}
	st.mu.Unlock()

	// Same collision-chain unlinking verification on claimStore.
	cs, err := newClaimStoreWithCap(64 * 4)
	if err != nil {
		t.Fatalf("newClaimStoreWithCap: %v", err)
	}
	defer func() { _ = cs.Close() }()

	cst := &cs.stripes[0]
	cst.mu.Lock()
	var cColliding [3]claimKey
	found = 0
	for i := 0; found < len(cColliding); i++ {
		ck := explicitClaimKey(acct, fmt.Sprintf("claim-collide-%d", i))
		if auxBucketIndex(ck, cst.bucketMask) == 0 {
			cColliding[found] = ck
			found++
		}
	}
	for i := range cColliding {
		cst.putLocked(cColliding[i], uint64(i+1), nowMS+ttlMS, nowMS)
	}
	// Remove middle (1), head (2), tail (0).
	cst.freeSlotLocked(cst.findSlotLocked(cColliding[1]))
	if cst.findSlotLocked(cColliding[0]) == NilSlot || cst.findSlotLocked(cColliding[2]) == NilSlot {
		cst.mu.Unlock()
		t.Fatalf("claim bucket chain broken after middle unlink")
	}
	cst.freeSlotLocked(cst.findSlotLocked(cColliding[2]))
	if cst.findSlotLocked(cColliding[0]) == NilSlot {
		cst.mu.Unlock()
		t.Fatalf("claim bucket chain broken after head unlink")
	}
	cst.freeSlotLocked(cst.findSlotLocked(cColliding[0]))
	if cst.liveCount.Load() != 0 || cst.buckets[0] != 0 || cst.fifoHead != NilSlot || cst.fifoTail != NilSlot {
		cst.mu.Unlock()
		t.Fatalf("claim stripe not cleanly empty after unlinking all colliding entries")
	}
	cst.mu.Unlock()
}

func TestAuxConcurrentRaceStress(t *testing.T) {
	idem := newIdemStore()
	defer func() { _ = idem.Close() }()
	claims := newClaimStore()
	defer func() { _ = claims.Close() }()

	ctx := context.Background()
	rng := sim.NewRand(703)
	acct := rng.NewUUID()
	fn := rng.NewUUID()

	const workers = 8
	const iters = 200
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			wrng := sim.NewRand(uint64(800 + id))
			baseMS := int64(1_700_000_000_000)
			for i := 0; i < iters; i++ {
				nowMS := baseMS + int64(i)*60_000
				runID := wrng.NewULID(uint64(nowMS))
				key := fmt.Sprintf("k-%d", i%16)

				st, ik := idem.lockStripeForRun(acct, fn, runID, key)
				_, _ = st.tryPutLocked(ik, runID, false, nowMS)
				_ = idem.ensureTombstoneKeyLocked(st, ik, runID, nowMS+10)
				st.mu.Unlock()
				_ = idem.recordDeletedRun(runID, nowMS+15)
				_ = idem.isRunDeleted(runID, nowMS+16)
				_ = idem.lookup(acct, key, nowMS+20)
				_ = idem.Stats()

				md := statev2.Metadata{
					ID: statev2.ID{
						RunID:      runID,
						FunctionID: fn,
						Tenant:     statev2.Tenant{AccountID: acct},
					},
					Config: statev2.Config{Idempotency: key},
				}
				if i%2 == 0 {
					md.Config.Idempotency = ""
				}
				c, _ := claims.tryClaim(md, nowMS)
				if c.Claimed() {
					_ = c.Release(ctx)
				}
				_ = claims.Stats()
			}
		}(w)
	}
	wg.Wait()
}

func TestAuxConcurrentCloseSafety(t *testing.T) {
	idem, err := newIdemStoreWithCap(4096)
	if err != nil {
		t.Fatalf("newIdemStoreWithCap: %v", err)
	}
	claims, err := newClaimStoreWithCap(4096)
	if err != nil {
		_ = idem.Close()
		t.Fatalf("newClaimStoreWithCap: %v", err)
	}

	ctx := context.Background()
	rng := sim.NewRand(707)
	acct := rng.NewUUID()
	fn := rng.NewUUID()

	const workers = 8
	var wg sync.WaitGroup
	start := make(chan struct{})

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-start
			wrng := sim.NewRand(uint64(900 + id))
			baseMS := int64(1_700_000_000_000)
			for i := 0; i < 300; i++ {
				nowMS := baseMS + int64(i)*100
				runID := wrng.NewULID(uint64(nowMS))
				key := fmt.Sprintf("close-k-%d-%d", id, i%32)

				st, ik := idem.lockStripeForRun(acct, fn, runID, key)
				ent := st.putLocked(ik, runID, false, nowMS)
				_ = st.getActiveLocked(ik, nowMS+1)
				_ = idem.tombstoneKeyLocked(st, ik, runID, nowMS+2)
				if ent != nil && i%5 == 0 {
					st.unlinkLocked(ent)
				}
				st.mu.Unlock()
				_ = idem.lookup(acct, key, nowMS+3)

				md := statev2.Metadata{
					ID: statev2.ID{
						RunID:      runID,
						FunctionID: fn,
						Tenant:     statev2.Tenant{AccountID: acct},
					},
					Config: statev2.Config{Idempotency: key},
				}
				c := claims.claim(md, nowMS)
				if c.Claimed() {
					_ = c.Release(ctx)
				}
			}
		}(w)
	}

	// Two concurrent closer goroutines to verify Close() idempotency and safety.
	for c := 0; c < 2; c++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			runtime.Gosched()
			if err := idem.Close(); err != nil {
				t.Errorf("idem.Close: %v", err)
			}
			if err := claims.Close(); err != nil {
				t.Errorf("claims.Close: %v", err)
			}
		}()
	}

	close(start)
	wg.Wait()

	// Post-close operations must safely return nil/false without touching unmapped memory.
	if got := idem.lookup(acct, "post-close", 1_700_000_000_000); got != nil {
		t.Fatalf("post-close idem.lookup = %+v, want nil", got)
	}
	st, ik := idem.lockStripe(acct, "post-close")
	if got := st.putLocked(ik, rng.NewULID(1_700_000_000_000), false, 1_700_000_000_000); got != nil {
		st.mu.Unlock()
		t.Fatalf("post-close putLocked = %+v, want nil", got)
	}
	st.mu.Unlock()

	postClaim := claims.claim(statev2.Metadata{
		ID: statev2.ID{
			RunID:      rng.NewULID(1_700_000_000_000),
			FunctionID: fn,
			Tenant:     statev2.Tenant{AccountID: acct},
		},
		Config: statev2.Config{Idempotency: "post-close"},
	}, 1_700_000_000_000)
	if postClaim.Claimed() {
		t.Fatalf("post-close claims.claim acquired unexpectedly")
	}
}

func TestAuxOffHeapGCProof(t *testing.T) {
	const numEntries = 50_000

	idem, err := newIdemStoreWithCap(65_536)
	if err != nil {
		t.Fatalf("newIdemStoreWithCap: %v", err)
	}
	defer func() { _ = idem.Close() }()

	claims, err := newClaimStoreWithCap(65_536)
	if err != nil {
		t.Fatalf("newClaimStoreWithCap: %v", err)
	}
	defer func() { _ = claims.Close() }()

	rng := sim.NewRand(708)
	acct := rng.NewUUID()
	fn := rng.NewUUID()
	const baseMS int64 = 1_700_000_000_000

	// Stabilize heap baseline before inserting 50K idem + 50K claim entries.
	runtime.GC()
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	for i := 0; i < numEntries; i++ {
		nowMS := baseMS + int64(i)
		runID := rng.NewULID(uint64(nowMS))
		var key string
		if i%2 == 0 {
			key = fmt.Sprintf("gc-proof-key-%06d", i)
		}

		st, ik := idem.lockStripeForRun(acct, fn, runID, key)
		ent := st.putLocked(ik, runID, i%4 == 0, nowMS)
		st.mu.Unlock()
		if ent == nil {
			t.Fatalf("idem putLocked %d returned nil", i)
		}

		// Acquire claim and do NOT call Release so all 50,000 claims stay live in claimStore.
		md := statev2.Metadata{
			ID: statev2.ID{
				RunID:      runID,
				FunctionID: fn,
				Tenant:     statev2.Tenant{AccountID: acct},
			},
			Config: statev2.Config{Idempotency: key},
		}
		c := claims.claim(md, nowMS)
		if !c.Claimed() {
			t.Fatalf("claims.claim %d failed to acquire", i)
		}
	}

	runtime.GC()
	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)

	// Verify both off-heap stores actually retain all 50,000 entries with 0 evictions.
	var idemCount, claimCount uint64
	for i := range idem.stripes {
		idem.stripes[i].mu.Lock()
		idemCount += uint64(idem.stripes[i].liveCount.Load())
		idem.stripes[i].mu.Unlock()
	}
	for i := range claims.stripes {
		claims.stripes[i].mu.Lock()
		claimCount += uint64(claims.stripes[i].liveCount.Load())
		claims.stripes[i].mu.Unlock()
	}
	runtime.KeepAlive(idem)
	runtime.KeepAlive(claims)

	if idemCount != numEntries {
		t.Fatalf("idemStore retained %d entries, want %d", idemCount, numEntries)
	}
	if claimCount != numEntries {
		t.Fatalf("claimStore retained %d entries, want %d", claimCount, numEntries)
	}
	idemStats := idem.Stats()
	claimStats := claims.Stats()
	if idemStats.LiveEntries != numEntries || idemStats.RejectedFull != 0 || claimStats.LiveEntries != numEntries || claimStats.RejectedFull != 0 {
		t.Fatalf("unexpected aux stats: idem=%+v claims=%+v", idemStats, claimStats)
	}

	var delta int64
	if after.HeapAlloc > before.HeapAlloc {
		delta = int64(after.HeapAlloc - before.HeapAlloc)
	}
	t.Logf("Off-heap GC proof (%d idem + %d active claims = %d total entries): before=%d B, after=%d B, HeapAlloc delta=%d B (%.2f B/run)",
		numEntries, numEntries, numEntries*2, before.HeapAlloc, after.HeapAlloc, delta, float64(delta)/float64(numEntries))

	const maxHeapDelta = 1 << 20 // 1 MiB
	if delta >= maxHeapDelta {
		t.Fatalf("Go HeapAlloc grew by %d bytes (>= 1 MiB) for %d off-heap entries", delta, numEntries*2)
	}
}

func TestAuxPreFaultAndSmallCapacity(t *testing.T) {
	if numAuxStripes != 1024 {
		t.Fatalf("numAuxStripes = %d, want 1024", numAuxStripes)
	}

	idem, err := newIdemStoreWithCap(64)
	if err != nil {
		t.Fatalf("newIdemStoreWithCap(64): %v", err)
	}
	claims, err := newClaimStoreWithCap(64)
	if err != nil {
		_ = idem.Close()
		t.Fatalf("newClaimStoreWithCap(64): %v", err)
	}

	if len(idem.stripes) != 1024 || len(idem.stripes[0].slots) < 1 {
		t.Fatalf("unexpected idem stripe sizing: stripes=%d slotsPerStripe=%d", len(idem.stripes), len(idem.stripes[0].slots))
	}
	if len(claims.stripes) != 1024 || len(claims.stripes[0].slots) < 1 {
		t.Fatalf("unexpected claim stripe sizing: stripes=%d slotsPerStripe=%d", len(claims.stripes), len(claims.stripes[0].slots))
	}
	if len(idem.mmapRegion) > 512<<10 || len(claims.mmapRegion) > 512<<10 {
		t.Fatalf("small capacity mmap too large: idem=%d B claims=%d B", len(idem.mmapRegion), len(claims.mmapRegion))
	}

	rng := sim.NewRand(710)
	acct := rng.NewUUID()
	fn := rng.NewUUID()
	runID := rng.NewULID(1_700_000_000_000)
	const nowMS int64 = 1_700_000_000_000

	st, ik := idem.lockStripe(acct, "prefault-key")
	if _, err := st.tryPutLocked(ik, runID, false, nowMS); err != nil {
		st.mu.Unlock()
		t.Fatalf("tryPutLocked: %v", err)
	}
	st.mu.Unlock()

	md := statev2.Metadata{
		ID: statev2.ID{
			RunID:      runID,
			FunctionID: fn,
			Tenant:     statev2.Tenant{AccountID: acct},
		},
		Config: statev2.Config{Idempotency: "prefault-claim"},
	}
	c, err := claims.tryClaim(md, nowMS)
	if err != nil || !c.Claimed() {
		t.Fatalf("tryClaim: claimed=%v err=%v", c.Claimed(), err)
	}

	// PreFault on live stores must succeed and preserve existing entries.
	idem.PreFault()
	claims.PreFault()

	if got := idem.lookup(acct, "prefault-key", nowMS+1); got == nil || got.RunID != runID || got.IsTombstone {
		t.Fatalf("idem entry corrupted by PreFault: %+v", got)
	}
	if dup, err := claims.tryClaim(md, nowMS+1); err != nil || dup.Claimed() {
		t.Fatalf("claim entry corrupted by PreFault: claimed=%v err=%v", dup.Claimed(), err)
	}

	// Concurrent PreFault + Close must be race-free and post-Close PreFault must be a no-op.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		idem.PreFault()
		claims.PreFault()
	}()
	go func() {
		defer wg.Done()
		if err := idem.Close(); err != nil {
			t.Errorf("idem.Close: %v", err)
		}
		if err := claims.Close(); err != nil {
			t.Errorf("claims.Close: %v", err)
		}
	}()
	wg.Wait()

	// Post-close PreFault must be a safe no-op.
	idem.PreFault()
	claims.PreFault()
}
