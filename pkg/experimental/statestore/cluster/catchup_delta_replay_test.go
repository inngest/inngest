package cluster

import (
	"context"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func newDeltaReplayPrimary(t *testing.T, segments int) (*Replica, *sim.SimFS, *sim.SimClock, CatchupStartReqMsg) {
	t.Helper()
	const shardID = 32
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	fs := sim.NewSimFS(sim.NewRand(32))
	fs.SetClock(clk)
	w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	t.Cleanup(func() { require.NoError(t, coord.Close()) })
	store := newMockBoundShardStore(shardID)
	req := CatchupStartReqMsg{ShardID: shardID, FollowerID: "n0", SessionID: 11, LocalTerm: 1, LocalLSN: 1}
	for i := range segments {
		_, err := w.Append(wal.Record{ShardID: shardID, Type: wal.RecKVOp, Term: 1})
		require.NoError(t, err)
		st, _ := w.ShardState(shardID)
		require.NoError(t, store.ApplyReplicated([]wal.Record{{ShardID: shardID, Type: wal.RecKVOp, Term: 1, LSN: st.DurableLSN, PrefixHash: st.PrefixHash}}))
		if i == 0 {
			req.LocalPrefixHash = st.PrefixHash
		}
		require.NoError(t, w.SealActiveSegment())
	}
	r, err := NewReplica(ReplicaConfig{
		ShardID: shardID, Kind: ShardKindKV, NodeID: "n3", BootID: "boot-n3", SelfAddr: "n3",
		Clock: clk, Transport: NewMemTransport(clk), Store: store, WALCoord: coord, metrics: &nodeMetrics{},
		ResolveAddr: func(id string) string { return id },
	})
	require.NoError(t, err)
	t.Cleanup(r.Stop)
	require.NoError(t, r.ApplyTable(context.Background(), makePrimaryTable(shardID, "n3", []string{"n3"}, []string{"n3"}, 1, 1)))

	// the tail has lost the follower's anchor.  only the shared WAL
	// can supply the missing records.
	st, _ := w.ShardState(shardID)
	r.Tail().ResetWithState(st.LastTerm, st.DurableLSN, st.PrefixHash)
	return r, fs, clk, req
}

func TestCatchupDeltaScanBudget(t *testing.T) {
	r, fs, _, req := newDeltaReplayPrimary(t, minCatchupDeltaSegments+1)
	before := fs.Stats().BytesRead
	resp := r.HandleCatchupStart(context.Background(), req)
	require.True(t, resp.OK, resp.ErrMsg)
	require.False(t, resp.DeltaMode)
	require.NotEmpty(t, resp.ColdBlocks)
	require.Equal(t, before, fs.Stats().BytesRead)

	// advancing the anchor by one segment brings the scan to the limit.
	req.SessionID++
	req.LocalLSN++
	req.LocalPrefixHash = wal.NextPrefixHash(req.LocalPrefixHash, 1, req.LocalLSN, wal.RecKVOp, nil)
	resp = r.HandleCatchupStart(context.Background(), req)
	require.True(t, resp.OK, resp.ErrMsg)
	require.True(t, resp.DeltaMode)
	require.Len(t, resp.DeltaRecords, minCatchupDeltaSegments-1)
	require.Greater(t, fs.Stats().BytesRead, before)
	require.Equal(t, 1, r.ActiveCatchupSessions())
}

func TestCatchupDeltaScanBudgetWithDiskSpace(t *testing.T) {
	r, fs, _, req := newDeltaReplayPrimary(t, maxCatchupDeltaSegments+1)
	coord := r.cfg.WALCoord
	fs.SetCapacityLimit(200 << 30)
	before := fs.Stats().BytesRead
	resp := r.HandleCatchupStart(t.Context(), req)
	require.True(t, resp.OK, resp.ErrMsg)
	require.False(t, resp.DeltaMode)
	require.Equal(t, before, fs.Stats().BytesRead)

	req.SessionID++
	req.LocalLSN++
	req.LocalPrefixHash = wal.NextPrefixHash(req.LocalPrefixHash, 1, req.LocalLSN, wal.RecKVOp, nil)
	resp = r.HandleCatchupStart(t.Context(), req)
	require.True(t, resp.OK, resp.ErrMsg)
	require.True(t, resp.DeltaMode)
	require.Len(t, resp.DeltaRecords, maxCatchupDeltaSegments-1)
	require.Greater(t, fs.Stats().BytesRead, before)
	vol, _ := coord.DiskSpaceByVolume()
	require.False(t, vol.Known)

	// the cached WAL sample takes precedence over the direct probe.
	// even with 150 GiB free, this volume has crossed the reject threshold.
	require.True(t, coord.UpdateDiskSpace(150<<30, 2000<<30))
	req.SessionID++
	before = fs.Stats().BytesRead
	resp = r.HandleCatchupStart(t.Context(), req)
	require.True(t, resp.OK, resp.ErrMsg)
	require.False(t, resp.DeltaMode)
	require.Equal(t, before, fs.Stats().BytesRead)
}

func TestCatchupDeltaReplayLimits(t *testing.T) {
	for _, tc := range []struct {
		name         string
		segmentBytes int64
		freeBytes    uint64
		want         wal.ReplayLimits
	}{
		{"unknown", 16 << 20, 0, wal.ReplayLimits{MaxSegments: 32, MaxBytes: 2 << 30}},
		{"low", 64 << 20, 10 << 30, wal.ReplayLimits{MaxSegments: 32, MaxBytes: 2 << 30}},
		{"default", 64 << 20, 40 << 30, wal.ReplayLimits{MaxSegments: 64, MaxBytes: 4 << 30}},
		{"small", 32 << 20, 40 << 30, wal.ReplayLimits{MaxSegments: 128, MaxBytes: 4 << 30}},
		{"tiny", 1024, 200 << 30, wal.ReplayLimits{MaxSegments: 192, MaxBytes: 12 << 30}},
		{"large", 256 << 20, 40 << 30, wal.ReplayLimits{MaxSegments: 32, MaxBytes: 4 << 30}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := sim.NewSimFS(sim.NewRand(32))
			w, err := wal.Open(fs, wal.WithSegmentBytes(tc.segmentBytes))
			require.NoError(t, err)
			coord := wal.NewNodeWALCoordinator(w, sim.NewSimClock(time.Unix(1, 0)))
			t.Cleanup(func() { require.NoError(t, coord.Close()) })
			if tc.freeBytes > 0 {
				coord.UpdateDiskSpace(tc.freeBytes, 2*tc.freeBytes)
			}
			require.Equal(t, tc.want, catchupDeltaReplayLimits(coord))
		})
	}
}

