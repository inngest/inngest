package wal

import (
	"context"
	"log/slog"
	"math"
	"math/bits"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

const (
	defaultDiskRejectUsedPct  = 90
	defaultDiskRecoverUsedPct = 85
)

// DefaultDrainBytesPerSec is the default node-wide drain bandwidth cap
// (200 MiB/s) applied when multiple shards transition to RF=1 auto-sync mode
// under T_wal > 0 so concurrent drains do not saturate the local NVMe device.
const DefaultDrainBytesPerSec int64 = 200 << 20

// DrainLimiter is a deterministic token-bucket rate limiter driven by sys.Clock
// so production nodes and discrete-event simulations pace bulk flushes
// identically without calling time.Now or time.Sleep directly.
type DrainLimiter struct {
	clock sys.Clock

	mu          sync.Mutex
	bytesPerSec int64
	burst       float64
	tokens      float64
	lastMono    time.Duration
}

// NewDrainLimiter constructs a DrainLimiter capped at bytesPerSec using clock.
// If bytesPerSec <= 0, DefaultDrainBytesPerSec is used. If clock is nil,
// sys.NewRealClock() is used.
func NewDrainLimiter(bytesPerSec int64, clock sys.Clock) *DrainLimiter {
	if bytesPerSec <= 0 {
		bytesPerSec = DefaultDrainBytesPerSec
	}
	if clock == nil {
		clock = sys.NewRealClock()
	}
	burst := computeDrainBurst(bytesPerSec)
	return &DrainLimiter{
		clock:       clock,
		bytesPerSec: bytesPerSec,
		burst:       burst,
		tokens:      burst,
		lastMono:    clock.MonoNow(),
	}
}

func computeDrainBurst(bytesPerSec int64) float64 {
	// Allow a short burst (100ms worth of bandwidth, at least 4 MiB) so a
	// single cold block flush can proceed smoothly while sustained multi-shard
	// drains converge tightly to bytesPerSec.
	burst := float64(bytesPerSec) / 10.0
	const minBurst = float64(4 << 20)
	if burst < minBurst {
		burst = minBurst
	}
	return burst
}

// Rate returns the currently configured byte-per-second limit.
func (l *DrainLimiter) Rate() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.bytesPerSec
}

// SetRate updates the limiter rate in bytes per second. Non-positive values
// disable throttling (Wait returns immediately).
func (l *DrainLimiter) SetRate(bytesPerSec int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.clock.MonoNow()
	l.refillLocked(now)
	l.bytesPerSec = bytesPerSec
	if bytesPerSec > 0 {
		l.burst = computeDrainBurst(bytesPerSec)
		if l.tokens > l.burst {
			l.tokens = l.burst
		}
	}
}

func (l *DrainLimiter) refillLocked(now time.Duration) {
	if l.bytesPerSec <= 0 {
		l.lastMono = now
		return
	}
	if now > l.lastMono {
		elapsedSec := float64(now-l.lastMono) / float64(time.Second)
		l.tokens += elapsedSec * float64(l.bytesPerSec)
		if l.tokens > l.burst {
			l.tokens = l.burst
		}
		l.lastMono = now
	}
}

// Wait reserves bytes from the token bucket, sleeping on the injected sys.Clock
// when necessary until the reservation is satisfied or ctx is cancelled.
func (l *DrainLimiter) Wait(ctx context.Context, bytes int64) error {
	if l == nil || bytes <= 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	l.mu.Lock()
	if l.bytesPerSec <= 0 {
		l.mu.Unlock()
		return nil
	}
	now := l.clock.MonoNow()
	l.refillLocked(now)
	l.tokens -= float64(bytes)
	var waitDur time.Duration
	if l.tokens < 0 {
		deficit := -l.tokens
		waitSec := deficit / float64(l.bytesPerSec)
		waitDur = time.Duration(waitSec * float64(time.Second))
		if waitDur <= 0 {
			waitDur = time.Nanosecond
		}
	}
	l.mu.Unlock()

	if waitDur <= 0 {
		return nil
	}

	ch := make(chan struct{})
	timer := l.clock.AfterFunc(waitDur, func() {
		close(ch)
	})
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		timer.Stop()
		l.mu.Lock()
		l.refillLocked(l.clock.MonoNow())
		l.tokens += float64(bytes)
		if l.bytesPerSec > 0 && l.tokens > l.burst {
			l.tokens = l.burst
		}
		l.mu.Unlock()
		return ctx.Err()
	}
}

type shardCoordState struct {
	registered    bool
	checkpointLSN uint64
	pins          map[uint64]uint64 // pinID -> fromLSN
}

