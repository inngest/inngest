package engine

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

const (
	queuePipelineConformMaxLSN      = 8
	queuePipelineConformHiddenSteps = 4
	queueConformShardID             = uint32(7)
	queueConformVShard              = coldqueue.VShardID(7)
	queueConformTerm                = uint64(1)
)

// ============================================================================
// Everystate binary discovery (mirrors pkg/statestore/cluster/ fail-closed CI)
// ============================================================================

func resolveQueueEverystateBinary(
	lookPath func(string) (string, error),
	stat func(string) (os.FileInfo, error),
	getenv func(string) string,
) (path string, required bool, err error) {
	if lookPath != nil {
		if p, err := lookPath("everystate"); err == nil && p != "" {
			return p, false, nil
		}
	}
	const brewPath = "/opt/homebrew/bin/everystate"
	if stat != nil {
		if _, err := stat(brewPath); err == nil {
			return brewPath, false, nil
		}
	}
	if getenv != nil && (getenv("CI") != "" || getenv("REQUIRE_EVERYSTATE") != "") {
		required = true
	}
	return "", required, errors.New("everystate binary not found in PATH")
}

func lookupQueueEverystateBinary(t testing.TB) string {
	t.Helper()
	path, required, err := resolveQueueEverystateBinary(exec.LookPath, os.Stat, os.Getenv)
	if err == nil {
		return path
	}
	if required {
		t.Fatalf("everystate binary not found in PATH (required when CI or REQUIRE_EVERYSTATE is set); install everystate to run conformance gates")
		return ""
	}
	t.Skipf("everystate binary not found in PATH; install everystate or set CI=1 to require conformance gates")
	return ""
}

func queueSpecDir(t testing.TB) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Join(filepath.Dir(file), "..", "spec")
}

// ============================================================================
// QueuePipeline.tla JSON trace types & observation recorder
// ============================================================================

type qpSpecRec struct {
	Op  string `json:"op"`
	Gen int    `json:"gen"`
}

type qpSpecHot struct {
	Status             string `json:"status"`
	EnqLSN             int    `json:"enqLSN"`
	LastMutLSN         int    `json:"lastMutLSN"`
	LeaseGen           int    `json:"leaseGen"`
	BacklogCount       int    `json:"backlogCount"`
	TombstoneLSN       int    `json:"tombstoneLSN"`
	InCold             bool   `json:"inCold"`
	AlreadyDecremented bool   `json:"alreadyDecremented"`
}

type qpSpecCold struct {
	SegHasItem       bool   `json:"segHasItem"`
	SegEnqLSN        int    `json:"segEnqLSN"`
	SegLastMutLSN    int    `json:"segLastMutLSN"`
	SegPendingRetire bool   `json:"segPendingRetire"`
	PopWatermark     bool   `json:"popWatermark"`
	IdxState         string `json:"idxState"`
	CkptLSN          int    `json:"ckptLSN"`
	CkptStatus       string `json:"ckptStatus"`
	CkptEnqLSN       int    `json:"ckptEnqLSN"`
	CkptLastMutLSN   int    `json:"ckptLastMutLSN"`
	CkptLeaseGen     int    `json:"ckptLeaseGen"`
	CkptTombLSN      int    `json:"ckptTombLSN"`
	CkptPopped       bool   `json:"ckptPopped"`
	CkptAlreadyDec   bool   `json:"ckptAlreadyDec"`
	MaxLSN           int    `json:"maxLSN"`
}

// specValue returns c as a partial spec record, leaving only idxAborted
// unconstrained via "..." while matching every externally observable block,
// popWatermark, checkpoint, and ColdIndex field strictly.
func (c qpSpecCold) specValue() map[string]any {
	idxState := c.IdxState
	if idxState == "" {
		idxState = "none"
	}
	ckptStatus := c.CkptStatus
	if ckptStatus == "" {
		ckptStatus = "none"
	}
	return map[string]any{
		"segHasItem":       c.SegHasItem,
		"segEnqLSN":        c.SegEnqLSN,
		"segLastMutLSN":    c.SegLastMutLSN,
		"segPendingRetire": c.SegPendingRetire,
		"popWatermark":     c.PopWatermark,
		"idxState":         idxState,
		"ckptLSN":          c.CkptLSN,
		"ckptStatus":       ckptStatus,
		"ckptEnqLSN":       c.CkptEnqLSN,
		"ckptLastMutLSN":   c.CkptLastMutLSN,
		"ckptLeaseGen":     c.CkptLeaseGen,
		"ckptTombLSN":      c.CkptTombLSN,
		"ckptPopped":       c.CkptPopped,
		"ckptAlreadyDec":   c.CkptAlreadyDec,
		"maxLSN":           c.MaxLSN,
		"...":              0,
	}
}

type qpSpecSnap struct {
	Valid  bool      `json:"valid"`
	LSN    int       `json:"lsn"`
	HasSeg bool      `json:"hasSeg"`
	HasAux bool      `json:"hasAux"`
	Item   qpSpecHot `json:"item"`
}

type qpObs struct {
	Action string         `json:"action,omitempty"`
	State  map[string]any `json:"state,omitempty"`
}

func qpNoRec() qpSpecRec {
	return qpSpecRec{Op: "none", Gen: 0}
}

func qpEmptyOverlay() []qpSpecRec {
	ov := make([]qpSpecRec, queuePipelineConformMaxLSN)
	for i := range ov {
		ov[i] = qpNoRec()
	}
	return ov
}

func qpEmptyHot() qpSpecHot {
	return qpSpecHot{Status: "none"}
}

func qpEmptyCold() qpSpecCold {
	return qpSpecCold{IdxState: "none", CkptStatus: "none"}
}

func qpEmptySnap() qpSpecSnap {
	return qpSpecSnap{Valid: false, LSN: 0, HasSeg: false, HasAux: false, Item: qpEmptyHot()}
}

func writeQueueTrace(t *testing.T, name string, obs any) string {
	t.Helper()
	dir := os.Getenv("STATESTORE_CONFORM_TRACE_DIR")
	if dir == "" {
		dir = t.TempDir()
	}
	raw, err := json.Marshal(obs)
	if err != nil {
		t.Fatalf("marshal trace %s: %v", name, err)
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		t.Fatalf("unmarshal trace array %s: %v", name, err)
	}
	var sb strings.Builder
	for _, it := range items {
		sb.Write(it)
		sb.WriteByte('\n')
	}
	tracePath := filepath.Join(dir, strings.ReplaceAll(name, "/", "_")+".jsonl")
	if err := os.WriteFile(tracePath, []byte(sb.String()), 0o600); err != nil {
		t.Fatalf("write trace %s: %v", tracePath, err)
	}
	return tracePath
}

func runQueueConform(t *testing.T, everystateBin, specFile, cfgFile, tracePath string, hidden int) (string, error) {
	t.Helper()
	specDir := queueSpecDir(t)
	cmd := exec.Command(
		everystateBin,
		"conform",
		"-stutter",
		"-hidden", fmt.Sprint(hidden),
		"-config", filepath.Join(specDir, cfgFile),
		"-trace", tracePath,
		filepath.Join(specDir, specFile),
	)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func requireQueuePipelineConform(t *testing.T, everystateBin, name string, obs []qpObs) {
	t.Helper()
	tracePath := writeQueueTrace(t, name, obs)
	out, err := runQueueConform(t, everystateBin, "QueuePipeline.tla", "QueuePipeline_Conformance.cfg", tracePath, queuePipelineConformHiddenSteps)
	if err != nil {
		traceBytes, _ := os.ReadFile(tracePath)
		t.Fatalf("everystate conform (%s) failed (%v):\n%s\ntrace (%s):\n%s",
			name, err, out, tracePath, string(traceBytes))
	}
	t.Logf("%s (%d observations): %s", name, len(obs), strings.TrimSpace(out))
}

// ============================================================================
// Direct on-disk coldFS inspection (ZERO harness bookkeeping for coldDisk!)
// ============================================================================

type diskColdItemSummary struct {
	Found      bool
	EnqLSN     int
	LastMutLSN int
}

// scanColdFSForTrackedItem inspects the actual durable block files (0x10-0x12)
// on coldFS without maintaining any shadow booleans in the test harness.
func scanColdFSForTrackedItem(coldFS *sim.SimFS, trackedHash queue.ItemKey) diskColdItemSummary {
	if coldFS == nil {
		return diskColdItemSummary{}
	}
	files := coldFS.DurableSnapshot()
	var best diskColdItemSummary

	scanPackedStream := func(stream []byte) {
		off := 0
		for off+coldqueue.ItemRecordOverhead <= len(stream) {
			totalLen := int(binary.LittleEndian.Uint32(stream[off : off+4]))
			if totalLen < coldqueue.ItemRecordOverhead || off+totalLen > len(stream) {
				break
			}
			var itemHash queue.ItemKey
			copy(itemHash[:], stream[off+4:off+20])
			if itemHash == trackedHash {
				enqLSN := int(binary.LittleEndian.Uint64(stream[off+60 : off+68]))
				lastMutLSN := int(binary.LittleEndian.Uint64(stream[off+68 : off+76]))
				if lastMutLSN < enqLSN {
					lastMutLSN = enqLSN
				}
				if !best.Found || lastMutLSN >= best.LastMutLSN {
					best = diskColdItemSummary{
						Found:      true,
						EnqLSN:     enqLSN,
						LastMutLSN: lastMutLSN,
					}
				}
			}
			off += totalLen
		}
	}

	for name, data := range files {
		if !strings.HasPrefix(name, "qblk-") || !strings.HasSuffix(name, ".dat") {
			continue
		}
		if len(data) < coldqueue.PageSize {
			continue
		}
		if binary.LittleEndian.Uint32(data[0:4]) != coldqueue.BlockHeaderMagic || data[4] != coldqueue.BlockFormatVersion {
			continue
		}
		blkType := coldqueue.BlockType(data[5])
		blkEpoch := binary.LittleEndian.Uint64(data[16:24])
		switch blkType {
		case coldqueue.BlockTypeFIFOSharedSlab:
			for slotIdx := 0; slotIdx < coldqueue.SharedSlotsPerBlock; slotIdx++ {
				slotOff := coldqueue.PageSize + slotIdx*coldqueue.SharedSlotSize
				if slotOff+coldqueue.SharedSlotSize > len(data) {
					break
				}
				slot := data[slotOff : slotOff+coldqueue.SharedSlotSize]
				if binary.LittleEndian.Uint32(slot[0:4]) != coldqueue.SlotHeaderMagic {
					continue
				}
				if binary.LittleEndian.Uint64(slot[8:16]) != blkEpoch {
					continue
				}
				validBytes := int(binary.LittleEndian.Uint32(slot[100:104]))
				if validBytes <= 0 || validBytes > coldqueue.SharedSlotPayloadCap {
					continue
				}
				scanPackedStream(slot[coldqueue.SlotHeaderSize : coldqueue.SlotHeaderSize+validBytes])
			}
		case coldqueue.BlockTypeFIFODedicated, coldqueue.BlockTypeWheelBucket:
			var stream []byte
			for p := 1; p <= coldqueue.DataPagesPerBlock; p++ {
				pageOff := p * coldqueue.PageSize
				if pageOff+coldqueue.PageSize > len(data) {
					break
				}
				page := data[pageOff : pageOff+coldqueue.PageSize]
				if binary.LittleEndian.Uint32(page[0:4]) != coldqueue.PageFrameMagic {
					break
				}
				if binary.LittleEndian.Uint64(page[4:12]) != blkEpoch {
					break
				}
				validBytes := int(binary.LittleEndian.Uint16(page[16:18]))
				if validBytes <= 0 || validBytes > coldqueue.PagePayloadCapacity {
					continue
				}
				stream = append(stream, page[coldqueue.PageFrameSize:coldqueue.PageFrameSize+validBytes]...)
			}
			scanPackedStream(stream)
		}
	}
	return best
}

// ============================================================================
// qpHarness: real queue.Shard + *wal.WAL + *coldqueue.ODirectFIFOWheelStore
// ============================================================================

type qpHarness struct {
	t           *testing.T
	clk         *sim.SimClock
	walFS       *sim.SimFS
	coldFS      *sim.SimFS
	coldIdxFS   vfs.FS
	w           *wal.WAL
	cold        *coldqueue.ODirectFIFOWheelStore
	coldIdx     *PebbleColdIndex
	sh          *Shard
	ptr         queue.PointerKey
	trackedID   []byte
	trackedHash queue.ItemKey
	trackedGID  [16]byte

	// External quorum commit watermark (cluster Replicator.committedLSN in TLA+).
	quorumCommit int
	// True only while synchronously paused inside the "queue.pop.after_detach" hook.
	popDetached bool
	// True only while synchronously paused inside an in-flight checkpoint cut
	// ("coldqueue.checkpoint.before_commit_footer"), between BeginCheckpointCut
	// and FinishWriteCheckpoint.
	ckptCutActive bool
	ckptCutLSN    int

	// Live receiver shard used to project ExportSnapshot directly from the
	// receiver's installed state and receiverColdFS (NEVER from the source table!).
	receiverSh        *Shard
	receiverCold      *coldqueue.ODirectFIFOWheelStore
	receiverColdFS    *sim.SimFS
	receiverColdIdxFS vfs.FS
	receiverColdIdx   *PebbleColdIndex
	receiverWAL       *wal.WAL

	// Phased snapshot install progress ("none", "files_loaded", "wal_reset").
	installPhase string

	observations []qpObs
}

func newQPHarness(t *testing.T, seed uint64) *qpHarness {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(seed))
	coldFS := sim.NewSimFS(sim.NewRand(seed + 1000))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	coldIdxFS := vfs.NewMem()

	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	cold, err := coldqueue.Open(coldqueue.Options{
		FS:     coldFS,
		Clock:  clk,
		SyncIO: true,
	})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	coldIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/coldidx",
		FS:            coldIdxFS,
		MemTableBytes: 1 << 20,
	})
	if err != nil {
		_ = cold.Close()
		_ = w.Close()
		t.Fatalf("OpenPebbleColdIndex: %v", err)
	}
	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:                queueConformShardID,
		VShard:                 queueConformVShard,
		WAL:                    w,
		Cold:                   cold,
		ColdIndex:              coldIdx,
		Clock:                  clk,
		RecordType:             DefaultQueueRecordType,
		Term:                   queueConformTerm,
		CommitTracking:         true,
		MaxKHot:                4,
		MinKHot:                1,
		MaxParkTTLMS:           5000,
		PoisonOnFree:           true,
		DisableShallowColdFIFO: true,
	})
	if err != nil {
		_ = coldIdx.Close()
		_ = cold.Close()
		_ = w.Close()
		t.Fatalf("OpenShard: %v", err)
	}
	setTestStageOnly(sh, true)

	ptr := makePtr(1, 1, 1001)
	trackedID := []byte("tracked-item-1")
	trackedGID := makeGroupIDWithTS(clk.NowMS(), 1)

	return &qpHarness{
		t:           t,
		clk:         clk,
		walFS:       walFS,
		coldFS:      coldFS,
		coldIdxFS:   coldIdxFS,
		w:           w,
		cold:        cold,
		coldIdx:     coldIdx,
		sh:          sh,
		ptr:         ptr,
		trackedID:   trackedID,
		trackedHash: queue.HashItemID(trackedID),
		trackedGID:  trackedGID,
	}
}

func (h *qpHarness) tbl() *Table {
	if h.sh == nil {
		return nil
	}
	return h.sh.Table()
}

func (h *qpHarness) closeReceiver() {
	if h.receiverSh != nil {
		_ = h.receiverSh.Close()
		h.receiverSh = nil
	}
	if h.receiverColdIdx != nil {
		_ = h.receiverColdIdx.Close()
		h.receiverColdIdx = nil
	}
	h.receiverColdIdxFS = nil
	if h.receiverCold != nil {
		_ = h.receiverCold.Close()
		h.receiverCold = nil
	}
	h.receiverColdFS = nil
	if h.receiverWAL != nil {
		_ = h.receiverWAL.Close()
		h.receiverWAL = nil
	}
}

func (h *qpHarness) close() {
	h.closeReceiver()
	if h.sh != nil {
		_ = h.sh.Close()
		h.sh = nil
	}
	if h.coldIdx != nil {
		_ = h.coldIdx.Close()
		h.coldIdx = nil
	}
	if h.cold != nil {
		_ = h.cold.Close()
		h.cold = nil
	}
	if h.w != nil {
		_ = h.w.Close()
		h.w = nil
	}
}

// stageEmptyAuxSnapshot stages a valid empty PebbleColdIndex snapshot into
// h.sh before calling ResetFromSnapshot(ctx, term, 0, 0).
func (h *qpHarness) stageEmptyAuxSnapshot() {
	h.t.Helper()
	if h.coldIdx == nil {
		return
	}
	emptyIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/empty-coldidx",
		FS:            vfs.NewMem(),
		MemTableBytes: 1 << 20,
	})
	if err != nil {
		h.t.Fatalf("OpenPebbleColdIndex(empty): %v", err)
	}
	defer func() { _ = emptyIdx.Close() }()
	pinID, files, unpin, err := emptyIdx.PinSnapshotWithHandle()
	if err != nil {
		h.t.Fatalf("emptyIdx.PinSnapshotWithHandle: %v", err)
	}
	defer unpin()
	buf := make([]byte, 64<<10)
	for _, sf := range files {
		var off int64
		for off < sf.Size {
			n, rerr := emptyIdx.ReadSnapshotChunkForPin(pinID, sf.Name, off, buf)
			if rerr != nil && !errors.Is(rerr, io.EOF) {
				h.t.Fatalf("emptyIdx.ReadSnapshotChunkForPin(%s): %v", sf.Name, rerr)
			}
			if n > 0 {
				if werr := h.sh.WriteSnapshotChunk(SnapshotFamilyAux, sf.Name, off, buf[:n]); werr != nil {
					h.t.Fatalf("WriteSnapshotChunk(aux, %s): %v", sf.Name, werr)
				}
				off += int64(n)
			}
			if errors.Is(rerr, io.EOF) {
				break
			}
		}
		if ferr := h.sh.FinalizeSnapshotFile(SnapshotFamilyAux, sf.Name, sf.Checksum); ferr != nil {
			h.t.Fatalf("FinalizeSnapshotFile(aux, %s): %v", sf.Name, ferr)
		}
	}
}

// readWAL reads the real WAL records for queueConformShardID and projects each
// record onto QueuePipeline.tla's resolved record schema.
func (h *qpHarness) readWAL() []qpSpecRec {
	h.t.Helper()
	if h.w == nil {
		return make([]qpSpecRec, 0)
	}
	st, ok := h.w.ShardState(queueConformShardID)
	if !ok || st.DurableLSN == 0 {
		return make([]qpSpecRec, 0)
	}
	recs := make([]qpSpecRec, 0, st.DurableLSN)
	claimGen := 0
	err := h.w.ReplayShardRange(queueConformShardID, 1, st.DurableLSN, func(rec wal.Record) error {
		switch rec.Type {
		case wal.RecShardReset, wal.RecShardTruncate:
			return nil
		case DefaultQueueRecordType:
			muts, decErr := DecodeMutations(nil, rec.Payload)
			if decErr != nil {
				return decErr
			}
			specRec := qpSpecRec{Op: "Other", Gen: 0}
			for i := range muts {
				name, mapped, touches := qpSpecOpForMutation(&muts[i], h.trackedHash, h.trackedGID, h.ptr)
				if !touches {
					continue
				}
				if !mapped {
					return fmt.Errorf("WAL record %d has op %d on the tracked item, which QueuePipeline.tla does not model", rec.LSN, muts[i].Op)
				}
				switch name {
				case "Claim":
					claimGen++
					specRec = qpSpecRec{Op: name, Gen: claimGen}
				case "Ack", "Unclaim", "Requeue":
					specRec = qpSpecRec{Op: name, Gen: claimGen}
				default:
					specRec = qpSpecRec{Op: name, Gen: 0}
				}
			}
			recs = append(recs, specRec)
		default:
			recs = append(recs, qpSpecRec{Op: "Other", Gen: 0})
		}
		return nil
	})
	if err != nil {
		h.t.Fatalf("ReplayShardRange: %v", err)
	}
	if len(recs) != int(st.DurableLSN) {
		h.t.Fatalf("WAL replay length %d != DurableLSN %d", len(recs), st.DurableLSN)
	}
	return recs
}

// qpSpecOpForMutation returns the QueuePipeline.tla action for one WAL
// mutation.  mapped is false for an op that the spec has no action for.
// touches reports whether the mutation changes the tracked item.  readWAL
// fails on an unmapped op that touches the tracked item, and the op coverage
// gate in op_coverage_test.go calls this function for every declared op.
func qpSpecOpForMutation(m *Mutation, trackedHash queue.ItemKey, trackedGID [16]byte, ptr queue.PointerKey) (name string, mapped, touches bool) {
	switch m.Op {
	case OpEnqueue:
		return "Enqueue", true, m.ItemIDHash == trackedHash
	case OpClaim:
		return "Claim", true, m.ItemIDHash == trackedHash
	case OpAckLease:
		return "Ack", true, m.ItemIDHash == trackedHash
	case OpUnclaim:
		return "Unclaim", true, m.ItemIDHash == trackedHash
	case OpRequeue:
		return "Requeue", true, m.ItemIDHash == trackedHash
	case OpCancelItem:
		return "Cancel", true, m.ItemIDHash == trackedHash
	case OpCancelGroup:
		return "Cancel", true, m.GroupID == trackedGID
	case OpBulkCancel:
		return "BulkCancel", true, m.GroupScope == ptr.Scope.L4
	}
	touches = m.ItemIDHash == trackedHash ||
		(m.ItemIDHash.IsZero() && m.GroupID == trackedGID) ||
		(m.Op == OpCancelPointer && m.Pointer == ptr)
	return "Other", false, touches
}

func evalWALPrefixMeta(walRecs []qpSpecRec, upto int) (enqLSN, lastMutLSN, leaseGen int, acked bool) {
	for i := 0; i < upto && i < len(walRecs); i++ {
		switch walRecs[i].Op {
		case "Enqueue":
			enqLSN = i + 1
			lastMutLSN = i + 1
		case "Claim":
			leaseGen = walRecs[i].Gen
			lastMutLSN = i + 1
		case "Ack":
			acked = true
			lastMutLSN = i + 1
		case "Unclaim", "Requeue", "Cancel", "BulkCancel":
			lastMutLSN = i + 1
		}
	}
	return enqLSN, lastMutLSN, leaseGen, acked
}

