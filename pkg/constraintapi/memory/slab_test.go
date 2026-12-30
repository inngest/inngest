package memory

import (
	"context"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/stretchr/testify/require"
)

func TestSlabAllocAndGet(t *testing.T) {
	var s slab
	const reqID uint64 = 42

	seq1, sl1 := s.allocIn(0, 5_000, reqID)
	require.Equal(t, uint64(1), seq1, "seq starts at one so a zero ULID never matches")
	require.NotNil(t, sl1)
	require.Equal(t, int64(5_000), sl1.expiresAtMS)
	require.Equal(t, reqID, sl1.req.Load())

	seq2, _ := s.allocIn(0, 6_000, reqID)
	require.Equal(t, uint64(2), seq2)

	seq3, sl3 := s.allocIn(3, 7_000, reqID)
	require.Equal(t, uint64(3)<<shardShift|1, seq3, "the shard is in the top byte")
	require.Same(t, sl3, s.get(seq3))
	require.Equal(t, 2, s.pageCount(), "each shard fills its own pages")

	require.Same(t, sl1, s.get(seq1))
	require.Nil(t, s.get(0))
	require.Nil(t, s.get(3), "not yet allocated")
	require.Nil(t, s.get(1<<40), "no page")

	// alloc picks a shard at random
	seq4, sl4 := s.alloc(0, 8_000, reqID)
	require.NotZero(t, seq4)
	require.Same(t, sl4, s.get(seq4))
}

func TestSlotTakeExactlyOnce(t *testing.T) {
	var s slab
	seq, _ := s.alloc(0, 1_000, 1)

	var winners atomic.Int64
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if sl := s.get(seq); sl != nil && sl.take() {
				winners.Add(1)
			}
		}()
	}
	wg.Wait()

	require.Equal(t, int64(1), winners.Load())
	require.Nil(t, s.get(seq), "a taken slot is not returned")
}

func TestSlabLiveCount(t *testing.T) {
	walk := func(s *slab) int {
		n := 0
		s.each(func(uint64, *slot) { n++ })
		return n
	}

	var s slab
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			for i := range 5_000 {
				seq, _ := s.alloc(0, 10_000, 1)
				// every third lease ends, and two callers race to take it.
				if i%3 == g%3 {
					sl := s.get(seq)
					wg.Go(func() { s.take(seq, sl) })
					s.take(seq, sl)
				}
			}
		})
	}
	wg.Wait()
	require.Equal(t, walk(&s), s.live())

	// a follower places seqs that another manager handed out.  a seq it
	// already has changes nothing.
	var f slab
	for _, seq := range []uint64{5, 3<<shardShift | 9, 5} {
		f.allocAt(seq, 10_000, 1)
	}
	require.Equal(t, 2, f.live())
	require.True(t, f.take(5, f.get(5)))
	require.Equal(t, walk(&f), f.live())
	require.Equal(t, 1, f.live())
}

func TestSlabFreePages(t *testing.T) {
	var s slab

	first, firstSlot := s.allocIn(0, 1_000, 1)
	// fill the rest of page zero of shard zero and step into its page one
	for i := 1; i < pageSize; i++ {
		_, sl := s.allocIn(0, 1_000, 1)
		require.True(t, sl.take())
	}
	current, _ := s.allocIn(0, 1_000, 1)
	require.Equal(t, uint64(pageSize+1), current)
	require.Equal(t, 2, s.pageCount())

	require.Equal(t, 0, s.freePages(), "page zero still has a live slot")
	require.NotNil(t, s.get(first))

	require.True(t, firstSlot.take())
	require.Equal(t, 1, s.freePages(), "every slot taken frees the page")
	require.Equal(t, 1, s.pageCount())
	require.Nil(t, s.page(first))
	require.Nil(t, s.get(first), "a freed page reads as no lease")

	// the shard's allocation page is never freed, even when every slot in it
	// so far is taken
	require.True(t, s.get(current).take())
	require.Equal(t, 0, s.freePages())
	require.Equal(t, 1, s.pageCount())

	// a slot claimed but not yet published keeps its page
	var other slab
	for i := 1; i < pageSize; i++ {
		_, sl := other.allocIn(0, 1_000, 1)
		require.True(t, sl.take())
	}
	next, _ := other.allocIn(0, 1_000, 1)
	require.Equal(t, uint64(pageSize), next, "the first seq of page one")
	require.Equal(t, 2, other.pageCount())
	other.page(1).slots[5].state.Store(slotEmpty)
	require.Equal(t, 0, other.freePages(), "an empty slot means an alloc is in flight")
	other.page(1).slots[5].state.Store(slotTaken)
	require.Equal(t, 1, other.freePages())
	require.Nil(t, other.page(1))
}

