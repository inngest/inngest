package cluster

import (
	"context"
	"os/exec"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

type deltaTraceStore struct {
	*mockBoundShardStore
	beforeCommit func(uint64)
	afterApply   func()
	deferApply   bool
}

func (s *deltaTraceStore) ApplyReplicatedWithCommit(records []wal.Record, committed uint64) error {
	if len(records) != 0 && s.beforeCommit != nil {
		s.beforeCommit(committed)
	}
	applied := s.AppliedLSN()
	err := s.mockBoundShardStore.ApplyReplicatedWithCommit(records, committed)
	if s.deferApply {
		s.mu.Lock()
		s.appliedLSN = applied
		s.mu.Unlock()
	}
	if err == nil && len(records) != 0 && s.afterApply != nil {
		s.afterApply()
	}
	return err
}

// each record after the anchor fills one chunk.  this makes each model
// position equal to the observed LSN minus one.
func newDeltaTracePair(t *testing.T) (*Replica, *Replica, *deltaTraceStore, *MemTransport, *sim.SimFS) {
	t.Helper()
	const sid = 11
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	mt := NewMemTransport(clk)
	fs := sim.NewSimFS(sim.NewRand(1))
	fs.SetClock(clk)
	w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	t.Cleanup(func() { require.NoError(t, coord.Close()) })
	coord.RegisterShard(sid)
	pStore := newMockBoundShardStore(sid)
	fStore := &deltaTraceStore{mockBoundShardStore: newMockBoundShardStore(sid)}
	for i := range 4 {
		rec := wal.Record{ShardID: sid, Type: wal.RecKVOp, Term: 1}
		if i > 0 {
			rec.Payload = make([]byte, defaultCatchupDeltaChunkBytes/2)
			rec.Payload[0] = byte(i)
		}
		_, err := w.Append(rec)
		require.NoError(t, err)
		st, _ := w.ShardState(sid)
		rec.LSN, rec.PrefixHash = st.DurableLSN, st.PrefixHash
		require.NoError(t, pStore.ApplyReplicated([]wal.Record{rec}))
		if i == 0 {
			require.NoError(t, fStore.ApplyReplicated([]wal.Record{rec}))
		}
	}
	require.NoError(t, w.SealActiveSegment())
	coord.UpdateCheckpoint(sid, pStore.CommittedLSN()+1)
	table := makePrimaryTable(sid, "p", []string{"p", "f"}, []string{"p"}, 1, 1)
	newReplica := func(id string, store shardStore, c *wal.NodeWALCoordinator) *Replica {
		r, err := NewReplica(ReplicaConfig{
			ShardID: sid, Kind: ShardKindKV, NodeID: id, BootID: "boot-" + id, SelfAddr: id,
			Clock: clk, Transport: mt, Store: store, WALCoord: c,
			ResolveAddr: func(id string) string { return id },
		})
		require.NoError(t, err)
		t.Cleanup(r.Stop)
		require.NoError(t, r.ApplyTable(t.Context(), table))
		return r
	}
	primary := newReplica("p", pStore, coord)
	follower := newReplica("f", fStore, nil)
	mt.Register("f", func(ctx context.Context, id uint8, payload []byte) (uint8, []byte, error) {
		// only catchup can advance the follower during a trace.
		if id == MsgReplBatch {
			return 0, nil, ErrPeerUnavailable
		}
		return follower.HandleRPC(ctx, id, payload)
	})
	return primary, follower, fStore, mt, fs
}

func TestCatchupDeltaConform(t *testing.T) {
	bin := lookupEverystateBinary(t)
	for _, scenario := range []string{"evict_and_lose_eof", "abort_and_retry", "deferred_apply", "stalled_twice", "lost_done"} {
		t.Run(scenario, func(t *testing.T) {
			primary, follower, store, mt, fs := newDeltaTracePair(t)
			var trace []shardTraceObs
			bundled := shardBundledSteps{}
			var session, stalls int
			var sid, chunkEnd, leaderCommit, reported uint64
			var beforeRead int64
			var lost []byte
			observe := func(action string) {
				_, durable, _, _ := store.WALState()
				floor, ok := primary.cfg.WALCoord.EffectiveSafeLSN(primary.shardID)
				require.True(t, ok)
				trace = append(trace, shardTraceObs{Action: action, State: map[string]any{
					"session": session, "target": 3, "pin": floor - 1,
					"leaderCommit": leaderCommit, "reported": reported, "stalls": stalls,
					"durable": durable - 1, "committed": store.CommittedLSN() - 1, "applied": store.AppliedLSN() - 1,
				}})
				if action == "Pull" || action == "LoseDoneReply" || action == "Done" {
					trace[len(trace)-1].State["fenced"] = store.IsFenced()
				}
			}
			observe("")
			store.deferApply = scenario == "deferred_apply"
			store.beforeCommit = func(lsn uint64) {
				// the mock clamps this argument to the durable WAL and hides a commit past the chunk.
				require.LessOrEqual(t, lsn, chunkEnd)
				leaderCommit = lsn - 1
			}
			store.afterApply = func() {
				if store.deferApply {
					observe("DeferApply")
				} else {
					observe("Apply")
				}
				bundled[len(trace)] = []string{"Verify", "Append", "Commit"}
				if scenario == "evict_and_lose_eof" && store.AppliedLSN() == 2 {
					primary.Tail().SetMaxBytes(1)
					require.Greater(t, primary.Tail().MinLSN(), uint64(3))
					removed, err := primary.cfg.WALCoord.Reclaim(0)
					require.NoError(t, err)
					require.Zero(t, removed)
					beforeRead = fs.Stats().BytesRead
					observe("Evict")
					trace[len(trace)-1].State["phase"] = "pull"
				}
			}
			mt.Register("p", func(ctx context.Context, id uint8, payload []byte) (uint8, []byte, error) {
				if id == MsgCatchupDeltaChunkReq && store.AppliedLSN() == 2 {
					if scenario == "abort_and_retry" && session == 1 {
						return 0, nil, ErrPeerUnavailable
					}
					if scenario == "stalled_twice" {
						return 0, nil, context.DeadlineExceeded
					}
				}
				if id == MsgCatchupStartReq && stalls == 2 {
					req, err := DecodeCatchupStartReq(payload)
					require.NoError(t, err)
					require.True(t, req.NeedsFullSnapshot)
					require.False(t, req.SupportsDeltaStream)
					observe("Fallback")
					return 0, nil, ErrPeerUnavailable
				}
				respID, reply, err := primary.HandleRPC(ctx, id, payload)
				require.NoError(t, err)
				switch id {
				case MsgCatchupStartReq:
					start, err := DecodeCatchupStartResp(reply)
					require.NoError(t, err)
					require.True(t, start.DeltaMode, start.ErrMsg)
					require.Equal(t, scenario != "lost_done" || session == 0, start.DeltaStream)
					require.Empty(t, start.DeltaRecords)
					require.Equal(t, uint64(4), start.SnapLSN)
					require.NotEqual(t, sid, start.SessionID)
					sid = start.SessionID
					session++
					reported = 0
					if session == 1 {
						observe("Start")
					} else {
						observe("Retry")
					}
					bundled[len(trace)] = []string{"ReserveStart", "PinAnchor"}
				case MsgCatchupDeltaChunkReq:
					req, err := DecodeCatchupDeltaChunkReq(payload)
					require.NoError(t, err)
					_, durable, _, hash := store.WALState()
					require.Equal(t, durable+1, req.FromLSN)
					require.Equal(t, hash, req.PrevPrefixHash)
					chunk, err := DecodeCatchupDeltaChunkResp(reply)
					require.NoError(t, err)
					require.True(t, chunk.OK, chunk.ErrMsg)
					require.Equal(t, sid, chunk.SessionID)
					require.Len(t, chunk.Records, 1)
					require.Equal(t, req.FromLSN, chunk.Records[0].LSN)
					require.Equal(t, req.FromLSN == 4, chunk.EOF)
					chunkEnd = chunk.Records[len(chunk.Records)-1].LSN
					if scenario == "evict_and_lose_eof" && chunk.EOF {
						require.Greater(t, fs.Stats().BytesRead, beforeRead)
						if lost == nil {
							lost = reply
							observe("LoseReply")
							bundled[len(trace)] = []string{"BeginRead", "FinishRead", "MovePin"}
							requireDeltaReleased(t, primary, 1)
							observe("Reclaim")
							return 0, nil, ErrPeerUnavailable
						}
						require.Equal(t, lost, reply)
					}
					observe("Pull")
					if lost == nil {
						bundled[len(trace)] = []string{"BeginRead", "FinishRead", "MovePin"}
					}
				case MsgCatchupBlockChunkReq:
					req, err := DecodeCatchupChunkReq(payload)
					require.NoError(t, err)
					if req.Length == catchupGapCheckLen {
						reported = uint64(req.Offset) - 1
						observe("ReplayLive")
						bundled[len(trace)] = []string{"VerifyTarget"}
					}
				case MsgCatchupDoneReq:
					req, err := DecodeCatchupDoneReq(payload)
					require.NoError(t, err)
					if req.Abort && scenario == "stalled_twice" {
						stalls++
						observe("Stall")
					} else if req.Abort && scenario == "lost_done" {
						require.Equal(t, "Register", trace[len(trace)-1].Action)
					} else if req.Abort {
						observe("Abort")
					} else {
						_, durable, _, _ := store.WALState()
						require.Equal(t, durable, req.AppliedLSN)
						reported = req.AppliedLSN - 1
						resp, err := DecodeCatchupDoneResp(reply)
						require.NoError(t, err)
						require.True(t, resp.OK)
						observe("Register")
						bundled[len(trace)] = []string{"ReserveDone", "BeginRegistration"}
						if scenario == "lost_done" {
							if session == 1 {
								return 0, nil, ErrPeerUnavailable
							}
							bundled[len(trace)] = append(bundled[len(trace)], "VerifyTarget")
						}
					}
				}
				return respID, reply, nil
			})
			catchupFS := sim.NewSimFS(sim.NewRand(2))
			if scenario == "lost_done" {
				require.ErrorIs(t, follower.RunCatchup(t.Context(), "p", catchupFS), ErrPeerUnavailable)
				require.Equal(t, "Register", trace[len(trace)-1].Action)
				require.Equal(t, ModeCatchup, follower.Mode())
				observe("LoseDoneReply")
			}
			if scenario == "abort_and_retry" {
				require.Error(t, follower.RunCatchup(t.Context(), "p", catchupFS))
				require.Equal(t, "Abort", trace[len(trace)-1].Action)
				require.Equal(t, uint64(2), store.AppliedLSN())
			}
			if scenario == "stalled_twice" {
				for range 2 {
					require.ErrorIs(t, follower.RunCatchup(t.Context(), "p", catchupFS), context.DeadlineExceeded)
					require.Equal(t, "Stall", trace[len(trace)-1].Action)
					require.Equal(t, uint64(2), store.CommittedLSN())
				}
				require.Error(t, follower.RunCatchup(t.Context(), "p", catchupFS))
				require.Equal(t, "Fallback", trace[len(trace)-1].Action)
			} else {
				require.NoError(t, follower.RunCatchup(t.Context(), "p", catchupFS))
				require.Equal(t, "Register", trace[len(trace)-1].Action)
				observe("Done")
				require.Equal(t, uint64(4), store.CommittedLSN())
				if store.deferApply {
					require.Equal(t, uint64(1), store.AppliedLSN())
				} else {
					require.Equal(t, uint64(4), store.AppliedLSN())
				}
			}
			conform := func(name string) (string, error) {
				path := writeShardTrace(t, name, trace)
				out, err := exec.Command(bin, "conform", "-behavior", "-hidden", "3", "-config", "spec/CatchupDelta.cfg", "-trace", path, "spec/CatchupDelta.tla").CombinedOutput()
				return string(out), err
			}
			out, err := conform(t.Name())
			require.NoError(t, err, out)
			verifyBundledHiddenSteps(t, "CatchupDelta", scenario, out, bundled)

			// keep the clamped commit unchanged so only the request exceeds the verified chunk.
			for _, o := range trace {
				if o.Action == "Apply" || o.Action == "DeferApply" {
					o.State["leaderCommit"] = 3
					break
				}
			}
			out, err = conform(t.Name() + "_early_commit")
			var exit *exec.ExitError
			require.ErrorAs(t, err, &exit, out)
			require.Equal(t, 20, exit.ExitCode(), out)
		})
	}
}