// projectHotFromTable inspects a real *Table + *ODirectFIFOWheelStore to build
// dramHot and inTransit. Used for BOTH the primary shard and the snapshot receiver!
func (h *qpHarness) projectHotFromTable(
	tbl *Table,
	cold *coldqueue.ODirectFIFOWheelStore,
	walRecs []qpSpecRec,
	commitLSN int,
	popDetached bool,
) (qpSpecHot, bool) {
	h.t.Helper()
	if tbl == nil {
		return qpEmptyHot(), false
	}
	walEnqLSN, walLastMutLSN, walLeaseGen, walAcked := evalWALPrefixMeta(walRecs, commitLSN)

	st := tbl.Stats()
	ipEntry, inProg := tbl.inProg.Get(h.trackedHash)

	tbl.trackerMu.Lock()
	ref, _, tracked := tbl.tracker.GetByItem(h.trackedHash)
	tombLSN, itemCanceled := tbl.tombstones.IsItemCanceled(h.trackedHash)
	inTransitItem, inTransitMap := tbl.inTransitCold[h.trackedHash]
	tbl.trackerMu.Unlock()

	inTransit := inTransitMap || popDetached
	coldHasUnpopped := cold != nil &&
		(cold.ColdWatermarkMS(queueConformVShard, h.ptr.PointerHash(), coldqueue.LaneNormal) != coldqueue.EmptyWatermarkMS ||
			cold.ColdWatermarkMS(queueConformVShard, h.ptr.PointerHash(), coldqueue.LanePriority) != coldqueue.EmptyWatermarkMS)

	var coldEnt ColdIndexEntry
	var inCold bool
	if !tracked && !inProg && !itemCanceled {
		if inTransitMap {
			coldEnt = ColdIndexEntry{
				EnqueueLSN: inTransitItem.Item.EnqueueLSN,
				MutLSN:     coldItemMutLSN(&inTransitItem.Item),
			}
			inCold = true
		} else if ent, _, ok := tbl.lookupLiveColdItem(h.trackedHash); ok {
			coldEnt = ent
			inCold = true
		}
	}

	hot := qpSpecHot{
		Status:       "none",
		EnqLSN:       walEnqLSN,
		LastMutLSN:   walLastMutLSN,
		LeaseGen:     walLeaseGen,
		BacklogCount: int(st.BacklogSize),
		TombstoneLSN: int(tombLSN),
	}

	switch {
	case itemCanceled:
		hot.Status = "canceled"
		hot.LastMutLSN = int(tombLSN)
		hot.InCold = coldHasUnpopped || inTransit
		hot.AlreadyDecremented = inTransit
	case inProg:
		hot.Status = "inprog"
		hot.EnqLSN = int(ipEntry.EnqueueLSN)
		hot.LastMutLSN = int(max(ipEntry.EnqueueLSN, ipEntry.LastMutLSN))
		hot.InCold = false
	case inCold:
		hot.Status = "queued"
		hot.EnqLSN = int(coldEnt.EnqueueLSN)
		hot.LastMutLSN = int(max(coldEnt.EnqueueLSN, coldEnt.MutLSN))
		hot.InCold = true
	case tracked && (ref.StateFlags&jobFlagInHot != 0 || ref.StateFlags&jobFlagInL0 != 0):
		hot.Status = "queued"
		hot.EnqLSN = int(ref.EnqueueLSN)
		hot.LastMutLSN = int(ref.mutLSN())
		hot.InCold = false
	case walAcked:
		hot.Status = "done"
		hot.InCold = false
	default:
		hot.Status = "none"
	}

	return hot, inTransit
}

// coldHasPopWatermark reads the real in-memory popWatermarks table from
// *coldqueue.ODirectFIFOWheelStore so WatermarkPrunedWhenNoColdSeg is checked
// against actual coldqueue state rather than omitted or inferred.
func coldHasPopWatermark(cold *coldqueue.ODirectFIFOWheelStore, vshard coldqueue.VShardID, ptr coldqueue.PointerHash) bool {
	if cold == nil {
		return false
	}
	wm := reflect.ValueOf(cold).Elem().FieldByName("popWatermarks")
	if !wm.IsValid() || wm.IsNil() {
		return false
	}
	iter := wm.MapRange()
	for iter.Next() {
		k := iter.Key()
		pField := k.FieldByName("ptr")
		var keyPtr coldqueue.PointerHash
		for i := range keyPtr {
			keyPtr[i] = byte(pField.Index(i).Uint())
		}
		if k.FieldByName("vshard").Uint() == uint64(vshard) &&
			keyPtr == ptr &&
			iter.Value().Uint() > 0 {
			return true
		}
	}
	return false
}

// coldIdxIsFlushed reports whether PebbleColdIndex has durably flushed its
// latest write to an SST (flushedSeq >= writeSeq).
func coldIdxIsFlushed(p *PebbleColdIndex) bool {
	if p == nil {
		return false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.flushedSeq >= p.writeSeq
}

// readColdDisk projects coldDisk strictly from the actual durable files on
// h.coldFS (0x10-0x12 segments) + h.cold popWatermarks +
// h.cold.LatestCheckpoint (0x13) + h.cold.MaxPersistedLSN() + PebbleColdIndex
// flush watermarks, with ZERO harness shadow booleans!
func (h *qpHarness) readColdDisk(walRecs []qpSpecRec) qpSpecCold {
	h.t.Helper()
	if h.cold == nil {
		return qpEmptyCold()
	}
	cd := qpEmptyCold()

	diskItem := scanColdFSForTrackedItem(h.coldFS, h.trackedHash)
	if diskItem.Found {
		cd.SegHasItem = true
		cd.SegEnqLSN = diskItem.EnqLSN
		cd.SegLastMutLSN = diskItem.LastMutLSN
		coldHasLive := h.cold.ColdWatermarkMS(queueConformVShard, h.ptr.PointerHash(), coldqueue.LaneNormal) != coldqueue.EmptyWatermarkMS ||
			h.cold.ColdWatermarkMS(queueConformVShard, h.ptr.PointerHash(), coldqueue.LanePriority) != coldqueue.EmptyWatermarkMS
		cd.SegPendingRetire = !coldHasLive
	}
	cd.PopWatermark = coldHasPopWatermark(h.cold, queueConformVShard, h.ptr.PointerHash())

	cd.MaxLSN = int(h.cold.MaxPersistedLSN())
	var ckptCommittedEpoch uint64
	var ckptAbortedEpochs []EpochRange
	if ckpt, ok := h.cold.LatestCheckpoint(queueConformVShard); ok {
		cd.CkptLSN = int(ckpt.CheckpointLSN)
		if cd.CkptLSN > cd.MaxLSN {
			cd.MaxLSN = cd.CkptLSN
		}
		for _, po := range ckpt.PopOffsets {
			if po.VShard == queueConformVShard && po.PointerHash == h.ptr.PointerHash() && (po.ConsumedIdx > 0 || po.SeqNum > 0) {
				cd.CkptPopped = true
				break
			}
		}
		if len(ckpt.Payload) > 0 {
			snap, err := decodeCheckpointPayload(ckpt.Payload)
			if err != nil {
				h.t.Fatalf("decodeCheckpointPayload: %v", err)
			}
			ckptCommittedEpoch = snap.ColdIdxCommittedEpoch
			ckptAbortedEpochs = snap.ColdIdxAbortedEpochs
			enqLSN, lastMutLSN, leaseGen, acked := evalWALPrefixMeta(walRecs, cd.CkptLSN)
			cd.CkptEnqLSN = enqLSN
			cd.CkptLastMutLSN = lastMutLSN
			cd.CkptLeaseGen = leaseGen

			var foundTomb uint64
			for _, it := range snap.ItemTombs {
				if it.Key == h.trackedHash {
					foundTomb = it.CancelLSN
				}
			}
			foundInProg := false
			for _, ip := range snap.InProgItems {
				if ip.ItemIDHash == h.trackedHash {
					foundInProg = true
					cd.CkptEnqLSN = int(ip.EnqueueLSN)
					cd.CkptLastMutLSN = int(max(ip.EnqueueLSN, ip.LastMutLSN))
				}
			}
			foundColdRef := false
			if h.coldIdx != nil && snap.ColdIdxCommittedEpoch > 0 {
				if ent, ok, err := h.coldIdx.GetItem(h.trackedHash, snap.ColdIdxCommittedEpoch, snap.ColdIdxAbortedEpochs); err == nil && ok {
					foundColdRef = true
					cd.CkptEnqLSN = int(ent.EnqueueLSN)
					cd.CkptLastMutLSN = int(max(ent.EnqueueLSN, ent.MutLSN))
				}
			}
			foundHead := false
			for _, hi := range snap.HeadItems {
				if hi.ItemIDHash == h.trackedHash {
					foundHead = true
					cd.CkptEnqLSN = int(hi.EnqueueLSN)
					cd.CkptLastMutLSN = int(max(hi.EnqueueLSN, hi.LastMutLSN))
				}
			}

			switch {
			case foundTomb > 0:
				cd.CkptStatus = "canceled"
				cd.CkptTombLSN = int(foundTomb)
				cd.CkptLastMutLSN = int(foundTomb)
			case foundInProg:
				cd.CkptStatus = "inprog"
			case foundColdRef || foundHead:
				cd.CkptStatus = "queued"
			case acked:
				cd.CkptStatus = "done"
			default:
				cd.CkptStatus = "none"
			}
			cd.CkptAlreadyDec = false
		}
	}

	// Project ColdIndex flush/commit state directly from h.coldIdx + 0x13 epoch bounds.
	cd.IdxState = "none"
	if h.coldIdx != nil {
		committedFound := false
		if ckptCommittedEpoch > 0 && cd.SegHasItem && !cd.CkptPopped && cd.CkptStatus == "queued" {
			if _, ok, err := h.coldIdx.GetItem(h.trackedHash, ckptCommittedEpoch, ckptAbortedEpochs); err == nil && ok {
				committedFound = true
			}
		}
		if committedFound {
			cd.IdxState = "committed"
		} else if tbl := h.tbl(); tbl != nil {
			maxValid, aborted := tbl.coldIdxReadState()
			if _, ok, err := h.coldIdx.GetItem(h.trackedHash, maxValid, aborted); err == nil && ok {
				if coldIdxIsFlushed(h.coldIdx) {
					cd.IdxState = "flushed"
				} else {
					cd.IdxState = "unflushed"
				}
			}
		} else if maxW := h.coldIdx.MaxWrittenEpoch(); maxW > 0 {
			if _, ok, err := h.coldIdx.GetItem(h.trackedHash, maxW, nil); err == nil && ok {
				if coldIdxIsFlushed(h.coldIdx) {
					cd.IdxState = "flushed"
				} else {
					cd.IdxState = "unflushed"
				}
			}
		}
	}
	return cd
}

// projectSnapFromReceiver projects 2-family ExportSnapshot strictly from the live
// receiver Shard's installed state, receiverColdFS (SnapshotFamilyBlock), and
// receiverColdIdx (SnapshotFamilyAux) — NEVER from the source table!
func (h *qpHarness) projectSnapFromReceiver(walRecs []qpSpecRec) qpSpecSnap {
	h.t.Helper()
	if h.receiverSh == nil {
		return qpEmptySnap()
	}
	snapLSN := int(h.receiverSh.CommittedLSN())
	item, _ := h.projectHotFromTable(h.receiverSh.Table(), h.receiverCold, walRecs, snapLSN, false)
	hasSeg := scanColdFSForTrackedItem(h.receiverColdFS, h.trackedHash).Found
	hasAux := false
	if h.receiverColdIdx != nil && h.receiverCold != nil && hasSeg {
		if ckpt, ok := h.receiverCold.LatestCheckpoint(queueConformVShard); ok && len(ckpt.Payload) > 0 {
			if ckptSnap, err := decodeCheckpointPayload(ckpt.Payload); err == nil && ckptSnap.ColdIdxCommittedEpoch > 0 {
				if _, found, gErr := h.receiverColdIdx.GetItem(h.trackedHash, ckptSnap.ColdIdxCommittedEpoch, ckptSnap.ColdIdxAbortedEpochs); gErr == nil && found {
					hasAux = true
				}
			}
		}
	}
	return qpSpecSnap{
		Valid:  snapLSN > 0,
		LSN:    snapLSN,
		HasSeg: hasSeg,
		HasAux: hasAux,
		Item:   item,
	}
}

func (h *qpHarness) observe(action string) {
	h.t.Helper()
	walRecs := h.readWAL()
	walCkpt := 1
	persistedCommit := 0
	if h.w != nil {
		if c := h.w.Checkpoint(queueConformShardID); c > 1 {
			walCkpt = int(c)
		}
		persistedCommit = int(h.w.PersistedCommittedLSN(queueConformShardID))
	}
	commitLSN := 0
	overlayBytes := int64(0)
	fenced := true
	needsCatchup := false
	if h.sh != nil {
		commitLSN = int(h.sh.CommittedLSN())
		fenced = h.sh.IsFenced()
		needsCatchup = h.sh.NeedsCatchup()
		if tbl := h.sh.Table(); tbl != nil {
			overlayBytes = tbl.Stats().OverlayBytes
		}
	}

	overlay := qpEmptyOverlay()
	if overlayBytes > 0 {
		for i := commitLSN + 1; i <= len(walRecs) && i <= queuePipelineConformMaxLSN; i++ {
			overlay[i-1] = walRecs[i-1]
		}
	}

	dramHot, inTransit := h.projectHotFromTable(h.tbl(), h.cold, walRecs, commitLSN, h.popDetached)
	coldDisk := h.readColdDisk(walRecs)
	snap := h.projectSnapFromReceiver(walRecs)
	installMarker := h.cold != nil && h.cold.HasInstallMarker()
	if !needsCatchup && h.cold != nil && h.cold.NeedsCatchup() {
		needsCatchup = true
	}
	installPhase := h.installPhase
	if installPhase == "" {
		installPhase = "none"
	}

	h.observations = append(h.observations, qpObs{
		Action: action,
		State: map[string]any{
			"wal":             walRecs,
			"walCkpt":         walCkpt,
			"quorumCommit":    h.quorumCommit,
			"commitLSN":       commitLSN,
			"persistedCommit": persistedCommit,
			"fenced":          fenced,
			"truncTarget":     -1,
			"overlay":         overlay,
			"dramHot":         dramHot,
			"inTransit":       inTransit,
			"coldDisk":        coldDisk.specValue(),
			"ckptCutActive":   h.ckptCutActive,
			"ckptCutLSN":      h.ckptCutLSN,
			"snap":            snap,
			"installMarker":   installMarker,
			"needsCatchup":    needsCatchup,
			"installPhase":    installPhase,
		},
	})
}

func (h *qpHarness) flushAndCheckpointObserved(ctx context.Context, wantLSN uint64) {
	h.t.Helper()
	var hooked atomic.Bool
	sim.SetPointHook(func(point string) {
		if point != "coldqueue.checkpoint.before_commit_footer" || !hooked.CompareAndSwap(false, true) {
			return
		}
		h.ckptCutActive = true
		h.ckptCutLSN = int(wantLSN)
		h.observe("BeginCheckpointCut")
	})
	ckptLSN, err := h.sh.FlushAndCheckpoint(ctx)
	sim.SetPointHook(nil)
	if err != nil || ckptLSN != wantLSN {
		h.t.Fatalf("FlushAndCheckpoint(%d): ckpt=%d err=%v", wantLSN, ckptLSN, err)
	}
	if !hooked.Load() {
		h.t.Fatalf("expected coldqueue.checkpoint.before_commit_footer point hook to fire for ckptLSN=%d", wantLSN)
	}
	h.ckptCutActive = false
	h.ckptCutLSN = 0
	h.observe("FinishWriteCheckpoint")
}

func (h *qpHarness) crashAndReopen(ctx context.Context, mode sim.PowerLossMode) {
	h.t.Helper()
	// Abrupt power loss: drop unsynced data on both SimFS instances without closing cleanly.
	h.walFS.Crash(mode)
	h.coldFS.Crash(mode)
	if h.coldIdx != nil {
		_ = h.coldIdx.Close()
		h.coldIdx = nil
	}
	h.sh = nil
	h.cold = nil
	h.w = nil
	h.ckptCutActive = false
	h.ckptCutLSN = 0
	h.installPhase = "none"

	w, err := wal.Open(h.walFS, wal.WithClock(h.clk), wal.WithPerShardLSN(true))
	if err != nil {
		h.t.Fatalf("reopen wal after crash: %v", err)
	}
	h.w = w

	cold, err := coldqueue.Open(coldqueue.Options{
		FS:     h.coldFS,
		Clock:  h.clk,
		SyncIO: true,
	})
	if err != nil {
		h.t.Fatalf("reopen coldqueue after crash: %v", err)
	}
	h.cold = cold

	coldIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/coldidx",
		FS:            h.coldIdxFS,
		MemTableBytes: 1 << 20,
	})
	if err != nil {
		h.t.Fatalf("reopen PebbleColdIndex after crash: %v", err)
	}
	h.coldIdx = coldIdx

	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:                queueConformShardID,
		VShard:                 queueConformVShard,
		WAL:                    w,
		Cold:                   cold,
		ColdIndex:              coldIdx,
		Clock:                  h.clk,
		RecordType:             DefaultQueueRecordType,
		Term:                   queueConformTerm,
		StartFenced:            true,
		CommitTracking:         true,
		MaxKHot:                4,
		MinKHot:                1,
		MaxParkTTLMS:           5000,
		PoisonOnFree:           true,
		DisableShallowColdFIFO: true,
	})
	if err != nil {
		h.t.Fatalf("OpenShard after crash: %v", err)
	}
	setTestStageOnly(sh, true)
	h.sh = sh
}

// ============================================================================
// TestQueuePipelineConform: Real everystate conform against QueuePipeline.tla
// ============================================================================

