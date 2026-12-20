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

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/topk"
)

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func formatMS(ms int64) string {
	if ms <= 0 {
		return "-"
	}
	return (time.Duration(ms) * time.Millisecond).String()
}

func formatKindCounts(m map[string]int) string {
	if len(m) == 0 {
		return "-"
	}
	var parts []string
	for _, k := range slices.Sorted(maps.Keys(m)) {
		parts = append(parts, fmt.Sprintf("%s=%d", k, m[k]))
	}
	return strings.Join(parts, " ")
}

// FormatBytes formats a byte count in human-readable IEC units (B, KiB, MiB,
// GiB, TiB).
func FormatBytes(n int64) string {
	if n < 0 {
		return "-" + FormatBytes(-n)
	}
	const (
		kib = 1 << 10
		mib = 1 << 20
		gib = 1 << 30
		tib = 1 << 40
	)
	switch {
	case n >= tib:
		return fmt.Sprintf("%.2f TiB", float64(n)/float64(tib))
	case n >= gib:
		return fmt.Sprintf("%.2f GiB", float64(n)/float64(gib))
	case n >= mib:
		return fmt.Sprintf("%.2f MiB", float64(n)/float64(mib))
	case n >= kib:
		return fmt.Sprintf("%.1f KiB", float64(n)/float64(kib))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

// FormatBytesPerSec formats a byte throughput rate in human-readable IEC units
// per second.
func FormatBytesPerSec(bps float64) string {
	if bps < 0 {
		return "-" + FormatBytesPerSec(-bps)
	}
	const (
		kib = 1 << 10
		mib = 1 << 20
		gib = 1 << 30
	)
	switch {
	case bps >= gib:
		return fmt.Sprintf("%.2f GiB/s", bps/gib)
	case bps >= mib:
		return fmt.Sprintf("%.2f MiB/s", bps/mib)
	case bps >= kib:
		return fmt.Sprintf("%.1f KiB/s", bps/kib)
	default:
		return fmt.Sprintf("%.0f B/s", bps)
	}
}

// FormatRate formats an operations-per-second rate cleanly.
func FormatRate(rps float64) string {
	switch {
	case rps >= 1000:
		return fmt.Sprintf("%.1fk/s", rps/1000)
	case rps >= 10:
		return fmt.Sprintf("%.1f/s", rps)
	default:
		return fmt.Sprintf("%.2f/s", rps)
	}
}

func formatBoundedCount(val, errBound int64) string {
	if errBound > 0 {
		return fmt.Sprintf("%d (<=%d)", val, val+errBound)
	}
	return fmt.Sprintf("%d", val)
}

func formatBoundedBytes(val, errBound int64) string {
	if errBound > 0 {
		return fmt.Sprintf("%s (<=%s)", FormatBytes(val), FormatBytes(val+errBound))
	}
	return FormatBytes(val)
}

// RenderStatus writes a single node's operational status.
func RenderStatus(w io.Writer, resp StatusResponse, asJSON bool) error {
	if asJSON {
		return writeJSON(w, resp)
	}
	st := resp.Status
	fmt.Fprintf(w, "node:             %s\n", orDash(st.NodeID))
	fmt.Fprintf(w, "addr:             %s\n", orDash(st.Addr))
	fmt.Fprintf(w, "az:               %s\n", orDash(st.AZ))
	fmt.Fprintf(w, "boot id:          %s\n", orDash(shortID(st.BootID)))
	fmt.Fprintf(w, "voter:            %s\n", yesNo(st.Voter))
	fmt.Fprintf(w, "closed:           %s\n", yesNo(st.Closed))
	fmt.Fprintf(w, "table version:    %d\n", resp.TableVersion)
	fmt.Fprintf(w, "shards:           %d mounted / %d total (%d open primaries)\n",
		st.MountedShards, st.TotalShards, st.OpenPrimaries)
	fmt.Fprintf(w, "primaries:        %s\n", formatKindCounts(st.PrimariesByKind))
	fmt.Fprintf(w, "followers:        %s\n", formatKindCounts(st.FollowersByKind))
	if resp.RaftLeader != "" || resp.RaftState != "" || len(resp.RaftMembers) > 0 {
		fmt.Fprintf(w, "raft state:       %s (term %d, leader %s)\n",
			orDash(resp.RaftState), resp.RaftTerm, orDash(resp.RaftLeader))
	}

	if len(st.WALStripes) > 1 {
		fmt.Fprintf(w, "wal:              %d stripes, disk %s, halted %d\n", len(st.WALStripes), FormatBytes(st.WAL.CurrentDiskBytes), len(haltedWALStripes(&st)))
		for i, stripe := range st.WALStripes {
			fmt.Fprintf(w, "  stripe %d:       %d records, %d batches, pending %s, disk %s, halted %s\n",
				i, stripe.RecordsWritten, stripe.BatchesWritten, FormatBytes(int64(stripe.PendingBytes)), FormatBytes(stripe.CurrentDiskBytes), yesNo(stripe.Halted))
		}
	} else {
		fmt.Fprintf(w, "wal:              %d segments (%d active, %d sealed), durable LSN %d, disk %s, halted %s\n",
			st.WAL.Segments, st.WAL.ActiveSegments, st.WAL.SealedSegments,
			st.WAL.DurableLSN, FormatBytes(st.WAL.CurrentDiskBytes), yesNo(st.WAL.Halted))
	}
	if st.KV.MountedShards > 0 || st.KV.OverlayBudgetBytes > 0 {
		fmt.Fprintf(w, "kv:               %d shards, overlay %s / %s, max apply lag %d\n",
			st.KV.MountedShards, FormatBytes(st.KV.OverlayBytes), FormatBytes(st.KV.OverlayBudgetBytes), st.KV.MaxApplyLagLSN)
	}
	if tr := st.Transport; tr != nil {
		fmt.Fprintf(w, "transport:        %d conns, sent %s, recv %s, dials ok=%d fail=%d auth_fail=%d\n",
			tr.Connections, FormatBytes(tr.SentBytes), FormatBytes(tr.ReceivedBytes),
			tr.DialsOK, tr.DialsFailed, tr.DialsAuthFailed)
	}
	return nil
}

// RenderClusterStatus writes a cluster-wide status overview across all nodes
// and shards.
func RenderClusterStatus(w io.Writer, res ClusterStatusResult, asJSON bool) error {
	if asJSON {
		return writeJSON(w, res)
	}
	var voters, nonVoters []string
	for _, m := range res.RaftMembers {
		if m.Voter {
			voters = append(voters, m.ID)
		} else {
			nonVoters = append(nonVoters, m.ID)
		}
	}
	fmt.Fprintf(w, "seed:             %s\n", orDash(res.Seed))
	fmt.Fprintf(w, "table version:    %d\n", res.TableVersion)
	fmt.Fprintf(w, "raft leader:      %s (term %d)\n", orDash(res.RaftLeader), res.RaftTerm)
	fmt.Fprintf(w, "raft voters:      %s\n", orDash(strings.Join(voters, ", ")))
	fmt.Fprintf(w, "raft non-voters:  %s\n\n", orDash(strings.Join(nonVoters, ", ")))

	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NODE\tADDR\tAZ\tVOTER\tREACHABLE\tSHARDS\tOPEN PRI\tWAL DISK\tKV OVERLAY\tSTATE")
	for _, n := range res.Nodes {
		if n.Status == nil {
			fmt.Fprintf(tw, "%s\t%s\t-\t-\tno (%s)\t-\t-\t-\t-\t-\n",
				orDash(n.NodeID), orDash(n.Addr), orDash(n.Error))
			continue
		}
		st := n.Status.Status
		kvStr := "-"
		if st.KV.MountedShards > 0 || st.KV.OverlayBudgetBytes > 0 {
			kvStr = fmt.Sprintf("%s/%s", FormatBytes(st.KV.OverlayBytes), FormatBytes(st.KV.OverlayBudgetBytes))
		}
		state := "ok"
		if st.Closed {
			state = "closed"
		} else if st.WAL.Halted {
			state = "wal_halted"
			if halted := len(haltedWALStripes(&st)); halted < len(st.WALStripes) {
				state = fmt.Sprintf("wal_degraded (%d/%d halted)", halted, len(st.WALStripes))
			}
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\tyes\t%d/%d\t%d\t%s\t%s\t%s\n",
			orDash(n.NodeID), orDash(n.Addr), orDash(st.AZ), yesNo(st.Voter),
			st.MountedShards, st.TotalShards, st.OpenPrimaries,
			FormatBytes(st.WAL.CurrentDiskBytes), kvStr, state)
	}
	if err := tw.Flush(); err != nil {
		return err
	}

	if res.Table != nil && len(res.Table.Shards) > 0 {
		fmt.Fprintln(w)
		tw = tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "SHARD\tKIND\tTERM\tEPOCH\tPRIMARY\tREPLICAS\tIN SYNC\tEXPANDING")
		for _, id := range slices.Sorted(maps.Keys(res.Table.Shards)) {
			sr := res.Table.Shards[id]
			fmt.Fprintf(tw, "%d\t%s\t%d\t%d\t%s\t%s\t%s\t%s\n",
				sr.ShardID, sr.Kind.String(), sr.Term, sr.Epoch,
				orDash(sr.Primary),
				orDash(strings.Join(sr.Replicas, ",")),
				orDash(strings.Join(sr.InSync, ",")),
				orDash(strings.Join(sr.Expanding, ",")))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}

	if len(res.NodeErrors) > 0 {
		fmt.Fprintln(w, "\nnode errors:")
		for _, id := range slices.Sorted(maps.Keys(res.NodeErrors)) {
			fmt.Fprintf(w, "  %s: %s\n", id, res.NodeErrors[id])
		}
	}
	return nil
}

// RenderRaft writes a node's HashiCorp Raft state, membership, and raw stats.
func RenderRaft(w io.Writer, resp RaftDebugResponse, asJSON bool) error {
	if asJSON {
		return writeJSON(w, resp)
	}
	st := resp.RaftStats
	fmt.Fprintf(w, "node:               %s\n", orDash(resp.NodeID))
	fmt.Fprintf(w, "configured:         %s\n", yesNo(resp.Configured))
	if resp.Error != "" {
		fmt.Fprintf(w, "error:              %s\n", resp.Error)
		return nil
	}
	fmt.Fprintf(w, "state:              %s\n", orDash(st.State))
	fmt.Fprintf(w, "term:               %d\n", st.Term)
	fmt.Fprintf(w, "leader:             %s (%s)\n", orDash(resp.Leader), orDash(st.LeaderAddr))
	fmt.Fprintf(w, "log index:          last=%d (term %d), commit=%d, applied=%d\n",
		st.LastLogIndex, st.LastLogTerm, st.CommitIndex, st.AppliedIndex)
	fmt.Fprintf(w, "fsm table version:  %d\n", st.FSMTableVersion)
	fmt.Fprintf(w, "last contact:       %s\n", formatMS(st.LastContactMS))
	fmt.Fprintf(w, "members:            %d voters, %d non-voters\n", st.Voters, st.NonVoters)
	if resp.MembersError != "" {
		fmt.Fprintf(w, "members error:      %s\n", resp.MembersError)
	}

	if len(resp.Members) > 0 {
		fmt.Fprintln(w)
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "MEMBER\tRAFT ADDR\tRPC ADDR\tSUFFRAGE\tVOTER")
		for _, m := range resp.Members {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n",
				m.ID, orDash(m.RaftAddr), orDash(m.Addr), orDash(m.Suffrage), yesNo(m.Voter))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}

	if len(st.Stats) > 0 {
		fmt.Fprintln(w)
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "STAT\tVALUE")
		for _, k := range slices.Sorted(maps.Keys(st.Stats)) {
			fmt.Fprintf(tw, "%s\t%s\n", k, st.Stats[k])
		}
		return tw.Flush()
	}
	return nil
}

