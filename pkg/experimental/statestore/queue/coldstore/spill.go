package coldstore

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

const (
	// StreamKindImmediate is the mixed immediate spill stream sorted by (QueueID, AtMS, ItemKey).
	StreamKindImmediate coldlog.StreamKind = 1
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
	minWALSeq      uint64
	openedAt       time.Duration
}

// spillPool bounds total in-memory spill buffer bytes across immediate, future,
// and dedicated heavy-pointer streams. All access is serialized by Store.writeMu.
type spillPool struct {
	maxTotalBytes int64
	chunkBytes    int
	inUseBytes    int64
	peakBytes     int64
	free          [][]byte
}

func newSpillPool(maxTotalBytes int64, chunkBytes int) *spillPool {
	return &spillPool{
		maxTotalBytes: maxTotalBytes,
		chunkBytes:    chunkBytes,
	}
}

func (p *spillPool) canAcquire() bool {
	return p.inUseBytes+int64(p.chunkBytes) <= p.maxTotalBytes
}

func (p *spillPool) acquire() ([]byte, bool) {
	if !p.canAcquire() {
		return nil, false
	}
	var chunk []byte
	if n := len(p.free); n > 0 {
		chunk = p.free[n-1]
		p.free[n-1] = nil
		p.free = p.free[:n-1]
	} else {
		chunk = make([]byte, p.chunkBytes)
	}
	p.inUseBytes += int64(p.chunkBytes)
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
	assertInvariant(p.inUseBytes >= int64(p.chunkBytes), "spillPool inUseBytes underflow")
	p.inUseBytes -= int64(p.chunkBytes)
	if cap(chunk) >= p.chunkBytes {
		p.free = append(p.free, chunk[:p.chunkBytes])
	}
}

func floorDivInt64(a, b int64) int64 {
	q := a / b
	r := a % b
	if r < 0 {
		q--
	}
	return q
}

func futureStreamKindForBucket(bucket int64) coldlog.StreamKind {
	mod := uint64(bucket) % futureStreamMod
	return StreamKindFutureBase + coldlog.StreamKind(mod)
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
	if heavyKind, ok := s.heavyKindByQueue[entry.QueueID]; ok {
		s.metaMu.Unlock()
		return streamClassHeavy, heavyKind, 0
	}
	if backlog >= s.cfg.HeavyPointerThresholdBytes {
		slot := s.nextHeavySlot % maxHeavyStreamSlots
		s.nextHeavySlot++
		heavyKind := StreamKindHeavyBase + coldlog.StreamKind(slot)
		s.heavyKindByQueue[entry.QueueID] = heavyKind
		s.metaMu.Unlock()
		s.statsHeavyPromotions.Add(1)
		return streamClassHeavy, heavyKind, 0
	}
	s.metaMu.Unlock()

	nowMS := s.clock.NowMS()
	if entry.AtMS > nowMS && uint64(entry.AtMS)-uint64(nowMS) > uint64(s.cfg.DirectColdLeadMS) {
		bucket := floorDivInt64(entry.AtMS, s.cfg.FutureBucketMS)
		return streamClassFuture, futureStreamKindForBucket(bucket), bucket
	}
	return streamClassImmediate, StreamKindImmediate, 0
}

func (s *Store) ensureSpillChunkWriteLocked(ctx context.Context) ([]byte, error) {
	if chunk, ok := s.pool.acquire(); ok {
		s.statsSpillPoolInUse.Store(s.pool.inUseBytes)
		s.statsSpillPoolPeak.Store(s.pool.peakBytes)
		return chunk, nil
	}
	victim := s.selectEvictionVictimWriteLocked(false)
	if victim == nil {
		return nil, fmt.Errorf("%w: spill pool exhausted with no active buffer", ErrInvalidConfig)
	}
	if err := s.flushStreamBufferWriteLocked(ctx, victim); err != nil {
		return nil, err
	}
	chunk, ok := s.pool.acquire()
	if !ok {
		return nil, fmt.Errorf("%w: spill pool still exhausted after flush", ErrInvalidConfig)
	}
	s.statsSpillPoolInUse.Store(s.pool.inUseBytes)
	s.statsSpillPoolPeak.Store(s.pool.peakBytes)
	return chunk, nil
}

func (s *Store) selectEvictionVictimWriteLocked(futureOnly bool) *streamBuffer {
	var victim *streamBuffer
	consider := func(sb *streamBuffer) {
		if sb == nil || sb.chunk == nil {
			return
		}
		if victim == nil || sb.accountedBytes > victim.accountedBytes || (sb.accountedBytes == victim.accountedBytes && sb.openedAt < victim.openedAt) {
			victim = sb
		}
	}
	if !futureOnly {
		consider(s.immBuf)
		for _, sb := range s.heavyBufs {
			consider(sb)
		}
	}
	for _, sb := range s.futureBufs {
		consider(sb)
	}
	return victim
}

