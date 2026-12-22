package pebblepool

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

const (
	poolMetaFilename = "pool.meta"
	poolMetaMagic    = "PPL1"
	poolMetaLen      = 6 // "PPL1"(4) + class(1) + numDBs(1)

	eventLogInterval = 5 * time.Second
)

// HealthStats reports Pebble background error and write-stall counters for a
// DB or aggregated across a Pool.
type HealthStats struct {
	CompactionErrors   uint64
	FlushErrors        uint64
	OtherBgErrors      uint64
	WriteStallCount    uint64
	WriteStallActive   int32
	MemTableStallCount uint64
	MemTableStallUS    uint64
	L0StallCount       uint64
	L0StallUS          uint64
	LastBgErr          string
}

// CompactionStats reports Pebble LSM compaction backlog and L0 pressure.
type CompactionStats struct {
	EstimatedDebtBytes uint64
	InProgressBytes    int64
	NumInProgress      int64
	L0Files            int64
	L0Sublevels        int32
	L0Bytes            int64
}

// PartitionEntry pairs a PartitionID with its persisted PartitionMeta.
type PartitionEntry struct {
	GroupID     uint32
	PartitionID partition.PartitionID
	Meta        PartitionMeta
}

type incKey struct {
	partID partition.PartitionID
	inc    uint64
}

type inFlightFlush struct {
	done chan struct{}
	seq  uint64
	err  error
}

type bgError struct {
	err error
	seq uint64
}

type eventLogLimiter struct {
	lastNS     atomic.Int64
	suppressed atomic.Uint64
}

func (l *eventLogLimiter) allow(nowNS int64, interval time.Duration) (bool, uint64) {
	last := l.lastNS.Load()
	if last != 0 && nowNS-last < int64(interval) {
		l.suppressed.Add(1)
		return false, 0
	}
	if !l.lastNS.CompareAndSwap(last, nowNS) {
		l.suppressed.Add(1)
		return false, 0
	}
	return true, l.suppressed.Swap(0)
}

// Pool manages 1..8 Pebble DB instances tuned for a single WorkloadClass.
type Pool struct {
	cfg PoolConfig
	dbs []*DB

	closeMu lockrank.Mutex[lockrank.PebblePoolClose]
	closed  bool
}

// Open opens or creates a Pool at cfg.Dir with cfg.NumDBs Pebble DB instances.
// If opening any DB fails, all previously opened DBs are closed before
// returning so no caller-owned Cache references or file locks leak.
func Open(cfg PoolConfig) (*Pool, error) {
	cfg, err := cfg.validateAndNormalize()
	if err != nil {
		return nil, err
	}

	if err := mkdirAllSyncedVFS(cfg.FS, cfg.Dir); err != nil {
		return nil, fmt.Errorf("statestore/pebblepool: mkdir %s: %w", cfg.Dir, err)
	}
	if err := ensureOrValidatePoolMeta(cfg.FS, cfg.Dir, cfg.Class, cfg.NumDBs); err != nil {
		return nil, err
	}

	dbs := make([]*DB, 0, cfg.NumDBs)
	for i := range cfg.NumDBs {
		subDir := cfg.FS.PathJoin(cfg.Dir, fmt.Sprintf("db-%d", i))
		db, err := openDB(cfg, subDir, i)
		if err != nil {
			for _, opened := range dbs {
				_ = opened.Close()
			}
			return nil, err
		}
		dbs = append(dbs, db)
	}
	if err := syncDir(cfg.FS, cfg.Dir); err != nil {
		for _, opened := range dbs {
			_ = opened.Close()
		}
		return nil, fmt.Errorf("statestore/pebblepool: sync dir %s: %w", cfg.Dir, err)
	}

	return &Pool{
		cfg: cfg,
		dbs: dbs,
	}, nil
}

