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
		{"medium_64KiB", 64 << 10, 0},
		{"control_256KiB", 256 << 10, 1},
		{"bulk_1MiB", 1 << 20, 2},
		{"bulk_4MiB", 4 << 20, 3},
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
