package cluster

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log/slog"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/bloom"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/pebblecompaction"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/pebblesnap"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/storemetrics"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

const (
	// IdemPebbleSnapshotEngineTag identifies chunked Pebble checkpoint
	// snapshots for ShardKindIdem shards.
	IdemPebbleSnapshotEngineTag = "idem-pebble/1"

	idemPebbleDefaultCacheBytes      int64 = 64 << 20 // 64 MiB
	idemPebbleDefaultMemTableBytes   int64 = 8 << 20  // 8 MiB
	idemPebbleDefaultOverlayMaxItems       = 16384
	// idemPebbleHardOverlayMaxItems caps foreground Claim overlay growth (8x
	// the default flush-wake threshold) so a stalled Pebble backend cannot
	// cause unbounded Go heap growth.
	idemPebbleHardOverlayMaxItems = 131072
	idemPebbleFlushChunkSize      = 512
	// defaultIdemSweepBatchLimit caps keys scanned/deleted per SweepExpired pass.
	defaultIdemSweepBatchLimit = 2048
	// defaultIdemSweepTimeBudget caps wall-clock time per SweepExpired pass.
	defaultIdemSweepTimeBudget = 250 * time.Millisecond
	idemPebbleSweepChunkSize   = 512

	idemPebbleDataBlockBytes  = 32 << 10
	idemPebbleIndexBlockBytes = 256 << 10
	idemPebbleBloomBitsPerKey = 10

	idemPebblePrefixPrimary byte = 0x00
	idemPebblePrefixExpiry  byte = 0x01
	idemPebblePrefixMeta    byte = 0x02

	idemPebblePrimaryValLen  = 25 // [runID:16][expiresAtMS:8 LE][flags:1]
	idemPebbleMetaValLen     = 24 // [term:8 LE][appliedLSN:8 LE][prefixHash:8 LE]
	idemPebbleFlagTombstoned = byte(0x01)
)

var idemPebbleMetaKey = []byte{idemPebblePrefixMeta, 'a', 'p', 'p', 'l', 'i', 'e', 'd', '_', 'l', 's', 'n'}

// idemQuietLogger suppresses Pebble's routine informational open/compaction
// messages while forwarding errors and fatal errors to Pebble's default logger.
type idemQuietLogger struct{}

func (idemQuietLogger) Infof(string, ...any) {}

func (idemQuietLogger) Errorf(format string, args ...any) {
	pebble.DefaultLogger.Errorf(format, args...)
}

func (idemQuietLogger) Fatalf(format string, args ...any) {
	pebble.DefaultLogger.Fatalf(format, args...)
}

// -----------------------------------------------------------------------------
// Key and value encoding
// -----------------------------------------------------------------------------

func encodeOrderedInt64(v int64) uint64 {
	return uint64(v) ^ (1 << 63)
}

func decodeOrderedInt64(u uint64) int64 {
	return int64(u ^ (1 << 63))
}

func encodeIdemPrimaryKey(dst []byte, accountID, key string) []byte {
	need := 1 + 4 + len(accountID) + len(key)
	if cap(dst) < need {
		dst = make([]byte, 0, need)
	} else {
		dst = dst[:0]
	}
	dst = append(dst, idemPebblePrefixPrimary)
	dst = binary.BigEndian.AppendUint32(dst, uint32(len(accountID)))
	dst = append(dst, accountID...)
	dst = append(dst, key...)
	return dst
}

func decodeIdemPrimaryKey(raw []byte) (accountID, key string, ok bool) {
	if len(raw) < 5 || raw[0] != idemPebblePrefixPrimary {
		return "", "", false
	}
	acctLen := int(binary.BigEndian.Uint32(raw[1:5]))
	if acctLen < 0 || 5+acctLen > len(raw) {
		return "", "", false
	}
	return string(raw[5 : 5+acctLen]), string(raw[5+acctLen:]), true
}

func encodeIdemPrimaryVal(buf *[idemPebblePrimaryValLen]byte, ent idemEntry) {
	copy(buf[:16], ent.runID[:])
	binary.LittleEndian.PutUint64(buf[16:24], uint64(ent.expiresAtMS))
	if ent.tombstoned {
		buf[24] = idemPebbleFlagTombstoned
	} else {
		buf[24] = 0
	}
}

func decodeIdemPrimaryVal(raw []byte) (idemEntry, error) {
	if len(raw) != idemPebblePrimaryValLen {
		return idemEntry{}, fmt.Errorf("%w: invalid idem pebble value length %d", ErrInvalidMessage, len(raw))
	}
	var ent idemEntry
	copy(ent.runID[:], raw[:16])
	ent.expiresAtMS = int64(binary.LittleEndian.Uint64(raw[16:24]))
	ent.tombstoned = (raw[24] & idemPebbleFlagTombstoned) != 0
	return ent, nil
}

func encodeIdemExpiryKey(dst []byte, expiresAtMS int64, accountID, key string) []byte {
	need := 1 + 8 + 4 + len(accountID) + len(key)
	if cap(dst) < need {
		dst = make([]byte, 0, need)
	} else {
		dst = dst[:0]
	}
	dst = append(dst, idemPebblePrefixExpiry)
	dst = binary.BigEndian.AppendUint64(dst, encodeOrderedInt64(expiresAtMS))
	dst = binary.BigEndian.AppendUint32(dst, uint32(len(accountID)))
	dst = append(dst, accountID...)
	dst = append(dst, key...)
	return dst
}

func decodeIdemExpiryKey(raw []byte) (expiresAtMS int64, accountID, key string, ok bool) {
	if len(raw) < 13 || raw[0] != idemPebblePrefixExpiry {
		return 0, "", "", false
	}
	expMS := decodeOrderedInt64(binary.BigEndian.Uint64(raw[1:9]))
	acctLen := int(binary.BigEndian.Uint32(raw[9:13]))
	if acctLen < 0 || 13+acctLen > len(raw) {
		return 0, "", "", false
	}
	return expMS, string(raw[13 : 13+acctLen]), string(raw[13+acctLen:]), true
}

func encodeIdemExpiryUpperBound(cutoffMS int64) []byte {
	if cutoffMS == math.MaxInt64 {
		return []byte{idemPebblePrefixMeta}
	}
	var out [9]byte
	out[0] = idemPebblePrefixExpiry
	binary.BigEndian.PutUint64(out[1:9], encodeOrderedInt64(cutoffMS+1))
	return out[:]
}

func encodeIdemMetaVal(buf *[idemPebbleMetaValLen]byte, term, appliedLSN, prefixHash uint64) {
	binary.LittleEndian.PutUint64(buf[0:8], term)
	binary.LittleEndian.PutUint64(buf[8:16], appliedLSN)
	binary.LittleEndian.PutUint64(buf[16:24], prefixHash)
}

func decodeIdemMetaVal(raw []byte) (term, appliedLSN, prefixHash uint64, err error) {
	if len(raw) != idemPebbleMetaValLen {
		return 0, 0, 0, fmt.Errorf("%w: invalid idem pebble meta length %d", ErrInvalidMessage, len(raw))
	}
	return binary.LittleEndian.Uint64(raw[0:8]),
		binary.LittleEndian.Uint64(raw[8:16]),
		binary.LittleEndian.Uint64(raw[16:24]),
		nil
}

