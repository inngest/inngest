package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

const (
	commitLeaseConformHiddenSteps = 4
	commitLeaseMaxArena           = 2
	commitLeaseChunkBytes         = 4 << 10 // Class 0 off-heap arena chunk size (4 KiB)
)

type claObs struct {
	Action string         `json:"action,omitempty"`
	State  map[string]any `json:"state,omitempty"`
}

func requireCommitLeaseConform(t *testing.T, everystateBin, name string, obs []claObs) {
	t.Helper()
	tracePath := writeQueueTrace(t, name, obs)
	out, err := runQueueConform(t, everystateBin, "CommitLeaseAtomicity.tla", "CommitLeaseAtomicity_Conformance.cfg", tracePath, commitLeaseConformHiddenSteps)
	if err != nil {
		traceBytes, _ := os.ReadFile(tracePath)
		t.Fatalf("everystate conform (%s) failed (%v):\n%s\ntrace (%s):\n%s",
			name, err, out, tracePath, string(traceBytes))
	}
	t.Logf("%s (%d observations): %s", name, len(obs), strings.TrimSpace(out))
}

type claHarness struct {
	t   *testing.T
	clk *sim.SimClock
	log *LocalLog
	tbl *Table
	ptr queue.PointerKey
	gid [16]byte

	pID, s1ID, s2ID       []byte
	pHash, s1Hash, s2Hash queue.ItemKey
	otherHashes           []queue.ItemKey

	// Logical monotonic lease token generation for P (1..MaxToken in spec),
	// cross-checked against real Table LeaseTokens.
	pToken        int
	pRealToken    uint64
	staged        string
	stagedToken   int
	s2PreEnqueued bool
	observations  []claObs
}

func newCLAHarness(t *testing.T, arenaChunks int) *claHarness {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:            queueConformVShard,
		Log:               log,
		Clock:             clk,
		Cold:              nil, // pure DRAM to exercise hard off-heap ArenaMaxBytes bound
		ArenaMaxBytes:     int64(arenaChunks) * commitLeaseChunkBytes,
		DefaultLeaseTTLMS: 1000,
		PoisonOnFree:      true,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	log.BindTable(tbl)

	ptr := makePtr(8, 1, 8001)
	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)

	pID := []byte("cla-parent-P")
	s1ID := []byte("cla-succ-S1")
	s2ID := []byte("cla-succ-S2")

	// Enqueue and claim P so Init starts with P inprog (1 chunk occupied by P,
	// MaxArena = 2 chunks free for S1/S2/unrelated traffic).
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  pID,
		GroupID: gid,
		AtMS:    now,
		Payload: []byte("p-payload"),
	}); err != nil {
		t.Fatalf("Enqueue P: %v", err)
	}
	clm, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:    ptr,
		MaxItems:   1,
		LeaseTTLMS: 1000,
		ClientID:   "worker-1",
	})
	if err != nil || len(clm.Items) != 1 {
		t.Fatalf("Claim P: %+v err=%v", clm, err)
	}
	if tbl.arena.AllocatedChunks() != 1 {
		t.Fatalf("expected P to occupy exactly 1 arena chunk, got %d", tbl.arena.AllocatedChunks())
	}

	return &claHarness{
		t:          t,
		clk:        clk,
		log:        log,
		tbl:        tbl,
		ptr:        ptr,
		gid:        gid,
		pID:        pID,
		s1ID:       s1ID,
		s2ID:       s2ID,
		pHash:      queue.HashItemID(pID),
		s1Hash:     queue.HashItemID(s1ID),
		s2Hash:     queue.HashItemID(s2ID),
		pToken:     1,
		pRealToken: clm.Items[0].LeaseToken,
		staged:     "none",
	}
}

func (h *claHarness) close() {
	if h.tbl != nil {
		_ = h.tbl.Close()
		h.tbl = nil
	}
}

