package cluster

import (
	"context"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func startPrimaryDelta(t *testing.T, r *Replica, req CatchupStartReqMsg) (CatchupDeltaChunkReqMsg, CatchupDoneReqMsg) {
	t.Helper()
	coord := r.cfg.WALCoord
	coord.RegisterShard(req.ShardID)
	coord.UpdateCheckpoint(req.ShardID, r.store.CommittedLSN()+1)
	req.SupportsDeltaStream = true
	resp := r.HandleCatchupStart(t.Context(), req)
	require.True(t, resp.OK, resp.ErrMsg)
	require.True(t, resp.DeltaMode)
	require.True(t, resp.DeltaStream)
	require.Empty(t, resp.DeltaRecords)
	require.Empty(t, resp.ColdBlocks)
	safe, ok := coord.EffectiveSafeLSN(req.ShardID)
	require.True(t, ok)
	require.Equal(t, req.LocalLSN, safe)
	return CatchupDeltaChunkReqMsg{
		ShardID: req.ShardID, FollowerID: req.FollowerID, SessionID: resp.SessionID,
		Term: resp.Term, FromLSN: req.LocalLSN + 1, PrevPrefixHash: req.LocalPrefixHash,
	}, CatchupDoneReqMsg{
		ShardID: req.ShardID, FollowerID: req.FollowerID, SessionID: resp.SessionID, AppliedLSN: resp.SnapLSN,
	}
}

func requireDeltaReleased(t *testing.T, r *Replica, segments int) {
	t.Helper()
	coord := r.cfg.WALCoord
	safe, ok := coord.EffectiveSafeLSN(r.shardID)
	require.True(t, ok)
	require.Equal(t, r.store.CommittedLSN()+1, safe)
	// the cursor pins files separately from the shard pin.
	n, err := coord.Reclaim(0)
	require.NoError(t, err)
	require.Equal(t, segments, n)
}

func TestCatchupDeltaPrimaryScanBudget(t *testing.T) {
	const segments = minCatchupDeltaSegments + 1
	r, fs, _, req := newDeltaReplayPrimary(t, segments)
	req.SupportsDeltaStream = true
	before := fs.Stats().BytesRead
	resp := r.HandleCatchupStart(t.Context(), req)
	require.True(t, resp.OK, resp.ErrMsg)
	require.False(t, resp.DeltaMode)
	require.NotEmpty(t, resp.ColdBlocks)
	require.Equal(t, before, fs.Stats().BytesRead)

	require.Equal(t, int64(1), r.cfg.metrics.events.Snapshot(evDeltaFallbacks)[[2]string{"scan_limit"}])
	req.SessionID++
	r.cfg.WALCoord.UpdateDiskSpace(150<<30, 300<<30)
	pull, _ := startPrimaryDelta(t, r, req)
	anchorBytes := fs.Stats().BytesRead - before
	require.Positive(t, anchorBytes)
	reply := r.HandleCatchupDeltaChunk(t.Context(), pull)
	require.True(t, reply.OK, reply.ErrMsg)
	require.True(t, reply.EOF)
	require.Len(t, reply.Records, segments-1)
	// each segment has one record of the same size.  the first pull
	// must resume after the anchor or it reads that segment twice.
	require.Equal(t, segments*anchorBytes, fs.Stats().BytesRead-before)
	requireDeltaReleased(t, r, segments)
}

func appendLargeDelta(t *testing.T, r *Replica) {
	t.Helper()
	w := r.cfg.WALCoord.WAL()
	r.Tail().SetMaxBytes(16 << 20)
	for i := range 3 {
		rec := wal.Record{ShardID: r.shardID, Type: wal.RecKVOp, Term: 1, Payload: make([]byte, defaultCatchupDeltaChunkBytes/2)}
		rec.Payload[0] = byte(i + 1)
		_, err := w.Append(rec)
		require.NoError(t, err)
		st, _ := w.ShardState(r.shardID)
		rec.LSN, rec.PrefixHash = st.DurableLSN, st.PrefixHash
		require.NoError(t, r.store.ApplyReplicatedWithCommit([]wal.Record{rec}, rec.LSN))
		r.Tail().AppendAndHead(rec)
		require.NoError(t, w.SealActiveSegment())
	}
}

func TestCatchupDeltaBufferedTarget(t *testing.T) {
	for _, source := range []string{"wal_anchor", "evicted_after_start", "tail"} {
		t.Run(source, func(t *testing.T) {
			r, _, _, req := newDeltaReplayPrimary(t, 2)
			w := r.cfg.WALCoord.WAL()
			if source != "wal_anchor" {
				req.LocalTerm, req.LocalLSN, req.LocalPrefixHash = r.Tail().HeadState()
			}
			// peers can commit LSN 3 before the primary flushes its WAL.
			w.SetWALDelay(time.Second)
			rec := wal.Record{ShardID: r.shardID, Term: 1, Type: wal.RecKVOp}
			staged, err := w.AppendStaged(rec, false)
			require.NoError(t, err)
			rec.LSN, rec.PrefixHash = staged.LSN, staged.PrefixHash
			require.NoError(t, r.store.ApplyReplicatedWithCommit([]wal.Record{rec}, rec.LSN))
			r.Tail().AppendAndHead(rec)
			require.Equal(t, uint64(2), w.ShardDurableLSN(r.shardID))
			require.Equal(t, uint64(3), r.store.CommittedLSN())

			pull, _ := startPrimaryDelta(t, r, req)
			if source == "evicted_after_start" {
				r.Tail().ResetWithState(r.Tail().HeadState())
			}
			reply := r.HandleCatchupDeltaChunk(t.Context(), pull)
			require.True(t, reply.OK, reply.ErrMsg)
			require.True(t, reply.EOF)
			require.Len(t, reply.Records, int(rec.LSN-req.LocalLSN))
			require.Equal(t, rec.PrefixHash, reply.Records[len(reply.Records)-1].PrefixHash)
			if source == "tail" {
				require.Equal(t, uint64(2), w.ShardDurableLSN(r.shardID))
			} else {
				require.Equal(t, rec.LSN, w.ShardDurableLSN(r.shardID))
			}
		})
	}
}

func TestCatchupDeltaPullBeforeStartReady(t *testing.T) {
	r, fs, _, req := newDeltaReplayPrimary(t, 2)
	pull, _ := startPrimaryDelta(t, r, req)
	r.catchupMu.Lock()
	s := r.catchupSessions[req.SessionID]
	r.catchupMu.Unlock()
	s.startReady.Store(false)
	before := fs.Stats().BytesRead
	reply := r.HandleCatchupDeltaChunk(t.Context(), pull)
	require.False(t, reply.OK)
	require.Equal(t, before, fs.Stats().BytesRead)
	floor, _ := r.cfg.WALCoord.EffectiveSafeLSN(r.shardID)
	require.Equal(t, req.LocalLSN, floor)
	s.startReady.Store(true)
	require.True(t, r.HandleCatchupDeltaChunk(t.Context(), pull).EOF)
	requireDeltaReleased(t, r, 2)
}

func TestCatchupDeltaPrimaryTailEviction(t *testing.T) {
	r, fs, clk, req := newDeltaReplayPrimary(t, 1)
	appendLargeDelta(t, r)
	before := fs.Stats().BytesRead
	pull, done := startPrimaryDelta(t, r, req)
	for i := range 3 {
		clk.Advance(time.Millisecond)
		reply := r.HandleCatchupDeltaChunk(t.Context(), pull)
		require.True(t, reply.OK, reply.ErrMsg)
		require.Equal(t, i == 2, reply.EOF)
		require.Len(t, reply.Records, 1)
		rec := reply.Records[0]
		require.Equal(t, pull.FromLSN, rec.LSN)
		require.Equal(t, byte(i+1), rec.Payload[0])
		require.Equal(t, wal.NextPrefixHash(pull.PrevPrefixHash, rec.Term, rec.LSN, rec.Type, rec.Payload), rec.PrefixHash)
		read := fs.Stats().BytesRead
		if i == 0 {
			require.Equal(t, before, read)
			r.Tail().SetMaxBytes(1)
			_, ok := r.Tail().Range(rec.LSN+1, 1)
			require.False(t, ok)
		} else {
			require.Greater(t, read, before)
		}
		require.Equal(t, reply, r.HandleCatchupDeltaChunk(t.Context(), pull))
		require.Equal(t, read, fs.Stats().BytesRead)
		pull.FromLSN, pull.PrevPrefixHash = rec.LSN+1, rec.PrefixHash
	}
	events := &r.cfg.metrics.events
	require.Equal(t, int64(1), events.Snapshot(evDeltaChunks)[[2]string{"tail"}])
	require.Equal(t, int64(2), events.Snapshot(evDeltaChunks)[[2]string{"wal"}])
	require.Equal(t, int64(6<<20), events.Snapshot(evDeltaBytes)[[2]string{"payload"}])
	require.Equal(t, fs.Stats().BytesRead-before, events.Snapshot(evDeltaBytes)[[2]string{"wal_read"}])
	require.Equal(t, int64(3000), events.Snapshot(evDeltaPinTime)[[2]string{}])
	require.Equal(t, done.AppliedLSN+1, pull.FromLSN)
	require.False(t, r.HandleCatchupDeltaChunk(t.Context(), pull).OK)
	requireDeltaReleased(t, r, 4)
}

func TestCatchupDeltaPrimaryRejectInvalidPull(t *testing.T) {
	r, fs, _, req := newDeltaReplayPrimary(t, 4)
	pull, _ := startPrimaryDelta(t, r, req)
	before := fs.Stats().BytesRead
	for _, mutate := range []func(*CatchupDeltaChunkReqMsg){
		func(p *CatchupDeltaChunkReqMsg) { p.Term++ },
		func(p *CatchupDeltaChunkReqMsg) { p.FromLSN++ },
		func(p *CatchupDeltaChunkReqMsg) { p.PrevPrefixHash++ },
		func(p *CatchupDeltaChunkReqMsg) { p.FollowerID = "n1" },
		func(p *CatchupDeltaChunkReqMsg) { p.SessionID++ },
		func(p *CatchupDeltaChunkReqMsg) { p.ShardID++ },
	} {
		bad := pull
		mutate(&bad)
		reply := r.HandleCatchupDeltaChunk(t.Context(), bad)
		require.False(t, reply.OK, "%+v", bad)
		require.Empty(t, reply.Records)
		require.Equal(t, before, fs.Stats().BytesRead)
	}
	reply := r.HandleCatchupDeltaChunk(t.Context(), pull)
	require.True(t, reply.OK, reply.ErrMsg)
	require.True(t, reply.EOF)
	require.Len(t, reply.Records, 3)
	requireDeltaReleased(t, r, 4)
}

func TestCatchupDeltaPrimaryCancelDuringRead(t *testing.T) {
	for _, action := range []string{"rpc", "abort", "watchdog"} {
		t.Run(action, func(t *testing.T) {
			r, fs, clk, req := newDeltaReplayPrimary(t, 4)
			pull, done := startPrimaryDelta(t, r, req)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			delay := time.Millisecond
			switch action {
			case "rpc":
				clk.AfterFunc(delay, cancel)
			case "abort":
				clk.AfterFunc(delay, func() {
					done.Abort = true
					require.True(t, r.HandleCatchupDone(done).OK)
					safe, _ := r.cfg.WALCoord.EffectiveSafeLSN(req.ShardID)
					require.Equal(t, req.LocalLSN, safe)
				})
			case "watchdog":
				delay = defaultCatchupStallTimeout + time.Millisecond
			}
			// the clock advances in the first header read.  the session
			// can end while the cursor still owns the file.
			fs.InjectLatencySpike(delay, 1)
			before := fs.Stats().BytesRead
			reply := r.HandleCatchupDeltaChunk(ctx, pull)
			require.False(t, reply.OK)
			require.Empty(t, reply.Records)
			require.Greater(t, fs.Stats().BytesRead, before)
			if action == "rpc" {
				require.Equal(t, int64(wal.BatchHeaderSize), fs.Stats().BytesRead-before)
			}
			require.Zero(t, r.ActiveCatchupSessions())
			requireDeltaReleased(t, r, 4)
		})
	}
}

func TestCatchupDeltaPrimaryRejectEarlyDone(t *testing.T) {
	for _, action := range []string{"before_eof", "skipped_gap", "short_apply", "reset_after_gap", "complete"} {
		t.Run(action, func(t *testing.T) {
			r, _, _, req := newDeltaReplayPrimary(t, 4)
			require.NoError(t, r.ApplyTable(t.Context(), makePrimaryTable(req.ShardID, "n3", []string{"n3", "n0"}, []string{"n3"}, 1, 2)))
			pull, done := startPrimaryDelta(t, r, req)
			if action != "before_eof" {
				require.True(t, r.HandleCatchupDeltaChunk(t.Context(), pull).EOF)
			}
			if action != "skipped_gap" {
				gap := r.HandleCatchupBlockChunk(CatchupChunkReqMsg{
					ShardID: req.ShardID, SessionID: done.SessionID, Offset: int64(done.AppliedLSN), Length: catchupGapCheckLen,
				})
				require.Equal(t, action != "before_eof", gap.OK, gap.ErrMsg)
				require.Equal(t, action != "before_eof", gap.EOF)
			}
			switch action {
			case "short_apply":
				done.AppliedLSN--
			case "reset_after_gap":
				term, lsn, hash := r.Tail().HeadState()
				require.NoError(t, r.cfg.WALCoord.WAL().AppendShardReset(req.ShardID, term, lsn, hash))
			}
			reply := r.HandleCatchupDone(done)
			require.Equal(t, action == "complete", reply.OK, reply.ErrMsg)
			require.Zero(t, r.ActiveCatchupSessions())
			requireDeltaReleased(t, r, 4)
		})
	}
}

func TestCatchupDeltaPrimaryInvalidate(t *testing.T) {
	for _, action := range []string{"reset", "truncate", "step_down"} {
		t.Run(action, func(t *testing.T) {
			r, _, _, req := newDeltaReplayPrimary(t, 1)
			appendLargeDelta(t, r)
			term, lsn, hash := r.Tail().HeadState()
			r.Tail().ResetWithState(term, lsn, hash)
			pull, _ := startPrimaryDelta(t, r, req)
			reply := r.HandleCatchupDeltaChunk(t.Context(), pull)
			require.True(t, reply.OK, reply.ErrMsg)
			require.False(t, reply.EOF)
			w := r.cfg.WALCoord.WAL()
			switch action {
			case "reset":
				require.NoError(t, w.AppendShardReset(req.ShardID, term, lsn, hash))
			case "truncate":
				require.NoError(t, w.AppendShardTruncate(req.ShardID, term, lsn, hash))
			case "step_down":
				require.NoError(t, r.ApplyTable(t.Context(), makePrimaryTable(req.ShardID, "n0", []string{"n0", "n3"}, []string{"n0", "n3"}, 2, 2)))
				require.Zero(t, r.ActiveCatchupSessions())
			}
			// a retry must not return the cached records after the WAL changed.
			retry := r.HandleCatchupDeltaChunk(t.Context(), pull)
			require.False(t, retry.OK)
			require.Empty(t, retry.Records)
			require.Zero(t, r.ActiveCatchupSessions())
			requireDeltaReleased(t, r, 4)
		})
	}
}

func TestCatchupDeltaPrimaryDuplicateDoesNotExtendPin(t *testing.T) {
	r, _, clk, req := newDeltaReplayPrimary(t, 1)
	appendLargeDelta(t, r)
	pull, _ := startPrimaryDelta(t, r, req)
	delay := defaultCatchupStallTimeout / 2
	clk.Advance(delay)
	reply := r.HandleCatchupDeltaChunk(t.Context(), pull)
	require.True(t, reply.OK, reply.ErrMsg)
	require.False(t, reply.EOF)
	clk.Advance(delay)
	require.Equal(t, reply, r.HandleCatchupDeltaChunk(t.Context(), pull))
	clk.Advance(delay)
	require.False(t, r.HandleCatchupDeltaChunk(t.Context(), pull).OK)
	require.Eventually(t, func() bool {
		safe, _ := r.cfg.WALCoord.EffectiveSafeLSN(req.ShardID)
		return r.ActiveCatchupSessions() == 0 && safe == r.store.CommittedLSN()+1
	}, time.Second, time.Millisecond)
	requireDeltaReleased(t, r, 4)
}

func TestCatchupDeltaPrimaryInvalidAnchor(t *testing.T) {
	for _, action := range []string{"term", "hash", "reset"} {
		t.Run(action, func(t *testing.T) {
			r, _, _, req := newDeltaReplayPrimary(t, 4)
			coord := r.cfg.WALCoord
			coord.RegisterShard(req.ShardID)
			coord.UpdateCheckpoint(req.ShardID, r.store.CommittedLSN()+1)
			req.SupportsDeltaStream = true
			switch action {
			case "term":
				req.LocalTerm++
			case "hash":
				req.LocalPrefixHash++
			case "reset":
				term, lsn, hash := r.Tail().HeadState()
				require.NoError(t, coord.WAL().AppendShardReset(req.ShardID, term, lsn, hash))
			}
			resp := r.HandleCatchupStart(t.Context(), req)
			require.True(t, resp.OK, resp.ErrMsg)
			require.False(t, resp.DeltaMode)
			require.False(t, resp.DeltaStream)
			require.NotEmpty(t, resp.ColdBlocks)
			requireDeltaReleased(t, r, 4)
		})
	}
}

func TestCatchupDeltaPrimaryRequiresSnapshot(t *testing.T) {
	for _, action := range []string{"scan_limit", "target_hash"} {
		t.Run(action, func(t *testing.T) {
			segments := 4
			if action == "scan_limit" {
				segments = minCatchupDeltaSegments + 2
			}
			r, fs, _, req := newDeltaReplayPrimary(t, segments)
			if action == "scan_limit" {
				// start with a matching tail so admission does not need a scan.
				r.Tail().ResetWithState(req.LocalTerm, req.LocalLSN, req.LocalPrefixHash)
				require.NoError(t, r.cfg.WALCoord.WAL().ReplayShard(req.ShardID, req.LocalLSN+1, func(rec wal.Record) error {
					r.Tail().AppendAndHead(rec)
					return nil
				}))
			} else {
				term, lsn, hash := r.Tail().HeadState()
				r.Tail().ResetWithState(term, lsn, hash^1)
			}
			pull, _ := startPrimaryDelta(t, r, req)
			r.Tail().SetMaxBytes(1)
			before := fs.Stats().BytesRead
			reply := r.HandleCatchupDeltaChunk(t.Context(), pull)
			require.False(t, reply.OK)
			require.True(t, reply.NeedSnapshot, reply.ErrMsg)
			require.Empty(t, reply.Records)
			if action == "scan_limit" {
				require.Equal(t, before, fs.Stats().BytesRead)
			}
			require.Zero(t, r.ActiveCatchupSessions())
			requireDeltaReleased(t, r, segments)
		})
	}
}

func TestCatchupDeltaByteLimits(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		recordBytes, priorBytes int
		ok                      bool
	}{
		{"single_large_record", maxCatchupDeltaChunkBytes, 0, true},
		{"record_too_large", maxCatchupDeltaChunkBytes + 1, 0, false},
		{"session_exact", 64, defaultMaxCatchupStreamDeltaBytes - 64, true},
		{"session_over", 65, defaultMaxCatchupStreamDeltaBytes - 64, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tail := NewTail(2*maxCatchupDeltaChunkBytes, 4)
			tail.ResetWithState(1, 1, 42)
			rec := wal.Record{ShardID: 1, LSN: 2, Term: 1, Type: wal.RecKVOp, Payload: make([]byte, tc.recordBytes-replRecordHeaderBytes)}
			rec.PrefixHash = wal.NextPrefixHash(42, rec.Term, rec.LSN, rec.Type, rec.Payload)
			tail.Append(rec)
			d := catchupDeltaStream{lastLSN: 1, lastHash: 42, lastTerm: 1, bytes: tc.priorBytes}
			records, err := d.read(t.Context(), tail, 1, 2, rec.PrefixHash)
			if tc.ok {
				require.NoError(t, err)
				require.Len(t, records, 1)
				require.Equal(t, tc.priorBytes+tc.recordBytes, d.bytes)
			} else {
				require.ErrorIs(t, err, errCatchupDeltaUnavailable)
				require.Empty(t, records)
			}
		})
	}
}