// NodeWALCoordinator controls which sealed segments can be removed from a
// node's shared WAL opened with WithPerShardLSN(true).  it checks each shard's
// durable checkpoint and catchup pins so one shard cannot remove records that
// another still needs to restart or catch up.  an unregistered shard keeps
// its segments until it registers or is explicitly forgotten.
type NodeWALCoordinator struct {
	wal    *WAL
	clock  sys.Clock
	logger atomic.Pointer[slog.Logger]
	*nodeAdmission

	reclaimMu sync.Mutex // serializes Reclaim passes

	mu             sync.RWMutex
	nextPinID      uint64
	shards         map[uint32]*shardCoordState
	resetGen       map[uint32]uint64
	hardResetGen   map[uint32]uint64
	forgotten      map[uint32]struct{}
	autoSyncShards map[uint32]struct{}
}

type diskSpaceState struct {
	freeBytes  uint64
	totalBytes uint64
	full       bool
}

type nodeAdmission struct {
	stripes []*WAL
	drain   *DrainLimiter

	// diskMu protects both volume samples so a healthy disk cannot clear
	// the rejection caused by a full disk.
	diskMu             sync.Mutex
	hasWALDisk         bool
	walFreeBytes       uint64
	walTotalBytes      uint64
	walDiskFull        bool
	hasDataDisk        bool
	dataFreeBytes      uint64
	dataTotalBytes     uint64
	dataDiskFull       bool
	diskState          atomic.Pointer[diskSpaceState]
	minFreeDiskBytes   atomic.Uint64
	rejectUsedPct      atomic.Int32
	recoverUsedPct     atomic.Int32
	maxWALPendingBytes atomic.Int64
}

// NewNodeWALCoordinator creates a coordinator around shared WAL w.
func NewNodeWALCoordinator(w *WAL, clock sys.Clock) *NodeWALCoordinator {
	if clock == nil {
		if w != nil && w.clock != nil {
			clock = w.clock
		} else {
			clock = sys.NewRealClock()
		}
	}
	forgotten := make(map[uint32]struct{})
	if w != nil {
		for _, sid := range w.ForgottenShards() {
			forgotten[sid] = struct{}{}
		}
	}
	c := &NodeWALCoordinator{
		wal:            w,
		clock:          clock,
		nodeAdmission:  &nodeAdmission{drain: NewDrainLimiter(DefaultDrainBytesPerSec, clock)},
		shards:         make(map[uint32]*shardCoordState),
		resetGen:       make(map[uint32]uint64),
		hardResetGen:   make(map[uint32]uint64),
		forgotten:      forgotten,
		autoSyncShards: make(map[uint32]struct{}),
	}
	if w != nil && w.logger != nil {
		c.logger.Store(w.logger)
	}
	c.rejectUsedPct.Store(defaultDiskRejectUsedPct)
	c.recoverUsedPct.Store(defaultDiskRecoverUsedPct)
	return c
}

// ShareNodeAdmission gives all WAL stripes on one volume a single pending
// byte limit, disk state and drain rate.  call once before configuring or
// publishing the coordinators because reads do not lock the stripe list.
func ShareNodeAdmission(coords []*NodeWALCoordinator) {
	if len(coords) < 2 {
		return
	}
	var shared *nodeAdmission
	for _, c := range coords {
		if c != nil && c.nodeAdmission != nil {
			shared = c.nodeAdmission
			break
		}
	}
	if shared == nil {
		shared = &nodeAdmission{}
	}
	for _, c := range coords {
		if c == nil {
			continue
		}
		if c.wal != nil && !slices.Contains(shared.stripes, c.wal) {
			shared.stripes = append(shared.stripes, c.wal)
		}
		c.nodeAdmission = shared
	}
}

// SetLogger overrides the logger used by NodeWALCoordinator (nil falls back to
// slog.Default()).
func (c *NodeWALCoordinator) SetLogger(l *slog.Logger) {
	c.logger.Store(l)
}

func (c *NodeWALCoordinator) log() *slog.Logger {
	return defaultLogger(c.logger.Load())
}

// WAL returns the underlying shared *WAL.
func (c *NodeWALCoordinator) WAL() *WAL {
	return c.wal
}

// DrainLimiter returns the node-wide drain bandwidth limiter.
func (c *NodeWALCoordinator) DrainLimiter() *DrainLimiter {
	return c.drain
}

// SetDrainRate updates the node-wide drain limiter rate in bytes per second.
func (c *NodeWALCoordinator) SetDrainRate(bytesPerSec int64) {
	c.drain.SetRate(bytesPerSec)
}

