package cold

import (
	"slices"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
)

const (
	defragBatchSize   = 64
	defragOldInterval = 8
)

// DefragBatch keeps a bounded set of sealed segments for one maintenance worker.
// The store re-checks each segment before use because a reader/snapshot can pin
// it or another worker can recycle it between calls.
type DefragBatch struct {
	refs                   [defragBatchSize]BlockRef
	next, count, remaining int
	afterAbort             uint64
	retired                bool
	copiedBytes            int64
	abortDelay             time.Duration
}

// Remaining estimates how many candidates the worker has yet to try.
func (b *DefragBatch) Remaining() int { return b.remaining }

// CopiedBytes counts record bytes written by the last DefragNext call.
func (b *DefragBatch) CopiedBytes() int64 { return b.copiedBytes }

// AbortDelay covers writes that finished before a relocation failed.
func (b *DefragBatch) AbortDelay() time.Duration { return b.abortDelay }

func (b *DefragBatch) recordCopy(s *Store, bytes int64) {
	s.defragCopiedBytes.Add(uint64(bytes))
	if b != nil {
		b.copiedBytes += bytes
	}
}

// Reset discards the saved candidates when the worker changes stores.
func (b *DefragBatch) Reset() { *b = DefragBatch{} }

func (s *Store) segDefragEligibleLocked(info coldlog.SegmentInfo, m *segMetaEntry, now uint32, curRecycleGen uint64) bool {
	if !info.Sealed || info.EligibleGC || info.ReadPins > 0 || info.SnapPins > 0 || info.MovePins > 0 || info.RelocPins > 0 {
		return false
	}
	if info.Flags&coldlog.SegFlagOversizedSingle != 0 || info.StreamKind == StreamKindRunOversized {
		return false
	}
	var (
		liveBytes  uint64
		createdSec uint32
	)
	if m != nil {
		if m.defragging || m.eligibleGC {
			return false
		}
		if info.StreamKind == StreamKindRunTomb && m.tombRetrySec > 0 && now < m.tombRetrySec && m.tombRetryRecycleGen == curRecycleGen {
			return false
		}
		liveBytes = m.liveBytes
		createdSec = m.createdSec
	} else if info.CreatedMS > 0 {
		createdSec = uint32(info.CreatedMS / 1000)
	}
	return liveBytes < s.segmentTargetBytes/2 || (liveBytes < s.segmentTargetBytes*95/100 &&
		now >= createdSec && now-createdSec >= SleeperForceDefragAgeSec)
}

type defragCandidate struct {
	ref BlockRef
	key uint64
}

func (c defragCandidate) before(other defragCandidate) bool {
	if c.key != other.key {
		return c.key < other.key
	}
	return c.ref.BlockID < other.ref.BlockID
}

func keepCandidate(list []defragCandidate, c defragCandidate) []defragCandidate {
	if len(list) == cap(list) {
		if !c.before(list[len(list)-1]) {
			return list
		}
		list = list[:len(list)-1]
	}
	i := len(list)
	for i > 0 && c.before(list[i-1]) {
		i--
	}
	return slices.Insert(list, i, c)
}

func (b *DefragBatch) fill(s *Store) {
	now := s.nowSec()
	var bySize [defragBatchSize]defragCandidate
	var byAge [defragBatchSize / defragOldInterval]defragCandidate
	small, old := bySize[:0], byAge[:0]
	after := b.afterAbort
	b.Reset()

	segs := s.clog.ListSegments()

	s.mu.RLock()
	curRecycleGen := s.runSegRecycleGen
	for _, info := range segs {
		m := s.segMeta[info.SegmentID]
		if !s.segDefragEligibleLocked(info, m, now, curRecycleGen) {
			continue
		}
		b.remaining++
		ref := BlockRef{BlockID: info.SegmentID, BlockEpoch: info.SegmentID}
		var liveBytes uint64
		var createdSec uint32
		if m != nil {
			liveBytes = m.liveBytes
			createdSec = m.createdSec
		} else if info.CreatedMS > 0 {
			createdSec = uint32(info.CreatedMS / 1000)
		}
		key := liveBytes
		if after != 0 {
			key = info.SegmentID - after - 1
		} else if liveBytes != 0 {
			old = keepCandidate(old, defragCandidate{ref: ref, key: uint64(createdSec)})
		}
		small = keepCandidate(small, defragCandidate{ref: ref, key: key})
	}
	s.mu.RUnlock()

	for len(small) > 0 && b.count < len(b.refs) {
		var ref BlockRef
		if (b.count+1)%defragOldInterval == 0 && len(old) > 0 {
			ref, old = old[0].ref, old[1:]
		} else {
			ref, small = small[0].ref, small[1:]
		}
		if !slices.Contains(b.refs[:b.count], ref) {
			b.refs[b.count] = ref
			b.count++
		}
	}
}

func (b *DefragBatch) take(s *Store) (uint64, bool) {
	now := s.nowSec()
	for b.next < b.count {
		ref := b.refs[b.next]
		b.next++
		b.remaining--
		info, ok := s.clog.SegmentInfo(ref.BlockID)
		if !ok {
			continue
		}
		s.mu.RLock()
		m := s.segMeta[ref.BlockID]
		eligible := s.segDefragEligibleLocked(info, m, now, s.runSegRecycleGen)
		s.mu.RUnlock()
		if eligible {
			return ref.BlockID, true
		}
	}
	return 0, false
}
