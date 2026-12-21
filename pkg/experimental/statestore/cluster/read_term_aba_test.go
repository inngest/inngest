package cluster

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func abaAdvanceReports(ctx context.Context, tc *kvTestCluster, step time.Duration) {
	if tc.simClk != nil && step > 0 {
		tc.simClk.Advance(step)
	}
	for _, nid := range tc.nodeOrder {
		_, _ = tc.nodes[nid].SendReport(ctx)
	}
}

func abaWithKVKeyTable(g *KVGroup, tbl *Table, k kvstore.Key, fn func(kvTbl *kvengine.Table) error) error {
	if tbl != nil {
		if pr, _, ok := tbl.RouteKVKeyPartition(k); ok {
			part := g.partition(pr.PartitionID)
			if part == nil {
				return fmt.Errorf("missing partition %d on kv group %d", pr.PartitionID, g.groupID)
			}
			return g.WithPartitionTable(part, fn)
		}
	}
	return g.WithTable(fn)
}

func abaTransferAndWaitOpen(t *testing.T, ctx context.Context, tc *kvTestCluster, sid uint32, target string, wantTerm uint64) ShardRow {
	t.Helper()
	errCh := make(chan error, 1)
	go func() {
		errCh <- tc.client.TransferPrimary(ctx, sid, target)
	}()
	var xferErr error
	kvClusterWaitUntil(t, 15*time.Second, fmt.Sprintf("transfer shard %d to %s", sid, target), func() bool {
		abaAdvanceReports(ctx, tc, 5*time.Millisecond)
		select {
		case xferErr = <-errCh:
			return true
		default:
			return false
		}
	})
	require.NoError(t, xferErr)

	var sr ShardRow
	kvClusterWaitUntil(t, 15*time.Second, fmt.Sprintf("shard %d open on %s at term %d", sid, target, wantTerm), func() bool {
		abaAdvanceReports(ctx, tc, 10*time.Millisecond)
		cur, ok := tc.coord.Table().Shard(sid)
		if !ok || cur.Primary != target || cur.Term != wantTerm || cur.MinCommittedTerm != wantTerm {
			return false
		}
		rep := tc.nodes[target].Replica(sid)
		if rep == nil || !rep.IsOpen() || rep.CurrentTerm() != wantTerm {
			return false
		}
		if rep.CheckPrimaryRead() != nil || rep.store.IsFenced() {
			return false
		}
		for _, peer := range cur.InSync {
			if peer == target {
				continue
			}
			r := rep.Replicator()
			if r == nil || r.PeerAckedLSN(peer) < rep.store.CommittedLSN() {
				return false
			}
		}
		sr = cur
		return true
	})
	return sr
}

func abaFollowerOf(t *testing.T, sr ShardRow) string {
	t.Helper()
	for _, peer := range sr.InSync {
		if peer != sr.Primary {
			return peer
		}
	}
	t.Fatalf("shard %d has no in-sync follower (inSync=%v primary=%s)", sr.ShardID, sr.InSync, sr.Primary)
	return ""
}

func abaAssertTermABANotPrimary(t *testing.T, err error, sid uint32, primaryNode string, wantBefore, wantAfter uint64) {
	t.Helper()
	require.ErrorIs(t, err, ErrNotPrimary)
	var npe *NotPrimaryError
	require.ErrorAs(t, err, &npe)
	require.Equal(t, sid, npe.ShardID)
	require.Equal(t, primaryNode, npe.PrimaryNode)
	require.Equal(t, wantAfter, npe.Term)
	require.Contains(t, npe.Reason, fmt.Sprintf("read term changed from %d to %d", wantBefore, wantAfter))
}

func abaRunOp(t *testing.T, ctx context.Context, tc *kvTestCluster, desc string, fn func() error) {
	t.Helper()
	errCh := make(chan error, 1)
	go func() {
		errCh <- fn()
	}()
	var opErr error
	kvClusterWaitUntil(t, 15*time.Second, desc, func() bool {
		abaAdvanceReports(ctx, tc, 5*time.Millisecond)
		select {
		case opErr = <-errCh:
			return true
		default:
			return false
		}
	})
	require.NoError(t, opErr, desc)
}

func abaMakeRunID(ms uint64, seq byte) ulid.ULID {
	var id ulid.ULID
	_ = id.SetTime(ms)
	id[15] = seq
	return id
}

func abaRunCreateReq(id ulid.ULID, stepVal string) record.CreateRecordReq {
	return record.CreateRecordReq{
		ID: id,
		Meta: record.RecordMeta{
			ID:   id,
			Body: []byte(`{"term1":"meta"}`),
		},
		Events: [][]byte{[]byte(`{"ev":"term1-secret-ev"}`)},
		Items: []record.KeyedBlob{
			{ID: "s1", Data: []byte(stepVal)},
		},
		Order: []string{"s1"},
	}
}

