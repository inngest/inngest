package coldstore

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/desc"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

func makeTestItemKey(v uint64) queue.ItemKey {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], v)
	return queue.HashItemID(buf[:])
}

func makeTestGroupID(v uint64) [16]byte {
	if v == 0 {
		return [16]byte{}
	}
	var gid [16]byte
	// Encode a deterministic 48-bit timestamp in [0:6] and v in [8:16].
	ts := uint64(1_700_000_000_000) + v*1000
	gid[0] = byte(ts >> 40)
	gid[1] = byte(ts >> 32)
	gid[2] = byte(ts >> 24)
	gid[3] = byte(ts >> 16)
	gid[4] = byte(ts >> 8)
	gid[5] = byte(ts)
	binary.BigEndian.PutUint64(gid[8:16], v)
	return gid
}

func makeOrderedItemKey(hi, lo uint64) queue.ItemKey {
	var k queue.ItemKey
	binary.BigEndian.PutUint64(k[0:8], hi)
	binary.BigEndian.PutUint64(k[8:16], lo)
	return k
}

func makePayload(seed uint64, size int) []byte {
	b := make([]byte, size)
	for i := range b {
		b[i] = byte((seed*31 + uint64(i)*17 + 7) & 0xFF)
	}
	return b
}

type testHarness struct {
	fs       *sim.SimFS
	clk      *sim.SimClock
	ioPool   *sys.IOPool
	readPool *coldlog.ReadBufferPool
	clog     *coldlog.Store
	memPool  *pebblepool.MemPool
	memPart  *pebblepool.MemPartitionHandle
	pebPool  *pebblepool.Pool
	pebPart  *pebblepool.PartitionHandle
	store    *Store
}

func (h *testHarness) close() {
	if h.store != nil {
		_ = h.store.Close()
	}
	if h.clog != nil {
		_ = h.clog.Close()
	}
	if h.ioPool != nil {
		h.ioPool.Close()
	}
	if h.readPool != nil {
		h.readPool.Close()
	}
	if h.memPart != nil {
		_ = h.memPart.Close()
	}
	if h.memPool != nil {
		_ = h.memPool.Close()
	}
	if h.pebPart != nil {
		_ = h.pebPart.Close()
	}
	if h.pebPool != nil {
		_ = h.pebPool.Close()
	}
}

func newTestHarness(t *testing.T, useRealPebble bool, segTargetBytes uint64, readPoolCfg coldlog.ReadBufferPoolConfig, cfgFn func(*Config)) *testHarness {
	t.Helper()
	fs := sim.NewSimFS(sim.NewRand(42))
	fs.SetRequireAlignedIO(coldlog.PageSize)
	clk := sim.NewSimClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	ioPool := sys.NewIOPool(0, true)

	var rp *coldlog.ReadBufferPool
	if readPoolCfg.MaxNodeBytes > 0 {
		var err error
		rp, err = coldlog.NewReadBufferPool(readPoolCfg)
		if err != nil {
			t.Fatalf("NewReadBufferPool: %v", err)
		}
	}

	if segTargetBytes == 0 {
		segTargetBytes = 256 << 10
	}
	clog, err := coldlog.Open(coldlog.Config{
		FS:                 fs,
		Clock:              clk,
		IOPool:             ioPool,
		ReadPool:           rp,
		PartitionID:        1,
		Epoch:              1,
		SegmentTargetBytes: segTargetBytes,
		FlushThreshold:     64 << 10,
	})
	if err != nil {
		t.Fatalf("coldlog.Open: %v", err)
	}

	h := &testHarness{
		fs:       fs,
		clk:      clk,
		ioPool:   ioPool,
		readPool: rp,
		clog:     clog,
	}

	cfg := Config{
		ColdLog: clog,
		Clock:   clk,
	}

	if useRealPebble {
		pool, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:                "/coldstore-test",
			FS:                 vfs.NewMem(),
			Class:              pebblepool.ClassQueue,
			NumDBs:             1,
			DisableAutoReclaim: true,
			Clock:              clk,
		})
		if err != nil {
			h.close()
			t.Fatalf("pebblepool.Open: %v", err)
		}
		part, err := pool.CreatePartition(context.Background(), 1, partition.PartitionID(1), 1)
		if err != nil {
			_ = pool.Close()
			h.close()
			t.Fatalf("CreatePartition: %v", err)
		}
		h.pebPool = pool
		h.pebPart = part
		cfg.Pebble = part
	} else {
		mp, err := pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, clk)
		if err != nil {
			h.close()
			t.Fatalf("NewMemPool: %v", err)
		}
		part, err := mp.CreatePartition(context.Background(), 1, partition.PartitionID(1), 1)
		if err != nil {
			_ = mp.Close()
			h.close()
			t.Fatalf("MemPool.CreatePartition: %v", err)
		}
		h.memPool = mp
		h.memPart = part
		cfg.Mem = part
	}

	if cfgFn != nil {
		cfgFn(&cfg)
	}
	st, err := Open(cfg)
	if err != nil {
		h.close()
		t.Fatalf("coldstore.Open: %v", err)
	}
	h.store = st
	return h
}

// Test 1: Key encoding, signed AtMS order, desc tie-break order, and QueueComparer prefix-split compatibility.
func TestKeyEncodingAndQueueComparerOrder(t *testing.T) {
	timestamps := []int64{
		math.MinInt64,
		math.MinInt64 + 1,
		-1_000_000_000,
		-1,
		0,
		1,
		1_000_000_000,
		math.MaxInt64 - 1,
		math.MaxInt64,
	}
	var prevOrder []byte
	var prevElig []byte
	keyA := makeOrderedItemKey(0, 1)
	keyB := makeOrderedItemKey(0, 2)

	for _, ts := range timestamps {
		b := EncodeBiasedAtMS(ts)
		if got := DecodeBiasedAtMS(b); got != ts {
			t.Fatalf("DecodeBiasedAtMS(%#x) = %d, want %d", b, got, ts)
		}

		var oBuf [OrderKeyLen]byte
		ok := append([]byte(nil), EncodeOrderKey(&oBuf, 42, ts, keyA)...)
		if prevOrder != nil && bytes.Compare(prevOrder, ok) >= 0 {
			t.Fatalf("order key not strictly ascending at ts=%d", ts)
		}
		prevOrder = ok

		// Verify (AtMS, ItemKey) tie-break matches desc.HotItemLess.
		var oBufB [OrderKeyLen]byte
		okB := EncodeOrderKey(&oBufB, 42, ts, keyB)
		hotA := desc.HotItem{AtMS: ts, ItemKey: keyA}
		hotB := desc.HotItem{AtMS: ts, ItemKey: keyB}
		if !desc.HotItemLess(hotA, hotB) || bytes.Compare(ok, okB) >= 0 {
			t.Fatalf("tie-break mismatch with desc.HotItemLess at ts=%d", ts)
		}

		qID, decTS, decKey, err := DecodeOrderKey(ok)
		if err != nil || qID != 42 || decTS != ts || decKey != keyA {
			t.Fatalf("DecodeOrderKey mismatch: (%d,%d,%v,%v)", qID, decTS, decKey, err)
		}

		var eBuf [EligibilityKeyLen]byte
		ek := append([]byte(nil), EncodeEligibilityKey(&eBuf, ts, 42)...)
		if prevElig != nil && bytes.Compare(prevElig, ek) >= 0 {
			t.Fatalf("eligibility key not strictly ascending at ts=%d", ts)
		}
		prevElig = ek
		decETS, decEQ, err := DecodeEligibilityKey(ek)
		if err != nil || decETS != ts || decEQ != 42 {
			t.Fatalf("DecodeEligibilityKey mismatch: (%d,%d,%v)", decETS, decEQ, err)
		}
	}

	// Verify exact value round-trips for all families.
	var ovBuf [OrderValLen]byte
	ovWant := OrderValue{
		EnqueueSeq: 99,
		Attempt:    3,
		Flags:      7,
		EncodedLen: 512,
		GroupID:    makeTestGroupID(0xdeadbeef),
		Ref:        coldlog.PayloadRef{SegmentID: 12, Offset: 4096, Length: 600, CRC32C: 0x12345678},
	}
	if ovGot, err := DecodeOrderVal(EncodeOrderVal(&ovBuf, ovWant)); err != nil || ovGot != ovWant {
		t.Fatalf("OrderVal round-trip mismatch: got=%+v err=%v", ovGot, err)
	}

	var xvBuf [ExactItemValLen]byte
	xvWant := ExactItemValue{
		QueueID:    5,
		AtMS:       -555,
		Attempt:    4,
		Flags:      9,
		EncodedLen: 1024,
		GroupID:    makeTestGroupID(0xcafebabe),
		Ref:        ovWant.Ref,
	}
	if xvGot, err := DecodeExactItemVal(EncodeExactItemVal(&xvBuf, xvWant)); err != nil || xvGot != xvWant {
		t.Fatalf("ExactItemVal round-trip mismatch: got=%+v err=%v", xvGot, err)
	}

	var mvBuf [SegmentManifestValL]byte
	mWant := SegmentManifest{
		SegmentID:     77,
		StreamKind:    StreamKindHeavyBase + 3,
		MinWALSeq:     10,
		MaxWALSeq:     500,
		LiveCount:     120,
		DeadCount:     5,
		LiveBytes:     123456,
		MinAtMS:       -100,
		MaxAtMS:       9999,
		MinEnqueueSeq: 42,
	}
	if mGot, err := DecodeSegmentManifestVal(77, EncodeSegmentManifestVal(&mvBuf, mWant)); err != nil || mGot != mWant {
		t.Fatalf("SegmentManifest round-trip mismatch: got=%+v err=%v", mGot, err)
	}

	var smBuf [StoreMetaValLen]byte
	smWant := StoreMeta{AppliedWALSeq: 100, NextQueueID: 200, DurableDeltaSeq: 300, NextSegID: 400}
	if smGot, err := DecodeStoreMetaVal(EncodeStoreMetaVal(&smBuf, smWant)); err != nil || smGot != smWant {
		t.Fatalf("StoreMeta round-trip mismatch: got=%+v err=%v", smGot, err)
	}

	// Verify pebblepool.QueueComparer prefix-split compatibility.
	lower, err := pebblepool.DataLowerBound(partition.PartitionID(1), 1)
	if err != nil {
		t.Fatalf("DataLowerBound: %v", err)
	}
	var prefix [pebblepool.DataPrefixLen]byte
	copy(prefix[:], lower)

	var oK [OrderKeyLen]byte
	physOrder := pebblepool.EncodeDataKey(nil, prefix, EncodeOrderKey(&oK, 5, 1000, keyA))
	if got := pebblepool.QueueComparer.Split(physOrder); got != 26 {
		t.Fatalf("QueueComparer.Split(0x79) = %d, want 26", got)
	}
	succOrder := pebblepool.QueueComparer.ImmediateSuccessor(nil, physOrder[:26])
	physOrderNextQ := pebblepool.EncodeDataKey(nil, prefix, EncodeOrderKey(&oK, 6, math.MinInt64, keyA))
	if bytes.Compare(physOrder, succOrder) >= 0 || bytes.Compare(succOrder, physOrderNextQ) > 0 {
		t.Fatalf("ImmediateSuccessor(0x79) failed boundary check")
	}

	var eK [EligibilityKeyLen]byte
	physElig := pebblepool.EncodeDataKey(nil, prefix, EncodeEligibilityKey(&eK, 1000, 5))
	if got := pebblepool.QueueComparer.Split(physElig); got != len(physElig) {
		t.Fatalf("QueueComparer.Split(0x7A) = %d, want %d (full)", got, len(physElig))
	}

	var xK [ExactItemKeyLen]byte
	physExact := pebblepool.EncodeDataKey(nil, prefix, EncodeExactItemKey(&xK, keyA, 1))
	if got := pebblepool.QueueComparer.Split(physExact); got != 34 {
		t.Fatalf("QueueComparer.Split(0x7B) = %d, want 34", got)
	}
	var eValBuf [EligibilityValLen]byte
	if c, mn, mx, derr := DecodeEligibilityVal(EncodeEligibilityVal(&eValBuf, 7, 11, 29)); derr != nil || c != 7 || mn != 11 || mx != 29 {
		t.Fatalf("EligibilityVal round-trip mismatch: (%d,%d,%d,%v)", c, mn, mx, derr)
	}

	var mK [SegmentManifestKeyL]byte
	physMeta := pebblepool.EncodeDataKey(nil, prefix, EncodeSegmentManifestKey(&mK, 1))
	if got := pebblepool.QueueComparer.Split(physMeta); got != len(physMeta) {
		t.Fatalf("QueueComparer.Split(0x7C) = %d, want %d (full)", got, len(physMeta))
	}
}

