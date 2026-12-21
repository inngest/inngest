package queuev2

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/stretchr/testify/require"
)

func TestColdClaimReadSelection(t *testing.T) {
	for _, tc := range []struct {
		name                                      string
		provisional, sequential, failover, cancel bool
		promote                                   bool
	}{
		{name: "provisional", provisional: true},
		{name: "confirmed"},
		{name: "sequential", provisional: true, sequential: true},
		{name: "role change", provisional: true, failover: true},
		{name: "canceled read", provisional: true, cancel: true},
		{name: "new sequential provisional", provisional: true, promote: true},
		{name: "new sequential confirmed", promote: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newTestReplica(t, 9929, nil, 1, 1, RolePrimary, nil)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			ptr := makePtr(7, 7, 1)
			for i := range 2 {
				if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptr, ItemID: fmt.Appendf(nil, "cold-%d", i), AtMS: r.clk.NowMS() + 120000 + int64(i),
					Payload: []byte{byte(i + 1)},
				}); err != nil {
					t.Fatal(err)
				}
			}
			if err := r.cstore.FlushSpillBuffers(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := r.cstore.FlushPendingSST(ctx); err != nil {
				t.Fatal(err)
			}
			r.clk.Advance(3 * time.Minute)
			// hold all tenant credit so both readers finish selecting keys
			// before either one can publish a lease.
			buf, err := r.readPool.Acquire(ctx, tenantIDFromL1(ptr.Scope.L1), int(r.readPool.MaxLeaseBytes()))
			if err != nil {
				t.Fatal(err)
			}
			var wg sync.WaitGroup
			defer func() { buf.Release(); cancel(); wg.Wait() }()
			type result struct {
				res ClaimBatchResp
				err error
			}
			req := ClaimBatchReq{Pointer: ptr, MaxItems: 1, Provisional: tc.provisional, Sequential: tc.sequential}
			start := func(ctx context.Context) <-chan result {
				out := make(chan result, 1)
				waits := r.readPool.Waits()
				wg.Add(1)
				go func() {
					defer wg.Done()
					resp, err := r.part.ClaimBatch(ctx, req)
					out <- result{resp, err}
				}()
				for r.readPool.Waits() == waits {
					select {
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					case r := <-out:
						t.Fatalf("unexpected early result %+v", r)
					case <-time.After(time.Millisecond):
					}
				}
				return out
			}
			firstCtx, cancelFirst := context.WithCancel(ctx)
			defer cancelFirst()
			first := start(firstCtx)
			if tc.failover {
				r.part.SetRole(RoleFollower)
				r.part.SetRole(RolePrimary)
			}
			second := start(ctx)
			if tc.promote {
				if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptr, ItemID: []byte("sequential"), AtMS: r.clk.NowMS() + 120000,
					Payload: []byte{3}, Sequential: true,
				}); err != nil {
					t.Fatal(err)
				}
			}
			if r.part.prov.Len() != 0 || r.part.inProg.Len() != 0 {
				t.Fatal("lease exposed before read")
			}
			var a result
			if tc.cancel {
				cancelFirst()
				a = <-first
			}
			buf.Release()
			if !tc.cancel {
				a = <-first
			}
			b := <-second
			check := func(r result, expected byte) {
				t.Helper()
				if r.err != nil || len(r.res.Items) != 1 || !r.res.Items[0].IsCold || string(r.res.Items[0].Payload) != string([]byte{expected}) {
					t.Fatalf("want payload %d, got %+v err %v", expected, r.res, r.err)
				}
			}
			switch {
			case tc.promote:
				if a.err != nil || b.err != nil || len(a.res.Items)+len(b.res.Items) != 0 {
					t.Fatalf("stale parallel selections %+v %+v", a, b)
				}
				if r.part.prov.Len() != 0 || r.part.inProg.Len() != 0 || r.part.StagedSeq() != 3 {
					t.Fatal("parallel selection reserved or staged a sequential item")
				}
				res, err := r.part.ClaimBatch(ctx, req)
				check(result{res, err}, 1)
			case tc.failover:
				if !errors.Is(a.err, queue.ErrFenced) {
					t.Fatalf("old read got %v", a.err)
				}
				check(b, 1)
			case tc.cancel:
				if !errors.Is(a.err, context.Canceled) {
					t.Fatalf("canceled read got %v", a.err)
				}
				check(b, 2)
				res, err := r.part.ClaimBatch(ctx, req)
				check(result{res, err}, 1)
			case tc.sequential:
				if a.err != nil || b.err != nil || len(a.res.Items)+len(b.res.Items) != 1 {
					t.Fatalf("sequential results %+v %+v", a, b)
				}
				if len(a.res.Items) > 0 {
					check(a, 1)
				} else {
					check(b, 1)
				}
			default:
				check(a, 1)
				check(b, 2)
			}
			if len(r.part.prov.reading) != 0 || r.readPool.InUseBytes() != 0 || r.part.arena.Stats().LiveBytes != 0 {
				t.Fatal("claim retained read keys, buffer credit or arena bytes")
			}
		})
	}
}