// TestReadTermABA_RecheckReadDirect verifies CheckPrimaryReadTerm and
// recheckRead directly across:
//  1. Term 1 -> Term 2 -> Term 3 ABA (must reject with *NotPrimaryError even
//     though Term 3 has a fresh valid lease and !IsFenced()).
//  2. Same-term epoch bump (term=1, epoch=1 -> term=1, epoch=2 during a safe
//     same-primary membership change; must PASS recheckRead).
//  3. Follower, expired-lease, and closed-primary rejections from
//     CheckPrimaryReadTerm.
func TestReadTermABA_RecheckReadDirect(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_771_000_000, 0))
	tc := newKVTestCluster(t, kvClusterOpts{
		numNodes:                3,
		numRunShards:            1,
		numIdemShards:           1,
		numKVShards:             1,
		rf:                      2,
		useMemEngine:            true,
		useMemTransport:         true,
		clock:                   clk,
		leaseTTL:                2 * time.Second,
		maxDrift:                20 * time.Millisecond,
		reportInterval:          50 * time.Millisecond,
		kvCommitPersistInterval: 25 * time.Millisecond,
	})

	t.Run("term_1_to_term_2_to_term_3_rejected", func(t *testing.T) {
		tbl1 := tc.coord.Table()
		sid := tbl1.KVShardIDs[0]
		sr1, ok := tbl1.Shard(sid)
		require.True(t, ok)
		require.Equal(t, uint64(1), sr1.Term)
		p1 := sr1.Primary
		p2 := abaFollowerOf(t, sr1)

		n1 := tc.nodes[p1]
		n1.mu.RLock()
		ms1 := n1.replicas[sid]
		n1.mu.RUnlock()
		require.NotNil(t, ms1)

		termBefore, err := ms1.replica.CheckPrimaryReadTerm()
		require.NoError(t, err)
		require.Equal(t, uint64(1), termBefore)

		// Step down from Term 1 -> Term 2 on p2.
		_ = abaTransferAndWaitOpen(t, ctx, tc, sid, p2, 2)
		require.Equal(t, ModeFollower, ms1.replica.Mode())

		// Regain primaryship on p1 in Term 3 with a fresh valid lease and unfenced store.
		sr3 := abaTransferAndWaitOpen(t, ctx, tc, sid, p1, 3)
		tbl3 := tc.coord.Table()

		// Confirm the exact ABA hazard condition: a lease-only check passes in Term 3!
		require.NoError(t, ms1.replica.CheckPrimaryRead())
		require.False(t, ms1.replica.store.IsFenced())
		termAfter, err := ms1.replica.CheckPrimaryReadTerm()
		require.NoError(t, err)
		require.Equal(t, uint64(3), termAfter)

		// recheckRead MUST reject Term-1 -> Term-3 ABA with latest primary metadata.
		recheckErr := recheckRead(ms1, termBefore, nil)
		abaAssertTermABANotPrimary(t, recheckErr, sid, p1, 1, 3)
		var npe *NotPrimaryError
		require.ErrorAs(t, recheckErr, &npe)
		require.Equal(t, tc.addrs[p1], npe.PrimaryAddr)
		require.Equal(t, sr3.Epoch, npe.Epoch)
		require.Equal(t, tbl3.Version, npe.TableVersion)
	})

	t.Run("same_term_epoch_bump_passes", func(t *testing.T) {
		tblBefore := tc.coord.Table()
		sid := tblBefore.RunShardIDs[0]
		srBefore, ok := tblBefore.Shard(sid)
		require.True(t, ok)
		p1 := srBefore.Primary

		var thirdNode string
		for _, nid := range tc.nodeOrder {
			inReplicas := false
			for _, r := range srBefore.Replicas {
				if r == nid {
					inReplicas = true
					break
				}
			}
			if !inReplicas {
				thirdNode = nid
				break
			}
		}
		require.NotEmpty(t, thirdNode)

		n1 := tc.nodes[p1]
		n1.mu.RLock()
		ms1 := n1.replicas[sid]
		n1.mu.RUnlock()
		require.NotNil(t, ms1)

		termBefore, err := ms1.replica.CheckPrimaryReadTerm()
		require.NoError(t, err)
		require.Equal(t, srBefore.Term, termBefore)
		epochBefore := ms1.replica.primarySnap.Load().epoch

		// Safe RF -> RF+1 membership change bumps Epoch while keeping Term unchanged.
		_, err = tc.coord.Propose(ctx, Command{
			Type:          CmdAddReplica,
			ShardID:       sid,
			ExpectedEpoch: srBefore.Epoch,
			NodeID:        thirdNode,
		})
		require.NoError(t, err)

		kvClusterWaitUntil(t, 10*time.Second, "primary applies same-term epoch bump", func() bool {
			abaAdvanceReports(ctx, tc, 5*time.Millisecond)
			ps := ms1.replica.primarySnap.Load()
			return ps != nil && ps.epoch > epochBefore && ms1.replica.IsOpen()
		})
		require.Equal(t, termBefore, ms1.replica.CurrentTerm())
		require.Greater(t, ms1.replica.primarySnap.Load().epoch, epochBefore)

		// Same-term epoch bump MUST pass recheckRead without false rejection.
		require.NoError(t, recheckRead(ms1, termBefore, nil))
	})

	t.Run("check_primary_read_term_rejects_non_primary_and_expired_lease", func(t *testing.T) {
		tbl := tc.coord.Table()
		sid := tbl.IdemShardIDs[0]
		sr, ok := tbl.Shard(sid)
		require.True(t, ok)
		p1 := sr.Primary
		p2 := abaFollowerOf(t, sr)

		// Follower returns (0, *NotPrimaryError) with mode reason.
		term, err := tc.nodes[p2].Replica(sid).CheckPrimaryReadTerm()
		require.Zero(t, term)
		var npe *NotPrimaryError
		require.ErrorAs(t, err, &npe)
		require.ErrorIs(t, err, ErrNotPrimary)
		require.Contains(t, npe.Reason, "read rejected in mode follower")

		// Revoked lease on primary returns (0, *NotPrimaryError).
		rep1 := tc.nodes[p1].Replica(sid)
		rep1.lease.Revoke()
		term, err = rep1.CheckPrimaryReadTerm()
		require.Zero(t, term)
		require.ErrorAs(t, err, &npe)
		require.ErrorIs(t, err, ErrNotPrimary)
		require.Contains(t, npe.Reason, "monotonic lease expired")

		// Restore valid lease, then verify open=false returns (0, *NotPrimaryError).
		rep1.lease.RecordRenewal(clk.MonoNow(), 5*time.Second)
		rep1.open.Store(false)
		term, err = rep1.CheckPrimaryReadTerm()
		require.Zero(t, term)
		require.ErrorAs(t, err, &npe)
		require.ErrorIs(t, err, ErrNotPrimary)
		require.Contains(t, npe.Reason, "replica not open")
		rep1.open.Store(true)
	})
}