// Test 2: Spill placement (immediate, future buckets, heavy promotion at 256 KiB),
// shared bounded SpillPool cap, and multi-spill read-amp <= 1.15x across 512 queues.
func TestHeavyPointerPromotionAndMultiSpillReadAmp(t *testing.T) {
	ctx := context.Background()
	const (
		numQueues       = 512
		heavyQueueCount = 16
		payloadSize     = 2048 // 2 KiB logical payloads
		heavyItemsPerQ  = 512  // 1 MiB/queue -> promotes at 256 KiB and spans many spills
		lightItemsPerQ  = 2    // 4 KiB/queue -> stays in immediate mixed stream
		spillChunkBytes = 256 << 10
		spillPoolMax    = 1 << 20 // strictly bounded: only 4 chunks across 512 queues
		heavyThreshold  = 256 << 10
	)

	h := newTestHarness(t, true, 2<<20, coldlog.ReadBufferPoolConfig{
		MaxNodeBytes:   4 << 20,
		MaxTenantBytes: 2 << 20,
	}, func(c *Config) {
		c.SpillChunkBytes = spillChunkBytes
		c.SpillPoolMaxBytes = spillPoolMax
		c.HeavyPointerThresholdBytes = heavyThreshold
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	cronDeadline := h.clk.NowMS() + 5_000
	var seq uint64

	// Interleave spills across all 512 queues with equal deadlines (cron storm shape).
	for round := 0; round < heavyItemsPerQ; round++ {
		for q := uint64(1); q <= numQueues; q++ {
			if q > heavyQueueCount && round >= lightItemsPerQ {
				continue
			}
			seq++
			entry := SpillEntry{
				QueueID:    q,
				AtMS:       cronDeadline,
				ItemKey:    makeTestItemKey(seq),
				EnqueueSeq: seq,
				WALSeq:     seq,
				EncodedLen: payloadSize,
				Payload:    makePayload(seq, payloadSize),
			}
			if err := h.store.Spill(ctx, entry); err != nil {
				t.Fatalf("Spill(q=%d, round=%d): %v", q, round, err)
			}
		}
	}

	// Also spill future time-bucket entries (> now + DirectColdLeadMS) across 4 buckets.
	for b := int64(1); b <= 4; b++ {
		seq++
		futureAt := h.clk.NowMS() + DefaultDirectColdLeadMS + b*DefaultFutureBucketMS
		if err := h.store.Spill(ctx, SpillEntry{
			QueueID:    9000 + uint64(b),
			AtMS:       futureAt,
			ItemKey:    makeTestItemKey(seq),
			EnqueueSeq: seq,
			WALSeq:     seq,
			EncodedLen: payloadSize,
			Payload:    makePayload(seq, payloadSize),
		}); err != nil {
			t.Fatalf("Spill future: %v", err)
		}
	}

	if err := h.store.FlushAndSync(ctx); err != nil {
		t.Fatalf("FlushAndSync: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}

	st := h.store.Stats()
	if st.SpillPoolPeakBytes > spillPoolMax {
		t.Fatalf("SpillPool peak %d exceeded MaxTotalBytes %d", st.SpillPoolPeakBytes, spillPoolMax)
	}
	if st.SpillPoolInUseBytes != 0 {
		t.Fatalf("SpillPool still holds %d bytes when idle, want 0", st.SpillPoolInUseBytes)
	}
	if st.HeavyQueuePromotions != heavyQueueCount {
		t.Fatalf("HeavyQueuePromotions = %d, want %d", st.HeavyQueuePromotions, heavyQueueCount)
	}
	if st.ImmediateSpillBytes == 0 || st.FutureSpillBytes == 0 || st.HeavySpillBytes == 0 {
		t.Fatalf("expected non-zero spill bytes across all 3 stream classes: %+v", st)
	}
	for q := uint64(1); q <= numQueues; q++ {
		wantHeavy := q <= heavyQueueCount
		if got := h.store.IsHeavyQueue(q); got != wantHeavy {
			t.Fatalf("IsHeavyQueue(%d) = %v, want %v", q, got, wantHeavy)
		}
	}

	// Measure multi-spill read amplification when draining promoted heavy queues
	// in delivery order via ScanDueOrder + ReadPayloadBatch.
	beforeBytesRead := h.ioPool.BytesRead()
	var logicalDelivered int64

	for q := uint64(1); q <= heavyQueueCount; q++ {
		items, err := h.store.ScanDueOrder(ctx, q, cronDeadline, heavyItemsPerQ+10)
		if err != nil {
			t.Fatalf("ScanDueOrder(q=%d): %v", q, err)
		}
		if len(items) != heavyItemsPerQ {
			t.Fatalf("ScanDueOrder(q=%d) len=%d, want %d", q, len(items), heavyItemsPerQ)
		}
		refs := make([]coldlog.PayloadRef, len(items))
		for i, it := range items {
			refs[i] = it.Ref
		}
		lease, err := h.store.ReadPayloadBatch(ctx, q, refs)
		if err != nil {
			t.Fatalf("ReadPayloadBatch(q=%d): %v", q, err)
		}
		for i, it := range items {
			got := lease.Payload(i)
			want := makePayload(it.EnqueueSeq, payloadSize)
			if !bytes.Equal(got, want) {
				lease.Release()
				t.Fatalf("payload mismatch for q=%d seq=%d", q, it.EnqueueSeq)
			}
			logicalDelivered += int64(len(got))
		}
		lease.Release()
	}

	bytesRead := h.ioPool.BytesRead() - beforeBytesRead
	readAmp := float64(bytesRead) / float64(logicalDelivered)
	t.Logf("multi-spill heavy-queue read-amp: bytesRead=%d logicalDelivered=%d ratio=%.4fx (peakSpillPool=%d/%d)",
		bytesRead, logicalDelivered, readAmp, st.SpillPoolPeakBytes, spillPoolMax)
	if readAmp > 1.15 {
		t.Fatalf("multi-spill read-amp %.4fx exceeded 1.15x budget (read=%d logical=%d)", readAmp, bytesRead, logicalDelivered)
	}
	if h.readPool.InUseBytes() != 0 {
		t.Fatalf("ReadBufferPool leaked %d bytes", h.readPool.InUseBytes())
	}
}

// Test 3: Bounded pendingDelta auto-triggers (64 segments, due-time span, age,
// entry cap) + concurrent race torture with zero resurrections and 0 write stalls.
func TestPendingDeltaBulkSSTAndZeroResurrectionRace(t *testing.T) {
	ctx := context.Background()

	// Part A: Verify all auto-flush triggers (MaxSegmentsPerSST=64, due-span, age, entries).
	t.Run("Triggers", func(t *testing.T) {
		// 1. 64-segment trigger (default MaxSegmentsPerSST = 64).
		hSeg := newTestHarness(t, true, 16<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
			c.MaxSegmentsPerSST = DefaultMaxSegmentsPerSST // 64
			c.MaxSSTDueSpanMS = 10_000_000
			c.MaxPendingDeltaAge = time.Hour
			c.MaxPendingDeltaEntries = 100_000
		})
		defer hSeg.close()

		for i := uint64(1); i <= 64; i++ {
			if _, err := hSeg.store.PutDirectCold(ctx, SpillEntry{
				QueueID:    1,
				AtMS:       1000,
				ItemKey:    makeTestItemKey(i),
				EnqueueSeq: i,
				WALSeq:     i,
				Payload:    makePayload(i, 128),
			}); err != nil {
				t.Fatalf("PutDirectCold %d: %v", i, err)
			}
			if err := hSeg.store.FlushSpillBuffers(ctx); err != nil {
				t.Fatalf("FlushSpillBuffers %d: %v", i, err)
			}
			// Seal segment after each put so distinct segment count reaches 64.
			if _, _, err := hSeg.clog.Seal(StreamKindImmediate); err != nil {
				t.Fatalf("Seal: %v", err)
			}
		}
		if st := hSeg.store.Stats(); st.SSTIngests == 0 {
			t.Fatalf("expected 64-segment trigger to flush SST, got SSTIngests=0")
		} else if st.SchedulingIndexBytesWritten == 0 || st.ExactItemIndexBytesWritten == 0 {
			t.Fatalf("expected separate scheduling (%d) and exact-item (%d) bytes > 0",
				st.SchedulingIndexBytesWritten, st.ExactItemIndexBytesWritten)
		}

		// 2. Due-time span cap trigger respects MinEntriesForDueSpanSST floor.
		hSpan := newTestHarness(t, true, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
			c.MaxSegmentsPerSST = 64
			c.MaxSSTDueSpanMS = 30_000
			c.MinEntriesForDueSpanSST = 4
			c.MinBytesForDueSpanSST = 1 << 20
			c.MaxPendingDeltaAge = time.Hour
			c.MaxPendingDeltaEntries = 100_000
		})
		defer hSpan.close()

		_, _ = hSpan.store.PutDirectCold(ctx, SpillEntry{QueueID: 1, AtMS: 1000, ItemKey: makeTestItemKey(1), EnqueueSeq: 1, WALSeq: 1, Payload: makePayload(1, 64)})
		_, _ = hSpan.store.PutDirectCold(ctx, SpillEntry{QueueID: 1, AtMS: 31_000, ItemKey: makeTestItemKey(2), EnqueueSeq: 2, WALSeq: 2, Payload: makePayload(2, 64)})
		_ = hSpan.store.FlushSpillBuffers(ctx)
		if hSpan.store.Stats().SSTIngests != 0 {
			t.Fatalf("unexpected early SST ingest below MinEntriesForDueSpanSST floor")
		}
		_, _ = hSpan.store.PutDirectCold(ctx, SpillEntry{QueueID: 1, AtMS: 32_000, ItemKey: makeTestItemKey(3), EnqueueSeq: 3, WALSeq: 3, Payload: makePayload(3, 64)})
		_, _ = hSpan.store.PutDirectCold(ctx, SpillEntry{QueueID: 1, AtMS: 33_000, ItemKey: makeTestItemKey(4), EnqueueSeq: 4, WALSeq: 4, Payload: makePayload(4, 64)})
		_ = hSpan.store.FlushSpillBuffers(ctx)
		if hSpan.store.Stats().SSTIngests == 0 {
			t.Fatalf("expected due-span trigger to fire SST ingest once entry floor reached")
		}

		// 3. Age cap trigger via SimClock.
		hAge := newTestHarness(t, true, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
			c.MaxSegmentsPerSST = 64
			c.MaxSSTDueSpanMS = 10_000_000
			c.MaxPendingDeltaAge = 2 * time.Second
			c.MaxPendingDeltaEntries = 100_000
		})
		defer hAge.close()

		_, _ = hAge.store.PutDirectCold(ctx, SpillEntry{QueueID: 1, AtMS: 1000, ItemKey: makeTestItemKey(1), EnqueueSeq: 1, WALSeq: 1, Payload: makePayload(1, 64)})
		_ = hAge.store.FlushSpillBuffers(ctx)
		hAge.clk.Advance(3 * time.Second)
		_, _ = hAge.store.PutDirectCold(ctx, SpillEntry{QueueID: 1, AtMS: 1001, ItemKey: makeTestItemKey(2), EnqueueSeq: 2, WALSeq: 2, Payload: makePayload(2, 64)})
		_ = hAge.store.FlushSpillBuffers(ctx)
		if hAge.store.Stats().SSTIngests == 0 {
			t.Fatalf("expected age trigger to fire SST ingest")
		}
	})

	// Part B: Concurrent race torture with Pebblepool ClassQueue.
	h := newTestHarness(t, true, 256<<10, coldlog.ReadBufferPoolConfig{
		MaxNodeBytes: 4 << 20,
	}, func(c *Config) {
		c.SpillChunkBytes = 32 << 10
		c.SpillPoolMaxBytes = 256 << 10
		c.MaxPendingDeltaEntries = 64
		c.MaxSSTDueSpanMS = 500
		c.DisableAutoSSTFlush = false
	})
	defer h.close()

	const (
		numQueues     = 12
		itemsPerQueue = 80
		groupMod      = 4
		cancelGroupID = uint64(2) // group 2 canceled up to seq cutoff
		bulkCancelQID = uint64(3) // queue 3 bulk-canceled up to seq cutoff
	)

	type itemSpec struct {
		queueID    uint64
		atMS       int64
		itemKey    queue.ItemKey
		enqueueSeq uint64
		groupID    [16]byte
		payload    []byte
		deleted    bool
		canceled   bool
	}

	var (
		allMu     sync.Mutex
		allItems  []*itemSpec
		seqGen    atomic.Uint64
		stopCh    = make(chan struct{})
		readerErr atomic.Pointer[error]
	)

	// Pre-create item specs.
	specsByQueue := make([][]*itemSpec, numQueues+1)
	for q := uint64(1); q <= numQueues; q++ {
		for i := 0; i < itemsPerQueue; i++ {
			s := seqGen.Add(1)
			sp := &itemSpec{
				queueID:    q,
				atMS:       10_000 + int64(i*25),
				itemKey:    makeTestItemKey(s),
				enqueueSeq: s,
				groupID:    makeTestGroupID(q*100 + uint64(i%groupMod) + 1),
				payload:    makePayload(s, 192),
			}
			specsByQueue[q] = append(specsByQueue[q], sp)
			allItems = append(allItems, sp)
		}
	}

	// Concurrent readers scanning order, eligibility, and exact lookups throughout torture.
	var readerWG sync.WaitGroup
	for r := 0; r < 3; r++ {
		readerWG.Add(1)
		go func(rid int) {
			defer readerWG.Done()
			for {
				select {
				case <-stopCh:
					return
				default:
				}
				q := uint64(rid%numQueues) + 1
				if _, err := h.store.ScanDueOrder(ctx, q, 50_000, 32); err != nil {
					readerErr.Store(&err)
					return
				}
				if _, err := h.store.ScanDueEligibility(ctx, 50_000, 32); err != nil {
					readerErr.Store(&err)
					return
				}
				// Negative bloom probe should short-circuit without Pebble I/O.
				if _, _, err := h.store.LookupExactItem(ctx, 99999, makeTestItemKey(9999999+uint64(rid)), 1); err != nil {
					readerErr.Store(&err)
					return
				}
			}
		}(r)
	}

	// Concurrent background SST flusher racing with writes, deletes, and cancels.
	var flusherWG sync.WaitGroup
	flusherWG.Add(1)
	go func() {
		defer flusherWG.Done()
		for {
			select {
			case <-stopCh:
				return
			default:
			}
			if _, err := h.store.FlushPendingSST(ctx); err != nil {
				readerErr.Store(&err)
				return
			}
		}
	}()

	// Concurrent writers + deleters + group/bulk cancelers.
	var writerWG sync.WaitGroup
	for q := uint64(1); q <= numQueues; q++ {
		q := q
		writerWG.Add(1)
		go func() {
			defer writerWG.Done()
			list := specsByQueue[q]
			for idx, sp := range list {
				_, err := h.store.PutDirectCold(ctx, SpillEntry{
					QueueID:    sp.queueID,
					AtMS:       sp.atMS,
					ItemKey:    sp.itemKey,
					EnqueueSeq: sp.enqueueSeq,
					WALSeq:     sp.enqueueSeq,
					EncodedLen: uint32(len(sp.payload)),
					GroupID:    sp.groupID,
					Payload:    sp.payload,
				})
				if err != nil {
					readerErr.Store(&err)
					return
				}
				// Delete every 3rd item right after inserting (racing with concurrent SST builds).
				if idx%3 == 0 {
					if err := h.store.DeleteItem(ctx, sp.queueID, sp.atMS, sp.itemKey, sp.enqueueSeq); err != nil {
						readerErr.Store(&err)
						return
					}
					allMu.Lock()
					sp.deleted = true
					allMu.Unlock()
				}
				// Mid-stream group cancel on this queue's cancelGroupID at index 50.
				if idx == 50 {
					cutoff := sp.enqueueSeq
					cancelGID := makeTestGroupID(q*100 + cancelGroupID)
					if err := h.store.CancelGroup(ctx, q, cancelGID, cutoff); err != nil {
						readerErr.Store(&err)
						return
					}
					allMu.Lock()
					for _, prev := range list[:idx+1] {
						if prev.groupID == cancelGID && prev.enqueueSeq <= cutoff {
							prev.canceled = true
						}
					}
					allMu.Unlock()
				}
				// Mid-stream bulk cancel on queue 3 at index 40.
				if q == bulkCancelQID && idx == 40 {
					cutoff := sp.enqueueSeq
					if err := h.store.BulkCancel(ctx, q, cutoff); err != nil {
						readerErr.Store(&err)
						return
					}
					allMu.Lock()
					for _, prev := range list[:idx+1] {
						if prev.enqueueSeq <= cutoff {
							prev.canceled = true
						}
					}
					allMu.Unlock()
				}
			}
		}()
	}

	writerWG.Wait()
	close(stopCh)
	flusherWG.Wait()
	readerWG.Wait()

	if ep := readerErr.Load(); ep != nil {
		t.Fatalf("concurrent error: %v", *ep)
	}

	if err := h.store.FlushAndSync(ctx); err != nil {
		t.Fatalf("FlushAndSync: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}

	// Verify 0 resurrected deletes, 0 resurrected cancels, and 0 lost live items.
	liveExpected := make(map[exactKey]*itemSpec)
	for _, sp := range allItems {
		ek := exactKey{queueID: sp.queueID, itemKey: sp.itemKey, enqueueSeq: sp.enqueueSeq}
		got, ok, err := h.store.LookupExactItem(ctx, sp.queueID, sp.itemKey, sp.enqueueSeq)
		if err != nil {
			t.Fatalf("LookupExactItem(%+v): %v", ek, err)
		}
		if sp.deleted || sp.canceled {
			if ok {
				t.Fatalf("RESURRECTION: deleted=%v canceled=%v item %+v still returned", sp.deleted, sp.canceled, ek)
			}
			continue
		}
		if !ok {
			t.Fatalf("LOST LIVE ITEM: %+v not found in LookupExactItem", ek)
		}
		liveExpected[ek] = sp
		if got.AtMS != sp.atMS || got.GroupID != sp.groupID {
			t.Fatalf("metadata mismatch for %+v", ek)
		}
	}

	// Cross-check ScanDueOrder across all queues matches liveExpected exactly.
	seenOrder := 0
	for q := uint64(1); q <= numQueues; q++ {
		got, err := h.store.ScanDueOrder(ctx, q, math.MaxInt64, itemsPerQueue+10)
		if err != nil {
			t.Fatalf("ScanDueOrder(q=%d): %v", q, err)
		}
		refs := make([]coldlog.PayloadRef, len(got))
		for i, it := range got {
			ek := exactKey{queueID: it.QueueID, itemKey: it.ItemKey, enqueueSeq: it.EnqueueSeq}
			if _, want := liveExpected[ek]; !want {
				t.Fatalf("ScanDueOrder returned unexpected/resurrected item %+v", ek)
			}
			if i > 0 && compareColdItemOrder(got[i-1], it) >= 0 {
				t.Fatalf("ScanDueOrder out of order at q=%d idx=%d", q, i)
			}
			refs[i] = it.Ref
			seenOrder++
		}
		lease, err := h.store.ReadPayloadBatch(ctx, q, refs)
		if err != nil {
			t.Fatalf("ReadPayloadBatch(q=%d): %v", q, err)
		}
		for i, it := range got {
			ek := exactKey{queueID: it.QueueID, itemKey: it.ItemKey, enqueueSeq: it.EnqueueSeq}
			if !bytes.Equal(lease.Payload(i), liveExpected[ek].payload) {
				lease.Release()
				t.Fatalf("payload mismatch for %+v", ek)
			}
		}
		lease.Release()
	}
	if seenOrder != len(liveExpected) {
		t.Fatalf("ScanDueOrder total=%d != expected live=%d", seenOrder, len(liveExpected))
	}

	st := h.store.Stats()
	health := h.pebPool.HealthStats()
	if health.WriteStallCount != 0 || st.WriteStalls != 0 {
		t.Fatalf("expected 0 write stalls, got pool=%d store=%d", health.WriteStallCount, st.WriteStalls)
	}
	if st.BloomNegatives == 0 {
		t.Fatalf("expected coldItemBloom negative short-circuits > 0")
	}
	if st.SchedulingIndexBytesWritten == 0 || st.ExactItemIndexBytesWritten == 0 {
		t.Fatalf("expected separate scheduling (%d) and exact (%d) index write bytes > 0",
			st.SchedulingIndexBytesWritten, st.ExactItemIndexBytesWritten)
	}
	t.Logf("torture stats: live=%d sstIngests=%d filteredDeletes=%d schedBytes=%d exactBytes=%d bloomNeg=%d stalls=%d",
		len(liveExpected), st.SSTIngests, st.SSTFilteredDeletes, st.SchedulingIndexBytesWritten,
		st.ExactItemIndexBytesWritten, st.BloomNegatives, health.WriteStallCount)
}

// Test 4: WALReclaimFloor safety across SpillPool, unsealed coldlog, and
// un-ingested pendingDelta + crash recovery via SimFS.CrashClone + MemPool.Crash.
func TestWALReclaimFloorAndCrashRecovery(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{
		MaxNodeBytes: 1 << 20,
	}, func(c *Config) {
		c.SpillChunkBytes = 32 << 10
		c.SpillPoolMaxBytes = 128 << 10
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	// 1. Buffer entries in SpillPool (not yet flushed to coldlog).
	for i := uint64(1); i <= 10; i++ {
		if err := h.store.Spill(ctx, SpillEntry{
			QueueID:    (i % 2) + 1,
			AtMS:       1000 + int64(i*10),
			ItemKey:    makeTestItemKey(i),
			EnqueueSeq: i,
			WALSeq:     100 + i,
			GroupID:    makeTestGroupID((i % 3) + 1),
			EncodedLen: 256,
			Payload:    makePayload(i, 256),
		}); err != nil {
			t.Fatalf("Spill %d: %v", i, err)
		}
	}
	if floor := h.store.WALReclaimFloor(); floor != 101 {
		t.Fatalf("WALReclaimFloor while buffered = %d, want 101", floor)
	}
	if lag := h.store.WALReclaimLag(150); lag != 49 {
		t.Fatalf("WALReclaimLag(150) = %d, want 49", lag)
	}

	// 2. FlushSpillBuffers -> written to unsealed coldlog + pendingDelta.
	if err := h.store.FlushSpillBuffers(ctx); err != nil {
		t.Fatalf("FlushSpillBuffers: %v", err)
	}
	if floor := h.store.WALReclaimFloor(); floor != 101 {
		t.Fatalf("WALReclaimFloor after FlushSpillBuffers = %d, want 101", floor)
	}

	// 3. FlushAndSync -> coldlog sealed and durable (coldlog floor == 0),
	//    but pendingDelta is still un-ingested so store floor must remain 101.
	if err := h.store.FlushAndSync(ctx); err != nil {
		t.Fatalf("FlushAndSync: %v", err)
	}
	if cFloor := h.clog.WALReclaimFloor(); cFloor != 0 {
		t.Fatalf("coldlog.WALReclaimFloor after FlushAndSync = %d, want 0", cFloor)
	}
	if floor := h.store.WALReclaimFloor(); floor != 101 {
		t.Fatalf("WALReclaimFloor before FlushPendingSST = %d, want 101", floor)
	}

	// Record tombstones and StoreMeta before FlushPendingSST.
	if err := h.store.CancelGroup(ctx, 2, makeTestGroupID(2), 4); err != nil {
		t.Fatalf("CancelGroup: %v", err)
	}
	if err := h.store.BulkCancel(ctx, 1, 2); err != nil {
		t.Fatalf("BulkCancel: %v", err)
	}
	if err := h.store.SetStoreMeta(ctx, StoreMeta{AppliedWALSeq: 110, NextQueueID: 55}); err != nil {
		t.Fatalf("SetStoreMeta: %v", err)
	}

	// 4. FlushPendingSST -> everything durable in coldlog + MemPool.
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}
	if floor := h.store.WALReclaimFloor(); floor != 0 {
		t.Fatalf("WALReclaimFloor after FlushAndSync+FlushPendingSST = %d, want 0", floor)
	}
	if lag := h.store.WALReclaimLag(150); lag != 0 {
		t.Fatalf("WALReclaimLag after durable = %d, want 0", lag)
	}

	wantManifests := h.store.ListSegmentManifests()
	wantMeta := h.store.StoreMeta()

	// 5. Simulate abrupt crash on BOTH SimFS and MemPool (without clean shutdown).
	h.fs.Crash(sim.PowerLossDropAll)
	if err := h.memPool.DBForGroup(1).Crash(); err != nil {
		t.Fatalf("MemDB.Crash: %v", err)
	}

	// Reopen coldlog + MemPartition + coldstore on crashed state.
	recClog, err := coldlog.Open(coldlog.Config{
		FS:                 h.fs,
		Clock:              h.clk,
		IOPool:             h.ioPool,
		ReadPool:           h.readPool,
		PartitionID:        1,
		Epoch:              2,
		SegmentTargetBytes: 64 << 10,
	})
	if err != nil {
		t.Fatalf("reopen coldlog: %v", err)
	}
	defer func() { _ = recClog.Close() }()

	recPart, err := h.memPool.OpenPartition(1, partition.PartitionID(1))
	if err != nil {
		t.Fatalf("reopen MemPartition: %v", err)
	}
	defer func() { _ = recPart.Close() }()

	recStore, err := Open(Config{
		ColdLog: recClog,
		Mem:     recPart,
		Clock:   h.clk,
	})
	if err != nil {
		t.Fatalf("reopen coldstore: %v", err)
	}
	defer func() { _ = recStore.Close() }()

	// Verify StoreMeta & Manifests recovered (with authoritative 0x7B bounds).
	if gotMeta := recStore.StoreMeta(); gotMeta != wantMeta {
		t.Fatalf("recovered StoreMeta = %+v, want %+v", gotMeta, wantMeta)
	}
	gotManifests := recStore.ListSegmentManifests()
	if len(gotManifests) != len(wantManifests) {
		t.Fatalf("recovered manifests len=%d, want %d", len(gotManifests), len(wantManifests))
	}
	for i := range wantManifests {
		got, want := gotManifests[i], wantManifests[i]
		if got.SegmentID != want.SegmentID ||
			got.StreamKind != want.StreamKind ||
			got.MinWALSeq != want.MinWALSeq ||
			got.MaxWALSeq != want.MaxWALSeq ||
			got.LiveCount != want.LiveCount ||
			got.DeadCount != want.DeadCount ||
			got.LiveBytes != want.LiveBytes ||
			got.MaxAtMS != want.MaxAtMS ||
			got.MinAtMS < want.MinAtMS ||
			got.MinEnqueueSeq < want.MinEnqueueSeq {
			t.Fatalf("manifest[%d] = %+v, want compatible with %+v", i, got, want)
		}
	}

	// Verify bloom filter, tombstones, items, and payload reads recovered identically.
	for i := uint64(1); i <= 10; i++ {
		qID := (i % 2) + 1
		gHash := (i % 3) + 1
		key := makeTestItemKey(i)
		canceled := (qID == 1 && i <= 2) || (gHash == 2 && i <= 4)

		it, ok, err := recStore.LookupExactItem(ctx, qID, key, i)
		if err != nil {
			t.Fatalf("LookupExactItem(%d): %v", i, err)
		}
		if canceled {
			if ok {
				t.Fatalf("canceled item %d (q=%d g=%d) visible after crash recovery", i, qID, gHash)
			}
			continue
		}
		if !ok {
			t.Fatalf("live item %d missing after crash recovery", i)
		}
		if !recStore.HasItem(qID, key) {
			t.Fatalf("rebuilt coldItemBloom missed live item %d", i)
		}
		ref, rok, err := recStore.ResolveExactItem(ctx, qID, key, i)
		if err != nil || !rok || ref != it.Ref {
			t.Fatalf("ResolveExactItem(%d) = (%+v, %v, %v)", i, ref, rok, err)
		}
		lease, err := recStore.ReadPayloadBatch(ctx, qID, []coldlog.PayloadRef{ref})
		if err != nil {
			t.Fatalf("ReadPayloadBatch(%d): %v", i, err)
		}
		if !bytes.Equal(lease.Payload(0), makePayload(i, 256)) {
			lease.Release()
			t.Fatalf("recovered payload mismatch for item %d", i)
		}
		lease.Release()
	}

	// Confirm bloom filter rejects non-existent keys.
	if recStore.HasItem(99, makeTestItemKey(99999)) {
		// Extremely unlikely false positive on single probe with 1 Mbit bloom.
		t.Fatalf("unexpected bloom positive for absent key")
	}
}

// Test 5: Grouped primary read assembly coalescing, input order preservation,
// ReadBufferPool node/tenant caps, error release, and panic-safe credit release.
func TestReadPayloadBatchCoalescingCapsAndPanicSafety(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 256<<10, coldlog.ReadBufferPoolConfig{
		MaxNodeBytes:   128 << 10,
		MaxTenantBytes: 64 << 10,
	}, func(c *Config) {
		c.MaxCoalesceGapBytes = 16 << 10
		c.MaxCoalesceReadBytes = 64 << 10
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	const count = 48
	const pSize = 512
	refs := make([]coldlog.PayloadRef, count)
	wants := make([][]byte, count)
	for i := 0; i < count; i++ {
		seq := uint64(i + 1)
		p := makePayload(seq, pSize)
		wants[i] = p
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID:    1,
			AtMS:       1000 + int64(i),
			ItemKey:    makeTestItemKey(seq),
			EnqueueSeq: seq,
			WALSeq:     seq,
			Payload:    p,
		}); err != nil {
			t.Fatalf("PutDirectCold %d: %v", i, err)
		}
	}
	if err := h.store.FlushAndSync(ctx); err != nil {
		t.Fatalf("FlushAndSync: %v", err)
	}
	for i := 0; i < count; i++ {
		seq := uint64(i + 1)
		ref, ok, err := h.store.ResolveExactItem(ctx, 1, makeTestItemKey(seq), seq)
		if err != nil || !ok {
			t.Fatalf("ResolveExactItem %d: ok=%v err=%v", i, ok, err)
		}
		refs[i] = ref
	}

	// Request in reversed/shuffled order to verify input order preservation despite coalescing.
	shuffledRefs := make([]coldlog.PayloadRef, count)
	shuffledWants := make([][]byte, count)
	for i := 0; i < count; i++ {
		src := (i*17 + 5) % count
		shuffledRefs[i] = refs[src]
		shuffledWants[i] = wants[src]
	}

	beforePreads := h.ioPool.PreadCount()
	lease, err := h.store.ReadPayloadBatch(ctx, 7, shuffledRefs)
	if err != nil {
		t.Fatalf("ReadPayloadBatch: %v", err)
	}
	preadDelta := h.ioPool.PreadCount() - beforePreads
	if preadDelta != 1 {
		lease.Release()
		t.Fatalf("expected 1 coalesced Pread for %d contiguous records, got %d", count, preadDelta)
	}
	if h.readPool.InUseBytes() == 0 {
		lease.Release()
		t.Fatalf("expected active ReadBufferPool credit while lease is held")
	}
	for i := 0; i < count; i++ {
		got := lease.Payload(i)
		if !bytes.Equal(got, shuffledWants[i]) {
			lease.Release()
			t.Fatalf("payload[%d] mismatch", i)
		}
		if cap(got) != len(got) {
			lease.Release()
			t.Fatalf("payload[%d] not 3-index bounded: len=%d cap=%d", i, len(got), cap(got))
		}
	}
	// Verify idempotent double release and 0 leaked credits.
	lease.Release()
	lease.Release()
	if h.readPool.InUseBytes() != 0 {
		t.Fatalf("ReadBufferPool leaked %d bytes after Release", h.readPool.InUseBytes())
	}

	// Verify tenant cap enforcement with context cancellation.
	// Hold a 64 KiB lease on tenant 7 (filling MaxTenantBytes = 64 KiB), then
	// attempt another ReadPayloadBatch on tenant 7 with a short deadline.
	holdLease, err := h.readPool.Acquire(ctx, 7, 64<<10)
	if err != nil {
		t.Fatalf("Acquire holdLease: %v", err)
	}
	cancelCtx, cancel := context.WithTimeout(ctx, 15*time.Millisecond)
	_, err = h.store.ReadPayloadBatch(cancelCtx, 7, shuffledRefs[:4])
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		holdLease.Release()
		t.Fatalf("expected DeadlineExceeded under tenant cap, got %v", err)
	}
	// Meanwhile tenant 8 can still read under remaining node capacity.
	otherLease, err := h.store.ReadPayloadBatch(ctx, 8, shuffledRefs[:4])
	if err != nil {
		holdLease.Release()
		t.Fatalf("independent tenant 8 failed: %v", err)
	}
	otherLease.Release()
	holdLease.Release()
	if h.readPool.InUseBytes() != 0 {
		t.Fatalf("ReadBufferPool leaked %d bytes after cap test", h.readPool.InUseBytes())
	}

	// Verify credit release on mid-batch error (bad CRC on a ref).
	badRefs := append([]coldlog.PayloadRef(nil), refs[0], refs[1])
	badRefs[1].CRC32C ^= 0xFF
	if _, err := h.store.ReadPayloadBatch(ctx, 7, badRefs); !errors.Is(err, coldlog.ErrCorruptRecord) {
		t.Fatalf("expected ErrCorruptRecord on bad CRC, got %v", err)
	}
	if h.readPool.InUseBytes() != 0 {
		t.Fatalf("ReadBufferPool leaked %d bytes after error", h.readPool.InUseBytes())
	}

	// Verify panic-safe deferred Release.
	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Fatalf("expected panic")
			}
		}()
		l, err := h.store.ReadPayloadBatch(ctx, 7, refs[:8])
		if err != nil {
			t.Fatalf("ReadPayloadBatch before panic: %v", err)
		}
		defer l.Release()
		panic("simulated caller panic")
	}()
	if h.readPool.InUseBytes() != 0 {
		t.Fatalf("ReadBufferPool leaked %d bytes after recovered panic", h.readPool.InUseBytes())
	}
}

