package coldlog

import (
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

type fdEntry struct {
	name     string
	file     sys.File
	inUse    int32
	closing  bool
	closedCh chan struct{}
	prev     *fdEntry
	next     *fdEntry
}

// fdCache is a bounded refcounted open-file-descriptor LRU cache guarded by
// lockrank.ColdLogIO. Evicted entries with in-flight I/O remain open until
// their last active user calls release, and evictAndWait/closeAll wait for
// both in-flight opens and in-flight file closes to complete.
type fdCache struct {
	fs      sys.FileStore
	maxOpen int

	mu            lockrank.Mutex[lockrank.ColdLogIO]
	closed        bool
	byName        map[string]*fdEntry
	draining      map[string][]*fdEntry
	openingCount  int
	openingByName map[string]int
	openDoneCh    chan struct{}
	head          *fdEntry
	tail          *fdEntry
}

func newFDCache(fs sys.FileStore, maxOpen int) *fdCache {
	if maxOpen <= 0 {
		maxOpen = DefaultMaxOpenFDs
	}
	return &fdCache{
		fs:            fs,
		maxOpen:       maxOpen,
		byName:        make(map[string]*fdEntry, maxOpen),
		draining:      make(map[string][]*fdEntry),
		openingByName: make(map[string]int),
	}
}

func (c *fdCache) acquire(name string) (*fdEntry, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, ErrClosed
	}
	if e, ok := c.byName[name]; ok {
		e.inUse++
		c.moveToFrontLocked(e)
		c.mu.Unlock()
		return e, nil
	}
	c.openingCount++
	c.openingByName[name]++
	c.mu.Unlock()

	openTracked := true
	defer func() {
		if openTracked {
			c.finishOpen(name)
		}
	}()

	f, err := c.fs.Open(name)
	if err != nil {
		return nil, err
	}

	var victims []*fdEntry
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		_ = f.Close()
		return nil, ErrClosed
	}
	if existing, ok := c.byName[name]; ok {
		existing.inUse++
		c.moveToFrontLocked(existing)
		c.mu.Unlock()
		_ = f.Close()
		return existing, nil
	}
	e := &fdEntry{
		name:  name,
		file:  f,
		inUse: 1,
	}
	c.byName[name] = e
	c.pushFrontLocked(e)
	c.finishOpenLocked(name)
	openTracked = false

	for len(c.byName) > c.maxOpen {
		victim := c.tail
		if victim == e {
			break
		}
		c.removeFromListLocked(victim)
		delete(c.byName, victim.name)
		victim.closing = true
		c.draining[victim.name] = append(c.draining[victim.name], victim)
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
		for _, v := range victims {
			c.closeDrainingEntry(v)
		}
		ok = true
	}
	return e, nil
}

func (c *fdCache) finishOpen(name string) {
	c.mu.Lock()
	c.finishOpenLocked(name)
	c.mu.Unlock()
}

func (c *fdCache) finishOpenLocked(name string) {
	assertInvariant(c.openingCount > 0, "fdCache openingCount underflow")
	c.openingCount--
	if rem := c.openingByName[name] - 1; rem <= 0 {
		delete(c.openingByName, name)
	} else {
		c.openingByName[name] = rem
	}
	if c.openDoneCh != nil {
		close(c.openDoneCh)
		c.openDoneCh = nil
	}
}

func (c *fdCache) closeDrainingEntry(e *fdEntry) {
	// Capture and close file off-lock, then remove from draining and wake waiters
	// via defer so a panic inside Close never wedges evictAndWait/closeAll.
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

func (c *fdCache) release(e *fdEntry) {
	if e == nil {
		return
	}
	var shouldClose bool

	c.mu.Lock()
	assertInvariant(e.inUse > 0, "fdCache release with non-positive inUse")
	e.inUse--
	if e.inUse == 0 && e.closing {
		shouldClose = true
	}
	c.mu.Unlock()

	if shouldClose {
		c.closeDrainingEntry(e)
	}
}

// evictAndWait removes name from the cache and waits for all in-flight opens,
// active users, and closing handles for name to finish closing.
func (c *fdCache) evictAndWait(name string) {
	for {
		var immediate []*fdEntry
		var waits []chan struct{}
		var openWait chan struct{}

		c.mu.Lock()
		if e, ok := c.byName[name]; ok {
			c.removeFromListLocked(e)
			delete(c.byName, name)
			e.closing = true
			c.draining[name] = append(c.draining[name], e)
			if e.inUse == 0 {
				immediate = append(immediate, e)
			}
		}
		if len(immediate) == 0 {
			for _, d := range c.draining[name] {
				if d.closedCh == nil {
					d.closedCh = make(chan struct{})
				}
				waits = append(waits, d.closedCh)
			}
			if c.openingByName[name] > 0 {
				if c.openDoneCh == nil {
					c.openDoneCh = make(chan struct{})
				}
				openWait = c.openDoneCh
			}
		}
		c.mu.Unlock()

		if len(immediate) > 0 {
			for _, e := range immediate {
				c.closeDrainingEntry(e)
			}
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

// closeAll marks the cache closed, evicts all entries, and waits for all
// in-flight opens, active users, and closing handles to complete.
func (c *fdCache) closeAll() {
	for {
		var immediate []*fdEntry
		var waits []chan struct{}
		var openWait chan struct{}

		c.mu.Lock()
		c.closed = true
		for name, e := range c.byName {
			c.removeFromListLocked(e)
			delete(c.byName, name)
			e.closing = true
			c.draining[name] = append(c.draining[name], e)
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
			for _, e := range immediate {
				c.closeDrainingEntry(e)
			}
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

// openCount returns the number of currently cached plus draining entries.
func (c *fdCache) openCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := len(c.byName)
	for _, list := range c.draining {
		n += len(list)
	}
	return n
}

func (c *fdCache) pushFrontLocked(e *fdEntry) {
	e.prev = nil
	e.next = c.head
	if c.head != nil {
		c.head.prev = e
	} else {
		c.tail = e
	}
	c.head = e
}

func (c *fdCache) removeFromListLocked(e *fdEntry) {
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

func (c *fdCache) moveToFrontLocked(e *fdEntry) {
	if c.head == e {
		return
	}
	c.removeFromListLocked(e)
	c.pushFrontLocked(e)
}

func (c *fdCache) removeDrainingLocked(target *fdEntry) {
	list := c.draining[target.name]
	for i, e := range list {
		if e == target {
			list[i] = list[len(list)-1]
			list[len(list)-1] = nil
			list = list[:len(list)-1]
			if len(list) == 0 {
				delete(c.draining, target.name)
			} else {
				c.draining[target.name] = list
			}
			return
		}
	}
}
