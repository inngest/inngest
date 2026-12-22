package cluster

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/storemetrics"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/inngest/inngest/pkg/telemetry/metrics"
)

const (
	defaultMaxBatchRecords = 1024
	// defaultMaxInFlightBatches and defaultMaxInFlightBulkBatches stay at 1 in
	// low-level ReplicatorConfig so direct SimClock / DST / MemTransport tests
	// retain stop-and-wait determinism unless opted in. Production defaults
	// (8 Control / 2 Bulk) are applied at NodeConfig / clusterfx / CLI.
	defaultMaxInFlightBatches     = 1
	defaultMaxInFlightBulkBatches = 1

	// DefaultNodeReplMaxInFlightBatches caps concurrent in-flight Control-lane
	// replication batches per (shard, peer) in production (NodeConfig /
	// clusterfx / CLI). 8 hides cross-AZ RTT on high-rate shards without
	// flooding TCP control streams.
	// Higher: higher single-shard throughput over high-RTT links, at the cost
	// of more buffered reorder/retry state on followers and higher tail memory.
	// Lower: tighter in-flight memory and simpler recovery, at the cost of
	// RTT-bound throughput ceilings.
	DefaultNodeReplMaxInFlightBatches = 8
	// DefaultNodeReplMaxInFlightBulkBatches caps concurrent in-flight Bulk-lane
	// replication batches per (shard, peer) in production. 2 pipelines multi-MiB
	// transfers without saturating node bulk receive budgets.
	// Higher: faster large-payload replication, at the cost of higher bulk RAM
	// pressure and head-of-line contention with snapshots/reads.
	// Lower: stricter bulk memory isolation, at the cost of stop-and-wait stalls.
	DefaultNodeReplMaxInFlightBulkBatches = 2
	// DefaultReplMaxInFlightBytes caps unacknowledged replication bytes in
	// flight per (shard, peer) (16 MiB). Sized to feed 8 pipelined Control
	// batches and 2 Bulk batches alongside 512 KiB WAL batches.
	// Higher: sustains burst replication over higher BDP links, at the cost of
	// larger per-peer heap footprint across many shards.
	// Lower: tighter per-peer memory bounds, at the cost of stalling the
	// pipeline before MaxInFlightBatches is reached.
	DefaultReplMaxInFlightBytes = 16 << 20
	// DefaultReplMaxBulkBatchBytes caps coalesced Bulk-lane replication batches
	// (4 MiB), matching TCP BulkChunkThreshold so bulk replication amortizes RPC
	// overhead without hogging bulk receive buffers.
	// Higher: fewer Bulk RPCs for large payloads, at the cost of higher peak
	// bulk buffer RAM and longer per-batch tail latency.
	// Lower: finer bulk interleaving, at the cost of more per-batch RPC overhead.
	DefaultReplMaxBulkBatchBytes = 4 << 20
	// DefaultNodeBulkCoalesceRecordBytes sets the per-record encoded threshold
	// (64 KiB) above which consecutive large records may coalesce past
	// MaxSmallFrameBytes onto the Bulk TCP lane (up to MaxBulkBatchBytes);
	// smaller records (<= 64 KiB) stay on Control to avoid bulk-lane queuing.
	// Higher: keeps larger records on the low-latency Control lane, at the cost
	// of smaller batch coalescing ratios; lower: offloads medium records to Bulk.
	DefaultNodeBulkCoalesceRecordBytes = 64 << 10
	// DefaultNodePipelineMinControlBatchBytes sets the minimum pending byte size
	// (32 KiB) before launching an additional pipelined Control batch while one
	// is already in flight (idle peers always dispatch immediately so low-load
	// latency is unaffected).
	// Higher: larger coalesced pipelined batches (fewer RPCs/sec), at the cost
	// of slightly more batching wait before filling pipeline slots.
	// Lower: faster pipeline slot fill, at the cost of smaller, chattier batches.
	DefaultNodePipelineMinControlBatchBytes = 32 << 10
	// DefaultSlowFollowerFloorBytesPerSec is the baseline network transfer rate
	// (64 MiB/s) used for small-frame SLA wire-time normalization.
	DefaultSlowFollowerFloorBytesPerSec uint64 = 64 << 20

	defaultAckTimeout = 100 * time.Millisecond
	// defaultTimeoutEvictAfter is the smallest default TimeoutEvictAfter,
	// the time a peer in InSync or Expanding can go without an acked batch
	// before a timed out RPC evicts it.  a peer that misses AckTimeout once,
	// for example in a GC pause, stays in the commit quorum.  commits stop
	// while the primary waits for a dead peer, and it evicts that peer at most
	// one retry backoff and one AckTimeout after this time.
	defaultTimeoutEvictAfter = 300 * time.Millisecond
	// Slow-follower / slow-primary / anti-flap latency-SLA defaults are
	// colocated in controller.go (DefaultSlowFollowerThresholdUS et al.).
	defaultSlowFollowerThreshold = DefaultSlowFollowerThresholdUS
	defaultSlowFollowerDuration  = DefaultSlowFollowerDuration
	defaultCatchupReadyLag       = uint64(64)
	defaultPeerRetryBackoff      = 5 * time.Millisecond
	defaultPeerMaxRetryBackoff   = 100 * time.Millisecond
	defaultExpandRetryInterval   = 500 * time.Millisecond
	// defaultIdleHeartbeatInterval is the time between commit heartbeats to
	// a peer on an idle shard.  a follower that restarts starts at its
	// persisted commit point and learns the commit point only from them.
	defaultIdleHeartbeatInterval  = time.Second
	defaultLatencyWindowDuration  = 10 * time.Second
	defaultLatencyWindowMaxSample = 128
	minSlowLatencySamples         = 2

	replBatchHeaderBytes       = 72
	replRecordHeaderBytes      = 33
	maxTruncateAttempts        = 4
	slowFollowerNotifyCooldown = 100 * time.Millisecond

	defaultCatchupPaceInterval = 2 * time.Millisecond
	maxCatchupPaceInterval     = 100 * time.Millisecond
	maxCatchupPaceWait         = 250 * time.Millisecond
	// catchupPaceReplyMargin reserves headroom before ctx's deadline to deliver
	// the commit reply. Deadline clamping applies when ctx carries a deadline
	// (e.g., local/embedded callers; TCP stream RPCs cancel on client timeout
	// rather than shipping deadlines).
	catchupPaceReplyMargin   = 10 * time.Millisecond
	defaultExpandPaceTimeout = 10 * time.Second
)

// CatchupPacingStats is the catchup write pacing state of one primary shard.
type CatchupPacingStats struct {
	Active             bool
	WaitCount          uint64
	ReservationHorizon time.Duration
	MinInterval        time.Duration
	Interval           time.Duration
	ActiveSessions     int
	ExpandingPeers     int
}

type catchupPaceEntry struct {
	minInterval time.Duration
	interval    time.Duration
	// deadline is the monotonic time when the pacing of an expanding peer
	// ends.  zero means the catchup session watchdog ends it.
	deadline time.Duration
	// peerID is the follower of the catchup session.
	peerID string
}

// ReplicatorConfig configures a primary shard Replicator.
type ReplicatorConfig struct {
	ShardID                      uint32
	NodeID                       string
	Epoch                        uint64
	Term                         uint64
	BaseLSN                      uint64
	Replicas                     []string
	InSync                       []string
	Expanding                    []string
	Clock                        sys.Clock
	Transport                    RPCTransport
	Tail                         *Tail
	WAL                          *wal.WAL
	SetAutoSync                  func(bool)
	MaxBatchBytes                int
	MaxBatchRecords              int
	MaxInFlightBatches           int
	MaxInFlightBulkBatches       int
	MaxInFlightBytes             int
	MaxBulkBatchBytes            int
	BulkCoalesceRecordBytes      int
	PipelineMinControlBatchBytes int
	NodeByteBudget               *ReplByteBudget
	SlowFollowerFloorBytesPerSec uint64
	AckTimeout                   time.Duration
	TimeoutEvictAfter            time.Duration
	BulkAckTimeout               time.Duration
	SlowFollowerThresholdUS      uint64
	SlowFollowerDuration         time.Duration
	CatchupReadyLag              uint64
	RetryBackoff                 time.Duration
	ResolveAddr                  func(nodeID string) string
	OnCommitted                  func(lsn uint64)
	OnSlowFollower               func(peerID string, isHardTimeout bool, p99US uint64)
	OnBeginExpand                func(peerID string, peerBootID string)
	OnExpandingReady             func(peerID string, peerBootID string)
	OnPeerNeedCatchup            func(peerID string, ack ReplAckMsg)
	FlushPrimaryWAL              func() (durableLSN uint64, err error)
	VerifyPrimaryLease           func() error

	// PeerBootID returns the BootID that the table has for a peer node, or
	// "" when the table has none.  FlushPeers counts only the acks of that
	// process, so an ack from a process that a restart ended does not count.
	PeerBootID func(nodeID string) string

	// BarrierLSN is the LSN of this term's RecTermBarrier, or 0 when the
	// barrier already committed.  committedLSN does not advance below it, so
	// records of earlier terms commit only together with the barrier.
	BarrierLSN uint64

	// TermConfirmed reports whether CmdConfirmTermBarrier for this term
	// committed in the table.  until then followers get no commit point above
	// BaseLSN, because an election can still pick a PreBarrierInSync member
	// that does not have those records.  nil counts as confirmed.
	TermConfirmed func() bool

	Logger *slog.Logger

	shardKind ShardKind
	metrics   *nodeMetrics
}

func (c ReplicatorConfig) withDefaults() ReplicatorConfig {
	if c.Clock == nil {
		c.Clock = sys.NewRealClock()
	}
	explicitSmallBatch := c.MaxBatchBytes > 0 && c.MaxBatchBytes < MaxSmallFrameBytes
	if c.MaxBatchBytes <= 0 {
		c.MaxBatchBytes = MaxSmallFrameBytes
	}
	if c.MaxBatchRecords <= 0 {
		c.MaxBatchRecords = defaultMaxBatchRecords
	}
	if c.MaxInFlightBatches <= 0 {
		c.MaxInFlightBatches = defaultMaxInFlightBatches
	}
	if c.MaxInFlightBulkBatches <= 0 {
		c.MaxInFlightBulkBatches = defaultMaxInFlightBulkBatches
	}
	if c.MaxInFlightBytes <= 0 {
		c.MaxInFlightBytes = DefaultReplMaxInFlightBytes
	}
	if c.MaxBulkBatchBytes <= 0 {
		c.MaxBulkBatchBytes = DefaultReplMaxBulkBatchBytes
		if explicitSmallBatch && c.MaxBulkBatchBytes > c.MaxBatchBytes {
			c.MaxBulkBatchBytes = c.MaxBatchBytes
		}
	}
	if c.BulkCoalesceRecordBytes <= 0 || c.BulkCoalesceRecordBytes > MaxSmallFrameBytes {
		c.BulkCoalesceRecordBytes = MaxSmallFrameBytes
	}
	if c.MaxBulkBatchBytes <= MaxSmallFrameBytes {
		c.BulkCoalesceRecordBytes = MaxSmallFrameBytes
	}
	if c.PipelineMinControlBatchBytes < 0 {
		c.PipelineMinControlBatchBytes = 0
	}
	if c.SlowFollowerFloorBytesPerSec == 0 {
		c.SlowFollowerFloorBytesPerSec = DefaultSlowFollowerFloorBytesPerSec
	}
	if c.AckTimeout <= 0 {
		c.AckTimeout = defaultAckTimeout
	}
	if c.TimeoutEvictAfter <= 0 {
		c.TimeoutEvictAfter = max(c.AckTimeout, defaultTimeoutEvictAfter)
	}
	if c.BulkAckTimeout <= 0 {
		c.BulkAckTimeout = max(c.AckTimeout*10, 2*time.Second)
	}
	if c.SlowFollowerThresholdUS == 0 {
		c.SlowFollowerThresholdUS = defaultSlowFollowerThreshold
	}
	if c.SlowFollowerDuration <= 0 {
		c.SlowFollowerDuration = defaultSlowFollowerDuration
	}
	if c.CatchupReadyLag == 0 {
		c.CatchupReadyLag = defaultCatchupReadyLag
	}
	if c.RetryBackoff <= 0 {
		c.RetryBackoff = defaultPeerRetryBackoff
	}
	if c.ResolveAddr == nil {
		c.ResolveAddr = func(nodeID string) string { return nodeID }
	}
	return c
}

type deferredReclaim struct {
	walLSN  uint64
	release func()
}

type latencySample struct {
	atMono time.Duration
	us     uint64
}

type latencyWindow struct {
	windowDur time.Duration
	samples   []latencySample
	scratch   []uint64
	nextIdx   int
	full      bool
}

func newLatencyWindow(windowDur time.Duration) *latencyWindow {
	if windowDur <= 0 {
		windowDur = defaultLatencyWindowDuration
	}
	return &latencyWindow{
		windowDur: windowDur,
		samples:   make([]latencySample, defaultLatencyWindowMaxSample),
		scratch:   make([]uint64, 0, defaultLatencyWindowMaxSample),
	}
}

func (w *latencyWindow) add(nowMono time.Duration, us uint64) {
	w.samples[w.nextIdx] = latencySample{atMono: nowMono, us: us}
	w.nextIdx++
	if w.nextIdx >= len(w.samples) {
		w.nextIdx = 0
		w.full = true
	}
}

func (w *latencyWindow) p99(nowMono time.Duration) (uint64, int) {
	n := w.nextIdx
	if w.full {
		n = len(w.samples)
	}
	if n == 0 {
		return 0, 0
	}
	cutoff := nowMono - w.windowDur
	vals := w.scratch[:0]
	for i := range n {
		s := w.samples[i]
		if s.atMono >= cutoff {
			vals = append(vals, s.us)
		}
	}
	w.scratch = vals
	if len(vals) == 0 {
		return 0, 0
	}
	slices.Sort(vals)
	idx := (len(vals)*99+99)/100 - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(vals) {
		idx = len(vals) - 1
	}
	return vals[idx], len(vals)
}

type latencyStats struct {
	p99          uint64
	count        int
	slowCount    int
	hasSample    bool
	lastSampleAt time.Duration
	hasSlow      bool
	lastSlowAt   time.Duration
}

func (w *latencyWindow) slowStats(nowMono time.Duration, slowThresholdUS uint64) latencyStats {
	n := w.nextIdx
	if w.full {
		n = len(w.samples)
	}
	if n == 0 {
		return latencyStats{}
	}
	cutoff := nowMono - w.windowDur
	vals := w.scratch[:0]
	var st latencyStats
	for i := range n {
		s := w.samples[i]
		if s.atMono >= cutoff {
			vals = append(vals, s.us)
			if !st.hasSample || s.atMono > st.lastSampleAt {
				st.lastSampleAt = s.atMono
				st.hasSample = true
			}
			if slowThresholdUS > 0 && s.us > slowThresholdUS {
				st.slowCount++
				if !st.hasSlow || s.atMono > st.lastSlowAt {
					st.lastSlowAt = s.atMono
					st.hasSlow = true
				}
			}
		}
	}
	w.scratch = vals
	if len(vals) == 0 {
		return latencyStats{}
	}
	slices.Sort(vals)
	idx := (len(vals)*99+99)/100 - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(vals) {
		idx = len(vals) - 1
	}
	st.p99 = vals[idx]
	st.count = len(vals)
	return st
}

var closedReplBudgetCh = func() chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}()

// ReplByteBudget limits the memory that all shards on one node spend on
// encoded replication batches awaiting responses.  a shared limit keeps
// batches for slow followers on many shards from exhausting node memory.
// single records that exceed MaxInFlightBytes or the remaining node budget
// get separate, limited slots so those records can still reach a follower.
type ReplByteBudget struct {
	limit        int64
	used         atomic.Int64
	oversizedSem chan struct{}

	releaseGen atomic.Uint64
	hasWaiter  atomic.Bool
	waitMu     sync.Mutex
	waitCh     chan struct{}
}

// NewReplByteBudget creates a shared node-wide replication byte budget.
func NewReplByteBudget(limitBytes int64, oversizedSlots int) *ReplByteBudget {
	if limitBytes <= 0 {
		limitBytes = DefaultNodeReplByteBudgetBytes()
	}
	if oversizedSlots <= 0 {
		oversizedSlots = DefaultNodeReplOversizedSlots()
	}
	return &ReplByteBudget{
		limit:        limitBytes,
		oversizedSem: make(chan struct{}, oversizedSlots),
	}
}

// Limit returns the configured normal byte limit, or 0 if b is nil.
func (b *ReplByteBudget) Limit() int64 {
	if b == nil {
		return 0
	}
	return b.limit
}

// ReleaseGen returns a monotonic generation incremented on every budget release.
// Callers capture this lock-free before attempting TryAcquire and pass it to
// WaitChAfter only when blocked, avoiding mutex and channel churn on the
// uncontended hot path.
func (b *ReplByteBudget) ReleaseGen() uint64 {
	if b == nil {
		return 0
	}
	return b.releaseGen.Load()
}

// WaitCh returns a broadcast channel that closes whenever normal bytes or an
// oversized slot are released back to the budget.
func (b *ReplByteBudget) WaitCh() <-chan struct{} {
	if b == nil {
		return nil
	}
	b.waitMu.Lock()
	if b.waitCh == nil {
		b.waitCh = make(chan struct{})
	}
	ch := b.waitCh
	b.hasWaiter.Store(true)
	b.waitMu.Unlock()
	return ch
}

// WaitChAfter returns a broadcast channel that is already closed if any release
// occurred since seenGen, or closes on the next release.
func (b *ReplByteBudget) WaitChAfter(seenGen uint64) <-chan struct{} {
	if b == nil {
		return nil
	}
	if b.releaseGen.Load() != seenGen {
		return closedReplBudgetCh
	}
	b.waitMu.Lock()
	// Store hasWaiter before re-reading releaseGen so a concurrent releaser
	// cannot both miss hasWaiter and advance releaseGen unobserved.
	b.hasWaiter.Store(true)
	if b.releaseGen.Load() != seenGen {
		if b.waitCh == nil {
			b.hasWaiter.Store(false)
		}
		b.waitMu.Unlock()
		return closedReplBudgetCh
	}
	if b.waitCh == nil {
		b.waitCh = make(chan struct{})
	}
	ch := b.waitCh
	b.waitMu.Unlock()
	return ch
}

func (b *ReplByteBudget) signalWaiters() {
	b.releaseGen.Add(1)
	if !b.hasWaiter.Load() {
		return
	}
	b.waitMu.Lock()
	if b.waitCh != nil {
		close(b.waitCh)
		b.waitCh = nil
	}
	b.hasWaiter.Store(false)
	b.waitMu.Unlock()
}

// TryAcquireNormal reserves n bytes from the node-wide replication byte budget.
func (b *ReplByteBudget) TryAcquireNormal(n int64) bool {
	if b == nil || n <= 0 {
		return true
	}
	for {
		cur := b.used.Load()
		if cur+n > b.limit {
			return false
		}
		if b.used.CompareAndSwap(cur, cur+n) {
			return true
		}
	}
}

// ReleaseNormal returns n bytes to the node-wide replication byte budget.
func (b *ReplByteBudget) ReleaseNormal(n int64) {
	if b == nil || n <= 0 {
		return
	}
	b.used.Add(-n)
	b.signalWaiters()
}

// TryAcquireOversized acquires one bounded slot for an oversized single-record
// replication batch that exceeds MaxInFlightBytes or remaining node budget.
func (b *ReplByteBudget) TryAcquireOversized() bool {
	if b == nil {
		return true
	}
	select {
	case b.oversizedSem <- struct{}{}:
		return true
	default:
		return false
	}
}

// ReleaseOversized releases one oversized single-record replication slot.
func (b *ReplByteBudget) ReleaseOversized() {
	if b == nil {
		return
	}
	<-b.oversizedSem
	b.signalWaiters()
}

// UsedBytes returns the currently reserved normal byte count.
func (b *ReplByteBudget) UsedBytes() int64 {
	if b == nil {
		return 0
	}
	return b.used.Load()
}

// OversizedInUse returns the number of active oversized single-record slots.
func (b *ReplByteBudget) OversizedInUse() int {
	if b == nil {
		return 0
	}
	return len(b.oversizedSem)
}

type batchReservation struct {
	peer       *peerState
	nodeBudget *ReplByteBudget
	bytes      int
	oversized  bool
	released   atomic.Bool
}

func (res *batchReservation) release() {
	if res == nil || !res.released.CompareAndSwap(false, true) {
		return
	}
	if res.peer != nil && res.bytes > 0 {
		res.peer.mu.Lock()
		res.peer.physicalInFlightBytes -= res.bytes
		if res.peer.physicalInFlightBytes < 0 {
			res.peer.physicalInFlightBytes = 0
		}
		res.peer.mu.Unlock()
		signalWake(res.peer.inFlightCh)
	}
	if res.oversized {
		res.nodeBudget.ReleaseOversized()
	} else if res.bytes > 0 {
		res.nodeBudget.ReleaseNormal(int64(res.bytes))
	}
}

type inFlightBatch struct {
	seq             uint64
	sentGen         uint64
	term            uint64
	firstLSN        uint64
	lastLSN         uint64
	leaderCommitted uint64
	encodedBytes    int
	isBulk          bool
	isPipelined     bool
	isOversized     bool
	isBarrierOnly   bool
	hasPendingTrunc bool
	startMono       time.Duration

	done        bool
	endMono     time.Duration
	rttUS       uint64
	respID      uint8
	respPayload []byte
	err         error
	isTimeout   bool
}

