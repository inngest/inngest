package cluster

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/inngest/inngest/pkg/statestore/engine"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/inngest/inngest/pkg/statestore/wal"
	"github.com/oklog/ulid/v2"
)

// IdemClaimStatus reports the outcome of a Claim or Lookup against an
// IdemStore.
type IdemClaimStatus uint8

const (
	IdemClaimNotFound  IdemClaimStatus = 0
	IdemClaimCreated   IdemClaimStatus = 1
	IdemClaimExists    IdemClaimStatus = 2
	IdemClaimTombstone IdemClaimStatus = 3
)

const (
	defaultIdemTTL  = 24 * time.Hour
	idemStripeCount = 16

	idemWALOpClaim     uint8 = 1
	idemWALOpTombstone uint8 = 2
	idemSnapMagic      uint32 = 0x4944454D // "IDEM"
	idemSnapVersion    uint8  = 1
)

// IdemStoreConfig configures an IdemStore backing one ShardKindIdem shard.
type IdemStoreConfig struct {
	ShardID    uint32
	Clock      sys.Clock
	WALCoord   *wal.NodeWALCoordinator
	WAL        *wal.WAL
	DefaultTTL time.Duration
}

type idemMapKey struct {
	accountID string
	key       string
}

type idemEntry struct {
	runID       ulid.ULID
	expiresAtMS int64
	tombstoned  bool
	walLSN      uint64
}

type idemStripe struct {
	mu      sync.RWMutex
	entries map[idemMapKey]idemEntry
}

// IdemStore is a WAL-backed, 16-stripe in-memory store for 24-hour idempotency
// keys and tombstones backing ShardKindIdem shards. It implements the same
// fencing, replication, WAL recovery, and snapshot/restore lifecycle as
// engine.Engine.
type IdemStore struct {
	shardID    uint32
	clock      sys.Clock
	walCoord   *wal.NodeWALCoordinator
	wal        *wal.WAL
	defaultTTL time.Duration

	stripes [idemStripeCount]idemStripe

	stageMu sync.RWMutex
	applyMu sync.Mutex

	hookMu     sync.RWMutex
	repHook    engine.ReplicationHook
	waiterMu   sync.RWMutex
	readWaiter engine.ReadCommitWaiter

	term           atomic.Uint64
	fenced         atomic.Bool
	committedLSN   atomic.Uint64
	commitTracking atomic.Bool
	closed         atomic.Bool
}

// NewIdemStore creates an IdemStore and replays any existing durable WAL
// records for cfg.ShardID.
func NewIdemStore(cfg IdemStoreConfig) (*IdemStore, error) {
	clk := cfg.Clock
	if clk == nil {
		clk = sys.NewRealClock()
	}
	ttl := cfg.DefaultTTL
	if ttl <= 0 {
		ttl = defaultIdemTTL
	}
	w := cfg.WAL
	if w == nil && cfg.WALCoord != nil {
		w = cfg.WALCoord.WAL()
	}

	s := &IdemStore{
		shardID:    cfg.ShardID,
		clock:      clk,
		walCoord:   cfg.WALCoord,
		wal:        w,
		defaultTTL: ttl,
	}
	for i := range s.stripes {
		s.stripes[i].entries = make(map[idemMapKey]idemEntry)
	}
	if s.walCoord != nil {
		s.walCoord.RegisterShard(s.shardID)
	}
	if s.wal != nil {
		if err := s.RebuildFromWALAll(); err != nil {
			if s.walCoord != nil {
				s.walCoord.UnregisterShard(s.shardID)
			}
			return nil, err
		}
	}
	return s, nil
}

func idemStripeIndex(accountID, key string) int {
	var d xxhash.Digest
	_, _ = d.WriteString(accountID)
	_, _ = d.WriteString("\x00")
	_, _ = d.WriteString(key)
	return int(d.Sum64() % idemStripeCount)
}

// ShardID returns this store's shard identifier.
func (s *IdemStore) ShardID() uint32 {
	return s.shardID
}

// SetReplicationHook installs or clears the replication hook invoked after
// staging a primary idempotency mutation into the WAL.
func (s *IdemStore) SetReplicationHook(hook engine.ReplicationHook) {
	s.hookMu.Lock()
	s.repHook = hook
	s.hookMu.Unlock()
}

