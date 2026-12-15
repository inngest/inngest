package sim

import (
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

func TestSimFSDiskSpace(t *testing.T) {
	fs := NewSimFS(NewRand(42))

	var provider sys.DiskSpaceProvider = fs

	// Unlimited capacity returns ok=false.
	if free, total, ok := provider.DiskSpace(); ok || free != 0 || total != 0 {
		t.Fatalf("expected (0, 0, false) for unlimited SimFS, got (%d, %d, %v)", free, total, ok)
	}

	const capBytes = 100 << 10
	fs.SetCapacityLimit(capBytes)

	free, total, ok := provider.DiskSpace()
	if !ok || total != capBytes || free != capBytes {
		t.Fatalf("expected (%d, %d, true) on empty limited SimFS, got (%d, %d, %v)", capBytes, capBytes, free, total, ok)
	}

	// Writing a file decreases free space accurately.
	f1, err := fs.Open("a.bin")
	if err != nil {
		t.Fatalf("Open a.bin: %v", err)
	}
	buf1 := make([]byte, 32<<10)
	if _, err := f1.Pwrite(buf1, 0); err != nil {
		t.Fatalf("Pwrite a.bin: %v", err)
	}
	free, total, ok = provider.DiskSpace()
	if !ok || total != capBytes || free != capBytes-(32<<10) {
		t.Fatalf("after writing 32 KiB: got (%d, %d, %v), want (%d, %d, true)", free, total, ok, capBytes-(32<<10), capBytes)
	}

	// Writing a second file decreases free space further.
	f2, err := fs.Open("b.bin")
	if err != nil {
		t.Fatalf("Open b.bin: %v", err)
	}
	buf2 := make([]byte, 48<<10)
	if _, err := f2.Pwrite(buf2, 0); err != nil {
		t.Fatalf("Pwrite b.bin: %v", err)
	}
	free, total, ok = provider.DiskSpace()
	if !ok || total != capBytes || free != capBytes-(80<<10) {
		t.Fatalf("after writing 80 KiB: got (%d, %d, %v), want (%d, %d, true)", free, total, ok, capBytes-(80<<10), capBytes)
	}

	// Lowering capacity below current live bytes clamps free to 0.
	fs.SetCapacityLimit(64 << 10)
	free, total, ok = provider.DiskSpace()
	if !ok || total != 64<<10 || free != 0 {
		t.Fatalf("after lowering cap below live bytes: got (%d, %d, %v), want (0, %d, true)", free, total, ok, 64<<10)
	}

	// Restore capacity, close and remove files; free space increases back.
	fs.SetCapacityLimit(capBytes)
	if err := f1.Close(); err != nil {
		t.Fatalf("Close a.bin: %v", err)
	}
	if err := fs.Remove("a.bin"); err != nil {
		t.Fatalf("Remove a.bin: %v", err)
	}
	free, total, ok = provider.DiskSpace()
	if !ok || total != capBytes || free != capBytes-(48<<10) {
		t.Fatalf("after removing a.bin: got (%d, %d, %v), want (%d, %d, true)", free, total, ok, capBytes-(48<<10), capBytes)
	}

	if err := f2.Close(); err != nil {
		t.Fatalf("Close b.bin: %v", err)
	}
	if err := fs.Remove("b.bin"); err != nil {
		t.Fatalf("Remove b.bin: %v", err)
	}
	free, total, ok = provider.DiskSpace()
	if !ok || total != capBytes || free != capBytes {
		t.Fatalf("after removing all files: got (%d, %d, %v), want (%d, %d, true)", free, total, ok, capBytes, capBytes)
	}

	// Setting capacity back to 0 restores unlimited (ok=false).
	fs.SetCapacityLimit(0)
	if free, total, ok := provider.DiskSpace(); ok || free != 0 || total != 0 {
		t.Fatalf("expected (0, 0, false) after resetting limit to 0, got (%d, %d, %v)", free, total, ok)
	}
}