func ensureOrValidatePoolMeta(fs vfs.FS, dir string, class WorkloadClass, numDBs int) error {
	path := fs.PathJoin(dir, poolMetaFilename)
	f, err := fs.Open(path)
	if err == nil {
		var buf [poolMetaLen]byte
		_, rerr := io.ReadFull(f, buf[:])
		cerr := f.Close()
		if rerr != nil {
			return fmt.Errorf("%w: read %s: %v", ErrCorruptMeta, path, rerr)
		}
		if cerr != nil {
			return fmt.Errorf("statestore/pebblepool: close %s: %w", path, cerr)
		}
		if string(buf[0:4]) != poolMetaMagic {
			return fmt.Errorf("%w: invalid pool meta magic in %s", ErrCorruptMeta, path)
		}
		gotClass := WorkloadClass(buf[4])
		gotNumDBs := int(buf[5])
		if gotClass != class || gotNumDBs != numDBs {
			return fmt.Errorf("%w: existing=(class=%s, numDBs=%d) requested=(class=%s, numDBs=%d)",
				ErrPoolConfigMismatch, gotClass, gotNumDBs, class, numDBs)
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("statestore/pebblepool: open %s: %w", path, err)
	}

	var buf [poolMetaLen]byte
	copy(buf[0:4], poolMetaMagic)
	buf[4] = byte(class)
	buf[5] = byte(numDBs)

	tmpPath := fs.PathJoin(dir, poolMetaFilename+".tmp")
	wf, err := fs.Create(tmpPath, vfs.WriteCategoryUnspecified)
	if err != nil {
		return fmt.Errorf("statestore/pebblepool: create %s: %w", tmpPath, err)
	}
	if _, err := wf.Write(buf[:]); err != nil {
		_ = wf.Close()
		_ = fs.Remove(tmpPath)
		return fmt.Errorf("statestore/pebblepool: write %s: %w", tmpPath, err)
	}
	if err := wf.Sync(); err != nil {
		_ = wf.Close()
		_ = fs.Remove(tmpPath)
		return fmt.Errorf("statestore/pebblepool: sync %s: %w", tmpPath, err)
	}
	if err := wf.Close(); err != nil {
		_ = fs.Remove(tmpPath)
		return fmt.Errorf("statestore/pebblepool: close %s: %w", tmpPath, err)
	}
	if err := fs.Rename(tmpPath, path); err != nil {
		_ = fs.Remove(tmpPath)
		return fmt.Errorf("statestore/pebblepool: rename %s: %w", path, err)
	}
	return syncDir(fs, dir)
}

func mkdirAllSyncedVFS(fs vfs.FS, dir string) error {
	// Count missing ancestor directories so we sync every newly created
	// directory entry in its parent up to the first existing ancestor.
	missing := 0
	for d := dir; ; {
		_, err := fs.Stat(d)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		missing++
		parent := fs.PathDir(d)
		if parent == d {
			break
		}
		d = parent
	}
	if err := fs.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := syncDir(fs, dir); err != nil {
		return err
	}
	for d, i := dir, 0; i < max(missing, 1); i++ {
		parent := fs.PathDir(d)
		if parent == d {
			break
		}
		if err := syncDir(fs, parent); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		d = parent
	}
	return nil
}

func syncDir(fs vfs.FS, dir string) error {
	d, err := fs.OpenDir(dir)
	if err != nil {
		return err
	}
	serr := d.Sync()
	cerr := d.Close()
	if serr != nil {
		return serr
	}
	return cerr
}

// Class returns the pool's WorkloadClass.
func (p *Pool) Class() WorkloadClass { return p.cfg.Class }

// NumDBs returns the number of Pebble DB instances in this pool.
func (p *Pool) NumDBs() int { return len(p.dbs) }

// DBForGroup deterministically routes groupID to one of the pool's DBs.
func (p *Pool) DBForGroup(groupID uint32) *DB {
	return p.dbs[uint64(groupID)%uint64(len(p.dbs))]
}

// DBs returns a slice copy of all DB instances owned by this pool.
func (p *Pool) DBs() []*DB {
	out := make([]*DB, len(p.dbs))
	copy(out, p.dbs)
	return out
}

// CreatePartition creates a new partition in the DB mapped to groupID.
func (p *Pool) CreatePartition(ctx context.Context, groupID uint32, partID partition.PartitionID, epoch uint64) (*PartitionHandle, error) {
	return p.DBForGroup(groupID).CreatePartition(ctx, groupID, partID, epoch)
}

// OpenPartition opens an existing active/frozen partition in the DB mapped to groupID.
func (p *Pool) OpenPartition(groupID uint32, partID partition.PartitionID) (*PartitionHandle, error) {
	return p.DBForGroup(groupID).OpenPartition(groupID, partID)
}

// OpenOrCreatePartition opens an existing partition or creates a new one in the DB mapped to groupID.
func (p *Pool) OpenOrCreatePartition(ctx context.Context, groupID uint32, partID partition.PartitionID, epoch uint64) (*PartitionHandle, error) {
	return p.DBForGroup(groupID).OpenOrCreatePartition(ctx, groupID, partID, epoch)
}

// HealthStats aggregates health counters across all DBs in the pool.
func (p *Pool) HealthStats() HealthStats {
	var agg HealthStats
	for _, db := range p.dbs {
		s := db.HealthStats()
		agg.CompactionErrors += s.CompactionErrors
		agg.FlushErrors += s.FlushErrors
		agg.OtherBgErrors += s.OtherBgErrors
		agg.WriteStallCount += s.WriteStallCount
		agg.WriteStallActive += s.WriteStallActive
		agg.MemTableStallCount += s.MemTableStallCount
		agg.MemTableStallUS += s.MemTableStallUS
		agg.L0StallCount += s.L0StallCount
		agg.L0StallUS += s.L0StallUS
		if s.LastBgErr != "" {
			agg.LastBgErr = s.LastBgErr
		}
	}
	return agg
}

// CompactionStats aggregates LSM compaction metrics across all DBs in the pool.
func (p *Pool) CompactionStats() CompactionStats {
	var agg CompactionStats
	for _, db := range p.dbs {
		s := db.CompactionStats()
		agg.EstimatedDebtBytes += s.EstimatedDebtBytes
		agg.InProgressBytes += s.InProgressBytes
		agg.NumInProgress += s.NumInProgress
		agg.L0Files += s.L0Files
		if s.L0Sublevels > agg.L0Sublevels {
			agg.L0Sublevels = s.L0Sublevels
		}
		agg.L0Bytes += s.L0Bytes
	}
	return agg
}

// ReclaimMetrics aggregates logical hide and physical reclaim metrics across all DBs.
func (p *Pool) ReclaimMetrics() ReclaimMetrics {
	var agg ReclaimMetrics
	for _, db := range p.dbs {
		m := db.ReclaimMetrics()
		agg.LogicalHides += m.LogicalHides
		agg.PhysicalReclaims += m.PhysicalReclaims
		agg.PendingReclaims += m.PendingReclaims
		if m.LastLogicalHideNS > agg.LastLogicalHideNS {
			agg.LastLogicalHideNS = m.LastLogicalHideNS
		}
		if m.LastPhysicalReclaimNS > agg.LastPhysicalReclaimNS {
			agg.LastPhysicalReclaimNS = m.LastPhysicalReclaimNS
		}
	}
	return agg
}

// RunReclaimOnce runs one physical reclamation pass on every DB in the pool.
func (p *Pool) RunReclaimOnce(ctx context.Context, compact bool) (ReclaimStats, error) {
	var total ReclaimStats
	for _, db := range p.dbs {
		st, err := db.RunReclaimOnce(ctx, compact)
		total.Scanned += st.Scanned
		total.Reclaimed += st.Reclaimed
		total.SkippedPinned += st.SkippedPinned
		total.SkippedActive += st.SkippedActive
		total.Compacted += st.Compacted
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

// Close closes all DB instances in the pool. It does not implicitly flush
// uncommitted memtable writes; callers flush explicitly before shutdown.
func (p *Pool) Close() error {
	p.closeMu.Lock()
	if p.closed {
		p.closeMu.Unlock()
		return nil
	}
	p.closed = true
	p.closeMu.Unlock()

	var firstErr error
	for _, db := range p.dbs {
		if err := db.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// DB represents one Pebble instance inside a Pool.
//
// Lock hierarchy (strict DAG enforced by internal/lockrank, never invert):
//
//	PartitionImporter.mu (PebblePoolImport) -> DB.incMu (PebblePoolInc), DB.flushMu (PebblePoolFlush)
//	DB.reclaimMu (PebblePoolReclaim) -> DB.incMu (PebblePoolInc), DB.flushMu (PebblePoolFlush)
//	PartitionHandle.applyMu (PebblePoolApply) -> DB.incMu (PebblePoolInc) -> groupLSNState.mu (PebblePoolGroupLSN) -> PartitionHandle.stateMu (PebblePoolState)
//	PartitionHandle.applyMu (PebblePoolApply) -> DB.flushMu (PebblePoolFlush)
//	DB.groupLSNMu (PebblePoolGroupLSN, released before acquiring groupLSNState.mu)
//	DB.bgJobMu (PebblePoolBGJob, strict leaf)
type DB struct {
	pebble *pebble.DB
	opts   *pebble.Options // normalized clone used for MakeWriterOptions
	fs     vfs.FS
	dir    string
	class  WorkloadClass
	index  int

	tinyIngestMaxBytes int64
	reclaimInterval    time.Duration
	logger             *slog.Logger
	clock              sys.Clock

	// Monotonic DB-wide write/flush sequence numbers for coalesced flushing.
	// writeSeq is incremented strictly AFTER pebble.Apply / pebble.DeleteRange returns.
	writeSeq   atomic.Uint64
	flushedSeq atomic.Uint64
	flushCalls atomic.Uint64

	// Lock-free in-flight DB operation tracking against Close.
	// Bit 63 (opClosingBit) is set once by Close(); bits 0..62 count active ops.
	// When closing is set and the active count drops to 0, opsDrained is closed.
	opState    atomic.Uint64
	opsDrained chan struct{}

	// flushMu guards isClosed, activeFlush, and flushWG.Add(1) synchronization with Close.
	flushMu          lockrank.Mutex[lockrank.PebblePoolFlush]
	activeFlush      *inFlightFlush
	isClosed         bool
	closed           chan struct{}
	flushWG          sync.WaitGroup
	pendingFlushDone <-chan struct{}
	pendingFlushSeq  uint64

	memStopWritesBytes    uint64
	l0StopWritesThreshold int32

	// Write stall and background error tracking via Pebble EventListener.
	writeStallActive   atomic.Int32
	writeStallCount    atomic.Uint64
	stallWake          chan struct{}
	memTableStallCount atomic.Uint64
	memTableStallNS    atomic.Uint64
	l0StallCount       atomic.Uint64
	l0StallNS          atomic.Uint64

	compactionErrors atomic.Uint64
	flushErrors      atomic.Uint64
	otherBgErrors    atomic.Uint64
	lastBgErrMsg     atomic.Pointer[string]
	compactionErrLog eventLogLimiter
	flushErrLog      eventLogLimiter
	otherBgErrLog    eventLogLimiter
	writeStallLog    eventLogLimiter

	bgErr                  chan error
	lastFlushErr           atomic.Pointer[bgError]
	lastCompactionErr      atomic.Pointer[bgError]
	lastOtherBgErr         atomic.Pointer[bgError]
	bgJobMu                lockrank.Mutex[lockrank.PebblePoolBGJob]
	bgErrSeq               uint64
	compactSeq             map[int]uint64
	flushSeq               map[int]uint64
	pendingCategorizedErrs []error

	// incMu serializes monotonic nextIncarnation allocation, handle registry
	// mutations, incPinCounters creation/cleanup, partition creation/opening,
	// hide/replacement invalidation, and counter/activation batch applies (write
	// lock), while allowing concurrent sibling PartitionHandle.Apply /
	// ApplyGroupBatch calls (read lock). Hot-path reads take ZERO DB-wide locks
	// because each PartitionHandle caches a direct *atomic.Int64 pin pointer.
	incMu           lockrank.RWMutex[lockrank.PebblePoolInc]
	nextIncarnation uint64
	handles         map[incKey]map[*PartitionHandle]struct{}
	incStates       map[incKey]*partitionIncState
	incPinCounters  map[incKey]*atomic.Int64
	createdWriteSeq map[incKey]uint64

	// groupLSNMu guards groupLSNCache map lookups/creation. Each entry owns its
	// own per-group mu serializing [0x00][groupID] Pebble writes with its atomic
	// lsn cache so concurrent Apply / ApplyGroupBatch / SetGroupAppliedLSN can
	// never regress Pebble or desync the cache.
	groupLSNMu    lockrank.RWMutex[lockrank.PebblePoolGroupLSN]
	groupLSNCache map[uint32]*groupLSNState

	// Background and explicit reclamation state + metrics.
	reclaimMu             lockrank.Mutex[lockrank.PebblePoolReclaim]
	reclaimCancel         context.CancelFunc
	reclaimWG             sync.WaitGroup
	logicalHides          atomic.Uint64
	physicalReclaims      atomic.Uint64
	pendingReclaims       atomic.Int64
	lastLogicalHideNS     atomic.Int64
	lastPhysicalReclaimNS atomic.Int64

	// Monotonic sequence for unique active-partition ingest temp SST filenames.
	ingestSeq atomic.Uint64

	// Optional test-only hook invoked after DB.Ingest and before the activation batch.
	onAfterIngestBeforeActivate func() error
}

type groupLSNState struct {
	mu  lockrank.Mutex[lockrank.PebblePoolGroupLSN]
	lsn atomic.Uint64
}

const (
	opClosingBit uint64 = 1 << 63
	opCountMask  uint64 = opClosingBit - 1
)

func openDB(cfg PoolConfig, dir string, index int) (*DB, error) {
	d := &DB{
		fs:                 cfg.FS,
		dir:                dir,
		class:              cfg.Class,
		index:              index,
		tinyIngestMaxBytes: cfg.TinyIngestMaxBytes,
		reclaimInterval:    cfg.ReclaimInterval,
		logger:             cfg.Logger,
		clock:              cfg.Clock,
		opsDrained:         make(chan struct{}),
		closed:             make(chan struct{}),
		stallWake:          make(chan struct{}, 1),
		bgErr:              make(chan error, 1),
		compactSeq:         make(map[int]uint64),
		flushSeq:           make(map[int]uint64),
		handles:            make(map[incKey]map[*PartitionHandle]struct{}),
		incStates:          make(map[incKey]*partitionIncState),
		incPinCounters:     make(map[incKey]*atomic.Int64),
		createdWriteSeq:    make(map[incKey]uint64),
		groupLSNCache:      make(map[uint32]*groupLSNState),
	}

	listener := &pebble.EventListener{
		BackgroundError: func(err error) {
			d.onBackgroundError(err)
		},
		CompactionBegin: func(info pebble.CompactionInfo) {
			d.bgJobMu.Lock()
			d.compactSeq[info.JobID] = d.bgErrSeq
			d.bgJobMu.Unlock()
		},
		CompactionEnd: func(info pebble.CompactionInfo) {
			d.onCompactionEnd(info)
		},
		FlushBegin: func(info pebble.FlushInfo) {
			d.bgJobMu.Lock()
			d.flushSeq[info.JobID] = d.bgErrSeq
			d.bgJobMu.Unlock()
		},
		FlushEnd: func(info pebble.FlushInfo) {
			d.onFlushEnd(info)
		},
		WriteStallBegin: func(info pebble.WriteStallBeginInfo) {
			d.onWriteStallBegin(info)
		},
		WriteStallEnd: func() {
			d.onWriteStallEnd()
		},
	}

	po := buildPebbleOptions(cfg, listener)
	d.memStopWritesBytes = uint64(po.MemTableStopWritesThreshold) * po.MemTableSize
	d.l0StopWritesThreshold = int32(po.L0StopWritesThreshold)
	d.opts = po.Clone()

	pdb, err := cfg.Compactions.Open(dir, po)
	if err != nil {
		return nil, fmt.Errorf("statestore/pebblepool: open %s: %w", dir, err)
	}
	d.pebble = pdb

	// Clean up any leftover temp SST staging directory from a prior crash.
	_ = d.fs.RemoveAll(d.ingestTmpDir())

	nextInc, pendingCount, err := d.recoverIncarnationFloorAndPending()
	if err != nil {
		_ = pdb.Close()
		return nil, fmt.Errorf("statestore/pebblepool: recover %s: %w", dir, err)
	}
	d.nextIncarnation = nextInc
	d.pendingReclaims.Store(pendingCount)

	if !cfg.DisableAutoReclaim {
		rctx, cancel := context.WithCancel(context.Background())
		d.reclaimCancel = cancel
		d.reclaimWG.Add(1)
		go d.reclaimLoop(rctx)
	}

	return d, nil
}

// recoverIncarnationFloorAndPending reads [0x04] and scans [0x01], [0x02], and
// distinct (partID, inc) prefixes in [0x03] (via O(1) SeekGE jumps per
// incarnation) to guarantee the monotonic incarnation allocator starts strictly
// above every persisted incarnation, initializes pendingReclaims accurately,
// and enqueues any orphaned [0x03] incarnations into [0x02] for safe reclaim.
func (d *DB) recoverIncarnationFloorAndPending() (uint64, int64, error) {
	var (
		maxInc     uint64
		counterInc uint64
		hasCounter bool
	)
	v, closer, err := d.pebble.Get(counterKey)
	if err == nil {
		c, derr := decodeCounterVal(v)
		cerr := closer.Close()
		if derr != nil {
			return 0, 0, derr
		}
		if cerr != nil {
			return 0, 0, cerr
		}
		maxInc = c
		counterInc = c
		hasCounter = true
	} else if !errors.Is(err, pebble.ErrNotFound) {
		return 0, 0, err
	}

	// Scan [0x01] partition metadata to ensure floor >= all persisted incarnations
	// and collect all live (non-deleted) incarnations.
	activeSet := make(map[incKey]struct{})
	it, err := d.pebble.NewIter(&pebble.IterOptions{
		LowerBound: partMetaLower,
		UpperBound: partMetaUpper,
	})
	if err != nil {
		return 0, 0, err
	}
	for ok := it.First(); ok; ok = it.Next() {
		_, pid, kerr := DecodePartMetaKey(it.Key())
		if kerr != nil {
			_ = it.Close()
			return 0, 0, kerr
		}
		mv, verr := it.ValueAndErr()
		if verr != nil {
			_ = it.Close()
			return 0, 0, verr
		}
		meta, derr := DecodePartMeta(mv)
		if derr != nil {
			_ = it.Close()
			return 0, 0, derr
		}
		if meta.Incarnation > maxInc {
			maxInc = meta.Incarnation
		}
		if meta.State != StateDeleted {
			activeSet[incKey{partID: pid, inc: meta.Incarnation}] = struct{}{}
		}
	}
	if ierr := it.Error(); ierr != nil {
		_ = it.Close()
		return 0, 0, ierr
	}
	if err := it.Close(); err != nil {
		return 0, 0, err
	}

	// Scan [0x02] reclaim_queue to count pending reclaims and protect floor.
	var pending int64
	reclaimSet := make(map[incKey]struct{})
	rit, err := d.pebble.NewIter(&pebble.IterOptions{
		LowerBound: reclaimLowerBound,
		UpperBound: reclaimUpperBound,
	})
	if err != nil {
		return 0, 0, err
	}
	for ok := rit.First(); ok; ok = rit.Next() {
		pid, inc, derr := DecodeReclaimKey(rit.Key())
		if derr != nil {
			_ = rit.Close()
			return 0, 0, derr
		}
		if inc > maxInc {
			maxInc = inc
		}
		reclaimSet[incKey{partID: pid, inc: inc}] = struct{}{}
		pending++
	}
	if ierr := rit.Error(); ierr != nil {
		_ = rit.Close()
		return 0, 0, ierr
	}
	if err := rit.Close(); err != nil {
		return 0, 0, err
	}

	// Defense-in-depth: jump across distinct (partID, inc) prefixes in [0x03]
	// using O(1) SeekGE per incarnation so any orphaned L6 SST data from a
	// legacy DB or crash raises nextIncarnation above inc and is scheduled in
	// [0x02] for physical reclamation.
	dataLower := []byte{nsData}
	dataUpper := []byte{nsData + 1}
	dit, err := d.pebble.NewIter(&pebble.IterOptions{
		LowerBound: dataLower,
		UpperBound: dataUpper,
	})
	if err != nil {
		return 0, 0, err
	}
	var orphans []incKey
	var nextSeek [DataPrefixLen]byte
	for ok := dit.First(); ok; {
		k := dit.Key()
		if len(k) < DataPrefixLen || k[0] != nsData {
			_ = dit.Close()
			return 0, 0, fmt.Errorf("%w: invalid data key length %d", ErrInvalidKey, len(k))
		}
		pid := partition.PartitionID(binary.BigEndian.Uint64(k[1:9]))
		inc := binary.BigEndian.Uint64(k[9:17])
		if inc > maxInc {
			maxInc = inc
		}
		if pid.Valid() && ValidIncarnation(inc) {
			ik := incKey{partID: pid, inc: inc}
			if _, active := activeSet[ik]; !active {
				if _, queued := reclaimSet[ik]; !queued {
					reclaimSet[ik] = struct{}{}
					orphans = append(orphans, ik)
				}
			}
		}
		nextSeek[0] = nsData
		if inc < math.MaxUint64 {
			binary.BigEndian.PutUint64(nextSeek[1:9], uint64(pid))
			binary.BigEndian.PutUint64(nextSeek[9:17], inc+1)
			ok = dit.SeekGE(nextSeek[:])
		} else if uint64(pid) < math.MaxUint64 {
			binary.BigEndian.PutUint64(nextSeek[1:9], uint64(pid)+1)
			binary.BigEndian.PutUint64(nextSeek[9:17], 0)
			ok = dit.SeekGE(nextSeek[:])
		} else {
			break
		}
	}
	if ierr := dit.Error(); ierr != nil {
		_ = dit.Close()
		return 0, 0, ierr
	}
	if err := dit.Close(); err != nil {
		return 0, 0, err
	}

	if len(orphans) > 0 || (maxInc > 0 && (!hasCounter || maxInc > counterInc)) {
		b := d.pebble.NewBatch()
		var cBuf [counterValLen]byte
		if maxInc > 0 {
			if err := b.Set(counterKey, encodeCounterVal(&cBuf, maxInc), nil); err != nil {
				_ = b.Close()
				return 0, 0, err
			}
		}
		var rkBuf [ReclaimKeyLen]byte
		var rvBuf [reclaimValLen]byte
		nowNS := d.clock.Now().UnixNano()
		for _, ik := range orphans {
			rk, rerr := EncodeReclaimKey(&rkBuf, ik.partID, ik.inc)
			if rerr != nil {
				_ = b.Close()
				return 0, 0, rerr
			}
			if err := b.Set(rk, encodeReclaimVal(&rvBuf, ReclaimReasonRetired, nowNS), nil); err != nil {
				_ = b.Close()
				return 0, 0, err
			}
		}
		applyErr := d.pebble.Apply(b, pebble.NoSync)
		_ = b.Close()
		if applyErr != nil {
			return 0, 0, applyErr
		}
		if err := d.pebble.Flush(); err != nil {
			return 0, 0, err
		}
		pending += int64(len(orphans))
	}

	return maxInc, pending, nil
}

// Class returns the DB's WorkloadClass.
func (d *DB) Class() WorkloadClass { return d.class }

// Index returns the DB's 0-based index within its Pool.
func (d *DB) Index() int { return d.index }

// Dir returns the DB directory path.
func (d *DB) Dir() string { return d.dir }

// NextIncarnation returns the highest incarnation number allocated so far.
func (d *DB) NextIncarnation() uint64 {
	d.incMu.RLock()
	defer d.incMu.RUnlock()
	return d.nextIncarnation
}

// pruneCreatedWriteSeqLocked deletes createdWriteSeq entries that have already
// been flushed to disk so the map stays bounded. Caller holds d.incMu.Lock().
func (d *DB) pruneCreatedWriteSeqLocked() {
	if len(d.createdWriteSeq) == 0 {
		return
	}
	flushed := d.flushedSeq.Load()
	for k, seq := range d.createdWriteSeq {
		if seq <= flushed {
			delete(d.createdWriteSeq, k)
		}
	}
}

// openHandleLocked creates a PartitionHandle backed by the canonical shared
// *partitionIncState for (partID, meta.Incarnation) and registers it in
// d.handles. Caller MUST hold d.incMu.Lock().
func (d *DB) openHandleLocked(groupID uint32, partID partition.PartitionID, meta PartitionMeta, createdWriteSeq uint64) (*PartitionHandle, error) {
	d.pruneCreatedWriteSeqLocked()
	k := incKey{partID: partID, inc: meta.Incarnation}
	if createdWriteSeq > 0 {
		d.createdWriteSeq[k] = createdWriteSeq
	} else if seq := d.createdWriteSeq[k]; seq > 0 {
		createdWriteSeq = seq
	}

	st := d.incStates[k]
	if st == nil {
		var err error
		st, err = newPartitionIncState(partID, meta, d.getOrCreateIncPinLocked(partID, meta.Incarnation), createdWriteSeq)
		if err != nil {
			return nil, err
		}
		d.incStates[k] = st
	} else if createdWriteSeq > st.createdWriteSeq {
		st.stateMu.Lock()
		if createdWriteSeq > st.createdWriteSeq {
			st.createdWriteSeq = createdWriteSeq
		}
		st.stateMu.Unlock()
	}

	h := &PartitionHandle{
		db:      d,
		groupID: groupID,
		partID:  partID,
		batch:   d.pebble.NewBatch(),
		shared:  st,
	}
	set := d.handles[k]
	if set == nil {
		set = make(map[*PartitionHandle]struct{}, 1)
		d.handles[k] = set
	}
	set[h] = struct{}{}
	return h, nil
}

// unregisterHandleLocked removes h from d.handles under d.incMu.Lock(). When no
// handles remain for the incarnation, its incStates entry is dropped; if the
// incarnation was already hidden and no active pins remain, its incPinCounters
// entry is also reclaimed to prevent map leaks when RunReclaimOnce finishes
// before Handle.Close().
func (d *DB) unregisterHandleLocked(h *PartitionHandle, wasHidden bool) {
	k := incKey{partID: h.partID, inc: h.shared.incarnation}
	if set := d.handles[k]; set != nil {
		delete(set, h)
		if len(set) == 0 {
			delete(d.handles, k)
			delete(d.incStates, k)
		}
	}
	if wasHidden && len(d.handles[k]) == 0 {
		if c := d.incPinCounters[k]; c != nil && c.Load() == 0 {
			delete(d.incPinCounters, k)
		}
	}
	d.pruneCreatedWriteSeqLocked()
}

// hideIncStateLocked marks the shared incarnation state for (partID, inc) as
// hidden under its stateMu and returns it if its hidden bit transitioned from
// false -> true so callers can roll back on apply error.
// Must be called with d.incMu.Lock() held.
func (d *DB) hideIncStateLocked(partID partition.PartitionID, inc uint64) *partitionIncState {
	st := d.incStates[incKey{partID: partID, inc: inc}]
	if st == nil {
		return nil
	}
	st.stateMu.Lock()
	transitioned := !st.hidden
	if transitioned {
		st.hidden = true
	}
	st.stateMu.Unlock()
	if !transitioned {
		return nil
	}
	return st
}

// restoreHiddenIncStateLocked clears the hidden bit on a partitionIncState
// returned by hideIncStateLocked when an apply fails. Caller holds d.incMu.Lock().
func restoreHiddenIncStateLocked(st *partitionIncState) {
	if st == nil {
		return
	}
	st.stateMu.Lock()
	st.hidden = false
	st.stateMu.Unlock()
}

// acquireOp registers an in-flight DB operation against Close using a lock-free
// atomic refcount (bit 63 = closing, bits 0..62 = active op count).
func (d *DB) acquireOp() error {
	for {
		cur := d.opState.Load()
		if cur&opClosingBit != 0 {
			return ErrClosed
		}
		if d.opState.CompareAndSwap(cur, cur+1) {
			return nil
		}
	}
}

func (d *DB) releaseOp() {
	if d.opState.Add(^uint64(0)) == opClosingBit {
		close(d.opsDrained)
	}
}

// getOrCreateIncPinLocked returns the shared per-incarnation atomic pin counter
// for (partID, inc). Caller MUST hold d.incMu.Lock().
func (d *DB) getOrCreateIncPinLocked(partID partition.PartitionID, inc uint64) *atomic.Int64 {
	k := incKey{partID: partID, inc: inc}
	c := d.incPinCounters[k]
	if c == nil {
		c = new(atomic.Int64)
		d.incPinCounters[k] = c
	}
	return c
}

func (d *DB) isPinned(partID partition.PartitionID, inc uint64) bool {
	d.incMu.RLock()
	c := d.incPinCounters[incKey{partID: partID, inc: inc}]
	d.incMu.RUnlock()
	return c != nil && c.Load() > 0
}

// cleanupReclaimedPins removes incPinCounters entries for reclaimed incarnations
// that have zero active pins and zero registered handles so long-lived DBs never
// accumulate map entries across millions of reclaims.
func (d *DB) cleanupReclaimedPins(keys []incKey) {
	if len(keys) == 0 {
		return
	}
	d.incMu.Lock()
	for _, k := range keys {
		delete(d.createdWriteSeq, k)
		if len(d.handles[k]) == 0 {
			if c := d.incPinCounters[k]; c != nil && c.Load() == 0 {
				delete(d.incPinCounters, k)
			}
		}
	}
	d.pruneCreatedWriteSeqLocked()
	d.incMu.Unlock()
}

// PinnedCount returns the total number of active incarnation pins (snapshots,
// iterators, point reads, and in-flight imports). Useful for leak assertions.
func (d *DB) PinnedCount() int64 {
	d.incMu.RLock()
	defer d.incMu.RUnlock()
	var total int64
	for _, c := range d.incPinCounters {
		total += c.Load()
	}
	return total
}

func advanceAtomicMax(dst *atomic.Uint64, val uint64) {
	for {
		cur := dst.Load()
		if val <= cur || dst.CompareAndSwap(cur, val) {
			return
		}
	}
}

func (d *DB) groupLSNEntry(groupID uint32) (*groupLSNState, error) {
	d.groupLSNMu.RLock()
	entry := d.groupLSNCache[groupID]
	d.groupLSNMu.RUnlock()
	if entry != nil {
		return entry, nil
	}

	d.groupLSNMu.Lock()
	defer d.groupLSNMu.Unlock()
	if entry = d.groupLSNCache[groupID]; entry != nil {
		return entry, nil
	}

	var seeded uint64
	var kBuf [GroupMetaKeyLen]byte
	v, closer, err := d.pebble.Get(EncodeGroupMetaKey(&kBuf, groupID))
	if err == nil {
		gm, derr := DecodeGroupMeta(v)
		cerr := closer.Close()
		if derr != nil {
			return nil, derr
		}
		if cerr != nil {
			return nil, cerr
		}
		seeded = gm.AppliedGroupLSN
	} else if !errors.Is(err, pebble.ErrNotFound) {
		return nil, err
	}

	entry = &groupLSNState{}
	entry.lsn.Store(seeded)
	d.groupLSNCache[groupID] = entry
	return entry, nil
}

// CachedGroupAppliedLSN returns the cached [0x00][groupID] AppliedGroupLSN for
// groupID, seeding lazily once from Pebble on first access. Subsequent calls
// perform zero Pebble reads.
func (d *DB) CachedGroupAppliedLSN(groupID uint32) (uint64, error) {
	if err := d.acquireOp(); err != nil {
		return 0, err
	}
	defer d.releaseOp()

	entry, err := d.groupLSNEntry(groupID)
	if err != nil {
		return 0, err
	}
	return entry.lsn.Load(), nil
}

// applyBatch commits b to Pebble (NoSync) and advances writeSeq strictly AFTER
// pebble.Apply returns so FlushContext never skips a committed batch.
func (d *DB) applyBatch(b *pebble.Batch) (uint64, error) {
	err := d.pebble.Apply(b, pebble.NoSync)
	d.recordBatchStalls(b.CommitStats())
	if err != nil {
		return 0, err
	}
	return d.writeSeq.Add(1), nil
}

func (d *DB) deleteRange(start, end []byte) (uint64, error) {
	if err := d.pebble.DeleteRange(start, end, pebble.NoSync); err != nil {
		return 0, err
	}
	return d.writeSeq.Add(1), nil
}

// reserveStagingIncarnation allocates a fresh monotonic incarnation, pins it in
// incPinCounters, persists [0x04] + [0x02][partID][inc] in one batch, and flushes the
// DB so both crash-safe orphan cleanup and non-reuse are guaranteed before any
// SST is written or ingested. Caller MUST call pin.Add(-1).
func (d *DB) reserveStagingIncarnation(ctx context.Context, partID partition.PartitionID) (uint64, *atomic.Int64, error) {
	if !partID.Valid() {
		return 0, nil, partition.ErrInvalidPartitionID
	}

	d.incMu.Lock()
	if d.nextIncarnation >= math.MaxUint64-1 {
		d.incMu.Unlock()
		return 0, nil, ErrIncarnationExhaust
	}
	inc := d.nextIncarnation + 1
	d.nextIncarnation = inc

	// Pin BEFORE writing [0x02] so concurrent RunReclaimOnce cannot reclaim the
	// staging incarnation while ImportPartition is building/ingesting SSTs.
	pin := d.getOrCreateIncPinLocked(partID, inc)
	pin.Add(1)
	cleanupPinLocked := func() {
		if pin.Add(-1) == 0 {
			k := incKey{partID: partID, inc: inc}
			if len(d.handles[k]) == 0 && d.incPinCounters[k] == pin {
				delete(d.incPinCounters, k)
			}
		}
	}

	b := d.pebble.NewBatch()
	var cBuf [counterValLen]byte
	var rkBuf [ReclaimKeyLen]byte
	var rvBuf [reclaimValLen]byte
	rk, err := EncodeReclaimKey(&rkBuf, partID, inc)
	if err != nil {
		_ = b.Close()
		cleanupPinLocked()
		d.incMu.Unlock()
		return 0, nil, err
	}
	if err := b.Set(counterKey, encodeCounterVal(&cBuf, inc), nil); err != nil {
		_ = b.Close()
		cleanupPinLocked()
		d.incMu.Unlock()
		return 0, nil, err
	}
	if err := b.Set(rk, encodeReclaimVal(&rvBuf, ReclaimReasonStaging, d.clock.Now().UnixNano()), nil); err != nil {
		_ = b.Close()
		cleanupPinLocked()
		d.incMu.Unlock()
		return 0, nil, err
	}
	_, applyErr := d.applyBatch(b)
	_ = b.Close()
	if applyErr != nil {
		cleanupPinLocked()
		d.incMu.Unlock()
		return 0, nil, applyErr
	}
	d.incMu.Unlock()
	d.pendingReclaims.Add(1)

	if err := d.FlushContext(ctx); err != nil {
		pin.Add(-1)
		return 0, nil, err
	}
	return inc, pin, nil
}

// ReadGroupMeta reads [0x00][groupID].
func (d *DB) ReadGroupMeta(groupID uint32) (GroupMeta, bool, error) {
	if err := d.acquireOp(); err != nil {
		return GroupMeta{}, false, err
	}
	defer d.releaseOp()

	var kBuf [GroupMetaKeyLen]byte
	v, closer, err := d.pebble.Get(EncodeGroupMetaKey(&kBuf, groupID))
	if errors.Is(err, pebble.ErrNotFound) {
		return GroupMeta{}, false, nil
	}
	if err != nil {
		return GroupMeta{}, false, err
	}
	m, derr := DecodeGroupMeta(v)
	cerr := closer.Close()
	if derr != nil {
		return GroupMeta{}, false, derr
	}
	if cerr != nil {
		return GroupMeta{}, false, cerr
	}
	return m, true, nil
}

// SetGroupAppliedLSN writes [0x00][groupID] = GroupMeta{AppliedGroupLSN: lsn}
// in a single batch without mutating any partition data keys. Used for
// control-only WAL records (RecTermBarrier, RecShardReset), WipeForInstall
// resets (lsn == 0), and group-level snapshot installs.
func (d *DB) SetGroupAppliedLSN(groupID uint32, lsn uint64) error {
	if err := d.acquireOp(); err != nil {
		return err
	}
	defer d.releaseOp()

	d.incMu.RLock()
	defer d.incMu.RUnlock()

	gs, err := d.groupLSNEntry(groupID)
	if err != nil {
		return err
	}
	gs.mu.Lock()
	defer gs.mu.Unlock()

	b := d.pebble.NewBatch()
	defer func() { _ = b.Close() }()

	var gkBuf [GroupMetaKeyLen]byte
	var gvBuf [groupMetaValLen]byte
	if err := b.Set(
		EncodeGroupMetaKey(&gkBuf, groupID),
		EncodeGroupMeta(&gvBuf, GroupMeta{AppliedGroupLSN: lsn}),
		nil,
	); err != nil {
		return err
	}
	if _, err := d.applyBatch(b); err != nil {
		return err
	}
	gs.lsn.Store(lsn)
	return nil
}

// ReadPartitionMeta reads [0x01][groupID][partID].
func (d *DB) ReadPartitionMeta(groupID uint32, partID partition.PartitionID) (PartitionMeta, bool, error) {
	if !partID.Valid() {
		return PartitionMeta{}, false, partition.ErrInvalidPartitionID
	}
	if err := d.acquireOp(); err != nil {
		return PartitionMeta{}, false, err
	}
	defer d.releaseOp()

	return d.readPartitionMetaUnchecked(groupID, partID)
}

func (d *DB) readPartitionMetaUnchecked(groupID uint32, partID partition.PartitionID) (PartitionMeta, bool, error) {
	var kBuf [PartMetaKeyLen]byte
	v, closer, err := d.pebble.Get(EncodePartMetaKey(&kBuf, groupID, partID))
	if errors.Is(err, pebble.ErrNotFound) {
		return PartitionMeta{}, false, nil
	}
	if err != nil {
		return PartitionMeta{}, false, err
	}
	m, derr := DecodePartMeta(v)
	cerr := closer.Close()
	if derr != nil {
		return PartitionMeta{}, false, derr
	}
	if cerr != nil {
		return PartitionMeta{}, false, cerr
	}
	return m, true, nil
}

// ListPartitions returns all non-deleted (StateActive, StateFrozen, or
// StateStaging) partitions belonging to groupID.
func (d *DB) ListPartitions(groupID uint32) ([]PartitionEntry, error) {
	return d.listPartitions(groupID, false)
}

// ListAllPartitions returns all partition metadata entries belonging to groupID,
// including StateDeleted tombstones (used to recover durable ReclaimedBelowEpoch).
func (d *DB) ListAllPartitions(groupID uint32) ([]PartitionEntry, error) {
	return d.listPartitions(groupID, true)
}

func (d *DB) listPartitions(groupID uint32, includeDeleted bool) ([]PartitionEntry, error) {
	if err := d.acquireOp(); err != nil {
		return nil, err
	}
	defer d.releaseOp()

	var lower [1 + 4]byte
	lower[0] = nsPartMeta
	lower[1] = byte(groupID >> 24)
	lower[2] = byte(groupID >> 16)
	lower[3] = byte(groupID >> 8)
	lower[4] = byte(groupID)

	var upper []byte
	if groupID == math.MaxUint32 {
		upper = partMetaUpper
	} else {
		var u [1 + 4]byte
		nextG := groupID + 1
		u[0] = nsPartMeta
		u[1] = byte(nextG >> 24)
		u[2] = byte(nextG >> 16)
		u[3] = byte(nextG >> 8)
		u[4] = byte(nextG)
		upper = u[:]
	}

	it, err := d.pebble.NewIter(&pebble.IterOptions{
		LowerBound: lower[:],
		UpperBound: upper,
	})
	if err != nil {
		return nil, err
	}
	defer func() { _ = it.Close() }()

	var out []PartitionEntry
	for ok := it.First(); ok; ok = it.Next() {
		gid, pid, err := DecodePartMetaKey(it.Key())
		if err != nil {
			return nil, err
		}
		mv, err := it.ValueAndErr()
		if err != nil {
			return nil, err
		}
		meta, err := DecodePartMeta(mv)
		if err != nil {
			return nil, err
		}
		if !includeDeleted && meta.State == StateDeleted {
			continue
		}
		out = append(out, PartitionEntry{
			GroupID:     gid,
			PartitionID: pid,
			Meta:        meta,
		})
	}
	if err := it.Error(); err != nil {
		return nil, err
	}
	return out, nil
}

// Close stops background reclamation, drains in-flight flushes and operations,
// and closes the underlying Pebble DB.
func (d *DB) Close() error {
	d.flushMu.Lock()
	if d.isClosed {
		d.flushMu.Unlock()
		return nil
	}
	d.isClosed = true
	close(d.closed)
	cancel := d.reclaimCancel
	d.flushMu.Unlock()

	// Atomically set opClosingBit so no new acquireOp can succeed.
	var prevOps uint64
	for {
		cur := d.opState.Load()
		if d.opState.CompareAndSwap(cur, cur|opClosingBit) {
			prevOps = cur
			break
		}
	}
	if prevOps&opCountMask == 0 {
		close(d.opsDrained)
	}

	if cancel != nil {
		cancel()
	}
	d.reclaimWG.Wait()
	d.flushWG.Wait()
	<-d.opsDrained

	if d.pebble == nil {
		return nil
	}
	return d.pebble.Close()
}

// --- EventListener, HealthStats, CompactionStats, BackgroundError ---

func (d *DB) recordBatchStalls(stats pebble.BatchCommitStats) {
	if dur := stats.MemTableWriteStallDuration; dur > 0 {
		d.memTableStallCount.Add(1)
		d.memTableStallNS.Add(uint64(dur))
	}
	if dur := stats.L0ReadAmpWriteStallDuration; dur > 0 {
		d.l0StallCount.Add(1)
		d.l0StallNS.Add(uint64(dur))
	}
}

func isIgnoredFlushErr(err error) bool {
	return err == nil || err.Error() == "pebble: empty table"
}

func isIgnoredCompactionErr(err error) bool {
	return err == nil || errors.Is(err, pebble.ErrCancelledCompaction)
}

func (d *DB) appendCategorizedErrLocked(err error) {
	const maxPendingCategorizedErrs = 16
	if len(d.pendingCategorizedErrs) >= maxPendingCategorizedErrs {
		copy(d.pendingCategorizedErrs, d.pendingCategorizedErrs[1:])
		d.pendingCategorizedErrs[len(d.pendingCategorizedErrs)-1] = err
		return
	}
	d.pendingCategorizedErrs = append(d.pendingCategorizedErrs, err)
}

func (d *DB) consumeCategorizedBgError(err error) bool {
	d.bgJobMu.Lock()
	defer d.bgJobMu.Unlock()
	for i, pending := range d.pendingCategorizedErrs {
		if errors.Is(err, pending) || err.Error() == pending.Error() {
			d.pendingCategorizedErrs = append(d.pendingCategorizedErrs[:i], d.pendingCategorizedErrs[i+1:]...)
			return true
		}
	}
	return false
}

func (d *DB) setLastBgErrMsg(err error) {
	if err == nil {
		return
	}
	msg := err.Error()
	d.lastBgErrMsg.Store(&msg)
}

func (d *DB) onBackgroundError(err error) {
	if err == nil {
		return
	}
	if d.consumeCategorizedBgError(err) {
		return
	}
	d.bgJobMu.Lock()
	d.bgErrSeq++
	d.lastOtherBgErr.Store(&bgError{err: err, seq: d.bgErrSeq})
	d.bgJobMu.Unlock()

	d.otherBgErrors.Add(1)
	d.setLastBgErrMsg(err)
	if allow, suppressed := d.otherBgErrLog.allow(d.clock.Now().UnixNano(), eventLogInterval); allow {
		d.logger.Error("pebblepool: background error", "class", d.class.String(), "db", d.index, "err", err, "suppressed", suppressed)
	}
	select {
	case d.bgErr <- err:
	default:
	}
	d.signalStallWake()
}

func (d *DB) onCompactionEnd(info pebble.CompactionInfo) {
	d.bgJobMu.Lock()
	startSeq, ok := d.compactSeq[info.JobID]
	delete(d.compactSeq, info.JobID)
	failed := !isIgnoredCompactionErr(info.Err)
	if failed {
		d.bgErrSeq++
		d.lastCompactionErr.Store(&bgError{err: info.Err, seq: d.bgErrSeq})
		d.appendCategorizedErrLocked(info.Err)
	} else if ok && info.Err == nil {
		if cur := d.lastCompactionErr.Load(); cur != nil && cur.seq <= startSeq {
			d.lastCompactionErr.Store(nil)
		}
		if cur := d.lastOtherBgErr.Load(); cur != nil && cur.seq <= startSeq {
			d.lastOtherBgErr.Store(nil)
		}
	}
	d.bgJobMu.Unlock()

	if failed {
		d.compactionErrors.Add(1)
		d.setLastBgErrMsg(info.Err)
		if allow, suppressed := d.compactionErrLog.allow(d.clock.Now().UnixNano(), eventLogInterval); allow {
			d.logger.Error("pebblepool: compaction error", "class", d.class.String(), "db", d.index, "job_id", info.JobID, "err", info.Err, "suppressed", suppressed)
		}
	}
	d.signalStallWake()
}

func (d *DB) onFlushEnd(info pebble.FlushInfo) {
	d.bgJobMu.Lock()
	startSeq, ok := d.flushSeq[info.JobID]
	delete(d.flushSeq, info.JobID)
	failed := !isIgnoredFlushErr(info.Err)
	if failed {
		d.bgErrSeq++
		d.lastFlushErr.Store(&bgError{err: info.Err, seq: d.bgErrSeq})
		d.appendCategorizedErrLocked(info.Err)
	} else if ok && info.Err == nil {
		if cur := d.lastFlushErr.Load(); cur != nil && cur.seq <= startSeq {
			d.lastFlushErr.Store(nil)
		}
		if cur := d.lastOtherBgErr.Load(); cur != nil && cur.seq <= startSeq {
			d.lastOtherBgErr.Store(nil)
		}
	}
	d.bgJobMu.Unlock()

	if failed {
		d.flushErrors.Add(1)
		d.setLastBgErrMsg(info.Err)
		if allow, suppressed := d.flushErrLog.allow(d.clock.Now().UnixNano(), eventLogInterval); allow {
			d.logger.Error("pebblepool: flush error", "class", d.class.String(), "db", d.index, "job_id", info.JobID, "err", info.Err, "suppressed", suppressed)
		}
		select {
		case d.bgErr <- info.Err:
		default:
		}
	}
	d.signalStallWake()
}

func (d *DB) onWriteStallBegin(info pebble.WriteStallBeginInfo) {
	active := d.writeStallActive.Add(1)
	d.writeStallCount.Add(1)
	if allow, suppressed := d.writeStallLog.allow(d.clock.Now().UnixNano(), eventLogInterval); allow {
		d.logger.Warn("pebblepool: write stall begin", "class", d.class.String(), "db", d.index, "reason", info.Reason, "active_stalls", active, "suppressed", suppressed)
	}
}

func (d *DB) onWriteStallEnd() {
	for {
		cur := d.writeStallActive.Load()
		if cur <= 0 || d.writeStallActive.CompareAndSwap(cur, cur-1) {
			break
		}
	}
	d.signalStallWake()
}

func (d *DB) signalStallWake() {
	select {
	case d.stallWake <- struct{}{}:
	default:
	}
}

// BackgroundError returns the most recent active Pebble background error, or nil.
func (d *DB) BackgroundError() error {
	if p := d.lastCompactionErr.Load(); p != nil {
		return p.err
	}
	if p := d.lastFlushErr.Load(); p != nil {
		return p.err
	}
	if p := d.lastOtherBgErr.Load(); p != nil {
		return p.err
	}
	return nil
}

// FlushRetrying reports whether Pebble has an active flush error with an
// immutable memtable still queued for internal flush retry (MemTable.Count > 1),
// matching wouldWriteStall()'s flush-retry predicate so stale compaction errors
// or cleared-memtable flushes do not wedge callers waiting for flush retries.
func (d *DB) FlushRetrying() bool {
	if d == nil || d.lastFlushErr.Load() == nil {
		return false
	}
	if err := d.acquireOp(); err != nil {
		return false
	}
	defer d.releaseOp()
	return d.pebble != nil && d.lastFlushErr.Load() != nil && d.pebble.Metrics().MemTable.Count > 1
}

// ManifestError inspects all three Pebble background error slots (compaction,
// flush, and generic background errors) and returns the first active error
// referencing a MANIFEST file, or nil if none is present.
func (d *DB) ManifestError() error {
	if d == nil {
		return nil
	}
	for _, slot := range []*atomic.Pointer[bgError]{&d.lastCompactionErr, &d.lastFlushErr, &d.lastOtherBgErr} {
		if p := slot.Load(); p != nil && p.err != nil && strings.Contains(p.err.Error(), "MANIFEST") {
			return p.err
		}
	}
	return nil
}

// HasManifestError reports whether any active Pebble background error slot
// references a MANIFEST file.
func (d *DB) HasManifestError() bool {
	return d.ManifestError() != nil
}

// flushHealthErr returns any active flush or generic background error without
// treating a stale historical compaction error as a flush failure when L0 is
// not stalled.
func (d *DB) flushHealthErr() error {
	if p := d.lastFlushErr.Load(); p != nil {
		return p.err
	}
	if p := d.lastOtherBgErr.Load(); p != nil {
		return p.err
	}
	return nil
}

// HealthStats returns a lock-free snapshot of background error and write-stall stats.
func (d *DB) HealthStats() HealthStats {
	var lastErr string
	if p := d.lastBgErrMsg.Load(); p != nil {
		lastErr = *p
	}
	return HealthStats{
		CompactionErrors:   d.compactionErrors.Load(),
		FlushErrors:        d.flushErrors.Load(),
		OtherBgErrors:      d.otherBgErrors.Load(),
		WriteStallCount:    d.writeStallCount.Load(),
		WriteStallActive:   d.writeStallActive.Load(),
		MemTableStallCount: d.memTableStallCount.Load(),
		MemTableStallUS:    d.memTableStallNS.Load() / uint64(time.Microsecond),
		L0StallCount:       d.l0StallCount.Load(),
		L0StallUS:          d.l0StallNS.Load() / uint64(time.Microsecond),
		LastBgErr:          lastErr,
	}
}

// CompactionStats returns a snapshot of Pebble LSM compaction backlog and L0 metrics.
func (d *DB) CompactionStats() CompactionStats {
	if d == nil {
		return CompactionStats{}
	}
	if err := d.acquireOp(); err != nil {
		return CompactionStats{}
	}
	defer d.releaseOp()

	m := d.pebble.Metrics()
	return CompactionStats{
		EstimatedDebtBytes: m.Compact.EstimatedDebt,
		InProgressBytes:    m.Compact.InProgressBytes,
		NumInProgress:      m.Compact.NumInProgress,
		L0Files:            m.Levels[0].TablesCount,
		L0Sublevels:        m.Levels[0].Sublevels,
		L0Bytes:            m.Levels[0].TablesSize,
	}
}

// ingestTmpDir returns the DB-local staging directory for external SST builds.
func (d *DB) ingestTmpDir() string {
	return d.fs.PathJoin(d.dir, "ingest-tmp")
}

// compareKeys is a tiny internal helper for clarity.
func compareKeys(a, b []byte) int {
	return bytes.Compare(a, b)
}
