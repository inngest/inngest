package cluster

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

func TestIdemStoreCloseUnderPermanentSnapAndWALFault(t *testing.T) {
	cases := []struct {
		name     string
		faultErr error
	}{
		{
			name:     "EIO_PermanentSnapAndWALFault",
			faultErr: sim.ErrInjectedIO,
		},
		{
			name:     "ENOSPC_PermanentSnapAndWALFault",
			faultErr: sim.ErrNoSpace,
		},
	}

	for idx, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_760_700_000, 0))
			walFS := sim.NewSimFS(sim.NewRand(uint64(9800 + idx*10 + 1)))
			snapFS := sim.NewSimFS(sim.NewRand(uint64(9800 + idx*10 + 2)))

			w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(1024))
			if err != nil {
				t.Fatalf("wal.Open: %v", err)
			}
			coord := wal.NewNodeWALCoordinator(w, clk)
			store, err := NewIdemStore(IdemStoreConfig{
				ShardID:        idemTestShard,
				Clock:          clk,
				WALCoord:       coord,
				SnapFS:         snapFS,
				CommitTracking: true,
				DefaultTTL:     24 * time.Hour,
			})
			if err != nil {
				t.Fatalf("NewIdemStore: %v", err)
			}
			store.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
				store.SetCommittedLSN(rec.LSN)
				return nil
			}))

			if _, err := store.AppendTermBarrier(1); err != nil {
				t.Fatalf("AppendTermBarrier: %v", err)
			}

			// Seed committed claims and an initial snapshot so both WAL and snapFS
			// are actively populated before faults are armed.
			for i := 0; i < 6; i++ {
				key := fmt.Sprintf("seed-k-%d", i)
				if _, st, err := store.Claim(ctx, "acct", key, idemTestRun(i+1), 24*time.Hour); err != nil || st != IdemClaimCreated {
					t.Fatalf("seed Claim(%s) = (%v, %v), want (Created, nil)", key, st, err)
				}
			}
			if err := store.ReclaimWAL(); err != nil {
				t.Fatalf("seed ReclaimWAL: %v", err)
			}
			// Add more committed claims so the next ReclaimWAL must write a new idem.snap.
			for i := 6; i < 10; i++ {
				key := fmt.Sprintf("seed-k-%d", i)
				if _, st, err := store.Claim(ctx, "acct", key, idemTestRun(i+1), 24*time.Hour); err != nil || st != IdemClaimCreated {
					t.Fatalf("seed Claim(%s) = (%v, %v), want (Created, nil)", key, st, err)
				}
			}

			// Arm sticky permanent write + sync faults on BOTH snapFS and walFS.
			// NEVER disarm faults before Close()!
			walFS.InjectPermanentWriteError(tc.faultErr)
			walFS.InjectPermanentSyncError(tc.faultErr)
			snapFS.InjectPermanentWriteError(tc.faultErr)
			snapFS.InjectPermanentSyncError(tc.faultErr)

			stopWorkers := make(chan struct{})
			var seenFault atomic.Int32
			var workersWG sync.WaitGroup

			launch := func(fn func(iter int) error) {
				workersWG.Add(1)
				go func() {
					defer workersWG.Done()
					for iter := 0; ; iter++ {
						select {
						case <-stopWorkers:
							return
						default:
						}
						if err := fn(iter); err != nil {
							seenFault.Add(1)
							if errors.Is(err, engine.ErrEngineClosed) || errors.Is(err, engine.ErrFenced) {
								return
							}
						}
					}
				}()
			}

			// Claim worker under permanent WAL fault.
			launch(func(iter int) error {
				_, _, err := store.Claim(ctx, "acct", fmt.Sprintf("fault-claim-%d", iter), idemTestRun(1000+iter), 24*time.Hour)
				return err
			})
			// Tombstone worker under permanent WAL fault.
			launch(func(iter int) error {
				k := fmt.Sprintf("seed-k-%d", iter%10)
				return store.TombstoneWithRunID(ctx, "acct", k, idemTestRun((iter%10)+1), clk.NowMS()+int64(time.Hour/time.Millisecond))
			})
			// ReclaimWAL worker under permanent snapFS + walFS faults.
			launch(func(_ int) error {
				return store.ReclaimWAL()
			})
			// Snapshot reader worker.
			launch(func(_ int) error {
				_, err := store.Snapshot()
				return err
			})

			// Wait until workers actively encounter the permanent faults.
			deadline := time.Now().Add(2 * time.Second)
			for seenFault.Load() < 3 && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if seenFault.Load() == 0 {
				close(stopWorkers)
				workersWG.Wait()
				t.Fatal("IdemStore workers never observed injected permanent fault before Close")
			}

			// Close IdemStore (and its WAL coordinator + WAL) while permanent faults remain armed.
			closeDone := make(chan struct{})
			go func() {
				_ = store.Close()
				_ = coord.Close()
				close(closeDone)
			}()

			select {
			case <-closeDone:
			case <-time.After(5 * time.Second):
				close(stopWorkers)
				t.Fatalf("IdemStore.Close()/coord.Close() deadlocked under permanent %v faults", tc.faultErr)
			}

			close(stopWorkers)
			workersDone := make(chan struct{})
			go func() {
				workersWG.Wait()
				close(workersDone)
			}()
			select {
			case <-workersDone:
			case <-time.After(5 * time.Second):
				t.Fatal("concurrent IdemStore workers failed to unblock after Close()")
			}

			// Second Close must remain idempotent and non-blocking while faults stay armed.
			secondClose := make(chan error, 1)
			go func() {
				secondClose <- store.Close()
			}()
			select {
			case err := <-secondClose:
				if err != nil {
					t.Fatalf("second IdemStore.Close() returned error: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("second IdemStore.Close() deadlocked under permanent fault")
			}

			if open := walFS.Stats().OpenHandles; open != 0 {
				t.Fatalf("leaked walFS handles after Close: got %d, want 0", open)
			}
			if open := snapFS.Stats().OpenHandles; open != 0 {
				t.Fatalf("leaked snapFS handles after Close: got %d, want 0", open)
			}
		})
	}
}

