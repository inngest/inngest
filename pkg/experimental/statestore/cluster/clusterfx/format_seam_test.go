package clusterfx

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/stretchr/testify/require"
)

// TestClusterfxFormatFloorGuardsRaftAndKVOnDisk exercises the real
// clusterfx -> raftcoord -> Node -> WAL/Pebble startup seam with real OS disk
// directories (no MemCoordinator):
//  1. Starting on a data dir whose format.json requires a newer format fails
//     promptly with ErrIncompatibleFormat BEFORE creating raft/ or wal/.
//  2. A live v1 node with Raft + Pebble KV shards writes format.json=v1 and
//     commits Table.MinFormatVersion=1; after simulating an irreversible floor
//     bump to min_reader_version=2, restarting the v1 Store fails closed
//     without modifying any existing raft, wal, or Pebble shard files.
func TestClusterfxFormatFloorGuardsRaftAndKVOnDisk(t *testing.T) {
	t.Run("fresh_incompatible_format_blocks_before_raft_or_wal_creation", func(t *testing.T) {
		dataDir := t.TempDir()
		raw, err := json.Marshal(cluster.DataDirFormat{
			FormatVersion:    cluster.CurrentFormatVersion + 1,
			MinReaderVersion: cluster.CurrentFormatVersion + 1,
		})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dataDir, "format.json"), raw, 0o644))

		store, err := New(Config{
			NodeID:         "n1",
			BindAddr:       "127.0.0.1:0",
			RaftAddr:       "127.0.0.1:0",
			DataDir:        dataDir,
			ShardCount:     0,
			IdemShardCount: 0,
			KVShardCount:   1,
			KeyTTL:         time.Hour,
			HTTPAddr:       "",
		})
		require.NoError(t, err)

		start := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err = store.Start(ctx)
		require.ErrorIs(t, err, cluster.ErrIncompatibleFormat)
		require.Less(t, time.Since(start), 2*time.Second, "incompatible startup must fail promptly")
		require.NoError(t, store.Stop(ctx))

		for _, sub := range []string{"raft", "wal", "shard-1"} {
			_, statErr := os.Stat(filepath.Join(dataDir, sub))
			require.True(t, os.IsNotExist(statErr), "expected %s not to be created on incompatible format, got %v", sub, statErr)
		}
	})

	t.Run("live_raft_and_kv_node_then_rollback_blocked_with_zero_disk_mutation", func(t *testing.T) {
		dataDir := t.TempDir()

		store, err := New(Config{
			NodeID:         "n1",
			BindAddr:       "127.0.0.1:0",
			RaftAddr:       "127.0.0.1:0",
			DataDir:        dataDir,
			ShardCount:     0,
			IdemShardCount: 0,
			KVShardCount:   1,
			KeyTTL:         time.Hour,
			HTTPAddr:       "",
		})
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		require.NoError(t, store.Start(ctx))

		// Wait for Raft leader election, CmdInit, and KV shard mount.
		require.Eventually(t, func() bool {
			tbl := store.Coordinator().Table()
			if tbl == nil || len(tbl.KVShardIDs) != 1 {
				return false
			}
			st := store.Node().Status()
			return st.OpenPrimaries >= 1 && st.FormatVersion == cluster.CurrentFormatVersion && st.MinFormatVersion == cluster.MinSupportedFormatVersion
		}, 15*time.Second, 25*time.Millisecond)

		tbl := store.Coordinator().Table()
		require.Equal(t, cluster.MinSupportedFormatVersion, tbl.MinFormatVersion)
		row, ok := tbl.Node("n1")
		require.True(t, ok)
		require.Equal(t, cluster.CurrentFormatVersion, row.FormatVersion)

		require.NoError(t, store.Stop(ctx))

		// Simulate a v2 binary raising the on-disk min_reader_version floor.
		raw, err := json.Marshal(cluster.DataDirFormat{
			FormatVersion:    cluster.CurrentFormatVersion + 1,
			MinReaderVersion: cluster.CurrentFormatVersion + 1,
		})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dataDir, "format.json"), raw, 0o644))

		snapshotDir := func(root string) map[string][]byte {
			t.Helper()
			out := make(map[string][]byte)
			err := filepath.WalkDir(root, func(p string, d os.DirEntry, walkErr error) error {
				if walkErr != nil {
					return walkErr
				}
				if d.IsDir() {
					return nil
				}
				rel, err := filepath.Rel(root, p)
				if err != nil {
					return err
				}
				b, err := os.ReadFile(p)
				if err != nil {
					return err
				}
				out[rel] = b
				return nil
			})
			require.NoError(t, err)
			return out
		}
		before := snapshotDir(dataDir)
		require.NotEmpty(t, before)

		// Starting a v1 Store against the upgraded dir must fail closed before
		// touching raft/, wal/, or Pebble shard files.
		store2, err := New(Config{
			NodeID:         "n1",
			BindAddr:       "127.0.0.1:0",
			RaftAddr:       "127.0.0.1:0",
			DataDir:        dataDir,
			ShardCount:     0,
			IdemShardCount: 0,
			KVShardCount:   1,
			KeyTTL:         time.Hour,
			HTTPAddr:       "",
		})
		require.NoError(t, err)

		start := time.Now()
		err = store2.Start(ctx)
		require.ErrorIs(t, err, cluster.ErrIncompatibleFormat)
		require.Less(t, time.Since(start), 2*time.Second)
		require.NoError(t, store2.Stop(ctx))

		after := snapshotDir(dataDir)
		require.Equal(t, before, after, "failed rollback startup mutated files on disk")
	})
}
