package kvstatestore

import (
	"context"

	"github.com/inngest/inngest/pkg/statestore/kvstore"
)

// ListPeekPageFunc is a test hook implementing KVListPeekPage.
type ListPeekPageFunc func(ctx context.Context, k kvstore.Key, limit int, minSeq, maxSeq uint64) ([]kvstore.Item, bool, error)

// ListStatFunc is a test hook implementing KVListStat.
type ListStatFunc func(ctx context.Context, k kvstore.Key) (kvstore.ListStat, error)

type testPeekClient struct {
	peekPage ListPeekPageFunc
	stat     ListStatFunc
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
