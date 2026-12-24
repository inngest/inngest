package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
)

// TestColdReadMetadataSinglePread verifies that ReadMetadataContext executes
// strictly 1 x 4 KiB Pread (via coldlog.WithRangeReadCounter) across NormalRun
// (both < 4 KiB trailing record and multi-page run) and Manifest (oversized 6 MiB
// run), in both unsealed active and sealed segments.
func TestColdReadMetadataSinglePread(t *testing.T) {
	rng := sim.NewRand(6101)
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	fs := sim.NewSimFS(rng.Derive("disk"))
	fs.SetRequireAlignedIO(cold.PageSize)

	fdCache := coldlog.NewSharedFDCache(16)
	readPool, err := coldlog.NewReadBufferPool(coldlog.ReadBufferPoolConfig{
		MaxNodeBytes:   8 << 20,
		MaxTenantBytes: 4 << 20,
	})
	if err != nil {
		t.Fatalf("NewReadBufferPool: %v", err)
	}
	defer readPool.Close()

	st, err := cold.Open(fs,
		cold.WithClock(clk),
		cold.WithSyncIO(true),
		cold.WithSharedFDCache(fdCache),
		cold.WithReadBufferPool(readPool),
		cold.WithPartitionID(7),
	)
	if err != nil {
		t.Fatalf("cold.Open: %v", err)
	}
	defer func() {
		if err := st.Close(); err != nil {
			t.Fatalf("st.Close: %v", err)
		}
		if stats := fdCache.Stats(); stats.OpenCount != 0 || stats.DrainingCount != 0 {
			t.Fatalf("SharedFDCache leaked FDs after Close: %+v", stats)
		}
		if inUse := readPool.InUseBytes(); inUse != 0 {
			t.Fatalf("ReadBufferPool leaked %d bytes", inUse)
		}
	}()

	makeRun := func(ts uint64, stepSizes []int) *cold.ColdRunData {
		id := ulid.MustNew(ts, bytes.NewReader(rng.Bytes(16)))
		steps := make([]cold.ColdStep, len(stepSizes))
		stack := make([]string, len(stepSizes))
		for i, sz := range stepSizes {
			sid := fmt.Sprintf("step-%d", i)
			stack[i] = sid
			steps[i] = cold.ColdStep{
				ID:         sid,
				Data:       bytes.Repeat([]byte{byte('a' + i%26)}, sz),
				StackIndex: uint16(i),
			}
		}
		return &cold.ColdRunData{
			RunID:       id,
			Generation:  1,
			MetaBytes:   []byte(fmt.Sprintf(`{"id":%q,"v":1}`, id.String())),
			EventsBytes: []byte(`[{"name":"cold/pread"}]`),
			StackIDs:    stack,
			Steps:       steps,
		}
	}

	// 1. Multi-page NormalRun (64 KiB)
	rMulti := makeRun(1_766_000_000_001, []int{64 << 10})
	locMulti, err := st.WriteRun(rMulti)
	if err != nil {
		t.Fatalf("WriteRun(multi): %v", err)
	}

	// 2. Trailing < 4 KiB NormalRun (exercises the validEndOff < recOff+PageSize path)
	rSmall := makeRun(1_766_000_000_002, []int{128})
	locSmall, err := st.WriteRun(rSmall)
	if err != nil {
		t.Fatalf("WriteRun(small): %v", err)
	}

	// 3. Manifest with 6 MiB oversized step (> 4 MiB tenant ReadBufferPool cap!)
	rOver := makeRun(1_766_000_000_003, []int{6 << 20})
	locOver, err := st.WriteRun(rOver)
	if err != nil {
		t.Fatalf("WriteRun(oversized): %v", err)
	}

	assertOnePread := func(phase string, loc cold.ColdLoc, wantID ulid.ULID, wantMeta []byte) {
		t.Helper()
		var counter coldlog.ReadCounter
		ctx := coldlog.WithRangeReadCounter(context.Background(), &counter)
		cm, err := st.ReadMetadataContext(ctx, loc)
		if err != nil {
			t.Fatalf("%s ReadMetadataContext: %v", phase, err)
		}
		if cm.RunID != wantID || !bytes.Equal(cm.MetaBytes, wantMeta) {
			t.Fatalf("%s metadata mismatch: got id=%s meta=%q", phase, cm.RunID, cm.MetaBytes)
		}
		if counter.Calls.Load() != 1 || counter.Bytes.Load() != cold.PageSize {
			t.Fatalf("%s Pread count = (%d calls, %d bytes), want strictly (1, %d)",
				phase, counter.Calls.Load(), counter.Bytes.Load(), cold.PageSize)
		}
		if readPool.InUseBytes() != 0 {
			t.Fatalf("%s ReadBufferPool leaked %d bytes", phase, readPool.InUseBytes())
		}
	}

	// Active (unsealed) segment checks
	assertOnePread("active-multi-normal", locMulti, rMulti.RunID, rMulti.MetaBytes)
	assertOnePread("active-trailing-small", locSmall, rSmall.RunID, rSmall.MetaBytes)
	assertOnePread("active-oversized-manifest", locOver, rOver.RunID, rOver.MetaBytes)

	// Seal all segments and re-verify strictly 1 x 4 KiB Pread on sealed segments
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock: %v", err)
	}
	assertOnePread("sealed-multi-normal", locMulti, rMulti.RunID, rMulti.MetaBytes)
	assertOnePread("sealed-trailing-small", locSmall, rSmall.RunID, rSmall.MetaBytes)
	assertOnePread("sealed-oversized-manifest", locOver, rOver.RunID, rOver.MetaBytes)
}

