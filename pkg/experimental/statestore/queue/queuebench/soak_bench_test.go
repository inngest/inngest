package queuebench

import (
	"context"
	"errors"
	"fmt"
	"math/bits"
	"math/rand/v2"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// ============================================================================
// High-Cardinality Multi-Tenant Soak Benchmarks
//
// Topology:
//   50 accounts (L1) × 25 functions/account (L2/L4 = 1,250 functions)
//   × 5,000 tenants/function (BucketID) = 6,250,000 distinct tenant pointers.
//
// Dispatch:
//   Event-driven deduplicated ReadyObserver (readyBroker) feeding concurrent
//   scanner/worker goroutines without ever blocking Table.emitEvents.
// ============================================================================

const (
	soakAccounts      = 50
	soakFnsPerAccount = 25
	soakTotalFns      = soakAccounts * soakFnsPerAccount // 1,250 functions
	soakTenantsPerFn  = 5000
	soakPointerSpace  = soakTotalFns * soakTenantsPerFn // 6,250,000 pointers
	soakPayloadBytes  = 512
	soakClaimMaxItems = 32
)

// soakPointerByIndex maps an index in [0, 6_250_000) deterministically to a
// 4-level ScopePath + tenant BucketID PointerKey with zero allocations.
func soakPointerByIndex(idx int) queue.PointerKey {
	fnGlobal := idx / soakTenantsPerFn
	tenantIdx := idx % soakTenantsPerFn
	acctIdx := fnGlobal / soakFnsPerAccount
	fnIdx := fnGlobal % soakFnsPerAccount
	fnID := uint32(fnGlobal + 1)
	tenantID := uint64(tenantIdx + 1)
	keyHash := (uint64(fnID) << 32) | tenantID
	return MakePointerKey(uint32(acctIdx+1), uint32(fnIdx+1), 1, fnID, tenantID, keyHash)
}

// soakPointerBitset tracks the exact set of distinct pointers touched across
// the 6,250,000-pointer space using 781 KiB of pointer-free atomic words.
type soakPointerBitset struct {
	words []atomic.Uint64
}

func newSoakPointerBitset(n int) *soakPointerBitset {
	return &soakPointerBitset{
		words: make([]atomic.Uint64, (n+63)/64),
	}
}

func (b *soakPointerBitset) Mark(idx int) {
	w := idx >> 6
	mask := uint64(1) << (uint(idx) & 63)
	if b.words[w].Load()&mask == 0 {
		b.words[w].Or(mask)
	}
}

func (b *soakPointerBitset) Count() int64 {
	var total int64
	for i := range b.words {
		total += int64(bits.OnesCount64(b.words[i].Load()))
	}
	return total
}

// readyBroker is a non-blocking, deduplicated queue.ReadyObserver that feeds
// ready pointers to concurrent scanner goroutines via an unbounded FIFO ring
// protected by a plain sync.Mutex + sync.Cond.
//
// Invariant: Table.emitEvents invokes ReadyObserver callbacks strictly outside
// all Table locks, so acquiring readyBroker.mu cannot violate lockrank or
// deadlock Table. Because OnPointerEmpty can arrive out of order relative to a
// concurrent OnPointerReady on another goroutine, OnPointerEmpty intentionally
// never clears pending/dirty state; scanners clear state only after ClaimBatch
// observes RemainingCount == 0 with no concurrent dirty signal.
type readyBroker struct {
	mu      sync.Mutex
	cond    *sync.Cond
	buf     []queue.PointerKey
	head    int
	tail    int
	count   int
	waiters int
	closed  bool
	state   map[queue.PointerKey]uint8

	readyEvents  atomic.Int64
	emptyEvents  atomic.Int64
	parkedEvents atomic.Int64
}

const (
	brokerPtrQueued uint8 = 1 << iota
	brokerPtrInFlight
	brokerPtrDirty
)

var _ queue.ReadyObserver = (*readyBroker)(nil)

func newReadyBroker(initialCap int) *readyBroker {
	if initialCap < 64 {
		initialCap = 64
	}
	// Round up to power of two for bitmask indexing.
	capPow2 := 1
	for capPow2 < initialCap {
		capPow2 <<= 1
	}
	rb := &readyBroker{
		buf:   make([]queue.PointerKey, capPow2),
		state: make(map[queue.PointerKey]uint8, capPow2),
	}
	rb.cond = sync.NewCond(&rb.mu)
	return rb
}

func (rb *readyBroker) pushLocked(ptr queue.PointerKey) {
	if rb.count == len(rb.buf) {
		newBuf := make([]queue.PointerKey, len(rb.buf)*2)
		n := copy(newBuf, rb.buf[rb.head:])
		if rb.head > 0 {
			copy(newBuf[n:], rb.buf[:rb.head])
		}
		rb.buf = newBuf
		rb.head = 0
		rb.tail = rb.count
	}
	rb.buf[rb.tail] = ptr
	rb.tail = (rb.tail + 1) & (len(rb.buf) - 1)
	rb.count++
}

func (rb *readyBroker) popLocked() queue.PointerKey {
	ptr := rb.buf[rb.head]
	rb.buf[rb.head] = queue.PointerKey{}
	rb.head = (rb.head + 1) & (len(rb.buf) - 1)
	rb.count--
	return ptr
}

func (rb *readyBroker) OnPointerReady(ptr queue.PointerKey, _ int64, _ int64) {
	rb.readyEvents.Add(1)
	rb.mu.Lock()
	st := rb.state[ptr]
	if st&brokerPtrQueued != 0 {
		rb.mu.Unlock()
		return
	}
	if st&brokerPtrInFlight != 0 {
		rb.state[ptr] = st | brokerPtrDirty
		rb.mu.Unlock()
		return
	}
	rb.state[ptr] = brokerPtrQueued
	rb.pushLocked(ptr)
	if rb.waiters > 0 {
		rb.cond.Signal()
	}
	rb.mu.Unlock()
}

func (rb *readyBroker) OnPointerEmpty(_ queue.PointerKey) {
	rb.emptyEvents.Add(1)
}

func (rb *readyBroker) OnPointerParked(_ queue.PointerKey, _ int64) {
	rb.parkedEvents.Add(1)
}

func (rb *readyBroker) Pop() (queue.PointerKey, bool) {
	rb.mu.Lock()
	for rb.count == 0 && !rb.closed {
		rb.waiters++
		rb.cond.Wait()
		rb.waiters--
	}
	if rb.count == 0 {
		rb.mu.Unlock()
		return queue.PointerKey{}, false
	}
	ptr := rb.popLocked()
	rb.state[ptr] = brokerPtrInFlight
	rb.mu.Unlock()
	return ptr, true
}

func (rb *readyBroker) Done(ptr queue.PointerKey, requeue bool) {
	rb.mu.Lock()
	st := rb.state[ptr]
	if requeue || (st&brokerPtrDirty != 0) {
		rb.state[ptr] = brokerPtrQueued
		rb.pushLocked(ptr)
		if rb.waiters > 0 {
			rb.cond.Signal()
		}
	} else {
		delete(rb.state, ptr)
	}
	rb.mu.Unlock()
}

func (rb *readyBroker) Close() {
	rb.mu.Lock()
	rb.closed = true
	rb.cond.Broadcast()
	rb.mu.Unlock()
}

// ============================================================================
// Soak Runner
// ============================================================================

type soakParams struct {
	name               string
	duration           time.Duration
	sampleInterval     time.Duration
	checkpointInterval time.Duration
	targetRate         float64 // 0 = unthrottled (MaxSoak)
	hotFraction        float64 // fraction of traffic directed to hotPtrs for batching/cold spill
	numHotPtrs         int
	numProducers       int
	numScanners        int
	ioWorkers          int
	maxInFlight        int64 // backpressure watermark for MaxSoak (0 = disabled)
	useOSWAL           bool
	walDelay           time.Duration
	seed               uint64
}

type soakResult struct {
	soakElapsed        time.Duration
	drainElapsed       time.Duration
	enqDuringSoak      int64
	claimItemsSoak     int64
	ackDuringSoak      int64
	totalEnqueued      int64
	totalAcked         int64
	uniquePtrsTouched  int64
	peakBacklog        int64
	peakColdItems      int64
	peakColdBlks       int64
	peakColdDataBlks   int64
	checkpoints        int64
	checkpointsSoak    int64
	firstHalfDrainOPS  float64
	secondHalfDrainOPS float64
	allocBytesPerItem  float64
	backpressureYields int64
	arenaFullRetries   int64
	walBytesSoak       int64
	walFsyncsSoak      int64

	enqSummary   LatencySummary
	claimSummary LatencySummary
	ackSummary   LatencySummary
	ckptSummary  LatencySummary

	heapStartMB float64
	heapPeakMB  float64
	heapEndMB   float64
	gcPauseMS   float64
	numGCDelta  uint32

	conservation ConservationReport
}

func runMultiTenantSoak(tb testing.TB, p soakParams) soakResult {
	tb.Helper()
	ctx := context.Background()

	if p.numProducers <= 0 {
		p.numProducers = 8
	}
	if p.numScanners <= 0 {
		p.numScanners = 8
	}
	if p.ioWorkers <= 0 {
		p.ioWorkers = 4
	}
	if p.sampleInterval <= 0 {
		p.sampleInterval = time.Second
	}
	if p.checkpointInterval <= 0 {
		p.checkpointInterval = 2 * time.Second
	}

	broker := newReadyBroker(4096)

	opts := HarnessOptions{
		VShard:                1,
		Seed:                  p.seed,
		Clock:                 sys.NewRealClock(),
		IOWorkers:             p.ioWorkers,
		SyncIO:                false,
		ArenaMaxBytes:         256 << 20,
		MaxHotDRAMBytes:       256 << 20,
		MaxStagingBytes:       16 << 20,
		PromoteThresholdBytes: 512 << 10,
		MaxKHot:               64,
		MinKHot:               16,
		Observer:              broker,
	}
	if p.useOSWAL {
		opts.ColdDir = tb.TempDir()
		opts.WALDir = tb.TempDir()
		opts.WALDelay = p.walDelay
		opts.WALLZ4 = true
	}

	h, err := NewHarness(opts)
	if err != nil {
		tb.Fatalf("%s: NewHarness: %v", p.name, err)
	}
	defer func() {
		if err := h.Close(); err != nil {
			tb.Errorf("%s: Close: %v", p.name, err)
		}
	}()

	pool := NewPayloadPool(p.seed, soakPayloadBytes)
	bitset := newSoakPointerBitset(soakPointerSpace)

	// Precompute a deterministic set of noisy-neighbor hot pointers inside the
	// 6.25M space when hotFraction > 0 so both high-cardinality pointer churn
	// and multi-item batching / cold spill are exercised simultaneously.
	var hotIndices []int
	if p.hotFraction > 0 && p.numHotPtrs > 0 {
		hotIndices = make([]int, p.numHotPtrs)
		step := soakPointerSpace / p.numHotPtrs
		for i := 0; i < p.numHotPtrs; i++ {
			hotIndices[i] = (i*step + 37) % soakPointerSpace
		}
	}

	// Capture clean baseline memory before launching workers.
	memStart := CaptureMemStats(true)
	heapStartMB := float64(memStart.HeapAllocBytes) / (1024.0 * 1024.0)

	var (
		enqueued           atomic.Int64
		claimedItems       atomic.Int64
		acked              atomic.Int64
		checkpoints        atomic.Int64
		backpressureYields atomic.Int64
		arenaFullRetries   atomic.Int64
		firstErr           atomic.Pointer[error]
	)
	recordErr := func(err error) {
		if err != nil {
			firstErr.CompareAndSwap(nil, &err)
		}
	}

	stopProducers := make(chan struct{})
	stopCheckpointer := make(chan struct{})

	// Per-goroutine latency histograms (zero contention during soak).
	prodHists := make([]*OpHistograms, p.numProducers)
	for i := range prodHists {
		prodHists[i] = NewOpHistograms(0)
	}
	scanHists := make([]*OpHistograms, p.numScanners)
	for i := range scanHists {
		scanHists[i] = NewOpHistograms(0)
	}
	ckptHist := NewOpHistograms(16)

	// Start event-driven scanner/worker goroutines.
	var scannerWG sync.WaitGroup
	for sID := 0; sID < p.numScanners; sID++ {
		scannerWG.Add(1)
		go func(id int) {
			defer scannerWG.Done()
			hist := scanHists[id]
			clientID := fmt.Sprintf("soak-scanner-%d", id)
			for {
				ptr, ok := broker.Pop()
				if !ok {
					return
				}

				t0 := time.Now()
				resp, err := h.Table.ClaimBatch(ctx, queue.ClaimBatchReq{
					Pointer:    ptr,
					MaxItems:   soakClaimMaxItems,
					LeaseTTLMS: 60_000,
					ClientID:   clientID,
				})
				claimDur := time.Since(t0)
				if err != nil {
					if errors.Is(err, queue.ErrOverlayFull) || errors.Is(err, queue.ErrArenaFull) {
						broker.Done(ptr, true)
						runtime.Gosched()
						continue
					}
					recordErr(fmt.Errorf("scanner %d ClaimBatch: %w", id, err))
					broker.Done(ptr, false)
					return
				}

				if len(resp.Items) > 0 {
					hist.Record(OpClaimBatch, claimDur)
					claimedItems.Add(int64(len(resp.Items)))
					for _, it := range resp.Items {
						for {
							t1 := time.Now()
							err := h.Table.AckLease(ctx, queue.AckLeaseReq{
								ItemIDHash: it.ItemIDHash,
								LeaseToken: it.LeaseToken,
								ClientID:   clientID,
							})
							ackDur := time.Since(t1)
							if err != nil {
								if errors.Is(err, queue.ErrOverlayFull) {
									runtime.Gosched()
									continue
								}
								recordErr(fmt.Errorf("scanner %d AckLease: %w", id, err))
								broker.Done(ptr, resp.RemainingCount > 0)
								return
							}
							hist.Record(OpAckLease, ackDur)
							acked.Add(1)
							break
						}
					}
				}

				broker.Done(ptr, resp.RemainingCount > 0)
			}
		}(sID)
	}

	// Start background SpillAndCheckpoint goroutine.
	var ckptWG sync.WaitGroup
	ckptWG.Add(1)
	go func() {
		defer ckptWG.Done()
		ticker := time.NewTicker(p.checkpointInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stopCheckpointer:
				return
			case <-ticker.C:
				pLSN := h.Table.Stats().PersistedCommitLSN
				if h.WAL != nil {
					if durLSN := h.WAL.DurableLSN(); durLSN < pLSN {
						pLSN = durLSN
					}
				}
				if pLSN == 0 {
					continue
				}
				t0 := time.Now()
				_, wrote, err := h.Table.SpillAndCheckpoint(ctx, pLSN)
				ckptHist.Record(OpSpillCheckpoint, time.Since(t0))
				if err != nil {
					recordErr(fmt.Errorf("SpillAndCheckpoint: %w", err))
					return
				}
				if wrote {
					checkpoints.Add(1)
					if h.WAL != nil {
						if ckptLSN := h.Table.Stats().CheckpointLSN; ckptLSN > 0 {
							_, _ = h.WAL.Reclaim(func(uint32) uint64 { return ckptLSN }, 0)
						}
					}
				}
			}
		}
	}()

	soakStart := time.Now()

	// Start producer goroutines.
	var producerWG sync.WaitGroup
	perProdRate := p.targetRate / float64(p.numProducers)
	for pID := 0; pID < p.numProducers; pID++ {
		producerWG.Add(1)
		go func(id int) {
			defer producerWG.Done()
			hist := prodHists[id]
			rng := rand.New(rand.NewPCG(p.seed^uint64(id+1)*0x9e3779b97f4a7c15, p.seed^uint64(id+17)*0xbf58476d1ce4e5b9))
			var idBuf [16]byte
			var localSeq uint64
			var sent int64

			var timer *time.Timer
			if perProdRate > 0 {
				timer = time.NewTimer(time.Hour)
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				defer timer.Stop()
			}

			for {
				select {
				case <-stopProducers:
					return
				default:
				}
				if firstErr.Load() != nil {
					return
				}

				// Deadline-based pacer for fixed-rate soak benchmarks.
				if perProdRate > 0 {
					target := soakStart.Add(time.Duration(float64(sent) / perProdRate * float64(time.Second)))
					if wait := time.Until(target); wait >= 500*time.Microsecond {
						timer.Reset(wait)
						select {
						case <-stopProducers:
							if !timer.Stop() {
								select {
								case <-timer.C:
								default:
								}
							}
							return
						case <-timer.C:
						}
					}
				}

				// Bounded in-flight backpressure for unthrottled MaxSoak so we
				// measure sustainable matched ingest+drain rather than OOMing.
				if p.maxInFlight > 0 {
					for enqueued.Load()-acked.Load() >= p.maxInFlight {
						backpressureYields.Add(1)
						select {
						case <-stopProducers:
							return
						case <-time.After(150 * time.Microsecond):
						}
						if firstErr.Load() != nil {
							return
						}
					}
				}

				var ptrIdx int
				if len(hotIndices) > 0 && rng.Float64() < p.hotFraction {
					ptrIdx = hotIndices[rng.IntN(len(hotIndices))]
				} else {
					ptrIdx = rng.IntN(soakPointerSpace)
				}
				ptr := soakPointerByIndex(ptrIdx)

				for {
					localSeq++
					globalSeq := (uint64(id+1) << 48) | localSeq
					nowMS := h.Clock.NowMS()
					gid := MakeGroupID(nowMS, globalSeq)
					pl := pool.Slice(soakPayloadBytes, globalSeq)

					t0 := time.Now()
					_, err := h.Table.Enqueue(ctx, queue.EnqueueReq{
						Pointer: ptr,
						ItemID:  PutItemID(&idBuf, globalSeq),
						GroupID: gid,
						AtMS:    nowMS,
						Payload: pl,
					})
					dur := time.Since(t0)
					if err != nil {
						if errors.Is(err, queue.ErrArenaFull) || errors.Is(err, queue.ErrOverlayFull) {
							backpressureYields.Add(1)
							arenaFullRetries.Add(1)
							select {
							case <-stopProducers:
								return
							case <-time.After(200 * time.Microsecond):
							}
							continue
						}
						recordErr(fmt.Errorf("producer %d Enqueue: %w", id, err))
						return
					}
					hist.Record(OpEnqueue, dur)
					enqueued.Add(1)
					sent++
					bitset.Mark(ptrIdx)
					break
				}
			}
		}(pID)
	}

	// Periodic 1-second telemetry sampling across the soak duration.
	var (
		peakBacklog      int64
		peakColdItems    int64
		peakColdBlks     int64
		peakColdDataBlks int64
		heapPeakMB       = heapStartMB
	)
	prevTime := soakStart
	prevEnq := int64(0)
	prevAck := int64(0)
	var sampleDrainRates []float64

	soakDeadline := soakStart.Add(p.duration)
	sampleTicker := time.NewTicker(p.sampleInterval)
	defer sampleTicker.Stop()

	logSample := func(tickTime time.Time) {
		dt := tickTime.Sub(prevTime).Seconds()
		if dt <= 0 {
			dt = 1e-6
		}
		curEnq := enqueued.Load()
		curAck := acked.Load()
		enqRate := float64(curEnq-prevEnq) / dt
		drainRate := float64(curAck-prevAck) / dt
		sampleDrainRates = append(sampleDrainRates, drainRate)
		prevTime = tickTime
		prevEnq = curEnq
		prevAck = curAck

		qs := h.QueueStats()
		cs := h.ColdStats()
		ms := CaptureMemStats(false)
		heapMB := float64(ms.HeapAllocBytes) / (1024.0 * 1024.0)
		if heapMB > heapPeakMB {
			heapPeakMB = heapMB
		}
		if qs.BacklogSize > peakBacklog {
			peakBacklog = qs.BacklogSize
		}
		if curInFlight := curEnq - curAck; curInFlight > peakBacklog {
			peakBacklog = curInFlight
		}
		if qs.ColdItemCount > peakColdItems {
			peakColdItems = qs.ColdItemCount
		}
		if cs.LiveBlocks > peakColdBlks {
			peakColdBlks = cs.LiveBlocks
		}
		if dataBlks := cs.LiveBlocks - cs.CheckpointBlocks; dataBlks > peakColdDataBlks {
			peakColdDataBlks = dataBlks
		}

		elapsed := tickTime.Sub(soakStart).Seconds()
		tb.Logf("[%s] t=%4.1fs  enq/s=%8.0f  drain/s=%8.0f  backlog=%6d  inprog=%4d  readyPtrs=%6d  coldItems=%6d  coldBlks=%3d  heap=%6.1fMB  gc=%3d  ckpts=%2d  bp=%d",
			p.name, elapsed, enqRate, drainRate,
			qs.BacklogSize, qs.InProgCount, qs.ReadyPointerCount,
			qs.ColdItemCount, cs.LiveBlocks, heapMB,
			ms.NumGC-memStart.NumGC, checkpoints.Load(), backpressureYields.Load(),
		)
	}

	for {
		now := time.Now()
		if !now.Before(soakDeadline) {
			break
		}
		if firstErr.Load() != nil {
			break
		}
		rem := time.Until(soakDeadline)
		if rem <= 0 {
			break
		}
		select {
		case tickTime := <-sampleTicker.C:
			logSample(tickTime)
		case <-time.After(rem):
		}
	}
	if time.Since(prevTime) >= p.sampleInterval/2 {
		logSample(time.Now())
	}

	// Snapshot steady-state soak metrics at the exact end of the soak window.
	soakElapsed := time.Since(soakStart)
	enqDuringSoak := enqueued.Load()
	claimItemsSoak := claimedItems.Load()
	ackDuringSoak := acked.Load()
	checkpointsSoak := checkpoints.Load()
	var firstHalfDrainOPS, secondHalfDrainOPS float64
	if n := len(sampleDrainRates); n >= 2 {
		mid := n / 2
		for i := 0; i < mid; i++ {
			firstHalfDrainOPS += sampleDrainRates[i]
		}
		firstHalfDrainOPS /= float64(mid)
		for i := mid; i < n; i++ {
			secondHalfDrainOPS += sampleDrainRates[i]
		}
		secondHalfDrainOPS /= float64(n - mid)
	}
	var walBytesSoak, walFsyncsSoak int64
	if h.WALFS != nil {
		walBytesSoak = h.WALFS.BytesWritten()
		walFsyncsSoak = h.WALFS.FdatasyncOps()
	} else {
		walBytesSoak = h.Log.WALBytes()
	}

	// Stop producers and wait for all producer goroutines to finish.
	close(stopProducers)
	producerWG.Wait()

	// Drain any residual backlog to 0 via the event-driven scanners.
	drainStart := time.Now()
	drainTimeout := 120 * time.Second
	for {
		if firstErr.Load() != nil {
			break
		}
		qs := h.QueueStats()
		if qs.BacklogSize == 0 && qs.InProgCount == 0 && acked.Load() == enqueued.Load() {
			break
		}
		if time.Since(drainStart) > drainTimeout {
			tb.Fatalf("%s: drain timeout after %v: enq=%d ack=%d stats=%+v cold=%+v",
				p.name, drainTimeout, enqueued.Load(), acked.Load(), qs, h.ColdStats())
		}
		time.Sleep(5 * time.Millisecond)
	}
	drainElapsed := time.Since(drainStart)

	// Shut down background checkpointer and event-driven scanners cleanly.
	close(stopCheckpointer)
	ckptWG.Wait()
	broker.Close()
	scannerWG.Wait()

	if errPtr := firstErr.Load(); errPtr != nil {
		tb.Fatalf("%s: worker error: %v", p.name, *errPtr)
	}

	if h.WAL != nil {
		if err := h.WAL.Flush(); err != nil {
			tb.Fatalf("%s: final WAL.Flush: %v", p.name, err)
		}
	}

	// Write a final post-drain checkpoint (outside soak & drain timers) so any
	// multi-block 0x13 checkpoint written at peak 50K backlog is cleanly superseded
	// and recycled down to 1 empty checkpoint block before checking conservation.
	if _, _, err := h.SpillAndCheckpoint(ctx); err != nil {
		tb.Fatalf("%s: final SpillAndCheckpoint: %v", p.name, err)
	}

	// Reclaim any empty cold blocks and verify 100% resource conservation.
	reclaimEmptyColdBlocks(tb, ctx, h)
	cons, err := h.CheckConservation(true)
	if err != nil {
		tb.Fatalf("%s: %v", p.name, err)
	}
	if enqueued.Load() != acked.Load() {
		tb.Fatalf("%s: item conservation mismatch: enqueued=%d acked=%d", p.name, enqueued.Load(), acked.Load())
	}

	// Merge per-goroutine histograms and compute exact quantiles before
	// releasing sample slices so heap_end_mb reflects retained engine heap.
	merged := NewOpHistograms(0)
	for i := range prodHists {
		merged.Merge(prodHists[i])
		prodHists[i] = nil
	}
	for i := range scanHists {
		merged.Merge(scanHists[i])
		scanHists[i] = nil
	}
	merged.Merge(ckptHist)
	ckptHist = nil

	enqSum := merged.Summary(OpEnqueue)
	claimSum := merged.Summary(OpClaimBatch)
	ackSum := merged.Summary(OpAckLease)
	ckptSum := merged.Summary(OpSpillCheckpoint)
	merged = nil

	uniqueTouched := bitset.Count()
	bitset = nil

	memEnd := CaptureMemStats(true)
	memDelta := ComputeMemDelta(memStart, memEnd)
	heapEndMB := float64(memEnd.HeapAllocBytes) / (1024.0 * 1024.0)
	var allocBytesPerItem float64
	if totalAck := acked.Load(); totalAck > 0 && memEnd.TotalAllocBytes >= memStart.TotalAllocBytes {
		allocBytesPerItem = float64(memEnd.TotalAllocBytes-memStart.TotalAllocBytes) / float64(totalAck)
	}

	return soakResult{
		soakElapsed:        soakElapsed,
		drainElapsed:       drainElapsed,
		enqDuringSoak:      enqDuringSoak,
		claimItemsSoak:     claimItemsSoak,
		ackDuringSoak:      ackDuringSoak,
		totalEnqueued:      enqueued.Load(),
		totalAcked:         acked.Load(),
		uniquePtrsTouched:  uniqueTouched,
		peakBacklog:        peakBacklog,
		peakColdItems:      peakColdItems,
		peakColdBlks:       peakColdBlks,
		peakColdDataBlks:   peakColdDataBlks,
		checkpoints:        checkpoints.Load(),
		checkpointsSoak:    checkpointsSoak,
		firstHalfDrainOPS:  firstHalfDrainOPS,
		secondHalfDrainOPS: secondHalfDrainOPS,
		allocBytesPerItem:  allocBytesPerItem,
		backpressureYields: backpressureYields.Load(),
		arenaFullRetries:   arenaFullRetries.Load(),
		walBytesSoak:       walBytesSoak,
		walFsyncsSoak:      walFsyncsSoak,
		enqSummary:         enqSum,
		claimSummary:       claimSum,
		ackSummary:         ackSum,
		ckptSummary:        ckptSum,
		heapStartMB:        heapStartMB,
		heapPeakMB:         heapPeakMB,
		heapEndMB:          heapEndMB,
		gcPauseMS:          memDelta.GCPauseMS,
		numGCDelta:         memDelta.NumGCDelta,
		conservation:       cons,
	}
}

