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

	coldIdxPrefixGroup byte = 'g' // 0x67
	coldIdxPrefixItem  byte = 'i' // 0x69
	coldIdxPrefixMeta  byte = 'm' // 0x6D

	coldIdxPrefixLen         = 1 + 16          // 17 B: prefix byte + 16-byte ItemKey or GroupID
	coldIdxItemKeyLen        = 1 + 16 + 8      // 25 B: 'i' + ItemKey + ^SpillEpoch
	coldIdxGroupKeyLen       = 1 + 16 + 16 + 8 // 41 B: 'g' + GroupID + ItemKey + ^SpillEpoch
	coldIdxItemValFixedLen   = 74              // GroupID(16)+PtrHash(16)+AtMS(8)+EnqLSN(8)+MutLSN(8)+BlkID(4)+BlkEpoch(8)+Slot(2)+BlkType(1)+Flags(1)+ItemIDLen(2)
	coldIdxItemValMutLSNOff  = 48
	coldIdxGroupValLen       = 56 // PtrHash(16)+AtMS(8)+EnqLSN(8)+MutLSN(8)+BlkID(4)+BlkEpoch(8)+Slot(2)+BlkType(1)+Flags(1)
	coldIdxGroupValMutLSNOff = 32
	coldIdxMetaValLen        = 16 // MaxWrittenEpoch(8)+CommittedEpoch(8)

	coldIdxFlagIsWheel      uint8 = 1 << 0
	coldIdxFlagColdLocValid uint8 = 1 << 1
	coldIdxFlagDeleted      uint8 = 1 << 2
)

var (
	coldIdxMetaKey     = []byte{coldIdxPrefixMeta}
	coldIdxIterOptions = pebble.IterOptions{
		UseL6Filters: true,
	}
)

// coldIndexComparer configures Pebble with a 17-byte prefix Split for 'i' and
// 'g' records so Pebble builds 10-bit prefix Bloom filters over 'i'/<ItemKey>
// and 'g'/<GroupID>.
var coldIndexComparer = &pebble.Comparer{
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
	mu              lockrank.RWMutex[lockrank.QueueColdIndex]
	db              *pebble.DB
	batch           *pebble.Batch
	closed          bool
	maxWrittenEpoch uint64
	committedEpoch  uint64
	writeSeq        uint64
	flushedSeq      uint64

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

	p.cleanupLeftoverCheckpoints()

	_, statErr := p.fs.Stat(p.opts.Dir)
	created := errors.Is(statErr, os.ErrNotExist)

	db, maxEp, commEp, err := p.openDB(false)
	if err != nil {
		return nil, err
	}
	if created {
		if err := syncColdIdxParentDir(p.fs, p.parentDir()); err != nil && !errors.Is(err, os.ErrNotExist) {
			_ = db.Close()
			return nil, fmt.Errorf("statestore/queue: sync parent dir after creating cold index dir: %w", err)
		}
	}

	p.db = db
	p.batch = db.NewBatch()
	p.maxWrittenEpoch = maxEp
	p.committedEpoch = commEp
	p.maxWrittenEpochAtomic.Store(maxEp)
	return p, nil
}

