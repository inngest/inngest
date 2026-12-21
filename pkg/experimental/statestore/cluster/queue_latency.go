package cluster

import (
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/experimental/statestore/latency"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/topk"
)

// QueueLatency reports job timings for the requested scope.  each
// histogram counts individual jobs even when one RPC claims a batch.
type QueueLatency struct {
	WindowSeconds       float64           `json:"window_seconds"`
	Partial             bool              `json:"partial"`
	SystemWait          latency.Histogram `json:"system_wait"`
	SojournWait         latency.Histogram `json:"sojourn_wait"`
	QueueWait           latency.Histogram `json:"queue_wait"`
	Execution           latency.Histogram `json:"execution"`
	OldestEligibleAgeMS int64             `json:"oldest_eligible_age_ms"`
}

func (q *QueueLatency) Merge(other QueueLatency) {
	q.WindowSeconds = max(q.WindowSeconds, other.WindowSeconds)
	q.Partial = q.Partial || other.Partial
	q.SystemWait.Merge(other.SystemWait)
	q.SojournWait.Merge(other.SojournWait)
	q.QueueWait.Merge(other.QueueWait)
	q.Execution.Merge(other.Execution)
	q.OldestEligibleAgeMS = max(q.OldestEligibleAgeMS, other.OldestEligibleAgeMS)
}

// TenantQueueLatency reads open primary queues only.  watches select
// RPCs and do not change the queue's rolling job samples.
func (n *Node) TenantQueueLatency(opts topk.TopKOptions, shardID int) *QueueLatency {
	if !opts.IncludeLatency || opts.WatchID != "" || (opts.ShardKind != "" && opts.ShardKind != "queue") {
		return nil
	}
	var scope queue.ScopePath
	level := queue.ScopeLevelL1
	for _, f := range []struct {
		id    string
		dst   *[16]byte
		level uint8
	}{
		{opts.Tenant, &scope.L1, queue.ScopeLevelL1},
		{opts.AppID, &scope.L3, queue.ScopeLevelL3},
		{opts.FunctionID, &scope.L4, queue.ScopeLevelL4},
	} {
		if f.id == "" && f.level != queue.ScopeLevelL1 {
			continue
		}
		id, err := uuid.Parse(f.id)
		if err != nil || id == uuid.Nil || id.String() != f.id {
			return nil
		}
		*f.dst = id
		level = f.level
	}
	return n.queueLatency(scope, level, shardID)
}

// QueueLatency includes each open primary once so replicas do not
// duplicate job samples in the dashboard.
func (n *Node) QueueLatency() *QueueLatency {
	return n.queueLatency(queue.ScopePath{}, 0, -1)
}

func (n *Node) queueLatency(scope queue.ScopePath, level uint8, shardID int) *QueueLatency {
	var filter map[uint32]struct{}
	if shardID >= 0 {
		filter = map[uint32]struct{}{uint32(shardID): {}}
	}
	var out *QueueLatency
	for _, ms := range n.localPrimaryQueueShards(filter) {
		if ms.queue == nil && ms.queueGroup == nil {
			continue
		}
		if out == nil {
			out = &QueueLatency{}
		}
		term := ms.replica.CurrentTerm()
		if ms.queueGroup != nil {
			shardLat, err := ms.queueGroup.QueueLatencySnapshot(n.clock.NowMS(), scope, level)
			if recheckRead(ms, term, err) != nil {
				out.Partial = true
				continue
			}
			out.Merge(shardLat)
			continue
		}
		var row queue.ScopeLatency
		var shard QueueLatency
		err := ms.queue.WithTable(func(t *queueengine.Table) error {
			if level == 0 {
				row, shard.WindowSeconds, shard.Partial = t.QueueLatencySnapshot(n.clock.NowMS())
			} else {
				row, shard.WindowSeconds, shard.Partial = t.ScopeLatencySnapshot(n.clock.NowMS(), scope, level)
			}
			return nil
		})
		if recheckRead(ms, term, err) != nil {
			out.Partial = true
			continue
		}
		shard.SystemWait = row.SystemWait
		shard.SojournWait = row.SojournWait
		shard.QueueWait = row.QueueWait
		shard.Execution = row.Execution
		shard.OldestEligibleAgeMS = row.OldestEligibleAgeMS
		out.Merge(shard)
	}
	return out
}
