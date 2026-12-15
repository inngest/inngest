package sys

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestOSFileStoreDiskSpace(t *testing.T) {
	dir := t.TempDir()
	fs, err := NewOSFileStore(dir)
	if err != nil {
		t.Fatalf("NewOSFileStore: %v", err)
	}

	var provider DiskSpaceProvider = fs
	free, total, ok := provider.DiskSpace()
	if runtime.GOOS == "windows" {
		if ok {
			t.Fatalf("expected ok=false on windows, got free=%d total=%d", free, total)
		}
		return
	}

	if !ok {
		t.Fatalf("expected ok=true on %s", runtime.GOOS)
	}
	if total == 0 {
		t.Fatalf("expected total > 0, got 0")
	}
	if free > total {
		t.Fatalf("expected free <= total, got free=%d total=%d", free, total)
	}

	// Nil receiver and missing directory must return ok=false without panicking.
	var nilFS *OSFileStore
	if f, tot, ok := nilFS.DiskSpace(); ok || f != 0 || tot != 0 {
		t.Fatalf("expected (0, 0, false) for nil OSFileStore, got (%d, %d, %v)", f, tot, ok)
	}

	missing := &OSFileStore{dir: filepath.Join(dir, "does-not-exist")}
	if f, tot, ok := missing.DiskSpace(); ok || f != 0 || tot != 0 {
		t.Fatalf("expected (0, 0, false) for missing dir, got (%d, %d, %v)", f, tot, ok)
	}

	removedDir := filepath.Join(dir, "removed")
	removedFS, err := NewOSFileStore(removedDir)
	if err != nil {
		t.Fatalf("NewOSFileStore(removed): %v", err)
	}
	if err := os.Remove(removedDir); err != nil {
		t.Fatalf("os.Remove: %v", err)
	}
	if f, tot, ok := removedFS.DiskSpace(); ok || f != 0 || tot != 0 {
		t.Fatalf("expected (0, 0, false) for removed dir, got (%d, %d, %v)", f, tot, ok)
	}
}