func TestReplicaRecExtendCollisionReleasesArenaEntry(t *testing.T) {
	m, err := NewManager(WithShardName("extend-collision"), WithFollower(), WithSweepInterval(0))
	require.NoError(t, err)
	t.Cleanup(func() { _ = m.Close() })

	require.NoError(t, m.Apply([]Record{
		{
			Kind:  RecSet,
			SetID: 1,
			Set:   &SetDef{ID: 1},
		},
		{
			Kind:        RecGrant,
			SetID:       1,
			Seqs:        []uint64{1},
			ExpiresAtMS: 10_000,
			Requested:   1,
			Granted:     1,
		},
		{
			Kind:        RecGrant,
			SetID:       1,
			Seqs:        []uint64{2},
			ExpiresAtMS: 10_000,
			Requested:   1,
			Granted:     1,
		},
	}))

	reqID := m.slab.get(1).req.Load()
	require.NotZero(t, reqID)

	// Extend seq 1 into seq 2 (which is already occupied, so allocAt returns false).
	// The arena entry for seq 1 must be marked slotTaken instead of leaking forever.
	require.NoError(t, m.Apply([]Record{
		{
			Kind:        RecExtend,
			Seq:         1,
			NewSeq:      2,
			ExpiresAtMS: 20_000,
		},
	}))

	p := m.reqs.page(reqID)
	require.NotNil(t, p)
	require.Equal(t, slotTaken, p.slots[reqID&(reqPageSize-1)].state.Load())
	require.Nil(t, p.slots[reqID&(reqPageSize-1)].rs.set.Load(), "releasing an arena slot must clear its constraintSet pointer")
}

func TestExtendFreesOldArenaPages(t *testing.T) {
	m, err := NewManager(WithShardName("extend-arena"), WithSweepInterval(0))
	require.NoError(t, err)
	t.Cleanup(func() { _ = m.Close() })

	ctx := context.Background()
	accountID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	cfg := constraintapi.ConstraintConfig{
		FunctionVersion: 1,
		Concurrency:     constraintapi.ConcurrencyConfig{FunctionConcurrency: 100},
	}
	items := []constraintapi.ConstraintItem{{
		Kind: constraintapi.ConstraintKindConcurrency,
		Concurrency: &constraintapi.ConcurrencyConstraint{
			Mode:  enums.ConcurrencyModeStep,
			Scope: enums.ConcurrencyScopeFn,
		},
	}}
	src := constraintapi.LeaseSource{
		Service:  constraintapi.ServiceExecutor,
		Location: constraintapi.CallerLocationItemLease,
	}

	acquireOne := func(key string) *constraintapi.CapacityAcquireResponse {
		resp, err := m.Acquire(ctx, &constraintapi.CapacityAcquireRequest{
			IdempotencyKey:       key,
			AccountID:            accountID,
			EnvID:                envID,
			FunctionID:           fnID,
			Configuration:        cfg,
			Constraints:          items,
			Amount:               1,
			LeaseIdempotencyKeys: []string{key},
			CurrentTime:          time.Now(),
			Duration:             30 * time.Second,
			MaximumLifetime:      time.Hour,
			Source:               src,
		})
		require.NoError(t, err)
		require.Len(t, resp.Leases, 1)
		return resp
	}

	// Acquire a long-lived lease and extend it periodically while churning
	// through enough requests to roll past the first arena page on every shard.
	longLease := acquireOne("long").Leases[0].LeaseID
	total := slabShards*reqPageSize + slabShards*512
	extN := 0
	for i := range total {
		if i > 0 && i%4096 == 0 {
			extN++
			ext, err := m.ExtendLease(ctx, &constraintapi.CapacityExtendLeaseRequest{
				IdempotencyKey: "ext-" + strconv.Itoa(extN),
				AccountID:      accountID,
				LeaseID:        longLease,
				Duration:       30 * time.Second,
				Source:         src,
			})
			require.NoError(t, err)
			require.NotNil(t, ext.LeaseID)
			longLease = *ext.LeaseID
		}
		k := "churn-" + strconv.Itoa(i)
		resp := acquireOne(k)
		_, err := m.Release(ctx, &constraintapi.CapacityReleaseRequest{
			IdempotencyKey: "rel-" + k,
			AccountID:      accountID,
			LeaseID:        resp.Leases[0].LeaseID,
			Source:         src,
		})
		require.NoError(t, err)
	}
	// One final extend so longLease sits on a current page.
	extN++
	ext, err := m.ExtendLease(ctx, &constraintapi.CapacityExtendLeaseRequest{
		IdempotencyKey: "ext-" + strconv.Itoa(extN),
		AccountID:      accountID,
		LeaseID:        longLease,
		Duration:       30 * time.Second,
		Source:         src,
	})
	require.NoError(t, err)
	require.NotNil(t, ext.LeaseID)

	freed := m.reqs.freePages()
	require.Greater(t, freed, 0, "old arena pages must be freed even while the extended lease stays live")
	require.LessOrEqual(t, m.reqs.pageCount(), slabShards, "only current allocation pages should remain")
}

