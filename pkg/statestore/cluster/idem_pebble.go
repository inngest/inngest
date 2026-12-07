package cluster

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/bloom"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/statestore"
	"github.com/inngest/inngest/pkg/statestore/engine"
	"github.com/inngest/inngest/pkg/statestore/internal/storemetrics"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/inngest/inngest/pkg/statestore/wal"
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

type idemPebblePin struct {
	id       uint64
	lsn      uint64
	dir      string
	files    map[string]struct{}
	refs     int
	unpinned bool
}

type idemPebbleBackend struct {
	shardID             uint32
	clock               sys.Clock
	dir                 string
	fs                  vfs.FS
	cache               *pebble.Cache
	ownedCache          *pebble.Cache
	memTableBytes       uint64
	overlayMaxItems     int
	hardOverlayMaxItems int

	// Lock order with IdemStore locks:
	//   reclaimMu -> applyMu -> stripes[i].mu -> stageMu -> writeMu -> dbMu -> snapMu
	writeMu sync.Mutex
	dbMu    sync.RWMutex
	db      *pebble.DB

	// sweepCursor persists the expiry-index resume cursor across bounded
	// SweepExpired passes. Protected by IdemStore.reclaimMu.
	sweepCursor []byte

	appliedMemLSN  atomic.Uint64
	appliedMemTerm atomic.Uint64
	appliedMemHash atomic.Uint64
	persistedLSN   atomic.Uint64
	persistedTerm  atomic.Uint64
	persistedHash  atomic.Uint64
	dirtyMem       atomic.Bool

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

	snapMu        sync.Mutex
	nextPinID     uint64
	pins          []*idemPebblePin
	pinsByID      map[uint64]*idemPebblePin
	installActive bool
	installDir    string
	installing    atomic.Bool
}

func newIdemPebbleBackend(cfg IdemStoreConfig, clk sys.Clock) (*idemPebbleBackend, error) {
	fs := cfg.PebbleFS
	if fs == nil {
		fs = vfs.Default
	}
	dir := fs.PathJoin(cfg.PebbleDir)
	if dir == "" || dir == "." || dir == "/" ||
		strings.HasSuffix(dir, "/") || strings.HasSuffix(dir, string(os.PathSeparator)) {
		return nil, fmt.Errorf("cluster: IdemStoreConfig.PebbleDir must be a non-root directory (got %q): %w", cfg.PebbleDir, statestore.ErrInvalidArg)
	}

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
		dir:                 dir,
		fs:                  fs,
		cache:               cache,
		ownedCache:          ownedCache,
		memTableBytes:       uint64(memTableBytes),
		overlayMaxItems:     overlayMax,
		hardOverlayMaxItems: hardOverlayMax,
	}, nil
}

func (p *idemPebbleBackend) parentDir() string {
	return p.fs.PathDir(p.dir)
}

func (p *idemPebbleBackend) baseName() string {
	return p.fs.PathBase(p.dir)
}

func (p *idemPebbleBackend) markerPath() string {
	return p.dir + ".install.inprogress"
}

func (p *idemPebbleBackend) initDirPath() string {
	return p.dir + ".init"
}

func (p *idemPebbleBackend) installDirPath() string {
	return p.dir + ".install"
}

func (p *idemPebbleBackend) quarantineRoot() string {
	return p.dir + ".quarantine"
}

