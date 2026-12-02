package cluster

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/statestore/engine"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/inngest/inngest/pkg/statestore/wal"
)

// CommitLevel controls how many in-sync followers must acknowledge a primary
// mutation before Replicate returns and committedLSN advances.
type CommitLevel uint8

const (
	// CommitLevelPrimary commits locally on the primary without waiting for
	// follower acknowledgements.
	CommitLevelPrimary CommitLevel = 1
	// CommitLevelTwo waits for at least one in-sync follower (or commits
	// immediately when the primary is the sole in-sync replica).
	CommitLevelTwo CommitLevel = 2
	// CommitLevelAll waits for all in-sync followers to acknowledge.
	CommitLevelAll CommitLevel = 3
)

const (
	defaultMaxBatchRecords        = 64
	defaultAckTimeout             = 100 * time.Millisecond
	defaultSlowFollowerThreshold  = uint64(8000) // 8 ms in microseconds
	defaultSlowFollowerDuration   = 3 * time.Second
	defaultCatchupReadyLag        = uint64(64)
	defaultPeerRetryBackoff       = 5 * time.Millisecond
	defaultPeerMaxRetryBackoff    = 100 * time.Millisecond
	defaultExpandRetryInterval    = 500 * time.Millisecond
	defaultLatencyWindowDuration  = 10 * time.Second
	defaultLatencyWindowMaxSample = 128

	replBatchHeaderBytes  = 40
	replRecordHeaderBytes = 33
)

// ReplicatorConfig configures a primary shard Replicator.
type ReplicatorConfig struct {
	ShardID                 uint32
	NodeID                  string
	Epoch                   uint64
	Term                    uint64
	BaseLSN                 uint64
	Replicas                []string
	InSync                  []string
	Clock                   sys.Clock
	Transport               RPCTransport
	Tail                    *Tail
	CommitLevel             CommitLevel
	MaxBatchBytes           int
	MaxBatchRecords         int
	AckTimeout              time.Duration
	SlowFollowerThresholdUS uint64
	SlowFollowerDuration    time.Duration
	CatchupReadyLag         uint64
	RetryBackoff            time.Duration
	ResolveAddr             func(nodeID string) string
	OnCommitted             func(lsn uint64)
	OnSlowFollower          func(peerID string, isHardTimeout bool, p99US uint64)
	OnExpandingReady        func(peerID string, ackedLSN uint64) bool
	OnPeerNeedCatchup       func(peerID string, ack ReplAckMsg)
	FlushPrimaryWAL         func() (durableLSN uint64, err error)
	VerifyPrimaryLease      func() error
}