// -----------------------------------------------------------------------------
// Pebble backend struct & lifecycle
// -----------------------------------------------------------------------------

type idemPebbleBackend struct {
	shardID             uint32
	clock               sys.Clock
	logger              *slog.Logger
	dir                 string
	fs                  vfs.FS
	mgr                 *pebblesnap.Manager
	compactions         *pebblecompaction.Scheduler
	cache               *pebble.Cache
	ownedCache          *pebble.Cache
	memTableBytes       uint64
	overlayMaxItems     int
	hardOverlayMaxItems int

	// Lock order with IdemStore and shard.Runtime locks:
	//   RuntimeReclaim -> RuntimeApply -> stripes[i].mu -> writeMu -> dbMu
	writeMu sync.Mutex
	dbMu    sync.RWMutex
	db      *pebble.DB

	// sweepCursor persists the expiry-index resume cursor across bounded
	// SweepExpired passes. Protected by Runtime.reclaimMu.
	sweepCursor []byte

	appliedMemLSN  atomic.Uint64
	appliedMemTerm atomic.Uint64
	appliedMemHash atomic.Uint64
	persistedLSN   atomic.Uint64
	persistedTerm  atomic.Uint64
	persistedHash  atomic.Uint64
	dirtyMem       atomic.Bool
	hasPrimaryKeys atomic.Bool

	// Lock-free health counters & rate limiters for persist errors and Pebble
	// EventListener callbacks.
	persistErrors     atomic.Uint64
	lastPersistErrMsg atomic.Pointer[string]
	compactionErrors  atomic.Uint64
	flushErrors       atomic.Uint64
	otherBgErrors     atomic.Uint64
	writeStallTotal   atomic.Uint64
	writeStallActive  atomic.Int32
	lastBgErrMsg      atomic.Pointer[string]
	bgFatalErr        atomic.Pointer[error]
	onFatalErr        atomic.Pointer[func(error)]

	bgJobMu                sync.Mutex
	pendingCategorizedErrs []error

	persistErrWarn   storemetrics.WarnLimiter
	overlayFullWarn  storemetrics.WarnLimiter
	compactionErrLog storemetrics.WarnLimiter
	flushErrLog      storemetrics.WarnLimiter
	otherBgErrLog    storemetrics.WarnLimiter
	writeStallLog    storemetrics.WarnLimiter

	flushWake     chan struct{}
	flushStop     chan struct{}
	flushDone     chan struct{}
	flushStopOnce sync.Once

	instanceID atomic.Uint64
}

func newIdemPebbleBackend(cfg IdemStoreConfig, clk sys.Clock) (*idemPebbleBackend, error) {
	mgr, err := pebblesnap.NewManagerWithLogger(cfg.PebbleDir, cfg.PebbleFS, cfg.Logger)
	if err != nil {
		return nil, fmt.Errorf("cluster: IdemStoreConfig.PebbleDir must be a non-root directory (got %q): %w", cfg.PebbleDir, statestore.ErrInvalidArg)
	}
	fs := mgr.FS()
	dir := mgr.Dir()

	var (
		cache      *pebble.Cache
		ownedCache *pebble.Cache
	)
	if cfg.PebbleSharedCache != nil {
		cache = cfg.PebbleSharedCache
	} else {
		cacheBytes := cfg.PebbleCacheBytes
		if cacheBytes <= 0 {
			cacheBytes = idemPebbleDefaultCacheBytes
		}
		ownedCache = pebble.NewCache(cacheBytes)
		cache = ownedCache
	}

	memTableBytes := cfg.PebbleMemTableBytes
	if memTableBytes <= 0 {
		memTableBytes = idemPebbleDefaultMemTableBytes
	}

	overlayMax := cfg.PebbleOverlayMaxItems
	if overlayMax <= 0 {
		overlayMax = idemPebbleDefaultOverlayMaxItems
	}

	hardOverlayMax := cfg.PebbleHardOverlayMaxItems
	if hardOverlayMax <= 0 {
		hardOverlayMax = max(idemPebbleHardOverlayMaxItems, overlayMax*8)
	}

	return &idemPebbleBackend{
		shardID:             cfg.ShardID,
		clock:               clk,
		logger:              cfg.Logger,
		dir:                 dir,
		fs:                  fs,
		mgr:                 mgr,
		compactions:         cfg.PebbleCompactions,
		cache:               cache,
		ownedCache:          ownedCache,
		memTableBytes:       uint64(memTableBytes),
		overlayMaxItems:     overlayMax,
		hardOverlayMaxItems: hardOverlayMax,
	}, nil
}

func (p *idemPebbleBackend) parentDir() string      { return p.mgr.ParentDir() }
func (p *idemPebbleBackend) installDirPath() string { return p.mgr.InstallDirPath() }

func (p *idemPebbleBackend) clockTimes() (time.Duration, time.Time) {
	return p.clock.MonoNow(), p.clock.Now()
}

func isIgnoredIdemPebbleFlushErr(err error) bool {
	// Pebble reports an unexported empty-table sentinel in FlushEnd when a
	// successful flush produces zero output sstables.
	return err == nil || err.Error() == "pebble: empty table"
}

func isIgnoredIdemPebbleCompactionErr(err error) bool {
	return err == nil || errors.Is(err, pebble.ErrCancelledCompaction)
}

func (p *idemPebbleBackend) appendCategorizedErrLocked(err error) {
	const maxPendingCategorizedErrs = 16
	if len(p.pendingCategorizedErrs) >= maxPendingCategorizedErrs {
		copy(p.pendingCategorizedErrs, p.pendingCategorizedErrs[1:])
		p.pendingCategorizedErrs[len(p.pendingCategorizedErrs)-1] = err
		return
	}
	p.pendingCategorizedErrs = append(p.pendingCategorizedErrs, err)
}

func (p *idemPebbleBackend) consumeCategorizedBgError(err error) bool {
	p.bgJobMu.Lock()
	defer p.bgJobMu.Unlock()
	for i, pending := range p.pendingCategorizedErrs {
		if errors.Is(err, pending) || err.Error() == pending.Error() {
			p.pendingCategorizedErrs = append(p.pendingCategorizedErrs[:i], p.pendingCategorizedErrs[i+1:]...)
			return true
		}
	}
	return false
}

func (p *idemPebbleBackend) setLastBgErrMsg(err error) {
	if err == nil {
		return
	}
	msg := err.Error()
	p.lastBgErrMsg.Store(&msg)
	if p.bgFatalErr.Load() == nil && !errors.Is(err, pebble.ErrClosed) {
		e := err
		if p.bgFatalErr.CompareAndSwap(nil, &e) {
			if fn := p.onFatalErr.Load(); fn != nil && *fn != nil {
				(*fn)(e)
			}
		}
	}
}

func (p *idemPebbleBackend) backgroundError() error {
	if ep := p.bgFatalErr.Load(); ep != nil {
		return *ep
	}
	return nil
}

func (p *idemPebbleBackend) onBackgroundError(err error) {
	if err == nil {
		return
	}
	if p.consumeCategorizedBgError(err) {
		return
	}
	p.otherBgErrors.Add(1)
	p.setLastBgErrMsg(err)
	mono, wall := p.clockTimes()
	if shouldLog, consecutive, suppressed := p.otherBgErrLog.Fail(mono, wall, err); shouldLog {
		defaultLogger(p.logger).Error("cluster: idem pebble background error",
			"shard_id", p.shardID,
			"err", err,
			"consecutive", consecutive,
			"suppressed", suppressed,
		)
	}
}