func reportSoakMetrics(b *testing.B, name string, r soakResult) {
	b.Helper()
	secs := r.soakElapsed.Seconds()
	if secs <= 0 {
		secs = 1e-6
	}
	enqOPS := float64(r.enqDuringSoak) / secs
	drainOPS := float64(r.ackDuringSoak) / secs
	totalOPS := float64(r.enqDuringSoak+r.claimItemsSoak+r.ackDuringSoak) / secs
	equivFns := drainOPS / 10.0
	walMBps := float64(r.walBytesSoak) / (1024.0 * 1024.0) / secs

	b.ReportMetric(enqOPS, "enq_ops/s")
	b.ReportMetric(drainOPS, "drain_ops/s")
	b.ReportMetric(totalOPS, "total_ops/s")
	b.ReportMetric(equivFns, "equiv_fns_at_10ps")
	b.ReportMetric(Micros(r.enqSummary.P50), "enq_p50_us")
	b.ReportMetric(Micros(r.enqSummary.P99), "enq_p99_us")
	b.ReportMetric(Micros(r.enqSummary.P999), "enq_p999_us")
	b.ReportMetric(Micros(r.claimSummary.P50), "claim_p50_us")
	b.ReportMetric(Micros(r.claimSummary.P99), "claim_p99_us")
	b.ReportMetric(Micros(r.claimSummary.P999), "claim_p999_us")
	b.ReportMetric(Micros(r.ackSummary.P50), "ack_p50_us")
	b.ReportMetric(Micros(r.ackSummary.P99), "ack_p99_us")
	b.ReportMetric(float64(r.uniquePtrsTouched), "unique_ptrs_touched")
	b.ReportMetric(float64(r.peakBacklog), "peak_backlog")
	b.ReportMetric(r.heapStartMB, "heap_start_mb")
	b.ReportMetric(r.heapPeakMB, "heap_peak_mb")
	b.ReportMetric(r.heapEndMB, "heap_end_mb")
	b.ReportMetric(r.gcPauseMS, "gc_pause_ms")
	b.ReportMetric(walMBps, "wal_mb/s")
	b.ReportMetric(float64(r.peakColdBlks), "cold_blks_peak")
	b.ReportMetric(float64(r.checkpoints), "checkpoints")
	b.ReportMetric(float64(r.backpressureYields), "backpressure_yields")

	b.Logf("[%s] SUMMARY: soak=%v drain=%v enq=%d ack=%d (%.0f enq/s, %.0f drain/s, %.0f total/s, %.0f equiv_fns@10/s) uniquePtrs=%d peakBacklog=%d peakColdItems=%d peakColdBlks=%d(data=%d) ckpts=%d wal=%.1fMB/s fsyncs=%d bp=%d(arenaFull=%d) heap=%.1f->%.1f->%.1fMB gcPause=%.2fms(%d GCs)",
		name, r.soakElapsed.Round(time.Millisecond), r.drainElapsed.Round(time.Millisecond),
		r.totalEnqueued, r.totalAcked, enqOPS, drainOPS, totalOPS, equivFns,
		r.uniquePtrsTouched, r.peakBacklog, r.peakColdItems, r.peakColdBlks, r.peakColdDataBlks,
		r.checkpoints, walMBps, r.walFsyncsSoak, r.backpressureYields, r.arenaFullRetries,
		r.heapStartMB, r.heapPeakMB, r.heapEndMB, r.gcPauseMS, r.numGCDelta,
	)
}

