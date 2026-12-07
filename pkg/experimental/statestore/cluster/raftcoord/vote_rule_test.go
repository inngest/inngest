package raftcoord

import (
	"strconv"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/stretchr/testify/require"
)

func vrNoReplace(cfg *Config) {
	cfg.DisableAutoVoterReplace = true
}

// vrElectionBound is the time that two live voters of three get to elect a
// leader.  it is 20 heartbeat and election timeouts of fastInternalRaft.
func vrElectionBound() time.Duration {
	conf := raft.DefaultConfig()
	fastInternalRaft(conf)
	return 20 * (conf.HeartbeatTimeout + conf.ElectionTimeout)
}

func vrSuffrage(n *discNode, raftID string) (raft.ServerSuffrage, bool) {
	f := n.coord.Raft().GetConfiguration()
	if f.Error() != nil {
		return 0, false
	}
	for _, s := range f.Configuration().Servers {
		if string(s.ID) == raftID {
			return s.Suffrage, true
		}
	}
	return 0, false
}

func vrLeaderAmong(nodes ...*discNode) *discNode {
	for _, n := range nodes {
		if !n.killed && n.coord.IsLeader() {
			return n
		}
	}
	return nil
}

// TestVoteRulePromotionLagLeaderCrash starts the voters lead and other and a
// caught-up nonvoter promoted.  lead promotes promoted while one of the two
// others cannot get the entry, and the promotion commits on lead and the
// other one.  then lead dies.  other and promoted are two live voters of
// three, so they must elect a leader.
//
// in voter_has_entry, other has the promotion entry and promoted does not.
// promoted is a nonvoter in its own configuration and must give its vote.
// in promoted_has_entry, promoted has the entry and other does not.  other
// sees promoted as a nonvoter and must give its vote, and promoted must not
// need a PreVote from other.
func TestVoteRulePromotionLagLeaderCrash(t *testing.T) {
	for _, tc := range []struct {
		name string
		// lagPromoted cuts lead from promoted during the promotion.  when it
		// is false, lead is cut from other.
		lagPromoted bool
	}{
		{
			name:        "voter_has_entry",
			lagPromoted: true,
		},
		{
			name:        "promoted_has_entry",
			lagPromoted: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newDiscHarness(t)
			voters := []*discNode{
				h.startNode("n0", "10.0.0.1", "raft-n0", vrNoReplace),
				h.startNode("n1", "10.0.0.2", "raft-n1", vrNoReplace),
				h.startNode("n2", "10.0.0.3", "raft-n2", vrNoReplace),
			}
			require.Eventually(t, func() bool {
				l := vrLeaderAmong(voters...)
				if l == nil {
					return false
				}
				n, err := l.coord.VoterCount()
				return err == nil && n == 3
			}, 20*time.Second, 15*time.Millisecond)
			promoted := h.startNode("n3", "10.0.0.4", "raft-n3", vrNoReplace)
			require.Eventually(t, promoted.coord.InCluster, 20*time.Second, 15*time.Millisecond)

			lead := h.waitLeader()
			var other, gone *discNode
			for _, n := range voters {
				switch {
				case n == lead:
				case other == nil:
					other = n
				default:
					gone = n
				}
			}
			require.NoError(t, lead.coord.Raft().RemoveServer(raft.ServerID(gone.coord.RaftID()), 0, 5*time.Second).Error())
			h.kill(gone)
			require.Eventually(t, func() bool {
				return promoted.coord.Raft().AppliedIndex() >= lead.coord.Raft().LastIndex() &&
					other.coord.Raft().AppliedIndex() >= lead.coord.Raft().LastIndex()
			}, 10*time.Second, 10*time.Millisecond, "promoted and other must catch up")
			s, ok := vrSuffrage(promoted, promoted.coord.RaftID())
			require.True(t, ok)
			require.Equal(t, raft.Nonvoter, s)

			withEntry, lagging := promoted, other
			if tc.lagPromoted {
				withEntry, lagging = other, promoted
			}
			mdCut(lead, lagging)
			require.NoError(t, lead.coord.Raft().AddVoter(raft.ServerID(promoted.coord.RaftID()), raft.ServerAddress(promoted.raddr), 0, 5*time.Second).Error())
			require.Eventually(t, func() bool {
				s, ok := vrSuffrage(withEntry, promoted.coord.RaftID())
				return ok && s == raft.Voter
			}, 5*time.Second, 10*time.Millisecond)
			s, _ = vrSuffrage(lagging, promoted.coord.RaftID())
			require.Equal(t, raft.Nonvoter, s, "the lagging server must not have the promotion entry")
			h.kill(lead)

			require.Eventually(t, func() bool {
				return vrLeaderAmong(other, promoted) != nil
			}, vrElectionBound(), 10*time.Millisecond, "two live voters of three must elect a leader")
		})
	}
}

func vrStat(t *testing.T, n *discNode, key string) uint64 {
	t.Helper()
	v, err := strconv.ParseUint(n.coord.Raft().Stats()[key], 10, 64)
	require.NoError(t, err)
	return v
}

