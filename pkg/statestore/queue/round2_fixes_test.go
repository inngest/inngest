package queue

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/coldqueue"
	"github.com/inngest/inngest/pkg/statestore/sim"
)

// TestArenaReadPackedItemCopy_NoUAFUnderConcurrentFreeAndUnmap exercises P0 #1:
// concurrent GetItem, Requeue(ReplacePayload: true), AckLease, and CancelItem
// on both jumbo (>256 KiB, munmap on Free) and slab (PoisonOnFree) items under
// -race -tags lockrank.
func TestArenaReadPackedItemCopy_NoUAFUnderConcurrentFreeAndUnmap(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:       1,
		Log:          log,
		Clock:        clk,
		PoisonOnFree: true,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	ptr := makePtr(1, 2, 100)
	// Jumbo payload (> 256 KiB class 3) triggers mmapAnon / munmapAnon on Free.
	jumboA := bytes.Repeat([]byte("A"), 300*1024)
	jumboB := bytes.Repeat([]byte("B"), 320*1024)
	slabA := bytes.Repeat([]byte("S"), 1024)
	slabB := bytes.Repeat([]byte("T"), 2048)

	isValidPayload := func(p []byte) bool {
		return bytes.Equal(p, jumboA) || bytes.Equal(p, jumboB) ||
			bytes.Equal(p, slabA) || bytes.Equal(p, slabB)
	}

	const numItems = 24
	hashes := make([]uint64, numItems)
	groups := make([][16]byte, numItems)
	for i := 0; i < numItems; i++ {
		id := []byte(fmt.Sprintf("uaf-item-%03d", i))
		gid := makeGroupIDWithTS(clk.NowMS(), uint64(i+1))
		pl := jumboA
		if i%2 == 1 {
			pl = slabA
		}
		resp, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			ItemID:  id,
			GroupID: gid,
			AtMS:    clk.NowMS(),
			Payload: pl,
		})
		if err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
		hashes[i] = resp.ItemIDHash
		groups[i] = gid
	}

	var stop atomic.Bool
	var wg sync.WaitGroup
	var errMu sync.Mutex
	var firstErr error
	recordErr := func(e error) {
		errMu.Lock()
		if firstErr == nil {
			firstErr = e
		}
		errMu.Unlock()
	}

	// Reader goroutines continuously hammer GetItem on all hashes.
	for r := 0; r < 6; r++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for !stop.Load() {
				for _, h := range hashes {
					it, gErr := tbl.GetItem(ctx, h)
					if gErr != nil {
						if errors.Is(gErr, ErrNotFound) {
							continue
						}
						recordErr(fmt.Errorf("reader %d GetItem: %w", id, gErr))
						return
					}
					if !isValidPayload(it.Payload) {
						recordErr(fmt.Errorf("reader %d saw corrupt payload (len=%d)", id, len(it.Payload)))
						return
					}
				}
			}
		}(r)
	}

	// Mutator goroutine claims items and alternates Requeue(ReplacePayload),
	// AckLease, and CancelItem to trigger slab reuse + jumbo munmap concurrently.
	for round := 0; round < 5; round++ {
		claimed, cErr := tbl.ClaimBatch(ctx, ClaimBatchReq{
			Pointer:  ptr,
			MaxItems: numItems,
			ClientID: "worker-uaf",
		})
		if cErr != nil {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("ClaimBatch round %d: %v", round, cErr)
		}
		for idx, ci := range claimed.Items {
			if !isValidPayload(ci.Payload) {
				stop.Store(true)
				wg.Wait()
				t.Fatalf("ClaimBatch returned corrupt payload len=%d", len(ci.Payload))
			}
			switch {
			case round < 4:
				// Toggle between slab and jumbo payloads to force munmap + realloc!
				nextPL := jumboB
				if (round+idx)%2 == 0 {
					nextPL = slabB
				} else if (round+idx)%3 == 0 {
					nextPL = jumboA
				}
				if rErr := tbl.Requeue(ctx, RequeueReq{
					ItemIDHash:     ci.ItemIDHash,
					LeaseToken:     ci.LeaseToken,
					NewAtMS:        clk.NowMS(),
					ReplacePayload: true,
					Payload:        nextPL,
					ClientID:       "worker-uaf",
				}); rErr != nil {
					stop.Store(true)
					wg.Wait()
					t.Fatalf("Requeue round %d idx %d: %v", round, idx, rErr)
				}
			case idx%2 == 0:
				if aErr := tbl.AckLease(ctx, AckLeaseReq{
					ItemIDHash: ci.ItemIDHash,
					LeaseToken: ci.LeaseToken,
					ClientID:   "worker-uaf",
				}); aErr != nil {
					stop.Store(true)
					wg.Wait()
					t.Fatalf("AckLease idx %d: %v", idx, aErr)
				}
			default:
				if xErr := tbl.CancelItem(ctx, CancelItemReq{
					Pointer:    ptr,
					ItemIDHash: ci.ItemIDHash,
					GroupID:    ci.GroupID,
				}); xErr != nil {
					stop.Store(true)
					wg.Wait()
					t.Fatalf("CancelItem idx %d: %v", idx, xErr)
				}
			}
		}
	}

	stop.Store(true)
	wg.Wait()
	if firstErr != nil {
		t.Fatal(firstErr)
	}
}

