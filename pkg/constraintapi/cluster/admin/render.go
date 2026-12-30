package admin

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/raftcoord"
	"github.com/inngest/inngest/pkg/constraintapi/memory"
)

// the Render functions write the answer of one CLI command.  asJSON writes
// the value as indented JSON, and false writes text for people.

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// raftView returns the Raft leader and membership from the leader's own
// answer, or from the first node that has a membership when the leader did
// not answer.
func raftView(st ClusterStatus) (string, []raftcoord.Member) {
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
func answered(v NodeView) *StatusReply {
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

// age writes a duration in milliseconds, or "-" for zero.
func age(d time.Duration) string {
	if d == 0 {
		return "-"
	}
	return d.Round(time.Millisecond).String()
}

// RenderStatus writes the status of a cluster.
func RenderStatus(w io.Writer, st ClusterStatus, asJSON bool) error {
	if asJSON {
		return writeJSON(w, st)
	}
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
	fmt.Fprintf(w, "table version:    %d\n", st.Table.Version)
	fmt.Fprintf(w, "active protocol:  %d\n\n", st.Table.ActiveProtocol())

	seated := map[string]bool{}
	for _, row := range st.Table.Shards {
		for _, n := range row.Replicas {
			seated[n] = true
		}
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NODE\tADDR\tBOOT ID\tPROTOCOLS\tREACHABLE\tDRAINING\tSPARE\tREADY")
	for _, v := range st.Nodes {
		info, registered := st.Table.Nodes[v.Name]
		boot := short(info.BootID)
		protocols := "-"
		if registered {
			protocols = info.Protocols.String()
		}
		spare := yesNo(!seated[v.Name])
		s := answered(v)
		if s == nil {
			why := "no, " + v.Error
			if v.Status != nil {
				why = "no, " + v.Status.Node.Name + " answers at the address"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t-\t%s\t-\n", v.Name, v.Addr, orDash(boot), protocols, why, spare)
			continue
		}
		ready := "yes"
		if why := Unready(s.Node, s.Table, 0, 0); why != "" {
			ready = "no, " + why
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\tyes\t%s\t%s\t%s\n", v.Name, v.Addr, short(s.Node.BootID), protocols, yesNo(s.Node.Draining), spare, ready)
	}
	_ = tw.Flush()
	if len(st.Table.Shards) == 0 {
		fmt.Fprintln(w, "\nthe table has no shards")
		return nil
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
	return tw.Flush()
}

// RenderDrain writes the shard rows that a drain changed.
func RenderDrain(w io.Writer, res DrainResult, asJSON bool) error {
	if asJSON {
		return writeJSON(w, res)
	}
	if len(res.Changed) == 0 {
		_, err := fmt.Fprintln(w, "no shard row changed")
		return err
	}
	for _, c := range res.Changed {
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
		if _, err := fmt.Fprintf(w, "shard %d: %s\n", c.Shard, strings.Join(parts, ", ")); err != nil {
			return err
		}
	}
	return nil
}

// RenderReplace writes the end of a replace that ReplaceWait waited for.
func RenderReplace(w io.Writer, old, by string, asJSON bool) error {
	if asJSON {
		return writeJSON(w, map[string]string{
			"Old": old,
			"New": by,
		})
	}
	_, err := fmt.Fprintf(w, "%s has the seats of %s and is in sync in every one of them\n", by, old)
	return err
}

// RenderInit writes the table after Init.
func RenderInit(w io.Writer, tbl *cluster.Table, asJSON bool) error {
	if asJSON {
		return writeJSON(w, tbl)
	}
	_, err := fmt.Fprintf(w, "the table has %d shards with %d replicas each\n", len(tbl.Shards), tbl.RF)
	return err
}

// RenderTable writes the table as JSON, also when asJSON is false.
func RenderTable(w io.Writer, tbl *cluster.Table, _ bool) error {
	return writeJSON(w, tbl)
}

// RenderRaft writes the Raft state of one node.
func RenderRaft(w io.Writer, st raftcoord.RaftStats, asJSON bool) error {
	if asJSON {
		return writeJSON(w, st)
	}
	fmt.Fprintf(w, "node:           %s\n", st.ID)
	fmt.Fprintf(w, "state:          %s\n", st.State)
	fmt.Fprintf(w, "Raft leader:    %s\n", orDash(st.Leader))
	fmt.Fprintf(w, "target voters:  %d\n", st.TargetVoters)
	if st.MembersError != "" {
		fmt.Fprintf(w, "membership:     %s\n", st.MembersError)
	}
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "MEMBER\tVOTER")
	for _, m := range st.Members {
		fmt.Fprintf(tw, "%s\t%s\n", m.ID, yesNo(m.Voter))
	}
	fmt.Fprintln(tw)
	fmt.Fprintln(tw, "STAT\tVALUE")
	for _, k := range slices.Sorted(maps.Keys(st.Stats)) {
		fmt.Fprintf(tw, "%s\t%s\n", k, st.Stats[k])
	}
	return tw.Flush()
}

// RenderReports writes what the controller of the Raft leader knows about
// every node.
func RenderReports(w io.Writer, r raftcoord.Reports, asJSON bool) error {
	if asJSON {
		return writeJSON(w, r)
	}
	role := "the Raft leader"
	if !r.IsLeader {
		role = "not the Raft leader, it has no reports"
	}
	fmt.Fprintf(w, "node:               %s, %s\n", r.ID, role)
	fmt.Fprintf(w, "Raft leader:        %s\n", orDash(r.Leader))
	fmt.Fprintf(w, "leader for:         %s\n", age(r.LeaderFor))
	fmt.Fprintf(w, "grace left:         %s\n", age(r.Grace))
	fmt.Fprintf(w, "heartbeat timeout:  %s\n", r.HeartbeatTimeout)
	fmt.Fprintf(w, "replace after:      %s\n\n", r.ReplaceAfter)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NODE\tBOOT ID\tLIVE\tREPORT AGE\tDEAD FOR\tSEATS\tRAFT\tLSN")
	for _, n := range r.Nodes {
		raft := "-"
		switch {
		case n.Voter:
			raft = "voter"
		case n.InRaft:
			raft = "non-voter"
		}
		var lsn []string
		for _, shard := range slices.Sorted(maps.Keys(n.LSN)) {
			lsn = append(lsn, fmt.Sprintf("%d=%d", shard, n.LSN[shard]))
		}
		deadFor := "-"
		if !n.Live {
			deadFor = age(n.DeadFor)
		}
		reportAge := "-"
		if n.Reported {
			reportAge = n.Age.Round(time.Millisecond).String()
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\n", n.Node, orDash(short(n.BootID)), yesNo(n.Live), reportAge, deadFor, n.Seats, raft, orDash(strings.Join(lsn, " ")))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if len(r.Replace) == 0 {
		_, err := fmt.Fprintln(w, "\nreplace now:  none")
		return err
	}
	fmt.Fprintln(w, "\nreplace now:")
	for _, c := range r.Replace {
		vote := ""
		if c.Voter {
			vote = ", with the Raft vote"
		}
		fmt.Fprintf(w, "  the seats of %s go to %s%s\n", c.Old, c.New, vote)
	}
	return nil
}

// RenderShard writes the state of one replica.
func RenderShard(w io.Writer, d cluster.ShardDebug, asJSON bool) error {
	if asJSON {
		return writeJSON(w, d)
	}
	open := ""
	if d.Open {
		open = ", open"
	}
	fmt.Fprintf(w, "shard:          %d\n", d.Shard)
	fmt.Fprintf(w, "role:           %s%s\n", d.Role, open)
	fmt.Fprintf(w, "term:           %d\n", d.Term)
	fmt.Fprintf(w, "nonce:          %d\n", d.Nonce)
	fmt.Fprintf(w, "row:            version %d, epoch %d, term %d, primary %s, replicas %s, in sync %s\n",
		d.Version, d.Row.Epoch, d.Row.Term, orDash(d.Row.Primary), orDash(strings.Join(d.Row.Replicas, ",")), orDash(strings.Join(d.Row.InSync, ",")))
	fmt.Fprintf(w, "last LSN:       %d\n", d.LastLSN)
	fmt.Fprintf(w, "applied LSN:    %d\n", d.AppliedLSN)
	fmt.Fprintf(w, "transferring:   %s\n", yesNo(d.Transferring))
	t := d.Tail
	fmt.Fprintf(w, "tail:           LSN %d to %d, %d records in %d chunks, %d of %d bytes, oldest %s of %s\n",
		t.FirstLSN, t.NextLSN, t.Records, t.Chunks, t.Bytes, t.MaxBytes, age(t.OldestAge), t.Window)
	fmt.Fprintf(w, "manager clock:  %d ms, idempotency records until %d ms\n", d.Manager.NowMS, d.Manager.IdempotencyEndMS)
	if f := d.Follower; f != nil {
		fmt.Fprintf(w, "follower:       primary %s, term %d, connected %s\n", f.Primary, f.Term, yesNo(f.Connected))
	}
	rp := d.Replicator
	if rp == nil {
		return nil
	}
	fmt.Fprintf(w, "replicator:     term %d, epoch %d, last LSN %d, stopped %s\n", rp.Term, rp.Epoch, rp.LastLSN, yesNo(rp.Stopped))
	fmt.Fprintf(w, "pending:        %d cycles, %d at level two, oldest %s\n\n", rp.Pending, rp.PendingTwo, age(rp.OldestPending))
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "FOLLOWER\tIN SYNC\tCONNECTED\tACKED\tBEHIND\tSILENT\tNEXT\tREADY\tBROKEN\tEXPANDING")
	for _, f := range rp.Followers {
		behind := "-"
		if rp.LastLSN >= f.Acked {
			behind = fmt.Sprint(rp.LastLSN - f.Acked)
		}
		next, ready := "-", "-"
		if f.Connected {
			next, ready = fmt.Sprint(f.Next), yesNo(f.Ready)
			if f.Transfer && !f.Ready {
				ready = "no, state transfer"
			}
		}
		expanding := "no"
		if f.Expanding {
			expanding = fmt.Sprintf("to %d", f.ExpandTarget)
			if f.ExpandProposed {
				expanding += ", proposed"
			}
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\t%s\t%s\t%s\t%s\t%s\n", f.Node, yesNo(f.InSync), yesNo(f.Connected), f.Acked, behind, age(f.Silent), next, ready, yesNo(f.Broken), expanding)
	}
	return tw.Flush()
}

// RenderDiscover writes one discovery round.
func RenderDiscover(w io.Writer, d raftcoord.Discovery, asJSON bool) error {
	if asJSON {
		return writeJSON(w, d)
	}
	fmt.Fprintf(w, "seeds:  %s\n\n", orDash(strings.Join(d.Seeds, ", ")))
	if len(d.Replies) == 0 {
		_, err := fmt.Fprintln(w, "no address answered")
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ADDR\tNODE\tRAFT ADDR\tIN CLUSTER\tFRESH NODES IT SAW")
	for _, r := range d.Replies {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", r.Addr, r.Reply.ID, r.Reply.RaftAddr, yesNo(r.Reply.InCluster), orDash(strings.Join(r.Reply.Fresh, ",")))
	}
	return tw.Flush()
}

// RenderReady writes whether one node is ready and why not.
func RenderReady(w io.Writer, r DebugReadyReply, asJSON bool) error {
	if asJSON {
		return writeJSON(w, r)
	}
	if r.Unready == "" {
		_, err := fmt.Fprintf(w, "%s is ready\n", r.Node)
		return err
	}
	_, err := fmt.Fprintf(w, "%s is not ready, %s\n", r.Node, r.Unready)
	return err
}

// RenderTopK writes Top-K traffic, rolling unique keys, live active-set counts,
// and the keys-per-function histogram.
func RenderTopK(w io.Writer, res TopKResult, asJSON bool) error {
	if asJSON {
		return writeJSON(w, res)
	}
	s := res.Snapshot
	fmt.Fprintf(w, "nodes:                %d\n", res.Nodes)
	fmt.Fprintf(w, "shards:               %d\n", res.Shards)
	fmt.Fprintf(w, "window:               %.1fs\n", s.WindowSeconds)
	fmt.Fprintf(w, "rolling unique keys:  %d\n", s.RollingUniqueKeys)
	fmt.Fprintf(w, "live sets:            %d\n", s.LiveSets)
	fmt.Fprintf(w, "live semaphores:      %d\n", s.LiveSemaphores)
	fmt.Fprintf(w, "live gcra:            %d\n", s.LiveGCRA)
	fmt.Fprintf(w, "live leases:          %d\n", s.LiveLeases)
	fmt.Fprintf(w, "max keys/function:    %d\n", s.MaxFunctionKeys)

	if len(res.NodeErrors) > 0 {
		fmt.Fprintln(w, "\nnode errors:")
		for _, name := range slices.Sorted(maps.Keys(res.NodeErrors)) {
			fmt.Fprintf(w, "  %s: %s\n", name, res.NodeErrors[name])
		}
	}

	hasBins := false
	for _, n := range s.KeysPerFunctionBins {
		if n > 0 {
			hasBins = true
			break
		}
	}
	if hasBins {
		fmt.Fprintln(w, "\nkeys per function:")
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "KEYS/FUNCTION\tFUNCTIONS")
		for i, n := range s.KeysPerFunctionBins {
			if n == 0 {
				continue
			}
			fmt.Fprintf(tw, "%s\t%d\n", memory.KeysPerFunctionBinLabels[i], n)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}

	if len(s.TopAccountsByReqs) > 0 {
		fmt.Fprintln(w, "\ntop accounts (by reqs):")
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "ACCOUNT\tEST REQS\tERR\tSAMPLES\tEST RPS\tEST LIMITED\tEST EXHAUSTED")
		for _, e := range s.TopAccountsByReqs {
			fmt.Fprintf(tw, "%s\t%d\t%d\t%d\t%.1f\t%d\t%d\n", e.AccountID, e.EstReqs, e.EstReqsError, e.Samples, e.EstRPS, e.EstLimited, e.EstExhausted)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}

	if len(s.TopFunctionsByReqs) > 0 {
		fmt.Fprintln(w, "\ntop functions (by reqs):")
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "ACCOUNT\tENV\tFUNCTION\tEST REQS\tERR\tSAMPLES\tEST RPS\tEST LIMITED\tEST EXHAUSTED")
		for _, e := range s.TopFunctionsByReqs {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%d\t%d\t%.1f\t%d\t%d\n", e.AccountID, e.EnvID, e.FunctionID, e.EstReqs, e.EstReqsError, e.Samples, e.EstRPS, e.EstLimited, e.EstExhausted)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}

	if len(s.TopHotKeys) > 0 {
		fmt.Fprintln(w, "\ntop hot keys:")
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "ACCOUNT\tSCOPE\tFUNCTION\tKIND\tKEY HASH\tEST REQS\tERR\tSAMPLES\tEST RPS\tEST LIMITED\tEST EXHAUSTED")
		for _, e := range s.TopHotKeys {
			fnStr := "-"
			if e.FunctionID != (uuid.UUID{}) {
				fnStr = e.FunctionID.String()
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%d\t%d\t%.1f\t%d\t%d\n", e.AccountID, orDash(e.Scope), fnStr, e.Kind, orDash(e.KeyHash), e.EstReqs, e.EstReqsError, e.Samples, e.EstRPS, e.EstLimited, e.EstExhausted)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}

	if len(s.TopAccountsBySets) > 0 {
		fmt.Fprintln(w, "\ntop accounts (by active sets):")
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "ACCOUNT\tACTIVE SETS\tACTIVE LEASES")
		for _, e := range s.TopAccountsBySets {
			fmt.Fprintf(tw, "%s\t%d\t%d\n", e.AccountID, e.ActiveSets, e.ActiveLeases)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}

	if len(s.TopFunctionsBySets) > 0 {
		fmt.Fprintln(w, "\ntop functions (by active sets):")
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "ACCOUNT\tENV\tFUNCTION\tACTIVE SETS\tACTIVE LEASES")
		for _, e := range s.TopFunctionsBySets {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%d\n", e.AccountID, e.EnvID, e.FunctionID, e.ActiveSets, e.ActiveLeases)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}

	if len(s.TopAccountsByLeases) > 0 {
		fmt.Fprintln(w, "\ntop accounts (by active leases):")
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "ACCOUNT\tACTIVE LEASES\tACTIVE SETS")
		for _, e := range s.TopAccountsByLeases {
			fmt.Fprintf(tw, "%s\t%d\t%d\n", e.AccountID, e.ActiveLeases, e.ActiveSets)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}

	if len(s.TopFunctionsByLeases) > 0 {
		fmt.Fprintln(w, "\ntop functions (by active leases):")
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "ACCOUNT\tENV\tFUNCTION\tACTIVE LEASES\tACTIVE SETS")
		for _, e := range s.TopFunctionsByLeases {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%d\n", e.AccountID, e.EnvID, e.FunctionID, e.ActiveLeases, e.ActiveSets)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}

	return nil
}

// RenderAccountInspect writes the live counter inspection for one account (or
// function).
func RenderAccountInspect(w io.Writer, res AccountInspectResult, asJSON bool) error {
	if asJSON {
		return writeJSON(w, res)
	}
	s := res.Snapshot
	fmt.Fprintf(w, "node:           %s\n", orDash(res.Node))
	fmt.Fprintf(w, "shard:          %d\n", res.Shard)
	fmt.Fprintf(w, "account:        %s\n", s.AccountID)
	if s.FunctionID != uuid.Nil {
		fmt.Fprintf(w, "function:       %s\n", s.FunctionID)
	}
	fmt.Fprintf(w, "now:            %d ms\n", s.NowMS)
	fmt.Fprintf(w, "active sets:    %d\n", s.ActiveSets)
	fmt.Fprintf(w, "active leases:  %d\n", s.ActiveLeases)
	if s.Truncated {
		fmt.Fprintf(w, "counters:       %d of %d (truncated)\n", len(s.Counters), s.TotalCounters)
	} else {
		fmt.Fprintf(w, "counters:       %d\n", s.TotalCounters)
	}

	if len(s.Counters) == 0 {
		return nil
	}

	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "SCOPE\tKIND\tFUNCTION\tKEY HASH\tUSAGE\tCAPACITY\tAVAIL\tLEASES\tEXHAUSTED\tDETAIL")
	for _, c := range s.Counters {
		fnStr := "-"
		if c.FunctionID != uuid.Nil {
			fnStr = c.FunctionID.String()
		}
		var detail string
		switch c.Kind {
		case constraintapi.ConstraintKindSemaphore:
			detail = fmt.Sprintf("weight=%d mode=%s", c.Weight, orDash(c.ReleaseMode))
		case constraintapi.ConstraintKindRateLimit, constraintapi.ConstraintKindThrottle:
			detail = fmt.Sprintf("limit=%d/%dms burst=%d", c.Limit, c.PeriodMS, c.Burst)
			if c.RetryAfterMS > 0 {
				detail += fmt.Sprintf(" retry=%dms", c.RetryAfterMS)
			}
			if c.TATMS > 0 {
				detail += fmt.Sprintf(" tat=%dms", c.TATMS)
			}
		default:
			detail = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%d\t%d\t%d\t%s\t%s\n",
			orDash(c.Scope), c.Kind, fnStr, orDash(c.KeyHash),
			c.Usage, c.Capacity, c.Available, c.ActiveLeases, yesNo(c.Exhausted), detail)
	}
	return tw.Flush()
}

// RenderShards writes the hot-shard skew table.
func RenderShards(w io.Writer, res ShardsResult, asJSON bool) error {
	if asJSON {
		return writeJSON(w, res)
	}
	fmt.Fprintf(w, "nodes:   %d\n", res.Nodes)
	if len(res.Shards) < res.TotalShards {
		fmt.Fprintf(w, "shards:  %d of %d\n", len(res.Shards), res.TotalShards)
	} else {
		fmt.Fprintf(w, "shards:  %d\n", res.TotalShards)
	}
	fmt.Fprintf(w, "sort:    %s\n", orDash(res.SortBy))

	if len(res.NodeErrors) > 0 {
		fmt.Fprintln(w, "\nnode errors:")
		for _, name := range slices.Sorted(maps.Keys(res.NodeErrors)) {
			fmt.Fprintf(w, "  %s: %s\n", name, res.NodeErrors[name])
		}
	}

	if len(res.Shards) == 0 {
		return nil
	}

	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "SHARD\tNODE\tIN SYNC\tEST RPS\tLIM RPS\tLEASES\tSETS\tSEMS\tGCRA\tKEYS\tTAIL BYTES\tTAIL RECS\tPENDING\tMAX LAG")
	for _, s := range res.Shards {
		fmt.Fprintf(tw, "%d\t%s\t%d/%d\t%.1f\t%.1f\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\n",
			s.Shard, s.Node, s.InSync, s.Replicas,
			s.EstRPS, s.EstLimitedRPS,
			s.LiveLeases, s.LiveSets, s.LiveSemaphores, s.LiveGCRA, s.RollingUniqueKeys,
			s.TailBytes, s.TailRecords, s.Pending, s.MaxLag)
	}
	return tw.Flush()
}
