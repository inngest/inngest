package cluster

import (
	"context"
	"log/slog"
	"math"
	"sync"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/storemetrics"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/inngest/inngest/pkg/telemetry/metrics"
)

const (
	defaultTailMaxBytes   = 128 << 20 // 128 MiB
	defaultTailMaxRecords = 65536
	defaultSubBufSize     = 1024
	tailRecordOverhead    = 64
	maxPendingReorder     = 4096
)

// TailStats summarizes current occupancy and lifetime eviction counters for a
// shard replication Tail.
type TailStats struct {
	Records               int
	Bytes                 int
	MinLSN                uint64
	MaxLSN                uint64
	Subscribers           int
	EvictedRecords        uint64
	EvictedBytes          uint64
	OverflowedSubscribers uint64
}

type tailSubscriber struct {
	id          uint64
	snapLSN     uint64
	ch          chan wal.Record
	maxBytes    int64
	queuedBytes atomic.Int64
	overflowed  bool
	closed      bool
}

// Tail keeps a bounded window of recent WAL records in memory for one shard,
// in shard LSN order.  primaries use it for replication and live catchup so
// they can send recent writes without reading or pinning a shared WAL segment.
// a follower that falls behind this window needs catchup to recover the
// missing records.
type Tail struct {
	mu                 sync.Mutex
	maxBytes           int
	subscriberMaxBytes int64
	maxRecords         int

	// Circular buffer storage.
	ring         []wal.Record
	ringCumStart []uint64
	totalEncoded uint64
	head         int
	count        int
	bytes        int

	// Out-of-order reorder buffer for concurrent writers arriving slightly
	// ahead of maxLSN+1.
	pending map[uint64]wal.Record

	// Contiguous LSN / PrefixHash watermark metadata.
	baseTerm       uint64
	baseLSN        uint64
	basePrefixHash uint64
	minLSN         uint64
	maxLSN         uint64
	headTerm       uint64
	headPrefixHash uint64

	// Live catchup subscribers keyed by subscriber ID.
	nextSubID   uint64
	subscribers map[uint64]*tailSubscriber
	overflowed  map[uint64]bool

	// Optional shard metadata for structured overflow logs and metrics.
	shardID   uint32
	shardKind string
	logger    *slog.Logger

	// Telemetry counters.
	evictedRecords        uint64
	evictedBytes          uint64
	overflowedSubscribers uint64
}

type tailOverflowEvent struct {
	subID       uint64
	snapLSN     uint64
	maxLSN      uint64
	queuedBytes int64
	maxBytes    int64
}

// SetShardMeta binds shard identity metadata used when emitting tail overflow
// warnings and telemetry counters.
func (t *Tail) SetShardMeta(shardID uint32, kind ShardKind) {
	t.mu.Lock()
	t.shardID = shardID
	t.shardKind = shardKindNames[shardKindIndex(kind)]
	t.mu.Unlock()
}

// SetLogger injects a *slog.Logger for tail overflow logs (nil falls back to
// slog.Default()).
func (t *Tail) SetLogger(l *slog.Logger) {
	t.mu.Lock()
	t.logger = l
	t.mu.Unlock()
}

// NewTail creates a bounded replication tail ring capped by maxBytes and
// maxRecords. Non-positive limits fall back to safe defaults.
func NewTail(maxBytes int, maxRecords int) *Tail {
	if maxBytes <= 0 {
		maxBytes = defaultTailMaxBytes
	}
	if maxRecords <= 0 {
		maxRecords = defaultTailMaxRecords
	}
	return &Tail{
		maxBytes:           maxBytes,
		subscriberMaxBytes: int64(maxBytes),
		maxRecords:         maxRecords,
		subscribers:        make(map[uint64]*tailSubscriber),
		overflowed:         make(map[uint64]bool),
	}
}

func tailRecordSize(rec wal.Record) int {
	return tailRecordOverhead + len(rec.Payload)
}

func cloneWALRecord(rec wal.Record) wal.Record {
	if len(rec.Payload) == 0 {
		rec.Payload = nil
		return rec
	}
	cp := make([]byte, len(rec.Payload))
	copy(cp, rec.Payload)
	rec.Payload = cp
	return rec
}