func TestQueuePipelineConform(t *testing.T) {
	everystateBin := lookupQueueEverystateBinary(t)
	ctx := context.Background()

	var scenario1Obs []qpObs
	var scenario2Obs []qpObs
	var scenario3Obs []qpObs
	var scenario6Obs []qpObs
	var scenario7Obs []qpObs
	var scenario8Obs []qpObs

	// Scenario 1: Enqueue -> Commit -> Persist -> Spill -> WriteCheckpoint(1) ->
	// PopColdDetach (via sim.SetPointHook on "queue.pop.after_detach") ->
	// concurrent StageCancel + AdvanceCommit -> PopColdPublish (no double-decrement!) ->
	// PersistCommit -> WriteCheckpoint(2) -> RetireColdBlock -> ReclaimWAL ->
	// SimFS.Crash + OpenShard reopen!
	t.Run("pop_detach_cancel_publish_retire_checkpoint_reclaim_crash", func(t *testing.T) {
		h := newQPHarness(t, 1001)
		defer h.close()

		h.observe("") // Init

		// LSN 1: Enqueue tracked item (uncommitted in overlay).
		enqResp, err := h.tbl().Enqueue(ctx, queue.EnqueueReq{
			Pointer: h.ptr,
			ItemID:  h.trackedID,
			GroupID: h.trackedGID,
			AtMS:    h.clk.NowMS(),
			Payload: []byte("pipeline-payload-1"),
		})
		if err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		if enqResp.LSN != 1 {
			t.Fatalf("expected LSN 1, got %d", enqResp.LSN)
		}
		if st := h.tbl().Stats(); st.BacklogSize != 0 || st.OverlayBytes == 0 {
			t.Fatalf("expected uncommitted item in overlay, got %+v", st)
		}
		h.observe("StageEnqueue")

		// AdvanceCommit(1) -> immediately promotes to volatile DRAM via Shard.
		h.quorumCommit = 1
		h.sh.AdvanceCommit(1)
		if err := h.sh.FlushPendingReplicated(); err != nil {
			t.Fatalf("FlushPendingReplicated(1): %v", err)
		}
		if st := h.tbl().Stats(); st.BacklogSize != 1 || st.HotItemCount != 1 || st.OverlayBytes != 0 {
			t.Fatalf("expected committed item in DRAM, got %+v", st)
		}
		h.observe("AdvanceCommit")

		// PersistCommit(1) -> wal.ckpt persisted commit barrier reaches 1.
		if err := h.sh.PersistCommit(1); err != nil {
			t.Fatalf("PersistCommit(1): %v", err)
		}
		h.observe("PersistCommit")

		// Spill tracked item to real ODirectFIFOWheelStore (0x11 block on SimFS).
		h.tbl().spillPointerUpTo(h.ptr, 0, h.sh.PersistedCommittedLSN())
		if err := h.cold.FlushUpTo(ctx, queueConformVShard, 1); err != nil {
			t.Fatalf("FlushUpTo(1): %v", err)
		}
		if st := h.tbl().Stats(); st.HotItemCount != 0 || st.ColdItemCount != 1 || st.BacklogSize != 1 {
			t.Fatalf("expected item spilled to cold, got %+v", st)
		}
		if disk := scanColdFSForTrackedItem(h.coldFS, h.trackedHash); !disk.Found || disk.EnqLSN != 1 || disk.LastMutLSN != 1 {
			t.Fatalf("expected physical cold segment on coldFS, got %+v", disk)
		}
		h.observe("SpillToCold")

		// Write 0x13 checkpoint at LSN 1 (BeginCheckpointCut -> FinishWriteCheckpoint)
		// and keep a snapshot pin across the pop/checkpoint so we can observe
		// FinishWriteCheckpoint (block still physically retained on disk) and
		// RetireColdBlock (physical block recycled on unpin) as distinct real disk states!
		h.flushAndCheckpointObserved(ctx, 1)

		_, pinLSN, _, unpin, err := h.sh.PinSnapshotWithHandle(1)
		if err != nil || pinLSN != 1 {
			t.Fatalf("PinSnapshotWithHandle(1): lsn=%d err=%v", pinLSN, err)
		}
		unpinned := false
		defer func() {
			if !unpinned {
				unpin()
			}
		}()

		// PopColdDetach -> concurrent StageCancel(2) + AdvanceCommit(2) inside
		// sim.SetPointHook("queue.pop.after_detach") -> PopColdPublish (no double-decrement!).
		var hooked atomic.Bool
		var hookErr error
		sim.SetPointHook(func(point string) {
			if point != "queue.pop.after_detach" || !hooked.CompareAndSwap(false, true) {
				return
			}
			h.popDetached = true
			defer func() { h.popDetached = false }()

			// Physical 0x11 block MUST still be intact on coldFS while detached in-transit!
			if disk := scanColdFSForTrackedItem(h.coldFS, h.trackedHash); !disk.Found {
				hookErr = errors.New("physical cold segment vanished prematurely during PopColdDetach")
				return
			}
			h.observe("PopColdDetach")

			// Concurrent StageCancel (LSN 2) while item is in-transit!
			if cerr := h.tbl().CancelItem(ctx, queue.CancelItemReq{
				Pointer:    h.ptr,
				ItemIDHash: h.trackedHash,
				GroupID:    h.trackedGID,
			}); cerr != nil {
				hookErr = fmt.Errorf("CancelItem during pop.after_detach: %w", cerr)
				return
			}
			h.observe("StageCancel")

			// Concurrent AdvanceCommit(2): decrements BacklogSize to 0 immediately.
			h.quorumCommit = 2
			h.sh.AdvanceCommit(2)
			if err := h.sh.FlushPendingReplicated(); err != nil {
				hookErr = fmt.Errorf("FlushPendingReplicated(2): %w", err)
				return
			}
			if st := h.tbl().Stats(); st.BacklogSize != 0 || st.ColdItemCount != 0 {
				hookErr = fmt.Errorf("expected BacklogSize=0 after cancel commit, got %+v", st)
				return
			}
			h.observe("AdvanceCommit")
		})
		refillErr := h.tbl().refillPointerFromCold(ctx, h.ptr, 4, 1)
		sim.SetPointHook(nil)
		if refillErr != nil {
			t.Fatalf("refillPointerFromCold: %v", refillErr)
		}
		if hookErr != nil {
			t.Fatalf("hook error: %v", hookErr)
		}
		if !hooked.Load() {
			t.Fatalf("expected queue.pop.after_detach point hook to fire")
		}
		if st := h.tbl().Stats(); st.BacklogSize != 0 || st.HotItemCount != 0 || st.ColdItemCount != 0 {
			t.Fatalf("double-decrement or leaked hot item after PopColdPublish: %+v", st)
		}
		if disk := scanColdFSForTrackedItem(h.coldFS, h.trackedHash); !disk.Found {
			t.Fatalf("physical cold segment retired before replacement 0x13 checkpoint")
		}
		h.observe("PopColdPublish")

		// PersistCommit(2) before 0x13 WriteCheckpoint.
		if err := h.sh.PersistCommit(2); err != nil {
			t.Fatalf("PersistCommit(2): %v", err)
		}
		h.observe("PersistCommit")

		// BeginCheckpointCut -> FinishWriteCheckpoint (0x13 rotating checkpoint at
		// LSN 2 via Shard.FlushAndCheckpoint). Because pinID still pins the 0x11
		// block, the segment stays physically on disk with segPendingRetire=true
		// until unpin() triggers deferred recycle!
		h.flushAndCheckpointObserved(ctx, 2)
		if disk := scanColdFSForTrackedItem(h.coldFS, h.trackedHash); !disk.Found {
			t.Fatalf("expected pinned 0x11 block still present until unpin")
		}

		// RetireColdBlock: release snapshot pin -> coldqueue physically recycles the
		// deferred 0x11 block to BlockTypeFree now that 0x13 checkpoint at LSN 2 is durable!
		unpin()
		unpinned = true
		if disk := scanColdFSForTrackedItem(h.coldFS, h.trackedHash); disk.Found {
			t.Fatalf("expected 0x11 block physically recycled on coldFS after unpin, still found %+v", disk)
		}
		h.observe("RetireColdBlock")

		// ReclaimWAL via Shard.ReclaimWAL (StartReclaim -> FinishReclaim).
		if err := h.sh.ReclaimWAL(ctx); err != nil {
			t.Fatalf("Shard.ReclaimWAL: %v", err)
		}
		if gotCkpt := h.w.Checkpoint(queueConformShardID); gotCkpt != 3 {
			t.Fatalf("expected walCkpt=3, got %d", gotCkpt)
		}
		h.observe("FinishReclaim")

		// SimFS.Crash(PowerLossDropAll) + reopen via OpenShard!
		h.crashAndReopen(ctx, sim.PowerLossDropAll)
		if st := h.tbl().Stats(); st.BacklogSize != 0 || st.InProgCount != 0 || st.CheckpointLSN != 2 {
			t.Fatalf("unexpected post-crash table stats: %+v", st)
		}
		if cs := h.cold.Stats(); cs.LiveItems != 0 {
			t.Fatalf("canceled item resurrected after crash: cold=%+v", cs)
		}
		h.observe("CrashAndRecover")

		scenario1Obs = h.observations
		requireQueuePipelineConform(t, everystateBin, t.Name(), h.observations)
	})

	// Scenario 2: Enqueue -> Commit -> Persist -> Claim -> Commit -> StageRequeue ->
	// AdvanceCommit (with persistedCommit STILL below requeue LSN!) -> verify cold
	// does NOT spill unpersisted requeue -> PersistCommit -> SpillToCold ->
	// WriteCheckpoint -> crash & recover!
	t.Run("requeue_last_mut_lsn_spill_gate", func(t *testing.T) {
		h := newQPHarness(t, 2001)
		defer h.close()

		h.observe("") // Init

		// LSN 1: Enqueue -> Commit -> Persist(1).
		if _, err := h.tbl().Enqueue(ctx, queue.EnqueueReq{
			Pointer: h.ptr,
			ItemID:  h.trackedID,
			GroupID: h.trackedGID,
			AtMS:    h.clk.NowMS(),
			Payload: []byte("requeue-v1"),
		}); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		h.observe("StageEnqueue")
		h.quorumCommit = 1
		h.sh.AdvanceCommit(1)
		if err := h.sh.FlushPendingReplicated(); err != nil {
			t.Fatalf("FlushPendingReplicated(1): %v", err)
		}
		h.observe("AdvanceCommit")
		if err := h.sh.PersistCommit(1); err != nil {
			t.Fatalf("PersistCommit(1): %v", err)
		}
		h.observe("PersistCommit")

		// LSN 2: Claim -> Commit (persistedCommit stays 1!).
		if _, err := h.tbl().ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    h.ptr,
			MaxItems:   1,
			LeaseTTLMS: 5000,
			ClientID:   "exec-requeue",
		}); err != nil {
			t.Fatalf("ClaimBatch: %v", err)
		}
		h.observe("StageClaim")
		h.quorumCommit = 2
		h.sh.AdvanceCommit(2)
		if err := h.sh.FlushPendingReplicated(); err != nil {
			t.Fatalf("FlushPendingReplicated(2): %v", err)
		}
		ipEntry, ok := h.tbl().inProg.Get(h.trackedHash)
		if !ok {
			t.Fatalf("expected tracked item in inProg after Claim commit")
		}
		h.observe("AdvanceCommit")

		// LSN 3: StageRequeue -> AdvanceCommit(3) while persistedCommit is STILL 1!
		if err := h.tbl().Requeue(ctx, queue.RequeueReq{
			ItemIDHash:     h.trackedHash,
			LeaseToken:     ipEntry.LeaseToken,
			NewAtMS:        h.clk.NowMS(),
			ReplacePayload: true,
			Payload:        []byte("requeue-v2"),
		}); err != nil {
			t.Fatalf("Requeue: %v", err)
		}
		h.observe("StageRequeue")
		h.quorumCommit = 3
		h.sh.AdvanceCommit(3)
		if err := h.sh.FlushPendingReplicated(); err != nil {
			t.Fatalf("FlushPendingReplicated(3): %v", err)
		}
		if st := h.tbl().Stats(); st.BacklogSize != 1 || st.HotItemCount != 1 || st.InProgCount != 0 {
			t.Fatalf("expected item requeued hot after commit, got %+v", st)
		}
		h.observe("AdvanceCommit")

		// Attempt spill while persistedCommit == 1 < lastMutLSN == 3 (even though enqLSN == 1 <= 1!):
		// cold MUST NOT spill the unpersisted requeue!
		h.tbl().spillPointerUpTo(h.ptr, 0, h.sh.PersistedCommittedLSN())
		if err := h.cold.FlushUpTo(ctx, queueConformVShard, h.sh.PersistedCommittedLSN()); err != nil {
			t.Fatalf("FlushUpTo(1): %v", err)
		}
		if st := h.tbl().Stats(); st.ColdItemCount != 0 || st.HotItemCount != 1 {
			t.Fatalf("unpersisted requeue illegally spilled to cold: %+v", st)
		}
		if disk := scanColdFSForTrackedItem(h.coldFS, h.trackedHash); disk.Found {
			t.Fatalf("unpersisted requeue materialized on coldFS: %+v", disk)
		}
		if h.cold.MaxPersistedLSN() != 0 {
			t.Fatalf("expected cold MaxPersistedLSN=0, got %d", h.cold.MaxPersistedLSN())
		}

		// Now PersistCommit(3) -> SpillToCold succeeds with segLastMutLSN=3!
		if err := h.sh.PersistCommit(3); err != nil {
			t.Fatalf("PersistCommit(3): %v", err)
		}
		h.observe("PersistCommit")

		h.tbl().spillPointerUpTo(h.ptr, 0, h.sh.PersistedCommittedLSN())
		if err := h.cold.FlushUpTo(ctx, queueConformVShard, 3); err != nil {
			t.Fatalf("FlushUpTo(3): %v", err)
		}
		if st := h.tbl().Stats(); st.ColdItemCount != 1 || st.HotItemCount != 0 || st.BacklogSize != 1 {
			t.Fatalf("expected requeued item spilled to cold after PersistCommit(3), got %+v", st)
		}
		if disk := scanColdFSForTrackedItem(h.coldFS, h.trackedHash); !disk.Found || disk.EnqLSN != 1 || disk.LastMutLSN != 3 {
			t.Fatalf("expected cold segment (enq=1, lastMut=3) on coldFS, got %+v", disk)
		}
		h.observe("SpillToCold")

		// BeginCheckpointCut -> FinishWriteCheckpoint (3) via Shard.FlushAndCheckpoint.
		h.flushAndCheckpointObserved(ctx, 3)

		// SimFS.Crash + OpenShard reopen!
		h.crashAndReopen(ctx, sim.PowerLossDropAll)
		if st := h.tbl().Stats(); st.BacklogSize != 1 || st.ColdItemCount != 1 || st.CheckpointLSN != 3 {
			t.Fatalf("unexpected post-crash state for requeued cold item: %+v", st)
		}
		h.observe("CrashAndRecover")

		scenario2Obs = h.observations
		requireQueuePipelineConform(t, everystateBin, t.Name(), h.observations)

		// Post-conformance verification: unfence, claim recovered item, and assert
		// payload is "requeue-v2" (not reverted to "requeue-v1").
		h.sh.Unfence(0)
		setTestStageOnly(h.sh, false)
		clm, err := h.tbl().ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    h.ptr,
			MaxItems:   1,
			LeaseTTLMS: 5000,
			ClientID:   "exec-post-crash",
		})
		if err != nil || len(clm.Items) != 1 || string(clm.Items[0].Payload) != "requeue-v2" {
			t.Fatalf("expected recovered requeue-v2 payload, got %+v err=%v", clm.Items, err)
		}
	})

	// Scenario 3: Enqueue -> Commit -> Claim -> Commit -> Ack -> Commit ->
	// PersistCommit -> FlushAndCheckpoint -> reject too-new PinSnapshotWithHandle(persisted+1) ->
	// Shard.PinSnapshotWithHandle -> full real receiver Shard install -> observe
	// ExportSnapshot directly from receiver's installed state -> Fence ->
	// reject invalid-anchor TruncateWAL(persisted-1) -> WipeForInstall -> ResetFromSnapshot!
	t.Run("claim_ack_checkpoint_snapshot_install_real_receiver", func(t *testing.T) {
		h := newQPHarness(t, 2002)
		defer h.close()

		h.observe("") // Init

		// LSN 1: Enqueue -> Commit.
		if _, err := h.tbl().Enqueue(ctx, queue.EnqueueReq{
			Pointer: h.ptr,
			ItemID:  h.trackedID,
			GroupID: h.trackedGID,
			AtMS:    h.clk.NowMS(),
			Payload: []byte("snap-payload"),
		}); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		h.observe("StageEnqueue")
		h.quorumCommit = 1
		h.sh.AdvanceCommit(1)
		if err := h.sh.FlushPendingReplicated(); err != nil {
			t.Fatalf("FlushPendingReplicated(1): %v", err)
		}
		h.observe("AdvanceCommit")

		// LSN 2: Claim -> Commit.
		if _, err := h.tbl().ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    h.ptr,
			MaxItems:   1,
			LeaseTTLMS: 5000,
			ClientID:   "exec-snap",
		}); err != nil {
			t.Fatalf("ClaimBatch: %v", err)
		}
		h.observe("StageClaim")
		h.quorumCommit = 2
		h.sh.AdvanceCommit(2)
		if err := h.sh.FlushPendingReplicated(); err != nil {
			t.Fatalf("FlushPendingReplicated(2): %v", err)
		}
		ipEntry, ok := h.tbl().inProg.Get(h.trackedHash)
		if !ok {
			t.Fatalf("expected tracked item in inProg after Claim commit")
		}
		h.observe("AdvanceCommit")

		// LSN 3: Ack -> Commit.
		if err := h.tbl().AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: h.trackedHash,
			LeaseToken: ipEntry.LeaseToken,
			ClientID:   "exec-snap",
		}); err != nil {
			t.Fatalf("AckLease: %v", err)
		}
		h.observe("StageAck")
		h.quorumCommit = 3
		h.sh.AdvanceCommit(3)
		if err := h.sh.FlushPendingReplicated(); err != nil {
			t.Fatalf("FlushPendingReplicated(3): %v", err)
		}
		if st := h.tbl().Stats(); st.BacklogSize != 0 || st.InProgCount != 0 {
			t.Fatalf("expected empty table after Ack commit, got %+v", st)
		}
		h.observe("AdvanceCommit")

		// PersistCommit(3) -> BeginCheckpointCut -> FinishWriteCheckpoint (3) via Shard.
		if err := h.sh.PersistCommit(3); err != nil {
			t.Fatalf("PersistCommit(3): %v", err)
		}
		h.observe("PersistCommit")
		h.flushAndCheckpointObserved(ctx, 3)

		// Verify Shard rejects too-new PinSnapshotWithHandle(persisted+1) with ErrSnapshotTooNew!
		persisted := h.sh.PersistedCommittedLSN()
		if _, _, _, _, err := h.sh.PinSnapshotWithHandle(persisted + 1); !errors.Is(err, coldqueue.ErrSnapshotTooNew) {
			t.Fatalf("expected ErrSnapshotTooNew for minSnapLSN=%d, got %v", persisted+1, err)
		}

		// Pin snapshot via Shard.PinSnapshotWithHandle(3) and install into a REAL receiver Shard!
		pinID, actualSnapLSN, files, unpin, err := h.sh.PinSnapshotWithHandle(3)
		if err != nil {
			t.Fatalf("Shard.PinSnapshotWithHandle(3): %v", err)
		}
		if actualSnapLSN != 3 || len(files) == 0 {
			unpin()
			t.Fatalf("unexpected snapshot pin: actualSnapLSN=%d files=%d", actualSnapLSN, len(files))
		}
		if h.cold.Stats().PinnedBlocks == 0 {
			unpin()
			t.Fatalf("expected PinnedBlocks > 0 while snapshot is pinned")
		}

		recvWALFS := sim.NewSimFS(sim.NewRand(2098))
		recvColdFS := sim.NewSimFS(sim.NewRand(2099))
		recvColdFS.SetRequireAlignedIO(coldqueue.PageSize)
		recvColdIdxFS := vfs.NewMem()
		recvWAL, err := wal.Open(recvWALFS, wal.WithClock(h.clk), wal.WithPerShardLSN(true))
		if err != nil {
			unpin()
			t.Fatalf("open receiver wal: %v", err)
		}
		recvCold, err := coldqueue.Open(coldqueue.Options{
			FS:     recvColdFS,
			Clock:  h.clk,
			SyncIO: true,
		})
		if err != nil {
			unpin()
			_ = recvWAL.Close()
			t.Fatalf("open receiver cold: %v", err)
		}
		recvColdIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           "/recv-coldidx",
			FS:            recvColdIdxFS,
			MemTableBytes: 1 << 20,
		})
		if err != nil {
			unpin()
			_ = recvCold.Close()
			_ = recvWAL.Close()
			t.Fatalf("open receiver cold index: %v", err)
		}
		recvSh, err := OpenShard(ctx, ShardOptions{
			ShardID:        queueConformShardID,
			VShard:         queueConformVShard,
			WAL:            recvWAL,
			Cold:           recvCold,
			ColdIndex:      recvColdIdx,
			Clock:          h.clk,
			RecordType:     DefaultQueueRecordType,
			Term:           queueConformTerm,
			CommitTracking: true,
		})
		if err != nil {
			unpin()
			_ = recvColdIdx.Close()
			_ = recvCold.Close()
			_ = recvWAL.Close()
			t.Fatalf("open receiver shard: %v", err)
		}
		setTestStageOnly(recvSh, true)
		h.receiverWAL = recvWAL
		h.receiverCold = recvCold
		h.receiverColdFS = recvColdFS
		h.receiverColdIdxFS = recvColdIdxFS
		h.receiverColdIdx = recvColdIdx
		h.receiverSh = recvSh

		// Real receiver lifecycle: WipeForInstall -> chunk copy -> FinalizeSnapshotFile ->
		// ResetFromSnapshot -> RestoreFromCheckpoint (performed inside Shard.ResetFromSnapshot)!
		if err := recvSh.WipeForInstall(); err != nil {
			unpin()
			t.Fatalf("receiver WipeForInstall: %v", err)
		}
		if !recvSh.NeedsCatchup() || !recvCold.HasInstallMarker() || !recvCold.NeedsCatchup() {
			unpin()
			t.Fatalf("expected receiver install marker and needsCatchup during install")
		}
		chunkBuf := make([]byte, 64<<10)
		for _, sf := range files {
			var off int64
			for off < sf.Size {
				n, rerr := h.sh.ReadSnapshotChunkForPin(pinID, sf.Family, sf.Name, off, chunkBuf)
				if rerr != nil && !errors.Is(rerr, io.EOF) {
					unpin()
					t.Fatalf("ReadSnapshotChunkForPin(%d, %s, %d): %v", sf.Family, sf.Name, off, rerr)
				}
				if n > 0 {
					if werr := recvSh.WriteSnapshotChunk(sf.Family, sf.Name, off, chunkBuf[:n]); werr != nil {
						unpin()
						t.Fatalf("WriteSnapshotChunk(%d, %s, %d): %v", sf.Family, sf.Name, off, werr)
					}
					off += int64(n)
				}
				if errors.Is(rerr, io.EOF) {
					break
				}
			}
			if off != sf.Size {
				unpin()
				t.Fatalf("short snapshot copy for %s: got %d want %d", sf.Name, off, sf.Size)
			}
			if ferr := recvSh.FinalizeSnapshotFile(sf.Family, sf.Name, sf.Checksum); ferr != nil {
				unpin()
				t.Fatalf("FinalizeSnapshotFile(%d, %s): %v", sf.Family, sf.Name, ferr)
			}
		}
		if err := recvSh.ResetFromSnapshot(ctx, queueConformTerm, actualSnapLSN, 0x1234); err != nil {
			unpin()
			t.Fatalf("receiver ResetFromSnapshot: %v", err)
		}
		if recvSh.NeedsCatchup() || recvCold.HasInstallMarker() || recvCold.NeedsCatchup() {
			unpin()
			t.Fatalf("receiver install marker/needsCatchup should clear after ResetFromSnapshot")
		}
		if rCkpt, ok := recvCold.LatestCheckpoint(queueConformVShard); !ok || rCkpt.CheckpointLSN != 3 {
			unpin()
			t.Fatalf("receiver checkpoint mismatch: ok=%v ckpt=%+v", ok, rCkpt)
		} else if err := recvSh.Table().RestoreFromCheckpoint(rCkpt); err != nil {
			unpin()
			t.Fatalf("receiver RestoreFromCheckpoint: %v", err)
		}
		if rst := recvSh.Table().Stats(); rst.BacklogSize != 0 || rst.InProgCount != 0 || rst.CheckpointLSN != 3 {
			unpin()
			t.Fatalf("unexpected receiver restored state: %+v", rst)
		}
		unpin()
		if h.cold.Stats().PinnedBlocks != 0 {
			t.Fatalf("expected PinnedBlocks=0 after unpin, got %d", h.cold.Stats().PinnedBlocks)
		}

		// Observe ExportSnapshot directly from receiverSh's installed state!
		h.observe("ExportSnapshot")

		// Fence primary shard and verify invalid-anchor TruncateWAL(persisted-1) is
		// rejected with wal.ErrTruncateBelowCommitted!
		_, _, _, _ = h.sh.Fence()
		h.observe("FenceStore")
		if err := h.sh.TruncateWAL(persisted - 1); !errors.Is(err, wal.ErrTruncateBelowCommitted) {
			t.Fatalf("expected ErrTruncateBelowCommitted for target=%d, got %v", persisted-1, err)
		}
		if err := h.sh.RebuildFromWAL(persisted - 1); !errors.Is(err, wal.ErrTruncateBelowCommitted) {
			t.Fatalf("expected ErrTruncateBelowCommitted from RebuildFromWAL(%d), got %v", persisted-1, err)
		}

		// Exercise BeginInstall (Shard.WipeForInstall) -> phased ResetFromSnapshot
		// (ReloadSnapshotFiles -> AppendShardReset -> CompleteSnapshotInstall) -> UnfenceStore!
		if err := h.sh.WipeForInstall(); err != nil {
			t.Fatalf("primary Shard.WipeForInstall: %v", err)
		}
		h.stageEmptyAuxSnapshot()
		h.observations = append(h.observations, qpObs{
			Action: "BeginInstall",
			State: map[string]any{
				"fenced":        h.sh.IsFenced(),
				"installMarker": h.cold.HasInstallMarker(),
				"needsCatchup":  h.sh.NeedsCatchup(),
				"installPhase":  "none",
			},
		})

		if err := h.sh.ResetFromSnapshot(ctx, queueConformTerm, 0, 0); err != nil {
			t.Fatalf("primary Shard.ResetFromSnapshot: %v", err)
		}
		h.closeReceiver()
		h.quorumCommit = 0
		h.installPhase = "none"
		h.observe("CompleteSnapshotInstall")

		h.sh.Unfence(0)
		h.observe("UnfenceStore")

		scenario3Obs = h.observations
		requireQueuePipelineConform(t, everystateBin, t.Name(), h.observations)
	})

	// Scenario 4: Enqueue -> Commit -> Persist -> stage uncommitted claim ->
	// FenceStore -> TruncateWAL + RebuildFromWAL (TruncateOverlay) ->
	// verify uncommitted claim dropped & item remains queued and claimable!
	t.Run("fence_truncate_uncommitted_overlay", func(t *testing.T) {
		h := newQPHarness(t, 3003)
		defer h.close()

		h.observe("") // Init

		// LSN 1: Enqueue -> Commit -> PersistCommit.
		if _, err := h.tbl().Enqueue(ctx, queue.EnqueueReq{
			Pointer: h.ptr,
			ItemID:  h.trackedID,
			GroupID: h.trackedGID,
			AtMS:    h.clk.NowMS(),
			Payload: []byte("truncate-payload"),
		}); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		h.observe("StageEnqueue")
		h.quorumCommit = 1
		h.sh.AdvanceCommit(1)
		if err := h.sh.FlushPendingReplicated(); err != nil {
			t.Fatalf("FlushPendingReplicated(1): %v", err)
		}
		h.observe("AdvanceCommit")
		if err := h.sh.PersistCommit(1); err != nil {
			t.Fatalf("PersistCommit(1): %v", err)
		}
		h.observe("PersistCommit")

		// LSN 2: Stage uncommitted Claim (do NOT advance commit!).
		claimResp, err := h.tbl().ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    h.ptr,
			MaxItems:   1,
			LeaseTTLMS: 5000,
			ClientID:   "exec-uncommitted",
		})
		if err != nil {
			t.Fatalf("ClaimBatch uncommitted: %v", err)
		}
		if len(claimResp.Items) != 0 {
			t.Fatalf("uncommitted claim should not return active lease items, got %d", len(claimResp.Items))
		}
		if st := h.tbl().Stats(); st.OverlayBytes == 0 || st.BacklogSize != 1 || st.InProgCount != 0 {
			t.Fatalf("expected uncommitted claim in overlay only, got %+v", st)
		}
		h.observe("StageClaim")

		// Fence store via Shard.Fence.
		_, _, _, _ = h.sh.Fence()
		h.observe("FenceStore")

		// Verify Shard rejects truncate/rebuild below persistedCommit=1!
		if err := h.sh.TruncateWAL(0); !errors.Is(err, wal.ErrTruncateBelowCommitted) {
			t.Fatalf("expected ErrTruncateBelowCommitted for TruncateWAL(0), got %v", err)
		}
		if err := h.sh.RebuildFromWAL(0); !errors.Is(err, wal.ErrTruncateBelowCommitted) {
			t.Fatalf("expected ErrTruncateBelowCommitted for RebuildFromWAL(0), got %v", err)
		}

		// TruncateWAL(1) + RebuildFromWAL(1) drops uncommitted claim in O(1).
		if err := h.sh.TruncateWAL(1); err != nil {
			t.Fatalf("Shard.TruncateWAL(1): %v", err)
		}
		if err := h.sh.RebuildFromWAL(1); err != nil {
			t.Fatalf("Shard.RebuildFromWAL(1): %v", err)
		}
		if st := h.tbl().Stats(); st.OverlayBytes != 0 || st.BacklogSize != 1 || st.InProgCount != 0 || st.HotItemCount != 1 {
			t.Fatalf("expected uncommitted claim dropped cleanly and item still queued, got %+v", st)
		}
		h.observe("TruncateOverlay")

		// Unfence and prove item is cleanly claimable after rollback!
		h.sh.Unfence(0)
		h.observe("UnfenceStore")

		if _, err := h.tbl().ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    h.ptr,
			MaxItems:   1,
			LeaseTTLMS: 5000,
			ClientID:   "exec-after-trunc",
		}); err != nil {
			t.Fatalf("ClaimBatch after truncate: %v", err)
		}
		h.observe("StageClaim")

		h.quorumCommit = 2
		h.sh.AdvanceCommit(2)
		if err := h.sh.FlushPendingReplicated(); err != nil {
			t.Fatalf("FlushPendingReplicated(2): %v", err)
		}
		if st := h.tbl().Stats(); st.BacklogSize != 0 || st.InProgCount != 1 {
			t.Fatalf("expected item claimed after truncate rollback, got %+v", st)
		}
		h.observe("AdvanceCommit")

		requireQueuePipelineConform(t, everystateBin, t.Name(), h.observations)
	})

	// Scenario 5: Persist item to cold -> simulate WAL external loss ->
	// OpenShard writes install marker FIRST then quarantines cold ->
	// double SimFS.Crash -> verify HasInstallMarker() && NeedsCatchup() survives ->
	// snapshot install (ResetFromSnapshot) & recover!
	t.Run("wal_loss_quarantine_double_crash_catchup", func(t *testing.T) {
		h := newQPHarness(t, 4004)
		defer h.close()

		h.observe("") // Init

		// Persist item to cold at LSN 1.
		if _, err := h.tbl().Enqueue(ctx, queue.EnqueueReq{
			Pointer: h.ptr,
			ItemID:  h.trackedID,
			GroupID: h.trackedGID,
			AtMS:    h.clk.NowMS(),
			Payload: []byte("quarantine-payload"),
		}); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		h.observe("StageEnqueue")
		h.quorumCommit = 1
		h.sh.AdvanceCommit(1)
		if err := h.sh.FlushPendingReplicated(); err != nil {
			t.Fatalf("FlushPendingReplicated(1): %v", err)
		}
		h.observe("AdvanceCommit")
		if err := h.sh.PersistCommit(1); err != nil {
			t.Fatalf("PersistCommit(1): %v", err)
		}
		h.observe("PersistCommit")

		h.tbl().spillPointerUpTo(h.ptr, 0, h.sh.PersistedCommittedLSN())
		if err := h.cold.FlushUpTo(ctx, queueConformVShard, 1); err != nil {
			t.Fatalf("FlushUpTo(1): %v", err)
		}
		if disk := scanColdFSForTrackedItem(h.coldFS, h.trackedHash); !disk.Found || disk.EnqLSN != 1 {
			t.Fatalf("expected cold block on coldFS before WAL loss, got %+v", disk)
		}
		h.observe("SpillToCold")

		// Simulate external WAL loss (coldDisk.maxLSN=1 > wal DurableLSN=0).
		// Snapshot coldDisk state BEFORE Close() (which closes PebbleColdIndex
		// and discards its unflushed memtable on SimFS/MemVFS).
		coldDiskBeforeLoss := h.readColdDisk(nil).specValue()
		_ = h.sh.Close()
		h.sh = nil
		_ = h.w.Close()
		h.walFS = sim.NewSimFS(sim.NewRand(4199))
		w, err := wal.Open(h.walFS, wal.WithClock(h.clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("open fresh wal after loss: %v", err)
		}
		h.w = w
		h.quorumCommit = 0

		// Reopen ColdQueueStore and ColdIndex from the surviving disks (matching
		// a real node restart now that Shard.Close closes Cold and ColdIndex).
		cold, err := coldqueue.Open(coldqueue.Options{
			FS:     h.coldFS,
			Clock:  h.clk,
			SyncIO: true,
		})
		if err != nil {
			t.Fatalf("reopen cold after wal loss: %v", err)
		}
		if err := cold.Recover(ctx); err != nil {
			t.Fatalf("recover cold after wal loss: %v", err)
		}
		h.cold = cold
		coldIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           "/coldidx",
			FS:            h.coldIdxFS,
			MemTableBytes: 1 << 20,
		})
		if err != nil {
			t.Fatalf("reopen coldIdx after wal loss: %v", err)
		}
		h.coldIdx = coldIdx

		if h.cold.MaxPersistedLSN() <= h.w.ShardDurableLSN(queueConformShardID) {
			t.Fatalf("expected cold maxLSN (%d) > wal durable (%d)", h.cold.MaxPersistedLSN(), h.w.ShardDurableLSN(queueConformShardID))
		}
		h.observations = append(h.observations, qpObs{
			Action: "WALExternalLoss",
			State: map[string]any{
				"wal":             make([]qpSpecRec, 0),
				"walCkpt":         1,
				"quorumCommit":    0,
				"commitLSN":       0,
				"persistedCommit": 0,
				"fenced":          true,
				"dramHot":         qpEmptyHot(),
				"inTransit":       false,
				"coldDisk":        coldDiskBeforeLoss,
				"installMarker":   false,
				"needsCatchup":    false,
				"quarPhase":       "pending",
			},
		})

		// OpenShard detects coldHighLSN > walSt.DurableLSN, writes the durable install
		// marker FIRST (QuarantineStep1), then wipes cold blocks & enters catchup (QuarantineStep2)!
		sh, err := OpenShard(ctx, ShardOptions{
			ShardID:                queueConformShardID,
			VShard:                 queueConformVShard,
			WAL:                    h.w,
			Cold:                   h.cold,
			ColdIndex:              h.coldIdx,
			Clock:                  h.clk,
			RecordType:             DefaultQueueRecordType,
			Term:                   queueConformTerm,
			StartFenced:            true,
			CommitTracking:         true,
			MaxKHot:                4,
			MinKHot:                1,
			MaxParkTTLMS:           5000,
			DisableShallowColdFIFO: true,
		})
		if err != nil {
			t.Fatalf("OpenShard quarantine: %v", err)
		}
		setTestStageOnly(sh, true)
		h.sh = sh
		if !h.sh.NeedsCatchup() || !h.sh.IsFenced() || !h.cold.HasInstallMarker() || !h.cold.NeedsCatchup() {
			t.Fatalf("expected quarantined shard with install marker + needsCatchup, got fenced=%v needsCatchup=%v marker=%v coldCatchup=%v",
				h.sh.IsFenced(), h.sh.NeedsCatchup(), h.cold.HasInstallMarker(), h.cold.NeedsCatchup())
		}
		if disk := scanColdFSForTrackedItem(h.coldFS, h.trackedHash); disk.Found {
			t.Fatalf("expected cold segments wiped during quarantine, still found %+v", disk)
		}
		h.observations = append(h.observations, qpObs{
			Action: "QuarantineStep2",
			State: map[string]any{
				"wal":             h.readWAL(),
				"walCkpt":         1,
				"quorumCommit":    0,
				"commitLSN":       0,
				"persistedCommit": 0,
				"fenced":          h.sh.IsFenced(),
				"dramHot":         qpEmptyHot(),
				"inTransit":       false,
				"coldDisk":        h.readColdDisk(nil).specValue(),
				"installMarker":   h.cold.HasInstallMarker(),
				"needsCatchup":    h.sh.NeedsCatchup(),
				"quarPhase":       "none",
			},
		})

		// First SimFS.Crash + OpenShard -> install marker & NeedsCatchup MUST survive!
		h.crashAndReopen(ctx, sim.PowerLossDropAll)
		if !h.sh.NeedsCatchup() || !h.sh.IsFenced() || !h.cold.HasInstallMarker() || !h.cold.NeedsCatchup() {
			t.Fatalf("install marker / needsCatchup lost after crash #1")
		}
		h.observations = append(h.observations, qpObs{
			Action: "CrashAndRecover",
			State: map[string]any{
				"wal":             h.readWAL(),
				"walCkpt":         1,
				"quorumCommit":    0,
				"commitLSN":       0,
				"persistedCommit": 0,
				"fenced":          h.sh.IsFenced(),
				"dramHot":         qpEmptyHot(),
				"inTransit":       false,
				"coldDisk":        h.readColdDisk(nil).specValue(),
				"installMarker":   h.cold.HasInstallMarker(),
				"needsCatchup":    h.sh.NeedsCatchup(),
				"quarPhase":       "none",
			},
		})

		// Second SimFS.Crash + OpenShard -> marker & NeedsCatchup MUST survive double crash!
		h.crashAndReopen(ctx, sim.PowerLossDropAll)
		if !h.sh.NeedsCatchup() || !h.sh.IsFenced() || !h.cold.HasInstallMarker() || !h.cold.NeedsCatchup() {
			t.Fatalf("install marker / needsCatchup lost after double crash #2")
		}
		h.observations = append(h.observations, qpObs{
			Action: "CrashAndRecover",
			State: map[string]any{
				"wal":             h.readWAL(),
				"walCkpt":         1,
				"quorumCommit":    0,
				"commitLSN":       0,
				"persistedCommit": 0,
				"fenced":          h.sh.IsFenced(),
				"dramHot":         qpEmptyHot(),
				"inTransit":       false,
				"coldDisk":        h.readColdDisk(nil).specValue(),
				"installMarker":   h.cold.HasInstallMarker(),
				"needsCatchup":    h.sh.NeedsCatchup(),
				"quarPhase":       "none",
			},
		})

		// Snapshot install (WipeForInstall -> phased ResetFromSnapshot) + Unfence -> catchup complete!
		if err := h.sh.WipeForInstall(); err != nil {
			t.Fatalf("Shard.WipeForInstall: %v", err)
		}
		h.stageEmptyAuxSnapshot()
		if err := h.sh.ResetFromSnapshot(ctx, queueConformTerm, 0, 0); err != nil {
			t.Fatalf("Shard.ResetFromSnapshot: %v", err)
		}
		if h.sh.NeedsCatchup() || !h.sh.IsFenced() || h.cold.HasInstallMarker() || h.cold.NeedsCatchup() {
			t.Fatalf("expected marker/needsCatchup cleared and shard still fenced after ResetFromSnapshot")
		}
		h.installPhase = "none"
		h.observe("CompleteSnapshotInstall")

		h.sh.Unfence(0)
		if h.sh.IsFenced() {
			t.Fatalf("expected fence cleared after Unfence")
		}
		h.observe("UnfenceStore")

		requireQueuePipelineConform(t, everystateBin, t.Name(), h.observations)
	})

	// Scenario 6: Phased snapshot catch-up restore with crashes between
	// ReloadSnapshotFiles -> AppendShardReset AND between AppendShardReset ->
	// CompleteSnapshotInstall, proving installMarker & NeedsCatchup survive
	// reopen at BOTH fault boundaries, followed by successful full restore!
	t.Run("phased_catchup_crash_after_reload_and_wal_reset_then_restore", func(t *testing.T) {
		h := newQPHarness(t, 5005)
		defer h.close()

		h.observe("") // Init

		// LSN 1: Enqueue -> Commit -> PersistCommit so the shard WAL is non-empty.
		if _, err := h.tbl().Enqueue(ctx, queue.EnqueueReq{
			Pointer: h.ptr,
			ItemID:  h.trackedID,
			GroupID: h.trackedGID,
			AtMS:    h.clk.NowMS(),
			Payload: []byte("phased-install-payload"),
		}); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		h.observe("StageEnqueue")
		h.quorumCommit = 1
		h.sh.AdvanceCommit(1)
		if err := h.sh.FlushPendingReplicated(); err != nil {
			t.Fatalf("FlushPendingReplicated(1): %v", err)
		}
		h.observe("AdvanceCommit")
		if err := h.sh.PersistCommit(1); err != nil {
			t.Fatalf("PersistCommit(1): %v", err)
		}
		h.observe("PersistCommit")

		// Fence and begin install (Shard.WipeForInstall writes durable install marker).
		_, _, _, _ = h.sh.Fence()
		h.observe("FenceStore")

		if err := h.sh.WipeForInstall(); err != nil {
			t.Fatalf("Shard.WipeForInstall: %v", err)
		}
		h.stageEmptyAuxSnapshot()
		h.observations = append(h.observations, qpObs{
			Action: "BeginInstall",
			State: map[string]any{
				"fenced":        h.sh.IsFenced(),
				"installMarker": h.cold.HasInstallMarker(),
				"needsCatchup":  h.sh.NeedsCatchup(),
				"installPhase":  "none",
			},
		})

		// Fault boundary A.1: Inject WAL write+sync failure so ResetFromSnapshot
		// completes ReloadSnapshotFiles but fails at AppendShardReset!
		walErr := errors.New("injected wal reset io failure")
		h.walFS.InjectWriteError(walErr, 8)
		h.walFS.InjectSyncError(walErr, 8)
		resetErr := h.sh.ResetFromSnapshot(ctx, queueConformTerm, 0, 0)
		h.walFS.InjectWriteError(nil, 0)
		h.walFS.InjectSyncError(nil, 0)
		if resetErr == nil {
			t.Fatalf("expected ResetFromSnapshot to fail on injected WAL reset error")
		}
		if !h.cold.HasInstallMarker() || !h.sh.NeedsCatchup() || !h.cold.NeedsCatchup() {
			t.Fatalf("install marker and NeedsCatchup must remain latched after WAL reset failure: marker=%v sh=%v cold=%v",
				h.cold.HasInstallMarker(), h.sh.NeedsCatchup(), h.cold.NeedsCatchup())
		}
		if gotDur := h.w.ShardDurableLSN(queueConformShardID); gotDur != 1 {
			t.Fatalf("expected WAL durable LSN still 1 before AppendShardReset, got %d", gotDur)
		}
		h.observations = append(h.observations, qpObs{
			Action: "ReloadSnapshotFiles",
			State: map[string]any{
				"wal":           h.readWAL(),
				"fenced":        h.sh.IsFenced(),
				"dramHot":       qpEmptyHot(),
				"inTransit":     false,
				"coldDisk":      h.readColdDisk(h.readWAL()).specValue(),
				"installMarker": h.cold.HasInstallMarker(),
				"needsCatchup":  h.sh.NeedsCatchup(),
				"installPhase":  "files_loaded",
			},
		})

		// Crash right after ReloadSnapshotFiles (before AppendShardReset):
		// reopen MUST keep NeedsCatchup=true and HasInstallMarker=true!
		h.crashAndReopen(ctx, sim.PowerLossDropAll)
		h.quorumCommit = 0
		if !h.sh.NeedsCatchup() || !h.sh.IsFenced() || !h.cold.HasInstallMarker() || !h.cold.NeedsCatchup() {
			t.Fatalf("expected NeedsCatchup & installMarker to survive crash after ReloadSnapshotFiles (sh=%v fenced=%v marker=%v cold=%v)",
				h.sh.NeedsCatchup(), h.sh.IsFenced(), h.cold.HasInstallMarker(), h.cold.NeedsCatchup())
		}
		h.observe("CrashAndRecover")

		// Fault boundary A.2: Restart install, inject coldFS SyncDir error so
		// ReloadSnapshotFiles + AppendShardReset succeed durably on WAL, while
		// CompleteSnapshotInstall fails BEFORE durably removing installMarker!
		if err := h.sh.WipeForInstall(); err != nil {
			t.Fatalf("Shard.WipeForInstall (retry 1): %v", err)
		}
		h.stageEmptyAuxSnapshot()
		syncErr := errors.New("injected coldFS syncdir failure during CompleteSnapshotInstall")
		h.coldFS.InjectSyncError(syncErr, 1)
		resetErr2 := h.sh.ResetFromSnapshot(ctx, queueConformTerm, 0, 0)
		h.coldFS.InjectSyncError(nil, 0)
		if resetErr2 == nil {
			t.Fatalf("expected ResetFromSnapshot to fail on injected CompleteSnapshotInstall SyncDir error")
		}
		if !h.sh.NeedsCatchup() || !h.cold.NeedsCatchup() {
			t.Fatalf("expected NeedsCatchup=true after CompleteSnapshotInstall SyncDir failure (sh=%v cold=%v)",
				h.sh.NeedsCatchup(), h.cold.NeedsCatchup())
		}
		if _, durableMarker := h.coldFS.DurableSnapshot()[coldqueue.InstallMarkerFile]; !durableMarker {
			t.Fatalf("expected durable install marker still on coldFS after failed SyncDir")
		}
		if gotDur := h.w.ShardDurableLSN(queueConformShardID); gotDur != 0 {
			t.Fatalf("expected WAL durably reset to 0 by AppendShardReset, got %d", gotDur)
		}
		h.observations = append(h.observations, qpObs{
			Action: "AppendShardReset",
			State: map[string]any{
				"wal":             h.readWAL(),
				"walCkpt":         1,
				"quorumCommit":    0,
				"commitLSN":       0,
				"persistedCommit": 0,
				"fenced":          h.sh.IsFenced(),
				"dramHot":         qpEmptyHot(),
				"inTransit":       false,
				"coldDisk":        qpEmptyCold().specValue(),
				"snap":            qpEmptySnap(),
				"installMarker":   true,
				"needsCatchup":    h.sh.NeedsCatchup(),
				"installPhase":    "wal_reset",
			},
		})

		// Crash right after AppendShardReset (before durable CompleteSnapshotInstall):
		// PowerLossDropAll drops the unsynced marker unlink, so reopen MUST STILL
		// keep NeedsCatchup=true and HasInstallMarker=true!
		h.crashAndReopen(ctx, sim.PowerLossDropAll)
		h.quorumCommit = 0
		if !h.sh.NeedsCatchup() || !h.sh.IsFenced() || !h.cold.HasInstallMarker() || !h.cold.NeedsCatchup() {
			t.Fatalf("expected NeedsCatchup & installMarker to survive crash after AppendShardReset (sh=%v fenced=%v marker=%v cold=%v)",
				h.sh.NeedsCatchup(), h.sh.IsFenced(), h.cold.HasInstallMarker(), h.cold.NeedsCatchup())
		}
		h.observe("CrashAndRecover")

		// Now perform a clean full phased restore (ReloadSnapshotFiles ->
		// AppendShardReset -> CompleteSnapshotInstall) + UnfenceStore!
		if err := h.sh.WipeForInstall(); err != nil {
			t.Fatalf("Shard.WipeForInstall (final): %v", err)
		}
		h.stageEmptyAuxSnapshot()
		if err := h.sh.ResetFromSnapshot(ctx, queueConformTerm, 0, 0); err != nil {
			t.Fatalf("Shard.ResetFromSnapshot (final): %v", err)
		}
		if h.sh.NeedsCatchup() || !h.sh.IsFenced() || h.cold.HasInstallMarker() || h.cold.NeedsCatchup() {
			t.Fatalf("expected clean state after final ResetFromSnapshot (sh=%v fenced=%v marker=%v cold=%v)",
				h.sh.NeedsCatchup(), h.sh.IsFenced(), h.cold.HasInstallMarker(), h.cold.NeedsCatchup())
		}
		h.installPhase = "none"
		h.observe("CompleteSnapshotInstall")

		h.sh.Unfence(0)
		h.observe("UnfenceStore")

		scenario6Obs = h.observations
		requireQueuePipelineConform(t, everystateBin, t.Name(), h.observations)
	})

	// Scenario 7: Enqueue -> Commit -> Persist -> SpillToCold -> WriteCheckpoint(1) ->
	// volatile cold refill (PopColdDetach -> PopColdPublish WITHOUT new checkpoint,
	// transitioning the 0x11 block to PendingRecycle while still pinned by ckptLSN=1) ->
	// PinSnapshotWithHandle(1) -> install into REAL receiver Shard -> prove exported
	// snapshot manifest includes the PendingRecycle block (snap.hasSeg=true) and
	// follower recovers and claims the queued item!
	t.Run("snapshot_export_includes_checkpoint_pinned_pending_recycle_block", func(t *testing.T) {
		h := newQPHarness(t, 6006)
		defer h.close()

		h.observe("") // Init

		// LSN 1: Enqueue -> Commit -> Persist -> SpillToCold -> WriteCheckpoint(1).
		if _, err := h.tbl().Enqueue(ctx, queue.EnqueueReq{
			Pointer: h.ptr,
			ItemID:  h.trackedID,
			GroupID: h.trackedGID,
			AtMS:    h.clk.NowMS(),
			Payload: []byte("pending-recycle-snap-payload"),
		}); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		h.observe("StageEnqueue")
		h.quorumCommit = 1
		h.sh.AdvanceCommit(1)
		if err := h.sh.FlushPendingReplicated(); err != nil {
			t.Fatalf("FlushPendingReplicated(1): %v", err)
		}
		h.observe("AdvanceCommit")
		if err := h.sh.PersistCommit(1); err != nil {
			t.Fatalf("PersistCommit(1): %v", err)
		}
		h.observe("PersistCommit")

		h.tbl().spillPointerUpTo(h.ptr, 0, h.sh.PersistedCommittedLSN())
		if err := h.cold.FlushUpTo(ctx, queueConformVShard, 1); err != nil {
			t.Fatalf("FlushUpTo(1): %v", err)
		}
		if disk := scanColdFSForTrackedItem(h.coldFS, h.trackedHash); !disk.Found || disk.EnqLSN != 1 {
			t.Fatalf("expected physical cold segment on coldFS, got %+v", disk)
		}
		h.observe("SpillToCold")

		h.flushAndCheckpointObserved(ctx, 1)

		// Volatile cold refill WITHOUT writing a new 0x13 checkpoint!
		// Detaches the cold item and moves its 0x11 block to PendingRecycle
		// (segHasItem=true, segPendingRetire=true), STILL pinned by ckptLSN=1.
		var hooked atomic.Bool
		var hookErr error
		sim.SetPointHook(func(point string) {
			if point != "queue.pop.after_detach" || !hooked.CompareAndSwap(false, true) {
				return
			}
			h.popDetached = true
			defer func() { h.popDetached = false }()
			if disk := scanColdFSForTrackedItem(h.coldFS, h.trackedHash); !disk.Found {
				hookErr = errors.New("physical cold segment vanished during volatile refill detach")
				return
			}
			h.observe("PopColdDetach")
		})
		refillErr := h.tbl().refillPointerFromCold(ctx, h.ptr, 4, 1)
		sim.SetPointHook(nil)
		if refillErr != nil {
			t.Fatalf("refillPointerFromCold: %v", refillErr)
		}
		if hookErr != nil {
			t.Fatalf("hook error: %v", hookErr)
		}
		if !hooked.Load() {
			t.Fatalf("expected queue.pop.after_detach hook to fire")
		}
		if st := h.tbl().Stats(); st.HotItemCount != 1 || st.ColdItemCount != 0 || st.BacklogSize != 1 {
			t.Fatalf("expected item refilled into hot DRAM, got %+v", st)
		}
		if disk := scanColdFSForTrackedItem(h.coldFS, h.trackedHash); !disk.Found {
			t.Fatalf("expected checkpoint-pinned PendingRecycle block still on coldFS after volatile refill")
		}
		h.observe("PopColdPublish")

		// Export snapshot at ckptLSN=1: PinSnapshotWithHandle MUST include the
		// checkpoint-pinned PendingRecycle 0x11 data block alongside the 0x13 checkpoint!
		pinID, actualSnapLSN, files, unpin, err := h.sh.PinSnapshotWithHandle(1)
		if err != nil {
			t.Fatalf("PinSnapshotWithHandle(1): %v", err)
		}
		if actualSnapLSN != 1 {
			unpin()
			t.Fatalf("expected actualSnapLSN=1, got %d", actualSnapLSN)
		}
		hasDataBlock := false
		hasCkptBlock := false
		hasAuxFile := false
		for _, sf := range files {
			if sf.Family == SnapshotFamilyAux {
				hasAuxFile = true
				continue
			}
			switch sf.BlockType {
			case coldqueue.BlockTypeFIFOSharedSlab, coldqueue.BlockTypeFIFODedicated, coldqueue.BlockTypeWheelBucket:
				hasDataBlock = true
			case coldqueue.BlockTypeCheckpointMeta:
				hasCkptBlock = true
			}
		}
		if !hasDataBlock || !hasCkptBlock || !hasAuxFile {
			unpin()
			t.Fatalf("expected snapshot manifest to include PendingRecycle data block, checkpoint block, and aux index files, got %+v", files)
		}

		// Install into a REAL receiver Shard and verify follower recovers the item!
		recvWALFS := sim.NewSimFS(sim.NewRand(6098))
		recvColdFS := sim.NewSimFS(sim.NewRand(6099))
		recvColdFS.SetRequireAlignedIO(coldqueue.PageSize)
		recvColdIdxFS := vfs.NewMem()
		recvWAL, err := wal.Open(recvWALFS, wal.WithClock(h.clk), wal.WithPerShardLSN(true))
		if err != nil {
			unpin()
			t.Fatalf("open receiver wal: %v", err)
		}
		recvCold, err := coldqueue.Open(coldqueue.Options{
			FS:     recvColdFS,
			Clock:  h.clk,
			SyncIO: true,
		})
		if err != nil {
			unpin()
			_ = recvWAL.Close()
			t.Fatalf("open receiver cold: %v", err)
		}
		recvColdIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           "/recv-coldidx",
			FS:            recvColdIdxFS,
			MemTableBytes: 1 << 20,
		})
		if err != nil {
			unpin()
			_ = recvCold.Close()
			_ = recvWAL.Close()
			t.Fatalf("open receiver cold index: %v", err)
		}
		recvSh, err := OpenShard(ctx, ShardOptions{
			ShardID:        queueConformShardID,
			VShard:         queueConformVShard,
			WAL:            recvWAL,
			Cold:           recvCold,
			ColdIndex:      recvColdIdx,
			Clock:          h.clk,
			RecordType:     DefaultQueueRecordType,
			Term:           queueConformTerm,
			CommitTracking: true,
		})
		if err != nil {
			unpin()
			_ = recvColdIdx.Close()
			_ = recvCold.Close()
			_ = recvWAL.Close()
			t.Fatalf("open receiver shard: %v", err)
		}
		setTestStageOnly(recvSh, true)
		h.receiverWAL = recvWAL
		h.receiverCold = recvCold
		h.receiverColdFS = recvColdFS
		h.receiverColdIdxFS = recvColdIdxFS
		h.receiverColdIdx = recvColdIdx
		h.receiverSh = recvSh

		if err := recvSh.WipeForInstall(); err != nil {
			unpin()
			t.Fatalf("receiver WipeForInstall: %v", err)
		}
		chunkBuf := make([]byte, 64<<10)
		for _, sf := range files {
			var off int64
			for off < sf.Size {
				n, rerr := h.sh.ReadSnapshotChunkForPin(pinID, sf.Family, sf.Name, off, chunkBuf)
				if rerr != nil && !errors.Is(rerr, io.EOF) {
					unpin()
					t.Fatalf("ReadSnapshotChunkForPin(%d, %s, %d): %v", sf.Family, sf.Name, off, rerr)
				}
				if n > 0 {
					if werr := recvSh.WriteSnapshotChunk(sf.Family, sf.Name, off, chunkBuf[:n]); werr != nil {
						unpin()
						t.Fatalf("WriteSnapshotChunk(%d, %s, %d): %v", sf.Family, sf.Name, off, werr)
					}
					off += int64(n)
				}
				if errors.Is(rerr, io.EOF) {
					break
				}
			}
			if ferr := recvSh.FinalizeSnapshotFile(sf.Family, sf.Name, sf.Checksum); ferr != nil {
				unpin()
				t.Fatalf("FinalizeSnapshotFile(%d, %s): %v", sf.Family, sf.Name, ferr)
			}
		}
		if err := recvSh.ResetFromSnapshot(ctx, queueConformTerm, actualSnapLSN, 0x1234); err != nil {
			unpin()
			t.Fatalf("receiver ResetFromSnapshot: %v", err)
		}
		unpin()

		if disk := scanColdFSForTrackedItem(recvColdFS, h.trackedHash); !disk.Found || disk.EnqLSN != 1 {
			t.Fatalf("expected checkpoint-pinned PendingRecycle data block installed on receiver coldFS, got %+v", disk)
		}
		if rst := recvSh.Table().Stats(); rst.BacklogSize != 1 || rst.ColdItemCount != 1 || rst.CheckpointLSN != 1 {
			t.Fatalf("unexpected receiver restored stats: %+v", rst)
		}

		// Observe ExportSnapshot directly from receiverSh + receiverColdFS!
		h.observe("ExportSnapshot")

		scenario7Obs = h.observations
		requireQueuePipelineConform(t, everystateBin, t.Name(), h.observations)

		// Post-conformance live receiver verification: unfence & claim the recovered item!
		recvSh.Unfence(0)
		setTestStageOnly(recvSh, false)
		clm, err := recvSh.Table().ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    h.ptr,
			MaxItems:   1,
			LeaseTTLMS: 5000,
			ClientID:   "follower-claim",
		})
		if err != nil || len(clm.Items) != 1 || string(clm.Items[0].Payload) != "pending-recycle-snap-payload" {
			t.Fatalf("follower failed to claim item from PendingRecycle snapshot block: items=%+v err=%v", clm.Items, err)
		}
	})

	// Scenario 8: Enqueue(1) -> Commit(1) -> Persist(1) -> SpillToCold ->
	// BeginCheckpointCut(1) (paused at "coldqueue.checkpoint.before_commit_footer"
	// with Table.cmu released) -> concurrent StageCancel(2) + AdvanceCommit(2)
	// (UNPERSISTED: persistedCommit stays 1!) -> FinishWriteCheckpoint(1) ->
	// prove 0x13 checkpoint at LSN 1 preserves cut (ckptStatus="queued",
	// ckptPopped=false, segHasItem=true, maxLSN=1 <= persistedCommit=1) ->
	// SimFS.Crash + OpenShard -> TruncateWAL(1)/TruncateOverlay -> prove
	// queued item survives crash cleanly!
	t.Run("checkpoint_cut_concurrent_cancel_preserves_cut", func(t *testing.T) {
		h := newQPHarness(t, 7007)
		defer h.close()

		h.observe("") // Init

		// LSN 1: Enqueue -> Commit(1) -> PersistCommit(1) -> SpillToCold.
		if _, err := h.tbl().Enqueue(ctx, queue.EnqueueReq{
			Pointer: h.ptr,
			ItemID:  h.trackedID,
			GroupID: h.trackedGID,
			AtMS:    h.clk.NowMS(),
			Payload: []byte("ckpt-cut-concurrent-cancel-payload"),
		}); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		h.observe("StageEnqueue")
		h.quorumCommit = 1
		h.sh.AdvanceCommit(1)
		if err := h.sh.FlushPendingReplicated(); err != nil {
			t.Fatalf("FlushPendingReplicated(1): %v", err)
		}
		h.observe("AdvanceCommit")
		if err := h.sh.PersistCommit(1); err != nil {
			t.Fatalf("PersistCommit(1): %v", err)
		}
		h.observe("PersistCommit")

		h.tbl().spillPointerUpTo(h.ptr, 0, h.sh.PersistedCommittedLSN())
		if err := h.cold.FlushUpTo(ctx, queueConformVShard, 1); err != nil {
			t.Fatalf("FlushUpTo(1): %v", err)
		}
		if disk := scanColdFSForTrackedItem(h.coldFS, h.trackedHash); !disk.Found || disk.EnqLSN != 1 {
			t.Fatalf("expected physical cold segment on coldFS, got %+v", disk)
		}
		h.observe("SpillToCold")

		// BeginCheckpointCut(1) -> interleave concurrent UNPERSISTED StageCancel(2) +
		// AdvanceCommit(2) on a separate goroutine while checkpoint I/O is paused
		// right before Page-1023 commit footer -> FinishWriteCheckpoint(1)!
		var hooked atomic.Bool
		var hookErr error
		sim.SetPointHook(func(point string) {
			if point != "coldqueue.checkpoint.before_commit_footer" || !hooked.CompareAndSwap(false, true) {
				return
			}
			if _, ok := h.cold.LatestCheckpoint(queueConformVShard); ok {
				hookErr = errors.New("checkpoint already visible before Page-1023 commit footer")
				return
			}
			h.ckptCutActive = true
			h.ckptCutLSN = 1
			h.observe("BeginCheckpointCut")

			// Run concurrent CancelItem(2) + AdvanceCommit(2) on a separate goroutine
			// (exercising true concurrency off Table.cmu while FlushAndCheckpoint
			// locks reclaimMu + coldGateMu).
			done := make(chan error, 1)
			go func() {
				if cerr := h.tbl().CancelItem(ctx, queue.CancelItemReq{
					Pointer:    h.ptr,
					ItemIDHash: h.trackedHash,
					GroupID:    h.trackedGID,
				}); cerr != nil {
					done <- fmt.Errorf("concurrent CancelItem: %w", cerr)
					return
				}
				h.observe("StageCancel")

				h.quorumCommit = 2
				h.sh.AdvanceCommit(2)
				if err := h.sh.FlushPendingReplicated(); err != nil {
					done <- fmt.Errorf("FlushPendingReplicated(2): %w", err)
					return
				}
				if tombLSN, canceled := h.tbl().tombstones.IsItemCanceled(h.trackedHash); !canceled || tombLSN != 2 {
					done <- fmt.Errorf("expected item tombstoned at LSN 2 after concurrent cancel commit, got canceled=%v lsn=%d", canceled, tombLSN)
					return
				}
				if _, gErr := h.tbl().GetItem(ctx, h.trackedHash); !errors.Is(gErr, queue.ErrNotFound) {
					done <- fmt.Errorf("expected ErrNotFound for canceled cold item, got %v", gErr)
					return
				}
				if st := h.tbl().Stats(); st.ColdItemCount != 1 || st.BacklogSize != 1 {
					done <- fmt.Errorf("expected ColdItemCount=1 BacklogSize=1 (upper bound until cold pop/maintain), got %+v", st)
					return
				}
				if p := h.sh.PersistedCommittedLSN(); p != 1 {
					done <- fmt.Errorf("expected persistedCommit=1 (cancel still unpersisted), got %d", p)
					return
				}
				h.observe("AdvanceCommit")
				done <- nil
			}()
			hookErr = <-done
		})
		ckpt1, err := h.sh.FlushAndCheckpoint(ctx)
		sim.SetPointHook(nil)
		if err != nil || ckpt1 != 1 {
			t.Fatalf("FlushAndCheckpoint(1): ckpt=%d err=%v", ckpt1, err)
		}
		if hookErr != nil {
			t.Fatalf("hook error: %v", hookErr)
		}
		if !hooked.Load() {
			t.Fatalf("expected coldqueue.checkpoint.before_commit_footer point hook to fire")
		}
		h.ckptCutActive = false
		h.ckptCutLSN = 0

		// Verify the durable 0x13 checkpoint at LSN 1 preserved the cut cleanly:
		// physical 0x11 block MUST still exist on coldFS, ckptStatus="queued",
		// ckptPopped=false, and maxLSN=1 <= persistedCommit=1!
		if disk := scanColdFSForTrackedItem(h.coldFS, h.trackedHash); !disk.Found || disk.EnqLSN != 1 {
			t.Fatalf("post-cut concurrent cancel prematurely recycled cold block: %+v", disk)
		}
		cd := h.readColdDisk(h.readWAL())
		if cd.CkptLSN != 1 || cd.CkptStatus != "queued" || cd.CkptPopped || !cd.SegHasItem || cd.MaxLSN != 1 {
			t.Fatalf("in-flight checkpoint cut corrupted by concurrent cancel: %+v", cd)
		}
		h.observe("FinishWriteCheckpoint")

		// SimFS.Crash + OpenShard reopen at persistedCommit=1 (with unpersisted LSN 2
		// Cancel still in WAL tail): recovery MUST restore the LSN 1 queued item in cold
		// and leave LSN 2 Cancel uncommitted in overlay!
		h.crashAndReopen(ctx, sim.PowerLossDropAll)
		if st := h.tbl().Stats(); st.CheckpointLSN != 1 || st.BacklogSize != 1 || st.ColdItemCount != 1 || st.OverlayBytes == 0 {
			t.Fatalf("unexpected post-crash state after concurrent cancel during checkpoint cut: %+v", st)
		}
		h.observe("CrashAndRecover")

		// Truncate uncommitted LSN 2 Cancel from WAL + overlay -> item remains queued!
		h.quorumCommit = 1
		if err := h.sh.TruncateWAL(1); err != nil {
			t.Fatalf("Shard.TruncateWAL(1): %v", err)
		}
		if err := h.sh.RebuildFromWAL(1); err != nil {
			t.Fatalf("Shard.RebuildFromWAL(1): %v", err)
		}
		if st := h.tbl().Stats(); st.OverlayBytes != 0 || st.BacklogSize != 1 || st.ColdItemCount != 1 {
			t.Fatalf("expected queued cold item preserved after truncating unpersisted cancel, got %+v", st)
		}
		h.observe("TruncateOverlay")

		scenario8Obs = h.observations
		requireQueuePipelineConform(t, everystateBin, t.Name(), h.observations)

		// Post-conformance live verification: unfence & claim the recovered item!
		h.sh.Unfence(0)
		setTestStageOnly(h.sh, false)
		clm, err := h.tbl().ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    h.ptr,
			MaxItems:   1,
			LeaseTTLMS: 5000,
			ClientID:   "post-ckpt-cut-claim",
		})
		if err != nil || len(clm.Items) != 1 || string(clm.Items[0].Payload) != "ckpt-cut-concurrent-cancel-payload" {
			t.Fatalf("failed to claim item after concurrent-cancel checkpoint crash recovery: items=%+v err=%v", clm.Items, err)
		}
	})

	// Negative Controls: mutate valid traces in 11 distinct ways and assert
	// everystate conform REJECTS every mutated trace (exit 12 or 20)!
	t.Run("negative_controls", func(t *testing.T) {
		if len(scenario1Obs) < 10 || len(scenario2Obs) < 8 || len(scenario3Obs) < 8 || len(scenario6Obs) < 7 || len(scenario7Obs) < 8 || len(scenario8Obs) < 9 {
			t.Fatalf("prerequisite scenario traces incomplete: s1=%d s2=%d s3=%d s6=%d s7=%d s8=%d",
				len(scenario1Obs), len(scenario2Obs), len(scenario3Obs), len(scenario6Obs), len(scenario7Obs), len(scenario8Obs))
		}

		cloneQPObs := func(src []qpObs) []qpObs {
			raw, err := json.Marshal(src)
			if err != nil {
				t.Fatalf("marshal clone: %v", err)
			}
			var out []qpObs
			if err := json.Unmarshal(raw, &out); err != nil {
				t.Fatalf("unmarshal clone: %v", err)
			}
			return out
		}

		findActionIdx := func(obs []qpObs, action string, occurrence int) int {
			seen := 0
			for i, o := range obs {
				if o.Action == action {
					seen++
					if seen == occurrence {
						return i
					}
				}
			}
			t.Fatalf("action %q (occurrence %d) not found in trace", action, occurrence)
			return -1
		}

		assertRejected := func(t *testing.T, name string, mutated []qpObs) {
			t.Helper()
			tracePath := writeQueueTrace(t, name, mutated)
			out, err := runQueueConform(t, everystateBin, "QueuePipeline.tla", "QueuePipeline_Conformance.cfg", tracePath, queuePipelineConformHiddenSteps)
			if err == nil {
				t.Fatalf("expected everystate conform to REJECT mutated trace %s, but it succeeded:\n%s", name, out)
			}
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) {
				t.Fatalf("expected *exec.ExitError for %s, got %v", name, err)
			}
			code := exitErr.ExitCode()
			if code != 12 && code != 20 {
				t.Fatalf("expected exit 12 or 20 for %s, got %d:\n%s", name, code, out)
			}
			t.Logf("negative control %s rejected as expected (exit %d): %s", name, code, strings.TrimSpace(out))
		}

		t.Run("claim_uncommitted_item", func(t *testing.T) {
			// Init -> StageEnqueue(1) (commitLSN=0) -> illegal StageClaim(2) before commit!
			mut := cloneQPObs(scenario1Obs[:2])
			badOverlay := qpEmptyOverlay()
			badOverlay[0] = qpSpecRec{Op: "Enqueue", Gen: 0}
			badOverlay[1] = qpSpecRec{Op: "Claim", Gen: 1}
			mut = append(mut, qpObs{
				Action: "StageClaim",
				State: map[string]any{
					"wal": []qpSpecRec{
						{Op: "Enqueue", Gen: 0},
						{Op: "Claim", Gen: 1},
					},
					"walCkpt":         1,
					"quorumCommit":    0,
					"commitLSN":       0,
					"persistedCommit": 0,
					"fenced":          false,
					"overlay":         badOverlay,
				},
			})
			assertRejected(t, "qp_mut_claim_uncommitted", mut)
		})

		t.Run("cold_spill_above_persisted_commit", func(t *testing.T) {
			// Init -> StageEnqueue(1) -> AdvanceCommit(1) (persistedCommit=0) -> illegal SpillToCold!
			mut := cloneQPObs(scenario1Obs[:3])
			badCold := qpEmptyCold()
			badCold.SegHasItem = true
			badCold.SegEnqLSN = 1
			badCold.SegLastMutLSN = 1
			badCold.IdxState = "unflushed"
			badCold.MaxLSN = 1
			mut = append(mut, qpObs{
				Action: "SpillToCold",
				State: map[string]any{
					"persistedCommit": 0,
					"coldDisk":        badCold.specValue(),
				},
			})
			assertRejected(t, "qp_mut_cold_spill_above_persisted_commit", mut)
		})

		t.Run("spill_unpersisted_requeue", func(t *testing.T) {
			// From scenario 2 right after Requeue AdvanceCommit(3): enqLSN=1 <= persistedCommit=1,
			// but lastMutLSN=3 > persistedCommit=1 -> illegal SpillToCold!
			requeueCommitIdx := findActionIdx(scenario2Obs, "AdvanceCommit", 3)
			mut := cloneQPObs(scenario2Obs[:requeueCommitIdx+1])
			badCold := qpEmptyCold()
			badCold.SegHasItem = true
			badCold.SegEnqLSN = 1
			badCold.SegLastMutLSN = 3
			badCold.IdxState = "unflushed"
			badCold.MaxLSN = 3
			mut = append(mut, qpObs{
				Action: "SpillToCold",
				State: map[string]any{
					"persistedCommit": 1,
					"coldDisk":        badCold.specValue(),
				},
			})
			assertRejected(t, "qp_mut_spill_unpersisted_requeue", mut)
		})

		t.Run("retire_cold_before_replacement", func(t *testing.T) {
			// From scenario 1 at PopColdDetach (where 0x13 checkpoint at LSN 1 still says queued):
			// wipe coldDisk.segHasItem BEFORE any replacement 0x13 checkpoint commits!
			detachIdx := findActionIdx(scenario1Obs, "PopColdDetach", 1)
			mut := cloneQPObs(scenario1Obs[:detachIdx+1])
			coldMap := mut[detachIdx].State["coldDisk"].(map[string]any)
			coldMap["segHasItem"] = false
			coldMap["segEnqLSN"] = 0
			coldMap["segLastMutLSN"] = 0
			coldMap["segPendingRetire"] = false
			assertRejected(t, "qp_mut_retire_cold_before_replacement", mut)
		})

		t.Run("double_decrement_on_cold_cancel", func(t *testing.T) {
			// Mutate PopColdPublish in scenario 1 to have backlogCount = -1!
			pubIdx := findActionIdx(scenario1Obs, "PopColdPublish", 1)
			mut := cloneQPObs(scenario1Obs[:pubIdx+1])
			hotMap := mut[pubIdx].State["dramHot"].(map[string]any)
			hotMap["backlogCount"] = -1
			assertRejected(t, "qp_mut_double_decrement_cold_cancel", mut)
		})

		t.Run("snapshot_above_persisted_commit", func(t *testing.T) {
			// From scenario 3 right after Ack AdvanceCommit(3) while persistedCommit=0:
			// illegally export snapshot at LSN 3 above persistedCommit=0!
			ackCommitIdx := findActionIdx(scenario3Obs, "AdvanceCommit", 3)
			mut := cloneQPObs(scenario3Obs[:ackCommitIdx+1])
			mut = append(mut, qpObs{
				Action: "ExportSnapshot",
				State: map[string]any{
					"persistedCommit": 0,
					"snap": map[string]any{
						"valid":  true,
						"lsn":    3,
						"hasSeg": false,
						"hasAux": false,
						"item":   mut[ackCommitIdx].State["dramHot"],
					},
				},
			})
			assertRejected(t, "qp_mut_snapshot_above_persisted_commit", mut)
		})

		t.Run("wal_reclaim_past_unflushed_checkpoint", func(t *testing.T) {
			// At PersistCommit(1) in scenario 1 (ckptLSN=0), mutate walCkpt to 2 (> ckptLSN+1).
			persistIdx := findActionIdx(scenario1Obs, "PersistCommit", 1)
			mut := cloneQPObs(scenario1Obs[:persistIdx+1])
			mut[persistIdx].Action = ""
			mut[persistIdx].State["walCkpt"] = 2
			assertRejected(t, "qp_mut_wal_reclaim_past_checkpoint", mut)
		})

		t.Run("remove_marker_before_wal_reset", func(t *testing.T) {
			// From scenario 6: tamper ReloadSnapshotFiles to clear installMarker=false
			// BEFORE AppendShardReset, and tamper the subsequent CrashAndRecover to
			// reopen with needsCatchup=false while WAL was never reset!
			reloadIdx := findActionIdx(scenario6Obs, "ReloadSnapshotFiles", 1)
			crashIdx := findActionIdx(scenario6Obs, "CrashAndRecover", 1)
			mut := cloneQPObs(scenario6Obs[:crashIdx+1])
			mut[reloadIdx].State["installMarker"] = false
			mut[crashIdx].State["installMarker"] = false
			mut[crashIdx].State["needsCatchup"] = false
			assertRejected(t, "qp_mut_remove_marker_before_wal_reset", mut)
		})

		t.Run("clear_needs_catchup_before_append_shard_reset", func(t *testing.T) {
			// From scenario 6 right after ReloadSnapshotFiles (installPhase="files_loaded",
			// WAL still has length 1): illegally jump to CompleteSnapshotInstall clearing
			// needsCatchup=false and installMarker=false BEFORE AppendShardReset!
			reloadIdx := findActionIdx(scenario6Obs, "ReloadSnapshotFiles", 1)
			mut := cloneQPObs(scenario6Obs[:reloadIdx+1])
			mut = append(mut, qpObs{
				Action: "CompleteSnapshotInstall",
				State: map[string]any{
					"wal":           mut[reloadIdx].State["wal"],
					"installMarker": false,
					"needsCatchup":  false,
					"installPhase":  "none",
				},
			})
			assertRejected(t, "qp_mut_clear_needs_catchup_before_wal_reset", mut)
		})

		t.Run("snapshot_drops_pending_recycle_block", func(t *testing.T) {
			// From scenario 7 at ExportSnapshot (ckptLSN=1, segPendingRetire=true):
			// tamper the snapshot manifest to drop the checkpoint-pinned PendingRecycle
			// block (hasSeg=false, item=EmptyHot) while advertising lsn=1!
			snapIdx := findActionIdx(scenario7Obs, "ExportSnapshot", 1)
			mut := cloneQPObs(scenario7Obs[:snapIdx+1])
			snapMap := mut[snapIdx].State["snap"].(map[string]any)
			snapMap["hasSeg"] = false
			snapMap["item"] = qpEmptyHot()
			assertRejected(t, "qp_mut_snapshot_drops_pending_recycle_block", mut)
		})

		t.Run("concurrent_cold_drop_corrupts_checkpoint", func(t *testing.T) {
			// From scenario 8 at FinishWriteCheckpoint(1) after an unpersisted
			// concurrent Cancel(2) during BeginCheckpointCut(1): tamper coldDisk
			// so the post-cut cold drop bakes ckptPopped=true, recycles the block
			// still required by cutLSN=1 (segHasItem=false), and leaks maxLSN=2
			// above persistedCommit=1! Must be rejected by everystate conform (exit 20).
			finishIdx := findActionIdx(scenario8Obs, "FinishWriteCheckpoint", 1)
			mut := cloneQPObs(scenario8Obs[:finishIdx+1])
			coldMap := mut[finishIdx].State["coldDisk"].(map[string]any)
			coldMap["segHasItem"] = false
			coldMap["segEnqLSN"] = 0
			coldMap["segLastMutLSN"] = 0
			coldMap["segPendingRetire"] = false
			coldMap["ckptPopped"] = true
			coldMap["maxLSN"] = 2

			tracePath := writeQueueTrace(t, "qp_mut_concurrent_cold_drop_corrupts_checkpoint", mut)
			out, err := runQueueConform(t, everystateBin, "QueuePipeline.tla", "QueuePipeline_Conformance.cfg", tracePath, queuePipelineConformHiddenSteps)
			if err == nil {
				t.Fatalf("expected everystate conform to REJECT mutated trace (exit 20), but it succeeded:\n%s", out)
			}
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 20 {
				t.Fatalf("expected exit 20 for qp_mut_concurrent_cold_drop_corrupts_checkpoint, got err=%v:\n%s", err, out)
			}
			t.Logf("negative control qp_mut_concurrent_cold_drop_corrupts_checkpoint rejected as expected (exit %d): %s", exitErr.ExitCode(), strings.TrimSpace(out))
		})
	})
}

