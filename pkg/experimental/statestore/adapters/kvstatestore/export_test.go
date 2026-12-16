package kvstatestore

import (
	"context"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
)

// ListPeekPageFunc is a test hook implementing KVListPeekPage.
type ListPeekPageFunc func(ctx context.Context, k kvstore.Key, limit int, minSeq, maxSeq uint64) ([]kvstore.Item, bool, error)

// ListPeekPageWithMetaFunc is a test hook implementing KVListPeekPageWithMeta.
type ListPeekPageWithMetaFunc func(ctx context.Context, k kvstore.Key, limit int, minSeq, maxSeq uint64) ([]kvstore.Item, kvstore.Meta, bool, error)

// ListStatFunc is a test hook implementing KVListStat.
type ListStatFunc func(ctx context.Context, k kvstore.Key) (kvstore.ListStat, error)

type testPeekClient struct {
	peekPage     ListPeekPageFunc
	peekPageMeta ListPeekPageWithMetaFunc
	stat         ListStatFunc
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

func (c testPeekClient) KVListPeekPageWithMeta(ctx context.Context, k kvstore.Key, limit int, minSeq, maxSeq uint64) ([]kvstore.Item, kvstore.Meta, bool, error) {
	if c.peekPageMeta != nil {
		return c.peekPageMeta(ctx, k, limit, minSeq, maxSeq)
	}
	items, truncated, err := c.peekPage(ctx, k, limit, minSeq, maxSeq)
	return items, kvstore.Meta{Version: 1}, truncated, err
}

func (c testPeekClient) KVListStat(ctx context.Context, k kvstore.Key) (kvstore.ListStat, error) {
	if c.stat == nil {
		panic("unexpected KVListStat call")
	}
	return c.stat(ctx, k)
}

func (c testPeekClient) KVListRemove(context.Context, kvstore.RemoveReq) error {
	panic("unexpected KVListRemove call")
}

func (c testPeekClient) KVListClear(context.Context, kvstore.Key) error {
	panic("unexpected KVListClear call")
}

func (c testPeekClient) KVRange(context.Context, kvstore.RangeReq) (kvstore.RangeResp, error) {
	panic("unexpected KVRange call")
}

// NewWithPeekPageForTest returns a Store whose list peek calls invoke fn.
func NewWithPeekPageForTest(fn ListPeekPageFunc) *Store {
	return &Store{client: testPeekClient{peekPage: fn}}
}

// NewWithPeekMetaForTest returns a Store whose list peek calls invoke peekFn
// (and panics if KVListStat is ever called).
func NewWithPeekMetaForTest(peekFn ListPeekPageWithMetaFunc) *Store {
	return &Store{client: testPeekClient{peekPageMeta: peekFn}}
}
