package cluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/partgroup"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine/kvpool"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// -----------------------------------------------------------------------------
// Fault-injecting KV engine wrapper for engine-boundary mutations
// -----------------------------------------------------------------------------

type faultKVEngine struct {
	inner        kvengine.Engine
	onApply      func(inner kvengine.Engine, muts []kvengine.Mutation, lsn uint64, partSeq partition.PartitionSeq, withPartSeq bool) error
	onFlush      func(inner kvengine.Engine) (uint64, error)
	onAppliedLSN func(inner kvengine.Engine) uint64
}

func applyInnerKVEngine(inner kvengine.Engine, muts []kvengine.Mutation, lsn uint64, partSeq partition.PartitionSeq, withPartSeq bool) error {
	if withPartSeq {
		if pse, ok := inner.(kvengine.PartitionSeqEngine); ok {
			return pse.ApplyWithPartitionSeq(muts, lsn, partSeq)
		}
	}
	return inner.Apply(muts, lsn)
}

func (f *faultKVEngine) Apply(muts []kvengine.Mutation, lsn uint64) error {
	if f.onApply != nil {
		return f.onApply(f.inner, muts, lsn, 0, false)
	}
	return f.inner.Apply(muts, lsn)
}

func (f *faultKVEngine) ApplyWithPartitionSeq(muts []kvengine.Mutation, groupLSN uint64, partSeq partition.PartitionSeq) error {
	if f.onApply != nil {
		return f.onApply(f.inner, muts, groupLSN, partSeq, true)
	}
	return applyInnerKVEngine(f.inner, muts, groupLSN, partSeq, true)
}

func (f *faultKVEngine) AppliedLSN() uint64 {
	if f.onAppliedLSN != nil {
		return f.onAppliedLSN(f.inner)
	}
	return f.inner.AppliedLSN()
}

func (f *faultKVEngine) AppliedPartitionSeq() partition.PartitionSeq {
	if pse, ok := f.inner.(kvengine.PartitionSeqEngine); ok {
		return pse.AppliedPartitionSeq()
	}
	return 0
}

func (f *faultKVEngine) Flush() (uint64, error) {
	if f.onFlush != nil {
		return f.onFlush(f.inner)
	}
	return f.inner.Flush()
}

func (f *faultKVEngine) GetMeta(k kvstore.Key) (kvstore.Meta, bool, error) {
	return f.inner.GetMeta(k)
}

func (f *faultKVEngine) Get(k kvstore.Key) (kvstore.Meta, kvengine.Pinned, bool, error) {
	return f.inner.Get(k)
}

func (f *faultKVEngine) GetListItemSeq(k kvstore.Key, itemID string) (uint64, uint32, bool, error) {
	return f.inner.GetListItemSeq(k, itemID)
}

func (f *faultKVEngine) ScanListItems(k kvstore.Key, minSeq, maxSeq uint64, fn func(seq uint64, itemID string, val []byte) bool) error {
	return f.inner.ScanListItems(k, minSeq, maxSeq, fn)
}

func (f *faultKVEngine) ScanMeta(cursor []byte, limit int, fn func(kvstore.Key, kvstore.Meta) bool) ([]byte, error) {
	return f.inner.ScanMeta(cursor, limit, fn)
}

func (f *faultKVEngine) Close() error {
	return f.inner.Close()
}

