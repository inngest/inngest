package cluster

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log/slog"
	"math"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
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
	followerExpiryGrace = time.Hour
	idemStripeCount     = 16

	idemWALOpClaim       uint8  = 1
	idemWALOpTombstone   uint8  = 2
	idemSnapMagic        uint32 = 0x4944454D // "IDEM" (wire snapshot)
	idemSnapVersion      uint8  = 1
	idemDiskSnapMagic    uint32 = 0x49444D53 // "IDMS" (on-disk idem.snap)
	idemDiskSnapVersion  uint8  = 1
	idemSnapFilename            = "idem.snap"
	idemSnapTmpFilename         = "idem.snap.tmp"
	idemSnapMinItemBytes        = 4 + 4 + 16 + 8 + 1 // acct len + key len + runID + expiresAtMS + tombstoned
)

var (
	idemSnapCRC32Table = crc32.MakeTable(crc32.Castagnoli)

	// ErrIdemOverlayFull is returned by foreground Claim calls when a
	// Pebble-backed IdemStore's in-memory write overlay reaches its hard item
	// cap (e.g. while Pebble flushing is stalled) so Go heap growth remains
	// strictly bounded.
	ErrIdemOverlayFull = errors.New("cluster: idem overlay full")
)

// IdemStoreConfig configures an IdemStore backing one ShardKindIdem shard.
type IdemStoreConfig struct {
	ShardID        uint32
	Clock          sys.Clock
	WALCoord       *wal.NodeWALCoordinator
	WAL            *wal.WAL
	SnapFS         sys.FileStore
	DefaultTTL     time.Duration
	CommitTracking bool
	StartFenced    bool

	// PebbleDir enables the disk-backed Pebble backend when non-empty. When
	// empty, IdemStore uses the pure in-memory 16-stripe map backend.
	PebbleDir string
	// PebbleCacheBytes configures the bounded Pebble block cache size when
	// PebbleSharedCache is nil (defaults to 64 MiB if <= 0).
	PebbleCacheBytes int64
	// PebbleSharedCache optionally shares a single Pebble block cache across
	// shards on a node. When non-nil, it is preferred over PebbleCacheBytes and
	// remains owned by the caller.
	PebbleSharedCache *pebble.Cache
	// PebbleMemTableBytes configures the Pebble memtable size (defaults to
	// 8 MiB if <= 0).
	PebbleMemTableBytes int64
	// PebbleOverlayMaxItems configures the committed overlay entry count
	// threshold that triggers an automatic Pebble flush (defaults to 16384 if
	// <= 0).
	PebbleOverlayMaxItems int
	// PebbleHardOverlayMaxItems configures the hard cap on in-memory overlay
	// entries enforced on foreground Claim calls to prevent unbounded heap
	// growth if Pebble stalls (defaults to max(131072, 8*PebbleOverlayMaxItems)
	// if <= 0).
	PebbleHardOverlayMaxItems int
	// PebbleFS optionally overrides the Pebble VFS (defaults to vfs.Default).
	PebbleFS vfs.FS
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
	// prevs lists the older versions of the key, newest first, down to the
	// newest version at or below the commit point.  idem.snap and Snapshot
	// read the committed version from it while walLSN is not committed.
	prevs []idemEntry
}

type idemSnapItem struct {
	mk  idemMapKey
	ent idemEntry
}

type idemStripe struct {
	mu      sync.RWMutex
	entries map[idemMapKey]idemEntry
	// pebbleDelGen increments whenever TombstoneWithRunID deletes an expired
	// key from Pebble so persistCommittedReclaimLocked can apply overlay
	// batches without holding mu and never write a stale pre-delete copy.
	pebbleDelGen atomic.Uint64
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
	snapFS     sys.FileStore
	defaultTTL time.Duration

	stripes [idemStripeCount]idemStripe

	// pebble is non-nil when IdemStoreConfig.PebbleDir is configured. stripes
	// then act as a bounded in-memory overlay for uncommitted/unflushed writes.
	pebble       *idemPebbleBackend
	overlayCount atomic.Int64

	stageMu           sync.RWMutex
	applyMu           sync.Mutex
	lastSnapLSN       uint64
	pendingReplicated []wal.Record // protected by applyMu

	// reclaimMu gives one caller at a time the use of idem.snap.tmp.
	// ReclaimWAL writes that file without applyMu, so Restore, rebuild,
	// WipeDiskSnapshot and Close lock reclaimMu before applyMu.
	reclaimMu sync.Mutex

	// snapFloorMu guards activeSnapFloors; minSnapFloor stores floorLSN+1
	// (0 when no SnapshotUpTo is active) so concurrent ReclaimWAL and
	// overwrites retain older entry versions needed by active snapshots.
	snapFloorMu      sync.Mutex
	activeSnapFloors []uint64
	minSnapFloor     atomic.Uint64

	hookMu     sync.RWMutex
	repHook    engine.ReplicationHook
	waiterMu   sync.RWMutex
	readWaiter engine.ReadCommitWaiter

	term   atomic.Uint64
	fenced atomic.Bool
	// replicaOnly is set while this store is a follower.  Claim and Tombstone
	// then fail, because a client record in the follower WAL makes it differ
	// from the primary WAL.  unfenceMu orders Unfence and UnfenceFollower.
	replicaOnly    atomic.Bool
	unfenceMu      sync.Mutex
	appliedLSN     atomic.Uint64
	committedLSN   atomic.Uint64
	pendingMinLSN  atomic.Uint64
	commitTracking atomic.Bool
	closed         atomic.Bool
	// needsCatchup is true while snapFS has the install marker.  the shard
	// report then carries NeedsCatchup, so the controller does not elect
	// this replica.  Restore removes the marker.
	needsCatchup atomic.Bool
	walForgotten atomic.Bool
	sweepStripe  atomic.Uint32
}

// IdemHealthStats reports operational overlay depth, persistence error, and
// Pebble background error / write-stall health counters for an IdemStore.
type IdemHealthStats struct {
	OverlayItems      int64
	PersistErrors     uint64
	LastPersistErr    string
	CompactionErrors  uint64
	FlushErrors       uint64
	OtherBgErrors     uint64
	WriteStallCount   uint64
	WriteStallsActive int32
	LastBgErr         string
}

// HealthStats returns a lock-free snapshot of idempotency store overlay,
// persistence, and Pebble background health counters.
func (s *IdemStore) HealthStats() IdemHealthStats {
	out := IdemHealthStats{
		OverlayItems: s.overlayCount.Load(),
	}
	if p := s.pebble; p != nil {
		out.PersistErrors = p.persistErrors.Load()
		if msg := p.lastPersistErrMsg.Load(); msg != nil {
			out.LastPersistErr = *msg
		}
		out.CompactionErrors = p.compactionErrors.Load()
		out.FlushErrors = p.flushErrors.Load()
		out.OtherBgErrors = p.otherBgErrors.Load()
		out.WriteStallCount = p.writeStallTotal.Load()
		out.WriteStallsActive = p.writeStallActive.Load()
		if msg := p.lastBgErrMsg.Load(); msg != nil {
			out.LastBgErr = *msg
		}
	}
	return out
}

