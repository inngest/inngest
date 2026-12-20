package cluster

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

func jitteredKVRetryBackoff(clk sys.Clock, backoff time.Duration) time.Duration {
	if backoff <= 1 {
		return backoff
	}
	// Preserve deterministic backoff under SimClock/custom clocks while adding
	// equal jitter [backoff/2, backoff) under RealClock so transient
	// ErrOverlayFull / ErrKVBulkReadLimit bursts desynchronize instead of
	// creating simultaneous retries.
	if _, isReal := clk.(*sys.RealClock); !isReal {
		return backoff
	}
	half := backoff / 2
	if half <= 0 {
		return backoff
	}
	return half + time.Duration(rand.Int64N(int64(half)))
}

// callKV routes a KV shard RPC via Table.RouteKVKey, refreshing the routing
// table when no KV shard is mapped and returning ErrShardNotFound when the
// cluster has no KV shards configured. It also retries transient
// kvstore.ErrOverlayFull and ErrKVBulkReadLimit responses with backoff because
// both rejections happen before WAL staging or read execution and leave no side
// effects.
func (c *Client) callKV(
	ctx context.Context,
	k kvstore.Key,
	msgID uint8,
	buildPayload func(dst []byte, hdr ClientHeader) ([]byte, error),
	forceBulk bool,
	idempotent bool,
	decodeErr func(respBytes []byte) (wireErr error, decodeFailure error),
) error {
	if err := validateKVKeyBounds(k); err != nil {
		return err
	}
	backoff := c.retryBackoff
	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		var (
			routeMissing bool
			retryReason  string
			routedPartID partition.PartitionID
			routedEpoch  partition.OwnershipEpoch
		)
		route := func(tbl *Table) (ShardRow, bool) {
			if part, sr, ok := tbl.RouteKVKeyPartition(k); ok {
				routeMissing = false
				routedPartID = part.PartitionID
				routedEpoch = part.OwnershipEpoch
				return sr, true
			}
			sr, ok := tbl.RouteKVKey(k)
			routeMissing = !ok
			if ok {
				routedPartID = defaultKVPartitionIDForGroup(sr.ShardID)
				routedEpoch = 1
			} else {
				routedPartID = 0
				routedEpoch = 0
			}
			return sr, ok
		}
		wrappedBuild := func(dst []byte, hdr ClientHeader) ([]byte, error) {
			hdr.PartitionID = routedPartID
			hdr.OwnershipEpoch = routedEpoch
			return buildPayload(dst, hdr)
		}
		wrappedDecodeErr := func(respBytes []byte) (error, error) {
			wErr, decErr := decodeErr(respBytes)
			if decErr == nil {
				switch {
				case errors.Is(wErr, kvstore.ErrOverlayFull):
					retryReason = "overlay_full"
				case errors.Is(wErr, ErrKVBulkReadLimit):
					retryReason = "kv_bulk_read_limit"
				default:
					retryReason = ""
				}
			} else {
				retryReason = ""
			}
			return wErr, decErr
		}
		_, err := c.routeAndCallWithPolicy(ctx, route, msgID, wrappedBuild, forceBulk, idempotent, wrappedDecodeErr)
		if err != nil {
			if errors.Is(err, ErrWrongShard) && routeMissing {
				return ErrShardNotFound
			}
			return err
		}
		if retryReason == "" || attempt == c.maxRetries {
			return nil
		}
		recordClientRetry(ctx, msgID, retryReason)
		if sleepErr := sleepClock(ctx, c.clock, jitteredKVRetryBackoff(c.clock, backoff)); sleepErr != nil {
			return sleepErr
		}
		backoff = min(backoff*2, maxClientRetryBackoff)
	}
	return nil
}

// KVGet fetches a value and its metadata from the owning KV shard. It starts
// on the control transport lane for low latency on small values and
// automatically retries on the bulk lane if the response exceeds
// MaxSmallFrameBytes.
func (c *Client) KVGet(ctx context.Context, k kvstore.Key) (kvstore.Meta, []byte, error) {
	var resp KVGetResp
	err := c.callKV(
		ctx,
		k,
		MsgKVGet,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendKVGetReq(dst, KVGetReq{
				Header: hdr,
				Key:    k,
			})
		},
		false,
		true,
		func(b []byte) (error, error) {
			var decErr error
			resp, decErr = DecodeKVGetResp(b)
			if decErr != nil {
				return nil, decErr
			}
			return DecodeWireError(resp.Err), nil
		},
	)
	if err != nil {
		return kvstore.Meta{}, nil, err
	}
	if wErr := DecodeWireError(resp.Err); wErr != nil {
		return kvstore.Meta{}, nil, wErr
	}
	return resp.Meta, resp.Value, nil
}

