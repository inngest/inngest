package sim

import (
	"errors"
	"testing"
)

func TestSimFSPermanentFaultsAndClear(t *testing.T) {
	fs := NewSimFS(NewRand(42))
	f, err := fs.Open("test.dat")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = f.Close() }()

	if _, err := f.Pwrite([]byte("hello"), 0); err != nil {
		t.Fatalf("initial Pwrite: %v", err)
	}
	if err := f.Fdatasync(); err != nil {
		t.Fatalf("initial Fdatasync: %v", err)
	}
	if err := fs.SyncDir(); err != nil {
		t.Fatalf("initial SyncDir: %v", err)
	}

	// Sticky permanent write error fails Pwrite and Truncate repeatedly.
	fs.InjectPermanentWriteError(ErrNoSpace)
	for i := 0; i < 5; i++ {
		if _, err := f.Pwrite([]byte("world"), 5); !errors.Is(err, ErrNoSpace) {
			t.Fatalf("Pwrite iter %d: got %v, want ErrNoSpace", i, err)
		}
		if err := f.Truncate(10); !errors.Is(err, ErrNoSpace) {
			t.Fatalf("Truncate iter %d: got %v, want ErrNoSpace", i, err)
		}
	}

	// Sticky permanent sync error fails Fdatasync and SyncDir repeatedly.
	fs.InjectPermanentSyncError(ErrInjectedIO)
	for i := 0; i < 5; i++ {
		if err := f.Fdatasync(); !errors.Is(err, ErrInjectedIO) {
			t.Fatalf("Fdatasync iter %d: got %v, want ErrInjectedIO", i, err)
		}
		if err := fs.SyncDir(); !errors.Is(err, ErrInjectedIO) {
			t.Fatalf("SyncDir iter %d: got %v, want ErrInjectedIO", i, err)
		}
	}

	// Sticky permanent read error via negative count fails Pread repeatedly.
	fs.InjectReadError(ErrInjectedIO, -1)
	buf := make([]byte, 5)
	for i := 0; i < 5; i++ {
		if _, err := f.Pread(buf, 0); !errors.Is(err, ErrInjectedIO) {
			t.Fatalf("Pread iter %d: got %v, want ErrInjectedIO", i, err)
		}
	}

	// ClearFaults disarms all write, read, and sync faults.
	fs.ClearFaults()
	if _, err := f.Pwrite([]byte("world"), 5); err != nil {
		t.Fatalf("Pwrite after ClearFaults: %v", err)
	}
	if err := f.Fdatasync(); err != nil {
		t.Fatalf("Fdatasync after ClearFaults: %v", err)
	}
	if err := fs.SyncDir(); err != nil {
		t.Fatalf("SyncDir after ClearFaults: %v", err)
	}
	if n, err := f.Pread(buf, 0); err != nil || n != 5 || string(buf) != "hello" {
		t.Fatalf("Pread after ClearFaults = (%d, %q, %v), want (5, hello, nil)", n, string(buf), err)
	}

	// Counted faults (count > 0) still decrement to 0.
	fs.InjectWriteError(ErrInjectedIO, 2)
	for i := 0; i < 2; i++ {
		if _, err := f.Pwrite([]byte("!"), 10); !errors.Is(err, ErrInjectedIO) {
			t.Fatalf("counted Pwrite %d: got %v, want ErrInjectedIO", i, err)
		}
	}
	if _, err := f.Pwrite([]byte("!"), 10); err != nil {
		t.Fatalf("Pwrite after counted fault exhausted: %v", err)
	}

	// InjectPermanent* with nil clears that fault.
	fs.InjectPermanentSyncError(ErrNoSpace)
	if err := f.Fdatasync(); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("expected ErrNoSpace, got %v", err)
	}
	fs.InjectPermanentSyncError(nil)
	if err := f.Fdatasync(); err != nil {
		t.Fatalf("expected nil after InjectPermanentSyncError(nil), got %v", err)
	}
}
