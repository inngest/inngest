package queuev2

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"slices"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/desc"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// crashAndReopenWithSpies performs an abrupt un-flushed crash on SimFS and
// MemPool (zero pre-crash FlushAndSync / Checkpoint) and reopens the replica
// with followerFSSpy and followerIdxSpy re-armed.
func crashAndReopenWithSpies(
	t *testing.T,
	r *testReplica,
	partID partition.PartitionID,
	epoch partition.OwnershipEpoch,
	role Role,
	cfgFn func(*Config),
) {
	t.Helper()
	ctx := context.Background()

	_ = r.part.Close()
	_ = r.cstore.Close()
	_ = r.clog.Close()
	_ = r.memPart.Close()

	r.fs.Crash(sim.PowerLossDropAll)
	if err := r.memPool.DBForGroup(1).Crash(); err != nil {
		t.Fatalf("MemDB.Crash: %v", err)
	}

	fsSpy := &followerFSSpy{inner: r.fs}
	clog, err := coldlog.Open(coldlog.Config{
		FS:                 fsSpy,
		Clock:              r.clk,
		IOPool:             r.ioPool,
		ReadPool:           r.readPool,
		PartitionID:        uint32(partID),
		Epoch:              uint64(epoch),
		SegmentTargetBytes: 256 << 10,
		FlushThreshold:     64 << 10,
	})
	if err != nil {
		t.Fatalf("coldlog reopen: %v", err)
	}
	mh, err := r.memPool.OpenPartition(1, partID)
	if err != nil {
		t.Fatalf("OpenPartition after crash: %v", err)
	}
	idxSpy := &followerIdxSpy{inner: coldstore.NewMemBackend(mh)}
	cstore, err := coldstore.Open(coldstore.Config{
		SingleCut:        true,
		ColdLog:          clog,
		Index:            idxSpy,
		Clock:            r.clk,
		DirectColdLeadMS: DefaultDirectColdLeadMS,
	})
	if err != nil {
		t.Fatalf("coldstore reopen: %v", err)
	}
	cfg := Config{
		PartitionID:    partID,
		OwnershipEpoch: epoch,
		Role:           role,
		ColdStore:      cstore,
		Index:          idxSpy,
		FS:             fsSpy,
		Clock:          r.clk,
		ReadySink:      r.sink,
	}
	if cfgFn != nil {
		cfgFn(&cfg)
	}
	p, err := Open(ctx, cfg)
	if err != nil {
		t.Fatalf("Partition reopen: %v", err)
	}
	r.fsSpy = fsSpy
	r.clog = clog
	r.memPart = mh
	r.idx = idxSpy
	r.idxSpy = idxSpy
	r.cstore = cstore
	r.part = p
}

func makeRealisticPayload(rng *rand.Rand, tag string, minLen, maxLen int) []byte {
	n := minLen
	if maxLen > minLen {
		n += rng.Intn(maxLen - minLen + 1)
	}
	buf := make([]byte, n)
	copy(buf, tag)
	for i := len(tag); i < n; i++ {
		buf[i] = byte('a' + (i+len(tag))%26)
	}
	return buf
}

type activeLeaseInfo struct {
	ptr         queue.PointerKey
	itemKey     queue.ItemKey
	gid         [16]byte
	token       queue.LogicalLeaseToken
	provisional bool
	atMS        int64
}

type drainedRecord struct {
	itemKey queue.ItemKey
	gid     [16]byte
	atMS    int64
	attempt uint32
	payload []byte
}

func drainAllPointers(t *testing.T, ctx context.Context, p *Partition, ptrs []queue.PointerKey) map[queue.PointerKey][]drainedRecord {
	t.Helper()
	// Scavenge any still-active leases first after advancing clock past TTLs.
	for {
		sc, err := p.Scavenge(ctx, queue.ScavengeReq{MaxItems: 256})
		if err != nil {
			t.Fatalf("drain Scavenge: %v", err)
		}
		if sc.Requeued == 0 && sc.DroppedCanceled == 0 && sc.ScavengeDropped == 0 {
			break
		}
	}
	// Unpause and wake all pointer scopes so every live item is claimable.
	seenL4 := make(map[[16]byte]struct{})
	for _, ptr := range ptrs {
		if _, done := seenL4[ptr.Scope.L4]; done {
			continue
		}
		seenL4[ptr.Scope.L4] = struct{}{}
		_ = p.UnpauseScope(ctx, queue.PauseScopeReq{Level: 4, ScopeID: ptr.Scope.L4})
		_ = p.WakeGroup(ctx, queue.WakeGroupReq{GroupScope: ptr.Scope.L4})
	}

	out := make(map[queue.PointerKey][]drainedRecord, len(ptrs))
	for _, ptr := range ptrs {
		for {
			cl, err := p.ClaimBatch(ctx, ClaimBatchReq{
				Pointer:    ptr,
				MaxItems:   32,
				LeaseTTLMS: 60_000,
				ClientID:   "drain",
			})
			if err != nil {
				t.Fatalf("drain ClaimBatch(%+v): %v", ptr, err)
			}
			if len(cl.Items) == 0 {
				break
			}
			for _, it := range cl.Items {
				out[ptr] = append(out[ptr], drainedRecord{
					itemKey: it.ItemKey,
					gid:     it.GroupID,
					atMS:    it.AtMS,
					attempt: it.Attempt,
					payload: slices.Clone(it.Payload),
				})
				if err := p.AckLease(ctx, AckLeaseReq{
					ItemKey:  it.ItemKey,
					Token:    it.Token,
					ClientID: "drain",
				}); err != nil {
					t.Fatalf("drain AckLease(%x): %v", it.ItemKey, err)
				}
			}
		}
	}
	return out
}

// readAsPrimary lets a follower read cold payloads until the returned function
// runs.  SetRole also marks every cold count as uncorrected, which would hide a
// wrong count from the checks.
func readAsPrimary(p *Partition) func() {
	prev := p.role.Swap(uint32(RolePrimary))
	return func() { p.role.Store(prev) }
}

// assertQueuedCountsMatchItems compares the counts of each pointer with the live
// jobs that p stores.  a scope cancel leaves ColdCount too high until a
// checkpoint corrects it, and which replica has the high count depends on where
// each replica stored the job.  a low count hides a job from claims.
func assertQueuedCountsMatchItems(t *testing.T, ctx context.Context, label string, p *Partition, groups [][16]byte) {
	t.Helper()
	defer readAsPrimary(p)()

	hot := make(map[queue.PointerKey]uint32)
	cold := make(map[queue.PointerKey]uint32)
	for _, gid := range groups {
		resp, err := p.ItemsByGroup(ctx, gid)
		if err != nil {
			t.Fatalf("%s ItemsByGroup(%x): %v", label, gid, err)
		}
		for _, it := range resp.Items {
			switch {
			case p.inProg.Contains(it.ItemIDHash):
			case it.InCold:
				cold[it.Pointer]++
			default:
				hot[it.Pointer]++
			}
		}
	}

	uncorrected := make(map[uint64]struct{})
	for _, packed := range p.tracker.peekDirtyColdCancelBatch(math.MaxInt) {
		uncorrected[packed] = struct{}{}
	}
	highWater := p.NextQueueID()
	for i := range p.stripes {
		st := &p.stripes[i]
		st.mu.Lock()
		for packed := range st.liveQIDs {
			_, d, ok := st.store.LookupByID(packed)
			if !ok {
				continue
			}
			ptr, _ := st.store.PointerKeyFor(d)
			wantHot, wantCold := hot[ptr], cold[ptr]
			delete(hot, ptr)
			delete(cold, ptr)
			if uint32(d.HotLen()) != wantHot {
				t.Errorf("%s pointer %d HotLen=%d, stored jobs=%d", label, ptr.KeyHash, d.HotLen(), wantHot)
			}
			_, lazy := uncorrected[packQID(i, packed)]
			if d.ColdCount() < wantCold || (d.ColdCount() > wantCold && !lazy) {
				t.Errorf("%s pointer %d ColdCount=%d, stored jobs=%d uncorrected=%v", label, ptr.KeyHash, d.ColdCount(), wantCold, lazy)
			}
			if desc.QueueIDSeqNum(packed) > highWater {
				t.Errorf("%s pointer %d queue ID %d is above the allocator %d", label, ptr.KeyHash, packed, highWater)
			}
		}
		st.mu.Unlock()
	}
	for ptr, n := range hot {
		t.Errorf("%s has %d hot jobs on pointer %d without a descriptor", label, n, ptr.KeyHash)
	}
	for ptr, n := range cold {
		t.Errorf("%s has %d cold jobs on pointer %d without a descriptor", label, n, ptr.KeyHash)
	}
	if t.Failed() {
		t.FailNow()
	}
}