func TestCatchupDeltaReplayCanceled(t *testing.T) {
	for _, action := range []string{"rpc", "retry"} {
		t.Run(action, func(t *testing.T) {
			r, fs, clk, req := newDeltaReplayPrimary(t, 4)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			w := r.cfg.WALCoord.WAL()
			safe := func(uint32) uint64 { return 100 }
			before := fs.Stats().BytesRead

			// the clock fires inside the first header read while all
			// four segments are pinned.  the caller can time out here.
			fs.InjectLatencySpike(time.Millisecond, 1)
			clk.AfterFunc(time.Millisecond, func() {
				n, err := w.Reclaim(safe, 0)
				require.NoError(t, err)
				require.Zero(t, n)
				if action == "rpc" {
					cancel()
					return
				}
				retry := req
				retry.SessionID++
				retry.LocalTerm, retry.LocalLSN, retry.LocalPrefixHash = r.Tail().HeadState()
				other := retry
				other.FollowerID = "n1"
				other.SessionID++
				require.True(t, r.HandleCatchupStart(ctx, other).OK)
				require.Equal(t, 2, r.ActiveCatchupSessions())
				require.True(t, r.HandleCatchupStart(ctx, retry).OK)
			})
			resp := r.HandleCatchupStart(ctx, req)
			require.False(t, resp.OK)
			require.Equal(t, int64(wal.BatchHeaderSize), fs.Stats().BytesRead-before)
			require.Zero(t, r.store.(*mockBoundShardStore).nextPinID)
			n, err := w.Reclaim(safe, 0)
			require.NoError(t, err)
			require.Equal(t, 4, n)
			if action == "rpc" {
				require.Zero(t, r.ActiveCatchupSessions())
			} else {
				require.NoError(t, ctx.Err())
				require.Equal(t, 2, r.ActiveCatchupSessions())
				require.Equal(t, 2, r.Tail().Stats().Subscribers)
			}
		})
	}
}

