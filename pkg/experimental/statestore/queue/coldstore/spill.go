package coldstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

var errSpillBudgetExhausted = errors.New("coldstore: node spill pool budget exhausted")

const (
	// StreamKindImmediate is the mixed immediate spill stream sorted by (QueueID, AtMS, ItemKey).
	StreamKindImmediate coldlog.StreamKind = 1
	// StreamKindFutureOverflow is the coarse overflow stream for future buckets
	// beyond the MaxOpenFutureBuckets - 1 nearest dedicated future streams.
	StreamKindFutureOverflow coldlog.StreamKind = 99
	// StreamKindFutureBase is the base stream kind for future time-bucket streams.
	StreamKindFutureBase coldlog.StreamKind = 100
	futureStreamMod      uint64             = 8192
	// StreamKindHeavyBase is the base stream kind for dedicated heavy-pointer FIFO streams.
	StreamKindHeavyBase coldlog.StreamKind = 10000
	maxHeavyStreamSlots uint64             = 50000

	// Per-entry fixed record overhead accounted against SpillPool chunk capacity
	// so zero-length payloads cannot grow buffered entry slices unboundedly.
	spillEntryOverhead = coldlog.RecordHeaderSize + RecordMetaLen
)

type streamClass uint8

const (
	streamClassImmediate streamClass = 1
	streamClassFuture    streamClass = 2
	streamClassHeavy     streamClass = 3
)

// SpillEntry is one logical queue item submitted to the cold store.
type SpillEntry struct {
	QueueID     uint64
	AtMS        int64
	ItemKey     queue.ItemKey
	EnqueueSeq  uint64
	MutSeq      uint64
	WALSeq      uint64
	Attempt     uint16
	Flags       uint16
	EncodedLen  uint32
	GroupIDHash uint64
	Payload     []byte
}

// ColdItem is a persisted cold queue item with its replica-local coldlog PayloadRef.
type ColdItem struct {
	QueueID     uint64
	AtMS        int64
	ItemKey     queue.ItemKey
	EnqueueSeq  uint64
	WALSeq      uint64
	Attempt     uint16
	Flags       uint16
	EncodedLen  uint32
	GroupIDHash uint64
	Ref         coldlog.PayloadRef
}

type bufferedSpillEntry struct {
	queueID     uint64
	atMS        int64
	itemKey     queue.ItemKey
	enqueueSeq  uint64
	walSeq      uint64
	gen         uint64
	attempt     uint16
	flags       uint16
	encodedLen  uint32
	groupIDHash uint64
	payloadOff  int
	payloadLen  int
}

type streamBuffer struct {
	class          streamClass
	kind           coldlog.StreamKind
	bucket         int64
	queueID        uint64
	chunk          []byte
	usedBytes      int
	accountedBytes int
	entries        []bufferedSpillEntry
	queues         map[uint64]struct{}
	minWALSeq      uint64
	openedAt       time.Duration
}

// spillPool bounds total in-memory spill buffer bytes across immediate, future,
// and dedicated heavy-pointer streams. All access is serialized by Store.writeMu.
type spillPool struct {
	maxTotalBytes int64
	chunkBytes    int
	immChunkBytes int
	inUseBytes    int64
	cachedBytes   int64
	peakBytes     int64
	free          map[int][][]byte
	nodeBudget    *atomic.Int64
	nodeMaxBytes  int64
}

func newSpillPool(maxTotalBytes int64, chunkBytes int) *spillPool {
	return newSpillPoolWithBudget(maxTotalBytes, chunkBytes, nil, 0)
}

func newSpillPoolWithBudget(maxTotalBytes int64, chunkBytes int, nodeBudget *atomic.Int64, nodeMaxBytes int64) *spillPool {
	immChunk := chunkBytes
	const targetImmChunk = 4 << 20
	if maxTotalBytes >= int64(chunkBytes)*4 && immChunk < targetImmChunk {
		cand := int(maxTotalBytes / 4)
		if cand > targetImmChunk {
			cand = targetImmChunk
		}
		if cand > immChunk {
			immChunk = cand
		}
	}
	if nodeBudget != nil && nodeMaxBytes <= 0 {
		nodeMaxBytes = maxTotalBytes
	}
	return &spillPool{
		maxTotalBytes: maxTotalBytes,
		chunkBytes:    chunkBytes,
		immChunkBytes: immChunk,
		free:          make(map[int][][]byte, 2),
		nodeBudget:    nodeBudget,
		nodeMaxBytes:  nodeMaxBytes,
	}
}

func (p *spillPool) tryReserveNode(size int64) bool {
	if p.nodeBudget == nil {
		return true
	}
	for {
		cur := p.nodeBudget.Load()
		if cur+size > p.nodeMaxBytes {
			return false
		}
		if p.nodeBudget.CompareAndSwap(cur, cur+size) {
			return true
		}
	}
}

func (p *spillPool) releaseNode(size int64) {
	if p.nodeBudget == nil || size <= 0 {
		return
	}
	p.nodeBudget.Add(-size)
}

func (p *spillPool) sizeForClass(class streamClass) int {
	if class == streamClassImmediate {
		return p.immChunkBytes
	}
	return p.chunkBytes
}

func (p *spillPool) canAcquire(size int) bool {
	if p.inUseBytes+int64(size) > p.maxTotalBytes {
		return false
	}
	if p.nodeBudget != nil && len(p.free[size]) == 0 {
		if p.nodeBudget.Load()-p.cachedBytes+int64(size) > p.nodeMaxBytes {
			return false
		}
	}
	return true
}