// TestColdRecoveryZeroPayloadReads verifies that reopening and recovering a
// cold.Store with sealed Run segments reads ONLY headers, RunUserFooters, and
// MetaIndex blocks — performing 0 payload page reads across 120 runs (including
// multi-page NormalRuns, sub-4 MiB Deltas, and 6 MiB Oversized runs).
func TestColdRecoveryZeroPayloadReads(t *testing.T) {
	rng := sim.NewRand(6102)
	clk := sim.NewSimClock(time.Unix(1_766_000_100, 0))
	fs := sim.NewSimFS(rng.Derive("disk"))
	fs.SetRequireAlignedIO(cold.PageSize)

	st, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true), cold.WithPartitionID(9))
	if err != nil {
		t.Fatalf("cold.Open: %v", err)
	}

	const (
		numNormal    = 110
		numDeltaRuns = 8
		numOversized = 2
	)
	var totalPayloadBytes int64
	wantRuns := make(map[ulid.ULID]uint32, numNormal+numDeltaRuns+numOversized)

	for i := 0; i < numNormal; i++ {
		id := ulid.MustNew(uint64(1_766_000_100_000+i), bytes.NewReader(rng.Bytes(16)))
		step := bytes.Repeat([]byte{'N'}, 32<<10) // 32 KiB payload per normal run
		totalPayloadBytes += int64(len(step))
		if _, err := st.WriteRun(&cold.ColdRunData{
			RunID:       id,
			Generation:  1,
			MetaBytes:   []byte(`{"kind":"normal"}`),
			EventsBytes: []byte(`[{"e":1}]`),
			StackIDs:    []string{"s0"},
			Steps:       []cold.ColdStep{{ID: "s0", Data: step, StackIndex: 0}},
		}); err != nil {
			t.Fatalf("WriteRun normal %d: %v", i, err)
		}
		wantRuns[id] = 1
	}
	for i := 0; i < numDeltaRuns; i++ {
		id := ulid.MustNew(uint64(1_766_000_200_000+i), bytes.NewReader(rng.Bytes(16)))
		step := bytes.Repeat([]byte{'D'}, 300<<10) // 300 KiB -> StreamKindRunDelta + Manifest
		totalPayloadBytes += int64(len(step))
		if _, err := st.WriteRun(&cold.ColdRunData{
			RunID:       id,
			Generation:  1,
			MetaBytes:   []byte(`{"kind":"delta"}`),
			EventsBytes: []byte(`[{"e":2}]`),
			StackIDs:    []string{"s0"},
			Steps:       []cold.ColdStep{{ID: "s0", Data: step, StackIndex: 0}},
		}); err != nil {
			t.Fatalf("WriteRun delta %d: %v", i, err)
		}
		wantRuns[id] = 1
	}
	for i := 0; i < numOversized; i++ {
		id := ulid.MustNew(uint64(1_766_000_300_000+i), bytes.NewReader(rng.Bytes(16)))
		step := bytes.Repeat([]byte{'O'}, 6<<20) // 6 MiB -> StreamKindRunOversized + Manifest
		totalPayloadBytes += int64(len(step))
		if _, err := st.WriteRun(&cold.ColdRunData{
			RunID:       id,
			Generation:  1,
			MetaBytes:   []byte(`{"kind":"oversized"}`),
			EventsBytes: []byte(`[{"e":3}]`),
			StackIDs:    []string{"s0"},
			Steps:       []cold.ColdStep{{ID: "s0", Data: step, StackIndex: 0}},
		}); err != nil {
			t.Fatalf("WriteRun oversized %d: %v", i, err)
		}
		wantRuns[id] = 1
	}

	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock: %v", err)
	}
	segs := st.ColdLog().ListSegments()
	var totalMetaAndHeaderBound int64
	for _, info := range segs {
		// Each sealed segment reads at most:
		// Open: header (4 KiB) + footer (4 KiB) = 8 KiB
		// Recover (ForEachRecordMeta): aligned MetaIndex pages (metaIndexLen rounded up to 4 KiB)
		// Oversized segments are skipped cleanly via RunUserFooter (0 MetaIndex reads).
		metaAligned := (int64(info.MetaIndexLen) + cold.PageSize - 1) &^ (cold.PageSize - 1)
		totalMetaAndHeaderBound += 2*cold.PageSize + metaAligned
	}
	if err := st.Close(); err != nil {
		t.Fatalf("st.Close: %v", err)
	}

	// Reopen & Recover: measure exact disk BytesRead.
	bytesBefore := fs.Stats().BytesRead
	st2, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true), cold.WithPartitionID(9))
	if err != nil {
		t.Fatalf("reopen cold.Open: %v", err)
	}
	defer func() { _ = st2.Close() }()

	rec, err := st2.Recover()
	if err != nil {
		t.Fatalf("Recover: %v", err)
	}
	bytesRead := fs.Stats().BytesRead - bytesBefore

	if len(rec.LiveRuns) != len(wantRuns) {
		t.Fatalf("recovered %d live runs, want %d", len(rec.LiveRuns), len(wantRuns))
	}
	for _, rr := range rec.LiveRuns {
		if wantGen, ok := wantRuns[rr.RunID]; !ok || rr.Generation != wantGen {
			t.Fatalf("unexpected recovered run %s gen=%d", rr.RunID, rr.Generation)
		}
	}

	// Total bytes read during Open + Recover must NOT touch any step/event payload
	// pages: only header+footer+metaIndex plus 1x4 KiB Manifest descriptor page
	// per live Manifest run (0 NormalRun payloads, 0 Delta/Oversized payloads!).
	manifestDescBound := int64(numDeltaRuns+numOversized) * cold.PageSize
	totalBound := totalMetaAndHeaderBound + manifestDescBound
	if bytesRead > totalBound {
		t.Fatalf("recovery read %d bytes > header+footer+metaIndex+manifestDesc bound %d bytes (payload=%d B) — payload pages were read!",
			bytesRead, totalBound, totalPayloadBytes)
	}
	t.Logf("recovery zero-payload-reads verified: %d runs, payload=%d B, total Open+Recover BytesRead=%d B (bound=%d B)",
		len(wantRuns), totalPayloadBytes, bytesRead, totalBound)
}

// --- Stateful Crash & Fault Fuzzer for Run Engine on coldlog ---

type coldFuzzOracleRun struct {
	id         tieredID
	ver        int
	idem       string
	metaBody   []byte
	events     [][]byte
	steps      map[string][]byte
	stepOrder  []string
	deleted    bool
	everCold   bool
	isLarge    bool
	oversized  bool
}

type coldFuzzPinnedSnap struct {
	snap    *CatchupSnapshot
	movePin *coldlog.MovePin
}

type coldFuzzHarness struct {
	t        *testing.T
	seed     int64
	trace    bool
	rng      *sim.Rand
	clock    *sim.SimClock
	pclk     *processClock
	walFS    *sim.SimFS
	coldFS   *sim.SimFS
	fdCache  *coldlog.SharedFDCache
	readPool *coldlog.ReadBufferPool
	ioPool   *sys.IOPool
	eng      *Engine

	acct, env, app, fn uuid.UUID
	runs               map[ulid.ULID]*coldFuzzOracleRun
	runIDs             []ulid.ULID
	stepSeq            int
	maxColdFlushedLSN  uint64
	activePins         []coldFuzzPinnedSnap
	enospcTested       bool
	crashes            int
}

func (h *coldFuzzHarness) logf(format string, args ...any) {
	if h.trace {
		h.t.Logf("[seed=%d] "+format, append([]any{h.seed}, args...)...)
	}
}

func (h *coldFuzzHarness) openEngine() {
	h.t.Helper()
	h.pclk = newProcessClock(h.clock)
	eng, err := New(
		WithClock(h.pclk),
		WithShardID(11),
		WithArenaBytes(32<<20),
		WithMaxOverflowBytes(32<<20),
		WithPoisonOnFree(true),
		WithWALStore(h.walFS, wal.WithSegmentBytes(256<<10)),
		WithColdStore(h.coldFS,
			cold.WithSyncIO(true),
			cold.WithSegmentTargetBytes(2<<20), // 2 MiB normal segments -> frequent seals & rotations
		),
		WithColdSharedFDCache(h.fdCache),
		WithColdReadBufferPool(h.readPool),
		WithColdIOPool(h.ioPool),
		WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		h.t.Fatalf("seed=%d New: %v", h.seed, err)
	}
	h.eng = eng
}