// TestCodec_OpRequeueBackwardCompatibleWireFormat verifies P0 #2:
// OpRequeue (Op = 6) keeps its 1-byte uint8 flags wire format, while
// OpRequeue with HasAttempt=true encodes via OpRequeueV2 (Op = 17) with
// 2-byte uint16 flags and decodes seamlessly back to OpRequeue.
func TestCodec_OpRequeueBackwardCompatibleWireFormat(t *testing.T) {
	ptr := makePtr(7, 8, 999)
	var ptrBuf [pointerKeyWireLen]byte
	ptr.encodeCanonical(&ptrBuf)

	// 1. Hand-craft a legacy 1-byte-flags OpRequeue (Op = 6) payload.
	var legacy []byte
	legacy = append(legacy, byte(OpRequeue))
	legacy = binary.LittleEndian.AppendUint64(legacy, 0x1122334455667788) // ItemIDHash
	legacy = binary.LittleEndian.AppendUint64(legacy, 42)                 // LeaseToken
	legacy = binary.LittleEndian.AppendUint64(legacy, 123456789)          // AtMS
	legacy = binary.LittleEndian.AppendUint64(legacy, 123450000)          // NowMS
	legacyBits := mutFlagHasPointer | mutFlagHasFlags | mutFlagReplacePayload | mutFlagHasExpectedExpiry | mutFlagHasExpectedLeaseVersion | mutFlagIsScavenge
	legacy = append(legacy, legacyBits) // 1-byte uint8 flags!
	legacy = append(legacy, ptrBuf[:]...)
	legacy = binary.LittleEndian.AppendUint16(legacy, 0xABCD) // Flags
	pl := []byte("legacy-requeue-payload")
	legacy = binary.LittleEndian.AppendUint32(legacy, uint32(len(pl)))
	legacy = append(legacy, pl...)
	legacy = binary.LittleEndian.AppendUint64(legacy, 123400000) // ExpectedExpiresAtMS
	legacy = binary.LittleEndian.AppendUint32(legacy, 3)         // ExpectedLeaseVersion

	dec, err := DecodeMutations(nil, legacy)
	if err != nil {
		t.Fatalf("DecodeMutations(legacy OpRequeue): %v", err)
	}
	if len(dec) != 1 {
		t.Fatalf("got %d mutations, want 1", len(dec))
	}
	m := dec[0]
	if m.Op != OpRequeue || m.HasAttempt || m.Attempt != 0 {
		t.Fatalf("legacy OpRequeue mismatch: Op=%d HasAttempt=%v Attempt=%d", m.Op, m.HasAttempt, m.Attempt)
	}
	if m.ItemIDHash != 0x1122334455667788 || m.LeaseToken != 42 || m.AtMS != 123456789 || m.NowMS != 123450000 {
		t.Fatalf("legacy OpRequeue scalar mismatch: %+v", m)
	}
	if !m.HasPointer || m.Pointer != ptr || !m.HasFlags || m.Flags != 0xABCD || !m.ReplacePayload || !bytes.Equal(m.Payload, pl) {
		t.Fatalf("legacy OpRequeue optional fields mismatch: %+v", m)
	}
	if m.ExpectedExpiresAtMS != 123400000 || !m.HasExpectedLeaseVersion || m.ExpectedLeaseVersion != 3 || !m.IsScavenge {
		t.Fatalf("legacy OpRequeue scavenge fields mismatch: %+v", m)
	}

	// Re-encoding m (HasAttempt=false) must produce byte-for-byte identical legacy Op=6 bytes.
	reEnc := AppendMutation(nil, &m)
	if !bytes.Equal(reEnc, legacy) {
		t.Fatalf("re-encoded OpRequeue differs from legacy bytes: got %d bytes (op=%d), want %d bytes (op=%d)",
			len(reEnc), reEnc[0], len(legacy), legacy[0])
	}
	if mutationWireLen(&m) != len(reEnc) {
		t.Fatalf("mutationWireLen=%d != encoded len=%d", mutationWireLen(&m), len(reEnc))
	}

	// 2. OpRequeue with HasAttempt=true must encode as OpRequeueV2 (Op = 17)
	//    and decode seamlessly to OpRequeue with HasAttempt=true, Attempt=9.
	mV2 := m
	mV2.HasAttempt = true
	mV2.Attempt = 9
	encV2 := AppendMutation(nil, &mV2)
	if encV2[0] != byte(OpRequeueV2) {
		t.Fatalf("encoded opcode=%d, want OpRequeueV2 (%d)", encV2[0], OpRequeueV2)
	}
	if mutationWireLen(&mV2) != len(encV2) {
		t.Fatalf("mutationWireLen(V2)=%d != encoded len=%d", mutationWireLen(&mV2), len(encV2))
	}
	decV2, err := DecodeMutations(nil, encV2)
	if err != nil {
		t.Fatalf("DecodeMutations(OpRequeueV2): %v", err)
	}
	if len(decV2) != 1 || decV2[0].Op != OpRequeue || !decV2[0].HasAttempt || decV2[0].Attempt != 9 {
		t.Fatalf("decoded OpRequeueV2 mismatch: %+v", decV2)
	}
}

