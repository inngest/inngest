package engine

import (
	"context"
	"encoding/binary"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

type deferralClock struct {
	sys.Clock
	elapsed, step time.Duration
}

func (c *deferralClock) MonoNow() time.Duration {
	c.elapsed += c.step
	return c.elapsed
}

func newDeferredHub(t *testing.T, count int, step time.Duration) (*ReadyHub, int64) {
	t.Helper()
	clk := &deferralClock{Clock: sim.NewSimClock(time.Unix(1000, 0)), step: step}
	h := NewReadyHub(clk, 0, 4)
	t.Cleanup(func() { h.SetWakeSink(nil); h.Close() })
	now := clk.NowMS()
	for i := range count {
		h.OnReadyEvent(queue.ReadyEvent{
			Kind: queue.ReadyEventReady, Pointer: testReadyHubPtrID(uint32(i+1), 1),
			MinAtMS: now - 1000, Count: 1, Priority: 100, AwaitingConfirm: true, ProvisionalLeaseUntilMS: now,
		})
	}
	return h, now
}

func TestReadyHub_ExpiryBatchLimits(t *testing.T) {
	const limit = readyHubSelectDeferralReleaseBatch
	for _, tc := range []struct {
		name  string
		count int
		step  time.Duration
		want  []int
	}{
		{"count", 2*limit + 1, 0, []int{limit, limit, 1}},
		{"elapsed", 5, readyHubDeferralReleaseBudget / 2, []int{2, 2, 1}},
		{"overrun", 3, 2 * readyHubDeferralReleaseBudget, []int{1, 1, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, now := newDeferredHub(t, tc.count, tc.step)
			var got []int
			h.SetWakeSink(func(n int) {
				got = append(got, n)
				if err := h.VerifyInvariants(); err != nil {
					t.Fatal(err)
				}
			})
			h.ReleaseExpiredDeferrals(now)
			if !slices.Equal(got, tc.want) || h.HasExpiredDeferrals(now) {
				t.Fatalf("wake batches = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestReadyHub_ExpiryBatchInterleavings(t *testing.T) {
	t.Run("leader timeout", func(t *testing.T) {
		h, now := newDeferredHub(t, 2, readyHubDeferralReleaseBudget)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		h.ReleaseExpiredDeferralsContext(ctx, now)
		if !h.HasExpiredDeferrals(now) {
			t.Fatal("timed out pass continued past one batch")
		}
		h.ReleaseExpiredDeferralsContext(ctx, now)
		if h.HasExpiredDeferrals(now) {
			t.Fatal("timed out passes made no progress")
		}
	})
	t.Run("cancel", func(t *testing.T) {
		h, now := newDeferredHub(t, 3, readyHubDeferralReleaseBudget)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		wakes := 0
		h.SetWakeSink(func(n int) { wakes += n; cancel() })
		h.ReleaseExpiredDeferralsContext(ctx, now)
		if wakes != 1 || !h.HasExpiredDeferrals(now) {
			t.Fatalf("woke %d before cancellation", wakes)
		}
		h.ReleaseExpiredDeferrals(now)
		if wakes != 3 || h.HasExpiredDeferrals(now) {
			t.Fatalf("woke %d after retry", wakes)
		}
	})
	t.Run("extend", func(t *testing.T) {
		h, now := newDeferredHub(t, 2, readyHubDeferralReleaseBudget)
		wakes := 0
		h.SetWakeSink(func(n int) {
			wakes += n
			if wakes == 1 {
				for i := range 2 {
					ptr := testReadyHubPtrID(uint32(i+1), 1)
					if h.IsAwaitingConfirm(ptr) {
						h.DeferTransient(ptr, now+1)
					}
				}
			}
		})
		h.ReleaseExpiredDeferrals(now)
		if wakes != 1 || h.HasExpiredDeferrals(now) || !h.HasExpiredDeferrals(now+1) {
			t.Fatalf("extended deadline lost, wakes = %d", wakes)
		}
		h.ReleaseExpiredDeferrals(now + 1)
		if wakes != 2 {
			t.Fatalf("woke %d after extension", wakes)
		}
	})
	t.Run("repeat", func(t *testing.T) {
		h, now := newDeferredHub(t, 2, readyHubDeferralReleaseBudget)
		wakes := 0
		h.SetWakeSink(func(n int) {
			wakes += n
			if wakes > 2 {
				t.Fatal("repeated deferrals kept the sweep running")
			}
			for i := range 2 {
				h.DeferTransient(testReadyHubPtrID(uint32(i+1), 1), now)
			}
		})
		h.ReleaseExpiredDeferrals(now)
		if wakes != 2 || !h.HasExpiredDeferrals(now) {
			t.Fatalf("woke %d during repeated deferrals", wakes)
		}
		if err := h.VerifyInvariants(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestProvStore_ExpiryHeap(t *testing.T) {
	s := newProvStore(0, 1)
	const total = 800
	check := func() {
		t.Helper()
		if len(s.expHeap) != len(s.byID) || int(s.Len()) != len(s.byID) {
			t.Fatalf("heap=%d map=%d count=%d", len(s.expHeap), len(s.byID), s.Len())
		}
		for i, e := range s.expHeap {
			if e.heapIdx != i || s.byID[e.ItemIDHash] != e || i > 0 && s.expHeap.Less(i, (i-1)/2) {
				t.Fatalf("invalid heap at index %d", i)
			}
			if _, ok := s.byPtr[e.Pointer][e.ItemIDHash]; !ok {
				t.Fatalf("missing pointer at index %d", i)
			}
		}
		for _, e := range s.expHeap[:cap(s.expHeap)][len(s.expHeap):] {
			if e != nil {
				t.Fatal("heap backing array retained a deleted reservation")
			}
		}
	}
	for i := range total {
		var id queue.ItemKey
		binary.LittleEndian.PutUint64(id[:], uint64(i))
		e := provEntry{ItemIDHash: id, Pointer: testReadyHubPtrID(uint32(i%8+1), 1), LeaseExpiresAtMS: int64(1 + i*37%100)}
		if _, ok := s.Reserve(e); !ok {
			t.Fatal(i)
		}
		if _, ok := s.Reserve(e); ok {
			t.Fatal("duplicate reservation")
		}
	}
	check()
	if got := s.CollectExpired(0, 1); got != nil {
		t.Fatalf("idle returned %d", len(got))
	}
	if got := len(s.CollectExpired(100, 0)); got != 256 {
		t.Fatalf("default limit returned %d", got)
	}
	if got := len(s.CollectExpired(100, math.MaxInt)); got != total {
		t.Fatalf("all expired returned %d", got)
	}
	if got := len(s.DeletePointer(testReadyHubPtrID(3, 1))); got != 100 {
		t.Fatalf("pointer deletion removed %d", got)
	}
	check()
	for due := int64(1); due <= 100; due++ {
		for {
			expired := s.CollectExpired(due, 3)
			if len(expired) > 3 {
				t.Fatal("batch exceeded limit")
			}
			if len(expired) == 0 {
				break
			}
			for _, e := range expired {
				if e.LeaseExpiresAtMS != due {
					t.Fatalf("expiry = %d, want %d", e.LeaseExpiresAtMS, due)
				}
				if got, ok := s.DeleteIfExpired(e.ItemIDHash, e.LeaseToken, due); !ok || got != e {
					t.Fatal("stale or duplicate heap entry")
				}
			}
		}
		check()
	}
	if s.Len() != 0 {
		t.Fatal("uncollected reservations")
	}
}

func TestProvStore_ExpiryDoesNotDeleteReplacement(t *testing.T) {
	s := newProvStore(0, 1)
	e := provEntry{Pointer: testReadyHubPtr(1, 1), LeaseExpiresAtMS: 1}
	tok, _ := s.Reserve(e)
	old := s.CollectExpired(1, 1)[0]
	if _, ok := s.DeleteIfTokenAndPointer(e.ItemIDHash, tok, e.Pointer); !ok {
		t.Fatal("release failed")
	}
	e.LeaseExpiresAtMS = 2
	current, ok := s.Reserve(e)
	if !ok || current == old.LeaseToken {
		t.Fatal("replacement failed")
	}
	if _, ok := s.DeleteIfExpired(old.ItemIDHash, old.LeaseToken, 2); ok {
		t.Fatal("stale expiry removed new token")
	}
	if _, ok := s.Validate(e.ItemIDHash, current); !ok || len(s.CollectExpired(1, 1)) != 0 {
		t.Fatal("replacement changed")
	}
	s.Clear()
	if s.expHeap != nil || s.Len() != 0 || len(s.byID) != 0 || len(s.byPtr) != 0 {
		t.Fatal("clear retained reservations")
	}
}

func TestExpiredLeasesOldestFirstUnderLoad(t *testing.T) {
	const total, batch = 1024, 16
	prov, confirmed := newProvStore(0, 1), newInProgStore()
	add := func(i int) {
		var id queue.ItemKey
		binary.BigEndian.PutUint64(id[:], uint64(i))
		ptr := perfTestPointer(uint64(i + 1))
		exp := int64(i/8 + 1)
		if _, ok := prov.Reserve(provEntry{Pointer: ptr, ItemIDHash: id, LeaseExpiresAtMS: exp}); !ok {
			t.Fatal("duplicate reservation", i)
		}
		confirmed.Put(&InProgEntry{Pointer: ptr, ItemIDHash: id, LeaseExpiresAtMS: exp})
	}
	for i := range total {
		add(i)
	}
	for start := 0; start < total; start += batch {
		p := prov.CollectExpired(total, batch)
		c := confirmed.DetectExpiredLeases(total, batch)
		if len(p) != batch || len(c) != batch {
			t.Fatalf("short batch at %d", start)
		}
		for i := range batch {
			var want queue.ItemKey
			binary.BigEndian.PutUint64(want[:], uint64(start+i))
			if p[i].ItemIDHash != want || c[i].ItemIDHash != want {
				t.Fatalf("want %x, provisional %x, confirmed %x", want, p[i].ItemIDHash, c[i].ItemIDHash)
			}
			if _, ok := prov.DeleteIfExpired(want, p[i].LeaseToken, total); !ok {
				t.Fatal("stale reservation")
			}
			if _, _, ok := confirmed.Remove(want, c[i].LeaseToken, true); !ok {
				t.Fatal("stale lease")
			}
			add(total + start + i)
		}
	}
}

func TestScavengeSharesExpiredLeaseBudget(t *testing.T) {
	for _, limit := range []int{1, 2, 3, 8} {
		tbl, _, clk, _, _ := newTestTable(t)
		for i := range 8 {
			ptr := makePtr(31, 0, uint64(i+1))
			enqueueScavengeItem(t, tbl, clk, ptr, string(rune('a'+i)))
			r, err := tbl.ClaimBatch(t.Context(), queue.ClaimBatchReq{
				Pointer: ptr, MaxItems: 1, Provisional: i < 4, LeaseTTLMS: 1000, ClientID: "worker",
			})
			if err != nil || len(r.Items) != 1 {
				t.Fatalf("claim %d, items %d, err %v", i, len(r.Items), err)
			}
		}
		clk.Advance(3 * time.Second)
		var p, c int
		for range max(1, 2/limit) {
			got, err := tbl.Scavenge(t.Context(), queue.ScavengeReq{MaxItems: limit})
			if err != nil || int(got.Requeued) != limit {
				t.Fatalf("limit %d, got %+v, err %v", limit, got, err)
			}
			p += int(got.ProvisionalRequeued)
			c += int(got.ConfirmedRequeued)
		}
		if p == 0 || c == 0 {
			t.Fatalf("limit %d, provisional %d, confirmed %d", limit, p, c)
		}
	}
}