func assertPrimaryFollowerStateParity(
	t *testing.T,
	ctx context.Context,
	label string,
	pri, fol *testReplica,
	groups [][16]byte,
	singKeys []struct{ l4, key [16]byte },
	expectExactTierSplit bool,
) {
	t.Helper()
	sp := pri.part.Stats()
	sf := fol.part.Stats()

	assertQueuedCountsMatchItems(t, ctx, label+" primary", pri.part, groups)
	assertQueuedCountsMatchItems(t, ctx, label+" follower", fol.part, groups)
	if expectExactTierSplit && (sp.HotItems != sf.HotItems || sp.ColdItems != sf.ColdItems) {
		t.Fatalf("%s tier split mismatch: primary=(hot=%d cold=%d) follower=(hot=%d cold=%d)",
			label, sp.HotItems, sp.ColdItems, sf.HotItems, sf.ColdItems)
	}
	if sp.InProgItems != sf.InProgItems {
		t.Fatalf("%s InProgItems mismatch: primary=%d follower=%d", label, sp.InProgItems, sf.InProgItems)
	}
	if expectExactTierSplit && sp.NextQueueID != sf.NextQueueID {
		t.Fatalf("%s NextQueueID mismatch: primary=%d follower=%d", label, sp.NextQueueID, sf.NextQueueID)
	}

	// Verify exact InProg logical identity equivalence (token, pointer, group, AtMS, attempt, enqueueSeq).
	priIP := pri.part.inProg.SnapshotAll()
	folIP := fol.part.inProg.SnapshotAll()
	if len(priIP) != len(folIP) {
		t.Fatalf("%s inProg len mismatch: primary=%d follower=%d", label, len(priIP), len(folIP))
	}
	folIPByKey := make(map[queue.ItemKey]InProgEntry, len(folIP))
	for _, e := range folIP {
		folIPByKey[e.ItemKey] = e
	}
	for _, pe := range priIP {
		fe, ok := folIPByKey[pe.ItemKey]
		if !ok {
			t.Fatalf("%s follower missing inProg item %x", label, pe.ItemKey)
		}
		if pe.Pointer != fe.Pointer || pe.GroupID != fe.GroupID || pe.AtMS != fe.AtMS ||
			pe.EnqueueSeq != fe.EnqueueSeq || pe.Attempt != fe.Attempt || pe.Token != fe.Token ||
			pe.ScavengeCount != fe.ScavengeCount {
			t.Fatalf("%s inProg entry mismatch for %x:\n  pri=%+v\n  fol=%+v", label, pe.ItemKey, pe, fe)
		}
	}

	// Verify exact ItemsByGroup equivalence across all tracked groups.
	// Temporarily enable primary read view on follower strictly for off-replay
	// test parity inspection (restoring RoleFollower immediately afterward).
	defer readAsPrimary(fol.part)()
	for _, gid := range groups {
		gp, err := pri.part.ItemsByGroup(ctx, gid)
		if err != nil {
			t.Fatalf("%s primary ItemsByGroup(%x): %v", label, gid[:4], err)
		}
		gf, err := fol.part.ItemsByGroup(ctx, gid)
		if err != nil {
			t.Fatalf("%s follower ItemsByGroup(%x): %v", label, gid[:4], err)
		}
		if len(gp.Items) != len(gf.Items) {
			t.Fatalf("%s ItemsByGroup(%x) count mismatch: primary=%d follower=%d", label, gid[:4], len(gp.Items), len(gf.Items))
		}
		fByKey := make(map[queue.ItemKey]queue.GroupJobSummary, len(gf.Items))
		for _, it := range gf.Items {
			fByKey[it.ItemIDHash] = it
		}
		for _, pi := range gp.Items {
			fi, ok := fByKey[pi.ItemIDHash]
			if !ok {
				t.Fatalf("%s follower ItemsByGroup(%x) missing item %x", label, gid[:4], pi.ItemIDHash)
			}
			// Primary-local volatile provisional reservations are intentionally not replicated.
			inProgMatch := pi.InProg == fi.InProg || (pi.InProg && pri.part.prov.IsReserved(pi.ItemIDHash))
			if pi.Pointer != fi.Pointer || pi.AtMS != fi.AtMS || pi.EnqueueLSN != fi.EnqueueLSN || !inProgMatch {
				t.Fatalf("%s ItemsByGroup(%x) item %x mismatch: pri=%+v fol=%+v",
					label, gid[:4], pi.ItemIDHash, pi, fi)
			}
		}
	}

	// Verify exact Singleton lock ownership parity across all tracked singleton keys.
	for _, sk := range singKeys {
		po, pok, perr := pri.part.GetSingletonRunID(sk.l4, sk.key)
		fo, fok, ferr := fol.part.GetSingletonRunID(sk.l4, sk.key)
		if perr != nil || ferr != nil || pok != fok || po != fo {
			t.Fatalf("%s GetSingletonRunID mismatch: pri=(%x,%v,%v) fol=(%x,%v,%v)", label, po, pok, perr, fo, fok, ferr)
		}
	}
}