func TestCatchupDeltaReclaimBetweenPulls(t *testing.T) {
	for _, source := range []string{"tail", "wal"} {
		t.Run(source, func(t *testing.T) {
			r, fs, _, req := newDeltaReplayPrimary(t, 1)
			appendLargeDelta(t, r)
			tail := r.Tail()
			if source == "wal" {
				tail.ResetWithState(tail.HeadState())
			}
			pull, _ := startPrimaryDelta(t, r, req)
			coord := r.cfg.WALCoord
			for want := uint64(2); want <= 4; want++ {
				reply := r.HandleCatchupDeltaChunk(t.Context(), pull)
				require.True(t, reply.OK, reply.ErrMsg)
				require.Equal(t, want == 4, reply.EOF)
				require.Len(t, reply.Records, 1)
				require.Equal(t, want, reply.Records[0].LSN)
				safe, ok := coord.EffectiveSafeLSN(req.ShardID)
				require.True(t, ok)
				require.Equal(t, want+1, safe)
				removed, err := coord.Reclaim(0)
				require.NoError(t, err)
				if want == 2 {
					require.Equal(t, 2, removed)
					tail.SetMaxBytes(1)
				} else {
					require.Equal(t, 1, removed)
				}
				// the follower can lose the reply even after the WAL file
				// that held this record has been removed.
				before := fs.Stats().BytesRead
				require.Equal(t, reply, r.HandleCatchupDeltaChunk(t.Context(), pull))
				require.Equal(t, before, fs.Stats().BytesRead)
				pull.FromLSN, pull.PrevPrefixHash = want+1, reply.Records[0].PrefixHash
			}
		})
	}
}