func runKVPipelineConformHidden(t *testing.T, everystateBin, tracePath string, hidden int) (string, error) {
	t.Helper()
	specDir := kvPipelineSpecDir(t)
	cmd := exec.Command(
		everystateBin,
		"conform",
		"-stutter",
		"-hidden", fmt.Sprint(hidden),
		"-config", filepath.Join(specDir, "KVPipeline_Conformance.cfg"),
		"-trace", tracePath,
		filepath.Join(specDir, "KVPipeline.tla"),
	)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func requireKVPipelineConformHidden(t *testing.T, everystateBin, name string, obs []kvPipelineObs, hidden int) {
	t.Helper()
	tracePath := writeKVPipelineTrace(t, name, obs)
	out, err := runKVPipelineConformHidden(t, everystateBin, tracePath, hidden)
	if err != nil {
		traceBytes, _ := os.ReadFile(tracePath)
		t.Fatalf("everystate conform failed (%v):\n%s\ntrace (%s):\n%s",
			err, out, tracePath, string(traceBytes))
	}
	t.Logf("%s (%d observations): %s", name, len(obs), strings.TrimSpace(out))
}

func requireKVPipelineRejected(t *testing.T, everystateBin, name string, obs []kvPipelineObs, hidden int) {
	t.Helper()
	tracePath := writeKVPipelineTrace(t, name, obs)
	out, err := runKVPipelineConformHidden(t, everystateBin, tracePath, hidden)
	require.Error(t, err, "expected everystate conform to reject mutated trace %s, got output:\n%s", name, out)
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	code := exitErr.ExitCode()
	require.Contains(t, []int{12, 20}, code, "expected exit code 12 or 20, got %d:\n%s", code, out)
	t.Logf("mutated trace %s rejected as expected (exit %d): %s", name, code, strings.TrimSpace(out))
}

// evalKVWALPrefix evaluates all RecKVOp records for trackedKey in WAL prefix
// 1..uptoLSN using the exact deterministic semantics of KVPipeline.tla.
func evalKVWALPrefix(t *testing.T, w *wal.WAL, shardID uint32, trackedKey kvstore.Key, uptoLSN uint64) (kvstore.Meta, []byte, bool) {
	t.Helper()
	if uptoLSN == 0 {
		return kvstore.Meta{}, nil, false
	}
	var (
		meta    kvstore.Meta
		val     []byte
		present bool
	)
	err := w.ReplayShardRange(shardID, 1, uptoLSN, func(rec wal.Record) error {
		payload, ok, decErr := decodeKVWALRecordPayload(rec)
		if decErr != nil {
			return decErr
		}
		if !ok {
			return nil
		}
		muts, decErr := kvengine.DecodeMutations(nil, payload)
		if decErr != nil {
			return decErr
		}
		for _, m := range muts {
			if m.Key != trackedKey {
				continue
			}
			switch m.Op {
			case kvengine.OpPut:
				meta = m.Meta
				val = bytes.Clone(m.Value)
				present = true
			case kvengine.OpDelete:
				meta = kvstore.Meta{}
				val = nil
				present = false
			case kvengine.OpSetMeta:
				if present {
					meta = m.Meta
				}
			}
		}
		return nil
	})
	require.NoError(t, err)
	return meta, val, present
}

func checkEngineMatchesWALPrefix(
	t *testing.T,
	eng kvengine.Engine,
	w *wal.WAL,
	shardID uint32,
	trackedKey kvstore.Key,
	maxAllowedLSN uint64,
) error {
	t.Helper()
	marker := eng.AppliedLSN()
	if marker > maxAllowedLSN {
		return fmt.Errorf("engine applied marker %d exceeds allowed committed LSN %d", marker, maxAllowedLSN)
	}
	wantMeta, wantVal, wantOK := evalKVWALPrefix(t, w, shardID, trackedKey, marker)
	gotMeta, pin, gotOK, err := eng.Get(trackedKey)
	if err != nil {
		return fmt.Errorf("engine Get failed: %w", err)
	}
	gotVal := bytes.Clone(pin.Bytes)
	pin.Release()

	if gotOK != wantOK {
		return fmt.Errorf("engine presence %v != WAL prefix(1..%d) presence %v", gotOK, marker, wantOK)
	}
	if !wantOK {
		return nil
	}
	if gotMeta != wantMeta || !bytes.Equal(gotVal, wantVal) {
		return fmt.Errorf("engine state (meta=%+v val=%q) != WAL prefix(1..%d) (meta=%+v val=%q)",
			gotMeta, gotVal, marker, wantMeta, wantVal)
	}
	return nil
}

func openKVGateGroup(
	t *testing.T,
	clk *sim.SimClock,
	walFS sys.FileStore,
	metaFS sys.FileStore,
	wrapEngine func(kvengine.Engine) kvengine.Engine,
	walOpts ...wal.Option,
) (*KVGroup, *pebblepool.MemPool, *wal.NodeWALCoordinator) {
	t.Helper()
	opts := append([]wal.Option{wal.WithClock(clk), wal.WithPerShardLSN(true)}, walOpts...)
	w, err := wal.Open(walFS, opts...)
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	memPool, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
	require.NoError(t, err)
	sh, err := OpenKVGroup(KVGroupConfig{
		GroupID:          kvTestShard,
		Clock:            clk,
		WALCoord:         coord,
		MemDB:            memPool.DBForGroup(kvTestShard),
		MetaFS:           metaFS,
		CommitTracking:   true,
		DeferEngineApply: true,
		StartFenced:      false,
		wrapEngine:       wrapEngine,
	})
	require.NoError(t, err)
	sh.SetReplicationHook(idemRecordHook(func(_ context.Context, _ wal.Record) error {
		return nil
	}))
	return sh, memPool, coord
}

func stageKVGateGroupOp[T any](
	t *testing.T,
	ctx context.Context,
	sh *KVGroup,
	op func(opCtx context.Context) (T, error),
) *kvPendingStage[T] {
	t.Helper()
	prevDurable := sh.DurableLSN()
	opCtx, cancel := context.WithCancel(ctx)
	done := make(chan kvStageResult[T], 1)
	go func() {
		v, err := op(opCtx)
		done <- kvStageResult[T]{val: v, err: err}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for sh.DurableLSN() <= prevDurable {
		select {
		case res := <-done:
			cancel()
			t.Fatalf("stageKVGroupOp failed before WAL durability: %v", res.err)
		default:
			if time.Now().After(deadline) {
				cancel()
				t.Fatalf("stageKVGroupOp timed out waiting for DurableLSN > %d", prevDurable)
			}
			time.Sleep(time.Millisecond)
		}
	}
	return &kvPendingStage[T]{
		lsn:    sh.DurableLSN(),
		cancel: cancel,
		done:   done,
	}
}

func stageKVGateGroupOpErr(
	t *testing.T,
	ctx context.Context,
	sh *KVGroup,
	op func(opCtx context.Context) error,
) *kvPendingStage[struct{}] {
	t.Helper()
	return stageKVGateGroupOp(t, ctx, sh, func(opCtx context.Context) (struct{}, error) {
		return struct{}{}, op(opCtx)
	})
}

func observeKVGateGroup(
	t *testing.T,
	ctx context.Context,
	rec *kvPipelineRecorder,
	sh *KVGroup,
	coord *wal.NodeWALCoordinator,
	metaFS *sim.SimFS,
	engOverride kvengine.Engine,
	action string,
) {
	t.Helper()
	w := coord.WAL()
	walRecs := rec.readWAL(t, w)
	walCkpt := int(max(uint64(1), w.Checkpoint(rec.shardID)))
	commitLSN := int(sh.CommittedLSN())
	persistedCommit := int(w.PersistedCommittedLSN(rec.shardID))
	fenced := sh.IsFenced()
	lastLSN := int(sh.rt.StagedLSN())

	var engMem kvSpecEng
	if engOverride != nil {
		engMem = readKVSpecEng(t, engOverride, rec.trackedKey, rec.baseMS)
	} else {
		engMem = readKVGroupSpecEng(t, sh, rec.trackedKey, rec.baseMS)
	}
	engDisk := readKVGroupDurableMemSpecEng(t, metaFS, rec.shardID, rec.trackedKey, rec.baseMS)

	marked, err := sh.HasInstallMarker()
	require.NoError(t, err)
	needsCatchup := sh.NeedsCatchup()
	snapPinActive := sh.Runtime().MinActivePinLSN() > 0

	overlay := kvEmptyOverlay()
	overlayBytes := sh.OverlayBytes()
	if overlayBytes > 0 {
		require.Less(t, engMem.Marker, len(walRecs), "non-empty overlay with no WAL records above engMem.marker")
		for i := engMem.Marker + 1; i <= len(walRecs) && i <= kvConformMaxLSN; i++ {
			overlay[i-1] = walRecs[i-1]
		}
	}

	if !fenced && !needsCatchup && commitLSN == len(walRecs) {
		wantVisible := kvEvalVisible(engMem.Entry, overlay)
		gotMeta, gotVal, gErr := sh.Table().Get(ctx, rec.trackedKey, nil)
		if !wantVisible.Present {
			require.ErrorIs(t, gErr, kvstore.ErrNotFound)
		} else {
			require.NoError(t, gErr)
			require.Equal(t, wantVisible.Ver, int(gotMeta.Version))
			require.Equal(t, wantVisible.Val, kvDecodeVal(t, gotVal))
			require.Equal(t, wantVisible.Exp, kvDecodeExp(t, gotMeta.ExpiresAtMS, rec.baseMS))
		}
	}

	st := map[string]any{
		"wal":             walRecs,
		"walCkpt":         walCkpt,
		"quorumCommit":    rec.quorumCommit,
		"commitLSN":       commitLSN,
		"persistedCommit": persistedCommit,
		"fenced":          fenced,
		"lastLSN":         lastLSN,
		"overlay":         overlay,
		"engMem":          engMem,
		"engDisk":         engDisk,
		"snap":            rec.snap,
		"snapPinActive":   snapPinActive,
		"installMarker":   marked,
		"needsCatchup":    needsCatchup,
	}
	if !sh.Runtime().Installing() {
		st["installPhase"] = "none"
	}
	rec.observations = append(rec.observations, kvPipelineObs{
		Action: action,
		State:  st,
	})
}

func importKVGroupPinnedSnapshot(
	t *testing.T,
	sh *KVGroup,
	pinID uint64,
	files []SnapshotFile,
) (kvGroupSnapManifest, *pebblepool.MemPool, *kvpool.Engine) {
	t.Helper()
	blobs := make(map[string][]byte, len(files))
	for _, f := range files {
		buf := make([]byte, f.Size)
		var off int64
		for off < f.Size {
			n, rErr := sh.ReadSnapshotChunkForPin(pinID, f.Family, f.Name, off, buf[off:])
			if rErr != nil && !errors.Is(rErr, io.EOF) {
				t.Fatalf("ReadSnapshotChunkForPin(%d, %s, %d): %v", pinID, f.Name, off, rErr)
			}
			off += int64(n)
			if errors.Is(rErr, io.EOF) {
				break
			}
		}
		require.Equal(t, f.Size, off)
		blobs[f.Name] = buf
	}
	man, err := partgroup.DecodeGroupManifest(blobs[kvGroupSnapManifestName])
	require.NoError(t, err)

	mp, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, nil)
	require.NoError(t, err)
	db := mp.DBForGroup(sh.GroupID())
	for _, pr := range man.Parts {
		it := &kvStreamEntryIterator{Data: blobs[pr.FileName]}
		_, err := pebblepool.ImportMemPartition(context.Background(), db, sh.GroupID(), pr.PartID, pr.Meta, it)
		require.NoError(t, err)
	}
	require.NotEmpty(t, man.Parts)
	h, err := db.OpenPartition(sh.GroupID(), man.Parts[0].PartID)
	require.NoError(t, err)
	eng, err := kvpool.NewMem(h)
	require.NoError(t, err)
	return man, mp, eng
}

// -----------------------------------------------------------------------------
// Gate 1: Four Engine-Boundary Mutation Gates
// -----------------------------------------------------------------------------

func TestGateKVEngineBoundaryMutations(t *testing.T) {
	everystateBin := lookupEverystateBinary(t)

	t.Run("ReclaimPastFlushedLSN", func(t *testing.T) {
		runScenario := func(t *testing.T, mutate bool) (trace []kvPipelineObs, reclaimInvErr error, recoveryErr error) {
			t.Helper()
			ctx := context.Background()
			baseTime := time.Unix(kvConformBaseUnix, 0)
			baseMS := baseTime.UnixMilli()
			clk := sim.NewSimClock(baseTime)
			walFS := sim.NewSimFS(sim.NewRand(3001))
			metaFS := sim.NewSimFS(sim.NewRand(3002))

			// Mutation: omit MetaFS so ReclaimWAL lies about durable flush without
			// persisting kvgroup.memsnap to metaFS, advancing walCkpt past engDisk.marker.
			var groupMetaFS sys.FileStore = metaFS
			if mutate {
				groupMetaFS = nil
			}

			// Small uncompressed WAL segment forces segment 1 (LSN 1) to seal when
			// LSN 2 is written so coord.Reclaim(0) physically deletes segment 1.
			sh, memPool, coord := openKVGateGroup(t, clk, walFS, groupMetaFS, nil, wal.WithSegmentBytes(4096), wal.WithLZ4(false))

			trackedKey := kvTestKey(t, kvstore.KindValue, "gate", "reclaim_k1")
			otherKey := kvTestKey(t, kvstore.KindValue, "gate", "reclaim_other")
			rec := newKVPipelineRecorder(kvTestShard, trackedKey, baseMS)
			observeKVGateGroup(t, ctx, rec, sh, coord, metaFS, nil, "")

			wantVal := kvEncodeVal(1, strings.Repeat("a", 3000))
			p1 := stageKVGateGroupOp(t, ctx, sh, func(opCtx context.Context) (kvstore.Meta, error) {
				return sh.Table().Set(opCtx, kvstore.SetReq{
					Key:   trackedKey,
					Value: wantVal,
					TTL:   kvEncodeTTL(1),
				})
			})
			observeKVGateGroup(t, ctx, rec, sh, coord, metaFS, nil, "StagePut")

			rec.quorumCommit = 1
			sh.SetCommittedLSN(1)
			m1 := p1.waitCommitted(t)
			observeKVGateGroup(t, ctx, rec, sh, coord, metaFS, nil, "AdvanceCommit")

			p2 := stageKVGateGroupOp(t, ctx, sh, func(opCtx context.Context) (kvstore.Meta, error) {
				return sh.Table().Set(opCtx, kvstore.SetReq{
					Key:   otherKey,
					Value: bytes.Repeat([]byte("b"), 3200),
					TTL:   time.Hour,
				})
			})
			observeKVGateGroup(t, ctx, rec, sh, coord, metaFS, nil, "StageOther")

			rec.quorumCommit = 2
			sh.SetCommittedLSN(2)
			p2.waitCommitted(t)
			observeKVGateGroup(t, ctx, rec, sh, coord, metaFS, nil, "AdvanceCommit")

			require.NoError(t, coord.WAL().PersistCommittedAll())
			observeKVGateGroup(t, ctx, rec, sh, coord, metaFS, nil, "PersistCommit")

			require.NoError(t, sh.ApplyPersisted(2))
			require.Equal(t, uint64(2), sh.EngineAppliedLSN())
			observeKVGateGroup(t, ctx, rec, sh, coord, metaFS, nil, "DropApplied")

			require.NoError(t, sh.ReclaimWAL())
			// Snapshot the full logical WAL 1..2 before coord.Reclaim(0)
			// physically deletes sealed segment 1 and persists walCkpt = 3.
			walRecsBeforeDelete := rec.readWAL(t, coord.WAL())
			deletedSegs, err := coord.Reclaim(0)
			require.NoError(t, err)
			require.GreaterOrEqual(t, deletedSegs, 1, "expected sealed WAL segment to be physically reclaimed")

			walCkpt := coord.WAL().Checkpoint(kvTestShard)
			engMem := readKVGroupSpecEng(t, sh, trackedKey, baseMS)
			engDisk := readKVGroupDurableMemSpecEng(t, metaFS, kvTestShard, trackedKey, baseMS)
			if walCkpt > uint64(engDisk.Marker)+1 {
				reclaimInvErr = fmt.Errorf("walCkpt %d advanced past durable flushed marker %d + 1", walCkpt, engDisk.Marker)
			}

			rec.observations = append(rec.observations, kvPipelineObs{
				Action: "FinishReclaim",
				State: map[string]any{
					"wal":             walRecsBeforeDelete,
					"walCkpt":         int(max(uint64(1), walCkpt)),
					"quorumCommit":    rec.quorumCommit,
					"commitLSN":       int(sh.CommittedLSN()),
					"persistedCommit": int(coord.WAL().PersistedCommittedLSN(kvTestShard)),
					"fenced":          sh.IsFenced(),
					"lastLSN":         int(sh.rt.StagedLSN()),
					"overlay":         kvEmptyOverlay(),
					"engMem":          engMem,
					"engDisk":         engDisk,
					"snap":            rec.snap,
					"snapPinActive":   sh.Runtime().MinActivePinLSN() > 0,
					"installMarker":   false,
					"needsCatchup":    sh.NeedsCatchup(),
					"installPhase":    "none",
				},
			})

			// Power-loss crash drops all unsynced buffers on both WAL and engine FS.
			require.NoError(t, sh.Close())
			require.NoError(t, memPool.Close())
			require.NoError(t, coord.Close())
			walFS.Crash(sim.PowerLossDropAll)
			metaFS.Crash(sim.PowerLossDropAll)

			// Reopen with an unmutated KVGroup to verify committed-prefix recovery.
			sh2, memPool2, coord2 := openKVGateGroup(t, clk, walFS, metaFS, nil, wal.WithSegmentBytes(4096), wal.WithLZ4(false))
			defer func() {
				_ = sh2.Close()
				_ = memPool2.Close()
				_ = coord2.Close()
			}()

			if tbl2 := sh2.Table(); tbl2 == nil {
				recoveryErr = fmt.Errorf("committed key lost after power-loss recovery: shard entered catchup (needsCatchup=%v)", sh2.NeedsCatchup())
			} else if gotMeta, gotVal, gErr := tbl2.Get(ctx, trackedKey, nil); gErr != nil {
				recoveryErr = fmt.Errorf("committed key lost after power-loss recovery: %w", gErr)
			} else if gotMeta.Version != m1.Version || !bytes.Equal(gotVal, wantVal) {
				recoveryErr = fmt.Errorf("committed key mismatch after recovery: meta=%+v", gotMeta)
			}

			return rec.observations, reclaimInvErr, recoveryErr
		}

		// Control: unmutated path passes all checks and everystate conform.
		okTrace, invErr, recErr := runScenario(t, false)
		require.NoError(t, invErr, "unmutated reclaim must not advance past flushed marker")
		require.NoError(t, recErr, "unmutated crash recovery must preserve committed key")
		requireKVPipelineConformHidden(t, everystateBin, "gate_reclaim_past_flushed_control", okTrace, 6)

		// Mutated: skipping flush before advancing walCkpt loses the committed
		// key on power-loss recovery and is rejected by everystate conform.
		mutTrace, mutInvErr, mutRecErr := runScenario(t, true)
		require.Error(t, mutInvErr, "mutated reclaim must violate walCkpt <= engDisk.marker + 1")
		require.Error(t, mutRecErr, "mutated reclaim must lose committed key after power-loss recovery")
		requireKVPipelineRejected(t, everystateBin, "gate_reclaim_past_flushed_mutated", mutTrace, 6)
	})

	t.Run("ApplyUncommittedRecord", func(t *testing.T) {
		runScenario := func(t *testing.T, mutate bool) (trace []kvPipelineObs, invErr error, rollbackErr error) {
			t.Helper()
			ctx := context.Background()
			baseTime := time.Unix(kvConformBaseUnix, 0)
			baseMS := baseTime.UnixMilli()
			clk := sim.NewSimClock(baseTime)
			walFS := sim.NewSimFS(sim.NewRand(3101))
			metaFS := sim.NewSimFS(sim.NewRand(3102))

			var uncommittedRecMu sync.Mutex
			var uncommittedRec *wal.Record
			var shRef *KVGroup

			var wrapEng func(kvengine.Engine) kvengine.Engine
			if mutate {
				// Mutation: when Engine.Apply runs for committed LSN 1, also
				// apply the staged uncommitted LSN 2 above PersistedCommittedLSN.
				wrapEng = func(inner kvengine.Engine) kvengine.Engine {
					return &faultKVEngine{
						inner: inner,
						onApply: func(in kvengine.Engine, muts []kvengine.Mutation, lsn uint64, partSeq partition.PartitionSeq, withPartSeq bool) error {
							if err := applyInnerKVEngine(in, muts, lsn, partSeq, withPartSeq); err != nil {
								return err
							}
							uncommittedRecMu.Lock()
							recCopy := uncommittedRec
							uncommittedRec = nil
							uncommittedRecMu.Unlock()
							if recCopy != nil && recCopy.LSN > lsn {
								payload, ok, decErr := decodeKVWALRecordPayload(*recCopy)
								if decErr != nil {
									return decErr
								}
								if !ok {
									return errors.New("unexpected non-data record for LSN 2")
								}
								extra, decErr := kvengine.DecodeMutations(nil, payload)
								if decErr != nil {
									return decErr
								}
								if err := applyInnerKVEngine(in, extra, recCopy.LSN, partition.PartitionSeq(recCopy.LSN), true); err != nil {
									return err
								}
								if shRef != nil {
									shRef.AdvanceAppliedGroupLSN(recCopy.LSN)
								}
							}
							return nil
						},
					}
				}
			}

			sh, memPool, coord := openKVGateGroup(t, clk, walFS, metaFS, wrapEng)
			shRef = sh
			defer func() {
				_ = sh.Close()
				_ = memPool.Close()
				_ = coord.Close()
			}()

			rec2Ready := make(chan struct{}, 1)
			sh.SetReplicationHook(idemRecordHook(func(_ context.Context, r wal.Record) error {
				if r.LSN == 2 {
					cp := cloneWALRecord(r)
					uncommittedRecMu.Lock()
					uncommittedRec = &cp
					uncommittedRecMu.Unlock()
					select {
					case rec2Ready <- struct{}{}:
					default:
					}
				}
				return nil
			}))

			trackedKey := kvTestKey(t, kvstore.KindValue, "gate", "apply_uncommitted")
			rec := newKVPipelineRecorder(kvTestShard, trackedKey, baseMS)
			observeKVGateGroup(t, ctx, rec, sh, coord, metaFS, nil, "")

			// LSN 1: committed & persisted, still waiting in overlay before Apply.
			p1 := stageKVGateGroupOp(t, ctx, sh, func(opCtx context.Context) (kvstore.Meta, error) {
				return sh.Table().Set(opCtx, kvstore.SetReq{
					Key:   trackedKey,
					Value: kvEncodeVal(1, "committed"),
					TTL:   kvEncodeTTL(1),
				})
			})
			observeKVGateGroup(t, ctx, rec, sh, coord, metaFS, nil, "StagePut")

			rec.quorumCommit = 1
			sh.SetCommittedLSN(1)
			p1.waitCommitted(t)
			observeKVGateGroup(t, ctx, rec, sh, coord, metaFS, nil, "AdvanceCommit")

			require.NoError(t, coord.WAL().PersistCommittedLSN(kvTestShard, 1))
			observeKVGateGroup(t, ctx, rec, sh, coord, metaFS, nil, "PersistCommit")

			var anchor wal.Record
			require.NoError(t, coord.WAL().ReplayShardRange(kvTestShard, 1, 1, func(r wal.Record) error {
				anchor = r
				return nil
			}))

			// LSN 2: staged uncommitted diverged write in WAL + overlay.
			p2 := stageKVGateGroupOp(t, ctx, sh, func(opCtx context.Context) (kvstore.Meta, error) {
				return sh.Table().Set(opCtx, kvstore.SetReq{
					Key:   trackedKey,
					Value: kvEncodeVal(2, "diverged"),
					TTL:   kvEncodeTTL(2),
				})
			})
			select {
			case <-rec2Ready:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for replication hook on LSN 2")
			}
			observeKVGateGroup(t, ctx, rec, sh, coord, metaFS, nil, "StagePut")

			// ApplyPersisted(1) drains only committed LSN 1 in the unmutated path;
			// the mutated engine boundary also leaks uncommitted LSN 2 into engMem.
			require.NoError(t, sh.ApplyPersisted(1))
			if mutate {
				// Record the mutated engine state directly (engMem.marker == 2
				// while persistedCommit == 1 and commitLSN == 1).
				walRecs := rec.readWAL(t, coord.WAL())
				engMem := readKVGroupSpecEng(t, sh, trackedKey, baseMS)
				engDisk := readKVGroupDurableMemSpecEng(t, metaFS, kvTestShard, trackedKey, baseMS)
				rec.observations = append(rec.observations, kvPipelineObs{
					State: map[string]any{
						"wal":             walRecs,
						"walCkpt":         int(max(uint64(1), coord.WAL().Checkpoint(kvTestShard))),
						"quorumCommit":    rec.quorumCommit,
						"commitLSN":       int(sh.CommittedLSN()),
						"persistedCommit": int(coord.WAL().PersistedCommittedLSN(kvTestShard)),
						"fenced":          sh.IsFenced(),
						"lastLSN":         int(sh.rt.StagedLSN()),
						"engMem":          engMem,
						"engDisk":         engDisk,
						"snap":            rec.snap,
						"snapPinActive":   sh.Runtime().MinActivePinLSN() > 0,
						"installMarker":   false,
						"needsCatchup":    sh.NeedsCatchup(),
						"installPhase":    "none",
					},
				})
			} else {
				observeKVGateGroup(t, ctx, rec, sh, coord, metaFS, nil, "")
			}

			part := sh.partition(defaultKVPartitionIDForGroup(kvTestShard))
			require.NotNil(t, part)
			maxAllowed := min(sh.CommittedLSN(), coord.WAL().PersistedCommittedLSN(kvTestShard))
			invErr = checkEngineMatchesWALPrefix(t, part.rawEng, coord.WAL(), kvTestShard, trackedKey, maxAllowed)

			// Fence and truncate the diverged uncommitted tail at LSN 1.
			_, _, _, err := sh.Fence()
			require.NoError(t, err)
			p2.waitUncommittedErr(t)
			if truncErr := sh.TruncateWAL(anchor.Term, 1, anchor.PrefixHash); truncErr != nil {
				require.True(t, mutate, "unmutated TruncateWAL must succeed: %v", truncErr)
				require.ErrorIs(t, truncErr, engine.ErrSuffixAlreadyApplied)
			}
			rollbackErr = sh.RebuildFromWAL(1)

			if rollbackErr == nil {
				sh.Unfence(anchor.Term)
				_, gotVal, gErr := sh.Table().Get(ctx, trackedKey, nil)
				require.NoError(t, gErr)
				require.Equal(t, kvEncodeVal(1, "committed"), gotVal)
			}

			return rec.observations, invErr, rollbackErr
		}

		// Control: unmutated path passes engine-vs-committed-prefix, clean
		// rollback, and everystate conform.
		okTrace, invErr, rollbackErr := runScenario(t, false)
		require.NoError(t, invErr)
		require.NoError(t, rollbackErr)
		requireKVPipelineConformHidden(t, everystateBin, "gate_apply_uncommitted_control", okTrace, 6)

		// Mutated: applying uncommitted LSN 2 violates the committed-prefix
		// invariant, strands RebuildFromWAL with ErrNeedCatchup, and is rejected
		// by everystate conform.
		mutTrace, mutInvErr, mutRollbackErr := runScenario(t, true)
		require.Error(t, mutInvErr, "mutated engine apply must violate committed-prefix invariant")
		require.ErrorIs(t, mutRollbackErr, ErrNeedCatchup, "mutated engine above truncTarget must strand RebuildFromWAL")
		requireKVPipelineRejected(t, everystateBin, "gate_apply_uncommitted_mutated", mutTrace, 6)
	})

	t.Run("BatchWithoutMarker", func(t *testing.T) {
		runScenario := func(t *testing.T, mutate bool) (trace []kvPipelineObs, markerInvErr error, reopenErr error) {
			t.Helper()
			ctx := context.Background()
			baseTime := time.Unix(kvConformBaseUnix, 0)
			baseMS := baseTime.UnixMilli()
			clk := sim.NewSimClock(baseTime)
			walFS := sim.NewSimFS(sim.NewRand(3201))
			metaFS := sim.NewSimFS(sim.NewRand(3202))

			var frozenMarker atomic.Uint64
			var freezeActive atomic.Bool
			var wrappedEng kvengine.Engine

			var wrapEng func(kvengine.Engine) kvengine.Engine
			if mutate {
				// Mutation: after LSN 1 is applied, write batch mutations for
				// LSN 2..4 into the engine while keeping the applied marker LSN
				// frozen at 1 in memory and in the persisted kvgroup.memsnap.
				wrapEng = func(inner kvengine.Engine) kvengine.Engine {
					fe := &faultKVEngine{
						inner: inner,
						onApply: func(in kvengine.Engine, muts []kvengine.Mutation, lsn uint64, partSeq partition.PartitionSeq, withPartSeq bool) error {
							if freezeActive.Load() && len(muts) == 0 && lsn <= in.AppliedLSN() {
								return nil
							}
							if lsn > 1 && !freezeActive.Load() {
								frozenMarker.Store(in.AppliedLSN())
								freezeActive.Store(true)
							}
							return applyInnerKVEngine(in, muts, lsn, partSeq, withPartSeq)
						},
						onAppliedLSN: func(in kvengine.Engine) uint64 {
							if freezeActive.Load() {
								return frozenMarker.Load()
							}
							return in.AppliedLSN()
						},
					}
					wrappedEng = fe
					return fe
				}
			}

			sh, memPool, coord := openKVGateGroup(t, clk, walFS, metaFS, wrapEng)

			trackedKey := kvTestKey(t, kvstore.KindValue, "gate", "batch_no_marker")
			otherKey := kvTestKey(t, kvstore.KindValue, "gate", "batch_no_marker_other")
			rec := newKVPipelineRecorder(kvTestShard, trackedKey, baseMS)
			observeKVGateGroup(t, ctx, rec, sh, coord, metaFS, wrappedEng, "")

			// LSN 1: Put(K) -> Commit -> Persist -> Apply -> Flush.
			p1 := stageKVGateGroupOp(t, ctx, sh, func(opCtx context.Context) (kvstore.Meta, error) {
				return sh.Table().Set(opCtx, kvstore.SetReq{
					Key:   trackedKey,
					Value: kvEncodeVal(1, ""),
					TTL:   kvEncodeTTL(1),
				})
			})
			observeKVGateGroup(t, ctx, rec, sh, coord, metaFS, wrappedEng, "StagePut")

			rec.quorumCommit = 1
			sh.SetCommittedLSN(1)
			p1.waitCommitted(t)
			observeKVGateGroup(t, ctx, rec, sh, coord, metaFS, wrappedEng, "AdvanceCommit")

			require.NoError(t, coord.WAL().PersistCommittedLSN(kvTestShard, 1))
			observeKVGateGroup(t, ctx, rec, sh, coord, metaFS, wrappedEng, "PersistCommit")

			require.NoError(t, sh.ApplyPersisted(1))
			observeKVGateGroup(t, ctx, rec, sh, coord, metaFS, wrappedEng, "DropApplied")

			_, err := sh.flushDBContext(ctx)
			require.NoError(t, err)
			observeKVGateGroup(t, ctx, rec, sh, coord, metaFS, wrappedEng, "FlushEngine")

			// LSN 2: Extend(K) (OpSetMeta), LSN 3: Put(otherKey) to split reopen
			// apply batches so value coalescing does not collapse LSN 2 with LSN 4,
			// LSN 4: Delete(K) (OpDelete).
			p2 := stageKVGateGroupOpErr(t, ctx, sh, func(opCtx context.Context) error {
				return sh.Table().Extend(opCtx, trackedKey, baseMS+kvEncodeTTL(2).Milliseconds())
			})
			observeKVGateGroup(t, ctx, rec, sh, coord, metaFS, wrappedEng, "StageMeta")
			rec.quorumCommit = 2
			sh.SetCommittedLSN(2)
			p2.waitCommitted(t)
			observeKVGateGroup(t, ctx, rec, sh, coord, metaFS, wrappedEng, "AdvanceCommit")

			p3 := stageKVGateGroupOp(t, ctx, sh, func(opCtx context.Context) (kvstore.Meta, error) {
				return sh.Table().Set(opCtx, kvstore.SetReq{
					Key:   otherKey,
					Value: bytes.Repeat([]byte("o"), 128),
					TTL:   time.Hour,
				})
			})
			observeKVGateGroup(t, ctx, rec, sh, coord, metaFS, wrappedEng, "StageOther")
			rec.quorumCommit = 3
			sh.SetCommittedLSN(3)
			p3.waitCommitted(t)
			observeKVGateGroup(t, ctx, rec, sh, coord, metaFS, wrappedEng, "AdvanceCommit")

			p4 := stageKVGateGroupOpErr(t, ctx, sh, func(opCtx context.Context) error {
				return sh.Table().Delete(opCtx, kvstore.DeleteReq{Key: trackedKey})
			})
			observeKVGateGroup(t, ctx, rec, sh, coord, metaFS, wrappedEng, "StageDel")
			rec.quorumCommit = 4
			sh.SetCommittedLSN(4)
			p4.waitCommitted(t)
			observeKVGateGroup(t, ctx, rec, sh, coord, metaFS, wrappedEng, "AdvanceCommit")

			require.NoError(t, coord.WAL().PersistCommittedLSN(kvTestShard, 4))
			observeKVGateGroup(t, ctx, rec, sh, coord, metaFS, wrappedEng, "PersistCommit")

			// Apply LSN 2..4 batch and flush. With the mutation active, K is
			// deleted from the engine while the marker remains stuck at LSN 1.
			require.NoError(t, sh.ApplyPersisted(4))
			_, err = sh.flushDBContext(ctx)
			require.NoError(t, err)
			if mutate && freezeActive.Load() {
				// Overwrite persisted kvgroup.memsnap metadata to simulate a
				// batch flush that wrote mutations without advancing the marker.
				blob, found, lErr := loadKVGroupMemSnapFile(metaFS)
				require.NoError(t, lErr)
				require.True(t, found)
				man, blobs, dErr := partgroup.DecodeGroupMemSnap(blob)
				require.NoError(t, dErr)
				staleLSN := frozenMarker.Load()
				man.SnapLSN = staleLSN
				for i := range man.Parts {
					man.Parts[i].Meta.AppliedGroupLSN = staleLSN
					man.Parts[i].Meta.AppliedPartitionSeq = staleLSN
				}
				mutBlob := partgroup.EncodeGroupMemSnap(man, blobs)
				f, oErr := metaFS.Open(kvGroupMemSnapName)
				require.NoError(t, oErr)
				require.NoError(t, f.Truncate(0))
				_, pErr := f.Pwrite(mutBlob, 0)
				require.NoError(t, pErr)
				require.NoError(t, f.Fdatasync())
				require.NoError(t, f.Close())
				require.NoError(t, metaFS.SyncDir())
			}
			observeKVGateGroup(t, ctx, rec, sh, coord, metaFS, wrappedEng, "")

			var checkEng kvengine.Engine = wrappedEng
			if checkEng == nil {
				part := sh.partition(defaultKVPartitionIDForGroup(kvTestShard))
				require.NotNil(t, part)
				checkEng = part.rawEng
			}
			markerInvErr = checkEngineMatchesWALPrefix(t, checkEng, coord.WAL(), kvTestShard, trackedKey, 4)

			// Crash and reopen on a clean KVGroup: replaying LSN 2 (OpSetMeta)
			// in its own apply batch against an already-deleted key when the
			// marker stayed at 1 creates a corrupt orphan meta (missing value).
			require.NoError(t, sh.Close())
			require.NoError(t, memPool.Close())
			require.NoError(t, coord.Close())
			walFS.Crash(sim.PowerLossDropAll)
			metaFS.Crash(sim.PowerLossDropAll)

			w2, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			coord2 := wal.NewNodeWALCoordinator(w2, clk)
			defer func() { _ = coord2.Close() }()
			memPool2, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
			require.NoError(t, err)
			defer func() { _ = memPool2.Close() }()

			sh2, openErr := OpenKVGroup(KVGroupConfig{
				GroupID:          kvTestShard,
				Clock:            clk,
				WALCoord:         coord2,
				MemDB:            memPool2.DBForGroup(kvTestShard),
				MetaFS:           metaFS,
				ApplyBatchBytes:  64,
				CommitTracking:   true,
				DeferEngineApply: true,
				StartFenced:      true,
				wrapEngine: func(inner kvengine.Engine) kvengine.Engine {
					return &faultKVEngine{
						inner: inner,
						onApply: func(in kvengine.Engine, muts []kvengine.Mutation, lsn uint64, partSeq partition.PartitionSeq, withPartSeq bool) error {
							if err := applyInnerKVEngine(in, muts, lsn, partSeq, withPartSeq); err != nil {
								return err
							}
							for _, m := range muts {
								if m.Op == kvengine.OpSetMeta && m.Key == trackedKey {
									_, pin, ok, gErr := in.Get(trackedKey)
									pin.Release()
									if gErr != nil {
										return gErr
									}
									if !ok {
										return fmt.Errorf("orphan OpSetMeta at LSN %d for missing key", lsn)
									}
								}
							}
							return nil
						},
					}
				},
			})
			reopenErr = openErr
			if sh2 != nil {
				defer func() { _ = sh2.Close() }()
				require.Equal(t, uint64(4), sh2.EngineAppliedLSN())
			}

			return rec.observations, markerInvErr, reopenErr
		}

		// Control: unmutated atomic batch+marker passes marker-vs-state oracle,
		// crash/reopen replay, and everystate conform.
		okTrace, invErr, reopenErr := runScenario(t, false)
		require.NoError(t, invErr)
		require.NoError(t, reopenErr)
		requireKVPipelineConformHidden(t, everystateBin, "gate_batch_without_marker_control", okTrace, kvConformHiddenSteps)

		// Mutated: batch without marker violates EngineEqualsLogPrefix, fails
		// crash/reopen replay of OpSetMeta, and is rejected by everystate conform.
		mutTrace, mutInvErr, mutReopenErr := runScenario(t, true)
		require.Error(t, mutInvErr, "mutated batch without marker must violate marker-vs-state invariant")
		require.Error(t, mutReopenErr, "reopen replay from stale marker must fail on double-applied OpSetMeta")
		requireKVPipelineRejected(t, everystateBin, "gate_batch_without_marker_mutated", mutTrace, kvConformHiddenSteps)
	})

	t.Run("SnapshotAboveCommitPoint", func(t *testing.T) {
		ctx := context.Background()
		baseTime := time.Unix(kvConformBaseUnix, 0)
		baseMS := baseTime.UnixMilli()
		trackedKey := kvTestKey(t, kvstore.KindValue, "gate", "snap_above_commit")

		setupGroup := func(t *testing.T, seed uint64, onRec func(wal.Record)) (*KVGroup, *pebblepool.MemPool, *wal.NodeWALCoordinator, *sim.SimFS, *kvPipelineRecorder) {
			t.Helper()
			clk := sim.NewSimClock(baseTime)
			walFS := sim.NewSimFS(sim.NewRand(seed))
			metaFS := sim.NewSimFS(sim.NewRand(seed + 1))

			sh, memPool, coord := openKVGateGroup(t, clk, walFS, metaFS, nil)
			rec2Ready := make(chan struct{}, 1)
			sh.SetReplicationHook(idemRecordHook(func(_ context.Context, r wal.Record) error {
				if onRec != nil {
					onRec(cloneWALRecord(r))
				}
				if r.LSN == 2 {
					select {
					case rec2Ready <- struct{}{}:
					default:
					}
				}
				return nil
			}))

			rec := newKVPipelineRecorder(kvTestShard, trackedKey, baseMS)
			observeKVGateGroup(t, ctx, rec, sh, coord, metaFS, nil, "")

			// LSN 1: committed, persisted, applied, flushed.
			p1 := stageKVGateGroupOp(t, ctx, sh, func(opCtx context.Context) (kvstore.Meta, error) {
				return sh.Table().Set(opCtx, kvstore.SetReq{
					Key:   trackedKey,
					Value: kvEncodeVal(1, "committed"),
					TTL:   kvEncodeTTL(1),
				})
			})
			observeKVGateGroup(t, ctx, rec, sh, coord, metaFS, nil, "StagePut")

			rec.quorumCommit = 1
			sh.SetCommittedLSN(1)
			p1.waitCommitted(t)
			observeKVGateGroup(t, ctx, rec, sh, coord, metaFS, nil, "AdvanceCommit")

			require.NoError(t, coord.WAL().PersistCommittedLSN(kvTestShard, 1))
			observeKVGateGroup(t, ctx, rec, sh, coord, metaFS, nil, "PersistCommit")

			require.NoError(t, sh.ApplyPersisted(1))
			observeKVGateGroup(t, ctx, rec, sh, coord, metaFS, nil, "DropApplied")

			require.NoError(t, sh.FlushForSnapshot(ctx, 1, 0))

			// LSN 2: staged uncommitted in WAL + overlay (CommittedLSN stays 1).
			p2 := stageKVGateGroupOp(t, ctx, sh, func(opCtx context.Context) (kvstore.Meta, error) {
				return sh.Table().Set(opCtx, kvstore.SetReq{
					Key:   trackedKey,
					Value: kvEncodeVal(2, "uncommitted"),
					TTL:   kvEncodeTTL(2),
				})
			})
			select {
			case <-rec2Ready:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for replication hook on LSN 2")
			}
			observeKVGateGroup(t, ctx, rec, sh, coord, metaFS, nil, "StagePut")
			p2.cancelAndWaitUncommitted(t)

			return sh, memPool, coord, metaFS, rec
		}

		checkSnapMatchesCommitted := func(t *testing.T, snapLSN uint64, snapEng kvengine.Engine, committedLSN uint64, w *wal.WAL) error {
			t.Helper()
			if snapLSN > committedLSN {
				return fmt.Errorf("snapshot LSN %d exceeds committed LSN %d", snapLSN, committedLSN)
			}
			return checkEngineMatchesWALPrefix(t, snapEng, w, kvTestShard, trackedKey, committedLSN)
		}

		// Control: unmutated PinSnapshot exports LSN 1 matching committed prefix.
		shOK, memPoolOK, coordOK, metaFSOK, recOK := setupGroup(t, 3300, nil)
		defer func() {
			_ = shOK.Close()
			_ = memPoolOK.Close()
			_ = coordOK.Close()
		}()
		pinID, pinnedLSN, files, unpin, err := shOK.PinSnapshotWithHandle(1)
		require.NoError(t, err)
		require.Equal(t, uint64(1), pinnedLSN)
		manOK, snapPoolOK, snapEngOK := importKVGroupPinnedSnapshot(t, shOK, pinID, files)
		defer func() {
			_ = snapEngOK.Close()
			_ = snapPoolOK.Close()
		}()
		require.Equal(t, uint64(1), manOK.SnapLSN)
		seOK := readKVSpecEng(t, snapEngOK, trackedKey, baseMS)
		recOK.snap = kvSpecSnap{Valid: true, LSN: seOK.Marker, Entry: seOK.Entry}
		observeKVGateGroup(t, ctx, recOK, shOK, coordOK, metaFSOK, nil, "ExportSnapshot")
		unpin()
		observeKVGateGroup(t, ctx, recOK, shOK, coordOK, metaFSOK, nil, "UnpinSnapshot")

		require.NoError(t, checkSnapMatchesCommitted(t, pinnedLSN, snapEngOK, shOK.CommittedLSN(), coordOK.WAL()))
		requireKVPipelineConformHidden(t, everystateBin, "gate_snapshot_above_commit_control", recOK.observations, 6)

		// Mutated: simulate engine/snapshot state leaking uncommitted LSN 2
		// above CommittedLSN (1). Verify both KVGroup.PinSnapshotWithHandle's
		// direct ErrCatchupAborted guard (+ WAL unpin cleanup) and the snapshot oracle.
		var (
			uncommittedMu  sync.Mutex
			uncommittedRec *wal.Record
		)
		shMut, memPoolMut, coordMut, metaFSMut, recMut := setupGroup(t, 3310, func(r wal.Record) {
			if r.LSN == 2 {
				uncommittedMu.Lock()
				uncommittedRec = &r
				uncommittedMu.Unlock()
			}
		})
		defer func() {
			_ = shMut.Close()
			_ = memPoolMut.Close()
			_ = coordMut.Close()
		}()

		// First pin cleanly to clone the committed LSN 1 state into an isolated
		// engine where we apply uncommitted LSN 2 for the oracle + TLA+ check.
		basePinID, _, baseFiles, baseUnpin, err := shMut.PinSnapshotWithHandle(1)
		require.NoError(t, err)
		_, leakedPool, leakedEng := importKVGroupPinnedSnapshot(t, shMut, basePinID, baseFiles)
		baseUnpin()
		defer func() {
			_ = leakedEng.Close()
			_ = leakedPool.Close()
		}()

		uncommittedMu.Lock()
		r2 := uncommittedRec
		uncommittedMu.Unlock()
		require.NotNil(t, r2)
		payload2, ok, decErr := decodeKVWALRecordPayload(*r2)
		require.NoError(t, decErr)
		require.True(t, ok)
		muts2, err := kvengine.DecodeMutations(nil, payload2)
		require.NoError(t, err)
		require.NoError(t, leakedEng.ApplyWithPartitionSeq(muts2, r2.LSN, partition.PartitionSeq(r2.LSN)))

		// Guard check: if appliedGroupLSN (2) exceeds CommittedLSN (1),
		// KVGroup.PinSnapshotWithHandle MUST reject with ErrCatchupAborted and
		// leave zero active WAL pins.
		shMut.AppliedGroupLSN.Store(2)
		_, _, _, _, pinErr := shMut.PinSnapshotWithHandle(1)
		require.ErrorIs(t, pinErr, ErrCatchupAborted, "KVGroup.PinSnapshotWithHandle must catch snapshot above CommittedLSN")
		require.Zero(t, shMut.Runtime().MinActivePinLSN(), "KVGroup.PinSnapshotWithHandle must unpin WAL on rejected snapshot")
		shMut.AppliedGroupLSN.Store(1)

		// Oracle check: if the commit-point guard were bypassed and the leaked
		// snapshot were exported, both the snapshot-vs-committed-prefix oracle
		// and everystate conform must catch it.
		oracleErr := checkSnapMatchesCommitted(t, leakedEng.AppliedLSN(), leakedEng, shMut.CommittedLSN(), coordMut.WAL())
		require.Error(t, oracleErr, "snapshot-vs-committed-prefix oracle must catch snapshot above CommittedLSN")

		leakedSpec := readKVSpecEng(t, leakedEng, trackedKey, baseMS)
		recMut.snap = kvSpecSnap{Valid: true, LSN: leakedSpec.Marker, Entry: leakedSpec.Entry}
		observeKVGateGroup(t, ctx, recMut, shMut, coordMut, metaFSMut, nil, "")
		requireKVPipelineRejected(t, everystateBin, "gate_snapshot_above_commit_mutated", recMut.observations, 6)
	})
}

// -----------------------------------------------------------------------------
// Simulated 3-node KV cluster harness with persistent SimFS, crash/restart, and
// partitionable MemCoordinator
// -----------------------------------------------------------------------------

type kvGateShardFS struct {
	cold    *sim.SimFS
	aux     *sim.SimFS
	catchup *sim.SimFS
}

type kvGateNodeDisk struct {
	mu       sync.Mutex
	seed     uint64
	walFS    *sim.SimFS
	shards   map[uint32]*kvGateShardFS
	pebbleFS *vfs.MemFS
}

func newKVGateNodeDisk(seed uint64) *kvGateNodeDisk {
	return newKVGateNodeDiskWithPebble(seed, false)
}

func newKVGateNodeDiskWithPebble(seed uint64, usePebble bool) *kvGateNodeDisk {
	d := &kvGateNodeDisk{
		seed:   seed,
		walFS:  sim.NewSimFS(sim.NewRand(seed)),
		shards: make(map[uint32]*kvGateShardFS),
	}
	if usePebble {
		d.pebbleFS = vfs.NewCrashableMem()
	}
	return d
}

func (d *kvGateNodeDisk) currentPebbleFS() vfs.FS {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.pebbleFS == nil {
		return nil
	}
	return d.pebbleFS
}

func (d *kvGateNodeDisk) shardFactory() ShardFSFactory {
	return func(shardID uint32, kind ShardKind) (sys.FileStore, sys.FileStore, sys.FileStore, error) {
		d.mu.Lock()
		defer d.mu.Unlock()
		sfs, ok := d.shards[shardID]
		if !ok {
			base := d.seed + uint64(shardID)*97
			sfs = &kvGateShardFS{
				cold:    sim.NewSimFS(sim.NewRand(base + 1)),
				catchup: sim.NewSimFS(sim.NewRand(base + 3)),
			}
			if kind == ShardKindRun {
				sfs.aux = sim.NewSimFS(sim.NewRand(base + 2))
			}
			d.shards[shardID] = sfs
		}
		if kind == ShardKindKV || kind == ShardKindIdem {
			return sfs.cold, nil, sfs.catchup, nil
		}
		return sfs.cold, sfs.aux, sfs.catchup, nil
	}
}

func (d *kvGateNodeDisk) kvSimFS(shardID uint32) *sim.SimFS {
	d.mu.Lock()
	defer d.mu.Unlock()
	if sfs, ok := d.shards[shardID]; ok {
		return sfs.cold
	}
	return nil
}

func (d *kvGateNodeDisk) crashAll(mode sim.PowerLossMode) {
	d.walFS.Crash(mode)
	d.mu.Lock()
	if d.pebbleFS != nil {
		cfg := vfs.CrashCloneCfg{UnsyncedDataPercent: 0}
		if mode != sim.PowerLossDropAll {
			cfg.UnsyncedDataPercent = 50
			cfg.RNG = rand.New(rand.NewPCG(d.seed, uint64(mode)+1))
		}
		d.pebbleFS = d.pebbleFS.CrashClone(cfg)
	}
	shards := make([]*kvGateShardFS, 0, len(d.shards))
	for _, s := range d.shards {
		shards = append(shards, s)
	}
	d.mu.Unlock()
	for _, s := range shards {
		if s.cold != nil {
			s.cold.Crash(mode)
		}
		if s.aux != nil {
			s.aux.Crash(mode)
		}
		if s.catchup != nil {
			s.catchup.Crash(mode)
		}
	}
}

type kvGatePartCoord struct {
	inner       *MemCoordinator
	partitioned *atomic.Bool
}

func (p *kvGatePartCoord) Table() *Table {
	return p.inner.Table()
}

func (p *kvGatePartCoord) Watch(ctx context.Context, afterVersion uint64) (*Table, error) {
	for {
		tbl, err := p.inner.Watch(ctx, afterVersion)
		if err != nil {
			return nil, err
		}
		if !p.partitioned.Load() {
			return tbl, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Millisecond):
		}
	}
}