// NewIdemStore creates an IdemStore, loads any durable on-disk snapshot, and
// replays any existing durable WAL records for cfg.ShardID.
func NewIdemStore(cfg IdemStoreConfig) (*IdemStore, error) {
	if cfg.DefaultTTL <= 0 || cfg.DefaultTTL.Milliseconds() <= 0 {
		return nil, fmt.Errorf("cluster: IdemStoreConfig.DefaultTTL must be > 0 (got %v): %w", cfg.DefaultTTL, statestore.ErrInvalidArg)
	}
	clk := cfg.Clock
	if clk == nil {
		clk = sys.NewRealClock()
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
		snapFS:     cfg.SnapFS,
		defaultTTL: cfg.DefaultTTL,
	}
	s.commitTracking.Store(cfg.CommitTracking)
	s.fenced.Store(cfg.StartFenced)
	for i := range s.stripes {
		s.stripes[i].entries = make(map[idemMapKey]idemEntry)
	}
	if cfg.PebbleDir != "" {
		pb, err := newIdemPebbleBackend(cfg, clk)
		if err != nil {
			return nil, err
		}
		s.pebble = pb
		if s.walCoord != nil {
			s.walCoord.RegisterShard(s.shardID)
		}
		if err := s.openAndRecoverPebble(); err != nil {
			_ = pb.close()
			if s.walCoord != nil {
				s.walCoord.UnregisterShard(s.shardID)
			}
			return nil, err
		}
		s.startPebbleOverlayFlusher()
		return s, nil
	}
	// Run RebuildFromWALAll BEFORE calling RegisterShard so rebuildFromWAL can
	// observe whether this shard was forgotten in the shared WAL (e.g. after
	// stuck-fenced escalation) and preserve install.inprogress / NeedsCatchup.
	if s.wal != nil || s.snapFS != nil {
		if err := s.RebuildFromWALAll(); err != nil {
			return nil, err
		}
	}
	if s.walCoord != nil {
		if s.needsCatchup.Load() {
			s.releaseWALForNeedsCatchup()
			if !s.walForgotten.Load() {
				s.walCoord.RegisterShard(s.shardID)
			}
		} else {
			s.walCoord.RegisterShard(s.shardID)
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
	if runID == (ulid.ULID{}) {
		return ulid.ULID{}, IdemClaimNotFound, fmt.Errorf("cluster: idem claim requires non-zero runID: %w", statestore.ErrInvalidArg)
	}
	if s.closed.Load() {
		return ulid.ULID{}, IdemClaimNotFound, engine.ErrEngineClosed
	}
	if s.clientWritesBlocked() {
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
		cur, hadCur := st.entries[mk]
		inOverlay := hadCur
		if !hadCur && s.pebble != nil {
			pEnt, pFound, pErr := s.pebble.get(mk)
			if pErr != nil {
				st.mu.Unlock()
				return ulid.ULID{}, IdemClaimNotFound, pErr
			}
			if pFound {
				cur = pEnt
				hadCur = true
			}
		}
		if hadCur {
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
		}

		if !inOverlay && s.pebble != nil {
			if count := s.overlayCount.Load(); count >= int64(s.pebble.hardOverlayMaxItems) {
				st.mu.Unlock()
				s.maybePersistOverlay()
				baseErr := fmt.Errorf("cluster: idem shard %d overlay full (%d >= %d): %w: %w",
					s.shardID, count, s.pebble.hardOverlayMaxItems, ErrIdemOverlayFull, statestore.ErrLimitExceeded)
				err := &shard.OverloadError{
					Reason: shard.OverloadOverlayBudget,
					Detail: fmt.Sprintf("idem shard %d overlay %d >= %d", s.shardID, count, s.pebble.hardOverlayMaxItems),
					Err:    baseErr,
				}
				if shouldLog, consecutive, suppressed := s.pebble.overlayFullWarn.Fail(s.clock.MonoNow(), s.clock.Now(), err); shouldLog {
					slog.Warn("cluster: idem overlay hard cap reached",
						"shard_id", s.shardID,
						"overlay_items", count,
						"hard_cap", s.pebble.hardOverlayMaxItems,
						"consecutive", consecutive,
						"suppressed", suppressed,
					)
				}
				return ulid.ULID{}, IdemClaimNotFound, err
			}
			s.pebble.overlayFullWarn.Succeed()
		}

		payload := encodeIdemWALPayload(idemWALOpClaim, accountID, key, runID, expiresAtMS)
		sa, rec, err := s.stageWAL(payload)
		if err != nil {
			st.mu.Unlock()
			return ulid.ULID{}, IdemClaimNotFound, err
		}

		nextEnt := idemEntry{
			runID:       runID,
			expiresAtMS: expiresAtMS,
			tombstoned:  false,
			walLSN:      sa.LSN,
		}
		if hadCur {
			pruneLSN := s.versionPruneCutoff(s.committedLSN.Load())
			if cur.walLSN > pruneLSN || (!inOverlay && (s.commitTracking.Load() || s.minSnapFloor.Load() > 0)) {
				nextEnt.prevs = idemPrevVersions(cur, pruneLSN)
			}
		}
		st.entries[mk] = nextEnt
		if !inOverlay {
			s.overlayCount.Add(1)
		}
		st.mu.Unlock()

		if err := s.finishWAL(ctx, sa, rec); err != nil {
			return ulid.ULID{}, IdemClaimNotFound, err
		}
		if s.pebble != nil {
			s.maybePersistOverlay()
		}
		return runID, IdemClaimCreated, nil
	}
}

// TombstoneWithRunID marks (accountID, key) as tombstoned while preserving its
// original expiration timestamp and enforcing strict owner matching on runID:
//   - Zero runID returns statestore.ErrInvalidArg.
//   - An unexpired entry owned by a different runID is left untouched.
//   - An unexpired entry owned by runID is tombstoned without extending expiry.
//   - When no unexpired entry exists, a tombstone for runID is written if
//     origExpiresAtMS is still in the future.
func (s *IdemStore) TombstoneWithRunID(
	ctx context.Context,
	accountID string,
	key string,
	runID ulid.ULID,
	origExpiresAtMS int64,
) error {
	if runID == (ulid.ULID{}) {
		return fmt.Errorf("cluster: idem tombstone requires non-zero runID: %w", statestore.ErrInvalidArg)
	}
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	if s.clientWritesBlocked() {
		return engine.ErrFenced
	}

	mk := idemMapKey{accountID: accountID, key: key}
	st := &s.stripes[idemStripeIndex(accountID, key)]

	for {
		nowMS := s.clock.NowMS()
		st.mu.Lock()
		cur, exists := st.entries[mk]
		inOverlay := exists
		if !exists && s.pebble != nil {
			pEnt, pFound, pErr := s.pebble.get(mk)
			if pErr != nil {
				st.mu.Unlock()
				return pErr
			}
			if pFound {
				cur = pEnt
				exists = true
			}
		}
		if exists && s.needsCommitWait(cur.walLSN) {
			waitLSN := cur.walLSN
			st.mu.Unlock()
			if err := s.waitEntryCommitted(ctx, waitLSN); err != nil {
				return err
			}
			continue
		}
		hadExpiredCur := false
		var expiredCur idemEntry
		if exists && nowMS >= cur.expiresAtMS {
			expiredCur = cur
			hadExpiredCur = true
			if inOverlay {
				pruneLSN := s.versionPruneCutoff(s.committedLSN.Load())
				if cur.walLSN <= pruneLSN {
					if s.pebble != nil {
						st.pebbleDelGen.Add(1)
						if err := s.pebble.deleteKeysFromPebbleStripeLocked([]idemMapKey{mk}); err != nil {
							st.mu.Unlock()
							return err
						}
					}
					delete(st.entries, mk)
					s.overlayCount.Add(-1)
					inOverlay = false
				}
			}
			exists = false
		}

		targetExp := origExpiresAtMS
		if exists {
			if cur.runID != runID {
				st.mu.Unlock()
				return nil
			}
			// Never extend an existing entry's expiration timestamp.
			if targetExp <= 0 || cur.expiresAtMS < targetExp {
				targetExp = cur.expiresAtMS
			}
			if cur.tombstoned && cur.expiresAtMS <= targetExp {
				st.mu.Unlock()
				return nil
			}
		}
		if targetExp <= nowMS {
			st.mu.Unlock()
			return nil
		}

		payload := encodeIdemWALPayload(idemWALOpTombstone, accountID, key, runID, targetExp)
		sa, rec, err := s.stageWAL(payload)
		if err != nil {
			st.mu.Unlock()
			return err
		}

		nextEnt := idemEntry{
			runID:       runID,
			expiresAtMS: targetExp,
			tombstoned:  true,
			walLSN:      sa.LSN,
		}
		pruneLSN := s.versionPruneCutoff(s.committedLSN.Load())
		if exists {
			nextEnt.prevs = idemPrevVersions(cur, pruneLSN)
		} else if hadExpiredCur && expiredCur.walLSN > pruneLSN {
			nextEnt.prevs = idemPrevVersions(expiredCur, pruneLSN)
		}
		st.entries[mk] = nextEnt
		if !inOverlay {
			s.overlayCount.Add(1)
		}
		st.mu.Unlock()

		if err := s.finishWAL(ctx, sa, rec); err != nil {
			return err
		}
		if s.pebble != nil {
			s.maybePersistOverlay()
		}
		return nil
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
		// a fenced store can contain replayed records that are not committed
		// and can miss committed records.  every lookup on it returns
		// ErrFenced, as Engine.LookupIdempotency does.
		if s.commitTracking.Load() && s.fenced.Load() {
			return ulid.ULID{}, IdemClaimNotFound, engine.ErrFenced
		}
		nowMS := s.clock.NowMS()
		st.mu.RLock()
		ent, ok := st.entries[mk]
		var pebbleErr error
		if !ok && s.pebble != nil {
			ent, ok, pebbleErr = s.pebble.get(mk)
		}
		st.mu.RUnlock()
		if pebbleErr != nil {
			return ulid.ULID{}, IdemClaimNotFound, pebbleErr
		}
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

// sweepCutoffMS returns the expiration cutoff for background sweeping and
// snapshot compaction. Followers subtract followerExpiryGrace because they do
// not observe the primary's wall clock and must not evict entries that are
// still live on a primary behind their local clock.
func (s *IdemStore) sweepCutoffMS() int64 {
	nowMS := s.clock.NowMS()
	if s.replicaOnly.Load() || s.fenced.Load() {
		return nowMS - followerExpiryGrace.Milliseconds()
	}
	return nowMS
}

// SweepExpired removes a bounded batch of expired committed entries across
// stripes (and Pebble's expiry index when enabled) and returns the number of
// reclaimed entries. Callers requiring cancellation or a deadline should use
// SweepExpiredContext.
func (s *IdemStore) SweepExpired() int {
	removed, _ := s.SweepExpiredContext(context.Background())
	return removed
}

// SweepExpiredContext removes a bounded batch of expired committed entries
// (at most defaultIdemSweepBatchLimit keys or defaultIdemSweepTimeBudget wall
// time per pass) while respecting ctx cancellation, resuming from saved stripe
// and Pebble expiry-index cursors on subsequent passes. Uncommitted entries are
// preserved so an in-flight overwrite with a shorter expiry cannot drop its
// prior committed entry before commit.
func (s *IdemStore) SweepExpiredContext(ctx context.Context) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, contextCauseOrErr(ctx)
	}
	if s.closed.Load() || s.fenced.Load() {
		return 0, nil
	}
	if s.pebble != nil {
		// Serialize against persistCommittedReclaimLocked and lifecycle resets
		// so a concurrent overlay drain cannot write a stale pre-sweep copy
		// into Pebble while SweepExpired removes expired entries.
		s.reclaimMu.Lock()
		defer s.reclaimMu.Unlock()
		if err := ctx.Err(); err != nil {
			return 0, contextCauseOrErr(ctx)
		}
		if s.closed.Load() || s.fenced.Load() {
			return 0, nil
		}
	}

	cutoffMS := s.sweepCutoffMS()
	trackCommit := s.commitTracking.Load()
	safeLSN := s.committedLSN.Load()
	startMono := s.clock.MonoNow()
	budget := defaultIdemSweepBatchLimit
	removed := 0

	startStripe := int(s.sweepStripe.Load() % idemStripeCount)
	completedAllStripes := true
	for offset := range idemStripeCount {
		idx := (startStripe + offset) % idemStripeCount
		if err := ctx.Err(); err != nil {
			s.sweepStripe.Store(uint32(idx))
			return removed, contextCauseOrErr(ctx)
		}
		if budget <= 0 || (removed > 0 && s.clock.MonoNow()-startMono >= defaultIdemSweepTimeBudget) {
			s.sweepStripe.Store(uint32(idx))
			completedAllStripes = false
			break
		}
		st := &s.stripes[idx]
		st.mu.Lock()
		hasSnapPin := s.minSnapFloor.Load() > 0
		pruneLSN := s.versionPruneCutoff(safeLSN)
		hitBudgetInStripe := false
		if s.pebble != nil {
			var expiredKeys []idemMapKey
			for k, ent := range st.entries {
				if (trackCommit || hasSnapPin) && ent.walLSN > pruneLSN {
					continue
				}
				if cutoffMS >= ent.expiresAtMS {
					expiredKeys = append(expiredKeys, k)
					if len(expiredKeys) >= budget {
						hitBudgetInStripe = true
						break
					}
				}
			}
			if len(expiredKeys) > 0 {
				if err := s.pebble.deleteKeysFromPebbleStripeLocked(expiredKeys); err == nil {
					for _, k := range expiredKeys {
						delete(st.entries, k)
						s.overlayCount.Add(-1)
						removed++
						budget--
					}
				}
			}
		} else {
			for k, ent := range st.entries {
				if (trackCommit || hasSnapPin) && ent.walLSN > pruneLSN {
					continue
				}
				if cutoffMS >= ent.expiresAtMS {
					delete(st.entries, k)
					removed++
					budget--
					if budget <= 0 {
						hitBudgetInStripe = true
						break
					}
				}
			}
		}
		st.mu.Unlock()
		if hitBudgetInStripe {
			s.sweepStripe.Store(uint32(idx))
			completedAllStripes = false
			break
		}
	}
	if completedAllStripes {
		s.sweepStripe.Store(0)
	}

	if s.pebble != nil && budget > 0 {
		elapsed := s.clock.MonoNow() - startMono
		remaining := defaultIdemSweepTimeBudget - elapsed
		if remaining > 0 {
			pebbleRemoved, err := s.sweepPebbleExpired(ctx, cutoffMS, budget, remaining)
			removed += pebbleRemoved
			if err != nil {
				return removed, err
			}
		}
	}
	return removed, nil
}

func effectiveCommittedIdemEntry(ent idemEntry, safeLSN uint64, trackCommit bool) (idemEntry, bool) {
	if !trackCommit || ent.walLSN <= safeLSN {
		return ent, true
	}
	for _, p := range ent.prevs {
		if p.walLSN <= safeLSN {
			return p, true
		}
	}
	return idemEntry{}, false
}

// idemPrevVersions returns the prevs list for an entry that replaces cur.  it
// keeps every version down to the newest one at or below committedLSN.  the
// commit point can later stop between two of these versions, and idem.snap
// then needs the version at that point.
func idemPrevVersions(cur idemEntry, pruneCutoffLSN uint64) []idemEntry {
	flat := cur
	flat.prevs = nil
	out := []idemEntry{flat}
	if cur.walLSN <= pruneCutoffLSN {
		return out
	}
	for _, p := range cur.prevs {
		out = append(out, p)
		if p.walLSN <= pruneCutoffLSN {
			break
		}
	}
	return out
}

func (s *IdemStore) recomputeMinSnapFloorLocked() {
	var minEncoded uint64
	for _, encoded := range s.activeSnapFloors {
		if minEncoded == 0 || encoded < minEncoded {
			minEncoded = encoded
		}
	}
	s.minSnapFloor.Store(minEncoded)
}

func encodeSnapFloor(lsn uint64) uint64 {
	if lsn == math.MaxUint64 {
		return math.MaxUint64
	}
	return lsn + 1
}

// pinSnapFloor pins a snapshot version floor before reading committedLSN so
// concurrent ReclaimWAL and overwrites retain older entry versions needed by
// this SnapshotUpTo call.
func (s *IdemStore) pinSnapFloor() (uint64, func()) {
	const provisionalEncoded uint64 = 1 // encodes LSN 0
	s.snapFloorMu.Lock()
	s.activeSnapFloors = append(s.activeSnapFloors, provisionalEncoded)
	s.recomputeMinSnapFloorLocked()
	s.snapFloorMu.Unlock()

	safeLSN := s.committedLSN.Load()
	encoded := encodeSnapFloor(safeLSN)

	s.snapFloorMu.Lock()
	for i := len(s.activeSnapFloors) - 1; i >= 0; i-- {
		if s.activeSnapFloors[i] == provisionalEncoded {
			s.activeSnapFloors[i] = encoded
			break
		}
	}
	s.recomputeMinSnapFloorLocked()
	s.snapFloorMu.Unlock()

	return safeLSN, func() {
		s.snapFloorMu.Lock()
		for i, v := range s.activeSnapFloors {
			if v == encoded {
				s.activeSnapFloors[i] = s.activeSnapFloors[len(s.activeSnapFloors)-1]
				s.activeSnapFloors = s.activeSnapFloors[:len(s.activeSnapFloors)-1]
				break
			}
		}
		s.recomputeMinSnapFloorLocked()
		s.snapFloorMu.Unlock()
	}
}

func (s *IdemStore) versionPruneCutoff(safeLSN uint64) uint64 {
	if encoded := s.minSnapFloor.Load(); encoded > 0 {
		if floor := encoded - 1; floor < safeLSN {
			return floor
		}
	}
	return safeLSN
}

type localSyncReplicationHook interface {
	OnMutationWithLocalSync(ctx context.Context, rec wal.Record, waitLocal func() error) error
}

// clientWritesBlocked reports whether Claim and Tombstone must fail.  it reads
// fenced before replicaOnly, and UnfenceFollower sets replicaOnly before it
// clears fenced, so a client write can not stage on a follower.
func (s *IdemStore) clientWritesBlocked() bool {
	return s.fenced.Load() || s.replicaOnly.Load()
}

func (s *IdemStore) stageWAL(payload []byte) (wal.StagedAppend, wal.Record, error) {
	s.stageMu.RLock()
	if s.closed.Load() {
		s.stageMu.RUnlock()
		return wal.StagedAppend{}, wal.Record{}, engine.ErrEngineClosed
	}
	if s.clientWritesBlocked() {
		s.stageMu.RUnlock()
		return wal.StagedAppend{}, wal.Record{}, engine.ErrFenced
	}
	if s.wal == nil {
		s.stageMu.RUnlock()
		return wal.StagedAppend{}, wal.Record{}, nil
	}
	if !s.needsCatchup.Load() {
		s.ensureWALRegistered()
	}
	rec := wal.Record{
		Type:    wal.RecUpdateMeta,
		ShardID: s.shardID,
		Term:    s.term.Load(),
		Payload: payload,
	}
	sa, err := s.wal.AppendStagedSync(rec, true)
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
	s.advanceAppliedLSN(sa.LSN)
	wrapUnknown := func(err error) error {
		if err == nil {
			return nil
		}
		if errors.Is(err, engine.ErrMutationOutcomeUnknown) {
			return err
		}
		return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, err)
	}
	if s.fenced.Load() {
		return wrapUnknown(engine.ErrFenced)
	}
	if hook := s.getReplicationHook(); hook != nil {
		if lsh, ok := hook.(localSyncReplicationHook); ok {
			if err := lsh.OnMutationWithLocalSync(ctx, rec, func() error {
				return s.wal.WaitDurable(sa)
			}); err != nil {
				return wrapUnknown(err)
			}
			return nil
		}
		if err := s.wal.WaitDurable(sa); err != nil {
			return wrapUnknown(err)
		}
		if err := hook.OnMutation(ctx, rec); err != nil {
			return wrapUnknown(err)
		}
		return nil
	}
	if s.commitTracking.Load() {
		return wrapUnknown(engine.ErrFenced)
	}
	if err := s.wal.WaitDurable(sa); err != nil {
		return wrapUnknown(err)
	}
	if s.fenced.Load() || s.commitTracking.Load() {
		return wrapUnknown(engine.ErrFenced)
	}
	s.advanceCommittedLSN(sa.LSN)
	return nil
}

// FlushWAL forces an immediate Fdatasync of any buffered WAL records.
func (s *IdemStore) FlushWAL() error {
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	if s.wal == nil {
		return nil
	}
	return s.wal.Flush()
}

func (s *IdemStore) ensureWALRegistered() {
	if s.walCoord != nil && s.walForgotten.Swap(false) {
		s.walCoord.RegisterShard(s.shardID)
	}
}

// EscalateStuckFenced moves a fenced IdemStore that pins the shared WAL into
// NeedsCatchup, so the WAL segments that healthy shards no longer need can be
// deleted.  it syncs the install marker before it sets needsCatchup or calls
// ForgetShard, so a crash always reopens in NeedsCatchup.  it returns true only
// when this call sets needsCatchup.
func (s *IdemStore) EscalateStuckFenced() (bool, error) {
	if s.closed.Load() {
		return false, engine.ErrEngineClosed
	}
	if !s.fenced.Load() || s.needsCatchup.Load() || (s.pebble != nil && s.pebble.installing.Load()) {
		return false, nil
	}
	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	s.unfenceMu.Lock()
	if s.closed.Load() {
		s.unfenceMu.Unlock()
		return false, engine.ErrEngineClosed
	}
	if !s.fenced.Load() || s.needsCatchup.Load() || (s.pebble != nil && s.pebble.installing.Load()) {
		s.unfenceMu.Unlock()
		return false, nil
	}
	var err error
	switch {
	case s.pebble != nil:
		err = s.pebble.writeInstallMarker()
	case s.snapFS != nil:
		err = engine.WriteInstallMarker(s.snapFS)
	default:
		s.unfenceMu.Unlock()
		return false, nil
	}
	if err != nil {
		if errors.Is(err, engine.ErrInstallMarkerIndeterminate) && !s.closed.Load() {
			// a failed stat or cleanup leaves it unknown whether the install
			// marker is on disk.  needsCatchup makes Unfence and
			// UnfenceFollower refuse to serve, because the next open wipes
			// local state when the marker is on disk.  ForgetShard is not
			// called, so the shared WAL keeps the records of this shard.
			s.needsCatchup.Store(true)
		}
		s.unfenceMu.Unlock()
		return false, err
	}
	s.needsCatchup.Store(true)
	s.unfenceMu.Unlock()
	if s.walCoord != nil && s.walForgotten.CompareAndSwap(false, true) {
		s.walCoord.ForgetShard(s.shardID)
	}
	return true, nil
}

// releaseWALForNeedsCatchup releases this shard's shared WAL retention floor
// once when needsCatchup is latched so a replica awaiting full snapshot catchup
// does not pin sealed WAL segments shared with healthy shards on the same node.
func (s *IdemStore) releaseWALForNeedsCatchup() {
	if s.walCoord == nil || s.walForgotten.Load() {
		return
	}
	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	s.releaseWALForNeedsCatchupLocked()
}

// releaseWALForNeedsCatchupLocked calls ForgetShard only after the install
// marker write returns nil in this call, and the caller must lock reclaimMu and
// applyMu.  a power loss can delete a marker file that is not synced, and the
// shard then reopens without NeedsCatchup and without the released WAL records.
// a store with no Pebble or SnapFS backend has no marker file and keeps the WAL
// pinned.
func (s *IdemStore) releaseWALForNeedsCatchupLocked() {
	if s.walCoord == nil || s.closed.Load() || !s.needsCatchup.Load() || s.walForgotten.Load() {
		return
	}
	var err error
	switch {
	case s.pebble != nil:
		err = s.pebble.writeInstallMarker()
	case s.snapFS != nil:
		err = engine.WriteInstallMarker(s.snapFS)
	default:
		return
	}
	if err != nil {
		slog.Warn("cluster: keeping shared WAL pinned for idem shard because install marker could not be persisted",
			"shard_id", s.shardID, "pebble", s.pebble != nil, "write_err", err)
		return
	}
	if s.walForgotten.CompareAndSwap(false, true) {
		s.walCoord.ForgetShard(s.shardID)
	}
}

// ReclaimWAL sweeps a bounded batch of expired committed idempotency entries,
// persists a durable on-disk snapshot when SnapFS is configured, and advances
// this shard's WAL checkpoint in the shared WAL coordinator so obsolete sealed
// segments can be reclaimed.
func (s *IdemStore) ReclaimWAL() error {
	return s.ReclaimWALContext(context.Background())
}

// ReclaimWALContext performs WAL reclamation while honoring ctx cancellation
// and timeouts.
func (s *IdemStore) ReclaimWALContext(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return contextCauseOrErr(ctx)
	}
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	if s.wal == nil || s.walCoord == nil {
		return nil
	}
	if s.needsCatchup.Load() {
		s.releaseWALForNeedsCatchup()
		return nil
	}
	if s.fenced.Load() {
		return nil
	}
	if s.pebble != nil {
		s.ensureWALRegistered()
		// Actively sweep a bounded batch of expired overlay and Pebble keys
		// before flushing SSTs so expired 24h entries are reclaimed
		// incrementally without blocking WAL reclamation or overlay flushing.
		if _, err := s.SweepExpiredContext(ctx); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return contextCauseOrErr(ctx)
		}
		_, err := s.persistCommitted(false, true, true)
		return err
	}

	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	s.applyMu.Lock()
	applyLocked := true
	defer func() {
		if applyLocked {
			s.applyMu.Unlock()
		}
	}()
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	if s.needsCatchup.Load() {
		s.releaseWALForNeedsCatchupLocked()
		return nil
	}
	// the store is fenced during a truncate, a catchup and a change of
	// primary.  then its memory and its WAL can disagree, so this pass writes
	// no idem.snap and does not move the WAL checkpoint.
	if s.fenced.Load() {
		return nil
	}
	s.ensureWALRegistered()
	// a RecShardReset or RecShardTruncate for this shard changes these
	// counters.  if one is written during this pass, the pass writes no
	// idem.snap and no checkpoint.
	walResetGen := s.wal.ShardResetGen(s.shardID)
	coordResetGen := s.walCoord.ShardResetGen(s.shardID)

	// Capture the safe committed durable applied boundary before scanning
	// stripes so concurrent writes or unapplied pending follower records cannot
	// be skipped by the checkpoint or written to idem.snap.
	term, durableLSN, _, prefixHash := s.WALState()
	safeLSN := min(durableLSN, s.appliedLSN.Load(), s.committedLSN.Load())
	if pMin := s.pendingMinLSN.Load(); pMin > 0 {
		if capLSN := pMin - 1; capLSN < safeLSN {
			safeLSN = capLSN
		}
	}
	cutoffMS := s.sweepCutoffMS()

	if s.snapFS != nil {
		var (
			items      []idemSnapItem
			minPrevLSN uint64
		)
		for i := range s.stripes {
			st := &s.stripes[i]
			st.mu.Lock()
			pruneLSN := s.versionPruneCutoff(safeLSN)
			for k, ent := range st.entries {
				eff, ok := effectiveCommittedIdemEntry(ent, safeLSN, true)
				if !ok {
					continue
				}
				if ent.walLSN <= safeLSN {
					if cutoffMS >= eff.expiresAtMS {
						if ent.walLSN <= pruneLSN {
							delete(st.entries, k)
						}
						continue
					}
					// the entry is committed, so its older versions are not
					// read again once no active snapshot needs an earlier LSN.
					if ent.prevs != nil && ent.walLSN <= pruneLSN {
						ent.prevs = nil
						st.entries[k] = ent
					}
					items = append(items, idemSnapItem{mk: k, ent: eff})
				} else {
					// An uncommitted overwrite is in flight for an already-committed
					// entry: emit the prior committed entry into idem.snap so a crash
					// or deposition rebuild never loses the committed idempotency key.
					if cutoffMS < eff.expiresAtMS {
						items = append(items, idemSnapItem{mk: k, ent: eff})
					}
					if eff.walLSN > 0 && (minPrevLSN == 0 || eff.walLSN < minPrevLSN) {
						minPrevLSN = eff.walLSN
					}
				}
			}
			st.mu.Unlock()
		}

		// write and sync idem.snap.tmp without applyMu, so follower applies
		// and their acks do not wait for the snapshot write.
		writeSnap := safeLSN > s.lastSnapLSN
		s.applyMu.Unlock()
		applyLocked = false
		if writeSnap && safeLSN != durableLSN {
			// idem.snap carries the term and prefix hash of the record at
			// safeLSN.  below the WAL tip, they are not the tip values.
			found := false
			if rst, ok := s.wal.ShardResetAnchor(s.shardID); ok && rst.LSN == safeLSN {
				term, prefixHash, found = rst.Term, rst.PrefixHash, true
			} else if err := s.wal.ReplayShardRange(s.shardID, safeLSN, safeLSN, func(rec wal.Record) error {
				term, prefixHash, found = rec.Term, rec.PrefixHash, true
				return nil
			}); err != nil {
				return err
			}
			if !found {
				return fmt.Errorf("cluster: idem shard %d has no wal record at lsn %d", s.shardID, safeLSN)
			}
		}
		if writeSnap {
			if err := s.stageDiskSnapshotLocked(term, safeLSN, prefixHash, items); err != nil {
				return err
			}
		}
		s.applyMu.Lock()
		applyLocked = true
		if s.closed.Load() || s.fenced.Load() ||
			s.wal.ShardResetGen(s.shardID) != walResetGen ||
			s.walCoord.ShardResetGen(s.shardID) != coordResetGen {
			if writeSnap {
				_ = s.snapFS.Remove(idemSnapTmpFilename)
			}
			if s.closed.Load() {
				return engine.ErrEngineClosed
			}
			return nil
		}

		if writeSnap {
			if safeLSN > 0 {
				if err := s.wal.PersistCommittedLSN(s.shardID, safeLSN); err != nil {
					return err
				}
			}
			if err := s.commitDiskSnapshotLocked(); err != nil {
				return err
			}
			s.lastSnapLSN = safeLSN
		}
		if safeLSN > 0 {
			ckpt := safeLSN + 1
			if minPrevLSN > 0 && minPrevLSN < ckpt {
				ckpt = minPrevLSN
			}
			s.walCoord.UpdateCheckpointGuarded(s.shardID, ckpt, coordResetGen)
		}
		return nil
	}

	var minLiveLSN uint64
	for i := range s.stripes {
		st := &s.stripes[i]
		st.mu.Lock()
		pruneLSN := s.versionPruneCutoff(safeLSN)
		for k, ent := range st.entries {
			eff, ok := effectiveCommittedIdemEntry(ent, safeLSN, true)
			if !ok {
				continue
			}
			if ent.walLSN <= safeLSN {
				if cutoffMS >= eff.expiresAtMS {
					if ent.walLSN <= pruneLSN {
						delete(st.entries, k)
					}
					continue
				}
				if ent.prevs != nil && ent.walLSN <= pruneLSN {
					ent.prevs = nil
					st.entries[k] = ent
				}
			}
			if eff.walLSN > 0 && (minLiveLSN == 0 || eff.walLSN < minLiveLSN) {
				minLiveLSN = eff.walLSN
			}
		}
		st.mu.Unlock()
	}

	var ckpt uint64
	if minLiveLSN > 0 {
		ckpt = minLiveLSN
		if ckpt > safeLSN+1 {
			ckpt = safeLSN + 1
		}
	} else if safeLSN > 0 {
		ckpt = safeLSN + 1
	}
	if pMin := s.pendingMinLSN.Load(); pMin > 0 && ckpt > pMin {
		ckpt = pMin
	}
	if ckpt > 0 {
		s.walCoord.UpdateCheckpointGuarded(s.shardID, ckpt, coordResetGen)
	}
	return nil
}

