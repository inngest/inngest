package cluster

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func followerDivergences(t *testing.T, reason string) int64 {
	t.Helper()
	n, _ := clusterMetricValue(t, "inngest_statestore_follower_divergences_total", map[string]string{
		"shard_kind": "kv", "reason": reason,
	})
	return n
}

func TestFollowerCountsOneGapUntilRecovery(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	f := NewFollower(1, nil, clk)
	f.SetShardKind(ShardKindKV)
	var logs bytes.Buffer
	f.SetLogger(slog.New(slog.NewTextHandler(&logs, nil)))
	before := followerDivergences(t, "lsn_gap")
	heartbeat := ReplBatchMsg{ShardID: 1, Term: 1, PrevLSN: 30}
	one := wal.Record{ShardID: 1, Term: 1, LSN: 1, PrefixHash: 1}
	ahead := wal.Record{ShardID: 1, Term: 1, LSN: 5000, PrefixHash: 2}
	data := ReplBatchMsg{ShardID: 1, Term: 1, Records: []wal.Record{ahead}}
	hole := ReplBatchMsg{ShardID: 1, Term: 1, Records: []wal.Record{one, ahead}}

	for _, batch := range []ReplBatchMsg{heartbeat, data, hole, heartbeat} {
		ack := f.HandleBatch(batch)
		require.False(t, ack.OK)
		require.True(t, ack.NeedCatchup)
		require.True(t, f.NeedsCatchup())
		require.Zero(t, ack.DurableLSN)
		require.NotEmpty(t, ack.ErrMsg)
		clk.Advance(6 * time.Second)
	}
	require.Equal(t, int64(1), followerDivergences(t, "lsn_gap")-before)
	require.Equal(t, 1, strings.Count(logs.String(), "reason=lsn_gap"))

	f.ClearGapNeedsCatchup()
	require.True(t, f.HandleBatch(hole).NeedCatchup)
	require.Equal(t, int64(2), followerDivergences(t, "lsn_gap")-before)
	require.True(t, f.HandleBatch(ReplBatchMsg{ShardID: 1, Term: 1, Records: []wal.Record{one}}).OK)
	require.False(t, f.NeedsCatchup())
	require.True(t, f.HandleBatch(data).NeedCatchup)
	require.Equal(t, int64(3), followerDivergences(t, "lsn_gap")-before)
}

