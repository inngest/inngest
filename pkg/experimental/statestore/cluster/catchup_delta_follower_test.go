package cluster

import (
	"context"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func TestCatchupDeltaFollowerStopsAtUncommittedChunk(t *testing.T) {
	p, f, store, mt, _ := newDeltaTracePair(t)
	pulls := 0
	mt.Register("p", func(ctx context.Context, id uint8, data []byte) (uint8, []byte, error) {
		if id == MsgCatchupDeltaChunkReq {
			pulls++
		}
		return p.HandleRPC(ctx, id, data)
	})
	// the WAL append succeeds but the store skips the commit during install.
	store.afterApply = func() {
		store.mu.Lock()
		store.commLSN, store.appliedLSN = 1, 1
		store.mu.Unlock()
	}
	err := f.RunCatchup(t.Context(), "p", sim.NewSimFS(sim.NewRand(3)))
	require.ErrorIs(t, err, ErrCatchupAborted)
	require.Equal(t, 1, pulls)
	_, durable, _, _ := store.WALState()
	require.Equal(t, uint64(2), durable)
	require.Equal(t, uint64(1), store.CommittedLSN())
	require.Equal(t, ModeCatchup, f.Mode())
	require.False(t, f.Follower().HasFatalDivergence())
}

func TestCatchupDeltaFollowerRejectsInvalidChunk(t *testing.T) {
	for _, tc := range []struct {
		name     string
		wantErr  error
		lastGood uint64
	}{
		{"bad_hash", wal.ErrPrefixHashMismatch, 1},
		{"wrong_session", ErrInvalidMessage, 1},
		{"wrong_term", ErrInvalidMessage, 1},
		{"wrong_shard", ErrInvalidMessage, 1},
		{"future_record_term", wal.ErrPrefixHashMismatch, 1},
		{"gap", wal.ErrPrefixHashMismatch, 1},
		{"early_eof", ErrInvalidMessage, 1},
		{"empty", ErrInvalidMessage, 1},
		{"invalid_second_record", wal.ErrPrefixHashMismatch, 1},
		{"snapshot_required", errCatchupDeltaUnavailable, 1},
		{"wrong_target_hash", ErrInvalidMessage, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			primary, follower, store, mt, _ := newDeltaTracePair(t)
			var pulls int
			var aborted bool
			mt.Register("p", func(ctx context.Context, id uint8, payload []byte) (uint8, []byte, error) {
				respID, reply, err := primary.HandleRPC(ctx, id, payload)
				require.NoError(t, err)
				switch id {
				case MsgCatchupStartReq:
					start, err := DecodeCatchupStartResp(reply)
					require.NoError(t, err)
					require.True(t, start.DeltaStream)
					if tc.name == "wrong_target_hash" {
						start.PrefixHash ^= 1
						reply = EncodeCatchupStartResp(start)
					}
				case MsgCatchupDeltaChunkReq:
					pulls++
					chunk, err := DecodeCatchupDeltaChunkResp(reply)
					require.NoError(t, err)
					require.True(t, chunk.OK, chunk.ErrMsg)
					require.Len(t, chunk.Records, 1)
					first := &chunk.Records[0]
					switch tc.name {
					case "bad_hash":
						first.Payload[0] ^= 1
					case "wrong_session":
						chunk.SessionID++
					case "wrong_term":
						chunk.Term++
					case "wrong_shard":
						chunk.ShardID++
					case "gap", "future_record_term":
						_, _, _, hash := store.WALState()
						if tc.name == "gap" {
							first.LSN++
						} else {
							first.Term = chunk.Term + 1
						}
						first.PrefixHash = wal.NextPrefixHash(hash, first.Term, first.LSN, first.Type, first.Payload)
					case "early_eof":
						chunk.EOF = true
					case "empty":
						chunk.Records = nil
					case "invalid_second_record":
						second := *first
						second.LSN++
						second.PrefixHash = wal.NextPrefixHash(first.PrefixHash, second.Term, second.LSN, second.Type, second.Payload) ^ 1
						chunk.Records = append(chunk.Records, second)
					case "snapshot_required":
						chunk.OK, chunk.NeedSnapshot, chunk.Records = false, true, nil
					}
					reply = EncodeCatchupDeltaChunkResp(chunk)
				case MsgCatchupDoneReq:
					req, err := DecodeCatchupDoneReq(payload)
					require.NoError(t, err)
					aborted = req.Abort
				}
				return respID, reply, nil
			})
			err := follower.RunCatchup(t.Context(), "p", sim.NewSimFS(sim.NewRand(2)))
			require.ErrorIs(t, err, tc.wantErr)
			require.Equal(t, int(tc.lastGood), pulls)
			_, durable, staged, hash := store.WALState()
			_, expected, ok := primary.Tail().StateAt(tc.lastGood)
			require.True(t, ok)
			require.Equal(t, expected, hash)
			require.Equal(t, tc.lastGood, durable)
			require.Equal(t, tc.lastGood, staged)
			require.Equal(t, tc.lastGood, store.CommittedLSN())
			require.Equal(t, tc.lastGood, store.AppliedLSN())
			require.True(t, follower.Follower().HasFatalDivergence())
			require.True(t, follower.Follower().NeedsCatchup())
			require.Equal(t, ModeCatchup, follower.Mode())
			require.True(t, aborted)
			require.Zero(t, primary.ActiveCatchupSessions())
			requireDeltaReleased(t, primary, 1)

			var retry CatchupStartReqMsg
			mt.Register("p", func(_ context.Context, id uint8, payload []byte) (uint8, []byte, error) {
				if id == MsgCatchupStartReq {
					req, err := DecodeCatchupStartReq(payload)
					require.NoError(t, err)
					retry = req
				}
				return 0, nil, ErrPeerUnavailable
			})
			require.Error(t, follower.RunCatchup(t.Context(), "p", sim.NewSimFS(sim.NewRand(3))))
			require.True(t, retry.NeedsFullSnapshot)
			require.False(t, retry.SupportsDeltaStream)
		})
	}
}

