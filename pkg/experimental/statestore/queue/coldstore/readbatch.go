package coldstore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
)

// PayloadBatchLease holds a zero-copy batch of CRC-verified payloads assembled
// directly from a single coldlog ReadBufferPool lease (0 bytes copied into any
// hot arena). Callers must call Release (typically via defer) when done.
type PayloadBatchLease struct {
	lease    *coldlog.RangeLease
	payloads [][]byte
	released atomic.Bool
}

// Len returns the number of payloads in the batch.
func (l *PayloadBatchLease) Len() int {
	if l == nil {
		return 0
	}
	return len(l.payloads)
}

// Payload returns the i-th payload slice (3-index bounded, cap == len) in exact
// input ref order. Returns nil after Release or if i is out of bounds.
func (l *PayloadBatchLease) Payload(i int) []byte {
	if l == nil || l.released.Load() || i < 0 || i >= len(l.payloads) {
		return nil
	}
	p := l.payloads[i]
	return p[:len(p):len(p)]
}

// Release releases the underlying coldlog ReadBufferPool credit lease.
// It is idempotent and safe to call from a deferred panic recovery handler.
func (l *PayloadBatchLease) Release() {
	if l == nil || l.released.Swap(true) {
		return
	}
	lease := l.lease
	l.lease = nil
	l.payloads = nil
	if lease != nil {
		lease.Release()
	}
}

type batchReadItem struct {
	origIdx int
	ref     coldlog.PayloadRef
}

type coalescedRun struct {
	segID      uint64
	startOff   uint64
	endOff     uint64
	alignedLen uint64
	items      []batchReadItem
}

func alignDownU64(n, align uint64) uint64 {
	return n - (n % align)
}

func alignUpU64(n, align uint64) uint64 {
	rem := n % align
	if rem == 0 {
		return n
	}
	return n + (align - rem)
}

// ReadPayloadBatch reads and CRC-verifies payloads for refs using coalesced
// segment range reads backed by a single atomic coldlog.ReadBufferPool credit
// reservation, preserving exact input order without copying payload bytes into
// any hot arena and preventing hold-and-wait deadlocks on ReadBufferPool.
// If a referenced segment was concurrently relocated and unlinked after the
// caller obtained its PayloadRef, ReadPayloadBatch transparently resolves the
// relocated refs and retries after releasing any held read-buffer credit.
func (s *Store) ReadPayloadBatch(ctx context.Context, tenantID uint64, refs []coldlog.PayloadRef) (*PayloadBatchLease, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.metaMu.Lock()
	closed := s.closed
	s.metaMu.Unlock()
	if closed {
		return nil, ErrClosed
	}
	if len(refs) == 0 {
		return &PayloadBatchLease{}, nil
	}

	curRefs := refs
	for attempt := 0; attempt <= maxRelocReadRetries; attempt++ {
		lease, err := s.readPayloadBatchOnce(ctx, tenantID, curRefs)
		if err == nil {
			return lease, nil
		}
		if !errors.Is(err, coldlog.ErrSegmentNotFound) || attempt == maxRelocReadRetries {
			return nil, err
		}
		nextRefs, changed := s.resolveRelocatedRefs(curRefs)
		if !changed {
			return nil, err
		}
		curRefs = nextRefs
	}
	return nil, coldlog.ErrSegmentNotFound
}

