package engine

import (
	"sync"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

const (
	// maxFollowerPrefetchEntries caps the number of prefetched cold OpClaim
	// items retained in RAM at any time.
	maxFollowerPrefetchEntries = 2048

	// maxFollowerPrefetchBytes caps total estimated heap bytes retained in the
	// follower cold OpClaim prefetch cache.
	maxFollowerPrefetchBytes = 16 << 20

	// maxFollowerPrefetchLookaheadRecs bounds how many overlay records ahead of
	// t.overlayHead a single lookahead scan inspects under t.omu.Lock().
	// Keeping lookahead bounded relative to t.overlayHead prevents far-future
	// backlog records from evicting near-term prefetched claims.
	maxFollowerPrefetchLookaheadRecs = 256

	// maxFollowerPrefetchScanCopyBytes bounds total WAL bytes copied into the
	// prefetcher's scratch buffer during one t.omu.Lock() scan so t.omu is held
	// for only a few microseconds.
	maxFollowerPrefetchScanCopyBytes = 256 << 10

	// maxFollowerPrefetchBatchKeys bounds how many distinct cold OpClaim keys
	// are resolved per off-lock Pebble + ODirect batch so Close(),
	// RestoreFromCheckpoint(), and near-term claims remain responsive.
	maxFollowerPrefetchBatchKeys = 128

	// prefetchedColdClaimOverhead approximates fixed struct + map + list
	// overhead per cached entry for byte-cap accounting.
	prefetchedColdClaimOverhead = 256
)

type prefetchedColdClaim struct {
	key            queue.ItemKey
	entry          ColdIndexEntry
	ptr            queue.PointerKey
	itemID         []byte
	constraintKeys []byte
	payload        []byte
	restoreGen     uint64
	invalGen       uint64
	sizeBytes      int64

	prev *prefetchedColdClaim
	next *prefetchedColdClaim
}

type followerPrefetchCandidate struct {
	key queue.ItemKey
	ptr queue.PointerKey
}

type followerPrefetchScanRange struct {
	start int
	end   int
}

// followerColdPrefetcher scans upcoming committed replicated OpClaim records
// ahead of runApplier on a background goroutine and resolves their cold
// ColdIndex + ODirect/shallow payloads strictly off runApplier, cmu, and
// coldGateMu so follower apply hits RAM instead of synchronous Pebble + O_DIRECT
// disk I/O.
//
// Invariants:
//   - Started ONLY when t.cold != nil && t.coldIdx != nil &&
//     shouldStartAsyncSpill(o.AsyncColdSpill, o.Clock) (disabled under SimClock /
//     AsyncColdSpillDisabled for 100% deterministic simulation).
//   - Best-effort positive-hit cache only: any miss, invalidation, or read
//     error falls back cleanly to synchronous resolveApplyColdOffLock.
//   - wake() is strictly lock-free (safe under replicator lock / RuntimeStage).
//   - followerColdPrefetcher.mu is a strict leaf mutex: it is NEVER held while
//     calling into Table or acquiring any lockrank mutex.
//   - Never acquires coldGateMu, cmu, qmu, or trackerMu.
type followerColdPrefetcher struct {
	tbl        *Table
	maxEntries int
	maxBytes   int64

	// mu is a strict leaf mutex guarding cache state, scan watermark,
	// lifecycle flags, and idleCond.
	mu             sync.Mutex
	entries        map[queue.ItemKey]*prefetchedColdClaim
	head           *prefetchedColdClaim // oldest entry (evicted first)
	tail           *prefetchedColdClaim // newest entry
	usedBytes      int64
	lastScannedLSN uint64
	clearGen       uint64
	active         bool
	closed         bool
	idleCond       *sync.Cond

	// Lock-free fast-path atomics.
	wakeQueued       atomic.Bool
	closedAtomic     atomic.Bool
	entryCount       atomic.Int64
	saturatedHeadLSN atomic.Uint64

	// Worker-goroutine-only reusable scratch buffers (no mutex required).
	scanBuf    []byte
	scanRanges []followerPrefetchScanRange
	decodeBuf  []Mutation
	candBuf    []followerPrefetchCandidate
	candSeen   map[queue.ItemKey]struct{}
	batchKeys  []queue.ItemKey

	wakeCh chan struct{}
	stopCh chan struct{}
	wg     sync.WaitGroup

	// Atomic metrics for observability and unit tests.
	passes          atomic.Uint64
	prefetchedItems atomic.Uint64
	cacheHits       atomic.Uint64
	cacheRejects    atomic.Uint64
	cacheEvictions  atomic.Uint64
}

func newFollowerColdPrefetcher(tbl *Table, maxEntries int, maxBytes int64) *followerColdPrefetcher {
	if maxEntries <= 0 {
		maxEntries = maxFollowerPrefetchEntries
	}
	if maxBytes <= 0 {
		maxBytes = maxFollowerPrefetchBytes
	}
	p := &followerColdPrefetcher{
		tbl:        tbl,
		maxEntries: maxEntries,
		maxBytes:   maxBytes,
		wakeCh:     make(chan struct{}, 1),
		stopCh:     make(chan struct{}),
	}
	p.idleCond = sync.NewCond(&p.mu)
	p.wg.Add(1)
	go p.run()
	return p
}

// wake schedules a background prefetch pass strictly lock-free so callers
// holding RuntimeStage / replicator locks (e.g. ShardStaging.AdvanceCommit)
// never block on p.mu.
func (p *followerColdPrefetcher) wake() {
	if p.closedAtomic.Load() {
		return
	}
	if !p.wakeQueued.CompareAndSwap(false, true) {
		return
	}
	select {
	case p.wakeCh <- struct{}{}:
	default:
	}
}

func (p *followerColdPrefetcher) clearSaturatedIfAt(headLSN uint64) {
	if headLSN == 0 {
		return
	}
	p.saturatedHeadLSN.CompareAndSwap(headLSN, 0)
}

func (p *followerColdPrefetcher) clear() {
	p.mu.Lock()
	p.clearLocked()
	p.mu.Unlock()
}

func (p *followerColdPrefetcher) clearLocked() {
	if len(p.entries) > 0 {
		clear(p.entries)
		p.head = nil
		p.tail = nil
		p.usedBytes = 0
	}
	p.entryCount.Store(0)
	p.lastScannedLSN = 0
	p.saturatedHeadLSN.Store(0)
	p.clearGen++
}

func (p *followerColdPrefetcher) unlinkLocked(n *prefetchedColdClaim) {
	if n.prev != nil {
		n.prev.next = n.next
	} else {
		p.head = n.next
	}
	if n.next != nil {
		n.next.prev = n.prev
	} else {
		p.tail = n.prev
	}
	n.prev = nil
	n.next = nil
	p.usedBytes -= n.sizeBytes
}

func (p *followerColdPrefetcher) appendTailLocked(n *prefetchedColdClaim) {
	n.prev = p.tail
	n.next = nil
	if p.tail != nil {
		p.tail.next = n
	} else {
		p.head = n
	}
	p.tail = n
	p.usedBytes += n.sizeBytes
}

// take pops and returns a cached prefetchedColdClaim for key if it matches
// restoreGen. Returns (nil, false) on miss or generation mismatch.
func (p *followerColdPrefetcher) take(key queue.ItemKey, restoreGen uint64) (*prefetchedColdClaim, bool) {
	p.mu.Lock()
	n, ok := p.entries[key]
	if !ok {
		p.mu.Unlock()
		return nil, false
	}
	delete(p.entries, key)
	p.unlinkLocked(n)
	p.entryCount.Store(int64(len(p.entries)))
	p.mu.Unlock()
	if n.restoreGen != restoreGen {
		p.cacheRejects.Add(1)
		return nil, false
	}
	return n, true
}

// takeBatch pops cached entries for keys present in both needItems and
// needPayloads under a single p.mu.Lock(), returning a slice aligned with
// needItems (nil elements on miss). Returns nil immediately without locking
// when the cache is empty.
func (p *followerColdPrefetcher) takeBatch(
	needItems []queue.ItemKey,
	needPayloads map[queue.ItemKey]struct{},
	restoreGen uint64,
) []*prefetchedColdClaim {
	if p.entryCount.Load() == 0 || len(needItems) == 0 || len(needPayloads) == 0 {
		return nil
	}
	var hits []*prefetchedColdClaim
	var staleRejects uint64
	p.mu.Lock()
	if len(p.entries) > 0 {
		for i, k := range needItems {
			if _, wantPayload := needPayloads[k]; !wantPayload {
				continue
			}
			n, ok := p.entries[k]
			if !ok {
				continue
			}
			delete(p.entries, k)
			p.unlinkLocked(n)
			if n.restoreGen != restoreGen {
				staleRejects++
				continue
			}
			if hits == nil {
				hits = make([]*prefetchedColdClaim, len(needItems))
			}
			hits[i] = n
		}
		p.entryCount.Store(int64(len(p.entries)))
	}
	p.mu.Unlock()
	if staleRejects > 0 {
		p.cacheRejects.Add(staleRejects)
	}
	return hits
}

func (p *followerColdPrefetcher) putBatch(items []*prefetchedColdClaim, expectedClearGen, expectedRestoreGen uint64) {
	if len(items) == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.clearGen != expectedClearGen || p.tbl.restoreGen.Load() != expectedRestoreGen || p.tbl.ptrOwnerSeq.Load()&1 != 0 {
		return
	}
	if p.entries == nil {
		p.entries = make(map[queue.ItemKey]*prefetchedColdClaim, min(len(items), p.maxEntries))
	}
	for _, item := range items {
		if item.sizeBytes > p.maxBytes {
			continue
		}
		if old, exists := p.entries[item.key]; exists {
			delete(p.entries, item.key)
			p.unlinkLocked(old)
		}
		for len(p.entries) > 0 && (len(p.entries) >= p.maxEntries || p.usedBytes+item.sizeBytes > p.maxBytes) {
			victim := p.head
			if victim == nil {
				break
			}
			delete(p.entries, victim.key)
			p.unlinkLocked(victim)
			p.cacheEvictions.Add(1)
		}
		if len(p.entries) >= p.maxEntries || p.usedBytes+item.sizeBytes > p.maxBytes {
			continue
		}
		p.entries[item.key] = item
		p.appendTailLocked(item)
		p.prefetchedItems.Add(1)
	}
	p.entryCount.Store(int64(len(p.entries)))
}

func (p *followerColdPrefetcher) beginPass() (ok bool, closed bool) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return false, true
	}
	// Consume wakeQueued atomically with setting p.active under p.mu so
	// drain() can never observe wakeQueued == false && active == false between
	// wake() and pass execution.
	if !p.wakeQueued.Swap(false) {
		p.mu.Unlock()
		return false, false
	}
	p.active = true
	p.mu.Unlock()
	return true, false
}

