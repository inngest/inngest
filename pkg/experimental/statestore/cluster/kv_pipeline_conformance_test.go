package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/partgroup"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/pebblesnap"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine/kvpebble"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine/kvpool"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

const (
	kvConformMaxLSN      = 8
	kvConformHiddenSteps = 4
	kvConformBaseUnix    = int64(1_700_000_000)
	kvConformExpUnitMS   = int64(time.Hour / time.Millisecond)
)

type kvSpecRec struct {
	Op  string `json:"op"`
	Ver int    `json:"ver"`
	Val int    `json:"val"`
	Exp int    `json:"exp"`
}

type kvSpecEntry struct {
	Present bool `json:"present"`
	Ver     int  `json:"ver"`
	Val     int  `json:"val"`
	Exp     int  `json:"exp"`
}

type kvSpecEng struct {
	Marker int         `json:"marker"`
	Entry  kvSpecEntry `json:"entry"`
}

type kvSpecSnap struct {
	Valid bool        `json:"valid"`
	LSN   int         `json:"lsn"`
	Entry kvSpecEntry `json:"entry"`
}

type kvPipelineObs struct {
	Action string         `json:"action,omitempty"`
	State  map[string]any `json:"state,omitempty"`
}

func kvNoRec() kvSpecRec {
	return kvSpecRec{Op: "none"}
}

func kvEmptyEng() kvSpecEng {
	return kvSpecEng{}
}

func kvEmptySnap() kvSpecSnap {
	return kvSpecSnap{}
}

func kvEmptyOverlay() []kvSpecRec {
	ov := make([]kvSpecRec, kvConformMaxLSN)
	for i := range ov {
		ov[i] = kvNoRec()
	}
	return ov
}

func kvEncodeVal(lsn int, tag string) []byte {
	if tag == "" {
		return []byte(fmt.Sprintf("v-%d", lsn))
	}
	return []byte(fmt.Sprintf("v-%d-%s", lsn, tag))
}

func kvDecodeVal(t *testing.T, b []byte) int {
	t.Helper()
	s := string(b)
	require.Truef(t, strings.HasPrefix(s, "v-"), "unexpected encoded value %q", s)
	rest := strings.TrimPrefix(s, "v-")
	if idx := strings.IndexByte(rest, '-'); idx >= 0 {
		rest = rest[:idx]
	}
	n, err := strconv.Atoi(rest)
	require.NoErrorf(t, err, "parse value %q", s)
	return n
}

func kvEncodeTTL(lsn int) time.Duration {
	return time.Duration(lsn) * time.Hour
}

func kvDecodeExp(t *testing.T, expiresAtMS, baseMS int64) int {
	t.Helper()
	if expiresAtMS == 0 {
		return 0
	}
	diff := expiresAtMS - baseMS
	require.Zerof(t, diff%kvConformExpUnitMS, "expiry %d not aligned to base %d", expiresAtMS, baseMS)
	return int(diff / kvConformExpUnitMS)
}

func kvApplySpecRec(e kvSpecEntry, r kvSpecRec) kvSpecEntry {
	switch r.Op {
	case "Put":
		return kvSpecEntry{Present: true, Ver: r.Ver, Val: r.Val, Exp: r.Exp}
	case "Del":
		return kvSpecEntry{}
	case "Meta":
		if e.Present {
			e.Ver = r.Ver
			e.Exp = r.Exp
		}
		return e
	default:
		return e
	}
}

func kvEvalVisible(eng kvSpecEntry, overlay []kvSpecRec) kvSpecEntry {
	cur := eng
	for _, r := range overlay {
		cur = kvApplySpecRec(cur, r)
	}
	return cur
}

func readKVSpecEng(t *testing.T, eng kvengine.Engine, trackedKey kvstore.Key, baseMS int64) kvSpecEng {
	t.Helper()
	if eng == nil {
		return kvEmptyEng()
	}
	marker := int(eng.AppliedLSN())
	meta, pin, ok, err := eng.Get(trackedKey)
	require.NoError(t, err)
	defer pin.Release()
	if !ok {
		return kvSpecEng{Marker: marker}
	}
	return kvSpecEng{
		Marker: marker,
		Entry: kvSpecEntry{
			Present: true,
			Ver:     int(meta.Version),
			Val:     kvDecodeVal(t, pin.Bytes),
			Exp:     kvDecodeExp(t, meta.ExpiresAtMS, baseMS),
		},
	}
}

func readKVSpecDurableEng(t *testing.T, h *kvBackendHarness, trackedKey kvstore.Key, baseMS int64) kvSpecEng {
	t.Helper()
	switch h.kind {
	case kvBackendMem:
		blob, found, err := loadMemSnapFile(h.simFS)
		require.NoError(t, err)
		if !found {
			return kvEmptyEng()
		}
		eng, err := decodeMemEngineSnapshot(blob)
		require.NoError(t, err)
		defer func() { _ = eng.Close() }()
		return readKVSpecEng(t, eng, trackedKey, baseMS)
	case kvBackendPebble:
		memFS, ok := h.pebbleFS.(*vfs.MemFS)
		require.True(t, ok, "expected *vfs.MemFS for pebble conformance harness")
		cloneFS := memFS.CrashClone(vfs.CrashCloneCfg{UnsyncedDataPercent: 0})
		names, err := cloneFS.List(h.pebbleDir)
		if errors.Is(err, os.ErrNotExist) || len(names) == 0 {
			return kvEmptyEng()
		}
		require.NoError(t, err)
		eng, err := kvpebble.Open(kvpebble.Options{
			Dir:           h.pebbleDir,
			FS:            cloneFS,
			MemTableBytes: 256 << 10,
		})
		require.NoError(t, err)
		defer func() { _ = eng.Close() }()
		return readKVSpecEng(t, eng, trackedKey, baseMS)
	default:
		t.Fatalf("unknown backend kind %q", h.kind)
		return kvEmptyEng()
	}
}

func readKVSpecPinnedSnap(
	t *testing.T,
	kind kvBackendKind,
	sh *KVShard,
	pinID uint64,
	files []SnapshotFile,
	trackedKey kvstore.Key,
	baseMS int64,
) kvSpecSnap {
	t.Helper()
	readFile := func(f SnapshotFile) []byte {
		buf := make([]byte, f.Size)
		var off int64
		for off < f.Size {
			n, err := sh.ReadSnapshotChunkForPin(pinID, f.Family, f.Name, off, buf[off:])
			if err != nil && !errors.Is(err, io.EOF) {
				t.Fatalf("ReadSnapshotChunkForPin(%d, %s, %d): %v", pinID, f.Name, off, err)
			}
			off += int64(n)
			if errors.Is(err, io.EOF) {
				break
			}
		}
		require.Equal(t, f.Size, off)
		return buf
	}

	switch kind {
	case kvBackendMem:
		require.Len(t, files, 1)
		eng, err := decodeMemEngineSnapshot(readFile(files[0]))
		require.NoError(t, err)
		defer func() { _ = eng.Close() }()
		se := readKVSpecEng(t, eng, trackedKey, baseMS)
		return kvSpecSnap{Valid: true, LSN: se.Marker, Entry: se.Entry}
	case kvBackendPebble:
		snapFS := vfs.NewMem()
		const snapDir = "snap"
		require.NoError(t, snapFS.MkdirAll(snapDir, 0o755))
		for _, f := range files {
			data := readFile(f)
			dst, err := snapFS.Create(snapFS.PathJoin(snapDir, f.Name), vfs.WriteCategoryUnspecified)
			require.NoError(t, err)
			if len(data) > 0 {
				_, err = dst.Write(data)
				require.NoError(t, err)
			}
			require.NoError(t, dst.Close())
		}
		eng, err := kvpebble.OpenCheckpoint(kvpebble.Options{
			Dir:           snapDir,
			FS:            snapFS,
			MemTableBytes: 256 << 10,
		})
		require.NoError(t, err)
		defer func() { _ = eng.Close() }()
		se := readKVSpecEng(t, eng, trackedKey, baseMS)
		return kvSpecSnap{Valid: true, LSN: se.Marker, Entry: se.Entry}
	default:
		t.Fatalf("unknown backend kind %q", kind)
		return kvEmptySnap()
	}
}

type kvPipelineRecorder struct {
	shardID      uint32
	trackedKey   kvstore.Key
	baseMS       int64
	quorumCommit int
	snap         kvSpecSnap
	observations []kvPipelineObs
}

func newKVPipelineRecorder(shardID uint32, trackedKey kvstore.Key, baseMS int64) *kvPipelineRecorder {
	return &kvPipelineRecorder{
		shardID:    shardID,
		trackedKey: trackedKey,
		baseMS:     baseMS,
		snap:       kvEmptySnap(),
	}
}

func (r *kvPipelineRecorder) readWAL(t *testing.T, w *wal.WAL) []kvSpecRec {
	t.Helper()
	st, ok := w.ShardState(r.shardID)
	if !ok || st.DurableLSN == 0 {
		return make([]kvSpecRec, 0)
	}
	recs := make([]kvSpecRec, 0, st.DurableLSN)
	err := w.ReplayShardRange(r.shardID, 1, st.DurableLSN, func(rec wal.Record) error {
		switch rec.Type {
		case wal.RecShardReset, wal.RecShardTruncate:
			return nil
		case wal.RecKVOp, wal.RecPartitionBatch:
			payload, ok, decErr := decodeKVWALRecordPayload(rec)
			if decErr != nil {
				return decErr
			}
			if !ok {
				recs = append(recs, kvSpecRec{Op: "Other"})
				return nil
			}
			muts, decErr := kvengine.DecodeMutations(nil, payload)
			if decErr != nil {
				return decErr
			}
			specRec := kvSpecRec{Op: "Other"}
			for _, m := range muts {
				if m.Key != r.trackedKey {
					continue
				}
				switch m.Op {
				case kvengine.OpPut:
					specRec = kvSpecRec{
						Op:  "Put",
						Ver: int(m.Meta.Version),
						Val: kvDecodeVal(t, m.Value),
						Exp: kvDecodeExp(t, m.Meta.ExpiresAtMS, r.baseMS),
					}
				case kvengine.OpDelete:
					specRec = kvSpecRec{Op: "Del"}
				case kvengine.OpSetMeta:
					specRec = kvSpecRec{
						Op:  "Meta",
						Ver: int(m.Meta.Version),
						Val: 0,
						Exp: kvDecodeExp(t, m.Meta.ExpiresAtMS, r.baseMS),
					}
				}
			}
			recs = append(recs, specRec)
		default:
			recs = append(recs, kvSpecRec{Op: "Other"})
		}
		return nil
	})
	require.NoError(t, err)
	require.Lenf(t, recs, int(st.DurableLSN), "WAL replay length mismatch (durable=%d)", st.DurableLSN)
	return recs
}