func TestCatchupLateStartPreservesRetry(t *testing.T) {
	r, _, _, req := newDeltaReplayPrimary(t, 4)
	ctx := context.Background()
	// the first handler has entered HandleCatchupStart but has not
	// registered yet.  the retry takes the lock first.
	late := &primaryCatchupSession{
		startOrder: r.nextCatchupStart.Add(1),
		sessionID:  req.SessionID,
		followerID: req.FollowerID,
	}
	req.SessionID++
	req.NeedsFullSnapshot = true
	resp := r.HandleCatchupStart(ctx, req)
	require.True(t, resp.OK, resp.ErrMsg)

	_, err := r.registerCatchupSession(ctx, late)
	require.ErrorIs(t, err, ErrCatchupAborted)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	late.startOrder = r.nextCatchupStart.Add(1)
	_, err = r.registerCatchupSession(canceled, late)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, r.ActiveCatchupSessions())
	chunk := r.HandleCatchupBlockChunk(CatchupChunkReqMsg{
		ShardID: req.ShardID, SessionID: req.SessionID, Filename: "kv.snap", Length: 1024,
	})
	require.True(t, chunk.OK, chunk.ErrMsg)
}

type canceledSnapshotScan struct {
	FileSnapshotStore
	coord  *wal.NodeWALCoordinator
	sid    uint32
	cancel context.CancelFunc
}

func (s canceledSnapshotScan) PinSnapshotWithHandleContext(ctx context.Context, _ uint64) (uint64, uint64, []SnapshotFile, func(), error) {
	unpin := s.coord.PinShard(s.sid, 1)
	defer unpin()
	s.cancel()
	return 0, 0, nil, nil, &shard.WALPinReleasedError{Err: ctx.Err()}
}

func TestCatchupCanceledSnapshotScanWakesReclaim(t *testing.T) {
	r, _, _, req := newDeltaReplayPrimary(t, 2)
	req.NeedsFullSnapshot = true
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	coord := r.cfg.WALCoord
	coord.RegisterShard(req.ShardID)
	coord.UpdateCheckpoint(req.ShardID, 3)
	r.snap = canceledSnapshotScan{r.snap, coord, req.ShardID, cancel}
	var floors []uint64
	r.cfg.OnCatchupUnpin = func() {
		floor, _ := coord.EffectiveSafeLSN(req.ShardID)
		floors = append(floors, floor)
	}

	resp := r.HandleCatchupStart(ctx, req)
	require.False(t, resp.OK)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.Equal(t, []uint64{3}, floors)
	require.Zero(t, r.ActiveCatchupSessions())
	require.Zero(t, r.Tail().Stats().Subscribers)
}

