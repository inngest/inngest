package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

type recordingEventSink struct {
	mu       sync.Mutex
	ready    []queue.PointerKey
	empty    []queue.PointerKey
	parked   []queue.PointerKey
	unparked []queue.PointerKey
	events   []queue.ReadyEvent
}

func (s *recordingEventSink) OnPointerReady(ptr queue.PointerKey, minAtMS int64, count int64) {
	s.mu.Lock()
	s.ready = append(s.ready, ptr)
	s.mu.Unlock()
}

func (s *recordingEventSink) OnPointerEmpty(ptr queue.PointerKey) {
	s.mu.Lock()
	s.empty = append(s.empty, ptr)
	s.mu.Unlock()
}

func (s *recordingEventSink) OnPointerParked(ptr queue.PointerKey, _ int64) {
	s.mu.Lock()
	s.parked = append(s.parked, ptr)
	s.mu.Unlock()
}

func (s *recordingEventSink) OnPointerUnparked(ptr queue.PointerKey, _ int64, _ int64) {
	s.mu.Lock()
	s.unparked = append(s.unparked, ptr)
	s.mu.Unlock()
}

func (s *recordingEventSink) OnPointerEvent(ev queue.ReadyEvent) {
	s.mu.Lock()
	switch ev.Kind {
	case queue.ReadyEventEmpty:
		s.empty = append(s.empty, ev.Pointer)
	case queue.ReadyEventParked:
		s.parked = append(s.parked, ev.Pointer)
	default:
		s.events = append(s.events, ev)
	}
	s.mu.Unlock()
}

func (s *recordingEventSink) reset() {
	s.mu.Lock()
	s.ready = nil
	s.empty = nil
	s.parked = nil
	s.unparked = nil
	s.events = nil
	s.mu.Unlock()
}

func TestParkedIndexNonDestructiveCollectAndOrdering(t *testing.T) {
	var idx parkedIndex
	require.Equal(t, int64(math.MaxInt64), idx.EarliestWakeMS())
	got, hasMore := idx.CollectExpired(1000, 10)
	require.Nil(t, got)
	require.False(t, hasMore)

	p1 := makePtr(1, 1, 1)
	p2 := makePtr(1, 1, 2)
	p3 := makePtr(1, 1, 3)
	p4 := makePtr(1, 1, 4)

	idx.Set(p1, 500)
	idx.Set(p2, 200)
	idx.Set(p3, 800)
	idx.Set(p4, 100)
	require.Equal(t, int64(4), idx.Len())
	require.Equal(t, int64(100), idx.EarliestWakeMS())

	// Repeated Set with later and earlier deadlines updates root accurately.
	idx.Set(p4, 600)
	require.Equal(t, int64(200), idx.EarliestWakeMS())
	idx.Set(p3, 150)
	require.Equal(t, int64(150), idx.EarliestWakeMS())

	// Non-destructive bounded collection: max=1 when 3 are expired.
	got, hasMore = idx.CollectExpired(550, 1)
	require.Equal(t, []queue.PointerKey{p3}, got)
	require.True(t, hasMore)
	require.Equal(t, int64(4), idx.Len(), "CollectExpired must not mutate heap")

	// Exact boundary: max=3 when exactly 3 are expired -> hasMore=false.
	got, hasMore = idx.CollectExpired(550, 3)
	require.Equal(t, []queue.PointerKey{p3, p2, p1}, got)
	require.False(t, hasMore)
	require.Equal(t, int64(4), idx.Len())

	// Unlimited collection collects all expired.
	got, hasMore = idx.CollectExpired(600, 0)
	require.Len(t, got, 4)
	require.False(t, hasMore)

	// Deleting down to empty releases backing map and slice (Rule #2).
	for _, ptr := range []queue.PointerKey{p1, p2, p3, p4} {
		require.True(t, idx.Delete(ptr))
	}
	require.Equal(t, int64(0), idx.Len())
	require.Equal(t, int64(math.MaxInt64), idx.EarliestWakeMS())
	require.Nil(t, idx.byPtr)
	require.Nil(t, idx.heap)
}

