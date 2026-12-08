package engine

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
)

// kvAPI is the operation set that the conformance suite and the oracle
// use.  the Table and the reference model both have it.
type kvAPI interface {
	Get(ctx context.Context, k kvstore.Key, dst []byte) (kvstore.Meta, []byte, error)
	Set(ctx context.Context, req kvstore.SetReq) (kvstore.Meta, error)
	Delete(ctx context.Context, req kvstore.DeleteReq) error
	Extend(ctx context.Context, k kvstore.Key, expiresAtMS int64) error
	Push(ctx context.Context, req kvstore.PushReq) (bool, error)
	Peek(ctx context.Context, k kvstore.Key, limit int, maxSeq uint64) ([]kvstore.Item, error)
	Remove(ctx context.Context, req kvstore.RemoveReq) error
	Clear(ctx context.Context, k kvstore.Key) error
	Stat(ctx context.Context, k kvstore.Key) (kvstore.ListStat, error)
}

var (
	_ kvAPI = (*Table)(nil)
	_ kvAPI = (*modelStore)(nil)
)

type modelValue struct {
	val     []byte
	version uint64
	exp     int64
}

type modelList struct {
	items   []kvstore.Item
	lastSeq uint64
	exp     int64
}

// model is the reference for the contract in types.go.  it is two Go maps.
// every operation gets the time as an argument.  it has no log, no engine
// and no overlay.  writes counts the operations that changed the state.
type model struct {
	vals    map[kvstore.Key]*modelValue
	lists   map[kvstore.Key]*modelList
	writes  int
	lastLSN uint64
}

func newModel() *model {
	return &model{
		vals:  make(map[kvstore.Key]*modelValue),
		lists: make(map[kvstore.Key]*modelList),
	}
}

func (m *model) clone() *model {
	c := newModel()
	c.writes = m.writes
	c.lastLSN = m.lastLSN
	for k, v := range m.vals {
		c.vals[k] = &modelValue{
			val:     bytes.Clone(v.val),
			version: v.version,
			exp:     v.exp,
		}
	}
	for k, l := range m.lists {
		items := make([]kvstore.Item, len(l.items))
		for i, it := range l.items {
			items[i] = kvstore.Item{
				ID:    it.ID,
				Seq:   it.Seq,
				Value: bytes.Clone(it.Value),
			}
		}
		c.lists[k] = &modelList{
			items:   items,
			lastSeq: l.lastSeq,
			exp:     l.exp,
		}
	}
	return c
}

func modelExpiry(now int64, ttl time.Duration) int64 {
	return expiryAt(now, ttlMilliseconds(ttl))
}

// value returns the entry of k, or nil when it is missing or expired.  an
// expired entry is removed, so the rest of the model never sees one.
func (m *model) value(now int64, k kvstore.Key) *modelValue {
	v := m.vals[k]
	if v != nil && v.exp != 0 && now >= v.exp {
		delete(m.vals, k)
		return nil
	}
	return v
}

func (m *model) list(now int64, k kvstore.Key) *modelList {
	l := m.lists[k]
	if l != nil && l.exp != 0 && now >= l.exp {
		delete(m.lists, k)
		return nil
	}
	return l
}

func (m *model) get(now int64, k kvstore.Key, dst []byte) (kvstore.Meta, []byte, error) {
	if !validKey(&k, kvstore.KindValue) {
		return kvstore.Meta{}, dst, kvstore.ErrInvalidKey
	}
	v := m.value(now, k)
	if v == nil {
		return kvstore.Meta{}, dst, kvstore.ErrNotFound
	}
	meta := kvstore.Meta{
		Version:     v.version,
		ExpiresAtMS: v.exp,
		ValueLen:    uint32(len(v.val)),
	}
	return meta, append(dst, v.val...), nil
}