func (p *idemPebbleBackend) onCompactionEnd(info pebble.CompactionInfo) {
	if isIgnoredIdemPebbleCompactionErr(info.Err) {
		if info.Err == nil {
			p.compactionErrLog.Succeed()
		}
		return
	}
	p.bgJobMu.Lock()
	p.appendCategorizedErrLocked(info.Err)
	p.bgJobMu.Unlock()
	p.compactionErrors.Add(1)
	p.setLastBgErrMsg(info.Err)
	mono, wall := p.clockTimes()
	if shouldLog, consecutive, suppressed := p.compactionErrLog.Fail(mono, wall, info.Err); shouldLog {
		defaultLogger(p.logger).Error("cluster: idem pebble compaction error",
			"shard_id", p.shardID,
			"job_id", info.JobID,
			"err", info.Err,
			"consecutive", consecutive,
			"suppressed", suppressed,
		)
	}
}

func (p *idemPebbleBackend) onFlushEnd(info pebble.FlushInfo) {
	if isIgnoredIdemPebbleFlushErr(info.Err) {
		p.flushErrLog.Succeed()
		return
	}
	p.bgJobMu.Lock()
	p.appendCategorizedErrLocked(info.Err)
	p.bgJobMu.Unlock()
	p.flushErrors.Add(1)
	p.setLastBgErrMsg(info.Err)
	mono, wall := p.clockTimes()
	if shouldLog, consecutive, suppressed := p.flushErrLog.Fail(mono, wall, info.Err); shouldLog {
		defaultLogger(p.logger).Error("cluster: idem pebble flush error",
			"shard_id", p.shardID,
			"job_id", info.JobID,
			"err", info.Err,
			"consecutive", consecutive,
			"suppressed", suppressed,
		)
	}
}

func (p *idemPebbleBackend) onWriteStallBegin(info pebble.WriteStallBeginInfo) {
	active := p.writeStallActive.Add(1)
	p.writeStallTotal.Add(1)
	mono, wall := p.clockTimes()
	if shouldLog, consecutive, suppressed := p.writeStallLog.Fail(mono, wall, errors.New(info.Reason)); shouldLog {
		defaultLogger(p.logger).Warn("cluster: idem pebble write stall begin",
			"shard_id", p.shardID,
			"reason", info.Reason,
			"active_stalls", active,
			"consecutive", consecutive,
			"suppressed", suppressed,
		)
	}
}

func (p *idemPebbleBackend) onWriteStallEnd() {
	for {
		cur := p.writeStallActive.Load()
		if cur <= 0 || p.writeStallActive.CompareAndSwap(cur, cur-1) {
			break
		}
	}
	if p.writeStallActive.Load() == 0 {
		p.writeStallLog.Succeed()
	}
}

func (p *idemPebbleBackend) recordPersistErr(err error) {
	if err == nil || errors.Is(err, engine.ErrEngineClosed) || errors.Is(err, engine.ErrFenced) {
		return
	}
	p.persistErrors.Add(1)
	msg := err.Error()
	p.lastPersistErrMsg.Store(&msg)
	mono, wall := p.clockTimes()
	if shouldLog, consecutive, suppressed := p.persistErrWarn.Fail(mono, wall, err); shouldLog {
		defaultLogger(p.logger).Warn("cluster: idem overlay persist failed",
			"shard_id", p.shardID,
			"err", err,
			"consecutive", consecutive,
			"suppressed", suppressed,
		)
	}
}

func (p *idemPebbleBackend) clearPersistErr() {
	p.persistErrWarn.Succeed()
}

func (p *idemPebbleBackend) pebbleOptions(mustExist bool) *pebble.Options {
	po := &pebble.Options{
		FS:                 p.fs,
		Cache:              p.cache,
		DisableWAL:         true,
		ErrorIfNotExists:   mustExist,
		FormatMajorVersion: pebble.FormatNewest,
		Logger:             idemQuietLogger{},
		MemTableSize:       p.memTableBytes,
		EventListener: &pebble.EventListener{
			BackgroundError: func(err error) {
				p.onBackgroundError(err)
			},
			CompactionEnd: func(info pebble.CompactionInfo) {
				p.onCompactionEnd(info)
			},
			FlushEnd: func(info pebble.FlushInfo) {
				p.onFlushEnd(info)
			},
			WriteStallBegin: func(info pebble.WriteStallBeginInfo) {
				p.onWriteStallBegin(info)
			},
			WriteStallEnd: func() {
				p.onWriteStallEnd()
			},
		},
	}
	po.Levels[0].BlockSize = idemPebbleDataBlockBytes
	po.Levels[0].IndexBlockSize = idemPebbleIndexBlockBytes
	po.Levels[0].FilterPolicy = bloom.FilterPolicy(idemPebbleBloomBitsPerKey)
	return po
}

func readIdemPebbleMeta(db *pebble.DB) (term, appliedLSN, prefixHash uint64, err error) {
	v, closer, err := db.Get(idemPebbleMetaKey)
	if errors.Is(err, pebble.ErrNotFound) {
		return 0, 0, 0, nil
	}
	if err != nil {
		return 0, 0, 0, err
	}
	defer func() { _ = closer.Close() }()
	return decodeIdemMetaVal(v)
}

func (p *idemPebbleBackend) openDB(mustExist bool) (*pebble.DB, uint64, uint64, uint64, error) {
	if !mustExist {
		if err := sys.MkdirAllSynced(pebblesnap.VFSDirs{FS: p.fs}, p.parentDir()); err != nil {
			return nil, 0, 0, 0, fmt.Errorf("cluster: mkdir idem pebble parent dir: %w", err)
		}
		if err := p.mgr.EnsureInitialized(func(initDir string) error {
			initDB, err := p.compactions.Open(initDir, p.pebbleOptions(false))
			if err != nil {
				return fmt.Errorf("cluster: init idem pebble db %s: %w", initDir, err)
			}
			if err := initDB.Close(); err != nil {
				return fmt.Errorf("cluster: close staged idem pebble db: %w", err)
			}
			return nil
		}); err != nil {
			return nil, 0, 0, 0, err
		}
	}

	db, err := p.compactions.Open(p.dir, p.pebbleOptions(mustExist))
	if err != nil {
		return nil, 0, 0, 0, fmt.Errorf("cluster: open idem pebble db %s: %w", p.dir, err)
	}
	term, lsn, hash, err := readIdemPebbleMeta(db)
	if err != nil {
		_ = db.Close()
		return nil, 0, 0, 0, fmt.Errorf("cluster: read idem pebble meta %s: %w", p.dir, err)
	}
	p.mgr.RotateInstanceID()
	p.instanceID.Store(nextSnapshotInstanceID())
	return db, term, lsn, hash, nil
}

