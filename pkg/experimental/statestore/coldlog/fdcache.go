package coldlog

import (
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

var nextFDCacheStoreID atomic.Uint64

type sharedFDKey struct {
	storeID uint64
	name    string
}

type fdEntry struct {
	key      sharedFDKey
	file     sys.File
	inUse    int32
	closing  bool
	closedCh chan struct{}
	prev     *fdEntry
	next     *fdEntry
}

// FDCacheStats reports point-in-time occupancy and cumulative counters for a
// SharedFDCache.
type FDCacheStats struct {
	// OpenCount is the number of active cached FDs currently resident in the
	// LRU map (len(byKey)). Total live OS FDs held by this cache is
	// OpenCount + DrainingCount.
	OpenCount int
	// DrainingCount is the number of evicted or closing FDs waiting for
	// in-flight I/O or Close to finish.
	DrainingCount int
	// StoreCount is the number of distinct Store instances currently holding
	// active, draining, or in-flight opening entries in this cache.
	StoreCount int
	// Hits is the cumulative count of fast-path cache hits in acquire.
	Hits uint64
	// Misses is the cumulative count of cache misses triggering fs.Open.
	Misses uint64
	// Evictions is the cumulative count of LRU capacity evictions in acquire.
	Evictions uint64
}

// SharedFDCache is a node-wide bounded, refcounted open-file-descriptor LRU
// cache safe for concurrent use across multiple Store instances. Entries are
// keyed per store and segment filename so stores never collide, and an entry
// with in-flight I/O is never closed until its last active user releases it.
type SharedFDCache struct {
	maxOpen int

	mu              lockrank.Mutex[lockrank.ColdLogIO]
	closed          bool
	byKey           map[sharedFDKey]*fdEntry
	byStore         map[uint64]map[string]*fdEntry
	draining        map[sharedFDKey][]*fdEntry
	drainingByStore map[uint64]map[*fdEntry]struct{}
	openingCount    int
	openingByKey    map[sharedFDKey]int
	openingByStore  map[uint64]int
	openDoneCh      chan struct{}
	head            *fdEntry
	tail            *fdEntry
	hits            uint64
	misses          uint64
	evictions       uint64
}

// NewSharedFDCache creates a SharedFDCache bounded to maxOpen open file
// descriptors. If maxOpen <= 0, DefaultMaxOpenFDs is used.
func NewSharedFDCache(maxOpen int) *SharedFDCache {
	if maxOpen <= 0 {
		maxOpen = DefaultMaxOpenFDs
	}
	return &SharedFDCache{
		maxOpen:         maxOpen,
		byKey:           make(map[sharedFDKey]*fdEntry, maxOpen),
		byStore:         make(map[uint64]map[string]*fdEntry),
		draining:        make(map[sharedFDKey][]*fdEntry),
		drainingByStore: make(map[uint64]map[*fdEntry]struct{}),
		openingByKey:    make(map[sharedFDKey]int),
		openingByStore:  make(map[uint64]int),
	}
}

// MaxOpenFDs returns the configured open file descriptor cap.
func (c *SharedFDCache) MaxOpenFDs() int {
	return c.maxOpen
}

// OpenCount returns the number of currently cached plus draining entries across
// all stores sharing this cache.
func (c *SharedFDCache) OpenCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := len(c.byKey)
	for _, list := range c.draining {
		n += len(list)
	}
	return n
}

// Stats returns a point-in-time snapshot of cache occupancy and counters.
func (c *SharedFDCache) Stats() FDCacheStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	drainingCount := 0
	for _, list := range c.draining {
		drainingCount += len(list)
	}
	storeCount := len(c.byStore)
	for sid := range c.drainingByStore {
		if _, ok := c.byStore[sid]; !ok {
			storeCount++
		}
	}
	for sid := range c.openingByStore {
		if _, ok := c.byStore[sid]; !ok {
			if _, ok2 := c.drainingByStore[sid]; !ok2 {
				storeCount++
			}
		}
	}
	return FDCacheStats{
		OpenCount:     len(c.byKey),
		DrainingCount: drainingCount,
		StoreCount:    storeCount,
		Hits:          c.hits,
		Misses:        c.misses,
		Evictions:     c.evictions,
	}
}