func (c ReplicatorConfig) withDefaults() ReplicatorConfig {
	if c.Clock == nil {
		c.Clock = sys.NewRealClock()
	}
	if c.CommitLevel == 0 {
		c.CommitLevel = CommitLevelAll
	}
	if c.MaxBatchBytes <= 0 {
		c.MaxBatchBytes = MaxSmallFrameBytes
	}
	if c.MaxBatchRecords <= 0 {
		c.MaxBatchRecords = defaultMaxBatchRecords
	}
	if c.AckTimeout <= 0 {
		c.AckTimeout = defaultAckTimeout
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
	idx := (len(vals)*99 + 99) / 100 - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(vals) {
		idx = len(vals) - 1
	}
	return vals[idx], len(vals)
}

type peerState struct {
	peerID string

	mu                sync.Mutex
	inSync            bool
	expanding         bool
	expandBarrier     bool
	expandProposed    bool
	hasExpandAttempt  bool
	lastExpandAttempt time.Duration
	nextLSN           uint64
	ackedLSN          uint64
	inFlight          bool
	consecutiveErrs   int
	slowSince         time.Duration
	hasSlowSince      bool
	lastNeedCatchupAt time.Duration
	lat               *latencyWindow

	wakeCh chan struct{}
	stopCh chan struct{}
	doneCh chan struct{}
	ctx    context.Context
	cancel context.CancelFunc
}

// Replicator manages asynchronous ISR replication from one primary shard to
// all peer replicas (both in-sync and expanding catchup followers), enforces
// CommitLevel quorum, tracks follower P99 latency (excluding bulk writes over
// 256 KiB), and releases deferred delete slab reclamations once committed.
type Replicator struct {
	cfg ReplicatorConfig

	committedLSN atomic.Uint64
	stopped      atomic.Bool

	mu              sync.Mutex
	epoch           uint64
	term            uint64
	headLSN         uint64
	replicas        []string
	inSync          []string
	peers           map[string]*peerState
	commitWaitCh    chan struct{}
	peerFailCh      chan struct{}
	peerFailOnce    sync.Once
	stopCh          chan struct{}
	reclaims        []deferredReclaim
}

// NewReplicator constructs and starts a Replicator for a primary shard.
func NewReplicator(cfg ReplicatorConfig) *Replicator {
	cfg = cfg.withDefaults()
	if cfg.Tail == nil {
		cfg.Tail = NewTail(0, 0)
	}
	r := &Replicator{
		cfg:          cfg,
		epoch:        cfg.Epoch,
		term:         cfg.Term,
		headLSN:      cfg.BaseLSN,
		peers:        make(map[string]*peerState),
		commitWaitCh: make(chan struct{}),
		peerFailCh:   make(chan struct{}),
		stopCh:       make(chan struct{}),
	}
	r.committedLSN.Store(cfg.BaseLSN)
	r.UpdateMembers(cfg.Epoch, cfg.Term, cfg.Replicas, cfg.InSync)
	return r
}

// OnMutation implements engine.ReplicationHook by replicating rec according to
// the configured CommitLevel.
func (r *Replicator) OnMutation(ctx context.Context, rec wal.Record) error {
	return r.Replicate(ctx, rec)
}

// CommittedLSN returns the highest WAL LSN committed by this replicator.
func (r *Replicator) CommittedLSN() uint64 {
	return r.committedLSN.Load()
}

// SetHeadLSN advances the replicator's target head LSN for records already
// present in Tail (such as a newly appended RecTermBarrier), wakes peer sender
// loops, and recomputes committedLSN.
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
	for _, p := range r.peers {
		signalWake(p.wakeCh)
	}
	advLSN, advanced, ready := r.recomputeCommittedLocked()
	r.mu.Unlock()
	r.fireCommitCallbacks(advLSN, advanced, ready)
}