func (s *IdemStore) getReplicationHook() engine.ReplicationHook {
	s.hookMu.RLock()
	h := s.repHook
	s.hookMu.RUnlock()
	return h
}

// EnableCommitTracking explicitly enables or disables committed-only visibility
// tracking so uncommitted DRAM entries are never exposed while fenced or
// awaiting replication quorum.
func (s *IdemStore) EnableCommitTracking(enabled bool) {
	s.commitTracking.Store(enabled)
}

// SetReadCommitWaiter installs or clears the waiter invoked when a reader or
// competing writer encounters an uncommitted idempotency entry.
func (s *IdemStore) SetReadCommitWaiter(fn engine.ReadCommitWaiter) {
	s.waiterMu.Lock()
	s.readWaiter = fn
	s.waiterMu.Unlock()
	if fn != nil {
		s.commitTracking.Store(true)
	}
}

func (s *IdemStore) getReadCommitWaiter() engine.ReadCommitWaiter {
	s.waiterMu.RLock()
	fn := s.readWaiter
	s.waiterMu.RUnlock()
	return fn
}

func (s *IdemStore) needsCommitWait(lsn uint64) bool {
	if lsn == 0 {
		return false
	}
	if !s.commitTracking.Load() && s.getReadCommitWaiter() == nil {
		return false
	}
	return s.committedLSN.Load() < lsn
}

func (s *IdemStore) waitEntryCommitted(ctx context.Context, lsn uint64) error {
	if !s.needsCommitWait(lsn) {
		return nil
	}
	if s.fenced.Load() {
		return engine.ErrFenced
	}
	if fn := s.getReadCommitWaiter(); fn != nil {
		if err := fn(ctx, lsn); err != nil {
			if s.committedLSN.Load() >= lsn {
				return nil
			}
			if errors.Is(err, ErrNotPrimary) {
				return engine.ErrFenced
			}
			return err
		}
		return nil
	}
	if s.committedLSN.Load() < lsn {
		return engine.ErrFenced
	}
	return nil
}

// Claim atomically records a new idempotency claim for (accountID, key) -> runID.
//
// If a live, unexpired claim already exists, Claim returns (existingRunID,
// IdemClaimExists, nil) so the caller can perform phantom-key recovery against
// the target run shard. If the key is actively tombstoned, Claim returns
// (originalRunID, IdemClaimTombstone, nil).
func (s *IdemStore) Claim(
	ctx context.Context,
	accountID string,
	key string,
	runID ulid.ULID,
	ttl time.Duration,
) (ulid.ULID, IdemClaimStatus, error) {
	if s.closed.Load() {
		return ulid.ULID{}, IdemClaimNotFound, engine.ErrEngineClosed
	}
	if s.fenced.Load() {
		return ulid.ULID{}, IdemClaimNotFound, engine.ErrFenced
	}
	if ttl <= 0 {
		ttl = s.defaultTTL
	}

	mk := idemMapKey{accountID: accountID, key: key}
	st := &s.stripes[idemStripeIndex(accountID, key)]

	for {
		nowMS := s.clock.NowMS()
		expiresAtMS := nowMS + ttl.Milliseconds()

		st.mu.Lock()
		if cur, ok := st.entries[mk]; ok {
			if s.needsCommitWait(cur.walLSN) {
				waitLSN := cur.walLSN
				st.mu.Unlock()
				if err := s.waitEntryCommitted(ctx, waitLSN); err != nil {
					return ulid.ULID{}, IdemClaimNotFound, err
				}
				continue
			}
			if nowMS < cur.expiresAtMS {
				st.mu.Unlock()
				if cur.tombstoned {
					return cur.runID, IdemClaimTombstone, nil
				}
				return cur.runID, IdemClaimExists, nil
			}
			delete(st.entries, mk)
		}

		payload := encodeIdemWALPayload(idemWALOpClaim, accountID, key, runID, expiresAtMS)
		sa, rec, err := s.stageWAL(payload)
		if err != nil {
			st.mu.Unlock()
			return ulid.ULID{}, IdemClaimNotFound, err
		}

		st.entries[mk] = idemEntry{
			runID:       runID,
			expiresAtMS: expiresAtMS,
			tombstoned:  false,
			walLSN:      sa.LSN,
		}
		st.mu.Unlock()

		if err := s.finishWAL(ctx, sa, rec); err != nil {
			return ulid.ULID{}, IdemClaimNotFound, err
		}
		return runID, IdemClaimCreated, nil
	}
}

