package engine

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/oklog/ulid/v2"
)

var (
	// ErrCorruptAuxSpill is returned when the header, the trailer or an entry
	// page of an aux spill segment fails its size or CRC32C check.
	ErrCorruptAuxSpill = errors.New("statestore/engine: corrupt aux spill segment")

	// ErrAuxSpillClosed is returned when operating on a closed auxSpillStore.
	ErrAuxSpillClosed = errors.New("statestore/engine: aux spill store closed")
)

// a segment file is one header page, then the entry pages sorted by key, then
// the trailer pages.  the trailer has the first key of each entry page and
// then the bloom filter words, and the header has the trailer CRC32C.  open
// reads only the header and the trailer, so each entry page has its own CRC32C
// that every lookup and compaction read checks.
const (
	auxSpillPageSize       = 4096
	auxSpillEntrySize      = 48
	auxSpillEntriesPerPage = auxSpillPageSize / auxSpillEntrySize // 85 entries; 16B trailing pad
	// auxSpillPageCRCOff is the offset of the page CRC32C in the 16-byte pad
	// after the last entry slot.  the CRC32C covers all bytes before it.
	auxSpillPageCRCOff = auxSpillEntriesPerPage * auxSpillEntrySize
	auxSpillVersion    = uint16(2)

	auxSpillKindIdem  uint16 = 1
	auxSpillKindClaim uint16 = 2

	auxSpillFlagIdemTombstone uint8 = 1 << 0
	auxSpillFlagClaimReleased uint8 = 1 << 0

	// aligned 256 KiB I/O chunks for segment writes, trailer reads and
	// compaction reads.
	auxSpillChunkPages = 64

	// Compact Bloom filter: 16 bits/entry (~0.046% FPR/segment, ~1.1% combined
	// across 24 hourly segments) with k = 11 Kirsch-Mitzenmacher probes.
	auxBloomBitsPerEntry = 16
	auxBloomProbes       = 11

	// auxSpillMaxSegments caps the maximum number of live spill segments per kind
	// (24 hourly expiry buckets + up to 4 staging segments in the current hour).
	// Exceeding this cap triggers automatic newest-prefix compaction so Create
	// and ClaimFinalization never probe unbounded segment lists.
	auxSpillMaxSegments  = 28
	auxSpillHourBucketMS = int64(3_600_000)

	auxSpillIdemPrefix  = "aux-idem-"
	auxSpillClaimPrefix = "aux-claim-"
	auxSpillSegSuffix   = ".seg"
	auxSpillTmpSuffix   = ".tmp"
	// auxSpillLockName is the sys.Locker lock that openAuxSpillStore takes.
	auxSpillLockName = "aux.lock"
)

var auxSpillMagic = [4]byte{'I', 'A', 'U', 'X'}

var auxSpillPagePool = sync.Pool{
	New: func() any {
		return new([auxSpillPageSize]byte)
	},
}

// AuxSpillStats reports point-in-time occupancy, Bloom filter efficiency, disk
// I/O, and expiry GC metrics for an auxSpillStore.
type AuxSpillStats struct {
	IdemSegments  int
	ClaimSegments int
	IdemEntries   int64
	ClaimEntries  int64
	BloomBytes    int64
	DiskBytes     int64
	// BloomChecks and BloomHits count the bloom filter probes of LookupIdem and
	// LookupClaim only.  MayContainIdem and MayContainClaim do not count,
	// because a shared counter there slows every Create under parallel load.
	BloomChecks uint64
	BloomHits   uint64
	// DiskReads counts the entry pages that lookups read.
	DiskReads           uint64
	ExpiredFilesRemoved uint64
}

// spilledIdemEntry represents a single idempotency record or tombstone persisted
// in an immutable aux-idem spill segment.
type spilledIdemEntry struct {
	Key         [16]byte
	RunID       ulid.ULID
	ExpiresAtMS int64
	IsTombstone bool
}

// spilledClaimEntry represents a single finalization claim (or release marker)
// persisted in an immutable aux-claim spill segment.
type spilledClaimEntry struct {
	Key         [16]byte
	Token       uint64
	ExpiresAtMS int64
	IsReleased  bool
}

// auxBloom is a compact, pointer-free Bloom filter (~10 bits/entry, k=7 probes)
// using Kirsch-Mitzenmacher double hashing directly over the uniform 128-bit
// key digest with zero extra hashing.
type auxBloom struct {
	words   []uint64
	numBits uint64
}

// auxBloomWords returns the number of 64-bit words in the bloom filter of a
// segment with entryCount entries.
func auxBloomWords(entryCount int) int {
	if entryCount < 1 {
		entryCount = 1
	}
	return (entryCount*auxBloomBitsPerEntry + 63) / 64
}

func newAuxBloom(entryCount int) auxBloom {
	numWords := auxBloomWords(entryCount)
	return auxBloom{
		words:   make([]uint64, numWords),
		numBits: uint64(numWords) * 64,
	}
}

func (b *auxBloom) Add(key [16]byte) {
	if b.numBits == 0 {
		return
	}
	h1 := binary.LittleEndian.Uint64(key[0:8])
	h2 := binary.LittleEndian.Uint64(key[8:16]) | 1
	m := b.numBits
	h := h1
	for i := 0; i < auxBloomProbes; i++ {
		bit := h % m
		b.words[bit>>6] |= 1 << (bit & 63)
		h += h2
	}
}

func (b *auxBloom) MayContain(key [16]byte) bool {
	if b.numBits == 0 {
		return false
	}
	h1 := binary.LittleEndian.Uint64(key[0:8])
	h2 := binary.LittleEndian.Uint64(key[8:16]) | 1
	m := b.numBits
	h := h1
	for i := 0; i < auxBloomProbes; i++ {
		bit := h % m
		if b.words[bit>>6]&(1<<(bit&63)) == 0 {
			return false
		}
		h += h2
	}
	return true
}

func (b *auxBloom) Bytes() int64 {
	return int64(len(b.words)) * 8
}

type auxSpillHeader struct {
	Kind                uint16
	SegID               uint64
	EntryCount          uint32
	DataPageCount       uint32
	MinExpiresAtMS      int64
	MaxExpiresAtMS      int64
	MaxToken            uint64
	TrailerCRC32C       uint32
	SpillWatermarkExpMS int64
}

func encodeAuxSpillHeader(page *[auxSpillPageSize]byte, h auxSpillHeader) {
	clear(page[:])
	copy(page[0:4], auxSpillMagic[:])
	binary.LittleEndian.PutUint16(page[4:6], auxSpillVersion)
	binary.LittleEndian.PutUint16(page[6:8], h.Kind)
	binary.LittleEndian.PutUint64(page[8:16], h.SegID)
	binary.LittleEndian.PutUint32(page[16:20], h.EntryCount)
	binary.LittleEndian.PutUint32(page[20:24], h.DataPageCount)
	binary.LittleEndian.PutUint64(page[24:32], uint64(h.MinExpiresAtMS))
	binary.LittleEndian.PutUint64(page[32:40], uint64(h.MaxExpiresAtMS))
	binary.LittleEndian.PutUint64(page[40:48], h.MaxToken)
	binary.LittleEndian.PutUint32(page[48:52], h.TrailerCRC32C)
	binary.LittleEndian.PutUint64(page[52:60], uint64(h.SpillWatermarkExpMS))
	hdrCRC := crc32.Checksum(page[0:60], castagnoliTable)
	binary.LittleEndian.PutUint32(page[60:64], hdrCRC)
}

func decodeAuxSpillHeader(page []byte, expectedKind uint16, expectedSegID uint64, fileSize int64, name string) (auxSpillHeader, error) {
	if len(page) != auxSpillPageSize {
		return auxSpillHeader{}, fmt.Errorf("%w: %s: short header page (%d bytes)", ErrCorruptAuxSpill, name, len(page))
	}
	gotCRC := binary.LittleEndian.Uint32(page[60:64])
	wantCRC := crc32.Checksum(page[0:60], castagnoliTable)
	if gotCRC != wantCRC {
		return auxSpillHeader{}, fmt.Errorf("%w: %s: header crc32c mismatch (got 0x%08x, want 0x%08x)", ErrCorruptAuxSpill, name, gotCRC, wantCRC)
	}
	if !bytes.Equal(page[0:4], auxSpillMagic[:]) {
		return auxSpillHeader{}, fmt.Errorf("%w: %s: invalid magic %q", ErrCorruptAuxSpill, name, page[0:4])
	}
	ver := binary.LittleEndian.Uint16(page[4:6])
	if ver != auxSpillVersion {
		return auxSpillHeader{}, fmt.Errorf("%w: %s: unsupported version %d", ErrCorruptAuxSpill, name, ver)
	}
	kind := binary.LittleEndian.Uint16(page[6:8])
	if kind != expectedKind {
		return auxSpillHeader{}, fmt.Errorf("%w: %s: kind mismatch (got %d, want %d)", ErrCorruptAuxSpill, name, kind, expectedKind)
	}
	segID := binary.LittleEndian.Uint64(page[8:16])
	if segID != expectedSegID {
		return auxSpillHeader{}, fmt.Errorf("%w: %s: segID mismatch (got %d, want %d)", ErrCorruptAuxSpill, name, segID, expectedSegID)
	}
	entryCount := binary.LittleEndian.Uint32(page[16:20])
	dataPageCount := binary.LittleEndian.Uint32(page[20:24])
	if entryCount == 0 {
		return auxSpillHeader{}, fmt.Errorf("%w: %s: zero entry count", ErrCorruptAuxSpill, name)
	}
	expectedPages := (uint64(entryCount) + auxSpillEntriesPerPage - 1) / auxSpillEntriesPerPage
	if uint64(dataPageCount) != expectedPages {
		return auxSpillHeader{}, fmt.Errorf("%w: %s: data page count mismatch (got %d, want %d)", ErrCorruptAuxSpill, name, dataPageCount, expectedPages)
	}
	expectedSize := auxSpillFileSize(int(entryCount), dataPageCount)
	if fileSize != expectedSize {
		return auxSpillHeader{}, fmt.Errorf("%w: %s: file size mismatch (got %d, want %d)", ErrCorruptAuxSpill, name, fileSize, expectedSize)
	}
	minExp := int64(binary.LittleEndian.Uint64(page[24:32]))
	maxExp := int64(binary.LittleEndian.Uint64(page[32:40]))
	if minExp > maxExp {
		return auxSpillHeader{}, fmt.Errorf("%w: %s: minExpiresAtMS (%d) > maxExpiresAtMS (%d)", ErrCorruptAuxSpill, name, minExp, maxExp)
	}
	spillWatermarkExpMS := int64(binary.LittleEndian.Uint64(page[52:60]))
	if spillWatermarkExpMS < 0 {
		return auxSpillHeader{}, fmt.Errorf("%w: %s: negative spillWatermarkExpMS (%d)", ErrCorruptAuxSpill, name, spillWatermarkExpMS)
	}
	return auxSpillHeader{
		Kind:                kind,
		SegID:               segID,
		EntryCount:          entryCount,
		DataPageCount:       dataPageCount,
		MinExpiresAtMS:      minExp,
		MaxExpiresAtMS:      maxExp,
		MaxToken:            binary.LittleEndian.Uint64(page[40:48]),
		TrailerCRC32C:       binary.LittleEndian.Uint32(page[48:52]),
		SpillWatermarkExpMS: spillWatermarkExpMS,
	}, nil
}