// RenderReports writes coordinator heartbeat reports and optional seed
// discovery results.
func RenderReports(w io.Writer, resp ReportsDebugResponse, asJSON bool) error {
	if asJSON {
		return writeJSON(w, resp)
	}
	r := resp.Reports
	role := "Raft leader"
	if !r.IsLeader {
		role = "not Raft leader"
	}
	fmt.Fprintf(w, "node:             %s (%s)\n", orDash(resp.NodeID), role)
	fmt.Fprintf(w, "leader:           %s (%s)\n", orDash(r.LeaderID), orDash(r.LeaderAddr))
	fmt.Fprintf(w, "table version:    %d\n", r.TableVersion)
	fmt.Fprintf(w, "leader for:       %s\n", formatMS(r.LeaderForMS))
	fmt.Fprintf(w, "grace remaining:  %s\n", formatMS(r.GraceRemainingMS))
	fmt.Fprintf(w, "lease ttl:        %s (max drift %s)\n", formatMS(r.LeaseTTLMS), formatMS(r.MaxDriftMS))

	if len(r.Nodes) > 0 {
		fmt.Fprintln(w)
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "NODE\tBOOT ID\tALIVE\tAGE\tLEASE LEFT\tRAFT\tSHARDS\tDISK FREE\tFLAGS")
		for _, n := range r.Nodes {
			raftRole := "-"
			switch {
			case n.Voter:
				raftRole = "voter"
			case n.InRaft:
				raftRole = "non-voter"
			}
			var flags []string
			if n.Degraded {
				flags = append(flags, "degraded")
			}
			if n.Drain {
				flags = append(flags, "drain")
			}
			if n.Removed {
				flags = append(flags, "removed")
			}
			ageStr := "-"
			if n.Reported {
				ageStr = fmt.Sprintf("%dms", n.AgeMS)
			}
			diskStr := "-"
			if n.DiskTotalBytes > 0 {
				diskStr = fmt.Sprintf("%s/%s", FormatBytes(int64(n.DiskFreeBytes)), FormatBytes(int64(n.DiskTotalBytes)))
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\n",
				n.NodeID, orDash(shortID(n.BootID)), yesNo(n.Alive), ageStr,
				formatMS(n.LeaseRemainingMS), raftRole, n.ShardCount, diskStr,
				orDash(strings.Join(flags, ",")))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}

	if d := resp.Discovery; d != nil {
		fmt.Fprintf(w, "\ndiscovery:        configured=%s seeds=%s\n",
			yesNo(d.Configured), orDash(strings.Join(d.Seeds, ", ")))
		if d.Error != "" {
			fmt.Fprintf(w, "discovery error:  %s\n", d.Error)
		}
		if len(d.Replies) > 0 {
			tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "ADDR\tNODE\tRAFT ADDR\tIN CLUSTER\tLEADER\tFRESH")
			for _, sr := range d.Replies {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
					sr.Addr, orDash(sr.Reply.ID), orDash(sr.Reply.RaftAddr),
					yesNo(sr.Reply.InCluster), orDash(sr.Reply.Leader),
					orDash(strings.Join(sr.Reply.Fresh, ",")))
			}
			if err := tw.Flush(); err != nil {
				return err
			}
		}
	}
	return nil
}