// TestSeenRing_NoReplicaDivergenceUnderClockSkewAndMaintenance verifies P0 #3:
// local-clock Scavenge / PromoteDue / SpillAndCheckpoint on a +120s skewed
// follower never prune seenRing ahead of replicated WAL timestamps, and
// checkpoint+restore preserves SeenMaxSec deterministically.
func TestSeenRing_NoReplicaDivergenceUnderClockSkewAndMaintenance(t *testing.T) {
	ctx := context.Background()
	t0 := int64(1_700_000_100_000) // T = 100s
	leaderClk := sim.NewSimClock(time.UnixMilli(t0))
	followerClk := sim.NewSimClock(time.UnixMilli(t0 + 120_000)) // +120s skewed ahead!

	openCold := func(seed uint64, clk *sim.SimClock) *coldqueue.ODirectFIFOWheelStore {
		fs := sim.NewSimFS(sim.NewRand(seed))
		fs.SetRequireAlignedIO(coldqueue.PageSize)
		c, err := coldqueue.Open(coldqueue.Options{FS: fs, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		return c
	}

	leaderCold := openCold(101, leaderClk)
	defer func() { _ = leaderCold.Close() }()
	followerCold := openCold(202, followerClk)
	defer func() { _ = followerCold.Close() }()
	restoredCold := openCold(303, followerClk)
	defer func() { _ = restoredCold.Close() }()

	leaderLog := NewLocalLog()
	leader, err := NewTable(TableOptions{VShard: 1, Log: leaderLog, Clock: leaderClk, Cold: leaderCold})
	if err != nil {
		t.Fatalf("leader NewTable: %v", err)
	}
	defer func() { _ = leader.Close() }()
	leaderLog.BindTable(leader)

	followerLog := NewLocalLog()
	follower, err := NewTable(TableOptions{VShard: 1, Log: followerLog, Clock: followerClk, Cold: followerCold})
	if err != nil {
		t.Fatalf("follower NewTable: %v", err)
	}
	defer func() { _ = follower.Close() }()
	followerLog.BindTable(follower)

	restoredLog := NewLocalLog()
	restored, err := NewTable(TableOptions{VShard: 1, Log: restoredLog, Clock: followerClk, Cold: restoredCold})
	if err != nil {
		t.Fatalf("restored NewTable: %v", err)
	}
	defer func() { _ = restored.Close() }()
	restoredLog.BindTable(restored)

	ptr := makePtr(3, 4, 500)
	itemID := []byte("skew-idem-item-X")
	gid := makeGroupIDWithTS(t0, 1)

	// 1. Enqueue, claim, and ack X on leader at T=100s with 60s idempotency TTL (expires at T=160s).
	enqResp, err := leader.Enqueue(ctx, EnqueueReq{
		Pointer: ptr,
		ItemID:  itemID,
		GroupID: gid,
		AtMS:    t0,
		Payload: []byte("v1"),
	})
	if err != nil {
		t.Fatalf("leader Enqueue: %v", err)
	}
	cl, err := leader.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, ClientID: "c1"})
	if err != nil || len(cl.Items) != 1 {
		t.Fatalf("leader ClaimBatch: err=%v len=%d", err, len(cl.Items))
	}
	if err := leader.AckLease(ctx, AckLeaseReq{
		ItemIDHash:       enqResp.ItemIDHash,
		LeaseToken:       cl.Items[0].LeaseToken,
		ClientID:         "c1",
		IdempotencyTTLMS: 60_000,
	}); err != nil {
		t.Fatalf("leader AckLease: %v", err)
	}

	// Replicate all leader WAL records up to this LSN onto follower.
	applyReplicated := func(dst *Table, lsn uint64, payload []byte) {
		if err := dst.AddReplicated(lsn, payload); err != nil {
			t.Fatalf("AddReplicated(%d): %v", lsn, err)
		}
		if err := dst.Commit(lsn); err != nil {
			t.Fatalf("Commit(%d): %v", lsn, err)
		}
		dst.SetPersistedCommitLSN(lsn)
	}
	appliedTo := uint64(0)
	for _, r := range leaderLog.RecordsAfter(0) {
		applyReplicated(follower, r.LSN, r.Payload)
		appliedTo = r.LSN
	}

	// 2. Follower runs maintenance + checkpoint using its +120s ahead clock (T=220s > expiry 160s!).
	if _, err := follower.PromoteDue(ctx, followerClk.NowMS()); err != nil {
		t.Fatalf("follower PromoteDue: %v", err)
	}
	if _, err := follower.Scavenge(ctx, ScavengeReq{MaxItems: 16}); err != nil {
		t.Fatalf("follower Scavenge: %v", err)
	}
	ckptData, ok, err := follower.SpillAndCheckpoint(ctx, appliedTo)
	if err != nil || !ok || ckptData.CheckpointLSN != appliedTo {
		t.Fatalf("follower SpillAndCheckpoint: ok=%v lsn=%d want %d err=%v", ok, ckptData.CheckpointLSN, appliedTo, err)
	}
	if err := restored.RestoreFromCheckpoint(ckptData); err != nil {
		t.Fatalf("restored.RestoreFromCheckpoint: %v", err)
	}

	// 3. Leader advances to T=150s (< 160s expiry) and stages OpEnqueue(X, NowMS=150s).
	//    Apply the exact same WAL record to leader, follower, and restored.
	t150 := t0 + 50_000
	retryMut := Mutation{
		Op:         OpEnqueue,
		Pointer:    ptr,
		GroupID:    gid,
		ItemIDHash: enqResp.ItemIDHash,
		ItemID:     itemID,
		AtMS:       t150,
		NowMS:      t150,
		Payload:    []byte("dup-at-150s"),
	}
	payload150 := AppendMutation(nil, &retryMut)
	nextLSN := appliedTo + 1

	for name, tbl := range map[string]*Table{"leader": leader, "follower": follower, "restored": restored} {
		applyReplicated(tbl, nextLSN, payload150)
		if _, err := tbl.GetItem(ctx, enqResp.ItemIDHash); !errors.Is(err, ErrNotFound) {
			t.Fatalf("%s DIVERGED: duplicate at T=150s was accepted instead of rejected by seenRing (GetItem err=%v)", name, err)
		}
	}

	// 4. Leader advances to T=165s (> 160s expiry) and stages OpEnqueue(X, NowMS=165s).
	//    ALL THREE tables must accept identically!
	t165 := t0 + 65_000
	retryMut.AtMS = t165
	retryMut.NowMS = t165
	retryMut.Payload = []byte("fresh-at-165s")
	payload165 := AppendMutation(nil, &retryMut)
	nextLSN++

	for name, tbl := range map[string]*Table{"leader": leader, "follower": follower, "restored": restored} {
		applyReplicated(tbl, nextLSN, payload165)
		it, err := tbl.GetItem(ctx, enqResp.ItemIDHash)
		if err != nil {
			t.Fatalf("%s expected fresh enqueue at T=165s to succeed, got err=%v", name, err)
		}
		if !bytes.Equal(it.Payload, []byte("fresh-at-165s")) {
			t.Fatalf("%s payload=%q, want fresh-at-165s", name, it.Payload)
		}
	}
}