// Tombstone marks (accountID, key) as tombstoned while strictly preserving its
// original expiration timestamp. It never extends an existing entry's expiry
// and is a no-op if the entry is already expired.
func (s *IdemStore) Tombstone(
	ctx context.Context,
	accountID string,
	key string,
	origExpiresAtMS int64,
) error {
	return s.TombstoneWithRunID(ctx, accountID, key, ulid.ULID{}, origExpiresAtMS)
}

// TombstoneWithRunID marks (accountID, key) as tombstoned while preserving its
// original expiration timestamp and run ID (preferring an existing entry's
// non-zero run ID, or recording runID otherwise).
func (s *IdemStore) TombstoneWithRunID(
	ctx context.Context,
	accountID string,
	key string,
	runID ulid.ULID,
	origExpiresAtMS int64,
) error {
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	if s.fenced.Load() {
		return engine.ErrFenced
	}

	mk := idemMapKey{accountID: accountID, key: key}
	st := &s.stripes[idemStripeIndex(accountID, key)]

	for {
		nowMS := s.clock.NowMS()
		st.mu.Lock()
		cur, exists := st.entries[mk]
		if exists && s.needsCommitWait(cur.walLSN) {
			waitLSN := cur.walLSN
			st.mu.Unlock()
			if err := s.waitEntryCommitted(ctx, waitLSN); err != nil {
				return err
			}
			continue
		}
		if exists && nowMS >= cur.expiresAtMS {
			delete(st.entries, mk)
			exists = false
		}

		targetExp := origExpiresAtMS
		targetRunID := runID
		if exists {
			if cur.runID != (ulid.ULID{}) {
				targetRunID = cur.runID
			}
			// Never extend an existing entry's expiration timestamp.
			if targetExp <= 0 || cur.expiresAtMS < targetExp {
				targetExp = cur.expiresAtMS
			}
			if cur.tombstoned && cur.expiresAtMS <= targetExp && (cur.runID != (ulid.ULID{}) || targetRunID == (ulid.ULID{})) {
				st.mu.Unlock()
				return nil
			}
		}
		if targetExp <= nowMS {
			st.mu.Unlock()
			return nil
		}

		payload := encodeIdemWALPayload(idemWALOpTombstone, accountID, key, targetRunID, targetExp)
		sa, rec, err := s.stageWAL(payload)
		if err != nil {
			st.mu.Unlock()
			return err
		}

		st.entries[mk] = idemEntry{
			runID:       targetRunID,
			expiresAtMS: targetExp,
			tombstoned:  true,
			walLSN:      sa.LSN,
		}
		st.mu.Unlock()

		return s.finishWAL(ctx, sa, rec)
	}
}

// Lookup performs a read-only lookup for (accountID, key) honoring current
// expiration timestamps.
func (s *IdemStore) Lookup(accountID, key string) (ulid.ULID, IdemClaimStatus) {
	id, st, _ := s.LookupContext(context.Background(), accountID, key)
	return id, st
}

// LookupContext performs a committed-only read lookup for (accountID, key),
// waiting outside stripe locks if the entry's WAL mutation is not yet
// committed.
func (s *IdemStore) LookupContext(ctx context.Context, accountID, key string) (ulid.ULID, IdemClaimStatus, error) {
	if s.closed.Load() {
		return ulid.ULID{}, IdemClaimNotFound, engine.ErrEngineClosed
	}
	mk := idemMapKey{accountID: accountID, key: key}
	st := &s.stripes[idemStripeIndex(accountID, key)]

	for {
		nowMS := s.clock.NowMS()
		st.mu.RLock()
		ent, ok := st.entries[mk]
		st.mu.RUnlock()
		if !ok {
			return ulid.ULID{}, IdemClaimNotFound, nil
		}
		if s.needsCommitWait(ent.walLSN) {
			if err := s.waitEntryCommitted(ctx, ent.walLSN); err != nil {
				return ulid.ULID{}, IdemClaimNotFound, err
			}
			continue
		}
		if nowMS >= ent.expiresAtMS {
			return ulid.ULID{}, IdemClaimNotFound, nil
		}
		if ent.tombstoned {
			return ent.runID, IdemClaimTombstone, nil
		}
		return ent.runID, IdemClaimExists, nil
	}
}

