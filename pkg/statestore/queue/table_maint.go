package queue

import (
	"context"

	"github.com/inngest/inngest/pkg/statestore/sim"
)

// DetectExpiredLeases is the pure-read half of lease scavenging (no mutations).
func (t *Table) DetectExpiredLeases(nowMS int64, maxItems int) []ExpiredLease {
	if maxItems <= 0 {
		maxItems = 256
	}
	return t.inProg.DetectExpiredLeases(nowMS, maxItems)
}

// Scavenge detects expired active leases and stages explicit OpRequeue (or
// OpAckLease for canceled items) WAL records so followers never mutate on local
// timers.
func (t *Table) Scavenge(ctx context.Context, req ScavengeReq) (ScavengeResp, error) {
	if t.closed.Load() {
		return ScavengeResp{}, ErrClosed
	}
	maxItems := req.MaxItems
	if maxItems <= 0 {
		maxItems = 256
	}
	nowMS := t.clock.NowMS()
	expired := t.inProg.DetectExpiredLeases(nowMS, maxItems)
	if len(expired) == 0 {
		return ScavengeResp{}, nil
	}

	sim.BuggifyYield("queue.scavenge.before_stage")

	muts := make([]Mutation, 0, len(expired))
	var preResp ScavengeResp
	type deathRec struct {
		itemIDHash  ItemKey
		ptr         PointerKey
		clientID    string
		provisional bool
	}
	var deaths []deathRec

	for _, ex := range expired {
		canceled := false
		if t.tombstones.HasAny() {
			t.trackerMu.Lock()
			canceled = t.tombstones.IsColdItemCanceled(ex.Pointer.Scope.L4, ex.Pointer.PointerHash(), ex.GroupID, ex.ItemIDHash, ex.EnqueueLSN)
			t.trackerMu.Unlock()
		}
		if canceled {
			muts = append(muts, Mutation{
				Op:         OpAckLease,
				ItemIDHash: ex.ItemIDHash,
				LeaseToken: ex.LeaseToken,
				NowMS:      nowMS,
				IsScavenge: true,
			})
			preResp.DroppedCanceled++
		} else if ex.Provisional {
			// Provisional expiry (executor died before starting work): requeue at
			// original AtMS and increment ProvisionalExpiries (NOT ScavengeCount).
			muts = append(muts, Mutation{
				Op:                      OpRequeue,
				ItemIDHash:              ex.ItemIDHash,
				LeaseToken:              ex.LeaseToken,
				AtMS:                    ex.AtMS,
				NowMS:                   nowMS,
				ProvisionalExpiry:       true,
				IsScavenge:              true,
				ExpectedExpiresAtMS:     ex.LeaseExpiresAtMS,
				HasExpectedLeaseVersion: true,
				ExpectedLeaseVersion:    ex.LeaseVersion,
			})
			preResp.ProvisionalRequeued++
			preResp.Requeued++
			deaths = append(deaths, deathRec{itemIDHash: ex.ItemIDHash, ptr: ex.Pointer, clientID: ex.ClientID, provisional: true})
		} else {
			// Confirmed lease expiry (executor died mid-execution): increment
			// ScavengeCount; sequential pointers preserve head-of-line AtMS.
			newAt := nowMS + req.RequeueDelayMS
			st := t.stripeOf(ex.Pointer)
			st.mu.Lock()
			if ps := st.ptrs[ex.Pointer]; ps != nil && ps.sequential {
				newAt = ex.AtMS
			}
			st.mu.Unlock()

			muts = append(muts, Mutation{
				Op:                      OpRequeue,
				ItemIDHash:              ex.ItemIDHash,
				LeaseToken:              ex.LeaseToken,
				AtMS:                    newAt,
				NowMS:                   nowMS,
				ConfirmedScavenge:       true,
				IsScavenge:              true,
				ExpectedExpiresAtMS:     ex.LeaseExpiresAtMS,
				HasExpectedLeaseVersion: true,
				ExpectedLeaseVersion:    ex.LeaseVersion,
			})
			preResp.ConfirmedRequeued++
			preResp.Requeued++
			deaths = append(deaths, deathRec{itemIDHash: ex.ItemIDHash, ptr: ex.Pointer, clientID: ex.ClientID, provisional: false})
		}
	}

	rec, err := t.prepareOverlayRec(muts, true)
	if err != nil {
		return ScavengeResp{}, err
	}
	s, err := t.stagePreparedLocked(rec)
	if err != nil {
		return ScavengeResp{}, err
	}
	finErr := t.log.Finish(ctx, s)
	if finErr != nil {
		t.releaseOverlayRec(rec)
		return ScavengeResp{}, finErr
	}
	out := t.waitOverlayOutcome(s.LSN, rec)
	t.releaseOverlayRec(rec)
	if out != nil && out.err != nil {
		return ScavengeResp{}, out.err
	}

	resp := preResp
	var scavengedSet map[ItemKey]struct{}
	if out != nil {
		resp = ScavengeResp{
			Requeued:            out.provisionalRequeued + out.confirmedRequeued,
			ProvisionalRequeued: out.provisionalRequeued,
			ConfirmedRequeued:   out.confirmedRequeued,
			DroppedCanceled:     out.droppedCanceled,
			ScavengeDropped:     out.scavengeDropped,
		}
		if len(out.scavengedIDs) > 0 {
			scavengedSet = make(map[ItemKey]struct{}, len(out.scavengedIDs))
			for _, id := range out.scavengedIDs {
				scavengedSet[id] = struct{}{}
			}
		}
	}
	for _, d := range deaths {
		if out != nil {
			if _, ok := scavengedSet[d.itemIDHash]; !ok {
				continue
			}
		}
		t.telemetry.RecordScavenge(nowMS, d.ptr, d.clientID, d.provisional)
	}
	return resp, nil
}

