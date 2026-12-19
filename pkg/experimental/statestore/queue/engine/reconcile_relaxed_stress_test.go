package engine

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

// stressJob is one job that the client knows is live.
type stressJob struct {
	id     string
	ptr    queue.PointerKey
	leased bool
	token  uint64
}

// stressRun is one FinalizeOnEmpty run.  one worker goroutine owns it, so its
// fields need no lock.  live contains every job whose enqueue returned and
// whose ack or cancel did not start.  a job is created only as a CommitLease
// successor of a live job, so live is never empty before the run is done, and
// F must not exist while live is not empty.
type stressRun struct {
	sc    queue.ScopePath
	ptrs  []queue.PointerKey
	runID [16]byte
	live  map[queue.ItemKey]*stressJob
	acked []string
	// canceled contains canceled ItemIDs.  an item tombstone blocks a new
	// enqueue of them, so they are not used again.
	canceled []string
	nextID   int
	done     bool
	started  bool
	// revived and phantom count, by ItemID, the acks that made an acked job
	// live again and the AddMissing records that counted it again.
	revived map[string]int
	phantom map[string]int
}

type relaxedStress struct {
	t      *testing.T
	h      *reconcileHarness
	ctx    context.Context
	failMu sync.Mutex
	fails  []string

	// revive lets a successor reuse an acked ItemID of its run.
	revive bool

	phantoms     atomic.Int64
	revivals     atomic.Int64
	earlyFChecks atomic.Int64
	finalized    atomic.Int64
	extraF       atomic.Int64
	runSeq       atomic.Uint64
}

func (s *relaxedStress) fail(format string, args ...any) {
	s.failMu.Lock()
	defer s.failMu.Unlock()
	if len(s.fails) < 32 {
		s.fails = append(s.fails, fmt.Sprintf(format, args...))
	}
}

func (s *relaxedStress) failed() bool {
	s.failMu.Lock()
	defer s.failMu.Unlock()
	return len(s.fails) > 0
}

// newRun starts a FinalizeOnEmpty run.  its Start job is leased.
func (s *relaxedStress) newRun() (*stressRun, error) {
	n := s.runSeq.Add(1)
	sc := makeFullScope(7000+n, 1, 1, 70_000+n)
	r := &stressRun{
		sc:      sc,
		runID:   makeGroupIDWithTS(s.h.clk.NowMS(), 7000+n),
		live:    make(map[queue.ItemKey]*stressJob),
		revived: make(map[string]int),
		phantom: make(map[string]int),
	}
	seen := map[uint8]bool{}
	for bucket := uint64(1); len(r.ptrs) < 3 && bucket < 4096; bucket++ {
		p := makeRunTestPtr(sc, bucket)
		if !seen[p.StripeIndex()] {
			seen[p.StripeIndex()] = true
			r.ptrs = append(r.ptrs, p)
		}
	}
	tbl := s.h.leader
	id := fmt.Sprintf("st-%d-start", n)
	resp, err := tbl.Enqueue(s.ctx, queue.EnqueueReq{
		Pointer:         r.ptrs[0],
		ItemID:          []byte(id),
		GroupID:         r.runID,
		AtMS:            s.h.clk.NowMS(),
		Payload:         []byte("start"),
		FinalizeOnEmpty: true,
	})
	if err != nil {
		return nil, fmt.Errorf("Enqueue start: %w", err)
	}
	cl, err := tbl.ClaimBatch(s.ctx, queue.ClaimBatchReq{
		Pointer:     r.ptrs[0],
		MaxItems:    1,
		Provisional: true,
		LeaseTTLMS:  600_000,
		ClientID:    "w1",
	})
	if err != nil || len(cl.Items) != 1 {
		return nil, fmt.Errorf("ClaimBatch start: items=%d err=%v", len(cl.Items), err)
	}
	if err := tbl.ConfirmLease(s.ctx, queue.ConfirmLeaseReq{
		ItemIDHash: resp.ItemIDHash,
		LeaseToken: cl.Items[0].LeaseToken,
		LeaseTTLMS: 600_000,
		ClientID:   "w1",
	}); err != nil {
		return nil, fmt.Errorf("ConfirmLease start: %w", err)
	}
	r.live[resp.ItemIDHash] = &stressJob{
		id:     id,
		ptr:    r.ptrs[0],
		leased: true,
		token:  cl.Items[0].LeaseToken,
	}
	r.started = true
	return r, nil
}