// ============================================================================
// 10-Second Multi-Tenant Soak Benchmarks (run with -benchtime=1x)
// ============================================================================

// BenchmarkSoak_50Acct_25Fn_5KTenants_Paced10PerFn_OSWAL sustains 10 jobs/s
// per function (12,500 jobs/s total) across 50 accounts × 25 functions × 5,000
// tenants (6.25M pointer space) on real OSFileStore + real segmented WAL for
// 10 seconds with background SpillAndCheckpoint every 2 seconds.
func BenchmarkSoak_50Acct_25Fn_5KTenants_Paced10PerFn_OSWAL(b *testing.B) {
	b.ReportAllocs()
	var last soakResult
	for iter := 0; iter < b.N; iter++ {
		last = runMultiTenantSoak(b, soakParams{
			name:               "Paced10PerFn_OSWAL",
			duration:           10 * time.Second,
			sampleInterval:     time.Second,
			checkpointInterval: 2 * time.Second,
			targetRate:         12_500, // 1,250 functions × 10 jobs/s
			hotFraction:        0,      // uniform across all 6.25M tenant pointers
			numProducers:       8,
			numScanners:        8,
			ioWorkers:          4,
			maxInFlight:        50_000,
			useOSWAL:           true,
			walDelay:           2 * time.Millisecond,
			seed:               uint64(1001 + iter),
		})
	}
	reportSoakMetrics(b, "Paced10PerFn_OSWAL", last)
}

