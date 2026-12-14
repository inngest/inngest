package cluster

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestSnapshotStage3GoMutants proves that our Stage 3 snapshot transfer,
// WAL-pinning, pinID-isolation, and abort-during-pin tests genuinely kill
// high-value behavioral mutants via `go test -overlay`.
//
// Each mutant asserts:
//  1. Every source anchor matches EXACTLY ONCE (stale anchors fail loudly).
//  2. The mutated package compiles cleanly (no "[build failed]" or "[setup failed]").
//  3. The targeted test fails cleanly with "--- FAIL:" (never timing out).
func TestSnapshotStage3GoMutants(t *testing.T) {
	clusterDir := idemClusterPkgDir(t)
	statestoreRoot := filepath.Dir(clusterDir)

	mutants := []idemMutant{
		{
			Name: "BugKVShardMissingWALPin",
			Edits: []idemMutantEdit{
				{
					RelPath: "cluster/kv_shard.go",
					Anchor:  "\t\t\tpreWalUnpin = s.rt.PinWAL(prePinLSN)",
					Replace: "\t\t\t_ = prePinLSN\n\t\t\tpreWalUnpin = func() {}",
				},
				{
					RelPath: "cluster/kv_shard.go",
					Anchor:  "\t\t\twalUnpin = s.rt.PinWAL(pinLSN)",
					Replace: "\t\t\t_ = pinLSN\n\t\t\twalUnpin = func() {}",
				},
			},
			TargetTest: "^TestSnapshotStage3_WALPinProtectsTailDuringSnapshotSend/DirectPinAndUnpinAll7Factories/kv_pebble$",
		},
		{
			Name: "BugCatchupReuseCacheIgnoresChecksum",
			Edits: []idemMutantEdit{
				{
					RelPath: "cluster/catchup.go",
					Anchor:  "\treturn ok && entry.size == task.size && entry.checksum == task.checksum",
					Replace: "\treturn ok && entry.size == task.size",
				},
			},
			TargetTest: "^TestSnapshotStage3_CatchupReuseCacheChecksFamilySizeAndChecksum$",
		},
		{
			Name: "BugRunSnapshotMissingPinIDBinding",
			Edits: []idemMutantEdit{
				{
					RelPath: "record/engine/replication.go",
					Anchor:  "\tpin := e.snapPins[pinID]\n\tif pin == nil || pin.released || pin.pending {\n\t\te.snapPinMu.Unlock()\n\t\treturn 0, fmt.Errorf(\"engine: snapshot pin %d is not active\", pinID)\n\t}",
					Replace: "\tpin := e.snapPins[pinID]\n\tif pin == nil || pin.released || pin.pending {\n\t\te.snapPinMu.Unlock()\n\t\treturn e.readColdBlockChunk(filename, off, buf)\n\t}",
				},
			},
			TargetTest: "^TestSnapshotStage3_OverlappingPinsStrictPinIDIsolation/run$",
		},
		{
			Name: "BugAbortDuringPinLeaksUnpin",
			Edits: []idemMutantEdit{
				{
					RelPath: "cluster/catchup.go",
					Anchor:  "\t\tif sess.aborted || sess.closed {\n\t\t\tabortErr := sess.abortErr\n\t\t\tsess.mu.Unlock()\n\t\t\tunpin()",
					Replace: "\t\tif sess.aborted || sess.closed {\n\t\t\tabortErr := sess.abortErr\n\t\t\tsess.mu.Unlock()\n\t\t\t_ = unpin",
				},
			},
			TargetTest: "^TestSnapshotStage3_AbortDuringPinReleasesSnapshotAndWALPin/abort_via_CatchupDone$",
		},
	}

	sem := make(chan struct{}, 2)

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
				"-timeout", "30s",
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