type peerState struct {
	peerID string

	mu                     sync.Mutex
	bootID                 string
	inSync                 bool
	tableExpanding         bool
	expanding              bool
	seenPostCatchupAck     bool
	resetGen               uint64
	hasBeginExpandAttempt  bool
	lastBeginExpandAttempt time.Duration
	hasExpandAttempt       bool
	lastExpandAttempt      time.Duration
	hasExpandProbe         bool
	lastExpandProbe        time.Duration
	hasIdleHeartbeat       bool
	lastIdleHeartbeat      time.Duration
	hasBootProbe           bool
	lastBootProbe          time.Duration
	// a peer whose data batches fail gets TimeoutEvictAfter from
	// lastAckProgress before eviction.  ackWaitOpen is true from the first
	// failed data batch until the peer acks records, and a heartbeat ack
	// without new records does not clear it.
	lastAckProgress        time.Duration
	ackWaitOpen            bool
	nextLSN                uint64
	ackedLSN               uint64
	appliedLSN             uint64
	lastSentCommittedLSN   uint64
	hasPendingTruncate     bool
	pendingTruncateLSN     uint64
	pendingTruncateTerm    uint64
	pendingTruncateHash    uint64
	truncateAttempts       int
	inFlight               bool
	inFlightSeq            uint64
	inFlightQueue          []*inFlightBatch
	physicalInFlightBytes  int
	lastSendGate           chan struct{}
	consecutiveErrs        int
	hasOverlayBackpressure bool
	overlayBackpressureAt  time.Duration
	overlayLastAppliedLSN  uint64
	slowSince              time.Duration
	hasSlowSince           bool
	lastSlowSampleAt       time.Duration
	hasLastSlowSample      bool
	lastNeedCatchupAt      time.Duration
	hasSlowNotify          bool
	lastSlowNotifyAt       time.Duration
	lastSlowNotifyHard     bool
	lat                    *latencyWindow
	rawLat                 *latencyWindow
	commitWaitLat          *latencyWindow
	commitWaitLSN          uint64
	commitWaitSince        time.Duration
	warnLim                storemetrics.WarnLimiter

	inFlightWG    sync.WaitGroup
	inFlightCh    chan struct{}
	wakeCh        chan struct{}
	backoffWakeCh chan struct{}
	stopCh        chan struct{}
	doneCh        chan struct{}
	ctx           context.Context
	cancel        context.CancelFunc
}

// resetForNewBootLocked drops the progress that the old process of the peer
// acked.  the new process can have started on an empty disk, so only its own
// acks count toward commit and toward FlushPeers.
func (p *peerState) resetForNewBootLocked(bootID string, durableLSN, appliedLSN uint64) {
	p.commitWaitLSN = 0
	p.bootID = bootID
	if durableLSN < p.ackedLSN {
		p.ackedLSN = durableLSN
		p.nextLSN = durableLSN + 1
	}
	p.appliedLSN = min(p.appliedLSN, appliedLSN, p.ackedLSN)
	p.lastSentCommittedLSN = 0
}

// openAckWaitLocked starts the eviction window at sentMono, the send time of
// a failed data batch, when no window is open.  without this, the first write
// after an idle period evicts the peer on its first timeout.
func (p *peerState) openAckWaitLocked(sentMono time.Duration) {
	if !p.ackWaitOpen {
		p.ackWaitOpen = true
		p.lastAckProgress = max(p.lastAckProgress, sentMono)
	}
}

// closeAckWaitLocked records that the peer acked records or joined the
// commit quorum at nowMono.
func (p *peerState) closeAckWaitLocked(nowMono time.Duration) {
	p.ackWaitOpen = false
	p.lastAckProgress = nowMono
}

// ackStalledLocked reports whether a data batch to the peer failed and the
// peer then acked no records for window.
func (p *peerState) ackStalledLocked(nowMono, window time.Duration) bool {
	return p.ackWaitOpen && nowMono-p.lastAckProgress >= window
}

func (p *peerState) clearOverlayBackpressureLocked() {
	p.hasOverlayBackpressure = false
	p.overlayBackpressureAt = 0
	p.overlayLastAppliedLSN = 0
}

func isOverloadAck(ack ReplAckMsg) bool {
	return !ack.OK && !ack.NeedCatchup && !ack.NeedTruncate &&
		ack.OverloadReason != shard.OverloadUnknown
}

// Replicator manages asynchronous ISR replication from one primary shard to
// all peer replicas (both in-sync and expanding catchup followers), waits for
// every InSync and Expanding ack before commit, tracks follower P99 latency (excluding bulk writes over
// 256 KiB), and releases deferred delete slab reclamations once committed.
type Replicator struct {
	cfg    ReplicatorConfig
	logger *slog.Logger

	committedLSN atomic.Uint64
	stopped      atomic.Bool
	quorumPeers  atomic.Int32 // mirrors quorumPeerCountLocked() for lock-free WaitCommitted fast check

	mu              sync.Mutex
	epoch           uint64
	term            uint64
	headLSN         uint64
	localDurableLSN uint64
	localStagedLSN  uint64
	replicas        []string
	inSync          []string
	expanding       []string
	peers           map[string]*peerState
	// flushWaitCh wakes only FlushPeers / FlushPeersUpTo callers when local
	// durability or any peer ack advances (even if committedLSN does not).
	// Kept separate from WaitCommitted so local fsyncs and single-peer acks
	// never wake commit waiters.
	flushWaitCh    chan struct{}
	flushWaitTaken bool
	peerFailCh     chan struct{}
	peerFailOnce   sync.Once
	stopCh         chan struct{}
	reclaims       []deferredReclaim

	// commitWaitMu is a strict leaf lock (never held together with r.mu)
	// guarding the LSN-targeted min-heap of WaitCommitted callers.
	// commitWaiterPool is per-Replicator so pooled channels never cross
	// testing/synctest bubbles or shard lifecycles.
	commitWaitMu      sync.Mutex
	commitWaiterCount atomic.Int32
	commitWaiters     []*commitWaiter
	commitWaiterPool  sync.Pool

	// a required follower rejected or timed out on this WAL record.  until
	// it commits, one claim can wait here while others check sibling shards.
	claimBlockedLSN atomic.Uint64
	claimProbe      atomic.Bool

	// catchup write pacing of this shard.  pacingMu is a leaf lock.  do not
	// lock r.mu or p.mu after it, and do not wait while it is locked.
	pacingActive            atomic.Bool
	pacingWaitCount         atomic.Uint64
	pacingMu                sync.Mutex
	pacingSessions          map[uint64]catchupPaceEntry
	pacingExpanding         map[string]catchupPaceEntry
	unpacedSnapshot         map[string]bool
	needCatchupPaced        map[string]bool
	needCatchupPaceInterval map[string]time.Duration
	pacingInterval          time.Duration
	pacingNextMono          time.Duration
	pacingOffCh             chan struct{}
	pacingTimer             sys.Timer
}

// NewReplicator constructs and starts a Replicator for a primary shard.
func NewReplicator(cfg ReplicatorConfig) *Replicator {
	cfg = cfg.withDefaults()
	if cfg.Tail == nil {
		cfg.Tail = NewTail(0, 0)
		cfg.Tail.SetLogger(cfg.Logger)
	}
	r := &Replicator{
		cfg:                     cfg,
		logger:                  cfg.Logger,
		epoch:                   cfg.Epoch,
		term:                    cfg.Term,
		headLSN:                 cfg.BaseLSN,
		localDurableLSN:         cfg.BaseLSN,
		localStagedLSN:          cfg.BaseLSN,
		peers:                   make(map[string]*peerState),
		flushWaitCh:             make(chan struct{}),
		peerFailCh:              make(chan struct{}),
		stopCh:                  make(chan struct{}),
		pacingSessions:          make(map[uint64]catchupPaceEntry),
		pacingExpanding:         make(map[string]catchupPaceEntry),
		needCatchupPaced:        make(map[string]bool),
		needCatchupPaceInterval: make(map[string]time.Duration),
	}
	r.commitWaiterPool.New = func() any {
		return &commitWaiter{
			ch:  make(chan struct{}, 1),
			idx: -1,
		}
	}
	r.committedLSN.Store(cfg.BaseLSN)
	r.UpdateMembers(cfg.Epoch, cfg.Term, cfg.Replicas, cfg.InSync, cfg.Expanding)
	return r
}

// OnMutation implements engine.ReplicationHook by replicating rec to every
// InSync and Expanding peer.
func (r *Replicator) OnMutation(ctx context.Context, rec wal.Record) error {
	return r.Replicate(ctx, rec)
}

// OnMutationWithLocalSync implements overlapped primary WAL durability and
// follower replication: it immediately publishes rec into Tail and wakes all
// peer sender loops so followers receive and fsync in parallel while waitLocal
// completes the primary's local Fdatasync on the caller goroutine.
func (r *Replicator) OnMutationWithLocalSync(ctx context.Context, rec wal.Record, waitLocal func() error) error {
	var err error
	if r.cfg.metrics == nil || rec.LSN == 0 {
		err = r.onMutationWithLocalSync(ctx, rec, waitLocal)
	} else {
		startMono := r.cfg.Clock.MonoNow()
		err = r.onMutationWithLocalSync(ctx, rec, waitLocal)
		durUS := max((r.cfg.Clock.MonoNow() - startMono).Microseconds(), 0)
		r.cfg.metrics.observeQuorumCommit(r.cfg.shardKind, durUS, err == nil)
	}
	if err == nil && rec.LSN != 0 && r.pacingActive.Load() {
		// the record has committed.  cancellation during pacing must not
		// replace the replication result.  the record engine waits after
		// it releases its lifecycle lock so Close can proceed.
		if slot, offCh, ok := r.takeCatchupPaceSlot(); ok {
			if !engine.DeferPostCommitWaitContext(ctx, func(waitCtx context.Context) {
				_ = r.sleepCatchupPace(waitCtx, slot, offCh)
			}) {
				_ = r.sleepCatchupPace(ctx, slot, offCh)
			}
		}
	}
	return err
}

func (r *Replicator) onMutationWithLocalSync(ctx context.Context, rec wal.Record, waitLocal func() error) error {
	if r.stopped.Load() {
		return ErrNotPrimary
	}
	if rec.LSN == 0 {
		if waitLocal != nil {
			return waitLocal()
		}
		return nil
	}

	tailMax := r.cfg.Tail.AppendAndHead(rec)

	r.mu.Lock()
	if r.stopped.Load() {
		r.mu.Unlock()
		return ErrNotPrimary
	}
	if tailMax > r.headLSN {
		r.headLSN = tailMax
	}
	for _, p := range r.peers {
		signalWake(p.wakeCh)
	}
	r.mu.Unlock()

	if waitLocal != nil {
		if err := waitLocal(); err != nil {
			return err
		}
	}

	var actualDurable uint64
	if r.cfg.WAL != nil {
		actualDurable = r.cfg.WAL.ShardDurableLSN(r.cfg.ShardID)
	}

	r.mu.Lock()
	if r.stopped.Load() {
		r.mu.Unlock()
		return ErrNotPrimary
	}
	if rec.LSN > r.localStagedLSN {
		r.localStagedLSN = rec.LSN
	}
	localAdvanced := false
	if r.cfg.WAL == nil {
		if rec.LSN > r.localDurableLSN {
			r.localDurableLSN = rec.LSN
			localAdvanced = true
		}
	} else {
		if actualDurable > r.localDurableLSN {
			r.localDurableLSN = actualDurable
			localAdvanced = true
		}
		// Close the transition race where a write was staged with forceSync=false
		// right before InSync shrank to RF=1 (required == 0): never advance
		// localDurableLSN or commit an RF=1 write before primary WAL durability.
		if actualDurable < rec.LSN && r.quorumPeerCountLocked() == 0 {
			r.mu.Unlock()
			flushedDur, err := r.flushPrimaryWAL()
			if err != nil {
				return err
			}
			actualDurable = max(flushedDur, r.cfg.WAL.ShardDurableLSN(r.cfg.ShardID))
			if actualDurable < rec.LSN {
				return fmt.Errorf("cluster: RF=1 primary WAL flush durable LSN %d < record LSN %d", actualDurable, rec.LSN)
			}
			r.mu.Lock()
			if r.stopped.Load() {
				r.mu.Unlock()
				return ErrNotPrimary
			}
			if actualDurable > r.localDurableLSN {
				r.localDurableLSN = actualDurable
				localAdvanced = true
			}
		}
	}
	notify, leaseErr := r.recomputeCommittedLocked()
	if localAdvanced && !notify.advanced && leaseErr == nil && notify.flushCh == nil {
		// Wake only FlushPeers waiters blocked on primary local durability
		// without waking WaitCommitted callers when committedLSN did not move.
		notify.flushCh = r.detachFlushWaitChLocked()
	}
	alreadyCommitted := r.committedLSN.Load() >= rec.LSN
	r.mu.Unlock()
	r.fireCommitCallbacks(notify)
	if leaseErr != nil {
		return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, ErrNotPrimary)
	}
	if !alreadyCommitted {
		if err := r.WaitCommitted(ctx, rec.LSN); err != nil {
			return err
		}
	}
	// Re-verify primary lease and openness before acknowledging a write so a
	// primary that lost its lease or was fenced while awaiting acks never
	// returns success to the caller.
	if r.cfg.VerifyPrimaryLease != nil {
		if err := r.cfg.VerifyPrimaryLease(); err != nil {
			return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, ErrNotPrimary)
		}
	}
	return nil
}

// noteClaimBackpressure keeps one probe active until the affected WAL
// record commits.  a shorter retry must not lower an earlier limit.
func (r *Replicator) noteClaimBackpressure(lsn uint64) {
	if r.cfg.shardKind != ShardKindQueue || lsn <= r.committedLSN.Load() {
		return
	}
	for old := r.claimBlockedLSN.Load(); old < lsn; old = r.claimBlockedLSN.Load() {
		if r.claimBlockedLSN.CompareAndSwap(old, lsn) {
			return
		}
	}
}

func (r *Replicator) claimBackpressured() bool {
	if r == nil {
		return false
	}
	lsn := r.claimBlockedLSN.Load()
	return lsn != 0 && lsn > r.committedLSN.Load()
}

// CommittedLSN returns the highest WAL LSN committed by this replicator.
func (r *Replicator) CommittedLSN() uint64 {
	return r.committedLSN.Load()
}

// HeadLSN returns the highest WAL LSN observed on this primary shard.
func (r *Replicator) HeadLSN() uint64 {
	r.mu.Lock()
	head := r.headLSN
	r.mu.Unlock()
	if r.cfg.Tail != nil {
		if tailHead := r.cfg.Tail.MaxLSN(); tailHead > head {
			head = tailHead
		}
	}
	return head
}

func clampCatchupPaceInterval(d time.Duration) time.Duration {
	if d <= 0 {
		return defaultCatchupPaceInterval
	}
	return min(d, maxCatchupPaceInterval)
}

// SetCatchupSessionPacing starts or changes the write pacing of this shard for
// the catchup session sessionID of follower peerID.
func (r *Replicator) SetCatchupSessionPacing(sessionID uint64, peerID string, interval time.Duration) {
	r.setCatchupSessionPacing(sessionID, peerID, interval, 0)
}

func (r *Replicator) setCatchupSessionPacing(sessionID uint64, peerID string, interval, minInterval time.Duration) {
	if sessionID == 0 || r.stopped.Load() {
		return
	}
	interval = clampCatchupPaceInterval(interval)
	r.pacingMu.Lock()
	if r.stopped.Load() {
		r.pacingMu.Unlock()
		return
	}
	if r.pacingSessions == nil {
		r.pacingSessions = make(map[uint64]catchupPaceEntry)
	}
	r.pacingSessions[sessionID] = catchupPaceEntry{
		minInterval: minInterval,
		interval:    interval,
		peerID:      peerID,
	}
	r.recomputePacingLocked()
	r.pacingMu.Unlock()
}

// ClearCatchupSessionPacing ends the write pacing of the session sessionID.
func (r *Replicator) ClearCatchupSessionPacing(sessionID uint64) {
	if sessionID == 0 {
		return
	}
	r.pacingMu.Lock()
	if _, ok := r.pacingSessions[sessionID]; ok {
		delete(r.pacingSessions, sessionID)
		r.recomputePacingLocked()
	}
	r.pacingMu.Unlock()
}

// TransferSessionPacingToExpanding moves the pacing of a catchup session to
// the expanding follower followerID.  pacing then continues until followerID
// is in InSync, aborts, needs catchup, or timeout expires.
func (r *Replicator) TransferSessionPacingToExpanding(sessionID uint64, followerID string, timeout time.Duration) {
	r.pacingMu.Lock()
	entry, wasPaced := r.pacingSessions[sessionID]
	delete(r.pacingSessions, sessionID)
	if wasPaced && followerID != "" && !r.stopped.Load() {
		if timeout <= 0 {
			timeout = defaultExpandPaceTimeout
		}
		if r.pacingExpanding == nil {
			r.pacingExpanding = make(map[string]catchupPaceEntry)
		}
		r.pacingExpanding[followerID] = catchupPaceEntry{
			interval: entry.interval,
			deadline: r.cfg.Clock.MonoNow() + timeout,
			peerID:   followerID,
		}
	}
	r.recomputePacingLocked()
	r.pacingMu.Unlock()
}

// ClearExpandingPacing ends the pacing of followerID after CatchupDone.
func (r *Replicator) ClearExpandingPacing(followerID string) {
	if followerID == "" {
		return
	}
	r.pacingMu.Lock()
	if _, ok := r.pacingExpanding[followerID]; ok {
		delete(r.pacingExpanding, followerID)
		r.recomputePacingLocked()
	}
	r.pacingMu.Unlock()
}

// expireCatchupPacing clears the retry interval.  only an aborted
// session needs a new snapshot without write delays.
func (r *Replicator) expireCatchupPacing(sessionID uint64, peerID string, retry bool) {
	r.pacingMu.Lock()
	defer r.pacingMu.Unlock()
	if _, ok := r.pacingSessions[sessionID]; !ok {
		return
	}
	delete(r.pacingSessions, sessionID)
	if peerID != "" {
		delete(r.needCatchupPaced, peerID)
		delete(r.needCatchupPaceInterval, peerID)
		delete(r.pacingExpanding, peerID)
		if retry {
			if r.unpacedSnapshot == nil {
				r.unpacedSnapshot = make(map[string]bool)
			}
			r.unpacedSnapshot[peerID] = true
		}
	}
	r.recomputePacingLocked()
}

func (r *Replicator) isUnpacedSnapshot(peerID string) bool {
	if peerID == "" {
		return false
	}
	r.pacingMu.Lock()
	defer r.pacingMu.Unlock()
	return r.unpacedSnapshot[peerID]
}

func (r *Replicator) clearUnpacedSnapshot(peerID string) {
	if peerID == "" {
		return
	}
	r.pacingMu.Lock()
	delete(r.unpacedSnapshot, peerID)
	r.pacingMu.Unlock()
}

// IsPeerNeedCatchupPaced reports whether the next session starts paced.
func (r *Replicator) IsPeerNeedCatchupPaced(peerID string) bool {
	if peerID == "" {
		return false
	}
	r.pacingMu.Lock()
	defer r.pacingMu.Unlock()
	return r.needCatchupPaced[peerID]
}

// PeerNeedCatchupPaceInterval returns the initial pacing interval to use when
// peerID starts its next catchup session after a prior tail eviction or live
// buffer overflow.
func (r *Replicator) PeerNeedCatchupPaceInterval(peerID string) (time.Duration, bool) {
	if peerID == "" {
		return 0, false
	}
	r.pacingMu.Lock()
	defer r.pacingMu.Unlock()
	if !r.needCatchupPaced[peerID] {
		return 0, false
	}
	if d := r.needCatchupPaceInterval[peerID]; d > 0 {
		return d, true
	}
	return defaultCatchupPaceInterval, true
}

func (r *Replicator) recordCatchupOverflow(peerID string, interval time.Duration) {
	if peerID == "" {
		return
	}
	r.pacingMu.Lock()
	if !r.stopped.Load() {
		if r.needCatchupPaced == nil {
			r.needCatchupPaced = make(map[string]bool)
		}
		if r.needCatchupPaceInterval == nil {
			r.needCatchupPaceInterval = make(map[string]time.Duration)
		}
		prev := r.needCatchupPaceInterval[peerID]
		wasPaced := r.needCatchupPaced[peerID]
		r.needCatchupPaced[peerID] = true

		next := clampCatchupPaceInterval(interval)
		if wasPaced {
			// Escalate exponentially on repeated overflows for the same peer so
			// a slow link whose first live batch overflows before completing
			// still converges on an effective pacing interval.
			base := max(prev, defaultCatchupPaceInterval)
			if doubled := clampCatchupPaceInterval(base * 2); doubled > next {
				next = doubled
			}
		}
		if next > prev {
			r.needCatchupPaceInterval[peerID] = next
		}
	}
	r.pacingMu.Unlock()
}

func (r *Replicator) recordExpandingNeedCatchup(peerID string) {
	if peerID == "" {
		return
	}
	r.pacingMu.Lock()
	if !r.stopped.Load() {
		if r.needCatchupPaced == nil {
			r.needCatchupPaced = make(map[string]bool)
		}
		r.needCatchupPaced[peerID] = true
	}
	if _, ok := r.pacingExpanding[peerID]; ok {
		delete(r.pacingExpanding, peerID)
		r.recomputePacingLocked()
	}
	r.pacingMu.Unlock()
}

// clearPeerPacingAndRetry ends the expanding pacing of peerID.  clearRetry
// also clears the paced start of its next session.  removed also ends the
// pacing of its catchup sessions, because a follower that left Replicas sends
// no more catchup requests, and its sessions would keep the shard paced until
// the session watchdog fires.
func (r *Replicator) clearPeerPacingAndRetry(peerID string, clearRetry, removed bool) {
	if peerID == "" {
		return
	}
	r.pacingMu.Lock()
	changed := false
	if clearRetry {
		delete(r.unpacedSnapshot, peerID)
		delete(r.needCatchupPaced, peerID)
		delete(r.needCatchupPaceInterval, peerID)
	}
	if _, ok := r.pacingExpanding[peerID]; ok {
		delete(r.pacingExpanding, peerID)
		changed = true
	}
	if removed {
		for id, e := range r.pacingSessions {
			if e.peerID == peerID {
				delete(r.pacingSessions, id)
				changed = true
			}
		}
	}
	if changed {
		r.recomputePacingLocked()
	}
	r.pacingMu.Unlock()
}