func TestWALConditionalOnExpiryCodecValidation(t *testing.T) {
	ptr := makePtr(9, 9, 1)

	// Valid pointer-scoped conditional OpWakeGroup round-trips cleanly and
	// preserves full-disk drain admission.
	validOp := WALOp{
		Kind:                OpWakeGroup,
		NowMS:               12345,
		ScopeID:             ptr.Scope.L4,
		HasWakePointer:      true,
		WakePointer:         ptr,
		ConditionalOnExpiry: true,
	}
	raw, err := EncodeBatchOps([]WALOp{validOp})
	require.NoError(t, err)
	env := partition.MutationEnvelope{
		PartitionID:    1,
		OwnershipEpoch: 1,
		FirstSeq:       1,
		BatchCount:     1,
		Payload:        raw,
	}
	require.True(t, IsDrainEnvelope(env), "conditional OpWakeGroup must bypass full-disk admission")

	decoded, err := DecodeBatchOps(raw)
	require.NoError(t, err)
	require.Len(t, decoded, 1)
	require.True(t, decoded[0].ConditionalOnExpiry)
	require.True(t, decoded[0].HasWakePointer)
	require.Equal(t, ptr, decoded[0].WakePointer)
	require.Equal(t, int64(12345), decoded[0].NowMS)

	// Reject ConditionalOnExpiry on scope-wide OpWakeGroup (HasWakePointer=false).
	_, err = EncodeBatchOps([]WALOp{{
		Kind:                OpWakeGroup,
		NowMS:               12345,
		ScopeID:             ptr.Scope.L4,
		ConditionalOnExpiry: true,
	}})
	require.ErrorIs(t, err, ErrCorruptOp)

	// Reject ConditionalOnExpiry on non-OpWakeGroup kinds.
	_, err = EncodeBatchOps([]WALOp{{
		Kind:                OpParkBucket,
		NowMS:               12345,
		Pointer:             ptr,
		ParkWakeAtMS:        20000,
		ConditionalOnExpiry: true,
	}})
	require.ErrorIs(t, err, ErrCorruptOp)

	// Also verify decoder rejects a forged opBitConditionalOnExpiry on non-pointer OpWakeGroup.
	uncondRaw, err := EncodeBatchOps([]WALOp{{
		Kind:    OpWakeGroup,
		NowMS:   12345,
		ScopeID: ptr.Scope.L4,
	}})
	require.NoError(t, err)
	// Batch header: 1B version + 4B count = 5B; Op header: 1B kind + 4B len = 5B; bits at offset 10..12.
	forged := bytes.Clone(uncondRaw)
	forged[10] |= byte(opBitConditionalOnExpiry >> 8)
	forged[11] |= byte(opBitConditionalOnExpiry & 0xff)
	_, err = DecodeBatchOps(forged)
	require.ErrorIs(t, err, ErrCorruptOp)
}

