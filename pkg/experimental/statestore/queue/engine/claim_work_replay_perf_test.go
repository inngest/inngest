package engine

import (
	"fmt"
	"math"
	"sync"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

func assertReplayCacheInvariants(t *testing.T, c *ClaimWorkReplayCache) {
	t.Helper()
	c.mu.RLock()
	defer c.mu.RUnlock()

	if got := len(c.expHeap); got != len(c.entries) {
		t.Fatalf("expHeap len=%d != entries len=%d", got, len(c.entries))
	}
	if got := c.entryCount.Load(); got != int64(len(c.entries)) {
		t.Fatalf("entryCount=%d != entries len=%d", got, len(c.entries))
	}
	if len(c.expHeap) == 0 {
		if got := c.minExpiresAtMS.Load(); got != math.MaxInt64 {
			t.Fatalf("empty cache minExpiresAtMS=%d, want MaxInt64", got)
		}
		if c.head != nil || c.tail != nil {
			t.Fatalf("empty cache has non-nil list pointers head=%p tail=%p", c.head, c.tail)
		}
		if c.totalBytes != 0 {
			t.Fatalf("empty cache totalBytes=%d, want 0", c.totalBytes)
		}
		return
	}
	if got := c.minExpiresAtMS.Load(); got != c.expHeap[0].expiresAtMS {
		t.Fatalf("minExpiresAtMS=%d != expHeap[0].expiresAtMS=%d", got, c.expHeap[0].expiresAtMS)
	}
	// Verify min-heap property and heapIdx back-pointers.
	for i, e := range c.expHeap {
		if e.heapIdx != i {
			t.Fatalf("expHeap[%d].heapIdx=%d, want %d", i, e.heapIdx, i)
		}
		if left := 2*i + 1; left < len(c.expHeap) && c.expHeap[left].expiresAtMS < e.expiresAtMS {
			t.Fatalf("min-heap violated at %d -> left %d (%d > %d)", i, left, e.expiresAtMS, c.expHeap[left].expiresAtMS)
		}
		if right := 2*i + 2; right < len(c.expHeap) && c.expHeap[right].expiresAtMS < e.expiresAtMS {
			t.Fatalf("min-heap violated at %d -> right %d (%d > %d)", i, right, e.expiresAtMS, c.expHeap[right].expiresAtMS)
		}
	}
	// Verify doubly-linked list count and byte sum.
	var listCount int
	var sumBytes int64
	for cur := c.head; cur != nil; cur = cur.next {
		listCount++
		sumBytes += cur.sizeBytes
		if c.entries[cur.key] != cur {
			t.Fatalf("list entry %+v missing from map", cur.key)
		}
	}
	if listCount != len(c.entries) {
		t.Fatalf("listCount=%d != entries len=%d", listCount, len(c.entries))
	}
	if sumBytes != c.totalBytes {
		t.Fatalf("sumBytes=%d != totalBytes=%d", sumBytes, c.totalBytes)
	}
}

func TestClaimWorkReplayCache_ExpiryMinHeapOutOfOrderAndUpdateInPlace(t *testing.T) {
	c := NewClaimWorkReplayCache(16)
	var owner [16]byte
	owner[0] = 0xAB
	nowMS := int64(100_000)

	makeKey := func(seq uint64) ClaimWorkNonceKey {
		return ClaimWorkNonceKey{OwnerID: owner, Seq: seq}
	}
	makeResp := func(seq uint64) queue.ClaimWorkResp {
		return queue.ClaimWorkResp{
			Items: []queue.ClaimedItem{{
				ItemID:     []byte(fmt.Sprintf("item-%d", seq)),
				LeaseToken: seq,
			}},
		}
	}

	// Insert out-of-order TTLs: newest entry expires earliest.
	c.Record(makeKey(1), makeResp(1), nowMS+5000, nowMS)
	c.Record(makeKey(2), makeResp(2), nowMS+3000, nowMS)
	c.Record(makeKey(3), makeResp(3), nowMS+1000, nowMS) // earliest expiry at tail
	c.Record(makeKey(4), makeResp(4), nowMS+4000, nowMS)
	assertReplayCacheInvariants(t, c)

	if got := c.minExpiresAtMS.Load(); got != nowMS+1000 {
		t.Fatalf("minExpiresAtMS=%d, want %d", got, nowMS+1000)
	}

	// Fast-path PruneExpired while >= 200ms remains for earliest entry.
	if pruned := c.PruneExpired(nowMS + 800); pruned != 0 {
		t.Fatalf("PruneExpired at 200ms remaining = %d, want 0", pruned)
	}

	// Advance 1ms past minRemainingMS for seq=3 (199ms left): heap pops ONLY seq=3.
	if pruned := c.PruneExpired(nowMS + 801); pruned != 1 {
		t.Fatalf("PruneExpired = %d, want 1", pruned)
	}
	assertReplayCacheInvariants(t, c)
	if _, ok := c.Lookup(makeKey(3), nowMS+801); ok {
		t.Fatal("seq=3 should have been pruned")
	}
	if got := c.minExpiresAtMS.Load(); got != nowMS+3000 {
		t.Fatalf("minExpiresAtMS after pruning seq=3 = %d, want %d", got, nowMS+3000)
	}

	// Update-in-place: shorten seq=1's expiry to become the new heap minimum.
	c.Record(makeKey(1), makeResp(101), nowMS+2000, nowMS+801)
	assertReplayCacheInvariants(t, c)
	if got := c.minExpiresAtMS.Load(); got != nowMS+2000 {
		t.Fatalf("minExpiresAtMS after shortening seq=1 = %d, want %d", got, nowMS+2000)
	}

	// Update-in-place: extend seq=1's expiry far into the future -> seq=2 becomes minimum again.
	c.Record(makeKey(1), makeResp(102), nowMS+9000, nowMS+801)
	assertReplayCacheInvariants(t, c)
	if got := c.minExpiresAtMS.Load(); got != nowMS+3000 {
		t.Fatalf("minExpiresAtMS after extending seq=1 = %d, want %d", got, nowMS+3000)
	}
	gotResp, ok := c.Lookup(makeKey(1), nowMS+801)
	if !ok || gotResp.Items[0].LeaseToken != 102 {
		t.Fatalf("Lookup(seq=1) = (%+v, %v), want token 102", gotResp, ok)
	}

	// Record() at nowMS+2801 reclaims expired seq=2 (not at list head!) before inserting seq=5.
	c.Record(makeKey(5), makeResp(5), nowMS+8000, nowMS+2801)
	assertReplayCacheInvariants(t, c)
	if _, ok := c.Lookup(makeKey(2), nowMS+2801); ok {
		t.Fatal("expired seq=2 should have been reclaimed by Record via expHeap")
	}

	// Expired-hit Lookup upgrades RLock -> Lock and evicts seq=4 immediately.
	if _, ok := c.Lookup(makeKey(4), nowMS+3801); ok {
		t.Fatal("seq=4 should miss at 199ms remaining")
	}
	assertReplayCacheInvariants(t, c)
	if c.Len() != 2 {
		t.Fatalf("Len() = %d, want 2 (seq=1 and seq=5)", c.Len())
	}

	// Clear resets heap, list, counters, and bumps generation.
	genBefore := c.Gen()
	c.Clear()
	assertReplayCacheInvariants(t, c)
	if c.Gen() != genBefore+1 {
		t.Fatalf("Clear did not bump Gen: %d -> %d", genBefore, c.Gen())
	}
	if c.Len() != 0 || c.TotalBytes() != 0 {
		t.Fatalf("Clear left len=%d bytes=%d", c.Len(), c.TotalBytes())
	}
}

func TestClaimWorkReplayCache_ZeroValueSafe(t *testing.T) {
	var c ClaimWorkReplayCache
	var owner [16]byte
	owner[0] = 0x11
	k := ClaimWorkNonceKey{OwnerID: owner, Seq: 1}
	if _, ok := c.Lookup(k, 1000); ok {
		t.Fatal("zero-value Lookup hit")
	}
	if n := c.PruneExpired(1000); n != 0 {
		t.Fatalf("zero-value PruneExpired = %d, want 0", n)
	}
	c.Record(k, queue.ClaimWorkResp{Items: []queue.ClaimedItem{{ItemID: []byte("a"), LeaseToken: 1}}}, 5000, 1000)
	assertReplayCacheInvariants(t, &c)
	if _, ok := c.Lookup(k, 1000); !ok {
		t.Fatal("zero-value Lookup miss after Record")
	}
}

func TestClaimWorkReplayCache_ConcurrentRaceStress(t *testing.T) {
	c := NewClaimWorkReplayCache(256)
	var owner [16]byte
	owner[0] = 0xCC
	baseMS := int64(1_000_000)

	var wg sync.WaitGroup
	// Parallel writers recording varying TTLs and updating keys in place.
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 400; i++ {
				seq := uint64((worker*64 + i) % 300)
				nowMS := baseMS + int64(i*5)
				ttl := int64(500 + ((i * 73) % 4000))
				k := ClaimWorkNonceKey{OwnerID: owner, Seq: seq}
				resp := queue.ClaimWorkResp{
					Items: []queue.ClaimedItem{{ItemID: []byte("k"), LeaseToken: seq + 1}},
				}
				c.Record(k, resp, nowMS+ttl, nowMS)
			}
		}(w)
	}

	// Parallel readers hitting RLock fast-path and expired-hit lock upgrade.
	for r := 0; r < 6; r++ {
		wg.Add(1)
		go func(reader int) {
			defer wg.Done()
			for i := 0; i < 600; i++ {
				seq := uint64((reader*31 + i) % 300)
				nowMS := baseMS + int64(i*7)
				_, _ = c.Lookup(ClaimWorkNonceKey{OwnerID: owner, Seq: seq}, nowMS)
				_ = c.Len()
				_ = c.TotalBytes()
			}
		}(r)
	}

	// Parallel pruners + occasional Clear.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 400; i++ {
			c.PruneExpired(baseMS + int64(i*8))
			if i%120 == 119 {
				c.Clear()
			}
		}
	}()

	wg.Wait()
	assertReplayCacheInvariants(t, c)
}