func (p *kvGatePartCoord) Propose(ctx context.Context, cmd Command) (*Table, error) {
	if p.partitioned.Load() {
		return nil, ErrPeerUnavailable
	}
	return p.inner.Propose(ctx, cmd)
}

func (p *kvGatePartCoord) Report(ctx context.Context, rep NodeReport) (ReportReply, error) {
	if p.partitioned.Load() {
		return ReportReply{}, ErrPeerUnavailable
	}
	return p.inner.Report(ctx, rep)
}

func (p *kvGatePartCoord) LatestReports() map[string]NodeReportState {
	if p.partitioned.Load() {
		return nil
	}
	return p.inner.LatestReports()
}

func (p *kvGatePartCoord) IsLeader() bool {
	if p.partitioned.Load() {
		return false
	}
	return p.inner.IsLeader()
}

func (p *kvGatePartCoord) LeaderAddr() string {
	return p.inner.LeaderAddr()
}

func (p *kvGatePartCoord) LeaderGraceUntil() time.Duration {
	return p.inner.LeaderGraceUntil()
}

func (p *kvGatePartCoord) Close() error {
	return nil
}

type kvSimClusterOpts struct {
	seed                    uint64
	numKVShards             int
	rf                      int
	clock                   sys.Clock
	leaseTTL                time.Duration
	maxDrift                time.Duration
	reportInterval          time.Duration
	kvCommitPersistInterval time.Duration
	kvSweepInterval         time.Duration
	startController         bool
	nodeDeadAfter           time.Duration
	stepInterval            time.Duration
	usePebble               bool
	kvOverlayBytes          int64
	kvOverlayPressureBytes  int64
	kvMemTableBytes         int
	traceSink               func(TraceEvent)
}

