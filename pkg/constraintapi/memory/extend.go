package memory

import (
	"context"

	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/util/errs"
)

// ExtendLease implements constraintapi.CapacityManager.  the old slot is
// taken and a new one allocated, so a release with the old ID finds nothing.
func (m *Manager) ExtendLease(ctx context.Context, req *constraintapi.CapacityExtendLeaseRequest) (*constraintapi.CapacityExtendLeaseResponse, errs.InternalError) {
	if err := req.Valid(); err != nil {
		return nil, errs.Wrap(0, false, "invalid request: %w", err)
	}

	now := m.clock.Now()
	nowMS := now.UnixMilli()
	leaseExpiryMS := now.Add(req.Duration).UnixMilli()
	extKey := opKey(req.AccountID, "ext", req.IdempotencyKey)

	mu := m.lock(extKey)
	if m.fenced.Load() {
		mu.Unlock()
		return nil, errs.Wrap(0, true, "%w", ErrFenced)
	}
	cached, hit := m.extIdem.get(nowMS, extKey)
	var batch *Batch
	if !hit {
		cached, batch = m.extend(nowMS, leaseExpiryMS, req, extKey)
	}
	mu.Unlock()

	// only a successful extend is kept for replays
	if hit {
		batch = m.replayBatch()
	}
	if ierr := m.awaitCommit(ctx, batch, req.CommitLevel, constraintapi.CommitLevelTwo); ierr != nil {
		return nil, ierr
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
				return nil, errs.Wrap(0, false, "extend lifecycle failed: %w", err)
			}
		}
	}

	return &res, nil
}

// extend is the body of one ExtendLease.  it runs once per idempotency key.
// an expired lease ID is rejected before any lookup, like extend.lua.
func (m *Manager) extend(nowMS, leaseExpiryMS int64, req *constraintapi.CapacityExtendLeaseRequest, extKey uint64) (*constraintapi.CapacityExtendLeaseResponse, *Batch) {
	res := &constraintapi.CapacityExtendLeaseResponse{AccountID: req.AccountID}

	expiresAtMS, seq, nonce := decodeLeaseID(req.LeaseID)
	if expiresAtMS < nowMS {
		return res, nil
	}
	if nonce != m.nonce {
		m.stats.foreign("extend")
		return res, nil
	}
	sl := m.slab.get(seq)
	if sl == nil {
		return res, nil
	}
	if sl.expiresAtMS != expiresAtMS {
		m.stats.foreign("extend")
		return res, nil
	}
	reqID := sl.req.Load()
	rs := m.reqs.get(reqID)
	if rs == nil {
		return res, nil
	}
	set := rs.set.Load()
	if set == nil || set.accountID != req.AccountID {
		return res, nil
	}
	if !m.slab.take(seq, sl) {
		return res, nil
	}

	// move the extended lease to a fresh arena entry so it does not pin the
	// old arena page for the lifetime of a long-running lease chain.
	newReqID, _ := m.reqs.clone(rs)

	// the extend is logged before the new lease reaches the expiry index, so
	// a reclaim of the new lease is always logged after it
	newSeq, _ := m.slab.alloc(nowMS, leaseExpiryMS, newReqID)
	idemExpiryMS := idemExpiry(nowMS, m.operationIdempotencyTTL)
	var batch *Batch
	if l := m.log.Load(); l != nil {
		batch = l.append(rs.route, Record{
			Kind:        RecExtend,
			Seq:         seq,
			NewSeq:      newSeq,
			ExpiresAtMS: leaseExpiryMS,
			KeyA:        extKey,
			Value:       idemExpiryMS,
		})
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
	return res, batch
}
