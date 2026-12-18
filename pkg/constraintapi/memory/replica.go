package memory

import (
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/constraintapi"
)

// ErrFenced is returned by mutating operations after a primary has been
// deposed via Fence.  the manager state was not modified.
var ErrFenced = errors.New("memory: primary is fenced")

// WithLog attaches a log.  the manager then appends a Record for every
// change, and an operation waits for its commit level before it answers.
// the caller must drain the log and resolve every handle Drain returns.
func WithLog(l *Log) Option {
	return func(m *Manager) { m.log.Store(l) }
}

// Fence stops all further mutations on this primary and waits for every
// in-flight mutation and sweeper tick to finish.  after Fence returns, no
// operation can mutate the manager or append to its log until SetLog.
func (m *Manager) Fence() {
	m.fenced.Store(true)
	m.Freeze(func() {})
}

// Unfence lifts a Fence, for a primary whose move failed.
func (m *Manager) Unfence() {
	m.fenced.Store(false)
}

// SetLog replaces the log of a primary and clears the fenced state.  a
// primary that lost its seat and got it back uses it, because the log it had
// was ended with Fail.  nothing may run an operation on the manager at the
// same time.
func (m *Manager) SetLog(l *Log) {
	m.hkMu.Lock()
	defer m.hkMu.Unlock()
	// reset logged bitmasks so cached constraint sets re-emit RecSet on the
	// new log rather than assuming followers of the new log already have them.
	m.sets.Range(func(_, v any) bool {
		v.(*constraintSet).logged.Store(0)
		return true
	})
	for _, d := range m.setDrops {
		d.set.logged.Store(0)
	}
	m.log.Store(l)
	m.fenced.Store(false)
}

// WithNonce sets the nonce in every lease ID instead of drawing one.  every
// replica of a shard uses the same nonce, so a lease ID from one primary is
// valid on the next.
func WithNonce(n uint32) Option {
	return func(m *Manager) {
		m.nonce = n
		m.nonceSet = true
	}
}

// WithFollower builds a manager that only applies records.  it has no
// sweeper and no housekeeping until Promote.  the caller must not send it
// Acquire, ExtendLease, Release or a semaphore write before Promote.
func WithFollower() Option {
	return func(m *Manager) { m.follower = true }
}