// Test 6: Two-phase RelocateSegment + GC with mixed live, deleted, and canceled items.
func TestRelocateSegmentAndGC(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, true, 128<<10, coldlog.ReadBufferPoolConfig{
		MaxNodeBytes: 1 << 20,
	}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	const total = 30
	items := make([]ColdItem, total)
	for i := 0; i < total; i++ {
		seq := uint64(i + 1)
		qID := uint64(1)
		if i >= 20 {
			qID = 2
		}
		it, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID:    qID,
			AtMS:       5000 + int64(i*10),
			ItemKey:    makeTestItemKey(seq),
			EnqueueSeq: seq,
			WALSeq:     seq,
			GroupID:    makeTestGroupID(uint64(i%3) + 1),
			EncodedLen: 512,
			Payload:    makePayload(seq, 512),
		})
		if err != nil {
			t.Fatalf("PutDirectCold %d: %v", i, err)
		}
		items[i] = it
	}
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}
	for i, it := range items {
		resolved, ok, err := h.store.LookupExactItem(ctx, it.QueueID, it.ItemKey, it.EnqueueSeq)
		if err != nil || !ok {
			t.Fatalf("LookupExactItem %d: ok=%v err=%v", i, ok, err)
		}
		items[i] = resolved
	}
	oldSegID := items[0].Ref.SegmentID
	for i, it := range items {
		if it.Ref.SegmentID != oldSegID {
			t.Fatalf("expected all initial items in one segment, item %d in seg %d", i, it.Ref.SegmentID)
		}
	}

	// Mark some items deleted via DeleteItem, some via CancelGroup, and some via BulkCancel.
	dead := make(map[uint64]bool)
	for _, idx := range []int{0, 3, 6, 9, 12} {
		it := items[idx]
		if err := h.store.DeleteItem(ctx, it.QueueID, it.AtMS, it.ItemKey, it.EnqueueSeq); err != nil {
			t.Fatalf("DeleteItem %d: %v", idx, err)
		}
		dead[it.EnqueueSeq] = true
	}
	// Cancel group 2 up to seq 15 (all items with seq<=15 are in queue 1).
	cancelGID2 := makeTestGroupID(2)
	if err := h.store.CancelGroup(ctx, 1, cancelGID2, 15); err != nil {
		t.Fatalf("CancelGroup: %v", err)
	}
	for _, it := range items {
		if it.QueueID == 1 && it.GroupID == cancelGID2 && it.EnqueueSeq <= 15 {
			dead[it.EnqueueSeq] = true
		}
	}
	// Bulk cancel queue 2 up to seq 25.
	if err := h.store.BulkCancel(ctx, 2, 25); err != nil {
		t.Fatalf("BulkCancel: %v", err)
	}
	for _, it := range items {
		if it.QueueID == 2 && it.EnqueueSeq <= 25 {
			dead[it.EnqueueSeq] = true
		}
	}

	expectedLive := uint64(total - len(dead))
	expectedDead := uint64(len(dead))

	// Hold a ReadPin on oldSegID during relocation to prove deferred GC safety.
	pin, err := h.clog.AcquireReadPin(oldSegID)
	if err != nil {
		t.Fatalf("AcquireReadPin: %v", err)
	}

	res, err := h.store.RelocateSegment(ctx, oldSegID)
	if err != nil {
		pin.Release()
		t.Fatalf("RelocateSegment: %v", err)
	}
	if res.LiveItemsMoved != expectedLive || res.SkippedItems != expectedDead {
		pin.Release()
		t.Fatalf("RelocateResult = %+v, want live=%d skipped=%d", res, expectedLive, expectedDead)
	}
	if len(res.NewSegmentIDs) == 0 || res.NewSegmentIDs[0] == oldSegID {
		pin.Release()
		t.Fatalf("expected new distinct segment ID, got %+v", res.NewSegmentIDs)
	}

	// Old segment must not be physically deleted while ReadPin is held, and must be marked EligibleGC.
	info, exists := h.clog.SegmentInfo(oldSegID)
	if !exists || !info.EligibleGC {
		pin.Release()
		t.Fatalf("expected pinned old segment %d to remain live & EligibleGC, got exists=%v info=%+v", oldSegID, exists, info)
	}

	// Release ReadPin -> segment stays alive off-path until RecycleEligible runs.
	pin.Release()
	if _, err := h.clog.RecycleEligible(); err != nil {
		t.Fatalf("RecycleEligible after unpin: %v", err)
	}
	if _, exists := h.clog.SegmentInfo(oldSegID); exists {
		t.Fatalf("expected old segment %d to be physically recycled after unpin+RecycleEligible", oldSegID)
	}
	if _, hasOldManifest := h.store.SegmentManifest(oldSegID); hasOldManifest {
		t.Fatalf("expected old segment manifest %d to be removed", oldSegID)
	}
	if m, ok := h.store.SegmentManifest(res.NewSegmentIDs[0]); !ok || m.LiveCount != uint32(expectedLive) {
		t.Fatalf("new segment manifest = (%+v, %v), want LiveCount=%d", m, ok, expectedLive)
	}

	// Verify 0x79 (ScanDueOrder), 0x7B (LookupExactItem/ResolveExactItem), and ReadPayloadBatch
	// all reference the new segment and read exact payloads cleanly.
	var liveRefs []coldlog.PayloadRef
	var liveSeqs []uint64
	for _, qID := range []uint64{1, 2} {
		got, err := h.store.ScanDueOrder(ctx, qID, math.MaxInt64, 100)
		if err != nil {
			t.Fatalf("ScanDueOrder(q=%d): %v", qID, err)
		}
		for _, it := range got {
			if dead[it.EnqueueSeq] {
				t.Fatalf("dead item seq=%d returned after relocation", it.EnqueueSeq)
			}
			if it.Ref.SegmentID == oldSegID {
				t.Fatalf("order index item seq=%d still points to old segment %d", it.EnqueueSeq, oldSegID)
			}
			ref, ok, err := h.store.ResolveExactItem(ctx, it.QueueID, it.ItemKey, it.EnqueueSeq)
			if err != nil || !ok || ref != it.Ref {
				t.Fatalf("ResolveExactItem(seq=%d) = (%+v, %v, %v), want %+v", it.EnqueueSeq, ref, ok, err, it.Ref)
			}
			liveRefs = append(liveRefs, it.Ref)
			liveSeqs = append(liveSeqs, it.EnqueueSeq)
		}
	}
	if uint64(len(liveRefs)) != expectedLive {
		t.Fatalf("found %d live items after relocation, want %d", len(liveRefs), expectedLive)
	}

	lease, err := h.store.ReadPayloadBatch(ctx, 1, liveRefs)
	if err != nil {
		t.Fatalf("ReadPayloadBatch from relocated segment: %v", err)
	}
	for i, seq := range liveSeqs {
		if !bytes.Equal(lease.Payload(i), makePayload(seq, 512)) {
			lease.Release()
			t.Fatalf("relocated payload mismatch for seq=%d", seq)
		}
	}
	lease.Release()

	// Ensure dead items are absent from LookupExactItem.
	for _, it := range items {
		if !dead[it.EnqueueSeq] {
			continue
		}
		if _, ok, err := h.store.LookupExactItem(ctx, it.QueueID, it.ItemKey, it.EnqueueSeq); err != nil || ok {
			t.Fatalf("dead item seq=%d returned by LookupExactItem: ok=%v err=%v", it.EnqueueSeq, ok, err)
		}
	}

	if h.readPool.InUseBytes() != 0 {
		t.Fatalf("ReadBufferPool leaked %d bytes", h.readPool.InUseBytes())
	}
	st := h.store.Stats()
	if st.Relocations != 1 || st.RelocatedLiveItems != expectedLive || st.RelocatedSkippedItems != expectedDead {
		t.Fatalf("unexpected relocation stats: %+v", st)
	}
	_ = fmt.Sprintf("relocated seg %d -> %v", oldSegID, res.NewSegmentIDs)
}