func (h *claHarness) commitLeaseReq(leaseTok uint64) queue.CommitLeaseReq {
	now := h.clk.NowMS()
	return queue.CommitLeaseReq{
		Ack: queue.AckLeaseReq{
			ItemIDHash: h.pHash,
			LeaseToken: leaseTok,
			ClientID:   "worker-commit",
		},
		Next: []queue.EnqueueReq{
			{
				Pointer: h.ptr,
				ItemID:  h.s1ID,
				GroupID: h.gid,
				AtMS:    now,
				Payload: []byte("s1-payload"),
			},
			{
				Pointer: h.ptr,
				ItemID:  h.s2ID,
				GroupID: h.gid,
				AtMS:    now,
				Payload: []byte("s2-payload"),
			},
		},
	}
}

func (h *claHarness) commitLeaseMutations(leaseTok uint64) []Mutation {
	now := h.clk.NowMS()
	return []Mutation{
		{
			Op:         OpAckLease,
			ItemIDHash: h.pHash,
			LeaseToken: leaseTok,
			NowMS:      now,
		},
		{
			Op:         OpEnqueue,
			Pointer:    h.ptr,
			GroupID:    h.gid,
			ItemIDHash: h.s1Hash,
			ItemID:     h.s1ID,
			AtMS:       now,
			NowMS:      now,
			Payload:    []byte("s1-payload"),
		},
		{
			Op:         OpEnqueue,
			Pointer:    h.ptr,
			GroupID:    h.gid,
			ItemIDHash: h.s2Hash,
			ItemID:     h.s2ID,
			AtMS:       now,
			NowMS:      now,
			Payload:    []byte("s2-payload"),
		},
	}
}

// observe projects every CommitLeaseAtomicity.tla variable directly from the
// real queue.Table's inProg store, tracker, tombstones, and off-heap Arena!
func (h *claHarness) observe(action string) {
	h.t.Helper()

	_, pInProg := h.tbl.inProg.Get(h.pHash)

	h.tbl.trackerMu.Lock()
	_, _, pTracked := h.tbl.tracker.GetByItem(h.pHash)
	_, _, s1Tracked := h.tbl.tracker.GetByItem(h.s1Hash)
	_, s1Canceled := h.tbl.tombstones.IsItemCanceled(h.s1Hash)
	_, _, s2Tracked := h.tbl.tracker.GetByItem(h.s2Hash)
	_, s2Canceled := h.tbl.tombstones.IsItemCanceled(h.s2Hash)
	arenaUsedOther := 0
	for _, oh := range h.otherHashes {
		if _, _, ok := h.tbl.tracker.GetByItem(oh); ok {
			arenaUsedOther++
		}
	}
	h.tbl.trackerMu.Unlock()

	pState := "done"
	switch {
	case pInProg:
		pState = "inprog"
	case pTracked:
		pState = "requeued"
	}

	s1State := "none"
	switch {
	case s1Canceled:
		s1State = "canceled"
	case s1Tracked:
		s1State = "queued"
	}

	s2State := "none"
	switch {
	case s2Canceled:
		s2State = "canceled"
	case s2Tracked:
		if h.s2PreEnqueued {
			s2State = "duplicate"
		} else {
			s2State = "queued"
		}
	}

	// Compute arenaFree directly from real tbl.arena.AllocatedChunks() so any
	// leaked off-heap chunk on aborted CommitLease immediately violates ExactArenaAccounting!
	pChunks := 1
	if pState == "done" {
		pChunks = 0
	}
	dupS2Chunks := 0
	if s2State == "duplicate" {
		dupS2Chunks = 1
	}
	allocChunks := int(h.tbl.arena.AllocatedChunks())
	arenaFree := commitLeaseMaxArena - (allocChunks - pChunks - dupS2Chunks)

	h.observations = append(h.observations, claObs{
		Action: action,
		State: map[string]any{
			"pState":         pState,
			"pToken":         h.pToken,
			"s1State":        s1State,
			"s2State":        s2State,
			"arenaFree":      arenaFree,
			"arenaUsedOther": arenaUsedOther,
			"staged":         h.staged,
			"stagedToken":    h.stagedToken,
			"pAckedByCommit": pState == "done",
			"s1ByCommit":     s1State == "queued",
			"s2ByCommit":     s2State == "queued",
		},
	})
}