func (r *kvPipelineRecorder) observe(
	t *testing.T,
	ctx context.Context,
	sh *KVShard,
	coord *wal.NodeWALCoordinator,
	h *kvBackendHarness,
	action string,
) {
	t.Helper()
	w := coord.WAL()
	walRecs := r.readWAL(t, w)
	walCkpt := int(max(uint64(1), w.Checkpoint(r.shardID)))
	commitLSN := int(sh.CommittedLSN())
	persistedCommit := int(w.PersistedCommittedLSN(r.shardID))
	fenced := sh.IsFenced()
	lastLSN := int(sh.rt.StagedLSN())
	engMem := readKVSpecEng(t, sh.eng, r.trackedKey, r.baseMS)
	engDisk := readKVSpecDurableEng(t, h, r.trackedKey, r.baseMS)

	marked, err := sh.backend.HasInstallMarker()
	require.NoError(t, err)
	needsCatchup := sh.NeedsCatchup()
	snapPinActive := sh.Runtime().MinActivePinLSN() > 0

	overlay := kvEmptyOverlay()
	overlayBytes := sh.Table().OverlayBytes()
	if overlayBytes > 0 {
		require.Less(t, engMem.Marker, len(walRecs), "non-empty overlay with no WAL records above engMem.marker")
		for i := engMem.Marker + 1; i <= len(walRecs) && i <= kvConformMaxLSN; i++ {
			overlay[i-1] = walRecs[i-1]
		}
	}

	// When the shard is usable, unfenced, and all WAL records are committed,
	// cross-check Table.Get against Fold(overlay, engMem.entry) so overlay reads
	// are verified on the live Go table as well as in TLA+.
	if !fenced && !needsCatchup && commitLSN == len(walRecs) {
		wantVisible := kvEvalVisible(engMem.Entry, overlay)
		gotMeta, gotVal, gErr := sh.Table().Get(ctx, r.trackedKey, nil)
		if !wantVisible.Present {
			require.ErrorIs(t, gErr, kvstore.ErrNotFound)
		} else {
			require.NoError(t, gErr)
			require.Equal(t, wantVisible.Ver, int(gotMeta.Version))
			require.Equal(t, wantVisible.Val, kvDecodeVal(t, gotVal))
			require.Equal(t, wantVisible.Exp, kvDecodeExp(t, gotMeta.ExpiresAtMS, r.baseMS))
		}
	}

	st := map[string]any{
		"wal":             walRecs,
		"walCkpt":         walCkpt,
		"quorumCommit":    r.quorumCommit,
		"commitLSN":       commitLSN,
		"persistedCommit": persistedCommit,
		"fenced":          fenced,
		"lastLSN":         lastLSN,
		"overlay":         overlay,
		"engMem":          engMem,
		"engDisk":         engDisk,
		"snap":            r.snap,
		"snapPinActive":   snapPinActive,
		"installMarker":   marked,
		"needsCatchup":    needsCatchup,
	}
	if !sh.Runtime().Installing() {
		st["installPhase"] = "none"
	}
	r.observations = append(r.observations, kvPipelineObs{
		Action: action,
		State:  st,
	})
}

func (r *kvPipelineRecorder) observeBeginInstall(t *testing.T, sh *KVShard) {
	t.Helper()
	marked, err := sh.backend.HasInstallMarker()
	require.NoError(t, err)
	r.observations = append(r.observations, kvPipelineObs{
		Action: "BeginInstall",
		State: map[string]any{
			"fenced":        sh.IsFenced(),
			"snapPinActive": sh.Runtime().MinActivePinLSN() > 0,
			"installMarker": marked,
			"needsCatchup":  sh.NeedsCatchup(),
			"installPhase":  "wiped",
		},
	})
}

func (r *kvPipelineRecorder) observeQuarantineMarked(t *testing.T, backend KVSnapshotEngine, h *kvBackendHarness) {
	t.Helper()
	marked, err := backend.HasInstallMarker()
	require.NoError(t, err)
	engDisk := readKVSpecDurableEng(t, h, r.trackedKey, r.baseMS)
	r.observations = append(r.observations, kvPipelineObs{
		Action: "QuarantineStep1",
		State: map[string]any{
			"wal":             make([]kvSpecRec, 0),
			"walCkpt":         1,
			"quorumCommit":    0,
			"commitLSN":       0,
			"persistedCommit": 0,
			"fenced":          true,
			"engDisk":         engDisk,
			"snapPinActive":   false,
			"installMarker":   marked,
			"needsCatchup":    true,
			"installPhase":    "none",
		},
	})
}

func resolveEverystateBinary(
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

func lookupEverystateBinaryWith(
	t testing.TB,
	lookPath func(string) (string, error),
	stat func(string) (os.FileInfo, error),
	getenv func(string) string,
) string {
	t.Helper()
	path, required, err := resolveEverystateBinary(lookPath, stat, getenv)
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

func lookupEverystateBinary(t testing.TB) string {
	t.Helper()
	return lookupEverystateBinaryWith(t, exec.LookPath, os.Stat, os.Getenv)
}

func findKVPipelineEverystate(t *testing.T) string {
	t.Helper()
	return lookupEverystateBinary(t)
}

func kvPipelineSpecDir(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	return filepath.Join(filepath.Dir(file), "spec")
}

func writeKVPipelineTrace(t *testing.T, name string, obs []kvPipelineObs) string {
	t.Helper()
	dir := os.Getenv("STATESTORE_CONFORM_TRACE_DIR")
	if dir == "" {
		dir = t.TempDir()
	}
	var sb strings.Builder
	for _, o := range obs {
		b, err := json.Marshal(o)
		require.NoError(t, err)
		sb.Write(b)
		sb.WriteByte('\n')
	}
	tracePath := filepath.Join(dir, strings.ReplaceAll(name, "/", "_")+".jsonl")
	require.NoError(t, os.WriteFile(tracePath, []byte(sb.String()), 0o600))
	return tracePath
}

func runKVPipelineConform(t *testing.T, everystateBin, tracePath string) (string, error) {
	t.Helper()
	specDir := kvPipelineSpecDir(t)
	cmd := exec.Command(
		everystateBin,
		"conform",
		"-hidden", fmt.Sprint(kvConformHiddenSteps),
		"-config", filepath.Join(specDir, "KVPipeline_Conformance.cfg"),
		"-trace", tracePath,
		filepath.Join(specDir, "KVPipeline.tla"),
	)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func requireKVPipelineConform(t *testing.T, everystateBin, name string, obs []kvPipelineObs) {
	t.Helper()
	tracePath := writeKVPipelineTrace(t, name, obs)
	out, err := runKVPipelineConform(t, everystateBin, tracePath)
	if err != nil {
		traceBytes, _ := os.ReadFile(tracePath)
		t.Fatalf("everystate conform failed (%v):\n%s\ntrace (%s):\n%s",
			err, out, tracePath, string(traceBytes))
	}
	t.Logf("%s (%d observations): %s", name, len(obs), strings.TrimSpace(out))
}

// =============================================================================
// KVGroup Conformance Harness (OpenKVGroup / pebblepool / MemPool)
// =============================================================================

type kvGroupConformHarness struct {
	kind      kvBackendKind
	groupID   uint32
	clk       sys.Clock
	metaFS    *sim.SimFS
	pebbleFS  *vfs.MemFS
	pebbleDir string
	snapDir   string
	pool      *pebblepool.Pool
	memPool   *pebblepool.MemPool
}

func newKVGroupConformHarness(t *testing.T, kind kvBackendKind, groupID uint32, clk sys.Clock, seed uint64) *kvGroupConformHarness {
	t.Helper()
	h := &kvGroupConformHarness{
		kind:      kind,
		groupID:   groupID,
		clk:       clk,
		pebbleDir: "kvpool",
		snapDir:   fmt.Sprintf("shard-%d/kv", groupID),
	}
	switch kind {
	case kvBackendMem:
		h.metaFS = sim.NewSimFS(sim.NewRand(seed))
	case kvBackendPebble:
		h.pebbleFS = vfs.NewCrashableMem()
	default:
		t.Fatalf("unknown kv backend kind %q", kind)
	}
	return h
}

func (h *kvGroupConformHarness) openPool(t *testing.T, pfsOverride vfs.FS) (*pebblepool.DB, *pebblepool.MemDB) {
	t.Helper()
	switch h.kind {
	case kvBackendMem:
		if h.memPool != nil {
			_ = h.memPool.Close()
			h.memPool = nil
		}
		mp, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, h.clk)
		require.NoError(t, err)
		h.memPool = mp
		return nil, mp.DBForGroup(h.groupID)
	case kvBackendPebble:
		if h.pool != nil {
			_ = h.pool.Close()
			h.pool = nil
		}
		pfs := pfsOverride
		if pfs == nil {
			pfs = h.pebbleFS
		}
		pool, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:           h.pebbleDir,
			FS:            pfs,
			Class:         pebblepool.ClassKV,
			NumDBs:        1,
			MemTableBytes: 256 << 10,
			Clock:         h.clk,
		})
		require.NoError(t, err)
		h.pool = pool
		return pool.DBForGroup(h.groupID), nil
	default:
		t.Fatalf("unknown kv backend kind %q", h.kind)
		return nil, nil
	}
}

func (h *kvGroupConformHarness) closePool() error {
	var err error
	if h.pool != nil {
		err = h.pool.Close()
		h.pool = nil
	}
	if h.memPool != nil {
		if mErr := h.memPool.Close(); err == nil {
			err = mErr
		}
		h.memPool = nil
	}
	return err
}

func closeKVGroupAndHarness(t *testing.T, g *KVGroup, coord *wal.NodeWALCoordinator, h *kvGroupConformHarness) {
	t.Helper()
	if g != nil {
		_ = g.Close()
	}
	if h != nil {
		_ = h.closePool()
	}
	if coord != nil {
		_ = coord.Close()
	}
}

func openKVTestGroup(
	t *testing.T,
	clk *sim.SimClock,
	walFS *sim.SimFS,
	h *kvGroupConformHarness,
	mutateCfg func(*KVGroupConfig),
) (*KVGroup, *wal.NodeWALCoordinator) {
	t.Helper()
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	pdb, mdb := h.openPool(t, nil)
	cfg := KVGroupConfig{
		GroupID:     h.groupID,
		NodeID:      "n1",
		Clock:       clk,
		WALCoord:    coord,
		WAL:         w,
		PebbleDB:    pdb,
		MemDB:       mdb,
		PebbleFS:    h.pebbleFS,
		SnapshotDir: h.snapDir,
		MetaFS:      h.metaFS,
	}
	if mutateCfg != nil {
		mutateCfg(&cfg)
	}
	g, err := OpenKVGroup(cfg)
	require.NoError(t, err)
	return g, coord
}

func openKVConformGroup(
	t *testing.T,
	clk *sim.SimClock,
	walFS *sim.SimFS,
	h *kvGroupConformHarness,
	startFenced bool,
	traceSink func(TraceEvent),
) (*KVGroup, *wal.NodeWALCoordinator) {
	t.Helper()
	g, coord := openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
		c.CommitTracking = true
		c.DeferEngineApply = true
		c.StartFenced = startFenced
		c.TraceSink = traceSink
	})
	// Install a no-op replication hook without auto-committing so primary
	// Table writes stage into the WAL and overlay and then wait in
	// Runtime.Finish until the test drives AdvanceCommit (or Fence/cancel),
	// letting the test observe Stage, AdvanceCommit, PersistCommit,
	// ApplyPersisted, Flush, and ReclaimWAL as distinct steps.
	g.SetReplicationHook(idemRecordHook(func(_ context.Context, _ wal.Record) error {
		return nil
	}))
	return g, coord
}

type kvGroupTraceCounter struct {
	mu     sync.Mutex
	counts map[string]int
}

func newKVGroupTraceCounter() *kvGroupTraceCounter {
	return &kvGroupTraceCounter{counts: make(map[string]int)}
}

func (c *kvGroupTraceCounter) sink(ev TraceEvent) {
	if !strings.HasPrefix(ev.Action, "KV.") {
		return
	}
	c.mu.Lock()
	c.counts[ev.Action]++
	c.mu.Unlock()
}

func (c *kvGroupTraceCounter) count(action string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.counts[action]
}

func readKVGroupConformDurableEng(t *testing.T, h *kvGroupConformHarness, trackedKey kvstore.Key, baseMS int64) kvSpecEng {
	t.Helper()
	switch h.kind {
	case kvBackendMem:
		return readKVGroupDurableMemSpecEng(t, h.metaFS, h.groupID, trackedKey, baseMS)
	case kvBackendPebble:
		cloneFS := h.pebbleFS.CrashClone(vfs.CrashCloneCfg{UnsyncedDataPercent: 0})
		names, err := cloneFS.List(h.pebbleDir)
		if errors.Is(err, os.ErrNotExist) || len(names) == 0 {
			return kvEmptyEng()
		}
		require.NoError(t, err)
		pool, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:           h.pebbleDir,
			FS:            cloneFS,
			Class:         pebblepool.ClassKV,
			NumDBs:        1,
			MemTableBytes: 256 << 10,
			Clock:         h.clk,
		})
		require.NoError(t, err)
		defer func() { _ = pool.Close() }()
		db := pool.DBForGroup(h.groupID)
		gm, hasGM, err := db.ReadGroupMeta(h.groupID)
		require.NoError(t, err)
		var marker int
		if hasGM {
			marker = int(gm.AppliedGroupLSN)
		}
		res := kvSpecEng{Marker: marker}
		entries, err := db.ListPartitions(h.groupID)
		require.NoError(t, err)
		for _, ent := range entries {
			ph, err := db.OpenPartition(h.groupID, ent.PartitionID)
			require.NoError(t, err)
			eng, err := kvpool.New(ph)
			require.NoError(t, err)
			st := readKVSpecEng(t, eng, trackedKey, baseMS)
			_ = eng.Close()
			if st.Marker > res.Marker {
				res.Marker = st.Marker
			}
			if st.Entry.Present {
				res.Entry = st.Entry
				break
			}
		}
		return res
	default:
		t.Fatalf("unknown backend kind %q", h.kind)
		return kvEmptyEng()
	}
}