// Append adds rec to the bounded ring, evicting oldest entries when either the
// byte or record cap is exceeded, and fans out rec non-blockingly to live
// catchup subscribers whose snapshot LSN is below rec.LSN. Records arriving
// slightly out of LSN order from concurrent writers are buffered and drained in
// strict ascending order without wiping the ring.
func (t *Tail) Append(rec wal.Record) {
	_ = t.AppendAndHead(rec)
}

// AppendAndHead appends rec to the bounded ring and returns the tail's current
// contiguous maxLSN in one lock acquisition.
func (t *Tail) AppendAndHead(rec wal.Record) uint64 {
	if rec.LSN == 0 {
		return t.MaxLSN()
	}
	stored := cloneWALRecord(rec)

	t.mu.Lock()
	var (
		maxLSN    uint64
		overflows []tailOverflowEvent
		shardID   uint32
		shardKind string
		logger    *slog.Logger
	)

	if stored.LSN <= t.maxLSN {
		// Ignore duplicate or older records.
		maxLSN = t.maxLSN
		t.mu.Unlock()
		return maxLSN
	}

	if stored.LSN == t.maxLSN+1 {
		overflows = t.commitRecordLocked(stored, overflows)
		for len(t.pending) > 0 {
			next, ok := t.pending[t.maxLSN+1]
			if !ok {
				break
			}
			delete(t.pending, next.LSN)
			overflows = t.commitRecordLocked(next, overflows)
		}
		maxLSN = t.maxLSN
		if len(overflows) > 0 {
			shardID = t.shardID
			shardKind = t.shardKind
			logger = t.logger
		}
		t.mu.Unlock()
		emitTailOverflows(logger, shardID, shardKind, overflows)
		return maxLSN
	}

	// Out-of-order arrival within the reorder window: buffer until the missing
	// predecessor LSNs arrive so concurrent writers never wipe the ring or drop
	// records.
	if stored.LSN-t.maxLSN <= maxPendingReorder {
		if t.pending == nil {
			t.pending = make(map[uint64]wal.Record)
		}
		t.pending[stored.LSN] = stored
		maxLSN = t.maxLSN
		t.mu.Unlock()
		return maxLSN
	}

	// Discontinuity beyond the reorder window: clear older entries so the tail
	// always contains a strictly contiguous suffix starting at stored.LSN.
	t.clearRingLocked()
	clear(t.pending)
	t.baseLSN = stored.LSN - 1
	t.baseTerm = 0
	t.basePrefixHash = 0
	overflows = t.commitRecordLocked(stored, overflows)
	maxLSN = t.maxLSN
	if len(overflows) > 0 {
		shardID = t.shardID
		shardKind = t.shardKind
		logger = t.logger
	}
	t.mu.Unlock()
	emitTailOverflows(logger, shardID, shardKind, overflows)
	return maxLSN
}

func emitTailOverflows(logger *slog.Logger, shardID uint32, shardKind string, overflows []tailOverflowEvent) {
	if len(overflows) == 0 {
		return
	}
	kind := shardKind
	if kind == "" {
		kind = "unknown"
	}
	logr := defaultLogger(logger)
	for _, ev := range overflows {
		metrics.IncrStatestoreTailSubscriberOverflowsCounter(context.Background(), 1, metrics.CounterOpt{
			PkgName: storemetrics.PkgName,
			Tags: map[string]any{
				"shard_kind": kind,
			},
		})
		logr.Warn("cluster: tail subscriber overflowed",
			"shard_id", shardID,
			"shard_kind", kind,
			"sub_id", ev.subID,
			"snap_lsn", ev.snapLSN,
			"max_lsn", ev.maxLSN,
			"queued_bytes", ev.queuedBytes,
			"max_bytes", ev.maxBytes,
		)
	}
}

func (t *Tail) commitRecordLocked(stored wal.Record, overflows []tailOverflowEvent) []tailOverflowEvent {
	t.pushLocked(stored)
	t.maxLSN = stored.LSN
	t.headTerm = stored.Term
	t.headPrefixHash = stored.PrefixHash
	if t.count == 1 {
		t.minLSN = stored.LSN
	}
	t.evictLocked()

	// Non-blocking delivery to live catchup subscribers. If a slow subscriber
	// fills its record buffer or exceeds its queued byte budget, mark it
	// overflowed and close its channel immediately so primary writes never
	// block and large payloads cannot retain unbounded memory.
	recBytes := int64(tailRecordSize(stored))
	for id, sub := range t.subscribers {
		if stored.LSN <= sub.snapLSN {
			continue
		}
		if sub.maxBytes > 0 && sub.queuedBytes.Load()+recBytes > sub.maxBytes {
			overflows = append(overflows, t.overflowSubscriberLocked(id, sub))
			continue
		}
		select {
		case sub.ch <- stored:
			sub.queuedBytes.Add(recBytes)
		default:
			overflows = append(overflows, t.overflowSubscriberLocked(id, sub))
		}
	}
	return overflows
}