func (m *model) set(now int64, req kvstore.SetReq) (kvstore.Meta, error) {
	if !validKey(&req.Key, kvstore.KindValue) {
		return kvstore.Meta{}, kvstore.ErrInvalidKey
	}
	if len(req.Value) > kvstore.MaxValueBytes {
		return kvstore.Meta{}, kvstore.ErrTooLarge
	}
	if req.ExpiresAtMS < 0 {
		return kvstore.Meta{}, fmt.Errorf("statestore/kvstore: negative ExpiresAtMS %d: %w", req.ExpiresAtMS, statestore.ErrInvalidArg)
	}
	var version uint64
	if v := m.value(now, req.Key); v != nil {
		version = v.version
	}
	if req.Expected != nil && *req.Expected != version {
		return kvstore.Meta{}, kvstore.ErrConflict
	}
	nextVer := version + 1
	if version == 0 {
		nextVer = m.lastLSN + 1
	}
	exp := req.ExpiresAtMS
	if exp == 0 {
		exp = modelExpiry(now, req.TTL)
	}
	nv := &modelValue{
		val:     bytes.Clone(req.Value),
		version: nextVer,
		exp:     exp,
	}
	m.vals[req.Key] = nv
	m.writes++
	m.lastLSN++
	return kvstore.Meta{
		Version:     nv.version,
		ExpiresAtMS: nv.exp,
		ValueLen:    uint32(len(nv.val)),
	}, nil
}

func (m *model) del(now int64, req kvstore.DeleteReq) error {
	if !validKey(&req.Key, kvstore.KindValue) {
		return kvstore.ErrInvalidKey
	}
	var version uint64
	var exp int64
	v := m.value(now, req.Key)
	if v != nil {
		version = v.version
		exp = v.exp
	}
	if (req.Expected != nil && *req.Expected != version) ||
		(req.ExpectedExpiresAtMS != nil && *req.ExpectedExpiresAtMS != exp) {
		return kvstore.ErrConflict
	}
	if v != nil {
		delete(m.vals, req.Key)
		m.writes++
		m.lastLSN++
	}
	return nil
}

func (m *model) extend(now int64, k kvstore.Key, expiresAtMS int64) error {
	if !validKey(&k, kvstore.KindValue) {
		return kvstore.ErrInvalidKey
	}
	if expiresAtMS < 0 {
		return statestore.ErrInvalidArg
	}
	v := m.value(now, k)
	if v == nil {
		return kvstore.ErrNotFound
	}
	if v.exp != 0 && expiresAtMS > v.exp {
		v.exp = expiresAtMS
		m.writes++
		m.lastLSN++
	}
	return nil
}

func modelListBytes(items []kvstore.Item) int64 {
	var n int64
	for _, it := range items {
		n += int64(len(it.Value))
	}
	return n
}

func (m *model) push(now int64, req kvstore.PushReq) (bool, error) {
	if !validKey(&req.Key, kvstore.KindList) || !kvstore.ValidPart(req.Item.ID) {
		return false, kvstore.ErrInvalidKey
	}
	if len(req.Item.Value) > kvstore.MaxValueBytes {
		return false, kvstore.ErrTooLarge
	}
	if req.ExpiresAtMS < 0 {
		return false, fmt.Errorf("statestore/kvstore: negative ExpiresAtMS %d: %w", req.ExpiresAtMS, statestore.ErrInvalidArg)
	}
	l := m.list(now, req.Key)
	if l == nil {
		l = &modelList{}
	}
	items := slices.Clone(l.items)
	lastSeq := l.lastSeq
	idx := slices.IndexFunc(items, func(it kvstore.Item) bool {
		return it.ID == req.Item.ID
	})
	switch {
	case idx >= 0 && !req.Overwrite:
		return false, nil
	case idx >= 0:
		items[idx].Value = bytes.Clone(req.Item.Value)
	default:
		if req.MaxItems > 0 && len(items) >= req.MaxItems {
			return false, kvstore.ErrFull
		}
		lastSeq = max(lastSeq+1, m.lastLSN+1)
		items = append(items, kvstore.Item{
			ID:    req.Item.ID,
			Seq:   lastSeq,
			Value: bytes.Clone(req.Item.Value),
		})
	}
	if req.MaxBytes > 0 && modelListBytes(items) > req.MaxBytes {
		return false, kvstore.ErrFull
	}
	exp := req.ExpiresAtMS
	if exp == 0 {
		exp = modelExpiry(now, req.TTL)
	}
	m.lists[req.Key] = &modelList{
		items:   items,
		lastSeq: lastSeq,
		exp:     exp,
	}
	m.writes++
	m.lastLSN++
	return true, nil
}

