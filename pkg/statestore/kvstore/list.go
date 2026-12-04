package kvstore

import "context"

// listState is one list as an operation sees it.  the zero value is a
// missing list.
type listState struct {
	meta Meta
	view listView
	// pin keeps the bytes of view valid.  the caller calls Release on it.
	pin Pinned
}

// loadList returns the list of k as of the overlay record r, or as of the
// engine when r is nil.  a missing or expired list is the zero state.  with
// a record, the caller has the stripe lock and keeps it until it called
// Release on the pin.
func (t *Table) loadList(r *rec, k *Key, nowMS int64) (listState, error) {
	var ls listState
	var blob []byte
	if r != nil {
		if r.op == OpDelete || expired(r.meta.ExpiresAtMS, nowMS) {
			return ls, nil
		}
		val, pin, err := t.valueLocked(r)
		if err != nil {
			return ls, err
		}
		ls.meta = r.meta
		ls.pin = pin
		blob = val
	} else {
		meta, pin, ok, err := t.eng.Get(*k)
		if err != nil {
			return ls, err
		}
		if !ok || expired(meta.ExpiresAtMS, nowMS) {
			pin.Release()
			return ls, nil
		}
		ls.meta = meta
		ls.pin = pin
		blob = pin.Bytes
	}
	v, err := parseList(blob)
	if err != nil {
		ls.pin.Release()
		return listState{}, err
	}
	ls.view = v
	return ls, nil
}

// Push adds one item to the end of a list and returns true.  an item with
// an ID that is in the list writes nothing and returns false, unless
// req.Overwrite is set.  the WAL record contains the whole list after the
// push.
func (t *Table) Push(ctx context.Context, req PushReq) (bool, error) {
	k := &req.Key
	id := req.Item.ID
	val := req.Item.Value
	if !validKey(k, KindList) || !ValidPart(id) {
		return false, ErrInvalidKey
	}
	if len(val) > MaxValueBytes {
		return false, ErrTooLarge
	}
	ttlMS := req.TTL.Milliseconds()
	st := t.stripeOf(k)
	var known uint64
	for {
		st.mu.Lock()
		now := t.clock.NowMS()
		cr := st.recs[*k]
		ls, err := t.loadList(cr, k, now)
		if err != nil {
			st.mu.Unlock()
			return false, err
		}
		v := &ls.view
		count := v.count
		bytes := len(v.vals)
		size := v.size()
		lastSeq := ls.meta.LastSeq

		var res error
		old, found := v.find(id)
		write := true
		switch {
		case found && !req.Overwrite:
			write = false
		case found:
			bytes += len(val) - int(old.n)
			size += len(val) - int(old.n)
			if req.MaxBytes > 0 && int64(bytes) > req.MaxBytes {
				res = ErrFull
			}
		default:
			count++
			bytes += len(val)
			size += listEntryLen(len(id)) + len(val)
			lastSeq++
			if req.MaxItems > 0 && count > req.MaxItems {
				res = ErrFull
			}
			if req.MaxBytes > 0 && int64(bytes) > req.MaxBytes {
				res = ErrFull
			}
		}
		if res == nil && write && size > MaxValueBytes {
			res = ErrTooLarge
		}
		if res != nil || !write {
			src := recLSN(cr)
			ls.pin.Release()
			st.mu.Unlock()
			again, err := t.confirm(ctx, src, &known)
			if err != nil {
				return false, err
			}
			if again {
				continue
			}
			return false, res
		}

		meta := Meta{
			Version:     ls.meta.Version + 1,
			ExpiresAtMS: expiryAt(now, ttlMS),
			ValueLen:    uint32(size),
			Count:       uint32(count),
			Bytes:       uint64(bytes),
			LastSeq:     lastSeq,
		}
		r, err := t.newRec(OpPut, k, &meta, size)
		if err != nil {
			ls.pin.Release()
			st.mu.Unlock()
			return false, err
		}
		if found {
			r.payload = appendListReplace(r.payload, v, id, val)
		} else {
			r.payload = appendListPush(r.payload, v, id, lastSeq, val)
		}
		ls.pin.Release()
		if err := t.stageAndWait(ctx, st, r); err != nil {
			return false, err
		}
		return true, nil
	}
}