// ============================================================================
// TestQueuePipelineConformFollower: primary + follower conform
// ============================================================================

type qpFollowerNode struct {
	walFS     *sim.SimFS
	coldFS    *sim.SimFS
	coldIdxFS vfs.FS
	w         *wal.WAL
	cold      *coldqueue.ODirectFIFOWheelStore
	coldIdx   *PebbleColdIndex
	sh        *Shard
	quarPhase string
}

func (n *qpFollowerNode) close() {
	if n == nil {
		return
	}
	if n.sh != nil {
		_ = n.sh.Close()
		n.sh = nil
	}
	if n.coldIdx != nil {
		_ = n.coldIdx.Close()
		n.coldIdx = nil
	}
	if n.cold != nil {
		_ = n.cold.Close()
		n.cold = nil
	}
	if n.w != nil {
		_ = n.w.Close()
		n.w = nil
	}
}

type qpFollowerHarness struct {
	t           *testing.T
	clk         *sim.SimClock
	primary     *qpFollowerNode
	fol         *qpFollowerNode
	ptr         queue.PointerKey
	otherPtr    queue.PointerKey
	trackedID   []byte
	trackedHash queue.ItemKey
	trackedGID  [16]byte

	quorumCommit  int
	failoverCount int
	committedLog  []qpSpecRec
	ckptCutActive bool
	ckptCutLSN    int
	lastSnap      qpSpecSnap
	observations  []qpObs
}