type kvSimCluster struct {
	t         *testing.T
	opts      kvSimClusterOpts
	clk       sys.Clock
	simClk    *sim.SimClock
	coord     *MemCoordinator
	mt        *MemTransport
	ctrl      *Controller
	client    *Client
	ctx       context.Context
	cancel    context.CancelFunc
	nodeOrder []string
	addrs     map[string]string
	azs       map[string]string
	disks     map[string]*kvGateNodeDisk
	nodePart  map[string]*atomic.Bool

	mu          sync.RWMutex
	nodes       map[string]*Node
	nodeCancels map[string]context.CancelFunc
	bootSeq     map[string]int

	catchupStarts       atomic.Int64
	catchupStartRejects atomic.Int64
	catchupDoneRejects  atomic.Int64
}

func newKVSimCluster(t *testing.T, opts kvSimClusterOpts) *kvSimCluster {
	t.Helper()
	if opts.numKVShards == 0 {
		opts.numKVShards = 1
	}
	if opts.rf == 0 {
		opts.rf = 2
	}
	if opts.leaseTTL == 0 {
		opts.leaseTTL = 450 * time.Millisecond
	}
	if opts.maxDrift == 0 {
		opts.maxDrift = 20 * time.Millisecond
	}
	if opts.reportInterval == 0 {
		opts.reportInterval = 60 * time.Millisecond
	}
	if opts.kvCommitPersistInterval == 0 {
		opts.kvCommitPersistInterval = 30 * time.Millisecond
	}
	if opts.kvSweepInterval == 0 {
		opts.kvSweepInterval = DefaultKVSweepInterval
	}
	if opts.nodeDeadAfter == 0 {
		opts.nodeDeadAfter = 450 * time.Millisecond
	}
	if opts.stepInterval == 0 {
		opts.stepInterval = 35 * time.Millisecond
	}

	clk := opts.clock
	var simClk *sim.SimClock
	if clk == nil {
		clk = sys.NewRealClock()
	} else if sc, ok := clk.(*sim.SimClock); ok {
		simClk = sc
	}

	nodeOrder := []string{"n1", "n2", "n3"}
	addrs := map[string]string{"n1": "n1:9000", "n2": "n2:9000", "n3": "n3:9000"}
	azs := map[string]string{"n1": "az-a", "n2": "az-b", "n3": "az-c"}

	mt := NewMemTransport(clk)
	coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   "n1",
		LeaderAddr: addrs["n1"],
		LeaseTTL:   opts.leaseTTL,
		MaxDrift:   opts.maxDrift,
	})

	initNodes := make([]NodeRow, len(nodeOrder))
	for i, id := range nodeOrder {
		initNodes[i] = NodeRow{
			ID:     id,
			Addr:   addrs[id],
			AZ:     azs[id],
			BootID: id + "-boot-1",
			Voter:  true,
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	_, err := coord.Propose(ctx, Command{
		Type:         CmdInit,
		Nodes:        initNodes,
		RF:           opts.rf,
		NumRunShards: 1,
		NumKVShards:  opts.numKVShards,
		LeaseTTLMS:   opts.leaseTTL.Milliseconds(),
		MaxDriftMS:   opts.maxDrift.Milliseconds(),
	})
	if err != nil {
		cancel()
		t.Fatalf("CmdInit: %v", err)
	}

	sc := &kvSimCluster{
		t:           t,
		opts:        opts,
		clk:         clk,
		simClk:      simClk,
		coord:       coord,
		mt:          mt,
		ctx:         ctx,
		cancel:      cancel,
		nodeOrder:   nodeOrder,
		addrs:       addrs,
		azs:         azs,
		disks:       make(map[string]*kvGateNodeDisk, len(nodeOrder)),
		nodePart:    make(map[string]*atomic.Bool, len(nodeOrder)),
		nodes:       make(map[string]*Node, len(nodeOrder)),
		nodeCancels: make(map[string]context.CancelFunc, len(nodeOrder)),
		bootSeq:     make(map[string]int, len(nodeOrder)),
	}

	if opts.startController {
		sc.ctrl = NewController(coord, ControllerConfig{
			Clock:         clk,
			LeaseTTL:      opts.leaseTTL,
			MaxDrift:      opts.maxDrift,
			NodeDeadAfter: opts.nodeDeadAfter,
			StepInterval:  opts.stepInterval,
			ReplaceAfter:  5 * time.Minute,
			TransferPrimaryFunc: func(callCtx context.Context, fromNodeID string, shardID uint32, toNodeID string, expectedTerm uint64) error {
				n := sc.pickLiveNode()
				if n == nil {
					return ErrPeerUnavailable
				}
				return n.SendTransferPrimary(callCtx, fromNodeID, shardID, toNodeID, expectedTerm)
			},
			PrimaryShrinkFunc: func(callCtx context.Context, primaryNodeID string, shardID uint32, targetNodeID string, expectedTerm, expectedEpoch uint64) error {
				n := sc.pickLiveNode()
				if n == nil {
					return ErrPeerUnavailable
				}
				return n.SendPrimaryShrink(callCtx, primaryNodeID, shardID, targetNodeID, expectedTerm, expectedEpoch)
			},
		})
	}

	for i, id := range nodeOrder {
		sc.disks[id] = newKVGateNodeDiskWithPebble(opts.seed+uint64((i+1)*1000), opts.usePebble)
		sc.nodePart[id] = &atomic.Bool{}
		sc.bootSeq[id] = 1
		require.NoError(t, sc.createAndStartNode(id, fmt.Sprintf("%s-boot-1", id)))
	}

	sc.waitAllShardsOpen(10 * time.Second)

	for _, id := range nodeOrder {
		_, err := sc.node(id).SendReport(ctx)
		require.NoError(t, err, "initial SendReport %s", id)
	}

	if sc.ctrl != nil {
		sc.ctrl.Start(ctx)
	}

	seeds := []string{addrs["n1"], addrs["n2"], addrs["n3"]}
	client, err := NewClient(ClientConfig{
		Transport:    mt.Client("client"),
		Seeds:        seeds,
		Clock:        clk,
		MaxRetries:   12,
		RetryBackoff: 15 * time.Millisecond,
	})
	if err != nil {
		sc.close()
		t.Fatalf("NewClient: %v", err)
	}
	sc.client = client
	t.Cleanup(sc.close)
	return sc
}

func (sc *kvSimCluster) node(id string) *Node {
	sc.mu.RLock()
	defer sc.mu.RUnlock()
	return sc.nodes[id]
}

func (sc *kvSimCluster) pickLiveNode() *Node {
	sc.mu.RLock()
	defer sc.mu.RUnlock()
	for _, id := range sc.nodeOrder {
		if n := sc.nodes[id]; n != nil && !sc.nodePart[id].Load() {
			return n
		}
	}
	return nil
}

func (sc *kvSimCluster) createAndStartNode(id, bootID string) error {
	disk := sc.disks[id]
	memTableBytes := sc.opts.kvMemTableBytes
	if memTableBytes == 0 {
		memTableBytes = 4 << 20
	}
	ncfg := NodeConfig{
		NodeID:                     id,
		Addr:                       sc.addrs[id],
		AZ:                         sc.azs[id],
		BootID:                     bootID,
		Clock:                      sc.clk,
		Coordinator:                &kvGatePartCoord{inner: sc.coord, partitioned: sc.nodePart[id]},
		Controller:                 sc.ctrl,
		Transport:                  sc.mt.Client(sc.addrs[id]),
		WALFS:                      disk.walFS,
		ShardFSFactory:             disk.shardFactory(),
		ReportInterval:             sc.opts.reportInterval,
		KeyTTL:                     24 * time.Hour,
		ClaimTTL:                   24 * time.Hour,
		KVUseMemEngine:             !sc.opts.usePebble,
		KVPebbleFS:                 disk.currentPebbleFS(),
		KVCacheBytes:               96 << 20,
		KVMemTableBytes:            memTableBytes,
		KVMinBlockCacheBytes:       8 << 20,
		KVOverlayBytes:             sc.opts.kvOverlayBytes,
		KVOverlayPressureBytes:     sc.opts.kvOverlayPressureBytes,
		KVCommitPersistInterval:    sc.opts.kvCommitPersistInterval,
		KVCommitPersistMinInterval: 5 * time.Millisecond,
		KVSweepInterval:            sc.opts.kvSweepInterval,
		TraceSink:                  sc.opts.traceSink,
		EngineOpts: []engine.Option{
			engine.WithArenaBytes(4 << 20),
			engine.WithMaxOverflowBytes(8 << 20),
			engine.WithMaxRuns(128),
		},
	}

	n, err := NewNode(ncfg)
	if err != nil {
		return err
	}
	nodeCtx, nodeCancel := context.WithCancel(sc.ctx)
	sc.mt.Register(sc.addrs[id], func(rpcCtx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if msgID == MsgCatchupStartReq {
			sc.catchupStarts.Add(1)
		}
		respID, respPayload, rpcErr := n.HandleRPC(rpcCtx, msgID, payload)
		if rpcErr == nil {
			switch respID {
			case MsgCatchupStartResp:
				if resp, decErr := DecodeCatchupStartResp(respPayload); decErr == nil && !resp.OK {
					sc.catchupStartRejects.Add(1)
				}
			case MsgCatchupDoneResp:
				if resp, decErr := DecodeCatchupDoneResp(respPayload); decErr == nil && !resp.OK {
					sc.catchupDoneRejects.Add(1)
				}
			}
		}
		return respID, respPayload, rpcErr
	})
	if err := n.Start(nodeCtx); err != nil {
		nodeCancel()
		sc.mt.Unregister(sc.addrs[id])
		_ = n.Close()
		return err
	}

	sc.mu.Lock()
	sc.nodes[id] = n
	sc.nodeCancels[id] = nodeCancel
	sc.mu.Unlock()
	return nil
}

func (sc *kvSimCluster) isolateNode(id string) {
	sc.nodePart[id].Store(true)
	sc.mt.Isolate(sc.addrs[id])
}

func (sc *kvSimCluster) healNode(id string) {
	sc.nodePart[id].Store(false)
	sc.mt.Unisolate(sc.addrs[id])
}

func (sc *kvSimCluster) crashNode(id string, mode sim.PowerLossMode) {
	sc.t.Helper()
	sc.nodePart[id].Store(true)
	sc.mt.Isolate(sc.addrs[id])
	sc.mt.Unregister(sc.addrs[id])

	sc.mu.Lock()
	cancel := sc.nodeCancels[id]
	delete(sc.nodeCancels, id)
	n := sc.nodes[id]
	delete(sc.nodes, id)
	sc.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	sc.disks[id].crashAll(mode)
	if n != nil {
		_ = n.Close()
	}
}

func (sc *kvSimCluster) restartNode(id string) {
	sc.t.Helper()
	sc.mu.Lock()
	sc.bootSeq[id]++
	bootID := fmt.Sprintf("%s-boot-%d", id, sc.bootSeq[id])
	sc.mu.Unlock()

	sc.nodePart[id].Store(false)
	sc.mt.Unisolate(sc.addrs[id])
	require.NoError(sc.t, sc.createAndStartNode(id, bootID), "restart node %s", id)
}

func (sc *kvSimCluster) disk(id string) *kvGateNodeDisk {
	sc.mu.RLock()
	defer sc.mu.RUnlock()
	return sc.disks[id]
}

func (sc *kvSimCluster) wipeNodeDisk(id string) {
	sc.t.Helper()
	idx := slices.Index(sc.nodeOrder, id)
	require.GreaterOrEqual(sc.t, idx, 0, "unknown node %s", id)
	sc.mu.Lock()
	seq := sc.bootSeq[id] + 1
	sc.disks[id] = newKVGateNodeDiskWithPebble(sc.opts.seed+uint64(seq*7919)+uint64((idx+1)*1000), sc.opts.usePebble)
	sc.mu.Unlock()
}

func (sc *kvSimCluster) assertZeroTailOverflows(t *testing.T) {
	t.Helper()
	tbl := sc.coord.Table()
	for _, id := range sc.nodeOrder {
		n := sc.node(id)
		if n == nil {
			continue
		}
		for _, sid := range tbl.KVShardIDs {
			rep := n.Replica(sid)
			if rep == nil || rep.Tail() == nil {
				continue
			}
			require.Zero(t, rep.Tail().OverflowedSubscribers(),
				"node %s kv shard %d experienced catchup tail subscriber overflow", id, sid)
		}
	}
}

func (sc *kvSimCluster) waitAllShardsOpen(timeout time.Duration) {
	sc.t.Helper()
	kvClusterWaitUntil(sc.t, timeout, "all shards open and synced", func() bool {
		if sc.simClk != nil {
			sc.simClk.Advance(5 * time.Millisecond)
		}
		tbl := sc.coord.Table()
		for _, sr := range tbl.Shards {
			if sr.Primary == "" || sr.MinCommittedTerm < sr.Term {
				return false
			}
			pNode := sc.node(sr.Primary)
			if pNode == nil {
				return false
			}
			rep := pNode.Replica(sr.ShardID)
			if rep == nil || !rep.IsOpen() {
				return false
			}
			for _, peer := range sr.InSync {
				if peer == sr.Primary {
					continue
				}
				peerNode := sc.node(peer)
				if peerNode == nil || peerNode.Replica(sr.ShardID) == nil {
					return false
				}
				if r := rep.Replicator(); r == nil || r.PeerAckedLSN(peer) < 1 {
					return false
				}
			}
		}
		return true
	})
}

func (sc *kvSimCluster) close() {
	if sc.ctrl != nil {
		sc.ctrl.Stop()
	}
	sc.cancel()
	sc.mu.Lock()
	cancels := sc.nodeCancels
	sc.nodeCancels = make(map[string]context.CancelFunc)
	nodes := sc.nodes
	sc.nodes = make(map[string]*Node)
	sc.mu.Unlock()

	for _, cancel := range cancels {
		if cancel != nil {
			cancel()
		}
	}
	for _, id := range sc.nodeOrder {
		sc.mt.Unregister(sc.addrs[id])
		if n := nodes[id]; n != nil {
			_ = n.Close()
		}
	}
	_ = sc.coord.Close()
}

// -----------------------------------------------------------------------------
// Gate 2: Deterministic Chaos Failover, Catchup & Linearizability Gate
// -----------------------------------------------------------------------------

type kvExpectedValState struct {
	present     bool
	version     uint64
	value       []byte
	expiresAtMS int64
	valueLen    uint32
}

type kvKeyHistory struct {
	mu      sync.Mutex
	maxVer  uint64
	cur     kvExpectedValState
	pending *kvExpectedValState // non-nil when an ambiguous write may or may not have committed
}

func (h *kvKeyHistory) completedMaxVer() uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.maxVer
}

