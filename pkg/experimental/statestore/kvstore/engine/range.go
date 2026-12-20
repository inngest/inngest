package engine

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"runtime"
	"slices"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
)

const (
	// maxRangeExpiredScan bounds how many expired entries one Range call skips
	// before returning early with HasMore=true and NextCursor set to the last
	// scanned key name so pagination always makes forward progress.
	maxRangeExpiredScan = 4096

	// deleted names hide engine rows but do not count toward the page
	// limit.  bound their scan so writers can take the stripe again.
	maxRangeDeletedBytes = 16 << 10
	maxRangeDeletedScan  = 1024
	maxRangeDeletedTime  = 250 * time.Microsecond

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
	valRec        *rec
	needEngineVal bool
}

// Range scans live KindValue entries in a single non-empty directory in
// lexicographical Name order (ascending by default, or descending when
// req.Reverse is true).  It is linearizable: if any key intersecting the
// requested range bounds has an uncommitted staged write, Range waits once for
// the highest such uncommitted LSN before capturing a consistent snapshot of
// the engine (off-lock) and overlay (with ref-pinned values cloned off-lock).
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

	bounds := dirBounds{lower: lower, upper: upper, exclusive: lowerExclusive}
	dirHash := dirKey.RouteHash()
	st := t.stripeOf(&dirKey)

	var (
		known         uint64
		knownTruncGen uint64
		snap          RangeSnapshot
		overlay       []rangeOverlayEntry
		deleted       []byte
		deletedCursor string
		ordered       bool
		nowMS         int64
		snapRetries   int
	)
	releaseEntry := func(ent *rangeOverlayEntry) {
		if ent.valRec != nil {
			t.release(ent.valRec)
			ent.valRec = nil
		}
		ent.val = nil
	}
	releaseOverlay := func(entries []rangeOverlayEntry) {
		for i := range entries {
			releaseEntry(&entries[i])
		}
	}
	closeSnapshot := func() error {
		if snap == nil {
			return nil
		}
		current := snap
		snap = nil
		return current.Close()
	}
	defer closeSnapshot()
	defer func() {
		releaseOverlay(overlay)
	}()

	for {
		st.mu.Lock()
		truncGen := t.truncateGen.Load()
		if truncGen&1 != 0 {
			// Truncate increments truncateGen before unlocking qmu (odd) and
			// again after unlinking dropped records (even). Never establish or
			// trust known or scan dirRecs while a Truncate is mid-unlink.
			st.mu.Unlock()
			known = 0
			if err := ctx.Err(); err != nil {
				return kvstore.RangeResp{}, err
			}
			runtime.Gosched()
			continue
		}
		if known != 0 && truncGen != knownTruncGen {
			// A Truncate occurred since known was established (e.g. while
			// waiting in WaitCommitted or during a dirUnlinkGen retry). Drop
			// known so reused post-truncate uncommitted LSNs cannot appear <= c.
			known = 0
		}
		unlinkGen := st.dirUnlinkGen
		committed := t.committed.Load()
		c := max(known, committed)

		var (
			wait        uint64
			hasInBounds bool
		)
		if root := st.ordered[dirHash]; root != nil {
			if sameDir(&root.head.key, &dirKey) {
				highest := root.highest(bounds)
				hasInBounds = highest != 0
				if known == 0 && highest > c {
					wait = highest
				}
			}
		} else {
			for head := st.dirRecs[dirHash]; head != nil; head = head.dirNext {
				if !sameDir(&head.key, &dirKey) {
					continue
				}
				if !rangeNameInBounds(head.key.Name[:head.key.NameLen], lower, upper, req.After, req.Reverse) {
					continue
				}
				hasInBounds = true
				if known != 0 {
					break
				}
				if head.lsn > c && head.lsn > wait {
					wait = head.lsn
				}
			}
		}
		st.mu.Unlock()

		if wait != 0 {
			if err := t.log.WaitCommitted(ctx, wait); err != nil {
				return kvstore.RangeResp{}, err
			}
			known = wait
			knownTruncGen = truncGen
			continue
		}

		// Capture the engine snapshot off-lock so stripe writers and Apply do
		// not block behind Pebble/MemEngine snapshot creation.
		snap, err = snapshotter.NewRangeSnapshot()
		if err != nil {
			return kvstore.RangeResp{}, err
		}

		// Fast path: when no overlay record intersected the range before
		// NewRangeSnapshot, every previously committed write in bounds was
		// already applied to the engine and is present in snap.
		if !hasInBounds {
			nowMS = t.clock.NowMS()
			break
		}

		st.mu.Lock()
		if t.truncateGen.Load() != truncGen {
			st.mu.Unlock()
			_ = closeSnapshot()
			known = 0
			if err := ctx.Err(); err != nil {
				return kvstore.RangeResp{}, err
			}
			continue
		}
		if st.dirUnlinkGen != unlinkGen {
			st.mu.Unlock()
			_ = closeSnapshot()
			t.rangeSnapRetries.Add(1)
			if err := ctx.Err(); err != nil {
				return kvstore.RangeResp{}, err
			}
			snapRetries++
			if snapRetries >= 2 {
				// Yield before starting the next Phase 1 so an in-progress
				// Apply batch can finish unlinking on this stripe.
				runtime.Gosched()
			}
			continue
		}

		// Re-read committed after NewRangeSnapshot so c >= engineAppliedLSN(snap).
		// Because dirUnlinkGen did not advance since Phase 1, every directory
		// record unlinked before Phase 1 is already present in snap, and every
		// record not yet unlinked is still linked in st.dirRecs.
		committed = t.committed.Load()
		c = max(known, committed)
		nowMS = t.clock.NowMS()

		overlay = overlay[:0]
		var collectErr error
		root := st.ordered[dirHash]
		ordered = root != nil
		deleted = deleted[:0]
		deletedCursor = ""
		var live, expiredCount, deletedCount int
		var deletedStart time.Duration
		collect := func(head *rec) bool {
			nameBytes := head.key.Name[:head.key.NameLen]
			r := head
			for r != nil && r.lsn > c {
				r = r.older
			}
			if r == nil {
				return true
			}
			if ordered && r.op == OpDelete {
				if deletedCount == 0 {
					deletedStart = t.clock.MonoNow()
					if deleted == nil {
						deleted = make([]byte, 0, 512)
					}
				}
				deletedCount++
				size := len(deleted) + 1 + len(nameBytes)
				// leave room for the next name so even the cursor fits.
				if deletedCount >= maxRangeDeletedScan ||
					size+1+kvstore.MaxNameLen > maxRangeDeletedBytes ||
					deletedCount%64 == 0 && t.clock.MonoNow()-deletedStart >= maxRangeDeletedTime {
					deletedCursor = string(nameBytes)
					return false
				}
				if size > cap(deleted) {
					buf := make([]byte, len(deleted), maxRangeDeletedBytes)
					copy(buf, deleted)
					deleted = buf
				}
				deleted = append(deleted, head.key.NameLen)
				deleted = append(deleted, nameBytes...)
				return true
			}

			ent := rangeOverlayEntry{
				name: string(nameBytes),
				op:   r.op,
				meta: r.meta,
			}
			isExpired := expired(ent.meta.ExpiresAtMS, nowMS)
			switch r.op {
			case OpPut:
				ent.meta.ValueLen = uint32(len(r.val))
				if !req.KeysOnly && !isExpired && len(r.val) > 0 {
					if r.buf != nil {
						atomic.AddInt32(&r.refs, 1)
						ent.val = r.val
						ent.valRec = r
					} else {
						ent.val = bytes.Clone(r.val)
					}
				}
			case OpSetMeta:
				if !req.KeysOnly {
					foundPut := false
					for p := r.older; p != nil; p = p.older {
						if p.op == OpPut {
							ent.meta.ValueLen = uint32(len(p.val))
							if !isExpired && len(p.val) > 0 {
								if p.buf != nil {
									atomic.AddInt32(&p.refs, 1)
									ent.val = p.val
									ent.valRec = p
								} else {
									ent.val = bytes.Clone(p.val)
								}
							}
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
				return false
			}
			overlay = append(overlay, ent)
			if !ordered {
				return true
			}
			// one extra live name proves there is another page.  engine
			// rows can only bring the page or expiry limit closer.
			if isExpired {
				expiredCount++
				return expiredCount < maxRangeExpiredScan
			}
			live++
			return live <= limit
		}
		if ordered {
			if sameDir(&root.head.key, &dirKey) {
				root.scan(bounds, req.Reverse, collect)
			}
		} else {
			for head := st.dirRecs[dirHash]; head != nil; head = head.dirNext {
				if !sameDir(&head.key, &dirKey) {
					continue
				}
				nameBytes := head.key.Name[:head.key.NameLen]
				if !rangeNameInBounds(nameBytes, lower, upper, req.After, req.Reverse) {
					continue
				}
				if !collect(head) {
					break
				}
			}
		}

		truncated := t.truncateGen.Load() != truncGen
		st.mu.Unlock()

		if truncated {
			deleted = deleted[:0]
			deletedCursor = ""
			releaseOverlay(overlay)
			overlay = overlay[:0]
			_ = closeSnapshot()
			known = 0
			if err := ctx.Err(); err != nil {
				return kvstore.RangeResp{}, err
			}
			continue
		}
		if collectErr != nil {
			_ = closeSnapshot()
			return kvstore.RangeResp{}, collectErr
		}
		break
	}

	if !ordered {
		slices.SortFunc(overlay, func(a, b rangeOverlayEntry) int {
			if req.Reverse {
				return cmp.Compare(b.name, a.name)
			}
			return cmp.Compare(a.name, b.name)
		})
	}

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

	hidden := func(name string) bool {
		for len(deleted) > 0 {
			end := 1 + int(deleted[0])
			key := bytesAsString(deleted[1:end])
			if !ahead(key, name) {
				return key == name
			}
			deleted = deleted[end:]
		}
		return false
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
		defer releaseEntry(ov)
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
		return visitLive(ov.name, ov.meta, ov.val, ov.valRec != nil, false)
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
			if !drainOverlayBefore(engName) || hidden(engName) {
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

	// the cursor itself is deleted.  merge all earlier engine rows
	// before returning it.  later rows can still have unseen deletes.
	if deletedCursor != "" {
		if req.Reverse {
			lower, lowerExclusive = deletedCursor, true
		} else {
			upper = deletedCursor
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
		if hidden(engName) {
			return true
		}
		if oi < len(overlay) && overlay[oi].name == engName {
			ov := &overlay[oi]
			oi++
			defer releaseEntry(ov)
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
				return visitLive(ov.name, m, ov.val, ov.valRec != nil, false)
			}
			return visitLive(ov.name, ov.meta, ov.val, ov.valRec != nil, false)
		}
		return visitLive(engName, engMeta, engVal, true, skipped)
	})
	closeErr := closeSnapshot()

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
		if !stopped && deletedCursor != "" {
			stopWithCursor(deletedCursor)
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
	s := bytesAsString(name)
	if lower != "" && s < lower {
		return false
	}
	if upper != "" && s >= upper {
		return false
	}
	if after != "" {
		if reverse {
			if s >= after {
				return false
			}
		} else {
			if s <= after {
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
