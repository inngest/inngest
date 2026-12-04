package kvpebble

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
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
// with 20 MiB that limit is about 10 MiB, so an Apply with one value of
// kvstore.MaxValueBytes and its meta records stays under it.  each Engine
// takes two memtables of this size from the capacity of the shared cache.
const DefaultMemTableBytes = 20 << 20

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
	// also guards batch and the scratch buffers.
	applyMu  sync.Mutex
	batch    *pebble.Batch
	keyBuf   [maxPhysKeyLen]byte
	keyBuf2  [maxPhysKeyLen]byte
	metaBuf  [metaLen]byte
	lsnBuf   [lsnLen]byte
	idValBuf [listIDValLen]byte

	// applied is the LSN of the last Apply that Pebble committed.
	applied atomic.Uint64

	// flushSem serializes FlushContext calls while allowing waiters to respect
	// context cancellation.  flushed is the highest applied LSN that is known
	// to be on disk.
	flushSem chan struct{}
	flushed  atomic.Uint64

	// bgErr receives an error from a flush or a compaction that Pebble runs
	// in the background.  Pebble tries a failed flush again forever, so
	// without it a Flush on a broken disk never returns.  lastBgErr keeps
	// the most recent background error visible for health inspection.
	bgErr     chan error
	lastBgErr atomic.Pointer[error]
}

var _ kvstore.Engine = (*Engine)(nil)

// Open opens the database in opts.Dir and creates it when it does not exist.
func Open(opts Options) (*Engine, error) {
	return open(opts, false)
}

