package pebblesnap

import (
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
)

// SyncDir fsyncs dir on fs.
func SyncDir(fs vfs.FS, dir string) error {
	return installmarker.SyncDirVFS(fs, dir)
}

// SyncParentDir fsyncs parent directory dir on fs.
func SyncParentDir(fs vfs.FS, dir string) error {
	return installmarker.SyncParentDirVFS(fs, dir)
}

// VFSDirs adapts a Pebble vfs.FS to sys.DirStore for sys.MkdirAllSynced.
type VFSDirs = installmarker.VFSDirs