func TestCatchupDeltaLostDoneReply(t *testing.T) {
	primary, follower, store, mt, _ := newDeltaTracePair(t)
	starts, pulls, gaps := 0, 0, 0
	mt.Register("p", func(ctx context.Context, id uint8, payload []byte) (uint8, []byte, error) {
		respID, reply, err := primary.HandleRPC(ctx, id, payload)
		require.NoError(t, err)
		switch id {
		case MsgCatchupStartReq:
			starts++
			start, err := DecodeCatchupStartResp(reply)
			require.NoError(t, err)
			require.True(t, start.DeltaMode, start.ErrMsg)
			require.Empty(t, start.DeltaRecords)
			require.Equal(t, starts == 1, start.DeltaStream)
		case MsgCatchupDeltaChunkReq:
			pulls++
		case MsgCatchupBlockChunkReq:
			req, err := DecodeCatchupChunkReq(payload)
			require.NoError(t, err)
			if req.Length == catchupGapCheckLen {
				require.Equal(t, int64(4), req.Offset)
				gaps++
			}
		case MsgCatchupDoneReq:
			done, err := DecodeCatchupDoneReq(payload)
			require.NoError(t, err)
			if !done.Abort && starts == 1 {
				resp, err := DecodeCatchupDoneResp(reply)
				require.NoError(t, err)
				require.True(t, resp.OK, resp.ErrMsg)
				require.Equal(t, 1, gaps)
				return 0, nil, ErrPeerUnavailable
			}
		}
		return respID, reply, nil
	})
	fs := sim.NewSimFS(sim.NewRand(2))
	require.ErrorIs(t, follower.RunCatchup(t.Context(), "p", fs), ErrPeerUnavailable)
	require.Equal(t, ModeCatchup, follower.Mode())
	require.True(t, follower.NeedsCatchup())
	require.False(t, follower.Follower().HasFatalDivergence())
	require.True(t, store.IsFenced())
	require.Equal(t, uint64(4), store.CommittedLSN())
	require.Zero(t, primary.ActiveCatchupSessions())

	require.NoError(t, follower.RunCatchup(t.Context(), "p", fs))
	require.Equal(t, 2, starts)
	require.Equal(t, 3, pulls)
	require.Equal(t, 1, gaps)
	require.False(t, follower.NeedsCatchup())
	require.Equal(t, ModeFollower, follower.Mode())
	require.False(t, store.IsFenced())
}