// auxSpillTrailerPages returns the number of trailer pages after the entry
// pages of a segment.
func auxSpillTrailerPages(entryCount int, dataPageCount uint32) uint32 {
	n := int64(dataPageCount)*16 + int64(auxBloomWords(entryCount))*8
	return uint32((n + auxSpillPageSize - 1) / auxSpillPageSize)
}

func auxSpillFileSize(entryCount int, dataPageCount uint32) int64 {
	return int64(1+dataPageCount+auxSpillTrailerPages(entryCount, dataPageCount)) * auxSpillPageSize
}

// encodeAuxSpillTrailer fills buf with the trailer bytes that start at offset
// pos of the trailer.  the fence keys come first, then the bloom words, then
// zeros to the page boundary.  pos and len(buf) must be multiples of 16.
func encodeAuxSpillTrailer(buf []byte, pos int, fences [][16]byte, words []uint64) {
	clear(buf)
	fenceEnd := len(fences) * 16
	wordEnd := fenceEnd + len(words)*8
	for i := 0; i < len(buf) && pos+i < wordEnd; {
		if p := pos + i; p < fenceEnd {
			copy(buf[i:i+16], fences[p/16][:])
			i += 16
		} else {
			binary.LittleEndian.PutUint64(buf[i:i+8], words[(p-fenceEnd)/8])
			i += 8
		}
	}
}

// decodeAuxSpillTrailer is the inverse of encodeAuxSpillTrailer.
func decodeAuxSpillTrailer(buf []byte, pos int, fences [][16]byte, words []uint64) {
	fenceEnd := len(fences) * 16
	wordEnd := fenceEnd + len(words)*8
	for i := 0; i < len(buf) && pos+i < wordEnd; {
		if p := pos + i; p < fenceEnd {
			copy(fences[p/16][:], buf[i:i+16])
			i += 16
		} else {
			words[(p-fenceEnd)/8] = binary.LittleEndian.Uint64(buf[i : i+8])
			i += 8
		}
	}
}

// sealAuxSpillPage writes the CRC32C of an entry page into its pad.
func sealAuxSpillPage(page []byte) {
	binary.LittleEndian.PutUint32(page[auxSpillPageCRCOff:], crc32.Checksum(page[:auxSpillPageCRCOff], castagnoliTable))
}

// checkAuxSpillPage returns ErrCorruptAuxSpill when an entry page does not
// match its CRC32C.  without it a flipped bit gives a wrong run ID, a wrong
// claim token or a missed key.
func checkAuxSpillPage(page []byte, name string, pageIdx int) error {
	got := binary.LittleEndian.Uint32(page[auxSpillPageCRCOff:])
	want := crc32.Checksum(page[:auxSpillPageCRCOff], castagnoliTable)
	if got != want {
		return fmt.Errorf("%w: %s: page %d crc32c mismatch (got 0x%08x, want 0x%08x)", ErrCorruptAuxSpill, name, pageIdx, got, want)
	}
	return nil
}

func encodeIdemEntry(dst []byte, e spilledIdemEntry) {
	copy(dst[0:16], e.Key[:])
	copy(dst[16:32], e.RunID[:])
	binary.LittleEndian.PutUint64(dst[32:40], uint64(e.ExpiresAtMS))
	var flags uint8
	if e.IsTombstone {
		flags |= auxSpillFlagIdemTombstone
	}
	dst[40] = flags
	clear(dst[41:48])
}

func decodeIdemEntry(src []byte) spilledIdemEntry {
	var e spilledIdemEntry
	copy(e.Key[:], src[0:16])
	copy(e.RunID[:], src[16:32])
	e.ExpiresAtMS = int64(binary.LittleEndian.Uint64(src[32:40]))
	e.IsTombstone = src[40]&auxSpillFlagIdemTombstone != 0
	return e
}

func encodeClaimEntry(dst []byte, e spilledClaimEntry) {
	copy(dst[0:16], e.Key[:])
	binary.LittleEndian.PutUint64(dst[16:24], e.Token)
	binary.LittleEndian.PutUint64(dst[24:32], uint64(e.ExpiresAtMS))
	var flags uint8
	if e.IsReleased {
		flags |= auxSpillFlagClaimReleased
	}
	dst[32] = flags
	clear(dst[33:48])
}

func decodeClaimEntry(src []byte) spilledClaimEntry {
	var e spilledClaimEntry
	copy(e.Key[:], src[0:16])
	e.Token = binary.LittleEndian.Uint64(src[16:24])
	e.ExpiresAtMS = int64(binary.LittleEndian.Uint64(src[24:32]))
	e.IsReleased = src[32]&auxSpillFlagClaimReleased != 0
	return e
}

func auxSpillSegFileName(kind uint16, segID uint64, tmp bool) string {
	prefix := auxSpillIdemPrefix
	if kind == auxSpillKindClaim {
		prefix = auxSpillClaimPrefix
	}
	suffix := auxSpillSegSuffix
	if tmp {
		suffix = auxSpillTmpSuffix
	}
	return fmt.Sprintf("%s%08d%s", prefix, segID, suffix)
}

func isAuxSpillTmpName(name string) bool {
	if !strings.HasSuffix(name, auxSpillTmpSuffix) {
		return false
	}
	return strings.HasPrefix(name, auxSpillIdemPrefix) || strings.HasPrefix(name, auxSpillClaimPrefix)
}

func parseAuxSpillSegName(name string) (kind uint16, segID uint64, ok bool) {
	if !strings.HasSuffix(name, auxSpillSegSuffix) {
		return 0, 0, false
	}
	var numStr string
	switch {
	case strings.HasPrefix(name, auxSpillIdemPrefix):
		kind = auxSpillKindIdem
		numStr = name[len(auxSpillIdemPrefix) : len(name)-len(auxSpillSegSuffix)]
	case strings.HasPrefix(name, auxSpillClaimPrefix):
		kind = auxSpillKindClaim
		numStr = name[len(auxSpillClaimPrefix) : len(name)-len(auxSpillSegSuffix)]
	default:
		return 0, 0, false
	}
	if len(numStr) == 0 {
		return 0, 0, false
	}
	for i := 0; i < len(numStr); i++ {
		if numStr[i] < '0' || numStr[i] > '9' {
			return 0, 0, false
		}
	}
	id, err := strconv.ParseUint(numStr, 10, 64)
	if err != nil {
		return 0, 0, false
	}
	return kind, id, true
}

// auxSpillSegment represents one immutable, 4 KiB page-aligned sorted segment
// on disk together with its in-RAM Bloom filter and sparse 4 KiB fence index.
type auxSpillSegment struct {
	kind                uint16
	segID               uint64
	name                string
	entryCount          uint32
	dataPageCount       uint32
	minExpiresAtMS      int64
	maxExpiresAtMS      int64
	diskBytes           int64
	maxToken            uint64
	spillWatermarkExpMS int64
	bloom               auxBloom
	fenceKeys           [][16]byte // fenceKeys[i] = first key on data page i

	file sys.File

	// Reader pin tracking for lock-free single-Pread lookups while allowing
	// PruneExpired and compaction to deterministically wait for short-lived
	// in-flight readers before closing and removing a retired segment.
	//
	// snapshotPins tracks long-lived PinSegments holds (catchup snapshot
	// streaming). Compaction and PruneExpired skip segments with
	// snapshotPins > 0 instead of blocking under spill/lifecycle locks.
	readers      atomic.Int32
	snapshotPins atomic.Int32
	retired      atomic.Bool
	drainOnce    sync.Once
	drained      chan struct{}
}

func (seg *auxSpillSegment) unpin() {
	if seg.readers.Add(-1) == 0 && seg.retired.Load() {
		seg.drainOnce.Do(func() {
			close(seg.drained)
		})
	}
}

func (seg *auxSpillSegment) entriesInPage(pageIdx int) int {
	if pageIdx < int(seg.dataPageCount)-1 {
		return auxSpillEntriesPerPage
	}
	return int(seg.entryCount) - pageIdx*auxSpillEntriesPerPage
}

// locatePage finds the exact data page index that could contain key using the
// sparse fence index. Returns (-1, false) when key < fenceKeys[0].
func (seg *auxSpillSegment) locatePage(key [16]byte) (int, bool) {
	if len(seg.fenceKeys) == 0 {
		return -1, false
	}
	idx := sort.Search(len(seg.fenceKeys), func(i int) bool {
		return bytes.Compare(seg.fenceKeys[i][:], key[:]) > 0
	})
	if idx == 0 {
		return -1, false
	}
	return idx - 1, true
}

// locatePageRange returns the inclusive range [firstPage, lastPage] of data
// pages that may contain entries with Key == key when multiple entries share
// the same key (for example, distinct claim tokens in a claim segment).
func (seg *auxSpillSegment) locatePageRange(key [16]byte) (int, int, bool) {
	if len(seg.fenceKeys) == 0 {
		return -1, -1, false
	}
	hiIdx := sort.Search(len(seg.fenceKeys), func(i int) bool {
		return bytes.Compare(seg.fenceKeys[i][:], key[:]) > 0
	})
	if hiIdx == 0 {
		return -1, -1, false
	}
	lastPage := hiIdx - 1
	loIdx := sort.Search(hiIdx, func(i int) bool {
		return bytes.Compare(seg.fenceKeys[i][:], key[:]) >= 0
	})
	firstPage := loIdx - 1
	if firstPage < 0 {
		firstPage = 0
	}
	return firstPage, lastPage, true
}

// auxSpillStore persists spilled idempotency and finalization-claim batches in
// immutable 4 KiB page-aligned sorted NVMe segments with in-RAM Bloom filters
// and sparse 4 KiB fence indexes for single-Pread lookups and O(1) whole-file
// expiry pruning.
type auxSpillStore struct {
	fs    sys.FileStore
	lock  io.Closer // auxSpillLockName on fs, nil when fs is not a sys.Locker
	clock sys.Clock

	closeMu sync.Mutex
	writeMu sync.Mutex // serializes SpillIdem, SpillClaims, and prefix compaction (never held on Lookup)

	mu                 sync.RWMutex
	closed             bool
	nextSegID          uint64
	idemWatermarkExpMS int64
	idemSegs           []*auxSpillSegment // sorted by segID descending (newest first)
	claimSegs          []*auxSpillSegment // sorted by segID descending (newest first)

	// Tracks in-flight Spill, Lookup, and PruneExpired operations so Close()
	// waits for all active I/O before closing remaining file handles.
	opWG sync.WaitGroup

	bloomChecks         atomic.Uint64
	bloomHits           atomic.Uint64
	diskReads           atomic.Uint64
	expiredFilesRemoved atomic.Uint64
	idemGen             atomic.Uint64
	claimGen            atomic.Uint64
	maxClaimToken       uint64
}

