package cluster

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

type followerBudgetFixture struct {
	name         string
	shardID      uint32
	clk          *sim.SimClock
	store        shardStore
	wal          *wal.WAL
	follower     *Follower
	overlayErr   error
	makeRec      func(term, lsn, prevHash uint64, tag string) wal.Record
	durableLSN   func() uint64
	committedLSN func() uint64
	appliedLSN   func() uint64
	flushPending func() error
}

func openFollowerBudgetFixture(t *testing.T, kind string, overlayBytes int64) followerBudgetFixture {
	t.Helper()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))

	switch kind {
	case "kv":
		const sid uint32 = 131
		sh, coord := openBackpressureKVShard(t, sid, clk, overlayBytes, true, true, nil)
		sh.UnfenceFollower(1)
		f := NewFollower(sid, sh, clk)
		f.SetWAL(coord.WAL())
		return followerBudgetFixture{
			name:       "kv",
			shardID:    sid,
			clk:        clk,
			store:      sh,
			wal:        coord.WAL(),
			follower:   f,
			overlayErr: kvstore.ErrOverlayFull,
			makeRec: func(term, lsn, prevHash uint64, tag string) wal.Record {
				k := makeKVTestKey("budget", fmt.Sprintf("%s-%d-%d", tag, term, lsn))
				val := makeDeterministicVal(64<<10, byte(lsn+term))
				payload := makeKVGroupEnvelopePayload(t, sid, partition.PartitionSeq(lsn), kvengine.Mutation{
					Op:    kvengine.OpPut,
					Key:   k,
					Meta:  kvstore.Meta{Version: lsn},
					Value: val,
				})
				return wal.Record{
					Type:       wal.RecPartitionBatch,
					ShardID:    sid,
					Term:       term,
					LSN:        lsn,
					PrefixHash: wal.NextPrefixHash(prevHash, term, lsn, wal.RecPartitionBatch, payload),
					Payload:    payload,
				}
			},
			durableLSN:   sh.DurableLSN,
			committedLSN: sh.CommittedLSN,
			appliedLSN:   sh.AppliedLSN,
			flushPending: sh.FlushPendingReplicated,
		}

	case "queue":
		const sid uint32 = 132
		sh, w, _ := openTestQueueShard(t, clk, sid, 9401, false, func(c *QueueShardConfig) {
			c.CommitTracking = true
			c.OverlayBytes = overlayBytes
		})
		sh.UnfenceFollower(1)
		f := NewFollower(sid, sh, clk)
		f.SetWAL(w)
		return followerBudgetFixture{
			name:       "queue",
			shardID:    sid,
			clk:        clk,
			store:      sh,
			wal:        w,
			follower:   f,
			overlayErr: stqueue.ErrOverlayFull,
			makeRec: func(term, lsn, prevHash uint64, tag string) wal.Record {
				body := make([]byte, 512)
				if len(tag) > 0 {
					body[0] = tag[0]
				}
				return queueTestEnqueueRecord(
					sid, term, lsn, prevHash,
					queueTestPtr(4, 40, 400),
					fmt.Sprintf("%s-%d-%d", tag, term, lsn),
					queueTestGroupID(4),
					clk.NowMS()+int64(lsn),
					clk.NowMS(),
					body,
				)
			},
			durableLSN:   sh.DurableLSN,
			committedLSN: sh.CommittedLSN,
			appliedLSN:   sh.AppliedLSN,
			flushPending: sh.FlushPendingReplicated,
		}

	default:
		t.Fatalf("unknown fixture kind %q", kind)
		return followerBudgetFixture{}
	}
}

func tightOverlayBytesForKind(kind string) int64 {
	if kind == "kv" {
		return 256 << 10
	}
	return 4 << 10
}

func fillUncommittedOverlay(t *testing.T, fx followerBudgetFixture) (tip uint64, localHash uint64, recs []wal.Record) {
	t.Helper()
	for i := uint64(1); i < 64; i++ {
		r := fx.makeRec(1, i, localHash, "base")
		ack := fx.follower.HandleBatch(ReplBatchMsg{
			ShardID:        fx.shardID,
			Epoch:          1,
			Term:           1,
			PrevLSN:        tip,
			PrevPrefixHash: localHash,
			Records:        []wal.Record{r},
		})
		if !ack.OK {
			require.Contains(t, ack.ErrMsg, fx.overlayErr.Error())
			break
		}
		localHash = r.PrefixHash
		tip = i
		recs = append(recs, r)
	}
	require.Greater(t, tip, uint64(1), "expected at least 2 records admitted before overlay filled")
	require.Less(t, tip, uint64(63), "expected overlay to fill before 63 records")
	require.Zero(t, fx.committedLSN())
	require.Zero(t, fx.appliedLSN())
	return tip, localHash, recs
}