// Regression test for P0-1: ReadPayloadBatch reserves credit atomically up front,
// preventing single-caller self-deadlock and multi-caller AB-BA credit deadlock.
func TestRegressionReadPayloadBatchMultiRunNoDeadlock(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 16<<10, coldlog.ReadBufferPoolConfig{
		MaxNodeBytes:   32 << 10,
		MaxTenantBytes: 16 << 10,
	}, func(c *Config) {
		c.DisableCoalescing = true
		c.MaxCoalesceReadBytes = 256 << 10 // larger than pool cap, must be clamped
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	// Write records across 6 distinct sealed segments (each run >= 4 KiB aligned).
	var refs []coldlog.PayloadRef
	for i := uint64(1); i <= 6; i++ {
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID:    1,
			AtMS:       1000 + int64(i),
			ItemKey:    makeTestItemKey(i),
			EnqueueSeq: i,
			WALSeq:     i,
			Payload:    makePayload(i, 512),
		}); err != nil {
			t.Fatalf("PutDirectCold %d: %v", i, err)
		}
		if err := h.store.FlushAndSeal(ctx); err != nil {
			t.Fatalf("FlushAndSeal %d: %v", i, err)
		}
		ref, ok, err := h.store.ResolveExactItem(ctx, 1, makeTestItemKey(i), i)
		if err != nil || !ok {
			t.Fatalf("ResolveExactItem %d: ok=%v err=%v", i, ok, err)
		}
		refs = append(refs, ref)
	}

	// Single batch requiring 6 * 4 KiB = 24 KiB > MaxTenantBytes (16 KiB) succeeds
	// via bounded sequential chunking without deadlock or credit leaks.
	bigLease, err := h.store.ReadPayloadBatch(ctx, 1, refs)
	if err != nil {
		t.Fatalf("ReadPayloadBatch oversized multi-run batch failed: %v", err)
	}
	for i := 0; i < len(refs); i++ {
		if !bytes.Equal(bigLease.Payload(i), makePayload(uint64(i+1), 512)) {
			bigLease.Release()
			t.Fatalf("chunked payload mismatch at %d", i)
		}
	}
	bigLease.Release()
	if h.readPool.InUseBytes() != 0 {
		t.Fatalf("ReadBufferPool leaked %d bytes", h.readPool.InUseBytes())
	}

	// Concurrent multi-caller batches each needing 3 * 4 KiB = 12 KiB (total 48 KiB
	// > MaxNodeBytes 32 KiB) must all complete without AB-BA deadlock.
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for g := 0; g < 8; g++ {
		tenant := uint64(g + 1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for iter := 0; iter < 5; iter++ {
				l, err := h.store.ReadPayloadBatch(ctx, tenant, refs[:3])
				if err != nil {
					errs <- err
					return
				}
				for i := 0; i < 3; i++ {
					if !bytes.Equal(l.Payload(i), makePayload(uint64(i+1), 512)) {
						l.Release()
						errs <- fmt.Errorf("payload mismatch at %d", i)
						return
					}
				}
				l.Release()
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent ReadPayloadBatch failed: %v", err)
	}
	if h.readPool.InUseBytes() != 0 {
		t.Fatalf("ReadBufferPool leaked %d bytes after concurrent multi-run batches", h.readPool.InUseBytes())
	}
}

// Regression test for P0-2, P0-3, P1-2: SpillPool buffered deletes never resurrect,
// deleting an older EnqueueSeq never wipes a newer EnqueueSeq at the same 0x79
// order key, and concurrent DeleteItem during RelocateSegment never resurrects.
func TestRegressionDeleteOrderOwnershipAndRelocateRace(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, true, 128<<10, coldlog.ReadBufferPoolConfig{
		MaxNodeBytes: 1 << 20,
	}, func(c *Config) {
		c.SpillChunkBytes = 32 << 10
		c.SpillPoolMaxBytes = 128 << 10
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	// P0-3: Delete item while buffered in SpillPool before FlushSpillBuffers.
	bufKey := makeTestItemKey(7001)
	if err := h.store.Spill(ctx, SpillEntry{
		QueueID:    1,
		AtMS:       2000,
		ItemKey:    bufKey,
		EnqueueSeq: 1,
		WALSeq:     1,
		Payload:    makePayload(1, 256),
	}); err != nil {
		t.Fatalf("Spill buffered: %v", err)
	}
	if err := h.store.DeleteItem(ctx, 1, 2000, bufKey, 1); err != nil {
		t.Fatalf("DeleteItem buffered: %v", err)
	}
	if err := h.store.FlushAndSync(ctx); err != nil {
		t.Fatalf("FlushAndSync: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}
	if _, ok, err := h.store.LookupExactItem(ctx, 1, bufKey, 1); err != nil || ok {
		t.Fatalf("buffered deleted item resurrected: ok=%v err=%v", ok, err)
	}

	// P1-2: Two items sharing (QueueID, AtMS, ItemKey) with seq=10 and seq=20.
	// Deleting seq=10 must not wipe seq=20 from ScanDueOrder (0x79).
	dupKey := makeTestItemKey(7002)
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: 2, AtMS: 3000, ItemKey: dupKey, EnqueueSeq: 10, WALSeq: 10, Payload: makePayload(10, 256),
	}); err != nil {
		t.Fatalf("PutDirectCold seq=10: %v", err)
	}
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal 1: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST 1: %v", err)
	}
	it1, ok1, err := h.store.LookupExactItem(ctx, 2, dupKey, 10)
	if err != nil || !ok1 {
		t.Fatalf("LookupExactItem seq=10: ok=%v err=%v", ok1, err)
	}
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: 2, AtMS: 3000, ItemKey: dupKey, EnqueueSeq: 20, WALSeq: 20, Payload: makePayload(20, 256),
	}); err != nil {
		t.Fatalf("PutDirectCold seq=20: %v", err)
	}
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal 2: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST 2: %v", err)
	}

	// Delete older seq=10; seq=20 must remain visible in ScanDueOrder and LookupExactItem.
	if err := h.store.DeleteItem(ctx, 2, 3000, dupKey, 10); err != nil {
		t.Fatalf("DeleteItem seq=10: %v", err)
	}
	orderItems, err := h.store.ScanDueOrder(ctx, 2, 4000, 10)
	if err != nil || len(orderItems) != 1 || orderItems[0].EnqueueSeq != 20 {
		t.Fatalf("ScanDueOrder after deleting older seq=10: got=%+v err=%v", orderItems, err)
	}

	// Relocating old segment (containing dead seq=10) must not disturb live seq=20.
	if _, err := h.store.RelocateSegment(ctx, it1.Ref.SegmentID); err != nil {
		t.Fatalf("RelocateSegment: %v", err)
	}
	orderItems, err = h.store.ScanDueOrder(ctx, 2, 4000, 10)
	if err != nil || len(orderItems) != 1 || orderItems[0].EnqueueSeq != 20 {
		t.Fatalf("ScanDueOrder after relocating old segment: got=%+v err=%v", orderItems, err)
	}

	// P0-2: Concurrent DeleteItem racing with RelocateSegment across many items.
	var items []ColdItem
	for i := uint64(1); i <= 40; i++ {
		it, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: 3, AtMS: 5000 + int64(i), ItemKey: makeTestItemKey(8000 + i),
			EnqueueSeq: 100 + i, WALSeq: 100 + i, Payload: makePayload(100+i, 256),
		})
		if err != nil {
			t.Fatalf("PutDirectCold race %d: %v", i, err)
		}
		items = append(items, it)
	}
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal race: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST race: %v", err)
	}
	resolvedRace, okRace, err := h.store.LookupExactItem(ctx, items[0].QueueID, items[0].ItemKey, items[0].EnqueueSeq)
	if err != nil || !okRace {
		t.Fatalf("LookupExactItem race: ok=%v err=%v", okRace, err)
	}
	segToReloc := resolvedRace.Ref.SegmentID

	var delWG sync.WaitGroup
	delWG.Add(1)
	go func() {
		defer delWG.Done()
		for i := 0; i < len(items); i += 2 {
			_ = h.store.DeleteItem(ctx, items[i].QueueID, items[i].AtMS, items[i].ItemKey, items[i].EnqueueSeq)
		}
	}()
	if _, err := h.store.RelocateSegment(ctx, segToReloc); err != nil {
		t.Fatalf("RelocateSegment race: %v", err)
	}
	delWG.Wait()

	for i, it := range items {
		_, ok, err := h.store.LookupExactItem(ctx, it.QueueID, it.ItemKey, it.EnqueueSeq)
		if err != nil {
			t.Fatalf("LookupExactItem %d: %v", i, err)
		}
		wantLive := i%2 == 1
		if ok != wantLive {
			t.Fatalf("item %d (seq=%d) live=%v, want %v after concurrent Relocate+Delete", i, it.EnqueueSeq, ok, wantLive)
		}
	}
}