func (p *spillPool) acquire(size int) ([]byte, bool) {
	if p.inUseBytes+int64(size) > p.maxTotalBytes {
		return nil, false
	}
	var chunk []byte
	if list := p.free[size]; len(list) > 0 {
		n := len(list)
		chunk = list[n-1]
		list[n-1] = nil
		p.free[size] = list[:n-1]
		p.cachedBytes -= int64(size)
	} else {
		// Evict idle chunks to keep total retained memory within local and node limits.
		available := p.maxTotalBytes - p.inUseBytes - int64(size)
		if p.cachedBytes > available {
			var evicted int64
			for sz, chunks := range p.free {
				for p.cachedBytes > available && len(chunks) > 0 {
					i := len(chunks) - 1
					chunks[i] = nil
					chunks = chunks[:i]
					p.cachedBytes -= int64(sz)
					evicted += int64(sz)
				}
				p.free[sz] = chunks
				if p.cachedBytes <= available {
					break
				}
			}
			p.releaseNode(evicted)
		}
		if !p.tryReserveNode(int64(size)) {
			if p.cachedBytes > 0 {
				p.ShrinkIdle()
			}
			if !p.tryReserveNode(int64(size)) {
				return nil, false
			}
		}
		chunk = make([]byte, size)
	}
	p.inUseBytes += int64(size)
	if p.inUseBytes > p.peakBytes {
		p.peakBytes = p.inUseBytes
	}
	assertInvariant(p.inUseBytes <= p.maxTotalBytes, "spillPool exceeded MaxTotalBytes")
	return chunk, true
}

func (p *spillPool) release(chunk []byte) {
	if chunk == nil {
		return
	}
	sz := len(chunk)
	assertInvariant(p.inUseBytes >= int64(sz), "spillPool inUseBytes underflow")
	p.inUseBytes -= int64(sz)
	if cap(chunk) == sz {
		p.cachedBytes += int64(sz)
		p.free[sz] = append(p.free[sz], chunk[:sz])
	} else {
		p.releaseNode(int64(sz))
	}
}

// ShrinkIdle releases all idle cached free-list buffers back to the Go runtime
// and decrements the optional node-wide budget counter. Returns bytes freed.
func (p *spillPool) ShrinkIdle() int64 {
	var freed int64
	for sz, chunks := range p.free {
		for i := range chunks {
			chunks[i] = nil
			freed += int64(sz)
		}
		delete(p.free, sz)
	}
	p.cachedBytes = 0
	p.releaseNode(freed)
	return freed
}

// ShrinkSpillPool releases idle cached spill buffers back to GC and returns
// the number of bytes freed.
func (s *Store) ShrinkSpillPool() int64 {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	freed := s.pool.ShrinkIdle()
	s.statsSpillPoolCached.Store(s.pool.cachedBytes)
	return freed
}

func floorDivInt64(a, b int64) int64 {
	q := a / b
	r := a % b
	if r < 0 {
		q--
	}
	return q
}

func (s *Store) futureStreamKindForBucket(bucket, baseBucket int64) coldlog.StreamKind {
	dedicatedSlots := s.cfg.MaxOpenFutureBuckets - 1
	if dedicatedSlots <= 0 {
		return StreamKindFutureOverflow
	}
	if uint64(dedicatedSlots) > futureStreamMod {
		dedicatedSlots = int(futureStreamMod)
	}
	if bucket >= baseBucket && uint64(bucket-baseBucket) < uint64(dedicatedSlots) {
		mod := uint64(bucket) % uint64(dedicatedSlots)
		return StreamKindFutureBase + coldlog.StreamKind(mod)
	}
	return StreamKindFutureOverflow
}

func (s *Store) classifyAndAccountWriteLocked(entry *SpillEntry) (streamClass, coldlog.StreamKind, int64) {
	logicalBytes := int64(len(entry.Payload))
	if logicalBytes == 0 && entry.EncodedLen > 0 {
		logicalBytes = int64(entry.EncodedLen)
	}

	s.metaMu.Lock()
	backlog := s.queueBacklogBytes[entry.QueueID] + logicalBytes
	if backlog > 0 {
		s.queueBacklogBytes[entry.QueueID] = backlog
	}
	heavyKind, heavy := s.heavyKindByQueue[entry.QueueID]
	if !heavy && backlog >= s.cfg.HeavyPointerThresholdBytes {
		maxSlots := uint64(s.cfg.MaxOpenHeavyStreams)
		if maxSlots == 0 || maxSlots > maxHeavyStreamSlots {
			maxSlots = maxHeavyStreamSlots
		}
		slot := s.nextHeavySlot % maxSlots
		s.nextHeavySlot++
		heavyKind = StreamKindHeavyBase + coldlog.StreamKind(slot)
		heavy = true
		s.heavyKindByQueue[entry.QueueID] = heavyKind
		s.statsHeavyPromotions.Add(1)
	}
	s.metaMu.Unlock()
	// when every heavy stream is in use, more heavy queues share the time based
	// streams.  opening one more would flush the buffer of another queue after
	// one or two items, and each claim would then read many small runs.
	if heavy && (s.heavyBufs[entry.QueueID] != nil || len(s.heavyBufs) < s.cfg.MaxOpenHeavyStreams) {
		return streamClassHeavy, heavyKind, 0
	}

	nowMS := s.clock.NowMS()
	if entry.AtMS > nowMS && uint64(entry.AtMS)-uint64(nowMS) > uint64(s.cfg.DirectColdLeadMS) {
		bucket := floorDivInt64(entry.AtMS, s.cfg.FutureBucketMS)
		var leadEndMS int64
		if nowMS > math.MaxInt64-s.cfg.DirectColdLeadMS {
			leadEndMS = math.MaxInt64
		} else {
			leadEndMS = nowMS + s.cfg.DirectColdLeadMS
		}
		baseBucket := floorDivInt64(leadEndMS, s.cfg.FutureBucketMS)
		return streamClassFuture, s.futureStreamKindForBucket(bucket, baseBucket), bucket
	}
	return streamClassImmediate, StreamKindImmediate, 0
}