// CatchupPacingStats returns a snapshot of this shard's catchup pacing state.
func (r *Replicator) CatchupPacingStats() CatchupPacingStats {
	r.pacingMu.Lock()
	defer r.pacingMu.Unlock()
	var horizon, floor time.Duration
	if r.pacingActive.Load() {
		horizon = max(r.pacingNextMono-r.cfg.Clock.MonoNow(), 0)
		for _, session := range r.pacingSessions {
			floor = max(floor, session.minInterval)
		}
	}
	return CatchupPacingStats{
		ReservationHorizon: horizon,
		MinInterval:        floor,
		Active:             r.pacingActive.Load(),
		WaitCount:          r.pacingWaitCount.Load(),
		Interval:           r.pacingInterval,
		ActiveSessions:     len(r.pacingSessions),
		ExpandingPeers:     len(r.pacingExpanding),
	}
}

func (r *Replicator) recomputePacingLocked() {
	now := r.cfg.Clock.MonoNow()
	var (
		maxInterval      time.Duration
		earliestDeadline time.Duration
	)
	for _, e := range r.pacingSessions {
		if e.interval > maxInterval {
			maxInterval = e.interval
		}
	}
	for id, e := range r.pacingExpanding {
		if e.deadline > 0 && now >= e.deadline {
			delete(r.pacingExpanding, id)
			continue
		}
		if e.interval > maxInterval {
			maxInterval = e.interval
		}
		if e.deadline > 0 && (earliestDeadline == 0 || e.deadline < earliestDeadline) {
			earliestDeadline = e.deadline
		}
	}

	if r.pacingTimer != nil {
		r.pacingTimer.Stop()
		r.pacingTimer = nil
	}

	if maxInterval == 0 || r.stopped.Load() {
		wasActive := r.pacingActive.Swap(false)
		r.pacingInterval = 0
		r.pacingNextMono = 0
		if wasActive && r.pacingOffCh != nil {
			close(r.pacingOffCh)
			r.pacingOffCh = nil
		}
		return
	}

	wasActive := r.pacingActive.Swap(true)
	if wasActive && maxInterval < r.pacingInterval {
		// scale the remaining wait so new writes use the faster replay rate.
		// writes with a timer keep their slots and can finish later.
		remaining := max(r.pacingNextMono-now, 0)
		r.pacingNextMono = now + remaining*maxInterval/r.pacingInterval
	}
	r.pacingInterval = maxInterval
	if !wasActive {
		r.pacingNextMono = now
		r.pacingOffCh = make(chan struct{})
	}

	if earliestDeadline > 0 {
		rem := max(earliestDeadline-now, time.Millisecond)
		r.pacingTimer = r.cfg.Clock.AfterFunc(rem, func() {
			r.pacingMu.Lock()
			r.recomputePacingLocked()
			r.pacingMu.Unlock()
		})
	}
}

// waitCatchupPace waits for the next free pacing slot of this shard.
func (r *Replicator) waitCatchupPace(ctx context.Context) error {
	slot, offCh, ok := r.takeCatchupPaceSlot()
	if !ok {
		return nil
	}
	return r.sleepCatchupPace(ctx, slot, offCh)
}

// takeCatchupPaceSlot reserves slots in arrival order up to the wait limit.
// cancelled writes leave their slots behind.  the limit keeps those slots
// from delaying new replies for the rest of the catchup session.
func (r *Replicator) takeCatchupPaceSlot() (slot time.Duration, offCh chan struct{}, ok bool) {
	if !r.pacingActive.Load() {
		return 0, nil, false
	}
	r.pacingMu.Lock()
	defer r.pacingMu.Unlock()
	if !r.pacingActive.Load() || r.pacingInterval <= 0 {
		return 0, nil, false
	}
	now := r.cfg.Clock.MonoNow()
	expired := false
	for id, e := range r.pacingExpanding {
		if e.deadline > 0 && now >= e.deadline {
			delete(r.pacingExpanding, id)
			expired = true
		}
	}
	if expired {
		r.recomputePacingLocked()
		if !r.pacingActive.Load() || r.pacingInterval <= 0 {
			return 0, nil, false
		}
	}
	limit := now + maxCatchupPaceWait
	slot = min(max(now, r.pacingNextMono), limit)
	next := slot + r.pacingInterval
	r.pacingNextMono = min(next, limit)
	if m := r.cfg.metrics; m != nil {
		k := shardKindIndex(r.cfg.shardKind)
		m.catchupPacingReservations[k].Add(1)
		if next > limit {
			m.catchupPacingSaturated[k].Add(1)
		}
	}
	if slot <= now {
		return 0, nil, false
	}
	return slot, r.pacingOffCh, true
}

// sleepCatchupPace waits until the monotonic time slot.  it stops early when
// pacing ends, the replicator stops or ctx is done.
func (r *Replicator) sleepCatchupPace(ctx context.Context, slot time.Duration, offCh chan struct{}) error {
	start := r.cfg.Clock.MonoNow()
	wait := slot - start
	if wait <= 0 {
		return nil
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		if deadline, ok := ctx.Deadline(); ok {
			// leave time for the reply without changing the next write's slot.
			wait = min(wait, time.Until(deadline)-catchupPaceReplyMargin)
		}
	}
	if wait <= 0 {
		return nil
	}
	timerCh := make(chan struct{})
	timer := r.cfg.Clock.AfterFunc(wait, func() {
		close(timerCh)
	})
	r.pacingWaitCount.Add(1)
	var (
		doneCh  <-chan struct{}
		waitErr error
	)
	if ctx != nil {
		doneCh = ctx.Done()
	}
	select {
	case <-timerCh:
	case <-offCh:
		timer.Stop()
	case <-r.stopCh:
		timer.Stop()
		waitErr = ErrNotPrimary
	case <-doneCh:
		timer.Stop()
		waitErr = ctx.Err()
	}
	r.cfg.metrics.observeCatchupPacingWait(r.cfg.shardKind, max(r.cfg.Clock.MonoNow()-start, 0))
	return waitErr
}

// SetHeadLSN advances the replicator's target head LSN for records already
// durably persisted in the primary WAL and present in Tail (such as a newly
// appended RecTermBarrier), wakes peer sender loops, and recomputes
// committedLSN.
func (r *Replicator) SetHeadLSN(lsn uint64) {
	if lsn == 0 || r.stopped.Load() {
		return
	}
	r.mu.Lock()
	if r.stopped.Load() {
		r.mu.Unlock()
		return
	}
	if lsn > r.headLSN {
		r.headLSN = lsn
	}
	if lsn > r.localStagedLSN {
		r.localStagedLSN = lsn
	}
	if r.cfg.WAL == nil {
		if lsn > r.localDurableLSN {
			r.localDurableLSN = lsn
		}
	} else if dur := min(lsn, r.cfg.WAL.ShardDurableLSN(r.cfg.ShardID)); dur > r.localDurableLSN {
		r.localDurableLSN = dur
	}
	for _, p := range r.peers {
		signalWake(p.wakeCh)
	}
	notify, _ := r.recomputeCommittedLocked()
	r.mu.Unlock()
	r.fireCommitCallbacks(notify)
}

// Replicate appends rec into the shard's DRAM tail, wakes peer sender loops,
// and blocks until committedLSN >= rec.LSN, ctx is cancelled, or the replicator
// is stopped.
func (r *Replicator) Replicate(ctx context.Context, rec wal.Record) error {
	return r.OnMutationWithLocalSync(ctx, rec, nil)
}

// WaitCommitted blocks until committedLSN >= lsn, ctx is cancelled, or the
// replicator is stopped. Fast-path checks committedLSN atomically without locks.
func (r *Replicator) WaitCommitted(ctx context.Context, lsn uint64) error {
	if lsn == 0 || r.committedLSN.Load() >= lsn {
		return nil
	}
	// count wakes locally so waiters do not update a shared counter on
	// every peer ack.
	var wakes [kvCommitWakeCount]int64
	measure := r.cfg.shardKind == ShardKindKV && r.cfg.metrics != nil
	if measure {
		start := r.cfg.Clock.MonoNow()
		defer func() {
			r.cfg.metrics.observeKVCommitWait(r.cfg.Clock.MonoNow()-start, wakes)
		}()
	}
	for {
		if r.committedLSN.Load() >= lsn {
			return nil
		}
		if r.stopped.Load() {
			return ErrNotPrimary
		}
		if r.cfg.VerifyPrimaryLease != nil {
			if err := r.cfg.VerifyPrimaryLease(); err != nil {
				return ErrNotPrimary
			}
		}

		// If membership shrank to RF=1 while this write was buffered and
		// waiting for follower acks, flush the primary WAL before committing.
		// On the normal RF>=2 path (quorumPeers > 0), skip r.mu completely.
		hadQuorum := r.quorumPeers.Load() > 0
		if r.cfg.WAL != nil && !hadQuorum {
			r.mu.Lock()
			if r.committedLSN.Load() >= lsn {
				r.mu.Unlock()
				return nil
			}
			if r.stopped.Load() {
				r.mu.Unlock()
				return ErrNotPrimary
			}
			if r.quorumPeerCountLocked() == 0 && r.headLSN >= lsn && r.localDurableLSN < lsn {
				r.mu.Unlock()
				flushedDur, err := r.flushPrimaryWAL()
				if err != nil {
					return err
				}
				actualDurable := max(flushedDur, r.cfg.WAL.ShardDurableLSN(r.cfg.ShardID))
				if actualDurable < lsn {
					return fmt.Errorf("cluster: RF=1 primary WAL flush durable LSN %d < target LSN %d", actualDurable, lsn)
				}
				r.mu.Lock()
				if r.stopped.Load() {
					r.mu.Unlock()
					return ErrNotPrimary
				}
				if actualDurable > r.localDurableLSN {
					r.localDurableLSN = actualDurable
				}
				notify, leaseErr := r.recomputeCommittedLocked()
				committedNow := r.committedLSN.Load() >= lsn
				r.mu.Unlock()
				r.fireCommitCallbacks(notify)
				if leaseErr != nil {
					return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, ErrNotPrimary)
				}
				if committedNow {
					return nil
				}
				continue
			}
			r.mu.Unlock()
		}

		// Register waiter before re-checking committedLSN, stopped, and RF=1
		// transition (Dekker ordering with notifyCommitWaiters /
		// broadcastCommitWaiters).  Stop() sets stopped and broadcasts all
		// waiters via w.ch, so select does not share r.stopCh's hchan.lock.
		w := r.registerCommitWaiter(lsn)
		before := r.committedLSN.Load()
		if before >= lsn {
			r.unregisterCommitWaiter(w, false)
			return nil
		}
		if r.stopped.Load() {
			r.unregisterCommitWaiter(w, false)
			return ErrNotPrimary
		}
		if r.cfg.WAL != nil && hadQuorum && r.quorumPeers.Load() == 0 {
			r.unregisterCommitWaiter(w, false)
			continue
		}

		if ctx != nil {
			select {
			case <-w.ch:
				r.unregisterCommitWaiter(w, true)
			case <-ctx.Done():
				r.unregisterCommitWaiter(w, false)
				return ctx.Err()
			}
		} else {
			<-w.ch
			r.unregisterCommitWaiter(w, true)
		}
		if r.stopped.Load() {
			return ErrNotPrimary
		}
		if measure {
			switch after := r.committedLSN.Load(); {
			case after >= lsn:
				wakes[kvCommitWakeCommitted]++
			case after > before:
				wakes[kvCommitWakePartial]++
			default:
				wakes[kvCommitWakeUnchanged]++
			}
		}
	}
}

// WaitCommittedOrPeerFailure waits until committedLSN >= lsn, returning
// (true, nil) if committed, (false, nil) if an in-sync peer failed a batch
// attempt (allowing callers to hand off to an asynchronous wait without
// blocking table reconciliation), or (false, err) on stop/cancellation.
func (r *Replicator) WaitCommittedOrPeerFailure(ctx context.Context, lsn uint64) (bool, error) {
	if lsn == 0 || r.committedLSN.Load() >= lsn {
		return true, nil
	}
	for {
		if r.committedLSN.Load() >= lsn {
			return true, nil
		}
		if r.stopped.Load() {
			return false, ErrNotPrimary
		}

		w := r.registerCommitWaiter(lsn)
		if r.committedLSN.Load() >= lsn {
			r.unregisterCommitWaiter(w, false)
			return true, nil
		}
		if r.stopped.Load() {
			r.unregisterCommitWaiter(w, false)
			return false, ErrNotPrimary
		}

		select {
		case <-w.ch:
			r.unregisterCommitWaiter(w, true)
		case <-r.peerFailCh:
			r.unregisterCommitWaiter(w, false)
			if r.committedLSN.Load() >= lsn {
				return true, nil
			}
			return false, nil
		case <-ctx.Done():
			r.unregisterCommitWaiter(w, false)
			return false, ctx.Err()
		}
	}
}

func (r *Replicator) signalPeerFailure() {
	r.peerFailOnce.Do(func() {
		close(r.peerFailCh)
	})
}

// DeferReclaim invokes release immediately if committedLSN >= walLSN, or
// queues it to run as soon as committedLSN reaches walLSN (or when the
// replicator stops).
func (r *Replicator) DeferReclaim(walLSN uint64, release func()) {
	if release == nil {
		return
	}
	if walLSN == 0 || r.committedLSN.Load() >= walLSN || r.stopped.Load() {
		release()
		return
	}

	r.mu.Lock()
	if r.committedLSN.Load() >= walLSN || r.stopped.Load() {
		r.mu.Unlock()
		release()
		return
	}
	r.reclaims = append(r.reclaims, deferredReclaim{
		walLSN:  walLSN,
		release: release,
	})
	r.mu.Unlock()
}

// UpdateMembers updates the shard's replica, in-sync, and table-driven
// expanding membership sets, spawning senders for added peers, stopping senders
// for removed peers, and recomputing committedLSN (for example when a slow
// follower is shrunk out of InSync or aborted out of Expanding).
func (r *Replicator) UpdateMembers(epoch, term uint64, replicas, inSync, expanding []string) {
	r.mu.Lock()
	if r.stopped.Load() {
		r.mu.Unlock()
		return
	}
	if term < r.term || (term == r.term && epoch < r.epoch) {
		r.mu.Unlock()
		return
	}
	epochAdvanced := term > r.term || epoch > r.epoch
	if epoch > r.epoch {
		r.epoch = epoch
	}
	if term > r.term {
		r.term = term
	}
	r.replicas = slices.Clone(replicas)
	r.inSync = slices.Clone(inSync)
	r.expanding = slices.Clone(expanding)

	inSyncSet := make(map[string]bool, len(inSync))
	for _, id := range inSync {
		inSyncSet[id] = true
	}
	expandingSet := make(map[string]bool, len(expanding))
	for _, id := range expanding {
		if !inSyncSet[id] {
			expandingSet[id] = true
		}
	}
	replicaSet := make(map[string]bool, len(replicas))
	for _, id := range replicas {
		if id == "" || id == r.cfg.NodeID {
			continue
		}
		replicaSet[id] = true
	}

	// Stop peers no longer in Replicas.
	var toStop []*peerState
	var clearPacingAndRetry []string
	var clearPacingOnly []string
	var removedPeers []string
	for id, p := range r.peers {
		if !replicaSet[id] {
			delete(r.peers, id)
			toStop = append(toStop, p)
			removedPeers = append(removedPeers, id)
		}
	}

	// Update existing peers and spawn senders for new peers.
	minTailLSN := r.cfg.Tail.MinLSN()
	nowMono := r.cfg.Clock.MonoNow()
	for id := range replicaSet {
		isInSync := inSyncSet[id]
		isTableExpanding := expandingSet[id]
		if p, exists := r.peers[id]; exists {
			p.mu.Lock()
			wasInSync := p.inSync
			wasTableExpanding := p.tableExpanding
			p.inSync = isInSync
			p.tableExpanding = isTableExpanding
			if !isInSync && !isTableExpanding {
				p.commitWaitLSN = 0
			}
			if isInSync {
				clearPacingAndRetry = append(clearPacingAndRetry, id)
				if !wasInSync || epochAdvanced {
					p.expanding = false
					p.seenPostCatchupAck = false
					p.hasBeginExpandAttempt = false
					p.lastBeginExpandAttempt = 0
					p.hasExpandAttempt = false
					p.lastExpandAttempt = 0
				}
				if !wasInSync {
					p.consecutiveErrs = 0
					p.closeAckWaitLocked(nowMono)
					p.clearOverlayBackpressureLocked()
					p.hasSlowSince = false
					p.slowSince = 0
					p.hasLastSlowSample = false
					p.lastSlowSampleAt = 0
				}
			} else if isTableExpanding {
				if !wasTableExpanding {
					p.hasExpandAttempt = false
					p.lastExpandAttempt = 0
					p.hasExpandProbe = false
					p.consecutiveErrs = 0
					p.closeAckWaitLocked(nowMono)
					p.clearOverlayBackpressureLocked()
				}
			} else if wasTableExpanding {
				clearPacingOnly = append(clearPacingOnly, id)
				p.expanding = false
				p.seenPostCatchupAck = false
				p.hasBeginExpandAttempt = false
				p.lastBeginExpandAttempt = 0
				p.hasExpandAttempt = false
				p.lastExpandAttempt = 0
			}
			p.mu.Unlock()
			if epochAdvanced || isInSync != wasInSync || isTableExpanding != wasTableExpanding {
				signalWake(p.backoffWakeCh)
				signalWake(p.wakeCh)
			}
			continue
		}
		if isInSync {
			clearPacingAndRetry = append(clearPacingAndRetry, id)
		}
		startLSN := r.headLSN + 1
		if minTailLSN > 0 {
			startLSN = minTailLSN
		} else if startLSN == 0 {
			startLSN = 1
		}
		p := r.newPeerLocked(id, isInSync, false, isTableExpanding, startLSN)
		r.peers[id] = p
		go r.peerLoop(p)
		signalWake(p.wakeCh)
	}

	wantAutoSync := len(inSync) <= 1 || r.inSyncPeerCountLocked() == 0
	quorumPeers := r.quorumPeerCountLocked()
	r.quorumPeers.Store(int32(quorumPeers))
	needAutoSyncPreFlush := false
	if r.cfg.SetAutoSync != nil {
		if !wantAutoSync {
			r.cfg.SetAutoSync(false)
		} else if r.cfg.WAL == nil || r.committedLSN.Load() <= r.cfg.WAL.ShardDurableLSN(r.cfg.ShardID) {
			r.cfg.SetAutoSync(true)
		} else {
			needAutoSyncPreFlush = true
		}
	}

	notify, _ := r.recomputeCommittedLocked()
	if quorumPeers == 0 && r.cfg.WAL != nil && r.localDurableLSN < r.headLSN {
		// Wake all WaitCommitted callers (even when committedLSN advanced
		// partway to localDurableLSN) so buffered writes above localDurableLSN
		// flush the primary WAL and commit under RF=1.
		notify.broadcastCommit = true
	}
	if notify.flushCh == nil {
		// Wake any FlushPeers / FlushPeersUpTo waiter when membership changes
		// (e.g. a lagging peer was removed without moving committedLSN).
		notify.flushCh = r.detachFlushWaitChLocked()
	}
	r.mu.Unlock()
	for _, id := range clearPacingAndRetry {
		r.clearPeerPacingAndRetry(id, true, false)
	}
	for _, id := range removedPeers {
		r.clearPeerPacingAndRetry(id, true, true)
	}
	for _, id := range clearPacingOnly {
		r.clearPeerPacingAndRetry(id, false, false)
	}
	r.fireCommitCallbacks(notify)

	if needAutoSyncPreFlush {
		flushedDur, err := r.flushPrimaryWAL()
		r.mu.Lock()
		if !r.stopped.Load() {
			if err == nil && r.cfg.WAL != nil {
				dur := max(flushedDur, r.cfg.WAL.ShardDurableLSN(r.cfg.ShardID))
				if dur > r.localDurableLSN {
					r.localDurableLSN = dur
				}
			}
			stillAutoSync := len(r.inSync) <= 1 || r.inSyncPeerCountLocked() == 0
			if stillAutoSync && r.cfg.SetAutoSync != nil {
				r.cfg.SetAutoSync(true)
			}
			notify2, _ := r.recomputeCommittedLocked()
			r.mu.Unlock()
			r.fireCommitCallbacks(notify2)
		} else {
			r.mu.Unlock()
		}
	}

	for _, p := range toStop {
		r.stopPeer(p)
	}
}