func (s *IdemStore) advanceAppliedLSN(lsn uint64) {
	for {
		cur := s.appliedLSN.Load()
		if lsn <= cur {
			return
		}
		if s.appliedLSN.CompareAndSwap(cur, lsn) {
			return
		}
	}
}

func (s *IdemStore) advanceCommittedLSN(lsn uint64) {
	for {
		cur := s.committedLSN.Load()
		if lsn <= cur {
			return
		}
		if s.committedLSN.CompareAndSwap(cur, lsn) {
			if s.wal != nil && lsn > 0 {
				s.wal.RecordCommittedLSN(s.shardID, lsn)
			}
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
	return s.ApplyReplicatedWithCommit(recs, math.MaxUint64)
}

func validateIdemWALRecord(rec wal.Record) error {
	switch rec.Type {
	case wal.RecTermBarrier:
		if _, err := wal.DecodeTermBarrier(rec.Payload); err != nil {
			return fmt.Errorf("%w: invalid term barrier payload: %w", ErrInvalidMessage, err)
		}
	case wal.RecUpdateMeta:
		op, _, _, _, _, err := decodeIdemWALPayload(rec.Payload)
		if err != nil {
			return err
		}
		if op != idemWALOpClaim && op != idemWALOpTombstone {
			return fmt.Errorf("%w: unknown idem WAL op %d", ErrInvalidMessage, op)
		}
	}
	return nil
}

// ApplyReplicatedWithCommit durably appends and Fdatasyncs recs into the local
// WAL, queues them into pendingReplicated, and drains only committed records
// (rec.LSN <= leaderCommittedLSN or RecShardReset) into in-memory stripes.
func (s *IdemStore) ApplyReplicatedWithCommit(recs []wal.Record, leaderCommittedLSN uint64) error {
	err := s.applyReplicatedWithCommitLocked(recs, leaderCommittedLSN)
	if err == nil && s.pebble != nil {
		s.maybePersistOverlay()
	}
	return err
}

func (s *IdemStore) applyReplicatedWithCommitLocked(recs []wal.Record, leaderCommittedLSN uint64) error {
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}

	hasEligiblePending := len(s.pendingReplicated) > 0 &&
		(s.pendingReplicated[0].Type == wal.RecShardReset || s.pendingReplicated[0].LSN <= leaderCommittedLSN)
	if len(recs) == 0 && !hasEligiblePending {
		return nil
	}

	if len(recs) > 0 {
		// Validate every record for this shard BEFORE touching the WAL so
		// malformed payloads can never be appended to durable storage.
		for _, rec := range recs {
			if rec.ShardID != s.shardID {
				continue
			}
			if err := validateIdemWALRecord(rec); err != nil {
				return err
			}
		}

		if !s.needsCatchup.Load() {
			s.ensureWALRegistered()
		}
		s.stageMu.RLock()
		if s.closed.Load() {
			s.stageMu.RUnlock()
			return engine.ErrEngineClosed
		}
		var (
			walErr      error
			stagedRecs  []wal.Record
			stagedCount int
		)
		if s.wal != nil {
			const forceSync = true
			var (
				lastSA        wal.StagedAppend
				hasStaged     bool
				waitAttempted bool
			)
			for _, rec := range recs {
				if rec.ShardID != s.shardID {
					continue
				}
				if rec.Type == wal.RecShardReset {
					if hasStaged {
						if err := s.wal.WaitDurable(lastSA); err != nil {
							walErr = err
							waitAttempted = true
							break
						}
						hasStaged = false
					}
					if err := s.wal.AppendShardReset(rec.ShardID, rec.Term, rec.LSN, rec.PrefixHash); err != nil {
						walErr = err
						break
					}
					if s.walCoord != nil {
						var resetCkpt uint64
						if rec.LSN > 0 {
							resetCkpt = rec.LSN + 1
						}
						s.walCoord.ResetShardCheckpoint(s.shardID, resetCkpt)
					}
					stagedRecs = append(stagedRecs, rec)
					stagedCount++
					continue
				}
				sa, err := s.wal.AppendStagedSync(rec, forceSync)
				if err != nil {
					walErr = err
					break
				}
				lastSA = sa
				hasStaged = true
				stagedRecs = append(stagedRecs, rec)
				stagedCount++
			}
			if walErr == nil && hasStaged {
				if err := s.wal.WaitDurable(lastSA); err != nil {
					walErr = err
				}
			} else if walErr != nil && hasStaged && !waitAttempted {
				// Flush any prefix records already staged into the WAL buffer
				// before recording the durable prefix in pendingReplicated.
				_ = s.wal.WaitDurable(lastSA)
			}
		} else {
			for _, rec := range recs {
				if rec.ShardID != s.shardID {
					continue
				}
				stagedRecs = append(stagedRecs, rec)
				stagedCount++
			}
		}

		if walErr == nil {
			for _, rec := range stagedRecs {
				if rec.Type == wal.RecShardReset {
					s.trimPendingAfterLocked(rec.LSN)
				}
				s.pendingReplicated = append(s.pendingReplicated, cloneWALRecord(rec))
			}
			s.syncPendingMinLSNLocked()
		} else if stagedCount > 0 {
			// Retain any durably persisted prefix from the failed batch in
			// pendingReplicated so those WAL records are never silently lost.
			durLSN := s.DurableLSN()
			queuedAny := false
			for _, rec := range stagedRecs[:stagedCount] {
				if rec.Type == wal.RecShardReset {
					s.trimPendingAfterLocked(rec.LSN)
					s.pendingReplicated = append(s.pendingReplicated, cloneWALRecord(rec))
					queuedAny = true
					continue
				}
				if rec.LSN <= durLSN {
					s.pendingReplicated = append(s.pendingReplicated, cloneWALRecord(rec))
					queuedAny = true
				}
			}
			if queuedAny {
				s.syncPendingMinLSNLocked()
			}
		}
		s.stageMu.RUnlock()
		if walErr != nil {
			return walErr
		}
	}

	return s.drainPendingReplicatedLocked(leaderCommittedLSN)
}

// FlushPendingReplicated drains all remaining durably replicated records into
// in-memory idempotency state, advancing appliedLSN and committedLSN only
// across records verified as applied.
func (s *IdemStore) FlushPendingReplicated() error {
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	if len(s.pendingReplicated) > 0 {
		if err := s.drainPendingReplicatedLocked(math.MaxUint64); err != nil {
			return err
		}
	}
	if s.wal != nil {
		shardDur := s.wal.ShardDurableLSN(s.shardID)
		if applied := s.appliedLSN.Load(); shardDur > applied {
			fromLSN := applied + 1
			err := s.wal.ReplayShardRange(s.shardID, fromLSN, shardDur, func(rec wal.Record) error {
				if err := validateIdemWALRecord(rec); err != nil {
					return err
				}
				if s.wal.PerShardLSN() && rec.Type != wal.RecShardReset {
					if cur := s.appliedLSN.Load(); rec.LSN != cur+1 {
						return fmt.Errorf("%w: idem WAL gap during flush (applied=%d, next=%d)", ErrNeedCatchup, cur, rec.LSN)
					}
				}
				if err := s.applyRecordMemory(rec); err != nil {
					return err
				}
				if rec.Type == wal.RecShardReset {
					s.term.Store(rec.Term)
					s.appliedLSN.Store(rec.LSN)
					s.committedLSN.Store(rec.LSN)
				} else {
					s.advanceAppliedLSN(rec.LSN)
					s.advanceCommittedLSN(rec.LSN)
				}
				return nil
			})
			if err != nil {
				return err
			}
			if s.appliedLSN.Load() < shardDur {
				return fmt.Errorf("%w: unapplied idem WAL gap (%d, %d] missing records", ErrNeedCatchup, applied, shardDur)
			}
		}
	}
	return nil
}

// TruncateUnappliedSuffix clamps the WAL checkpoint, appends a durable
// RecShardTruncate(shardID, anchorTerm, anchorLSN, anchorHash) to the local
// WAL and drops the pendingReplicated records above anchorLSN.  pending
// records at or below anchorLSN stay queued until the primary's committed LSN
// covers them, because the anchor is a common record and not a commit point.
// it returns engine.ErrSuffixAlreadyApplied when anchorLSN < AppliedLSN().
func (s *IdemStore) TruncateUnappliedSuffix(anchorLSN, anchorTerm, anchorHash uint64) error {
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	if anchorLSN < s.appliedLSN.Load() {
		return engine.ErrSuffixAlreadyApplied
	}

	s.stageMu.RLock()
	if s.closed.Load() {
		s.stageMu.RUnlock()
		return engine.ErrEngineClosed
	}
	if s.wal != nil {
		if s.walCoord != nil {
			var maxCkpt uint64
			if anchorLSN > 0 && anchorLSN < math.MaxUint64 {
				maxCkpt = anchorLSN + 1
			} else if anchorLSN == math.MaxUint64 {
				maxCkpt = math.MaxUint64
			}
			s.walCoord.ClampShardCheckpoint(s.shardID, maxCkpt)
		}
		if err := s.wal.AppendShardTruncate(s.shardID, anchorTerm, anchorLSN, anchorHash); err != nil {
			s.stageMu.RUnlock()
			return err
		}
	}
	s.term.Store(anchorTerm)
	s.stageMu.RUnlock()

	s.trimPendingAfterLocked(anchorLSN)
	return nil
}

// TruncateWAL durably appends a RecShardTruncate record for this shard,
// discarding any earlier WAL records with LSN > targetLSN while preserving all
// earlier records <= targetLSN and resetting the shard's WAL tip to
// (targetTerm, targetLSN, targetHash).
func (s *IdemStore) TruncateWAL(targetTerm, targetLSN, targetHash uint64) error {
	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	s.stageMu.RLock()
	defer s.stageMu.RUnlock()
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	if s.wal != nil {
		if s.walCoord != nil {
			var maxCkpt uint64
			if targetLSN > 0 && targetLSN < math.MaxUint64 {
				maxCkpt = targetLSN + 1
			} else if targetLSN == math.MaxUint64 {
				maxCkpt = math.MaxUint64
			}
			s.walCoord.ClampShardCheckpoint(s.shardID, maxCkpt)
		}
		if err := s.wal.AppendShardTruncate(s.shardID, targetTerm, targetLSN, targetHash); err != nil {
			return err
		}
	}
	s.term.Store(targetTerm)
	s.trimPendingAfterLocked(targetLSN)
	return nil
}

func (s *IdemStore) syncPendingMinLSNLocked() {
	if len(s.pendingReplicated) == 0 {
		s.pendingMinLSN.Store(0)
		return
	}
	minLSN := s.pendingReplicated[0].LSN
	if minLSN == 0 {
		// Sentinel 1 maps minLSN-1 == 0 when a zero-LSN record sits at front.
		minLSN = 1
	}
	s.pendingMinLSN.Store(minLSN)
}

func (s *IdemStore) trimPendingAfterLocked(anchorLSN uint64) {
	if len(s.pendingReplicated) == 0 {
		s.pendingMinLSN.Store(0)
		return
	}
	kept := s.pendingReplicated[:0]
	for _, rec := range s.pendingReplicated {
		if rec.LSN <= anchorLSN {
			kept = append(kept, rec)
		}
	}
	for i := len(kept); i < len(s.pendingReplicated); i++ {
		s.pendingReplicated[i] = wal.Record{}
	}
	if len(kept) == 0 {
		s.pendingReplicated = nil
	} else {
		s.pendingReplicated = kept
	}
	s.syncPendingMinLSNLocked()
}

func (s *IdemStore) drainPendingReplicatedLocked(leaderCommittedLSN uint64) error {
	drainCount := 0
	for drainCount < len(s.pendingReplicated) {
		rec := s.pendingReplicated[drainCount]
		if rec.Type != wal.RecShardReset && rec.LSN > leaderCommittedLSN {
			break
		}
		drainCount++
	}
	if drainCount == 0 {
		return nil
	}

	applied := 0
	for applied < drainCount {
		rec := s.pendingReplicated[applied]
		if err := s.applyRecordMemory(rec); err != nil {
			s.consumePendingLocked(applied)
			return err
		}
		if rec.Type == wal.RecShardReset {
			s.term.Store(rec.Term)
			s.appliedLSN.Store(rec.LSN)
			s.committedLSN.Store(rec.LSN)
		} else {
			s.advanceAppliedLSN(rec.LSN)
			s.advanceCommittedLSN(rec.LSN)
		}
		applied++
	}
	s.consumePendingLocked(applied)
	return nil
}

func (s *IdemStore) consumePendingLocked(n int) {
	if n <= 0 {
		return
	}
	rem := len(s.pendingReplicated) - n
	if rem <= 0 {
		clear(s.pendingReplicated)
		s.pendingReplicated = nil
		s.pendingMinLSN.Store(0)
		return
	}
	copy(s.pendingReplicated, s.pendingReplicated[n:])
	for i := rem; i < len(s.pendingReplicated); i++ {
		s.pendingReplicated[i] = wal.Record{}
	}
	s.pendingReplicated = s.pendingReplicated[:rem]
	s.syncPendingMinLSNLocked()
}

func (s *IdemStore) applyRecordMemory(rec wal.Record) error {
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
	mk := idemMapKey{accountID: accountID, key: key}
	st := &s.stripes[idemStripeIndex(accountID, key)]
	st.mu.Lock()
	defer st.mu.Unlock()

	// The WAL record already carries the primary's resolved post-state (runID
	// and expiresAtMS). Applying it without consulting the local clock keeps
	// all replicas deterministic under clock skew and preserves prior versions
	// in prevs so uncommitted tails can still roll back to the committed entry.
	cur, exists := st.entries[mk]
	inOverlay := exists
	if !exists && s.pebble != nil && (s.minSnapFloor.Load() > 0 || (s.commitTracking.Load() && rec.LSN > s.committedLSN.Load())) {
		pEnt, pFound, pErr := s.pebble.get(mk)
		if pErr != nil {
			return pErr
		}
		if pFound {
			cur = pEnt
			exists = true
		}
	}
	var next idemEntry
	switch op {
	case idemWALOpClaim:
		next = idemEntry{
			runID:       runID,
			expiresAtMS: expiresAtMS,
			tombstoned:  false,
			walLSN:      rec.LSN,
		}
	case idemWALOpTombstone:
		next = idemEntry{
			runID:       runID,
			expiresAtMS: expiresAtMS,
			tombstoned:  true,
			walLSN:      rec.LSN,
		}
	default:
		return fmt.Errorf("%w: unknown idem WAL op %d", ErrInvalidMessage, op)
	}
	if exists {
		next.prevs = idemPrevVersions(cur, s.versionPruneCutoff(s.committedLSN.Load()))
	}
	st.entries[mk] = next
	if !inOverlay {
		s.overlayCount.Add(1)
	}
	return nil
}

// Snapshot serializes all unexpired committed idempotency claims and tombstones
// into a compact binary slice for instant catchup transfer.
func (s *IdemStore) Snapshot() ([]byte, error) {
	return s.SnapshotUpTo(0)
}

// SnapshotUpTo verifies that committedLSN has reached at least minCommittedLSN
// (when commit tracking is active and minCommittedLSN > 0) and serializes all
// unexpired committed idempotency claims and tombstones into a compact binary
// slice for catchup transfer.
func (s *IdemStore) SnapshotUpTo(minCommittedLSN uint64) ([]byte, error) {
	data, _, err := s.SnapshotUpToWithLSN(minCommittedLSN)
	return data, err
}

// SnapshotUpToWithLSN pins an active snapshot version floor before capturing
// safeLSN, verifies that committedLSN has reached at least minCommittedLSN
// (when commit tracking is active and minCommittedLSN > 0), and serializes all
// unexpired committed idempotency claims and tombstones as of actualSnapLSN.
func (s *IdemStore) SnapshotUpToWithLSN(minCommittedLSN uint64) ([]byte, uint64, error) {
	if s.closed.Load() {
		return nil, 0, engine.ErrEngineClosed
	}
	trackCommit := s.commitTracking.Load()
	safeLSN, unpin := s.pinSnapFloor()
	defer unpin()
	if !trackCommit {
		safeLSN = max(safeLSN, s.appliedLSN.Load())
	}
	if minCommittedLSN > 0 && trackCommit && safeLSN < minCommittedLSN {
		return nil, 0, fmt.Errorf("%w: idem committed lsn %d < snap lsn %d", ErrCatchupAborted, safeLSN, minCommittedLSN)
	}
	cutoffMS := s.sweepCutoffMS()
	w := newBinWriter(256)
	w.putUint32(idemSnapMagic)
	w.putUint8(idemSnapVersion)

	var (
		items       []idemSnapItem
		overlaySeen map[idemMapKey]struct{}
	)
	if s.pebble != nil {
		overlaySeen = make(map[idemMapKey]struct{})
	}
	for i := range s.stripes {
		st := &s.stripes[i]
		st.mu.RLock()
		for k, ent := range st.entries {
			if overlaySeen != nil {
				overlaySeen[k] = struct{}{}
			}
			eff, ok := effectiveCommittedIdemEntry(ent, safeLSN, trackCommit)
			if !ok || cutoffMS >= eff.expiresAtMS {
				continue
			}
			items = append(items, idemSnapItem{mk: k, ent: eff})
		}
		st.mu.RUnlock()
	}
	if s.pebble != nil {
		var err error
		items, err = s.appendPebbleSnapshotItems(items, overlaySeen, cutoffMS)
		if err != nil {
			return nil, 0, err
		}
	}

	sortIdemSnapItems(items)
	w.putUint32(uint32(len(items)))
	for _, it := range items {
		w.putString(it.mk.accountID)
		w.putString(it.mk.key)
		w.buf = append(w.buf, it.ent.runID[:]...)
		w.putInt64(it.ent.expiresAtMS)
		w.putBool(it.ent.tombstoned)
	}
	return w.buf, safeLSN, nil
}

// Restore replaces all in-memory idempotency state from a Snapshot blob,
// persists a durable idem.snap file when SnapFS is configured, resets the WAL
// checkpoint and appends a durable RecShardReset, and updates term and
// committedLSN.
func (s *IdemStore) Restore(data []byte, term, snapLSN, prefixHash uint64) error {
	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}

	var items []idemSnapItem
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
		if uint64(count) > uint64(r.remaining()/idemSnapMinItemBytes) || count > math.MaxInt32 {
			return fmt.Errorf("%w: implausible idem snapshot entry count %d (remaining=%d)", ErrInvalidMessage, count, r.remaining())
		}
		items = make([]idemSnapItem, 0, count)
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
			items = append(items, idemSnapItem{
				mk: idemMapKey{accountID: acct, key: key},
				ent: idemEntry{
					runID:       runID,
					expiresAtMS: expMS,
					tombstoned:  tomb,
				},
			})
		}
		if err := r.checkDone(); err != nil {
			return err
		}
	}
	if s.pebble != nil {
		return s.installSnapshotPebbleLocked(items, term, snapLSN, prefixHash)
	}
	if err := s.installSnapshotLocked(items, term, snapLSN, prefixHash, true); err != nil {
		return err
	}
	if err := engine.RemoveInstallMarker(s.snapFS); err != nil {
		s.latchNeedsCatchupAndFence()
		return err
	}
	s.needsCatchup.Store(false)
	return nil
}