func TestFollowerRecExtendFreesOldArenaPages(t *testing.T) {
	m, err := NewManager(WithShardName("follower-extend-arena"), WithFollower(), WithSweepInterval(0))
	require.NoError(t, err)
	t.Cleanup(func() { _ = m.Close() })

	require.NoError(t, m.Apply([]Record{
		{
			Kind:  RecSet,
			SetID: 1,
			Set:   &SetDef{ID: 1},
		},
		{
			Kind:        RecGrant,
			SetID:       1,
			Seqs:        []uint64{1},
			ExpiresAtMS: 30_000,
			Requested:   1,
			Granted:     1,
		},
	}))

	longSeq := uint64(1)
	nextSeq := uint64(2)
	total := slabShards*reqPageSize + slabShards*512
	recs := make([]Record, 0, 256)
	flush := func() {
		if len(recs) == 0 {
			return
		}
		require.NoError(t, m.Apply(recs))
		recs = recs[:0]
	}
	for i := range total {
		if i > 0 && i%4096 == 0 {
			newSeq := nextSeq
			nextSeq++
			recs = append(recs, Record{
				Kind:        RecExtend,
				Seq:         longSeq,
				NewSeq:      newSeq,
				ExpiresAtMS: 60_000,
			})
			longSeq = newSeq
		}
		seq := nextSeq
		nextSeq++
		recs = append(recs,
			Record{
				Kind:        RecGrant,
				SetID:       1,
				Seqs:        []uint64{seq},
				ExpiresAtMS: 30_000,
				Requested:   1,
				Granted:     1,
			},
			Record{
				Kind: RecTake,
				Seq:  seq,
			},
		)
		if len(recs) >= 256 {
			flush()
		}
	}
	recs = append(recs, Record{
		Kind:        RecExtend,
		Seq:         longSeq,
		NewSeq:      nextSeq,
		ExpiresAtMS: 90_000,
	})
	flush()

	freed := m.reqs.freePages()
	require.Greater(t, freed, 0, "follower old arena pages must be freed even while the extended lease stays live")
	require.LessOrEqual(t, m.reqs.pageCount(), slabShards, "only current allocation pages should remain")
}

