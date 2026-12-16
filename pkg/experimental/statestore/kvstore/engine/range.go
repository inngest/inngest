package engine

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"slices"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
)

const (
	// maxRangeExpiredScan bounds how many expired entries one Range call skips
	// before returning early with HasMore=true and NextCursor set to the last
	// scanned key name so pagination always makes forward progress.
	maxRangeExpiredScan = 4096

	// rangeEntryOverhead is the fixed per-entry wire framing cost used when
	// enforcing RangeReq.MaxBytes.
	rangeEntryOverhead = 48

	// rangeWireHeaderBytes matches EncodeKVRangeResp's non-error header size:
	// WireErrNone(2) + flags(1) + NextCursorLen(4) + EntryCount(4).
	// When HasMore is true, len(NextCursor) additional bytes are encoded.
	rangeWireHeaderBytes = 2 + 1 + 4 + 4

	// rangeWireEntryFixedBytes matches EncodeKVRangeResp's fixed per-entry wire
	// overhead: kvKeyFixedSize(36) + kvMetaWireSize(40) + ValueLen(4).
	rangeWireEntryFixedBytes = 36 + 40 + 4
)

type rangeOverlayEntry struct {
	name          string
	op            Op
	meta          kvstore.Meta
	val           []byte
	needEngineVal bool
}

// Range scans live KindValue entries in a single non-empty directory in
// lexicographical Name order (ascending by default, or descending when
// req.Reverse is true).  It is linearizable: if any key in the directory has an
// uncommitted staged write, Range waits once for the highest uncommitted LSN in
// the directory before capturing a consistent snapshot of the engine and
// overlay under the directory's stripe lock.
func (t *Table) Range(ctx context.Context, req kvstore.RangeReq) (kvstore.RangeResp, error) {
	return t.RangeWithWireLimit(ctx, req, 0)
}

