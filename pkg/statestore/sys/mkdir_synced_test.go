package sys

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
)

// recordingDirs records each directory that SyncDir syncs on the OS
// filesystem.
type recordingDirs struct {
	DirStore
	synced []string
}

func (r *recordingDirs) SyncDir(dir string) error {
	r.synced = append(r.synced, dir)
	return r.DirStore.SyncDir(dir)
}

// TestNewOSFileStoreSyncsNewDirs checks that NewOSFileStore syncs each
// directory that it creates and the first directory above them that existed.
// it also syncs an existing directory and its parent, because an earlier
// process can stop before its syncs.  without these syncs a power loss can
// delete a shard directory together with the install marker file in it.
func TestNewOSFileStoreSyncsNewDirs(t *testing.T) {
	rec := &recordingDirs{DirStore: OSDirs}
	prev := osDirs
	osDirs = rec
	t.Cleanup(func() { osDirs = prev })

	root := t.TempDir()
	data := filepath.Join(root, "data")
	shard := filepath.Join(data, "shard-1")
	cold := filepath.Join(shard, "cold")
	kv := filepath.Join(shard, "kv")

	steps := []struct {
		dir  string
		want []string
	}{
		{
			dir:  cold,
			want: []string{cold, shard, data, root},
		},
		{
			dir:  cold,
			want: []string{cold, shard},
		},
		{
			dir:  kv,
			want: []string{kv, shard},
		},
	}
	for _, step := range steps {
		rec.synced = nil
		if _, err := NewOSFileStore(step.dir); err != nil {
			t.Fatalf("NewOSFileStore(%s): %v", step.dir, err)
		}
		if st, err := os.Stat(step.dir); err != nil || !st.IsDir() {
			t.Fatalf("NewOSFileStore(%s) did not create the directory: %v", step.dir, err)
		}
		if !slices.Equal(rec.synced, step.want) {
			t.Fatalf("NewOSFileStore(%s) synced %v, want %v", step.dir, rec.synced, step.want)
		}
	}

	file := filepath.Join(shard, "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, err := NewOSFileStore(file); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("NewOSFileStore on a regular file = %v, want ENOTDIR", err)
	}
}