func (h *kvKeyHistory) observeVersionSince(ver, minVer uint64) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if ver < minVer {
		return fmt.Errorf("version regressed: got %d < minExpected %d", ver, minVer)
	}
	if ver > h.maxVer {
		h.maxVer = ver
	}
	return nil
}

type kvListItemRecord struct {
	id    string
	seq   uint64
	value []byte
}

type kvExpectedListState struct {
	items       []kvListItemRecord
	lastSeq     uint64
	expiresAtMS int64
}

func (s kvExpectedListState) clone() kvExpectedListState {
	cp := kvExpectedListState{
		lastSeq:     s.lastSeq,
		expiresAtMS: s.expiresAtMS,
		items:       make([]kvListItemRecord, len(s.items)),
	}
	for i, it := range s.items {
		cp.items[i] = kvListItemRecord{
			id:    it.id,
			seq:   it.seq,
			value: bytes.Clone(it.value),
		}
	}
	return cp
}

func (s kvExpectedListState) totalBytes() uint64 {
	var total uint64
	for _, it := range s.items {
		total += uint64(len(it.value))
	}
	return total
}

func (s kvExpectedListState) matchesItems(got []kvstore.Item) bool {
	if len(got) != len(s.items) {
		return false
	}
	for i := range s.items {
		if got[i].ID != s.items[i].id || !bytes.Equal(got[i].Value, s.items[i].value) {
			return false
		}
		if s.items[i].seq > 0 && got[i].Seq != s.items[i].seq {
			return false
		}
	}
	return true
}

func (s kvExpectedListState) matchesPrefix(got []kvstore.Item, maxSeq uint64) error {
	var want []kvListItemRecord
	for _, it := range s.items {
		if it.seq <= maxSeq {
			want = append(want, it)
		}
	}
	if len(got) != len(want) {
		return fmt.Errorf("bounded peek(maxSeq=%d) len=%d != want %d", maxSeq, len(got), len(want))
	}
	for i := range want {
		if got[i].ID != want[i].id || got[i].Seq != want[i].seq || !bytes.Equal(got[i].Value, want[i].value) {
			return fmt.Errorf("bounded peek(maxSeq=%d) item[%d]=(%s,seq=%d) != want (%s,seq=%d)",
				maxSeq, i, got[i].ID, got[i].Seq, want[i].id, want[i].seq)
		}
	}
	return nil
}

type kvListHistory struct {
	mu         sync.Mutex
	maxLastSeq uint64
	removeGen  uint64
	pushedIDs  map[string]struct{}
	removedAt  map[string]uint64
	cur        kvExpectedListState
	pending    *kvExpectedListState
}

func newKVListHistory() *kvListHistory {
	return &kvListHistory{
		pushedIDs: make(map[string]struct{}),
		removedAt: make(map[string]uint64),
	}
}

func (h *kvListHistory) recordPushedID(id string) {
	h.mu.Lock()
	h.pushedIDs[id] = struct{}{}
	h.mu.Unlock()
}

func (h *kvListHistory) markRemovedLocked(id string) {
	h.removeGen++
	h.removedAt[id] = h.removeGen
}

func (h *kvListHistory) completedRemoveGen() uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.removeGen
}

func (h *kvListHistory) completedMaxLastSeq() uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.maxLastSeq
}

// observeLastSeqSince checks real-time monotonicity of Stat.LastSeq: any non-empty
// list observed by an operation invoked after minSeq was already completed must not
// regress below minSeq (kvstore preserves LastSeq on partial Remove and seeds past
// prior LastSeq on recreate after empty/clear/expiry).
func (h *kvListHistory) observeLastSeqSince(seq, minSeq uint64) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if seq > 0 && seq < minSeq {
		return fmt.Errorf("list LastSeq regressed: got %d < minExpected %d", seq, minSeq)
	}
	if seq > h.maxLastSeq {
		h.maxLastSeq = seq
	}
	return nil
}

// verifyPeek checks invariants on a KVListPeek(32) slice without comparing its
// tail item seq against Stat.LastSeq: removing the newest item or keeping >32
// items legitimately leaves items[last].Seq < Stat.LastSeq.
func (h *kvListHistory) verifyPeek(items []kvstore.Item, genBefore uint64) error {
	var prevSeq uint64
	seen := make(map[string]struct{}, len(items))
	for _, it := range items {
		if it.Seq <= prevSeq {
			return fmt.Errorf("non-ascending item seq %d <= %d", it.Seq, prevSeq)
		}
		if _, dup := seen[it.ID]; dup {
			return fmt.Errorf("duplicate item ID %q in Peek response", it.ID)
		}
		seen[it.ID] = struct{}{}
		prevSeq = it.Seq
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	for _, it := range items {
		if _, known := h.pushedIDs[it.ID]; !known {
			return fmt.Errorf("unknown unpushed item %q (seq=%d) in Peek response", it.ID, it.Seq)
		}
		if remGen, removed := h.removedAt[it.ID]; removed && remGen <= genBefore {
			return fmt.Errorf("resurrected item %q (seq=%d) removed at gen %d before Peek gen %d",
				it.ID, it.Seq, remGen, genBefore)
		}
	}
	// Any live item proves Stat.LastSeq reached at least prevSeq.
	if prevSeq > h.maxLastSeq {
		h.maxLastSeq = prevSeq
	}
	return nil
}

func isChaosTransientErr(err error) bool {
	if err == nil {
		return false
	}
	var notPrim *NotPrimaryError
	var wrongShard *WrongShardError
	var notLeader *NotLeaderError
	return errors.Is(err, ErrPeerUnavailable) ||
		errors.Is(err, ErrNotPrimary) ||
		errors.Is(err, engine.ErrFenced) ||
		errors.Is(err, engine.ErrMutationOutcomeUnknown) ||
		errors.Is(err, engine.ErrEngineClosed) ||
		errors.Is(err, ErrReplicaClosed) ||
		errors.Is(err, wal.ErrWALClosed) ||
		errors.Is(err, wal.ErrWALHalted) ||
		errors.Is(err, kvstore.ErrOverlayFull) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, context.Canceled) ||
		errors.As(err, &notPrim) ||
		errors.As(err, &wrongShard) ||
		errors.As(err, &notLeader) ||
		strings.Contains(err.Error(), "context deadline exceeded") ||
		strings.Contains(err.Error(), "context canceled")
}

type kvChaosGateConfig struct {
	seeds                  []uint64
	usePebble              bool
	kvOverlayBytes         int64
	kvOverlayPressureBytes int64
	kvMemTableBytes        int
	mixedPayloads          bool
}

func makeKVChaosPayload(prefix []byte, rng *rand.Rand, maxLarge int, mixed bool) []byte {
	if !mixed {
		return prefix
	}
	var padLen int
	switch rng.IntN(8) {
	case 0, 1:
		// Large payload exercising Pebble value separation, overlay pressure,
		// and multi-chunk snapshot catchup.
		minLarge := maxLarge / 3
		padLen = minLarge + rng.IntN(maxLarge-minLarge+1)
	case 2:
		// Medium payload (4 KiB .. 16 KiB).
		padLen = (4 << 10) + rng.IntN(12<<10)
	case 3:
		// Tiny boundary payload.
		return prefix
	default:
		// Small payload (64 B .. 1 KiB).
		padLen = 64 + rng.IntN(960)
	}
	suffix := fmt.Appendf(nil, "|%08x", rng.Uint32())
	out := make([]byte, len(prefix)+padLen+len(suffix))
	copy(out, prefix)
	fill := byte('a' + rng.IntN(26))
	for i := len(prefix); i < len(prefix)+padLen; i++ {
		out[i] = fill
	}
	copy(out[len(prefix)+padLen:], suffix)
	return out
}

// Note: generic continuous-writer KV durability/catchup chaos (covering both
// KindValue and KindList Push/Peek/Remove with mixed 64B/4KiB/32KiB payloads)
// is covered by the shared 4-kind cluster gates in gate_factory_test.go
// (including TestGateRunIdemContinuousWriterChaosCatchup/kv,
// TestGateAcknowledgedWriteDurabilityChaos/kv,
// TestGateClusterLinearizabilityMultiSeed/kv,
// TestGateUncommittedSuffixDivergenceUnderPartition/kv,
// TestGatePowerLossTornPageAndReorderSubsetDurability/kv, and
// TestAcceptanceTinyLimits/tiny_budget/kv). The tests below retain KV-specific
// CAS/Extend/Delete, list (Push/Overwrite/MaxItems/BoundedPeek/Remove/LastSeq
// monotonicity), MoveShard, and Pebble mixed-payload coverage.
func TestGateKVChaosFailoverCatchupLinearizability(t *testing.T) {
	runGateKVChaosFailoverCatchupLinearizability(t, kvChaosGateConfig{
		seeds: []uint64{101, 202, 303},
	})
}

func TestGateKVChaosFailoverCatchupLinearizabilityPebble(t *testing.T) {
	runGateKVChaosFailoverCatchupLinearizability(t, kvChaosGateConfig{
		seeds:                  []uint64{404, 505},
		usePebble:              true,
		kvOverlayBytes:         512 << 10,
		kvOverlayPressureBytes: 128 << 10,
		kvMemTableBytes:        1 << 20,
		mixedPayloads:          true,
	})
}