func (p *followerColdPrefetcher) finishPass() {
	p.mu.Lock()
	p.active = false
	if !p.wakeQueued.Load() || p.closed {
		p.idleCond.Broadcast()
	}
	p.mu.Unlock()
}

func (p *followerColdPrefetcher) run() {
	defer p.wg.Done()
	for {
		ok, closed := p.beginPass()
		if closed {
			return
		}
		if ok {
			p.runPass()
			continue
		}
		select {
		case <-p.stopCh:
			return
		case <-p.wakeCh:
		}
	}
}

func (p *followerColdPrefetcher) runPass() {
	reWake := false
	defer func() {
		// Re-wake BEFORE finishPass so DrainFollowerPrefetch() waits for
		// continuation chunks when the 256 KiB scan copy cap splits a window.
		if reWake {
			p.wake()
		}
		p.finishPass()
	}()
	t := p.tbl
	if t == nil || t.cold == nil || t.coldIdx == nil || t.closed.Load() {
		return
	}
	// Bail immediately while RestoreFromCheckpoint or pointer ownership
	// transitions are in progress (ptrOwnerSeq odd).
	if t.ptrOwnerSeq.Load()&1 != 0 || t.coldItemCount.Load() <= 0 {
		return
	}
	p.passes.Add(1)

	restoreGen := t.restoreGen.Load()
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	lastScanned := p.lastScannedLSN
	clearGen := p.clearGen
	p.mu.Unlock()

	// Pre-allocate scratch buffers strictly OFF t.omu.Lock() so append never
	// allocates or grows inside the overlay mutex.
	if cap(p.scanBuf) < maxFollowerPrefetchScanCopyBytes {
		p.scanBuf = make([]byte, 0, maxFollowerPrefetchScanCopyBytes)
	} else {
		p.scanBuf = p.scanBuf[:0]
	}
	if cap(p.scanRanges) < 64 {
		p.scanRanges = make([]followerPrefetchScanRange, 0, 64)
	} else {
		p.scanRanges = p.scanRanges[:0]
	}
	newMaxLSN := lastScanned
	hitCopyCap := false
	var headLSN uint64
	scanned := 0

	// 1. Scan forward from t.overlayHead under t.omu.Lock(), copying only
	//    committed, replicated (non-caller) records that contain >= 1
	//    non-finalize OpClaim into our own reusable scratch buffer so we NEVER
	//    alias overlayBufPool memory after releasing t.omu.
	t.omu.Lock()
	if t.overlayHead != nil {
		headLSN = t.overlayHead.lsn
		if headLSN == p.saturatedHeadLSN.Load() {
			t.omu.Unlock()
			return
		}
	}
	committed := t.committed.Load()
	for r := t.overlayHead; r != nil && r.lsn <= committed && scanned < maxFollowerPrefetchLookaheadRecs; r = r.next {
		scanned++
		if r.lsn <= lastScanned {
			continue
		}
		if r.hasCaller || !r.hasClaim || len(r.payload) == 0 {
			if r.lsn > newMaxLSN {
				newMaxLSN = r.lsn
			}
			continue
		}
		if len(r.payload) > maxFollowerPrefetchScanCopyBytes {
			if r.lsn > newMaxLSN {
				newMaxLSN = r.lsn
			}
			continue
		}
		if len(p.scanBuf)+len(r.payload) > maxFollowerPrefetchScanCopyBytes {
			// Stop advancing newMaxLSN here and re-wake on exit so the rest of
			// the lookahead window is prefetched immediately.
			hitCopyCap = true
			break
		}
		start := len(p.scanBuf)
		p.scanBuf = append(p.scanBuf, r.payload...)
		p.scanRanges = append(p.scanRanges, followerPrefetchScanRange{start: start, end: len(p.scanBuf)})
		if r.lsn > newMaxLSN {
			newMaxLSN = r.lsn
		}
	}
	t.omu.Unlock()

	if t.closed.Load() || t.restoreGen.Load() != restoreGen || t.ptrOwnerSeq.Load()&1 != 0 {
		return
	}

	// Advance lastScannedLSN and saturatedHeadLSN only if clear() and restore
	// have not invalidated this scan.
	saturated := scanned == maxFollowerPrefetchLookaheadRecs && !hitCopyCap && headLSN != 0
	p.mu.Lock()
	if !p.closed && p.clearGen == clearGen && t.restoreGen.Load() == restoreGen && t.ptrOwnerSeq.Load()&1 == 0 {
		if newMaxLSN > p.lastScannedLSN {
			p.lastScannedLSN = newMaxLSN
		}
		if saturated {
			p.saturatedHeadLSN.Store(headLSN)
		} else {
			p.saturatedHeadLSN.Store(0)
		}
	}
	p.mu.Unlock()

	if hitCopyCap && newMaxLSN > lastScanned {
		reWake = true
	}

	if len(p.scanRanges) == 0 {
		return
	}

	// 2. Decode copied payloads off t.omu and deduplicate candidate cold
	//    OpClaim keys.
	p.candBuf = p.candBuf[:0]
	if p.candSeen == nil {
		p.candSeen = make(map[queue.ItemKey]struct{}, 64)
	} else {
		clear(p.candSeen)
	}
	for _, rng := range p.scanRanges {
		muts, err := DecodeMutations(p.decodeBuf[:0], p.scanBuf[rng.start:rng.end])
		if err != nil {
			continue
		}
		p.decodeBuf = muts
		for i := range muts {
			m := &muts[i]
			if m.Op != OpClaim {
				continue
			}
			if queue.IsFinalizePointer(m.Pointer) || m.Flags&queue.ItemFlagFinalize != 0 {
				continue
			}
			if _, dup := p.candSeen[m.ItemIDHash]; dup {
				continue
			}
			p.candSeen[m.ItemIDHash] = struct{}{}
			p.candBuf = append(p.candBuf, followerPrefetchCandidate{
				key: m.ItemIDHash,
				ptr: m.Pointer,
			})
		}
		clear(muts)
	}
	if len(p.candBuf) == 0 {
		return
	}

	// 3. Filter candidates strictly off t.omu:
	//    (a) lock-free Bloom filter in-place,
	//    (b) single batched cache membership check under one p.mu.Lock(),
	//    (c) unnested hot/L0/inProg checks for remaining candidates.
	filtered := p.candBuf[:0]
	for _, c := range p.candBuf {
		if t.coldItemBloomMayContain(c.key) {
			filtered = append(filtered, c)
		}
	}
	if len(filtered) == 0 {
		return
	}

	p.mu.Lock()
	if p.closed || p.clearGen != clearGen {
		p.mu.Unlock()
		return
	}
	uncached := filtered[:0]
	if len(p.entries) == 0 {
		uncached = filtered
	} else {
		for _, c := range filtered {
			if _, cached := p.entries[c.key]; !cached {
				uncached = append(uncached, c)
			}
		}
	}
	p.mu.Unlock()
	if len(uncached) == 0 {
		return
	}

	p.batchKeys = p.batchKeys[:0]
	for _, c := range uncached {
		if t.closed.Load() || t.restoreGen.Load() != restoreGen || t.ptrOwnerSeq.Load()&1 != 0 || t.coldItemCount.Load() <= 0 {
			return
		}
		st := t.stripeOf(c.ptr)
		st.mu.Lock()
		ps := st.ptrs[c.ptr]
		inHot := ps != nil && ps.hw.HasID(c.key)
		st.mu.Unlock()
		if inHot {
			continue
		}
		if t.l0.Has(c.key) {
			continue
		}
		if _, inProg := t.inProg.Get(c.key); inProg {
			continue
		}
		p.batchKeys = append(p.batchKeys, c.key)
	}
	if len(p.batchKeys) == 0 {
		return
	}

	// 4. Resolve cold candidates in bounded chunks completely off runApplier,
	//    cmu, and coldGateMu.
	for start := 0; start < len(p.batchKeys); start += maxFollowerPrefetchBatchKeys {
		if t.closed.Load() || t.restoreGen.Load() != restoreGen || t.ptrOwnerSeq.Load()&1 != 0 || t.coldItemCount.Load() <= 0 {
			return
		}
		end := min(start+maxFollowerPrefetchBatchKeys, len(p.batchKeys))
		chunk := p.batchKeys[start:end]

		// Sample coldPrefetchGen BEFORE querying ColdIndex so any subsequent
		// delete-mask release, aborted-epoch prune, or tombstone GC bumps
		// coldPrefetchGen past invalGen and prevents zombie cache hits.
		invalGen := t.coldPrefetchGen.Load()
		maxValid, aborted := t.coldIdxReadState()
		lookedUp, err := t.lookupLiveColdItemsBatchAt(chunk, maxValid, aborted, false)
		if err != nil {
			return
		}

		items := make(map[queue.ItemKey]applyColdItemView, len(chunk))
		payloadKeys := make([]queue.ItemKey, 0, len(chunk))
		for i, k := range chunk {
			if !lookedUp[i].found {
				continue
			}
			items[k] = applyColdItemView{
				entry: lookedUp[i].entry,
				ptr:   lookedUp[i].ptr,
				found: true,
			}
			payloadKeys = append(payloadKeys, k)
		}
		if len(payloadKeys) == 0 {
			continue
		}

		if err := t.hydrateColdItemPayloadsOffLock(items, payloadKeys, maxValid, aborted, false); err != nil {
			return
		}
		if t.closed.Load() || t.restoreGen.Load() != restoreGen || t.ptrOwnerSeq.Load()&1 != 0 {
			return
		}
		if t.coldPrefetchGen.Load() != invalGen {
			// Only coldPrefetchGen changed mid-chunk (e.g. background delete
			// drain or tombstone GC): discard this chunk and continue to the
			// next chunk, which re-samples a fresh invalGen.
			continue
		}

		ready := make([]*prefetchedColdClaim, 0, len(payloadKeys))
		for _, k := range payloadKeys {
			iv := items[k]
			if !iv.found || !iv.hasPayload {
				continue
			}
			sizeBytes := int64(prefetchedColdClaimOverhead) +
				int64(len(iv.itemID)) +
				int64(len(iv.constraintKeys)) +
				int64(len(iv.payload))
			ready = append(ready, &prefetchedColdClaim{
				key:            k,
				entry:          iv.entry,
				ptr:            iv.ptr,
				itemID:         iv.itemID,
				constraintKeys: iv.constraintKeys,
				payload:        iv.payload,
				restoreGen:     restoreGen,
				invalGen:       invalGen,
				sizeBytes:      sizeBytes,
			})
		}
		p.putBatch(ready, clearGen, restoreGen)
	}
}