// TestFollowerBudgetRejectionVerification verifies across both KV and Queue
// that an overlay-full rejection advances CommittedLSN only up to the prefix
// verified for batch.Term and never commits unverified or diverged records.
func TestFollowerBudgetRejectionVerification(t *testing.T) {
	for _, kind := range []string{"kv", "queue"} {
		t.Run(kind, func(t *testing.T) {
			modes := []string{
				"new_term_unverified",
				"matching_prefix",
				"after_sync_from_store",
				"no_anchor",
				"partial_prefix",
			}
			for _, mode := range modes {
				t.Run(mode, func(t *testing.T) {
					fx := openFollowerBudgetFixture(t, kind, tightOverlayBytesForKind(kind))
					tip, localHash, localRecs := fillUncommittedOverlay(t, fx)

					// Build a diverged term-2 leader log sharing only LSN 1.
					common := localRecs[0]
					leaderHash := common.PrefixHash
					for i := uint64(2); i <= tip; i++ {
						leaderHash = fx.makeRec(2, i, leaderHash, "diverged").PrefixHash
					}
					require.NotEqual(t, leaderHash, localHash)

					term, prevLSN := uint64(2), tip
					var anchor, wantCommit uint64
					switch mode {
					case "new_term_unverified":
						// Higher term with PrevPrefixHash == 0 must not advance commit.
					case "matching_prefix":
						anchor, leaderHash, wantCommit = localHash, localHash, tip
					case "after_sync_from_store":
						fx.follower.SyncFromStore()
						term, leaderHash = 1, localHash
					case "no_anchor":
						prevLSN = 0
					case "partial_prefix":
						hb := fx.follower.HandleBatch(ReplBatchMsg{
							ShardID:        fx.shardID,
							Epoch:          2,
							Term:           2,
							PrevLSN:        1,
							PrevPrefixHash: common.PrefixHash,
						})
						require.True(t, hb.OK, hb.ErrMsg)
						require.Equal(t, uint64(2), fx.follower.verifiedTerm)
						require.Equal(t, uint64(1), fx.follower.verifiedLSN)
						wantCommit = 1
					}

					nextRec := fx.makeRec(term, tip+1, leaderHash, "next")
					ack := fx.follower.HandleBatch(ReplBatchMsg{
						ShardID:            fx.shardID,
						Epoch:              term,
						Term:               term,
						PrevLSN:            prevLSN,
						PrevPrefixHash:     anchor,
						LeaderCommittedLSN: tip,
						Records:            []wal.Record{nextRec},
					})
					require.False(t, ack.OK)
					require.False(t, ack.NeedCatchup)
					require.Contains(t, ack.ErrMsg, fx.overlayErr.Error())
					require.Equal(t, tip, ack.DurableLSN)
					require.Equal(t, tip, fx.durableLSN())
					require.Equal(t, wantCommit, fx.committedLSN())
					require.LessOrEqual(t, fx.appliedLSN(), wantCommit)

					if mode == "matching_prefix" {
						// Verified commit must let the overlay drain and admit the retried batch.
						require.NoError(t, fx.flushPending())
						require.Equal(t, tip, fx.appliedLSN())
						retryAck := fx.follower.HandleBatch(ReplBatchMsg{
							ShardID:            fx.shardID,
							Epoch:              term,
							Term:               term,
							PrevLSN:            tip,
							PrevPrefixHash:     localHash,
							LeaderCommittedLSN: tip,
							Records:            []wal.Record{nextRec},
						})
						require.True(t, retryAck.OK, "retry after drain failed: %s", retryAck.ErrMsg)
						require.Equal(t, tip+1, retryAck.DurableLSN)
					}
				})
			}
		})
	}
}