// RenderShard writes detailed state for a single shard replica.
func RenderShard(w io.Writer, resp ShardDebugResponse, asJSON bool) error {
	if asJSON {
		return writeJSON(w, resp)
	}
	d := resp.Shard
	fmt.Fprintf(w, "node:             %s\n", orDash(resp.NodeID))
	fmt.Fprintf(w, "shard:            %d (%s)\n", d.ShardID, orDash(d.Kind))
	fmt.Fprintf(w, "role / mode:      %s / %s (open=%s, fenced=%s)\n",
		orDash(d.Role), orDash(d.Mode), yesNo(d.Open), yesNo(d.Fenced))
	fmt.Fprintf(w, "wal stripe:       %d (halted=%s)\n", d.WALStripe, yesNo(d.WALHalted))
	fmt.Fprintf(w, "term / epoch:     term %d, epoch %d\n", d.Term, d.Epoch)
	fmt.Fprintf(w, "membership:       primary=%s replicas=%s in_sync=%s expanding=%s\n",
		orDash(d.Primary),
		orDash(strings.Join(d.Replicas, ",")),
		orDash(strings.Join(d.InSync, ",")),
		orDash(strings.Join(d.Expanding, ",")))
	fmt.Fprintf(w, "lsn:              durable=%d committed=%d applied=%d apply_lag=%d\n",
		d.DurableLSN, d.CommittedLSN, d.AppliedLSN, d.ApplyLagLSN)
	fmt.Fprintf(w, "tail:             %s (%d records)\n", FormatBytes(int64(d.TailBytes)), d.TailRecords)
	if d.KVOverlayBudget > 0 || d.KVOverlayBytes > 0 {
		fmt.Fprintf(w, "kv overlay:       %s / %s\n", FormatBytes(d.KVOverlayBytes), FormatBytes(d.KVOverlayBudget))
	}
	if d.NeedsCatchup {
		fmt.Fprintln(w, "needs catchup:    yes")
	}
	if d.ApplyStalled {
		fmt.Fprintln(w, "apply stalled:    yes")
	}
	if d.UnhealthyErr != "" {
		fmt.Fprintf(w, "unhealthy:        %s\n", d.UnhealthyErr)
	}
	if s := d.TopKSummary; s != nil {
		fmt.Fprintf(w, "recent traffic:   %d ops (%s), write=%s (%s), read=%s (%s), errors=%d\n",
			s.TotalOps, FormatRate(s.EstRPS),
			FormatBytes(s.TotalWriteBytes), FormatBytesPerSec(s.EstWriteBytesPerSec),
			FormatBytes(s.TotalReadBytes), FormatBytesPerSec(s.EstReadBytesPerSec),
			s.TotalErrors)
	}

	if len(d.Peers) > 0 {
		fmt.Fprintln(w)
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "PEER\tIN SYNC\tEXPANDING\tACKED LSN\tAPPLIED LSN\tLAG LSN\tACK P99\tERRS")
		for _, p := range d.Peers {
			p99 := "-"
			if p.AckP99US > 0 {
				p99 = fmt.Sprintf("%dus", p.AckP99US)
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%d\t%d\t%s\t%d\n",
				p.NodeID, yesNo(p.InSync), yesNo(p.Expanding),
				p.AckedLSN, p.AppliedLSN, p.LagLSN, p99, p.ConsecutiveErrs)
		}
		return tw.Flush()
	}
	return nil
}

