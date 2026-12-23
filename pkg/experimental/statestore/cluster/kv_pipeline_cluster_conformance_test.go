package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/partgroup"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine/kvpool"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// flagKVClusterConformChaos is the number of randomized Pebble cluster
// simulation seeds whose hook-recorded KV replica traces
// TestKVPipelineClusterConformChaos checks against spec/KVPipeline.tla with
// everystate conform.  0 skips the test.
var flagKVClusterConformChaos = flag.Int(
	"statestore.kv.conform.chaos",
	0,
	"run this many randomized Pebble cluster simulation seeds and check each KV replica trace against spec/KVPipeline.tla with everystate conform",
)

const kvClusterConformHiddenSteps = 6

type kvClusterRawObs struct {
	action          string
	wal             []kvSpecRec
	walCkpt         int
	quorumCommit    int
	commitLSN       int
	persistedCommit int
	fenced          bool
	lastLSN         int
	overlayKnown    bool
	overlay         map[int]kvSpecRec
	engMem          kvSpecEng
	engDisk         kvSpecEng
	snap            kvSpecSnap
	installMarker   bool
	needsCatchup    bool
	// installing marks a sample taken between KVShard.WipeForInstall and
	// KVShard.ResetFromSnapshot.  it contains only fenced, installMarker and
	// needsCatchup.
	installing bool
}

type kvNodePipelineTrace struct {
	nodeID       string
	obs          []kvClusterRawObs
	hookCounts   map[string]int
	walPrefix    []kvSpecRec // committed WAL prefix retained across segment reclaim
	quorumCommit int
	snap         kvSpecSnap
	peakLSN      int
	lastStateJS  string
}

// kvClusterTraceRecorder subscribes to NodeConfig.TraceSink and records a
// per-replica KVPipeline.tla observation stream driven by real KV.* hooks
// emitted by KVShard and Node.PersistKVCommitsNow during cluster simulation.
type kvClusterTraceRecorder struct {
	t          *testing.T
	shardID    uint32
	trackedKey kvstore.Key
	baseMS     int64
	usePebble  bool

	mu              sync.Mutex
	active          bool
	sc              *kvSimCluster
	traces          map[string]*kvNodePipelineTrace
	maxQuorumCommit int
	readErrs        []string
	observedEvents  int
}

func newKVClusterTraceRecorder(
	t *testing.T,
	shardID uint32,
	trackedKey kvstore.Key,
	baseMS int64,
	usePebble bool,
) *kvClusterTraceRecorder {
	return &kvClusterTraceRecorder{
		t:          t,
		shardID:    shardID,
		trackedKey: trackedKey,
		baseMS:     baseMS,
		usePebble:  usePebble,
		traces:     make(map[string]*kvNodePipelineTrace),
	}
}

func (r *kvClusterTraceRecorder) attach(sc *kvSimCluster, nodeIDs []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sc = sc
	for _, id := range nodeIDs {
		tr := r.traceLocked(id)
		if len(tr.obs) == 0 {
			tr.obs = append(tr.obs, kvClusterRawObs{
				wal:          make([]kvSpecRec, 0),
				walCkpt:      1,
				overlayKnown: true,
				overlay:      map[int]kvSpecRec{},
				engMem:       kvEmptyEng(),
				engDisk:      kvEmptyEng(),
				snap:         kvEmptySnap(),
			})
		}
	}
	r.active = true
	// Capture the post-boot state of each replica immediately so boot barrier
	// steps (LSN 1) are never merged with the first client write into one hop.
	for _, id := range nodeIDs {
		if n := sc.node(id); n != nil {
			if sh := n.KVShard(r.shardID); sh != nil {
				r.captureLocked(r.traceLocked(id), id, sh, TraceEvent{Action: "KV.Snapshot"})
			}
		}
	}
}

func (r *kvClusterTraceRecorder) stop() {
	r.mu.Lock()
	r.active = false
	r.mu.Unlock()
}

func (r *kvClusterTraceRecorder) traceLocked(nodeID string) *kvNodePipelineTrace {
	tr := r.traces[nodeID]
	if tr == nil {
		tr = &kvNodePipelineTrace{
			nodeID:     nodeID,
			hookCounts: make(map[string]int),
			snap:       kvEmptySnap(),
		}
		r.traces[nodeID] = tr
	}
	return tr
}

func (r *kvClusterTraceRecorder) hookCount(nodeID, action string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if tr := r.traces[nodeID]; tr != nil {
		return tr.hookCounts[action]
	}
	return 0
}

func (r *kvClusterTraceRecorder) totalHookCount(action string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	var sum int
	for _, tr := range r.traces {
		sum += tr.hookCounts[action]
	}
	return sum
}

func (r *kvClusterTraceRecorder) sink(ev TraceEvent) {
	if !strings.HasPrefix(ev.Action, "KV.") {
		return
	}
	sid, _ := ev.State["shard_id"].(uint32)
	if sid != r.shardID {
		return
	}
	nodeID, _ := ev.State["node_id"].(string)
	if nodeID == "" {
		return
	}
	sh, _ := ev.State["kv_group"].(*KVGroup)
	if sh == nil {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.active || r.sc == nil {
		return
	}
	tr := r.traceLocked(nodeID)
	tr.hookCounts[ev.Action]++
	r.observedEvents++

	// TruncateUnappliedSuffix runs atomically under applyMu on an unfenced
	// follower (replicaOnly=true, fenced=false) and immediately follows
	// AppendShardTruncate with tbl.Truncate before releasing applyMu. Skip the
	// mid-critical-section KV.TruncateWAL snapshot when unfenced so the
	// completed truncation is recorded at KV.TruncateOverlay (matched by
	// KVPipeline.tla via FenceStore -> TruncateWAL -> TruncateOverlay -> UnfenceStore).
	if ev.Action == "KV.TruncateWAL" {
		unapplied, _ := ev.State["unapplied"].(bool)
		fenced, _ := ev.State["fenced"].(bool)
		if unapplied && !fenced {
			return
		}
	}

	r.captureLocked(tr, nodeID, sh, ev)
}

// snapshotNode captures a quiescent observation of nodeID outside a hook callback
// (e.g. after waiting for cluster convergence).
func (r *kvClusterTraceRecorder) snapshotNode(nodeID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.active || r.sc == nil {
		return
	}
	n := r.sc.node(nodeID)
	if n == nil {
		return
	}
	sh := n.KVShard(r.shardID)
	if sh == nil {
		return
	}
	tr := r.traceLocked(nodeID)
	r.captureLocked(tr, nodeID, sh, TraceEvent{Action: "KV.Snapshot"})
}

func (r *kvClusterTraceRecorder) readDurableEngLocked(nodeID string) (kvSpecEng, bool) {
	disk := r.sc.disk(nodeID)
	if disk == nil {
		return kvEmptyEng(), false
	}
	if !r.usePebble {
		kvFS := disk.kvSimFS(r.shardID)
		if kvFS == nil {
			return kvEmptyEng(), true
		}
		blob, found, err := loadKVGroupMemSnapFile(kvFS)
		if err != nil {
			return kvEmptyEng(), false
		}
		if !found {
			return kvEmptyEng(), true
		}
		man, blobs, err := partgroup.DecodeGroupMemSnap(blob)
		if err != nil {
			return kvEmptyEng(), false
		}
		mp, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, nil)
		if err != nil {
			return kvEmptyEng(), false
		}
		defer func() { _ = mp.Close() }()
		db := mp.DBForGroup(r.shardID)
		for _, pr := range man.Parts {
			it := &kvStreamEntryIterator{Data: blobs[pr.FileName]}
			if _, err := pebblepool.ImportMemPartition(context.Background(), db, r.shardID, pr.PartID, pr.Meta, it); err != nil {
				return kvEmptyEng(), false
			}
		}
		res := kvSpecEng{Marker: int(man.SnapLSN)}
		for _, pr := range man.Parts {
			h, err := db.OpenPartition(r.shardID, pr.PartID)
			if err != nil {
				return kvEmptyEng(), false
			}
			eng, err := kvpool.NewMem(h)
			if err != nil {
				_ = h.Close()
				return kvEmptyEng(), false
			}
			st, ok := r.readEngState(eng)
			_ = eng.Close()
			if !ok {
				return kvEmptyEng(), false
			}
			if st.Entry.Present {
				res.Entry = st.Entry
				break
			}
		}
		return res, true
	}

	pfs := disk.currentPebbleFS()
	memFS, ok := pfs.(*vfs.MemFS)
	if !ok || memFS == nil {
		return kvEmptyEng(), false
	}
	cloneFS := memFS.CrashClone(vfs.CrashCloneCfg{UnsyncedDataPercent: 0})
	poolDir := "kvpool"
	names, err := cloneFS.List(poolDir)
	if errors.Is(err, os.ErrNotExist) || len(names) == 0 {
		return kvEmptyEng(), true
	}
	if err != nil {
		return kvEmptyEng(), false
	}
	pool, err := pebblepool.Open(pebblepool.PoolConfig{
		Dir:           poolDir,
		FS:            cloneFS,
		Class:         pebblepool.ClassKV,
		NumDBs:        pebblepool.DefaultKVNumDBs,
		MemTableBytes: 256 << 10,
	})
	if err != nil {
		return kvEmptyEng(), false
	}
	defer func() { _ = pool.Close() }()
	db := pool.DBForGroup(r.shardID)
	gm, hasGM, err := db.ReadGroupMeta(r.shardID)
	if err != nil {
		return kvEmptyEng(), false
	}
	var marker int
	if hasGM {
		marker = int(gm.AppliedGroupLSN)
	}
	res := kvSpecEng{Marker: marker}
	entries, err := db.ListPartitions(r.shardID)
	if err != nil {
		return kvEmptyEng(), false
	}
	for _, ent := range entries {
		h, err := db.OpenPartition(r.shardID, ent.PartitionID)
		if err != nil {
			return kvEmptyEng(), false
		}
		eng, err := kvpool.New(h)
		if err != nil {
			_ = h.Close()
			return kvEmptyEng(), false
		}
		st, ok := r.readEngState(eng)
		_ = eng.Close()
		if !ok {
			return kvEmptyEng(), false
		}
		if st.Marker > res.Marker {
			res.Marker = st.Marker
		}
		if st.Entry.Present {
			res.Entry = st.Entry
		}
	}
	return res, true
}