func (s *Store) ensureSpillChunkWriteLocked(ctx context.Context, size int) ([]byte, error) {
	for {
		if chunk, ok := s.pool.acquire(size); ok {
			s.statsSpillPoolInUse.Store(s.pool.inUseBytes)
			s.statsSpillPoolCached.Store(s.pool.cachedBytes)
			s.statsSpillPoolPeak.Store(s.pool.peakBytes)
			return chunk, nil
		}
		victim := s.selectEvictionVictimWriteLocked(0)
		if victim == nil {
			if s.pool.nodeBudget != nil {
				return nil, errSpillBudgetExhausted
			}
			return nil, fmt.Errorf("%w: spill pool exhausted with no active buffer", ErrInvalidConfig)
		}
		if err := s.flushStreamBufferWriteLocked(ctx, victim); err != nil {
			return nil, err
		}
	}
}

func (s *Store) selectEvictionVictimWriteLocked(filterClass streamClass) *streamBuffer {
	var victim *streamBuffer
	consider := func(sb *streamBuffer) {
		if sb == nil || sb.chunk == nil {
			return
		}
		if victim == nil || sb.accountedBytes > victim.accountedBytes || (sb.accountedBytes == victim.accountedBytes && sb.openedAt < victim.openedAt) {
			victim = sb
		}
	}
	if filterClass == 0 || filterClass == streamClassImmediate {
		consider(s.immBuf)
	}
	if filterClass == 0 || filterClass == streamClassHeavy {
		for _, sb := range s.heavyBufs {
			consider(sb)
		}
	}
	if filterClass == 0 || filterClass == streamClassFuture {
		for _, sb := range s.futureBufs {
			consider(sb)
		}
	}
	return victim
}

func (s *Store) getOrCreateStreamBufferWriteLocked(ctx context.Context, class streamClass, kind coldlog.StreamKind, bucket int64, queueID uint64) (*streamBuffer, error) {
	switch class {
	case streamClassImmediate:
		if s.immBuf != nil && s.immBuf.chunk != nil {
			return s.immBuf, nil
		}
		chunk, err := s.ensureSpillChunkWriteLocked(ctx, s.pool.sizeForClass(streamClassImmediate))
		if err != nil {
			return nil, err
		}
		s.immBuf = &streamBuffer{
			class:    streamClassImmediate,
			kind:     StreamKindImmediate,
			chunk:    chunk,
			queues:   make(map[uint64]struct{}),
			openedAt: s.clock.MonoNow(),
		}
		return s.immBuf, nil

	case streamClassFuture:
		if sb, ok := s.futureBufs[kind]; ok && sb.chunk != nil {
			return sb, nil
		}
		if len(s.futureBufs) >= s.cfg.MaxOpenFutureBuckets {
			if victim := s.selectEvictionVictimWriteLocked(streamClassFuture); victim != nil {
				if err := s.flushStreamBufferWriteLocked(ctx, victim); err != nil {
					return nil, err
				}
			}
		}
		chunk, err := s.ensureSpillChunkWriteLocked(ctx, s.pool.sizeForClass(streamClassFuture))
		if err != nil {
			return nil, err
		}
		sb := &streamBuffer{
			class:    streamClassFuture,
			kind:     kind,
			bucket:   bucket,
			chunk:    chunk,
			queues:   make(map[uint64]struct{}),
			openedAt: s.clock.MonoNow(),
		}
		s.futureBufs[kind] = sb
		return sb, nil

	case streamClassHeavy:
		if sb, ok := s.heavyBufs[queueID]; ok && sb.chunk != nil {
			return sb, nil
		}
		if len(s.heavyBufs) >= s.cfg.MaxOpenHeavyStreams {
			if victim := s.selectEvictionVictimWriteLocked(streamClassHeavy); victim != nil {
				if err := s.flushStreamBufferWriteLocked(ctx, victim); err != nil {
					return nil, err
				}
			}
		}
		size := s.pool.sizeForClass(streamClassHeavy)
		// keep one normal chunk available for each other heavy queue.
		// larger sorted runs reduce the pages a claim must read.
		const target = 2 << 20
		remaining := s.cfg.MaxOpenHeavyStreams - len(s.heavyBufs) - 1
		if size == DefaultSpillChunkBytes && s.pool.canAcquire(target) &&
			int64(remaining) <= (s.pool.maxTotalBytes-s.pool.inUseBytes-target)/int64(size) {
			size = target
		}
		chunk, err := s.ensureSpillChunkWriteLocked(ctx, size)
		if err != nil {
			return nil, err
		}
		sb := &streamBuffer{
			class:    streamClassHeavy,
			kind:     kind,
			queueID:  queueID,
			chunk:    chunk,
			queues:   make(map[uint64]struct{}),
			openedAt: s.clock.MonoNow(),
		}
		s.heavyBufs[queueID] = sb
		return sb, nil
	default:
		return nil, fmt.Errorf("%w: unknown stream class %d", ErrInvalidEntry, class)
	}
}

