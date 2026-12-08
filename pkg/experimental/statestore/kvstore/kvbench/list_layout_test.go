package kvbench

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/bloom"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine/kvpebble"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

const (
	subSuffixMeta byte = 0
	subSuffixSeq  byte = 1
	subSuffixID   byte = 2
)

var subMarkerKey = []byte("\xffapplied-lsn")

type quietPebbleLogger struct{}

func (quietPebbleLogger) Infof(string, ...any) {}
func (quietPebbleLogger) Errorf(format string, args ...any) {
	pebble.DefaultLogger.Errorf(format, args...)
}
func (quietPebbleLogger) Fatalf(format string, args ...any) {
	pebble.DefaultLogger.Fatalf(format, args...)
}

// perItemListDB implements the fallback per-item Pebble sub-key list layout
// ([list_meta] + [list_seq] + [list_id]) using the exact same Pebble options as
// kvpebble.Engine, and tracks item-level WAL delta bytes for direct comparison
// against whole-value lists.
type perItemListDB struct {
	db       *pebble.DB
	batch    *pebble.Batch
	lsn      uint64
	walBytes int64
}

func openPerItemListDB(dir string, fs vfs.FS, cache *pebble.Cache) (*perItemListDB, error) {
	po := &pebble.Options{
		FS:                 fs,
		Cache:              cache,
		DisableWAL:         true,
		FormatMajorVersion: pebble.FormatNewest,
		Logger:             quietPebbleLogger{},
		MemTableSize:       64 << 20,
	}
	po.Levels[0].BlockSize = 32 << 10
	po.Levels[0].IndexBlockSize = 256 << 10
	po.Levels[0].FilterPolicy = bloom.FilterPolicy(10)
	po.Experimental.ValueSeparationPolicy = func() pebble.ValueSeparationPolicy {
		return pebble.ValueSeparationPolicy{
			Enabled:               true,
			MinimumSize:           16 << 10,
			MaxBlobReferenceDepth: 10,
			RewriteMinimumAge:     5 * time.Minute,
			TargetGarbageRatio:    0.20,
		}
	}
	db, err := pebble.Open(dir, po)
	if err != nil {
		return nil, err
	}
	return &perItemListDB{
		db:    db,
		batch: db.NewBatch(),
	}, nil
}

func (p *perItemListDB) Close() error {
	err := p.batch.Close()
	if cerr := p.db.Close(); err == nil {
		err = cerr
	}
	return err
}

func (p *perItemListDB) Flush() error {
	return p.db.Flush()
}

func encodeListPrefix(k kvstore.Key) []byte {
	buf := make([]byte, 0, 2+1+32+int(k.NSLen)+1+int(k.NameLen)+1)
	buf = binary.BigEndian.AppendUint16(buf, k.Slot())
	buf = append(buf, byte(k.Kind))
	buf = append(buf, k.Tenant[:]...)
	buf = append(buf, k.NS[:k.NSLen]...)
	buf = append(buf, 0)
	buf = append(buf, k.Name[:k.NameLen]...)
	buf = append(buf, 0)
	return buf
}

func encodeSubMeta(m kvstore.Meta) [40]byte {
	var b [40]byte
	binary.LittleEndian.PutUint64(b[0:8], m.Version)
	binary.LittleEndian.PutUint64(b[8:16], uint64(m.ExpiresAtMS))
	binary.LittleEndian.PutUint32(b[16:20], m.ValueLen)
	binary.LittleEndian.PutUint32(b[20:24], m.Count)
	binary.LittleEndian.PutUint64(b[24:32], m.Bytes)
	binary.LittleEndian.PutUint64(b[32:40], m.LastSeq)
	return b
}

func decodeSubMeta(b []byte) kvstore.Meta {
	return kvstore.Meta{
		Version:     binary.LittleEndian.Uint64(b[0:8]),
		ExpiresAtMS: int64(binary.LittleEndian.Uint64(b[8:16])),
		ValueLen:    binary.LittleEndian.Uint32(b[16:20]),
		Count:       binary.LittleEndian.Uint32(b[20:24]),
		Bytes:       binary.LittleEndian.Uint64(b[24:32]),
		LastSeq:     binary.LittleEndian.Uint64(b[32:40]),
	}
}

