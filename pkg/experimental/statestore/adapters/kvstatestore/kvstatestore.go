// Package kvstatestore adapts a statestore cluster client to the kv.Store and
// kv.ListStore interfaces.
package kvstatestore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/inngest/inngest/pkg/execution/state/kv"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
)

type kvClient interface {
	KVGet(ctx context.Context, k kvstore.Key) (kvstore.Meta, []byte, error)
	KVSet(ctx context.Context, req kvstore.SetReq) (kvstore.Meta, error)
	KVDelete(ctx context.Context, req kvstore.DeleteReq) error
	KVExtend(ctx context.Context, k kvstore.Key, expiresAtMS int64) error
	KVListPush(ctx context.Context, req kvstore.PushReq) (bool, error)
	KVListPeekPageWithMeta(ctx context.Context, k kvstore.Key, limit int, minSeq, maxSeq uint64) ([]kvstore.Item, kvstore.Meta, bool, error)
	KVListStat(ctx context.Context, k kvstore.Key) (kvstore.ListStat, error)
	KVListRemove(ctx context.Context, req kvstore.RemoveReq) error
	KVListClear(ctx context.Context, k kvstore.Key) error
	KVRange(ctx context.Context, req kvstore.RangeReq) (kvstore.RangeResp, error)
}

// Store implements kv.Store, kv.ListStore, and kv.RangeStore on top of a
// statestore cluster client.
type Store struct {
	client kvClient
}

var (
	_ kv.Store      = (*Store)(nil)
	_ kv.ListStore  = (*Store)(nil)
	_ kv.RangeStore = (*Store)(nil)
	_ kvClient      = (*cluster.Client)(nil)
)

// New returns a Store backed by client.  This implements the generic kv.Store,
// generic kv.ListStore, and kvClient (specific to the statestore) interfaces
func New(client *cluster.Client) *Store {
	if client == nil {
		return &Store{}
	}
	return &Store{client: client}
}

// Get reads one value along with its version and expiry. A missing or expired
// key returns kv.ErrNotFound.
func (s *Store) Get(ctx context.Context, k kv.Key) (kv.Entry, error) {
	key, err := toKVKey(k, kvstore.KindValue)
	if err != nil {
		return kv.Entry{}, err
	}
	meta, val, err := s.client.KVGet(ctx, key)
	if err != nil {
		return kv.Entry{}, mapErr(err)
	}
	return kv.Entry{
		Key:       k,
		Value:     json.RawMessage(val),
		Version:   int64(meta.Version),
		ExpiresAt: timeFromMS(meta.ExpiresAtMS),
	}, nil
}

// Set writes one value and returns the entry with its new version and expiry.
func (s *Store) Set(ctx context.Context, e kv.Entry, opts ...kv.Option) (kv.Entry, error) {
	key, err := toKVKey(e.Key, kvstore.KindValue)
	if err != nil {
		return kv.Entry{}, err
	}
	o := kv.ApplyOptions(opts...)
	expected, err := expectedVersion(o.Expected)
	if err != nil {
		return kv.Entry{}, err
	}
	ttl, expiresAtMS := expiryFromOptions(o)
	meta, err := s.client.KVSet(ctx, kvstore.SetReq{
		Key:         key,
		Value:       []byte(e.Value),
		Expected:    expected,
		TTL:         ttl,
		ExpiresAtMS: expiresAtMS,
	})
	if err != nil {
		return kv.Entry{}, mapErr(err)
	}
	e.Version = int64(meta.Version)
	e.ExpiresAt = timeFromMS(meta.ExpiresAtMS)
	return e, nil
}

// Delete removes one value, optionally enforcing expected version and expiry
// preconditions.
func (s *Store) Delete(ctx context.Context, k kv.Key, opts ...kv.Option) error {
	key, err := toKVKey(k, kvstore.KindValue)
	if err != nil {
		return err
	}
	o := kv.ApplyOptions(opts...)
	expected, err := expectedVersion(o.Expected)
	if err != nil {
		return err
	}
	var expectedExpiresAtMS *int64
	if o.ExpectedExpiresAt != nil {
		var ms int64
		if !o.ExpectedExpiresAt.IsZero() {
			ms = o.ExpectedExpiresAt.UTC().UnixMilli()
		}
		expectedExpiresAtMS = &ms
	}
	return mapErr(s.client.KVDelete(ctx, kvstore.DeleteReq{
		Key:                 key,
		Expected:            expected,
		ExpectedExpiresAtMS: expectedExpiresAtMS,
	}))
}

// Extend advances the expiry of one key to expiresAt when strictly later than
// its current expiry. A missing or expired key returns kv.ErrNotFound.
func (s *Store) Extend(ctx context.Context, k kv.Key, expiresAt time.Time) error {
	key, err := toKVKey(k, kvstore.KindValue)
	if err != nil {
		return err
	}
	var expiresAtMS int64
	if !expiresAt.IsZero() {
		if ms := expiresAt.UTC().UnixMilli(); ms > 0 {
			expiresAtMS = ms
		}
	}
	return mapErr(s.client.KVExtend(ctx, key, expiresAtMS))
}

