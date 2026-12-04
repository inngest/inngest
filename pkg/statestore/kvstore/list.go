package kvstore

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"slices"

	"github.com/inngest/inngest/pkg/statestore"
)

// findListItemLocked resolves itemID in list k against overlay records at or
// before cr, falling through to the engine ID index unless a clear or delete
// barrier is hit.  the caller has the stripe lock.
func (t *Table) findListItemLocked(cr *rec, k *Key, itemID string) (seq uint64, valLen uint32, found bool, err error) {
	idLen := uint8(len(itemID))
	for p := cr; p != nil; p = p.older {
		switch p.op {
		case OpPutListItem:
			if p.itemIDLen == idLen && string(p.itemID[:idLen]) == itemID {
				return p.itemSeq, uint32(len(p.val)), true, nil
			}
		case OpDeleteListItem:
			if p.itemIDLen == idLen && string(p.itemID[:idLen]) == itemID {
				return 0, 0, false, nil
			}
		case OpDeleteListItems, OpDelete:
			return 0, 0, false, nil
		}
	}
	seq, valLen, ok, err := t.eng.GetListItemSeq(*k, itemID)
	if err != nil || !ok {
		return 0, 0, false, err
	}
	return seq, valLen, true, nil
}

// Push adds one item to the end of a list and returns true.  an item with
// an ID that is in the list writes nothing and returns false, unless
// req.Overwrite is set.  an overwrite replaces the item's value while keeping
// its arrival number and order.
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
	if req.ExpiresAtMS < 0 {
		return false, fmt.Errorf("statestore/kvstore: negative ExpiresAtMS %d: %w", req.ExpiresAtMS, statestore.ErrInvalidArg)
	}
	ttlMS := req.TTL.Milliseconds()
	st := t.stripeOf(k)
	var known uint64
	for {
		st.mu.Lock()
		now := t.clock.NowMS()
		cr, rawMeta, rawOK, err := t.newestLocked(st, k)
		if err != nil {
			st.mu.Unlock()
			return false, err
		}
		wasExpired := rawOK && expired(rawMeta.ExpiresAtMS, now)
		live := rawOK && !wasExpired
		var cur Meta
		if live {
			cur = rawMeta
		}

		var (
			existingSeq    uint64
			existingValLen uint32
			found          bool
		)
		if live {
			existingSeq, existingValLen, found, err = t.findListItemLocked(cr, k, id)
			if err != nil {
				st.mu.Unlock()
				return false, err
			}
		}

		count := int(cur.Count)
		totalBytes := cur.Bytes
		lastSeq := cur.LastSeq
		var itemSeq uint64
		var res error
		write := true
		switch {
		case found && !req.Overwrite:
			write = false
		case found:
			itemSeq = existingSeq
			newBytes := totalBytes - uint64(existingValLen) + uint64(len(val))
			if req.MaxBytes > 0 && newBytes > uint64(req.MaxBytes) {
				res = ErrFull
			}
			totalBytes = newBytes
		default:
			count++
			newBytes := totalBytes + uint64(len(val))
			itemSeq = max(lastSeq+1, t.nextFirstVersion())
			lastSeq = itemSeq
			if req.MaxItems > 0 && count > req.MaxItems {
				res = ErrFull
			}
			if req.MaxBytes > 0 && newBytes > uint64(req.MaxBytes) {
				res = ErrFull
			}
			totalBytes = newBytes
		}
		if res != nil || !write {
			src := recLSN(cr)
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

		ver := cur.Version + 1
		if cur.Version == 0 {
			ver = t.nextFirstVersion()
		}
		exp := req.ExpiresAtMS
		if exp == 0 {
			exp = expiryAt(now, ttlMS)
		}
		meta := Meta{
			Version:     ver,
			ExpiresAtMS: exp,
			Count:       uint32(count),
			Bytes:       totalBytes,
			LastSeq:     lastSeq,
		}
		var muts [3]Mutation
		n := 0
		if wasExpired {
			muts[n] = Mutation{
				Op:  OpDeleteListItems,
				Key: *k,
			}
			n++
		}
		muts[n] = Mutation{
			Op:      OpPutListItem,
			Key:     *k,
			ItemSeq: itemSeq,
			Value:   val,
		}
		muts[n].SetItemID(id)
		n++
		muts[n] = Mutation{
			Op:   OpSetMeta,
			Key:  *k,
			Meta: meta,
		}
		n++

		if err := t.stageBatchAndWait(ctx, st, muts[:n]); err != nil {
			return false, err
		}
		return true, nil
	}
}