func readKVGroupConformPinnedSnap(
	t *testing.T,
	g *KVGroup,
	pinID uint64,
	files []SnapshotFile,
	trackedKey kvstore.Key,
	baseMS int64,
) kvSpecSnap {
	t.Helper()
	blobs := make(map[string][]byte, len(files))
	for _, f := range files {
		buf := make([]byte, f.Size)
		var off int64
		for off < f.Size {
			n, err := g.ReadSnapshotChunkForPin(pinID, f.Family, f.Name, off, buf[off:])
			if err != nil && !errors.Is(err, io.EOF) {
				t.Fatalf("ReadSnapshotChunkForPin(%d, %s, %d): %v", pinID, f.Name, off, err)
			}
			off += int64(n)
			if errors.Is(err, io.EOF) {
				break
			}
		}
		require.Equal(t, f.Size, off)
		blobs[f.Name] = buf
	}
	manBlob, ok := blobs[kvGroupSnapManifestName]
	require.True(t, ok, "missing %s in pinned KVGroup snapshot", kvGroupSnapManifestName)
	man, err := partgroup.DecodeGroupManifest(manBlob)
	require.NoError(t, err)

	mp, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, nil)
	require.NoError(t, err)
	defer func() { _ = mp.Close() }()
	db := mp.DBForGroup(g.GroupID())
	for _, pr := range man.Parts {
		it := &kvStreamEntryIterator{Data: blobs[pr.FileName]}
		_, err := pebblepool.ImportMemPartition(context.Background(), db, g.GroupID(), pr.PartID, pr.Meta, it)
		require.NoError(t, err)
	}
	var entry kvSpecEntry
	for _, pr := range man.Parts {
		ph, err := db.OpenPartition(g.GroupID(), pr.PartID)
		require.NoError(t, err)
		eng, err := kvpool.NewMem(ph)
		require.NoError(t, err)
		st := readKVSpecEng(t, eng, trackedKey, baseMS)
		_ = eng.Close()
		if st.Entry.Present {
			entry = st.Entry
			break
		}
	}
	return kvSpecSnap{Valid: true, LSN: int(man.SnapLSN), Entry: entry}
}

func (r *kvPipelineRecorder) observeGroup(
	t *testing.T,
	ctx context.Context,
	g *KVGroup,
	coord *wal.NodeWALCoordinator,
	h *kvGroupConformHarness,
	action string,
) {
	t.Helper()
	w := coord.WAL()
	walRecs := r.readWAL(t, w)
	walCkpt := int(max(uint64(1), w.Checkpoint(r.shardID)))
	commitLSN := int(g.CommittedLSN())
	persistedCommit := int(w.PersistedCommittedLSN(r.shardID))
	fenced := g.IsFenced()
	lastLSN := int(g.rt.StagedLSN())
	engMem := readKVGroupSpecEng(t, g, r.trackedKey, r.baseMS)
	engDisk := readKVGroupConformDurableEng(t, h, r.trackedKey, r.baseMS)

	marked, err := g.HasInstallMarker()
	require.NoError(t, err)
	needsCatchup := g.NeedsCatchup()
	snapPinActive := g.Runtime().MinActivePinLSN() > 0

	overlay := kvEmptyOverlay()
	overlayBytes := g.OverlayBytes()
	if overlayBytes > 0 {
		require.Less(t, engMem.Marker, len(walRecs), "non-empty overlay with no WAL records above engMem.marker")
		for i := engMem.Marker + 1; i <= len(walRecs) && i <= kvConformMaxLSN; i++ {
			overlay[i-1] = walRecs[i-1]
		}
	}

	// When the group is usable, unfenced, and all WAL records are committed,
	// cross-check Table.Get against Fold(overlay, engMem.entry) so overlay reads
	// are verified on the live Go table as well as in TLA+.
	if !fenced && !needsCatchup && commitLSN == len(walRecs) {
		wantVisible := kvEvalVisible(engMem.Entry, overlay)
		gotMeta, gotVal, gErr := g.Table().Get(ctx, r.trackedKey, nil)
		if !wantVisible.Present {
			require.ErrorIs(t, gErr, kvstore.ErrNotFound)
		} else {
			require.NoError(t, gErr)
			require.Equal(t, wantVisible.Ver, int(gotMeta.Version))
			require.Equal(t, wantVisible.Val, kvDecodeVal(t, gotVal))
			require.Equal(t, wantVisible.Exp, kvDecodeExp(t, gotMeta.ExpiresAtMS, r.baseMS))
		}
	}

	st := map[string]any{
		"wal":             walRecs,
		"walCkpt":         walCkpt,
		"quorumCommit":    r.quorumCommit,
		"commitLSN":       commitLSN,
		"persistedCommit": persistedCommit,
		"fenced":          fenced,
		"lastLSN":         lastLSN,
		"overlay":         overlay,
		"engMem":          engMem,
		"engDisk":         engDisk,
		"snap":            r.snap,
		"snapPinActive":   snapPinActive,
		"installMarker":   marked,
		"needsCatchup":    needsCatchup,
	}
	if !g.Runtime().Installing() {
		st["installPhase"] = "none"
	}
	r.observations = append(r.observations, kvPipelineObs{
		Action: action,
		State:  st,
	})
}

func (r *kvPipelineRecorder) observeGroupBeginInstall(t *testing.T, g *KVGroup) {
	t.Helper()
	marked, err := g.HasInstallMarker()
	require.NoError(t, err)
	r.observations = append(r.observations, kvPipelineObs{
		Action: "BeginInstall",
		State: map[string]any{
			"fenced":        g.IsFenced(),
			"snapPinActive": g.Runtime().MinActivePinLSN() > 0,
			"installMarker": marked,
			"needsCatchup":  g.NeedsCatchup(),
			"installPhase":  "wiped",
		},
	})
}

func (r *kvPipelineRecorder) observeGroupQuarantineMarked(t *testing.T, h *kvGroupConformHarness) {
	t.Helper()
	var (
		marked bool
		err    error
	)
	switch h.kind {
	case kvBackendMem:
		marked, err = installmarker.Has(h.metaFS)
	case kvBackendPebble:
		mgr, mgrErr := pebblesnap.NewManager(h.snapDir, h.pebbleFS)
		require.NoError(t, mgrErr)
		marked, err = mgr.HasInstallMarker()
		require.NoError(t, mgr.Close())
	default:
		t.Fatalf("unknown backend kind %v", h.kind)
	}
	require.NoError(t, err)
	require.True(t, marked, "install.inprogress marker must be durably written before QuarantineLocal crash")
	engDisk := readKVGroupConformDurableEng(t, h, r.trackedKey, r.baseMS)
	r.observations = append(r.observations, kvPipelineObs{
		Action: "QuarantineStep1",
		State: map[string]any{
			"wal":             make([]kvSpecRec, 0),
			"walCkpt":         1,
			"quorumCommit":    0,
			"commitLSN":       0,
			"persistedCommit": 0,
			"fenced":          true,
			"engDisk":         engDisk,
			"snapPinActive":   false,
			"installMarker":   marked,
			"needsCatchup":    true,
			"installPhase":    "none",
		},
	})
}

// stageKVGroupOp launches a primary KV write on *KVGroup asynchronously and
// waits until its WAL record is durable (and staged in the overlay).
func stageKVGroupOp[T any](
	t *testing.T,
	ctx context.Context,
	g *KVGroup,
	op func(opCtx context.Context) (T, error),
) *kvPendingStage[T] {
	t.Helper()
	prevDurable := g.DurableLSN()
	opCtx, cancel := context.WithCancel(ctx)
	done := make(chan kvStageResult[T], 1)
	go func() {
		v, err := op(opCtx)
		done <- kvStageResult[T]{val: v, err: err}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for g.DurableLSN() <= prevDurable {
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
		lsn:    g.DurableLSN(),
		cancel: cancel,
		done:   done,
	}
}

func stageKVGroupOpErr(
	t *testing.T,
	ctx context.Context,
	g *KVGroup,
	op func(opCtx context.Context) error,
) *kvPendingStage[struct{}] {
	t.Helper()
	return stageKVGroupOp(t, ctx, g, func(opCtx context.Context) (struct{}, error) {
		return struct{}{}, op(opCtx)
	})
}

// crashKVGroup simulates an abrupt power loss that drops any unflushed engine
// memtable state before closing the live KVGroup and pebblepool/MemPool handles.
func crashKVGroup(t *testing.T, g *KVGroup, coord *wal.NodeWALCoordinator, walFS *sim.SimFS, h *kvGroupConformHarness) {
	t.Helper()
	if h.kind == kvBackendPebble {
		crashedFS := h.pebbleFS.CrashClone(vfs.CrashCloneCfg{UnsyncedDataPercent: 0})
		require.NoError(t, g.Close())
		require.NoError(t, h.closePool())
		require.NoError(t, coord.Close())
		h.pebbleFS = crashedFS
	} else {
		require.NoError(t, g.Close())
		require.NoError(t, h.closePool())
		require.NoError(t, coord.Close())
		h.metaFS.Crash(sim.PowerLossDropAll)
	}
	walFS.Crash(sim.PowerLossDropAll)
}

// installEmptyKVGroupSnapshot performs a full FileSnapshotStore transfer of a
// valid LSN-0 snapshot from a fresh source KVGroup of the same backend kind.
func installEmptyKVGroupSnapshot(t *testing.T, clk *sim.SimClock, kind kvBackendKind, seed uint64, dst *KVGroup, onWiped func()) {
	t.Helper()
	srcH := newKVGroupConformHarness(t, kind, kvTestShard, clk, seed)
	src, srcCoord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(seed+1)), srcH, nil)
	defer closeKVGroupAndHarness(t, src, srcCoord, srcH)

	pinID, pinnedLSN, files, unpin, err := src.PinSnapshotWithHandle(0)
	require.NoError(t, err)
	require.Zero(t, pinnedLSN)
	defer unpin()
	require.NotEmpty(t, files)

	require.NoError(t, dst.WipeForInstall())
	if onWiped != nil {
		onWiped()
	}

	buf := make([]byte, 4096)
	for _, f := range files {
		if f.Size == 0 {
			require.NoError(t, dst.FinalizeSnapshotFile(f.Family, f.Name, f.Checksum))
			continue
		}
		for off := int64(0); off < f.Size; {
			n, rErr := src.ReadSnapshotChunkForPin(pinID, f.Family, f.Name, off, buf)
			if rErr != nil && !errors.Is(rErr, io.EOF) {
				t.Fatalf("ReadSnapshotChunkForPin(%d, %s, %d): %v", pinID, f.Name, off, rErr)
			}
			if n > 0 {
				require.NoError(t, dst.WriteSnapshotChunk(f.Family, f.Name, off, buf[:n]))
				off += int64(n)
			}
			if errors.Is(rErr, io.EOF) {
				break
			}
		}
		require.NoError(t, dst.FinalizeSnapshotFile(f.Family, f.Name, f.Checksum))
	}
	require.NoError(t, dst.ResetFromSnapshot(0, 0, 0))
	dst.Unfence(0)
}

// failMemSnapRemoveFS wraps SimFS so WriteInstallMarker succeeds while
// removeMemGroupSnap fails during QuarantineLocal, simulating a crash between
// writing install.inprogress and clearing durable local engine state.
type failMemSnapRemoveFS struct {
	*sim.SimFS
}

func (f failMemSnapRemoveFS) Remove(name string) error {
	if name == kvGroupMemSnapName {
		return errors.New("injected crash before memsnap quarantine removal")
	}
	return f.SimFS.Remove(name)
}