func (t *Tail) overflowSubscriberLocked(id uint64, sub *tailSubscriber) tailOverflowEvent {
	sub.overflowed = true
	sub.closed = true
	close(sub.ch)
	delete(t.subscribers, id)
	t.overflowed[id] = true
	t.overflowedSubscribers++
	return tailOverflowEvent{
		subID:       id,
		snapLSN:     sub.snapLSN,
		maxLSN:      t.maxLSN,
		queuedBytes: sub.queuedBytes.Load(),
		maxBytes:    sub.maxBytes,
	}
}

func (t *Tail) pushLocked(rec wal.Record) {
	if t.count == len(t.ring) {
		newCap := len(t.ring) * 2
		if newCap == 0 {
			newCap = min(64, t.maxRecords)
			if newCap < 1 {
				newCap = 1
			}
		}
		if newCap > t.maxRecords {
			newCap = t.maxRecords
		}
		if newCap <= len(t.ring) {
			// Ring is already at maxRecords capacity; evict oldest slot first.
			t.popOldestLocked()
		} else {
			grown := make([]wal.Record, newCap)
			grownCum := make([]uint64, newCap)
			for i := range t.count {
				src := (t.head + i) % len(t.ring)
				grown[i] = t.ring[src]
				grownCum[i] = t.ringCumStart[src]
			}
			t.ring = grown
			t.ringCumStart = grownCum
			t.head = 0
		}
	}
	idx := (t.head + t.count) % len(t.ring)
	t.ring[idx] = rec
	t.ringCumStart[idx] = t.totalEncoded
	t.totalEncoded += uint64(len(rec.Payload) + 33)
	t.count++
	t.bytes += tailRecordSize(rec)
}

func (t *Tail) popOldestLocked() {
	if t.count == 0 {
		return
	}
	evicted := t.ring[t.head]
	sz := tailRecordSize(evicted)
	t.ring[t.head] = wal.Record{}
	t.head = (t.head + 1) % len(t.ring)
	t.count--
	t.bytes -= sz
	t.evictedRecords++
	t.evictedBytes += uint64(sz)
	t.baseLSN = evicted.LSN
	t.baseTerm = evicted.Term
	t.basePrefixHash = evicted.PrefixHash
	if t.count > 0 {
		t.minLSN = t.ring[t.head].LSN
	} else {
		t.minLSN = 0
	}
}

func (t *Tail) evictLocked() {
	for t.count > 1 && (t.bytes > t.maxBytes || t.count > t.maxRecords) {
		t.popOldestLocked()
	}
}

func (t *Tail) clearRingLocked() {
	for i := range t.count {
		t.ring[(t.head+i)%len(t.ring)] = wal.Record{}
	}
	t.head = 0
	t.count = 0
	t.bytes = 0
	t.minLSN = 0
}

// Range returns a contiguous slice of records starting at fromLSN whose total
// encoded size fits within maxBytes (always returning at least one record when
// available so large single records still make progress).
//
// It returns ok=false if fromLSN has been evicted (fromLSN < minLSN) or lies
// beyond maxLSN+1. When fromLSN == maxLSN+1 (caller is caught up to head), it
// returns (nil, true).
func (t *Tail) Range(fromLSN uint64, maxBytes int) ([]wal.Record, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if fromLSN == 0 {
		fromLSN = 1
	}

	if t.count == 0 {
		if fromLSN == t.maxLSN+1 {
			return nil, true
		}
		return nil, false
	}

	if fromLSN == t.maxLSN+1 {
		return nil, true
	}
	if fromLSN < t.minLSN || fromLSN > t.maxLSN+1 {
		return nil, false
	}

	startOffset := int(fromLSN - t.minLSN)
	var out []wal.Record
	totalBytes := 0
	for i := startOffset; i < t.count; i++ {
		rec := t.ring[(t.head+i)%len(t.ring)]
		sz := len(rec.Payload) + 33
		if len(out) > 0 && maxBytes > 0 && totalBytes+sz > maxBytes {
			break
		}
		out = append(out, rec)
		totalBytes += sz
	}
	return out, true
}

