// Package recordclient connects callers to local and cluster record stores.
package recordclient

import (
	"context"

	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/oklog/ulid/v2"
)

var _ record.Store = (*localStore)(nil)

// NewLocal exposes the record engine as a Store in the current process.
// leases always succeed without fencing another caller.  global TTL key
// lookups return TTLKeyNotFound because the engine has no idempotency shard.
func NewLocal(eng *engine.Engine) record.Store {
	// TODO: use a cluster.NewEmbedded() for the idempotency shard in-mem
	return &localStore{Engine: eng}
}

type localStore struct {
	*engine.Engine
}

func (a *localStore) AcquireLease(_ context.Context, _ ulid.ULID, _ record.Key128) (record.Lease, error) {
	return record.Lease{Acquired: true}, nil
}

func (a *localStore) ReleaseLease(_ context.Context, _ ulid.ULID, _ record.Key128, _ uint64) error {
	return nil
}

func (a *localStore) LookupKey(_ context.Context, _ record.GlobalKeyRef, _ *record.LocalKeyFallback) (record.TTLKeyResult, error) {
	return record.TTLKeyResult{Status: record.TTLKeyNotFound}, nil
}