func TestIdemStoreDoubleCrashCrossFileLifecycleFuzz(t *testing.T) {
	const numSeeds = 20
	crashModes := []sim.PowerLossMode{
		sim.PowerLossDropAll,
		sim.PowerLossReorderSubset,
		sim.PowerLossTornPage,
	}

	for seed := uint64(0); seed < numSeeds; seed++ {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			ctx := context.Background()
			rng := sim.NewRand(9900 + seed)
			clk := sim.NewSimClock(time.Unix(1_760_800_000, 0))
			walFS := sim.NewSimFS(rng.Derive("wal"))
			snapFS := sim.NewSimFS(rng.Derive("snap"))

			keys := make([]string, 14)
			for i := range keys {
				keys[i] = fmt.Sprintf("k%02d", i)
			}

			// committedOracle holds the authoritative committed idempotency map.
			committedOracle := make(map[string]oracleIdemVal)
			// pendingRestoreOracle is set when a Restore was attempted with an injected
			// mid-flight fault so recovery may land on either pre-restore state,
			// post-restore state (promoted idem.snap.tmp), or NeedsCatchup() == true.
			var (
				hasMidRestoreFault   bool
				pendingRestoreOracle map[string]oracleIdemVal
				expectCatchup        bool
				term                 uint64 = 1
				runSeq               int
				history              []string
			)
			note := func(format string, args ...any) {
				history = append(history, fmt.Sprintf(format, args...))
			}
			failf := func(format string, args ...any) {
				t.Helper()
				start := max(0, len(history)-50)
				msg := ""
				for i, h := range history[start:] {
					if i > 0 {
						msg += "\n  "
					}
					msg += h
				}
				t.Fatalf("seed=%d: %s\nhistory:\n  %s", seed, fmt.Sprintf(format, args...), msg)
			}

			cloneOracle := func(m map[string]oracleIdemVal) map[string]oracleIdemVal {
				out := make(map[string]oracleIdemVal, len(m))
				for k, v := range m {
					out[k] = v
				}
				return out
			}

			encodeOracleSnap := func(m map[string]oracleIdemVal) []byte {
				items := make([]idemSnapItem, 0, len(m))
				for k, v := range m {
					items = append(items, idemSnapItem{
						mk: idemMapKey{accountID: "acct", key: k},
						ent: idemEntry{
							runID:       v.runID,
							expiresAtMS: v.expiresAtMS,
							tombstoned:  v.tombstoned,
						},
					})
				}
				sortIdemSnapItems(items)
				bw := newBinWriter(16 + len(items)*48)
				bw.putUint32(idemSnapMagic)
				bw.putUint8(idemSnapVersion)
				bw.putUint32(uint32(len(items)))
				for _, it := range items {
					bw.putString(it.mk.accountID)
					bw.putString(it.mk.key)
					bw.buf = append(bw.buf, it.ent.runID[:]...)
					bw.putInt64(it.ent.expiresAtMS)
					bw.putBool(it.ent.tombstoned)
				}
				return bw.buf
			}

			openStore := func() (*IdemStore, *wal.NodeWALCoordinator, *wal.WAL) {
				t.Helper()
				w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(512))
				if err != nil {
					failf("wal.Open: %v", err)
				}
				coord := wal.NewNodeWALCoordinator(w, clk)
				s, err := NewIdemStore(IdemStoreConfig{
					ShardID:        idemTestShard,
					Clock:          clk,
					WALCoord:       coord,
					SnapFS:         snapFS,
					CommitTracking: true,
					DefaultTTL:     24 * time.Hour,
				})
				if err != nil {
					failf("NewIdemStore: %v", err)
				}
				s.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
					s.SetCommittedLSN(rec.LSN)
					return nil
				}))
				return s, coord, w
			}

			matchesOracle := func(s *IdemStore, want map[string]oracleIdemVal) (bool, string) {
				if len(want) > 0 {
					// Zero silent empty boots check.
					anyPresent := false
					for _, k := range keys {
						_, st, err := s.LookupContext(ctx, "acct", k)
						if err != nil {
							return false, fmt.Sprintf("LookupContext(%s) err=%v", k, err)
						}
						if st != IdemClaimNotFound {
							anyPresent = true
							break
						}
					}
					if !anyPresent {
						return false, fmt.Sprintf("silent empty boot: oracle has %d committed keys, store has 0", len(want))
					}
				}
				for _, k := range keys {
					gotRun, gotSt, err := s.LookupContext(ctx, "acct", k)
					if err != nil {
						return false, fmt.Sprintf("LookupContext(%s) err=%v", k, err)
					}
					w, ok := want[k]
					if !ok {
						if gotSt != IdemClaimNotFound {
							return false, fmt.Sprintf("key %s present (st=%v run=%s), oracle absent", k, gotSt, gotRun)
						}
						continue
					}
					wantSt := IdemClaimExists
					if w.tombstoned {
						wantSt = IdemClaimTombstone
					}
					if gotSt != wantSt || gotRun != w.runID {
						return false, fmt.Sprintf("key %s got (st=%v run=%s), want (st=%v run=%s)", k, gotSt, gotRun, wantSt, w.runID)
					}
				}
				return true, ""
			}

			verifyRecovered := func(s *IdemStore, stage string) {
				t.Helper()
				if s.NeedsCatchup() {
					if !hasMidRestoreFault && !expectCatchup {
						failf("%s: unexpected NeedsCatchup() == true without interrupted Restore or unpaired AppendShardReset", stage)
					}
					note("%s: NeedsCatchup=true (fail-closed as expected)", stage)
					return
				}
				if expectCatchup {
					failf("%s: expected NeedsCatchup() == true after unpaired AppendShardReset, got false (silent empty/stale boot)", stage)
				}
				// Confirm the durable WAL prefix as committed (as a newly elected
				// leader does after recovery) so LookupContext can read records
				// whose commit watermark was not yet flushed to wal.ckpt.
				if dur := s.DurableLSN(); dur > s.CommittedLSN() {
					s.SetCommittedLSN(dur)
				}
				if ok, diff := matchesOracle(s, committedOracle); ok {
					hasMidRestoreFault = false
					pendingRestoreOracle = nil
					note("%s: verified %d committed keys (pre-state)", stage, len(committedOracle))
					return
				} else if hasMidRestoreFault && pendingRestoreOracle != nil {
					if ok2, _ := matchesOracle(s, pendingRestoreOracle); ok2 {
						committedOracle = pendingRestoreOracle
						hasMidRestoreFault = false
						pendingRestoreOracle = nil
						note("%s: verified %d committed keys (promoted restore state)", stage, len(committedOracle))
						return
					}
					failf("%s: after mid-Restore fault, recovered state matches neither pre-restore (%s) nor post-restore oracle", stage, diff)
				} else {
					failf("%s: %s", stage, diff)
				}
			}

			doRestore := func(s *IdemStore, injectFault bool, phase string) bool {
				// Build a fresh authoritative snapshot with 3..8 keys (mixing existing + new).
				nextOracle := cloneOracle(committedOracle)
				if rng.IntN(2) == 0 && len(nextOracle) > 2 {
					// Add/update a key in the snapshot to make Restore visibly distinct.
					k := keys[rng.IntN(len(keys))]
					runSeq++
					nextOracle[k] = oracleIdemVal{
						runID:       idemTestRun(runSeq),
						tombstoned:  rng.IntN(3) == 0,
						expiresAtMS: clk.NowMS() + (24 * time.Hour).Milliseconds(),
					}
				} else {
					k := keys[rng.IntN(len(keys))]
					runSeq++
					nextOracle[k] = oracleIdemVal{
						runID:       idemTestRun(runSeq),
						tombstoned:  false,
						expiresAtMS: clk.NowMS() + (24 * time.Hour).Milliseconds(),
					}
				}
				snapBytes := encodeOracleSnap(nextOracle)
				term++
				_, durableLSN, _, _ := s.WALState()
				snapLSN := durableLSN + uint64(1+rng.IntN(5))
				snapHash := rng.Uint64() | 1

				if injectFault {
					// Alternate between failing snapFS staging sync and failing walFS
					// AppendShardReset sync (after idem.snap.tmp and install.inprogress
					// are already durable on snapFS) to exercise both cross-file crash windows.
					if rng.IntN(2) == 0 {
						snapFS.InjectSyncError(sim.ErrInjectedIO, 1)
					} else {
						walFS.InjectSyncError(sim.ErrInjectedIO, 1)
					}
					hasMidRestoreFault = true
					pendingRestoreOracle = nextOracle
				}
				err := s.Restore(snapBytes, term, snapLSN, snapHash)
				snapFS.ClearFaults()
				walFS.ClearFaults()
				if err != nil {
					if !injectFault {
						failf("%s: Restore(lsn=%d): %v", phase, snapLSN, err)
					}
					note("%s: Restore(lsn=%d) failed under injected fault: %v", phase, snapLSN, err)
					return true // trigger crash right after failed Restore
				}
				committedOracle = nextOracle
				hasMidRestoreFault = false
				pendingRestoreOracle = nil
				expectCatchup = false
				note("%s: Restore(lsn=%d keys=%d) ok", phase, snapLSN, len(nextOracle))
				return false
			}

			runPhase := func(s *IdemStore, coord *wal.NodeWALCoordinator, w *wal.WAL, phase string, ops int) {
				// If the store booted with NeedsCatchup() from an interrupted Restore/reset
				// in the previous phase, recover it via Restore first before normal ops.
				if s.NeedsCatchup() {
					snapBytes := encodeOracleSnap(committedOracle)
					term++
					_, durableLSN, _, _ := s.WALState()
					snapLSN := max(durableLSN+1, uint64(1))
					if err := s.Restore(snapBytes, term, snapLSN, rng.Uint64()|1); err != nil {
						failf("%s: catchup Restore: %v", phase, err)
					}
					if s.NeedsCatchup() {
						failf("%s: NeedsCatchup still true after catchup Restore", phase)
					}
					if s.IsFenced() {
						s.Unfence(term)
					}
					hasMidRestoreFault = false
					pendingRestoreOracle = nil
					expectCatchup = false
					note("%s: catchup Restore(lsn=%d keys=%d)", phase, snapLSN, len(committedOracle))
				}

				for i := 0; i < ops; i++ {
					clk.Advance(time.Duration(1+rng.IntN(10)) * time.Millisecond)
					switch roll := rng.IntN(100); {
					case roll < 42:
						// Claim a key.
						k := keys[rng.IntN(len(keys))]
						runSeq++
						runID := idemTestRun(runSeq)
						gotRun, st, err := s.Claim(ctx, "acct", k, runID, 24*time.Hour)
						if err != nil {
							failf("%s: Claim(%s): %v", phase, k, err)
						}
						cur, exists := committedOracle[k]
						switch {
						case !exists:
							if st != IdemClaimCreated || gotRun != runID {
								failf("%s: Claim(%s) on absent key = (%v, %s), want (Created, %s)", phase, k, st, gotRun, runID)
							}
							committedOracle[k] = oracleIdemVal{
								runID:       runID,
								tombstoned:  false,
								expiresAtMS: clk.NowMS() + (24 * time.Hour).Milliseconds(),
							}
						case cur.tombstoned:
							if st != IdemClaimTombstone {
								failf("%s: Claim(%s) on tombstoned key = %v, want Tombstone", phase, k, st)
							}
						default:
							if st != IdemClaimExists || gotRun != cur.runID {
								failf("%s: Claim(%s) on existing key = (%v, %s), want (Exists, %s)", phase, k, st, gotRun, cur.runID)
							}
						}
						note("%s: Claim(%s)=%v", phase, k, st)
					case roll < 64:
						// Tombstone an existing claimed key.
						var liveKeys []string
						for _, k := range keys {
							if v, ok := committedOracle[k]; ok && !v.tombstoned {
								liveKeys = append(liveKeys, k)
							}
						}
						if len(liveKeys) == 0 {
							continue
						}
						k := liveKeys[rng.IntN(len(liveKeys))]
						cur := committedOracle[k]
						tombExp := clk.NowMS() + (24 * time.Hour).Milliseconds()
						if err := s.TombstoneWithRunID(ctx, "acct", k, cur.runID, tombExp); err != nil {
							failf("%s: TombstoneWithRunID(%s): %v", phase, k, err)
						}
						if tombExp > cur.expiresAtMS {
							tombExp = cur.expiresAtMS
						}
						cur.tombstoned = true
						cur.expiresAtMS = tombExp
						committedOracle[k] = cur
						note("%s: Tombstone(%s)", phase, k)
					case roll < 84:
						// ReclaimWAL (persists idem.snap + advances checkpoint) and
						// reclaim sealed WAL segments through the coordinator.
						if err := s.ReclaimWAL(); err != nil {
							failf("%s: ReclaimWAL: %v", phase, err)
						}
						if rng.IntN(2) == 0 {
							_ = w.SealActiveSegment()
						}
						reclaimed, err := coord.Reclaim(0)
						if err != nil {
							failf("%s: coord.Reclaim: %v", phase, err)
						}
						note("%s: ReclaimWAL+Reclaim=%d", phase, reclaimed)
					case roll < 94:
						// Full Restore (clean, or occasionally fault-injected right before crash).
						inject := i >= ops-5 && rng.IntN(3) == 0
						if doRestore(s, inject, phase) {
							return
						}
					default:
						// Exercise AppendShardReset ahead of idem.snap right before crash on a
						// subset of seeds (Phase 1 only) to verify zero silent empty boot.
						if phase == "p1" && i >= ops-4 && len(committedOracle) > 0 && rng.IntN(3) == 0 {
							_, durLSN, _, _ := s.WALState()
							term++
							resetLSN := durLSN + 10
							if err := w.AppendShardReset(idemTestShard, term, resetLSN, rng.Uint64()|1); err != nil {
								failf("%s: AppendShardReset(%d): %v", phase, resetLSN, err)
							}
							expectCatchup = true
							note("%s: unpaired AppendShardReset(lsn=%d)", phase, resetLSN)
							return
						}
					}
				}
			}

			// Phase 1 -> Crash #1 -> Reopen #1 -> Verify.
			s1, coord1, w1 := openStore()
			if _, err := s1.AppendTermBarrier(term); err != nil {
				failf("AppendTermBarrier: %v", err)
			}
			runPhase(s1, coord1, w1, "p1", 25+rng.IntN(20))
			mode1 := crashModes[rng.IntN(len(crashModes))]
			note("CRASH #1 mode=%d", mode1)
			walFS.Crash(mode1)
			snapFS.Crash(mode1)

			s2, coord2, w2 := openStore()
			verifyRecovered(s2, "after-crash-1")

			// Phase 2 -> Crash #2 -> Reopen #2 -> Verify.
			runPhase(s2, coord2, w2, "p2", 25+rng.IntN(20))
			mode2 := crashModes[rng.IntN(len(crashModes))]
			note("CRASH #2 mode=%d", mode2)
			walFS.Crash(mode2)
			snapFS.Crash(mode2)

			s3, coord3, _ := openStore()
			defer func() {
				_ = s3.Close()
				_ = coord3.Close()
			}()
			verifyRecovered(s3, "after-crash-2")
		})
	}
}
