package memory

import (
	"context"
	"encoding/binary"

	"github.com/cespare/xxhash/v2"

	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/util/errs"
)

// ExtendLease implements constraintapi.CapacityManager.  the old slot is
// taken and a new one allocated, so a release with the old ID finds nothing.
func (m *Manager) ExtendLease(ctx context.Context, req *constraintapi.CapacityExtendLeaseRequest) (*constraintapi.CapacityExtendLeaseResponse, errs.InternalError) {
	res, _, err := m.updateLease(ctx, req, nil)
	return res, err
}

func (m *Manager) AddLeaseConstraints(ctx context.Context, req *constraintapi.CapacityExtendLeaseRequest, constraints []constraintapi.ConstraintItem) (*constraintapi.CapacityExtendLeaseResponse, []constraintapi.ConstraintItem, errs.InternalError) {
	if err := constraintapi.ValidateLeaseConstraints(req.AccountID, constraints); err != nil {
		return nil, nil, errs.Wrap(0, false, "%w", err)
	}
	return m.updateLease(ctx, req, constraints)
}

func (m *Manager) updateLease(ctx context.Context, req *constraintapi.CapacityExtendLeaseRequest, additions []constraintapi.ConstraintItem) (*constraintapi.CapacityExtendLeaseResponse, []constraintapi.ConstraintItem, errs.InternalError) {
	if err := req.Valid(); err != nil {
		return nil, nil, errs.Wrap(0, false, "invalid request: %w", err)
	}

	now := m.clock.Now()
	nowMS := now.UnixMilli()
	leaseExpiryMS := now.Add(req.Duration).UnixMilli()
	extKey := opKey(req.AccountID, "ext", req.IdempotencyKey)
	if len(additions) > 0 {
		key := binary.LittleEndian.AppendUint64(nil, extKey)
		key = append(key, req.LeaseID[:]...)
		for _, ci := range additions {
			key, _ = appendConstraintIdentity(key, ci, constraintapi.ConstraintLimits{})
		}
		extKey = xxhash.Sum64(key)
	}

	mu := m.lock(extKey)
	if m.fenced.Load() {
		mu.Unlock()
		return nil, nil, errs.Wrap(0, true, "%w", ErrFenced)
	}
	cached, hit := m.extIdem.get(nowMS, extKey)
	var batch *Batch
	var exhausted []constraintapi.ConstraintItem
	var updateErr errs.InternalError
	if !hit {
		cached, exhausted, batch, updateErr = m.rotateLease(nowMS, leaseExpiryMS, req, extKey, additions)
	}
	mu.Unlock()
	if updateErr != nil {
		return nil, nil, updateErr
	}

	// only a successful extend is kept for replays
	if hit {
		batch = m.replayBatch()
	}
	if ierr := m.awaitCommit(ctx, batch, req.CommitLevel, constraintapi.CommitLevelTwo); ierr != nil {
		return nil, nil, ierr
	}

	res := *cached
	res.OperationIdempotencyHit = hit

	if res.LeaseID != nil {
		for _, hook := range m.lifecycles {
			err := hook.OnCapacityLeaseExtended(ctx, constraintapi.OnCapacityLeaseExtendedData{
				AccountID:               req.AccountID,
				EnvID:                   res.EnvID,
				AppID:                   res.AppID,
				FunctionID:              res.FunctionID,
				Duration:                req.Duration,
				OldLeaseID:              req.LeaseID,
				NewLeaseID:              *res.LeaseID,
				Usage:                   res.Usage,
				OperationIdempotencyHit: res.OperationIdempotencyHit,
			})
			if err != nil {
				return nil, nil, errs.Wrap(0, false, "extend lifecycle failed: %w", err)
			}
		}
	}

	return &res, exhausted, nil
}