// TestMutateItemByID_UnleasedOnlyRejectsActiveLease verifies P0 #4:
// MutateItemByID with UnleasedOnly=true atomically rejects leased items with
// ErrItemLeased without revoking their lease token, while allowing unleased mutations.
func TestMutateItemByID_UnleasedOnlyRejectsActiveLease(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{VShard: 1, Log: log, Clock: clk})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	ptr := makePtr(10, 20, 30)
	r1, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("leased-item"),
		GroupID: makeGroupIDWithTS(clk.NowMS(), 1),
		AtMS:    clk.NowMS(),
		Payload: []byte("p1"),
	})
	if err != nil {
		t.Fatalf("Enqueue r1: %v", err)
	}
	cl, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, ClientID: "exec-1"})
	if err != nil || len(cl.Items) != 1 {
		t.Fatalf("ClaimBatch: err=%v len=%d", err, len(cl.Items))
	}
	tok := cl.Items[0].LeaseToken

	// 1. Reschedule with UnleasedOnly=true on leased item -> ErrItemLeased.
	err = tbl.MutateItemByID(ctx, MutateItemByIDReq{
		ItemIDHash:   r1.ItemIDHash,
		HasAtMS:      true,
		NewAtMS:      clk.NowMS() + 50_000,
		UnleasedOnly: true,
	})
	if !errors.Is(err, ErrItemLeased) {
		t.Fatalf("MutateItemByID(HasAtMS, UnleasedOnly) on leased item = %v, want ErrItemLeased", err)
	}

	// 2. Delete with UnleasedOnly=true on leased item -> ErrItemLeased.
	err = tbl.MutateItemByID(ctx, MutateItemByIDReq{
		ItemIDHash:   r1.ItemIDHash,
		Delete:       true,
		UnleasedOnly: true,
	})
	if !errors.Is(err, ErrItemLeased) {
		t.Fatalf("MutateItemByID(Delete, UnleasedOnly) on leased item = %v, want ErrItemLeased", err)
	}

	// 3. Also test atomic apply-level guard directly via WAL record (zero TOCTOU).
	walMut := Mutation{
		Op:                 OpMutateItemByID,
		ItemIDHash:         r1.ItemIDHash,
		NowMS:              clk.NowMS(),
		MutateHasAtMS:      true,
		AtMS:               clk.NowMS() + 99_000,
		MutateUnleasedOnly: true,
	}
	encoded := AppendMutation(nil, &walMut)
	dec, err := DecodeMutations(nil, encoded)
	if err != nil || len(dec) != 1 || !dec[0].MutateUnleasedOnly {
		t.Fatalf("MutateUnleasedOnly codec round-trip failed: err=%v dec=%+v", err, dec)
	}
	s, err := log.Stage(encoded)
	if err != nil {
		t.Fatalf("log.Stage(UnleasedOnly): %v", err)
	}
	if err := log.Finish(ctx, s); err != nil {
		t.Fatalf("log.Finish(UnleasedOnly): %v", err)
	}

	// Lease token must still be 100% intact!
	if err := tbl.ExtendLease(ctx, ExtendLeaseReq{
		ItemIDHash:    r1.ItemIDHash,
		LeaseToken:    tok,
		NewLeaseTTLMS: 30_000,
		ClientID:      "exec-1",
	}); err != nil {
		t.Fatalf("ExtendLease after rejected UnleasedOnly mutations failed: %v", err)
	}
	if err := tbl.AckLease(ctx, AckLeaseReq{
		ItemIDHash: r1.ItemIDHash,
		LeaseToken: tok,
		ClientID:   "exec-1",
	}); err != nil {
		t.Fatalf("AckLease after rejected UnleasedOnly mutations failed: %v", err)
	}

	// 4. Unleased item with UnleasedOnly=true succeeds.
	r2, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("unleased-item"),
		GroupID: makeGroupIDWithTS(clk.NowMS(), 2),
		AtMS:    clk.NowMS(),
		Payload: []byte("p2"),
	})
	if err != nil {
		t.Fatalf("Enqueue r2: %v", err)
	}
	newAt := clk.NowMS() + 20_000
	if err := tbl.MutateItemByID(ctx, MutateItemByIDReq{
		ItemIDHash:   r2.ItemIDHash,
		HasAtMS:      true,
		NewAtMS:      newAt,
		UnleasedOnly: true,
	}); err != nil {
		t.Fatalf("MutateItemByID(UnleasedOnly) on unleased item failed: %v", err)
	}
	got, err := tbl.GetItem(ctx, r2.ItemIDHash)
	if err != nil || got.AtMS != newAt {
		t.Fatalf("GetItem after UnleasedOnly mutate: err=%v AtMS=%d want %d", err, got.AtMS, newAt)
	}
}