// readStagedMeta opens the staged snapshot directory read-only to inspect its
// applied metadata before CommitInstall replaces the live Pebble directory.
func (p *idemPebbleBackend) readStagedMeta() (term, lsn, hash uint64, err error) {
	installDir := p.mgr.InstallDirPath()
	roOpts := &pebble.Options{
		FS:                 p.fs,
		Cache:              p.cache,
		DisableWAL:         true,
		ErrorIfNotExists:   true,
		ReadOnly:           true,
		FormatMajorVersion: pebble.FormatNewest,
		Logger:             idemQuietLogger{},
	}
	roDB, err := p.compactions.Open(installDir, roOpts)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("cluster: open staged idem pebble db %s: %w", installDir, err)
	}
	term, lsn, hash, metaErr := readIdemPebbleMeta(roDB)
	closeErr := roDB.Close()
	if metaErr != nil {
		return 0, 0, 0, fmt.Errorf("cluster: read staged idem pebble meta %s: %w", installDir, metaErr)
	}
	if closeErr != nil {
		return 0, 0, 0, fmt.Errorf("cluster: close staged idem pebble db %s: %w", installDir, closeErr)
	}
	return term, lsn, hash, nil
}

func (p *idemPebbleBackend) setMetaState(term, lsn, hash uint64) {
	p.appliedMemLSN.Store(lsn)
	p.appliedMemTerm.Store(term)
	p.appliedMemHash.Store(hash)
	p.persistedLSN.Store(lsn)
	p.persistedTerm.Store(term)
	p.persistedHash.Store(hash)
	p.dirtyMem.Store(false)
}

func (p *idemPebbleBackend) stopFlusher() {
	if p == nil || p.flushStop == nil {
		return
	}
	p.flushStopOnce.Do(func() {
		close(p.flushStop)
	})
	if p.flushDone != nil {
		<-p.flushDone
	}
}

func (p *idemPebbleBackend) getLocked(mk idemMapKey) (idemEntry, bool, error) {
	if p.db == nil {
		return idemEntry{}, false, engine.ErrFenced
	}
	var stackBuf [128]byte
	k := encodeIdemPrimaryKey(stackBuf[:0], mk.accountID, mk.key)
	v, closer, err := p.db.Get(k)
	if errors.Is(err, pebble.ErrNotFound) {
		return idemEntry{}, false, nil
	}
	if err != nil {
		return idemEntry{}, false, err
	}
	ent, decErr := decodeIdemPrimaryVal(v)
	closeErr := closer.Close()
	if decErr != nil {
		return idemEntry{}, false, decErr
	}
	if closeErr != nil {
		return idemEntry{}, false, closeErr
	}
	return ent, true, nil
}

func (p *idemPebbleBackend) get(mk idemMapKey) (idemEntry, bool, error) {
	p.dbMu.RLock()
	defer p.dbMu.RUnlock()
	return p.getLocked(mk)
}

func (p *idemPebbleBackend) hasAnyPrimaryKeyLocked() (bool, error) {
	p.dbMu.RLock()
	defer p.dbMu.RUnlock()
	if p.db == nil {
		return false, nil
	}
	iter, err := p.db.NewIter(&pebble.IterOptions{
		LowerBound: []byte{idemPebblePrefixPrimary},
		UpperBound: []byte{idemPebblePrefixExpiry},
	})
	if err != nil {
		return false, err
	}
	has := iter.First()
	iterErr := iter.Error()
	closeErr := iter.Close()
	if iterErr != nil {
		return false, iterErr
	}
	if closeErr != nil {
		return false, closeErr
	}
	return has, nil
}

func (p *idemPebbleBackend) hasInstallMarker() (bool, error) {
	return p.mgr.HasInstallMarker()
}

func (p *idemPebbleBackend) writeInstallMarker() error {
	return wrapIdemInstallMarkerErr(p.mgr.WriteInstallMarker())
}

func (p *idemPebbleBackend) removeInstallMarker() error {
	return wrapIdemInstallMarkerErr(p.mgr.RemoveInstallMarker())
}

func (p *idemPebbleBackend) hasLocalData() (bool, error) {
	return p.mgr.HasLocalData()
}

func (p *idemPebbleBackend) wipeLocal() error {
	p.instanceID.Store(0)
	return p.mgr.WipeLocal()
}

func (p *idemPebbleBackend) quarantine(lsn uint64, now time.Time, level slog.Level, attrs ...any) error {
	p.instanceID.Store(0)
	return p.mgr.Quarantine(p.dir, lsn, now, level, attrs...)
}

func (p *idemPebbleBackend) closeDBLocked() error {
	p.instanceID.Store(0)
	p.dbMu.Lock()
	db := p.db
	p.db = nil
	p.dbMu.Unlock()
	if db == nil {
		return nil
	}
	return db.Close()
}

func (p *idemPebbleBackend) close() error {
	p.instanceID.Store(0)

	p.writeMu.Lock()
	err := p.closeDBLocked()
	p.writeMu.Unlock()

	if mgrErr := p.mgr.Close(); mgrErr != nil && err == nil {
		err = mgrErr
	}

	if p.ownedCache != nil {
		p.ownedCache.Unref()
		p.ownedCache = nil
	}
	return err
}

// -----------------------------------------------------------------------------
// IdemStore Pebble persistence, sweep, recovery, and overlay helpers
// -----------------------------------------------------------------------------

// startPebbleOverlayFlusher starts a single background worker goroutine that
// drains committed overlay entries into Pebble's memtable when signaled by
// maybePersistOverlay, keeping hot client/follower apply paths free of disk I/O.
func (s *IdemStore) startPebbleOverlayFlusher() {
	p := s.pebble
	if p == nil {
		return
	}
	p.flushWake = make(chan struct{}, 1)
	p.flushStop = make(chan struct{})
	p.flushDone = make(chan struct{})
	go func() {
		defer close(p.flushDone)
		for {
			select {
			case <-p.flushStop:
				return
			case <-p.flushWake:
				for {
					if s.rt.Closed() {
						return
					}
					if s.rt.Fenced() || s.rt.NeedsCatchup() || s.rt.Installing() || s.rt.UnhealthyError() != nil {
						break
					}
					before := s.overlayCount.Load()
					if before < int64(p.overlayMaxItems) {
						break
					}
					if s.wal != nil && s.rt.AppliedLSN() <= p.appliedMemLSN.Load() {
						break
					}
					if _, err := s.persistCommitted(false, false, false); err != nil {
						break
					}
					// Stop if the drain made no progress (e.g. entries are
					// pinned by an active SnapshotUpTo).
					if s.overlayCount.Load() >= before {
						break
					}
				}
			}
		}
	}()
}

// PersistCommitted flushes committed stripe-overlay entries into Pebble SSTs on
// disk and evicts persisted entries from the in-memory overlay. It is a no-op
// when the store uses the in-memory backend.
func (s *IdemStore) PersistCommitted() error {
	if s.pebble == nil {
		return nil
	}
	if s.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if err := s.rt.UnhealthyError(); err != nil {
		return err
	}
	if s.rt.Fenced() || s.rt.NeedsCatchup() || s.rt.Installing() {
		return nil
	}
	if err := s.drainCommittedToApplied(context.Background(), s.rt.CommittedLSN()); err != nil {
		return mapIdemShardErr(err)
	}
	_, err := s.persistCommitted(false, false, true)
	return err
}

func (s *IdemStore) maybePersistOverlay() {
	p := s.pebble
	if p == nil || p.flushWake == nil || s.rt == nil ||
		s.rt.Closed() || s.rt.Fenced() || s.rt.NeedsCatchup() || s.rt.Installing() || s.rt.UnhealthyError() != nil {
		return
	}
	if s.overlayCount.Load() < int64(p.overlayMaxItems) {
		return
	}
	if s.wal != nil && s.rt.AppliedLSN() <= p.appliedMemLSN.Load() {
		return
	}
	select {
	case p.flushWake <- struct{}{}:
	default:
	}
}