// TestQueueV2PrimaryFollowerParityAndFailover drives randomized and adversarial
// replicated WAL streams with realistic 1-2 KiB payloads across multiple seeds,
// including hot + direct-to-cold writes, commit-timeout duplicate retries,
// tight-arena memory-pressure spills, full lease lifecycle, cancels, singletons,
// finalize-on-empty, un-flushed mid-stream crash + WAL replay on both replicas,
// and mid-stream role failover.
func TestQueueV2PrimaryFollowerParityAndFailover(t *testing.T) {
	ctx := context.Background()
	const seeds = 500

	for seed := int64(9101); seed < 9101+seeds; seed++ {
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			rng := rand.New(rand.NewSource(seed))
			clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))

			const partID partition.PartitionID = 71
			const epoch partition.OwnershipEpoch = 1
			const arenaCap int64 = 32 << 10 // Tight 32 KiB arena forces frequent hot->cold spills with 1-2 KiB payloads.

			var walLog []partition.MutationEnvelope
			var activeFol *testReplica

			isLeaseReplayEnv := func(env partition.MutationEnvelope) bool {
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

			applyToFollower := func(fol *testReplica, env partition.MutationEnvelope) {
				t.Helper()
				leaseOp := isLeaseReplayEnv(env)
				fol.fsSpy.trackFollower.Store(true)
				fol.idxSpy.trackFollower.Store(true)
				if leaseOp {
					fol.idxSpy.trackLeaseOp.Store(true)
				}
				err := fol.part.ApplyEnvelope(ctx, env)
				if leaseOp {
					fol.idxSpy.trackLeaseOp.Store(false)
				}
				fol.idxSpy.trackFollower.Store(false)
				fol.fsSpy.trackFollower.Store(false)
				if err != nil {
					t.Fatalf("follower ApplyEnvelope(seq=%d): %v", env.FirstSeq, err)
				}
				if fol.part.FollowerColdPayloadReads() != 0 || fol.part.FollowerExactIndexProbes() != 0 ||
					fol.fsSpy.segPreads.Load() != 0 || fol.idxSpy.exactProbes.Load() != 0 || fol.idxSpy.leaseOrderProbes.Load() != 0 {
					ops, _ := DecodeEnvelopeOps(env)
					var kinds []OpKind
					for _, o := range ops {
						kinds = append(kinds, o.Kind)
					}
					t.Fatalf("follower violated zero-hydration at seq=%d kinds=%v: partReads=%d partProbes=%d fsReads=%d exactIdxProbes=%d leaseIdxProbes=%d",
						env.FirstSeq, kinds,
						fol.part.FollowerColdPayloadReads(), fol.part.FollowerExactIndexProbes(),
						fol.fsSpy.segPreads.Load(), fol.idxSpy.exactProbes.Load(), fol.idxSpy.leaseOrderProbes.Load())
				}
			}

			onPrimaryEnv := func(env partition.MutationEnvelope) error {
				walLog = append(walLog, env)
				if activeFol != nil {
					applyToFollower(activeFol, env)
				}
				return nil
			}

			cfgPri := func(c *Config) {
				c.ArenaMaxBytes = arenaCap
				c.HotHeadMaxItems = 12
				c.DefaultLeaseTTLMS = 4_000
				c.DefaultProvisionalTTLMS = 1_500
				c.OnEnvelope = onPrimaryEnv
			}
			cfgFol := func(c *Config) {
				c.ArenaMaxBytes = arenaCap
				c.HotHeadMaxItems = 12
				c.DefaultLeaseTTLMS = 4_000
				c.DefaultProvisionalTTLMS = 1_500
			}

			pri := newTestReplica(t, seed, clk, partID, epoch, RolePrimary, cfgPri)
			fol := newTestReplica(t, seed+1000, clk, partID, epoch, RoleFollower, cfgFol)
			activeFol = fol

			// 6 pointers across 2 scopes (L4=10 and L4=20), plus their finalize pointers.
			ptrs := []queue.PointerKey{
				makePtr(1, 10, 1),
				makePtr(1, 10, 2),
				makePtr(1, 10, 3),
				makePtr(1, 20, 4),
				makePtr(1, 20, 5),
				makePtr(1, 20, 6),
			}
			var allDrainPtrs []queue.PointerKey
			allDrainPtrs = append(allDrainPtrs, ptrs...)
			allDrainPtrs = append(allDrainPtrs,
				queue.FinalizePointer(ptrs[0].Scope),
				queue.FinalizePointer(ptrs[3].Scope),
			)

			var (
				itemSeq  int
				groups   [][16]byte
				enqReqs  []queue.EnqueueReq
				leases   []activeLeaseInfo
				singKeys []struct{ l4, key [16]byte }
			)
			// a duplicate check covers leased jobs and one pointer.  a retry of a
			// job that moved to another pointer is accepted as a second job, and
			// ItemsByGroup lists only one job for each ID.
			moved := make(map[queue.ItemKey]struct{})
			for i := 0; i < 4; i++ {
				var sk [16]byte
				binary.BigEndian.PutUint64(sk[0:8], uint64(seed))
				binary.BigEndian.PutUint64(sk[8:16], uint64(i+1))
				l4 := ptrs[0].Scope.L4
				if i >= 2 {
					l4 = ptrs[3].Scope.L4
				}
				singKeys = append(singKeys, struct{ l4, key [16]byte }{l4: l4, key: sk})
			}

			runStep := func(step int, curPri, curFol *testReplica) {
				now := clk.NowMS()
				op := rng.Intn(100)
				switch {
				case op < 36: // Enqueue (mix of hot, direct-to-cold, singleton, finalize-on-empty)
					itemSeq++
					ptr := ptrs[rng.Intn(len(ptrs))]
					freshGroup := true
					gid := makeGroupID(now, uint64(itemSeq))
					if len(groups) > 0 && rng.Intn(3) == 0 {
						gid = groups[rng.Intn(len(groups))]
						freshGroup = false
					} else {
						groups = append(groups, gid)
					}
					atMS := now + int64(rng.Intn(3_000))
					if rng.Intn(3) == 0 {
						// Far-future direct-to-cold enqueue (> 60s DirectColdLeadMS).
						atMS = now + 90_000 + int64(rng.Intn(60_000))
					}
					req := queue.EnqueueReq{
						Pointer: ptr,
						ItemID:  []byte(fmt.Sprintf("s%d-item-%d", seed, itemSeq)),
						GroupID: gid,
						AtMS:    atMS,
						Payload: makeRealisticPayload(rng, fmt.Sprintf("pay-%d-%d:", seed, itemSeq), 1024, 2048),
					}
					if freshGroup && rng.Intn(5) == 0 {
						// Singleton + FinalizeOnEmpty on fresh run group.
						sk := singKeys[0]
						if ptr.Scope.L4 == ptrs[3].Scope.L4 {
							sk = singKeys[2+rng.Intn(2)]
						} else {
							sk = singKeys[rng.Intn(2)]
						}
						req.SingletonKeyHash = sk.key
						req.HasSingletonKey = true
						req.TrackSingleton = true
						req.FinalizeOnEmpty = true
					}
					_, err := curPri.part.Enqueue(ctx, req)
					if err == nil {
						enqReqs = append(enqReqs, req)
					} else if !errors.Is(err, queue.ErrDuplicateItem) && !errors.Is(err, queue.ErrCanceled) &&
						!errors.Is(err, queue.ErrSingletonExists) && !errors.Is(err, queue.ErrIdempotentDuplicate) {
						t.Fatalf("step %d Enqueue unexpected err: %v", step, err)
					}

				case op < 42 && len(enqReqs) > 0: // Commit-timeout duplicate Enqueue retry
					orig := enqReqs[rng.Intn(len(enqReqs))]
					// Both primary retry and idempotent replay of an already-committed
					// envelope must keep replicas identical with zero follower cold probes.
					if _, ok := moved[queue.HashItemID(orig.ItemID)]; !ok {
						_, _ = curPri.part.Enqueue(ctx, orig)
					}
					if len(walLog) > 0 {
						replayEnv := walLog[rng.Intn(len(walLog))]
						if err := curPri.part.ApplyEnvelope(ctx, replayEnv); err != nil {
							t.Fatalf("step %d primary idempotent replay(seq=%d): %v", step, replayEnv.FirstSeq, err)
						}
						applyToFollower(curFol, replayEnv)
					}

				case op < 54: // ClaimBatch (mix of provisional and confirmed)
					ptr := ptrs[rng.Intn(len(ptrs))]
					prov := rng.Intn(3) == 0
					cl, err := curPri.part.ClaimBatch(ctx, ClaimBatchReq{
						Pointer:     ptr,
						MaxItems:    1 + rng.Intn(3),
						LookaheadMS: 5_000,
						LeaseTTLMS:  4_000,
						Provisional: prov,
						ClientID:    fmt.Sprintf("w-%d", rng.Intn(3)),
					})
					if err != nil {
						t.Fatalf("step %d ClaimBatch: %v", step, err)
					}
					for _, it := range cl.Items {
						leases = append(leases, activeLeaseInfo{
							ptr:         it.Pointer,
							itemKey:     it.ItemKey,
							gid:         it.GroupID,
							token:       it.Token,
							provisional: it.Provisional,
							atMS:        it.AtMS,
						})
					}

				case op < 62 && len(leases) > 0: // ConfirmLease or ExtendLease
					idx := rng.Intn(len(leases))
					l := leases[idx]
					if l.provisional {
						resp, err := curPri.part.ConfirmLease(ctx, ConfirmLeaseReq{
							ItemKey: l.itemKey, Token: l.token, LeaseTTLMS: 4_000, ClientID: "w-conf",
						})
						if err == nil {
							leases[idx].provisional = false
							leases[idx].token = resp.Token
						} else {
							leases = slices.Delete(leases, idx, idx+1)
						}
					} else {
						if err := curPri.part.ExtendLease(ctx, ExtendLeaseReq{
							ItemKey: l.itemKey, Token: l.token, NewLeaseTTLMS: 5_000, ClientID: "w-ext",
						}); err != nil {
							leases = slices.Delete(leases, idx, idx+1)
						}
					}

				case op < 72 && len(leases) > 0: // Requeue (ReplacePayload true/false, same/cross pointer)
					idx := rng.Intn(len(leases))
					l := leases[idx]
					if l.provisional {
						return
					}
					replacePay := rng.Intn(2) == 0
					newAt := now + int64(rng.Intn(2_000))
					if rng.Intn(4) == 0 {
						newAt = now + 90_000
					}
					req := RequeueReq{
						ItemKey:        l.itemKey,
						Token:          l.token,
						NewAtMS:        newAt,
						ReplacePayload: replacePay,
						ClientID:       "w-req",
					}
					if replacePay {
						req.Payload = makeRealisticPayload(rng, fmt.Sprintf("repay-%d:", step), 1024, 2048)
					}
					_ = curPri.part.Requeue(ctx, req)
					leases = slices.Delete(leases, idx, idx+1)

				case op < 80 && len(leases) > 0: // AckLease or CommitLease (atomic ack + next)
					idx := rng.Intn(len(leases))
					l := leases[idx]
					if l.provisional {
						return
					}
					if rng.Intn(2) == 0 {
						_ = curPri.part.AckLease(ctx, AckLeaseReq{
							ItemKey: l.itemKey, Token: l.token, ClientID: "w-ack",
						})
					} else {
						itemSeq++
						nextPtr := ptrs[rng.Intn(len(ptrs))]
						nextReq := queue.EnqueueReq{
							Pointer: nextPtr,
							ItemID:  []byte(fmt.Sprintf("s%d-cl-next-%d", seed, itemSeq)),
							GroupID: l.gid,
							AtMS:    now + int64(rng.Intn(1_500)),
							Payload: makeRealisticPayload(rng, fmt.Sprintf("clpay-%d:", itemSeq), 1024, 2048),
						}
						if _, err := curPri.part.CommitLease(ctx, CommitLeaseReq{
							Ack:  AckLeaseReq{ItemKey: l.itemKey, Token: l.token, ClientID: "w-cl"},
							Next: []queue.EnqueueReq{nextReq},
						}); err == nil {
							enqReqs = append(enqReqs, nextReq)
						}
					}
					leases = slices.Delete(leases, idx, idx+1)

				case op < 85 && len(leases) > 0: // UnclaimAndPark
					idx := rng.Intn(len(leases))
					l := leases[idx]
					_ = curPri.part.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
						Pointer:   l.ptr,
						Items:     []queue.AckLeaseReq{{ItemIDHash: l.itemKey, LeaseToken: l.token.Token, ClientID: "w-uncl"}},
						ParkTTLMS: 1_500,
						ClientID:  "w-uncl",
					})
					leases = slices.Delete(leases, idx, idx+1)

				case op < 90: // Scavenge + clock advance
					clk.Advance(time.Duration(1_000+rng.Intn(3_000)) * time.Millisecond)
					if _, err := curPri.part.Scavenge(ctx, queue.ScavengeReq{MaxItems: 16}); err != nil {
						t.Fatalf("step %d Scavenge: %v", step, err)
					}

				case op < 96: // Cancels (CancelItem, CancelGroup, CancelPointer, BulkCancel)
					switch rng.Intn(4) {
					case 0:
						if len(enqReqs) > 0 {
							target := enqReqs[rng.Intn(len(enqReqs))]
							_ = curPri.part.CancelItem(ctx, queue.CancelItemReq{
								Pointer:    target.Pointer,
								ItemIDHash: queue.HashItemID(target.ItemID),
								GroupID:    target.GroupID,
							})
						}
					case 1:
						if len(groups) > 0 {
							_ = curPri.part.CancelGroup(ctx, queue.CancelGroupReq{
								GroupID: groups[rng.Intn(len(groups))],
							})
						}
					case 2:
						_ = curPri.part.CancelPointer(ctx, ptrs[rng.Intn(len(ptrs))])
					case 3:
						// BulkCancel covering a window (both inside and outside existing group timestamps).
						scopeL4 := ptrs[0].Scope.L4
						if rng.Intn(2) == 0 {
							scopeL4 = ptrs[3].Scope.L4
						}
						startMS := now - 5_000
						endMS := now - 500
						if rng.Intn(2) == 0 {
							endMS = now + 2_000
						}
						_ = curPri.part.BulkCancel(ctx, queue.BulkCancelReq{
							GroupScope: scopeL4, StartMS: startMS, EndMS: endMS,
						})
					}

				default: // Intentional replica-local spill divergence on one replica
					if rng.Intn(2) == 0 {
						curFol.part.TryReclaimBytes(4 << 10)
					} else {
						curPri.part.TryReclaimBytes(4 << 10)
					}
				}
			}

			// Phase 1: 80 randomized steps on Primary -> Follower.
			for step := 0; step < 80; step++ {
				runStep(step, pri, fol)
			}
			assertPrimaryFollowerStateParity(t, ctx, "phase1_pre_crash", pri, fol, groups, singKeys, false)

			// Phase 2: Abrupt un-flushed crash + reopen + WAL replay on BOTH Primary and Follower!
			crashAndReopenWithSpies(t, pri, partID, epoch, RolePrimary, cfgPri)
			crashAndReopenWithSpies(t, fol, partID, epoch, RoleFollower, cfgFol)
			activeFol = fol

			// Replay full committed WAL onto both recovered replicas.
			for _, env := range walLog {
				if err := pri.part.ApplyEnvelopeForRecovery(ctx, env); err != nil {
					t.Fatalf("primary recovery replay seq=%d: %v", env.FirstSeq, err)
				}
				leaseOp := isLeaseReplayEnv(env)
				fol.fsSpy.trackFollower.Store(true)
				fol.idxSpy.trackFollower.Store(true)
				if leaseOp {
					fol.idxSpy.trackLeaseOp.Store(true)
				}
				err := fol.part.ApplyEnvelopeForRecovery(ctx, env)
				if leaseOp {
					fol.idxSpy.trackLeaseOp.Store(false)
				}
				fol.idxSpy.trackFollower.Store(false)
				fol.fsSpy.trackFollower.Store(false)
				if err != nil {
					t.Fatalf("follower recovery replay seq=%d: %v", env.FirstSeq, err)
				}
				if fol.part.FollowerColdPayloadReads() != 0 || fol.part.FollowerExactIndexProbes() != 0 ||
					fol.fsSpy.segPreads.Load() != 0 || fol.idxSpy.exactProbes.Load() != 0 || fol.idxSpy.leaseOrderProbes.Load() != 0 {
					t.Fatalf("follower hydrated during recovery replay seq=%d: partReads=%d partProbes=%d fsReads=%d exactIdxProbes=%d leaseIdxProbes=%d",
						env.FirstSeq, fol.part.FollowerColdPayloadReads(), fol.part.FollowerExactIndexProbes(),
						fol.fsSpy.segPreads.Load(), fol.idxSpy.exactProbes.Load(), fol.idxSpy.leaseOrderProbes.Load())
				}
			}
			// Drop volatile provisional leases from our tracker after crash.
			leases = slices.DeleteFunc(leases, func(l activeLeaseInfo) bool { return l.provisional })
			assertPrimaryFollowerStateParity(t, ctx, "phase2_post_crash_replay", pri, fol, groups, singKeys, false)

			// Phase 3: Mid-stream Role Failover! Demote old Primary -> Follower,
			// promote old Follower -> Primary, and continue workload in reverse direction.
			pri.part.SetRole(RoleFollower)
			fol.part.SetRole(RolePrimary)
			pri.part.cfg.OnEnvelope = nil
			activeFol = pri
			fol.part.cfg.OnEnvelope = onPrimaryEnv

			// Swap references so newPri=fol, newFol=pri.
			newPri, newFol := fol, pri
			for step := 80; step < 160; step++ {
				runStep(step, newPri, newFol)
			}
			assertPrimaryFollowerStateParity(t, ctx, "phase3_post_failover", newPri, newFol, groups, singKeys, false)

			// a checkpoint corrects the counts that the cancels left too high.
			for _, r := range []*testReplica{newPri, newFol} {
				if _, err := r.part.Checkpoint(ctx); err != nil {
					t.Fatalf("Checkpoint: %v", err)
				}
				if left := r.part.tracker.peekDirtyColdCancelBatch(1); len(left) != 0 {
					t.Fatalf("Checkpoint left the cold count of pointer %x uncorrected", left[0])
				}
			}
			assertPrimaryFollowerStateParity(t, ctx, "phase3_post_checkpoint", newPri, newFol, groups, singKeys, false)
			if a, b := newPri.part.Stats(), newFol.part.Stats(); a.HotItems+a.ColdItems != b.HotItems+b.ColdItems {
				t.Fatalf("queued jobs after checkpoint: primary=%d follower=%d", a.HotItems+a.ColdItems, b.HotItems+b.ColdItems)
			}

			// Phase 4: Verify exact drained delivery order & payload bytes independently on BOTH replicas.
			newPri.part.cfg.OnEnvelope = nil
			activeFol = nil
			newFol.part.SetRole(RolePrimary)
			clk.Advance(10 * time.Minute)

			drainedA := drainAllPointers(t, ctx, newPri.part, allDrainPtrs)
			drainedB := drainAllPointers(t, ctx, newFol.part, allDrainPtrs)

			totalDrained := 0
			for _, ptr := range allDrainPtrs {
				da := drainedA[ptr]
				db := drainedB[ptr]
				if len(da) != len(db) {
					t.Fatalf("drained count mismatch on ptr %+v: newPri=%d newFol=%d", ptr, len(da), len(db))
				}
				for i := range da {
					if da[i].itemKey != db[i].itemKey || da[i].gid != db[i].gid ||
						da[i].atMS != db[i].atMS || da[i].attempt != db[i].attempt ||
						!bytes.Equal(da[i].payload, db[i].payload) {
						t.Fatalf("drained item[%d] mismatch on ptr %+v:\n  A=(key=%x at=%d att=%d len=%d)\n  B=(key=%x at=%d att=%d len=%d)",
							i, ptr, da[i].itemKey, da[i].atMS, da[i].attempt, len(da[i].payload),
							db[i].itemKey, db[i].atMS, db[i].attempt, len(db[i].payload))
					}
				}
				totalDrained += len(da)
			}
			t.Logf("seed=%d parity PASS: walEnvelopes=%d totalDrained=%d followerColdReads=0 followerExactProbes=0",
				seed, len(walLog), totalDrained)
		})
	}
}