// installSnapshotLocked makes items the shard's state at snapLSN in idem.snap,
// in the WAL and in memory.  the caller locks reclaimMu and applyMu.
func (s *IdemStore) installSnapshotLocked(items []idemSnapItem, term, snapLSN, prefixHash uint64, reregisterWAL bool) (err error) {
	if s.snapFS == nil && (len(items) > 0 || snapLSN > 0) {
		return fmt.Errorf("cluster: cannot restore idem shard %d snapshot (lsn=%d entries=%d) without SnapFS", s.shardID, snapLSN, len(items))
	}

	// Stage and fsync idem.snap.tmp (including directory entry) and write the
	// durable install.inprogress marker BEFORE AppendShardReset, then append
	// the durable RecShardReset, promote idem.snap.tmp to idem.snap, and only
	// afterwards update the WAL coordinator checkpoint (with Restore removing
	// install.inprogress only after commitDiskSnapshotLocked succeeds).
	sim.BuggifyYield("idem.restore.before_stage")
	if s.snapFS != nil {
		if err := s.stageDiskSnapshotLocked(term, snapLSN, prefixHash, items); err != nil {
			return err
		}
		if err := engine.WriteInstallMarker(s.snapFS); err != nil {
			if errors.Is(err, engine.ErrInstallMarkerIndeterminate) {
				s.latchNeedsCatchupAndFence()
			}
			return err
		}
		// a successful standalone restore keeps its original fence state.
		// after an error the marker still blocks writes until the next restore.
		defer func() {
			if err != nil {
				s.latchNeedsCatchupAndFence()
			}
		}()
	}

	sim.BuggifyYield("idem.restore.after_stage_before_wal_reset")
	if reregisterWAL {
		s.ensureWALRegistered()
	}
	if s.wal != nil {
		if err := s.wal.AppendShardReset(s.shardID, term, snapLSN, prefixHash); err != nil {
			if s.snapFS != nil {
				_ = s.snapFS.Remove(idemSnapTmpFilename)
			}
			return err
		}
		if snapLSN > 0 {
			if err := s.wal.PersistCommittedLSN(s.shardID, snapLSN); err != nil {
				return err
			}
		}
	}

	sim.BuggifyYield("idem.restore.after_wal_reset_before_commit")
	if s.snapFS != nil {
		if err := s.commitDiskSnapshotLocked(); err != nil {
			return err
		}
		s.lastSnapLSN = snapLSN
	}

	if s.walCoord != nil {
		if snapLSN > 0 {
			s.walCoord.ResetShardCheckpoint(s.shardID, snapLSN+1)
		} else {
			s.walCoord.ResetShardCheckpoint(s.shardID, 0)
		}
	}

	s.clearAllStripes()
	clear(s.pendingReplicated)
	s.pendingReplicated = nil
	s.pendingMinLSN.Store(0)
	for _, it := range items {
		st := &s.stripes[idemStripeIndex(it.mk.accountID, it.mk.key)]
		st.mu.Lock()
		st.entries[it.mk] = it.ent
		st.mu.Unlock()
	}
	s.term.Store(term)
	s.appliedLSN.Store(snapLSN)
	s.committedLSN.Store(snapLSN)
	return nil
}