func runGateKVChaosFailoverCatchupLinearizability(t *testing.T, cfg kvChaosGateConfig) {
	opTimeout := 400 * time.Millisecond
	if cfg.usePebble {
		opTimeout = 800 * time.Millisecond
	}

	for _, seed := range cfg.seeds {
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			sc := newKVSimCluster(t, kvSimClusterOpts{
				seed:                    seed,
				numKVShards:             4,
				rf:                      2,
				leaseTTL:                280 * time.Millisecond,
				maxDrift:                15 * time.Millisecond,
				reportInterval:          40 * time.Millisecond,
				kvCommitPersistInterval: 25 * time.Millisecond,
				kvSweepInterval:         10 * time.Minute, // avoid background expiry races with worker history
				startController:         true,
				nodeDeadAfter:           300 * time.Millisecond,
				stepInterval:            25 * time.Millisecond,
				usePebble:               cfg.usePebble,
				kvOverlayBytes:          cfg.kvOverlayBytes,
				kvOverlayPressureBytes:  cfg.kvOverlayPressureBytes,
				kvMemTableBytes:         cfg.kvMemTableBytes,
			})
			ctx := context.Background()
			c := sc.client
			tbl := sc.coord.Table()
			require.Len(t, tbl.KVShardIDs, 4)
			if cfg.usePebble {
				for _, sid := range tbl.KVShardIDs {
					sr, ok := tbl.Shard(sid)
					require.True(t, ok)
					pKV := sc.node(sr.Primary).KVShard(sid)
					require.NotNil(t, pKV)
					require.Equal(t, KVGroupPebbleSnapshotEngineTag, pKV.SnapshotEngineTag(), "expected real Pebble backend on shard %d", sid)
				}
			}

			// Allocate 2 value keys and 1 list key per KV shard.
			valKeys := make([]kvstore.Key, 0, 8)
			listKeys := make([]kvstore.Key, 0, 4)
			for _, sid := range tbl.KVShardIDs {
				vk := findKVKeysForShard(t, tbl, sid, kvstore.KindValue, fmt.Sprintf("chaos_v_%d", seed), 2)
				lk := findKVKeysForShard(t, tbl, sid, kvstore.KindList, fmt.Sprintf("chaos_l_%d", seed), 1)
				valKeys = append(valKeys, vk...)
				listKeys = append(listKeys, lk...)
			}

			valHist := make([]*kvKeyHistory, len(valKeys))
			for i := range valHist {
				valHist[i] = &kvKeyHistory{}
			}
			listHist := make([]*kvListHistory, len(listKeys))
			for i := range listHist {
				listHist[i] = newKVListHistory()
			}

			// Seed initial acknowledged state on every key and list before chaos begins.
			baseExp := time.Now().UnixMilli() + int64(2*time.Hour/time.Millisecond)
			for i, k := range valKeys {
				val := fmt.Appendf(nil, "seed-%d-k%d", seed, i)
				exp := baseExp + int64(i*10_000)
				meta, err := c.KVSet(ctx, kvstore.SetReq{
					Key:         k,
					Value:       val,
					Expected:    new(uint64(0)),
					ExpiresAtMS: exp,
				})
				require.NoError(t, err)
				require.NotZero(t, meta.Version)
				valHist[i].cur = kvExpectedValState{
					present:     true,
					version:     meta.Version,
					value:       val,
					expiresAtMS: exp,
					valueLen:    uint32(len(val)),
				}
				valHist[i].maxVer = meta.Version
			}
			for i, lk := range listKeys {
				exp := baseExp + int64(i*10_000)
				itemVal := fmt.Appendf(nil, "seed-item-%d-l%d", seed, i)
				listHist[i].recordPushedID("init-0")
				pushed, err := c.KVListPush(ctx, kvstore.PushReq{
					Key:         lk,
					Item:        kvstore.Item{ID: "init-0", Value: itemVal},
					ExpiresAtMS: exp,
				})
				require.NoError(t, err)
				require.True(t, pushed)
				items, err := c.KVListPeek(ctx, lk, 32, kvstore.NoMaxSeq)
				require.NoError(t, err)
				require.Len(t, items, 1)
				listHist[i].cur = kvExpectedListState{
					items:       []kvListItemRecord{{id: "init-0", seq: items[0].Seq, value: itemVal}},
					lastSeq:     items[0].Seq,
					expiresAtMS: exp,
				}
				listHist[i].maxLastSeq = items[0].Seq
			}

			stopCh := make(chan struct{})
			var (
				workersWG sync.WaitGroup
				errMu     sync.Mutex
				fatalErrs []error
				valOps    atomic.Int64
				listOps   atomic.Int64
				readOps   atomic.Int64
			)
			recordFatal := func(format string, args ...any) {
				errMu.Lock()
				fatalErrs = append(fatalErrs, fmt.Errorf(format, args...))
				errMu.Unlock()
			}
			hasFatal := func() bool {
				errMu.Lock()
				n := len(fatalErrs)
				errMu.Unlock()
				return n > 0
			}

			// Helper to resolve an ambiguous value write via KVGet.
			reconcileVal := func(opCtx context.Context, idx int) bool {
				h := valHist[idx]
				minVer := h.completedMaxVer()
				meta, val, err := c.KVGet(opCtx, valKeys[idx])
				if err != nil {
					if errors.Is(err, kvstore.ErrNotFound) {
						h.mu.Lock()
						defer h.mu.Unlock()
						if h.pending != nil && !h.pending.present {
							h.cur = *h.pending
							h.pending = nil
							return true
						}
						if !h.cur.present {
							h.pending = nil
							return true
						}
						recordFatal("key %d: acknowledged present key (ver=%d) vanished during reconcile", idx, h.cur.version)
						return false
					}
					if isChaosTransientErr(err) {
						return false
					}
					recordFatal("key %d: unexpected reconcile KVGet err: %v", idx, err)
					return false
				}

				if err := h.observeVersionSince(meta.Version, minVer); err != nil {
					recordFatal("key %d: %v", idx, err)
					return false
				}

				h.mu.Lock()
				defer h.mu.Unlock()
				matches := func(s kvExpectedValState) bool {
					if !s.present {
						return false
					}
					if s.version != 0 && meta.Version != s.version {
						return false
					}
					if s.version == 0 && meta.Version <= h.cur.version {
						return false
					}
					return bytes.Equal(val, s.value) && meta.ExpiresAtMS == s.expiresAtMS && meta.ValueLen == s.valueLen
				}
				if h.pending != nil && matches(*h.pending) {
					h.cur = kvExpectedValState{
						present:     true,
						version:     meta.Version,
						value:       bytes.Clone(val),
						expiresAtMS: meta.ExpiresAtMS,
						valueLen:    meta.ValueLen,
					}
					h.pending = nil
					return true
				}
				if matches(h.cur) {
					h.pending = nil
					return true
				}
				recordFatal("key %d: reconcile observed state (ver=%d val=%q exp=%d len=%d) matches neither cur=%+v nor pending=%+v",
					idx, meta.Version, val, meta.ExpiresAtMS, meta.ValueLen, h.cur, h.pending)
				return false
			}

			// 4 concurrent value workers (each owning 2 keys across the 4 shards).
			for w := range 4 {
				workersWG.Add(1)
				go func(workerID int) {
					defer workersWG.Done()
					rng := rand.New(rand.NewPCG(seed+uint64(workerID+1)*73, uint64(workerID+17)))
					owned := []int{workerID * 2, workerID*2 + 1}
					iter := 0
					for !hasFatal() {
						select {
						case <-stopCh:
							return
						default:
						}
						iter++
						idx := owned[iter%len(owned)]
						k := valKeys[idx]
						h := valHist[idx]
						opCtx, cancel := context.WithTimeout(ctx, opTimeout)

						h.mu.Lock()
						needReconcile := h.pending != nil
						cur := h.cur
						maxVer := h.maxVer
						h.mu.Unlock()

						if needReconcile {
							ok := reconcileVal(opCtx, idx)
							cancel()
							if !ok {
								time.Sleep(5 * time.Millisecond)
							}
							continue
						}

						if !cur.present {
							// Recreate with Expected == 0; new version MUST strictly
							// exceed every previous version observed for this key.
							newVal := makeKVChaosPayload(fmt.Appendf(nil, "w%d-recreate-%d-%d", workerID, iter, rng.Uint32()), rng, 128<<10, cfg.mixedPayloads)
							newExp := baseExp + int64((iter+1)*1000)
							cand := kvExpectedValState{
								present:     true,
								version:     0, // unknown until acked; must be > maxVer
								value:       newVal,
								expiresAtMS: newExp,
								valueLen:    uint32(len(newVal)),
							}
							meta, err := c.KVSet(opCtx, kvstore.SetReq{
								Key:         k,
								Value:       newVal,
								Expected:    new(uint64(0)),
								ExpiresAtMS: newExp,
							})
							cancel()
							if err != nil {
								if isChaosTransientErr(err) {
									h.mu.Lock()
									h.pending = &cand
									h.mu.Unlock()
									time.Sleep(5 * time.Millisecond)
									continue
								}
								recordFatal("key %d: recreate KVSet unexpected err: %v", idx, err)
								return
							}
							if meta.Version <= maxVer {
								recordFatal("key %d: recreated version %d did not strictly exceed prior max %d", idx, meta.Version, maxVer)
								return
							}
							if meta.ValueLen != uint32(len(newVal)) || meta.ExpiresAtMS != newExp {
								recordFatal("key %d: recreated meta mismatch: %+v", idx, meta)
								return
							}
							h.mu.Lock()
							h.maxVer = meta.Version
							h.cur = kvExpectedValState{
								present:     true,
								version:     meta.Version,
								value:       newVal,
								expiresAtMS: newExp,
								valueLen:    meta.ValueLen,
							}
							h.mu.Unlock()
							valOps.Add(1)
							continue
						}

						switch rng.IntN(5) {
						case 0, 1:
							// CAS update with Expected == cur.version.
							newVal := makeKVChaosPayload(fmt.Appendf(nil, "w%d-v%d-i%d-%d", workerID, cur.version+1, iter, rng.Uint32()), rng, 128<<10, cfg.mixedPayloads)
							newExp := cur.expiresAtMS + int64(500+rng.IntN(2000))
							cand := kvExpectedValState{
								present:     true,
								version:     cur.version + 1,
								value:       newVal,
								expiresAtMS: newExp,
								valueLen:    uint32(len(newVal)),
							}
							meta, err := c.KVSet(opCtx, kvstore.SetReq{
								Key:         k,
								Value:       newVal,
								Expected:    new(cur.version),
								ExpiresAtMS: newExp,
							})
							cancel()
							if err != nil {
								if isChaosTransientErr(err) {
									h.mu.Lock()
									h.pending = &cand
									h.mu.Unlock()
									time.Sleep(5 * time.Millisecond)
									continue
								}
								recordFatal("key %d: CAS KVSet(exp=%d) unexpected err: %v", idx, cur.version, err)
								return
							}
							if meta.Version != cur.version+1 || meta.ValueLen != uint32(len(newVal)) || meta.ExpiresAtMS != newExp {
								recordFatal("key %d: CAS KVSet meta mismatch got=%+v want ver=%d exp=%d len=%d",
									idx, meta, cur.version+1, newExp, len(newVal))
								return
							}
							h.mu.Lock()
							h.maxVer = meta.Version
							h.cur = cand
							h.mu.Unlock()
							valOps.Add(1)

						case 2:
							// KVExtend: test both earlier no-op and later advance;
							// Version and ValueLen must be preserved, expiry never earlier.
							var targetExp int64
							if iter%3 == 0 {
								targetExp = cur.expiresAtMS - 5000 // must be no-op
							} else {
								targetExp = cur.expiresAtMS + int64(1000+rng.IntN(3000))
							}
							wantExp := max(cur.expiresAtMS, targetExp)
							cand := cur
							cand.expiresAtMS = wantExp

							err := c.KVExtend(opCtx, k, targetExp)
							cancel()
							if err != nil {
								if isChaosTransientErr(err) {
									h.mu.Lock()
									h.pending = &cand
									h.mu.Unlock()
									time.Sleep(5 * time.Millisecond)
									continue
								}
								recordFatal("key %d: KVExtend unexpected err: %v", idx, err)
								return
							}
							h.mu.Lock()
							h.cur = cand
							h.mu.Unlock()
							valOps.Add(1)

						case 3:
							// KVGet verification of exact acknowledged state.
							meta, val, err := c.KVGet(opCtx, k)
							cancel()
							if err != nil {
								if isChaosTransientErr(err) {
									time.Sleep(5 * time.Millisecond)
									continue
								}
								recordFatal("key %d: KVGet acknowledged key failed: %v", idx, err)
								return
							}
							if meta.Version != cur.version || !bytes.Equal(val, cur.value) ||
								meta.ExpiresAtMS != cur.expiresAtMS || meta.ValueLen != cur.valueLen {
								recordFatal("key %d: KVGet mismatch got=(ver=%d val=%q exp=%d len=%d) want=(ver=%d val=%q exp=%d len=%d)",
									idx, meta.Version, val, meta.ExpiresAtMS, meta.ValueLen,
									cur.version, cur.value, cur.expiresAtMS, cur.valueLen)
								return
							}
							valOps.Add(1)

						case 4:
							// Delete with Expected + ExpectedExpiresAtMS (first check
							// stale expiry rejection periodically, then delete cleanly).
							if iter%4 == 0 {
								staleExp := cur.expiresAtMS - 1
								err := c.KVDelete(opCtx, kvstore.DeleteReq{
									Key:                 k,
									Expected:            new(cur.version),
									ExpectedExpiresAtMS: new(staleExp),
								})
								if err != nil && !errors.Is(err, kvstore.ErrConflict) && !isChaosTransientErr(err) {
									cancel()
									recordFatal("key %d: stale expiry KVDelete unexpected err: %v", idx, err)
									return
								}
								if err == nil {
									cancel()
									recordFatal("key %d: stale expiry KVDelete unexpectedly succeeded", idx)
									return
								}
							}

							cand := kvExpectedValState{present: false}
							err := c.KVDelete(opCtx, kvstore.DeleteReq{
								Key:                 k,
								Expected:            new(cur.version),
								ExpectedExpiresAtMS: new(cur.expiresAtMS),
							})
							cancel()
							if err != nil {
								if isChaosTransientErr(err) {
									h.mu.Lock()
									h.pending = &cand
									h.mu.Unlock()
									time.Sleep(5 * time.Millisecond)
									continue
								}
								recordFatal("key %d: KVDelete(ver=%d,exp=%d) unexpected err: %v", idx, cur.version, cur.expiresAtMS, err)
								return
							}
							h.mu.Lock()
							h.cur = cand
							h.mu.Unlock()
							valOps.Add(1)
						default:
							cancel()
						}
						time.Sleep(time.Millisecond)
					}
				}(w)
			}

			// Helper to resolve an ambiguous list write via KVListStat + KVListPeek.
			reconcileList := func(opCtx context.Context, idx int) bool {
				h := listHist[idx]
				lk := listKeys[idx]
				minLastSeq := h.completedMaxLastSeq()
				st, err := c.KVListStat(opCtx, lk)
				if err != nil {
					if isChaosTransientErr(err) {
						return false
					}
					recordFatal("list %d: reconcile KVListStat err: %v", idx, err)
					return false
				}
				items, err := c.KVListPeek(opCtx, lk, 64, kvstore.NoMaxSeq)
				if err != nil {
					if isChaosTransientErr(err) {
						return false
					}
					recordFatal("list %d: reconcile KVListPeek err: %v", idx, err)
					return false
				}
				if err := h.observeLastSeqSince(st.LastSeq, minLastSeq); err != nil {
					recordFatal("list %d: %v", idx, err)
					return false
				}

				h.mu.Lock()
				defer h.mu.Unlock()
				if h.pending != nil && h.pending.matchesItems(items) {
					next := kvExpectedListState{
						items:       make([]kvListItemRecord, len(items)),
						lastSeq:     st.LastSeq,
						expiresAtMS: st.ExpiresAtMS,
					}
					presentIDs := make(map[string]struct{}, len(items))
					for i, it := range items {
						next.items[i] = kvListItemRecord{id: it.ID, seq: it.Seq, value: bytes.Clone(it.Value)}
						presentIDs[it.ID] = struct{}{}
					}
					for _, prev := range h.cur.items {
						if _, ok := presentIDs[prev.id]; !ok {
							h.markRemovedLocked(prev.id)
						}
					}
					h.cur = next
					h.pending = nil
					return true
				}
				if h.cur.matchesItems(items) {
					h.pending = nil
					return true
				}
				recordFatal("list %d: reconcile observed %d items (lastSeq=%d) matches neither cur (%d items) nor pending",
					idx, len(items), st.LastSeq, len(h.cur.items))
				return false
			}

			// 4 concurrent list workers (1 per KV shard).
			for l := range 4 {
				workersWG.Add(1)
				go func(listIdx int) {
					defer workersWG.Done()
					rng := rand.New(rand.NewPCG(seed+uint64(listIdx+1)*137, uint64(listIdx+31)))
					lk := listKeys[listIdx]
					h := listHist[listIdx]
					iter := 0
					for !hasFatal() {
						select {
						case <-stopCh:
							return
						default:
						}
						iter++
						opCtx, cancel := context.WithTimeout(ctx, opTimeout)

						h.mu.Lock()
						needReconcile := h.pending != nil
						cur := h.cur.clone()
						maxSeq := h.maxLastSeq
						h.mu.Unlock()

						if needReconcile {
							ok := reconcileList(opCtx, listIdx)
							cancel()
							if !ok {
								time.Sleep(5 * time.Millisecond)
							}
							continue
						}

						action := rng.IntN(5)
						if len(cur.items) == 0 {
							action = 0 // push when empty
						} else if len(cur.items) >= 8 {
							action = 3 // trim via remove
						}

						switch action {
						case 0:
							// Push new item (and test MaxItems cap occasionally).
							if len(cur.items) >= 2 && iter%5 == 0 {
								_, capErr := c.KVListPush(opCtx, kvstore.PushReq{
									Key:      lk,
									Item:     kvstore.Item{ID: fmt.Sprintf("cap-%d", iter), Value: []byte("blocked")},
									MaxItems: len(cur.items),
								})
								if capErr != nil && !errors.Is(capErr, kvstore.ErrFull) && !isChaosTransientErr(capErr) {
									cancel()
									recordFatal("list %d: MaxItems cap check unexpected err: %v", listIdx, capErr)
									return
								}
								if capErr == nil {
									cancel()
									recordFatal("list %d: MaxItems cap check unexpectedly succeeded", listIdx)
									return
								}
							}

							id := fmt.Sprintf("it-%d-%d", iter, rng.IntN(10000))
							val := makeKVChaosPayload(fmt.Appendf(nil, "l%d-v%d", listIdx, iter), rng, 64<<10, cfg.mixedPayloads)
							exp := baseExp + int64((iter+1)*1000)

							cand := cur.clone()
							cand.items = append(cand.items, kvListItemRecord{id: id, seq: 0, value: val})
							cand.expiresAtMS = exp

							h.recordPushedID(id)
							pushed, err := c.KVListPush(opCtx, kvstore.PushReq{
								Key:         lk,
								Item:        kvstore.Item{ID: id, Value: val},
								ExpiresAtMS: exp,
							})
							if err != nil {
								cancel()
								if isChaosTransientErr(err) {
									h.mu.Lock()
									h.pending = &cand
									h.mu.Unlock()
									time.Sleep(5 * time.Millisecond)
									continue
								}
								recordFatal("list %d: KVListPush unexpected err: %v", listIdx, err)
								return
							}
							if !pushed {
								cancel()
								recordFatal("list %d: KVListPush new item %q returned pushed=false", listIdx, id)
								return
							}
							// Read back exact assigned Seq so causal prefix checks are exact.
							st, sErr := c.KVListStat(opCtx, lk)
							cancel()
							if sErr != nil {
								if isChaosTransientErr(sErr) {
									h.mu.Lock()
									h.pending = &cand
									h.mu.Unlock()
									time.Sleep(5 * time.Millisecond)
									continue
								}
								recordFatal("list %d: post-push KVListStat err: %v", listIdx, sErr)
								return
							}
							if st.LastSeq <= maxSeq {
								recordFatal("list %d: post-push LastSeq %d did not strictly exceed prior max %d", listIdx, st.LastSeq, maxSeq)
								return
							}
							cand.items[len(cand.items)-1].seq = st.LastSeq
							cand.lastSeq = st.LastSeq
							h.mu.Lock()
							if st.LastSeq > h.maxLastSeq {
								h.maxLastSeq = st.LastSeq
							}
							h.cur = cand
							h.mu.Unlock()
							listOps.Add(1)

						case 1:
							// Overwrite existing item: must preserve arrival position and Seq.
							targetIdx := rng.IntN(len(cur.items))
							target := cur.items[targetIdx]
							newVal := makeKVChaosPayload(fmt.Appendf(nil, "ow-%d-%d", listIdx, iter), rng, 64<<10, cfg.mixedPayloads)
							exp := baseExp + int64((iter+1)*1000)
							cand := cur.clone()
							cand.items[targetIdx].value = newVal
							cand.expiresAtMS = exp

							pushed, err := c.KVListPush(opCtx, kvstore.PushReq{
								Key:         lk,
								Item:        kvstore.Item{ID: target.id, Value: newVal},
								Overwrite:   true,
								ExpiresAtMS: exp,
							})
							cancel()
							if err != nil {
								if isChaosTransientErr(err) {
									h.mu.Lock()
									h.pending = &cand
									h.mu.Unlock()
									time.Sleep(5 * time.Millisecond)
									continue
								}
								recordFatal("list %d: overwrite KVListPush unexpected err: %v", listIdx, err)
								return
							}
							if !pushed {
								recordFatal("list %d: overwrite KVListPush returned pushed=false", listIdx)
								return
							}
							h.mu.Lock()
							h.cur = cand
							h.mu.Unlock()
							listOps.Add(1)

						case 2:
							// KVListStat + bounded & unbounded KVListPeek prefix checks.
							st, err := c.KVListStat(opCtx, lk)
							if err != nil {
								cancel()
								if isChaosTransientErr(err) {
									time.Sleep(5 * time.Millisecond)
									continue
								}
								recordFatal("list %d: KVListStat unexpected err: %v", listIdx, err)
								return
							}
							if st.Count != uint32(len(cur.items)) || st.Bytes != cur.totalBytes() || st.LastSeq != cur.lastSeq {
								cancel()
								recordFatal("list %d: KVListStat mismatch got=(count=%d bytes=%d lastSeq=%d) want=(count=%d bytes=%d lastSeq=%d)",
									listIdx, st.Count, st.Bytes, st.LastSeq, len(cur.items), cur.totalBytes(), cur.lastSeq)
								return
							}

							// Bounded peek at midpoint item seq.
							midSeq := cur.items[len(cur.items)/2].seq
							bounded, err := c.KVListPeek(opCtx, lk, 64, midSeq)
							if err != nil {
								cancel()
								if isChaosTransientErr(err) {
									time.Sleep(5 * time.Millisecond)
									continue
								}
								recordFatal("list %d: bounded KVListPeek unexpected err: %v", listIdx, err)
								return
							}
							if err := cur.matchesPrefix(bounded, midSeq); err != nil {
								cancel()
								recordFatal("list %d: %v", listIdx, err)
								return
							}

							// Unbounded peek.
							all, err := c.KVListPeek(opCtx, lk, 64, kvstore.NoMaxSeq)
							cancel()
							if err != nil {
								if isChaosTransientErr(err) {
									time.Sleep(5 * time.Millisecond)
									continue
								}
								recordFatal("list %d: unbounded KVListPeek unexpected err: %v", listIdx, err)
								return
							}
							if !cur.matchesItems(all) {
								recordFatal("list %d: unbounded KVListPeek mismatch got=%d items want=%d", listIdx, len(all), len(cur.items))
								return
							}
							listOps.Add(1)

						case 3, 4:
							// Remove oldest item (and when list empties, Stat must become 0).
							rmID := cur.items[0].id
							exp := baseExp + int64((iter+1)*1000)
							cand := cur.clone()
							cand.items = cand.items[1:]
							if len(cand.items) == 0 {
								cand.lastSeq = 0
								cand.expiresAtMS = 0
							} else {
								cand.expiresAtMS = exp
							}

							err := c.KVListRemove(opCtx, kvstore.RemoveReq{
								Key:         lk,
								IDs:         []string{rmID},
								ExpiresAtMS: exp,
							})
							cancel()
							if err != nil {
								if isChaosTransientErr(err) {
									h.mu.Lock()
									h.pending = &cand
									h.mu.Unlock()
									time.Sleep(5 * time.Millisecond)
									continue
								}
								recordFatal("list %d: KVListRemove unexpected err: %v", listIdx, err)
								return
							}
							h.mu.Lock()
							h.markRemovedLocked(rmID)
							h.cur = cand
							h.mu.Unlock()
							listOps.Add(1)
						default:
							cancel()
						}
						time.Sleep(time.Millisecond)
					}
				}(l)
			}

			// 2 concurrent monotonicity reader goroutines checking strictly
			// non-regressing versions and ascending list arrival seqs under chaos.
			for r := range 2 {
				workersWG.Add(1)
				go func(readerID int) {
					defer workersWG.Done()
					rng := rand.New(rand.NewPCG(seed+uint64(readerID+1)*211, uint64(readerID+59)))
					for !hasFatal() {
						select {
						case <-stopCh:
							return
						default:
						}
						opCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
						if rng.IntN(2) == 0 {
							idx := rng.IntN(len(valKeys))
							minVer := valHist[idx].completedMaxVer()
							meta, _, err := c.KVGet(opCtx, valKeys[idx])
							cancel()
							if err == nil {
								if vErr := valHist[idx].observeVersionSince(meta.Version, minVer); vErr != nil {
									recordFatal("reader %d key %d: %v", readerID, idx, vErr)
									return
								}
								readOps.Add(1)
							}
						} else {
							idx := rng.IntN(len(listKeys))
							h := listHist[idx]
							genBefore := h.completedRemoveGen()
							items, err := c.KVListPeek(opCtx, listKeys[idx], 32, kvstore.NoMaxSeq)
							if err == nil {
								if pErr := h.verifyPeek(items, genBefore); pErr != nil {
									cancel()
									recordFatal("reader %d list %d: %v", readerID, idx, pErr)
									return
								}
								minLastSeq := h.completedMaxLastSeq()
								st, sErr := c.KVListStat(opCtx, listKeys[idx])
								if sErr == nil {
									if st.LastSeq == 0 {
										if st.Count != 0 || st.Bytes != 0 {
											cancel()
											recordFatal("reader %d list %d: empty LastSeq=0 with count=%d bytes=%d",
												readerID, idx, st.Count, st.Bytes)
											return
										}
									} else {
										if st.Count == 0 {
											cancel()
											recordFatal("reader %d list %d: non-zero LastSeq=%d with count=0",
												readerID, idx, st.LastSeq)
											return
										}
										if len(items) > 0 && items[len(items)-1].Seq > st.LastSeq {
											cancel()
											recordFatal("reader %d list %d: peek max seq %d exceeded subsequent Stat.LastSeq %d",
												readerID, idx, items[len(items)-1].Seq, st.LastSeq)
											return
										}
										if oErr := h.observeLastSeqSince(st.LastSeq, minLastSeq); oErr != nil {
											cancel()
											recordFatal("reader %d list %d: %v", readerID, idx, oErr)
											return
										}
									}
								}
								readOps.Add(1)
							}
							cancel()
						}
						time.Sleep(2 * time.Millisecond)
					}
				}(r)
			}

			// Let workers warm up before starting chaos faults.
			kvClusterWaitUntil(t, 5*time.Second, "chaos workers warm up", func() bool {
				return valOps.Load() >= 12 && listOps.Load() >= 8
			})

			assertNoFatal := func(phase string) {
				t.Helper()
				errMu.Lock()
				errsCopy := slices.Clone(fatalErrs)
				errMu.Unlock()
				require.Empty(t, errsCopy, "%s: linearizability / monotonicity violations: %v", phase, errsCopy)
			}

			persistAndReclaimAll := func() {
				for _, id := range sc.nodeOrder {
					if n := sc.node(id); n != nil && !sc.nodePart[id].Load() {
						_ = n.PersistKVCommitsNow()
						_, _ = n.ReclaimSharedWAL()
					}
				}
			}

			chaosRNG := rand.New(rand.NewPCG(seed*997, seed+42))
			kvShards := slices.Clone(tbl.KVShardIDs)

			// Chaos Step 1: Planned primary transfer via AdminTransferPrimary RPC.
			{
				sid := kvShards[chaosRNG.IntN(len(kvShards))]
				sr, ok := sc.coord.Table().Shard(sid)
				require.True(t, ok)
				var targetFollower string
				for _, r := range sr.InSync {
					if r != sr.Primary {
						targetFollower = r
						break
					}
				}
				require.NotEmpty(t, targetFollower)
				trCtx, trCancel := context.WithTimeout(ctx, 5*time.Second)
				require.NoError(t, c.TransferPrimary(trCtx, sid, targetFollower))
				trCancel()
				persistAndReclaimAll()
				assertNoFatal("after_step1_transfer")
				sc.assertZeroTailOverflows(t)
			}

			// Chaos Step 2: Network partition & heal of a KV shard primary.
			{
				sid := kvShards[chaosRNG.IntN(len(kvShards))]
				sr, ok := sc.coord.Table().Shard(sid)
				require.True(t, ok)
				partNode := sr.Primary
				sc.isolateNode(partNode)

				// Wait for controller to fail over sid away from partitioned primary.
				kvClusterWaitUntil(t, 5*time.Second, "failover away from partitioned primary", func() bool {
					cur, exists := sc.coord.Table().Shard(sid)
					if !exists || cur.Primary == "" || cur.Primary == partNode || cur.MinCommittedTerm < cur.Term {
						return false
					}
					n := sc.node(cur.Primary)
					if n == nil {
						return false
					}
					rep := n.Replica(sid)
					return rep != nil && rep.IsOpen() && rep.Mode() == ModePrimary
				})

				time.Sleep(80 * time.Millisecond)
				sc.healNode(partNode)

				// Wait for healed node to catch up and rejoin InSync on all shards.
				kvClusterWaitUntil(t, 8*time.Second, "healed node rejoins InSync", func() bool {
					curTbl := sc.coord.Table()
					for _, ksid := range curTbl.KVShardIDs {
						cur, exists := curTbl.Shard(ksid)
						if !exists || len(cur.InSync) < 2 {
							return false
						}
					}
					return true
				})
				persistAndReclaimAll()
				assertNoFatal("after_step2_partition_heal")
				sc.assertZeroTailOverflows(t)
			}

			// Chaos Step 3: Live RF+1 replica replacement / catchup under concurrent writes.
			{
				sid := kvShards[chaosRNG.IntN(len(kvShards))]
				sr, ok := sc.coord.Table().Shard(sid)
				require.True(t, ok)
				var fromFollower, toThird string
				for _, r := range sr.InSync {
					if r != sr.Primary {
						fromFollower = r
						break
					}
				}
				for _, id := range sc.nodeOrder {
					if !slices.Contains(sr.Replicas, id) {
						toThird = id
						break
					}
				}
				require.NotEmpty(t, fromFollower)
				require.NotEmpty(t, toThird)
				mvCtx, mvCancel := context.WithTimeout(ctx, 15*time.Second)
				require.NoError(t, c.MoveShard(mvCtx, sid, fromFollower, toThird))
				mvCancel()
				persistAndReclaimAll()
				assertNoFatal("after_step3_move_shard")
				sc.assertZeroTailOverflows(t)
			}

			// Chaos Step 4: Unplanned primary crash & restart (WAL replay + catchup).
			{
				sid := kvShards[chaosRNG.IntN(len(kvShards))]
				sr, ok := sc.coord.Table().Shard(sid)
				require.True(t, ok)
				crashedNode := sr.Primary
				sc.assertZeroTailOverflows(t)
				sc.crashNode(crashedNode, sim.PowerLossDropAll)

				kvClusterWaitUntil(t, 5*time.Second, "controller elects surviving follower after crash", func() bool {
					cur, exists := sc.coord.Table().Shard(sid)
					if !exists || cur.Primary == "" || cur.Primary == crashedNode || cur.MinCommittedTerm < cur.Term {
						return false
					}
					n := sc.node(cur.Primary)
					if n == nil {
						return false
					}
					rep := n.Replica(sid)
					return rep != nil && rep.IsOpen() && rep.Mode() == ModePrimary
				})

				time.Sleep(100 * time.Millisecond)
				sc.restartNode(crashedNode)

				kvClusterWaitUntil(t, 12*time.Second, "restarted node completes WAL replay and rejoins InSync", func() bool {
					curTbl := sc.coord.Table()
					for _, ksid := range curTbl.KVShardIDs {
						cur, exists := curTbl.Shard(ksid)
						if !exists || len(cur.InSync) < 2 {
							return false
						}
					}
					return true
				})
				persistAndReclaimAll()
				assertNoFatal("after_step4_crash_restart")
				sc.assertZeroTailOverflows(t)
			}

			// Chaos Step 5: Node disk wipe + full snapshot catchup under continuous writes.
			{
				sid := kvShards[chaosRNG.IntN(len(kvShards))]
				sr, ok := sc.coord.Table().Shard(sid)
				require.True(t, ok)
				var wipeNode string
				for _, r := range sr.InSync {
					if r != sr.Primary {
						wipeNode = r
						break
					}
				}
				require.NotEmpty(t, wipeNode)
				sc.assertZeroTailOverflows(t)

				sc.crashNode(wipeNode, sim.PowerLossDropAll)

				// Wait until surviving primaries elect away from wipeNode and
				// shrink wipeNode out of InSync on every KV shard so restarting
				// on a wiped disk executes full snapshot catchup.
				kvClusterWaitUntil(t, 8*time.Second, "wipeNode removed from InSync on all KV shards", func() bool {
					curTbl := sc.coord.Table()
					for _, ksid := range curTbl.KVShardIDs {
						cur, exists := curTbl.Shard(ksid)
						if !exists || cur.Primary == "" || cur.Primary == wipeNode || cur.MinCommittedTerm < cur.Term {
							return false
						}
						if slices.Contains(cur.InSync, wipeNode) {
							return false
						}
						n := sc.node(cur.Primary)
						if n == nil {
							return false
						}
						rep := n.Replica(ksid)
						if rep == nil || !rep.IsOpen() || rep.Mode() != ModePrimary {
							return false
						}
					}
					return true
				})

				// Persist & reclaim WAL on surviving nodes before wiping wipeNode's disk.
				persistAndReclaimAll()
				sc.wipeNodeDisk(wipeNode)

				sc.restartNode(wipeNode)

				kvClusterWaitUntil(t, 12*time.Second, "wiped node completes full snapshot catchup and rejoins InSync", func() bool {
					curTbl := sc.coord.Table()
					for _, ksid := range curTbl.KVShardIDs {
						cur, exists := curTbl.Shard(ksid)
						if !exists || len(cur.InSync) < 2 {
							return false
						}
					}
					return true
				})
				persistAndReclaimAll()
				assertNoFatal("after_step5_disk_wipe_catchup")
				sc.assertZeroTailOverflows(t)
			}

			// Stop workers cleanly and verify zero fatal linearizability errors.
			close(stopCh)
			workersWG.Wait()

			errMu.Lock()
			errsCopy := slices.Clone(fatalErrs)
			errMu.Unlock()
			require.Empty(t, errsCopy, "linearizability / monotonicity violations: %v", errsCopy)
			require.Positive(t, valOps.Load(), "expected value worker operations")
			require.Positive(t, listOps.Load(), "expected list worker operations")
			require.Positive(t, readOps.Load(), "expected concurrent reader operations")

			sc.assertZeroTailOverflows(t)
			require.Zero(t, sc.catchupDoneRejects.Load(),
				"expected zero CatchupDone aborts/rejections during KV chaos (starts=%d startRejects=%d)",
				sc.catchupStarts.Load(), sc.catchupStartRejects.Load())
			require.LessOrEqual(t, sc.catchupStarts.Load(), int64(32),
				"catchup starts exceeded livelock storm bound (starts=%d)", sc.catchupStarts.Load())

			// Reconcile any final in-flight ambiguous ops and confirm 100% of
			// acknowledged writes survived on every value key and every list.
			for i := range valKeys {
				h := valHist[i]
				h.mu.Lock()
				pending := h.pending != nil
				h.mu.Unlock()
				if pending {
					require.True(t, reconcileVal(ctx, i), "final reconcile failed for value key %d", i)
				}
				h.mu.Lock()
				want := h.cur
				h.mu.Unlock()
				meta, val, err := c.KVGet(ctx, valKeys[i])
				if !want.present {
					require.ErrorIs(t, err, kvstore.ErrNotFound, "deleted key %d resurrected", i)
				} else {
					require.NoError(t, err, "acknowledged value key %d lost after chaos", i)
					require.Equal(t, want.version, meta.Version)
					require.Equal(t, want.value, val)
					require.Equal(t, want.expiresAtMS, meta.ExpiresAtMS)
					require.Equal(t, want.valueLen, meta.ValueLen)
				}
			}

			for i := range listKeys {
				h := listHist[i]
				h.mu.Lock()
				pending := h.pending != nil
				h.mu.Unlock()
				if pending {
					require.True(t, reconcileList(ctx, i), "final reconcile failed for list %d", i)
				}
				h.mu.Lock()
				want := h.cur.clone()
				h.mu.Unlock()
				st, err := c.KVListStat(ctx, listKeys[i])
				require.NoError(t, err)
				require.Equal(t, uint32(len(want.items)), st.Count)
				require.Equal(t, want.totalBytes(), st.Bytes)
				require.Equal(t, want.lastSeq, st.LastSeq)
				items, err := c.KVListPeek(ctx, listKeys[i], 64, kvstore.NoMaxSeq)
				require.NoError(t, err)
				require.True(t, want.matchesItems(items), "acknowledged list %d state diverged after chaos", i)
			}

			// Drain all committed records into every replica's engine and run
			// the byte-for-byte replica determinism oracle across all KV shards.
			persistAndReclaimAll()
			kvClusterWaitUntil(t, 5*time.Second, "all KV replicas converge and drain engine apply", func() bool {
				curTbl := sc.coord.Table()
				for _, sid := range curTbl.KVShardIDs {
					sr, ok := curTbl.Shard(sid)
					if !ok || len(sr.InSync) < 2 {
						return false
					}
					pNode := sc.node(sr.Primary)
					if pNode == nil {
						return false
					}
					pKV := pNode.KVShard(sid)
					if pKV == nil || pKV.CommittedLSN() == 0 {
						return false
					}
					wantLSN := pKV.CommittedLSN()
					for _, nid := range sr.InSync {
						n := sc.node(nid)
						if n == nil {
							return false
						}
						_ = n.PersistKVCommitsNow()
						kv := n.KVShard(sid)
						if kv == nil || kv.CommittedLSN() != wantLSN || kv.EngineAppliedLSN() != wantLSN || kv.HasPendingApply() {
							return false
						}
					}
				}
				return true
			})

			finalTbl := sc.coord.Table()
			for _, sid := range finalTbl.KVShardIDs {
				sr, ok := finalTbl.Shard(sid)
				require.True(t, ok)
				require.GreaterOrEqual(t, len(sr.InSync), 2)
				primaryDump := snapshotKVEngineState(t, sc.node(sr.Primary).KVShard(sid))
				for _, peer := range sr.InSync {
					if peer == sr.Primary {
						continue
					}
					peerDump := snapshotKVEngineState(t, sc.node(peer).KVShard(sid))
					require.True(t, reflect.DeepEqual(primaryDump, peerDump),
						"shard %d replica %s logical state diverged from primary %s", sid, peer, sr.Primary)
				}
			}
			t.Logf("seed=%d passed: valOps=%d listOps=%d readOps=%d catchupStarts=%d catchupDoneRejects=%d",
				seed, valOps.Load(), listOps.Load(), readOps.Load(),
				sc.catchupStarts.Load(), sc.catchupDoneRejects.Load())
		})
	}
}