func (s *Store) removeStreamBufferRefWriteLocked(sb *streamBuffer) {
	switch sb.class {
	case streamClassImmediate:
		if s.immBuf == sb {
			s.immBuf = nil
		}
	case streamClassFuture:
		if cur, ok := s.futureBufs[sb.kind]; ok && cur == sb {
			delete(s.futureBufs, sb.kind)
		}
	case streamClassHeavy:
		if cur, ok := s.heavyBufs[sb.queueID]; ok && cur == sb {
			delete(s.heavyBufs, sb.queueID)
		}
	}
}

func (s *Store) recomputeMinSpillWALSeqWriteLocked() uint64 {
	var minSeq uint64
	check := func(sb *streamBuffer) {
		if sb == nil || sb.minWALSeq == 0 {
			return
		}
		if minSeq == 0 || sb.minWALSeq < minSeq {
			minSeq = sb.minWALSeq
		}
	}
	check(s.immBuf)
	for _, sb := range s.futureBufs {
		check(sb)
	}
	for _, sb := range s.heavyBufs {
		check(sb)
	}
	s.minSpillWALSeq.Store(minSeq)
	return minSeq
}

func (s *Store) totalBufferedSpillEntriesWriteLocked() int {
	total := 0
	if s.immBuf != nil {
		total += len(s.immBuf.entries)
	}
	for _, sb := range s.futureBufs {
		total += len(sb.entries)
	}
	for _, sb := range s.heavyBufs {
		total += len(sb.entries)
	}
	return total
}

func compareBufferedEntries(a, b bufferedSpillEntry) int {
	if a.queueID < b.queueID {
		return -1
	}
	if a.queueID > b.queueID {
		return 1
	}
	if a.atMS < b.atMS {
		return -1
	}
	if a.atMS > b.atMS {
		return 1
	}
	if cmp := bytes.Compare(a.itemKey[:], b.itemKey[:]); cmp != 0 {
		return cmp
	}
	if a.enqueueSeq < b.enqueueSeq {
		return -1
	}
	if a.enqueueSeq > b.enqueueSeq {
		return 1
	}
	return 0
}

// flushStreamBufferWriteLocked sorts sb's entries into delivery order, appends
// surviving entries to coldlog, inserts them into pendingDelta and coldItemBloom,
// and immediately returns sb's chunk to SpillPool.
// Caller holds s.writeMu.
func (s *Store) flushStreamBufferWriteLocked(ctx context.Context, sb *streamBuffer) error {
	if sb == nil || sb.chunk == nil {
		return nil
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}

	if len(sb.entries) == 0 {
		s.pool.release(sb.chunk)
		sb.chunk = nil
		s.removeStreamBufferRefWriteLocked(sb)
		s.statsSpillPoolInUse.Store(s.pool.inUseBytes)
		s.statsSpillPoolCached.Store(s.pool.cachedBytes)
		s.recomputeMinSpillWALSeqWriteLocked()
		return nil
	}

	// Filter out any entries deleted, canceled, or superseded by a newer
	// buffered generation (in this or another streamBuffer), then sort the live
	// copy without mutating sb.entries in place so callers can roll back cleanly.
	s.metaMu.Lock()
	live := make([]bufferedSpillEntry, 0, len(sb.entries))
	for _, e := range sb.entries {
		if s.isCanceledMetaLocked(e.queueID, e.groupIDHash, e.enqueueSeq, e.flags) {
			continue
		}
		ek := exactKey{queueID: e.queueID, itemKey: e.itemKey, enqueueSeq: e.enqueueSeq}
		if s.bufferedLiveGen[ek] != e.gen {
			continue
		}
		live = append(live, e)
	}
	s.metaMu.Unlock()

	// Sort into exact delivery order: (QueueID, AtMS, ItemKey) for immediate/future,
	// and (AtMS, ItemKey) for dedicated heavy-pointer streams (all same QueueID).
	slices.SortFunc(live, compareBufferedEntries)

	var (
		writtenItems []ColdItem
		writtenGens  []uint64
		writtenBytes uint64
		metaBuf      [RecordMetaLen]byte
	)
	if len(live) > 0 {
		writtenItems = make([]ColdItem, 0, len(live))
		writtenGens = make([]uint64, 0, len(live))
		for _, e := range live {
			payload := sb.chunk[e.payloadOff : e.payloadOff+e.payloadLen]
			recMeta := EncodeRecordMeta(&metaBuf, e.queueID, e.itemKey, e.enqueueSeq)
			ref, err := s.coldlog.Append(sb.kind, e.walSeq, 0, recMeta, payload)
			if err != nil {
				return err
			}
			encLen := e.encodedLen
			if encLen == 0 {
				encLen = uint32(len(payload))
			}
			writtenItems = append(writtenItems, ColdItem{
				QueueID:     e.queueID,
				AtMS:        e.atMS,
				ItemKey:     e.itemKey,
				EnqueueSeq:  e.enqueueSeq,
				WALSeq:      e.walSeq,
				Attempt:     e.attempt,
				Flags:       e.flags,
				EncodedLen:  encLen,
				GroupIDHash: e.groupIDHash,
				Ref:         ref,
			})
			writtenGens = append(writtenGens, e.gen)
			writtenBytes += uint64(len(payload))
		}
	}

	// Release buffer references under writeMu before publishing into pendingDelta
	// and retiring flushed buffered entries in one atomic metaMu critical section
	// so concurrent deletes or re-puts cannot observe a torn window or drop entries.
	flushedEntries := sb.entries
	nowMono := s.clock.MonoNow()
	s.pool.release(sb.chunk)
	sb.chunk = nil
	sb.entries = nil
	sb.usedBytes = 0
	sb.accountedBytes = 0
	sb.minWALSeq = 0
	s.removeStreamBufferRefWriteLocked(sb)
	s.statsSpillPoolInUse.Store(s.pool.inUseBytes)
	s.statsSpillPoolCached.Store(s.pool.cachedBytes)
	remaining := s.totalBufferedSpillEntriesWriteLocked()

	s.metaMu.Lock()
	if len(writtenItems) > 0 {
		s.insertPendingItemsMetaLocked(sb.kind, writtenItems, writtenGens, nowMono)
	}
	for _, e := range flushedEntries {
		ek := exactKey{queueID: e.queueID, itemKey: e.itemKey, enqueueSeq: e.enqueueSeq}
		if s.bufferedLiveGen[ek] == e.gen {
			if s.isCanceledMetaLocked(e.queueID, e.groupIDHash, e.enqueueSeq, e.flags) {
				s.decBacklogMetaLocked(e.queueID, e.encodedLen)
			}
			s.removeBufferedItemMetaLocked(ek, e.atMS)
		}
	}
	if remaining == 0 && len(s.bufferedItems) == 0 {
		clear(s.bufferedItems)
		clear(s.bufferedLiveGen)
		clear(s.bufferedByQueue)
		clear(s.bufferedByGroup)
		clear(s.bufferedCountByItem)
		clear(s.bufferedCountByQueue)
		clear(s.bufferedOrderDups)
	}
	s.bufferedSpillCount = len(s.bufferedItems)
	// Evict zero-backlog heavy queue mapping once its buffer is flushed and idle.
	if sb.class == streamClassHeavy && s.queueBacklogBytes[sb.queueID] <= 0 {
		delete(s.queueBacklogBytes, sb.queueID)
		delete(s.heavyKindByQueue, sb.queueID)
	}
	s.metaMu.Unlock()
	s.recomputeMinSpillWALSeqWriteLocked()

	s.statsSpillFlushes.Add(1)
	switch sb.class {
	case streamClassImmediate:
		s.statsImmediateSpillBytes.Add(writtenBytes)
	case streamClassFuture:
		s.statsFutureSpillBytes.Add(writtenBytes)
	case streamClassHeavy:
		s.statsHeavySpillBytes.Add(writtenBytes)
	}
	return nil
}

