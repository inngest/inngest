package wal

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"iter"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// MaxStripes limits the number of WAL streams in one directory.
const MaxStripes = 16

const (
	stripeManifest = "wal-stripes"
	stripeTmp      = stripeManifest + ".tmp"
	stripeMagic    = "WSM1"
)

// StripeLayout owns the directory lock until all WAL files are closed.
type StripeLayout struct {
	fs        sys.FileStore
	count     int
	lock      io.Closer
	logs      []*WAL
	mu        sync.Mutex
	bound     map[uint32]int
	overrides map[uint32]int
	closed    bool
}

// Stripe uses the binding in wal-stripes for existing shards.  each new
// block of shard IDs starts one stripe later to spread the primaries.
func (l *StripeLayout) Stripe(id uint32) int {
	if i, ok := l.overrides[id]; ok {
		return i
	}
	return l.defaultStripe(id)
}

func (l *StripeLayout) defaultStripe(id uint32) int {
	k := uint64(l.count)
	n := uint64(id - 1)
	return int((n + n/k) % k)
}

// Bind saves a shard's stripe before its first WAL write.  a single WAL
// uses the original segment names and needs no mapping file.
func (l *StripeLayout) Bind(id uint32) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return ErrWALClosed
	}
	if _, ok := l.bound[id]; l.count == 1 || ok {
		return nil
	}
	l.bound[id] = l.Stripe(id)
	if err := l.save(); err != nil {
		delete(l.bound, id)
		return fmt.Errorf("bind WAL shard %d: %w", id, err)
	}
	return nil
}

// Close closes all streams before releasing wal.lock.  a second owner
// must not start recovery while a flush can still write a segment.
func (l *StripeLayout) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	l.closed = true
	var err error
	for _, w := range l.logs {
		err = errors.Join(err, w.Close())
	}
	if l.lock != nil {
		err = errors.Join(err, l.lock.Close())
	}
	return err
}

// OpenStripes opens all WALs under one directory lock.  callers must
// bind a shard before appending and close the layout at shutdown.
func OpenStripes(fs sys.FileStore, k int, opts ...Option) ([]*WAL, *StripeLayout, error) {
	if fs == nil || k < 0 || k > MaxStripes {
		return nil, nil, fmt.Errorf("wal: invalid store or stripe count %d", k)
	}
	l := &StripeLayout{fs: fs, count: max(k, 1), bound: make(map[uint32]int)}
	if l.count == 1 {
		w, err := Open(fs, opts...)
		if err != nil {
			return nil, nil, err
		}
		l.logs = []*WAL{w}
		return slices.Clone(l.logs), l, nil
	}
	if locker, ok := fs.(sys.Locker); ok {
		lock, err := locker.Lock(lockName)
		if err != nil {
			return nil, nil, fmt.Errorf("wal: lock striped directory: %w", err)
		}
		l.lock = lock
	}
	ok := false
	defer func() {
		if !ok {
			_ = l.Close()
		}
	}()
	names, err := fs.List()
	if err != nil {
		return nil, nil, fmt.Errorf("wal: list striped directory: %w", err)
	}
	fresh := !slices.Contains(names, stripeManifest)
	if !fresh {
		if err := l.readManifest(); err != nil {
			return nil, nil, fmt.Errorf("wal: %s: %w", stripeManifest, err)
		}
	}
	if err := l.validateFiles(names, fresh); err != nil {
		return nil, nil, fmt.Errorf("wal: %s: %w", stripeManifest, err)
	}
	if fresh && slices.Contains(names, stripeTmp) {
		if err := fs.Remove(stripeTmp); err != nil {
			return nil, nil, fmt.Errorf("wal: remove stale %s: %w", stripeTmp, err)
		}
		if err := fs.SyncDir(); err != nil {
			return nil, nil, fmt.Errorf("wal: sync dir after removing %s: %w", stripeTmp, err)
		}
	}
	for i := range l.count {
		w, err := Open(stripeStore{fs, stripePrefix(i)}, opts...)
		if err != nil {
			return nil, nil, fmt.Errorf("wal: open stripe %d: %w", i, err)
		}
		w.stripeCount = l.count
		l.logs = append(l.logs, w)
		// reclaim keeps at least one segment.  create it before publishing the
		// manifest so recovery can distinguish an unused stripe from a lost one.
		if fresh {
			if len(w.segments) == 0 {
				seg, err := w.createSegmentFile(1, w.clock.Now().Unix(), 0, nil)
				if err != nil {
					return nil, nil, fmt.Errorf("wal: initialize stripe %d: %w", i, err)
				}
				w.segments = append(w.segments, seg)
				w.active = seg
				w.nextSegID = 2
			} else if len(w.segments) != 1 || w.active == nil || w.active.id != 1 || w.active.recordCount != 0 || w.durableLSN != 0 || len(w.durableShards) != 0 {
				return nil, nil, fmt.Errorf("%w: stripe %d has non-empty pre-existing state without manifest", ErrCorruptSegment, i)
			}
		} else if len(w.segments) == 0 {
			return nil, nil, fmt.Errorf("%w: stripe %d has no surviving segment", ErrCorruptSegment, i)
		}
		if err := l.validate(i, w); err != nil {
			return nil, nil, err
		}
	}
	if fresh {
		if err := l.save(); err != nil {
			return nil, nil, fmt.Errorf("wal: initialize %s: %w", stripeManifest, err)
		}
	}
	ok = true
	return slices.Clone(l.logs), l, nil
}

