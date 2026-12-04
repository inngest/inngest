package kvpebble

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/bloom"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/statestore/kvstore"
)

// DefaultMemTableBytes is the memtable size when Options.MemTableBytes is
// zero.  Pebble copies a batch into the memtable only when the batch is
// smaller than about half the memtable.  it keeps a larger batch in memory
// as its own unit until the next flush, and cannot use its buffer again.
// with 64 MiB that limit is about 32 MiB, so an Apply with one value of
// kvstore.MaxValueBytes and its meta records stays under it.
const DefaultMemTableBytes = 64 << 20

// the Pebble settings of every Engine.  a change of a block size or of the
// value separation applies to the sstables that Pebble writes after it.
const (
	// dataBlockBytes and indexBlockBytes are the block sizes of every level.
	// with these sizes the index blocks and the bloom filters take about 1.6
	// bytes of block cache for each key.  with Pebble's 4 KiB default for
	// both they take about 9 bytes, and a Get of a key that is not in the
	// cache reads the disk more than one time.
	dataBlockBytes  = 32 << 10
	indexBlockBytes = 256 << 10

	// bloomBitsPerKey is the size of the bloom filter of each sstable.  10
	// bits give about 1% false positives.
	bloomBitsPerKey = 10

	// valueSeparationMinBytes is the smallest value that goes to a blob
	// file.  a smaller value and every meta record stay in the sstable.
	valueSeparationMinBytes = 16 << 10
	// valueSeparationMaxDepth is how many blob files with the same key range
	// one sstable can refer to before a compaction writes the values again.
	valueSeparationMaxDepth = 10
	// valueSeparationGarbageRatio is the part of the blob bytes that can be
	// dead before Pebble writes blob files again to free disk.
	valueSeparationGarbageRatio = 0.20
	// valueSeparationRewriteMinAge is the age below which Pebble does not
	// write a blob file again to free disk.
	valueSeparationRewriteMinAge = 5 * time.Minute
)

// Options configures one Engine.
type Options struct {
	// Dir is the directory of the shard's database.  Open creates it when it
	// does not exist.
	Dir string
	// FS is the file system that contains Dir.  nil means the file system of
	// the operating system.
	FS vfs.FS
	// Cache is the block cache.  a node gives the same cache to every Engine
	// so that all shards share one memory budget.  the caller keeps its
	// reference and releases it after the last Engine is closed.  nil gives
	// this Engine a small cache of its own.  Pebble takes the size of every
	// memtable out of the capacity of this cache, so the cache must be
	// larger than the memtables of all its shards together.
	Cache *pebble.Cache
	// MemTableBytes is the size of the memtable.  zero means
	// DefaultMemTableBytes.  an Apply of half this size or more is not
	// copied into the memtable and its batch buffer is allocated again for
	// the next Apply.
	MemTableBytes uint64
	// DisableValueSeparation keeps every value in the sstables.  without
	// it, a value of 16 KiB or more goes to a blob file and a compaction
	// does not write it again.
	DisableValueSeparation bool
}

// Engine is a kvstore.Engine on one Pebble database.  no method can be
// called after Close.
type Engine struct {
	db *pebble.DB

	// applyMu makes Apply and the copy step of Checkpoint exclusive.  it
	// also guards batch and the three buffers.
	applyMu sync.Mutex
	batch   *pebble.Batch
	keyBuf  [maxKeyLen]byte
	metaBuf [metaLen]byte
	lsnBuf  [lsnLen]byte

	// applied is the LSN of the last Apply that Pebble committed.
	applied atomic.Uint64

	// flushMu makes Flush calls run one at a time.  flushed is the highest
	// applied LSN that is known to be on disk.
	flushMu sync.Mutex
	flushed uint64

	// bgErr receives an error from a flush or a compaction that Pebble runs
	// in the background.  Pebble tries a failed flush again forever, so
	// without it a Flush on a broken disk never returns.
	bgErr chan error
}