func BenchmarkClaimWorkReplayPruneExpired_32KFastPath(b *testing.B) {
	c := NewClaimWorkReplayCache(0)
	var owner [16]byte
	owner[0] = 0x99
	nowMS := int64(100_000)
	resp := queue.ClaimWorkResp{
		Items: []queue.ClaimedItem{{ItemID: []byte("item"), LeaseToken: 1}},
	}
	for seq := uint64(1); seq <= uint64(queue.DefaultClaimWorkReplayMaxEntries); seq++ {
		c.Record(ClaimWorkNonceKey{OwnerID: owner, Seq: seq}, resp, nowMS+60_000+int64(seq%1000), nowMS)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if n := c.PruneExpired(nowMS + 1000); n != 0 {
			b.Fatalf("unexpected prune count %d", n)
		}
	}
}

func BenchmarkClaimWorkReplayLookup_ParallelRLock(b *testing.B) {
	c := NewClaimWorkReplayCache(0)
	var owner [16]byte
	owner[0] = 0x88
	nowMS := int64(100_000)
	resp := queue.ClaimWorkResp{
		Items: []queue.ClaimedItem{{ItemID: []byte("item"), LeaseToken: 1}},
	}
	for seq := uint64(1); seq <= 1024; seq++ {
		c.Record(ClaimWorkNonceKey{OwnerID: owner, Seq: seq}, resp, nowMS+60_000, nowMS)
	}
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		var seq uint64
		for pb.Next() {
			seq = (seq + 1) & 1023
			_, _ = c.Lookup(ClaimWorkNonceKey{OwnerID: owner, Seq: seq + 1}, nowMS+1000)
		}
	})
}
