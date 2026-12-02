package cluster

import (
	"slices"
	"time"
)

// Report is what a node sends to the coordinator every heartbeat interval.
type Report struct {
	Node   string
	BootID string
	// LSN is the last log position this node has, by shard.
	LSN map[int]uint64
}

// Plan returns an ElectPrimary for every shard whose primary is empty or not
// live.  it picks the live in-sync member with the highest reported LSN,
// breaking ties by fewest live primaries and then earliest in InSync.  a shard
// with no live in-sync member gets no command.
func Plan(t *Table, live func(node string) bool, lastLSN func(node string, shard int) uint64) []Command {
	primaries := map[string]int{}
	for i := range t.Shards {
		if p := t.Shards[i].Primary; p != "" && live(p) {
			primaries[p]++
		}
	}
	var cmds []Command
	for i := range t.Shards {
		row := &t.Shards[i]
		if row.Primary != "" && live(row.Primary) {
			continue
		}
		best := ""
		var bestLSN uint64
		for _, n := range row.InSync {
			if n == row.Primary || !live(n) {
				continue
			}
			lsn := lastLSN(n, i)
			if best == "" || lsn > bestLSN || (lsn == bestLSN && primaries[n] < primaries[best]) {
				best = n
				bestLSN = lsn
			}
		}
		if best == "" {
			continue
		}
		primaries[best]++
		cmds = append(cmds, ElectPrimary{
			Shard: i,
			Epoch: row.Epoch,
			Node:  best,
		})
	}
	return cmds
}

// PlanBalance returns up to maxMoves ElectPrimary commands to spread primary
// ownership evenly across live seated nodes when every shard is healthy and
// fully in sync.  It only moves a shard that has at least 3 in-sync replicas
// (so the deposed primary shrinking out of InSync to rebuild still leaves at
// least 2 in-sync copies, preserving CommitLevelTwo durability) and only when
// the primary holds at least two more primaries than the target follower, so
// balanced clusters (max - min <= 1) emit no commands.  If any seated node is
// not live or any shard lacks a live primary or is under-replicated, it
// returns nil so rebalancing never interferes with failover or rolling drains.
func PlanBalance(t *Table, live func(node string) bool, maxMoves int) []Command {
	if maxMoves <= 0 || len(t.Shards) == 0 {
		return nil
	}
	primaries := map[string]int{}
	for i := range t.Shards {
		row := &t.Shards[i]
		if row.Primary == "" || !live(row.Primary) {
			return nil
		}
		if len(row.InSync) < len(row.Replicas) {
			return nil
		}
		for _, n := range row.Replicas {
			if !live(n) {
				return nil
			}
			if _, ok := primaries[n]; !ok {
				primaries[n] = 0
			}
		}
		primaries[row.Primary]++
	}

	used := make([]bool, len(t.Shards))
	var cmds []Command
	// Depose at most one source primary per wave so only one pod at a time
	// temporarily leaves InSync while rebuilding (preserving single-pod /ready
	// disruption budget).
	var waveFrom string
	for len(cmds) < maxMoves {
		bestShard := -1
		bestTo := ""
		bestGap := 1 // require primaries[from] - primaries[to] >= 2
		bestFromCount := 0
		bestToCount := 0

		for i := range t.Shards {
			if used[i] {
				continue
			}
			row := &t.Shards[i]
			if len(row.InSync) < 3 {
				continue
			}
			from := row.Primary
			if waveFrom != "" && from != waveFrom {
				continue
			}
			fromCount := primaries[from]
			for _, to := range row.InSync {
				if to == from {
					continue
				}
				toCount := primaries[to]
				gap := fromCount - toCount
				if gap < 2 {
					continue
				}
				if bestShard == -1 ||
					gap > bestGap ||
					(gap == bestGap && (fromCount > bestFromCount ||
						(fromCount == bestFromCount && toCount < bestToCount))) {
					bestShard = i
					bestTo = to
					bestGap = gap
					bestFromCount = fromCount
					bestToCount = toCount
				}
			}
		}
		if bestShard == -1 {
			break
		}
		used[bestShard] = true
		row := &t.Shards[bestShard]
		if waveFrom == "" {
			waveFrom = row.Primary
		}
		primaries[row.Primary]--
		primaries[bestTo]++
		cmds = append(cmds, ElectPrimary{
			Shard: bestShard,
			Epoch: row.Epoch,
			Node:  bestTo,
		})
	}
	return cmds
}