func (p *perItemListDB) getMeta(prefix []byte) (kvstore.Meta, bool, error) {
	mk := append(append([]byte(nil), prefix...), subSuffixMeta)
	v, closer, err := p.db.Get(mk)
	if errors.Is(err, pebble.ErrNotFound) {
		return kvstore.Meta{}, false, nil
	}
	if err != nil {
		return kvstore.Meta{}, false, err
	}
	m := decodeSubMeta(v)
	_ = closer.Close()
	return m, true, nil
}

func (p *perItemListDB) Push(k kvstore.Key, id string, val []byte, overwrite bool) (bool, error) {
	prefix := encodeListPrefix(k)
	meta, _, err := p.getMeta(prefix)
	if err != nil {
		return false, err
	}

	idKey := make([]byte, 0, len(prefix)+1+len(id))
	idKey = append(idKey, prefix...)
	idKey = append(idKey, subSuffixID)
	idKey = append(idKey, id...)

	var existingSeq uint64
	var existingLen uint32
	found := false
	if v, closer, err := p.db.Get(idKey); err == nil {
		existingSeq = binary.LittleEndian.Uint64(v[0:8])
		existingLen = binary.LittleEndian.Uint32(v[8:12])
		_ = closer.Close()
		found = true
	} else if !errors.Is(err, pebble.ErrNotFound) {
		return false, err
	}

	if found && !overwrite {
		return false, nil
	}

	var seq uint64
	if found {
		seq = existingSeq
		meta.Bytes = meta.Bytes - uint64(existingLen) + uint64(len(val))
	} else {
		meta.LastSeq++
		seq = meta.LastSeq
		meta.Count++
		meta.Bytes += uint64(len(val))
	}
	meta.Version++

	seqKey := make([]byte, 0, len(prefix)+1+8)
	seqKey = append(seqKey, prefix...)
	seqKey = append(seqKey, subSuffixSeq)
	seqKey = binary.BigEndian.AppendUint64(seqKey, seq)

	seqVal := make([]byte, 0, 1+len(id)+len(val))
	seqVal = append(seqVal, uint8(len(id)))
	seqVal = append(seqVal, id...)
	seqVal = append(seqVal, val...)

	var idVal [12]byte
	binary.LittleEndian.PutUint64(idVal[0:8], seq)
	binary.LittleEndian.PutUint32(idVal[8:12], uint32(len(val)))

	metaKey := append(append([]byte(nil), prefix...), subSuffixMeta)
	metaBuf := encodeSubMeta(meta)

	p.lsn++
	var lsnBuf [8]byte
	binary.LittleEndian.PutUint64(lsnBuf[:], p.lsn)

	// Account for an item-level WAL delta record: op(1) + key + meta(40) +
	// idLen(1) + id + seq(8) + valLen(4) + val.
	p.walBytes += int64(1 + len(prefix) + 40 + 1 + len(id) + 8 + 4 + len(val))

	b := p.batch
	b.Reset()
	if err := b.Set(metaKey, metaBuf[:], nil); err != nil {
		return false, err
	}
	if err := b.Set(seqKey, seqVal, nil); err != nil {
		return false, err
	}
	if err := b.Set(idKey, idVal[:], nil); err != nil {
		return false, err
	}
	if err := b.Set(subMarkerKey, lsnBuf[:], nil); err != nil {
		return false, err
	}
	if err := p.db.Apply(b, pebble.NoSync); err != nil {
		return false, err
	}
	return true, nil
}

func (p *perItemListDB) Stat(k kvstore.Key) (kvstore.ListStat, error) {
	prefix := encodeListPrefix(k)
	m, ok, err := p.getMeta(prefix)
	if err != nil || !ok {
		return kvstore.ListStat{}, err
	}
	return kvstore.ListStat{
		Count:       m.Count,
		Bytes:       m.Bytes,
		LastSeq:     m.LastSeq,
		ExpiresAtMS: m.ExpiresAtMS,
	}, nil
}