func newQPFollowerNode(
	t *testing.T,
	ctx context.Context,
	clk *sim.SimClock,
	seed uint64,
	idxDir string,
	startFenced bool,
	deferApply bool,
	arenaMaxBytes int64,
) *qpFollowerNode {
	t.Helper()
	walFS := sim.NewSimFS(sim.NewRand(seed))
	coldFS := sim.NewSimFS(sim.NewRand(seed + 1000))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	coldIdxFS := vfs.NewMem()

	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	cold, err := coldqueue.Open(coldqueue.Options{
		FS:     coldFS,
		Clock:  clk,
		SyncIO: true,
	})
	if err != nil {
		_ = w.Close()
		t.Fatalf("coldqueue.Open: %v", err)
	}
	coldIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           idxDir,
		FS:            coldIdxFS,
		MemTableBytes: 1 << 20,
	})
	if err != nil {
		_ = cold.Close()
		_ = w.Close()
		t.Fatalf("OpenPebbleColdIndex: %v", err)
	}
	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:                queueConformShardID,
		VShard:                 queueConformVShard,
		WAL:                    w,
		Cold:                   cold,
		ColdIndex:              coldIdx,
		Clock:                  clk,
		RecordType:             DefaultQueueRecordType,
		Term:                   queueConformTerm,
		StartFenced:            startFenced,
		CommitTracking:         true,
		DeferApply:             deferApply,
		ArenaMaxBytes:          arenaMaxBytes,
		MaxKHot:                4,
		MinKHot:                1,
		MaxParkTTLMS:           5000,
		DisableShallowColdFIFO: true,
		PoisonOnFree:           true,
	})
	if err != nil {
		_ = coldIdx.Close()
		_ = cold.Close()
		_ = w.Close()
		t.Fatalf("OpenShard: %v", err)
	}
	setTestStageOnly(sh, true)
	return &qpFollowerNode{
		walFS:     walFS,
		coldFS:    coldFS,
		coldIdxFS: coldIdxFS,
		w:         w,
		cold:      cold,
		coldIdx:   coldIdx,
		sh:        sh,
		quarPhase: "none",
	}
}

