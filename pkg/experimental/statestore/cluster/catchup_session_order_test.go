package cluster

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func newDeltaMember(t *testing.T) (*Replica, *sim.SimFS, *sim.SimClock, CatchupStartReqMsg) {
	t.Helper()
	r, fs, clk, req := newDeltaReplayPrimary(t, 4)
	require.NoError(t, r.ApplyTable(t.Context(), makePrimaryTable(req.ShardID, "n3", []string{"n3", "n0"}, []string{"n3"}, 1, 2)))
	return r, fs, clk, req
}

func TestCatchupDeltaDoneDuringStart(t *testing.T) {
	r, fs, clk, req := newDeltaMember(t)
	req.SupportsDeltaStream = true
	var checked bool
	clk.AfterFunc(time.Millisecond, func() {
		// the session exists while the WAL reader checks the anchor.
		// the primary still has no record of a completed transfer.
		gap := r.HandleCatchupBlockChunk(CatchupChunkReqMsg{
			ShardID: req.ShardID, SessionID: req.SessionID, Offset: 4, Length: catchupGapCheckLen,
		})
		require.False(t, gap.OK)
		done := r.HandleCatchupDone(CatchupDoneReqMsg{
			ShardID: req.ShardID, SessionID: req.SessionID, FollowerID: req.FollowerID, AppliedLSN: 4,
		})
		require.False(t, done.OK)
		checked = true
	})
	fs.InjectLatencySpike(time.Millisecond, 1)
	resp := r.HandleCatchupStart(t.Context(), req)
	require.True(t, checked)
	require.True(t, resp.OK, resp.ErrMsg)
	require.True(t, resp.DeltaStream)
	require.Zero(t, r.Replicator().PeerAckedLSN(req.FollowerID))
}

func TestCatchupDeltaNewSessionSupersedesDelayedDone(t *testing.T) {
	r, _, _, req := newDeltaMember(t)
	req.FollowerAddr = req.FollowerID
	entered, release := make(chan struct{}), make(chan struct{})
	var unblock sync.Once
	defer unblock.Do(func() { close(release) })
	r.cfg.Transport.(*MemTransport).Register(req.FollowerAddr, func(ctx context.Context, id uint8, _ []byte) (uint8, []byte, error) {
		if id == MsgCatchupLiveBatch {
			close(entered)
			<-release
			return 0, nil, ctx.Err()
		}
		return 0, nil, ErrPeerUnavailable
	})
	ready := func() CatchupDoneReqMsg {
		t.Helper()
		pull, done := startPrimaryDelta(t, r, req)
		require.True(t, r.HandleCatchupDeltaChunk(t.Context(), pull).EOF)
		gap := r.HandleCatchupBlockChunk(CatchupChunkReqMsg{
			ShardID: req.ShardID, SessionID: req.SessionID, Offset: int64(done.AppliedLSN), Length: catchupGapCheckLen,
		})
		require.True(t, gap.OK && gap.EOF, gap.ErrMsg)
		return done
	}
	old := ready()
	old.FollowerBootID = "first"

	// hold the live sender in flight while the follower restarts.
	// the old Done cannot return until that sender exits.
	w := r.cfg.WALCoord.WAL()
	rec := wal.Record{ShardID: r.shardID, Type: wal.RecKVOp, Term: 1, Payload: []byte("new")}
	_, err := w.Append(rec)
	require.NoError(t, err)
	st, _ := w.ShardState(r.shardID)
	rec.LSN, rec.PrefixHash = st.DurableLSN, st.PrefixHash
	require.NoError(t, r.store.ApplyReplicatedWithCommit([]wal.Record{rec}, rec.LSN))
	r.Tail().Append(rec)
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("live batch missing")
	}
	response := make(chan CatchupDoneRespMsg, 1)
	go func() { response <- r.HandleCatchupDone(old) }()
	require.Eventually(t, func() bool { return r.ActiveCatchupSessions() == 0 }, time.Second, time.Millisecond)

	req.SessionID++
	newer := ready()
	newer.FollowerBootID = "second"
	require.Greater(t, newer.AppliedLSN, old.AppliedLSN)
	require.True(t, r.HandleCatchupDone(newer).OK)
	require.Equal(t, newer.AppliedLSN, r.Replicator().PeerAckedLSN(req.FollowerID))
	unblock.Do(func() { close(release) })
	require.False(t, (<-response).OK)
	require.Equal(t, newer.AppliedLSN, r.Replicator().PeerAckedLSN(req.FollowerID))
}