func (s *Store) recordRelocRemapMetaLocked(srcSeg uint64, byOffset map[uint32]relocRemapEntry, dstSegs []uint64) {
	if len(byOffset) == 0 || s.closed {
		return
	}
	if prev, ok := s.relocRemap[srcSeg]; ok {
		s.relocRemapEntries -= len(prev.byOffset)
		if s.relocRemapEntries < 0 {
			s.relocRemapEntries = 0
		}
	}
	s.relocRemapSeq++
	s.relocRemap[srcSeg] = &relocSegRemap{
		byOffset: byOffset,
		dstSegs:  dstSegs,
		orderSeq: s.relocRemapSeq,
	}
	s.relocRemapEntries += len(byOffset)
	for s.relocRemapEntries > maxRelocRemapEntries && len(s.relocRemap) > 1 {
		var oldestSeg uint64
		var oldestSeq uint64
		for id, rm := range s.relocRemap {
			if id == srcSeg {
				continue
			}
			if oldestSeg == 0 || rm.orderSeq < oldestSeq {
				oldestSeg = id
				oldestSeq = rm.orderSeq
			}
		}
		if oldestSeg == 0 {
			break
		}
		s.relocRemapEntries -= len(s.relocRemap[oldestSeg].byOffset)
		if s.relocRemapEntries < 0 {
			s.relocRemapEntries = 0
		}
		delete(s.relocRemap, oldestSeg)
	}
}

func (s *Store) deleteRelocRemapMetaLocked(srcSeg uint64) {
	if prev, ok := s.relocRemap[srcSeg]; ok {
		s.relocRemapEntries -= len(prev.byOffset)
		if s.relocRemapEntries < 0 {
			s.relocRemapEntries = 0
		}
		delete(s.relocRemap, srcSeg)
	}
}

func (s *Store) pruneDeadRelocRemaps() {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	if s.closed || len(s.relocRemap) == 0 {
		return
	}
	for {
		removedAny := false
		for srcSeg, rm := range s.relocRemap {
			anyLive := false
			for _, dst := range rm.dstSegs {
				if _, ok := s.manifests[dst]; ok {
					anyLive = true
					break
				}
				if _, ok := s.relocRemap[dst]; ok {
					anyLive = true
					break
				}
			}
			if !anyLive {
				s.relocRemapEntries -= len(rm.byOffset)
				if s.relocRemapEntries < 0 {
					s.relocRemapEntries = 0
				}
				delete(s.relocRemap, srcSeg)
				removedAny = true
			}
		}
		if !removedAny {
			break
		}
	}
}

func (s *Store) resolveRelocatedRefs(refs []coldlog.PayloadRef) ([]coldlog.PayloadRef, bool) {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	if s.closed || len(s.relocRemap) == 0 {
		return refs, false
	}
	var out []coldlog.PayloadRef
	changed := false
	for i, ref := range refs {
		cur := ref
		remapped := false
		for hops := 0; hops < maxRelocRemapHops; hops++ {
			rm := s.relocRemap[cur.SegmentID]
			if rm == nil {
				break
			}
			entry, ok := rm.byOffset[cur.Offset]
			if !ok || entry.oldLen != cur.Length || entry.oldCRC != cur.CRC32C {
				break
			}
			cur = entry.newRef
			remapped = true
		}
		if remapped {
			if out == nil {
				out = make([]coldlog.PayloadRef, len(refs))
				copy(out, refs)
			}
			out[i] = cur
			changed = true
		}
	}
	if !changed {
		return refs, false
	}
	return out, true
}

// MissingRefs returns the refs whose payload this replica no longer has.
// relocation records the new location before it removes a segment, so a ref
// that still resolves to its old, removed segment was not relocated.
func (s *Store) MissingRefs(refs []coldlog.PayloadRef) []coldlog.PayloadRef {
	cur := refs
	for hops := 0; hops < maxRelocRemapHops; hops++ {
		exists := make(map[uint64]bool)
		anyGone := false
		for _, ref := range cur {
			if _, seen := exists[ref.SegmentID]; !seen {
				_, ok := s.coldlog.SegmentInfo(ref.SegmentID)
				exists[ref.SegmentID] = ok
				anyGone = anyGone || !ok
			}
		}
		if !anyGone {
			return nil
		}
		// the lookup of moved refs must run after the segment check.  a segment
		// that was gone in the check then has its new location here.
		next, moved := s.resolveRelocatedRefs(cur)
		if !moved {
			var missing []coldlog.PayloadRef
			for i, ref := range cur {
				if !exists[ref.SegmentID] {
					missing = append(missing, refs[i])
				}
			}
			return missing
		}
		cur = next
	}
	var missing []coldlog.PayloadRef
	for i, ref := range cur {
		if _, ok := s.coldlog.SegmentInfo(ref.SegmentID); !ok {
			missing = append(missing, refs[i])
		}
	}
	return missing
}