// failFlushPebbleFS wraps a Pebble vfs.FS so DB open & read succeed, then
// armed .sst file creation fails during QuarantineLocal's FlushContext after
// WriteInstallMarker has already persisted install.inprogress.
type failFlushPebbleFS struct {
	vfs.FS
	failCreate atomic.Bool
}

func (f *failFlushPebbleFS) Create(name string, category vfs.DiskWriteCategory) (vfs.File, error) {
	if f.failCreate.Load() && strings.HasSuffix(name, ".sst") {
		return nil, errors.New("injected crash during pebble quarantine flush")
	}
	return f.FS.Create(name, category)
}

func openKVConformShard(
	t *testing.T,
	clk *sim.SimClock,
	walFS *sim.SimFS,
	h *kvBackendHarness,
	startFenced bool,
) (*KVShard, *wal.NodeWALCoordinator) {
	t.Helper()
	sh, coord := openKVTestShard(t, clk, walFS, h.newBackend(t), func(c *KVShardConfig) {
		c.CommitTracking = true
		c.DeferEngineApply = true
		c.StartFenced = startFenced
	})
	// Install a no-op replication hook without auto-committing so primary
	// Table writes stage into the WAL and overlay and then wait in
	// Runtime.Finish until the test drives AdvanceCommit (or Fence/cancel),
	// letting the test observe Stage, AdvanceCommit, PersistCommit,
	// ApplyPersisted, Flush, and ReclaimWAL as distinct steps.
	sh.SetReplicationHook(idemRecordHook(func(_ context.Context, _ wal.Record) error {
		return nil
	}))
	return sh, coord
}

type kvStageResult[T any] struct {
	val T
	err error
}

// kvPendingStage represents an in-flight primary KV write that has durably
// staged into the WAL and overlay and is awaiting quorum commit in Finish.
type kvPendingStage[T any] struct {
	lsn    uint64
	cancel context.CancelFunc
	done   chan kvStageResult[T]
}

// stageKVOp launches a primary KV write asynchronously and waits until its WAL
// record is durable (at which point it is also staged in the overlay), without
// advancing CommittedLSN. Callers then either advance commit and call
// waitCommitted, or fence/cancel and call waitUncommittedErr/cancelAndWaitUncommitted.
func stageKVOp[T any](
	t *testing.T,
	ctx context.Context,
	sh *KVShard,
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
			t.Fatalf("stageKVOp failed before WAL durability: %v", res.err)
		default:
			if time.Now().After(deadline) {
				cancel()
				t.Fatalf("stageKVOp timed out waiting for DurableLSN > %d", prevDurable)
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

func stageKVOpErr(
	t *testing.T,
	ctx context.Context,
	sh *KVShard,
	op func(opCtx context.Context) error,
) *kvPendingStage[struct{}] {
	t.Helper()
	return stageKVOp(t, ctx, sh, func(opCtx context.Context) (struct{}, error) {
		return struct{}{}, op(opCtx)
	})
}

func (p *kvPendingStage[T]) waitCommitted(t *testing.T) T {
	t.Helper()
	defer p.cancel()
	select {
	case res := <-p.done:
		require.NoError(t, res.err)
		return res.val
	case <-time.After(5 * time.Second):
		p.cancel()
		t.Fatalf("pending staged LSN %d did not complete after commit", p.lsn)
		var zero T
		return zero
	}
}

func (p *kvPendingStage[T]) cancelAndWaitUncommitted(t *testing.T) {
	t.Helper()
	p.cancel()
	p.waitUncommittedErr(t)
}

func (p *kvPendingStage[T]) waitUncommittedErr(t *testing.T) {
	t.Helper()
	defer p.cancel()
	select {
	case res := <-p.done:
		require.ErrorIs(t, res.err, engine.ErrMutationOutcomeUnknown)
	case <-time.After(5 * time.Second):
		p.cancel()
		t.Fatalf("pending staged LSN %d did not return ErrMutationOutcomeUnknown", p.lsn)
	}
}

// crashKVShard simulates an abrupt power loss that drops any unflushed engine
// memtable state before closing the live handles.
func crashKVShard(t *testing.T, sh *KVShard, coord *wal.NodeWALCoordinator, walFS *sim.SimFS, h *kvBackendHarness) {
	t.Helper()
	if h.kind == kvBackendPebble {
		memFS, ok := h.pebbleFS.(*vfs.MemFS)
		require.True(t, ok)
		crashedFS := memFS.CrashClone(vfs.CrashCloneCfg{UnsyncedDataPercent: 0})
		require.NoError(t, sh.Close())
		require.NoError(t, coord.Close())
		h.pebbleFS = crashedFS
	} else {
		require.NoError(t, sh.Close())
		require.NoError(t, coord.Close())
		h.crashDropUnsynced()
	}
	walFS.Crash(sim.PowerLossDropAll)
}

// installEmptySnapshot performs a full FileSnapshotStore transfer of a valid
// LSN-0 snapshot from a fresh source shard of the same backend kind into dst.
func installEmptySnapshot(t *testing.T, clk *sim.SimClock, kind kvBackendKind, seed uint64, dst *KVShard, onWiped func()) {
	t.Helper()
	srcH := newKVBackendHarness(t, kind, seed)
	src, srcCoord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(seed+1)), srcH.newBackend(t), nil)
	defer func() {
		_ = src.Close()
		_ = srcCoord.Close()
	}()

	pinID, pinnedLSN, files, unpin, err := src.PinSnapshotWithHandle(0)
	require.NoError(t, err)
	require.Zero(t, pinnedLSN)
	defer unpin()
	require.NotEmpty(t, files)

	require.NoError(t, dst.WipeForInstall())
	if onWiped != nil {
		onWiped()
	}

	buf := make([]byte, 4096)
	for _, f := range files {
		if f.Size == 0 {
			require.NoError(t, dst.FinalizeSnapshotFile(f.Family, f.Name, f.Checksum))
			continue
		}
		for off := int64(0); off < f.Size; {
			n, rErr := src.ReadSnapshotChunkForPin(pinID, f.Family, f.Name, off, buf)
			if rErr != nil && !errors.Is(rErr, io.EOF) {
				t.Fatalf("ReadSnapshotChunkForPin(%d, %s, %d): %v", pinID, f.Name, off, rErr)
			}
			if n > 0 {
				require.NoError(t, dst.WriteSnapshotChunk(f.Family, f.Name, off, buf[:n]))
				off += int64(n)
			}
			if errors.Is(rErr, io.EOF) {
				break
			}
		}
		require.NoError(t, dst.FinalizeSnapshotFile(f.Family, f.Name, f.Checksum))
	}
	require.NoError(t, dst.ResetFromSnapshot(0, 0, 0))
	dst.Unfence(0)
}

func recordStageCommitPersistApplyDrop(t *testing.T, kind kvBackendKind, seed uint64) []kvPipelineObs {
	t.Helper()
	ctx := context.Background()
	baseTime := time.Unix(kvConformBaseUnix, 0)
	baseMS := baseTime.UnixMilli()
	clk := sim.NewSimClock(baseTime)
	walFS := sim.NewSimFS(sim.NewRand(seed))
	h := newKVGroupConformHarness(t, kind, kvTestShard, clk, seed+1)
	traceCtr := newKVGroupTraceCounter()

	sh, coord := openKVConformGroup(t, clk, walFS, h, false, traceCtr.sink)
	defer closeKVGroupAndHarness(t, sh, coord, h)

	trackedKey := kvTestKey(t, kvstore.KindValue, "ns", "tracked")
	otherKey := kvTestKey(t, kvstore.KindValue, "ns", "other")
	rec := newKVPipelineRecorder(kvTestShard, trackedKey, baseMS)

	// Initial empty state.
	rec.observeGroup(t, ctx, sh, coord, h, "")

	// LSN 1: Put(K) -> AdvanceCommit(1).
	p1 := stageKVGroupOp(t, ctx, sh, func(opCtx context.Context) (kvstore.Meta, error) {
		return sh.Table().Set(opCtx, kvstore.SetReq{
			Key:   trackedKey,
			Value: kvEncodeVal(1, ""),
			TTL:   kvEncodeTTL(1),
		})
	})
	rec.observeGroup(t, ctx, sh, coord, h, "StagePut")

	rec.quorumCommit = 1
	sh.SetCommittedLSN(1)
	m1 := p1.waitCommitted(t)
	require.Equal(t, uint64(1), m1.Version)
	rec.observeGroup(t, ctx, sh, coord, h, "AdvanceCommit")

	// LSN 2: Extend(K) resolved directly from uncommitted-to-engine overlay -> AdvanceCommit(2).
	p2 := stageKVGroupOpErr(t, ctx, sh, func(opCtx context.Context) error {
		return sh.Table().Extend(opCtx, trackedKey, baseMS+kvEncodeTTL(2).Milliseconds())
	})
	rec.observeGroup(t, ctx, sh, coord, h, "StageMeta")

	rec.quorumCommit = 2
	sh.SetCommittedLSN(2)
	p2.waitCommitted(t)
	rec.observeGroup(t, ctx, sh, coord, h, "AdvanceCommit")

	// PersistCommittedLSN(2) -> ApplyPersisted(2) -> explicit FlushEngine.
	require.NoError(t, coord.WAL().PersistCommittedLSN(kvTestShard, 2))
	rec.observeGroup(t, ctx, sh, coord, h, "PersistCommit")

	require.NoError(t, sh.ApplyPersisted(2))
	require.Equal(t, uint64(2), sh.EngineAppliedLSN())
	require.Zero(t, sh.OverlayBytes())
	rec.observeGroup(t, ctx, sh, coord, h, "DropApplied")

	flushedLSN, err := sh.flushDBContext(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(2), flushedLSN)
	rec.observeGroup(t, ctx, sh, coord, h, "FlushEngine")

	// LSN 3: Put(K) overwrite -> AdvanceCommit(3).
	p3 := stageKVGroupOp(t, ctx, sh, func(opCtx context.Context) (kvstore.Meta, error) {
		return sh.Table().Set(opCtx, kvstore.SetReq{
			Key:   trackedKey,
			Value: kvEncodeVal(3, ""),
			TTL:   kvEncodeTTL(3),
		})
	})
	rec.observeGroup(t, ctx, sh, coord, h, "StagePut")

	rec.quorumCommit = 3
	sh.SetCommittedLSN(3)
	m3 := p3.waitCommitted(t)
	require.Equal(t, uint64(2), m3.Version)
	rec.observeGroup(t, ctx, sh, coord, h, "AdvanceCommit")

	// LSN 4: Delete(K) -> AdvanceCommit(4).
	p4 := stageKVGroupOpErr(t, ctx, sh, func(opCtx context.Context) error {
		return sh.Table().Delete(opCtx, kvstore.DeleteReq{Key: trackedKey})
	})
	rec.observeGroup(t, ctx, sh, coord, h, "StageDel")

	rec.quorumCommit = 4
	sh.SetCommittedLSN(4)
	p4.waitCommitted(t)
	rec.observeGroup(t, ctx, sh, coord, h, "AdvanceCommit")

	// LSN 5: Put(K) recreate after delete; version must strictly exceed previous.
	p5 := stageKVGroupOp(t, ctx, sh, func(opCtx context.Context) (kvstore.Meta, error) {
		return sh.Table().Set(opCtx, kvstore.SetReq{
			Key:   trackedKey,
			Value: kvEncodeVal(5, ""),
			TTL:   kvEncodeTTL(5),
		})
	})
	rec.observeGroup(t, ctx, sh, coord, h, "StagePut")

	rec.quorumCommit = 5
	sh.SetCommittedLSN(5)
	m5 := p5.waitCommitted(t)
	require.Greater(t, m5.Version, m3.Version, "recreated key version must strictly exceed prior version")
	rec.observeGroup(t, ctx, sh, coord, h, "AdvanceCommit")

	// LSN 6: Write to another key ("Other") -> AdvanceCommit(6).
	p6 := stageKVGroupOp(t, ctx, sh, func(opCtx context.Context) (kvstore.Meta, error) {
		return sh.Table().Set(opCtx, kvstore.SetReq{
			Key:   otherKey,
			Value: []byte("other-val"),
			TTL:   time.Hour,
		})
	})
	rec.observeGroup(t, ctx, sh, coord, h, "StageOther")

	rec.quorumCommit = 6
	sh.SetCommittedLSN(6)
	p6.waitCommitted(t)
	rec.observeGroup(t, ctx, sh, coord, h, "AdvanceCommit")

	// PersistCommittedAll -> ApplyPersisted(6) -> ReclaimWAL (flushes engDisk & advances walCkpt to 7).
	require.NoError(t, coord.WAL().PersistCommittedAll())
	require.Equal(t, uint64(6), coord.WAL().PersistedCommittedLSN(kvTestShard))
	rec.observeGroup(t, ctx, sh, coord, h, "PersistCommit")

	require.NoError(t, sh.ApplyPersisted(6))
	require.Equal(t, uint64(6), sh.EngineAppliedLSN())
	require.Zero(t, sh.OverlayBytes())
	rec.observeGroup(t, ctx, sh, coord, h, "DropApplied")

	require.NoError(t, sh.ReclaimWAL())
	_, err = coord.Reclaim(0)
	require.NoError(t, err)
	require.Equal(t, uint64(7), coord.WAL().Checkpoint(kvTestShard))
	rec.observeGroup(t, ctx, sh, coord, h, "FinishReclaim")

	// Verify KVGroup emitted expected KV.* trace events and wrote RecPartitionBatch.
	require.GreaterOrEqual(t, traceCtr.count("KV.Open"), 1)
	require.GreaterOrEqual(t, traceCtr.count("KV.Stage"), 6)
	require.GreaterOrEqual(t, traceCtr.count("KV.AdvanceCommit"), 6)
	require.GreaterOrEqual(t, traceCtr.count("KV.FinishApply"), 2)
	require.GreaterOrEqual(t, traceCtr.count("KV.FinishReclaim"), 1)

	return rec.observations
}