func TestCatchupCanceledDuringSnapshotPin(t *testing.T) {
	r, _, _, req := newDeltaReplayPrimary(t, minCatchupDeltaSegments+1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := r.store.(*mockBoundShardStore)
	store.nextPinFiles = func(_ uint64, lsn uint64) (uint64, map[string][]byte) {
		cancel()
		return lsn, map[string][]byte{"kv.snap": []byte("snapshot")}
	}
	resp := r.HandleCatchupStart(ctx, req)
	require.False(t, resp.OK)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.Empty(t, store.pinData)
	require.Zero(t, r.ActiveCatchupSessions())
	require.Zero(t, r.Tail().Stats().Subscribers)
}

func TestCatchupOverflowDuringSnapshotPin(t *testing.T) {
	r, _, _, req := newDeltaReplayPrimary(t, 2)
	req.NeedsFullSnapshot = true
	store := r.store.(*mockBoundShardStore)
	store.nextPinFiles = func(_ uint64, lsn uint64) (uint64, map[string][]byte) {
		r.abortCatchupSession(req.SessionID, errCatchupLiveOverflow)
		return lsn, map[string][]byte{"kv.snap": []byte("snapshot")}
	}
	resp := r.HandleCatchupStart(context.Background(), req)
	require.False(t, resp.OK)
	require.Contains(t, resp.ErrMsg, errCatchupLiveOverflow.Error())
	require.Empty(t, store.pinData)
	require.Zero(t, r.ActiveCatchupSessions())
	require.Zero(t, r.Tail().Stats().Subscribers)
}

func TestCatchupDeltaAnchorMismatchStopsReplay(t *testing.T) {
	r, fs, _, req := newDeltaReplayPrimary(t, 4)
	w := r.cfg.WALCoord.WAL()
	before := fs.Stats().BytesRead
	require.NoError(t, w.ReplayShardRange(req.ShardID, 1, 1, func(wal.Record) error { return nil }))
	anchorBytes := fs.Stats().BytesRead - before
	require.Positive(t, anchorBytes)

	before = fs.Stats().BytesRead
	req.LocalPrefixHash ^= 1
	resp := r.HandleCatchupStart(context.Background(), req)
	require.True(t, resp.OK, resp.ErrMsg)
	require.False(t, resp.DeltaMode)
	require.Equal(t, anchorBytes, fs.Stats().BytesRead-before)
}

type failedSnapshotStart struct{ FileSnapshotStore }

func (failedSnapshotStart) PinSnapshotWithHandle(uint64) (uint64, uint64, []SnapshotFile, func(), error) {
	return 0, 0, nil, nil, context.Canceled
}

func TestCatchupCanceledBeforePinDoesNotWakeReclaim(t *testing.T) {
	r, _, _, req := newDeltaReplayPrimary(t, 2)
	req.NeedsFullSnapshot = true
	r.snap = failedSnapshotStart{r.snap}
	r.cfg.OnCatchupUnpin = func() { t.Error("unexpected unpin before snapshot acquired a pin") }
	resp := r.HandleCatchupStart(t.Context(), req)
	require.False(t, resp.OK)
	require.Zero(t, r.ActiveCatchupSessions())
	require.Zero(t, r.Tail().Stats().Subscribers)
}

type overflowSnapshotScan struct {
	FileSnapshotStore
	coord      *wal.NodeWALCoordinator
	sid        uint32
	onPinStart func()
}

func (s overflowSnapshotScan) PinSnapshotWithHandleContext(_ context.Context, _ uint64) (uint64, uint64, []SnapshotFile, func(), error) {
	unpin := s.coord.PinShard(s.sid, 1)
	defer unpin()
	s.onPinStart()
	return 0, 0, nil, nil, &shard.WALPinReleasedError{Err: context.Canceled}
}

func TestCatchupOverflowDuringSnapshotPinContext(t *testing.T) {
	for _, mode := range []string{"tail_overflow", "aborted_overflow"} {
		t.Run(mode, func(t *testing.T) {
			r, _, _, req := newDeltaReplayPrimary(t, 2)
			if mode == "tail_overflow" {
				r.tail.mu.Lock()
				r.tail.subscriberMaxBytes = 1
				r.tail.mu.Unlock()
			}
			req.NeedsFullSnapshot = true
			coord := r.cfg.WALCoord
			coord.RegisterShard(req.ShardID)
			coord.UpdateCheckpoint(req.ShardID, 3)

			var floors []uint64
			r.cfg.OnCatchupUnpin = func() {
				floor, _ := coord.EffectiveSafeLSN(req.ShardID)
				floors = append(floors, floor)
			}
			r.snap = overflowSnapshotScan{
				FileSnapshotStore: r.snap,
				coord:             coord,
				sid:               req.ShardID,
				onPinStart: func() {
					if mode == "aborted_overflow" {
						r.abortCatchupSession(req.SessionID, errCatchupLiveOverflow)
						return
					}
					nextLSN := r.Tail().MaxLSN() + 1
					for i := range uint64(4) {
						r.Tail().AppendAndHead(wal.Record{
							ShardID: req.ShardID,
							Type:    wal.RecKVOp,
							Term:    1,
							LSN:     nextLSN + i,
						})
					}
				},
			}

			resp := r.HandleCatchupStart(t.Context(), req)
			require.False(t, resp.OK)
			require.Equal(t, errCatchupLiveOverflow.Error(), resp.ErrMsg)
			require.Equal(t, []uint64{3}, floors, "OnCatchupUnpin must still wake reclaim on WALPinReleasedError")
			r.catchupMu.Lock()
			recordedOverflow := r.wasSessionOverflowedLocked(req.SessionID)
			r.catchupMu.Unlock()
			require.True(t, recordedOverflow, "live tail overflow during PinSnapshotWithHandleContext must be recorded")
			require.Zero(t, r.ActiveCatchupSessions())
			require.Zero(t, r.Tail().Stats().Subscribers)
		})
	}
}