// KVSet writes a value on the owning KV shard and returns its committed
// metadata. Values exceeding kvstore.MaxValueBytes are rejected locally with
// kvstore.ErrTooLarge before encoding or sending. Encoded requests larger than
// MaxSmallFrameBytes automatically travel over CallBulk.
func (c *Client) KVSet(ctx context.Context, req kvstore.SetReq) (kvstore.Meta, error) {
	if err := validateKVKeyBounds(req.Key); err != nil {
		return kvstore.Meta{}, err
	}
	if len(req.Value) > kvstore.MaxValueBytes {
		return kvstore.Meta{}, kvstore.ErrTooLarge
	}
	var resp KVSetResp
	err := c.callKV(
		ctx,
		req.Key,
		MsgKVSet,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendKVSetReq(dst, KVSetReq{
				Header:      hdr,
				Key:         req.Key,
				Value:       req.Value,
				Expected:    req.Expected,
				TTL:         req.TTL,
				ExpiresAtMS: req.ExpiresAtMS,
			})
		},
		false,
		false,
		func(b []byte) (error, error) {
			var decErr error
			resp, decErr = DecodeKVSetResp(b)
			if decErr != nil {
				return nil, decErr
			}
			return DecodeWireError(resp.Err), nil
		},
	)
	if err != nil {
		return kvstore.Meta{}, err
	}
	if wErr := DecodeWireError(resp.Err); wErr != nil {
		return kvstore.Meta{}, wErr
	}
	return resp.Meta, nil
}

// KVDelete deletes a value on the owning KV shard, optionally checking
// expected version and expiry preconditions.
func (c *Client) KVDelete(ctx context.Context, req kvstore.DeleteReq) error {
	var resp KVDeleteResp
	err := c.callKV(
		ctx,
		req.Key,
		MsgKVDelete,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendKVDeleteReq(dst, KVDeleteReq{
				Header:              hdr,
				Key:                 req.Key,
				Expected:            req.Expected,
				ExpectedExpiresAtMS: req.ExpectedExpiresAtMS,
			})
		},
		false,
		false,
		func(b []byte) (error, error) {
			var decErr error
			resp, decErr = DecodeKVDeleteResp(b)
			if decErr != nil {
				return nil, decErr
			}
			return DecodeWireError(resp.Err), nil
		},
	)
	if err != nil {
		return err
	}
	return DecodeWireError(resp.Err)
}

// KVExtend advances the expiry of a value on the owning KV shard to expiresAtMS
// when later than its current expiry.
func (c *Client) KVExtend(ctx context.Context, k kvstore.Key, expiresAtMS int64) error {
	var resp KVExtendResp
	err := c.callKV(
		ctx,
		k,
		MsgKVExtend,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendKVExtendReq(dst, KVExtendReq{
				Header:      hdr,
				Key:         k,
				ExpiresAtMS: expiresAtMS,
			})
		},
		false,
		false,
		func(b []byte) (error, error) {
			var decErr error
			resp, decErr = DecodeKVExtendResp(b)
			if decErr != nil {
				return nil, decErr
			}
			return DecodeWireError(resp.Err), nil
		},
	)
	if err != nil {
		return err
	}
	return DecodeWireError(resp.Err)
}

// KVListPush appends or overwrites a list item on the owning KV shard. Item
// values exceeding kvstore.MaxValueBytes are rejected locally with
// kvstore.ErrTooLarge before encoding or sending. Encoded requests larger than
// MaxSmallFrameBytes automatically travel over CallBulk.
func (c *Client) KVListPush(ctx context.Context, req kvstore.PushReq) (bool, error) {
	if err := validateKVKeyBounds(req.Key); err != nil {
		return false, err
	}
	if len(req.Item.Value) > kvstore.MaxValueBytes {
		return false, kvstore.ErrTooLarge
	}
	var resp KVListPushResp
	err := c.callKV(
		ctx,
		req.Key,
		MsgKVListPush,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendKVListPushReq(dst, KVListPushReq{
				Header:      hdr,
				Key:         req.Key,
				Item:        req.Item,
				Overwrite:   req.Overwrite,
				MaxItems:    req.MaxItems,
				MaxBytes:    req.MaxBytes,
				TTL:         req.TTL,
				ExpiresAtMS: req.ExpiresAtMS,
			})
		},
		false,
		false,
		func(b []byte) (error, error) {
			var decErr error
			resp, decErr = DecodeKVListPushResp(b)
			if decErr != nil {
				return nil, decErr
			}
			return DecodeWireError(resp.Err), nil
		},
	)
	if err != nil {
		return false, err
	}
	if wErr := DecodeWireError(resp.Err); wErr != nil {
		return false, wErr
	}
	return resp.Pushed, nil
}