func (s *relaxedStress) pickJob(rng *rand.Rand, r *stressRun, leased bool) (queue.ItemKey, *stressJob, bool) {
	var keys []queue.ItemKey
	for k, j := range r.live {
		if j.leased == leased {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return queue.ItemKey{}, nil, false
	}
	// map order is random, so sort by id for a seed-stable pick.
	sort.Slice(keys, func(a, b int) bool { return r.live[keys[a]].id < r.live[keys[b]].id })
	k := keys[rng.Intn(len(keys))]
	return k, r.live[k], true
}

// successorID returns a new ItemID, or an acked ItemID of the run that is not
// live, which makes an acked job live again.
func (s *relaxedStress) successorID(rng *rand.Rand, r *stressRun) string {
	// acked never contains a canceled ItemID.  an acked ItemID can be in acked
	// more than once.
	if s.revive && len(r.acked) > 0 && rng.Intn(3) == 0 {
		id := r.acked[rng.Intn(len(r.acked))]
		if _, live := r.live[queue.HashItemID([]byte(id))]; !live {
			s.revivals.Add(1)
			r.revived[id]++
			return id
		}
	}
	r.nextID++
	return fmt.Sprintf("st-%x-%d", r.runID[8:], r.nextID)
}

// checkCounted reports a live job that the run tracker does not count.  the
// enqueue of every live job applied before its call returned.
func (s *relaxedStress) checkCounted(r *stressRun, where string) {
	for k, j := range r.live {
		v, tracked, counted, err := trackedRunState(s.h.leader, r.runID, k)
		if err != nil {
			s.fail("%s: trackedRunState: %v", where, err)
			return
		}
		if !counted {
			tableLive, lErr := s.h.leader.jobLive(k)
			s.fail("%s: run %x: live job %s is not counted on the leader, revived=%d phantoms=%d leased=%v ptr=%d tableLive=%v err=%v run=%d/%v/%v tracked=%v",
				where, r.runID, j.id, r.revived[j.id], r.phantom[j.id], j.leased, j.ptr.BucketID, tableLive, lErr, v.NormalJobs, v.Finalizing, v.FinalizeOnEmpty, tracked)
		}
	}
}

// tryClaimF claims F of r.  F while a job is live is an early finalize.  a
// legit F is acked and ends the run.
func (s *relaxedStress) tryClaimF(r *stressRun) error {
	s.earlyFChecks.Add(1)
	tbl := s.h.leader
	cl, err := tbl.ClaimBatch(s.ctx, queue.ClaimBatchReq{
		Pointer:    queue.FinalizePointer(r.sc),
		MaxItems:   1,
		LeaseTTLMS: 600_000,
		ClientID:   "w1",
	})
	if err != nil {
		return fmt.Errorf("ClaimBatch F: %w", err)
	}
	if len(cl.Items) == 0 {
		return nil
	}
	if len(r.live) > 0 {
		resp, iErr := tbl.InspectTrackedRun(r.sc.L4, r.runID)
		var ids []string
		for _, j := range r.live {
			ids = append(ids, j.id)
		}
		s.fail("run %x: F is claimed while jobs %v are live, InspectTrackedRun=%+v err=%v", r.runID, ids, resp, iErr)
		r.done = true
		return nil
	}
	if err := tbl.AckLease(s.ctx, queue.AckLeaseReq{
		ItemIDHash: cl.Items[0].ItemIDHash,
		LeaseToken: cl.Items[0].LeaseToken,
		ClientID:   "w1",
	}); err != nil {
		return fmt.Errorf("AckLease F: %w", err)
	}
	s.finalized.Add(1)
	// an AddMissing record that applies while F is live sets
	// SawEnqueueWhileFinalizing, so the F ack enqueues another F and the run
	// stays tracked.  the run is done when it is not tracked.
	_, tracked, _, err := trackedRunState(tbl, r.runID, queue.ItemKey{})
	if err != nil {
		return err
	}
	if tracked {
		s.extraF.Add(1)
		return nil
	}
	r.done = true
	return nil
}

// injectPhantom stages the AddMissing record that the AddMissing race stages,
// which counts an acked job of r again.
func (s *relaxedStress) injectPhantom(rng *rand.Rand, r *stressRun, id string) error {
	if id == "" {
		gone := append(append([]string(nil), r.acked...), r.canceled...)
		if len(gone) == 0 {
			return nil
		}
		id = gone[rng.Intn(len(gone))]
	}
	key := queue.HashItemID([]byte(id))
	if _, live := r.live[key]; live {
		return nil
	}
	ptr := r.ptrs[rng.Intn(len(r.ptrs))]
	s.phantoms.Add(1)
	r.phantom[id]++
	return s.h.leader.stageReconcileRecord(s.ctx, Mutation{
		Op:            OpReconcileRun,
		ReconcileKind: ReconcileKindAddMissing,
		GroupID:       r.runID,
		Pointer:       queue.FinalizePointer(r.sc),
		NowMS:         s.h.clk.NowMS(),
		Payload: encodeReconcileAdds([]reconcileAdd{{
			Key:     key,
			PtrHash: ptr.PointerHash(),
		}}),
	})
}

// step runs one random client operation on r.
func (s *relaxedStress) step(rng *rand.Rand, r *stressRun) error {
	tbl := s.h.leader
	switch op := rng.Intn(100); {
	case op < 20:
		ptr := r.ptrs[rng.Intn(len(r.ptrs))]
		cl, err := tbl.ClaimBatch(s.ctx, queue.ClaimBatchReq{
			Pointer:    ptr,
			MaxItems:   1 + rng.Intn(2),
			LeaseTTLMS: 600_000,
			ClientID:   "w1",
		})
		if err != nil {
			return fmt.Errorf("ClaimBatch: %w", err)
		}
		for _, it := range cl.Items {
			j, ok := r.live[it.ItemIDHash]
			if !ok {
				return fmt.Errorf("claimed job %s that is not live", it.ItemID)
			}
			j.leased = true
			j.token = it.LeaseToken
			j.ptr = it.Pointer
		}
	case op < 60:
		k, j, ok := s.pickJob(rng, r, true)
		if !ok {
			return nil
		}
		nNext := rng.Intn(4)
		if len(r.live) >= 6 {
			nNext = rng.Intn(2)
		}
		if len(r.live) == 1 && rng.Intn(4) != 0 && nNext == 0 {
			nNext = 1
		}
		// phantomFirst counts an acked job again with an AddMissing record,
		// and then makes the same job live again as a successor.  a reconcile
		// pass that confirms the false count before the successor applies
		// stages DropMissing for it.
		var phantomFirst string
		if s.revive && nNext > 0 && len(r.acked) > 0 && rng.Intn(3) == 0 {
			id := r.acked[rng.Intn(len(r.acked))]
			if _, live := r.live[queue.HashItemID([]byte(id))]; !live && id != j.id {
				if err := s.injectPhantom(rng, r, id); err != nil {
					return err
				}
				phantomFirst = id
				s.revivals.Add(1)
				r.revived[id]++
			}
		}
		var next []queue.EnqueueReq
		var nextJobs []*stressJob
		seen := map[string]bool{}
		for i := 0; i < nNext; i++ {
			id := s.successorID(rng, r)
			if i == 0 && phantomFirst != "" {
				id = phantomFirst
			}
			if seen[id] || id == j.id {
				continue
			}
			seen[id] = true
			ptr := r.ptrs[rng.Intn(len(r.ptrs))]
			next = append(next, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(id),
				GroupID: r.runID,
				AtMS:    s.h.clk.NowMS(),
				Payload: []byte("step"),
			})
			nextJobs = append(nextJobs, &stressJob{
				id:  id,
				ptr: ptr,
			})
		}
		delete(r.live, k)
		resps, err := tbl.CommitLease(s.ctx, queue.CommitLeaseReq{
			Ack: queue.AckLeaseReq{
				ItemIDHash: k,
				LeaseToken: j.token,
				ClientID:   "w1",
			},
			Next: next,
		})
		if err != nil {
			return fmt.Errorf("CommitLease %s with %d successors: %w", j.id, len(next), err)
		}
		r.acked = append(r.acked, j.id)
		for i, resp := range resps {
			r.live[resp.ItemIDHash] = nextJobs[i]
		}
	case op < 68:
		k, j, ok := s.pickJob(rng, r, true)
		if !ok {
			return nil
		}
		ptr := r.ptrs[rng.Intn(len(r.ptrs))]
		if err := tbl.Requeue(s.ctx, queue.RequeueReq{
			ItemIDHash: k,
			LeaseToken: j.token,
			NewAtMS:    s.h.clk.NowMS(),
			NewPointer: &ptr,
			ClientID:   "w1",
		}); err != nil {
			return fmt.Errorf("Requeue %s: %w", j.id, err)
		}
		j.leased = false
		j.token = 0
		j.ptr = ptr
	case op < 72:
		// cancel a queued job when the run keeps another live job.
		if len(r.live) < 2 {
			return nil
		}
		k, j, ok := s.pickJob(rng, r, false)
		if !ok {
			return nil
		}
		delete(r.live, k)
		if err := tbl.CancelItem(s.ctx, queue.CancelItemReq{
			Pointer:    j.ptr,
			ItemIDHash: k,
			GroupID:    r.runID,
		}); err != nil {
			return fmt.Errorf("CancelItem %s: %w", j.id, err)
		}
		r.canceled = append(r.canceled, j.id)
		kept := r.acked[:0]
		for _, id := range r.acked {
			if id != j.id {
				kept = append(kept, id)
			}
		}
		r.acked = kept
	case op < 85:
		return s.injectPhantom(rng, r, "")
	default:
		return s.tryClaimF(r)
	}
	return nil
}