func (s *IdemStore) resolveWALMetaAtLSN(targetLSN, durableLSN, tipTerm, tipHash uint64) (term, prefixHash uint64, err error) {
	if s.wal == nil || targetLSN == 0 {
		return 0, 0, nil
	}
	if targetLSN == durableLSN {
		return tipTerm, tipHash, nil
	}
	if rst, ok := s.wal.ShardResetAnchor(s.shardID); ok && rst.LSN == targetLSN {
		return rst.Term, rst.PrefixHash, nil
	}
	var found bool
	if err := s.wal.ReplayShardRange(s.shardID, targetLSN, targetLSN, func(rec wal.Record) error {
		term, prefixHash, found = rec.Term, rec.PrefixHash, true
		return nil
	}); err != nil {
		return 0, 0, err
	}
	if !found {
		return 0, 0, fmt.Errorf("cluster: idem shard %d has no wal record at lsn %d", s.shardID, targetLSN)
	}
	return term, prefixHash, nil
}

// persistCommitted drains committed overlay entries into Pebble, optionally
// flushing SSTs to disk (syncFlush) and optionally advancing the WAL reclaim
// floor (updateWALCheckpoint). All WAL commit persistence and checkpoint floor
// updates execute inside shard.Runtime.
func (s *IdemStore) persistCommitted(allowFenced bool, updateWALCheckpoint bool, syncFlush bool) (uint64, error) {
	p := s.pebble
	if p == nil {
		return 0, nil
	}
	if s.rt.Closed() {
		return 0, engine.ErrEngineClosed
	}
	if err := s.rt.UnhealthyError(); err != nil {
		return p.persistedLSN.Load(), err
	}

	if updateWALCheckpoint {
		if err := s.ReclaimWALContext(context.Background()); err != nil {
			p.recordPersistErr(err)
			return p.persistedLSN.Load(), err
		}
		p.clearPersistErr()
		return p.persistedLSN.Load(), nil
	}

	if syncFlush && !allowFenced {
		if s.wal != nil {
			if target := min(s.rt.AppliedLSN(), s.rt.CommittedLSN(), s.rt.DurableLSN()); target > 0 {
				if err := s.rt.PersistCommit(target); err != nil {
					p.recordPersistErr(err)
					return p.persistedLSN.Load(), mapIdemShardErr(err)
				}
			}
		}
		var (
			persisted uint64
			drainErr  error
		)
		err := s.rt.WithReclaim(func() error {
			upTo := min(s.rt.AppliedLSN(), s.rt.PersistedCommittedLSN(), s.rt.CommittedLSN(), s.rt.DurableLSN())
			persisted, drainErr = s.drainOverlayToPebbleReclaimLocked(upTo, false, true)
			if drainErr == nil && persisted > 0 {
				s.rt.AdvanceCheckpointLSN(persisted)
			}
			return drainErr
		})
		if err != nil {
			p.recordPersistErr(err)
			s.rt.RecordEngineOpError(err)
			return p.persistedLSN.Load(), mapIdemShardErr(err)
		}
		p.clearPersistErr()
		return persisted, nil
	}

	// Non-flushing background overlay drain or allowFenced snapshot flush:
	// persist committed watermark in wal.ckpt via shard.Runtime BEFORE writing
	// records into Pebble so Pebble never contains entries above wal.CommittedLSN.
	if s.wal != nil {
		if target := min(s.rt.AppliedLSN(), s.rt.CommittedLSN(), s.rt.DurableLSN()); target > s.rt.PersistedCommittedLSN() {
			if err := s.rt.PersistCommit(target); err != nil {
				p.recordPersistErr(err)
				return p.persistedLSN.Load(), mapIdemShardErr(err)
			}
		}
	}

	var persisted uint64
	err := s.rt.WithReclaim(func() error {
		upTo := min(s.rt.AppliedLSN(), s.rt.PersistedCommittedLSN(), s.rt.CommittedLSN(), s.rt.DurableLSN())
		var drainErr error
		persisted, drainErr = s.drainOverlayToPebbleReclaimLocked(upTo, allowFenced, syncFlush)
		if drainErr == nil && syncFlush && persisted > 0 {
			s.rt.AdvanceCheckpointLSN(persisted)
		}
		return drainErr
	})
	if err != nil {
		p.recordPersistErr(err)
		s.rt.RecordEngineOpError(err)
		return p.persistedLSN.Load(), mapIdemShardErr(err)
	}
	p.clearPersistErr()
	return persisted, nil
}