// RenderShards writes the single-node or cluster-wide shards table.
func RenderShards(w io.Writer, res ClusterShardsResult, asJSON bool) error {
	if asJSON {
		return writeJSON(w, res)
	}
	fmt.Fprintf(w, "nodes:          %d\n", res.Nodes)
	fmt.Fprintf(w, "table version:  %d\n", res.TableVersion)
	fmt.Fprintf(w, "replicas:       %d\n", len(res.Shards))

	if len(res.NodeErrors) > 0 {
		fmt.Fprintln(w, "\nnode errors:")
		for _, id := range slices.Sorted(maps.Keys(res.NodeErrors)) {
			fmt.Fprintf(w, "  %s: %s\n", id, res.NodeErrors[id])
		}
	}

	if len(res.Shards) == 0 {
		return nil
	}

	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "SHARD\tKIND\tNODE\tROLE\tOPEN\tTERM\tIN SYNC\tDURABLE\tCOMMITTED\tAPPLIED\tLAG\tTAIL\tKV OVERLAY\tOPS\tSTALLED")
	for _, ns := range res.Shards {
		s := ns.Shard
		kvStr := "-"
		if s.KVOverlayBudget > 0 || s.KVOverlayBytes > 0 {
			kvStr = fmt.Sprintf("%s/%s", FormatBytes(s.KVOverlayBytes), FormatBytes(s.KVOverlayBudget))
		}
		var ops int64
		if s.TopKSummary != nil {
			ops = s.TopKSummary.TotalOps
		}
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%d\t%d/%d\t%d\t%d\t%d\t%d\t%s\t%s\t%d\t%s\n",
			s.ShardID, s.Kind, orDash(ns.NodeID), s.Role, yesNo(s.Open), s.Term,
			len(s.InSync), len(s.Replicas),
			s.DurableLSN, s.CommittedLSN, s.AppliedLSN, s.ApplyLagLSN,
			FormatBytes(int64(s.TailBytes)), kvStr, ops, yesNo(s.ApplyStalled))
	}
	return tw.Flush()
}