func (c *NodeWALCoordinator) getOrCreateShardLocked(shardID uint32) *shardCoordState {
	st, ok := c.shards[shardID]
	if !ok {
		st = &shardCoordState{}
		c.shards[shardID] = st
	}
	return st
}

// RegisterShard registers shardID as actively mounted on this node. If
// shardID was previously forgotten, its forgotten marker is durably cleared in
// the underlying WAL as well.
func (c *NodeWALCoordinator) RegisterShard(shardID uint32) {
	c.mu.Lock()
	c.resetGen[shardID]++
	gen := c.resetGen[shardID]
	_, wasForgotten := c.forgotten[shardID]
	delete(c.forgotten, shardID)
	st := c.getOrCreateShardLocked(shardID)
	st.registered = true
	w := c.wal
	c.mu.Unlock()

	if w != nil && (wasForgotten || w.IsShardForgotten(shardID)) {
		if err := w.unforgetShardGuarded(shardID, func() bool {
			c.mu.RLock()
			defer c.mu.RUnlock()
			return c.resetGen[shardID] == gen
		}); err != nil {
			c.log().Warn("wal: failed to unforget shard", "shard_id", shardID, "err", err)
		}
	}
}

// UnregisterShard marks shardID as no longer mounted on this node. Unless
// ForgetShard is also called, any retained WAL segments containing spans for
// shardID remain pinned so unmounted shard history is never truncated.
func (c *NodeWALCoordinator) UnregisterShard(shardID uint32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.resetGen[shardID]++
	delete(c.autoSyncShards, shardID)
	if st, ok := c.shards[shardID]; ok {
		st.registered = false
		st.checkpointLSN = 0
		if len(st.pins) == 0 {
			delete(c.shards, shardID)
		}
	}
}

// ForgetShard explicitly marks shardID as decommissioned and durably persists
// that marker in the underlying WAL's checkpoint file so its spans in older
// sealed WAL segments no longer block segment reclamation across restarts.
// Calling RegisterShard later clears the forgotten marker.
func (c *NodeWALCoordinator) ForgetShard(shardID uint32) {
	c.mu.Lock()
	c.resetGen[shardID]++
	gen := c.resetGen[shardID]
	delete(c.autoSyncShards, shardID)
	if st, ok := c.shards[shardID]; ok {
		st.registered = false
		st.checkpointLSN = 0
		if len(st.pins) == 0 {
			delete(c.shards, shardID)
		}
	}
	c.forgotten[shardID] = struct{}{}
	w := c.wal
	c.mu.Unlock()

	if w != nil {
		if err := w.forgetShardGuarded(shardID, func() bool {
			c.mu.RLock()
			defer c.mu.RUnlock()
			return c.resetGen[shardID] == gen
		}); err != nil {
			c.log().Warn("wal: failed to forget shard", "shard_id", shardID, "err", err)
		}
	}
}

// UnforgetShard protects the shard's WAL segments before
// registration.  otherwise reclaim can delete the new RecShardReset record
// while the snapshot still has an install marker.
func (c *NodeWALCoordinator) UnforgetShard(shardID uint32) {
	c.mu.Lock()
	c.resetGen[shardID]++
	gen := c.resetGen[shardID]
	_, wasForgotten := c.forgotten[shardID]
	delete(c.forgotten, shardID)
	w := c.wal
	c.mu.Unlock()

	if w != nil && (wasForgotten || w.IsShardForgotten(shardID)) {
		if err := w.unforgetShardGuarded(shardID, func() bool {
			c.mu.RLock()
			defer c.mu.RUnlock()
			return c.resetGen[shardID] == gen
		}); err != nil {
			c.log().Warn("wal: failed to unforget shard", "shard_id", shardID, "err", err)
		}
	}
}

// ShardResetGen returns the current coordinator reset generation for shardID,
// incremented whenever the shard's registration or checkpoint baseline changes.
func (c *NodeWALCoordinator) ShardResetGen(shardID uint32) uint64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.resetGen[shardID]
}

// ShardHardResetGen returns the generation incremented only by
// ResetShardCheckpoint (history-discarding resets), excluding
// ClampShardCheckpoint truncations that preserve the committed prefix.
func (c *NodeWALCoordinator) ShardHardResetGen(shardID uint32) uint64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.hardResetGen[shardID]
}

// UpdateCheckpoint records shardID's lowest unflushed WAL LSN (or durableLSN+1
// when fully flushed). Only advances the checkpoint; use ResetShardCheckpoint
// when a shard resets its baseline.
func (c *NodeWALCoordinator) UpdateCheckpoint(shardID uint32, checkpointLSN uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.getOrCreateShardLocked(shardID)
	if checkpointLSN > st.checkpointLSN {
		st.checkpointLSN = checkpointLSN
	}
}

