package kvstore

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func testTenant(b byte) [32]byte {
	var t [32]byte
	for i := range t {
		t[i] = b + byte(i)
	}
	return t
}

func TestValidators(t *testing.T) {
	t.Run("ValidPart", func(t *testing.T) {
		valid := []string{
			"a",
			"A0_-z9",
			strings.Repeat("a", MaxPartLen),
		}
		for _, s := range valid {
			if !ValidPart(s) {
				t.Fatalf("ValidPart(%q) = false, want true", s)
			}
		}

		invalid := []string{
			"",
			strings.Repeat("a", MaxPartLen+1),
			"a:b",
			":",
			"a/b",
			"a b",
			"a\x00b",
			"a.b",
		}
		for _, s := range invalid {
			if ValidPart(s) {
				t.Fatalf("ValidPart(%q) = true, want false", s)
			}
		}
	})

	t.Run("ValidDir", func(t *testing.T) {
		valid := []string{
			"d",
			"run:123_abc-XYZ",
			":",
			strings.Repeat("d", MaxDirectoryLen),
		}
		for _, s := range valid {
			if !ValidDir(s) {
				t.Fatalf("ValidDir(%q) = false, want true", s)
			}
		}

		invalid := []string{
			"",
			strings.Repeat("d", MaxDirectoryLen+1),
			"a/b",
			"a b",
			"a\x00b",
			"a.b",
		}
		for _, s := range invalid {
			if ValidDir(s) {
				t.Fatalf("ValidDir(%q) = true, want false", s)
			}
		}
	})

	t.Run("ValidName", func(t *testing.T) {
		valid := []string{
			"n",
			"step:001_foo-BAR",
			":",
			strings.Repeat("n", MaxNameLen),
		}
		for _, s := range valid {
			if !ValidName(s) {
				t.Fatalf("ValidName(%q) = false, want true", s)
			}
		}

		invalid := []string{
			"",
			strings.Repeat("n", MaxNameLen+1),
			"a/b",
			"a b",
			"a\x00b",
			"a.b",
		}
		for _, s := range invalid {
			if ValidName(s) {
				t.Fatalf("ValidName(%q) = true, want false", s)
			}
		}
	})

	t.Run("ValidRangeBound", func(t *testing.T) {
		valid := []string{
			"",
			"a",
			"step:001_foo-BAR",
			":",
			strings.Repeat("b", MaxNameLen),
		}
		for _, s := range valid {
			if !ValidRangeBound(s) {
				t.Fatalf("ValidRangeBound(%q) = false, want true", s)
			}
		}

		invalid := []string{
			strings.Repeat("b", MaxNameLen+1),
			"a/b",
			"a b",
			"a\x00b",
			"a.b",
		}
		for _, s := range invalid {
			if ValidRangeBound(s) {
				t.Fatalf("ValidRangeBound(%q) = true, want false", s)
			}
		}
	})
}