// RenderTable writes the cluster routing table as JSON or human-readable tables.
func RenderTable(w io.Writer, tbl *cluster.Table, asJSON bool) error {
	if asJSON {
		return writeJSON(w, tbl)
	}
	if tbl == nil {
		_, err := fmt.Fprintln(w, "table: <nil>")
		return err
	}
	fmt.Fprintf(w, "version:     %d\n", tbl.Version)
	fmt.Fprintf(w, "rf:          %d\n", tbl.RF)
	fmt.Fprintf(w, "lease ttl:   %s (max drift %s)\n", tbl.LeaseTTL(), tbl.MaxDrift())
	fmt.Fprintf(w, "shards:      %d total (run=%d, idem=%d, kv=%d)\n",
		len(tbl.Shards), len(tbl.RunShardIDs), len(tbl.IdemShardIDs), len(tbl.KVShardIDs))
	fmt.Fprintf(w, "epochs:      %d\n", len(tbl.Epochs))

	if len(tbl.Nodes) > 0 {
		fmt.Fprintln(w)
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "NODE\tADDR\tAZ\tBOOT ID\tVOTER\tWEIGHT\tFLAGS")
		for _, id := range slices.Sorted(maps.Keys(tbl.Nodes)) {
			n := tbl.Nodes[id]
			var flags []string
			if n.Degraded {
				flags = append(flags, "degraded")
			}
			if n.Drain {
				flags = append(flags, "drain")
			}
			if n.Removed {
				flags = append(flags, "removed")
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%s\n",
				n.ID, orDash(n.Addr), orDash(n.AZ), orDash(shortID(n.BootID)),
				yesNo(n.Voter), n.Weight, orDash(strings.Join(flags, ",")))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}

	if len(tbl.Shards) > 0 {
		fmt.Fprintln(w)
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "SHARD\tKIND\tTERM\tEPOCH\tPRIMARY\tREPLICAS\tIN SYNC\tEXPANDING")
		for _, id := range slices.Sorted(maps.Keys(tbl.Shards)) {
			sr := tbl.Shards[id]
			fmt.Fprintf(tw, "%d\t%s\t%d\t%d\t%s\t%s\t%s\t%s\n",
				sr.ShardID, sr.Kind.String(), sr.Term, sr.Epoch,
				orDash(sr.Primary),
				orDash(strings.Join(sr.Replicas, ",")),
				orDash(strings.Join(sr.InSync, ",")),
				orDash(strings.Join(sr.Expanding, ",")))
		}
		return tw.Flush()
	}
	return nil
}