// BenchmarkSoak_50Acct_25Fn_5KTenants_MaxSoak_SimFS saturates a single shard
// using in-memory BenchLog + SimFS + 4 IO workers for 10 seconds across 6.25M
// pointers (80% uniform pointer churn + 20% noisy-neighbor hot tenants driving
// multi-item batching and cold spill).
func BenchmarkSoak_50Acct_25Fn_5KTenants_MaxSoak_SimFS(b *testing.B) {
	b.ReportAllocs()
	var last soakResult
	for iter := 0; iter < b.N; iter++ {
		last = runMultiTenantSoak(b, soakParams{
			name:               "MaxSoak_SimFS",
			duration:           10 * time.Second,
			sampleInterval:     time.Second,
			checkpointInterval: 2 * time.Second,
			targetRate:         0, // unthrottled
			hotFraction:        0.20,
			numHotPtrs:         16,
			numProducers:       8,
			numScanners:        8,
			ioWorkers:          4,
			maxInFlight:        50_000,
			useOSWAL:           false,
			seed:               uint64(2001 + iter),
		})
	}
	reportSoakMetrics(b, "MaxSoak_SimFS", last)
}

// BenchmarkSoak_50Acct_25Fn_5KTenants_MaxSoak_OSWAL saturates a single shard
// end-to-end on real OSFileStore + real segmented WAL on disk + 4 IO workers
// for 10 seconds across 6.25M pointers (80% uniform churn + 20% hot tenants).
func BenchmarkSoak_50Acct_25Fn_5KTenants_MaxSoak_OSWAL(b *testing.B) {
	b.ReportAllocs()
	var last soakResult
	for iter := 0; iter < b.N; iter++ {
		last = runMultiTenantSoak(b, soakParams{
			name:               "MaxSoak_OSWAL",
			duration:           10 * time.Second,
			sampleInterval:     time.Second,
			checkpointInterval: 2 * time.Second,
			targetRate:         0, // unthrottled
			hotFraction:        0.20,
			numHotPtrs:         16,
			numProducers:       8,
			numScanners:        8,
			ioWorkers:          4,
			maxInFlight:        50_000,
			useOSWAL:           true,
			walDelay:           2 * time.Millisecond,
			seed:               uint64(3001 + iter),
		})
	}
	reportSoakMetrics(b, "MaxSoak_OSWAL", last)
}

