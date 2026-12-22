package coldstore

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// =============================================================================
// Wave 3B: 4-Tier Coldstore Pipeline Per-Step Raw-Storage Crash/Fault Fuzzer
//          + Concurrent -race Pipeline Stress Test
// =============================================================================

// pipelineHookBackend wraps an IndexBackend so the deterministic crash fuzzer
// can inject mid-SST-build callbacks (hitting PostBuildExcludeKeys,
// PostBuildExcludeRanges, buildPostDeletes, buildPostExcludes, indexedAcks, and
// live ctx.Canceled rollback of flushingExact -> pendingExact).
type pipelineHookBackend struct {
	IndexBackend
	beforeIngest  func()
	startedIngest func()
}

func (b *pipelineHookBackend) IngestSortedSST(
	ctx context.Context,
	it pebblepool.EntryIterator,
	opts pebblepool.IngestOptions,
) (pebblepool.IngestStats, error) {
	if fn := b.beforeIngest; fn != nil {
		b.beforeIngest = nil
		fn()
	}
	if fn := b.startedIngest; fn != nil {
		b.startedIngest = nil
		origExclude := opts.PostBuildExcludeKeys
		opts.PostBuildExcludeKeys = func() [][]byte {
			keys := origExclude()
			fn()
			return keys
		}
	}
	return b.IndexBackend.IngestSortedSST(ctx, it, opts)
}

type fuzzOracleItem struct {
	queueID    uint64
	atMS       int64
	itemKey    queue.ItemKey
	enqueueSeq uint64
	groupID    [16]byte
	flags      uint16
	attempt    uint16
	payload    []byte
}

type fuzzWALOpKind uint8

const (
	walOpPut fuzzWALOpKind = iota + 1
	walOpDelete
	walOpDeleteUpToSeq
	walOpCancelGroup
	walOpBulkCancel
	walOpBulkCancelWindow
)

type fuzzWALOp struct {
	kind          fuzzWALOpKind
	walSeq        uint64
	queueID       uint64
	atMS          int64
	itemKey       queue.ItemKey
	enqueueSeq    uint64
	mutSeq        uint64
	groupID       [16]byte
	flags         uint16
	attempt       uint16
	payload       []byte
	maxCancelSeq  uint64
	maxEnqueueSeq uint64
	winStartMS    int64
	winEndMS      int64
	viaSpill      bool
}

type collisionTarget struct {
	queueID uint64
	atMS    int64
	itemKey queue.ItemKey
}

type pipelineFuzzOracle struct {
	live                map[exactKey]fuzzOracleItem
	groupCancels        map[[16]byte]uint64
	bulkCancels         map[uint64]uint64
	windowedBulkCancels map[uint64][]WindowedBulkCancel
}

func newPipelineFuzzOracle() *pipelineFuzzOracle {
	return &pipelineFuzzOracle{
		live:                make(map[exactKey]fuzzOracleItem),
		groupCancels:        make(map[[16]byte]uint64),
		bulkCancels:         make(map[uint64]uint64),
		windowedBulkCancels: make(map[uint64][]WindowedBulkCancel),
	}
}

func (o *pipelineFuzzOracle) isCanceled(queueID uint64, groupID [16]byte, enqueueSeq uint64, flags uint16) bool {
	if bSeq, ok := o.bulkCancels[queueID]; ok && enqueueSeq <= bSeq {
		return true
	}
	if flags&queue.ItemFlagFinalize != 0 {
		return false
	}
	if groupID != ([16]byte{}) {
		if gSeq, ok := o.groupCancels[groupID]; ok && enqueueSeq <= gSeq {
			return true
		}
		for _, w := range o.windowedBulkCancels[queueID] {
			if w.Matches(groupID, enqueueSeq, flags) {
				return true
			}
		}
	}
	return false
}

func (o *pipelineFuzzOracle) applyPut(it fuzzOracleItem) {
	if o.isCanceled(it.queueID, it.groupID, it.enqueueSeq, it.flags) {
		return
	}
	ek := exactKey{queueID: it.queueID, itemKey: it.itemKey, enqueueSeq: it.enqueueSeq}
	cp := it
	cp.payload = slices.Clone(it.payload)
	o.live[ek] = cp
}

func (o *pipelineFuzzOracle) applyDelete(queueID uint64, itemKey queue.ItemKey, enqueueSeq uint64) {
	delete(o.live, exactKey{queueID: queueID, itemKey: itemKey, enqueueSeq: enqueueSeq})
}

func (o *pipelineFuzzOracle) applyDeleteUpToSeq(queueID uint64, itemKey queue.ItemKey, maxEnqueueSeq uint64) {
	for ek := range o.live {
		if ek.queueID == queueID && ek.itemKey == itemKey && ek.enqueueSeq <= maxEnqueueSeq {
			delete(o.live, ek)
		}
	}
}

func (o *pipelineFuzzOracle) applyCancelGroup(groupID [16]byte, maxCancelSeq uint64) {
	if groupID == ([16]byte{}) || maxCancelSeq == 0 {
		return
	}
	if maxCancelSeq > o.groupCancels[groupID] {
		o.groupCancels[groupID] = maxCancelSeq
	}
	for ek, it := range o.live {
		if it.flags&queue.ItemFlagFinalize == 0 && it.groupID == groupID && it.enqueueSeq <= maxCancelSeq {
			delete(o.live, ek)
		}
	}
}

func (o *pipelineFuzzOracle) applyBulkCancel(queueID, maxCancelSeq uint64) {
	if queueID == 0 || maxCancelSeq == 0 {
		return
	}
	if maxCancelSeq > o.bulkCancels[queueID] {
		o.bulkCancels[queueID] = maxCancelSeq
	}
	for ek, it := range o.live {
		if it.queueID == queueID && it.enqueueSeq <= maxCancelSeq {
			delete(o.live, ek)
		}
	}
}

func (o *pipelineFuzzOracle) applyBulkCancelWindow(queueID uint64, startMS, endMS int64, maxCancelSeq uint64) {
	if queueID == 0 || maxCancelSeq == 0 {
		return
	}
	if startMS <= 0 && endMS == math.MaxInt64 {
		o.applyBulkCancel(queueID, maxCancelSeq)
		return
	}
	rule := WindowedBulkCancel{
		QueueID:   queueID,
		StartMS:   startMS,
		EndMS:     endMS,
		CancelSeq: maxCancelSeq,
	}
	o.windowedBulkCancels[queueID] = append(o.windowedBulkCancels[queueID], rule)
	for ek, it := range o.live {
		if it.queueID == queueID && rule.Matches(it.groupID, it.enqueueSeq, it.flags) {
			delete(o.live, ek)
		}
	}
}

func (o *pipelineFuzzOracle) liveForQueueSorted(queueID uint64, maxAtMS int64) []fuzzOracleItem {
	byOrder := make(map[orderKey]fuzzOracleItem)
	for _, it := range o.live {
		if it.queueID != queueID || it.atMS > maxAtMS {
			continue
		}
		ok := orderKey{queueID: it.queueID, atMS: it.atMS, itemKey: it.itemKey}
		if prev, exists := byOrder[ok]; !exists || it.enqueueSeq >= prev.enqueueSeq {
			byOrder[ok] = it
		}
	}
	out := make([]fuzzOracleItem, 0, len(byOrder))
	for _, it := range byOrder {
		out = append(out, it)
	}
	slices.SortFunc(out, func(a, b fuzzOracleItem) int {
		if c := cmp.Compare(a.atMS, b.atMS); c != 0 {
			return c
		}
		return bytes.Compare(a.itemKey[:], b.itemKey[:])
	})
	return out
}

func (o *pipelineFuzzOracle) latestByItemKey(queueID uint64, itemKey queue.ItemKey) (fuzzOracleItem, bool) {
	var best fuzzOracleItem
	var found bool
	for _, it := range o.live {
		if it.queueID == queueID && it.itemKey == itemKey {
			if !found || it.enqueueSeq > best.enqueueSeq {
				best = it
				found = true
			}
		}
	}
	return best, found
}

func (o *pipelineFuzzOracle) allLiveSorted() []fuzzOracleItem {
	out := make([]fuzzOracleItem, 0, len(o.live))
	for _, it := range o.live {
		out = append(out, it)
	}
	slices.SortFunc(out, func(a, b fuzzOracleItem) int {
		if c := cmp.Compare(a.queueID, b.queueID); c != 0 {
			return c
		}
		if c := cmp.Compare(a.atMS, b.atMS); c != 0 {
			return c
		}
		if c := bytes.Compare(a.itemKey[:], b.itemKey[:]); c != 0 {
			return c
		}
		return cmp.Compare(a.enqueueSeq, b.enqueueSeq)
	})
	return out
}

func makeTaggedPayload(seed, queueID, seq, variant uint64, size int) []byte {
	if size < 32 {
		size = 32
	}
	b := make([]byte, size)
	binary.BigEndian.PutUint64(b[0:8], seed)
	binary.BigEndian.PutUint64(b[8:16], queueID)
	binary.BigEndian.PutUint64(b[16:24], seq)
	binary.BigEndian.PutUint64(b[24:32], variant)
	state := seed ^ (queueID * 0x9e3779b97f4a7c15) ^ (seq * 0xbf58476d1ce4e5b9) ^ (variant * 0x94d049bb133111eb)
	for i := 32; i < size; i++ {
		state = state*6364136223846793005 + 1442695040888963407
		b[i] = byte(state >> 56)
	}
	return b
}

type pipelineFuzzHarness struct {
	t          *testing.T
	seed       uint64
	rng        *rand.Rand
	trace      bool
	singleCut  bool
	crashMode  sim.PowerLossMode
	autoFlush  bool
	baseNowMS  int64
	epoch      uint64
	step       int
	nextSeq    uint64
	payloadVar uint64
	queueIDs   []uint64
	groupIDs   [][16]byte
	itemKeys   []queue.ItemKey

	fs       *sim.SimFS
	clk      *sim.SimClock
	ioPool   *sys.IOPool
	readPool *coldlog.ReadBufferPool
	clog     *coldlog.Store
	memPool  *pebblepool.MemPool
	memPart  *pebblepool.MemPartitionHandle
	hook     *pipelineHookBackend
	store    *Store

	oracle     *pipelineFuzzOracle
	walLog     []fuzzWALOp
	collisions []collisionTarget

	// Simulated durable checkpoint.bin state (for SingleCut: true).
	ckptSeq                 uint64
	ckptCut                 CheckpointCut
	hasCkpt                 bool
	pendingCutPendingCommit bool
	saturatedBurstDone      bool
	saturatedBurstSeq       uint64
}

func newPipelineFuzzHarness(t *testing.T, seed uint64, singleCut bool, crashMode sim.PowerLossMode, trace bool) *pipelineFuzzHarness {
	t.Helper()
	rng := rand.New(rand.NewPCG(seed+1, seed*0x9e3779b97f4a7c15+7))
	fs := sim.NewSimFS(sim.NewRand(seed*7919 + 17))
	fs.SetRequireAlignedIO(coldlog.PageSize)
	clk := sim.NewSimClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	ioPool := sys.NewIOPool(0, true)
	rp, err := coldlog.NewReadBufferPool(coldlog.ReadBufferPoolConfig{
		MaxNodeBytes: 2 << 20,
	})
	if err != nil {
		t.Fatalf("seed=%d NewReadBufferPool: %v", seed, err)
	}
	mp, err := pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, clk)
	if err != nil {
		rp.Close()
		ioPool.Close()
		t.Fatalf("seed=%d NewMemPool: %v", seed, err)
	}
	part, err := mp.CreatePartition(context.Background(), 1, partition.PartitionID(1), 1)
	if err != nil {
		_ = mp.Close()
		rp.Close()
		ioPool.Close()
		t.Fatalf("seed=%d CreatePartition: %v", seed, err)
	}
	// Make partition creation durable in MemDB immediately so power-loss crash
	// before the first SST/Flush still recovers the partition handle cleanly.
	if err := mp.DBForGroup(1).Flush(); err != nil {
		_ = part.Close()
		_ = mp.Close()
		rp.Close()
		ioPool.Close()
		t.Fatalf("seed=%d initial MemDB.Flush: %v", seed, err)
	}

	keys := make([]queue.ItemKey, 14)
	for i := range keys {
		keys[i] = makeTestItemKey(uint64(i + 1))
	}

	h := &pipelineFuzzHarness{
		t:         t,
		seed:      seed,
		rng:       rng,
		trace:     trace,
		singleCut: singleCut,
		crashMode: crashMode,
		autoFlush: (seed/4)%2 == 1,
		baseNowMS: clk.NowMS(),
		epoch:     1,
		queueIDs:  []uint64{1, 2, 3, 4},
		groupIDs:  [][16]byte{{}, makeTestGroupID(0x101), makeTestGroupID(0x202), makeTestGroupID(0x303)},
		itemKeys:  keys,
		fs:        fs,
		clk:       clk,
		ioPool:    ioPool,
		readPool:  rp,
		memPool:   mp,
		memPart:   part,
		oracle:    newPipelineFuzzOracle(),
	}
	h.openStore(singleCut)
	return h
}

func (h *pipelineFuzzHarness) openStore(enableSingleCutFlag bool) {
	h.t.Helper()
	clog, err := coldlog.Open(coldlog.Config{
		FS:                 h.fs,
		Clock:              h.clk,
		IOPool:             h.ioPool,
		ReadPool:           h.readPool,
		PartitionID:        1,
		Epoch:              h.epoch,
		SegmentTargetBytes: 32 << 10,
		FlushThreshold:     8 << 10,
	})
	if err != nil {
		h.t.Fatalf("seed=%d step=%d coldlog.Open(epoch=%d): %v", h.seed, h.step, h.epoch, err)
	}
	h.clog = clog
	h.hook = &pipelineHookBackend{IndexBackend: NewMemBackend(h.memPart)}
	cfg := Config{
		ColdLog:                    h.clog,
		Mem:                        h.memPart,
		Index:                      h.hook,
		Clock:                      h.clk,
		SpillChunkBytes:            8 << 10,
		SpillPoolMaxBytes:          32 << 10,
		DirectColdLeadMS:           60_000,
		FutureBucketMS:             60_000,
		MaxOpenFutureBuckets:       4,
		MaxOpenHeavyStreams:        2,
		HeavyPointerThresholdBytes: 12 << 10,
		MaxSegmentsPerSST:          4,
		MaxPendingDeltaEntries:     16,
		DisableAutoSSTFlush:        !h.autoFlush,
		DeferAutoSSTFlush:          false,
		BloomBits:                  2048,
		SingleCut:                  enableSingleCutFlag,
	}
	st, err := Open(cfg)
	if err != nil {
		h.t.Fatalf("seed=%d step=%d coldstore.Open: %v", h.seed, h.step, err)
	}
	h.store = st
}

func (h *pipelineFuzzHarness) close() {
	if h.store != nil {
		_ = h.store.Close()
		h.store = nil
	}
	if h.clog != nil {
		_ = h.clog.Close()
		h.clog = nil
	}
	if h.memPart != nil {
		_ = h.memPart.Close()
		h.memPart = nil
	}
	if h.memPool != nil {
		_ = h.memPool.Close()
		h.memPool = nil
	}
	if h.readPool != nil {
		h.readPool.Close()
		h.readPool = nil
	}
	if h.ioPool != nil {
		h.ioPool.Close()
		h.ioPool = nil
	}
}

func (h *pipelineFuzzHarness) logf(format string, args ...any) {
	if h.trace {
		h.t.Logf("[seed=%d sc=%v mode=%d step=%d] "+format, append([]any{h.seed, h.singleCut, h.crashMode, h.step}, args...)...)
	}
}

func (h *pipelineFuzzHarness) allocSeq() uint64 {
	h.nextSeq++
	return h.nextSeq
}

func (h *pipelineFuzzHarness) recordCollision(qID uint64, atMS int64, itemKey queue.ItemKey) {
	ct := collisionTarget{queueID: qID, atMS: atMS, itemKey: itemKey}
	if len(h.collisions) >= 24 {
		h.collisions[h.rng.IntN(len(h.collisions))] = ct
		return
	}
	h.collisions = append(h.collisions, ct)
}

func (h *pipelineFuzzHarness) pickAtMS() int64 {
	nowMS := h.clk.NowMS()
	switch h.rng.IntN(4) {
	case 0, 1:
		// Tightly clustered immediate timestamps for frequent (AtMS, QueueID) bucket sharing.
		return h.baseNowMS + int64(h.rng.IntN(4))*1000
	case 2:
		// Near-term immediate relative to current clock.
		return nowMS + int64(h.rng.IntN(3))*1000
	default:
		// Future buckets (dedicated + overflow beyond MaxOpenFutureBuckets=4).
		buckets := []int64{120_000, 240_000, 360_000, 600_000, 960_000}
		return nowMS + buckets[h.rng.IntN(len(buckets))]
	}
}

func (h *pipelineFuzzHarness) pickPayloadSize() int {
	// Realistic 512 B - 4 KiB payloads.
	return 512 + h.rng.IntN(3585)
}

