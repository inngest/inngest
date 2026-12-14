package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// TestQueueSnapshotPinHoldsWALFloorAcrossReclaim proves that
// Shard.PinSnapshotWithHandle registers shard.Runtime.PinWAL(actualSnapLSN+1)
// so concurrent WAL reclamation cannot delete tail WAL segments required by a
// follower after restoring the pinned snapshot. Once unpin() runs, reclamation
// immediately frees the pinned WAL floor.
func TestQueueSnapshotPinHoldsWALFloorAcrossReclaim(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_769_700_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(2880))
	coldFS := sim.NewSimFS(sim.NewRand(2881))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)

	// Small WAL segment size (4 KiB) so writes rotate into new WAL segments quickly.
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(4<<10))
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })

	wc := wal.NewNodeWALCoordinator(w, clk)
	t.Cleanup(func() { _ = wc.Close() })

	cs, err := coldqueue.Open(coldqueue.Options{
		FS:     coldFS,
		Clock:  clk,
		SyncIO: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = cs.Close() })

	const shardID uint32 = 2880
	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:     shardID,
		VShard:      coldqueue.VShardID(shardID),
		WAL:         w,
		WALCoord:    wc,
		Cold:        cs,
		Clock:       clk,
		AutoPersist: true,
		MaxKHot:     2,
		MinKHot:     1,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sh.Close() })

	tbl := sh.Table()
	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)
	ptr := makePtr(1, 0, 2880)

	// Seed initial items and take checkpoint 1.
	for i := range 3 {
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("walpin-a-%d", i)),
			GroupID: gid,
			AtMS:    now + int64(i+1),
			Payload: bytes.Repeat([]byte("a"), 512),
		})
		require.NoError(t, err)
	}
	ckpt1, err := sh.FlushAndCheckpoint(ctx)
	require.NoError(t, err)
	require.Greater(t, ckpt1, uint64(0))

	// Pin snapshot at ckpt1 — MUST pin WAL at ckpt1+1.
	_, snapLSN, _, unpin, err := sh.PinSnapshotWithHandle(ckpt1)
	require.NoError(t, err)
	require.Equal(t, ckpt1, snapLSN)
	defer unpin()

	// Write enough subsequent records to roll multiple 4 KiB WAL segments and
	// advance checkpoint past ckpt1.
	for i := range 24 {
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("walpin-b-%d", i)),
			GroupID: gid,
			AtMS:    now + int64(100+i),
			Payload: bytes.Repeat([]byte("b"), 512),
		})
		require.NoError(t, err)
	}
	ckpt2, err := sh.FlushAndCheckpoint(ctx)
	require.NoError(t, err)
	require.Greater(t, ckpt2, ckpt1+10)

	// ReclaimWAL + coordinator WAL reclaim while snapshot pin is held:
	// tail record at snapLSN+1 MUST remain readable!
	require.NoError(t, sh.ReclaimWAL(ctx))
	_, err = wc.Reclaim(0)
	require.NoError(t, err)

	var gotRecs []wal.Record
	err = w.ReplayShardRange(shardID, snapLSN+1, snapLSN+1, func(rec wal.Record) error {
		gotRecs = append(gotRecs, rec)
		return nil
	})
	require.NoError(t, err, "WAL tail at snapLSN+1 (%d) must remain readable while snapshot pin is active", snapLSN+1)
	require.Len(t, gotRecs, 1)
	require.Equal(t, snapLSN+1, gotRecs[0].LSN)
	require.LessOrEqual(t, w.ShardMinRetainedLSN(shardID), snapLSN+1,
		"WAL min retained LSN must not advance past snapLSN+1 while snapshot pin is active")

	// Release snapshot pin; WAL reclamation MUST now drop segments below ckpt2.
	unpin()
	require.NoError(t, sh.ReclaimWAL(ctx))
	reclaimed, err := wc.Reclaim(0)
	require.NoError(t, err)
	require.Greater(t, reclaimed, 0, "expected WAL segments below ckpt2 to be reclaimed after unpin")
}

type queueMutantEdit struct {
	RelPath string
	Anchor  string
	Replace string
}

type queueMutant struct {
	Name       string
	Edits      []queueMutantEdit
	TargetTest string
}

type queueGoOverlay struct {
	Replace map[string]string `json:"Replace"`
}

func queueEnginePkgDir(t testing.TB) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	return filepath.Dir(file)
}