func TestCatchupDeltaRestartBetweenChunks(t *testing.T) {
	cl := newLivenessCluster(t, true)
	seedColdRuns(t, cl, 4)
	require.NoError(t, cl.catchup(true))
	require.True(t, cl.waitInSync())
	cl.shrinkFollower()
	f := cl.follower
	cl.mt.Partition(cl.primary.addr, f.addr)
	for range 40 {
		cl.w.write(true)
	}
	require.NoError(t, cl.w.firstErr())
	cl.mt.Heal(cl.primary.addr, f.addr)
	_, anchor, _, _ := f.eng.WALState()
	var walFiles, coldFiles map[string][]byte
	var next CatchupDeltaChunkReqMsg
	cl.mt.Register(cl.primary.addr, func(ctx context.Context, id uint8, payload []byte) (uint8, []byte, error) {
		if id == MsgCatchupDeltaChunkReq {
			req, err := DecodeCatchupDeltaChunkReq(payload)
			if err != nil {
				return 0, nil, err
			}
			if req.FromLSN > anchor+1 {
				// only files on disk at the time of the second request
				// survive the crash.  cleanup can flush additional data.
				next = req
				walFiles = f.walFS.DurableSnapshot()
				coldFiles = f.coldFS.DurableSnapshot()
				return 0, nil, ErrPeerUnavailable
			}
		}
		return cl.primary.replica.HandleRPC(ctx, id, payload)
	})
	require.ErrorIs(t, cl.catchup(false), ErrPeerUnavailable)
	require.Greater(t, next.FromLSN, anchor+1)
	require.Equal(t, next.FromLSN-1, f.eng.AppliedLSN())
	require.Equal(t, f.eng.AppliedLSN(), f.eng.CommittedLSN())
	require.Zero(t, cl.primary.replica.ActiveCatchupSessions())
	f.replica.Stop()
	restarted := openLivenessNode(t, f.id, restoreSimFSSnapshot(t, 1, walFiles), restoreSimFSSnapshot(t, 2, coldFiles), cl.clk, cl.coord, cl.mt, nil)
	t.Cleanup(restarted.close)
	require.NoError(t, restarted.replica.ApplyTable(cl.ctx, cl.coord.Table()))
	_, durable, _, hash := restarted.eng.WALState()
	require.Equal(t, next.FromLSN-1, durable)
	require.Equal(t, next.PrevPrefixHash, hash)
	var first CatchupDeltaChunkReqMsg
	cl.mt.Register(cl.primary.addr, func(ctx context.Context, id uint8, payload []byte) (uint8, []byte, error) {
		if id == MsgCatchupDeltaChunkReq && first.FromLSN == 0 {
			first, _ = DecodeCatchupDeltaChunkReq(payload)
		}
		return cl.primary.replica.HandleRPC(ctx, id, payload)
	})
	require.NoError(t, restarted.replica.RunCatchup(cl.ctx, cl.primary.addr, sim.NewSimFS(sim.NewRand(3))))
	require.Equal(t, next.FromLSN, first.FromLSN)
	require.Equal(t, next.PrevPrefixHash, first.PrevPrefixHash)
	_, target, _, targetHash := cl.primary.eng.WALState()
	_, got, _, gotHash := restarted.eng.WALState()
	require.Equal(t, target, got)
	require.Equal(t, targetHash, gotHash)
	require.Equal(t, target, restarted.eng.CommittedLSN())
}

