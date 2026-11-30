package constraintstore

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/admin"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/clusterfx"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/raftcoord"
)

// raftView returns the Raft leader and membership from the leader's own
// answer, or from the first node that has a membership when the leader did
// not answer.
func raftView(st admin.ClusterStatus) (string, []raftcoord.Member) {
	var leader string
	var members []raftcoord.Member
	for _, v := range st.Nodes {
		if v.Status == nil || len(v.Status.Members) == 0 {
			continue
		}
		if v.Status.Leader == v.Status.Node.Name {
			return v.Status.Leader, v.Status.Members
		}
		if members == nil {
			leader, members = v.Status.Leader, v.Status.Members
		}
	}
	return leader, members
}

// answered returns the status of a node when the process at its address is
// that node.  after a restart at the same address another node answers.
func answered(v admin.NodeView) *admin.StatusReply {
	if v.Status == nil || v.Status.Node.Name != v.Name {
		return nil
	}
	return v.Status
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func short(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// renderStatus writes the status of a cluster for people.
func renderStatus(w io.Writer, st admin.ClusterStatus) {
	leader, members := raftView(st)
	var voters, others []string
	for _, m := range members {
		if m.Voter {
			voters = append(voters, m.ID)
		} else {
			others = append(others, m.ID)
		}
	}
	fmt.Fprintf(w, "Raft leader:      %s\n", orDash(leader))
	fmt.Fprintf(w, "Raft voters:      %s\n", orDash(strings.Join(voters, ", ")))
	fmt.Fprintf(w, "Raft non-voters:  %s\n", orDash(strings.Join(others, ", ")))
	fmt.Fprintf(w, "table version:    %d\n\n", st.Table.Version)

	seated := map[string]bool{}
	for _, row := range st.Table.Shards {
		for _, n := range row.Replicas {
			seated[n] = true
		}
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NODE\tADDR\tBOOT ID\tREACHABLE\tDRAINING\tSPARE\tREADY")
	for _, v := range st.Nodes {
		boot := short(st.Table.Nodes[v.Name].BootID)
		spare := yesNo(!seated[v.Name])
		s := answered(v)
		if s == nil {
			why := "no, " + v.Error
			if v.Status != nil {
				why = "no, " + v.Status.Node.Name + " answers at the address"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t-\t%s\t-\n", v.Name, v.Addr, orDash(boot), why, spare)
			continue
		}
		ready := "yes"
		if why := clusterfx.Unready(s.Node, s.Table, 0, 0); why != "" {
			ready = "no, " + why
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\tyes\t%s\t%s\t%s\n", v.Name, v.Addr, short(s.Node.BootID), yesNo(s.Node.Draining), spare, ready)
	}
	_ = tw.Flush()
	if len(st.Table.Shards) == 0 {
		fmt.Fprintln(w, "\nthe table has no shards")
		return
	}

	// lsn is the last LSN of every replica that answered, by node and shard.
	lsn := map[string]map[int]uint64{}
	for _, v := range st.Nodes {
		s := answered(v)
		if s == nil {
			continue
		}
		lsn[v.Name] = map[int]uint64{}
		for _, r := range s.Node.Replicas {
			lsn[v.Name][r.Shard] = r.LastLSN
		}
	}
	fmt.Fprintln(w)
	tw = tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "SHARD\tPRIMARY\tREPLICAS\tIN SYNC\tFOLLOWER LAG")
	for i, row := range st.Table.Shards {
		var lags []string
		for _, n := range row.Replicas {
			if n == row.Primary {
				continue
			}
			p, okP := lsn[row.Primary][i]
			f, okF := lsn[n][i]
			switch {
			case !okP || !okF:
				lags = append(lags, n+"=?")
			case f >= p:
				lags = append(lags, n+"=0")
			default:
				lags = append(lags, fmt.Sprintf("%s=%d", n, p-f))
			}
		}
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\n", i, orDash(row.Primary), strings.Join(row.Replicas, ","), strings.Join(row.InSync, ","), orDash(strings.Join(lags, " ")))
	}
	_ = tw.Flush()
}

// rowChange is one shard row before and after a change.
type rowChange struct {
	Shard  int
	Before cluster.ShardRow
	After  cluster.ShardRow
}

// changedRows returns the rows whose primary, replicas or in-sync set
// differ between two tables.
func changedRows(before, after *cluster.Table) []rowChange {
	var out []rowChange
	for i, b := range before.Shards {
		if i >= len(after.Shards) {
			break
		}
		a := after.Shards[i]
		if a.Primary != b.Primary || !slices.Equal(a.Replicas, b.Replicas) || !slices.Equal(a.InSync, b.InSync) {
			out = append(out, rowChange{
				Shard:  i,
				Before: b,
				After:  a,
			})
		}
	}
	return out
}

// renderChanges writes one line for each changed row.
func renderChanges(w io.Writer, changes []rowChange) {
	if len(changes) == 0 {
		fmt.Fprintln(w, "no shard row changed")
		return
	}
	for _, c := range changes {
		var parts []string
		if c.Before.Primary != c.After.Primary {
			parts = append(parts, fmt.Sprintf("primary %s -> %s", orDash(c.Before.Primary), orDash(c.After.Primary)))
		}
		if !slices.Equal(c.Before.Replicas, c.After.Replicas) {
			parts = append(parts, fmt.Sprintf("replicas %s -> %s", strings.Join(c.Before.Replicas, ","), strings.Join(c.After.Replicas, ",")))
		}
		if !slices.Equal(c.Before.InSync, c.After.InSync) {
			parts = append(parts, fmt.Sprintf("in sync %s -> %s", strings.Join(c.Before.InSync, ","), strings.Join(c.After.InSync, ",")))
		}
		fmt.Fprintf(w, "shard %d: %s\n", c.Shard, strings.Join(parts, ", "))
	}
}

// replaceBlocker returns why the table refuses to give the seats of old to
// by, or "" when it accepts.  the checks are the ones of the table.  a
// replace that the table has done already is accepted again.
func replaceBlocker(tbl *cluster.Table, old, by string) string {
	if done, ok := tbl.Removed[old]; ok {
		if done == by {
			return ""
		}
		return fmt.Sprintf("%s was replaced by %s", old, done)
	}
	if _, ok := tbl.Nodes[by]; !ok {
		return fmt.Sprintf("%s is not registered", by)
	}
	_, known := tbl.Nodes[old]
	var inSync []string
	for i, row := range tbl.Shards {
		if !slices.Contains(row.Replicas, old) {
			continue
		}
		known = true
		if slices.Contains(row.InSync, old) {
			inSync = append(inSync, fmt.Sprint(i))
		}
		if slices.Contains(row.Replicas, by) {
			return fmt.Sprintf("%s is a replica of shard %d already", by, i)
		}
	}
	if !known {
		return fmt.Sprintf("%s is not in the table", old)
	}
	if len(inSync) > 0 {
		return fmt.Sprintf("%s is in the in-sync set of shards %s, drain it first", old, strings.Join(inSync, ","))
	}
	return ""
}

// replaceProgress returns one line about the node by after a replace, and
// whether it is in every in-sync set of its shards and has a Raft vote when
// the table asks for one.
func replaceProgress(st admin.ClusterStatus, by string) (string, bool) {
	seats, inSync := 0, 0
	for _, row := range st.Table.Shards {
		if slices.Contains(row.Replicas, by) {
			seats++
			if slices.Contains(row.InSync, by) {
				inSync++
			}
		}
	}
	_, members := raftView(st)
	voter := false
	for _, m := range members {
		if m.ID == by {
			voter = m.Voter
		}
	}
	wantVoter := st.Table.Nodes[by].Voter
	line := fmt.Sprintf("%s is in sync in %d of %d shards, Raft voter %s", by, inSync, seats, yesNo(voter))
	return line, seats > 0 && inSync == seats && (!wantVoter || voter)
}