// UpdateCheckpointGuarded advances shardID's checkpoint LSN only if its
// coordinator reset generation still matches expectedResetGen. Returns true
// when the generation matched.
func (c *NodeWALCoordinator) UpdateCheckpointGuarded(shardID uint32, checkpointLSN, expectedResetGen uint64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.resetGen[shardID] != expectedResetGen {
		return false
	}
	st := c.getOrCreateShardLocked(shardID)
	if checkpointLSN > st.checkpointLSN {
		st.checkpointLSN = checkpointLSN
	}
	return true
}

// ResetShardCheckpoint sets shardID's checkpoint LSN directly (allowing it to
// decrease after a cold snapshot install or deposition reset).
func (c *NodeWALCoordinator) ResetShardCheckpoint(shardID uint32, checkpointLSN uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.resetGen[shardID]++
	c.hardResetGen[shardID]++
	st := c.getOrCreateShardLocked(shardID)
	st.checkpointLSN = checkpointLSN
}

// ClampShardCheckpoint lowers shardID's checkpoint LSN to at most
// maxCheckpointLSN and increments its reset generation so concurrent Reclaim
// passes discard pre-truncation snapshots. Unlike ResetShardCheckpoint, it
// never raises checkpointLSN past unflushed records.
func (c *NodeWALCoordinator) ClampShardCheckpoint(shardID uint32, maxCheckpointLSN uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.resetGen[shardID]++
	if st, ok := c.shards[shardID]; ok && st.checkpointLSN > maxCheckpointLSN {
		st.checkpointLSN = maxCheckpointLSN
	}
}

// PinShard pins WAL retention for shardID starting at fromLSN until the
// returned idempotent unpin function is called. Multiple concurrent pins on the
// same shard retain the minimum fromLSN across all active pins.
func (c *NodeWALCoordinator) PinShard(shardID uint32, fromLSN uint64) (unpin func()) {
	c.mu.Lock()
	c.nextPinID++
	pinID := c.nextPinID
	st := c.getOrCreateShardLocked(shardID)
	if st.pins == nil {
		st.pins = make(map[uint64]uint64)
	}
	st.pins[pinID] = fromLSN
	c.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			if s, ok := c.shards[shardID]; ok {
				delete(s.pins, pinID)
				if !s.registered && len(s.pins) == 0 {
					delete(c.shards, shardID)
				}
			}
			c.mu.Unlock()
		})
	}
}

// EffectiveSafeLSN returns the effective reclaimable LSN floor for shardID
// (min(checkpointLSN, minPinLSN)) and whether shardID is registered.
func (c *NodeWALCoordinator) EffectiveSafeLSN(shardID uint32) (uint64, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	st, ok := c.shards[shardID]
	if !ok || !st.registered {
		return 0, false
	}
	return effectiveSafeLSNLocked(st), true
}

func minPinLSNLocked(st *shardCoordState) (uint64, bool) {
	if st == nil || len(st.pins) == 0 {
		return 0, false
	}
	minPin := uint64(math.MaxUint64)
	for _, pinLSN := range st.pins {
		if pinLSN < minPin {
			minPin = pinLSN
		}
	}
	return minPin, true
}

func effectiveSafeLSNLocked(st *shardCoordState) uint64 {
	safe := st.checkpointLSN
	if minPin, ok := minPinLSNLocked(st); ok && minPin < safe {
		safe = minPin
	}
	return safe
}

// Reclaim computes each registered shard's effective safe LSN
// (min(checkpointLSN, minPinLSN)), persists wal.ckpt via
// WAL.WriteCheckpointsGuarded, and reclaims eligible sealed segments while
// retaining keepReplayBytes.
//
// Any shard present in a sealed segment's ShardSpan that is neither registered
// nor forgotten via ForgetShard keeps that segment pinned. Concurrent shard
// lifecycle changes (RegisterShard, UnregisterShard, ForgetShard,
// ResetShardCheckpoint, AppendShardReset) or newly acquired pins are re-checked
// live under the WAL checkpoint lock and during segment reclamation so a stale
// snapshot never persists a pre-reset checkpoint or deletes segments for a
// concurrently re-mounted or reset shard.
func (c *NodeWALCoordinator) Reclaim(keepReplayBytes int64) (int, error) {
	return c.checkpoint(keepReplayBytes, true)
}

// PersistCheckpoints updates wal.ckpt without deleting segments.  a node
// preparing to restart can still need the records for follower catchup.
func (c *NodeWALCoordinator) PersistCheckpoints() error {
	_, err := c.checkpoint(0, false)
	return err
}