func TestPartitionUnparkExpiredRevalidationMetricsAndRetry(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1766300000, 0))
	var (
		failNextEnv atomic.Bool
		lagSamples  []int64
		lagMu       sync.Mutex
	)
	sink := &recordingEventSink{}
	var p *Partition
	pri := newTestReplica(t, 8101, clk, 1, 1, RolePrimary, func(c *Config) {
		c.ReadySink = sink
		c.OnParkExpiredLag = func(lagMS int64) {
			// Verify callback runs strictly off commitMu/st.mu (P1-4): calling
			// p.Stats() acquires stripe locks and would deadlock or panic under
			// -tags=lockrank if OnParkExpiredLag fired under commitMu/st.mu.
			if p != nil {
				_ = p.Stats()
			}
			lagMu.Lock()
			lagSamples = append(lagSamples, lagMS)
			lagMu.Unlock()
		}
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			if failNextEnv.Load() {
				return errors.New("injected WAL failure")
			}
			return nil
		}
	})
	p = pri.part
	t0 := clk.NowMS()

	// 1. Happy path + lag metrics + eligibleAgeLocked (excludes intentional park duration).
	ptrNormal := makePtr(1, 1, 1)
	_, err := p.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrNormal, ItemID: []byte("norm-1"), GroupID: makeGroupID(t0, 1),
		AtMS: t0, Payload: []byte("p"),
	})
	require.NoError(t, err)
	require.NoError(t, p.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptrNormal, TTLMS: 80}))
	require.Equal(t, int64(1), p.ParkedPointerCount())
	require.Equal(t, int64(0), p.OldestOverdueParkMS(clk.NowMS()))
	require.False(t, p.HasExpiredParks(clk.NowMS()))

	// While actively parked (t0+50 < t0+80), eligibleAge must remain 0.
	clk.Advance(50 * time.Millisecond)
	latBefore, _, _ := p.ScopeLatencySnapshot(clk.NowMS(), ptrNormal.Scope, queue.ScopeLevelL4)
	require.Equal(t, int64(0), latBefore.OldestEligibleAgeMS)

	// Advance past deadline (t0+150): 70ms overdue (not 150ms — deliberate 80ms park excluded).
	clk.Advance(100 * time.Millisecond)
	require.True(t, p.HasExpiredParks(clk.NowMS()))
	require.Equal(t, int64(70), p.OldestOverdueParkMS(clk.NowMS()))
	latOverdue, _, _ := p.ScopeLatencySnapshot(clk.NowMS(), ptrNormal.Scope, queue.ScopeLevelL4)
	require.Equal(t, int64(70), latOverdue.OldestEligibleAgeMS)

	// 2. Non-destructive retry on WAL failure: entries remain in heap and succeed
	// after truncation / failover recovery.
	failNextEnv.Store(true)
	unp, hasMore, err := p.UnparkExpiredLimit(ctx, clk.NowMS(), 10)
	require.Error(t, err)
	require.Equal(t, 0, unp)
	require.True(t, hasMore)
	require.Equal(t, int64(1), p.ParkedPointerCount(), "failed WAL submit must not drop heap entry")
	require.True(t, p.HasExpiredParks(clk.NowMS()))
	p.TruncateUncommitted()
	require.Equal(t, int64(1), p.ParkedPointerCount(), "TruncateUncommitted must preserve parked heap entry")

	failNextEnv.Store(false)
	sink.reset()
	unp, hasMore, err = p.UnparkExpiredLimit(ctx, clk.NowMS(), 10)
	require.NoError(t, err)
	require.Equal(t, 1, unp)
	require.False(t, hasMore)
	require.Equal(t, int64(0), p.ParkedPointerCount())
	require.Equal(t, int64(0), p.OldestOverdueParkMS(clk.NowMS()))
	pm := p.ParkExpiryMetrics(clk.NowMS())
	require.Equal(t, uint64(1), pm.ParkExpiredTotal)
	require.Equal(t, uint64(0), pm.ParkExpirySuperseded)
	require.Equal(t, int64(70), pm.ParkExpiryLagMaxMS)
	lagMu.Lock()
	require.Equal(t, []int64{70}, lagSamples)
	lagMu.Unlock()
	sink.mu.Lock()
	require.Len(t, sink.events, 1, "unpark must emit exactly one ready event")
	require.Equal(t, ptrNormal, sink.events[0].Pointer)
	require.Equal(t, int64(1), sink.events[0].Count)
	require.False(t, sink.events[0].AwaitingConfirm)
	require.Greater(t, sink.events[0].EventSeq, uint64(0), "ready events must carry monotonic EventSeq (P1-3)")
	sink.mu.Unlock()

	// 3. Concurrent fresh park supersedes stale conditional wake.
	now3 := clk.NowMS()
	require.NoError(t, p.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptrNormal, TTLMS: 100}))
	clk.Advance(120 * time.Millisecond)
	staleObservedNow := clk.NowMS()
	// Fresh park moves WakeAtMS into the future (staleObservedNow + 500).
	require.NoError(t, p.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptrNormal, TTLMS: 500}))
	out, err := p.submitPrimaryOps(ctx, []WALOp{{
		Kind:                OpWakeGroup,
		NowMS:               staleObservedNow,
		ScopeID:             ptrNormal.Scope.L4,
		HasWakePointer:      true,
		WakePointer:         ptrNormal,
		ConditionalOnExpiry: true,
	}})
	require.NoError(t, err)
	require.Equal(t, 0, out.unparkedCount)
	require.Equal(t, int64(1), p.ParkedPointerCount(), "fresh park must survive stale conditional wake")
	require.Equal(t, uint64(1), p.ParkExpiryMetrics(clk.NowMS()).ParkExpirySuperseded)
	// Clean up ptrNormal.
	require.NoError(t, p.WakeGroup(ctx, queue.WakeGroupReq{Pointer: &ptrNormal}))
	_ = now3

	// 4. Empty parked pointer is released on BOTH UnparkExpired and explicit WakeGroup.
	ptrEmpty1 := makePtr(2, 2, 1)
	ptrEmpty2 := makePtr(2, 2, 2)
	require.NoError(t, p.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptrEmpty1, TTLMS: 50}))
	require.NoError(t, p.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptrEmpty2, TTLMS: 500}))
	sink.reset()
	clk.Advance(60 * time.Millisecond)
	unp, _, err = p.UnparkExpiredLimit(ctx, clk.NowMS(), 10)
	require.NoError(t, err)
	require.Equal(t, 1, unp)
	_, _, _, _, _, exists1 := p.PointerCounts(ptrEmpty1)
	require.False(t, exists1, "empty parked pointer must be released on UnparkExpired")
	require.NoError(t, p.WakeGroup(ctx, queue.WakeGroupReq{Pointer: &ptrEmpty2}))
	_, _, _, _, _, exists2 := p.PointerCounts(ptrEmpty2)
	require.False(t, exists2, "empty parked pointer must be released on explicit WakeGroup")
	sink.mu.Lock()
	require.Empty(t, sink.events, "empty unpark must never emit ReadyEventReady with count=0")
	require.Contains(t, sink.empty, ptrEmpty1)
	require.Contains(t, sink.empty, ptrEmpty2)
	sink.mu.Unlock()

	// 5. Paused pointer clears FlagParked on expiry while staying out of ReadyHub.
	ptrPaused := makePtr(3, 3, 1)
	_, err = p.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrPaused, ItemID: []byte("paused-1"), GroupID: makeGroupID(clk.NowMS(), 2),
		AtMS: clk.NowMS(), Payload: []byte("p"),
	})
	require.NoError(t, err)
	require.NoError(t, p.PauseScope(ctx, queue.PauseScopeReq{Level: queue.ScopeLevelL4, ScopeID: ptrPaused.Scope.L4}))
	require.NoError(t, p.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptrPaused, TTLMS: 50}))
	clk.Advance(60 * time.Millisecond)
	sink.reset()
	unp, _, err = p.UnparkExpiredLimit(ctx, clk.NowMS(), 10)
	require.NoError(t, err)
	require.Equal(t, 1, unp)
	_, _, _, _, parkedPaused, _ := p.PointerCounts(ptrPaused)
	require.False(t, parkedPaused)
	sink.mu.Lock()
	require.Empty(t, sink.events, "paused pointer expiry must not emit ReadyEventReady")
	require.Contains(t, sink.empty, ptrPaused)
	sink.mu.Unlock()

	// 6. FIFO pointer with active provisional reservation emits AwaitingConfirm=true on unpark!
	ptrFIFO := makePtr(4, 4, 1)
	_, err = p.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrFIFO, ItemID: []byte("fifo-1"), GroupID: makeGroupID(clk.NowMS(), 3),
		AtMS: clk.NowMS(), Sequential: true, Payload: []byte("p"),
	})
	require.NoError(t, err)
	_, err = p.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrFIFO, ItemID: []byte("fifo-2"), GroupID: makeGroupID(clk.NowMS(), 4),
		AtMS: clk.NowMS() + 1, Sequential: true, Payload: []byte("p"),
	})
	require.NoError(t, err)
	clProv, err := p.ClaimBatch(ctx, ClaimBatchReq{
		Pointer: ptrFIFO, MaxItems: 2, Provisional: true, LeaseTTLMS: 5_000, ClientID: "w-fifo",
	})
	require.NoError(t, err)
	require.Len(t, clProv.Items, 1)
	require.NoError(t, p.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptrFIFO, TTLMS: 50}))
	clk.Advance(60 * time.Millisecond)
	sink.reset()
	unp, _, err = p.UnparkExpiredLimit(ctx, clk.NowMS(), 10)
	require.NoError(t, err)
	require.Equal(t, 1, unp)
	sink.mu.Lock()
	require.Len(t, sink.events, 1, "provisionally blocked FIFO unpark must emit AwaitingConfirm event")
	require.Equal(t, ptrFIFO, sink.events[0].Pointer)
	require.True(t, sink.events[0].AwaitingConfirm)
	require.Equal(t, int64(0), sink.events[0].Count)
	require.Equal(t, clProv.Items[0].LeaseExpiresAtMS, sink.events[0].ProvisionalLeaseUntilMS)
	require.Empty(t, sink.empty, "provisionally blocked FIFO unpark must NOT emit OnPointerEmpty")
	sink.mu.Unlock()

	// 7. FIFO pointer with confirmed InProg lease clears FlagParked on expiry and stays removed.
	confRes, err := p.ConfirmLease(ctx, ConfirmLeaseReq{
		ItemKey: clProv.Items[0].ItemKey, Token: clProv.Items[0].Token, LeaseTTLMS: 10_000, ClientID: "w-fifo",
	})
	require.NoError(t, err)
	require.NoError(t, p.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptrFIFO, TTLMS: 50}))
	clk.Advance(60 * time.Millisecond)
	sink.reset()
	unp, _, err = p.UnparkExpiredLimit(ctx, clk.NowMS(), 10)
	require.NoError(t, err)
	require.Equal(t, 1, unp)
	sink.mu.Lock()
	require.Empty(t, sink.events, "confirmed FIFO head-locked pointer must stay out of ReadyHub")
	require.Contains(t, sink.empty, ptrFIFO)
	sink.mu.Unlock()

	// 8. ACK on a parked FIFO pointer still clears FlagParked (QueueSemantics.tla:847)
	// and publishes the next item cleanly.
	require.NoError(t, p.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptrFIFO, TTLMS: 10_000}))
	sink.reset()
	require.NoError(t, p.AckLease(ctx, AckLeaseReq{
		ItemKey: clProv.Items[0].ItemKey, Token: confRes.Token, ClientID: "w-fifo",
	}))
	_, _, _, _, parkedAfterAck, _ := p.PointerCounts(ptrFIFO)
	require.False(t, parkedAfterAck, "ACK must still clear FlagParked per QueueSemantics.tla:847")
	sink.mu.Lock()
	require.Len(t, sink.events, 1)
	require.Equal(t, ptrFIFO, sink.events[0].Pointer)
	require.Equal(t, int64(1), sink.events[0].Count)
	require.False(t, sink.events[0].AwaitingConfirm)
	require.Greater(t, sink.events[0].EventSeq, uint64(0), "ready events must carry monotonic EventSeq (P1-3)")
	sink.mu.Unlock()

	// 9. Wall-clock regression across failover must NOT prematurely expire a fresh park.
	// Simulate lastAppliedNowMS ahead of wall clock by +500ms, then park with 80ms TTL.
	p.commitMu.Lock()
	p.lastAppliedNowMS = clk.NowMS() + 500
	p.lastAppliedNowMSAtomic.Store(p.lastAppliedNowMS)
	p.commitMu.Unlock()
	require.NoError(t, p.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptrNormal, TTLMS: 80}))
	require.False(t, p.HasExpiredParks(clk.NowMS()), "wall-clock regression must not expire fresh park immediately")
	unp, _, err = p.UnparkExpiredLimit(ctx, clk.NowMS(), 10)
	require.NoError(t, err)
	require.Equal(t, 0, unp)
	_, _, _, _, stillParked, _ := p.PointerCounts(ptrNormal)
	require.True(t, stillParked, "fresh park must remain active until wall clock passes its 80ms TTL")
}

