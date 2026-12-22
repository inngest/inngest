// Package pebblepool provides workload-class-isolated Pebble DB pools for
// multi-partition statestore engines (KV and Queue).
//
// Each Pool owns 1..8 Pebble DB instances tuned for a single WorkloadClass
// (ClassKV or ClassQueue), multiplexing logical partitions inside a single
// physical keyspace separated by namespace byte, PartitionID, and monotonic
// incarnation.
package pebblepool

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/bloom"
	"github.com/cockroachdb/pebble/v2/sstable"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/pebblecompaction"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// WorkloadClass selects the Pebble tuning profile and key comparer for a Pool.
type WorkloadClass uint8

const (
	// ClassKV configures Pebble for KV workloads: DefaultComparer, Snappy
	// compression, 64 MiB memtables, and ValueSeparation for values >= 16 KiB.
	ClassKV WorkloadClass = 1
	// ClassQueue configures Pebble for Queue cold-index workloads: custom
	// prefix-bloom comparer, NoCompression across L0-L6, 4 MiB memtables,
	// aggressive L0 compaction concurrency, and ValueSeparation disabled.
	ClassQueue WorkloadClass = 2
)

// String returns a human-readable name for the WorkloadClass.
func (c WorkloadClass) String() string {
	switch c {
	case ClassKV:
		return "kv"
	case ClassQueue:
		return "queue"
	default:
		return fmt.Sprintf("unknown(%d)", uint8(c))
	}
}

// Valid reports whether c is a supported WorkloadClass.
func (c WorkloadClass) Valid() bool {
	return c == ClassKV || c == ClassQueue
}