// sortIdemSnapItems puts items in (accountID, key) order.  two replicas with
// the same entries then write the same idem.snap and Snapshot bytes.
func sortIdemSnapItems(items []idemSnapItem) {
	slices.SortFunc(items, func(a, b idemSnapItem) int {
		if c := cmp.Compare(a.mk.accountID, b.mk.accountID); c != 0 {
			return c
		}
		return cmp.Compare(a.mk.key, b.mk.key)
	})
}

func (s *IdemStore) stageDiskSnapshotLocked(term, snapLSN, prefixHash uint64, items []idemSnapItem) error {
	if s.snapFS == nil {
		return nil
	}
	sortIdemSnapItems(items)
	w := newBinWriter(40 + len(items)*64)
	w.putUint32(idemDiskSnapMagic)
	w.putUint8(idemDiskSnapVersion)
	w.putUint64(term)
	w.putUint64(snapLSN)
	w.putUint64(prefixHash)
	w.putUint32(uint32(len(items)))
	for _, it := range items {
		w.putString(it.mk.accountID)
		w.putString(it.mk.key)
		w.buf = append(w.buf, it.ent.runID[:]...)
		w.putInt64(it.ent.expiresAtMS)
		w.putBool(it.ent.tombstoned)
	}
	checksum := crc32.Checksum(w.buf, idemSnapCRC32Table)
	w.putUint32(checksum)

	f, err := s.snapFS.Open(idemSnapTmpFilename)
	if err != nil {
		return fmt.Errorf("cluster: open %s: %w", idemSnapTmpFilename, err)
	}
	if err := f.Truncate(0); err != nil {
		_ = f.Close()
		return fmt.Errorf("cluster: truncate %s: %w", idemSnapTmpFilename, err)
	}
	if _, err := f.Pwrite(w.buf, 0); err != nil {
		_ = f.Close()
		return fmt.Errorf("cluster: write %s: %w", idemSnapTmpFilename, err)
	}
	if err := f.Fdatasync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("cluster: sync %s: %w", idemSnapTmpFilename, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("cluster: close %s: %w", idemSnapTmpFilename, err)
	}
	if err := s.snapFS.SyncDir(); err != nil {
		return fmt.Errorf("cluster: sync dir for %s: %w", idemSnapTmpFilename, err)
	}
	return nil
}