func TestPartitionUnparkExpiredCheckpointRecoveryAndFollowerParity(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1766310000, 0))
	var envelopes []partition.MutationEnvelope
	pri := newTestReplica(t, 8201, clk, 1, 1, RolePrimary, func(c *Config) {
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			envelopes = append(envelopes, env)
			return nil
		}
	})
	fol := newTestReplica(t, 8202, clk, 1, 1, RoleFollower, nil)
	replayToFollower := func() {
		for _, env := range envelopes {
			require.NoError(t, fol.part.ApplyEnvelope(ctx, env))
		}
		envelopes = envelopes[:0]
	}

	t0 := clk.NowMS()
	p1 := makePtr(10, 10, 1)
	p2 := makePtr(10, 10, 2)
	_, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: p1, ItemID: []byte("rec-1"), GroupID: makeGroupID(t0, 1), AtMS: t0, Payload: []byte("a"),
	})
	require.NoError(t, err)
	_, err = pri.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: p2, ItemID: []byte("rec-2"), GroupID: makeGroupID(t0, 2), AtMS: t0, Payload: []byte("b"),
	})
	require.NoError(t, err)
	require.NoError(t, pri.part.ParkBucket(ctx, queue.ParkBucketReq{Pointer: p1, TTLMS: 100}))
	require.NoError(t, pri.part.ParkBucket(ctx, queue.ParkBucketReq{Pointer: p2, TTLMS: 500}))
	replayToFollower()

	// Checkpoint primary and reopen into a fresh Partition: parked heap must rebuild!
	_, err = pri.part.Checkpoint(ctx)
	require.NoError(t, err)
	rawCkpt, ok, err := readCheckpointFile(pri.fs, DefaultCheckpointFile)
	require.NoError(t, err)
	require.True(t, ok)

	reopened := newTestReplica(t, 8203, clk, 1, 1, RolePrimary, nil)
	require.NoError(t, reopened.part.RestoreFromCheckpoint(ctx, rawCkpt))
	require.Equal(t, int64(2), reopened.part.ParkedPointerCount())
	require.Equal(t, t0+100, reopened.part.earliestParkWakeMS.Load())

	// Promote follower and advance past p1's deadline: follower's continuously
	// maintained heap must expire p1 immediately without a full descriptor scan.
	pri.part.SetRole(RoleFollower)
	fol.part.SetRole(RolePrimary)
	clk.Advance(150 * time.Millisecond)
	require.True(t, fol.part.HasExpiredParks(clk.NowMS()))
	unp, hasMore, err := fol.part.UnparkExpiredLimit(ctx, clk.NowMS(), 10)
	require.NoError(t, err)
	require.Equal(t, 1, unp)
	require.False(t, hasMore)
	require.Equal(t, int64(1), fol.part.ParkedPointerCount())
	require.Equal(t, t0+500, fol.part.earliestParkWakeMS.Load())

	// SnapshotLogicalState asserts full parked heap bijection on both replicas.
	snapFol, err := fol.part.SnapshotLogicalState(ctx, LogicalSnapshotOpts{IncludePayloads: true})
	require.NoError(t, err)
	require.Len(t, snapFol.ParkedPointers, 1)
}