func TestProvisionalColdClaimWaitsForSequentialEnqueue(t *testing.T) {
	for _, kind := range []string{"enqueue", "batch", "envelope", "external"} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			r := newTestReplica(t, 5845, nil, 1, 1, RolePrimary, nil)
			p := r.part
			ptr := makePtr(1, 1, 1)

			first, err := p.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr, ItemID: []byte("head"), Payload: []byte("body-1"),
				AtMS: r.clk.NowMS() + 120000,
			})
			require.NoError(t, err)
			require.True(t, first.DirectCold)

			second, err := p.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr, ItemID: []byte("second"), Payload: []byte("body-2"),
				AtMS: r.clk.NowMS() + 120001,
			})
			require.NoError(t, err)
			require.True(t, second.DirectCold)
			r.clk.Advance(3 * time.Minute)

			// Reserve the head item provisionally so a second parallel worker skips
			// it and attempts to provisionally claim the second item.
			headClaim, err := p.ClaimBatch(ctx, ClaimBatchReq{
				Pointer:     ptr,
				MaxItems:    1,
				Provisional: true,
			})
			require.NoError(t, err)
			require.Len(t, headClaim.Items, 1)
			require.Equal(t, first.ItemKey, headClaim.Items[0].ItemKey)
			require.Equal(t, int64(1), p.prov.Len())

			next := queue.EnqueueReq{
				Pointer: ptr, ItemID: []byte("tail"), Payload: []byte("body-3"),
				AtMS: r.clk.NowMS() + 120000, Sequential: true,
			}
			p.cfg.DeferEngineApply = kind != "external"
			switch kind {
			case "enqueue":
				_, err = p.Enqueue(ctx, next)
			case "batch":
				_, err = p.EnqueueBatch(ctx, []queue.EnqueueReq{next})
			case "envelope":
				key, kerr := validateEnqueueReq(&next)
				require.NoError(t, kerr)
				env, perr := p.PrepareEnvelope([]WALOp{makeEnqueueWALOp(next, key, r.clk.NowMS())})
				require.NoError(t, perr)
				err = p.StageEnvelope(env)
			case "external":
				p.cfg.HasPendingSequentialEnqueue = func(key queue.PointerKey) bool {
					return key == ptr
				}
			}
			require.NoError(t, err)
			seq := p.StagedSeq()

			req := ClaimBatchReq{Pointer: ptr, MaxItems: 1, Provisional: true}
			got, err := p.ClaimBatch(ctx, req)
			require.NoError(t, err)
			require.True(t, got.RetrySelection)
			require.Empty(t, got.Items)
			require.Equal(t, seq, p.StagedSeq())
			require.Equal(t, int64(1), p.prov.Len())

			// Apply the sequential enqueue and verify the busy head blocks a
			// second sequential claim until the head reservation is released.
			p.cfg.HasPendingSequentialEnqueue = nil
			p.cfg.DeferEngineApply = false
			if kind == "external" {
				_, err = p.Enqueue(ctx, next)
				require.NoError(t, err)
			} else {
				p.CommitUpTo(seq)
				n, aerr := p.ApplyAllCommitted(ctx)
				require.NoError(t, aerr)
				require.Equal(t, 1, n)
			}

			got, err = p.ClaimBatch(ctx, req)
			require.NoError(t, err)
			require.Empty(t, got.Items)
			require.Equal(t, int64(1), p.prov.Len())

			// Expire the head reservation so sequential claim returns head only.
			r.clk.Advance(time.Duration(p.cfg.DefaultProvisionalTTLMS+1000) * time.Millisecond)
			_, err = p.Scavenge(ctx, queue.ScavengeReq{MaxItems: 10})
			require.NoError(t, err)
			require.Zero(t, p.prov.Len())

			got, err = p.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 2, Provisional: true})
			require.NoError(t, err)
			require.False(t, got.RetrySelection)
			require.Len(t, got.Items, 1)
			require.Equal(t, first.ItemKey, got.Items[0].ItemKey)
		})
	}
}