// TestReadTermABA_EndToEndAllReadPaths pauses real in-flight client read RPCs
// mid-execution across a real Term 1 -> Term 2 (with a committed write on N2)
// -> Term 3 (re-election of N1 with a fresh valid lease and unfenced store)
// transition across Run, Idem, and KV shards, proving every read path rejects
// the stale cross-term read with NotPrimaryError and leaks zero stale payload.
func TestReadTermABA_EndToEndAllReadPaths(t *testing.T) {
	t.Run("run_exists_load_steps_load_steps_with_ids_load_execution_state", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_771_100_000, 0))
		tc := newKVTestCluster(t, kvClusterOpts{
			numNodes:        2,
			numRunShards:    1,
			numIdemShards:   0,
			numKVShards:     0,
			rf:              2,
			useMemEngine:    true,
			useMemTransport: true,
			clock:           clk,
			leaseTTL:        2 * time.Second,
			maxDrift:        20 * time.Millisecond,
			reportInterval:  50 * time.Millisecond,
		})

		tbl1 := tc.coord.Table()
		sid := tbl1.RunShardIDs[0]
		sr1, ok := tbl1.Shard(sid)
		require.True(t, ok)
		require.Equal(t, uint64(1), sr1.Term)
		p1 := sr1.Primary
		p2 := abaFollowerOf(t, sr1)
		eng1 := tc.nodes[p1].Engine(sid)
		require.NotNil(t, eng1)

		// 1. Seed a committed run in Term 1.
		runID := abaMakeRunID(uint64(clk.NowMS()), 1)
		abaRunOp(t, ctx, tc, "seed run in term 1", func() error {
			_, err := eng1.CreateRecord(ctx, abaRunCreateReq(runID, `"term1-secret-s1"`))
			return err
		})

		// 2. Partition p1 <-> p2 and stage an uncommitted step write on p1 so
		// all 4 Run read RPCs enter ReadCommitWaiter after capturing termBefore=1.
		tc.mt.Partition(tc.addrs[p1], tc.addrs[p2])
		origWaiter := tc.nodes[p1].Replica(sid).Replicator().WaitCommitted

		const numReads = 4
		var enteredCount atomic.Int32
		var committedCount atomic.Int32
		allEntered := make(chan struct{})
		allCommitted := make(chan struct{})
		resume := make(chan struct{})
		var resumeOnce sync.Once
		unblockReads := func() { resumeOnce.Do(func() { close(resume) }) }
		defer unblockReads()

		eng1.SetReadCommitWaiter(func(wctx context.Context, lsn uint64) error {
			if enteredCount.Add(1) == numReads {
				close(allEntered)
			}
			err := origWaiter(wctx, lsn)
			if err == nil {
				if committedCount.Add(1) == numReads {
					close(allCommitted)
				}
				<-resume
			}
			return err
		})

		stageErrCh := make(chan error, 1)
		go func() {
			_, err := eng1.AppendItem(ctx, record.AppendItemReq{
				ID:     runID,
				ItemID: "s1b",
				Data:   []byte(`"term1-pending-s1b"`),
			})
			stageErrCh <- err
		}()
		kvClusterWaitUntil(t, 5*time.Second, "term 1 step write staged", func() bool {
			_, _, staged, _ := eng1.WALState()
			return staged > eng1.CommittedLSN()
		})

		hdr := ClientHeader{ShardID: sid, Epoch: sr1.Epoch, TableVersion: tbl1.Version}
		type rpcRes struct {
			respID uint8
			body   []byte
			err    error
		}
		launchRead := func(msgID uint8, reqPayload []byte) <-chan rpcRes {
			ch := make(chan rpcRes, 1)
			go func() {
				id, b, err := tc.nodes[p1].HandleRPC(ctx, msgID, reqPayload)
				ch <- rpcRes{respID: id, body: b, err: err}
			}()
			return ch
		}

		existsCh := launchRead(MsgExists, EncodeRunIDReq(RunIDReq{Header: hdr, ID: runID}))
		loadStepsCh := launchRead(MsgLoadSteps, EncodeRunIDReq(RunIDReq{Header: hdr, ID: runID}))
		loadByIDsCh := launchRead(MsgLoadStepsWithIDs, EncodeLoadStepsWithIDsReq(LoadStepsWithIDsReq{
			Header:  hdr,
			ID:      runID,
			ItemIDs: []string{"s1", "s1b"},
		}))
		loadStateCh := launchRead(MsgLoadExecutionState, EncodeLoadSectionsReq(LoadSectionsReq{
			Header: hdr,
			ID:     runID,
			Mask:   record.SectionMeta | record.SectionEvents | record.SectionItems | record.SectionOrder,
		}))

		select {
		case <-allEntered:
		case <-time.After(10 * time.Second):
			t.Fatalf("only %d/%d Run reads entered ReadCommitWaiter", enteredCount.Load(), numReads)
		}

		// 3. Heal p1 <-> p2 so the Term-1 write commits cleanly and all 4 reads
		// finish origWaiter and pause at <-resume inside the store read.
		tc.mt.Heal(tc.addrs[p1], tc.addrs[p2])
		kvClusterWaitUntil(t, 10*time.Second, "term 1 step commits and all 4 reads park", func() bool {
			abaAdvanceReports(ctx, tc, 5*time.Millisecond)
			select {
			case <-allCommitted:
				return true
			default:
				return false
			}
		})
		require.NoError(t, <-stageErrCh)

		// 4. Transfer primary p1 -> p2 (Term 2) and commit a real Term-2 write on p2.
		_ = abaTransferAndWaitOpen(t, ctx, tc, sid, p2, 2)
		eng2 := tc.nodes[p2].Engine(sid)
		abaRunOp(t, ctx, tc, "commit term 2 step on p2", func() error {
			_, err := eng2.AppendItem(ctx, record.AppendItemReq{
				ID:     runID,
				ItemID: "s2",
				Data:   []byte(`"term2-committed-s2"`),
			})
			return err
		})
		kvClusterWaitUntil(t, 10*time.Second, "p1 replicates term 2 write", func() bool {
			abaAdvanceReports(ctx, tc, 5*time.Millisecond)
			return eng1.DurableLSN() >= eng2.CommittedLSN()
		})

		// 5.  Transfer primary p2 -> p1 (Term 3) so p1 has a fresh valid Term-3
		// lease and !IsFenced() while the 4 Term-1 reads are still parked.
		sr3 := abaTransferAndWaitOpen(t, ctx, tc, sid, p1, 3)
		require.NoError(t, tc.nodes[p1].Replica(sid).CheckPrimaryRead())
		require.False(t, eng1.IsFenced())

		// 6. Unblock all 4 paused Term-1 reads and verify Term-ABA rejection +
		// zero stale payload bytes leaked in every wire response.
		unblockReads()

		existsRes := <-existsCh
		require.NoError(t, existsRes.err)
		okExists, wireErr := DecodeBoolResp(existsRes.body)
		abaAssertTermABANotPrimary(t, wireErr, sid, p1, 1, 3)
		require.False(t, okExists, "MsgExists must return false on Term-ABA rejection")

		stepsRes := <-loadStepsCh
		require.NoError(t, stepsRes.err)
		steps, wireErr := DecodeByteMapResp(stepsRes.body)
		abaAssertTermABANotPrimary(t, wireErr, sid, p1, 1, 3)
		require.Nil(t, steps, "MsgLoadSteps must return nil items on Term-ABA rejection")
		require.False(t, bytes.Contains(stepsRes.body, []byte("term1-secret")), "MsgLoadSteps leaked stale payload")
		require.False(t, bytes.Contains(stepsRes.body, []byte("term2-committed")), "MsgLoadSteps leaked cross-term payload")

		byIDsRes := <-loadByIDsCh
		require.NoError(t, byIDsRes.err)
		byIDs, wireErr := DecodeByteMapResp(byIDsRes.body)
		abaAssertTermABANotPrimary(t, wireErr, sid, p1, 1, 3)
		require.Nil(t, byIDs, "MsgLoadStepsWithIDs must return nil items on Term-ABA rejection")
		require.False(t, bytes.Contains(byIDsRes.body, []byte("term1-secret")), "MsgLoadStepsWithIDs leaked stale payload")

		stateRes := <-loadStateCh
		require.NoError(t, stateRes.err)
		sec, wireErr := DecodeLoadSectionsResp(stateRes.body)
		abaAssertTermABANotPrimary(t, wireErr, sid, p1, 1, 3)
		require.Equal(t, record.RecordSections{}, sec, "MsgLoadExecutionState must return empty sections on Term-ABA rejection")
		require.False(t, bytes.Contains(stateRes.body, []byte("term1-secret")), "MsgLoadExecutionState leaked stale payload")
		require.False(t, bytes.Contains(stateRes.body, []byte("term2-committed")), "MsgLoadExecutionState leaked cross-term payload")

		// 7. Fresh Term-3 read succeeds and observes the Term-2 committed write.
		hdr3 := ClientHeader{ShardID: sid, Epoch: sr3.Epoch, TableVersion: tc.coord.Table().Version}
		_, freshBody, err := tc.nodes[p1].HandleRPC(ctx, MsgLoadExecutionState, EncodeLoadSectionsReq(LoadSectionsReq{
			Header: hdr3,
			ID:     runID,
			Mask:   record.SectionItems,
		}))
		require.NoError(t, err)
		freshSec, wireErr := DecodeLoadSectionsResp(freshBody)
		require.NoError(t, wireErr)
		require.Equal(t, []byte(`"term2-committed-s2"`), freshSec.Items["s2"])
	})

	t.Run("idem_lookup", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_771_200_000, 0))
		tc := newKVTestCluster(t, kvClusterOpts{
			numNodes:        2,
			numRunShards:    1,
			numIdemShards:   1,
			numKVShards:     0,
			rf:              2,
			useMemEngine:    true,
			useMemTransport: true,
			clock:           clk,
			leaseTTL:        2 * time.Second,
			maxDrift:        20 * time.Millisecond,
			reportInterval:  50 * time.Millisecond,
		})

		tbl1 := tc.coord.Table()
		sid := tbl1.IdemShardIDs[0]
		sr1, ok := tbl1.Shard(sid)
		require.True(t, ok)
		require.Equal(t, uint64(1), sr1.Term)
		p1 := sr1.Primary
		p2 := abaFollowerOf(t, sr1)
		idem1 := tc.nodes[p1].IdemStore(sid)
		require.NotNil(t, idem1)

		runID1 := abaMakeRunID(uint64(clk.NowMS()), 11)
		tc.mt.Partition(tc.addrs[p1], tc.addrs[p2])
		origWaiter := tc.nodes[p1].Replica(sid).Replicator().WaitCommitted

		entered := make(chan struct{})
		committed := make(chan struct{})
		resume := make(chan struct{})
		var enterOnce, commitOnce, resumeOnce sync.Once
		unblockRead := func() { resumeOnce.Do(func() { close(resume) }) }
		defer unblockRead()

		idem1.SetReadCommitWaiter(func(wctx context.Context, lsn uint64) error {
			enterOnce.Do(func() { close(entered) })
			err := origWaiter(wctx, lsn)
			if err == nil {
				commitOnce.Do(func() { close(committed) })
				<-resume
			}
			return err
		})

		claimErrCh := make(chan error, 1)
		go func() {
			_, _, err := idem1.Claim(ctx, "acct-aba", "idem-key-1", runID1, time.Hour)
			claimErrCh <- err
		}()
		kvClusterWaitUntil(t, 5*time.Second, "term 1 idem claim staged", func() bool {
			_, _, staged, _ := idem1.WALState()
			return staged > idem1.CommittedLSN()
		})

		hdr1 := ClientHeader{ShardID: sid, Epoch: sr1.Epoch, TableVersion: tbl1.Version}
		lookupReq := EncodeIdemLookupReq(IdemLookupReq{
			Header:    hdr1,
			Namespace: "acct-aba",
			Key:       "idem-key-1",
		})
		type rpcRes struct {
			body []byte
			err  error
		}
		lookupCh := make(chan rpcRes, 1)
		go func() {
			_, b, err := tc.nodes[p1].HandleRPC(ctx, MsgIdemLookup, lookupReq)
			lookupCh <- rpcRes{body: b, err: err}
		}()
		select {
		case <-entered:
		case <-time.After(10 * time.Second):
			t.Fatal("MsgIdemLookup did not enter ReadCommitWaiter")
		}

		// Heal so Term-1 claim commits and lookup parks at <-resume.
		tc.mt.Heal(tc.addrs[p1], tc.addrs[p2])
		kvClusterWaitUntil(t, 10*time.Second, "term 1 idem claim commits", func() bool {
			abaAdvanceReports(ctx, tc, 5*time.Millisecond)
			select {
			case <-committed:
				return true
			default:
				return false
			}
		})
		require.NoError(t, <-claimErrCh)

		// Transfer p1 -> p2 (Term 2) and tombstone the key on p2 in Term 2.
		_ = abaTransferAndWaitOpen(t, ctx, tc, sid, p2, 2)
		idem2 := tc.nodes[p2].IdemStore(sid)
		abaRunOp(t, ctx, tc, "tombstone idem key in term 2", func() error {
			return idem2.TombstoneWithRunID(ctx, "acct-aba", "idem-key-1", runID1, clk.NowMS()+int64(time.Hour/time.Millisecond))
		})
		kvClusterWaitUntil(t, 10*time.Second, "p1 replicates term 2 tombstone", func() bool {
			abaAdvanceReports(ctx, tc, 5*time.Millisecond)
			return idem1.DurableLSN() >= idem2.CommittedLSN()
		})

		// Transfer p2 -> p1 (Term 3) so p1 has a fresh valid Term-3 lease.
		sr3 := abaTransferAndWaitOpen(t, ctx, tc, sid, p1, 3)
		require.NoError(t, tc.nodes[p1].Replica(sid).CheckPrimaryRead())
		require.False(t, idem1.IsFenced())

		unblockRead()
		res := <-lookupCh
		require.NoError(t, res.err)
		resp, decErr := DecodeIdemClaimResp(res.body)
		require.NoError(t, decErr)
		abaAssertTermABANotPrimary(t, DecodeWireError(resp.Err), sid, p1, 1, 3)
		require.Equal(t, ulid.ULID{}, resp.RunID, "MsgIdemLookup must return zero RunID on Term-ABA rejection")
		require.Equal(t, IdemClaimNotFound, resp.Status, "MsgIdemLookup must return zero status on Term-ABA rejection")

		// Fresh Term-3 lookup succeeds and observes Term-2 tombstone.
		hdr3 := ClientHeader{ShardID: sid, Epoch: sr3.Epoch, TableVersion: tc.coord.Table().Version}
		_, freshBody, err := tc.nodes[p1].HandleRPC(ctx, MsgIdemLookup, EncodeIdemLookupReq(IdemLookupReq{
			Header:    hdr3,
			Namespace: "acct-aba",
			Key:       "idem-key-1",
		}))
		require.NoError(t, err)
		freshResp, decErr := DecodeIdemClaimResp(freshBody)
		require.NoError(t, decErr)
		require.NoError(t, DecodeWireError(freshResp.Err))
		require.Equal(t, IdemClaimTombstone, freshResp.Status)
		require.Equal(t, runID1, freshResp.RunID)
	})

	t.Run("kv_get_list_peek_list_stat", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_771_300_000, 0))
		tc := newKVTestCluster(t, kvClusterOpts{
			numNodes:                2,
			numRunShards:            1,
			numIdemShards:           0,
			numKVShards:             1,
			rf:                      2,
			useMemEngine:            true,
			useMemTransport:         true,
			clock:                   clk,
			leaseTTL:                2 * time.Second,
			maxDrift:                20 * time.Millisecond,
			reportInterval:          50 * time.Millisecond,
			kvCommitPersistInterval: 25 * time.Millisecond,
		})

		tbl1 := tc.coord.Table()
		sid := tbl1.KVShardIDs[0]
		sr1, ok := tbl1.Shard(sid)
		require.True(t, ok)
		require.Equal(t, uint64(1), sr1.Term)
		p1 := sr1.Primary
		p2 := abaFollowerOf(t, sr1)
		kv1 := tc.nodes[p1].KVShard(sid)
		require.NotNil(t, kv1)

		valKey := findKVKeysForShard(t, tbl1, sid, kvstore.KindValue, "aba_val", 1)[0]
		listKey := findKVKeysForShard(t, tbl1, sid, kvstore.KindList, "aba_list", 1)[0]

		// Partition p1 <-> p2 and stage an uncommitted KV value write and list push
		// so MsgKVGet, MsgKVListPeek, and MsgKVListStat all enter ReadCommitWaiter.
		tc.mt.Partition(tc.addrs[p1], tc.addrs[p2])
		origWaiter := tc.nodes[p1].Replica(sid).Replicator().WaitCommitted

		const numReads = 3
		var enteredCount atomic.Int32
		var committedCount atomic.Int32
		allEntered := make(chan struct{})
		allCommitted := make(chan struct{})
		resume := make(chan struct{})
		var resumeOnce sync.Once
		unblockReads := func() { resumeOnce.Do(func() { close(resume) }) }
		defer unblockReads()

		kv1.SetReadCommitWaiter(func(wctx context.Context, lsn uint64) error {
			if enteredCount.Add(1) == numReads {
				close(allEntered)
			}
			err := origWaiter(wctx, lsn)
			if err == nil {
				if committedCount.Add(1) == numReads {
					close(allCommitted)
				}
				<-resume
			}
			return err
		})

		stageValErr := make(chan error, 1)
		stageListErr := make(chan error, 1)
		go func() {
			stageValErr <- abaWithKVKeyTable(kv1, tbl1, valKey, func(kvTbl *kvengine.Table) error {
				_, err := kvTbl.Set(ctx, kvstore.SetReq{
					Key:   valKey,
					Value: []byte("term1-secret-kv-value"),
					TTL:   time.Hour,
				})
				return err
			})
		}()
		go func() {
			stageListErr <- abaWithKVKeyTable(kv1, tbl1, listKey, func(kvTbl *kvengine.Table) error {
				_, err := kvTbl.Push(ctx, kvstore.PushReq{
					Key:  listKey,
					Item: kvstore.Item{ID: "t1-item", Value: []byte("term1-secret-list-item")},
					TTL:  time.Hour,
				})
				return err
			})
		}()
		kvClusterWaitUntil(t, 5*time.Second, "both term 1 KV writes staged", func() bool {
			return kv1.DurableLSN() >= kv1.CommittedLSN()+2
		})

		hdr1 := ClientHeader{ShardID: sid, Epoch: sr1.Epoch, TableVersion: tbl1.Version}
		getReq, err := EncodeKVGetReq(KVGetReq{Header: hdr1, Key: valKey})
		require.NoError(t, err)
		peekReq, err := EncodeKVListPeekReq(KVListPeekReq{Header: hdr1, Key: listKey, Limit: 10, MaxSeq: kvstore.NoMaxSeq})
		require.NoError(t, err)
		statReq, err := EncodeKVListStatReq(KVListStatReq{Header: hdr1, Key: listKey})
		require.NoError(t, err)

		type rpcRes struct {
			body []byte
			err  error
		}
		launchKV := func(msgID uint8, payload []byte) <-chan rpcRes {
			ch := make(chan rpcRes, 1)
			go func() {
				_, b, err := tc.nodes[p1].HandleRPC(ctx, msgID, payload)
				ch <- rpcRes{body: b, err: err}
			}()
			return ch
		}

		getCh := launchKV(MsgKVGet, getReq)
		peekCh := launchKV(MsgKVListPeek, peekReq)
		statCh := launchKV(MsgKVListStat, statReq)

		select {
		case <-allEntered:
		case <-time.After(10 * time.Second):
			t.Fatalf("only %d/%d KV reads entered ReadCommitWaiter", enteredCount.Load(), numReads)
		}

		// Heal p1 <-> p2 so both Term-1 writes commit cleanly and all 3 reads park.
		tc.mt.Heal(tc.addrs[p1], tc.addrs[p2])
		kvClusterWaitUntil(t, 10*time.Second, "term 1 KV writes commit and all 3 reads park", func() bool {
			abaAdvanceReports(ctx, tc, 5*time.Millisecond)
			select {
			case <-allCommitted:
				return true
			default:
				return false
			}
		})
		require.NoError(t, <-stageValErr)
		require.NoError(t, <-stageListErr)

		// Transfer p1 -> p2 (Term 2) and commit Term-2 KV mutations on p2.
		_ = abaTransferAndWaitOpen(t, ctx, tc, sid, p2, 2)
		kv2 := tc.nodes[p2].KVShard(sid)
		abaRunOp(t, ctx, tc, "commit term 2 KV value overwrite on p2", func() error {
			return abaWithKVKeyTable(kv2, tc.coord.Table(), valKey, func(kvTbl *kvengine.Table) error {
				_, err := kvTbl.Set(ctx, kvstore.SetReq{
					Key:   valKey,
					Value: []byte("term2-committed-kv-value"),
					TTL:   time.Hour,
				})
				return err
			})
		})
		abaRunOp(t, ctx, tc, "commit term 2 KV list push on p2", func() error {
			return abaWithKVKeyTable(kv2, tc.coord.Table(), listKey, func(kvTbl *kvengine.Table) error {
				_, err := kvTbl.Push(ctx, kvstore.PushReq{
					Key:  listKey,
					Item: kvstore.Item{ID: "t2-item", Value: []byte("term2-committed-list-item")},
					TTL:  time.Hour,
				})
				return err
			})
		})
		kvClusterWaitUntil(t, 10*time.Second, "p1 replicates term 2 KV writes", func() bool {
			abaAdvanceReports(ctx, tc, 5*time.Millisecond)
			return kv1.DurableLSN() >= kv2.CommittedLSN()
		})

		// Transfer p2 -> p1 (Term 3) so p1 has a fresh valid Term-3 lease.
		sr3 := abaTransferAndWaitOpen(t, ctx, tc, sid, p1, 3)
		require.NoError(t, tc.nodes[p1].Replica(sid).CheckPrimaryRead())
		require.False(t, kv1.IsFenced())

		unblockReads()

		getRes := <-getCh
		require.NoError(t, getRes.err)
		getResp, decErr := DecodeKVGetResp(getRes.body)
		require.NoError(t, decErr)
		abaAssertTermABANotPrimary(t, DecodeWireError(getResp.Err), sid, p1, 1, 3)
		require.Empty(t, getResp.Value, "MsgKVGet must return empty value on Term-ABA rejection")
		require.Zero(t, getResp.Meta.Version, "MsgKVGet must return zero meta version on Term-ABA rejection")
		require.False(t, bytes.Contains(getRes.body, []byte("term1-secret")), "MsgKVGet leaked stale payload")
		require.False(t, bytes.Contains(getRes.body, []byte("term2-committed")), "MsgKVGet leaked cross-term payload")

		peekRes := <-peekCh
		require.NoError(t, peekRes.err)
		peekResp, decErr := DecodeKVListPeekResp(peekRes.body)
		require.NoError(t, decErr)
		abaAssertTermABANotPrimary(t, DecodeWireError(peekResp.Err), sid, p1, 1, 3)
		require.Empty(t, peekResp.Items, "MsgKVListPeek must return empty items on Term-ABA rejection")
		require.Zero(t, peekResp.Version)
		require.Zero(t, peekResp.LastSeq)
		require.False(t, peekResp.Truncated)
		require.False(t, bytes.Contains(peekRes.body, []byte("term1-secret")), "MsgKVListPeek leaked stale payload")

		statRes := <-statCh
		require.NoError(t, statRes.err)
		statResp, decErr := DecodeKVListStatResp(statRes.body)
		require.NoError(t, decErr)
		abaAssertTermABANotPrimary(t, DecodeWireError(statResp.Err), sid, p1, 1, 3)
		require.Equal(t, kvstore.ListStat{}, statResp.Stat, "MsgKVListStat must return zero stat on Term-ABA rejection")

		// Fresh Term-3 KV reads succeed and observe the Term-2 committed writes.
		hdr3 := ClientHeader{ShardID: sid, Epoch: sr3.Epoch, TableVersion: tc.coord.Table().Version}
		freshGetReq, err := EncodeKVGetReq(KVGetReq{Header: hdr3, Key: valKey})
		require.NoError(t, err)
		_, freshGetBody, err := tc.nodes[p1].HandleRPC(ctx, MsgKVGet, freshGetReq)
		require.NoError(t, err)
		freshGetResp, decErr := DecodeKVGetResp(freshGetBody)
		require.NoError(t, decErr)
		require.NoError(t, DecodeWireError(freshGetResp.Err))
		require.Equal(t, []byte("term2-committed-kv-value"), freshGetResp.Value)

		freshStatReq, err := EncodeKVListStatReq(KVListStatReq{Header: hdr3, Key: listKey})
		require.NoError(t, err)
		_, freshStatBody, err := tc.nodes[p1].HandleRPC(ctx, MsgKVListStat, freshStatReq)
		require.NoError(t, err)
		freshStatResp, decErr := DecodeKVListStatResp(freshStatBody)
		require.NoError(t, decErr)
		require.NoError(t, DecodeWireError(freshStatResp.Err))
		require.Equal(t, uint32(2), freshStatResp.Stat.Count)
	})

	t.Run("kv_range", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_771_350_000, 0))
		tc := newKVTestCluster(t, kvClusterOpts{
			numNodes:                2,
			numRunShards:            1,
			numIdemShards:           0,
			numKVShards:             1,
			rf:                      2,
			useMemEngine:            true,
			useMemTransport:         true,
			clock:                   clk,
			leaseTTL:                2 * time.Second,
			maxDrift:                20 * time.Millisecond,
			reportInterval:          50 * time.Millisecond,
			kvCommitPersistInterval: 25 * time.Millisecond,
		})

		tbl1 := tc.coord.Table()
		sid := tbl1.KVShardIDs[0]
		sr1, ok := tbl1.Shard(sid)
		require.True(t, ok)
		require.Equal(t, uint64(1), sr1.Term)
		p1 := sr1.Primary
		p2 := abaFollowerOf(t, sr1)
		kv1 := tc.nodes[p1].KVShard(sid)
		require.NotNil(t, kv1)

		var tenant [32]byte
		copy(tenant[:], "tenant-aba-range")
		const (
			ns  = "aba_range_ns"
			dir = "vol:aba_range"
		)
		dirKey, err := kvstore.NewDirKey(tenant, kvstore.KindValue, ns, dir, "k:01")
		require.NoError(t, err)
		routed, ok := tbl1.RouteKVKey(dirKey)
		require.True(t, ok)
		require.Equal(t, sid, routed.ShardID)

		// Partition p1 <-> p2 and stage an uncommitted directory write so MsgKVRange
		// enters ReadCommitWaiter after capturing termBefore=1.
		tc.mt.Partition(tc.addrs[p1], tc.addrs[p2])
		origWaiter := tc.nodes[p1].Replica(sid).Replicator().WaitCommitted

		entered := make(chan struct{})
		committed := make(chan struct{})
		resume := make(chan struct{})
		var enterOnce, commitOnce, resumeOnce sync.Once
		unblockRead := func() { resumeOnce.Do(func() { close(resume) }) }
		defer unblockRead()

		kv1.SetReadCommitWaiter(func(wctx context.Context, lsn uint64) error {
			enterOnce.Do(func() { close(entered) })
			err := origWaiter(wctx, lsn)
			if err == nil {
				commitOnce.Do(func() { close(committed) })
				<-resume
			}
			return err
		})

		stageErrCh := make(chan error, 1)
		go func() {
			stageErrCh <- abaWithKVKeyTable(kv1, tbl1, dirKey, func(kvTbl *kvengine.Table) error {
				_, err := kvTbl.Set(ctx, kvstore.SetReq{
					Key:   dirKey,
					Value: []byte("term1-secret-range-value"),
					TTL:   time.Hour,
				})
				return err
			})
		}()
		kvClusterWaitUntil(t, 5*time.Second, "term 1 KV range write staged", func() bool {
			return kv1.DurableLSN() > kv1.CommittedLSN()
		})

		hdr1 := ClientHeader{ShardID: sid, Epoch: sr1.Epoch, TableVersion: tbl1.Version}
		rangeReq1, err := EncodeKVRangeReq(KVRangeReq{
			Header:    hdr1,
			Tenant:    tenant,
			Kind:      kvstore.KindValue,
			Namespace: ns,
			Directory: dir,
			Limit:     10,
		})
		require.NoError(t, err)

		type rpcRes struct {
			body []byte
			err  error
		}
		rangeCh := make(chan rpcRes, 1)
		go func() {
			_, b, err := tc.nodes[p1].HandleRPC(ctx, MsgKVRange, rangeReq1)
			rangeCh <- rpcRes{body: b, err: err}
		}()

		select {
		case <-entered:
		case <-time.After(10 * time.Second):
			t.Fatal("MsgKVRange did not enter ReadCommitWaiter")
		}

		// Heal p1 <-> p2 so the Term-1 write commits and MsgKVRange parks at <-resume.
		tc.mt.Heal(tc.addrs[p1], tc.addrs[p2])
		kvClusterWaitUntil(t, 10*time.Second, "term 1 KV range write commits and read parks", func() bool {
			abaAdvanceReports(ctx, tc, 5*time.Millisecond)
			select {
			case <-committed:
				return true
			default:
				return false
			}
		})
		require.NoError(t, <-stageErrCh)

		// Transfer p1 -> p2 (Term 2) and commit a Term-2 directory overwrite on p2.
		_ = abaTransferAndWaitOpen(t, ctx, tc, sid, p2, 2)
		kv2 := tc.nodes[p2].KVShard(sid)
		abaRunOp(t, ctx, tc, "commit term 2 KV range overwrite on p2", func() error {
			return abaWithKVKeyTable(kv2, tc.coord.Table(), dirKey, func(kvTbl *kvengine.Table) error {
				_, err := kvTbl.Set(ctx, kvstore.SetReq{
					Key:   dirKey,
					Value: []byte("term2-committed-range-value"),
					TTL:   time.Hour,
				})
				return err
			})
		})
		kvClusterWaitUntil(t, 10*time.Second, "p1 replicates term 2 KV range write", func() bool {
			abaAdvanceReports(ctx, tc, 5*time.Millisecond)
			return kv1.DurableLSN() >= kv2.CommittedLSN()
		})

		// Transfer p2 -> p1 (Term 3) so p1 has a fresh valid Term-3 lease and !IsFenced().
		sr3 := abaTransferAndWaitOpen(t, ctx, tc, sid, p1, 3)
		require.NoError(t, tc.nodes[p1].Replica(sid).CheckPrimaryRead())
		require.False(t, kv1.IsFenced())

		unblockRead()

		res := <-rangeCh
		require.NoError(t, res.err)
		rangeResp, decErr := DecodeKVRangeResp(res.body)
		require.NoError(t, decErr)
		abaAssertTermABANotPrimary(t, DecodeWireError(rangeResp.Err), sid, p1, 1, 3)
		require.Empty(t, rangeResp.Entries, "MsgKVRange must return empty entries on Term-ABA rejection")
		require.Empty(t, rangeResp.NextCursor, "MsgKVRange must return empty NextCursor on Term-ABA rejection")
		require.False(t, rangeResp.HasMore, "MsgKVRange must return HasMore=false on Term-ABA rejection")
		require.False(t, bytes.Contains(res.body, []byte("term1-secret")), "MsgKVRange leaked stale payload")
		require.False(t, bytes.Contains(res.body, []byte("term2-committed")), "MsgKVRange leaked cross-term payload")

		// Fresh Term-3 MsgKVRange succeeds and observes the Term-2 committed write.
		hdr3 := ClientHeader{ShardID: sid, Epoch: sr3.Epoch, TableVersion: tc.coord.Table().Version}
		freshRangeReq, err := EncodeKVRangeReq(KVRangeReq{
			Header:    hdr3,
			Tenant:    tenant,
			Kind:      kvstore.KindValue,
			Namespace: ns,
			Directory: dir,
			Limit:     10,
		})
		require.NoError(t, err)
		_, freshRangeBody, err := tc.nodes[p1].HandleRPC(ctx, MsgKVRange, freshRangeReq)
		require.NoError(t, err)
		freshRangeResp, decErr := DecodeKVRangeResp(freshRangeBody)
		require.NoError(t, decErr)
		require.NoError(t, DecodeWireError(freshRangeResp.Err))
		require.Len(t, freshRangeResp.Entries, 1)
		require.Equal(t, "k:01", freshRangeResp.Entries[0].Key.PartName())
		require.Equal(t, []byte("term2-committed-range-value"), freshRangeResp.Entries[0].Value)
	})
}