// TestQueueSnapshotGoMutants proves using `go test -overlay` that our Queue
// snapshot and recovery tests genuinely kill high-value behavioral mutants:
//   - QueuePipeline_BugMissingWALPin (U10): omitting PinWAL in Shard.PinSnapshotWithHandle
//   - QueuePipeline_BugMixedCutSkipsCommittedEpochCheck (U1): accepting mixed cuts across checkpoints
//   - PebbleColdIndex_BugQuarantineEACCESFailsRecovery (U3): failing Quarantine on old-entry EACCES
func TestQueueSnapshotGoMutants(t *testing.T) {
	engDir := queueEnginePkgDir(t)
	statestoreRoot := filepath.Dir(filepath.Dir(engDir))

	mutants := []queueMutant{
		{
			Name: "QueuePipeline_BugMissingWALPin",
			Edits: []queueMutantEdit{
				{
					RelPath: "queue/engine/shard.go",
					Anchor:  "\t\twalUnpin = s.rt.PinWAL(walPinLSN)",
					Replace: "\t\t_ = walPinLSN",
				},
			},
			TargetTest: "^TestQueueSnapshotPinHoldsWALFloorAcrossReclaim$",
		},
		{
			Name: "QueuePipeline_BugMixedCutSkipsCommittedEpochCheck",
			Edits: []queueMutantEdit{
				{
					RelPath: "queue/engine/shard_adapter.go",
					Anchor: "\t\tif commEp := a.coldIdx.CommittedEpoch(); commEp != snap.ColdIdxCommittedEpoch {\n" +
						"\t\t\treturn 0, fmt.Errorf(\"statestore/queue: ColdIndex committed epoch %d does not match checkpoint epoch %d: %w\",\n" +
						"\t\t\t\tcommEp, snap.ColdIdxCommittedEpoch, errBadCheckpoint)\n" +
						"\t\t}\n" +
						"\t\tbinding, found, err := a.coldIdx.GetCheckpointCut(snap.ColdIdxCommittedEpoch)\n" +
						"\t\tif err != nil {\n" +
						"\t\t\treturn 0, fmt.Errorf(\"statestore/queue: read ColdIndex cut binding for epoch %d: %w\", snap.ColdIdxCommittedEpoch, err)\n" +
						"\t\t}\n" +
						"\t\tif !found {\n" +
						"\t\t\treturn 0, fmt.Errorf(\"statestore/queue: ColdIndex missing durable cut binding for checkpoint epoch %d: %w\",\n" +
						"\t\t\t\tsnap.ColdIdxCommittedEpoch, errBadCheckpoint)\n" +
						"\t\t}\n" +
						"\t\tif binding.CutID == ([16]byte{}) ||\n" +
						"\t\t\tbinding.CheckpointLSN != os.ckpt.CheckpointLSN ||\n" +
						"\t\t\tbinding.CutID != snap.ColdIdxCutID ||",
					Replace: "\t\tbinding, found, err := a.coldIdx.GetCheckpointCut(snap.ColdIdxCommittedEpoch)\n" +
						"\t\tif err != nil {\n" +
						"\t\t\treturn 0, fmt.Errorf(\"statestore/queue: read ColdIndex cut binding for epoch %d: %w\", snap.ColdIdxCommittedEpoch, err)\n" +
						"\t\t}\n" +
						"\t\tif !found {\n" +
						"\t\t\treturn 0, fmt.Errorf(\"statestore/queue: ColdIndex missing durable cut binding for checkpoint epoch %d: %w\",\n" +
						"\t\t\t\tsnap.ColdIdxCommittedEpoch, errBadCheckpoint)\n" +
						"\t\t}\n" +
						"\t\tif binding.CutID == ([16]byte{}) ||\n" +
						"\t\t\tbinding.CheckpointLSN != os.ckpt.CheckpointLSN ||\n" +
						"\t\t\tbinding.CutID != snap.ColdIdxCutID ||",
				},
			},
			TargetTest: "^TestQueueSnapshotVerifyCutRejectsRealTwoCheckpointMixedCut$",
		},
		{
			Name: "PebbleColdIndex_BugQuarantineEACCESFailsRecovery",
			Edits: []queueMutantEdit{
				{
					RelPath: "internal/pebblesnap/pebblesnap.go",
					Anchor: "\t\t\tif rmErr := m.fs.RemoveAll(full); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {\n" +
						"\t\t\t\tslog.Warn(\"statestore: failed to prune quarantine entry\", append(logAttrs, \"entry\", n, \"err\", rmErr)...)\n" +
						"\t\t\t}",
					Replace: "\t\t\tif rmErr := m.fs.RemoveAll(full); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {\n" +
						"\t\t\t\treturn rmErr\n" +
						"\t\t\t}",
				},
			},
			TargetTest: "^TestAuditWave2_PebbleColdIndexQuarantineEACCESBoundedTermination$",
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
				require.Equal(t, 1, count, "mutant %s anchor in %s matched %d times (must match exactly once)", m.Name, ed.RelPath, count)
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

			overlayData, err := json.Marshal(queueGoOverlay{Replace: replaceMap})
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
			cmd.Dir = engDir
			outBytes, runErr := cmd.CombinedOutput()
			out := string(outBytes)

			require.NotContains(t, out, "[build failed]",
				"mutant %s failed to compile:\n%s", m.Name, out)
			require.NotContains(t, out, "[setup failed]",
				"mutant %s failed setup:\n%s", m.Name, out)
			require.NotContains(t, out, "test timed out",
				"mutant %s timed out:\n%s", m.Name, out)
			killed := strings.Contains(out, "--- FAIL:") || strings.Contains(out, "panic:")
			require.True(t, killed,
				"mutant %s did not produce a clean test failure in %s:\n%s", m.Name, m.TargetTest, out)
			require.Error(t, runErr,
				"MUTANT SURVIVED! %s was NOT detected by %s:\n%s", m.Name, m.TargetTest, out)
		})
	}
}
