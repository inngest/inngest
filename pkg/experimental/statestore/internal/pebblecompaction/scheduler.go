// Package pebblecompaction limits the compactions that share a node's disk with the WAL.
package pebblecompaction

import (
	"slices"
	"sync"
	"time"

	"github.com/cockroachdb/pebble/v2"
)

// Scheduler shares one limit across all DBs on a node.  Pebble schedules
// flushes, downloads and delete-only compactions outside this limit.
type Scheduler struct {
	limit, deletionRate int

	mu         sync.Mutex
	registered int
	running    int
	waiting    []*registration
	retry      *time.Timer
}

type Stats struct {
	RegisteredDBs int
	Limit         int
	InUse         int
	WaitingDBs    int
}

func (s *Scheduler) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	stats := Stats{RegisteredDBs: s.registered, Limit: s.limit, InUse: s.running}
	for _, r := range s.waiting {
		// a DB at its own limit cannot use a free slot on the node.
		if r.running < r.db.GetAllowedWithoutPermission() {
			stats.WaitingDBs++
		}
	}
	return stats
}

func New(limit, deletionRate int) *Scheduler {
	if limit < 1 {
		panic("pebblecompaction: limit must be positive")
	}
	return &Scheduler{limit: limit, deletionRate: deletionRate}
}

// Open gives each DB its own registration because Pebble does not pass a DB
// to TrySchedule or Unregister.  standalone stores use Pebble defaults.
func (s *Scheduler) Open(dir string, opts *pebble.Options) (*pebble.DB, error) {
	if s == nil {
		return pebble.Open(dir, opts)
	}
	r := &registration{node: s}
	opts = opts.Clone()
	opts.Experimental.CompactionScheduler = r
	opts.BytesPerSync = 512 << 10
	opts.TargetByteDeletionRate = s.deletionRate
	db, err := pebble.Open(dir, opts)
	if err != nil {
		// Pebble registers before it writes the OPTIONS file.  a failed
		// write leaves no DB for the caller to close.
		r.Unregister()
	}
	return db, err
}

type registration struct {
	node     *Scheduler
	db       pebble.DBForCompaction
	running  int
	callback chan struct{}
}

func (r *registration) Register(_ int, db pebble.DBForCompaction) {
	r.node.mu.Lock()
	r.db = db
	r.node.registered++
	r.node.mu.Unlock()
}

func (r *registration) Unregister() {
	s := r.node
	s.mu.Lock()
	if r.db != nil {
		s.registered--
		r.db = nil
	}
	if i := slices.Index(s.waiting, r); i >= 0 {
		s.waiting = slices.Delete(s.waiting, i, i+1)
	}
	done := r.callback
	s.mu.Unlock()
	// DB.Close frees the DB after Unregister returns.  Schedule must
	// finish first, even if the DB rejects the grant.
	if done != nil {
		<-done
	}
}

func (r *registration) TrySchedule() (bool, pebble.CompactionGrantHandle) {
	s := r.node
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.db == nil {
		return false, nil
	}
	if s.running < s.limit && r.running < r.db.GetAllowedWithoutPermission() {
		s.running++
		r.running++
		return true, r
	}
	// Pebble caches the request on refusal.  it waits for Schedule
	// instead of calling TrySchedule again.
	r.enqueueLocked()
	s.dispatchLocked()
	return false, nil
}

func (r *registration) enqueueLocked() {
	if r.db != nil && !slices.Contains(r.node.waiting, r) {
		r.node.waiting = append(r.node.waiting, r)
	}
}

func (r *registration) UpdateGetAllowedWithoutPermission() {
	s := r.node
	s.mu.Lock()
	s.dispatchLocked()
	s.mu.Unlock()
}

func (r *registration) Started()                                          {}
func (r *registration) MeasureCPU(pebble.CompactionGoroutineKind)         {}
func (r *registration) CumulativeStats(pebble.CompactionGrantHandleStats) {}

func (r *registration) Done() {
	s := r.node
	s.mu.Lock()
	s.running--
	r.running--
	s.dispatchLocked()
	s.mu.Unlock()
}

func (s *Scheduler) dispatchLocked() {
	for i := 0; i < len(s.waiting) && s.running < s.limit; {
		r := s.waiting[i]
		if r.callback != nil || r.running >= r.db.GetAllowedWithoutPermission() {
			i++
			continue
		}
		s.waiting = slices.Delete(s.waiting, i, i+1)
		s.running++
		r.running++
		r.callback = make(chan struct{})
		// Schedule takes the DB lock that Pebble holds in TrySchedule.
		// reserve the slot first because Done can run before Schedule returns.
		go r.schedule(r.db)
	}
	// a DB can raise its limit without a flush or a completed compaction.
	// check again while the node has room, as Pebble does every 100 ms.
	if len(s.waiting) > 0 && s.running < s.limit && s.retry == nil {
		s.retry = time.AfterFunc(100*time.Millisecond, func() {
			s.mu.Lock()
			s.retry = nil
			s.dispatchLocked()
			s.mu.Unlock()
		})
	}
}

func (r *registration) schedule(db pebble.DBForCompaction) {
	accepted := db.Schedule(r)
	var more bool
	if accepted {
		more, _ = db.GetWaitingCompaction()
	}
	s := r.node
	s.mu.Lock()
	defer s.mu.Unlock()
	close(r.callback)
	r.callback = nil
	if more {
		// Pebble keeps the DB waiting after a grant.  give other DBs a
		// turn before checking this one for more work.
		r.enqueueLocked()
	} else if !accepted {
		s.running--
		r.running--
	}
	s.dispatchLocked()
}
