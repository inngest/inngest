package engine

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"slices"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
)

// findListItemLocked resolves itemID in list k against overlay records at or
// before cr, falling through to the engine ID index unless a clear or delete
// barrier is hit.  the caller has the stripe lock.
func (t *Table) findListItemLocked(cr *rec, k *kvstore.Key, itemID string) (seq uint64, valLen uint32, found bool, err error) {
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
func (t *Table) Push(ctx context.Context, req kvstore.PushReq) (bool, error) {
	k := &req.Key
	id := req.Item.ID
	val := req.Item.Value
	if !validKey(k, kvstore.KindList) || !kvstore.ValidPart(id) {
		return false, kvstore.ErrInvalidKey
	}
	if len(val) > kvstore.MaxValueBytes {
		return false, kvstore.ErrTooLarge
	}
	if req.ExpiresAtMS < 0 {
		return false, fmt.Errorf("statestore/kvstore: negative ExpiresAtMS %d: %w", req.ExpiresAtMS, kvstore.ErrInvalidArg)
	}
	ttlMS := ttlMilliseconds(req.TTL)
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
		var cur kvstore.Meta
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
				res = kvstore.ErrFull
			}
			totalBytes = newBytes
		default:
			count++
			newBytes := totalBytes + uint64(len(val))
			itemSeq = max(lastSeq+1, t.nextFirstVersion())
			lastSeq = itemSeq
			if req.MaxItems > 0 && count > req.MaxItems {
				res = kvstore.ErrFull
			}
			if req.MaxBytes > 0 && newBytes > uint64(req.MaxBytes) {
				res = kvstore.ErrFull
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
		meta := kvstore.Meta{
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

		if err := t.stageBatchAndWait(ctx, st, muts[:n], false); err != nil {
			return false, err
		}
		return true, nil
	}
}

// Peek returns copies of the first limit items of a list with arrival number
// at most maxSeq in ascending arrival order.  a limit of zero or less means
// all matching items.  maxSeq of zero returns no items; pass NoMaxSeq for no
// upper bound.  a missing list returns no items.
func (t *Table) Peek(ctx context.Context, k kvstore.Key, limit int, maxSeq uint64) ([]kvstore.Item, error) {
	return t.PeekBounded(ctx, k, limit, maxSeq, 0)
}

// PeekBounded behaves like Peek while bounding the cumulative value bytes of
// the returned items to at most maxBytes.  when maxBytes <= 0 it imposes no
// byte bound.  when maxBytes > 0, scanning stops before adding an item that
// would push the total past maxBytes; if the very first item exceeds maxBytes
// it returns ErrTooLarge.
func (t *Table) PeekBounded(ctx context.Context, k kvstore.Key, limit int, maxSeq uint64, maxBytes int) ([]kvstore.Item, error) {
	items, _, err := t.PeekRangeBounded(ctx, k, limit, 0, maxSeq, maxBytes, 0)
	return items, err
}

// PeekRangeBounded returns copies of up to limit items of a list with arrival
// number in [minSeq, maxSeq] in ascending arrival order, while bounding the
// cumulative byte cost of the returned items to at most maxBytes.  when
// maxBytes <= 0 it imposes no byte bound.  when maxBytes > 0, each item's cost
// is perItemOverhead + len(item.ID) + len(item.Value) if perItemOverhead > 0,
// or len(item.Value) otherwise.  scanning stops before adding an item that
// would push the total past maxBytes and reports truncated as true so callers
// can resume from items[len(items)-1].Seq + 1.  if the very first matching
// item exceeds maxBytes it returns (nil, false, ErrTooLarge).
func (t *Table) PeekRangeBounded(ctx context.Context, k kvstore.Key, limit int, minSeq, maxSeq uint64, maxBytes, perItemOverhead int) ([]kvstore.Item, bool, error) {
	items, _, truncated, err := t.PeekRangeBoundedWithVersion(ctx, k, limit, minSeq, maxSeq, maxBytes, perItemOverhead)
	return items, truncated, err
}

// PeekRangeBoundedWithVersion behaves like PeekRangeBounded and also returns
// the list metadata version observed for the snapshot (0 when the list is
// missing, expired, or the requested sequence range is empty).  Meta.Version
// increases monotonically across mutations, clears, expiries, and recreations,
// so paginated callers can compare versions across pages to guarantee a
// consistent point-in-time snapshot.
func (t *Table) PeekRangeBoundedWithVersion(ctx context.Context, k kvstore.Key, limit int, minSeq, maxSeq uint64, maxBytes, perItemOverhead int) ([]kvstore.Item, uint64, bool, error) {
	items, meta, truncated, err := t.PeekRangeBoundedWithMeta(ctx, k, limit, minSeq, maxSeq, maxBytes, perItemOverhead)
	return items, meta.Version, truncated, err
}

// PeekRangeBoundedWithMeta behaves like PeekRangeBounded and also returns the
// list Meta (Version, LastSeq, Count, Bytes, ExpiresAtMS) observed from the
// exact same point-in-time snapshot that produced the page.
func (t *Table) PeekRangeBoundedWithMeta(ctx context.Context, k kvstore.Key, limit int, minSeq, maxSeq uint64, maxBytes, perItemOverhead int) ([]kvstore.Item, kvstore.Meta, bool, error) {
	if !validKey(&k, kvstore.KindList) {
		return nil, kvstore.Meta{}, false, kvstore.ErrInvalidKey
	}
	if maxSeq == 0 || minSeq > maxSeq {
		return nil, kvstore.Meta{}, false, nil
	}
	st := t.stripeOf(&k)
	var known uint64
	for {
		st.mu.Lock()
		r, wait, committed, truncGen := t.readLocked(st, &k, known)
		if wait != 0 {
			st.mu.Unlock()
			if err := t.log.WaitCommitted(ctx, wait); err != nil {
				return nil, kvstore.Meta{}, false, err
			}
			known = wait
			continue
		}
		if r == nil {
			st.mu.Unlock()
			return t.scanEngineListWithMeta(k, limit, minSeq, maxSeq, maxBytes, perItemOverhead)
		}

		if r.op == OpDelete || expired(r.meta.ExpiresAtMS, t.clock.NowMS()) {
			st.mu.Unlock()
			return nil, kvstore.Meta{}, false, nil
		}

		// copy staged mutations under the stripe lock so the engine scan runs
		// without taking the lock and never touches a released overlay rec.
		rLSN := r.lsn
		meta := r.meta
		snap := snapshotOverlayLocked(r, limit, minSeq, maxSeq, maxBytes, perItemOverhead)
		if snap.cleared {
			st.mu.Unlock()
			if snap.tooLarge {
				return nil, kvstore.Meta{}, false, kvstore.ErrTooLarge
			}
			return snap.items, meta, snap.truncated, nil
		}

		if snapshotter, ok := t.eng.(ListSnapshotter); ok {
			engSnap, err := snapshotter.NewListSnapshot(k)
			if err != nil {
				st.mu.Unlock()
				return nil, kvstore.Meta{}, false, err
			}
			// Verify under st.mu that Apply did not commit a record of k newer
			// than r before NewListSnapshot was taken. If it did, close the
			// unused snapshot (zero I/O) and re-read at the newer cut.
			if t.engineAhead(st, r, committed, truncGen) {
				st.mu.Unlock()
				_ = engSnap.Close()
				continue
			}
			st.mu.Unlock()
			items, truncated, err := t.mergeOverlayAndScanner(k, limit, minSeq, maxSeq, maxBytes, perItemOverhead, snap, engSnap.ScanListItems)
			closeErr := engSnap.Close()
			if err != nil {
				return nil, kvstore.Meta{}, false, err
			}
			if closeErr != nil {
				return nil, kvstore.Meta{}, false, closeErr
			}
			return items, meta, truncated, nil
		}

		st.mu.Unlock()
		items, truncated, err := t.mergeOverlayAndScanner(k, limit, minSeq, maxSeq, maxBytes, perItemOverhead, snap, t.eng.ScanListItems)
		st.mu.Lock()
		cur := st.getLocked(&k)
		stale := t.truncateGen.Load() != truncGen || (t.committed.Load() != committed && (cur != r || cur.lsn != rLSN))
		st.mu.Unlock()
		if stale {
			t.peekScanRetries.Add(1)
			continue
		}
		if err != nil {
			return nil, kvstore.Meta{}, false, err
		}
		return items, meta, truncated, nil
	}
}

func peekItemCost(idLen, valLen, perItemOverhead int) int {
	if perItemOverhead > 0 {
		return perItemOverhead + idLen + valLen
	}
	return valLen
}

func (t *Table) scanEngineListWithMeta(k kvstore.Key, limit int, minSeq, maxSeq uint64, maxBytes, perItemOverhead int) ([]kvstore.Item, kvstore.Meta, bool, error) {
	now := t.clock.NowMS()
	var out []kvstore.Item
	var totalBytes int
	var tooLarge bool
	var truncated bool
	var outMeta kvstore.Meta
	visit := func(seq uint64, id string, val []byte) bool {
		cost := peekItemCost(len(id), len(val), perItemOverhead)
		if maxBytes > 0 && totalBytes+cost > maxBytes {
			if len(out) == 0 {
				tooLarge = true
			} else {
				truncated = true
			}
			return false
		}
		out = append(out, kvstore.Item{
			ID:    id,
			Seq:   seq,
			Value: bytes.Clone(val),
		})
		totalBytes += cost
		return limit <= 0 || len(out) < limit
	}
	if scanner, ok := t.eng.(ListMetaScanner); ok {
		meta, found, err := scanner.ScanListWithMeta(k, minSeq, maxSeq, func(m kvstore.Meta) bool {
			return !expired(m.ExpiresAtMS, now)
		}, visit)
		if err != nil {
			return nil, kvstore.Meta{}, false, err
		}
		if !found || expired(meta.ExpiresAtMS, now) {
			return nil, kvstore.Meta{}, false, nil
		}
		outMeta = meta
	} else {
		meta, found, err := t.eng.GetMeta(k)
		if err != nil {
			return nil, kvstore.Meta{}, false, err
		}
		if !found || expired(meta.ExpiresAtMS, now) {
			return nil, kvstore.Meta{}, false, nil
		}
		outMeta = meta
		if err := t.eng.ScanListItems(k, minSeq, maxSeq, visit); err != nil {
			return nil, kvstore.Meta{}, false, err
		}
	}
	if tooLarge {
		return nil, kvstore.Meta{}, false, kvstore.ErrTooLarge
	}
	return out, outMeta, truncated, nil
}

type overlayListItem struct {
	item kvstore.Item
	cost int
}

type overlayListSnap struct {
	cleared   bool
	tooLarge  bool
	truncated bool
	items     []kvstore.Item
	ov        []overlayListItem
	dels      map[uint64]struct{}
}

// snapshotOverlayLocked copies the overlay list mutations at or before r up to
// the first clear or delete barrier.  the caller has the stripe lock.
func snapshotOverlayLocked(r *rec, limit int, minSeq, maxSeq uint64, maxBytes, perItemOverhead int) overlayListSnap {
	var (
		cleared bool
		puts    map[uint64]*rec
		dels    map[uint64]struct{}
	)
	for p := r; p != nil; p = p.older {
		switch p.op {
		case OpPutListItem:
			if p.itemSeq < minSeq || p.itemSeq > maxSeq {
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
			if p.itemSeq < minSeq || p.itemSeq > maxSeq {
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

	if cleared {
		var items []kvstore.Item
		var tooLarge bool
		var truncated bool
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
			items = make([]kvstore.Item, 0, len(putRecs))
			totalBytes := 0
			for _, p := range putRecs {
				cost := peekItemCost(int(p.itemIDLen), len(p.val), perItemOverhead)
				if maxBytes > 0 && totalBytes+cost > maxBytes {
					if len(items) == 0 {
						tooLarge = true
					} else {
						truncated = true
					}
					break
				}
				items = append(items, kvstore.Item{
					ID:    string(p.itemID[:p.itemIDLen]),
					Seq:   p.itemSeq,
					Value: bytes.Clone(p.val),
				})
				totalBytes += cost
			}
		}
		return overlayListSnap{
			cleared:   true,
			tooLarge:  tooLarge,
			truncated: truncated,
			items:     items,
		}
	}

	var ov []overlayListItem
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
		ov = make([]overlayListItem, 0, len(putRecs))
		totalBytes := 0
		for _, p := range putRecs {
			cost := peekItemCost(int(p.itemIDLen), len(p.val), perItemOverhead)
			if maxBytes > 0 && totalBytes+cost > maxBytes {
				// Record the boundary item's sequence and byte cost without
				// cloning its payload; any later overlay item cannot fit once
				// merge reaches this sequence.
				ov = append(ov, overlayListItem{
					item: kvstore.Item{Seq: p.itemSeq},
					cost: cost,
				})
				break
			}
			ov = append(ov, overlayListItem{
				item: kvstore.Item{
					ID:    string(p.itemID[:p.itemIDLen]),
					Seq:   p.itemSeq,
					Value: bytes.Clone(p.val),
				},
				cost: cost,
			})
			totalBytes += cost
		}
	}
	return overlayListSnap{
		ov:   ov,
		dels: dels,
	}
}

func (t *Table) mergeOverlayAndScanner(
	k kvstore.Key,
	limit int,
	minSeq, maxSeq uint64,
	maxBytes, perItemOverhead int,
	snap overlayListSnap,
	scanFn func(k kvstore.Key, minSeq, maxSeq uint64, fn func(seq uint64, itemID string, val []byte) bool) error,
) ([]kvstore.Item, bool, error) {
	var out []kvstore.Item
	var totalBytes int
	var tooLarge bool
	var truncated bool
	var stopped bool
	tryAppend := func(seq uint64, id string, val []byte, cost int, clone bool) bool {
		if maxBytes > 0 && totalBytes+cost > maxBytes {
			if len(out) == 0 {
				tooLarge = true
			} else {
				truncated = true
			}
			stopped = true
			return false
		}
		v := val
		if clone {
			v = bytes.Clone(val)
		}
		out = append(out, kvstore.Item{
			ID:    id,
			Seq:   seq,
			Value: v,
		})
		totalBytes += cost
		return true
	}

	oi := 0
	err := scanFn(k, minSeq, maxSeq, func(seq uint64, id string, val []byte) bool {
		for oi < len(snap.ov) && snap.ov[oi].item.Seq < seq {
			if limit > 0 && len(out) >= limit {
				stopped = true
				return false
			}
			o := snap.ov[oi]
			if !tryAppend(o.item.Seq, o.item.ID, o.item.Value, o.cost, false) {
				return false
			}
			oi++
		}
		if limit > 0 && len(out) >= limit {
			stopped = true
			return false
		}
		if _, del := snap.dels[seq]; del {
			return true
		}
		if oi < len(snap.ov) && snap.ov[oi].item.Seq == seq {
			o := snap.ov[oi]
			if !tryAppend(o.item.Seq, o.item.ID, o.item.Value, o.cost, false) {
				return false
			}
			oi++
		} else {
			cost := peekItemCost(len(id), len(val), perItemOverhead)
			if !tryAppend(seq, id, val, cost, true) {
				return false
			}
		}
		if limit > 0 && len(out) >= limit {
			stopped = true
			return false
		}
		return true
	})
	if err != nil {
		return nil, false, err
	}
	if !stopped {
		for oi < len(snap.ov) && (limit <= 0 || len(out) < limit) {
			o := snap.ov[oi]
			if !tryAppend(o.item.Seq, o.item.ID, o.item.Value, o.cost, false) {
				break
			}
			oi++
		}
	}
	if tooLarge {
		return nil, false, kvstore.ErrTooLarge
	}
	return out, truncated, nil
}

type removeTarget struct {
	id  string
	seq uint64
}

// Remove removes the items with the given IDs.  when no item stays, it
// deletes the list.
func (t *Table) Remove(ctx context.Context, req kvstore.RemoveReq) error {
	k := &req.Key
	if !validKey(k, kvstore.KindList) {
		return kvstore.ErrInvalidKey
	}
	if len(req.IDs) > kvstore.MaxRemoveIDs {
		return fmt.Errorf("statestore/kvstore: remove id count %d exceeds maximum %d: %w", len(req.IDs), kvstore.MaxRemoveIDs, kvstore.ErrInvalidArg)
	}
	for i := range req.IDs {
		if !kvstore.ValidPart(req.IDs[i]) {
			return kvstore.ErrInvalidKey
		}
	}
	if req.ExpiresAtMS < 0 {
		return fmt.Errorf("statestore/kvstore: negative ExpiresAtMS %d: %w", req.ExpiresAtMS, kvstore.ErrInvalidArg)
	}
	if len(req.IDs) == 0 {
		return nil
	}
	ttlMS := ttlMilliseconds(req.TTL)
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
				Meta: kvstore.Meta{
					Version:     cur.Version + 1,
					ExpiresAtMS: exp,
					Count:       cur.Count - uint32(len(targets)),
					Bytes:       cur.Bytes - removedBytes,
					LastSeq:     cur.LastSeq,
				},
			}
		}
		return t.stageBatchAndWait(ctx, st, muts, true)
	}
}