// TestFollowerMissingPrefixHashRejected verifies across both KV and Queue that
// replicated data records (LSN > 0) with PrefixHash == 0 are rejected before
// overlap verification, WAL mutation, or budget commit advance.
func TestFollowerMissingPrefixHashRejected(t *testing.T) {
	for _, kind := range []string{"kv", "queue"} {
		t.Run(kind, func(t *testing.T) {
			t.Run("overlap_different_payload_missing_hash", func(t *testing.T) {
				fx := openFollowerBudgetFixture(t, kind, 16<<20)
				r1 := fx.makeRec(1, 1, 0, "base")
				r2 := fx.makeRec(1, 2, r1.PrefixHash, "base")
				ack := fx.follower.HandleBatch(ReplBatchMsg{
					ShardID: fx.shardID,
					Epoch:   1,
					Term:    1,
					Records: []wal.Record{r1, r2},
				})
				require.True(t, ack.OK, ack.ErrMsg)
				require.Zero(t, fx.committedLSN())

				// Overlapping record at LSN 2 with a different payload and PrefixHash == 0
				// must be rejected before overlap verification and must not verify or commit.
				diverged := fx.makeRec(1, 2, r1.PrefixHash, "different-payload")
				diverged.PrefixHash = 0
				rej := fx.follower.HandleBatch(ReplBatchMsg{
					ShardID:            fx.shardID,
					Epoch:              2,
					Term:               2,
					LeaderCommittedLSN: 2,
					Records:            []wal.Record{diverged},
				})
				require.False(t, rej.OK)
				require.False(t, rej.NeedTruncate)
				require.False(t, rej.NeedCatchup)
				require.Contains(t, rej.ErrMsg, "missing prefix hash")
				require.Equal(t, uint64(2), fx.durableLSN())
				require.Zero(t, fx.committedLSN())
				require.Zero(t, fx.appliedLSN())
				require.Zero(t, fx.follower.atomicLeaderCommitted.Load(), "early guard must reject before updating LeaderCommittedLSN")
				require.Equal(t, uint64(1), fx.follower.verifiedTerm)
				require.Equal(t, uint64(2), fx.follower.verifiedLSN)
				require.Equal(t, []uint64{1, 2}, collectShardWALLSNs(t, fx.wal, fx.shardID))
			})

			t.Run("new_record_missing_hash_over_unverified_prefix", func(t *testing.T) {
				fx := openFollowerBudgetFixture(t, kind, 16<<20)
				r1 := fx.makeRec(1, 1, 0, "base")
				r2 := fx.makeRec(1, 2, r1.PrefixHash, "base")
				ack := fx.follower.HandleBatch(ReplBatchMsg{
					ShardID: fx.shardID,
					Epoch:   1,
					Term:    1,
					Records: []wal.Record{r1, r2},
				})
				require.True(t, ack.OK, ack.ErrMsg)
				require.Zero(t, fx.committedLSN())

				// New record at LSN 3 with PrefixHash == 0 in term 2 over an unverified
				// prefix must be rejected before WAL append (cannot let WAL fill in
				// PrefixHash from local prevSt.PrefixHash and commit LSN 1..2).
				r3 := fx.makeRec(2, 3, r2.PrefixHash, "new-term")
				r3.PrefixHash = 0
				rej := fx.follower.HandleBatch(ReplBatchMsg{
					ShardID:            fx.shardID,
					Epoch:              2,
					Term:               2,
					PrevLSN:            2,
					PrevPrefixHash:     0,
					LeaderCommittedLSN: 2,
					Records:            []wal.Record{r3},
				})
				require.False(t, rej.OK)
				require.False(t, rej.NeedTruncate)
				require.False(t, rej.NeedCatchup)
				require.Contains(t, rej.ErrMsg, "missing prefix hash")
				require.Equal(t, uint64(2), fx.durableLSN(), "WAL must not append record with missing PrefixHash")
				require.Zero(t, fx.committedLSN())
				require.Zero(t, fx.appliedLSN())
				require.Zero(t, fx.follower.atomicLeaderCommitted.Load(), "early guard must reject before updating LeaderCommittedLSN")
				require.Equal(t, uint64(1), fx.follower.verifiedTerm)
				require.Equal(t, uint64(2), fx.follower.verifiedLSN)
				require.Equal(t, []uint64{1, 2}, collectShardWALLSNs(t, fx.wal, fx.shardID))
			})

			t.Run("missing_hash_rejected_before_overlap_verification", func(t *testing.T) {
				fx := openFollowerBudgetFixture(t, kind, 16<<20)
				r1 := fx.makeRec(1, 1, 0, "base")
				r2 := fx.makeRec(1, 2, r1.PrefixHash, "base")
				ack := fx.follower.HandleBatch(ReplBatchMsg{
					ShardID: fx.shardID,
					Epoch:   1,
					Term:    1,
					Records: []wal.Record{r1, r2},
				})
				require.True(t, ack.OK, ack.ErrMsg)
				require.Zero(t, fx.committedLSN())

				// First record overlaps LSN 2 with a mismatched term (which would fail
				// overlap verification with NeedTruncate/term mismatch if overlap
				// verification ran). Second record has PrefixHash == 0. The early guard
				// must reject with "missing prefix hash" before overlap verification runs.
				badOverlap := fx.makeRec(99, 2, r1.PrefixHash, "wrong-term")
				missingHash := fx.makeRec(2, 3, badOverlap.PrefixHash, "missing-hash")
				missingHash.PrefixHash = 0
				rej := fx.follower.HandleBatch(ReplBatchMsg{
					ShardID:            fx.shardID,
					Epoch:              2,
					Term:               2,
					LeaderCommittedLSN: 2,
					Records:            []wal.Record{badOverlap, missingHash},
				})
				require.False(t, rej.OK)
				require.False(t, rej.NeedTruncate, "overlap verification must not run before early missing-hash guard")
				require.False(t, rej.NeedCatchup)
				require.Contains(t, rej.ErrMsg, "missing prefix hash")
				require.Zero(t, fx.follower.atomicLeaderCommitted.Load())
				require.Equal(t, uint64(2), fx.durableLSN())
				require.Equal(t, []uint64{1, 2}, collectShardWALLSNs(t, fx.wal, fx.shardID))
			})

			t.Run("missing_hash_overlap_followed_by_budget_rejection", func(t *testing.T) {
				fx := openFollowerBudgetFixture(t, kind, tightOverlayBytesForKind(kind))
				tip, localHash, localRecs := fillUncommittedOverlay(t, fx)

				// Batch overlaps at tip with PrefixHash == 0 (which previously bypassed
				// verifyOverlapRecordsLocked and called markVerifiedLocked) followed by a
				// new record at tip+1 that hits ErrOverlayFull. Must reject before overlap
				// verification and never advance CommittedLSN.
				overlap := localRecs[len(localRecs)-1]
				overlap.PrefixHash = 0
				nextRec := fx.makeRec(2, tip+1, localHash, "overflow")
				rej := fx.follower.HandleBatch(ReplBatchMsg{
					ShardID:            fx.shardID,
					Epoch:              2,
					Term:               2,
					LeaderCommittedLSN: tip,
					Records:            []wal.Record{overlap, nextRec},
				})
				require.False(t, rej.OK)
				require.False(t, rej.NeedTruncate)
				require.False(t, rej.NeedCatchup)
				require.Contains(t, rej.ErrMsg, "missing prefix hash")
				require.Equal(t, tip, fx.durableLSN())
				require.Zero(t, fx.committedLSN())
				require.Zero(t, fx.appliedLSN())
				require.Zero(t, fx.follower.atomicLeaderCommitted.Load())
				require.NotEqual(t, uint64(2), fx.follower.verifiedTerm)
			})
		})
	}
}

type overlayCommitErrStore struct {
	term      uint64
	durable   uint64
	applied   uint64
	committed uint64
	hash      uint64
	batchErr  error
	commitErr error
}

func (s *overlayCommitErrStore) ApplyReplicated(recs []wal.Record) error {
	return s.ApplyReplicatedWithCommit(recs, ^uint64(0))
}

func (s *overlayCommitErrStore) ApplyReplicatedWithCommit(recs []wal.Record, leaderCommittedLSN uint64) error {
	if len(recs) == 0 {
		if s.commitErr != nil {
			return s.commitErr
		}
		if leaderCommittedLSN > s.committed {
			s.committed = min(leaderCommittedLSN, s.durable)
		}
		return nil
	}
	if s.batchErr != nil {
		return s.batchErr
	}
	for _, r := range recs {
		s.term = r.Term
		s.durable = r.LSN
		s.hash = r.PrefixHash
	}
	return nil
}

func (s *overlayCommitErrStore) FlushPendingReplicated() error                { return nil }
func (s *overlayCommitErrStore) TruncateUnappliedSuffix(_, _, _ uint64) error { return nil }
func (s *overlayCommitErrStore) WALState() (uint64, uint64, uint64, uint64) {
	return s.term, s.durable, s.durable, s.hash
}
func (s *overlayCommitErrStore) AppliedLSN() uint64       { return s.applied }
func (s *overlayCommitErrStore) CommittedLSN() uint64     { return s.committed }
func (s *overlayCommitErrStore) SetCommittedLSN(l uint64) { s.committed = l }

