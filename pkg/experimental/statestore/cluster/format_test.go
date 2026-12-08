package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDataDirFormatLifecycleAndRollbackFloor(t *testing.T) {
	t.Run("fresh_v1_create_and_reopen", func(t *testing.T) {
		dir := t.TempDir()
		meta, err := EnsureDataDirFormat(dir)
		require.NoError(t, err)
		require.Equal(t, DataDirFormat{
			FormatVersion:    CurrentFormatVersion,
			MinReaderVersion: MinSupportedFormatVersion,
		}, meta)

		raw, err := os.ReadFile(filepath.Join(dir, dataDirFormatFilename))
		require.NoError(t, err)
		var onDisk DataDirFormat
		require.NoError(t, json.Unmarshal(raw, &onDisk))
		require.Equal(t, meta, onDisk)

		reopen, err := EnsureDataDirFormat(dir)
		require.NoError(t, err)
		require.Equal(t, meta, reopen)
	})

	t.Run("two_phase_upgrade_and_safe_rollback_then_floor_bump_blocks_old_binary", func(t *testing.T) {
		dir := t.TempDir()

		// Phase 0: initial v1 launch creates {format_version: 1, min_reader_version: 1}.
		meta, err := ensureDataDirFormatWithVersions(dir, 1, 1)
		require.NoError(t, err)
		require.Equal(t, DataDirFormat{FormatVersion: 1, MinReaderVersion: 1}, meta)

		// Phase 1: v2 binary compatible with v1 readers raises format_version to 2
		// while keeping min_reader_version at 1 so rollback to v1 remains allowed.
		meta, err = ensureDataDirFormatWithVersions(dir, 2, 1)
		require.NoError(t, err)
		require.Equal(t, DataDirFormat{FormatVersion: 2, MinReaderVersion: 1}, meta)

		// Safe rollback to v1 succeeds without downgrading format_version on disk.
		meta, err = ensureDataDirFormatWithVersions(dir, 1, 1)
		require.NoError(t, err)
		require.Equal(t, DataDirFormat{FormatVersion: 2, MinReaderVersion: 1}, meta)

		// Phase 2: v2 binary with min_reader_version=2 raises the floor.
		meta, err = ensureDataDirFormatWithVersions(dir, 2, 2)
		require.NoError(t, err)
		require.Equal(t, DataDirFormat{FormatVersion: 2, MinReaderVersion: 2}, meta)

		// Unsafe rollback to v1 is now refused with ErrIncompatibleFormat.
		_, err = ensureDataDirFormatWithVersions(dir, 1, 1)
		require.ErrorIs(t, err, ErrIncompatibleFormat)

		// A future v3 binary that dropped v1 support also rejects a v1-only dir.
		v1Dir := t.TempDir()
		_, err = ensureDataDirFormatWithVersions(v1Dir, 1, 1)
		require.NoError(t, err)
		_, err = ensureDataDirFormatWithVersions(v1Dir, 3, 2)
		require.ErrorIs(t, err, ErrIncompatibleFormat)
	})

	t.Run("future_format_with_unknown_fields_and_compatible_min_reader_succeeds", func(t *testing.T) {
		dir := t.TempDir()
		// Simulates a v2 binary adding optional metadata while keeping
		// min_reader_version=1 for safe two-phase rollback to v1.
		v2Body := `{"format_version":2,"min_reader_version":1,"created_build":"v2.0.0","features":["future-opt"]}`
		require.NoError(t, os.WriteFile(filepath.Join(dir, dataDirFormatFilename), []byte(v2Body), 0o644))

		meta, err := EnsureDataDirFormat(dir)
		require.NoError(t, err)
		require.Equal(t, DataDirFormat{FormatVersion: 2, MinReaderVersion: 1}, meta)

		// Must not overwrite/downgrade v2's manifest when rolling back safely.
		after, err := os.ReadFile(filepath.Join(dir, dataDirFormatFilename))
		require.NoError(t, err)
		require.Equal(t, v2Body, string(after))
	})

	t.Run("concurrent_startups_and_leftover_tmp_files_never_corrupt", func(t *testing.T) {
		dir := t.TempDir()
		// Simulate a crashed prior writer leaving behind a torn temp file.
		require.NoError(t, os.WriteFile(filepath.Join(dir, "format.json.tmp.crashed"), []byte(`{"format_ver`), 0o644))

		const workers = 16
		var wg sync.WaitGroup
		errs := make(chan error, workers)
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := ensureDataDirFormatWithVersions(dir, 1, 1)
				errs <- err
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			require.NoError(t, err)
		}

		// Concurrent v1 -> v2 upgrades must also succeed without clobbering temp files.
		errs2 := make(chan error, workers)
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := ensureDataDirFormatWithVersions(dir, 2, 1)
				errs2 <- err
			}()
		}
		wg.Wait()
		close(errs2)
		for err := range errs2 {
			require.NoError(t, err)
		}

		meta, err := ensureDataDirFormatWithVersions(dir, 1, 1)
		require.NoError(t, err)
		require.Equal(t, DataDirFormat{FormatVersion: 2, MinReaderVersion: 1}, meta)

		// No new temp files leaked (only format.json and the pre-seeded crashed file).
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		require.Len(t, entries, 2)
	})

	t.Run("corrupt_or_invalid_manifest_fails_closed", func(t *testing.T) {
		cases := []struct {
			name string
			body string
		}{
			{name: "invalid_json", body: "{not-json"},
			{name: "zero_format_version", body: `{"format_version":0,"min_reader_version":1}`},
			{name: "zero_min_reader", body: `{"format_version":1,"min_reader_version":0}`},
			{name: "min_exceeds_format", body: `{"format_version":1,"min_reader_version":2}`},
			{name: "trailing_garbage", body: `{"format_version":1,"min_reader_version":1}{}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				require.NoError(t, os.WriteFile(filepath.Join(dir, dataDirFormatFilename), []byte(tc.body), 0o644))
				_, err := EnsureDataDirFormat(dir)
				require.ErrorIs(t, err, ErrIncompatibleFormat)
			})
		}
	})

	t.Run("new_node_fails_before_opening_wal_when_format_floor_exceeds_binary", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, writeDataDirFormatAtomic(dir, DataDirFormat{
			FormatVersion:    CurrentFormatVersion + 1,
			MinReaderVersion: CurrentFormatVersion + 1,
		}))

		coord := NewMemCoordinator(nil)
		tr := NewMemTransport(nil)
		_, err := NewNode(NodeConfig{
			NodeID:      "n1",
			Addr:        "n1:9001",
			DataDir:     dir,
			KeyTTL:      time.Hour,
			Coordinator: coord,
			Transport:   tr,
		})
		require.True(t, errors.Is(err, ErrIncompatibleFormat), "expected ErrIncompatibleFormat, got %v", err)

		// WAL directory must not have been created or mutated.
		_, statErr := os.Stat(filepath.Join(dir, "wal"))
		require.True(t, os.IsNotExist(statErr), "expected wal dir not to be created on incompatible format, statErr=%v", statErr)
	})

	t.Run("separate_wal_dir_enforces_format_floor_even_when_data_dir_fresh", func(t *testing.T) {
		dataDir := t.TempDir()
		walDir := t.TempDir()
		require.NoError(t, writeDataDirFormatAtomic(walDir, DataDirFormat{
			FormatVersion:    CurrentFormatVersion + 1,
			MinReaderVersion: CurrentFormatVersion + 1,
		}))
		// Seed a sentinel WAL segment file to verify NewNode never touches walDir.
		sentinelPath := filepath.Join(walDir, "wal-00000001.seg")
		sentinelData := []byte("future-wal-segment-bytes-must-not-be-touched")
		require.NoError(t, os.WriteFile(sentinelPath, sentinelData, 0o644))

		coord := NewMemCoordinator(nil)
		tr := NewMemTransport(nil)
		_, err := NewNode(NodeConfig{
			NodeID:      "n1",
			Addr:        "n1:9001",
			DataDir:     dataDir,
			WALDir:      walDir,
			KeyTTL:      time.Hour,
			Coordinator: coord,
			Transport:   tr,
		})
		require.ErrorIs(t, err, ErrIncompatibleFormat)

		after, err := os.ReadFile(sentinelPath)
		require.NoError(t, err)
		require.Equal(t, sentinelData, after)
	})

	t.Run("new_node_persists_v1_format_and_reports_in_status", func(t *testing.T) {
		dir := t.TempDir()
		coord := NewMemCoordinator(nil)
		tr := NewMemTransport(nil)
		node, err := NewNode(NodeConfig{
			NodeID:      "n1",
			Addr:        "n1:9001",
			DataDir:     dir,
			KeyTTL:      time.Hour,
			Coordinator: coord,
			Transport:   tr,
		})
		require.NoError(t, err)
		defer func() { _ = node.Close() }()

		raw, err := os.ReadFile(filepath.Join(dir, dataDirFormatFilename))
		require.NoError(t, err)
		var meta DataDirFormat
		require.NoError(t, json.Unmarshal(raw, &meta))
		require.Equal(t, DataDirFormat{
			FormatVersion:    CurrentFormatVersion,
			MinReaderVersion: MinSupportedFormatVersion,
		}, meta)

		st := node.Status()
		require.Equal(t, CurrentFormatVersion, st.FormatVersion)
	})
}

func TestTableMinFormatVersionAndNodeReconcileEnforcement(t *testing.T) {
	tbl := NewTable()

	// CmdInit with MinFormatVersion rejects initial nodes below the floor.
	_, err := tbl.Apply(Command{
		Type:             CmdInit,
		RF:               1,
		NumKVShards:      1,
		MinFormatVersion: 2,
		Nodes: []NodeRow{
			{ID: "n1", Addr: "n1:9001", BootID: "b1", FormatVersion: 1},
		},
	})
	require.ErrorIs(t, err, ErrIncompatibleFormat)

	// Start at v1 floor with two active nodes and one removed old node.
	tbl, err = tbl.Apply(Command{
		Type:             CmdInit,
		RF:               1,
		NumKVShards:      1,
		MinFormatVersion: 1,
		Nodes: []NodeRow{
			{ID: "n1", Addr: "n1:9001", BootID: "b1", FormatVersion: 1},
		},
	})
	require.NoError(t, err)
	require.Equal(t, uint32(1), tbl.MinFormatVersion)

	tbl, err = tbl.Apply(Command{
		Type: CmdRegisterNode,
		Node: NodeRow{ID: "n2", Addr: "n2:9001", BootID: "b2", FormatVersion: 1},
	})
	require.NoError(t, err)

	// CmdSetMinFormatVersion rejects 0 and rejects raising while active nodes are still v1.
	_, err = tbl.Apply(Command{Type: CmdSetMinFormatVersion, MinFormatVersion: 0})
	require.ErrorIs(t, err, ErrInvalidCommand)
	_, err = tbl.Apply(Command{Type: CmdSetMinFormatVersion, MinFormatVersion: 2})
	require.ErrorIs(t, err, ErrIncompatibleFormat)

	// Upgrade n1 to v2, remove n2; now raising floor to 2 succeeds.
	tbl, err = tbl.Apply(Command{
		Type: CmdRegisterNode,
		Node: NodeRow{ID: "n1", Addr: "n1:9001", BootID: "b1-v2", FormatVersion: 2},
	})
	require.NoError(t, err)
	tbl, err = tbl.Apply(Command{Type: CmdRemoveNode, NodeID: "n2"})
	require.NoError(t, err)

	tbl, err = tbl.Apply(Command{Type: CmdSetMinFormatVersion, MinFormatVersion: 2})
	require.NoError(t, err)
	require.Equal(t, uint32(2), tbl.MinFormatVersion)

	// Lowering MinFormatVersion is forbidden.
	_, err = tbl.Apply(Command{Type: CmdSetMinFormatVersion, MinFormatVersion: 1})
	require.ErrorIs(t, err, ErrInvalidCommand)

	// CmdRegisterNode rejects nodes below MinFormatVersion (including omitted 0).
	_, err = tbl.Apply(Command{
		Type: CmdRegisterNode,
		Node: NodeRow{ID: "n3", Addr: "n3:9001", BootID: "b3", FormatVersion: 0},
	})
	require.ErrorIs(t, err, ErrIncompatibleFormat)
	_, err = tbl.Apply(Command{
		Type: CmdRegisterNode,
		Node: NodeRow{ID: "n3", Addr: "n3:9001", BootID: "b3", FormatVersion: 1},
	})
	require.ErrorIs(t, err, ErrIncompatibleFormat)

	// JSON round-trip preserves MinFormatVersion and FormatVersion.
	raw, err := tbl.MarshalBinary()
	require.NoError(t, err)
	decoded, err := DecodeTable(raw)
	require.NoError(t, err)
	require.Equal(t, uint32(2), decoded.MinFormatVersion)
	n1Decoded, ok := decoded.Node("n1")
	require.True(t, ok)
	require.Equal(t, uint32(2), n1Decoded.FormatVersion)

	// Seam check: a v1 Node whose NodeID is ALREADY assigned a KV shard in tbl
	// must refuse to reconcile/mount any shard once tbl.MinFormatVersion > CurrentFormatVersion.
	dir := t.TempDir()
	coord := NewMemCoordinator(nil)
	tr := NewMemTransport(nil)
	node, err := NewNode(NodeConfig{
		NodeID:      "n1",
		Addr:        "n1:9001",
		DataDir:     dir,
		KeyTTL:      time.Hour,
		Coordinator: coord,
		Transport:   tr,
	})
	require.NoError(t, err)
	defer func() { _ = node.Close() }()

	err = node.ReconcileTable(context.Background(), tbl)
	require.ErrorIs(t, err, ErrIncompatibleFormat)
	require.Equal(t, 0, node.Status().MountedShards, "under-versioned node must not mount assigned shards")
	_, shardStatErr := os.Stat(filepath.Join(dir, "shard-1"))
	require.True(t, os.IsNotExist(shardStatErr), "under-versioned node must not create shard dirs on disk")
}