func (p *followerColdPrefetcher) drain() {
	p.mu.Lock()
	for !p.closed && (p.wakeQueued.Load() || p.active) {
		p.idleCond.Wait()
	}
	for p.active {
		p.idleCond.Wait()
	}
	p.mu.Unlock()
}

// beginStop signals the prefetcher to exit and discards cached entries without
// blocking. Callers must pair it with waitStopped strictly off Table locks.
func (p *followerColdPrefetcher) beginStop() {
	p.closedAtomic.Store(true)
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	p.wakeQueued.Store(false)
	p.clearLocked()
	p.idleCond.Broadcast()
	close(p.stopCh)
	p.mu.Unlock()
}

func (p *followerColdPrefetcher) waitStopped() {
	p.wg.Wait()
}

func (p *followerColdPrefetcher) stats() (entries int, usedBytes int64) {
	p.mu.Lock()
	entries = len(p.entries)
	usedBytes = p.usedBytes
	p.mu.Unlock()
	return entries, usedBytes
}

// maybeWakeFollowerPrefetch wakes the background follower cold OpClaim
// prefetcher when cold items exist and at least one committed replicated
// OpClaim is pending ahead of appliedLSN. Strictly lock-free on all paths
// (zero overhead on primaries, hot-only shards, and saturated lookahead windows).
func (t *Table) maybeWakeFollowerPrefetch() {
	pf := t.followerPrefetch
	if pf == nil || t.coldItemCount.Load() <= 0 || t.closed.Load() {
		return
	}
	maxClaim := t.maxReplicatedClaimLSN.Load()
	if maxClaim == 0 {
		return
	}
	applied := t.appliedLSN.Load()
	if maxClaim <= applied || t.committed.Load() <= applied {
		return
	}
	if sat := pf.saturatedHeadLSN.Load(); sat != 0 && applied < sat {
		return
	}
	pf.wake()
}

// DrainFollowerPrefetch waits until any pending or in-flight follower cold
// OpClaim prefetch pass has completed (or the Table is closed). No-op when the
// background prefetcher is inactive. Callers must not hold any Table lock.
func (t *Table) DrainFollowerPrefetch() {
	if t == nil || t.followerPrefetch == nil {
		return
	}
	t.followerPrefetch.drain()
}