func (h *coldFuzzHarness) releaseAllPins() {
	for _, p := range h.activePins {
		if p.snap != nil {
			p.snap.Unpin()
		}
		if p.movePin != nil {
			p.movePin.Release()
		}
	}
	h.activePins = nil
}

func (h *coldFuzzHarness) liveRunIDs() []ulid.ULID {
	var out []ulid.ULID
	for _, id := range h.runIDs {
		if r := h.runs[id]; r != nil && !r.deleted {
			out = append(out, id)
		}
	}
	return out
}

func (h *coldFuzzHarness) coldLiveRunIDs() []ulid.ULID {
	var out []ulid.ULID
	for _, id := range h.runIDs {
		r := h.runs[id]
		if r == nil || r.deleted {
			continue
		}
		if ent, ok := h.eng.IndexLookup(id); ok {
			ts := ent.TierState()
			if ts == TierCold || ts == TierColdWithHotDelta {
				out = append(out, id)
			}
		}
	}
	return out
}

func (h *coldFuzzHarness) makePayload(size int, tag byte) []byte {
	// Deterministic JSON string of exact length size.
	return makeJSONString(size, tag)
}

func (h *coldFuzzHarness) assertInvariants(phase string) {
	h.t.Helper()

	if h.eng.cold.Halted() {
		h.t.Fatalf("seed=%d [%s] cold store unexpectedly halted: %v", h.seed, phase, h.eng.cold.HaltErr())
	}

	// 1. ReadBufferPool must have 0 bytes in use at idle.
	if inUse := h.readPool.InUseBytes(); inUse != 0 {
		h.t.Fatalf("seed=%d [%s] ReadBufferPool.InUseBytes = %d at idle, want 0", h.seed, phase, inUse)
	}

	// 2. Flushed LSN monotonicity.
	curFlushed := h.eng.coldMaxFlushedLSN.Load()
	if curFlushed < h.maxColdFlushedLSN {
		h.t.Fatalf("seed=%d [%s] coldMaxFlushedLSN regressed: %d < %d", h.seed, phase, curFlushed, h.maxColdFlushedLSN)
	}
	h.maxColdFlushedLSN = curFlushed

	// 3. Build live coldlog segment set for raw-storage bijection.
	clog := h.eng.cold.ColdLog()
	clogSegs := make(map[uint64]coldlog.SegmentInfo)
	for _, info := range clog.ListSegments() {
		clogSegs[info.SegmentID] = info
	}

	// 4. Verify every oracle run (live & deleted):
	//    - Live runs exist in RunIndex; if TierCold / TierColdWithHotDelta,
	//      their ColdLoc points to a live coldlog segment AND HasOnDiskBlocks == true.
	//    - Deleted runs must NEVER be live in RunIndex (zero resurrection).
	liveOracleCount := 0
	for _, id := range h.runIDs {
		or := h.runs[id]
		ent, ok := h.eng.IndexLookup(id)
		if or.deleted {
			if ok && ent.IsLive() {
				h.t.Fatalf("seed=%d [%s] RESURRECTION: deleted run %s is live in RunIndex (tier=%d)",
					h.seed, phase, id, ent.TierState())
			}
			continue
		}
		liveOracleCount++
		if !ok || !ent.IsLive() {
			h.t.Fatalf("seed=%d [%s] LOST RUN: live run %s missing/dead in RunIndex (ok=%v)", h.seed, phase, id, ok)
		}
		ts := ent.TierState()
		if ts == TierCold || ts == TierColdWithHotDelta {
			var loc cold.ColdLoc
			if ts == TierCold {
				loc = cold.ColdLoc(ent.ColdLoc())
			} else {
				sp, bucket := h.eng.index.lockSprig(id)
				if _, entPtr, found := sp.findLocked(bucket, id); found {
					loc = h.eng.slotColdLocLocked(entPtr, 0)
				}
				sp.mu.Unlock()
			}
			if loc.IsZero() {
				h.t.Fatalf("seed=%d [%s] run %s tier=%d has zero ColdLoc", h.seed, phase, id, ts)
			}
			segID, pageOff, pageCnt, _, isOver := cold.DecodeColdLoc(loc)
			info, segOK := clogSegs[segID]
			if !segOK {
				h.t.Fatalf("seed=%d [%s] DANGLING ColdLoc: run %s points to missing segID=%d", h.seed, phase, id, segID)
			}
			recOff := uint64(pageOff) * cold.PageSize
			if recOff >= info.ValidEndOff {
				h.t.Fatalf("seed=%d [%s] ColdLoc out of bounds: run %s seg=%d recOff=%d >= validEndOff=%d",
					h.seed, phase, id, segID, recOff, info.ValidEndOff)
			}
			if !isOver && pageCnt == 0 {
				h.t.Fatalf("seed=%d [%s] non-oversized run %s has pageCnt=0", h.seed, phase, id)
			}
			if !h.eng.cold.HasOnDiskBlocks(id) {
				h.t.Fatalf("seed=%d [%s] runSegIdx drift: cold run %s has HasOnDiskBlocks=false", h.seed, phase, id)
			}
		}
	}

	if gotLive := h.eng.ResourceStats().LiveRuns; gotLive != int64(liveOracleCount) {
		h.t.Fatalf("seed=%d [%s] ResourceStats.LiveRuns=%d, oracle=%d", h.seed, phase, gotLive, liveOracleCount)
	}

	// 5. Spot-check full CRC payload read on up to 2 live runs (always including an oversized run if present).
	ctx := context.Background()
	live := h.liveRunIDs()
	checked := make(map[ulid.ULID]bool)
	for _, id := range live {
		if h.runs[id].oversized {
			h.verifyRunContent(ctx, phase, id)
			checked[id] = true
			break
		}
	}
	if len(live) > 0 {
		pick := live[h.rng.IntN(len(live))]
		if !checked[pick] {
			h.verifyRunContent(ctx, phase, pick)
		}
	}
}