// each enqueue sequence counts once.  deleting one version must
// leave the other versions visible to LookupByItemKey.
type bufferedItemKey struct {
	queueID uint64
	itemKey queue.ItemKey
}

func (s *Store) insertBufferedItemMetaLocked(ek exactKey, okKey orderKey, cp *ColdItem, gen uint64) {
	qMap := s.bufferedByQueue[ek.queueID]
	if qMap == nil {
		qMap = make(map[orderKey]*ColdItem)
		s.bufferedByQueue[ek.queueID] = qMap
	}
	if prev, existed := s.bufferedItems[ek]; !existed {
		s.bufferedCountByItem[bufferedItemKey{ek.queueID, ek.itemKey}]++
		s.bufferedCountByQueue[ek.queueID]++
		if _, dup := qMap[okKey]; dup {
			s.bufferedOrderDups[okKey]++
		}
	} else {
		delByGroup(s.bufferedByGroup, prev.GroupIDHash, prev.Flags, ek)
	}
	s.bufferedItems[ek] = cp
	s.bufferedLiveGen[ek] = gen
	addByGroup(s.bufferedByGroup, cp.GroupIDHash, cp.Flags, ek)
	if _, deleting := s.inFlightDeleted[ek]; deleting {
		if gen > s.inFlightReputGen[ek] {
			s.inFlightReputGen[ek] = gen
		}
	}
	s.bufferedSpillCount = len(s.bufferedItems)
	s.rewindScanHeadFloorMetaLocked(ek.queueID, cp.AtMS, ek.itemKey)
	if prev, exists := qMap[okKey]; !exists || cp.EnqueueSeq >= prev.EnqueueSeq {
		qMap[okKey] = cp
	}
}

func (s *Store) removeBufferedItemMetaLocked(ek exactKey, atMS int64) bool {
	prev, existed := s.bufferedItems[ek]
	if !existed {
		delete(s.bufferedLiveGen, ek)
		return false
	}
	itemAtMS := prev.AtMS
	delete(s.bufferedItems, ek)
	delete(s.bufferedLiveGen, ek)
	delByGroup(s.bufferedByGroup, prev.GroupIDHash, prev.Flags, ek)
	key := bufferedItemKey{ek.queueID, ek.itemKey}
	if s.bufferedCountByItem[key]--; s.bufferedCountByItem[key] == 0 {
		delete(s.bufferedCountByItem, key)
	}
	if n := s.bufferedCountByQueue[ek.queueID] - 1; n <= 0 {
		delete(s.bufferedCountByQueue, ek.queueID)
	} else {
		s.bufferedCountByQueue[ek.queueID] = n
	}
	if qMap, ok := s.bufferedByQueue[ek.queueID]; ok {
		okKey := orderKey{queueID: ek.queueID, atMS: itemAtMS, itemKey: ek.itemKey}
		dups := s.bufferedOrderDups[okKey]
		if dups == 0 {
			// Common unique-orderKey path: strictly O(1) without scanning bufferedItems.
			if cur, found := qMap[okKey]; found && cur.EnqueueSeq == ek.enqueueSeq {
				delete(qMap, okKey)
				if len(qMap) == 0 {
					delete(s.bufferedByQueue, ek.queueID)
				}
			}
		} else {
			if dups <= 1 {
				delete(s.bufferedOrderDups, okKey)
			} else {
				s.bufferedOrderDups[okKey] = dups - 1
			}
			if cur, found := qMap[okKey]; found && cur.EnqueueSeq == ek.enqueueSeq {
				// Restore the highest surviving buffered item sharing this orderKey.
				var best *ColdItem
				for otherEK, otherIt := range s.bufferedItems {
					if otherEK.queueID == ek.queueID && otherIt.AtMS == itemAtMS && otherEK.itemKey == ek.itemKey {
						if best == nil || otherIt.EnqueueSeq > best.EnqueueSeq {
							best = otherIt
						}
					}
				}
				if best != nil {
					qMap[okKey] = best
				} else {
					delete(qMap, okKey)
					if len(qMap) == 0 {
						delete(s.bufferedByQueue, ek.queueID)
					}
				}
			}
		}
	}
	return true
}

