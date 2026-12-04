package cluster

import (
	"context"
	"errors"

	"github.com/inngest/inngest/pkg/statestore/kvstore"
)

// callKV routes a KV shard RPC via Table.RouteKVKey, refreshing the routing
// table when no KV shard is mapped and returning ErrShardNotFound when the
// cluster has no KV shards configured. It also retries transient
// kvstore.ErrOverlayFull responses with backoff because overlay rejection
// happens before WAL staging and leaves no side effects.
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
			overlayFull  bool
		)
		route := func(tbl *Table) (ShardRow, bool) {
			sr, ok := tbl.RouteKVKey(k)
			routeMissing = !ok
			return sr, ok
		}
		wrappedDecodeErr := func(respBytes []byte) (error, error) {
			wErr, decErr := decodeErr(respBytes)
			overlayFull = decErr == nil && errors.Is(wErr, kvstore.ErrOverlayFull)
			return wErr, decErr
		}
		_, err := c.routeAndCallWithPolicy(ctx, route, msgID, buildPayload, forceBulk, idempotent, wrappedDecodeErr)
		if err != nil {
			if errors.Is(err, ErrWrongShard) && routeMissing {
				return ErrShardNotFound
			}
			return err
		}
		if !overlayFull || attempt == c.maxRetries {
			return nil
		}
		if sleepErr := sleepClock(ctx, c.clock, backoff); sleepErr != nil {
			return sleepErr
		}
		backoff = min(backoff*2, maxClientRetryBackoff)
	}
	return nil
}

// KVGet fetches a value and its metadata from the owning KV shard. It always
// uses the bulk transport lane because responses can be up to kvstore.MaxValueBytes.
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
		true,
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
		return nil, err
	}
	if wErr := DecodeWireError(resp.Err); wErr != nil {
		return nil, wErr
	}
	return resp.Items, nil
}

// KVListRemove removes the named item IDs from a list on the owning KV shard.
func (c *Client) KVListRemove(ctx context.Context, req kvstore.RemoveReq) error {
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
