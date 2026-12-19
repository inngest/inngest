package engine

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
	"sync"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/bloom"
	"github.com/cockroachdb/pebble/v2/sstable"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/pebblecompaction"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/pebblesnap"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
)

const (
	// DefaultColdIndexMemTableBytes sets Pebble's write-buffer size per mounted
	// PebbleColdIndex (4 MiB; Pebble budgets 2× per shard for active + recycled
	// memtables). Kept at 4 MiB so dense 100-256 shard nodes fit within the
	// shared Pebble cache budget alongside KV memtables and
	// DefaultMinKVBlockCacheBytes (raising to 8 MiB breaks 64 GiB joining-node
	// 100 KV + 100 Queue budget validation).
	// Higher: absorbs heavier cold-index write bursts with fewer L0 flushes and
	// lower write-amp, at the cost of 2× extra off-heap cache per queue shard.
	// Lower: frees shared Pebble block cache for SST reads, at the cost of more
	// frequent L0 flushes and compaction IOPS.
	DefaultColdIndexMemTableBytes = 4 << 20

	// coldIdxDataBlockBytes sets Pebble SST data block size (32 KiB) for
	// ColdIndex tables, balancing prefix-scan sequential throughput (e.g., 'q'/
	// 'r'/'s' scans) against single-key point-read amplification.
	// Higher: better compression and fewer index entries, at the cost of larger
	// read-amp on point lookups ('i'/'h'/'p') and coarser block-cache occupancy.
	// Lower: cheaper point reads, at the cost of larger SST index blocks and
	// slightly worse compression.
	coldIdxDataBlockBytes = 32 << 10
	// coldIdxIndexBlockBytes sets Pebble's two-level SST index block size
	// (256 KiB) to bound index-cache churn on large cold indexes.
	coldIdxIndexBlockBytes = 256 << 10
	// coldIdxBloomBitsPerKey allocates 10 bits/key (~1% false-positive rate) for
	// SST Bloom filters so point-lookup misses skip disk reads across L0-Ln.
	// Higher: fewer false-positive SST reads, at the cost of more filter RAM/disk.
	// Lower: smaller filters, at the cost of more wasted SST reads on misses.
	coldIdxBloomBitsPerKey = 10

	// L0 and compaction tuning for high-churn short-lived cold-index entries:
	// - coldIdxL0CompactionThreshold (6) lets short-lived spilled keys and their
	//   subsequent retirement deletes coalesce in L0 while keeping read-amp <= 6.
	// - coldIdxL0CompactionFileThreshold (64 vs Pebble default 500) caps L0 file
	//   accumulation across frequent checkpoint flushes.
	// - coldIdxL0StopWritesThreshold (24) absorbs flush bursts while
	//   CompactionConcurrencyRange(1, 2) drains L0.
	// - coldIdxLBaseMaxBytes (128 MiB vs 64 MiB default) widens Lbase so transient
	//   items cancel in L0->Lbase instead of cascading to deeper levels.
	// - coldIdxTargetFileSizeBase (4 MiB vs 2 MiB default) matches the default
	//   memtable size to halve SST file proliferation and manifest churn.
	coldIdxL0CompactionThreshold     = 6
	coldIdxL0CompactionFileThreshold = 64
	coldIdxL0StopWritesThreshold     = 24
	coldIdxLBaseMaxBytes             = 128 << 20
	coldIdxTargetFileSizeBase        = 4 << 20
	coldIdxL0CompactionConcurrency   = 6
	coldIdxCompactionDebtConcurrency = 128 << 20
	// coldIdxMaxTrackedEpochs bounds in-memory per-epoch write-kind tracking
	// maps if checkpoints pause under heavy retirement churn; exceeding the cap
	// conservatively advances trackedEpochFloor to maxWrittenEpoch.
	coldIdxMaxTrackedEpochs = 256

	coldIdxPrefixPendingFin      byte = 'f' // 0x66
	coldIdxPrefixGroup           byte = 'g' // 0x67
	coldIdxPrefixHash            byte = 'h' // 0x68
	coldIdxPrefixItem            byte = 'i' // 0x69
	coldIdxPrefixPendingFinItem  byte = 'k' // 0x6B
	coldIdxPrefixSingletonLock   byte = 'l' // 0x6C
	coldIdxPrefixMeta            byte = 'm' // 0x6D
	coldIdxPrefixPtr             byte = 'p' // 0x70
	coldIdxPrefixQueue           byte = 'q' // 0x71
	coldIdxPrefixReadyScope      byte = 'r' // 0x72
	coldIdxPrefixReadyPtr        byte = 's' // 0x73
	coldIdxPrefixRun             byte = 't' // 0x74
	coldIdxPrefixRunItem         byte = 'u' // 0x75
	coldIdxPrefixRunPtr          byte = 'v' // 0x76
	coldIdxPrefixRunScopeTS      byte = 'w' // 0x77
	coldIdxPrefixPendingFinScope byte = 'x' // 0x78

	coldIdxPrefixLen                = 1 + 16                  // 17 B: prefix byte + 16-byte hash/scope
	coldIdxSingletonPrefixLen       = 1 + 16 + 16             // 33 B: 'l' + ScopeL4 + KeyHash
	coldIdxItemKeyLen               = 1 + 16 + 8              // 25 B: 'i' + ItemKey + ^SpillEpoch
	coldIdxGroupKeyLen              = 1 + 16 + 16 + 8         // 41 B: 'g' + GroupID + ItemKey + ^SpillEpoch
	coldIdxHashKeyLen               = 1 + 16 + 8              // 25 B: 'h' + PointerHash + ^SpillEpoch
	coldIdxPtrKeyLen                = 1 + 16 + 16 + 8         // 41 B: 'p' + ScopeL4 + PointerHash + ^SpillEpoch
	coldIdxQueueKeyLen              = 1 + 16 + 1 + 8 + 16 + 8 // 50 B: 'q' + PointerHash + Lane + orderInt64(AtMS) + ItemKey + ^SpillEpoch
	coldIdxReadyPtrKeyLen           = 1 + 16 + 8 + 16 + 8     // 49 B: 's' + ScopeL4 + orderInt64(MinAtMS) + PointerHash + ^SpillEpoch
	coldIdxReadyScopeKeyLen         = 1 + 8 + 16 + 8          // 33 B: 'r' + orderInt64(MinAtMS) + ScopeL4 + ^SpillEpoch
	coldIdxRunKeyLen                = 1 + 16 + 8              // 25 B: 't' + GroupID + ^SpillEpoch
	coldIdxSingletonLockKeyLen      = 1 + 16 + 16 + 8         // 41 B: 'l' + ScopeL4 + KeyHash + ^SpillEpoch
	coldIdxRunItemKeyLen            = 1 + 16 + 8              // 25 B: 'u' + ItemIDHash + ^SpillEpoch
	coldIdxRunPtrKeyLen             = 1 + 16 + 16 + 8         // 41 B: 'v' + PointerHash + GroupID + ^SpillEpoch
	coldIdxRunScopeTSKeyLen         = 1 + 16 + 8 + 16 + 8     // 49 B: 'w' + ScopeL4 + orderInt64(GroupTS) + GroupID + ^SpillEpoch
	coldIdxPendingFinKeyLen         = 1 + 8 + 16 + 8          // 33 B: 'f' + orderUint64(EnqueueLSN) + GroupID + ^SpillEpoch
	coldIdxPendingFinItemKeyLen     = 1 + 16 + 8              // 25 B: 'k' + FinalizeItemKey + ^SpillEpoch
	coldIdxPendingFinScopeKeyLen    = 1 + 16 + 8 + 16 + 8 + 8 // 57 B: 'x' + ScopeL4 + orderInt64(AtMS) + FinalizeItemKey + orderUint64(EnqueueLSN) + ^SpillEpoch
	coldIdxItemValFixedLen          = 74                      // GroupID(16)+PtrHash(16)+AtMS(8)+EnqLSN(8)+MutLSN(8)+BlkID(4)+BlkEpoch(8)+Slot(2)+BlkType(1)+Flags(1)+ItemIDLen(2)
	coldIdxItemValMutLSNOff         = 48
	coldIdxGroupValLen              = 56 // PtrHash(16)+AtMS(8)+EnqLSN(8)+MutLSN(8)+BlkID(4)+BlkEpoch(8)+Slot(2)+BlkType(1)+Flags(1)
	coldIdxGroupValMutLSNOff        = 32
	coldIdxHashLiveValLen           = 1 + queue.PointerKeyWireLen // 85 B: flags(1)+PointerKey(84)
	coldIdxPtrLiveValLen            = 82                          // flags(1)+ver(1)+9*int64(72)+ShallowTombSafeLSN(8)
	coldIdxPtrValVersion            = uint8(1)
	coldIdxQueueDelValLen           = 9  // flags(1)+MaxMutLSN(8)
	coldIdxQueueValFixedLen         = 57 // flags(1)+GroupID(16)+EnqLSN(8)+LastMutLSN(8)+ItemFlags(2)+Attempt(4)+Scav(4)+Prov(4)+IDLen(2)+CKLen(4)+PLLen(4)
	coldIdxReadyPtrLiveValLen       = 9  // flags(1)+ColdCount(8)
	coldIdxReadyScopeLiveValLen     = 49 // flags(1)+L1(16)+L2(16)+L3(16)
	coldIdxRunValHeaderLen          = 98 // flags(1)+ver(1)+ScopePath(64)+SingletonKey(16)+PendingFinLSN(8)+NormalJobs(4)+ItemCount(4)
	coldIdxRunValItemLen            = 32 // ItemIDHash(16)+PointerHash(16)
	coldIdxRunValVersion            = uint8(1)
	coldIdxSingletonLockLiveValLen  = 17 // flags(1)+GroupID(16)
	coldIdxRunItemLiveValLen        = 17 // flags(1)+GroupID(16)
	coldIdxRunPtrLiveValLen         = 1  // flags(1)=0
	coldIdxRunScopeTSLiveValLen     = 1  // flags(1)=0
	coldIdxPendingFinLiveValLen     = 73 // flags(1)+ScopePath(64)+AtMS(8)
	coldIdxPendingFinItemLiveValLen = 97 // flags(1)+GroupID(16)+EnqueueLSN(8)+ScopePath(64)+AtMS(8)
	coldIdxMetaValLen               = 25 // MaxWrittenEpoch(8)+CommittedEpoch(8)+FormatVersion(1)+ScrubSealedEpoch(8)
	coldIdxFormatV1                 = uint8(1)

	coldIdxFlagIsWheel      uint8 = 1 << 0
	coldIdxFlagColdLocValid uint8 = 1 << 1
	coldIdxFlagDeleted      uint8 = 1 << 2
	coldIdxFlagIsShallow    uint8 = 1 << 3

	coldIdxPtrFlagParked     uint8 = 1 << 0
	coldIdxPtrFlagSequential uint8 = 1 << 1
	coldIdxPtrFlagDeleted    uint8 = coldIdxFlagDeleted
	coldIdxPtrFlagTierShift        = 3
	coldIdxPtrFlagTierMask   uint8 = 0x3 << coldIdxPtrFlagTierShift
	coldIdxPtrLiveFlagsMask  uint8 = coldIdxPtrFlagParked | coldIdxPtrFlagSequential | coldIdxPtrFlagTierMask

	coldIdxRunFlagFinalizeOnEmpty           uint8 = 1 << 0
	coldIdxRunFlagFinalizing                uint8 = 1 << 1
	coldIdxRunFlagDeleted                   uint8 = coldIdxFlagDeleted
	coldIdxRunFlagPendingFinalize           uint8 = 1 << 3
	coldIdxRunFlagHasSingleton              uint8 = 1 << 4
	coldIdxRunFlagSawEnqueueWhileFinalizing uint8 = 1 << 5
	coldIdxRunLiveFlagsMask                 uint8 = coldIdxRunFlagFinalizeOnEmpty |
		coldIdxRunFlagFinalizing |
		coldIdxRunFlagPendingFinalize |
		coldIdxRunFlagHasSingleton |
		coldIdxRunFlagSawEnqueueWhileFinalizing
)