func (c *NodeWALCoordinator) checkpoint(keepReplayBytes int64, reclaim bool) (int, error) {
	c.reclaimMu.Lock()
	defer c.reclaimMu.Unlock()

	type shardSnap struct {
		safe uint64
		gen  uint64
	}

	// Snapshot per-shard WAL reset generations and durable forgotten shards
	// before reading coordinator checkpoints so any concurrent AppendShardReset
	// invalidates this pass's checkpoint write even if it races after c.mu.RUnlock.
	walResetGens := c.wal.ShardResetGens()
	walForgottenList := c.wal.ForgottenShards()

	c.mu.RLock()
	snaps := make(map[uint32]shardSnap, len(c.shards))
	ckptsToWrite := make(map[uint32]uint64, len(c.shards))
	for sid, st := range c.shards {
		if !st.registered {
			continue
		}
		safe := effectiveSafeLSNLocked(st)
		snaps[sid] = shardSnap{
			safe: safe,
			gen:  c.resetGen[sid],
		}
		if safe > 0 {
			ckptsToWrite[sid] = safe
		}
	}
	forgottenGens := make(map[uint32]uint64, len(c.forgotten)+len(walForgottenList))
	for sid := range c.forgotten {
		forgottenGens[sid] = c.resetGen[sid]
	}
	var walForgotten map[uint32]struct{}
	if len(walForgottenList) > 0 {
		walForgotten = make(map[uint32]struct{}, len(walForgottenList))
		for _, sid := range walForgottenList {
			if st, ok := c.shards[sid]; ok && st.registered {
				continue
			}
			walForgotten[sid] = struct{}{}
			if _, exists := forgottenGens[sid]; !exists {
				forgottenGens[sid] = c.resetGen[sid]
			}
		}
	}
	c.mu.RUnlock()

	if len(ckptsToWrite) > 0 {
		if err := c.wal.WriteCheckpointsGuarded(ckptsToWrite, walResetGens, func(shardID uint32, lsn uint64) (uint64, bool) {
			c.mu.RLock()
			defer c.mu.RUnlock()

			sn, ok := snaps[shardID]
			if !ok || c.resetGen[shardID] != sn.gen {
				return 0, false
			}
			st, ok := c.shards[shardID]
			if !ok || !st.registered {
				return 0, false
			}
			safe := min(lsn, effectiveSafeLSNLocked(st))
			if safe == 0 {
				return 0, false
			}
			return safe, true
		}); err != nil {
			return 0, err
		}
	}

	if !reclaim {
		return 0, nil
	}
	return c.wal.ReclaimGuarded(func(shardID uint32) uint64 {
		c.mu.RLock()
		defer c.mu.RUnlock()

		st, ok := c.shards[shardID]
		if _, isForgotten := c.forgotten[shardID]; isForgotten {
			if snapGen, wasForgotten := forgottenGens[shardID]; wasForgotten && c.resetGen[shardID] == snapGen {
				if minPin, pinned := minPinLSNLocked(st); pinned {
					return minPin
				}
				return math.MaxUint64
			}
			// Lifecycle changed after snapshot; keep pinned for this pass.
			return 0
		}

		if !ok || !st.registered {
			if _, walForg := walForgotten[shardID]; walForg {
				if snapGen, wasForgotten := forgottenGens[shardID]; wasForgotten && c.resetGen[shardID] == snapGen {
					if minPin, pinned := minPinLSNLocked(st); pinned {
						return minPin
					}
					return math.MaxUint64
				}
			}
			// Unregistered (unmounted) shard: never truncate its WAL segments.
			return 0
		}

		sn, hadSnap := snaps[shardID]
		if !hadSnap || c.resetGen[shardID] != sn.gen {
			// Shard was concurrently registered, re-registered, or reset; keep
			// pinned rather than trusting a stale pre-change snapshot.
			return 0
		}
		return min(sn.safe, effectiveSafeLSNLocked(st))
	}, keepReplayBytes, walResetGens)
}

// SetShardAutoSync marks or clears shardID as operating in RF=1 degraded
// auto-sync mode where writes force immediate group-commit Fdatasync.
func (c *NodeWALCoordinator) SetShardAutoSync(shardID uint32, enabled bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if enabled {
		c.autoSyncShards[shardID] = struct{}{}
	} else {
		delete(c.autoSyncShards, shardID)
	}
}

// IsAutoSync reports whether shardID is currently in RF=1 auto-sync mode.
func (c *NodeWALCoordinator) IsAutoSync(shardID uint32) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	_, ok := c.autoSyncShards[shardID]
	return ok
}