// TestReadTermABA_UnplannedFailoverPartition verifies the Term-1 -> Term-2 ->
// Term-3 read-ABA fix under an unplanned partition failover driven by lease
// expiry and forced controller election (WaitLeaseBeforeOpen=true), where N1
// is partitioned in Term 1, N2 wins Term 2 and commits a write, N1 heals and
// rejoins InSync, and N1 regains primaryship in Term 3 with a fresh valid lease.
func TestReadTermABA_UnplannedFailoverPartition(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_771_400_000, 0))
	tc := newKVTestCluster(t, kvClusterOpts{
		numNodes:                3,
		numRunShards:            1,
		numIdemShards:           0,
		numKVShards:             1,
		rf:                      3,
		useMemEngine:            true,
		useMemTransport:         true,
		clock:                   clk,
		leaseTTL:                1 * time.Second,
		maxDrift:                20 * time.Millisecond,
		reportInterval:          50 * time.Millisecond,
		kvCommitPersistInterval: 25 * time.Millisecond,
	})

	tbl1 := tc.coord.Table()
	kvSID := tbl1.KVShardIDs[0]
	sr1, ok := tbl1.Shard(kvSID)
	require.True(t, ok)
	require.Equal(t, uint64(1), sr1.Term)
	p1 := sr1.Primary
	var followers []string
	for _, nid := range sr1.InSync {
		if nid != p1 {
			followers = append(followers, nid)
		}
	}
	require.Len(t, followers, 2)
	p2 := followers[0]
	p3 := followers[1]

	kv1 := tc.nodes[p1].KVShard(kvSID)
	valKey := findKVKeysForShard(t, tbl1, kvSID, kvstore.KindValue, "part_aba", 1)[0]

	// Pause a Term-1 MsgKVGet inside ReadCommitWaiter after Term-1 commit.
	tc.mt.Partition(tc.addrs[p1], tc.addrs[p2])
	tc.mt.Partition(tc.addrs[p1], tc.addrs[p3])
	origWaiter := tc.nodes[p1].Replica(kvSID).Replicator().WaitCommitted

	entered := make(chan struct{})
	committed := make(chan struct{})
	resume := make(chan struct{})
	var enterOnce, commitOnce, resumeOnce sync.Once
	unblockRead := func() { resumeOnce.Do(func() { close(resume) }) }
	defer unblockRead()

	kv1.SetReadCommitWaiter(func(wctx context.Context, lsn uint64) error {
		enterOnce.Do(func() { close(entered) })
		err := origWaiter(wctx, lsn)
		if err == nil {
			commitOnce.Do(func() { close(committed) })
			<-resume
		}
		return err
	})

	stageErrCh := make(chan error, 1)
	go func() {
		stageErrCh <- abaWithKVKeyTable(kv1, tbl1, valKey, func(kvTbl *kvengine.Table) error {
			_, err := kvTbl.Set(ctx, kvstore.SetReq{
				Key:   valKey,
				Value: []byte("term1-partition-secret"),
				TTL:   time.Hour,
			})
			return err
		})
	}()
	kvClusterWaitUntil(t, 5*time.Second, "term 1 write staged before partition failover", func() bool {
		return kv1.DurableLSN() > kv1.CommittedLSN()
	})

	getReq1, err := EncodeKVGetReq(KVGetReq{
		Header: ClientHeader{ShardID: kvSID, Epoch: sr1.Epoch, TableVersion: tbl1.Version},
		Key:    valKey,
	})
	require.NoError(t, err)
	type rpcRes struct {
		body []byte
		err  error
	}
	getCh := make(chan rpcRes, 1)
	go func() {
		_, b, err := tc.nodes[p1].HandleRPC(ctx, MsgKVGet, getReq1)
		getCh <- rpcRes{body: b, err: err}
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("MsgKVGet did not enter ReadCommitWaiter")
	}

	// Heal temporarily so Term-1 write commits and read parks at <-resume.
	tc.mt.Heal(tc.addrs[p1], tc.addrs[p2])
	tc.mt.Heal(tc.addrs[p1], tc.addrs[p3])
	kvClusterWaitUntil(t, 10*time.Second, "term 1 write commits on all 3 nodes", func() bool {
		abaAdvanceReports(ctx, tc, 5*time.Millisecond)
		select {
		case <-committed:
			return tc.nodes[p2].KVShard(kvSID).DurableLSN() >= kv1.CommittedLSN() &&
				tc.nodes[p3].KVShard(kvSID).DurableLSN() >= kv1.CommittedLSN()
		default:
			return false
		}
	})
	require.NoError(t, <-stageErrCh)

	// Now partition p1, expire its Term-1 lease, and force-elect p2 in Term 2
	// with InSync={p2, p3} and WaitLeaseBeforeOpen=true.
	tc.mt.Partition(tc.addrs[p1], tc.addrs[p2])
	tc.mt.Partition(tc.addrs[p1], tc.addrs[p3])
	// Revoke p1's lease and advance clock past LeaseTTL+MaxDrift while only p2 & p3 report.
	tc.nodes[p1].Replica(kvSID).lease.Revoke()
	srCur, _ := tc.coord.Table().Shard(kvSID)
	_, err = tc.coord.Propose(ctx, Command{
		Type:            CmdElectPrimary,
		ShardID:         kvSID,
		ExpectedEpoch:   srCur.Epoch,
		ExpectedTerm:    srCur.Term,
		NodeID:          p2,
		CandidateBootID: tc.coord.Table().Nodes[p2].BootID,
		CandidateTerm:   srCur.Term,
		NewInSync:       []string{p2, p3},
		Force:           true,
	})
	require.NoError(t, err)

	kvClusterWaitUntil(t, 15*time.Second, "p2 opens in Term 2 after WaitLeaseBeforeOpen", func() bool {
		clk.Advance(25 * time.Millisecond)
		_, _ = tc.nodes[p2].SendReport(ctx)
		_, _ = tc.nodes[p3].SendReport(ctx)
		sr, ok := tc.coord.Table().Shard(kvSID)
		if !ok || sr.Primary != p2 || sr.Term != 2 || sr.MinCommittedTerm != 2 {
			return false
		}
		rep2 := tc.nodes[p2].Replica(kvSID)
		return rep2 != nil && rep2.IsOpen() && rep2.CurrentTerm() == 2
	})

	// Commit a real Term-2 write on p2 across {p2, p3}.
	kv2 := tc.nodes[p2].KVShard(kvSID)
	writeDone := make(chan error, 1)
	go func() {
		writeDone <- abaWithKVKeyTable(kv2, tc.coord.Table(), valKey, func(kvTbl *kvengine.Table) error {
			_, err := kvTbl.Set(ctx, kvstore.SetReq{
				Key:   valKey,
				Value: []byte("term2-failover-committed"),
				TTL:   time.Hour,
			})
			return err
		})
	}()
	var w2Err error
	kvClusterWaitUntil(t, 10*time.Second, "term 2 write commits on p2", func() bool {
		clk.Advance(10 * time.Millisecond)
		_, _ = tc.nodes[p2].SendReport(ctx)
		_, _ = tc.nodes[p3].SendReport(ctx)
		select {
		case w2Err = <-writeDone:
			return true
		default:
			return false
		}
	})
	require.NoError(t, w2Err)

	// Heal p1, let p1 depose to Term 2 follower, catch up & rejoin InSync in Term 2.
	tc.mt.Heal(tc.addrs[p1], tc.addrs[p2])
	tc.mt.Heal(tc.addrs[p1], tc.addrs[p3])
	kvClusterWaitUntil(t, 15*time.Second, "p1 rejoins InSync in Term 2", func() bool {
		abaAdvanceReports(ctx, tc, 20*time.Millisecond)
		sr, ok := tc.coord.Table().Shard(kvSID)
		if !ok || sr.Term != 2 {
			return false
		}
		for _, id := range sr.InSync {
			if id == p1 {
				return kv1.DurableLSN() >= kv2.CommittedLSN()
			}
		}
		return false
	})

	// Regain primaryship on p1 in Term 3 with a fresh valid lease and !IsFenced().
	_ = abaTransferAndWaitOpen(t, ctx, tc, kvSID, p1, 3)
	require.NoError(t, tc.nodes[p1].Replica(kvSID).CheckPrimaryRead())
	require.False(t, kv1.IsFenced())

	// Resume the paused Term-1 read: must fail with NotPrimaryError and zero payload.
	unblockRead()
	res := <-getCh
	require.NoError(t, res.err)
	resp, decErr := DecodeKVGetResp(res.body)
	require.NoError(t, decErr)
	abaAssertTermABANotPrimary(t, DecodeWireError(resp.Err), kvSID, p1, 1, 3)
	require.Empty(t, resp.Value)
	require.Zero(t, resp.Meta.Version)
	require.False(t, bytes.Contains(res.body, []byte("term1-partition-secret")))
	require.False(t, bytes.Contains(res.body, []byte("term2-failover-committed")))
}