// TestScopeControl_ZeroScopeIDGuard verifies P1 #4: zero ScopeID is rejected
// for L1..L4 in SetScopePriority, ignored in Enqueue PriorityHint / Restore,
// and never matched in ResolvePriority.
func TestScopeControl_ZeroScopeIDGuard(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{VShard: 1, Log: log, Clock: clk})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	var zero [16]byte
	for _, lvl := range []uint8{ScopeLevelL1, ScopeLevelL2, ScopeLevelL3, ScopeLevelL4} {
		err := tbl.SetScopePriority(ctx, SetScopePriorityReq{
			Level:    lvl,
			ScopeID:  zero,
			Priority: 500,
			Version:  1,
			Explicit: true,
		})
		if !errors.Is(err, ErrInvalidArg) {
			t.Fatalf("SetScopePriority(level=%d, zero ScopeID) = %v, want ErrInvalidArg", lvl, err)
		}
	}

	// Enqueue with PriorityHint on pointer whose L4 is zero must ignore the hint.
	ptrZeroL4 := PointerKey{
		Scope:   ScopePath{L1: [16]byte{1}, L2: [16]byte{2}},
		KeyHash: 11,
	}
	if _, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer:            ptrZeroL4,
		ItemID:             []byte("zero-l4-hint"),
		GroupID:            makeGroupIDWithTS(clk.NowMS(), 1),
		AtMS:               clk.NowMS(),
		PriorityHint:       900,
		PriorityVersion:    1,
		PriorityScopeLevel: ScopeLevelL4,
	}); err != nil {
		t.Fatalf("Enqueue with zero L4 PriorityHint: %v", err)
	}
	if got := tbl.scopeCtrl.ResolvePriority(ptrZeroL4); got != DefaultScopePriority {
		t.Fatalf("ResolvePriority(ptrZeroL4) = %d, want DefaultScopePriority (%d)", got, DefaultScopePriority)
	}

	// Restore must drop any zero-ScopeID entry and ResolvePriority must guard zero scopes.
	sc := newScopeControl()
	sc.Restore([]ckptScopePriority{
		{Level: ScopeLevelL4, ScopeID: zero, Priority: 777, Version: 1, Explicit: true},
	}, nil)
	if got := sc.ResolvePriority(ptrZeroL4); got != DefaultScopePriority {
		t.Fatalf("ResolvePriority after Restore(zero ScopeID) = %d, want %d", got, DefaultScopePriority)
	}
}