// openAuxSpillStore opens or recovers an auxSpillStore backed by fs.  it
// deletes leftover aux-*.tmp files and expired segments.  each live segment
// loads its bloom filter and fence keys from its trailer, so open reads only
// the header page and the trailer and never the entry pages.
//
// when fs implements sys.Locker, open takes the lock "aux.lock" until Close.
// a second open on the same directory returns an error that wraps
// sys.ErrLocked, because two stores delete each other's segments.
func openAuxSpillStore(fs sys.FileStore, clock sys.Clock) (*auxSpillStore, error) {
	if clock == nil {
		clock = sys.NewRealClock()
	}
	return openAuxSpillStoreWithCutoff(fs, clock, clock.NowMS())
}

// openAuxSpillStoreWithCutoff opens or recovers an auxSpillStore backed by fs.
// When pruneCutoffMS > 0, segments with MaxExpiresAtMS <= pruneCutoffMS are
// deleted on open; when pruneCutoffMS == 0, all valid segments are loaded so
// clock-skewed replicas never drop live entries on restart.
func openAuxSpillStoreWithCutoff(fs sys.FileStore, clock sys.Clock, pruneCutoffMS int64) (*auxSpillStore, error) {
	if fs == nil {
		return nil, errors.New("statestore/engine: aux spill store requires non-nil FileStore")
	}
	if clock == nil {
		clock = sys.NewRealClock()
	}

	var lock io.Closer
	if l, ok := fs.(sys.Locker); ok {
		var err error
		if lock, err = l.Lock(auxSpillLockName); err != nil {
			return nil, fmt.Errorf("statestore/engine: another aux spill store is open on this directory: %w", err)
		}
	}

	s := &auxSpillStore{
		fs:        fs,
		lock:      lock,
		clock:     clock,
		nextSegID: 1,
	}

	closeAll := func() {
		if s.lock != nil {
			_ = s.lock.Close()
		}
		for _, seg := range s.idemSegs {
			if seg.file != nil {
				_ = seg.file.Close()
			}
		}
		for _, seg := range s.claimSegs {
			if seg.file != nil {
				_ = seg.file.Close()
			}
		}
	}

	names, err := fs.List()
	if err != nil {
		closeAll()
		return nil, fmt.Errorf("statestore/engine: list aux spill dir: %w", err)
	}

	nowMS := pruneCutoffMS
	var maxSegID uint64
	dirDirty := false

	for _, name := range names {
		if isAuxSpillTmpName(name) {
			if rmErr := fs.Remove(name); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				closeAll()
				return nil, fmt.Errorf("statestore/engine: remove orphan aux spill tmp %s: %w", name, rmErr)
			}
			dirDirty = true
			continue
		}

		kind, segID, ok := parseAuxSpillSegName(name)
		if !ok {
			continue
		}
		if segID > maxSegID {
			maxSegID = segID
		}

		seg, expired, loadErr := loadAuxSpillSegment(fs, name, kind, segID, nowMS)
		if loadErr != nil {
			closeAll()
			return nil, loadErr
		}
		if expired {
			if rmErr := fs.Remove(name); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				closeAll()
				return nil, fmt.Errorf("statestore/engine: remove expired aux spill segment %s: %w", name, rmErr)
			}
			s.expiredFilesRemoved.Add(1)
			dirDirty = true
			continue
		}

		if kind == auxSpillKindIdem {
			s.idemSegs = append(s.idemSegs, seg)
			if seg.spillWatermarkExpMS > s.idemWatermarkExpMS {
				s.idemWatermarkExpMS = seg.spillWatermarkExpMS
			}
		} else {
			s.claimSegs = append(s.claimSegs, seg)
			if seg.maxToken > s.maxClaimToken {
				s.maxClaimToken = seg.maxToken
			}
		}
	}

	s.idemGen.Store(uint64(len(s.idemSegs)))
	s.claimGen.Store(uint64(len(s.claimSegs)))

	if maxSegID >= s.nextSegID {
		s.nextSegID = maxSegID + 1
	}

	// Order newest-to-oldest (descending segID) so newer tombstones/releases win.
	sort.Slice(s.idemSegs, func(i, j int) bool {
		return s.idemSegs[i].segID > s.idemSegs[j].segID
	})
	sort.Slice(s.claimSegs, func(i, j int) bool {
		return s.claimSegs[i].segID > s.claimSegs[j].segID
	})

	if dirDirty || len(s.idemSegs) > 0 || len(s.claimSegs) > 0 {
		if syncErr := fs.SyncDir(); syncErr != nil {
			closeAll()
			return nil, fmt.Errorf("statestore/engine: sync aux spill dir on open: %w", syncErr)
		}
	}

	return s, nil
}

func loadAuxSpillSegment(fs sys.FileStore, name string, expectedKind uint16, expectedSegID uint64, nowMS int64) (*auxSpillSegment, bool, error) {
	f, err := fs.Open(name)
	if err != nil {
		return nil, false, fmt.Errorf("statestore/engine: open aux spill segment %s: %w", name, err)
	}
	closeOnErr := true
	defer func() {
		if closeOnErr {
			_ = f.Close()
		}
	}()

	sz, err := f.Size()
	if err != nil {
		return nil, false, fmt.Errorf("statestore/engine: stat aux spill segment %s: %w", name, err)
	}
	if sz < auxSpillPageSize || sz%auxSpillPageSize != 0 {
		return nil, false, fmt.Errorf("%w: %s: unaligned or truncated size %d", ErrCorruptAuxSpill, name, sz)
	}

	var hdrPage [auxSpillPageSize]byte
	n, err := f.Pread(hdrPage[:], 0)
	if err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, false, fmt.Errorf("%w: %s: short header read (%d bytes)", ErrCorruptAuxSpill, name, n)
		}
		return nil, false, fmt.Errorf("statestore/engine: read aux spill header %s: %w", name, err)
	}
	if n != auxSpillPageSize {
		return nil, false, fmt.Errorf("%w: %s: short header read (%d bytes)", ErrCorruptAuxSpill, name, n)
	}

	hdr, err := decodeAuxSpillHeader(hdrPage[:], expectedKind, expectedSegID, sz, name)
	if err != nil {
		return nil, false, err
	}

	if nowMS > 0 && hdr.MaxExpiresAtMS <= nowMS {
		return nil, true, nil
	}

	bloom := newAuxBloom(int(hdr.EntryCount))
	fenceKeys := make([][16]byte, hdr.DataPageCount)
	trailerPages := auxSpillTrailerPages(int(hdr.EntryCount), hdr.DataPageCount)
	chunkBuf := make([]byte, int(min(trailerPages, auxSpillChunkPages))*auxSpillPageSize)

	var trailerCRC uint32
	for page := uint32(0); page < trailerPages; {
		pagesToRead := min(trailerPages-page, auxSpillChunkPages)
		buf := chunkBuf[:int(pagesToRead)*auxSpillPageSize]
		off := int64(1+hdr.DataPageCount+page) * auxSpillPageSize

		n, readErr := f.Pread(buf, off)
		if readErr != nil {
			if errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF) {
				return nil, false, fmt.Errorf("%w: %s: truncated trailer read at offset %d (%d/%d bytes)", ErrCorruptAuxSpill, name, off, n, len(buf))
			}
			return nil, false, fmt.Errorf("statestore/engine: read aux spill trailer %s at %d: %w", name, off, readErr)
		}
		if n != len(buf) {
			return nil, false, fmt.Errorf("%w: %s: short trailer read at offset %d (%d/%d bytes)", ErrCorruptAuxSpill, name, off, n, len(buf))
		}

		trailerCRC = crc32.Update(trailerCRC, castagnoliTable, buf)
		decodeAuxSpillTrailer(buf, int(page)*auxSpillPageSize, fenceKeys, bloom.words)
		page += pagesToRead
	}

	if trailerCRC != hdr.TrailerCRC32C {
		return nil, false, fmt.Errorf("%w: %s: trailer crc32c mismatch (got 0x%08x, want 0x%08x)", ErrCorruptAuxSpill, name, trailerCRC, hdr.TrailerCRC32C)
	}

	closeOnErr = false
	return &auxSpillSegment{
		kind:                hdr.Kind,
		segID:               hdr.SegID,
		name:                name,
		entryCount:          hdr.EntryCount,
		dataPageCount:       hdr.DataPageCount,
		minExpiresAtMS:      hdr.MinExpiresAtMS,
		maxExpiresAtMS:      hdr.MaxExpiresAtMS,
		diskBytes:           sz,
		maxToken:            hdr.MaxToken,
		spillWatermarkExpMS: hdr.SpillWatermarkExpMS,
		bloom:               bloom,
		fenceKeys:           fenceKeys,
		file:                f,
		drained:             make(chan struct{}),
	}, false, nil
}

// SpillIdem writes a deduplicated, sorted batch of idempotency entries as a
// new durable 4 KiB-aligned immutable segment, carrying forward the existing
// durable spill watermark. Duplicate keys within the batch resolve via
// newer-run wins, then tombstone-wins for the same run.
func (s *auxSpillStore) SpillIdem(entries []spilledIdemEntry) error {
	return s.SpillIdemWithWatermark(entries, 0)
}

