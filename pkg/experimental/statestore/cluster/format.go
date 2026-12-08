package cluster

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

const (
	// CurrentFormatVersion is the on-disk and control-plane storage format
	// version written by this binary.
	CurrentFormatVersion uint32 = 1

	// MinSupportedFormatVersion is the oldest on-disk format version this
	// binary can open and the default rollback floor enforced on newly
	// initialized clusters.
	MinSupportedFormatVersion uint32 = 1

	dataDirFormatFilename   = "format.json"
	dataDirFormatTmpPattern = "format.json.tmp.*"
)

// ErrIncompatibleFormat is returned when a data directory or registering node
// violates the storage format version floor.
var ErrIncompatibleFormat = errors.New("cluster: incompatible storage format version")

// DataDirFormat is persisted atomically in <data-dir>/format.json before the
// WAL or shard engines open so an older binary fails closed on rollback once a
// newer release raises min_reader_version.
type DataDirFormat struct {
	FormatVersion    uint32 `json:"format_version"`
	MinReaderVersion uint32 `json:"min_reader_version"`
}

// EnsureDataDirFormat validates and persists <dataDir>/format.json for the
// current binary's format versions before opening Raft, WAL, or shard engines.
func EnsureDataDirFormat(dataDir string) (DataDirFormat, error) {
	return ensureDataDirFormatWithVersions(dataDir, CurrentFormatVersion, MinSupportedFormatVersion)
}

func ensureDataDirFormatWithVersions(dataDir string, currentVer, minSupportedVer uint32) (DataDirFormat, error) {
	if dataDir == "" {
		return DataDirFormat{}, nil
	}
	if currentVer == 0 || minSupportedVer == 0 || minSupportedVer > currentVer {
		return DataDirFormat{}, fmt.Errorf("%w: invalid binary format bounds (current=%d min=%d)", ErrIncompatibleFormat, currentVer, minSupportedVer)
	}
	if err := sys.OSDirs.MkdirAll(dataDir); err != nil {
		return DataDirFormat{}, fmt.Errorf("cluster: mkdir data dir %q: %w", dataDir, err)
	}

	path := filepath.Join(dataDir, dataDirFormatFilename)
	raw, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return DataDirFormat{}, fmt.Errorf("cluster: read %s: %w", path, err)
		}
		fmtMeta := DataDirFormat{
			FormatVersion:    currentVer,
			MinReaderVersion: minSupportedVer,
		}
		if err := writeDataDirFormatAtomic(dataDir, fmtMeta); err != nil {
			return DataDirFormat{}, err
		}
		return fmtMeta, nil
	}

	// Unknown fields are intentionally allowed so a newer release can add
	// optional metadata while keeping min_reader_version compatible with v1
	// for two-phase rollbacks.
	var cur DataDirFormat
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&cur); err != nil {
		return DataDirFormat{}, fmt.Errorf("%w: decode %s: %v", ErrIncompatibleFormat, path, err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return DataDirFormat{}, fmt.Errorf("%w: trailing data in %s", ErrIncompatibleFormat, path)
	}
	if cur.FormatVersion == 0 || cur.MinReaderVersion == 0 || cur.MinReaderVersion > cur.FormatVersion {
		return DataDirFormat{}, fmt.Errorf("%w: invalid %s values (format_version=%d min_reader_version=%d)",
			ErrIncompatibleFormat, path, cur.FormatVersion, cur.MinReaderVersion)
	}
	if cur.MinReaderVersion > currentVer {
		return DataDirFormat{}, fmt.Errorf("%w: %s requires format version >= %d, binary supports %d",
			ErrIncompatibleFormat, path, cur.MinReaderVersion, currentVer)
	}
	if cur.FormatVersion < minSupportedVer {
		return DataDirFormat{}, fmt.Errorf("%w: %s format version %d is older than minimum supported %d",
			ErrIncompatibleFormat, path, cur.FormatVersion, minSupportedVer)
	}

	// Never downgrade format_version on a safe rollback where
	// cur.MinReaderVersion <= currentVer < cur.FormatVersion.
	updated := cur
	if currentVer > updated.FormatVersion {
		updated.FormatVersion = currentVer
	}
	if minSupportedVer > updated.MinReaderVersion {
		updated.MinReaderVersion = minSupportedVer
	}
	if updated != cur {
		if err := writeDataDirFormatAtomic(dataDir, updated); err != nil {
			return DataDirFormat{}, err
		}
	}
	return updated, nil
}

func writeDataDirFormatAtomic(dataDir string, meta DataDirFormat) error {
	encoded, err := json.Marshal(meta)
	if err != nil {
		return fmt.Errorf("cluster: marshal %s: %w", dataDirFormatFilename, err)
	}
	encoded = append(encoded, '\n')

	f, err := os.CreateTemp(dataDir, dataDirFormatTmpPattern)
	if err != nil {
		return fmt.Errorf("cluster: create temp %s: %w", dataDirFormatFilename, err)
	}
	tmpPath := f.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := f.Write(encoded); err != nil {
		_ = f.Close()
		return fmt.Errorf("cluster: write %s: %w", tmpPath, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("cluster: sync %s: %w", tmpPath, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("cluster: close %s: %w", tmpPath, err)
	}
	if err := os.Chmod(tmpPath, 0o644); err != nil {
		return fmt.Errorf("cluster: chmod %s: %w", tmpPath, err)
	}
	finalPath := filepath.Join(dataDir, dataDirFormatFilename)
	if err := os.Rename(tmpPath, finalPath); err != nil {
		return fmt.Errorf("cluster: rename %s -> %s: %w", tmpPath, finalPath, err)
	}
	cleanupTmp = false
	if err := sys.OSDirs.SyncDir(dataDir); err != nil {
		return fmt.Errorf("cluster: sync dir %s: %w", dataDir, err)
	}
	return nil
}