// AutoSyncCount returns the number of shards currently in RF=1 auto-sync mode.
func (c *NodeWALCoordinator) AutoSyncCount() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.autoSyncShards)
}

// EffectiveWALDelay returns 0 when shardID is in auto-sync mode, or the
// underlying WAL's configured T_wal delay otherwise.
func (c *NodeWALCoordinator) EffectiveWALDelay(shardID uint32) time.Duration {
	if c.IsAutoSync(shardID) {
		return 0
	}
	if c.wal == nil {
		return 0
	}
	return c.wal.WALDelay()
}

// Close closes the underlying shared *WAL.
func (c *NodeWALCoordinator) Close() error {
	if c.wal == nil {
		return nil
	}
	return c.wal.Close()
}

func normalizeDiskUsedPct(rejectUsedPct, recoverUsedPct int) (int, int) {
	if rejectUsedPct <= 0 || rejectUsedPct >= 100 {
		rejectUsedPct = defaultDiskRejectUsedPct
	} else if rejectUsedPct < 2 {
		rejectUsedPct = 2
	}
	if recoverUsedPct <= 0 || recoverUsedPct >= rejectUsedPct {
		recoverUsedPct = max(1, rejectUsedPct-5)
	}
	return rejectUsedPct, recoverUsedPct
}

// mul64LE reports whether a*b <= c*d using exact 128-bit unsigned products.
func mul64LE(a, b, c, d uint64) bool {
	ahi, alo := bits.Mul64(a, b)
	chi, clo := bits.Mul64(c, d)
	return ahi < chi || (ahi == chi && alo <= clo)
}

// mul64GE reports whether a*b >= c*d using exact 128-bit unsigned products.
func mul64GE(a, b, c, d uint64) bool {
	ahi, alo := bits.Mul64(a, b)
	chi, clo := bits.Mul64(c, d)
	return ahi > chi || (ahi == chi && alo >= clo)
}

// evalDiskFull evaluates one volume's disk-full hysteresis state against the
// configured byte floor and used-percentage limits. When totalBytes >= 20, the
// effective byte floor is capped at 5% of totalBytes so small volumes are not
// wedged by a large default byte floor, and the 1.5x recovery floor is clamped
// to at most the midpoint between the floor and totalBytes so recovery remains
// reachable without emptying the volume.
func evalDiskFull(wasFull bool, freeBytes, totalBytes, minFree uint64, rejectPct, recoverPct int) bool {
	effMinFree := minFree
	if effMinFree > 0 && totalBytes >= 20 {
		if capBytes := totalBytes / 20; effMinFree > capBytes {
			effMinFree = capBytes
		}
	}

	pctTripped := totalBytes > 0 && mul64LE(freeBytes, 100, totalBytes, uint64(100-rejectPct))
	bytesTripped := effMinFree > 0 && freeBytes < effMinFree
	tripped := pctTripped || bytesTripped
	if !wasFull {
		return tripped
	}

	pctRecovered := totalBytes == 0 || mul64GE(freeBytes, 100, totalBytes, uint64(100-recoverPct))
	bytesRecovered := true
	if effMinFree > 0 {
		recoverMinFree := effMinFree
		if half := effMinFree / 2; recoverMinFree > math.MaxUint64-half {
			recoverMinFree = math.MaxUint64
		} else {
			recoverMinFree += half
		}
		if totalBytes > 0 && effMinFree < totalBytes {
			maxRecover := effMinFree + (totalBytes-effMinFree)/2
			if recoverMinFree > maxRecover {
				recoverMinFree = maxRecover
			}
		} else if totalBytes > 0 && effMinFree == totalBytes && recoverMinFree > totalBytes {
			recoverMinFree = totalBytes
		}
		bytesRecovered = freeBytes >= recoverMinFree
	}
	return tripped || !pctRecovered || !bytesRecovered
}

// dataVolumeMoreConstrainedLocked reports whether the data volume should be
// surfaced as the more-constrained volume in DiskSpaceSnapshot.
func (c *NodeWALCoordinator) dataVolumeMoreConstrainedLocked() bool {
	if !c.hasDataDisk {
		return false
	}
	if !c.hasWALDisk {
		return true
	}
	if c.dataDiskFull != c.walDiskFull {
		return c.dataDiskFull
	}
	if c.dataTotalBytes > 0 && c.walTotalBytes > 0 {
		dhi, dlo := bits.Mul64(c.dataFreeBytes, c.walTotalBytes)
		whi, wlo := bits.Mul64(c.walFreeBytes, c.dataTotalBytes)
		if dhi != whi || dlo != wlo {
			return dhi < whi || (dhi == whi && dlo < wlo)
		}
	}
	return c.dataFreeBytes < c.walFreeBytes
}