// Peek returns copies of the first limit items of a list with arrival number
// at most maxSeq in ascending arrival order.  a limit of zero or less means
// all matching items.  maxSeq of zero returns no items; pass NoMaxSeq for no
// upper bound.  a missing list returns no items.
func (t *Table) Peek(ctx context.Context, k Key, limit int, maxSeq uint64) ([]Item, error) {
	if !validKey(&k, KindList) {
		return nil, ErrInvalidKey
	}
	if maxSeq == 0 {
		return nil, nil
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
			meta, ok, err := t.eng.GetMeta(k)
			if err != nil {
				return nil, err
			}
			if !ok || expired(meta.ExpiresAtMS, t.clock.NowMS()) {
				return nil, nil
			}
			return t.scanEngineList(k, limit, maxSeq)
		}

		if r.op == OpDelete || expired(r.meta.ExpiresAtMS, t.clock.NowMS()) {
			st.mu.Unlock()
			return nil, nil
		}

		// copy staged mutations under the stripe lock so the engine scan runs
		// without holding the lock and never touches a released overlay rec.
		rLSN := r.lsn
		snap := snapshotOverlayLocked(r, limit, maxSeq)
		st.mu.Unlock()
		if snap.cleared {
			return snap.ov, nil
		}

		items, err := t.mergeOverlayAndEngine(k, limit, maxSeq, snap)
		st.mu.Lock()
		cur := st.recs[k]
		stale := t.committed.Load() != committed && (cur != r || cur.lsn != rLSN)
		st.mu.Unlock()
		if stale {
			continue
		}
		return items, err
	}
}