func TestCatchupDeltaSlowAnchorScan(t *testing.T) {
	r, _, _, _, fs := newDeltaTracePair(t)
	req := CatchupStartReqMsg{
		ShardID: r.shardID, FollowerID: "f", FollowerAddr: "f", SessionID: 11,
		LocalLSN: 2, SupportsDeltaStream: true,
	}
	require.NoError(t, r.cfg.WALCoord.WAL().ReplayShard(r.shardID, req.LocalLSN, func(rec wal.Record) error {
		if rec.LSN == req.LocalLSN {
			req.LocalTerm, req.LocalPrefixHash = rec.Term, rec.PrefixHash
		}
		return nil
	}))
	require.NotZero(t, req.LocalPrefixHash)
	r.Tail().ResetWithState(r.Tail().HeadState())
	// the first batch uses the scan time before the reader reaches LSN 2.
	before := fs.Stats().BytesRead
	fs.InjectLatencySpike(r.catchupRPCTimeout()/2+time.Millisecond, 1)
	resp := r.HandleCatchupStart(t.Context(), req)
	require.True(t, resp.OK, resp.ErrMsg)
	require.False(t, resp.DeltaMode)
	require.Greater(t, fs.Stats().BytesRead, before)
	requireDeltaReleased(t, r, 1)
}