func (h *pipelineFuzzHarness) execPut(ctx context.Context, entry SpillEntry, viaSpill bool) {
	h.t.Helper()
	var err error
	if viaSpill {
		err = h.store.Spill(ctx, entry)
	} else {
		_, err = h.store.PutDirectCold(ctx, entry)
	}
	if err != nil {
		h.t.Fatalf("seed=%d step=%d put(viaSpill=%v q=%d seq=%d): %v", h.seed, h.step, viaSpill, entry.QueueID, entry.EnqueueSeq, err)
	}
	h.oracle.applyPut(fuzzOracleItem{
		queueID:    entry.QueueID,
		atMS:       entry.AtMS,
		itemKey:    entry.ItemKey,
		enqueueSeq: entry.EnqueueSeq,
		groupID:    entry.GroupID,
		flags:      entry.Flags,
		attempt:    entry.Attempt,
		payload:    entry.Payload,
	})
	h.walLog = append(h.walLog, fuzzWALOp{
		kind:       walOpPut,
		walSeq:     entry.WALSeq,
		queueID:    entry.QueueID,
		atMS:       entry.AtMS,
		itemKey:    entry.ItemKey,
		enqueueSeq: entry.EnqueueSeq,
		mutSeq:     entry.MutSeq,
		groupID:    entry.GroupID,
		flags:      entry.Flags,
		attempt:    entry.Attempt,
		payload:    slices.Clone(entry.Payload),
		viaSpill:   viaSpill,
	})
}

func (h *pipelineFuzzHarness) execDelete(ctx context.Context, queueID uint64, atMS int64, itemKey queue.ItemKey, enqueueSeq, walSeq uint64) {
	h.t.Helper()
	if err := h.store.DeleteItemWithWALSeq(ctx, queueID, atMS, itemKey, enqueueSeq, walSeq); err != nil {
		h.t.Fatalf("seed=%d step=%d DeleteItemWithWALSeq(q=%d seq=%d wal=%d): %v", h.seed, h.step, queueID, enqueueSeq, walSeq, err)
	}
	h.oracle.applyDelete(queueID, itemKey, enqueueSeq)
	h.recordCollision(queueID, atMS, itemKey)
	h.walLog = append(h.walLog, fuzzWALOp{
		kind:       walOpDelete,
		walSeq:     walSeq,
		queueID:    queueID,
		atMS:       atMS,
		itemKey:    itemKey,
		enqueueSeq: enqueueSeq,
	})
}

func (h *pipelineFuzzHarness) execDeleteUpToSeq(ctx context.Context, queueID uint64, itemKey queue.ItemKey, maxEnqueueSeq, walSeq uint64) {
	h.t.Helper()
	if err := h.store.DeleteExactItemsUpToSeq(ctx, queueID, itemKey, maxEnqueueSeq); err != nil {
		h.t.Fatalf("seed=%d step=%d DeleteExactItemsUpToSeq(q=%d maxSeq=%d): %v", h.seed, h.step, queueID, maxEnqueueSeq, err)
	}
	for _, it := range h.oracle.allLiveSorted() {
		if it.queueID == queueID && it.itemKey == itemKey && it.enqueueSeq <= maxEnqueueSeq {
			h.recordCollision(it.queueID, it.atMS, it.itemKey)
		}
	}
	h.oracle.applyDeleteUpToSeq(queueID, itemKey, maxEnqueueSeq)
	h.walLog = append(h.walLog, fuzzWALOp{
		kind:          walOpDeleteUpToSeq,
		walSeq:        walSeq,
		queueID:       queueID,
		itemKey:       itemKey,
		maxEnqueueSeq: maxEnqueueSeq,
	})
}

func (h *pipelineFuzzHarness) execCancelGroup(ctx context.Context, qID uint64, groupID [16]byte, maxCancelSeq, walSeq uint64) {
	h.t.Helper()
	if err := h.store.CancelGroup(ctx, qID, groupID, maxCancelSeq); err != nil {
		h.t.Fatalf("seed=%d step=%d CancelGroup(g=%x seq=%d): %v", h.seed, h.step, groupID[:4], maxCancelSeq, err)
	}
	for _, it := range h.oracle.allLiveSorted() {
		if it.flags&queue.ItemFlagFinalize == 0 && it.groupID == groupID && it.enqueueSeq <= maxCancelSeq {
			h.recordCollision(it.queueID, it.atMS, it.itemKey)
		}
	}
	h.oracle.applyCancelGroup(groupID, maxCancelSeq)
	h.walLog = append(h.walLog, fuzzWALOp{
		kind:         walOpCancelGroup,
		walSeq:       walSeq,
		queueID:      qID,
		groupID:      groupID,
		maxCancelSeq: maxCancelSeq,
	})
}

func (h *pipelineFuzzHarness) execBulkCancel(ctx context.Context, qID, maxCancelSeq, walSeq uint64) {
	h.t.Helper()
	if err := h.store.BulkCancel(ctx, qID, maxCancelSeq); err != nil {
		h.t.Fatalf("seed=%d step=%d BulkCancel(q=%d seq=%d): %v", h.seed, h.step, qID, maxCancelSeq, err)
	}
	for _, it := range h.oracle.allLiveSorted() {
		if it.queueID == qID && it.enqueueSeq <= maxCancelSeq {
			h.recordCollision(it.queueID, it.atMS, it.itemKey)
		}
	}
	h.oracle.applyBulkCancel(qID, maxCancelSeq)
	h.walLog = append(h.walLog, fuzzWALOp{
		kind:         walOpBulkCancel,
		walSeq:       walSeq,
		queueID:      qID,
		maxCancelSeq: maxCancelSeq,
	})
}

func (h *pipelineFuzzHarness) pickWindowRange() (int64, int64) {
	// h.groupIDs = {{}, 0x101 (ts=...257_000), 0x202 (ts=...514_000), 0x303 (ts=...771_000)}
	switch h.rng.IntN(4) {
	case 0:
		return 1_700_000_200_000, 1_700_000_300_000 // matches 0x101 only
	case 1:
		return 1_700_000_200_000, 1_700_000_600_000 // matches 0x101, 0x202
	case 2:
		return 1_700_000_500_000, 1_700_000_800_000 // matches 0x202, 0x303
	default:
		return 1_700_000_900_000, 1_700_001_000_000 // empty window (no group matches)
	}
}

func (h *pipelineFuzzHarness) execBulkCancelWindow(ctx context.Context, qID uint64, startMS, endMS int64, maxCancelSeq, walSeq uint64) {
	h.t.Helper()
	if err := h.store.BulkCancelWindow(ctx, qID, startMS, endMS, maxCancelSeq); err != nil {
		h.t.Fatalf("seed=%d step=%d BulkCancelWindow(q=%d [%d,%d] seq=%d): %v", h.seed, h.step, qID, startMS, endMS, maxCancelSeq, err)
	}
	rule := WindowedBulkCancel{QueueID: qID, StartMS: startMS, EndMS: endMS, CancelSeq: maxCancelSeq}
	for _, it := range h.oracle.allLiveSorted() {
		if it.queueID == qID && rule.Matches(it.groupID, it.enqueueSeq, it.flags) {
			h.recordCollision(it.queueID, it.atMS, it.itemKey)
		}
	}
	h.oracle.applyBulkCancelWindow(qID, startMS, endMS, maxCancelSeq)
	h.walLog = append(h.walLog, fuzzWALOp{
		kind:         walOpBulkCancelWindow,
		walSeq:       walSeq,
		queueID:      qID,
		winStartMS:   startMS,
		winEndMS:     endMS,
		maxCancelSeq: maxCancelSeq,
	})
}