// Clear deletes a list.  a missing list is not an error.
func (t *Table) Clear(ctx context.Context, k kvstore.Key) error {
	if !validKey(&k, kvstore.KindList) {
		return kvstore.ErrInvalidKey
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
		return t.stageBatchAndWait(ctx, st, muts[:], true)
	}
}

// Stat describes a list from its meta record.  it does not read the items.
// a missing or expired list is the zero value.
func (t *Table) Stat(ctx context.Context, k kvstore.Key) (kvstore.ListStat, error) {
	if !validKey(&k, kvstore.KindList) {
		return kvstore.ListStat{}, kvstore.ErrInvalidKey
	}
	st := t.stripeOf(&k)
	var known uint64
	for {
		st.mu.Lock()
		r, wait, _, _ := t.readLocked(st, &k, known)
		if wait != 0 {
			st.mu.Unlock()
			if err := t.log.WaitCommitted(ctx, wait); err != nil {
				return kvstore.ListStat{}, err
			}
			known = wait
			continue
		}
		var meta kvstore.Meta
		ok := false
		if r != nil {
			meta, ok = r.meta, r.op != OpDelete
		}
		st.mu.Unlock()
		if r == nil {
			var err error
			meta, ok, err = t.eng.GetMeta(k)
			if err != nil {
				return kvstore.ListStat{}, err
			}
		}
		if !ok || expired(meta.ExpiresAtMS, t.clock.NowMS()) {
			return kvstore.ListStat{}, nil
		}
		return kvstore.ListStat{
			Count:       meta.Count,
			Bytes:       meta.Bytes,
			LastSeq:     meta.LastSeq,
			ExpiresAtMS: meta.ExpiresAtMS,
		}, nil
	}
}
