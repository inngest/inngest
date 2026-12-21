package coldstore

import (
	"bytes"
	"context"
	"errors"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

var errNotIndexed = errors.New("coldstore: batch needs individual deletes")

type indexedAck struct {
	elig      map[eligKey]uint32
	segments  map[uint64]ackSegment
	committed bool
}

type ackSegment struct {
	count uint32
	bytes uint64
}

func (s *Store) pendingIndexedAckDeltaMetaLocked(segID uint64) (ackSegment, bool) {
	var total ackSegment
	var overlap bool
	for ack := range s.indexedAcks {
		if d, ok := ack.segments[segID]; ok {
			total.count += d.count
			total.bytes += d.bytes
			overlap = true
		}
	}
	return total, overlap
}

func applyAckDeltaToManifest(m SegmentManifest, d ackSegment) SegmentManifest {
	m.LiveCount -= min(m.LiveCount, d.count)
	m.LiveBytes -= min(m.LiveBytes, d.bytes)
	m.DeadCount += d.count
	return m
}

// TryDeleteIndexedBatch deletes distinct indexed items and their order keys
// in the same batch as the caller's tombstones.  false with no error leaves
// the index unchanged so the caller can handle pending or replaced items.
func (s *Store) TryDeleteIndexedBatch(ctx context.Context, items []ColdItem, walSeq uint64, tombstones func(IndexWriter) error) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if len(items) < 2 || len(items) > queue.MaxLeaseBatchItems || walSeq == 0 {
		return false, nil
	}
	seen := make(map[queue.ItemKey]struct{}, len(items))
	elig := make(map[eligKey]uint32)
	segments := make(map[uint64]ackSegment)
	backlog := make(map[uint64]int64)
	for _, item := range items {
		if _, dup := seen[item.ItemKey]; dup || item.QueueID == 0 || item.EnqueueSeq == 0 {
			return false, nil
		}
		seen[item.ItemKey] = struct{}{}
		elig[eligKey{item.AtMS, item.QueueID}]++
	}

	batch := &indexedAck{elig: elig, segments: segments}
	registered := false
	defer func() {
		if registered {
			s.metaMu.Lock()
			delete(s.indexedAcks, batch)
			s.metaMu.Unlock()
		}
	}()
	var scanGen, schedBytes uint64
	err := s.applyIndex(func(w IndexWriter) error {
		clear(segments)
		clear(backlog)
		schedBytes = 0

		// relocation and SST ingest use the same index writer.  a reference
		// saved at claim time can already point at a recycled segment.
		var it IndexIter
		// the memory backend copies the entire range when it opens an
		// iterator.  use point reads there to keep work bounded by batch size.
		if _, mem := s.index.(*memBackend); !mem && s.cfg.Mem == nil {
			var err error
			it, err = s.index.NewIter([]byte{FamilyOrder}, []byte{FamilyExactItem + 1})
			if err != nil {
				return err
			}
			defer func() { _ = it.Close() }()
		}
		get := func(key []byte) ([]byte, error) {
			if it == nil {
				v, ok, err := s.index.Get(key)
				if err == nil && !ok {
					return nil, errNotIndexed
				}
				return v, err
			}
			if !it.SeekGE(key) || !bytes.Equal(it.LogicalKey(), key) {
				if err := it.Error(); err != nil {
					return nil, err
				}
				return nil, errNotIndexed
			}
			v := it.Value()
			return v, it.Error()
		}
		type itemMeta struct {
			groupIDHash uint64
			flags       uint16
		}
		metas := make([]itemMeta, len(items))
		var order [OrderKeyLen]byte
		var exact [ExactItemKeyLen]byte
		var eligibility [EligibilityKeyLen]byte
		var val [EligibilityValLen]byte
		for i, item := range items {
			okey := EncodeOrderKey(&order, item.QueueID, item.AtMS, item.ItemKey)
			raw, err := get(okey)
			if err != nil {
				return err
			}
			ov, err := DecodeOrderVal(raw)
			if err != nil {
				return err
			}
			if ov.EnqueueSeq != item.EnqueueSeq {
				return errNotIndexed
			}
			xkey := EncodeExactItemKey(&exact, item.QueueID, item.ItemKey, item.EnqueueSeq)
			raw, err = get(xkey)
			if err != nil {
				return err
			}
			ev, err := DecodeExactItemVal(raw)
			if err != nil {
				return err
			}
			if ev.Ref != ov.Ref || ev.AtMS != item.AtMS || ev.Ref.SegmentID == 0 {
				return errNotIndexed
			}
			metas[i] = itemMeta{groupIDHash: ev.GroupIDHash, flags: ev.Flags}
			d := segments[ev.Ref.SegmentID]
			d.count++
			d.bytes += uint64(ev.EncodedLen)
			segments[ev.Ref.SegmentID] = d
			backlog[item.QueueID] += int64(ev.EncodedLen)
			if err := w.Delete(okey); err != nil {
				return err
			}
			if err := w.Delete(xkey); err != nil {
				return err
			}
		}
		for k, n := range elig {
			key := EncodeEligibilityKey(&eligibility, k.atMS, k.queueID)
			raw, err := get(key)
			if err != nil {
				return err
			}
			count, lo, hi, err := DecodeEligibilityVal(raw)
			if err != nil {
				return err
			}
			if count < n {
				return errNotIndexed
			}
			if count == n {
				if err := w.Delete(key); err != nil {
					return err
				}
			} else {
				if err := w.Set(key, EncodeEligibilityVal(&val, count-n, lo, hi)); err != nil {
					return err
				}
				schedBytes += EligibilityKeyLen + EligibilityValLen
			}
		}

		manifests := make([]SegmentManifest, 0, len(segments))
		if err := func() error {
			s.metaMu.Lock()
			defer s.metaMu.Unlock()
			if s.closed {
				return ErrClosed
			}
			for i, item := range items {
				if s.isCanceledMetaLocked(item.QueueID, metas[i].groupIDHash, item.EnqueueSeq, metas[i].flags) {
					return errNotIndexed
				}
				ek := exactKey{item.QueueID, item.ItemKey, item.EnqueueSeq}
				ok := orderKey{item.QueueID, item.AtMS, item.ItemKey}
				if s.inFlightDeleted[ek] != 0 || s.bufferedItems[ek] != nil || s.pendingExact[ek] != nil || s.flushingExact[ek] != nil ||
					s.bufferedByQueue[item.QueueID][ok] != nil || s.pendingByQueue[item.QueueID][ok] != nil || s.flushingByQueue[item.QueueID][ok] != nil {
					return errNotIndexed
				}
			}

			for segID, d := range segments {
				m, ok := s.manifests[segID]
				if !ok {
					return errNotIndexed
				}
				pending, overlap := s.pendingIndexedAckDeltaMetaLocked(segID)
				if m.LiveCount < pending.count || m.LiveCount-pending.count < d.count ||
					m.LiveBytes < pending.bytes || m.LiveBytes-pending.bytes < d.bytes {
					return errNotIndexed
				}
				m = applyAckDeltaToManifest(m, pending)
				m = applyAckDeltaToManifest(m, d)
				if overlap {
					s.dirtyManifests[segID] = struct{}{}
				}
				manifests = append(manifests, m)
			}
			if s.indexedAcks == nil {
				s.indexedAcks = make(map[*indexedAck]struct{})
			}
			s.indexedAcks[batch] = struct{}{}
			registered = true
			if s.buildActive {
				for k := range elig {
					s.buildModifiedElig[k] = struct{}{}
				}
			}
			scanGen = s.scanHeadGen
			s.recordDirtyApplyMetaLocked(walSeq)
			return nil
		}(); err != nil {
			return err
		}
		var mk [SegmentManifestKeyL]byte
		var mv [SegmentManifestValL]byte
		var writeErr error
		for _, m := range manifests {
			if err := w.Set(EncodeSegmentManifestKey(&mk, m.SegmentID), EncodeSegmentManifestVal(&mv, m)); err != nil {
				writeErr = err
				break
			}
		}
		if writeErr == nil && tombstones != nil {
			writeErr = tombstones(w)
		}
		if writeErr != nil {
			s.metaMu.Lock()
			delete(s.indexedAcks, batch)
			registered = false
			s.metaMu.Unlock()
			return writeErr
		}
		return nil
	})
	if errors.Is(err, errNotIndexed) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	// keep the higher live count until the batch commits.  GC must
	// never recycle a segment on a failed write.  apply only the delta
	// because a spill can add records while the index writer commits.
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	batch.committed = true
	delete(s.indexedAcks, batch)
	registered = false
	for segID, d := range segments {
		if m, exists := s.manifests[segID]; exists {
			m.LiveCount -= min(m.LiveCount, d.count)
			m.LiveBytes -= min(m.LiveBytes, d.bytes)
			m.DeadCount += d.count
			s.manifests[segID] = m
		}
	}
	for q, n := range backlog {
		if s.queueBacklogBytes[q] <= n {
			delete(s.queueBacklogBytes, q)
		} else {
			s.queueBacklogBytes[q] -= n
		}
	}
	if !s.closed && !s.buildActive && s.scanHeadGen == scanGen {
		for _, item := range items {
			if floor, ok := s.scanHeadFloor[item.QueueID]; ok && floor.atMS == item.AtMS && floor.itemKey == item.ItemKey {
				if next, ok := nextOrderFloor(item.AtMS, item.ItemKey); ok {
					s.scanHeadFloor[item.QueueID] = next
				}
			}
		}
	}
	s.statsSchedIndexBytes.Add(schedBytes)
	s.statsMetaIndexBytes.Add(uint64(len(segments)) * (SegmentManifestKeyL + SegmentManifestValL))
	return true, nil
}