func TestNewDirKeyAndDirRouteKey(t *testing.T) {
	tenant := testTenant(1)
	maxNS := strings.Repeat("s", MaxNamespaceLen)
	maxDir := strings.Repeat("d", MaxDirectoryLen)
	maxName := strings.Repeat("n", MaxNameLen)

	k1, err := NewKey(tenant, KindValue, "ns_1", "step:1")
	if err != nil {
		t.Fatalf("NewKey unexpected error: %v", err)
	}
	k2, err := NewDirKey(tenant, KindValue, "ns_1", "", "step:1")
	if err != nil {
		t.Fatalf("NewDirKey empty dir unexpected error: %v", err)
	}
	if k1 != k2 {
		t.Fatalf("NewKey != NewDirKey with empty dir")
	}
	if k1.Namespace() != "ns_1" || k1.Directory() != "" || k1.PartName() != "step:1" {
		t.Fatalf("unexpected parts: ns=%q dir=%q name=%q", k1.Namespace(), k1.Directory(), k1.PartName())
	}

	kd, err := NewDirKey(tenant, KindList, maxNS, maxDir, maxName)
	if err != nil {
		t.Fatalf("NewDirKey max lengths unexpected error: %v", err)
	}
	if kd.Namespace() != maxNS || kd.Directory() != maxDir || kd.PartName() != maxName {
		t.Fatalf("max-length accessors mismatch")
	}
	if got := len(kd.AppendFullKey(nil)); got != MaxRouteKeyLen {
		t.Fatalf("AppendFullKey max len = %d, want MaxRouteKeyLen (%d)", got, MaxRouteKeyLen)
	}

	kColon, err := NewDirKey(tenant, KindValue, "runs", "acct:123:run:456", "step:01:out")
	if err != nil {
		t.Fatalf("NewDirKey with colons unexpected error: %v", err)
	}
	if kColon.Directory() != "acct:123:run:456" || kColon.PartName() != "step:01:out" {
		t.Fatalf("unexpected colon parts: dir=%q name=%q", kColon.Directory(), kColon.PartName())
	}

	rk, err := DirRouteKey(tenant, KindValue, "runs", maxDir)
	if err != nil {
		t.Fatalf("DirRouteKey max dir unexpected error: %v", err)
	}
	if rk.Namespace() != "runs" || rk.Directory() != maxDir || rk.NameLen != 0 || rk.PartName() != "" {
		t.Fatalf("unexpected DirRouteKey fields: ns=%q dir=%q nameLen=%d", rk.Namespace(), rk.Directory(), rk.NameLen)
	}

	badNewDirCases := []struct {
		name string
		kind Kind
		ns   string
		dir  string
		key  string
	}{
		{"invalid kind 0", 0, "ns", "dir", "name"},
		{"invalid kind 3", Kind(3), "ns", "dir", "name"},
		{"empty ns", KindValue, "", "dir", "name"},
		{"ns too long", KindValue, strings.Repeat("a", MaxNamespaceLen+1), "dir", "name"},
		{"colon in ns", KindValue, "ns:1", "dir", "name"},
		{"dir 65 bytes", KindValue, "ns", strings.Repeat("d", MaxDirectoryLen+1), "name"},
		{"slash in dir", KindValue, "ns", "a/b", "name"},
		{"empty name", KindValue, "ns", "dir", ""},
		{"name 129 bytes", KindValue, "ns", "dir", strings.Repeat("n", MaxNameLen+1)},
		{"slash in name", KindValue, "ns", "dir", "a/b"},
	}
	for _, tc := range badNewDirCases {
		t.Run("NewDirKey/"+tc.name, func(t *testing.T) {
			_, err := NewDirKey(tenant, tc.kind, tc.ns, tc.dir, tc.key)
			if !errors.Is(err, ErrInvalidKey) {
				t.Fatalf("got err=%v, want ErrInvalidKey", err)
			}
		})
	}

	badRouteCases := []struct {
		name string
		kind Kind
		ns   string
		dir  string
	}{
		{"invalid kind", 0, "ns", "dir"},
		{"empty ns", KindValue, "", "dir"},
		{"colon in ns", KindValue, "ns:1", "dir"},
		{"empty dir", KindValue, "ns", ""},
		{"dir 65 bytes", KindValue, "ns", strings.Repeat("d", MaxDirectoryLen+1)},
		{"slash in dir", KindValue, "ns", "a/b"},
	}
	for _, tc := range badRouteCases {
		t.Run("DirRouteKey/"+tc.name, func(t *testing.T) {
			_, err := DirRouteKey(tenant, tc.kind, tc.ns, tc.dir)
			if !errors.Is(err, ErrInvalidKey) {
				t.Fatalf("got err=%v, want ErrInvalidKey", err)
			}
		})
	}
}