// checkBarrier replicates and checks both replicas with no writes in
// progress.  every live job is counted, and the trackers are equal.
func (s *relaxedStress) checkBarrier(runs []*stressRun, where string) {
	s.h.replicate()
	fol := s.h.fol.Table()
	for _, r := range runs {
		if r.done {
			continue
		}
		for k, j := range r.live {
			for name, tbl := range s.h.replicas() {
				_, _, counted, err := trackedRunState(tbl, r.runID, k)
				if err != nil || !counted {
					s.fail("%s: run %x: live job %s is not counted on the %s, err=%v", where, r.runID, j.id, name, err)
				}
			}
		}
	}
	if !RunTrackerSnapshotsEqual(s.h.leader.RunTrackerSnapshot(), fol.RunTrackerSnapshot()) {
		s.fail("%s: leader and follower trackers differ", where)
	}
	if err := fol.LastApplyError(); err != nil {
		s.fail("%s: follower LastApplyError: %v", where, err)
	}
}

func relaxedStressSeeds(t *testing.T) []int64 {
	seeds := []int64{1, 2, 3, 4}
	if v := os.Getenv("RECONCILE_RELAXED_SEEDS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			t.Fatalf("RECONCILE_RELAXED_SEEDS: %v", err)
		}
		base := time.Now().UnixNano()
		for i := 0; i < n; i++ {
			seeds = append(seeds, base+int64(i))
		}
	}
	return seeds
}