func (s *IdemStore) commitDiskSnapshotLocked() error {
	if s.snapFS == nil {
		return nil
	}
	if err := s.snapFS.Rename(idemSnapTmpFilename, idemSnapFilename); err != nil {
		return fmt.Errorf("cluster: rename %s: %w", idemSnapFilename, err)
	}
	if err := s.snapFS.SyncDir(); err != nil {
		return fmt.Errorf("cluster: sync dir for %s: %w", idemSnapFilename, err)
	}
	return nil
}

func (s *IdemStore) snapMatchesWALResetLocked(term, snapLSN, prefixHash uint64) bool {
	if s.wal == nil || snapLSN == 0 {
		return false
	}
	if rst, ok := s.wal.ShardResetAnchor(s.shardID); ok && rst.LSN > 0 {
		return rst.Term == term && rst.LSN == snapLSN && rst.PrefixHash == prefixHash
	}
	return false
}

func (s *IdemStore) loadDiskSnapshotLocked() (term, snapLSN, prefixHash uint64, items []idemSnapItem, found bool, promotedTmp bool, err error) {
	if s.snapFS == nil {
		return 0, 0, 0, nil, false, false, nil
	}
	names, err := s.snapFS.List()
	if err != nil {
		return 0, 0, 0, nil, false, false, fmt.Errorf("cluster: list idem snap dir: %w", err)
	}
	if slices.Contains(names, idemSnapTmpFilename) {
		if s.wal != nil {
			tmpTerm, tmpLSN, tmpHash, tmpItems, tmpErr := s.readDiskSnapshotFileLocked(idemSnapTmpFilename)
			if tmpErr == nil {
				matchesWAL := false
				if walSt, ok := s.wal.ShardState(s.shardID); ok && walSt.LastTerm == tmpTerm && walSt.DurableLSN == tmpLSN && walSt.PrefixHash == tmpHash {
					matchesWAL = true
				} else if s.snapMatchesWALResetLocked(tmpTerm, tmpLSN, tmpHash) {
					matchesWAL = true
				}
				if matchesWAL {
					if err := s.commitDiskSnapshotLocked(); err != nil {
						return 0, 0, 0, nil, false, false, err
					}
					return tmpTerm, tmpLSN, tmpHash, tmpItems, true, true, nil
				}
			} else if !errors.Is(tmpErr, ErrInvalidMessage) {
				// Propagate I/O errors without deleting idem.snap.tmp so a
				// transient read failure never destroys a recoverable snapshot.
				return 0, 0, 0, nil, false, false, tmpErr
			}
		}
		if err := s.snapFS.Remove(idemSnapTmpFilename); err != nil && !errors.Is(err, os.ErrNotExist) {
			return 0, 0, 0, nil, false, false, fmt.Errorf("cluster: remove stale %s: %w", idemSnapTmpFilename, err)
		}
		if err := s.snapFS.SyncDir(); err != nil {
			return 0, 0, 0, nil, false, false, fmt.Errorf("cluster: sync dir after removing %s: %w", idemSnapTmpFilename, err)
		}
	}
	if !slices.Contains(names, idemSnapFilename) {
		return 0, 0, 0, nil, false, false, nil
	}
	term, snapLSN, prefixHash, items, err = s.readDiskSnapshotFileLocked(idemSnapFilename)
	if err != nil {
		return 0, 0, 0, nil, false, false, err
	}
	return term, snapLSN, prefixHash, items, true, false, nil
}

