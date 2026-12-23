package engine

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

func TestClaimWork_ReplayCacheNearExpiryAndByteCap(t *testing.T) {
	cache := NewClaimWorkReplayCache(100)
	cache.maxBytes = 2048 // Small byte cap for deterministic eviction testing

	var owner [16]byte
	owner[0] = 0x55
	key := ClaimWorkNonceKey{OwnerID: owner, Seq: 1}
	nowMS := int64(10_000)
	expMS := nowMS + 1000 // expires at 11_000

	cache.Record(key, queue.ClaimWorkResp{
		Items: []queue.ClaimedItem{{ItemID: []byte("job-1"), LeaseToken: 77, Payload: []byte("abc")}},
	}, expMS, nowMS)

	// Exactly 200ms remaining -> HIT!
	if got, ok := cache.Lookup(key, expMS-200); !ok || len(got.Items) != 1 || got.Items[0].LeaseToken != 77 {
		t.Fatalf("Lookup at 200ms remaining = (%+v, %v), want hit", got, ok)
	}
	// 199ms remaining -> MISS and evicts entry immediately!
	if _, ok := cache.Lookup(key, expMS-199); ok {
		t.Fatal("Lookup at 199ms remaining = hit, want near-expiry miss")
	}
	if cache.Len() != 0 || cache.TotalBytes() != 0 {
		t.Fatalf("expected empty cache after near-expiry eviction, len=%d bytes=%d", cache.Len(), cache.TotalBytes())
	}

	// Byte cap eviction: insert 6 entries of ~600B each under 2048B cap.
	for seq := uint64(1); seq <= 6; seq++ {
		cache.Record(
			ClaimWorkNonceKey{OwnerID: owner, Seq: seq},
			queue.ClaimWorkResp{
				Items: []queue.ClaimedItem{{
					ItemID:     []byte(fmt.Sprintf("item-%d", seq)),
					LeaseToken: seq,
					Payload:    bytes.Repeat([]byte("P"), 256),
				}},
			},
			nowMS+5000,
			nowMS,
		)
	}
	if cache.TotalBytes() > cache.maxBytes {
		t.Fatalf("TotalBytes() = %d exceeds maxBytes = %d", cache.TotalBytes(), cache.maxBytes)
	}
	if cache.Len() >= 6 {
		t.Fatalf("expected oldest entries evicted under byte cap, len=%d", cache.Len())
	}
	// Oldest seq=1 must have been evicted; newest seq=6 must remain.
	if _, ok := cache.Lookup(ClaimWorkNonceKey{OwnerID: owner, Seq: 1}, nowMS); ok {
		t.Fatal("expected oldest entry seq=1 evicted by byte cap")
	}
	if _, ok := cache.Lookup(ClaimWorkNonceKey{OwnerID: owner, Seq: 6}, nowMS); !ok {
		t.Fatal("expected newest entry seq=6 retained under byte cap")
	}

	// Single entry larger than maxBytes must NOT be retained.
	cache.Record(
		ClaimWorkNonceKey{OwnerID: owner, Seq: 99},
		queue.ClaimWorkResp{
			Items: []queue.ClaimedItem{{
				ItemID:     []byte("huge"),
				LeaseToken: 99,
				Payload:    bytes.Repeat([]byte("H"), 4096),
			}},
		},
		nowMS+5000,
		nowMS,
	)
	if _, ok := cache.Lookup(ClaimWorkNonceKey{OwnerID: owner, Seq: 99}, nowMS); ok {
		t.Fatal("expected oversized entry (> maxBytes) not to be retained")
	}

	// PruneExpired reclaims idle expired payloads.
	reclaimed := cache.PruneExpired(nowMS + 4801) // 199ms remaining -> expired
	if reclaimed == 0 || cache.Len() != 0 || cache.TotalBytes() != 0 {
		t.Fatalf("PruneExpired reclaimed=%d len=%d bytes=%d, want >0, 0, 0", reclaimed, cache.Len(), cache.TotalBytes())
	}
}