// PendingInfo returns in O(1) the total approximate encoded byte size of all
// contiguous records starting at fromLSN and the payload length of the record
// at fromLSN. It returns (0, 0, true) when caught up (fromLSN == maxLSN+1) and
// (0, 0, false) when fromLSN has been evicted or lies beyond maxLSN+1.
func (t *Tail) PendingInfo(fromLSN uint64) (pendingBytes int, firstPayloadLen int, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if fromLSN == 0 {
		fromLSN = 1
	}
	if t.count == 0 {
		if fromLSN == t.maxLSN+1 {
			return 0, 0, true
		}
		return 0, 0, false
	}
	if fromLSN == t.maxLSN+1 {
		return 0, 0, true
	}
	if fromLSN < t.minLSN || fromLSN > t.maxLSN+1 {
		return 0, 0, false
	}
	idx := (t.head + int(fromLSN-t.minLSN)) % len(t.ring)
	diff := t.totalEncoded - t.ringCumStart[idx]
	if diff > math.MaxInt {
		diff = math.MaxInt
	}
	return int(diff), len(t.ring[idx].Payload), true
}

// PrevStateFor returns the (prevLSN, prevPrefixHash) immediately preceding lsn
// when available in the tail.
func (t *Tail) PrevStateFor(lsn uint64) (prevLSN uint64, prevPrefixHash uint64, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if lsn <= 1 {
		return 0, 0, true
	}
	wantPrev := lsn - 1
	if wantPrev == t.baseLSN {
		return t.baseLSN, t.basePrefixHash, true
	}
	if t.count > 0 && wantPrev >= t.minLSN && wantPrev <= t.maxLSN {
		idx := (t.head + int(wantPrev-t.minLSN)) % len(t.ring)
		rec := t.ring[idx]
		return rec.LSN, rec.PrefixHash, true
	}
	return 0, 0, false
}

// StateAt returns the (term, prefixHash) recorded at lsn when lsn is either
// the tail's base watermark, retained in the ring buffer, or buffered in the
// reorder map.
func (t *Tail) StateAt(lsn uint64) (term uint64, prefixHash uint64, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if lsn == 0 {
		if t.baseLSN == 0 {
			return t.baseTerm, 0, true
		}
		return 0, 0, false
	}
	if lsn == t.baseLSN {
		if t.basePrefixHash == 0 {
			return 0, 0, false
		}
		return t.baseTerm, t.basePrefixHash, true
	}
	if t.count > 0 && lsn >= t.minLSN && lsn <= t.maxLSN {
		idx := (t.head + int(lsn-t.minLSN)) % len(t.ring)
		rec := t.ring[idx]
		if rec.LSN == lsn && rec.PrefixHash != 0 {
			return rec.Term, rec.PrefixHash, true
		}
	}
	if rec, found := t.pending[lsn]; found && rec.LSN == lsn && rec.PrefixHash != 0 {
		return rec.Term, rec.PrefixHash, true
	}
	return 0, 0, false
}

// MatchesAnchor reports whether the tail's retained history matches the exact
// (lsn, term, prefixHash) anchor at either its base watermark or a ring entry.
func (t *Tail) MatchesAnchor(lsn, term, prefixHash uint64) bool {
	t.mu.Lock()
	defer t.mu.Unlock()

	if lsn == 0 {
		return term == 0 && prefixHash == 0 && t.baseLSN == 0
	}
	if lsn == t.baseLSN {
		return t.basePrefixHash != 0 && t.basePrefixHash == prefixHash && (t.baseTerm == 0 || t.baseTerm == term)
	}
	if t.count > 0 && lsn >= t.minLSN && lsn <= t.maxLSN {
		idx := (t.head + int(lsn-t.minLSN)) % len(t.ring)
		rec := t.ring[idx]
		return rec.LSN == lsn && rec.Term == term && rec.PrefixHash != 0 && rec.PrefixHash == prefixHash
	}
	return false
}

