package cluster

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type idemMutantEdit struct {
	// RelPath is relative to the statestore package root (e.g. "cluster/idem_shard.go"
	// or "shard/runtime_stage.go").
	RelPath string
	Anchor  string
	Replace string
}

type idemMutant struct {
	Name       string
	Edits      []idemMutantEdit
	TargetTest string
}

type idemGoOverlay struct {
	Replace map[string]string `json:"Replace"`
}

func idemClusterPkgDir(t testing.TB) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	return filepath.Dir(file)
}

// TestIdemStoreGoMutants proves that our adversarial test suite
// genuinely kills high-value behavioral mutants in IdemStore, Pebble/mem
// snapshots, and shared shard.Runtime integration using `go test -overlay`.
//
// Each mutant asserts:
//  1. Every source anchor matches EXACTLY ONCE (stale anchors fail loudly).
//  2. The mutated package compiles cleanly (no "[build failed]" or "[setup failed]").
//  3. The targeted test fails cleanly with "--- FAIL:" (never timing out).
func TestIdemStoreGoMutants(t *testing.T) {
	clusterDir := idemClusterPkgDir(t)
	statestoreRoot := filepath.Dir(clusterDir)

	mutants := []idemMutant{
		{
			Name: "BugIdemCancelReleasesKeyGateBeforeCommit",
			Edits: []idemMutantEdit{
				{
					RelPath: "cluster/idem_shard.go",
					Anchor:  "\tif err := s.rt.Finish(ctx, staged); err != nil {\n\t\ts.engAdapter.staging.ReleaseOutcome(staged.ID)\n\t\treturn ulid.ULID{}, IdemClaimNotFound, mapIdemShardErr(err)\n\t}",
					Replace: "\tif err := s.rt.Finish(ctx, staged); err != nil {\n\t\ts.releaseKeyGateLSN(mk, staged.ID.LSN)\n\t\ts.engAdapter.staging.ReleaseOutcome(staged.ID)\n\t\treturn ulid.ULID{}, IdemClaimNotFound, mapIdemShardErr(err)\n\t}",
				},
			},
			TargetTest: "^TestIdemAdversarialConcurrentSameKeyClaimCancelKeepsKeyGate/memory/cancel_after_stage_then_commit$",
		},
		{
			Name: "BugIdemStandaloneCancelDeadlocksKeyGate",
			Edits: []idemMutantEdit{
				{
					RelPath: "shard/runtime_stage.go",
					Anchor:  "\t\tif !r.commitTracking.Load() {\n\t\t\t// The record is already durable in the local WAL for this standalone\n\t\t\t// shard. Advance the commit watermark and wake the applier before\n\t\t\t// returning so the record cannot remain stranded uncommitted forever.\n\t\t\t_ = r.finishCommitPrimary(s)\n\t\t}",
					Replace: "\t\tif false && !r.commitTracking.Load() {\n\t\t\t_ = r.finishCommitPrimary(s)\n\t\t}",
				},
				{
					RelPath: "cluster/idem_shard.go",
					Anchor:  "\t\t\t} else if !s.rt.CommitTracking() && s.rt.CommittedLSN() < maxLSN && s.rt.DurableLSN() >= maxLSN {\n\t\t\t\t// Defense-in-depth for standalone shards: if a prior durable\n\t\t\t\t// record somehow stayed uncommitted, advance commit so it can\n\t\t\t\t// apply and release the per-key gate instead of parking forever.\n\t\t\t\ts.rt.AdvanceCommit(maxLSN)\n\t\t\t}",
					Replace: "\t\t\t} else if false && !s.rt.CommitTracking() && s.rt.CommittedLSN() < maxLSN && s.rt.DurableLSN() >= maxLSN {\n\t\t\t\ts.rt.AdvanceCommit(maxLSN)\n\t\t\t}",
				},
			},
			TargetTest: "^TestIdemAdversarialStandaloneCancelNeverDeadlocksKeyGate/memory$",
		},
		{
			Name: "BugIdemFatalHealthHangsKeyGate",
			Edits: []idemMutantEdit{
				{
					RelPath: "cluster/idem_shard.go",
					Anchor:  "\t\t\tselect {\n\t\t\tcase <-waitCh:\n\t\t\tcase <-boundCh:\n\t\t\tcase <-healthCh:\n\t\t\t\tif s.rt.Closed() {",
					Replace: "\t\t\tselect {\n\t\t\tcase <-waitCh:\n\t\t\tcase <-boundCh:\n\t\t\tcase <-(chan struct{})(nil):\n\t\t\t\t_ = healthCh\n\t\t\t\tif s.rt.Closed() {",
				},
			},
			TargetTest: "^TestIdemAdversarialFatalHealthWakesParkedKeyGateWaiter/memory/primary_gate_waiter$",
		},
		{
			Name: "BugIdemTombstoneExtendsExpiry",
			Edits: []idemMutantEdit{
				{
					RelPath: "cluster/idem_shard.go",
					Anchor:  "\t\t\t// Never extend an existing entry's expiration timestamp.\n\t\t\tif targetExp <= 0 || cur.expiresAtMS < targetExp {\n\t\t\t\ttargetExp = cur.expiresAtMS\n\t\t\t}",
					Replace: "\t\t\tif targetExp <= 0 {\n\t\t\t\ttargetExp = cur.expiresAtMS\n\t\t\t}",
				},
			},
			TargetTest: "^TestIdemAdversarialTombstoneNeverExtendsExpiryAndRejectsWrongOwner/memory$",
		},
		{
			Name: "BugIdemTombstoneWrongOwner",
			Edits: []idemMutantEdit{
				{
					RelPath: "cluster/idem_shard.go",
					Anchor:  "\t\t\tif cur.runID != runID {\n\t\t\t\tunlock()\n\t\t\t\tnoOp = true\n\t\t\t\tnoOpLSN = cur.walLSN\n\t\t\t\tif noOpLSN == 0 {\n\t\t\t\t\tnoOpLSN = s.rt.CommittedLSN()\n\t\t\t\t}\n\t\t\t\treturn nil\n\t\t\t}",
					Replace: "\t\t\tif false && cur.runID != runID {\n\t\t\t\tunlock()\n\t\t\t\tnoOp = true\n\t\t\t\tnoOpLSN = cur.walLSN\n\t\t\t\tif noOpLSN == 0 {\n\t\t\t\t\tnoOpLSN = s.rt.CommittedLSN()\n\t\t\t\t}\n\t\t\t\treturn nil\n\t\t\t}",
				},
			},
			TargetTest: "^TestIdemAdversarialTombstoneNeverExtendsExpiryAndRejectsWrongOwner/memory$",
		},
		{
			Name: "BugIdemLookupSkipsWipingCheck",
			Edits: []idemMutantEdit{
				{
					RelPath: "cluster/idem_shard.go",
					Anchor:  "\tif s.rt.Installing() || s.rt.Wiping() {\n\t\treturn ulid.ULID{}, IdemClaimNotFound, engine.ErrFenced\n\t}",
					Replace: "\tif s.rt.Installing() {\n\t\treturn ulid.ULID{}, IdemClaimNotFound, engine.ErrFenced\n\t}",
				},
				{
					RelPath: "cluster/idem_shard.go",
					Anchor:  "\t} else if !errors.Is(err, shard.ErrNeedsCatchup) || s.rt.CommitTracking() || s.rt.Installing() || s.rt.Wiping() || s.rt.Closed() {",
					Replace: "\t} else if !errors.Is(err, shard.ErrNeedsCatchup) || s.rt.CommitTracking() || s.rt.Installing() || s.rt.Closed() {",
				},
				{
					RelPath: "cluster/idem_shard.go",
					Anchor:  "if err != nil && (gen != s.rt.StageGen() || !s.rt.NeedsCatchup() || s.rt.Installing() || s.rt.Wiping() || s.rt.Closed()) {",
					Replace: "if err != nil && (gen != s.rt.StageGen() || !s.rt.NeedsCatchup() || s.rt.Installing() || s.rt.Closed()) {",
				},
			},
			TargetTest: "^TestIdemAdversarialStandaloneLookupDuringWipePauseFastFails/memory$",
		},
		{
			Name: "BugIdemPrefixHashAllowsZeroMetaHash",
			Edits: []idemMutantEdit{
				{
					RelPath: "cluster/idem_shard_adapter.go",
					Anchor: "\t\tif manifest.SnapLSN > 0 && manifest.PrefixHash != 0 {\n" +
						"\t\t\tif s.wal != nil {\n" +
						"\t\t\t\tif snap.metaHash != manifest.PrefixHash {\n" +
						"\t\t\t\t\treturn snap.metaLSN, fmt.Errorf(\"cluster: installed idem snapshot prefix hash 0x%x does not match expected 0x%x: %w\",\n" +
						"\t\t\t\t\t\tsnap.metaHash, manifest.PrefixHash, wal.ErrPrefixHashMismatch)\n" +
						"\t\t\t\t}\n" +
						"\t\t\t} else if snap.metaHash != 0 && snap.metaHash != manifest.PrefixHash {\n" +
						"\t\t\t\treturn snap.metaLSN, fmt.Errorf(\"cluster: installed idem snapshot prefix hash 0x%x does not match expected 0x%x: %w\",\n" +
						"\t\t\t\t\tsnap.metaHash, manifest.PrefixHash, wal.ErrPrefixHashMismatch)\n" +
						"\t\t\t}\n" +
						"\t\t}",
					Replace: "\t\tif snap.metaHash != 0 && manifest.PrefixHash != 0 && snap.metaHash != manifest.PrefixHash {\n" +
						"\t\t\treturn snap.metaLSN, fmt.Errorf(\"cluster: installed idem snapshot prefix hash 0x%x does not match expected 0x%x: %w\",\n" +
						"\t\t\t\tsnap.metaHash, manifest.PrefixHash, wal.ErrPrefixHashMismatch)\n" +
						"\t\t}",
				},
			},
			TargetTest: "^TestIdemAdversarialPrefixHashRejectsZeroMetaHash/pebble$",
		},
		{
			Name: "BugIdemPebbleOpenDBClearsBgFatalErr",
			Edits: []idemMutantEdit{
				{
					RelPath: "cluster/idem_pebble.go",
					Anchor:  "\tp.mgr.RotateInstanceID()\n\tp.instanceID.Store(nextSnapshotInstanceID())\n\treturn db, term, lsn, hash, nil",
					Replace: "\tp.bgFatalErr.Store(nil)\n\tp.mgr.RotateInstanceID()\n\tp.instanceID.Store(nextSnapshotInstanceID())\n\treturn db, term, lsn, hash, nil",
				},
			},
			TargetTest: "^TestIdemAdversarialBgFatalPreservedAcrossFailedInstallAndCutVerifiedBeforeCommit$",
		},
		{
			Name: "BugIdemMemSnapFinalizerSkipsZeroCRC",
			Edits: []idemMutantEdit{
				{
					RelPath: "cluster/idem_mem_snapshot.go",
					Anchor:  "\t\tgotCRC := crc32.Checksum(buf, idemSnapCRC32Table)\n\t\tif gotCRC != expectedChecksum {",
					Replace: "\t\tgotCRC := crc32.Checksum(buf, idemSnapCRC32Table)\n\t\tif expectedChecksum != 0 && gotCRC != expectedChecksum {",
				},
			},
			TargetTest: "^TestIdemAdversarialMemSnapCRCAndZeroLSNPin/memory$",
		},
		{
			Name: "BugIdemApplyUncommitted",
			Edits: []idemMutantEdit{
				{
					RelPath: "shard/list_staging.go",
					Anchor:  "func (s *ListStaging) peekCommittedLocked(upTo uint64, maxItems int, maxBytes int64) []ListEntry {\n\tlimit := min(upTo, s.committedLSN)",
					Replace: "func (s *ListStaging) peekCommittedLocked(upTo uint64, maxItems int, maxBytes int64) []ListEntry {\n\tlimit := upTo",
				},
				{
					RelPath: "shard/list_staging.go",
					Anchor:  "\ts.mu.Lock()\n\tlimit := min(upTo, s.committedLSN)",
					Replace: "\ts.mu.Lock()\n\t_ = upTo\n\tlimit := s.lastLSN",
				},
			},
			TargetTest: "^TestIdemDualBackendCommitWaitAndUncommittedRollback/memory$",
		},
		{
			Name: "BugIdemTruncateBelowCommitted",
			Edits: []idemMutantEdit{
				{
					RelPath: "shard/runtime_follower.go",
					Anchor:  "\tif minAllowed := r.minNonTruncatableLSN(); anchorLSN < minAllowed {",
					Replace: "\tif minAllowed := r.minNonTruncatableLSN(); false && anchorLSN < minAllowed {",
				},
				{
					RelPath: "wal/wal.go",
					Anchor:  "\tif targetLSN < max(persisted, recorded) {",
					Replace: "\tif false && targetLSN < max(persisted, recorded) {",
				},
				{
					RelPath: "wal/wal.go",
					Anchor:  "\t\tif rec.LSN < max(persisted, recorded, pendingAuto) {",
					Replace: "\t\tif false && rec.LSN < max(persisted, recorded, pendingAuto) {",
				},
			},
			TargetTest: "^TestIdemAdversarialTruncateRejectsBelowCommitted$",
		},
		{
			Name: "BugIdemConcurrentClaimRace",
			Edits: []idemMutantEdit{
				{
					RelPath: "cluster/idem_shard.go",
					Anchor:  "\t\tg := st.gates[mk]\n\t\tif g == nil {",
					Replace: "\t\tg := st.gates[mk]\n\t\tif true || g == nil {",
				},
			},
			TargetTest: "^TestIdemAdversarialConcurrentSameKeyClaimCancelKeepsKeyGate/memory/cancel_after_stage_then_commit$",
		},
		{
			Name: "BugIdemU0StageReleasesStageMuBeforeHook",
			Edits: []idemMutantEdit{
				{
					RelPath: "shard/runtime_stage.go",
					Anchor: "\tr.advanceWALLastLSN(sa.LSN)\n\tif onStaged != nil {\n\t\tsim.BuggifyYield(\"shard.stage.before_hook\")\n\t\tif hookErr := onStaged(id); hookErr != nil {\n\t\t\tstageLocked = false\n\t\t\tr.stageMu.RUnlock()\n\t\t\tif !errors.Is(hookErr, ErrClosed) {\n\t\t\t\t// Record is already appended to the WAL; failing to register it\n\t\t\t\t// in engine staging leaves WAL ahead of staging and requires\n\t\t\t\t// fail-closed catchup.\n\t\t\t\tr.latchHealthErr(hookErr)\n\t\t\t\tr.unfenceMu.Lock()\n\t\t\t\tr.latchNeedsCatchupAndFenceLocked()\n\t\t\t\tr.unfenceMu.Unlock()\n\t\t\t\tr.broadcastCommitWaiters()\n\t\t\t\tr.broadcastApplyWaiters()\n\t\t\t}\n\t\t\treturn Staged{}, hookErr\n\t\t}\n\t}\n\tstageLocked = false\n\tr.stageMu.RUnlock()",
					Replace: "\tr.advanceWALLastLSN(sa.LSN)\n\tstageLocked = false\n\tr.stageMu.RUnlock()\n\tif onStaged != nil {\n\t\tsim.BuggifyYield(\"shard.stage.before_hook\")\n\t\tif hookErr := onStaged(id); hookErr != nil {\n\t\t\tif !errors.Is(hookErr, ErrClosed) {\n\t\t\t\tr.latchHealthErr(hookErr)\n\t\t\t\tr.unfenceMu.Lock()\n\t\t\t\tr.latchNeedsCatchupAndFenceLocked()\n\t\t\t\tr.unfenceMu.Unlock()\n\t\t\t\tr.broadcastCommitWaiters()\n\t\t\t\tr.broadcastApplyWaiters()\n\t\t\t}\n\t\t\treturn Staged{}, hookErr\n\t\t}\n\t}",
				},
				{
					RelPath: "shard/list_staging.go",
					Anchor:  "\tif lsn <= s.appliedLSN {\n\t\tif id.Valid() {\n\t\t\terr := fmt.Errorf(\"statestore/shard: ListStaging primary staged record %s <= appliedLSN %d: %w\",\n\t\t\t\tid, s.appliedLSN, wal.ErrNonMonotonicLSN)\n\t\t\tif InvariantsEnabled {\n\t\t\t\tpanic(err)\n\t\t\t}\n\t\t\treturn err\n\t\t}\n\t\t// Replicated/replayed record is already covered by applied state (e.g., duplicate replay).\n\t\treturn nil\n\t}",
					Replace: "\tif lsn <= s.appliedLSN {\n\t\treturn nil\n\t}",
				},
			},
			TargetTest: "^TestIdemAdversarialFenceAndBarrierDuringStageNeverDropsClaim$",
		},
		{
			Name: "BugIdemU0StageWithHookUnlocksEarly",
			Edits: []idemMutantEdit{
				{
					RelPath: "shard/runtime_stage.go",
					Anchor: "\tr.advanceWALLastLSN(sa.LSN)\n\tif onStaged != nil {\n\t\tsim.BuggifyYield(\"shard.stage.before_hook\")\n\t\tif hookErr := onStaged(id); hookErr != nil {\n\t\t\tstageLocked = false\n\t\t\tr.stageMu.RUnlock()\n\t\t\tif !errors.Is(hookErr, ErrClosed) {\n\t\t\t\t// Record is already appended to the WAL; failing to register it\n\t\t\t\t// in engine staging leaves WAL ahead of staging and requires\n\t\t\t\t// fail-closed catchup.\n\t\t\t\tr.latchHealthErr(hookErr)\n\t\t\t\tr.unfenceMu.Lock()\n\t\t\t\tr.latchNeedsCatchupAndFenceLocked()\n\t\t\t\tr.unfenceMu.Unlock()\n\t\t\t\tr.broadcastCommitWaiters()\n\t\t\t\tr.broadcastApplyWaiters()\n\t\t\t}\n\t\t\treturn Staged{}, hookErr\n\t\t}\n\t}\n\tstageLocked = false\n\tr.stageMu.RUnlock()",
					Replace: "\tr.advanceWALLastLSN(sa.LSN)\n\tstageLocked = false\n\tr.stageMu.RUnlock()\n\tif onStaged != nil {\n\t\tsim.BuggifyYield(\"shard.stage.before_hook\")\n\t\tif hookErr := onStaged(id); hookErr != nil {\n\t\t\tif !errors.Is(hookErr, ErrClosed) {\n\t\t\t\tr.latchHealthErr(hookErr)\n\t\t\t\tr.unfenceMu.Lock()\n\t\t\t\tr.latchNeedsCatchupAndFenceLocked()\n\t\t\t\tr.unfenceMu.Unlock()\n\t\t\t\tr.broadcastCommitWaiters()\n\t\t\t\tr.broadcastApplyWaiters()\n\t\t\t}\n\t\t\treturn Staged{}, hookErr\n\t\t}\n\t}",
				},
			},
			TargetTest: "^TestIdemAdversarialFenceAndBarrierDuringStageNeverDropsClaim$",
		},
		{
			Name: "BugIdemReplicatedSkipsKeyGate",
			Edits: []idemMutantEdit{
				{
					RelPath: "cluster/idem_shard_adapter.go",
					Anchor:  "\tif lsn > w.inner.AppliedLSN() {\n\t\tw.store.registerStagedKeyGateLSN(mk, lsn)\n\t}",
					Replace: "\tif false && lsn > w.inner.AppliedLSN() {\n\t\tw.store.registerStagedKeyGateLSN(mk, lsn)\n\t}",
				},
			},
			TargetTest: "^TestIdemAdversarialReplicatedKeyGatePreventsConflictingClaim$",
		},
		{
			Name: "BugIdemTruncateSkipsKeyGateRelease",
			Edits: []idemMutantEdit{
				{
					RelPath: "cluster/idem_shard_adapter.go",
					Anchor:  "\t\tOnTruncate:  s.releaseKeyGatesAbove,",
					Replace: "\t\tOnTruncate:  nil,",
				},
			},
			TargetTest: "^TestIdemAdversarialTruncateReleasesKeyGate$",
		},
	}

	sem := make(chan struct{}, 3)

	for _, m := range mutants {
		m := m
		t.Run(m.Name, func(t *testing.T) {
			t.Parallel()
			sem <- struct{}{}
			defer func() { <-sem }()

			tmpDir := t.TempDir()
			byFile := make(map[string]string)
			for _, ed := range m.Edits {
				origPath := filepath.Join(statestoreRoot, filepath.FromSlash(ed.RelPath))
				src, loaded := byFile[origPath]
				if !loaded {
					rawBytes, err := os.ReadFile(origPath)
					require.NoError(t, err, "read %s", origPath)
					src = string(rawBytes)
				}
				count := strings.Count(src, ed.Anchor)
				require.Equal(t, 1, count, "mutant %s anchor in %s matched %d times (must match exactly once!)", m.Name, ed.RelPath, count)
				byFile[origPath] = strings.Replace(src, ed.Anchor, ed.Replace, 1)
			}

			replaceMap := make(map[string]string, len(byFile))
			idx := 0
			for origPath, mutatedSrc := range byFile {
				mutatedPath := filepath.Join(tmpDir, filepath.Base(origPath)+"."+string(rune('a'+idx))+".go")
				idx++
				require.NoError(t, os.WriteFile(mutatedPath, []byte(mutatedSrc), 0o600))
				replaceMap[origPath] = mutatedPath
			}

			overlayData, err := json.Marshal(idemGoOverlay{Replace: replaceMap})
			require.NoError(t, err)
			overlayPath := filepath.Join(tmpDir, "overlay.json")
			require.NoError(t, os.WriteFile(overlayPath, overlayData, 0o600))

			cmd := exec.Command(
				"go", "test",
				"-overlay", overlayPath,
				"-tags", "lockrank invariants",
				"-timeout", "20s",
				"-count=1",
				"-run", m.TargetTest,
				".",
			)
			cmd.Dir = clusterDir
			outBytes, runErr := cmd.CombinedOutput()
			out := string(outBytes)

			require.NotContains(t, out, "[build failed]",
				"mutant %s failed to compile instead of being killed by %s:\n%s", m.Name, m.TargetTest, out)
			require.NotContains(t, out, "[setup failed]",
				"mutant %s failed setup instead of being killed by %s:\n%s", m.Name, m.TargetTest, out)
			require.NotContains(t, out, "test timed out",
				"mutant %s timed out instead of failing cleanly in %s:\n%s", m.Name, m.TargetTest, out)
			killed := strings.Contains(out, "--- FAIL:") || strings.Contains(out, "panic:")
			require.True(t, killed,
				"mutant %s did not produce a clean test failure in %s:\n%s", m.Name, m.TargetTest, out)
			require.Error(t, runErr,
				"MUTANT SURVIVED! %s was NOT detected by %s:\n%s", m.Name, m.TargetTest, out)
		})
	}
}
