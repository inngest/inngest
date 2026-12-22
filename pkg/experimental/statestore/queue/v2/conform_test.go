package queuev2_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	queuev2 "github.com/inngest/inngest/pkg/experimental/statestore/queue/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

type queueV2ConformObs struct {
	Action string         `json:"action,omitempty"`
	Params []any          `json:"params,omitempty"`
	State  map[string]any `json:"state,omitempty"`
}

// probeCountingBackend wraps a coldstore.IndexBackend to independently count
// any 0x7B (exact item) or 0x79 (order) index probes executed while a replica
// is applying replicated envelopes as a Follower.
type probeCountingBackend struct {
	inner               coldstore.IndexBackend
	trackFollower       atomic.Bool
	inApply             atomic.Int32
	followerExactProbes atomic.Uint64
	followerAllProbes   atomic.Uint64
}

func (b *probeCountingBackend) Get(key []byte) ([]byte, bool, error) {
	if b.trackFollower.Load() && len(key) > 0 &&
		(key[0] == coldstore.FamilyExactItem || key[0] == coldstore.FamilyOrder) {
		b.followerAllProbes.Add(1)
		if b.inApply.Load() == 0 {
			b.followerExactProbes.Add(1)
		}
	}
	return b.inner.Get(key)
}

func (b *probeCountingBackend) NewIter(lower, upper []byte) (coldstore.IndexIter, error) {
	if b.trackFollower.Load() && len(lower) > 0 &&
		(lower[0] == coldstore.FamilyExactItem || lower[0] == coldstore.FamilyOrder) {
		b.followerAllProbes.Add(1)
		if b.inApply.Load() == 0 {
			b.followerExactProbes.Add(1)
		}
	}
	return b.inner.NewIter(lower, upper)
}

func (b *probeCountingBackend) Apply(fn func(w coldstore.IndexWriter) error, lsn uint64) error {
	b.inApply.Add(1)
	defer b.inApply.Add(-1)
	return b.inner.Apply(fn, lsn)
}

func (b *probeCountingBackend) Flush(ctx context.Context) error {
	return b.inner.Flush(ctx)
}

func (b *probeCountingBackend) IngestSortedSST(ctx context.Context, iter pebblepool.EntryIterator, opts pebblepool.IngestOptions) (pebblepool.IngestStats, error) {
	return b.inner.IngestSortedSST(ctx, iter, opts)
}

// readCountingFS wraps a sys.FileStore to independently count any coldlog
// segment Pread calls executed while a replica is applying envelopes as a Follower.
type readCountingFS struct {
	inner             sys.FileStore
	trackFollower     atomic.Bool
	followerColdReads atomic.Uint64
}

type readCountingFile struct {
	inner  sys.File
	name   string
	parent *readCountingFS
}

func (f *readCountingFile) Pread(p []byte, off int64) (int, error) {
	if f.parent.trackFollower.Load() && strings.HasPrefix(f.name, "seg-") && strings.HasSuffix(f.name, ".dat") {
		f.parent.followerColdReads.Add(1)
	}
	return f.inner.Pread(p, off)
}

func (f *readCountingFile) Pwrite(p []byte, off int64) (int, error) { return f.inner.Pwrite(p, off) }
func (f *readCountingFile) Fdatasync() error                        { return f.inner.Fdatasync() }
func (f *readCountingFile) Truncate(size int64) error               { return f.inner.Truncate(size) }
func (f *readCountingFile) Size() (int64, error)                    { return f.inner.Size() }
func (f *readCountingFile) Close() error                            { return f.inner.Close() }

func (fs *readCountingFS) Open(name string) (sys.File, error) {
	f, err := fs.inner.Open(name)
	if err != nil {
		return nil, err
	}
	return &readCountingFile{inner: f, name: name, parent: fs}, nil
}

func (fs *readCountingFS) Remove(name string) error { return fs.inner.Remove(name) }
func (fs *readCountingFS) Rename(oldName, newName string) error {
	return fs.inner.Rename(oldName, newName)
}
func (fs *readCountingFS) List() ([]string, error) { return fs.inner.List() }
func (fs *readCountingFS) SyncDir() error          { return fs.inner.SyncDir() }

func findQueueV2Everystate(t testing.TB) string {
	t.Helper()
	if p, err := exec.LookPath("everystate"); err == nil && p != "" {
		return p
	}
	const brewPath = "/opt/homebrew/bin/everystate"
	if _, err := os.Stat(brewPath); err == nil {
		return brewPath
	}
	if os.Getenv("CI") != "" || os.Getenv("REQUIRE_EVERYSTATE") != "" {
		t.Fatalf("everystate binary not found in PATH (required when CI or REQUIRE_EVERYSTATE is set)")
		return ""
	}
	t.Skipf("everystate binary not found in PATH; install everystate or set REQUIRE_EVERYSTATE=1")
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

func writeConformTrace(t testing.TB, name string, obs []queueV2ConformObs) string {
	t.Helper()
	dir := t.TempDir()
	var sb strings.Builder
	for _, o := range obs {
		b, err := json.Marshal(o)
		if err != nil {
			t.Fatalf("marshal trace obs: %v", err)
		}
		sb.Write(b)
		sb.WriteByte('\n')
	}
	p := filepath.Join(dir, strings.ReplaceAll(name, "/", "_")+".jsonl")
	if err := os.WriteFile(p, []byte(sb.String()), 0o600); err != nil {
		t.Fatalf("write trace: %v", err)
	}
	return p
}

func runQueueV2Conform(t testing.TB, everystateBin, specFile, cfgFile, tracePath string) (string, error) {
	t.Helper()
	specDir := queueSpecDir(t)
	cmd := exec.Command(
		everystateBin,
		"conform",
		"-hidden", "0",
		"-limit", "250000",
		"-config", filepath.Join(specDir, cfgFile),
		"-trace", tracePath,
		filepath.Join(specDir, specFile),
	)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func requireQueueV2Conform(t testing.TB, everystateBin, name, specFile, cfgFile string, obs []queueV2ConformObs) {
	t.Helper()
	tracePath := writeConformTrace(t, name, obs)
	out, err := runQueueV2Conform(t, everystateBin, specFile, cfgFile, tracePath)
	if err != nil {
		raw, _ := os.ReadFile(tracePath)
		t.Fatalf("everystate conform -hidden 0 failed for %s (%v):\n%s\ntrace:\n%s",
			name, err, out, string(raw))
	}
	summary := strings.SplitN(strings.TrimSpace(out), "\n", 2)[0]
	t.Logf("%s (%d real observations, -hidden 0): %s", name, len(obs), summary)
}

func requireQueueV2ConformRejected(t testing.TB, everystateBin, name, specFile, cfgFile string, obs []queueV2ConformObs) {
	t.Helper()
	tracePath := writeConformTrace(t, name, obs)
	out, err := runQueueV2Conform(t, everystateBin, specFile, cfgFile, tracePath)
	if err == nil {
		t.Fatalf("expected negative control %s to be rejected by everystate conform -hidden 0, but it passed:\n%s", name, out)
	}
	t.Logf("%s negative control rejected as expected: %s", name, strings.SplitN(strings.TrimSpace(out), "\n", 2)[0])
}

// ColdlogRelocationGC.tla real code-driven conformance harness (-hidden 0).

type conformNode struct {
	name     string
	rawFS    *sim.SimFS
	fsWrap   *readCountingFS
	ioPool   *sys.IOPool
	readPool *coldlog.ReadBufferPool
	clog     *coldlog.Store
	memPool  *pebblepool.MemPool
	memPart  *pebblepool.MemPartitionHandle
	idxWrap  *probeCountingBackend
	cstore   *coldstore.Store
	part     *queuev2.Partition

	// Normalized TLA+ SegID (1..3) <-> physical coldlog SegmentID mapping.
	physToTLA          map[uint64]int
	tlaToPhys          map[int]uint64
	segItems           [4][]int
	readPins           [4][]*coldlog.ReadPin
	snapPins           [4][]*coldlog.SnapshotPin
	deferredRecyclePin [4]*coldlog.ReadPin
	movePinH           *coldlog.MovePin

	// Historical identity/generation metadata (itemState, localRef, segState,
	// and all pin counts are read directly from real engine/storage state).
	itemEnqSeq   [3]int
	leaseGen     [3]int
	lastLocalRef [3]int
	tokens       [3]queue.LogicalLeaseToken
}

func newConformNode(t *testing.T, name string, seed uint64, clk *sim.SimClock, partID partition.PartitionID, role queuev2.Role, onEnv func(partition.MutationEnvelope) error) *conformNode {
	t.Helper()
	ctx := context.Background()
	rawFS := sim.NewSimFS(sim.NewRand(seed))
	rawFS.SetRequireAlignedIO(coldlog.PageSize)
	fsWrap := &readCountingFS{inner: rawFS}
	ioPool := sys.NewIOPool(0, true)
	rp, err := coldlog.NewReadBufferPool(coldlog.ReadBufferPoolConfig{
		MaxNodeBytes:   4 << 20,
		MaxTenantBytes: 2 << 20,
	})
	if err != nil {
		t.Fatalf("ReadBufferPool(%s): %v", name, err)
	}
	clog, err := coldlog.Open(coldlog.Config{
		FS:                 fsWrap,
		Clock:              clk,
		IOPool:             ioPool,
		ReadPool:           rp,
		PartitionID:        uint32(partID),
		Epoch:              1,
		SegmentTargetBytes: 256 << 10,
		FlushThreshold:     4 << 10,
	})
	if err != nil {
		t.Fatalf("coldlog.Open(%s): %v", name, err)
	}
	mp, err := pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, clk)
	if err != nil {
		t.Fatalf("NewMemPool(%s): %v", name, err)
	}
	mh, err := mp.CreatePartition(ctx, 1, partID, 1)
	if err != nil {
		t.Fatalf("CreatePartition(%s): %v", name, err)
	}
	idxWrap := &probeCountingBackend{inner: coldstore.NewMemBackend(mh)}
	cs, err := coldstore.Open(coldstore.Config{
		ColdLog:             clog,
		Index:               idxWrap,
		Clock:               clk,
		DirectColdLeadMS:    60_000,
		DisableAutoSSTFlush: true,
	})
	if err != nil {
		t.Fatalf("coldstore.Open(%s): %v", name, err)
	}
	p, err := queuev2.Open(ctx, queuev2.Config{
		PartitionID:      partID,
		OwnershipEpoch:   1,
		Role:             role,
		ColdStore:        cs,
		Index:            idxWrap,
		FS:               fsWrap,
		Clock:            clk,
		DirectColdLeadMS: 60_000,
		OnEnvelope:       onEnv,
	})
	if err != nil {
		t.Fatalf("queuev2.Open(%s): %v", name, err)
	}
	n := &conformNode{
		name:      name,
		rawFS:     rawFS,
		fsWrap:    fsWrap,
		ioPool:    ioPool,
		readPool:  rp,
		clog:      clog,
		memPool:   mp,
		memPart:   mh,
		idxWrap:   idxWrap,
		cstore:    cs,
		part:      p,
		physToTLA: make(map[uint64]int),
		tlaToPhys: make(map[int]uint64),
	}
	t.Cleanup(func() {
		for s := 1; s <= 3; s++ {
			for _, rp := range n.readPins[s] {
				rp.Release()
			}
			for _, sp := range n.snapPins[s] {
				n.clog.FinishPinSnapshot(sp)
			}
			if n.deferredRecyclePin[s] != nil {
				n.deferredRecyclePin[s].Release()
				n.deferredRecyclePin[s] = nil
			}
		}
		if n.movePinH != nil {
			n.movePinH.Release()
		}
		_ = n.part.Close()
		_ = n.cstore.Close()
		_ = n.clog.Close()
		_ = n.memPart.Close()
		_ = n.memPool.Close()
		n.ioPool.Close()
		n.readPool.Close()
	})
	return n
}

func (n *conformNode) normSeg(phys uint64) int {
	if s, ok := n.physToTLA[phys]; ok {
		return s
	}
	for s := 1; s <= 3; s++ {
		if _, used := n.tlaToPhys[s]; !used {
			n.physToTLA[phys] = s
			n.tlaToPhys[s] = phys
			return s
		}
	}
	panic(fmt.Sprintf("node %s out of normalized SegIDs for phys=%d", n.name, phys))
}

func addUniqueInt(s []int, v int) []int {
	if !slices.Contains(s, v) {
		s = append(s, v)
		slices.Sort(s)
	}
	return s
}

type pendingRepEntry struct {
	op         string
	item       int
	enqueueSeq int
	env        partition.MutationEnvelope
}

type relocOutcome struct {
	res coldstore.RelocateResult
	err error
}

type coldlogConformHarness struct {
	t      *testing.T
	ctx    context.Context
	clk    *sim.SimClock
	ptr    queue.PointerKey
	partID partition.PartitionID
	atMS   [3]int64
	keys   [3]queue.ItemKey
	ids    [3][]byte
	pays   [3][]byte

	nodes  map[string]*conformNode
	owner  string
	nextSq int
	repLog []pendingRepEntry

	// Real in-flight coldstore.RelocateSegment synchronization.
	relocActive  bool
	relocNode    string
	relocSrc     int
	relocDst     int
	relocCopied  []int
	relocResume  chan error
	relocDone    chan relocOutcome
	relocPhysSrc uint64

	moveState       string
	moveSrc         string
	moveNeeded      []int
	moveTransferred []int
	moveItemSrcSeg  [3]int

	requeuesSoFar     int
	relocationsSoFar  int
	snapsSoFar        int
	lazyResolvesSoFar int
	failoversSoFar    int
	movesStarted      int

	capturedEnv     *partition.MutationEnvelope
	negAllowInvalid bool
	obs             []queueV2ConformObs
}

func newColdlogConformHarness(t *testing.T) *coldlogConformHarness {
	t.Helper()
	clk := sim.NewSimClock(time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC))
	var ptr queue.PointerKey
	binary.BigEndian.PutUint64(ptr.Scope.L1[0:8], 1)
	binary.BigEndian.PutUint64(ptr.Scope.L4[0:8], 1)
	ptr.BucketVer = 1
	ptr.BucketID = 1
	ptr.KeyHash = 1

	h := &coldlogConformHarness{
		t:         t,
		ctx:       context.Background(),
		clk:       clk,
		ptr:       ptr,
		partID:    1,
		nodes:     make(map[string]*conformNode),
		owner:     "Primary",
		relocNode: "None",
		moveState: "Idle",
		moveSrc:   "None",
	}

	onEnv := func(env partition.MutationEnvelope) error {
		cp := env
		h.capturedEnv = &cp
		return nil
	}
	h.nodes["Primary"] = newConformNode(t, "Primary", 101, clk, 1, queuev2.RolePrimary, onEnv)
	h.nodes["Follower"] = newConformNode(t, "Follower", 102, clk, 1, queuev2.RoleFollower, onEnv)
	h.nodes["MoveDst"] = newConformNode(t, "MoveDst", 103, clk, 1, queuev2.RoleFollower, nil)
	// Register after node cleanups (LIFO) so any paused RelocateSegment goroutine
	// is unblocked BEFORE cstore.Close() waits on opWG.
	t.Cleanup(func() {
		if h.relocActive && h.relocResume != nil {
			select {
			case h.relocResume <- errors.New("test-cleanup"):
			default:
			}
			if h.relocDone != nil {
				<-h.relocDone
			}
		}
	})

	now := clk.NowMS()
	for i := 1; i <= 2; i++ {
		h.ids[i] = []byte(fmt.Sprintf("cold-item-%d", i))
		h.keys[i] = queue.HashItemID(h.ids[i])
		h.pays[i] = bytes.Repeat([]byte{byte('A' + i)}, 256)
		// Same future bucket so items land in the same coldlog stream until sealed.
		h.atMS[i] = now + 120_000 + int64(i)
	}

	h.obs = append(h.obs, queueV2ConformObs{State: h.readState()})
	return h
}

func (h *coldlogConformHarness) lookupQIDForObserver(n *conformNode) (uint64, bool) {
	if qid, ok := n.part.LookupQueueID(h.ptr); ok {
		return qid, true
	}
	// While MoveDst is staging segments before CommitMoveDurable restores the
	// partition checkpoint, its imported Pebble keys use the source QueueID.
	if n.name == "MoveDst" && h.moveSrc != "None" {
		if qid, ok := h.nodes[h.moveSrc].part.LookupQueueID(h.ptr); ok {
			return qid, true
		}
	}
	return 0, false
}