// TestQueueV2PostDrainResourceReturn runs sustained churn (2,400 jobs with 1.5 KiB
// payloads across hot + far-future cold, requeues with payload replacement,
// cancels, singletons, finalize-on-empty, and duplicate retries), drains all work
// to empty, runs normal production maintenance ticks (Checkpoint + RunMaintenanceGC),
// and asserts all disk, map, Arena, desc.Store, and checkpoint resources return
// to baseline zero.
func TestQueueV2PostDrainResourceReturn(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC))

	r := newTestReplica(t, 9201, clk, 72, 1, RolePrimary, func(c *Config) {
		c.ArenaMaxBytes = 512 << 10
		c.HotHeadMaxItems = 32
	})

	const totalJobs = 2400
	const payloadSize = 1536 // 1.5 KiB realistic payload
	rng := rand.New(rand.NewSource(9201))

	var allPtrs []queue.PointerKey
	for i := 0; i < 40; i++ {
		l4 := uint64(100)
		if i >= 20 {
			l4 = 200
		}
		allPtrs = append(allPtrs, makePtr(1, l4, uint64(i+1)))
	}
	allPtrs = append(allPtrs,
		queue.FinalizePointer(allPtrs[0].Scope),
		queue.FinalizePointer(allPtrs[20].Scope),
	)

	for i := 0; i < totalJobs; i++ {
		now := clk.NowMS()
		ptr := allPtrs[i%40]
		gid := makeGroupID(now, uint64(i+1))
		itemID := []byte(fmt.Sprintf("drain-job-%05d", i))
		atMS := now
		if i%2 == 0 {
			// Half of all jobs go direct-to-cold (far future > 60s).
			atMS = now + 120_000 + int64(i%5)*1000
		}
		req := queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  itemID,
			GroupID: gid,
			AtMS:    atMS,
			Payload: makeRealisticPayload(rng, fmt.Sprintf("job-%d:", i), payloadSize, payloadSize),
		}
		if i%12 == 0 {
			var sk [16]byte
			binary.BigEndian.PutUint64(sk[0:8], uint64(i/12+1))
			req.SingletonKeyHash = sk
			req.HasSingletonKey = true
			req.TrackSingleton = true
			req.FinalizeOnEmpty = true
		}
		resp, err := r.part.Enqueue(ctx, req)
		if err != nil {
			t.Fatalf("job %d Enqueue: %v", i, err)
		}

		// Commit-timeout duplicate retry on every 10th job.
		if i%10 == 0 {
			_, _ = r.part.Enqueue(ctx, req)
		}

		switch i % 8 {
		case 1:
			// CancelItem directly.
			if err := r.part.CancelItem(ctx, queue.CancelItemReq{
				Pointer: ptr, ItemIDHash: resp.ItemKey, GroupID: gid,
			}); err != nil {
				t.Fatalf("job %d CancelItem: %v", i, err)
			}
		case 2:
			// CancelGroup directly.
			if err := r.part.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gid}); err != nil {
				t.Fatalf("job %d CancelGroup: %v", i, err)
			}
		case 3:
			// Claim (advance briefly if hot) -> Requeue with ReplacePayload -> Claim -> Ack.
			if atMS == now {
				cl, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 10_000, ClientID: "w"})
				if err == nil && len(cl.Items) == 1 {
					_ = r.part.Requeue(ctx, RequeueReq{
						ItemKey:        cl.Items[0].ItemKey,
						Token:          cl.Items[0].Token,
						NewAtMS:        now + 120_000, // requeue into cold!
						ReplacePayload: true,
						Payload:        makeRealisticPayload(rng, fmt.Sprintf("repay-%d:", i), payloadSize, payloadSize),
						ClientID:       "w",
					})
				}
			}
		}

		if (i+1)%600 == 0 {
			if _, err := r.part.Checkpoint(ctx); err != nil {
				t.Fatalf("mid-churn Checkpoint(%d): %v", i+1, err)
			}
		}
	}

	// Exercise CancelPointer and BulkCancel on dedicated scopes before draining.
	pCancel := makePtr(1, 300, 999)
	gCancel := makeGroupID(clk.NowMS(), 999_001)
	if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: pCancel, ItemID: []byte("cancel-ptr-job"), GroupID: gCancel,
		AtMS: clk.NowMS() + 120_000, Payload: makeRealisticPayload(rng, "cp:", payloadSize, payloadSize),
	}); err != nil {
		t.Fatalf("enqueue cancel-ptr-job: %v", err)
	}
	if err := r.part.CancelPointer(ctx, pCancel); err != nil {
		t.Fatalf("CancelPointer: %v", err)
	}
	if err := r.part.BulkCancel(ctx, queue.BulkCancelReq{
		GroupScope: pCancel.Scope.L4, StartMS: 0, EndMS: clk.NowMS() + 60_000,
	}); err != nil {
		t.Fatalf("BulkCancel: %v", err)
	}

	// Drain ALL remaining work (including far-future direct-to-cold and FinalizeOnEmpty jobs).
	clk.Advance(10 * time.Minute)
	drained := drainAllPointers(t, ctx, r.part, allPtrs)
	// FinalizeOnEmpty jobs may be enqueued when the last run item is acked; drain finalize pointers again!
	drainedFin := drainAllPointers(t, ctx, r.part, allPtrs[40:])
	totalDrained := 0
	for _, v := range drained {
		totalDrained += len(v)
	}
	for _, v := range drainedFin {
		totalDrained += len(v)
	}

	if st := r.part.Stats(); st.HotItems != 0 || st.InProgItems != 0 {
		t.Fatalf("partition hot/inProg not empty after drain: %+v", st)
	}

	// Run normal production maintenance ticks: Checkpoint + RunMaintenanceGC + Checkpoint.
	// Advance clock past SealIdleAge so any open coldlog segments seal and recycle cleanly,
	// and CancelGroup/BulkCancel-masked segments are swept by RunMaintenanceGC.
	clk.Advance(2 * time.Minute)
	ckpt, err := r.part.Checkpoint(ctx)
	if err != nil {
		t.Fatalf("post-drain Checkpoint #1: %v", err)
	}
	for tick := 0; tick < 16; tick++ {
		clk.Advance(10 * time.Second)
		if _, err := r.cstore.RunMaintenanceGC(ctx, coldstore.MaintenanceGCConfig{
			RelocateLiveRatio:   0.99,
			MaxRelocateSegments: 8,
			SealIdleAge:         time.Second,
		}); err != nil {
			t.Fatalf("RunMaintenanceGC tick %d: %v", tick, err)
		}
		ds := r.cstore.DiskStats()
		if ds.SealedSegments == 0 && ds.ActiveSegments == 0 && ds.GarbageBytes == 0 {
			break
		}
	}
	// Run normal production Checkpoint ticks after GC sweeps: tick #1 flushes
	// GC manifest deletes, reconciles stale CancelGroup/BulkCancel ColdCount,
	// releases empty descriptors, and prunes superseded tombstones; tick #2
	// persists the compact constant-baseline checkpoint (< 512 B).
	clk.Advance(35 * time.Minute)
	r.part.seen.Prune(msToSec(clk.NowMS()))
	if _, err = r.part.Checkpoint(ctx); err != nil {
		t.Fatalf("post-drain Checkpoint #2: %v", err)
	}
	ckpt, err = r.part.Checkpoint(ctx)
	if err != nil {
		t.Fatalf("post-drain final Checkpoint: %v", err)
	}
	if st := r.part.Stats(); st.HotItems != 0 || st.ColdItems != 0 || st.InProgItems != 0 {
		t.Fatalf("partition not empty after drain + maintenance ticks: %+v disk=%+v csStats=%+v walFloor=%d manifests=%+v",
			st, r.cstore.DiskStats(), r.cstore.Stats(), r.cstore.WALReclaimFloor(), r.cstore.ListSegmentManifests())
	}

	// 1. Assert coldstore DiskStats returned to baseline (0 sealed segments, 0 garbage bytes).
	ds := r.cstore.DiskStats()
	if ds.SealedSegments != 0 || ds.GarbageBytes != 0 || ds.TotalSegmentBytes != 0 {
		t.Fatalf("coldstore DiskStats did not return to baseline after drain + RunMaintenanceGC: %+v", ds)
	}

	// 2. Assert ALL queue/v2 maps return to 0.
	r.part.tracker.mu.Lock()
	gPtrs := len(r.part.tracker.groupPtrs)
	pGroups := len(r.part.tracker.ptrGroups)
	sPtrs := len(r.part.tracker.scopePtrs)
	dCold := len(r.part.tracker.dirtyColdCancelQIDs)
	iCancels := len(r.part.tracker.itemCancels)
	gCancels := len(r.part.tracker.groupCancels)
	pCancels := len(r.part.tracker.pointerCancels)
	bCancels := len(r.part.tracker.bulkCancels)
	r.part.tracker.mu.Unlock()
	pCut := r.part.PendingCutSize()

	if gPtrs != 0 || pGroups != 0 || sPtrs != 0 || dCold != 0 || iCancels != 0 || pCut != 0 ||
		gCancels != 0 || pCancels != 0 || bCancels != 0 {
		t.Fatalf("tracker maps non-zero after drain: groupPtrs=%d ptrGroups=%d scopePtrs=%d dirtyCold=%d itemCancels=%d pendingCut=%d groupCancels=%d pointerCancels=%d bulkCancels=%d",
			gPtrs, pGroups, sPtrs, dCold, iCancels, pCut, gCancels, pCancels, bCancels)
	}
	if hintLen := r.part.itemPtrHint.Len(); hintLen != 0 {
		t.Fatalf("itemPtrHint leak after drain: len=%d", hintLen)
	}
	if ipLen := r.part.inProg.Len(); ipLen != 0 {
		t.Fatalf("inProg leak after drain: len=%d", ipLen)
	}

	r.part.runs.mu.RLock()
	runsLen := len(r.part.runs.runs)
	runItemsLen := len(r.part.runs.items)
	runByPtrLen := len(r.part.runs.byPtr)
	runByScopeLen := len(r.part.runs.byScopeL4)
	runLocksLen := len(r.part.runs.locks)
	runFinKeysLen := len(r.part.runs.finalizeKeys)
	r.part.runs.mu.RUnlock()
	if runsLen != 0 || runItemsLen != 0 || runByPtrLen != 0 || runByScopeLen != 0 || runLocksLen != 0 || runFinKeysLen != 0 {
		t.Fatalf("runs lifecycle map leak after drain: runs=%d items=%d byPtr=%d byScope=%d locks=%d finKeys=%d",
			runsLen, runItemsLen, runByPtrLen, runByScopeLen, runLocksLen, runFinKeysLen)
	}

	// 3. Assert Arena live bytes and desc.Store active count returned to 0.
	if ast := r.part.Arena().Stats(); ast.LiveBytes != 0 || ast.LiveItems != 0 {
		t.Fatalf("Arena did not return to 0 after drain: %+v", ast)
	}
	var descActive uint32
	for i := range r.part.stripes {
		r.part.stripes[i].mu.Lock()
		descActive += r.part.stripes[i].store.Len()
		r.part.stripes[i].mu.Unlock()
	}
	if descActive != 0 {
		t.Fatalf("desc.Store active descriptor count did not return to 0 after drain: active=%d", descActive)
	}

	// 4. Assert checkpoint file size returned to constant baseline (< 512 B).
	if len(ckpt.Data) >= 512 {
		t.Fatalf("checkpoint size did not return to constant baseline (< 512 B): got %d B", len(ckpt.Data))
	}

	t.Logf("post-drain resource return PASS (%d jobs churned, %d drained): diskSegs=%d garbageB=%d arenaLiveB=0 descActive=0 allMaps=0 ckptBytes=%dB",
		totalJobs, totalDrained, ds.SealedSegments+ds.ActiveSegments, ds.GarbageBytes, len(ckpt.Data))
}