// TestFollowerOverlayFullCommitAdvanceSurfacesErrors verifies that fatal and
// closed errors returned by ApplyReplicatedWithCommit(nil, verifiedCommit) on
// an overlay-full rejection are surfaced rather than discarded, while transient
// errors do not mask ErrOverlayFull.
func TestFollowerOverlayFullCommitAdvanceSurfacesErrors(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	h1 := wal.NextPrefixHash(0, 1, 1, wal.RecQueueOp, []byte("r1"))
	h2 := wal.NextPrefixHash(h1, 1, 2, wal.RecQueueOp, []byte("r2"))
	rec2 := wal.Record{Type: wal.RecQueueOp, ShardID: 7, Term: 1, LSN: 2, PrefixHash: h2, Payload: []byte("r2")}

	t.Run("closed_error_surfaced_without_divergence", func(t *testing.T) {
		st := &overlayCommitErrStore{
			term: 1, durable: 1, hash: h1,
			batchErr:  stqueue.ErrOverlayFull,
			commitErr: stqueue.ErrClosed,
		}
		f := NewFollower(7, st, clk)
		ack := f.HandleBatch(ReplBatchMsg{
			ShardID: 7, Epoch: 1, Term: 1,
			PrevLSN: 1, PrevPrefixHash: h1, LeaderCommittedLSN: 1,
			Records: []wal.Record{rec2},
		})
		require.False(t, ack.OK)
		require.False(t, ack.NeedCatchup)
		require.False(t, f.ApplyDiverged())
		require.Contains(t, ack.ErrMsg, stqueue.ErrClosed.Error())
	})

	t.Run("fatal_error_latches_apply_diverged", func(t *testing.T) {
		fatalErr := errors.New("corrupt disk metadata")
		st := &overlayCommitErrStore{
			term: 1, durable: 1, hash: h1,
			batchErr:  stqueue.ErrOverlayFull,
			commitErr: fatalErr,
		}
		f := NewFollower(7, st, clk)
		ack := f.HandleBatch(ReplBatchMsg{
			ShardID: 7, Epoch: 1, Term: 1,
			PrevLSN: 1, PrevPrefixHash: h1, LeaderCommittedLSN: 1,
			Records: []wal.Record{rec2},
		})
		require.False(t, ack.OK)
		require.True(t, ack.NeedCatchup)
		require.True(t, f.ApplyDiverged())
		require.Contains(t, ack.ErrMsg, fatalErr.Error())
	})

	t.Run("transient_arena_full_preserves_overlay_full", func(t *testing.T) {
		st := &overlayCommitErrStore{
			term: 1, durable: 1, hash: h1,
			batchErr:  stqueue.ErrOverlayFull,
			commitErr: stqueue.ErrArenaFull,
		}
		f := NewFollower(7, st, clk)
		ack := f.HandleBatch(ReplBatchMsg{
			ShardID: 7, Epoch: 1, Term: 1,
			PrevLSN: 1, PrevPrefixHash: h1, LeaderCommittedLSN: 1,
			Records: []wal.Record{rec2},
		})
		require.False(t, ack.OK)
		require.False(t, ack.NeedCatchup)
		require.False(t, f.ApplyDiverged())
		require.Contains(t, ack.ErrMsg, stqueue.ErrOverlayFull.Error())
	})
}

func TestIsOverloadAckRequiresTypedReason(t *testing.T) {
	require.True(t, isOverloadAck(ReplAckMsg{OK: false, OverloadReason: shard.OverloadOverlayBudget}))
	require.True(t, isOverloadAck(ReplAckMsg{OK: false, OverloadReason: shard.OverloadArenaMemory}))
	require.False(t, isOverloadAck(ReplAckMsg{OK: false, ErrMsg: kvstore.ErrOverlayFull.Error()}))
	require.False(t, isOverloadAck(ReplAckMsg{OK: false, ErrMsg: stqueue.ErrOverlayFull.Error()}))
	require.False(t, isOverloadAck(ReplAckMsg{OK: true, OverloadReason: shard.OverloadOverlayBudget}))
	require.False(t, isOverloadAck(ReplAckMsg{OK: false, NeedCatchup: true, OverloadReason: shard.OverloadOverlayBudget}))
	require.False(t, isOverloadAck(ReplAckMsg{OK: false, NeedTruncate: true, OverloadReason: shard.OverloadOverlayBudget}))
	require.False(t, isOverloadAck(ReplAckMsg{OK: false, ErrMsg: "some other error"}))
}

func TestCatchupApplyBatchWithDrainHandlesQueueOverlayFull(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	const sid uint32 = 133

	sh, _, _ := openTestQueueShard(t, clk, sid, 9402, false, func(c *QueueShardConfig) {
		c.CommitTracking = true
		c.OverlayBytes = 4 << 10
	})
	sh.UnfenceFollower(1)

	var recs []wal.Record
	var prevHash uint64
	for i := uint64(1); i <= 12; i++ {
		r := queueTestEnqueueRecord(
			sid, 1, i, prevHash,
			queueTestPtr(5, 50, 500),
			fmt.Sprintf("catchup-item-%d", i),
			queueTestGroupID(5),
			clk.NowMS()+int64(i),
			clk.NowMS(),
			make([]byte, 512),
		)
		prevHash = r.PrefixHash
		recs = append(recs, r)
	}

	rep := &Replica{
		cfg:   ReplicaConfig{ShardID: sid, Clock: clk},
		store: sh,
	}
	require.NoError(t, rep.applyCatchupBatchWithDrain(ctx, recs, 12, nil))
	require.Equal(t, uint64(12), sh.DurableLSN())
	require.NoError(t, sh.FlushPendingReplicated())
	require.Equal(t, uint64(12), sh.AppliedLSN())
}

func TestFollowerPreservesHeartbeatAndZeroLSNReset(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	f := NewFollower(9, nil, clk)

	// Empty heartbeat must remain valid with zero PrefixHash.
	hb := f.HandleBatch(ReplBatchMsg{
		ShardID: 9, Epoch: 1, Term: 1,
	})
	require.True(t, hb.OK, hb.ErrMsg)

	// RecShardReset at LSN == 0 with PrefixHash == 0 must not be rejected by the
	// replicated data-record missing-hash guard.
	reset := f.HandleBatch(ReplBatchMsg{
		ShardID: 9, Epoch: 1, Term: 1,
		Records: []wal.Record{{
			Type:       wal.RecShardReset,
			ShardID:    9,
			Term:       1,
			LSN:        0,
			PrefixHash: 0,
		}},
	})
	require.NotContains(t, reset.ErrMsg, "missing prefix hash")
}