func (c *NodeWALCoordinator) loadDiskState() diskSpaceState {
	if s := c.diskState.Load(); s != nil {
		return *s
	}
	return diskSpaceState{}
}

func (c *NodeWALCoordinator) publishDiskStateLocked() bool {
	combined := c.walDiskFull || c.dataDiskFull
	var snapFree, snapTotal uint64
	if c.dataVolumeMoreConstrainedLocked() {
		snapFree = c.dataFreeBytes
		snapTotal = c.dataTotalBytes
	} else if c.hasWALDisk {
		snapFree = c.walFreeBytes
		snapTotal = c.walTotalBytes
	}
	c.diskState.Store(&diskSpaceState{
		freeBytes:  snapFree,
		totalBytes: snapTotal,
		full:       combined,
	})
	return combined
}

// SetDiskSpaceLimits configures the disk-full admission thresholds. Out-of-range
// rejectUsedPct values (<= 0 or >= 100) default to 90, rejectUsedPct == 1 is
// clamped to 2 to preserve strict hysteresis, and invalid recoverUsedPct values
// default to max(1, rejectUsedPct-5).
func (c *NodeWALCoordinator) SetDiskSpaceLimits(minFreeBytes uint64, rejectUsedPct, recoverUsedPct int) {
	rejectUsedPct, recoverUsedPct = normalizeDiskUsedPct(rejectUsedPct, recoverUsedPct)
	c.diskMu.Lock()
	defer c.diskMu.Unlock()
	c.minFreeDiskBytes.Store(minFreeBytes)
	c.rejectUsedPct.Store(int32(rejectUsedPct))
	c.recoverUsedPct.Store(int32(recoverUsedPct))
	if c.hasWALDisk {
		c.walDiskFull = evalDiskFull(c.walDiskFull, c.walFreeBytes, c.walTotalBytes, minFreeBytes, rejectUsedPct, recoverUsedPct)
	}
	if c.hasDataDisk {
		c.dataDiskFull = evalDiskFull(c.dataDiskFull, c.dataFreeBytes, c.dataTotalBytes, minFreeBytes, rejectUsedPct, recoverUsedPct)
	}
	if c.hasWALDisk || c.hasDataDisk {
		c.publishDiskStateLocked()
	}
}

// SetMaxWALPendingBytes configures the admission cap on buffered, unflushed WAL
// bytes (0 disables the cap).
func (c *NodeWALCoordinator) SetMaxWALPendingBytes(maxBytes int64) {
	if maxBytes < 0 {
		maxBytes = 0
	}
	c.maxWALPendingBytes.Store(maxBytes)
}

// DiskFull reports whether the coordinator's disk-full admission latch is
// currently tripped. Lock-free for hot write paths.
func (c *NodeWALCoordinator) DiskFull() bool {
	return c.loadDiskState().full
}

// DiskNearlyExhausted reports whether less than a tenth of the space that the
// used-percentage limit keeps free is left. A write that DiskFull does not
// block must stop here, else it can fill the disk and halt the WAL.
func (c *NodeWALCoordinator) DiskNearlyExhausted() bool {
	return c.diskFreeBelow(1)
}

// DiskBelowReopenReserve reports whether less than half of the space that the
// used-percentage limit keeps free is left. A queue group that a full disk
// stopped writes when it opens, so it needs more headroom than drain ops do.
func (c *NodeWALCoordinator) DiskBelowReopenReserve() bool {
	return c.diskFreeBelow(5)
}

// diskFreeBelow compares the most-constrained volume's free space against
// tenths/10 of the reserve space configured by rejectUsedPct.
func (c *NodeWALCoordinator) diskFreeBelow(tenths int) bool {
	rejectPct, _ := normalizeDiskUsedPct(int(c.rejectUsedPct.Load()), int(c.recoverUsedPct.Load()))
	ds := c.loadDiskState()
	return ds.totalBytes > 0 && !mul64GE(ds.freeBytes, 1000, ds.totalBytes, uint64((100-rejectPct)*tenths))
}

// MaxWALPendingBytes returns the configured WAL pending-bytes admission cap
// (0 = disabled). Lock-free.
func (c *NodeWALCoordinator) MaxWALPendingBytes() int64 {
	return c.maxWALPendingBytes.Load()
}

// WALPendingBytes samples each stripe without taking its lock.  a flush
// on another stripe can finish while the samples are collected.
func (c *NodeWALCoordinator) WALPendingBytes() int64 {
	if c.nodeAdmission == nil || len(c.stripes) == 0 {
		if c.wal == nil {
			return 0
		}
		return c.wal.PendingBytes()
	}
	var total int64
	for _, w := range c.stripes {
		total += w.PendingBytes()
	}
	return total
}