func (s *Store) getOrCreateStreamBufferWriteLocked(ctx context.Context, class streamClass, kind coldlog.StreamKind, bucket int64, queueID uint64) (*streamBuffer, error) {
	switch class {
	case streamClassImmediate:
		if s.immBuf != nil && s.immBuf.chunk != nil {
			return s.immBuf, nil
		}
		chunk, err := s.ensureSpillChunkWriteLocked(ctx)
		if err != nil {
			return nil, err
		}
		s.immBuf = &streamBuffer{
			class:    streamClassImmediate,
			kind:     StreamKindImmediate,
			chunk:    chunk,
			openedAt: s.clock.MonoNow(),
		}
		return s.immBuf, nil

	case streamClassFuture:
		if sb, ok := s.futureBufs[bucket]; ok && sb.chunk != nil {
			return sb, nil
		}
		if len(s.futureBufs) >= s.cfg.MaxOpenFutureBuckets {
			if victim := s.selectEvictionVictimWriteLocked(true); victim != nil {
				if err := s.flushStreamBufferWriteLocked(ctx, victim); err != nil {
					return nil, err
				}
			}
		}
		chunk, err := s.ensureSpillChunkWriteLocked(ctx)
		if err != nil {
			return nil, err
		}
		sb := &streamBuffer{
			class:    streamClassFuture,
			kind:     kind,
			bucket:   bucket,
			chunk:    chunk,
			openedAt: s.clock.MonoNow(),
		}
		s.futureBufs[bucket] = sb
		return sb, nil

	case streamClassHeavy:
		if sb, ok := s.heavyBufs[queueID]; ok && sb.chunk != nil {
			return sb, nil
		}
		chunk, err := s.ensureSpillChunkWriteLocked(ctx)
		if err != nil {
			return nil, err
		}
		sb := &streamBuffer{
			class:    streamClassHeavy,
			kind:     kind,
			queueID:  queueID,
			chunk:    chunk,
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
		if cur, ok := s.futureBufs[sb.bucket]; ok && cur == sb {
			delete(s.futureBufs, sb.bucket)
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
		s.recomputeMinSpillWALSeqWriteLocked()
		return nil
	}

	// Sort into exact delivery order: (QueueID, AtMS, ItemKey) for immediate/future,
	// and (AtMS, ItemKey) for dedicated heavy-pointer streams (all same QueueID).
	slices.SortFunc(sb.entries, compareBufferedEntries)

	// Filter out any entries deleted or canceled while buffered in SpillPool.
	s.metaMu.Lock()
	live := make([]bufferedSpillEntry, 0, len(sb.entries))
	for _, e := range sb.entries {
		if s.isCanceledMetaLocked(e.queueID, e.groupIDHash, e.enqueueSeq) {
			continue
		}
		ek := exactKey{queueID: e.queueID, itemKey: e.itemKey, enqueueSeq: e.enqueueSeq}
		if _, del := s.bufferedDeletes[ek]; del {
			continue
		}
		live = append(live, e)
	}
	s.metaMu.Unlock()

	var (
		writtenItems []ColdItem
		writtenBytes uint64
		metaBuf      [RecordMetaLen]byte
	)
	if len(live) > 0 {
		writtenItems = make([]ColdItem, 0, len(live))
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
			writtenBytes += uint64(len(payload))
		}
	}

	// Publish to pendingDelta and coldItemBloom before releasing the spill buffer
	// so WALReclaimFloor never has a transient gap.
	if len(writtenItems) > 0 {
		s.insertPendingItems(sb.kind, writtenItems)
	}

	flushedEntries := sb.entries
	s.pool.release(sb.chunk)
	sb.chunk = nil
	sb.entries = nil
	sb.usedBytes = 0
	sb.accountedBytes = 0
	sb.minWALSeq = 0
	s.removeStreamBufferRefWriteLocked(sb)
	s.statsSpillPoolInUse.Store(s.pool.inUseBytes)
	s.recomputeMinSpillWALSeqWriteLocked()

	remaining := s.totalBufferedSpillEntriesWriteLocked()
	s.metaMu.Lock()
	for _, e := range flushedEntries {
		ek := exactKey{queueID: e.queueID, itemKey: e.itemKey, enqueueSeq: e.enqueueSeq}
		delete(s.bufferedExact, ek)
		delete(s.bufferedDeletes, ek)
	}
	s.bufferedSpillCount = remaining
	if remaining == 0 {
		clear(s.bufferedExact)
		clear(s.bufferedDeletes)
	}
	// Evict zero-backlog heavy queue mapping once its buffer is flushed and idle.
	if sb.class == streamClassHeavy && s.queueBacklogBytes[sb.queueID] <= 0 {
		delete(s.queueBacklogBytes, sb.queueID)
		delete(s.heavyKindByQueue, sb.queueID)
	}
	s.metaMu.Unlock()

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
