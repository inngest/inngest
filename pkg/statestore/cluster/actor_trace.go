package cluster

import (
	"fmt"
	"slices"
)

// actorTraceEvent is the part of one replicaEvent that the Actor.Dispatch
// trace event reports.  eventLoop reads it before the handler runs, because
// the handler changes activeOpID and the lease floor.
type actorTraceEvent struct {
	name   string
	opID   uint64
	stale  bool
	term   uint64
	ok     bool
	renews bool
	table  map[string]any
}

// actorTracePre reads ev for the Actor.Dispatch trace event.  it returns nil
// when no TraceSink is set, so eventLoop does no trace work.
func (r *Replica) actorTracePre(ev replicaEvent) *actorTraceEvent {
	if r.cfg.TraceSink == nil {
		return nil
	}
	a := &actorTraceEvent{}
	hasOp := true
	switch e := ev.(type) {
	case evApplyTable:
		a.name, a.table, hasOp = "evApplyTable", r.actorTableRow(e.tbl), false
	case evReportAck:
		a.name, a.term, hasOp = "evReportAck", e.term, false
		// spec/ReplicaActor.tla has no lease floor.  renews tells the trace
		// test if handleReportAck can record this renewal.
		floored := r.minLeaseReqStartMono > 0 && e.reqStartMono > 0 && e.reqStartMono <= r.minLeaseReqStartMono
		a.renews = e.leaseTTL > 0 && !floored
	case evRevokeIfDeposed:
		a.name, a.table, hasOp = "evRevokeIfDeposed", r.actorTableRow(e.tbl), false
	case evHigherTermDepose:
		a.name, a.term, hasOp = "evHigherTermDepose", e.newTerm, false
	case evTransferPrimary:
		a.name, hasOp = "evTransferPrimary", false
	case evTransferPreFenceAbort:
		a.name, a.opID, a.term = "evTransferPreFenceAbort", e.opID, e.term
	case evTransferEnterFollower:
		a.name, a.opID, a.term = "evTransferEnterFollower", e.opID, e.term
	case evTransferCommitted:
		a.name, a.opID, a.term, a.table = "evTransferCommitted", e.opID, e.term, r.actorTableRow(e.nextTbl)
	case evTransferRejected:
		a.name, a.opID, a.term = "evTransferRejected", e.opID, e.term
	case evTransferDone:
		a.name, a.opID = "evTransferDone", e.opID
	case evTruncateApplied:
		a.name, hasOp = "evTruncateApplied", false
	case evTruncateDone:
		a.name, a.opID, a.ok = "evTruncateDone", e.opID, e.err == nil
	case evPromoteReplicatorReady:
		a.name, a.opID, a.term = "evPromoteReplicatorReady", e.opID, e.term
	case evPromoteHandoff:
		a.name, a.opID, a.term = "evPromoteHandoff", e.opID, e.term
	case evPromoteComplete:
		a.name, a.opID, a.term, a.table = "evPromoteComplete", e.opID, e.term, r.actorTableRow(e.tbl)
	case evPromoteFailed:
		a.name, a.opID, a.term = "evPromoteFailed", e.opID, e.term
	case evAdoptCommittedTable:
		a.name, a.term, a.table, hasOp = "evAdoptCommittedTable", e.expectedTerm, r.actorTableRow(e.updatedTbl), false
	case evCatchupBegin:
		a.name, hasOp = "evCatchupBegin", false
	case evCatchupEnterMode:
		a.name, hasOp = "evCatchupEnterMode", false
	case evCatchupSetDoneWait:
		a.name, hasOp = "evCatchupSetDoneWait", false
	case evCatchupFinish:
		a.name, a.term, a.ok, hasOp = "evCatchupFinish", e.term, e.success, false
	case evDeposeStepDown:
		a.name, hasOp = "evDeposeStepDown", false
	case evStop:
		a.name, hasOp = "evStop", false
	}
	a.stale = hasOp && a.opID != r.activeOpID
	return a
}

// emitActorDispatch reports the event that eventLoop handled and the loop
// state after the handler, for spec/ReplicaActorTrace.tla.  the protocol
// trace recorder ignores every action with the prefix "Actor.".
func (r *Replica) emitActorDispatch(a *actorTraceEvent) {
	if a == nil {
		return
	}
	var taskOpID uint64
	if r.taskRunning {
		taskOpID = r.taskOpID
	}
	r.cfg.TraceSink(TraceEvent{
		Action: "Actor.Dispatch",
		Params: []any{a.name, a.opID, a.stale, a.term, a.ok, a.renews},
		State: map[string]any{
			"replica":          r.actorTraceKey(),
			"node_id":          r.nodeID,
			"shard_id":         r.shardID,
			"boot_id":          r.cfg.BootID,
			"mode":             r.mode.String(),
			"promoting":        r.promoting,
			"planned_transfer": r.plannedTransfer,
			"term":             r.term,
			"table":            r.actorTableRow(r.table),
			"active_op_id":     r.activeOpID,
			"task_op_id":       taskOpID,
			"pending_table":    r.actorTableRow(r.pendingApplyTable),
			"pending_truncate": r.pendingTruncate != nil,
			"catchup":          r.followerCatchupDone != nil,
			"depose_wait":      r.deposeWaitCh != nil,
			"has_replicator":   r.replicator != nil,
			"event_table":      a.table,
		},
	})
}

// actorTableRow returns the row of this shard in tbl as the trace test needs
// it, or nil for a nil table.
func (r *Replica) actorTableRow(tbl *Table) map[string]any {
	if tbl == nil {
		return nil
	}
	sr, ok := tbl.Shard(r.shardID)
	return map[string]any{
		"version": tbl.Version,
		"term":    sr.Term,
		"primary": sr.Primary,
		"member":  ok && slices.Contains(sr.Replicas, r.nodeID),
	}
}

// emitActorTask reports the start or the end of a task goroutine of kind
// promote, transfer, truncate or catchup.  a catchup reports opID 0.
func (r *Replica) emitActorTask(action, kind string, opID uint64) {
	if r.cfg.TraceSink == nil {
		return
	}
	r.cfg.TraceSink(TraceEvent{
		Action: action,
		Params: []any{kind, opID},
		State: map[string]any{
			"replica":  r.actorTraceKey(),
			"node_id":  r.nodeID,
			"shard_id": r.shardID,
			"boot_id":  r.cfg.BootID,
		},
	})
}

// actorTraceKey names this Replica value.  a restart or a new mount of the
// same shard makes a new Replica, whose opIDs start again at 0.
func (r *Replica) actorTraceKey() string {
	return fmt.Sprintf("%p", r)
}