// RangeWithWireLimit behaves like Range while aborting early with
// kvstore.ErrTooLarge when maxWireBytes > 0 and emitting an entry (including
// the first entry) or next cursor would make the wire-encoded response exceed
// maxWireBytes. It is an early-abort guard for bounded-frame transports and
// does not change RangeReq.MaxBytes pagination semantics.
func (t *Table) RangeWithWireLimit(ctx context.Context, req kvstore.RangeReq, maxWireBytes int) (kvstore.RangeResp, error) {
	if req.Kind != kvstore.KindValue {
		return kvstore.RangeResp{}, kvstore.ErrInvalidKey
	}
	dirKey, err := kvstore.DirRouteKey(req.Tenant, req.Kind, req.Namespace, req.Directory)
	if err != nil {
		return kvstore.RangeResp{}, err
	}
	if !kvstore.ValidRangeBound(req.Prefix) ||
		!kvstore.ValidRangeBound(req.Start) ||
		!kvstore.ValidRangeBound(req.End) ||
		!kvstore.ValidRangeBound(req.After) {
		return kvstore.RangeResp{}, kvstore.ErrInvalidArg
	}
	if req.Limit < 0 || req.MaxBytes < 0 {
		return kvstore.RangeResp{}, kvstore.ErrInvalidArg
	}

	limit := req.Limit
	if limit == 0 {
		limit = kvstore.DefaultRangeLimit
	} else if limit > kvstore.MaxRangeLimit {
		limit = kvstore.MaxRangeLimit
	}
	maxBytes := req.MaxBytes
	if maxBytes == 0 || maxBytes > kvstore.MaxRangeWireBytes {
		maxBytes = kvstore.MaxRangeWireBytes
	}
	if maxWireBytes > 0 && rangeWireHeaderBytes > maxWireBytes {
		return kvstore.RangeResp{}, kvstore.ErrTooLarge
	}

	lower := req.Start
	upper := req.End
	if req.Prefix != "" {
		if req.Prefix > lower {
			lower = req.Prefix
		}
		if pUpper := prefixUpperBound(req.Prefix); pUpper != "" && (upper == "" || pUpper < upper) {
			upper = pUpper
		}
	}
	lowerExclusive := false
	if req.After != "" {
		if !req.Reverse {
			if req.After >= lower {
				lower = req.After
				lowerExclusive = true
			}
		} else {
			if upper == "" || req.After < upper {
				upper = req.After
			}
		}
	}
	if upper != "" && lower != "" && lower >= upper {
		return kvstore.RangeResp{}, nil
	}

	snapshotter, ok := t.eng.(RangeSnapshotter)
	if !ok {
		return kvstore.RangeResp{}, fmt.Errorf("statestore/kvstore: engine does not support RangeSnapshotter: %w", kvstore.ErrInvalidArg)
	}

	dirHash := dirKey.RouteHash()
	st := t.stripeOf(&dirKey)

	var (
		known   uint64
		snap    RangeSnapshot
		overlay []rangeOverlayEntry
	)
	for {
		st.mu.Lock()
		truncGen := t.truncateGen.Load()
		committed := t.committed.Load()
		c := max(known, committed)

		if known == 0 {
			var wait uint64
			for head := st.dirRecs[dirHash]; head != nil; head = head.dirNext {
				if !sameDir(&head.key, &dirKey) {
					continue
				}
				if head.lsn > c && head.lsn > wait {
					wait = head.lsn
				}
			}
			if wait != 0 {
				st.mu.Unlock()
				if err := t.log.WaitCommitted(ctx, wait); err != nil {
					return kvstore.RangeResp{}, err
				}
				known = wait
				continue
			}
		}

		snap, err = snapshotter.NewRangeSnapshot()
		if err != nil {
			st.mu.Unlock()
			return kvstore.RangeResp{}, err
		}

		// Re-read committed after NewRangeSnapshot so c >= engineAppliedLSN(snap).
		// Because st.mu blocks Apply's unlinkRun for this directory, every record
		// applied to snap is still linked here unless it was unlinked before we
		// acquired st.mu (in which case snap already contains it).
		committed = t.committed.Load()
		c = max(known, committed)

		overlay = overlay[:0]
		var collectErr error
		for head := st.dirRecs[dirHash]; head != nil; head = head.dirNext {
			if !sameDir(&head.key, &dirKey) {
				continue
			}
			nameBytes := head.key.Name[:head.key.NameLen]
			if !rangeNameInBounds(nameBytes, lower, upper, req.After, req.Reverse) {
				continue
			}
			r := head
			for r != nil && r.lsn > c {
				r = r.older
			}
			if r == nil {
				continue
			}

			ent := rangeOverlayEntry{
				name: string(nameBytes),
				op:   r.op,
				meta: r.meta,
			}
			switch r.op {
			case OpPut:
				if !req.KeysOnly && len(r.val) > 0 {
					ent.val = bytes.Clone(r.val)
				}
				ent.meta.ValueLen = uint32(len(r.val))
			case OpSetMeta:
				if !req.KeysOnly {
					foundPut := false
					for p := r.older; p != nil; p = p.older {
						if p.op == OpPut {
							if len(p.val) > 0 {
								ent.val = bytes.Clone(p.val)
							}
							ent.meta.ValueLen = uint32(len(p.val))
							foundPut = true
							break
						}
						if p.op == OpDelete {
							collectErr = errOverlayState
							break
						}
					}
					if collectErr != nil {
						break
					}
					if !foundPut {
						ent.needEngineVal = true
					}
				} else if ent.meta.ValueLen == 0 {
					for p := r.older; p != nil; p = p.older {
						if p.op == OpPut {
							ent.meta.ValueLen = uint32(len(p.val))
							break
						}
						if p.op == OpDelete {
							collectErr = errOverlayState
							break
						}
					}
					if collectErr != nil {
						break
					}
				}
			}
			if collectErr != nil {
				break
			}
			overlay = append(overlay, ent)
		}

		truncated := t.truncateGen.Load() != truncGen
		st.mu.Unlock()

		if truncated {
			_ = snap.Close()
			known = 0
			continue
		}
		if collectErr != nil {
			_ = snap.Close()
			return kvstore.RangeResp{}, collectErr
		}
		break
	}

	slices.SortFunc(overlay, func(a, b rangeOverlayEntry) int {
		if req.Reverse {
			return cmp.Compare(b.name, a.name)
		}
		return cmp.Compare(a.name, b.name)
	})

	nowMS := t.clock.NowMS()
	var (
		entries          []kvstore.Entry
		emittedBytes     int
		emittedWireBytes = rangeWireHeaderBytes
		expiredSkipped   int
		lastScanned      string
		hasMore          bool
		nextCursor       string
		stopped          bool
		mergeErr         error
		valueSkipped     bool
	)

	ahead := func(a, b string) bool {
		if req.Reverse {
			return a > b
		}
		return a < b
	}

	passesAfter := func(name string) bool {
		if req.After == "" {
			return true
		}
		if req.Reverse {
			return name < req.After
		}
		return name > req.After
	}

	stopWithCursor := func(cursor string) {
		if maxWireBytes > 0 && emittedWireBytes+len(cursor) > maxWireBytes {
			mergeErr = kvstore.ErrTooLarge
			stopped = true
			return
		}
		hasMore = true
		nextCursor = cursor
		stopped = true
	}

	wouldEmit := func(name string, meta kvstore.Meta) bool {
		if stopped || expired(meta.ExpiresAtMS, nowMS) || len(entries) >= limit {
			return false
		}
		valLen := int(meta.ValueLen)
		if len(entries) > 0 && emittedBytes+rangeEntryBytes(&dirKey, len(name), valLen) > maxBytes {
			return false
		}
		if maxWireBytes > 0 && emittedWireBytes+rangeWireEntryBytes(&dirKey, len(name), valLen) > maxWireBytes {
			return false
		}
		return true
	}

	visitLive := func(name string, meta kvstore.Meta, val []byte, cloneVal, skippedVal bool) bool {
		lastScanned = name
		if expired(meta.ExpiresAtMS, nowMS) {
			expiredSkipped++
			if expiredSkipped >= maxRangeExpiredScan {
				stopWithCursor(lastScanned)
				return false
			}
			return true
		}
		if len(entries) >= limit {
			stopWithCursor(entries[len(entries)-1].Key.PartName())
			return false
		}
		valLen := 0
		if !req.KeysOnly {
			if skippedVal {
				valLen = int(meta.ValueLen)
			} else {
				valLen = len(val)
			}
		}
		entryCost := rangeEntryBytes(&dirKey, len(name), valLen)
		if len(entries) > 0 && emittedBytes+entryCost > maxBytes {
			stopWithCursor(entries[len(entries)-1].Key.PartName())
			return false
		}
		if maxWireBytes > 0 {
			entryWire := rangeWireEntryBytes(&dirKey, len(name), valLen)
			if emittedWireBytes+entryWire > maxWireBytes {
				mergeErr = kvstore.ErrTooLarge
				stopped = true
				return false
			}
			emittedWireBytes += entryWire
		}
		k := dirKey
		k.NameLen = uint8(len(name))
		copy(k.Name[:], name)
		var outVal []byte
		if !req.KeysOnly {
			if len(val) > 0 {
				if cloneVal {
					outVal = bytes.Clone(val)
				} else {
					outVal = val
				}
			}
			meta.ValueLen = uint32(len(val))
		}
		entries = append(entries, kvstore.Entry{
			Key:   k,
			Meta:  meta,
			Value: outVal,
		})
		emittedBytes += entryCost
		return true
	}

	visitOverlayOnly := func(ov *rangeOverlayEntry) bool {
		if ov.op == OpDelete {
			return true
		}
		if ov.op == OpSetMeta && ov.needEngineVal {
			if !expired(ov.meta.ExpiresAtMS, nowMS) {
				mergeErr = errOverlayState
				stopped = true
				return false
			}
			return visitLive(ov.name, ov.meta, nil, false, false)
		}
		return visitLive(ov.name, ov.meta, ov.val, false, false)
	}

	oi := 0
	drainOverlayBefore := func(engName string) bool {
		for oi < len(overlay) && ahead(overlay[oi].name, engName) {
			if !visitOverlayOnly(&overlay[oi]) {
				return false
			}
			oi++
		}
		return true
	}

	var wantValue func(name string, meta kvstore.Meta) bool
	if !req.KeysOnly {
		wantValue = func(engName string, engMeta kvstore.Meta) bool {
			valueSkipped = false
			if stopped || !passesAfter(engName) {
				valueSkipped = true
				return false
			}
			if !drainOverlayBefore(engName) {
				valueSkipped = true
				return false
			}
			if oi < len(overlay) && overlay[oi].name == engName {
				ov := &overlay[oi]
				if ov.op != OpSetMeta || !ov.needEngineVal {
					valueSkipped = true
					return false
				}
				m := ov.meta
				if m.ValueLen == 0 {
					m.ValueLen = engMeta.ValueLen
				}
				if !wouldEmit(ov.name, m) {
					valueSkipped = true
					return false
				}
				return true
			}
			if !wouldEmit(engName, engMeta) {
				valueSkipped = true
				return false
			}
			return true
		}
	}

	scanErr := snap.ScanRange(dirKey, lower, upper, lowerExclusive, req.KeysOnly, req.Reverse, wantValue, func(engName string, engMeta kvstore.Meta, engVal []byte) bool {
		skipped := valueSkipped
		valueSkipped = false
		if stopped {
			return false
		}
		if !passesAfter(engName) {
			return true
		}
		if !drainOverlayBefore(engName) {
			return false
		}
		if oi < len(overlay) && overlay[oi].name == engName {
			ov := &overlay[oi]
			oi++
			if ov.op == OpDelete {
				return true
			}
			if ov.op == OpSetMeta {
				m := ov.meta
				if m.ValueLen == 0 {
					m.ValueLen = engMeta.ValueLen
				}
				if ov.needEngineVal {
					return visitLive(ov.name, m, engVal, true, skipped)
				}
				return visitLive(ov.name, m, ov.val, false, false)
			}
			return visitLive(ov.name, ov.meta, ov.val, false, false)
		}
		return visitLive(engName, engMeta, engVal, true, skipped)
	})
	closeErr := snap.Close()

	if mergeErr != nil {
		return kvstore.RangeResp{}, mergeErr
	}
	if scanErr != nil {
		return kvstore.RangeResp{}, scanErr
	}
	if closeErr != nil {
		return kvstore.RangeResp{}, closeErr
	}
	if !stopped {
		for oi < len(overlay) {
			if !visitOverlayOnly(&overlay[oi]) {
				break
			}
			oi++
		}
		if mergeErr != nil {
			return kvstore.RangeResp{}, mergeErr
		}
	}

	return kvstore.RangeResp{
		Entries:    entries,
		NextCursor: nextCursor,
		HasMore:    hasMore,
	}, nil
}

