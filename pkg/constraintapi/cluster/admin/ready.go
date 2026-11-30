package admin

import (
	"fmt"
	"slices"

	"github.com/inngest/inngest/pkg/constraintapi/cluster"
)

// UnreadyReason is a short fixed name for why a node is not ready.  the
// readiness metric uses it as a tag, so it never carries a node name or a
// shard number.
type UnreadyReason string

const (
	ReasonReady         UnreadyReason = ""
	ReasonReplaced      UnreadyReason = "replaced"
	ReasonDraining      UnreadyReason = "draining"
	ReasonNotRegistered UnreadyReason = "not_registered"
	ReasonNoShards      UnreadyReason = "no_shards"
	ReasonNotInSync     UnreadyReason = "not_in_sync"
	ReasonNoSeat        UnreadyReason = "no_seat"
	ReasonVoters        UnreadyReason = "voters_below_target"
	ReasonNoMembership  UnreadyReason = "membership_unreadable"
	// ReasonClosed is a node whose process stops.
	ReasonClosed UnreadyReason = "closed"
)

// UnreadyReasons is every reason a node can be not ready.
var UnreadyReasons = []UnreadyReason{
	ReasonReplaced,
	ReasonDraining,
	ReasonNotRegistered,
	ReasonNoShards,
	ReasonNotInSync,
	ReasonNoSeat,
	ReasonVoters,
	ReasonNoMembership,
	ReasonClosed,
}

// Unready returns why a node is not ready, or "" when it is ready.  a node is
// ready when the table it acts on has its boot ID and shards, the node has a
// seat, it is in every in-sync set of its seats, and Raft has at least
// wantVoters voters.  zero wantVoters skips the voter check.
func Unready(st cluster.NodeStatus, tbl *cluster.Table, voters, wantVoters int) string {
	_, why := Readiness(st, tbl, voters, wantVoters)
	return why
}

// Readiness is Unready with the reason as a short fixed name.
func Readiness(st cluster.NodeStatus, tbl *cluster.Table, voters, wantVoters int) (UnreadyReason, string) {
	switch {
	case st.Removed:
		return ReasonReplaced, "the node was replaced"
	case st.Draining:
		return ReasonDraining, "the node drains"
	case tbl == nil || tbl.Nodes[st.Name].BootID != st.BootID:
		return ReasonNotRegistered, "the node is not registered"
	case len(tbl.Shards) == 0:
		return ReasonNoShards, "the table has no shards"
	}
	seats := 0
	for i, row := range tbl.Shards {
		if !slices.Contains(row.Replicas, st.Name) {
			continue
		}
		seats++
		if !slices.Contains(row.InSync, st.Name) {
			return ReasonNotInSync, fmt.Sprintf("the node is not in sync in shard %d", i)
		}
	}
	if seats == 0 {
		return ReasonNoSeat, "the node has no seat"
	}
	if voters < wantVoters {
		return ReasonVoters, fmt.Sprintf("Raft has %d of %d voters", voters, wantVoters)
	}
	return ReasonReady, ""
}

// NodeUnready returns why a running node is not ready, or "" when it is
// ready.  /ready on the health server and the ready debug command both use
// it, so the two give the same answer.  members is nil when the node runs no
// Raft.
func NodeUnready(node *cluster.Node, members Membership, wantVoters int) string {
	_, why := NodeReadiness(node, members, wantVoters)
	return why
}

// NodeReadiness is NodeUnready with the reason as a short fixed name.
func NodeReadiness(node *cluster.Node, members Membership, wantVoters int) (UnreadyReason, string) {
	voters := 0
	if members != nil {
		list, err := members.Members()
		if err != nil {
			return ReasonNoMembership, "the Raft membership is not readable"
		}
		for _, m := range list {
			if m.Voter {
				voters++
			}
		}
	}
	return Readiness(node.Status(), node.Table(), voters, wantVoters)
}