// P1, P2 and P4 under load.  workers drive FinalizeOnEmpty runs with claims,
// acks with successors, requeues to other stripes, cancels, and AddMissing
// records that count acked or canceled jobs again.  successors always get new
// ItemIDs.
// a reconcile goroutine and a spill goroutine run at the same time.  after
// every step each live job must be counted, and F must not exist while a job
// is live.  at each barrier the follower must agree.  at the end every run
// must finalize within a bounded number of passes, and both replicas must
// pass CheckRunTrackerAgainstTable.
func TestReconcileRelaxed_Stress(t *testing.T) {
	for _, seed := range relaxedStressSeeds(t) {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			runRelaxedStress(t, seed, false)
		})
	}
}

// the same load, and a successor can reuse an acked ItemID of its run.  this
// is the revival that TestReconcileRelaxed_DropMissingUndercountsCommitLeaseSuccessor
// plays by hand.
func TestReconcileRelaxed_StressWithRevival(t *testing.T) {
	for _, seed := range relaxedStressSeeds(t) {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			runRelaxedStress(t, seed, true)
		})
	}
}

func runRelaxedStress(t *testing.T, seed int64, revive bool) {
	const (
		workers        = 4
		runsPerWorker  = 2
		stepsPerRound  = 300
		maxDrainPasses = 4
	)
	// the race detector makes each round about 50 times slower.
	rounds := 30
	if reconcileRaceEnabled {
		rounds = 3
	}
	ctx := context.Background()
	h := newReconcileHarness(t)
	s := &relaxedStress{
		t:      t,
		h:      h,
		ctx:    ctx,
		revive: revive,
	}
	owned := make([][]*stressRun, workers)
	for w := range owned {
		for i := 0; i < runsPerWorker; i++ {
			r, err := s.newRun()
			if err != nil {
				t.Fatal(err)
			}
			owned[w] = append(owned[w], r)
		}
	}
	allRuns := func() []*stressRun {
		var out []*stressRun
		for _, rs := range owned {
			out = append(out, rs...)
		}
		return out
	}

	var passes, coldSeen atomic.Int64
	for round := 0; round < rounds && !s.failed(); round++ {
		stop := make(chan struct{})
		var bg sync.WaitGroup
		bg.Add(2)
		go func() {
			defer bg.Done()
			rng := rand.New(rand.NewSource(seed*7919 + int64(round)))
			for {
				select {
				case <-stop:
					return
				default:
				}
				opts := ReconcileOptions{
					StripesPerPass: queue.StripeCount,
				}
				if rng.Intn(3) == 0 {
					opts.MaxItems = 1 + rng.Intn(3)
					opts.MaxRuns = 1 + rng.Intn(3)
				}
				if _, err := h.leader.ReconcileRunTracker(ctx, opts); err != nil {
					s.fail("ReconcileRunTracker: %v", err)
					return
				}
				passes.Add(1)
			}
		}()
		go func() {
			defer bg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, _, err := h.leader.SpillAndCheckpoint(ctx, 0); err != nil && !errors.Is(err, queue.ErrClosed) {
					s.fail("SpillAndCheckpoint: %v", err)
					return
				}
				if h.leader.coldItemCount.Load() > 0 {
					coldSeen.Add(1)
				}
				time.Sleep(200 * time.Microsecond)
			}
		}()
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func(w int) {
				defer wg.Done()
				rng := rand.New(rand.NewSource(seed*1_000_003 + int64(round*workers+w)))
				for i := 0; i < stepsPerRound && !s.failed(); i++ {
					r := owned[w][rng.Intn(len(owned[w]))]
					if r.done {
						nr, err := s.newRun()
						if err != nil {
							s.fail("worker %d: %v", w, err)
							return
						}
						for j := range owned[w] {
							if owned[w][j] == r {
								owned[w][j] = nr
							}
						}
						continue
					}
					if err := s.step(rng, r); err != nil {
						s.fail("worker %d run %x: %v", w, r.runID, err)
						return
					}
					if !r.done {
						s.checkCounted(r, fmt.Sprintf("round %d step %d", round, i))
					}
				}
			}(w)
		}
		wg.Wait()
		close(stop)
		bg.Wait()
		s.checkBarrier(allRuns(), fmt.Sprintf("barrier %d", round))
	}

	// drain.  ack every live job with no successors.  each run then needs F
	// within maxDrainPasses reconcile passes.
	rng := rand.New(rand.NewSource(seed))
	for _, r := range allRuns() {
		if r.done || s.failed() {
			continue
		}
		for guard := 0; len(r.live) > 0 && guard < 1000; guard++ {
			k, j, ok := s.pickJob(rng, r, true)
			if !ok {
				for _, p := range r.ptrs {
					cl, err := h.leader.ClaimBatch(ctx, queue.ClaimBatchReq{
						Pointer:    p,
						MaxItems:   8,
						LeaseTTLMS: 600_000,
						ClientID:   "w1",
					})
					if err != nil {
						t.Fatalf("drain ClaimBatch: %v", err)
					}
					for _, it := range cl.Items {
						jj := r.live[it.ItemIDHash]
						if jj == nil {
							t.Fatalf("drain claimed job %s that is not live", it.ItemID)
						}
						jj.leased = true
						jj.token = it.LeaseToken
					}
				}
				continue
			}
			delete(r.live, k)
			if err := h.leader.AckLease(ctx, queue.AckLeaseReq{
				ItemIDHash: k,
				LeaseToken: j.token,
				ClientID:   "w1",
			}); err != nil {
				t.Fatalf("drain AckLease %s: %v", j.id, err)
			}
			r.acked = append(r.acked, j.id)
			s.checkCounted(r, "drain")
			if len(r.live) > 0 {
				if err := s.tryClaimF(r); err != nil {
					t.Fatal(err)
				}
			}
		}
		if len(r.live) > 0 && !r.done {
			t.Fatalf("run %x: drain left jobs live", r.runID)
		}
	}
	for pass := 0; pass <= maxDrainPasses && !s.failed(); pass++ {
		pending := 0
		for _, r := range allRuns() {
			if r.done {
				continue
			}
			if err := s.tryClaimF(r); err != nil {
				t.Fatal(err)
			}
			if !r.done {
				pending++
			}
		}
		if pending == 0 {
			break
		}
		if pass == maxDrainPasses {
			for _, r := range allRuns() {
				if !r.done {
					v, ok, _, _ := trackedRunState(h.leader, r.runID, queue.ItemKey{})
					s.fail("run %x has no F after %d passes with no live jobs: %+v tracked=%v", r.runID, maxDrainPasses, v, ok)
				}
			}
			break
		}
		if _, err := h.leader.ReconcileRunTracker(ctx, ReconcileOptions{
			StripesPerPass: queue.StripeCount,
		}); err != nil {
			t.Fatalf("ReconcileRunTracker: %v", err)
		}
	}
	s.checkBarrier(allRuns(), "end")
	if !s.failed() {
		for name, r := range h.replicas() {
			if err := r.CheckRunTrackerAgainstTable(ctx); err != nil {
				s.fail("%s CheckRunTrackerAgainstTable at the end: %v", name, err)
			}
			if st := r.RunTrackerStats(); st.TrackedRuns != 0 {
				s.fail("%s tracks %d runs at the end", name, st.TrackedRuns)
			}
		}
	}
	t.Logf("seed=%d passes=%d phantoms=%d revivals=%d fChecks=%d finalized=%d extraF=%d coldSamples=%d dropRepairs=%d addRepairs=%d",
		seed, passes.Load(), s.phantoms.Load(), s.revivals.Load(), s.earlyFChecks.Load(), s.finalized.Load(), s.extraF.Load(), coldSeen.Load(),
		h.leader.recon.repairs[ReconcileKindDropMissing].Load(), h.leader.recon.repairs[ReconcileKindAddMissing].Load())
	for _, f := range s.fails {
		t.Error(f)
	}
}