func TestCatchupDeltaSlowScanReturnsPartialChunk(t *testing.T) {
	r, fs, _, req := newDeltaReplayPrimary(t, 4)
	before := fs.Stats().BytesRead
	pull, _ := startPrimaryDelta(t, r, req)
	anchorBytes := fs.Stats().BytesRead - before
	fs.InjectLatencySpike(r.catchupRPCTimeout()/2+time.Millisecond, 1)
	first := r.HandleCatchupDeltaChunk(t.Context(), pull)
	require.True(t, first.OK, first.ErrMsg)
	require.False(t, first.EOF)
	require.Len(t, first.Records, 1)
	require.Equal(t, uint64(2), first.Records[0].LSN)
	require.Equal(t, 2*anchorBytes, fs.Stats().BytesRead-before)

	pull.FromLSN, pull.PrevPrefixHash = 3, first.Records[0].PrefixHash
	last := r.HandleCatchupDeltaChunk(t.Context(), pull)
	require.True(t, last.OK, last.ErrMsg)
	require.True(t, last.EOF)
	require.Len(t, last.Records, 2)
	require.Equal(t, uint64(3), last.Records[0].LSN)
	require.Equal(t, 4*anchorBytes, fs.Stats().BytesRead-before)
	requireDeltaReleased(t, r, 4)
}

func TestCatchupDeltaTailAfterReclaim(t *testing.T) {
	r, _, _, req := newDeltaReplayPrimary(t, 1)
	appendLargeDelta(t, r)
	coord := r.cfg.WALCoord
	coord.RegisterShard(req.ShardID)
	coord.UpdateCheckpoint(req.ShardID, r.store.CommittedLSN()+1)
	removed, err := coord.Reclaim(0)
	require.NoError(t, err)
	require.Equal(t, 4, removed)

	// the tail still has the anchor and the next chunk.  a new pin
	// cannot restore the files that held the rest of the records.
	pull, _ := startPrimaryDelta(t, r, req)
	first := r.HandleCatchupDeltaChunk(t.Context(), pull)
	require.True(t, first.OK, first.ErrMsg)
	require.Len(t, first.Records, 1)
	r.Tail().ResetWithState(r.Tail().HeadState())
	pull.FromLSN, pull.PrevPrefixHash = first.Records[0].LSN+1, first.Records[0].PrefixHash
	next := r.HandleCatchupDeltaChunk(t.Context(), pull)
	require.False(t, next.OK)
	require.True(t, next.NeedSnapshot)
	require.Zero(t, r.ActiveCatchupSessions())
	requireDeltaReleased(t, r, 0)
}
