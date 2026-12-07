package raftcoord

import (
	"fmt"
	"io"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/statestore/cluster"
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
	next, err := c.table.Apply(cmd)
	if err != nil {
		c.metrics.events.Inc(evCommands, kind, "rejected")
		return applyResult{err: err}
	}
	c.publishLocked(next)
	c.metrics.events.Inc(evCommands, kind, "applied")
	return applyResult{table: next}
}

func (f *fsm) Snapshot() (raft.FSMSnapshot, error) {
	c := (*RaftCoordinator)(f)
	c.mu.Lock()
	t := c.table
	c.mu.Unlock()
	// Table values are immutable once published, so capturing the pointer is
	// safe without cloning.
	return tableSnapshot{table: t}, nil
}

func (f *fsm) Restore(rc io.ReadCloser) error {
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		return fmt.Errorf("raftcoord: read snapshot: %w", err)
	}
	t, err := cluster.DecodeTable(b)
	if err != nil {
		return fmt.Errorf("raftcoord: decode snapshot: %w", err)
	}
	c := (*RaftCoordinator)(f)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.publishLocked(t)
	return nil
}

type tableSnapshot struct {
	table *cluster.Table
}

func (s tableSnapshot) Persist(sink raft.SnapshotSink) error {
	b, err := s.table.MarshalBinary()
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