// TestQueueV2PeriodicTickScalingSmallVsLargeN compares idle Checkpoint() and
// coldstore.RunMaintenanceGC() tick latency and disk writes at small N (1,000
// queues) vs large N (20,000 queues).
func TestQueueV2PeriodicTickScalingSmallVsLargeN(t *testing.T) {
	ctx := context.Background()

	type scalingResult struct {
		n           int
		ckptAvg     time.Duration
		ckptMax     time.Duration
		ckptWrites  uint64
		ckptBytes   uint64
		gcAvg       time.Duration
		gcMax       time.Duration
		gcWrites    uint64
		gcSegPreads uint64
		totalSegs   int
	}

	measure := func(n int, seed uint64) scalingResult {
		clk := sim.NewSimClock(time.Date(2026, 10, 3, 0, 0, 0, 0, time.UTC))
		rep := newCountingTestReplica(t, seed, clk, partition.PartitionID(80+n/1000), 64<<10, func(c *Config) {
			c.HotHeadMaxItems = 4
		})
		payload := bytes.Repeat([]byte("S"), 1024)
		now := clk.NowMS()

		// Populate N distinct queues (mix of hot + direct-to-cold).
		for i := 0; i < n; i++ {
			ptr := makePtr(1, uint64(1+i%64), uint64(i+1))
			atMS := now
			if i%2 == 0 {
				atMS = now + 120_000
			}
			if _, err := rep.part.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("scale-%d-%d", n, i)),
				AtMS:    atMS,
				Payload: payload,
			}); err != nil {
				t.Fatalf("N=%d Enqueue %d: %v", n, i, err)
			}
		}

		// Initial Checkpoint establishes quiescent baseline.
		if _, err := rep.part.Checkpoint(ctx); err != nil {
			t.Fatalf("N=%d initial Checkpoint: %v", n, err)
		}
		// One initial GC tick to settle any metadata.
		if _, err := rep.cstore.RunMaintenanceGC(ctx, coldstore.MaintenanceGCConfig{}); err != nil {
			t.Fatalf("N=%d initial RunMaintenanceGC: %v", n, err)
		}

		const ticks = 20

		// Measure idle Checkpoint() ticks.
		rep.wFS.pwriteCalls.Store(0)
		rep.wFS.pwriteBytes.Store(0)
		var ckptTotal, ckptMax time.Duration
		for i := 0; i < ticks; i++ {
			t0 := time.Now()
			if _, err := rep.part.Checkpoint(ctx); err != nil {
				t.Fatalf("N=%d idle Checkpoint %d: %v", n, i, err)
			}
			d := time.Since(t0)
			ckptTotal += d
			if d > ckptMax {
				ckptMax = d
			}
		}
		ckptWrites := rep.wFS.pwriteCalls.Load()
		ckptBytes := rep.wFS.pwriteBytes.Load()

		// Measure idle RunMaintenanceGC() ticks.
		rep.wFS.pwriteCalls.Store(0)
		rep.wFS.pwriteBytes.Store(0)
		rep.wFS.segPreads.Store(0)
		var gcTotal, gcMax time.Duration
		for i := 0; i < ticks; i++ {
			t0 := time.Now()
			if _, err := rep.cstore.RunMaintenanceGC(ctx, coldstore.MaintenanceGCConfig{}); err != nil {
				t.Fatalf("N=%d idle RunMaintenanceGC %d: %v", n, i, err)
			}
			d := time.Since(t0)
			gcTotal += d
			if d > gcMax {
				gcMax = d
			}
		}
		ds := rep.cstore.DiskStats()
		return scalingResult{
			n:           n,
			ckptAvg:     ckptTotal / ticks,
			ckptMax:     ckptMax,
			ckptWrites:  ckptWrites,
			ckptBytes:   ckptBytes,
			gcAvg:       gcTotal / ticks,
			gcMax:       gcMax,
			gcWrites:    rep.wFS.pwriteCalls.Load(),
			gcSegPreads: rep.wFS.segPreads.Load(),
			totalSegs:   ds.ActiveSegments + ds.SealedSegments,
		}
	}

	small := measure(1_000, 9301)
	large := measure(20_000, 9302)

	t.Logf("N=%d: idle Checkpoint avg=%v max=%v writes=%d bytes=%d | idle RunMaintenanceGC avg=%v max=%v writes=%d segPreads=%d segs=%d",
		small.n, small.ckptAvg, small.ckptMax, small.ckptWrites, small.ckptBytes,
		small.gcAvg, small.gcMax, small.gcWrites, small.gcSegPreads, small.totalSegs)
	t.Logf("N=%d: idle Checkpoint avg=%v max=%v writes=%d bytes=%d | idle RunMaintenanceGC avg=%v max=%v writes=%d segPreads=%d segs=%d",
		large.n, large.ckptAvg, large.ckptMax, large.ckptWrites, large.ckptBytes,
		large.gcAvg, large.gcMax, large.gcWrites, large.gcSegPreads, large.totalSegs)

	// Idle Checkpoint must write 0 bytes and stay O(1) (< 2 ms avg) even at 20k queues.
	if small.ckptWrites != 0 || small.ckptBytes != 0 {
		t.Fatalf("N=1000 idle Checkpoint wrote to disk: calls=%d bytes=%d", small.ckptWrites, small.ckptBytes)
	}
	if large.ckptWrites != 0 || large.ckptBytes != 0 {
		t.Fatalf("N=20000 idle Checkpoint wrote to disk: calls=%d bytes=%d", large.ckptWrites, large.ckptBytes)
	}
	if large.ckptAvg >= 2*time.Millisecond {
		t.Fatalf("N=20000 idle Checkpoint avg latency %v >= 2ms (must be O(1))", large.ckptAvg)
	}

	// Idle RunMaintenanceGC must perform 0 writes and 0 segment payload scans, staying bounded.
	if large.gcWrites != 0 || large.gcSegPreads != 0 {
		t.Fatalf("N=20000 idle RunMaintenanceGC performed unexpected I/O: writes=%d segPreads=%d",
			large.gcWrites, large.gcSegPreads)
	}
	if large.gcAvg >= 5*time.Millisecond {
		t.Fatalf("N=20000 idle RunMaintenanceGC avg latency %v >= 5ms (must stay bounded without full dataset scan)", large.gcAvg)
	}
}