func (t *Table) scanEngineList(k Key, limit int, maxSeq uint64) ([]Item, error) {
	var out []Item
	err := t.eng.ScanListItems(k, 0, maxSeq, func(seq uint64, id string, val []byte) bool {
		out = append(out, Item{
			ID:    id,
			Seq:   seq,
			Value: bytes.Clone(val),
		})
		return limit <= 0 || len(out) < limit
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

type overlayListSnap struct {
	cleared bool
	ov      []Item
	dels    map[uint64]struct{}
}

// snapshotOverlayLocked copies the overlay list mutations at or before r up to
// the first clear or delete barrier.  the caller has the stripe lock.
func snapshotOverlayLocked(r *rec, limit int, maxSeq uint64) overlayListSnap {
	var (
		cleared bool
		puts    map[uint64]*rec
		dels    map[uint64]struct{}
	)
	for p := r; p != nil; p = p.older {
		switch p.op {
		case OpPutListItem:
			if p.itemSeq > maxSeq {
				continue
			}
			if _, del := dels[p.itemSeq]; del {
				continue
			}
			if _, seen := puts[p.itemSeq]; seen {
				continue
			}
			if puts == nil {
				puts = make(map[uint64]*rec)
			}
			puts[p.itemSeq] = p
		case OpDeleteListItem:
			if p.itemSeq > maxSeq {
				continue
			}
			if _, seen := puts[p.itemSeq]; seen {
				continue
			}
			if dels == nil {
				dels = make(map[uint64]struct{})
			}
			dels[p.itemSeq] = struct{}{}
		case OpDeleteListItems, OpDelete:
			cleared = true
		}
		if cleared {
			break
		}
	}

	var ov []Item
	if len(puts) > 0 {
		putRecs := make([]*rec, 0, len(puts))
		for _, p := range puts {
			putRecs = append(putRecs, p)
		}
		slices.SortFunc(putRecs, func(a, b *rec) int {
			return cmp.Compare(a.itemSeq, b.itemSeq)
		})
		if limit > 0 && len(putRecs) > limit {
			putRecs = putRecs[:limit]
		}
		ov = make([]Item, len(putRecs))
		for i, p := range putRecs {
			ov[i] = Item{
				ID:    string(p.itemID[:p.itemIDLen]),
				Seq:   p.itemSeq,
				Value: bytes.Clone(p.val),
			}
		}
	}
	if cleared {
		return overlayListSnap{
			cleared: true,
			ov:      ov,
		}
	}
	return overlayListSnap{
		ov:   ov,
		dels: dels,
	}
}

func (t *Table) mergeOverlayAndEngine(k Key, limit int, maxSeq uint64, snap overlayListSnap) ([]Item, error) {
	var out []Item
	oi := 0
	err := t.eng.ScanListItems(k, 0, maxSeq, func(seq uint64, id string, val []byte) bool {
		for oi < len(snap.ov) && snap.ov[oi].Seq < seq {
			if limit > 0 && len(out) >= limit {
				return false
			}
			out = append(out, snap.ov[oi])
			oi++
		}
		if limit > 0 && len(out) >= limit {
			return false
		}
		if _, del := snap.dels[seq]; del {
			return true
		}
		if oi < len(snap.ov) && snap.ov[oi].Seq == seq {
			out = append(out, snap.ov[oi])
			oi++
		} else {
			out = append(out, Item{
				ID:    id,
				Seq:   seq,
				Value: bytes.Clone(val),
			})
		}
		return limit <= 0 || len(out) < limit
	})
	if err != nil {
		return nil, err
	}
	for oi < len(snap.ov) && (limit <= 0 || len(out) < limit) {
		out = append(out, snap.ov[oi])
		oi++
	}
	return out, nil
}

type removeTarget struct {
	id  string
	seq uint64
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
	if req.ExpiresAtMS < 0 {
		return fmt.Errorf("statestore/kvstore: negative ExpiresAtMS %d: %w", req.ExpiresAtMS, statestore.ErrInvalidArg)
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
		cr, cur, ok, err := t.newestLocked(st, k)
		if err != nil {
			st.mu.Unlock()
			return err
		}
		live := ok && !expired(cur.ExpiresAtMS, now)
		if !live {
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

		var (
			stackTargets [8]removeTarget
			seenMap      map[string]struct{}
			removedBytes uint64
		)
		targets := stackTargets[:0]
		if len(req.IDs) > 16 {
			seenMap = make(map[string]struct{}, len(req.IDs))
		}
		var findErr error
		for i, id := range req.IDs {
			dup := false
			if seenMap != nil {
				if _, exists := seenMap[id]; exists {
					dup = true
				} else {
					seenMap[id] = struct{}{}
				}
			} else {
				for j := range i {
					if req.IDs[j] == id {
						dup = true
						break
					}
				}
			}
			if dup {
				continue
			}
			seq, valLen, found, ferr := t.findListItemLocked(cr, k, id)
			if ferr != nil {
				findErr = ferr
				break
			}
			if found {
				targets = append(targets, removeTarget{id: id, seq: seq})
				removedBytes += uint64(valLen)
			}
		}
		if findErr != nil {
			st.mu.Unlock()
			return findErr
		}
		if len(targets) == 0 {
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

		var stackMuts [9]Mutation
		var muts []Mutation
		if len(targets)+1 <= len(stackMuts) {
			muts = stackMuts[:len(targets)+1]
		} else {
			muts = make([]Mutation, len(targets)+1)
		}
		for i, tgt := range targets {
			muts[i] = Mutation{
				Op:      OpDeleteListItem,
				Key:     *k,
				ItemSeq: tgt.seq,
			}
			muts[i].SetItemID(tgt.id)
		}
		if uint32(len(targets)) >= cur.Count {
			muts[len(targets)] = Mutation{
				Op:  OpDelete,
				Key: *k,
			}
		} else {
			exp := req.ExpiresAtMS
			if exp == 0 {
				exp = expiryAt(now, ttlMS)
			}
			muts[len(targets)] = Mutation{
				Op:  OpSetMeta,
				Key: *k,
				Meta: Meta{
					Version:     cur.Version + 1,
					ExpiresAtMS: exp,
					Count:       cur.Count - uint32(len(targets)),
					Bytes:       cur.Bytes - removedBytes,
					LastSeq:     cur.LastSeq,
				},
			}
		}
		return t.stageBatchAndWait(ctx, st, muts)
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
		muts := [2]Mutation{
			{Op: OpDeleteListItems, Key: k},
			{Op: OpDelete, Key: k},
		}
		return t.stageBatchAndWait(ctx, st, muts[:])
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