func (s *Store) readPayloadBatchOnce(ctx context.Context, tenantID uint64, refs []coldlog.PayloadRef) (*PayloadBatchLease, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	items := make([]batchReadItem, len(refs))
	for i, ref := range refs {
		if ref.Length < coldlog.RecordHeaderSize {
			return nil, fmt.Errorf("%w: invalid ref length %d at index %d", coldlog.ErrCorruptRecord, ref.Length, i)
		}
		if uint64(ref.Offset) < coldlog.HeaderSize {
			return nil, fmt.Errorf("%w: offset %d below header at index %d", coldlog.ErrOffsetOutOfRange, ref.Offset, i)
		}
		items[i] = batchReadItem{origIdx: i, ref: ref}
	}

	// Sort by (SegmentID, Offset) so contiguous/nearby records coalesce.
	slices.SortFunc(items, func(a, b batchReadItem) int {
		if a.ref.SegmentID != b.ref.SegmentID {
			if a.ref.SegmentID < b.ref.SegmentID {
				return -1
			}
			return 1
		}
		if a.ref.Offset != b.ref.Offset {
			if a.ref.Offset < b.ref.Offset {
				return -1
			}
			return 1
		}
		if a.ref.Length < b.ref.Length {
			return -1
		}
		if a.ref.Length > b.ref.Length {
			return 1
		}
		return 0
	})

	maxGap := uint64(s.cfg.MaxCoalesceGapBytes)
	maxRead := uint64(s.cfg.MaxCoalesceReadBytes)
	if poolMax := s.coldlog.MaxReadLeaseBytes(); poolMax > 0 && uint64(poolMax) < maxRead {
		maxRead = uint64(poolMax)
	}

	var runs []coalescedRun
	for _, it := range items {
		itStart := uint64(it.ref.Offset)
		itEnd := itStart + uint64(it.ref.Length)
		if !s.cfg.DisableCoalescing && len(runs) > 0 {
			last := &runs[len(runs)-1]
			if last.segID == it.ref.SegmentID {
				var gap uint64
				if itStart > last.endOff {
					gap = itStart - last.endOff
				}
				candEnd := last.endOff
				if itEnd > candEnd {
					candEnd = itEnd
				}
				alignedSpan := alignUpU64(candEnd, coldlog.PageSize) - alignDownU64(last.startOff, coldlog.PageSize)
				if gap <= maxGap && alignedSpan <= maxRead {
					last.endOff = candEnd
					last.alignedLen = alignedSpan
					last.items = append(last.items, it)
					continue
				}
			}
		}
		alignedSpan := alignUpU64(itEnd, coldlog.PageSize) - alignDownU64(itStart, coldlog.PageSize)
		runs = append(runs, coalescedRun{
			segID:      it.ref.SegmentID,
			startOff:   itStart,
			endOff:     itEnd,
			alignedLen: alignedSpan,
			items:      []batchReadItem{it},
		})
	}

	var totalAligned uint64
	for _, run := range runs {
		if totalAligned > uint64(int(^uint(0)>>1))-run.alignedLen {
			return nil, fmt.Errorf("%w: batch read size overflow", coldlog.ErrBufferTooLarge)
		}
		totalAligned += run.alignedLen
	}

	poolMax := s.coldlog.MaxReadLeaseBytes()
	if poolMax > 0 && totalAligned > uint64(poolMax) {
		return s.readPayloadBatchChunked(ctx, tenantID, len(refs), runs, uint64(poolMax))
	}

	// Reserve all ReadBufferPool credit atomically up front to eliminate single-
	// caller self-deadlock and multi-caller AB-BA credit deadlock.
	batchBufLease, err := s.coldlog.AcquireReadBuffer(ctx, tenantID, int(totalAligned))
	if err != nil {
		return nil, err
	}

	// Guarded defer guarantees 100% credit release on any error or panic.
	ok := false
	defer func() {
		if !ok {
			batchBufLease.Release()
		}
	}()

	fullBuf := batchBufLease.Bytes()
	payloads := make([][]byte, len(refs))
	var bufOff uint64

	for _, run := range runs {
		dst := fullBuf[bufOff : bufOff+run.alignedLen : bufOff+run.alignedLen]
		bufOff += run.alignedLen

		rawRun, sealed, rerr := s.coldlog.ReadRangeInto(ctx, run.segID, run.startOff, run.endOff-run.startOff, dst)
		if rerr != nil {
			return nil, rerr
		}
		for _, it := range run.items {
			relStart := uint64(it.ref.Offset) - run.startOff
			relEnd := relStart + uint64(it.ref.Length)
			if relEnd > uint64(len(rawRun)) {
				return nil, fmt.Errorf("%w: record [%d,%d) out of run bounds %d", coldlog.ErrCorruptRecord, relStart, relEnd, len(rawRun))
			}
			recSlice := rawRun[relStart:relEnd:relEnd]
			_, payload, verr := s.coldlog.VerifyRecordInRange(recSlice, it.ref.SegmentID, it.ref.Offset, it.ref.CRC32C, sealed)
			if verr != nil {
				return nil, verr
			}
			payloads[it.origIdx] = payload
		}
	}

	ok = true
	return &PayloadBatchLease{
		lease:    batchBufLease,
		payloads: payloads,
	}, nil
}