// TestQueueV2MixedPartitionColdCancelAccounting verifies per-queue exact cold
// cancellation accounting when unrelated live cold jobs remain in the same
// partition or on the same pointer.
func TestQueueV2MixedPartitionColdCancelAccounting(t *testing.T) {
	t.Run("ExactMixedLogScenario", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 10, 4, 0, 0, 0, 0, time.UTC))

		r := newTestReplica(t, 9401, clk, 74, 1, RolePrimary, func(c *Config) {
			c.ArenaMaxBytes = 512 << 10
			c.HotHeadMaxItems = 32
		})

		const totalJobs = 2400
		const payloadSize = 1536
		rng := rand.New(rand.NewSource(9401))

		var allPtrs []queue.PointerKey
		for i := 0; i < 40; i++ {
			l4 := uint64(100)
			if i >= 20 {
				l4 = 200
			}
			allPtrs = append(allPtrs, makePtr(1, l4, uint64(i+1)))
		}
		allPtrs = append(allPtrs,
			queue.FinalizePointer(allPtrs[0].Scope),
			queue.FinalizePointer(allPtrs[20].Scope),
		)

		for i := 0; i < totalJobs; i++ {
			now := clk.NowMS()
			ptr := allPtrs[i%40]
			gid := makeGroupID(now, uint64(i+1))
			itemID := []byte(fmt.Sprintf("mixed-job-%05d", i))
			atMS := now
			if i%2 == 0 {
				atMS = now + 120_000 + int64(i%5)*1000
			}
			req := queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  itemID,
				GroupID: gid,
				AtMS:    atMS,
				Payload: makeRealisticPayload(rng, fmt.Sprintf("job-%d:", i), payloadSize, payloadSize),
			}
			if i%12 == 0 {
				var sk [16]byte
				binary.BigEndian.PutUint64(sk[0:8], uint64(i/12+1))
				req.SingletonKeyHash = sk
				req.HasSingletonKey = true
				req.TrackSingleton = true
				req.FinalizeOnEmpty = true
			}
			resp, err := r.part.Enqueue(ctx, req)
			if err != nil {
				t.Fatalf("job %d Enqueue: %v", i, err)
			}
			switch i % 8 {
			case 1:
				if err := r.part.CancelItem(ctx, queue.CancelItemReq{
					Pointer: ptr, ItemIDHash: resp.ItemKey, GroupID: gid,
				}); err != nil {
					t.Fatalf("job %d CancelItem: %v", i, err)
				}
			case 2:
				if err := r.part.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gid}); err != nil {
					t.Fatalf("job %d CancelGroup: %v", i, err)
				}
			}
		}

		// Drain all live work from the initial churn.
		clk.Advance(10 * time.Minute)
		_ = drainAllPointers(t, ctx, r.part, allPtrs)
		_ = drainAllPointers(t, ctx, r.part, allPtrs[40:])

		// Enqueue 1 unrelated future job due in 24 hours on a separate pointer.
		futurePtr := makePtr(77, 300, 998)
		futurePayload := makeRealisticPayload(rng, "still-live:", payloadSize, payloadSize)
		if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: futurePtr,
			ItemID:  []byte("still-live"),
			GroupID: makeGroupID(clk.NowMS(), 888001),
			AtMS:    clk.NowMS() + 86_400_000,
			Payload: futurePayload,
		}); err != nil {
			t.Fatalf("enqueue unrelated future job: %v", err)
		}

		// Run normal production maintenance ticks (Checkpoint + GC + Checkpoint).
		clk.Advance(2 * time.Minute)
		if _, err := r.part.Checkpoint(ctx); err != nil {
			t.Fatalf("Checkpoint #1: %v", err)
		}
		for tick := 0; tick < 16; tick++ {
			clk.Advance(10 * time.Second)
			if _, err := r.cstore.RunMaintenanceGC(ctx, coldstore.MaintenanceGCConfig{
				RelocateLiveRatio:   0.99,
				MaxRelocateSegments: 8,
				SealIdleAge:         time.Second,
			}); err != nil {
				t.Fatalf("RunMaintenanceGC tick %d: %v", tick, err)
			}
		}
		clk.Advance(35 * time.Minute)
		r.part.seen.Prune(msToSec(clk.NowMS()))
		if _, err := r.part.Checkpoint(ctx); err != nil {
			t.Fatalf("Checkpoint #2: %v", err)
		}

		st := r.part.Stats()
		qs := r.part.QueueStats()
		var descActive uint32
		for i := range r.part.stripes {
			r.part.stripes[i].mu.Lock()
			descActive += r.part.stripes[i].store.Len()
			r.part.stripes[i].mu.Unlock()
		}
		if st.HotItems != 0 || st.ColdItems != 1 || st.LivePointers != 1 || qs.BacklogSize != 1 || descActive != 1 {
			t.Fatalf("mixed partition accounting mismatch: stats=%+v backlog=%d descActive=%d", st, qs.BacklogSize, descActive)
		}
		if r.part.tracker.hasDirtyColdCancelQIDs() {
			t.Fatalf("dirtyColdCancelQIDs not empty after checkpoint")
		}
		for i := 2; i < 40; i += 8 {
			cl, err := r.part.ClaimBatch(ctx, ClaimBatchReq{
				Pointer: allPtrs[i], MaxItems: 64, LeaseTTLMS: 10_000, ClientID: "probe",
			})
			if err != nil || len(cl.Items) != 0 {
				t.Fatalf("canceled pointer %d unexpectedly returned items=%d err=%v", i, len(cl.Items), err)
			}
		}

		// Advance 24h and verify the 1 unrelated future job claims and delivers cleanly.
		clk.Advance(24 * time.Hour)
		cl, err := r.part.ClaimBatch(ctx, ClaimBatchReq{
			Pointer: futurePtr, MaxItems: 4, LeaseTTLMS: 10_000, ClientID: "future-worker",
		})
		if err != nil {
			t.Fatalf("ClaimBatch futurePtr: %v", err)
		}
		if len(cl.Items) != 1 || !bytes.Equal(cl.Items[0].Payload, futurePayload) {
			t.Fatalf("future job claim mismatch: count=%d payloadMatch=%v",
				len(cl.Items), len(cl.Items) == 1 && bytes.Equal(cl.Items[0].Payload, futurePayload))
		}
		if err := r.part.AckLease(ctx, AckLeaseReq{
			ItemKey: cl.Items[0].ItemKey, Token: cl.Items[0].Token, ClientID: "future-worker",
		}); err != nil {
			t.Fatalf("AckLease future job: %v", err)
		}
		if st2 := r.part.Stats(); st2.HotItems != 0 || st2.ColdItems != 0 || st2.LivePointers != 0 {
			t.Fatalf("expected completely empty partition after acking future job: %+v", st2)
		}
	})

	t.Run("SamePointerMixedLiveAndCanceled", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC))
		r := newTestReplica(t, 9402, clk, 75, 1, RolePrimary, nil)
		rng := rand.New(rand.NewSource(9402))
		ptr := makePtr(1, 501, 1)
		now := clk.NowMS()

		var canceledGroups [][16]byte
		for i := 0; i < 50; i++ {
			gid := makeGroupID(now, uint64(i+1))
			canceledGroups = append(canceledGroups, gid)
			if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("cancel-cold-%03d", i)),
				GroupID: gid,
				AtMS:    now + 120_000 + int64(i*10),
				Payload: makeRealisticPayload(rng, fmt.Sprintf("c-%d:", i), 1200, 1200),
			}); err != nil {
				t.Fatalf("enqueue canceled %d: %v", i, err)
			}
		}

		wantPayloads := make([][]byte, 3)
		for i := 0; i < 3; i++ {
			wantPayloads[i] = makeRealisticPayload(rng, fmt.Sprintf("live-%d:", i), 1200, 1200)
			if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("live-cold-%03d", i)),
				GroupID: makeGroupID(now, uint64(1000+i)),
				AtMS:    now + 130_000 + int64(i*100),
				Payload: wantPayloads[i],
			}); err != nil {
				t.Fatalf("enqueue live %d: %v", i, err)
			}
		}

		for _, gid := range canceledGroups {
			if err := r.part.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gid}); err != nil {
				t.Fatalf("CancelGroup: %v", err)
			}
		}

		if _, err := r.part.Checkpoint(ctx); err != nil {
			t.Fatalf("Checkpoint: %v", err)
		}

		st := r.part.Stats()
		qs := r.part.QueueStats()
		if st.ColdItems != 3 || st.LivePointers != 1 || qs.BacklogSize != 3 {
			t.Fatalf("same-pointer mixed accounting mismatch: stats=%+v backlog=%d", st, qs.BacklogSize)
		}
		if r.part.tracker.hasDirtyColdCancelQIDs() {
			t.Fatalf("dirtyColdCancelQIDs should be cleared after Checkpoint")
		}

		clk.Advance(5 * time.Minute)
		cl, err := r.part.ClaimBatch(ctx, ClaimBatchReq{
			Pointer: ptr, MaxItems: 10, LeaseTTLMS: 10_000, ClientID: "worker",
		})
		if err != nil {
			t.Fatalf("ClaimBatch: %v", err)
		}
		if len(cl.Items) != 3 {
			t.Fatalf("expected 3 live items, got %d", len(cl.Items))
		}
		for i, it := range cl.Items {
			if !bytes.Equal(it.Payload, wantPayloads[i]) {
				t.Fatalf("item %d payload mismatch", i)
			}
			if err := r.part.AckLease(ctx, AckLeaseReq{
				ItemKey: it.ItemKey, Token: it.Token, ClientID: "worker",
			}); err != nil {
				t.Fatalf("AckLease %d: %v", i, err)
			}
		}
		if st2 := r.part.Stats(); st2.ColdItems != 0 || st2.LivePointers != 0 {
			t.Fatalf("expected empty after draining 3 live items: %+v", st2)
		}
	})

	t.Run("SamePointerMixedWithInProgAndProvisional", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 10, 6, 0, 0, 0, 0, time.UTC))
		r := newTestReplica(t, 9403, clk, 76, 1, RolePrimary, nil)
		ptr := makePtr(1, 502, 1)
		now := clk.NowMS()

		// 4 live items (earliest) + 20 group-canceled items (later).
		for i := 0; i < 4; i++ {
			if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("live-%d", i)),
				GroupID: makeGroupID(now, uint64(500+i)),
				AtMS:    now + 120_000 + int64(i*10),
				Payload: []byte(fmt.Sprintf("payload-live-%d", i)),
			}); err != nil {
				t.Fatalf("enqueue live %d: %v", i, err)
			}
		}
		var cancelGIDs [][16]byte
		for i := 0; i < 20; i++ {
			gid := makeGroupID(now, uint64(700+i))
			cancelGIDs = append(cancelGIDs, gid)
			if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("canc-%d", i)),
				GroupID: gid,
				AtMS:    now + 130_000 + int64(i*10),
				Payload: []byte(fmt.Sprintf("payload-canc-%d", i)),
			}); err != nil {
				t.Fatalf("enqueue canc %d: %v", i, err)
			}
		}

		// Advance clock so all cold items are due; claim 1 confirmed + 1 provisional.
		clk.Advance(5 * time.Minute)
		confCl, err := r.part.ClaimBatch(ctx, ClaimBatchReq{
			Pointer: ptr, MaxItems: 1, LeaseTTLMS: 30_000, ClientID: "c1",
		})
		if err != nil || len(confCl.Items) != 1 {
			t.Fatalf("confirmed claim failed: len=%d err=%v", len(confCl.Items), err)
		}
		provCl, err := r.part.ClaimBatch(ctx, ClaimBatchReq{
			Pointer: ptr, MaxItems: 1, LeaseTTLMS: 30_000, Provisional: true, ClientID: "p1",
		})
		if err != nil || len(provCl.Items) != 1 {
			t.Fatalf("provisional claim failed: len=%d err=%v", len(provCl.Items), err)
		}

		for _, gid := range cancelGIDs {
			if err := r.part.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gid}); err != nil {
				t.Fatalf("CancelGroup: %v", err)
			}
		}

		if _, err := r.part.Checkpoint(ctx); err != nil {
			t.Fatalf("Checkpoint: %v", err)
		}

		// Descriptor ColdCount includes the 2 unleased + 1 provisional = 3
		// (excludes the 1 confirmed inProg). QueueStats subtracts provisional -> 2.
		st := r.part.Stats()
		qs := r.part.QueueStats()
		if st.ColdItems != 3 || st.InProgItems != 1 || st.ProvisionalItems != 1 {
			t.Fatalf("unexpected Stats with active inProg+prov: %+v", st)
		}
		if qs.ColdItemCount != 2 || qs.InProgCount != 2 || qs.BacklogSize != 2 {
			t.Fatalf("unexpected QueueStats with active inProg+prov: %+v", qs)
		}

		// Confirm provisional lease, ack both leases, then drain the remaining 2 items.
		confResp, err := r.part.ConfirmLease(ctx, ConfirmLeaseReq{
			ItemKey: provCl.Items[0].ItemKey, Token: provCl.Items[0].Token, LeaseTTLMS: 30_000, ClientID: "p1",
		})
		if err != nil {
			t.Fatalf("ConfirmLease after reconcile: %v", err)
		}
		if err := r.part.AckLease(ctx, AckLeaseReq{
			ItemKey: confCl.Items[0].ItemKey, Token: confCl.Items[0].Token, ClientID: "c1",
		}); err != nil {
			t.Fatalf("AckLease confirmed: %v", err)
		}
		if err := r.part.AckLease(ctx, AckLeaseReq{
			ItemKey: provCl.Items[0].ItemKey, Token: confResp.Token, ClientID: "p1",
		}); err != nil {
			t.Fatalf("AckLease promoted prov: %v", err)
		}
		remCl, err := r.part.ClaimBatch(ctx, ClaimBatchReq{
			Pointer: ptr, MaxItems: 10, LeaseTTLMS: 30_000, ClientID: "c2",
		})
		if err != nil || len(remCl.Items) != 2 {
			t.Fatalf("expected 2 remaining live items, got %d err=%v", len(remCl.Items), err)
		}
		for _, it := range remCl.Items {
			if err := r.part.AckLease(ctx, AckLeaseReq{
				ItemKey: it.ItemKey, Token: it.Token, ClientID: "c2",
			}); err != nil {
				t.Fatalf("AckLease remaining: %v", err)
			}
		}
		if st2 := r.part.Stats(); st2.ColdItems != 0 || st2.InProgItems != 0 || st2.LivePointers != 0 {
			t.Fatalf("expected empty after draining all 4 live items: %+v", st2)
		}
	})

	t.Run("TimeWindowedBulkCancelMixedColdPointer", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 10, 7, 0, 0, 0, 0, time.UTC))
		r := newTestReplica(t, 9404, clk, 77, 1, RolePrimary, nil)
		ptr := makePtr(1, 503, 1)
		now := clk.NowMS()

		// 20 items inside [now, now+5000] and 4 items outside at now+20_000.
		for i := 0; i < 20; i++ {
			if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("bc-in-%03d", i)),
				GroupID: makeGroupID(now+int64(i*100), uint64(i+1)),
				AtMS:    now + 120_000 + int64(i*10),
				Payload: []byte(fmt.Sprintf("in-%d", i)),
			}); err != nil {
				t.Fatalf("enqueue in %d: %v", i, err)
			}
		}
		for i := 0; i < 4; i++ {
			if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("bc-out-%03d", i)),
				GroupID: makeGroupID(now+20_000+int64(i*100), uint64(100+i)),
				AtMS:    now + 140_000 + int64(i*10),
				Payload: []byte(fmt.Sprintf("out-%d", i)),
			}); err != nil {
				t.Fatalf("enqueue out %d: %v", i, err)
			}
		}

		if err := r.part.BulkCancel(ctx, queue.BulkCancelReq{
			GroupScope: ptr.Scope.L4,
			StartMS:    now,
			EndMS:      now + 5_000,
		}); err != nil {
			t.Fatalf("BulkCancel: %v", err)
		}
		if _, err := r.part.Checkpoint(ctx); err != nil {
			t.Fatalf("Checkpoint: %v", err)
		}
		if st := r.part.Stats(); st.ColdItems != 4 || st.LivePointers != 1 {
			t.Fatalf("expected 4 surviving cold items after time-windowed BulkCancel + Checkpoint, got %+v", st)
		}

		clk.Advance(5 * time.Minute)
		cl, err := r.part.ClaimBatch(ctx, ClaimBatchReq{
			Pointer: ptr, MaxItems: 10, LeaseTTLMS: 30_000, ClientID: "bc-worker",
		})
		if err != nil || len(cl.Items) != 4 {
			t.Fatalf("expected 4 surviving items, got %d err=%v", len(cl.Items), err)
		}
		for _, it := range cl.Items {
			if err := r.part.AckLease(ctx, AckLeaseReq{
				ItemKey: it.ItemKey, Token: it.Token, ClientID: "bc-worker",
			}); err != nil {
				t.Fatalf("AckLease: %v", err)
			}
		}
		if st := r.part.Stats(); st.ColdItems != 0 || st.LivePointers != 0 {
			t.Fatalf("expected empty after drain: %+v", st)
		}
	})
}

