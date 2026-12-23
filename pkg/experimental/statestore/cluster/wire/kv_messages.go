package wire

import (
	"errors"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
)

var (
	// ErrKVBulkReadLimit is returned when a KV shard's per-shard concurrent bulk
	// read semaphore is saturated. Excess reads are shed without blocking so one
	// stalled shard cannot exhaust node-wide bulk transport slots; callers and
	// clients may safely retry with backoff.
	ErrKVBulkReadLimit = errors.New("cluster: kv concurrent bulk read limit exceeded")

	// ErrNotFenced is returned when a truncate operation is called on a shard
	// whose primary writes are not fenced.
	ErrNotFenced = errors.New("cluster: kv shard must be fenced before truncate")
)

const (
	// MaxKVListPeekResponseBytes is the maximum encoded wire payload size for a
	// single KVListPeekResp (32 MiB), kept strictly below tcp.MaxBulkFrameBytes
	// (40 MiB) so oversized list peeks return a kvstore.ErrTooLarge wire error
	// instead of triggering a fatal transport frame-too-large error.
	MaxKVListPeekResponseBytes = 32 << 20

	// KVListPeekItemWireOverhead is the fixed per-item wire overhead in bytes
	// for EncodeKVListPeekResp: IDLen(4) + Seq(8) + ValueLen(4).
	KVListPeekItemWireOverhead = 16

	// KVListPeekRespHeaderBytes is the fixed wire header size in bytes for a
	// non-error KVListPeekResp: WireErrNone(2) + Truncated(1) + Version(8) + LastSeq(8) + ItemCount(4).
	KVListPeekRespHeaderBytes = 2 + 1 + 8 + 8 + 4
)

// Wire message payloads for the KV shard client RPCs (MsgKVGet, MsgKVSet,
// MsgKVDelete, MsgKVExtend, MsgKVListPush, MsgKVListPeek, MsgKVListRemove,
// MsgKVListClear, MsgKVListStat, MsgKVRange).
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

// KVListPeekReq reads up to Limit items whose arrival sequence is in
// [MinSeq, MaxSeq]. MaxSeq == 0 or MinSeq > MaxSeq returns no items;
// kvstore.NoMaxSeq (math.MaxUint64) is unbounded.
type KVListPeekReq struct {
	Header ClientHeader
	Key    kvstore.Key
	Limit  int
	MinSeq uint64
	MaxSeq uint64
}

type KVListPeekResp struct {
	Err       WireError
	Items     []kvstore.Item
	Version   uint64
	LastSeq   uint64
	Truncated bool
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

// KVRangeReq scans keys in a single non-empty directory in lexicographical
// Name order (ascending by default, or descending when Reverse is true).
type KVRangeReq struct {
	Header    ClientHeader
	Tenant    [32]byte
	Kind      kvstore.Kind
	Namespace string
	Directory string
	Prefix    string
	Start     string
	End       string
	After     string
	Limit     uint32
	MaxBytes  uint32
	KeysOnly  bool
	Reverse   bool
}

// KVRangeResp returns one page of directory range entries.
type KVRangeResp struct {
	Err        WireError
	Entries    []kvstore.Entry
	NextCursor string
	HasMore    bool
}