// Subscribe atomically captures the current head LSN as snapLSN and registers a
// non-blocking live subscriber channel that receives every subsequent Append
// with LSN > snapLSN.
func (t *Tail) Subscribe(fromLSN uint64, bufSize int) (subID uint64, ch <-chan wal.Record, snapLSN uint64, unsubscribe func()) {
	subID, ch, snapLSN, _, _, unsubscribe = t.SubscribeWithState(fromLSN, bufSize)
	return subID, ch, snapLSN, unsubscribe
}

// SubscribeWithState atomically captures the current head (snapLSN, snapTerm,
// snapPrefixHash) under lock and registers a non-blocking live subscriber
// channel receiving every subsequent Append with LSN > snapLSN.
func (t *Tail) SubscribeWithState(
	_ uint64,
	bufSize int,
) (subID uint64, ch <-chan wal.Record, snapLSN uint64, snapTerm uint64, snapPrefixHash uint64, unsubscribe func()) {
	if bufSize <= 0 {
		bufSize = defaultSubBufSize
	}

	t.mu.Lock()
	t.nextSubID++
	subID = t.nextSubID
	snapLSN = t.maxLSN
	snapTerm = t.headTerm
	snapPrefixHash = t.headPrefixHash

	sub := &tailSubscriber{
		id:       subID,
		snapLSN:  snapLSN,
		ch:       make(chan wal.Record, bufSize),
		maxBytes: t.subscriberMaxBytes,
	}
	t.subscribers[subID] = sub
	t.mu.Unlock()

	var once sync.Once
	unsubscribe = func() {
		once.Do(func() {
			t.mu.Lock()
			if s, ok := t.subscribers[subID]; ok {
				delete(t.subscribers, subID)
				if !s.closed {
					s.closed = true
					close(s.ch)
				}
			}
			delete(t.overflowed, subID)
			t.mu.Unlock()
		})
	}
	return subID, sub.ch, snapLSN, snapTerm, snapPrefixHash, unsubscribe
}

// AckSubscriberRecord releases the queued byte accounting for one record read
// from subID's subscription channel.
func (t *Tail) AckSubscriberRecord(subID uint64, rec wal.Record) {
	t.ackSubscriberBytes(subID, int64(tailRecordSize(rec)))
}

// AckSubscriberRecords releases the queued byte accounting for a batch of
// records read from subID's subscription channel.
func (t *Tail) AckSubscriberRecords(subID uint64, recs []wal.Record) {
	if len(recs) == 0 {
		return
	}
	var total int64
	for i := range recs {
		total += int64(tailRecordSize(recs[i]))
	}
	t.ackSubscriberBytes(subID, total)
}

func (t *Tail) ackSubscriberBytes(subID uint64, n int64) {
	if n <= 0 {
		return
	}
	t.mu.Lock()
	sub := t.subscribers[subID]
	t.mu.Unlock()
	if sub == nil {
		return
	}
	for {
		cur := sub.queuedBytes.Load()
		next := cur - n
		if next < 0 {
			next = 0
		}
		if sub.queuedBytes.CompareAndSwap(cur, next) {
			return
		}
	}
}

// DetachSubscriber removes subID from active fan-out and closes its channel
// without clearing any prior overflow status recorded in t.overflowed. Calling
// the unsubscribe closure returned by Subscribe later remains safe and
// idempotent and cleans up the overflow map entry.
func (t *Tail) DetachSubscriber(subID uint64) {
	t.mu.Lock()
	if s, ok := t.subscribers[subID]; ok {
		delete(t.subscribers, subID)
		if !s.closed {
			s.closed = true
			close(s.ch)
		}
	}
	t.mu.Unlock()
}

// IsOverflowed reports whether subscriber subID was evicted and closed due to
// channel overflow before unsubscribing.
func (t *Tail) IsOverflowed(subID uint64) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.overflowed[subID]
}

// SubscriberPressure reports the current queued record count, channel capacity,
// queued bytes, and byte budget for an active subscriber subID. ok is false if
// subID is no longer an active subscriber.
func (t *Tail) SubscriberPressure(subID uint64) (queuedRecs, capRecs int, queuedBytes, maxBytes int64, ok bool) {
	t.mu.Lock()
	sub := t.subscribers[subID]
	if sub == nil || sub.closed {
		t.mu.Unlock()
		return 0, 0, 0, 0, false
	}
	queuedRecs = len(sub.ch)
	capRecs = cap(sub.ch)
	queuedBytes = sub.queuedBytes.Load()
	maxBytes = sub.maxBytes
	t.mu.Unlock()
	return queuedRecs, capRecs, queuedBytes, maxBytes, true
}