func (h *coldFuzzHarness) verifyRunContent(ctx context.Context, phase string, id ulid.ULID) {
	h.t.Helper()
	or := h.runs[id]
	md, _, err := engLoadMeta(ctx, h.eng, id)
	if err != nil {
		h.t.Fatalf("seed=%d [%s] LoadMeta(%s): %v", h.seed, phase, id, err)
	}
	if !bytes.Equal(md.Body, or.metaBody) {
		h.t.Fatalf("seed=%d [%s] MetaBody mismatch for %s: got=%q want=%q", h.seed, phase, id, md.Body, or.metaBody)
	}
	if len(or.stepOrder) > 0 {
		// Targeted step read (stresses ReadStepsWithIDs + chunked ReadBufferPool streaming on >4 MiB steps!)
		pickStep := or.stepOrder[h.rng.IntN(len(or.stepOrder))]
		gotMap, err := h.eng.LoadItemsByID(ctx, id, []string{pickStep})
		if err != nil {
			h.t.Fatalf("seed=%d [%s] LoadItemsByID(%s, %s): %v", h.seed, phase, id, pickStep, err)
		}
		if !bytes.Equal(gotMap[pickStep], or.steps[pickStep]) {
			h.t.Fatalf("seed=%d [%s] Step %s data mismatch for %s (gotLen=%d wantLen=%d)",
				h.seed, phase, pickStep, id, len(gotMap[pickStep]), len(or.steps[pickStep]))
		}
	}
	all, err := engLoadAll(ctx, h.eng, id)
	if err != nil {
		h.t.Fatalf("seed=%d [%s] LoadAll(%s): %v", h.seed, phase, id, err)
	}
	if len(all.Items) != len(or.steps) {
		h.t.Fatalf("seed=%d [%s] LoadAll(%s) step count=%d want=%d", h.seed, phase, id, len(all.Items), len(or.steps))
	}
	for sid, wantData := range or.steps {
		if !bytes.Equal(all.Items[sid], wantData) {
			h.t.Fatalf("seed=%d [%s] LoadAll(%s) step %s mismatch", h.seed, phase, id, sid)
		}
	}
	if h.readPool.InUseBytes() != 0 {
		h.t.Fatalf("seed=%d [%s] ReadBufferPool leaked %d bytes after reading %s",
			h.seed, phase, h.readPool.InUseBytes(), id)
	}
}

func (h *coldFuzzHarness) opCreateRun(kind int) {
	ctx := context.Background()
	h.clock.Advance(10 * time.Millisecond)
	id := makeTieredID(h.rng, h.clock, h.acct, h.env, h.app, h.fn)
	idem := fmt.Sprintf("idem-%d-%d", h.seed, len(h.runIDs))
	evt := []byte(fmt.Sprintf(`{"name":"fuzz/evt","i":%d}`, len(h.runIDs)))

	var stepSize int
	var isLarge, oversized bool
	switch kind {
	case 0: // NormalRun (2-12 KiB)
		stepSize = (2 + h.rng.IntN(10)) << 10
	case 1: // Sub-2 MiB Manifest+Delta (300-400 KiB -> > 256 KiB Normal threshold, < 2 MiB SegmentTarget)
		stepSize = (300 + h.rng.IntN(100)) << 10
		isLarge = true
	default: // Oversized (> 4 MiB ReadBufferPool cap & > 2 MiB SegmentTarget: 5-6 MiB)
		stepSize = (5 << 20) + h.rng.IntN(1<<20)
		isLarge = true
		oversized = true
	}

	stepID := fmt.Sprintf("s0-%d", h.stepSeq)
	h.stepSeq++
	stepData := h.makePayload(stepSize, byte('A'+h.rng.IntN(26)))

	req := tieredCreateReq(id, 1, idem, evt)
	req.Items = []record.KeyedBlob{{ID: stepID, Data: stepData}}
	if _, err := h.eng.CreateRecord(ctx, req); err != nil {
		h.t.Fatalf("seed=%d CreateRecord(kind=%d size=%d): %v", h.seed, kind, stepSize, err)
	}
	if err := h.eng.FlushWAL(); err != nil {
		h.t.Fatalf("seed=%d FlushWAL(create): %v", h.seed, err)
	}

	or := &coldFuzzOracleRun{
		id:        id,
		ver:       1,
		idem:      idem,
		metaBody:  append([]byte(nil), req.Meta.Body...),
		events:    [][]byte{evt},
		steps:     map[string][]byte{stepID: stepData},
		stepOrder: []string{stepID},
		isLarge:   isLarge,
		oversized: oversized,
	}
	h.runs[id.RunID] = or
	h.runIDs = append(h.runIDs, id.RunID)
	h.logf("CreateRun id=%s kind=%d stepSize=%d", id.RunID, kind, stepSize)

	// Frequently flush immediately to cold so cold segments populate rapidly.
	if oversized || h.rng.IntN(10) < 7 {
		if err := h.eng.FlushRun(id.RunID); err != nil {
			h.t.Fatalf("seed=%d FlushRun(%s): %v", h.seed, id.RunID, err)
		}
		or.everCold = true
	}
}

func (h *coldFuzzHarness) opWakeupStep() {
	ctx := context.Background()
	live := h.liveRunIDs()
	if len(live) == 0 {
		h.opCreateRun(0)
		return
	}
	// Prefer cold runs to exercise TierCold -> TierColdWithHotDelta wakeups.
	coldLive := h.coldLiveRunIDs()
	var pick ulid.ULID
	if len(coldLive) > 0 && h.rng.IntN(10) < 8 {
		pick = coldLive[h.rng.IntN(len(coldLive))]
	} else {
		pick = live[h.rng.IntN(len(live))]
	}
	or := h.runs[pick]

	var stepSize int
	switch h.rng.IntN(10) {
	case 0: // Oversized delta step (5 MiB) -> forces Oversized segment promotion/append!
		if !or.oversized {
			stepSize = 5 << 20
			or.isLarge = true
			or.oversized = true
		} else {
			stepSize = 4 << 10
		}
	case 1, 2: // Sub-target delta step (280 KiB -> promotes NormalRun to Manifest+Delta)
		stepSize = 280 << 10
		or.isLarge = true
	default: // Compact delta step (2-8 KiB)
		stepSize = (2 + h.rng.IntN(6)) << 10
	}

	stepID := fmt.Sprintf("sw-%d", h.stepSeq)
	h.stepSeq++
	stepData := h.makePayload(stepSize, byte('a'+h.rng.IntN(26)))

	if _, err := engAppendItem(ctx, h.eng, pick, stepID, stepData, 0); err != nil {
		h.t.Fatalf("seed=%d engAppendItem(%s, size=%d): %v", h.seed, pick, stepSize, err)
	}
	if err := h.eng.FlushWAL(); err != nil {
		h.t.Fatalf("seed=%d FlushWAL(step): %v", h.seed, err)
	}
	or.steps[stepID] = stepData
	or.stepOrder = append(or.stepOrder, stepID)
	h.logf("WakeupStep id=%s step=%s size=%d", pick, stepID, stepSize)

	if h.rng.IntN(2) == 0 {
		if err := h.eng.FlushRun(pick); err != nil {
			h.t.Fatalf("seed=%d FlushRun(delta %s): %v", h.seed, pick, err)
		}
		or.everCold = true
	}
}

