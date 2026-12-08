package queuebench

import (
	"context"
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// OpKind identifies an individual queue operation tracked in latency histograms.
type OpKind int

const (
	OpEnqueue OpKind = iota
	OpClaimBatch
	OpConfirmLease
	OpExtendLease
	OpAckLease
	OpCommitLease
	OpCancelGroup
	OpCancelItem
	OpBulkCancel
	OpPromoteDue
	OpSpillCheckpoint
	OpScavenge
	opKindCount
)

// String returns the short name of the operation.
func (k OpKind) String() string {
	switch k {
	case OpEnqueue:
		return "Enqueue"
	case OpClaimBatch:
		return "ClaimBatch"
	case OpConfirmLease:
		return "ConfirmLease"
	case OpExtendLease:
		return "ExtendLease"
	case OpAckLease:
		return "AckLease"
	case OpCommitLease:
		return "CommitLease"
	case OpCancelGroup:
		return "CancelGroup"
	case OpCancelItem:
		return "CancelItem"
	case OpBulkCancel:
		return "BulkCancel"
	case OpPromoteDue:
		return "PromoteDue"
	case OpSpillCheckpoint:
		return "SpillCheckpoint"
	case OpScavenge:
		return "Scavenge"
	default:
		return fmt.Sprintf("Op(%d)", int(k))
	}
}

// LatencySummary summarizes exact latency quantiles for one operation kind.
type LatencySummary struct {
	Count int
	Min   time.Duration
	P50   time.Duration
	P99   time.Duration
	P999  time.Duration
	Max   time.Duration
	Mean  time.Duration
}

// Micros converts d to fractional microseconds for benchmark metric reporting.
func Micros(d time.Duration) float64 {
	return float64(d.Nanoseconds()) / 1000.0
}

// LatencyRecorder records exact operation durations in nanoseconds. It is not
// safe for concurrent use without synchronization; parallel workers should each
// own a recorder and combine results via Merge.
type LatencyRecorder struct {
	samples []int64
	sumNS   int64
}

// NewLatencyRecorder returns a LatencyRecorder pre-allocated for capHint ops.
func NewLatencyRecorder(capHint int) LatencyRecorder {
	if capHint < 0 {
		capHint = 0
	}
	return LatencyRecorder{
		samples: make([]int64, 0, capHint),
	}
}

// Record appends one duration observation.
func (r *LatencyRecorder) Record(d time.Duration) {
	ns := d.Nanoseconds()
	r.samples = append(r.samples, ns)
	r.sumNS += ns
}

// Merge appends all observations from other into r.
func (r *LatencyRecorder) Merge(other *LatencyRecorder) {
	r.samples = append(r.samples, other.samples...)
	r.sumNS += other.sumNS
}

// Reset clears recorded samples while retaining slice capacity.
func (r *LatencyRecorder) Reset() {
	r.samples = r.samples[:0]
	r.sumNS = 0
}

// Count returns the number of recorded samples.
func (r *LatencyRecorder) Count() int { return len(r.samples) }

// Summary computes exact Min, P50, P99, P999, Max, and Mean without mutating
// the sample slice ordering.
func (r *LatencyRecorder) Summary() LatencySummary {
	n := len(r.samples)
	if n == 0 {
		return LatencySummary{}
	}
	cp := make([]int64, n)
	copy(cp, r.samples)
	slices.Sort(cp)
	pct := func(p float64) time.Duration {
		idx := int(float64(n-1) * p)
		if idx < 0 {
			idx = 0
		}
		if idx >= n {
			idx = n - 1
		}
		return time.Duration(cp[idx])
	}
	return LatencySummary{
		Count: n,
		Min:   time.Duration(cp[0]),
		P50:   pct(0.50),
		P99:   pct(0.99),
		P999:  pct(0.999),
		Max:   time.Duration(cp[n-1]),
		Mean:  time.Duration(r.sumNS / int64(n)),
	}
}

// OpHistograms contains per-operation LatencyRecorders for a benchmark run.
type OpHistograms struct {
	Ops [opKindCount]LatencyRecorder
}

// NewOpHistograms returns an OpHistograms pre-sized with capHint per op kind.
func NewOpHistograms(capHint int) *OpHistograms {
	h := &OpHistograms{}
	if capHint > 0 {
		for i := range h.Ops {
			h.Ops[i] = NewLatencyRecorder(capHint)
		}
	}
	return h
}

// Record records duration d for operation op.
func (h *OpHistograms) Record(op OpKind, d time.Duration) {
	h.Ops[op].Record(d)
}

// Summary returns the LatencySummary for op.
func (h *OpHistograms) Summary(op OpKind) LatencySummary {
	return h.Ops[op].Summary()
}

// Merge folds all operation histograms from other into h.
func (h *OpHistograms) Merge(other *OpHistograms) {
	for i := range h.Ops {
		h.Ops[i].Merge(&other.Ops[i])
	}
}

// Reset clears all operation histograms.
func (h *OpHistograms) Reset() {
	for i := range h.Ops {
		h.Ops[i].Reset()
	}
}

// TotalOps returns the total number of recorded operations across all op kinds.
func (h *OpHistograms) TotalOps() int64 {
	var total int64
	for i := range h.Ops {
		total += int64(h.Ops[i].Count())
	}
	return total
}

// MemSnapshot captures a point-in-time Go runtime.MemStats sample for heap and
// GC pause telemetry.
type MemSnapshot struct {
	HeapAllocBytes  uint64
	HeapInuseBytes  uint64
	HeapObjects     uint64
	TotalAllocBytes uint64
	NumGC           uint32
	PauseTotalNS    uint64
	MaxRecentNS     uint64
}

// CaptureMemStats reads runtime.MemStats. Set gcBefore true to force a GC cycle
// before reading live retained heap bytes.
func CaptureMemStats(gcBefore bool) MemSnapshot {
	if gcBefore {
		runtime.GC()
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	var maxRecent uint64
	n := int(ms.NumGC)
	if n > len(ms.PauseNs) {
		n = len(ms.PauseNs)
	}
	for i := 0; i < n; i++ {
		if ms.PauseNs[i] > maxRecent {
			maxRecent = ms.PauseNs[i]
		}
	}

	return MemSnapshot{
		HeapAllocBytes:  ms.HeapAlloc,
		HeapInuseBytes:  ms.HeapInuse,
		HeapObjects:     ms.HeapObjects,
		TotalAllocBytes: ms.TotalAlloc,
		NumGC:           ms.NumGC,
		PauseTotalNS:    ms.PauseTotalNs,
		MaxRecentNS:     maxRecent,
	}
}

// MemDelta summarizes heap and GC pause changes between two MemSnapshots.
type MemDelta struct {
	HeapAllocMB  float64
	HeapInuseMB  float64
	TotalAllocMB float64
	NumGCDelta   uint32
	GCPauseMS    float64
}

// ComputeMemDelta computes the memory and GC delta from before to after.
func ComputeMemDelta(before, after MemSnapshot) MemDelta {
	var totalAlloc uint64
	if after.TotalAllocBytes >= before.TotalAllocBytes {
		totalAlloc = after.TotalAllocBytes - before.TotalAllocBytes
	}
	var numGC uint32
	if after.NumGC >= before.NumGC {
		numGC = after.NumGC - before.NumGC
	}
	var pauseNS uint64
	if after.PauseTotalNS >= before.PauseTotalNS {
		pauseNS = after.PauseTotalNS - before.PauseTotalNS
	}
	const mib = 1024.0 * 1024.0
	return MemDelta{
		HeapAllocMB:  float64(after.HeapAllocBytes) / mib,
		HeapInuseMB:  float64(after.HeapInuseBytes) / mib,
		TotalAllocMB: float64(totalAlloc) / mib,
		NumGCDelta:   numGC,
		GCPauseMS:    float64(pauseNS) / 1e6,
	}
}

// BenchLog implements queueengine.Log in three modes:
//   - Real *wal.WAL mode (when WAL != nil): stages via wal.AppendStaged and
//     waits for durability via wal.WaitDurable before promoting commit on Table.
//   - Retaining *queue.LocalLog mode (when UseLocalLog is true and WAL == nil):
//     delegates directly to queue.NewLocalLog() while counting WAL payload bytes.
//   - Zero-retention in-memory mode (default when WAL == nil and !UseLocalLog):
//     mirrors queue.LocalLog commit/persist semantics under lockrank.QueueStage
//     without retaining historical WAL payloads in Go heap so MemStats reflects
//     the queue engine itself.
type BenchLog struct {
	stageMu lockrank.Mutex[lockrank.QueueStage]

	wal      *wal.WAL
	shardID  uint32
	term     uint64
	localLog *queueengine.LocalLog

	mu        sync.Mutex
	table     *queueengine.Table
	nextLSN   uint64
	committed atomic.Uint64

	walBytes  atomic.Int64
	stagedOps atomic.Int64
}

var _ queueengine.Log = (*BenchLog)(nil)

// BenchLogOptions configures a BenchLog.
type BenchLogOptions struct {
	// WAL is optional; when non-nil, records are written durably through it.
	WAL *wal.WAL
	// ShardID stamped into WAL records when WAL != nil (defaults to 1).
	ShardID uint32
	// Term stamped into WAL records when WAL != nil (defaults to 1).
	Term uint64
	// UseLocalLog delegates to a real *queue.LocalLog when WAL == nil.
	UseLocalLog bool
}

// NewBenchLog constructs a BenchLog. Call BindTable after queue.NewTable.
func NewBenchLog(opts BenchLogOptions) *BenchLog {
	if opts.ShardID == 0 {
		opts.ShardID = 1
	}
	if opts.Term == 0 {
		opts.Term = 1
	}
	l := &BenchLog{
		wal:     opts.WAL,
		shardID: opts.ShardID,
		term:    opts.Term,
	}
	if opts.WAL == nil && opts.UseLocalLog {
		l.localLog = queueengine.NewLocalLog()
	}
	return l
}

// BindTable attaches t so Finish promotes commits and updates PersistedCommitLSN.
func (l *BenchLog) BindTable(t *queueengine.Table) {
	l.mu.Lock()
	l.table = t
	l.mu.Unlock()
	if l.localLog != nil {
		l.localLog.BindTable(t)
	}
}

// LocalLog returns the underlying *queue.LocalLog when running in UseLocalLog mode, or nil.
func (l *BenchLog) LocalLog() *queueengine.LocalLog { return l.localLog }

// WAL returns the underlying *wal.WAL when running in real WAL mode, or nil.
func (l *BenchLog) WAL() *wal.WAL { return l.wal }

// WALBytes returns total logical payload bytes passed to Stage.
func (l *BenchLog) WALBytes() int64 { return l.walBytes.Load() }

// StagedCount returns total Stage calls.
func (l *BenchLog) StagedCount() int64 { return l.stagedOps.Load() }

// CommittedLSN returns the highest committed LSN observed by this log.
func (l *BenchLog) CommittedLSN() uint64 { return l.committed.Load() }

// ResetCounters zeros WALBytes and StagedCount.
func (l *BenchLog) ResetCounters() {
	l.walBytes.Store(0)
	l.stagedOps.Store(0)
}

// Stage implements queueengine.Log.
func (l *BenchLog) Stage(payload []byte) (queueengine.Staged, error) {
	l.walBytes.Add(int64(len(payload)))
	l.stagedOps.Add(1)

	if l.localLog != nil {
		return l.localLog.Stage(payload)
	}

	l.stageMu.Lock()
	defer l.stageMu.Unlock()

	if l.wal != nil {
		sa, err := l.wal.AppendStaged(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: l.shardID,
			Term:    l.term,
			Payload: payload,
		}, false)
		if err != nil {
			return queueengine.Staged{}, err
		}
		return queueengine.Staged{
			LSN:    sa.LSN,
			Append: sa,
		}, nil
	}

	l.mu.Lock()
	l.nextLSN++
	lsn := l.nextLSN
	l.mu.Unlock()
	return queueengine.Staged{LSN: lsn}, nil
}

// Finish implements queueengine.Log. Always calls Table.AdvanceCommit and
// Table.SetPersistedCommitLSN with zero BenchLog locks taken.
func (l *BenchLog) Finish(ctx context.Context, s queueengine.Staged) error {
	if l.localLog != nil {
		err := l.localLog.Finish(ctx, s)
		if err == nil {
			l.raiseCommitted(s.LSN)
		}
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if l.wal != nil {
		if err := l.wal.WaitDurable(s.Append); err != nil {
			return err
		}
	}
	l.raiseCommitted(s.LSN)

	l.mu.Lock()
	tbl := l.table
	l.mu.Unlock()
	if tbl != nil {
		// Raise persistedCommitLSN BEFORE AdvanceCommit (matching Shard.Finish)
		// so concurrent SpillAndCheckpoint never observes appliedLSN > persistedCommitLSN
		// and starves under continuous load.
		tbl.SetPersistedCommitLSN(s.LSN)
		tbl.AdvanceCommit(s.LSN)
	}
	return nil
}

// WaitCommitted implements queueengine.Log.
func (l *BenchLog) WaitCommitted(ctx context.Context, lsn uint64) error {
	if l.localLog != nil {
		return l.localLog.WaitCommitted(ctx, lsn)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if lsn <= l.committed.Load() {
		return nil
	}
	return ctx.Err()
}

func (l *BenchLog) raiseCommitted(lsn uint64) {
	for {
		cur := l.committed.Load()
		if lsn <= cur || l.committed.CompareAndSwap(cur, lsn) {
			return
		}
	}
}

// HarnessOptions configures an end-to-end queue benchmark Harness.
type HarnessOptions struct {
	// VShard is the virtual shard ID (defaults to 1).
	VShard coldqueue.VShardID
	// Seed seeds deterministic SimFS and workload RNGs (defaults to 1).
	Seed uint64
	// Clock supplies time to Table, ColdQueueStore, and WAL.
	// Defaults to sim.NewSimClock(2026-06-01T00:00:00Z).
	Clock sys.Clock

	// ColdFS optionally provides the backing FileStore for ODirectFIFOWheelStore.
	// If nil and ColdDir != "", opens sys.NewOSFileStore(ColdDir).
	// If both are empty/nil, creates a deterministic sim.SimFS with 4 KiB alignment check.
	ColdFS  sys.FileStore
	ColdDir string

	// IOPool configuration for ODirectFIFOWheelStore.
	// When SyncIO is true or IOWorkers <= 0, IOPool runs synchronously with 0 goroutines.
	IOWorkers int
	SyncIO    bool

	// ColdQueueStore tuning knobs (zero values use coldqueue defaults).
	MaxStagingBytes       int64
	MaxDedicatedBuffers   int
	PromoteThresholdBytes int64
	MaxOpenHandles        int
	StormThresholdBytes   int64

	// Table tuning knobs (zero values use queue defaults).
	OverlayBytes            int64
	MaxHotDRAMBytes         int64
	ArenaMaxBytes           int64
	MaxKHot                 int
	MinKHot                 int
	L0SlotMaxBytes          int64
	MaxParkTTLMS            int64
	DefaultProvisionalTTLMS int64
	DefaultLeaseTTLMS       int64
	PoisonOnFree            bool
	Observer                queue.ReadyObserver

	// WAL configuration:
	// - If WAL != nil, uses that WAL (caller retains ownership).
	// - Else if WALFS != nil or WALDir != "", opens a real *wal.WAL (owned by Harness).
	// - Else uses in-memory BenchLog (or *queue.LocalLog when UseLocalLog is true).
	WAL         *wal.WAL
	WALFS       sys.FileStore
	WALDir      string
	WALDelay    time.Duration
	WALLZ4      bool
	UseLocalLog bool
}

// Harness wires a complete end-to-end queue stack:
// queueengine.Table + coldqueue.ODirectFIFOWheelStore + cold.IOPool + CountingFileStore + BenchLog (LocalLog or *wal.WAL).
type Harness struct {
	VShard  coldqueue.VShardID
	Clock   sys.Clock
	simClk  *sim.SimClock
	ColdFS  *CountingFileStore
	WALFS   *CountingFileStore
	IOPool  *cold.IOPool
	Cold    *coldqueue.ODirectFIFOWheelStore
	WAL     *wal.WAL
	ownsWAL bool
	Log     *BenchLog
	Table   *queueengine.Table
	Hist    *OpHistograms

	closeOnce sync.Once
}

// NewHarness constructs and wires an end-to-end queue benchmark Harness.
func NewHarness(opts HarnessOptions) (*Harness, error) {
	if opts.VShard == 0 {
		opts.VShard = 1
	}
	if opts.Seed == 0 {
		opts.Seed = 1
	}

	clk := opts.Clock
	var simClk *sim.SimClock
	if clk == nil {
		simClk = sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
		clk = simClk
	} else if sc, ok := clk.(*sim.SimClock); ok {
		simClk = sc
	}

	// Build ColdFS wrapped in CountingFileStore.
	baseColdFS := opts.ColdFS
	if baseColdFS == nil {
		if opts.ColdDir != "" {
			var err error
			baseColdFS, err = sys.NewOSFileStore(opts.ColdDir)
			if err != nil {
				return nil, fmt.Errorf("queuebench: open cold dir: %w", err)
			}
		} else {
			sfs := sim.NewSimFS(sim.NewRand(opts.Seed))
			sfs.SetRequireAlignedIO(coldqueue.PageSize)
			baseColdFS = sfs
		}
	}
	countingColdFS := NewCountingFileStore(baseColdFS)

	// Build real cold.IOPool and wire into coldqueue.ODirectFIFOWheelStore.
	syncIO := opts.SyncIO || opts.IOWorkers <= 0
	ioPool := cold.NewIOPool(opts.IOWorkers, syncIO)

	coldStore, err := coldqueue.Open(coldqueue.Options{
		FS:                    countingColdFS,
		Clock:                 clk,
		IOPool:                ioPool,
		SyncIO:                syncIO,
		MaxStagingBytes:       opts.MaxStagingBytes,
		MaxDedicatedBuffers:   opts.MaxDedicatedBuffers,
		PromoteThresholdBytes: opts.PromoteThresholdBytes,
		MaxOpenHandles:        opts.MaxOpenHandles,
		StormThresholdBytes:   opts.StormThresholdBytes,
	})
	if err != nil {
		ioPool.Close()
		return nil, fmt.Errorf("queuebench: open coldqueue: %w", err)
	}

	// Optionally wire a real segmented *wal.WAL.
	w := opts.WAL
	ownsWAL := false
	var countingWALFS *CountingFileStore
	if w == nil && (opts.WALFS != nil || opts.WALDir != "") {
		baseWALFS := opts.WALFS
		if baseWALFS == nil {
			baseWALFS, err = sys.NewOSFileStore(opts.WALDir)
			if err != nil {
				_ = coldStore.Close()
				ioPool.Close()
				return nil, fmt.Errorf("queuebench: open WAL dir: %w", err)
			}
		}
		countingWALFS = NewCountingFileStore(baseWALFS)
		w, err = wal.Open(countingWALFS,
			wal.WithClock(clk),
			wal.WithWALDelay(opts.WALDelay),
			wal.WithLZ4(opts.WALLZ4),
		)
		if err != nil {
			_ = coldStore.Close()
			ioPool.Close()
			return nil, fmt.Errorf("queuebench: open WAL: %w", err)
		}
		ownsWAL = true
	}

	benchLog := NewBenchLog(BenchLogOptions{
		WAL:         w,
		ShardID:     uint32(opts.VShard),
		Term:        1,
		UseLocalLog: opts.UseLocalLog,
	})

	tbl, err := queueengine.NewTable(queueengine.TableOptions{
		VShard:                  opts.VShard,
		Log:                     benchLog,
		Clock:                   clk,
		Cold:                    coldStore,
		Observer:                opts.Observer,
		OverlayBytes:            opts.OverlayBytes,
		MaxHotDRAMBytes:         opts.MaxHotDRAMBytes,
		ArenaMaxBytes:           opts.ArenaMaxBytes,
		MaxKHot:                 opts.MaxKHot,
		MinKHot:                 opts.MinKHot,
		L0SlotMaxBytes:          opts.L0SlotMaxBytes,
		MaxParkTTLMS:            opts.MaxParkTTLMS,
		DefaultProvisionalTTLMS: opts.DefaultProvisionalTTLMS,
		DefaultLeaseTTLMS:       opts.DefaultLeaseTTLMS,
		PoisonOnFree:            opts.PoisonOnFree,
	})
	if err != nil {
		if ownsWAL && w != nil {
			_ = w.Close()
		}
		_ = coldStore.Close()
		ioPool.Close()
		return nil, fmt.Errorf("queuebench: new queue.Table: %w", err)
	}
	benchLog.BindTable(tbl)

	return &Harness{
		VShard:  opts.VShard,
		Clock:   clk,
		simClk:  simClk,
		ColdFS:  countingColdFS,
		WALFS:   countingWALFS,
		IOPool:  ioPool,
		Cold:    coldStore,
		WAL:     w,
		ownsWAL: ownsWAL,
		Log:     benchLog,
		Table:   tbl,
		Hist:    NewOpHistograms(0),
	}, nil
}

// SimClock returns the underlying *sim.SimClock if one is in use, else nil.
func (h *Harness) SimClock() *sim.SimClock { return h.simClk }

// Close tears down Table, ColdQueueStore, IOPool, and owned WAL cleanly.
func (h *Harness) Close() error {
	var firstErr error
	h.closeOnce.Do(func() {
		if h.Table != nil {
			if err := h.Table.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		if h.Cold != nil {
			if err := h.Cold.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		if h.IOPool != nil {
			h.IOPool.Close()
		}
		if h.ownsWAL && h.WAL != nil {
			if err := h.WAL.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	})
	return firstErr
}

// ResetMetrics zeros I/O counters, log counters, and latency histograms.
func (h *Harness) ResetMetrics() {
	h.ColdFS.Reset()
	if h.WALFS != nil {
		h.WALFS.Reset()
	}
	h.Log.ResetCounters()
	h.Hist.Reset()
}

// QueueStats returns exact hot-queue accounting from queueengine.Table.
func (h *Harness) QueueStats() queue.QueueStats {
	return h.Table.Stats()
}

// ColdStats returns exact block, staging-slab, and I/O accounting from ODirectFIFOWheelStore.
func (h *Harness) ColdStats() coldqueue.StoreStats {
	return h.Cold.Stats()
}

// TelemetrySnapshot returns the current Little's Law & Top-K observability snapshot.
func (h *Harness) TelemetrySnapshot(opts queue.TopKOptions) queue.TopKSnapshot {
	return h.Table.TelemetrySnapshot(h.Clock.NowMS(), opts)
}

// SpillAndCheckpoint flushes cold-eligible items up to the current PersistedCommitLSN
// and writes a durable 0x13 checkpoint block, recording latency in Hist.
func (h *Harness) SpillAndCheckpoint(ctx context.Context) (coldqueue.CheckpointData, bool, error) {
	pLSN := h.Table.Stats().PersistedCommitLSN
	t0 := time.Now()
	ckpt, wrote, err := h.Table.SpillAndCheckpoint(ctx, pLSN)
	h.Hist.Record(OpSpillCheckpoint, time.Since(t0))
	return ckpt, wrote, err
}

// PromoteAllDue loops Table.PromoteDue(ctx, nowMS) until no more due items are promoted.
func (h *Harness) PromoteAllDue(ctx context.Context) (int, error) {
	nowMS := h.Clock.NowMS()
	total := 0
	for {
		t0 := time.Now()
		n, err := h.Table.PromoteDue(ctx, nowMS)
		h.Hist.Record(OpPromoteDue, time.Since(t0))
		total += n
		if err != nil {
			return total, err
		}
		if n == 0 {
			return total, nil
		}
	}
}

// ConservationReport captures both QueueStats and ColdQueue StoreStats for
// exact quiescence conservation checks.
type ConservationReport struct {
	Queue queue.QueueStats
	Cold  coldqueue.StoreStats
}

// DataLiveBlocks returns the number of live non-checkpoint cold data blocks
// (0x10 dedicated + 0x11 shared slab + 0x12 wheel).
func (r ConservationReport) DataLiveBlocks() int64 {
	return r.Cold.LiveBlocks - r.Cold.CheckpointBlocks
}

// CheckConservation verifies zero leaked DRAM chunks, zero backlog/in-prog items,
// zero leaked staging slabs, zero pinned blocks, and zero leaked cold data blocks
// at quiescence. When allowCheckpointBlock is true, at most 1 rotating 0x13
// checkpoint block is permitted.
func (h *Harness) CheckConservation(allowCheckpointBlock bool) (ConservationReport, error) {
	rep := ConservationReport{
		Queue: h.Table.Stats(),
		Cold:  h.Cold.Stats(),
	}
	q := rep.Queue
	c := rep.Cold

	if q.BacklogSize != 0 || q.InProgCount != 0 || q.HotItemCount != 0 || q.L0ItemCount != 0 || q.ColdItemCount != 0 {
		return rep, fmt.Errorf(
			"queue conservation failed: backlog=%d inProg=%d hot=%d l0=%d cold=%d",
			q.BacklogSize, q.InProgCount, q.HotItemCount, q.L0ItemCount, q.ColdItemCount,
		)
	}
	if q.ReadyPointerCount != 0 {
		return rep, fmt.Errorf("queue conservation failed: readyPointers=%d, want 0", q.ReadyPointerCount)
	}
	if q.AllocatedHotChunks != 0 || q.AllocatedHotBytes != 0 {
		return rep, fmt.Errorf(
			"arena conservation failed: allocatedChunks=%d allocatedBytes=%d",
			q.AllocatedHotChunks, q.AllocatedHotBytes,
		)
	}
	maxCkpt := int64(0)
	if allowCheckpointBlock {
		maxCkpt = 1
	}
	if c.CheckpointBlocks > maxCkpt {
		return rep, fmt.Errorf("cold conservation failed: checkpointBlocks=%d, max=%d", c.CheckpointBlocks, maxCkpt)
	}
	if c.DedicatedBlocks != 0 || c.SharedSlabBlocks != 0 || c.WheelBlocks != 0 || rep.DataLiveBlocks() != 0 {
		return rep, fmt.Errorf(
			"cold block conservation failed: live=%d (dedicated=%d shared=%d wheel=%d ckpt=%d)",
			c.LiveBlocks, c.DedicatedBlocks, c.SharedSlabBlocks, c.WheelBlocks, c.CheckpointBlocks,
		)
	}
	if c.LiveItems != 0 || c.LiveSlots != 0 || c.AllocatedStagingSlabs != 0 || c.PinnedBlocks != 0 {
		return rep, fmt.Errorf(
			"cold resource conservation failed: liveItems=%d liveSlots=%d stagingSlabs=%d pinnedBlocks=%d",
			c.LiveItems, c.LiveSlots, c.AllocatedStagingSlabs, c.PinnedBlocks,
		)
	}
	return rep, nil
}

// --- Deterministic Workload Helpers ---

// MakeScopePath builds a deterministic 4-level ScopePath from small integer IDs.
func MakeScopePath(acct, env, app, group uint32) queue.ScopePath {
	var s queue.ScopePath
	binary.BigEndian.PutUint32(s.L1[:4], acct)
	binary.BigEndian.PutUint32(s.L2[:4], env)
	binary.BigEndian.PutUint32(s.L3[:4], app)
	binary.BigEndian.PutUint32(s.L4[:4], group)
	return s
}

// MakePointerKey builds a deterministic PointerKey.
func MakePointerKey(acct, env, app, group uint32, bucketID, keyHash uint64) queue.PointerKey {
	return queue.PointerKey{
		Scope:     MakeScopePath(acct, env, app, group),
		BucketVer: 1,
		BucketID:  bucketID,
		KeyHash:   keyHash,
	}
}

// MakeGroupID builds a 16-byte ULID-compatible GroupID whose top 48 bits encode
// tsMS in big-endian milliseconds (matching coldqueue.GroupTimestampMS).
func MakeGroupID(tsMS int64, seq uint64) [16]byte {
	var id [16]byte
	u := uint64(tsMS)
	id[0] = byte(u >> 40)
	id[1] = byte(u >> 32)
	id[2] = byte(u >> 24)
	id[3] = byte(u >> 16)
	id[4] = byte(u >> 8)
	id[5] = byte(u)
	binary.BigEndian.PutUint64(id[8:16], seq)
	return id
}

// PutItemID writes a deterministic 16-byte item ID into buf without allocating.
func PutItemID(buf *[16]byte, seq uint64) []byte {
	copy(buf[:8], "qitem---")
	binary.BigEndian.PutUint64(buf[8:16], seq)
	return buf[:]
}

const (
	payloadSlopBytes = 64 << 10
	base64Alphabet   = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
)

// PayloadPool contains pre-generated deterministic semi-compressible JSON-like
// payload templates so benchmark hot paths perform zero payload allocations.
type PayloadPool struct {
	mu    sync.RWMutex
	pools map[int][]byte
	seed  uint64
}

// NewPayloadPool constructs a PayloadPool pre-populated with sizes.
func NewPayloadPool(seed uint64, sizes ...int) *PayloadPool {
	p := &PayloadPool{
		pools: make(map[int][]byte, len(sizes)+2),
		seed:  seed,
	}
	for _, sz := range sizes {
		if sz > 0 {
			p.ensure(sz)
		}
	}
	return p
}

func (p *PayloadPool) ensure(size int) []byte {
	p.mu.RLock()
	buf := p.pools[size]
	p.mu.RUnlock()
	if buf != nil {
		return buf
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if buf = p.pools[size]; buf != nil {
		return buf
	}
	buf = generatePayload(p.seed^uint64(size)*0x9e3779b97f4a7c15, size+payloadSlopBytes)
	p.pools[size] = buf
	return buf
}

// Slice returns a read-only slice of exact length size at a deterministic offset
// derived from seq with zero heap allocations once size is prepared.
func (p *PayloadPool) Slice(size int, seq uint64) []byte {
	if size <= 0 {
		return nil
	}
	buf := p.ensure(size)
	off := int((seq * 4099) % payloadSlopBytes)
	return buf[off : off+size : off+size]
}

func generatePayload(seed uint64, n int) []byte {
	if n <= 0 {
		return nil
	}
	out := make([]byte, n)
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	const (
		prefix = `{"job":"step","attempt":1,"data":"`
		suffix = `"},`
		tokLen = 96
	)
	pos := 0
	for pos < n {
		pos += copy(out[pos:], prefix)
		rem := n - pos
		if rem <= 0 {
			break
		}
		tok := min(rem, tokLen)
		var r uint64
		bitsLeft := 0
		for i := 0; i < tok; i++ {
			if bitsLeft < 6 {
				r = rng.Uint64()
				bitsLeft = 64
			}
			out[pos+i] = base64Alphabet[r&63]
			r >>= 6
			bitsLeft -= 6
		}
		pos += tok
		if pos < n {
			pos += copy(out[pos:], suffix)
		}
	}
	return out
}