// trackedRunState returns the state of run runID and whether it counts key,
// from the resident run tracker or from the evicted run in the cold index.
// coldGateMu keeps eviction and hydration out between the two reads.
func trackedRunState(tbl *Table, runID [16]byte, key queue.ItemKey) (reconcileRunView, bool, bool, error) {
	tbl.coldGateMu.Lock()
	defer tbl.coldGateMu.Unlock()
	tbl.cmu.Lock()
	v, ok := tbl.runs.reconcileRunState(runID)
	counted := ok && tbl.runs.countedUnder(runID, key)
	tbl.cmu.Unlock()
	if ok || tbl.coldIdx == nil || tbl.evictedRunCount.Load() == 0 {
		return v, ok, counted, nil
	}
	maxValid, aborted := tbl.coldIdxReadState()
	meta, ok, err := tbl.coldIdx.GetColdRun(runID, maxValid, aborted)
	if err != nil || !ok {
		return reconcileRunView{}, false, false, err
	}
	v = reconcileRunView{
		GroupID:         meta.GroupID,
		Scope:           meta.Scope,
		FinalizeOnEmpty: meta.FinalizeOnEmpty,
		Finalizing:      meta.Finalizing,
		NormalJobs:      meta.NormalJobs,
	}
	for _, it := range meta.Items {
		if it.ItemIDHash == key {
			counted = true
		}
	}
	return v, true, counted, nil
}