// Close marks the cache closed, evicts all entries across all stores, and waits
// for all in-flight opens, active users, and closing handles to complete.
func (c *SharedFDCache) Close() {
	for {
		var immediate []*fdEntry
		var waits []chan struct{}
		var openWait chan struct{}

		c.mu.Lock()
		c.closed = true
		for _, e := range c.byKey {
			c.moveToDrainingLocked(e)
			if e.inUse == 0 {
				immediate = append(immediate, e)
			}
		}
		if len(immediate) == 0 {
			for _, list := range c.draining {
				for _, d := range list {
					if d.closedCh == nil {
						d.closedCh = make(chan struct{})
					}
					waits = append(waits, d.closedCh)
				}
			}
			if c.openingCount > 0 {
				if c.openDoneCh == nil {
					c.openDoneCh = make(chan struct{})
				}
				openWait = c.openDoneCh
			}
		}
		c.mu.Unlock()

		if len(immediate) > 0 {
			c.closeDrainingBatch(immediate)
			continue
		}
		if len(waits) == 0 && openWait == nil {
			return
		}
		for _, ch := range waits {
			<-ch
		}
		if openWait != nil {
			<-openWait
		}
	}
}

func (c *SharedFDCache) acquire(fc *fdCache, name string) (*fdEntry, error) {
	key := sharedFDKey{storeID: fc.storeID, name: name}

	c.mu.Lock()
	if c.closed || fc.closed {
		c.mu.Unlock()
		return nil, ErrClosed
	}
	if e, ok := c.byKey[key]; ok {
		e.inUse++
		c.hits++
		c.moveToFrontLocked(e)
		c.mu.Unlock()
		return e, nil
	}
	c.misses++
	fs := fc.fs
	c.openingCount++
	c.openingByKey[key]++
	c.openingByStore[key.storeID]++
	c.mu.Unlock()

	openTracked := true
	defer func() {
		if openTracked {
			c.finishOpen(key)
		}
	}()

	f, err := fs.Open(name)
	if err != nil {
		return nil, err
	}

	var victims []*fdEntry
	c.mu.Lock()
	if c.closed || fc.closed {
		c.mu.Unlock()
		_ = f.Close()
		return nil, ErrClosed
	}
	if existing, ok := c.byKey[key]; ok {
		existing.inUse++
		c.moveToFrontLocked(existing)
		c.mu.Unlock()
		closedOK := false
		defer func() {
			if !closedOK {
				c.release(existing)
			}
		}()
		_ = f.Close()
		closedOK = true
		return existing, nil
	}
	e := &fdEntry{
		key:   key,
		file:  f,
		inUse: 1,
	}
	c.insertLocked(e)
	c.finishOpenLocked(key)
	openTracked = false

	for len(c.byKey) > c.maxOpen {
		victim := c.pickEvictVictimLocked(e)
		if victim == nil {
			break
		}
		c.evictions++
		c.moveToDrainingLocked(victim)
		if victim.inUse == 0 {
			victims = append(victims, victim)
		}
	}
	c.mu.Unlock()

	if len(victims) > 0 {
		ok := false
		defer func() {
			if !ok {
				c.release(e)
			}
		}()
		c.closeDrainingBatch(victims)
		ok = true
	}
	return e, nil
}

func (c *SharedFDCache) finishOpen(key sharedFDKey) {
	c.mu.Lock()
	c.finishOpenLocked(key)
	c.mu.Unlock()
}

func (c *SharedFDCache) finishOpenLocked(key sharedFDKey) {
	assertInvariant(c.openingCount > 0, "SharedFDCache openingCount underflow")
	c.openingCount--
	if rem := c.openingByKey[key] - 1; rem <= 0 {
		delete(c.openingByKey, key)
	} else {
		c.openingByKey[key] = rem
	}
	if rem := c.openingByStore[key.storeID] - 1; rem <= 0 {
		delete(c.openingByStore, key.storeID)
	} else {
		c.openingByStore[key.storeID] = rem
	}
	if c.openDoneCh != nil {
		close(c.openDoneCh)
		c.openDoneCh = nil
	}
}