// opSaturatedWindowedBulkCancel populates >256 items on qID=4 across Pebble +
// pendingExact + bufferedItems (mix of in-window regular, in-window Finalize,
// and out-of-window), then issues BulkCancelWindow so both saturated (>256
// spillover to 0x7C|0x05 + RunMaintenanceGC sweeping) and in-memory pruning
// are exercised inside every fuzz seed!
func (h *pipelineFuzzHarness) opSaturatedWindowedBulkCancel(ctx context.Context) {
	const (
		qID            uint64 = 4
		pebbleInWin           = 255
		pebbleOutWin          = 10
		pebbleFinalize        = 4
		inMemInWin            = 4 // 2 pendingExact + 2 bufferedItems
	)
	winStart, winEnd := int64(1_700_000_200_000), int64(1_700_000_600_000)
	baseKey := uint64(50_000) + h.saturatedBurstSeq*1_000
	h.saturatedBurstSeq++

	h.logf("opSaturatedWindowedBulkCancel q=%d pebble=%d inMem=%d", qID, pebbleInWin+pebbleOutWin+pebbleFinalize, inMemInWin)
	putBurst := func(idx uint64, gID [16]byte, flags uint16, viaSpill bool) {
		seq := h.allocSeq()
		h.payloadVar++
		payload := makeTaggedPayload(h.seed, qID, seq, h.payloadVar, 512)
		h.execPut(ctx, SpillEntry{
			QueueID:    qID,
			AtMS:       h.baseNowMS + int64(idx%4)*1000,
			ItemKey:    makeTestItemKey(baseKey + idx),
			EnqueueSeq: seq,
			MutSeq:     seq,
			WALSeq:     seq,
			Attempt:    1,
			Flags:      flags,
			EncodedLen: uint32(len(payload)),
			GroupID:    gID,
			Payload:    payload,
		}, viaSpill)
	}
	var idx uint64
	for range pebbleInWin {
		idx++
		putBurst(idx, h.groupIDs[1+(idx%2)], 0, false)
	}
	for range pebbleOutWin {
		idx++
		putBurst(idx, h.groupIDs[3], 0, false)
	}
	for range pebbleFinalize {
		idx++
		putBurst(idx, h.groupIDs[1], queue.ItemFlagFinalize, false)
	}
	// Flush the >256 rows into Pebble so CommitCheckpointCut hits saturation (>256)!
	if err := h.store.FlushAndSync(ctx); err != nil {
		h.t.Fatalf("seed=%d step=%d saturated FlushAndSync: %v", h.seed, h.step, err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		h.t.Fatalf("seed=%d step=%d saturated FlushPendingSST: %v", h.seed, h.step, err)
	}
	// Add 2 in-window rows to pendingExact and 2 to bufferedItems!
	for range inMemInWin / 2 {
		idx++
		putBurst(idx, h.groupIDs[1], 0, false)
	}
	if err := h.store.FlushAndSync(ctx); err != nil {
		h.t.Fatalf("seed=%d step=%d saturated FlushAndSync(pending): %v", h.seed, h.step, err)
	}
	for range inMemInWin / 2 {
		idx++
		putBurst(idx, h.groupIDs[2], 0, true)
	}

	walSeq := h.allocSeq()
	h.execBulkCancelWindow(ctx, qID, winStart, winEnd, walSeq, walSeq)
	h.saturatedBurstDone = true
}

func (h *pipelineFuzzHarness) opPut(ctx context.Context) (preserveBuffered bool) {
	mode := h.rng.IntN(10)
	switch {
	case mode < 3 && len(h.collisions) > 0:
		// Adversarial colliding (qid, atMS, itemKey) re-put with a fresh EnqueueSeq!
		ct := h.collisions[h.rng.IntN(len(h.collisions))]
		// If currently live at that (qid, itemKey), delete the live version first so
		// live items remain 1-to-1 by (qid, itemKey) while colliding against deferred/canceled rows.
		if prev, hasLive := h.oracle.latestByItemKey(ct.queueID, ct.itemKey); hasLive {
			delWAL := h.allocSeq()
			h.execDelete(ctx, prev.queueID, prev.atMS, prev.itemKey, prev.enqueueSeq, delWAL)
		}
		seq := h.allocSeq()
		h.payloadVar++
		gID := h.groupIDs[h.rng.IntN(len(h.groupIDs))]
		var flags uint16
		if h.rng.IntN(4) == 0 {
			flags = queue.ItemFlagFinalize
		}
		payload := makeTaggedPayload(h.seed, ct.queueID, seq, h.payloadVar, h.pickPayloadSize())
		viaSpill := h.rng.IntN(2) == 0
		h.logf("opPutCollision q=%d atMS=%d seq=%d g=%x flags=%#x viaSpill=%v", ct.queueID, ct.atMS, seq, gID[:4], flags, viaSpill)
		h.execPut(ctx, SpillEntry{
			QueueID:    ct.queueID,
			AtMS:       ct.atMS,
			ItemKey:    ct.itemKey,
			EnqueueSeq: seq,
			MutSeq:     seq,
			WALSeq:     seq,
			Attempt:    uint16(h.rng.IntN(5)),
			Flags:      flags,
			EncodedLen: uint32(len(payload)),
			GroupID:    gID,
			Payload:    payload,
		}, viaSpill)
		return viaSpill && h.rng.IntN(2) == 0

	case mode == 3 && len(h.oracle.live) > 0:
		// Same-exactKey re-put (replay or reschedule with same EnqueueSeq!).
		all := h.oracle.allLiveSorted()
		cur := all[h.rng.IntN(len(all))]
		reschedule := h.rng.IntN(2) == 0
		newAtMS := cur.atMS
		if reschedule {
			delWAL := h.allocSeq()
			h.execDelete(ctx, cur.queueID, cur.atMS, cur.itemKey, cur.enqueueSeq, delWAL)
			newAtMS = h.pickAtMS()
		}
		walSeq := h.allocSeq()
		h.payloadVar++
		payload := makeTaggedPayload(h.seed, cur.queueID, cur.enqueueSeq, h.payloadVar, h.pickPayloadSize())
		viaSpill := h.rng.IntN(2) == 0
		h.logf("opPutSameExactKey reschedule=%v q=%d seq=%d oldAtMS=%d newAtMS=%d wal=%d viaSpill=%v",
			reschedule, cur.queueID, cur.enqueueSeq, cur.atMS, newAtMS, walSeq, viaSpill)
		h.execPut(ctx, SpillEntry{
			QueueID:    cur.queueID,
			AtMS:       newAtMS,
			ItemKey:    cur.itemKey,
			EnqueueSeq: cur.enqueueSeq,
			MutSeq:     walSeq,
			WALSeq:     walSeq,
			Attempt:    cur.attempt + 1,
			Flags:      cur.flags,
			EncodedLen: uint32(len(payload)),
			GroupID:    cur.groupID,
			Payload:    payload,
		}, viaSpill)
		return viaSpill && h.rng.IntN(2) == 0

	case mode == 4 || mode == 5:
		// Multi-entry Spill batch across mixed immediate/future/heavy streams.
		batchN := 2 + h.rng.IntN(3)
		entries := make([]SpillEntry, 0, batchN)
		seenInBatch := make(map[bufferedItemKey]struct{}, batchN)
		for range batchN {
			qID := h.queueIDs[h.rng.IntN(len(h.queueIDs))]
			ik := h.itemKeys[h.rng.IntN(len(h.itemKeys))]
			bk := bufferedItemKey{queueID: qID, itemKey: ik}
			if _, dup := seenInBatch[bk]; dup {
				continue
			}
			seenInBatch[bk] = struct{}{}
			if prev, hasLive := h.oracle.latestByItemKey(qID, ik); hasLive {
				delWAL := h.allocSeq()
				h.execDelete(ctx, prev.queueID, prev.atMS, prev.itemKey, prev.enqueueSeq, delWAL)
			}
			seq := h.allocSeq()
			h.payloadVar++
			gID := h.groupIDs[h.rng.IntN(len(h.groupIDs))]
			var flags uint16
			if h.rng.IntN(4) == 0 {
				flags = queue.ItemFlagFinalize
			}
			atMS := h.pickAtMS()
			payload := makeTaggedPayload(h.seed, qID, seq, h.payloadVar, h.pickPayloadSize())
			entries = append(entries, SpillEntry{
				QueueID:    qID,
				AtMS:       atMS,
				ItemKey:    ik,
				EnqueueSeq: seq,
				MutSeq:     seq,
				WALSeq:     seq,
				Attempt:    uint16(h.rng.IntN(4)),
				Flags:      flags,
				EncodedLen: uint32(len(payload)),
				GroupID:    gID,
				Payload:    payload,
			})
		}
		h.logf("opSpillBatch count=%d", len(entries))
		if err := h.store.Spill(ctx, entries...); err != nil {
			h.t.Fatalf("seed=%d step=%d Spill(batch=%d): %v", h.seed, h.step, len(entries), err)
		}
		for _, entry := range entries {
			h.oracle.applyPut(fuzzOracleItem{
				queueID:    entry.QueueID,
				atMS:       entry.AtMS,
				itemKey:    entry.ItemKey,
				enqueueSeq: entry.EnqueueSeq,
				groupID:    entry.GroupID,
				flags:      entry.Flags,
				attempt:    entry.Attempt,
				payload:    entry.Payload,
			})
			h.walLog = append(h.walLog, fuzzWALOp{
				kind:       walOpPut,
				walSeq:     entry.WALSeq,
				queueID:    entry.QueueID,
				atMS:       entry.AtMS,
				itemKey:    entry.ItemKey,
				enqueueSeq: entry.EnqueueSeq,
				mutSeq:     entry.MutSeq,
				groupID:    entry.GroupID,
				flags:      entry.Flags,
				attempt:    entry.Attempt,
				payload:    slices.Clone(entry.Payload),
				viaSpill:   true,
			})
		}
		return true

	default:
		// Single PutDirectCold or Spill.
		qID := h.queueIDs[h.rng.IntN(len(h.queueIDs))]
		ik := h.itemKeys[h.rng.IntN(len(h.itemKeys))]
		if prev, hasLive := h.oracle.latestByItemKey(qID, ik); hasLive {
			delWAL := h.allocSeq()
			h.execDelete(ctx, prev.queueID, prev.atMS, prev.itemKey, prev.enqueueSeq, delWAL)
		}
		seq := h.allocSeq()
		h.payloadVar++
		gID := h.groupIDs[h.rng.IntN(len(h.groupIDs))]
		var flags uint16
		if h.rng.IntN(4) == 0 {
			flags = queue.ItemFlagFinalize
		}
		atMS := h.pickAtMS()
		payload := makeTaggedPayload(h.seed, qID, seq, h.payloadVar, h.pickPayloadSize())
		viaSpill := h.rng.IntN(2) == 0
		h.logf("opPut q=%d atMS=%d seq=%d g=%x flags=%#x len=%d viaSpill=%v", qID, atMS, seq, gID[:4], flags, len(payload), viaSpill)
		h.execPut(ctx, SpillEntry{
			QueueID:    qID,
			AtMS:       atMS,
			ItemKey:    ik,
			EnqueueSeq: seq,
			MutSeq:     seq,
			WALSeq:     seq,
			Attempt:    uint16(h.rng.IntN(4)),
			Flags:      flags,
			EncodedLen: uint32(len(payload)),
			GroupID:    gID,
			Payload:    payload,
		}, viaSpill)
		return h.rng.IntN(2) == 0
	}
}

func (h *pipelineFuzzHarness) opDelete(ctx context.Context) {
	all := h.oracle.allLiveSorted()
	if len(all) == 0 {
		// Exercise idempotent delete on non-existent key.
		qID := h.queueIDs[h.rng.IntN(len(h.queueIDs))]
		ik := h.itemKeys[h.rng.IntN(len(h.itemKeys))]
		walSeq := h.allocSeq()
		h.logf("opDeleteMissing q=%d wal=%d", qID, walSeq)
		h.execDelete(ctx, qID, h.baseNowMS, ik, 1, walSeq)
		return
	}

	mode := h.rng.IntN(5)
	switch {
	case mode == 0 || mode == 1:
		// TryDeleteIndexedBatch with 1..4 items (mixed buffered/pending/Pebble/deferred),
		// falling back to DeleteItemWithWALSeq when TryDeleteIndexedBatch returns false.
		batchN := min(len(all), 1+h.rng.IntN(4))
		perm := h.rng.Perm(len(all))
		chosen := make([]fuzzOracleItem, 0, batchN)
		batch := make([]ColdItem, 0, batchN)
		for i := range batchN {
			it := all[perm[i]]
			chosen = append(chosen, it)
			batch = append(batch, ColdItem{
				QueueID:    it.queueID,
				AtMS:       it.atMS,
				ItemKey:    it.itemKey,
				EnqueueSeq: it.enqueueSeq,
				Attempt:    it.attempt,
				Flags:      it.flags,
				EncodedLen: uint32(len(it.payload)),
				GroupID:    it.groupID,
			})
		}
		walSeq := h.allocSeq()
		ok, err := h.store.TryDeleteIndexedBatch(ctx, batch, walSeq, nil)
		if err != nil {
			h.t.Fatalf("seed=%d step=%d TryDeleteIndexedBatch(n=%d): %v", h.seed, h.step, len(batch), err)
		}
		h.logf("opTryDeleteIndexedBatch n=%d applied=%v wal=%d", len(batch), ok, walSeq)
		if batchN == 1 && ok {
			h.t.Fatalf("seed=%d step=%d TryDeleteIndexedBatch(n=1) unexpectedly returned true", h.seed, h.step)
		}
		if ok {
			for _, it := range chosen {
				h.oracle.applyDelete(it.queueID, it.itemKey, it.enqueueSeq)
				h.recordCollision(it.queueID, it.atMS, it.itemKey)
				h.walLog = append(h.walLog, fuzzWALOp{
					kind:       walOpDelete,
					walSeq:     walSeq,
					queueID:    it.queueID,
					atMS:       it.atMS,
					itemKey:    it.itemKey,
					enqueueSeq: it.enqueueSeq,
				})
			}
		} else {
			for _, it := range chosen {
				itemWAL := h.allocSeq()
				h.execDelete(ctx, it.queueID, it.atMS, it.itemKey, it.enqueueSeq, itemWAL)
			}
		}

	case mode == 2:
		// DeleteExactItemsUpToSeq.
		it := all[h.rng.IntN(len(all))]
		walSeq := h.allocSeq()
		h.logf("opDeleteUpToSeq q=%d maxSeq=%d wal=%d", it.queueID, it.enqueueSeq, walSeq)
		h.execDeleteUpToSeq(ctx, it.queueID, it.itemKey, it.enqueueSeq, walSeq)

	case mode == 3 && !h.singleCut:
		// DeleteItemWithWALSeq with stale caller AtMS (must still locate & delete stored 0x79/0x7A!).
		it := all[h.rng.IntN(len(all))]
		walSeq := h.allocSeq()
		staleAtMS := it.atMS + 7777
		h.logf("opDeleteStaleAtMS q=%d seq=%d realAtMS=%d staleAtMS=%d wal=%d", it.queueID, it.enqueueSeq, it.atMS, staleAtMS, walSeq)
		h.execDelete(ctx, it.queueID, staleAtMS, it.itemKey, it.enqueueSeq, walSeq)

	default:
		// Standard DeleteItemWithWALSeq.
		it := all[h.rng.IntN(len(all))]
		walSeq := h.allocSeq()
		h.logf("opDelete q=%d seq=%d atMS=%d wal=%d", it.queueID, it.enqueueSeq, it.atMS, walSeq)
		h.execDelete(ctx, it.queueID, it.atMS, it.itemKey, it.enqueueSeq, walSeq)
	}
}

func (h *pipelineFuzzHarness) opCancel(ctx context.Context) {
	if h.nextSeq == 0 {
		return
	}
	walSeq := h.allocSeq()
	switch h.rng.IntN(4) {
	case 0, 1:
		// CancelGroup on one of the 3 non-zero groups (must preserve ItemFlagFinalize!).
		gID := h.groupIDs[1+h.rng.IntN(len(h.groupIDs)-1)]
		qID := h.queueIDs[h.rng.IntN(len(h.queueIDs))]
		h.logf("opCancelGroup g=%x maxSeq=%d", gID[:4], walSeq)
		h.execCancelGroup(ctx, qID, gID, walSeq, walSeq)
	case 2:
		// BulkCancel on one of the 4 queues.
		qID := h.queueIDs[h.rng.IntN(len(h.queueIDs))]
		h.logf("opBulkCancel q=%d maxSeq=%d", qID, walSeq)
		h.execBulkCancel(ctx, qID, walSeq, walSeq)
	default:
		// Unsaturated BulkCancelWindow on one of the 4 queues (may have items in
		// bufferedItems, pendingExact, and/or Pebble; preserves ItemFlagFinalize and out-of-window!).
		qID := h.queueIDs[h.rng.IntN(len(h.queueIDs))]
		startMS, endMS := h.pickWindowRange()
		h.logf("opBulkCancelWindow q=%d [%d,%d] maxSeq=%d", qID, startMS, endMS, walSeq)
		h.execBulkCancelWindow(ctx, qID, startMS, endMS, walSeq, walSeq)
	}
}

func (h *pipelineFuzzHarness) opFlush(ctx context.Context) {
	mode := h.rng.IntN(6)
	switch mode {
	case 0:
		h.logf("opFlushSpillBuffers")
		if err := h.store.FlushSpillBuffers(ctx); err != nil {
			h.t.Fatalf("seed=%d step=%d FlushSpillBuffers: %v", h.seed, h.step, err)
		}
	case 1:
		h.logf("opFlushAndSync")
		if err := h.store.FlushAndSync(ctx); err != nil {
			h.t.Fatalf("seed=%d step=%d FlushAndSync: %v", h.seed, h.step, err)
		}
	case 2:
		h.logf("opFlushAndSeal")
		if err := h.store.FlushAndSeal(ctx); err != nil {
			h.t.Fatalf("seed=%d step=%d FlushAndSeal: %v", h.seed, h.step, err)
		}
	case 3:
		// FlushPendingSST with deterministic mid-build collision hook (PostBuildExcludeKeys / buildPostDeletes / buildPostExcludes)!
		h.opFlushPendingSSTWithMidBuildFault(ctx)
	case 4:
		// Live non-crash transient ctx.Canceled mid-build on FlushPendingSST (rolls back flushingExact -> pendingExact!).
		h.opFlushPendingSSTLivedCancelFault(ctx)
	default:
		h.logf("opFlushPendingSST")
		if _, err := h.store.FlushPendingSST(ctx); err != nil {
			h.t.Fatalf("seed=%d step=%d FlushPendingSST: %v", h.seed, h.step, err)
		}
	}
}

func (h *pipelineFuzzHarness) opFlushPendingSSTWithMidBuildFault(ctx context.Context) {
	// Ensure at least one item is in buffered/pending before building so the hook fires!
	if err := h.store.FlushSpillBuffers(ctx); err != nil {
		h.t.Fatalf("seed=%d step=%d FlushSpillBuffers before mid-build hook: %v", h.seed, h.step, err)
	}
	h.store.metaMu.Lock()
	var pendSample []ColdItem
	for _, it := range h.store.pendingExact {
		pendSample = append(pendSample, *it)
	}
	h.store.metaMu.Unlock()
	if len(pendSample) == 0 {
		if _, err := h.store.FlushPendingSST(ctx); err != nil {
			h.t.Fatalf("seed=%d step=%d FlushPendingSST(empty): %v", h.seed, h.step, err)
		}
		return
	}
	slices.SortFunc(pendSample, func(a, b ColdItem) int {
		if c := cmp.Compare(a.QueueID, b.QueueID); c != 0 {
			return c
		}
		if c := cmp.Compare(a.EnqueueSeq, b.EnqueueSeq); c != 0 {
			return c
		}
		return bytes.Compare(a.ItemKey[:], b.ItemKey[:])
	})

	faultKind := h.rng.IntN(5)
	target := pendSample[h.rng.IntN(len(pendSample))]
	h.logf("opFlushPendingSST_MidBuildHook faultKind=%d target=(q=%d seq=%d)", faultKind, target.QueueID, target.EnqueueSeq)

	h.hook.beforeIngest = func() {
		switch faultKind {
		case 0:
			// Delete an item currently in flushingExact mid-SST-build -> hits PostBuildDeletes!
			walSeq := h.allocSeq()
			h.execDelete(ctx, target.QueueID, target.AtMS, target.ItemKey, target.EnqueueSeq, walSeq)
		case 1:
			// Re-put colliding (qid, atMS, itemKey) with higher EnqueueSeq mid-SST-build -> hits buildPostExcludes!
			delWAL := h.allocSeq()
			h.execDelete(ctx, target.QueueID, target.AtMS, target.ItemKey, target.EnqueueSeq, delWAL)
			newSeq := h.allocSeq()
			h.payloadVar++
			payload := makeTaggedPayload(h.seed, target.QueueID, newSeq, h.payloadVar, h.pickPayloadSize())
			h.execPut(ctx, SpillEntry{
				QueueID:    target.QueueID,
				AtMS:       target.AtMS,
				ItemKey:    target.ItemKey,
				EnqueueSeq: newSeq,
				MutSeq:     newSeq,
				WALSeq:     newSeq,
				Attempt:    target.Attempt + 1,
				Flags:      target.Flags,
				EncodedLen: uint32(len(payload)),
				GroupID:    target.GroupID,
				Payload:    payload,
			}, false)
		case 2:
			// CancelGroup mid-SST-build covering flushingExact items!
			gID := target.GroupID
			if gID == ([16]byte{}) {
				gID = h.groupIDs[1]
			}
			walSeq := h.allocSeq()
			h.execCancelGroup(ctx, target.QueueID, gID, walSeq, walSeq)
		case 3:
			// BulkCancel mid-SST-build covering flushingExact items!
			walSeq := h.allocSeq()
			h.execBulkCancel(ctx, target.QueueID, walSeq, walSeq)
		case 4:
			// BulkCancelWindow mid-SST-build covering flushingExact items!
			startMS, endMS := h.pickWindowRange()
			walSeq := h.allocSeq()
			h.execBulkCancelWindow(ctx, target.QueueID, startMS, endMS, walSeq, walSeq)
		}
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		h.hook.beforeIngest = nil
		h.t.Fatalf("seed=%d step=%d FlushPendingSST(midBuildHook): %v", h.seed, h.step, err)
	}
	h.hook.beforeIngest = nil
}

func (h *pipelineFuzzHarness) opFlushPendingSSTLivedCancelFault(ctx context.Context) {
	cancelCtx, cancel := context.WithCancel(ctx)
	h.hook.beforeIngest = func() {
		cancel()
	}
	h.logf("opFlushPendingSST_LiveCtxCanceled")
	_, err := h.store.FlushPendingSST(cancelCtx)
	h.hook.beforeIngest = nil
	cancel()
	if err != nil && !errors.Is(err, context.Canceled) {
		h.t.Fatalf("seed=%d step=%d FlushPendingSST(canceledCtx): unexpected err=%v", h.seed, h.step, err)
	}
}

func (h *pipelineFuzzHarness) opGCAndRelocate(ctx context.Context) {
	h.clk.Advance(time.Duration(5+h.rng.IntN(65)) * time.Second)
	mode := h.rng.IntN(6)
	switch mode {
	case 0:
		// RunMaintenanceGC(DeferFlush: false, RelocateLiveRatio: 0.99).
		h.logf("opGC deferFlush=false")
		if _, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{
			RelocateLiveRatio:     0.99,
			RelocateIdleAge:       time.Second,
			MaxRelocateSegments:   4,
			SealIdleAge:           time.Second,
			BloomRebuildThreshold: 32,
			DeferFlush:            false,
		}); err != nil {
			h.t.Fatalf("seed=%d step=%d RunMaintenanceGC(defer=false): %v", h.seed, h.step, err)
		}

	case 1:
		// RunMaintenanceGC(DeferFlush: true) -> check invariants while deferred -> FinalizeRecycledSegments!
		h.logf("opGC deferFlush=true + FinalizeRecycledSegments")
		if _, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{
			RelocateLiveRatio:     0.99,
			RelocateIdleAge:       time.Second,
			MaxRelocateSegments:   4,
			SealIdleAge:           time.Second,
			BloomRebuildThreshold: 32,
			DeferFlush:            true,
		}); err != nil {
			h.t.Fatalf("seed=%d step=%d RunMaintenanceGC(defer=true): %v", h.seed, h.step, err)
		}
		h.assertColdstorePipelineInvariants(ctx, "mid-deferFlush-gc", false)
		if _, err := h.store.FinalizeRecycledSegments(ctx); err != nil {
			h.t.Fatalf("seed=%d step=%d FinalizeRecycledSegments: %v", h.seed, h.step, err)
		}

	case 2:
		// Direct RelocateSegment on a sealed segment + stale pre-relocation ref ReadPayloadBatch check!
		segs := h.clog.ListSegments()
		var sealed []uint64
		for _, seg := range segs {
			if seg.Sealed && !seg.EligibleGC {
				sealed = append(sealed, seg.SegmentID)
			}
		}
		if len(sealed) == 0 {
			if err := h.store.FlushAndSeal(ctx); err != nil {
				h.t.Fatalf("seed=%d step=%d FlushAndSeal before RelocateSegment: %v", h.seed, h.step, err)
			}
			for _, seg := range h.clog.ListSegments() {
				if seg.Sealed && !seg.EligibleGC {
					sealed = append(sealed, seg.SegmentID)
				}
			}
		}
		if len(sealed) == 0 {
			return
		}
		targetSeg := sealed[h.rng.IntN(len(sealed))]

		// Save pre-relocation PayloadRefs for live items currently on targetSeg so
		// we can verify ReadPayloadBatch transparently resolves relocRemaps!
		type savedRef struct {
			ref     coldlog.PayloadRef
			payload []byte
		}
		var staleRefs []savedRef
		for _, qID := range h.queueIDs {
			items, err := h.store.ScanDueOrder(ctx, qID, math.MaxInt64, 1024)
			if err != nil {
				h.t.Fatalf("seed=%d step=%d ScanDueOrder pre-reloc: %v", h.seed, h.step, err)
			}
			for _, it := range items {
				if it.Ref.SegmentID == targetSeg {
					ek := exactKey{queueID: it.QueueID, itemKey: it.ItemKey, enqueueSeq: it.EnqueueSeq}
					if oit, ok := h.oracle.live[ek]; ok {
						staleRefs = append(staleRefs, savedRef{ref: it.Ref, payload: oit.payload})
					}
				}
			}
		}

		h.logf("opRelocateSegment seg=%d staleRefs=%d", targetSeg, len(staleRefs))
		_, err := h.store.RelocateSegment(ctx, targetSeg)
		if err != nil {
			if !errors.Is(err, coldlog.ErrSegmentNotFound) &&
				!errors.Is(err, coldlog.ErrSegmentNotSealed) &&
				!errors.Is(err, coldlog.ErrSegmentRelocating) {
				h.t.Fatalf("seed=%d step=%d RelocateSegment(%d): %v", h.seed, h.step, targetSeg, err)
			}
			return
		}
		if len(staleRefs) > 0 {
			refs := make([]coldlog.PayloadRef, len(staleRefs))
			for i, sr := range staleRefs {
				refs[i] = sr.ref
			}
			lease, rerr := h.store.ReadPayloadBatch(ctx, 1, refs)
			if rerr != nil {
				h.t.Fatalf("seed=%d step=%d ReadPayloadBatch(stale pre-reloc refs from seg %d): %v", h.seed, h.step, targetSeg, rerr)
			}
			for i, sr := range staleRefs {
				if !bytes.Equal(lease.Payload(i), sr.payload) {
					lease.Release()
					h.t.Fatalf("seed=%d step=%d stale pre-reloc ref[%d] payload mismatch after relocating seg %d", h.seed, h.step, i, targetSeg)
				}
			}
			lease.Release()
		}

	case 3:
		// Explicit RebuildBloom!
		h.logf("opRebuildBloom")
		if err := h.store.RebuildBloom(ctx); err != nil {
			h.t.Fatalf("seed=%d step=%d RebuildBloom: %v", h.seed, h.step, err)
		}

	case 4:
		// Live non-crash transient ctx.Canceled on RelocateSegment (via beforeRelocApplyHook) or RunMaintenanceGC!
		segs := h.clog.ListSegments()
		var targetSeg uint64
		for _, seg := range segs {
			if seg.Sealed && !seg.EligibleGC {
				targetSeg = seg.SegmentID
				break
			}
		}
		if targetSeg != 0 {
			h.logf("opRelocateSegment_LiveCancel seg=%d", targetSeg)
			h.store.SetBeforeRelocateApplyHook(func(_ context.Context, _ uint64, _ []uint64) error {
				return context.Canceled
			})
			_, err := h.store.RelocateSegment(ctx, targetSeg)
			h.store.SetBeforeRelocateApplyHook(nil)
			if err != nil &&
				!errors.Is(err, context.Canceled) &&
				!errors.Is(err, coldlog.ErrSegmentNotFound) &&
				!errors.Is(err, coldlog.ErrSegmentNotSealed) &&
				!errors.Is(err, coldlog.ErrSegmentRelocating) {
				h.t.Fatalf("seed=%d step=%d RelocateSegment(canceled hook): unexpected err=%v", h.seed, h.step, err)
			}
		} else {
			h.logf("opGC_LiveCancel")
			cancelCtx, cancel := context.WithCancel(ctx)
			cancel()
			if _, err := h.store.RunMaintenanceGC(cancelCtx, MaintenanceGCConfig{RelocateLiveRatio: 0.99}); !errors.Is(err, context.Canceled) {
				h.t.Fatalf("seed=%d step=%d RunMaintenanceGC(canceledCtx): got err=%v, want context.Canceled", h.seed, h.step, err)
			}
		}

	default:
		// Seal + DeferFlush GC without finalizing immediately (leaves pendingDeferredRecycles across next mutations!).
		h.logf("opGC_DeferFlushLeavePending")
		if _, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{
			RelocateLiveRatio:   0.99,
			RelocateIdleAge:     time.Second,
			MaxRelocateSegments: 2,
			SealIdleAge:         time.Second,
			DeferFlush:          true,
		}); err != nil {
			h.t.Fatalf("seed=%d step=%d RunMaintenanceGC(deferLeavePending): %v", h.seed, h.step, err)
		}
	}
}