// -----------------------------------------------------------------------------
// Gate 3: Simulated 3-Node Cluster `everystate conform` Gate
// -----------------------------------------------------------------------------

func initKVConformObs() kvPipelineObs {
	return kvPipelineObs{
		State: map[string]any{
			"wal":             make([]kvSpecRec, 0),
			"walCkpt":         1,
			"quorumCommit":    0,
			"commitLSN":       0,
			"persistedCommit": 0,
			"fenced":          false,
			"lastLSN":         0,
			"overlay":         kvEmptyOverlay(),
			"engMem":          kvEmptyEng(),
			"engDisk":         kvEmptyEng(),
			"snap":            kvEmptySnap(),
			"snapPinActive":   false,
			"installMarker":   false,
			"needsCatchup":    false,
			"installPhase":    "none",
		},
	}
}

func readKVGroupSpecEng(t *testing.T, sh *KVGroup, trackedKey kvstore.Key, baseMS int64) kvSpecEng {
	t.Helper()
	res := kvSpecEng{Marker: int(sh.EngineAppliedLSN())}
	for _, part := range sh.sortedPartitionsSnapshot() {
		if part == nil || part.rawEng == nil {
			continue
		}
		st := readKVSpecEng(t, part.rawEng, trackedKey, baseMS)
		if st.Marker > res.Marker {
			res.Marker = st.Marker
		}
		if st.Entry.Present {
			res.Entry = st.Entry
			break
		}
	}
	return res
}