const (
	// DefaultKVMemTableBytes is the default Pebble memtable size for ClassKV (64 MiB).
	DefaultKVMemTableBytes uint64 = 64 << 20
	// DefaultQueueMemTableBytes is the default Pebble memtable size for ClassQueue (4 MiB).
	DefaultQueueMemTableBytes uint64 = 4 << 20
	// DefaultTinyIngestMaxBytes is the maximum logical payload size (64 KiB)
	// imported via a single Pebble batch instead of building and ingesting an SST.
	DefaultTinyIngestMaxBytes int64 = 64 << 10
	// DefaultReclaimInterval is the default background physical reclamation period.
	DefaultReclaimInterval = 5 * time.Second

	// MinNumDBs and MaxNumDBs bound the number of Pebble DBs per Pool.
	// DefaultKVNumDBs and DefaultQueueNumDBs are the recommended multi-DB
	// fan-outs for ClassKV and ClassQueue pools to avoid single-DB
	// commitPipeline and L0 stalls under high concurrency.
	MinNumDBs          = 1
	MaxNumDBs          = 8
	DefaultKVNumDBs    = 4
	DefaultQueueNumDBs = 4

	dataBlockBytes  = 32 << 10
	indexBlockBytes = 256 << 10
	bloomBitsPerKey = 10

	// KVMemTableStopWritesThreshold is the Pebble MemTableStopWritesThreshold
	// used by ClassKV pool DBs (active + immutable memtables before write stall).
	KVMemTableStopWritesThreshold = 4
	kvL0StopWritesThreshold       = 24
	kvCompactionMinConcurrency    = 2
	kvCompactionMaxConcurrency    = 4
	kvValueSeparationMinBytes     = 16 << 10
	kvValueSeparationMaxDepth     = 10
	kvValueSeparationGarbageRatio = 0.20
	kvValueSeparationMinAge       = 5 * time.Minute

	queueL0CompactionThreshold     = 6
	queueL0CompactionFileThreshold = 64
	queueL0StopWritesThreshold     = 24
	queueLBaseMaxBytes             = 128 << 20
	queueTargetFileSizeBase        = 4 << 20
	queueL0CompactionConcurrency   = 6
	queueCompactionDebtConcurrency = 128 << 20

	// QueueComparerName is the Pebble comparer name persisted in ClassQueue DBs.
	// Bump the version suffix whenever QueueComparer.Split or ImmediateSuccessor
	// prefix rules change so Pebble rejects incompatible on-disk prefix Bloom
	// filters at open time instead of silently returning false negatives.
	QueueComparerName = "statestore.pebblepool.queue/v3"

	// Queue v2 logical key family bytes (disjoint from KV 0x00..0x0F,
	// Run 0x30..0x3F, Idem 0x40..0x41, Outbox 0x50..0x55, and legacy queue 'f'..'w').
	// 0x78 ('x') is also the pending-finalize family of the legacy queue; the two
	// engines never share a partition, and both use the same 17-byte inner prefix split.
	//   0x78 ('x'): Group index       [0x78][GroupID:16B][QueueID:8B BE][ItemKey:16B][EnqueueSeq:8B BE]
	//               Prefix split: DataPrefixLen + 1 + 16 = 34 B (family + GroupID Bloom).
	//   0x79 ('y'): Order index       [0x79][QueueID:8B BE][orderInt64(dueAt):8B][ItemKey:16B]
	//               Prefix split: DataPrefixLen + 1 + 8 = 26 B (family + QueueID Bloom).
	//   0x7A ('z'): Eligibility index [0x7A][orderInt64(dueAt):8B][QueueID:8B BE]
	//               Full-key split (range scan by dueAt).
	//   0x7B ('{'): Exact item index  [0x7B][ItemKey:16B][EnqueueSeq:8B BE]
	//               Prefix split: DataPrefixLen + 1 + 16 = 34 B (family + ItemKey Bloom).
	//   0x7C ('|'): Meta / segment manifest / tombstones
	//               Full-key split.
	QueueV2GroupFamily       byte = 0x78
	QueueV2OrderFamily       byte = 0x79
	QueueV2EligibilityFamily byte = 0x7A
	QueueV2ItemFamily        byte = 0x7B
	QueueV2MetaFamily        byte = 0x7C

	queueInnerPrefixLen          = 1 + 16      // 17 B: prefix byte + 16-byte hash/scope/group
	queueInnerSingletonPrefixLen = 1 + 16 + 16 // 33 B: 'l' + ScopeL4 + KeyHash
	queueV2OrderInnerPrefixLen   = 1 + 8       // 9 B: 0x79 + QueueID(8B BE)
	queueV2ItemInnerPrefixLen    = 1 + 16      // 17 B: 0x7B + ItemKey(16B)
	queueFullPrefixLen           = DataPrefixLen + queueInnerPrefixLen
	queueFullSingletonPrefixLen  = DataPrefixLen + queueInnerSingletonPrefixLen
	queueV2OrderFullPrefixLen    = DataPrefixLen + queueV2OrderInnerPrefixLen
	queueV2ItemFullPrefixLen     = DataPrefixLen + queueV2ItemInnerPrefixLen
)

// Sentinel errors returned by pebblepool.
var (
	ErrInvalidConfig       = errors.New("statestore/pebblepool: invalid config")
	ErrInvalidArg          = errors.New("statestore/pebblepool: invalid argument")
	ErrClosed              = errors.New("statestore/pebblepool: closed")
	ErrPartitionClosed     = ErrClosed
	ErrInvalidKey          = errors.New("statestore/pebblepool: invalid key")
	ErrInvalidIncarnation  = errors.New("statestore/pebblepool: invalid incarnation")
	ErrIncarnationExhaust  = errors.New("statestore/pebblepool: incarnation space exhausted")
	ErrIncarnationMismatch = errors.New("statestore/pebblepool: incarnation mismatch")
	ErrPartitionNotFound   = errors.New("statestore/pebblepool: partition not found")
	ErrPartitionExists     = errors.New("statestore/pebblepool: partition already exists")
	ErrPartitionFrozen     = errors.New("statestore/pebblepool: partition frozen")
	ErrPartitionDeleted    = errors.New("statestore/pebblepool: partition deleted")
	ErrStaleEpoch          = errors.New("statestore/pebblepool: stale ownership epoch")
	ErrCorruptMeta         = errors.New("statestore/pebblepool: corrupt metadata")
	ErrUnsortedKeys        = errors.New("statestore/pebblepool: import keys must be strictly ascending")
	ErrOutOfOrderKey       = errors.New("statestore/pebblepool: out-of-order key")
	ErrInvalidMeta         = errors.New("statestore/pebblepool: invalid metadata")
	ErrInvalidGroupBatch   = errors.New("statestore/pebblepool: invalid group batch")
	ErrPoolConfigMismatch  = errors.New("statestore/pebblepool: pool config mismatch with existing directory")
)

