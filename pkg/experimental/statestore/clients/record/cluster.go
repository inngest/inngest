package recordclient

import "github.com/inngest/inngest/pkg/experimental/statestore/cluster"

// NewCluster creates a client with a transport and either a coordinator or
// seed addresses.  the caller owns the transport and coordinator.
func NewCluster(cfg cluster.ClientConfig) (*cluster.Client, error) {
	return cluster.NewClient(cfg)
}