// TestPointerReadiness_ColdWheelOnlyClearsIsReady verifies P1 #5 + P2 #10:
// when a pointer drains its hot items leaving only Cold Wheel items,
// ps.isReady and ReadyPointerCount drop to false/0 while ListPointers reports
// ColdWheelCount and the exact Cold Wheel MinAtMS.
func TestPointerReadiness_ColdWheelOnlyClearsIsReady(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
	fs := sim.NewSimFS(sim.NewRand(77))
	fs.SetRequireAlignedIO(coldqueue.PageSize)
	cold, err := coldqueue.Open(coldqueue.Options{FS: fs, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = cold.Close() }()

	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{VShard: 1, Log: log, Clock: clk, Cold: cold})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	ptr := makePtr(11, 22, 33)
	nowMS := clk.NowMS()
	farAt := nowMS + L0MaxHorizonMS + 3_600_000 // +1h beyond L0 max horizon -> Cold Wheel

	// 1. Enqueue 1 due item + 1 far-future item.
	if _, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("due-item"),
		GroupID: makeGroupIDWithTS(nowMS, 1),
		AtMS:    nowMS,
		Payload: []byte("due"),
	}); err != nil {
		t.Fatalf("Enqueue due: %v", err)
	}
	if _, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("wheel-item"),
		GroupID: makeGroupIDWithTS(nowMS, 2),
		AtMS:    farAt,
		Payload: []byte("wheel"),
	}); err != nil {
		t.Fatalf("Enqueue wheel: %v", err)
	}

	// Spill far-future item to Cold Timing Wheel via SpillAndCheckpoint.
	applied := tbl.Stats().AppliedLSN
	tbl.SetPersistedCommitLSN(applied)
	if _, ok, err := tbl.SpillAndCheckpoint(ctx, applied); err != nil || !ok {
		t.Fatalf("SpillAndCheckpoint: ok=%v err=%v", ok, err)
	}
	if st := tbl.Stats(); st.ReadyPointerCount != 1 || st.ColdItemCount != 1 {
		t.Fatalf("expected ReadyPointerCount=1 ColdItemCount=1, got %+v", st)
	}

	// 2. Claim & ack the due item so ONLY the Cold Wheel item remains.
	cl, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, ClientID: "w1"})
	if err != nil || len(cl.Items) != 1 {
		t.Fatalf("ClaimBatch: err=%v len=%d", err, len(cl.Items))
	}
	if err := tbl.AckLease(ctx, AckLeaseReq{
		ItemIDHash: cl.Items[0].ItemIDHash,
		LeaseToken: cl.Items[0].LeaseToken,
		ClientID:   "w1",
	}); err != nil {
		t.Fatalf("AckLease: %v", err)
	}

	// ReadyPointerCount MUST be 0 (not leaked!) and ReadyPointers() empty.
	if st := tbl.Stats(); st.ReadyPointerCount != 0 {
		t.Fatalf("ReadyPointerCount leaked on ColdWheel-only pointer: got %d, want 0", st.ReadyPointerCount)
	}
	if rp := tbl.ReadyPointers(); len(rp) != 0 {
		t.Fatalf("ReadyPointers() returned %d entries on ColdWheel-only pointer, want 0", len(rp))
	}

	// ListPointers MUST still list the pointer with ColdWheelCount=1 and MinAtMS=farAt!
	listed := tbl.ListPointers(ScopePath{}, 0)
	if len(listed) != 1 {
		t.Fatalf("ListPointers returned %d pointers, want 1", len(listed))
	}
	if listed[0].ColdCount != 1 || listed[0].ColdWheelCount != 1 || listed[0].MinAtMS != farAt {
		t.Fatalf("ListPointers ColdWheel summary mismatch: %+v (want ColdCount=1 ColdWheelCount=1 MinAtMS=%d)", listed[0], farAt)
	}
}