// OverflowedSubscribers returns the cumulative count of subscribers evicted
// and closed due to channel or queued-byte overflow.
func (t *Tail) OverflowedSubscribers() uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.overflowedSubscribers
}

// Reset clears the ring and anchors the tail at baseLSN.
func (t *Tail) Reset(baseLSN uint64) {
	t.ResetWithState(0, baseLSN, 0)
}

// ResetWithState clears the ring and anchors the tail at (baseTerm, baseLSN,
// basePrefixHash). Active subscribers are closed so any concurrent catchup
// restarts cleanly against the new baseline.
func (t *Tail) ResetWithState(baseTerm, baseLSN, basePrefixHash uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.clearRingLocked()
	clear(t.pending)
	t.baseTerm = baseTerm
	t.baseLSN = baseLSN
	t.basePrefixHash = basePrefixHash
	t.maxLSN = baseLSN
	t.headTerm = baseTerm
	t.headPrefixHash = basePrefixHash
	for id, sub := range t.subscribers {
		if !sub.closed {
			sub.closed = true
			close(sub.ch)
		}
		delete(t.subscribers, id)
	}
}

// MaxBytes returns the configured maximum byte capacity of the tail ring.
func (t *Tail) MaxBytes() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.maxBytes
}

// SetMaxBytes dynamically updates the maximum byte capacity of the tail ring,
// clamping non-positive values to 1, and immediately evicts oldest entries beyond
// the new limit so shrinking a shard's tail budget releases Go heap promptly.
// Catch-up subscriber byte budgets are intentionally NOT shrunk here so large
// single WAL records can still stream cleanly to followers even when a dense
// node tightens its per-shard ring retention.
func (t *Tail) SetMaxBytes(maxBytes int64) {
	if maxBytes < 1 {
		maxBytes = 1
	}
	if maxBytes > int64(math.MaxInt) {
		maxBytes = int64(math.MaxInt)
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	t.maxBytes = int(maxBytes)
	t.evictLocked()

	// Release oversized backing ring arrays when shrinking sharply reduces occupancy.
	if len(t.ring) > 256 && t.count <= len(t.ring)/4 {
		if t.count == 0 {
			t.ring = nil
			t.ringCumStart = nil
			t.head = 0
		} else {
			newCap := max(64, t.count*2)
			if newCap > t.maxRecords {
				newCap = t.maxRecords
			}
			if newCap < len(t.ring) {
				shrunk := make([]wal.Record, newCap)
				shrunkCum := make([]uint64, newCap)
				for i := range t.count {
					src := (t.head + i) % len(t.ring)
					shrunk[i] = t.ring[src]
					shrunkCum[i] = t.ringCumStart[src]
				}
				t.ring = shrunk
				t.ringCumStart = shrunkCum
				t.head = 0
			}
		}
	}
}

// MaxRecords returns the configured maximum record capacity of the tail ring.
func (t *Tail) MaxRecords() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.maxRecords
}

// MinLSN returns the lowest LSN currently retained in the ring, or 0 if empty.
func (t *Tail) MinLSN() uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.minLSN
}

// MaxLSN returns the highest LSN seen by the tail (or baseLSN when empty).
func (t *Tail) MaxLSN() uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.maxLSN
}

// HeadState returns the current (term, maxLSN, prefixHash) of the tail.
func (t *Tail) HeadState() (term, maxLSN, prefixHash uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.headTerm, t.maxLSN, t.headPrefixHash
}

// Stats returns a point-in-time snapshot of tail occupancy and eviction counts.
func (t *Tail) Stats() TailStats {
	t.mu.Lock()
	defer t.mu.Unlock()
	return TailStats{
		Records:               t.count,
		Bytes:                 t.bytes,
		MinLSN:                t.minLSN,
		MaxLSN:                t.maxLSN,
		Subscribers:           len(t.subscribers),
		EvictedRecords:        t.evictedRecords,
		EvictedBytes:          t.evictedBytes,
		OverflowedSubscribers: t.overflowedSubscribers,
	}
}