func (s *IdemStore) readDiskSnapshotFileLocked(filename string) (term, snapLSN, prefixHash uint64, items []idemSnapItem, err error) {
	f, err := s.snapFS.Open(filename)
	if err != nil {
		return 0, 0, 0, nil, fmt.Errorf("cluster: open %s: %w", filename, err)
	}
	defer func() { _ = f.Close() }()

	sz, err := f.Size()
	if err != nil {
		return 0, 0, 0, nil, fmt.Errorf("cluster: stat %s: %w", filename, err)
	}
	const minSnapBytes = 4 + 1 + 8 + 8 + 8 + 4 + 4
	if sz < minSnapBytes {
		return 0, 0, 0, nil, fmt.Errorf("%w: truncated %s (%d bytes)", ErrInvalidMessage, filename, sz)
	}
	buf := make([]byte, sz)
	n, err := f.Pread(buf, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return 0, 0, 0, nil, fmt.Errorf("cluster: read %s: %w", filename, err)
	}
	if int64(n) != sz {
		return 0, 0, 0, nil, fmt.Errorf("%w: short read %s (%d < %d)", ErrInvalidMessage, filename, n, sz)
	}
	body := buf[:len(buf)-4]
	wantCRC := binary.LittleEndian.Uint32(buf[len(buf)-4:])
	gotCRC := crc32.Checksum(body, idemSnapCRC32Table)
	if gotCRC != wantCRC {
		return 0, 0, 0, nil, fmt.Errorf("%w: %s checksum mismatch (got 0x%x, want 0x%x)", ErrInvalidMessage, filename, gotCRC, wantCRC)
	}

	r := newBinReader(body)
	magic, err := r.getUint32()
	if err != nil {
		return 0, 0, 0, nil, err
	}
	if magic != idemDiskSnapMagic {
		return 0, 0, 0, nil, fmt.Errorf("%w: bad %s magic 0x%x", ErrInvalidMessage, filename, magic)
	}
	ver, err := r.getUint8()
	if err != nil {
		return 0, 0, 0, nil, err
	}
	if ver != idemDiskSnapVersion {
		return 0, 0, 0, nil, fmt.Errorf("%w: unsupported %s version %d", ErrInvalidMessage, filename, ver)
	}
	if term, err = r.getUint64(); err != nil {
		return 0, 0, 0, nil, err
	}
	if snapLSN, err = r.getUint64(); err != nil {
		return 0, 0, 0, nil, err
	}
	if prefixHash, err = r.getUint64(); err != nil {
		return 0, 0, 0, nil, err
	}
	count, err := r.getUint32()
	if err != nil {
		return 0, 0, 0, nil, err
	}
	if uint64(count) > uint64(r.remaining()/idemSnapMinItemBytes) || count > math.MaxInt32 {
		return 0, 0, 0, nil, fmt.Errorf("%w: implausible %s entry count %d (remaining=%d)", ErrInvalidMessage, filename, count, r.remaining())
	}
	items = make([]idemSnapItem, 0, count)
	for range count {
		acct, err := r.getString()
		if err != nil {
			return 0, 0, 0, nil, err
		}
		key, err := r.getString()
		if err != nil {
			return 0, 0, 0, nil, err
		}
		if r.remaining() < 16 {
			return 0, 0, 0, nil, fmt.Errorf("%w: truncated runID in %s", ErrInvalidMessage, filename)
		}
		var runID ulid.ULID
		copy(runID[:], r.b[r.off:r.off+16])
		r.off += 16
		expMS, err := r.getInt64()
		if err != nil {
			return 0, 0, 0, nil, err
		}
		tomb, err := r.getBool()
		if err != nil {
			return 0, 0, 0, nil, err
		}
		items = append(items, idemSnapItem{
			mk: idemMapKey{accountID: acct, key: key},
			ent: idemEntry{
				runID:       runID,
				expiresAtMS: expMS,
				tombstoned:  tomb,
			},
		})
	}
	if err := r.checkDone(); err != nil {
		return 0, 0, 0, nil, err
	}
	return term, snapLSN, prefixHash, items, nil
}

// beginSnapshotInstall keeps the shard fenced if the marker can survive
// a restart.  the next process discards local data when it finds the marker.
func (s *IdemStore) beginSnapshotInstall() error {
	var err error
	if s.pebble != nil {
		err = s.pebble.writeInstallMarker()
	} else {
		err = engine.WriteInstallMarker(s.snapFS)
	}
	if err == nil || errors.Is(err, engine.ErrInstallMarkerIndeterminate) {
		s.latchNeedsCatchupAndFence()
	}
	return err
}

// latchNeedsCatchupAndFence atomically latches needsCatchup and fenced under
// unfenceMu so a concurrent Unfence/UnfenceFollower cannot clear fenced after
// quarantine or an incomplete snapshot install latches it.
func (s *IdemStore) latchNeedsCatchupAndFence() {
	s.unfenceMu.Lock()
	s.needsCatchup.Store(true)
	s.fenced.Store(true)
	s.unfenceMu.Unlock()
}

// quarantineSnapLocked writes the install marker, moves idem.snap into
// quarantine and resets the shard to empty at LSN 0.  the marker is durable
// first, so after a crash at any step the next open reports NeedsCatchup and
// never loads the moved idem.snap.  bounded is a rebuild after a truncate.
func (s *IdemStore) quarantineSnapLocked(snapLSN, walLSN uint64, bounded bool) error {
	if err := s.beginSnapshotInstall(); err != nil {
		return err
	}
	level, cause := slog.LevelError, "wal_lost_or_damaged"
	if bounded {
		cause = "truncate"
	} else if s.wal != nil {
		if rst, ok := s.wal.ShardResetAnchor(s.shardID); ok && rst.LSN == walLSN {
			level, cause = slog.LevelInfo, "reset"
		}
	}
	err := sys.QuarantineFile(s.snapFS, idemSnapFilename, snapLSN, s.clock.Now(), level,
		"cause", cause, "fork", bounded, "shard_id", s.shardID, "snapshot_lsn", snapLSN, "wal_durable_lsn", walLSN)
	if err != nil {
		return err
	}
	return s.installSnapshotLocked(nil, 0, 0, 0, false)
}

func (s *IdemStore) resetIncompleteSnapshotLocked(snapFound bool, snapLSN, walLSN uint64, bounded bool) error {
	if snapFound {
		return s.quarantineSnapLocked(snapLSN, walLSN, bounded)
	}
	if err := s.beginSnapshotInstall(); err != nil {
		return err
	}
	return s.installSnapshotLocked(nil, 0, 0, 0, false)
}