func sameDir(k, dirKey *kvstore.Key) bool {
	return k.Tenant == dirKey.Tenant &&
		k.Kind == dirKey.Kind &&
		k.NSLen == dirKey.NSLen &&
		k.DirLen == dirKey.DirLen &&
		bytes.Equal(k.NS[:k.NSLen], dirKey.NS[:dirKey.NSLen]) &&
		bytes.Equal(k.Dir[:k.DirLen], dirKey.Dir[:dirKey.DirLen])
}

func rangeNameInBounds(name []byte, lower, upper, after string, reverse bool) bool {
	if lower != "" && string(name) < lower {
		return false
	}
	if upper != "" && string(name) >= upper {
		return false
	}
	if after != "" {
		if reverse {
			if string(name) >= after {
				return false
			}
		} else {
			if string(name) <= after {
				return false
			}
		}
	}
	return true
}

func prefixUpperBound(prefix string) string {
	b := []byte(prefix)
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] < 0xff {
			b[i]++
			return string(b[:i+1])
		}
	}
	return ""
}

func rangeEntryBytes(dirKey *kvstore.Key, nameLen, valLen int) int {
	return 32 + 1 + int(dirKey.NSLen) + int(dirKey.DirLen) + nameLen + rangeEntryOverhead + valLen
}

func rangeWireEntryBytes(dirKey *kvstore.Key, nameLen, valLen int) int {
	return rangeWireEntryFixedBytes + int(dirKey.NSLen) + int(dirKey.DirLen) + nameLen + valLen
}
