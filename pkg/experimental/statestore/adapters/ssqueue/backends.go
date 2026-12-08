package ssqueue

import (
	kvclient "github.com/inngest/inngest/pkg/experimental/statestore/adapters/ssqueue/kv"
	queueclient "github.com/inngest/inngest/pkg/experimental/statestore/clients/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

var (
	_ QueueClient        = (*queueclient.ClusterClient)(nil)
	_ ClusterQueueClient = (*queueclient.ClusterClient)(nil)
	_ KVBackend          = (*kvclient.ClusterClient)(nil)
	_ KVBackend          = (*kvclient.Table)(nil)
	_ KVBackend          = (*MemKV)(nil)
)

// NewClusterQueueClient routes queue operations through the shared cluster
// client.  the caller owns the cluster client and closes it.
func NewClusterQueueClient(c *cluster.Client) QueueClient {
	return queueclient.NewCluster(c)
}

// NewClusterKVBackend routes KV operations through the shared cluster client.
// the caller owns the cluster client and closes it.
func NewClusterKVBackend(c *cluster.Client) KVBackend {
	return kvclient.NewCluster(c)
}

// NewKVStoreBackend uses a local KV table for the queue's KV operations.
func NewKVStoreBackend(tbl kvstore.Store) KVBackend {
	return kvclient.NewTable(tbl)
}

// MemKV stores key-value pairs in memory.
type MemKV = kvclient.MemKV

// NewMemKV creates an empty key-value store in memory.
func NewMemKV(clk sys.Clock) *MemKV {
	return kvclient.NewMemKV(clk)
}

// OpenFileMemKV loads the saved keys from kv.json when given a directory.
// Close saves the live keys to the same file.
func OpenFileMemKV(dir string, clk sys.Clock) (*MemKV, error) {
	return kvclient.OpenFileMemKV(dir, clk)
}
