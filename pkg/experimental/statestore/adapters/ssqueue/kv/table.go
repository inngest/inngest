package kvclient

import (
	"context"
	"crypto/sha256"
	"errors"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
)

// Table uses a local KV table for key-value operations.
type Table struct {
	tbl kvstore.Store
}

// NewTable uses a local KV table for key-value operations.
func NewTable(tbl kvstore.Store) *Table {
	return &Table{tbl: tbl}
}

// kvStoreKey maps logical queue keys to the ssq namespace.  the local table
// and cluster client use the same mapping so both can read the same entries.
func kvStoreKey(logical string) kvstore.Key {
	tenant := sha256.Sum256([]byte(logical))
	k, _ := kvstore.NewKey(tenant, kvstore.KindValue, "ssq", "v")
	return k
}

func (k *Table) Get(ctx context.Context, key string) (KVEntry, bool, error) {
	meta, val, err := k.tbl.Get(ctx, kvStoreKey(key), nil)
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

func (k *Table) Put(ctx context.Context, key string, value []byte, ttl time.Duration, expectedVersion int64) (uint64, error) {
	req := kvstore.SetReq{
		Key:   kvStoreKey(key),
		Value: value,
		TTL:   ttl,
	}
	if expectedVersion >= 0 {
		ev := uint64(expectedVersion)
		req.Expected = &ev
	}
	meta, err := k.tbl.Set(ctx, req)
	if err != nil {
		if errors.Is(err, kvstore.ErrConflict) {
			return 0, ErrKVConflict
		}
		return 0, err
	}
	return meta.Version, nil
}

func (k *Table) Delete(ctx context.Context, key string, expectedVersion int64) error {
	req := kvstore.DeleteReq{Key: kvStoreKey(key)}
	if expectedVersion >= 0 {
		ev := uint64(expectedVersion)
		req.Expected = &ev
	}
	err := k.tbl.Delete(ctx, req)
	if errors.Is(err, kvstore.ErrConflict) {
		return ErrKVConflict
	}
	return err
}

func (k *Table) Close() error { return nil }