// RegisterExpanding starts or repositions a live streaming sender for peerID
// bound to the follower process identity peerBootID starting at fromLSN. Once
// peerID acks past catchup at >= committedLSN, OnBeginExpand is invoked so the
// primary proposes CmdBeginExpand; once peerID appears in committed
// ShardRow.Expanding and acks >= headLSN, OnExpandingReady is invoked so the
// primary proposes CmdExpandInSync. It returns false if the replicator is
// stopped or peerID is invalid.
func (r *Replicator) RegisterExpanding(peerID string, peerBootID string, fromLSN uint64) bool {
	if peerID == "" || peerID == r.cfg.NodeID {
		return false
	}
	if fromLSN == 0 {
		fromLSN = 1
	}

	r.mu.Lock()
	if r.stopped.Load() {
		r.mu.Unlock()
		return false
	}
	if p, exists := r.peers[peerID]; exists {
		p.mu.Lock()
		isInSync := p.inSync
		p.resetGen++
		p.commitWaitLSN = 0
		p.bootID = peerBootID
		p.expanding = true
		p.seenPostCatchupAck = false
		p.hasBeginExpandAttempt = false
		p.lastBeginExpandAttempt = 0
		p.hasExpandAttempt = false
		p.lastExpandAttempt = 0
		p.consecutiveErrs = 0
		p.closeAckWaitLocked(r.cfg.Clock.MonoNow())
		p.clearOverlayBackpressureLocked()
		p.hasSlowSince = false
		p.slowSince = 0
		p.hasLastSlowSample = false
		p.lastSlowSampleAt = 0
		p.nextLSN = fromLSN
		p.ackedLSN = fromLSN - 1
		p.appliedLSN = 0
		p.lastSentCommittedLSN = 0
		p.hasPendingTruncate = false
		p.pendingTruncateLSN = 0
		p.pendingTruncateTerm = 0
		p.pendingTruncateHash = 0
		p.truncateAttempts = 0
		p.mu.Unlock()
		signalWake(p.inFlightCh)
		signalWake(p.backoffWakeCh)
		signalWake(p.wakeCh)
		notify, _ := r.recomputeCommittedLocked()
		r.mu.Unlock()
		if isInSync {
			r.ClearExpandingPacing(peerID)
		}
		r.fireCommitCallbacks(notify)
		return true
	}

	p := r.newPeerLocked(peerID, false, true, false, fromLSN)
	p.resetGen = 1
	p.bootID = peerBootID
	p.seenPostCatchupAck = false
	p.ackedLSN = fromLSN - 1
	p.appliedLSN = 0
	p.lastSentCommittedLSN = 0
	r.peers[peerID] = p
	go r.peerLoop(p)
	signalWake(p.wakeCh)
	notify, _ := r.recomputeCommittedLocked()
	r.mu.Unlock()
	r.fireCommitCallbacks(notify)
	return true
}

func (r *Replicator) newPeerLocked(peerID string, inSync, expanding, tableExpanding bool, startLSN uint64) *peerState {
	ctx, cancel := context.WithCancel(context.Background())
	var initialAcked uint64
	if inSync && startLSN > 1 {
		initialAcked = min(startLSN-1, r.committedLSN.Load())
	}
	return &peerState{
		peerID:               peerID,
		inSync:               inSync,
		expanding:            expanding,
		tableExpanding:       tableExpanding,
		nextLSN:              startLSN,
		ackedLSN:             initialAcked,
		appliedLSN:           initialAcked,
		lastSentCommittedLSN: initialAcked,
		lastAckProgress:      r.cfg.Clock.MonoNow(),
		lat:                  newLatencyWindow(defaultLatencyWindowDuration),
		rawLat:               newLatencyWindow(defaultLatencyWindowDuration),
		commitWaitLat:        newLatencyWindow(defaultLatencyWindowDuration),
		inFlightCh:           make(chan struct{}, 1),
		wakeCh:               make(chan struct{}, 1),
		backoffWakeCh:        make(chan struct{}, 1),
		stopCh:               make(chan struct{}),
		doneCh:               make(chan struct{}),
		ctx:                  ctx,
		cancel:               cancel,
	}
}

func (r *Replicator) stopPeer(p *peerState) {
	p.cancel()
	select {
	case <-p.stopCh:
	default:
		close(p.stopCh)
	}
	<-p.doneCh
}

// peerBootIDs returns the table BootID of each peer, or nil without
// PeerBootID.  it calls PeerBootID without r.mu, because the callback reads
// the table.
func (r *Replicator) peerBootIDs() map[string]string {
	if r.cfg.PeerBootID == nil {
		return nil
	}
	r.mu.Lock()
	ids := make([]string, 0, len(r.peers))
	for id := range r.peers {
		ids = append(ids, id)
	}
	r.mu.Unlock()
	out := make(map[string]string, len(ids))
	for _, id := range ids {
		out[id] = r.cfg.PeerBootID(id)
	}
	return out
}

// FlushPeers waits until the primary's own WAL is durable up to headLSN and
// all current in-sync followers have durably acknowledged and applied up to
// headLSN (or ctx expires / replicator stops). Used by planned TransferPrimary
// so leadership handoff incurs zero RF dip and never advances committedLSN past
// local WAL durability.  an ack counts only when it comes from the process
// that PeerBootID names.
func (r *Replicator) FlushPeers(ctx context.Context) (uint64, error) {
	for {
		wantBoot := r.peerBootIDs()
		r.mu.Lock()
		if r.stopped.Load() {
			lsn := r.committedLSN.Load()
			r.mu.Unlock()
			return lsn, ErrNotPrimary
		}
		target := r.headLSN
		if r.cfg.WAL != nil {
			if dur := r.cfg.WAL.ShardDurableLSN(r.cfg.ShardID); dur > r.localDurableLSN {
				r.localDurableLSN = dur
			}
		}
		localDurable := r.localDurableLSN >= target
		if !localDurable && (r.cfg.FlushPrimaryWAL != nil || r.cfg.WAL != nil) {
			r.mu.Unlock()
			dur, err := r.flushPrimaryWAL()
			if err != nil {
				return r.committedLSN.Load(), err
			}
			r.mu.Lock()
			if r.stopped.Load() {
				lsn := r.committedLSN.Load()
				r.mu.Unlock()
				return lsn, ErrNotPrimary
			}
			if r.cfg.WAL != nil {
				dur = max(dur, r.cfg.WAL.ShardDurableLSN(r.cfg.ShardID))
			}
			if dur > r.localDurableLSN {
				r.localDurableLSN = dur
			}
			target = r.headLSN
			localDurable = r.localDurableLSN >= target
		}
		allCaughtUp := localDurable
		for _, p := range r.peers {
			p.mu.Lock()
			inQuorum := p.inSync || p.tableExpanding
			acked := p.ackedLSN
			bootCurrent := wantBoot[p.peerID] == "" || p.bootID == wantBoot[p.peerID]
			p.mu.Unlock()
			if inQuorum && (acked < target || !bootCurrent) {
				allCaughtUp = false
				signalWake(p.wakeCh)
			}
		}
		if allCaughtUp {
			notify, leaseErr := r.recomputeCommittedLocked()
			if leaseErr != nil {
				lsn := r.committedLSN.Load()
				r.mu.Unlock()
				r.fireCommitCallbacks(notify)
				return lsn, leaseErr
			}
			lsn := r.committedLSN.Load()
			if lsn >= target {
				allApplied := true
				for _, p := range r.peers {
					p.mu.Lock()
					if p.inSync && p.appliedLSN < lsn && p.lastSentCommittedLSN < lsn {
						allApplied = false
						signalWake(p.wakeCh)
					}
					p.mu.Unlock()
				}
				if allApplied {
					r.mu.Unlock()
					r.fireCommitCallbacks(notify)
					return lsn, nil
				}
			}
			ch := r.takeFlushWaitChLocked()
			stopCh := r.stopCh
			r.mu.Unlock()
			r.fireCommitCallbacks(notify)

			select {
			case <-ch:
			case <-stopCh:
				return r.committedLSN.Load(), ErrNotPrimary
			case <-ctx.Done():
				return r.committedLSN.Load(), ctx.Err()
			}
			continue
		}
		ch := r.takeFlushWaitChLocked()
		stopCh := r.stopCh
		r.mu.Unlock()

		select {
		case <-ch:
		case <-stopCh:
			return r.committedLSN.Load(), ErrNotPrimary
		case <-ctx.Done():
			return r.committedLSN.Load(), ctx.Err()
		}
	}
}