// drainOverlayToPebbleReclaimLocked drains committed overlay entries through
// upTo into Pebble, optionally flushes SSTs to disk (syncFlush), and evicts
// drained entries from the stripe overlay.  the caller locks Runtime.reclaimMu.
func (s *IdemStore) drainOverlayToPebbleReclaimLocked(upTo uint64, allowFenced bool, syncFlush bool) (uint64, error) {
	p := s.pebble
	if s.rt.Closed() {
		return 0, engine.ErrEngineClosed
	}
	if err := s.rt.UnhealthyError(); err != nil {
		return p.persistedLSN.Load(), err
	}
	if s.rt.NeedsCatchup() || s.rt.Installing() || (!allowFenced && s.rt.Fenced()) {
		return p.persistedLSN.Load(), nil
	}

	snapResetGen := s.rt.ResetGen()
	var walResetGen uint64
	if s.wal != nil {
		walResetGen = s.wal.ShardResetGen(s.shardID)
	}
	term, durableLSN, _, prefixHash := s.WALState()

	var safeLSN uint64
	if s.wal != nil {
		safeLSN = min(upTo, durableLSN, s.rt.AppliedLSN(), s.rt.CommittedLSN(), s.rt.PersistedCommittedLSN())
		safeLSN = s.versionPruneCutoff(safeLSN)
	}

	isStale := func() bool {
		if s.rt.Closed() || s.rt.Installing() || s.rt.NeedsCatchup() {
			return true
		}
		if !allowFenced && s.rt.Fenced() {
			return true
		}
		if s.rt.ResetGen() != snapResetGen {
			return true
		}
		if s.wal != nil && s.wal.ShardResetGen(s.shardID) != walResetGen {
			return true
		}
		return false
	}

	curMemLSN := p.appliedMemLSN.Load()
	advanceMeta := s.wal != nil && safeLSN > curMemLSN

	if !advanceMeta && s.overlayCount.Load() == 0 {
		needFlush := syncFlush && (curMemLSN > p.persistedLSN.Load() || p.dirtyMem.Load())
		if !needFlush {
			return p.persistedLSN.Load(), nil
		}
	}

	var metaTerm, metaHash uint64
	if advanceMeta {
		var err error
		metaTerm, metaHash, err = s.resolveWALMetaAtLSN(safeLSN, durableLSN, term, prefixHash)
		if err != nil {
			return p.persistedLSN.Load(), err
		}
		if isStale() {
			if s.rt.Closed() {
				return p.persistedLSN.Load(), engine.ErrEngineClosed
			}
			return p.persistedLSN.Load(), nil
		}
	}

	var (
		wroteAny    bool
		stripeLive  []idemSnapItem
		stripeEvict []idemSnapItem
	)
	for i := range s.stripes {
		st := &s.stripes[i]
		for {
			if isStale() {
				if s.rt.Closed() {
					return p.persistedLSN.Load(), engine.ErrEngineClosed
				}
				return p.persistedLSN.Load(), nil
			}

			st.mu.RLock()
			if len(st.entries) == 0 {
				st.mu.RUnlock()
				break
			}
			delGenBefore := st.pebbleDelGen.Load()
			stripeLive = stripeLive[:0]
			stripeEvict = stripeEvict[:0]
			pruneLSN := s.versionPruneCutoff(safeLSN)
			snapPinned := s.minSnapFloor.Load() > 0
			for k, ent := range st.entries {
				if s.wal == nil {
					stripeLive = append(stripeLive, idemSnapItem{mk: k, ent: ent})
					if !snapPinned {
						stripeEvict = append(stripeEvict, idemSnapItem{mk: k, ent: ent})
					}
					continue
				}

				eff, ok := effectiveCommittedIdemEntry(ent, safeLSN, true)
				if !ok {
					continue
				}
				stripeLive = append(stripeLive, idemSnapItem{mk: k, ent: eff})
				if ent.walLSN <= safeLSN && ent.walLSN <= pruneLSN {
					stripeEvict = append(stripeEvict, idemSnapItem{mk: k, ent: ent})
				}
			}
			st.mu.RUnlock()

			if len(stripeLive) == 0 {
				break
			}

			retryStripe := false
			for off := 0; off < len(stripeLive); off += idemPebbleFlushChunkSize {
				if isStale() {
					if s.rt.Closed() {
						return p.persistedLSN.Load(), engine.ErrEngineClosed
					}
					return p.persistedLSN.Load(), nil
				}
				end := min(off+idemPebbleFlushChunkSize, len(stripeLive))
				chunk := stripeLive[off:end]

				p.writeMu.Lock()
				if st.pebbleDelGen.Load() != delGenBefore {
					p.writeMu.Unlock()
					retryStripe = true
					break
				}
				p.dbMu.RLock()
				if p.db == nil {
					p.dbMu.RUnlock()
					p.writeMu.Unlock()
					return p.persistedLSN.Load(), engine.ErrFenced
				}
				applyErr := applyOverlayBatchToDB(p.db, chunk, false, 0, 0, 0)
				if applyErr == nil {
					p.dirtyMem.Store(true)
					p.hasPrimaryKeys.Store(true)
				}
				p.dbMu.RUnlock()
				p.writeMu.Unlock()
				if applyErr != nil {
					return p.persistedLSN.Load(), applyErr
				}
				wroteAny = true
			}
			if retryStripe {
				continue
			}

			if len(stripeEvict) > 0 {
				st.mu.Lock()
				pruneLSN = s.versionPruneCutoff(safeLSN)
				snapPinned = s.minSnapFloor.Load() > 0
				for _, ev := range stripeEvict {
					cur, ok := st.entries[ev.mk]
					if !ok {
						continue
					}
					if cur.walLSN != ev.ent.walLSN ||
						cur.runID != ev.ent.runID ||
						cur.expiresAtMS != ev.ent.expiresAtMS ||
						cur.tombstoned != ev.ent.tombstoned {
						continue
					}
					if s.wal == nil {
						if snapPinned {
							continue
						}
					} else if cur.walLSN > safeLSN || cur.walLSN > pruneLSN {
						continue
					}
					delete(st.entries, ev.mk)
					if _, reading := st.coldReads[ev.mk]; reading {
						saved := ev.ent
						saved.prevs = nil
						st.noteColdChangeLocked(ev.mk, &saved)
					}
					s.overlayCount.Add(-1)
				}
				st.mu.Unlock()
			}
			break
		}
	}

	if advanceMeta {
		if isStale() {
			if s.rt.Closed() {
				return p.persistedLSN.Load(), engine.ErrEngineClosed
			}
			return p.persistedLSN.Load(), nil
		}
		p.writeMu.Lock()
		p.dbMu.RLock()
		if p.db == nil {
			p.dbMu.RUnlock()
			p.writeMu.Unlock()
			return p.persistedLSN.Load(), engine.ErrFenced
		}
		metaErr := applyOverlayBatchToDB(p.db, nil, true, metaTerm, safeLSN, metaHash)
		if metaErr == nil {
			p.dirtyMem.Store(true)
		}
		p.dbMu.RUnlock()
		p.writeMu.Unlock()
		if metaErr != nil {
			return p.persistedLSN.Load(), metaErr
		}
		p.appliedMemTerm.Store(metaTerm)
		p.appliedMemHash.Store(metaHash)
		p.appliedMemLSN.Store(safeLSN)
	}

	needFlush := syncFlush && (wroteAny || advanceMeta || p.appliedMemLSN.Load() > p.persistedLSN.Load() || p.dirtyMem.Load())
	if !needFlush {
		if bgErr := p.backgroundError(); bgErr != nil {
			return p.persistedLSN.Load(), bgErr
		}
		return p.persistedLSN.Load(), nil
	}

	targetFlushLSN := p.appliedMemLSN.Load()
	targetFlushTerm := p.appliedMemTerm.Load()
	targetFlushHash := p.appliedMemHash.Load()
	p.dirtyMem.Store(false)

	p.dbMu.RLock()
	var flushErr error
	if p.db == nil {
		flushErr = engine.ErrFenced
	} else {
		flushErr = p.db.Flush()
	}
	p.dbMu.RUnlock()
	if flushErr != nil {
		p.dirtyMem.Store(true)
		return p.persistedLSN.Load(), flushErr
	}
	if bgErr := p.backgroundError(); bgErr != nil {
		p.dirtyMem.Store(true)
		return p.persistedLSN.Load(), bgErr
	}

	if targetFlushLSN > p.persistedLSN.Load() {
		p.persistedTerm.Store(targetFlushTerm)
		p.persistedHash.Store(targetFlushHash)
		p.persistedLSN.Store(targetFlushLSN)
	}
	if targetFlushLSN > s.lastSnapLSN {
		s.lastSnapLSN = targetFlushLSN
	}
	return p.persistedLSN.Load(), nil
}

// applyOverlayBatchToDB writes live items and optionally updates the
// applied_lsn meta key in a single Pebble batch against db without issuing
// per-key point reads.
func applyOverlayBatchToDB(
	db *pebble.DB,
	liveItems []idemSnapItem,
	advanceMeta bool,
	term, appliedLSN, prefixHash uint64,
) error {
	batch := db.NewBatch()
	defer func() { _ = batch.Close() }()

	var (
		keyBuf  = make([]byte, 0, 128)
		expBuf  = make([]byte, 0, 136)
		valBuf  [idemPebblePrimaryValLen]byte
		metaBuf [idemPebbleMetaValLen]byte
	)

	for _, it := range liveItems {
		keyBuf = encodeIdemPrimaryKey(keyBuf[:0], it.mk.accountID, it.mk.key)
		encodeIdemPrimaryVal(&valBuf, it.ent)
		if err := batch.Set(keyBuf, valBuf[:], nil); err != nil {
			return err
		}
		expBuf = encodeIdemExpiryKey(expBuf[:0], it.ent.expiresAtMS, it.mk.accountID, it.mk.key)
		if err := batch.Set(expBuf, nil, nil); err != nil {
			return err
		}
	}

	if advanceMeta {
		encodeIdemMetaVal(&metaBuf, term, appliedLSN, prefixHash)
		if err := batch.Set(idemPebbleMetaKey, metaBuf[:], nil); err != nil {
			return err
		}
	}

	if batch.Empty() {
		return nil
	}
	return db.Apply(batch, pebble.NoSync)
}

