package executor

import (
	"context"
	"errors"
	"sync"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/cqrs"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution/state"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/oklog/ulid/v2"
)

const cancelledRunCacheLimit = 4096

type cancelledRunKey struct {
	AccountID  uuid.UUID
	EnvID      uuid.UUID
	FunctionID uuid.UUID
	RunID      ulid.ULID
}

func cancelledRunKeyFromID(id sv2.ID) cancelledRunKey {
	return cancelledRunKey{
		AccountID:  id.Tenant.AccountID,
		EnvID:      id.Tenant.EnvID,
		FunctionID: id.FunctionID,
		RunID:      id.RunID,
	}
}

type cancelledRunCache struct {
	mu   sync.Mutex
	keys map[cancelledRunKey]struct{}
	fifo []cancelledRunKey
}

func (c *cancelledRunCache) add(id sv2.ID) {
	key := cancelledRunKeyFromID(id)
	c.mu.Lock()
	defer c.mu.Unlock()

	if _, ok := c.keys[key]; ok {
		return
	}
	if len(c.fifo) == cancelledRunCacheLimit {
		delete(c.keys, c.fifo[0])
		c.fifo = c.fifo[1:]
	}
	c.keys[key] = struct{}{}
	c.fifo = append(c.fifo, key)
}

func (c *cancelledRunCache) contains(id sv2.ID) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.keys[cancelledRunKeyFromID(id)]
	return ok
}

// WithCancelledRunCleanup enables detection of leftover work for cancelled runs.
func WithCancelledRunCleanup() ExecutorOpt {
	return set(func(e *executor) {
		e.cancelledRuns = &cancelledRunCache{keys: make(map[cancelledRunKey]struct{})}
	})
}

// IsCancelledRunGone reports whether a cancelled run's active state is gone.
func (e *executor) IsCancelledRunGone(ctx context.Context, id sv2.ID) bool {
	if e.cancelledRuns == nil || e.smv2 == nil {
		return false
	}
	_, err := e.smv2.LoadMetadata(ctx, id)
	if !errors.Is(err, state.ErrRunNotFound) && !errors.Is(err, sv2.ErrMetadataNotFound) {
		return false
	}
	if e.cancelledRuns.contains(id) {
		return true
	}
	if e.traceReader == nil {
		return false
	}
	run, err := e.traceReader.GetTraceRun(ctx, cqrs.TraceRunIdentifier{
		AccountID:   id.Tenant.AccountID,
		WorkspaceID: id.Tenant.EnvID,
		FunctionID:  id.FunctionID,
		RunID:       id.RunID,
	})
	return err == nil && run != nil &&
		run.AccountID == id.Tenant.AccountID &&
		run.WorkspaceID == id.Tenant.EnvID &&
		run.FunctionID == id.FunctionID &&
		run.RunID == id.RunID.String() &&
		run.Status == enums.RunStatusCancelled
}