// PlanReplace returns a ReplaceNode for every node that has a seat, is out of
// every in-sync set, is not live and has been dead for at least after.  a
// node that Recover removed gets one at once, so a cluster that lost two of
// three nodes gets back to RF copies without the wait.  each one gets a live
// registered node that has no seat.  both lists are in sorted order, and a
// dead node with no spare gets no command.  a node with no seat that is not
// live and has been dead for at least after gets the first live node in
// sorted order, which only removes it from Nodes.  Voter is false in every
// command.
func PlanReplace(t *Table, live func(node string) bool, deadFor func(node string) time.Duration, after time.Duration) []ReplaceNode {
	seated := map[string]bool{}
	inSync := map[string]bool{}
	for _, row := range t.Shards {
		for _, n := range row.Replicas {
			seated[n] = true
		}
		for _, n := range row.InSync {
			inSync[n] = true
		}
	}
	var dead, spare []string
	for n := range seated {
		_, removed := t.Removed[n]
		if !inSync[n] && (removed || !live(n) && deadFor(n) >= after) {
			dead = append(dead, n)
		}
	}
	for n := range t.Nodes {
		if _, removed := t.Removed[n]; !seated[n] && !removed && live(n) {
			spare = append(spare, n)
		}
	}
	slices.Sort(dead)
	slices.Sort(spare)
	var cmds []ReplaceNode
	for i := range min(len(dead), len(spare)) {
		cmds = append(cmds, ReplaceNode{
			Old: dead[i],
			New: spare[i],
		})
	}

	// a node that died before it got a seat stays in Nodes until a
	// ReplaceNode removes it, and it blocks every protocol raise.  it has no
	// seats to move, so New is the first live node in sorted order.
	var gone []string
	first := ""
	for n := range t.Nodes {
		if _, removed := t.Removed[n]; removed {
			continue
		}
		switch {
		case live(n):
			if first == "" || n < first {
				first = n
			}
		case !seated[n] && deadFor(n) >= after:
			gone = append(gone, n)
		}
	}
	if first == "" {
		return cmds
	}
	slices.Sort(gone)
	for _, n := range gone {
		cmds = append(cmds, ReplaceNode{
			Old: n,
			New: first,
		})
	}
	return cmds
}

// PlanRecover returns the Recover for node, or the error that the table
// gives for it.  t is unchanged.  the error lists every shard where node is
// not in sync.
func PlanRecover(t *Table, node string) (Recover, error) {
	cmd := Recover{
		Node: node,
	}
	return cmd, t.Clone().Apply(cmd)
}

// PlanProtocol returns the SetProtocol that raises the active protocol
// version to the newest version that every node in the table speaks, but
// not above limit.  ok is false when no such version is above the active
// one.  a node that the table still lists blocks the raise until a
// ReplaceNode removes it, also when the node is dead.
func PlanProtocol(t *Table, limit int) (cmd SetProtocol, ok bool) {
	if len(t.Nodes) == 0 {
		return SetProtocol{}, false
	}
	target := limit
	for _, info := range t.Nodes {
		target = min(target, info.Protocols.High())
	}
	if target <= t.ActiveProtocol() {
		return SetProtocol{}, false
	}
	for _, info := range t.Nodes {
		if !info.Protocols.Speaks(target) {
			return SetProtocol{}, false
		}
	}
	return SetProtocol{Version: target}, true
}