// SpillIdemWithWatermark writes a deduplicated, sorted batch of idempotency
// entries as a new durable 4 KiB-aligned immutable segment and stamps its header
// with at least watermarkExpMS (never regressing below the current durable
// watermark so pruning older expired segments preserves the watermark).
func (s *auxSpillStore) SpillIdemWithWatermark(entries []spilledIdemEntry, watermarkExpMS int64) error {
	if len(entries) == 0 {
		return nil
	}
	if watermarkExpMS < 0 {
		watermarkExpMS = 0
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	segID, err := s.beginSpill()
	if err != nil {
		return err
	}
	defer s.opWG.Done()

	sorted := dedupeAndSortIdem(entries)
	if len(sorted) > math.MaxUint32 {
		return fmt.Errorf("statestore/engine: aux spill idem batch too large (%d)", len(sorted))
	}

	minExp := sorted[0].ExpiresAtMS
	maxExp := sorted[0].ExpiresAtMS
	for i := 1; i < len(sorted); i++ {
		if sorted[i].ExpiresAtMS < minExp {
			minExp = sorted[i].ExpiresAtMS
		}
		if sorted[i].ExpiresAtMS > maxExp {
			maxExp = sorted[i].ExpiresAtMS
		}
	}

	stampedWatermark := max(watermarkExpMS, s.IdemWatermarkExpMS())
	seg, err := s.writeSegment(auxSpillKindIdem, segID, len(sorted), minExp, maxExp, 0, stampedWatermark, func(i int, dst []byte) [16]byte {
		encodeIdemEntry(dst, sorted[i])
		return sorted[i].Key
	})
	if err != nil {
		return err
	}

	s.insertSegment(seg)
	return s.maybeCompactWriteLocked(auxSpillKindIdem, 0)
}

// SpillClaims writes a deduplicated, sorted batch of finalization claims as a
// new durable 4 KiB-aligned immutable segment. Entries are deduplicated by
// (Key, Token), preserving IsReleased overrides for each token, and sorted by
// (Key ascending, Token descending).
func (s *auxSpillStore) SpillClaims(entries []spilledClaimEntry) error {
	if len(entries) == 0 {
		return nil
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	segID, err := s.beginSpill()
	if err != nil {
		return err
	}
	defer s.opWG.Done()

	sorted := dedupeAndSortClaims(entries)
	if len(sorted) > math.MaxUint32 {
		return fmt.Errorf("statestore/engine: aux spill claim batch too large (%d)", len(sorted))
	}

	minExp := sorted[0].ExpiresAtMS
	maxExp := sorted[0].ExpiresAtMS
	maxToken := sorted[0].Token
	for i := 1; i < len(sorted); i++ {
		if sorted[i].ExpiresAtMS < minExp {
			minExp = sorted[i].ExpiresAtMS
		}
		if sorted[i].ExpiresAtMS > maxExp {
			maxExp = sorted[i].ExpiresAtMS
		}
		maxToken = max(maxToken, sorted[i].Token)
	}

	seg, err := s.writeSegment(auxSpillKindClaim, segID, len(sorted), minExp, maxExp, maxToken, 0, func(i int, dst []byte) [16]byte {
		encodeClaimEntry(dst, sorted[i])
		return sorted[i].Key
	})
	if err != nil {
		return err
	}

	s.insertSegment(seg)
	return s.maybeCompactWriteLocked(auxSpillKindClaim, 0)
}

// maybeCompactWriteLocked bounds live segment fan-out to <= auxSpillMaxSegments
// by merging a newest contiguous prefix [0..k) into one freshly written sorted
// segment with segID > segs[0].segID. Merging only a newest prefix preserves
// exact segID precedence (tombstone/release overrides) and crash-atomicity at
// every syscall boundary. Caller must hold s.writeMu and an s.opWG reference.
func (s *auxSpillStore) maybeCompactWriteLocked(kind uint16, nowMS int64) error {
	for {
		s.mu.RLock()
		if s.closed {
			s.mu.RUnlock()
			return nil
		}
		segs := s.idemSegs
		if kind == auxSpillKindClaim {
			segs = s.claimSegs
		}
		if len(segs) <= auxSpillMaxSegments {
			s.mu.RUnlock()
			return nil
		}

		// Count leading segments not pinned by a catchup snapshot. Compaction
		// never retires snapshot-pinned segments so spills cannot block on
		// long-lived snapshot streams under writeMu/opWG.
		unpinnedPrefix := 0
		for unpinnedPrefix < len(segs) && segs[unpinnedPrefix].snapshotPins.Load() == 0 {
			unpinnedPrefix++
		}
		if unpinnedPrefix < 2 {
			s.mu.RUnlock()
			return nil
		}

		// First prefer merging all newest contiguous segments sharing the same
		// 1-hour expiry bucket so O(1) whole-file hourly expiry GC stays crisp.
		hour0 := segs[0].maxExpiresAtMS / auxSpillHourBucketMS
		k := 1
		for k < unpinnedPrefix && segs[k].maxExpiresAtMS/auxSpillHourBucketMS == hour0 {
			k++
		}
		// If the newest hour bucket only has 1 segment (or merging it still
		// leaves > auxSpillMaxSegments), extend the prefix just enough to drop
		// the count back within auxSpillMaxSegments, bounded by unpinnedPrefix.
		minNeed := len(segs) - auxSpillMaxSegments + 1
		if k < minNeed {
			k = minNeed
		}
		if k > unpinnedPrefix {
			k = unpinnedPrefix
		}
		if k < 2 {
			k = 2
		}
		s.mu.RUnlock()

		compacted, err := s.compactPrefix(kind, k, nowMS)
		if err != nil {
			return err
		}
		if !compacted {
			return nil
		}
	}
}

// compactPrefixWriteLocked merges the newest k segments of kind into a single
// freshly written sorted segment with segID > targets[0].segID. Caller must
// hold s.writeMu.
func (s *auxSpillStore) compactPrefixWriteLocked(kind uint16, k int, nowMS int64) error {
	_, err := s.compactPrefix(kind, k, nowMS)
	return err
}

func (s *auxSpillStore) compactPrefix(kind uint16, k int, nowMS int64) (bool, error) {
	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return false, ErrAuxSpillClosed
	}
	segs := s.idemSegs
	if kind == auxSpillKindClaim {
		segs = s.claimSegs
	}
	if k > len(segs) {
		k = len(segs)
	}
	if k < 2 {
		s.mu.RUnlock()
		return false, nil
	}
	for i := 0; i < k; i++ {
		if segs[i].snapshotPins.Load() > 0 {
			s.mu.RUnlock()
			return false, nil
		}
	}
	fullCompaction := k == len(segs)
	targets := make([]*auxSpillSegment, k)
	for i := 0; i < k; i++ {
		segs[i].readers.Add(1)
		targets[i] = segs[i]
	}
	s.mu.RUnlock()

	var (
		newSeg          *auxSpillSegment
		droppedReleased bool
		err             error
	)
	if kind == auxSpillKindIdem {
		newSeg, err = s.buildMergedIdemSegment(targets, nowMS)
	} else {
		newSeg, droppedReleased, err = s.buildMergedClaimSegment(targets, nowMS, fullCompaction)
	}
	for _, seg := range targets {
		seg.unpin()
	}
	if err != nil {
		return false, err
	}

	// Atomically replace targets in s.idemSegs / s.claimSegs with newSeg
	// (or remove them all if every merged entry had expired or been released).
	targetSet := make(map[uint64]struct{}, len(targets))
	for _, seg := range targets {
		targetSet[seg.segID] = struct{}{}
	}
	var retired []*auxSpillSegment
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		if newSeg != nil && newSeg.file != nil {
			_ = newSeg.file.Close()
		}
		return false, ErrAuxSpillClosed
	}
	// Re-check snapshot pins under the exclusive lock in case PinSegments
	// raced with buildMerged*. Abort replacement cleanly so pinned files stay
	// intact and compaction never blocks on a snapshot stream.
	for _, seg := range targets {
		if seg.snapshotPins.Load() > 0 {
			s.mu.Unlock()
			if newSeg != nil {
				if newSeg.file != nil {
					_ = newSeg.file.Close()
					newSeg.file = nil
				}
				rmErr := s.fs.Remove(newSeg.name)
				if rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
					return false, fmt.Errorf("statestore/engine: remove aborted compacted aux spill %s: %w", newSeg.name, rmErr)
				}
				if rmErr == nil {
					if syncErr := s.fs.SyncDir(); syncErr != nil {
						return false, fmt.Errorf("statestore/engine: sync dir after aborting compacted aux spill %s: %w", newSeg.name, syncErr)
					}
				}
			}
			return false, nil
		}
	}
	replace := func(cur []*auxSpillSegment) []*auxSpillSegment {
		next := make([]*auxSpillSegment, 0, len(cur)-len(targets)+1)
		if newSeg != nil {
			next = append(next, newSeg)
		}
		for _, seg := range cur {
			if _, drop := targetSet[seg.segID]; drop {
				seg.retired.Store(true)
				retired = append(retired, seg)
				continue
			}
			next = append(next, seg)
		}
		sort.Slice(next, func(i, j int) bool {
			return next[i].segID > next[j].segID
		})
		return next
	}
	if kind == auxSpillKindIdem {
		s.idemSegs = replace(s.idemSegs)
		if newSeg != nil && newSeg.spillWatermarkExpMS > s.idemWatermarkExpMS {
			s.idemWatermarkExpMS = newSeg.spillWatermarkExpMS
		}
		s.idemGen.Add(1)
	} else {
		s.claimSegs = replace(s.claimSegs)
		s.claimGen.Add(1)
		if newSeg != nil && newSeg.maxToken > s.maxClaimToken {
			s.maxClaimToken = newSeg.maxToken
		}
	}
	s.mu.Unlock()

	// Wait off s.mu for any short-lived in-flight readers on replaced segments
	// and close their handles before unlinking files oldest-to-newest.
	sort.Slice(retired, func(i, j int) bool {
		return retired[i].segID < retired[j].segID
	})
	for _, seg := range retired {
		if seg.readers.Load() > 0 {
			<-seg.drained
		}
		if seg.file != nil {
			_ = seg.file.Close()
			seg.file = nil
		}
	}
	// When a full claim compaction dropped IsReleased tombstones, sync after
	// each older segment removal and abort immediately on SyncDir failure so a
	// crash or reordered unlink can never remove a newer release tombstone
	// while an older active segment remains.
	needsSync := false
	var firstRmErr error
	for i, seg := range retired {
		rmErr := s.fs.Remove(seg.name)
		if rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			if firstRmErr == nil {
				firstRmErr = fmt.Errorf("statestore/engine: remove compacted aux spill %s: %w", seg.name, rmErr)
			}
			if droppedReleased {
				break
			}
			continue
		}
		if rmErr == nil {
			needsSync = true
			if droppedReleased && i < len(retired)-1 {
				if err := s.fs.SyncDir(); err != nil {
					return true, fmt.Errorf("statestore/engine: sync dir after removing compacted aux spill %s: %w", seg.name, err)
				}
				needsSync = false
			}
		}
	}
	if needsSync {
		if err := s.fs.SyncDir(); err != nil {
			return true, fmt.Errorf("statestore/engine: sync dir after aux spill compaction: %w", err)
		}
	}
	if firstRmErr != nil {
		return true, firstRmErr
	}
	return true, nil
}

func (s *auxSpillStore) readAllRawEntries(seg *auxSpillSegment, onEntry func(raw []byte)) error {
	if seg.dataPageCount == 0 || seg.entryCount == 0 {
		return nil
	}
	chunkPages := int(seg.dataPageCount)
	if chunkPages > auxSpillChunkPages {
		chunkPages = auxSpillChunkPages
	}
	buf := make([]byte, chunkPages*auxSpillPageSize)
	for p := 0; p < int(seg.dataPageCount); p += chunkPages {
		nPages := int(seg.dataPageCount) - p
		if nPages > chunkPages {
			nPages = chunkPages
		}
		readBuf := buf[:nPages*auxSpillPageSize]
		off := int64(1+p) * auxSpillPageSize
		n, err := seg.file.Pread(readBuf, off)
		if err != nil {
			return fmt.Errorf("statestore/engine: compact read %s@%d: %w", seg.name, off, err)
		}
		if n != len(readBuf) {
			return fmt.Errorf("%w: compact short read %s@%d (%d/%d)", ErrCorruptAuxSpill, seg.name, off, n, len(readBuf))
		}
		for lp := 0; lp < nPages; lp++ {
			page := readBuf[lp*auxSpillPageSize : (lp+1)*auxSpillPageSize]
			if err := checkAuxSpillPage(page, seg.name, p+lp); err != nil {
				return err
			}
			nEnt := seg.entriesInPage(p + lp)
			for i := 0; i < nEnt; i++ {
				onEntry(page[i*auxSpillEntrySize : (i+1)*auxSpillEntrySize])
			}
		}
	}
	return nil
}