func collectShardWALLSNs(t *testing.T, w *wal.WAL, shardID uint32) []uint64 {
	t.Helper()
	var lsns []uint64
	require.NoError(t, w.ReplayShard(shardID, 1, func(r wal.Record) error {
		lsns = append(lsns, r.LSN)
		return nil
	}))
	return lsns
}

// TestFollowerTruncateAnchorMissingHashRejected reproduces the
// TruncateToLSN > 0 && TruncateToHash == 0 verification bypass across both KV
// and Queue and verifies rejection before any truncation, verification, or
// commit advance.
func TestFollowerTruncateAnchorMissingHashRejected(t *testing.T) {
	for _, kind := range []string{"kv", "queue"} {
		t.Run(kind, func(t *testing.T) {
			t.Run("at_tip_after_sync_no_verify_no_commit", func(t *testing.T) {
				fx := openFollowerBudgetFixture(t, kind, tightOverlayBytesForKind(kind))
				tip, _, _ := fillUncommittedOverlay(t, fx)
				beforeLSNs := collectShardWALLSNs(t, fx.wal, fx.shardID)

				// Clear verifiedTerm/verifiedLSN as happens after restart/SyncFromStore.
				fx.follower.SyncFromStore()
				require.Zero(t, fx.follower.verifiedLSN)
				require.Zero(t, fx.committedLSN())

				ack := fx.follower.HandleBatch(ReplBatchMsg{
					ShardID:            fx.shardID,
					Epoch:              2,
					Term:               2,
					TruncateToLSN:      tip,
					TruncateToTerm:     1,
					TruncateToHash:     0,
					LeaderCommittedLSN: tip,
				})
				require.False(t, ack.OK)
				require.False(t, ack.NeedCatchup)
				require.False(t, ack.NeedTruncate)
				require.Contains(t, ack.ErrMsg, "missing prefix hash")
				require.Equal(t, tip, fx.durableLSN())
				require.Zero(t, fx.committedLSN())
				require.Zero(t, fx.appliedLSN())
				require.Zero(t, fx.follower.verifiedLSN)
				require.Zero(t, fx.follower.verifiedTerm)
				require.Zero(t, fx.follower.atomicLeaderCommitted.Load())
				require.Equal(t, beforeLSNs, collectShardWALLSNs(t, fx.wal, fx.shardID))
			})

			t.Run("below_tip_does_not_truncate_or_commit", func(t *testing.T) {
				fx := openFollowerBudgetFixture(t, kind, tightOverlayBytesForKind(kind))
				tip, _, _ := fillUncommittedOverlay(t, fx)
				beforeLSNs := collectShardWALLSNs(t, fx.wal, fx.shardID)

				fx.follower.SyncFromStore()
				require.Zero(t, fx.follower.verifiedLSN)
				require.Zero(t, fx.committedLSN())

				ack := fx.follower.HandleBatch(ReplBatchMsg{
					ShardID:            fx.shardID,
					Epoch:              2,
					Term:               2,
					TruncateToLSN:      1,
					TruncateToTerm:     1,
					TruncateToHash:     0,
					LeaderCommittedLSN: 1,
				})
				require.False(t, ack.OK)
				require.False(t, ack.NeedCatchup)
				require.False(t, ack.NeedTruncate)
				require.Contains(t, ack.ErrMsg, "missing prefix hash")
				require.Equal(t, tip, fx.durableLSN(), "WAL must not be truncated on missing TruncateToHash")
				require.Zero(t, fx.committedLSN())
				require.Zero(t, fx.appliedLSN())
				require.Zero(t, fx.follower.verifiedLSN)
				require.Zero(t, fx.follower.verifiedTerm)
				require.Zero(t, fx.follower.atomicLeaderCommitted.Load())
				require.Equal(t, beforeLSNs, collectShardWALLSNs(t, fx.wal, fx.shardID))
			})
		})
	}
}

type spyNoMutationStore struct {
	overlayCommitErrStore
	applyCalls    int
	truncateCalls int
}

func (s *spyNoMutationStore) ApplyReplicated(recs []wal.Record) error {
	s.applyCalls++
	return s.overlayCommitErrStore.ApplyReplicated(recs)
}

func (s *spyNoMutationStore) ApplyReplicatedWithCommit(recs []wal.Record, leaderCommittedLSN uint64) error {
	s.applyCalls++
	return s.overlayCommitErrStore.ApplyReplicatedWithCommit(recs, leaderCommittedLSN)
}

func (s *spyNoMutationStore) TruncateUnappliedSuffix(lsn, term, hash uint64) error {
	s.truncateCalls++
	return s.overlayCommitErrStore.TruncateUnappliedSuffix(lsn, term, hash)
}