func (h *pipelineFuzzHarness) opSingleCutCheckpoint(ctx context.Context) {
	if !h.singleCut {
		return
	}
	if h.pendingCutPendingCommit {
		// Commit the previously persisted checkpoint.bin cut (occasionally testing
		// a live non-crash ctx.Canceled retry before succeeding!).
		if h.rng.IntN(3) == 0 {
			cancelCtx, cancel := context.WithCancel(ctx)
			cancel()
			if err := h.store.CommitCheckpointCut(cancelCtx, h.ckptCut); !errors.Is(err, context.Canceled) {
				h.t.Fatalf("seed=%d step=%d CommitCheckpointCut(canceledCtx): got %v, want context.Canceled", h.seed, h.step, err)
			}
			// Guard check: BeginCheckpointCut MUST reject while inFlightCut is still pinned!
			if h.store.HasInFlightCut() {
				if _, err := h.store.BeginCheckpointCut(h.nextSeq); !errors.Is(err, ErrCheckpointCutInFlight) {
					h.t.Fatalf("seed=%d step=%d BeginCheckpointCut while inFlightCut pinned: got %v, want ErrCheckpointCutInFlight", h.seed, h.step, err)
				}
			}
		}
		h.logf("opSingleCutCommitPending cutSeq=%d cutGen=%d", h.ckptCut.CutSeq, h.ckptCut.CutGen)
		if err := h.store.CommitCheckpointCut(ctx, h.ckptCut); err != nil {
			h.t.Fatalf("seed=%d step=%d CommitCheckpointCut(%d): %v", h.seed, h.step, h.ckptCut.CutSeq, err)
		}
		h.store.SetCancelPruneCutoff(h.ckptSeq)
		h.pendingCutPendingCommit = false
		return
	}

	// Phase 1 + Phase 2a: Flush base items and sync rewrite payloads before cut capture.
	if err := h.store.FlushAndSync(ctx); err != nil {
		h.t.Fatalf("seed=%d step=%d FlushAndSync before BeginCheckpointCut: %v", h.seed, h.step, err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		h.t.Fatalf("seed=%d step=%d FlushPendingSST before BeginCheckpointCut: %v", h.seed, h.step, err)
	}
	if err := h.store.FlushIndex(ctx); err != nil {
		h.t.Fatalf("seed=%d step=%d FlushIndex before BeginCheckpointCut: %v", h.seed, h.step, err)
	}

	cutSeq := h.nextSeq
	cut, err := h.store.BeginCheckpointCut(cutSeq)
	if err != nil {
		h.t.Fatalf("seed=%d step=%d BeginCheckpointCut(%d): %v", h.seed, h.step, cutSeq, err)
	}
	// Verify production re-entry guard while inFlightCut is pinned!
	if _, err := h.store.BeginCheckpointCut(cutSeq); !errors.Is(err, ErrCheckpointCutInFlight) {
		h.t.Fatalf("seed=%d step=%d second BeginCheckpointCut: got %v, want ErrCheckpointCutInFlight", h.seed, h.step, err)
	}
	if err := h.clog.SyncAll(); err != nil {
		h.t.Fatalf("seed=%d step=%d coldlog.SyncAll after BeginCheckpointCut: %v", h.seed, h.step, err)
	}

	subMode := h.rng.IntN(3)
	switch subMode {
	case 0:
		// Live non-crash AbortCheckpointCut after post-capture mutations in activeCut!
		h.logf("opSingleCutAbort cutSeq=%d", cutSeq)
		if h.rng.IntN(2) == 0 {
			h.opPut(ctx)
		} else {
			h.opDelete(ctx)
		}
		h.assertColdstorePipelineInvariants(ctx, "mid-inFlightCut-before-abort", true)
		h.store.AbortCheckpointCut()
		if h.store.HasInFlightCut() {
			h.t.Fatalf("seed=%d step=%d HasInFlightCut still true after AbortCheckpointCut", h.seed, h.step)
		}

	case 1:
		// Simulate durable checkpoint.bin rename WITHOUT calling CommitCheckpointCut yet!
		// Subsequent steps can mutate activeCut, flush SSTs, run GC, or CRASH before Phase 2c!
		h.logf("opSingleCutPersistUncommitted cutSeq=%d cutGen=%d dels=%d rws=%d gc=%d bc=%d",
			cut.CutSeq, cut.CutGen, len(cut.Deletes), len(cut.Rewrites), len(cut.GroupCancels), len(cut.BulkCancels))
		h.ckptSeq = cutSeq
		h.ckptCut = cut
		h.hasCkpt = true
		h.pendingCutPendingCommit = true

	default:
		// Persist checkpoint.bin, optionally do a post-capture mutation in activeCut, then CommitCheckpointCut!
		h.logf("opSingleCutCommit cutSeq=%d cutGen=%d dels=%d rws=%d gc=%d bc=%d",
			cut.CutSeq, cut.CutGen, len(cut.Deletes), len(cut.Rewrites), len(cut.GroupCancels), len(cut.BulkCancels))
		h.ckptSeq = cutSeq
		h.ckptCut = cut
		h.hasCkpt = true
		if h.rng.IntN(2) == 0 {
			h.opPut(ctx)
		}
		if err := h.store.CommitCheckpointCut(ctx, cut); err != nil {
			h.t.Fatalf("seed=%d step=%d CommitCheckpointCut(%d): %v", h.seed, h.step, cutSeq, err)
		}
		h.store.SetCancelPruneCutoff(h.ckptSeq)
		// Verify idempotent second CommitCheckpointCut is a clean no-op!
		if err := h.store.CommitCheckpointCut(ctx, cut); err != nil {
			h.t.Fatalf("seed=%d step=%d idempotent CommitCheckpointCut(%d): %v", h.seed, h.step, cutSeq, err)
		}
		h.pendingCutPendingCommit = false
	}
}

func (h *pipelineFuzzHarness) opScanAndRead(ctx context.Context) {
	qID := h.queueIDs[h.rng.IntN(len(h.queueIDs))]
	// Exercise scanHeadFloor with partial limit and maxAtMS cutoffs!
	cutAtMS := h.baseNowMS + int64(h.rng.IntN(4))*1000
	limit := 1 + h.rng.IntN(3)
	h.logf("opScanPartial q=%d maxAtMS=%d limit=%d", qID, cutAtMS, limit)
	got, err := h.store.ScanDueOrder(ctx, qID, cutAtMS, limit)
	if err != nil {
		h.t.Fatalf("seed=%d step=%d ScanDueOrder(partial): %v", h.seed, h.step, err)
	}
	wantAll := h.oracle.liveForQueueSorted(qID, cutAtMS)
	want := wantAll
	if len(want) > limit {
		want = want[:limit]
	}
	if len(got) != len(want) {
		h.t.Fatalf("seed=%d step=%d ScanDueOrder(q=%d maxAtMS=%d limit=%d): got %d items, want %d", h.seed, h.step, qID, cutAtMS, limit, len(got), len(want))
	}
	for i := range want {
		if got[i].AtMS != want[i].atMS || got[i].ItemKey != want[i].itemKey || got[i].EnqueueSeq != want[i].enqueueSeq {
			h.t.Fatalf("seed=%d step=%d ScanDueOrder(partial)[%d] mismatch: got=(at=%d seq=%d) want=(at=%d seq=%d)",
				h.seed, h.step, i, got[i].AtMS, got[i].EnqueueSeq, want[i].atMS, want[i].enqueueSeq)
		}
	}

	// Also exercise exact 0x78 GroupItems parity across all queues.
	gID := h.groupIDs[1+h.rng.IntN(len(h.groupIDs)-1)]
	gotGrp, err := h.store.GroupItems(ctx, gID)
	if err != nil {
		h.t.Fatalf("seed=%d step=%d GroupItems: %v", h.seed, h.step, err)
	}
	var wantGrp []fuzzOracleItem
	for _, it := range h.oracle.allLiveSorted() {
		if it.groupID == gID {
			wantGrp = append(wantGrp, it)
		}
	}
	slices.SortFunc(gotGrp, func(a, b ColdItem) int {
		if c := cmp.Compare(a.QueueID, b.QueueID); c != 0 {
			return c
		}
		if c := a.ItemKey.Compare(b.ItemKey); c != 0 {
			return c
		}
		return cmp.Compare(a.EnqueueSeq, b.EnqueueSeq)
	})
	slices.SortFunc(wantGrp, func(a, b fuzzOracleItem) int {
		if c := cmp.Compare(a.queueID, b.queueID); c != 0 {
			return c
		}
		if c := a.itemKey.Compare(b.itemKey); c != 0 {
			return c
		}
		return cmp.Compare(a.enqueueSeq, b.enqueueSeq)
	})
	if len(gotGrp) != len(wantGrp) {
		h.t.Fatalf("seed=%d step=%d GroupItems(g=%x): got %d, want %d", h.seed, h.step, gID[:4], len(gotGrp), len(wantGrp))
	}
	for i := range wantGrp {
		if gotGrp[i].QueueID != wantGrp[i].queueID || gotGrp[i].AtMS != wantGrp[i].atMS || gotGrp[i].ItemKey != wantGrp[i].itemKey || gotGrp[i].EnqueueSeq != wantGrp[i].enqueueSeq {
			h.t.Fatalf("seed=%d step=%d GroupItems[%d] mismatch", h.seed, h.step, i)
		}
	}
}

func (h *pipelineFuzzHarness) crashAndReopenRaw(openWithSingleCutFlag bool) {
	h.t.Helper()
	h.fs.Crash(h.crashMode)
	if err := h.memPool.DBForGroup(1).Crash(); err != nil {
		h.t.Fatalf("seed=%d step=%d MemDB.Crash: %v", h.seed, h.step, err)
	}
	// Release pre-crash in-memory handles cleanly (does not touch SimFS or MemDB).
	if h.store != nil {
		_ = h.store.Close()
		h.store = nil
	}
	if h.clog != nil {
		_ = h.clog.Close()
		h.clog = nil
	}
	if h.memPart != nil {
		_ = h.memPart.Close()
		h.memPart = nil
	}
	h.epoch++
	part, err := h.memPool.OpenPartition(1, partition.PartitionID(1))
	if err != nil {
		h.t.Fatalf("seed=%d step=%d OpenPartition after crash: %v", h.seed, h.step, err)
	}
	h.memPart = part
	h.openStore(openWithSingleCutFlag)
}

func (h *pipelineFuzzHarness) replayWALOp(ctx context.Context, op fuzzWALOp) {
	h.t.Helper()
	switch op.kind {
	case walOpPut:
		entry := SpillEntry{
			QueueID:    op.queueID,
			AtMS:       op.atMS,
			ItemKey:    op.itemKey,
			EnqueueSeq: op.enqueueSeq,
			MutSeq:     op.mutSeq,
			WALSeq:     op.walSeq,
			Attempt:    op.attempt,
			Flags:      op.flags,
			EncodedLen: uint32(len(op.payload)),
			GroupID:    op.groupID,
			Payload:    op.payload,
		}
		var err error
		if op.viaSpill {
			err = h.store.Spill(ctx, entry)
		} else {
			_, err = h.store.PutDirectCold(ctx, entry)
		}
		if err != nil {
			h.t.Fatalf("seed=%d step=%d WAL replay put(wal=%d seq=%d): %v", h.seed, h.step, op.walSeq, op.enqueueSeq, err)
		}
	case walOpDelete:
		if err := h.store.DeleteItemWithWALSeq(ctx, op.queueID, op.atMS, op.itemKey, op.enqueueSeq, op.walSeq); err != nil {
			h.t.Fatalf("seed=%d step=%d WAL replay delete(wal=%d seq=%d): %v", h.seed, h.step, op.walSeq, op.enqueueSeq, err)
		}
	case walOpDeleteUpToSeq:
		if err := h.store.DeleteExactItemsUpToSeq(ctx, op.queueID, op.itemKey, op.maxEnqueueSeq); err != nil {
			h.t.Fatalf("seed=%d step=%d WAL replay deleteUpToSeq(wal=%d maxSeq=%d): %v", h.seed, h.step, op.walSeq, op.maxEnqueueSeq, err)
		}
	case walOpCancelGroup:
		if err := h.store.CancelGroup(ctx, op.queueID, op.groupID, op.maxCancelSeq); err != nil {
			h.t.Fatalf("seed=%d step=%d WAL replay cancelGroup(wal=%d g=%x): %v", h.seed, h.step, op.walSeq, op.groupID[:4], err)
		}
	case walOpBulkCancel:
		if err := h.store.BulkCancel(ctx, op.queueID, op.maxCancelSeq); err != nil {
			h.t.Fatalf("seed=%d step=%d WAL replay bulkCancel(wal=%d q=%d): %v", h.seed, h.step, op.walSeq, op.queueID, err)
		}
	case walOpBulkCancelWindow:
		if err := h.store.BulkCancelWindow(ctx, op.queueID, op.winStartMS, op.winEndMS, op.maxCancelSeq); err != nil {
			h.t.Fatalf("seed=%d step=%d WAL replay bulkCancelWindow(wal=%d q=%d): %v", h.seed, h.step, op.walSeq, op.queueID, err)
		}
	}
}

func (h *pipelineFuzzHarness) opPowerLossCrash(ctx context.Context) {
	reclaimFloor := h.store.WALReclaimFloor()
	h.logf("opPowerLossCrash mode=%d singleCut=%v reclaimFloor=%d ckptSeq=%d hasCkpt=%v pendingCommit=%v",
		h.crashMode, h.singleCut, reclaimFloor, h.ckptSeq, h.hasCkpt, h.pendingCutPendingCommit)

	if !h.singleCut {
		h.crashAndReopenRaw(false)
		// Verify raw storage invariants IMMEDIATELY on pre-replay reopened store!
		h.assertRawStorageInvariantsOnly("pre-replay-reopen")
		if reclaimFloor > 0 {
			for _, op := range h.walLog {
				if op.walSeq >= reclaimFloor {
					h.replayWALOp(ctx, op)
				}
			}
		}
		return
	}

	// Single-Cut recovery sequence:
	// Randomly toggle Config.SingleCut=false vs true at Open (testing SC-P0-2!).
	openFlag := h.rng.IntN(2) == 0
	h.crashAndReopenRaw(openFlag)
	h.assertRawStorageInvariantsOnly("single-cut-pre-purge-reopen")

	h.store.EnableSingleCut(h.ckptSeq)
	if err := h.store.PurgeAboveSeq(ctx, h.ckptSeq); err != nil {
		h.t.Fatalf("seed=%d step=%d PurgeAboveSeq(%d): %v", h.seed, h.step, h.ckptSeq, err)
	}
	h.assertRawStorageInvariantsOnly("single-cut-post-purge")

	// With 40% probability, inject a DOUBLE CRASH strictly between PurgeAboveSeq
	// and CommitCheckpointCut!
	if h.rng.IntN(10) < 4 {
		h.logf("opPowerLossDoubleCrashBetweenPurgeAndCommit ckptSeq=%d", h.ckptSeq)
		h.crashAndReopenRaw(h.rng.IntN(2) == 0)
		h.assertRawStorageInvariantsOnly("single-cut-double-crash-reopen")
		h.store.EnableSingleCut(h.ckptSeq)
		if err := h.store.PurgeAboveSeq(ctx, h.ckptSeq); err != nil {
			h.t.Fatalf("seed=%d step=%d PurgeAboveSeq(%d) #2: %v", h.seed, h.step, h.ckptSeq, err)
		}
	}

	if h.hasCkpt {
		if err := h.store.CommitCheckpointCut(ctx, h.ckptCut); err != nil {
			h.t.Fatalf("seed=%d step=%d recovery CommitCheckpointCut(%d): %v", h.seed, h.step, h.ckptCut.CutSeq, err)
		}
		h.store.SetCancelPruneCutoff(h.ckptSeq)
	}
	h.pendingCutPendingCommit = false
	h.assertRawStorageInvariantsOnly("single-cut-post-commit-before-wal")

	// Replay WAL ops strictly above ckptSeq!
	for _, op := range h.walLog {
		if op.walSeq > h.ckptSeq {
			h.replayWALOp(ctx, op)
		}
	}
}

// assertRawStorageInvariantsOnly verifies raw Pebble 0x79 <-> 0x7B <-> 0x7A
// bijection, physical segment existence, manifests/dbQueueCount/dbGroupCount/backlog
// parity, and payload readability for raw Pebble rows WITHOUT flushing SpillPool.
func (h *pipelineFuzzHarness) assertRawStorageInvariantsOnly(where string) {
	h.t.Helper()
	assertRawColdstoreBijectionAndAccounting(h.t, h.store, h.clog, fmt.Sprintf("seed=%d step=%d %s", h.seed, h.step, where))
}

func assertRawColdstoreBijectionAndAccounting(t *testing.T, s *Store, clog *coldlog.Store, where string) {
	t.Helper()
	orders, eligs, exacts := scanRawColdFamilies(t, s)
	groups := make(map[groupKey]struct{})
	gLow, gUp := familyBounds(FamilyGroup)
	if err := s.scanRange(gLow, gUp, func(k, _ []byte) error {
		gid, qID, ik, seq, err := DecodeGroupItemKey(k)
		if err != nil {
			return err
		}
		groups[groupKey{groupID: gid, queueID: qID, itemKey: ik, enqueueSeq: seq}] = struct{}{}
		return nil
	}); err != nil {
		t.Fatalf("%s: scan FamilyGroup: %v", where, err)
	}

	// Collect present coldlog segment IDs.
	presentSegs := make(map[uint64]coldlog.SegmentInfo)
	for _, seg := range clog.ListSegments() {
		presentSegs[seg.SegmentID] = seg
	}

	// 1. Every 0x79 Order row MUST have an exact matching 0x7B ExactItem row.
	eligFromOrders := make(map[eligKey]uint32)
	for okKey, ov := range orders {
		eligFromOrders[eligKey{atMS: okKey.atMS, queueID: okKey.queueID}]++
		ek := exactKey{queueID: okKey.queueID, itemKey: okKey.itemKey, enqueueSeq: ov.EnqueueSeq}
		ev, exists := exacts[ek]
		if !exists {
			t.Fatalf("%s: orphaned 0x79 order key (q=%d atMS=%d seq=%d) missing 0x7B exact row",
				where, okKey.queueID, okKey.atMS, ov.EnqueueSeq)
		}
		if ev.AtMS != okKey.atMS || ev.Attempt != ov.Attempt || ev.Flags != ov.Flags ||
			ev.EncodedLen != ov.EncodedLen || ev.GroupID != ov.GroupID || ev.Ref != ov.Ref {
			t.Fatalf("%s: 0x79 vs 0x7B value mismatch for (q=%d seq=%d): 0x79=%+v 0x7B=%+v",
				where, okKey.queueID, ov.EnqueueSeq, ov, ev)
		}
	}

	// 1b. Strict 0x78 <-> 0x7B bijection across all grouped rows!
	for ek, ev := range exacts {
		if ev.GroupID == ([16]byte{}) {
			continue
		}
		gk := groupKey{groupID: ev.GroupID, queueID: ek.queueID, itemKey: ek.itemKey, enqueueSeq: ek.enqueueSeq}
		if _, ok := groups[gk]; !ok {
			t.Fatalf("%s: missing 0x78 group row for 0x7B exact row (gid=%x q=%d seq=%d)",
				where, ev.GroupID[:4], ek.queueID, ek.enqueueSeq)
		}
	}
	for gk := range groups {
		ek := exactKey{queueID: gk.queueID, itemKey: gk.itemKey, enqueueSeq: gk.enqueueSeq}
		ev, ok := exacts[ek]
		if !ok || ev.GroupID != gk.groupID {
			t.Fatalf("%s: orphan 0x78 group row (gid=%x q=%d seq=%d) missing matching 0x7B (ok=%v evGid=%x)",
				where, gk.groupID[:4], gk.queueID, gk.enqueueSeq, ok, ev.GroupID[:4])
		}
	}

	// 2. 0x7A Eligibility rows MUST match exact counts of 0x79 Order rows 1-to-1!
	if len(eligs) != len(eligFromOrders) {
		t.Fatalf("%s: 0x7A eligibility key count=%d != 0x79 bucket count=%d (eligs=%+v orders=%+v)",
			where, len(eligs), len(eligFromOrders), eligs, eligFromOrders)
	}
	for ek, wantCnt := range eligFromOrders {
		if gotCnt, ok := eligs[ek]; !ok || gotCnt != wantCnt {
			t.Fatalf("%s: 0x7A(%+v) count=%d (ok=%v), want %d from 0x79", where, ek, gotCnt, ok, wantCnt)
		}
	}

	// 3. Every 0x7B ExactItem row MUST have a corresponding 0x79 Order row (either
	// exact match, or shadowed by a strictly higher EnqueueSeq ONLY if lazily canceled),
	// AND its coldlog segment MUST exist on disk!
	type segTotals struct {
		count uint32
		bytes uint64
	}
	wantSegs := make(map[uint64]segTotals)
	wantBacklog := make(map[uint64]int64)
	wantDBQueue := make(map[uint64]int64)

	addCopy := func(qID, segID uint64, encLen uint32) {
		wantBacklog[qID] += int64(encLen)
		if segID != 0 {
			st := wantSegs[segID]
			st.count++
			st.bytes += uint64(encLen)
			wantSegs[segID] = st
		}
	}

	s.metaMu.Lock()
	defer s.metaMu.Unlock()

	for ek, ev := range exacts {
		okKey := orderKey{queueID: ek.queueID, atMS: ev.AtMS, itemKey: ek.itemKey}
		ov, hasOrder := orders[okKey]
		canceledInDB := s.isCanceledMetaLocked(ek.queueID, ev.GroupID, ek.enqueueSeq, ev.Flags)
		if !hasOrder {
			if !canceledInDB {
				t.Fatalf("%s: orphaned non-canceled 0x7B exact row (q=%d seq=%d atMS=%d) missing 0x79 order row",
					where, ek.queueID, ek.enqueueSeq, ev.AtMS)
			}
		} else if ov.EnqueueSeq != ek.enqueueSeq {
			if !(ov.EnqueueSeq > ek.enqueueSeq && canceledInDB) {
				t.Fatalf("%s: non-canceled 0x7B (q=%d seq=%d atMS=%d) mismatched with 0x79 (seq=%d)",
					where, ek.queueID, ek.enqueueSeq, ev.AtMS, ov.EnqueueSeq)
			}
		}
		if ev.Ref.SegmentID != 0 {
			if _, segOK := presentSegs[ev.Ref.SegmentID]; !segOK {
				t.Fatalf("%s: 0x7B (q=%d seq=%d) points at missing coldlog segment %d",
					where, ek.queueID, ek.enqueueSeq, ev.Ref.SegmentID)
			}
		}
		addCopy(ek.queueID, ev.Ref.SegmentID, ev.EncodedLen)
		if ek.queueID != 0 {
			wantDBQueue[ek.queueID]++
		}
	}

	// Include all in-memory tiers: bufferedItems, pendingExact, flushingExact,
	// activeCut.rewrites, and inFlightCut.rewrites.
	for _, it := range s.bufferedItems {
		addCopy(it.QueueID, it.Ref.SegmentID, it.EncodedLen)
	}
	for _, it := range s.pendingExact {
		if it.Ref.SegmentID != 0 {
			if _, segOK := presentSegs[it.Ref.SegmentID]; !segOK {
				t.Fatalf("%s: pendingExact (q=%d seq=%d) points at missing coldlog segment %d",
					where, it.QueueID, it.EnqueueSeq, it.Ref.SegmentID)
			}
		}
		addCopy(it.QueueID, it.Ref.SegmentID, it.EncodedLen)
	}
	for _, it := range s.flushingExact {
		if it.Ref.SegmentID != 0 {
			if _, segOK := presentSegs[it.Ref.SegmentID]; !segOK {
				t.Fatalf("%s: flushingExact (q=%d seq=%d) points at missing coldlog segment %d",
					where, it.QueueID, it.EnqueueSeq, it.Ref.SegmentID)
			}
		}
		addCopy(it.QueueID, it.Ref.SegmentID, it.EncodedLen)
	}
	if s.singleCutEnabled {
		if s.activeCut != nil {
			for _, it := range s.activeCut.rewrites {
				if it.Ref.SegmentID != 0 {
					if _, segOK := presentSegs[it.Ref.SegmentID]; !segOK {
						t.Fatalf("%s: activeCut.rewrites (q=%d seq=%d) points at missing coldlog segment %d",
							where, it.QueueID, it.EnqueueSeq, it.Ref.SegmentID)
					}
				}
				addCopy(it.QueueID, it.Ref.SegmentID, it.EncodedLen)
			}
		}
		if s.inFlightCut != nil {
			for _, it := range s.inFlightCut.rewrites {
				if it.Ref.SegmentID != 0 {
					if _, segOK := presentSegs[it.Ref.SegmentID]; !segOK {
						t.Fatalf("%s: inFlightCut.rewrites (q=%d seq=%d) points at missing coldlog segment %d",
							where, it.QueueID, it.EnqueueSeq, it.Ref.SegmentID)
					}
				}
				addCopy(it.QueueID, it.Ref.SegmentID, it.EncodedLen)
			}
		}
	}

	// 4. Exact manifest LiveCount/LiveBytes parity across every segment!
	for segID, want := range wantSegs {
		m, ok := s.manifests[segID]
		if !ok {
			t.Fatalf("%s: missing manifest for referenced segment %d (want LiveCount=%d LiveBytes=%d)",
				where, segID, want.count, want.bytes)
		}
		if m.LiveCount != want.count || m.LiveBytes != want.bytes {
			t.Fatalf("%s: manifest seg %d LiveCount=%d LiveBytes=%d, want %d and %d",
				where, segID, m.LiveCount, m.LiveBytes, want.count, want.bytes)
		}
	}
	for segID, m := range s.manifests {
		want := wantSegs[segID]
		if m.LiveCount != want.count || m.LiveBytes != want.bytes {
			t.Fatalf("%s: manifest seg %d LiveCount=%d LiveBytes=%d, want %d and %d",
				where, segID, m.LiveCount, m.LiveBytes, want.count, want.bytes)
		}
	}

	// 5. Exact dbQueueCount and queueBacklogBytes parity!
	if !mapsEqualInt64(s.dbQueueCount, wantDBQueue) {
		t.Fatalf("%s: dbQueueCount=%v, want %v", where, s.dbQueueCount, wantDBQueue)
	}
	if !mapsEqualInt64(s.queueBacklogBytes, wantBacklog) {
		t.Fatalf("%s: queueBacklogBytes=%v, want %v", where, s.queueBacklogBytes, wantBacklog)
	}

	// 6. Zero GC count mismatches!
	if mm := s.statsGCCountMismatches.Load(); mm != 0 {
		t.Fatalf("%s: GCCountMismatches=%d, want 0", where, mm)
	}
}

func mapsEqualInt64(a, b map[uint64]int64) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

// assertColdstorePipelineInvariants checks ALL 6 per-step invariants against the
// ground-truth oracle and raw Pebble/coldlog state.
// When fullReadCheck is false, avoids flushing SpillPool (so bufferedItems stay
// buffered into the next step), while still checking raw Pebble bijection,
// accounting, HasItem bloom zero-false-negatives, LookupExactItemUnfiltered,
// ScanDueEligibilityAfter, and WALReclaimFloor.
func (h *pipelineFuzzHarness) assertColdstorePipelineInvariants(ctx context.Context, where string, fullReadCheck bool) {
	h.t.Helper()
	tag := fmt.Sprintf("seed=%d step=%d %s", h.seed, h.step, where)

	// 1. Raw Pebble 0x79 <-> 0x7B <-> 0x7A bijection + manifest/DB-count/backlog parity.
	assertRawColdstoreBijectionAndAccounting(h.t, h.store, h.clog, tag)

	// 2. HasItem (coldItemBloom) MUST return true for EVERY live item in the oracle!
	for _, it := range h.oracle.live {
		if !h.store.HasItem(it.queueID, it.itemKey) {
			h.t.Fatalf("%s: coldItemBloom FALSE NEGATIVE for live item (q=%d seq=%d atMS=%d)",
				tag, it.queueID, it.enqueueSeq, it.atMS)
		}
	}

	// 3. ScanDueEligibilityAfter pagination + consistency with ScanDueOrder / raw Pebble.
	fullElig, err := h.store.ScanDueEligibility(ctx, math.MaxInt64, 10_000)
	if err != nil {
		h.t.Fatalf("%s: ScanDueEligibility: %v", tag, err)
	}
	var pagedElig []EligibilityEntry
	var afterAtMS int64
	var afterQID uint64
	hasCursor := false
	for {
		page, perr := h.store.ScanDueEligibilityAfter(ctx, afterAtMS, afterQID, hasCursor, math.MaxInt64, 2)
		if perr != nil {
			h.t.Fatalf("%s: ScanDueEligibilityAfter: %v", tag, perr)
		}
		if len(page) == 0 {
			break
		}
		pagedElig = append(pagedElig, page...)
		last := page[len(page)-1]
		afterAtMS = last.AtMS
		afterQID = last.QueueID
		hasCursor = true
		if len(pagedElig) > len(fullElig)+10 {
			h.t.Fatalf("%s: ScanDueEligibilityAfter pagination did not terminate", tag)
		}
	}
	if !slices.Equal(pagedElig, fullElig) {
		h.t.Fatalf("%s: paginated ScanDueEligibilityAfter=%+v != unpaginated=%+v", tag, pagedElig, fullElig)
	}
	eligMap := make(map[eligKey]uint32, len(fullElig))
	for i, e := range fullElig {
		if e.Count == 0 {
			h.t.Fatalf("%s: ScanDueEligibility returned zero count entry: %+v", tag, e)
		}
		if i > 0 && compareElig(fullElig[i-1], e) >= 0 {
			h.t.Fatalf("%s: ScanDueEligibility not strictly ascending at %d: %+v >= %+v", tag, i, fullElig[i-1], e)
		}
		eligMap[eligKey{atMS: e.AtMS, queueID: e.QueueID}] = e.Count
	}

	// Verify every live bucket in the oracle is covered by ScanDueEligibilityAfter
	// with Count >= liveCount (and exact == liveCount when no unswept lazy-canceled
	// Pebble 0x79 row or colliding in-memory shadow sits in that bucket).
	liveBucketCounts := make(map[eligKey]uint32)
	for _, qID := range h.queueIDs {
		for _, it := range h.oracle.liveForQueueSorted(qID, math.MaxInt64) {
			liveBucketCounts[eligKey{atMS: it.atMS, queueID: it.queueID}]++
		}
	}
	for bk, liveCnt := range liveBucketCounts {
		gotCnt, ok := eligMap[bk]
		if !ok || gotCnt < liveCnt {
			h.t.Fatalf("%s: ScanDueEligibility under-counted bucket %+v: got=%d (ok=%v), want >= %d",
				tag, bk, gotCnt, ok, liveCnt)
		}
	}
	h.assertExactEligibilityParity(tag, eligMap)

	// 4. WALReclaimFloor sanity: must never exceed nextSeq.
	if floor := h.store.WALReclaimFloor(); floor > h.nextSeq {
		h.t.Fatalf("%s: WALReclaimFloor=%d > nextSeq=%d", tag, floor, h.nextSeq)
	}

	if !fullReadCheck {
		// Non-flushing exact check via LookupExactItemUnfiltered for every live item.
		for _, it := range h.oracle.live {
			got, ok, lerr := h.store.LookupExactItemUnfiltered(ctx, it.queueID, it.itemKey, it.enqueueSeq)
			if lerr != nil || !ok {
				h.t.Fatalf("%s: LookupExactItemUnfiltered missing live item (q=%d seq=%d): ok=%v err=%v",
					tag, it.queueID, it.enqueueSeq, ok, lerr)
			}
			if got.AtMS != it.atMS || got.GroupID != it.groupID || got.Flags != it.flags {
				h.t.Fatalf("%s: LookupExactItemUnfiltered mismatch for (q=%d seq=%d): got=%+v want=%+v",
					tag, it.queueID, it.enqueueSeq, got, it)
			}
		}
		return
	}

	// 5. Full ScanDueOrder across ALL queues (exact 1-to-1 match in (AtMS, ItemKey) order!)
	//    + ReadPayloadBatch with CRC & exact byte-for-byte payload match for EVERY live item!
	var (
		allRefs      []coldlog.PayloadRef
		wantPayloads [][]byte
		refDesc      []string
	)
	for _, qID := range h.queueIDs {
		got, serr := h.store.ScanDueOrder(ctx, qID, math.MaxInt64, 4096)
		if serr != nil {
			h.t.Fatalf("%s: ScanDueOrder(q=%d): %v", tag, qID, serr)
		}
		want := h.oracle.liveForQueueSorted(qID, math.MaxInt64)
		if len(got) != len(want) {
			var wantSummary []string
			for _, w := range want {
				wantSummary = append(wantSummary, fmt.Sprintf("{q=%d at=%d seq=%d g=%x flags=%#x len=%d}", w.queueID, w.atMS, w.enqueueSeq, w.groupID[:4], w.flags, len(w.payload)))
			}
			h.t.Fatalf("%s: ScanDueOrder(q=%d) len=%d, want %d\ngot=%+v\nwant=%v",
				tag, qID, len(got), len(want), got, wantSummary)
		}
		for i := range want {
			g, w := got[i], want[i]
			if g.QueueID != w.queueID || g.AtMS != w.atMS || g.ItemKey != w.itemKey ||
				g.EnqueueSeq != w.enqueueSeq || g.GroupID != w.groupID ||
				g.Flags != w.flags || g.Attempt != w.attempt || g.EncodedLen != uint32(len(w.payload)) {
				h.t.Fatalf("%s: ScanDueOrder(q=%d)[%d] mismatch:\ngot =%+v\nwant=%+v", tag, qID, i, g, w)
			}
			if g.Ref.SegmentID == 0 {
				h.t.Fatalf("%s: ScanDueOrder(q=%d)[%d] returned zero SegmentID ref", tag, qID, i)
			}
			allRefs = append(allRefs, g.Ref)
			wantPayloads = append(wantPayloads, w.payload)
			refDesc = append(refDesc, fmt.Sprintf("q=%d seq=%d seg=%d off=%d", g.QueueID, g.EnqueueSeq, g.Ref.SegmentID, g.Ref.Offset))
		}
	}

	// 6. LookupExactItem & LookupByItemKey parity for ALL (queueID, itemKey) pairs!
	for _, qID := range h.queueIDs {
		for _, ik := range h.itemKeys {
			want, hasWant := h.oracle.latestByItemKey(qID, ik)
			gotByKey, okByKey, err := h.store.LookupByItemKey(ctx, qID, ik)
			if err != nil {
				h.t.Fatalf("%s: LookupByItemKey(q=%d): %v", tag, qID, err)
			}
			if okByKey != hasWant {
				h.t.Fatalf("%s: LookupByItemKey(q=%d) ok=%v, want %v (got=%+v want=%+v)", tag, qID, okByKey, hasWant, gotByKey, want)
			}
			if hasWant {
				if gotByKey.AtMS != want.atMS || gotByKey.EnqueueSeq != want.enqueueSeq || gotByKey.Flags != want.flags {
					h.t.Fatalf("%s: LookupByItemKey mismatch: got=%+v want=%+v", tag, gotByKey, want)
				}
				gotExact, okExact, err := h.store.LookupExactItem(ctx, qID, ik, want.enqueueSeq)
				if err != nil || !okExact {
					h.t.Fatalf("%s: LookupExactItem(q=%d seq=%d): ok=%v err=%v", tag, qID, want.enqueueSeq, okExact, err)
				}
				if gotExact.AtMS != want.atMS || gotExact.Ref != gotByKey.Ref {
					h.t.Fatalf("%s: LookupExactItem vs LookupByItemKey mismatch: exact=%+v byKey=%+v", tag, gotExact, gotByKey)
				}
			}
		}
	}

	// 7. ReadPayloadBatch for EVERY live item: verify CRC + exact payload bytes!
	if len(allRefs) > 0 {
		lease, rerr := h.store.ReadPayloadBatch(ctx, 1, allRefs)
		if rerr != nil {
			h.t.Fatalf("%s: ReadPayloadBatch(n=%d) failed: %v", tag, len(allRefs), rerr)
		}
		if lease.Len() != len(allRefs) {
			lease.Release()
			h.t.Fatalf("%s: ReadPayloadBatch len=%d, want %d", tag, lease.Len(), len(allRefs))
		}
		for i := range allRefs {
			gotBody := lease.Payload(i)
			if !bytes.Equal(gotBody, wantPayloads[i]) {
				lease.Release()
				h.t.Fatalf("%s: ReadPayloadBatch payload mismatch at %s (got len=%d want len=%d)",
					tag, refDesc[i], len(gotBody), len(wantPayloads[i]))
			}
		}
		lease.Release()
	}

	// Re-check raw accounting after ScanDueOrder (which may have flushed SpillPool).
	assertRawColdstoreBijectionAndAccounting(h.t, h.store, h.clog, tag+"-post-read")
}

// assertExactEligibilityParity computes the exact expected ScanDueEligibilityAfter
// counts from Pebble 0x79/0x7A + in-memory tiers and verifies 1-to-1 equality.
func (h *pipelineFuzzHarness) assertExactEligibilityParity(tag string, gotElig map[eligKey]uint32) {
	h.t.Helper()
	orders, rawEligs, _ := scanRawColdFamilies(h.t, h.store)

	// Reconstruct raw 0x7A maxSeq per bucket.
	rawMaxSeq := make(map[eligKey]uint64, len(rawEligs))
	low, up := familyBounds(FamilyEligibility)
	if err := h.store.scanRange(low, up, func(k, v []byte) error {
		atMS, qID, err := DecodeEligibilityKey(k)
		if err != nil {
			return err
		}
		_, _, maxSeq, err := DecodeEligibilityVal(v)
		if err != nil {
			return err
		}
		rawMaxSeq[eligKey{atMS: atMS, queueID: qID}] = maxSeq
		return nil
	}); err != nil {
		h.t.Fatalf("%s: scan 0x7A for maxSeq: %v", tag, err)
	}

	wantElig := make(map[eligKey]uint32)

	h.store.metaMu.Lock()
	bulkSnap := make(map[uint64]uint64, len(h.store.bulkCancels))
	for q, seq := range h.store.bulkCancels {
		bulkSnap[q] = seq
	}
	if h.store.singleCutEnabled {
		if h.store.inFlightCut != nil {
			for q, seq := range h.store.inFlightCut.bulkCancels {
				if seq > bulkSnap[q] {
					bulkSnap[q] = seq
				}
			}
		}
		if h.store.activeCut != nil {
			for q, seq := range h.store.activeCut.bulkCancels {
				if seq > bulkSnap[q] {
					bulkSnap[q] = seq
				}
			}
		}
	}

	// 1. In-memory live items deduplicated by orderKey.
	memByOrder := make(map[orderKey]*ColdItem)
	addMem := func(it *ColdItem, layer int) {
		if h.store.isEffectiveCanceledMetaLocked(it.QueueID, it.GroupID, it.EnqueueSeq, it.Flags) {
			return
		}
		ek := exactKey{queueID: it.QueueID, itemKey: it.ItemKey, enqueueSeq: it.EnqueueSeq}
		if layer == 0 && h.store.isBaseItemMaskedMetaLocked(ek) {
			return
		}
		if layer == 1 && h.store.isInFlightItemMaskedMetaLocked(ek) {
			return
		}
		okKey := orderKey{queueID: it.QueueID, atMS: it.AtMS, itemKey: it.ItemKey}
		if prev, exists := memByOrder[okKey]; !exists || it.EnqueueSeq >= prev.EnqueueSeq {
			memByOrder[okKey] = it
		}
	}
	for _, it := range h.store.flushingExact {
		addMem(it, 0)
	}
	for _, it := range h.store.pendingExact {
		addMem(it, 0)
	}
	for _, it := range h.store.bufferedItems {
		addMem(it, 0)
	}
	if h.store.singleCutEnabled {
		if h.store.inFlightCut != nil {
			for _, it := range h.store.inFlightCut.rewrites {
				addMem(it, 1)
			}
		}
		if h.store.activeCut != nil {
			for _, it := range h.store.activeCut.rewrites {
				addMem(it, 2)
			}
		}
	}
	h.store.metaMu.Unlock()

	for _, it := range memByOrder {
		wantElig[eligKey{atMS: it.AtMS, queueID: it.QueueID}]++
	}

	// 2. DB 0x7A buckets minus BulkCancel & Single-Cut deferred deletes.
	for el, cnt := range rawEligs {
		if cnt == 0 {
			continue
		}
		if bSeq, ok := bulkSnap[el.queueID]; ok && rawMaxSeq[el] <= bSeq {
			continue
		}
		if h.store.singleCutEnabled {
			if dels := h.store.snapshotOverlayDeletesForElig(el); len(dels) > 0 {
				var sub uint32
				for _, dp := range dels {
					if ov, ok := orders[dp.key]; ok && dp.matches(ov.EnqueueSeq) {
						sub++
					}
				}
				if sub >= cnt {
					continue
				}
				cnt -= sub
			}
		}
		wantElig[el] += cnt
	}

	if len(gotElig) != len(wantElig) {
		h.t.Fatalf("%s: ScanDueEligibilityAfter buckets=%+v, want %+v", tag, gotElig, wantElig)
	}
	for el, w := range wantElig {
		if g, ok := gotElig[el]; !ok || g != w {
			h.t.Fatalf("%s: ScanDueEligibilityAfter[%+v]=%d (ok=%v), want %d", tag, el, g, ok, w)
		}
	}
}

func (h *pipelineFuzzHarness) drainAndAssertBaseline(ctx context.Context) {
	h.t.Helper()
	tag := fmt.Sprintf("seed=%d post-drain", h.seed)

	// 1. Delete all remaining live items (using TryDeleteIndexedBatch + DeleteItemWithWALSeq).
	remaining := h.oracle.allLiveSorted()
	for len(remaining) > 0 {
		chunkN := min(len(remaining), 4)
		chunk := remaining[:chunkN]
		remaining = remaining[chunkN:]
		if chunkN >= 2 {
			batch := make([]ColdItem, chunkN)
			for i, it := range chunk {
				batch[i] = ColdItem{
					QueueID:    it.queueID,
					AtMS:       it.atMS,
					ItemKey:    it.itemKey,
					EnqueueSeq: it.enqueueSeq,
					Attempt:    it.attempt,
					Flags:      it.flags,
					EncodedLen: uint32(len(it.payload)),
					GroupID:    it.groupID,
				}
			}
			walSeq := h.allocSeq()
			ok, err := h.store.TryDeleteIndexedBatch(ctx, batch, walSeq, nil)
			if err != nil {
				h.t.Fatalf("%s: drain TryDeleteIndexedBatch: %v", tag, err)
			}
			if ok {
				for _, it := range chunk {
					h.oracle.applyDelete(it.queueID, it.itemKey, it.enqueueSeq)
				}
				continue
			}
		}
		for _, it := range chunk {
			h.execDelete(ctx, it.queueID, it.atMS, it.itemKey, it.enqueueSeq, h.allocSeq())
		}
	}

	// 2. If SingleCut, commit any inFlightCut + capture & commit final drain cut!
	if h.singleCut {
		if h.pendingCutPendingCommit {
			if err := h.store.CommitCheckpointCut(ctx, h.ckptCut); err != nil {
				h.t.Fatalf("%s: drain CommitCheckpointCut(pending): %v", tag, err)
			}
			h.pendingCutPendingCommit = false
		}
		if h.store.HasInFlightCut() {
			h.store.AbortCheckpointCut()
		}
		if err := h.store.FlushAndSync(ctx); err != nil {
			h.t.Fatalf("%s: drain FlushAndSync: %v", tag, err)
		}
		if _, err := h.store.FlushPendingSST(ctx); err != nil {
			h.t.Fatalf("%s: drain FlushPendingSST: %v", tag, err)
		}
		cutSeq := h.allocSeq()
		cut, err := h.store.BeginCheckpointCut(cutSeq)
		if err != nil {
			h.t.Fatalf("%s: drain BeginCheckpointCut: %v", tag, err)
		}
		if err := h.store.CommitCheckpointCut(ctx, cut); err != nil {
			h.t.Fatalf("%s: drain CommitCheckpointCut: %v", tag, err)
		}
		h.ckptSeq = cutSeq
		h.ckptCut = cut
		h.hasCkpt = true
		h.store.SetCancelPruneCutoff(h.ckptSeq)
	}

	// 3. Flush + seal + run production RunMaintenanceGC ticks (both DeferFlush modes).
	if err := h.store.FlushAndSeal(ctx); err != nil {
		h.t.Fatalf("%s: drain FlushAndSeal: %v", tag, err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		h.t.Fatalf("%s: drain FlushPendingSST: %v", tag, err)
	}
	if err := h.store.FlushIndex(ctx); err != nil {
		h.t.Fatalf("%s: drain FlushIndex: %v", tag, err)
	}

	for tick := range 16 {
		h.clk.Advance(61 * time.Second)
		deferFlush := tick%2 == 0
		if _, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{
			RelocateLiveRatio:     0.99,
			RelocateIdleAge:       time.Second,
			MaxRelocateSegments:   8,
			SealIdleAge:           time.Second,
			BloomRebuildThreshold: 1,
			DeferFlush:            deferFlush,
		}); err != nil {
			h.t.Fatalf("%s: drain RunMaintenanceGC(tick=%d defer=%v): %v", tag, tick, deferFlush, err)
		}
		if deferFlush {
			if _, err := h.store.FinalizeRecycledSegments(ctx); err != nil {
				h.t.Fatalf("%s: drain FinalizeRecycledSegments(tick=%d): %v", tag, tick, err)
			}
		}
		if h.store.DiskStats().TotalSegmentBytes == 0 && len(h.clog.ListSegments()) == 0 {
			break
		}
	}
	// One final GC tick + FlushIndex to ensure obsolete cancel tombstones, remaps,
	// scanHeadFloor, and idle SpillPool chunks are completely cleaned and durable.
	h.clk.Advance(61 * time.Second)
	if _, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{
		RelocateLiveRatio:     0.99,
		RelocateIdleAge:       time.Second,
		MaxRelocateSegments:   8,
		SealIdleAge:           time.Second,
		BloomRebuildThreshold: 1,
		DeferFlush:            false,
	}); err != nil {
		h.t.Fatalf("%s: final RunMaintenanceGC: %v", tag, err)
	}
	if err := h.store.FlushIndex(ctx); err != nil {
		h.t.Fatalf("%s: final FlushIndex: %v", tag, err)
	}

	// 4. Assert strict post-drain resource-return baseline!
	assertPostDrainBaseline(h.t, ctx, h.store, h.clog, h.queueIDs, tag)
}