func (r *kvClusterTraceRecorder) readGroupEngState(sh *KVGroup) (kvSpecEng, bool) {
	if sh == nil {
		return kvEmptyEng(), true
	}
	res := kvSpecEng{Marker: int(sh.EngineAppliedLSN())}
	for _, part := range sh.sortedPartitionsSnapshot() {
		if part == nil || part.rawEng == nil {
			continue
		}
		st, ok := r.readEngState(part.rawEng)
		if !ok {
			return kvEmptyEng(), false
		}
		if st.Marker > res.Marker {
			res.Marker = st.Marker
		}
		if st.Entry.Present {
			res.Entry = st.Entry
			break
		}
	}
	return res, true
}

func (r *kvClusterTraceRecorder) readEngState(eng kvengine.Engine) (kvSpecEng, bool) {
	if eng == nil {
		return kvEmptyEng(), true
	}
	marker := int(eng.AppliedLSN())
	meta, pin, ok, err := eng.Get(r.trackedKey)
	if err != nil {
		return kvEmptyEng(), false
	}
	defer pin.Release()
	if !ok {
		return kvSpecEng{Marker: marker}, true
	}
	val, err := kvDecodeValSafe(pin.Bytes)
	if err != nil {
		return kvEmptyEng(), false
	}
	exp, err := kvDecodeExpSafe(meta.ExpiresAtMS, r.baseMS)
	if err != nil {
		return kvEmptyEng(), false
	}
	return kvSpecEng{
		Marker: marker,
		Entry: kvSpecEntry{
			Present: true,
			Ver:     int(meta.Version),
			Val:     val,
			Exp:     exp,
		},
	}, true
}

func kvDecodeValSafe(b []byte) (int, error) {
	s := string(b)
	if !strings.HasPrefix(s, "v-") {
		return 0, fmt.Errorf("unexpected encoded value %q", s)
	}
	rest := strings.TrimPrefix(s, "v-")
	if idx := strings.IndexByte(rest, '-'); idx >= 0 {
		rest = rest[:idx]
	}
	var n int
	if _, err := fmt.Sscanf(rest, "%d", &n); err != nil {
		return 0, fmt.Errorf("parse value %q: %w", s, err)
	}
	return n, nil
}

func kvDecodeExpSafe(expiresAtMS, baseMS int64) (int, error) {
	if expiresAtMS == 0 {
		return 0, nil
	}
	diff := expiresAtMS - baseMS
	if diff%kvConformExpUnitMS != 0 {
		return 0, fmt.Errorf("expiry %d not aligned to base %d", expiresAtMS, baseMS)
	}
	return int(diff / kvConformExpUnitMS), nil
}

func decodeKVWALRecordPayload(rec wal.Record) ([]byte, bool, error) {
	switch rec.Type {
	case wal.RecKVOp:
		return rec.Payload, true, nil
	case wal.RecPartitionBatch:
		env, err := partition.DecodeEnvelope(rec.Payload, true)
		if err != nil {
			return nil, false, err
		}
		if partgroup.IsControlPayload(env.Payload) {
			return nil, false, nil
		}
		return env.Payload, true, nil
	default:
		return nil, false, nil
	}
}

func (r *kvClusterTraceRecorder) decodeWALRecord(rec wal.Record) (kvSpecRec, error) {
	payload, ok, err := decodeKVWALRecordPayload(rec)
	if err != nil {
		return kvSpecRec{}, err
	}
	if !ok {
		return kvSpecRec{Op: "Other"}, nil
	}
	muts, err := kvengine.DecodeMutations(nil, payload)
	if err != nil {
		return kvSpecRec{}, err
	}
	specRec := kvSpecRec{Op: "Other"}
	for _, m := range muts {
		if m.Key != r.trackedKey {
			continue
		}
		switch m.Op {
		case kvengine.OpPut:
			val, err := kvDecodeValSafe(m.Value)
			if err != nil {
				return kvSpecRec{}, err
			}
			exp, err := kvDecodeExpSafe(m.Meta.ExpiresAtMS, r.baseMS)
			if err != nil {
				return kvSpecRec{}, err
			}
			specRec = kvSpecRec{
				Op:  "Put",
				Ver: int(m.Meta.Version),
				Val: val,
				Exp: exp,
			}
		case kvengine.OpDelete:
			specRec = kvSpecRec{Op: "Del"}
		case kvengine.OpSetMeta:
			exp, err := kvDecodeExpSafe(m.Meta.ExpiresAtMS, r.baseMS)
			if err != nil {
				return kvSpecRec{}, err
			}
			specRec = kvSpecRec{
				Op:  "Meta",
				Ver: int(m.Meta.Version),
				Val: 0,
				Exp: exp,
			}
		}
	}
	return specRec, nil
}

func (r *kvClusterTraceRecorder) readWALLocked(tr *kvNodePipelineTrace, w *wal.WAL) ([]kvSpecRec, bool) {
	if w == nil {
		return nil, false
	}
	// KVPipeline.tla models CompleteCatchupRestore as a reset to LSN 0; a
	// non-zero RecShardReset anchor starts a post-snapshot log suffix that
	// does not start at LSN 1.
	if anchor, hasReset := w.ShardResetAnchor(r.shardID); hasReset && anchor.LSN > 0 {
		return nil, false
	}
	st, ok := w.ShardState(r.shardID)
	if !ok || st.DurableLSN == 0 {
		return make([]kvSpecRec, 0), true
	}
	durable := int(st.DurableLSN)
	recs := make([]kvSpecRec, durable)
	seen := make([]bool, durable)
	err := w.ReplayShardRange(r.shardID, 1, st.DurableLSN, func(rec wal.Record) error {
		switch rec.Type {
		case wal.RecShardReset, wal.RecShardTruncate:
			return nil
		}
		if rec.LSN == 0 || int(rec.LSN) > durable {
			return nil
		}
		sr, decErr := r.decodeWALRecord(rec)
		if decErr != nil {
			return decErr
		}
		recs[rec.LSN-1] = sr
		seen[rec.LSN-1] = true
		return nil
	})
	if err != nil {
		return nil, false
	}
	for i := 0; i < durable; i++ {
		if seen[i] {
			continue
		}
		// Reclaimed WAL segments below walCkpt come from the immutable
		// committed prefix captured earlier on this replica.
		if i < len(tr.walPrefix) {
			recs[i] = tr.walPrefix[i]
			continue
		}
		return nil, false
	}
	// Update cached prefix up to the durable length (truncate prefix if WAL shrank).
	if len(tr.walPrefix) > durable {
		tr.walPrefix = tr.walPrefix[:durable]
	}
	if durable > len(tr.walPrefix) {
		tr.walPrefix = append(tr.walPrefix, recs[len(tr.walPrefix):durable]...)
	} else {
		copy(tr.walPrefix, recs)
	}
	return recs, true
}

