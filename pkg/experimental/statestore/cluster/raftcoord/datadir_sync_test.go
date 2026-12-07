package raftcoord

import (
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/stretchr/testify/require"
)

// dataDirRecorder records each directory that New syncs on the OS
// filesystem.
type dataDirRecorder struct {
	sys.DirStore
	mu     sync.Mutex
	synced []string
}

func (r *dataDirRecorder) SyncDir(dir string) error {
	r.mu.Lock()
	r.synced = append(r.synced, dir)
	r.mu.Unlock()
	return r.DirStore.SyncDir(dir)
}

// TestNewSyncsDataDir checks that New syncs a new DataDir and its parent, and
// syncs DataDir again after raft.db and the snapshots dir are in it.  without
// the last sync a power loss soon after the first start can delete raft.db,
// and the node restarts with no stored term or vote.
func TestNewSyncsDataDir(t *testing.T) {
	rec := &dataDirRecorder{DirStore: sys.OSDirs}
	prev := dataDirs
	dataDirs = rec
	t.Cleanup(func() { dataDirs = prev })

	root := t.TempDir()
	dir := filepath.Join(root, "raft")
	_, trans := NewInmemTransport("raft-datadir-sync")
	coord, err := New(Config{
		ID:       "n1",
		Addr:     "10.20.0.1:7000",
		RaftAddr: "raft-datadir-sync",
		Peers: []Peer{{
			ID:       "n1",
			RaftAddr: "raft-datadir-sync",
			Addr:     "10.20.0.1:7000",
			Voter:    true,
		}},
		DataDir:       dir,
		Clock:         newTestMonoClock(),
		RaftTransport: trans,
		TuneRaft:      fastInternalRaft,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = coord.Close() })
	require.Eventually(t, coord.IsLeader, 5*time.Second, 15*time.Millisecond)

	require.FileExists(t, filepath.Join(dir, "raft.db"))
	require.DirExists(t, filepath.Join(dir, "snapshots"))
	rec.mu.Lock()
	defer rec.mu.Unlock()
	require.Equal(t, []string{dir, root, dir}, rec.synced,
		"New must sync DataDir and its parent, then DataDir after raft.db and snapshots exist")
}