// Peek returns copies of the first limit items of a list in arrival order.
// a limit of zero or less means all items.  with maxSeq above zero it
// returns only items with an arrival number up to maxSeq.  a missing list
// returns no items.
func (t *Table) Peek(ctx context.Context, k Key, limit int, maxSeq uint64) ([]Item, error) {
	if !validKey(&k, KindList) {
		return nil, ErrInvalidKey
	}
	st := t.stripeOf(&k)
	var known uint64
	for {
		st.mu.Lock()
		r, wait, committed := t.readLocked(st, &k, known)
		if wait != 0 {
			st.mu.Unlock()
			if err := t.log.WaitCommitted(ctx, wait); err != nil {
				return nil, err
			}
			known = wait
			continue
		}
		if r == nil {
			st.mu.Unlock()
		}
		ls, err := t.loadList(r, &k, t.clock.NowMS())
		if r != nil && t.engineAhead(st, r, committed) {
			ls.pin.Release()
			st.mu.Unlock()
			continue
		}
		var items []Item
		if err == nil {
			items = ls.view.items(limit, maxSeq)
			ls.pin.Release()
		}
		if r != nil {
			st.mu.Unlock()
		}
		return items, err
	}
}

// Remove removes the items with the given IDs.  when no item stays, it
// deletes the list.
func (t *Table) Remove(ctx context.Context, req RemoveReq) error {
	k := &req.Key
	if !validKey(k, KindList) {
		return ErrInvalidKey
	}
	for i := range req.IDs {
		if !ValidPart(req.IDs[i]) {
			return ErrInvalidKey
		}
	}
	if len(req.IDs) == 0 {
		return nil
	}
	ttlMS := req.TTL.Milliseconds()
	st := t.stripeOf(k)
	var known uint64
	for {
		st.mu.Lock()
		now := t.clock.NowMS()
		cr := st.recs[*k]
		ls, err := t.loadList(cr, k, now)
		if err != nil {
			st.mu.Unlock()
			return err
		}
		v := &ls.view
		items, dirBytes, valBytes := v.countDrop(req.IDs)
		if items == 0 {
			src := recLSN(cr)
			ls.pin.Release()
			st.mu.Unlock()
			again, err := t.confirm(ctx, src, &known)
			if err != nil {
				return err
			}
			if again {
				continue
			}
			return nil
		}
		if items == v.count {
			ls.pin.Release()
			return t.stageSmall(ctx, st, OpDelete, k, &Meta{})
		}

		size := v.size() - dirBytes - valBytes
		meta := Meta{
			Version:     ls.meta.Version + 1,
			ExpiresAtMS: expiryAt(now, ttlMS),
			ValueLen:    uint32(size),
			Count:       uint32(v.count - items),
			Bytes:       uint64(len(v.vals) - valBytes),
			LastSeq:     ls.meta.LastSeq,
		}
		r, err := t.newRec(OpPut, k, &meta, size)
		if err != nil {
			ls.pin.Release()
			st.mu.Unlock()
			return err
		}
		r.payload = appendListDrop(r.payload, v, req.IDs, items, dirBytes)
		ls.pin.Release()
		return t.stageAndWait(ctx, st, r)
	}
}

// Clear deletes a list.  a missing list is not an error.
func (t *Table) Clear(ctx context.Context, k Key) error {
	if !validKey(&k, KindList) {
		return ErrInvalidKey
	}
	st := t.stripeOf(&k)
	var known uint64
	for {
		st.mu.Lock()
		now := t.clock.NowMS()
		cr, cur, ok, err := t.newestLocked(st, &k)
		if err != nil {
			st.mu.Unlock()
			return err
		}
		if !ok || expired(cur.ExpiresAtMS, now) {
			src := recLSN(cr)
			st.mu.Unlock()
			again, err := t.confirm(ctx, src, &known)
			if err != nil {
				return err
			}
			if again {
				continue
			}
			return nil
		}
		return t.stageSmall(ctx, st, OpDelete, &k, &Meta{})
	}
}

// Stat describes a list from its meta record.  it does not read the items.
// a missing or expired list is the zero value.
func (t *Table) Stat(ctx context.Context, k Key) (ListStat, error) {
	if !validKey(&k, KindList) {
		return ListStat{}, ErrInvalidKey
	}
	st := t.stripeOf(&k)
	var known uint64
	for {
		st.mu.Lock()
		r, wait, _ := t.readLocked(st, &k, known)
		if wait != 0 {
			st.mu.Unlock()
			if err := t.log.WaitCommitted(ctx, wait); err != nil {
				return ListStat{}, err
			}
			known = wait
			continue
		}
		var meta Meta
		ok := false
		if r != nil {
			meta, ok = r.meta, r.op != OpDelete
		}
		st.mu.Unlock()
		if r == nil {
			var err error
			meta, ok, err = t.eng.GetMeta(k)
			if err != nil {
				return ListStat{}, err
			}
		}
		if !ok || expired(meta.ExpiresAtMS, t.clock.NowMS()) {
			return ListStat{}, nil
		}
		return ListStat{
			Count:       meta.Count,
			Bytes:       meta.Bytes,
			LastSeq:     meta.LastSeq,
			ExpiresAtMS: meta.ExpiresAtMS,
		}, nil
	}
}