// deleteKeysFromPebbleStripeLocked removes expired overlay keys from Pebble
// while the caller owns st.mu so an expired shortened tombstone cannot
// uncover an older longer-lived claim in Pebble.
func (p *idemPebbleBackend) deleteKeysFromPebbleStripeLocked(keys []idemMapKey) error {
	if len(keys) == 0 {
		return nil
	}
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	p.dbMu.RLock()
	defer p.dbMu.RUnlock()
	if p.db == nil {
		return engine.ErrFenced
	}
	batch := p.db.NewBatch()
	defer func() { _ = batch.Close() }()

	var (
		keyBuf = make([]byte, 0, 128)
		expBuf = make([]byte, 0, 136)
	)
	for _, mk := range keys {
		oldEnt, found, err := p.getLocked(mk)
		if err != nil {
			return err
		}
		if !found {
			continue
		}
		keyBuf = encodeIdemPrimaryKey(keyBuf[:0], mk.accountID, mk.key)
		if err := batch.Delete(keyBuf, nil); err != nil {
			return err
		}
		expBuf = encodeIdemExpiryKey(expBuf[:0], oldEnt.expiresAtMS, mk.accountID, mk.key)
		if err := batch.Delete(expBuf, nil); err != nil {
			return err
		}
	}
	if batch.Empty() {
		return nil
	}
	if err := p.db.Apply(batch, pebble.NoSync); err != nil {
		return err
	}
	p.dirtyMem.Store(true)
	return nil
}

type idemExpiryCand struct {
	mk          idemMapKey
	indexExpMS  int64
	rawIndexKey []byte
}

// sweepPebbleExpired range-scans Pebble's [0x01][..cutoffMS] expiry index in
// O(expired) time, bounded by maxKeys scanned candidates, maxDur wall-clock
// budget, and ctx cancellation.  the caller owns Runtime.reclaimMu.
func (s *IdemStore) sweepPebbleExpired(ctx context.Context, cutoffMS int64, maxKeys int, maxDur time.Duration) (int, error) {
	removed, _, err := s.sweepPebbleExpiredWithRemaining(ctx, cutoffMS, maxKeys, maxDur)
	return removed, err
}

// sweepPebbleExpiredWithRemaining performs the bounded expiry-index sweep and
// reports hasRemaining=true whenever the scan observed an unexpired expiry-index
// entry or stopped early on a budget or time cap, so callers can avoid an extra
// primary-key iterator walk over newly written tombstones.  the caller owns
// Runtime.reclaimMu.
func (s *IdemStore) sweepPebbleExpiredWithRemaining(ctx context.Context, cutoffMS int64, maxKeys int, maxDur time.Duration) (removed int, hasRemaining bool, err error) {
	p := s.pebble
	if p == nil || s.rt.Installing() || s.rt.Closed() {
		return 0, false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, true, contextCauseOrErr(ctx)
	}
	if maxKeys <= 0 {
		maxKeys = defaultIdemSweepBatchLimit
	}
	if maxDur <= 0 {
		maxDur = defaultIdemSweepTimeBudget
	}

	upperBound := encodeIdemExpiryUpperBound(cutoffMS)
	expiryEnd := []byte{idemPebblePrefixMeta}
	seekKey := []byte{idemPebblePrefixExpiry}
	if len(p.sweepCursor) > 0 && bytes.Compare(p.sweepCursor, upperBound) < 0 {
		seekKey = p.sweepCursor
	}
	clk := p.clock
	startMono := clk.MonoNow()
	scanned := 0

	for scanned < maxKeys {
		if err := ctx.Err(); err != nil {
			return removed, true, contextCauseOrErr(ctx)
		}
		if scanned > 0 && clk.MonoNow()-startMono >= maxDur {
			return removed, true, nil
		}
		if s.rt.Closed() || s.rt.Fenced() || s.rt.Installing() {
			return removed, true, nil
		}

		chunkLimit := min(idemPebbleSweepChunkSize, maxKeys-scanned)
		var (
			cands        []idemExpiryCand
			nextSeekKey  []byte
			rawScanned   int
			sawUnexpired bool
		)
		p.dbMu.RLock()
		if p.db == nil {
			p.dbMu.RUnlock()
			return removed, true, nil
		}
		iter, iterOpenErr := p.db.NewIter(&pebble.IterOptions{
			LowerBound: seekKey,
			UpperBound: expiryEnd,
		})
		if iterOpenErr != nil {
			p.dbMu.RUnlock()
			return removed, true, iterOpenErr
		}
		for valid := iter.First(); valid && rawScanned < chunkLimit; valid = iter.Next() {
			raw := iter.Key()
			if bytes.Compare(raw, upperBound) >= 0 {
				sawUnexpired = true
				break
			}
			rawCopy := make([]byte, len(raw))
			copy(rawCopy, raw)
			expMS, acct, key, ok := decodeIdemExpiryKey(rawCopy)
			if ok {
				cands = append(cands, idemExpiryCand{
					mk:          idemMapKey{accountID: acct, key: key},
					indexExpMS:  expMS,
					rawIndexKey: rawCopy,
				})
			}
			nextSeekKey = rawCopy
			rawScanned++
		}
		iterErr := iter.Error()
		_ = iter.Close()
		p.dbMu.RUnlock()
		if iterErr != nil {
			return removed, true, iterErr
		}

		if rawScanned == 0 {
			p.sweepCursor = nil
			return removed, sawUnexpired, nil
		}
		scanned += rawScanned

		var buckets [idemStripeCount][]idemExpiryCand
		for _, c := range cands {
			idx := idemStripeIndex(c.mk.accountID, c.mk.key)
			buckets[idx] = append(buckets[idx], c)
		}

		var keyBuf = make([]byte, 0, 128)
		for i := range buckets {
			b := buckets[i]
			if len(b) == 0 {
				continue
			}
			var applyErr error
			st := &s.stripes[i]
			st.mu.Lock()
			p.writeMu.Lock()
			p.dbMu.RLock()
			if p.db != nil {
				batch := p.db.NewBatch()
				batchRemoved := 0
				var deletedReads []idemMapKey
				for _, c := range b {
					if _, inOverlay := st.entries[c.mk]; inOverlay {
						continue
					}
					curEnt, found, gErr := p.getLocked(c.mk)
					if gErr != nil {
						continue
					}
					if !found {
						_ = batch.Delete(c.rawIndexKey, nil)
						continue
					}
					if curEnt.expiresAtMS != c.indexExpMS || curEnt.expiresAtMS > cutoffMS {
						_ = batch.Delete(c.rawIndexKey, nil)
						continue
					}
					keyBuf = encodeIdemPrimaryKey(keyBuf[:0], c.mk.accountID, c.mk.key)
					_ = batch.Delete(keyBuf, nil)
					_ = batch.Delete(c.rawIndexKey, nil)
					if _, reading := st.coldReads[c.mk]; reading {
						deletedReads = append(deletedReads, c.mk)
					}
					batchRemoved++
				}
				if !batch.Empty() {
					if err := p.db.Apply(batch, pebble.NoSync); err != nil {
						applyErr = err
					} else {
						p.dirtyMem.Store(true)
						removed += batchRemoved
						for _, mk := range deletedReads {
							st.noteColdChangeLocked(mk, nil)
						}
					}
				}
				_ = batch.Close()
			}
			p.dbMu.RUnlock()
			p.writeMu.Unlock()
			st.mu.Unlock()
			if applyErr != nil {
				p.recordPersistErr(applyErr)
				return removed, true, applyErr
			}
		}

		if sawUnexpired {
			p.sweepCursor = nil
			return removed, true, nil
		}
		if rawScanned < chunkLimit {
			p.sweepCursor = nil
			return removed, false, nil
		}
		seekKey = append(nextSeekKey, 0x00)
		p.sweepCursor = seekKey
	}
	return removed, true, nil
}