func assertPostDrainBaseline(t *testing.T, ctx context.Context, s *Store, clog *coldlog.Store, queueIDs []uint64, tag string) {
	t.Helper()

	orders, eligs, exacts := scanRawColdFamilies(t, s)
	groupN := 0
	gLow, gUp := familyBounds(FamilyGroup)
	if err := s.scanRange(gLow, gUp, func(_, _ []byte) error {
		groupN++
		return nil
	}); err != nil {
		t.Fatalf("%s: scan 0x78: %v", tag, err)
	}
	if groupN != 0 || len(orders) != 0 || len(eligs) != 0 || len(exacts) != 0 {
		t.Fatalf("%s: raw Pebble data families not empty: 0x78=%d 0x79=%d 0x7A=%d 0x7B=%d", tag, groupN, len(orders), len(eligs), len(exacts))
	}

	// Verify 0 raw 0x7C|0x01 manifests, 0x7C|0x02 group cancels, 0x7C|0x03 bulk cancels, and 0x7C|0x05 windowed bulk cancels!
	for _, sub := range []struct {
		name string
		code byte
	}{
		{"SegmentManifest", MetaSubtypeSegmentManifest},
		{"GroupCancel", MetaSubtypeGroupCancel},
		{"BulkCancel", MetaSubtypeBulkCancel},
		{"WindowedBulkCancel", MetaSubtypeWindowedBulkCancel},
	} {
		cnt := 0
		low, up := metaSubtypeBounds(sub.code)
		if err := s.scanRange(low, up, func(_, _ []byte) error {
			cnt++
			return nil
		}); err != nil {
			t.Fatalf("%s: scan 0x7C|%#x: %v", tag, sub.code, err)
		}
		if cnt != 0 {
			t.Fatalf("%s: leaked raw 0x7C|%s keys: count=%d", tag, sub.name, cnt)
		}
	}

	if segs := clog.ListSegments(); len(segs) != 0 {
		t.Fatalf("%s: leaked coldlog segments=%d (%+v)", tag, len(segs), segs)
	}
	if ds := s.DiskStats(); ds.TotalSegmentBytes != 0 || ds.ActiveSegments != 0 || ds.SealedSegments != 0 {
		t.Fatalf("%s: DiskStats not at baseline: %+v", tag, ds)
	}
	if floor := s.WALReclaimFloor(); floor != 0 {
		t.Fatalf("%s: WALReclaimFloor=%d, want 0", tag, floor)
	}
	if pcs := s.PendingCutSize(); pcs != 0 {
		t.Fatalf("%s: PendingCutSize=%d, want 0", tag, pcs)
	}
	if s.HasInFlightCut() {
		t.Fatalf("%s: HasInFlightCut=true after drain", tag)
	}
	st := s.Stats()
	if st.SpillPoolInUseBytes != 0 || st.SpillPoolCachedBytes != 0 {
		t.Fatalf("%s: SpillPool not at baseline: inUse=%d cached=%d", tag, st.SpillPoolInUseBytes, st.SpillPoolCachedBytes)
	}
	if st.GCCountMismatches != 0 {
		t.Fatalf("%s: GCCountMismatches=%d, want 0", tag, st.GCCountMismatches)
	}

	// Verify logical scans return 0 items.
	for _, qID := range queueIDs {
		if got, err := s.ScanDueOrder(ctx, qID, math.MaxInt64, 100); err != nil || len(got) != 0 {
			t.Fatalf("%s: ScanDueOrder(q=%d) after drain: len=%d err=%v", tag, qID, len(got), err)
		}
	}
	if got, err := s.ScanDueEligibility(ctx, math.MaxInt64, 100); err != nil || len(got) != 0 {
		t.Fatalf("%s: ScanDueEligibility after drain: len=%d err=%v", tag, len(got), err)
	}

	// Verify zero leaked internal maps/trackers!
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	if len(s.manifests) != 0 || len(s.dirtyManifests) != 0 ||
		len(s.pendingExact) != 0 || len(s.pendingByQueue) != 0 || len(s.pendingByGroup) != 0 || len(s.pendingByItem) != 0 ||
		len(s.pendingCountByQueue) != 0 || len(s.pendingSegCounts) != 0 ||
		len(s.bufferedItems) != 0 || len(s.bufferedByQueue) != 0 || len(s.bufferedByGroup) != 0 || len(s.bufferedByItem) != 0 ||
		len(s.bufferedCountByItem) != 0 || len(s.bufferedCountByQueue) != 0 || len(s.bufferedOrderDups) != 0 ||
		len(s.flushingExact) != 0 || len(s.flushingByQueue) != 0 || len(s.flushingByGroup) != 0 || len(s.flushingByItem) != 0 ||
		len(s.flushingCountByQueue) != 0 || len(s.flushingSegCounts) != 0 ||
		len(s.queueBacklogBytes) != 0 || len(s.dbQueueCount) != 0 ||
		len(s.groupCancels) != 0 || len(s.bulkCancels) != 0 || len(s.windowedBulkCancels) != 0 ||
		len(s.sweptWindowedBulkSeq) != 0 || len(s.windowedBulkCursor) != 0 ||
		len(s.relocRemap) != 0 || s.relocRemapEntries != 0 ||
		len(s.scanHeadFloor) != 0 || len(s.pendingDeferredRecycles) != 0 ||
		len(s.segGroupFilter) != 0 || len(s.segQueueFilter) != 0 ||
		len(s.inFlightDeleted) != 0 || len(s.inFlightReputGen) != 0 || len(s.inFlightIngestedGen) != 0 {
		t.Fatalf("%s: leaked internal maps after drain: manifests=%d dirty=%d pend=%d buf=%d flush=%d backlog=%d dbQ=%d gC=%d bC=%d wbC=%d remap=%d floor=%d defRec=%d",
			tag, len(s.manifests), len(s.dirtyManifests), len(s.pendingExact), len(s.bufferedItems),
			len(s.flushingExact), len(s.queueBacklogBytes), len(s.dbQueueCount),
			len(s.groupCancels), len(s.bulkCancels), len(s.windowedBulkCancels), len(s.relocRemap), len(s.scanHeadFloor),
			len(s.pendingDeferredRecycles))
	}
}