// SweepExpired removes all expired entries across all stripes and returns the
// number of reclaimed entries.
func (s *IdemStore) SweepExpired() int {
	nowMS := s.clock.NowMS()
	removed := 0
	for i := range s.stripes {
		st := &s.stripes[i]
		st.mu.Lock()
		for k, ent := range st.entries {
			if nowMS >= ent.expiresAtMS {
				delete(st.entries, k)
				removed++
			}
		}
		st.mu.Unlock()
	}
	return removed
}

func (s *IdemStore) stageWAL(payload []byte) (wal.StagedAppend, wal.Record, error) {
	s.stageMu.RLock()
	if s.fenced.Load() {
		s.stageMu.RUnlock()
		return wal.StagedAppend{}, wal.Record{}, engine.ErrFenced
	}
	if s.wal == nil {
		s.stageMu.RUnlock()
		return wal.StagedAppend{}, wal.Record{}, nil
	}
	forceSync := s.walCoord != nil && s.walCoord.IsAutoSync(s.shardID)
	rec := wal.Record{
		Type:    wal.RecUpdateMeta,
		ShardID: s.shardID,
		Term:    s.term.Load(),
		Payload: payload,
	}
	sa, err := s.wal.AppendStagedSync(rec, forceSync)
	s.stageMu.RUnlock()
	if err != nil {
		return wal.StagedAppend{}, wal.Record{}, err
	}
	rec.LSN = sa.LSN
	rec.Term = sa.Term
	rec.PrefixHash = sa.PrefixHash
	return sa, rec, nil
}

func (s *IdemStore) finishWAL(ctx context.Context, sa wal.StagedAppend, rec wal.Record) error {
	if s.wal == nil || sa.LSN == 0 {
		return nil
	}
	if hook := s.getReplicationHook(); hook != nil {
		if err := hook.OnMutation(ctx, rec); err != nil {
			return err
		}
		return s.wal.WaitDurable(sa)
	}
	if err := s.wal.WaitDurable(sa); err != nil {
		return err
	}
	s.advanceCommittedLSN(sa.LSN)
	return nil
}

func (s *IdemStore) advanceCommittedLSN(lsn uint64) {
	for {
		cur := s.committedLSN.Load()
		if lsn <= cur {
			return
		}
		if s.committedLSN.CompareAndSwap(cur, lsn) {
			return
		}
	}
}

// ApplyReplicated durably appends replicated WAL records for this shard and
// applies each mutation to the in-memory idempotency map in order.
func (s *IdemStore) ApplyReplicated(recs []wal.Record) error {
	if len(recs) == 0 {
		return nil
	}
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}

	if s.wal != nil {
		forceSync := s.walCoord != nil && s.walCoord.IsAutoSync(s.shardID)
		var lastSA wal.StagedAppend
		hasStaged := false
		for _, rec := range recs {
			if rec.ShardID != s.shardID {
				continue
			}
			if rec.Type == wal.RecShardReset {
				if hasStaged {
					if err := s.wal.WaitDurable(lastSA); err != nil {
						return err
					}
					hasStaged = false
				}
				if err := s.wal.AppendShardReset(rec.ShardID, rec.Term, rec.LSN, rec.PrefixHash); err != nil {
					return err
				}
				continue
			}
			sa, err := s.wal.AppendStagedSync(rec, forceSync)
			if err != nil {
				return err
			}
			lastSA = sa
			hasStaged = true
		}
		if hasStaged {
			if err := s.wal.WaitDurable(lastSA); err != nil {
				return err
			}
		}
	}

	nowMS := s.clock.NowMS()
	for _, rec := range recs {
		if rec.ShardID != s.shardID {
			continue
		}
		if err := s.applyRecordMemory(rec, nowMS); err != nil {
			return err
		}
		if rec.Type == wal.RecShardReset {
			s.term.Store(rec.Term)
			s.committedLSN.Store(rec.LSN)
		} else {
			s.advanceCommittedLSN(rec.LSN)
		}
	}
	return nil
}