func (s *auxSpillStore) buildMergedIdemSegment(targets []*auxSpillSegment, nowMS int64) (*auxSpillSegment, error) {
	totalCap := 0
	for _, seg := range targets {
		totalCap += int(seg.entryCount)
	}
	entries := make([]spilledIdemEntry, 0, totalCap)
	// Read oldest-to-newest so dedupeAndSortIdem preserves newest precedence.
	for i := len(targets) - 1; i >= 0; i-- {
		if err := s.readAllRawEntries(targets[i], func(raw []byte) {
			ent := decodeIdemEntry(raw)
			if nowMS == 0 || ent.ExpiresAtMS > nowMS {
				entries = append(entries, ent)
			}
		}); err != nil {
			return nil, err
		}
	}
	if len(entries) == 0 {
		return nil, nil
	}
	sorted := dedupeAndSortIdem(entries)
	minExp, maxExp := sorted[0].ExpiresAtMS, sorted[0].ExpiresAtMS
	for i := 1; i < len(sorted); i++ {
		if sorted[i].ExpiresAtMS < minExp {
			minExp = sorted[i].ExpiresAtMS
		}
		if sorted[i].ExpiresAtMS > maxExp {
			maxExp = sorted[i].ExpiresAtMS
		}
	}
	stampedWatermark := s.IdemWatermarkExpMS()
	for _, seg := range targets {
		if seg.spillWatermarkExpMS > stampedWatermark {
			stampedWatermark = seg.spillWatermarkExpMS
		}
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, ErrAuxSpillClosed
	}
	segID := s.nextSegID
	s.nextSegID++
	s.mu.Unlock()

	return s.writeSegment(auxSpillKindIdem, segID, len(sorted), minExp, maxExp, 0, stampedWatermark, func(i int, dst []byte) [16]byte {
		encodeIdemEntry(dst, sorted[i])
		return sorted[i].Key
	})
}

func (s *auxSpillStore) buildMergedClaimSegment(targets []*auxSpillSegment, nowMS int64, dropReleased bool) (*auxSpillSegment, bool, error) {
	totalCap := 0
	for _, seg := range targets {
		totalCap += int(seg.entryCount)
	}
	entries := make([]spilledClaimEntry, 0, totalCap)
	// Read oldest-to-newest so SliceStable in dedupeAndSortClaims resolves
	// duplicate (Key, Token) pairs with newest-entry precedence and sticky
	// IsReleased tombstones.
	for i := len(targets) - 1; i >= 0; i-- {
		if err := s.readAllRawEntries(targets[i], func(raw []byte) {
			ent := decodeClaimEntry(raw)
			if nowMS == 0 || ent.ExpiresAtMS > nowMS {
				entries = append(entries, ent)
			}
		}); err != nil {
			return nil, false, err
		}
	}
	if len(entries) == 0 {
		return nil, false, nil
	}
	sorted := dedupeAndSortClaims(entries)
	droppedReleased := false
	if dropReleased {
		// Full compaction of all claim segments: no older uncompacted segment
		// exists to hold an unreleased copy of a released (Key, Token).
		kept := sorted[:0]
		for _, ent := range sorted {
			if ent.IsReleased {
				droppedReleased = true
				continue
			}
			kept = append(kept, ent)
		}
		sorted = kept
	}
	if len(sorted) == 0 {
		return nil, droppedReleased, nil
	}
	minExp, maxExp := sorted[0].ExpiresAtMS, sorted[0].ExpiresAtMS
	maxToken := sorted[0].Token
	for i := 1; i < len(sorted); i++ {
		if sorted[i].ExpiresAtMS < minExp {
			minExp = sorted[i].ExpiresAtMS
		}
		if sorted[i].ExpiresAtMS > maxExp {
			maxExp = sorted[i].ExpiresAtMS
		}
		maxToken = max(maxToken, sorted[i].Token)
	}
	for _, seg := range targets {
		maxToken = max(maxToken, seg.maxToken)
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, false, ErrAuxSpillClosed
	}
	segID := s.nextSegID
	s.nextSegID++
	s.mu.Unlock()

	seg, err := s.writeSegment(auxSpillKindClaim, segID, len(sorted), minExp, maxExp, maxToken, 0, func(i int, dst []byte) [16]byte {
		encodeClaimEntry(dst, sorted[i])
		return sorted[i].Key
	})
	if err != nil {
		return nil, false, err
	}
	return seg, droppedReleased, nil
}

func dedupeAndSortIdem(entries []spilledIdemEntry) []spilledIdemEntry {
	cp := make([]spilledIdemEntry, len(entries))
	copy(cp, entries)
	sort.SliceStable(cp, func(i, j int) bool {
		return bytes.Compare(cp[i].Key[:], cp[j].Key[:]) < 0
	})
	out := cp[:0]
	for i := 0; i < len(cp); {
		best := cp[i]
		j := i + 1
		for j < len(cp) && cp[j].Key == best.Key {
			cand := cp[j]
			if cand.RunID != best.RunID {
				// SliceStable preserves oldest-to-newest order: a newer run
				// (e.g. after expiry/reuse) always supersedes an older run's entry.
				best = cand
			} else if cand.IsTombstone || !best.IsTombstone {
				// Same RunID: newer entry wins without downgrading an active
				// tombstone back to live.
				best = cand
			}
			j++
		}
		out = append(out, best)
		i = j
	}
	return out
}

func dedupeAndSortClaims(entries []spilledClaimEntry) []spilledClaimEntry {
	cp := make([]spilledClaimEntry, len(entries))
	copy(cp, entries)
	sort.SliceStable(cp, func(i, j int) bool {
		if cmp := bytes.Compare(cp[i].Key[:], cp[j].Key[:]); cmp != 0 {
			return cmp < 0
		}
		// Deterministic descending token order within a key so lookups inspect
		// newer tokens before older tokens for the same key.
		return cp[i].Token > cp[j].Token
	})
	out := cp[:0]
	for i := 0; i < len(cp); {
		best := cp[i]
		j := i + 1
		for j < len(cp) && cp[j].Key == best.Key && cp[j].Token == best.Token {
			cand := cp[j]
			// Deduplicate per (Key, Token) in oldest-to-newest order:
			// IsReleased is sticky so an active entry cannot un-release a token,
			// and the release tombstone keeps the maximum expiry so it outlives
			// any older copy of that token.
			switch {
			case cand.IsReleased:
				exp := max(best.ExpiresAtMS, cand.ExpiresAtMS)
				best = cand
				best.ExpiresAtMS = exp
			case best.IsReleased:
				if cand.ExpiresAtMS > best.ExpiresAtMS {
					best.ExpiresAtMS = cand.ExpiresAtMS
				}
			default:
				best = cand
			}
			j++
		}
		out = append(out, best)
		i = j
	}
	return out
}

func (s *auxSpillStore) beginSpill() (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, ErrAuxSpillClosed
	}
	s.opWG.Add(1)
	id := s.nextSegID
	s.nextSegID++
	return id, nil
}

func (s *auxSpillStore) insertSegment(seg *auxSpillSegment) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if seg.kind == auxSpillKindIdem {
		s.idemSegs = insertSegmentDesc(s.idemSegs, seg)
		if seg.spillWatermarkExpMS > s.idemWatermarkExpMS {
			s.idemWatermarkExpMS = seg.spillWatermarkExpMS
		}
		s.idemGen.Add(1)
	} else {
		s.claimSegs = insertSegmentDesc(s.claimSegs, seg)
		if seg.maxToken > s.maxClaimToken {
			s.maxClaimToken = seg.maxToken
		}
		s.claimGen.Add(1)
	}
}

// IdemWatermarkExpMS returns the highest durable idempotency spill watermark
// expiry timestamp (in unix ms) recorded across live idempotency spill segments.
func (s *auxSpillStore) IdemWatermarkExpMS() int64 {
	s.mu.RLock()
	w := s.idemWatermarkExpMS
	s.mu.RUnlock()
	return w
}

// IdemGen returns a monotonic counter incremented each time a new idem spill
// segment is published, enabling lock-free TOCTOU detection across off-lock reads.
func (s *auxSpillStore) IdemGen() uint64 {
	return s.idemGen.Load()
}

// ClaimGen returns a monotonic counter incremented each time a new claim spill
// segment is published, enabling lock-free TOCTOU detection across off-lock reads.
func (s *auxSpillStore) ClaimGen() uint64 {
	return s.claimGen.Load()
}

// MaxClaimToken returns the highest finalization claim token recorded across
// unexpired spilled claim segments.
func (s *auxSpillStore) MaxClaimToken() uint64 {
	s.mu.RLock()
	v := s.maxClaimToken
	s.mu.RUnlock()
	return v
}

// MayContainIdem performs a pure-RAM Bloom + expiry pre-check under s.mu.RLock()
// (~5 ns, 0 disk I/O), rejecting ~99.2% of unknown keys while the caller holds
// a hot idemStripe lock.
func (s *auxSpillStore) MayContainIdem(key [16]byte, nowMS int64) bool {
	return s.mayContain(auxSpillKindIdem, key, nowMS)
}

// MayContainClaim performs a pure-RAM Bloom + expiry pre-check under s.mu.RLock()
// (~5 ns, 0 disk I/O), rejecting ~99.2% of unknown keys while the caller holds
// a hot claimStripe lock.
func (s *auxSpillStore) MayContainClaim(key [16]byte, nowMS int64) bool {
	return s.mayContain(auxSpillKindClaim, key, nowMS)
}

func (s *auxSpillStore) mayContain(kind uint16, key [16]byte, nowMS int64) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return false
	}
	segs := s.idemSegs
	if kind == auxSpillKindClaim {
		segs = s.claimSegs
	}
	if len(segs) == 0 {
		return false
	}
	for _, seg := range segs {
		if nowMS > 0 && seg.maxExpiresAtMS <= nowMS {
			continue
		}
		if !seg.bloom.MayContain(key) {
			continue
		}
		if len(seg.fenceKeys) == 0 || bytes.Compare(key[:], seg.fenceKeys[0][:]) < 0 {
			continue
		}
		return true
	}
	return false
}

func insertSegmentDesc(segs []*auxSpillSegment, seg *auxSpillSegment) []*auxSpillSegment {
	idx := sort.Search(len(segs), func(i int) bool {
		return segs[i].segID < seg.segID
	})
	segs = append(segs, nil)
	copy(segs[idx+1:], segs[idx:])
	segs[idx] = seg
	return segs
}