func isColdIdxPrefixedKey(prefix byte) bool {
	return prefix == coldIdxPrefixItem ||
		prefix == coldIdxPrefixGroup ||
		prefix == coldIdxPrefixHash ||
		prefix == coldIdxPrefixPtr ||
		prefix == coldIdxPrefixQueue ||
		prefix == coldIdxPrefixReadyPtr ||
		prefix == coldIdxPrefixRun ||
		prefix == coldIdxPrefixRunItem ||
		prefix == coldIdxPrefixRunPtr ||
		prefix == coldIdxPrefixRunScopeTS ||
		prefix == coldIdxPrefixPendingFinItem ||
		prefix == coldIdxPrefixPendingFinScope
}

var (
	coldIdxMetaKey     = []byte{coldIdxPrefixMeta}
	coldIdxIterOptions = pebble.IterOptions{
		UseL6Filters: true,
	}
)

// coldIndexComparer configures Pebble ("statestore.queue.coldidx.run/v1") with:
//   - 17-byte prefix Split for 'i', 'g', 'h', 'p', 'q', 's', 't', 'u', 'v', 'w', 'k', and 'x'
//   - 33-byte prefix Split for 'l' ('l' + ScopeL4 + KeyHash)
//   - full-key Split (len(key)) for range-scanned / metadata prefixes ('r', 'f', 'b', 'm')
var coldIndexComparer = &pebble.Comparer{
	Name:                 "statestore.queue.coldidx.run/v1",
	Compare:              bytes.Compare,
	Equal:                bytes.Equal,
	ComparePointSuffixes: bytes.Compare,
	CompareRangeSuffixes: bytes.Compare,
	AbbreviatedKey:       pebble.DefaultComparer.AbbreviatedKey,
	Separator:            pebble.DefaultComparer.Separator,
	Successor:            pebble.DefaultComparer.Successor,
	FormatKey:            pebble.DefaultComparer.FormatKey,
	Split: func(key []byte) int {
		if len(key) >= coldIdxSingletonPrefixLen && key[0] == coldIdxPrefixSingletonLock {
			return coldIdxSingletonPrefixLen
		}
		if len(key) >= coldIdxPrefixLen && isColdIdxPrefixedKey(key[0]) {
			return coldIdxPrefixLen
		}
		return len(key)
	},
	ImmediateSuccessor: func(dst, a []byte) []byte {
		if len(a) == coldIdxSingletonPrefixLen && a[0] == coldIdxPrefixSingletonLock {
			for i := coldIdxSingletonPrefixLen - 1; i >= 0; i-- {
				if a[i] != 0xff {
					dst = append(dst, a[:i]...)
					return append(dst, a[i]+1)
				}
			}
		}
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
	Cache       *pebble.Cache
	Compactions *pebblecompaction.Scheduler
	// MemTableBytes is the Pebble memtable size. Zero defaults to
	// DefaultColdIndexMemTableBytes (4 MiB).
	MemTableBytes uint64
	// Logger is an optional *slog.Logger (defaults to slog.Default() when nil).
	Logger *slog.Logger
}

// PebbleColdIndex implements ColdIndex on top of an un-WALed Pebble v2 DB with
// 17-byte prefix Bloom filters and hardlinked checkpoint catchup snapshots
// delegated to internal/pebblesnap.
//
// Lock ordering: flushSem is always acquired before mu (lockrank.QueueColdIndex)
// when both are needed. mu is never held across blocking flush I/O or snapshot
// chunk file I/O.
type PebbleColdIndex struct {
	opts PebbleColdIndexOptions
	fs   vfs.FS
	snap *pebblesnap.Manager

	flushSem chan struct{}

	// mu (lockrank.QueueColdIndex) guards db/batch lifecycle, epoch metadata,
	// and flush/install drain coordination. Concurrent point/group reads take
	// RLock; writes and lifecycle swaps take Lock.
	mu               lockrank.RWMutex[lockrank.QueueColdIndex]
	db               *pebble.DB
	batch            *pebble.Batch
	itemValBuf       []byte
	queueValBuf      []byte
	runValBuf        []byte
	closed           bool
	maxWrittenEpoch   uint64
	committedEpoch    uint64
	formatVersion     uint8
	scrubSealedEpoch  uint64
	writeSeq          uint64
	flushedSeq        uint64
	// Epoch-scoped tracking for 'i'/'g' write kinds above trackedEpochFloor.
	// Any epoch <= trackedEpochFloor conservatively falls back to Pebble Get
	// checks; epochs > trackedEpochFloor only hit Pebble when a conflicting
	// write kind actually occurred at that epoch.
	trackedEpochFloor uint64
	itemLiveEpochs    map[uint64]struct{}
	itemDeleteEpochs  map[uint64]struct{}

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

var (
	_ ColdIndex               = (*PebbleColdIndex)(nil)
	_ CompactionStatsProvider = (*PebbleColdIndex)(nil)
)

// OpenPebbleColdIndex opens or creates a PebbleColdIndex at opts.Dir.
func OpenPebbleColdIndex(opts PebbleColdIndexOptions) (*PebbleColdIndex, error) {
	if opts.Dir == "" {
		return nil, fmt.Errorf("statestore/queue: PebbleColdIndex requires non-empty Dir: %w", ErrColdIndexInvalidArg)
	}
	snap, err := pebblesnap.NewManagerWithLogger(opts.Dir, opts.FS, opts.Logger)
	if err != nil {
		return nil, fmt.Errorf("statestore/queue: PebbleColdIndex %v: %w", err, ErrColdIndexInvalidArg)
	}
	opts.Dir = snap.Dir()
	opts.FS = snap.FS()
	if opts.MemTableBytes == 0 {
		opts.MemTableBytes = DefaultColdIndexMemTableBytes
	}

	p := &PebbleColdIndex{
		opts:     opts,
		fs:       snap.FS(),
		snap:     snap,
		flushSem: make(chan struct{}, 1),
		bgErr:    make(chan error, 1),
	}
	p.ioCond = sync.NewCond(&p.mu)

	_ = p.snap.CleanupLeftoverTempDirs()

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
		if err := pebblesnap.SyncParentDir(p.fs, p.snap.ParentDir()); err != nil && !errors.Is(err, os.ErrNotExist) {
			_ = db.Close()
			return nil, fmt.Errorf("statestore/queue: sync parent dir after creating cold index dir: %w", err)
		}
	}

	p.db = db
	p.batch = db.NewBatch()
	p.maxWrittenEpoch = maxEp
	p.committedEpoch = commEp
	p.formatVersion = fmtVer
	p.scrubSealedEpoch = sealedEp
	p.resetEpochTrackingLocked(maxEp)
	p.maxWrittenEpochAtomic.Store(maxEp)
	p.snap.RotateInstanceID()
	return p, nil
}

func (p *PebbleColdIndex) openDB(mustExist bool) (*pebble.DB, uint64, uint64, uint8, uint64, error) {
	// Pre-validate any existing Pebble database in ReadOnly mode first so
	// incompatible comparer names, corrupt manifests, or unsupported/corrupt
	// 'm' metadata are rejected without writing any bytes to p.opts.Dir.
	desc, peekErr := pebble.Peek(p.opts.Dir, p.fs)
	if peekErr != nil && !errors.Is(peekErr, os.ErrNotExist) {
		return nil, 0, 0, 0, 0, fmt.Errorf("statestore/queue: peek cold index %s: %w", p.opts.Dir, peekErr)
	}
	if peekErr == nil && desc != nil && desc.Exists {
		roOpts := &pebble.Options{
			FS:                 p.fs,
			Cache:              p.opts.Cache,
			Comparer:           coldIndexComparer,
			DisableWAL:         true,
			ReadOnly:           true,
			FormatMajorVersion: pebble.FormatNewest,
			Logger:             quietColdIndexLogger{},
		}
		roDB, roErr := p.opts.Compactions.Open(p.opts.Dir, roOpts)
		if roErr != nil {
			return nil, 0, 0, 0, 0, fmt.Errorf("statestore/queue: open cold index %s: %w", p.opts.Dir, roErr)
		}
		_, _, _, _, metaErr := readColdIdxMeta(roDB)
		closeErr := roDB.Close()
		if metaErr != nil {
			return nil, 0, 0, 0, 0, fmt.Errorf("statestore/queue: read cold index meta %s: %w", p.opts.Dir, metaErr)
		}
		if closeErr != nil {
			return nil, 0, 0, 0, 0, fmt.Errorf("statestore/queue: close pre-validated cold index %s: %w", p.opts.Dir, closeErr)
		}
	}

	po := &pebble.Options{
		FS:                         p.fs,
		Cache:                      p.opts.Cache,
		Comparer:                   coldIndexComparer,
		DisableWAL:                 true,
		ErrorIfNotExists:           mustExist,
		FormatMajorVersion:         pebble.FormatNewest,
		Logger:                     quietColdIndexLogger{},
		MemTableSize:               p.opts.MemTableBytes,
		L0CompactionThreshold:      coldIdxL0CompactionThreshold,
		L0CompactionFileThreshold:  coldIdxL0CompactionFileThreshold,
		L0StopWritesThreshold:      coldIdxL0StopWritesThreshold,
		LBaseMaxBytes:              coldIdxLBaseMaxBytes,
		CompactionConcurrencyRange: func() (int, int) { return 1, 2 },
		EventListener: &pebble.EventListener{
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
		},
	}
	po.Experimental.L0CompactionConcurrency = coldIdxL0CompactionConcurrency
	po.Experimental.CompactionDebtConcurrency = coldIdxCompactionDebtConcurrency
	po.TargetFileSizes[0] = coldIdxTargetFileSizeBase
	// ColdIndex hot levels (L0..L4) store high-churn short-lived random 16-byte
	// hash keys that are frequently rewritten and deleted before ever reaching
	// the bottom of the LSM tree, so disabling Snappy on L0..L4 eliminates hot
	// flush/compaction CPU and allocation overhead. L5..L6 keep Snappy to
	// compress long-lived far-future items and 'q' shallow cold FIFO user
	// payloads while retaining 10-bit prefix Bloom filters across all L0..L6.
	filterPolicy := bloom.FilterPolicy(coldIdxBloomBitsPerKey)
	noCompression := func() *sstable.CompressionProfile { return sstable.NoCompression }
	snappyCompression := func() *sstable.CompressionProfile { return sstable.SnappyCompression }
	for i := range po.Levels {
		po.Levels[i].BlockSize = coldIdxDataBlockBytes
		po.Levels[i].IndexBlockSize = coldIdxIndexBlockBytes
		po.Levels[i].FilterPolicy = filterPolicy
		if i < 5 {
			po.Levels[i].Compression = noCompression
		} else {
			po.Levels[i].Compression = snappyCompression
		}
	}

	db, err := p.opts.Compactions.Open(p.opts.Dir, po)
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

func (p *PebbleColdIndex) installDirPath() string {
	return p.snap.InstallDirPath()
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
	p.resetEpochTrackingLocked(0)
	p.maxWrittenEpochAtomic.Store(0)
	p.writeSeq = 0
	p.flushedSeq = 0
	p.lastCompactionErr.Store(nil)
	p.lastFlushErr.Store(nil)
	p.lastBgErr.Store(nil)

	return p.snap.Quarantine(p.opts.Dir, lsn, now, level, attrs...)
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
	if len(v) != coldIdxMetaValLen {
		return 0, 0, 0, 0, fmt.Errorf("%w: meta value length %d", ErrColdIndexCorrupt, len(v))
	}
	if v[16] != coldIdxFormatV1 {
		return 0, 0, 0, 0, fmt.Errorf("%w: unsupported cold index meta format version %d", ErrColdIndexCorrupt, v[16])
	}
	return binary.LittleEndian.Uint64(v[0:8]), binary.LittleEndian.Uint64(v[8:16]), v[16], binary.LittleEndian.Uint64(v[17:25]), nil
}

func encodeColdIdxMeta(dst *[coldIdxMetaValLen]byte, maxWritten, committed uint64, formatVer uint8, scrubSealed uint64) []byte {
	binary.LittleEndian.PutUint64(dst[0:8], maxWritten)
	binary.LittleEndian.PutUint64(dst[8:16], committed)
	if formatVer == 0 {
		formatVer = coldIdxFormatV1
	}
	dst[16] = formatVer
	binary.LittleEndian.PutUint64(dst[17:25], scrubSealed)
	return dst[:coldIdxMetaValLen]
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

func (p *PebbleColdIndex) resetEpochTrackingLocked(floor uint64) {
	p.trackedEpochFloor = floor
	p.itemLiveEpochs = nil
	p.itemDeleteEpochs = nil
}

func (p *PebbleColdIndex) pruneEpochTrackingLocked(committedEpoch uint64) {
	if committedEpoch <= p.trackedEpochFloor {
		return
	}
	p.trackedEpochFloor = committedEpoch
	for ep := range p.itemLiveEpochs {
		if ep <= committedEpoch {
			delete(p.itemLiveEpochs, ep)
		}
	}
	if len(p.itemLiveEpochs) == 0 {
		p.itemLiveEpochs = nil
	}
	for ep := range p.itemDeleteEpochs {
		if ep <= committedEpoch {
			delete(p.itemDeleteEpochs, ep)
		}
	}
	if len(p.itemDeleteEpochs) == 0 {
		p.itemDeleteEpochs = nil
	}
}

func (p *PebbleColdIndex) capEpochTrackingLocked(newEpoch uint64) {
	if len(p.itemLiveEpochs)+len(p.itemDeleteEpochs) < coldIdxMaxTrackedEpochs {
		return
	}
	// Conservatively fold all epochs strictly below newEpoch (up to maxWrittenEpoch)
	// into trackedEpochFloor and drop map backing arrays so memory stays bounded
	// even if checkpoints are paused.
	floor := p.maxWrittenEpoch
	if newEpoch > 0 && newEpoch-1 < floor {
		floor = newEpoch - 1
	}
	if floor > p.trackedEpochFloor {
		p.trackedEpochFloor = floor
	}
	// Reallocate small maps containing only any entries strictly above floor.
	var live, del map[uint64]struct{}
	for ep := range p.itemLiveEpochs {
		if ep > p.trackedEpochFloor {
			if live == nil {
				live = make(map[uint64]struct{}, 4)
			}
			live[ep] = struct{}{}
		}
	}
	for ep := range p.itemDeleteEpochs {
		if ep > p.trackedEpochFloor {
			if del == nil {
				del = make(map[uint64]struct{}, 4)
			}
			del[ep] = struct{}{}
		}
	}
	p.itemLiveEpochs = live
	p.itemDeleteEpochs = del
}

func (p *PebbleColdIndex) hasExistingItemDeleteAtEpochLocked(epoch uint64) bool {
	if epoch <= p.trackedEpochFloor {
		return epoch <= p.maxWrittenEpoch
	}
	_, ok := p.itemDeleteEpochs[epoch]
	return ok
}

func (p *PebbleColdIndex) hasExistingItemAnyAtEpochLocked(epoch uint64) bool {
	if epoch <= p.trackedEpochFloor {
		return epoch <= p.maxWrittenEpoch
	}
	if _, ok := p.itemLiveEpochs[epoch]; ok {
		return true
	}
	_, ok := p.itemDeleteEpochs[epoch]
	return ok
}

func (p *PebbleColdIndex) recordItemLiveEpochLocked(epoch uint64) {
	if epoch <= p.trackedEpochFloor {
		return
	}
	if _, exists := p.itemLiveEpochs[epoch]; exists {
		return
	}
	p.capEpochTrackingLocked(epoch)
	if epoch <= p.trackedEpochFloor {
		return
	}
	if p.itemLiveEpochs == nil {
		p.itemLiveEpochs = make(map[uint64]struct{}, 4)
	}
	p.itemLiveEpochs[epoch] = struct{}{}
}

func (p *PebbleColdIndex) recordItemDeleteEpochLocked(epoch uint64) {
	if epoch <= p.trackedEpochFloor {
		return
	}
	if _, exists := p.itemDeleteEpochs[epoch]; exists {
		return
	}
	p.capEpochTrackingLocked(epoch)
	if epoch <= p.trackedEpochFloor {
		return
	}
	if p.itemDeleteEpochs == nil {
		p.itemDeleteEpochs = make(map[uint64]struct{}, 4)
	}
	p.itemDeleteEpochs[epoch] = struct{}{}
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
	// PutBatch only needs to guard against overwriting an existing delete marker
	// at spillEpoch. Table reuses currentSpillEpoch across consecutive PutBatch
	// calls while MarkDeleted allocates a fresh retireEpoch, so tracking which
	// epochs > trackedEpochFloor received delete markers avoids 2x Pebble Get
	// reads per spilled item on the hot path.
	checkExistingSameEpoch := p.hasExistingItemDeleteAtEpochLocked(spillEpoch)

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
		var metaBuf [coldIdxMetaValLen]byte
		metaVal := encodeColdIdxMeta(&metaBuf, newMax, p.committedEpoch, coldIdxFormatV1, p.scrubSealedEpoch)
		if err := b.Set(coldIdxMetaKey, metaVal, nil); err != nil {
			return err
		}
	}

	if err := p.db.Apply(b, pebble.NoSync); err != nil {
		return err
	}
	p.recordItemLiveEpochLocked(spillEpoch)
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
	checkExistingSameEpoch := p.hasExistingItemAnyAtEpochLocked(retireEpoch)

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
		var metaBuf [coldIdxMetaValLen]byte
		metaVal := encodeColdIdxMeta(&metaBuf, newMax, p.committedEpoch, coldIdxFormatV1, p.scrubSealedEpoch)
		if err := b.Set(coldIdxMetaKey, metaVal, nil); err != nil {
			return err
		}
	}

	if err := p.db.Apply(b, pebble.NoSync); err != nil {
		return err
	}
	p.recordItemDeleteEpochLocked(retireEpoch)
	if newMax != p.maxWrittenEpoch {
		p.maxWrittenEpoch = newMax
		p.maxWrittenEpochAtomic.Store(newMax)
	}
	p.writeSeq++
	return nil
}

// DeleteKeys removes 'i' and 'g' records for every key in keys whose
// spillEpoch <= maxSpillEpoch in a single un-synced Pebble batch.
//
// It releases p.mu during the Pebble iterator scans (tracked via activeIO) so
// concurrent readers and writers are never blocked behind SeekPrefixGE I/O, and
// scans 'i' and 'g' in two sorted passes for sequential SST block locality and
// prefix reuse across items sharing a GroupID.
func (p *PebbleColdIndex) DeleteKeys(maxSpillEpoch uint64, keys []ColdIndexDeleteKey) error {
	p.mu.Lock()
	if p.closed || p.db == nil {
		p.mu.Unlock()
		return ErrColdIndexClosed
	}
	if maxSpillEpoch == 0 || len(keys) == 0 {
		p.mu.Unlock()
		return nil
	}
	db := p.db
	p.activeIO++
	p.mu.Unlock()

	activeIODecremented := false
	defer func() {
		if activeIODecremented {
			return
		}
		p.mu.Lock()
		p.activeIO--
		if p.activeIO == 0 {
			p.ioCond.Broadcast()
		}
		p.mu.Unlock()
	}()

	it, err := db.NewIter(&coldIdxIterOptions)
	if err != nil {
		return err
	}
	iterClosed := false
	defer func() {
		if !iterClosed {
			_ = it.Close()
		}
	}()

	batchClosed := false
	b := db.NewBatch()
	defer func() {
		if !batchClosed {
			_ = b.Close()
		}
	}()

	var stackOrder [512]int
	var order []int
	if len(keys) <= len(stackOrder) {
		order = stackOrder[:len(keys)]
	} else {
		order = make([]int, len(keys))
	}
	for i := range order {
		order[i] = i
	}

	var seekItem [coldIdxItemKeyLen]byte
	var seekGroup [coldIdxGroupKeyLen]byte
	var iterErr error

	// Pass 1: 'i' keys sorted ascending by ItemIDHash (merging duplicate hashes).
	if len(order) > 1 {
		slices.SortFunc(order, func(a, b int) int {
			return bytes.Compare(keys[a].ItemIDHash[:], keys[b].ItemIDHash[:])
		})
	}
	for i := 0; i < len(order) && iterErr == nil; {
		itemHash := keys[order[i]].ItemIDHash
		maxMut := keys[order[i]].MaxMutLSN
		j := i + 1
		for j < len(order) && keys[order[j]].ItemIDHash == itemHash {
			maxMut = mergeColdIdxDeleteMaxMutLSN(maxMut, keys[order[j]].MaxMutLSN)
			j++
		}
		i = j

		encodeColdIdxItemKey(&seekItem, itemHash, maxSpillEpoch)
		for ok := it.SeekPrefixGE(seekItem[:]); ok; ok = it.Next() {
			pk := it.Key()
			if len(pk) != coldIdxItemKeyLen || pk[0] != coldIdxPrefixItem || !bytes.Equal(pk[1:17], itemHash[:]) {
				iterErr = fmt.Errorf("%w: unexpected item key length %d", ErrColdIndexCorrupt, len(pk))
				break
			}
			ep := ^binary.BigEndian.Uint64(pk[17:25])
			if ep <= maxSpillEpoch {
				if maxMut > 0 {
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
						if entMut == 0 || entMut > maxMut {
							continue
						}
					} else if entMut > maxMut {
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
	}

	// Pass 2: 'g' keys sorted ascending by (GroupID, ItemIDHash). Items sharing
	// a GroupID share the same 17-byte Pebble prefix ('g'+GroupID), so we reuse
	// the positioned iterator instead of re-seeking when advancing within a group.
	if iterErr == nil {
		if len(order) > 1 {
			slices.SortFunc(order, func(a, b int) int {
				if c := bytes.Compare(keys[a].GroupID[:], keys[b].GroupID[:]); c != 0 {
					return c
				}
				return bytes.Compare(keys[a].ItemIDHash[:], keys[b].ItemIDHash[:])
			})
		}
		var (
			curGroup       [16]byte
			hasCurGroup    bool
			groupExhausted bool
			iterPositioned bool
		)
		for i := 0; i < len(order) && iterErr == nil; {
			gid := keys[order[i]].GroupID
			itemHash := keys[order[i]].ItemIDHash
			maxMut := keys[order[i]].MaxMutLSN
			j := i + 1
			for j < len(order) && keys[order[j]].GroupID == gid && keys[order[j]].ItemIDHash == itemHash {
				maxMut = mergeColdIdxDeleteMaxMutLSN(maxMut, keys[order[j]].MaxMutLSN)
				j++
			}
			i = j

			if !hasCurGroup || gid != curGroup {
				curGroup = gid
				hasCurGroup = true
				groupExhausted = false
				iterPositioned = false
			}
			if groupExhausted {
				continue
			}

			var ok bool
			if iterPositioned {
				pk := it.Key()
				cmpItem := bytes.Compare(pk[17:33], itemHash[:])
				if cmpItem > 0 {
					// Iterator is already past itemHash inside curGroup.
					continue
				}
				if cmpItem == 0 {
					ok = true
				} else {
					encodeColdIdxGroupKey(&seekGroup, gid, itemHash, maxSpillEpoch)
					ok = it.SeekPrefixGE(seekGroup[:])
				}
			} else {
				encodeColdIdxGroupKey(&seekGroup, gid, itemHash, maxSpillEpoch)
				ok = it.SeekPrefixGE(seekGroup[:])
			}
			iterPositioned = false

			for ; ok; ok = it.Next() {
				pk := it.Key()
				if len(pk) != coldIdxGroupKeyLen || pk[0] != coldIdxPrefixGroup || !bytes.Equal(pk[1:17], gid[:]) {
					iterErr = fmt.Errorf("%w: unexpected group key length %d", ErrColdIndexCorrupt, len(pk))
					break
				}
				if !bytes.Equal(pk[17:33], itemHash[:]) {
					iterPositioned = true
					break
				}
				ep := ^binary.BigEndian.Uint64(pk[33:41])
				if ep <= maxSpillEpoch {
					if maxMut > 0 {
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
							if entMut == 0 || entMut > maxMut {
								continue
							}
						} else if entMut > maxMut {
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
			if iterErr == nil && !ok && !iterPositioned {
				groupExhausted = true
			}
		}
	}

	iterClosed = true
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

	p.mu.Lock()
	var applyErr error
	if p.closed || p.db != db {
		applyErr = ErrColdIndexClosed
	} else if err := db.Apply(b, pebble.NoSync); err != nil {
		applyErr = err
	} else {
		p.writeSeq++
	}
	batchClosed = true
	_ = b.Close()
	p.activeIO--
	if p.activeIO == 0 {
		p.ioCond.Broadcast()
	}
	activeIODecremented = true
	p.mu.Unlock()
	return applyErr
}

// ScrubStep removes dead records and old locations through the checkpoint
// at maxEpoch.  it releases p.mu during I/O so readers can proceed.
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
	// into 'm' so sealing survives reopen and snapshot install.
	if maxEpoch > p.scrubSealedEpoch {
		var metaBuf [coldIdxMetaValLen]byte
		metaVal := encodeColdIdxMeta(&metaBuf, p.maxWrittenEpoch, p.committedEpoch, coldIdxFormatV1, maxEpoch)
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
		p.formatVersion = coldIdxFormatV1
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
		if phase >= coldIdxScrubPhaseRun && phase <= coldIdxScrubPhasePendingFinScope {
			hitBudget, newNextKey, delCount, err := scrubPebbleRunPhase(ctx, db, b, phase, nextKey, maxKeys, maxEpoch, aborted, &stats)
			if err != nil {
				return false, err
			}
			deletedInBatch += delCount
			nextKey = newNextKey
			return hitBudget, nil
		}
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
		var kept ColdIndexEntry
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
				kept = ColdIndexEntry{}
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
							discard := masked || kept.supersedesLocation(&entry)
							if !discard && isDead != nil {
								ptrInfo, pErr := resolvePtrInfo(entry.PointerHash)
								if pErr != nil {
									return false, pErr
								}
								discard = isDead(entry, ptrInfo)
							}
							if discard {
								groupDeletes = append(groupDeletes, bytes.Clone(pk))
							} else {
								kept = entry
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
// concurrent readers tracked by activeReadIO.  the caller locks p.mu.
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

// PauseReadsForDrain enters read-drain mode so subsequent read calls fail fast
// with ErrColdIndexDraining until the returned resume callback is invoked.
func (p *PebbleColdIndex) PauseReadsForDrain() (resume func()) {
	p.mu.Lock()
	p.beginReadDrainLocked()
	p.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			p.mu.Lock()
			p.endReadDrainLocked()
			p.mu.Unlock()
		})
	}
}

// enterReadIO pins an activeReadIO lease and returns the current *pebble.DB
// without locking p.mu across Pebble I/O so slow disk reads or scans never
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

func getItemWithIter(it *pebble.Iterator, itemKey queue.ItemKey, maxValidEpoch uint64, aborted []EpochRange) (ColdIndexEntry, bool, error) {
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

	return getItemWithIter(it, itemKey, maxValidEpoch, aborted)
}

// GetItemsBatch resolves a batch of item keys at (maxValidEpoch, aborted)
// using sorted key order and iterator reuse (with bounded parallel chunks for
// large batches). Returns nil when len(itemKeys) == 0; otherwise returns a
// slice aligned 1:1 with itemKeys.
func (p *PebbleColdIndex) GetItemsBatch(itemKeys []queue.ItemKey, maxValidEpoch uint64, aborted []EpochRange) ([]ColdItemLookupResult, error) {
	n := len(itemKeys)
	if n == 0 {
		return nil, nil
	}
	if n == 1 {
		ent, ok, err := p.GetItem(itemKeys[0], maxValidEpoch, aborted)
		if err != nil {
			return nil, err
		}
		return []ColdItemLookupResult{{Entry: ent, Found: ok}}, nil
	}

	db, err := p.enterReadIO()
	if err != nil {
		return nil, err
	}
	defer p.leaveReadIO()

	results := make([]ColdItemLookupResult, n)
	if maxValidEpoch == 0 {
		return results, nil
	}

	type keyedIdx struct {
		key     queue.ItemKey
		origIdx int
	}
	order := make([]keyedIdx, n)
	for i, k := range itemKeys {
		order[i] = keyedIdx{key: k, origIdx: i}
	}
	slices.SortFunc(order, func(a, b keyedIdx) int {
		if c := bytes.Compare(a.key[:], b.key[:]); c != 0 {
			return c
		}
		return cmp.Compare(a.origIdx, b.origIdx)
	})

	scanChunk := func(chunk []keyedIdx) error {
		it, itErr := db.NewIter(&coldIdxIterOptions)
		if itErr != nil {
			return itErr
		}
		defer func() { _ = it.Close() }()

		for i, ki := range chunk {
			if i > 0 && ki.key == chunk[i-1].key {
				prev := results[chunk[i-1].origIdx]
				if prev.Found {
					results[ki.origIdx] = ColdItemLookupResult{
						Entry: cloneColdIndexEntry(prev.Entry, true),
						Found: true,
					}
				}
				continue
			}
			ent, ok, gErr := getItemWithIter(it, ki.key, maxValidEpoch, aborted)
			if gErr != nil {
				return gErr
			}
			if ok {
				results[ki.origIdx] = ColdItemLookupResult{
					Entry: ent,
					Found: true,
				}
			}
		}
		return nil
	}

	const parallelBatchThreshold = 32
	if n < parallelBatchThreshold {
		if err := scanChunk(order); err != nil {
			return nil, err
		}
		return results, nil
	}

	workers := min(4, n/16)
	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
	)
	// Ensure all parallel workers exit before defer p.leaveReadIO() runs even
	// if the inline chunk panics and is recovered.
	defer wg.Wait()
	recordErr := func(e error) {
		if e == nil {
			return
		}
		errMu.Lock()
		if firstErr == nil {
			firstErr = e
		}
		errMu.Unlock()
	}

	chunkSize := (n + workers - 1) / workers
	for w := 1; w < workers; w++ {
		start := w * chunkSize
		if start >= n {
			break
		}
		end := min(start+chunkSize, n)
		chunk := order[start:end]
		wg.Add(1)
		go func() {
			defer wg.Done()
			recordErr(scanChunk(chunk))
		}()
	}
	recordErr(scanChunk(order[:min(chunkSize, n)]))
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	return results, nil
}

func decodeColdIdxItemLiveness(v []byte) (mutLSN uint64, deleted bool, err error) {
	if len(v) < coldIdxItemValFixedLen {
		return 0, false, fmt.Errorf("%w: item value length %d", ErrColdIndexCorrupt, len(v))
	}
	itemIDLen := int(binary.LittleEndian.Uint16(v[72:74]))
	if len(v) != coldIdxItemValFixedLen+itemIDLen {
		return 0, false, fmt.Errorf("%w: item value length %d != %d+%d", ErrColdIndexCorrupt, len(v), coldIdxItemValFixedLen, itemIDLen)
	}
	return binary.LittleEndian.Uint64(v[48:56]), (v[71] & coldIdxFlagDeleted) != 0, nil
}

// ScanLiveItemKeys scans the 'i' prefix linearly and invokes fn once for each
// distinct ItemIDHash that has a live (non-deleted) entry visible under
// (maxValidEpoch, aborted).
func (p *PebbleColdIndex) ScanLiveItemKeys(ctx context.Context, maxValidEpoch uint64, aborted []EpochRange, fn func(queue.ItemKey) bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	db, err := p.enterReadIO()
	if err != nil {
		return err
	}
	defer p.leaveReadIO()
	if maxValidEpoch == 0 {
		return nil
	}

	it, err := db.NewIter(&pebble.IterOptions{
		LowerBound: []byte{coldIdxPrefixItem},
		UpperBound: []byte{coldIdxPrefixItem + 1},
	})
	if err != nil {
		return err
	}
	defer func() { _ = it.Close() }()

	var (
		curKey        queue.ItemKey
		hasCur        bool
		foundLive     bool
		deletedAll    bool
		maxDeletedMut uint64
		step          int
	)
	for ok := it.First(); ok; ok = it.Next() {
		step++
		if step&4095 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		pk := it.Key()
		if len(pk) != coldIdxItemKeyLen || pk[0] != coldIdxPrefixItem {
			continue
		}
		var k queue.ItemKey
		copy(k[:], pk[1:17])
		if !hasCur || k != curKey {
			curKey = k
			hasCur = true
			foundLive = false
			deletedAll = false
			maxDeletedMut = 0
		}
		if foundLive || deletedAll {
			continue
		}
		ep := ^binary.BigEndian.Uint64(pk[17:25])
		if !IsValidColdIdxEpoch(ep, maxValidEpoch, aborted) {
			continue
		}
		val, vErr := it.ValueAndErr()
		if vErr != nil {
			return vErr
		}
		mutLSN, deleted, dErr := decodeColdIdxItemLiveness(val)
		if dErr != nil {
			return dErr
		}
		if deleted {
			if mutLSN == 0 {
				deletedAll = true
			} else if mutLSN > maxDeletedMut {
				maxDeletedMut = mutLSN
			}
			continue
		}
		if maxDeletedMut > 0 && mutLSN <= maxDeletedMut {
			continue
		}
		foundLive = true
		if !fn(curKey) {
			return nil
		}
	}
	return it.Error()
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
	var metaBuf [coldIdxMetaValLen]byte
	metaVal := encodeColdIdxMeta(&metaBuf, p.maxWrittenEpoch, committedEpoch, coldIdxFormatV1, p.scrubSealedEpoch)
	if err := b.Set(coldIdxMetaKey, metaVal, nil); err != nil {
		return err
	}
	if err := p.db.Apply(b, pebble.NoSync); err != nil {
		return err
	}
	p.committedEpoch = committedEpoch
	p.pruneEpochTrackingLocked(committedEpoch)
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

// BeginPinSnapshot flushes and hardlink-checkpoints the Pebble database into a
// dedicated pin directory WITHOUT reading or CRC32C-checksumming any files.
// callers with outer locks (such as coldGateMu and RuntimeReclaim) should
// release those locks and then call FinishPinSnapshot(pinID) off-lock (or
// AbortPendingPin(pinID) on error).  Never owns p.mu across blocking flush or
// checkpoint I/O.
func (p *PebbleColdIndex) BeginPinSnapshot() (uint64, error) {
	return p.BeginPinSnapshotContext(context.Background())
}

// BeginPinSnapshotContext stops waiting for a flush when catchup ends.
// the caller holds the shard reclaim lock until this call returns.
func (p *PebbleColdIndex) BeginPinSnapshotContext(ctx context.Context) (uint64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := p.Flush(ctx); err != nil {
		return 0, err
	}

	select {
	case p.flushSem <- struct{}{}:
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	defer func() { <-p.flushSem }()
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	p.mu.Lock()
	if p.closed || p.db == nil {
		p.mu.Unlock()
		return 0, ErrColdIndexClosed
	}
	if err := p.BackgroundError(); err != nil {
		p.mu.Unlock()
		return 0, err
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
		return 0, flushErr
	}
	if needFlush {
		if err := p.waitFlush(ctx, done, prevBgErr); err != nil {
			releaseActiveIO()
			return 0, err
		}
		p.mu.Lock()
		if p.db == db && seq > p.flushedSeq {
			p.flushedSeq = seq
		}
		closed := p.closed || p.db != db
		p.mu.Unlock()
		if closed {
			releaseActiveIO()
			return 0, ErrColdIndexClosed
		}
		if err := p.BackgroundError(); err != nil {
			releaseActiveIO()
			return 0, err
		}
	}

	p.mu.Lock()
	if p.closed || p.db != db {
		p.activeIO--
		if p.activeIO == 0 {
			p.ioCond.Broadcast()
		}
		p.mu.Unlock()
		return 0, ErrColdIndexClosed
	}
	p.mu.Unlock()

	pinID, err := p.snap.BeginPin(func(ckptDir string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if ckptErr := db.Checkpoint(ckptDir); ckptErr != nil {
			return fmt.Errorf("statestore/queue: checkpoint cold index to %s: %w", ckptDir, ckptErr)
		}
		return nil
	})

	p.mu.Lock()
	p.activeIO--
	if p.activeIO == 0 {
		p.ioCond.Broadcast()
	}
	closed := p.closed || p.db != db
	p.mu.Unlock()

	if err != nil {
		if errors.Is(err, pebblesnap.ErrClosed) {
			return 0, ErrColdIndexClosed
		}
		return 0, err
	}
	if err := ctx.Err(); err != nil {
		p.snap.AbortPendingPin(pinID)
		return 0, err
	}
	if closed {
		p.snap.AbortPendingPin(pinID)
		return 0, ErrColdIndexClosed
	}
	return pinID, nil
}

// FinishPinSnapshot stats and CRC32C-checksums the hard-linked Pebble
// checkpoint created by BeginPinSnapshot(pinID) completely off flushSem,
// coldGateMu, and reclaim locks.
func (p *PebbleColdIndex) FinishPinSnapshot(pinID uint64) ([]ColdIndexSnapshotFile, func(), error) {
	return p.FinishPinSnapshotContext(context.Background(), pinID)
}

// FinishPinSnapshotContext stops reading the checkpoint files when catchup
// no longer needs them.
func (p *PebbleColdIndex) FinishPinSnapshotContext(ctx context.Context, pinID uint64) ([]ColdIndexSnapshotFile, func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		p.snap.AbortPendingPin(pinID)
		return nil, nil, ErrColdIndexClosed
	}
	p.activePinReads++
	p.mu.Unlock()

	fileInfos, unpin, err := p.snap.FinishPinContext(ctx, pinID)

	p.mu.Lock()
	p.activePinReads--
	if p.activePinReads == 0 {
		p.ioCond.Broadcast()
	}
	closed := p.closed
	p.mu.Unlock()

	if err != nil {
		if errors.Is(err, pebblesnap.ErrClosed) {
			return nil, nil, ErrColdIndexClosed
		}
		return nil, nil, err
	}
	if closed {
		unpin()
		return nil, nil, ErrColdIndexClosed
	}

	files := make([]ColdIndexSnapshotFile, len(fileInfos))
	for i, fi := range fileInfos {
		files[i] = ColdIndexSnapshotFile{
			Name:     fi.Name,
			Size:     fi.Size,
			Checksum: fi.CRC32C,
		}
	}
	return files, unpin, nil
}

// AbortPendingPin cleans up an unfinished pin created by BeginPinSnapshot.
func (p *PebbleColdIndex) AbortPendingPin(pinID uint64) {
	p.snap.AbortPendingPin(pinID)
}

// PinSnapshotWithHandle flushes and hardlink-checkpoints the Pebble database
// into a dedicated pin directory so overlapping catchup sessions read their own
// immutable file set.  Never owns p.mu across blocking flush or checkpoint I/O.
func (p *PebbleColdIndex) PinSnapshotWithHandle() (uint64, []ColdIndexSnapshotFile, func(), error) {
	pinID, err := p.BeginPinSnapshot()
	if err != nil {
		return 0, nil, nil, err
	}
	files, unpin, err := p.FinishPinSnapshot(pinID)
	if err != nil {
		return 0, nil, nil, err
	}
	return pinID, files, unpin, nil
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
	p.activePinReads++
	p.mu.Unlock()

	defer func() {
		p.mu.Lock()
		p.activePinReads--
		if p.activePinReads == 0 {
			p.ioCond.Broadcast()
		}
		p.mu.Unlock()
	}()

	n, err := p.snap.ReadChunkForPin(pinID, name, off, buf)
	if err != nil {
		if errors.Is(err, pebblesnap.ErrClosed) {
			return n, ErrColdIndexClosed
		}
		if errors.Is(err, pebblesnap.ErrInvalidArg) {
			return n, fmt.Errorf("%w: %w", ErrColdIndexInvalidArg, err)
		}
	}
	return n, err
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
	if err := p.snap.PrepareInstallStaging(); err != nil {
		if errors.Is(err, pebblesnap.ErrClosed) {
			return ErrColdIndexClosed
		}
		return err
	}

	p.installing = true
	p.installDir = p.snap.InstallDirPath()
	p.maxWrittenEpoch = 0
	p.committedEpoch = 0
	p.formatVersion = coldIdxFormatV1
	p.scrubSealedEpoch = 0
	p.resetEpochTrackingLocked(0)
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

	err := p.snap.WriteChunk(name, off, data)
	if err != nil {
		switch {
		case errors.Is(err, pebblesnap.ErrClosed):
			return ErrColdIndexClosed
		case errors.Is(err, pebblesnap.ErrInstallNotActive):
			return ErrColdIndexInstallNotActive
		case errors.Is(err, pebblesnap.ErrInvalidArg):
			return fmt.Errorf("%w: %w", ErrColdIndexInvalidArg, err)
		}
	}
	return err
}

// FinalizeSnapshotFile unconditionally verifies the Castagnoli CRC32C of file
// name against expectedChecksum (removing corrupt files), and fsyncs file name
// in the staging directory, creating a zero-byte file when name received no
// WriteSnapshotChunk calls.
func (p *PebbleColdIndex) FinalizeSnapshotFile(name string, expectedChecksum uint32) error {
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

	err := p.snap.FinalizeFile(name, expectedChecksum)
	if err != nil {
		switch {
		case errors.Is(err, pebblesnap.ErrClosed):
			return ErrColdIndexClosed
		case errors.Is(err, pebblesnap.ErrInstallNotActive):
			return ErrColdIndexInstallNotActive
		case errors.Is(err, pebblesnap.ErrInvalidArg):
			return fmt.Errorf("%w: %w", ErrColdIndexInvalidArg, err)
		}
	}
	return err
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

	if err := p.closeDBLocked(); err != nil {
		return err
	}
	if err := p.snap.CommitInstall(p.opts.Dir); err != nil {
		if errors.Is(err, pebblesnap.ErrClosed) {
			return ErrColdIndexClosed
		}
		if errors.Is(err, pebblesnap.ErrInstallNotActive) {
			return ErrColdIndexInstallNotActive
		}
		return err
	}
	// Clear installDir immediately after CommitInstall swaps the directory so a
	// subsequent AbortSnapshotInstall after a failed openDB never deletes it.
	p.installDir = ""

	newDB, maxEp, commEp, fmtVer, sealedEp, err := p.openDB(true)
	if err != nil {
		return err
	}

	p.db = newDB
	p.batch = newDB.NewBatch()
	p.maxWrittenEpoch = maxEp
	p.committedEpoch = commEp
	p.formatVersion = fmtVer
	p.scrubSealedEpoch = sealedEp
	p.resetEpochTrackingLocked(maxEp)
	p.maxWrittenEpochAtomic.Store(maxEp)
	p.writeSeq = 0
	p.flushedSeq = 0
	p.installing = false
	p.installDir = ""
	return nil
}

// ClearInstallBackgroundErrors clears latched background storage errors once
// snapshot install cut verification and install-marker removal both succeed.
func (p *PebbleColdIndex) ClearInstallBackgroundErrors() {
	p.lastCompactionErr.Store(nil)
	p.lastFlushErr.Store(nil)
	p.lastBgErr.Store(nil)
}

// AbortSnapshotInstall removes the staged install directory and exits install mode.
func (p *PebbleColdIndex) AbortSnapshotInstall() error {
	p.flushSem <- struct{}{}
	defer func() { <-p.flushSem }()

	p.mu.Lock()
	p.installing = false
	p.installDir = ""
	for p.activeInstallIO > 0 {
		p.ioCond.Wait()
	}
	p.mu.Unlock()

	return p.snap.AbortInstall()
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

// CompactionStats returns a snapshot of Pebble LSM compaction backlog and L0
// table metrics under p.mu.RLock, returning the zero value when closed or
// uninitialized.
func (p *PebbleColdIndex) CompactionStats() ColdIndexCompactionStats {
	if p == nil {
		return ColdIndexCompactionStats{}
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.closed || p.db == nil {
		return ColdIndexCompactionStats{}
	}
	m := p.db.Metrics()
	return ColdIndexCompactionStats{
		EstimatedDebtBytes: m.Compact.EstimatedDebt,
		InProgressBytes:    m.Compact.InProgressBytes,
		NumInProgress:      m.Compact.NumInProgress,
		L0Files:            m.Levels[0].TablesCount,
		L0Sublevels:        m.Levels[0].Sublevels,
		L0Bytes:            m.Levels[0].TablesSize,
	}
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
	if err := p.snap.Close(); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}