func (h *coldFuzzHarness) opDeleteRun() {
	ctx := context.Background()
	live := h.liveRunIDs()
	if len(live) == 0 {
		return
	}
	pick := live[h.rng.IntN(len(live))]
	if err := engDelete(ctx, h.eng, pick); err != nil {
		h.t.Fatalf("seed=%d DeleteRecord(%s): %v", h.seed, pick, err)
	}
	if err := h.eng.FlushWAL(); err != nil {
		h.t.Fatalf("seed=%d FlushWAL(delete): %v", h.seed, err)
	}
	h.runs[pick].deleted = true
	h.logf("DeleteRun id=%s", pick)

	if h.rng.IntN(2) == 0 {
		if err := h.eng.FlushTombstones(); err != nil {
			h.t.Fatalf("seed=%d FlushTombstones: %v", h.seed, err)
		}
	}
}

func (h *coldFuzzHarness) opPinOrUnpin() {
	if len(h.activePins) > 0 && (len(h.activePins) >= 2 || h.rng.IntN(2) == 0) {
		// Release oldest pin and verify RecycleFreedBlocks reconciles cleanly.
		p := h.activePins[0]
		h.activePins = h.activePins[1:]
		if p.snap != nil {
			p.snap.Unpin()
		}
		if p.movePin != nil {
			p.movePin.Release()
		}
		if _, err := h.eng.cold.RecycleFreedBlocks(); err != nil {
			h.t.Fatalf("seed=%d RecycleFreedBlocks(after unpin): %v", h.seed, err)
		}
		h.logf("Unpin (remaining=%d)", len(h.activePins))
		return
	}

	if h.rng.IntN(2) == 0 {
		snapLSN := h.eng.AppliedLSN()
		snap, err := h.eng.PinCatchupSnapshotUpTo(snapLSN)
		if err != nil {
			h.t.Fatalf("seed=%d PinCatchupSnapshotUpTo: %v", h.seed, err)
		}
		h.activePins = append(h.activePins, coldFuzzPinnedSnap{snap: snap})
		cut, _ := decodeRunSnapshotCut(snap.Cut)
		h.logf("PinCatchupSnapshot blocks=%d digest=%#x", len(snap.ColdBlocks), cut.SegmentsDigest)
	} else {
		mp, err := h.eng.PinAllDurableColdForMove()
		if err != nil {
			h.t.Fatalf("seed=%d PinAllDurableColdForMove: %v", h.seed, err)
		}
		h.activePins = append(h.activePins, coldFuzzPinnedSnap{movePin: mp})
		h.logf("PinAllDurableColdForMove segs=%d", len(mp.Manifest()))
	}
}

func (h *coldFuzzHarness) opMaintAndDefrag() {
	if err := h.eng.FlushTombstones(); err != nil {
		h.t.Fatalf("seed=%d FlushTombstones: %v", h.seed, err)
	}
	if h.rng.IntN(2) == 0 {
		if err := h.eng.SealActiveColdBlock(); err != nil {
			h.t.Fatalf("seed=%d SealActiveColdBlock: %v", h.seed, err)
		}
	}
	for i := 0; i < 3; i++ {
		_, err := h.eng.DefragStep()
		if errors.Is(err, cold.ErrNoEligibleBlock) {
			break
		}
		if err != nil {
			h.t.Fatalf("seed=%d DefragStep: %v", h.seed, err)
		}
	}
	if _, err := h.eng.cold.RecycleFreedBlocks(); err != nil {
		h.t.Fatalf("seed=%d RecycleFreedBlocks: %v", h.seed, err)
	}
	h.logf("MaintAndDefrag")
}

// opLiveENOSPCAllStreams exercises live non-crash ENOSPC across all 4 coldlog
// streams (Data, Delta, Oversized, Tombstone) via coldFS.SetCapacityLimit,
// asserting the store NEVER halts and live retries succeed after freeing space.
func (h *coldFuzzHarness) opLiveENOSPCAllStreams() {
	ctx := context.Background()
	h.enospcTested = true

	// Create 3 hot runs (Normal, Delta, Oversized) and 1 cold run ready to delete.
	makeHot := func(stepSize int, tag byte) *coldFuzzOracleRun {
		h.clock.Advance(5 * time.Millisecond)
		id := makeTieredID(h.rng, h.clock, h.acct, h.env, h.app, h.fn)
		idem := fmt.Sprintf("enospc-%d-%d", h.seed, len(h.runIDs))
		evt := []byte(`{"name":"enospc/evt"}`)
		sid := fmt.Sprintf("es-%d", h.stepSeq)
		h.stepSeq++
		sdata := h.makePayload(stepSize, tag)
		req := tieredCreateReq(id, 1, idem, evt)
		req.Items = []record.KeyedBlob{{ID: sid, Data: sdata}}
		if _, err := h.eng.CreateRecord(ctx, req); err != nil {
			h.t.Fatalf("seed=%d ENOSPC CreateRecord: %v", h.seed, err)
		}
		or := &coldFuzzOracleRun{
			id:        id,
			ver:       1,
			idem:      idem,
			metaBody:  append([]byte(nil), req.Meta.Body...),
			events:    [][]byte{evt},
			steps:     map[string][]byte{sid: sdata},
			stepOrder: []string{sid},
			isLarge:   stepSize > 256<<10,
			oversized: stepSize > 2<<20,
		}
		h.runs[id.RunID] = or
		h.runIDs = append(h.runIDs, id.RunID)
		return or
	}

	rNorm := makeHot(4<<10, 'N')
	rDelta := makeHot(300<<10, 'D')
	rOver := makeHot(5<<20, 'O')
	rTombTarget := makeHot(4<<10, 'T')
	if err := h.eng.FlushWAL(); err != nil {
		h.t.Fatalf("seed=%d FlushWAL(enospc setup): %v", h.seed, err)
	}
	if err := h.eng.FlushRun(rTombTarget.id.RunID); err != nil {
		h.t.Fatalf("seed=%d FlushRun(tomb target): %v", h.seed, err)
	}
	rTombTarget.everCold = true
	if err := engDelete(ctx, h.eng, rTombTarget.id.RunID); err != nil {
		h.t.Fatalf("seed=%d DeleteRecord(tomb target): %v", h.seed, err)
	}
	if err := h.eng.FlushWAL(); err != nil {
		h.t.Fatalf("seed=%d FlushWAL(tomb target delete): %v", h.seed, err)
	}
	rTombTarget.deleted = true

	// Cap coldFS at current durable usage -> every growing Pwrite returns ENOSPC
	// while rollback Truncate succeeds!
	capBytes := h.coldFS.Stats().TotalDurableBytes
	if capBytes < cold.PageSize {
		capBytes = cold.PageSize
	}
	h.coldFS.SetCapacityLimit(capBytes)

	checkNoSpace := func(stream string, err error) {
		h.t.Helper()
		if !errors.Is(err, coldlog.ErrNoSpace) && !errors.Is(err, syscall.ENOSPC) && !errors.Is(err, sim.ErrNoSpace) {
			h.t.Fatalf("seed=%d ENOSPC(%s) err = %v, want ENOSPC", h.seed, stream, err)
		}
		if h.eng.cold.Halted() {
			h.t.Fatalf("seed=%d ENOSPC(%s) halted cold store: %v", h.seed, stream, h.eng.cold.HaltErr())
		}
	}

	checkNoSpace("Data", h.eng.FlushRun(rNorm.id.RunID))
	checkNoSpace("Delta", h.eng.FlushRun(rDelta.id.RunID))
	checkNoSpace("Oversized", h.eng.FlushRun(rOver.id.RunID))
	checkNoSpace("Tombstone", h.eng.FlushTombstones())

	// Release capacity limit -> ALL 4 live retries must succeed without reopening!
	h.coldFS.SetCapacityLimit(0)

	if err := h.eng.FlushRun(rNorm.id.RunID); err != nil {
		h.t.Fatalf("seed=%d live retry Data failed: %v", h.seed, err)
	}
	rNorm.everCold = true
	if err := h.eng.FlushRun(rDelta.id.RunID); err != nil {
		h.t.Fatalf("seed=%d live retry Delta failed: %v", h.seed, err)
	}
	rDelta.everCold = true
	if err := h.eng.FlushRun(rOver.id.RunID); err != nil {
		h.t.Fatalf("seed=%d live retry Oversized failed: %v", h.seed, err)
	}
	rOver.everCold = true
	if err := h.eng.FlushTombstones(); err != nil {
		h.t.Fatalf("seed=%d live retry Tombstone failed: %v", h.seed, err)
	}
	h.logf("LiveENOSPCAllStreams passed & retried live")
}

