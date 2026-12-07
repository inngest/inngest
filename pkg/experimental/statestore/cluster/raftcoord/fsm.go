package raftcoord

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
)

type applyResult struct {
	table *cluster.Table
	err   error
}

// fsm adapts RaftCoordinator as a hashicorp/raft.FSM without exposing Raft
// FSM callbacks on the exported RaftCoordinator API.
type fsm RaftCoordinator

func (f *fsm) Apply(l *raft.Log) any {
	c := (*RaftCoordinator)(f)
	if hookPtr := c.onBeforeFSMApply.Load(); hookPtr != nil && *hookPtr != nil {
		(*hookPtr)(l)
	}
	cmd, err := cluster.DecodeCommand(l.Data)
	if err != nil {
		c.metrics.events.Inc(evCommands, "unknown", "decode_error")
		return applyResult{err: fmt.Errorf("raftcoord: log index %d: %w", l.Index, err)}
	}
	kind := string(cmd.Type)
	if kind == "" {
		kind = "unknown"
	}
	if cmd.ExpectedRaftTerm != 0 && l.Term != cmd.ExpectedRaftTerm {
		c.metrics.events.Inc(evCommands, kind, "rejected")
		return applyResult{err: cluster.ErrNotLeader}
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if cmd.Type == cluster.CmdMarkNodesSeen {
		if err := c.markNodesSeenLocked(cmd); err != nil {
			c.metrics.events.Inc(evCommands, kind, "rejected")
			return applyResult{err: err}
		}
		c.metrics.events.Inc(evCommands, kind, "applied")
		return applyResult{table: c.table}
	}
	next, err := c.table.Apply(cmd)
	if err != nil {
		c.metrics.events.Inc(evCommands, kind, "rejected")
		return applyResult{err: err}
	}
	if cmd.Type == cluster.CmdRemoveNode {
		delete(c.lastSeenMS, cmd.NodeID)
	}
	c.publishLocked(next)
	c.metrics.events.Inc(evCommands, kind, "applied")
	return applyResult{table: next}
}

// markNodesSeenLocked sets the last seen time of each node in cmd.SeenNodes
// to cmd.LeaderNowMS.  the time never moves back.  it skips unknown and
// removed nodes, so a node removed after the leader read the table does not
// fail the command.  the times are not in the routing table, so the command
// changes no table version and wakes no table watcher.
func (c *RaftCoordinator) markNodesSeenLocked(cmd cluster.Command) error {
	if cmd.LeaderNowMS <= 0 || len(cmd.SeenNodes) == 0 {
		return fmt.Errorf("%w: LeaderNowMS and SeenNodes are required", cluster.ErrInvalidCommand)
	}
	for _, id := range cmd.SeenNodes {
		node, ok := c.table.Nodes[id]
		if !ok || node.Removed || c.lastSeenMS[id] >= cmd.LeaderNowMS {
			continue
		}
		c.lastSeenMS[id] = cmd.LeaderNowMS
	}
	return nil
}

func (f *fsm) Snapshot() (raft.FSMSnapshot, error) {
	c := (*RaftCoordinator)(f)
	c.mu.Lock()
	t := c.table
	seen := maps.Clone(c.lastSeenMS)
	c.mu.Unlock()
	// Table values are immutable once published, so capturing the pointer is
	// safe without cloning.
	return tableSnapshot{
		table:      t,
		lastSeenMS: seen,
	}, nil
}

func (f *fsm) Restore(rc io.ReadCloser) error {
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		return fmt.Errorf("raftcoord: read snapshot: %w", err)
	}
	var snap snapshotData
	if err := json.Unmarshal(b, &snap); err != nil {
		return fmt.Errorf("raftcoord: decode snapshot: %w", err)
	}
	rawTable := bytes.TrimSpace(snap.Table)
	if len(rawTable) == 0 || bytes.Equal(rawTable, []byte("null")) {
		return fmt.Errorf("raftcoord: decode snapshot: missing table")
	}
	t, err := cluster.DecodeTable(rawTable)
	if err != nil {
		return fmt.Errorf("raftcoord: decode snapshot: %w", err)
	}
	c := (*RaftCoordinator)(f)
	c.mu.Lock()
	defer c.mu.Unlock()
	lastSeen := make(map[string]int64, len(snap.LastSeenMS))
	for id, ts := range snap.LastSeenMS {
		if node, ok := t.Nodes[id]; ok && !node.Removed {
			lastSeen[id] = ts
		}
	}
	c.lastSeenMS = lastSeen
	c.publishLocked(t)
	return nil
}

// snapshotData is the content of a Raft snapshot of the coordinator.
type snapshotData struct {
	Table json.RawMessage `json:"table"`
	// LastSeenMS maps a node ID to the leader wall clock when a leader last
	// saw the node live.
	LastSeenMS map[string]int64 `json:"last_seen_ms,omitempty"`
}

type tableSnapshot struct {
	table      *cluster.Table
	lastSeenMS map[string]int64
}

func (s tableSnapshot) Persist(sink raft.SnapshotSink) error {
	tb, err := s.table.MarshalBinary()
	if err != nil {
		_ = sink.Cancel()
		return err
	}
	b, err := json.Marshal(snapshotData{
		Table:      tb,
		LastSeenMS: s.lastSeenMS,
	})
	if err != nil {
		_ = sink.Cancel()
		return err
	}
	if _, err := sink.Write(b); err != nil {
		_ = sink.Cancel()
		return err
	}
	return sink.Close()
}

func (tableSnapshot) Release() {}