// TestFollowerDefenseInDepthZeroHashGuards directly exercises both
// verifyOverlapRecordsLocked and verifyLocalAnchorLocked with missing hashes
// as well as verifying that HandleBatch rejects missing hashes before calling
// any store mutation method.
func TestFollowerDefenseInDepthZeroHashGuards(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	h1 := wal.NextPrefixHash(0, 1, 1, wal.RecQueueOp, []byte("r1"))
	h2 := wal.NextPrefixHash(h1, 1, 2, wal.RecQueueOp, []byte("r2"))

	st := &spyNoMutationStore{
		overlayCommitErrStore: overlayCommitErrStore{
			term: 1, durable: 2, hash: h2,
		},
	}
	f := NewFollower(11, st, clk)
	f.mu.Lock()
	f.recordDurableLocked(1, 1, h1)
	f.recordDurableLocked(2, 1, h2)
	f.durableLSN = 2
	f.lastTerm = 1
	f.prefixHash = h2

	// Direct unit check on verifyOverlapRecordsLocked with missing hash at tip
	// and in recentHistory.
	err := f.verifyOverlapRecordsLocked([]wal.Record{{
		Type:       wal.RecQueueOp,
		ShardID:    11,
		Term:       1,
		LSN:        2,
		PrefixHash: 0,
	}}, true)
	require.ErrorContains(t, err, "missing prefix hash")

	err = f.verifyOverlapRecordsLocked([]wal.Record{{
		Type:       wal.RecQueueOp,
		ShardID:    11,
		Term:       1,
		LSN:        1,
		PrefixHash: 0,
	}}, false)
	require.ErrorContains(t, err, "missing prefix hash")

	// Direct unit check on verifyLocalAnchorLocked with missing hash.
	require.False(t, f.verifyLocalAnchorLocked(2, 1, 0), "lsn > 0 with prefixHash == 0 must fail at tip")
	require.False(t, f.verifyLocalAnchorLocked(1, 1, 0), "lsn > 0 with prefixHash == 0 must fail in recentHistory")
	require.True(t, f.verifyLocalAnchorLocked(0, 0, 0), "lsn == 0 anchor remains valid")
	require.True(t, f.verifyLocalAnchorLocked(2, 1, h2), "matching non-zero anchor at tip remains valid")
	require.True(t, f.verifyLocalAnchorLocked(1, 1, h1), "matching non-zero anchor in history remains valid")
	f.mu.Unlock()

	// Verify HandleBatch rejects both missing record PrefixHash and missing
	// TruncateToHash without invoking any store apply or truncate method.
	ack := f.HandleBatch(ReplBatchMsg{
		ShardID:            11,
		Epoch:              2,
		Term:               2,
		LeaderCommittedLSN: 2,
		Records: []wal.Record{{
			Type:       wal.RecQueueOp,
			ShardID:    11,
			Term:       2,
			LSN:        3,
			PrefixHash: 0,
		}},
	})
	require.False(t, ack.OK)
	require.Contains(t, ack.ErrMsg, "missing prefix hash")
	require.Zero(t, st.applyCalls)
	require.Zero(t, st.truncateCalls)

	ack = f.HandleBatch(ReplBatchMsg{
		ShardID:            11,
		Epoch:              2,
		Term:               2,
		TruncateToLSN:      1,
		TruncateToTerm:     1,
		TruncateToHash:     0,
		LeaderCommittedLSN: 1,
	})
	require.False(t, ack.OK)
	require.Contains(t, ack.ErrMsg, "missing prefix hash")
	require.Zero(t, st.applyCalls)
	require.Zero(t, st.truncateCalls)
}

// TestFollowerExecuteTruncationClampsVerifiedLSN verifies that
// executeTruncationLocked always maintains f.verifiedLSN <= f.durableLSN,
// including when truncating to anchorLSN == 0.
func TestFollowerExecuteTruncationClampsVerifiedLSN(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	h1 := wal.NextPrefixHash(0, 1, 1, wal.RecQueueOp, []byte("r1"))
	h2 := wal.NextPrefixHash(h1, 1, 2, wal.RecQueueOp, []byte("r2"))
	st := &overlayCommitErrStore{term: 1, durable: 2, hash: h2}
	f := NewFollower(12, st, clk)

	f.mu.Lock()
	f.durableLSN = 2
	f.lastTerm = 1
	f.prefixHash = h2
	f.verifiedTerm = 1
	f.verifiedLSN = 2

	require.NoError(t, f.executeTruncationLocked(1, 1, h1))
	require.Equal(t, uint64(1), f.durableLSN)
	require.Equal(t, uint64(1), f.verifiedLSN)

	require.NoError(t, f.executeTruncationLocked(0, 0, 0))
	require.Zero(t, f.durableLSN)
	require.Zero(t, f.verifiedLSN)
	f.mu.Unlock()
}

