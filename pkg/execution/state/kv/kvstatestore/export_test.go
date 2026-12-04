package kvstatestore

import (
	"context"

	"github.com/inngest/inngest/pkg/statestore/kvstore"
)

// ListPeekPageFunc is a test hook implementing KVListPeekPage.
type ListPeekPageFunc func(ctx context.Context, k kvstore.Key, limit int, minSeq, maxSeq uint64) ([]kvstore.Item, bool, error)

type testPeekClient struct {
	peekPage ListPeekPageFunc
}

func (c testPeekClient) KVGet(context.Context, kvstore.Key) (kvstore.Meta, []byte, error) {
	panic("unexpected KVGet call")
}

func (c testPeekClient) KVSet(context.Context, kvstore.SetReq) (kvstore.Meta, error) {
	panic("unexpected KVSet call")
}

func (c testPeekClient) KVDelete(context.Context, kvstore.DeleteReq) error {
	panic("unexpected KVDelete call")
}

func (c testPeekClient) KVExtend(context.Context, kvstore.Key, int64) error {
	panic("unexpected KVExtend call")
}

func (c testPeekClient) KVListPush(context.Context, kvstore.PushReq) (bool, error) {
	panic("unexpected KVListPush call")
}

func (c testPeekClient) KVListPeekPage(ctx context.Context, k kvstore.Key, limit int, minSeq, maxSeq uint64) ([]kvstore.Item, bool, error) {
	return c.peekPage(ctx, k, limit, minSeq, maxSeq)
}

func (c testPeekClient) KVListStat(context.Context, kvstore.Key) (kvstore.ListStat, error) {
	panic("unexpected KVListStat call")
}

func (c testPeekClient) KVListRemove(context.Context, kvstore.RemoveReq) error {
	panic("unexpected KVListRemove call")
}

func (c testPeekClient) KVListClear(context.Context, kvstore.Key) error {
	panic("unexpected KVListClear call")
}

// NewWithPeekPageForTest returns a Store whose list peek calls invoke fn.
func NewWithPeekPageForTest(fn ListPeekPageFunc) *Store {
	return &Store{client: testPeekClient{peekPage: fn}}
}