// KVListPeek reads up to limit list items with Seq <= maxSeq from the owning
// KV shard. It always uses the bulk transport lane because responses can
// exceed MaxSmallFrameBytes.
func (c *Client) KVListPeek(ctx context.Context, k kvstore.Key, limit int, maxSeq uint64) ([]kvstore.Item, error) {
	items, _, err := c.KVListPeekPage(ctx, k, limit, 0, maxSeq)
	return items, err
}

// KVListPeekPage reads up to limit list items with minSeq <= Seq <= maxSeq
// from the owning KV shard. When the server truncates the response to stay
// within MaxKVListPeekResponseBytes, truncated is true and callers can resume
// from items[len(items)-1].Seq + 1. It always uses the bulk transport lane
// because responses can exceed MaxSmallFrameBytes.
func (c *Client) KVListPeekPage(ctx context.Context, k kvstore.Key, limit int, minSeq, maxSeq uint64) ([]kvstore.Item, bool, error) {
	items, _, truncated, err := c.KVListPeekPageWithVersion(ctx, k, limit, minSeq, maxSeq)
	return items, truncated, err
}

// KVListPeekPageWithVersion behaves like KVListPeekPage and also returns the
// list metadata version observed at the snapshot for this page. Paginating
// callers can compare versions across pages to detect concurrent mutations,
// clears, or recreations.
func (c *Client) KVListPeekPageWithVersion(ctx context.Context, k kvstore.Key, limit int, minSeq, maxSeq uint64) ([]kvstore.Item, uint64, bool, error) {
	items, meta, truncated, err := c.KVListPeekPageWithMeta(ctx, k, limit, minSeq, maxSeq)
	return items, meta.Version, truncated, err
}

// KVListPeekPageWithMeta behaves like KVListPeekPage and also returns the
// list metadata (Version and LastSeq) observed from the exact same point-in-time
// snapshot as the returned page. Paginating callers can pin maxSeq from
// meta.LastSeq on page 1 without a separate KVListStat round-trip and compare
// meta.Version across pages to preserve linearizability across concurrent clears.
func (c *Client) KVListPeekPageWithMeta(ctx context.Context, k kvstore.Key, limit int, minSeq, maxSeq uint64) ([]kvstore.Item, kvstore.Meta, bool, error) {
	var resp KVListPeekResp
	err := c.callKV(
		ctx,
		k,
		MsgKVListPeek,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendKVListPeekReq(dst, KVListPeekReq{
				Header: hdr,
				Key:    k,
				Limit:  limit,
				MinSeq: minSeq,
				MaxSeq: maxSeq,
			})
		},
		true,
		true,
		func(b []byte) (error, error) {
			var decErr error
			resp, decErr = DecodeKVListPeekResp(b)
			if decErr != nil {
				return nil, decErr
			}
			return DecodeWireError(resp.Err), nil
		},
	)
	if err != nil {
		return nil, kvstore.Meta{}, false, err
	}
	if wErr := DecodeWireError(resp.Err); wErr != nil {
		return nil, kvstore.Meta{}, false, wErr
	}
	return resp.Items, kvstore.Meta{Version: resp.Version, LastSeq: resp.LastSeq}, resp.Truncated, nil
}

// KVListRemove removes the named item IDs from a list on the owning KV shard.
// Requests with more than kvstore.MaxRemoveIDs IDs are rejected locally before
// encoding or sending.
func (c *Client) KVListRemove(ctx context.Context, req kvstore.RemoveReq) error {
	if err := validateKVKeyBounds(req.Key); err != nil {
		return err
	}
	if len(req.IDs) > kvstore.MaxRemoveIDs {
		return fmt.Errorf("cluster: kv list remove id count %d exceeds maximum %d: %w", len(req.IDs), kvstore.MaxRemoveIDs, statestore.ErrInvalidArg)
	}
	var resp KVListRemoveResp
	err := c.callKV(
		ctx,
		req.Key,
		MsgKVListRemove,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendKVListRemoveReq(dst, KVListRemoveReq{
				Header:      hdr,
				Key:         req.Key,
				IDs:         req.IDs,
				TTL:         req.TTL,
				ExpiresAtMS: req.ExpiresAtMS,
			})
		},
		false,
		false,
		func(b []byte) (error, error) {
			var decErr error
			resp, decErr = DecodeKVListRemoveResp(b)
			if decErr != nil {
				return nil, decErr
			}
			return DecodeWireError(resp.Err), nil
		},
	)
	if err != nil {
		return err
	}
	return DecodeWireError(resp.Err)
}