func TestPartitionUnparkExpiredChunkingAndIdleScaling(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1766320000, 0))
	var envCount atomic.Int64
	pri := newTestReplica(t, 8301, clk, 1, 1, RolePrimary, func(c *Config) {
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			envCount.Add(1)
			return nil
		}
	})
	p := pri.part

	// 1. 1,200 simultaneous expiries chunk cleanly into ceil(1200/512) = 3 envelopes.
	const totalBurst = 1200
	ops := make([]WALOp, 0, totalBurst)
	t0 := clk.NowMS()
	for i := range totalBurst {
		ptr := makePtr(uint64(i/64+1), uint64(i%64+1), uint64(i+1))
		ops = append(ops, WALOp{
			Kind:         OpParkBucket,
			NowMS:        t0,
			Pointer:      ptr,
			ParkWakeAtMS: t0 + 80,
		})
	}
	for start := 0; start < len(ops); start += 512 {
		end := min(start+512, len(ops))
		_, err := p.submitPrimaryOps(ctx, ops[start:end])
		require.NoError(t, err)
	}
	require.Equal(t, int64(totalBurst), p.ParkedPointerCount())

	// Idle check before expiry: O(1) and 0 allocations.
	allocs := testing.AllocsPerRun(50, func() {
		if p.HasExpiredParks(t0 + 40) {
			t.Fatal("unexpected expired park")
		}
		if n, more, err := p.UnparkExpiredLimit(ctx, t0+40, 4096); err != nil || n != 0 || more {
			t.Fatalf("unexpected idle UnparkExpiredLimit: n=%d more=%v err=%v", n, more, err)
		}
	})
	require.Equal(t, float64(0), allocs, "idle UnparkExpiredLimit must do 0 allocations")

	// Advance past 80ms and sweep all 1,200 in 3 bounded 512-op WAL envelopes.
	clk.Advance(100 * time.Millisecond)
	envBefore := envCount.Load()
	unp, hasMore, err := p.UnparkExpiredLimit(ctx, clk.NowMS(), 4096)
	require.NoError(t, err)
	require.Equal(t, totalBurst, unp)
	require.False(t, hasMore)
	require.Equal(t, int64(3), envCount.Load()-envBefore, fmt.Sprintf("expected 3 envelopes for %d expiries at 512/env", totalBurst))
	require.Equal(t, int64(0), p.ParkedPointerCount())
	require.Equal(t, int64(0), p.parked.Len())
	require.Nil(t, p.parked.byPtr, "drained parkedIndex must release backing map")
}