// TestVoteRuleRemovedServerCannotRaiseTerm removes the voter removed while it
// is cut from the cluster, so it keeps its old configuration and log.  then
// the leader dies and other is the only live voter, with no leader.  a
// RequestVote from removed at a much higher term must not change the term of
// other, because the log of removed is behind the log of other.  without the
// check, removed raises the term of the voters in each election and the live
// voters lose their leader.
func TestVoteRuleRemovedServerCannotRaiseTerm(t *testing.T) {
	h := newDiscHarness(t)
	voters := []*discNode{
		h.startNode("n0", "10.0.0.1", "raft-n0", vrNoReplace),
		h.startNode("n1", "10.0.0.2", "raft-n1", vrNoReplace),
		h.startNode("n2", "10.0.0.3", "raft-n2", vrNoReplace),
	}
	require.Eventually(t, func() bool {
		l := vrLeaderAmong(voters...)
		if l == nil {
			return false
		}
		n, err := l.coord.VoterCount()
		return err == nil && n == 3
	}, 20*time.Second, 15*time.Millisecond)

	lead := h.waitLeader()
	var other, removed *discNode
	for _, n := range voters {
		switch {
		case n == lead:
		case other == nil:
			other = n
		default:
			removed = n
		}
	}
	mdCut(lead, removed)
	mdCut(other, removed)
	require.NoError(t, lead.coord.Raft().RemoveServer(raft.ServerID(removed.coord.RaftID()), 0, 5*time.Second).Error())
	require.Eventually(t, func() bool {
		_, ok := vrSuffrage(other, removed.coord.RaftID())
		return !ok
	}, 5*time.Second, 10*time.Millisecond, "other must apply the removal")
	_, ok := vrSuffrage(removed, removed.coord.RaftID())
	require.True(t, ok, "removed must keep its old configuration")
	h.kill(lead)
	require.Eventually(t, func() bool {
		addr, _ := other.coord.Raft().LeaderWithID()
		return addr == ""
	}, vrElectionBound(), 10*time.Millisecond, "other must lose its leader")

	mdLink(other, removed)
	term := other.coord.Raft().CurrentTerm() + 1000
	req := &raft.RequestVoteRequest{
		RPCHeader: raft.RPCHeader{
			ProtocolVersion: raft.ProtocolVersionMax,
			ID:              []byte(removed.coord.RaftID()),
			Addr:            []byte(removed.raddr),
		},
		Term:         term,
		LastLogIndex: removed.coord.Raft().LastIndex(),
		LastLogTerm:  vrStat(t, removed, "last_log_term"),
	}
	var resp raft.RequestVoteResponse
	err := removed.trans.RequestVote(raft.ServerID(other.coord.RaftID()), raft.ServerAddress(other.raddr), req, &resp)
	require.Less(t, other.coord.Raft().CurrentTerm(), term, "a removed server must not raise the term of a voter")
	require.ErrorIs(t, err, errVoteLogBehind)
	require.False(t, resp.Granted)
}

// TestVoteRulePromotedServerWinsLaggingVoter cuts the voter lagging from the
// other servers.  while it is cut, the leader adds promoted, promotes it and
// removes the third voter.  the configuration is lead, lagging and promoted,
// and lagging has an older configuration without promoted.  then lead dies
// and lagging comes back.  promoted has the newer log and needs the vote of
// lagging, so lagging must give it.  a vote rule that refuses a candidate
// outside the configuration of lagging leaves the cluster with no leader.
func TestVoteRulePromotedServerWinsLaggingVoter(t *testing.T) {
	h := newDiscHarness(t)
	voters := []*discNode{
		h.startNode("n0", "10.0.0.1", "raft-n0", vrNoReplace),
		h.startNode("n1", "10.0.0.2", "raft-n1", vrNoReplace),
		h.startNode("n2", "10.0.0.3", "raft-n2", vrNoReplace),
	}
	require.Eventually(t, func() bool {
		l := vrLeaderAmong(voters...)
		if l == nil {
			return false
		}
		n, err := l.coord.VoterCount()
		return err == nil && n == 3
	}, 20*time.Second, 15*time.Millisecond)

	lead := h.waitLeader()
	var lagging, third *discNode
	for _, n := range voters {
		switch {
		case n == lead:
		case lagging == nil:
			lagging = n
		default:
			third = n
		}
	}
	mdCut(lead, lagging)
	mdCut(third, lagging)
	promoted := h.startNode("n3", "10.0.0.4", "raft-n3", vrNoReplace)
	mdCut(promoted, lagging)
	require.Eventually(t, promoted.coord.InCluster, 20*time.Second, 15*time.Millisecond)
	require.Eventually(t, func() bool {
		return promoted.coord.Raft().AppliedIndex() >= lead.coord.Raft().LastIndex()
	}, 10*time.Second, 10*time.Millisecond, "promoted must catch up")
	require.NoError(t, lead.coord.Raft().AddVoter(raft.ServerID(promoted.coord.RaftID()), raft.ServerAddress(promoted.raddr), 0, 5*time.Second).Error())
	require.NoError(t, lead.coord.Raft().RemoveServer(raft.ServerID(third.coord.RaftID()), 0, 5*time.Second).Error())
	h.kill(third)
	require.Eventually(t, func() bool {
		s, ok := vrSuffrage(promoted, promoted.coord.RaftID())
		_, hasThird := vrSuffrage(promoted, third.coord.RaftID())
		return ok && s == raft.Voter && !hasThird
	}, 5*time.Second, 10*time.Millisecond, "promoted must store its promotion and the removal of the third voter")
	_, ok := vrSuffrage(lagging, promoted.coord.RaftID())
	require.False(t, ok, "lagging must not have promoted in its configuration")

	h.kill(lead)
	mdLink(lagging, promoted)
	require.Eventually(t, promoted.coord.IsLeader, vrElectionBound(), 10*time.Millisecond,
		"promoted must win the vote of lagging and become the leader")
}