// TestQueueV2CompactTrackerStoreInlineAndOverflow exercises single-entry inline
// storage, overflow promotion, overflow nil-cleanup, and post-drain zeroing on
// trackerStore's groupPtrs, ptrGroups, and scopePtrs.
func TestQueueV2CompactTrackerStoreInlineAndOverflow(t *testing.T) {
	tr := newTrackerStore()
	scope := makePtr(1, 700, 1).Scope.L4
	g1 := makeGroupID(1_000, 1)
	g2 := makeGroupID(2_000, 2)
	g3 := makeGroupID(3_000, 3)

	q1 := packQID(1, (uint64(1)<<8)|1)
	q2 := packQID(2, (uint64(2)<<8)|2)
	q3 := packQID(3, (uint64(3)<<8)|3)

	// Singleton insert allocates zero overflow maps.
	if !tr.addGroupItem(q1, scope, g1) {
		t.Fatalf("expected addedNew=true on first insert")
	}
	if tr.groupPtrs[g1].overflow != nil || tr.ptrGroups[q1].overflow != nil || tr.scopePtrs[scope].overflow != nil {
		t.Fatalf("singleton entries must keep overflow maps nil")
	}
	// Refcount increment on same (g1, q1) keeps overflow nil.
	if tr.addGroupItem(q1, scope, g1) {
		t.Fatalf("expected addedNew=false on duplicate (g1, q1)")
	}
	if tr.groupPtrCountFor(g1, q1) != 2 || tr.groupPtrs[g1].overflow != nil {
		t.Fatalf("expected count=2 with nil overflow, got count=%d ovf=%v", tr.groupPtrCountFor(g1, q1), tr.groupPtrs[g1].overflow)
	}

	// Spill into overflow on all three maps.
	tr.addGroupItem(q2, scope, g1)
	tr.addGroupItem(q3, scope, g1)
	tr.addGroupItem(q1, scope, g2)
	tr.addGroupItem(q1, scope, g3)
	if len(tr.qidsForGroup(g1)) != 3 || len(tr.qidsForScope(scope)) != 3 {
		t.Fatalf("unexpected fanout counts: group=%d scope=%d", len(tr.qidsForGroup(g1)), len(tr.qidsForScope(scope)))
	}

	// Removing firstQID promotes from overflow and clears overflow when down to 1.
	tr.removeGroupItem(q1, g1)
	if tr.groupPtrCountFor(g1, q1) != 1 {
		t.Fatalf("expected refcount decrement 2->1, got %d", tr.groupPtrCountFor(g1, q1))
	}
	tr.removeGroupItem(q1, g1)
	if tr.groupPtrCountFor(g1, q1) != 0 || len(tr.qidsForGroup(g1)) != 2 {
		t.Fatalf("expected q1 removed from g1, count=%d total=%d", tr.groupPtrCountFor(g1, q1), len(tr.qidsForGroup(g1)))
	}
	tr.removeGroupItem(q2, g1)
	if tr.groupPtrs[g1].overflow != nil || tr.groupPtrCountFor(g1, q3) != 1 {
		t.Fatalf("expected overflow nil after shrinking to 1, ovf=%v q3=%d", tr.groupPtrs[g1].overflow, tr.groupPtrCountFor(g1, q3))
	}

	// Bulk-cancel time window [1500, 2500] removes only g2 from q1, promoting/keeping g3.
	tr.removeGroupsMatchingBulkCancel(q1, 1500, 2500)
	if tr.groupPtrCountFor(g2, q1) != 0 || tr.groupPtrCountFor(g3, q1) != 1 {
		t.Fatalf("unexpected bulk cancel filter result: g2=%d g3=%d", tr.groupPtrCountFor(g2, q1), tr.groupPtrCountFor(g3, q1))
	}
	if tr.ptrGroups[q1].overflow != nil {
		t.Fatalf("ptrGroups[q1].overflow should be nil after shrinking to 1")
	}

	// Release all pointers and verify all maps return to 0.
	tr.releasePointer(q1, scope)
	tr.releasePointer(q2, scope)
	tr.releasePointer(q3, scope)
	if len(tr.groupPtrs) != 0 || len(tr.ptrGroups) != 0 || len(tr.scopePtrs) != 0 {
		t.Fatalf("expected all maps empty after releasePointer: groupPtrs=%d ptrGroups=%d scopePtrs=%d",
			len(tr.groupPtrs), len(tr.ptrGroups), len(tr.scopePtrs))
	}
}