func (r *kvClusterTraceRecorder) clusterQuorumCommitLocked() int {
	q := r.maxQuorumCommit
	for _, nid := range r.sc.nodeOrder {
		n := r.sc.node(nid)
		if n == nil {
			continue
		}
		if sh := n.KVShard(r.shardID); sh != nil {
			if c := int(sh.CommittedLSN()); c > q {
				q = c
			}
		}
		if rep := n.Replica(r.shardID); rep != nil {
			if repl := rep.Replicator(); repl != nil {
				if c := int(repl.CommittedLSN()); c > q {
					q = c
				}
			}
		}
	}
	if q > r.maxQuorumCommit {
		r.maxQuorumCommit = q
	}
	return q
}

func (r *kvClusterTraceRecorder) captureLocked(
	tr *kvNodePipelineTrace,
	nodeID string,
	sh *KVGroup,
	ev TraceEvent,
) {
	if sh.rt != nil && sh.rt.Closed() {
		return
	}
	w := sh.wal
	if w == nil {
		return
	}

	// WipeForInstall empties the engine and sets the commit point and lastLSN
	// to 0 before it emits KV.BeginInstall, and the WAL stays until
	// ResetFromSnapshot.  KVPipeline.tla has no state for this, so the sample
	// contains only the fields that BeginInstall sets, as observeBeginInstall
	// does in kv_pipeline_conformance_test.go.
	if sh.rt != nil && sh.rt.Installing() {
		marked, err := sh.HasInstallMarker()
		if err != nil {
			return
		}
		r.appendObsLocked(tr, kvClusterRawObs{
			fenced:        sh.IsFenced(),
			installMarker: marked,
			needsCatchup:  sh.NeedsCatchup(),
			installing:    true,
		})
		return
	}

	// Read downstream-to-upstream so concurrent forward progress on another
	// goroutine never creates a torn snapshot (walCkpt <= engDisk+1 <= engMem+1
	// <= persistedCommit+1 <= commitLSN+1 <= quorumCommit+1 <= len(wal)+1).
	// Capture ShardResetGen before and after so a concurrent truncation/reset
	// never produces a torn cross-generation observation.
	resetGenBefore := w.ShardResetGen(r.shardID)
	walCkpt := int(max(uint64(1), w.Checkpoint(r.shardID)))

	engDisk, ok := r.readDurableEngLocked(nodeID)
	if !ok {
		return
	}

	engMem, ok := r.readGroupEngState(sh)
	if !ok {
		return
	}

	persistedCommit := int(w.PersistedCommittedLSN(r.shardID))
	commitLSN := int(sh.CommittedLSN())
	var lastLSN int
	if sh.rt != nil {
		lastLSN = int(sh.rt.StagedLSN())
	}
	fenced := sh.IsFenced()
	needsCatchup := sh.NeedsCatchup()
	marked, err := sh.HasInstallMarker()
	if err != nil {
		return
	}

	walRecs, ok := r.readWALLocked(tr, w)
	if !ok {
		return
	}
	if w.ShardResetGen(r.shardID) != resetGenBefore {
		return
	}
	// A concurrent hook (e.g. KV.Unfence) can observe TruncateUnappliedSuffix
	// in the microsecond between AppendShardTruncate and walLastLSN.Store;
	// skip the torn mid-truncation state and let KV.TruncateOverlay emit the
	// completed post-truncation state.
	if !fenced && lastLSN > len(walRecs) {
		return
	}

	clusterQ := r.clusterQuorumCommitLocked()
	if commitLSN > clusterQ {
		r.readErrs = append(r.readErrs, fmt.Sprintf("node %s commitLSN=%d exceeded cluster quorum=%d", nodeID, commitLSN, clusterQ))
	}
	if ev.Action == "KV.CompleteCatchupRestore" || ev.Action == "KV.QuarantineStep2" {
		tr.quorumCommit = 0
	}
	if commitLSN > tr.quorumCommit {
		tr.quorumCommit = commitLSN
	}
	if len(walRecs) < tr.quorumCommit {
		tr.quorumCommit = len(walRecs)
	}
	quorumCommit := tr.quorumCommit

	// Update exported snapshot state when PinSnapshot succeeded.
	if ev.Action == "KV.ExportSnapshot" {
		if pinnedLSN, has := ev.State["pinned_lsn"].(uint64); has && pinnedLSN > 0 && int(pinnedLSN) <= len(walRecs) {
			snapEntry := kvEmptyEng().Entry
			for i := 0; i < int(pinnedLSN); i++ {
				snapEntry = kvApplySpecRec(snapEntry, walRecs[i])
			}
			// Verify the durable engine actually reached at least pinnedLSN
			// and agrees on the tracked key when markers match.
			if engDisk.Marker == int(pinnedLSN) && engDisk.Entry != snapEntry {
				r.readErrs = append(r.readErrs, fmt.Sprintf("node %s snapshot mismatch at LSN %d: disk=%+v eval=%+v",
					nodeID, pinnedLSN, engDisk.Entry, snapEntry))
			}
			tr.snap = kvSpecSnap{
				Valid: true,
				LSN:   int(pinnedLSN),
				Entry: snapEntry,
			}
		}
	}
	if ev.Action == "KV.CompleteCatchupRestore" || ev.Action == "KV.QuarantineStep2" {
		tr.snap = kvEmptySnap()
	}

	var (
		overlayKnown bool
		overlayMap   map[int]kvSpecRec
	)
	{
		ovBytes := sh.OverlayBytes()
		switch {
		case ovBytes == 0 && engMem.Marker == len(walRecs):
			overlayKnown = true
			overlayMap = map[int]kvSpecRec{}
		case ovBytes > 0 && engMem.Marker < len(walRecs):
			overlayKnown = true
			overlayMap = make(map[int]kvSpecRec, len(walRecs)-engMem.Marker)
			for i := engMem.Marker + 1; i <= len(walRecs); i++ {
				overlayMap[i] = walRecs[i-1]
			}
		}
	}

	if len(walRecs) > tr.peakLSN {
		tr.peakLSN = len(walRecs)
	}
	if lastLSN > tr.peakLSN {
		tr.peakLSN = lastLSN
	}

	obs := kvClusterRawObs{
		wal:             walRecs,
		walCkpt:         walCkpt,
		quorumCommit:    quorumCommit,
		commitLSN:       commitLSN,
		persistedCommit: persistedCommit,
		fenced:          fenced,
		lastLSN:         lastLSN,
		overlayKnown:    overlayKnown,
		overlay:         overlayMap,
		engMem:          engMem,
		engDisk:         engDisk,
		snap:            tr.snap,
		installMarker:   marked,
		needsCatchup:    needsCatchup,
	}

	r.appendObsLocked(tr, obs)
}

func (r *kvClusterTraceRecorder) appendObsLocked(tr *kvNodePipelineTrace, obs kvClusterRawObs) {
	// Deduplicate consecutive identical states (e.g. no-op PersistCommit ticks).
	b, _ := json.Marshal(obs.toPipelineObs(max(kvConformMaxLSN, tr.peakLSN)).State)
	if js := string(b); js == tr.lastStateJS {
		return
	} else {
		tr.lastStateJS = js
	}
	tr.obs = append(tr.obs, obs)
}

func (o kvClusterRawObs) toPipelineObs(maxLSN int) kvPipelineObs {
	if o.installing {
		return kvPipelineObs{
			Action: o.action,
			State: map[string]any{
				"fenced":        o.fenced,
				"installMarker": o.installMarker,
				"needsCatchup":  o.needsCatchup,
			},
		}
	}
	st := map[string]any{
		"wal":             o.wal,
		"walCkpt":         o.walCkpt,
		"quorumCommit":    o.quorumCommit,
		"commitLSN":       o.commitLSN,
		"persistedCommit": o.persistedCommit,
		"fenced":          o.fenced,
		"lastLSN":         o.lastLSN,
		"engMem":          o.engMem,
		"engDisk":         o.engDisk,
		"snap":            o.snap,
		"installMarker":   o.installMarker,
		"needsCatchup":    o.needsCatchup,
	}
	if o.overlayKnown {
		ov := make([]kvSpecRec, maxLSN)
		for i := range ov {
			ov[i] = kvNoRec()
		}
		for lsn, rec := range o.overlay {
			if lsn >= 1 && lsn <= maxLSN {
				ov[lsn-1] = rec
			}
		}
		st["overlay"] = ov
	}
	return kvPipelineObs{
		Action: o.action,
		State:  st,
	}
}

