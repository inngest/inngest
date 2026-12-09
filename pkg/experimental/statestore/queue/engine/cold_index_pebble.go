package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/bloom"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

const (
	// DefaultColdIndexMemTableBytes is the default Pebble memtable budget for
	// PebbleColdIndex (4 MiB).
	DefaultColdIndexMemTableBytes = 4 << 20

	coldIdxDataBlockBytes  = 32 << 10
	coldIdxIndexBlockBytes = 256 << 10
	coldIdxBloomBitsPerKey = 10

	coldIdxPrefixGroup      byte = 'g' // 0x67
	coldIdxPrefixHash       byte = 'h' // 0x68
	coldIdxPrefixItem       byte = 'i' // 0x69
	coldIdxPrefixMeta       byte = 'm' // 0x6D
	coldIdxPrefixPtr        byte = 'p' // 0x70
	coldIdxPrefixQueue      byte = 'q' // 0x71
	coldIdxPrefixReadyScope byte = 'r' // 0x72
	coldIdxPrefixReadyPtr   byte = 's' // 0x73

	coldIdxPrefixLen            = 1 + 16                  // 17 B: prefix byte + 16-byte hash/scope
	coldIdxItemKeyLen           = 1 + 16 + 8              // 25 B: 'i' + ItemKey + ^SpillEpoch
	coldIdxGroupKeyLen          = 1 + 16 + 16 + 8         // 41 B: 'g' + GroupID + ItemKey + ^SpillEpoch
	coldIdxHashKeyLen           = 1 + 16 + 8              // 25 B: 'h' + PointerHash + ^SpillEpoch
	coldIdxPtrKeyLen            = 1 + 16 + 16 + 8         // 41 B: 'p' + ScopeL4 + PointerHash + ^SpillEpoch
	coldIdxQueueKeyLen          = 1 + 16 + 1 + 8 + 16 + 8 // 50 B: 'q' + PointerHash + Lane + orderInt64(AtMS) + ItemKey + ^SpillEpoch
	coldIdxReadyPtrKeyLen       = 1 + 16 + 8 + 16 + 8     // 49 B: 's' + ScopeL4 + orderInt64(MinAtMS) + PointerHash + ^SpillEpoch
	coldIdxReadyScopeKeyLen     = 1 + 8 + 16 + 8          // 33 B: 'r' + orderInt64(MinAtMS) + ScopeL4 + ^SpillEpoch
	coldIdxItemValFixedLen      = 74                      // GroupID(16)+PtrHash(16)+AtMS(8)+EnqLSN(8)+MutLSN(8)+BlkID(4)+BlkEpoch(8)+Slot(2)+BlkType(1)+Flags(1)+ItemIDLen(2)
	coldIdxItemValMutLSNOff     = 48
	coldIdxGroupValLen          = 56 // PtrHash(16)+AtMS(8)+EnqLSN(8)+MutLSN(8)+BlkID(4)+BlkEpoch(8)+Slot(2)+BlkType(1)+Flags(1)
	coldIdxGroupValMutLSNOff    = 32
	coldIdxHashLiveValLen       = 1 + queue.PointerKeyWireLen // 85 B: flags(1)+PointerKey(84)
	coldIdxPtrLiveValLenV1      = 74                          // flags(1)+ver(1)+9*int64(72)
	coldIdxPtrLiveValLen        = 82                          // flags(1)+ver(1)+9*int64(72)+ShallowTombSafeLSN(8)
	coldIdxPtrValVersionV1      = uint8(1)
	coldIdxPtrValVersion        = uint8(2)
	coldIdxQueueDelValLen       = 9  // flags(1)+MaxMutLSN(8)
	coldIdxQueueValFixedLen     = 57 // flags(1)+GroupID(16)+EnqLSN(8)+LastMutLSN(8)+ItemFlags(2)+Attempt(4)+Scav(4)+Prov(4)+IDLen(2)+CKLen(4)+PLLen(4)
	coldIdxReadyPtrLiveValLen   = 9  // flags(1)+ColdCount(8)
	coldIdxReadyScopeLiveValLen = 49 // flags(1)+L1(16)+L2(16)+L3(16)
	coldIdxMetaValLenV1         = 16 // MaxWrittenEpoch(8)+CommittedEpoch(8)
	coldIdxMetaValLenV2         = 25 // MaxWrittenEpoch(8)+CommittedEpoch(8)+FormatVersion(1)+ScrubSealedEpoch(8)
	coldIdxFormatV1             = uint8(1)
	coldIdxFormatV2             = uint8(2)
	coldIdxFormatV3             = uint8(3)

	coldIdxFlagIsWheel      uint8 = 1 << 0
	coldIdxFlagColdLocValid uint8 = 1 << 1
	coldIdxFlagDeleted      uint8 = 1 << 2
	coldIdxFlagIsShallow    uint8 = 1 << 3

	coldIdxPtrFlagParked      uint8 = 1 << 0
	coldIdxPtrFlagSequential  uint8 = 1 << 1
	coldIdxPtrFlagDeleted     uint8 = coldIdxFlagDeleted
	coldIdxPtrFlagTierShift         = 3
	coldIdxPtrFlagTierMask    uint8 = 0x3 << coldIdxPtrFlagTierShift
	coldIdxPtrLiveFlagsMask   uint8 = coldIdxPtrFlagParked | coldIdxPtrFlagSequential | coldIdxPtrFlagTierMask
)

func isColdIdxPrefixedKeyV2(prefix byte) bool {
	return prefix == coldIdxPrefixItem ||
		prefix == coldIdxPrefixGroup ||
		prefix == coldIdxPrefixHash ||
		prefix == coldIdxPrefixPtr ||
		prefix == coldIdxPrefixQueue
}

func isColdIdxPrefixedKey(prefix byte) bool {
	return isColdIdxPrefixedKeyV2(prefix) || prefix == coldIdxPrefixReadyPtr
}

var (
	coldIdxMetaKey     = []byte{coldIdxPrefixMeta}
	coldIdxIterOptions = pebble.IterOptions{
		UseL6Filters: true,
	}
)

// coldIndexComparerV1 matches the legacy on-disk comparer ("statestore.queue.coldidx/v1")
// whose 17-byte prefix Split covered only 'i' and 'g'. Used solely to open
// pre-existing v1 directories read-only during one-way migration to v3.
var coldIndexComparerV1 = &pebble.Comparer{
	Name:                 "statestore.queue.coldidx/v1",
	Compare:              bytes.Compare,
	Equal:                bytes.Equal,
	ComparePointSuffixes: bytes.Compare,
	CompareRangeSuffixes: bytes.Compare,
	AbbreviatedKey:       pebble.DefaultComparer.AbbreviatedKey,
	Separator:            pebble.DefaultComparer.Separator,
	Successor:            pebble.DefaultComparer.Successor,
	FormatKey:            pebble.DefaultComparer.FormatKey,
	Split: func(key []byte) int {
		if len(key) >= coldIdxPrefixLen && (key[0] == coldIdxPrefixItem || key[0] == coldIdxPrefixGroup) {
			return coldIdxPrefixLen
		}
		return len(key)
	},
	ImmediateSuccessor: func(dst, a []byte) []byte {
		if len(a) == coldIdxPrefixLen && (a[0] == coldIdxPrefixItem || a[0] == coldIdxPrefixGroup) {
			for i := coldIdxPrefixLen - 1; i >= 0; i-- {
				if a[i] != 0xff {
					dst = append(dst, a[:i]...)
					return append(dst, a[i]+1)
				}
			}
		}
		return append(append(dst, a...), 0x00)
	},
}

// coldIndexComparerV2 matches the legacy on-disk comparer ("statestore.queue.coldidx/v2")
// whose 17-byte prefix Split covered 'i', 'g', 'h', 'p', and 'q'. Used solely
// to open pre-existing v2 directories read-only during one-way migration to v3.
var coldIndexComparerV2 = &pebble.Comparer{
	Name:                 "statestore.queue.coldidx/v2",
	Compare:              bytes.Compare,
	Equal:                bytes.Equal,
	ComparePointSuffixes: bytes.Compare,
	CompareRangeSuffixes: bytes.Compare,
	AbbreviatedKey:       pebble.DefaultComparer.AbbreviatedKey,
	Separator:            pebble.DefaultComparer.Separator,
	Successor:            pebble.DefaultComparer.Successor,
	FormatKey:            pebble.DefaultComparer.FormatKey,
	Split: func(key []byte) int {
		if len(key) >= coldIdxPrefixLen && isColdIdxPrefixedKeyV2(key[0]) {
			return coldIdxPrefixLen
		}
		return len(key)
	},
	ImmediateSuccessor: func(dst, a []byte) []byte {
		if len(a) == coldIdxPrefixLen && isColdIdxPrefixedKeyV2(a[0]) {
			for i := coldIdxPrefixLen - 1; i >= 0; i-- {
				if a[i] != 0xff {
					dst = append(dst, a[:i]...)
					return append(dst, a[i]+1)
				}
			}
		}
		return append(append(dst, a...), 0x00)
	},
}

// coldIndexComparer configures Pebble ("statestore.queue.coldidx/v3") with a
// 17-byte prefix Split for 'i', 'g', 'h', 'p', 'q', and 's' records so Pebble
// builds 10-bit prefix Bloom filters over each family's 17-byte routing prefix.
// Ready-scope keys ('r') are range-scanned so Split returns len(key).
//
// Downgrade safety: using a distinct comparer name (".../v3") ensures Pebble's
// versionSet.load rejects an older v1 or v2 binary BEFORE scheduling background
// compaction or mutating any SST, preventing Bloom-filter corruption on a
// failed downgrade. Pre-existing v1 and v2 directories are migrated read-only
// to v3 on open.
var coldIndexComparer = &pebble.Comparer{
	Name:                 "statestore.queue.coldidx/v3",
	Compare:              bytes.Compare,
	Equal:                bytes.Equal,
	ComparePointSuffixes: bytes.Compare,
	CompareRangeSuffixes: bytes.Compare,
	AbbreviatedKey:       pebble.DefaultComparer.AbbreviatedKey,
	Separator:            pebble.DefaultComparer.Separator,
	Successor:            pebble.DefaultComparer.Successor,
	FormatKey:            pebble.DefaultComparer.FormatKey,
	Split: func(key []byte) int {
		if len(key) >= coldIdxPrefixLen && isColdIdxPrefixedKey(key[0]) {
			return coldIdxPrefixLen
		}
		return len(key)
	},
	ImmediateSuccessor: func(dst, a []byte) []byte {
		if len(a) == coldIdxPrefixLen && isColdIdxPrefixedKey(a[0]) {
			for i := coldIdxPrefixLen - 1; i >= 0; i-- {
				if a[i] != 0xff {
					dst = append(dst, a[:i]...)
					return append(dst, a[i]+1)
				}
			}
		}
		return append(append(dst, a...), 0x00)
	},
}

// PebbleColdIndexOptions configures one PebbleColdIndex instance.
type PebbleColdIndexOptions struct {
	// Dir is the directory storing the Pebble database. Required.
	Dir string
	// FS is the Pebble VFS hosting Dir. Nil defaults to vfs.Default.
	FS vfs.FS
	// Cache is an optional shared Pebble block cache. Nil lets Pebble create a
	// small private cache for this index.
	Cache *pebble.Cache
	// MemTableBytes is the Pebble memtable size. Zero defaults to
	// DefaultColdIndexMemTableBytes (4 MiB).
	MemTableBytes uint64
}

type pebbleColdIdxPin struct {
	id       uint64
	dir      string
	files    map[string]struct{}
	refs     int
	unpinned bool
}