func (h *coldFuzzHarness) opCrashAndReopen(doubleCrash bool) {
	mode := sim.PowerLossDropAll
	if h.rng.IntN(2) == 1 {
		mode = sim.PowerLossReorderSubset
	}
	h.releaseAllPins()
	hardCrash(h.t, h.eng, h.pclk, h.walFS, h.coldFS, mode)
	h.crashes++
	h.clock.Advance(time.Second)
	h.openEngine()
	h.maxColdFlushedLSN = h.eng.coldMaxFlushedLSN.Load()
	h.assertInvariants(fmt.Sprintf("post-crash-%d-mode-%d", h.crashes, mode))
	h.logf("CrashAndReopen #%d mode=%d", h.crashes, mode)

	if doubleCrash {
		// Perform a quick live op (delete or wakeup or defrag) and IMMEDIATELY
		// crash again before any seal/flush!
		if h.rng.IntN(2) == 0 {
			h.opWakeupStep()
		} else {
			h.opDeleteRun()
		}
		mode2 := sim.PowerLossReorderSubset
		if mode == sim.PowerLossReorderSubset {
			mode2 = sim.PowerLossDropAll
		}
		hardCrash(h.t, h.eng, h.pclk, h.walFS, h.coldFS, mode2)
		h.crashes++
		h.clock.Advance(time.Second)
		h.openEngine()
		h.maxColdFlushedLSN = h.eng.coldMaxFlushedLSN.Load()
		h.assertInvariants(fmt.Sprintf("post-double-crash-%d-mode-%d", h.crashes, mode2))
		h.logf("DoubleCrash #%d mode=%d", h.crashes, mode2)
	}
}

func (h *coldFuzzHarness) drainAndAssertZeroLeaks() {
	h.t.Helper()
	ctx := context.Background()

	// Release all overlapping snapshot/move pins first.
	h.releaseAllPins()

	// Delete every remaining live run.
	for _, id := range h.liveRunIDs() {
		if err := engDelete(ctx, h.eng, id); err != nil {
			h.t.Fatalf("seed=%d drain DeleteRecord(%s): %v", h.seed, id, err)
		}
		h.runs[id].deleted = true
	}
	if err := h.eng.FlushWAL(); err != nil {
		h.t.Fatalf("seed=%d drain FlushWAL: %v", h.seed, err)
	}
	if err := h.eng.FlushTombstones(); err != nil {
		h.t.Fatalf("seed=%d drain FlushTombstones: %v", h.seed, err)
	}
	if err := h.eng.SealActiveColdBlock(); err != nil {
		h.t.Fatalf("seed=%d drain SealActiveColdBlock: %v", h.seed, err)
	}

	// Drain all sealed segments (Data, Delta, Oversized, Tombstone) via DefragStep + RecycleFreedBlocks.
	for pass := 0; pass < 3; pass++ {
		if err := h.eng.FlushTombstones(); err != nil {
			h.t.Fatalf("seed=%d drain pass %d FlushTombstones: %v", h.seed, pass, err)
		}
		if err := h.eng.SealActiveColdBlock(); err != nil {
			h.t.Fatalf("seed=%d drain pass %d SealActiveColdBlock: %v", h.seed, pass, err)
		}
		drainColdDefrag(h.t, h.eng)
		if _, err := h.eng.cold.RecycleFreedBlocks(); err != nil {
			h.t.Fatalf("seed=%d drain pass %d RecycleFreedBlocks: %v", h.seed, pass, err)
		}
	}
	if _, err := h.eng.ReclaimWAL(0); err != nil {
		h.t.Fatalf("seed=%d drain ReclaimWAL: %v", h.seed, err)
	}

	// End-of-seed drain & resource-return gate!
	if got := h.eng.ResourceStats().LiveRuns; got != 0 {
		h.t.Fatalf("seed=%d drain LiveRuns=%d, want 0", h.seed, got)
	}
	largeRuns, runSegLen, tombSegLen, pendingPrunes, segMetas := h.eng.cold.InternalCounts()
	if largeRuns != 0 || runSegLen != 0 || tombSegLen != 0 || pendingPrunes != 0 || segMetas != 0 {
		h.t.Fatalf("seed=%d drain leaked internal maps/indexes: largeRuns=%d runSeg=%d tombSeg=%d pendingPrunes=%d segMetas=%d",
			h.seed, largeRuns, runSegLen, tombSegLen, pendingPrunes, segMetas)
	}
	if got := h.readPool.InUseBytes(); got != 0 {
		h.t.Fatalf("seed=%d drain ReadBufferPool.InUseBytes=%d, want 0", h.seed, got)
	}
	if names, err := h.coldFS.List(); err != nil {
		h.t.Fatalf("seed=%d drain coldFS.List: %v", h.seed, err)
	} else {
		var leftovers []string
		for _, n := range names {
			if cold.IsBlockFileName(n) {
				leftovers = append(leftovers, n)
			}
		}
		if len(leftovers) > 0 {
			sort.Strings(leftovers)
			h.t.Fatalf("seed=%d drain leaked %d cold segment files on disk: %v", h.seed, len(leftovers), leftovers)
		}
	}

	// Close engine and assert SharedFDCache returns to 0 open FDs.
	if err := h.eng.Close(); err != nil {
		h.t.Fatalf("seed=%d drain eng.Close: %v", h.seed, err)
	}
	h.eng = nil
	if stats := h.fdCache.Stats(); stats.OpenCount != 0 || stats.DrainingCount != 0 {
		h.t.Fatalf("seed=%d drain SharedFDCache leaked FDs after Close: %+v", h.seed, stats)
	}
}

