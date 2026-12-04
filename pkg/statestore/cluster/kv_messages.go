package cluster

import (
	"time"

	"github.com/inngest/inngest/pkg/statestore/kvstore"
)

// MaxKVListPeekResponseBytes is the maximum encoded wire payload size for a
// single KVListPeekResp (32 MiB), kept strictly below tcp.MaxBulkFrameBytes
// (40 MiB) so oversized list peeks return a kvstore.ErrTooLarge wire error
// instead of triggering a fatal transport frame-too-large error.
const MaxKVListPeekResponseBytes = 32 << 20

// Wire message payloads for the KV shard client RPCs (MsgKVGet, MsgKVSet,
// MsgKVDelete, MsgKVExtend, MsgKVListPush, MsgKVListPeek, MsgKVListRemove,
// MsgKVListClear, MsgKVListStat).
//
// Binary codecs live in kv_codec.go with the exact function signatures:
//   EncodeKV<Op>Req(KV<Op>Req) ([]byte, error)
//   DecodeKV<Op>Req([]byte) (KV<Op>Req, error)
//   EncodeKV<Op>Resp(KV<Op>Resp) ([]byte, error)
//   DecodeKV<Op>Resp([]byte) (KV<Op>Resp, error)

type KVGetReq struct {
	Header ClientHeader
	Key    kvstore.Key
}

type KVGetResp struct {
	Err   WireError
	Meta  kvstore.Meta
	Value []byte
}

type KVSetReq struct {
	Header      ClientHeader
	Key         kvstore.Key
	Value       []byte
	Expected    *uint64
	TTL         time.Duration
	ExpiresAtMS int64
}

type KVSetResp struct {
	Err  WireError
	Meta kvstore.Meta
}

type KVDeleteReq struct {
	Header              ClientHeader
	Key                 kvstore.Key
	Expected            *uint64
	ExpectedExpiresAtMS *int64
}

type KVDeleteResp struct {
	Err WireError
}

type KVExtendReq struct {
	Header      ClientHeader
	Key         kvstore.Key
	ExpiresAtMS int64
}

type KVExtendResp struct {
	Err WireError
}

type KVListPushReq struct {
	Header      ClientHeader
	Key         kvstore.Key
	Item        kvstore.Item
	Overwrite   bool
	MaxItems    int
	MaxBytes    int64
	TTL         time.Duration
	ExpiresAtMS int64
}

type KVListPushResp struct {
	Err    WireError
	Pushed bool
}

// KVListPeekReq reads up to Limit items whose arrival sequence is <= MaxSeq.
// MaxSeq == 0 returns no items; kvstore.NoMaxSeq (math.MaxUint64) is unbounded.
type KVListPeekReq struct {
	Header ClientHeader
	Key    kvstore.Key
	Limit  int
	MaxSeq uint64
}

type KVListPeekResp struct {
	Err   WireError
	Items []kvstore.Item
}

type KVListRemoveReq struct {
	Header      ClientHeader
	Key         kvstore.Key
	IDs         []string
	TTL         time.Duration
	ExpiresAtMS int64
}

type KVListRemoveResp struct {
	Err WireError
}

type KVListClearReq struct {
	Header ClientHeader
	Key    kvstore.Key
}

type KVListClearResp struct {
	Err WireError
}

type KVListStatReq struct {
	Header ClientHeader
	Key    kvstore.Key
}

type KVListStatResp struct {
	Err  WireError
	Stat kvstore.ListStat
}