// PebbleColdIndex implements ColdIndex on top of an un-WALed Pebble v2 DB with
// 17-byte prefix Bloom filters and hardlinked checkpoint catchup snapshots.
//
// Lock ordering: flushSem is always acquired before mu (lockrank.QueueColdIndex)
// when both are needed. mu is never held across blocking flush I/O or snapshot
// chunk file I/O.
type PebbleColdIndex struct {
	opts PebbleColdIndexOptions
	fs   vfs.FS

	flushSem chan struct{}

	// mu (lockrank.QueueColdIndex) guards db/batch lifecycle, epoch metadata,
	// snapshot pins, and install staging state. Concurrent point/group reads
	// take RLock; writes and lifecycle swaps take Lock.
	mu               lockrank.RWMutex[lockrank.QueueColdIndex]
	db               *pebble.DB
	batch            *pebble.Batch
	itemValBuf       []byte
	queueValBuf      []byte
	closed           bool
	maxWrittenEpoch  uint64
	committedEpoch   uint64
	formatVersion    uint8
	scrubSealedEpoch uint64
	writeSeq         uint64
	flushedSeq       uint64

	nextPinID       uint64
	pins            []*pebbleColdIdxPin
	pinsByID        map[uint64]*pebbleColdIdxPin
	installing      bool
	installDraining bool
	installDir      string

	ioCond          *sync.Cond
	activeIO        int
	activeInstallIO int
	activePinReads  int
	readDrainers    int
	drainingReadIO  atomic.Bool
	activeReadIO    atomic.Int64

	maxWrittenEpochAtomic atomic.Uint64

	bgErr             chan error
	lastBgErr         atomic.Pointer[error]
	lastFlushErr      atomic.Pointer[error]
	lastCompactionErr atomic.Pointer[error]
}

var _ ColdIndex = (*PebbleColdIndex)(nil)

// OpenPebbleColdIndex opens or creates a PebbleColdIndex at opts.Dir.
func OpenPebbleColdIndex(opts PebbleColdIndexOptions) (*PebbleColdIndex, error) {
	if opts.Dir == "" {
		return nil, fmt.Errorf("statestore/queue: PebbleColdIndex requires non-empty Dir: %w", ErrColdIndexInvalidArg)
	}
	if opts.FS == nil {
		opts.FS = vfs.Default
	}
	if opts.MemTableBytes == 0 {
		opts.MemTableBytes = DefaultColdIndexMemTableBytes
	}

	p := &PebbleColdIndex{
		opts:     opts,
		fs:       opts.FS,
		flushSem: make(chan struct{}, 1),
		bgErr:    make(chan error, 1),
	}
	p.ioCond = sync.NewCond(&p.mu)

	if err := p.recoverLeftoverMigration(); err != nil {
		return nil, err
	}

	_, statErr := p.fs.Stat(p.opts.Dir)
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return nil, fmt.Errorf("statestore/queue: stat cold index dir %s: %w", p.opts.Dir, statErr)
	}
	created := errors.Is(statErr, os.ErrNotExist)

	db, maxEp, commEp, fmtVer, sealedEp, err := p.openDB(false)
	if err != nil {
		return nil, err
	}
	if created {
		if err := syncColdIdxParentDir(p.fs, p.parentDir()); err != nil && !errors.Is(err, os.ErrNotExist) {
			_ = db.Close()
			return nil, fmt.Errorf("statestore/queue: sync parent dir after creating cold index dir: %w", err)
		}
	}
	p.cleanupMigrationBackups()

	p.db = db
	p.batch = db.NewBatch()
	p.maxWrittenEpoch = maxEp
	p.committedEpoch = commEp
	p.formatVersion = fmtVer
	p.scrubSealedEpoch = sealedEp
	p.maxWrittenEpochAtomic.Store(maxEp)
	return p, nil
}

func (p *PebbleColdIndex) openDB(mustExist bool) (*pebble.DB, uint64, uint64, uint8, uint64, error) {
	newOpts := func(cmp *pebble.Comparer, readOnly bool) *pebble.Options {
		po := &pebble.Options{
			FS:                 p.fs,
			Cache:              p.opts.Cache,
			Comparer:           cmp,
			DisableWAL:         true,
			ErrorIfNotExists:   mustExist || readOnly,
			ReadOnly:           readOnly,
			FormatMajorVersion: pebble.FormatNewest,
			Logger:             quietColdIndexLogger{},
			MemTableSize:       p.opts.MemTableBytes,
		}
		if !readOnly {
			po.EventListener = &pebble.EventListener{
				FlushEnd: func(info pebble.FlushInfo) {
					// Pebble reports an unexported "pebble: empty table" sentinel to
					// FlushEnd when flushing an empty/fully-shadowed memtable (it is
					// never passed to BackgroundError and is not a storage error).
					if info.Err != nil && info.Err.Error() != "pebble: empty table" {
						errCopy := info.Err
						p.lastFlushErr.Store(&errCopy)
						select {
						case p.bgErr <- info.Err:
						default:
						}
					} else {
						p.lastFlushErr.Store(nil)
					}
				},
				CompactionEnd: func(info pebble.CompactionInfo) {
					if info.Err != nil {
						if !errors.Is(info.Err, pebble.ErrCancelledCompaction) {
							errCopy := info.Err
							p.lastCompactionErr.Store(&errCopy)
						}
					} else {
						p.lastCompactionErr.Store(nil)
					}
				},
				BackgroundError: func(err error) {
					if err != nil {
						errCopy := err
						p.lastBgErr.Store(&errCopy)
						select {
						case p.bgErr <- err:
						default:
						}
					}
				},
			}
		}
		po.Levels[0].BlockSize = coldIdxDataBlockBytes
		po.Levels[0].IndexBlockSize = coldIdxIndexBlockBytes
		po.Levels[0].FilterPolicy = bloom.FilterPolicy(coldIdxBloomBitsPerKey)
		// Index values ('i'/'g'/'h'/'p') are compact (~56-108 B) and shallow FIFO
		// ('q') holds bounded payloads (< ShallowColdMaxBytes); keep values inline
		// in sstables for fast single-seek refills.
		return po
	}

	db, err := pebble.Open(p.opts.Dir, newOpts(coldIndexComparer, false))
	if err != nil {
		var srcCmp *pebble.Comparer
		switch {
		case strings.Contains(err.Error(), coldIndexComparerV1.Name):
			srcCmp = coldIndexComparerV1
		case strings.Contains(err.Error(), coldIndexComparerV2.Name):
			srcCmp = coldIndexComparerV2
		}
		if srcCmp != nil {
			// One-way migration of a legacy v1 or v2 directory opened strictly
			// ReadOnly so legacy SSTs are never mutated in place.
			if migErr := p.migrateToV3(srcCmp, newOpts); migErr != nil {
				return nil, 0, 0, 0, 0, fmt.Errorf("statestore/queue: migrate cold index %s (%s->%s): %w", p.opts.Dir, srcCmp.Name, coldIndexComparer.Name, migErr)
			}
			db, err = pebble.Open(p.opts.Dir, newOpts(coldIndexComparer, false))
		}
	}
	if err != nil {
		return nil, 0, 0, 0, 0, fmt.Errorf("statestore/queue: open cold index %s: %w", p.opts.Dir, err)
	}
	maxEp, commEp, fmtVer, sealedEp, err := readColdIdxMeta(db)
	if err != nil {
		_ = db.Close()
		return nil, 0, 0, 0, 0, fmt.Errorf("statestore/queue: read cold index meta %s: %w", p.opts.Dir, err)
	}
	return db, maxEp, commEp, fmtVer, sealedEp, nil
}

func (p *PebbleColdIndex) migrateDirPath() string {
	return p.opts.Dir + ".migrate-v3"
}

func (p *PebbleColdIndex) migrateBackupDirPath() string {
	return p.opts.Dir + ".migrate-bak"
}