func envIntOr(name string, def int) int {
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return def
	}
	return n
}

// TestRunColdLogCrashFuzzer runs a fast deterministic 16-seed battery (default
// < 3s under -race -tags="lockrank invariants") exercising NormalRun, Delta,
// Oversized 5–6 MiB runs (against a 4 MiB ReadBufferPool tenant cap), cold
// wakeups, overlapping CatchupSnapshot + MovePin pins across Defrag/Recycle,
// live non-crash ENOSPC across all 4 streams, PowerLossDropAll +
// PowerLossReorderSubset + double crashes, per-step raw-storage invariants, and
// a strict end-of-seed drain & resource-return gate.
//
// Tune with RUN_COLDLOG_FUZZ_SEEDS, RUN_COLDLOG_FUZZ_STEPS, RUN_COLDLOG_FUZZ_TRACE=1.
func TestRunColdLogCrashFuzzer(t *testing.T) {
	numSeeds := envIntOr("RUN_COLDLOG_FUZZ_SEEDS", 16)
	numSteps := envIntOr("RUN_COLDLOG_FUZZ_STEPS", 24)
	trace := os.Getenv("RUN_COLDLOG_FUZZ_TRACE") == "1"

	for s := 0; s < numSeeds; s++ {
		seed := int64(61000 + s)
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			rng := sim.NewRand(uint64(seed))
			walFS, coldFS := newTieredSimFS(rng)
			clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))

			fdCache := coldlog.NewSharedFDCache(8) // Tight cap to force LRU evictions!
			readPool, err := coldlog.NewReadBufferPool(coldlog.ReadBufferPoolConfig{
				MaxNodeBytes:   8 << 20,
				MaxTenantBytes: 4 << 20, // Smaller than 5–6 MiB oversized steps!
			})
			if err != nil {
				t.Fatalf("NewReadBufferPool: %v", err)
			}
			defer readPool.Close()
			ioPool := sys.NewIOPool(2, true)
			defer ioPool.Close()

			h := &coldFuzzHarness{
				t:        t,
				seed:     seed,
				trace:    trace,
				rng:      rng,
				clock:    clk,
				walFS:    walFS,
				coldFS:   coldFS,
				fdCache:  fdCache,
				readPool: readPool,
				ioPool:   ioPool,
				acct:     rng.NewUUID(),
				env:      rng.NewUUID(),
				app:      rng.NewUUID(),
				fn:       rng.NewUUID(),
				runs:     make(map[ulid.ULID]*coldFuzzOracleRun),
			}
			h.openEngine()
			defer func() {
				h.releaseAllPins()
				if h.eng != nil {
					_ = h.eng.Close()
				}
			}()

			// Seed initial Normal, Delta, and Oversized runs.
			h.opCreateRun(0)
			h.opCreateRun(1)
			if s%2 == 0 {
				h.opCreateRun(2) // 5–6 MiB Oversized run
			}
			h.assertInvariants("init")

			for step := 0; step < numSteps; step++ {
				if step == numSteps/2 && !h.enospcTested && s%4 == 0 {
					h.opLiveENOSPCAllStreams()
					h.assertInvariants(fmt.Sprintf("step-%d-enospc", step))
					continue
				}

				roll := h.rng.IntN(100)
				switch {
				case roll < 22: // Create Normal
					h.opCreateRun(0)
				case roll < 32: // Create Delta (300-400 KiB)
					h.opCreateRun(1)
				case roll < 36: // Create Oversized (5-6 MiB)
					h.opCreateRun(2)
				case roll < 56: // Wakeup cold run with delta step
					h.opWakeupStep()
				case roll < 70: // Delete run
					h.opDeleteRun()
				case roll < 80: // Pin / unpin CatchupSnapshot or MovePin
					h.opPinOrUnpin()
				case roll < 90: // Seal + Defrag + Recycle
					h.opMaintAndDefrag()
				case roll < 96: // Single power-loss crash
					h.opCrashAndReopen(false)
				default: // Double power-loss crash
					h.opCrashAndReopen(true)
				}
				h.assertInvariants(fmt.Sprintf("step-%d", step))
			}

			// Guarantee every 4th seed exercises ENOSPC + at least one crash per seed.
			if h.crashes == 0 {
				h.opCrashAndReopen(s%3 == 0)
			}
			h.drainAndAssertZeroLeaks()
		})
	}
}