// readNodeItemReal queries the real Partition + coldstore to derive itemState
// and localRef directly from storage/engine state (not shadow arrays).
func (h *coldlogConformHarness) readNodeItemReal(n *conformNode, item int) (state string, localRef int) {
	h.t.Helper()
	if n.itemEnqSeq[item] == 0 {
		return "Absent", 0
	}
	_, leased := n.part.GetInProg(h.keys[item])
	qid, hasQID := h.lookupQIDForObserver(n)
	if !hasQID {
		if leased {
			h.t.Fatalf("%s has leased item %d without QueueID", n.name, item)
		}
		return "Acked", n.lastLocalRef[item]
	}
	ref, ok, err := n.cstore.ResolveExactItem(h.ctx, qid, h.keys[item], uint64(n.itemEnqSeq[item]))
	if err != nil {
		h.t.Fatalf("%s ResolveExactItem(item=%d): %v", n.name, item, err)
	}
	if leased {
		if !ok {
			if h.negAllowInvalid {
				return "Leased", 0
			}
			h.t.Fatalf("%s leased item %d missing from coldstore exact index", n.name, item)
		}
		tlaSeg := n.normSeg(ref.SegmentID)
		n.lastLocalRef[item] = tlaSeg
		return "Leased", tlaSeg
	}
	if ok {
		tlaSeg := n.normSeg(ref.SegmentID)
		n.lastLocalRef[item] = tlaSeg
		return "Queued", tlaSeg
	}
	return "Acked", n.lastLocalRef[item]
}

func (h *coldlogConformHarness) readState() map[string]any {
	h.t.Helper()
	nodeNames := []string{"Primary", "Follower", "MoveDst"}
	itemState := make(map[string]any, 3)
	itemEnqSeq := make(map[string]any, 3)
	leaseGen := make(map[string]any, 3)
	segState := make(map[string]any, 3)
	segItems := make(map[string]any, 3)
	localRef := make(map[string]any, 3)
	readPins := make(map[string]any, 3)
	snapPins := make(map[string]any, 3)
	movePins := make(map[string]any, 3)

	for _, nm := range nodeNames {
		n := h.nodes[nm]
		isMap := make(map[string]any, 2)
		eqMap := make(map[string]any, 2)
		lgMap := make(map[string]any, 2)
		lrMap := make(map[string]any, 2)
		for i := 1; i <= 2; i++ {
			k := strconv.Itoa(i)
			st, lr := h.readNodeItemReal(n, i)
			isMap[k] = st
			eqMap[k] = n.itemEnqSeq[i]
			lgMap[k] = n.leaseGen[i]
			lrMap[k] = lr
		}

		// Cross-check PointerCounts on Primary/Follower when pointer exists.
		if nm != "MoveDst" || h.moveState == "Committed" {
			if _, ok := n.part.LookupQueueID(h.ptr); ok {
				hotCnt, coldCnt, inProgCnt, _, _, found := n.part.PointerCounts(h.ptr)
				if !found {
					h.t.Fatalf("%s PointerCounts missing", nm)
				}
				if hotCnt != 0 {
					h.t.Fatalf("%s unexpected hotCnt=%d in direct-to-cold trace", nm, hotCnt)
				}
				wantQueued := 0
				wantLeased := 0
				for i := 1; i <= 2; i++ {
					st := isMap[strconv.Itoa(i)].(string)
					if st == "Queued" {
						wantQueued++
					}
					if st == "Leased" {
						wantLeased++
					}
				}
				if int(inProgCnt) != wantLeased {
					h.t.Fatalf("%s real InProgCount=%d != wantLeased=%d", nm, inProgCnt, wantLeased)
				}
				if int(coldCnt) != wantQueued {
					h.t.Fatalf("%s real ColdCount=%d != wantQueued=%d", nm, coldCnt, wantQueued)
				}
			}
		}

		ssMap := make(map[string]any, 3)
		siMap := make(map[string]any, 3)
		rpMap := make(map[string]any, 3)
		spMap := make(map[string]any, 3)
		mpMap := make(map[string]any, 3)
		var diskFiles map[string]struct{}
		if h.negAllowInvalid {
			if files, err := n.rawFS.List(); err == nil {
				diskFiles = make(map[string]struct{}, len(files))
				for _, fn := range files {
					diskFiles[fn] = struct{}{}
				}
			}
		}
		for s := 1; s <= 3; s++ {
			k := strconv.Itoa(s)
			phys, mapped := n.tlaToPhys[s]
			if !mapped {
				ssMap[k] = "Free"
				siMap[k] = []int{}
				rpMap[k] = 0
				spMap[k] = 0
				mpMap[k] = false
				continue
			}
			info, ok := n.clog.SegmentInfo(phys)
			if !ok {
				ssMap[k] = "Recycled"
				siMap[k] = []int{}
				rpMap[k] = 0
				spMap[k] = 0
				mpMap[k] = false
				continue
			}
			internalPins := 0
			if n.deferredRecyclePin[s] != nil {
				internalPins++
			}
			// coldstore.RelocateSegment pins the destination segment while relocation
			// is active (modeled as RelocPins(n, dst) in TLA+).
			if h.relocActive && h.relocNode == nm && s == h.relocDst {
				internalPins++
			}
			rpCount := int(info.ReadPins) - internalPins
			if rpCount != len(n.readPins[s]) {
				h.t.Fatalf("%s seg %d (phys=%d) real ReadPins=%d (minus internal=%d) != tracked=%d",
					nm, s, phys, info.ReadPins, internalPins, len(n.readPins[s]))
			}
			rpMap[k] = rpCount
			spMap[k] = int(info.SnapPins)
			mpMap[k] = info.MovePins > 0

			if diskFiles != nil {
				segFile := fmt.Sprintf("seg-%06d.dat", phys)
				if _, onDisk := diskFiles[segFile]; !onDisk {
					// Real on-disk segment file was unlinked while pins remained active.
					ssMap[k] = "Recycled"
					siMap[k] = []int{}
					continue
				}
			}
			if info.Sealed {
				ssMap[k] = "Sealed"
			} else {
				ssMap[k] = "Open"
			}
			items := n.segItems[s]
			if items == nil {
				items = []int{}
			}
			siMap[k] = slices.Clone(items)

			wantRelocPin := h.relocActive && h.relocNode == nm && s == h.relocSrc
			if (info.RelocPins > 0) != wantRelocPin {
				h.t.Fatalf("%s seg %d (phys=%d) RelocPins=%d, want active=%v", nm, s, phys, info.RelocPins, wantRelocPin)
			}
		}
		itemState[nm] = isMap
		itemEnqSeq[nm] = eqMap
		leaseGen[nm] = lgMap
		localRef[nm] = lrMap
		segState[nm] = ssMap
		segItems[nm] = siMap
		readPins[nm] = rpMap
		snapPins[nm] = spMap
		movePins[nm] = mpMap
	}

	rep := make([]map[string]any, len(h.repLog))
	for i, r := range h.repLog {
		rep[i] = map[string]any{
			"op":         r.op,
			"item":       r.item,
			"enqueueSeq": r.enqueueSeq,
		}
	}

	copied := h.relocCopied
	if copied == nil {
		copied = []int{}
	}
	needed := h.moveNeeded
	if needed == nil {
		needed = []int{}
	}
	transferred := h.moveTransferred
	if transferred == nil {
		transferred = []int{}
	}

	// Sum real Partition counters + independent storage-layer FS/Index follower
	// probes across ALL group replicas (Primary + Follower).
	var totalColdReads, totalExactProbes uint64
	for _, nm := range []string{"Primary", "Follower"} {
		rn := h.nodes[nm]
		totalColdReads += rn.part.FollowerColdPayloadReads() + rn.fsWrap.followerColdReads.Load()
		totalExactProbes += rn.part.FollowerExactIndexProbes() + rn.idxWrap.followerExactProbes.Load()
	}
	if h.negAllowInvalid {
		if totalColdReads > 1 {
			totalColdReads = 1
		}
		if totalExactProbes > 1 {
			totalExactProbes = 1
		}
	}

	return map[string]any{
		"owner":         h.owner,
		"nextSeq":       h.nextSq,
		"pendingRepLog": rep,
		"itemState":     itemState,
		"itemEnqSeq":    itemEnqSeq,
		"leaseGen":      leaseGen,
		"segState":      segState,
		"segItems":      segItems,
		"localRef":      localRef,
		"readPins":      readPins,
		"snapPins":      snapPins,
		"movePins":      movePins,
		"reloc": map[string]any{
			"active": h.relocActive,
			"node":   h.relocNode,
			"src":    h.relocSrc,
			"dst":    h.relocDst,
			"copied": slices.Clone(copied),
		},
		"followerColdReads":   int(totalColdReads),
		"followerExactProbes": int(totalExactProbes),
		"moveState":           h.moveState,
		"moveSrc":             h.moveSrc,
		"moveNeededSegs":      slices.Clone(needed),
		"moveTransferredSegs": slices.Clone(transferred),
		"moveItemSrcSeg": map[string]any{
			"1": h.moveItemSrcSeg[1],
			"2": h.moveItemSrcSeg[2],
		},
		"requeuesSoFar":     h.requeuesSoFar,
		"relocationsSoFar":  h.relocationsSoFar,
		"snapsSoFar":        h.snapsSoFar,
		"lazyResolvesSoFar": h.lazyResolvesSoFar,
		"failoversSoFar":    h.failoversSoFar,
		"movesStarted":      h.movesStarted,
	}
}

func (h *coldlogConformHarness) emit(action string, params ...any) {
	h.obs = append(h.obs, queueV2ConformObs{
		Action: action,
		Params: params,
		State:  h.readState(),
	})
}

func (h *coldlogConformHarness) resolveNodeItemSeg(n *conformNode, item int) (uint64, int) {
	h.t.Helper()
	qid, ok := h.lookupQIDForObserver(n)
	if !ok {
		h.t.Fatalf("%s missing QueueID for ptr", n.name)
	}
	ref, ok, err := n.cstore.ResolveExactItem(h.ctx, qid, h.keys[item], uint64(n.itemEnqSeq[item]))
	if err != nil || !ok {
		h.t.Fatalf("%s ResolveExactItem(item=%d): ok=%v err=%v", n.name, item, ok, err)
	}
	return ref.SegmentID, n.normSeg(ref.SegmentID)
}

func (h *coldlogConformHarness) primaryEnqueue(item int) {
	h.t.Helper()
	n := h.nodes[h.owner]
	h.capturedEnv = nil
	resp, err := n.part.Enqueue(h.ctx, queue.EnqueueReq{
		Pointer: h.ptr,
		ItemID:  h.ids[item],
		AtMS:    h.atMS[item],
		Payload: h.pays[item],
	})
	if err != nil || !resp.DirectCold || h.capturedEnv == nil {
		h.t.Fatalf("PrimaryEnqueue(%d): resp=%+v err=%v", item, resp, err)
	}
	if n.part.Arena().Stats().LiveBytes != 0 {
		h.t.Fatalf("PrimaryEnqueue(%d) allocated hot Arena bytes", item)
	}
	h.nextSq++
	n.itemEnqSeq[item] = int(resp.Seq)
	n.leaseGen[item] = 0

	physSeg, tlaSeg := h.resolveNodeItemSeg(n, item)
	n.segItems[tlaSeg] = addUniqueInt(n.segItems[tlaSeg], item)
	if len(n.segItems[tlaSeg]) >= 2 {
		// Seal when SegCap=2 reached to match ColdlogRelocationGC.cfg.
		if info, ok := n.clog.SegmentInfo(physSeg); ok && !info.Sealed {
			if _, _, err := n.clog.Seal(info.StreamKind); err != nil {
				h.t.Fatalf("Seal(%s, seg=%d): %v", n.name, physSeg, err)
			}
		}
	}

	h.repLog = append(h.repLog, pendingRepEntry{
		op:         "Enqueue",
		item:       item,
		enqueueSeq: int(resp.Seq),
		env:        *h.capturedEnv,
	})
	h.emit("PrimaryEnqueue", item)
}

func (h *coldlogConformHarness) followerApplyNext() {
	h.t.Helper()
	if len(h.repLog) == 0 {
		h.t.Fatal("empty pendingRepLog")
	}
	entry := h.repLog[0]
	h.repLog = h.repLog[1:]

	fName := "Follower"
	if h.owner == "Follower" {
		fName = "Primary"
	}
	f := h.nodes[fName]

	// Arm independent storage-layer FS and IndexBackend follower probes strictly
	// around the real Follower ApplyEnvelope call.
	prevAllProbes := f.idxWrap.followerAllProbes.Load()
	f.fsWrap.trackFollower.Store(true)
	f.idxWrap.trackFollower.Store(true)
	applyErr := f.part.ApplyEnvelope(h.ctx, entry.env)
	f.idxWrap.trackFollower.Store(false)
	f.fsWrap.trackFollower.Store(false)
	if applyErr != nil {
		h.t.Fatalf("Follower ApplyEnvelope(%s): %v", entry.op, applyErr)
	}
	if f.part.FollowerColdPayloadReads() != 0 || f.part.FollowerExactIndexProbes() != 0 ||
		f.fsWrap.followerColdReads.Load() != 0 || f.idxWrap.followerExactProbes.Load() != 0 {
		h.t.Fatalf("Follower violated zero-hydration on %s: partReads=%d partProbes=%d fsReads=%d idxProbes=%d",
			entry.op,
			f.part.FollowerColdPayloadReads(), f.part.FollowerExactIndexProbes(),
			f.fsWrap.followerColdReads.Load(), f.idxWrap.followerExactProbes.Load())
	}
	// On non-Ack ops (Enqueue, Claim, Extend, Requeue), Follower replay must
	// perform zero 0x7B/0x79 reads even inside Apply!
	if entry.op != "Ack" && f.idxWrap.followerAllProbes.Load() != prevAllProbes {
		h.t.Fatalf("Follower performed unexpected 0x7B/0x79 read on %s: delta=%d",
			entry.op, f.idxWrap.followerAllProbes.Load()-prevAllProbes)
	}

	switch entry.op {
	case "Enqueue":
		f.itemEnqSeq[entry.item] = entry.enqueueSeq
		f.leaseGen[entry.item] = 0
		physSeg, tlaSeg := h.resolveNodeItemSeg(f, entry.item)
		f.segItems[tlaSeg] = addUniqueInt(f.segItems[tlaSeg], entry.item)
		if len(f.segItems[tlaSeg]) >= 2 {
			if info, ok := f.clog.SegmentInfo(physSeg); ok && !info.Sealed {
				if _, _, err := f.clog.Seal(info.StreamKind); err != nil {
					h.t.Fatalf("Follower Seal(seg=%d): %v", physSeg, err)
				}
			}
		}
		h.emit("FollowerApplyEnqueue")

	case "Claim":
		f.leaseGen[entry.item]++
		if ip, ok := f.part.GetInProg(h.keys[entry.item]); ok {
			f.tokens[entry.item] = ip.Token
		}
		h.emit("FollowerApplyClaim")

	case "Extend":
		f.leaseGen[entry.item]++
		h.emit("FollowerApplyExtend")

	case "Requeue":
		h.emit("FollowerApplyRequeue")

	case "Ack":
		h.emit("FollowerApplyAck")
	}
}

func (h *coldlogConformHarness) primaryDeliverClaim(item int) {
	h.t.Helper()
	n := h.nodes[h.owner]
	if h.clk.NowMS() < h.atMS[item] {
		h.clk.Advance(time.Duration(h.atMS[item]-h.clk.NowMS()+10) * time.Millisecond)
	}
	physSeg, tlaSeg := h.resolveNodeItemSeg(n, item)
	rpin, err := n.clog.AcquireReadPin(physSeg)
	if err != nil {
		h.t.Fatalf("AcquireReadPin(%s, seg=%d): %v", n.name, physSeg, err)
	}
	h.capturedEnv = nil
	res, err := n.part.ClaimBatch(h.ctx, queuev2.ClaimBatchReq{
		Pointer:    h.ptr,
		MaxItems:   1,
		LeaseTTLMS: 60_000,
		ClientID:   "w",
	})
	if err != nil || len(res.Items) != 1 || res.Items[0].ItemKey != h.keys[item] {
		rpin.Release()
		h.t.Fatalf("PrimaryDeliverClaim(%d) on %s: res=%+v err=%v", item, n.name, res, err)
	}
	if !bytes.Equal(res.Items[0].Payload, h.pays[item]) {
		rpin.Release()
		h.t.Fatalf("PrimaryDeliverClaim(%d) payload mismatch", item)
	}
	if n.part.Arena().Stats().LiveBytes != 0 {
		h.t.Fatalf("PrimaryDeliverClaim(%d) allocated hot Arena bytes", item)
	}
	h.nextSq++
	n.leaseGen[item]++
	n.tokens[item] = res.Items[0].Token
	n.readPins[tlaSeg] = append(n.readPins[tlaSeg], rpin)

	if h.owner == "Primary" || h.owner == "Follower" {
		h.repLog = append(h.repLog, pendingRepEntry{
			op:         "Claim",
			item:       item,
			enqueueSeq: n.itemEnqSeq[item],
			env:        *h.capturedEnv,
		})
	}
	h.emit("PrimaryDeliverClaim", item)
}