func (s *IdemStore) applyRecordMemory(rec wal.Record, nowMS int64) error {
	if rec.Type == wal.RecShardReset {
		s.term.Store(rec.Term)
		return nil
	}
	if rec.Term > s.term.Load() {
		s.term.Store(rec.Term)
	}
	if rec.Type == wal.RecTermBarrier {
		tb, err := wal.DecodeTermBarrier(rec.Payload)
		if err != nil {
			return err
		}
		if tb.Term > s.term.Load() {
			s.term.Store(tb.Term)
		}
		return nil
	}
	if rec.Type != wal.RecUpdateMeta {
		return nil
	}

	op, accountID, key, runID, expiresAtMS, err := decodeIdemWALPayload(rec.Payload)
	if err != nil {
		return err
	}
	if nowMS >= expiresAtMS {
		return nil
	}
	mk := idemMapKey{accountID: accountID, key: key}
	st := &s.stripes[idemStripeIndex(accountID, key)]
	st.mu.Lock()
	defer st.mu.Unlock()

	switch op {
	case idemWALOpClaim:
		if cur, ok := st.entries[mk]; ok && nowMS < cur.expiresAtMS {
			if cur.tombstoned {
				return nil
			}
		}
		st.entries[mk] = idemEntry{
			runID:       runID,
			expiresAtMS: expiresAtMS,
			tombstoned:  false,
		}
	case idemWALOpTombstone:
		targetExp := expiresAtMS
		if cur, ok := st.entries[mk]; ok && nowMS < cur.expiresAtMS {
			if cur.expiresAtMS < targetExp {
				targetExp = cur.expiresAtMS
			}
			if runID == (ulid.ULID{}) {
				runID = cur.runID
			}
		}
		st.entries[mk] = idemEntry{
			runID:       runID,
			expiresAtMS: targetExp,
			tombstoned:  true,
		}
	default:
		return fmt.Errorf("%w: unknown idem WAL op %d", ErrInvalidMessage, op)
	}
	return nil
}

// Snapshot serializes all unexpired idempotency claims and tombstones into a
// compact binary slice for instant catchup transfer.
func (s *IdemStore) Snapshot() ([]byte, error) {
	if s.closed.Load() {
		return nil, engine.ErrEngineClosed
	}
	nowMS := s.clock.NowMS()
	w := newBinWriter(256)
	w.putUint32(idemSnapMagic)
	w.putUint8(idemSnapVersion)

	type snapItem struct {
		accountID string
		key       string
		entry     idemEntry
	}
	var items []snapItem
	for i := range s.stripes {
		st := &s.stripes[i]
		st.mu.RLock()
		for k, ent := range st.entries {
			if nowMS < ent.expiresAtMS {
				items = append(items, snapItem{
					accountID: k.accountID,
					key:       k.key,
					entry:     ent,
				})
			}
		}
		st.mu.RUnlock()
	}

	w.putUint32(uint32(len(items)))
	for _, it := range items {
		w.putString(it.accountID)
		w.putString(it.key)
		w.buf = append(w.buf, it.entry.runID[:]...)
		w.putInt64(it.entry.expiresAtMS)
		w.putBool(it.entry.tombstoned)
	}
	return w.buf, nil
}