// Push appends or replaces one item in a bounded list.
func (s *Store) Push(ctx context.Context, k kv.Key, it kv.Item, opts ...kv.Option) (bool, error) {
	key, err := toKVKey(k, kvstore.KindList)
	if err != nil {
		return false, err
	}
	if err := kv.ValidateItemID(it.ID); err != nil {
		return false, err
	}
	o := kv.ApplyOptions(opts...)
	ttl, expiresAtMS := expiryFromOptions(o)
	added, err := s.client.KVListPush(ctx, kvstore.PushReq{
		Key: key,
		Item: kvstore.Item{
			ID:    it.ID,
			Value: []byte(it.Value),
		},
		Overwrite:   o.Overwrite,
		MaxItems:    o.MaxItems,
		MaxBytes:    o.MaxBytes,
		TTL:         ttl,
		ExpiresAtMS: expiresAtMS,
	})
	if err != nil {
		return false, mapErr(err)
	}
	return added, nil
}

// Peek returns the first limit items of a list in arrival order, or all items
// when limit is 0 or less.
func (s *Store) Peek(ctx context.Context, k kv.Key, limit int) ([]kv.Item, error) {
	key, err := toKVKey(k, kvstore.KindList)
	if err != nil {
		return nil, err
	}
	return s.peek(ctx, key, limit, kvstore.NoMaxSeq)
}

// PeekUpTo returns the first limit items of a list with Seq <= maxSeq in
// arrival order. When maxSeq is 0, no items are returned.
func (s *Store) PeekUpTo(ctx context.Context, k kv.Key, maxSeq uint64, limit int) ([]kv.Item, error) {
	key, err := toKVKey(k, kvstore.KindList)
	if err != nil {
		return nil, err
	}
	if maxSeq == 0 {
		return []kv.Item{}, nil
	}
	return s.peek(ctx, key, limit, maxSeq)
}

const maxPeekVersionRetries = 8

func (s *Store) peek(ctx context.Context, key kvstore.Key, limit int, origMaxSeq uint64) ([]kv.Item, error) {
	items := make([]kv.Item, 0)
	var (
		minSeq         uint64
		maxSeq         = origMaxSeq
		pinnedMax      = origMaxSeq != kvstore.NoMaxSeq
		seen           map[string]struct{}
		pageVersion    uint64
		hasPageVersion bool
		retries        int
	)
	for {
		remaining := 0
		if limit > 0 {
			remaining = limit - len(items)
			if remaining <= 0 {
				break
			}
		}
		page, meta, truncated, err := s.client.KVListPeekPageWithMeta(ctx, key, remaining, minSeq, maxSeq)
		if err != nil {
			return nil, mapErr(err)
		}
		if !hasPageVersion {
			pageVersion = meta.Version
			hasPageVersion = true
			if !pinnedMax && meta.LastSeq > 0 {
				// Pin the upper sequence bound directly from the first page's
				// snapshot metadata so unbounded Peek terminates under
				// concurrent pushes without a racy separate KVListStat call.
				maxSeq = meta.LastSeq
				pinnedMax = true
			}
		} else if meta.Version != pageVersion {
			// The list was mutated, cleared, or recreated between pages;
			// discard partial results and restart from minSeq = 0 so callers
			// only observe an atomic point-in-time snapshot.
			if retries >= maxPeekVersionRetries {
				return nil, fmt.Errorf("kvstatestore: list modified concurrently during paginated peek: %w", kv.ErrConflict)
			}
			retries++
			items = items[:0]
			minSeq = 0
			maxSeq = origMaxSeq
			pinnedMax = origMaxSeq != kvstore.NoMaxSeq
			seen = nil
			pageVersion = 0
			hasPageVersion = false
			continue
		}
		skippedDup := false
		for _, it := range page {
			if seen != nil {
				if _, dup := seen[it.ID]; dup {
					skippedDup = true
					continue
				}
				seen[it.ID] = struct{}{}
			}
			items = append(items, kv.Item{
				ID:    it.ID,
				Seq:   it.Seq,
				Value: json.RawMessage(it.Value),
			})
			if limit > 0 && len(items) >= limit {
				break
			}
		}
		if len(page) == 0 {
			break
		}
		if limit > 0 && len(items) >= limit {
			break
		}
		needMoreForLimit := skippedDup && limit > 0 && len(page) >= remaining
		if !truncated && !needMoreForLimit {
			break
		}
		lastSeq := page[len(page)-1].Seq
		if lastSeq >= maxSeq || lastSeq == math.MaxUint64 {
			break
		}
		if seen == nil {
			seen = make(map[string]struct{}, len(items))
			for _, it := range items {
				seen[it.ID] = struct{}{}
			}
		}
		minSeq = lastSeq + 1
	}
	return items, nil
}