func (h *coldlogConformHarness) releaseReadPin(nodeName string, tlaSeg int) {
	h.t.Helper()
	n := h.nodes[nodeName]
	pins := n.readPins[tlaSeg]
	if len(pins) == 0 {
		h.t.Fatalf("no read pin on %s seg %d", nodeName, tlaSeg)
	}
	pins[len(pins)-1].Release()
	n.readPins[tlaSeg] = pins[:len(pins)-1]
	h.emit("ReleaseReadPin", nodeName, tlaSeg)
}

func (h *coldlogConformHarness) primaryExtend(item int) {
	h.t.Helper()
	n := h.nodes[h.owner]
	h.capturedEnv = nil
	if err := n.part.ExtendLease(h.ctx, queuev2.ExtendLeaseReq{
		ItemKey: h.keys[item], Token: n.tokens[item], NewLeaseTTLMS: 60_000,
	}); err != nil {
		h.t.Fatalf("PrimaryExtend(%d): %v", item, err)
	}
	h.nextSq++
	n.leaseGen[item]++
	if h.owner == "Primary" || h.owner == "Follower" {
		h.repLog = append(h.repLog, pendingRepEntry{
			op:         "Extend",
			item:       item,
			enqueueSeq: n.itemEnqSeq[item],
			env:        *h.capturedEnv,
		})
	}
	h.emit("PrimaryExtend", item)
}

func (h *coldlogConformHarness) primaryRequeue(item int) {
	h.t.Helper()
	n := h.nodes[h.owner]
	h.capturedEnv = nil
	// In-place requeue (same AtMS, same pointer, unchanged Attempt) preserves replica-local segment ref.
	sameAttempt := uint32(0)
	if err := n.part.Requeue(h.ctx, queuev2.RequeueReq{
		ItemKey: h.keys[item], Token: n.tokens[item], NewAtMS: h.atMS[item], Attempt: &sameAttempt,
	}); err != nil {
		h.t.Fatalf("PrimaryRequeue(%d): %v", item, err)
	}
	h.nextSq++
	h.requeuesSoFar++
	if h.owner == "Primary" || h.owner == "Follower" {
		h.repLog = append(h.repLog, pendingRepEntry{
			op:         "Requeue",
			item:       item,
			enqueueSeq: n.itemEnqSeq[item],
			env:        *h.capturedEnv,
		})
	}
	h.emit("PrimaryRequeue", item)
}

func (h *coldlogConformHarness) primaryAck(item int) {
	h.t.Helper()
	n := h.nodes[h.owner]
	h.capturedEnv = nil
	if err := n.part.AckLease(h.ctx, queuev2.AckLeaseReq{
		ItemKey: h.keys[item], Token: n.tokens[item],
	}); err != nil {
		h.t.Fatalf("PrimaryAck(%d): %v", item, err)
	}
	h.nextSq++
	if h.owner == "Primary" || h.owner == "Follower" {
		h.repLog = append(h.repLog, pendingRepEntry{
			op:         "Ack",
			item:       item,
			enqueueSeq: n.itemEnqSeq[item],
			env:        *h.capturedEnv,
		})
	}
	h.emit("PrimaryAck", item)
}

func (h *coldlogConformHarness) failoverPromote() {
	h.t.Helper()
	h.nodes["Primary"].part.SetRole(queuev2.RoleFollower)
	h.nodes["Follower"].part.SetRole(queuev2.RolePrimary)
	h.owner = "Follower"
	h.failoversSoFar++
	h.emit("FailoverPromote")
}

func (h *coldlogConformHarness) primaryLazyResolveLeased(item int) {
	h.t.Helper()
	n := h.nodes[h.owner]
	physSeg, tlaSeg := h.resolveNodeItemSeg(n, item)
	rpin, err := n.clog.AcquireReadPin(physSeg)
	if err != nil {
		h.t.Fatalf("AcquireReadPin lazy(%s): %v", n.name, err)
	}
	got, err := n.part.ReadLeasedPayload(h.ctx, h.keys[item])
	if err != nil || !bytes.Equal(got, h.pays[item]) {
		rpin.Release()
		h.t.Fatalf("PrimaryLazyResolveLeased(%d) on %s: err=%v", item, n.name, err)
	}
	if n.part.Arena().Stats().LiveBytes != 0 {
		h.t.Fatalf("PrimaryLazyResolveLeased(%d) allocated hot Arena bytes", item)
	}
	n.readPins[tlaSeg] = append(n.readPins[tlaSeg], rpin)
	h.lazyResolvesSoFar++
	h.emit("PrimaryLazyResolveLeased", item)
}

func (h *coldlogConformHarness) sealActiveByAge(nodeName string, tlaSeg int) {
	h.t.Helper()
	n := h.nodes[nodeName]
	physSeg := n.tlaToPhys[tlaSeg]
	info, ok := n.clog.SegmentInfo(physSeg)
	if !ok {
		h.t.Fatalf("SegmentInfo(%s, %d) missing", nodeName, physSeg)
	}
	if !info.Sealed {
		if _, _, err := n.clog.Seal(info.StreamKind); err != nil {
			h.t.Fatalf("Seal(%s, %d): %v", nodeName, physSeg, err)
		}
	}
	h.emit("SealActiveByAge", nodeName, tlaSeg)
}

func (h *coldlogConformHarness) acquireSnapPin(nodeName string, tlaSeg int) {
	h.t.Helper()
	n := h.nodes[nodeName]
	pin, err := n.clog.BeginPinSnapshot()
	if err != nil {
		h.t.Fatalf("BeginPinSnapshot(%s): %v", nodeName, err)
	}
	if len(pin.SegmentIDs()) != 1 || pin.SegmentIDs()[0] != n.tlaToPhys[tlaSeg] {
		n.clog.FinishPinSnapshot(pin)
		h.t.Fatalf("BeginPinSnapshot(%s) pinned %v, expected single segment %d", nodeName, pin.SegmentIDs(), n.tlaToPhys[tlaSeg])
	}
	n.snapPins[tlaSeg] = append(n.snapPins[tlaSeg], pin)
	h.snapsSoFar++
	h.emit("AcquireSnapPin", nodeName, tlaSeg)
}

func (h *coldlogConformHarness) releaseSnapPin(nodeName string, tlaSeg int) {
	h.t.Helper()
	n := h.nodes[nodeName]
	pins := n.snapPins[tlaSeg]
	if len(pins) == 0 {
		h.t.Fatalf("no snap pin on %s seg %d", nodeName, tlaSeg)
	}
	n.clog.FinishPinSnapshot(pins[len(pins)-1])
	n.snapPins[tlaSeg] = pins[:len(pins)-1]
	h.emit("ReleaseSnapPin", nodeName, tlaSeg)
}

// beginRelocateSegment launches real coldstore.RelocateSegment in a goroutine
// and pauses via SetBeforeRelocateApplyHook AFTER Step 3 (copy + seal) and
// BEFORE Step 4 (Pebble Apply + CommitRelocate), allowing genuine live lease
// operations to interleave before CommitRelocateSegment or AbortRelocateSegment.
func (h *coldlogConformHarness) beginRelocateSegment(nodeName string, srcTLA int) {
	h.t.Helper()
	n := h.nodes[nodeName]
	physSrc := n.tlaToPhys[srcTLA]
	if info, ok := n.clog.SegmentInfo(physSrc); ok && !info.Sealed {
		if _, _, err := n.clog.Seal(info.StreamKind); err != nil {
			h.t.Fatalf("Seal before relocate: %v", err)
		}
	}
	if _, err := n.cstore.FlushPendingSST(h.ctx); err != nil {
		h.t.Fatalf("FlushPendingSST before relocate: %v", err)
	}

	var live []int
	for _, it := range n.segItems[srcTLA] {
		st, lr := h.readNodeItemReal(n, it)
		if (st == "Queued" || st == "Leased") && lr == srcTLA {
			live = append(live, it)
		}
	}
	slices.Sort(live)

	pausedCh := make(chan []uint64, 1)
	resumeCh := make(chan error, 1)
	doneCh := make(chan relocOutcome, 1)

	n.cstore.SetBeforeRelocateApplyHook(func(_ context.Context, srcID uint64, dstIDs []uint64) error {
		if srcID != physSrc {
			return fmt.Errorf("unexpected relocate src %d != %d", srcID, physSrc)
		}
		pausedCh <- slices.Clone(dstIDs)
		return <-resumeCh
	})

	go func() {
		res, err := n.cstore.RelocateSegment(h.ctx, physSrc)
		doneCh <- relocOutcome{res: res, err: err}
	}()

	var dstIDs []uint64
	select {
	case dstIDs = <-pausedCh:
	case out := <-doneCh:
		n.cstore.SetBeforeRelocateApplyHook(nil)
		h.t.Fatalf("RelocateSegment exited early before pause hook: res=%+v err=%v", out.res, out.err)
	}
	if len(dstIDs) == 0 {
		resumeCh <- errors.New("no dst seg")
		<-doneCh
		n.cstore.SetBeforeRelocateApplyHook(nil)
		h.t.Fatalf("RelocateSegment produced 0 destination segments")
	}
	dstPhys := dstIDs[0]
	dstTLA := n.normSeg(dstPhys)
	n.segItems[dstTLA] = slices.Clone(live)

	// Confirm src is relocation-pinned and localRef still points to src before commit!
	srcInfo, ok := n.clog.SegmentInfo(physSrc)
	if !ok || srcInfo.RelocPins != 1 {
		h.t.Fatalf("expected RelocPins=1 on physSrc=%d while paused, got ok=%v info=%+v", physSrc, ok, srcInfo)
	}
	dstInfo, ok := n.clog.SegmentInfo(dstPhys)
	if !ok || !dstInfo.Sealed {
		h.t.Fatalf("expected Sealed dst segment physDst=%d while paused, got ok=%v info=%+v", dstPhys, ok, dstInfo)
	}

	h.relocActive = true
	h.relocNode = nodeName
	h.relocSrc = srcTLA
	h.relocDst = dstTLA
	h.relocCopied = slices.Clone(live)
	h.relocResume = resumeCh
	h.relocDone = doneCh
	h.relocPhysSrc = physSrc
	h.relocationsSoFar++
	h.emit("BeginRelocateSegment", nodeName, srcTLA)
}

func (h *coldlogConformHarness) commitRelocateSegment() {
	h.t.Helper()
	n := h.nodes[h.relocNode]
	// Pin physSrc before CommitRelocate so coldlog's eager unlink defers to the
	// explicit RecycleSegment TLA+ step (which releases this deferral pin and
	// verifies SegmentInfo transitions ok==true -> ok==false).
	holdPin, err := n.clog.AcquireReadPin(h.relocPhysSrc)
	if err != nil {
		h.t.Fatalf("AcquireReadPin before commit relocate: %v", err)
	}
	h.relocResume <- nil
	out := <-h.relocDone
	n.cstore.SetBeforeRelocateApplyHook(nil)
	if out.err != nil {
		holdPin.Release()
		h.t.Fatalf("CommitRelocateSegment real RelocateSegment failed: %v", out.err)
	}
	n.deferredRecyclePin[h.relocSrc] = holdPin

	// Verify real Pebble 0x7B ref actually swung to dst!
	dstPhys := n.tlaToPhys[h.relocDst]
	for _, it := range h.relocCopied {
		st, lr := h.readNodeItemReal(n, it)
		if st == "Queued" || st == "Leased" {
			if lr != h.relocDst || n.tlaToPhys[lr] != dstPhys {
				h.t.Fatalf("item %d localRef=%d (phys=%d) did not swing to dst=%d (phys=%d)", it, lr, n.tlaToPhys[lr], h.relocDst, dstPhys)
			}
		}
	}

	h.relocActive = false
	h.relocNode = "None"
	h.relocSrc = 0
	h.relocDst = 0
	h.relocCopied = nil
	h.relocResume = nil
	h.relocDone = nil
	h.relocPhysSrc = 0
	h.emit("CommitRelocateSegment")
}

func (h *coldlogConformHarness) abortRelocateSegment() {
	h.t.Helper()
	n := h.nodes[h.relocNode]
	dstTLA := h.relocDst
	dstPhys := n.tlaToPhys[dstTLA]
	// Pin dstPhys before abort so RelocateSegment's defer MarkEligibleForRecycle
	// defers physical deletion to our explicit RecycleSegment step.
	holdPin, err := n.clog.AcquireReadPin(dstPhys)
	if err != nil {
		h.t.Fatalf("AcquireReadPin before abort relocate: %v", err)
	}
	abortErr := errors.New("conform-abort-relocate")
	h.relocResume <- abortErr
	out := <-h.relocDone
	n.cstore.SetBeforeRelocateApplyHook(nil)
	if !errors.Is(out.err, abortErr) {
		holdPin.Release()
		h.t.Fatalf("AbortRelocateSegment expected %v, got %v", abortErr, out.err)
	}
	n.deferredRecyclePin[dstTLA] = holdPin
	// Verify RelocPins returned to 0 and localRef stayed on src!
	srcInfo, ok := n.clog.SegmentInfo(h.relocPhysSrc)
	if !ok || srcInfo.RelocPins != 0 {
		h.t.Fatalf("expected RelocPins=0 after abort, got ok=%v info=%+v", ok, srcInfo)
	}
	h.relocActive = false
	h.relocNode = "None"
	h.relocSrc = 0
	h.relocDst = 0
	h.relocCopied = nil
	h.relocResume = nil
	h.relocDone = nil
	h.relocPhysSrc = 0
	h.emit("AbortRelocateSegment")
}

func (h *coldlogConformHarness) startMove() {
	h.t.Helper()
	src := h.nodes[h.owner]
	if _, err := src.cstore.FlushPendingSST(h.ctx); err != nil {
		h.t.Fatalf("FlushPendingSST before StartMove: %v", err)
	}
	if err := src.cstore.FlushAndSync(h.ctx); err != nil {
		h.t.Fatalf("FlushAndSync before StartMove: %v", err)
	}
	var physNeeded []uint64
	var tlaNeeded []int
	for i := 1; i <= 2; i++ {
		st, s := h.readNodeItemReal(src, i)
		if st == "Queued" || st == "Leased" {
			h.moveItemSrcSeg[i] = s
			if !slices.Contains(tlaNeeded, s) {
				tlaNeeded = append(tlaNeeded, s)
				physNeeded = append(physNeeded, src.tlaToPhys[s])
			}
		} else {
			h.moveItemSrcSeg[i] = 0
		}
	}
	slices.Sort(tlaNeeded)
	mp, err := src.clog.BeginMovePin(physNeeded)
	if err != nil {
		h.t.Fatalf("BeginMovePin: %v", err)
	}
	src.movePinH = mp
	h.moveState = "InProgress"
	h.moveSrc = h.owner
	h.moveNeeded = tlaNeeded
	h.moveTransferred = nil
	h.movesStarted++
	h.emit("StartMove")
}