func readKVGroupDurableMemSpecEng(t *testing.T, kvFS *sim.SimFS, groupID uint32, trackedKey kvstore.Key, baseMS int64) kvSpecEng {
	t.Helper()
	if kvFS == nil {
		return kvEmptyEng()
	}
	blob, found, err := loadKVGroupMemSnapFile(kvFS)
	require.NoError(t, err)
	if !found {
		return kvEmptyEng()
	}
	man, blobs, err := partgroup.DecodeGroupMemSnap(blob)
	require.NoError(t, err)
	mp, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, nil)
	require.NoError(t, err)
	defer func() { _ = mp.Close() }()
	db := mp.DBForGroup(groupID)
	for _, pr := range man.Parts {
		it := &kvStreamEntryIterator{Data: blobs[pr.FileName]}
		_, err := pebblepool.ImportMemPartition(context.Background(), db, groupID, pr.PartID, pr.Meta, it)
		require.NoError(t, err)
	}
	res := kvSpecEng{Marker: int(man.SnapLSN)}
	for _, pr := range man.Parts {
		h, err := db.OpenPartition(groupID, pr.PartID)
		require.NoError(t, err)
		eng, err := kvpool.NewMem(h)
		require.NoError(t, err)
		st := readKVSpecEng(t, eng, trackedKey, baseMS)
		_ = eng.Close()
		if st.Entry.Present {
			res.Entry = st.Entry
			break
		}
	}
	return res
}

func observeClusterKVShard(
	t *testing.T,
	ctx context.Context,
	rec *kvPipelineRecorder,
	n *Node,
	kvFS *sim.SimFS,
	shardID uint32,
	quorumCommit int,
	action string,
) {
	t.Helper()
	sh := n.KVShard(shardID)
	require.NotNil(t, sh)
	w := n.WALCoordinator().WAL()
	walRecs := rec.readWAL(t, w)
	walCkpt := int(max(uint64(1), w.Checkpoint(shardID)))
	commitLSN := int(sh.CommittedLSN())
	persistedCommit := int(w.PersistedCommittedLSN(shardID))
	fenced := sh.IsFenced()
	lastLSN := int(sh.rt.StagedLSN())

	engMem := readKVGroupSpecEng(t, sh, rec.trackedKey, rec.baseMS)
	engDisk := readKVGroupDurableMemSpecEng(t, kvFS, shardID, rec.trackedKey, rec.baseMS)

	marked, err := sh.HasInstallMarker()
	require.NoError(t, err)
	needsCatchup := sh.NeedsCatchup()

	st := map[string]any{
		"wal":             walRecs,
		"walCkpt":         walCkpt,
		"quorumCommit":    quorumCommit,
		"commitLSN":       commitLSN,
		"persistedCommit": persistedCommit,
		"fenced":          fenced,
		"lastLSN":         lastLSN,
		"engMem":          engMem,
		"engDisk":         engDisk,
		"snap":            rec.snap,
		"snapPinActive":   sh.Runtime().MinActivePinLSN() > 0,
		"installMarker":   marked,
		"needsCatchup":    needsCatchup,
	}
	if !sh.Runtime().Installing() {
		st["installPhase"] = "none"
	}

	overlayBytes := sh.OverlayBytes()
	switch {
	case overlayBytes > 0:
		overlay := kvEmptyOverlay()
		require.Less(t, engMem.Marker, len(walRecs))
		for i := engMem.Marker + 1; i <= len(walRecs) && i <= kvConformMaxLSN; i++ {
			overlay[i-1] = walRecs[i-1]
		}
		st["overlay"] = overlay
	case engMem.Marker == len(walRecs):
		st["overlay"] = kvEmptyOverlay()
	default:
		// Non-KV WAL records (such as RecTermBarrier) occupy WAL slots without
		// entering kvengine.Table's overlay; verify every unapplied record is
		// non-tracked ("Other") before omitting overlay from this observation.
		for i := engMem.Marker; i < len(walRecs); i++ {
			require.Equal(t, "Other", walRecs[i].Op)
		}
	}

	// Cross-check live primary/follower table reads when usable and fully committed.
	if !fenced && !needsCatchup && commitLSN == len(walRecs) && engMem.Marker == len(walRecs) {
		wantVisible := kvEvalVisible(engMem.Entry, kvEmptyOverlay())
		kvTbl := sh.TableForKey(n.currentTable(), rec.trackedKey)
		require.NotNil(t, kvTbl)
		gotMeta, gotVal, gErr := kvTbl.Get(ctx, rec.trackedKey, nil)
		if !wantVisible.Present {
			require.ErrorIs(t, gErr, kvstore.ErrNotFound)
		} else {
			require.NoError(t, gErr)
			require.Equal(t, wantVisible.Ver, int(gotMeta.Version))
			require.Equal(t, wantVisible.Val, kvDecodeVal(t, gotVal))
			require.Equal(t, wantVisible.Exp, kvDecodeExp(t, gotMeta.ExpiresAtMS, rec.baseMS))
		}
	}

	rec.observations = append(rec.observations, kvPipelineObs{
		Action: action,
		State:  st,
	})
}

func TestGateKVClusterEverystateConform(t *testing.T) {
	everystateBin := findKVPipelineEverystate(t)

	ctx := context.Background()
	baseTime := time.Unix(kvConformBaseUnix, 0)
	baseMS := baseTime.UnixMilli()
	simClk := sim.NewSimClock(baseTime)

	// Long background intervals ensure only our explicit PersistKVCommitsNow /
	// ReclaimSharedWAL calls drive disk transitions between trace observations.
	sc := newKVSimCluster(t, kvSimClusterOpts{
		seed:                    7700,
		numKVShards:             1,
		rf:                      2,
		clock:                   simClk,
		leaseTTL:                30 * time.Second,
		maxDrift:                1 * time.Second,
		reportInterval:          5 * time.Second,
		kvCommitPersistInterval: 10 * time.Minute,
		kvSweepInterval:         10 * time.Minute,
		startController:         false,
	})

	tbl := sc.coord.Table()
	require.Len(t, tbl.KVShardIDs, 1)
	sid := tbl.KVShardIDs[0]
	sr0, ok := tbl.Shard(sid)
	require.True(t, ok)
	require.Len(t, sr0.InSync, 2)

	origPrimary := sr0.Primary
	var origFollower string
	for _, r := range sr0.InSync {
		if r != origPrimary {
			origFollower = r
			break
		}
	}
	require.NotEmpty(t, origFollower)

	trackedKey := findKVKeysForShard(t, tbl, sid, kvstore.KindValue, "conform_k", 1)[0]
	listKey := findKVKeysForShard(t, tbl, sid, kvstore.KindList, "conform_l", 1)[0]

	primRec := newKVPipelineRecorder(sid, trackedKey, baseMS)
	follRec := newKVPipelineRecorder(sid, trackedKey, baseMS)
	primRec.observations = append(primRec.observations, initKVConformObs())
	follRec.observations = append(follRec.observations, initKVConformObs())

	waitReplicaSynced := func(nodeID string, wantCommit uint64) {
		t.Helper()
		kvClusterWaitUntil(t, 5*time.Second, fmt.Sprintf("node %s commit >= %d", nodeID, wantCommit), func() bool {
			simClk.Advance(2 * time.Millisecond)
			n := sc.node(nodeID)
			if n == nil {
				return false
			}
			kv := n.KVShard(sid)
			return kv != nil && kv.CommittedLSN() >= wantCommit && kv.DurableLSN() >= wantCommit
		})
	}

	persistAndDrain := func(nodeID string, wantLSN uint64) {
		t.Helper()
		n := sc.node(nodeID)
		require.NotNil(t, n)
		require.NoError(t, n.PersistKVCommitsNow())
		kvClusterWaitUntil(t, 5*time.Second, fmt.Sprintf("node %s engine applied == %d", nodeID, wantLSN), func() bool {
			simClk.Advance(2 * time.Millisecond)
			kv := n.KVShard(sid)
			return kv != nil && kv.EngineAppliedLSN() == wantLSN && !kv.HasPendingApply() && kv.OverlayBytes() == 0
		})
	}

	observeBoth := func(quorumCommit int) {
		observeClusterKVShard(t, ctx, primRec, sc.node(origPrimary), sc.disks[origPrimary].kvSimFS(sid), sid, quorumCommit, "")
		observeClusterKVShard(t, ctx, follRec, sc.node(origFollower), sc.disks[origFollower].kvSimFS(sid), sid, quorumCommit, "")
	}

	// LSN 1: Boot RecTermBarrier(term=1) already committed on both replicas.
	waitReplicaSynced(origPrimary, 1)
	waitReplicaSynced(origFollower, 1)
	observeBoth(1)

	persistAndDrain(origPrimary, 1)
	persistAndDrain(origFollower, 1)
	observeBoth(1)

	// LSN 2: Client.KVSet(trackedKey) -> Put(ver=1, val=2, exp=2).
	// Per-partition PartitionSeq starts at 1 in KVGroup (term barrier at LSN 1
	// does not advance PartitionSeq).
	m2, err := sc.client.KVSet(ctx, kvstore.SetReq{
		Key:         trackedKey,
		Value:       kvEncodeVal(2, ""),
		ExpiresAtMS: baseMS + kvEncodeTTL(2).Milliseconds(),
	})
	require.NoError(t, err)
	require.Equal(t, uint64(1), m2.Version)
	waitReplicaSynced(origFollower, 2)
	observeBoth(2)

	persistAndDrain(origPrimary, 2)
	persistAndDrain(origFollower, 2)
	observeBoth(2)

	// LSN 3: Client.KVExtend(trackedKey) -> Meta(ver=2, exp=3).
	require.NoError(t, sc.client.KVExtend(ctx, trackedKey, baseMS+kvEncodeTTL(3).Milliseconds()))
	waitReplicaSynced(origFollower, 3)
	observeBoth(3)

	// LSN 4: Client.KVListPush(listKey) -> Other record on the same KV shard.
	pushed, err := sc.client.KVListPush(ctx, kvstore.PushReq{
		Key:  listKey,
		Item: kvstore.Item{ID: "e-1", Value: []byte("list-payload")},
	})
	require.NoError(t, err)
	require.True(t, pushed)
	waitReplicaSynced(origFollower, 4)
	observeBoth(4)

	// Persist + apply LSN 4, then ReclaimSharedWAL on both replicas.
	persistAndDrain(origPrimary, 4)
	persistAndDrain(origFollower, 4)
	observeBoth(4)

	_, err = sc.node(origPrimary).ReclaimSharedWAL()
	require.NoError(t, err)
	_, err = sc.node(origFollower).ReclaimSharedWAL()
	require.NoError(t, err)
	observeBoth(4)

	// LSN 5: Client.KVDelete(trackedKey) -> Del.
	require.NoError(t, sc.client.KVDelete(ctx, kvstore.DeleteReq{
		Key:      trackedKey,
		Expected: new(m2.Version),
	}))
	waitReplicaSynced(origFollower, 5)
	observeBoth(5)

	// LSN 6: Client.KVSet(trackedKey) recreate -> Put(val=6, exp=6).
	// Version equals the partition's next PartitionSeq (4 if listKey is in a
	// sibling partition, 5 if listKey shares trackedKey's partition).
	m6, err := sc.client.KVSet(ctx, kvstore.SetReq{
		Key:         trackedKey,
		Value:       kvEncodeVal(6, ""),
		ExpiresAtMS: baseMS + kvEncodeTTL(6).Milliseconds(),
	})
	require.NoError(t, err)
	wantM6Ver := uint64(4)
	if prTracked, _, okT := tbl.RouteKVKeyPartition(trackedKey); okT {
		if prList, _, okL := tbl.RouteKVKeyPartition(listKey); okL && prTracked.PartitionID == prList.PartitionID {
			wantM6Ver = 5
		}
	}
	require.Equal(t, wantM6Ver, m6.Version)
	waitReplicaSynced(origFollower, 6)
	observeBoth(6)

	persistAndDrain(origPrimary, 6)
	persistAndDrain(origFollower, 6)
	observeBoth(6)

	// LSN 7: Planned primary transfer from origPrimary -> origFollower.
	// origFollower becomes primary and appends RecTermBarrier(term=2) at LSN 7.
	require.NoError(t, sc.node(origPrimary).executeTransferPrimary(ctx, sid, origFollower))
	waitReplicaSynced(origPrimary, 7)
	waitReplicaSynced(origFollower, 7)
	observeBoth(7)

	persistAndDrain(origPrimary, 7)
	persistAndDrain(origFollower, 7)
	observeBoth(7)

	_, err = sc.node(origPrimary).ReclaimSharedWAL()
	require.NoError(t, err)
	_, err = sc.node(origFollower).ReclaimSharedWAL()
	require.NoError(t, err)
	observeBoth(7)

	// Restart origPrimary (now follower in term 2) on its surviving SimFS disk,
	// letting it recover and catch up with the new primary origFollower.
	sc.crashNode(origPrimary, sim.PowerLossDropAll)
	sc.restartNode(origPrimary)
	kvClusterWaitUntil(t, 5*time.Second, "restarted node recovers and unfences as follower", func() bool {
		simClk.Advance(5 * time.Millisecond)
		n := sc.node(origPrimary)
		if n == nil {
			return false
		}
		_, _ = n.SendReport(ctx)
		kv := n.KVShard(sid)
		return kv != nil && !kv.IsFenced() && kv.CommittedLSN() >= 7 && kv.EngineAppliedLSN() == 7
	})
	observeClusterKVShard(t, ctx, primRec, sc.node(origPrimary), sc.disks[origPrimary].kvSimFS(sid), sid, 7, "")

	// LSN 8: Client.KVExtend(trackedKey) on the new primary origFollower,
	// replicated to the restarted follower origPrimary.
	require.NoError(t, sc.client.KVExtend(ctx, trackedKey, baseMS+kvEncodeTTL(8).Milliseconds()))
	waitReplicaSynced(origFollower, 8)
	waitReplicaSynced(origPrimary, 8)
	observeBoth(8)

	persistAndDrain(origPrimary, 8)
	persistAndDrain(origFollower, 8)
	observeBoth(8)

	_, err = sc.node(origPrimary).ReclaimSharedWAL()
	require.NoError(t, err)
	_, err = sc.node(origFollower).ReclaimSharedWAL()
	require.NoError(t, err)
	observeBoth(8)

	// Verify BOTH the original-primary (demoted + restarted) trace and the
	// original-follower (promoted to primary) trace conform to KVPipeline.tla.
	requireKVPipelineConformHidden(t, everystateBin, "cluster_primary_trace", primRec.observations, 6)
	requireKVPipelineConformHidden(t, everystateBin, "cluster_follower_trace", follRec.observations, 6)
}