func TestManagerFenceBlocksMutationsAndSetLogResumes(t *testing.T) {
	l1 := NewLog()
	m, err := NewManager(WithShardName("fence-test"), WithLog(l1), WithSweepInterval(0))
	require.NoError(t, err)
	t.Cleanup(func() { _ = m.Close() })

	ctx := context.Background()
	accountID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	cfg := constraintapi.ConstraintConfig{
		FunctionVersion: 1,
		Concurrency:     constraintapi.ConcurrencyConfig{FunctionConcurrency: 10},
	}
	items := []constraintapi.ConstraintItem{{
		Kind: constraintapi.ConstraintKindConcurrency,
		Concurrency: &constraintapi.ConcurrencyConstraint{
			Mode:  enums.ConcurrencyModeStep,
			Scope: enums.ConcurrencyScopeFn,
		},
	}}
	req := func(key string) *constraintapi.CapacityAcquireRequest {
		return &constraintapi.CapacityAcquireRequest{
			IdempotencyKey:       key,
			AccountID:            accountID,
			EnvID:                envID,
			FunctionID:           fnID,
			Configuration:        cfg,
			Constraints:          items,
			Amount:               1,
			LeaseIdempotencyKeys: []string{key},
			CurrentTime:          time.Now(),
			Duration:             30 * time.Second,
			MaximumLifetime:      time.Hour,
			CommitLevel:          constraintapi.CommitLevelPrimary,
			Source: constraintapi.LeaseSource{
				Service:  constraintapi.ServiceExecutor,
				Location: constraintapi.CallerLocationItemLease,
			},
		}
	}

	resp, ierr := m.Acquire(ctx, req("before"))
	require.NoError(t, ierr)
	require.Len(t, resp.Leases, 1)

	m.Fence()

	_, ierr = m.Acquire(ctx, req("during"))
	require.ErrorIs(t, ierr, ErrFenced)
	require.True(t, ierr.Retryable())

	_, serr := m.SetCapacity(ctx, accountID, "app:x", "sc1", 5)
	require.ErrorIs(t, serr, ErrFenced)

	// no counter changed while fenced.
	chk, uerr, ierr := m.Check(ctx, &constraintapi.CapacityCheckRequest{
		AccountID:     accountID,
		EnvID:         envID,
		FunctionID:    fnID,
		Configuration: cfg,
		Constraints:   items,
	})
	require.NoError(t, uerr)
	require.NoError(t, ierr)
	require.Equal(t, 1, chk.Usage[0].Used)

	// a new log after re-election lets writes run again.
	m.SetLog(NewLog())
	resp2, ierr := m.Acquire(ctx, req("after"))
	require.NoError(t, ierr)
	require.Len(t, resp2.Leases, 1)
}

func TestLogRecSetDropOrderedAfterRecGrantAndReemits(t *testing.T) {
	l := NewLog()
	m, err := NewManager(WithShardName("setdrop-order"), WithLog(l), WithSweepInterval(0))
	require.NoError(t, err)
	t.Cleanup(func() { _ = m.Close() })

	follower, err := NewManager(WithShardName("setdrop-follower"), WithFollower(), WithSweepInterval(0))
	require.NoError(t, err)
	t.Cleanup(func() { _ = follower.Close() })

	set := m.buildSet(uuid.New(), uuid.New(), uuid.New(), uuid.New(), constraintapi.ConstraintConfig{
		FunctionVersion: 1,
		Concurrency:     constraintapi.ConcurrencyConfig{FunctionConcurrency: 10},
	}, []constraintapi.ConstraintItem{{
		Kind: constraintapi.ConstraintKindConcurrency,
		Concurrency: &constraintapi.ConcurrencyConstraint{
			Mode:  enums.ConcurrencyModeStep,
			Scope: enums.ConcurrencyScopeFn,
		},
	}})

	// the drop is queued before the grant on the last buffer, in the same
	// cycle.  Drain must still emit RecSet and RecGrant before RecSetDrop.
	set.dropped.Store(true)
	l.appendDrop(set.id)
	var st acquireState
	m.logAcquire(l, logBuffers-1, set, &st, &Record{
		Kind:        RecGrant,
		SetID:       set.id,
		Seqs:        []uint64{1},
		ExpiresAtMS: 30_000,
		Requested:   1,
		Granted:     1,
	})

	recs, _ := l.Drain(nil)
	require.Len(t, recs, 4)
	require.Equal(t, RecSet, recs[0].Kind)
	require.Equal(t, RecGrant, recs[1].Kind)
	require.Equal(t, RecSetDrop, recs[2].Kind)
	require.Equal(t, RecSetDrop, recs[3].Kind)
	require.NoError(t, follower.Apply(recs))

	// a late grant after the drain sends RecSet again because set.dropped is
	// true, and queues the drop again so the follower deletes the set.
	m.logAcquire(l, logBuffers-1, set, &st, &Record{
		Kind:        RecGrant,
		SetID:       set.id,
		Seqs:        []uint64{2},
		ExpiresAtMS: 30_000,
		Requested:   1,
		Granted:     1,
	})
	recs2, _ := l.Drain(nil)
	require.Len(t, recs2, 3)
	require.Equal(t, RecSet, recs2[0].Kind)
	require.Equal(t, RecGrant, recs2[1].Kind)
	require.Equal(t, RecSetDrop, recs2[2].Kind)
	require.NoError(t, follower.Apply(recs2))
	require.NotContains(t, follower.replSets, set.id)
}