// copySegmentPebbleKeys copies real Pebble 0x79, 0x7A, 0x7B, and 0x7C manifest
// entries referencing physSeg from srcIdx to dstIdx so MoveDst resolves items
// directly from its imported coldlog segment without synthesizing payloads.
func copySegmentPebbleKeys(t *testing.T, srcIdx, dstIdx coldstore.IndexBackend, physSeg uint64) {
	t.Helper()
	type kv struct{ k, v []byte }
	var toCopy []kv
	type eligPair struct {
		atMS int64
		qid  uint64
	}
	neededElig := make(map[eligPair]struct{})

	scanCopy := func(lo, hi byte, match func(k, v []byte) bool) {
		it, err := srcIdx.NewIter([]byte{lo}, []byte{hi})
		if err != nil {
			t.Fatalf("NewIter(0x%02x): %v", lo, err)
		}
		defer func() { _ = it.Close() }()
		for ok := it.First(); ok; ok = it.Next() {
			k := slices.Clone(it.LogicalKey())
			v := slices.Clone(it.Value())
			if match(k, v) {
				toCopy = append(toCopy, kv{k: k, v: v})
			}
		}
		if err := it.Error(); err != nil {
			t.Fatalf("Iter(0x%02x): %v", lo, err)
		}
	}

	scanCopy(coldstore.FamilyOrder, coldstore.FamilyOrder+1, func(k, v []byte) bool {
		ov, err := coldstore.DecodeOrderVal(v)
		if err != nil || ov.Ref.SegmentID != physSeg {
			return false
		}
		qid, atMS, _, err := coldstore.DecodeOrderKey(k)
		if err == nil {
			neededElig[eligPair{atMS: atMS, qid: qid}] = struct{}{}
		}
		return true
	})
	scanCopy(coldstore.FamilyEligibility, coldstore.FamilyEligibility+1, func(k, _ []byte) bool {
		atMS, qid, err := coldstore.DecodeEligibilityKey(k)
		if err != nil {
			return false
		}
		_, ok := neededElig[eligPair{atMS: atMS, qid: qid}]
		return ok
	})
	scanCopy(coldstore.FamilyExactItem, coldstore.FamilyExactItem+1, func(_, v []byte) bool {
		ev, err := coldstore.DecodeExactItemVal(v)
		return err == nil && ev.Ref.SegmentID == physSeg
	})
	var manKey [coldstore.SegmentManifestKeyL]byte
	coldstore.EncodeSegmentManifestKey(&manKey, physSeg)
	if raw, ok, err := srcIdx.Get(manKey[:]); err != nil {
		t.Fatalf("Get manifest %d: %v", physSeg, err)
	} else if ok {
		toCopy = append(toCopy, kv{k: slices.Clone(manKey[:]), v: slices.Clone(raw)})
	}

	if len(toCopy) == 0 {
		t.Fatalf("expected non-empty Pebble keys for transferred segment %d", physSeg)
	}
	if err := dstIdx.Apply(func(w coldstore.IndexWriter) error {
		for _, pair := range toCopy {
			if err := w.Set(pair.k, pair.v); err != nil {
				return err
			}
		}
		return nil
	}, 0); err != nil {
		t.Fatalf("dstIdx.Apply transferred keys: %v", err)
	}
}

func (h *coldlogConformHarness) transferSegmentToMoveDst(srcTLA int) {
	h.t.Helper()
	src := h.nodes[h.moveSrc]
	dst := h.nodes["MoveDst"]
	physSrc := src.tlaToPhys[srcTLA]

	// Stream the entire sealed segment byte-for-byte via ReadSegmentChunkContext
	// -> NewImportSegmentWriter -> WriteChunk -> Finalize (eof == true).
	impWriter, err := dst.clog.NewImportSegmentWriter(physSrc)
	if err != nil {
		h.t.Fatalf("MoveDst NewImportSegmentWriter(seg=%d): %v", physSrc, err)
	}
	var off int64
	for {
		chunk, eof, rerr := src.clog.ReadSegmentChunkContext(h.ctx, physSrc, off, coldlog.PageSize)
		if rerr != nil {
			_ = impWriter.Abort()
			h.t.Fatalf("ReadSegmentChunkContext(seg=%d, off=%d): %v", physSrc, off, rerr)
		}
		if len(chunk) > 0 {
			if werr := impWriter.WriteChunk(off, chunk); werr != nil {
				_ = impWriter.Abort()
				h.t.Fatalf("ImportSegmentWriter.WriteChunk(seg=%d, off=%d): %v", physSrc, off, werr)
			}
			off += int64(len(chunk))
		}
		if eof {
			break
		}
	}
	impInfo, err := impWriter.Finalize()
	if err != nil || !impInfo.Sealed || impInfo.SegmentID != physSrc {
		h.t.Fatalf("ImportSegmentWriter.Finalize(seg=%d): info=%+v err=%v", physSrc, impInfo, err)
	}

	// Copy real Pebble 0x79/0x7A/0x7B/0x7C index entries referencing physSrc and
	// rebuild MoveDst's Bloom filter so MoveDst resolves payloads directly from
	// the imported coldlog segment.
	copySegmentPebbleKeys(h.t, src.idxWrap, dst.idxWrap, physSrc)
	if err := dst.cstore.RebuildBloom(h.ctx); err != nil {
		h.t.Fatalf("MoveDst RebuildBloom: %v", err)
	}

	var segLive []int
	for i := 1; i <= 2; i++ {
		if h.moveItemSrcSeg[i] != srcTLA {
			continue
		}
		segLive = append(segLive, i)
		dst.itemEnqSeq[i] = src.itemEnqSeq[i]
		dst.leaseGen[i] = src.leaseGen[i]
	}
	dstTLA := dst.normSeg(physSrc)
	dst.segItems[dstTLA] = slices.Clone(segLive)
	// Confirm real coldstore ResolveExactItem resolves each moved item to physSrc!
	for _, i := range segLive {
		gotPhys, gotTLA := h.resolveNodeItemSeg(dst, i)
		if gotPhys != physSrc || gotTLA != dstTLA {
			h.t.Fatalf("MoveDst item %d resolved to phys=%d (tla=%d), want phys=%d (tla=%d)", i, gotPhys, gotTLA, physSrc, dstTLA)
		}
	}
	h.moveTransferred = addUniqueInt(h.moveTransferred, srcTLA)
	h.emit("TransferSegmentToMoveDst", srcTLA)
}

func (h *coldlogConformHarness) commitMoveDurable() {
	h.t.Helper()
	src := h.nodes[h.moveSrc]
	dst := h.nodes["MoveDst"]

	// Hand off Partition descriptor/inProg checkpoint from source to MoveDst
	// and copy StoreMeta (0x7C|0x04) + AppliedCutSeq (0x7C|0x08) just like a
	// real partition move snapshot transfer, so MoveDst's Open() preserves
	// imported Pebble rows until RestoreFromCheckpoint completes.
	ckpt, err := src.part.Checkpoint(h.ctx)
	if err != nil {
		h.t.Fatalf("src.part.Checkpoint during CommitMoveDurable: %v", err)
	}
	if err := dst.idxWrap.Apply(func(w coldstore.IndexWriter) error {
		var smK [coldstore.StoreMetaKeyLen]byte
		var smV [coldstore.StoreMetaValLen]byte
		if err := w.Set(coldstore.EncodeStoreMetaKey(&smK), coldstore.EncodeStoreMetaVal(&smV, src.cstore.StoreMeta())); err != nil {
			return err
		}
		var cutK [coldstore.AppliedCutSeqKeyLen]byte
		var cutV [coldstore.AppliedCutSeqValLen]byte
		return w.Set(coldstore.EncodeAppliedCutSeqKey(&cutK), coldstore.EncodeAppliedCutMetaVal(&cutV, src.cstore.AppliedCutSeq(), src.cstore.AppliedCutGen()))
	}, 0); err != nil {
		h.t.Fatalf("copy StoreMeta/AppliedCutSeq to MoveDst: %v", err)
	}

	// Reopen MoveDst's coldstore + Partition so imported Pebble manifests and
	// bloom filter load identically to a real partition move cutover.
	_ = dst.part.Close()
	_ = dst.cstore.Close()
	reCS, err := coldstore.Open(coldstore.Config{
		ColdLog:             dst.clog,
		Index:               dst.idxWrap,
		Clock:               h.clk,
		DirectColdLeadMS:    60_000,
		DisableAutoSSTFlush: true,
		SingleCut:           true,
	})
	if err != nil {
		h.t.Fatalf("MoveDst coldstore reopen during CommitMoveDurable: %v", err)
	}
	dst.cstore = reCS
	rePart, err := queuev2.Open(h.ctx, queuev2.Config{
		PartitionID:      h.partID,
		OwnershipEpoch:   1,
		Role:             queuev2.RoleFollower,
		ColdStore:        reCS,
		Index:            dst.idxWrap,
		FS:               dst.fsWrap,
		Clock:            h.clk,
		DirectColdLeadMS: 60_000,
	})
	if err != nil {
		h.t.Fatalf("MoveDst Partition reopen during CommitMoveDurable: %v", err)
	}
	dst.part = rePart
	if err := dst.part.RestoreFromCheckpoint(h.ctx, ckpt.Data); err != nil {
		h.t.Fatalf("dst.part.RestoreFromCheckpoint during CommitMoveDurable: %v", err)
	}

	if src.movePinH != nil {
		src.movePinH.Release()
		src.movePinH = nil
	}
	src.part.SetRole(queuev2.RoleFollower)
	dst.part.SetRole(queuev2.RolePrimary)
	h.owner = "MoveDst"
	h.moveState = "Committed"
	h.emit("CommitMoveDurable")
}

func (h *coldlogConformHarness) recycleSegment(nodeName string, tlaSeg int) {
	h.t.Helper()
	n := h.nodes[nodeName]
	physSeg := n.tlaToPhys[tlaSeg]
	info, okBefore := n.clog.SegmentInfo(physSeg)
	if !okBefore {
		h.t.Fatalf("RecycleSegment(%s, tla=%d phys=%d): segment missing before recycle", nodeName, tlaSeg, physSeg)
	}
	if n.deferredRecyclePin[tlaSeg] != nil {
		if !info.EligibleGC {
			h.t.Fatalf("RecycleSegment(%s, tla=%d phys=%d): expected EligibleGC=true before releasing deferred pin", nodeName, tlaSeg, physSeg)
		}
		n.deferredRecyclePin[tlaSeg].Release()
		n.deferredRecyclePin[tlaSeg] = nil
		if _, err := n.cstore.RunMaintenanceGC(h.ctx, coldstore.MaintenanceGCConfig{}); err != nil {
			h.t.Fatalf("RunMaintenanceGC(%s, %d): %v", nodeName, physSeg, err)
		}
		if _, still := n.clog.SegmentInfo(physSeg); still {
			if _, err := n.clog.RecycleEligible(); err != nil {
				h.t.Fatalf("RecycleEligible(%s, %d): %v", nodeName, physSeg, err)
			}
		}
	} else {
		retiredSource := h.moveState == "Committed" && nodeName != "MoveDst"
		if retiredSource {
			if !info.Sealed {
				if _, _, err := n.clog.Seal(info.StreamKind); err != nil {
					h.t.Fatalf("Seal before retired recycle(%s, %d): %v", nodeName, physSeg, err)
				}
			}
			deletedNow, err := n.clog.MarkEligibleForRecycle(physSeg)
			if err != nil {
				h.t.Fatalf("MarkEligibleForRecycle(%s, %d): %v", nodeName, physSeg, err)
			}
			if !deletedNow {
				if _, err := n.clog.RecycleEligible(); err != nil {
					h.t.Fatalf("RecycleEligible(%s, %d): %v", nodeName, physSeg, err)
				}
			}
		} else {
			if !info.Sealed {
				h.clk.Advance(time.Minute)
			}
			if n.part.PendingCutSize() > 0 {
				if _, err := n.part.Checkpoint(h.ctx); err != nil {
					h.t.Fatalf("Checkpoint before RunMaintenanceGC(%s, %d): %v", nodeName, physSeg, err)
				}
			}
			if _, err := n.cstore.FlushPendingSST(h.ctx); err != nil {
				h.t.Fatalf("FlushPendingSST before RunMaintenanceGC(%s, %d): %v", nodeName, physSeg, err)
			}
			if _, err := n.cstore.RunMaintenanceGC(h.ctx, coldstore.MaintenanceGCConfig{
				SealIdleAge: time.Second,
			}); err != nil {
				h.t.Fatalf("RunMaintenanceGC(%s, %d): %v", nodeName, physSeg, err)
			}
		}
	}
	if _, okAfter := n.clog.SegmentInfo(physSeg); okAfter {
		h.t.Fatalf("RecycleSegment(%s, tla=%d phys=%d): expected SegmentInfo ok==false after recycle",
			nodeName, tlaSeg, physSeg)
	}
	n.segItems[tlaSeg] = nil
	h.emit("RecycleSegment", nodeName, tlaSeg)
}

// beginRelocateViaMaintenanceGC drives real coldstore.RunMaintenanceGC to select
// and relocate srcTLA, pausing at SetBeforeRelocateApplyHook after copy+seal and
// before Pebble Apply so live operations can interleave before CommitRelocateSegment.
func (h *coldlogConformHarness) beginRelocateViaMaintenanceGC(nodeName string, srcTLA int) {
	h.t.Helper()
	n := h.nodes[nodeName]
	physSrc := n.tlaToPhys[srcTLA]
	if _, err := n.cstore.FlushPendingSST(h.ctx); err != nil {
		h.t.Fatalf("FlushPendingSST before maintenance GC relocate: %v", err)
	}

	var live []int
	for _, it := range n.segItems[srcTLA] {
		st, lr := h.readNodeItemReal(n, it)
		if (st == "Queued" || st == "Leased") && lr == srcTLA {
			live = append(live, it)
		}
	}
	slices.Sort(live)

	pausedCh := make(chan []uint64, 1)
	resumeCh := make(chan error, 1)
	doneCh := make(chan relocOutcome, 1)

	n.cstore.SetBeforeRelocateApplyHook(func(_ context.Context, srcID uint64, dstIDs []uint64) error {
		if srcID != physSrc {
			return fmt.Errorf("unexpected GC relocate src %d != %d", srcID, physSrc)
		}
		pausedCh <- slices.Clone(dstIDs)
		return <-resumeCh
	})

	go func() {
		_, err := n.cstore.RunMaintenanceGC(h.ctx, coldstore.MaintenanceGCConfig{
			RelocateLiveRatio:   0.99,
			MaxRelocateSegments: 1,
		})
		doneCh <- relocOutcome{err: err}
	}()

	var dstIDs []uint64
	select {
	case dstIDs = <-pausedCh:
	case out := <-doneCh:
		n.cstore.SetBeforeRelocateApplyHook(nil)
		h.t.Fatalf("RunMaintenanceGC exited without relocating physSrc=%d: err=%v", physSrc, out.err)
	}
	if len(dstIDs) == 0 {
		resumeCh <- errors.New("no dst seg")
		<-doneCh
		n.cstore.SetBeforeRelocateApplyHook(nil)
		h.t.Fatalf("RunMaintenanceGC produced 0 destination segments")
	}
	dstPhys := dstIDs[0]
	dstTLA := n.normSeg(dstPhys)
	n.segItems[dstTLA] = slices.Clone(live)

	srcInfo, ok := n.clog.SegmentInfo(physSrc)
	if !ok || srcInfo.RelocPins != 1 {
		h.t.Fatalf("expected RelocPins=1 on physSrc=%d during RunMaintenanceGC, got ok=%v info=%+v", physSrc, ok, srcInfo)
	}
	dstInfo, ok := n.clog.SegmentInfo(dstPhys)
	if !ok || !dstInfo.Sealed {
		h.t.Fatalf("expected Sealed dst segment physDst=%d during RunMaintenanceGC, got ok=%v info=%+v", dstPhys, ok, dstInfo)
	}

	h.relocActive = true
	h.relocNode = nodeName
	h.relocSrc = srcTLA
	h.relocDst = dstTLA
	h.relocCopied = slices.Clone(live)
	h.relocResume = resumeCh
	h.relocDone = doneCh
	h.relocPhysSrc = physSrc
	h.relocationsSoFar++
	h.emit("BeginRelocateSegment", nodeName, srcTLA)
}

func (h *coldlogConformHarness) emitDone() {
	h.t.Helper()
	h.emit("Done")
}