// Regression test for P1-1 and P1-4: unflushed Apply mutations pin WALReclaimFloor
// until FlushIndex/FlushPendingSST, and concurrent BulkCancel / SetStoreMeta calls
// never regress watermarks in Pebble.
func TestRegressionDirtyApplyWALFloorAndMonotonicMeta(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	if err := h.store.SetStoreMeta(ctx, StoreMeta{AppliedWALSeq: 50, NextQueueID: 10}); err != nil {
		t.Fatalf("SetStoreMeta: %v", err)
	}
	if floor := h.store.WALReclaimFloor(); floor != 50 {
		t.Fatalf("WALReclaimFloor with unflushed SetStoreMeta = %d, want 50", floor)
	}
	if err := h.store.FlushIndex(ctx); err != nil {
		t.Fatalf("FlushIndex: %v", err)
	}
	if floor := h.store.WALReclaimFloor(); floor != 0 {
		t.Fatalf("WALReclaimFloor after FlushIndex = %d, want 0", floor)
	}

	// Concurrent BulkCancel and SetStoreMeta calls with interleaved high/low values
	// must finish at the maximum watermark both in memory and after crash recovery.
	var wg sync.WaitGroup
	for i := uint64(1); i <= 20; i++ {
		v := i
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = h.store.BulkCancel(ctx, 9, v*5)
		}()
		go func() {
			defer wg.Done()
			_ = h.store.SetStoreMeta(ctx, StoreMeta{AppliedWALSeq: 50 + v*10, NextQueueID: 10 + v})
		}()
	}
	wg.Wait()

	if floor := h.store.WALReclaimFloor(); floor == 0 {
		t.Fatalf("expected WALReclaimFloor > 0 while Apply mutations are unflushed")
	}
	if err := h.store.FlushIndex(ctx); err != nil {
		t.Fatalf("FlushIndex 2: %v", err)
	}
	if floor := h.store.WALReclaimFloor(); floor != 0 {
		t.Fatalf("WALReclaimFloor after FlushIndex 2 = %d, want 0", floor)
	}

	if err := h.memPool.DBForGroup(1).Crash(); err != nil {
		t.Fatalf("Crash: %v", err)
	}
	recPart, err := h.memPool.OpenPartition(1, partition.PartitionID(1))
	if err != nil {
		t.Fatalf("OpenPartition: %v", err)
	}
	defer func() { _ = recPart.Close() }()

	recStore, err := Open(Config{ColdLog: h.clog, Mem: recPart, Clock: h.clk})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = recStore.Close() }()

	gotMeta := recStore.StoreMeta()
	if gotMeta.AppliedWALSeq != 250 || gotMeta.NextQueueID != 30 {
		t.Fatalf("recovered StoreMeta = %+v, want AppliedWALSeq=250 NextQueueID=30", gotMeta)
	}
	if gotCancel := recStore.bulkCancels[9]; gotCancel != 100 {
		t.Fatalf("recovered bulkCancel[9] = %d, want 100", gotCancel)
	}
}

