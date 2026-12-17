package cluster

import (
	"context"
	"math"
	"slices"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/storemetrics"
	"github.com/inngest/inngest/pkg/telemetry/metrics"
)

type ReplicaBalanceDebug struct {
	Skew                        int64  `json:"skew"`
	ImbalancedSeconds           int64  `json:"imbalanced_seconds"`
	LastSuccessTimestampSeconds int64  `json:"last_success_timestamp_seconds"`
	BlockedReason               string `json:"blocked_reason"`
}

type replicaBlock uint8

const (
	replicaReady replicaBlock = iota
	replicaNodeDead
	replicaNodeDraining
	replicaNodeDegraded
	replicaBootMismatch
	replicaUnderReplicated
	replicaPrimaryUnhealthy
	replicaReplacement
	replicaInsufficientNodes
	replicaSettling
	replicaMoveInFlight
	replicaInterval
	replicaCooldown
	replicaNoCandidate
	replicaDisabled
	replicaSyncBudget
	replicaProposalFailed
)

var replicaBlockNames = [...]string{
	replicaReady:             "",
	replicaNodeDead:          "node_dead",
	replicaNodeDraining:      "node_draining",
	replicaNodeDegraded:      "node_degraded",
	replicaBootMismatch:      "boot_mismatch",
	replicaUnderReplicated:   "under_replicated",
	replicaPrimaryUnhealthy:  "primary_unhealthy",
	replicaReplacement:       "replacement",
	replicaInsufficientNodes: "insufficient_nodes",
	replicaSettling:          "settling",
	replicaMoveInFlight:      "move_in_flight",
	replicaInterval:          "interval",
	replicaCooldown:          "cooldown",
	replicaNoCandidate:       "no_candidate",
	replicaDisabled:          "disabled",
	replicaSyncBudget:        "sync_budget",
	replicaProposalFailed:    "proposal_failed",
}

type replicaBalanceStep struct {
	blocked     replicaBlock
	completedAt int64
}

type replicaBalanceState struct {
	term       uint64
	graceUntil time.Duration
	since      [shardKindCount]time.Duration
	kinds      [shardKindCount]ReplicaBalanceDebug
	valid      [shardKindCount]bool
}

// finishReplicaMove runs after the donor leaves the routing table for this shard.
// a plan recovered from the table has no record of who started the move.
func (c *Controller) finishReplicaMove(t *Table, sid uint32, step *replicaBalanceStep) {
	sh, exists := t.Shards[sid]
	if exists && len(sh.Replicas) > t.RF {
		return
	}
	c.mu.Lock()
	plan := c.activeReplicaMoves[sid]
	delete(c.activeReplicaMoves, sid)
	c.mu.Unlock()
	if plan.voluntary && !plan.admin && exists && len(sh.Replicas) == t.RF && len(sh.InSync) == t.RF &&
		!slices.Contains(sh.Replicas, plan.fromNode) && slices.Contains(sh.InSync, plan.toNode) {
		step.completedAt = c.cfg.Clock.Now().Unix()
	}
}

// observeReplicaBalance counts the replicas in the routing table even when
// the controller cannot start a move.  a blocked pool still needs an alert.
func (c *Controller) observeReplicaBalance(t *Table, reports map[string]NodeReportState, now, grace time.Duration, term uint64, steps [shardKindCount]replicaBalanceStep) {
	if t == nil || t.RF <= 0 || !c.coord.IsLeader() || c.coord.LeaderGraceUntil() != grace {
		return
	}
	counts := make(map[string][shardKindCount]int, len(t.Nodes))
	for _, sh := range t.Shards {
		k := shardKindIndex(sh.Kind)
		// applyAddReplica appends the target to Replicas.  counting the
		// extra copy before the donor leaves hides stalled moves at skew two.
		for _, id := range sh.Replicas[:min(t.RF, len(sh.Replicas))] {
			n := counts[id]
			n[k]++
			counts[id] = n
		}
	}
	var low, high [shardKindCount]int
	for k := range low {
		low[k] = math.MaxInt
	}
	// include eligible nodes with no replicas.  a new node starts empty.
	for id, n := range t.Nodes {
		if n.Removed || n.Drain || n.Degraded || !c.isNodePlacementEligible(t, reports, id, now) {
			continue
		}
		for _, kind := range [...]ShardKind{ShardKindRun, ShardKindIdem, ShardKindKV, ShardKindQueue} {
			if n.ShardKinds.Accepts(kind) {
				k := shardKindIndex(kind)
				count := counts[id][k]
				low[k] = min(low[k], count)
				high[k] = max(high[k], count)
			}
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	state := &c.replicaBalance
	if state.term != term || state.graceUntil != grace {
		*state = replicaBalanceState{term: term, graceUntil: grace}
	}
	for k, step := range steps {
		prev := state.kinds[k]
		cur := ReplicaBalanceDebug{LastSuccessTimestampSeconds: prev.LastSuccessTimestampSeconds}
		state.valid[k] = low[k] != math.MaxInt
		if state.valid[k] {
			cur.Skew = int64(high[k] - low[k])
		}
		if step.completedAt != 0 {
			cur.LastSuccessTimestampSeconds = step.completedAt
		}
		if cur.Skew >= 2 {
			if prev.Skew < 2 {
				state.since[k] = now
			}
			cur.ImbalancedSeconds = int64((now - state.since[k]) / time.Second)
			cur.BlockedReason = replicaBlockNames[step.blocked]
		}
		state.kinds[k] = cur
	}
}

func (c *Controller) replicaBalanceSnapshot() map[string]ReplicaBalanceDebug {
	c.mu.Lock()
	state := c.replicaBalance
	c.mu.Unlock()
	if state.valid == [shardKindCount]bool{} || !c.coord.IsLeader() || c.coord.LeaderGraceUntil() != state.graceUntil {
		return nil
	}
	out := make(map[string]ReplicaBalanceDebug, shardKindCount)
	for k, sample := range state.kinds {
		if state.valid[k] {
			out[shardKindNames[k]] = sample
		}
	}
	return out
}

func (c *Controller) flushReplicaBalance(ctx context.Context, open bool) {
	var data map[string]ReplicaBalanceDebug
	if open {
		data = c.replicaBalanceSnapshot()
	}
	for _, kind := range shardKindNames {
		sample, valid := data[kind]
		opt := metrics.GaugeOpt{PkgName: storemetrics.PkgName, Tags: map[string]any{"shard_kind": kind}}
		metrics.GaugeStatestoreReplicaSkewValid(ctx, boolInt64(valid), opt)
		metrics.GaugeStatestoreReplicaSkew(ctx, sample.Skew, opt)
		metrics.GaugeStatestoreReplicaImbalancedSeconds(ctx, sample.ImbalancedSeconds, opt)
		metrics.GaugeStatestoreReplicaRebalanceLastSuccessTimestampSeconds(ctx, sample.LastSuccessTimestampSeconds, opt)
		// the exporter retains the last value for each label set.  clear
		// the old reason when the gate changes or the leader steps down.
		for _, reason := range replicaBlockNames[1:] {
			opt.Tags["reason"] = reason
			metrics.GaugeStatestoreReplicaRebalanceBlocked(ctx, boolInt64(sample.BlockedReason == reason), opt)
		}
	}
}

func boolInt64(v bool) int64 {
	if v {
		return 1
	}
	return 0
}