func TestQueueV2ColdlogConform(t *testing.T) {
	bin := findQueueV2Everystate(t)

	t.Run("FailoverRelocateLazyResolveGC", func(t *testing.T) {
		h := newColdlogConformHarness(t)
		h.primaryEnqueue(1)
		h.followerApplyNext()
		h.primaryDeliverClaim(1)
		h.followerApplyNext()
		h.releaseReadPin("Primary", 1)
		// Pause real coldstore.RelocateSegment mid-flight and interleave real Extend!
		h.beginRelocateSegment("Primary", 1)
		h.primaryExtend(1)
		h.followerApplyNext()
		h.commitRelocateSegment()
		h.recycleSegment("Primary", 1)
		h.failoverPromote()
		h.primaryLazyResolveLeased(1)
		h.releaseReadPin("Follower", 1)
		h.primaryAck(1)
		h.followerApplyNext()
		h.recycleSegment("Primary", 2)
		h.recycleSegment("Follower", 1)
		h.emitDone()
		requireQueueV2Conform(t, bin, "ColdlogRelocationGC_FailoverRelocateLazyResolveGC", "ColdlogRelocationGC.tla", "ColdlogRelocationGC.cfg", h.obs)

		// Self-check readCountingFS spy: arm trackFollower on a fresh coldlog
		// segment read and verify followerColdReads increments > 0 so filename drift
		// can never silently disarm the zero-hydration spy.
		checkNode := newConformNode(t, "SpySelfCheck", 199, h.clk, 99, queuev2.RolePrimary, nil)
		if _, err := checkNode.part.Enqueue(h.ctx, queue.EnqueueReq{
			Pointer: h.ptr, ItemID: []byte("spy-check"), AtMS: h.clk.NowMS() + 120_000, Payload: []byte("spy-payload"),
		}); err != nil {
			t.Fatalf("spy-check Enqueue: %v", err)
		}
		if err := checkNode.cstore.FlushAndSync(h.ctx); err != nil {
			t.Fatalf("spy-check FlushAndSync: %v", err)
		}
		h.clk.Advance(130 * time.Second)
		checkNode.fsWrap.trackFollower.Store(true)
		cl, err := checkNode.part.ClaimBatch(h.ctx, queuev2.ClaimBatchReq{Pointer: h.ptr, MaxItems: 1})
		checkNode.fsWrap.trackFollower.Store(false)
		if err != nil || len(cl.Items) != 1 {
			t.Fatalf("spy-check ClaimBatch: %+v err=%v", cl, err)
		}
		if checkNode.fsWrap.followerColdReads.Load() == 0 {
			t.Fatalf("readCountingFS spy self-check failed: expected followerColdReads > 0 on real coldlog Pread")
		}
	})

	t.Run("ExtendRequeueSnapPinAbortReloc", func(t *testing.T) {
		h := newColdlogConformHarness(t)
		h.primaryEnqueue(1)
		h.followerApplyNext()
		h.primaryDeliverClaim(1)
		h.followerApplyNext()
		h.releaseReadPin("Primary", 1)
		h.primaryExtend(1)
		h.followerApplyNext()
		h.primaryRequeue(1)
		h.followerApplyNext()
		h.acquireSnapPin("Primary", 1)
		h.beginRelocateSegment("Primary", 1)
		h.abortRelocateSegment()
		h.releaseSnapPin("Primary", 1)
		h.recycleSegment("Primary", 2)
		h.emitDone()
		requireQueueV2Conform(t, bin, "ColdlogRelocationGC_ExtendRequeueSnapPinAbortReloc", "ColdlogRelocationGC.tla", "ColdlogRelocationGC.cfg", h.obs)
	})

	t.Run("MultiSegmentMoveAndPostMoveGC", func(t *testing.T) {
		h := newColdlogConformHarness(t)
		h.primaryEnqueue(1)
		h.sealActiveByAge("Primary", 1)
		h.primaryEnqueue(2)
		// Seal Primary seg 2 cleanly via BeginRelocate+Abort+Recycle(dst=3) so both
		// Primary seg 1 and seg 2 are genuinely Sealed in coldlog AND TLA+ before StartMove.
		h.beginRelocateSegment("Primary", 2)
		h.abortRelocateSegment()
		h.recycleSegment("Primary", 3)
		h.followerApplyNext()
		h.followerApplyNext()
		h.startMove()
		h.transferSegmentToMoveDst(1)
		h.transferSegmentToMoveDst(2)
		h.commitMoveDurable()
		h.recycleSegment("Primary", 1)
		h.recycleSegment("Primary", 2)
		h.recycleSegment("Follower", 1)
		h.primaryDeliverClaim(1)
		h.releaseReadPin("MoveDst", 1)
		h.primaryAck(1)
		h.recycleSegment("MoveDst", 1)
		h.emitDone()
		requireQueueV2Conform(t, bin, "ColdlogRelocationGC_MultiSegmentMoveAndPostMoveGC", "ColdlogRelocationGC.tla", "ColdlogRelocationGC.cfg", h.obs)
	})

	t.Run("ProductionMaintenanceGCAndPinProtection", func(t *testing.T) {
		h := newColdlogConformHarness(t)
		h.primaryEnqueue(1)
		h.followerApplyNext()
		h.primaryEnqueue(2) // fills seg 1 to SegCap=2 -> Sealed
		h.followerApplyNext()
		h.primaryDeliverClaim(1)
		h.followerApplyNext()
		h.releaseReadPin("Primary", 1)
		h.primaryAck(1)
		h.followerApplyNext()

		// Acquire a real BeginPinSnapshot on Primary seg 1 before driving
		// production coldstore.RunMaintenanceGC to relocate item 2 to seg 2.
		h.acquireSnapPin("Primary", 1)
		h.beginRelocateViaMaintenanceGC("Primary", 1)
		h.commitRelocateSegment()

		// While the SnapshotPin is still held, RunMaintenanceGC must NOT recycle seg 1.
		pNode := h.nodes["Primary"]
		physSeg1 := pNode.tlaToPhys[1]
		if _, err := pNode.cstore.RunMaintenanceGC(h.ctx, coldstore.MaintenanceGCConfig{}); err != nil {
			t.Fatalf("RunMaintenanceGC while snap-pinned: %v", err)
		}
		if _, ok := pNode.clog.SegmentInfo(physSeg1); !ok {
			t.Fatalf("RunMaintenanceGC recycled snap-pinned segment %d", physSeg1)
		}

		h.releaseSnapPin("Primary", 1)
		h.recycleSegment("Primary", 1) // physically recycled by real RunMaintenanceGC!
		// At nextSeq=4 (ColdlogRelocationGC.cfg MaxSeq=4), Primary seg 1 is recycled,
		// item 2 lives on Primary seg 2 and Follower seg 1, and all pins are 0 -> Done!
		h.emitDone()
		requireQueueV2Conform(t, bin, "ColdlogRelocationGC_ProductionMaintenanceGCAndPinProtection", "ColdlogRelocationGC.tla", "ColdlogRelocationGC.cfg", h.obs)

		// Continue beyond the TLA+ MaxSeq=4 trace to drain item 2 and verify
		// real RunMaintenanceGC returns DiskStats to 0 sealed segments / 0 garbage.
		h.clk.Advance(130 * time.Second)
		cl2, err := pNode.part.ClaimBatch(h.ctx, queuev2.ClaimBatchReq{Pointer: h.ptr, MaxItems: 1, LeaseTTLMS: 60_000})
		if err != nil || len(cl2.Items) != 1 || !bytes.Equal(cl2.Items[0].Payload, h.pays[2]) {
			t.Fatalf("drain claim item 2: %+v err=%v", cl2, err)
		}
		if err := pNode.part.AckLease(h.ctx, queuev2.AckLeaseReq{ItemKey: cl2.Items[0].ItemKey, Token: cl2.Items[0].Token}); err != nil {
			t.Fatalf("drain ack item 2: %v", err)
		}
		if _, err := pNode.cstore.RunMaintenanceGC(h.ctx, coldstore.MaintenanceGCConfig{SealIdleAge: time.Second}); err != nil {
			t.Fatalf("final RunMaintenanceGC: %v", err)
		}
		if ds := pNode.cstore.DiskStats(); ds.SealedSegments != 0 || ds.GarbageBytes != 0 {
			t.Fatalf("Primary DiskStats after full drain + RunMaintenanceGC: %+v", ds)
		}
	})

	t.Run("UnflushedCrashMidRelocationAndRecovery", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 8, 2, 0, 0, 0, 0, time.UTC))
		var ptr queue.PointerKey
		binary.BigEndian.PutUint64(ptr.Scope.L1[0:8], 2)
		binary.BigEndian.PutUint64(ptr.Scope.L4[0:8], 2)
		ptr.BucketVer = 1
		ptr.BucketID = 1
		ptr.KeyHash = 2

		rawFS := sim.NewSimFS(sim.NewRand(777))
		rawFS.SetRequireAlignedIO(coldlog.PageSize)
		ioPool := sys.NewIOPool(0, true)
		defer ioPool.Close()
		rp, err := coldlog.NewReadBufferPool(coldlog.ReadBufferPoolConfig{
			MaxNodeBytes: 4 << 20, MaxTenantBytes: 2 << 20,
		})
		if err != nil {
			t.Fatalf("ReadBufferPool: %v", err)
		}
		defer rp.Close()
		mp, err := pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, clk)
		if err != nil {
			t.Fatalf("NewMemPool: %v", err)
		}
		defer func() { _ = mp.Close() }()
		mh, err := mp.CreatePartition(ctx, 1, 1, 1)
		if err != nil {
			t.Fatalf("CreatePartition: %v", err)
		}
		if err := mp.DBForGroup(1).FlushContext(ctx); err != nil {
			t.Fatalf("FlushContext: %v", err)
		}

		var wal []partition.MutationEnvelope
		openStack := func(partHandle *pebblepool.MemPartitionHandle) (*coldlog.Store, *coldstore.Store, *queuev2.Partition) {
			cl, err := coldlog.Open(coldlog.Config{
				FS: rawFS, Clock: clk, IOPool: ioPool, ReadPool: rp,
				PartitionID: 1, Epoch: 1, SegmentTargetBytes: 256 << 10, FlushThreshold: 4 << 10,
			})
			if err != nil {
				t.Fatalf("coldlog.Open: %v", err)
			}
			idx := coldstore.NewMemBackend(partHandle)
			cs, err := coldstore.Open(coldstore.Config{
				ColdLog: cl, Index: idx, Clock: clk, DirectColdLeadMS: 60_000, DisableAutoSSTFlush: true,
			})
			if err != nil {
				t.Fatalf("coldstore.Open: %v", err)
			}
			p, err := queuev2.Open(ctx, queuev2.Config{
				PartitionID: 1, OwnershipEpoch: 1, Role: queuev2.RolePrimary,
				ColdStore: cs, Index: idx, FS: rawFS, Clock: clk, DirectColdLeadMS: 60_000,
				OnEnvelope: func(env partition.MutationEnvelope) error {
					wal = append(wal, env)
					return nil
				},
			})
			if err != nil {
				t.Fatalf("queuev2.Open: %v", err)
			}
			return cl, cs, p
		}

		clog, cs, part := openStack(mh)
		now := clk.NowMS()
		pay1 := bytes.Repeat([]byte("R1"), 600)
		pay2 := bytes.Repeat([]byte("R2"), 600)
		if _, err := part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte("unflushed-1"), AtMS: now + 120_000, Payload: pay1,
		}); err != nil {
			t.Fatalf("Enqueue 1: %v", err)
		}
		if _, err := part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte("unflushed-2"), AtMS: now + 120_001, Payload: pay2,
		}); err != nil {
			t.Fatalf("Enqueue 2: %v", err)
		}
		// Claim and ack item 1, advance time so RunMaintenanceGC seals seg 1 by age
		// and begins relocating item 2, then crash abruptly mid-relocation with NO
		// pre-crash FlushAndSync or Checkpoint.
		clk.Advance(130 * time.Second)
		cl1, err := part.ClaimBatch(ctx, queuev2.ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 60_000})
		if err != nil || len(cl1.Items) != 1 || !bytes.Equal(cl1.Items[0].Payload, pay1) {
			t.Fatalf("Claim item 1: %+v err=%v", cl1, err)
		}
		if err := part.AckLease(ctx, queuev2.AckLeaseReq{ItemKey: cl1.Items[0].ItemKey, Token: cl1.Items[0].Token}); err != nil {
			t.Fatalf("Ack item 1: %v", err)
		}
		if _, err := cs.FlushPendingSST(ctx); err != nil {
			t.Fatalf("FlushPendingSST before mid-GC relocation: %v", err)
		}
		clk.Advance(time.Minute)
		paused := make(chan struct{}, 1)
		resume := make(chan error, 1)
		done := make(chan error, 1)
		cs.SetBeforeRelocateApplyHook(func(_ context.Context, _ uint64, _ []uint64) error {
			paused <- struct{}{}
			return <-resume
		})
		go func() {
			_, err := cs.RunMaintenanceGC(ctx, coldstore.MaintenanceGCConfig{
				RelocateLiveRatio:   0.99,
				MaxRelocateSegments: 1,
				SealIdleAge:         time.Second,
			})
			done <- err
		}()
		select {
		case <-paused:
		case err := <-done:
			cs.SetBeforeRelocateApplyHook(nil)
			t.Fatalf("RunMaintenanceGC exited without hitting relocate hook: err=%v ds=%+v", err, cs.DiskStats())
		}

		// Un-flushed crash mid-relocation (abort hook, close without flush, crash SimFS + MemDB).
		resume <- errors.New("simulated-crash-mid-relocate")
		<-done
		cs.SetBeforeRelocateApplyHook(nil)
		_ = part.Close()
		_ = cs.Close()
		_ = clog.Close()
		_ = mh.Close()

		rawFS.Crash(sim.PowerLossDropAll)
		if err := mp.DBForGroup(1).Crash(); err != nil {
			t.Fatalf("MemDB.Crash: %v", err)
		}

		// Reopen and replay committed WAL envelopes.
		mh2, err := mp.OpenPartition(1, 1)
		if err != nil {
			t.Fatalf("OpenPartition after crash: %v", err)
		}
		defer func() { _ = mh2.Close() }()
		clog2, cs2, part2 := openStack(mh2)
		defer func() {
			_ = part2.Close()
			_ = cs2.Close()
			_ = clog2.Close()
		}()
		for _, env := range wal {
			if err := part2.ApplyEnvelopeForRecovery(ctx, env); err != nil {
				t.Fatalf("ApplyEnvelopeForRecovery seq=%d: %v", env.FirstSeq, err)
			}
		}

		// Item 1 must remain acked; item 2 must be claimable with exact payload bytes.
		cl2, err := part2.ClaimBatch(ctx, queuev2.ClaimBatchReq{Pointer: ptr, MaxItems: 4, LeaseTTLMS: 60_000})
		if err != nil || len(cl2.Items) != 1 || !bytes.Equal(cl2.Items[0].Payload, pay2) {
			t.Fatalf("Claim after mid-reloc crash recovery: len=%d err=%v", len(cl2.Items), err)
		}
		if err := part2.AckLease(ctx, queuev2.AckLeaseReq{ItemKey: cl2.Items[0].ItemKey, Token: cl2.Items[0].Token}); err != nil {
			t.Fatalf("Ack item 2 after recovery: %v", err)
		}
		if _, err := part2.Checkpoint(ctx); err != nil {
			t.Fatalf("Checkpoint after recovery drain: %v", err)
		}
		clk.Advance(time.Minute)
		if _, err := cs2.RunMaintenanceGC(ctx, coldstore.MaintenanceGCConfig{SealIdleAge: time.Second}); err != nil {
			t.Fatalf("RunMaintenanceGC after recovery drain: %v", err)
		}
		if ds := cs2.DiskStats(); ds.SealedSegments != 0 || ds.GarbageBytes != 0 {
			t.Fatalf("DiskStats after mid-reloc crash recovery drain: %+v", ds)
		}
	})

	t.Run("NegativeControl_FollowerHydratesRejected", func(t *testing.T) {
		h := newColdlogConformHarness(t)
		h.negAllowInvalid = true
		h.primaryEnqueue(1)
		h.followerApplyNext()
		h.primaryDeliverClaim(1)
		h.followerApplyNext()

		// Real code-level negative control: trigger an actual cold exact-index probe
		// and coldlog payload read on the Follower while follower spies are armed,
		// then observe the real counters via readState() with zero hand-edited state.
		f := h.nodes["Follower"]
		qid, ok := f.part.LookupQueueID(h.ptr)
		if !ok {
			t.Fatal("missing Follower QueueID")
		}
		if _, err := f.cstore.FlushPendingSST(h.ctx); err != nil {
			t.Fatalf("follower FlushPendingSST: %v", err)
		}
		if err := f.cstore.FlushAndSync(h.ctx); err != nil {
			t.Fatalf("follower FlushAndSync: %v", err)
		}
		f.fsWrap.trackFollower.Store(true)
		f.idxWrap.trackFollower.Store(true)
		ref, found, err := f.cstore.ResolveExactItem(h.ctx, qid, h.keys[1], uint64(f.itemEnqSeq[1]))
		if err != nil || !found {
			f.idxWrap.trackFollower.Store(false)
			f.fsWrap.trackFollower.Store(false)
			t.Fatalf("follower ResolveExactItem fault trigger: found=%v err=%v", found, err)
		}
		lease, err := f.cstore.ReadPayloadBatch(h.ctx, 1, []coldlog.PayloadRef{ref})
		f.idxWrap.trackFollower.Store(false)
		f.fsWrap.trackFollower.Store(false)
		if err != nil {
			t.Fatalf("follower ReadPayloadBatch fault trigger: err=%v", err)
		}
		lease.Release()
		if f.fsWrap.followerColdReads.Load() == 0 || f.idxWrap.followerExactProbes.Load() == 0 {
			t.Fatalf("expected real follower spies > 0, got reads=%d probes=%d",
				f.fsWrap.followerColdReads.Load(), f.idxWrap.followerExactProbes.Load())
		}
		h.obs[len(h.obs)-1].State = h.readState()
		requireQueueV2ConformRejected(t, bin, "ColdlogRelocationGC_NegFollowerHydrates", "ColdlogRelocationGC.tla", "ColdlogRelocationGC.cfg", h.obs)
	})

	t.Run("NegativeControl_RecycleWhileReadPinnedRejected", func(t *testing.T) {
		h := newColdlogConformHarness(t)
		h.negAllowInvalid = true
		h.primaryEnqueue(1)
		h.followerApplyNext()
		h.primaryDeliverClaim(1)
		h.followerApplyNext()
		h.primaryAck(1)
		h.followerApplyNext()

		// Real code-level storage fault: unlink seg 1 on Primary's rawFS while its
		// ReadPin is still held, then emit RecycleSegment observed from real storage.
		pNode := h.nodes["Primary"]
		physSeg := pNode.tlaToPhys[1]
		segFile := fmt.Sprintf("seg-%06d.dat", physSeg)
		if err := pNode.rawFS.Remove(segFile); err != nil {
			t.Fatalf("fault unlink %s: %v", segFile, err)
		}
		h.emit("RecycleSegment", "Primary", 1)
		requireQueueV2ConformRejected(t, bin, "ColdlogRelocationGC_NegRecyclePinned", "ColdlogRelocationGC.tla", "ColdlogRelocationGC.cfg", h.obs)
	})

	t.Run("NegativeControl_RelocateDropsLeaseRefRejected", func(t *testing.T) {
		h := newColdlogConformHarness(t)
		h.negAllowInvalid = true
		h.primaryEnqueue(1)
		h.followerApplyNext()
		h.primaryDeliverClaim(1)
		h.followerApplyNext()
		h.releaseReadPin("Primary", 1)
		h.beginRelocateSegment("Primary", 1)

		// Real code-level storage fault: let RelocateSegment commit, then drop
		// leased item 1's 0x7B exact-item ref from Pebble before emitting the
		// CommitRelocateSegment observation (reproducing BugRelocateDropsLeaseRef).
		pNode := h.nodes["Primary"]
		qid, ok := pNode.part.LookupQueueID(h.ptr)
		if !ok {
			t.Fatal("missing Primary QueueID")
		}
		h.relocResume <- nil
		out := <-h.relocDone
		pNode.cstore.SetBeforeRelocateApplyHook(nil)
		if out.err != nil {
			t.Fatalf("RelocateSegment: %v", out.err)
		}
		var ek [coldstore.ExactItemKeyLen]byte
		coldstore.EncodeExactItemKey(&ek, qid, h.keys[1], uint64(pNode.itemEnqSeq[1]))
		if err := pNode.idxWrap.Apply(func(w coldstore.IndexWriter) error {
			return w.Delete(ek[:])
		}, 0); err != nil {
			t.Fatalf("fault delete 0x7B key: %v", err)
		}
		h.relocActive = false
		h.relocNode = "None"
		h.relocSrc = 0
		h.relocDst = 0
		h.relocCopied = nil
		h.relocResume = nil
		h.relocDone = nil
		h.relocPhysSrc = 0
		h.emit("CommitRelocateSegment")
		requireQueueV2ConformRejected(t, bin, "ColdlogRelocationGC_NegRelocateDropsLeaseRef", "ColdlogRelocationGC.tla", "ColdlogRelocationGC.cfg", h.obs)
	})

	t.Run("NegativeControl_RecycleBeforeMoveDurableRejected", func(t *testing.T) {
		h := newColdlogConformHarness(t)
		h.negAllowInvalid = true
		h.primaryEnqueue(1)
		h.sealActiveByAge("Primary", 1)
		h.followerApplyNext()
		h.startMove()

		// Real code-level storage fault: unlink Primary seg 1 on rawFS while a real
		// BeginMovePin is still active (before CommitMoveDurable).
		pNode := h.nodes["Primary"]
		physSeg := pNode.tlaToPhys[1]
		segFile := fmt.Sprintf("seg-%06d.dat", physSeg)
		if err := pNode.rawFS.Remove(segFile); err != nil {
			t.Fatalf("fault unlink %s: %v", segFile, err)
		}
		h.emit("RecycleSegment", "Primary", 1)
		requireQueueV2ConformRejected(t, bin, "ColdlogRelocationGC_NegRecycleBeforeMoveDurable", "ColdlogRelocationGC.tla", "ColdlogRelocationGC.cfg", h.obs)
	})
}