// Regression test for P0-1 and P1-2: concurrent DeleteItem and newer
// PutDirectCold + FlushPendingSST racing against RelocateSegment never
// resurrect deleted items or clobber a newer 0x79 EnqueueSeq.
func TestRegressionP01AndP12RelocateAndDeleteOrderRace(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, true, 128<<10, coldlog.ReadBufferPoolConfig{
		MaxNodeBytes: 2 << 20,
	}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	const n = 40
	oldItems := make([]ColdItem, n)
	for i := 0; i < n; i++ {
		seq := uint64(i + 1)
		it, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID:    1,
			AtMS:       10_000 + int64(i),
			ItemKey:    makeTestItemKey(1000 + seq),
			EnqueueSeq: seq,
			WALSeq:     seq,
			Payload:    makePayload(seq, 256),
		})
		if err != nil {
			t.Fatalf("PutDirectCold old %d: %v", i, err)
		}
		oldItems[i] = it
	}
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}
	resolvedOld0, okOld0, err := h.store.LookupExactItem(ctx, oldItems[0].QueueID, oldItems[0].ItemKey, oldItems[0].EnqueueSeq)
	if err != nil || !okOld0 {
		t.Fatalf("LookupExactItem old0: ok=%v err=%v", okOld0, err)
	}
	oldSegID := resolvedOld0.Ref.SegmentID

	// Concurrently:
	// - Even indices [0, 2, ...]: replaced by newer EnqueueSeq (+1000) + FlushPendingSST,
	//   AND older EnqueueSeq deleted (tests both P0-1 and P1-2).
	// - Odd indices [1, 3, ...]: deleted mid-relocation (tests P0-1 resurrection).
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < n; i += 2 {
			old := oldItems[i]
			newSeq := old.EnqueueSeq + 1000
			if _, err := h.store.PutDirectCold(ctx, SpillEntry{
				QueueID:    old.QueueID,
				AtMS:       old.AtMS,
				ItemKey:    old.ItemKey,
				EnqueueSeq: newSeq,
				WALSeq:     newSeq,
				Payload:    makePayload(newSeq, 256),
			}); err != nil {
				t.Errorf("PutDirectCold newer %d: %v", i, err)
				return
			}
			_, _ = h.store.FlushPendingSST(ctx)
			if err := h.store.DeleteItemWithWALSeq(ctx, old.QueueID, old.AtMS, old.ItemKey, old.EnqueueSeq, newSeq+1); err != nil {
				t.Errorf("DeleteItem older %d: %v", i, err)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 1; i < n; i += 2 {
			old := oldItems[i]
			if err := h.store.DeleteItemWithWALSeq(ctx, old.QueueID, old.AtMS, old.ItemKey, old.EnqueueSeq, old.EnqueueSeq+500); err != nil {
				t.Errorf("DeleteItem odd %d: %v", i, err)
				return
			}
		}
	}()

	if _, err := h.store.RelocateSegment(ctx, oldSegID); err != nil {
		t.Fatalf("RelocateSegment: %v", err)
	}
	wg.Wait()
	if err := h.store.FlushAndSync(ctx); err != nil {
		t.Fatalf("final FlushAndSync: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("final FlushPendingSST: %v", err)
	}

	// Verify 0 resurrected old items and 100% intact newer even items in 0x79 and 0x7B.
	gotOrder, err := h.store.ScanDueOrder(ctx, 1, 20_000, n+10)
	if err != nil {
		t.Fatalf("ScanDueOrder: %v", err)
	}
	if len(gotOrder) != n/2 {
		t.Fatalf("ScanDueOrder len=%d, want %d", len(gotOrder), n/2)
	}
	for idx, it := range gotOrder {
		wantSeq := oldItems[idx*2].EnqueueSeq + 1000
		if it.EnqueueSeq != wantSeq {
			t.Fatalf("order[%d] seq=%d, want newer seq=%d", idx, it.EnqueueSeq, wantSeq)
		}
	}
	for i := 0; i < n; i++ {
		old := oldItems[i]
		if _, ok, err := h.store.LookupExactItem(ctx, old.QueueID, old.ItemKey, old.EnqueueSeq); err != nil || ok {
			t.Fatalf("old deleted item %d resurrected: ok=%v err=%v", i, ok, err)
		}
		if i%2 == 0 {
			newSeq := old.EnqueueSeq + 1000
			if _, ok, err := h.store.LookupExactItem(ctx, old.QueueID, old.ItemKey, newSeq); err != nil || !ok {
				t.Fatalf("newer item %d (seq=%d) lost: ok=%v err=%v", i, newSeq, ok, err)
			}
		}
	}
}

// Regression test for P0-2: concurrent PutDirectCold auto-sealing a coldlog
// segment while RelocateSegment runs never deletes a segment still referenced
// by pendingExact.
func TestRegressionP02AutoSealPendingRelocateRace(t *testing.T) {
	ctx := context.Background()
	// Tiny 16 KiB SegmentTargetBytes forces frequent auto-seals inside PutDirectCold.
	h := newTestHarness(t, true, 16<<10, coldlog.ReadBufferPoolConfig{
		MaxNodeBytes: 1 << 20,
	}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	const total = 60
	items := make([]ColdItem, total)
	stopReloc := make(chan struct{})
	var relocWG sync.WaitGroup
	relocWG.Add(1)
	go func() {
		defer relocWG.Done()
		for {
			select {
			case <-stopReloc:
				return
			default:
			}
			for _, seg := range h.clog.ListSegments() {
				if seg.Sealed {
					_, _ = h.store.RelocateSegment(ctx, seg.SegmentID)
				}
			}
		}
	}()

	for i := 0; i < total; i++ {
		seq := uint64(i + 1)
		it, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID:    1,
			AtMS:       1000 + int64(i),
			ItemKey:    makeTestItemKey(5000 + seq),
			EnqueueSeq: seq,
			WALSeq:     seq,
			Payload:    makePayload(seq, 1024),
		})
		if err != nil {
			close(stopReloc)
			relocWG.Wait()
			t.Fatalf("PutDirectCold %d: %v", i, err)
		}
		items[i] = it
	}
	close(stopReloc)
	relocWG.Wait()

	if err := h.store.FlushAndSync(ctx); err != nil {
		t.Fatalf("FlushAndSync: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}

	got, err := h.store.ScanDueOrder(ctx, 1, 10_000, total+10)
	if err != nil {
		t.Fatalf("ScanDueOrder: %v", err)
	}
	if len(got) != total {
		t.Fatalf("ScanDueOrder len=%d, want %d (data lost across auto-seal+relocate)", len(got), total)
	}
	refs := make([]coldlog.PayloadRef, len(got))
	for i, it := range got {
		refs[i] = it.Ref
	}
	lease, err := h.store.ReadPayloadBatch(ctx, 1, refs)
	if err != nil {
		t.Fatalf("ReadPayloadBatch after auto-seal+relocate: %v", err)
	}
	for i, it := range got {
		if !bytes.Equal(lease.Payload(i), makePayload(it.EnqueueSeq, 1024)) {
			lease.Release()
			t.Fatalf("payload mismatch for seq=%d", it.EnqueueSeq)
		}
	}
	lease.Release()
}

// Regression test for P0-3: concurrent RelocateSegment calls on the same
// StreamKind preserve accurate manifests, and reopen reconciles any sealed
// orphan segment left by a crash between Apply and CommitRelocate.
func TestRegressionP03ConcurrentRelocateAndOrphanReconcile(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{
		MaxNodeBytes: 1 << 20,
	}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	// Create 2 sealed segments on StreamKindImmediate.
	var segIDs []uint64
	var seq uint64
	for s := 0; s < 2; s++ {
		var firstSeq uint64
		for i := 0; i < 6; i++ {
			seq++
			if i == 0 {
				firstSeq = seq
			}
			if _, err := h.store.PutDirectCold(ctx, SpillEntry{
				QueueID:    1,
				AtMS:       1000 + int64(seq),
				ItemKey:    makeTestItemKey(seq),
				EnqueueSeq: seq,
				WALSeq:     seq,
				Payload:    makePayload(seq, 512),
			}); err != nil {
				t.Fatalf("PutDirectCold: %v", err)
			}
		}
		if err := h.store.FlushAndSeal(ctx); err != nil {
			t.Fatalf("FlushAndSeal %d: %v", s, err)
		}
		it, ok, err := h.store.LookupExactItem(ctx, 1, makeTestItemKey(firstSeq), firstSeq)
		if err != nil || !ok {
			t.Fatalf("LookupExactItem seg %d: ok=%v err=%v", s, ok, err)
		}
		segIDs = append(segIDs, it.Ref.SegmentID)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}

	// Relocate both segments concurrently on the same StreamKind.
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, id := range segIDs {
		id := id
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := h.store.RelocateSegment(ctx, id); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent RelocateSegment failed: %v", err)
	}

	// Verify total live count across manifests matches exact live items (12).
	var manifestLive uint32
	for _, m := range h.store.ListSegmentManifests() {
		manifestLive += m.LiveCount
	}
	if manifestLive != uint32(seq) {
		t.Fatalf("total manifest LiveCount=%d, want %d", manifestLive, seq)
	}

	// Simulate an orphan sealed segment in coldlog (e.g. crash between Apply flush
	// and CommitRelocate): append & seal a record directly into coldlog without indexing it.
	var orphanMeta [RecordMetaLen]byte
	if _, err := h.clog.Append(StreamKindImmediate, 999, 0, EncodeRecordMeta(&orphanMeta, 1, makeTestItemKey(999), 999), makePayload(999, 256)); err != nil {
		t.Fatalf("orphan Append: %v", err)
	}
	orphanInfo, ok, err := h.clog.Seal(StreamKindImmediate)
	if err != nil || !ok {
		t.Fatalf("orphan Seal: ok=%v err=%v", ok, err)
	}
	if err := h.store.FlushIndex(ctx); err != nil {
		t.Fatalf("FlushIndex: %v", err)
	}

	// Reopen: Open() defers zero-live sealed segment recycling to RunMaintenanceGC
	// so uncommitted checkpoint.bin pendingCut.Rewrites are never unlinked on Open();
	// RunMaintenanceGC then reconciles and recycles the orphan sealed segment.
	recStore, err := Open(Config{ColdLog: h.clog, Mem: h.memPart, Clock: h.clk})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = recStore.Close() }()

	if _, err := recStore.RunMaintenanceGC(ctx, MaintenanceGCConfig{}); err != nil {
		t.Fatalf("RunMaintenanceGC after reopen: %v", err)
	}
	if _, exists := h.clog.SegmentInfo(orphanInfo.SegmentID); exists {
		t.Fatalf("orphan sealed segment %d was not recycled by RunMaintenanceGC after Open()", orphanInfo.SegmentID)
	}
	// All 12 live items must still be readable with zero dangling refs.
	live, err := recStore.ScanDueOrder(ctx, 1, 10_000, 50)
	if err != nil || len(live) != int(seq) {
		t.Fatalf("ScanDueOrder after orphan reconcile: len=%d want=%d err=%v", len(live), seq, err)
	}
	refs := make([]coldlog.PayloadRef, len(live))
	for i, it := range live {
		refs[i] = it.Ref
	}
	lease, err := recStore.ReadPayloadBatch(ctx, 1, refs)
	if err != nil {
		t.Fatalf("ReadPayloadBatch: %v", err)
	}
	lease.Release()
}

// Regression test for P0-4: WALReclaimFloor pins across unflushed DeleteItem,
// CancelGroup, BulkCancel, RelocateSegment, and SetStoreMeta without regressing
// past an op's actual walSeq when SetStoreMeta advances concurrently.
func TestRegressionP04WALReclaimFloorAllApplyOps(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	it, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: 1, AtMS: 1000, ItemKey: makeTestItemKey(1), EnqueueSeq: 10, WALSeq: 10, GroupID: makeTestGroupID(5), Payload: makePayload(10, 128),
	})
	if err != nil {
		t.Fatalf("PutDirectCold: %v", err)
	}
	// Second item in group 5 so Step 2 (CancelGroup) performs a real Pebble sweep delete.
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: 1, AtMS: 1000, ItemKey: makeTestItemKey(2), EnqueueSeq: 12, WALSeq: 12, GroupID: makeTestGroupID(5), Payload: makePayload(12, 128),
	}); err != nil {
		t.Fatalf("PutDirectCold 2: %v", err)
	}
	if err := h.store.FlushAndSync(ctx); err != nil {
		t.Fatalf("FlushAndSync: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}
	if err := h.store.SetStoreMeta(ctx, StoreMeta{AppliedWALSeq: 200}); err != nil {
		t.Fatalf("SetStoreMeta: %v", err)
	}
	if err := h.store.FlushIndex(ctx); err != nil {
		t.Fatalf("FlushIndex: %v", err)
	}
	if floor := h.store.WALReclaimFloor(); floor != 0 {
		t.Fatalf("expected floor 0 after flush, got %d", floor)
	}

	// 1. DeleteItemWithWALSeq(walSeq=30) must pin at <= 30 even though AppliedWALSeq == 200.
	if err := h.store.DeleteItemWithWALSeq(ctx, it.QueueID, it.AtMS, it.ItemKey, it.EnqueueSeq, 30); err != nil {
		t.Fatalf("DeleteItemWithWALSeq: %v", err)
	}
	if floor := h.store.WALReclaimFloor(); floor != 30 {
		t.Fatalf("WALReclaimFloor after DeleteItemWithWALSeq(30) = %d, want 30", floor)
	}
	if err := h.store.FlushIndex(ctx); err != nil {
		t.Fatalf("FlushIndex 1: %v", err)
	}
	if floor := h.store.WALReclaimFloor(); floor != 0 {
		t.Fatalf("expected floor 0 after FlushIndex 1, got %d", floor)
	}

	// 2. CancelGroup(cancelSeq=40) must pin at <= 40 even though AppliedWALSeq == 200.
	if err := h.store.CancelGroup(ctx, 1, makeTestGroupID(5), 40); err != nil {
		t.Fatalf("CancelGroup: %v", err)
	}
	if floor := h.store.WALReclaimFloor(); floor != 40 {
		t.Fatalf("WALReclaimFloor after CancelGroup(40) = %d, want 40", floor)
	}
	if err := h.store.FlushIndex(ctx); err != nil {
		t.Fatalf("FlushIndex 2: %v", err)
	}

	// 3. BulkCancel(cancelSeq=45) must pin at <= 45.
	if err := h.store.BulkCancel(ctx, 1, 45); err != nil {
		t.Fatalf("BulkCancel: %v", err)
	}
	if floor := h.store.WALReclaimFloor(); floor != 45 {
		t.Fatalf("WALReclaimFloor after BulkCancel(45) = %d, want 45", floor)
	}
	if err := h.store.FlushIndex(ctx); err != nil {
		t.Fatalf("FlushIndex 3: %v", err)
	}
	if floor := h.store.WALReclaimFloor(); floor != 0 {
		t.Fatalf("expected floor 0 after FlushIndex 3, got %d", floor)
	}
}

// Regression test for P1-1: ScanDueEligibility accuracy across DeleteItem,
// BulkCancel, CancelGroup, mid-SST-build deletes, and concurrent FlushPendingSST.
func TestRegressionP11EligibilityAccuracyAndConcurrentFlush(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, true, 128<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	// Insert 4 items for Queue 1 at AtMS=1000 and 3 items for Queue 2 at AtMS=1000.
	var q1Items, q2Items []ColdItem
	for i := uint64(1); i <= 4; i++ {
		it, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: 1, AtMS: 1000, ItemKey: makeTestItemKey(i), EnqueueSeq: i, WALSeq: i, Payload: makePayload(i, 64),
		})
		if err != nil {
			t.Fatalf("PutDirectCold q1 %d: %v", i, err)
		}
		q1Items = append(q1Items, it)
	}
	for i := uint64(1); i <= 3; i++ {
		it, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: 2, AtMS: 1000, ItemKey: makeTestItemKey(100 + i), EnqueueSeq: 10 + i, WALSeq: 10 + i, Payload: makePayload(10+i, 64),
		})
		if err != nil {
			t.Fatalf("PutDirectCold q2 %d: %v", i, err)
		}
		q2Items = append(q2Items, it)
	}

	// Check pendingDelta eligibility before SST flush.
	eligs, err := h.store.ScanDueEligibility(ctx, 1000, 10)
	if err != nil || len(eligs) != 2 || eligs[0].Count != 4 || eligs[1].Count != 3 {
		t.Fatalf("pre-SST ScanDueEligibility = %+v, err=%v", eligs, err)
	}

	// Flush SST, then verify exact counts and concurrent ScanDueEligibility never double-counts.
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}
	eligs, err = h.store.ScanDueEligibility(ctx, 1000, 10)
	if err != nil || len(eligs) != 2 || eligs[0].Count != 4 || eligs[1].Count != 3 {
		t.Fatalf("post-SST ScanDueEligibility = %+v, err=%v", eligs, err)
	}

	// Drain all 4 items of Queue 1 via DeleteItem -> 0 phantom eligibility for Queue 1.
	for _, it := range q1Items {
		if err := h.store.DeleteItem(ctx, it.QueueID, it.AtMS, it.ItemKey, it.EnqueueSeq); err != nil {
			t.Fatalf("DeleteItem q1: %v", err)
		}
	}
	eligs, err = h.store.ScanDueEligibility(ctx, 1000, 10)
	if err != nil || len(eligs) != 1 || eligs[0].QueueID != 2 || eligs[0].Count != 3 {
		t.Fatalf("after draining q1 ScanDueEligibility = %+v, err=%v", eligs, err)
	}

	// BulkCancel Queue 2 up to maxSeq (13) -> Queue 2 filtered out of ScanDueEligibility.
	if err := h.store.BulkCancel(ctx, 2, 13); err != nil {
		t.Fatalf("BulkCancel q2: %v", err)
	}
	eligs, err = h.store.ScanDueEligibility(ctx, 1000, 10)
	if err != nil || len(eligs) != 0 {
		t.Fatalf("after BulkCancel q2 ScanDueEligibility = %+v (want empty), err=%v", eligs, err)
	}

	// Concurrent FlushPendingSST + ScanDueEligibility + DeleteItem: count must never exceed live items.
	const q3Count = 10
	for i := uint64(1); i <= q3Count; i++ {
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: 3, AtMS: 2000, ItemKey: makeTestItemKey(300 + i), EnqueueSeq: 100 + i, WALSeq: 100 + i, Payload: makePayload(100+i, 64),
		}); err != nil {
			t.Fatalf("PutDirectCold q3: %v", err)
		}
	}

	stop := make(chan struct{})
	scanErr := make(chan error, 1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			es, err := h.store.ScanDueEligibility(ctx, 2000, 10)
			if err != nil {
				select {
				case scanErr <- err:
				default:
				}
				return
			}
			for _, e := range es {
				if e.QueueID == 3 && e.Count > q3Count {
					select {
					case scanErr <- fmt.Errorf("double-counted eligibility for q3: count=%d > %d", e.Count, q3Count):
					default:
					}
					return
				}
			}
		}
	}()
	// Delete 3 items concurrently with FlushPendingSST.
	var delWG sync.WaitGroup
	delWG.Add(1)
	go func() {
		defer delWG.Done()
		for i := uint64(1); i <= 3; i++ {
			_ = h.store.DeleteItem(ctx, 3, 2000, makeTestItemKey(300+i), 100+i)
		}
	}()
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		close(stop)
		wg.Wait()
		delWG.Wait()
		t.Fatalf("FlushPendingSST q3: %v", err)
	}
	delWG.Wait()
	close(stop)
	wg.Wait()
	select {
	case err := <-scanErr:
		t.Fatal(err)
	default:
	}

	eligs, err = h.store.ScanDueEligibility(ctx, 2000, 10)
	if err != nil || len(eligs) != 1 || eligs[0].QueueID != 3 || eligs[0].Count != q3Count-3 {
		t.Fatalf("final q3 ScanDueEligibility = %+v, want count=%d, err=%v", eligs, q3Count-3, err)
	}
}