func (l *StripeLayout) validate(index int, w *WAL) error {
	for _, ids := range []iter.Seq[uint32]{
		maps.Keys(w.durableShards), maps.Keys(w.ckpts), maps.Keys(w.committed), maps.Keys(w.forgotten),
	} {
		for id := range ids {
			if i, ok := l.bound[id]; !ok || i != index {
				return fmt.Errorf("%w: shard %d on stripe %d has no matching binding", ErrCorruptSegment, id, index)
			}
		}
	}
	return nil
}

func (l *StripeLayout) isEmptyInitialSegment(name string) error {
	f, err := l.fs.Open(name)
	if err != nil {
		return fmt.Errorf("%w: open %q: %v", ErrCorruptSegment, name, err)
	}
	defer f.Close()
	size, err := f.Size()
	if err != nil {
		return fmt.Errorf("%w: stat %q: %v", ErrCorruptSegment, name, err)
	}
	if size > SegmentHeaderSize {
		return fmt.Errorf("%w: unexpected file %q (size=%d) without manifest", ErrCorruptSegment, name, size)
	}
	hdr, valid, hdrErr := readSegmentHeader(f, 1, size)
	if hdrErr != nil {
		return fmt.Errorf("%w: unsupported segment header %q without manifest: %v", ErrCorruptSegment, name, hdrErr)
	}
	if !valid {
		// Incomplete initial-creation orphan (size <= SegmentHeaderSize with
		// torn/partial header from a crash during createSegmentFile). WAL.Open
		// removes the orphan and OpenStripes recreates segment 1.
		return nil
	}
	if size != SegmentHeaderSize || hdr.BaseLSN != 0 || len(hdr.States) != 0 {
		return fmt.Errorf("%w: unexpected non-empty segment %q without manifest", ErrCorruptSegment, name)
	}
	return nil
}

// check every stream before recovery can truncate a torn tail or rewrite a checkpoint.
func (l *StripeLayout) validateFiles(names []string, fresh bool) error {
	prefixes := make([]string, l.count)
	haveSegment := make([]bool, l.count)
	for i := range prefixes {
		prefixes[i] = stripePrefix(i)
	}
	for _, name := range names {
		if name == stripeManifest || name == stripeTmp {
			continue
		}
		if strings.HasPrefix(name, "wal-s") {
			valid := false
			isInitialSeg := false
			for i, prefix := range prefixes {
				if suffix, ok := strings.CutPrefix(name, prefix); ok {
					id, seg := parseSegmentFilename(suffix)
					haveSegment[i] = haveSegment[i] || seg
					valid = seg && suffix == segmentFilename(id) || suffix == checkpointFilename || suffix == checkpointTmpFilename
					isInitialSeg = seg && id == 1 && suffix == segmentFilename(1)
					break
				}
			}
			if !valid {
				return fmt.Errorf("%w: unexpected file %q or missing manifest", ErrCorruptSegment, name)
			}
			if fresh {
				if !isInitialSeg {
					return fmt.Errorf("%w: unexpected file %q or missing manifest", ErrCorruptSegment, name)
				}
				if err := l.isEmptyInitialSegment(name); err != nil {
					return err
				}
			}
		} else if strings.HasPrefix(name, "wal-") && strings.HasSuffix(name, ".seg") || name == checkpointFilename || name == checkpointTmpFilename {
			return fmt.Errorf("%w: single WAL file %q cannot be repartitioned", ErrCorruptSegment, name)
		}
	}
	if !fresh {
		if i := slices.Index(haveSegment, false); i >= 0 {
			return fmt.Errorf("%w: stripe %d missing all segments", ErrCorruptSegment, i)
		}
	}
	return nil
}