func TestHasPendingSequentialEnqueueSkipsAbortedAndCachesStageEnvelope(t *testing.T) {
	r := newTestReplica(t, 5846, nil, 1, 1, RolePrimary, nil)
	p := r.part
	ptr := makePtr(2, 2, 1)
	otherPtr := makePtr(2, 2, 2)

	// Stage a non-enqueue envelope and verify it is cached as empty without error.
	ackEnv, err := p.PrepareEnvelope([]WALOp{{
		Kind:    OpAckLease,
		NowMS:   r.clk.NowMS(),
		Pointer: ptr,
		ItemKey: queue.HashItemID([]byte("missing")),
	}})
	require.NoError(t, err)
	require.NoError(t, p.StageEnvelope(ackEnv))

	p.commitMu.Lock()
	require.False(t, p.hasPendingSequentialEnqueueLocked(ptr))
	require.Len(t, p.pendingQueue, 1)
	require.True(t, p.pendingQueue[0].sequentialPointersChecked)
	require.Empty(t, p.pendingQueue[0].sequentialPointers)
	p.commitMu.Unlock()

	// Stage a sequential enqueue via StageEnvelope and verify caching avoids re-decoding.
	seqReq := queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("seq-cached"), Payload: []byte("body"),
		AtMS: r.clk.NowMS(), Sequential: true,
	}
	key, err := validateEnqueueReq(&seqReq)
	require.NoError(t, err)
	seqEnv, err := p.PrepareEnvelope([]WALOp{makeEnqueueWALOp(seqReq, key, r.clk.NowMS())})
	require.NoError(t, err)
	require.NoError(t, p.StageEnvelope(seqEnv))

	p.commitMu.Lock()
	require.Len(t, p.pendingQueue, 2)
	q := p.pendingQueue[1]
	require.False(t, q.sequentialPointersChecked)
	require.True(t, p.hasPendingSequentialEnqueueLocked(ptr))
	require.False(t, p.hasPendingSequentialEnqueueLocked(otherPtr))
	require.True(t, q.sequentialPointersChecked)
	require.Equal(t, []queue.PointerKey{ptr}, q.sequentialPointers)

	// Clearing env.Payload verifies subsequent calls read the cache rather than decoding.
	savedPayload := q.env.Payload
	q.env.Payload = nil
	require.True(t, p.hasPendingSequentialEnqueueLocked(ptr))
	q.env.Payload = savedPayload

	// Aborted and already-applied entries must be skipped.
	q.aborted = true
	require.False(t, p.hasPendingSequentialEnqueueLocked(ptr))
	q.aborted = false
	q.applied = true
	require.False(t, p.hasPendingSequentialEnqueueLocked(ptr))
	p.commitMu.Unlock()
}

func TestProvisionalColdClaimFencedBeforeReserve(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r := newTestReplica(t, 5847, nil, 1, 1, RolePrimary, nil)
	p := r.part
	ptr := makePtr(3, 3, 1)

	item, err := p.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("fence-me"), Payload: []byte("payload"),
		AtMS: r.clk.NowMS() + 120000,
	})
	require.NoError(t, err)
	require.True(t, item.DirectCold)
	r.clk.Advance(3 * time.Minute)

	// Block the cold payload read, then hold st.mu across release so ClaimBatch
	// reaches Step 3a after line 1736 and observes a readGen bump at allowReserve().
	buf, err := r.readPool.Acquire(ctx, tenantIDFromL1(ptr.Scope.L1), int(r.readPool.MaxLeaseBytes()))
	require.NoError(t, err)
	releasedBuf := false
	defer func() {
		if !releasedBuf {
			buf.Release()
		}
	}()

	type result struct {
		resp ClaimBatchResp
		err  error
	}
	waits := r.readPool.Waits()
	done := make(chan result, 1)
	go func() {
		resp, cerr := p.ClaimBatch(ctx, ClaimBatchReq{
			Pointer:     ptr,
			MaxItems:    1,
			Provisional: true,
		})
		done <- result{resp, cerr}
	}()

	for r.readPool.Waits() == waits {
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case res := <-done:
			t.Fatalf("unexpected early claim result: %+v", res)
		case <-time.After(time.Millisecond):
		}
	}

	st := &p.stripes[ptr.StripeIndex()]
	st.mu.Lock()
	buf.Release()
	releasedBuf = true
	// Give the reader time to finish the cold read, pass the post-read check,
	// and block waiting for st.mu before bumping readGen.
	time.Sleep(10 * time.Millisecond)
	for r.readPool.InUseBytes() > 0 {
		time.Sleep(time.Millisecond)
	}
	// Bump readGen under st.mu (QueueStripe -> QueueProv is strict lockrank order).
	p.prov.ClearAll()
	st.mu.Unlock()

	res := <-done
	require.ErrorIs(t, res.err, queue.ErrFenced)
	require.Empty(t, res.resp.Items)
	require.Zero(t, p.prov.Len())
}