// TestQueueV2ColdClaimExpandingScanMemoizesCanceledPrefix verifies that a cold
// pointer with a large time-windowed BulkCancel prefix ahead of live items
// delivers the live items in exact order without quadratic re-reads of the
// canceled prefix.
func TestQueueV2ColdClaimExpandingScanMemoizesCanceledPrefix(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 10, 8, 0, 0, 0, 0, time.UTC))
	r := newTestReplica(t, 9405, clk, 78, 1, RolePrimary, nil)
	ptr := makePtr(1, 504, 1)
	now := clk.NowMS()

	const canceledPrefix = 200
	const liveTail = 5

	for i := 0; i < canceledPrefix; i++ {
		if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("prefix-canc-%04d", i)),
			GroupID: makeGroupID(now+int64(i), uint64(i+1)),
			AtMS:    now + 120_000 + int64(i),
			Payload: bytes.Repeat([]byte("X"), 1200),
		}); err != nil {
			t.Fatalf("enqueue canceled %d: %v", i, err)
		}
	}
	for i := 0; i < liveTail; i++ {
		if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("tail-live-%04d", i)),
			GroupID: makeGroupID(now+10_000+int64(i), uint64(10_000+i)),
			AtMS:    now + 120_000 + int64(canceledPrefix+i),
			Payload: []byte(fmt.Sprintf("live-payload-%d", i)),
		}); err != nil {
			t.Fatalf("enqueue live %d: %v", i, err)
		}
	}

	if err := r.part.BulkCancel(ctx, queue.BulkCancelReq{
		GroupScope: ptr.Scope.L4,
		StartMS:    now,
		EndMS:      now + 5_000,
	}); err != nil {
		t.Fatalf("BulkCancel: %v", err)
	}

	clk.Advance(5 * time.Minute)
	cl, err := r.part.ClaimBatch(ctx, ClaimBatchReq{
		Pointer: ptr, MaxItems: liveTail, LeaseTTLMS: 30_000, ClientID: "scan-worker",
	})
	if err != nil {
		t.Fatalf("ClaimBatch: %v", err)
	}
	if len(cl.Items) != liveTail {
		t.Fatalf("expected %d live items, got %d", liveTail, len(cl.Items))
	}
	for i, it := range cl.Items {
		want := fmt.Sprintf("live-payload-%d", i)
		if string(it.Payload) != want {
			t.Fatalf("item %d payload=%q want %q", i, string(it.Payload), want)
		}
	}
}
