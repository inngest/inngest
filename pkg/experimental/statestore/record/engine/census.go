package engine

import (
	"encoding/binary"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/oklog/ulid/v2"
)

var liveRunAgeLimits = [...]time.Duration{
	5 * time.Minute, time.Hour, 6 * time.Hour, 24 * time.Hour,
	7 * 24 * time.Hour, 30 * 24 * time.Hour, 90 * 24 * time.Hour, 365 * 24 * time.Hour,
}

// LiveRunCensus groups live runs and their estimated storage by age at observation.
type LiveRunCensus struct {
	Runs, Bytes    [len(liveRunAgeLimits) + 1]int64
	term, stageGen uint64
}

func (c *LiveRunCensus) current(e *Engine) bool {
	return c.term == e.Term() && c.stageGen == e.rt.StageGen() && !e.isFenced() && !e.rt.ReplicaOnly()
}

// LiveRunCensus returns zeroes until the primary finishes a scan.  a fence
// invalidates the result even if the same term resumes after a reset.
func (e *Engine) LiveRunCensus() LiveRunCensus {
	if c := e.liveRunCensus.Load(); c != nil && c.current(e) {
		return *c
	}
	return LiveRunCensus{}
}

type liveRunScan struct {
	census              *LiveRunCensus
	sprig, slot, budget int
}

func (s *liveRunScan) step(e *Engine) {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.isClosing() || e.isFenced() || e.rt.ReplicaOnly() || e.persistencePaused() || e.rt.Wiping() || e.UnhealthyError() != nil {
		return
	}

	start := e.clock.MonoNow()
	now := e.nowMS()
	if s.census == nil || !s.census.current(e) {
		ticks := max(1, int(5*time.Minute/e.maintInterval))
		capacity := int(e.index.Stats().Capacity)
		*s = liveRunScan{
			census: &LiveRunCensus{term: e.Term(), stageGen: e.rt.StageGen()},
			budget: min(64<<10, (capacity+ticks-1)/ticks),
		}
	}

	// charge unused slots to the budget so a sparse index still spreads
	// the work across five minutes.  release the lock between short reads
	// so writes to the same sprig can proceed.
	sprigs := *e.index.sprigs.Load()
	for left := s.budget; left > 0 && s.sprig < len(sprigs); {
		sp := &sprigs[s.sprig]
		sp.mu.RLock()
		end := min(s.slot+left, len(sp.entries))
		if s.slot < int(sp.bumpSlot) {
			end = min(end, s.slot+64, int(sp.bumpSlot))
			for _, ent := range sp.entries[s.slot:end] {
				if ent.IsLive() {
					i := liveRunAgeBucket(now - int64(ulid.ULID(ent.RunID).Time()))
					s.census.Runs[i]++
					s.census.Bytes[i] += e.liveRunBytes(ent, uint32(s.sprig))
				}
			}
		}
		left -= max(0, end-s.slot)
		s.slot = end
		if end == len(sp.entries) {
			s.sprig++
			s.slot = 0
		}
		sp.mu.RUnlock()
		if e.clock.MonoNow()-start >= 5*time.Millisecond {
			break
		}
	}
	if s.sprig == len(sprigs) {
		e.liveRunCensus.Store(s.census)
		s.census = nil
	}
}

func liveRunAgeBucket(ageMS int64) int {
	for i, limit := range liveRunAgeLimits {
		if ageMS <= limit.Milliseconds() {
			return i
		}
	}
	return len(liveRunAgeLimits)
}

// liveRunBytes needs the sprig read lock so a flush cannot free the chunks.
// use the stored payload length for defers to avoid decoding the full list.
func (e *Engine) liveRunBytes(ent RunIndexEntry, hint uint32) int64 {
	if ent.TierState() == TierCold {
		return e.cold.RunBytes(cold.ColdLoc(ent.ColdLoc()))
	}
	a := e.alloc
	a.lifecycleMu.RLock(hint)
	defer a.lifecycleMu.RUnlock(hint)
	head, err := a.sliceHintLocked(SlabHandle(ent.HotHandle()))
	if err != nil {
		return 0
	}
	h, err := decodeHotRunHeader(head)
	if err != nil {
		return 0
	}
	n := int64(len(head)+h.StepDirHandle.Size()) + int64(h.DeferAggBytes)
	for _, cur := range [...]SlabHandle{h.MetaAuxHandle, h.EventsHandle, h.StepInputsHandle, h.StepHeadHandle,
		h.StackHeadHandle, h.PendingHandle, h.DefersHandle, h.InboxHandle} {
		for hops := 0; cur != InvalidHandle && hops < maxChainHops; hops++ {
			chunk, err := a.sliceHintLocked(cur)
			if err != nil {
				break
			}
			n += int64(len(chunk))
			cur = SlabHandle(binary.LittleEndian.Uint64(chunk))
		}
	}
	if h.ColdLoc != 0 {
		n += e.cold.RunBytes(cold.ColdLoc(h.ColdLoc))
	}
	return n
}
