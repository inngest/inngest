package partgroup

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/topology"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

const (
	// MaxSnapReadSessions caps concurrent live-migration partition snapshot
	// read sessions per partition group.
	MaxSnapReadSessions = 64

	// SnapSessionIdleTTL bounds how long idle partition snapshot read sessions,
	// install buffers, and completed-install retry records remain live before
	// eviction.
	SnapSessionIdleTTL = 60 * time.Second

	// DefaultReclaimFlushTimeout is the default deadline applied to
	// Runtime.ReclaimWAL when no explicit ReclaimTimeout is configured.
	DefaultReclaimFlushTimeout = 10 * time.Second
)

func contextCauseOrErr(ctx context.Context) error {
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return ctx.Err()
}

func defaultLogger(l *slog.Logger) *slog.Logger {
	if l != nil {
		return l
	}
	return slog.Default()
}

// withClockTimeout derives a child context that cancels after d on clock.
func withClockTimeout(parent context.Context, clock sys.Clock, d time.Duration) (context.Context, context.CancelFunc) {
	if d <= 0 {
		return context.WithCancel(parent)
	}
	if clock == nil {
		return context.WithTimeout(parent, d)
	}
	if _, real := clock.(*sys.RealClock); real {
		return context.WithTimeout(parent, d)
	}
	ctx, cancel := context.WithCancelCause(parent)
	timer := clock.AfterFunc(d, func() {
		cancel(context.DeadlineExceeded)
	})
	return ctx, func() {
		timer.Stop()
		cancel(context.Canceled)
	}
}

// LocalSyncReplicationHook is an optional extension of engine.ReplicationHook
// that overlaps follower replication with local WAL durability waits.
type LocalSyncReplicationHook interface {
	OnMutationWithLocalSync(ctx context.Context, rec wal.Record, waitLocal func() error) error
}

// RepHookAdapter adapts engine.ReplicationHook to shard.ReplicationHook.
type RepHookAdapter struct {
	Inner engine.ReplicationHook
}

func (a *RepHookAdapter) OnMutation(ctx context.Context, rec wal.Record) error {
	return a.Inner.OnMutation(ctx, rec)
}

// LocalSyncHookAdapter adapts a LocalSyncReplicationHook to shard.ReplicationHook
// and shard.LocalSyncReplicationHook.
type LocalSyncHookAdapter struct {
	Base  engine.ReplicationHook
	Inner LocalSyncReplicationHook
}

func (a *LocalSyncHookAdapter) OnMutation(ctx context.Context, rec wal.Record) error {
	return a.Base.OnMutation(ctx, rec)
}

func (a *LocalSyncHookAdapter) OnMutationWithLocalSync(ctx context.Context, rec wal.Record, waitLocal func() error) error {
	return a.Inner.OnMutationWithLocalSync(ctx, rec, waitLocal)
}

// ReadWaiterAdapter adapts engine.ReadCommitWaiter to shard.ReadCommitWaiter,
// translating topology.ErrNotPrimary into shard.ErrFenced.
type ReadWaiterAdapter struct {
	Inner engine.ReadCommitWaiter
}

func (a *ReadWaiterAdapter) WaitCommitted(ctx context.Context, lsn uint64) error {
	err := a.Inner(ctx, lsn)
	if errors.Is(err, topology.ErrNotPrimary) {
		return fmt.Errorf("%w: %w", shard.ErrFenced, err)
	}
	return err
}