func newQPFollowerHarness(t *testing.T, seed uint64, folArenaMaxBytes int64) *qpFollowerHarness {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	primary := newQPFollowerNode(t, ctx, clk, seed, "/primary-coldidx", false, false, 0)
	// Enable DeferApply: true on the follower shard so TestQueuePipelineConformFollower
	// exercises the real production off-ack overlay admission (CanAdmitReplicatedBatch)
	// and background applier path!
	fol := newQPFollowerNode(t, ctx, clk, seed+5000, "/follower-coldidx", true, true, folArenaMaxBytes)
	fol.sh.UnfenceFollower(queueConformTerm)

	ptr := makePtr(1, 1, 1001)
	otherPtr := makePtr(1, 1, 2002)
	trackedID := []byte("tracked-follower-item-1")
	trackedGID := makeGroupIDWithTS(clk.NowMS(), 1)
	return &qpFollowerHarness{
		t:            t,
		clk:          clk,
		primary:      primary,
		fol:          fol,
		ptr:          ptr,
		otherPtr:     otherPtr,
		trackedID:    trackedID,
		trackedHash:  queue.HashItemID(trackedID),
		trackedGID:   trackedGID,
		committedLog: make([]qpSpecRec, 0),
		lastSnap:     qpEmptySnap(),
	}
}

func (h *qpFollowerHarness) close() {
	h.primary.close()
	h.fol.close()
}

func (h *qpFollowerHarness) readNodeWAL(n *qpFollowerNode) []qpSpecRec {
	h.t.Helper()
	if n == nil || n.w == nil {
		return make([]qpSpecRec, 0)
	}
	st, ok := n.w.ShardState(queueConformShardID)
	if !ok || st.DurableLSN == 0 {
		return make([]qpSpecRec, 0)
	}
	recs := make([]qpSpecRec, 0, st.DurableLSN)
	fromLSN := uint64(1)
	if anc, hasAnc := n.w.ShardResetAnchor(queueConformShardID); hasAnc && anc.LSN > 0 {
		// Records 1..anc.LSN are logically covered by the installed snapshot
		// (matching QueuePipeline.tla's SubSeq(wal, 1, snap.lsn) abstraction).
		for i := 0; i < int(anc.LSN) && i < len(h.committedLog); i++ {
			recs = append(recs, h.committedLog[i])
		}
		fromLSN = anc.LSN + 1
	}
	if fromLSN > st.DurableLSN {
		return recs
	}
	claimGen := 0
	for _, r := range recs {
		if r.Op == "Claim" {
			claimGen = r.Gen
		}
	}
	err := n.w.ReplayShardRange(queueConformShardID, fromLSN, st.DurableLSN, func(rec wal.Record) error {
		switch rec.Type {
		case wal.RecShardReset, wal.RecShardTruncate:
			return nil
		case DefaultQueueRecordType:
			muts, decErr := DecodeMutations(nil, rec.Payload)
			if decErr != nil {
				return decErr
			}
			specRec := qpSpecRec{Op: "Other", Gen: 0}
			for i := range muts {
				name, mapped, touches := qpSpecOpForMutation(&muts[i], h.trackedHash, h.trackedGID, h.ptr)
				if !touches {
					continue
				}
				if !mapped {
					return fmt.Errorf("WAL record %d has unmapped op %d on tracked item", rec.LSN, muts[i].Op)
				}
				switch name {
				case "Claim":
					claimGen++
					specRec = qpSpecRec{Op: name, Gen: claimGen}
				case "Ack", "Unclaim", "Requeue":
					specRec = qpSpecRec{Op: name, Gen: claimGen}
				default:
					specRec = qpSpecRec{Op: name, Gen: 0}
				}
			}
			recs = append(recs, specRec)
		default:
			recs = append(recs, qpSpecRec{Op: "Other", Gen: 0})
		}
		return nil
	})
	if err != nil {
		h.t.Fatalf("ReplayShardRange: %v", err)
	}
	return recs
}

func (h *qpFollowerHarness) projectNodeHot(n *qpFollowerNode, walRecs []qpSpecRec, appliedLSN int) qpSpecHot {
	h.t.Helper()
	if n == nil || n.sh == nil || n.sh.Table() == nil {
		return qpEmptyHot()
	}
	tbl := n.sh.Table()
	walEnqLSN, walLastMutLSN, walLeaseGen, walAcked := evalWALPrefixMeta(walRecs, appliedLSN)

	ipEntry, inProg := tbl.inProg.Get(h.trackedHash)
	tbl.trackerMu.Lock()
	ref, _, tracked := tbl.tracker.GetByItem(h.trackedHash)
	tombLSN, itemCanceled := tbl.tombstones.IsItemCanceled(h.trackedHash)
	tbl.trackerMu.Unlock()

	coldHasUnpopped := n.cold != nil &&
		(n.cold.ColdWatermarkMS(queueConformVShard, h.ptr.PointerHash(), coldqueue.LaneNormal) != coldqueue.EmptyWatermarkMS ||
			n.cold.ColdWatermarkMS(queueConformVShard, h.ptr.PointerHash(), coldqueue.LanePriority) != coldqueue.EmptyWatermarkMS)

	var coldEnt ColdIndexEntry
	var inCold bool
	if !tracked && !inProg && !itemCanceled {
		if ent, _, ok := tbl.lookupLiveColdItem(h.trackedHash); ok {
			coldEnt = ent
			inCold = true
		}
	}

	hot := qpSpecHot{
		Status:       "none",
		EnqLSN:       walEnqLSN,
		LastMutLSN:   walLastMutLSN,
		LeaseGen:     walLeaseGen,
		TombstoneLSN: int(tombLSN),
	}
	switch {
	case itemCanceled:
		hot.Status = "canceled"
		hot.LastMutLSN = int(tombLSN)
		hot.InCold = coldHasUnpopped
		if coldHasUnpopped {
			hot.BacklogCount = 1
		}
	case inProg:
		hot.Status = "inprog"
		hot.EnqLSN = int(ipEntry.EnqueueLSN)
		hot.LastMutLSN = int(max(ipEntry.EnqueueLSN, ipEntry.LastMutLSN))
	case inCold:
		hot.Status = "queued"
		hot.EnqLSN = int(coldEnt.EnqueueLSN)
		hot.LastMutLSN = int(max(coldEnt.EnqueueLSN, coldEnt.MutLSN))
		hot.InCold = true
		hot.BacklogCount = 1
	case tracked && (ref.StateFlags&jobFlagInHot != 0 || ref.StateFlags&jobFlagInL0 != 0):
		hot.Status = "queued"
		hot.EnqLSN = int(ref.EnqueueLSN)
		hot.LastMutLSN = int(ref.mutLSN())
		hot.BacklogCount = 1
	case walAcked:
		hot.Status = "done"
	default:
		hot.Status = "none"
	}
	return hot
}

func (h *qpFollowerHarness) readNodeCold(n *qpFollowerNode, walRecs []qpSpecRec) qpSpecCold {
	h.t.Helper()
	if n == nil || n.cold == nil {
		return qpEmptyCold()
	}
	sub := &qpHarness{
		t:           h.t,
		coldFS:      n.coldFS,
		cold:        n.cold,
		coldIdx:     n.coldIdx,
		sh:          n.sh,
		ptr:         h.ptr,
		trackedHash: h.trackedHash,
	}
	return sub.readColdDisk(walRecs)
}

func (h *qpFollowerHarness) projectFolState() map[string]any {
	h.t.Helper()
	n := h.fol
	walRecs := h.readNodeWAL(n)
	commitLSN := 0
	persistedCommit := 0
	appliedLSN := 0
	fenced := true
	needsCatchup := false
	arenaFull := false
	applyDiverged := false
	if n.w != nil {
		persistedCommit = int(n.w.PersistedCommittedLSN(queueConformShardID))
	}
	if n.sh != nil {
		commitLSN = int(n.sh.CommittedLSN())
		appliedLSN = int(n.sh.AppliedLSN())
		fenced = n.sh.IsFenced()
		needsCatchup = n.sh.NeedsCatchup()
		if tbl := n.sh.Table(); tbl != nil {
			if err := tbl.LastApplyError(); err != nil {
				if errors.Is(err, queue.ErrArenaFull) {
					arenaFull = true
				} else {
					applyDiverged = true
				}
			}
		}
		if n.sh.UnhealthyError() != nil {
			applyDiverged = true
		}
	}
	installMarker := n.cold != nil && n.cold.HasInstallMarker()
	if !needsCatchup && n.cold != nil && n.cold.NeedsCatchup() {
		needsCatchup = true
	}
	quarPhase := n.quarPhase
	if quarPhase == "" {
		quarPhase = "none"
	}
	return map[string]any{
		"wal":             walRecs,
		"commitLSN":       commitLSN,
		"persistedCommit": persistedCommit,
		"appliedLSN":      appliedLSN,
		"dramHot":         h.projectNodeHot(n, walRecs, appliedLSN),
		"cold":            h.readNodeCold(n, walRecs).specValue(),
		"arenaFull":       arenaFull,
		"applyDiverged":   applyDiverged,
		"fenced":          fenced,
		"needsCatchup":    needsCatchup,
		"installMarker":   installMarker,
		"quarPhase":       quarPhase,
		"...":             0,
	}
}

func (h *qpFollowerHarness) observe(action string) {
	h.t.Helper()
	p := h.primary
	walRecs := h.readNodeWAL(p)
	walCkpt := 1
	persistedCommit := 0
	if p.w != nil {
		if c := p.w.Checkpoint(queueConformShardID); c > 1 {
			walCkpt = int(c)
		}
		persistedCommit = int(p.w.PersistedCommittedLSN(queueConformShardID))
	}
	commitLSN := 0
	appliedLSN := 0
	overlayBytes := int64(0)
	fenced := true
	needsCatchup := false
	if p.sh != nil {
		commitLSN = int(p.sh.CommittedLSN())
		appliedLSN = int(p.sh.AppliedLSN())
		fenced = p.sh.IsFenced()
		needsCatchup = p.sh.NeedsCatchup()
		if tbl := p.sh.Table(); tbl != nil {
			overlayBytes = tbl.Stats().OverlayBytes
		}
	}
	overlay := qpEmptyOverlay()
	if overlayBytes > 0 {
		for i := appliedLSN + 1; i <= len(walRecs) && i <= queuePipelineConformMaxLSN; i++ {
			overlay[i-1] = walRecs[i-1]
		}
	}
	installMarker := p.cold != nil && p.cold.HasInstallMarker()
	if !needsCatchup && p.cold != nil && p.cold.NeedsCatchup() {
		needsCatchup = true
	}

	committedCopy := make([]qpSpecRec, len(h.committedLog))
	copy(committedCopy, h.committedLog)

	h.observations = append(h.observations, qpObs{
		Action: action,
		State: map[string]any{
			"wal":               walRecs,
			"walCkpt":           walCkpt,
			"quorumCommit":      h.quorumCommit,
			"commitLSN":         commitLSN,
			"persistedCommit":   persistedCommit,
			"primaryAppliedLSN": appliedLSN,
			"fenced":            fenced,
			"truncTarget":       -1,
			"overlay":           overlay,
			"dramHot":           h.projectNodeHot(p, walRecs, appliedLSN),
			"inTransit":         false,
			"coldDisk":          h.readNodeCold(p, walRecs).specValue(),
			"ckptCutActive":     h.ckptCutActive,
			"ckptCutLSN":        h.ckptCutLSN,
			"snap":              h.lastSnap,
			"installMarker":     installMarker,
			"needsCatchup":      needsCatchup,
			"installPhase":      "none",
			"fol":               h.projectFolState(),
			"failoverCount":     h.failoverCount,
			"committedLog":      committedCopy,
		},
	})
}

func (h *qpFollowerHarness) replicateNext(leaderCommit uint64) {
	h.t.Helper()
	nextLSN := h.fol.sh.DurableLSN() + 1
	var rec wal.Record
	found := false
	err := h.primary.w.ReplayShardRange(queueConformShardID, nextLSN, nextLSN, func(r wal.Record) error {
		if r.LSN == nextLSN {
			rec = r
			found = true
		}
		return nil
	})
	if err != nil || !found {
		h.t.Fatalf("read primary WAL record %d: found=%v err=%v", nextLSN, found, err)
	}
	if err := h.fol.sh.ApplyReplicatedWithCommit([]wal.Record{rec}, leaderCommit); err != nil {
		h.t.Fatalf("fol.ApplyReplicatedWithCommit(lsn=%d, commit=%d): %v", nextLSN, leaderCommit, err)
	}
}

func (h *qpFollowerHarness) advancePrimaryCommit(nextQ uint64) {
	h.t.Helper()
	walRecs := h.readNodeWAL(h.primary)
	for int(nextQ) > len(h.committedLog) {
		h.committedLog = append(h.committedLog, walRecs[len(h.committedLog)])
	}
	h.quorumCommit = int(nextQ)
	h.primary.sh.AdvanceCommit(nextQ)
	if err := h.primary.sh.FlushPendingReplicated(); err != nil {
		h.t.Fatalf("primary.FlushPendingReplicated(%d): %v", nextQ, err)
	}
}

