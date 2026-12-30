package memory

import (
	"math/rand/v2"
	"sync"
	"sync/atomic"
)

const (
	// reqPageBits sizes a requestState arena page at 512 entries (~40 KB).
	// Smaller pages keep per-shard currentPage overhead modest across 256-shard
	// nodes and let housekeeping reclaim pages sooner.
	reqPageBits = 9
	reqPageSize = 1 << reqPageBits
)

type reqSlot struct {
	state atomic.Uint32 // slotEmpty, slotLive, slotTaken
	rs    requestState
}

type reqPage struct {
	slots [reqPageSize]reqSlot
}

func (p *reqPage) allTaken() bool {
	for i := range p.slots {
		if p.slots[i].state.Load() != slotTaken {
			return false
		}
	}
	return true
}

// reqArena stores requestState entries in sharded, write-once pages addressed
// by a monotonic uint64 handle.  slab slots store this uint64 handle instead
// of a *requestState pointer, making slab pages pointer-free (noscan) so the
// Go garbage collector never scans live lease pages.
//
// An entry's non-pointer requestState fields are never mutated after
// publication.  rs.set is stored atomically and cleared to nil on release so
// taken slots in long-lived current pages do not pin evicted constraintSet
// trees in heap while concurrent readers stay race-free without locks.
type reqArena struct {
	shards [slabShards]seqShard
	pages  sync.Map // uint64 page index -> *reqPage
}

// alloc reserves a fresh requestState slot and returns its handle and pointer.
// The caller populates *rs and then calls publish(id) before exposing id to
// other goroutines.
func (a *reqArena) alloc() (uint64, *requestState) {
	shard := int(rand.Uint32() % slabShards)
	id := uint64(shard)<<shardShift | a.shards[shard].next.Add(1)
	p := a.pageFor(id)
	sl := &p.slots[id&(reqPageSize-1)]
	return id, &sl.rs
}

// clone allocates a fresh requestState entry copying src's metadata with
// active=1 and publishes it.  ExtendLease and RecExtend use it so an extended
// lease moves off its original arena page and allows old pages to be freed.
func (a *reqArena) clone(src *requestState) (uint64, *requestState) {
	id, dst := a.alloc()
	dst.set.Store(src.set.Load())
	dst.requestedAmount = src.requestedAmount
	dst.grantedAmount = src.grantedAmount
	dst.maximumLifetime = src.maximumLifetime
	dst.source = src.source
	dst.route = src.route
	dst.active.Store(1)
	a.publish(id)
	return id, dst
}

// publish marks the slot for id as live after its requestState has been filled.
func (a *reqArena) publish(id uint64) {
	p := a.page(id)
	if p != nil {
		p.slots[id&(reqPageSize-1)].state.Store(slotLive)
	}
}

// get returns the requestState for id while its page is still present, or nil.
func (a *reqArena) get(id uint64) *requestState {
	if id == 0 {
		return nil
	}
	p := a.page(id)
	if p == nil {
		return nil
	}
	return &p.slots[id&(reqPageSize-1)].rs
}

// release clears the constraintSet pointer and marks the requestState for id
// as taken so evicted constraintSets can be collected immediately and the page
// can be reclaimed by housekeeping once all entries in it are taken.
func (a *reqArena) release(id uint64) {
	if id == 0 {
		return
	}
	p := a.page(id)
	if p != nil {
		sl := &p.slots[id&(reqPageSize-1)]
		sl.rs.set.Store(nil)
		sl.state.Store(slotTaken)
	}
}

func (a *reqArena) pageFor(id uint64) *reqPage {
	idx := id >> reqPageBits
	if v, ok := a.pages.Load(idx); ok {
		return v.(*reqPage)
	}
	np := &reqPage{}
	shard := id >> shardShift
	if idx == shard<<(shardShift-reqPageBits) {
		np.slots[0].state.Store(slotTaken)
	}
	v, _ := a.pages.LoadOrStore(idx, np)
	return v.(*reqPage)
}

func (a *reqArena) page(id uint64) *reqPage {
	v, ok := a.pages.Load(id >> reqPageBits)
	if !ok {
		return nil
	}
	return v.(*reqPage)
}

func (a *reqArena) currentPage(shard int) uint64 {
	return (uint64(shard)<<shardShift | a.shards[shard].next.Load()) >> reqPageBits
}

// freePages drops every page that is not its shard's current allocation page
// and has every slot marked taken.
func (a *reqArena) freePages() (freed int) {
	a.pages.Range(func(k, v any) bool {
		idx, p := k.(uint64), v.(*reqPage)
		shard := int(idx >> (shardShift - reqPageBits))
		if idx == a.currentPage(shard) || !p.allTaken() {
			return true
		}
		if a.pages.CompareAndDelete(k, v) {
			freed++
		}
		return true
	})
	return freed
}

// pageCount is for tests.
func (a *reqArena) pageCount() int {
	n := 0
	a.pages.Range(func(any, any) bool { n++; return true })
	return n
}