func (c *SharedFDCache) closeDrainingBatch(entries []*fdEntry) {
	nextIdx := 0
	defer func() {
		// If a Close panics mid-batch, still drain and wake remaining entries
		// so Close, closeStore, and evictAndWait cannot wedge permanently.
		for i := nextIdx; i < len(entries); i++ {
			c.discardDrainingEntry(entries[i])
		}
	}()
	for nextIdx < len(entries) {
		e := entries[nextIdx]
		nextIdx++
		c.closeDrainingEntry(e)
	}
}

func (c *SharedFDCache) discardDrainingEntry(e *fdEntry) {
	c.mu.Lock()
	e.file = nil
	c.removeDrainingLocked(e)
	doneCh := e.closedCh
	c.mu.Unlock()
	if doneCh != nil {
		close(doneCh)
	}
}

func (c *SharedFDCache) closeDrainingEntry(e *fdEntry) {
	// Capture and close file off-lock, then remove from draining and wake waiters
	// via defer so a panic inside Close never wedges evictAndWait or Close.
	c.mu.Lock()
	f := e.file
	e.file = nil
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		c.removeDrainingLocked(e)
		doneCh := e.closedCh
		c.mu.Unlock()

		if doneCh != nil {
			close(doneCh)
		}
	}()

	if f != nil {
		_ = f.Close()
	}
}

func (c *SharedFDCache) release(e *fdEntry) {
	if e == nil {
		return
	}
	var shouldClose bool

	c.mu.Lock()
	assertInvariant(e.inUse > 0, "SharedFDCache release with non-positive inUse")
	e.inUse--
	if e.inUse == 0 && e.closing {
		shouldClose = true
	}
	c.mu.Unlock()

	if shouldClose {
		c.closeDrainingEntry(e)
	}
}

func (c *SharedFDCache) evictAndWait(storeID uint64, name string) {
	key := sharedFDKey{storeID: storeID, name: name}
	for {
		var immediate []*fdEntry
		var waits []chan struct{}
		var openWait chan struct{}

		c.mu.Lock()
		if e, ok := c.byKey[key]; ok {
			c.moveToDrainingLocked(e)
			if e.inUse == 0 {
				immediate = append(immediate, e)
			}
		}
		if len(immediate) == 0 {
			for _, d := range c.draining[key] {
				if d.closedCh == nil {
					d.closedCh = make(chan struct{})
				}
				waits = append(waits, d.closedCh)
			}
			if c.openingByKey[key] > 0 {
				if c.openDoneCh == nil {
					c.openDoneCh = make(chan struct{})
				}
				openWait = c.openDoneCh
			}
		}
		c.mu.Unlock()

		if len(immediate) > 0 {
			c.closeDrainingBatch(immediate)
			continue
		}
		if len(waits) == 0 && openWait == nil {
			return
		}
		for _, ch := range waits {
			<-ch
		}
		if openWait != nil {
			<-openWait
		}
	}
}

func (c *SharedFDCache) closeStore(fc *fdCache) {
	storeID := fc.storeID
	for {
		var immediate []*fdEntry
		var waits []chan struct{}
		var openWait chan struct{}

		c.mu.Lock()
		fc.closed = true
		if sm := c.byStore[storeID]; len(sm) > 0 {
			for _, e := range sm {
				c.moveToDrainingLocked(e)
				if e.inUse == 0 {
					immediate = append(immediate, e)
				}
			}
		}
		if len(immediate) == 0 {
			for d := range c.drainingByStore[storeID] {
				if d.closedCh == nil {
					d.closedCh = make(chan struct{})
				}
				waits = append(waits, d.closedCh)
			}
			if c.openingByStore[storeID] > 0 {
				if c.openDoneCh == nil {
					c.openDoneCh = make(chan struct{})
				}
				openWait = c.openDoneCh
			}
		}
		c.mu.Unlock()

		if len(immediate) > 0 {
			c.closeDrainingBatch(immediate)
			continue
		}
		if len(waits) == 0 && openWait == nil {
			return
		}
		for _, ch := range waits {
			<-ch
		}
		if openWait != nil {
			<-openWait
		}
	}
}