func TestCatchupDeltaLiveOverflowBetweenPulls(t *testing.T) {
	primary, follower, store, mt, _ := newDeltaTracePair(t)
	tail := primary.Tail()
	tail.mu.Lock()
	tail.subscriberMaxBytes = 1
	tail.mu.Unlock()
	mt.Register("p", primary.HandleRPC)
	store.afterApply = func() {
		term, lsn, hash := tail.HeadState()
		rec := wal.Record{Type: wal.RecKVOp, ShardID: primary.shardID, Term: term, LSN: lsn + 1}
		rec.PrefixHash = wal.NextPrefixHash(hash, rec.Term, rec.LSN, rec.Type, nil)
		tail.Append(rec)
	}
	err := follower.RunCatchup(t.Context(), "p", sim.NewSimFS(sim.NewRand(2)))
	require.ErrorIs(t, err, ErrCatchupAborted)
	require.ErrorContains(t, err, errCatchupLiveOverflow.Error())
	require.Equal(t, uint64(2), store.CommittedLSN())
	require.Equal(t, ModeCatchup, follower.Mode())
	require.True(t, store.IsFenced())
	require.False(t, follower.Follower().HasFatalDivergence())
	require.Eventually(t, func() bool {
		floor, _ := primary.cfg.WALCoord.EffectiveSafeLSN(primary.shardID)
		return primary.ActiveCatchupSessions() == 0 && floor > 4
	}, time.Second, time.Millisecond)
	requireDeltaReleased(t, primary, 1)
}

func TestCatchupDeltaRecordExceedsStagingBudget(t *testing.T) {
	cl := newLivenessCluster(t, true)
	seedColdRuns(t, cl, 4)
	require.NoError(t, cl.catchup(true))
	require.True(t, cl.waitInSync())
	cl.shrinkFollower()
	f := cl.follower
	cl.mt.Partition(cl.primary.addr, f.addr)
	cl.w.largeSize = 2 << 20
	cl.w.write(true)
	require.NoError(t, cl.w.firstErr())
	cl.mt.Heal(cl.primary.addr, f.addr)
	f.eng.SetMaxFollowerStagingBytes(MinPerShardStagingBytes)
	cl.resetStarts()
	_, anchor, _, _ := f.eng.WALState()
	err := cl.catchup(false)
	_, overloaded := asOverloadError(err)
	require.True(t, overloaded, "expected staging rejection, got %v", err)
	_, durable, _, _ := f.eng.WALState()
	require.Equal(t, anchor, durable)
	require.NoError(t, cl.catchup(false))
	starts := cl.startsSnapshot()
	require.Len(t, starts, 2)
	require.True(t, starts[0].deltaStream)
	require.False(t, starts[1].deltaAttempt)
	require.False(t, starts[1].deltaMode)
	require.True(t, cl.waitInSync())
	cl.assertParity()
}

func TestCatchupDeltaStartTimeout(t *testing.T) {
	for _, tc := range []string{"anchor_read", "rpc_timeout"} {
		t.Run(tc, func(t *testing.T) {
			p, f, store, mt, fs := newDeltaTracePair(t)
			p.Tail().ResetWithState(p.Tail().HeadState())
			var starts []CatchupStartReqMsg
			mt.Register("p", func(ctx context.Context, id uint8, data []byte) (uint8, []byte, error) {
				if id == MsgCatchupStartReq {
					req, err := DecodeCatchupStartReq(data)
					require.NoError(t, err)
					starts = append(starts, req)
					if req.SupportsDeltaStream {
						if tc == "rpc_timeout" {
							return 0, nil, context.DeadlineExceeded
						}
						fs.InjectLatencySpike(4*p.catchupRPCTimeout()+time.Second, 1)
					}
				}
				return p.HandleRPC(ctx, id, data)
			})
			tmp := sim.NewSimFS(sim.NewRand(3))
			for i := range 2 {
				require.Error(t, f.RunCatchup(t.Context(), "p", tmp))
				require.True(t, starts[i].SupportsDeltaStream)
				require.Equal(t, uint64(1), store.CommittedLSN())
				require.Zero(t, p.ActiveCatchupSessions())
			}
			require.NoError(t, f.RunCatchup(t.Context(), "p", tmp))
			require.Len(t, starts, 3)
			require.True(t, starts[2].NeedsFullSnapshot)
			require.Equal(t, uint64(4), store.CommittedLSN())
			requireDeltaReleased(t, p, 1)
		})
	}
}