// PoolConfig configures a Pool of Pebble DBs for one WorkloadClass.
type PoolConfig struct {
	// Dir is the root directory for the pool's Pebble DBs (db-0, db-1, ...). Required.
	Dir string
	// FS is the Pebble VFS hosting Dir. Nil defaults to vfs.Default.
	FS vfs.FS
	// Class selects ClassKV or ClassQueue tuning and comparer. Required.
	Class WorkloadClass
	// NumDBs is the number of Pebble DB instances in this pool (1..8). Zero defaults to 1.
	NumDBs int
	// Cache is an optional caller-owned shared Pebble block cache. The caller
	// retains ownership and must Unref it after Pool.Close returns.
	Cache *pebble.Cache
	// Compactions is an optional node-wide compaction scheduler.
	Compactions *pebblecompaction.Scheduler
	// MemTableBytes overrides the per-DB memtable size. Zero uses the class
	// default (64 MiB for ClassKV, 4 MiB for ClassQueue).
	MemTableBytes uint64
	// TinyIngestMaxBytes sets the maximum total logical key+value bytes imported
	// via a single Pebble batch instead of SST ingestion. Zero defaults to 64 KiB.
	TinyIngestMaxBytes int64
	// ReclaimInterval controls how often background physical reclamation runs.
	// Zero defaults to DefaultReclaimInterval (5s).
	ReclaimInterval time.Duration
	// DisableAutoReclaim disables the background reclaim worker goroutine.
	// Callers can still run reclamation explicitly via RunReclaimOnce.
	DisableAutoReclaim bool
	// Logger is an optional structured logger (defaults to slog.Default()).
	Logger *slog.Logger
	// Clock abstracts wall/monotonic time (defaults to sys.NewRealClock()).
	Clock sys.Clock
}