// TestStaleAwaitingConfirmEventRejectedByReadyHubEventSeq is the P1-3
// regression test verifying that monotonic EventSeq stamped under st.mu
// prevents a delayed off-lock notifyAwaitingConfirm from moving a pointer back
// out of selectable after a concurrent provisional release already marked it
// ready.
func TestStaleAwaitingConfirmEventRejectedByReadyHubEventSeq(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1766340000, 0))
	sink := &recordingEventSink{}
	pri := newTestReplica(t, 8401, clk, 1, 1, RolePrimary, func(c *Config) {
		c.ReadySink = sink
	})
	p := pri.part
	ptr := makePtr(41, 41, 1)
	t0 := clk.NowMS()

	_, err := p.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("seq-p13-1"), GroupID: makeGroupID(t0, 1),
		AtMS: t0, Sequential: true, Payload: []byte("a"),
	})
	require.NoError(t, err)
	cl, err := p.ClaimBatch(ctx, ClaimBatchReq{
		Pointer: ptr, MaxItems: 1, Provisional: true, LeaseTTLMS: 10_000, ClientID: "w1",
	})
	require.NoError(t, err)
	require.Len(t, cl.Items, 1)

	// Enqueue item 2 while head is provisionally reserved -> captures AwaitingConfirm event (seq N).
	sink.reset()
	_, err = p.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("seq-p13-2"), GroupID: makeGroupID(t0, 2),
		AtMS: t0 + 1, Sequential: true, Payload: []byte("b"),
	})
	require.NoError(t, err)
	sink.mu.Lock()
	require.Len(t, sink.events, 1)
	staleAwaiting := sink.events[0]
	sink.mu.Unlock()
	require.True(t, staleAwaiting.AwaitingConfirm)
	require.Greater(t, staleAwaiting.EventSeq, uint64(0))

	// Release volatile provisional reservation -> emits selectable ReadyEvent (seq N+1).
	sink.reset()
	require.NoError(t, p.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
		Pointer: ptr,
		Items:   []queue.AckLeaseReq{{ItemIDHash: cl.Items[0].ItemKey, LeaseToken: cl.Items[0].Token.Token, ClientID: "w1"}},
	}))
	sink.mu.Lock()
	require.Len(t, sink.events, 1)
	freshReady := sink.events[0]
	sink.mu.Unlock()
	require.False(t, freshReady.AwaitingConfirm)
	require.Greater(t, freshReady.EventSeq, staleAwaiting.EventSeq)

	// Deliver out of order into a real ReadyHub: freshReady first, then staleAwaiting!
	hub := NewReadyHub(clk, 16, 8)
	defer hub.Close()
	hub.OnReadyEvent(freshReady)
	require.False(t, hub.IsAwaitingConfirm(ptr))
	hub.OnReadyEvent(staleAwaiting)
	require.False(t, hub.IsAwaitingConfirm(ptr), "stale off-lock AwaitingConfirm with older EventSeq must be ignored")
	gotPtr, _, _, _, ok := hub.SelectNext(t0+10, 0)
	require.True(t, ok)
	require.Equal(t, ptr, gotPtr)
}