func (r *kvClusterTraceRecorder) exportTrace(nodeID string) ([]kvPipelineObs, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	tr := r.traces[nodeID]
	if tr == nil {
		return nil, kvConformMaxLSN
	}
	maxLSN := max(kvConformMaxLSN, tr.peakLSN)
	out := make([]kvPipelineObs, len(tr.obs))
	for i, o := range tr.obs {
		out[i] = o.toPipelineObs(maxLSN)
	}
	return out, maxLSN
}

func runKVPipelineConformWithMaxLSN(t *testing.T, everystateBin, tracePath string, maxLSN, hidden int) (string, error) {
	t.Helper()
	cmd := exec.Command(everystateBin, append([]string{"conform"}, kvPipelineConformArgs(t, tracePath, maxLSN, hidden)...)...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// kvPipelineConformArgs returns the everystate conform arguments after the
// subcommand for the KVPipeline spec with MaxLSN set to maxLSN.
func kvPipelineConformArgs(t *testing.T, tracePath string, maxLSN, hidden int) []string {
	t.Helper()
	specDir := kvPipelineSpecDir(t)
	tmpDir := t.TempDir()
	// Copy KVPipeline.tla and all shared/symlinked *.tla modules (e.g. ShardLSN.tla,
	// ShardCommit.tla, ShardApply.tla, ShardInstall.tla) into tmpDir because
	// everystate resolves EXTENDS/INSTANCE modules relative to the spec directory.
	entries, err := os.ReadDir(specDir)
	require.NoError(t, err)
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".tla") {
			continue
		}
		data, rErr := os.ReadFile(filepath.Join(specDir, name))
		require.NoError(t, rErr)
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, name), data, 0o600))
	}
	specPath := filepath.Join(tmpDir, "KVPipeline.tla")
	_, err = os.Stat(specPath)
	require.NoError(t, err)

	cfgBytes, err := os.ReadFile(filepath.Join(specDir, "KVPipeline_Conformance.cfg"))
	require.NoError(t, err)
	cfgStr := strings.Replace(string(cfgBytes), "MaxLSN = 8", fmt.Sprintf("MaxLSN = %d", maxLSN), 1)
	cfgPath := filepath.Join(tmpDir, "KVPipeline_Conformance.cfg")
	require.NoError(t, os.WriteFile(cfgPath, []byte(cfgStr), 0o600))

	return []string{
		"-stutter",
		"-hidden", fmt.Sprint(hidden),
		"-limit", "500000",
		"-config", cfgPath,
		"-trace", tracePath,
		specPath,
	}
}

func requireKVPipelineConformDynamic(t *testing.T, everystateBin, name string, obs []kvPipelineObs, maxLSN, hidden int) {
	t.Helper()
	tracePath := writeKVPipelineTrace(t, name, obs)
	out, err := runKVPipelineConformWithMaxLSN(t, everystateBin, tracePath, maxLSN, hidden)
	if err != nil {
		traceBytes, _ := os.ReadFile(tracePath)
		t.Fatalf("everystate conform (%s, maxLSN=%d, hidden=%d) failed (%v):\n%s\ntrace (%s):\n%s",
			name, maxLSN, hidden, err, out, tracePath, string(traceBytes))
	}
	t.Logf("%s (%d observations, maxLSN=%d): %s", name, len(obs), maxLSN, strings.TrimSpace(out))
}

// requireKVPipelineRejectedDynamic fails unless everystate rejects the
// corrupt trace for the reason that want names.  every line may bundle hidden
// steps, so a mismatch is checked by line and action only.
func requireKVPipelineRejectedDynamic(t *testing.T, everystateBin, name string, obs []kvPipelineObs, maxLSN, hidden int, want shardConformRejection) {
	t.Helper()
	tracePath := writeKVPipelineTrace(t, name, obs)
	verdict, raw := runShardEverystateVerdict(t, everystateBin, kvPipelineConformArgs(t, tracePath, maxLSN, hidden))
	if verdict.Status == "ok" {
		t.Fatalf("corrupt trace %s conformed:\n%s", name, raw)
	}
	requireShardVerdictRejects(t, name, verdict, raw, want, hidden > 0)
	t.Logf("mutated cluster trace %s rejected at line %d: %s", name, verdict.Line, verdict.Message)
}

// kvReadyForReclaim checks both applied LSNs.  the engine advances before
// the apply trace returns.  reclaim uses the runtime LSN, which advances
// after the trace returns.
func kvReadyForReclaim(kv *KVGroup, target uint64) bool {
	return kv != nil && kv.CommittedLSN() >= target && kv.AppliedLSN() >= target &&
		kv.EngineAppliedLSN() >= target && !kv.HasPendingApply()
}

// replication retries use the simulated clock.  a synchronous write after
// follower restart can wait forever if only the caller advances that clock.
func kvClusterClockRunner(ctx context.Context, simClk *sim.SimClock) func(func(context.Context) error) error {
	return func(fn func(opCtx context.Context) error) error {
		opCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		stopCh := make(chan struct{})
		doneCh := make(chan struct{})
		go func() {
			defer close(doneCh)
			ticker := time.NewTicker(2 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-stopCh:
					return
				case <-ticker.C:
					simClk.Advance(5 * time.Millisecond)
				}
			}
		}()
		err := fn(opCtx)
		close(stopCh)
		<-doneCh
		return err
	}
}