func (l *StripeLayout) readManifest() error {
	f, err := l.fs.Open(stripeManifest)
	if err != nil {
		return err
	}
	defer f.Close()
	size, err := f.Size()
	if err != nil {
		return err
	}
	if size < 16 || size > maxDecodableBatchRawBytes || size%8 != 0 {
		return fmt.Errorf("%w: invalid manifest size %d", ErrCorruptSegment, size)
	}
	buf := make([]byte, size)
	if _, err := readFullAt(f, buf, 0); err != nil {
		return err
	}
	get := binary.LittleEndian.Uint32
	end := len(buf) - 4
	if string(buf[:4]) != stripeMagic || get(buf[8:]) != uint32((end-12)/8) || crc32.Checksum(buf[:end], crc32cTable) != get(buf[end:]) {
		return fmt.Errorf("%w: invalid manifest header or checksum", ErrCorruptSegment)
	}
	if k := get(buf[4:]); k != uint32(l.count) {
		return fmt.Errorf("%w: directory has %d stripes, requested %d", ErrCorruptSegment, k, l.count)
	}
	for p := 12; p < end; p += 8 {
		id, i := get(buf[p:]), int(get(buf[p+4:]))
		if _, duplicate := l.bound[id]; duplicate || i < 0 || i >= l.count {
			return fmt.Errorf("%w: invalid binding of shard %d to stripe %d", ErrCorruptSegment, id, i)
		}
		// routing reads this map without a lock.  only recovery writes it.
		if i != l.defaultStripe(id) {
			if l.overrides == nil {
				l.overrides = make(map[uint32]int)
			}
			l.overrides[id] = i
		}
		l.bound[id] = i
	}
	// a previous process can exit after rename but before the directory sync.
	// persist the visible name before accepting any binding from that file.
	return l.fs.SyncDir()
}

// the checksum covers the version, stripe count and every shard binding.
// replace the complete file so a crash cannot expose a partial binding.
func (l *StripeLayout) save() error {
	if len(l.bound) > (maxDecodableBatchRawBytes-16)/8 {
		return errors.New("wal: stripe manifest full")
	}
	buf := make([]byte, 16+8*len(l.bound))
	copy(buf, stripeMagic)
	put := binary.LittleEndian.PutUint32
	put(buf[4:], uint32(l.count))
	put(buf[8:], uint32(len(l.bound)))
	for i, id := range slices.Sorted(maps.Keys(l.bound)) {
		put(buf[12+i*8:], id)
		put(buf[16+i*8:], uint32(l.bound[id]))
	}
	end := len(buf) - 4
	put(buf[end:], crc32.Checksum(buf[:end], crc32cTable))
	f, err := l.fs.Open(stripeTmp)
	if err != nil {
		return err
	}
	if err = f.Truncate(0); err == nil {
		var n int
		n, err = f.Pwrite(buf, 0)
		if err == nil && n != len(buf) {
			err = io.ErrShortWrite
		}
	}
	if err == nil {
		err = f.Fdatasync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err = l.fs.Rename(stripeTmp, stripeManifest); err != nil {
		return err
	}
	return l.fs.SyncDir()
}

// the wal-s prefix makes a single WAL reader reject this directory.
// the underlying store supplies the lock and disk space for all streams.
type stripeStore struct {
	sys.FileStore
	prefix string
}

func stripePrefix(i int) string { return fmt.Sprintf("wal-striped-%02d-", i) }

func (s stripeStore) Open(name string) (sys.File, error) { return s.FileStore.Open(s.prefix + name) }
func (s stripeStore) Remove(name string) error           { return s.FileStore.Remove(s.prefix + name) }
func (s stripeStore) Rename(oldName, newName string) error {
	return s.FileStore.Rename(s.prefix+oldName, s.prefix+newName)
}
func (s stripeStore) List() ([]string, error) {
	names, err := s.FileStore.List()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, name := range names {
		if suffix, ok := strings.CutPrefix(name, s.prefix); ok {
			out = append(out, suffix)
		}
	}
	return out, nil
}
func (s stripeStore) DiskSpace() (uint64, uint64, bool) {
	if p, ok := s.FileStore.(sys.DiskSpaceProvider); ok {
		return p.DiskSpace()
	}
	return 0, 0, false
}