// Apply applies one batch of records in order from the follower goroutine.
// expired GCRA cells keep their versions until the batch ends so an older
// record in the batch cannot revive them.  an error requires a state export.
func (m *Manager) Apply(recs []Record) error {
	m.applyMu.Lock()
	defer m.applyMu.Unlock()
	for i := range recs {
		if err := m.apply(&recs[i]); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) apply(r *Record) error {
	switch r.Kind {
	case RecSet:
		if r.Set == nil || len(r.Set.Items) != len(r.Set.Limits) || len(r.Set.Items) > constraintapi.MaxConstraints {
			return fmt.Errorf("constraint set %d has no valid definition", r.SetID)
		}
		if m.replSets == nil {
			m.replSets = map[uint64]*constraintSet{}
		}
		if _, ok := m.replSets[r.SetID]; ok {
			return nil
		}
		m.replSets[r.SetID] = m.buildSetFrom(r.Set)
		raise(&m.setSeq, r.SetID)

	case RecSetDrop:
		delete(m.replSets, r.SetID)

	case RecGrant:
		set := m.replSets[r.SetID]
		if set == nil {
			return fmt.Errorf("grant for unknown constraint set %d", r.SetID)
		}
		if len(r.Seqs) == 0 {
			return nil
		}
		m.keepAcquire(r, set)
		reqID, rs := m.reqs.alloc()
		rs.set.Store(set)
		rs.requestedAmount = r.Requested
		rs.grantedAmount = r.Granted
		rs.maximumLifetime = r.MaximumLifetime
		rs.source = r.Source
		rs.route = uint8(r.Seqs[0] % logBuffers)
		m.reqs.publish(reqID)
		var placed int64
		for _, seq := range r.Seqs {
			if m.slab.allocAt(seq, r.ExpiresAtMS, reqID) {
				placed++
			}
		}
		rs.active.Store(placed)
		if placed == 0 {
			m.reqs.release(reqID)
			return nil
		}
		set.activeLeases.Add(placed)
		for i := range set.constraints {
			rc := &set.constraints[i]
			switch rc.item.Kind {
			case constraintapi.ConstraintKindConcurrency, constraintapi.ConstraintKindSemaphore:
				m.addCell(&rc.usage, rc.usageKey, rc.weight*placed)
			}
		}

	case RecTake:
		sl := m.slab.get(r.Seq)
		if sl == nil {
			return nil
		}
		reqID := sl.req.Load()
		rs := m.reqs.get(reqID)
		if rs == nil || !m.slab.take(r.Seq, sl) {
			return nil
		}
		set := rs.set.Load()
		if set != nil {
			set.activeLeases.Add(-1)
			m.takeBack(set, r.Force)
		}
		if rs.active.Add(-1) == 0 {
			m.reqs.release(reqID)
		}
		sl.req.Store(0)

	case RecExtend, RecExtendWithConstraints:
		sl := m.slab.get(r.Seq)
		if sl == nil {
			return nil
		}
		reqID := sl.req.Load()
		rs := m.reqs.get(reqID)
		if rs == nil {
			return nil
		}
		set := rs.set.Load()
		updated := set
		if r.Kind == RecExtendWithConstraints {
			updated = m.replSets[r.SetID]
			if updated == nil || set == nil {
				return fmt.Errorf("lease update references unknown constraint set %d", r.SetID)
			}
		}
		if !m.slab.take(r.Seq, sl) {
			return nil
		}
		newReqID, newReq := m.reqs.clone(rs)
		newReq.set.Store(updated)
		if !m.slab.allocAt(r.NewSeq, r.ExpiresAtMS, newReqID) {
			m.reqs.release(newReqID)
			if set != nil {
				set.activeLeases.Add(-1)
			}
		} else if updated != set {
			set.activeLeases.Add(-1)
			updated.activeLeases.Add(1)
			for i := range updated.constraints {
				rc := &updated.constraints[i]
				if rc.item.Kind == constraintapi.ConstraintKindSemaphore && !hasSemaphoreBucket(set, rc) {
					m.addCell(&rc.usage, rc.usageKey, rc.weight)
				}
			}
		}
		if rs.active.Add(-1) == 0 {
			m.reqs.release(reqID)
		}
		sl.req.Store(0)
		if set != nil {
			m.keepExtend(r, updated)
		}

	case RecTAT:
		key := cellKey{a: r.KeyA, b: r.KeyB}
		m.gcra.apply(key, r.TAT, r.ExpiresAtMS, r.Version, m.gcraExpiry)

	case RecCell:
		key := cellKey{a: r.KeyA, b: r.KeyB}
		for c := m.sem(key); !c.set(r.Value); c = m.sem(key) {
		}

	case RecDelta:
		key := cellKey{a: r.KeyA, b: r.KeyB}
		for c := m.sem(key); !c.add(r.Value); c = m.sem(key) {
		}

	case RecIdem:
		m.semIdem.set(r.KeyA, r.Value, r.ExpiresAtMS)

	case RecSeqs:
		if len(r.Seqs) != slabShards {
			return fmt.Errorf("sequence record has %d counters, want %d", len(r.Seqs), slabShards)
		}
		for i, n := range r.Seqs {
			m.slab.raise(i, n)
		}

	default:
		return fmt.Errorf("unknown record kind %d", r.Kind)
	}
	return nil
}

// keepAcquire stores the idempotency record of a grant, so an Acquire with
// the same key replays it once this manager is the primary.  the record has
// the leases and the amounts.  it has no limiting or exhausted constraints
// and no usage, because the log does not carry what the first answer
// reported, so a replay on a new primary returns those empty.
func (m *Manager) keepAcquire(r *Record, set *constraintSet) {
	if r.Value == 0 {
		return
	}
	m.acqIdem.set(r.KeyA, &acquireRecord{
		set:         set,
		status:      3,
		requested:   r.Requested,
		granted:     r.Granted,
		expiresAtMS: r.ExpiresAtMS,
		seqs:        r.Seqs,
	}, r.Value)
}

// keepExtend stores the idempotency record of an extend, so an ExtendLease
// with the same key replays the same new lease ID once this manager is the
// primary.  the replayed answer has no usage.
func (m *Manager) keepExtend(r *Record, set *constraintSet) {
	if r.Value == 0 {
		return
	}
	id := encodeLeaseID(r.ExpiresAtMS, r.NewSeq, m.nonce)
	m.extIdem.set(r.KeyA, &constraintapi.CapacityExtendLeaseResponse{
		LeaseID:    &id,
		AccountID:  set.accountID,
		EnvID:      set.envID,
		AppID:      set.appID,
		FunctionID: set.functionID,
	}, r.Value)
}

// raise moves a counter up to at least n.
func raise(c *atomic.Uint64, n uint64) {
	for {
		cur := c.Load()
		if cur >= n || c.CompareAndSwap(cur, n) {
			return
		}
	}
}

// addCell adds delta to a counter through its pointer with no clamp,
// replacing the pointer when housekeeping dropped the counter.
func (m *Manager) addCell(p *atomic.Pointer[semaphoreCell], key cellKey, delta int64) {
	for {
		if p.Load().add(delta) {
			return
		}
		p.Store(m.sem(key))
	}
}

// FollowerHousekeep frees what a follower no longer needs.  it frees expired
// acquire, extend and semaphore idempotency records, slab pages with no live
// lease, counters at zero and expired rate limit and throttle cells.  it
// keeps every constraint set, because the primary logs a definition once and
// may use it again.  call it from the goroutine that calls Apply.
func (m *Manager) FollowerHousekeep() {
	m.FollowerHousekeepPages()
	m.FollowerHousekeepCells()
}

// FollowerHousekeepPages performs the fast, O(pages) part of follower
// housekeeping that must run on the goroutine calling Apply: rotating expired
// idempotency buckets and freeing idle slab/request pages.
func (m *Manager) FollowerHousekeepPages() {
	nowMS := m.nowMS()
	m.acqIdem.rotate(nowMS)
	m.extIdem.rotate(nowMS)
	m.semIdem.rotate(nowMS)
	m.slab.freeIdlePages()
	m.reqs.freePages()
}

// FollowerHousekeepCells drops zero counters and expired GCRA cells.
// it runs alongside Apply and retires each GCRA cell between batches.
func (m *Manager) FollowerHousekeepCells() {
	m.hkMu.Lock()
	defer m.hkMu.Unlock()
	if m.fenced.Load() || !m.follower {
		return
	}
	nowMS := m.nowMS()
	m.sems.Range(func(k, v any) bool {
		if v.(*semaphoreCell).kill() {
			m.sems.CompareAndDelete(k, v)
		}
		return true
	})
	m.reapGCRA(nowMS)
}

// Freeze stops every change to the manager, runs fn, and lets changes go on.
// reads are not stopped.  inside fn the log receives no record, so a Drain
// followed by an Export gives a state and the exact log position it belongs
// to.
func (m *Manager) Freeze(fn func()) {
	m.hkMu.Lock()
	m.applyMu.Lock()
	for i := range m.locks {
		m.locks[i].Lock()
	}
	m.capMu.Lock()

	fn()

	m.capMu.Unlock()
	for i := range m.locks {
		m.locks[i].Unlock()
	}
	m.applyMu.Unlock()
	m.hkMu.Unlock()
}

// Export calls emit with every record a fresh follower needs to reach this
// state.  call it inside Freeze.  the order is fixed.  first the sequence
// counters, then every constraint set, one grant per live lease, every live
// rate limit and throttle state, every counter, and every live semaphore
// idempotency record.  the counter records come after the grants and
// overwrite what the grants added.
//
// acquire and extend idempotency records are left out.  a follower built
// from an export does not replay a request the primary answered before the
// export.  it must not become a primary before IdempotencyEnd.
//
// KNOWN LIMITATION: checkIdem (5-minute GCRA constraint-check idempotency) is
// intentionally omitted from both the WAL and Export() because replicating an
// entry per acquire and per granted lease is too noisy/verbose on the WAL and
// snapshot path.  As a result, retries within constraintCheckIdempotencyTTL
// (5 minutes) of a shard failover will not skip GCRA on the new primary and
// can double-charge rate limits and throttles.
func (m *Manager) Export(emit func(Record)) {
	nowMS := m.nowMS()

	seqs := make([]uint64, slabShards)
	for i := range seqs {
		seqs[i] = m.slab.shards[i].next.Load()
	}
	emit(Record{
		Kind: RecSeqs,
		Seqs: seqs,
	})

	// every set the sets map has, because a grant logs a definition once per
	// buffer and will not log it again for a follower that joins later.  a
	// set that left the map is exported when a live lease still uses it, or
	// when its RecSetDrop is not logged yet and a request can still grant
	// on it.
	seen := map[uint64]struct{}{}
	emitSet := func(s *constraintSet) {
		if _, ok := seen[s.id]; ok {
			return
		}
		seen[s.id] = struct{}{}
		emit(Record{
			Kind:  RecSet,
			SetID: s.id,
			Set:   s.def,
		})
	}
	m.sets.Range(func(_, v any) bool {
		emitSet(v.(*constraintSet))
		return true
	})
	for _, s := range m.replSets {
		emitSet(s)
	}
	m.slab.each(func(_ uint64, sl *slot) {
		if rs := m.reqs.get(sl.req.Load()); rs != nil {
			if set := rs.set.Load(); set != nil {
				emitSet(set)
			}
		}
	})
	for _, d := range m.setDrops {
		emitSet(d.set)
	}

	// usage is every usage counter a live lease reaches.  a counter that was
	// dropped at zero is exported as zero so the grants do not leave it
	// above the primary's value.
	usage := map[cellKey]struct{}{}
	m.slab.each(func(seq uint64, sl *slot) {
		rs := m.reqs.get(sl.req.Load())
		if rs == nil {
			return
		}
		set := rs.set.Load()
		if set == nil {
			return
		}
		emit(Record{
			Kind:            RecGrant,
			SetID:           set.id,
			Seqs:            []uint64{seq},
			ExpiresAtMS:     sl.expiresAtMS,
			Requested:       rs.requestedAmount,
			Granted:         rs.grantedAmount,
			MaximumLifetime: rs.maximumLifetime,
			Source:          rs.source,
		})
		for i := range set.constraints {
			rc := &set.constraints[i]
			switch rc.item.Kind {
			case constraintapi.ConstraintKindConcurrency, constraintapi.ConstraintKindSemaphore:
				usage[rc.usageKey] = struct{}{}
			}
		}
	})

	m.gcra.each(func(key cellKey, st gcraEntry) {
		if st.expiresAt <= nowMS {
			return
		}
		emit(Record{
			Kind:        RecTAT,
			KeyA:        key.a,
			KeyB:        key.b,
			TAT:         st.tat,
			ExpiresAtMS: st.expiresAt,
			Version:     st.version,
		})
	})

	m.sems.Range(func(k, v any) bool {
		val, ok := v.(*semaphoreCell).load()
		if !ok {
			return true
		}
		key := k.(cellKey)
		delete(usage, key)
		emit(Record{
			Kind:  RecCell,
			KeyA:  key.a,
			KeyB:  key.b,
			Value: val,
		})
		return true
	})
	for key := range usage {
		emit(Record{
			Kind: RecCell,
			KeyA: key.a,
			KeyB: key.b,
		})
	}

	m.semIdem.each(nowMS, func(key uint64, v int64, expiresAtMS int64) {
		emit(Record{
			Kind:        RecIdem,
			KeyA:        key,
			Value:       v,
			ExpiresAtMS: expiresAtMS,
		})
	})
}

// IdempotencyEnd returns the time, in milliseconds on this manager's clock,
// at which every acquire and extend idempotency record now in the manager
// has expired.  a follower built from an Export of the same Freeze has every
// record that is still live after that time, because the log carried them.
// call it inside Freeze.
//
// KNOWN LIMITATION: this intentionally excludes checkIdem (5-minute GCRA
// check idempotency), which is primary-local and never replicated via the WAL
// or Export() due to WAL/snapshot verbosity.  Retries within 5 minutes of a
// shard failover can therefore double-charge rate limits and throttles.
func (m *Manager) IdempotencyEnd() int64 {
	return max(m.acqIdem.lastExpiry(), m.extIdem.lastExpiry())
}

// Usage returns the live leases and the idempotency records of the manager.
// the records include expired ones that housekeeping has not freed.  it
// reads every lease slot and takes every idempotency lock, so a caller runs
// it seldom.
func (m *Manager) Usage() (leases, idempotency int) {
	idempotency = m.acqIdem.len() + m.extIdem.len() + m.relIdem.len() + m.checkIdem.len() + m.semIdem.len()
	return m.slab.live(), idempotency
}

// NowMS returns the manager's clock in milliseconds.  idempotency records
// expire on this clock.
func (m *Manager) NowMS() int64 {
	return m.nowMS()
}

// Promote turns a follower into a primary.  the caller has applied every
// record it will get and sends no more.  after Promote the manager accepts
// operations, logs to l and runs its sweeper.  l may be nil.
//
// the lease sequence counters jump past every seq the old primary can have
// handed out, so a new lease never gets the seq of an old one.  usage
// counters are recounted from the live leases, and the expiry index is
// rebuilt so the sweeper finds them.
func (m *Manager) Promote(l *Log) {
	m.hkMu.Lock()
	defer m.hkMu.Unlock()
	if !m.follower {
		return
	}

	m.slab.seal()
	m.recount()
	m.slab.each(func(seq uint64, sl *slot) {
		m.expiry.add(sl.expiresAtMS, seq)
	})

	m.replSets = nil
	m.follower = false
	if m.topk.Load() == nil {
		m.topk.Store(newTopKTracker(m.nowMS()))
	}
	m.log.Store(l)

	if m.sweepInterval > 0 {
		m.stopMu.Lock()
		if !m.closed {
			m.wg.Add(1)
			go m.run()
		}
		m.stopMu.Unlock()
	}
}

// recount sets usage counters and per-set activeLeases from the live leases.
// a counter that only concurrency and auto release semaphore constraints reach
// is set to the sum of the weights of its live leases.  a counter that a manual
// release semaphore reaches is left alone, because its usage outlives the
// lease.  a counter no live lease reaches is left alone too.  then every
// counter below zero is set to zero.
func (m *Manager) recount() {
	m.sets.Range(func(_, v any) bool {
		v.(*constraintSet).activeLeases.Store(0)
		return true
	})
	for _, s := range m.replSets {
		s.activeLeases.Store(0)
	}
	seenSets := map[*constraintSet]struct{}{}
	sum := map[cellKey]int64{}
	manual := map[cellKey]struct{}{}
	m.slab.each(func(_ uint64, sl *slot) {
		rs := m.reqs.get(sl.req.Load())
		if rs == nil {
			return
		}
		set := rs.set.Load()
		if set == nil {
			return
		}
		if _, ok := seenSets[set]; !ok {
			seenSets[set] = struct{}{}
			set.activeLeases.Store(0)
		}
		set.activeLeases.Add(1)
		for i := range set.constraints {
			rc := &set.constraints[i]
			switch rc.item.Kind {
			case constraintapi.ConstraintKindConcurrency:
				sum[rc.usageKey]++
			case constraintapi.ConstraintKindSemaphore:
				if rc.release == constraintapi.SemaphoreReleaseAuto {
					sum[rc.usageKey] += rc.weight
				} else {
					manual[rc.usageKey] = struct{}{}
				}
			}
		}
	})
	// Re-intern live sets from snapshot/WAL state into m.sets so TopK and
	// InspectAccount immediately see them after promotion without waiting for
	// a new Acquire.
	for s := range seenSets {
		if key, ok := setKeyFromDef(s.def); ok {
			s.used.Store(true)
			m.sets.LoadOrStore(key, s)
		}
	}
	for key, v := range sum {
		if _, ok := manual[key]; ok {
			continue
		}
		for c := m.sem(key); !c.set(v); c = m.sem(key) {
		}
	}

	// a follower adds with no clamp, so a counter is below zero when the
	// records that would have raised it never arrived.  a primary's counters
	// are never negative.
	m.sems.Range(func(_, v any) bool {
		c := v.(*semaphoreCell)
		for {
			old := c.v.Load()
			if old >= 0 || isDead(old) || c.v.CompareAndSwap(old, 0) {
				return true
			}
		}
	})
}