func TestOptionBRouting(t *testing.T) {
	tenant := testTenant(42)

	t.Run("non-empty directory shares RouteHash and Slot with distinct KeyHash", func(t *testing.T) {
		dir := "run:01JABCDEF:steps"
		routeKey, err := DirRouteKey(tenant, KindValue, "state", dir)
		if err != nil {
			t.Fatalf("DirRouteKey: %v", err)
		}
		wantHash := routeKey.RouteHash()
		wantSlot := routeKey.Slot()
		wantRouteBytes := routeKey.AppendRouteKey(nil)

		keyHashes := make(map[uint64]string, 64)
		for i := 0; i < 64; i++ {
			name := fmt.Sprintf("step:%04d", i)
			k, err := NewDirKey(tenant, KindValue, "state", dir, name)
			if err != nil {
				t.Fatalf("NewDirKey(%q): %v", name, err)
			}
			if k.RouteHash() != wantHash {
				t.Fatalf("key %q RouteHash=%x, want %x", name, k.RouteHash(), wantHash)
			}
			if k.Slot() != wantSlot {
				t.Fatalf("key %q Slot=%d, want %d", name, k.Slot(), wantSlot)
			}
			if !bytes.Equal(k.AppendRouteKey(nil), wantRouteBytes) {
				t.Fatalf("key %q AppendRouteKey mismatch with DirRouteKey", name)
			}
			kh := k.KeyHash()
			if prev, dup := keyHashes[kh]; dup {
				t.Fatalf("KeyHash collision between %q and %q: %x", prev, name, kh)
			}
			keyHashes[kh] = name
		}
	})

	t.Run("empty directory routes by name and spreads across slots", func(t *testing.T) {
		routeHashes := make(map[uint64]struct{}, 128)
		slots := make(map[uint16]struct{}, 128)
		for i := 0; i < 128; i++ {
			name := fmt.Sprintf("item:%04d", i)
			k, err := NewKey(tenant, KindValue, "state", name)
			if err != nil {
				t.Fatalf("NewKey(%q): %v", name, err)
			}
			routeHashes[k.RouteHash()] = struct{}{}
			slots[k.Slot()] = struct{}{}
			if !bytes.Equal(k.AppendRouteKey(nil), k.AppendFullKey(nil)) {
				t.Fatalf("empty-dir key %q AppendRouteKey != AppendFullKey", name)
			}
			if k.RouteHash() != k.KeyHash() {
				t.Fatalf("empty-dir key %q RouteHash != KeyHash", name)
			}
		}
		if len(routeHashes) != 128 {
			t.Fatalf("expected 128 distinct RouteHashes, got %d", len(routeHashes))
		}
		if len(slots) < 32 {
			t.Fatalf("expected empty-dir keys to spread across slots, got only %d distinct slots", len(slots))
		}
	})

	t.Run("empty dir vs non-empty dir do not collide", func(t *testing.T) {
		kNoDir, err := NewDirKey(tenant, KindValue, "ns", "", "abc")
		if err != nil {
			t.Fatalf("NewDirKey no dir: %v", err)
		}
		kWithDir, err := NewDirKey(tenant, KindValue, "ns", "abc", "x")
		if err != nil {
			t.Fatalf("NewDirKey with dir: %v", err)
		}
		kWithDirSameName, err := NewDirKey(tenant, KindValue, "ns", "abc", "abc")
		if err != nil {
			t.Fatalf("NewDirKey with dir same name: %v", err)
		}

		if bytes.Equal(kNoDir.AppendRouteKey(nil), kWithDir.AppendRouteKey(nil)) {
			t.Fatalf("AppendRouteKey collided between empty dir and non-empty dir")
		}
		if bytes.Equal(kNoDir.AppendFullKey(nil), kWithDir.AppendFullKey(nil)) {
			t.Fatalf("AppendFullKey collided between empty dir and non-empty dir")
		}
		if bytes.Equal(kNoDir.AppendRouteKey(nil), kWithDirSameName.AppendRouteKey(nil)) {
			t.Fatalf("AppendRouteKey collided between empty dir and non-empty dir (same name)")
		}
		if bytes.Equal(kNoDir.AppendFullKey(nil), kWithDirSameName.AppendFullKey(nil)) {
			t.Fatalf("AppendFullKey collided between empty dir and non-empty dir (same name)")
		}
		if kNoDir.RouteHash() == kWithDir.RouteHash() {
			t.Fatalf("RouteHash collided between empty dir and non-empty dir")
		}
		if kNoDir.KeyHash() == kWithDirSameName.KeyHash() {
			t.Fatalf("KeyHash collided between empty dir and non-empty dir")
		}
	})

	t.Run("different kind tenant or namespace do not collide", func(t *testing.T) {
		kBase, _ := NewDirKey(tenant, KindValue, "ns1", "dir1", "name1")
		kDiffKind, _ := NewDirKey(tenant, KindList, "ns1", "dir1", "name1")
		kDiffNS, _ := NewDirKey(tenant, KindValue, "ns2", "dir1", "name1")
		kDiffDir, _ := NewDirKey(tenant, KindValue, "ns1", "dir2", "name1")
		kDiffTenant, _ := NewDirKey(testTenant(99), KindValue, "ns1", "dir1", "name1")

		for name, other := range map[string]Key{
			"kind":   kDiffKind,
			"ns":     kDiffNS,
			"dir":    kDiffDir,
			"tenant": kDiffTenant,
		} {
			if bytes.Equal(kBase.AppendRouteKey(nil), other.AppendRouteKey(nil)) {
				t.Fatalf("AppendRouteKey collided on differing %s", name)
			}
			if bytes.Equal(kBase.AppendFullKey(nil), other.AppendFullKey(nil)) {
				t.Fatalf("AppendFullKey collided on differing %s", name)
			}
		}
	})
}

func TestKeyHashZeroAllocs(t *testing.T) {
	tenant := testTenant(7)
	kNoDir, err := NewKey(tenant, KindValue, "ns", "step:001")
	if err != nil {
		t.Fatalf("NewKey: %v", err)
	}
	kWithDir, err := NewDirKey(tenant, KindValue, "ns", "run:abc:123", "step:001")
	if err != nil {
		t.Fatalf("NewDirKey: %v", err)
	}

	var sinkU64 uint64
	var sinkU16 uint16

	for label, k := range map[string]Key{
		"no-dir":   kNoDir,
		"with-dir": kWithDir,
	} {
		t.Run(label+"/RouteHash", func(t *testing.T) {
			allocs := testing.AllocsPerRun(100, func() {
				sinkU64 = k.RouteHash()
			})
			if allocs != 0 {
				t.Fatalf("RouteHash allocs = %v, want 0", allocs)
			}
		})
		t.Run(label+"/Slot", func(t *testing.T) {
			allocs := testing.AllocsPerRun(100, func() {
				sinkU16 = k.Slot()
			})
			if allocs != 0 {
				t.Fatalf("Slot allocs = %v, want 0", allocs)
			}
		})
		t.Run(label+"/KeyHash", func(t *testing.T) {
			allocs := testing.AllocsPerRun(100, func() {
				sinkU64 = k.KeyHash()
			})
			if allocs != 0 {
				t.Fatalf("KeyHash allocs = %v, want 0", allocs)
			}
		})
	}

	_ = sinkU64
	_ = sinkU16
}