// readPayloadBatchChunked reads runs sequentially in bounded chunks that each
// fit within poolMax, copying verified payloads into owned slices so large
// multi-run batches succeed without failing with ErrBufferTooLarge.
func (s *Store) readPayloadBatchChunked(ctx context.Context, tenantID uint64, count int, runs []coalescedRun, poolMax uint64) (*PayloadBatchLease, error) {
	payloads := make([][]byte, count)

	for i := 0; i < len(runs); {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var chunkAligned uint64
		j := i
		for j < len(runs) {
			if j > i && chunkAligned+runs[j].alignedLen > poolMax {
				break
			}
			chunkAligned += runs[j].alignedLen
			j++
			if chunkAligned >= poolMax {
				break
			}
		}

		chunkLease, err := s.coldlog.AcquireReadBuffer(ctx, tenantID, int(chunkAligned))
		if err != nil {
			return nil, err
		}
		chunkErr := func() error {
			defer chunkLease.Release()
			chunkBuf := chunkLease.Bytes()
			var bufOff uint64
			for k := i; k < j; k++ {
				run := runs[k]
				dst := chunkBuf[bufOff : bufOff+run.alignedLen : bufOff+run.alignedLen]
				bufOff += run.alignedLen

				rawRun, sealed, rerr := s.coldlog.ReadRangeInto(ctx, run.segID, run.startOff, run.endOff-run.startOff, dst)
				if rerr != nil {
					return rerr
				}
				for _, it := range run.items {
					relStart := uint64(it.ref.Offset) - run.startOff
					relEnd := relStart + uint64(it.ref.Length)
					if relEnd > uint64(len(rawRun)) {
						return fmt.Errorf("%w: record [%d,%d) out of run bounds %d", coldlog.ErrCorruptRecord, relStart, relEnd, len(rawRun))
					}
					recSlice := rawRun[relStart:relEnd:relEnd]
					_, payload, verr := s.coldlog.VerifyRecordInRange(recSlice, it.ref.SegmentID, it.ref.Offset, it.ref.CRC32C, sealed)
					if verr != nil {
						return verr
					}
					owned := make([]byte, len(payload))
					copy(owned, payload)
					payloads[it.origIdx] = owned[:len(owned):len(owned)]
				}
			}
			return nil
		}()
		if chunkErr != nil {
			return nil, chunkErr
		}
		i = j
	}

	return &PayloadBatchLease{
		payloads: payloads,
	}, nil
}