func envIntOrDefault(name string, def int) int {
	raw := os.Getenv(name)
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 {
		return def
	}
	return v
}

func TestColdstore4TierPipelineCrashFuzzer(t *testing.T) {
	numSeeds := envIntOrDefault("COLDSTORE_FUZZ_SEEDS", 16)
	numSteps := envIntOrDefault("COLDSTORE_FUZZ_STEPS", 120)
	trace := os.Getenv("COLDSTORE_FUZZ_TRACE") == "1"

	ctx := context.Background()

	for seedIdx := range numSeeds {
		seed := uint64(seedIdx + 1)
		singleCut := seedIdx%2 == 1
		crashMode := sim.PowerLossDropAll
		if (seedIdx/2)%2 == 1 {
			crashMode = sim.PowerLossReorderSubset
		}

		name := fmt.Sprintf("seed=%d/singleCut=%v/reorder=%v", seed, singleCut, crashMode == sim.PowerLossReorderSubset)
		t.Run(name, func(t *testing.T) {
			h := newPipelineFuzzHarness(t, seed, singleCut, crashMode, trace)
			defer h.close()

			for step := range numSteps {
				h.step = step
				roll := h.rng.IntN(100)
				fullReadCheck := true

				if !h.saturatedBurstDone && step == numSteps/3 {
					h.opSaturatedWindowedBulkCancel(ctx)
					// Preserve the 2 bufferedItems across the step boundary into the next op/cut!
					fullReadCheck = false
					h.assertColdstorePipelineInvariants(ctx, "post-saturated-winbulk", fullReadCheck)
					continue
				}

				switch {
				case roll < 34:
					if h.opPut(ctx) {
						// Preserve buffered SpillPool items into the next step so deletes,
						// cancels, flushes, and crashes hit Tier 1 (bufferedItems) directly!
						fullReadCheck = false
					}
				case roll < 54:
					h.opDelete(ctx)
				case roll < 63:
					h.opCancel(ctx)
				case roll < 74:
					h.opFlush(ctx)
				case roll < 84:
					h.opGCAndRelocate(ctx)
				case roll < 91 && singleCut:
					h.opSingleCutCheckpoint(ctx)
				case roll < 95:
					h.opScanAndRead(ctx)
				default:
					h.opPowerLossCrash(ctx)
				}

				h.assertColdstorePipelineInvariants(ctx, "post-step", fullReadCheck)
			}

			// Final pre-drain full read check + post-drain resource-return gate.
			h.assertColdstorePipelineInvariants(ctx, "pre-drain", true)
			h.drainAndAssertBaseline(ctx)
		})
	}
}