func (p *perItemListDB) Peek(k kvstore.Key, limit int) ([]kvstore.Item, error) {
	prefix := encodeListPrefix(k)
	lower := append(append([]byte(nil), prefix...), subSuffixSeq)
	upper := append(append([]byte(nil), prefix...), subSuffixSeq+1)

	it, err := p.db.NewIter(&pebble.IterOptions{
		LowerBound: lower,
		UpperBound: upper,
	})
	if err != nil {
		return nil, err
	}
	defer func() { _ = it.Close() }()

	var out []kvstore.Item
	for ok := it.First(); ok; ok = it.Next() {
		if limit > 0 && len(out) >= limit {
			break
		}
		pk := it.Key()
		seq := binary.BigEndian.Uint64(pk[len(pk)-8:])
		raw, err := it.ValueAndErr()
		if err != nil {
			return nil, err
		}
		idLen := int(raw[0])
		id := string(raw[1 : 1+idLen])
		val := bytes.Clone(raw[1+idLen:])
		out = append(out, kvstore.Item{
			ID:    id,
			Seq:   seq,
			Value: val,
		})
	}
	if err := it.Error(); err != nil {
		return nil, err
	}
	return out, nil
}

func (p *perItemListDB) Remove(k kvstore.Key, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	prefix := encodeListPrefix(k)
	meta, ok, err := p.getMeta(prefix)
	if err != nil || !ok {
		return err
	}

	b := p.batch
	b.Reset()
	removed := 0
	var walDelta int64
	for _, id := range ids {
		idKey := make([]byte, 0, len(prefix)+1+len(id))
		idKey = append(idKey, prefix...)
		idKey = append(idKey, subSuffixID)
		idKey = append(idKey, id...)

		v, closer, err := p.db.Get(idKey)
		if errors.Is(err, pebble.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		seq := binary.LittleEndian.Uint64(v[0:8])
		valLen := binary.LittleEndian.Uint32(v[8:12])
		_ = closer.Close()

		seqKey := make([]byte, 0, len(prefix)+1+8)
		seqKey = append(seqKey, prefix...)
		seqKey = append(seqKey, subSuffixSeq)
		seqKey = binary.BigEndian.AppendUint64(seqKey, seq)

		if err := b.Delete(idKey, nil); err != nil {
			return err
		}
		if err := b.Delete(seqKey, nil); err != nil {
			return err
		}
		meta.Count--
		meta.Bytes -= uint64(valLen)
		removed++
		walDelta += int64(1 + len(id))
	}
	if removed == 0 {
		return nil
	}

	metaKey := append(append([]byte(nil), prefix...), subSuffixMeta)
	if meta.Count == 0 {
		if err := b.Delete(metaKey, nil); err != nil {
			return err
		}
	} else {
		meta.Version++
		metaBuf := encodeSubMeta(meta)
		if err := b.Set(metaKey, metaBuf[:], nil); err != nil {
			return err
		}
	}

	p.lsn++
	var lsnBuf [8]byte
	binary.LittleEndian.PutUint64(lsnBuf[:], p.lsn)
	if err := b.Set(subMarkerKey, lsnBuf[:], nil); err != nil {
		return err
	}
	// Item-level remove WAL record: op(1) + key + meta(40) + id list.
	p.walBytes += int64(1+len(prefix)+40) + walDelta
	return p.db.Apply(b, pebble.NoSync)
}

type listBenchRow struct {
	Workload      string
	Layout        string
	LogicalBytes  int64
	WALBytes      int64
	VFSTotalBytes int64
	VFSSSTBytes   int64
	VFSBlobBytes  int64
	WallTime      time.Duration
	PushSum       LatencySummary
	OverwriteSum  LatencySummary
	StatSum       LatencySummary
	PeekSum       LatencySummary
	RemoveSum     LatencySummary
}

func makeListKey(ns, name string) kvstore.Key {
	var tenant [32]byte
	tenant[0] = 1
	k, err := kvstore.NewKey(tenant, kvstore.KindList, ns, name)
	if err != nil {
		panic(err)
	}
	return k
}

func runInboxWholeValue(t *testing.T, items, itemBytes int) listBenchRow {
	t.Helper()
	ctx := context.Background()
	cfs := NewCountingFS(vfs.Default)
	cache := pebble.NewCache(256 << 20)
	defer cache.Unref()

	eng, err := kvpebble.Open(kvpebble.Options{
		Dir:   t.TempDir(),
		FS:    cfs,
		Cache: cache,
	})
	if err != nil {
		t.Fatalf("kvpebble.Open: %v", err)
	}
	defer func() { _ = eng.Close() }()

	tr, err := NewTableRunner(TableRunnerOptions{
		Engine: eng,
		Clock:  sys.NewRealClock(),
	})
	if err != nil {
		t.Fatalf("NewTableRunner: %v", err)
	}
	defer func() { _ = tr.Close() }()

	pool := NewPayloadPool(101, itemBytes)
	key := makeListKey("loop_inbox", "inbox-4mib")
	pushRec := NewLatencyRecorder(items)
	statRec := NewLatencyRecorder(1)
	peekRec := NewLatencyRecorder(1)
	remRec := NewLatencyRecorder(5)

	cfs.Reset()
	tr.Log().ResetCounters()
	start := time.Now()

	ids := make([]string, items)
	for i := 0; i < items; i++ {
		ids[i] = fmt.Sprintf("item-%04d", i)
		t0 := time.Now()
		added, err := tr.Push(ctx, kvstore.PushReq{
			Key: key,
			Item: kvstore.Item{
				ID:    ids[i],
				Value: pool.Slice(itemBytes, uint64(i)),
			},
			MaxItems: items + 10,
			MaxBytes: int64(items*itemBytes) + 1<<20,
			TTL:      time.Hour,
		})
		pushRec.Record(time.Since(t0))
		if err != nil || !added {
			t.Fatalf("whole Push %d: added=%v err=%v", i, added, err)
		}
	}

	t0 := time.Now()
	st, err := tr.Stat(ctx, key)
	statRec.Record(time.Since(t0))
	if err != nil || int(st.Count) != items {
		t.Fatalf("whole Stat: st=%+v err=%v", st, err)
	}

	t0 = time.Now()
	peeked, err := tr.Peek(ctx, key, 10, kvstore.NoMaxSeq)
	peekRec.Record(time.Since(t0))
	if err != nil || len(peeked) != 10 {
		t.Fatalf("whole Peek(10): len=%d err=%v", len(peeked), err)
	}

	batchSize := items / 5
	for b := 0; b < 5; b++ {
		t0 = time.Now()
		if err := tr.Remove(ctx, kvstore.RemoveReq{
			Key: key,
			IDs: ids[b*batchSize : (b+1)*batchSize],
			TTL: time.Hour,
		}); err != nil {
			t.Fatalf("whole Remove batch %d: %v", b, err)
		}
		remRec.Record(time.Since(t0))
	}

	if _, err := eng.Flush(); err != nil {
		t.Fatalf("whole Flush: %v", err)
	}
	wall := time.Since(start)
	vs := cfs.Stats()

	return listBenchRow{
		Workload:      fmt.Sprintf("loop_inbox (%d x %d KiB)", items, itemBytes>>10),
		Layout:        "whole-value",
		LogicalBytes:  int64(items * itemBytes),
		WALBytes:      tr.Log().WALBytes(),
		VFSTotalBytes: vs.WrittenTotal,
		VFSSSTBytes:   vs.WrittenSST,
		VFSBlobBytes:  vs.WrittenBlob,
		WallTime:      wall,
		PushSum:       pushRec.Summary(),
		StatSum:       statRec.Summary(),
		PeekSum:       peekRec.Summary(),
		RemoveSum:     remRec.Summary(),
	}
}

func runInboxPerItem(t *testing.T, items, itemBytes int) listBenchRow {
	t.Helper()
	cfs := NewCountingFS(vfs.Default)
	cache := pebble.NewCache(256 << 20)
	defer cache.Unref()

	db, err := openPerItemListDB(t.TempDir(), cfs, cache)
	if err != nil {
		t.Fatalf("openPerItemListDB: %v", err)
	}
	defer func() { _ = db.Close() }()

	pool := NewPayloadPool(101, itemBytes)
	key := makeListKey("loop_inbox", "inbox-4mib")
	pushRec := NewLatencyRecorder(items)
	statRec := NewLatencyRecorder(1)
	peekRec := NewLatencyRecorder(1)
	remRec := NewLatencyRecorder(5)

	cfs.Reset()
	db.walBytes = 0
	start := time.Now()

	ids := make([]string, items)
	for i := 0; i < items; i++ {
		ids[i] = fmt.Sprintf("item-%04d", i)
		t0 := time.Now()
		added, err := db.Push(key, ids[i], pool.Slice(itemBytes, uint64(i)), false)
		pushRec.Record(time.Since(t0))
		if err != nil || !added {
			t.Fatalf("per-item Push %d: added=%v err=%v", i, added, err)
		}
	}

	t0 := time.Now()
	st, err := db.Stat(key)
	statRec.Record(time.Since(t0))
	if err != nil || int(st.Count) != items {
		t.Fatalf("per-item Stat: st=%+v err=%v", st, err)
	}

	t0 = time.Now()
	peeked, err := db.Peek(key, 10)
	peekRec.Record(time.Since(t0))
	if err != nil || len(peeked) != 10 {
		t.Fatalf("per-item Peek(10): len=%d err=%v", len(peeked), err)
	}

	batchSize := items / 5
	for b := 0; b < 5; b++ {
		t0 = time.Now()
		if err := db.Remove(key, ids[b*batchSize:(b+1)*batchSize]); err != nil {
			t.Fatalf("per-item Remove batch %d: %v", b, err)
		}
		remRec.Record(time.Since(t0))
	}

	if err := db.Flush(); err != nil {
		t.Fatalf("per-item Flush: %v", err)
	}
	wall := time.Since(start)
	vs := cfs.Stats()

	return listBenchRow{
		Workload:      fmt.Sprintf("loop_inbox (%d x %d KiB)", items, itemBytes>>10),
		Layout:        "per-item",
		LogicalBytes:  int64(items * itemBytes),
		WALBytes:      db.walBytes,
		VFSTotalBytes: vs.WrittenTotal,
		VFSSSTBytes:   vs.WrittenSST,
		VFSBlobBytes:  vs.WrittenBlob,
		WallTime:      wall,
		PushSum:       pushRec.Summary(),
		StatSum:       statRec.Summary(),
		PeekSum:       peekRec.Summary(),
		RemoveSum:     remRec.Summary(),
	}
}

func runScopeIdxWholeValue(t *testing.T, items, overwrites, itemBytes int) listBenchRow {
	t.Helper()
	ctx := context.Background()
	cfs := NewCountingFS(vfs.Default)
	cache := pebble.NewCache(256 << 20)
	defer cache.Unref()

	eng, err := kvpebble.Open(kvpebble.Options{
		Dir:   t.TempDir(),
		FS:    cfs,
		Cache: cache,
	})
	if err != nil {
		t.Fatalf("kvpebble.Open: %v", err)
	}
	defer func() { _ = eng.Close() }()

	tr, err := NewTableRunner(TableRunnerOptions{
		Engine: eng,
		Clock:  sys.NewRealClock(),
	})
	if err != nil {
		t.Fatalf("NewTableRunner: %v", err)
	}
	defer func() { _ = tr.Close() }()

	pool := NewPayloadPool(202, itemBytes)
	key := makeListKey("loop_scope_idx", "scope-1000")
	pushRec := NewLatencyRecorder(items)
	owRec := NewLatencyRecorder(overwrites)
	peekRec := NewLatencyRecorder(1)

	cfs.Reset()
	tr.Log().ResetCounters()
	start := time.Now()

	ids := make([]string, items)
	for i := 0; i < items; i++ {
		ids[i] = fmt.Sprintf("loop-%06d", i)
		t0 := time.Now()
		added, err := tr.Push(ctx, kvstore.PushReq{
			Key: key,
			Item: kvstore.Item{
				ID:    ids[i],
				Value: pool.Slice(itemBytes, uint64(i)),
			},
			MaxItems: items + 10,
			MaxBytes: int64(items*itemBytes) + 1<<20,
			TTL:      time.Hour,
		})
		pushRec.Record(time.Since(t0))
		if err != nil || !added {
			t.Fatalf("whole scope Push %d: added=%v err=%v", i, added, err)
		}
	}

	for i := 0; i < overwrites; i++ {
		idx := (i * 7) % items
		t0 := time.Now()
		added, err := tr.Push(ctx, kvstore.PushReq{
			Key: key,
			Item: kvstore.Item{
				ID:    ids[idx],
				Value: pool.Slice(itemBytes, uint64(items+i)),
			},
			Overwrite: true,
			MaxItems:  items + 10,
			MaxBytes:  int64(items*itemBytes) + 1<<20,
			TTL:       time.Hour,
		})
		owRec.Record(time.Since(t0))
		if err != nil || !added {
			t.Fatalf("whole scope Overwrite %d: added=%v err=%v", i, added, err)
		}
	}

	t0 := time.Now()
	peeked, err := tr.Peek(ctx, key, 0, kvstore.NoMaxSeq)
	peekRec.Record(time.Since(t0))
	if err != nil || len(peeked) != items {
		t.Fatalf("whole scope Peek(0): len=%d err=%v", len(peeked), err)
	}

	if _, err := eng.Flush(); err != nil {
		t.Fatalf("whole scope Flush: %v", err)
	}
	wall := time.Since(start)
	vs := cfs.Stats()

	return listBenchRow{
		Workload:      fmt.Sprintf("loop_scope_idx (%d x %d KiB + %d OW)", items, itemBytes>>10, overwrites),
		Layout:        "whole-value",
		LogicalBytes:  int64((items + overwrites) * itemBytes),
		WALBytes:      tr.Log().WALBytes(),
		VFSTotalBytes: vs.WrittenTotal,
		VFSSSTBytes:   vs.WrittenSST,
		VFSBlobBytes:  vs.WrittenBlob,
		WallTime:      wall,
		PushSum:       pushRec.Summary(),
		OverwriteSum:  owRec.Summary(),
		PeekSum:       peekRec.Summary(),
	}
}

func runScopeIdxPerItem(t *testing.T, items, overwrites, itemBytes int) listBenchRow {
	t.Helper()
	cfs := NewCountingFS(vfs.Default)
	cache := pebble.NewCache(256 << 20)
	defer cache.Unref()

	db, err := openPerItemListDB(t.TempDir(), cfs, cache)
	if err != nil {
		t.Fatalf("openPerItemListDB: %v", err)
	}
	defer func() { _ = db.Close() }()

	pool := NewPayloadPool(202, itemBytes)
	key := makeListKey("loop_scope_idx", "scope-1000")
	pushRec := NewLatencyRecorder(items)
	owRec := NewLatencyRecorder(overwrites)
	peekRec := NewLatencyRecorder(1)

	cfs.Reset()
	db.walBytes = 0
	start := time.Now()

	ids := make([]string, items)
	for i := 0; i < items; i++ {
		ids[i] = fmt.Sprintf("loop-%06d", i)
		t0 := time.Now()
		added, err := db.Push(key, ids[i], pool.Slice(itemBytes, uint64(i)), false)
		pushRec.Record(time.Since(t0))
		if err != nil || !added {
			t.Fatalf("per-item scope Push %d: added=%v err=%v", i, added, err)
		}
	}

	for i := 0; i < overwrites; i++ {
		idx := (i * 7) % items
		t0 := time.Now()
		added, err := db.Push(key, ids[idx], pool.Slice(itemBytes, uint64(items+i)), true)
		owRec.Record(time.Since(t0))
		if err != nil || !added {
			t.Fatalf("per-item scope Overwrite %d: added=%v err=%v", i, added, err)
		}
	}

	t0 := time.Now()
	peeked, err := db.Peek(key, 0)
	peekRec.Record(time.Since(t0))
	if err != nil || len(peeked) != items {
		t.Fatalf("per-item scope Peek(0): len=%d err=%v", len(peeked), err)
	}

	if err := db.Flush(); err != nil {
		t.Fatalf("per-item scope Flush: %v", err)
	}
	wall := time.Since(start)
	vs := cfs.Stats()

	return listBenchRow{
		Workload:      fmt.Sprintf("loop_scope_idx (%d x %d KiB + %d OW)", items, itemBytes>>10, overwrites),
		Layout:        "per-item",
		LogicalBytes:  int64((items + overwrites) * itemBytes),
		WALBytes:      db.walBytes,
		VFSTotalBytes: vs.WrittenTotal,
		VFSSSTBytes:   vs.WrittenSST,
		VFSBlobBytes:  vs.WrittenBlob,
		WallTime:      wall,
		PushSum:       pushRec.Summary(),
		OverwriteSum:  owRec.Summary(),
		PeekSum:       peekRec.Summary(),
	}
}

// TestPerItemListSmoke verifies kvengine.Table Push and Remove achieve
// per-item WAL write amplification (<= 1.25x logical bytes, matching the
// 1.0x-1.1x per-item model) on both loop_inbox and loop_scope_idx workloads.
func TestPerItemListSmoke(t *testing.T) {
	tblInbox := runInboxWholeValue(t, 50, 16<<10)
	refInbox := runInboxPerItem(t, 50, 16<<10)
	inboxWA := float64(tblInbox.WALBytes) / float64(tblInbox.LogicalBytes)
	t.Logf("loop_inbox table WAL WA=%.3fx (%d / %d, ref=%.3fx)",
		inboxWA, tblInbox.WALBytes, tblInbox.LogicalBytes, float64(refInbox.WALBytes)/float64(refInbox.LogicalBytes))
	if inboxWA > 1.25 {
		t.Fatalf("table inbox WAL write amp %.3fx > 1.25x (%d / %d, ref=%d)",
			inboxWA, tblInbox.WALBytes, tblInbox.LogicalBytes, refInbox.WALBytes)
	}

	tblScope := runScopeIdxWholeValue(t, 100, 25, 2<<10)
	refScope := runScopeIdxPerItem(t, 100, 25, 2<<10)
	scopeWA := float64(tblScope.WALBytes) / float64(tblScope.LogicalBytes)
	t.Logf("loop_scope_idx table WAL WA=%.3fx (%d / %d, ref=%.3fx)",
		scopeWA, tblScope.WALBytes, tblScope.LogicalBytes, float64(refScope.WALBytes)/float64(refScope.LogicalBytes))
	if scopeWA > 1.25 {
		t.Fatalf("table scope WAL write amp %.3fx > 1.25x (%d / %d, ref=%d)",
			scopeWA, tblScope.WALBytes, tblScope.LogicalBytes, refScope.WALBytes)
	}
}

func fmtMiB(b int64) string {
	return fmt.Sprintf("%.2f MiB", float64(b)/(1024.0*1024.0))
}

func fmtDurPair(s LatencySummary) string {
	if s.Count == 0 {
		return "—"
	}
	return fmt.Sprintf("%s / %s", s.P50.Round(time.Microsecond), s.P99.Round(time.Microsecond))
}

// TestMeasureListLayout compares whole-value lists (kvengine.Table + listcodec
// on kvpebble.Engine) vs per-item Pebble sub-keys across loop_inbox (4 MiB)
// and loop_scope_idx (1,000 items x 1 KiB and 4 KiB).
//
// Run explicitly:
//
//	go test -v -timeout 10m -run TestMeasureListLayout ./pkg/statestore/kvstore/kvbench/
func TestMeasureListLayout(t *testing.T) {
	requireExplicitRun(t, "TestMeasureListLayout")

	rows := []listBenchRow{
		runInboxWholeValue(t, 50, 80<<10),
		runInboxPerItem(t, 50, 80<<10),
		runScopeIdxWholeValue(t, 1000, 200, 1<<10),
		runScopeIdxPerItem(t, 1000, 200, 1<<10),
		runScopeIdxWholeValue(t, 1000, 200, 4<<10),
		runScopeIdxPerItem(t, 1000, 200, 4<<10),
	}

	var sb strings.Builder
	sb.WriteString("\n### Whole-Value vs Per-Item List Layout Measurement\n")
	sb.WriteString("| Workload | Layout | Logical | WAL Written (WA) | Pebble VFS (SST / Blob) | Pebble WA | Wall | Push p50/p99 | OW p50/p99 | Stat | Peek | Remove p50/p99 |\n")
	sb.WriteString("|---|---|---:|---:|---:|---:|---:|---|---|---|---|---|\n")
	for _, r := range rows {
		walWA := float64(r.WALBytes) / float64(r.LogicalBytes)
		vfsWA := float64(r.VFSTotalBytes) / float64(r.LogicalBytes)
		statStr := "—"
		if r.StatSum.Count > 0 {
			statStr = r.StatSum.P50.Round(time.Nanosecond).String()
		}
		peekStr := "—"
		if r.PeekSum.Count > 0 {
			peekStr = r.PeekSum.P50.Round(time.Microsecond).String()
		}
		fmt.Fprintf(&sb,
			"| %s | %s | %s | %s (%.1fx) | %s (%s / %s) | %.2fx | %s | %s | %s | %s | %s | %s |\n",
			r.Workload, r.Layout,
			fmtMiB(r.LogicalBytes),
			fmtMiB(r.WALBytes), walWA,
			fmtMiB(r.VFSTotalBytes), fmtMiB(r.VFSSSTBytes), fmtMiB(r.VFSBlobBytes),
			vfsWA,
			r.WallTime.Round(time.Millisecond),
			fmtDurPair(r.PushSum),
			fmtDurPair(r.OverwriteSum),
			statStr,
			peekStr,
			fmtDurPair(r.RemoveSum),
		)
	}
	t.Log(sb.String())
}