// NeedsCatchup reports whether the store has the install marker.  a replica
// with the marker reports NeedsCatchup until a catchup Restore completes.
func (s *IdemStore) NeedsCatchup() bool {
	return s.needsCatchup.Load()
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
	if s.pebble != nil {
		return s.rebuildFromWALPebble(maxLSN, bounded)
	}
	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}

	var (
		snapTerm  uint64
		snapLSN   uint64
		snapHash  uint64
		snapItems []idemSnapItem
		snapFound bool
	)
	if s.snapFS != nil {
		marked, err := engine.HasInstallMarker(s.snapFS)
		if err != nil {
			return err
		}
		var promotedTmp bool
		snapTerm, snapLSN, snapHash, snapItems, snapFound, promotedTmp, err = s.loadDiskSnapshotLocked()
		if err != nil {
			return err
		}
		if marked {
			// If a previous Restore crashed after AppendShardReset with a
			// valid snapshot matching the WAL baseline (either promoted from
			// idem.snap.tmp or already committed to idem.snap), finish the
			// install cleanly by removing the marker — unless the shard was
			// forgotten in the WAL (e.g. stuck-fenced escalation), in which
			// case post-snapshot WAL records may already be reclaimed.
			walForgotten := s.wal != nil && s.wal.IsShardForgotten(s.shardID)
			if !walForgotten && snapFound && snapLSN > 0 && (promotedTmp || s.snapMatchesWALResetLocked(snapTerm, snapLSN, snapHash)) {
				if err := engine.RemoveInstallMarker(s.snapFS); err != nil {
					return err
				}
				s.needsCatchup.Store(false)
				marked = false
			} else {
				s.latchNeedsCatchupAndFence()
			}
		}
		if s.wal != nil {
			walSt, _ := s.wal.ShardState(s.shardID)
			if snapFound && snapLSN > walSt.DurableLSN {
				if err := s.quarantineSnapLocked(snapLSN, walSt.DurableLSN, bounded); err != nil {
					return err
				}
				if bounded {
					return fmt.Errorf("%w: idempotency snapshot lsn %d exceeds wal lsn %d", ErrNeedCatchup, snapLSN, walSt.DurableLSN)
				}
				snapTerm, snapLSN, snapItems, snapFound = 0, 0, nil, false
				marked = false
			}
			rst, hasRst := s.wal.ShardResetAnchor(s.shardID)
			ckpt := s.wal.Checkpoint(s.shardID)
			if (hasRst && rst.LSN > 0 && (!snapFound || snapLSN < rst.LSN)) ||
				(ckpt > 1 && (!snapFound || snapLSN+1 < ckpt)) {
				if err := s.resetIncompleteSnapshotLocked(snapFound, snapLSN, walSt.DurableLSN, bounded); err != nil {
					return err
				}
				if bounded {
					return fmt.Errorf("%w: idempotency snapshot behind wal baseline (snap=%d reset=%d ckpt=%d)", ErrNeedCatchup, snapLSN, rst.LSN, ckpt)
				}
				snapTerm, snapLSN, snapItems, snapFound = 0, 0, nil, false
				marked = false
			}
			if marked && ((snapFound && (snapLSN > 0 || len(snapItems) > 0)) || walSt.DurableLSN > 0) {
				if err := s.resetIncompleteSnapshotLocked(snapFound, snapLSN, walSt.DurableLSN, bounded); err != nil {
					return err
				}
				if bounded {
					return fmt.Errorf("%w: incomplete idempotency snapshot install marker present", ErrNeedCatchup)
				}
				snapTerm, snapLSN, snapItems, snapFound = 0, 0, nil, false
			}
		} else if marked && snapFound && (snapLSN > 0 || len(snapItems) > 0) {
			if err := s.resetIncompleteSnapshotLocked(snapFound, snapLSN, 0, bounded); err != nil {
				return err
			}
			snapTerm, snapLSN, snapItems, snapFound = 0, 0, nil, false
		}
		if snapFound && bounded && snapLSN > maxLSN {
			// The persisted snapshot already advanced past the requested
			// rollback point, so earlier WAL segments may have been reclaimed.
			// Refuse to skip the snapshot and silently wipe live keys; fence
			// and latch NeedsCatchup so callers fail closed until catchup.
			mErr := engine.WriteInstallMarker(s.snapFS)
			s.latchNeedsCatchupAndFence()
			err := fmt.Errorf("%w: idempotency snapshot lsn %d exceeds requested rollback lsn %d", ErrNeedCatchup, snapLSN, maxLSN)
			if mErr != nil {
				return errors.Join(err, mErr)
			}
			return err
		}
	}

	s.clearAllStripes()
	clear(s.pendingReplicated)
	s.pendingReplicated = nil
	s.pendingMinLSN.Store(0)
	var (
		lastLSN    uint64
		replayFrom uint64
	)
	if snapFound {
		for _, it := range snapItems {
			st := &s.stripes[idemStripeIndex(it.mk.accountID, it.mk.key)]
			st.mu.Lock()
			st.entries[it.mk] = it.ent
			st.mu.Unlock()
		}
		if snapTerm > s.term.Load() {
			s.term.Store(snapTerm)
		}
		lastLSN = snapLSN
		s.lastSnapLSN = snapLSN
		if snapLSN > 0 {
			replayFrom = snapLSN + 1
		}
	}
	if s.wal != nil {
		if err := s.wal.Flush(); err != nil {
			return err
		}
		if !bounded || maxLSN > 0 {
			fromLSN := max(s.wal.Checkpoint(s.shardID), replayFrom)
			if !bounded && s.commitTracking.Load() {
				// applyRecordMemory compares with this commit point to link
				// each replayed entry to the newest committed version of its key.
				s.committedLSN.Store(s.wal.CommittedLSN(s.shardID))
			}
			if !bounded || fromLSN <= maxLSN {
				err := s.wal.ReplayShardRange(s.shardID, fromLSN, maxLSN, func(rec wal.Record) error {
					if rec.LSN > lastLSN {
						lastLSN = rec.LSN
					}
					return s.applyRecordMemory(rec)
				})
				if err != nil {
					return err
				}
			}
		}
	}
	if bounded {
		// maxLSN is a truncation anchor and not a commit point.  replayed
		// records above the old commit point stay uncommitted until a later
		// batch from the primary commits past them.
		s.appliedLSN.Store(maxLSN)
		s.committedLSN.Store(min(s.committedLSN.Load(), maxLSN))
	} else {
		endLSN := max(lastLSN, s.DurableLSN())
		s.appliedLSN.Store(endLSN)
		if s.commitTracking.Load() && s.wal != nil {
			initCommit := s.wal.CommittedLSN(s.shardID)
			if ckpt := s.wal.Checkpoint(s.shardID); ckpt > 0 && ckpt-1 > initCommit {
				initCommit = ckpt - 1
			}
			if snapFound && snapLSN > initCommit {
				initCommit = snapLSN
			}
			if initCommit > endLSN {
				initCommit = endLSN
			}
			s.committedLSN.Store(initCommit)
			if initCommit > 0 {
				s.wal.RecordCommittedLSN(s.shardID, initCommit)
			}
		} else {
			s.committedLSN.Store(lastLSN)
		}
	}
	if s.getReadCommitWaiter() != nil || s.getReplicationHook() != nil {
		s.commitTracking.Store(true)
	}
	return nil
}

func (s *IdemStore) clearAllStripes() {
	for i := range s.stripes {
		st := &s.stripes[i]
		st.mu.Lock()
		clear(st.entries)
		st.mu.Unlock()
	}
	s.overlayCount.Store(0)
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

// Unfence sets the replication term and re-enables primary mutations. It
// refuses to unfence while needsCatchup is latched so a shard whose shared WAL
// floor was released can never serve as primary before full snapshot catchup.
func (s *IdemStore) Unfence(term uint64) {
	s.unfenceMu.Lock()
	defer s.unfenceMu.Unlock()
	if s.needsCatchup.Load() {
		return
	}
	s.ensureWALRegistered()
	s.replicaOnly.Store(false)
	s.term.Store(term)
	s.fenced.Store(false)
}

// UnfenceFollower clears the fenced flag for a follower.  Claim and Tombstone
// still fail until the next Unfence.  it does nothing when the store is not
// fenced, so a late call can not stop client writes on a primary that Unfence
// opened first.
func (s *IdemStore) UnfenceFollower(term uint64) {
	s.unfenceMu.Lock()
	defer s.unfenceMu.Unlock()
	if !s.fenced.Load() || s.needsCatchup.Load() {
		return
	}
	s.ensureWALRegistered()
	s.replicaOnly.Store(true)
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
	if !s.needsCatchup.Load() {
		s.ensureWALRegistered()
	}
	prev, _ := s.wal.ShardState(s.shardID)
	lsn, err := s.wal.AppendTermBarrier(s.shardID, term, prev.LastTerm, prev.DurableLSN)
	if err != nil {
		return 0, err
	}
	s.term.Store(term)
	applyTarget := lsn
	if pMin := s.pendingMinLSN.Load(); pMin > 0 {
		if capLSN := pMin - 1; applyTarget > capLSN {
			applyTarget = capLSN
		}
	}
	s.advanceAppliedLSN(applyTarget)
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

// AppliedLSN returns the highest WAL LSN applied to in-memory idempotency state.
func (s *IdemStore) AppliedLSN() uint64 {
	return s.appliedLSN.Load()
}

// DurableLSN returns the highest WAL LSN durably persisted for this shard.
func (s *IdemStore) DurableLSN() uint64 {
	if s.wal == nil {
		return 0
	}
	if s.wal.PerShardLSN() {
		return s.wal.ShardDurableLSN(s.shardID)
	}
	return s.wal.DurableLSN()
}

// CommittedLSN returns the highest WAL LSN confirmed committed on this shard.
func (s *IdemStore) CommittedLSN() uint64 {
	return s.committedLSN.Load()
}

// SetCommittedLSN monotonically advances the shard's committed LSN watermark.
func (s *IdemStore) SetCommittedLSN(lsn uint64) {
	s.advanceCommittedLSN(lsn)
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

// WipeDiskSnapshot removes any persisted on-disk idempotency snapshot files
// (idem.snap and idem.snap.tmp) so a decommissioned shard cannot reload stale
// state if re-assigned to this node later.
func (s *IdemStore) WipeDiskSnapshot() error {
	return s.wipeDiskSnapshot(true)
}

func (s *IdemStore) wipeDiskSnapshot(reopen bool) error {
	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.pebble != nil {
		return s.wipeDiskSnapshotPebbleLocked(reopen)
	}
	if s.snapFS == nil {
		return nil
	}
	var firstErr error
	for _, name := range []string{idemSnapFilename, idemSnapTmpFilename} {
		if err := s.snapFS.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) && firstErr == nil {
			firstErr = err
		}
	}
	if err := s.snapFS.SyncDir(); err != nil && firstErr == nil {
		firstErr = err
	}
	s.lastSnapLSN = 0
	return firstErr
}

// Close marks the store closed, drains any in-flight apply or WAL reclaim
// operation, and unregisters its shard from the shared WAL coordinator
// (without closing the shared WAL).
func (s *IdemStore) Close() error {
	s.fenced.Store(true)
	if s.pebble != nil {
		// Stop the background overlay flusher BEFORE acquiring reclaimMu so an
		// in-flight background persistCommitted can finish without deadlocking.
		s.pebble.stopFlusher()
	}
	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	s.stageMu.Lock()
	if !s.closed.CompareAndSwap(false, true) {
		s.stageMu.Unlock()
		return nil
	}
	s.stageMu.Unlock()
	clear(s.pendingReplicated)
	s.pendingReplicated = nil
	s.pendingMinLSN.Store(0)
	if s.walCoord != nil {
		s.walCoord.UnregisterShard(s.shardID)
	}
	if s.pebble != nil {
		return s.pebble.close()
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
		return 0, "", "", ulid.ULID{}, 0, fmt.Errorf("%w: truncated idem WAL payload", ErrInvalidMessage)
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