// bufferSpillEntryWriteLocked routes a single entry through the sorted SpillPool
// and 256 KiB heavy-pointer promotion pipeline, exposing it immediately in
// bufferedItems, bufferedByQueue, and coldItemBloom. If an error occurs, the
// entry is never left exposed in bufferedItems or pendingExact.
// Caller holds s.writeMu.
func (s *Store) bufferSpillEntryWriteLocked(ctx context.Context, e SpillEntry) (ColdItem, error) {
	if e.QueueID == 0 {
		return ColdItem{}, fmt.Errorf("%w: queueID must be non-zero", ErrInvalidEntry)
	}
	if err := s.coldlog.HaltedErr(); err != nil {
		return ColdItem{}, err
	}

	// Skip entries already covered by a lazy cancel tombstone before mutating
	// backlog accounting or buffering them in SpillPool.
	s.metaMu.Lock()
	alreadyCanceled := s.isEffectiveCanceledMetaLocked(e.QueueID, e.GroupIDHash, e.EnqueueSeq, e.Flags)
	var mustDefer, needPebbleCheck bool
	if !alreadyCanceled && s.singleCutEnabled {
		mustDefer, needPebbleCheck, _ = s.checkDeferWriteMetaLocked(e)
	}
	s.metaMu.Unlock()
	if alreadyCanceled {
		return ColdItem{}, nil
	}
	if needPebbleCheck {
		collides, err := s.hasPebbleOrderCollision(e.QueueID, e.AtMS, e.ItemKey)
		if err != nil {
			return ColdItem{}, err
		}
		if collides {
			mustDefer = true
		}
	}
	if mustDefer {
		return s.appendActiveCutRewriteWriteLocked(e)
	}

	logicalBytes := int64(len(e.Payload))
	if logicalBytes == 0 && e.EncodedLen > 0 {
		logicalBytes = int64(e.EncodedLen)
	}
	class, kind, bucket := s.classifyAndAccountWriteLocked(&e)

	// Oversized single payload bypasses fixed-size SpillPool chunking.
	if len(e.Payload) > s.pool.sizeForClass(class) {
		item, err := s.appendDirectEntryWriteLocked(class, kind, e)
		if err != nil && logicalBytes > 0 {
			s.metaMu.Lock()
			if cur := s.queueBacklogBytes[e.QueueID]; cur > logicalBytes {
				s.queueBacklogBytes[e.QueueID] = cur - logicalBytes
			} else {
				delete(s.queueBacklogBytes, e.QueueID)
			}
			s.metaMu.Unlock()
		}
		return item, err
	}

	sb, err := s.getOrCreateStreamBufferWriteLocked(ctx, class, kind, bucket, e.QueueID)
	if err != nil {
		if errors.Is(err, errSpillBudgetExhausted) {
			item, derr := s.appendDirectEntryWriteLocked(class, kind, e)
			if derr != nil && logicalBytes > 0 {
				s.metaMu.Lock()
				if cur := s.queueBacklogBytes[e.QueueID]; cur > logicalBytes {
					s.queueBacklogBytes[e.QueueID] = cur - logicalBytes
				} else {
					delete(s.queueBacklogBytes, e.QueueID)
				}
				s.metaMu.Unlock()
			}
			return item, derr
		}
		if logicalBytes > 0 {
			s.metaMu.Lock()
			if cur := s.queueBacklogBytes[e.QueueID]; cur > logicalBytes {
				s.queueBacklogBytes[e.QueueID] = cur - logicalBytes
			} else {
				delete(s.queueBacklogBytes, e.QueueID)
			}
			s.metaMu.Unlock()
		}
		return ColdItem{}, err
	}
	entryCost := len(e.Payload) + spillEntryOverhead
	if (sb.usedBytes+len(e.Payload) > len(sb.chunk) || sb.accountedBytes+entryCost > len(sb.chunk)) && len(sb.entries) > 0 {
		if err := s.flushStreamBufferWriteLocked(ctx, sb); err != nil {
			if logicalBytes > 0 {
				s.metaMu.Lock()
				if cur := s.queueBacklogBytes[e.QueueID]; cur > logicalBytes {
					s.queueBacklogBytes[e.QueueID] = cur - logicalBytes
				} else {
					delete(s.queueBacklogBytes, e.QueueID)
				}
				s.metaMu.Unlock()
			}
			return ColdItem{}, err
		}
		sb, err = s.getOrCreateStreamBufferWriteLocked(ctx, class, kind, bucket, e.QueueID)
		if err != nil {
			if errors.Is(err, errSpillBudgetExhausted) {
				item, derr := s.appendDirectEntryWriteLocked(class, kind, e)
				if derr != nil && logicalBytes > 0 {
					s.metaMu.Lock()
					if cur := s.queueBacklogBytes[e.QueueID]; cur > logicalBytes {
						s.queueBacklogBytes[e.QueueID] = cur - logicalBytes
					} else {
						delete(s.queueBacklogBytes, e.QueueID)
					}
					s.metaMu.Unlock()
				}
				return item, derr
			}
			if logicalBytes > 0 {
				s.metaMu.Lock()
				if cur := s.queueBacklogBytes[e.QueueID]; cur > logicalBytes {
					s.queueBacklogBytes[e.QueueID] = cur - logicalBytes
				} else {
					delete(s.queueBacklogBytes, e.QueueID)
				}
				s.metaMu.Unlock()
			}
			return ColdItem{}, err
		}
	}

	off := sb.usedBytes
	prevAccounted := sb.accountedBytes
	prevEntriesLen := len(sb.entries)
	prevMinWAL := sb.minWALSeq
	_, hadQueue := sb.queues[e.QueueID]

	copy(sb.chunk[off:off+len(e.Payload)], e.Payload)
	sb.usedBytes += len(e.Payload)
	sb.accountedBytes += entryCost
	encLen := e.EncodedLen
	if encLen == 0 {
		encLen = uint32(len(e.Payload))
	}

	sb.entries = append(sb.entries, bufferedSpillEntry{
		queueID:     e.QueueID,
		atMS:        e.AtMS,
		itemKey:     e.ItemKey,
		enqueueSeq:  e.EnqueueSeq,
		walSeq:      e.WALSeq,
		attempt:     e.Attempt,
		flags:       e.Flags,
		encodedLen:  encLen,
		groupIDHash: e.GroupIDHash,
		payloadOff:  off,
		payloadLen:  len(e.Payload),
	})
	sb.queues[e.QueueID] = struct{}{}
	if e.WALSeq > 0 && (sb.minWALSeq == 0 || e.WALSeq < sb.minWALSeq) {
		sb.minWALSeq = e.WALSeq
		s.recomputeMinSpillWALSeqWriteLocked()
	}

	item := ColdItem{
		QueueID:     e.QueueID,
		AtMS:        e.AtMS,
		ItemKey:     e.ItemKey,
		EnqueueSeq:  e.EnqueueSeq,
		WALSeq:      e.WALSeq,
		Attempt:     e.Attempt,
		Flags:       e.Flags,
		EncodedLen:  encLen,
		GroupIDHash: e.GroupIDHash,
	}
	ek := exactKey{queueID: e.QueueID, itemKey: e.ItemKey, enqueueSeq: e.EnqueueSeq}
	okKey := orderKey{queueID: e.QueueID, atMS: e.AtMS, itemKey: e.ItemKey}

	var (
		prevBuffered ColdItem
		prevGen      uint64
		hadPrevBuf   bool
		prevReputGen uint64
		hadPrevReput bool
		entryGen     uint64
	)
	s.metaMu.Lock()
	if s.singleCutEnabled && e.EnqueueSeq > s.effectiveDurableCutMetaLocked() &&
		s.hasOrderCollisionWithOverlayMetaLocked(e.QueueID, e.AtMS, e.ItemKey, e.EnqueueSeq) {
		// A concurrent deferred delete/rewrite landed on okKey while we prepared
		// the spill buffer; undo buffer append and route to activeCut.rewrites.
		if logicalBytes > 0 {
			s.decBacklogMetaLocked(e.QueueID, uint32(logicalBytes))
		}
		s.metaMu.Unlock()
		sb.usedBytes = off
		sb.accountedBytes = prevAccounted
		sb.entries = sb.entries[:prevEntriesLen]
		sb.minWALSeq = prevMinWAL
		if !hadQueue {
			delete(sb.queues, e.QueueID)
		}
		s.recomputeMinSpillWALSeqWriteLocked()
		return s.appendActiveCutRewriteWriteLocked(e)
	}
	s.metaMutationGen++
	entryGen = s.metaMutationGen
	prevReputGen, hadPrevReput = s.inFlightReputGen[ek]
	cp := item
	if prev, existed := s.bufferedItems[ek]; existed {
		prevBuffered = *prev
		prevGen = s.bufferedLiveGen[ek]
		hadPrevBuf = true
		s.decBacklogMetaLocked(prev.QueueID, prev.EncodedLen)
		if prev.AtMS != cp.AtMS {
			s.removeBufferedItemMetaLocked(ek, prev.AtMS)
		}
	}
	s.insertBufferedItemMetaLocked(ek, okKey, &cp, entryGen)
	s.addBloomMetaLocked(e.QueueID, e.ItemKey)
	s.metaMu.Unlock()
	sb.entries[prevEntriesLen].gen = entryGen

	if sb.usedBytes >= len(sb.chunk) || sb.accountedBytes >= len(sb.chunk) {
		if err := s.flushStreamBufferWriteLocked(ctx, sb); err != nil {
			// Roll back e from the buffer, backlog accounting, and RYOW maps so
			// an error return never leaves e visible in coldstore.
			sb.usedBytes = off
			sb.accountedBytes = prevAccounted
			sb.entries = sb.entries[:prevEntriesLen]
			sb.minWALSeq = prevMinWAL
			if !hadQueue {
				delete(sb.queues, e.QueueID)
			}
			s.recomputeMinSpillWALSeqWriteLocked()
			s.metaMu.Lock()
			if s.bufferedLiveGen[ek] == entryGen {
				s.removeBufferedItemMetaLocked(ek, e.AtMS)
				if hadPrevBuf && prevGen != 0 {
					restored := prevBuffered
					prevOK := orderKey{queueID: restored.QueueID, atMS: restored.AtMS, itemKey: restored.ItemKey}
					s.insertBufferedItemMetaLocked(ek, prevOK, &restored, prevGen)
					s.queueBacklogBytes[restored.QueueID] += int64(restored.EncodedLen)
				}
				s.bufferedSpillCount = len(s.bufferedItems)
			}
			if s.inFlightReputGen[ek] == entryGen {
				if hadPrevReput {
					s.inFlightReputGen[ek] = prevReputGen
				} else {
					delete(s.inFlightReputGen, ek)
				}
			}
			if logicalBytes > 0 {
				if cur := s.queueBacklogBytes[e.QueueID]; cur > logicalBytes {
					s.queueBacklogBytes[e.QueueID] = cur - logicalBytes
				} else {
					delete(s.queueBacklogBytes, e.QueueID)
				}
			}
			s.metaMu.Unlock()
			return ColdItem{}, err
		}
		// After flushing sb, item is in pendingExact with its real PayloadRef.
		s.metaMu.Lock()
		if flushed, ok := s.pendingExact[ek]; ok {
			item = *flushed
		}
		s.metaMu.Unlock()
	}

	return item, nil
}