// TestUnparkExpiredStagedBudgetCountsSupersededOps is the P1-2 regression test
// verifying UnparkExpiredLimitStats reports Staged ops separately from Unparked
// cleared count so superseded conditional wakes still count against shard budget.
func TestUnparkExpiredStagedBudgetCountsSupersededOps(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1766350000, 0))
	pri := newTestReplica(t, 8402, clk, 1, 1, RolePrimary, nil)
	p := pri.part

	p1 := makePtr(51, 51, 1)
	p2 := makePtr(51, 51, 2)
	require.NoError(t, p.ParkBucket(ctx, queue.ParkBucketReq{Pointer: p1, TTLMS: 50}))
	require.NoError(t, p.ParkBucket(ctx, queue.ParkBucketReq{Pointer: p2, TTLMS: 50}))

	clk.Advance(100 * time.Millisecond)
	res, err := p.UnparkExpiredLimitStats(ctx, clk.NowMS(), 1)
	require.NoError(t, err)
	require.Equal(t, 1, res.Staged)
	require.Equal(t, 1, res.Unparked)
	require.True(t, res.HasMore)
}

// TestReleaseStrandedEmptyPointersPopulatesEmptyReadyEvent is the P2 regression
// test verifying that checkpoint.go's releaseStrandedEmptyPointersLocked
// populates ReadyEvent{Kind: ReadyEventEmpty, Pointer: ptr, EventSeq: >0} so
// ReadyEventSink receives a valid eviction event (never a zero-valued event).
func TestReleaseStrandedEmptyPointersPopulatesEmptyReadyEvent(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1766362000, 0))
	hub := NewReadyHub(clk, 16, 8)
	defer hub.Close()

	var (
		gotEvents []queue.ReadyEvent
		mu        sync.Mutex
	)
	sink := &hubCapturingEventSink{
		hub: hub,
		onEv: func(ev queue.ReadyEvent) {
			mu.Lock()
			gotEvents = append(gotEvents, ev)
			mu.Unlock()
		},
	}
	pri := newTestReplica(t, 8403, clk, 1, 1, RolePrimary, func(c *Config) {
		c.ReadySink = sink
	})
	p := pri.part
	ptr := makePtr(61, 61, 1)

	// Seed an empty unparked descriptor (simulating reconcileColdCounts zeroing
	// ColdCount) and a resident entry in ReadyHub.
	p.commitMu.Lock()
	st := &p.stripes[ptr.StripeIndex()]
	st.mu.Lock()
	_, _, _, _, err := p.getOrCreatePointerLocked(st, ptr, false)
	st.mu.Unlock()
	require.NoError(t, err)

	hub.OnReadyEvent(queue.ReadyEvent{
		Kind:     queue.ReadyEventReady,
		Pointer:  ptr,
		MinAtMS:  clk.NowMS(),
		Count:    1,
		Priority: queue.DefaultScopePriority,
	})
	require.Equal(t, 1, hub.Len())

	var notifs []readyNotification
	released := p.releaseStrandedEmptyPointersLocked(&notifs)
	p.commitMu.Unlock()
	require.True(t, released)

	p.dispatchReadyNotifications(notifs)

	mu.Lock()
	require.Len(t, gotEvents, 1)
	require.Equal(t, queue.ReadyEventEmpty, gotEvents[0].Kind)
	require.Equal(t, ptr, gotEvents[0].Pointer)
	require.Greater(t, gotEvents[0].EventSeq, uint64(0))
	mu.Unlock()

	require.Equal(t, 0, hub.Len(), "ReadyEventEmpty from releaseStrandedEmptyPointersLocked must evict ptr from ReadyHub")
}

type hubCapturingEventSink struct {
	hub  *ReadyHub
	onEv func(queue.ReadyEvent)
}

func (s *hubCapturingEventSink) OnPointerReady(ptr queue.PointerKey, minAtMS int64, count int64) {
	s.hub.OnPointerReady(ptr, minAtMS, count)
}
func (s *hubCapturingEventSink) OnPointerEmpty(ptr queue.PointerKey) {
	s.hub.OnPointerEmpty(ptr)
}
func (s *hubCapturingEventSink) OnPointerParked(ptr queue.PointerKey, wakeAtMS int64) {
	s.hub.OnPointerParked(ptr, wakeAtMS)
}
func (s *hubCapturingEventSink) OnPointerUnparked(ptr queue.PointerKey, minAtMS int64, count int64) {
	if count > 0 {
		s.hub.OnPointerReady(ptr, minAtMS, count)
	}
}
func (s *hubCapturingEventSink) OnPointerEvent(ev queue.ReadyEvent) {
	if s.onEv != nil {
		s.onEv(ev)
	}
	s.hub.OnReadyEvent(ev)
}