func (p *idemPebbleBackend) clockTimes() (time.Duration, time.Time) {
	if p.clock != nil {
		return p.clock.MonoNow(), p.clock.Now()
	}
	now := time.Now()
	return time.Duration(now.UnixNano()), now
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
		slog.Error("cluster: idem pebble background error",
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
		slog.Error("cluster: idem pebble compaction error",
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
		slog.Error("cluster: idem pebble flush error",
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
		slog.Warn("cluster: idem pebble write stall begin",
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
		slog.Warn("cluster: idem overlay persist failed",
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

func (p *idemPebbleBackend) cleanupLeftoverCheckpoints() {
	parent := p.parentDir()
	prefix := p.baseName() + ".ckpt-"
	names, err := p.fs.List(parent)
	if err != nil && parent == "." && errors.Is(err, os.ErrNotExist) {
		names, err = p.fs.List("")
	}
	if err != nil {
		return
	}
	p.snapMu.Lock()
	active := make(map[string]struct{}, len(p.pins))
	for _, pin := range p.pins {
		active[p.fs.PathBase(pin.dir)] = struct{}{}
	}
	p.snapMu.Unlock()
	removed := false
	for _, name := range names {
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		if _, pinned := active[name]; pinned {
			continue
		}
		if rmErr := p.fs.RemoveAll(p.fs.PathJoin(parent, name)); rmErr == nil {
			removed = true
		}
	}
	if removed {
		_ = syncParentDir(p.fs, parent)
	}
}

// vfsDirs is the sys.DirStore of a Pebble VFS.
type vfsDirs struct {
	fs vfs.FS
}

func (d vfsDirs) Exists(dir string) (bool, error) {
	_, err := d.fs.Stat(dir)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

func (d vfsDirs) MkdirAll(dir string) error { return d.fs.MkdirAll(dir, 0o755) }

func (d vfsDirs) SyncDir(dir string) error { return syncParentDir(d.fs, dir) }

func (d vfsDirs) ParentDir(dir string) string { return d.fs.PathDir(dir) }

func (p *idemPebbleBackend) openDB(mustExist bool) (*pebble.DB, uint64, uint64, uint64, error) {
	if !mustExist {
		p.cleanupLeftoverCheckpoints()

		if err := sys.MkdirAllSynced(vfsDirs{fs: p.fs}, p.parentDir()); err != nil {
			return nil, 0, 0, 0, fmt.Errorf("cluster: mkdir idem pebble parent dir: %w", err)
		}

		// Clean any leftover sibling staging dir from an interrupted init.
		initDir := p.initDirPath()
		if _, err := p.fs.Stat(initDir); err == nil {
			if rmErr := p.fs.RemoveAll(initDir); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				return nil, 0, 0, 0, fmt.Errorf("cluster: remove leftover idem init dir: %w", rmErr)
			}
			if syncErr := syncParentDir(p.fs, p.parentDir()); syncErr != nil && !errors.Is(syncErr, os.ErrNotExist) {
				return nil, 0, 0, 0, fmt.Errorf("cluster: sync parent dir after removing leftover idem init dir: %w", syncErr)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, 0, 0, 0, fmt.Errorf("cluster: stat idem init dir: %w", err)
		}

		needsInit := false
		removeEmptyDir := false
		info, statErr := p.fs.Stat(p.dir)
		switch {
		case errors.Is(statErr, os.ErrNotExist):
			needsInit = true
		case statErr != nil:
			return nil, 0, 0, 0, fmt.Errorf("cluster: stat idem pebble dir: %w", statErr)
		case info.IsDir():
			names, listErr := p.fs.List(p.dir)
			if listErr != nil {
				return nil, 0, 0, 0, fmt.Errorf("cluster: list idem pebble dir: %w", listErr)
			}
			if len(names) == 0 {
				needsInit = true
				removeEmptyDir = true
			}
		}

		if needsInit {
			// Initialize brand-new DBs in a sibling staging directory and
			// rename atomically so a crash during initial Pebble creation
			// cannot leave a corrupt partial database at p.dir.
			initDB, err := pebble.Open(initDir, p.pebbleOptions(false))
			if err != nil {
				_ = p.fs.RemoveAll(initDir)
				return nil, 0, 0, 0, fmt.Errorf("cluster: init idem pebble db %s: %w", initDir, err)
			}
			if err := initDB.Close(); err != nil {
				_ = p.fs.RemoveAll(initDir)
				return nil, 0, 0, 0, fmt.Errorf("cluster: close staged idem pebble db: %w", err)
			}
			if err := syncVFSDir(p.fs, initDir); err != nil {
				_ = p.fs.RemoveAll(initDir)
				return nil, 0, 0, 0, fmt.Errorf("cluster: sync staged idem init dir: %w", err)
			}
			if removeEmptyDir {
				if err := p.fs.Remove(p.dir); err != nil && !errors.Is(err, os.ErrNotExist) {
					_ = p.fs.RemoveAll(initDir)
					return nil, 0, 0, 0, fmt.Errorf("cluster: remove empty idem dir before rename: %w", err)
				}
			}
			if err := p.fs.Rename(initDir, p.dir); err != nil {
				_ = p.fs.RemoveAll(initDir)
				return nil, 0, 0, 0, fmt.Errorf("cluster: rename staged idem init dir: %w", err)
			}
			if err := syncParentDir(p.fs, p.parentDir()); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, 0, 0, 0, fmt.Errorf("cluster: sync parent dir after creating idem dir: %w", err)
			}
		}
	}

	db, err := pebble.Open(p.dir, p.pebbleOptions(mustExist))
	if err != nil {
		return nil, 0, 0, 0, fmt.Errorf("cluster: open idem pebble db %s: %w", p.dir, err)
	}
	term, lsn, hash, err := readIdemPebbleMeta(db)
	if err != nil {
		_ = db.Close()
		return nil, 0, 0, 0, fmt.Errorf("cluster: read idem pebble meta %s: %w", p.dir, err)
	}
	return db, term, lsn, hash, nil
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

func (p *idemPebbleBackend) hasInstallMarker() (bool, error) {
	_, err := p.fs.Stat(p.markerPath())
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, fmt.Errorf("cluster: stat idem install marker: %w", err)
}

func (p *idemPebbleBackend) writeInstallMarker() error {
	parent := p.parentDir()
	if err := sys.MkdirAllSynced(vfsDirs{fs: p.fs}, parent); err != nil {
		return fmt.Errorf("cluster: mkdir for idem install marker: %w", err)
	}
	f, err := p.fs.Create(p.markerPath(), vfs.WriteCategoryUnspecified)
	if err != nil {
		return fmt.Errorf("cluster: create idem install marker: %w", err)
	}
	if _, err := f.Write([]byte("inprogress\n")); err != nil {
		_ = f.Close()
		return fmt.Errorf("cluster: write idem install marker: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("cluster: sync idem install marker: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("cluster: close idem install marker: %w", err)
	}
	if err := syncParentDir(p.fs, parent); err != nil {
		return fmt.Errorf("cluster: sync parent dir for idem install marker: %w", err)
	}
	return nil
}

func (p *idemPebbleBackend) removeInstallMarker() error {
	if err := p.fs.Remove(p.markerPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("cluster: remove idem install marker: %w", err)
	}
	if err := syncParentDir(p.fs, p.parentDir()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("cluster: sync parent dir after removing idem install marker: %w", err)
	}
	return nil
}

func (p *idemPebbleBackend) hasLocalData() (bool, error) {
	names, err := p.fs.List(p.dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return len(names) > 0, nil
}

func (p *idemPebbleBackend) wipeLocal() error {
	p.cleanupLeftoverCheckpoints()
	if err := p.fs.RemoveAll(p.initDirPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := p.fs.RemoveAll(p.installDirPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := p.fs.RemoveAll(p.dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := syncParentDir(p.fs, p.parentDir()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (p *idemPebbleBackend) dirTotalBytes(dir string) int64 {
	names, err := p.fs.List(dir)
	if err != nil {
		return 0
	}
	var total int64
	for _, name := range names {
		full := p.fs.PathJoin(dir, name)
		info, err := p.fs.Stat(full)
		if err != nil {
			continue
		}
		if info.IsDir() {
			total += p.dirTotalBytes(full)
		} else {
			total += info.Size()
		}
	}
	return total
}

func (p *idemPebbleBackend) quarantine(lsn uint64, now time.Time, level slog.Level, attrs ...any) error {
	if _, err := p.fs.Stat(p.dir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	size := p.dirTotalBytes(p.dir)
	attrs = append(attrs, "bytes", size)
	if size > sys.QuarantineMaxBytes {
		slog.Error("statestore: local idem data ahead of the WAL is above the quarantine cap and is deleted", attrs...)
		return errors.Join(p.fs.RemoveAll(p.dir), syncParentDir(p.fs, p.parentDir()))
	}

	quarRoot := p.quarantineRoot()
	if err := p.fs.MkdirAll(quarRoot, 0o755); err != nil {
		return err
	}
	baseEntry := fmt.Sprintf("%s-%d-%d", p.baseName(), lsn, now.Unix())
	entry := baseEntry
	dest := p.fs.PathJoin(quarRoot, entry)
	for suffix := 1; ; suffix++ {
		_, err := p.fs.Stat(dest)
		if errors.Is(err, os.ErrNotExist) {
			break
		}
		if err != nil {
			return err
		}
		entry = fmt.Sprintf("%s-%d", baseEntry, suffix)
		dest = p.fs.PathJoin(quarRoot, entry)
	}
	if err := p.fs.Rename(p.dir, dest); err != nil {
		return err
	}
	if err := errors.Join(syncVFSDir(p.fs, quarRoot), syncParentDir(p.fs, p.parentDir())); err != nil {
		return err
	}
	slog.Log(context.Background(), level, "statestore: local idem data ahead of the WAL is moved to quarantine", append(attrs, "entry", entry)...)

	// Enforce the quarantine byte cap by keeping newest entries first.
	names, err := p.fs.List(quarRoot)
	if err != nil {
		return err
	}
	prefix := p.baseName() + "-"
	parseOrder := func(n string) (int64, int64) {
		var tsField, suffixField string
		if rest, ok := strings.CutPrefix(n, prefix); ok {
			parts := strings.SplitN(rest, "-", 3)
			if len(parts) >= 2 {
				tsField = parts[1]
			}
			if len(parts) >= 3 {
				suffixField = parts[2]
			}
		}
		ts, _ := strconv.ParseInt(tsField, 10, 64)
		sfx, _ := strconv.ParseInt(suffixField, 10, 64)
		return ts, sfx
	}
	slices.SortFunc(names, func(a, b string) int {
		aTS, aSfx := parseOrder(a)
		bTS, bSfx := parseOrder(b)
		if c := cmp.Compare(bTS, aTS); c != 0 {
			return c
		}
		return cmp.Compare(bSfx, aSfx)
	})
	var total int64
	for _, n := range names {
		full := p.fs.PathJoin(quarRoot, n)
		sz := p.dirTotalBytes(full)
		if total+sz > sys.QuarantineMaxBytes {
			if err := p.fs.RemoveAll(full); err != nil {
				return err
			}
			continue
		}
		total += sz
	}
	return syncVFSDir(p.fs, quarRoot)
}

func (p *idemPebbleBackend) closeDBLocked() error {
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
	p.snapMu.Lock()
	pins := p.pins
	p.pins = nil
	p.pinsByID = nil
	installDir := p.installDir
	p.installActive = false
	p.installDir = ""
	p.snapMu.Unlock()
	p.installing.Store(false)

	for _, pin := range pins {
		_ = p.fs.RemoveAll(pin.dir)
	}
	if installDir != "" {
		_ = p.fs.RemoveAll(installDir)
	}

	p.writeMu.Lock()
	err := p.closeDBLocked()
	p.writeMu.Unlock()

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
// maybePersistOverlay, keeping hot client/follower apply paths lock-free and
// free of disk I/O.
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
					if s.closed.Load() {
						return
					}
					if s.fenced.Load() || s.needsCatchup.Load() || p.installing.Load() {
						break
					}
					before := s.overlayCount.Load()
					if before < int64(p.overlayMaxItems) {
						break
					}
					if s.wal != nil && s.committedLSN.Load() <= p.appliedMemLSN.Load() {
						break
					}
					if _, err := s.persistCommitted(false, false, false); err != nil {
						// persistCommitted records errors and emits rate-limited
						// warnings via p.recordPersistErr.
						break
					}
					// Stop if the drain made no progress (e.g. entries are
					// uncommitted or pinned by an active SnapshotUpTo).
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
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	if s.fenced.Load() || s.needsCatchup.Load() {
		return nil
	}
	_, err := s.persistCommitted(false, false, true)
	return err
}

func (s *IdemStore) maybePersistOverlay() {
	p := s.pebble
	if p == nil || p.flushWake == nil || s.closed.Load() || s.fenced.Load() || s.needsCatchup.Load() || p.installing.Load() {
		return
	}
	if s.overlayCount.Load() < int64(p.overlayMaxItems) {
		return
	}
	if s.wal != nil && s.committedLSN.Load() <= p.appliedMemLSN.Load() {
		return
	}
	// Non-blocking wakeup of the background overlay flusher so replication ACKs
	// and client writes never stall on reclaimMu, WAL sync, or Pebble I/O.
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

// persistCommitted writes committed overlay entries up to safeLSN into Pebble,
// evicts persisted overlay entries, optionally flushes Pebble SSTs to disk
// (when syncFlush is true), and optionally advances the WAL coordinator
// checkpoint.
func (s *IdemStore) persistCommitted(allowFenced bool, updateWALCheckpoint bool, syncFlush bool) (uint64, error) {
	p := s.pebble
	if p == nil {
		return 0, nil
	}

	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()

	lsn, err := s.persistCommittedReclaimLocked(allowFenced, updateWALCheckpoint, syncFlush)
	if err != nil {
		p.recordPersistErr(err)
	} else {
		p.clearPersistErr()
	}
	return lsn, err
}

// persistCommittedReclaimLocked implements persistCommitted while caller holds
// reclaimMu (and MUST NOT hold applyMu).
//
// applyMu is only held briefly at entry (to snapshot WAL/commit watermarks and
// reset generations) and at exit after syncFlush (to update lastSnapLSN and
// the WAL checkpoint). WAL metadata lookups, PersistCommittedLSN, Pebble batch
// writes, and db.Flush all execute without applyMu or stripe locks so follower
// replication applies and client claims never stall on disk or Pebble I/O.
func (s *IdemStore) persistCommittedReclaimLocked(allowFenced bool, updateWALCheckpoint bool, syncFlush bool) (uint64, error) {
	p := s.pebble

	var (
		walResetGen   uint64
		coordResetGen uint64
		term          uint64
		durableLSN    uint64
		prefixHash    uint64
		safeLSN       uint64
	)

	s.applyMu.Lock()
	if s.closed.Load() {
		s.applyMu.Unlock()
		return 0, engine.ErrEngineClosed
	}
	if s.needsCatchup.Load() {
		if updateWALCheckpoint {
			s.releaseWALForNeedsCatchupLocked()
		}
		s.applyMu.Unlock()
		return p.persistedLSN.Load(), nil
	}
	if p.installing.Load() || (!allowFenced && s.fenced.Load()) {
		s.applyMu.Unlock()
		return p.persistedLSN.Load(), nil
	}
	s.ensureWALRegistered()
	if s.wal != nil {
		walResetGen = s.wal.ShardResetGen(s.shardID)
		if s.walCoord != nil {
			coordResetGen = s.walCoord.ShardResetGen(s.shardID)
		}
		term, durableLSN, _, prefixHash = s.WALState()
		safeLSN = min(durableLSN, s.appliedLSN.Load(), s.committedLSN.Load())
		if pMin := s.pendingMinLSN.Load(); pMin > 0 {
			if capLSN := pMin - 1; capLSN < safeLSN {
				safeLSN = capLSN
			}
		}
		safeLSN = s.versionPruneCutoff(safeLSN)
	} else {
		term = s.term.Load()
	}
	s.applyMu.Unlock()

	isStale := func() bool {
		if s.closed.Load() || p.installing.Load() || s.needsCatchup.Load() {
			return true
		}
		if !allowFenced && s.fenced.Load() {
			return true
		}
		if s.wal != nil && s.wal.ShardResetGen(s.shardID) != walResetGen {
			return true
		}
		if s.walCoord != nil && s.walCoord.ShardResetGen(s.shardID) != coordResetGen {
			return true
		}
		return false
	}

	curMemLSN := p.appliedMemLSN.Load()
	advanceMeta := s.wal != nil && safeLSN > curMemLSN

	if !advanceMeta && s.overlayCount.Load() == 0 {
		needFlush := syncFlush && (curMemLSN > p.persistedLSN.Load() || p.dirtyMem.Load())
		if !needFlush {
			persisted := p.persistedLSN.Load()
			if updateWALCheckpoint && s.wal != nil && s.walCoord != nil && persisted > 0 && !isStale() {
				s.walCoord.UpdateCheckpointGuarded(s.shardID, persisted+1, coordResetGen)
			}
			return persisted, nil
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
			if s.closed.Load() {
				return p.persistedLSN.Load(), engine.ErrEngineClosed
			}
			return p.persistedLSN.Load(), nil
		}
		if safeLSN > 0 {
			// Persist committed watermark in wal.ckpt BEFORE applying to Pebble
			// so Pebble never contains records above wal.CommittedLSN.
			if err := s.wal.PersistCommittedLSN(s.shardID, safeLSN); err != nil {
				return p.persistedLSN.Load(), err
			}
		}
	}

	// Drain each stripe without holding applyMu or holding st.mu across Pebble
	// writes:
	//   1. Snapshot committed overlay entries under a brief st.mu.RLock() along
	//      with st.pebbleDelGen.
	//   2. Apply to Pebble in bounded chunks under p.writeMu -> p.dbMu.RLock(),
	//      re-checking st.pebbleDelGen before each chunk so a concurrent
	//      TombstoneWithRunID deletion can never be overwritten by a stale
	//      pre-delete copy (SweepExpired is already serialized by reclaimMu).
	//   3. Evict only unchanged committed entries under a brief st.mu.Lock().
	var (
		wroteAny    bool
		stripeLive  []idemSnapItem
		stripeEvict []idemSnapItem
	)
	for i := range s.stripes {
		st := &s.stripes[i]
		for {
			if isStale() {
				if s.closed.Load() {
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
					if s.closed.Load() {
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

			// Re-check snapFloor and entry identity under st.mu.Lock() so any
			// concurrent SnapshotUpTo or newer overwrite on the same key is
			// preserved in the overlay.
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
					s.overlayCount.Add(-1)
				}
				st.mu.Unlock()
			}
			break
		}
	}

	if advanceMeta {
		if isStale() {
			if s.closed.Load() {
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
		persisted := p.persistedLSN.Load()
		if updateWALCheckpoint && s.wal != nil && s.walCoord != nil && persisted > 0 && !isStale() {
			s.walCoord.UpdateCheckpointGuarded(s.shardID, persisted+1, coordResetGen)
		}
		return persisted, nil
	}

	// Capture the memtable watermark BEFORE calling db.Flush() so concurrent
	// writes after Flush() are never falsely marked persisted, and term/hash
	// stay aligned even when the metadata was written by an earlier
	// non-flushing overlay drain.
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

	// Record durable flushed watermark (reclaimMu serializes all flushes).
	if targetFlushLSN > p.persistedLSN.Load() {
		p.persistedTerm.Store(targetFlushTerm)
		p.persistedHash.Store(targetFlushHash)
		p.persistedLSN.Store(targetFlushLSN)
	}

	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() {
		return p.persistedLSN.Load(), engine.ErrEngineClosed
	}
	if targetFlushLSN > s.lastSnapLSN {
		s.lastSnapLSN = targetFlushLSN
	}
	if updateWALCheckpoint && s.wal != nil && s.walCoord != nil && !isStale() {
		if targetFlushLSN > 0 {
			s.walCoord.UpdateCheckpointGuarded(s.shardID, targetFlushLSN+1, coordResetGen)
		}
	}
	return p.persistedLSN.Load(), nil
}

// applyOverlayBatchToDB writes live items and optionally updates the
// applied_lsn meta key in a single Pebble batch against db without issuing
// per-key point reads. Stale expiry index entries from earlier versions of an
// updated key are cleaned up lazily by sweepPebbleExpired, which verifies the
// primary key's current expiresAtMS before deleting.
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
// while the caller holds st.mu.Lock() so an expired shortened tombstone cannot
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
// budget, and ctx cancellation. It persists a cursor across passes so large
// expiration backlogs drain incrementally without holding reclaimMu long enough
// to starve overlay flushing or Node.ReclaimSharedWAL(). For every candidate,
// it verifies under the stripe lock + Pebble writeMu that the key is absent
// from the overlay and that Pebble's primary key still has
// expiresAtMS <= cutoffMS before deleting.
func (s *IdemStore) sweepPebbleExpired(ctx context.Context, cutoffMS int64, maxKeys int, maxDur time.Duration) (int, error) {
	p := s.pebble
	if p == nil || p.installing.Load() || s.closed.Load() {
		return 0, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, contextCauseOrErr(ctx)
	}
	if maxKeys <= 0 {
		maxKeys = defaultIdemSweepBatchLimit
	}
	if maxDur <= 0 {
		maxDur = defaultIdemSweepTimeBudget
	}

	upperBound := encodeIdemExpiryUpperBound(cutoffMS)
	seekKey := []byte{idemPebblePrefixExpiry}
	if len(p.sweepCursor) > 0 && bytes.Compare(p.sweepCursor, upperBound) < 0 {
		seekKey = p.sweepCursor
	}
	clk := p.clock
	if clk == nil {
		clk = s.clock
	}
	if clk == nil {
		clk = sys.NewRealClock()
	}
	startMono := clk.MonoNow()
	scanned := 0
	removed := 0

	for scanned < maxKeys {
		if err := ctx.Err(); err != nil {
			return removed, contextCauseOrErr(ctx)
		}
		if scanned > 0 && clk.MonoNow()-startMono >= maxDur {
			return removed, nil
		}
		if s.closed.Load() || s.fenced.Load() || p.installing.Load() {
			return removed, nil
		}

		chunkLimit := min(idemPebbleSweepChunkSize, maxKeys-scanned)
		var (
			cands       []idemExpiryCand
			nextSeekKey []byte
			rawScanned  int
		)
		p.dbMu.RLock()
		if p.db == nil {
			p.dbMu.RUnlock()
			return removed, nil
		}
		iter, err := p.db.NewIter(&pebble.IterOptions{
			LowerBound: seekKey,
			UpperBound: upperBound,
		})
		if err != nil {
			p.dbMu.RUnlock()
			return removed, err
		}
		for valid := iter.First(); valid && rawScanned < chunkLimit; valid = iter.Next() {
			raw := iter.Key()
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
			return removed, iterErr
		}

		if rawScanned == 0 {
			p.sweepCursor = nil
			break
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
				for _, c := range b {
					// Overlay always holds newer state than Pebble; skip so
					// sweep never deletes or races with a newer overlay write.
					if _, inOverlay := st.entries[c.mk]; inOverlay {
						continue
					}
					curEnt, found, gErr := p.getLocked(c.mk)
					if gErr != nil {
						continue
					}
					if !found {
						// Orphan expiry index entry; clean up silently.
						_ = batch.Delete(c.rawIndexKey, nil)
						continue
					}
					if curEnt.expiresAtMS != c.indexExpMS || curEnt.expiresAtMS > cutoffMS {
						// Stale expiry index entry from an earlier claim; clean
						// up the stale index key without touching the live primary.
						_ = batch.Delete(c.rawIndexKey, nil)
						continue
					}
					keyBuf = encodeIdemPrimaryKey(keyBuf[:0], c.mk.accountID, c.mk.key)
					_ = batch.Delete(keyBuf, nil)
					_ = batch.Delete(c.rawIndexKey, nil)
					batchRemoved++
				}
				if !batch.Empty() {
					if err := p.db.Apply(batch, pebble.NoSync); err != nil {
						applyErr = err
					} else {
						p.dirtyMem.Store(true)
						removed += batchRemoved
					}
				}
				_ = batch.Close()
			}
			p.dbMu.RUnlock()
			p.writeMu.Unlock()
			st.mu.Unlock()
			if applyErr != nil {
				p.recordPersistErr(applyErr)
				return removed, applyErr
			}
		}

		if rawScanned < chunkLimit {
			p.sweepCursor = nil
			break
		}
		seekKey = append(nextSeekKey, 0x00)
		p.sweepCursor = seekKey
	}
	return removed, nil
}

// -----------------------------------------------------------------------------
// Pebble startup recovery, rebuildFromWAL, Restore, and WipeDiskSnapshot
// -----------------------------------------------------------------------------

func (s *IdemStore) openAndRecoverPebble() error {
	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	return s.recoverPebbleLocked(0, false, true)
}

func (s *IdemStore) rebuildFromWALPebble(maxLSN uint64, bounded bool) error {
	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	return s.recoverPebbleLocked(maxLSN, bounded, false)
}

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

func (s *IdemStore) resetPebbleToEmptyLocked() error {
	p := s.pebble
	if s.wal != nil {
		if err := s.wal.AppendShardReset(s.shardID, 0, 0, 0); err != nil {
			return err
		}
	}
	if s.walCoord != nil {
		s.walCoord.ResetShardCheckpoint(s.shardID, 0)
	}

	p.writeMu.Lock()
	if err := p.closeDBLocked(); err != nil {
		p.writeMu.Unlock()
		return err
	}
	if err := p.wipeLocal(); err != nil {
		p.writeMu.Unlock()
		return err
	}
	db, term, lsn, hash, err := p.openDB(false)
	if err != nil {
		p.writeMu.Unlock()
		return err
	}
	p.dbMu.Lock()
	p.db = db
	p.dbMu.Unlock()
	p.setMetaState(term, lsn, hash)
	p.writeMu.Unlock()

	p.sweepCursor = nil
	s.clearAllStripes()
	clear(s.pendingReplicated)
	s.pendingReplicated = nil
	s.pendingMinLSN.Store(0)
	s.lastSnapLSN = 0
	s.term.Store(0)
	s.appliedLSN.Store(0)
	s.committedLSN.Store(0)
	return nil
}

func (s *IdemStore) handleMarkedPebbleStartupLocked() error {
	p := s.pebble
	p.writeMu.Lock()
	if err := p.closeDBLocked(); err != nil {
		p.writeMu.Unlock()
		return err
	}
	p.writeMu.Unlock()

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

// recoverPebbleLocked handles both initial open (initialOpen=true) and
// RebuildFromWAL / RebuildFromWALAll (initialOpen=false) for Pebble-backed
// IdemStore. Caller must hold reclaimMu and applyMu.
func (s *IdemStore) recoverPebbleLocked(maxLSN uint64, bounded bool, initialOpen bool) error {
	p := s.pebble

	if initialOpen || !bounded {
		marked, err := p.hasInstallMarker()
		if err != nil {
			return err
		}
		if marked {
			s.needsCatchup.Store(true)
			s.fenced.Store(true)
			if err := s.handleMarkedPebbleStartupLocked(); err != nil {
				return err
			}
			return s.resetPebbleToEmptyLocked()
		}
	}

	// Ensure Pebble DB is open.
	// Track two distinct LSNs:
	//   - diskLSN: durable SST watermark on disk (safe for lastSnapLSN and WAL
	//     checkpoint advancement because DisableWAL: true means memtable-only
	//     writes are lost on process crash).
	//   - memLSN:  in-process memtable + SST watermark (used as the in-process
	//     WAL replay floor so RebuildFromWAL does not re-apply records already
	//     present in Pebble's memtable).
	var (
		memTerm uint64
		memLSN  uint64
		diskLSN uint64
	)
	p.writeMu.Lock()
	p.dbMu.RLock()
	needOpen := p.db == nil
	p.dbMu.RUnlock()
	if needOpen {
		db, t, l, h, err := p.openDB(false)
		if err != nil {
			p.writeMu.Unlock()
			return err
		}
		p.dbMu.Lock()
		p.db = db
		p.dbMu.Unlock()
		p.setMetaState(t, l, h)
		memTerm, memLSN, diskLSN = t, l, l
	} else {
		diskLSN = p.persistedLSN.Load()
		memLSN = max(diskLSN, p.appliedMemLSN.Load())
		memTerm = max(p.persistedTerm.Load(), p.appliedMemTerm.Load())
	}
	p.writeMu.Unlock()

	if s.wal == nil {
		s.clearAllStripes()
		clear(s.pendingReplicated)
		s.pendingReplicated = nil
		s.pendingMinLSN.Store(0)
		s.lastSnapLSN = diskLSN
		if memTerm > s.term.Load() {
			s.term.Store(memTerm)
		}
		s.appliedLSN.Store(memLSN)
		s.committedLSN.Store(memLSN)
		return nil
	}

	if err := s.wal.Flush(); err != nil {
		return err
	}
	walSt, _ := s.wal.ShardState(s.shardID)

	if memLSN > walSt.DurableLSN {
		if err := p.writeInstallMarker(); err != nil {
			return err
		}
		s.needsCatchup.Store(true)
		s.fenced.Store(true)
		p.writeMu.Lock()
		closeErr := p.closeDBLocked()
		p.writeMu.Unlock()
		if closeErr != nil {
			return closeErr
		}
		if err := s.quarantinePebbleLocked(memLSN, walSt.DurableLSN, bounded); err != nil {
			return err
		}
		if err := s.resetPebbleToEmptyLocked(); err != nil {
			return err
		}
		if bounded {
			return fmt.Errorf("%w: idempotency pebble lsn %d exceeds wal lsn %d", ErrNeedCatchup, memLSN, walSt.DurableLSN)
		}
		return nil
	}

	rst, hasRst := s.wal.ShardResetAnchor(s.shardID)
	ckpt := s.wal.Checkpoint(s.shardID)
	if (hasRst && rst.LSN > 0 && memLSN < rst.LSN) ||
		(ckpt > 1 && memLSN+1 < ckpt) {
		if err := p.writeInstallMarker(); err != nil {
			return err
		}
		s.needsCatchup.Store(true)
		s.fenced.Store(true)
		p.writeMu.Lock()
		closeErr := p.closeDBLocked()
		p.writeMu.Unlock()
		if closeErr != nil {
			return closeErr
		}
		if memLSN > 0 {
			if err := s.quarantinePebbleLocked(memLSN, walSt.DurableLSN, bounded); err != nil {
				return err
			}
		}
		if err := s.resetPebbleToEmptyLocked(); err != nil {
			return err
		}
		if bounded {
			return fmt.Errorf("%w: idempotency pebble lsn %d behind wal baseline (reset=%d ckpt=%d)", ErrNeedCatchup, memLSN, rst.LSN, ckpt)
		}
		return nil
	}

	if bounded && memLSN > maxLSN {
		s.fenced.Store(true)
		mErr := p.writeInstallMarker()
		s.needsCatchup.Store(true)
		if mErr != nil {
			return errors.Join(fmt.Errorf("%w: idempotency pebble lsn %d exceeds requested rollback lsn %d", ErrNeedCatchup, memLSN, maxLSN), mErr)
		}
		return fmt.Errorf("%w: idempotency pebble lsn %d exceeds requested rollback lsn %d", ErrNeedCatchup, memLSN, maxLSN)
	}

	// Clear overlay and replay only WAL records strictly above memLSN.
	s.clearAllStripes()
	clear(s.pendingReplicated)
	s.pendingReplicated = nil
	s.pendingMinLSN.Store(0)

	if memTerm > s.term.Load() {
		s.term.Store(memTerm)
	}
	if walSt.LastTerm > s.term.Load() && !bounded {
		s.term.Store(walSt.LastTerm)
	}
	s.lastSnapLSN = diskLSN

	lastLSN := memLSN
	var replayFrom uint64
	if memLSN > 0 {
		replayFrom = memLSN + 1
	}

	if !bounded || maxLSN > 0 {
		fromLSN := max(ckpt, replayFrom)
		if !bounded && s.commitTracking.Load() {
			s.committedLSN.Store(max(memLSN, s.wal.CommittedLSN(s.shardID)))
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

	if bounded {
		s.appliedLSN.Store(maxLSN)
		s.committedLSN.Store(min(s.committedLSN.Load(), maxLSN))
	} else {
		endLSN := max(lastLSN, s.DurableLSN())
		s.appliedLSN.Store(endLSN)
		if s.commitTracking.Load() {
			initCommit := s.wal.CommittedLSN(s.shardID)
			if ckpt > 0 && ckpt-1 > initCommit {
				initCommit = ckpt - 1
			}
			if memLSN > initCommit {
				initCommit = memLSN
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
		// Only advance the WAL coordinator checkpoint up to diskLSN (what is
		// actually fsynced in Pebble SSTs), never past volatile memtable state.
		if s.walCoord != nil && diskLSN > 0 {
			s.walCoord.UpdateCheckpoint(s.shardID, diskLSN+1)
		}
	}
	if s.getReadCommitWaiter() != nil || s.getReplicationHook() != nil {
		s.commitTracking.Store(true)
	}
	return nil
}

// installSnapshotPebbleLocked handles Restore() when Pebble backend is active.
// Caller must hold reclaimMu and applyMu.
func (s *IdemStore) installSnapshotPebbleLocked(items []idemSnapItem, term, snapLSN, prefixHash uint64) error {
	p := s.pebble
	if err := p.writeInstallMarker(); err != nil {
		return err
	}
	s.needsCatchup.Store(true)

	// Build, populate, and flush the replacement Pebble DB BEFORE publishing
	// p.db so concurrent readers never observe a half-populated database.
	p.writeMu.Lock()
	if err := p.closeDBLocked(); err != nil {
		p.writeMu.Unlock()
		return err
	}
	if err := p.wipeLocal(); err != nil {
		p.writeMu.Unlock()
		return err
	}
	db, _, _, _, err := p.openDB(false)
	if err != nil {
		p.writeMu.Unlock()
		return err
	}
	applyErr := applyOverlayBatchToDB(db, items, snapLSN > 0 || term > 0 || prefixHash > 0, term, snapLSN, prefixHash)
	var flushErr error
	if applyErr == nil {
		flushErr = db.Flush()
	}
	p.writeMu.Unlock()
	if applyErr != nil {
		_ = db.Close()
		return applyErr
	}
	if flushErr != nil {
		_ = db.Close()
		return flushErr
	}

	s.stageMu.Lock()
	s.ensureWALRegistered()
	if s.wal != nil {
		if err := s.wal.AppendShardReset(s.shardID, term, snapLSN, prefixHash); err != nil {
			s.stageMu.Unlock()
			_ = db.Close()
			return err
		}
		if snapLSN > 0 {
			if err := s.wal.PersistCommittedLSN(s.shardID, snapLSN); err != nil {
				s.stageMu.Unlock()
				_ = db.Close()
				return err
			}
		}
	}
	if s.walCoord != nil {
		if snapLSN > 0 {
			s.walCoord.ResetShardCheckpoint(s.shardID, snapLSN+1)
		} else {
			s.walCoord.ResetShardCheckpoint(s.shardID, 0)
		}
	}
	s.stageMu.Unlock()

	if err := p.removeInstallMarker(); err != nil {
		_ = db.Close()
		return err
	}

	p.writeMu.Lock()
	p.dbMu.Lock()
	oldDB := p.db
	p.db = db
	p.dbMu.Unlock()
	p.setMetaState(term, snapLSN, prefixHash)
	p.writeMu.Unlock()
	if oldDB != nil {
		_ = oldDB.Close()
	}

	p.sweepCursor = nil
	s.clearAllStripes()
	clear(s.pendingReplicated)
	s.pendingReplicated = nil
	s.pendingMinLSN.Store(0)
	s.lastSnapLSN = snapLSN
	s.term.Store(term)
	s.appliedLSN.Store(snapLSN)
	s.committedLSN.Store(snapLSN)
	s.needsCatchup.Store(false)
	return nil
}

// wipeDiskSnapshotPebbleLocked handles WipeDiskSnapshot() when Pebble backend
// is active. Caller must hold reclaimMu and applyMu.
func (s *IdemStore) wipeDiskSnapshotPebbleLocked(reopen bool) error {
	p := s.pebble

	p.snapMu.Lock()
	pins := p.pins
	p.pins = nil
	p.pinsByID = nil
	installDir := p.installDir
	p.installActive = false
	p.installDir = ""
	p.snapMu.Unlock()
	p.installing.Store(false)
	for _, pin := range pins {
		_ = p.fs.RemoveAll(pin.dir)
	}
	if installDir != "" {
		_ = p.fs.RemoveAll(installDir)
	}

	p.writeMu.Lock()
	closeErr := p.closeDBLocked()
	wipeErr := p.wipeLocal()
	markerErr := p.removeInstallMarker()
	var openErr error
	if reopen && !s.closed.Load() && closeErr == nil && wipeErr == nil {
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
	s.lastSnapLSN = 0
	s.needsCatchup.Store(false)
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