// QueueDirectToCold.tla real code-driven conformance harness (-hidden 0).

// dropFsyncFS wraps a SimFS to optionally suppress Fdatasync on coldlog segment
// files for the BugWALReclaimBeforeFsync negative control.
type dropFsyncFS struct {
	inner         *sim.SimFS
	dropSegFsync  atomic.Bool
	droppedFsyncs atomic.Uint64
}

type dropFsyncFile struct {
	inner  sys.File
	name   string
	parent *dropFsyncFS
}

func (f *dropFsyncFile) Pread(p []byte, off int64) (int, error)  { return f.inner.Pread(p, off) }
func (f *dropFsyncFile) Pwrite(p []byte, off int64) (int, error) { return f.inner.Pwrite(p, off) }
func (f *dropFsyncFile) Truncate(size int64) error               { return f.inner.Truncate(size) }
func (f *dropFsyncFile) Size() (int64, error)                    { return f.inner.Size() }
func (f *dropFsyncFile) Close() error                            { return f.inner.Close() }
func (f *dropFsyncFile) Fdatasync() error {
	if f.parent.dropSegFsync.Load() && strings.HasPrefix(f.name, "seg-") && strings.HasSuffix(f.name, ".dat") {
		f.parent.droppedFsyncs.Add(1)
		return nil
	}
	return f.inner.Fdatasync()
}

func (fs *dropFsyncFS) Open(name string) (sys.File, error) {
	f, err := fs.inner.Open(name)
	if err != nil {
		return nil, err
	}
	return &dropFsyncFile{inner: f, name: name, parent: fs}, nil
}
func (fs *dropFsyncFS) Remove(name string) error         { return fs.inner.Remove(name) }
func (fs *dropFsyncFS) Rename(oldName, dst string) error { return fs.inner.Rename(oldName, dst) }
func (fs *dropFsyncFS) List() ([]string, error)          { return fs.inner.List() }
func (fs *dropFsyncFS) SyncDir() error                   { return fs.inner.SyncDir() }

type capturedKV struct {
	k []byte
	v []byte
}

type capturedEntryIter struct {
	entries []capturedKV
	idx     int
}

func (it *capturedEntryIter) Next() bool {
	if it.idx >= len(it.entries) {
		return false
	}
	it.idx++
	return true
}
func (it *capturedEntryIter) Key() []byte   { return it.entries[it.idx-1].k }
func (it *capturedEntryIter) Value() []byte { return it.entries[it.idx-1].v }
func (it *capturedEntryIter) Err() error    { return nil }

// sstHookBackend wraps IndexBackend to synchronize off-lock SST builds with
// concurrent StageDelete + CommitWAL + ApplyNextWAL (or crash mid-build) in
// real Queue v2 execution, and supports a fault mode that skips ExcludeKeys on
// SST ingest to reproduce BugSSTResurrectsDelete at the storage layer.
type sstHookBackend struct {
	inner                coldstore.IndexBackend
	onBuild              chan struct{}
	resumeSST            chan error
	dropExcludesOnIngest bool
}

func (b *sstHookBackend) Get(k []byte) ([]byte, bool, error) { return b.inner.Get(k) }
func (b *sstHookBackend) NewIter(lo, hi []byte) (coldstore.IndexIter, error) {
	return b.inner.NewIter(lo, hi)
}
func (b *sstHookBackend) Apply(fn func(w coldstore.IndexWriter) error, lsn uint64) error {
	return b.inner.Apply(fn, lsn)
}
func (b *sstHookBackend) Flush(ctx context.Context) error { return b.inner.Flush(ctx) }
func (b *sstHookBackend) IngestSortedSST(ctx context.Context, iter pebblepool.EntryIterator, opts pebblepool.IngestOptions) (pebblepool.IngestStats, error) {
	var captured []capturedKV
	if b.dropExcludesOnIngest {
		for iter.Next() {
			captured = append(captured, capturedKV{
				k: slices.Clone(iter.Key()),
				v: slices.Clone(iter.Value()),
			})
		}
		if err := iter.Err(); err != nil {
			return pebblepool.IngestStats{}, err
		}
		iter = &capturedEntryIter{entries: captured}
	}
	if b.onBuild != nil {
		b.onBuild <- struct{}{}
		if err := <-b.resumeSST; err != nil {
			return pebblepool.IngestStats{}, err
		}
	}
	if b.dropExcludesOnIngest {
		// Fault mode: strip post-build delete exclusions so pre-delete SST keys
		// resurrect concurrently deleted items in Pebble.
		opts.PostBuildExcludeKeys = nil
		opts.PostBuildExcludeRanges = nil
		opts.PostBuildDeletes = nil
		return b.inner.IngestSortedSST(ctx, &capturedEntryIter{entries: captured}, opts)
	}
	return b.inner.IngestSortedSST(ctx, iter, opts)
}

type directColdWALRec struct {
	op     string
	item   int
	bucket int
	env    partition.MutationEnvelope
}

type directColdConformHarness struct {
	t        *testing.T
	ctx      context.Context
	fs       *sim.SimFS
	fsWrap   *dropFsyncFS
	clk      *sim.SimClock
	ioPool   *sys.IOPool
	readPool *coldlog.ReadBufferPool
	clog     *coldlog.Store
	memPool  *pebblepool.MemPool
	memPart  *pebblepool.MemPartitionHandle
	hookIdx  *sstHookBackend
	cstore   *coldstore.Store
	part     *queuev2.Partition

	ptr     queue.PointerKey
	qid     uint64
	baseSeq partition.PartitionSeq // checkpointed setup seq so TLA+ LSNs start at 1
	ids     [3][]byte
	keys    [3]queue.ItemKey
	atMS    [3]int64
	enqSeq  [3]uint64

	wal               []directColdWALRec
	walFloor          int
	physToTLA         map[uint64]int
	tlaToPhys         map[int]uint64
	segState          [3]string // 1..2
	segBucket         [3]int
	segItems          [3][]int
	itemSeg           [3]int
	pendingDelta      []int
	sstLive           []int
	deletedItems      []int
	sstBuildActive    bool
	sstBuildKeys      []int
	deletedSinceBuild []int
	crashesSoFar      int

	sstDone         chan error
	negAllowInvalid bool
	obs             []queueV2ConformObs
}

func newDirectColdConformHarness(t *testing.T, seed uint64) *directColdConformHarness {
	t.Helper()
	ctx := context.Background()
	fs := sim.NewSimFS(sim.NewRand(seed))
	fs.SetRequireAlignedIO(coldlog.PageSize)
	clk := sim.NewSimClock(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
	ioPool := sys.NewIOPool(0, true)
	rp, err := coldlog.NewReadBufferPool(coldlog.ReadBufferPoolConfig{
		MaxNodeBytes:   4 << 20,
		MaxTenantBytes: 2 << 20,
	})
	if err != nil {
		t.Fatalf("ReadBufferPool: %v", err)
	}
	mp, err := pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, clk)
	if err != nil {
		t.Fatalf("NewMemPool: %v", err)
	}
	mh, err := mp.CreatePartition(ctx, 1, 1, 1)
	if err != nil {
		t.Fatalf("CreatePartition: %v", err)
	}
	if err := mp.DBForGroup(1).FlushContext(ctx); err != nil {
		t.Fatalf("FlushContext: %v", err)
	}

	var ptr queue.PointerKey
	binary.BigEndian.PutUint64(ptr.Scope.L1[0:8], 1)
	binary.BigEndian.PutUint64(ptr.Scope.L4[0:8], 1)
	ptr.BucketVer = 1
	ptr.BucketID = 1
	ptr.KeyHash = 1

	h := &directColdConformHarness{
		t:         t,
		ctx:       ctx,
		fs:        fs,
		fsWrap:    &dropFsyncFS{inner: fs},
		clk:       clk,
		ioPool:    ioPool,
		readPool:  rp,
		memPool:   mp,
		memPart:   mh,
		ptr:       ptr,
		walFloor:  1,
		physToTLA: make(map[uint64]int),
		tlaToPhys: make(map[int]uint64),
	}
	for s := 1; s <= 2; s++ {
		h.segState[s] = "Unused"
	}
	for i := 1; i <= 2; i++ {
		h.ids[i] = []byte(fmt.Sprintf("dc-item-%d", i))
		h.keys[i] = queue.HashItemID(h.ids[i])
	}

	h.openStack(false)

	// Pre-create and checkpoint pointer P with FlagParked set so P->QueueID stays
	// pinned in desc.Store across Delete(1) and WALReclaimFloor tracks direct-to-cold
	// coldstore/Pebble durability cleanly (without pointer release pinning hot WAL).
	if err := h.part.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptr, TTLMS: 60_000}); err != nil {
		t.Fatalf("setup ParkBucket: %v", err)
	}
	ckpt, err := h.part.Checkpoint(ctx)
	if err != nil {
		t.Fatalf("setup Checkpoint: %v", err)
	}
	h.baseSeq = ckpt.CheckpointSeq
	qid, ok := h.part.LookupQueueID(ptr)
	if !ok {
		t.Fatal("missing QueueID after setup")
	}
	h.qid = qid

	// Reopen in DeferEngineApply mode cleanly from the durable checkpoint.
	_ = h.part.Close()
	_ = h.cstore.Close()
	_ = h.clog.Close()
	h.openStack(true)

	t.Cleanup(func() {
		if h.hookIdx != nil && h.hookIdx.resumeSST != nil {
			select {
			case h.hookIdx.resumeSST <- errors.New("cleanup"):
			default:
			}
			if h.sstDone != nil {
				<-h.sstDone
			}
		}
		if h.part != nil {
			_ = h.part.Close()
		}
		if h.cstore != nil {
			_ = h.cstore.Close()
		}
		if h.clog != nil {
			_ = h.clog.Close()
		}
		if h.memPart != nil {
			_ = h.memPart.Close()
		}
		if h.memPool != nil {
			_ = h.memPool.Close()
		}
		h.ioPool.Close()
		h.readPool.Close()
	})

	h.obs = append(h.obs, queueV2ConformObs{State: h.readState()})
	return h
}

func (h *directColdConformHarness) openStack(deferApply bool) {
	h.t.Helper()
	clog, err := coldlog.Open(coldlog.Config{
		FS:                 h.fsWrap,
		Clock:              h.clk,
		IOPool:             h.ioPool,
		ReadPool:           h.readPool,
		PartitionID:        1,
		Epoch:              1,
		SegmentTargetBytes: 256 << 10,
		FlushThreshold:     4 << 10,
	})
	if err != nil {
		h.t.Fatalf("coldlog.Open: %v", err)
	}
	h.clog = clog
	h.hookIdx = &sstHookBackend{inner: coldstore.NewMemBackend(h.memPart)}
	cs, err := coldstore.Open(coldstore.Config{
		ColdLog:             clog,
		Index:               h.hookIdx,
		Clock:               h.clk,
		DirectColdLeadMS:    60_000,
		FutureBucketMS:      60_000,
		DisableAutoSSTFlush: true,
	})
	if err != nil {
		h.t.Fatalf("coldstore.Open: %v", err)
	}
	h.cstore = cs
	p, err := queuev2.Open(h.ctx, queuev2.Config{
		PartitionID:      1,
		OwnershipEpoch:   1,
		Role:             queuev2.RolePrimary,
		ColdStore:        cs,
		Index:            h.hookIdx,
		FS:               h.fsWrap,
		Clock:            h.clk,
		DirectColdLeadMS: 60_000,
		DeferEngineApply: deferApply,
	})
	if err != nil {
		h.t.Fatalf("queuev2.Open: %v", err)
	}
	h.part = p
}

func (h *directColdConformHarness) realCommitLSN() int {
	c := h.part.CommittedSeq()
	if c <= h.baseSeq {
		return 0
	}
	return int(c - h.baseSeq)
}

func (h *directColdConformHarness) realAppliedLSN() int {
	a := h.part.AppliedSeq()
	if a <= h.baseSeq {
		return 0
	}
	return int(a - h.baseSeq)
}

func (h *directColdConformHarness) assertWALFloorPinnedAtMost(maxExpectedLogical int) {
	h.t.Helper()
	realFloor := h.part.WALReclaimFloor()
	maxPhys := uint64(h.baseSeq) + uint64(maxExpectedLogical)
	if realFloor == 0 || realFloor > maxPhys {
		h.t.Fatalf("real Partition.WALReclaimFloor()=%d failed to pin <= logical %d (phys=%d)", realFloor, maxExpectedLogical, maxPhys)
	}
}