// Replicate appends rec into the shard's DRAM tail, wakes peer sender loops,
// and blocks until committedLSN >= rec.LSN, ctx is cancelled, or the replicator
// is stopped.
func (r *Replicator) Replicate(ctx context.Context, rec wal.Record) error {
	if r.stopped.Load() {
		return ErrNotPrimary
	}
	if rec.LSN == 0 {
		return nil
	}

	r.cfg.Tail.Append(rec)
	tailMax := r.cfg.Tail.MaxLSN()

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
	advLSN, advanced, ready := r.recomputeCommittedLocked()
	alreadyCommitted := r.committedLSN.Load() >= rec.LSN
	r.mu.Unlock()
	r.fireCommitCallbacks(advLSN, advanced, ready)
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

// WaitCommitted blocks until committedLSN >= lsn, ctx is cancelled, or the
// replicator is stopped. Fast-path checks committedLSN atomically without locks.
func (r *Replicator) WaitCommitted(ctx context.Context, lsn uint64) error {
	if lsn == 0 || r.committedLSN.Load() >= lsn {
		return nil
	}
	for {
		if r.committedLSN.Load() >= lsn {
			return nil
		}
		if r.stopped.Load() {
			return ErrNotPrimary
		}

		r.mu.Lock()
		if r.committedLSN.Load() >= lsn {
			r.mu.Unlock()
			return nil
		}
		if r.stopped.Load() {
			r.mu.Unlock()
			return ErrNotPrimary
		}
		ch := r.commitWaitCh
		stopCh := r.stopCh
		r.mu.Unlock()

		if ctx != nil {
			select {
			case <-ch:
			case <-stopCh:
				return ErrNotPrimary
			case <-ctx.Done():
				return ctx.Err()
			}
		} else {
			select {
			case <-ch:
			case <-stopCh:
				return ErrNotPrimary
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

		r.mu.Lock()
		if r.committedLSN.Load() >= lsn {
			r.mu.Unlock()
			return true, nil
		}
		if r.stopped.Load() {
			r.mu.Unlock()
			return false, ErrNotPrimary
		}
		ch := r.commitWaitCh
		failCh := r.peerFailCh
		stopCh := r.stopCh
		r.mu.Unlock()

		select {
		case <-ch:
		case <-failCh:
			if r.committedLSN.Load() >= lsn {
				return true, nil
			}
			return false, nil
		case <-stopCh:
			return false, ErrNotPrimary
		case <-ctx.Done():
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

// UpdateMembers updates the shard's replica and in-sync membership sets,
// spawning senders for added peers, stopping senders for removed peers, and
// recomputing committedLSN (for example when a slow follower is shrunk out of
// InSync).
func (r *Replicator) UpdateMembers(epoch, term uint64, replicas, inSync []string) {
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

	inSyncSet := make(map[string]bool, len(inSync))
	for _, id := range inSync {
		inSyncSet[id] = true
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
	for id, p := range r.peers {
		if !replicaSet[id] {
			delete(r.peers, id)
			toStop = append(toStop, p)
		}
	}

	// Update existing peers and spawn senders for new peers.
	minTailLSN := r.cfg.Tail.MinLSN()
	for id := range replicaSet {
		isInSync := inSyncSet[id]
		if p, exists := r.peers[id]; exists {
			p.mu.Lock()
			wasInSync := p.inSync
			p.inSync = isInSync
			if isInSync {
				if !wasInSync || epochAdvanced {
					p.expanding = false
					p.expandBarrier = false
					p.expandProposed = false
					p.hasExpandAttempt = false
					p.lastExpandAttempt = 0
				}
				if !wasInSync {
					p.consecutiveErrs = 0
					p.hasSlowSince = false
					p.slowSince = 0
				}
			}
			p.mu.Unlock()
			signalWake(p.wakeCh)
			continue
		}
		startLSN := r.headLSN + 1
		if minTailLSN > 0 {
			startLSN = minTailLSN
		} else if startLSN == 0 {
			startLSN = 1
		}
		p := r.newPeerLocked(id, isInSync, false, startLSN)
		r.peers[id] = p
		go r.peerLoop(p)
		signalWake(p.wakeCh)
	}

	advLSN, advanced, ready := r.recomputeCommittedLocked()
	r.mu.Unlock()
	r.fireCommitCallbacks(advLSN, advanced, ready)

	for _, p := range toStop {
		r.stopPeer(p)
	}
}

// RegisterExpanding starts or repositions a live streaming sender for peerID
// starting at fromLSN. Once peerID catches up within CatchupReadyLag of the
// tail head, OnExpandingReady is invoked so the coordinator can propose
// CmdExpandInSync.
func (r *Replicator) RegisterExpanding(peerID string, fromLSN uint64) {
	if peerID == "" || peerID == r.cfg.NodeID {
		return
	}
	if fromLSN == 0 {
		fromLSN = 1
	}

	r.mu.Lock()
	if r.stopped.Load() {
		r.mu.Unlock()
		return
	}
	if p, exists := r.peers[peerID]; exists {
		p.mu.Lock()
		p.expanding = true
		p.expandBarrier = false
		p.expandProposed = false
		p.hasExpandAttempt = false
		p.lastExpandAttempt = 0
		p.consecutiveErrs = 0
		p.hasSlowSince = false
		p.slowSince = 0
		p.nextLSN = fromLSN
		p.ackedLSN = fromLSN - 1
		p.mu.Unlock()
		signalWake(p.wakeCh)
		advLSN, advanced, ready := r.recomputeCommittedLocked()
		r.mu.Unlock()
		r.fireCommitCallbacks(advLSN, advanced, ready)
		// Immediately check if already caught up with zero lag (e.g. idle shard).
		r.maybeNotifyExpandingReady(p)
		return
	}

	p := r.newPeerLocked(peerID, false, true, fromLSN)
	p.ackedLSN = fromLSN - 1
	r.peers[peerID] = p
	go r.peerLoop(p)
	signalWake(p.wakeCh)
	advLSN, advanced, ready := r.recomputeCommittedLocked()
	r.mu.Unlock()
	r.fireCommitCallbacks(advLSN, advanced, ready)

	r.maybeNotifyExpandingReady(p)
}

// ClearExpandProposed clears the pending in-sync expansion flags for peerID
// (for example when proposing CmdExpandInSync failed) and recomputes
// committedLSN so writers are not stalled waiting on a failed expansion.
func (r *Replicator) ClearExpandProposed(peerID string) {
	r.mu.Lock()
	if r.stopped.Load() {
		r.mu.Unlock()
		return
	}
	p, ok := r.peers[peerID]
	if !ok {
		r.mu.Unlock()
		return
	}
	p.mu.Lock()
	changed := p.expandProposed || p.expandBarrier
	p.expandProposed = false
	p.expandBarrier = false
	p.mu.Unlock()
	if !changed {
		r.mu.Unlock()
		return
	}
	advLSN, advanced, ready := r.recomputeCommittedLocked()
	r.mu.Unlock()
	r.fireCommitCallbacks(advLSN, advanced, ready)
}

func (r *Replicator) newPeerLocked(peerID string, inSync, expanding bool, startLSN uint64) *peerState {
	ctx, cancel := context.WithCancel(context.Background())
	var initialAcked uint64
	if inSync && startLSN > 1 {
		initialAcked = min(startLSN-1, r.committedLSN.Load())
	}
	return &peerState{
		peerID:    peerID,
		inSync:    inSync,
		expanding: expanding,
		nextLSN:   startLSN,
		ackedLSN:  initialAcked,
		lat:       newLatencyWindow(defaultLatencyWindowDuration),
		wakeCh:    make(chan struct{}, 1),
		stopCh:    make(chan struct{}),
		doneCh:    make(chan struct{}),
		ctx:       ctx,
		cancel:    cancel,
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

// FlushPeers waits until all current in-sync followers have acknowledged up to
// headLSN (or ctx expires / replicator stops). Used by planned TransferPrimary
// after self-fencing so leadership handoff incurs zero RF dip.
func (r *Replicator) FlushPeers(ctx context.Context) (uint64, error) {
	for {
		r.mu.Lock()
		if r.stopped.Load() {
			lsn := r.committedLSN.Load()
			r.mu.Unlock()
			return lsn, ErrNotPrimary
		}
		target := r.headLSN
		allCaughtUp := true
		for _, p := range r.peers {
			p.mu.Lock()
			inSync := p.inSync
			acked := p.ackedLSN
			p.mu.Unlock()
			if inSync && acked < target {
				allCaughtUp = false
				signalWake(p.wakeCh)
			}
		}
		if allCaughtUp {
			advLSN, advanced, ready := r.recomputeCommittedLocked()
			lsn := r.committedLSN.Load()
			if target > lsn {
				lsn = target
				r.committedLSN.Store(lsn)
			}
			r.mu.Unlock()
			r.fireCommitCallbacks(advLSN, advanced, ready)
			return lsn, nil
		}
		ch := r.commitWaitCh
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

// FollowerAckP99US returns a snapshot of the current sliding P99 small-frame
// replication ack latency (in microseconds) for each peer follower.
func (r *Replicator) FollowerAckP99US() map[string]uint64 {
	nowMono := r.cfg.Clock.MonoNow()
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
		p99, cnt := p.lat.p99(nowMono)
		p.mu.Unlock()
		if cnt > 0 {
			out[p.peerID] = p99
		}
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

// CanShrinkPeer reports whether shrinking peerID out of InSync preserves at
// least one durable or in-sync replica holding every record up to committedLSN.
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
	close(r.stopCh)
	close(r.commitWaitCh)
	r.commitWaitCh = make(chan struct{})
	pendingReclaims := r.reclaims
	r.reclaims = nil
	r.mu.Unlock()

	for _, p := range peers {
		r.stopPeer(p)
	}
	for _, item := range pendingReclaims {
		item.release()
	}
}

// recomputeCommittedLocked updates committedLSN based on current in-sync peer
// ack watermarks and CommitLevel, returning any commit notification and
// deferred slab reclamation callbacks to invoke after releasing r.mu.
func (r *Replicator) recomputeCommittedLocked() (uint64, bool, []func()) {
	if r.stopped.Load() {
		return r.committedLSN.Load(), false, nil
	}
	var ackBuf [8]uint64
	inSyncAcks := ackBuf[:0]
	var expandProposedMin uint64
	hasExpandProposed := false
	for _, p := range r.peers {
		p.mu.Lock()
		if p.inSync {
			inSyncAcks = append(inSyncAcks, p.ackedLSN)
		} else if p.expandProposed || p.expandBarrier {
			if !hasExpandProposed || p.ackedLSN < expandProposedMin {
				expandProposedMin = p.ackedLSN
			}
			hasExpandProposed = true
		}
		p.mu.Unlock()
	}

	var required int
	switch r.cfg.CommitLevel {
	case CommitLevelPrimary:
		required = 0
	case CommitLevelAll:
		required = len(inSyncAcks)
	default: // CommitLevelTwo
		if len(inSyncAcks) > 0 {
			required = 1
		}
	}

	target := r.headLSN
	if required > 0 {
		slices.SortFunc(inSyncAcks, func(a, b uint64) int {
			if a > b {
				return -1
			}
			if a < b {
				return 1
			}
			return 0
		})
		quorumLSN := inSyncAcks[required-1]
		if quorumLSN < target {
			target = quorumLSN
		}
	}
	// Hold commits at the watermark of any follower whose CmdExpandInSync is in
	// flight so no write can commit ahead of it before it enters InSync.
	if hasExpandProposed && (r.cfg.CommitLevel == CommitLevelAll || (r.cfg.CommitLevel == CommitLevelTwo && len(inSyncAcks) == 0)) {
		if expandProposedMin < target {
			target = expandProposedMin
		}
	}

	cur := r.committedLSN.Load()
	if target <= cur {
		return cur, false, nil
	}
	r.committedLSN.Store(target)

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

	close(r.commitWaitCh)
	r.commitWaitCh = make(chan struct{})
	return target, true, ready
}

func (r *Replicator) fireCommitCallbacks(lsn uint64, advanced bool, ready []func()) {
	if advanced && r.cfg.OnCommitted != nil {
		r.cfg.OnCommitted(lsn)
	}
	for _, fn := range ready {
		fn()
	}
}

func (r *Replicator) peerLoop(p *peerState) {
	defer close(p.doneCh)

	backoff := r.cfg.RetryBackoff
	for {
		select {
		case <-p.stopCh:
			return
		default:
		}

		sent, needBackoff := r.sendOneBatch(p)
		if sent {
			backoff = r.cfg.RetryBackoff
			continue
		}
		if needBackoff {
			if err := sleepClock(p.ctx, r.cfg.Clock, backoff); err != nil {
				return
			}
			backoff = min(backoff*2, defaultPeerMaxRetryBackoff)
			continue
		}

		select {
		case <-p.stopCh:
			return
		case <-p.wakeCh:
		}
	}
}

func (r *Replicator) sendOneBatch(p *peerState) (sent bool, needBackoff bool) {
	if r.cfg.Transport == nil {
		return false, true
	}

	p.mu.Lock()
	nextLSN := p.nextLSN
	if nextLSN == 0 {
		nextLSN = 1
		p.nextLSN = 1
	}
	p.mu.Unlock()

	recs, ok := r.cfg.Tail.Range(nextLSN, r.cfg.MaxBatchBytes)
	if !ok {
		// Peer fell behind the bounded DRAM tail; request catchup rate-limited
		// and escalate to hard shrink if the peer is in sync and cannot catch up.
		nowMono := r.cfg.Clock.MonoNow()
		p.mu.Lock()
		inSync := p.inSync
		if inSync {
			p.consecutiveErrs++
		}
		errs := p.consecutiveErrs
		shouldNotify := nowMono-p.lastNeedCatchupAt >= 100*time.Millisecond
		if shouldNotify {
			p.lastNeedCatchupAt = nowMono
		}
		p.mu.Unlock()
		if shouldNotify && r.cfg.OnPeerNeedCatchup != nil {
			r.cfg.OnPeerNeedCatchup(p.peerID, ReplAckMsg{
				ShardID:     r.cfg.ShardID,
				NeedCatchup: true,
			})
		}
		if inSync && errs >= 3 && r.cfg.OnSlowFollower != nil {
			r.cfg.OnSlowFollower(p.peerID, true, 0)
		}
		return false, true
	}
	if len(recs) == 0 {
		r.maybeNotifyExpandingReady(p)
		p.mu.Lock()
		retryExpand := p.expanding && !p.inSync
		p.mu.Unlock()
		return false, retryExpand
	}
	if len(recs) > r.cfg.MaxBatchRecords {
		recs = recs[:r.cfg.MaxBatchRecords]
	}

	// Classify bulk strictly by single-record payload/frame size so coalesced
	// small writes stay on the control lane and remain included in follower P99
	// SLA latency tracking.
	firstSingleEncoded := replBatchHeaderBytes + replRecordHeaderBytes + len(recs[0].Payload)
	isBulk := len(recs[0].Payload) > MaxSmallFrameBytes || firstSingleEncoded > MaxSmallFrameBytes
	if isBulk {
		recs = recs[:1]
	} else {
		maxSmall := min(r.cfg.MaxBatchBytes, MaxSmallFrameBytes)
		if maxSmall < firstSingleEncoded {
			maxSmall = MaxSmallFrameBytes
		}
		encodedBytes := firstSingleEncoded
		keep := 1
		for keep < len(recs) {
			recSize := replRecordHeaderBytes + len(recs[keep].Payload)
			if len(recs[keep].Payload) > MaxSmallFrameBytes || encodedBytes+recSize > maxSmall {
				break
			}
			encodedBytes += recSize
			keep++
		}
		recs = recs[:keep]
	}

	prevLSN, prevHash, _ := r.cfg.Tail.PrevStateFor(recs[0].LSN)

	r.mu.Lock()
	epoch := r.epoch
	term := r.term
	r.mu.Unlock()

	batch := ReplBatchMsg{
		ShardID:        r.cfg.ShardID,
		Epoch:          epoch,
		Term:           term,
		PrevLSN:        prevLSN,
		PrevPrefixHash: prevHash,
		Records:        recs,
	}
	bp := acquireBinBuf(replBatchHeaderBytes + len(recs)*replRecordHeaderBytes)
	payload := encodeReplBatchInto((*bp)[:0], batch)
	if !isBulk && len(payload) > MaxSmallFrameBytes {
		isBulk = true
	}

	addr := r.cfg.ResolveAddr(p.peerID)
	callCtx, cancel := withClockTimeout(p.ctx, r.cfg.Clock, r.cfg.AckTimeout)
	startMono := r.cfg.Clock.MonoNow()

	p.mu.Lock()
	p.inFlight = true
	p.mu.Unlock()

	var (
		respID      uint8
		respPayload []byte
		err         error
	)
	if isBulk {
		respID, respPayload, err = r.cfg.Transport.CallBulk(callCtx, addr, MsgReplBatch, payload)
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
	p.mu.Unlock()

	if err != nil {
		if p.ctx.Err() != nil {
			return false, false
		}
		isTimeout := errors.Is(context.Cause(callCtx), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded)
		p.mu.Lock()
		inSync := p.inSync
		barrierOnly := p.expandBarrier && !p.expandProposed
		if inSync || barrierOnly {
			p.consecutiveErrs++
		}
		errs := p.consecutiveErrs
		p.mu.Unlock()

		if inSync {
			r.signalPeerFailure()
		}
		if !inSync && barrierOnly && (isTimeout || errs >= 3) {
			r.ClearExpandProposed(p.peerID)
		}
		if inSync && (isTimeout || errs >= 3) && r.cfg.OnSlowFollower != nil {
			r.cfg.OnSlowFollower(p.peerID, true, rttUS)
		}
		return false, true
	}

	if respID != MsgReplAck {
		return false, true
	}
	ack, err := DecodeReplAck(respPayload)
	if err != nil {
		return false, true
	}

	if !ack.OK {
		p.mu.Lock()
		inSync := p.inSync
		barrierOnly := p.expandBarrier && !p.expandProposed
		if !ack.NeedCatchup && (inSync || barrierOnly) {
			p.consecutiveErrs++
		}
		nonCatchupErrs := p.consecutiveErrs
		p.mu.Unlock()
		if inSync {
			r.signalPeerFailure()
		}
		if !ack.NeedCatchup && !inSync && barrierOnly && nonCatchupErrs >= 3 {
			r.ClearExpandProposed(p.peerID)
		}
		if !ack.NeedCatchup && inSync && nonCatchupErrs >= 3 && r.cfg.OnSlowFollower != nil {
			r.cfg.OnSlowFollower(p.peerID, true, rttUS)
		}
		if ack.NeedCatchup {
			nowMono := r.cfg.Clock.MonoNow()
			p.mu.Lock()
			inSync := p.inSync
			barrierOnly := p.expandBarrier && !p.expandProposed
			if ack.AppliedLSN < p.ackedLSN {
				p.ackedLSN = ack.AppliedLSN
			}
			if inSync {
				p.consecutiveErrs++
			}
			errs := p.consecutiveErrs
			// If our cursor overshot the follower's applied LSN and the missing
			// suffix is still retained in Tail, rewind once to stream directly
			// from Tail before escalating. If the follower is ahead of our
			// cursor with a matching prefix hash in Tail, advance once so
			// peers with truncated history skip directly to their LSN.
			if errs <= 1 && ack.AppliedLSN+1 < p.nextLSN {
				if _, inTail := r.cfg.Tail.Range(ack.AppliedLSN+1, 1); inTail {
					p.nextLSN = ack.AppliedLSN + 1
				}
			} else if errs <= 1 && ack.AppliedLSN+1 > p.nextLSN {
				targetNext := ack.AppliedLSN + 1
				tailMax := r.cfg.Tail.MaxLSN()
				if targetNext <= tailMax+1 {
					if prevLSN, prevHash, ok := r.cfg.Tail.PrevStateFor(targetNext); ok &&
						prevLSN == ack.AppliedLSN &&
						(ack.PrefixHash == 0 || prevHash == 0 || ack.PrefixHash == prevHash) {
						if targetNext == tailMax+1 && ack.AppliedLSN >= r.cfg.Tail.MinLSN() && r.cfg.Tail.MinLSN() > 0 {
							p.nextLSN = ack.AppliedLSN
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
			if !inSync && barrierOnly {
				r.ClearExpandProposed(p.peerID)
			}
			if shouldNotify && r.cfg.OnPeerNeedCatchup != nil {
				r.cfg.OnPeerNeedCatchup(p.peerID, ack)
			}
			if inSync && errs >= 3 && r.cfg.OnSlowFollower != nil {
				r.cfg.OnSlowFollower(p.peerID, true, rttUS)
			}
		}
		return false, true
	}

	if ack.Term != 0 && ack.Term != term {
		// Follower replied for a different term; never credit replication progress.
		return false, true
	}

	firstSentLSN := recs[0].LSN
	lastSentLSN := recs[len(recs)-1].LSN
	credited := min(lastSentLSN, ack.AppliedLSN)
	if ack.AppliedLSN < lastSentLSN {
		// Follower did not apply through the end of the batch; never clamp
		// credited progress up to lastSentLSN. Rewind nextLSN to retry or
		// trigger catchup if the follower fell behind firstSentLSN.
		nowMono := r.cfg.Clock.MonoNow()
		p.mu.Lock()
		if credited > p.ackedLSN {
			p.ackedLSN = credited
		}
		p.nextLSN = ack.AppliedLSN + 1
		inSync := p.inSync
		var errs int
		var shouldNotify bool
		if ack.AppliedLSN < firstSentLSN {
			if inSync {
				p.consecutiveErrs++
			}
			errs = p.consecutiveErrs
			if nowMono-p.lastNeedCatchupAt >= 100*time.Millisecond {
				p.lastNeedCatchupAt = nowMono
				shouldNotify = true
			}
		}
		p.mu.Unlock()

		if credited > 0 {
			r.mu.Lock()
			if r.stopped.Load() {
				r.mu.Unlock()
				return false, false
			}
			advLSN, advanced, ready := r.recomputeCommittedLocked()
			close(r.commitWaitCh)
			r.commitWaitCh = make(chan struct{})
			r.mu.Unlock()
			r.fireCommitCallbacks(advLSN, advanced, ready)
		}
		if shouldNotify && r.cfg.OnPeerNeedCatchup != nil {
			r.cfg.OnPeerNeedCatchup(p.peerID, ReplAckMsg{
				ShardID:     r.cfg.ShardID,
				NeedCatchup: true,
				AppliedLSN:  ack.AppliedLSN,
			})
		}
		if ack.AppliedLSN < firstSentLSN && inSync && errs >= 3 && r.cfg.OnSlowFollower != nil {
			r.cfg.OnSlowFollower(p.peerID, true, rttUS)
		}
		return false, true
	}
	ackedLSN := credited

	var triggerSlowSLA bool
	var slowP99 uint64

	p.mu.Lock()
	p.consecutiveErrs = 0
	if ackedLSN > p.ackedLSN {
		p.ackedLSN = ackedLSN
	}
	if ackedLSN+1 > p.nextLSN {
		p.nextLSN = ackedLSN + 1
	}

	// Bulk writes (> 256 KiB) are explicitly excluded from the follower P99 SLA
	// latency tracker so large step payloads never trigger false shrinks.
	if !isBulk {
		p.lat.add(endMono, rttUS)
		if p.inSync {
			p99, _ := p.lat.p99(endMono)
			if p99 > r.cfg.SlowFollowerThresholdUS {
				if !p.hasSlowSince {
					p.slowSince = endMono
					p.hasSlowSince = true
				}
				if endMono-p.slowSince >= r.cfg.SlowFollowerDuration {
					triggerSlowSLA = true
					slowP99 = p99
				}
			} else {
				p.hasSlowSince = false
				p.slowSince = 0
			}
		} else {
			p.hasSlowSince = false
		}
	}
	p.mu.Unlock()

	r.mu.Lock()
	if r.stopped.Load() {
		r.mu.Unlock()
		return false, false
	}
	advLSN, advanced, ready := r.recomputeCommittedLocked()
	// Check zero-lag expansion under r.mu BEFORE releasing so concurrent
	// writers cannot advance headLSN ahead of p.ackedLSN in the handoff window.
	shouldNotifyExpand, expandAckedLSN := r.checkExpandingReadyLocked(p, endMono)
	// Also wake FlushPeers waiters even when CommitLevelPrimary or CommitLevelTwo
	// already advanced committedLSN earlier.
	close(r.commitWaitCh)
	r.commitWaitCh = make(chan struct{})
	r.mu.Unlock()
	r.fireCommitCallbacks(advLSN, advanced, ready)

	if triggerSlowSLA && r.cfg.OnSlowFollower != nil {
		r.cfg.OnSlowFollower(p.peerID, false, slowP99)
	}
	if shouldNotifyExpand {
		if r.cfg.OnExpandingReady == nil || !r.cfg.OnExpandingReady(p.peerID, expandAckedLSN) {
			r.ClearExpandProposed(p.peerID)
		}
	}
	return true, false
}

func (r *Replicator) checkExpandingReadyLocked(p *peerState, nowMono time.Duration) (bool, uint64) {
	headLSN := max(r.headLSN, r.cfg.Tail.MaxLSN())
	committed := r.committedLSN.Load()
	minTail := r.cfg.Tail.MinLSN()

	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.expanding || p.inSync || p.expandProposed {
		return false, 0
	}
	if minTail != 0 && p.nextLSN < minTail {
		return false, 0
	}
	if p.hasExpandAttempt && nowMono-p.lastExpandAttempt < defaultExpandRetryInterval {
		return false, 0
	}
	// Require exact zero lag relative to both headLSN and committedLSN before
	// proposing CmdExpandInSync. If the peer is already close to headLSN under
	// sustained write traffic, latch expandBarrier so commits wait one RTT for
	// the peer to close the remaining gap to zero rather than chasing forever.
	if p.ackedLSN >= headLSN && p.ackedLSN >= committed {
		p.expandBarrier = false
		p.expandProposed = true
		p.hasExpandAttempt = true
		p.lastExpandAttempt = nowMono
		return true, p.ackedLSN
	}
	if headLSN <= p.ackedLSN+r.cfg.CatchupReadyLag {
		p.expandBarrier = true
	}
	return false, 0
}

func (r *Replicator) maybeNotifyExpandingReady(p *peerState) {
	nowMono := r.cfg.Clock.MonoNow()
	r.mu.Lock()
	if r.stopped.Load() {
		r.mu.Unlock()
		return
	}
	shouldNotify, ackedLSN := r.checkExpandingReadyLocked(p, nowMono)
	r.mu.Unlock()

	if shouldNotify {
		if r.cfg.OnExpandingReady == nil || !r.cfg.OnExpandingReady(p.peerID, ackedLSN) {
			r.ClearExpandProposed(p.peerID)
		}
	}
}

func signalWake(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}