func (m *model) peek(now int64, k kvstore.Key, limit int, maxSeq uint64) ([]kvstore.Item, error) {
	if !validKey(&k, kvstore.KindList) {
		return nil, kvstore.ErrInvalidKey
	}
	if maxSeq == 0 {
		return nil, nil
	}
	l := m.list(now, k)
	if l == nil {
		return nil, nil
	}
	var out []kvstore.Item
	for _, it := range l.items {
		if limit > 0 && len(out) == limit {
			break
		}
		if it.Seq > maxSeq {
			continue
		}
		out = append(out, kvstore.Item{
			ID:    it.ID,
			Seq:   it.Seq,
			Value: bytes.Clone(it.Value),
		})
	}
	return out, nil
}

func (m *model) remove(now int64, req kvstore.RemoveReq) error {
	if !validKey(&req.Key, kvstore.KindList) {
		return kvstore.ErrInvalidKey
	}
	for _, id := range req.IDs {
		if !kvstore.ValidPart(id) {
			return kvstore.ErrInvalidKey
		}
	}
	if req.ExpiresAtMS < 0 {
		return fmt.Errorf("statestore/kvstore: negative ExpiresAtMS %d: %w", req.ExpiresAtMS, statestore.ErrInvalidArg)
	}
	l := m.list(now, req.Key)
	if l == nil {
		return nil
	}
	keep := slices.DeleteFunc(slices.Clone(l.items), func(it kvstore.Item) bool {
		return slices.Contains(req.IDs, it.ID)
	})
	switch {
	case len(keep) == len(l.items):
		return nil
	case len(keep) == 0:
		delete(m.lists, req.Key)
	default:
		l.items = keep
		exp := req.ExpiresAtMS
		if exp == 0 {
			exp = modelExpiry(now, req.TTL)
		}
		l.exp = exp
	}
	m.writes++
	m.lastLSN++
	return nil
}

func (m *model) clear(now int64, k kvstore.Key) error {
	if !validKey(&k, kvstore.KindList) {
		return kvstore.ErrInvalidKey
	}
	if m.list(now, k) != nil {
		delete(m.lists, k)
		m.writes++
		m.lastLSN++
	}
	return nil
}

func (m *model) stat(now int64, k kvstore.Key) (kvstore.ListStat, error) {
	if !validKey(&k, kvstore.KindList) {
		return kvstore.ListStat{}, kvstore.ErrInvalidKey
	}
	l := m.list(now, k)
	if l == nil {
		return kvstore.ListStat{}, nil
	}
	return kvstore.ListStat{
		Count:       uint32(len(l.items)),
		Bytes:       uint64(modelListBytes(l.items)),
		LastSeq:     l.lastSeq,
		ExpiresAtMS: l.exp,
	}, nil
}

// modelStore gives the model the time of a fake clock, so it has the same
// methods as a Table.
type modelStore struct {
	m   *model
	clk *fakeClock
}

func (s *modelStore) Get(_ context.Context, k kvstore.Key, dst []byte) (kvstore.Meta, []byte, error) {
	return s.m.get(s.clk.NowMS(), k, dst)
}

func (s *modelStore) Set(_ context.Context, req kvstore.SetReq) (kvstore.Meta, error) {
	return s.m.set(s.clk.NowMS(), req)
}

func (s *modelStore) Delete(_ context.Context, req kvstore.DeleteReq) error {
	return s.m.del(s.clk.NowMS(), req)
}

func (s *modelStore) Extend(_ context.Context, k kvstore.Key, expiresAtMS int64) error {
	return s.m.extend(s.clk.NowMS(), k, expiresAtMS)
}

func (s *modelStore) Push(_ context.Context, req kvstore.PushReq) (bool, error) {
	return s.m.push(s.clk.NowMS(), req)
}

func (s *modelStore) Peek(_ context.Context, k kvstore.Key, limit int, maxSeq uint64) ([]kvstore.Item, error) {
	return s.m.peek(s.clk.NowMS(), k, limit, maxSeq)
}

func (s *modelStore) Remove(_ context.Context, req kvstore.RemoveReq) error {
	return s.m.remove(s.clk.NowMS(), req)
}

func (s *modelStore) Clear(_ context.Context, k kvstore.Key) error {
	return s.m.clear(s.clk.NowMS(), k)
}

func (s *modelStore) Stat(_ context.Context, k kvstore.Key) (kvstore.ListStat, error) {
	return s.m.stat(s.clk.NowMS(), k)
}