// RenderReady writes whether a node is ready along with diagnostic details.
func RenderReady(w io.Writer, resp ReadyResponse, asJSON bool) error {
	if asJSON {
		return writeJSON(w, resp)
	}
	if resp.Ready {
		fmt.Fprintf(w, "%s is ready\n", orDash(resp.NodeID))
	} else {
		fmt.Fprintf(w, "%s is not ready: %s\n", orDash(resp.NodeID), orDash(resp.Reason))
	}
	if len(resp.Details) > 0 {
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "DETAIL\tVALUE")
		for _, k := range slices.Sorted(maps.Keys(resp.Details)) {
			fmt.Fprintf(tw, "%s\t%v\n", k, resp.Details[k])
		}
		return tw.Flush()
	}
	return nil
}

// RenderTopK writes rolling heavy-hitter traffic, unique keys, payload
// histogram, top tenants by ops/write-bytes/read-bytes/errors, and top hot keys.
func RenderTopK(w io.Writer, res ClusterTopKResult, asJSON bool) error {
	if asJSON {
		return writeJSON(w, res)
	}
	s := res.Snapshot
	fmt.Fprintf(w, "nodes:                %d\n", res.Nodes)
	fmt.Fprintf(w, "shards:               %d\n", res.ShardsIncluded)
	fmt.Fprintf(w, "window:               %.1fs\n", s.WindowSeconds)
	fmt.Fprintf(w, "rolling unique keys:  %d\n", s.RollingUniqueKeys)
	fmt.Fprintf(w, "total ops:            %d (%s; reads=%d writes=%d errors=%d)\n",
		s.TotalOps, FormatRate(s.EstRPS), s.TotalReads, s.TotalWrites, s.TotalErrors)
	fmt.Fprintf(w, "write throughput:     %s (%s)\n", FormatBytes(s.TotalWriteBytes), FormatBytesPerSec(s.EstWriteBytesPerSec))
	fmt.Fprintf(w, "read throughput:      %s (%s)\n", FormatBytes(s.TotalReadBytes), FormatBytesPerSec(s.EstReadBytesPerSec))
	fmt.Fprintf(w, "max payload:          %s\n", FormatBytes(s.MaxPayloadBytes))

	if len(res.NodeErrors) > 0 {
		fmt.Fprintln(w, "\nnode errors:")
		for _, id := range slices.Sorted(maps.Keys(res.NodeErrors)) {
			fmt.Fprintf(w, "  %s: %s\n", id, res.NodeErrors[id])
		}
	}

	if err := renderPayloadBins(w, "payload size histogram:", s.PayloadBytesBins); err != nil {
		return err
	}

	if len(s.TopTenantsByOps) > 0 {
		fmt.Fprintln(w, "\ntop tenants (by ops):")
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "TENANT\tKIND\tEST OPS\tREADS\tWRITES\tERRORS\tRATE\tWRITE BYTES\tREAD BYTES")
		for _, e := range s.TopTenantsByOps {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%d\t%d\t%s\t%s\t%s\n",
				e.Tenant, orDash(e.ShardKind), formatBoundedCount(e.EstOps, e.EstOpsError),
				e.EstReads, e.EstWrites, e.EstErrors,
				FormatRate(e.EstRPS), FormatBytes(e.EstWriteBytes), FormatBytes(e.EstReadBytes))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}

	if len(s.TopTenantsByWriteBytes) > 0 {
		fmt.Fprintln(w, "\ntop tenants (by write bytes):")
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "TENANT\tKIND\tWRITE BYTES\tWRITE RATE\tMAX PAYLOAD\tWRITES\tOPS")
		for _, e := range s.TopTenantsByWriteBytes {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%d\n",
				e.Tenant, orDash(e.ShardKind), formatBoundedBytes(e.EstWriteBytes, e.EstWriteBytesError),
				FormatBytesPerSec(e.EstWriteBytesPerSec), FormatBytes(e.MaxPayloadBytes),
				e.EstWrites, e.EstOps)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}

	if len(s.TopTenantsByReadBytes) > 0 {
		fmt.Fprintln(w, "\ntop tenants (by read bytes):")
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "TENANT\tKIND\tREAD BYTES\tREAD RATE\tREADS\tOPS")
		for _, e := range s.TopTenantsByReadBytes {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%d\n",
				e.Tenant, orDash(e.ShardKind), formatBoundedBytes(e.EstReadBytes, e.EstReadBytesError),
				FormatBytesPerSec(e.EstReadBytesPerSec), e.EstReads, e.EstOps)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}

	if len(s.TopTenantsByErrors) > 0 {
		fmt.Fprintln(w, "\ntop tenants (by errors):")
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "TENANT\tKIND\tERRORS\tERR RATE\tOPS\tLAST REASON")
		for _, e := range s.TopTenantsByErrors {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%s\n",
				e.Tenant, orDash(e.ShardKind), formatBoundedCount(e.EstErrors, e.EstErrorsError),
				FormatRate(e.EstErrorRPS), e.EstOps, orDash(e.LastErrReason))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}

	if err := renderLatency(w, res.Snapshot, false); err != nil {
		return err
	}
	if err := renderAttribution(w, res.Snapshot); err != nil {
		return err
	}
	return renderHotKeys(w, s.TopHotKeys)
}