func TestFollowerOverlapBeforeKVReset(t *testing.T) {
	const sid uint32 = 131
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	w, err := wal.Open(sim.NewSimFS(sim.NewRand(13101)), wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	t.Cleanup(func() { _ = coord.Close() })

	memPool, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
	require.NoError(t, err)
	t.Cleanup(func() { _ = memPool.Close() })

	sh, err := OpenKVGroup(KVGroupConfig{
		GroupID:          sid,
		Clock:            clk,
		WALCoord:         coord,
		WAL:              w,
		MemDB:            memPool.DBForGroup(sid),
		OverlayBytes:     16 << 20,
		CommitTracking:   true,
		DeferEngineApply: true,
		StartFenced:      true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sh.Close() })
	sh.UnfenceFollower(1)

	follower := NewFollower(sid, sh, clk)
	follower.SetWAL(w)

	makeRec := func(term, lsn, prevHash uint64, tag string) wal.Record {
		k := makeKVTestKey("budget", fmt.Sprintf("%s-%d-%d", tag, term, lsn))
		val := makeDeterministicVal(64<<10, byte(lsn+term))
		mutPayload := kvengine.AppendMutation(nil, kvengine.Mutation{
			Op:    kvengine.OpPut,
			Key:   k,
			Meta:  kvstore.Meta{Version: lsn},
			Value: val,
		})
		// Each record targets its own partition starting at FirstSeq=1 so r3
		// validates contiguously on an empty post-reset KVGroup.
		payload, encErr := partition.EncodeEnvelope(partition.MutationEnvelope{
			PartitionID:    partition.PartitionID(lsn),
			OwnershipEpoch: 1,
			FirstSeq:       1,
			BatchCount:     1,
			Payload:        mutPayload,
		})
		require.NoError(t, encErr)
		return wal.Record{
			Type:       wal.RecPartitionBatch,
			ShardID:    sid,
			Term:       term,
			LSN:        lsn,
			PrefixHash: wal.NextPrefixHash(prevHash, term, lsn, wal.RecPartitionBatch, payload),
			Payload:    payload,
		}
	}

	r1 := makeRec(1, 1, 0, "one")
	r2 := makeRec(1, 2, r1.PrefixHash, "two")
	r3 := makeRec(1, 3, r2.PrefixHash, "three")
	require.NoError(t, sh.AppendShardReset(1, 2, r2.PrefixHash))
	follower.SyncFromStore()

	// a batch sent before the snapshot can arrive after the WAL reset.
	// the follower has the hash at LSN 2 but cannot check LSN 1 alone.
	mismatches := followerDivergences(t, "prefix_mismatch")
	unverified := followerDivergences(t, "overlap_unverified")
	batch := ReplBatchMsg{ShardID: sid, Term: 1, LeaderCommittedLSN: 2, Records: []wal.Record{r1}}
	ack := follower.HandleBatch(batch)
	require.False(t, ack.OK)
	require.True(t, ack.NeedTruncate)
	require.Contains(t, ack.ErrMsg, "unable to verify overlapping record at lsn 1")
	require.Equal(t, r2.PrefixHash, ack.PrefixHash)
	require.Equal(t, r2.LSN, sh.CommittedLSN())
	require.Equal(t, unverified+1, followerDivergences(t, "overlap_unverified"))
	require.Equal(t, mismatches, followerDivergences(t, "prefix_mismatch"))

	bad := r2
	bad.PrefixHash ^= 1
	batch.Records = []wal.Record{bad}
	ack = follower.HandleBatch(batch)
	require.True(t, ack.NeedTruncate)
	require.Contains(t, ack.ErrMsg, "prefix hash mismatch")
	require.Equal(t, mismatches+1, followerDivergences(t, "prefix_mismatch"))

	batch.Records = []wal.Record{r1, r2, r3}
	ack = follower.HandleBatch(batch)
	require.True(t, ack.OK, ack.ErrMsg)
	require.Equal(t, r3.PrefixHash, ack.PrefixHash)
	require.Equal(t, r3.LSN, ack.DurableLSN)
}

func TestMountEmptyShardPreLatchesCatchupBeforeApplyTable(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	node, err := NewNode(NodeConfig{
		NodeID:     "n3-d0",
		Addr:       "n3-d0:9000",
		ShardKinds: NewShardKindSet(ShardKindKV),
		InMemory:   true,
		Clock:      clk,
		KeyTTL:     24 * time.Hour,
	})
	require.NoError(t, err)
	defer func() { _ = node.Close() }()

	// Case 1: Empty shard joined to an already-committed shard (MinCommittedTerm > 0).
	// A primary batch arriving in ModeInit before ApplyTable runs must return
	// NeedCatchup without recording a false lsn_gap divergence.
	msCommitted, err := node.openShardForMount(ShardRow{
		ShardID:          1,
		Kind:             ShardKindKV,
		Term:             1,
		MinCommittedTerm: 1,
		Primary:          "n0-d0",
		Replicas:         []string{"n0-d0", "n1-d0", "n2-d0", "n3-d0"},
		InSync:           []string{"n0-d0", "n1-d0", "n2-d0"},
	}, 0, nil)
	require.NoError(t, err)
	defer func() {
		msCommitted.replica.Stop()
		_ = msCommitted.closeStore()
	}()
	require.Equal(t, ModeInit, msCommitted.replica.Mode())
	require.True(t, msCommitted.replica.follower.NeedsCatchup())

	before := followerDivergences(t, "lsn_gap")
	payload := EncodeReplBatch(ReplBatchMsg{
		ShardID: 1,
		Term:    1,
		Epoch:   5,
		Records: []wal.Record{{ShardID: 1, Term: 1, LSN: 5000, PrefixHash: 0xdeadbeef}},
	})
	respMsgID, respPayload, err := msCommitted.replica.HandleRPC(context.Background(), MsgReplBatch, payload)
	require.NoError(t, err)
	require.Equal(t, MsgReplAck, respMsgID)
	ack, err := DecodeReplAck(respPayload)
	require.NoError(t, err)
	require.False(t, ack.OK)
	require.True(t, ack.NeedCatchup)
	require.Equal(t, before, followerDivergences(t, "lsn_gap"), "pre-ApplyTable batch on empty joined replica must not record lsn_gap")

	// Case 2: Brand-new virgin shard (MinCommittedTerm == 0) must NOT pre-latch catchup.
	msVirgin, err := node.openShardForMount(ShardRow{
		ShardID:          2,
		Kind:             ShardKindKV,
		Term:             1,
		MinCommittedTerm: 0,
		Primary:          "n0-d0",
		Replicas:         []string{"n0-d0", "n1-d0", "n2-d0"},
		InSync:           []string{"n0-d0", "n1-d0", "n2-d0"},
	}, 0, nil)
	require.NoError(t, err)
	defer func() {
		msVirgin.replica.Stop()
		_ = msVirgin.closeStore()
	}()
	require.False(t, msVirgin.replica.follower.NeedsCatchup())
}