func requireQueuePipelineFollowerConform(t *testing.T, everystateBin, name string, obs []qpObs) {
	t.Helper()
	tracePath := writeQueueTrace(t, name, obs)
	out, err := runQueueConform(t, everystateBin, "QueuePipeline.tla", "QueuePipeline_Follower_Conformance.cfg", tracePath, queuePipelineConformHiddenSteps)
	if err != nil {
		traceBytes, _ := os.ReadFile(tracePath)
		t.Fatalf("everystate conform follower (%s) failed (%v):\n%s\ntrace (%s):\n%s",
			name, err, out, tracePath, string(traceBytes))
	}
	t.Logf("%s (%d observations): %s", name, len(obs), strings.TrimSpace(out))
}

func TestQueuePipelineConformFollower(t *testing.T) {
	everystateBin := lookupQueueEverystateBinary(t)
	ctx := context.Background()

	var failoverObs []qpObs
	var installObs []qpObs

	// Scenario F1: Real primary + real follower with small ArenaMaxBytes:
	//   - LSN 1: Enqueue tracked item -> replicate -> commit(1) -> follower commit(1)
	//   - LSN 2: Enqueue filler item at head of same pointer -> replicate -> commit(2) -> follower commit(2)
	//   - LSN 3: Enqueue 2nd filler item -> replicate -> commit(3) -> follower hits ErrArenaFull!
	//     ACK still succeeds (err == nil, UnhealthyError == nil, applyDiverged == false).
	//   - Fence primary + fence follower -> FlushPendingReplicatedContext on follower
	//     persists follower commit(3), spills tracked item (LSN 1) for arena headroom,
	//     and drains AppliedLSN == 3 == CommittedLSN!
	//   - PromoteFollower (Unfence new primary, swap leadership) -> new primary starts with
	//     AppliedLSN >= CommittedLSN and serves StageCancel(4) -> replicate to demoted old
	//     primary -> commit(4)!
	t.Run("follower_arena_full_spill_and_failover", func(t *testing.T) {
		// ArenaMaxBytes = 8192 fits two ~2 KiB items (LSN 1 + LSN 2, each in a
		// 4 KiB arena slab) and triggers ErrArenaFull on the 3rd ~2 KiB item (LSN 3).
		h := newQPFollowerHarness(t, 8101, 8192)
		defer h.close()

		h.observe("") // Init

		now := h.clk.NowMS()
		bigPayload := make([]byte, 2048)
		for i := range bigPayload {
			bigPayload[i] = byte(i%251 + 1)
		}

		// LSN 1: Tracked item enqueued at now+100 (so it sits at the spill tail when
		// a head item at `now` is added on the same pointer).
		if _, err := h.primary.sh.Table().Enqueue(ctx, queue.EnqueueReq{
			Pointer: h.ptr,
			ItemID:  h.trackedID,
			GroupID: h.trackedGID,
			AtMS:    now + 100,
			Payload: bigPayload,
		}); err != nil {
			t.Fatalf("Enqueue tracked: %v", err)
		}
		h.observe("StageEnqueue")
		h.replicateNext(0)
		h.observe("FollowerReplicate")
		h.advancePrimaryCommit(1)
		h.observe("AdvanceCommit")
		if err := h.fol.sh.ApplyReplicatedWithCommit(nil, 1); err != nil {
			t.Fatalf("fol heartbeat(1): %v", err)
		}
		if err := h.fol.sh.FlushPendingReplicated(); err != nil {
			t.Fatalf("fol flush(1): %v", err)
		}
		h.observe("FollowerAdvanceCommit")

		// LSN 2: Non-tracked filler item at head of h.ptr (AtMS = now < now+100).
		otherGID := makeGroupIDWithTS(now, 99)
		if _, err := h.primary.sh.Table().Enqueue(ctx, queue.EnqueueReq{
			Pointer: h.ptr,
			ItemID:  []byte("other-head-item"),
			GroupID: otherGID,
			AtMS:    now,
			Payload: bigPayload,
		}); err != nil {
			t.Fatalf("Enqueue other head: %v", err)
		}
		h.observe("StageOther")
		h.replicateNext(1)
		h.observe("FollowerReplicate")
		h.advancePrimaryCommit(2)
		h.observe("AdvanceCommit")
		if err := h.fol.sh.ApplyReplicatedWithCommit(nil, 2); err != nil {
			t.Fatalf("fol heartbeat(2): %v", err)
		}
		if err := h.fol.sh.FlushPendingReplicated(); err != nil {
			t.Fatalf("fol flush(2): %v", err)
		}
		h.observe("FollowerAdvanceCommit")

		// LSN 3: 2nd filler item on otherPtr -> triggers ErrArenaFull on follower!
		if _, err := h.primary.sh.Table().Enqueue(ctx, queue.EnqueueReq{
			Pointer: h.otherPtr,
			ItemID:  []byte("other-pressure-item"),
			GroupID: otherGID,
			AtMS:    now + 50,
			Payload: bigPayload,
		}); err != nil {
			t.Fatalf("Enqueue other pressure: %v", err)
		}
		h.observe("StageOther")
		h.replicateNext(2)
		h.observe("FollowerReplicate")
		h.advancePrimaryCommit(3)
		h.observe("AdvanceCommit")

		// keep the background applier paused across the ErrArenaFull heartbeat
		// and FlushPendingReplicatedContext so we deterministically observe
		// arenaFull=true before promotion drain (Scenario F3 below exercises
		// unpaused asynchronous runApplier recovery).
		h.fol.sh.Runtime().PauseAndDrainApply()

		// Heartbeat raises follower commitLSN to 3 -> hits ErrArenaFull, MUST return nil!
		if err := h.fol.sh.ApplyReplicatedWithCommit(nil, 3); err != nil {
			h.fol.sh.Runtime().ResumeApply()
			t.Fatalf("fol heartbeat(3) must succeed on ErrArenaFull, got %v", err)
		}
		_ = h.fol.sh.Table().Apply(3)
		if err := h.fol.sh.UnhealthyError(); err != nil {
			h.fol.sh.Runtime().ResumeApply()
			t.Fatalf("fol UnhealthyError() must be nil under ErrArenaFull, got %v", err)
		}
		if !errors.Is(h.fol.sh.Table().LastApplyError(), queue.ErrArenaFull) {
			h.fol.sh.Runtime().ResumeApply()
			t.Fatalf("expected follower LastApplyError=ErrArenaFull, got %v (applied=%d committed=%d)",
				h.fol.sh.Table().LastApplyError(), h.fol.sh.AppliedLSN(), h.fol.sh.CommittedLSN())
		}
		if h.fol.sh.AppliedLSN() != 2 || h.fol.sh.CommittedLSN() != 3 {
			h.fol.sh.Runtime().ResumeApply()
			t.Fatalf("expected follower applied=2 committed=3, got applied=%d committed=%d",
				h.fol.sh.AppliedLSN(), h.fol.sh.CommittedLSN())
		}
		h.observe("FollowerAdvanceCommit")

		// Failover sequence: fence old primary, fence follower, drain FlushPendingReplicatedContext!
		if _, _, _, err := h.primary.sh.Fence(); err != nil {
			h.fol.sh.Runtime().ResumeApply()
			t.Fatalf("primary.Fence: %v", err)
		}
		h.observe("FenceStore")

		if _, _, _, err := h.fol.sh.Fence(); err != nil {
			h.fol.sh.Runtime().ResumeApply()
			t.Fatalf("fol.Fence: %v", err)
		}
		h.observe("FollowerFence")

		h.fol.sh.Runtime().ResumeApply()
		if err := h.fol.sh.FlushPendingReplicatedContext(ctx); err != nil {
			t.Fatalf("fol.FlushPendingReplicatedContext: %v", err)
		}
		if err := h.fol.cold.FlushUpTo(ctx, queueConformVShard, h.fol.sh.PersistedCommittedLSN()); err != nil {
			t.Fatalf("fol.cold.FlushUpTo: %v", err)
		}
		if h.fol.sh.AppliedLSN() != 3 || h.fol.sh.Table().LastApplyError() != nil {
			t.Fatalf("expected follower fully drained after FlushPendingReplicatedContext: applied=%d err=%v",
				h.fol.sh.AppliedLSN(), h.fol.sh.Table().LastApplyError())
		}
		if disk := scanColdFSForTrackedItem(h.fol.coldFS, h.trackedHash); !disk.Found || disk.EnqLSN != 1 {
			t.Fatalf("expected tracked item spilled to follower coldFS during arena headroom recovery, got %+v", disk)
		}
		h.observe("FollowerFlushPending")

		// Promote follower to primary (term 2) and demote old primary (still fenced)!
		h.fol.sh.Unfence(queueConformTerm + 1)
		h.primary, h.fol = h.fol, h.primary
		h.failoverCount++
		h.lastSnap = qpEmptySnap()
		h.observe("PromoteFollower")

		// New primary serves a cancel on the surviving committed item; demoted old primary
		// unfences as follower and replicates LSN 4!
		if err := h.primary.sh.Table().CancelItem(ctx, queue.CancelItemReq{
			Pointer:    h.ptr,
			ItemIDHash: h.trackedHash,
			GroupID:    h.trackedGID,
		}); err != nil {
			t.Fatalf("new primary CancelItem: %v", err)
		}
		h.observe("StageCancel")

		h.fol.sh.UnfenceFollower(queueConformTerm + 1)
		h.observe("FollowerUnfence")

		h.replicateNext(3)
		h.observe("FollowerReplicate")

		h.advancePrimaryCommit(4)
		h.observe("AdvanceCommit")

		if err := h.fol.sh.ApplyReplicatedWithCommit(nil, 4); err != nil {
			t.Fatalf("demoted follower heartbeat(4): %v", err)
		}
		if err := h.fol.sh.FlushPendingReplicated(); err != nil {
			t.Fatalf("demoted follower flush(4): %v", err)
		}
		h.observe("FollowerAdvanceCommit")

		failoverObs = h.observations
		requireQueuePipelineFollowerConform(t, everystateBin, t.Name(), h.observations)
	})

	// Scenario F2: Independent follower spill (different cold layout from primary) ->
	// follower WAL external loss -> startup quarantine (installMarker FIRST, then wipe) ->
	// crash survival -> primary checkpoint + 2-family snapshot export -> follower installs
	// primary's 2-family snapshot (replacing different cold layout)!
	t.Run("follower_different_cold_layout_quarantine_and_install", func(t *testing.T) {
		h := newQPFollowerHarness(t, 8201, 0)
		defer h.close()

		h.observe("") // Init

		// LSN 1: Enqueue -> replicate -> commit(1) -> follower commit(1).
		if _, err := h.primary.sh.Table().Enqueue(ctx, queue.EnqueueReq{
			Pointer: h.ptr,
			ItemID:  h.trackedID,
			GroupID: h.trackedGID,
			AtMS:    h.clk.NowMS(),
			Payload: []byte("follower-layout-payload"),
		}); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		h.observe("StageEnqueue")
		h.replicateNext(0)
		h.observe("FollowerReplicate")
		h.advancePrimaryCommit(1)
		h.observe("AdvanceCommit")
		if err := h.fol.sh.ApplyReplicatedWithCommit(nil, 1); err != nil {
			t.Fatalf("fol heartbeat(1): %v", err)
		}
		if err := h.fol.sh.FlushPendingReplicated(); err != nil {
			t.Fatalf("fol flush(1): %v", err)
		}
		h.observe("FollowerAdvanceCommit")

		// Follower independently persists & spills LSN 1 to cold while primary stays hot!
		if err := h.fol.sh.PersistCommit(1); err != nil {
			t.Fatalf("fol.PersistCommit(1): %v", err)
		}
		h.observe("FollowerPersistCommit")

		h.fol.sh.Table().spillPointerUpTo(h.ptr, 0, h.fol.sh.PersistedCommittedLSN())
		if err := h.fol.cold.FlushUpTo(ctx, queueConformVShard, 1); err != nil {
			t.Fatalf("fol.cold.FlushUpTo(1): %v", err)
		}
		if disk := scanColdFSForTrackedItem(h.fol.coldFS, h.trackedHash); !disk.Found || disk.EnqLSN != 1 {
			t.Fatalf("expected tracked item spilled on follower coldFS, got %+v", disk)
		}
		if disk := scanColdFSForTrackedItem(h.primary.coldFS, h.trackedHash); disk.Found {
			t.Fatalf("expected primary to still have item hot (different cold layout)")
		}
		h.observe("FollowerSpillToCold")

		// Follower suffers WAL external loss (local cold maxLSN=1 > WAL durable=0).
		folColdBeforeLoss := h.readNodeCold(h.fol, nil).specValue()
		_ = h.fol.sh.Close()
		h.fol.sh = nil
		_ = h.fol.w.Close()
		h.fol.walFS = sim.NewSimFS(sim.NewRand(8299))
		fw, err := wal.Open(h.fol.walFS, wal.WithClock(h.clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("open fresh follower wal: %v", err)
		}
		h.fol.w = fw
		fcold, err := coldqueue.Open(coldqueue.Options{FS: h.fol.coldFS, Clock: h.clk, SyncIO: true})
		if err != nil {
			t.Fatalf("reopen follower cold: %v", err)
		}
		if err := fcold.Recover(ctx); err != nil {
			t.Fatalf("recover follower cold: %v", err)
		}
		h.fol.cold = fcold
		fidx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           "/follower-coldidx",
			FS:            h.fol.coldIdxFS,
			MemTableBytes: 1 << 20,
		})
		if err != nil {
			t.Fatalf("reopen follower coldIdx: %v", err)
		}
		h.fol.coldIdx = fidx
		h.fol.quarPhase = "pending"
		h.observations = append(h.observations, qpObs{
			Action: "FollowerWALExternalLoss",
			State: map[string]any{
				"fol": map[string]any{
					"wal":             make([]qpSpecRec, 0),
					"commitLSN":       0,
					"persistedCommit": 0,
					"appliedLSN":      0,
					"dramHot":         qpEmptyHot(),
					"cold":            folColdBeforeLoss,
					"arenaFull":       false,
					"applyDiverged":   false,
					"fenced":          true,
					"needsCatchup":    false,
					"installMarker":   false,
					"quarPhase":       "pending",
					"...":             0,
				},
			},
		})

		// OpenShard on follower writes installMarker FIRST then quarantines cold + coldIdx!
		fsh, err := OpenShard(ctx, ShardOptions{
			ShardID:                queueConformShardID,
			VShard:                 queueConformVShard,
			WAL:                    h.fol.w,
			Cold:                   h.fol.cold,
			ColdIndex:              h.fol.coldIdx,
			Clock:                  h.clk,
			RecordType:             DefaultQueueRecordType,
			Term:                   queueConformTerm,
			StartFenced:            true,
			CommitTracking:         true,
			DeferApply:             true,
			MaxKHot:                4,
			MinKHot:                1,
			MaxParkTTLMS:           5000,
			DisableShallowColdFIFO: true,
		})
		if err != nil {
			t.Fatalf("OpenShard follower quarantine: %v", err)
		}
		setTestStageOnly(fsh, true)
		h.fol.sh = fsh
		h.fol.quarPhase = "none"
		if !h.fol.sh.NeedsCatchup() || !h.fol.cold.HasInstallMarker() {
			t.Fatalf("expected quarantined follower with needsCatchup & installMarker")
		}
		h.observe("FollowerQuarantineStep2")

		// Primary persists, spills, checkpoints(1), and pins 2-family snapshot!
		if err := h.primary.sh.PersistCommit(1); err != nil {
			t.Fatalf("primary.PersistCommit(1): %v", err)
		}
		h.observe("PersistCommit")

		h.primary.sh.Table().spillPointerUpTo(h.ptr, 0, h.primary.sh.PersistedCommittedLSN())
		if err := h.primary.cold.FlushUpTo(ctx, queueConformVShard, 1); err != nil {
			t.Fatalf("primary.cold.FlushUpTo(1): %v", err)
		}
		h.observe("SpillToCold")

		var hooked atomic.Bool
		sim.SetPointHook(func(point string) {
			if point != "coldqueue.checkpoint.before_commit_footer" || !hooked.CompareAndSwap(false, true) {
				return
			}
			h.ckptCutActive = true
			h.ckptCutLSN = 1
			h.observe("BeginCheckpointCut")
		})
		ckptLSN, err := h.primary.sh.FlushAndCheckpoint(ctx)
		sim.SetPointHook(nil)
		if err != nil || ckptLSN != 1 {
			t.Fatalf("primary.FlushAndCheckpoint: lsn=%d err=%v", ckptLSN, err)
		}
		h.ckptCutActive = false
		h.ckptCutLSN = 0
		h.observe("FinishWriteCheckpoint")

		pinID, actualSnapLSN, files, unpin, err := h.primary.sh.PinSnapshotWithHandle(1)
		if err != nil || actualSnapLSN != 1 {
			t.Fatalf("primary.PinSnapshotWithHandle(1): lsn=%d err=%v", actualSnapLSN, err)
		}
		defer unpin()

		// Install primary's 2-family snapshot into the quarantined follower!
		if err := h.fol.sh.WipeForInstall(); err != nil {
			t.Fatalf("fol.WipeForInstall: %v", err)
		}
		chunkBuf := make([]byte, 64<<10)
		for _, sf := range files {
			var off int64
			for off < sf.Size {
				n, rerr := h.primary.sh.ReadSnapshotChunkForPin(pinID, sf.Family, sf.Name, off, chunkBuf)
				if rerr != nil && !errors.Is(rerr, io.EOF) {
					t.Fatalf("ReadSnapshotChunkForPin(%s): %v", sf.Name, rerr)
				}
				if n > 0 {
					if werr := h.fol.sh.WriteSnapshotChunk(sf.Family, sf.Name, off, chunkBuf[:n]); werr != nil {
						t.Fatalf("WriteSnapshotChunk(%s): %v", sf.Name, werr)
					}
					off += int64(n)
				}
				if errors.Is(rerr, io.EOF) {
					break
				}
			}
			if ferr := h.fol.sh.FinalizeSnapshotFile(sf.Family, sf.Name, sf.Checksum); ferr != nil {
				t.Fatalf("FinalizeSnapshotFile(%s): %v", sf.Name, ferr)
			}
		}
		if err := h.fol.sh.ResetFromSnapshot(ctx, queueConformTerm, actualSnapLSN, 0x1234); err != nil {
			t.Fatalf("fol.ResetFromSnapshot: %v", err)
		}
		h.fol.sh.UnfenceFollower(queueConformTerm)

		walRecs := h.readNodeWAL(h.primary)
		h.lastSnap = qpSpecSnap{
			Valid:  true,
			LSN:    int(actualSnapLSN),
			HasSeg: scanColdFSForTrackedItem(h.fol.coldFS, h.trackedHash).Found,
			HasAux: h.readNodeCold(h.fol, walRecs).IdxState == "committed",
			Item:   h.projectNodeHot(h.fol, walRecs, int(actualSnapLSN)),
		}
		h.observe("FollowerInstallSnapshot")

		installObs = h.observations
		requireQueuePipelineFollowerConform(t, everystateBin, t.Name(), h.observations)
	})

	// Scenario F3: Real unpaused DeferApply: true background applier recovery
	// under ErrArenaFull! Verifies the background runApplier goroutine persists
	// follower commit, spills tracked item (LSN 1) for arena headroom, and
	// drains AppliedLSN == 3 == CommittedLSN asynchronously, conforming to
	// FollowerApplierRecover in QueuePipeline.tla!
	t.Run("follower_defer_apply_background_applier_recovery", func(t *testing.T) {
		h := newQPFollowerHarness(t, 8301, 8192)
		defer h.close()

		h.observe("") // Init

		now := h.clk.NowMS()
		bigPayload := make([]byte, 2048)
		for i := range bigPayload {
			bigPayload[i] = byte(i%251 + 1)
		}

		// LSN 1: Tracked item at now+100.
		if _, err := h.primary.sh.Table().Enqueue(ctx, queue.EnqueueReq{
			Pointer: h.ptr,
			ItemID:  h.trackedID,
			GroupID: h.trackedGID,
			AtMS:    now + 100,
			Payload: bigPayload,
		}); err != nil {
			t.Fatalf("Enqueue tracked: %v", err)
		}
		h.observe("StageEnqueue")
		h.replicateNext(0)
		h.observe("FollowerReplicate")
		h.advancePrimaryCommit(1)
		h.observe("AdvanceCommit")
		if err := h.fol.sh.ApplyReplicatedWithCommit(nil, 1); err != nil {
			t.Fatalf("fol heartbeat(1): %v", err)
		}
		if err := h.fol.sh.FlushPendingReplicated(); err != nil {
			t.Fatalf("fol flush(1): %v", err)
		}
		h.observe("FollowerAdvanceCommit")

		// LSN 2: Head filler item at now.
		otherGID := makeGroupIDWithTS(now, 99)
		if _, err := h.primary.sh.Table().Enqueue(ctx, queue.EnqueueReq{
			Pointer: h.ptr,
			ItemID:  []byte("bg-applier-head"),
			GroupID: otherGID,
			AtMS:    now,
			Payload: bigPayload,
		}); err != nil {
			t.Fatalf("Enqueue head filler: %v", err)
		}
		h.observe("StageOther")
		h.replicateNext(1)
		h.observe("FollowerReplicate")
		h.advancePrimaryCommit(2)
		h.observe("AdvanceCommit")
		if err := h.fol.sh.ApplyReplicatedWithCommit(nil, 2); err != nil {
			t.Fatalf("fol heartbeat(2): %v", err)
		}
		if err := h.fol.sh.FlushPendingReplicated(); err != nil {
			t.Fatalf("fol flush(2): %v", err)
		}
		h.observe("FollowerAdvanceCommit")

		// LSN 3: 2nd filler item triggers ErrArenaFull on follower; applier is
		// UNPAUSED and recovers asynchronously off the ack path!
		if _, err := h.primary.sh.Table().Enqueue(ctx, queue.EnqueueReq{
			Pointer: h.otherPtr,
			ItemID:  []byte("bg-applier-pressure"),
			GroupID: otherGID,
			AtMS:    now + 50,
			Payload: bigPayload,
		}); err != nil {
			t.Fatalf("Enqueue pressure filler: %v", err)
		}
		h.observe("StageOther")
		h.replicateNext(2)
		h.observe("FollowerReplicate")
		h.advancePrimaryCommit(3)
		h.observe("AdvanceCommit")

		if err := h.fol.sh.ApplyReplicatedWithCommit(nil, 3); err != nil {
			t.Fatalf("fol heartbeat(3) must succeed on ErrArenaFull, got %v", err)
		}

		// Wait for the real DeferApply background applier goroutine to finish recovery.
		deadline := time.Now().Add(5 * time.Second)
		for h.fol.sh.AppliedLSN() < 3 || h.fol.sh.Table().LastApplyError() != nil {
			if time.Now().After(deadline) {
				t.Fatalf("background applier did not drain: applied=%d err=%v",
					h.fol.sh.AppliedLSN(), h.fol.sh.Table().LastApplyError())
			}
			time.Sleep(time.Millisecond)
		}
		if err := h.fol.cold.FlushUpTo(ctx, queueConformVShard, h.fol.sh.PersistedCommittedLSN()); err != nil {
			t.Fatalf("fol.cold.FlushUpTo: %v", err)
		}
		if disk := scanColdFSForTrackedItem(h.fol.coldFS, h.trackedHash); !disk.Found || disk.EnqLSN != 1 {
			t.Fatalf("expected tracked item spilled to follower coldFS by background applier, got %+v", disk)
		}
		h.observe("FollowerApplierRecover")

		requireQueuePipelineFollowerConform(t, everystateBin, t.Name(), h.observations)
	})

	// Follower negative controls: mutate valid follower traces and verify
	// everystate conform REJECTS each mutation (exit 12 or 20).
	t.Run("negative_controls", func(t *testing.T) {
		if len(failoverObs) < 12 || len(installObs) < 8 {
			t.Fatalf("prerequisite follower traces incomplete: f1=%d f2=%d", len(failoverObs), len(installObs))
		}

		cloneObs := func(src []qpObs) []qpObs {
			raw, err := json.Marshal(src)
			if err != nil {
				t.Fatalf("marshal clone: %v", err)
			}
			var out []qpObs
			if err := json.Unmarshal(raw, &out); err != nil {
				t.Fatalf("unmarshal clone: %v", err)
			}
			return out
		}

		findAction := func(obs []qpObs, action string, occurrence int) int {
			seen := 0
			for i, o := range obs {
				if o.Action == action {
					seen++
					if seen == occurrence {
						return i
					}
				}
			}
			t.Fatalf("action %q (occ %d) not found", action, occurrence)
			return -1
		}

		assertRejected := func(t *testing.T, name string, mutated []qpObs) {
			t.Helper()
			tracePath := writeQueueTrace(t, name, mutated)
			out, err := runQueueConform(t, everystateBin, "QueuePipeline.tla", "QueuePipeline_Follower_Conformance.cfg", tracePath, queuePipelineConformHiddenSteps)
			if err == nil {
				t.Fatalf("expected everystate conform to REJECT %s, but it succeeded:\n%s", name, out)
			}
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || (exitErr.ExitCode() != 12 && exitErr.ExitCode() != 20) {
				t.Fatalf("expected exit 12 or 20 for %s, got err=%v:\n%s", name, err, out)
			}
			t.Logf("follower negative control %s rejected as expected (exit %d)", name, exitErr.ExitCode())
		}

		t.Run("follower_spill_above_persisted_commit", func(t *testing.T) {
			// Tamper FollowerSpillToCold in installObs so fol.persistedCommit is 0 while
			// fol.cold.segHasItem=true, maxLSN=1!
			idx := findAction(installObs, "FollowerSpillToCold", 1)
			mut := cloneObs(installObs[:idx+1])
			// Drop the preceding FollowerPersistCommit observation so fol.persistedCommit stays 0.
			persistIdx := findAction(mut, "FollowerPersistCommit", 1)
			mut = append(mut[:persistIdx], mut[persistIdx+1:]...)
			folMap := mut[len(mut)-1].State["fol"].(map[string]any)
			folMap["persistedCommit"] = 0
			assertRejected(t, "qp_fol_mut_spill_above_persisted", mut)
		})

		t.Run("follower_arena_full_marked_diverged", func(t *testing.T) {
			// Tamper the ErrArenaFull FollowerAdvanceCommit in failoverObs to set applyDiverged=true.
			idx := findAction(failoverObs, "FollowerAdvanceCommit", 3)
			mut := cloneObs(failoverObs[:idx+1])
			folMap := mut[idx].State["fol"].(map[string]any)
			folMap["applyDiverged"] = true
			folMap["needsCatchup"] = true
			assertRejected(t, "qp_fol_mut_arena_full_diverged", mut)
		})

		t.Run("promote_without_flush_pending", func(t *testing.T) {
			// Tamper PromoteFollower in failoverObs so new primary unfences with primaryAppliedLSN=2 < commitLSN=3!
			idx := findAction(failoverObs, "PromoteFollower", 1)
			mut := cloneObs(failoverObs[:idx+1])
			mut[idx].State["primaryAppliedLSN"] = 2
			assertRejected(t, "qp_fol_mut_promote_without_flush", mut)
		})
	})
}