func TestCatchupDeltaRejectProgressPastHead(t *testing.T) {
	for _, which := range []string{"done", "gap", "unsent_live"} {
		t.Run(which, func(t *testing.T) {
			r, _, _, req := newDeltaMember(t)
			pull, done := startPrimaryDelta(t, r, req)
			require.True(t, r.HandleCatchupDeltaChunk(t.Context(), pull).EOF)
			if which == "unsent_live" {
				// the follower has no address for live batches.  the head
				// advances but the follower cannot have received this record.
				term, lsn, hash := r.Tail().HeadState()
				rec := wal.Record{ShardID: req.ShardID, Term: term, LSN: lsn + 1, Type: wal.RecKVOp}
				rec.PrefixHash = wal.NextPrefixHash(hash, term, rec.LSN, rec.Type, nil)
				r.Tail().Append(rec)
				require.Equal(t, done.AppliedLSN+1, r.primaryCatchupHeadLSN())
			}
			n := done.AppliedLSN
			if which == "gap" {
				n++
			}
			gap := r.HandleCatchupBlockChunk(CatchupChunkReqMsg{
				ShardID: req.ShardID, SessionID: done.SessionID, Offset: int64(n), Length: catchupGapCheckLen,
			})
			require.Equal(t, which != "gap", gap.OK)
			if which != "gap" {
				done.AppliedLSN++
			}
			require.False(t, r.HandleCatchupDone(done).OK)
			require.Zero(t, r.Replicator().PeerAckedLSN(req.FollowerID))
		})
	}
}

func TestCatchupDeltaInvalidProgressCannotExtendPin(t *testing.T) {
	r, _, clk, req := newDeltaReplayPrimary(t, 4)
	_, done := startPrimaryDelta(t, r, req)
	clk.Advance(defaultCatchupStallTimeout - time.Second)
	for _, report := range []CatchupChunkReqMsg{
		{Offset: int64(done.AppliedLSN + 1)},
		{Offset: int64(done.AppliedLSN)},
		{Filename: "unknown"},
	} {
		report.ShardID, report.SessionID = req.ShardID, done.SessionID
		require.False(t, r.HandleCatchupBlockChunk(report).OK)
	}
	clk.Advance(time.Second)
	require.Eventually(t, func() bool {
		safe, _ := r.cfg.WALCoord.EffectiveSafeLSN(req.ShardID)
		return r.ActiveCatchupSessions() == 0 && safe > done.AppliedLSN
	}, time.Second, time.Millisecond)
	requireDeltaReleased(t, r, 4)
}

func TestCatchupDeltaAbortBeforePinAdvance(t *testing.T) {
	r, fs, clk, req := newDeltaReplayPrimary(t, 1)
	appendLargeDelta(t, r)
	r.Tail().ResetWithState(r.Tail().HeadState())
	pull, _ := startPrimaryDelta(t, r, req)
	r.catchupMu.Lock()
	s := r.catchupSessions[req.SessionID]
	r.catchupMu.Unlock()
	var floors []uint64
	r.cfg.OnCatchupUnpin = func() {
		floor, _ := r.cfg.WALCoord.EffectiveSafeLSN(req.ShardID)
		floors = append(floors, floor)
	}
	// the watchdog marks the session before its cleanup task runs.
	// the read still returns a full chunk with a valid hash.
	clk.AfterFunc(time.Millisecond, func() { s.markAborted(ErrCatchupStalled) })
	fs.InjectLatencySpike(time.Millisecond, 1)
	reply := r.HandleCatchupDeltaChunk(t.Context(), pull)
	require.False(t, reply.OK)
	require.Equal(t, ErrCatchupStalled.Error(), reply.ErrMsg)
	require.Equal(t, []uint64{5}, floors)
	requireDeltaReleased(t, r, 4)
}

