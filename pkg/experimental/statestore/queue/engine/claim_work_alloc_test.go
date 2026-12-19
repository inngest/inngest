package engine

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

type noopReadTermVerifier struct{}

func (noopReadTermVerifier) VerifyClaimReadTerm(uint64) error { return nil }

type recordingReadTermVerifier struct {
	err       error
	lastTerm  atomic.Uint64
	callCount atomic.Int64
}

func (v *recordingReadTermVerifier) VerifyClaimReadTerm(termBefore uint64) error {
	v.lastTerm.Store(termBefore)
	v.callCount.Add(1)
	return v.err
}

func openAllocBenchShard(tb testing.TB) (*Shard, *ReadyHub, *sim.SimClock) {
	tb.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
	fs := sim.NewSimFS(sim.NewRand(9101))
	w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		tb.Fatalf("wal.Open: %v", err)
	}
	hub := NewReadyHub(clk, 0, 0)
	s, err := OpenShard(ctx, ShardOptions{
		ShardID:  1,
		VShard:   1,
		WAL:      w,
		Clock:    clk,
		Term:     1,
		Observer: hub,
	})
	if err != nil {
		_ = w.Close()
		tb.Fatalf("OpenShard: %v", err)
	}
	tb.Cleanup(func() {
		_ = s.Close()
		_ = w.Close()
	})
	return s, hub, clk
}

func TestTryClaimWorkOnce_TablePinnerZeroAllocEmptyScan(t *testing.T) {
	s, hub, clk := openAllocBenchShard(t)
	ctx := context.Background()
	hasMat := s.HasMaterializablePendingFinalizes
	fenceCh := s.FenceCh()

	depsPinned := ClaimWorkDeps{
		Clock:                             clk,
		Hub:                               hub,
		TablePinner:                       s,
		HasMaterializablePendingFinalizes: hasMat,
		FenceCh:                           fenceCh,
		ReadTermVerifier:                  noopReadTermVerifier{},
		ReadTermBefore:                    1,
	}
	req := queue.ClaimWorkReq{
		MaxItems:    4,
		LeaseTTLMS:  2_000,
		Provisional: true,
		LookaheadMS: 100,
	}

	// Warm up ReadyHub external probe cache and runtime state.
	if _, err := TryClaimWorkOnce(ctx, depsPinned, req); err != nil {
		t.Fatalf("warmup TryClaimWorkOnce: %v", err)
	}

	pinnedAllocs := testing.AllocsPerRun(200, func() {
		if _, err := TryClaimWorkOnce(ctx, depsPinned, req); err != nil {
			t.Fatalf("TryClaimWorkOnce(TablePinner): %v", err)
		}
	})

	depsLegacy := ClaimWorkDeps{
		Clock:                             clk,
		Hub:                               hub,
		WithTable:                         s.WithTable,
		HasMaterializablePendingFinalizes: hasMat,
		FenceCh:                           fenceCh,
		VerifyBeforeRecord:                func() error { return nil },
	}
	legacyAllocs := testing.AllocsPerRun(200, func() {
		if _, err := TryClaimWorkOnce(ctx, depsLegacy, req); err != nil {
			t.Fatalf("TryClaimWorkOnce(WithTable): %v", err)
		}
	})

	t.Logf("TryClaimWorkOnce empty scan allocs/op: TablePinner=%.1f, WithTable=%.1f", pinnedAllocs, legacyAllocs)
	if pinnedAllocs != 0 {
		t.Fatalf("expected 0 allocs/op with TablePinner on empty scan, got %.1f", pinnedAllocs)
	}
	if legacyAllocs <= pinnedAllocs {
		t.Fatalf("expected legacy WithTable path to allocate more than TablePinner (legacy=%.1f pinned=%.1f)", legacyAllocs, pinnedAllocs)
	}
}