// Restore replaces all in-memory idempotency state from a Snapshot blob,
// appends a durable RecShardReset to the WAL, and updates term and
// committedLSN.
func (s *IdemStore) Restore(data []byte, term, snapLSN, prefixHash uint64) error {
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}

	type snapItem struct {
		mk  idemMapKey
		ent idemEntry
	}
	var items []snapItem
	if len(data) > 0 {
		r := newBinReader(data)
		magic, err := r.getUint32()
		if err != nil {
			return err
		}
		if magic != idemSnapMagic {
			return fmt.Errorf("%w: bad idem snapshot magic 0x%x", ErrInvalidMessage, magic)
		}
		ver, err := r.getUint8()
		if err != nil {
			return err
		}
		if ver != idemSnapVersion {
			return fmt.Errorf("%w: unsupported idem snapshot version %d", ErrInvalidMessage, ver)
		}
		count, err := r.getUint32()
		if err != nil {
			return err
		}
		nowMS := s.clock.NowMS()
		items = make([]snapItem, 0, count)
		for range count {
			acct, err := r.getString()
			if err != nil {
				return err
			}
			key, err := r.getString()
			if err != nil {
				return err
			}
			if r.remaining() < 16 {
				return fmt.Errorf("%w: truncated runID in idem snapshot", ErrInvalidMessage)
			}
			var runID ulid.ULID
			copy(runID[:], r.b[r.off:r.off+16])
			r.off += 16
			expMS, err := r.getInt64()
			if err != nil {
				return err
			}
			tomb, err := r.getBool()
			if err != nil {
				return err
			}
			if nowMS < expMS {
				items = append(items, snapItem{
					mk: idemMapKey{accountID: acct, key: key},
					ent: idemEntry{
						runID:       runID,
						expiresAtMS: expMS,
						tombstoned:  tomb,
					},
				})
			}
		}
		if err := r.checkDone(); err != nil {
			return err
		}
	}

	s.clearAllStripes()
	for _, it := range items {
		st := &s.stripes[idemStripeIndex(it.mk.accountID, it.mk.key)]
		st.mu.Lock()
		st.entries[it.mk] = it.ent
		st.mu.Unlock()
	}

	if s.wal != nil {
		if err := s.wal.AppendShardReset(s.shardID, term, snapLSN, prefixHash); err != nil {
			return err
		}
	}
	s.term.Store(term)
	s.committedLSN.Store(snapLSN)
	if s.walCoord != nil {
		if snapLSN > 0 {
			s.walCoord.ResetShardCheckpoint(s.shardID, snapLSN+1)
		} else {
			s.walCoord.ResetShardCheckpoint(s.shardID, 0)
		}
	}
	return nil
}

// RebuildFromWAL clears in-memory state and replays this shard's WAL records up
// to maxLSN. Passing maxLSN == 0 strictly bounds replay to 0 WAL records.
func (s *IdemStore) RebuildFromWAL(maxLSN uint64) error {
	return s.rebuildFromWAL(maxLSN, true)
}

// RebuildFromWALAll clears in-memory state and replays all retained WAL records
// for this shard without an upper LSN cap.
func (s *IdemStore) RebuildFromWALAll() error {
	return s.rebuildFromWAL(0, false)
}

func (s *IdemStore) rebuildFromWAL(maxLSN uint64, bounded bool) error {
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}

	s.clearAllStripes()
	var lastLSN uint64
	if s.wal != nil {
		if err := s.wal.Flush(); err != nil {
			return err
		}
		if !bounded || maxLSN > 0 {
			nowMS := s.clock.NowMS()
			fromLSN := s.wal.Checkpoint(s.shardID)
			err := s.wal.ReplayShardRange(s.shardID, fromLSN, maxLSN, func(rec wal.Record) error {
				if rec.LSN > lastLSN {
					lastLSN = rec.LSN
				}
				return s.applyRecordMemory(rec, nowMS)
			})
			if err != nil {
				return err
			}
		}
	}
	if bounded {
		s.committedLSN.Store(maxLSN)
	} else {
		s.committedLSN.Store(lastLSN)
	}
	s.commitTracking.Store(s.getReadCommitWaiter() != nil || s.getReplicationHook() != nil)
	return nil
}

func (s *IdemStore) clearAllStripes() {
	for i := range s.stripes {
		st := &s.stripes[i]
		st.mu.Lock()
		clear(st.entries)
		st.mu.Unlock()
	}
}

// Fence immediately blocks new primary mutations, drains any in-flight WAL
// staging calls, flushes the WAL, and returns the durable (term, lastLSN,
// prefixHash).
func (s *IdemStore) Fence() (term, lastLSN, prefixHash uint64, err error) {
	if s.closed.Load() {
		return 0, 0, 0, engine.ErrEngineClosed
	}
	s.fenced.Store(true)
	s.stageMu.Lock()
	s.stageMu.Unlock() //nolint:staticcheck // intentional barrier draining in-flight WAL staging
	if s.wal != nil {
		if err := s.wal.Flush(); err != nil {
			t, d, _, ph := s.WALState()
			return t, d, ph, err
		}
	}
	t, d, _, ph := s.WALState()
	return t, d, ph, nil
}

