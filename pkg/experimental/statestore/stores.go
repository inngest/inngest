package statestore

import (
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
)

type (
	// KVStore reads and writes values and lists on one shard.  requests use
	// [kvstore.Key].
	KVStore = kvstore.Store

	// QueueStore stores and leases items on one queue shard.  use clients/queue
	// to wait for work or get an expiry when confirming or extending a lease.
	QueueStore = queue.QueueStore

	// StateStore reads and writes records such as execution state.
	StateStore = record.Store
)