// ============================================================================
// TestQueueSpecModelChecks: Full BFS model checks + Bug*.cfg spot checks
// ============================================================================

func TestQueueSpecModelChecks(t *testing.T) {
	everystateBin := lookupQueueEverystateBinary(t)
	specDir := queueSpecDir(t)
	workers := fmt.Sprintf("%d", min(12, max(1, runtime.NumCPU())))

	runModelCheck := func(t *testing.T, tlaFile, cfgFile string, wantExit int) {
		t.Helper()
		cmd := exec.Command(
			everystateBin,
			"-workers", workers,
			"-deadlock",
			"-config", filepath.Join(specDir, cfgFile),
			filepath.Join(specDir, tlaFile),
		)
		out, err := cmd.CombinedOutput()
		gotExit := 0
		if err != nil {
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) {
				t.Fatalf("everystate %s (%s) exec error: %v\n%s", tlaFile, cfgFile, err, string(out))
			}
			gotExit = exitErr.ExitCode()
		}
		if gotExit != wantExit {
			t.Fatalf("everystate %s (%s): exit=%d want=%d\n%s", tlaFile, cfgFile, gotExit, wantExit, string(out))
		}
		t.Logf("%s (%s): exit=%d OK", tlaFile, cfgFile, gotExit)
	}

	runDeadlockCheck := func(t *testing.T, tlaFile, cfgFile string, wantExit int) {
		t.Helper()
		cmd := exec.Command(
			everystateBin,
			"-workers", workers,
			"-config", filepath.Join(specDir, cfgFile),
			filepath.Join(specDir, tlaFile),
		)
		out, err := cmd.CombinedOutput()
		gotExit := 0
		if err != nil {
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) {
				t.Fatalf("everystate %s (%s) exec error: %v\n%s", tlaFile, cfgFile, err, string(out))
			}
			gotExit = exitErr.ExitCode()
		}
		text := string(out)
		if gotExit != wantExit {
			t.Fatalf("everystate %s (%s): exit=%d want=%d\n%s", tlaFile, cfgFile, gotExit, wantExit, text)
		}
		if wantExit == 11 && !strings.Contains(text, "Error: Deadlock reached") {
			t.Fatalf("everystate %s (%s): expected deadlock report\n%s", tlaFile, cfgFile, text)
		}
		t.Logf("%s (%s): exit=%d OK", tlaFile, cfgFile, gotExit)
	}

	// runBugCheck runs a bug cfg and checks that everystate reports the
	// violation on the cfg's EXPECT line.  a bug cfg without that line only
	// needs exit 12.  supports both everystate 0.4.12 named temporal property
	// violations ("Error: Temporal property <NAME> was violated.") and older
	// unnamed temporal violation output.
	runBugCheck := func(t *testing.T, tlaFile, cfgFile string) {
		t.Helper()
		cfgBytes, err := os.ReadFile(filepath.Join(specDir, cfgFile))
		if err != nil {
			t.Fatalf("read %s: %v", cfgFile, err)
		}
		expect := ""
		for _, line := range strings.Split(string(cfgBytes), "\n") {
			if rest, ok := strings.CutPrefix(line, `\* EXPECT: `); ok {
				expect = strings.TrimSpace(rest)
				break
			}
		}
		if expect == "" {
			runModelCheck(t, tlaFile, cfgFile, 12)
			return
		}
		cmd := exec.Command(
			everystateBin,
			"-workers", workers,
			"-deadlock",
			"-config", filepath.Join(specDir, cfgFile),
			filepath.Join(specDir, tlaFile),
		)
		out, _ := cmd.CombinedOutput()
		text := string(out)
		switch {
		case strings.Contains(text, "Error: Invariant "+expect+" is violated"),
			strings.Contains(text, "Error: Action property "+expect+" is violated"),
			strings.Contains(text, "Error: Temporal property "+expect+" was violated"):
		case strings.Contains(text, "Error: Temporal properties were violated"):
			props := strings.Fields(strings.SplitN(string(cfgBytes), "PROPERTIES", 2)[1])
			if len(props) != 1 || props[0] != expect {
				t.Fatalf("%s: temporal violation, but PROPERTIES is %v, not only %s", cfgFile, props, expect)
			}
		default:
			t.Fatalf("everystate %s (%s): want %s violated\n%s", tlaFile, cfgFile, expect, text)
		}
		t.Logf("%s (%s): %s violated OK", tlaFile, cfgFile, expect)
	}

	t.Run("QueuePipeline_clean", func(t *testing.T) {
		runModelCheck(t, "QueuePipeline.tla", "QueuePipeline.cfg", 0)
	})

	t.Run("QueuePipeline_Follower_clean", func(t *testing.T) {
		runModelCheck(t, "QueuePipeline.tla", "QueuePipeline_Follower.cfg", 0)
	})

	t.Run("QueueSemantics_clean", func(t *testing.T) {
		runModelCheck(t, "QueueSemantics.tla", "QueueSemantics.cfg", 0)
	})

	t.Run("QueueSemantics_ScavengeDrop_clean", func(t *testing.T) {
		runModelCheck(t, "QueueSemantics.tla", "QueueSemantics_ScavengeDrop.cfg", 0)
	})

	t.Run("QueueSemantics_VolatileFailover_clean", func(t *testing.T) {
		runModelCheck(t, "QueueSemantics.tla", "QueueSemantics_VolatileFailover.cfg", 0)
	})

	for _, cfg := range []string{
		"QueueSemantics_Finalize.cfg",
		"QueueSemantics_FinalizeCancels.cfg",
		"QueueSemantics_FinalizeCommitLease.cfg",
		"QueueSemantics_FinalizeLiveness.cfg",
		"QueueSemantics_FinalizeSingleton.cfg",
		"QueueSemantics_FinalizeReconcileRepairs.cfg",
	} {
		t.Run(strings.TrimSuffix(cfg, ".cfg")+"_clean", func(t *testing.T) {
			runModelCheck(t, "QueueSemantics.tla", cfg, 0)
		})
	}

	t.Run("CommitLeaseAtomicity_clean", func(t *testing.T) {
		runModelCheck(t, "CommitLeaseAtomicity.tla", "CommitLeaseAtomicity.cfg", 0)
	})
	t.Run("CommitLeaseAtomicity_PointInTimeCancel_clean", func(t *testing.T) {
		runModelCheck(t, "CommitLeaseAtomicity.tla", "CommitLeaseAtomicity_PointInTimeCancel.cfg", 0)
	})

	t.Run("QueueApplyLifecycle_clean", func(t *testing.T) {
		runDeadlockCheck(t, "QueueApplyLifecycle.tla", "QueueApplyLifecycle.cfg", 0)
	})

	t.Run("QueueApplyLifecycle_BugLifecycleLocksColdGateBeforeDrain", func(t *testing.T) {
		runDeadlockCheck(t, "QueueApplyLifecycle.tla", "QueueApplyLifecycle_BugLifecycleLocksColdGateBeforeDrain.cfg", 11)
	})

	t.Run("QueueCutIdentity_clean", func(t *testing.T) {
		runDeadlockCheck(t, "QueueCutIdentity.tla", "QueueCutIdentity.cfg", 0)
	})

	t.Run("QueueColdReadyOwnership_clean", func(t *testing.T) {
		runModelCheck(t, "QueueColdReadyOwnership.tla", "QueueColdReadyOwnership.cfg", 0)
	})

	t.Run("QueueBoundedReady_clean", func(t *testing.T) {
		runModelCheck(t, "QueueBoundedReady.tla", "QueueBoundedReady.cfg", 0)
	})

	t.Run("QueueColdRunOwnership_clean", func(t *testing.T) {
		runModelCheck(t, "QueueColdRunOwnership.tla", "QueueColdRunOwnership.cfg", 0)
	})

	t.Run("QueueSeqPauseLifecycle_clean", func(t *testing.T) {
		runModelCheck(t, "QueueSeqPauseLifecycle.tla", "QueueSeqPauseLifecycle.cfg", 0)
	})

	bugSpotChecks := []struct {
		tla string
		cfg string
	}{
		{"QueuePipeline.tla", "QueuePipeline_BugClaimUncommitted.cfg"},
		{"QueuePipeline.tla", "QueuePipeline_BugColdSpillAbovePersistedCommit.cfg"},
		{"QueuePipeline.tla", "QueuePipeline_BugDoubleDecrementOnColdCancel.cfg"},
		{"QueuePipeline.tla", "QueuePipeline_BugRetireColdBeforeReplacement.cfg"},
		{"QueuePipeline.tla", "QueuePipeline_BugSpillUnpersistedRequeue.cfg"},
		{"QueuePipeline.tla", "QueuePipeline_BugRemoveMarkerBeforeWALReset.cfg"},
		{"QueuePipeline.tla", "QueuePipeline_BugSnapshotDropsPendingBlock.cfg"},
		{"QueuePipeline.tla", "QueuePipeline_BugConcurrentColdDropCorruptsCheckpoint.cfg"},
		{"QueuePipeline.tla", "QueuePipeline_BugWatermarkLeaksAfterRecycle.cfg"},
		{"QueuePipeline.tla", "QueuePipeline_BugColdIndexNotFlushedBeforeCheckpoint.cfg"},
		{"QueuePipeline.tla", "QueuePipeline_BugFollowerSpillAbovePersistedCommit.cfg"},
		{"QueuePipeline.tla", "QueuePipeline_BugFollowerTreatArenaFullAsDivergence.cfg"},
		{"QueuePipeline.tla", "QueuePipeline_BugPromoteWithoutFlushPending.cfg"},
		{"QueuePipeline.tla", "QueuePipeline_BugFollowerQuarantineSkipsMarkerFirst.cfg"},
		{"QueuePipeline.tla", "QueuePipeline_BugFollowerPromoteStalePrefix.cfg"},
		{"QueuePipeline.tla", "QueuePipeline_BugFollowerOutOfOrderApply.cfg"},
		{"QueuePipeline.tla", "QueuePipeline_BugPromoteCommitSuffixWithoutFlush.cfg"},
		{"QueuePipeline.tla", "QueuePipeline_BugMissingWALPin.cfg"},
		{"QueuePipeline.tla", "QueuePipeline_BugSkipVerifyCut.cfg"},
		{"QueueSemantics.tla", "QueueSemantics_BugSequentialOverlap.cfg"},
		{"QueueSemantics.tla", "QueueSemantics_BugDoubleDecrementColdCancel.cfg"},
		{"QueueSemantics.tla", "QueueSemantics_BugStaleTokenAck.cfg"},
		{"QueueSemantics.tla", "QueueSemantics_BugProvisionalBurnsAttempt.cfg"},
		{"QueueSemantics.tla", "QueueSemantics_BugScavengeIgnoresRenewal.cfg"},
		{"QueueSemantics.tla", "QueueSemantics_BugClaimIgnoresConcurrentPark.cfg"},
		{"QueueSemantics.tla", "QueueSemantics_BugUnparkWipesFreshPark.cfg"},
		{"QueueSemantics.tla", "QueueSemantics_BugScavengeBurnsAttempt.cfg"},
		{"QueueSemantics.tla", "QueueSemantics_BugScavengeIgnoresDropLimit.cfg"},
		{"QueueSemantics.tla", "QueueSemantics_BugUntaggedVolatileToken.cfg"},
		{"QueueSemantics.tla", "QueueSemantics_BugSingletonSkipRemove.cfg"},
		{"QueueSemantics.tla", "QueueSemantics_BugSingletonAcquireBeforeSeenRing.cfg"},
		{"QueueSemantics.tla", "QueueSemantics_BugFinalizeSkipRemovalOnBulkCancel.cfg"},
		{"QueueSemantics.tla", "QueueSemantics_BugFinalizeCountRequeueAsRemoval.cfg"},
		{"QueueSemantics.tla", "QueueSemantics_BugFinalizeLoopOnOwnRemoval.cfg"},
		{"QueueSemantics.tla", "QueueSemantics_BugFinalizeUntrackWithoutJob.cfg"},
		{"QueueSemantics.tla", "QueueSemantics_BugFinalizeCommitLeaseRemoveBeforeAdd.cfg"},
		{"QueueSemantics.tla", "QueueSemantics_BugFinalizeCancelledByGroup.cfg"},
		{"QueueSemantics.tla", "QueueSemantics_BugFinalizeSeenRingCollision.cfg"},
		{"QueueSemantics.tla", "QueueSemantics_BugFinalizePausedByScope.cfg"},
		{"QueueSemantics.tla", "QueueSemantics_BugFinalizeArenaNoReserve.cfg"},
		{"QueueSemantics.tla", "QueueSemantics_BugFinalizeAckRaceUntracks.cfg"},
		{"QueueSemantics.tla", "QueueSemantics_BugFinalizeApplyArenaCheck.cfg"},
		{"QueueSemantics.tla", "QueueSemantics_BugFinalizeBulkDropPostRuleJob.cfg"},
		{"QueueSemantics.tla", "QueueSemantics_BugFinalizeRemovalSkipsTracker.cfg"},
		{"QueueSemantics.tla", "QueueSemantics_BugFinalizeRestoreDropsSawEnqueue.cfg"},
		{"CommitLeaseAtomicity.tla", "CommitLeaseAtomicity_BugPartialCommitLease.cfg"},
		{"CommitLeaseAtomicity.tla", "CommitLeaseAtomicity_BugStaleCommitLeaksSuccessors.cfg"},
		{"QueueApplyLifecycle.tla", "QueueApplyLifecycle_BugCheckpointIgnoresPartialApply.cfg"},
		{"QueueApplyLifecycle.tla", "QueueApplyLifecycle_BugTruncateDropsPartialApply.cfg"},
		{"QueueApplyLifecycle.tla", "QueueApplyLifecycle_BugStaleOutcomeErrOnRetry.cfg"},
		{"QueueApplyLifecycle.tla", "QueueApplyLifecycle_BugCheckpointIgnoresClose.cfg"},
		{"QueueCutIdentity.tla", "QueueCutIdentity_BugRestoreIgnoresCutID.cfg"},
		{"QueueColdReadyOwnership.tla", "QueueColdReadyOwnership_BugRetireScopeHeadIgnoresTie.cfg"},
		{"QueueColdReadyOwnership.tla", "QueueColdReadyOwnership_BugDeltaClobbersEarlierColdBase.cfg"},
		{"QueueColdReadyOwnership.tla", "QueueColdReadyOwnership_BugDeltaCancelEmitsEmpty.cfg"},
		{"QueueColdReadyOwnership.tla", "QueueColdReadyOwnership_BugEvictDropsShallowTombSafeLSN.cfg"},
		{"QueueColdReadyOwnership.tla", "QueueColdReadyOwnership_BugUnparkDeltaMissesReadyWake.cfg"},
		{"QueueColdReadyOwnership.tla", "QueueColdReadyOwnership_BugClaimWorkSkipsExternalProbeWhenOtherDue.cfg"},
		{"QueueBoundedReady.tla", "QueueBoundedReady_BugDeferredExceedsCap.cfg"},
		{"QueueBoundedReady.tla", "QueueBoundedReady_BugDeferredBlocksClaimable.cfg"},
		{"QueueBoundedReady.tla", "QueueBoundedReady_BugPerScopeWhaleMonopolizesHub.cfg"},
		{"QueueBoundedReady.tla", "QueueBoundedReady_BugNoActiveClaimProbe.cfg"},
		{"QueueBoundedReady.tla", "QueueBoundedReady_BugRotationAdmitsWithoutDispatchTurn.cfg"},
		{"QueueBoundedReady.tla", "QueueBoundedReady_BugWaitMissesReadyGen.cfg"},
		{"QueueBoundedReady.tla", "QueueBoundedReady_BugOnReadyEvictsRotation.cfg"},
		{"QueueBoundedReady.tla", "QueueBoundedReady_BugPrematureClearDRAMOverflow.cfg"},
		{"QueueBoundedReady.tla", "QueueBoundedReady_BugStaleProbeRedefersConfirmed.cfg"},
		{"QueueColdRunOwnership.tla", "QueueColdRunOwnership_BugEvictSkipsRevCheck.cfg"},
		{"QueueColdRunOwnership.tla", "QueueColdRunOwnership_BugCompactWipesEvictedDigest.cfg"},
		{"QueueColdRunOwnership.tla", "QueueColdRunOwnership_BugCompactRacesEviction.cfg"},
		{"QueueColdRunOwnership.tla", "QueueColdRunOwnership_BugWideCancelPublishesPerChunk.cfg"},
		{"QueueColdRunOwnership.tla", "QueueColdRunOwnership_BugWideCancelExposedByUnrelatedPublish.cfg"},
		{"QueueColdRunOwnership.tla", "QueueColdRunOwnership_BugMaintDropClearanceIgnoresColdRuns.cfg"},
		{"QueueColdRunOwnership.tla", "QueueColdRunOwnership_BugPreResolveSkipsGateRevalidation.cfg"},
		{"QueueColdRunOwnership.tla", "QueueColdRunOwnership_BugConfirmSkipsGroupIDLookup.cfg"},
		{"QueueColdRunOwnership.tla", "QueueColdRunOwnership_BugRestoreIgnoresEvictedDigest.cfg"},
		{"QueueColdRunOwnership.tla", "QueueColdRunOwnership_BugRestoreSkipsAbortedRange.cfg"},
		{"QueueColdRunOwnership.tla", "QueueColdRunOwnership_BugHydrateIgnoresWideCancel.cfg"},
		{"QueueColdRunOwnership.tla", "QueueColdRunOwnership_BugScopeBackfillDivergesReplicas.cfg"},
		{"QueueColdRunOwnership.tla", "QueueColdRunOwnership_BugFinalizeScanResetsCursor.cfg"},
		{"QueueColdRunOwnership.tla", "QueueColdRunOwnership_BugUnrelatedPendingWriteResetsScan.cfg"},
		{"QueueSeqPauseLifecycle.tla", "QueueSeqPauseLifecycle_BugHydrateCopiesStaleSequentialAfterBulkCancel.cfg"},
		{"QueueSeqPauseLifecycle.tla", "QueueSeqPauseLifecycle_BugUnpauseMissesReadyGenBump.cfg"},
	}
	for _, bc := range bugSpotChecks {
		bc := bc
		t.Run(strings.TrimSuffix(bc.cfg, ".cfg"), func(t *testing.T) {
			runBugCheck(t, bc.tla, bc.cfg)
		})
	}
}