func TestTryClaimWorkOnce_TablePinnerClaimAndVerifierRollback(t *testing.T) {
	s, hub, clk := openAllocBenchShard(t)
	ctx := context.Background()
	nowMS := clk.NowMS()
	ptr := makePtr(11, 22, 33)

	if _, err := s.Table().Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("pinned-claim-item-1"),
		GroupID: ptr.Scope.L4,
		AtMS:    nowMS,
		Payload: []byte("pinned-payload"),
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	replay := NewClaimWorkReplayCache(64)
	ownerID := [16]byte{0x42, 0x01}
	req := queue.ClaimWorkReq{
		OwnerID:     ownerID,
		Seq:         7,
		ClientID:    "worker-pinned",
		MaxItems:    4,
		LeaseTTLMS:  5_000,
		Provisional: true,
		LookaheadMS: 100,
	}

	// 1. Failing ReadTermVerifier must reject the claim, roll back volatile tokens,
	//    and avoid polluting the replay cache.
	errTermChanged := errors.New("simulated read term changed")
	failVerifier := &recordingReadTermVerifier{err: errTermChanged}
	_, err := TryClaimWorkOnce(ctx, ClaimWorkDeps{
		Clock:                             clk,
		Hub:                               hub,
		TablePinner:                       s,
		HasMaterializablePendingFinalizes: s.HasMaterializablePendingFinalizes,
		FenceCh:                           s.FenceCh(),
		ReadTermVerifier:                  failVerifier,
		ReadTermBefore:                    42,
		Replay:                            replay,
	}, req)
	if !errors.Is(err, errTermChanged) {
		t.Fatalf("expected %v, got %v", errTermChanged, err)
	}
	if failVerifier.lastTerm.Load() != 42 || failVerifier.callCount.Load() != 1 {
		t.Fatalf("verifier called %d times with term %d, want 1 / 42", failVerifier.callCount.Load(), failVerifier.lastTerm.Load())
	}
	if _, hit := replay.Lookup(ClaimWorkNonceKey{OwnerID: ownerID, Seq: 7}, nowMS); hit {
		t.Fatalf("failed ReadTermVerifier must not record into replay cache")
	}

	// 2. Succeeding ReadTermVerifier must re-claim the rolled-back item and record replay.
	okVerifier := &recordingReadTermVerifier{}
	res, err := TryClaimWorkOnce(ctx, ClaimWorkDeps{
		Clock:                             clk,
		Hub:                               hub,
		TablePinner:                       s,
		HasMaterializablePendingFinalizes: s.HasMaterializablePendingFinalizes,
		FenceCh:                           s.FenceCh(),
		ReadTermVerifier:                  okVerifier,
		ReadTermBefore:                    43,
		Replay:                            replay,
	}, req)
	if err != nil {
		t.Fatalf("TryClaimWorkOnce(okVerifier): %v", err)
	}
	if okVerifier.lastTerm.Load() != 43 || okVerifier.callCount.Load() != 1 {
		t.Fatalf("okVerifier called %d times with term %d, want 1 / 43", okVerifier.callCount.Load(), okVerifier.lastTerm.Load())
	}
	if len(res.Resp.Items) != 1 || string(res.Resp.Items[0].ItemID) != "pinned-claim-item-1" {
		t.Fatalf("expected rolled-back item to be claimed, got %+v", res.Resp.Items)
	}
	if cached, hit := replay.Lookup(ClaimWorkNonceKey{OwnerID: ownerID, Seq: 7}, nowMS); !hit || len(cached.Items) != 1 {
		t.Fatalf("expected replay cache entry after successful ReadTermVerifier")
	}
}

func BenchmarkTryClaimWorkOnce(b *testing.B) {
	s, hub, clk := openAllocBenchShard(b)
	ctx := context.Background()
	hasMat := s.HasMaterializablePendingFinalizes
	fenceCh := s.FenceCh()
	req := queue.ClaimWorkReq{
		MaxItems:    4,
		LeaseTTLMS:  2_000,
		Provisional: true,
		LookaheadMS: 100,
	}

	b.Run("EmptyScan_TablePinner", func(b *testing.B) {
		deps := ClaimWorkDeps{
			Clock:                             clk,
			Hub:                               hub,
			TablePinner:                       s,
			HasMaterializablePendingFinalizes: hasMat,
			FenceCh:                           fenceCh,
			ReadTermVerifier:                  noopReadTermVerifier{},
			ReadTermBefore:                    1,
		}
		if _, err := TryClaimWorkOnce(ctx, deps, req); err != nil {
			b.Fatalf("warmup: %v", err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := TryClaimWorkOnce(ctx, deps, req); err != nil {
				b.Fatalf("TryClaimWorkOnce: %v", err)
			}
		}
	})

	b.Run("EmptyScan_WithTable", func(b *testing.B) {
		deps := ClaimWorkDeps{
			Clock:                             clk,
			Hub:                               hub,
			WithTable:                         s.WithTable,
			HasMaterializablePendingFinalizes: hasMat,
			FenceCh:                           fenceCh,
			VerifyBeforeRecord:                func() error { return nil },
		}
		if _, err := TryClaimWorkOnce(ctx, deps, req); err != nil {
			b.Fatalf("warmup: %v", err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := TryClaimWorkOnce(ctx, deps, req); err != nil {
				b.Fatalf("TryClaimWorkOnce: %v", err)
			}
		}
	})
}