// Unfence sets the replication term and re-enables primary mutations.
func (s *IdemStore) Unfence(term uint64) {
	s.term.Store(term)
	s.fenced.Store(false)
}

// IsFenced reports whether primary writes are currently fenced.
func (s *IdemStore) IsFenced() bool {
	return s.fenced.Load()
}

// AppendTermBarrier durably appends a RecTermBarrier starting term on this
// shard's WAL stream.
func (s *IdemStore) AppendTermBarrier(term uint64) (uint64, error) {
	s.stageMu.Lock()
	defer s.stageMu.Unlock()
	if s.closed.Load() {
		return 0, engine.ErrEngineClosed
	}
	if s.wal == nil {
		s.term.Store(term)
		return 0, nil
	}
	if err := s.wal.Flush(); err != nil {
		return 0, err
	}
	prev, _ := s.wal.ShardState(s.shardID)
	lsn, err := s.wal.AppendTermBarrier(s.shardID, term, prev.LastTerm, prev.DurableLSN)
	if err != nil {
		return 0, err
	}
	s.term.Store(term)
	return lsn, nil
}

// SetTerm updates the shard's current replication term.
func (s *IdemStore) SetTerm(term uint64) {
	s.term.Store(term)
}

// Term returns the shard's current replication term.
func (s *IdemStore) Term() uint64 {
	return s.term.Load()
}

// CommittedLSN returns the highest WAL LSN confirmed committed on this shard.
func (s *IdemStore) CommittedLSN() uint64 {
	return s.committedLSN.Load()
}

// SetCommittedLSN sets the shard's committed LSN watermark.
func (s *IdemStore) SetCommittedLSN(lsn uint64) {
	s.committedLSN.Store(lsn)
}

// WALState returns the shard's current (term, durableLSN, stagedLSN,
// prefixHash).
func (s *IdemStore) WALState() (term, durableLSN, stagedLSN, prefixHash uint64) {
	term = s.term.Load()
	if s.wal == nil {
		return term, 0, 0, 0
	}
	st, ok := s.wal.ShardState(s.shardID)
	if ok && st.LastTerm > term {
		term = st.LastTerm
	}
	stagedLSN = s.wal.ShardStagedLSN(s.shardID)
	return term, st.DurableLSN, stagedLSN, st.PrefixHash
}

// Close marks the store closed and unregisters its shard from the shared WAL
// coordinator (without closing the shared WAL).
func (s *IdemStore) Close() error {
	if !s.closed.CompareAndSwap(false, true) {
		return nil
	}
	s.fenced.Store(true)
	if s.walCoord != nil {
		s.walCoord.UnregisterShard(s.shardID)
	}
	return nil
}

func encodeIdemWALPayload(op uint8, accountID, key string, runID ulid.ULID, expiresAtMS int64) []byte {
	w := newBinWriter(33 + len(accountID) + len(key))
	w.putUint8(op)
	w.putString(accountID)
	w.putString(key)
	w.buf = append(w.buf, runID[:]...)
	w.putInt64(expiresAtMS)
	return w.buf
}

func decodeIdemWALPayload(b []byte) (op uint8, accountID, key string, runID ulid.ULID, expiresAtMS int64, err error) {
	if len(b) < 25 {
		return 0, "", "", ulid.ULID{}, 0, errors.New("cluster: truncated idem WAL payload")
	}
	r := newBinReader(b)
	if op, err = r.getUint8(); err != nil {
		return 0, "", "", ulid.ULID{}, 0, err
	}
	if accountID, err = r.getString(); err != nil {
		return 0, "", "", ulid.ULID{}, 0, err
	}
	if key, err = r.getString(); err != nil {
		return 0, "", "", ulid.ULID{}, 0, err
	}
	if r.remaining() < 24 {
		return 0, "", "", ulid.ULID{}, 0, fmt.Errorf("%w: truncated idem WAL entry", ErrInvalidMessage)
	}
	copy(runID[:], r.b[r.off:r.off+16])
	r.off += 16
	expiresAtMS = int64(binary.LittleEndian.Uint64(r.b[r.off : r.off+8]))
	r.off += 8
	if err := r.checkDone(); err != nil {
		return 0, "", "", ulid.ULID{}, 0, err
	}
	return op, accountID, key, runID, expiresAtMS, nil
}