func (p *PebbleColdIndex) openDB(mustExist bool) (*pebble.DB, uint64, uint64, error) {
	po := &pebble.Options{
		FS:                 p.fs,
		Cache:              p.opts.Cache,
		Comparer:           coldIndexComparer,
		DisableWAL:         true,
		ErrorIfNotExists:   mustExist,
		FormatMajorVersion: pebble.FormatNewest,
		Logger:             quietColdIndexLogger{},
		MemTableSize:       p.opts.MemTableBytes,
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
	po.Levels[0].BlockSize = coldIdxDataBlockBytes
	po.Levels[0].IndexBlockSize = coldIdxIndexBlockBytes
	po.Levels[0].FilterPolicy = bloom.FilterPolicy(coldIdxBloomBitsPerKey)
	// Values are compact (~74-108 B); leave ValueSeparationPolicy nil so values
	// remain inline in sstables.

	db, err := pebble.Open(p.opts.Dir, po)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("statestore/queue: open cold index %s: %w", p.opts.Dir, err)
	}
	maxEp, commEp, err := readColdIdxMeta(db)
	if err != nil {
		_ = db.Close()
		return nil, 0, 0, fmt.Errorf("statestore/queue: read cold index meta %s: %w", p.opts.Dir, err)
	}
	return db, maxEp, commEp, nil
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
	for p.activeIO > 0 || p.activeInstallIO > 0 {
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

func (p *PebbleColdIndex) cleanupLeftoverCheckpoints() {
	_ = p.fs.RemoveAll(p.installDirPath())
	parent := p.parentDir()
	prefix := p.baseName() + ".ckpt-"
	names, err := p.fs.List(parent)
	if err != nil {
		return
	}
	for _, name := range names {
		if strings.HasPrefix(name, prefix) {
			_ = p.fs.RemoveAll(p.fs.PathJoin(parent, name))
		}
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

func readColdIdxMeta(db *pebble.DB) (maxWritten, committed uint64, err error) {
	v, closer, err := db.Get(coldIdxMetaKey)
	if errors.Is(err, pebble.ErrNotFound) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = closer.Close() }()
	if len(v) != coldIdxMetaValLen {
		return 0, 0, fmt.Errorf("%w: meta value length %d", ErrColdIndexCorrupt, len(v))
	}
	return binary.LittleEndian.Uint64(v[0:8]), binary.LittleEndian.Uint64(v[8:16]), nil
}

func encodeColdIdxMeta(dst *[coldIdxMetaValLen]byte, maxWritten, committed uint64) {
	binary.LittleEndian.PutUint64(dst[0:8], maxWritten)
	binary.LittleEndian.PutUint64(dst[8:16], committed)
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
		SpillEpoch: spillEpoch,
		deleted:    (flags & coldIdxFlagDeleted) != 0,
	}, nil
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
	if len(entries) == 0 {
		return nil
	}

	b := p.batch
	b.Reset()
	var itemKeyBuf [coldIdxItemKeyLen]byte
	var groupKeyBuf [coldIdxGroupKeyLen]byte
	var groupValBuf [coldIdxGroupValLen]byte
	var itemValBuf []byte

	for i := range entries {
		e := &entries[i]
		encodeColdIdxItemKey(&itemKeyBuf, e.ItemIDHash, spillEpoch)
		itemValBuf = encodeColdIdxItemVal(itemValBuf, e)
		if err := b.Set(itemKeyBuf[:], itemValBuf, nil); err != nil {
			return err
		}
		encodeColdIdxGroupKey(&groupKeyBuf, e.GroupID, e.ItemIDHash, spillEpoch)
		encodeColdIdxGroupVal(&groupValBuf, e)
		if err := b.Set(groupKeyBuf[:], groupValBuf[:], nil); err != nil {
			return err
		}
	}

	newMax := p.maxWrittenEpoch
	if spillEpoch > newMax {
		newMax = spillEpoch
		var metaBuf [coldIdxMetaValLen]byte
		encodeColdIdxMeta(&metaBuf, newMax, p.committedEpoch)
		if err := b.Set(coldIdxMetaKey, metaBuf[:], nil); err != nil {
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
	if len(itemMarkers) == 0 && len(groupMarkers) == 0 {
		return nil
	}

	b := p.batch
	b.Reset()
	var itemKeyBuf [coldIdxItemKeyLen]byte
	var groupKeyBuf [coldIdxGroupKeyLen]byte
	var groupValBuf [coldIdxGroupValLen]byte
	var itemValBuf []byte

	for i := range itemMarkers {
		im := &itemMarkers[i]
		marker := ColdIndexEntry{
			ItemIDHash: im.ItemIDHash,
			GroupID:    im.GroupID,
			MutLSN:     im.MaxMutLSN,
			SpillEpoch: retireEpoch,
			deleted:    true,
		}
		encodeColdIdxItemKey(&itemKeyBuf, im.ItemIDHash, retireEpoch)
		itemValBuf = encodeColdIdxItemVal(itemValBuf, &marker)
		if err := b.Set(itemKeyBuf[:], itemValBuf, nil); err != nil {
			return err
		}
	}
	for i := range groupMarkers {
		gm := &groupMarkers[i]
		marker := ColdIndexEntry{
			ItemIDHash: gm.ItemIDHash,
			GroupID:    gm.GroupID,
			MutLSN:     gm.MaxMutLSN,
			SpillEpoch: retireEpoch,
			deleted:    true,
		}
		encodeColdIdxGroupKey(&groupKeyBuf, gm.GroupID, gm.ItemIDHash, retireEpoch)
		encodeColdIdxGroupVal(&groupValBuf, &marker)
		if err := b.Set(groupKeyBuf[:], groupValBuf[:], nil); err != nil {
			return err
		}
	}

	newMax := p.maxWrittenEpoch
	if retireEpoch > newMax {
		newMax = retireEpoch
		var metaBuf [coldIdxMetaValLen]byte
		encodeColdIdxMeta(&metaBuf, newMax, p.committedEpoch)
		if err := b.Set(coldIdxMetaKey, metaBuf[:], nil); err != nil {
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
					if binary.LittleEndian.Uint64(val[coldIdxItemValMutLSNOff:coldIdxItemValMutLSNOff+8]) > k.MaxMutLSN {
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
					if binary.LittleEndian.Uint64(val[coldIdxGroupValMutLSNOff:coldIdxGroupValMutLSNOff+8]) > k.MaxMutLSN {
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
	if cursor.Phase >= 2 {
		p.mu.Unlock()
		return ColdIndexScrubStats{Done: true}, nil
	}
	if maxEpoch == 0 {
		p.mu.Unlock()
		cursor.Phase = 2
		cursor.NextKey = nil
		return ColdIndexScrubStats{Done: true}, nil
	}
	db := p.db
	p.activeIO++
	p.mu.Unlock()

	appliedDeletes := false
	defer func() {
		p.mu.Lock()
		if appliedDeletes && !p.closed && p.db == db {
			p.writeSeq++
		}
		p.activeIO--
		if p.activeIO == 0 {
			p.ioCond.Broadcast()
		}
		p.mu.Unlock()
	}()

	b := db.NewBatch()
	defer func() { _ = b.Close() }()

	var stats ColdIndexScrubStats
	nextPhase := cursor.Phase
	nextKey := bytes.Clone(cursor.NextKey)
	deletedInBatch := 0

	scrubPhase := func(phase uint8) (bool, error) {
		var (
			prefixByte  byte
			keyLen      int
			groupPreLen int
		)
		if phase == 0 {
			prefixByte = coldIdxPrefixItem
			keyLen = coldIdxItemKeyLen
			groupPreLen = 1 + 16
		} else {
			prefixByte = coldIdxPrefixGroup
			keyLen = coldIdxGroupKeyLen
			groupPreLen = 1 + 16 + 16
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

		var curGroupPrefix [33]byte
		hasCurGroup := false
		var deleteAll bool
		var maxDeletedMut uint64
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
				groupDeletes = groupDeletes[:0]
			}

			stats.Scanned++
			var ep uint64
			if phase == 0 {
				ep = ^binary.BigEndian.Uint64(pk[17:25])
			} else {
				ep = ^binary.BigEndian.Uint64(pk[33:41])
			}

			if ep <= maxEpoch {
				if IsEpochAborted(ep, aborted) {
					groupDeletes = append(groupDeletes, bytes.Clone(pk))
				} else {
					val, valErr := it.ValueAndErr()
					if valErr != nil {
						return false, valErr
					}
					var entry ColdIndexEntry
					var decErr error
					if phase == 0 {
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
						if masked || (isDead != nil && isDead(entry)) {
							groupDeletes = append(groupDeletes, bytes.Clone(pk))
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

	if nextPhase == 0 {
		hitBudget, err := scrubPhase(0)
		if err != nil {
			return ColdIndexScrubStats{}, err
		}
		if !hitBudget {
			nextPhase = 1
			nextKey = nil
		}
	}
	if nextPhase == 1 && stats.Scanned < maxKeys {
		hitBudget, err := scrubPhase(1)
		if err != nil {
			return ColdIndexScrubStats{}, err
		}
		if !hitBudget {
			nextPhase = 2
			nextKey = nil
			stats.Done = true
		}
	}

	if deletedInBatch > 0 {
		if err := db.Apply(b, pebble.NoSync); err != nil {
			return ColdIndexScrubStats{}, err
		}
		appliedDeletes = true
		stats.Deleted = deletedInBatch
	}
	cursor.Phase = nextPhase
	cursor.NextKey = nextKey
	return stats, nil
}

// GetItem looks up the newest valid entry for itemKey under (maxValidEpoch, aborted).
func (p *PebbleColdIndex) GetItem(itemKey queue.ItemKey, maxValidEpoch uint64, aborted []EpochRange) (ColdIndexEntry, bool, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.closed || p.db == nil {
		return ColdIndexEntry{}, false, ErrColdIndexClosed
	}
	if maxValidEpoch == 0 {
		return ColdIndexEntry{}, false, nil
	}

	it, err := p.db.NewIter(&coldIdxIterOptions)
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
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.closed || p.db == nil {
		return nil, ErrColdIndexClosed
	}
	if maxValidEpoch == 0 {
		return nil, nil
	}

	it, err := p.db.NewIter(&coldIdxIterOptions)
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
	var metaBuf [coldIdxMetaValLen]byte
	encodeColdIdxMeta(&metaBuf, p.maxWrittenEpoch, committedEpoch)
	if err := b.Set(coldIdxMetaKey, metaBuf[:], nil); err != nil {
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
	for p.activeIO > 0 || p.activeInstallIO > 0 {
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
	defer func() { p.installDraining = false }()
	for p.activeIO > 0 || p.activeInstallIO > 0 {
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

	newDB, maxEp, commEp, err := p.openDB(true)
	if err != nil {
		return err
	}

	p.db = newDB
	p.batch = newDB.NewBatch()
	p.maxWrittenEpoch = maxEp
	p.committedEpoch = commEp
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
	p.ioCond.Broadcast()

	for p.activeIO > 0 || p.activeInstallIO > 0 || p.activePinReads > 0 {
		p.ioCond.Wait()
	}

	batch := p.batch
	p.batch = nil
	db := p.db
	p.db = nil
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