// FlushPeersUpTo waits until the primary's own WAL is durable up to targetLSN
// and all current in-sync followers have durably acknowledged and received the
// commit watermark up to targetLSN, without advancing committedLSN past
// targetLSN or re-verifying primary lease for newer uncommitted records.
func (r *Replicator) FlushPeersUpTo(ctx context.Context, targetLSN uint64) error {
	if targetLSN == 0 {
		return nil
	}
	for {
		r.mu.Lock()
		if r.stopped.Load() {
			r.mu.Unlock()
			return ErrNotPrimary
		}
		if r.cfg.WAL != nil {
			if dur := r.cfg.WAL.ShardDurableLSN(r.cfg.ShardID); dur > r.localDurableLSN {
				r.localDurableLSN = dur
			}
		}
		localDurable := r.localDurableLSN >= targetLSN
		if !localDurable && (r.cfg.FlushPrimaryWAL != nil || r.cfg.WAL != nil) {
			r.mu.Unlock()
			dur, err := r.flushPrimaryWAL()
			if err != nil {
				return err
			}
			r.mu.Lock()
			if r.stopped.Load() {
				r.mu.Unlock()
				return ErrNotPrimary
			}
			if r.cfg.WAL != nil {
				dur = max(dur, r.cfg.WAL.ShardDurableLSN(r.cfg.ShardID))
			}
			if dur > r.localDurableLSN {
				r.localDurableLSN = dur
			}
			localDurable = r.localDurableLSN >= targetLSN
		}
		allReady := localDurable
		for _, p := range r.peers {
			p.mu.Lock()
			if p.inSync && (p.ackedLSN < targetLSN || (p.appliedLSN < targetLSN && p.lastSentCommittedLSN < targetLSN)) {
				allReady = false
				signalWake(p.wakeCh)
			}
			p.mu.Unlock()
		}
		if allReady {
			r.mu.Unlock()
			return nil
		}
		ch := r.takeFlushWaitChLocked()
		stopCh := r.stopCh
		r.mu.Unlock()

		select {
		case <-ch:
		case <-stopCh:
			return ErrNotPrimary
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (r *Replicator) slowSampleStaleDuration() time.Duration {
	// Treat a peer's latency window as idle/recovered once no recent non-barrier
	// batch (or no recent slow sample) has arrived within half of
	// SlowFollowerDuration so BuildReport clears stale spikes well before the
	// controller's SlowFollowerDuration elapses.
	d := r.cfg.SlowFollowerDuration / 2
	if d <= 0 {
		d = r.cfg.SlowFollowerDuration
	}
	return d
}

// FollowerAckP99US returns a snapshot of the current sliding P99 small-frame
// replication ack latency (in microseconds) for each peer follower with recent
// non-barrier traffic. Idle peers and single-sample outliers are omitted so
// stale spikes cannot latch slow-follower shrinks.
func (r *Replicator) FollowerAckP99US() map[string]uint64 {
	nowMono := r.cfg.Clock.MonoNow()
	staleDur := r.slowSampleStaleDuration()
	r.mu.Lock()
	peers := make([]*peerState, 0, len(r.peers))
	for _, p := range r.peers {
		peers = append(peers, p)
	}
	r.mu.Unlock()

	if len(peers) == 0 {
		return nil
	}
	out := make(map[string]uint64, len(peers))
	for _, p := range peers {
		p.mu.Lock()
		st := p.lat.slowStats(nowMono, r.cfg.SlowFollowerThresholdUS)
		p.mu.Unlock()
		if st.count < minSlowLatencySamples || !st.hasSample || nowMono-st.lastSampleAt >= staleDur {
			continue
		}
		if st.p99 > r.cfg.SlowFollowerThresholdUS {
			if st.slowCount < minSlowLatencySamples || !st.hasSlow || nowMono-st.lastSlowAt >= staleDur {
				continue
			}
		}
		out[p.peerID] = st.p99
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// FollowerRawAckP99US returns a snapshot of the unadjusted (raw wire RTT) P99
// small-frame replication ack latency in microseconds for observability.
func (r *Replicator) FollowerRawAckP99US() map[string]uint64 {
	nowMono := r.cfg.Clock.MonoNow()
	staleDur := r.slowSampleStaleDuration()
	r.mu.Lock()
	peers := make([]*peerState, 0, len(r.peers))
	for _, p := range r.peers {
		peers = append(peers, p)
	}
	r.mu.Unlock()

	if len(peers) == 0 {
		return nil
	}
	out := make(map[string]uint64, len(peers))
	for _, p := range peers {
		p.mu.Lock()
		st := p.rawLat.slowStats(nowMono, r.cfg.SlowFollowerThresholdUS)
		p.mu.Unlock()
		if st.count < minSlowLatencySamples || !st.hasSample || nowMono-st.lastSampleAt >= staleDur {
			continue
		}
		out[p.peerID] = st.p99
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// PeerAckedLSN returns the latest LSN acknowledged by peerID, or 0 if unknown.
func (r *Replicator) PeerAckedLSN(peerID string) uint64 {
	r.mu.Lock()
	p, ok := r.peers[peerID]
	r.mu.Unlock()
	if !ok {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ackedLSN
}

// PeerStatus reports live replication progress, latency, and error diagnostics
// for one peer follower tracked by a primary shard's Replicator.
type PeerStatus struct {
	NodeID              string `json:"node_id"`
	InSync              bool   `json:"in_sync"`
	Expanding           bool   `json:"expanding"`
	AckedLSN            uint64 `json:"acked_lsn"`
	AppliedLSN          uint64 `json:"applied_lsn"`
	LagLSN              uint64 `json:"lag_lsn"`
	AckP99US            uint64 `json:"ack_p99_us,omitempty"`
	CommitWaitP99US     uint64 `json:"commit_wait_p99_us,omitempty"`
	CommitWaitSamples   int    `json:"commit_wait_samples,omitempty"`
	CommitWaitLSN       uint64 `json:"commit_wait_lsn,omitempty"`
	CommitWaitPendingUS uint64 `json:"commit_wait_pending_us,omitempty"`
	ConsecutiveErrs     int    `json:"consecutive_errs,omitempty"`
	LastErr             string `json:"last_err,omitempty"`
	LastErrAt           int64  `json:"last_err_at,omitempty"`
	OverlayBackpressure bool   `json:"overlay_backpressure,omitempty"`
	TruncateAttempts    int    `json:"truncate_attempts,omitempty"`
}

// PeerStatuses returns a read-only diagnostic snapshot of every tracked peer
// follower's replication progress, lag, latency, and error state, sorted by
// NodeID.
func (r *Replicator) PeerStatuses() []PeerStatus {
	var nowMono time.Duration
	if r.cfg.Clock != nil {
		nowMono = r.cfg.Clock.MonoNow()
	}
	stopped := r.stopped.Load()
	r.mu.Lock()
	headLSN := max(r.headLSN, r.committedLSN.Load())
	peers := make([]*peerState, 0, len(r.peers))
	for _, p := range r.peers {
		peers = append(peers, p)
	}
	r.mu.Unlock()

	if len(peers) == 0 {
		return nil
	}
	out := make([]PeerStatus, 0, len(peers))
	for _, p := range peers {
		p.mu.Lock()
		inSync := p.inSync
		expanding := p.expanding || p.tableExpanding
		acked := p.ackedLSN
		applied := p.appliedLSN
		errs := p.consecutiveErrs
		overlayBP := p.hasOverlayBackpressure
		truncAttempts := p.truncateAttempts
		p99, _ := p.lat.p99(nowMono)
		var waitP99, pending uint64
		var samples int
		if p.commitWaitLat != nil {
			waitP99, samples = p.commitWaitLat.p99(nowMono)
		}
		waitLSN := p.commitWaitLSN
		if waitLSN != 0 && !stopped && r.cfg.Clock != nil {
			pending = uint64(max(nowMono-p.commitWaitSince, 0).Microseconds())
		}
		p.mu.Unlock()

		_, lastErr, lastErrAt := p.warnLim.Snapshot()

		var lagLSN uint64
		if headLSN > acked {
			lagLSN = headLSN - acked
		}
		out = append(out, PeerStatus{
			NodeID:              p.peerID,
			InSync:              inSync,
			Expanding:           expanding,
			AckedLSN:            acked,
			AppliedLSN:          applied,
			LagLSN:              lagLSN,
			AckP99US:            p99,
			CommitWaitP99US:     waitP99,
			CommitWaitSamples:   samples,
			CommitWaitPendingUS: pending,
			CommitWaitLSN:       waitLSN,
			ConsecutiveErrs:     errs,
			LastErr:             lastErr,
			LastErrAt:           lastErrAt,
			OverlayBackpressure: overlayBP,
			TruncateAttempts:    truncAttempts,
		})
	}
	slices.SortFunc(out, func(a, b PeerStatus) int {
		return cmp.Compare(a.NodeID, b.NodeID)
	})
	return out
}

// PeerDebugStats returns a read-only snapshot of every tracked peer follower's
// replication progress, lag, and latency, sorted by NodeID.
func (r *Replicator) PeerDebugStats() []PeerReplDebug {
	statuses := r.PeerStatuses()
	if len(statuses) == 0 {
		return nil
	}
	out := make([]PeerReplDebug, 0, len(statuses))
	for _, st := range statuses {
		out = append(out, PeerReplDebug{
			NodeID:              st.NodeID,
			InSync:              st.InSync,
			Expanding:           st.Expanding,
			AckedLSN:            st.AckedLSN,
			AppliedLSN:          st.AppliedLSN,
			LagLSN:              st.LagLSN,
			AckP99US:            st.AckP99US,
			CommitWaitP99US:     st.CommitWaitP99US,
			CommitWaitSamples:   st.CommitWaitSamples,
			CommitWaitLSN:       st.CommitWaitLSN,
			CommitWaitPendingUS: st.CommitWaitPendingUS,
			ConsecutiveErrs:     st.ConsecutiveErrs,
		})
	}
	return out
}

func (r *Replicator) shardKindLabel() string {
	return shardKindNames[shardKindIndex(r.cfg.shardKind)]
}

func (r *Replicator) recordReplBatchError(p *peerState, reason string, err error, logWarn bool, extra ...any) {
	kind := r.shardKindLabel()
	metrics.IncrStatestoreReplBatchErrorsCounter(context.Background(), 1, metrics.CounterOpt{
		PkgName: storemetrics.PkgName,
		Tags: map[string]any{
			"shard_kind": kind,
			"reason":     reason,
		},
	})
	if !logWarn || p == nil {
		return
	}
	if err == nil {
		err = errors.New(reason)
	}
	if shouldLog, consec, suppressed := p.warnLim.Fail(r.cfg.Clock.MonoNow(), r.cfg.Clock.Now(), err); shouldLog {
		attrs := make([]any, 0, len(extra)+14)
		attrs = append(attrs,
			"shard_id", r.cfg.ShardID,
			"shard_kind", kind,
			"peer_id", p.peerID,
			"reason", reason,
			"err", err,
			"consecutive_errs", consec,
			"suppressed_warns", suppressed,
		)
		attrs = append(attrs, extra...)
		defaultLogger(r.logger).Warn("replicator: peer batch error", attrs...)
	}
}

func (r *Replicator) recordPeerWarnOnly(p *peerState, reason string, err error, extra ...any) {
	if p == nil {
		return
	}
	if err == nil {
		err = errors.New(reason)
	}
	if shouldLog, consec, suppressed := p.warnLim.Fail(r.cfg.Clock.MonoNow(), r.cfg.Clock.Now(), err); shouldLog {
		attrs := make([]any, 0, len(extra)+14)
		attrs = append(attrs,
			"shard_id", r.cfg.ShardID,
			"shard_kind", r.shardKindLabel(),
			"peer_id", p.peerID,
			"reason", reason,
			"err", err,
			"consecutive_errs", consec,
			"suppressed_warns", suppressed,
		)
		attrs = append(attrs, extra...)
		defaultLogger(r.logger).Warn("replicator: peer replication warning", attrs...)
	}
}

func (r *Replicator) recordPeerRecovered(p *peerState, ackedLSN uint64) {
	if p == nil {
		return
	}
	if recovered, prevConsec, suppressed := p.warnLim.Succeed(); recovered {
		defaultLogger(r.logger).Info("replicator: peer replication recovered",
			"shard_id", r.cfg.ShardID,
			"shard_kind", r.shardKindLabel(),
			"peer_id", p.peerID,
			"acked_lsn", ackedLSN,
			"prev_consecutive_errs", prevConsec,
			"suppressed_warns", suppressed,
		)
	}
}

// CanShrinkPeer reports whether shrinking peerID out of InSync preserves at
// least one durable or in-sync replica containing every record up to committedLSN.
// If another in-sync follower remains, at least one remaining in-sync follower
// must have acknowledged committedLSN. If shrinking drops the shard to RF=1,
// the primary's own WAL is flushed and verified durable up to committedLSN.
func (r *Replicator) CanShrinkPeer(peerID string) bool {
	committed := r.committedLSN.Load()

	r.mu.Lock()
	inSyncPeers := 0
	otherInSyncCovers := false
	targetIsInSync := false
	for id, p := range r.peers {
		p.mu.Lock()
		isInSync := p.inSync
		acked := p.ackedLSN
		p.mu.Unlock()
		if !isInSync {
			continue
		}
		inSyncPeers++
		if id == peerID {
			targetIsInSync = true
			continue
		}
		if acked >= committed {
			otherInSyncCovers = true
		}
	}
	r.mu.Unlock()

	if !targetIsInSync {
		return true
	}
	if inSyncPeers > 1 {
		return otherInSyncCovers
	}
	if committed == 0 || r.cfg.FlushPrimaryWAL == nil {
		return true
	}
	dur, err := r.cfg.FlushPrimaryWAL()
	if err != nil {
		return false
	}
	return dur >= committed
}

// Stop terminates all peer sender goroutines, wakes all waiting callers with
// ErrNotPrimary, and releases any pending deferred slab reclamation callbacks.
func (r *Replicator) Stop() {
	if !r.stopped.CompareAndSwap(false, true) {
		return
	}

	r.mu.Lock()
	peers := make([]*peerState, 0, len(r.peers))
	for _, p := range r.peers {
		peers = append(peers, p)
	}
	clear(r.peers)
	r.quorumPeers.Store(0)
	close(r.stopCh)
	flushCh := r.detachFlushWaitChLocked()
	pendingReclaims := r.reclaims
	r.reclaims = nil
	r.mu.Unlock()

	r.broadcastCommitWaiters()
	closeIfNonNil(flushCh)

	r.pacingMu.Lock()
	clear(r.pacingSessions)
	clear(r.pacingExpanding)
	clear(r.unpacedSnapshot)
	clear(r.needCatchupPaced)
	clear(r.needCatchupPaceInterval)
	r.recomputePacingLocked()
	r.pacingMu.Unlock()

	for _, p := range peers {
		r.stopPeer(p)
	}
	for _, item := range pendingReclaims {
		item.release()
	}
}

type commitNotify struct {
	advLSN          uint64
	advanced        bool
	broadcastCommit bool // true on lease error or RF=1 transition
	flushCh         chan struct{}
	ready           []func()
}

type commitWaiter struct {
	lsn uint64
	ch  chan struct{} // buffered size 1
	idx int           // index in Replicator.commitWaiters heap, or -1 when unlinked
}

func closeIfNonNil(ch chan struct{}) {
	if ch != nil {
		close(ch)
	}
}

func (r *Replicator) takeFlushWaitChLocked() chan struct{} {
	r.flushWaitTaken = true
	return r.flushWaitCh
}

func (r *Replicator) detachFlushWaitChLocked() chan struct{} {
	if !r.flushWaitTaken {
		return nil
	}
	ch := r.flushWaitCh
	r.flushWaitCh = make(chan struct{})
	r.flushWaitTaken = false
	return ch
}

func (r *Replicator) pushCommitWaiterLocked(w *commitWaiter) {
	i := len(r.commitWaiters)
	w.idx = i
	r.commitWaiters = append(r.commitWaiters, w)
	r.siftUpCommitWaiterLocked(i)
}

func (r *Replicator) popCommitWaiterLocked() *commitWaiter {
	n := len(r.commitWaiters) - 1
	w := r.commitWaiters[0]
	w.idx = -1
	if n > 0 {
		last := r.commitWaiters[n]
		r.commitWaiters[0] = last
		last.idx = 0
	}
	r.commitWaiters[n] = nil
	r.commitWaiters = r.commitWaiters[:n]
	if n > 0 {
		r.siftDownCommitWaiterLocked(0)
	}
	return w
}

func (r *Replicator) removeCommitWaiterLocked(i int) {
	n := len(r.commitWaiters) - 1
	r.commitWaiters[i].idx = -1
	if i == n {
		r.commitWaiters[n] = nil
		r.commitWaiters = r.commitWaiters[:n]
		return
	}
	last := r.commitWaiters[n]
	r.commitWaiters[i] = last
	last.idx = i
	r.commitWaiters[n] = nil
	r.commitWaiters = r.commitWaiters[:n]
	if !r.siftUpCommitWaiterLocked(i) {
		r.siftDownCommitWaiterLocked(i)
	}
}

func (r *Replicator) siftUpCommitWaiterLocked(i int) bool {
	moved := false
	for i > 0 {
		p := (i - 1) / 2
		if r.commitWaiters[p].lsn <= r.commitWaiters[i].lsn {
			break
		}
		r.commitWaiters[p], r.commitWaiters[i] = r.commitWaiters[i], r.commitWaiters[p]
		r.commitWaiters[p].idx = p
		r.commitWaiters[i].idx = i
		i = p
		moved = true
	}
	return moved
}

func (r *Replicator) siftDownCommitWaiterLocked(i int) {
	n := len(r.commitWaiters)
	for {
		l := 2*i + 1
		if l >= n {
			break
		}
		smallest := l
		if rIdx := l + 1; rIdx < n && r.commitWaiters[rIdx].lsn < r.commitWaiters[l].lsn {
			smallest = rIdx
		}
		if r.commitWaiters[i].lsn <= r.commitWaiters[smallest].lsn {
			break
		}
		r.commitWaiters[i], r.commitWaiters[smallest] = r.commitWaiters[smallest], r.commitWaiters[i]
		r.commitWaiters[i].idx = i
		r.commitWaiters[smallest].idx = smallest
		i = smallest
	}
}

func (r *Replicator) registerCommitWaiter(lsn uint64) *commitWaiter {
	w := r.commitWaiterPool.Get().(*commitWaiter)
	select {
	case <-w.ch:
	default:
	}
	w.lsn = lsn
	r.commitWaitMu.Lock()
	r.pushCommitWaiterLocked(w)
	r.commitWaiterCount.Add(1)
	r.commitWaitMu.Unlock()
	return w
}

func (r *Replicator) unregisterCommitWaiter(w *commitWaiter, received bool) {
	if received {
		r.commitWaiterPool.Put(w)
		return
	}
	r.commitWaitMu.Lock()
	removedByUs := w.idx >= 0
	if removedByUs {
		r.removeCommitWaiterLocked(w.idx)
		r.commitWaiterCount.Add(-1)
	}
	r.commitWaitMu.Unlock()
	if removedByUs {
		r.commitWaiterPool.Put(w)
	}
}

func (r *Replicator) notifyCommitWaiters(committedLSN uint64) {
	if r.commitWaiterCount.Load() == 0 {
		return
	}
	var stackBuf [64]*commitWaiter
	toWake := stackBuf[:0]
	r.commitWaitMu.Lock()
	for len(r.commitWaiters) > 0 && r.commitWaiters[0].lsn <= committedLSN {
		toWake = append(toWake, r.popCommitWaiterLocked())
	}
	if len(toWake) > 0 {
		r.commitWaiterCount.Add(-int32(len(toWake)))
	}
	r.commitWaitMu.Unlock()
	for _, w := range toWake {
		select {
		case w.ch <- struct{}{}:
		default:
		}
	}
}

func (r *Replicator) broadcastCommitWaiters() {
	if r.commitWaiterCount.Load() == 0 {
		return
	}
	var stackBuf [64]*commitWaiter
	toWake := stackBuf[:0]
	r.commitWaitMu.Lock()
	if len(r.commitWaiters) > 0 {
		toWake = append(toWake, r.commitWaiters...)
		for i, w := range r.commitWaiters {
			w.idx = -1
			r.commitWaiters[i] = nil
		}
		r.commitWaiters = r.commitWaiters[:0]
		r.commitWaiterCount.Add(-int32(len(toWake)))
	}
	r.commitWaitMu.Unlock()
	for _, w := range toWake {
		select {
		case w.ch <- struct{}{}:
		default:
		}
	}
}

// observeCommitWaitLocked keeps one target per required peer.  moving the
// target on each append would hide completed waits under continuous load.
// the caller holds r.mu and p.mu.
func (r *Replicator) observeCommitWaitLocked(p *peerState, now time.Duration, candidate, committed uint64) {
	if p.commitWaitLat == nil || r.cfg.Clock == nil {
		return
	}
	if p.commitWaitLSN > candidate || candidate < r.cfg.BarrierLSN {
		p.commitWaitLSN = 0
	}
	if p.commitWaitLSN != 0 && p.ackedLSN >= p.commitWaitLSN {
		us := max(now-p.commitWaitSince, 0).Microseconds()
		p.commitWaitLat.add(now, uint64(us))
		if m := r.cfg.metrics; m != nil {
			m.peerCommitWaitDur[shardKindIndex(r.cfg.shardKind)].Observe(metrics.StatestoreLatencyBoundaries, us)
		}
		p.commitWaitLSN = 0
	}
	if p.commitWaitLSN == 0 && candidate > committed && candidate >= r.cfg.BarrierLSN && candidate > p.ackedLSN {
		p.commitWaitLSN = candidate
		p.commitWaitSince = now
	}
}

// recomputeCommittedLocked updates committedLSN based on local primary
// durability and the lowest durable ack of the InSync ∪ Expanding peers,
// returning notifications and deferred slab reclamation callbacks to invoke
// after releasing r.mu.
func (r *Replicator) recomputeCommittedLocked() (commitNotify, error) {
	if r.stopped.Load() {
		return commitNotify{advLSN: r.committedLSN.Load()}, nil
	}
	var ackBuf [8]uint64
	quorumAcks := ackBuf[:0]
	candidate := min(r.headLSN, max(r.localDurableLSN, r.localStagedLSN))
	var now time.Duration
	if len(r.peers) > 0 && r.cfg.Clock != nil {
		now = r.cfg.Clock.MonoNow()
	}
	for _, p := range r.peers {
		p.mu.Lock()
		if p.inSync || p.tableExpanding {
			quorumAcks = append(quorumAcks, p.ackedLSN)
			r.observeCommitWaitLocked(p, now, candidate, r.committedLSN.Load())
		}
		p.mu.Unlock()
	}

	required := len(quorumAcks)
	r.quorumPeers.Store(int32(required))

	// Cap committedLSN at primary durability when RF=1 (required == 0). At
	// RF>=2 (required > 0), buffered primary WAL (WALDelay > 0) may commit once
	// all InSync ∪ Expanding peers have durably acked localStagedLSN.
	var target uint64
	if required > 0 {
		slices.SortFunc(quorumAcks, func(a, b uint64) int {
			if a > b {
				return -1
			}
			if a < b {
				return 1
			}
			return 0
		})
		quorumLSN := quorumAcks[required-1]
		localCap := max(r.localDurableLSN, r.localStagedLSN)
		target = min(r.headLSN, localCap, quorumLSN)
	} else {
		if r.cfg.WAL != nil {
			actualDurable := r.cfg.WAL.ShardDurableLSN(r.cfg.ShardID)
			if actualDurable > r.localDurableLSN {
				r.localDurableLSN = actualDurable
			}
			target = min(r.headLSN, r.localDurableLSN, actualDurable)
		} else {
			target = min(r.headLSN, r.localDurableLSN)
		}
	}

	cur := r.committedLSN.Load()
	if target <= cur || target < r.cfg.BarrierLSN {
		return commitNotify{advLSN: cur}, nil
	}
	// Verify primary lease/openness before advancing committedLSN or firing
	// OnCommitted so an expired or fenced primary never commits mutations
	// (including at RF=1).
	if r.cfg.VerifyPrimaryLease != nil {
		if err := r.cfg.VerifyPrimaryLease(); err != nil {
			return commitNotify{
				advLSN:          cur,
				broadcastCommit: true,
				flushCh:         r.detachFlushWaitChLocked(),
			}, err
		}
	}
	// OnCommitted raises the store's committed LSN before WaitCommitted
	// callers can see target.  a caller that returns first reads the old
	// engine commit point, and a spilled claim renew or release then skips
	// its aux write.
	if r.cfg.OnCommitted != nil {
		r.cfg.OnCommitted(target)
	}
	r.committedLSN.Store(target)

	// Wake any peer whose applied watermark lags the new committedLSN so idle
	// followers receive a lightweight commit-advance heartbeat promptly.
	for _, p := range r.peers {
		p.mu.Lock()
		needWake := target > p.lastSentCommittedLSN && p.appliedLSN < min(target, p.ackedLSN)
		p.mu.Unlock()
		if needWake {
			signalWake(p.wakeCh)
		}
	}

	// Drain eligible deferred slab reclamations.
	var ready []func()
	if len(r.reclaims) > 0 {
		kept := r.reclaims[:0]
		for _, item := range r.reclaims {
			if item.walLSN <= target {
				ready = append(ready, item.release)
			} else {
				kept = append(kept, item)
			}
		}
		r.reclaims = kept
	}

	return commitNotify{
		advLSN:   target,
		advanced: true,
		flushCh:  r.detachFlushWaitChLocked(),
		ready:    ready,
	}, nil
}

func (r *Replicator) fireCommitCallbacks(n commitNotify) {
	if n.broadcastCommit {
		r.broadcastCommitWaiters()
	} else if n.advanced {
		r.notifyCommitWaiters(n.advLSN)
	}
	closeIfNonNil(n.flushCh)
	for _, fn := range n.ready {
		fn()
	}
}

func (r *Replicator) quorumPeerCountLocked() int {
	count := 0
	for _, p := range r.peers {
		p.mu.Lock()
		if p.inSync || p.tableExpanding {
			count++
		}
		p.mu.Unlock()
	}
	return count
}

func (r *Replicator) inSyncPeerCountLocked() int {
	count := 0
	for _, p := range r.peers {
		p.mu.Lock()
		if p.inSync {
			count++
		}
		p.mu.Unlock()
	}
	return count
}

func (r *Replicator) flushPrimaryWAL() (uint64, error) {
	if r.cfg.FlushPrimaryWAL != nil {
		return r.cfg.FlushPrimaryWAL()
	}
	if r.cfg.WAL != nil {
		if err := r.cfg.WAL.Flush(); err != nil {
			return 0, err
		}
		return r.cfg.WAL.ShardDurableLSN(r.cfg.ShardID), nil
	}
	return 0, nil
}

func clearInFlightLocked(p *peerState) {
	for i := range p.inFlightQueue {
		p.inFlightQueue[i] = nil
	}
	p.inFlightQueue = p.inFlightQueue[:0]
	p.inFlight = false
	// Reset the send-gate chain while preserving p.physicalInFlightBytes until
	// canceled RPC goroutines finish and release their encoded buffers.
	p.lastSendGate = nil
}

func (r *Replicator) waitPeerBackoff(p *peerState, backoff *time.Duration, heartbeatOnly bool) bool {
	timerCh := make(chan struct{})
	timer := r.cfg.Clock.AfterFunc(*backoff, func() {
		close(timerCh)
	})
	if heartbeatOnly {
		select {
		case <-p.stopCh:
			timer.Stop()
			return false
		case <-p.backoffWakeCh:
			timer.Stop()
			*backoff = r.cfg.RetryBackoff
		case <-p.wakeCh:
			timer.Stop()
			*backoff = r.cfg.RetryBackoff
		case <-timerCh:
			*backoff = min(*backoff*2, defaultPeerMaxRetryBackoff)
		}
		return true
	}
	select {
	case <-p.stopCh:
		timer.Stop()
		return false
	case <-p.backoffWakeCh:
		timer.Stop()
		*backoff = r.cfg.RetryBackoff
	case <-timerCh:
		*backoff = min(*backoff*2, defaultPeerMaxRetryBackoff)
	}
	return true
}

func (r *Replicator) peerLoop(p *peerState) {
	var genCancel context.CancelFunc
	defer func() {
		if genCancel != nil {
			genCancel()
		}
		p.cancel()
		p.inFlightWG.Wait()
		close(p.doneCh)
	}()

	backoff := r.cfg.RetryBackoff
	var genCtx context.Context
	var activeGen uint64
	resetGenCtx := func(gen uint64) {
		if genCancel != nil {
			genCancel()
		}
		genCtx, genCancel = context.WithCancel(p.ctx)
		activeGen = gen
	}

	p.mu.Lock()
	resetGenCtx(p.resetGen)
	p.mu.Unlock()

	for {
		select {
		case <-p.stopCh:
			return
		default:
		}

		// Drain completion signal before inspecting head.done so any concurrent
		// completion that marks done=true after our check re-arms inFlightCh.
		select {
		case <-p.inFlightCh:
		default:
		}

		// 1. Drain completed batches from the head of inFlightQueue in strict FIFO order.
		needBackoff := false
		abortedPipeline := false
		for {
			p.mu.Lock()
			if p.resetGen != activeGen {
				clearInFlightLocked(p)
				newGen := p.resetGen
				p.mu.Unlock()
				resetGenCtx(newGen)
				backoff = r.cfg.RetryBackoff
				abortedPipeline = true
				break
			}
			if len(p.inFlightQueue) == 0 || !p.inFlightQueue[0].done {
				p.mu.Unlock()
				break
			}
			head := p.inFlightQueue[0]
			copy(p.inFlightQueue, p.inFlightQueue[1:])
			p.inFlightQueue[len(p.inFlightQueue)-1] = nil
			p.inFlightQueue = p.inFlightQueue[:len(p.inFlightQueue)-1]
			p.inFlight = len(p.inFlightQueue) > 0
			p.mu.Unlock()

			okContinue, nb := r.handleDataBatchResult(p, head)
			if !okContinue {
				p.mu.Lock()
				if p.resetGen == activeGen {
					p.resetGen++
				}
				newGen := p.resetGen
				clearInFlightLocked(p)
				p.mu.Unlock()
				resetGenCtx(newGen)
				needBackoff = nb
				abortedPipeline = true
				break
			}
			backoff = r.cfg.RetryBackoff
		}
		if needBackoff {
			if !r.waitPeerBackoff(p, &backoff, false) {
				return
			}
			continue
		}
		if abortedPipeline {
			continue
		}

		// 2. Dispatch new work when idle or fill remaining pipeline slots.
		p.mu.Lock()
		if p.resetGen != activeGen {
			clearInFlightLocked(p)
			newGen := p.resetGen
			p.mu.Unlock()
			resetGenCtx(newGen)
			backoff = r.cfg.RetryBackoff
			continue
		}
		inFlightCount := len(p.inFlightQueue)
		p.mu.Unlock()

		if inFlightCount == 0 {
			// Drain stale wake signals before reading replication state so prior
			// writes or member updates cannot bypass backoff after a later failure.
			select {
			case <-p.backoffWakeCh:
			default:
			}
			select {
			case <-p.wakeCh:
			default:
			}

			// Capture the node byte budget release generation lock-free BEFORE
			// attempting dispatch so a concurrent release on another shard cannot
			// be missed between TryAcquireNormal/TryAcquireOversized failing and
			// select, while avoiding mutex/channel churn when uncontended.
			var budgetGen uint64
			if r.cfg.NodeByteBudget != nil {
				budgetGen = r.cfg.NodeByteBudget.ReleaseGen()
			}

			dispatched, sent, nb, heartbeatOnly, budgetBlocked := r.dispatchOrHeartbeatWhenIdle(p, genCtx, activeGen)
			if dispatched {
				continue
			}
			if sent {
				backoff = r.cfg.RetryBackoff
				continue
			}
			if budgetBlocked {
				var budgetWaitCh <-chan struct{}
				if r.cfg.NodeByteBudget != nil {
					budgetWaitCh = r.cfg.NodeByteBudget.WaitChAfter(budgetGen)
				}
				metrics.IncrStatestoreReplBudgetBlocksCounter(context.Background(), 1, metrics.CounterOpt{
					PkgName: storemetrics.PkgName,
					Tags:    map[string]any{"shard_kind": r.shardKindLabel()},
				})
				shortCh := make(chan struct{})
				shortTimer := r.cfg.Clock.AfterFunc(r.cfg.RetryBackoff, func() {
					close(shortCh)
				})
				select {
				case <-p.stopCh:
					shortTimer.Stop()
					return
				case <-p.inFlightCh:
					shortTimer.Stop()
				case <-budgetWaitCh:
					shortTimer.Stop()
				case <-p.backoffWakeCh:
					shortTimer.Stop()
					backoff = r.cfg.RetryBackoff
				case <-shortCh:
				}
				continue
			}
			if nb {
				if !r.waitPeerBackoff(p, &backoff, heartbeatOnly) {
					return
				}
				continue
			}

			// An idle peer wakes at the idle heartbeat interval even without a
			// write, so it can repeat the commit point.
			idleCh := make(chan struct{})
			idleTimer := r.cfg.Clock.AfterFunc(defaultIdleHeartbeatInterval, func() {
				close(idleCh)
			})
			select {
			case <-p.stopCh:
				idleTimer.Stop()
				return
			case <-p.backoffWakeCh:
				idleTimer.Stop()
				backoff = r.cfg.RetryBackoff
			case <-p.wakeCh:
				idleTimer.Stop()
			case <-idleCh:
			}
			continue
		}

		// 3. One or more batches are already in flight: pipeline additional
		// same-lane data batches (Control behind Control, Bulk behind Bulk) up
		// to the configured lane concurrency and byte limits.
		canAcceptMore := false
		for {
			eligible, nextLSN, firstInFlightLSN, wantBulk, remainingBytes := r.checkPipelineSlot(p, activeGen)
			if !eligible {
				break
			}
			select {
			case <-p.wakeCh:
			default:
			}
			dispatched, blockedByBatch := r.tryDispatchPipelinedData(p, genCtx, activeGen, nextLSN, firstInFlightLSN, wantBulk, remainingBytes)
			if dispatched {
				continue
			}
			if !blockedByBatch {
				canAcceptMore = true
			}
			break
		}

		p.mu.Lock()
		readyNow := p.resetGen != activeGen || len(p.inFlightQueue) == 0 || p.inFlightQueue[0].done
		p.mu.Unlock()
		if readyNow {
			continue
		}

		if canAcceptMore {
			select {
			case <-p.stopCh:
				return
			case <-p.inFlightCh:
			case <-p.backoffWakeCh:
			case <-p.wakeCh:
			}
		} else {
			select {
			case <-p.stopCh:
				return
			case <-p.inFlightCh:
			case <-p.backoffWakeCh:
			}
		}
	}
}

func (r *Replicator) matchesWALAnchor(a LogAnchor) bool {
	if r.cfg.WAL == nil {
		return false
	}
	if a.LSN == 0 {
		return a.Term == 0 && a.PrefixHash == 0 && r.cfg.WAL.Checkpoint(r.cfg.ShardID) <= 1
	}
	if st, ok := r.cfg.WAL.ShardState(r.cfg.ShardID); ok &&
		st.DurableLSN == a.LSN &&
		st.LastTerm == a.Term &&
		st.PrefixHash != 0 &&
		st.PrefixHash == a.PrefixHash {
		return true
	}
	found := false
	err := r.cfg.WAL.ReplayShardRange(r.cfg.ShardID, a.LSN, a.LSN, func(rec wal.Record) error {
		if rec.LSN == a.LSN && rec.Term == a.Term && rec.PrefixHash != 0 && rec.PrefixHash == a.PrefixHash {
			found = true
		}
		return nil
	})
	if err == nil && found {
		return true
	}
	if anchor, ok := walShardResetAnchor(r.cfg.WAL, r.cfg.ShardID); ok &&
		anchor.LSN == a.LSN &&
		anchor.Term == a.Term &&
		anchor.PrefixHash != 0 &&
		anchor.PrefixHash == a.PrefixHash {
		return true
	}
	return false
}

// findCommonAncestor scans anchors (ordered highest-LSN first) and returns the
// highest anchor matching primary's Tail or local WAL whose successor
// (anchor.LSN + 1) can be streamed directly from Tail.
func (r *Replicator) findCommonAncestor(anchors []LogAnchor) (LogAnchor, bool) {
	for _, a := range anchors {
		matched := r.cfg.Tail.MatchesAnchor(a.LSN, a.Term, a.PrefixHash) || r.matchesWALAnchor(a)
		if !matched {
			continue
		}
		if _, inTail := r.cfg.Tail.Range(a.LSN+1, 1); inTail {
			return a, true
		}
	}
	return LogAnchor{}, false
}

func (r *Replicator) tryScheduleTruncate(p *peerState, sentGen uint64, ack ReplAckMsg) bool {
	if !ack.NeedTruncate || len(ack.Anchors) == 0 {
		return false
	}
	p.mu.Lock()
	if p.resetGen != sentGen {
		p.mu.Unlock()
		return false
	}
	attempts := p.truncateAttempts
	p.mu.Unlock()
	if attempts >= maxTruncateAttempts {
		return false
	}
	anchor, found := r.findCommonAncestor(ack.Anchors)
	if !found || anchor.LSN < r.CommittedLSN() {
		return false
	}
	p.mu.Lock()
	if p.resetGen != sentGen {
		p.mu.Unlock()
		return false
	}
	p.truncateAttempts++
	p.hasPendingTruncate = true
	p.pendingTruncateLSN = anchor.LSN
	p.pendingTruncateTerm = anchor.Term
	p.pendingTruncateHash = anchor.PrefixHash
	p.nextLSN = anchor.LSN + 1
	if p.ackedLSN > anchor.LSN {
		p.ackedLSN = anchor.LSN
	}
	if p.appliedLSN > anchor.LSN {
		p.appliedLSN = anchor.LSN
	}
	if p.lastSentCommittedLSN > anchor.LSN {
		p.lastSentCommittedLSN = anchor.LSN
	}
	p.mu.Unlock()
	return true
}

func (r *Replicator) sendCommitHeartbeat(
	p *peerState,
	sentGen uint64,
	leaderCommitted uint64,
	hasPendingTrunc bool,
	truncLSN, truncTerm, truncHash uint64,
	idleOnly bool,
) (sent bool, needBackoff bool) {
	r.mu.Lock()
	epoch := r.epoch
	term := r.term
	r.mu.Unlock()

	batch := ReplBatchMsg{
		ShardID:            r.cfg.ShardID,
		Epoch:              epoch,
		Term:               term,
		LeaderCommittedLSN: leaderCommitted,
	}
	if hasPendingTrunc {
		batch.TruncateToLSN = truncLSN
		batch.TruncateToTerm = truncTerm
		batch.TruncateToHash = truncHash
	}
	// PrevLSN and PrevPrefixHash name the primary's record at the LSN that
	// the follower can mark committed.  the follower commits only records it
	// verified against this term, so without them a record that came from a
	// catchup stays uncommitted until the next record arrives.
	p.mu.Lock()
	anchorLSN := min(leaderCommitted, p.ackedLSN)
	p.mu.Unlock()
	if anchorLSN > 0 {
		if lsn, hash, ok := r.cfg.Tail.PrevStateFor(anchorLSN + 1); ok && lsn == anchorLSN && hash != 0 {
			batch.PrevLSN = lsn
			batch.PrevPrefixHash = hash
		}
	}

	bp := acquireBinBuf(replBatchHeaderBytes)
	payload := encodeReplBatchInto((*bp)[:0], batch)

	addr := r.cfg.ResolveAddr(p.peerID)
	callCtx, cancel := withClockTimeout(p.ctx, r.cfg.Clock, r.cfg.AckTimeout)
	startMono := r.cfg.Clock.MonoNow()

	p.mu.Lock()
	if p.resetGen != sentGen {
		p.mu.Unlock()
		*bp = payload[:0]
		releaseBinBuf(bp)
		cancel()
		return true, false
	}
	p.inFlight = true
	p.mu.Unlock()

	var (
		respID      uint8
		respPayload []byte
		err         error
	)
	if kt, ok := r.cfg.Transport.(KeyedTransport); ok {
		respID, respPayload, err = kt.CallKeyed(callCtx, addr, uint64(r.cfg.ShardID), MsgReplBatch, payload)
	} else {
		respID, respPayload, err = r.cfg.Transport.Call(callCtx, addr, MsgReplBatch, payload)
	}
	*bp = payload[:0]
	releaseBinBuf(bp)
	cancel()
	endMono := r.cfg.Clock.MonoNow()
	rttUS := uint64(max(endMono-startMono, 0) / time.Microsecond)

	p.mu.Lock()
	p.inFlight = false
	staleGen := p.resetGen != sentGen
	p.mu.Unlock()
	if staleGen {
		return true, false
	}

	if err != nil {
		if p.ctx.Err() != nil {
			return false, false
		}
		isTimeout := errors.Is(context.Cause(callCtx), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded)
		reason := "rpc_err"
		if isTimeout {
			reason = "timeout"
		}
		r.recordReplBatchError(p, reason, err, true, "heartbeat", true, "idle_only", idleOnly)
		p.mu.Lock()
		if p.resetGen != sentGen {
			p.mu.Unlock()
			return true, false
		}
		inSync := p.inSync
		tableExpanding := p.tableExpanding
		// a failed idle heartbeat does not count toward a shrink.  a follower
		// that is busy, for example with a WAL rebuild, answers it late, and a
		// shrink then forces a full catchup on a shard that has no writes.
		inQuorum := (inSync || tableExpanding) && !idleOnly
		stalled := p.ackStalledLocked(endMono, r.cfg.TimeoutEvictAfter)
		if inQuorum {
			p.consecutiveErrs++
		}
		errs := p.consecutiveErrs
		p.mu.Unlock()

		if inSync {
			r.signalPeerFailure()
		}
		if (tableExpanding && isTimeout && !idleOnly && stalled) || (inQuorum && errs >= 3) {
			r.notifySlowFollower(p, true, rttUS)
		}
		return false, true
	}
	if respID != MsgReplAck {
		r.recordReplBatchError(p, "decode_err", fmt.Errorf("unexpected repl resp id %d", respID), true, "heartbeat", true)
		return false, true
	}
	ack, err := DecodeReplAck(respPayload)
	if err != nil {
		r.recordReplBatchError(p, "decode_err", err, true, "heartbeat", true)
		return false, true
	}
	if !ack.OK {
		truncFailed := false
		if ack.NeedTruncate {
			if r.tryScheduleTruncate(p, sentGen, ack) {
				r.recordReplBatchError(p, "need_truncate", errors.New(ack.ErrMsg), false)
				return true, false
			}
			r.recordReplBatchError(p, "need_truncate", fmt.Errorf("truncate schedule failed (%s); falling back to catchup", ack.ErrMsg), true, "heartbeat", true)
			truncFailed = true
			ack.NeedCatchup = true
		}
		termStale := ack.ErrMsg == ErrTermStale.Error() || ack.LastTerm > term || ack.Term > term
		if !truncFailed {
			reason := "other"
			if termStale {
				reason = "term_stale"
			} else if ack.NeedCatchup {
				reason = "need_catchup"
			}
			r.recordReplBatchError(p, reason, errors.New(ack.ErrMsg), true, "heartbeat", true, "durable_lsn", ack.DurableLSN)
		}
		p.mu.Lock()
		if p.resetGen != sentGen {
			p.mu.Unlock()
			return true, false
		}
		inSync := p.inSync
		inQuorum := (p.inSync || p.tableExpanding) && !idleOnly
		if !ack.NeedCatchup && inQuorum {
			p.consecutiveErrs++
		}
		nonCatchupErrs := p.consecutiveErrs
		p.mu.Unlock()
		if inSync {
			r.signalPeerFailure()
		}
		if termStale && r.cfg.OnPeerNeedCatchup != nil {
			nowMono := r.cfg.Clock.MonoNow()
			p.mu.Lock()
			if p.resetGen != sentGen {
				p.mu.Unlock()
				return true, false
			}
			shouldNotify := nowMono-p.lastNeedCatchupAt >= 100*time.Millisecond
			if shouldNotify {
				p.lastNeedCatchupAt = nowMono
			}
			p.mu.Unlock()
			if shouldNotify {
				r.cfg.OnPeerNeedCatchup(p.peerID, ack)
			}
		}
		if !ack.NeedCatchup && inQuorum && nonCatchupErrs >= 3 {
			r.notifySlowFollower(p, true, rttUS)
		}
		if ack.NeedCatchup {
			nowMono := r.cfg.Clock.MonoNow()
			p.mu.Lock()
			if p.resetGen != sentGen {
				p.mu.Unlock()
				return true, false
			}
			inQuorum := (p.inSync || p.tableExpanding) && !idleOnly
			wasExpanding := p.expanding || p.tableExpanding
			if ack.DurableLSN < p.ackedLSN {
				p.ackedLSN = ack.DurableLSN
				p.nextLSN = ack.DurableLSN + 1
			}
			if ack.AppliedLSN < p.appliedLSN {
				p.appliedLSN = ack.AppliedLSN
			}
			if inQuorum {
				p.consecutiveErrs++
			}
			errs := p.consecutiveErrs
			shouldNotify := nowMono-p.lastNeedCatchupAt >= 100*time.Millisecond
			if shouldNotify {
				p.lastNeedCatchupAt = nowMono
			}
			p.mu.Unlock()
			if wasExpanding {
				r.recordExpandingNeedCatchup(p.peerID)
			}
			if shouldNotify && r.cfg.OnPeerNeedCatchup != nil {
				r.cfg.OnPeerNeedCatchup(p.peerID, ack)
			}
			if inQuorum && errs >= 3 {
				r.notifySlowFollower(p, true, rttUS)
			}
		}
		return false, true
	}
	if ack.Term != 0 && ack.Term != term {
		r.recordReplBatchError(p, "term_stale", fmt.Errorf("ack term %d != expected %d", ack.Term, term), true, "heartbeat", true)
		p.mu.Lock()
		if p.resetGen != sentGen {
			p.mu.Unlock()
			return true, false
		}
		inSync := p.inSync
		inQuorum := (p.inSync || p.tableExpanding) && !idleOnly
		if inQuorum {
			p.consecutiveErrs++
		}
		errs := p.consecutiveErrs
		p.mu.Unlock()
		if inSync {
			r.signalPeerFailure()
		}
		if inQuorum && errs >= 3 {
			r.notifySlowFollower(p, true, rttUS)
		}
		return false, true
	}

	var abortTableExpand bool
	var bootIDChangedFrom string
	p.mu.Lock()
	if p.resetGen != sentGen {
		p.mu.Unlock()
		return true, false
	}
	p.consecutiveErrs = 0
	var truncCredited bool
	if hasPendingTrunc {
		p.hasPendingTruncate = false
		p.pendingTruncateLSN = 0
		p.pendingTruncateTerm = 0
		p.pendingTruncateHash = 0
		p.truncateAttempts = 0
		// When a follower verifies our common-ancestor truncation anchor at the
		// tip of Tail (for example after an out-of-order pipelined tail batch
		// already persisted ahead of an overlapping prefix batch), credit the
		// verified durable prefix so committedLSN does not stall at the old tip.
		if credited := min(truncLSN, ack.DurableLSN); credited > p.ackedLSN {
			p.ackedLSN = credited
			p.closeAckWaitLocked(endMono)
			truncCredited = true
		}
	}
	if ack.BootID != "" {
		if (p.expanding || p.tableExpanding) && p.bootID != "" && p.bootID != ack.BootID {
			bootIDChangedFrom = p.bootID
			p.commitWaitLSN = 0
			p.expanding = false
			p.seenPostCatchupAck = false
			if p.tableExpanding {
				abortTableExpand = true
			}
		} else if p.bootID == "" {
			p.bootID = ack.BootID
		} else if p.bootID != ack.BootID {
			p.resetForNewBootLocked(ack.BootID, ack.DurableLSN, ack.AppliedLSN)
		}
	}
	// an InSync peer that acks below its earlier durable ack lost records.
	// its old ack must not count toward commit.  the next batch resends from
	// its tip, and a gap there goes to a truncate or a catchup.
	if p.inSync && ack.DurableLSN < p.ackedLSN {
		p.ackedLSN = ack.DurableLSN
		p.nextLSN = ack.DurableLSN + 1
	}
	if (p.expanding || p.tableExpanding) && bootIDChangedFrom == "" {
		if ack.DurableLSN < p.ackedLSN {
			p.ackedLSN = ack.DurableLSN
			p.nextLSN = ack.DurableLSN + 1
		}
		p.seenPostCatchupAck = true
	}
	if leaderCommitted > p.lastSentCommittedLSN {
		p.lastSentCommittedLSN = leaderCommitted
	}
	applied := min(ack.AppliedLSN, p.ackedLSN)
	if applied > p.appliedLSN {
		p.appliedLSN = applied
		if p.hasOverlayBackpressure && applied > p.overlayLastAppliedLSN {
			p.overlayBackpressureAt = endMono
			p.overlayLastAppliedLSN = applied
		}
	}
	ackedSnapshot := p.ackedLSN
	p.mu.Unlock()

	if bootIDChangedFrom != "" {
		r.recordPeerWarnOnly(p, "boot_id_changed", fmt.Errorf("expanding peer restarted: boot_id %q -> %q", bootIDChangedFrom, ack.BootID), "heartbeat", true, "abort_table_expand", abortTableExpand)
	} else if minTail := r.cfg.Tail.MinLSN(); minTail == 0 || ackedSnapshot+1 >= minTail {
		// a heartbeat to a peer whose next record left the Tail does not feed
		// the peer.  its ack is not a recovery.
		r.recordPeerRecovered(p, ackedSnapshot)
	}

	if abortTableExpand {
		r.notifySlowFollower(p, true, rttUS)
	}

	r.mu.Lock()
	if r.stopped.Load() {
		r.mu.Unlock()
		return false, false
	}
	var notify commitNotify
	if truncCredited {
		notify, _ = r.recomputeCommittedLocked()
	}
	var (
		action       expandAction
		expandBootID string
	)
	if bootIDChangedFrom == "" {
		action, expandBootID = r.checkExpandLocked(p, endMono)
	}
	if notify.flushCh == nil {
		notify.flushCh = r.detachFlushWaitChLocked()
	}
	r.mu.Unlock()

	r.fireCommitCallbacks(notify)
	r.fireExpandCallback(action, p.peerID, expandBootID)
	return true, false
}

func (r *Replicator) leaderCommittedForPeer() uint64 {
	leaderCommitted := r.committedLSN.Load()
	if r.cfg.TermConfirmed != nil && !r.cfg.TermConfirmed() {
		leaderCommitted = min(leaderCommitted, r.cfg.BaseLSN)
	}
	return leaderCommitted
}

func (r *Replicator) fetchRecordsForDispatch(nextLSN uint64, effectiveBulkCap int, singleRecordOnly bool, disallowBulk bool) ([]wal.Record, bool) {
	recs, ok := r.cfg.Tail.Range(nextLSN, r.cfg.MaxBatchBytes)
	if !ok || len(recs) == 0 {
		return recs, ok
	}
	// Fast path: small records never trigger a second Tail.Range lookup.
	// Re-fetch up to effectiveBulkCap only when the head record is eligible for
	// bulk coalescing (> BulkCoalesceRecordBytes) and bulk coalescing is permitted.
	bulkThresh := r.cfg.BulkCoalesceRecordBytes
	if !singleRecordOnly && !disallowBulk && effectiveBulkCap > r.cfg.MaxBatchBytes &&
		(len(recs[0].Payload) > bulkThresh || replBatchHeaderBytes+1+replRecordHeaderBytes+len(recs[0].Payload) > bulkThresh) {
		recs, ok = r.cfg.Tail.Range(nextLSN, effectiveBulkCap)
	}
	return recs, ok
}

func (r *Replicator) sliceDataBatch(
	recs []wal.Record,
	maxBulkBytes int,
	maxInFlightBytes int,
	remainingBytes int,
	hasInFlight bool,
	singleRecordOnly bool,
	disallowBulk bool,
) ([]wal.Record, int, bool) {
	if len(recs) > r.cfg.MaxBatchRecords {
		recs = recs[:r.cfg.MaxBatchRecords]
	}

	// Account for optional 1-byte Pipelined wire flag in exact size accounting.
	firstSingleEncoded := replBatchHeaderBytes + 1 + replRecordHeaderBytes + len(recs[0].Payload)
	encodedBytes := firstSingleEncoded
	singleRecordIsBulk := len(recs[0].Payload) > MaxSmallFrameBytes || firstSingleEncoded > MaxSmallFrameBytes
	if singleRecordOnly {
		return recs[:1], encodedBytes, singleRecordIsBulk
	}

	bulkThresh := r.cfg.BulkCoalesceRecordBytes
	eligibleBulkCoalesce := singleRecordIsBulk || (!disallowBulk && (len(recs[0].Payload) > bulkThresh || firstSingleEncoded > bulkThresh))
	if eligibleBulkCoalesce {
		// Cap bulk coalescing at min(MaxBulkBatchBytes, MaxInFlightBytes, NodeByteBudget.Limit)
		// so a peer configured for a smaller in-flight or node cap never coalesces past it.
		coalesceCap := min(maxBulkBytes, maxInFlightBytes)
		if r.cfg.NodeByteBudget != nil {
			if nodeLim := r.cfg.NodeByteBudget.Limit(); nodeLim > 0 && int64(coalesceCap) > nodeLim {
				coalesceCap = int(nodeLim)
			}
		}
		if hasInFlight {
			coalesceCap = min(coalesceCap, remainingBytes)
		}
		if encodedBytes > coalesceCap {
			return recs[:1], encodedBytes, singleRecordIsBulk
		}
		keep := 1
		for keep < len(recs) {
			recSize := replRecordHeaderBytes + len(recs[keep].Payload)
			if encodedBytes+recSize > coalesceCap {
				break
			}
			encodedBytes += recSize
			keep++
		}
		// Classify the final batch strictly by wire frame size (> MaxSmallFrameBytes)
		// so single 64-128 KiB records under low load stay on Control & SLA while
		// coalesced multi-record bursts (> 256 KiB) route over the Bulk TCP lane.
		return recs[:keep], encodedBytes, singleRecordIsBulk || encodedBytes > MaxSmallFrameBytes
	}

	maxSmall := min(r.cfg.MaxBatchBytes, MaxSmallFrameBytes, maxInFlightBytes)
	if r.cfg.NodeByteBudget != nil {
		if nodeLim := r.cfg.NodeByteBudget.Limit(); nodeLim > 0 && int64(maxSmall) > nodeLim {
			maxSmall = int(nodeLim)
		}
	}
	if hasInFlight && remainingBytes < maxSmall {
		maxSmall = remainingBytes
	}
	if encodedBytes > maxSmall {
		return recs[:1], encodedBytes, false
	}
	keep := 1
	for keep < len(recs) {
		recSize := replRecordHeaderBytes + len(recs[keep].Payload)
		if len(recs[keep].Payload) > MaxSmallFrameBytes || encodedBytes+recSize > maxSmall {
			break
		}
		encodedBytes += recSize
		keep++
	}
	return recs[:keep], encodedBytes, false
}

func (r *Replicator) checkPipelineSlot(p *peerState, activeGen uint64) (
	eligible bool,
	nextLSN uint64,
	firstInFlightLSN uint64,
	wantBulk bool,
	remainingBytes int,
) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.resetGen != activeGen {
		return false, 0, 0, false, 0
	}
	if len(p.inFlightQueue) == 0 {
		return false, 0, 0, false, 0
	}
	if p.consecutiveErrs > 0 || p.hasOverlayBackpressure || p.hasPendingTruncate {
		return false, 0, 0, false, 0
	}
	if !p.inSync && !p.tableExpanding {
		if !p.seenPostCatchupAck {
			return false, 0, 0, false, 0
		}
		// While a newly caught-up expanding peer still needs to reach committedLSN
		// to trigger CmdBeginExpand (or retry after a failed attempt), keep
		// stop-and-wait coalescing so writes arriving during a follower fsync
		// coalesce into one batch instead of splitting into serial fsyncs behind
		// an RF=1 primary.
		if r.cfg.OnBeginExpand != nil && p.expanding && (!p.hasBeginExpandAttempt || r.cfg.Clock.MonoNow()-p.lastBeginExpandAttempt >= defaultExpandRetryInterval) {
			return false, 0, 0, false, 0
		}
	}
	for _, b := range p.inFlightQueue {
		if b.hasPendingTrunc || b.isOversized {
			return false, 0, 0, false, 0
		}
	}
	wantBulk = p.inFlightQueue[0].isBulk
	maxSlots := r.cfg.MaxInFlightBatches
	if wantBulk {
		maxSlots = r.cfg.MaxInFlightBulkBatches
	}
	if len(p.inFlightQueue) >= maxSlots {
		return false, 0, 0, false, 0
	}
	remainingBytes = r.cfg.MaxInFlightBytes - p.physicalInFlightBytes
	if remainingBytes <= 0 {
		return false, 0, 0, false, 0
	}
	nextLSN = p.nextLSN
	if nextLSN == 0 {
		nextLSN = 1
		p.nextLSN = 1
	}
	return true, nextLSN, p.inFlightQueue[0].firstLSN, wantBulk, remainingBytes
}

func (r *Replicator) acquireBatchReservation(
	p *peerState,
	sentGen uint64,
	encodedBytes int,
	isIdle bool,
	isSingleRecord bool,
) (res *batchReservation, ok bool, staleGen bool) {
	p.mu.Lock()
	if p.resetGen != sentGen {
		p.mu.Unlock()
		return nil, false, true
	}
	phys := p.physicalInFlightBytes
	if phys+encodedBytes <= r.cfg.MaxInFlightBytes {
		if r.cfg.NodeByteBudget == nil || r.cfg.NodeByteBudget.TryAcquireNormal(int64(encodedBytes)) {
			p.physicalInFlightBytes += encodedBytes
			p.mu.Unlock()
			return &batchReservation{
				peer:       p,
				nodeBudget: r.cfg.NodeByteBudget,
				bytes:      encodedBytes,
			}, true, false
		}
	}
	// Oversized single-record path: allow a single record that exceeds
	// MaxInFlightBytes (once prior physical bytes drain) or exceeds remaining
	// NodeByteBudget while idle to proceed via the separately bounded
	// oversizedSem without deadlocking or bypassing memory caps.
	if isIdle && isSingleRecord && ((encodedBytes > r.cfg.MaxInFlightBytes && phys == 0) ||
		(phys+encodedBytes <= r.cfg.MaxInFlightBytes && r.cfg.NodeByteBudget != nil)) {
		if r.cfg.NodeByteBudget == nil || r.cfg.NodeByteBudget.TryAcquireOversized() {
			p.physicalInFlightBytes += encodedBytes
			p.mu.Unlock()
			return &batchReservation{
				peer:       p,
				nodeBudget: r.cfg.NodeByteBudget,
				bytes:      encodedBytes,
				oversized:  true,
			}, true, false
		}
	}
	p.mu.Unlock()
	return nil, false, false
}

func (r *Replicator) enqueueAndSpawnDataBatch(
	p *peerState,
	genCtx context.Context,
	sentGen uint64,
	recs []wal.Record,
	encodedBytes int,
	isBulk bool,
	isPipelined bool,
	disallowBulk bool,
	requireBulk bool,
	leaderCommitted uint64,
	hasPendingTrunc bool,
	truncLSN, truncTerm, truncHash uint64,
) (dispatched bool, blocked bool) {
	if disallowBulk && isBulk {
		return false, true
	}
	if requireBulk && !isBulk {
		return false, true
	}

	// Acquire physical per-peer and node-wide byte reservations BEFORE
	// allocating/acquiring the encoding buffer so memory stays strictly bounded.
	res, reserved, staleGen := r.acquireBatchReservation(p, sentGen, encodedBytes, !isPipelined, len(recs) == 1)
	if staleGen {
		return false, false
	}
	if !reserved {
		return false, true
	}

	prevLSN, prevHash, _ := r.cfg.Tail.PrevStateFor(recs[0].LSN)

	r.mu.Lock()
	epoch := r.epoch
	term := r.term
	r.mu.Unlock()

	batch := ReplBatchMsg{
		ShardID:            r.cfg.ShardID,
		Epoch:              epoch,
		Term:               term,
		PrevLSN:            prevLSN,
		PrevPrefixHash:     prevHash,
		LeaderCommittedLSN: leaderCommitted,
		Records:            recs,
		Pipelined:          isPipelined,
	}
	if hasPendingTrunc {
		batch.TruncateToLSN = truncLSN
		batch.TruncateToTerm = truncTerm
		batch.TruncateToHash = truncHash
	}
	bp := acquireBinBuf(encodedBytes)
	payload := encodeReplBatchInto((*bp)[:0], batch)
	if !isBulk && len(payload) > MaxSmallFrameBytes {
		isBulk = true
	}
	if (disallowBulk && isBulk) || (requireBulk && !isBulk) {
		*bp = payload[:0]
		releaseBinBuf(bp)
		res.release()
		return false, true
	}

	firstSentLSN := recs[0].LSN
	lastSentLSN := recs[len(recs)-1].LSN
	isBarrierOnly := len(recs) > 0
	for _, rec := range recs {
		if rec.Type != wal.RecTermBarrier {
			isBarrierOnly = false
			break
		}
	}
	addr := r.cfg.ResolveAddr(p.peerID)
	startMono := r.cfg.Clock.MonoNow()

	b := &inFlightBatch{
		sentGen:         sentGen,
		term:            term,
		firstLSN:        firstSentLSN,
		lastLSN:         lastSentLSN,
		leaderCommitted: leaderCommitted,
		encodedBytes:    len(payload),
		isBulk:          isBulk,
		isPipelined:     isPipelined,
		isOversized:     res.oversized,
		isBarrierOnly:   isBarrierOnly,
		hasPendingTrunc: hasPendingTrunc,
		startMono:       startMono,
	}

	p.mu.Lock()
	if p.resetGen != sentGen {
		p.mu.Unlock()
		*bp = payload[:0]
		releaseBinBuf(bp)
		res.release()
		return false, false
	}
	p.inFlightSeq++
	b.seq = p.inFlightSeq
	p.inFlightQueue = append(p.inFlightQueue, b)
	p.inFlight = true
	prevGate := p.lastSendGate
	myGate := make(chan struct{})
	p.lastSendGate = myGate
	if lastSentLSN+1 > p.nextLSN {
		p.nextLSN = lastSentLSN + 1
	}
	p.mu.Unlock()

	r.spawnDataBatchRPC(p, genCtx, b, addr, bp, payload, res, prevGate, myGate)
	return true, false
}

func (r *Replicator) spawnDataBatchRPC(
	p *peerState,
	genCtx context.Context,
	b *inFlightBatch,
	addr string,
	bp *[]byte,
	payload []byte,
	res *batchReservation,
	prevGate <-chan struct{},
	myGate chan struct{},
) {
	p.inFlightWG.Add(1)
	go func() {
		var closeGateOnce sync.Once
		closeMyGate := func() {
			closeGateOnce.Do(func() { close(myGate) })
		}
		var releasedBuf bool
		releaseResources := func() {
			if !releasedBuf {
				releasedBuf = true
				*bp = payload[:0]
				releaseBinBuf(bp)
			}
			// keep physical/node byte reservations strictly until bp is released
			// (surviving clearInFlightLocked resets).
			res.release()
		}
		defer func() {
			releaseResources()
			closeMyGate()
			p.inFlightWG.Done()
		}()

		timeout := r.cfg.AckTimeout
		if b.isBulk {
			timeout = r.cfg.BulkAckTimeout
		}
		callCtx, cancel := withClockTimeout(genCtx, r.cfg.Clock, timeout)
		defer cancel()

		// Serialize sender frame enqueue order per (shard, peer) so goroutine
		// scheduling cannot submit B2 to the keyed TCP stream ahead of B1.
		if prevGate != nil {
			select {
			case <-prevGate:
			case <-callCtx.Done():
			}
		}

		var (
			respID      uint8
			respPayload []byte
			err         error
		)
		key := uint64(r.cfg.ShardID)
		if callCtx.Err() != nil {
			err = callCtx.Err()
		} else if ot, ok := r.cfg.Transport.(orderedKeyedTransport); ok {
			if b.isBulk {
				respID, respPayload, err = ot.CallBulkKeyedOrdered(callCtx, addr, key, MsgReplBatch, payload, closeMyGate)
			} else {
				respID, respPayload, err = ot.CallKeyedOrdered(callCtx, addr, key, MsgReplBatch, payload, closeMyGate)
			}
		} else if kt, ok := r.cfg.Transport.(KeyedTransport); ok {
			closeMyGate()
			if b.isBulk {
				respID, respPayload, err = kt.CallBulkKeyed(callCtx, addr, key, MsgReplBatch, payload)
			} else {
				respID, respPayload, err = kt.CallKeyed(callCtx, addr, key, MsgReplBatch, payload)
			}
		} else {
			closeMyGate()
			if b.isBulk {
				respID, respPayload, err = r.cfg.Transport.CallBulk(callCtx, addr, MsgReplBatch, payload)
			} else {
				respID, respPayload, err = r.cfg.Transport.Call(callCtx, addr, MsgReplBatch, payload)
			}
		}
		closeMyGate()
		releaseResources()

		isTimeout := err != nil && (errors.Is(context.Cause(callCtx), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded))
		endMono := r.cfg.Clock.MonoNow()
		rttUS := uint64(max(endMono-b.startMono, 0) / time.Microsecond)

		p.mu.Lock()
		b.done = true
		b.endMono = endMono
		b.rttUS = rttUS
		b.respID = respID
		b.respPayload = respPayload
		b.err = err
		b.isTimeout = isTimeout
		p.mu.Unlock()
		signalWake(p.inFlightCh)
	}()
}

func (r *Replicator) tryDispatchPipelinedData(
	p *peerState,
	genCtx context.Context,
	sentGen uint64,
	nextLSN uint64,
	firstInFlightLSN uint64,
	wantBulk bool,
	remainingBytes int,
) (dispatched bool, blockedByBatch bool) {
	if r.cfg.Transport == nil {
		return false, true
	}
	pendingBytes, firstPayloadLen, okPending := r.cfg.Tail.PendingInfo(nextLSN)
	if !okPending {
		// Evicted from Tail: stop waking until in-flight batches drain and
		// dispatchOrHeartbeatWhenIdle handles NeedCatchup cleanly.
		return false, true
	}
	if pendingBytes == 0 {
		return false, false
	}
	bulkThresh := r.cfg.BulkCoalesceRecordBytes
	headBulkEligible := firstPayloadLen > bulkThresh || replBatchHeaderBytes+1+replRecordHeaderBytes+firstPayloadLen > bulkThresh

	var (
		recs []wal.Record
		ok   bool
	)
	if wantBulk {
		if !headBulkEligible {
			// Head record is small (<= bulkThresh) so it can never form a Bulk
			// batch; stop waking until the in-flight Bulk batch drains.
			return false, true
		}
		if bulkThresh < MaxSmallFrameBytes && pendingBytes+replBatchHeaderBytes+1 <= MaxSmallFrameBytes {
			// 64-128 KiB burst is still accumulating past MaxSmallFrameBytes to
			// qualify for Bulk; wait for more writes without calling Tail.Range.
			return false, false
		}
		effectiveBulkCap := min(r.cfg.MaxBulkBatchBytes, r.cfg.MaxInFlightBytes, remainingBytes)
		if r.cfg.NodeByteBudget != nil {
			if nodeLim := r.cfg.NodeByteBudget.Limit(); nodeLim > 0 && int64(effectiveBulkCap) > nodeLim {
				effectiveBulkCap = int(nodeLim)
			}
		}
		recs, ok = r.fetchRecordsForDispatch(nextLSN, effectiveBulkCap, false, false)
	} else {
		// If a 64-255 KiB burst ramps up behind an in-flight Control head batch
		// and Bulk coalescing past MaxSmallFrameBytes is enabled, drain Control
		// instead of permanently trapping the stream on 1-3 record Control batches.
		if headBulkEligible && bulkThresh < MaxSmallFrameBytes &&
			r.cfg.MaxBulkBatchBytes > MaxSmallFrameBytes && r.cfg.MaxInFlightBytes > MaxSmallFrameBytes {
			return false, true
		}
		if r.cfg.PipelineMinControlBatchBytes > 0 && pendingBytes < r.cfg.PipelineMinControlBatchBytes {
			// Wait until enough small writes accumulate before launching an extra
			// pipelined Control batch so high-RPS 1-16 KiB traffic stays coalesced
			// instead of shattering into tiny 1-record follower fsyncs.
			return false, false
		}
		recs, ok = r.cfg.Tail.Range(nextLSN, r.cfg.MaxBatchBytes)
	}
	if !ok || len(recs) == 0 {
		return false, false
	}
	if recs[0].LSN > firstInFlightLSN && recs[0].LSN-firstInFlightLSN > maxFollowerReorderGapLSN {
		return false, true
	}
	recs, encodedBytes, isBulk := r.sliceDataBatch(recs, r.cfg.MaxBulkBatchBytes, r.cfg.MaxInFlightBytes, remainingBytes, true, false, !wantBulk)
	if wantBulk && !isBulk {
		return false, true
	}
	if !wantBulk && isBulk {
		return false, true
	}
	if encodedBytes > remainingBytes {
		return false, true
	}
	leaderCommitted := r.leaderCommittedForPeer()
	return r.enqueueAndSpawnDataBatch(
		p,
		genCtx,
		sentGen,
		recs,
		encodedBytes,
		isBulk,
		true,
		!wantBulk,
		wantBulk,
		leaderCommitted,
		false,
		0,
		0,
		0,
	)
}

func (r *Replicator) dispatchOrHeartbeatWhenIdle(
	p *peerState,
	genCtx context.Context,
	sentGen uint64,
) (dispatched bool, sent bool, needBackoff bool, heartbeatOnly bool, budgetBlocked bool) {
	if r.cfg.Transport == nil {
		return false, false, true, false, false
	}

	p.mu.Lock()
	if p.resetGen != sentGen {
		p.mu.Unlock()
		return false, true, false, false, false
	}
	nextLSN := p.nextLSN
	if nextLSN == 0 {
		nextLSN = 1
		p.nextLSN = 1
	}
	hasPendingTrunc := p.hasPendingTruncate
	truncLSN := p.pendingTruncateLSN
	truncTerm := p.pendingTruncateTerm
	truncHash := p.pendingTruncateHash
	ackedLSN := p.ackedLSN
	appliedLSN := p.appliedLSN
	lastSentCommitted := p.lastSentCommittedLSN
	retrying := p.consecutiveErrs > 0 || p.hasOverlayBackpressure
	p.mu.Unlock()

	effectiveBulkCap := min(r.cfg.MaxBulkBatchBytes, r.cfg.MaxInFlightBytes)
	if r.cfg.NodeByteBudget != nil {
		if nodeLim := r.cfg.NodeByteBudget.Limit(); nodeLim > 0 && int64(effectiveBulkCap) > nodeLim {
			effectiveBulkCap = int(nodeLim)
		}
	}
	recs, ok := r.fetchRecordsForDispatch(nextLSN, effectiveBulkCap, retrying, false)
	if !ok {
		// Peer fell behind the bounded DRAM tail; request catchup rate-limited
		// and escalate to hard shrink/abort if the peer is in InSync or Expanding.
		r.recordReplBatchError(p, "need_catchup", fmt.Errorf("peer nextLSN %d evicted from tail", nextLSN), true, "next_lsn", nextLSN)
		nowMono := r.cfg.Clock.MonoNow()
		minTail := r.cfg.Tail.MinLSN()
		p.mu.Lock()
		if p.resetGen != sentGen {
			p.mu.Unlock()
			return false, true, false, false, false
		}
		inSync := p.inSync
		inQuorum := p.inSync || p.tableExpanding
		wasExpanding := p.expanding || p.tableExpanding
		if inQuorum {
			p.consecutiveErrs++
		}
		errs := p.consecutiveErrs
		shouldNotify := nowMono-p.lastNeedCatchupAt >= 100*time.Millisecond
		if shouldNotify {
			p.lastNeedCatchupAt = nowMono
		}
		// the next batch starts at the oldest record in the Tail.  a follower
		// without the records before it sees an LSN gap and asks for a catchup.
		// without this the primary sends the follower nothing, and a follower
		// outside InSync and Expanding never starts a new catchup.
		moved := minTail > p.nextLSN
		if moved {
			p.nextLSN = minTail
		}
		p.mu.Unlock()
		if inSync {
			r.signalPeerFailure()
		}
		if wasExpanding {
			r.recordExpandingNeedCatchup(p.peerID)
		}
		if shouldNotify && r.cfg.OnPeerNeedCatchup != nil {
			r.cfg.OnPeerNeedCatchup(p.peerID, ReplAckMsg{
				ShardID:     r.cfg.ShardID,
				NeedCatchup: true,
			})
		}
		if shouldNotify && !inQuorum {
			// the heartbeat tells the follower the commit point of the primary.
			// a follower whose durable LSN stays below a moving commit point
			// starts a catchup on its own, also when it does not get the batch
			// with the LSN gap.  a peer in InSync or Expanding gets no
			// heartbeat, because its ack resets the errors that shrink the peer.
			r.sendCommitHeartbeat(p, sentGen, r.leaderCommittedForPeer(), false, 0, 0, 0, true)
		}
		if inQuorum && errs >= 3 {
			r.notifySlowFollower(p, true, 0)
		}
		if moved {
			// send the batch at once.  after a backoff the writes can evict the
			// new first record too.
			return false, true, false, false, false
		}
		return false, false, true, false, false
	}
	leaderCommitted := r.leaderCommittedForPeer()
	if len(recs) == 0 {
		var wantBoot string
		if r.cfg.PeerBootID != nil {
			wantBoot = r.cfg.PeerBootID(p.peerID)
		}
		p.mu.Lock()
		if p.resetGen != sentGen {
			p.mu.Unlock()
			return false, true, false, false, false
		}
		// an expanding peer on an idle shard gets a heartbeat at each expand
		// retry interval.  only the ack of that heartbeat can start or finish
		// its expand, so a dead peer never joins the commit quorum.
		expanding := (p.expanding || p.tableExpanding) && !p.inSync
		nowMono := r.cfg.Clock.MonoNow()
		needExpandProbe := expanding && (!p.seenPostCatchupAck || !p.hasExpandProbe || nowMono-p.lastExpandProbe >= defaultExpandRetryInterval)
		if needExpandProbe {
			p.hasExpandProbe = true
			p.lastExpandProbe = nowMono
		}
		// Probe immediately when the table names a newer peer BootID than the
		// last acked boot so FlushPeers does not wait for defaultIdleHeartbeatInterval.
		bootMismatch := wantBoot != "" && p.bootID != wantBoot
		// each probe ack wakes FlushPeers, and FlushPeers wakes this peer.
		// without a minimum gap the primary sends probes without a pause
		// while the table names a different BootID.
		needBootProbe := bootMismatch && (!p.hasBootProbe || nowMono-p.lastBootProbe >= defaultPeerMaxRetryBackoff)
		if needBootProbe {
			p.hasBootProbe = true
			p.lastBootProbe = nowMono
		}
		if !bootMismatch {
			p.hasBootProbe = false
		}
		// the primary does not know the commit point of the follower.  a
		// follower that restarted applies records above its commit point, so
		// an idle shard repeats the commit point at a slow interval.
		needIdleHeartbeat := leaderCommitted > 0 && p.hasIdleHeartbeat && nowMono-p.lastIdleHeartbeat >= defaultIdleHeartbeatInterval
		if needIdleHeartbeat || !p.hasIdleHeartbeat {
			p.hasIdleHeartbeat = true
			p.lastIdleHeartbeat = nowMono
		}
		p.mu.Unlock()
		needCommitHeartbeat := leaderCommitted > lastSentCommitted && appliedLSN < min(leaderCommitted, ackedLSN)
		if needCommitHeartbeat || hasPendingTrunc || needExpandProbe || needBootProbe || needIdleHeartbeat {
			idleOnly := !needCommitHeartbeat && !hasPendingTrunc && !needExpandProbe && !needBootProbe
			s, nb := r.sendCommitHeartbeat(p, sentGen, leaderCommitted, hasPendingTrunc, truncLSN, truncTerm, truncHash, idleOnly)
			if s && !nb && needBootProbe && !needCommitHeartbeat && !hasPendingTrunc && !needExpandProbe {
				p.mu.Lock()
				stillMismatched := p.resetGen == sentGen && p.bootID != wantBoot
				p.mu.Unlock()
				if stillMismatched {
					// the table can name an old BootID for a long time after the
					// peer restarts.  a write must still wake this backoff, or
					// each commit on the shard waits for the backoff timer.
					return false, false, true, true, false
				}
			}
			return false, s, nb, true, false
		}
		return false, false, expanding || bootMismatch, true, false
	}

	// When retrying after an error or overlay backpressure while a newer commit
	// watermark has not yet been acknowledged by the follower, send a commit
	// heartbeat first so the follower can drain committed records even under
	// sustained write load.
	if retrying && leaderCommitted > lastSentCommitted && appliedLSN < min(leaderCommitted, ackedLSN) {
		s, nb := r.sendCommitHeartbeat(p, sentGen, leaderCommitted, hasPendingTrunc, truncLSN, truncTerm, truncHash, false)
		return false, s, nb, false, false
	}

	sliced, encodedBytes, isBulk := r.sliceDataBatch(recs, r.cfg.MaxBulkBatchBytes, r.cfg.MaxInFlightBytes, r.cfg.MaxInFlightBytes, false, retrying, false)
	dispatched, blocked := r.enqueueAndSpawnDataBatch(
		p,
		genCtx,
		sentGen,
		sliced,
		encodedBytes,
		isBulk,
		false,
		false,
		false,
		leaderCommitted,
		hasPendingTrunc,
		truncLSN,
		truncTerm,
		truncHash,
	)
	if !dispatched && blocked && len(sliced) > 1 {
		// Tight node budget rejected a multi-record batch: retry once with a
		// single record so normal or oversized-slot progress never livelocks.
		single, singleBytes, singleBulk := r.sliceDataBatch(recs, r.cfg.MaxBulkBatchBytes, r.cfg.MaxInFlightBytes, r.cfg.MaxInFlightBytes, false, true, false)
		dispatched, blocked = r.enqueueAndSpawnDataBatch(
			p,
			genCtx,
			sentGen,
			single,
			singleBytes,
			singleBulk,
			false,
			false,
			false,
			leaderCommitted,
			hasPendingTrunc,
			truncLSN,
			truncTerm,
			truncHash,
		)
	}
	if dispatched {
		return true, false, false, false, false
	}
	if blocked {
		// Node/physical byte budget or oversized semaphore temporarily full;
		// wait for a budget release or short timer instead of exponential backoff.
		return false, false, false, false, true
	}
	// resetGen changed before enqueue; loop immediately to pick up new gen.
	return false, true, false, false, false
}

func (r *Replicator) handleDataBatchResult(p *peerState, b *inFlightBatch) (okContinue bool, needBackoff bool) {
	sentGen := b.sentGen
	term := b.term
	firstSentLSN := b.firstLSN
	lastSentLSN := b.lastLSN
	leaderCommitted := b.leaderCommitted
	isBulk := b.isBulk
	hasPendingTrunc := b.hasPendingTrunc
	rttUS := b.rttUS

	p.mu.Lock()
	staleGen := p.resetGen != sentGen
	p.mu.Unlock()
	if staleGen {
		return true, false
	}

	if b.err != nil {
		if p.ctx.Err() != nil {
			return false, false
		}
		reason := "rpc_err"
		if b.isTimeout {
			reason = "timeout"
		}
		r.recordReplBatchError(p, reason, b.err, true, "first_lsn", firstSentLSN, "last_lsn", lastSentLSN, "bulk", isBulk)
		nowMono := r.cfg.Clock.MonoNow()
		p.mu.Lock()
		if p.resetGen != sentGen {
			p.mu.Unlock()
			return true, false
		}
		p.nextLSN = firstSentLSN
		p.clearOverlayBackpressureLocked()
		inSync := p.inSync
		inQuorum := inSync || p.tableExpanding
		p.openAckWaitLocked(b.startMono)
		stalled := p.ackStalledLocked(nowMono, r.cfg.TimeoutEvictAfter)
		if inQuorum {
			p.consecutiveErrs++
		}
		errs := p.consecutiveErrs
		if inQuorum && (b.isTimeout || errs >= 3) {
			if committed := r.committedLSN.Load(); lastSentLSN > committed {
				r.noteClaimBackpressure(max(firstSentLSN, committed+1))
			}
		}
		p.mu.Unlock()

		if inSync {
			r.signalPeerFailure()
		}
		// one timeout does not evict the peer.  commits stop until the peer
		// acks or TimeoutEvictAfter passes without an ack.
		if inQuorum && ((b.isTimeout && stalled) || errs >= 3) {
			r.notifySlowFollower(p, true, rttUS)
		}
		return false, true
	}

	if b.respID != MsgReplAck {
		r.recordReplBatchError(p, "decode_err", fmt.Errorf("unexpected repl resp id %d", b.respID), true, "first_lsn", firstSentLSN)
		p.mu.Lock()
		if p.resetGen == sentGen {
			p.nextLSN = firstSentLSN
		}
		p.mu.Unlock()
		return false, true
	}
	ack, err := DecodeReplAck(b.respPayload)
	if err != nil {
		r.recordReplBatchError(p, "decode_err", err, true, "first_lsn", firstSentLSN)
		p.mu.Lock()
		if p.resetGen == sentGen {
			p.nextLSN = firstSentLSN
		}
		p.mu.Unlock()
		return false, true
	}

	if !ack.OK {
		truncFailed := false
		if ack.NeedTruncate {
			if r.tryScheduleTruncate(p, sentGen, ack) {
				r.recordReplBatchError(p, "need_truncate", errors.New(ack.ErrMsg), false)
				// Abort any subsequent pipelined batches and immediately send the truncate batch.
				return false, false
			}
			// No common ancestor found in primary Tail or WAL (or repeated
			// truncation failures); fall back cleanly to catchup.
			r.recordReplBatchError(p, "need_truncate", fmt.Errorf("truncate schedule failed (%s); falling back to catchup", ack.ErrMsg), true, "first_lsn", firstSentLSN)
			truncFailed = true
			ack.NeedCatchup = true
		}

		if isOverloadAck(ack) {
			nowMono := r.cfg.Clock.MonoNow()
			stallWindow := r.cfg.SlowFollowerDuration
			if stallWindow <= 0 {
				stallWindow = defaultSlowFollowerDuration
			}
			p.mu.Lock()
			if p.resetGen != sentGen {
				p.mu.Unlock()
				return true, false
			}
			p.nextLSN = firstSentLSN
			inSync := p.inSync
			inQuorum := p.inSync || p.tableExpanding
			// Refresh appliedLSN from the rejection ack so active overlay
			// draining resets the backpressure stall window.
			if applied := min(ack.AppliedLSN, p.ackedLSN); applied > p.appliedLSN {
				p.appliedLSN = applied
			}
			if !p.hasOverlayBackpressure {
				p.hasOverlayBackpressure = true
				p.overlayBackpressureAt = nowMono
				p.overlayLastAppliedLSN = p.appliedLSN
			} else if p.appliedLSN > p.overlayLastAppliedLSN {
				p.overlayBackpressureAt = nowMono
				p.overlayLastAppliedLSN = p.appliedLSN
			}
			if inQuorum {
				// the follower rejected the whole batch.  accepting one
				// record on retry does not show that the rest fit.
				r.noteClaimBackpressure(lastSentLSN)
			}
			stalled := inQuorum && nowMono-p.overlayBackpressureAt >= stallWindow
			p.mu.Unlock()
			r.recordReplBatchError(p, "overlay_full", errors.New(ack.ErrMsg), true,
				"overload_reason", ack.OverloadReason.String(),
				"first_lsn", firstSentLSN, "applied_lsn", ack.AppliedLSN, "stalled", stalled)
			if stalled {
				if inSync {
					r.signalPeerFailure()
				}
				r.notifySlowFollower(p, true, rttUS)
			}
			return false, true
		}

		if b.isPipelined && !ack.NeedCatchup && strings.HasPrefix(ack.ErrMsg, "pipelined lsn gap (retry)") {
			r.recordReplBatchError(p, "pipelined_gap", errors.New(ack.ErrMsg), false)
			// A pipelined batch timed out waiting for an earlier batch on the
			// follower. Rewind to firstSentLSN and immediately retry cleanly
			// without counting a hard peer failure or closing peerFailCh.
			p.mu.Lock()
			if p.resetGen != sentGen {
				p.mu.Unlock()
				return true, false
			}
			p.nextLSN = firstSentLSN
			p.mu.Unlock()
			return false, false
		}

		if !truncFailed {
			termStale := ack.ErrMsg == ErrTermStale.Error() || ack.LastTerm > term || ack.Term > term
			reason := "other"
			if termStale {
				reason = "term_stale"
			} else if ack.NeedCatchup {
				reason = "need_catchup"
			}
			r.recordReplBatchError(p, reason, errors.New(ack.ErrMsg), true, "first_lsn", firstSentLSN, "durable_lsn", ack.DurableLSN)
		}

		p.mu.Lock()
		if p.resetGen != sentGen {
			p.mu.Unlock()
			return true, false
		}
		p.nextLSN = firstSentLSN
		p.clearOverlayBackpressureLocked()
		inSync := p.inSync
		inQuorum := p.inSync || p.tableExpanding
		if !ack.NeedCatchup && inQuorum {
			p.consecutiveErrs++
		}
		nonCatchupErrs := p.consecutiveErrs
		p.mu.Unlock()
		if inSync {
			r.signalPeerFailure()
		}
		if !ack.NeedCatchup && inQuorum && nonCatchupErrs >= 3 {
			r.notifySlowFollower(p, true, rttUS)
		}
		if ack.NeedCatchup {
			nowMono := r.cfg.Clock.MonoNow()
			p.mu.Lock()
			if p.resetGen != sentGen {
				p.mu.Unlock()
				return true, false
			}
			inQuorum := p.inSync || p.tableExpanding
			wasExpanding := p.expanding || p.tableExpanding
			if ack.DurableLSN < p.ackedLSN {
				p.ackedLSN = ack.DurableLSN
			}
			if ack.AppliedLSN < p.appliedLSN {
				p.appliedLSN = ack.AppliedLSN
			}
			if inQuorum {
				p.consecutiveErrs++
			}
			errs := p.consecutiveErrs
			// If our cursor overshot the follower's durable LSN and the missing
			// suffix is still retained in Tail, rewind once to stream directly
			// from Tail before escalating. If the follower is ahead of our
			// cursor with a matching prefix hash in Tail, advance once so
			// peers with truncated history skip directly to their LSN.
			peerTip := ack.DurableLSN
			if peerTip == 0 {
				peerTip = ack.AppliedLSN
			}
			if errs <= 1 && peerTip+1 < p.nextLSN {
				if _, inTail := r.cfg.Tail.Range(peerTip+1, 1); inTail {
					p.nextLSN = peerTip + 1
				}
			} else if errs <= 1 && peerTip+1 > p.nextLSN {
				targetNext := peerTip + 1
				tailMax := r.cfg.Tail.MaxLSN()
				if targetNext <= tailMax+1 {
					if prevLSN, prevHash, ok := r.cfg.Tail.PrevStateFor(targetNext); ok &&
						prevLSN == peerTip &&
						(ack.PrefixHash == 0 || prevHash == 0 || ack.PrefixHash == prevHash) {
						if targetNext == tailMax+1 && peerTip >= r.cfg.Tail.MinLSN() && r.cfg.Tail.MinLSN() > 0 {
							p.nextLSN = peerTip
						} else {
							p.nextLSN = targetNext
						}
					}
				}
			}
			shouldNotify := nowMono-p.lastNeedCatchupAt >= 100*time.Millisecond
			if shouldNotify {
				p.lastNeedCatchupAt = nowMono
			}
			p.mu.Unlock()
			if wasExpanding {
				r.recordExpandingNeedCatchup(p.peerID)
			}
			if shouldNotify && r.cfg.OnPeerNeedCatchup != nil {
				r.cfg.OnPeerNeedCatchup(p.peerID, ack)
			}
			if inQuorum && errs >= 3 {
				r.notifySlowFollower(p, true, rttUS)
			}
		}
		return false, true
	}

	if ack.Term != 0 && ack.Term != term {
		r.recordReplBatchError(p, "term_stale", fmt.Errorf("ack term %d != expected %d", ack.Term, term), true, "first_lsn", firstSentLSN)
		// Follower replied for a different term; never credit replication progress.
		p.mu.Lock()
		if p.resetGen == sentGen {
			p.nextLSN = firstSentLSN
		}
		p.mu.Unlock()
		return false, true
	}

	credited := min(lastSentLSN, ack.DurableLSN)
	if ack.DurableLSN < lastSentLSN {
		r.recordReplBatchError(p, "partial_ack", fmt.Errorf("partial durable ack: durable_lsn %d < last_sent_lsn %d", ack.DurableLSN, lastSentLSN), true, "first_lsn", firstSentLSN, "last_lsn", lastSentLSN, "durable_lsn", ack.DurableLSN)
		// Follower did not durably persist through the end of the batch; never
		// clamp credited progress up to lastSentLSN. Rewind nextLSN to retry or
		// trigger catchup if the follower fell behind firstSentLSN.
		nowMono := r.cfg.Clock.MonoNow()
		p.mu.Lock()
		if p.resetGen != sentGen {
			p.mu.Unlock()
			return true, false
		}
		if ack.BootID != "" && p.bootID != "" && ack.BootID != p.bootID {
			p.commitWaitLSN = 0
		}
		if credited > p.ackedLSN {
			p.ackedLSN = credited
			p.closeAckWaitLocked(nowMono)
		}
		if applied := min(credited, ack.AppliedLSN); applied > p.appliedLSN {
			p.appliedLSN = applied
		}
		if leaderCommitted > p.lastSentCommittedLSN {
			p.lastSentCommittedLSN = leaderCommitted
		}
		if hasPendingTrunc {
			p.hasPendingTruncate = false
			p.pendingTruncateLSN = 0
			p.pendingTruncateTerm = 0
			p.pendingTruncateHash = 0
			p.truncateAttempts = 0
		}
		p.nextLSN = ack.DurableLSN + 1
		inQuorum := p.inSync || p.tableExpanding
		wasExpanding := p.expanding || p.tableExpanding
		var errs int
		var shouldNotify bool
		if ack.DurableLSN >= firstSentLSN {
			p.clearOverlayBackpressureLocked()
		}
		if ack.DurableLSN < firstSentLSN {
			if inQuorum {
				p.consecutiveErrs++
			}
			errs = p.consecutiveErrs
			if nowMono-p.lastNeedCatchupAt >= 100*time.Millisecond {
				p.lastNeedCatchupAt = nowMono
				shouldNotify = true
			}
		}
		p.mu.Unlock()
		if ack.DurableLSN < firstSentLSN && wasExpanding {
			r.recordExpandingNeedCatchup(p.peerID)
		}

		if credited > 0 {
			r.mu.Lock()
			if r.stopped.Load() {
				r.mu.Unlock()
				return false, false
			}
			notify, _ := r.recomputeCommittedLocked()
			if notify.flushCh == nil {
				notify.flushCh = r.detachFlushWaitChLocked()
			}
			r.mu.Unlock()
			r.fireCommitCallbacks(notify)
		}
		if shouldNotify && r.cfg.OnPeerNeedCatchup != nil {
			r.cfg.OnPeerNeedCatchup(p.peerID, ReplAckMsg{
				ShardID:     r.cfg.ShardID,
				NeedCatchup: true,
				DurableLSN:  ack.DurableLSN,
				AppliedLSN:  ack.AppliedLSN,
			})
		}
		if ack.DurableLSN < firstSentLSN && inQuorum && errs >= 3 {
			r.notifySlowFollower(p, true, rttUS)
		}
		return false, true
	}
	ackedLSN := credited

	var triggerSlowSLA bool
	var slowP99 uint64
	var abortTableExpand bool
	var bootIDChangedFrom string
	nowMono := r.cfg.Clock.MonoNow()

	p.mu.Lock()
	if p.resetGen != sentGen {
		p.mu.Unlock()
		return true, false
	}
	p.consecutiveErrs = 0
	p.closeAckWaitLocked(nowMono)
	p.clearOverlayBackpressureLocked()
	if hasPendingTrunc {
		p.hasPendingTruncate = false
		p.pendingTruncateLSN = 0
		p.pendingTruncateTerm = 0
		p.pendingTruncateHash = 0
		p.truncateAttempts = 0
	}
	if ack.BootID != "" {
		if (p.expanding || p.tableExpanding) && p.bootID != "" && p.bootID != ack.BootID {
			// The expanding follower restarted with a different process BootID
			// before entering InSync; abort expansion so it must complete a
			// fresh catchup under the new boot identity.
			bootIDChangedFrom = p.bootID
			p.commitWaitLSN = 0
			p.expanding = false
			p.seenPostCatchupAck = false
			if p.tableExpanding {
				abortTableExpand = true
			}
		} else if p.bootID == "" {
			p.bootID = ack.BootID
		} else if p.bootID != ack.BootID {
			p.resetForNewBootLocked(ack.BootID, ackedLSN, ack.AppliedLSN)
		}
	}
	if (p.expanding || p.tableExpanding) && bootIDChangedFrom == "" {
		p.seenPostCatchupAck = true
	}
	if ackedLSN > p.ackedLSN {
		p.ackedLSN = ackedLSN
	}
	if applied := min(ackedLSN, ack.AppliedLSN); applied > p.appliedLSN {
		p.appliedLSN = applied
	}
	if leaderCommitted > p.lastSentCommittedLSN {
		p.lastSentCommittedLSN = leaderCommitted
	}
	if ackedLSN+1 > p.nextLSN {
		p.nextLSN = ackedLSN + 1
	}

	// Bulk writes (> 256 KiB) and pure RecTermBarrier handshakes (e.g.
	// bootstrap/promotion barriers sent while shards open storage
	// simultaneously) are excluded from the follower P99 SLA latency tracker so
	// large step payloads or one-time startup barriers never trigger false
	// shrinks.
	if !isBulk && !b.isBarrierOnly {
		rawRTTUS := rttUS
		effectiveRTTUS := rawRTTUS
		if b.isPipelined && ack.QueueWaitLatencyUS > 0 {
			if ack.QueueWaitLatencyUS < effectiveRTTUS {
				effectiveRTTUS -= ack.QueueWaitLatencyUS
			} else {
				effectiveRTTUS = 0
			}
		}
		var sizeAllowanceUS uint64
		if floorBPS := r.cfg.SlowFollowerFloorBytesPerSec; floorBPS > 0 && b.encodedBytes > 0 {
			sizeAllowanceUS = uint64(b.encodedBytes) * 1_000_000 / floorBPS
		}
		slaSampleUS := effectiveRTTUS
		if sizeAllowanceUS < slaSampleUS {
			slaSampleUS -= sizeAllowanceUS
		} else {
			slaSampleUS = 0
		}
		// Apply follower local disk-latency floor AFTER subtracting wire size
		// allowance so network transfer headroom can never mask a slow disk.
		if ack.ApplyLatencyUS > slaSampleUS {
			slaSampleUS = ack.ApplyLatencyUS
		}

		prevSlowAt := p.lastSlowSampleAt
		hadPrevSlow := p.hasLastSlowSample
		if slaSampleUS > r.cfg.SlowFollowerThresholdUS {
			p.lastSlowSampleAt = nowMono
			p.hasLastSlowSample = true
		}
		p.rawLat.add(nowMono, rawRTTUS)
		p.lat.add(nowMono, slaSampleUS)
		if p.inSync {
			st := p.lat.slowStats(nowMono, r.cfg.SlowFollowerThresholdUS)
			slowGapOK := !hadPrevSlow || nowMono-prevSlowAt < r.cfg.SlowFollowerDuration
			recentSlow := st.hasSlow && nowMono-st.lastSlowAt < r.slowSampleStaleDuration()
			if st.p99 > r.cfg.SlowFollowerThresholdUS && st.slowCount >= minSlowLatencySamples && recentSlow {
				if !p.hasSlowSince || !slowGapOK {
					p.slowSince = nowMono
					p.hasSlowSince = true
				}
				if nowMono-p.slowSince >= r.cfg.SlowFollowerDuration {
					triggerSlowSLA = true
					slowP99 = st.p99
				}
			} else {
				p.hasSlowSince = false
				p.slowSince = 0
			}
		} else {
			p.hasSlowSince = false
			p.slowSince = 0
		}
	}
	p.mu.Unlock()

	if bootIDChangedFrom != "" {
		r.ClearExpandingPacing(p.peerID)
		r.recordPeerWarnOnly(p, "boot_id_changed", fmt.Errorf("expanding peer restarted: boot_id %q -> %q", bootIDChangedFrom, ack.BootID), "abort_table_expand", abortTableExpand)
	} else {
		r.recordPeerRecovered(p, ackedLSN)
	}

	if abortTableExpand {
		r.notifySlowFollower(p, true, rttUS)
	}

	r.mu.Lock()
	if r.stopped.Load() {
		r.mu.Unlock()
		return false, false
	}
	notify, _ := r.recomputeCommittedLocked()
	var (
		action       expandAction
		expandBootID string
	)
	if bootIDChangedFrom == "" {
		action, expandBootID = r.checkExpandLocked(p, nowMono)
	}
	// FlushPeers waits for the acked LSN of each peer, which can move when
	// committedLSN does not.  wake only FlushPeers waiters (not WaitCommitted).
	if notify.flushCh == nil {
		notify.flushCh = r.detachFlushWaitChLocked()
	}
	r.mu.Unlock()
	r.fireCommitCallbacks(notify)

	if triggerSlowSLA {
		r.notifySlowFollower(p, false, slowP99)
	}
	r.fireExpandCallback(action, p.peerID, expandBootID)
	return true, false
}

// notifySlowFollower invokes OnSlowFollower at most once per peer per cooldown
// interval, while permitting immediate escalation from a soft SLA notice to a
// hard timeout.
func (r *Replicator) notifySlowFollower(p *peerState, isHardTimeout bool, p99US uint64) {
	if isHardTimeout {
		r.ClearExpandingPacing(p.peerID)
	}
	if r.cfg.OnSlowFollower == nil {
		return
	}
	nowMono := r.cfg.Clock.MonoNow()
	p.mu.Lock()
	shouldNotify := !p.hasSlowNotify ||
		nowMono-p.lastSlowNotifyAt >= slowFollowerNotifyCooldown ||
		(isHardTimeout && !p.lastSlowNotifyHard)
	if shouldNotify {
		p.hasSlowNotify = true
		p.lastSlowNotifyAt = nowMono
		p.lastSlowNotifyHard = isHardTimeout
	}
	p.mu.Unlock()
	if shouldNotify {
		r.cfg.OnSlowFollower(p.peerID, isHardTimeout, p99US)
	}
}

type expandAction uint8

const (
	expandActionNone expandAction = iota
	expandActionBegin
	expandActionFinish
)

func (r *Replicator) checkExpandLocked(p *peerState, nowMono time.Duration) (expandAction, string) {
	committed := r.committedLSN.Load()
	minTail := r.cfg.Tail.MinLSN()

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.inSync {
		return expandActionNone, ""
	}
	// the guard reads the acked LSN of the peer.  the eviction branch of the
	// dispatch moves nextLSN to the Tail start before the peer has the records
	// below it.
	if minTail != 0 && p.ackedLSN+1 < minTail {
		return expandActionNone, ""
	}
	if p.expanding && !p.seenPostCatchupAck {
		return expandActionNone, ""
	}
	if p.tableExpanding {
		if p.hasExpandAttempt && nowMono-p.lastExpandAttempt < defaultExpandRetryInterval {
			return expandActionNone, ""
		}
		// a peer leaves Expanding once it has acked the current commit point.
		// a target that moves with every write keeps a busy shard in Expanding.
		if p.ackedLSN >= committed {
			p.hasExpandAttempt = true
			p.lastExpandAttempt = nowMono
			return expandActionFinish, p.bootID
		}
		return expandActionNone, ""
	}
	if !p.expanding || !p.seenPostCatchupAck {
		return expandActionNone, ""
	}
	if p.hasBeginExpandAttempt && nowMono-p.lastBeginExpandAttempt < defaultExpandRetryInterval {
		return expandActionNone, ""
	}
	if p.ackedLSN >= committed {
		p.hasBeginExpandAttempt = true
		p.lastBeginExpandAttempt = nowMono
		return expandActionBegin, p.bootID
	}
	return expandActionNone, ""
}

func (r *Replicator) fireExpandCallback(action expandAction, peerID, peerBootID string) {
	switch action {
	case expandActionBegin:
		if r.cfg.OnBeginExpand != nil {
			r.cfg.OnBeginExpand(peerID, peerBootID)
		}
	case expandActionFinish:
		if r.cfg.OnExpandingReady != nil {
			r.cfg.OnExpandingReady(peerID, peerBootID)
		}
	}
}

func signalWake(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}