func TestCatchupDeltaRetryDuringCanceledRead(t *testing.T) {
	r, fs, clk, req := newDeltaReplayPrimary(t, 4)
	pull, done := startPrimaryDelta(t, r, req)
	var retry CatchupDeltaChunkReqMsg
	clk.AfterFunc(time.Millisecond, func() {
		done.Abort = true
		require.True(t, r.HandleCatchupDone(done).OK)
		req.SessionID++
		retry, _ = startPrimaryDelta(t, r, req)
		require.True(t, r.HandleCatchupDeltaChunk(t.Context(), retry).EOF)
		// the first reader still owns its pin after the retry reaches EOF.
		floor, _ := r.cfg.WALCoord.EffectiveSafeLSN(req.ShardID)
		require.Equal(t, req.LocalLSN, floor)
	})
	fs.InjectLatencySpike(time.Millisecond, 1)
	require.False(t, r.HandleCatchupDeltaChunk(t.Context(), pull).OK)
	requireDeltaReleased(t, r, 4)
	require.True(t, r.HandleCatchupDeltaChunk(t.Context(), retry).EOF)
}

func TestCatchupDeltaPublishAfterUnpin(t *testing.T) {
	for _, action := range []string{"eof", "abort_eof", "cancel_eof", "abort_partial"} {
		t.Run(action, func(t *testing.T) {
			r, _, _, req := newDeltaReplayPrimary(t, 2)
			segments := 2
			if action == "abort_partial" {
				appendLargeDelta(t, r)
				segments += 3
			}
			pull, done := startPrimaryDelta(t, r, req)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			r.cfg.OnCatchupUnpin = func() {
				calls++
				if calls > 1 {
					return
				}
				// a duplicate and a gap check can arrive before the reader
				// returns from the callback that wakes WAL reclaim.
				require.False(t, r.HandleCatchupDeltaChunk(t.Context(), pull).OK)
				gap := r.HandleCatchupBlockChunk(CatchupChunkReqMsg{
					ShardID: req.ShardID, SessionID: req.SessionID, Offset: int64(done.AppliedLSN), Length: catchupGapCheckLen,
				})
				require.False(t, gap.OK)
				switch action {
				case "abort_eof", "abort_partial":
					done.Abort = true
					require.True(t, r.HandleCatchupDone(done).OK)
				case "cancel_eof":
					cancel()
				}
			}
			reply := r.HandleCatchupDeltaChunk(ctx, pull)
			if action == "eof" {
				require.True(t, reply.OK && reply.EOF, reply.ErrMsg)
				require.Equal(t, reply, r.HandleCatchupDeltaChunk(t.Context(), pull))
			} else {
				require.False(t, reply.OK)
				require.Empty(t, reply.Records)
				require.Zero(t, r.ActiveCatchupSessions())
			}
			if action == "abort_partial" {
				require.Equal(t, 2, calls)
			} else {
				require.Equal(t, 1, calls)
			}
			requireDeltaReleased(t, r, segments)
		})
	}
}

func TestCatchupDeltaStartDuringRegistration(t *testing.T) {
	r, _, _, req := newDeltaMember(t)
	pull, done := startPrimaryDelta(t, r, req)
	require.True(t, r.HandleCatchupDeltaChunk(t.Context(), pull).EOF)
	gap := r.HandleCatchupBlockChunk(CatchupChunkReqMsg{
		ShardID: req.ShardID, SessionID: req.SessionID, Offset: int64(done.AppliedLSN), Length: catchupGapCheckLen,
	})
	require.True(t, gap.OK && gap.EOF)
	// hold the pacing transfer after Done reserves the follower.
	// a retry cannot replace that reservation during registration.
	rep := r.Replicator()
	result := make(chan CatchupDoneRespMsg, 1)
	func() {
		rep.pacingMu.Lock()
		defer rep.pacingMu.Unlock()
		go func() { result <- r.HandleCatchupDone(done) }()
		require.Eventually(t, func() bool {
			r.catchupMu.Lock()
			defer r.catchupMu.Unlock()
			s := r.finishingCatchups[req.FollowerID]
			return s != nil && s.registering
		}, time.Second, time.Millisecond)
		_, err := r.registerCatchupSession(t.Context(), &primaryCatchupSession{
			sessionID: req.SessionID + 1, startOrder: r.nextCatchupStart.Add(1), followerID: req.FollowerID,
		})
		require.ErrorIs(t, err, ErrCatchupAborted)
	}()
	require.True(t, (<-result).OK)
	req.SessionID++
	next, _ := startPrimaryDelta(t, r, req)
	require.True(t, r.HandleCatchupDeltaChunk(t.Context(), next).EOF)
}
