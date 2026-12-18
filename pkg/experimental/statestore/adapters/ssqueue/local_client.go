package ssqueue

import (
	"context"

	"github.com/inngest/inngest/pkg/experimental/statestore/clients/queue"
)

// LocalBackend is the in-process queue used by NewEmbedded.
type LocalBackend = queueclient.LocalBackend

var _ QueueClient = (*LocalBackend)(nil)

// NewLocalBackend opens the in-process queue.  an empty directory uses memory.
// a directory saves the queue to disk so it can recover after a restart.
func NewLocalBackend(ctx context.Context, dir string, opts ...Option) (*LocalBackend, error) {
	return newLocalBackendWithOptions(ctx, dir, applyOptions(opts))
}

func newLocalBackendWithOptions(ctx context.Context, dir string, o options) (*LocalBackend, error) {
	return queueclient.OpenLocal(ctx, dir, queueclient.LocalOptions{
		Clock:                   o.clock,
		LeaseTTL:                o.leaseTTL,
		ProvisionalLeaseTTL:     o.provisionalLeaseTTL,
		ReadySelectorTopN:       o.readySelectorTopN,
		ReadySelectorScopeCap:   o.readySelectorScopeCap,
		ReadyHubMaxEntriesPerL1: o.readyHubMaxEntriesPerL1,
		MaintenanceInterval:     o.maintenanceInterval,
		ShardID:                 o.shardID,
		VShard:                  o.vshard,
		WALDelay:                o.walDelay,
		TableOptions:            o.tableOptions,
	})
}