func (h *directColdConformHarness) assertNoPrematureExposure(item int) {
	h.t.Helper()
	if _, ok, err := h.cstore.LookupExactItem(h.ctx, h.qid, h.keys[item], h.enqSeq[item]); err != nil || ok {
		h.t.Fatalf("premature exact-index exposure for uncommitted/unapplied item %d: ok=%v err=%v", item, ok, err)
	}
	due, err := h.cstore.ScanDueOrder(h.ctx, h.qid, math.MaxInt64, 16)
	if err != nil {
		h.t.Fatalf("ScanDueOrder premature check: %v", err)
	}
	for _, it := range due {
		if it.ItemKey == h.keys[item] {
			h.t.Fatalf("premature ScanDueOrder exposure for item %d", item)
		}
	}
	st := h.part.Stats()
	wantVisible := len(h.pendingDelta) + len(h.sstLive)
	if int(st.ColdItems) != wantVisible {
		h.t.Fatalf("Partition.Stats().ColdItems=%d != expected visible=%d", st.ColdItems, wantVisible)
	}
}

func (h *directColdConformHarness) readState() map[string]any {
	walArr := make([]map[string]any, len(h.wal))
	for i, w := range h.wal {
		walArr[i] = map[string]any{
			"op":     w.op,
			"item":   w.item,
			"bucket": w.bucket,
		}
	}
	segSt := make(map[string]any, 2)
	segBk := make(map[string]any, 2)
	segIt := make(map[string]any, 2)
	for s := 1; s <= 2; s++ {
		k := strconv.Itoa(s)
		segSt[k] = h.segState[s]
		segBk[k] = h.segBucket[s]
		items := h.segItems[s]
		if items == nil {
			items = []int{}
		}
		segIt[k] = slices.Clone(items)
	}
	pd := slices.Clone(h.pendingDelta)
	if pd == nil {
		pd = []int{}
	}
	sl := slices.Clone(h.sstLive)
	if sl == nil {
		sl = []int{}
	}
	if h.negAllowInvalid {
		// Derive real coldstore exposure directly from Pebble/pendingDelta lookups
		// so storage-layer faults are observed without hand-editing trace maps.
		for i := 1; i <= 2; i++ {
			if h.enqSeq[i] == 0 {
				continue
			}
			_, ok, err := h.cstore.LookupExactItem(h.ctx, h.qid, h.keys[i], h.enqSeq[i])
			if err != nil {
				h.t.Fatalf("readState LookupExactItem(%d): %v", i, err)
			}
			if ok && !slices.Contains(pd, i) && !slices.Contains(sl, i) {
				if slices.Contains(h.deletedItems, i) {
					sl = addUniqueInt(sl, i)
				} else {
					pd = addUniqueInt(pd, i)
				}
			}
		}
	}
	di := h.deletedItems
	if di == nil {
		di = []int{}
	}
	bk := h.sstBuildKeys
	if bk == nil {
		bk = []int{}
	}
	dsb := h.deletedSinceBuild
	if dsb == nil {
		dsb = []int{}
	}
	return map[string]any{
		"wal":               walArr,
		"commitLSN":         h.realCommitLSN(),
		"appliedLSN":        h.realAppliedLSN(),
		"walFloor":          h.walFloor,
		"segState":          segSt,
		"segBucket":         segBk,
		"segItems":          segIt,
		"itemSeg":           map[string]any{"1": h.itemSeg[1], "2": h.itemSeg[2]},
		"pendingDelta":      slices.Clone(pd),
		"sstLive":           slices.Clone(sl),
		"deletedItems":      slices.Clone(di),
		"sstBuild":          map[string]any{"active": h.sstBuildActive, "keys": slices.Clone(bk)},
		"deletedSinceBuild": slices.Clone(dsb),
		"crashesSoFar":      h.crashesSoFar,
	}
}

func (h *directColdConformHarness) emit(action string, params ...any) {
	h.obs = append(h.obs, queueV2ConformObs{
		Action: action,
		Params: params,
		State:  h.readState(),
	})
}

func removeInt(s []int, v int) []int {
	out := s[:0]
	for _, x := range s {
		if x != v {
			out = append(out, x)
		}
	}
	return out
}

func (h *directColdConformHarness) earliestUnreclaimableLogical() int {
	applied := h.realAppliedLSN()
	for lsn := h.walFloor; lsn <= applied; lsn++ {
		rec := h.wal[lsn-1]
		if rec.op == "Enqueue" {
			if slices.Contains(h.deletedItems, rec.item) {
				continue
			}
			s := h.itemSeg[rec.item]
			if s == 0 || h.segState[s] != "Fsynced" || !slices.Contains(h.sstLive, rec.item) {
				return lsn
			}
		}
	}
	return 0
}

func (h *directColdConformHarness) stageEnqueue(item, bucket int) {
	h.t.Helper()
	now := h.clk.NowMS()
	// Far-future bucket (> 60s DirectColdLeadMS): bucket 1 -> +180s, bucket 2 -> +240s.
	atMS := now + int64(120_000+bucket*60_000+item)
	h.atMS[item] = atMS
	seq := h.baseSeq + partition.PartitionSeq(len(h.wal)+1)
	h.enqSeq[item] = uint64(seq)

	op := queuev2.WALOp{
		Kind:    queuev2.OpEnqueue,
		NowMS:   now,
		Pointer: h.ptr,
		ItemID:  h.ids[item],
		ItemKey: h.keys[item],
		AtMS:    atMS,
		Payload: bytes.Repeat([]byte{byte('X' + item)}, 128),
	}
	env, err := queuev2.EncodeEnvelope(1, 1, seq, []queuev2.WALOp{op})
	if err != nil {
		h.t.Fatalf("EncodeEnvelope StageEnqueue: %v", err)
	}
	env.GroupLSN = partition.GroupLSN(seq)
	if err := h.part.StageEnvelope(env); err != nil {
		h.t.Fatalf("StageEnvelope Enqueue: %v", err)
	}
	h.wal = append(h.wal, directColdWALRec{op: "Enqueue", item: item, bucket: bucket, env: env})
	h.assertNoPrematureExposure(item)
	h.emit("StageEnqueue", item, bucket)
}

func (h *directColdConformHarness) stageDelete(item int) {
	h.t.Helper()
	seq := h.baseSeq + partition.PartitionSeq(len(h.wal)+1)
	op := queuev2.WALOp{
		Kind:       queuev2.OpCancelItem,
		NowMS:      h.clk.NowMS(),
		Pointer:    h.ptr,
		ItemKey:    h.keys[item],
		AtMS:       h.atMS[item],
		EnqueueSeq: h.enqSeq[item],
	}
	env, err := queuev2.EncodeEnvelope(1, 1, seq, []queuev2.WALOp{op})
	if err != nil {
		h.t.Fatalf("EncodeEnvelope StageDelete: %v", err)
	}
	env.GroupLSN = partition.GroupLSN(seq)
	if err := h.part.StageEnvelope(env); err != nil {
		h.t.Fatalf("StageEnvelope Delete: %v", err)
	}
	h.wal = append(h.wal, directColdWALRec{op: "Delete", item: item, bucket: 0, env: env})
	h.emit("StageDelete", item)
}

func (h *directColdConformHarness) commitWAL() {
	h.t.Helper()
	nextCommit := h.realCommitLSN() + 1
	h.part.CommitUpTo(h.baseSeq + partition.PartitionSeq(nextCommit))
	// Committed but not yet applied Enqueue must still have zero premature exposure!
	if rec := h.wal[nextCommit-1]; rec.op == "Enqueue" && !slices.Contains(h.deletedItems, rec.item) && !slices.Contains(h.sstLive, rec.item) && !slices.Contains(h.pendingDelta, rec.item) {
		h.assertNoPrematureExposure(rec.item)
	}
	h.emit("CommitWAL")
}

func (h *directColdConformHarness) applyNextWAL() {
	h.t.Helper()
	lsn := h.realAppliedLSN() + 1
	rec := h.wal[lsn-1]
	applied, _, err := h.part.ApplyNextCommitted(h.ctx)
	if err != nil || !applied {
		h.t.Fatalf("ApplyNextCommitted(lsn=%d): applied=%v err=%v", lsn, applied, err)
	}
	// Assert Option-A invariant: 0 bytes allocated in hot Arena!
	if h.part.Arena().Stats().LiveBytes != 0 {
		h.t.Fatalf("direct-to-cold allocated hot Arena bytes: %d", h.part.Arena().Stats().LiveBytes)
	}

	if rec.op == "Enqueue" {
		if !slices.Contains(h.deletedItems, rec.item) {
			if h.itemSeg[rec.item] == 0 {
				ref, ok, rerr := h.cstore.ResolveExactItem(h.ctx, h.qid, h.keys[rec.item], h.enqSeq[rec.item])
				if rerr != nil || !ok {
					h.t.Fatalf("ResolveExactItem after ApplyNextWAL(Enqueue %d): ok=%v err=%v", rec.item, ok, rerr)
				}
				tlaSeg, exists := h.physToTLA[ref.SegmentID]
				if !exists {
					for s := 1; s <= 2; s++ {
						if h.segState[s] == "Unused" {
							tlaSeg = s
							h.physToTLA[ref.SegmentID] = s
							h.tlaToPhys[s] = ref.SegmentID
							break
						}
					}
				}
				h.segState[tlaSeg] = "Open"
				h.segBucket[tlaSeg] = rec.bucket
				h.segItems[tlaSeg] = addUniqueInt(h.segItems[tlaSeg], rec.item)
				h.itemSeg[rec.item] = tlaSeg
			}
			if !slices.Contains(h.sstLive, rec.item) {
				h.pendingDelta = addUniqueInt(h.pendingDelta, rec.item)
			}
		}
		// Under Single-Cut, uncheckpointed deletes are replayed via WAL order
		// (Enqueue followed by Delete) rather than durable 0x7C|0x05 tombstones;
		// zero-resurrection is verified immediately once Delete replays below.
	} else {
		h.pendingDelta = removeInt(h.pendingDelta, rec.item)
		h.sstLive = removeInt(h.sstLive, rec.item)
		h.deletedItems = addUniqueInt(h.deletedItems, rec.item)
		if h.sstBuildActive {
			h.deletedSinceBuild = addUniqueInt(h.deletedSinceBuild, rec.item)
		}
		if _, ok, _ := h.cstore.LookupExactItem(h.ctx, h.qid, h.keys[rec.item], h.enqSeq[rec.item]); ok {
			h.t.Fatalf("deleted item %d resurrected after Delete replay", rec.item)
		}
		// Verify Delete pins real WALReclaimFloor BEFORE FlushIndex runs!
		h.assertWALFloorPinnedAtMost(lsn)
	}
	if pin := h.earliestUnreclaimableLogical(); pin > 0 {
		h.assertWALFloorPinnedAtMost(pin)
	}
	h.emit("ApplyNextWAL")
}

// flushDurableDeletes flushes Pebble memtable tombstones after Delete has been
// verified to pin WALReclaimFloor, modeling durable Pebble tombstones prior to
// crash recovery or WAL reclamation.
func (h *directColdConformHarness) flushDurableDeletes() {
	h.t.Helper()
	if err := h.cstore.FlushAndSync(h.ctx); err != nil {
		h.t.Fatalf("FlushAndSync: %v", err)
	}
}

func (h *directColdConformHarness) sealAndFsyncSegment(tlaSeg int) {
	h.t.Helper()
	physSeg := h.tlaToPhys[tlaSeg]
	info, ok := h.clog.SegmentInfo(physSeg)
	if !ok {
		h.t.Fatalf("SegmentInfo(%d) missing", physSeg)
	}
	sealAction := "SealSegmentByAge"
	if len(h.segItems[tlaSeg]) >= 2 {
		sealAction = "SealSegmentBySize"
	}
	if err := h.clog.Flush(info.StreamKind); err != nil {
		h.t.Fatalf("coldlog.Flush: %v", err)
	}
	h.segState[tlaSeg] = "Sealed"
	if pin := h.earliestUnreclaimableLogical(); pin > 0 {
		if realFloor := h.part.WALReclaimFloor(); realFloor != 0 {
			h.assertWALFloorPinnedAtMost(pin)
		}
	}
	h.emit(sealAction, tlaSeg)

	if _, _, err := h.clog.Seal(info.StreamKind); err != nil {
		h.t.Fatalf("coldlog.Seal: %v", err)
	}
	h.segState[tlaSeg] = "Fsynced"
	if pin := h.earliestUnreclaimableLogical(); pin > 0 {
		if realFloor := h.part.WALReclaimFloor(); realFloor != 0 {
			h.assertWALFloorPinnedAtMost(pin)
		}
	}
	h.emit("FsyncSegment", tlaSeg)
}

func (h *directColdConformHarness) beginSSTBuild() {
	h.t.Helper()
	h.hookIdx.onBuild = make(chan struct{}, 1)
	h.hookIdx.resumeSST = make(chan error, 1)
	h.sstDone = make(chan error, 1)

	go func() {
		_, err := h.cstore.FlushPendingSST(h.ctx)
		h.sstDone <- err
	}()
	// Wait until coldstore.FlushPendingSST has snapshotted pendingDelta and built SST off-lock.
	<-h.hookIdx.onBuild

	h.sstBuildActive = true
	h.sstBuildKeys = slices.Clone(h.pendingDelta)
	h.deletedSinceBuild = nil
	if pin := h.earliestUnreclaimableLogical(); pin > 0 {
		h.assertWALFloorPinnedAtMost(pin)
	}
	h.emit("BeginSSTBuild")
}

func (h *directColdConformHarness) finishSSTIngest() {
	h.t.Helper()
	h.hookIdx.resumeSST <- nil
	if err := <-h.sstDone; err != nil {
		h.t.Fatalf("FlushPendingSST: %v", err)
	}
	h.hookIdx.onBuild = nil
	h.hookIdx.resumeSST = nil
	h.sstDone = nil

	for _, k := range h.sstBuildKeys {
		h.pendingDelta = removeInt(h.pendingDelta, k)
		if !slices.Contains(h.deletedSinceBuild, k) {
			h.sstLive = addUniqueInt(h.sstLive, k)
		} else if !h.negAllowInvalid {
			if _, ok, _ := h.cstore.LookupExactItem(h.ctx, h.qid, h.keys[k], h.enqSeq[k]); ok {
				h.t.Fatalf("SST ingest resurrected concurrently deleted item %d", k)
			}
		}
	}
	h.sstBuildActive = false
	h.sstBuildKeys = nil
	h.deletedSinceBuild = nil

	// Verify ScanDueOrder AND ScanDueEligibility immediately after SST ingest!
	if !h.negAllowInvalid {
		dueItems, err := h.cstore.ScanDueOrder(h.ctx, h.qid, math.MaxInt64, 16)
		if err != nil {
			h.t.Fatalf("ScanDueOrder after FinishSSTIngest: %v", err)
		}
		wantTotal := len(h.pendingDelta) + len(h.sstLive)
		if len(dueItems) != wantTotal {
			h.t.Fatalf("ScanDueOrder after FinishSSTIngest=%d, want %d", len(dueItems), wantTotal)
		}
		elig, err := h.cstore.ScanDueEligibility(h.ctx, math.MaxInt64, 16)
		if err != nil {
			h.t.Fatalf("ScanDueEligibility after FinishSSTIngest: %v", err)
		}
		eligTotal := 0
		for _, e := range elig {
			if e.QueueID == h.qid {
				eligTotal += int(e.Count)
			}
		}
		if eligTotal != wantTotal {
			h.t.Fatalf("ScanDueEligibility total after FinishSSTIngest=%d, want %d", eligTotal, wantTotal)
		}
	}

	// FlushPendingSST calls coldlog.SyncAll() before SST ingest so open coldlog
	// segments are already durable on disk (WALReclaimFloor may already be 0).
	// When WALReclaimFloor is still non-zero, verify it remains <= earliest
	// unreclaimable logical LSN.
	if pin := h.earliestUnreclaimableLogical(); pin > 0 {
		if realFloor := h.part.WALReclaimFloor(); realFloor != 0 {
			h.assertWALFloorPinnedAtMost(pin)
		}
	}
	h.emit("FinishSSTIngest")
}

func (h *directColdConformHarness) advanceWALFloor() {
	h.t.Helper()
	// Verify coldstore's WALReclaimFloor permits advancing past h.walFloor
	// (Partition.WALReclaimFloor stays pinned until Checkpoint persists descriptor counts).
	physTarget := uint64(h.baseSeq) + uint64(h.walFloor)
	realFloor := h.cstore.WALReclaimFloor()
	if realFloor != 0 && realFloor <= physTarget {
		h.t.Fatalf("real coldstore.WALReclaimFloor()=%d still pins walFloor=%d (phys=%d)", realFloor, h.walFloor, physTarget)
	}
	h.walFloor++
	h.emit("AdvanceWALFloor")
}

