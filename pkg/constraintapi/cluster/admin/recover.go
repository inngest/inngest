package admin

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/raftcoord"
)

// recoverTimeout limits one recovery on the node.  a Raft restart and one
// election fit in it.
const recoverTimeout = time.Minute

// RecoverRequest asks one node to make itself the only Raft voter and the
// source of every shard.  the node answers with one RecoverReply.
type RecoverRequest struct {
	// DryRun returns the plan and changes nothing.
	DryRun bool `json:",omitempty"`
	// Confirmed must be true when DryRun is false.  the server refuses a
	// destructive recovery request that does not set Confirmed.
	Confirmed bool `json:",omitempty"`
	// ForceDead is the IDs of the dropped nodes that the operator stopped.
	// see raftcoord.RecoverOptions.
	ForceDead []string `json:",omitempty"`
}

// RecoverReply is the result of a RecoverRequest.
type RecoverReply struct {
	Plan raftcoord.RecoverPlan
	// Error is the error text.  it is empty when the node recovered, or
	// when a dry run found no reason to refuse.
	Error string `json:",omitempty"`
}

func init() {
	registerJSON[RecoverRequest](cluster.MessageIDAdmin+4, 1)
	registerJSON[RecoverReply](cluster.MessageIDAdmin+5, 1)
}

// Recoverer runs a recovery.  *raftcoord.Coordinator implements it.
type Recoverer interface {
	Recover(ctx context.Context, opts raftcoord.RecoverOptions) (raftcoord.RecoverPlan, error)
}

// handleRecover adds the RecoverRequest handler when the Membership of the
// server can recover.  a node with no Raft sends no answer.
func (s *Server) handleRecover(mux *cluster.Mux) {
	r, ok := s.members.(Recoverer)
	if !ok {
		return
	}
	// the node checks that it can be the only copy of every shard.  a node
	// with a broken replica that the table lists in sync then refuses.
	var local func(*cluster.Table) error
	if s.node != nil {
		local = s.node.RecoverCheck
	}
	// the checks stop when the client goes away.  Recover does not use this
	// context after it stops Raft.
	mux.Handle(RecoverRequest{}, func(first cluster.Message, st cluster.Stream) {
		defer st.Close()
		req := first.(RecoverRequest)
		if !req.DryRun && !req.Confirmed {
			_ = st.Send(RecoverReply{
				Error: ErrNotConfirmed.Error(),
			})
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), recoverTimeout)
		defer cancel()
		plan, err := r.Recover(ctx, raftcoord.RecoverOptions{
			DryRun:    req.DryRun,
			ForceDead: req.ForceDead,
			Local:     local,
		})
		reply := RecoverReply{
			Plan: plan,
		}
		if err != nil {
			reply.Error = err.Error()
		}
		_ = st.Send(reply)
	})
}

// ErrNotConfirmed is returned by Client.Recover when the options set neither
// DryRun nor Confirm.  the node then ran only a dry run.
var ErrNotConfirmed = errors.New("admin: the recovery was not confirmed")

// RecoverOptions selects what Client.Recover does.
type RecoverOptions struct {
	// DryRun returns the plan and changes nothing.
	DryRun bool
	// Confirm allows the recovery to drop the nodes in the plan.  without
	// it and without DryRun only a dry run goes out, so the operator sees
	// the nodes before a recovery drops them.
	Confirm bool
	// ForceDead is the IDs of the dropped nodes that the operator stopped.
	// it is the proof when the node cannot be reached at its cluster
	// address.
	ForceDead []string
}

// Recover sends a RecoverRequest to the node at addr and returns its plan.
// the plan has the node's name also when the node refused.  with neither
// DryRun nor Confirm it sends a dry run and returns an error that wraps
// ErrNotConfirmed and lists the nodes that a recovery drops.
func (c *Client) Recover(ctx context.Context, addr string, opts RecoverOptions) (raftcoord.RecoverPlan, error) {
	confirmed := opts.DryRun || opts.Confirm
	m, err := c.call(ctx, addr, RecoverRequest{
		DryRun:    opts.DryRun || !confirmed,
		Confirmed: !opts.DryRun && opts.Confirm,
		ForceDead: opts.ForceDead,
	})
	if err != nil {
		return raftcoord.RecoverPlan{}, fmt.Errorf("admin: recover at %s: %w", addr, err)
	}
	reply, ok := m.(RecoverReply)
	if !ok {
		return raftcoord.RecoverPlan{}, fmt.Errorf("admin: %s sent a %T", addr, m)
	}
	if reply.Error != "" {
		return reply.Plan, fmt.Errorf("admin: recover at %s: %s", addr, reply.Error)
	}
	if !confirmed {
		return reply.Plan, fmt.Errorf("%w.  nothing changed.  confirm to drop the nodes %s", ErrNotConfirmed, recoverNames(nodeIDs(reply.Plan.Nodes, false)))
	}
	return reply.Plan, nil
}

// RenderRecover writes a recovery plan.  a plan with no node writes no
// text.  the first line says whether Raft or the table changed.
func RenderRecover(w io.Writer, plan raftcoord.RecoverPlan, asJSON bool) error {
	if asJSON {
		return writeJSON(w, plan)
	}
	if plan.Node == "" {
		return nil
	}
	switch plan.Stage {
	case raftcoord.RecoverDone:
		fmt.Fprintf(w, "recovered on %s.  it is the only Raft voter and the primary of every shard.\n", plan.Node)
	case raftcoord.RecoverRaftRestarted:
		fmt.Fprintf(w, "Raft on %s has it as the only voter, and the table did not change.  run recover on %s again.\n", plan.Node, plan.Node)
	default:
		fmt.Fprintf(w, "recovery plan for %s.  nothing changed.\n", plan.Node)
	}
	fmt.Fprintf(w, "Raft voters dropped: %s\n", recoverNames(nodeIDs(plan.Nodes, true)))
	fmt.Fprintf(w, "nodes removed: %s\n", recoverNames(plan.Removed))
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	if len(plan.Nodes) > 0 {
		fmt.Fprintln(tw, "NODE\tRAFT VOTE\tADDRESS\tPROOF THAT IT STOPPED")
		for _, n := range plan.Nodes {
			vote := "no"
			if n.Voter {
				vote = "yes"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", n.ID, vote, cmp.Or(n.Addr, "-"), proofText(n))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	if len(plan.Shards) == 0 {
		_, err := fmt.Fprintln(w, "the table has no shards")
		return err
	}
	fmt.Fprintln(tw, "SHARD\tPRIMARY BEFORE\tPRIMARY AFTER\tIN SYNC AFTER")
	for _, s := range plan.Shards {
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\n", s.Shard, cmp.Or(s.Primary, "-"), plan.Node, plan.Node)
	}
	return tw.Flush()
}

// proofText is the proof that a dropped node does not run after the
// recovery, or why there is none.
func proofText(v raftcoord.RecoverNode) string {
	switch v.Proof {
	case raftcoord.ProofFence:
		return "it answers, and recover retires it first"
	case raftcoord.ProofFenced:
		return "it retired"
	case raftcoord.ProofForced:
		return "--force-dead"
	}
	return "none, " + v.Blocker
}

// nodeIDs returns the IDs of nodes.  with voters set it returns only the
// IDs of the Raft voters.
func nodeIDs(nodes []raftcoord.RecoverNode, voters bool) []string {
	out := make([]string, 0, len(nodes))
	for _, n := range nodes {
		if n.Voter || !voters {
			out = append(out, n.ID)
		}
	}
	return out
}

func recoverNames(names []string) string {
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}