// generateKVConformPrimaryRecords runs ops on a fresh primary KVGroup starting
// at LSN 1 and returns cloned RecPartitionBatch records for follower replication tests.
func generateKVConformPrimaryRecords(
	t *testing.T,
	baseTime time.Time,
	kind kvBackendKind,
	seed uint64,
	ops func(ctx context.Context, tbl *kvengine.Table),
) []wal.Record {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(baseTime)
	h := newKVGroupConformHarness(t, kind, kvTestShard, clk, seed)
	sh, coord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(seed+1)), h, nil)
	defer closeKVGroupAndHarness(t, sh, coord, h)
	var recs []wal.Record
	sh.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
		require.Equal(t, wal.RecPartitionBatch, rec.Type, "KVGroup must emit RecPartitionBatch WAL records")
		recs = append(recs, cloneWALRecord(rec))
		return nil
	}))
	ops(ctx, sh.Table())
	return recs
}

func TestKVPipelineEverystateConform(t *testing.T) {
	everystateBin := findKVPipelineEverystate(t)

	t.Run("StageCommitPersistApplyDrop", func(t *testing.T) {
		forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
			obs := recordStageCommitPersistApplyDrop(t, kind, 9100)
			requireKVPipelineConform(t, everystateBin, "stage_commit_persist_apply_drop_"+string(kind), obs)
		})
	})

	t.Run("ExportSnapshot_And_Restart", func(t *testing.T) {
		forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
			ctx := context.Background()
			baseTime := time.Unix(kvConformBaseUnix, 0)
			baseMS := baseTime.UnixMilli()
			clk := sim.NewSimClock(baseTime)
			walFS := sim.NewSimFS(sim.NewRand(9200))
			h := newKVGroupConformHarness(t, kind, kvTestShard, clk, 9201)
			traceCtr := newKVGroupTraceCounter()

			sh, coord := openKVConformGroup(t, clk, walFS, h, false, traceCtr.sink)
			trackedKey := kvTestKey(t, kvstore.KindValue, "ns", "tracked")
			rec := newKVPipelineRecorder(kvTestShard, trackedKey, baseMS)
			rec.observeGroup(t, ctx, sh, coord, h, "")

			// Put(1) -> Commit -> Persist -> Apply.
			p1 := stageKVGroupOp(t, ctx, sh, func(opCtx context.Context) (kvstore.Meta, error) {
				return sh.Table().Set(opCtx, kvstore.SetReq{
					Key:   trackedKey,
					Value: kvEncodeVal(1, ""),
					TTL:   kvEncodeTTL(1),
				})
			})
			rec.observeGroup(t, ctx, sh, coord, h, "StagePut")

			rec.quorumCommit = 1
			sh.SetCommittedLSN(1)
			p1.waitCommitted(t)
			rec.observeGroup(t, ctx, sh, coord, h, "AdvanceCommit")

			require.NoError(t, coord.WAL().PersistCommittedLSN(kvTestShard, 1))
			rec.observeGroup(t, ctx, sh, coord, h, "PersistCommit")

			require.NoError(t, sh.ApplyPersisted(1))
			rec.observeGroup(t, ctx, sh, coord, h, "DropApplied")

			// Export snapshot via FlushForSnapshot + PinSnapshotWithHandle.
			require.NoError(t, sh.FlushForSnapshot(ctx, 1, 0))
			pinID, pinnedLSN, files, unpin, err := sh.PinSnapshotWithHandle(1)
			require.NoError(t, err)
			require.Equal(t, uint64(1), pinnedLSN)
			rec.snap = readKVGroupConformPinnedSnap(t, sh, pinID, files, trackedKey, baseMS)
			require.Equal(t, 1, rec.snap.LSN)
			require.True(t, rec.snap.Entry.Present)
			rec.observeGroup(t, ctx, sh, coord, h, "ExportSnapshot")
			unpin()
			rec.observeGroup(t, ctx, sh, coord, h, "UnpinSnapshot")

			// Stage Put(2) uncommitted in WAL + overlay, then crash and reopen.
			p2 := stageKVGroupOp(t, ctx, sh, func(opCtx context.Context) (kvstore.Meta, error) {
				return sh.Table().Set(opCtx, kvstore.SetReq{
					Key:   trackedKey,
					Value: kvEncodeVal(2, ""),
					TTL:   kvEncodeTTL(2),
				})
			})
			rec.observeGroup(t, ctx, sh, coord, h, "StagePut")
			p2.cancelAndWaitUncommitted(t)

			crashKVGroup(t, sh, coord, walFS, h)

			sh2, coord2 := openKVConformGroup(t, clk, walFS, h, true, traceCtr.sink)
			defer closeKVGroupAndHarness(t, sh2, coord2, h)
			require.Equal(t, uint64(1), sh2.CommittedLSN())
			require.Equal(t, uint64(1), sh2.EngineAppliedLSN())
			require.Positive(t, sh2.OverlayBytes(), "uncommitted LSN 2 must be preserved in overlay after crash")
			rec.observeGroup(t, ctx, sh2, coord2, h, "CrashAndRecover")

			// Unfence and commit + persist + apply LSN 2, then verify visible value.
			sh2.Unfence(0)
			rec.observeGroup(t, ctx, sh2, coord2, h, "UnfenceStore")

			rec.quorumCommit = 2
			sh2.SetCommittedLSN(2)
			rec.observeGroup(t, ctx, sh2, coord2, h, "AdvanceCommit")

			require.NoError(t, coord2.WAL().PersistCommittedLSN(kvTestShard, 2))
			rec.observeGroup(t, ctx, sh2, coord2, h, "PersistCommit")

			require.NoError(t, sh2.ApplyPersisted(2))
			rec.observeGroup(t, ctx, sh2, coord2, h, "DropApplied")

			require.GreaterOrEqual(t, traceCtr.count("KV.ExportSnapshot"), 1)
			require.GreaterOrEqual(t, traceCtr.count("KV.FlushEngine"), 1)
			require.GreaterOrEqual(t, traceCtr.count("KV.Unfence"), 1)

			requireKVPipelineConform(t, everystateBin, "export_snapshot_and_restart_"+string(kind), rec.observations)
		})
	})

	t.Run("Fence_TruncateOverlay", func(t *testing.T) {
		forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
			ctx := context.Background()
			baseTime := time.Unix(kvConformBaseUnix, 0)
			baseMS := baseTime.UnixMilli()
			clk := sim.NewSimClock(baseTime)
			walFS := sim.NewSimFS(sim.NewRand(9300))
			h := newKVGroupConformHarness(t, kind, kvTestShard, clk, 9301)
			traceCtr := newKVGroupTraceCounter()

			sh, coord := openKVConformGroup(t, clk, walFS, h, false, traceCtr.sink)
			defer closeKVGroupAndHarness(t, sh, coord, h)
			trackedKey := kvTestKey(t, kvstore.KindValue, "ns", "tracked")
			rec := newKVPipelineRecorder(kvTestShard, trackedKey, baseMS)
			rec.observeGroup(t, ctx, sh, coord, h, "")

			// Put(1) -> Commit -> Persist -> Apply.
			p1 := stageKVGroupOp(t, ctx, sh, func(opCtx context.Context) (kvstore.Meta, error) {
				return sh.Table().Set(opCtx, kvstore.SetReq{
					Key:   trackedKey,
					Value: kvEncodeVal(1, "committed"),
					TTL:   kvEncodeTTL(1),
				})
			})
			rec.observeGroup(t, ctx, sh, coord, h, "StagePut")

			rec.quorumCommit = 1
			sh.SetCommittedLSN(1)
			p1.waitCommitted(t)
			rec.observeGroup(t, ctx, sh, coord, h, "AdvanceCommit")

			require.NoError(t, coord.WAL().PersistCommittedLSN(kvTestShard, 1))
			rec.observeGroup(t, ctx, sh, coord, h, "PersistCommit")

			require.NoError(t, sh.ApplyPersisted(1))
			rec.observeGroup(t, ctx, sh, coord, h, "DropApplied")

			var anchor wal.Record
			require.NoError(t, coord.WAL().ReplayShardRange(kvTestShard, 1, 1, func(r wal.Record) error {
				anchor = r
				return nil
			}))
			require.Equal(t, uint64(1), anchor.LSN)

			// Put(2) uncommitted in WAL + overlay.
			p2 := stageKVGroupOp(t, ctx, sh, func(opCtx context.Context) (kvstore.Meta, error) {
				return sh.Table().Set(opCtx, kvstore.SetReq{
					Key:   trackedKey,
					Value: kvEncodeVal(2, "diverged"),
					TTL:   kvEncodeTTL(2),
				})
			})
			require.Positive(t, sh.OverlayBytes())
			rec.observeGroup(t, ctx, sh, coord, h, "StagePut")

			// Fence -> verify writes are rejected -> TruncateWAL(1) + RebuildFromWAL(1):
			// overlay drops LSN 2, engine stays at 1.
			_, _, _, err := sh.Fence()
			require.NoError(t, err)
			p2.waitUncommittedErr(t)
			_, err = sh.Table().Set(ctx, kvstore.SetReq{
				Key:   trackedKey,
				Value: kvEncodeVal(3, "fenced"),
				TTL:   kvEncodeTTL(3),
			})
			require.ErrorIs(t, err, engine.ErrFenced)
			rec.observeGroup(t, ctx, sh, coord, h, "FenceStore")

			require.NoError(t, sh.TruncateWAL(anchor.Term, 1, anchor.PrefixHash))
			require.NoError(t, sh.RebuildFromWAL(1))
			require.Zero(t, sh.OverlayBytes(), "overlay must drop truncated LSN 2")
			require.Equal(t, uint64(1), sh.EngineAppliedLSN())
			rec.observeGroup(t, ctx, sh, coord, h, "TruncateOverlay")

			// Unfence and confirm reads still see committed LSN 1, then write a new LSN 2.
			sh.Unfence(anchor.Term)
			rec.observeGroup(t, ctx, sh, coord, h, "UnfenceStore")

			_, gotVal, err := sh.Table().Get(ctx, trackedKey, nil)
			require.NoError(t, err)
			require.Equal(t, kvEncodeVal(1, "committed"), gotVal)

			p2Repl := stageKVGroupOp(t, ctx, sh, func(opCtx context.Context) (kvstore.Meta, error) {
				return sh.Table().Set(opCtx, kvstore.SetReq{
					Key:   trackedKey,
					Value: kvEncodeVal(2, "replacement"),
					TTL:   kvEncodeTTL(2),
				})
			})
			rec.observeGroup(t, ctx, sh, coord, h, "StagePut")

			rec.quorumCommit = 2
			sh.SetCommittedLSN(2)
			p2Repl.waitCommitted(t)
			rec.observeGroup(t, ctx, sh, coord, h, "AdvanceCommit")

			require.NoError(t, coord.WAL().PersistCommittedLSN(kvTestShard, 2))
			rec.observeGroup(t, ctx, sh, coord, h, "PersistCommit")

			require.NoError(t, sh.ApplyPersisted(2))
			rec.observeGroup(t, ctx, sh, coord, h, "DropApplied")

			_, gotVal, err = sh.Table().Get(ctx, trackedKey, nil)
			require.NoError(t, err)
			require.Equal(t, kvEncodeVal(2, "replacement"), gotVal)

			require.GreaterOrEqual(t, traceCtr.count("KV.Fence"), 1)
			require.GreaterOrEqual(t, traceCtr.count("KV.TruncateWAL"), 1)
			require.GreaterOrEqual(t, traceCtr.count("KV.TruncateOverlay"), 1)
			require.GreaterOrEqual(t, traceCtr.count("KV.Unfence"), 1)

			requireKVPipelineConform(t, everystateBin, "fence_truncate_overlay_"+string(kind), rec.observations)
		})
	})

	t.Run("Quarantine_DoubleCrash_CatchupRestore", func(t *testing.T) {
		forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
			ctx := context.Background()
			baseTime := time.Unix(kvConformBaseUnix, 0)
			baseMS := baseTime.UnixMilli()
			clk := sim.NewSimClock(baseTime)
			walFS := sim.NewSimFS(sim.NewRand(9400))
			h := newKVGroupConformHarness(t, kind, kvTestShard, clk, 9401)
			traceCtr := newKVGroupTraceCounter()

			sh, coord := openKVConformGroup(t, clk, walFS, h, false, traceCtr.sink)
			trackedKey := kvTestKey(t, kvstore.KindValue, "ns", "tracked")
			rec := newKVPipelineRecorder(kvTestShard, trackedKey, baseMS)
			rec.observeGroup(t, ctx, sh, coord, h, "")

			// Populate durable engine state at LSN 1 and reclaim WAL.
			p1 := stageKVGroupOp(t, ctx, sh, func(opCtx context.Context) (kvstore.Meta, error) {
				return sh.Table().Set(opCtx, kvstore.SetReq{
					Key:   trackedKey,
					Value: kvEncodeVal(1, ""),
					TTL:   kvEncodeTTL(1),
				})
			})
			rec.observeGroup(t, ctx, sh, coord, h, "StagePut")

			rec.quorumCommit = 1
			sh.SetCommittedLSN(1)
			p1.waitCommitted(t)
			rec.observeGroup(t, ctx, sh, coord, h, "AdvanceCommit")

			require.NoError(t, coord.WAL().PersistCommittedLSN(kvTestShard, 1))
			rec.observeGroup(t, ctx, sh, coord, h, "PersistCommit")

			require.NoError(t, sh.ApplyPersisted(1))
			rec.observeGroup(t, ctx, sh, coord, h, "DropApplied")

			require.NoError(t, sh.ReclaimWAL())
			_, err := coord.Reclaim(0)
			require.NoError(t, err)
			rec.observeGroup(t, ctx, sh, coord, h, "FinishReclaim")

			closeKVGroupAndHarness(t, sh, coord, h)

			// Simulate WAL external loss + crash right after WriteInstallMarker
			// and before QuarantineLocal finishes wiping durable local engine state,
			// verifying marker-first ordering.
			freshWAL := sim.NewSimFS(sim.NewRand(9402))
			wFail, err := wal.Open(freshWAL, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			failCoord := wal.NewNodeWALCoordinator(wFail, clk)
			failCfg := KVGroupConfig{
				GroupID:          kvTestShard,
				NodeID:           "n1",
				Clock:            clk,
				WALCoord:         failCoord,
				WAL:              wFail,
				CommitTracking:   true,
				DeferEngineApply: true,
				StartFenced:      true,
				TraceSink:        traceCtr.sink,
			}
			var postFailCrashFS *vfs.MemFS
			switch kind {
			case kvBackendMem:
				// Write wipe.started so recovery enters the quarantine-wipe path
				// (rather than A1 keep-data preservation) and exercises the
				// crash-between-install-marker-and-local-wipe boundary.
				require.NoError(t, installmarker.WriteNamed(h.metaFS, "wipe.started"))
				_, mdb := h.openPool(t, nil)
				failCfg.MemDB = mdb
				failCfg.MetaFS = failMemSnapRemoveFS{SimFS: h.metaFS}
				_, err = OpenKVGroup(failCfg)
				require.Error(t, err)
				require.NoError(t, h.closePool())
				require.NoError(t, failCoord.Close())
			case kvBackendPebble:
				failPFS := &failFlushPebbleFS{FS: h.pebbleFS}
				pdb, _ := h.openPool(t, failPFS)
				// Arm SST creation failure AFTER pebblepool.Open succeeds so
				// Recover reads LSN 1, WriteInstallMarker persists install.inprogress
				// on healthy h.pebbleFS, and QuarantineLocal's FlushContext fails.
				failPFS.failCreate.Store(true)
				failCfg.PebbleDB = pdb
				failCfg.PebbleFS = h.pebbleFS
				failCfg.SnapshotDir = h.snapDir
				_, err = OpenKVGroup(failCfg)
				require.Error(t, err)
				postFailCrashFS = h.pebbleFS.CrashClone(vfs.CrashCloneCfg{UnsyncedDataPercent: 0})
				require.NoError(t, h.closePool())
				require.NoError(t, failCoord.Close())
				h.pebbleFS = postFailCrashFS
			}

			// Verify install.inprogress is durably latched while durable engine
			// state still holds LSN 1.
			rec.quorumCommit = 0
			rec.observeGroupQuarantineMarked(t, h)

			// Reopen on healthy FS: sees install.inprogress, wipes local engine,
			// and leaves NeedsCatchup + install.inprogress latched.
			sh2, coord2 := openKVConformGroup(t, clk, freshWAL, h, true, traceCtr.sink)
			require.True(t, sh2.NeedsCatchup())
			require.True(t, sh2.IsFenced())
			marked, err := sh2.HasInstallMarker()
			require.NoError(t, err)
			require.True(t, marked)
			rec.snap = kvEmptySnap()
			rec.observeGroup(t, ctx, sh2, coord2, h, "CrashAndRecover")

			closeKVGroupAndHarness(t, sh2, coord2, h)

			// Second crash/reopen before catchup restore MUST preserve NeedsCatchup & marker.
			sh3, coord3 := openKVConformGroup(t, clk, freshWAL, h, true, traceCtr.sink)
			defer closeKVGroupAndHarness(t, sh3, coord3, h)
			require.True(t, sh3.NeedsCatchup())
			marked, err = sh3.HasInstallMarker()
			require.NoError(t, err)
			require.True(t, marked)
			rec.observeGroup(t, ctx, sh3, coord3, h, "CrashAndRecover")

			// Complete catchup restore from snapshot clears marker and resumes cleanly.
			installEmptyKVGroupSnapshot(t, clk, kind, 9410, sh3, nil)
			require.False(t, sh3.NeedsCatchup())
			marked, err = sh3.HasInstallMarker()
			require.NoError(t, err)
			require.False(t, marked)
			rec.observeGroup(t, ctx, sh3, coord3, h, "CompleteCatchupRestore")

			// Fresh write after catchup restore conforms cleanly.
			pPost := stageKVGroupOp(t, ctx, sh3, func(opCtx context.Context) (kvstore.Meta, error) {
				return sh3.Table().Set(opCtx, kvstore.SetReq{
					Key:   trackedKey,
					Value: kvEncodeVal(1, "post-restore"),
					TTL:   kvEncodeTTL(1),
				})
			})
			rec.observeGroup(t, ctx, sh3, coord3, h, "StagePut")

			rec.quorumCommit = 1
			sh3.SetCommittedLSN(1)
			pPost.waitCommitted(t)
			rec.observeGroup(t, ctx, sh3, coord3, h, "AdvanceCommit")

			require.NoError(t, coord3.WAL().PersistCommittedLSN(kvTestShard, 1))
			rec.observeGroup(t, ctx, sh3, coord3, h, "PersistCommit")

			require.NoError(t, sh3.ApplyPersisted(1))
			rec.observeGroup(t, ctx, sh3, coord3, h, "DropApplied")

			require.GreaterOrEqual(t, traceCtr.count("KV.QuarantineStep1"), 1)
			require.GreaterOrEqual(t, traceCtr.count("KV.CompleteCatchupRestore"), 1)

			requireKVPipelineConform(t, everystateBin, "quarantine_double_crash_catchup_"+string(kind), rec.observations)
		})
	})

	t.Run("BeginInstall_ConcurrentApplyReset", func(t *testing.T) {
		forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
			ctx := context.Background()
			baseTime := time.Unix(kvConformBaseUnix, 0)
			baseMS := baseTime.UnixMilli()
			clk := sim.NewSimClock(baseTime)
			walFS := sim.NewSimFS(sim.NewRand(9500))
			h := newKVGroupConformHarness(t, kind, kvTestShard, clk, 9501)
			traceCtr := newKVGroupTraceCounter()

			sh, coord := openKVConformGroup(t, clk, walFS, h, false, traceCtr.sink)
			defer closeKVGroupAndHarness(t, sh, coord, h)
			trackedKey := kvTestKey(t, kvstore.KindValue, "ns", "tracked")
			rec := newKVPipelineRecorder(kvTestShard, trackedKey, baseMS)
			rec.observeGroup(t, ctx, sh, coord, h, "")

			// Put(1) committed, persisted, applied, and flushed.
			p1 := stageKVGroupOp(t, ctx, sh, func(opCtx context.Context) (kvstore.Meta, error) {
				return sh.Table().Set(opCtx, kvstore.SetReq{
					Key:   trackedKey,
					Value: kvEncodeVal(1, ""),
					TTL:   kvEncodeTTL(1),
				})
			})
			rec.observeGroup(t, ctx, sh, coord, h, "StagePut")

			rec.quorumCommit = 1
			sh.SetCommittedLSN(1)
			p1.waitCommitted(t)
			rec.observeGroup(t, ctx, sh, coord, h, "AdvanceCommit")

			require.NoError(t, coord.WAL().PersistCommittedLSN(kvTestShard, 1))
			rec.observeGroup(t, ctx, sh, coord, h, "PersistCommit")

			require.NoError(t, sh.ApplyPersisted(1))
			rec.observeGroup(t, ctx, sh, coord, h, "DropApplied")

			_, err := sh.flushDBContext(ctx)
			require.NoError(t, err)
			rec.observeGroup(t, ctx, sh, coord, h, "FlushEngine")

			// Put(2) committed and persisted in WAL, still pending in overlay (unapplied).
			p2 := stageKVGroupOp(t, ctx, sh, func(opCtx context.Context) (kvstore.Meta, error) {
				return sh.Table().Set(opCtx, kvstore.SetReq{
					Key:   trackedKey,
					Value: kvEncodeVal(2, ""),
					TTL:   kvEncodeTTL(2),
				})
			})
			rec.observeGroup(t, ctx, sh, coord, h, "StagePut")

			rec.quorumCommit = 2
			sh.SetCommittedLSN(2)
			p2.waitCommitted(t)
			rec.observeGroup(t, ctx, sh, coord, h, "AdvanceCommit")

			require.NoError(t, coord.WAL().PersistCommittedLSN(kvTestShard, 2))
			rec.observeGroup(t, ctx, sh, coord, h, "PersistCommit")

			// Fence group before beginning full catchup install.
			_, _, _, err = sh.Fence()
			require.NoError(t, err)
			rec.observeGroup(t, ctx, sh, coord, h, "FenceStore")

			// WipeForInstall -> verify concurrent ApplyPersisted & ReclaimWAL are
			// ignored during install -> ResetFromSnapshot -> Unfence.
			installEmptyKVGroupSnapshot(t, clk, kind, 9510, sh, func() {
				rec.observeGroupBeginInstall(t, sh)
				require.NoError(t, sh.ApplyPersisted(2))
				require.NoError(t, sh.ReclaimWAL())
			})
			rec.quorumCommit = 0
			rec.snap = kvEmptySnap()
			rec.observeGroup(t, ctx, sh, coord, h, "CompleteCatchupRestore")

			// Post-install write confirms clean resumed state.
			pResumed := stageKVGroupOp(t, ctx, sh, func(opCtx context.Context) (kvstore.Meta, error) {
				return sh.Table().Set(opCtx, kvstore.SetReq{
					Key:   trackedKey,
					Value: kvEncodeVal(1, "resumed"),
					TTL:   kvEncodeTTL(1),
				})
			})
			rec.observeGroup(t, ctx, sh, coord, h, "StagePut")

			rec.quorumCommit = 1
			sh.SetCommittedLSN(1)
			pResumed.waitCommitted(t)
			rec.observeGroup(t, ctx, sh, coord, h, "AdvanceCommit")

			require.NoError(t, coord.WAL().PersistCommittedLSN(kvTestShard, 1))
			rec.observeGroup(t, ctx, sh, coord, h, "PersistCommit")

			require.NoError(t, sh.ApplyPersisted(1))
			rec.observeGroup(t, ctx, sh, coord, h, "DropApplied")

			require.GreaterOrEqual(t, traceCtr.count("KV.BeginInstall"), 1)
			require.GreaterOrEqual(t, traceCtr.count("KV.CompleteCatchupRestore"), 1)

			requireKVPipelineConform(t, everystateBin, "begin_install_concurrent_apply_reset_"+string(kind), rec.observations)
		})
	})

	t.Run("Follower_ApplyReplicated_Commit_Truncate_Reset", func(t *testing.T) {
		forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
			ctx := context.Background()
			baseTime := time.Unix(kvConformBaseUnix, 0)
			baseMS := baseTime.UnixMilli()
			trackedKey := kvTestKey(t, kvstore.KindValue, "ns", "tracked")
			otherKey := kvTestKey(t, kvstore.KindValue, "ns", "other")

			runPrefix := func(ctx context.Context, tbl *kvengine.Table) {
				// LSN 1: Put(K)
				_, err := tbl.Set(ctx, kvstore.SetReq{
					Key:   trackedKey,
					Value: kvEncodeVal(1, ""),
					TTL:   kvEncodeTTL(1),
				})
				require.NoError(t, err)
				// LSN 2: Meta(K) via Extend
				require.NoError(t, tbl.Extend(ctx, trackedKey, baseMS+kvEncodeTTL(2).Milliseconds()))
				// LSN 3: Put(K) overwrite
				_, err = tbl.Set(ctx, kvstore.SetReq{
					Key:   trackedKey,
					Value: kvEncodeVal(3, ""),
					TTL:   kvEncodeTTL(3),
				})
				require.NoError(t, err)
				// LSN 4: Del(K)
				require.NoError(t, tbl.Delete(ctx, kvstore.DeleteReq{Key: trackedKey}))
				// LSN 5: Other key write
				_, err = tbl.Set(ctx, kvstore.SetReq{
					Key:   otherKey,
					Value: []byte("other-val"),
					TTL:   time.Hour,
				})
				require.NoError(t, err)
			}

			recsA := generateKVConformPrimaryRecords(t, baseTime, kind, 9700, func(ctx context.Context, tbl *kvengine.Table) {
				runPrefix(ctx, tbl)
				// LSN 6 (diverged uncommitted tail): Put(K)
				_, err := tbl.Set(ctx, kvstore.SetReq{
					Key:   trackedKey,
					Value: kvEncodeVal(6, "diverged"),
					TTL:   kvEncodeTTL(6),
				})
				require.NoError(t, err)
			})
			require.Len(t, recsA, 6)

			recsB := generateKVConformPrimaryRecords(t, baseTime, kind, 9702, func(ctx context.Context, tbl *kvengine.Table) {
				runPrefix(ctx, tbl)
				// LSN 6 (replacement after truncation): Put(K)
				_, err := tbl.Set(ctx, kvstore.SetReq{
					Key:   trackedKey,
					Value: kvEncodeVal(6, "replacement"),
					TTL:   kvEncodeTTL(6),
				})
				require.NoError(t, err)
			})
			require.Len(t, recsB, 6)
			require.Equal(t, recsA[4].PrefixHash, recsB[4].PrefixHash)

			clk := sim.NewSimClock(baseTime)
			walFS := sim.NewSimFS(sim.NewRand(9704))
			h := newKVGroupConformHarness(t, kind, kvTestShard, clk, 9705)
			traceCtr := newKVGroupTraceCounter()

			sh, coord := openKVConformGroup(t, clk, walFS, h, false, traceCtr.sink)
			rec := newKVPipelineRecorder(kvTestShard, trackedKey, baseMS)
			rec.observeGroup(t, ctx, sh, coord, h, "")

			// Transition into follower-only mode (client writes blocked; replication allowed).
			_, _, _, err := sh.Fence()
			require.NoError(t, err)
			rec.observeGroup(t, ctx, sh, coord, h, "FenceStore")
			sh.UnfenceFollower(0)
			rec.observeGroup(t, ctx, sh, coord, h, "UnfenceStore")
			_, err = sh.Table().Set(ctx, kvstore.SetReq{Key: trackedKey, Value: []byte("client-blocked")})
			require.ErrorIs(t, err, engine.ErrFenced)

			// LSN 1: Put(K) replicated uncommitted, then committed via leaderCommittedLSN.
			require.NoError(t, sh.ApplyReplicatedWithCommit([]wal.Record{recsA[0]}, 0))
			rec.observeGroup(t, ctx, sh, coord, h, "StagePut")

			rec.quorumCommit = 1
			require.NoError(t, sh.ApplyReplicatedWithCommit(nil, 1))
			rec.observeGroup(t, ctx, sh, coord, h, "AdvanceCommit")

			// LSN 2: Meta(K) replicated uncommitted, then committed via SetCommittedLSN.
			require.NoError(t, sh.ApplyReplicatedWithCommit([]wal.Record{recsA[1]}, 1))
			rec.observeGroup(t, ctx, sh, coord, h, "StageMeta")

			rec.quorumCommit = 2
			sh.SetCommittedLSN(2)
			rec.observeGroup(t, ctx, sh, coord, h, "AdvanceCommit")

			// PersistCommittedAll -> ApplyPersisted(2) -> FlushEngine.
			require.NoError(t, coord.WAL().PersistCommittedAll())
			rec.observeGroup(t, ctx, sh, coord, h, "PersistCommit")

			require.NoError(t, sh.ApplyPersisted(2))
			require.Equal(t, uint64(2), sh.EngineAppliedLSN())
			require.Zero(t, sh.OverlayBytes())
			rec.observeGroup(t, ctx, sh, coord, h, "DropApplied")

			flushedLSN, err := sh.flushDBContext(ctx)
			require.NoError(t, err)
			require.Equal(t, uint64(2), flushedLSN)
			rec.observeGroup(t, ctx, sh, coord, h, "FlushEngine")

			// LSN 3: Put(K) overwrite replicated and committed together via leaderCommittedLSN.
			rec.quorumCommit = 3
			require.NoError(t, sh.ApplyReplicatedWithCommit([]wal.Record{recsA[2]}, 3))
			rec.observeGroup(t, ctx, sh, coord, h, "AdvanceCommit")

			// LSN 4: Del(K) replicated uncommitted, then committed.
			require.NoError(t, sh.ApplyReplicatedWithCommit([]wal.Record{recsA[3]}, 3))
			rec.observeGroup(t, ctx, sh, coord, h, "StageDel")

			rec.quorumCommit = 4
			require.NoError(t, sh.ApplyReplicatedWithCommit(nil, 4))
			rec.observeGroup(t, ctx, sh, coord, h, "AdvanceCommit")

			// LSN 5: Other key replicated uncommitted, then committed.
			require.NoError(t, sh.ApplyReplicatedWithCommit([]wal.Record{recsA[4]}, 4))
			rec.observeGroup(t, ctx, sh, coord, h, "StageOther")

			rec.quorumCommit = 5
			sh.SetCommittedLSN(5)
			rec.observeGroup(t, ctx, sh, coord, h, "AdvanceCommit")

			// PersistCommittedAll -> ApplyPersisted(5) -> ReclaimWAL.
			require.NoError(t, coord.WAL().PersistCommittedAll())
			rec.observeGroup(t, ctx, sh, coord, h, "PersistCommit")

			require.NoError(t, sh.ApplyPersisted(5))
			require.Equal(t, uint64(5), sh.EngineAppliedLSN())
			require.Zero(t, sh.OverlayBytes())
			rec.observeGroup(t, ctx, sh, coord, h, "DropApplied")

			require.NoError(t, sh.ReclaimWAL())
			_, err = coord.Reclaim(0)
			require.NoError(t, err)
			require.Equal(t, uint64(6), coord.WAL().Checkpoint(kvTestShard))
			rec.observeGroup(t, ctx, sh, coord, h, "FinishReclaim")

			// LSN 6 (diverged tail) replicated uncommitted into WAL + overlay.
			require.NoError(t, sh.ApplyReplicatedWithCommit([]wal.Record{recsA[5]}, 5))
			require.Equal(t, uint64(5), sh.CommittedLSN())
			require.Equal(t, uint64(5), sh.EngineAppliedLSN())
			require.Positive(t, sh.OverlayBytes())
			rec.observeGroup(t, ctx, sh, coord, h, "StagePut")

			// Crash and reopen: uncommitted replicated overlay at LSN 6 MUST be preserved.
			crashKVGroup(t, sh, coord, walFS, h)

			sh2, coord2 := openKVConformGroup(t, clk, walFS, h, true, traceCtr.sink)
			defer closeKVGroupAndHarness(t, sh2, coord2, h)
			require.True(t, sh2.IsFenced())
			require.Equal(t, uint64(5), sh2.CommittedLSN())
			require.Equal(t, uint64(5), sh2.EngineAppliedLSN())
			require.Positive(t, sh2.OverlayBytes(), "uncommitted replicated LSN 6 must survive crash in overlay")
			rec.observeGroup(t, ctx, sh2, coord2, h, "CrashAndRecover")

			// While fenced, truncate the diverged tail at LSN 5 via TruncateWAL + RebuildFromWAL.
			require.NoError(t, sh2.TruncateWAL(recsA[4].Term, 5, recsA[4].PrefixHash))
			require.NoError(t, sh2.RebuildFromWAL(5))
			require.Zero(t, sh2.OverlayBytes())
			require.Equal(t, uint64(5), sh2.EngineAppliedLSN())
			rec.observeGroup(t, ctx, sh2, coord2, h, "TruncateOverlay")

			// Unfence as follower, replicate replacement LSN 6, commit, persist, and apply.
			sh2.UnfenceFollower(recsA[4].Term)
			rec.observeGroup(t, ctx, sh2, coord2, h, "UnfenceStore")
			_, err = sh2.Table().Set(ctx, kvstore.SetReq{Key: trackedKey, Value: []byte("still-blocked")})
			require.ErrorIs(t, err, engine.ErrFenced)

			require.NoError(t, sh2.ApplyReplicatedWithCommit([]wal.Record{recsB[5]}, 5))
			rec.observeGroup(t, ctx, sh2, coord2, h, "StagePut")

			rec.quorumCommit = 6
			require.NoError(t, sh2.ApplyReplicatedWithCommit(nil, 6))
			rec.observeGroup(t, ctx, sh2, coord2, h, "AdvanceCommit")

			require.NoError(t, coord2.WAL().PersistCommittedAll())
			rec.observeGroup(t, ctx, sh2, coord2, h, "PersistCommit")

			require.NoError(t, sh2.ApplyPersisted(6))
			require.Equal(t, uint64(6), sh2.EngineAppliedLSN())
			rec.observeGroup(t, ctx, sh2, coord2, h, "DropApplied")

			gotMeta, gotVal, err := sh2.Table().Get(ctx, trackedKey, nil)
			require.NoError(t, err)
			require.Equal(t, uint64(6), gotMeta.Version)
			require.Equal(t, kvEncodeVal(6, "replacement"), gotVal)

			// Fence and reset the follower via snapshot install, then replicate a fresh LSN 1.
			_, _, _, err = sh2.Fence()
			require.NoError(t, err)
			rec.observeGroup(t, ctx, sh2, coord2, h, "FenceStore")

			installEmptyKVGroupSnapshot(t, clk, kind, 9710, sh2, func() {
				rec.observeGroupBeginInstall(t, sh2)
			})
			rec.quorumCommit = 0
			rec.snap = kvEmptySnap()
			rec.observeGroup(t, ctx, sh2, coord2, h, "CompleteCatchupRestore")

			require.NoError(t, sh2.ApplyReplicatedWithCommit([]wal.Record{recsA[0]}, 0))
			rec.observeGroup(t, ctx, sh2, coord2, h, "StagePut")

			rec.quorumCommit = 1
			require.NoError(t, sh2.ApplyReplicatedWithCommit(nil, 1))
			rec.observeGroup(t, ctx, sh2, coord2, h, "AdvanceCommit")

			require.NoError(t, coord2.WAL().PersistCommittedAll())
			rec.observeGroup(t, ctx, sh2, coord2, h, "PersistCommit")

			require.NoError(t, sh2.ApplyPersisted(1))
			rec.observeGroup(t, ctx, sh2, coord2, h, "DropApplied")

			gotMeta, gotVal, err = sh2.Table().Get(ctx, trackedKey, nil)
			require.NoError(t, err)
			require.Equal(t, uint64(1), gotMeta.Version)
			require.Equal(t, kvEncodeVal(1, ""), gotVal)

			require.GreaterOrEqual(t, traceCtr.count("KV.Stage"), 8)
			require.GreaterOrEqual(t, traceCtr.count("KV.AdvanceCommit"), 7)
			require.GreaterOrEqual(t, traceCtr.count("KV.TruncateOverlay"), 1)
			require.GreaterOrEqual(t, traceCtr.count("KV.CompleteCatchupRestore"), 1)

			requireKVPipelineConform(t, everystateBin, "follower_apply_replicated_commit_truncate_reset_"+string(kind), rec.observations)
		})
	})

	t.Run("MutatedTraceRejected", func(t *testing.T) {
		// Build a short valid baseline trace (Put(1) -> Commit -> Persist -> Apply -> Flush -> Reclaim)
		// from a real KVGroup so mutations test the conformance harness directly.
		ctx := context.Background()
		baseTime := time.Unix(kvConformBaseUnix, 0)
		baseMS := baseTime.UnixMilli()
		clk := sim.NewSimClock(baseTime)
		walFS := sim.NewSimFS(sim.NewRand(9600))
		h := newKVGroupConformHarness(t, kvBackendMem, kvTestShard, clk, 9601)

		sh, coord := openKVConformGroup(t, clk, walFS, h, false, nil)
		defer closeKVGroupAndHarness(t, sh, coord, h)
		trackedKey := kvTestKey(t, kvstore.KindValue, "ns", "tracked")
		rec := newKVPipelineRecorder(kvTestShard, trackedKey, baseMS)
		rec.observeGroup(t, ctx, sh, coord, h, "")

		p1 := stageKVGroupOp(t, ctx, sh, func(opCtx context.Context) (kvstore.Meta, error) {
			return sh.Table().Set(opCtx, kvstore.SetReq{
				Key:   trackedKey,
				Value: kvEncodeVal(1, ""),
				TTL:   kvEncodeTTL(1),
			})
		})
		rec.observeGroup(t, ctx, sh, coord, h, "StagePut")

		rec.quorumCommit = 1
		sh.SetCommittedLSN(1)
		p1.waitCommitted(t)
		rec.observeGroup(t, ctx, sh, coord, h, "AdvanceCommit")

		require.NoError(t, coord.WAL().PersistCommittedLSN(kvTestShard, 1))
		rec.observeGroup(t, ctx, sh, coord, h, "PersistCommit")

		require.NoError(t, sh.ApplyPersisted(1))
		rec.observeGroup(t, ctx, sh, coord, h, "DropApplied")

		require.NoError(t, sh.ReclaimWAL())
		_, err := coord.Reclaim(0)
		require.NoError(t, err)
		rec.observeGroup(t, ctx, sh, coord, h, "FinishReclaim")

		// Confirm baseline trace conforms before mutating it.
		requireKVPipelineConform(t, everystateBin, "negative_control_baseline", rec.observations)

		cloneObs := func(src []kvPipelineObs) []kvPipelineObs {
			b, mErr := json.Marshal(src)
			require.NoError(t, mErr)
			var dst []kvPipelineObs
			require.NoError(t, json.Unmarshal(b, &dst))
			return dst
		}

		assertRejected := func(t *testing.T, name string, mutated []kvPipelineObs) {
			t.Helper()
			tracePath := writeKVPipelineTrace(t, name, mutated)
			out, cErr := runKVPipelineConform(t, everystateBin, tracePath)
			require.Error(t, cErr, "expected everystate conform to reject mutated trace %s, got output:\n%s", name, out)
			var exitErr *exec.ExitError
			require.ErrorAs(t, cErr, &exitErr)
			code := exitErr.ExitCode()
			require.Contains(t, []int{12, 20}, code, "expected exit code 12 or 20, got %d:\n%s", code, out)
			t.Logf("negative control %s rejected as expected (exit %d): %s", name, code, strings.TrimSpace(out))
		}

		t.Run("engine_marker_above_persisted_commit", func(t *testing.T) {
			mut := cloneObs(rec.observations[:3]) // Init, StagePut(1), AdvanceCommit(1) with persistedCommit=0
			mut[2].Action = ""
			mut[2].State["engMem"] = map[string]any{
				"marker": 1,
				"entry":  map[string]any{"present": true, "ver": 1, "val": 1, "exp": 1},
			}
			assertRejected(t, "mut_marker_above_persisted_commit", mut)
		})

		t.Run("version_restarts_at_one_after_delete", func(t *testing.T) {
			// Append Del(2) -> Put(3) with ver=1 (violates VersionNeverRepeats & StagePut).
			mut := cloneObs(rec.observations)
			delWAL := []any{
				map[string]any{"op": "Put", "ver": 1, "val": 1, "exp": 1},
				map[string]any{"op": "Del", "ver": 0, "val": 0, "exp": 0},
			}
			delOverlay := kvEmptyOverlay()
			delOverlay[1] = kvSpecRec{Op: "Del"}
			mut = append(mut, kvPipelineObs{
				Action: "StageDel",
				State: map[string]any{
					"wal":             delWAL,
					"walCkpt":         2,
					"quorumCommit":    1,
					"commitLSN":       1,
					"persistedCommit": 1,
					"fenced":          false,
					"lastLSN":         2,
					"overlay":         delOverlay,
				},
			})
			badPutWAL := append(delWAL, map[string]any{"op": "Put", "ver": 1, "val": 3, "exp": 3})
			badPutOverlay := kvEmptyOverlay()
			badPutOverlay[1] = kvSpecRec{Op: "Del"}
			badPutOverlay[2] = kvSpecRec{Op: "Put", Ver: 1, Val: 3, Exp: 3}
			mut = append(mut, kvPipelineObs{
				Action: "StagePut",
				State: map[string]any{
					"wal":             badPutWAL,
					"walCkpt":         2,
					"quorumCommit":    1,
					"commitLSN":       1,
					"persistedCommit": 1,
					"fenced":          false,
					"lastLSN":         3,
					"overlay":         badPutOverlay,
				},
			})
			assertRejected(t, "mut_version_restarts_at_one", mut)
		})

		t.Run("wal_ckpt_past_unflushed_disk_marker", func(t *testing.T) {
			// Mutate DropApplied step (where engDisk.marker == 0) to claim walCkpt == 2 > engDisk.marker + 1.
			mut := cloneObs(rec.observations[:5])
			mut[4].Action = ""
			mut[4].State["walCkpt"] = 2
			assertRejected(t, "mut_wal_ckpt_past_unflushed", mut)
		})
	})
}

