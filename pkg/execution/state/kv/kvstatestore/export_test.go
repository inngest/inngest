package kvstatestore

import (
	"context"

	"github.com/inngest/inngest/pkg/statestore/kvstore"
)

// ListPeekPageFunc is a test hook implementing KVListPeekPage.
type ListPeekPageFunc func(ctx context.Context, k kvstore.Key, limit int, minSeq, maxSeq uint64) ([]kvstore.Item, bool, error)

// ListPeekPageWithVersionFunc is a test hook implementing KVListPeekPageWithVersion.
type ListPeekPageWithVersionFunc func(ctx context.Context, k kvstore.Key, limit int, minSeq, maxSeq uint64) ([]kvstore.Item, uint64, bool, error)

// ListStatFunc is a test hook implementing KVListStat.
type ListStatFunc func(ctx context.Context, k kvstore.Key) (kvstore.ListStat, error)

type testPeekClient struct {
	peekPage        ListPeekPageFunc
	peekPageVersion ListPeekPageWithVersionFunc
	stat            ListStatFunc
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

func (c testPeekClient) KVListPeekPageWithVersion(ctx context.Context, k kvstore.Key, limit int, minSeq, maxSeq uint64) ([]kvstore.Item, uint64, bool, error) {
	if c.peekPageVersion != nil {
		return c.peekPageVersion(ctx, k, limit, minSeq, maxSeq)
	}
	items, truncated, err := c.peekPage(ctx, k, limit, minSeq, maxSeq)
	return items, 1, truncated, err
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

// NewWithPeekPageForTest returns a Store whose list peek calls invoke fn.
func NewWithPeekPageForTest(fn ListPeekPageFunc) *Store {
	return &Store{client: testPeekClient{peekPage: fn}}
}

// NewWithPeekAndStatForTest returns a Store whose list peek and stat calls
// invoke peekFn and statFn.
func NewWithPeekAndStatForTest(peekFn ListPeekPageFunc, statFn ListStatFunc) *Store {
	return &Store{client: testPeekClient{peekPage: peekFn, stat: statFn}}
}

// NewWithPeekVersionAndStatForTest returns a Store whose versioned list peek
// and stat calls invoke peekFn and statFn.
func NewWithPeekVersionAndStatForTest(peekFn ListPeekPageWithVersionFunc, statFn ListStatFunc) *Store {
	return &Store{client: testPeekClient{peekPageVersion: peekFn, stat: statFn}}
}
