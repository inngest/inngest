package raftcoord

import (
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/constraintapi/cluster"
)

// fsm is the Coordinator as Raft's state machine.  the separate type keeps
// Apply, Snapshot and Restore out of the Coordinator's exported methods.
type fsm Coordinator

// Apply runs one committed command on a copy of the table and publishes the
// copy.  the leader's Propose returns the error.  a command that the table
// rejects leaves the table unchanged on every node.  a command that this
// node cannot read stops the coordinator, because every other node changes
// its table with it.
func (f *fsm) Apply(l *raft.Log) any {
	c := (*Coordinator)(f)
	if err := c.Err(); err != nil {
		// the later commands build on the command this node did not apply,
		// so the table stays as it was at the stop.
		return err
	}
	cmd, err := cluster.DecodeCommand(l.Data)
	if err == nil {
		if v := cluster.CommandVersion(cmd); v > f.cfg.Protocols.High() {
			err = fmt.Errorf("command %s is from protocol version %d and this node speaks %s", cluster.CommandKind(cmd), v, f.cfg.Protocols)
		}
	}
	if err != nil {
		f.metrics.events.Inc(evCommands, "unknown", "undecodable")
		err = fmt.Errorf("raftcoord: Raft log entry %d: %w", l.Index, err)
		c.failStop(failCommand, err)
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	next := f.table.Clone()
	if err := next.Apply(cmd); err != nil {
		f.metrics.events.Inc(evCommands, cluster.CommandKind(cmd), "rejected")
		return err
	}
	f.metrics.events.Inc(evCommands, cluster.CommandKind(cmd), "applied")
	if r, ok := cmd.(cluster.RegisterNode); ok {
		if f.registered == nil {
			f.registered = map[string]report{}
		}
		f.registered[r.ID] = report{
			at:     time.Now(),
			bootID: r.BootID,
		}
	}
	f.publish(next)
	f.checkProtocol(next)
	return nil
}

// Snapshot returns the current table.  no copy is made because a published
// table never changes.
func (f *fsm) Snapshot() (raft.FSMSnapshot, error) {
	if err := (*Coordinator)(f).Err(); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return snapshot{table: f.table}, nil
}

// Restore replaces the table with the one in a snapshot.  a table that this
// node cannot read stops the coordinator for the same reason as in Apply.
func (f *fsm) Restore(rc io.ReadCloser) error {
	defer rc.Close()
	c := (*Coordinator)(f)
	if err := c.Err(); err != nil {
		return err
	}
	b, err := io.ReadAll(rc)
	if err != nil {
		return err
	}
	table, err := cluster.DecodeTable(b)
	if err != nil {
		err = fmt.Errorf("raftcoord: snapshot: %w", err)
		c.failStop(failSnapshot, err)
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.publish(table)
	f.checkProtocol(table)
	return nil
}

// checkProtocol stops the coordinator when this node does not speak the
// active protocol version of table.  the next command can be of that
// version, and this node cannot read it.  only a newer version stops it,
// because a node that joins replays commands from before every raise.
func (f *fsm) checkProtocol(table *cluster.Table) {
	if v := table.ActiveProtocol(); v > f.cfg.Protocols.High() {
		(*Coordinator)(f).failStop(failProtocol, fmt.Errorf("raftcoord: the cluster uses protocol version %d and this node speaks %s", v, f.cfg.Protocols))
	}
}

// publish replaces the table and wakes every caller that waits on the
// channel from Table.  the caller has the mutex.
func (f *fsm) publish(table *cluster.Table) {
	f.table = table
	for n := range f.registered {
		if _, ok := table.Nodes[n]; !ok {
			delete(f.registered, n)
		}
	}
	if f.addrs != nil {
		for id, info := range table.Nodes {
			if info.Addr != "" {
				f.addrs[raft.ServerID(id)] = info.Addr
			}
		}
	}
	close(f.changed)
	f.changed = make(chan struct{})
}

// snapshot writes one table as JSON.
type snapshot struct {
	table *cluster.Table
}

func (s snapshot) Persist(sink raft.SnapshotSink) error {
	if err := json.NewEncoder(sink).Encode(s.table); err != nil {
		_ = sink.Cancel()
		return err
	}
	return sink.Close()
}

func (snapshot) Release() {}
