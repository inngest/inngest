package shard

import (
	"context"

	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// ReplicationHook is invoked by primary mutations after staging a WAL record
// and releasing engine locks, and before returning to the caller.
type ReplicationHook interface {
	OnMutation(ctx context.Context, rec wal.Record) error
}

// LocalSyncReplicationHook is an optional extension of ReplicationHook allowing
// a replicator to overlap follower replication with the primary's local WAL
// Fdatasync while guaranteeing quorum commit never advances before waitLocal
// succeeds.
type LocalSyncReplicationHook interface {
	ReplicationHook
	OnMutationWithLocalSync(ctx context.Context, rec wal.Record, waitLocal func() error) error
}

// ReadCommitWaiter blocks until lsn is committed on the shard or ctx ends (or
// the shard is fenced/closed).
type ReadCommitWaiter interface {
	WaitCommitted(ctx context.Context, lsn uint64) error
}

// ReadCommitWaiterFunc adapts a plain function to ReadCommitWaiter.
type ReadCommitWaiterFunc func(ctx context.Context, lsn uint64) error

// WaitCommitted implements ReadCommitWaiter.
func (f ReadCommitWaiterFunc) WaitCommitted(ctx context.Context, lsn uint64) error {
	return f(ctx, lsn)
}

// TraceEvent records a single shard runtime transition for TLA+ conformance
// checking against ShardCommit.tla, ShardApply.tla, and ShardInstall.tla.
type TraceEvent struct {
	Action     string
	RecordID   RecordID
	Watermarks Watermarks
	Extra      map[string]any
}

// TraceSink receives structured shard runtime transition events.
type TraceSink func(TraceEvent)

// LifecycleObserver receives optional callbacks on shard runtime lifecycle
// transitions so engine-specific cluster shells (such as queue's ReadyHub,
// ClaimWorkReplayCache, and off-actor ReadyHub resync loop) can react cleanly
// without reaching into shard.Runtime internals.
//
// Callbacks are invoked without holding any runtime leaf or engine locks.
type LifecycleObserver interface {
	OnFenced()
	OnUnfenced(term uint64, primary bool)
	OnWipeForInstall()
	OnResetFromSnapshot(lsn uint64)
	OnClosed()
}

// NopLifecycleObserver is an embeddable no-op implementation of
// LifecycleObserver for observers that only handle a subset of transitions.
type NopLifecycleObserver struct{}

func (NopLifecycleObserver) OnFenced()                        {}
func (NopLifecycleObserver) OnUnfenced(uint64, bool)          {}
func (NopLifecycleObserver) OnWipeForInstall()                {}
func (NopLifecycleObserver) OnResetFromSnapshot(uint64)       {}
func (NopLifecycleObserver) OnClosed()                        {}