func (c *SharedFDCache) storeOpenCount(storeID uint64) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.byStore[storeID]) + len(c.drainingByStore[storeID])
}

func (c *SharedFDCache) insertLocked(e *fdEntry) {
	c.byKey[e.key] = e
	sm := c.byStore[e.key.storeID]
	if sm == nil {
		sm = make(map[string]*fdEntry)
		c.byStore[e.key.storeID] = sm
	}
	sm[e.key.name] = e
	c.pushFrontLocked(e)
}

func (c *SharedFDCache) moveToDrainingLocked(e *fdEntry) {
	c.removeFromListLocked(e)
	delete(c.byKey, e.key)
	if sm := c.byStore[e.key.storeID]; sm != nil {
		delete(sm, e.key.name)
		if len(sm) == 0 {
			delete(c.byStore, e.key.storeID)
		}
	}
	e.closing = true
	c.draining[e.key] = append(c.draining[e.key], e)
	ds := c.drainingByStore[e.key.storeID]
	if ds == nil {
		ds = make(map[*fdEntry]struct{})
		c.drainingByStore[e.key.storeID] = ds
	}
	ds[e] = struct{}{}
}

func (c *SharedFDCache) pickEvictVictimLocked(exclude *fdEntry) *fdEntry {
	for cur := c.tail; cur != nil; cur = cur.prev {
		if cur != exclude && cur.inUse == 0 {
			return cur
		}
	}
	for cur := c.tail; cur != nil; cur = cur.prev {
		if cur != exclude {
			return cur
		}
	}
	return nil
}

func (c *SharedFDCache) pushFrontLocked(e *fdEntry) {
	e.prev = nil
	e.next = c.head
	if c.head != nil {
		c.head.prev = e
	} else {
		c.tail = e
	}
	c.head = e
}

func (c *SharedFDCache) removeFromListLocked(e *fdEntry) {
	if e.prev != nil {
		e.prev.next = e.next
	} else if c.head == e {
		c.head = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else if c.tail == e {
		c.tail = e.prev
	}
	e.prev = nil
	e.next = nil
}

func (c *SharedFDCache) moveToFrontLocked(e *fdEntry) {
	if c.head == e {
		return
	}
	c.removeFromListLocked(e)
	c.pushFrontLocked(e)
}

func (c *SharedFDCache) removeDrainingLocked(target *fdEntry) {
	list := c.draining[target.key]
	for i, e := range list {
		if e == target {
			list[i] = list[len(list)-1]
			list[len(list)-1] = nil
			list = list[:len(list)-1]
			if len(list) == 0 {
				delete(c.draining, target.key)
			} else {
				c.draining[target.key] = list
			}
			break
		}
	}
	if ds := c.drainingByStore[target.key.storeID]; ds != nil {
		delete(ds, target)
		if len(ds) == 0 {
			delete(c.drainingByStore, target.key.storeID)
		}
	}
}

// fdCache is a per-Store view backed by either an injected SharedFDCache or a
// private SharedFDCache owned by the Store.
type fdCache struct {
	shared  *SharedFDCache
	owned   bool
	storeID uint64
	fs      sys.FileStore
	closed  bool // guarded by shared.mu
}

func newFDCache(fs sys.FileStore, maxOpen int, shared *SharedFDCache) *fdCache {
	owned := false
	if shared == nil {
		shared = NewSharedFDCache(maxOpen)
		owned = true
	}
	return &fdCache{
		shared:  shared,
		owned:   owned,
		storeID: nextFDCacheStoreID.Add(1),
		fs:      fs,
	}
}

func (c *fdCache) acquire(name string) (*fdEntry, error) {
	return c.shared.acquire(c, name)
}

func (c *fdCache) release(e *fdEntry) {
	c.shared.release(e)
}

func (c *fdCache) evictAndWait(name string) {
	c.shared.evictAndWait(c.storeID, name)
}

func (c *fdCache) closeAll() {
	if c.owned {
		c.shared.Close()
		return
	}
	c.shared.closeStore(c)
}

func (c *fdCache) openCount() int {
	return c.shared.storeOpenCount(c.storeID)
}