// TestRunColdLogConcurrentDefragReadSnapshotRace stresses concurrent writers
// (Normal, Delta, 5 MiB Oversized, wakeups, deletes), readers (LoadMetadata +
// LoadItemsByID under a tight 4 MiB ReadBufferPool cap), DefragStep/Recycle,
// and overlapping PinCatchupSnapshotUpTo/PinAllDurableColdForMove pins under
// -race -tags="lockrank invariants".
func TestRunColdLogConcurrentDefragReadSnapshotRace(t *testing.T) {
	rng := sim.NewRand(61999)
	walFS, coldFS := newTieredSimFS(rng)
	clk := sim.NewSimClock(time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC))

	fdCache := coldlog.NewSharedFDCache(8)
	readPool, err := coldlog.NewReadBufferPool(coldlog.ReadBufferPoolConfig{
		MaxNodeBytes:   8 << 20,
		MaxTenantBytes: 4 << 20,
	})
	if err != nil {
		t.Fatalf("NewReadBufferPool: %v", err)
	}
	defer readPool.Close()
	ioPool := sys.NewIOPool(4, true)
	defer ioPool.Close()

	eng, err := New(
		WithClock(clk),
		WithShardID(19),
		WithArenaBytes(32<<20),
		WithMaxOverflowBytes(32<<20),
		WithPoisonOnFree(true),
		WithWALStore(walFS, wal.WithSegmentBytes(256<<10)),
		WithColdStore(coldFS,
			cold.WithSyncIO(true),
			cold.WithSegmentTargetBytes(2<<20),
		),
		WithColdSharedFDCache(fdCache),
		WithColdReadBufferPool(readPool),
		WithColdIOPool(ioPool),
		WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()

	type trackedRun struct {
		id     ulid.ULID
		stepID string
		size   int
	}
	var mu sync.Mutex
	var live []trackedRun
	var stop atomic.Bool
	var firstErr atomic.Pointer[error]
	recordErr := func(err error) {
		if err != nil {
			e := err
			firstErr.CompareAndSwap(nil, &e)
		}
	}

	var wg sync.WaitGroup

	// 2 Writer goroutines: create normal + delta + oversized runs, flush, wakeup, delete.
	for w := 0; w < 2; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			ctx := context.Background()
			wrng := sim.NewRand(uint64(70000 + worker))
			for i := 0; i < 25 && firstErr.Load() == nil; i++ {
				id := makeTieredID(wrng, clk, acct, env, app, fn)
				stepID := fmt.Sprintf("w%d-s%d", worker, i)
				stepSize := 4 << 10
				if i%7 == 0 {
					stepSize = 300 << 10
				} else if i%12 == 0 {
					stepSize = 5 << 20
				}
				req := tieredCreateReq(id, 1, fmt.Sprintf("race-%d-%d", worker, i), []byte(`{"r":1}`))
				req.Items = []record.KeyedBlob{{ID: stepID, Data: makeJSONString(stepSize, byte('A'+worker))}}
				if _, err := eng.CreateRecord(ctx, req); err != nil {
					recordErr(fmt.Errorf("writer %d CreateRecord: %w", worker, err))
					return
				}
				if err := eng.FlushRun(id.RunID); err != nil {
					recordErr(fmt.Errorf("writer %d FlushRun: %w", worker, err))
					return
				}

				mu.Lock()
				live = append(live, trackedRun{id: id.RunID, stepID: stepID, size: stepSize})
				var toWake, toDel trackedRun
				if len(live) > 3 && i%3 == 0 {
					toWake = live[wrng.IntN(len(live))]
				}
				if len(live) > 8 {
					idx := wrng.IntN(len(live) / 2)
					toDel = live[idx]
					live = append(live[:idx], live[idx+1:]...)
				}
				mu.Unlock()

				if toWake.id != (ulid.ULID{}) {
					_, wErr := engAppendItem(ctx, eng, toWake.id, fmt.Sprintf("wk-%d-%d", worker, i), makeJSONString(8<<10, 'w'), 0)
					if wErr != nil && !errors.Is(wErr, record.ErrNotFound) {
						recordErr(fmt.Errorf("writer %d wakeup: %w", worker, wErr))
						return
					}
					_ = eng.FlushRun(toWake.id)
				}
				if toDel.id != (ulid.ULID{}) {
					if dErr := engDelete(ctx, eng, toDel.id); dErr != nil && !errors.Is(dErr, record.ErrNotFound) {
						recordErr(fmt.Errorf("writer %d delete: %w", worker, dErr))
						return
					}
				}
			}
		}(w)
	}

	// 2 Reader goroutines: concurrent LoadMetadata + LoadItemsByID (including 5 MiB chunked reads!).
	for r := 0; r < 2; r++ {
		wg.Add(1)
		go func(reader int) {
			defer wg.Done()
			ctx := context.Background()
			rrng := sim.NewRand(uint64(80000 + reader))
			for !stop.Load() && firstErr.Load() == nil {
				mu.Lock()
				var pick trackedRun
				if len(live) > 0 {
					pick = live[rrng.IntN(len(live))]
				}
				mu.Unlock()
				if pick.id == (ulid.ULID{}) {
					time.Sleep(time.Millisecond)
					continue
				}
				if _, _, err := engLoadMeta(ctx, eng, pick.id); err != nil && !errors.Is(err, record.ErrNotFound) {
					recordErr(fmt.Errorf("reader %d LoadMeta: %w", reader, err))
					return
				}
				got, err := eng.LoadItemsByID(ctx, pick.id, []string{pick.stepID})
				if err != nil && !errors.Is(err, record.ErrNotFound) {
					recordErr(fmt.Errorf("reader %d LoadItemsByID: %w", reader, err))
					return
				}
				if err == nil && len(got[pick.stepID]) != pick.size {
					recordErr(fmt.Errorf("reader %d step len=%d want=%d", reader, len(got[pick.stepID]), pick.size))
					return
				}
			}
		}(r)
	}

	// 1 Defrag + Tombstone maintenance goroutine.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for !stop.Load() && firstErr.Load() == nil {
			if err := eng.FlushTombstones(); err != nil {
				recordErr(fmt.Errorf("maint FlushTombstones: %w", err))
				return
			}
			_ = eng.SealActiveColdBlock()
			_, err := eng.DefragStep()
			if err != nil && !errors.Is(err, cold.ErrNoEligibleBlock) {
				recordErr(fmt.Errorf("maint DefragStep: %w", err))
				return
			}
			if _, err := eng.cold.RecycleFreedBlocks(); err != nil {
				recordErr(fmt.Errorf("maint RecycleFreedBlocks: %w", err))
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()

	// 1 Snapshot + MovePin goroutine reading pinned chunks concurrently.
	wg.Add(1)
	go func() {
		defer wg.Done()
		buf := make([]byte, 64<<10)
		for !stop.Load() && firstErr.Load() == nil {
			snap, err := eng.PinCatchupSnapshotUpTo(eng.AppliedLSN())
			if err != nil {
				recordErr(fmt.Errorf("pin PinCatchupSnapshotUpTo: %w", err))
				return
			}
			mp, err := eng.PinAllDurableColdForMove()
			if err != nil {
				snap.Unpin()
				recordErr(fmt.Errorf("pin PinAllDurableColdForMove: %w", err))
				return
			}
			for _, b := range snap.ColdBlocks {
				if b.Size > 0 {
					want := min(int64(len(buf)), b.Size)
					if _, rErr := eng.readColdBlockChunk(b.Filename, 0, buf[:want]); rErr != nil && !errors.Is(rErr, io.EOF) {
						mp.Release()
						snap.Unpin()
						recordErr(fmt.Errorf("pin readColdBlockChunk(%s): %w", b.Filename, rErr))
						return
					}
				}
			}
			mp.Release()
			snap.Unpin()
			time.Sleep(2 * time.Millisecond)
		}
	}()

	// Let writers finish, then stop background reader/maint/pin goroutines.
	time.Sleep(100 * time.Millisecond)
	stop.Store(true)
	wg.Wait()

	if errPtr := firstErr.Load(); errPtr != nil {
		t.Fatalf("concurrent race stress failed: %v", *errPtr)
	}
	if eng.cold.Halted() {
		t.Fatalf("cold store halted: %v", eng.cold.HaltErr())
	}
	if inUse := readPool.InUseBytes(); inUse != 0 {
		t.Fatalf("ReadBufferPool leaked %d bytes after concurrent stress", inUse)
	}
	if err := eng.Close(); err != nil {
		t.Fatalf("eng.Close: %v", err)
	}
	if stats := fdCache.Stats(); stats.OpenCount != 0 || stats.DrainingCount != 0 {
		t.Fatalf("SharedFDCache leaked FDs after Close: %+v", stats)
	}
}