// RenderTenant writes tenant-scoped rolling traffic totals, per-shard-kind
// breakdown, shard-wide payload histogram, and hot keys.
func RenderTenant(w io.Writer, res ClusterTenantResult, asJSON bool) error {
	if asJSON {
		return writeJSON(w, res)
	}
	s := res.Summary
	fmt.Fprintf(w, "tenant:            %s\n", orDash(res.Tenant))
	fmt.Fprintf(w, "nodes:             %d\n", res.Nodes)
	fmt.Fprintf(w, "shards:            %d\n", res.ShardsIncluded)
	fmt.Fprintf(w, "window:            %.1fs\n", s.WindowSeconds)
	if s.TotalOpsError > 0 {
		fmt.Fprintf(w, "total ops:         %d (upper <=%d; %s; reads=%d writes=%d errors=%s)\n",
			s.TotalOps, s.TotalOps+s.TotalOpsError, FormatRate(s.EstRPS),
			s.TotalReads, s.TotalWrites, formatBoundedCount(s.TotalErrors, s.TotalErrorsError))
	} else {
		fmt.Fprintf(w, "total ops:         %d (%s; reads=%d writes=%d errors=%s)\n",
			s.TotalOps, FormatRate(s.EstRPS),
			s.TotalReads, s.TotalWrites, formatBoundedCount(s.TotalErrors, s.TotalErrorsError))
	}
	if s.TotalWriteBytesError > 0 {
		fmt.Fprintf(w, "write bytes:       %s (upper <=%s; %s)\n",
			FormatBytes(s.TotalWriteBytes), FormatBytes(s.TotalWriteBytes+s.TotalWriteBytesError),
			FormatBytesPerSec(s.EstWriteBytesPerSec))
	} else {
		fmt.Fprintf(w, "write bytes:       %s (%s)\n", FormatBytes(s.TotalWriteBytes), FormatBytesPerSec(s.EstWriteBytesPerSec))
	}
	if s.TotalReadBytesError > 0 {
		fmt.Fprintf(w, "read bytes:        %s (upper <=%s; %s)\n",
			FormatBytes(s.TotalReadBytes), FormatBytes(s.TotalReadBytes+s.TotalReadBytesError),
			FormatBytesPerSec(s.EstReadBytesPerSec))
	} else {
		fmt.Fprintf(w, "read bytes:        %s (%s)\n", FormatBytes(s.TotalReadBytes), FormatBytesPerSec(s.EstReadBytesPerSec))
	}
	fmt.Fprintf(w, "max payload:       %s\n", FormatBytes(s.MaxPayloadBytes))
	if s.LastErrReason != "" {
		fmt.Fprintf(w, "last error:        %s\n", s.LastErrReason)
	}

	if len(res.NodeErrors) > 0 {
		fmt.Fprintln(w, "\nnode errors:")
		for _, id := range slices.Sorted(maps.Keys(res.NodeErrors)) {
			fmt.Fprintf(w, "  %s: %s\n", id, res.NodeErrors[id])
		}
	}

	if len(s.ByKind) > 0 {
		fmt.Fprintln(w, "\nby shard kind:")
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "KIND\tOPS\tREADS\tWRITES\tERRORS\tRATE\tWRITE BYTES\tREAD BYTES\tLAST ERR")
		for _, e := range s.ByKind {
			fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%s\t%s\t%s\t%s\t%s\n",
				orDash(e.ShardKind),
				formatBoundedCount(e.EstOps, e.EstOpsError),
				e.EstReads, e.EstWrites,
				formatBoundedCount(e.EstErrors, e.EstErrorsError),
				FormatRate(e.EstRPS),
				formatBoundedBytes(e.EstWriteBytes, e.EstWriteBytesError),
				formatBoundedBytes(e.EstReadBytes, e.EstReadBytesError),
				orDash(e.LastErrReason))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}

	if err := renderPayloadBins(w, "shard payload size histogram (all tenants):", s.PayloadBytesBins); err != nil {
		return err
	}
	if q := res.QueueLatency; q != nil {
		fmt.Fprintf(w, "\nQueue job timings in microseconds (%.1fs rolling window)\nOldest eligible job  %d ms\n", q.WindowSeconds, q.OldestEligibleAgeMS)
		if q.Partial {
			fmt.Fprintln(w, "Partial queue coverage.")
		}
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "TIMING\tSAMPLES\tMEAN\tP50\tP95\tP99\tP99.9\tMAX\t>100MS")
		fmt.Fprint(tw, "system wait\t")
		renderTiming(tw, q.SystemWait)
		fmt.Fprint(tw, "sojourn wait\t")
		renderTiming(tw, q.SojournWait)
		fmt.Fprint(tw, "queue wait\t")
		renderTiming(tw, q.QueueWait)
		fmt.Fprint(tw, "execution\t")
		renderTiming(tw, q.Execution)
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	if err := renderLatency(w, res.Snapshot, true); err != nil {
		return err
	}
	if err := renderAttribution(w, res.Snapshot); err != nil {
		return err
	}
	return renderHotKeys(w, s.TopHotKeys)
}