// Stat returns metadata about a list without reading its item values.
func (s *Store) Stat(ctx context.Context, k kv.Key) (kv.ListStat, error) {
	key, err := toKVKey(k, kvstore.KindList)
	if err != nil {
		return kv.ListStat{}, err
	}
	st, err := s.client.KVListStat(ctx, key)
	if err != nil {
		return kv.ListStat{}, mapErr(err)
	}
	return kv.ListStat{
		Count:     int(st.Count),
		Bytes:     int64(st.Bytes),
		LastSeq:   st.LastSeq,
		ExpiresAt: timeFromMS(st.ExpiresAtMS),
	}, nil
}

// Remove deletes the items with the given IDs from a list.
func (s *Store) Remove(ctx context.Context, k kv.Key, ids []string, opts ...kv.Option) error {
	key, err := toKVKey(k, kvstore.KindList)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := kv.ValidateItemID(id); err != nil {
			return err
		}
	}
	if len(ids) == 0 {
		return nil
	}
	o := kv.ApplyOptions(opts...)
	ttl, expiresAtMS := expiryFromOptions(o)
	return mapErr(s.client.KVListRemove(ctx, kvstore.RemoveReq{
		Key:         key,
		IDs:         ids,
		TTL:         ttl,
		ExpiresAtMS: expiresAtMS,
	}))
}

// Clear deletes a list and all of its items.
func (s *Store) Clear(ctx context.Context, k kv.Key) error {
	key, err := toKVKey(k, kvstore.KindList)
	if err != nil {
		return err
	}
	return mapErr(s.client.KVListClear(ctx, key))
}

// Range scans keys within a single non-empty directory in lexicographical key
// order (ascending by default, or descending when req.Reverse is true).
func (s *Store) Range(ctx context.Context, req kv.RangeReq) (kv.RangeResp, error) {
	if err := req.Validate(); err != nil {
		return kv.RangeResp{}, err
	}
	resp, err := s.client.KVRange(ctx, kvstore.RangeReq{
		Tenant:    [32]byte(req.Tenant),
		Kind:      kvstore.KindValue,
		Namespace: req.Namespace,
		Directory: req.Directory,
		Prefix:    req.Prefix,
		Start:     req.Start,
		End:       req.End,
		After:     req.After,
		Limit:     req.Limit,
		KeysOnly:  req.KeysOnly,
		Reverse:   req.Reverse,
	})
	if err != nil {
		if errors.Is(err, kvstore.ErrInvalidArg) {
			return kv.RangeResp{}, kv.ErrInvalidRange
		}
		return kv.RangeResp{}, mapErr(err)
	}
	entries := make([]kv.Entry, len(resp.Entries))
	for i, e := range resp.Entries {
		var val json.RawMessage
		if e.Value != nil {
			val = json.RawMessage(e.Value)
		}
		entries[i] = kv.Entry{
			Key: kv.Key{
				Tenant:    req.Tenant,
				Namespace: e.Key.Namespace(),
				Directory: e.Key.Directory(),
				Key:       e.Key.PartName(),
			},
			Value:     val,
			Version:   int64(e.Meta.Version),
			ExpiresAt: timeFromMS(e.Meta.ExpiresAtMS),
		}
	}
	return kv.RangeResp{
		Entries:    entries,
		NextCursor: resp.NextCursor,
		HasMore:    resp.HasMore,
	}, nil
}

func toKVKey(k kv.Key, kind kvstore.Kind) (kvstore.Key, error) {
	if err := k.Validate(); err != nil {
		return kvstore.Key{}, err
	}
	key, err := kvstore.NewDirKey(
		[32]byte(k.Tenant),
		kind,
		k.Namespace,
		k.Directory,
		k.Key,
	)
	if err != nil {
		return kvstore.Key{}, mapErr(err)
	}
	return key, nil
}

func mapErr(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, kvstore.ErrNotFound):
		return kv.ErrNotFound
	case errors.Is(err, kvstore.ErrConflict):
		return kv.ErrConflict
	case errors.Is(err, kvstore.ErrFull):
		return kv.ErrFull
	case errors.Is(err, kvstore.ErrInvalidKey):
		return kv.ErrInvalidKey
	default:
		return err
	}
}

func expectedVersion(expected *int64) (*uint64, error) {
	if expected == nil {
		return nil, nil
	}
	if *expected < 0 {
		return nil, kv.ErrConflict
	}
	v := uint64(*expected)
	return &v, nil
}

func expiryFromOptions(o kv.Options) (time.Duration, int64) {
	if !o.ExpiresAt.IsZero() {
		ms := o.ExpiresAt.UTC().UnixMilli()
		if ms <= 0 {
			// Ensure non-zero absolute expiries at or before the Unix epoch
			// stay positive on the wire so they expire immediately rather than
			// falling back to TTL or failing validation.
			ms = 1
		}
		return 0, ms
	}
	if o.TTL > 0 {
		return o.TTL, 0
	}
	return 0, 0
}

func timeFromMS(ms int64) time.Time {
	if ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}
