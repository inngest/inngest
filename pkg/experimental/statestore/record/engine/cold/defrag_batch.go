package cold

import (
	"slices"
	"time"
)

const (
	defragBatchSize   = 64
	defragOldInterval = 8
)

// DefragBatch keeps a bounded set of sealed blocks for one maintenance worker.
// the store checks each block again before use because a reader can pin it
// or another worker can recycle it between calls.
type DefragBatch struct {
	refs                   [defragBatchSize]BlockRef
	next, count, remaining int
	afterAbort             uint32
	retired                bool
	copiedBytes            int64
	abortDelay             time.Duration
}

// Remaining estimates how many candidates the worker has yet to try.
// it includes blocks beyond this batch so the worker can schedule another pass.
func (b *DefragBatch) Remaining() int { return b.remaining }

// CopiedBytes counts record bytes written by the last DefragNext call.
// an aborted relocation also uses disk bandwidth.
func (b *DefragBatch) CopiedBytes() int64 { return b.copiedBytes }

// AbortDelay covers writes that finished before a relocation failed.
// the worker can service WAL flushes during this delay.
func (b *DefragBatch) AbortDelay() time.Duration { return b.abortDelay }

func (b *DefragBatch) recordCopy(s *Store, bytes int64) {
	s.defragCopiedBytes.Add(uint64(bytes))
	if b != nil {
		b.copiedBytes += bytes
	}
}

// Reset discards the saved candidates when the worker changes stores.
func (b *DefragBatch) Reset() { *b = DefragBatch{} }

func (m *blockSlot) defragEligible(now uint32) bool {
	if m.State != BlockSealed || m.PinnedCount > 0 || m.readPins.Load() > 0 || m.recycling || now < m.tombRetrySec {
		return false
	}
	return m.LiveBytes < BlockSize/2 || (m.LiveBytes < BlockSize*95/100 &&
		now >= m.CreatedSec && now-m.CreatedSec >= SleeperForceDefragAgeSec)
}

type defragCandidate struct {
	ref BlockRef
	key uint32
}

func (c defragCandidate) before(other defragCandidate) bool {
	if c.key != other.key {
		return c.key < other.key
	}
	return c.ref.BlockID < other.ref.BlockID
}

// keepCandidate drops the last entry when the list is full so the worker
// needs the same amount of memory even when every block is eligible.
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
	consider := func(m *blockSlot) {
		if m == nil || !m.defragEligible(now) {
			return
		}
		b.remaining++
		ref := BlockRef{BlockID: m.BlockID, BlockEpoch: m.BlockEpoch}
		key := m.LiveBytes
		if after != 0 {
			// rotate only when the previous batch retired nothing.
			// otherwise an occasional abort would displace older blocks.
			key = m.BlockID - after - 1
		} else if m.LiveBytes != 0 {
			old = keepCandidate(old, defragCandidate{ref, m.CreatedSec})
		}
		small = keepCandidate(small, defragCandidate{ref, key})
	}

	// release the read lock between groups so a large block table does
	// not stall writers.  use the map for large gaps in recovered file IDs.
	const group = 256
	s.mu.RLock()
	end := min(s.nextBlockID, MaxBlockID+1)
	if int(end) > 2*len(s.blocks)+group {
		for _, m := range s.blocks {
			consider(m)
		}
	} else {
		for id := uint32(1); id < end; id++ {
			if id%group == 0 {
				s.mu.RUnlock()
				s.mu.RLock()
			}
			consider(s.blocks[id])
		}
	}
	s.mu.RUnlock()

	// reserve every eighth slot for an older block with live records.
	// otherwise new empty blocks can keep those records waiting forever.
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

func (b *DefragBatch) takeLocked(s *Store) *blockSlot {
	now := s.nowSec()
	for b.next < b.count {
		ref := b.refs[b.next]
		b.next++
		b.remaining--
		m := s.blocks[ref.BlockID]
		if m != nil && m.BlockEpoch == ref.BlockEpoch && m.defragEligible(now) {
			return m
		}
	}
	return nil
}