func (cfg PoolConfig) validateAndNormalize() (PoolConfig, error) {
	if cfg.Dir == "" {
		return cfg, fmt.Errorf("%w: Dir is required", ErrInvalidConfig)
	}
	if !cfg.Class.Valid() {
		return cfg, fmt.Errorf("%w: unsupported workload class %d", ErrInvalidConfig, cfg.Class)
	}
	if cfg.NumDBs == 0 {
		cfg.NumDBs = MinNumDBs
	}
	if cfg.NumDBs < MinNumDBs || cfg.NumDBs > MaxNumDBs {
		return cfg, fmt.Errorf("%w: NumDBs %d out of range [%d, %d]", ErrInvalidConfig, cfg.NumDBs, MinNumDBs, MaxNumDBs)
	}
	if cfg.FS == nil {
		cfg.FS = vfs.Default
	}
	if cfg.MemTableBytes == 0 {
		switch cfg.Class {
		case ClassKV:
			cfg.MemTableBytes = DefaultKVMemTableBytes
		case ClassQueue:
			cfg.MemTableBytes = DefaultQueueMemTableBytes
		}
	}
	if cfg.TinyIngestMaxBytes < 0 {
		return cfg, fmt.Errorf("%w: TinyIngestMaxBytes must be >= 0", ErrInvalidConfig)
	}
	if cfg.TinyIngestMaxBytes == 0 {
		cfg.TinyIngestMaxBytes = DefaultTinyIngestMaxBytes
	}
	if cfg.ReclaimInterval <= 0 {
		cfg.ReclaimInterval = DefaultReclaimInterval
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Clock == nil {
		cfg.Clock = sys.NewRealClock()
	}
	return cfg, nil
}

func isQueuePrefixedKey(prefix byte) bool {
	switch prefix {
	case 'i', 'g', 'h', 'p', 'q', 's', 't', 'u', 'v', 'w', 'k', 'x':
		return true
	default:
		return false
	}
}

// QueueComparer is the Pebble comparer used by ClassQueue pools.
//
// For partition data keys ([0x03][partID:8][incarnation:8][logicalKey...]), it
// supports both legacy queue/engine coldIndexComparer prefixes and Queue v2
// prefixes, all offset by DataPrefixLen (17 bytes):
//   - 17 + 33 = 50 byte prefix Split for logical prefix 'l' (singleton lock)
//   - 17 + 17 = 34 byte prefix Split for Queue v2 Exact Item family 0x7B ('{', family + ItemKey(16B))
//   - 17 + 17 = 34 byte prefix Split for Queue v2 Group family 0x78 ('x', family + GroupID(16B)) and legacy prefixes 'i','g','h','p','q','s','t','u','v','w','k','x'
//   - 17 + 9 = 26 byte prefix Split for Queue v2 Order family 0x79 ('y', family + QueueID(8B BE))
//   - full-key Split (len(key)) for Queue v2 Eligibility (0x7A), Meta (0x7C),
//     all other data keys, and metadata namespaces
var QueueComparer = &pebble.Comparer{
	Name:                 QueueComparerName,
	Compare:              bytes.Compare,
	Equal:                bytes.Equal,
	ComparePointSuffixes: bytes.Compare,
	CompareRangeSuffixes: bytes.Compare,
	AbbreviatedKey:       pebble.DefaultComparer.AbbreviatedKey,
	Separator:            pebble.DefaultComparer.Separator,
	Successor:            pebble.DefaultComparer.Successor,
	FormatKey:            pebble.DefaultComparer.FormatKey,
	Split: func(key []byte) int {
		if len(key) > DataPrefixLen && key[0] == nsData {
			logicalPrefix := key[DataPrefixLen]
			if len(key) >= queueFullSingletonPrefixLen && logicalPrefix == 'l' {
				return queueFullSingletonPrefixLen
			}
			if len(key) >= queueV2ItemFullPrefixLen && logicalPrefix == QueueV2ItemFamily {
				return queueV2ItemFullPrefixLen
			}
			if len(key) >= queueFullPrefixLen && isQueuePrefixedKey(logicalPrefix) {
				return queueFullPrefixLen
			}
			if len(key) >= queueV2OrderFullPrefixLen && logicalPrefix == QueueV2OrderFamily {
				return queueV2OrderFullPrefixLen
			}
		}
		return len(key)
	},
	ImmediateSuccessor: func(dst, a []byte) []byte {
		if len(a) == queueFullSingletonPrefixLen && a[0] == nsData && a[DataPrefixLen] == 'l' {
			for i := queueFullSingletonPrefixLen - 1; i >= 0; i-- {
				if a[i] != 0xff {
					dst = append(dst, a[:i]...)
					return append(dst, a[i]+1)
				}
			}
		}
		if len(a) == queueV2ItemFullPrefixLen && a[0] == nsData && a[DataPrefixLen] == QueueV2ItemFamily {
			for i := queueV2ItemFullPrefixLen - 1; i >= 0; i-- {
				if a[i] != 0xff {
					dst = append(dst, a[:i]...)
					return append(dst, a[i]+1)
				}
			}
		}
		if len(a) == queueFullPrefixLen && a[0] == nsData && isQueuePrefixedKey(a[DataPrefixLen]) {
			for i := queueFullPrefixLen - 1; i >= 0; i-- {
				if a[i] != 0xff {
					dst = append(dst, a[:i]...)
					return append(dst, a[i]+1)
				}
			}
		}
		if len(a) == queueV2OrderFullPrefixLen && a[0] == nsData && a[DataPrefixLen] == QueueV2OrderFamily {
			for i := queueV2OrderFullPrefixLen - 1; i >= 0; i-- {
				if a[i] != 0xff {
					dst = append(dst, a[:i]...)
					return append(dst, a[i]+1)
				}
			}
		}
		return append(append(dst, a...), 0x00)
	},
}

// buildPebbleOptions constructs the Pebble v2.1.4 Options for a pool DB.
func buildPebbleOptions(cfg PoolConfig, listener *pebble.EventListener) *pebble.Options {
	filterPolicy := bloom.FilterPolicy(bloomBitsPerKey)
	po := &pebble.Options{
		FS:                         cfg.FS,
		Cache:                      cfg.Cache,
		DisableWAL:                 true,
		FormatMajorVersion:         pebble.FormatNewest,
		Logger:                     quietLogger{},
		MemTableSize:               cfg.MemTableBytes,
		CompactionConcurrencyRange: func() (int, int) { return 1, 2 },
		EventListener:              listener,
	}

	switch cfg.Class {
	case ClassKV:
		po.Comparer = pebble.DefaultComparer
		po.MemTableStopWritesThreshold = KVMemTableStopWritesThreshold
		po.L0StopWritesThreshold = kvL0StopWritesThreshold
		po.CompactionConcurrencyRange = func() (int, int) {
			return kvCompactionMinConcurrency, kvCompactionMaxConcurrency
		}
		snappyCompression := func() *sstable.CompressionProfile { return sstable.SnappyCompression }
		for i := range po.Levels {
			po.Levels[i].BlockSize = dataBlockBytes
			po.Levels[i].IndexBlockSize = indexBlockBytes
			po.Levels[i].FilterPolicy = filterPolicy
			po.Levels[i].Compression = snappyCompression
		}
		po.Experimental.ValueSeparationPolicy = func() pebble.ValueSeparationPolicy {
			return pebble.ValueSeparationPolicy{
				Enabled:               true,
				MinimumSize:           kvValueSeparationMinBytes,
				MaxBlobReferenceDepth: kvValueSeparationMaxDepth,
				RewriteMinimumAge:     kvValueSeparationMinAge,
				TargetGarbageRatio:    kvValueSeparationGarbageRatio,
			}
		}

	case ClassQueue:
		po.Comparer = QueueComparer
		po.L0CompactionThreshold = queueL0CompactionThreshold
		po.L0CompactionFileThreshold = queueL0CompactionFileThreshold
		po.L0StopWritesThreshold = queueL0StopWritesThreshold
		po.LBaseMaxBytes = queueLBaseMaxBytes
		po.TargetFileSizes[0] = queueTargetFileSizeBase
		po.Experimental.L0CompactionConcurrency = queueL0CompactionConcurrency
		po.Experimental.CompactionDebtConcurrency = queueCompactionDebtConcurrency
		noCompression := func() *sstable.CompressionProfile { return sstable.NoCompression }
		for i := range po.Levels {
			po.Levels[i].BlockSize = dataBlockBytes
			po.Levels[i].IndexBlockSize = indexBlockBytes
			po.Levels[i].FilterPolicy = filterPolicy
			po.Levels[i].Compression = noCompression
		}
		// ValueSeparation remains disabled for ClassQueue.
	}

	po.EnsureDefaults()
	return po
}

// quietLogger suppresses routine Pebble Info messages while forwarding errors
// and fatal messages to Pebble's default logger.
type quietLogger struct{}

func (quietLogger) Infof(string, ...any) {}

func (quietLogger) Errorf(format string, args ...any) {
	pebble.DefaultLogger.Errorf(format, args...)
}

func (quietLogger) Fatalf(format string, args ...any) {
	pebble.DefaultLogger.Fatalf(format, args...)
}
