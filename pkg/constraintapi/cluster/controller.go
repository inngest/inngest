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
// live.  it picks the live in-sync member with the highest reported LSN, and
// the earliest in InSync on a tie.  a shard with no live in-sync member gets
// no command.
func Plan(t *Table, live func(node string) bool, lastLSN func(node string, shard int) uint64) []Command {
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
			if lsn := lastLSN(n, i); best == "" || lsn > bestLSN {
				best = n
				bestLSN = lsn
			}
		}
		if best == "" {
			continue
		}
		cmds = append(cmds, ElectPrimary{
			Shard: i,
			Epoch: row.Epoch,
			Node:  best,
		})
	}
	return cmds
}

// PlanReplace returns a ReplaceNode for every node that has a seat, is out of
// every in-sync set, is not live and has been dead for at least after.  each
// one gets a live registered node that has no seat.  both lists are in sorted
// order, and a dead node with no spare gets no command.  Voter is false in
// every command.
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
		if !inSync[n] && !live(n) && deadFor(n) >= after {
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
	return cmds
}