// ============================================================================
// Fast Smoke Test (-race and -tags lockrank verified)
// ============================================================================

func TestMultiTenantSoakSmoke(t *testing.T) {
	t.Run("SimFS_1s_DegradationAndLivenessGate", func(t *testing.T) {
		res := runMultiTenantSoak(t, soakParams{
			name:               "Smoke_SimFS",
			duration:           1000 * time.Millisecond,
			sampleInterval:     250 * time.Millisecond,
			checkpointInterval: 200 * time.Millisecond,
			targetRate:         0,
			hotFraction:        0.20,
			numHotPtrs:         16,
			numProducers:       4,
			numScanners:        4,
			ioWorkers:          2,
			maxInFlight:        20_000,
			useOSWAL:           false,
			seed:               4001,
		})
		if res.totalEnqueued == 0 || res.totalEnqueued != res.totalAcked {
			t.Fatalf("unexpected soak counts: enq=%d ack=%d", res.totalEnqueued, res.totalAcked)
		}
		if res.uniquePtrsTouched == 0 {
			t.Fatalf("expected uniquePtrsTouched > 0")
		}
		// CI Gate 1: Checkpointing must make steady progress under continuous load (never starved to 0).
		if res.checkpointsSoak < 2 {
			t.Fatalf("checkpoint starvation under continuous load: checkpointsSoak=%d (want >= 2)", res.checkpointsSoak)
		}
		// CI Gate 2: No O(N^2) throughput cliff in second half of soak.
		if res.firstHalfDrainOPS > 0 && res.secondHalfDrainOPS < 0.45*res.firstHalfDrainOPS {
			t.Fatalf("throughput cliff detected: firstHalf=%.0f/s secondHalf=%.0f/s (ratio=%.2f < 0.45)",
				res.firstHalfDrainOPS, res.secondHalfDrainOPS, res.secondHalfDrainOPS/res.firstHalfDrainOPS)
		}
		// CI Gate 3: No O(N^2) allocation explosion (catches multi-MB/item decode storms).
		// Account for fixed per-run harness/checkpoint block allocations (especially visible
		// when -tags lockrank slows item count to ~1K/s) while keeping the per-item ceiling tight.
		fixedAllocAllowance := float64(64<<20) + float64(res.checkpoints+1)*float64(16<<20)
		excessBytes := res.allocBytesPerItem*float64(res.totalAcked) - fixedAllocAllowance
		if excessBytes > 0 && excessBytes/float64(res.totalAcked) > 64*1024 {
			t.Fatalf("allocation explosion: marginal %.0f B/item (raw %.0f B/item, ckpts=%d, acked=%d) > 65536 B/item",
				excessBytes/float64(res.totalAcked), res.allocBytesPerItem, res.checkpoints, res.totalAcked)
		}
	})

	t.Run("OSWAL_1s_DegradationAndLivenessGate", func(t *testing.T) {
		res := runMultiTenantSoak(t, soakParams{
			name:               "Smoke_OSWAL",
			duration:           1000 * time.Millisecond,
			sampleInterval:     250 * time.Millisecond,
			checkpointInterval: 200 * time.Millisecond,
			targetRate:         12_500,
			hotFraction:        0.20,
			numHotPtrs:         16,
			numProducers:       4,
			numScanners:        4,
			ioWorkers:          2,
			maxInFlight:        20_000,
			useOSWAL:           true,
			walDelay:           2 * time.Millisecond,
			seed:               4002,
		})
		if res.totalEnqueued == 0 || res.totalEnqueued != res.totalAcked {
			t.Fatalf("unexpected soak counts: enq=%d ack=%d", res.totalEnqueued, res.totalAcked)
		}
		if res.uniquePtrsTouched == 0 {
			t.Fatalf("expected uniquePtrsTouched > 0")
		}
		if res.checkpointsSoak < 2 {
			t.Fatalf("checkpoint starvation under continuous OSWAL load: checkpointsSoak=%d (want >= 2)", res.checkpointsSoak)
		}
		if res.firstHalfDrainOPS > 0 && res.secondHalfDrainOPS < 0.45*res.firstHalfDrainOPS {
			t.Fatalf("throughput cliff detected (OSWAL): firstHalf=%.0f/s secondHalf=%.0f/s (ratio=%.2f < 0.45)",
				res.firstHalfDrainOPS, res.secondHalfDrainOPS, res.secondHalfDrainOPS/res.firstHalfDrainOPS)
		}
		fixedAllocAllowance := float64(64<<20) + float64(res.checkpoints+1)*float64(16<<20)
		excessBytes := res.allocBytesPerItem*float64(res.totalAcked) - fixedAllocAllowance
		if excessBytes > 0 && excessBytes/float64(res.totalAcked) > 64*1024 {
			t.Fatalf("allocation explosion (OSWAL): marginal %.0f B/item (raw %.0f B/item, ckpts=%d, acked=%d) > 65536 B/item",
				excessBytes/float64(res.totalAcked), res.allocBytesPerItem, res.checkpoints, res.totalAcked)
		}
	})
}
