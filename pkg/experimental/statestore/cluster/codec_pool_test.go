package cluster

import (
	"testing"
)

func TestBinBufPoolTiers(t *testing.T) {
	cases := []struct {
		name    string
		hint    int
		wantCls int
	}{
		{"small_512B", 512, 0},
		{"small_4KiB", 4 << 10, 1},
		{"medium_16KiB", 16 << 10, 2},
		{"medium_64KiB", 64 << 10, 3},
		{"control_256KiB", 256 << 10, 4},
		{"bulk_1MiB", 1 << 20, 5},
		{"bulk_4MiB", 4 << 20, 6},
		{"oversized_5MiB", 5 << 20, -1},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := binBufClass(tc.hint); got != tc.wantCls {
				t.Fatalf("binBufClass(%d) = %d, want %d", tc.hint, got, tc.wantCls)
			}
			bp := acquireBinBuf(tc.hint)
			if bp == nil || cap(*bp) < tc.hint {
				t.Fatalf("acquireBinBuf(%d) returned cap=%d", tc.hint, cap(*bp))
			}
			if len(*bp) != 0 {
				t.Fatalf("acquireBinBuf(%d) returned len=%d, want 0", tc.hint, len(*bp))
			}
			*bp = append(*bp, 1, 2, 3)
			releaseBinBuf(bp)

			// Re-acquiring must always return len == 0 and cap >= hint.
			bp2 := acquireBinBuf(tc.hint)
			if len(*bp2) != 0 || cap(*bp2) < tc.hint {
				t.Fatalf("re-acquireBinBuf(%d) len=%d cap=%d", tc.hint, len(*bp2), cap(*bp2))
			}
			releaseBinBuf(bp2)
		})
	}
}

func TestBinBufPoolNoTierPoisoning(t *testing.T) {
	if got := binBufReleaseClass(256); got != -1 {
		t.Fatalf("binBufReleaseClass(256) = %d, want -1", got)
	}
	if got := binBufReleaseClass(1500); got != 0 {
		t.Fatalf("binBufReleaseClass(1500) = %d, want 0 (floor tier)", got)
	}
	if got := binBufReleaseClass(5 << 20); got != -1 {
		t.Fatalf("binBufReleaseClass(5MiB) = %d, want -1", got)
	}

	// Acquire a 256B buffer (tier 0), grow it to 1500B (between tier 0 and tier 1),
	// release it, and verify tier 1 (4 KiB) is NOT poisoned with a <4 KiB buffer.
	bp := acquireBinBuf(256)
	if cap(*bp) < binBufMaxCaps[0] {
		t.Fatalf("tier 0 cap=%d < %d", cap(*bp), binBufMaxCaps[0])
	}
	*bp = append(*bp, make([]byte, 1500)...)
	grownCap := cap(*bp)
	if grownCap < 1500 || grownCap >= binBufMaxCaps[1] {
		// Force an intermediate capacity strictly between 512 and 4096.
		*bp = make([]byte, 1500, 1536)
	}
	releaseBinBuf(bp)

	bpTier1 := acquireBinBuf(3500)
	if cap(*bpTier1) < binBufMaxCaps[1] {
		t.Fatalf("tier 1 poisoned: acquireBinBuf(3500) returned cap=%d, want >= %d", cap(*bpTier1), binBufMaxCaps[1])
	}
	releaseBinBuf(bpTier1)
}
