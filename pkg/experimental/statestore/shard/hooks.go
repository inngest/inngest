package shard

import (
	"context"

	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// ReplicationHook receives staged writes after the engine releases its
// locks.  waiting for replication under those locks can block apply.
type ReplicationHook interface {
	OnMutation(ctx context.Context, rec wal.Record) error
}

// LocalSyncReplicationHook lets followers sync while the primary waits for its
// WAL.  the replicator must call waitLocal before it counts the primary
// towards commit.
type LocalSyncReplicationHook interface {
	ReplicationHook
	OnMutationWithLocalSync(ctx context.Context, rec wal.Record, waitLocal func() error) error
}

// ReadCommitWaiter delays a read until the record it depends on commits or the
// wait fails.
type ReadCommitWaiter interface {
	WaitCommitted(ctx context.Context, lsn uint64) error
}

// ReadCommitWaiterFunc adapts a plain function to ReadCommitWaiter.
type ReadCommitWaiterFunc func(ctx context.Context, lsn uint64) error

// WaitCommitted implements ReadCommitWaiter.
func (f ReadCommitWaiterFunc) WaitCommitted(ctx context.Context, lsn uint64) error {
	return f(ctx, lsn)
}

// TraceEvent pairs a runtime action with the record and watermarks used to
// check the models in shard/spec.
type TraceEvent struct {
	Action     string
	RecordID   RecordID
	Watermarks Watermarks
	Extra      map[string]any
}

// TraceSink receives structured shard runtime transition events.
type TraceSink func(TraceEvent)

// LifecycleObserver lets the queue stop ready notifications when a shard loses
// its role or replaces its table.  callbacks run without the engine locks or
// the locks that protect the observer.
type LifecycleObserver interface {
	OnFenced()
	OnUnfenced(term uint64, primary bool)
	OnWipeForInstall()
	OnResetFromSnapshot(lsn uint64)
	OnClosed()
}

// NopLifecycleObserver supplies empty callbacks so an observer can handle only
// the events it needs.
type NopLifecycleObserver struct{}

func (NopLifecycleObserver) OnFenced()                  {}
func (NopLifecycleObserver) OnUnfenced(uint64, bool)    {}
func (NopLifecycleObserver) OnWipeForInstall()          {}
func (NopLifecycleObserver) OnResetFromSnapshot(uint64) {}
func (NopLifecycleObserver) OnClosed()                  {}