// TestCatchupZeroHashRejectedLiveAndDelta verifies across both KV and Queue
// that live stream batches and delta/replay batches reject replicated data
// records with LSN > 0 && PrefixHash == 0 before touching any WAL or advancing
// commit, while preserving empty batches and RecShardReset at LSN == 0.
func TestCatchupZeroHashRejectedLiveAndDelta(t *testing.T) {
	ctx := context.Background()

	for _, kind := range []string{"kv", "queue"} {
		t.Run(kind, func(t *testing.T) {
			t.Run("live_stream_rejects_zero_hash_before_wal", func(t *testing.T) {
				fx := openFollowerBudgetFixture(t, kind, 16<<20)
				catchupFS := sim.NewSimFS(sim.NewRand(9501))
				catchupWAL, err := wal.Open(catchupFS,
					wal.WithClock(fx.clk),
					wal.WithPerShardLSN(true),
					wal.WithDisableSync(true),
				)
				require.NoError(t, err)
				t.Cleanup(func() { _ = catchupWAL.Close() })

				recv := &followerCatchupReceiver{
					sessionID:  42,
					shardID:    fx.shardID,
					catchupWAL: catchupWAL,
					notifyCh:   make(chan struct{}),
				}
				rep := &Replica{
					shardID:     fx.shardID,
					cfg:         ReplicaConfig{ShardID: fx.shardID, Clock: fx.clk},
					store:       fx.store,
					catchupRecv: recv,
				}

				// Empty live batch remains valid.
				emptyAck := rep.HandleCatchupLiveBatch(CatchupLiveBatchMsg{
					ShardID:   fx.shardID,
					SessionID: 42,
				})
				require.True(t, emptyAck.OK, emptyAck.ErrMsg)
				require.False(t, recv.initialized)

				// RecShardReset at LSN == 0 with PrefixHash == 0 is not rejected by
				// the missing-hash guard.
				resetAck := rep.HandleCatchupLiveBatch(CatchupLiveBatchMsg{
					ShardID:   fx.shardID,
					SessionID: 42,
					Records: []wal.Record{{
						Type:       wal.RecShardReset,
						ShardID:    fx.shardID,
						Term:       1,
						LSN:        0,
						PrefixHash: 0,
					}},
				})
				require.NotContains(t, resetAck.ErrMsg, "missing prefix hash")

				// Fresh receiver: batch containing a valid record followed by a
				// zero-hash record must reject BEFORE touching catchupWAL.
				catchupFS2 := sim.NewSimFS(sim.NewRand(9502))
				catchupWAL2, err := wal.Open(catchupFS2,
					wal.WithClock(fx.clk),
					wal.WithPerShardLSN(true),
					wal.WithDisableSync(true),
				)
				require.NoError(t, err)
				t.Cleanup(func() { _ = catchupWAL2.Close() })

				recv2 := &followerCatchupReceiver{
					sessionID:  43,
					shardID:    fx.shardID,
					catchupWAL: catchupWAL2,
					notifyCh:   make(chan struct{}),
				}
				rep.catchupRecv = recv2

				r1 := fx.makeRec(1, 1, 0, "live-ok")
				r2 := fx.makeRec(1, 2, r1.PrefixHash, "live-bad")
				r2.PrefixHash = 0

				rej := rep.HandleCatchupLiveBatch(CatchupLiveBatchMsg{
					ShardID:            fx.shardID,
					SessionID:          43,
					BaseTerm:           1,
					BaseLSN:            0,
					LeaderCommittedLSN: 2,
					Records:            []wal.Record{r1, r2},
				})
				require.False(t, rej.OK)
				require.Contains(t, rej.ErrMsg, "missing prefix hash")
				require.False(t, recv2.initialized, "catchupWAL must not be initialized on rejected batch")
				require.Zero(t, recv2.lastLSN)
				require.Zero(t, recv2.leaderCommittedLSN)
				require.Empty(t, collectShardWALLSNs(t, catchupWAL2, fx.shardID))
			})

			t.Run("delta_replay_rejects_zero_hash_before_wal_and_drain", func(t *testing.T) {
				fx := openFollowerBudgetFixture(t, kind, tightOverlayBytesForKind(kind))
				rep := &Replica{
					shardID: fx.shardID,
					cfg:     ReplicaConfig{ShardID: fx.shardID, Clock: fx.clk},
					store:   fx.store,
				}

				// Empty batch is preserved.
				require.NoError(t, rep.applyCatchupBatchWithDrain(ctx, nil, 0, nil))

				// RecShardReset at LSN == 0 is not rejected as missing prefix hash.
				resetErr := rep.applyCatchupBatchWithDrain(ctx, []wal.Record{{
					Type:       wal.RecShardReset,
					ShardID:    fx.shardID,
					Term:       1,
					LSN:        0,
					PrefixHash: 0,
				}}, 0, nil)
				if resetErr != nil {
					require.NotContains(t, resetErr.Error(), "missing prefix hash")
				}

				// Batch with a valid record followed by a zero-hash record must be
				// rejected before writing anything to the store WAL.
				r1 := fx.makeRec(1, 1, 0, "delta-ok")
				r2 := fx.makeRec(1, 2, r1.PrefixHash, "delta-bad")
				r2.PrefixHash = 0

				err := rep.applyCatchupBatchWithDrain(ctx, []wal.Record{r1, r2}, 2, nil)
				require.Error(t, err)
				require.Contains(t, err.Error(), "missing prefix hash")
				require.Zero(t, fx.durableLSN())
				require.Zero(t, fx.committedLSN())
				require.Zero(t, fx.appliedLSN())
				require.Empty(t, collectShardWALLSNs(t, fx.wal, fx.shardID))

				// catchupReplayBatcher.Add must also reject a zero-hash record without
				// touching the WAL.
				batcher := newCatchupReplayBatcher(rep, ctx, 2, nil)
				require.NoError(t, batcher.Add(r1))
				err = batcher.Add(r2)
				require.Error(t, err)
				require.Contains(t, err.Error(), "missing prefix hash")
				require.Zero(t, fx.durableLSN())
				require.Empty(t, collectShardWALLSNs(t, fx.wal, fx.shardID))

				// Even with an uncommitted full overlay, a zero-hash batch must be
				// rejected before drainCatchupOverlay can advance CommittedLSN.
				tip, localHash, _ := fillUncommittedOverlay(t, fx)
				beforeLSNs := collectShardWALLSNs(t, fx.wal, fx.shardID)
				nextBad := fx.makeRec(1, tip+1, localHash, "delta-overflow-bad")
				nextBad.PrefixHash = 0

				err = rep.applyCatchupBatchWithDrain(ctx, []wal.Record{nextBad}, tip, nil)
				require.Error(t, err)
				require.Contains(t, err.Error(), "missing prefix hash")
				require.Equal(t, tip, fx.durableLSN())
				require.Zero(t, fx.committedLSN(), "zero-hash batch must not trigger drainCatchupOverlay commit advance")
				require.Zero(t, fx.appliedLSN())
				require.Equal(t, beforeLSNs, collectShardWALLSNs(t, fx.wal, fx.shardID))
			})
		})
	}
}

// TestCatchupReplayBatcherBoundsQueueShardOverlayBudget verifies that
// newCatchupReplayBatcher sizes maxBatchBytes from QueueShard.OverlayBudget()/2
// (and KVShard.Table().OverlayBudget()/2) rather than falling back to the 8 MiB
// default.
func TestCatchupReplayBatcherBoundsQueueShardOverlayBudget(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))

	t.Run("queue", func(t *testing.T) {
		const sid uint32 = 134
		const tightBudget int64 = 32 << 10
		sh, _, _ := openTestQueueShard(t, clk, sid, 9403, false, func(c *QueueShardConfig) {
			c.CommitTracking = true
			c.OverlayBytes = tightBudget
		})
		require.Equal(t, tightBudget, sh.OverlayBudget())

		rep := &Replica{
			shardID: sid,
			cfg:     ReplicaConfig{ShardID: sid, Clock: clk},
			store:   sh,
		}
		batcher := newCatchupReplayBatcher(rep, ctx, 0, nil)
		require.Equal(t, int(sh.OverlayBudget()/2), batcher.maxBatchBytes)
		require.Less(t, batcher.maxBatchBytes, catchupReplayDefaultMaxBytes)
	})

	t.Run("kv", func(t *testing.T) {
		const sid uint32 = 135
		const tightBudget int64 = 256 << 10
		sh, _ := openBackpressureKVShard(t, sid, clk, tightBudget, true, true, nil)
		require.Equal(t, tightBudget, sh.Table().OverlayBudget())

		rep := &Replica{
			shardID: sid,
			cfg:     ReplicaConfig{ShardID: sid, Clock: clk},
			store:   sh,
		}
		batcher := newCatchupReplayBatcher(rep, ctx, 0, nil)
		require.Equal(t, int(sh.Table().OverlayBudget()/2), batcher.maxBatchBytes)
		require.Less(t, batcher.maxBatchBytes, catchupReplayDefaultMaxBytes)
	})
}