// DiskSpaceSnapshot returns the most-constrained volume's free bytes, total
// bytes, and the combined disk-full latch state across WAL and data volumes.
// Lock-free.
func (c *NodeWALCoordinator) DiskSpaceSnapshot() (freeBytes, totalBytes uint64, diskFull bool) {
	ds := c.loadDiskState()
	return ds.freeBytes, ds.totalBytes, ds.full
}

// VolumeDiskSpace is a point-in-time snapshot of one volume's observed disk
// space and independent disk-full admission hysteresis state.
type VolumeDiskSpace struct {
	FreeBytes  uint64
	TotalBytes uint64
	DiskFull   bool
	Known      bool
}

// DataDiskSpaceSnapshot returns the data volume's most recently observed free
// bytes, total bytes, and independent disk-full latch state.
func (c *NodeWALCoordinator) DataDiskSpaceSnapshot() (freeBytes, totalBytes uint64, diskFull bool) {
	c.diskMu.Lock()
	defer c.diskMu.Unlock()
	return c.dataFreeBytes, c.dataTotalBytes, c.dataDiskFull
}

// DiskSpaceByVolume returns independent disk-space and disk-full snapshots for
// the WAL volume and the data volume.
func (c *NodeWALCoordinator) DiskSpaceByVolume() (walVol, dataVol VolumeDiskSpace) {
	c.diskMu.Lock()
	defer c.diskMu.Unlock()
	walVol = VolumeDiskSpace{
		FreeBytes:  c.walFreeBytes,
		TotalBytes: c.walTotalBytes,
		DiskFull:   c.walDiskFull,
		Known:      c.hasWALDisk,
	}
	dataVol = VolumeDiskSpace{
		FreeBytes:  c.dataFreeBytes,
		TotalBytes: c.dataTotalBytes,
		DiskFull:   c.dataDiskFull,
		Known:      c.hasDataDisk,
	}
	return walVol, dataVol
}

// UpdateDiskSpace records a new WAL volume disk space sample, updates the WAL
// volume's hysteresis state, and recomputes the combined disk-full latch and
// most-constrained volume snapshot.
func (c *NodeWALCoordinator) UpdateDiskSpace(freeBytes, totalBytes uint64) bool {
	c.diskMu.Lock()
	defer c.diskMu.Unlock()

	minFree := c.minFreeDiskBytes.Load()
	rejectPct, recoverPct := normalizeDiskUsedPct(int(c.rejectUsedPct.Load()), int(c.recoverUsedPct.Load()))

	c.hasWALDisk = true
	c.walFreeBytes = freeBytes
	c.walTotalBytes = totalBytes
	c.walDiskFull = evalDiskFull(c.walDiskFull, freeBytes, totalBytes, minFree, rejectPct, recoverPct)
	return c.publishDiskStateLocked()
}

// UpdateDataDiskSpace records a new data volume disk space sample, updates the
// data volume's independent hysteresis state, and recomputes the combined
// disk-full latch and most-constrained volume snapshot.
func (c *NodeWALCoordinator) UpdateDataDiskSpace(freeBytes, totalBytes uint64) bool {
	c.diskMu.Lock()
	defer c.diskMu.Unlock()

	minFree := c.minFreeDiskBytes.Load()
	rejectPct, recoverPct := normalizeDiskUsedPct(int(c.rejectUsedPct.Load()), int(c.recoverUsedPct.Load()))

	c.hasDataDisk = true
	c.dataFreeBytes = freeBytes
	c.dataTotalBytes = totalBytes
	c.dataDiskFull = evalDiskFull(c.dataDiskFull, freeBytes, totalBytes, minFree, rejectPct, recoverPct)
	return c.publishDiskStateLocked()
}

// RefreshDiskSpace probes the underlying WAL's backing FileStore for disk space
// and feeds the sample into UpdateDiskSpace. If the backing FileStore does not
// report disk space (e.g., unlimited SimFS), it returns ok=false without
// altering the disk-full latch.
func (c *NodeWALCoordinator) RefreshDiskSpace() (freeBytes, totalBytes uint64, diskFull bool, ok bool) {
	if c.wal == nil {
		return 0, 0, c.DiskFull(), false
	}
	free, total, ok := c.wal.DiskSpace()
	if !ok {
		return 0, 0, c.DiskFull(), false
	}
	full := c.UpdateDiskSpace(free, total)
	return free, total, full, true
}