// CollectExpiredParks returns parked pointers whose WakeAtMS <= nowMS (pure read).
func (t *Table) CollectExpiredParks(nowMS int64) []PointerKey {
	return t.l0.CollectExpiredParks(nowMS)
}

// UnparkExpired stages explicit OpUnparkBucket WAL records for every parked
// pointer whose WakeAtMS <= nowMS.
func (t *Table) UnparkExpired(ctx context.Context, nowMS int64) (int, error) {
	if t.closed.Load() {
		return 0, ErrClosed
	}
	expired := t.l0.CollectExpiredParks(nowMS)
	if len(expired) == 0 {
		return 0, nil
	}
	muts := make([]Mutation, 0, len(expired))
	for _, ptr := range expired {
		muts = append(muts, Mutation{
			Op:                  OpUnparkBucket,
			GroupScope:          ptr.Scope.L4,
			Pointer:             ptr,
			HasPointer:          true,
			ConditionalOnExpiry: true,
			NowMS:               nowMS,
		})
	}
	rec, err := t.prepareOverlayRec(muts, true)
	if err != nil {
		return 0, err
	}
	s, err := t.stagePreparedLocked(rec)
	if err != nil {
		return 0, err
	}
	finErr := t.log.Finish(ctx, s)
	if finErr != nil {
		t.releaseOverlayRec(rec)
		return 0, finErr
	}
	out := t.waitOverlayOutcome(s.LSN, rec)
	t.releaseOverlayRec(rec)
	if out != nil && out.err != nil {
		return 0, out.err
	}
	return len(expired), nil
}

// RotateSketches rotates cur -> prev on all active HyperLogLog windows.
func (t *Table) RotateSketches() {
	t.telemetry.RotateHLL()
}

// GCTombstones purges tombstones and BulkCancelRules older than all live cold
// blocks, retained WAL segments, and active catchup snapshots.
func (t *Table) GCTombstones(minLiveBlockEpoch, walOldestRetainedLSN, minCatchupSnapLSN uint64) int {
	t.reclaimMu.Lock()
	defer t.reclaimMu.Unlock()
	t.trackerMu.Lock()
	defer t.trackerMu.Unlock()
	return t.tombstones.GC(minLiveBlockEpoch, walOldestRetainedLSN, minCatchupSnapLSN)
}