// writeSegment writes the entry pages, the trailer and then the header page to
// a .tmp file, fdatasyncs it, renames it to .seg and syncs the directory.  a
// crash before the rename leaves only the .tmp file, which open deletes.
func (s *auxSpillStore) writeSegment(
	kind uint16,
	segID uint64,
	entryCount int,
	minExp int64,
	maxExp int64,
	maxToken uint64,
	spillWatermarkExpMS int64,
	encodeAt func(idx int, dst []byte) [16]byte,
) (*auxSpillSegment, error) {
	tmpName := auxSpillSegFileName(kind, segID, true)
	segName := auxSpillSegFileName(kind, segID, false)

	dataPageCount := uint32((uint64(entryCount) + auxSpillEntriesPerPage - 1) / auxSpillEntriesPerPage)
	trailerPages := auxSpillTrailerPages(entryCount, dataPageCount)
	bloom := newAuxBloom(entryCount)
	fenceKeys := make([][16]byte, dataPageCount)

	f, err := s.fs.Open(tmpName)
	if err != nil {
		return nil, fmt.Errorf("statestore/engine: open aux spill tmp %s: %w", tmpName, err)
	}

	cleanupTmp := func(closeFile bool) {
		if closeFile {
			_ = f.Close()
		}
		_ = s.fs.Remove(tmpName)
	}
	pwrite := func(buf []byte, off int64) error {
		n, wErr := f.Pwrite(buf, off)
		if wErr == nil && n != len(buf) {
			wErr = io.ErrShortWrite
		}
		if wErr != nil {
			cleanupTmp(true)
			return fmt.Errorf("statestore/engine: write aux spill %s at %d (%d/%d bytes): %w", tmpName, off, n, len(buf), wErr)
		}
		return nil
	}

	chunkPages := min(dataPageCount, auxSpillChunkPages)
	chunkBuf := make([]byte, int(chunkPages)*auxSpillPageSize)
	entryIdx := 0

	for page := uint32(0); page < dataPageCount; {
		pagesToWrite := min(dataPageCount-page, chunkPages)
		buf := chunkBuf[:int(pagesToWrite)*auxSpillPageSize]
		clear(buf)

		for p := uint32(0); p < pagesToWrite; p++ {
			pageIdx := page + p
			pageSlice := buf[int(p)*auxSpillPageSize : int(p+1)*auxSpillPageSize]
			remaining := min(entryCount-entryIdx, auxSpillEntriesPerPage)
			for ei := 0; ei < remaining; ei++ {
				eOff := ei * auxSpillEntrySize
				key := encodeAt(entryIdx, pageSlice[eOff:eOff+auxSpillEntrySize])
				if ei == 0 {
					fenceKeys[pageIdx] = key
				}
				bloom.Add(key)
				entryIdx++
			}
			sealAuxSpillPage(pageSlice)
		}

		if err := pwrite(buf, int64(1+page)*auxSpillPageSize); err != nil {
			return nil, err
		}
		page += pagesToWrite
	}

	var trailerCRC uint32
	for page := uint32(0); page < trailerPages; {
		pagesToWrite := min(trailerPages-page, chunkPages)
		buf := chunkBuf[:int(pagesToWrite)*auxSpillPageSize]
		encodeAuxSpillTrailer(buf, int(page)*auxSpillPageSize, fenceKeys, bloom.words)
		trailerCRC = crc32.Update(trailerCRC, castagnoliTable, buf)
		if err := pwrite(buf, int64(1+dataPageCount+page)*auxSpillPageSize); err != nil {
			return nil, err
		}
		page += pagesToWrite
	}

	var hdrPage [auxSpillPageSize]byte
	encodeAuxSpillHeader(&hdrPage, auxSpillHeader{
		Kind:                kind,
		SegID:               segID,
		EntryCount:          uint32(entryCount),
		DataPageCount:       dataPageCount,
		MinExpiresAtMS:      minExp,
		MaxExpiresAtMS:      maxExp,
		MaxToken:            maxToken,
		TrailerCRC32C:       trailerCRC,
		SpillWatermarkExpMS: spillWatermarkExpMS,
	})
	if err := pwrite(hdrPage[:], 0); err != nil {
		return nil, err
	}

	if err := f.Fdatasync(); err != nil {
		cleanupTmp(true)
		return nil, fmt.Errorf("statestore/engine: fdatasync aux spill tmp %s: %w", tmpName, err)
	}
	if err := f.Close(); err != nil {
		cleanupTmp(false)
		return nil, fmt.Errorf("statestore/engine: close aux spill tmp %s: %w", tmpName, err)
	}
	if err := s.fs.Rename(tmpName, segName); err != nil {
		cleanupTmp(false)
		return nil, fmt.Errorf("statestore/engine: rename aux spill %s -> %s: %w", tmpName, segName, err)
	}
	if err := s.fs.SyncDir(); err != nil {
		return nil, fmt.Errorf("statestore/engine: sync dir for aux spill %s: %w", segName, err)
	}

	rdFile, err := s.fs.Open(segName)
	if err != nil {
		return nil, fmt.Errorf("statestore/engine: reopen committed aux spill %s: %w", segName, err)
	}

	return &auxSpillSegment{
		kind:                kind,
		segID:               segID,
		name:                segName,
		entryCount:          uint32(entryCount),
		dataPageCount:       dataPageCount,
		minExpiresAtMS:      minExp,
		maxExpiresAtMS:      maxExp,
		diskBytes:           auxSpillFileSize(entryCount, dataPageCount),
		maxToken:            maxToken,
		spillWatermarkExpMS: spillWatermarkExpMS,
		bloom:               bloom,
		fenceKeys:           fenceKeys,
		file:                rdFile,
		drained:             make(chan struct{}),
	}, nil
}

// snapshotCandidateSegments pins all unexpired segments matching the Bloom
// filter (and fence lower bound) in newest-to-oldest order while holding RLock.
// Callers must unpin every returned segment and call s.opWG.Done().
func (s *auxSpillStore) snapshotCandidateSegments(
	kind uint16,
	key [16]byte,
	nowMS int64,
	stackBuf []*auxSpillSegment,
) ([]*auxSpillSegment, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return nil, ErrAuxSpillClosed
	}
	s.opWG.Add(1)

	segs := s.idemSegs
	if kind == auxSpillKindClaim {
		segs = s.claimSegs
	}

	pinned := stackBuf[:0]
	var checks, hits uint64
	for _, seg := range segs {
		if nowMS > 0 && seg.maxExpiresAtMS <= nowMS {
			continue
		}
		checks++
		if !seg.bloom.MayContain(key) {
			continue
		}
		hits++
		if len(seg.fenceKeys) == 0 || bytes.Compare(key[:], seg.fenceKeys[0][:]) < 0 {
			continue
		}
		seg.readers.Add(1)
		pinned = append(pinned, seg)
	}
	s.bloomChecks.Add(checks)
	s.bloomHits.Add(hits)
	return pinned, nil
}

func (s *auxSpillStore) readAndSearchPage(seg *auxSpillSegment, key [16]byte) ([]byte, *[auxSpillPageSize]byte, bool, error) {
	pageIdx, ok := seg.locatePage(key)
	if !ok {
		return nil, nil, false, nil
	}

	buf := auxSpillPagePool.Get().(*[auxSpillPageSize]byte)
	off := int64(1+pageIdx) * auxSpillPageSize
	s.diskReads.Add(1)
	n, err := seg.file.Pread(buf[:], off)
	if err != nil {
		auxSpillPagePool.Put(buf)
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, nil, false, fmt.Errorf("%w: %s: short page read at offset %d (%d bytes)", ErrCorruptAuxSpill, seg.name, off, n)
		}
		return nil, nil, false, fmt.Errorf("statestore/engine: pread aux spill %s page %d: %w", seg.name, pageIdx, err)
	}
	if n != auxSpillPageSize {
		auxSpillPagePool.Put(buf)
		return nil, nil, false, fmt.Errorf("%w: %s: short page read at offset %d (%d bytes)", ErrCorruptAuxSpill, seg.name, off, n)
	}
	if err := checkAuxSpillPage(buf[:], seg.name, pageIdx); err != nil {
		auxSpillPagePool.Put(buf)
		return nil, nil, false, err
	}

	count := seg.entriesInPage(pageIdx)
	lo, hi := 0, count
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		eOff := mid * auxSpillEntrySize
		cmp := bytes.Compare(buf[eOff:eOff+16], key[:])
		if cmp == 0 {
			return buf[eOff : eOff+auxSpillEntrySize], buf, true, nil
		}
		if cmp < 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}

	auxSpillPagePool.Put(buf)
	return nil, nil, false, nil
}

// LookupIdem searches spilled idempotency segments newest-to-oldest using
// per-segment Bloom filters and sparse 4 KiB fence indexes. Returns the newest
// entry when unexpired; a tombstone in a newer segment overrides an older live
// entry for the same key.
func (s *auxSpillStore) LookupIdem(key [16]byte, nowMS int64) (spilledIdemEntry, bool, error) {
	var stackPinned [8]*auxSpillSegment
	pinned, err := s.snapshotCandidateSegments(auxSpillKindIdem, key, nowMS, stackPinned[:0])
	if err != nil {
		return spilledIdemEntry{}, false, err
	}
	defer func() {
		for _, seg := range pinned {
			seg.unpin()
		}
		s.opWG.Done()
	}()

	for _, seg := range pinned {
		raw, buf, found, err := s.readAndSearchPage(seg, key)
		if err != nil {
			return spilledIdemEntry{}, false, err
		}
		if !found {
			continue
		}
		entry := decodeIdemEntry(raw)
		auxSpillPagePool.Put(buf)
		if entry.ExpiresAtMS > nowMS {
			return entry, true, nil
		}
		return spilledIdemEntry{}, false, nil
	}

	return spilledIdemEntry{}, false, nil
}

// BatchHasIdem reports which keys in keys currently have an unexpired entry
// (live or tombstone) in any spilled idempotency segment. Keys are sorted and
// each matching 4 KiB data page is read and CRC32C-verified at most once per
// segment, avoiding per-key random I/O during crash recovery.
func (s *auxSpillStore) BatchHasIdem(keys []idemKey, nowMS int64) ([]bool, error) {
	if len(keys) == 0 {
		return nil, nil
	}

	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return nil, ErrAuxSpillClosed
	}
	var segs []*auxSpillSegment
	for _, seg := range s.idemSegs {
		if nowMS > 0 && seg.maxExpiresAtMS <= nowMS {
			continue
		}
		seg.readers.Add(1)
		segs = append(segs, seg)
	}
	if len(segs) == 0 {
		s.mu.RUnlock()
		return make([]bool, len(keys)), nil
	}
	s.opWG.Add(1)
	s.mu.RUnlock()

	defer func() {
		for _, seg := range segs {
			seg.unpin()
		}
		s.opWG.Done()
	}()

	found := make([]bool, len(keys))

	type candidate struct {
		key idemKey
		idx int
	}
	var cands []candidate
	for i, k := range keys {
		for _, seg := range segs {
			if seg.bloom.MayContain(k) && len(seg.fenceKeys) > 0 && bytes.Compare(k[:], seg.fenceKeys[0][:]) >= 0 {
				cands = append(cands, candidate{key: k, idx: i})
				break
			}
		}
	}
	if len(cands) == 0 {
		return found, nil
	}

	sort.Slice(cands, func(i, j int) bool {
		return bytes.Compare(cands[i].key[:], cands[j].key[:]) < 0
	})

	decided := make([]bool, len(keys))
	buf := auxSpillPagePool.Get().(*[auxSpillPageSize]byte)
	defer auxSpillPagePool.Put(buf)

	for _, seg := range segs {
		if len(seg.fenceKeys) == 0 {
			continue
		}
		cachedPage := -1
		cachedCount := 0
		for _, c := range cands {
			if decided[c.idx] {
				continue
			}
			if !seg.bloom.MayContain(c.key) {
				continue
			}
			pageIdx, ok := seg.locatePage(c.key)
			if !ok {
				continue
			}
			if pageIdx != cachedPage {
				off := int64(1+pageIdx) * auxSpillPageSize
				s.diskReads.Add(1)
				n, err := seg.file.Pread(buf[:], off)
				if err != nil {
					if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
						return nil, fmt.Errorf("%w: %s: short page read at offset %d (%d bytes)", ErrCorruptAuxSpill, seg.name, off, n)
					}
					return nil, fmt.Errorf("statestore/engine: pread aux spill %s page %d: %w", seg.name, pageIdx, err)
				}
				if n != auxSpillPageSize {
					return nil, fmt.Errorf("%w: %s: short page read at offset %d (%d bytes)", ErrCorruptAuxSpill, seg.name, off, n)
				}
				if err := checkAuxSpillPage(buf[:], seg.name, pageIdx); err != nil {
					return nil, err
				}
				cachedPage = pageIdx
				cachedCount = seg.entriesInPage(pageIdx)
			}

			lo, hi := 0, cachedCount
			for lo < hi {
				mid := int(uint(lo+hi) >> 1)
				eOff := mid * auxSpillEntrySize
				cmp := bytes.Compare(buf[eOff:eOff+16], c.key[:])
				if cmp == 0 {
					ent := decodeIdemEntry(buf[eOff : eOff+auxSpillEntrySize])
					decided[c.idx] = true
					if nowMS == 0 || ent.ExpiresAtMS > nowMS {
						found[c.idx] = true
					}
					break
				}
				if cmp < 0 {
					lo = mid + 1
				} else {
					hi = mid
				}
			}
		}
	}

	return found, nil
}