// TestRound2P2Fixes verifies P2 #9 (envMatchesScopeFilter wildcard L2) and
// P2 #10 (downward provisional ExtendLease + legacy BlockTypeFIFODedicated).
func TestRound2P2Fixes(t *testing.T) {
	// P2 #9: envMatchesScopeFilter treats zero L2 as wildcard for L3 and L4.
	var zero [16]byte
	l1 := [16]byte{1}
	l2 := [16]byte{2}
	k := envScopeKey{L1: l1, L2: l2}
	if !envMatchesScopeFilter(k, ScopePath{L1: l1, L2: zero, L3: [16]byte{3}}, ScopeLevelL3) {
		t.Fatal("envMatchesScopeFilter(ScopeLevelL3) should treat zero L2 as wildcard")
	}
	if !envMatchesScopeFilter(k, ScopePath{L1: zero, L2: zero, L4: [16]byte{4}}, ScopeLevelL4) {
		t.Fatal("envMatchesScopeFilter(ScopeLevelL4) should treat zero L1 and L2 as wildcard")
	}
	if envMatchesScopeFilter(k, ScopePath{L1: l1, L2: [16]byte{9}, L4: [16]byte{4}}, ScopeLevelL4) {
		t.Fatal("envMatchesScopeFilter(ScopeLevelL4) should reject mismatched non-zero L2")
	}

	// a FIFO ref carries jobFlagInColdFIFO.  a cold ref without it is a wheel
	// ref, also when its hint is a 0x11 shared slab block.
	fifoRef := JobRef{
		StateFlags:  jobFlagInCold | jobFlagInColdFIFO | jobFlagHasColdLoc,
		ColdBlkType: coldqueue.BlockTypeFIFODedicated,
	}
	if isColdWheelRef(fifoRef) {
		t.Fatal("isColdWheelRef must return false for a ref with jobFlagInColdFIFO")
	}
	wheelSlabRef := JobRef{
		StateFlags:  jobFlagInCold | jobFlagHasColdLoc,
		ColdBlkType: coldqueue.BlockTypeFIFOSharedSlab,
	}
	if !isColdWheelRef(wheelSlabRef) {
		t.Fatal("isColdWheelRef must return true for a wheel ref with a shared slab hint")
	}
	wheelRef := JobRef{
		StateFlags:  jobFlagInCold | jobFlagHasColdLoc,
		ColdBlkType: coldqueue.BlockTypeWheelBucket,
	}
	if !isColdWheelRef(wheelRef) {
		t.Fatal("isColdWheelRef must return true for BlockTypeWheelBucket ref")
	}

	// P2 #10b: downward provisional ExtendLease recomputes provisionalHoldUntilMS.
	ctx := context.Background()
	clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{VShard: 1, Log: log, Clock: clk})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	ptr := makePtr(5, 6, 7)
	for i := 0; i < 2; i++ {
		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("prov-%d", i)),
			GroupID: makeGroupIDWithTS(clk.NowMS(), uint64(i+1)),
			AtMS:    clk.NowMS(),
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}
	cl, err := tbl.ClaimBatch(ctx, ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    2,
		LeaseTTLMS:  10_000,
		Provisional: true,
		ClientID:    "w-prov",
	})
	if err != nil || len(cl.Items) != 2 {
		t.Fatalf("ClaimBatch: err=%v len=%d", err, len(cl.Items))
	}
	// Extend item 0 upward to +30s -> HoldUntilMS raises in O(1) to +30s.
	if err := tbl.ExtendLease(ctx, ExtendLeaseReq{
		ItemIDHash:    cl.Items[0].ItemIDHash,
		LeaseToken:    cl.Items[0].LeaseToken,
		NewLeaseTTLMS: 30_000,
		ClientID:      "w-prov",
	}); err != nil {
		t.Fatalf("ExtendLease upward: %v", err)
	}
	wantHigh := clk.NowMS() + 30_000
	if lp := tbl.ListPointers(ScopePath{}, 0); len(lp) != 1 || lp[0].HoldUntilMS != wantHigh {
		t.Fatalf("HoldUntilMS after upward extend = %+v, want %d", lp, wantHigh)
	}
	// While provisionalCount > 1, downward ExtendLease preserves the conservative
	// upper bound in O(1) without scanning all in-progress leases on the shard.
	if err := tbl.ExtendLease(ctx, ExtendLeaseReq{
		ItemIDHash:    cl.Items[0].ItemIDHash,
		LeaseToken:    cl.Items[0].LeaseToken,
		NewLeaseTTLMS: 5_000,
		ClientID:      "w-prov",
	}); err != nil {
		t.Fatalf("ExtendLease downward (count=2): %v", err)
	}
	if lp := tbl.ListPointers(ScopePath{}, 0); len(lp) != 1 || lp[0].HoldUntilMS != wantHigh {
		t.Fatalf("HoldUntilMS after downward extend with count=2 = %+v, want conservative %d", lp, wantHigh)
	}
	// Confirm item 1 -> provisionalCount drops to 1; now downward ExtendLease on
	// the sole remaining provisional lease shortens HoldUntilMS in O(1)!
	if err := tbl.ConfirmLease(ctx, ConfirmLeaseReq{
		ItemIDHash: cl.Items[1].ItemIDHash,
		LeaseToken: cl.Items[1].LeaseToken,
		LeaseTTLMS: 30_000,
		ClientID:   "w-prov",
	}); err != nil {
		t.Fatalf("ConfirmLease item 1: %v", err)
	}
	if err := tbl.ExtendLease(ctx, ExtendLeaseReq{
		ItemIDHash:    cl.Items[0].ItemIDHash,
		LeaseToken:    cl.Items[0].LeaseToken,
		NewLeaseTTLMS: 4_000,
		ClientID:      "w-prov",
	}); err != nil {
		t.Fatalf("ExtendLease downward (count=1): %v", err)
	}
	wantSole := clk.NowMS() + 4_000
	if lp := tbl.ListPointers(ScopePath{}, 0); len(lp) != 1 || lp[0].HoldUntilMS != wantSole {
		t.Fatalf("HoldUntilMS after downward extend with count=1 = %+v, want %d", lp, wantSole)
	}
	// Confirming the last provisional lease immediately clears HoldUntilMS to 0.
	if err := tbl.ConfirmLease(ctx, ConfirmLeaseReq{
		ItemIDHash: cl.Items[0].ItemIDHash,
		LeaseToken: cl.Items[0].LeaseToken,
		LeaseTTLMS: 30_000,
		ClientID:   "w-prov",
	}); err != nil {
		t.Fatalf("ConfirmLease item 0: %v", err)
	}
	if lp := tbl.ListPointers(ScopePath{}, 0); len(lp) != 1 || lp[0].HoldUntilMS != 0 || lp[0].ProvisionalCount != 0 {
		t.Fatalf("HoldUntilMS after confirming all provisional = %+v, want 0", lp)
	}
}