// flushSpillBuffersForQueue flushes only the SpillPool stream buffers that
// currently hold entries for queueID so read/lookup paths get real PayloadRefs
// without forcing unrelated queues' spill buffers to flush prematurely.
func (s *Store) flushSpillBuffersForQueue(ctx context.Context, queueID uint64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return ErrClosed
	}
	s.metaMu.Unlock()

	if sb, ok := s.heavyBufs[queueID]; ok && sb != nil {
		if err := s.flushStreamBufferWriteLocked(ctx, sb); err != nil {
			return err
		}
	}
	if s.immBuf != nil {
		if _, has := s.immBuf.queues[queueID]; has {
			if err := s.flushStreamBufferWriteLocked(ctx, s.immBuf); err != nil {
				return err
			}
		}
	}
	var matchingFuture []coldlog.StreamKind
	for k, sb := range s.futureBufs {
		if _, has := sb.queues[queueID]; has {
			matchingFuture = append(matchingFuture, k)
		}
	}
	slices.Sort(matchingFuture)
	for _, k := range matchingFuture {
		if err := s.flushStreamBufferWriteLocked(ctx, s.futureBufs[k]); err != nil {
			return err
		}
	}
	return nil
}

// flushAllSpillBuffersInternal flushes all SpillPool buffers to coldlog and
// pendingDelta without triggering maybeAutoFlushPendingSST.
func (s *Store) flushAllSpillBuffersInternal(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return ErrClosed
	}
	s.metaMu.Unlock()

	if s.immBuf != nil {
		if err := s.flushStreamBufferWriteLocked(ctx, s.immBuf); err != nil {
			return err
		}
	}

	futureKinds := make([]coldlog.StreamKind, 0, len(s.futureBufs))
	for k := range s.futureBufs {
		futureKinds = append(futureKinds, k)
	}
	slices.Sort(futureKinds)
	for _, k := range futureKinds {
		if err := s.flushStreamBufferWriteLocked(ctx, s.futureBufs[k]); err != nil {
			return err
		}
	}

	heavyQueues := make([]uint64, 0, len(s.heavyBufs))
	for q := range s.heavyBufs {
		heavyQueues = append(heavyQueues, q)
	}
	slices.Sort(heavyQueues)
	for _, q := range heavyQueues {
		if err := s.flushStreamBufferWriteLocked(ctx, s.heavyBufs[q]); err != nil {
			return err
		}
	}
	if s.pool.inUseBytes == 0 && s.pool.cachedBytes > 0 {
		s.pool.ShrinkIdle()
		s.statsSpillPoolCached.Store(s.pool.cachedBytes)
	}
	return nil
}