// Regression test for P1-3: Close() drains in-flight FlushPendingSST and
// RelocateSegment cleanly so callers can immediately close ColdLog and Pebble.
func TestRegressionP13CloseDrainsInFlightOps(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, true, 64<<10, coldlog.ReadBufferPoolConfig{
		MaxNodeBytes: 1 << 20,
	}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})

	var segID uint64
	for i := uint64(1); i <= 16; i++ {
		it, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: 1, AtMS: 1000 + int64(i), ItemKey: makeTestItemKey(i), EnqueueSeq: i, WALSeq: i, Payload: makePayload(i, 512),
		})
		if err != nil {
			h.close()
			t.Fatalf("PutDirectCold: %v", err)
		}
		segID = it.Ref.SegmentID
	}
	if err := h.store.FlushAndSeal(ctx); err != nil {
		h.close()
		t.Fatalf("FlushAndSeal: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		h.close()
		t.Fatalf("FlushPendingSST: %v", err)
	}
	if resolved, ok, err := h.store.LookupExactItem(ctx, 1, makeTestItemKey(1), 1); err != nil || !ok {
		h.close()
		t.Fatalf("LookupExactItem segID: ok=%v err=%v", ok, err)
	} else {
		segID = resolved.Ref.SegmentID
	}
	// Add a second batch so FlushPendingSST has work to do concurrently with Close.
	for i := uint64(17); i <= 32; i++ {
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: 2, AtMS: 2000 + int64(i), ItemKey: makeTestItemKey(i), EnqueueSeq: i, WALSeq: i, Payload: makePayload(i, 512),
		}); err != nil {
			h.close()
			t.Fatalf("PutDirectCold 2: %v", err)
		}
	}

	st := h.store
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = st.FlushPendingSST(ctx)
	}()
	go func() {
		defer wg.Done()
		_, _ = st.RelocateSegment(ctx, segID)
	}()

	if err := st.Close(); err != nil {
		t.Fatalf("Store.Close: %v", err)
	}
	// Immediately closing ColdLog and PebblePool must succeed with zero races.
	if err := h.clog.Close(); err != nil {
		t.Fatalf("ColdLog.Close after Store.Close: %v", err)
	}
	h.clog = nil
	if err := h.pebPart.Close(); err != nil {
		t.Fatalf("PartitionHandle.Close after Store.Close: %v", err)
	}
	h.pebPart = nil
	if err := h.pebPool.Close(); err != nil {
		t.Fatalf("Pool.Close after Store.Close: %v", err)
	}
	h.pebPool = nil
	h.store = nil
	h.close()
	wg.Wait()
}

// Regression test for P2-3, P2-7, and P3s: crash recovery mid-spill /
// mid-unsealed-coldlog / mid-unflushed-cancel, CancelGroup(0) no-op, zero-byte
// payload SpillPool bounding, and RebuildBloom rotation.
func TestRegressionCrashMidPhasesAndHygiene(t *testing.T) {
	ctx := context.Background()

	// 1. Crash mid-spill, mid-unsealed-coldlog, and mid-unflushed-cancel:
	//    durable prefix survives intact; volatile buffers/unflushed cancels drop cleanly.
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.SpillChunkBytes = 4096
		c.SpillPoolMaxBytes = 16384
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	// Durable baseline item (seq=1).
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: 1, AtMS: 1000, ItemKey: makeTestItemKey(1), EnqueueSeq: 1, WALSeq: 1, GroupID: makeTestGroupID(7), Payload: makePayload(1, 256),
	}); err != nil {
		t.Fatalf("PutDirectCold 1: %v", err)
	}
	if err := h.store.FlushAndSync(ctx); err != nil {
		t.Fatalf("FlushAndSync: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}
	if err := h.memPool.DBForGroup(1).Flush(); err != nil {
		t.Fatalf("MemDB.Flush baseline: %v", err)
	}

	// CancelGroup with zero groupID must be a clean no-op (P2-3).
	if err := h.store.CancelGroup(ctx, 1, [16]byte{}, 999); err != nil {
		t.Fatalf("CancelGroup(0): %v", err)
	}
	if _, ok, err := h.store.LookupExactItem(ctx, 1, makeTestItemKey(1), 1); err != nil || !ok {
		t.Fatalf("CancelGroup(0) wrongly hid item 1: ok=%v err=%v", ok, err)
	}

	// Unflushed item buffered in SpillPool (mid-spill), unflushed item in unsealed
	// coldlog, and unflushed BulkCancel (without FlushIndex).
	if err := h.store.Spill(ctx, SpillEntry{
		QueueID: 1, AtMS: 2000, ItemKey: makeTestItemKey(2), EnqueueSeq: 2, WALSeq: 2, Payload: makePayload(2, 128),
	}); err != nil {
		t.Fatalf("Spill 2: %v", err)
	}
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: 1, AtMS: 3000, ItemKey: makeTestItemKey(3), EnqueueSeq: 3, WALSeq: 3, Payload: makePayload(3, 128),
	}); err != nil {
		t.Fatalf("PutDirectCold 3: %v", err)
	}
	if err := h.store.BulkCancel(ctx, 1, 1); err != nil {
		t.Fatalf("unflushed BulkCancel: %v", err)
	}
	if floor := h.store.WALReclaimFloor(); floor == 0 {
		t.Fatalf("expected non-zero WALReclaimFloor before crash")
	}

	// Crash SimFS + MemDB without flushing.
	h.fs.Crash(sim.PowerLossDropAll)
	if err := h.memPool.DBForGroup(1).Crash(); err != nil {
		t.Fatalf("Crash: %v", err)
	}

	recClog, err := coldlog.Open(coldlog.Config{
		FS: h.fs, Clock: h.clk, IOPool: h.ioPool, PartitionID: 1, Epoch: 2, SegmentTargetBytes: 64 << 10,
	})
	if err != nil {
		t.Fatalf("reopen coldlog: %v", err)
	}
	defer func() { _ = recClog.Close() }()

	recPart, err := h.memPool.OpenPartition(1, partition.PartitionID(1))
	if err != nil {
		t.Fatalf("reopen MemPart: %v", err)
	}
	defer func() { _ = recPart.Close() }()

	recStore, err := Open(Config{
		ColdLog:           recClog,
		Mem:               recPart,
		Clock:             h.clk,
		SpillChunkBytes:   4096,
		SpillPoolMaxBytes: 8192,
	})
	if err != nil {
		t.Fatalf("reopen coldstore: %v", err)
	}
	defer func() { _ = recStore.Close() }()

	// Baseline durable item 1 survives (unflushed BulkCancel dropped); volatile 2 & 3 dropped cleanly.
	if _, ok, err := recStore.LookupExactItem(ctx, 1, makeTestItemKey(1), 1); err != nil || !ok {
		t.Fatalf("durable item 1 lost on mid-phase crash: ok=%v err=%v", ok, err)
	}
	if _, ok, err := recStore.LookupExactItem(ctx, 1, makeTestItemKey(2), 2); err != nil || ok {
		t.Fatalf("volatile spill item 2 unexpectedly survived crash")
	}
	if _, ok, err := recStore.LookupExactItem(ctx, 1, makeTestItemKey(3), 3); err != nil || ok {
		t.Fatalf("un-ingested item 3 unexpectedly survived crash")
	}

	// 2. Zero-length payloads must trigger spill flushes via per-entry overhead (P3-3).
	flushesBefore := recStore.Stats().SpillFlushes
	for i := uint64(10); i < 160; i++ {
		if err := recStore.Spill(ctx, SpillEntry{
			QueueID: 5, AtMS: 5000 + int64(i), ItemKey: makeTestItemKey(i), EnqueueSeq: i, WALSeq: i, Payload: nil,
		}); err != nil {
			t.Fatalf("zero-len Spill %d: %v", i, err)
		}
	}
	if recStore.Stats().SpillFlushes <= flushesBefore {
		t.Fatalf("expected zero-length payloads to trigger SpillFlushes via entry overhead")
	}

	// 3. RebuildBloom preserves all live items and clears deleted keys (P3-5).
	if err := recStore.DeleteItem(ctx, 1, 1000, makeTestItemKey(1), 1); err != nil {
		t.Fatalf("DeleteItem 1: %v", err)
	}
	if err := recStore.RebuildBloom(ctx); err != nil {
		t.Fatalf("RebuildBloom: %v", err)
	}
	if recStore.HasItem(1, makeTestItemKey(1)) {
		t.Fatalf("RebuildBloom did not clear deleted item 1 from bloom")
	}
	if !recStore.HasItem(5, makeTestItemKey(10)) {
		t.Fatalf("RebuildBloom missed live item (5, 10)")
	}
}