// =============================================================================
// Part 2: Below-TLA+ 4-Tier Concurrent Pipeline -race / -lockrank / -invariants
// =============================================================================

type raceLiveEntry struct {
	queueID    uint64
	atMS       int64
	itemKey    queue.ItemKey
	enqueueSeq uint64
	groupID    [16]byte
	flags      uint16
	payload    []byte
}

func TestColdstore4TierConcurrentPipelineRace(t *testing.T) {
	for _, singleCut := range []bool{false, true} {
		t.Run(fmt.Sprintf("singleCut=%v", singleCut), func(t *testing.T) {
			runConcurrent4TierPipelineRace(t, singleCut)
		})
	}
}

func runConcurrent4TierPipelineRace(t *testing.T, singleCut bool) {
	t.Helper()
	ctx := context.Background()

	// Use real Pebble (vfs.NewMem) + SimFS + ReadBufferPool so the concurrent stress
	// test exercises real Pebble SST ingest, real QueueComparer, real seekForward
	// iterators in TryDeleteIndexedBatch, and full lockrank DAG!
	h := newTestHarness(t, true, 32<<10, coldlog.ReadBufferPoolConfig{
		MaxNodeBytes: 4 << 20,
	}, func(c *Config) {
		c.SpillChunkBytes = 8 << 10
		c.SpillPoolMaxBytes = 64 << 10
		c.DirectColdLeadMS = 60_000
		c.FutureBucketMS = 60_000
		c.MaxOpenFutureBuckets = 4
		c.MaxOpenHeavyStreams = 2
		c.HeavyPointerThresholdBytes = 16 << 10
		c.MaxSegmentsPerSST = 4
		c.MaxPendingDeltaEntries = 24
		c.DisableAutoSSTFlush = false
		c.BloomBits = 4096
		c.SingleCut = singleCut
	})
	defer h.close()

	const (
		pinnedQueueID  uint64 = 1
		numPinnedItems        = 16
	)
	cancelableGroup := makeTestGroupID(0xAA01)
	uncancelableGroup := makeTestGroupID(0xBB02)
	baseNowMS := h.clk.NowMS()

	var (
		seqAlloc        atomic.Uint64
		maxPublishedSeq atomic.Uint64
		stopCh          = make(chan struct{})
		firstErrMu      sync.Mutex
		firstErr        error
	)
	recordErr := func(err error) {
		if err == nil {
			return
		}
		firstErrMu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		firstErrMu.Unlock()
	}
	bumpPublished := func(seq uint64) {
		for {
			cur := maxPublishedSeq.Load()
			if seq <= cur {
				return
			}
			if maxPublishedSeq.CompareAndSwap(cur, seq) {
				return
			}
		}
	}

	// Seed 16 pinned items on Queue 1 (including half with ItemFlagFinalize in
	// cancelableGroup so concurrent CancelGroup MUST preserve them!).
	// These items are NEVER deleted during the stress phase so readers can assert
	// zero bloom false negatives, zero ErrSegmentNotFound, and exact CRC/bytes!
	type pinnedRecord struct {
		item    raceLiveEntry
		origRef coldlog.PayloadRef
	}
	pinned := make([]pinnedRecord, numPinnedItems)
	for i := range numPinnedItems {
		seq := seqAlloc.Add(1)
		ik := makeTestItemKey(10_000 + uint64(i))
		atMS := baseNowMS + int64(i%4)*1000
		gID := uncancelableGroup
		var flags uint16
		if i%2 == 0 {
			gID = cancelableGroup
			flags = queue.ItemFlagFinalize
		}
		payload := makeTaggedPayload(777, pinnedQueueID, seq, 1, 768+i*64)
		ci, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID:    pinnedQueueID,
			AtMS:       atMS,
			ItemKey:    ik,
			EnqueueSeq: seq,
			MutSeq:     seq,
			WALSeq:     seq,
			Attempt:    1,
			Flags:      flags,
			EncodedLen: uint32(len(payload)),
			GroupID:    gID,
			Payload:    payload,
		})
		if err != nil {
			t.Fatalf("seed pinned[%d]: %v", i, err)
		}
		bumpPublished(seq)
		pinned[i] = pinnedRecord{
			item: raceLiveEntry{
				queueID:    pinnedQueueID,
				atMS:       atMS,
				itemKey:    ik,
				enqueueSeq: seq,
				groupID:    gID,
				flags:      flags,
				payload:    payload,
			},
			origRef: ci.Ref,
		}
	}
	// Seed >256 regular cancelableGroup items on Queue 4 so concurrent BulkCancelWindow
	// exercises BOTH saturated (>256 spillover to 0x7C|0x05 + sweepWindowedBulkCancels)
	// and unsaturated (<=256 inline sweep + bufferedItems/pendingExact pruning) queues!
	const (
		winCancelStartMS int64 = 1_700_043_000_000
		winCancelEndMS   int64 = 1_700_044_000_000
	)
	for i := range 270 {
		seq := seqAlloc.Add(1)
		ik := makeTestItemKey(20_000 + uint64(i))
		atMS := baseNowMS + int64(i%4)*1000
		payload := makeTaggedPayload(888, 4, seq, 1, 512)
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID:    4,
			AtMS:       atMS,
			ItemKey:    ik,
			EnqueueSeq: seq,
			MutSeq:     seq,
			WALSeq:     seq,
			Attempt:    1,
			EncodedLen: uint32(len(payload)),
			GroupID:    cancelableGroup,
			Payload:    payload,
		}); err != nil {
			t.Fatalf("seed saturated q4[%d]: %v", i, err)
		}
		bumpPublished(seq)
	}
	// Flush & seal initial pinned + saturated q4 items so they sit on sealed segments eligible for
	// concurrent RelocateSegment, and capture their pre-relocation refs!
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("initial FlushAndSeal: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("initial FlushPendingSST: %v", err)
	}
	for i := range pinned {
		ci, ok, err := h.store.LookupExactItem(ctx, pinnedQueueID, pinned[i].item.itemKey, pinned[i].item.enqueueSeq)
		if err != nil || !ok {
			t.Fatalf("initial LookupExactItem pinned[%d]: ok=%v err=%v", i, ok, err)
		}
		pinned[i].origRef = ci.Ref
	}
	if singleCut {
		cut, err := h.store.BeginCheckpointCut(maxPublishedSeq.Load())
		if err != nil {
			t.Fatalf("initial BeginCheckpointCut: %v", err)
		}
		if err := h.store.CommitCheckpointCut(ctx, cut); err != nil {
			t.Fatalf("initial CommitCheckpointCut: %v", err)
		}
	}

	// Lock-protected live pool for queues 2, 3, 4 so writers and deleters NEVER
	// overlap Put and Delete on the exact same item simultaneously (honoring the
	// coldstore single-item serialization contract while running all goroutines
	// concurrently at full speed!).
	var (
		liveMu      sync.Mutex
		liveQueue   []raceLiveEntry
		reusableIDs []struct {
			queueID uint64
			atMS    int64
			itemKey queue.ItemKey
		}
		activeKeys = make(map[bufferedItemKey]struct{})
		// Track exact payloads by exactKey for reader CRC/byte verification.
		payloadsMu sync.RWMutex
		payloads   = make(map[exactKey][]byte)
	)
	for _, p := range pinned {
		payloads[exactKey{queueID: p.item.queueID, itemKey: p.item.itemKey, enqueueSeq: p.item.enqueueSeq}] = p.item.payload
	}

	var wg sync.WaitGroup

	// 1 & 2: Two Writer goroutines calling Spill + PutDirectCold + FlushAndSync.
	for wIdx := range 2 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			rng := rand.New(rand.NewPCG(uint64(100+id), uint64(200+id)))
			var keyCounter uint64 = uint64(id+1) * 1_000_000
			for {
				select {
				case <-stopCh:
					return
				default:
				}
				var (
					qID  uint64
					atMS int64
					ik   queue.ItemKey
				)
				// Frequently reuse a previously-deleted (qid, atMS, itemKey) to trigger
				// colliding re-puts concurrently with SST ingest & checkpoint cuts!
				liveMu.Lock()
				if len(reusableIDs) > 0 && rng.IntN(3) == 0 {
					n := len(reusableIDs) - 1
					r := reusableIDs[n]
					reusableIDs = reusableIDs[:n]
					bk := bufferedItemKey{queueID: r.queueID, itemKey: r.itemKey}
					if _, busy := activeKeys[bk]; !busy {
						activeKeys[bk] = struct{}{}
						qID, atMS, ik = r.queueID, r.atMS, r.itemKey
					}
				}
				if qID == 0 {
					qID = uint64(2 + rng.IntN(3)) // queues 2, 3, 4
					keyCounter++
					ik = makeTestItemKey(keyCounter)
					bk := bufferedItemKey{queueID: qID, itemKey: ik}
					activeKeys[bk] = struct{}{}
					if rng.IntN(4) == 0 {
						atMS = h.clk.NowMS() + 180_000 // future bucket
					} else {
						atMS = baseNowMS + int64(rng.IntN(4))*1000
					}
				}
				liveMu.Unlock()

				seq := seqAlloc.Add(1)
				var gID [16]byte
				var flags uint16
				switch rng.IntN(4) {
				case 1:
					gID = cancelableGroup
				case 2:
					gID = uncancelableGroup
				case 3:
					gID = cancelableGroup
					flags = queue.ItemFlagFinalize
				}
				payload := makeTaggedPayload(uint64(id+1), qID, seq, 1, 512+rng.IntN(2048))
				entry := SpillEntry{
					QueueID:    qID,
					AtMS:       atMS,
					ItemKey:    ik,
					EnqueueSeq: seq,
					MutSeq:     seq,
					WALSeq:     seq,
					Attempt:    1,
					Flags:      flags,
					EncodedLen: uint32(len(payload)),
					GroupID:    gID,
					Payload:    payload,
				}

				payloadsMu.Lock()
				payloads[exactKey{queueID: qID, itemKey: ik, enqueueSeq: seq}] = payload
				payloadsMu.Unlock()

				var err error
				if rng.IntN(2) == 0 {
					err = h.store.Spill(ctx, entry)
				} else {
					_, err = h.store.PutDirectCold(ctx, entry)
				}
				if err != nil {
					recordErr(fmt.Errorf("writer %d put(seq=%d): %w", id, seq, err))
					return
				}
				bumpPublished(seq)

				liveMu.Lock()
				liveQueue = append(liveQueue, raceLiveEntry{
					queueID:    qID,
					atMS:       atMS,
					itemKey:    ik,
					enqueueSeq: seq,
					groupID:    gID,
					flags:      flags,
					payload:    payload,
				})
				liveMu.Unlock()

				if rng.IntN(16) == 0 {
					if err := h.store.FlushAndSync(ctx); err != nil {
						recordErr(fmt.Errorf("writer %d FlushAndSync: %w", id, err))
						return
					}
				}
			}
		}(wIdx)
	}

	// 3 & 4: Two Deleter goroutines calling DeleteItemWithWALSeq + TryDeleteIndexedBatch + CancelGroup.
	for dIdx := range 2 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			rng := rand.New(rand.NewPCG(uint64(300+id), uint64(400+id)))
			for {
				select {
				case <-stopCh:
					return
				default:
				}
				if rng.IntN(25) == 0 {
					cSeq := maxPublishedSeq.Load()
					if cSeq > 0 {
						if rng.IntN(2) == 0 {
							if err := h.store.CancelGroup(ctx, 2, cancelableGroup, cSeq); err != nil {
								recordErr(fmt.Errorf("deleter %d CancelGroup: %w", id, err))
								return
							}
						} else {
							// Exercise BulkCancelWindow across queues 1..4 (q=1 verifies finalize
							// & out-of-window pinned survival; q=2,3 unsaturated; q=4 saturated >256).
							targetQ := uint64(1 + rng.IntN(4))
							if err := h.store.BulkCancelWindow(ctx, targetQ, winCancelStartMS, winCancelEndMS, cSeq); err != nil {
								recordErr(fmt.Errorf("deleter %d BulkCancelWindow(q=%d): %w", id, targetQ, err))
								return
							}
						}
					}
					continue
				}

				var chosen []raceLiveEntry
				liveMu.Lock()
				if len(liveQueue) > 0 {
					wantN := 1
					if rng.IntN(2) == 0 && len(liveQueue) >= 2 {
						wantN = min(len(liveQueue), 2+rng.IntN(3))
					}
					chosen = make([]raceLiveEntry, wantN)
					copy(chosen, liveQueue[:wantN])
					liveQueue = liveQueue[wantN:]
				}
				liveMu.Unlock()

				if len(chosen) == 0 {
					time.Sleep(time.Millisecond)
					continue
				}

				walSeq := seqAlloc.Add(1)
				if len(chosen) >= 2 {
					batch := make([]ColdItem, len(chosen))
					for i, it := range chosen {
						batch[i] = ColdItem{
							QueueID:    it.queueID,
							AtMS:       it.atMS,
							ItemKey:    it.itemKey,
							EnqueueSeq: it.enqueueSeq,
							Attempt:    1,
							Flags:      it.flags,
							EncodedLen: uint32(len(it.payload)),
							GroupID:    it.groupID,
						}
					}
					ok, err := h.store.TryDeleteIndexedBatch(ctx, batch, walSeq, nil)
					if err != nil {
						recordErr(fmt.Errorf("deleter %d TryDeleteIndexedBatch: %w", id, err))
						return
					}
					if !ok {
						for _, it := range chosen {
							if err := h.store.DeleteItemWithWALSeq(ctx, it.queueID, it.atMS, it.itemKey, it.enqueueSeq, seqAlloc.Add(1)); err != nil {
								recordErr(fmt.Errorf("deleter %d fallback DeleteItemWithWALSeq: %w", id, err))
								return
							}
						}
					}
				} else {
					it := chosen[0]
					if err := h.store.DeleteItemWithWALSeq(ctx, it.queueID, it.atMS, it.itemKey, it.enqueueSeq, walSeq); err != nil {
						recordErr(fmt.Errorf("deleter %d DeleteItemWithWALSeq: %w", id, err))
						return
					}
				}

				liveMu.Lock()
				for _, it := range chosen {
					delete(activeKeys, bufferedItemKey{queueID: it.queueID, itemKey: it.itemKey})
					if len(reusableIDs) < 64 {
						reusableIDs = append(reusableIDs, struct {
							queueID uint64
							atMS    int64
							itemKey queue.ItemKey
						}{queueID: it.queueID, atMS: it.atMS, itemKey: it.itemKey})
					}
				}
				liveMu.Unlock()
			}
		}(dIdx)
	}

	// 5: Continuous SST Flusher goroutine.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stopCh:
				return
			default:
			}
			if _, err := h.store.FlushPendingSST(ctx); err != nil {
				recordErr(fmt.Errorf("sstFlusher FlushPendingSST: %w", err))
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()

	// 6: Continuous GC / Seal / Relocator goroutine.
	wg.Add(1)
	go func() {
		defer wg.Done()
		rng := rand.New(rand.NewPCG(501, 602))
		for iter := 0; ; iter++ {
			select {
			case <-stopCh:
				return
			default:
			}
			h.clk.Advance(15 * time.Second)
			if iter%3 == 0 {
				if err := h.store.FlushAndSeal(ctx); err != nil {
					recordErr(fmt.Errorf("gc FlushAndSeal: %w", err))
					return
				}
			}
			deferFlush := iter%2 == 0
			if _, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{
				RelocateLiveRatio:     0.99,
				RelocateIdleAge:       time.Second,
				MaxRelocateSegments:   3,
				SealIdleAge:           time.Second,
				BloomRebuildThreshold: 64,
				DeferFlush:            deferFlush,
			}); err != nil {
				recordErr(fmt.Errorf("gc RunMaintenanceGC(defer=%v): %w", deferFlush, err))
				return
			}
			if deferFlush {
				if _, err := h.store.FinalizeRecycledSegments(ctx); err != nil {
					recordErr(fmt.Errorf("gc FinalizeRecycledSegments: %w", err))
					return
				}
			}
			// Direct RelocateSegment on a random sealed segment.
			segs := h.clog.ListSegments()
			if len(segs) > 0 {
				seg := segs[rng.IntN(len(segs))]
				if seg.Sealed && !seg.EligibleGC {
					if _, err := h.store.RelocateSegment(ctx, seg.SegmentID); err != nil {
						if !errors.Is(err, coldlog.ErrSegmentNotFound) &&
							!errors.Is(err, coldlog.ErrSegmentNotSealed) &&
							!errors.Is(err, coldlog.ErrSegmentRelocating) {
							recordErr(fmt.Errorf("gc RelocateSegment(%d): %w", seg.SegmentID, err))
							return
						}
					}
				}
			}
		}
	}()

	// 7: Continuous Bloom Rebuilder goroutine.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stopCh:
				return
			default:
			}
			if err := h.store.RebuildBloom(ctx); err != nil {
				recordErr(fmt.Errorf("bloom RebuildBloom: %w", err))
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()

	// 8 & 9: Two Reader goroutines calling ScanDueOrder + ScanDueEligibilityAfter +
	// LookupExactItem + HasItem + ReadPayloadBatch (asserting exact CRC/bytes &
	// ZERO ErrSegmentNotFound on un-deleted pinned items!).
	for rIdx := range 2 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			rng := rand.New(rand.NewPCG(uint64(700+id), uint64(800+id)))
			for {
				select {
				case <-stopCh:
					return
				default:
				}

				// A. Verify pinned items: HasItem MUST be true, LookupExactItem MUST find,
				// and ReadPayloadBatch MUST succeed with exact CRC/bytes (even with stale pre-reloc refs!).
				p := pinned[rng.IntN(len(pinned))]
				if !h.store.HasItem(p.item.queueID, p.item.itemKey) {
					recordErr(fmt.Errorf("reader %d: bloom FALSE NEGATIVE on pinned item seq=%d", id, p.item.enqueueSeq))
					return
				}
				gotPinned, ok, err := h.store.LookupExactItem(ctx, p.item.queueID, p.item.itemKey, p.item.enqueueSeq)
				if err != nil || !ok {
					recordErr(fmt.Errorf("reader %d: LookupExactItem pinned seq=%d: ok=%v err=%v", id, p.item.enqueueSeq, ok, err))
					return
				}
				// Read BOTH current ref AND original pre-relocation ref!
				refsToRead := []coldlog.PayloadRef{gotPinned.Ref, p.origRef}
				lease, err := h.store.ReadPayloadBatch(ctx, pinnedQueueID, refsToRead)
				if err != nil {
					recordErr(fmt.Errorf("reader %d: ReadPayloadBatch(pinned seq=%d cur=%+v orig=%+v): %w",
						id, p.item.enqueueSeq, gotPinned.Ref, p.origRef, err))
					return
				}
				if !bytes.Equal(lease.Payload(0), p.item.payload) || !bytes.Equal(lease.Payload(1), p.item.payload) {
					lease.Release()
					recordErr(fmt.Errorf("reader %d: pinned seq=%d payload bytes mismatch", id, p.item.enqueueSeq))
					return
				}
				lease.Release()

				// B. Scan pinned queue: MUST return ALL numPinnedItems!
				pinnedItems, err := h.store.ScanDueOrder(ctx, pinnedQueueID, math.MaxInt64, 64)
				if err != nil {
					recordErr(fmt.Errorf("reader %d: ScanDueOrder(pinned): %w", id, err))
					return
				}
				if len(pinnedItems) != numPinnedItems {
					recordErr(fmt.Errorf("reader %d: ScanDueOrder(pinned) len=%d, want %d", id, len(pinnedItems), numPinnedItems))
					return
				}

				// C. Scan actively-mutating queue + ReadPayloadBatch!
				qID := uint64(2 + rng.IntN(3))
				items, err := h.store.ScanDueOrder(ctx, qID, math.MaxInt64, 16)
				if err != nil {
					recordErr(fmt.Errorf("reader %d: ScanDueOrder(q=%d): %w", id, qID, err))
					return
				}
				if len(items) > 0 {
					refs := make([]coldlog.PayloadRef, len(items))
					for i, it := range items {
						refs[i] = it.Ref
					}
					l, rerr := h.store.ReadPayloadBatch(ctx, qID, refs)
					if rerr != nil {
						// Only ErrSegmentNotFound is tolerable on concurrently-deleted items.
						if !errors.Is(rerr, coldlog.ErrSegmentNotFound) {
							recordErr(fmt.Errorf("reader %d: ReadPayloadBatch(q=%d): %w", id, qID, rerr))
							return
						}
					} else {
						payloadsMu.RLock()
						for i, it := range items {
							ek := exactKey{queueID: it.QueueID, itemKey: it.ItemKey, enqueueSeq: it.EnqueueSeq}
							if want, ok := payloads[ek]; ok && !bytes.Equal(l.Payload(i), want) {
								payloadsMu.RUnlock()
								l.Release()
								recordErr(fmt.Errorf("reader %d: payload mismatch on q=%d seq=%d", id, it.QueueID, it.EnqueueSeq))
								return
							}
						}
						payloadsMu.RUnlock()
						l.Release()
					}
				}

				// D. Paginated ScanDueEligibilityAfter across all queues.
				if _, err := h.store.ScanDueEligibilityAfter(ctx, 0, 0, false, math.MaxInt64, 8); err != nil {
					recordErr(fmt.Errorf("reader %d: ScanDueEligibilityAfter: %w", id, err))
					return
				}
			}
		}(rIdx)
	}

	// 10: Single-Cut Checkpoint Cutter goroutine (in SingleCut: true subtest).
	if singleCut {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rng := rand.New(rand.NewPCG(901, 1002))
			for {
				select {
				case <-stopCh:
					return
				default:
				}
				cutSeq := maxPublishedSeq.Load()
				cut, err := h.store.BeginCheckpointCut(cutSeq)
				if err != nil {
					recordErr(fmt.Errorf("cutter BeginCheckpointCut(%d): %w", cutSeq, err))
					return
				}
				if rng.IntN(4) == 0 {
					time.Sleep(time.Millisecond)
					h.store.AbortCheckpointCut()
				} else {
					if err := h.store.CommitCheckpointCut(ctx, cut); err != nil {
						recordErr(fmt.Errorf("cutter CommitCheckpointCut(%d): %w", cutSeq, err))
						return
					}
				}
				time.Sleep(2 * time.Millisecond)
			}
		}()
	}

	// Run concurrent stress window.
	time.Sleep(350 * time.Millisecond)
	close(stopCh)
	wg.Wait()

	if firstErr != nil {
		t.Fatalf("concurrent pipeline race failed: %v", firstErr)
	}

	// Quiescence verification!
	if singleCut {
		if h.store.HasInFlightCut() {
			h.store.AbortCheckpointCut()
		}
		if err := h.store.FlushAndSync(ctx); err != nil {
			t.Fatalf("quiescence FlushAndSync: %v", err)
		}
		if _, err := h.store.FlushPendingSST(ctx); err != nil {
			t.Fatalf("quiescence FlushPendingSST: %v", err)
		}
		cutSeq := seqAlloc.Add(1)
		cut, err := h.store.BeginCheckpointCut(cutSeq)
		if err != nil {
			t.Fatalf("quiescence BeginCheckpointCut: %v", err)
		}
		if err := h.store.CommitCheckpointCut(ctx, cut); err != nil {
			t.Fatalf("quiescence CommitCheckpointCut: %v", err)
		}
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("quiescence FlushPendingSST: %v", err)
	}
	if err := h.store.FlushIndex(ctx); err != nil {
		t.Fatalf("quiescence FlushIndex: %v", err)
	}

	// Strict raw Pebble 0x79 <-> 0x7B <-> 0x7A bijection + manifest/DB-count parity!
	assertRawColdstoreBijectionAndAccounting(t, h.store, h.clog, fmt.Sprintf("race-quiescence/sc=%v", singleCut))

	// Verify ALL pinned items survived with zero bloom false negatives and intact payloads!
	for _, p := range pinned {
		if !h.store.HasItem(p.item.queueID, p.item.itemKey) {
			t.Fatalf("post-quiescence bloom FALSE NEGATIVE on pinned seq=%d", p.item.enqueueSeq)
		}
		ci, ok, err := h.store.LookupExactItem(ctx, p.item.queueID, p.item.itemKey, p.item.enqueueSeq)
		if err != nil || !ok {
			t.Fatalf("post-quiescence missing pinned seq=%d: ok=%v err=%v", p.item.enqueueSeq, ok, err)
		}
		lease, err := h.store.ReadPayloadBatch(ctx, pinnedQueueID, []coldlog.PayloadRef{ci.Ref})
		if err != nil {
			t.Fatalf("post-quiescence ReadPayloadBatch pinned seq=%d: %v", p.item.enqueueSeq, err)
		}
		if !bytes.Equal(lease.Payload(0), p.item.payload) {
			lease.Release()
			t.Fatalf("post-quiescence payload mismatch on pinned seq=%d", p.item.enqueueSeq)
		}
		lease.Release()
	}

	// Post-drain resource-return gate!
	allQueueIDs := []uint64{1, 2, 3, 4}
	for _, qID := range allQueueIDs {
		items, err := h.store.ScanDueOrder(ctx, qID, math.MaxInt64, 100_000)
		if err != nil {
			t.Fatalf("drain ScanDueOrder(q=%d): %v", qID, err)
		}
		for i := 0; i < len(items); i += 16 {
			end := min(i+16, len(items))
			chunk := items[i:end]
			walSeq := seqAlloc.Add(1)
			if len(chunk) >= 2 {
				ok, err := h.store.TryDeleteIndexedBatch(ctx, chunk, walSeq, nil)
				if err != nil {
					t.Fatalf("drain TryDeleteIndexedBatch: %v", err)
				}
				if ok {
					continue
				}
			}
			for _, it := range chunk {
				if err := h.store.DeleteItemWithWALSeq(ctx, it.QueueID, it.AtMS, it.ItemKey, it.EnqueueSeq, seqAlloc.Add(1)); err != nil {
					t.Fatalf("drain DeleteItemWithWALSeq: %v", err)
				}
			}
		}
	}

	if singleCut {
		cutSeq := seqAlloc.Add(1)
		cut, err := h.store.BeginCheckpointCut(cutSeq)
		if err != nil {
			t.Fatalf("drain BeginCheckpointCut: %v", err)
		}
		if err := h.store.CommitCheckpointCut(ctx, cut); err != nil {
			t.Fatalf("drain CommitCheckpointCut: %v", err)
		}
	}
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("drain FlushAndSeal: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("drain FlushPendingSST: %v", err)
	}
	if err := h.store.FlushIndex(ctx); err != nil {
		t.Fatalf("drain FlushIndex: %v", err)
	}
	for tick := range 24 {
		h.clk.Advance(61 * time.Second)
		deferFlush := tick%2 == 0
		if _, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{
			RelocateLiveRatio:     0.99,
			RelocateIdleAge:       time.Second,
			MaxRelocateSegments:   16,
			SealIdleAge:           time.Second,
			BloomRebuildThreshold: 1,
			DeferFlush:            deferFlush,
		}); err != nil {
			t.Fatalf("drain RunMaintenanceGC(tick=%d): %v", tick, err)
		}
		if deferFlush {
			if _, err := h.store.FinalizeRecycledSegments(ctx); err != nil {
				t.Fatalf("drain FinalizeRecycledSegments(tick=%d): %v", tick, err)
			}
		}
		if h.store.DiskStats().TotalSegmentBytes == 0 && len(h.clog.ListSegments()) == 0 {
			break
		}
	}
	h.clk.Advance(61 * time.Second)
	if _, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{
		RelocateLiveRatio:     0.99,
		RelocateIdleAge:       time.Second,
		MaxRelocateSegments:   16,
		SealIdleAge:           time.Second,
		BloomRebuildThreshold: 1,
		DeferFlush:            false,
	}); err != nil {
		t.Fatalf("final RunMaintenanceGC: %v", err)
	}
	if err := h.store.FlushIndex(ctx); err != nil {
		t.Fatalf("final FlushIndex: %v", err)
	}

	assertPostDrainBaseline(t, ctx, h.store, h.clog, allQueueIDs, fmt.Sprintf("race-drain/sc=%v", singleCut))
}