func TestCatchupDeltaUnreadableSuffix(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failures int
	}{
		{"read_error", 1},
		{"watchdog", 2},
		{"watchdog_before_pull", 2},
		{"rpc_timeout", 2},
		{"primary_term_ahead", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, f, store, mt, fs := newDeltaTracePair(t)
			if tc.name == "primary_term_ahead" {
				table := makePrimaryTable(p.shardID, "p", []string{"p", "f"}, []string{"p"}, 2, 2)
				require.NoError(t, p.ApplyTable(t.Context(), table))
				require.Greater(t, p.CurrentTerm(), f.CurrentTerm())
			}
			p.Tail().ResetWithState(p.Tail().HeadState())
			var starts []CatchupStartReqMsg
			mt.Register("p", func(ctx context.Context, id uint8, data []byte) (uint8, []byte, error) {
				switch id {
				case MsgCatchupStartReq:
					req, err := DecodeCatchupStartReq(data)
					require.NoError(t, err)
					starts = append(starts, req)
					if tc.name == "watchdog_before_pull" && req.SupportsDeltaStream {
						rid, reply, err := p.HandleRPC(ctx, id, data)
						p.cfg.Clock.(*sim.SimClock).Advance(p.catchupRPCTimeout() + time.Second)
						require.Eventually(t, func() bool { return p.ActiveCatchupSessions() == 0 }, time.Second, time.Millisecond)
						return rid, reply, err
					}
				case MsgCatchupDeltaChunkReq:
					switch tc.name {
					case "read_error":
						fs.InjectReadError(sim.ErrInjectedIO, 1)
					case "watchdog":
						fs.InjectLatencySpike(p.catchupRPCTimeout()+time.Second, 1)
					case "rpc_timeout", "primary_term_ahead":
						return 0, nil, context.DeadlineExceeded
					}
				}
				return p.HandleRPC(ctx, id, data)
			})
			tmp := sim.NewSimFS(sim.NewRand(3))
			for i := range tc.failures {
				err := f.RunCatchup(t.Context(), "p", tmp)
				require.Error(t, err)
				require.True(t, starts[i].SupportsDeltaStream)
				require.Equal(t, uint64(1), starts[i].LocalLSN)
				require.Equal(t, uint64(1), store.CommittedLSN())
				require.Equal(t, ModeCatchup, f.Mode())
				require.Zero(t, p.ActiveCatchupSessions())
			}
			require.NoError(t, f.RunCatchup(t.Context(), "p", tmp))
			require.Len(t, starts, tc.failures+1)
			require.True(t, starts[tc.failures].NeedsFullSnapshot)
			require.False(t, starts[tc.failures].SupportsDeltaStream)
			require.Equal(t, uint64(4), store.CommittedLSN())
			require.False(t, f.NeedsCatchup())
			requireDeltaReleased(t, p, 1)
		})
	}
}

func TestCatchupDeltaTimeoutAfterProgress(t *testing.T) {
	p, f, store, mt, _ := newDeltaTracePair(t)
	var anchors []uint64
	mt.Register("p", func(ctx context.Context, id uint8, data []byte) (uint8, []byte, error) {
		switch id {
		case MsgCatchupStartReq:
			req, err := DecodeCatchupStartReq(data)
			require.NoError(t, err)
			require.True(t, req.SupportsDeltaStream)
			anchors = append(anchors, req.LocalLSN)
		case MsgCatchupDeltaChunkReq:
			req, err := DecodeCatchupDeltaChunkReq(data)
			require.NoError(t, err)
			if len(anchors) <= 2 && req.FromLSN == uint64(len(anchors)+1) {
				return 0, nil, context.DeadlineExceeded
			}
		}
		return p.HandleRPC(ctx, id, data)
	})
	fs := sim.NewSimFS(sim.NewRand(3))
	for range 2 {
		require.ErrorIs(t, f.RunCatchup(t.Context(), "p", fs), context.DeadlineExceeded)
	}
	require.NoError(t, f.RunCatchup(t.Context(), "p", fs))
	require.Equal(t, []uint64{1, 1, 2}, anchors)
	require.Equal(t, uint64(4), store.CommittedLSN())
}