// BatchHasIdemCovering reports for each coldRecoveredIdem whether the newest
// matching spilled entry already covers it (same RunID, or a newer run with
// ExpiresAtMS >= item.ExpiresAtMS), without reading the local clock.
func (s *auxSpillStore) BatchHasIdemCovering(items []coldRecoveredIdem) ([]bool, error) {
	if len(items) == 0 {
		return nil, nil
	}

	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return nil, ErrAuxSpillClosed
	}
	var segs []*auxSpillSegment
	for _, seg := range s.idemSegs {
		seg.readers.Add(1)
		segs = append(segs, seg)
	}
	if len(segs) == 0 {
		s.mu.RUnlock()
		return make([]bool, len(items)), nil
	}
	s.opWG.Add(1)
	s.mu.RUnlock()

	defer func() {
		for _, seg := range segs {
			seg.unpin()
		}
		s.opWG.Done()
	}()

	covered := make([]bool, len(items))

	type candidate struct {
		item coldRecoveredIdem
		idx  int
	}
	var cands []candidate
	for i, it := range items {
		for _, seg := range segs {
			if seg.bloom.MayContain(it.KeyDigest) && len(seg.fenceKeys) > 0 && bytes.Compare(it.KeyDigest[:], seg.fenceKeys[0][:]) >= 0 {
				cands = append(cands, candidate{item: it, idx: i})
				break
			}
		}
	}
	if len(cands) == 0 {
		return covered, nil
	}

	sort.Slice(cands, func(i, j int) bool {
		return bytes.Compare(cands[i].item.KeyDigest[:], cands[j].item.KeyDigest[:]) < 0
	})

	decided := make([]bool, len(items))
	buf := auxSpillPagePool.Get().(*[auxSpillPageSize]byte)
	defer auxSpillPagePool.Put(buf)

	for _, seg := range segs {
		if len(seg.fenceKeys) == 0 {
			continue
		}
		cachedPage := -1
		cachedCount := 0
		for _, c := range cands {
			if decided[c.idx] {
				continue
			}
			if !seg.bloom.MayContain(c.item.KeyDigest) {
				continue
			}
			pageIdx, ok := seg.locatePage(c.item.KeyDigest)
			if !ok {
				continue
			}
			if pageIdx != cachedPage {
				off := int64(1+pageIdx) * auxSpillPageSize
				s.diskReads.Add(1)
				n, err := seg.file.Pread(buf[:], off)
				if err != nil {
					if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
						return nil, fmt.Errorf("%w: %s: short page read at offset %d (%d bytes)", ErrCorruptAuxSpill, seg.name, off, n)
					}
					return nil, fmt.Errorf("statestore/engine: pread aux spill %s page %d: %w", seg.name, pageIdx, err)
				}
				if n != auxSpillPageSize {
					return nil, fmt.Errorf("%w: %s: short page read at offset %d (%d bytes)", ErrCorruptAuxSpill, seg.name, off, n)
				}
				if err := checkAuxSpillPage(buf[:], seg.name, pageIdx); err != nil {
					return nil, err
				}
				cachedPage = pageIdx
				cachedCount = seg.entriesInPage(pageIdx)
			}

			lo, hi := 0, cachedCount
			for lo < hi {
				mid := int(uint(lo+hi) >> 1)
				eOff := mid * auxSpillEntrySize
				cmp := bytes.Compare(buf[eOff:eOff+16], c.item.KeyDigest[:])
				if cmp == 0 {
					ent := decodeIdemEntry(buf[eOff : eOff+auxSpillEntrySize])
					decided[c.idx] = true
					if ent.RunID == c.item.RunID || ent.ExpiresAtMS >= c.item.ExpiresAtMS {
						covered[c.idx] = true
					}
					break
				}
				if cmp < 0 {
					lo = mid + 1
				} else {
					hi = mid
				}
			}
		}
	}

	return covered, nil
}

// scanClaimSegment scans every entry with Key == key in seg in sorted order
// (descending Token for a given key), verifying each touched page's CRC32C.
// Scanning stops early as soon as onEntry returns true.
func (s *auxSpillStore) scanClaimSegment(
	seg *auxSpillSegment,
	key [16]byte,
	onEntry func(spilledClaimEntry) bool,
) error {
	firstPage, lastPage, ok := seg.locatePageRange(key)
	if !ok {
		return nil
	}

	buf := auxSpillPagePool.Get().(*[auxSpillPageSize]byte)
	defer auxSpillPagePool.Put(buf)

	for pageIdx := firstPage; pageIdx <= lastPage; pageIdx++ {
		off := int64(1+pageIdx) * auxSpillPageSize
		s.diskReads.Add(1)
		n, err := seg.file.Pread(buf[:], off)
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return fmt.Errorf("%w: %s: short page read at offset %d (%d bytes)", ErrCorruptAuxSpill, seg.name, off, n)
			}
			return fmt.Errorf("statestore/engine: pread aux spill %s page %d: %w", seg.name, pageIdx, err)
		}
		if n != auxSpillPageSize {
			return fmt.Errorf("%w: %s: short page read at offset %d (%d bytes)", ErrCorruptAuxSpill, seg.name, off, n)
		}
		if err := checkAuxSpillPage(buf[:], seg.name, pageIdx); err != nil {
			return err
		}

		count := seg.entriesInPage(pageIdx)
		lo, hi := 0, count
		for lo < hi {
			mid := int(uint(lo+hi) >> 1)
			eOff := mid * auxSpillEntrySize
			if bytes.Compare(buf[eOff:eOff+16], key[:]) < 0 {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		for idx := lo; idx < count; idx++ {
			eOff := idx * auxSpillEntrySize
			if !bytes.Equal(buf[eOff:eOff+16], key[:]) {
				return nil
			}
			if onEntry(decodeClaimEntry(buf[eOff : eOff+auxSpillEntrySize])) {
				return nil
			}
		}
	}
	return nil
}

// LookupClaim searches spilled finalization-claim segments newest-to-oldest
// using per-segment Bloom filters and sparse 4 KiB fence indexes. Within each
// segment all entries matching key are scanned in descending Token order; an
// entry marked IsReleased only cancels older entries with the exact matching
// Token, so a stale release override for an older token can never invalidate a
// newer claim carrying a different token.
func (s *auxSpillStore) LookupClaim(key [16]byte, nowMS int64) (spilledClaimEntry, bool, error) {
	var stackPinned [8]*auxSpillSegment
	pinned, err := s.snapshotCandidateSegments(auxSpillKindClaim, key, nowMS, stackPinned[:0])
	if err != nil {
		return spilledClaimEntry{}, false, err
	}
	defer func() {
		for _, seg := range pinned {
			seg.unpin()
		}
		s.opWG.Done()
	}()

	var skipBuf [4]uint64
	skipTokens := skipBuf[:0]
	isSkipped := func(tok uint64) bool {
		for _, st := range skipTokens {
			if st == tok {
				return true
			}
		}
		return false
	}

	var (
		result spilledClaimEntry
		found  bool
	)
	for _, seg := range pinned {
		if err := s.scanClaimSegment(seg, key, func(entry spilledClaimEntry) bool {
			if isSkipped(entry.Token) {
				return false
			}
			if entry.IsReleased || (nowMS > 0 && entry.ExpiresAtMS <= nowMS) {
				skipTokens = append(skipTokens, entry.Token)
				return false
			}
			result = entry
			found = true
			return true
		}); err != nil {
			return spilledClaimEntry{}, false, err
		}
		if found {
			return result, true, nil
		}
	}

	return spilledClaimEntry{}, false, nil
}

// PruneExpired performs O(1) whole-file expiry GC, detaching and deleting all
// segments whose MaxExpiresAtMS <= nowMS with zero compaction or write
// amplification.
func (s *auxSpillStore) PruneExpired(nowMS int64) (int, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return 0, ErrAuxSpillClosed
	}
	s.opWG.Add(1)

	var expired []*auxSpillSegment
	s.idemSegs, expired = detachExpiredSegments(s.idemSegs, nowMS, expired)
	s.claimSegs, expired = detachExpiredSegments(s.claimSegs, nowMS, expired)
	s.mu.Unlock()
	defer s.opWG.Done()

	if len(expired) == 0 {
		return 0, nil
	}

	removed := 0
	var firstErr error
	for _, seg := range expired {
		// Wait off s.mu for any in-flight 4 KiB Pread to finish before closing.
		if seg.readers.Load() > 0 {
			<-seg.drained
		}
		if seg.file != nil {
			if err := seg.file.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
			seg.file = nil
		}
		if err := s.fs.Remove(seg.name); err != nil && !errors.Is(err, os.ErrNotExist) {
			if firstErr == nil {
				firstErr = fmt.Errorf("statestore/engine: remove expired aux spill %s: %w", seg.name, err)
			}
			continue
		}
		removed++
		s.expiredFilesRemoved.Add(1)
	}

	if removed > 0 {
		if err := s.fs.SyncDir(); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("statestore/engine: sync dir after pruning aux spill segments: %w", err)
		}
	}

	return removed, firstErr
}

func detachExpiredSegments(segs []*auxSpillSegment, nowMS int64, expired []*auxSpillSegment) ([]*auxSpillSegment, []*auxSpillSegment) {
	kept := segs[:0]
	for _, seg := range segs {
		if seg.maxExpiresAtMS <= nowMS && seg.snapshotPins.Load() == 0 {
			seg.retired.Store(true)
			expired = append(expired, seg)
			continue
		}
		kept = append(kept, seg)
	}
	// Clear trailing pointers so GC can collect detached segments promptly.
	clear(segs[len(kept):])
	return kept, expired
}

// Stats returns a point-in-time snapshot of spill segment counts, memory/disk
// footprint, Bloom filter hit rates, disk reads, and pruned files.
func (s *auxSpillStore) Stats() AuxSpillStats {
	s.mu.RLock()
	st := AuxSpillStats{
		IdemSegments:        len(s.idemSegs),
		ClaimSegments:       len(s.claimSegs),
		BloomChecks:         s.bloomChecks.Load(),
		BloomHits:           s.bloomHits.Load(),
		DiskReads:           s.diskReads.Load(),
		ExpiredFilesRemoved: s.expiredFilesRemoved.Load(),
	}
	for _, seg := range s.idemSegs {
		st.IdemEntries += int64(seg.entryCount)
		st.BloomBytes += seg.bloom.Bytes()
		st.DiskBytes += seg.diskBytes
	}
	for _, seg := range s.claimSegs {
		st.ClaimEntries += int64(seg.entryCount)
		st.BloomBytes += seg.bloom.Bytes()
		st.DiskBytes += seg.diskBytes
	}
	s.mu.RUnlock()
	return st
}