var _ kvstore.Engine = (*Engine)(nil)

// Open opens the database in opts.Dir and creates it when it does not exist.
func Open(opts Options) (*Engine, error) {
	return open(opts, false)
}

func open(opts Options, mustExist bool) (*Engine, error) {
	e := &Engine{
		bgErr: make(chan error, 1),
	}
	po := &pebble.Options{
		FS:                 opts.FS,
		Cache:              opts.Cache,
		DisableWAL:         true,
		ErrorIfNotExists:   mustExist,
		FormatMajorVersion: pebble.FormatNewest,
		Logger:             quietLogger{},
		MemTableSize:       opts.MemTableBytes,
		EventListener: &pebble.EventListener{
			BackgroundError: func(err error) {
				select {
				case e.bgErr <- err:
				default:
				}
			},
		},
	}
	if po.MemTableSize == 0 {
		po.MemTableSize = DefaultMemTableBytes
	}
	// every level below takes the block sizes and the filter of the level
	// above it.
	po.Levels[0].BlockSize = dataBlockBytes
	po.Levels[0].IndexBlockSize = indexBlockBytes
	po.Levels[0].FilterPolicy = bloom.FilterPolicy(bloomBitsPerKey)
	if !opts.DisableValueSeparation {
		po.Experimental.ValueSeparationPolicy = func() pebble.ValueSeparationPolicy {
			return pebble.ValueSeparationPolicy{
				Enabled:               true,
				MinimumSize:           valueSeparationMinBytes,
				MaxBlobReferenceDepth: valueSeparationMaxDepth,
				RewriteMinimumAge:     valueSeparationRewriteMinAge,
				TargetGarbageRatio:    valueSeparationGarbageRatio,
			}
		}
	}

	db, err := pebble.Open(opts.Dir, po)
	if err != nil {
		return nil, fmt.Errorf("statestore/kvpebble: open %s: %w", opts.Dir, err)
	}
	lsn, err := readMarker(db)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("statestore/kvpebble: open %s: %w", opts.Dir, err)
	}
	e.db = db
	e.batch = db.NewBatch()
	e.applied.Store(lsn)
	// the WAL of Pebble is off, so every record that Open found is on disk.
	e.flushed = lsn
	return e, nil
}

// quietLogger drops the lines that Pebble logs at every open.  errors and
// fatal errors go to Pebble's default logger.
type quietLogger struct{}

func (quietLogger) Infof(string, ...any) {}

func (quietLogger) Errorf(format string, args ...any) {
	pebble.DefaultLogger.Errorf(format, args...)
}

func (quietLogger) Fatalf(format string, args ...any) {
	pebble.DefaultLogger.Fatalf(format, args...)
}