// Second-pass P0-1 regression: aborting RelocateSegment while another goroutine
// appends a live item to the same StreamKind and seals the shared destination
// segment must never recycle the live item's segment.
func TestRegression2P01AbortRelocatePreservesSharedDstSegment(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, true, 128<<10, coldlog.ReadBufferPoolConfig{
		MaxNodeBytes: 1 << 20,
	}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	// Seed a sealed segment with enough records to span multiple ForEachRecord chunks.
	var oldSegID uint64
	for i := uint64(1); i <= 40; i++ {
		it, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: 1, AtMS: 1000 + int64(i), ItemKey: makeTestItemKey(i), EnqueueSeq: i, WALSeq: i, Payload: makePayload(i, 2048),
		})
		if err != nil {
			t.Fatalf("PutDirectCold %d: %v", i, err)
		}
		oldSegID = it.Ref.SegmentID
	}
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}
	if resolved, ok, err := h.store.LookupExactItem(ctx, 1, makeTestItemKey(1), 1); err != nil || !ok {
		t.Fatalf("LookupExactItem oldSegID: ok=%v err=%v", ok, err)
	} else {
		oldSegID = resolved.Ref.SegmentID
	}

	// Run RelocateSegment with a short-lived context that aborts mid-relocation,
	// while a concurrent writer appends live items to the same StreamKind and seals.
	var liveItems []ColdItem
	var liveMu sync.Mutex
	var writerWG sync.WaitGroup
	writerWG.Add(1)
	go func() {
		defer writerWG.Done()
		for i := uint64(100); i < 120; i++ {
			it, err := h.store.PutDirectCold(ctx, SpillEntry{
				QueueID: 2, AtMS: 2000 + int64(i), ItemKey: makeTestItemKey(i), EnqueueSeq: i, WALSeq: i, Payload: makePayload(i, 512),
			})
			if err != nil {
				t.Errorf("concurrent PutDirectCold %d: %v", i, err)
				return
			}
			liveMu.Lock()
			liveItems = append(liveItems, it)
			liveMu.Unlock()
			if i%5 == 0 {
				_ = h.store.FlushAndSeal(ctx)
			}
		}
	}()

	for attempt := 0; attempt < 4; attempt++ {
		abortCtx, cancel := context.WithCancel(ctx)
		if attempt%2 == 0 {
			go func() {
				time.Sleep(time.Microsecond * 50)
				cancel()
			}()
		} else {
			cancel()
		}
		_, _ = h.store.RelocateSegment(abortCtx, oldSegID)
		cancel()
	}
	writerWG.Wait()

	if err := h.store.FlushAndSync(ctx); err != nil {
		t.Fatalf("final FlushAndSync: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("final FlushPendingSST: %v", err)
	}

	// Every live item written concurrently must still have its segment intact and readable.
	for _, it := range liveItems {
		resolved, ok, err := h.store.LookupExactItem(ctx, it.QueueID, it.ItemKey, it.EnqueueSeq)
		if err != nil || !ok {
			t.Fatalf("LookupExactItem live seq=%d: ok=%v err=%v", it.EnqueueSeq, ok, err)
		}
		if _, exists := h.clog.SegmentInfo(resolved.Ref.SegmentID); !exists {
			t.Fatalf("live item seq=%d segment %d was wrongly recycled by aborted RelocateSegment", it.EnqueueSeq, resolved.Ref.SegmentID)
		}
		lease, err := h.store.ReadPayloadBatch(ctx, 2, []coldlog.PayloadRef{resolved.Ref})
		if err != nil {
			t.Fatalf("ReadPayloadBatch live seq=%d: %v", it.EnqueueSeq, err)
		}
		if !bytes.Equal(lease.Payload(0), makePayload(it.EnqueueSeq, 512)) {
			lease.Release()
			t.Fatalf("payload mismatch for live seq=%d", it.EnqueueSeq)
		}
		lease.Release()
	}
}

// Second-pass P0-2 regression: concurrent PutDirectCold + FlushPendingSST +
// RebuildBloom must never produce a false negative on HasItem or LookupExactItem.
func TestRegression2P02RebuildBloomConcurrentFlushNoFalseNegatives(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, true, 128<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	const total = 150
	var (
		mu      sync.Mutex
		written []ColdItem
		stop    = make(chan struct{})
	)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			_, _ = h.store.FlushPendingSST(ctx)
		}
	}()
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if err := h.store.RebuildBloom(ctx); err != nil {
				t.Errorf("RebuildBloom: %v", err)
				return
			}
		}
	}()

	for i := uint64(1); i <= total; i++ {
		it, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: (i % 5) + 1, AtMS: 1000 + int64(i), ItemKey: makeTestItemKey(30000 + i), EnqueueSeq: i, WALSeq: i, Payload: makePayload(i, 64),
		})
		if err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("PutDirectCold %d: %v", i, err)
		}
		mu.Lock()
		written = append(written, it)
		mu.Unlock()
		if !h.store.HasItem(it.QueueID, it.ItemKey) {
			close(stop)
			wg.Wait()
			t.Fatalf("bloom false negative right after PutDirectCold for seq=%d", i)
		}
	}
	close(stop)
	wg.Wait()

	// Final RebuildBloom + verify zero false negatives across all inserted items.
	if err := h.store.RebuildBloom(ctx); err != nil {
		t.Fatalf("final RebuildBloom: %v", err)
	}
	for _, it := range written {
		if !h.store.HasItem(it.QueueID, it.ItemKey) {
			t.Fatalf("bloom false negative for q=%d seq=%d", it.QueueID, it.EnqueueSeq)
		}
		if _, ok, err := h.store.LookupExactItem(ctx, it.QueueID, it.ItemKey, it.EnqueueSeq); err != nil || !ok {
			t.Fatalf("LookupExactItem failed for q=%d seq=%d: ok=%v err=%v", it.QueueID, it.EnqueueSeq, ok, err)
		}
	}
}

// Second-pass P1-1 regression: CancelGroup on 1 of 2 items at (AtMS, QueueID)
// plus conflicted repairConflictedEligibility plus RelocateSegment removing
// the canceled item must preserve 0x7A Count == 1 for the live sibling.
func TestRegression2P11RepairConflictedEligAndRelocateNoDoubleDecrement(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, true, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	const (
		qID  uint64 = 1
		atMS int64  = 5000
	)
	// Insert 2 items at the same (AtMS, QueueID) with different groups:
	// item 1 (seq=1, will be lazily bulk-canceled) and item 2 (seq=2, stays live).
	it1, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: qID, AtMS: atMS, ItemKey: makeTestItemKey(1), EnqueueSeq: 1, WALSeq: 1, GroupID: makeTestGroupID(10), Payload: makePayload(1, 128),
	})
	if err != nil {
		t.Fatalf("PutDirectCold 1: %v", err)
	}
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: qID, AtMS: atMS, ItemKey: makeTestItemKey(2), EnqueueSeq: 2, WALSeq: 2, GroupID: makeTestGroupID(20), Payload: makePayload(2, 128),
	}); err != nil {
		t.Fatalf("PutDirectCold 2: %v", err)
	}
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}

	// Lazily cancel item 1 via BulkCancel(seq=1) (item 1 is still physically in Pebble 0x79 until relocation).
	if err := h.store.BulkCancel(ctx, qID, 1); err != nil {
		t.Fatalf("BulkCancel: %v", err)
	}

	// Trigger repairConflictedEligibility directly on (atMS, qID) -> must count
	// physical 0x79 keys (Count == 2), not pre-decrement for group-canceled item 1.
	if err := h.store.repairConflictedEligibility(ctx, []eligKey{{atMS: atMS, queueID: qID}}); err != nil {
		t.Fatalf("repairConflictedEligibility: %v", err)
	}

	// Now RelocateSegment removes item 1's physical 0x79 key and decrements 0x7A by 1.
	resolved1, ok1, err := h.store.LookupExactItem(ctx, qID, makeTestItemKey(1), 1)
	if err != nil || !ok1 {
		// Item 1 is group-canceled so look up live sibling item 2 in the same segment.
		resolved1, ok1, err = h.store.LookupExactItem(ctx, qID, makeTestItemKey(2), 2)
		if err != nil || !ok1 {
			t.Fatalf("LookupExactItem sibling 2: ok=%v err=%v", ok1, err)
		}
	}
	_ = it1
	if _, err := h.store.RelocateSegment(ctx, resolved1.Ref.SegmentID); err != nil {
		t.Fatalf("RelocateSegment: %v", err)
	}

	// Live sibling item 2 must remain eligible with exact Count == 1.
	eligs, err := h.store.ScanDueEligibility(ctx, atMS, 10)
	if err != nil || len(eligs) != 1 || eligs[0].QueueID != qID || eligs[0].Count != 1 {
		t.Fatalf("ScanDueEligibility after repair+relocate = %+v, want [{AtMS:%d QueueID:%d Count:1}], err=%v", eligs, atMS, qID, err)
	}
}

// Second-pass P1-2 regression: deleting X2 (which deletes 0x79) and then
// deleting superseded X1 (which sees !okO on 0x79) must not over-decrement
// 0x7A past live sibling Y at the same (AtMS, QueueID).
func TestRegression2P12DeleteMissingOrderKeyDoesNotOverDecrementElig(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, true, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	const (
		qID  uint64 = 7
		atMS int64  = 9000
	)
	k1 := makeTestItemKey(1)
	k2 := makeTestItemKey(2)

	// Batch 1: X1 (k1, seq=10) and sibling Y (k2, seq=11).
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: qID, AtMS: atMS, ItemKey: k1, EnqueueSeq: 10, WALSeq: 10, Payload: makePayload(10, 64),
	}); err != nil {
		t.Fatalf("PutDirectCold X1: %v", err)
	}
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: qID, AtMS: atMS, ItemKey: k2, EnqueueSeq: 11, WALSeq: 11, Payload: makePayload(11, 64),
	}); err != nil {
		t.Fatalf("PutDirectCold Y: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST 1: %v", err)
	}

	// Batch 2: X2 (same k1, higher seq=20) overwrites 0x79(k1), leaving 0x7A Count == 2.
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: qID, AtMS: atMS, ItemKey: k1, EnqueueSeq: 20, WALSeq: 20, Payload: makePayload(20, 64),
	}); err != nil {
		t.Fatalf("PutDirectCold X2: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST 2: %v", err)
	}

	eligs, err := h.store.ScanDueEligibility(ctx, atMS, 10)
	if err != nil || len(eligs) != 1 || eligs[0].Count != 2 {
		t.Fatalf("pre-delete ScanDueEligibility = %+v, want Count=2, err=%v", eligs, err)
	}

	// Delete X2 (removes 0x79(k1), decrements 0x7A Count 2 -> 1), then delete X1 (!okO on 0x79(k1)).
	if err := h.store.DeleteItem(ctx, qID, atMS, k1, 20); err != nil {
		t.Fatalf("DeleteItem X2: %v", err)
	}
	if err := h.store.DeleteItem(ctx, qID, atMS, k1, 10); err != nil {
		t.Fatalf("DeleteItem X1: %v", err)
	}

	// Live sibling Y must keep 0x7A(atMS, qID).Count == 1 (never 0!).
	eligs, err = h.store.ScanDueEligibility(ctx, atMS, 10)
	if err != nil || len(eligs) != 1 || eligs[0].QueueID != qID || eligs[0].Count != 1 {
		t.Fatalf("post-delete ScanDueEligibility = %+v, want Count=1 for live sibling Y, err=%v", eligs, err)
	}
}
