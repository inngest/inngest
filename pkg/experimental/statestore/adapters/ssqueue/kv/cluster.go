package kvclient

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/storeerr"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
)

// ClusterClient stores the queue's string keys in the cluster's KV shards.
type ClusterClient struct {
	c *cluster.Client
}

// NewCluster wraps the shared cluster client for KV callers.  it uses the same
// key encoding as NewTable so both clients find the same keys.
func NewCluster(c *cluster.Client) *ClusterClient {
	return &ClusterClient{c: c}
}

func (k *ClusterClient) Get(ctx context.Context, key string) (KVEntry, bool, error) {
	if k.c == nil {
		return KVEntry{}, false, fmt.Errorf("%w", storeerr.ErrNilClusterClient)
	}
	meta, val, err := k.c.KVGet(ctx, kvStoreKey(key))
	if err != nil {
		if errors.Is(err, kvstore.ErrNotFound) {
			return KVEntry{}, false, nil
		}
		return KVEntry{}, false, err
	}
	return KVEntry{
		Value:       val,
		Version:     meta.Version,
		ExpiresAtMS: meta.ExpiresAtMS,
	}, true, nil
}

func (k *ClusterClient) Put(ctx context.Context, key string, value []byte, ttl time.Duration, expectedVersion int64) (uint64, error) {
	if k.c == nil {
		return 0, fmt.Errorf("%w", storeerr.ErrNilClusterClient)
	}
	req := kvstore.SetReq{
		Key:   kvStoreKey(key),
		Value: value,
		TTL:   ttl,
	}
	if expectedVersion >= 0 {
		ev := uint64(expectedVersion)
		req.Expected = &ev
	}
	meta, err := k.c.KVSet(ctx, req)
	if err != nil {
		if errors.Is(err, kvstore.ErrConflict) {
			return 0, ErrKVConflict
		}
		return 0, err
	}
	return meta.Version, nil
}

func (k *ClusterClient) Delete(ctx context.Context, key string, expectedVersion int64) error {
	if k.c == nil {
		return fmt.Errorf("%w", storeerr.ErrNilClusterClient)
	}
	req := kvstore.DeleteReq{Key: kvStoreKey(key)}
	if expectedVersion >= 0 {
		ev := uint64(expectedVersion)
		req.Expected = &ev
	}
	err := k.c.KVDelete(ctx, req)
	if errors.Is(err, kvstore.ErrConflict) {
		return ErrKVConflict
	}
	return err
}

// Close leaves the shared cluster client open for its owner to close.
func (k *ClusterClient) Close() error { return nil }