func renderAttribution(w io.Writer, snap topk.TopKSnapshot) error {
	for _, group := range []struct {
		name string
		rows []topk.TenantTrafficEntry
	}{
		{"functions", snap.TopFunctionsByOps},
		{"apps", snap.TopAppsByOps},
	} {
		if len(group.rows) == 0 {
			continue
		}
		fmt.Fprintf(w, "\ntop %s (by ops)\n", group.name)
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tTENANT\tKIND\tEST OPS\tREADS\tWRITES\tERRORS\tRATE\tWRITE BYTES\tREAD BYTES")
		for _, e := range group.rows {
			id := e.FunctionID
			if id == "" {
				id = e.AppID
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%d\t%d\t%s\t%s\t%s\n",
				id, orDash(e.Tenant), orDash(e.ShardKind), formatBoundedCount(e.EstOps, e.EstOpsError),
				e.EstReads, e.EstWrites, e.EstErrors,
				FormatRate(e.EstRPS), FormatBytes(e.EstWriteBytes), FormatBytes(e.EstReadBytes))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	return nil
}

func renderPayloadBins(w io.Writer, heading string, bins [16]int64) error {
	hasBins := false
	for _, n := range bins {
		if n > 0 {
			hasBins = true
			break
		}
	}
	if !hasBins {
		return nil
	}
	fmt.Fprintf(w, "\n%s\n", heading)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "BUCKET\tCOUNT")
	for i, n := range bins {
		if n == 0 {
			continue
		}
		fmt.Fprintf(tw, "%s\t%d\n", topk.PayloadBytesBinLabels[i], n)
	}
	return tw.Flush()
}

func renderHotKeys(w io.Writer, keys []topk.HotKeyEntry) error {
	if len(keys) == 0 {
		return nil
	}
	fmt.Fprintln(w, "\ntop hot keys:")
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "TENANT\tKIND\tNAMESPACE\tKEY\tOPS\tERRORS\tRATE\tWRITE BYTES\tREAD BYTES")
	for _, k := range keys {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\t%s\n",
			k.Tenant, orDash(k.ShardKind), orDash(k.Namespace), k.Key,
			formatBoundedCount(k.EstOps, k.EstOpsError), k.EstErrors, FormatRate(k.EstRPS),
			FormatBytes(k.EstWriteBytes), FormatBytes(k.EstReadBytes))
	}
	return tw.Flush()
}