func (s *Store) appendDirectEntryWriteLocked(class streamClass, kind coldlog.StreamKind, entry SpillEntry) (ColdItem, error) {
	var metaBuf [RecordMetaLen]byte
	recMeta := EncodeRecordMeta(&metaBuf, entry.QueueID, entry.ItemKey, entry.EnqueueSeq)
	ref, err := s.coldlog.Append(kind, entry.WALSeq, 0, recMeta, entry.Payload)
	if err != nil {
		return ColdItem{}, err
	}
	encLen := entry.EncodedLen
	if encLen == 0 {
		encLen = uint32(len(entry.Payload))
	}
	item := ColdItem{
		QueueID:     entry.QueueID,
		AtMS:        entry.AtMS,
		ItemKey:     entry.ItemKey,
		EnqueueSeq:  entry.EnqueueSeq,
		WALSeq:      entry.WALSeq,
		Attempt:     entry.Attempt,
		Flags:       entry.Flags,
		EncodedLen:  encLen,
		GroupIDHash: entry.GroupIDHash,
		Ref:         ref,
	}
	s.insertPendingItems(kind, []ColdItem{item})

	pLen := uint64(len(entry.Payload))
	switch class {
	case streamClassImmediate:
		s.statsImmediateSpillBytes.Add(pLen)
	case streamClassFuture:
		s.statsFutureSpillBytes.Add(pLen)
	case streamClassHeavy:
		s.statsHeavySpillBytes.Add(pLen)
	}
	return item, nil
}