// Close waits for all in-flight operations to finish and closes every open
// segment file handle. It is idempotent.
func (s *auxSpillStore) Close() error {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()

	s.opWG.Wait()

	s.mu.Lock()
	idemSegs := s.idemSegs
	claimSegs := s.claimSegs
	s.idemSegs = nil
	s.claimSegs = nil
	s.mu.Unlock()

	var firstErr error
	for _, seg := range idemSegs {
		if seg.file != nil {
			if err := seg.file.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
			seg.file = nil
		}
	}
	for _, seg := range claimSegs {
		if seg.file != nil {
			if err := seg.file.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
			seg.file = nil
		}
	}
	if s.lock != nil {
		if err := s.lock.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		s.lock = nil
	}
	return firstErr
}

// AuxSegmentFileInfo describes a live immutable aux spill segment pinned for
// raw snapshot transfer.
type AuxSegmentFileInfo struct {
	Filename string
	Size     int64
	Kind     string // "idem" or "claim"
	SegID    uint64
}

// PinSegments pins all currently live aux-idem and aux-claim spill segments so
// expiration pruning and compaction cannot close or delete them while they are
// streamed, returning their file metadata and an idempotent unpin function.
func (s *auxSpillStore) PinSegments() ([]AuxSegmentFileInfo, func(), error) {
	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return nil, nil, ErrAuxSpillClosed
	}
	pinned := make([]*auxSpillSegment, 0, len(s.idemSegs)+len(s.claimSegs))
	infos := make([]AuxSegmentFileInfo, 0, len(s.idemSegs)+len(s.claimSegs))
	for _, seg := range s.idemSegs {
		seg.snapshotPins.Add(1)
		pinned = append(pinned, seg)
		infos = append(infos, AuxSegmentFileInfo{
			Filename: seg.name,
			Size:     seg.diskBytes,
			Kind:     "idem",
			SegID:    seg.segID,
		})
	}
	for _, seg := range s.claimSegs {
		seg.snapshotPins.Add(1)
		pinned = append(pinned, seg)
		infos = append(infos, AuxSegmentFileInfo{
			Filename: seg.name,
			Size:     seg.diskBytes,
			Kind:     "claim",
			SegID:    seg.segID,
		})
	}
	s.mu.RUnlock()

	sort.Slice(infos, func(i, j int) bool {
		return infos[i].Filename < infos[j].Filename
	})

	var once sync.Once
	unpin := func() {
		once.Do(func() {
			for _, seg := range pinned {
				seg.snapshotPins.Add(-1)
			}
		})
	}
	return infos, unpin, nil
}

// ReadSegmentChunk reads up to len(buf) bytes from aux spill segment filename
// at byte offset off through the store's sys.FileStore.
func (s *auxSpillStore) ReadSegmentChunk(filename string, off int64, buf []byte) (int, error) {
	if _, _, ok := parseAuxSpillSegName(filename); !ok {
		return 0, fmt.Errorf("%w: invalid aux segment filename %q", ErrCorruptAuxSpill, filename)
	}
	if off < 0 {
		return 0, fmt.Errorf("%w: negative offset %d", ErrCorruptAuxSpill, off)
	}
	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return 0, ErrAuxSpillClosed
	}
	var match *auxSpillSegment
	for _, seg := range s.idemSegs {
		if seg.name == filename {
			match = seg
			break
		}
	}
	if match == nil {
		for _, seg := range s.claimSegs {
			if seg.name == filename {
				match = seg
				break
			}
		}
	}
	if match != nil {
		match.readers.Add(1)
		s.opWG.Add(1)
	}
	s.mu.RUnlock()

	if match != nil {
		defer s.opWG.Done()
		defer match.unpin()
		return match.file.Pread(buf, off)
	}

	// Fallback if the segment was rotated out of active lists while still pinned.
	f, err := s.fs.Open(filename)
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	return f.Pread(buf, off)
}

// Wipe retires and closes all open aux spill segment handles, deletes all
// aux-*.seg and aux-*.tmp files in the FileStore (preserving non-aux files such
// as cold blocks), syncs the directory, and resets in-memory segment state.
func (s *auxSpillStore) Wipe() error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrAuxSpillClosed
	}
	retired := make([]*auxSpillSegment, 0, len(s.idemSegs)+len(s.claimSegs))
	for _, seg := range s.idemSegs {
		seg.retired.Store(true)
		retired = append(retired, seg)
	}
	for _, seg := range s.claimSegs {
		seg.retired.Store(true)
		retired = append(retired, seg)
	}
	s.idemSegs = nil
	s.claimSegs = nil
	s.nextSegID = 1
	s.idemWatermarkExpMS = 0
	s.maxClaimToken = 0
	s.idemGen.Add(1)
	s.claimGen.Add(1)
	s.mu.Unlock()

	for _, seg := range retired {
		if seg.readers.Load() > 0 {
			<-seg.drained
		}
		if seg.file != nil {
			_ = seg.file.Close()
			seg.file = nil
		}
	}

	names, err := s.fs.List()
	if err != nil {
		return fmt.Errorf("statestore/engine: list aux spill dir for wipe: %w", err)
	}
	for _, name := range names {
		_, _, isSeg := parseAuxSpillSegName(name)
		if !isSeg && !isAuxSpillTmpName(name) {
			continue
		}
		if rmErr := s.fs.Remove(name); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return fmt.Errorf("statestore/engine: remove aux spill file %s: %w", name, rmErr)
		}
	}
	return s.fs.SyncDir()
}

// WriteSegmentFile writes a raw chunk into aux spill segment file filename at
// byte offset off through the store's sys.FileStore. Call FinalizeSegmentFile
// after all chunks for filename have been written.
func (s *auxSpillStore) WriteSegmentFile(filename string, off int64, data []byte) error {
	if _, _, ok := parseAuxSpillSegName(filename); !ok {
		return fmt.Errorf("%w: invalid aux segment filename %q", ErrCorruptAuxSpill, filename)
	}
	if off < 0 {
		return fmt.Errorf("%w: negative offset %d", ErrCorruptAuxSpill, off)
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.mu.RLock()
	closed := s.closed
	s.mu.RUnlock()
	if closed {
		return ErrAuxSpillClosed
	}

	f, err := s.fs.Open(filename)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if len(data) == 0 {
		return nil
	}
	n, err := f.Pwrite(data, off)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	return err
}

// FinalizeSegmentFile durably Fdatasyncs aux spill segment file filename and
// syncs the directory after chunked transfer completes.
func (s *auxSpillStore) FinalizeSegmentFile(filename string) error {
	if _, _, ok := parseAuxSpillSegName(filename); !ok {
		return fmt.Errorf("%w: invalid aux segment filename %q", ErrCorruptAuxSpill, filename)
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.mu.RLock()
	closed := s.closed
	s.mu.RUnlock()
	if closed {
		return ErrAuxSpillClosed
	}

	f, err := s.fs.Open(filename)
	if err != nil {
		return err
	}
	syncErr := f.Fdatasync()
	closeErr := f.Close()
	if syncErr != nil {
		return syncErr
	}
	if closeErr != nil {
		return closeErr
	}
	return s.fs.SyncDir()
}

// Reload closes currently loaded aux spill segment handles and reloads all
// unexpired aux-*.seg files from disk, rebuilding Bloom filters, fence indexes,
// watermarks, and max claim tokens.
func (s *auxSpillStore) Reload() error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrAuxSpillClosed
	}
	oldSegs := make([]*auxSpillSegment, 0, len(s.idemSegs)+len(s.claimSegs))
	for _, seg := range s.idemSegs {
		seg.retired.Store(true)
		oldSegs = append(oldSegs, seg)
	}
	for _, seg := range s.claimSegs {
		seg.retired.Store(true)
		oldSegs = append(oldSegs, seg)
	}
	s.idemSegs = nil
	s.claimSegs = nil
	s.mu.Unlock()

	for _, seg := range oldSegs {
		if seg.readers.Load() > 0 {
			<-seg.drained
		}
		if seg.file != nil {
			_ = seg.file.Close()
			seg.file = nil
		}
	}

	names, err := s.fs.List()
	if err != nil {
		return fmt.Errorf("statestore/engine: list aux spill dir for reload: %w", err)
	}

	var (
		newIdemSegs  []*auxSpillSegment
		newClaimSegs []*auxSpillSegment
		maxSegID     uint64
		watermarkMS  int64
		maxToken     uint64
		dirDirty     bool
	)
	closeNew := func() {
		for _, seg := range newIdemSegs {
			if seg.file != nil {
				_ = seg.file.Close()
			}
		}
		for _, seg := range newClaimSegs {
			if seg.file != nil {
				_ = seg.file.Close()
			}
		}
	}

	for _, name := range names {
		if isAuxSpillTmpName(name) {
			if rmErr := s.fs.Remove(name); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				closeNew()
				return fmt.Errorf("statestore/engine: remove orphan aux spill tmp %s: %w", name, rmErr)
			}
			dirDirty = true
			continue
		}
		kind, segID, ok := parseAuxSpillSegName(name)
		if !ok {
			continue
		}
		if segID > maxSegID {
			maxSegID = segID
		}
		seg, expired, loadErr := loadAuxSpillSegment(s.fs, name, kind, segID, 0)
		if loadErr != nil {
			closeNew()
			return loadErr
		}
		if expired {
			if rmErr := s.fs.Remove(name); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				closeNew()
				return fmt.Errorf("statestore/engine: remove expired aux spill segment %s: %w", name, rmErr)
			}
			s.expiredFilesRemoved.Add(1)
			dirDirty = true
			continue
		}
		if kind == auxSpillKindIdem {
			newIdemSegs = append(newIdemSegs, seg)
			if seg.spillWatermarkExpMS > watermarkMS {
				watermarkMS = seg.spillWatermarkExpMS
			}
		} else {
			newClaimSegs = append(newClaimSegs, seg)
			if seg.maxToken > maxToken {
				maxToken = seg.maxToken
			}
		}
	}

	sort.Slice(newIdemSegs, func(i, j int) bool {
		return newIdemSegs[i].segID > newIdemSegs[j].segID
	})
	sort.Slice(newClaimSegs, func(i, j int) bool {
		return newClaimSegs[i].segID > newClaimSegs[j].segID
	})
	if dirDirty {
		if syncErr := s.fs.SyncDir(); syncErr != nil {
			closeNew()
			return fmt.Errorf("statestore/engine: sync aux spill dir on reload: %w", syncErr)
		}
	}

	s.mu.Lock()
	s.idemSegs = newIdemSegs
	s.claimSegs = newClaimSegs
	s.nextSegID = maxSegID + 1
	if s.nextSegID == 0 {
		s.nextSegID = 1
	}
	s.idemWatermarkExpMS = watermarkMS
	s.maxClaimToken = maxToken
	s.idemGen.Add(1)
	s.claimGen.Add(1)
	s.mu.Unlock()
	return nil
}