// rotateLease moves one live lease to a new expiry and optionally adds capacity.
// an expired lease ID is rejected before any lookup, like extend.lua.
func (m *Manager) rotateLease(nowMS, leaseExpiryMS int64, req *constraintapi.CapacityExtendLeaseRequest, extKey uint64, additions []constraintapi.ConstraintItem) (*constraintapi.CapacityExtendLeaseResponse, []constraintapi.ConstraintItem, *Batch, errs.InternalError) {
	res := &constraintapi.CapacityExtendLeaseResponse{AccountID: req.AccountID}

	expiresAtMS, seq, nonce := decodeLeaseID(req.LeaseID)
	if expiresAtMS < nowMS {
		return res, nil, nil, nil
	}
	if nonce != m.nonce {
		m.stats.foreign("extend")
		return res, nil, nil, nil
	}
	sl := m.slab.get(seq)
	if sl == nil {
		return res, nil, nil, nil
	}
	if sl.expiresAtMS != expiresAtMS {
		m.stats.foreign("extend")
		return res, nil, nil, nil
	}
	reqID := sl.req.Load()
	rs := m.reqs.get(reqID)
	if rs == nil {
		return res, nil, nil, nil
	}
	set := rs.set.Load()
	if set == nil || set.accountID != req.AccountID {
		return res, nil, nil, nil
	}
	updated, missing, ierr := m.leaseConstraintSet(set, additions)
	if ierr != nil {
		return nil, nil, nil, ierr
	}
	var views [constraintapi.MaxConstraints]view
	var exhausted []constraintapi.ConstraintItem
	for i, rc := range missing {
		m.snapshot(passCtx{}, rc, &views[i], 1)
		if views[i].units == 0 {
			exhausted = append(exhausted, rc.item)
		}
	}
	if len(exhausted) > 0 {
		return res, exhausted, nil, nil
	}
	for i, rc := range missing {
		if m.commit(passCtx{}, rc, 1, &views[i]) == 0 {
			m.rollbackAddedConstraints(rs.route, missing[:i])
			return res, []constraintapi.ConstraintItem{rc.item}, nil, nil
		}
	}
	if !m.slab.take(seq, sl) {
		m.rollbackAddedConstraints(rs.route, missing)
		return res, nil, nil, nil
	}

	// move the extended lease to a fresh arena entry so it does not pin the
	// old arena page for the lifetime of a long-running lease chain.
	newReqID, newReq := m.reqs.clone(rs)
	newReq.set.Store(updated)
	if updated != set {
		updated.activeLeases.Add(1)
		set.activeLeases.Add(-1)
	}

	// the extend is logged before the new lease reaches the expiry index, so
	// a reclaim of the new lease is always logged after it
	newSeq, _ := m.slab.alloc(nowMS, leaseExpiryMS, newReqID)
	idemExpiryMS := idemExpiry(nowMS, m.operationIdempotencyTTL)
	if len(additions) > 0 {
		// Dispatch retries start from the original refill lease ID.
		idemExpiryMS = max(idemExpiryMS, leaseExpiryMS)
	}
	var batch *Batch
	if l := m.log.Load(); l != nil {
		record := Record{
			Kind:        RecExtend,
			Seq:         seq,
			NewSeq:      newSeq,
			ExpiresAtMS: leaseExpiryMS,
			KeyA:        extKey,
			Value:       idemExpiryMS,
		}
		if updated == set {
			batch = l.append(rs.route, record)
		} else {
			record.Kind = RecExtendWithConstraints
			record.SetID = updated.id
			// The set definition and lease move share a log buffer. Reuse
			// the grant writer so a dropped set is redefined before use.
			batch = m.logAcquire(l, rs.route, updated, new(acquireState), &record)
		}
	}
	m.expiry.add(leaseExpiryMS, newSeq)
	if rs.active.Add(-1) == 0 {
		m.reqs.release(reqID)
	}
	sl.req.Store(0)

	newID := encodeLeaseID(leaseExpiryMS, newSeq, m.nonce)
	res.LeaseID = &newID
	res.EnvID = set.envID
	res.FunctionID = set.functionID
	res.AppID = set.appID

	// usage reports concurrency only, with the limit stored at acquire time,
	// like extend.lua.  the count does not change on extend.
	for i := range set.constraints {
		rc := &set.constraints[i]
		if rc.item.Kind == constraintapi.ConstraintKindConcurrency {
			res.Usage = append(res.Usage, constraintapi.ConstraintUsage{
				Constraint: rc.item,
				Used:       int(m.loadCell(&rc.usage, rc.usageKey)),
				Limit:      rc.limits.Limit,
			})
		}
	}

	m.extIdem.set(extKey, res, idemExpiryMS)
	return res, nil, batch, nil
}

func (m *Manager) rollbackAddedConstraints(route uint8, held []*resolvedConstraint) {
	for _, rc := range held {
		_, returned := m.giveCell(&rc.usage, rc.usageKey, rc.weight)
		// A concurrent manual release can clamp the rollback at zero.
		// Followers did not see the temporary take, so replay the difference.
		if short := rc.weight - returned; short != 0 {
			if l := m.log.Load(); l != nil {
				l.append(route, Record{Kind: RecDelta, KeyA: rc.usageKey.a, KeyB: rc.usageKey.b, Value: short})
			}
		}
	}
}

func hasSemaphoreBucket(set *constraintSet, rc *resolvedConstraint) bool {
	for i := range set.constraints {
		existing := &set.constraints[i]
		if existing.item.Kind == constraintapi.ConstraintKindSemaphore && existing.usageKey == rc.usageKey {
			return true
		}
	}
	return false
}

func (m *Manager) leaseConstraintSet(set *constraintSet, additions []constraintapi.ConstraintItem) (*constraintSet, []*resolvedConstraint, errs.InternalError) {
	if len(additions) == 0 {
		return set, nil, nil
	}
	def := *set.def
	def.Items = append([]constraintapi.ConstraintItem(nil), def.Items...)
	def.Limits = append([]constraintapi.ConstraintLimits(nil), def.Limits...)
	for _, ci := range additions {
		key, _ := semaphoreCells(set.accountID, ci.Semaphore.ID, ci.Semaphore.EvaluatedKeyHash)
		found := false
		for i := range set.constraints {
			rc := &set.constraints[i]
			if rc.item.Kind != constraintapi.ConstraintKindSemaphore || rc.usageKey != key {
				continue
			}
			if *rc.item.Semaphore != *ci.Semaphore {
				return nil, nil, errs.Wrap(0, false, "incompatible semaphore already on lease")
			}
			found = true
			break
		}
		if !found {
			// The caller retains the request. Copy the added semaphore before
			// storing it in a shared constraint set.
			sem := *ci.Semaphore
			ci.Semaphore = &sem
			def.Items = append(def.Items, ci)
			def.Limits = append(def.Limits, constraintapi.ConstraintLimits{})
		}
	}
	if len(def.Items) == len(set.def.Items) {
		return set, nil, nil
	}
	if len(def.Items) > constraintapi.MaxConstraints {
		return nil, nil, errs.Wrap(0, false, "too many constraints on lease")
	}
	key, ok := setKeyFromDef(&def)
	if !ok {
		return nil, nil, errs.Wrap(0, false, "invalid lease constraint set")
	}
	updated := m.set(key, func() *constraintSet {
		def.ID = m.setSeq.Add(1)
		return m.buildSetFrom(&def)
	})
	var missing []*resolvedConstraint
	for i := range updated.constraints {
		rc := &updated.constraints[i]
		if rc.item.Kind == constraintapi.ConstraintKindSemaphore && !hasSemaphoreBucket(set, rc) {
			missing = append(missing, rc)
		}
	}
	return updated, missing, nil
}
