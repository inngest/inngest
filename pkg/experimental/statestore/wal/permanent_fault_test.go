package wal_test

import (
	"bytes"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

func TestWALCloseUnderPermanentSyncAndWriteFault(t *testing.T) {
	cases := []struct {
		name         string
		faultErr     error
		walDelay     time.Duration
		faultWrite   bool
		faultSync    bool
		stagePending bool
	}{
		{
			name:       "EIO_ImmediateSync_WriteAndSyncFault",
			faultErr:   sim.ErrInjectedIO,
			walDelay:   0,
			faultWrite: true,
			faultSync:  true,
		},
		{
			name:       "ENOSPC_ImmediateSync_WriteAndSyncFault",
			faultErr:   sim.ErrNoSpace,
			walDelay:   0,
			faultWrite: true,
			faultSync:  true,
		},
		{
			name:       "EIO_DelayedGroupCommit_SyncOnlyFault",
			faultErr:   sim.ErrInjectedIO,
			walDelay:   5 * time.Millisecond,
			faultWrite: false,
			faultSync:  true,
		},
		{
			name:       "ENOSPC_DelayedGroupCommit_WriteAndSyncFault",
			faultErr:   sim.ErrNoSpace,
			walDelay:   5 * time.Millisecond,
			faultWrite: true,
			faultSync:  true,
		},
		{
			name:         "EIO_UnflushedPendingFlushedByClose",
			faultErr:     sim.ErrInjectedIO,
			walDelay:     50 * time.Millisecond,
			faultWrite:   false,
			faultSync:    true,
			stagePending: true,
		},
		{
			name:         "ENOSPC_UnflushedPendingFlushedByClose",
			faultErr:     sim.ErrNoSpace,
			walDelay:     50 * time.Millisecond,
			faultWrite:   true,
			faultSync:    true,
			stagePending: true,
		},
	}

	for idx, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs := sim.NewSimFS(sim.NewRand(uint64(6100 + idx)))
			w, err := wal.Open(
				fs,
				wal.WithPerShardLSN(true),
				wal.WithSegmentBytes(2048),
				wal.WithWALDelay(tc.walDelay),
			)
			if err != nil {
				t.Fatalf("wal.Open: %v", err)
			}

			// Seed initial durable records across shards before arming faults.
			for shard := uint32(1); shard <= 3; shard++ {
				for i := 0; i < 4; i++ {
					if _, err := w.AppendSync(wal.Record{
						Type:    wal.RecSaveStep,
						ShardID: shard,
						Term:    1,
						Payload: []byte(fmt.Sprintf("seed-s%d-%d", shard, i)),
					}); err != nil {
						t.Fatalf("seed AppendSync shard=%d i=%d: %v", shard, i, err)
					}
				}
			}

			if tc.stagePending {
				// Stage buffered records without flushing so Close() itself attempts
				// to flush pending records while permanent faults are armed.
				for i := 0; i < 4; i++ {
					if _, err := w.AppendStaged(wal.Record{
						Type:    wal.RecSaveStep,
						ShardID: uint32(1 + i%3),
						Term:    1,
						Payload: []byte(fmt.Sprintf("pending-%d", i)),
					}, false); err != nil {
						t.Fatalf("AppendStaged(%d): %v", i, err)
					}
				}
			}

			// Arm sticky permanent faults. NEVER disarm before Close().
			if tc.faultWrite {
				fs.InjectPermanentWriteError(tc.faultErr)
			}
			if tc.faultSync {
				fs.InjectPermanentSyncError(tc.faultErr)
			}

			stopWriters := make(chan struct{})
			var seenFault atomic.Int32
			var writersWG sync.WaitGroup
			const numWriters = 6
			if !tc.stagePending {
				for g := 0; g < numWriters; g++ {
					shardID := uint32(1 + g%3)
					writerID := g
					writersWG.Add(1)
					go func() {
						defer writersWG.Done()
						for iter := 0; ; iter++ {
							select {
							case <-stopWriters:
								return
							default:
							}
							var opErr error
							switch iter % 5 {
							case 0:
								_, opErr = w.Append(wal.Record{
									Type:    wal.RecSaveStep,
									ShardID: shardID,
									Term:    1,
									Payload: bytes.Repeat([]byte{'a' + byte(writerID)}, 128),
								})
							case 1:
								_, opErr = w.AppendSync(wal.Record{
									Type:    wal.RecSaveStep,
									ShardID: shardID,
									Term:    1,
									Payload: bytes.Repeat([]byte{'b' + byte(writerID)}, 64),
								})
							case 2:
								sa, err := w.AppendStaged(wal.Record{
									Type:    wal.RecSaveStep,
									ShardID: shardID,
									Term:    1,
									Payload: []byte("staged"),
								}, false)
								if err != nil {
									opErr = err
								} else {
									opErr = w.WaitDurable(sa)
								}
							case 3:
								opErr = w.PersistCommittedLSN(shardID, w.ShardDurableLSN(shardID))
							case 4:
								opErr = w.Flush()
							}
							if opErr != nil {
								seenFault.Add(1)
								if errors.Is(opErr, wal.ErrWALClosed) {
									return
								}
							}
						}
					}()
				}

				// Wait briefly until writers actively encounter the permanent fault.
				deadline := time.Now().Add(2 * time.Second)
				for seenFault.Load() == 0 && time.Now().Before(deadline) {
					time.Sleep(time.Millisecond)
				}
				if seenFault.Load() == 0 {
					close(stopWriters)
					writersWG.Wait()
					t.Fatal("writers never observed injected permanent fault before Close")
				}
			}

			// Close while sticky permanent faults remain armed and writers are active.
			closeDone := make(chan struct{})
			go func() {
				_ = w.Close()
				close(closeDone)
			}()

			select {
			case <-closeDone:
				// Any returned error from failed flush/halt is acceptable;
				// the invariant is timely completion with zero deadlock/panic.
			case <-time.After(5 * time.Second):
				close(stopWriters)
				t.Fatalf("WAL.Close() deadlocked under permanent %v fault", tc.faultErr)
			}

			close(stopWriters)
			writersDone := make(chan struct{})
			go func() {
				writersWG.Wait()
				close(writersDone)
			}()
			select {
			case <-writersDone:
			case <-time.After(5 * time.Second):
				t.Fatal("concurrent WAL writers failed to unblock after WAL.Close()")
			}

			// Second Close must remain idempotent and non-blocking while faults stay armed.
			secondClose := make(chan error, 1)
			go func() {
				secondClose <- w.Close()
			}()
			select {
			case err := <-secondClose:
				if err != nil {
					t.Fatalf("second WAL.Close() returned error: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("second WAL.Close() deadlocked under permanent fault")
			}

			if open := fs.Stats().OpenHandles; open != 0 {
				t.Fatalf("leaked open handles after WAL.Close(): got %d, want 0", open)
			}
		})
	}
}