type everystateSpyTB struct {
	testing.TB
	fatalMsg string
	skipMsg  string
}

func (s *everystateSpyTB) Helper() {}

func (s *everystateSpyTB) Fatalf(format string, args ...any) {
	s.fatalMsg = fmt.Sprintf(format, args...)
}

func (s *everystateSpyTB) Skipf(format string, args ...any) {
	s.skipMsg = fmt.Sprintf(format, args...)
}

func TestFindEverystateFailsInCI(t *testing.T) {
	noStat := func(string) (os.FileInfo, error) {
		return nil, os.ErrNotExist
	}

	t.Run("missing_with_CI_fails_loudly", func(t *testing.T) {
		t.Setenv("CI", "1")
		t.Setenv("REQUIRE_EVERYSTATE", "")
		t.Setenv("PATH", t.TempDir())

		path, required, err := resolveEverystateBinary(exec.LookPath, noStat, os.Getenv)
		require.Error(t, err)
		require.Empty(t, path)
		require.True(t, required)

		spy := &everystateSpyTB{TB: t}
		got := lookupEverystateBinaryWith(spy, exec.LookPath, noStat, os.Getenv)
		require.Empty(t, got)
		require.NotEmpty(t, spy.fatalMsg, "expected Fatalf when CI=1 and everystate is missing")
		require.Empty(t, spy.skipMsg, "must fail loudly rather than skip when CI=1")
	})

	t.Run("missing_with_REQUIRE_EVERYSTATE_fails_loudly", func(t *testing.T) {
		t.Setenv("CI", "")
		t.Setenv("REQUIRE_EVERYSTATE", "1")
		t.Setenv("PATH", t.TempDir())

		path, required, err := resolveEverystateBinary(exec.LookPath, noStat, os.Getenv)
		require.Error(t, err)
		require.Empty(t, path)
		require.True(t, required)

		spy := &everystateSpyTB{TB: t}
		got := lookupEverystateBinaryWith(spy, exec.LookPath, noStat, os.Getenv)
		require.Empty(t, got)
		require.NotEmpty(t, spy.fatalMsg, "expected Fatalf when REQUIRE_EVERYSTATE=1 and everystate is missing")
		require.Empty(t, spy.skipMsg, "must fail loudly rather than skip when REQUIRE_EVERYSTATE=1")
	})

	t.Run("missing_local_skips_instead_of_silent_pass", func(t *testing.T) {
		t.Setenv("CI", "")
		t.Setenv("REQUIRE_EVERYSTATE", "")
		t.Setenv("PATH", t.TempDir())

		path, required, err := resolveEverystateBinary(exec.LookPath, noStat, os.Getenv)
		require.Error(t, err)
		require.Empty(t, path)
		require.False(t, required)

		spy := &everystateSpyTB{TB: t}
		got := lookupEverystateBinaryWith(spy, exec.LookPath, noStat, os.Getenv)
		require.Empty(t, got)
		require.Empty(t, spy.fatalMsg, "local missing everystate should skip, not fail")
		require.NotEmpty(t, spy.skipMsg, "local missing everystate must call Skipf, not silently pass")
	})

	t.Run("found_on_PATH_succeeds", func(t *testing.T) {
		foundLookPath := func(name string) (string, error) {
			require.Equal(t, "everystate", name)
			return "/usr/local/bin/everystate", nil
		}
		spy := &everystateSpyTB{TB: t}
		got := lookupEverystateBinaryWith(spy, foundLookPath, noStat, func(string) string { return "1" })
		require.Equal(t, "/usr/local/bin/everystate", got)
		require.Empty(t, spy.fatalMsg)
		require.Empty(t, spy.skipMsg)
	})

	t.Run("found_via_homebrew_fallback_succeeds", func(t *testing.T) {
		missingLookPath := func(string) (string, error) {
			return "", exec.ErrNotFound
		}
		foundBrew := func(name string) (os.FileInfo, error) {
			require.Equal(t, "/opt/homebrew/bin/everystate", name)
			return nil, nil
		}
		spy := &everystateSpyTB{TB: t}
		got := lookupEverystateBinaryWith(spy, missingLookPath, foundBrew, func(string) string { return "1" })
		require.Equal(t, "/opt/homebrew/bin/everystate", got)
		require.Empty(t, spy.fatalMsg)
		require.Empty(t, spy.skipMsg)
	})
}