func readMarker(db *pebble.DB) (uint64, error) {
	v, closer, err := db.Get(markerKey)
	if errors.Is(err, pebble.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer closer.Close()
	if len(v) != lsnLen {
		return 0, errBadLSN
	}
	return binary.LittleEndian.Uint64(v), nil
}

// Apply writes the mutations and the marker record with lsn in one Pebble
// batch.  the batch is not synced.  it is in the memtable only, and a crash
// before the next Flush loses it together with its marker.
func (e *Engine) Apply(muts []kvstore.Mutation, lsn uint64) error {
	e.applyMu.Lock()
	defer e.applyMu.Unlock()

	if applied := e.applied.Load(); lsn <= applied {
		return fmt.Errorf("statestore/kvpebble: apply of LSN %d at applied LSN %d", lsn, applied)
	}

	b := e.batch
	b.Reset()
	for i := range muts {
		m := &muts[i]
		n := encodeKey(&e.keyBuf, m.Key)
		key := e.keyBuf[:n+1]
		switch m.Op {
		case kvstore.OpPut:
			key[n] = suffixMeta
			encodeMeta(&e.metaBuf, m.Meta)
			if err := b.Set(key, e.metaBuf[:], nil); err != nil {
				return err
			}
			key[n] = suffixValue
			if err := b.Set(key, m.Value, nil); err != nil {
				return err
			}
		case kvstore.OpSetMeta:
			key[n] = suffixMeta
			encodeMeta(&e.metaBuf, m.Meta)
			if err := b.Set(key, e.metaBuf[:], nil); err != nil {
				return err
			}
		case kvstore.OpDelete:
			key[n] = suffixMeta
			if err := b.Delete(key, nil); err != nil {
				return err
			}
			key[n] = suffixValue
			if err := b.Delete(key, nil); err != nil {
				return err
			}
		default:
			return fmt.Errorf("statestore/kvpebble: unknown op %d", m.Op)
		}
	}
	binary.LittleEndian.PutUint64(e.lsnBuf[:], lsn)
	if err := b.Set(markerKey, e.lsnBuf[:], nil); err != nil {
		return err
	}
	if err := e.db.Apply(b, pebble.NoSync); err != nil {
		return err
	}
	e.applied.Store(lsn)
	return nil
}

// AppliedLSN returns the LSN of the last Apply that completed.
func (e *Engine) AppliedLSN() uint64 {
	return e.applied.Load()
}

// Flush writes the memtable to sstables and returns an applied LSN that is
// on disk.  an Apply that runs at the same time can be in the flush or not,
// so the LSN is the one that was applied when Flush started.  when Pebble
// reports a background error before the flush completes, Flush returns that
// error with the last LSN that is known to be on disk.
func (e *Engine) Flush() (uint64, error) {
	e.flushMu.Lock()
	defer e.flushMu.Unlock()

	lsn := e.applied.Load()
	if lsn == e.flushed {
		// no Apply completed after the last flush.  a flush of an empty
		// memtable still allocates a new memtable and writes the manifest.
		return lsn, nil
	}

	// drop an error that came in before this flush started.
	select {
	case <-e.bgErr:
	default:
	}
	done, err := e.db.AsyncFlush()
	if err != nil {
		return e.flushed, err
	}
	select {
	case <-done:
	case err := <-e.bgErr:
		select {
		case <-done:
			// the flush completed and the error is from a compaction.
		default:
			return e.flushed, fmt.Errorf("statestore/kvpebble: flush: %w", err)
		}
	}
	e.flushed = lsn
	return lsn, nil
}

// reader contains the key buffers and the iterator of one read.  it comes
// from readerPool so that a read does not allocate.
type reader struct {
	iter     *pebble.Iterator
	metaKey  [maxKeyLen]byte
	valueKey [maxKeyLen]byte
}

var readerPool = sync.Pool{
	New: func() any { return new(reader) },
}

// Close closes the iterator, which ends the use of the value bytes, and
// gives the reader back to the pool.
func (r *reader) Close() error {
	err := r.iter.Close()
	r.iter = nil
	readerPool.Put(r)
	return err
}

// getIterOptions makes a point read check the bloom filters of the last
// level too.  Pebble copies the struct and does not change it.
var getIterOptions = pebble.IterOptions{
	UseL6Filters: true,
}

// GetMeta reads the meta record of k.
func (e *Engine) GetMeta(k kvstore.Key) (kvstore.Meta, bool, error) {
	r := readerPool.Get().(*reader)
	defer readerPool.Put(r)
	n := encodeKey(&r.metaKey, k)
	r.metaKey[n] = suffixMeta

	v, closer, err := e.db.Get(r.metaKey[:n+1])
	if errors.Is(err, pebble.ErrNotFound) {
		return kvstore.Meta{}, false, nil
	}
	if err != nil {
		return kvstore.Meta{}, false, err
	}
	m, err := decodeMeta(v)
	if cerr := closer.Close(); err == nil {
		err = cerr
	}
	return m, err == nil, err
}

// Get reads the meta record and the value record of k through one iterator,
// so both are from the same Apply.  the returned bytes are Pebble's own and
// stay valid until Release, which closes the iterator.
func (e *Engine) Get(k kvstore.Key) (kvstore.Meta, kvstore.Pinned, bool, error) {
	r := readerPool.Get().(*reader)
	n := encodeKey(&r.metaKey, k)
	r.metaKey[n] = suffixMeta
	r.valueKey = r.metaKey
	r.valueKey[n] = suffixValue

	it, err := e.db.NewIter(&getIterOptions)
	if err != nil {
		readerPool.Put(r)
		return kvstore.Meta{}, kvstore.Pinned{}, false, err
	}
	r.iter = it

	if !it.SeekPrefixGE(r.metaKey[:n+1]) {
		err := it.Error()
		if cerr := r.Close(); err == nil {
			err = cerr
		}
		return kvstore.Meta{}, kvstore.Pinned{}, false, err
	}
	mv, err := it.ValueAndErr()
	if err != nil {
		_ = r.Close()
		return kvstore.Meta{}, kvstore.Pinned{}, false, err
	}
	m, err := decodeMeta(mv)
	if err != nil {
		_ = r.Close()
		return kvstore.Meta{}, kvstore.Pinned{}, false, err
	}

	if !it.SeekPrefixGE(r.valueKey[:n+1]) {
		err := it.Error()
		if err == nil {
			err = errNoValue
		}
		_ = r.Close()
		return kvstore.Meta{}, kvstore.Pinned{}, false, err
	}
	v, err := it.ValueAndErr()
	if err != nil {
		_ = r.Close()
		return kvstore.Meta{}, kvstore.Pinned{}, false, err
	}
	return m, kvstore.NewPinned(v, r), true, nil
}

var errNoValue = errors.New("statestore/kvpebble: meta record without a value record")

// ScanMeta calls fn for meta records in physical key order.  the cursor is
// a copy of the physical key of the last record that fn got, and the next
// call starts after both records of that key.  the scan steps over a value
// record without a read of its bytes.
func (e *Engine) ScanMeta(cursor []byte, limit int, fn func(kvstore.Key, kvstore.Meta) bool) (next []byte, err error) {
	if limit <= 0 {
		return nil, fmt.Errorf("statestore/kvpebble: scan limit %d", limit)
	}
	var lower []byte
	if cursor != nil {
		if _, suffix, err := decodeKey(cursor); err != nil || suffix != suffixMeta {
			return nil, fmt.Errorf("statestore/kvpebble: scan cursor: %w", errBadKey)
		}
		lower = append([]byte(nil), cursor...)
		lower[len(lower)-1] = suffixValue + 1
	}

	it, err := e.db.NewIter(&pebble.IterOptions{
		LowerBound: lower,
		UpperBound: keysEnd,
	})
	if err != nil {
		return nil, err
	}
	defer func() {
		if cerr := it.Close(); err == nil {
			err = cerr
		}
	}()

	n := 0
	for ok := it.First(); ok; ok = it.Next() {
		pk := it.Key()
		k, suffix, err := decodeKey(pk)
		if err != nil {
			return nil, err
		}
		if suffix != suffixMeta {
			continue
		}
		mv, err := it.ValueAndErr()
		if err != nil {
			return nil, err
		}
		m, err := decodeMeta(mv)
		if err != nil {
			return nil, err
		}
		n++
		if !fn(k, m) || n == limit {
			return append([]byte(nil), pk...), nil
		}
	}
	return nil, it.Error()
}

// Close closes the database.  it does not flush, so every Apply after the
// last Flush is lost and the caller replays it from the replicated WAL.
// every value from Get must be released first.
func (e *Engine) Close() error {
	e.applyMu.Lock()
	defer e.applyMu.Unlock()
	err := e.batch.Close()
	if cerr := e.db.Close(); err == nil {
		err = cerr
	}
	return err
}