func open(opts Options, mustExist bool) (*Engine, error) {
	e := &Engine{
		flushSem: make(chan struct{}, 1),
		bgErr:    make(chan error, 1),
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
				if err != nil {
					errCopy := err
					e.lastBgErr.Store(&errCopy)
				}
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
	e.flushed.Store(lsn)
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
		switch m.Op {
		case kvstore.OpPut:
			n := encodeKeyPrefix(e.keyBuf[:], m.Key)
			key := e.keyBuf[:n+1]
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
			n := encodeKeyPrefix(e.keyBuf[:], m.Key)
			key := e.keyBuf[:n+1]
			key[n] = suffixMeta
			encodeMeta(&e.metaBuf, m.Meta)
			if err := b.Set(key, e.metaBuf[:], nil); err != nil {
				return err
			}
		case kvstore.OpDelete:
			n := encodeKeyPrefix(e.keyBuf[:], m.Key)
			key := e.keyBuf[:n+1]
			key[n] = suffixMeta
			if err := b.Delete(key, nil); err != nil {
				return err
			}
			key[n] = suffixValue
			if err := b.Delete(key, nil); err != nil {
				return err
			}
		case kvstore.OpPutListItem:
			if m.Key.Kind != kvstore.KindList || m.ItemSeq == 0 {
				return fmt.Errorf("statestore/kvpebble: invalid list item put")
			}
			itemKey := encodeListItemKey(&e.keyBuf, m.Key, m.ItemSeq, m.ItemIDBytes())
			if err := b.Set(itemKey, m.Value, nil); err != nil {
				return err
			}
			if m.ItemIDLen > 0 {
				idKey := encodeListIDKey(&e.keyBuf, m.Key, m.ItemIDBytes())
				encodeListIDValue(&e.idValBuf, m.ItemSeq, uint32(len(m.Value)))
				if err := b.Set(idKey, e.idValBuf[:], nil); err != nil {
					return err
				}
			}
		case kvstore.OpDeleteListItem:
			if m.Key.Kind != kvstore.KindList || m.ItemSeq == 0 {
				return fmt.Errorf("statestore/kvpebble: invalid list item delete")
			}
			itemKey := encodeListItemKey(&e.keyBuf, m.Key, m.ItemSeq, m.ItemIDBytes())
			if err := b.Delete(itemKey, nil); err != nil {
				return err
			}
			if m.ItemIDLen > 0 {
				idKey := encodeListIDKey(&e.keyBuf, m.Key, m.ItemIDBytes())
				if err := b.Delete(idKey, nil); err != nil {
					return err
				}
			}
		case kvstore.OpDeleteListItems:
			if m.Key.Kind != kvstore.KindList {
				return fmt.Errorf("statestore/kvpebble: invalid list items delete")
			}
			start, end := encodeListItemsRange(&e.keyBuf, &e.keyBuf2, m.Key)
			if err := b.DeleteRange(start, end, nil); err != nil {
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

// BackgroundError returns the most recent background error reported by Pebble
// (such as a failing flush or compaction), or nil if none is active.
func (e *Engine) BackgroundError() error {
	if p := e.lastBgErr.Load(); p != nil {
		return *p
	}
	return nil
}

// Flush writes the memtable to sstables and returns an applied LSN that is
// on disk.  an Apply that runs at the same time can be in the flush or not,
// so the LSN is the one that was applied when Flush started.  when Pebble
// reports a background error before the flush completes, Flush returns that
// error with the last LSN that is known to be on disk.
func (e *Engine) Flush() (uint64, error) {
	return e.FlushContext(context.Background())
}

// FlushContext behaves like Flush while respecting ctx cancellation both when
// waiting for an in-flight flush to release serialization and while waiting
// for Pebble's flush to complete.
func (e *Engine) FlushContext(ctx context.Context) (uint64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return e.flushed.Load(), err
	}
	select {
	case e.flushSem <- struct{}{}:
	case <-ctx.Done():
		return e.flushed.Load(), ctx.Err()
	}
	defer func() { <-e.flushSem }()

	lsn := e.applied.Load()
	flushed := e.flushed.Load()
	if lsn == flushed {
		// no Apply completed after the last flush.  a flush of an empty
		// memtable still allocates a new memtable and writes the manifest.
		return lsn, nil
	}

	prevBgErr := e.lastBgErr.Load()
	// drop an error that came in before this flush started.
	select {
	case <-e.bgErr: //nolint:errcheck
	default:
	}
	done, err := e.db.AsyncFlush()
	if err != nil {
		return flushed, err
	}
	select {
	case <-done:
	case err := <-e.bgErr:
		select {
		case <-done:
			// the flush completed and the error is from a compaction.
		default:
			return flushed, fmt.Errorf("statestore/kvpebble: flush: %w", err)
		}
	case <-ctx.Done():
		select {
		case <-done:
			// the flush completed right as ctx expired.
		default:
			return flushed, ctx.Err()
		}
	}
	e.flushed.Store(lsn)
	// Clear a prior background error once a flush succeeds without any newer
	// background error arriving during the flush.
	if prevBgErr != nil {
		e.lastBgErr.CompareAndSwap(prevBgErr, nil)
	}
	return lsn, nil
}

// reader contains the key buffers and the iterator of one read.  it comes
// from readerPool so that a read does not allocate.
type reader struct {
	iter     *pebble.Iterator
	metaKey  [maxPhysKeyLen]byte
	valueKey [maxPhysKeyLen]byte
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
	n := encodeKeyPrefix(r.metaKey[:], k)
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
	n := encodeKeyPrefix(r.metaKey[:], k)
	r.metaKey[n] = suffixMeta
	copy(r.valueKey[:n], r.metaKey[:n])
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

// GetListItemSeq looks up the arrival number and value byte length of itemID
// in list k using the ID index.
func (e *Engine) GetListItemSeq(k kvstore.Key, itemID string) (uint64, uint32, bool, error) {
	r := readerPool.Get().(*reader)
	defer readerPool.Put(r)
	idKey := encodeListIDKeyString(&r.metaKey, k, itemID)

	v, closer, err := e.db.Get(idKey)
	if errors.Is(err, pebble.ErrNotFound) {
		return 0, 0, false, nil
	}
	if err != nil {
		return 0, 0, false, err
	}
	seq, valLen, err := decodeListIDValue(v)
	if err != nil {
		_ = closer.Close()
		return 0, 0, false, err
	}
	if err := closer.Close(); err != nil {
		return 0, 0, false, err
	}
	return seq, valLen, true, nil
}

// ScanListItems scans list k's items with minSeq <= seq <= maxSeq in
// ascending arrival order, stopping early when fn returns false.
func (e *Engine) ScanListItems(k kvstore.Key, minSeq, maxSeq uint64, fn func(seq uint64, itemID string, val []byte) bool) (err error) {
	if maxSeq == 0 || minSeq > maxSeq {
		return nil
	}
	r := readerPool.Get().(*reader)
	defer readerPool.Put(r)

	prefixLen := encodeKeyPrefix(r.metaKey[:], k)
	r.metaKey[prefixLen] = suffixListItem
	binary.BigEndian.PutUint64(r.metaKey[prefixLen+1:prefixLen+1+seqLen], minSeq)
	lower := r.metaKey[:prefixLen+1+seqLen]

	copy(r.valueKey[:prefixLen], r.metaKey[:prefixLen])
	var upper []byte
	if maxSeq == math.MaxUint64 {
		r.valueKey[prefixLen] = suffixListID
		upper = r.valueKey[:prefixLen+1]
	} else {
		r.valueKey[prefixLen] = suffixListItem
		binary.BigEndian.PutUint64(r.valueKey[prefixLen+1:prefixLen+1+seqLen], maxSeq+1)
		upper = r.valueKey[:prefixLen+1+seqLen]
	}

	it, err := e.db.NewIter(&pebble.IterOptions{
		LowerBound: lower,
		UpperBound: upper,
	})
	if err != nil {
		return err
	}
	defer func() {
		if cerr := it.Close(); err == nil {
			err = cerr
		}
	}()

	minItemKeyLen := prefixLen + 1 + seqLen
	for ok := it.First(); ok; ok = it.Next() {
		pk := it.Key()
		if len(pk) < minItemKeyLen || len(pk) > minItemKeyLen+kvstore.MaxPartLen || pk[prefixLen] != suffixListItem {
			return errBadKey
		}
		seq := binary.BigEndian.Uint64(pk[prefixLen+1 : minItemKeyLen])
		itemID := string(pk[minItemKeyLen:])
		v, err := it.ValueAndErr()
		if err != nil {
			return err
		}
		if !fn(seq, itemID, v) {
			break
		}
	}
	return it.Error()
}

var errNoValue = errors.New("statestore/kvpebble: meta record without a value record")

// ScanMeta calls fn for meta records in physical key order.  the cursor is
// a copy of the physical key of the last record that fn got, and the next
// call starts after all records of that key.  the scan skips over value
// records, list item records and list ID index records without reading their
// values.
func (e *Engine) ScanMeta(cursor []byte, limit int, fn func(kvstore.Key, kvstore.Meta) bool) (next []byte, err error) {
	if limit <= 0 {
		return nil, fmt.Errorf("statestore/kvpebble: scan limit %d", limit)
	}
	var lower []byte
	if cursor != nil {
		ck, suffix, err := decodeKey(cursor)
		if err != nil || suffix != suffixMeta {
			return nil, fmt.Errorf("statestore/kvpebble: scan cursor: %w", errBadKey)
		}
		lower = append([]byte(nil), cursor...)
		if ck.Kind == kvstore.KindList {
			lower[len(lower)-1] = suffixListEnd
		} else {
			lower[len(lower)-1] = suffixValue + 1
		}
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

	var skipBuf [maxPhysKeyLen]byte
	n := 0
	for ok := it.First(); ok; {
		pk := it.Key()
		k, prefixLen, suffix, err := decodeKeyPrefix(pk)
		if err != nil {
			return nil, err
		}
		switch suffix {
		case suffixMeta:
			if len(pk) != prefixLen+1 {
				return nil, errBadKey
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
			if k.Kind == kvstore.KindList {
				copy(skipBuf[:prefixLen], pk[:prefixLen])
				skipBuf[prefixLen] = suffixListEnd
				ok = it.SeekGE(skipBuf[:prefixLen+1])
			} else {
				ok = it.Next()
			}
		case suffixValue:
			if len(pk) != prefixLen+1 {
				return nil, errBadKey
			}
			ok = it.Next()
		case suffixListItem, suffixListID:
			copy(skipBuf[:prefixLen], pk[:prefixLen])
			skipBuf[prefixLen] = suffixListEnd
			ok = it.SeekGE(skipBuf[:prefixLen+1])
		default:
			return nil, errBadKey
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