func (h *directColdConformHarness) crashAndRecover() {
	h.t.Helper()
	commitBeforeCrash := h.realCommitLSN()

	// If an off-lock SST build is paused mid-flight, abort it before crash!
	if h.sstBuildActive && h.hookIdx != nil && h.hookIdx.resumeSST != nil {
		h.hookIdx.resumeSST <- errors.New("simulated-crash-mid-sst-build")
		<-h.sstDone
		h.hookIdx.onBuild = nil
		h.hookIdx.resumeSST = nil
		h.sstDone = nil
	}

	// Close without flushing un-synced segments or un-ingested pendingDelta.
	_ = h.part.Close()
	_ = h.cstore.Close()
	_ = h.clog.Close()
	_ = h.memPart.Close()

	// Real crash on SimFS + MemPool.
	h.fs.Crash(sim.PowerLossDropAll)
	if err := h.memPool.DBForGroup(1).Crash(); err != nil {
		h.t.Fatalf("MemDB.Crash: %v", err)
	}

	mh, err := h.memPool.OpenPartition(1, 1)
	if err != nil {
		h.t.Fatalf("OpenPartition after crash: %v", err)
	}
	h.memPart = mh
	h.openStack(true)

	// Truncate uncommitted WAL tail (> commitLSN) and re-stage committed retained WAL [walFloor..commitLSN].
	h.wal = h.wal[:commitBeforeCrash]
	for idx := h.walFloor; idx <= commitBeforeCrash; idx++ {
		if err := h.part.StageEnvelope(h.wal[idx-1].env); err != nil {
			h.t.Fatalf("re-stage committed WAL %d after crash: %v", idx, err)
		}
	}
	if commitBeforeCrash >= h.walFloor {
		h.part.CommitUpTo(h.baseSeq + partition.PartitionSeq(commitBeforeCrash))
	}

	// Verify real coldlog preserved Fsynced segments and dropped Open/Sealed segments!
	for s := 1; s <= 2; s++ {
		if h.segState[s] == "Fsynced" {
			phys := h.tlaToPhys[s]
			info, ok := h.clog.SegmentInfo(phys)
			if !ok || !info.Sealed {
				h.t.Fatalf("Fsynced segment %d (phys=%d) lost across crash: ok=%v info=%+v", s, phys, ok, info)
			}
		} else {
			if phys, ok := h.tlaToPhys[s]; ok {
				delete(h.physToTLA, phys)
				delete(h.tlaToPhys, s)
			}
			h.segState[s] = "Unused"
			h.segBucket[s] = 0
			h.segItems[s] = nil
		}
	}
	for i := 1; i <= 2; i++ {
		if h.itemSeg[i] != 0 && h.segState[h.itemSeg[i]] != "Fsynced" {
			h.itemSeg[i] = 0
		}
	}
	h.pendingDelta = nil
	h.sstBuildActive = false
	h.sstBuildKeys = nil
	h.deletedSinceBuild = nil
	h.crashesSoFar++
	h.emit("CrashAndRecover")
}

func (h *directColdConformHarness) verifyQuiescentDone() {
	h.t.Helper()
	if floor := h.cstore.WALReclaimFloor(); floor != 0 {
		h.t.Fatalf("expected coldstore.WALReclaimFloor=0 at Done, got %d", floor)
	}
	items, err := h.cstore.ScanDueOrder(h.ctx, h.qid, math.MaxInt64, 16)
	if err != nil {
		h.t.Fatalf("ScanDueOrder at Done: %v", err)
	}
	if len(items) != len(h.sstLive) {
		h.t.Fatalf("live coldstore count=%d != sstLive=%d", len(items), len(h.sstLive))
	}
	h.emit("Done")
}

func TestQueueV2DirectColdConform(t *testing.T) {
	bin := findQueueV2Everystate(t)

	t.Run("ConcurrentDeleteDuringSSTBuildAndWALReclaim", func(t *testing.T) {
		h := newDirectColdConformHarness(t, 401)
		h.stageEnqueue(1, 1)
		h.stageEnqueue(2, 2)
		h.commitWAL()
		h.commitWAL()
		h.applyNextWAL()
		h.applyNextWAL()
		// Start off-lock SST build for {1, 2}, concurrently delete item 1 before ingest finishes!
		h.beginSSTBuild()
		h.stageDelete(1)
		h.commitWAL()
		h.applyNextWAL()
		h.finishSSTIngest()
		// Seal and fsync both sparse bucket segments and flush durable deletes so walFloor advances to Done.
		h.sealAndFsyncSegment(1)
		h.sealAndFsyncSegment(2)
		h.flushDurableDeletes()
		h.advanceWALFloor()
		h.advanceWALFloor()
		h.advanceWALFloor()
		h.verifyQuiescentDone()
		requireQueueV2Conform(t, bin, "QueueDirectToCold_ConcurrentDeleteDuringSSTBuild", "QueueDirectToCold.tla", "QueueDirectToCold.cfg", h.obs)
	})

	t.Run("SealBySizeAndMixedFsyncedOpenCrash", func(t *testing.T) {
		// Part A: Two items in the SAME bucket (1) fill SegCap=2 -> SealSegmentBySize(1)!
		h1 := newDirectColdConformHarness(t, 410)
		h1.stageEnqueue(1, 1)
		h1.stageEnqueue(2, 1)
		h1.commitWAL()
		h1.commitWAL()
		h1.applyNextWAL()
		h1.applyNextWAL()
		h1.beginSSTBuild()
		h1.finishSSTIngest()
		h1.sealAndFsyncSegment(1) // Emits SealSegmentBySize(1) + FsyncSegment(1)!
		h1.advanceWALFloor()
		h1.advanceWALFloor()
		h1.verifyQuiescentDone()
		requireQueueV2Conform(t, bin, "QueueDirectToCold_SealBySize", "QueueDirectToCold.tla", "QueueDirectToCold.cfg", h1.obs)

		// Part B: Crash with 1 Fsynced durable segment (bucket 1, in sstLive) +
		// 1 Open un-fsynced segment (bucket 2) AND an active off-lock BeginSSTBuild!
		h2 := newDirectColdConformHarness(t, 411)
		h2.stageEnqueue(1, 1)
		h2.commitWAL()
		h2.applyNextWAL()
		h2.beginSSTBuild()
		h2.finishSSTIngest()      // item 1 is durable in Pebble SST!
		h2.sealAndFsyncSegment(1) // seg 1 is Fsynced!
		h2.stageEnqueue(2, 2)     // item 2 in bucket 2 (seg 2 stays Open!)
		h2.commitWAL()
		h2.applyNextWAL()
		h2.beginSSTBuild()   // SST build for item 2 active mid-crash!
		h2.crashAndRecover() // seg 1 Fsynced + sstLive={1} survive; seg 2 Open & SST build wiped!
		h2.applyNextWAL()    // replay item 1 (reuses surviving Fsynced seg 1!)
		h2.applyNextWAL()    // replay item 2 (fresh Open seg 2!)
		h2.beginSSTBuild()
		h2.finishSSTIngest()
		h2.sealAndFsyncSegment(2)
		h2.advanceWALFloor()
		h2.advanceWALFloor()
		h2.verifyQuiescentDone()
		requireQueueV2Conform(t, bin, "QueueDirectToCold_MixedFsyncedOpenAndMidBuildCrash", "QueueDirectToCold.tla", "QueueDirectToCold.cfg", h2.obs)
	})

	t.Run("CrashRecoveryMidUnfsyncedAndReplayNoResurrection", func(t *testing.T) {
		h := newDirectColdConformHarness(t, 402)
		h.stageEnqueue(1, 1)
		h.stageEnqueue(2, 1) // uncommitted before crash #1!
		h.commitWAL()
		h.applyNextWAL()
		// Crash #1: wipes uncommitted item 2 and un-fsynced segment 1; replays committed item 1.
		h.crashAndRecover()
		h.applyNextWAL()
		h.stageDelete(1)
		h.commitWAL()
		h.applyNextWAL() // Delete(1) pins WALReclaimFloor before FlushIndex!
		h.flushDurableDeletes()
		// Crash #2: replays committed Enqueue(1) onto durable deletedItems={1} (must NOT resurrect!).
		h.crashAndRecover()
		h.applyNextWAL() // no-op replay of Enqueue(1)
		h.applyNextWAL() // replay of Delete(1)
		h.flushDurableDeletes()
		h.advanceWALFloor()
		h.advanceWALFloor()
		h.verifyQuiescentDone()
		requireQueueV2Conform(t, bin, "QueueDirectToCold_CrashRecoveryReplayNoResurrection", "QueueDirectToCold.tla", "QueueDirectToCold.cfg", h.obs)
	})

	t.Run("UnflushedPostDeleteAndMidWriteCrashRecovery", func(t *testing.T) {
		// Part A: Pure un-flushed write crash trace (zero FlushAndSync, zero
		// FlushPendingSST, zero FlushIndex before crash) verified via everystate -hidden 0.
		h := newDirectColdConformHarness(t, 412)
		h.stageEnqueue(1, 1)
		h.stageEnqueue(2, 2)
		h.commitWAL()
		h.commitWAL()
		h.applyNextWAL()
		h.applyNextWAL()
		// Crash immediately after un-flushed direct-to-cold writes!
		h.crashAndRecover()
		h.applyNextWAL()
		h.applyNextWAL()
		h.beginSSTBuild()
		h.finishSSTIngest()
		h.sealAndFsyncSegment(1)
		h.sealAndFsyncSegment(2)
		h.advanceWALFloor()
		h.advanceWALFloor()
		h.verifyQuiescentDone()
		requireQueueV2Conform(t, bin, "QueueDirectToCold_UnflushedWriteCrashRecovery", "QueueDirectToCold.tla", "QueueDirectToCold.cfg", h.obs)

		// Part B: Real un-flushed post-delete crash boundary (NO FlushIndex, NO
		// FlushAndSync, NO FlushPendingSST before crash): verify WALReclaimFloor
		// keeps both Enqueue(1) and Delete(1) retained across crash, replay does
		// not resurrect item 1, and item 2 survives with exact payload bytes.
		h2 := newDirectColdConformHarness(t, 413)
		h2.stageEnqueue(1, 1)
		h2.stageEnqueue(2, 2)
		h2.commitWAL()
		h2.commitWAL()
		h2.applyNextWAL()
		h2.applyNextWAL()
		h2.stageDelete(1)
		h2.commitWAL()
		h2.applyNextWAL() // Delete(1) applied to memtable only (no FlushIndex).
		if floor := h2.part.WALReclaimFloor(); floor == 0 || floor > uint64(h2.baseSeq)+3 {
			t.Fatalf("expected WALReclaimFloor to pin <= Delete(1) LSN before FlushIndex, got %d", floor)
		}

		// Abrupt crash without FlushIndex, FlushAndSync, or FlushPendingSST.
		commitBeforeCrash := h2.realCommitLSN()
		_ = h2.part.Close()
		_ = h2.cstore.Close()
		_ = h2.clog.Close()
		_ = h2.memPart.Close()
		h2.fs.Crash(sim.PowerLossDropAll)
		if err := h2.memPool.DBForGroup(1).Crash(); err != nil {
			t.Fatalf("MemDB.Crash: %v", err)
		}
		mh, err := h2.memPool.OpenPartition(1, 1)
		if err != nil {
			t.Fatalf("OpenPartition after post-delete crash: %v", err)
		}
		h2.memPart = mh
		h2.openStack(true)
		for idx := h2.walFloor; idx <= commitBeforeCrash; idx++ {
			if err := h2.part.StageEnvelope(h2.wal[idx-1].env); err != nil {
				t.Fatalf("re-stage WAL %d after post-delete crash: %v", idx, err)
			}
		}
		h2.part.CommitUpTo(h2.baseSeq + partition.PartitionSeq(commitBeforeCrash))
		for idx := h2.walFloor; idx <= commitBeforeCrash; idx++ {
			applied, _, err := h2.part.ApplyNextCommitted(h2.ctx)
			if err != nil || !applied {
				t.Fatalf("ApplyNextCommitted(%d) after post-delete crash: applied=%v err=%v", idx, applied, err)
			}
		}
		// Item 1 must NOT be visible; item 2 must be intact and claimable.
		if _, ok, err := h2.cstore.LookupExactItem(h2.ctx, h2.qid, h2.keys[1], h2.enqSeq[1]); err != nil || ok {
			t.Fatalf("un-flushed post-delete crash resurrected item 1: ok=%v err=%v", ok, err)
		}
		due, err := h2.cstore.ScanDueOrder(h2.ctx, h2.qid, math.MaxInt64, 16)
		if err != nil || len(due) != 1 || due[0].ItemKey != h2.keys[2] {
			t.Fatalf("ScanDueOrder after un-flushed post-delete crash: due=%+v err=%v", due, err)
		}
		h2.clk.Advance(10 * time.Minute)
		got2, ok2, err := h2.part.GetItemPayload(h2.ctx, h2.ptr, h2.keys[2])
		if err != nil || !ok2 || !bytes.Equal(got2, bytes.Repeat([]byte{byte('X' + 2)}, 128)) {
			t.Fatalf("item 2 payload mismatch after un-flushed post-delete crash: ok=%v err=%v len=%d", ok2, err, len(got2))
		}
	})

	t.Run("NegativeControl_ExposeBeforeCommitRejected", func(t *testing.T) {
		h := newDirectColdConformHarness(t, 403)
		h.negAllowInvalid = true
		h.stageEnqueue(1, 1)

		// Real code-level fault: expose item 1 into coldstore pendingDelta BEFORE
		// CommitWAL via PutDirectCold, then observe real storage state via readState().
		if _, err := h.cstore.PutDirectCold(h.ctx, coldstore.SpillEntry{
			QueueID:    h.qid,
			ItemKey:    h.keys[1],
			AtMS:       h.atMS[1],
			EnqueueSeq: h.enqSeq[1],
			WALSeq:     h.enqSeq[1],
			Payload:    bytes.Repeat([]byte{byte('X' + 1)}, 128),
		}); err != nil {
			t.Fatalf("fault PutDirectCold before commit: %v", err)
		}
		h.obs[len(h.obs)-1].State = h.readState()
		requireQueueV2ConformRejected(t, bin, "QueueDirectToCold_NegExposeBeforeCommit", "QueueDirectToCold.tla", "QueueDirectToCold.cfg", h.obs)
	})

	t.Run("NegativeControl_AdvanceWALFloorBeforeFsyncRejected", func(t *testing.T) {
		h := newDirectColdConformHarness(t, 404)
		h.negAllowInvalid = true
		h.stageEnqueue(1, 1)
		h.commitWAL()
		h.applyNextWAL()

		// Real code-level storage fault: suppress Fdatasync on coldlog segment files
		// during FlushPendingSST so coldstore believes the Open segment is durable
		// and releases WALReclaimFloor while seg 1 is still un-fsynced (Open).
		h.fsWrap.dropSegFsync.Store(true)
		h.beginSSTBuild()
		h.finishSSTIngest()
		h.fsWrap.dropSegFsync.Store(false)
		if h.fsWrap.droppedFsyncs.Load() == 0 {
			t.Fatal("expected dropFsyncFS fault hook to intercept at least one segment Fdatasync")
		}
		// Because WALReclaimFloor dropped to 0 without fsyncing seg 1, advanceWALFloor()
		// genuinely advances walFloor to 2 while segState[1] == "Open"!
		h.advanceWALFloor()
		requireQueueV2ConformRejected(t, bin, "QueueDirectToCold_NegWALReclaimBeforeFsync", "QueueDirectToCold.tla", "QueueDirectToCold.cfg", h.obs)
	})

	t.Run("NegativeControl_SSTResurrectsDeleteRejected", func(t *testing.T) {
		h := newDirectColdConformHarness(t, 405)
		h.negAllowInvalid = true
		h.stageEnqueue(1, 1)
		h.commitWAL()
		h.applyNextWAL()

		// Real code-level storage fault: arm sstHookBackend.dropExcludesOnIngest so
		// the SST built at BeginSSTBuild ingests into Pebble without applying
		// post-build delete exclusions (reproducing BugSSTResurrectsDelete).
		h.hookIdx.dropExcludesOnIngest = true
		h.beginSSTBuild()
		h.stageDelete(1)
		h.commitWAL()
		h.applyNextWAL()
		h.finishSSTIngest()
		h.hookIdx.dropExcludesOnIngest = false

		// Verify item 1 was genuinely resurrected in real Pebble before checking rejection.
		if _, ok, err := h.cstore.LookupExactItem(h.ctx, h.qid, h.keys[1], h.enqSeq[1]); err != nil || !ok {
			t.Fatalf("expected fault SST ingest to resurrect item 1 in Pebble, got ok=%v err=%v", ok, err)
		}
		requireQueueV2ConformRejected(t, bin, "QueueDirectToCold_NegSSTResurrectsDelete", "QueueDirectToCold.tla", "QueueDirectToCold.cfg", h.obs)
	})
}