// migrateToV3 opens an existing legacy v1 or v2 PebbleColdIndex directory
// read-only, copies all keys and metadata (including ScrubSealedEpoch) into a
// fresh v3 Pebble directory with coldIndexComparer, flushes it durably, and
// swaps it into p.opts.Dir.
func (p *PebbleColdIndex) migrateToV3(srcCmp *pebble.Comparer, newOpts func(cmp *pebble.Comparer, readOnly bool) *pebble.Options) error {
	src, err := pebble.Open(p.opts.Dir, newOpts(srcCmp, true))
	if err != nil {
		return err
	}
	defer func() {
		if src != nil {
			_ = src.Close()
		}
	}()

	maxEp, commEp, _, sealedEp, err := readColdIdxMeta(src)
	if err != nil {
		return err
	}

	migDir := p.migrateDirPath()
	bakDir := p.migrateBackupDirPath()
	_ = p.fs.RemoveAll(migDir)
	_ = p.fs.RemoveAll(bakDir)

	dstOpts := newOpts(coldIndexComparer, false)
	dstOpts.ErrorIfNotExists = false
	dst, err := pebble.Open(migDir, dstOpts)
	if err != nil {
		_ = p.fs.RemoveAll(migDir)
		return err
	}
	closeDst := func() error {
		if dst == nil {
			return nil
		}
		err := dst.Close()
		dst = nil
		return err
	}

	it, err := src.NewIter(nil)
	if err != nil {
		_ = closeDst()
		_ = p.fs.RemoveAll(migDir)
		return err
	}
	b := dst.NewBatch()
	const batchFlushKeys = 1024
	pending := 0
	for ok := it.First(); ok; ok = it.Next() {
		k := it.Key()
		if bytes.Equal(k, coldIdxMetaKey) {
			continue
		}
		v, vErr := it.ValueAndErr()
		if vErr != nil {
			_ = b.Close()
			_ = it.Close()
			_ = closeDst()
			_ = p.fs.RemoveAll(migDir)
			return vErr
		}
		if err := b.Set(k, v, nil); err != nil {
			_ = b.Close()
			_ = it.Close()
			_ = closeDst()
			_ = p.fs.RemoveAll(migDir)
			return err
		}
		pending++
		if pending >= batchFlushKeys {
			if err := dst.Apply(b, pebble.NoSync); err != nil {
				_ = b.Close()
				_ = it.Close()
				_ = closeDst()
				_ = p.fs.RemoveAll(migDir)
				return err
			}
			b.Reset()
			pending = 0
		}
	}
	if err := it.Error(); err != nil {
		_ = b.Close()
		_ = it.Close()
		_ = closeDst()
		_ = p.fs.RemoveAll(migDir)
		return err
	}
	if err := it.Close(); err != nil {
		_ = b.Close()
		_ = closeDst()
		_ = p.fs.RemoveAll(migDir)
		return err
	}

	var metaBuf [coldIdxMetaValLenV2]byte
	metaVal := encodeColdIdxMeta(&metaBuf, maxEp, commEp, coldIdxFormatV3, sealedEp)
	if err := b.Set(coldIdxMetaKey, metaVal, nil); err != nil {
		_ = b.Close()
		_ = closeDst()
		_ = p.fs.RemoveAll(migDir)
		return err
	}
	if err := dst.Apply(b, pebble.NoSync); err != nil {
		_ = b.Close()
		_ = closeDst()
		_ = p.fs.RemoveAll(migDir)
		return err
	}
	if err := b.Close(); err != nil {
		_ = closeDst()
		_ = p.fs.RemoveAll(migDir)
		return err
	}
	if err := dst.Flush(); err != nil {
		_ = closeDst()
		_ = p.fs.RemoveAll(migDir)
		return err
	}
	if err := closeDst(); err != nil {
		_ = p.fs.RemoveAll(migDir)
		return err
	}
	if err := src.Close(); err != nil {
		src = nil
		_ = p.fs.RemoveAll(migDir)
		return err
	}
	src = nil

	if err := syncColdIdxVFSDir(p.fs, migDir); err != nil {
		_ = p.fs.RemoveAll(migDir)
		return err
	}
	if err := p.fs.Rename(p.opts.Dir, bakDir); err != nil {
		_ = p.fs.RemoveAll(migDir)
		return err
	}
	if err := p.fs.Rename(migDir, p.opts.Dir); err != nil {
		_ = p.fs.Rename(bakDir, p.opts.Dir)
		_ = p.fs.RemoveAll(migDir)
		return err
	}
	// Persist the directory swap before removing bakDir so a crash cannot lose
	// both the backup and the newly renamed directory entry.
	if err := syncColdIdxVFSDir(p.fs, p.parentDir()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	_ = p.fs.RemoveAll(bakDir)
	if err := syncColdIdxVFSDir(p.fs, p.parentDir()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

type quietColdIndexLogger struct{}

func (quietColdIndexLogger) Infof(string, ...any) {}

func (quietColdIndexLogger) Errorf(format string, args ...any) {
	pebble.DefaultLogger.Errorf(format, args...)
}

func (quietColdIndexLogger) Fatalf(format string, args ...any) {
	pebble.DefaultLogger.Fatalf(format, args...)
}

func (*PebbleColdIndex) snapshotIndexTag() string {
	return "pebbleidx"
}

func (p *PebbleColdIndex) parentDir() string {
	return p.fs.PathDir(p.opts.Dir)
}

func (p *PebbleColdIndex) baseName() string {
	return p.fs.PathBase(p.opts.Dir)
}

func (p *PebbleColdIndex) installDirPath() string {
	return p.opts.Dir + ".install"
}

func (p *PebbleColdIndex) quarantineRoot() string {
	return p.opts.Dir + ".quarantine"
}

func (p *PebbleColdIndex) dirTotalBytes(dir string) int64 {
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

// Quarantine closes the current Pebble DB, drains in-flight I/O, resets epoch
// state, and moves opts.Dir into opts.Dir+".quarantine" (or deletes it if it
// alone exceeds sys.QuarantineMaxBytes), pruning oldest quarantine entries to
// stay within sys.QuarantineMaxBytes.
func (p *PebbleColdIndex) Quarantine(lsn uint64, now time.Time, level slog.Level, attrs ...any) error {
	p.flushSem <- struct{}{}
	defer func() { <-p.flushSem }()

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return ErrColdIndexClosed
	}
	p.installing = false
	p.installDir = ""
	p.beginReadDrainLocked()
	defer p.endReadDrainLocked()
	for p.activeIO > 0 || p.activeInstallIO > 0 || p.activeReadIO.Load() > 0 {
		p.ioCond.Wait()
	}
	if p.closed {
		return ErrColdIndexClosed
	}

	if err := p.closeDBLocked(); err != nil {
		return err
	}
	p.maxWrittenEpoch = 0
	p.committedEpoch = 0
	p.formatVersion = coldIdxFormatV1
	p.scrubSealedEpoch = 0
	p.maxWrittenEpochAtomic.Store(0)
	p.writeSeq = 0
	p.flushedSeq = 0
	p.lastCompactionErr.Store(nil)
	p.lastFlushErr.Store(nil)
	p.lastBgErr.Store(nil)

	if _, err := p.fs.Stat(p.opts.Dir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	size := p.dirTotalBytes(p.opts.Dir)
	attrs = append(attrs, "bytes", size)
	if size > sys.QuarantineMaxBytes {
		slog.Error("statestore: local data ahead of the WAL is above the quarantine cap and is deleted", attrs...)
		return errors.Join(p.fs.RemoveAll(p.opts.Dir), syncColdIdxVFSDir(p.fs, p.parentDir()))
	}

	quarRoot := p.quarantineRoot()
	if err := p.fs.MkdirAll(quarRoot, 0o755); err != nil {
		return err
	}
	baseEntry := fmt.Sprintf("%s-%d-%d", p.baseName(), lsn, now.Unix())
	entry := baseEntry
	dest := p.fs.PathJoin(quarRoot, entry)
	for suffix := 1; ; suffix++ {
		_, statErr := p.fs.Stat(dest)
		if errors.Is(statErr, os.ErrNotExist) {
			break
		}
		if statErr != nil {
			return statErr
		}
		entry = fmt.Sprintf("%s-%d", baseEntry, suffix)
		dest = p.fs.PathJoin(quarRoot, entry)
	}
	if err := p.fs.Rename(p.opts.Dir, dest); err != nil {
		return err
	}
	if err := errors.Join(syncColdIdxVFSDir(p.fs, quarRoot), syncColdIdxVFSDir(p.fs, p.parentDir())); err != nil {
		return err
	}
	slog.Log(context.Background(), level, "statestore: local data ahead of the WAL is moved to quarantine", append(attrs, "entry", entry)...)

	// Enforce the quarantine byte cap by keeping newest entries first.
	names, err := p.fs.List(quarRoot)
	if err != nil {
		return err
	}
	slices.SortFunc(names, sys.CompareQuarantineEntriesNewestFirst)
	var total int64
	for _, n := range names {
		full := p.fs.PathJoin(quarRoot, n)
		sz := p.dirTotalBytes(full)
		if total+sz > sys.QuarantineMaxBytes {
			if err := p.fs.RemoveAll(full); err != nil {
				slog.Warn("statestore: failed to prune quarantine entry", append(attrs, "entry", n, "err", err)...)
			}
			continue
		}
		total += sz
	}
	return syncColdIdxVFSDir(p.fs, quarRoot)
}

func (p *PebbleColdIndex) recoverLeftoverMigration() error {
	_ = p.fs.RemoveAll(p.installDirPath())
	_ = p.fs.RemoveAll(p.migrateDirPath())
	_ = p.fs.RemoveAll(p.opts.Dir + ".migrate-v2")
	parent := p.parentDir()
	prefix := p.baseName() + ".ckpt-"
	if names, err := p.fs.List(parent); err == nil {
		for _, name := range names {
			if strings.HasPrefix(name, prefix) {
				_ = p.fs.RemoveAll(p.fs.PathJoin(parent, name))
			}
		}
	}

	_, statErr := p.fs.Stat(p.opts.Dir)
	if statErr == nil {
		// Keep any migration backup intact until openDB(false) succeeds.
		return nil
	}
	if !errors.Is(statErr, os.ErrNotExist) {
		return fmt.Errorf("statestore/queue: stat cold index dir %s: %w", p.opts.Dir, statErr)
	}

	// Recover an interrupted migration swap when opts.Dir was moved aside.
	for _, bakDir := range []string{p.migrateBackupDirPath(), p.opts.Dir + ".migrate-v1-bak"} {
		_, bakErr := p.fs.Stat(bakDir)
		if errors.Is(bakErr, os.ErrNotExist) {
			continue
		}
		if bakErr != nil {
			return fmt.Errorf("statestore/queue: stat migration backup %s: %w", bakDir, bakErr)
		}
		if err := p.fs.Rename(bakDir, p.opts.Dir); err != nil {
			return fmt.Errorf("statestore/queue: restore migration backup %s -> %s: %w", bakDir, p.opts.Dir, err)
		}
		if err := syncColdIdxParentDir(p.fs, p.parentDir()); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("statestore/queue: sync parent dir after restoring migration backup %s: %w", bakDir, err)
		}
		return nil
	}
	return nil
}

func (p *PebbleColdIndex) cleanupMigrationBackups() {
	removed := false
	for _, bakDir := range []string{p.migrateBackupDirPath(), p.opts.Dir + ".migrate-v1-bak"} {
		if _, err := p.fs.Stat(bakDir); err == nil {
			if rmErr := p.fs.RemoveAll(bakDir); rmErr == nil {
				removed = true
			}
		}
	}
	if removed {
		_ = syncColdIdxParentDir(p.fs, p.parentDir())
	}
}

func syncColdIdxVFSDir(fs vfs.FS, dir string) error {
	d, err := fs.OpenDir(dir)
	if err != nil {
		return err
	}
	syncErr := d.Sync()
	closeErr := d.Close()
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}

func syncColdIdxParentDir(fs vfs.FS, dir string) error {
	if fs == vfs.Default {
		d, err := os.Open(dir)
		if err != nil {
			return err
		}
		syncErr := d.Sync()
		closeErr := d.Close()
		if syncErr != nil {
			return syncErr
		}
		return closeErr
	}
	return syncColdIdxVFSDir(fs, dir)
}

func readColdIdxMeta(db *pebble.DB) (maxWritten, committed uint64, formatVer uint8, scrubSealed uint64, err error) {
	v, closer, err := db.Get(coldIdxMetaKey)
	if errors.Is(err, pebble.ErrNotFound) {
		return 0, 0, coldIdxFormatV1, 0, nil
	}
	if err != nil {
		return 0, 0, 0, 0, err
	}
	defer func() { _ = closer.Close() }()
	switch len(v) {
	case coldIdxMetaValLenV1:
		return binary.LittleEndian.Uint64(v[0:8]), binary.LittleEndian.Uint64(v[8:16]), coldIdxFormatV1, 0, nil
	case coldIdxMetaValLenV2:
		if v[16] != coldIdxFormatV2 && v[16] != coldIdxFormatV3 {
			return 0, 0, 0, 0, fmt.Errorf("%w: unsupported cold index meta format version %d", ErrColdIndexCorrupt, v[16])
		}
		return binary.LittleEndian.Uint64(v[0:8]), binary.LittleEndian.Uint64(v[8:16]), v[16], binary.LittleEndian.Uint64(v[17:25]), nil
	default:
		return 0, 0, 0, 0, fmt.Errorf("%w: meta value length %d", ErrColdIndexCorrupt, len(v))
	}
}

func encodeColdIdxMeta(dst *[coldIdxMetaValLenV2]byte, maxWritten, committed uint64, formatVer uint8, scrubSealed uint64) []byte {
	binary.LittleEndian.PutUint64(dst[0:8], maxWritten)
	binary.LittleEndian.PutUint64(dst[8:16], committed)
	if formatVer >= coldIdxFormatV2 || scrubSealed > 0 {
		ver := formatVer
		if ver < coldIdxFormatV2 {
			ver = coldIdxFormatV2
		}
		dst[16] = ver
		binary.LittleEndian.PutUint64(dst[17:25], scrubSealed)
		return dst[:coldIdxMetaValLenV2]
	}
	return dst[:coldIdxMetaValLenV1]
}

func encodeColdIdxItemKey(dst *[coldIdxItemKeyLen]byte, itemKey queue.ItemKey, spillEpoch uint64) {
	dst[0] = coldIdxPrefixItem
	copy(dst[1:17], itemKey[:])
	binary.BigEndian.PutUint64(dst[17:25], ^spillEpoch)
}

func encodeColdIdxGroupKey(dst *[coldIdxGroupKeyLen]byte, groupID [16]byte, itemKey queue.ItemKey, spillEpoch uint64) {
	dst[0] = coldIdxPrefixGroup
	copy(dst[1:17], groupID[:])
	copy(dst[17:33], itemKey[:])
	binary.BigEndian.PutUint64(dst[33:41], ^spillEpoch)
}

func encodeColdIdxFlags(e *ColdIndexEntry) uint8 {
	var flags uint8
	if e.IsWheel {
		flags |= coldIdxFlagIsWheel
	}
	if e.ColdLoc.Valid {
		flags |= coldIdxFlagColdLocValid
	}
	if e.deleted {
		flags |= coldIdxFlagDeleted
	}
	if e.IsShallow {
		flags |= coldIdxFlagIsShallow
	}
	return flags
}

func encodeColdIdxItemVal(dst []byte, e *ColdIndexEntry) []byte {
	need := coldIdxItemValFixedLen + len(e.ItemID)
	if cap(dst) < need {
		dst = make([]byte, need)
	} else {
		dst = dst[:need]
	}
	copy(dst[0:16], e.GroupID[:])
	copy(dst[16:32], e.PointerHash[:])
	binary.LittleEndian.PutUint64(dst[32:40], uint64(e.AtMS))
	binary.LittleEndian.PutUint64(dst[40:48], e.EnqueueLSN)
	binary.LittleEndian.PutUint64(dst[48:56], e.MutLSN)
	binary.LittleEndian.PutUint32(dst[56:60], e.ColdLoc.BlockID)
	binary.LittleEndian.PutUint64(dst[60:68], e.ColdLoc.BlockEpoch)
	binary.LittleEndian.PutUint16(dst[68:70], e.ColdLoc.SlotOrPage)
	dst[70] = byte(e.ColdLoc.BlockType)
	dst[71] = encodeColdIdxFlags(e)
	binary.LittleEndian.PutUint16(dst[72:74], uint16(len(e.ItemID)))
	copy(dst[74:], e.ItemID)
	return dst
}

func decodeColdIdxItemVal(itemKey queue.ItemKey, spillEpoch uint64, v []byte) (ColdIndexEntry, error) {
	if len(v) < coldIdxItemValFixedLen {
		return ColdIndexEntry{}, fmt.Errorf("%w: item value length %d", ErrColdIndexCorrupt, len(v))
	}
	itemIDLen := int(binary.LittleEndian.Uint16(v[72:74]))
	if len(v) != coldIdxItemValFixedLen+itemIDLen {
		return ColdIndexEntry{}, fmt.Errorf("%w: item value length %d != %d+%d", ErrColdIndexCorrupt, len(v), coldIdxItemValFixedLen, itemIDLen)
	}
	flags := v[71]
	var e ColdIndexEntry
	e.ItemIDHash = itemKey
	copy(e.GroupID[:], v[0:16])
	copy(e.PointerHash[:], v[16:32])
	e.AtMS = int64(binary.LittleEndian.Uint64(v[32:40]))
	e.EnqueueLSN = binary.LittleEndian.Uint64(v[40:48])
	e.MutLSN = binary.LittleEndian.Uint64(v[48:56])
	e.ColdLoc = coldqueue.ColdLocHint{
		BlockID:    binary.LittleEndian.Uint32(v[56:60]),
		BlockEpoch: binary.LittleEndian.Uint64(v[60:68]),
		SlotOrPage: binary.LittleEndian.Uint16(v[68:70]),
		BlockType:  coldqueue.BlockType(v[70]),
		Valid:      (flags & coldIdxFlagColdLocValid) != 0,
	}
	e.IsWheel = (flags & coldIdxFlagIsWheel) != 0
	e.IsShallow = (flags & coldIdxFlagIsShallow) != 0
	e.deleted = (flags & coldIdxFlagDeleted) != 0
	e.SpillEpoch = spillEpoch
	if itemIDLen > 0 {
		e.ItemID = make([]byte, itemIDLen)
		copy(e.ItemID, v[74:])
	}
	return e, nil
}

func encodeColdIdxGroupVal(dst *[coldIdxGroupValLen]byte, e *ColdIndexEntry) {
	copy(dst[0:16], e.PointerHash[:])
	binary.LittleEndian.PutUint64(dst[16:24], uint64(e.AtMS))
	binary.LittleEndian.PutUint64(dst[24:32], e.EnqueueLSN)
	binary.LittleEndian.PutUint64(dst[32:40], e.MutLSN)
	binary.LittleEndian.PutUint32(dst[40:44], e.ColdLoc.BlockID)
	binary.LittleEndian.PutUint64(dst[44:52], e.ColdLoc.BlockEpoch)
	binary.LittleEndian.PutUint16(dst[52:54], e.ColdLoc.SlotOrPage)
	dst[54] = byte(e.ColdLoc.BlockType)
	dst[55] = encodeColdIdxFlags(e)
}

func decodeColdIdxGroupVal(groupID [16]byte, itemKey queue.ItemKey, spillEpoch uint64, v []byte) (ColdIndexEntry, error) {
	if len(v) != coldIdxGroupValLen {
		return ColdIndexEntry{}, fmt.Errorf("%w: group value length %d", ErrColdIndexCorrupt, len(v))
	}
	flags := v[55]
	var ptrHash coldqueue.PointerHash
	copy(ptrHash[:], v[0:16])
	return ColdIndexEntry{
		ItemIDHash:  itemKey,
		GroupID:     groupID,
		PointerHash: ptrHash,
		AtMS:        int64(binary.LittleEndian.Uint64(v[16:24])),
		EnqueueLSN:  binary.LittleEndian.Uint64(v[24:32]),
		MutLSN:      binary.LittleEndian.Uint64(v[32:40]),
		ColdLoc: coldqueue.ColdLocHint{
			BlockID:    binary.LittleEndian.Uint32(v[40:44]),
			BlockEpoch: binary.LittleEndian.Uint64(v[44:52]),
			SlotOrPage: binary.LittleEndian.Uint16(v[52:54]),
			BlockType:  coldqueue.BlockType(v[54]),
			Valid:      (flags & coldIdxFlagColdLocValid) != 0,
		},
		IsWheel:    (flags & coldIdxFlagIsWheel) != 0,
		IsShallow:  (flags & coldIdxFlagIsShallow) != 0,
		SpillEpoch: spillEpoch,
		deleted:    (flags & coldIdxFlagDeleted) != 0,
	}, nil
}

func (p *PebbleColdIndex) checkWritableEpochLocked(epoch uint64) error {
	if epoch == 0 {
		return fmt.Errorf("statestore/queue: cold index epoch must be > 0: %w", ErrColdIndexInvalidArg)
	}
	if epoch <= p.scrubSealedEpoch {
		return fmt.Errorf("statestore/queue: cold index epoch %d <= scrub-sealed epoch %d: %w", epoch, p.scrubSealedEpoch, ErrColdIndexInvalidArg)
	}
	return nil
}

// PutBatch writes 'i' and 'g' records for entries under spillEpoch and bumps
// MaxWrittenEpoch in 'm' within a single un-synced Pebble batch.
func (p *PebbleColdIndex) PutBatch(spillEpoch uint64, entries []ColdIndexEntry) error {
	if spillEpoch == 0 {
		return fmt.Errorf("statestore/queue: cold index spillEpoch must be > 0: %w", ErrColdIndexInvalidArg)
	}
	for i := range entries {
		if len(entries[i].ItemID) > math.MaxUint16 {
			return fmt.Errorf("statestore/queue: cold index ItemID length %d exceeds uint16: %w", len(entries[i].ItemID), ErrColdIndexInvalidArg)
		}
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.db == nil {
		return ErrColdIndexClosed
	}
	if err := p.checkWritableEpochLocked(spillEpoch); err != nil {
		return err
	}
	if len(entries) == 0 {
		return nil
	}

	b := p.batch
	b.Reset()
	defer b.Reset()
	var itemKeyBuf [coldIdxItemKeyLen]byte
	var groupKeyBuf [coldIdxGroupKeyLen]byte
	var groupValBuf [coldIdxGroupValLen]byte
	itemValBuf := p.itemValBuf
	defer func() {
		if cap(itemValBuf) <= 64<<10 {
			p.itemValBuf = itemValBuf[:0]
		} else {
			p.itemValBuf = nil
		}
	}()
	// Since every write updates MaxWrittenEpoch in the same atomic Pebble batch,
	// no record can already exist at spillEpoch when spillEpoch > p.maxWrittenEpoch.
	checkExistingSameEpoch := spillEpoch <= p.maxWrittenEpoch

	for i := range entries {
		e := entries[i]
		e.deleted = false
		encodeColdIdxItemKey(&itemKeyBuf, e.ItemIDHash, spillEpoch)
		encodeColdIdxGroupKey(&groupKeyBuf, e.GroupID, e.ItemIDHash, spillEpoch)
		if checkExistingSameEpoch {
			if exists, isDel, _, gErr := p.inspectExistingItemOrGroupLocked(itemKeyBuf[:], false); gErr != nil {
				return gErr
			} else if exists && isDel {
				return fmt.Errorf("statestore/queue: cannot overwrite item delete marker with live record at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
			}
			if exists, isDel, _, gErr := p.inspectExistingItemOrGroupLocked(groupKeyBuf[:], true); gErr != nil {
				return gErr
			} else if exists && isDel {
				return fmt.Errorf("statestore/queue: cannot overwrite group delete marker with live record at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
			}
		}
		itemValBuf = encodeColdIdxItemVal(itemValBuf, &e)
		if err := b.Set(itemKeyBuf[:], itemValBuf, nil); err != nil {
			return err
		}
		encodeColdIdxGroupVal(&groupValBuf, &e)
		if err := b.Set(groupKeyBuf[:], groupValBuf[:], nil); err != nil {
			return err
		}
	}

	newMax := p.maxWrittenEpoch
	if spillEpoch > newMax {
		newMax = spillEpoch
		var metaBuf [coldIdxMetaValLenV2]byte
		metaVal := encodeColdIdxMeta(&metaBuf, newMax, p.committedEpoch, p.formatVersion, p.scrubSealedEpoch)
		if err := b.Set(coldIdxMetaKey, metaVal, nil); err != nil {
			return err
		}
	}

	if err := p.db.Apply(b, pebble.NoSync); err != nil {
		return err
	}
	if newMax != p.maxWrittenEpoch {
		p.maxWrittenEpoch = newMax
		p.maxWrittenEpochAtomic.Store(newMax)
	}
	p.writeSeq++
	return nil
}

// MarkDeleted writes MVCC-epoch delete markers at retireEpoch for keys and
// advances MaxWrittenEpoch.
func (p *PebbleColdIndex) MarkDeleted(retireEpoch uint64, keys []ColdIndexDeleteKey) error {
	if retireEpoch == 0 {
		return fmt.Errorf("statestore/queue: cold index retireEpoch must be > 0: %w", ErrColdIndexInvalidArg)
	}
	itemMarkers, groupMarkers := mergeDeleteKeysForMark(keys)

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.db == nil {
		return ErrColdIndexClosed
	}
	if err := p.checkWritableEpochLocked(retireEpoch); err != nil {
		return err
	}
	if len(itemMarkers) == 0 && len(groupMarkers) == 0 {
		return nil
	}

	b := p.batch
	b.Reset()
	defer b.Reset()
	var itemKeyBuf [coldIdxItemKeyLen]byte
	var groupKeyBuf [coldIdxGroupKeyLen]byte
	var groupValBuf [coldIdxGroupValLen]byte
	itemValBuf := p.itemValBuf
	defer func() {
		if cap(itemValBuf) <= 64<<10 {
			p.itemValBuf = itemValBuf[:0]
		} else {
			p.itemValBuf = nil
		}
	}()
	checkExistingSameEpoch := retireEpoch <= p.maxWrittenEpoch

	for i := range itemMarkers {
		im := itemMarkers[i]
		encodeColdIdxItemKey(&itemKeyBuf, im.ItemIDHash, retireEpoch)
		if checkExistingSameEpoch {
			if exists, isDel, existingMut, gErr := p.inspectExistingItemOrGroupLocked(itemKeyBuf[:], false); gErr != nil {
				return gErr
			} else if exists {
				if !isDel {
					return fmt.Errorf("statestore/queue: cannot overwrite live item record with delete marker at epoch %d: %w", retireEpoch, ErrColdIndexInvalidArg)
				}
				im.MaxMutLSN = mergeColdIdxDeleteMaxMutLSN(existingMut, im.MaxMutLSN)
			}
		}
		marker := ColdIndexEntry{
			ItemIDHash: im.ItemIDHash,
			GroupID:    im.GroupID,
			MutLSN:     im.MaxMutLSN,
			SpillEpoch: retireEpoch,
			deleted:    true,
		}
		itemValBuf = encodeColdIdxItemVal(itemValBuf, &marker)
		if err := b.Set(itemKeyBuf[:], itemValBuf, nil); err != nil {
			return err
		}
	}
	for i := range groupMarkers {
		gm := groupMarkers[i]
		encodeColdIdxGroupKey(&groupKeyBuf, gm.GroupID, gm.ItemIDHash, retireEpoch)
		if checkExistingSameEpoch {
			if exists, isDel, existingMut, gErr := p.inspectExistingItemOrGroupLocked(groupKeyBuf[:], true); gErr != nil {
				return gErr
			} else if exists {
				if !isDel {
					return fmt.Errorf("statestore/queue: cannot overwrite live group record with delete marker at epoch %d: %w", retireEpoch, ErrColdIndexInvalidArg)
				}
				gm.MaxMutLSN = mergeColdIdxDeleteMaxMutLSN(existingMut, gm.MaxMutLSN)
			}
		}
		marker := ColdIndexEntry{
			ItemIDHash: gm.ItemIDHash,
			GroupID:    gm.GroupID,
			MutLSN:     gm.MaxMutLSN,
			SpillEpoch: retireEpoch,
			deleted:    true,
		}
		encodeColdIdxGroupVal(&groupValBuf, &marker)
		if err := b.Set(groupKeyBuf[:], groupValBuf[:], nil); err != nil {
			return err
		}
	}

	newMax := p.maxWrittenEpoch
	if retireEpoch > newMax {
		newMax = retireEpoch
		var metaBuf [coldIdxMetaValLenV2]byte
		metaVal := encodeColdIdxMeta(&metaBuf, newMax, p.committedEpoch, p.formatVersion, p.scrubSealedEpoch)
		if err := b.Set(coldIdxMetaKey, metaVal, nil); err != nil {
			return err
		}
	}

	if err := p.db.Apply(b, pebble.NoSync); err != nil {
		return err
	}
	if newMax != p.maxWrittenEpoch {
		p.maxWrittenEpoch = newMax
		p.maxWrittenEpochAtomic.Store(newMax)
	}
	p.writeSeq++
	return nil
}

// DeleteKeys removes 'i' and 'g' records for every key in keys whose
// spillEpoch <= maxSpillEpoch in a single un-synced Pebble batch.
func (p *PebbleColdIndex) DeleteKeys(maxSpillEpoch uint64, keys []ColdIndexDeleteKey) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.db == nil {
		return ErrColdIndexClosed
	}
	if maxSpillEpoch == 0 || len(keys) == 0 {
		return nil
	}

	it, err := p.db.NewIter(&coldIdxIterOptions)
	if err != nil {
		return err
	}

	b := p.batch
	b.Reset()

	var seekItem [coldIdxItemKeyLen]byte
	var seekGroup [coldIdxGroupKeyLen]byte
	var iterErr error

	for i := range keys {
		k := &keys[i]
		encodeColdIdxItemKey(&seekItem, k.ItemIDHash, maxSpillEpoch)
		for ok := it.SeekPrefixGE(seekItem[:]); ok; ok = it.Next() {
			pk := it.Key()
			if len(pk) != coldIdxItemKeyLen || pk[0] != coldIdxPrefixItem || !bytes.Equal(pk[1:17], k.ItemIDHash[:]) {
				iterErr = fmt.Errorf("%w: unexpected item key length %d", ErrColdIndexCorrupt, len(pk))
				break
			}
			ep := ^binary.BigEndian.Uint64(pk[17:25])
			if ep <= maxSpillEpoch {
				if k.MaxMutLSN > 0 {
					val, valErr := it.ValueAndErr()
					if valErr != nil {
						iterErr = valErr
						break
					}
					if len(val) < coldIdxItemValFixedLen {
						iterErr = fmt.Errorf("%w: item value length %d", ErrColdIndexCorrupt, len(val))
						break
					}
					entMut := binary.LittleEndian.Uint64(val[coldIdxItemValMutLSNOff : coldIdxItemValMutLSNOff+8])
					if (val[71] & coldIdxFlagDeleted) != 0 {
						// Never let a narrow physical delete strip a broader (or delete-all) marker.
						if entMut == 0 || entMut > k.MaxMutLSN {
							continue
						}
					} else if entMut > k.MaxMutLSN {
						continue
					}
				}
				if err := b.Delete(pk, nil); err != nil {
					iterErr = err
					break
				}
			}
		}
		if iterErr == nil {
			iterErr = it.Error()
		}
		if iterErr != nil {
			break
		}

		encodeColdIdxGroupKey(&seekGroup, k.GroupID, k.ItemIDHash, maxSpillEpoch)
		for ok := it.SeekPrefixGE(seekGroup[:]); ok; ok = it.Next() {
			pk := it.Key()
			if len(pk) != coldIdxGroupKeyLen || pk[0] != coldIdxPrefixGroup || !bytes.Equal(pk[1:17], k.GroupID[:]) {
				iterErr = fmt.Errorf("%w: unexpected group key length %d", ErrColdIndexCorrupt, len(pk))
				break
			}
			if !bytes.Equal(pk[17:33], k.ItemIDHash[:]) {
				break
			}
			ep := ^binary.BigEndian.Uint64(pk[33:41])
			if ep <= maxSpillEpoch {
				if k.MaxMutLSN > 0 {
					val, valErr := it.ValueAndErr()
					if valErr != nil {
						iterErr = valErr
						break
					}
					if len(val) != coldIdxGroupValLen {
						iterErr = fmt.Errorf("%w: group value length %d", ErrColdIndexCorrupt, len(val))
						break
					}
					entMut := binary.LittleEndian.Uint64(val[coldIdxGroupValMutLSNOff : coldIdxGroupValMutLSNOff+8])
					if (val[55] & coldIdxFlagDeleted) != 0 {
						if entMut == 0 || entMut > k.MaxMutLSN {
							continue
						}
					} else if entMut > k.MaxMutLSN {
						continue
					}
				}
				if err := b.Delete(pk, nil); err != nil {
					iterErr = err
					break
				}
			}
		}
		if iterErr == nil {
			iterErr = it.Error()
		}
		if iterErr != nil {
			break
		}
	}

	closeErr := it.Close()
	if iterErr != nil {
		return iterErr
	}
	if closeErr != nil {
		return closeErr
	}
	if b.Empty() {
		return nil
	}
	if err := p.db.Apply(b, pebble.NoSync); err != nil {
		return err
	}
	p.writeSeq++
	return nil
}

// ScrubStep performs one bounded, cursor-resumable scrub step across the item
// ('i') and group ('g') prefixes, deleting aborted-epoch records, dead live
// records (masked by committed delete markers or where isDead returns true),
// and committed delete markers in the same atomic batch as the older versions
// they mask. Runs without holding p.mu across Pebble I/O.
func (p *PebbleColdIndex) ScrubStep(
	ctx context.Context,
	cursor *ColdIndexScrubCursor,
	maxKeys int,
	maxEpoch uint64,
	aborted []EpochRange,
	isDead func(ColdIndexEntry) bool,
) (ColdIndexScrubStats, error) {
	if isDead == nil {
		return p.ScrubStepWithPtrMeta(ctx, cursor, maxKeys, maxEpoch, aborted, nil)
	}
	return p.ScrubStepWithPtrMeta(ctx, cursor, maxKeys, maxEpoch, aborted, func(e ColdIndexEntry, _ ColdIndexScrubPtrInfo) bool {
		return isDead(e)
	})
}

func (p *PebbleColdIndex) ScrubStepWithPtrMeta(
	ctx context.Context,
	cursor *ColdIndexScrubCursor,
	maxKeys int,
	maxEpoch uint64,
	aborted []EpochRange,
	isDead func(ColdIndexEntry, ColdIndexScrubPtrInfo) bool,
) (ColdIndexScrubStats, error) {
	if cursor == nil {
		return ColdIndexScrubStats{}, fmt.Errorf("statestore/queue: nil cold index scrub cursor: %w", ErrColdIndexInvalidArg)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ColdIndexScrubStats{}, err
	}
	if maxKeys <= 0 {
		maxKeys = 4096
	}

	p.mu.Lock()
	if p.closed || p.db == nil {
		p.mu.Unlock()
		return ColdIndexScrubStats{}, ErrColdIndexClosed
	}
	if cursor.Phase >= coldIdxScrubPhaseDone {
		p.mu.Unlock()
		return ColdIndexScrubStats{Done: true}, nil
	}
	if maxEpoch == 0 {
		p.mu.Unlock()
		cursor.Phase = coldIdxScrubPhaseDone
		cursor.NextKey = nil
		return ColdIndexScrubStats{Done: true}, nil
	}
	// Seal epochs <= maxEpoch against any subsequent writes once scrub begins
	// against the caller-supplied durable 0x13 cut, persisting scrubSealedEpoch
	// into 'm' (upgrading to v2) so sealing survives reopen and snapshot install.
	if maxEpoch > p.scrubSealedEpoch {
		newFmtVer := p.formatVersion
		if newFmtVer < coldIdxFormatV2 {
			newFmtVer = coldIdxFormatV2
		}
		var metaBuf [coldIdxMetaValLenV2]byte
		metaVal := encodeColdIdxMeta(&metaBuf, p.maxWrittenEpoch, p.committedEpoch, newFmtVer, maxEpoch)
		p.batch.Reset()
		if err := p.batch.Set(coldIdxMetaKey, metaVal, nil); err != nil {
			p.batch.Reset()
			p.mu.Unlock()
			return ColdIndexScrubStats{}, err
		}
		if err := p.db.Apply(p.batch, pebble.NoSync); err != nil {
			p.batch.Reset()
			p.mu.Unlock()
			return ColdIndexScrubStats{}, err
		}
		p.batch.Reset()
		p.scrubSealedEpoch = maxEpoch
		p.formatVersion = newFmtVer
		p.writeSeq++
	}
	db := p.db
	p.activeIO++
	p.mu.Unlock()

	defer func() {
		p.mu.Lock()
		p.activeIO--
		if p.activeIO == 0 {
			p.ioCond.Broadcast()
		}
		p.mu.Unlock()
	}()

	b := db.NewBatch()
	defer func() { _ = b.Close() }()

	// Pin a single Pebble snapshot for the scrub step so 'h'/'p' resolution for
	// isDead reads a consistent view at (maxEpoch, aborted) without calling any
	// public ColdIndex getter (avoiding ErrColdIndexDraining re-entry).
	var metaSnap *pebble.Snapshot
	var metaIt *pebble.Iterator
	var ptrCache map[coldqueue.PointerHash]ColdIndexScrubPtrInfo
	var metaHashSeek [coldIdxHashKeyLen]byte
	var metaPtrSeek [coldIdxPtrKeyLen]byte
	defer func() {
		if metaIt != nil {
			_ = metaIt.Close()
		}
		if metaSnap != nil {
			_ = metaSnap.Close()
		}
	}()
	resolvePtrInfo := func(ptrHash coldqueue.PointerHash) (ColdIndexScrubPtrInfo, error) {
		if ptrCache != nil {
			if cached, ok := ptrCache[ptrHash]; ok {
				return cached, nil
			}
		} else {
			ptrCache = make(map[coldqueue.PointerHash]ColdIndexScrubPtrInfo)
		}
		if metaSnap == nil {
			metaSnap = db.NewSnapshot()
		}
		if metaIt == nil {
			var itErr error
			metaIt, itErr = metaSnap.NewIter(&coldIdxIterOptions)
			if itErr != nil {
				return ColdIndexScrubPtrInfo{}, itErr
			}
		}
		var info ColdIndexScrubPtrInfo
		ptrKey, hasHash, hErr := resolvePebblePointerKeyWithIter(metaIt, &metaHashSeek, ptrHash, maxEpoch, aborted)
		if hErr != nil {
			return ColdIndexScrubPtrInfo{}, hErr
		}
		if hasHash {
			info.Pointer = ptrKey
			info.HasPointerKey = true
			meta, hasMeta, mErr := resolvePebblePtrMetaWithIter(metaIt, &metaPtrSeek, ptrKey.Scope.L4, ptrHash, maxEpoch, aborted)
			if mErr != nil {
				return ColdIndexScrubPtrInfo{}, mErr
			}
			if hasMeta && meta.ColdCount > 0 {
				info.HasLivePtrMeta = true
			}
		}
		ptrCache[ptrHash] = info
		return info, nil
	}

	var stats ColdIndexScrubStats
	nextPhase := cursor.Phase
	nextKey := bytes.Clone(cursor.NextKey)
	deletedInBatch := 0

	scrubPhase := func(phase uint8) (bool, error) {
		if phase == coldIdxScrubPhaseCutBinding {
			it, err := db.NewIter(&pebble.IterOptions{
				LowerBound: []byte{coldIdxPrefixCutBinding},
				UpperBound: []byte{coldIdxPrefixCutBinding + 1},
			})
			if err != nil {
				return false, err
			}
			iterClosed := false
			defer func() {
				if !iterClosed {
					_ = it.Close()
				}
			}()

			var ok bool
			if len(nextKey) > 0 {
				ok = it.SeekGE(nextKey)
			} else {
				ok = it.First()
			}

			for ok {
				if err := ctx.Err(); err != nil {
					return false, err
				}
				pk := it.Key()
				if len(pk) != coldIdxCutBindingKeyLen || pk[0] != coldIdxPrefixCutBinding {
					return false, fmt.Errorf("%w: unexpected cut binding key length %d", ErrColdIndexCorrupt, len(pk))
				}
				stats.Scanned++
				ep := ^binary.BigEndian.Uint64(pk[1:9])
				if ep < maxEpoch {
					if err := b.Delete(pk, nil); err != nil {
						return false, err
					}
					deletedInBatch++
				}
				ok = it.Next()
				if stats.Scanned >= maxKeys && ok {
					nextKey = bytes.Clone(it.Key())
					if err := it.Error(); err != nil {
						return false, err
					}
					iterClosed = true
					if err := it.Close(); err != nil {
						return false, err
					}
					return true, nil
				}
			}
			if err := it.Error(); err != nil {
				return false, err
			}
			iterClosed = true
			if err := it.Close(); err != nil {
				return false, err
			}
			return false, nil
		}

		var (
			prefixByte  byte
			keyLen      int
			groupPreLen int
		)
		switch phase {
		case coldIdxScrubPhaseItem:
			prefixByte = coldIdxPrefixItem
			keyLen = coldIdxItemKeyLen
			groupPreLen = 1 + 16
		case coldIdxScrubPhaseGroup:
			prefixByte = coldIdxPrefixGroup
			keyLen = coldIdxGroupKeyLen
			groupPreLen = 1 + 16 + 16
		case coldIdxScrubPhaseHash:
			prefixByte = coldIdxPrefixHash
			keyLen = coldIdxHashKeyLen
			groupPreLen = 1 + 16
		case coldIdxScrubPhasePtr:
			prefixByte = coldIdxPrefixPtr
			keyLen = coldIdxPtrKeyLen
			groupPreLen = 1 + 16 + 16
		case coldIdxScrubPhaseQueue:
			prefixByte = coldIdxPrefixQueue
			keyLen = coldIdxQueueKeyLen
			groupPreLen = 1 + 16 + 1 + 8 + 16
		case coldIdxScrubPhaseReadyPtr:
			prefixByte = coldIdxPrefixReadyPtr
			keyLen = coldIdxReadyPtrKeyLen
			groupPreLen = 1 + 16 + 8 + 16
		case coldIdxScrubPhaseReadyScope:
			prefixByte = coldIdxPrefixReadyScope
			keyLen = coldIdxReadyScopeKeyLen
			groupPreLen = 1 + 8 + 16
		default:
			return false, nil
		}

		it, err := db.NewIter(&pebble.IterOptions{
			LowerBound: []byte{prefixByte},
			UpperBound: []byte{prefixByte + 1},
		})
		if err != nil {
			return false, err
		}
		iterClosed := false
		defer func() {
			if !iterClosed {
				_ = it.Close()
			}
		}()

		var ok bool
		if len(nextKey) > 0 {
			ok = it.SeekGE(nextKey)
		} else {
			ok = it.First()
		}

		var curGroupPrefix [42]byte
		hasCurGroup := false
		var deleteAll bool
		var maxDeletedMut uint64
		var sawValidInRange bool
		var maxSeenLiveMut uint64
		var groupDeletes [][]byte

		flushGroup := func() error {
			for _, dk := range groupDeletes {
				if err := b.Delete(dk, nil); err != nil {
					return err
				}
				deletedInBatch++
			}
			groupDeletes = groupDeletes[:0]
			hasCurGroup = false
			deleteAll = false
			maxDeletedMut = 0
			sawValidInRange = false
			maxSeenLiveMut = 0
			return nil
		}

		for ok {
			pk := it.Key()
			if len(pk) != keyLen || pk[0] != prefixByte {
				return false, fmt.Errorf("%w: unexpected scrub key length %d for prefix %q", ErrColdIndexCorrupt, len(pk), prefixByte)
			}

			if !hasCurGroup || !bytes.Equal(pk[:groupPreLen], curGroupPrefix[:groupPreLen]) {
				if hasCurGroup {
					if err := flushGroup(); err != nil {
						return false, err
					}
					if stats.Scanned >= maxKeys {
						nextKey = bytes.Clone(pk[:groupPreLen])
						if err := it.Error(); err != nil {
							return false, err
						}
						iterClosed = true
						if err := it.Close(); err != nil {
							return false, err
						}
						return true, nil
					}
				}
				if err := ctx.Err(); err != nil {
					return false, err
				}
				copy(curGroupPrefix[:groupPreLen], pk[:groupPreLen])
				hasCurGroup = true
				deleteAll = false
				maxDeletedMut = 0
				sawValidInRange = false
				maxSeenLiveMut = 0
				groupDeletes = groupDeletes[:0]
			}

			stats.Scanned++
			ep := ^binary.BigEndian.Uint64(pk[groupPreLen:keyLen])

			if ep <= maxEpoch {
				if IsEpochAborted(ep, aborted) {
					groupDeletes = append(groupDeletes, bytes.Clone(pk))
				} else {
					val, valErr := it.ValueAndErr()
					if valErr != nil {
						return false, valErr
					}
					switch phase {
					case coldIdxScrubPhaseItem, coldIdxScrubPhaseGroup:
						var entry ColdIndexEntry
						var decErr error
						if phase == coldIdxScrubPhaseItem {
							var itemKey queue.ItemKey
							copy(itemKey[:], pk[1:17])
							entry, decErr = decodeColdIdxItemVal(itemKey, ep, val)
						} else {
							var groupID [16]byte
							var itemKey queue.ItemKey
							copy(groupID[:], pk[1:17])
							copy(itemKey[:], pk[17:33])
							entry, decErr = decodeColdIdxGroupVal(groupID, itemKey, ep, val)
						}
						if decErr != nil {
							return false, decErr
						}
						if entry.deleted {
							if entry.MutLSN == 0 {
								deleteAll = true
							} else if entry.MutLSN > maxDeletedMut {
								maxDeletedMut = entry.MutLSN
							}
							groupDeletes = append(groupDeletes, bytes.Clone(pk))
						} else {
							masked := deleteAll || (maxDeletedMut > 0 && entry.MutLSN <= maxDeletedMut)
							if masked {
								groupDeletes = append(groupDeletes, bytes.Clone(pk))
							} else if isDead != nil {
								ptrInfo, pErr := resolvePtrInfo(entry.PointerHash)
								if pErr != nil {
									return false, pErr
								}
								if isDead(entry, ptrInfo) {
									groupDeletes = append(groupDeletes, bytes.Clone(pk))
								}
							}
						}

					case coldIdxScrubPhaseHash:
						_, isDel, decErr := decodeColdIdxHashVal(val)
						if decErr != nil {
							return false, decErr
						}
						if sawValidInRange {
							// Older version superseded by a newer committed live record
							// or masked by a newer committed delete marker.
							groupDeletes = append(groupDeletes, bytes.Clone(pk))
						} else {
							sawValidInRange = true
							if isDel {
								groupDeletes = append(groupDeletes, bytes.Clone(pk))
							}
						}

					case coldIdxScrubPhasePtr:
						var ptrHash coldqueue.PointerHash
						copy(ptrHash[:], pk[17:33])
						meta, decErr := decodeColdIdxPtrVal(ptrHash, ep, val)
						if decErr != nil {
							return false, decErr
						}
						if sawValidInRange {
							groupDeletes = append(groupDeletes, bytes.Clone(pk))
						} else {
							sawValidInRange = true
							if meta.deleted {
								groupDeletes = append(groupDeletes, bytes.Clone(pk))
							}
						}

					case coldIdxScrubPhaseQueue:
						var ptrHash coldqueue.PointerHash
						copy(ptrHash[:], pk[1:17])
						lane := coldqueue.LaneID(pk[17])
						atMS := decodeOrderInt64(pk[18:26])
						var itemKey queue.ItemKey
						copy(itemKey[:], pk[26:42])
						qItem, delMaxMut, isDel, decErr := decodeColdIdxQueueVal(ptrHash, lane, atMS, itemKey, ep, val)
						if decErr != nil {
							return false, decErr
						}
						if isDel {
							if delMaxMut == 0 {
								deleteAll = true
							} else if delMaxMut > maxDeletedMut {
								maxDeletedMut = delMaxMut
							}
							groupDeletes = append(groupDeletes, bytes.Clone(pk))
						} else {
							effMut := effectiveColdItemMutLSN(qItem.Item.EnqueueLSN, qItem.Item.LastMutLSN)
							masked := deleteAll || (maxDeletedMut > 0 && effMut <= maxDeletedMut)
							// An older live copy is safely shadowed iff a newer non-aborted,
							// unmasked live version had effMut >= this copy's effMut.
							// If an older copy has strictly higher effMut than every newer
							// version seen so far, a later finite retirement marker could
							// expose it, so we must preserve it unless isDead kills it.
							shadowed := sawValidInRange && effMut <= maxSeenLiveMut
							if masked || shadowed {
								groupDeletes = append(groupDeletes, bytes.Clone(pk))
							} else {
								if !sawValidInRange || effMut > maxSeenLiveMut {
									maxSeenLiveMut = effMut
								}
								sawValidInRange = true
								if isDead != nil {
									ptrInfo, pErr := resolvePtrInfo(qItem.Item.PointerHash)
									if pErr != nil {
										return false, pErr
									}
									ptrInfo.IsShallowQueue = true
									if isDead(ColdIndexEntry{
										ItemIDHash:  qItem.Item.ItemIDHash,
										GroupID:     qItem.Item.GroupID,
										PointerHash: qItem.Item.PointerHash,
										AtMS:        qItem.Item.AtMS,
										EnqueueLSN:  qItem.Item.EnqueueLSN,
										MutLSN:      effMut,
										SpillEpoch:  ep,
										ItemID:      qItem.Item.ItemID,
									}, ptrInfo) {
										groupDeletes = append(groupDeletes, bytes.Clone(pk))
									}
								}
							}
						}

					case coldIdxScrubPhaseReadyPtr:
						_, isDel, decErr := decodeColdIdxReadyPtrVal(val)
						if decErr != nil {
							return false, decErr
						}
						if sawValidInRange {
							groupDeletes = append(groupDeletes, bytes.Clone(pk))
						} else {
							sawValidInRange = true
							if isDel {
								groupDeletes = append(groupDeletes, bytes.Clone(pk))
							}
						}

					case coldIdxScrubPhaseReadyScope:
						var scopeL4 [16]byte
						copy(scopeL4[:], pk[9:25])
						_, isDel, decErr := decodeColdIdxReadyScopeVal(scopeL4, val)
						if decErr != nil {
							return false, decErr
						}
						if sawValidInRange {
							groupDeletes = append(groupDeletes, bytes.Clone(pk))
						} else {
							sawValidInRange = true
							if isDel {
								groupDeletes = append(groupDeletes, bytes.Clone(pk))
							}
						}
					}
				}
			}

			ok = it.Next()
		}

		if err := it.Error(); err != nil {
			return false, err
		}
		if hasCurGroup {
			if err := flushGroup(); err != nil {
				return false, err
			}
		}
		iterClosed = true
		if err := it.Close(); err != nil {
			return false, err
		}
		return false, nil
	}

	for nextPhase < coldIdxScrubPhaseDone && (stats.Scanned < maxKeys || stats.Scanned == 0) {
		hitBudget, err := scrubPhase(nextPhase)
		if err != nil {
			return ColdIndexScrubStats{}, err
		}
		if hitBudget {
			break
		}
		nextPhase++
		nextKey = nil
		if nextPhase >= coldIdxScrubPhaseDone {
			stats.Done = true
			break
		}
		if stats.Scanned >= maxKeys {
			break
		}
	}

	if deletedInBatch > 0 {
		// Apply scrub tombstones and advance writeSeq atomically under p.mu so
		// concurrent Flush / PinSnapshotWithHandle can never observe stale writeSeq.
		p.mu.Lock()
		if p.closed || p.db != db {
			p.mu.Unlock()
			return ColdIndexScrubStats{}, ErrColdIndexClosed
		}
		if err := db.Apply(b, pebble.NoSync); err != nil {
			p.mu.Unlock()
			return ColdIndexScrubStats{}, err
		}
		p.writeSeq++
		p.mu.Unlock()
		stats.Deleted = deletedInBatch
	}
	cursor.Phase = nextPhase
	cursor.NextKey = nextKey
	return stats, nil
}

// beginReadDrainLocked / endReadDrainLocked coordinate lifecycle drainers
// (Quarantine, WipeForInstall, CommitSnapshotInstall, Close) with lock-free
// concurrent readers tracked by activeReadIO. Caller must hold p.mu.Lock().
func (p *PebbleColdIndex) beginReadDrainLocked() {
	p.readDrainers++
	p.drainingReadIO.Store(true)
}

func (p *PebbleColdIndex) endReadDrainLocked() {
	p.readDrainers--
	if p.readDrainers == 0 {
		p.drainingReadIO.Store(false)
		p.ioCond.Broadcast()
	}
}

// enterReadIO pins an activeReadIO lease and returns the current *pebble.DB
// without holding p.mu across Pebble I/O so slow disk reads or scans never
// block writers (p.mu.Lock) or trigger Go sync.RWMutex reader convoys.
//
// While a lifecycle drain (WipeForInstall, Quarantine, CommitSnapshotInstall)
// is active, new reads fail fast with retryable ErrColdIndexDraining instead of
// blocking on ioCond.Wait(). Blocking here would deadlock if an activeIO holder
// such as ScrubStep invokes a callback that reads the index while a drainer is
// waiting for activeIO to reach zero.
func (p *PebbleColdIndex) enterReadIO() (*pebble.DB, error) {
	p.mu.RLock()
	if p.closed || p.db == nil {
		p.mu.RUnlock()
		return nil, ErrColdIndexClosed
	}
	if p.drainingReadIO.Load() {
		p.mu.RUnlock()
		return nil, ErrColdIndexDraining
	}
	db := p.db
	p.activeReadIO.Add(1)
	p.mu.RUnlock()
	return db, nil
}

func (p *PebbleColdIndex) leaveReadIO() {
	if p.activeReadIO.Add(-1) == 0 && p.drainingReadIO.Load() {
		p.mu.Lock()
		p.ioCond.Broadcast()
		p.mu.Unlock()
	}
}

// GetItem looks up the newest valid entry for itemKey under (maxValidEpoch, aborted).
func (p *PebbleColdIndex) GetItem(itemKey queue.ItemKey, maxValidEpoch uint64, aborted []EpochRange) (ColdIndexEntry, bool, error) {
	db, err := p.enterReadIO()
	if err != nil {
		return ColdIndexEntry{}, false, err
	}
	defer p.leaveReadIO()
	if maxValidEpoch == 0 {
		return ColdIndexEntry{}, false, nil
	}

	it, err := db.NewIter(&coldIdxIterOptions)
	if err != nil {
		return ColdIndexEntry{}, false, err
	}
	defer func() { _ = it.Close() }()

	var seekKey [coldIdxItemKeyLen]byte
	encodeColdIdxItemKey(&seekKey, itemKey, maxValidEpoch)
	var maxDeletedMut uint64
	var deletedAll bool
	for ok := it.SeekPrefixGE(seekKey[:]); ok; ok = it.Next() {
		pk := it.Key()
		if len(pk) != coldIdxItemKeyLen || pk[0] != coldIdxPrefixItem || !bytes.Equal(pk[1:17], itemKey[:]) {
			return ColdIndexEntry{}, false, fmt.Errorf("%w: unexpected item key length %d", ErrColdIndexCorrupt, len(pk))
		}
		ep := ^binary.BigEndian.Uint64(pk[17:25])
		if !IsValidColdIdxEpoch(ep, maxValidEpoch, aborted) {
			continue
		}
		val, err := it.ValueAndErr()
		if err != nil {
			return ColdIndexEntry{}, false, err
		}
		entry, err := decodeColdIdxItemVal(itemKey, ep, val)
		if err != nil {
			return ColdIndexEntry{}, false, err
		}
		if entry.deleted {
			if entry.MutLSN == 0 {
				deletedAll = true
				break
			}
			if entry.MutLSN > maxDeletedMut {
				maxDeletedMut = entry.MutLSN
			}
			continue
		}
		if deletedAll || (maxDeletedMut > 0 && entry.MutLSN <= maxDeletedMut) {
			continue
		}
		if err := it.Error(); err != nil {
			return ColdIndexEntry{}, false, err
		}
		return entry, true, nil
	}
	if err := it.Error(); err != nil {
		return ColdIndexEntry{}, false, err
	}
	return ColdIndexEntry{}, false, nil
}

// ItemsByGroup scans the 'g' prefix for groupID and returns the newest valid
// entry for each distinct ItemIDHash.
func (p *PebbleColdIndex) ItemsByGroup(groupID [16]byte, maxValidEpoch uint64, aborted []EpochRange) ([]ColdIndexEntry, error) {
	db, err := p.enterReadIO()
	if err != nil {
		return nil, err
	}
	defer p.leaveReadIO()
	if maxValidEpoch == 0 {
		return nil, nil
	}

	it, err := db.NewIter(&coldIdxIterOptions)
	if err != nil {
		return nil, err
	}
	defer func() { _ = it.Close() }()

	var seekKey [coldIdxPrefixLen]byte
	seekKey[0] = coldIdxPrefixGroup
	copy(seekKey[1:17], groupID[:])

	var out []ColdIndexEntry
	var curItem queue.ItemKey
	hasCur := false
	acceptedCur := false
	deletedAllCur := false
	var maxDeletedMutCur uint64

	for ok := it.SeekPrefixGE(seekKey[:]); ok; ok = it.Next() {
		pk := it.Key()
		if len(pk) != coldIdxGroupKeyLen || pk[0] != coldIdxPrefixGroup || !bytes.Equal(pk[1:17], groupID[:]) {
			return nil, fmt.Errorf("%w: unexpected group key length %d", ErrColdIndexCorrupt, len(pk))
		}
		var itemKey queue.ItemKey
		copy(itemKey[:], pk[17:33])
		if !hasCur || itemKey != curItem {
			curItem = itemKey
			hasCur = true
			acceptedCur = false
			deletedAllCur = false
			maxDeletedMutCur = 0
		}
		if acceptedCur || deletedAllCur {
			continue
		}
		ep := ^binary.BigEndian.Uint64(pk[33:41])
		if !IsValidColdIdxEpoch(ep, maxValidEpoch, aborted) {
			continue
		}
		val, err := it.ValueAndErr()
		if err != nil {
			return nil, err
		}
		entry, err := decodeColdIdxGroupVal(groupID, itemKey, ep, val)
		if err != nil {
			return nil, err
		}
		if entry.deleted {
			if entry.MutLSN == 0 {
				deletedAllCur = true
			} else if entry.MutLSN > maxDeletedMutCur {
				maxDeletedMutCur = entry.MutLSN
			}
			continue
		}
		if maxDeletedMutCur > 0 && entry.MutLSN <= maxDeletedMutCur {
			continue
		}
		out = append(out, entry)
		acceptedCur = true
	}
	if err := it.Error(); err != nil {
		return nil, err
	}
	return out, nil
}

// MaxWrittenEpoch returns the highest spill epoch written to this index.
func (p *PebbleColdIndex) MaxWrittenEpoch() uint64 {
	return p.maxWrittenEpochAtomic.Load()
}

func (p *PebbleColdIndex) CommittedEpoch() uint64 {
	p.mu.RLock()
	ep := p.committedEpoch
	p.mu.RUnlock()
	return ep
}

// RecordCommittedEpoch updates the persisted committedEpoch field in meta key 'm'.
func (p *PebbleColdIndex) RecordCommittedEpoch(committedEpoch uint64) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.db == nil {
		return ErrColdIndexClosed
	}
	if p.committedEpoch == committedEpoch {
		return nil
	}

	b := p.batch
	b.Reset()
	defer b.Reset()
	var metaBuf [coldIdxMetaValLenV2]byte
	metaVal := encodeColdIdxMeta(&metaBuf, p.maxWrittenEpoch, committedEpoch, p.formatVersion, p.scrubSealedEpoch)
	if err := b.Set(coldIdxMetaKey, metaVal, nil); err != nil {
		return err
	}
	if err := p.db.Apply(b, pebble.NoSync); err != nil {
		return err
	}
	p.committedEpoch = committedEpoch
	p.writeSeq++
	return nil
}

// BackgroundError returns the most recent Pebble background error (compaction,
// flush, or general background error), or nil.
func (p *PebbleColdIndex) BackgroundError() error {
	if ep := p.lastCompactionErr.Load(); ep != nil {
		return *ep
	}
	if ep := p.lastFlushErr.Load(); ep != nil {
		return *ep
	}
	if ep := p.lastBgErr.Load(); ep != nil {
		return *ep
	}
	return nil
}

// Flush flushes the Pebble memtable to sstables while respecting ctx
// cancellation and surfacing background flush/compaction errors.
func (p *PebbleColdIndex) Flush(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case p.flushSem <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-p.flushSem }()

	p.mu.Lock()
	if p.closed || p.db == nil {
		p.mu.Unlock()
		return ErrColdIndexClosed
	}
	seq := p.writeSeq
	if seq == p.flushedSeq {
		p.mu.Unlock()
		if err := p.BackgroundError(); err != nil {
			return err
		}
		return nil
	}
	db := p.db
	prevBgErr := p.lastBgErr.Load()
	// Drop any stale background error queued prior to this flush.
	select {
	case <-p.bgErr:
	default:
	}
	done, err := db.AsyncFlush()
	if err != nil {
		p.mu.Unlock()
		return err
	}
	p.activeIO++
	p.mu.Unlock()

	waitErr := p.waitFlush(ctx, done, prevBgErr)

	p.mu.Lock()
	p.activeIO--
	if p.activeIO == 0 {
		p.ioCond.Broadcast()
	}
	if waitErr == nil && p.db == db && seq > p.flushedSeq {
		p.flushedSeq = seq
	}
	p.mu.Unlock()

	if waitErr != nil {
		return waitErr
	}
	if err := p.BackgroundError(); err != nil {
		return err
	}
	return nil
}

func (p *PebbleColdIndex) waitFlush(ctx context.Context, done <-chan struct{}, prevBgErr *error) error {
	select {
	case <-done:
	case err := <-p.bgErr:
		select {
		case <-done:
			// Flush completed and the error came from a compaction or other bg op.
		default:
			return fmt.Errorf("statestore/queue: cold index flush: %w", err)
		}
	case <-ctx.Done():
		select {
		case <-done:
			// Flush completed right as ctx expired.
		default:
			return ctx.Err()
		}
	}
	// Only clear lastBgErr when it matches the pre-flush value; unresolved
	// compaction errors remain tracked separately in lastCompactionErr.
	if prevBgErr != nil {
		p.lastBgErr.CompareAndSwap(prevBgErr, nil)
	}
	return nil
}

// PinSnapshotWithHandle flushes and hardlink-checkpoints the Pebble database
// into a dedicated pin directory so overlapping catchup sessions read their own
// immutable file set. Never holds p.mu across blocking flush or checkpoint I/O.
func (p *PebbleColdIndex) PinSnapshotWithHandle() (uint64, []ColdIndexSnapshotFile, func(), error) {
	// Bulk flush before taking the pin path so writers aren't stalled.
	if err := p.Flush(context.Background()); err != nil {
		return 0, nil, nil, err
	}

	p.flushSem <- struct{}{}
	defer func() { <-p.flushSem }()

	p.mu.Lock()
	if p.closed || p.db == nil {
		p.mu.Unlock()
		return 0, nil, nil, ErrColdIndexClosed
	}
	if err := p.BackgroundError(); err != nil {
		p.mu.Unlock()
		return 0, nil, nil, err
	}
	db := p.db
	p.activeIO++
	needFlush := p.writeSeq != p.flushedSeq
	seq := p.writeSeq
	var (
		done      <-chan struct{}
		prevBgErr *error
		flushErr  error
	)
	if needFlush {
		prevBgErr = p.lastBgErr.Load()
		select {
		case <-p.bgErr:
		default:
		}
		done, flushErr = db.AsyncFlush()
	}
	p.mu.Unlock()

	releaseActiveIO := func() {
		p.mu.Lock()
		p.activeIO--
		if p.activeIO == 0 {
			p.ioCond.Broadcast()
		}
		p.mu.Unlock()
	}

	if flushErr != nil {
		releaseActiveIO()
		return 0, nil, nil, flushErr
	}
	if needFlush {
		if err := p.waitFlush(context.Background(), done, prevBgErr); err != nil {
			releaseActiveIO()
			return 0, nil, nil, err
		}
		p.mu.Lock()
		if p.db == db && seq > p.flushedSeq {
			p.flushedSeq = seq
		}
		closed := p.closed || p.db != db
		p.mu.Unlock()
		if closed {
			releaseActiveIO()
			return 0, nil, nil, ErrColdIndexClosed
		}
		if err := p.BackgroundError(); err != nil {
			releaseActiveIO()
			return 0, nil, nil, err
		}
	}

	p.mu.Lock()
	if p.closed || p.db != db {
		p.activeIO--
		if p.activeIO == 0 {
			p.ioCond.Broadcast()
		}
		p.mu.Unlock()
		return 0, nil, nil, ErrColdIndexClosed
	}
	p.nextPinID++
	pinID := p.nextPinID
	p.mu.Unlock()

	ckptDir := fmt.Sprintf("%s.ckpt-%d", p.opts.Dir, pinID)
	if err := db.Checkpoint(ckptDir); err != nil {
		_ = p.fs.RemoveAll(ckptDir)
		releaseActiveIO()
		return 0, nil, nil, fmt.Errorf("statestore/queue: checkpoint cold index to %s: %w", ckptDir, err)
	}

	names, err := p.fs.List(ckptDir)
	if err != nil {
		_ = p.fs.RemoveAll(ckptDir)
		releaseActiveIO()
		return 0, nil, nil, fmt.Errorf("statestore/queue: list cold index checkpoint %s: %w", ckptDir, err)
	}
	sort.Strings(names)

	files := make([]ColdIndexSnapshotFile, 0, len(names))
	fileSet := make(map[string]struct{}, len(names))
	for _, name := range names {
		if name == "LOCK" {
			continue
		}
		info, err := p.fs.Stat(p.fs.PathJoin(ckptDir, name))
		if err != nil {
			_ = p.fs.RemoveAll(ckptDir)
			releaseActiveIO()
			return 0, nil, nil, fmt.Errorf("statestore/queue: stat cold index checkpoint file %s: %w", name, err)
		}
		if info.IsDir() {
			continue
		}
		files = append(files, ColdIndexSnapshotFile{
			Name: name,
			Size: info.Size(),
		})
		fileSet[name] = struct{}{}
	}

	pin := &pebbleColdIdxPin{
		id:    pinID,
		dir:   ckptDir,
		files: fileSet,
	}

	p.mu.Lock()
	p.activeIO--
	if p.activeIO == 0 {
		p.ioCond.Broadcast()
	}
	if p.closed || p.db != db {
		p.mu.Unlock()
		_ = p.fs.RemoveAll(ckptDir)
		return 0, nil, nil, ErrColdIndexClosed
	}
	if p.pinsByID == nil {
		p.pinsByID = make(map[uint64]*pebbleColdIdxPin)
	}
	p.pins = append(p.pins, pin)
	p.pinsByID[pinID] = pin
	p.mu.Unlock()

	var once sync.Once
	unpin := func() {
		once.Do(func() {
			p.releasePin(pin)
		})
	}
	return pinID, files, unpin, nil
}

func (p *PebbleColdIndex) releasePin(pin *pebbleColdIdxPin) {
	var removeDir string
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	pin.unpinned = true
	if pin.refs == 0 {
		removeDir = pin.dir
		p.removePinLocked(pin)
	}
	p.mu.Unlock()
	if removeDir != "" {
		_ = p.fs.RemoveAll(removeDir)
	}
}

func (p *PebbleColdIndex) removePinLocked(target *pebbleColdIdxPin) {
	delete(p.pinsByID, target.id)
	for i, pin := range p.pins {
		if pin == target {
			p.pins = append(p.pins[:i], p.pins[i+1:]...)
			return
		}
	}
}

// ReadSnapshotChunkForPin reads bytes at offset off of file name from active
// snapshot pinID.
func (p *PebbleColdIndex) ReadSnapshotChunkForPin(pinID uint64, name string, off int64, buf []byte) (int, error) {
	if !validColdIndexSnapshotFilename(name) {
		return 0, fmt.Errorf("statestore/queue: invalid cold index snapshot filename %q: %w", name, ErrColdIndexInvalidArg)
	}
	if off < 0 {
		return 0, fmt.Errorf("statestore/queue: negative snapshot read offset %d: %w", off, ErrColdIndexInvalidArg)
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return 0, ErrColdIndexClosed
	}
	cand := p.pinsByID[pinID]
	if cand == nil || cand.unpinned {
		p.mu.Unlock()
		return 0, fmt.Errorf("statestore/queue: cold index snapshot pin %d is not active", pinID)
	}
	if _, ok := cand.files[name]; !ok {
		p.mu.Unlock()
		return 0, fmt.Errorf("statestore/queue: cold index snapshot file %q is not in pin %d", name, pinID)
	}
	cand.refs++
	p.activePinReads++
	dir := cand.dir
	p.mu.Unlock()

	defer func() {
		var removeDir string
		p.mu.Lock()
		cand.refs--
		p.activePinReads--
		if p.activePinReads == 0 {
			p.ioCond.Broadcast()
		}
		if cand.unpinned && cand.refs == 0 && !p.closed {
			removeDir = cand.dir
			p.removePinLocked(cand)
		}
		p.mu.Unlock()
		if removeDir != "" {
			_ = p.fs.RemoveAll(removeDir)
		}
	}()

	f, err := p.fs.Open(p.fs.PathJoin(dir, name))
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	return f.ReadAt(buf, off)
}

// WipeForInstall closes the current Pebble DB, removes local data and any prior
// staging directory, and prepares opts.Dir+".install" to receive snapshot files.
func (p *PebbleColdIndex) WipeForInstall() error {
	p.flushSem <- struct{}{}
	defer func() { <-p.flushSem }()

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return ErrColdIndexClosed
	}
	p.installing = false
	p.installDir = ""
	p.beginReadDrainLocked()
	defer p.endReadDrainLocked()
	for p.activeIO > 0 || p.activeInstallIO > 0 || p.activeReadIO.Load() > 0 {
		p.ioCond.Wait()
	}
	if p.closed {
		return ErrColdIndexClosed
	}

	if err := p.closeDBLocked(); err != nil {
		return err
	}

	installDir := p.installDirPath()
	if err := p.fs.RemoveAll(installDir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := p.fs.RemoveAll(p.opts.Dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := p.fs.MkdirAll(installDir, 0o755); err != nil {
		return err
	}
	if err := syncColdIdxVFSDir(p.fs, p.parentDir()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	p.installing = true
	p.installDir = installDir
	p.maxWrittenEpoch = 0
	p.committedEpoch = 0
	p.formatVersion = coldIdxFormatV1
	p.scrubSealedEpoch = 0
	p.maxWrittenEpochAtomic.Store(0)
	p.writeSeq = 0
	p.flushedSeq = 0
	return nil
}

// WriteSnapshotChunk writes data at offset off of file name in the active
// install staging directory. Safe for concurrent calls across distinct files.
func (p *PebbleColdIndex) WriteSnapshotChunk(name string, off int64, data []byte) error {
	if !validColdIndexSnapshotFilename(name) {
		return fmt.Errorf("statestore/queue: invalid cold index snapshot filename %q: %w", name, ErrColdIndexInvalidArg)
	}
	if off < 0 {
		return fmt.Errorf("statestore/queue: negative snapshot write offset %d: %w", off, ErrColdIndexInvalidArg)
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return ErrColdIndexClosed
	}
	if !p.installing || p.installDraining || p.installDir == "" {
		p.mu.Unlock()
		return ErrColdIndexInstallNotActive
	}
	dir := p.installDir
	p.activeInstallIO++
	p.mu.Unlock()

	defer func() {
		p.mu.Lock()
		p.activeInstallIO--
		if p.activeInstallIO == 0 {
			p.ioCond.Broadcast()
		}
		p.mu.Unlock()
	}()

	f, err := p.fs.OpenReadWrite(p.fs.PathJoin(dir, name), vfs.WriteCategoryUnspecified)
	if err != nil {
		return err
	}
	for written := 0; written < len(data); {
		n, wErr := f.WriteAt(data[written:], off+int64(written))
		if wErr != nil {
			_ = f.Close()
			return wErr
		}
		written += n
	}
	return f.Close()
}

// FinalizeSnapshotFile fsyncs file name in the staging directory, creating a
// zero-byte file when name received no WriteSnapshotChunk calls.
func (p *PebbleColdIndex) FinalizeSnapshotFile(name string) error {
	if !validColdIndexSnapshotFilename(name) {
		return fmt.Errorf("statestore/queue: invalid cold index snapshot filename %q: %w", name, ErrColdIndexInvalidArg)
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return ErrColdIndexClosed
	}
	if !p.installing || p.installDraining || p.installDir == "" {
		p.mu.Unlock()
		return ErrColdIndexInstallNotActive
	}
	dir := p.installDir
	p.activeInstallIO++
	p.mu.Unlock()

	defer func() {
		p.mu.Lock()
		p.activeInstallIO--
		if p.activeInstallIO == 0 {
			p.ioCond.Broadcast()
		}
		p.mu.Unlock()
	}()

	f, err := p.fs.OpenReadWrite(p.fs.PathJoin(dir, name), vfs.WriteCategoryUnspecified)
	if err != nil {
		return err
	}
	syncErr := f.Sync()
	closeErr := f.Close()
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}

// CommitSnapshotInstall atomically swaps the staged install directory into
// opts.Dir and reopens Pebble from the installed checkpoint.
func (p *PebbleColdIndex) CommitSnapshotInstall() error {
	p.flushSem <- struct{}{}
	defer func() { <-p.flushSem }()

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return ErrColdIndexClosed
	}
	if !p.installing || p.installDir == "" {
		return ErrColdIndexInstallNotActive
	}
	dir := p.installDir
	p.installDraining = true
	p.beginReadDrainLocked()
	defer func() {
		p.installDraining = false
		p.endReadDrainLocked()
	}()
	for p.activeIO > 0 || p.activeInstallIO > 0 || p.activeReadIO.Load() > 0 {
		p.ioCond.Wait()
	}
	if p.closed {
		return ErrColdIndexClosed
	}
	if !p.installing || p.installDir != dir {
		return ErrColdIndexInstallNotActive
	}

	if err := syncColdIdxVFSDir(p.fs, dir); err != nil {
		return err
	}
	if err := p.closeDBLocked(); err != nil {
		return err
	}
	if err := p.fs.RemoveAll(p.opts.Dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := p.fs.Rename(dir, p.opts.Dir); err != nil {
		return err
	}
	// Once installDir has been renamed into opts.Dir, clear installDir
	// immediately so any subsequent AbortSnapshotInstall after a later error
	// does not attempt to delete the moved directory path.
	p.installDir = ""
	if err := syncColdIdxVFSDir(p.fs, p.parentDir()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	newDB, maxEp, commEp, fmtVer, sealedEp, err := p.openDB(true)
	if err != nil {
		return err
	}
	p.cleanupMigrationBackups()

	p.db = newDB
	p.batch = newDB.NewBatch()
	p.maxWrittenEpoch = maxEp
	p.committedEpoch = commEp
	p.formatVersion = fmtVer
	p.scrubSealedEpoch = sealedEp
	p.maxWrittenEpochAtomic.Store(maxEp)
	p.writeSeq = 0
	p.flushedSeq = 0
	p.installing = false
	p.installDir = ""
	p.lastCompactionErr.Store(nil)
	p.lastFlushErr.Store(nil)
	p.lastBgErr.Store(nil)
	return nil
}

// AbortSnapshotInstall removes the staged install directory and exits install mode.
func (p *PebbleColdIndex) AbortSnapshotInstall() error {
	p.flushSem <- struct{}{}
	defer func() { <-p.flushSem }()

	p.mu.Lock()
	dir := p.installDir
	p.installing = false
	p.installDir = ""
	for p.activeInstallIO > 0 {
		p.ioCond.Wait()
	}
	p.mu.Unlock()

	if dir != "" {
		if _, statErr := p.fs.Stat(dir); statErr == nil {
			if err := p.fs.RemoveAll(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			if err := syncColdIdxVFSDir(p.fs, p.parentDir()); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return statErr
		}
	}
	return nil
}

func (p *PebbleColdIndex) closeDBLocked() error {
	var firstErr error
	if p.batch != nil {
		if err := p.batch.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		p.batch = nil
	}
	if p.db != nil {
		if err := p.db.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		p.db = nil
	}
	return firstErr
}

// Close closes the Pebble database and cleans up any active checkpoint pins or
// staging directories after draining in-flight DB, install, and pin-read I/O.
// Safe to call multiple times.
func (p *PebbleColdIndex) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	for _, pin := range p.pins {
		pin.unpinned = true
	}
	pins := p.pins
	p.pins = nil
	p.pinsByID = nil
	dir := p.installDir
	p.installing = false
	p.installDir = ""
	p.beginReadDrainLocked()
	p.ioCond.Broadcast()

	for p.activeIO > 0 || p.activeInstallIO > 0 || p.activePinReads > 0 || p.activeReadIO.Load() > 0 {
		p.ioCond.Wait()
	}

	batch := p.batch
	p.batch = nil
	db := p.db
	p.db = nil
	p.endReadDrainLocked()
	p.mu.Unlock()

	var firstErr error
	if batch != nil {
		if err := batch.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if db != nil {
		if err := db.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	for _, pin := range pins {
		_ = p.fs.RemoveAll(pin.dir)
	}
	if dir != "" {
		_ = p.fs.RemoveAll(dir)
	}
	return firstErr
}