// KVListClear deletes all items of a list on the owning KV shard.
func (c *Client) KVListClear(ctx context.Context, k kvstore.Key) error {
	var resp KVListClearResp
	err := c.callKV(
		ctx,
		k,
		MsgKVListClear,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendKVListClearReq(dst, KVListClearReq{
				Header: hdr,
				Key:    k,
			})
		},
		false,
		false,
		func(b []byte) (error, error) {
			var decErr error
			resp, decErr = DecodeKVListClearResp(b)
			if decErr != nil {
				return nil, decErr
			}
			return DecodeWireError(resp.Err), nil
		},
	)
	if err != nil {
		return err
	}
	return DecodeWireError(resp.Err)
}

// KVListStat fetches the item count, total byte size, last sequence, and expiry
// of a list from the owning KV shard.
func (c *Client) KVListStat(ctx context.Context, k kvstore.Key) (kvstore.ListStat, error) {
	var resp KVListStatResp
	err := c.callKV(
		ctx,
		k,
		MsgKVListStat,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendKVListStatReq(dst, KVListStatReq{
				Header: hdr,
				Key:    k,
			})
		},
		false,
		true,
		func(b []byte) (error, error) {
			var decErr error
			resp, decErr = DecodeKVListStatResp(b)
			if decErr != nil {
				return nil, decErr
			}
			return DecodeWireError(resp.Err), nil
		},
	)
	if err != nil {
		return kvstore.ListStat{}, err
	}
	if wErr := DecodeWireError(resp.Err); wErr != nil {
		return kvstore.ListStat{}, wErr
	}
	return resp.Stat, nil
}

// KVRange scans keys within a single non-empty directory on the owning KV
// shard in lexicographical Name order (ascending by default, or descending when
// req.Reverse is true). It starts on the control transport lane for low latency
// on small pages and automatically retries on the bulk lane if the response
// exceeds MaxSmallFrameBytes.
func (c *Client) KVRange(ctx context.Context, req kvstore.RangeReq) (kvstore.RangeResp, error) {
	if req.Kind != kvstore.KindValue {
		return kvstore.RangeResp{}, kvstore.ErrInvalidKey
	}
	routeKey, err := kvstore.DirRouteKey(req.Tenant, req.Kind, req.Namespace, req.Directory)
	if err != nil {
		return kvstore.RangeResp{}, err
	}
	if req.Limit < 0 || req.MaxBytes < 0 ||
		!kvstore.ValidRangeBound(req.Prefix) ||
		!kvstore.ValidRangeBound(req.Start) ||
		!kvstore.ValidRangeBound(req.End) ||
		!kvstore.ValidRangeBound(req.After) {
		return kvstore.RangeResp{}, kvstore.ErrInvalidArg
	}
	limit := uint32(min(req.Limit, kvstore.MaxRangeLimit))
	maxBytes := uint32(min(req.MaxBytes, kvstore.MaxRangeWireBytes))

	var resp KVRangeResp
	err = c.callKV(
		ctx,
		routeKey,
		MsgKVRange,
		func(dst []byte, hdr ClientHeader) ([]byte, error) {
			return appendKVRangeReq(dst, KVRangeReq{
				Header:    hdr,
				Tenant:    req.Tenant,
				Kind:      req.Kind,
				Namespace: req.Namespace,
				Directory: req.Directory,
				Prefix:    req.Prefix,
				Start:     req.Start,
				End:       req.End,
				After:     req.After,
				Limit:     limit,
				MaxBytes:  maxBytes,
				KeysOnly:  req.KeysOnly,
				Reverse:   req.Reverse,
			})
		},
		false,
		true,
		func(b []byte) (error, error) {
			var decErr error
			resp, decErr = DecodeKVRangeResp(b)
			if decErr != nil {
				return nil, decErr
			}
			return DecodeWireError(resp.Err), nil
		},
	)
	if err != nil {
		return kvstore.RangeResp{}, err
	}
	if wErr := DecodeWireError(resp.Err); wErr != nil {
		return kvstore.RangeResp{}, wErr
	}
	return kvstore.RangeResp{
		Entries:    resp.Entries,
		NextCursor: resp.NextCursor,
		HasMore:    resp.HasMore,
	}, nil
}