func TestCommitLeaseAtomicityConform(t *testing.T) {
	everystateBin := lookupQueueEverystateBinary(t)
	ctx := context.Background()

	var arenaTrace []claObs
	var scavengeTrace []claObs

	// Scenario 1: Tight arena exhaustion (1-2 free chunks) -> CommitLease fails
	// atomically with ErrArenaFull (both primary pre-reserve and apply-time
	// pre-alloc, zero partial ack/enqueue, zero leaked chunks) -> release
	// unrelated chunk -> retry CommitLease -> full all-or-nothing success!
	t.Run("arena_exhaustion_abort_release_retry_success", func(t *testing.T) {
		// 3 x 4 KiB chunks = 1 chunk for P + MaxArena(2) free chunks for S1/S2/other.
		h := newCLAHarness(t, 1+commitLeaseMaxArena)
		defer h.close()

		h.observe("") // Init

		// ArenaConsume #1: enqueue unrelated item O1 -> only 1 free chunk remains (2 needed for [S1, S2]).
		o1ID := []byte("other-1")
		o1Hash := queue.HashItemID(o1ID)
		h.otherHashes = append(h.otherHashes, o1Hash)
		if _, err := h.tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: h.ptr,
			ItemID:  o1ID,
			GroupID: h.gid,
			AtMS:    h.clk.NowMS(),
			Payload: []byte("o1"),
		}); err != nil {
			t.Fatalf("Enqueue O1: %v", err)
		}
		h.observe("ArenaConsume")

		// ArenaConsume #2: enqueue unrelated item O2 -> 0 free chunks remain (hard cap reached).
		o2ID := []byte("other-2")
		o2Hash := queue.HashItemID(o2ID)
		h.otherHashes = append(h.otherHashes, o2Hash)
		if _, err := h.tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: h.ptr,
			ItemID:  o2ID,
			GroupID: h.gid,
			AtMS:    h.clk.NowMS(),
			Payload: []byte("o2"),
		}); err != nil {
			t.Fatalf("Enqueue O2: %v", err)
		}
		h.observe("ArenaConsume")

		// ArenaRelease: cancel O2 -> 1 free chunk (enough for S1 alone, NOT enough for S1+S2!).
		if err := h.tbl.CancelItem(ctx, queue.CancelItemReq{
			Pointer:    h.ptr,
			ItemIDHash: o2Hash,
			GroupID:    h.gid,
		}); err != nil {
			t.Fatalf("CancelItem O2: %v", err)
		}
		h.observe("ArenaRelease")

		// StageCommitLease with only 1 free chunk available.
		h.staged = "pending"
		h.stagedToken = h.pToken
		h.observe("StageCommitLease")

		// 1) Primary CommitLease pre-reservation MUST reject with ErrArenaFull and zero leaks!
		if _, err := h.tbl.CommitLease(ctx, h.commitLeaseReq(h.pRealToken)); !errors.Is(err, queue.ErrArenaFull) {
			t.Fatalf("expected primary CommitLease ErrArenaFull, got %v", err)
		}
		if h.tbl.arena.ReservedBytes() != 0 {
			t.Fatalf("leaked arena reservation after primary ErrArenaFull: %d", h.tbl.arena.ReservedBytes())
		}

		// 2) Apply-time CommitLease via AddReplicated + Commit MUST also abort atomically
		//    after allocating S1's chunk and failing on S2, freeing S1's chunk cleanly!
		appliedBefore := h.tbl.Stats().AppliedLSN
		replicatedLSN := h.log.LastLSN() + 1
		if err := h.tbl.AddReplicated(replicatedLSN, AppendMutations(nil, h.commitLeaseMutations(h.pRealToken))); err != nil {
			t.Fatalf("AddReplicated CommitLease: %v", err)
		}
		if err := h.tbl.Commit(replicatedLSN); !errors.Is(err, queue.ErrArenaFull) {
			t.Fatalf("expected apply-time CommitLease ErrArenaFull, got %v", err)
		}
		if h.tbl.Stats().AppliedLSN != appliedBefore {
			t.Fatalf("appliedLSN advanced on ErrArenaFull: before=%d after=%d", appliedBefore, h.tbl.Stats().AppliedLSN)
		}
		if _, ok := h.tbl.inProg.Validate(h.pHash, h.pRealToken); !ok {
			t.Fatalf("P was acked despite ErrArenaFull abort")
		}
		if h.tbl.arena.AllocatedChunks() != 2 {
			t.Fatalf("leaked S1 arena chunk on aborted CommitLease: chunks=%d want 2", h.tbl.arena.AllocatedChunks())
		}
		// Roll back unapplied overlay record so shard can proceed once arena space frees.
		h.tbl.Truncate(appliedBefore)

		h.staged = "aborted"
		h.observe("ApplyCommitLease")

		// ArenaRelease: cancel O1 -> 2 free chunks now available!
		if err := h.tbl.CancelItem(ctx, queue.CancelItemReq{
			Pointer:    h.ptr,
			ItemIDHash: o1Hash,
			GroupID:    h.gid,
		}); err != nil {
			t.Fatalf("CancelItem O1: %v", err)
		}
		h.observe("ArenaRelease")

		// Retry real primary CommitLease with AutoCommit=false so StageCommitLease and
		// ApplyCommitLease are both observed distinctly!
		h.log.AutoCommit = false
		resps, err := h.tbl.CommitLease(ctx, h.commitLeaseReq(h.pRealToken))
		if err != nil || len(resps) != 2 {
			t.Fatalf("staged CommitLease: resps=%+v err=%v", resps, err)
		}
		h.staged = "pending"
		h.stagedToken = h.pToken
		h.observe("StageCommitLease")

		h.log.CommitUpTo(resps[0].LSN, true)
		h.log.AutoCommit = true
		if _, leased := h.tbl.inProg.Get(h.pHash); leased {
			t.Fatalf("P should be acked after successful CommitLease")
		}
		if st := h.tbl.Stats(); st.BacklogSize != 2 || st.HotItemCount != 2 || st.InProgCount != 0 {
			t.Fatalf("expected S1+S2 queued after CommitLease, got %+v", st)
		}
		if h.tbl.arena.AllocatedChunks() != 2 || h.tbl.arena.ReservedBytes() != 0 {
			t.Fatalf("unexpected arena accounting after CommitLease: chunks=%d reserved=%d",
				h.tbl.arena.AllocatedChunks(), h.tbl.arena.ReservedBytes())
		}
		h.staged = "committed"
		h.observe("ApplyCommitLease")

		arenaTrace = h.observations
		requireCommitLeaseConform(t, everystateBin, t.Name(), h.observations)
	})

	// Scenario 2: Stage CommitLease(tok1) -> lease expires -> Scavenge bumps token ->
	// ReclaimP by worker-2 -> stale CommitLease(tok1) rejected atomically without
	// leaking S1 or S2 -> fresh worker-2 CommitLease(tok2) succeeds all-or-nothing!
	t.Run("scavenge_reclaim_stale_token_then_retry_success", func(t *testing.T) {
		h := newCLAHarness(t, 1+commitLeaseMaxArena)
		defer h.close()

		h.observe("") // Init

		staleRealToken := h.pRealToken
		h.staged = "pending"
		h.stagedToken = h.pToken
		h.observe("StageCommitLease")

		// Advance clock past lease TTL and Scavenge P -> requeued & bumps token!
		h.clk.Advance(2 * time.Second)
		scavResp, err := h.tbl.Scavenge(ctx, queue.ScavengeReq{MaxItems: 10})
		if err != nil || scavResp.Requeued != 1 {
			t.Fatalf("Scavenge P: resp=%+v err=%v", scavResp, err)
		}
		h.pToken++
		h.observe("StageScavengeP")

		// Another worker reclaims P under the bumped token!
		clm2, err := h.tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    h.ptr,
			MaxItems:   1,
			LeaseTTLMS: 5000,
			ClientID:   "worker-2",
		})
		if err != nil || len(clm2.Items) != 1 {
			t.Fatalf("Reclaim P: %+v err=%v", clm2, err)
		}
		if clm2.Items[0].LeaseToken <= staleRealToken {
			t.Fatalf("expected bumped lease token > %d, got %d", staleRealToken, clm2.Items[0].LeaseToken)
		}
		h.pRealToken = clm2.Items[0].LeaseToken
		h.observe("ReclaimP")

		// Stale CommitLease(staleRealToken) MUST fail on BOTH primary and apply-time
		// paths without mutating P or leaking S1/S2!
		if _, err := h.tbl.CommitLease(ctx, h.commitLeaseReq(staleRealToken)); !errors.Is(err, queue.ErrInvalidLease) {
			t.Fatalf("expected primary stale CommitLease ErrInvalidLease, got %v", err)
		}
		staleLSN := h.log.LastLSN() + 1
		if err := h.tbl.AddReplicated(staleLSN, AppendMutations(nil, h.commitLeaseMutations(staleRealToken))); err != nil {
			t.Fatalf("AddReplicated stale CommitLease: %v", err)
		}
		if err := h.tbl.Commit(staleLSN); err != nil {
			t.Fatalf("Commit stale CommitLease: %v", err)
		}
		h.log.SetBaseLSN(staleLSN)
		if _, ok := h.tbl.inProg.Validate(h.pHash, h.pRealToken); !ok {
			t.Fatalf("worker-2 lease on P disturbed by stale CommitLease")
		}
		if st := h.tbl.Stats(); st.BacklogSize != 0 || st.HotItemCount != 0 {
			t.Fatalf("stale CommitLease leaked successors: %+v", st)
		}
		if h.tbl.arena.AllocatedChunks() != 1 {
			t.Fatalf("stale CommitLease leaked arena chunks: %d", h.tbl.arena.AllocatedChunks())
		}
		h.staged = "aborted"
		h.observe("ApplyStaleCommitLease")

		// Fresh worker-2 commits with bumped token -> succeeds all-or-nothing!
		h.log.AutoCommit = false
		resps, err := h.tbl.CommitLease(ctx, h.commitLeaseReq(h.pRealToken))
		if err != nil || len(resps) != 2 {
			t.Fatalf("fresh CommitLease stage: resps=%+v err=%v", resps, err)
		}
		h.staged = "pending"
		h.stagedToken = h.pToken
		h.observe("StageCommitLease")

		h.log.CommitUpTo(resps[0].LSN, true)
		h.log.AutoCommit = true
		if st := h.tbl.Stats(); st.BacklogSize != 2 || st.InProgCount != 0 {
			t.Fatalf("expected P done + S1/S2 queued, got %+v", st)
		}
		h.staged = "committed"
		h.observe("ApplyCommitLease")

		scavengeTrace = h.observations
		requireCommitLeaseConform(t, everystateBin, t.Name(), h.observations)
	})

	// Scenario 3: CancelItem(S2) races with CommitLease(P, [S1, S2]) ->
	// atomic abort (P stays leased, S1 NOT enqueued, zero leaked chunks)!
	t.Run("cancel_s2_aborts_atomically", func(t *testing.T) {
		h := newCLAHarness(t, 1+commitLeaseMaxArena)
		defer h.close()

		h.observe("") // Init

		h.staged = "pending"
		h.stagedToken = h.pToken
		h.observe("StageCommitLease")

		if err := h.tbl.CancelItem(ctx, queue.CancelItemReq{
			Pointer:    h.ptr,
			ItemIDHash: h.s2Hash,
			GroupID:    h.gid,
		}); err != nil {
			t.Fatalf("CancelItem S2: %v", err)
		}
		h.observe("StageCancelS2")

		// Primary rejects with ErrCanceled; apply-time AddReplicated+Commit also aborts atomically.
		if _, err := h.tbl.CommitLease(ctx, h.commitLeaseReq(h.pRealToken)); !errors.Is(err, queue.ErrCanceled) {
			t.Fatalf("expected primary CommitLease ErrCanceled, got %v", err)
		}
		lsn := h.log.LastLSN() + 1
		if err := h.tbl.AddReplicated(lsn, AppendMutations(nil, h.commitLeaseMutations(h.pRealToken))); err != nil {
			t.Fatalf("AddReplicated canceled-S2 CommitLease: %v", err)
		}
		if err := h.tbl.Commit(lsn); err != nil {
			t.Fatalf("Commit canceled-S2 CommitLease: %v", err)
		}
		h.log.SetBaseLSN(lsn)

		if _, ok := h.tbl.inProg.Validate(h.pHash, h.pRealToken); !ok {
			t.Fatalf("P was acked despite canceled S2 abort")
		}
		if st := h.tbl.Stats(); st.BacklogSize != 0 || st.InProgCount != 1 {
			t.Fatalf("S1 leaked on canceled-S2 CommitLease abort: %+v", st)
		}
		if h.tbl.arena.AllocatedChunks() != 1 || h.tbl.arena.ReservedBytes() != 0 {
			t.Fatalf("arena leak on canceled-S2 abort: chunks=%d reserved=%d",
				h.tbl.arena.AllocatedChunks(), h.tbl.arena.ReservedBytes())
		}
		h.staged = "aborted"
		h.observe("ApplyCommitLease")

		requireCommitLeaseConform(t, everystateBin, t.Name(), h.observations)
	})

	// Scenario 4: Pre-enqueue S2 (duplicate) races with CommitLease(P, [S1, S2]) ->
	// atomic abort (P stays leased, S1 NOT enqueued, zero leaked chunks)!
	t.Run("dup_s2_aborts_atomically", func(t *testing.T) {
		h := newCLAHarness(t, 1+commitLeaseMaxArena)
		defer h.close()

		h.observe("") // Init

		h.staged = "pending"
		h.stagedToken = h.pToken
		h.observe("StageCommitLease")

		// Pre-enqueue S2 outside CommitLease.
		if _, err := h.tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: h.ptr,
			ItemID:  h.s2ID,
			GroupID: h.gid,
			AtMS:    h.clk.NowMS(),
			Payload: []byte("pre-existing-s2"),
		}); err != nil {
			t.Fatalf("pre-enqueue S2: %v", err)
		}
		h.s2PreEnqueued = true
		h.observe("StageDupS2")

		// Primary rejects with ErrDuplicateItem; apply-time AddReplicated+Commit also aborts atomically.
		if _, err := h.tbl.CommitLease(ctx, h.commitLeaseReq(h.pRealToken)); !errors.Is(err, queue.ErrDuplicateItem) {
			t.Fatalf("expected primary CommitLease ErrDuplicateItem, got %v", err)
		}
		lsn := h.log.LastLSN() + 1
		if err := h.tbl.AddReplicated(lsn, AppendMutations(nil, h.commitLeaseMutations(h.pRealToken))); err != nil {
			t.Fatalf("AddReplicated dup-S2 CommitLease: %v", err)
		}
		if err := h.tbl.Commit(lsn); err != nil {
			t.Fatalf("Commit dup-S2 CommitLease: %v", err)
		}
		h.log.SetBaseLSN(lsn)

		if _, ok := h.tbl.inProg.Validate(h.pHash, h.pRealToken); !ok {
			t.Fatalf("P was acked despite duplicate S2 abort")
		}
		if st := h.tbl.Stats(); st.BacklogSize != 1 || st.InProgCount != 1 {
			t.Fatalf("S1 leaked on dup-S2 CommitLease abort: %+v", st)
		}
		if h.tbl.arena.AllocatedChunks() != 2 || h.tbl.arena.ReservedBytes() != 0 {
			t.Fatalf("arena leak on dup-S2 abort: chunks=%d reserved=%d",
				h.tbl.arena.AllocatedChunks(), h.tbl.arena.ReservedBytes())
		}
		h.staged = "aborted"
		h.observe("ApplyCommitLease")

		requireCommitLeaseConform(t, everystateBin, t.Name(), h.observations)
	})

	// Negative Controls: mutate valid traces to simulate BugPartialCommitLease
	// and BugStaleCommitLeaksSuccessors, and assert everystate conform rejects BOTH!
	t.Run("negative_controls", func(t *testing.T) {
		if len(arenaTrace) < 6 || len(scavengeTrace) < 5 {
			t.Fatalf("prerequisite traces incomplete: arena=%d scavenge=%d", len(arenaTrace), len(scavengeTrace))
		}

		cloneCLAObs := func(src []claObs) []claObs {
			raw, err := json.Marshal(src)
			if err != nil {
				t.Fatalf("marshal clone: %v", err)
			}
			var out []claObs
			if err := json.Unmarshal(raw, &out); err != nil {
				t.Fatalf("unmarshal clone: %v", err)
			}
			return out
		}

		assertRejected := func(t *testing.T, name string, mutated []claObs) {
			t.Helper()
			tracePath := writeQueueTrace(t, name, mutated)
			out, err := runQueueConform(t, everystateBin, "CommitLeaseAtomicity.tla", "CommitLeaseAtomicity_Conformance.cfg", tracePath, commitLeaseConformHiddenSteps)
			if err == nil {
				t.Fatalf("expected everystate conform to REJECT mutated trace %s, but it succeeded:\n%s", name, out)
			}
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) {
				t.Fatalf("expected *exec.ExitError for %s, got %v", name, err)
			}
			code := exitErr.ExitCode()
			if code != 12 && code != 20 {
				t.Fatalf("expected exit 12 or 20 for %s, got %d:\n%s", name, code, out)
			}
			t.Logf("negative control %s rejected as expected (exit %d): %s", name, code, strings.TrimSpace(out))
		}

		t.Run("partial_commit_lease_drops_s2", func(t *testing.T) {
			// Mutate the aborted ApplyCommitLease in arenaTrace (index 5, when arenaFree=1)
			// to simulate BugPartialCommitLease: P acked and S1 enqueued, while S2 is dropped!
			abortIdx := -1
			for i, o := range arenaTrace {
				if o.Action == "ApplyCommitLease" {
					abortIdx = i
					break
				}
			}
			if abortIdx < 0 {
				t.Fatalf("ApplyCommitLease abort step not found in arenaTrace")
			}
			mut := cloneCLAObs(arenaTrace[:abortIdx+1])
			mut[abortIdx].State["pState"] = "done"
			mut[abortIdx].State["s1State"] = "queued"
			mut[abortIdx].State["s2State"] = "none"
			mut[abortIdx].State["arenaFree"] = 0
			mut[abortIdx].State["staged"] = "aborted"
			mut[abortIdx].State["pAckedByCommit"] = true
			mut[abortIdx].State["s1ByCommit"] = true
			mut[abortIdx].State["s2ByCommit"] = false
			assertRejected(t, "cla_mut_partial_commit_lease_drops_s2", mut)
		})

		t.Run("stale_commit_leaks_successors", func(t *testing.T) {
			// Mutate ApplyStaleCommitLease in scavengeTrace to simulate
			// BugStaleCommitLeaksSuccessors: Ack(P) dropped on stale token, but S1 & S2 leaked!
			staleIdx := -1
			for i, o := range scavengeTrace {
				if o.Action == "ApplyStaleCommitLease" {
					staleIdx = i
					break
				}
			}
			if staleIdx < 0 {
				t.Fatalf("ApplyStaleCommitLease step not found in scavengeTrace")
			}
			mut := cloneCLAObs(scavengeTrace[:staleIdx+1])
			mut[staleIdx].State["s1State"] = "queued"
			mut[staleIdx].State["s2State"] = "queued"
			mut[staleIdx].State["arenaFree"] = 0
			mut[staleIdx].State["staged"] = "aborted"
			mut[staleIdx].State["pAckedByCommit"] = false
			mut[staleIdx].State["s1ByCommit"] = true
			mut[staleIdx].State["s2ByCommit"] = true
			assertRejected(t, "cla_mut_stale_commit_leaks_successors", mut)
		})
	})
}