type walFuzzShardModel struct {
	recs           []wal.Record
	durableLSN     uint64
	term           uint64
	prefixHash     uint64
	ckpt           uint64
	minRetainedLSN uint64
	committed      uint64
	forgotten      bool
	hasReset       bool
	resetLSN       uint64
	resetTerm      uint64
	resetHash      uint64
}

func TestWALDoubleCrashCrossFileLifecycleFuzz(t *testing.T) {
	const numSeeds = 24
	shards := []uint32{1, 2, 3}
	crashModes := []sim.PowerLossMode{
		sim.PowerLossDropAll,
		sim.PowerLossReorderSubset,
		sim.PowerLossTornPage,
	}

	for seed := uint64(0); seed < numSeeds; seed++ {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			rng := sim.NewRand(7200 + seed)
			clk := sim.NewSimClock(time.Unix(1_760_000_000, 0))
			fs := sim.NewSimFS(rng.Derive("disk"))

			openWAL := func() *wal.WAL {
				t.Helper()
				w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(768))
				if err != nil {
					t.Fatalf("wal.Open: %v", err)
				}
				return w
			}

			model := make(map[uint32]*walFuzzShardModel, len(shards))
			for _, sid := range shards {
				model[sid] = &walFuzzShardModel{term: 1}
			}

			var history []string
			note := func(format string, args ...any) {
				history = append(history, fmt.Sprintf(format, args...))
			}
			failf := func(format string, args ...any) {
				t.Helper()
				t.Fatalf("seed=%d: %s\nhistory:\n  %s", seed, fmt.Sprintf(format, args...), joinLines(history))
			}

			applyAppend := func(w *wal.WAL, sid uint32, seq int) {
				m := model[sid]
				if m.forgotten && rng.IntN(3) == 0 {
					// Occasionally unforget explicitly before appending.
					if err := w.UnforgetShard(sid); err != nil {
						failf("UnforgetShard(%d): %v", sid, err)
					}
					m.forgotten = false
					note("UnforgetShard(%d)", sid)
				}
				payload := []byte(fmt.Sprintf("s%d-seq%d-%x", sid, seq, rng.Uint64()))
				lsn, err := w.AppendSync(wal.Record{
					Type:    wal.RecSaveStep,
					ShardID: sid,
					Term:    m.term,
					Payload: payload,
				})
				if err != nil {
					failf("AppendSync(shard=%d): %v", sid, err)
				}
				st, ok := w.ShardState(sid)
				if !ok {
					failf("ShardState(%d) missing after AppendSync", sid)
				}
				m.forgotten = false
				m.durableLSN = lsn
				m.prefixHash = st.PrefixHash
				m.recs = append(m.recs, wal.Record{
					Type:       wal.RecSaveStep,
					ShardID:    sid,
					Term:       m.term,
					LSN:        lsn,
					PrefixHash: st.PrefixHash,
					Payload:    payload,
				})
				note("Append(s%d)=lsn:%d", sid, lsn)
			}

			applyReset := func(w *wal.WAL, sid uint32, checkStaleGen bool) {
				m := model[sid]
				genBefore := w.ShardResetGen(sid)
				var staleGens map[uint32]uint64
				if checkStaleGen {
					staleGens = w.ShardResetGens()
				}

				m.term++
				var newLSN uint64
				switch rng.IntN(4) {
				case 0:
					newLSN = 0
				case 1:
					if m.durableLSN > 1 {
						newLSN = uint64(1 + rng.IntN(int(m.durableLSN)))
					}
				case 2:
					newLSN = m.durableLSN + uint64(1+rng.IntN(5))
				default:
					newLSN = m.durableLSN
				}
				newHash := rng.Uint64() | 1
				if newLSN == 0 {
					newHash = 0
				}

				if err := w.AppendShardReset(sid, m.term, newLSN, newHash); err != nil {
					failf("AppendShardReset(s%d, term=%d, lsn=%d): %v", sid, m.term, newLSN, err)
				}
				if w.ShardResetGen(sid) <= genBefore {
					failf("ShardResetGen(s%d) did not advance across AppendShardReset: before=%d after=%d", sid, genBefore, w.ShardResetGen(sid))
				}

				m.forgotten = false
				m.durableLSN = newLSN
				m.prefixHash = newHash
				m.recs = nil
				m.hasReset = true
				m.resetLSN = newLSN
				m.resetTerm = m.term
				m.resetHash = newHash
				m.minRetainedLSN = newLSN + 1
				targetCkpt := uint64(0)
				if newLSN > 0 {
					targetCkpt = newLSN + 1
				}
				if m.ckpt > targetCkpt {
					m.ckpt = targetCkpt
				}
				if m.committed > newLSN {
					m.committed = newLSN
				}
				note("Reset(s%d,genBefore=%d,newLSN=%d,ckpt=%d,commit=%d)", sid, genBefore, newLSN, m.ckpt, m.committed)

				if checkStaleGen {
					// With stale reset generations (including gen==0 before the first reset),
					// ReclaimGuarded must refuse to reclaim any segment containing sid.
					// Other shards' segments may still be reclaimed up to their checkpoints.
					nReclaimed, err := w.ReclaimGuarded(func(id uint32) uint64 {
						if id == sid {
							return ^uint64(0)
						}
						return model[id].ckpt
					}, 0, staleGens)
					if err != nil {
						failf("ReclaimGuarded(staleGens): %v", err)
					}
					if nReclaimed > 0 {
						for _, otherID := range shards {
							if otherID == sid {
								continue
							}
							om := model[otherID]
							if om.forgotten {
								om.minRetainedLSN = max(om.minRetainedLSN, om.durableLSN+1)
							} else if om.ckpt > om.minRetainedLSN {
								om.minRetainedLSN = om.ckpt
							}
						}
					}
					note("ReclaimGuarded(staleGens,s%d)=%d", sid, nReclaimed)
				}
			}

			applyTruncate := func(w *wal.WAL, sid uint32) {
				m := model[sid]
				if m.forgotten {
					return
				}
				// Verify truncating below persisted commit is rejected without mutating state.
				if m.committed > 0 {
					badTarget := m.committed - 1
					if err := w.AppendShardTruncate(sid, m.term, badTarget, 0); !errors.Is(err, wal.ErrTruncateBelowCommitted) {
						failf("AppendShardTruncate(s%d, %d < commit %d) = %v, want ErrTruncateBelowCommitted", sid, badTarget, m.committed, err)
					}
				}

				// Pick a valid truncation target >= committed whose (term, hash) we know.
				type anchor struct {
					lsn  uint64
					term uint64
					hash uint64
				}
				var cands []anchor
				if m.committed == 0 && !m.hasReset {
					cands = append(cands, anchor{lsn: 0, term: 0, hash: 0})
				}
				if m.hasReset && m.resetLSN >= m.committed {
					cands = append(cands, anchor{lsn: m.resetLSN, term: m.resetTerm, hash: m.resetHash})
				}
				for _, r := range m.recs {
					if r.LSN >= m.committed {
						cands = append(cands, anchor{lsn: r.LSN, term: r.Term, hash: r.PrefixHash})
					}
				}
				if len(cands) == 0 {
					return
				}
				pick := cands[rng.IntN(len(cands))]
				if err := w.AppendShardTruncate(sid, pick.term, pick.lsn, pick.hash); err != nil {
					failf("AppendShardTruncate(s%d, lsn=%d): %v", sid, pick.lsn, err)
				}
				// Filter oracle records above pick.lsn.
				kept := m.recs[:0]
				for _, r := range m.recs {
					if r.LSN <= pick.lsn {
						kept = append(kept, r)
					}
				}
				m.recs = kept
				m.durableLSN = pick.lsn
				m.term = max(m.term, pick.term)
				if m.term == 0 {
					m.term = 1
				}
				m.prefixHash = pick.hash
				targetCkpt := uint64(0)
				if pick.lsn > 0 {
					targetCkpt = pick.lsn + 1
				}
				if m.ckpt > targetCkpt {
					m.ckpt = targetCkpt
				}
				note("Truncate(s%d,target=%d,ckpt=%d,commit=%d)", sid, pick.lsn, m.ckpt, m.committed)
			}

			verify := func(w *wal.WAL, stage string) {
				t.Helper()
				for _, sid := range shards {
					m := model[sid]
					if gotForg := w.IsShardForgotten(sid); gotForg != m.forgotten {
						failf("%s: shard %d IsShardForgotten=%v, want %v", stage, sid, gotForg, m.forgotten)
					}
					if m.forgotten {
						if got := w.Checkpoint(sid); got != m.ckpt {
							failf("%s: forgotten shard %d Checkpoint=%d, want %d (Decision 2 preserves R)", stage, sid, got, m.ckpt)
						}
						if got := w.PersistedCommittedLSN(sid); got != m.committed {
							failf("%s: forgotten shard %d PersistedCommittedLSN=%d, want %d (Decision 2 preserves P)", stage, sid, got, m.committed)
						}
						continue
					}

					if gotCkpt := w.Checkpoint(sid); gotCkpt != m.ckpt {
						failf("%s: shard %d Checkpoint=%d, want %d", stage, sid, gotCkpt, m.ckpt)
					}
					if gotCommit := w.PersistedCommittedLSN(sid); gotCommit != m.committed {
						failf("%s: shard %d PersistedCommittedLSN=%d, want %d", stage, sid, gotCommit, m.committed)
					}
					if gotDur := w.ShardDurableLSN(sid); gotDur != m.durableLSN {
						failf("%s: shard %d ShardDurableLSN=%d, want %d", stage, sid, gotDur, m.durableLSN)
					}
					if w.PersistedCommittedLSN(sid) > w.ShardDurableLSN(sid) {
						failf("%s: shard %d PersistedCommittedLSN(%d) > ShardDurableLSN(%d)", stage, sid, w.PersistedCommittedLSN(sid), w.ShardDurableLSN(sid))
					}

					// Verify every non-reclaimed durable record >= max(ckpt, minRetainedLSN) replays with exact content.
					fromLSN := max(m.ckpt, m.minRetainedLSN)
					if m.hasReset && m.resetLSN+1 > fromLSN {
						fromLSN = m.resetLSN + 1
					}
					var want []wal.Record
					for _, r := range m.recs {
						if r.LSN >= fromLSN {
							want = append(want, r)
						}
					}
					var got []wal.Record
					if err := w.ReplayShard(sid, fromLSN, func(rec wal.Record) error {
						cp := rec
						cp.Payload = append([]byte(nil), rec.Payload...)
						got = append(got, cp)
						return nil
					}); err != nil {
						failf("%s: ReplayShard(%d, from=%d): %v", stage, sid, fromLSN, err)
					}
					if len(got) != len(want) {
						failf("%s: shard %d ReplayShard(from=%d) got %d records, want %d", stage, sid, fromLSN, len(got), len(want))
					}
					for i := range want {
						if got[i].LSN != want[i].LSN ||
							got[i].Term != want[i].Term ||
							got[i].PrefixHash != want[i].PrefixHash ||
							!bytes.Equal(got[i].Payload, want[i].Payload) {
							failf("%s: shard %d rec[%d] mismatch: got (lsn=%d term=%d hash=%x payload=%q) want (lsn=%d term=%d hash=%x payload=%q)",
								stage, sid, i,
								got[i].LSN, got[i].Term, got[i].PrefixHash, got[i].Payload,
								want[i].LSN, want[i].Term, want[i].PrefixHash, want[i].Payload)
						}
					}
				}
			}

			runPhase := func(w *wal.WAL, phase string, steps int) {
				// Always exercise a gen==0 AppendShardReset early in each phase on a random shard.
				gen0Shard := shards[rng.IntN(len(shards))]
				for i := 0; i < 3; i++ {
					applyAppend(w, gen0Shard, i)
				}
				if w.ShardResetGen(gen0Shard) == 0 {
					applyReset(w, gen0Shard, true)
				}

				for step := 0; step < steps; step++ {
					clk.Advance(time.Duration(1+rng.IntN(10)) * time.Millisecond)
					sid := shards[rng.IntN(len(shards))]
					m := model[sid]
					switch roll := rng.IntN(100); {
					case roll < 38:
						applyAppend(w, sid, step+100)
					case roll < 52:
						if m.forgotten || m.durableLSN <= m.committed {
							continue
						}
						nextCommit := m.committed + 1 + uint64(rng.IntN(int(m.durableLSN-m.committed)))
						if err := w.PersistCommittedLSN(sid, nextCommit); err != nil {
							failf("%s: PersistCommittedLSN(s%d, %d): %v", phase, sid, nextCommit, err)
						}
						m.committed = nextCommit
						note("%s: PersistCommit(s%d)=%d", phase, sid, nextCommit)
					case roll < 66:
						if m.forgotten || m.durableLSN == 0 {
							continue
						}
						lo := m.ckpt
						if m.hasReset && m.resetLSN+1 > lo {
							lo = m.resetLSN + 1
						}
						hi := m.durableLSN + 1
						if hi <= lo {
							continue
						}
						nextCkpt := lo + uint64(rng.IntN(int(hi-lo+1)))
						if nextCkpt == 0 {
							continue
						}
						if err := w.SetCheckpoint(sid, nextCkpt); err != nil {
							failf("%s: SetCheckpoint(s%d, %d): %v", phase, sid, nextCkpt, err)
						}
						m.ckpt = nextCkpt
						note("%s: SetCheckpoint(s%d)=%d", phase, sid, nextCkpt)
					case roll < 75:
						if err := w.ForgetShard(sid); err != nil {
							failf("%s: ForgetShard(s%d): %v", phase, sid, err)
						}
						m.forgotten = true
						note("%s: ForgetShard(s%d)", phase, sid)
					case roll < 83:
						applyReset(w, sid, rng.IntN(2) == 0)
					case roll < 91:
						applyTruncate(w, sid)
					case roll < 96:
						if err := w.SealActiveSegment(); err != nil {
							failf("%s: SealActiveSegment: %v", phase, err)
						}
						note("%s: SealActiveSegment", phase)
					default:
						gens := w.ShardResetGens()
						n, err := w.ReclaimGuarded(func(id uint32) uint64 {
							return model[id].ckpt
						}, 0, gens)
						if err != nil {
							failf("%s: ReclaimGuarded: %v", phase, err)
						}
						if n > 0 {
							for _, otherID := range shards {
								om := model[otherID]
								if om.forgotten {
									om.minRetainedLSN = max(om.minRetainedLSN, om.durableLSN+1)
								} else if om.ckpt > om.minRetainedLSN {
									om.minRetainedLSN = om.ckpt
								}
							}
						}
						note("%s: ReclaimGuarded=%d", phase, n)
					}
				}
			}

			// Phase 1 -> Crash #1 -> Reopen #1 -> Verify.
			w1 := openWAL()
			runPhase(w1, "p1", 35+rng.IntN(25))
			mode1 := crashModes[rng.IntN(len(crashModes))]
			note("CRASH #1 mode=%d", mode1)
			fs.Crash(mode1)

			w2 := openWAL()
			verify(w2, "after-crash-1")

			// Phase 2 -> Crash #2 -> Reopen #2 -> Verify.
			runPhase(w2, "p2", 35+rng.IntN(25))
			mode2 := crashModes[rng.IntN(len(crashModes))]
			note("CRASH #2 mode=%d", mode2)
			fs.Crash(mode2)

			w3 := openWAL()
			defer func() { _ = w3.Close() }()
			verify(w3, "after-crash-2")

			// Final sanity check: appending after double crash continues cleanly from durable tip.
			for _, sid := range shards {
				applyAppend(w3, sid, 999)
			}
			verify(w3, "after-post-crash2-appends")
		})
	}
}

func joinLines(lines []string) string {
	if len(lines) > 60 {
		lines = lines[len(lines)-60:]
	}
	var b bytes.Buffer
	for i, l := range lines {
		if i > 0 {
			b.WriteString("\n  ")
		}
		b.WriteString(l)
	}
	return b.String()
}