func TestClassifyRPCErrorOverlayFullKVAndQueue(t *testing.T) {
	for _, err := range []error{kvstore.ErrOverlayFull, stqueue.ErrOverlayFull} {
		status, rej, isRej := classifyRPCError(err)
		require.Equal(t, statusOverlayFull, status)
		require.Equal(t, rejOverlayFull, rej)
		require.True(t, isRej)
	}
}

// TestFollowerZeroCachedHashRejectsConflictingPrefix verifies across both KV
// and Queue (and both overlap and truncate paths) that:
//  1. When stagedLSN > durableLSN and SyncFromStore runs, Follower resolves the
//     durable tip's actual PrefixHash from the WAL instead of leaving
//     f.prefixHash == 0, and rejects a conflicting record/anchor in a new term.
//  2. Even if cached hashes (f.prefixHash / recentHistory) are forced to 0,
//     verifyLocalAnchorLocked and verifyOverlapRecordsLocked fall through to
//     the WAL and never treat a zero cached/WAL hash as matching a non-zero
//     incoming hash (including when f.wal == nil).
func TestFollowerZeroCachedHashRejectsConflictingPrefix(t *testing.T) {
	for _, kind := range []string{"kv", "queue"} {
		for _, mode := range []string{"overlap", "truncate"} {
			t.Run(kind+"/"+mode+"/staged_ahead_of_durable", func(t *testing.T) {
				fx := openFollowerBudgetFixture(t, kind, 16<<20)
				r1 := fx.makeRec(1, 1, 0, "base")
				ack := fx.follower.HandleBatch(ReplBatchMsg{
					ShardID: fx.shardID,
					Epoch:   1,
					Term:    1,
					Records: []wal.Record{r1},
				})
				require.True(t, ack.OK, ack.ErrMsg)
				require.Zero(t, fx.committedLSN())

				// Stage LSN 2 ahead of durable LSN 1, then SyncFromStore.
				r2 := fx.makeRec(1, 2, r1.PrefixHash, "staged-only")
				_, err := fx.wal.AppendStaged(r2, false)
				require.NoError(t, err)
				fx.follower.SyncFromStore()
				require.Equal(t, r1.PrefixHash, fx.follower.prefixHash,
					"SyncFromStore must resolve durable tip PrefixHash from WAL when stagedLSN > durableLSN")

				other := fx.makeRec(1, 1, 0, "conflicting-different")
				require.NotEqual(t, r1.PrefixHash, other.PrefixHash)

				b := ReplBatchMsg{
					ShardID:            fx.shardID,
					Epoch:              2,
					Term:               2,
					LeaderCommittedLSN: 1,
				}
				if mode == "overlap" {
					b.Records = []wal.Record{other}
				} else {
					b.TruncateToLSN = 1
					b.TruncateToTerm = 1
					b.TruncateToHash = other.PrefixHash
				}

				rej := fx.follower.HandleBatch(b)
				require.False(t, rej.OK, "conflicting prefix must be rejected")
				require.Zero(t, fx.committedLSN(), "conflicting prefix must never advance CommittedLSN")
				require.Zero(t, fx.appliedLSN(), "conflicting prefix must never advance AppliedLSN")
			})

			t.Run(kind+"/"+mode+"/forced_zero_cache_defense", func(t *testing.T) {
				fx := openFollowerBudgetFixture(t, kind, 16<<20)
				r1 := fx.makeRec(1, 1, 0, "base")
				ack := fx.follower.HandleBatch(ReplBatchMsg{
					ShardID: fx.shardID,
					Epoch:   1,
					Term:    1,
					Records: []wal.Record{r1},
				})
				require.True(t, ack.OK, ack.ErrMsg)
				require.Zero(t, fx.committedLSN())

				other := fx.makeRec(1, 1, 0, "conflicting-different")
				require.NotEqual(t, r1.PrefixHash, other.PrefixHash)

				// Force cached tip and history hashes to 0; WAL lookup must still reject.
				fx.follower.mu.Lock()
				fx.follower.prefixHash = 0
				fx.follower.recentHistory[1] = appliedMeta{term: 1, prefixHash: 0}
				require.False(t, fx.follower.verifyLocalAnchorLocked(1, 1, other.PrefixHash),
					"verifyLocalAnchorLocked must reject conflicting hash via WAL fallback when cache is 0")
				require.True(t, fx.follower.verifyLocalAnchorLocked(1, 1, r1.PrefixHash),
					"verifyLocalAnchorLocked must accept matching hash via WAL fallback when cache is 0")
				err := fx.follower.verifyOverlapRecordsLocked([]wal.Record{other}, false)
				require.Error(t, err, "verifyOverlapRecordsLocked must reject conflicting hash via WAL fallback when cache is 0")
				err = fx.follower.verifyOverlapRecordsLocked([]wal.Record{r1}, false)
				require.NoError(t, err, "verifyOverlapRecordsLocked must accept matching hash via WAL fallback when cache is 0")

				// Without WAL, zero cached hash must fail closed even for a non-zero incoming hash.
				savedWAL := fx.follower.wal
				fx.follower.wal = nil
				require.False(t, fx.follower.verifyLocalAnchorLocked(1, 1, other.PrefixHash),
					"verifyLocalAnchorLocked must fail closed when cached hash is 0 and WAL is nil")
				err = fx.follower.verifyOverlapRecordsLocked([]wal.Record{other}, false)
				require.Error(t, err, "verifyOverlapRecordsLocked must fail closed when cached hash is 0 and WAL is nil")
				fx.follower.wal = savedWAL
				fx.follower.mu.Unlock()
			})
		}
	}
}