// -----------------------------------------------------------------------------
// Pebble quarantine, restore staging, and snapshot export helpers
// -----------------------------------------------------------------------------

func (s *IdemStore) quarantinePebbleLocked(markerLSN, walLSN uint64, bounded bool) error {
	level, cause := slog.LevelError, "wal_lost_or_damaged"
	if bounded {
		cause = "truncate"
	} else if s.wal != nil {
		if rst, ok := s.wal.ShardResetAnchor(s.shardID); ok && rst.LSN == walLSN {
			level, cause = slog.LevelInfo, "reset"
		}
	}
	return s.pebble.quarantine(markerLSN, s.clock.Now(), level,
		"cause", cause, "fork", bounded, "shard_id", s.shardID, "snapshot_lsn", markerLSN, "wal_durable_lsn", walLSN)
}

func (s *IdemStore) handleMarkedPebbleStartupLocked() error {
	p := s.pebble
	hasData, err := p.hasLocalData()
	if err != nil {
		return err
	}
	if hasData && s.wal != nil {
		if err := s.wal.Flush(); err != nil {
			return err
		}
		walSt, _ := s.wal.ShardState(s.shardID)
		if db, _, markerLSN, _, openErr := p.openDB(true); openErr == nil {
			_ = db.Close()
			if markerLSN > walSt.DurableLSN {
				if err := s.quarantinePebbleLocked(markerLSN, walSt.DurableLSN, false); err != nil {
					return err
				}
				return p.wipeLocal()
			}
		}
	}
	return p.wipeLocal()
}

// stagePebbleRestoreLocked populates and flushes a replacement Pebble DB inside
// the active pebblesnap install staging directory so IdemStore.Restore can
// complete through shard.Runtime.ResetFromSnapshot.
func (s *IdemStore) stagePebbleRestoreLocked(items []idemSnapItem, term, snapLSN, prefixHash uint64) error {
	p := s.pebble
	installDir := p.installDirPath()
	db, err := p.compactions.Open(installDir, p.pebbleOptions(false))
	if err != nil {
		return fmt.Errorf("cluster: open idem pebble restore staging %s: %w", installDir, err)
	}
	applyErr := applyOverlayBatchToDB(db, items, snapLSN > 0 || term > 0 || prefixHash > 0, term, snapLSN, prefixHash)
	var flushErr error
	if applyErr == nil {
		flushErr = db.Flush()
	}
	closeErr := db.Close()
	if applyErr != nil {
		return applyErr
	}
	if flushErr != nil {
		return flushErr
	}
	if closeErr != nil {
		return closeErr
	}
	names, err := p.fs.List(installDir)
	if err != nil {
		return fmt.Errorf("cluster: list idem pebble restore staging %s: %w", installDir, err)
	}
	var crcBuf [64 << 10]byte
	for _, name := range names {
		if name == "LOCK" {
			continue
		}
		f, openErr := p.fs.Open(p.fs.PathJoin(installDir, name))
		if openErr != nil {
			return fmt.Errorf("cluster: open staged restore file %q: %w", name, openErr)
		}
		h := crc32.New(idemSnapCRC32Table)
		_, copyErr := io.CopyBuffer(h, f, crcBuf[:])
		fCloseErr := f.Close()
		if copyErr != nil {
			return fmt.Errorf("cluster: checksum staged restore file %q: %w", name, copyErr)
		}
		if fCloseErr != nil {
			return fmt.Errorf("cluster: close staged restore file %q: %w", name, fCloseErr)
		}
		if finErr := p.mgr.FinalizeFile(name, h.Sum32()); finErr != nil {
			return finErr
		}
	}
	if err := pebblesnap.SyncDir(p.fs, installDir); err != nil {
		return err
	}
	return nil
}

// wipeDiskSnapshotPebbleLocked handles WipeDiskSnapshot() when Pebble backend
// is active.  the caller owns Runtime.reclaimMu.
func (s *IdemStore) wipeDiskSnapshotPebbleLocked(reopen bool) error {
	p := s.pebble

	p.writeMu.Lock()
	closeErr := p.closeDBLocked()
	_ = p.mgr.AbortInstall()
	wipeErr := p.wipeLocal()
	markerErr := p.removeInstallMarker()
	var openErr error
	if reopen && (s.rt == nil || !s.rt.Closed()) && closeErr == nil && wipeErr == nil {
		var db *pebble.DB
		db, _, _, _, openErr = p.openDB(false)
		if openErr == nil {
			p.dbMu.Lock()
			p.db = db
			p.dbMu.Unlock()
		}
	}
	p.setMetaState(0, 0, 0)
	p.writeMu.Unlock()

	p.sweepCursor = nil
	p.hasPrimaryKeys.Store(false)
	s.lastSnapLSN = 0
	return errors.Join(closeErr, wipeErr, markerErr, openErr)
}

// appendPebbleSnapshotItems scans Pebble's primary prefix [0x00] and appends
// all live entries not already present in overlaySeen.
func (s *IdemStore) appendPebbleSnapshotItems(items []idemSnapItem, overlaySeen map[idemMapKey]struct{}, cutoffMS int64) ([]idemSnapItem, error) {
	p := s.pebble
	if p == nil {
		return items, nil
	}
	p.dbMu.RLock()
	defer p.dbMu.RUnlock()
	if p.db == nil {
		return nil, engine.ErrFenced
	}
	iter, err := p.db.NewIter(&pebble.IterOptions{
		LowerBound: []byte{idemPebblePrefixPrimary},
		UpperBound: []byte{idemPebblePrefixExpiry},
	})
	if err != nil {
		return nil, err
	}
	defer func() { _ = iter.Close() }()

	for valid := iter.First(); valid; valid = iter.Next() {
		acct, key, ok := decodeIdemPrimaryKey(iter.Key())
		if !ok {
			continue
		}
		mk := idemMapKey{accountID: acct, key: key}
		if _, seen := overlaySeen[mk]; seen {
			continue
		}
		ent, decErr := decodeIdemPrimaryVal(iter.Value())
		if decErr != nil {
			return nil, decErr
		}
		if cutoffMS >= ent.expiresAtMS {
			continue
		}
		items = append(items, idemSnapItem{mk: mk, ent: ent})
	}
	if err := iter.Error(); err != nil {
		return nil, err
	}
	return items, nil
}