// TestKVPipelineClusterEverystateConform drives production-shaped 3-node
// simulated clusters (both real Pebble on crashable MemFS and MemEngine, with
// live Node.kvCommitPersistLoop, KVShard.runApplyWorker, and Controller),
// records per-replica traces directly from KV.* hooks in kv_shard.go and
// node_kv.go, and checks every trace against spec/KVPipeline.tla with
// everystate conform.
func TestKVPipelineClusterEverystateConform(t *testing.T) {
	everystateBin := findKVPipelineEverystate(t)

	forEachEngine := func(t *testing.T, fn func(t *testing.T, usePebble bool)) {
		t.Run("mem", func(t *testing.T) { fn(t, false) })
		t.Run("pebble", func(t *testing.T) { fn(t, true) })
	}

	// 1. Full pipeline lifecycle with live background persist loop, apply
	// worker, WAL reclaim, planned primary transfer, power-loss crash, and
	// restart recovery.
	t.Run("Lifecycle_Transfer_Restart_Reclaim", func(t *testing.T) {
		forEachEngine(t, func(t *testing.T, usePebble bool) {
			ctx := context.Background()
			baseTime := time.Unix(kvConformBaseUnix, 0)
			baseMS := baseTime.UnixMilli()
			simClk := sim.NewSimClock(baseTime)

			var rec *kvClusterTraceRecorder
			var recMu sync.Mutex
			var trackedKey kvstore.Key
			var listKey kvstore.Key

			sink := func(ev TraceEvent) {
				recMu.Lock()
				r := rec
				recMu.Unlock()
				if r != nil {
					r.sink(ev)
				}
			}

			var preEvents []TraceEvent
			var preMu sync.Mutex
			sc := newKVSimCluster(t, kvSimClusterOpts{
				seed:                    8101,
				numKVShards:             1,
				rf:                      2,
				clock:                   simClk,
				leaseTTL:                2 * time.Second,
				maxDrift:                100 * time.Millisecond,
				reportInterval:          100 * time.Millisecond,
				kvCommitPersistInterval: 25 * time.Millisecond,
				kvSweepInterval:         10 * time.Minute,
				startController:         true,
				nodeDeadAfter:           3 * time.Second,
				stepInterval:            100 * time.Millisecond,
				usePebble:               usePebble,
				kvOverlayBytes:          2 << 20,
				kvMemTableBytes:         1 << 20,
				traceSink: func(ev TraceEvent) {
					if strings.HasPrefix(ev.Action, "KV.") {
						preMu.Lock()
						preEvents = append(preEvents, ev)
						preMu.Unlock()
					}
					sink(ev)
				},
			})

			tbl := sc.coord.Table()
			require.Len(t, tbl.KVShardIDs, 1)
			kvSID := tbl.KVShardIDs[0]
			sr0, ok := tbl.Shard(kvSID)
			require.True(t, ok)
			require.Len(t, sr0.InSync, 2)

			origPrimary := sr0.Primary
			var origFollower string
			for _, nid := range sr0.InSync {
				if nid != origPrimary {
					origFollower = nid
					break
				}
			}
			require.NotEmpty(t, origFollower)

			trackedKey = findKVKeysForShard(t, tbl, kvSID, kvstore.KindValue, "cl_conform_k", 1)[0]
			listKey = findKVKeysForShard(t, tbl, kvSID, kvstore.KindList, "cl_conform_l", 1)[0]

			r := newKVClusterTraceRecorder(t, kvSID, trackedKey, baseMS, usePebble)
			r.attach(sc, []string{origPrimary, origFollower})
			recMu.Lock()
			rec = r
			recMu.Unlock()

			// Wait for boot barrier (LSN 1) to commit, persist, and apply on both replicas.
			waitDrained := func(wantLSN uint64, desc string) {
				t.Helper()
				kvClusterWaitUntil(t, 10*time.Second, desc, func() bool {
					simClk.Advance(10 * time.Millisecond)
					for _, nid := range []string{origPrimary, origFollower} {
						n := sc.node(nid)
						if n == nil {
							return false
						}
						kv := n.KVShard(kvSID)
						if !kvReadyForReclaim(kv, wantLSN) {
							return false
						}
					}
					return true
				})
				r.snapshotNode(origPrimary)
				r.snapshotNode(origFollower)
			}

			waitDrained(1, "boot barrier applied on both replicas")

			// LSN 2: Set(trackedKey)
			m2, err := sc.client.KVSet(ctx, kvstore.SetReq{
				Key:         trackedKey,
				Value:       kvEncodeVal(2, ""),
				ExpiresAtMS: baseMS + kvEncodeTTL(2).Milliseconds(),
			})
			require.NoError(t, err)
			require.Equal(t, uint64(1), m2.Version)
			waitDrained(2, "LSN 2 applied via live persist loop")

			// LSN 3: Extend(trackedKey)
			require.NoError(t, sc.client.KVExtend(ctx, trackedKey, baseMS+kvEncodeTTL(3).Milliseconds()))

			// LSN 4: ListPush(listKey) -> Other record
			pushed, err := sc.client.KVListPush(ctx, kvstore.PushReq{
				Key:  listKey,
				Item: kvstore.Item{ID: "i-1", Value: []byte("list-item")},
			})
			require.NoError(t, err)
			require.True(t, pushed)
			waitDrained(4, "LSN 4 applied via live persist loop")

			// Reclaim shared WAL on both replicas (flushes engine + advances walCkpt).
			_, err = sc.node(origPrimary).ReclaimSharedWAL()
			require.NoError(t, err)
			_, err = sc.node(origFollower).ReclaimSharedWAL()
			require.NoError(t, err)

			// LSN 5: Delete(trackedKey)
			require.NoError(t, sc.client.KVDelete(ctx, kvstore.DeleteReq{
				Key:      trackedKey,
				Expected: new(m2.Version),
			}))

			// LSN 6: Recreate(trackedKey) -> version must strictly exceed m2.Version
			m6, err := sc.client.KVSet(ctx, kvstore.SetReq{
				Key:         trackedKey,
				Value:       kvEncodeVal(6, ""),
				ExpiresAtMS: baseMS + kvEncodeTTL(6).Milliseconds(),
			})
			require.NoError(t, err)
			require.Greater(t, m6.Version, m2.Version)
			waitDrained(6, "LSN 6 applied via live persist loop")

			// LSN 7: Planned primary transfer origPrimary -> origFollower.
			require.NoError(t, sc.node(origPrimary).executeTransferPrimary(ctx, kvSID, origFollower))
			waitDrained(7, "transfer barrier applied on both replicas")

			// Power-loss crash + restart of origPrimary (now follower) BEFORE reclaiming LSN 7,
			// so recovery replays WAL from durable disk marker up to persistedCommit.
			sc.crashNode(origPrimary, sim.PowerLossDropAll)
			sc.restartNode(origPrimary)
			kvClusterWaitUntil(t, 10*time.Second, "restarted follower unfences and converges", func() bool {
				simClk.Advance(10 * time.Millisecond)
				n := sc.node(origPrimary)
				if n == nil {
					return false
				}
				_, _ = n.SendReport(ctx)
				kv := n.KVShard(kvSID)
				return kv != nil && !kv.IsFenced() && kv.CommittedLSN() >= 7 && kv.EngineAppliedLSN() >= 7
			})
			r.snapshotNode(origPrimary)

			// LSN 8: Extend on new primary origFollower, replicated to restarted follower.
			require.NoError(t, kvClusterClockRunner(ctx, simClk)(func(opCtx context.Context) error {
				return sc.client.KVExtend(opCtx, trackedKey, baseMS+kvEncodeTTL(8).Milliseconds())
			}))
			waitDrained(8, "LSN 8 applied on both replicas")

			// Final reclaim on both replicas.
			_, err = sc.node(origPrimary).ReclaimSharedWAL()
			require.NoError(t, err)
			_, err = sc.node(origFollower).ReclaimSharedWAL()
			require.NoError(t, err)

			r.stop()
			require.Empty(t, r.readErrs)

			// Assert real hooks in kv_shard.go and node_kv.go actually fired!
			preMu.Lock()
			bootHooks := len(preEvents)
			preMu.Unlock()
			require.Positive(t, bootHooks, "expected KV.* hooks during boot")
			for _, action := range []string{
				"KV.Stage", "KV.AdvanceCommit", "KV.PersistCommit",
				"KV.StartApply", "KV.FinishApply", "KV.StartReclaim", "KV.FinishReclaim",
				"KV.Fence", "KV.Unfence", "KV.Open",
			} {
				require.Positivef(t, r.totalHookCount(action), "expected %s hook to fire during cluster simulation", action)
			}

			for _, nid := range []string{origPrimary, origFollower} {
				obs, maxLSN := r.exportTrace(nid)
				require.GreaterOrEqual(t, len(obs), 8, "replica %s trace too short", nid)
				requireKVPipelineConformDynamic(t, everystateBin, fmt.Sprintf("cluster_lifecycle_%v_%s", usePebble, nid), obs, maxLSN, kvClusterConformHiddenSteps)
			}
		})
	})

	// 2. Unplanned primary crash, follower election, uncommitted suffix
	// truncation on both the surviving follower and restarted old primary.
	t.Run("UnplannedFailover_SuffixTruncate_Restart", func(t *testing.T) {
		forEachEngine(t, func(t *testing.T, usePebble bool) {
			ctx := context.Background()
			baseTime := time.Unix(kvConformBaseUnix, 0)
			baseMS := baseTime.UnixMilli()
			simClk := sim.NewSimClock(baseTime)

			var rec *kvClusterTraceRecorder
			var recMu sync.Mutex
			sc := newKVSimCluster(t, kvSimClusterOpts{
				seed:                    8200,
				numKVShards:             1,
				rf:                      3,
				clock:                   simClk,
				leaseTTL:                2 * time.Second,
				maxDrift:                100 * time.Millisecond,
				reportInterval:          5 * time.Second,
				kvCommitPersistInterval: 20 * time.Millisecond,
				kvSweepInterval:         10 * time.Minute,
				startController:         false, // stepped deterministically via ctrl.Step
				nodeDeadAfter:           2 * time.Second,
				stepInterval:            50 * time.Millisecond,
				usePebble:               usePebble,
				kvOverlayBytes:          2 << 20,
				kvMemTableBytes:         1 << 20,
				traceSink: func(ev TraceEvent) {
					recMu.Lock()
					r := rec
					recMu.Unlock()
					if r != nil {
						r.sink(ev)
					}
				},
			})

			ctrl := NewController(sc.coord, ControllerConfig{
				Clock:         simClk,
				LeaseTTL:      2 * time.Second,
				MaxDrift:      100 * time.Millisecond,
				NodeDeadAfter: 2 * time.Second,
				StepInterval:  50 * time.Millisecond,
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

			tbl := sc.coord.Table()
			require.Len(t, tbl.KVShardIDs, 1)
			kvSID := tbl.KVShardIDs[0]
			sr0, ok := tbl.Shard(kvSID)
			require.True(t, ok)
			require.Len(t, sr0.InSync, 3)

			p0 := sr0.Primary
			var followers []string
			for _, nid := range sr0.InSync {
				if nid != p0 {
					followers = append(followers, nid)
				}
			}
			slices.Sort(followers)
			fLow, fHigh := followers[0], followers[1]

			trackedKey := findKVKeysForShard(t, tbl, kvSID, kvstore.KindValue, "failover_k", 1)[0]
			r := newKVClusterTraceRecorder(t, kvSID, trackedKey, baseMS, usePebble)
			r.attach(sc, []string{p0, fLow, fHigh})
			recMu.Lock()
			rec = r
			recMu.Unlock()

			// Wait for boot barrier LSN 1 on all 3 nodes.
			kvClusterWaitUntil(t, 10*time.Second, "boot barrier applied on all 3 nodes", func() bool {
				simClk.Advance(10 * time.Millisecond)
				for _, nid := range sc.nodeOrder {
					n := sc.node(nid)
					if n == nil {
						return false
					}
					kv := n.KVShard(kvSID)
					if kv == nil || kv.CommittedLSN() < 1 || kv.EngineAppliedLSN() < 1 || kv.HasPendingApply() {
						return false
					}
				}
				return true
			})

			// LSN 2: Committed KVSet across all 3 nodes.
			m2, err := sc.client.KVSet(ctx, kvstore.SetReq{
				Key:         trackedKey,
				Value:       kvEncodeVal(2, ""),
				ExpiresAtMS: baseMS + kvEncodeTTL(2).Milliseconds(),
			})
			require.NoError(t, err)
			require.Equal(t, uint64(1), m2.Version)
			kvClusterWaitUntil(t, 10*time.Second, "LSN 2 applied on all 3 nodes", func() bool {
				simClk.Advance(10 * time.Millisecond)
				for _, nid := range sc.nodeOrder {
					n := sc.node(nid)
					kv := n.KVShard(kvSID)
					if kv == nil || kv.CommittedLSN() < 2 || kv.EngineAppliedLSN() < 2 || kv.HasPendingApply() {
						return false
					}
				}
				return true
			})
			for _, nid := range sc.nodeOrder {
				_, _ = sc.node(nid).SendReport(ctx)
			}

			// Partition p0 <-> fLow and stage uncommitted LSN 3 on p0; it reaches
			// fHigh only and cannot commit without fLow. Keep simClk frozen here
			// so fHigh does not send a report advertising LSN 3 before p0 crashes,
			// ensuring the controller elects fLow (at LSN 2) and forces fHigh and
			// restarted p0 to truncate their uncommitted Term-1 LSN 3.
			sc.mt.Partition(sc.addrs[p0], sc.addrs[fLow])
			wCtx, wCancel := context.WithTimeout(ctx, 300*time.Millisecond)
			defer wCancel()
			uncommDone := make(chan struct{})
			go func() {
				defer close(uncommDone)
				_, _ = sc.node(p0).KVShard(kvSID).TableForKey(sc.coord.Table(), trackedKey).Set(wCtx, kvstore.SetReq{
					Key:         trackedKey,
					Value:       kvEncodeVal(3, ""),
					ExpiresAtMS: baseMS + kvEncodeTTL(3).Milliseconds(),
				})
			}()
			kvClusterWaitUntil(t, 10*time.Second, "uncommitted LSN 3 durable on p0 and fHigh", func() bool {
				return sc.node(p0).KVShard(kvSID).DurableLSN() >= 3 &&
					sc.node(fHigh).KVShard(kvSID).DurableLSN() >= 3
			})
			require.Equal(t, uint64(2), sc.node(fLow).KVShard(kvSID).DurableLSN())
			require.Equal(t, uint64(2), sc.node(p0).KVShard(kvSID).CommittedLSN())

			// Crash p0 and heal the link; restart p0 with a new BootID so the
			// controller detects a rebooted primary and elects fLow in Term 2
			// with InSync = {fLow, fHigh}.
			sc.crashNode(p0, sim.PowerLossDropAll)
			wCancel()
			<-uncommDone
			sc.mt.Heal(sc.addrs[p0], sc.addrs[fLow])
			sc.restartNode(p0)
			require.NoError(t, ctrl.Step(ctx))
			sr2, ok := sc.coord.Table().Shard(kvSID)
			require.True(t, ok)
			require.Equal(t, fLow, sr2.Primary, "controller must elect fLow so fHigh truncates uncommitted LSN 3")
			require.Equal(t, uint64(2), sr2.Term)

			// Wait for fLow to become Term 2 primary, truncate fHigh's
			// uncommitted LSN 3, commit Term 2 barrier at LSN 3, and for p0 to
			// truncate its uncommitted LSN 3 and rejoin InSync.
			kvClusterWaitUntil(t, 15*time.Second, "Term 2 election, suffix truncation, and p0 rejoin", func() bool {
				simClk.Advance(50 * time.Millisecond)
				for _, nid := range sc.nodeOrder {
					if n := sc.node(nid); n != nil {
						_, _ = n.SendReport(ctx)
					}
				}
				_ = ctrl.Step(ctx)
				sr, ok := sc.coord.Table().Shard(kvSID)
				if !ok || sr.Term < 2 || sr.MinCommittedTerm < 2 || len(sr.InSync) != 3 {
					return false
				}
				pRep := sc.node(sr.Primary).Replica(kvSID)
				if pRep == nil || !pRep.IsOpen() {
					return false
				}
				for _, nid := range sc.nodeOrder {
					kv := sc.node(nid).KVShard(kvSID)
					if kv == nil || kv.IsFenced() || kv.CommittedLSN() < 3 || kv.EngineAppliedLSN() < 3 || kv.HasPendingApply() {
						return false
					}
				}
				return true
			})

			// LSN 4: New write on Term 2 primary replicates to all 3 nodes.
			_, _ = sc.client.RefreshTable(ctx)
			m4, err := sc.client.KVSet(ctx, kvstore.SetReq{
				Key:         trackedKey,
				Value:       kvEncodeVal(4, ""),
				ExpiresAtMS: baseMS + kvEncodeTTL(4).Milliseconds(),
			})
			require.NoError(t, err)
			require.Greater(t, m4.Version, m2.Version)
			kvClusterWaitUntil(t, 10*time.Second, "LSN 4 applied on all 3 nodes", func() bool {
				simClk.Advance(10 * time.Millisecond)
				for _, nid := range sc.nodeOrder {
					kv := sc.node(nid).KVShard(kvSID)
					if !kvReadyForReclaim(kv, 4) {
						return false
					}
				}
				return true
			})
			for _, nid := range sc.nodeOrder {
				_, err := sc.node(nid).ReclaimSharedWAL()
				require.NoError(t, err)
				r.snapshotNode(nid)
			}

			r.stop()
			require.Empty(t, r.readErrs)

			// Verify truncation hooks actually fired on fHigh and/or restarted p0!
			require.Positive(t, r.totalHookCount("KV.TruncateWAL"), "expected KV.TruncateWAL hook during suffix truncation")
			require.Positive(t, r.totalHookCount("KV.TruncateOverlay"), "expected KV.TruncateOverlay hook during suffix truncation")

			// the restarted p0 rejoins in one of two ways.  a truncate from the new
			// primary removes its LSN 3, or a catchup that starts first finds the
			// diverged LSN 3 and installs a full snapshot.
			p0Truncated := r.hookCount(p0, "KV.TruncateWAL") > 0
			p0Installed := r.hookCount(p0, "KV.BeginInstall") > 0 && r.hookCount(p0, "KV.CompleteCatchupRestore") > 0
			require.True(t, p0Truncated || p0Installed, "p0 must truncate LSN 3 or install a snapshot")
			t.Logf("p0 rejoin truncated=%v installed=%v", p0Truncated, p0Installed)

			for _, nid := range []string{p0, fLow, fHigh} {
				obs, maxLSN := r.exportTrace(nid)
				require.GreaterOrEqual(t, len(obs), 6, "replica %s trace too short", nid)
				requireKVPipelineConformDynamic(t, everystateBin, fmt.Sprintf("cluster_failover_%v_%s", usePebble, nid), obs, maxLSN, kvClusterConformHiddenSteps)
			}
		})
	})

	// 3. Snapshot export during real full catchup of a wiped follower.
	t.Run("ExportSnapshot_Catchup", func(t *testing.T) {
		forEachEngine(t, func(t *testing.T, usePebble bool) {
			ctx := context.Background()
			baseTime := time.Unix(kvConformBaseUnix, 0)
			baseMS := baseTime.UnixMilli()
			simClk := sim.NewSimClock(baseTime)

			var rec *kvClusterTraceRecorder
			var recMu sync.Mutex
			sc := newKVSimCluster(t, kvSimClusterOpts{
				seed:                    8300,
				numKVShards:             1,
				rf:                      3,
				clock:                   simClk,
				leaseTTL:                2 * time.Second,
				maxDrift:                100 * time.Millisecond,
				reportInterval:          50 * time.Millisecond,
				kvCommitPersistInterval: 20 * time.Millisecond,
				kvSweepInterval:         10 * time.Minute,
				startController:         true,
				nodeDeadAfter:           1500 * time.Millisecond,
				stepInterval:            50 * time.Millisecond,
				usePebble:               usePebble,
				kvOverlayBytes:          2 << 20,
				kvMemTableBytes:         1 << 20,
				traceSink: func(ev TraceEvent) {
					recMu.Lock()
					r := rec
					recMu.Unlock()
					if r != nil {
						r.sink(ev)
					}
				},
			})

			tbl := sc.coord.Table()
			kvSID := tbl.KVShardIDs[0]
			sr0, ok := tbl.Shard(kvSID)
			require.True(t, ok)
			p0 := sr0.Primary
			var victim string
			for _, nid := range sr0.InSync {
				if nid != p0 {
					victim = nid
					break
				}
			}
			require.NotEmpty(t, victim)

			trackedKey := findKVKeysForShard(t, tbl, kvSID, kvstore.KindValue, "snap_k", 1)[0]
			r := newKVClusterTraceRecorder(t, kvSID, trackedKey, baseMS, usePebble)
			r.attach(sc, []string{p0, victim})
			recMu.Lock()
			rec = r
			recMu.Unlock()

			// Write 3 committed records on primary.
			for lsn := 2; lsn <= 4; lsn++ {
				_, err := sc.client.KVSet(ctx, kvstore.SetReq{
					Key:         trackedKey,
					Value:       kvEncodeVal(lsn, ""),
					ExpiresAtMS: baseMS + kvEncodeTTL(lsn).Milliseconds(),
				})
				require.NoError(t, err)
			}
			kvClusterWaitUntil(t, 10*time.Second, "LSN 4 applied on primary", func() bool {
				simClk.Advance(10 * time.Millisecond)
				kv := sc.node(p0).KVShard(kvSID)
				return kv != nil && kv.EngineAppliedLSN() >= 4 && !kv.HasPendingApply()
			})

			// Crash victim, shrink it from ISR, replace its disk with a blank
			// disk so full snapshot catchup is mandatory, then restart victim.
			sc.crashNode(victim, sim.PowerLossDropAll)
			srBefore, _ := sc.coord.Table().Shard(kvSID)
			require.NoError(t, sc.node(p0).Replica(kvSID).ProposeShrinkMember(ctx, victim, srBefore.Term, srBefore.Epoch))
			require.NoError(t, sc.node(p0).ReconcileTable(ctx, sc.coord.Table()))
			sc.wipeNodeDisk(victim)
			sc.restartNode(victim)

			kvClusterWaitUntil(t, 15*time.Second, "victim completes full snapshot catchup and rejoins ISR", func() bool {
				simClk.Advance(25 * time.Millisecond)
				for _, nid := range sc.nodeOrder {
					if n := sc.node(nid); n != nil {
						_, _ = n.SendReport(ctx)
					}
				}
				sr, _ := sc.coord.Table().Shard(kvSID)
				if !slices.Contains(sr.InSync, victim) || len(sr.Expanding) != 0 {
					return false
				}
				kv := sc.node(victim).KVShard(kvSID)
				return kv != nil && kv.EngineAppliedLSN() >= 4 && !kv.NeedsCatchup()
			})
			r.snapshotNode(p0)

			// One more write after catchup + reclaim on primary.
			err := sc.client.KVExtend(ctx, trackedKey, baseMS+kvEncodeTTL(5).Milliseconds())
			require.NoError(t, err)
			kvClusterWaitUntil(t, 10*time.Second, "LSN 5 applied on primary", func() bool {
				simClk.Advance(10 * time.Millisecond)
				kv := sc.node(p0).KVShard(kvSID)
				return kvReadyForReclaim(kv, 5)
			})
			_, err = sc.node(p0).ReclaimSharedWAL()
			require.NoError(t, err)
			r.snapshotNode(p0)

			r.stop()
			require.Empty(t, r.readErrs)

			require.Positive(t, r.hookCount(p0, "KV.FlushEngine"), "primary must flush for snapshot")
			require.Positive(t, r.hookCount(p0, "KV.ExportSnapshot"), "primary must export snapshot")
			require.Positive(t, r.hookCount(victim, "KV.BeginInstall"), "victim must begin snapshot install")
			require.Positive(t, r.hookCount(victim, "KV.CompleteCatchupRestore"), "victim must complete snapshot restore")

			obs, maxLSN := r.exportTrace(p0)
			requireKVPipelineConformDynamic(t, everystateBin, fmt.Sprintf("cluster_export_snap_%v_%s", usePebble, p0), obs, maxLSN, kvClusterConformHiddenSteps)
		})
	})

	// 4. Always-on randomized cluster simulation conformance (2 seeds: 1 mem, 1 pebble).
	t.Run("ChaosSimulation", func(t *testing.T) {
		t.Run("mem_seed_1", func(t *testing.T) {
			runKVClusterConformChaosSeed(t, everystateBin, 1, false)
		})
		t.Run("pebble_seed_2", func(t *testing.T) {
			runKVClusterConformChaosSeed(t, everystateBin, 2, true)
		})
	})

	// 5. Negative test: mutating a real hook-recorded Pebble cluster trace must
	// be rejected by everystate conform.
	t.Run("MutatedClusterTraceRejected", func(t *testing.T) {
		obs, maxLSN := runKVClusterConformChaosSeed(t, everystateBin, 77, true)
		require.GreaterOrEqual(t, len(obs), 4)

		cloneObs := func(in []kvPipelineObs) []kvPipelineObs {
			out := make([]kvPipelineObs, len(in))
			for i, o := range in {
				st := make(map[string]any, len(o.State))
				for k, v := range o.State {
					st[k] = v
				}
				out[i] = kvPipelineObs{Action: o.Action, State: st}
			}
			return out
		}

		t.Run("engine_marker_above_persisted_commit", func(t *testing.T) {
			mut := cloneObs(obs)
			idx := len(mut) - 1
			require.Empty(t, mut[idx].Action, "cluster traces carry no action names")
			engMem := mut[idx].State["engMem"].(kvSpecEng)
			engMem.Marker = mut[idx].State["persistedCommit"].(int) + 1
			mut[idx].State["engMem"] = engMem
			requireKVPipelineRejectedDynamic(t, everystateBin, "cluster_mut_eng_above_persisted", mut, maxLSN, kvClusterConformHiddenSteps, shardConformRejection{
				Line: len(mut),
			})
		})

		t.Run("wal_ckpt_past_flushed_disk_marker", func(t *testing.T) {
			mut := cloneObs(obs)
			idx := len(mut) - 1
			engDisk := mut[idx].State["engDisk"].(kvSpecEng)
			mut[idx].State["walCkpt"] = engDisk.Marker + 2
			requireKVPipelineRejectedDynamic(t, everystateBin, "cluster_mut_ckpt_past_disk", mut, maxLSN, kvClusterConformHiddenSteps, shardConformRejection{
				Line: len(mut),
			})
		})
	})
}

// TestKVPipelineClusterConformChaos runs N randomized production-shape Pebble
// cluster simulation seeds when -statestore.kv.conform.chaos=N is set, checking
// every KV replica's hook-recorded trace against spec/KVPipeline.tla.
func TestKVPipelineClusterConformChaos(t *testing.T) {
	seeds := *flagKVClusterConformChaos
	if seeds <= 0 {
		t.Skip("set -statestore.kv.conform.chaos=N to run N seeds")
	}
	everystateBin := findKVPipelineEverystate(t)
	for i := range seeds {
		seed := uint64(i + 1)
		t.Run(fmt.Sprintf("seed_%04d", seed), func(t *testing.T) {
			runKVClusterConformChaosSeed(t, everystateBin, seed, true)
		})
	}
}

func runKVClusterConformChaosSeed(t *testing.T, everystateBin string, seed uint64, usePebble bool) ([]kvPipelineObs, int) {
	t.Helper()
	ctx := context.Background()
	rng := rand.New(rand.NewPCG(seed*104_729+17, seed+99))
	baseTime := time.Unix(kvConformBaseUnix, 0)
	baseMS := baseTime.UnixMilli()
	simClk := sim.NewSimClock(baseTime)

	var rec *kvClusterTraceRecorder
	var recMu sync.Mutex
	sc := newKVSimCluster(t, kvSimClusterOpts{
		seed:                    9000 + seed*100,
		numKVShards:             1,
		rf:                      2,
		clock:                   simClk,
		leaseTTL:                2 * time.Second,
		maxDrift:                100 * time.Millisecond,
		reportInterval:          60 * time.Millisecond,
		kvCommitPersistInterval: 20 * time.Millisecond,
		kvSweepInterval:         10 * time.Minute,
		startController:         true,
		nodeDeadAfter:           3 * time.Second,
		stepInterval:            60 * time.Millisecond,
		usePebble:               usePebble,
		kvOverlayBytes:          2 << 20,
		kvMemTableBytes:         1 << 20,
		traceSink: func(ev TraceEvent) {
			recMu.Lock()
			r := rec
			recMu.Unlock()
			if r != nil {
				r.sink(ev)
			}
		},
	})

	tbl := sc.coord.Table()
	require.Len(t, tbl.KVShardIDs, 1)
	kvSID := tbl.KVShardIDs[0]
	sr0, ok := tbl.Shard(kvSID)
	require.True(t, ok)
	replicas := slices.Clone(sr0.InSync)
	require.Len(t, replicas, 2)

	trackedKey := findKVKeysForShard(t, tbl, kvSID, kvstore.KindValue, fmt.Sprintf("chaos_k_%d", seed), 1)[0]
	listKey := findKVKeysForShard(t, tbl, kvSID, kvstore.KindList, fmt.Sprintf("chaos_l_%d", seed), 1)[0]

	r := newKVClusterTraceRecorder(t, kvSID, trackedKey, baseMS, usePebble)
	r.attach(sc, replicas)
	recMu.Lock()
	rec = r
	recMu.Unlock()

	waitSynced := func(desc string) uint64 {
		t.Helper()
		var target uint64
		kvClusterWaitUntil(t, 10*time.Second, desc, func() bool {
			simClk.Advance(10 * time.Millisecond)
			sr, ok := sc.coord.Table().Shard(kvSID)
			if !ok || len(sr.InSync) < 2 {
				return false
			}
			pNode := sc.node(sr.Primary)
			if pNode == nil || pNode.KVShard(kvSID) == nil {
				return false
			}
			target = pNode.KVShard(kvSID).CommittedLSN()
			if target == 0 {
				return false
			}
			for _, nid := range sr.InSync {
				n := sc.node(nid)
				if n == nil {
					return false
				}
				kv := n.KVShard(kvSID)
				if !kvReadyForReclaim(kv, target) || kv.IsFenced() {
					return false
				}
			}
			return true
		})
		return target
	}

	waitSynced("initial boot barrier drained")
	for _, nid := range replicas {
		r.snapshotNode(nid)
	}

	runWithClock := kvClusterClockRunner(ctx, simClk)

	// Track key presence so randomized ops stay meaningful (Set, Extend,
	// Delete, ListPush, Reclaim, TransferPrimary, Crash+Restart) within a
	// compact LSN window (~10-14 LSNs).
	present := false
	listSeq := 0
	for step := 0; step < 9; step++ {
		sr, _ := sc.coord.Table().Shard(kvSID)
		curLSN := int(sc.node(sr.Primary).KVShard(kvSID).DurableLSN())
		nextLSN := curLSN + 1

		switch rng.IntN(7) {
		case 0, 1: // KVSet trackedKey
			err := runWithClock(func(opCtx context.Context) error {
				_, err := sc.client.KVSet(opCtx, kvstore.SetReq{
					Key:         trackedKey,
					Value:       kvEncodeVal(nextLSN, ""),
					ExpiresAtMS: baseMS + kvEncodeTTL(nextLSN).Milliseconds(),
				})
				return err
			})
			require.NoError(t, err)
			present = true
		case 2: // KVExtend trackedKey (or KVSet if absent)
			if present {
				err := runWithClock(func(opCtx context.Context) error {
					return sc.client.KVExtend(opCtx, trackedKey, baseMS+kvEncodeTTL(nextLSN).Milliseconds())
				})
				require.NoError(t, err)
			} else {
				err := runWithClock(func(opCtx context.Context) error {
					_, err := sc.client.KVSet(opCtx, kvstore.SetReq{
						Key:         trackedKey,
						Value:       kvEncodeVal(nextLSN, ""),
						ExpiresAtMS: baseMS + kvEncodeTTL(nextLSN).Milliseconds(),
					})
					return err
				})
				require.NoError(t, err)
				present = true
			}
		case 3: // KVDelete trackedKey (or KVSet if absent)
			if present {
				err := runWithClock(func(opCtx context.Context) error {
					return sc.client.KVDelete(opCtx, kvstore.DeleteReq{Key: trackedKey})
				})
				require.NoError(t, err)
				present = false
			} else {
				err := runWithClock(func(opCtx context.Context) error {
					_, err := sc.client.KVSet(opCtx, kvstore.SetReq{
						Key:         trackedKey,
						Value:       kvEncodeVal(nextLSN, ""),
						ExpiresAtMS: baseMS + kvEncodeTTL(nextLSN).Milliseconds(),
					})
					return err
				})
				require.NoError(t, err)
				present = true
			}
		case 4: // KVListPush (Other record on same shard)
			listSeq++
			err := runWithClock(func(opCtx context.Context) error {
				_, err := sc.client.KVListPush(opCtx, kvstore.PushReq{
					Key:  listKey,
					Item: kvstore.Item{ID: fmt.Sprintf("e-%d", listSeq), Value: []byte("item")},
				})
				return err
			})
			require.NoError(t, err)
		case 5: // Planned transfer to follower
			var target string
			for _, nid := range sr.InSync {
				if nid != sr.Primary {
					target = nid
					break
				}
			}
			if target != "" {
				err := runWithClock(func(opCtx context.Context) error {
					return sc.node(sr.Primary).executeTransferPrimary(opCtx, kvSID, target)
				})
				require.NoError(t, err)
				_, _ = sc.client.RefreshTable(ctx)
			}
		case 6: // Crash & restart follower (power loss + recovery)
			var follower string
			for _, nid := range sr.InSync {
				if nid != sr.Primary {
					follower = nid
					break
				}
			}
			if follower != "" {
				sc.crashNode(follower, sim.PowerLossDropAll)
				sc.restartNode(follower)
				kvClusterWaitUntil(t, 10*time.Second, "restarted follower recovers", func() bool {
					simClk.Advance(15 * time.Millisecond)
					if n := sc.node(follower); n != nil {
						_, _ = n.SendReport(ctx)
						if kv := n.KVShard(kvSID); kv != nil && !kv.IsFenced() {
							return true
						}
					}
					return false
				})
			}
		}

		// Periodically drain and reclaim WAL.
		if step%2 == 1 {
			waitSynced(fmt.Sprintf("step %d drained", step))
			for _, nid := range replicas {
				if n := sc.node(nid); n != nil {
					_, err := n.ReclaimSharedWAL()
					require.NoError(t, err)
				}
			}
		} else {
			simClk.Advance(25 * time.Millisecond)
		}
	}

	waitSynced("final chaos drain")
	for _, nid := range replicas {
		_, err := sc.node(nid).ReclaimSharedWAL()
		require.NoError(t, err)
		r.snapshotNode(nid)
	}
	r.stop()
	require.Empty(t, r.readErrs)

	var firstObs []kvPipelineObs
	var firstMaxLSN int
	for i, nid := range replicas {
		obs, maxLSN := r.exportTrace(nid)
		require.GreaterOrEqual(t, len(obs), 4, "chaos seed %d replica %s trace too short", seed, nid)
		requireKVPipelineConformDynamic(t, everystateBin, fmt.Sprintf("cluster_chaos_s%d_%v_%s", seed, usePebble, nid), obs, maxLSN, kvClusterConformHiddenSteps)
		if i == 0 {
			firstObs = obs
			firstMaxLSN = maxLSN
		}
	}
	return firstObs, firstMaxLSN
}
