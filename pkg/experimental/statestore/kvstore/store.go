package kvstore

import "context"

// Store reads and writes values and lists in one KV shard.  requests use
// a Key to select the entry and can check its version before changing it.
type Store interface {
	Get(ctx context.Context, k Key, dst []byte) (Meta, []byte, error)
	Set(ctx context.Context, req SetReq) (Meta, error)
	Delete(ctx context.Context, req DeleteReq) error
	Extend(ctx context.Context, k Key, expiresAtMS int64) error
	Push(ctx context.Context, req PushReq) (bool, error)
	Peek(ctx context.Context, k Key, limit int, maxSeq uint64) ([]Item, error)
	Remove(ctx context.Context, req RemoveReq) error
	Clear(ctx context.Context, k Key) error
	Stat(ctx context.Context, k Key) (ListStat, error)
}
