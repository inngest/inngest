package coldlog

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"os"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// ErrNoSpace is returned when a segment write or file creation finds no disk
// space.  it does not latch ErrColdHalted, so reads and segment recycling can
// free space before the caller retries.  a failed fsync always latches
// ErrColdHalted.
var ErrNoSpace = errors.New("coldlog: no space left on device")

func isNoSpaceErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrNoSpace) || errors.Is(err, syscall.ENOSPC) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no space") ||
		strings.Contains(msg, "disk full") ||
		strings.Contains(msg, "not enough space")
}

func wrapNoSpace(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrNoSpace) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrNoSpace, err)
}

// Config configures a ColdLog Store instance.
type Config struct {
	FS                 sys.FileStore
	Clock              sys.Clock
	IOPool             *sys.IOPool
	IOPoolWorkers      int
	IOPoolSyncMode     bool
	ReadPool           *ReadBufferPool
	SharedFDCache      *SharedFDCache
	PartitionID        uint32
	Epoch              uint64
	MinNextSegID       uint64
	SegmentTargetBytes uint64
	// MaxRecordBytes optionally caps the encoded length (RecordHeaderSize +
	// len(meta) + len(payload)) of any single appended record. Zero means
	// unlimited up to maxSegmentDataEnd - HeaderSize.
	MaxRecordBytes  uint64
	FlushThreshold  int
	MaxOpenFDs         int
	RecoveryWorkers    int
	DisableAdvise      bool
	RelocationReads    *ReadCounter
	TransferReads      *ReadCounter
	// BuildUserFooter optionally computes an opaque segment-level footer blob
	// (<= MaxUserFooterBytes) at seal time. Invoked synchronously while
	// ColdLogWrite (s.writeMu) is held; implementations must be fast, pure
	// functions of SealMeta and must not call back into Store write methods or
	// acquire any lock ranked <= ColdLogWrite (such as ColdStoreMeta).
	BuildUserFooter func(SealMeta) ([]byte, error)
}

func (c *Config) normalize() error {
	if c.FS == nil {
		return fmt.Errorf("%w: FS is required", ErrInvalidConfig)
	}
	if c.Clock == nil {
		c.Clock = sys.NewRealClock()
	}
	if c.SegmentTargetBytes == 0 {
		c.SegmentTargetBytes = DefaultSegmentTargetBytes
	}
	if c.SegmentTargetBytes < HeaderSize+FooterSize || c.SegmentTargetBytes%PageSize != 0 {
		return fmt.Errorf("%w: SegmentTargetBytes (%d) must be a multiple of %d and at least %d",
			ErrInvalidConfig, c.SegmentTargetBytes, PageSize, HeaderSize+FooterSize)
	}
	if c.SegmentTargetBytes > maxSegmentDataEnd+FooterSize {
		return fmt.Errorf("%w: SegmentTargetBytes (%d) exceeds maximum", ErrInvalidConfig, c.SegmentTargetBytes)
	}
	if c.FlushThreshold <= 0 {
		c.FlushThreshold = DefaultFlushThreshold
	}
	c.FlushThreshold = alignUpInt(c.FlushThreshold, PageSize)
	if c.MaxOpenFDs <= 0 {
		c.MaxOpenFDs = DefaultMaxOpenFDs
	}
	if c.RecoveryWorkers <= 0 {
		c.RecoveryWorkers = DefaultRecoveryWorkers
	}
	return nil
}

type unsyncedSpan struct {
	endOff    uint64
	minWALSeq uint64
}

type segmentEntry struct {
	// syncMu permits one fsync of the file at a time.  see fsyncOrHalt.
	syncMu sync.Mutex

	segID          uint64
	name           string
	partitionID    uint32
	streamKind     StreamKind
	flags          uint16
	createdMS      int64
	epoch          uint64
	recordCount    uint64
	validEndOff    uint64
	flushedOff     uint64
	syncedOff      uint64
	dirSynced      bool
	fileSize       uint64
	minWALSeq      uint64
	maxWALSeq      uint64
	openMinWALSeq   uint64
	unsyncedSpans   []unsyncedSpan
	fullFileCRC32C  uint32
	footerVersion   uint32
	metaIndexOff    uint64
	metaIndexLen    uint32
	metaIndexCRC32C uint32
	userFooter      []byte
	sealed          bool

	liveRefEligible bool
	deleting        bool
	deleted         bool
	readPins        int32
	snapPins        int32
	movePins        int32
	relocPins       int32
}

func (e *segmentEntry) totalPins() int32 {
	assertInvariant(e.readPins >= 0, "negative readPins")
	assertInvariant(e.snapPins >= 0, "negative snapPins")
	assertInvariant(e.movePins >= 0, "negative movePins")
	assertInvariant(e.relocPins >= 0, "negative relocPins")
	return e.readPins + e.snapPins + e.movePins + e.relocPins
}

func (e *segmentEntry) canRecycle() bool {
	return e.sealed && e.liveRefEligible && !e.deleting && !e.deleted && e.totalPins() == 0
}

func (e *segmentEntry) toInfo() SegmentInfo {
	var uf []byte
	if len(e.userFooter) > 0 {
		uf = make([]byte, len(e.userFooter))
		copy(uf, e.userFooter)
	}
	return SegmentInfo{
		SegmentID:      e.segID,
		PartitionID:    e.partitionID,
		StreamKind:     e.streamKind,
		Flags:          e.flags,
		CreatedMS:      e.createdMS,
		Epoch:          e.epoch,
		RecordCount:    e.recordCount,
		ValidEndOff:    e.validEndOff,
		FileSize:       e.fileSize,
		MinWALSeq:      e.minWALSeq,
		MaxWALSeq:      e.maxWALSeq,
		FullFileCRC32C: e.fullFileCRC32C,
		MetaIndexOff:   e.metaIndexOff,
		MetaIndexLen:   e.metaIndexLen,
		UserFooter:     uf,
		Sealed:         e.sealed,
		EligibleGC:     e.liveRefEligible,
		ReadPins:       e.readPins,
		SnapPins:       e.snapPins,
		MovePins:       e.movePins,
		RelocPins:      e.relocPins,
	}
}

type activeSegment struct {
	segID              uint64
	name               string
	partitionID        uint32
	streamKind         StreamKind
	flags              uint16
	createdMS          int64
	epoch              uint64
	openedAt           time.Duration
	bufBaseOff         uint64
	buf                []byte
	metaIndexBuf       []byte
	writeOff           uint64
	flushedOff         uint64
	dirtyTailPage      bool
	recordCount        uint64
	minWALSeq          uint64
	maxWALSeq          uint64
	runningCRC         uint32
	flushedMetaLen     int
	flushedRecordCount uint64
	flushedMinWALSeq   uint64
	flushedMaxWALSeq   uint64
}

// Store is the shared 4 KiB-aligned write-once physical segment log substrate.
type Store struct {
	cfg      Config
	fs       sys.FileStore
	clock    sys.Clock
	ioPool   *sys.IOPool
	ownPool  bool
	readPool *ReadBufferPool
	fdCache  *fdCache
	dirLock  io.Closer

	writeMu         lockrank.Mutex[lockrank.ColdLogWrite]
	active          map[StreamKind]*activeSegment // guarded by writeMu
	writeInstallGen uint64                        // guarded by writeMu

	metaMu           lockrank.Mutex[lockrank.ColdLogMeta]
	segments         map[uint64]*segmentEntry
	unsealedSegs     map[uint64]*segmentEntry
	eligibleSegs     map[uint64]*segmentEntry
	importingSegs    map[uint64]struct{}
	nextSegID        uint64
	installGen       uint64
	closed            bool
	installing        bool
	committingInstall bool
	needsInstallWipe  bool
	haltedErr        error
	scrub            scrubCursor

	// dirSyncMu permits one fsync of the directory at a time.  see fsyncOrHalt.
	dirSyncMu sync.Mutex

	deleteWG sync.WaitGroup
	ioWG     sync.WaitGroup
}

// Open opens or recovers a ColdLog Store on cfg.FS. If an incomplete
// install.inprogress marker is present, Open fails closed with ErrNeedsCatchup.
func Open(cfg Config) (*Store, error) {
	return openStore(cfg, false)
}

// OpenForInstall opens a ColdLog Store even when an incomplete
// install.inprogress marker is present, entering installing mode so the caller
// can call BeginInstall, stream segments via ImportSegmentWriter, and CommitInstall.
func OpenForInstall(cfg Config) (*Store, error) {
	return openStore(cfg, true)
}

func openStore(cfg Config, allowInstallMarker bool) (*Store, error) {
	if err := cfg.normalize(); err != nil {
		return nil, err
	}

	var dirLock io.Closer
	if locker, ok := cfg.FS.(sys.Locker); ok {
		l, err := locker.Lock(LockFileName)
		if err != nil {
			return nil, fmt.Errorf("coldlog: acquire lock: %w", err)
		}
		dirLock = l
	}

	cleanupLock := func() {
		if dirLock != nil {
			_ = dirLock.Close()
		}
	}

	hasMarker, err := installmarker.Has(cfg.FS)
	if err != nil {
		cleanupLock()
		return nil, fmt.Errorf("coldlog: check install marker: %w", err)
	}
	if hasMarker && !allowInstallMarker {
		cleanupLock()
		return nil, ErrNeedsCatchup
	}

	ioPool := cfg.IOPool
	ownPool := false
	if ioPool == nil {
		ioPool = sys.NewIOPool(cfg.IOPoolWorkers, cfg.IOPoolSyncMode)
		ownPool = true
	}
	cleanupAll := func() {
		if ownPool {
			ioPool.Close()
		}
		cleanupLock()
	}

	initialNextSegID := cfg.MinNextSegID
	if initialNextSegID == 0 {
		initialNextSegID = 1
	}

	s := &Store{
		cfg:              cfg,
		fs:               cfg.FS,
		clock:            cfg.Clock,
		ioPool:           ioPool,
		ownPool:          ownPool,
		readPool:         cfg.ReadPool,
		fdCache:          newFDCache(cfg.FS, cfg.MaxOpenFDs, cfg.SharedFDCache),
		dirLock:          dirLock,
		active:           make(map[StreamKind]*activeSegment),
		writeInstallGen:  1,
		segments:         make(map[uint64]*segmentEntry),
		unsealedSegs:     make(map[uint64]*segmentEntry),
		eligibleSegs:     make(map[uint64]*segmentEntry),
		importingSegs:    make(map[uint64]struct{}),
		nextSegID:        initialNextSegID,
		installGen:       1,
		installing:       hasMarker,
		needsInstallWipe: hasMarker,
	}

	if hasMarker {
		return s, nil
	}

	if err := s.recover(); err != nil {
		s.fdCache.closeAll()
		cleanupAll()
		return nil, err
	}
	return s, nil
}

type recoveredSegment struct {
	entry  *segmentEntry
	active *activeSegment
	remove bool
}

func (s *Store) recover() error {
	names, err := s.fs.List()
	if err != nil {
		return fmt.Errorf("coldlog: list dir: %w", err)
	}

	type segFile struct {
		id   uint64
		name string
	}
	var segFiles []segFile
	var maxSegID uint64

	for _, name := range names {
		if isTempFileName(name) {
			if rmErr := s.fs.Remove(name); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				return fmt.Errorf("coldlog: remove orphan temp %s: %w", name, rmErr)
			}
			continue
		}
		if id, ok := parseSegmentFileName(name); ok {
			segFiles = append(segFiles, segFile{id: id, name: name})
			if id > maxSegID {
				maxSegID = id
			}
		}
	}

	results := make([]recoveredSegment, len(segFiles))
	errs := make([]error, len(segFiles))

	if len(segFiles) <= 1 || s.cfg.RecoveryWorkers <= 1 {
		for i, sf := range segFiles {
			results[i], errs[i] = s.recoverOneSegment(sf.id, sf.name)
		}
	} else {
		workers := s.cfg.RecoveryWorkers
		if workers > len(segFiles) {
			workers = len(segFiles)
		}
		jobs := make(chan int, len(segFiles))
		for i := range segFiles {
			jobs <- i
		}
		close(jobs)

		var wg sync.WaitGroup
		wg.Add(workers)
		for w := 0; w < workers; w++ {
			go func() {
				defer wg.Done()
				for i := range jobs {
					results[i], errs[i] = s.recoverOneSegment(segFiles[i].id, segFiles[i].name)
				}
			}()
		}
		wg.Wait()
	}

	for i, rerr := range errs {
		if rerr != nil {
			return fmt.Errorf("coldlog: recover %s: %w", segFiles[i].name, rerr)
		}
	}

	type lastSealedKey struct {
		kind      StreamKind
		oversized bool
	}
	unsealedByKind := make(map[StreamKind][]*recoveredSegment)
	var unsealedOversized []*recoveredSegment
	lastSealed := make(map[lastSealedKey]*segmentEntry)
	for i := range results {
		res := &results[i]
		if res.remove {
			if rmErr := s.fs.Remove(segFiles[i].name); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				return fmt.Errorf("coldlog: remove empty segment %s: %w", segFiles[i].name, rmErr)
			}
			continue
		}
		s.segments[res.entry.segID] = res.entry
		if !res.entry.sealed {
			s.unsealedSegs[res.entry.segID] = res.entry
		}
		oversized := isOversizedSingle(res.entry.flags)
		if res.entry.sealed {
			key := lastSealedKey{kind: res.entry.streamKind, oversized: oversized}
			if last := lastSealed[key]; last == nil || last.segID < res.entry.segID {
				lastSealed[key] = res.entry
			}
		}
		if res.active != nil {
			if oversized {
				unsealedOversized = append(unsealedOversized, res)
			} else {
				unsealedByKind[res.active.streamKind] = append(unsealedByKind[res.active.streamKind], res)
			}
		}
	}

	// A stream creates its next local segment only after the footer of the last
	// one is fsynced on disk, and live ImportSegmentWriter.Finalize seals any
	// older active segment on the same stream before installing a higher non-oversized
	// segID (while imported segments fsync their footer before rename). Keying
	// lastSealed by (StreamKind, oversized) ensures an oversized single-record
	// segment allocating a higher segID on the same StreamKind can never mask
	// a normal active segment's footer durability recovery.
	for _, seg := range lastSealed {
		if err := s.saveFooter(seg); err != nil {
			return fmt.Errorf("coldlog: save footer of %s: %w", seg.name, err)
		}
	}

	// a file name can be visible here but not on disk, because the last process
	// stopped before its directory fsync or that fsync failed.
	if err := s.ioPool.SyncDir(s.fs); err != nil {
		return fmt.Errorf("coldlog: sync dir after recovery: %w", err)
	}

	// Force-seal any unsealed oversized single-record segments whose single
	// record survived intact instead of leaving them as open active segments.
	sort.Slice(unsealedOversized, func(i, j int) bool {
		return unsealedOversized[i].active.segID < unsealedOversized[j].active.segID
	})
	for _, res := range unsealedOversized {
		if _, err := s.sealActiveWriteLocked(res.active); err != nil {
			return fmt.Errorf("coldlog: seal recovered oversized segment %d: %w", res.active.segID, err)
		}
	}

	// Keep at most one active unsealed segment per StreamKind; seal any older ones.
	for kind, list := range unsealedByKind {
		sort.Slice(list, func(i, j int) bool {
			return list[i].active.segID < list[j].active.segID
		})
		for i := 0; i < len(list)-1; i++ {
			s.active[kind] = list[i].active
			if _, err := s.sealActiveWriteLocked(list[i].active); err != nil {
				return fmt.Errorf("coldlog: seal older recovered segment %d: %w", list[i].active.segID, err)
			}
		}
		s.active[kind] = list[len(list)-1].active
	}

	nextID := maxSegID + 1
	if nextID < s.cfg.MinNextSegID {
		nextID = s.cfg.MinNextSegID
	}
	if nextID == 0 {
		nextID = 1
	}
	s.nextSegID = nextID
	return nil
}

// saveFooter writes the footer page again and fsyncs it.  an fsync alone skips a
// page that a failed fsync marked clean.  the records of a sealed segment are
// already on disk, because Seal fsyncs them before it writes the footer.
func (s *Store) saveFooter(seg *segmentEntry) error {
	f, err := s.fs.Open(seg.name)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	ver := seg.footerVersion
	if ver == 0 {
		ver = FormatVersion
	}
	page := encodeFooterPage(segmentFooter{
		Version:         ver,
		SegmentID:       seg.segID,
		RecordCount:     seg.recordCount,
		ValidEndOff:     seg.validEndOff,
		MinWALSeq:       seg.minWALSeq,
		MaxWALSeq:       seg.maxWALSeq,
		FullFileCRC32C:  seg.fullFileCRC32C,
		MetaIndexOff:    seg.metaIndexOff,
		MetaIndexLen:    seg.metaIndexLen,
		MetaIndexCRC32C: seg.metaIndexCRC32C,
		UserFooter:      seg.userFooter,
	})
	if err := s.pwriteAligned(f, page[:], int64(seg.fileSize)-FooterSize); err != nil {
		return err
	}
	return s.ioPool.Fdatasync(f)
}

func (s *Store) recoverOneSegment(segID uint64, name string) (recoveredSegment, error) {
	f, err := s.fs.Open(name)
	if err != nil {
		return recoveredSegment{}, err
	}
	defer func() { _ = f.Close() }()

	size, err := f.Size()
	if err != nil {
		return recoveredSegment{}, err
	}
	// Records start at HeaderSize and sealed segments require at least HeaderSize+FooterSize,
	// so any file of size <= HeaderSize has no records and can be safely discarded.
	if size <= HeaderSize {
		return recoveredSegment{remove: true}, nil
	}

	var hdrPage [HeaderSize]byte
	n, err := s.preadAlignedFull(f, hdrPage[:], 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return recoveredSegment{}, err
	}
	if n < HeaderSize {
		return recoveredSegment{remove: true}, nil
	}

	hdr, err := decodeHeaderPage(hdrPage[:])
	if err != nil {
		return recoveredSegment{}, err
	}
	if hdr.SegmentID != segID {
		return recoveredSegment{}, fmt.Errorf("%w: segment id mismatch (file=%d hdr=%d)", ErrCorruptSegment, segID, hdr.SegmentID)
	}

	// Check if this file is a sealed segment.
	if size >= HeaderSize+FooterSize && size%PageSize == 0 {
		footerOff := uint64(size - FooterSize)
		var ftrPage [FooterSize]byte
		fn, ferr := s.preadAlignedFull(f, ftrPage[:], int64(footerOff))
		if ferr != nil && !errors.Is(ferr, io.EOF) {
			return recoveredSegment{}, ferr
		}
		if fn == FooterSize && (hasFooterMagic(ftrPage[:]) || looksLikeCorruptFooter(ftrPage[:], segID, footerOff)) {
			// Fast-open sealed segments by validating header and footer CRCs and bounds
			// in O(1); full-file CRC32C verification is performed on import finalize
			// and explicit VerifySegment calls.
			ftr, err := s.verifySealedHeaderAndFooter(segID, size, hdr, ftrPage[:])
			if err == nil {
				entry := &segmentEntry{
					segID:           segID,
					name:            name,
					partitionID:     hdr.PartitionID,
					streamKind:      hdr.StreamKind,
					flags:           hdr.Flags,
					createdMS:       hdr.CreatedMS,
					epoch:           hdr.Epoch,
					recordCount:     ftr.RecordCount,
					validEndOff:     ftr.ValidEndOff,
					flushedOff:      ftr.ValidEndOff,
					syncedOff:       ftr.ValidEndOff,
					dirSynced:       true,
					fileSize:        uint64(size),
					minWALSeq:       ftr.MinWALSeq,
					maxWALSeq:       ftr.MaxWALSeq,
					fullFileCRC32C:  ftr.FullFileCRC32C,
					footerVersion:   ftr.Version,
					metaIndexOff:    ftr.MetaIndexOff,
					metaIndexLen:    ftr.MetaIndexLen,
					metaIndexCRC32C: ftr.MetaIndexCRC32C,
					userFooter:      ftr.UserFooter,
					sealed:          true,
				}
				return recoveredSegment{entry: entry}, nil
			}
			// Otherwise, check whether a valid or torn unsealed record covers footerOff
			// (for example, arbitrary payload bytes matching "CFTR" at the page boundary).
			coversFooter, scanErr := s.unsealedRecordCoversOffset(f, segID, size, hdrPage[:], footerOff)
			if scanErr != nil {
				return recoveredSegment{}, scanErr
			}
			if !coversFooter && (looksLikeCorruptFooter(ftrPage[:], segID, footerOff) || hasPlausibleFooterStructure(ftrPage[:], segID, footerOff)) {
				return recoveredSegment{}, err
			}
		}
	}

	// Unsealed segment: scan record-by-record and truncate any torn tail cleanly.
	return s.recoverUnsealedSegment(f, segID, name, size, hdr, hdrPage[:])
}

// unsealedRecordCoversOffset reports whether sequential record scanning from
// HeaderSize finds a valid record covering targetOff or a torn record starting
// before targetOff whose declared length spans across targetOff.
func (s *Store) unsealedRecordCoversOffset(f sys.File, segID uint64, fileSize int64, hdrPage []byte, targetOff uint64) (bool, error) {
	readLen := alignUpInt64(fileSize, PageSize)
	data := make([]byte, readLen)
	copy(data[:HeaderSize], hdrPage)
	for off := int64(HeaderSize); off < readLen; {
		step := int64(64 << 10)
		if readLen-off < step {
			step = readLen - off
		}
		n, rerr := s.preadAlignedFull(f, data[off:off+step], off)
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return false, rerr
		}
		if n == 0 {
			break
		}
		off += step
	}
	live := data[:fileSize]
	pos := uint64(HeaderSize)
	for pos < uint64(len(live)) {
		remInPage := PageSize - (pos % PageSize)
		if remInPage < PageSize {
			if remInPage < 4 {
				if pos+remInPage <= uint64(len(live)) && isAllZero(live[pos:pos+remInPage]) {
					pos += remInPage
					continue
				}
			} else if pos+4 <= uint64(len(live)) && binary.LittleEndian.Uint32(live[pos:pos+4]) == PadMagic {
				if pos+remInPage > uint64(len(live)) || !isAllZero(live[pos+4:pos+remInPage]) {
					return false, nil
				}
				pos += remInPage
				continue
			}
		}
		if pos+RecordHeaderSize > uint64(len(live)) {
			break
		}
		rh := decodeRecordHeader(live[pos : pos+RecordHeaderSize])
		if rh.Magic != RecordMagic || rh.RecordLen < RecordHeaderSize {
			return false, nil
		}
		if uint64(RecordHeaderSize)+uint64(rh.MetaLen) > uint64(rh.RecordLen) {
			return false, nil
		}
		end := pos + uint64(rh.RecordLen)
		// A record starting before targetOff whose declared span crosses targetOff
		// (even if its tail was torn on power loss) belongs to an unsealed segment.
		if pos < targetOff && end > targetOff {
			return true, nil
		}
		if end > uint64(len(live)) {
			return false, nil
		}
		if _, err := decodeAndVerifyRecord(live[pos:end], segID, uint32(pos)); err != nil {
			return false, nil
		}
		if pos == targetOff && end > targetOff {
			return true, nil
		}
		pos = end
	}
	return false, nil
}

func (s *Store) verifySealedHeaderAndFooter(segID uint64, fileSize int64, hdr segmentHeader, ftrPage []byte) (segmentFooter, error) {
	if fileSize < HeaderSize+FooterSize || fileSize%PageSize != 0 {
		return segmentFooter{}, fmt.Errorf("%w: invalid sealed file size %d", ErrCorruptSegment, fileSize)
	}
	footerOff := uint64(fileSize - FooterSize)
	ftr, err := decodeFooterPage(ftrPage)
	if err != nil {
		return segmentFooter{}, err
	}
	if ftr.SegmentID != segID {
		return segmentFooter{}, fmt.Errorf("%w: footer segment id mismatch (want=%d got=%d)", ErrCorruptSegment, segID, ftr.SegmentID)
	}
	if ftr.ValidEndOff < HeaderSize || ftr.ValidEndOff > maxSegmentDataEnd || ftr.ValidEndOff > footerOff {
		return segmentFooter{}, fmt.Errorf("%w: footer validEndOff=%d inconsistent with footerOff=%d", ErrCorruptSegment, ftr.ValidEndOff, footerOff)
	}
	switch ftr.Version {
	case FormatVersion:
		if alignUpU64(ftr.ValidEndOff, PageSize) != footerOff {
			return segmentFooter{}, fmt.Errorf("%w: v1 footer validEndOff=%d inconsistent with footerOff=%d", ErrCorruptSegment, ftr.ValidEndOff, footerOff)
		}
	case FooterFormatVersionV2:
		if ftr.MetaIndexLen == 0 {
			if ftr.MetaIndexOff != 0 || ftr.MetaIndexCRC32C != 0 || alignUpU64(ftr.ValidEndOff, PageSize) != footerOff {
				return segmentFooter{}, fmt.Errorf("%w: v2 footer (no meta index) validEndOff=%d metaOff=%d inconsistent with footerOff=%d",
					ErrCorruptSegment, ftr.ValidEndOff, ftr.MetaIndexOff, footerOff)
			}
		} else {
			if !v2FooterLayoutMatches(ftr.ValidEndOff, ftr.MetaIndexOff, ftr.MetaIndexLen, footerOff) {
				return segmentFooter{}, fmt.Errorf("%w: v2 footer meta index [%d,+%d) inconsistent with validEndOff=%d footerOff=%d",
					ErrCorruptSegment, ftr.MetaIndexOff, ftr.MetaIndexLen, ftr.ValidEndOff, footerOff)
			}
			if ftr.RecordCount == 0 || uint64(ftr.MetaIndexLen)/metaIndexEntryFixedSize < ftr.RecordCount {
				return segmentFooter{}, fmt.Errorf("%w: v2 footer metaIndexLen=%d inconsistent with recordCount=%d",
					ErrCorruptSegment, ftr.MetaIndexLen, ftr.RecordCount)
			}
		}
	default:
		return segmentFooter{}, fmt.Errorf("%w: unsupported footer version %d", ErrCorruptSegment, ftr.Version)
	}
	if hdr.SegmentID != segID {
		return segmentFooter{}, fmt.Errorf("%w: header segment id mismatch (want=%d got=%d)", ErrCorruptSegment, segID, hdr.SegmentID)
	}
	if isOversizedSingle(hdr.Flags) && ftr.RecordCount != 1 {
		return segmentFooter{}, fmt.Errorf("%w: oversized single-record segment %d has recordCount=%d (want 1)",
			ErrCorruptSegment, segID, ftr.RecordCount)
	}
	return ftr, nil
}

func (s *Store) verifySealedFile(f sys.File, segID uint64, fileSize int64, hdr segmentHeader, ftrPage []byte) (segmentFooter, error) {
	ftr, err := s.verifySealedHeaderAndFooter(segID, fileSize, hdr, ftrPage)
	if err != nil {
		return segmentFooter{}, err
	}
	footerOff := uint64(fileSize - FooterSize)
	dataPadEnd := alignUpU64(ftr.ValidEndOff, PageSize)
	metaEnd := ftr.MetaIndexOff + uint64(ftr.MetaIndexLen)

	// Verify FullFileCRC32C over [0, footerOff), zero tail padding, and
	// MetaIndexCRC32C (when present) using 4 KiB-aligned reads.
	const chunkSize = 64 << 10
	buf := make([]byte, chunkSize)
	var crc uint32
	var metaCRC uint32
	for off := int64(0); off < int64(footerOff); {
		rem := int64(footerOff) - off
		toRead := chunkSize
		if rem < int64(toRead) {
			toRead = int(rem)
		}
		n, rerr := s.preadAlignedFull(f, buf[:toRead], off)
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return segmentFooter{}, rerr
		}
		if n != toRead {
			return segmentFooter{}, fmt.Errorf("%w: short read verifying crc at %d", ErrCorruptSegment, off)
		}
		chunkStart := uint64(off)
		chunkEnd := chunkStart + uint64(toRead)
		crc = crc32.Update(crc, crc32cTable, buf[:toRead])

		// Check zero padding in [ValidEndOff, dataPadEnd).
		pStart := max(chunkStart, ftr.ValidEndOff)
		pEnd := min(chunkEnd, dataPadEnd)
		if pEnd > pStart && !isAllZero(buf[pStart-chunkStart:pEnd-chunkStart]) {
			return segmentFooter{}, fmt.Errorf("%w: non-zero sealed tail padding at offset %d", ErrCorruptSegment, pStart)
		}

		if ftr.MetaIndexLen > 0 {
			mStart := max(chunkStart, ftr.MetaIndexOff)
			mEnd := min(chunkEnd, metaEnd)
			if mEnd > mStart {
				metaCRC = crc32.Update(metaCRC, crc32cTable, buf[mStart-chunkStart:mEnd-chunkStart])
			}
			mpStart := max(chunkStart, metaEnd)
			mpEnd := min(chunkEnd, footerOff)
			if mpEnd > mpStart && !isAllZero(buf[mpStart-chunkStart:mpEnd-chunkStart]) {
				return segmentFooter{}, fmt.Errorf("%w: non-zero meta index tail padding at offset %d", ErrCorruptSegment, mpStart)
			}
		}

		off += int64(toRead)
	}
	if crc != ftr.FullFileCRC32C {
		return segmentFooter{}, fmt.Errorf("%w: full-file crc mismatch (want=%#x got=%#x)", ErrCorruptSegment, ftr.FullFileCRC32C, crc)
	}
	if ftr.MetaIndexLen > 0 && metaCRC != ftr.MetaIndexCRC32C {
		return segmentFooter{}, fmt.Errorf("%w: meta index crc mismatch (want=%#x got=%#x)", ErrCorruptSegment, ftr.MetaIndexCRC32C, metaCRC)
	}
	return ftr, nil
}

func (s *Store) recoverUnsealedSegment(f sys.File, segID uint64, name string, fileSize int64, hdr segmentHeader, hdrPage []byte) (recoveredSegment, error) {
	// Read full file via aligned Pread to scan records cleanly.
	readLen := alignUpInt64(fileSize, PageSize)
	data := make([]byte, readLen)
	copy(data[:HeaderSize], hdrPage)
	for off := int64(HeaderSize); off < readLen; {
		step := int64(64 << 10)
		if readLen-off < step {
			step = readLen - off
		}
		n, rerr := s.preadAlignedFull(f, data[off:off+step], off)
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return recoveredSegment{}, rerr
		}
		if n == 0 {
			break
		}
		off += step
	}
	live := data[:fileSize]

	var (
		pos          uint64 = HeaderSize
		recordCount  uint64
		minWALSeq    uint64
		maxWALSeq    uint64
		metaIndexBuf []byte
		oversized    = isOversizedSingle(hdr.Flags)
	)

	for pos < uint64(len(live)) {
		remInPage := PageSize - (pos % PageSize)
		if remInPage < PageSize {
			if remInPage < 4 {
				if pos+remInPage <= uint64(len(live)) && isAllZero(live[pos:pos+remInPage]) {
					pos += remInPage
					continue
				}
			} else if pos+4 <= uint64(len(live)) && binary.LittleEndian.Uint32(live[pos:pos+4]) == PadMagic {
				if pos+remInPage > uint64(len(live)) || !isAllZero(live[pos+4:pos+remInPage]) {
					break
				}
				pos += remInPage
				continue
			}
		}
		if pos+RecordHeaderSize > uint64(len(live)) {
			break
		}
		rh := decodeRecordHeader(live[pos : pos+RecordHeaderSize])
		if rh.Magic == 0 {
			break
		}
		if rh.Magic != RecordMagic {
			break
		}
		if rh.RecordLen < RecordHeaderSize || uint64(RecordHeaderSize)+uint64(rh.MetaLen) > uint64(rh.RecordLen) {
			break
		}
		if pos+uint64(rh.RecordLen) > uint64(len(live)) {
			break
		}
		recBytes := live[pos : pos+uint64(rh.RecordLen)]
		metaView, _, walSeq, flags, payloadCRC, err := VerifyRecordView(recBytes, segID, uint32(pos))
		if err != nil {
			break
		}
		metaIndexBuf = appendRecordMetaEntry(metaIndexBuf, uint32(pos), rh.RecordLen, payloadCRC, walSeq, flags, metaView)
		recordCount++
		if walSeq > 0 {
			if minWALSeq == 0 || walSeq < minWALSeq {
				minWALSeq = walSeq
			}
			if walSeq > maxWALSeq {
				maxWALSeq = walSeq
			}
		}
		pos += uint64(rh.RecordLen)
		if oversized {
			// Oversized single-record segments contain at most one record.
			break
		}
	}

	if recordCount == 0 {
		return recoveredSegment{remove: true}, nil
	}

	// pad a partial tail page with PadMagic (or pure zeros for oversized
	// segments that will be force-sealed immediately without further appends),
	// or with zeros when fewer than 4 bytes remain.  the next Append then starts
	// on a fresh page and never changes a page that is already on disk.
	dataEndAligned := alignUpU64(pos, PageSize)
	data = data[:dataEndAligned]
	tail := data[pos:]
	clear(tail)
	validEndOff := dataEndAligned
	if oversized {
		validEndOff = pos
	} else if len(tail) >= 4 {
		binary.LittleEndian.PutUint32(tail, PadMagic)
	}

	// after a failed fsync the kernel marks the pages clean, so reads return
	// records that are not on disk and the next fsync skips them.  write every
	// page back to make it dirty again.  without this, a power loss leaves a hole
	// and the next Open drops every record after it.  the bytes do not change, so
	// a power loss during the write cannot damage a record that is on disk.
	if err := s.pwriteAligned(f, data, 0); err != nil {
		return recoveredSegment{}, err
	}
	if uint64(fileSize) != dataEndAligned {
		if err := s.ioPool.Truncate(f, int64(dataEndAligned)); err != nil {
			return recoveredSegment{}, err
		}
	}
	if err := s.ioPool.Fdatasync(f); err != nil {
		return recoveredSegment{}, err
	}

	entry := &segmentEntry{
		segID:       segID,
		name:        name,
		partitionID: hdr.PartitionID,
		streamKind:  hdr.StreamKind,
		flags:       hdr.Flags,
		createdMS:   hdr.CreatedMS,
		epoch:       hdr.Epoch,
		recordCount: recordCount,
		validEndOff: validEndOff,
		flushedOff:  validEndOff,
		syncedOff:   validEndOff,
		dirSynced:   false,
		fileSize:    dataEndAligned,
		minWALSeq:   minWALSeq,
		maxWALSeq:   maxWALSeq,
		sealed:      false,
	}
	act := &activeSegment{
		segID:        segID,
		name:         name,
		partitionID:  hdr.PartitionID,
		streamKind:   hdr.StreamKind,
		flags:        hdr.Flags,
		createdMS:    hdr.CreatedMS,
		epoch:        hdr.Epoch,
		openedAt:     s.clock.MonoNow(),
		bufBaseOff:   dataEndAligned,
		buf:          nil,
		metaIndexBuf: metaIndexBuf,
		writeOff:     validEndOff,
		flushedOff:   validEndOff,
		recordCount:        recordCount,
		minWALSeq:          minWALSeq,
		maxWALSeq:          maxWALSeq,
		runningCRC:         crc32.Checksum(data, crc32cTable),
		flushedMetaLen:     len(metaIndexBuf),
		flushedRecordCount: recordCount,
		flushedMinWALSeq:   minWALSeq,
		flushedMaxWALSeq:   maxWALSeq,
	}
	return recoveredSegment{entry: entry, active: act}, nil
}

// Close closes the store, waiting for any in-flight deletes, closing open FDs,
// shutting down an owned IOPool, and releasing the directory lock.
func (s *Store) Close() error {
	s.writeMu.Lock()
	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		s.writeMu.Unlock()
		return nil
	}
	s.closed = true
	s.metaMu.Unlock()
	s.active = nil
	s.writeMu.Unlock()

	s.deleteWG.Wait()
	s.ioWG.Wait()
	s.fdCache.closeAll()
	if s.ownPool {
		s.ioPool.Close()
	}
	var lockErr error
	if s.dirLock != nil {
		lockErr = s.dirLock.Close()
	}
	return lockErr
}

// HaltedErr returns the latched fatal error if the store has halted, or nil.
func (s *Store) HaltedErr() error {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	return s.haltedErr
}

// Halt stops the store as a fatal storage error does.  no segment is unlinked
// after this, and only a reopen clears it.
func (s *Store) Halt(err error) error {
	return s.latchHalt(err)
}

func (s *Store) latchHalt(err error) error {
	if err == nil {
		return nil
	}
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	if s.haltedErr == nil {
		s.haltedErr = wrapHalted(err)
	}
	return s.haltedErr
}

// fsyncOrHalt runs fsync with mu locked and latches its error before it unlocks
// mu.  the kernel reports a failed fsync to one caller only.  the next caller
// for the same file must find the store halted, because its own fsync returns
// success for records that are not on disk.
func (s *Store) fsyncOrHalt(mu *sync.Mutex, fsync func() error) error {
	mu.Lock()
	defer mu.Unlock()
	if err := s.HaltedErr(); err != nil {
		return err
	}
	return s.latchHalt(fsync())
}

func (s *Store) syncDirOrHalt() error {
	return s.fsyncOrHalt(&s.dirSyncMu, func() error { return s.ioPool.SyncDir(s.fs) })
}

// classifyWriteErr returns a wrapped ErrNoSpace without halting the store on
// recoverable disk-full errors, preserves ErrClosed, and latches ErrColdHalted
// on all other fatal storage errors.  do not use it for an fsync error.  the
// kernel can drop dirty pages when fsync fails, and the next fsync then returns
// success for records that are not on disk.
func (s *Store) classifyWriteErr(err error) error {
	if err == nil {
		return nil
	}
	if isNoSpaceErr(err) {
		return wrapNoSpace(err)
	}
	if errors.Is(err, ErrClosed) {
		return ErrClosed
	}
	return s.latchHalt(err)
}

func (s *Store) checkMutateMetaLocked(allowDuringInstall bool) error {
	if s.closed {
		return ErrClosed
	}
	if s.haltedErr != nil {
		return s.haltedErr
	}
	if s.installing && !allowDuringInstall {
		return ErrInstallInProgress
	}
	return nil
}

// Append appends a record to the active segment for streamKind and returns its
// replica-local PayloadRef. If the active segment would exceed SegmentTargetBytes,
// it is sealed first and a new active segment is opened. If the single record
// alone exceeds SegmentTargetBytes, it is written to a dedicated auto-sealed
// segment with SegFlagOversizedSingle without disturbing the active segment.
func (s *Store) Append(kind StreamKind, walSeq uint64, flags uint32, meta, payload []byte) (PayloadRef, error) {
	return s.appendRecord(kind, walSeq, flags, meta, payload, false)
}

// AppendPageAligned appends a record starting at a 4 KiB-aligned offset
// (PayloadRef.Offset % PageSize == 0) so the record can later be read directly
// via ReadRecordAtOffset without storing record length or CRC externally.
// On an active segment with an unaligned writeOff, a PadMagic (or zero if <4 B
// remain) padding tail is emitted to reach the next 4 KiB boundary (or the
// segment is rotated first if padding + record would exceed SegmentTargetBytes).
// Oversized records automatically use the dedicated SegFlagOversizedSingle path
// where Offset == HeaderSize == PageSize.
func (s *Store) AppendPageAligned(kind StreamKind, walSeq uint64, flags uint32, meta, payload []byte) (PayloadRef, error) {
	return s.appendRecord(kind, walSeq, flags, meta, payload, true)
}

func (s *Store) appendRecord(kind StreamKind, walSeq uint64, flags uint32, meta, payload []byte, pageAligned bool) (PayloadRef, error) {
	if uint64(len(meta)) > maxSegmentDataEnd || uint64(len(payload)) > maxSegmentDataEnd {
		return PayloadRef{}, ErrRecordTooLarge
	}
	recLenU64 := uint64(RecordHeaderSize) + uint64(len(meta)) + uint64(len(payload))
	if (s.cfg.MaxRecordBytes > 0 && recLenU64 > s.cfg.MaxRecordBytes) || HeaderSize+recLenU64 > maxSegmentDataEnd {
		return PayloadRef{}, ErrRecordTooLarge
	}
	recLen := uint32(recLenU64)
	metaEntryLen := uint64(metaIndexEntryFixedSize) + uint64(len(meta))
	if metaEntryLen > math.MaxUint32 {
		return PayloadRef{}, ErrRecordTooLarge
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.metaMu.Lock()
	if err := s.checkMutateMetaLocked(false); err != nil {
		s.metaMu.Unlock()
		return PayloadRef{}, err
	}
	s.metaMu.Unlock()

	singleSegProjected := alignUpU64(HeaderSize+recLenU64, PageSize) + alignUpU64(metaEntryLen, PageSize) + FooterSize
	if singleSegProjected > s.cfg.SegmentTargetBytes {
		return s.appendOversizedWriteLocked(kind, walSeq, flags, meta, payload, recLen)
	}

	as := s.active[kind]
	if as != nil && as.recordCount > 0 {
		var padBytes uint64
		if pageAligned {
			if rem := as.writeOff % PageSize; rem != 0 {
				padBytes = PageSize - rem
			}
		}
		nextWriteOff := as.writeOff + padBytes + uint64(recLen)
		nextMetaLen := uint64(len(as.metaIndexBuf)) + metaEntryLen
		projectedSize := alignUpU64(nextWriteOff, PageSize) + alignUpU64(nextMetaLen, PageSize) + FooterSize
		if nextWriteOff > maxSegmentDataEnd || nextMetaLen > math.MaxUint32 || projectedSize > s.cfg.SegmentTargetBytes {
			if _, err := s.sealActiveWriteLocked(as); err != nil {
				return PayloadRef{}, err
			}
			as = nil
		}
	}

	if as == nil {
		var err error
		as, err = s.createActiveWriteLocked(kind)
		if err != nil {
			return PayloadRef{}, err
		}
	}

	var padBytes uint64
	if pageAligned {
		if rem := as.writeOff % PageSize; rem != 0 {
			padBytes = PageSize - rem
		}
	}
	offset := uint32(as.writeOff + padBytes)
	assertInvariant(!pageAligned || offset%PageSize == 0, "AppendPageAligned produced unaligned offset")

	oldLen := len(as.buf)
	oldMetaLen := len(as.metaIndexBuf)
	oldWriteOff := as.writeOff
	oldRecordCount := as.recordCount
	oldMinWALSeq := as.minWALSeq
	oldMaxWALSeq := as.maxWALSeq
	needLen := oldLen + int(padBytes) + int(recLen)
	if cap(as.buf) < alignUpInt(needLen, PageSize) {
		newCap := alignUpInt(max(needLen, cap(as.buf)*2), PageSize)
		next := make([]byte, needLen, newCap)
		copy(next, as.buf)
		as.buf = next
	} else {
		as.buf = as.buf[:needLen]
	}

	if padBytes > 0 {
		padSlice := as.buf[oldLen : oldLen+int(padBytes)]
		if padBytes >= 4 {
			binary.LittleEndian.PutUint32(padSlice[:4], PadMagic)
			clear(padSlice[4:])
		} else {
			clear(padSlice)
		}
	}

	payloadCRC := encodeRecordInto(as.buf[oldLen+int(padBytes):needLen], as.segID, offset, walSeq, flags, meta, payload)
	as.metaIndexBuf = appendRecordMetaEntry(as.metaIndexBuf, offset, recLen, payloadCRC, walSeq, flags, meta)
	as.writeOff += padBytes + uint64(recLen)
	as.recordCount++
	if walSeq > 0 {
		if as.minWALSeq == 0 || walSeq < as.minWALSeq {
			as.minWALSeq = walSeq
		}
		if walSeq > as.maxWALSeq {
			as.maxWALSeq = walSeq
		}
	}

	if len(as.buf) >= s.cfg.FlushThreshold {
		if err := s.flushActiveWriteLocked(as); err != nil {
			as.buf = as.buf[:oldLen]
			as.metaIndexBuf = as.metaIndexBuf[:oldMetaLen]
			as.writeOff = oldWriteOff
			as.recordCount = oldRecordCount
			as.minWALSeq = oldMinWALSeq
			as.maxWALSeq = oldMaxWALSeq
			if isNoSpaceErr(err) && as.flushedOff > as.bufBaseOff && oldLen > 0 {
				if rerr := s.restorePartialFlushedPage(as); rerr != nil {
					as.dirtyTailPage = true
				}
			}
			return PayloadRef{}, err
		}
	}

	s.metaMu.Lock()
	if seg, ok := s.segments[as.segID]; ok {
		seg.validEndOff = as.writeOff
		seg.flushedOff = as.flushedOff
		seg.recordCount = as.recordCount
		seg.minWALSeq = as.minWALSeq
		seg.maxWALSeq = as.maxWALSeq
		if walSeq > 0 && (seg.openMinWALSeq == 0 || walSeq < seg.openMinWALSeq) {
			seg.openMinWALSeq = walSeq
		}
		if as.flushedOff > 0 {
			aligned := alignUpU64(as.flushedOff, PageSize)
			if aligned > seg.fileSize {
				seg.fileSize = aligned
			}
		}
	}
	s.metaMu.Unlock()

	return PayloadRef{
		SegmentID: as.segID,
		Offset:    offset,
		Length:    recLen,
		CRC32C:    payloadCRC,
	}, nil
}

// appendOversizedWriteLocked writes a single record whose projected segment
// size exceeds SegmentTargetBytes into a dedicated ephemeral segment tagged
// with SegFlagOversizedSingle and seals it immediately without touching
// s.active[kind].
func (s *Store) appendOversizedWriteLocked(kind StreamKind, walSeq uint64, flags uint32, meta, payload []byte, recLen uint32) (PayloadRef, error) {
	s.metaMu.Lock()
	if err := s.checkMutateMetaLocked(false); err != nil {
		s.metaMu.Unlock()
		return PayloadRef{}, err
	}
	segID := s.nextSegID
	s.nextSegID++
	s.metaMu.Unlock()

	const offset uint32 = HeaderSize
	validEndOff := uint64(HeaderSize) + uint64(recLen)
	dataEndAligned := alignUpU64(validEndOff, PageSize)
	payloadCRC := crc32.Checksum(payload, crc32cTable)

	var recHdr [RecordHeaderSize]byte
	binary.LittleEndian.PutUint32(recHdr[0:4], RecordMagic)
	binary.LittleEndian.PutUint32(recHdr[4:8], recLen)
	binary.LittleEndian.PutUint32(recHdr[8:12], uint32(len(meta)))
	binary.LittleEndian.PutUint32(recHdr[12:16], flags)
	binary.LittleEndian.PutUint64(recHdr[16:24], walSeq)
	binary.LittleEndian.PutUint32(recHdr[24:28], payloadCRC)
	loc := recordLocationPrefix(segID, offset)
	recCRC := crc32.Update(0, crc32cTable, loc[:])
	recCRC = crc32.Update(recCRC, crc32cTable, recHdr[0:28])
	recCRC = crc32.Update(recCRC, crc32cTable, meta)
	recCRC = crc32.Update(recCRC, crc32cTable, payload)
	binary.LittleEndian.PutUint32(recHdr[28:32], recCRC)

	var minWALSeq, maxWALSeq uint64
	if walSeq > 0 {
		minWALSeq = walSeq
		maxWALSeq = walSeq
	}

	// Build optional UserFooter before creating/writing the ephemeral file so
	// callback or size errors fail cleanly without disk I/O or halting.
	var userFooter []byte
	if s.cfg.BuildUserFooter != nil {
		var metaCopy []byte
		if len(meta) > 0 {
			metaCopy = make([]byte, len(meta))
			copy(metaCopy, meta)
		}
		uf, err := s.cfg.BuildUserFooter(SealMeta{
			SegmentID:   segID,
			PartitionID: s.cfg.PartitionID,
			StreamKind:  kind,
			Flags:       SegFlagOversizedSingle,
			Epoch:       s.cfg.Epoch,
			RecordCount: 1,
			ValidEndOff: validEndOff,
			MinWALSeq:   minWALSeq,
			MaxWALSeq:   maxWALSeq,
			Entries: []RecordMetaEntry{{
				Ref: PayloadRef{
					SegmentID: segID,
					Offset:    offset,
					Length:    recLen,
					CRC32C:    payloadCRC,
				},
				WALSeq: walSeq,
				Flags:  flags,
				Meta:   metaCopy,
			}},
		})
		if err != nil {
			return PayloadRef{}, err
		}
		if len(uf) > MaxUserFooterBytes {
			return PayloadRef{}, fmt.Errorf("%w: %w (%d > %d)", ErrInvalidConfig, ErrUserFooterTooLarge, len(uf), MaxUserFooterBytes)
		}
		if len(uf) > 0 {
			userFooter = make([]byte, len(uf))
			copy(userFooter, uf)
		}
	}

	name := segmentFileName(segID)
	createdMS := s.clock.NowMS()
	hdrPage := encodeHeaderPage(segmentHeader{
		Version:     FormatVersion,
		SegmentID:   segID,
		PartitionID: s.cfg.PartitionID,
		StreamKind:  kind,
		Flags:       SegFlagOversizedSingle,
		CreatedMS:   createdMS,
		Epoch:       s.cfg.Epoch,
	})

	metaIndexBuf := appendRecordMetaEntry(make([]byte, 0, metaIndexEntryFixedSize+len(meta)), offset, recLen, payloadCRC, walSeq, flags, meta)
	metaIndexOff := dataEndAligned
	metaIndexLen := uint32(len(metaIndexBuf))
	metaIndexCRC32C := crc32.Checksum(metaIndexBuf, crc32cTable)
	metaAlignedLen := alignUpInt(len(metaIndexBuf), PageSize)
	metaBlock := make([]byte, metaAlignedLen)
	copy(metaBlock, metaIndexBuf)
	footerOff := metaIndexOff + uint64(metaAlignedLen)

	fd, err := s.fdCache.acquire(name)
	if err != nil {
		return PayloadRef{}, s.classifyWriteErr(err)
	}
	fdReleased := false
	releaseFD := func() {
		if !fdReleased {
			fdReleased = true
			s.fdCache.release(fd)
		}
	}
	defer releaseFD()

	cleanupEphemeral := func() error {
		releaseFD()
		s.fdCache.evictAndWait(name)
		if rmErr := s.fs.Remove(name); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return rmErr
		}
		return nil
	}
	handleWriteErr := func(writeErr error) error {
		if isNoSpaceErr(writeErr) {
			if err := s.HaltedErr(); err != nil {
				return err
			}
			if rmErr := cleanupEphemeral(); rmErr != nil {
				return s.latchHalt(rmErr)
			}
			if syncErr := s.syncDirOrHalt(); syncErr != nil {
				return syncErr
			}
			return wrapNoSpace(writeErr)
		}
		if errors.Is(writeErr, ErrClosed) {
			return ErrClosed
		}
		return s.latchHalt(writeErr)
	}

	// Write and fsync header Page 0 before writing data pages so a concurrent
	// SyncDir from another stream cannot expose an uninitialized zero header
	// with trailing data pages after a reordered/torn crash.
	if err := s.pwriteAligned(fd.file, hdrPage[:], 0); err != nil {
		return PayloadRef{}, handleWriteErr(err)
	}
	var syncMu sync.Mutex
	syncFile := func() error { return s.ioPool.Fdatasync(fd.file) }
	if err := s.fsyncOrHalt(&syncMu, syncFile); err != nil {
		return PayloadRef{}, err
	}

	// Stream-write [HeaderSize, dataEndAligned) in bounded 4 KiB-aligned chunks
	// to keep memory usage O(1) even for multi-megabyte records.
	fullCRC := crc32.Checksum(hdrPage[:], crc32cTable)
	dataSpan := dataEndAligned - HeaderSize
	chunkCap := int(min(dataSpan, uint64(256<<10)))
	chunkBuf := make([]byte, chunkCap)
	srcs := [3][]byte{recHdr[:], meta, payload}
	srcIdx := 0
	srcPos := 0

	for fileOff := uint64(HeaderSize); fileOff < dataEndAligned; {
		step := int(min(uint64(chunkCap), dataEndAligned-fileOff))
		dst := chunkBuf[:step]
		filled := 0
		for filled < step && srcIdx < len(srcs) {
			src := srcs[srcIdx]
			if srcPos >= len(src) {
				srcIdx++
				srcPos = 0
				continue
			}
			n := copy(dst[filled:], src[srcPos:])
			filled += n
			srcPos += n
		}
		if filled < step {
			clear(dst[filled:step])
		}
		if err := s.pwriteAligned(fd.file, dst, int64(fileOff)); err != nil {
			return PayloadRef{}, handleWriteErr(err)
		}
		fullCRC = crc32.Update(fullCRC, crc32cTable, dst)
		fileOff += uint64(step)
	}

	// Write Meta Index Block before Fdatasync #1 so data and Meta Index are
	// durable before the footer sector is written.
	if err := s.pwriteAligned(fd.file, metaBlock, int64(metaIndexOff)); err != nil {
		return PayloadRef{}, handleWriteErr(err)
	}
	fullCRC = crc32.Update(fullCRC, crc32cTable, metaBlock)

	// Fdatasync #1 -> SyncDir -> v2 FooterPage -> Fdatasync #2.
	if err := s.fsyncOrHalt(&syncMu, syncFile); err != nil {
		return PayloadRef{}, err
	}
	if err := s.syncDirOrHalt(); err != nil {
		return PayloadRef{}, err
	}

	ftrPage := encodeFooterPage(segmentFooter{
		Version:         FooterFormatVersionV2,
		SegmentID:       segID,
		RecordCount:     1,
		ValidEndOff:     validEndOff,
		MinWALSeq:       minWALSeq,
		MaxWALSeq:       maxWALSeq,
		FullFileCRC32C:  fullCRC,
		MetaIndexOff:    metaIndexOff,
		MetaIndexLen:    metaIndexLen,
		MetaIndexCRC32C: metaIndexCRC32C,
		UserFooter:      userFooter,
	})
	if err := s.pwriteAligned(fd.file, ftrPage[:], int64(footerOff)); err != nil {
		return PayloadRef{}, handleWriteErr(err)
	}
	if err := s.fsyncOrHalt(&syncMu, syncFile); err != nil {
		return PayloadRef{}, err
	}

	finalSize := footerOff + FooterSize
	if !s.cfg.DisableAdvise {
		if adv, ok := fd.file.(sys.PageCacheAdviser); ok {
			_ = adv.AdviseDontNeed(0, int64(finalSize))
		}
	}
	releaseFD()

	entry := &segmentEntry{
		segID:           segID,
		name:            name,
		partitionID:     s.cfg.PartitionID,
		streamKind:      kind,
		flags:           SegFlagOversizedSingle,
		createdMS:       createdMS,
		epoch:           s.cfg.Epoch,
		recordCount:     1,
		validEndOff:     validEndOff,
		flushedOff:      validEndOff,
		syncedOff:       footerOff,
		dirSynced:       true,
		fileSize:        finalSize,
		minWALSeq:       minWALSeq,
		maxWALSeq:       maxWALSeq,
		fullFileCRC32C:  fullCRC,
		footerVersion:   FooterFormatVersionV2,
		metaIndexOff:    metaIndexOff,
		metaIndexLen:    metaIndexLen,
		metaIndexCRC32C: metaIndexCRC32C,
		userFooter:      userFooter,
		sealed:          true,
	}

	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return PayloadRef{}, ErrClosed
	}
	s.segments[segID] = entry
	s.metaMu.Unlock()

	return PayloadRef{
		SegmentID: segID,
		Offset:    offset,
		Length:    recLen,
		CRC32C:    payloadCRC,
	}, nil
}

func (s *Store) restorePartialFlushedPage(as *activeSegment) error {
	if len(as.buf) == 0 || len(as.buf) >= PageSize {
		return nil
	}
	fd, err := s.fdCache.acquire(as.name)
	if err != nil {
		return err
	}
	defer s.fdCache.release(fd)
	var page [PageSize]byte
	copy(page[:len(as.buf)], as.buf)
	return s.pwriteAligned(fd.file, page[:], int64(as.bufBaseOff))
}

func (s *Store) createActiveWriteLocked(kind StreamKind) (*activeSegment, error) {
	s.metaMu.Lock()
	if err := s.checkMutateMetaLocked(false); err != nil {
		s.metaMu.Unlock()
		return nil, err
	}
	segID := s.nextSegID
	s.nextSegID++
	s.metaMu.Unlock()

	name := segmentFileName(segID)
	createdMS := s.clock.NowMS()
	openedAt := s.clock.MonoNow()
	hdr := segmentHeader{
		Version:     FormatVersion,
		SegmentID:   segID,
		PartitionID: s.cfg.PartitionID,
		StreamKind:  kind,
		CreatedMS:   createdMS,
		Epoch:       s.cfg.Epoch,
	}
	hdrPage := encodeHeaderPage(hdr)

	fd, err := s.fdCache.acquire(name)
	if err != nil {
		return nil, s.classifyWriteErr(err)
	}
	fdReleased := false
	releaseFD := func() {
		if !fdReleased {
			fdReleased = true
			s.fdCache.release(fd)
		}
	}
	defer releaseFD()

	cleanupOnNoSpace := func(writeErr error) error {
		releaseFD()
		s.fdCache.evictAndWait(name)
		_ = s.fs.Remove(name)
		return wrapNoSpace(writeErr)
	}

	if err := s.pwriteAligned(fd.file, hdrPage[:], 0); err != nil {
		if isNoSpaceErr(err) {
			return nil, cleanupOnNoSpace(err)
		}
		return nil, s.latchHalt(err)
	}
	// Make the header sector durable before writing any data sectors so a
	// concurrent SyncDir from another stream cannot expose an uninitialized
	// zero header with trailing data pages after a reordered/torn crash.
	if err := s.ioPool.Fdatasync(fd.file); err != nil {
		return nil, s.latchHalt(err)
	}
	releaseFD()

	as := &activeSegment{
		segID:       segID,
		name:        name,
		partitionID: s.cfg.PartitionID,
		streamKind:  kind,
		createdMS:   createdMS,
		epoch:       s.cfg.Epoch,
		openedAt:    openedAt,
		bufBaseOff:  HeaderSize,
		buf:         make([]byte, 0, PageSize),
		writeOff:    HeaderSize,
		flushedOff:  HeaderSize,
		runningCRC:  crc32.Checksum(hdrPage[:], crc32cTable),
	}
	entry := &segmentEntry{
		segID:       segID,
		name:        name,
		partitionID: s.cfg.PartitionID,
		streamKind:  kind,
		createdMS:   createdMS,
		epoch:       s.cfg.Epoch,
		validEndOff: HeaderSize,
		flushedOff:  HeaderSize,
		syncedOff:   HeaderSize,
		dirSynced:   false,
		fileSize:    HeaderSize,
	}

	s.metaMu.Lock()
	s.segments[segID] = entry
	s.unsealedSegs[segID] = entry
	s.metaMu.Unlock()
	s.active[kind] = as
	return as, nil
}

func (s *Store) flushActiveWriteLocked(as *activeSegment) error {
	if as == nil || (as.writeOff == as.flushedOff && !as.dirtyTailPage) {
		return nil
	}
	n := len(as.buf)
	if n == 0 {
		as.dirtyTailPage = false
		return nil
	}
	alignedLen := alignUpInt(n, PageSize)
	if cap(as.buf) < alignedLen {
		next := make([]byte, n, alignedLen)
		copy(next, as.buf)
		as.buf = next
	}
	padded := as.buf[:alignedLen]
	clear(padded[n:alignedLen])

	fd, err := s.fdCache.acquire(as.name)
	if err != nil {
		return s.classifyWriteErr(err)
	}
	defer s.fdCache.release(fd)

	if err := s.pwriteAligned(fd.file, padded, int64(as.bufBaseOff)); err != nil {
		if isNoSpaceErr(err) {
			prevAligned := alignUpU64(as.flushedOff, PageSize)
			if trErr := s.ioPool.Truncate(fd.file, int64(prevAligned)); trErr != nil {
				return s.latchHalt(trErr)
			}
			return wrapNoSpace(err)
		}
		return s.latchHalt(err)
	}

	fullBytes := n &^ (PageSize - 1)
	if fullBytes > 0 {
		as.runningCRC = crc32.Update(as.runningCRC, crc32cTable, padded[:fullBytes])
		tailLen := n - fullBytes
		copy(as.buf[:tailLen], padded[fullBytes:n])
		as.buf = as.buf[:tailLen]
		as.bufBaseOff += uint64(fullBytes)
	}
	as.flushedOff = as.writeOff
	as.flushedMetaLen = len(as.metaIndexBuf)
	as.flushedRecordCount = as.recordCount
	as.flushedMinWALSeq = as.minWALSeq
	as.flushedMaxWALSeq = as.maxWALSeq
	as.dirtyTailPage = false

	s.metaMu.Lock()
	if seg, ok := s.segments[as.segID]; ok {
		seg.flushedOff = as.flushedOff
		alignedEnd := alignUpU64(as.flushedOff, PageSize)
		if alignedEnd > seg.fileSize {
			seg.fileSize = alignedEnd
		}
	}
	s.metaMu.Unlock()
	return nil
}

type syncTarget struct {
	seg          *segmentEntry
	segName      string
	targetOff    uint64
	needDataSync bool
	needDirSync  bool
	installGen   uint64
}

func (s *Store) syncActiveStreams(kind StreamKind, all bool) error {
	var targets []syncTarget

	defer func() {
		for _, t := range targets {
			s.releaseReadPinEntry(t.seg)
			s.ioWG.Done()
		}
	}()

	// Phase 1 (under writeMu): page-pad and write any buffered tail pages, then
	// snapshot pinned sync targets so Fdatasync and SyncDir execute off writeMu.
	err := func() error {
		s.writeMu.Lock()
		defer s.writeMu.Unlock()

		s.metaMu.Lock()
		if err := s.checkMutateMetaLocked(false); err != nil {
			s.metaMu.Unlock()
			return err
		}
		gen := s.installGen
		s.metaMu.Unlock()

		var activeList []*activeSegment
		if all {
			activeList = make([]*activeSegment, 0, len(s.active))
			for _, as := range s.active {
				if as != nil {
					activeList = append(activeList, as)
				}
			}
			sort.Slice(activeList, func(i, j int) bool { return activeList[i].segID < activeList[j].segID })
		} else if as := s.active[kind]; as != nil {
			activeList = []*activeSegment{as}
		}

		for _, as := range activeList {
			if len(as.buf) > 0 {
				n := len(as.buf)
				alignedLen := alignUpInt(n, PageSize)
				if cap(as.buf) < alignedLen {
					next := make([]byte, n, alignedLen)
					copy(next, as.buf)
					as.buf = next
				}
				padded := as.buf[:alignedLen]
				padBytes := alignedLen - n
				if padBytes >= 4 {
					binary.LittleEndian.PutUint32(padded[n:n+4], PadMagic)
					clear(padded[n+4 : alignedLen])
				} else if padBytes > 0 {
					clear(padded[n:alignedLen])
				}

				writeErr := func() error {
					fd, err := s.fdCache.acquire(as.name)
					if err != nil {
						return s.classifyWriteErr(err)
					}
					defer s.fdCache.release(fd)

					pwriteErr := s.pwriteAligned(fd.file, padded, int64(as.bufBaseOff))
					if pwriteErr != nil {
						if isNoSpaceErr(pwriteErr) {
							prevAligned := alignUpU64(as.flushedOff, PageSize)
							if trErr := s.ioPool.Truncate(fd.file, int64(prevAligned)); trErr != nil {
								return s.latchHalt(trErr)
							}
							if as.flushedOff > as.bufBaseOff && n < PageSize {
								var restored [PageSize]byte
								copy(restored[:n], as.buf[:n])
								if rerr := s.pwriteAligned(fd.file, restored[:], int64(as.bufBaseOff)); rerr != nil {
									as.dirtyTailPage = true
								}
							}
							return wrapNoSpace(pwriteErr)
						}
						return s.latchHalt(pwriteErr)
					}
					return nil
				}()
				if writeErr != nil {
					return writeErr
				}

				// Advancing writeOff to the next 4 KiB page boundary ensures subsequent
				// Appends start on a fresh page and never RMW an already-fsynced page.
				as.runningCRC = crc32.Update(as.runningCRC, crc32cTable, padded)
				as.bufBaseOff += uint64(alignedLen)
				as.buf = as.buf[:0]
				as.writeOff = as.bufBaseOff
				as.flushedOff = as.bufBaseOff
				as.flushedMetaLen = len(as.metaIndexBuf)
				as.flushedRecordCount = as.recordCount
				as.flushedMinWALSeq = as.minWALSeq
				as.flushedMaxWALSeq = as.maxWALSeq
				as.dirtyTailPage = false
			}

			s.metaMu.Lock()
			seg := s.segments[as.segID]
			if seg != nil && !seg.deleting && !seg.deleted {
				seg.validEndOff = as.writeOff
				seg.flushedOff = as.flushedOff
				if as.flushedOff > seg.fileSize {
					seg.fileSize = as.flushedOff
				}
				if seg.openMinWALSeq > 0 {
					seg.unsyncedSpans = append(seg.unsyncedSpans, unsyncedSpan{
						endOff:    as.writeOff,
						minWALSeq: seg.openMinWALSeq,
					})
					seg.openMinWALSeq = 0
				}
				needDataSync := as.writeOff > seg.syncedOff
				needDirSync := !seg.dirSynced
				if needDataSync || needDirSync {
					seg.readPins++
					s.ioWG.Add(1)
					targets = append(targets, syncTarget{
						seg:          seg,
						segName:      as.name,
						targetOff:    as.writeOff,
						needDataSync: needDataSync,
						needDirSync:  needDirSync,
						installGen:   gen,
					})
				}
			}
			s.metaMu.Unlock()
		}
		return nil
	}()
	if err != nil {
		return err
	}
	if len(targets) == 0 {
		return nil
	}

	// Phase 2 (off writeMu): execute Fdatasync per target and SyncDir once if needed.
	needDirSync := false
	for _, t := range targets {
		if t.needDirSync {
			needDirSync = true
		}
		if !t.needDataSync {
			continue
		}
		syncErr := func() error {
			fd, err := s.fdCache.acquire(t.segName)
			if err != nil {
				return s.classifyWriteErr(err)
			}
			defer s.fdCache.release(fd)
			return s.fsyncOrHalt(&t.seg.syncMu, func() error { return s.ioPool.Fdatasync(fd.file) })
		}()
		if syncErr != nil {
			return syncErr
		}
	}
	if needDirSync {
		if err := s.syncDirOrHalt(); err != nil {
			return err
		}
	}

	// Phase 3 (under metaMu): monotonically advance durable watermarks and retire
	// only the unsynced WAL spans covered by syncedOff.
	s.metaMu.Lock()
	if s.haltedErr != nil {
		err := s.haltedErr
		s.metaMu.Unlock()
		return err
	}
	for _, t := range targets {
		if s.installGen != t.installGen || t.seg.deleted {
			continue
		}
		if t.needDataSync && t.targetOff > t.seg.syncedOff {
			t.seg.syncedOff = t.targetOff
		}
		if t.needDirSync {
			t.seg.dirSynced = true
		}
		if t.seg.dirSynced && len(t.seg.unsyncedSpans) > 0 {
			keep := 0
			for _, sp := range t.seg.unsyncedSpans {
				if sp.endOff > t.seg.syncedOff {
					t.seg.unsyncedSpans[keep] = sp
					keep++
				}
			}
			if keep == 0 {
				t.seg.unsyncedSpans = nil
			} else {
				t.seg.unsyncedSpans = t.seg.unsyncedSpans[:keep]
			}
		}
	}
	s.metaMu.Unlock()
	return nil
}

func (s *Store) sealActiveWriteLocked(as *activeSegment) (SegmentInfo, error) {
	if as == nil {
		return SegmentInfo{}, nil
	}

	// Build optional UserFooter before mutating disk so callback/size validation
	// errors fail cleanly without halting the store or leaving partial seal I/O.
	var userFooter []byte
	if s.cfg.BuildUserFooter != nil {
		var entries []RecordMetaEntry
		if len(as.metaIndexBuf) > 0 {
			var decErr error
			entries, decErr = decodeRecordMetaEntries(as.metaIndexBuf, as.segID, as.recordCount, as.writeOff)
			if decErr != nil {
				return SegmentInfo{}, s.latchHalt(decErr)
			}
		}
		uf, err := s.cfg.BuildUserFooter(SealMeta{
			SegmentID:   as.segID,
			PartitionID: as.partitionID,
			StreamKind:  as.streamKind,
			Flags:       as.flags,
			Epoch:       as.epoch,
			RecordCount: as.recordCount,
			ValidEndOff: as.writeOff,
			MinWALSeq:   as.minWALSeq,
			MaxWALSeq:   as.maxWALSeq,
			Entries:     entries,
		})
		if err != nil {
			return SegmentInfo{}, err
		}
		if len(uf) > MaxUserFooterBytes {
			return SegmentInfo{}, fmt.Errorf("%w: %w (%d > %d)", ErrInvalidConfig, ErrUserFooterTooLarge, len(uf), MaxUserFooterBytes)
		}
		if len(uf) > 0 {
			userFooter = make([]byte, len(uf))
			copy(userFooter, uf)
		}
	}

	if err := s.flushActiveWriteLocked(as); err != nil {
		return SegmentInfo{}, err
	}

	fd, err := s.fdCache.acquire(as.name)
	if err != nil {
		return SegmentInfo{}, s.classifyWriteErr(err)
	}
	defer s.fdCache.release(fd)

	s.metaMu.Lock()
	seg := s.segments[as.segID]
	s.metaMu.Unlock()
	if seg == nil {
		return SegmentInfo{}, fmt.Errorf("%w: segment %d", ErrSegmentNotFound, as.segID)
	}

	dataEndAligned := alignUpU64(as.writeOff, PageSize)
	fullCRC := as.runningCRC
	if n := len(as.buf); n > 0 {
		remAligned := alignUpInt(n, PageSize)
		if cap(as.buf) < remAligned {
			next := make([]byte, n, remAligned)
			copy(next, as.buf)
			as.buf = next
		}
		padded := as.buf[:remAligned]
		clear(padded[n:remAligned])
		fullCRC = crc32.Update(fullCRC, crc32cTable, padded)
	}
	assertInvariant(as.bufBaseOff+uint64(alignUpInt(len(as.buf), PageSize)) == dataEndAligned, "seal data end offset mismatch")

	var (
		metaIndexOff    uint64
		metaIndexLen    uint32
		metaIndexCRC32C uint32
		footerOff       = dataEndAligned
	)
	if as.recordCount > 0 && len(as.metaIndexBuf) > 0 {
		assertInvariant(uint64(len(as.metaIndexBuf)) <= math.MaxUint32, "meta index exceeds uint32")
		metaIndexOff = dataEndAligned
		metaIndexLen = uint32(len(as.metaIndexBuf))
		metaIndexCRC32C = crc32.Checksum(as.metaIndexBuf, crc32cTable)
		metaAlignedLen := alignUpInt(len(as.metaIndexBuf), PageSize)
		metaBlock := make([]byte, metaAlignedLen)
		copy(metaBlock, as.metaIndexBuf)
		fullCRC = crc32.Update(fullCRC, crc32cTable, metaBlock)
		footerOff = metaIndexOff + uint64(metaAlignedLen)

		// Write Meta Index Block before Fdatasync #1 so both data pages and
		// Meta Index Block are durable before FooterPage is ever written.
		if err := s.pwriteAligned(fd.file, metaBlock, int64(metaIndexOff)); err != nil {
			if isNoSpaceErr(err) {
				if trErr := s.ioPool.Truncate(fd.file, int64(dataEndAligned)); trErr != nil {
					return SegmentInfo{}, s.latchHalt(trErr)
				}
				return SegmentInfo{}, wrapNoSpace(err)
			}
			return SegmentInfo{}, s.latchHalt(err)
		}
	}

	// Persist all data sectors and Meta Index Block before writing the footer
	// sector so a power loss mid-seal cannot leave a valid footer pointing at
	// unwritten data or Meta Index pages.
	syncFile := func() error { return s.ioPool.Fdatasync(fd.file) }
	if err := s.fsyncOrHalt(&seg.syncMu, syncFile); err != nil {
		return SegmentInfo{}, err
	}

	s.metaMu.Lock()
	needDirSync := !seg.dirSynced
	s.metaMu.Unlock()
	if needDirSync {
		if err := s.syncDirOrHalt(); err != nil {
			return SegmentInfo{}, err
		}
		s.metaMu.Lock()
		if seg, ok := s.segments[as.segID]; ok {
			seg.dirSynced = true
		}
		s.metaMu.Unlock()
	}

	ftr := segmentFooter{
		Version:         FooterFormatVersionV2,
		SegmentID:       as.segID,
		RecordCount:     as.recordCount,
		ValidEndOff:     as.writeOff,
		MinWALSeq:       as.minWALSeq,
		MaxWALSeq:       as.maxWALSeq,
		FullFileCRC32C:  fullCRC,
		MetaIndexOff:    metaIndexOff,
		MetaIndexLen:    metaIndexLen,
		MetaIndexCRC32C: metaIndexCRC32C,
		UserFooter:      userFooter,
	}
	ftrPage := encodeFooterPage(ftr)
	if err := s.pwriteAligned(fd.file, ftrPage[:], int64(footerOff)); err != nil {
		if isNoSpaceErr(err) {
			if trErr := s.ioPool.Truncate(fd.file, int64(dataEndAligned)); trErr != nil {
				return SegmentInfo{}, s.latchHalt(trErr)
			}
			return SegmentInfo{}, wrapNoSpace(err)
		}
		return SegmentInfo{}, s.latchHalt(err)
	}
	if err := s.fsyncOrHalt(&seg.syncMu, syncFile); err != nil {
		return SegmentInfo{}, err
	}

	finalSize := footerOff + FooterSize
	if !s.cfg.DisableAdvise {
		if adv, ok := fd.file.(sys.PageCacheAdviser); ok {
			_ = adv.AdviseDontNeed(0, int64(finalSize))
		}
	}

	as.metaIndexBuf = nil
	if s.active[as.streamKind] == as {
		delete(s.active, as.streamKind)
	}

	s.metaMu.Lock()
	var info SegmentInfo
	if seg, ok := s.segments[as.segID]; ok {
		seg.validEndOff = as.writeOff
		seg.flushedOff = as.writeOff
		seg.syncedOff = footerOff
		seg.dirSynced = true
		seg.fileSize = finalSize
		seg.recordCount = as.recordCount
		seg.minWALSeq = as.minWALSeq
		seg.maxWALSeq = as.maxWALSeq
		seg.openMinWALSeq = 0
		seg.unsyncedSpans = nil
		seg.fullFileCRC32C = fullCRC
		seg.footerVersion = FooterFormatVersionV2
		seg.metaIndexOff = metaIndexOff
		seg.metaIndexLen = metaIndexLen
		seg.metaIndexCRC32C = metaIndexCRC32C
		seg.userFooter = userFooter
		seg.sealed = true
		delete(s.unsealedSegs, as.segID)
		info = seg.toInfo()
	}
	s.metaMu.Unlock()
	return info, nil
}

// Flush writes buffered active-segment data for kind to disk using aligned Pwrite.
func (s *Store) Flush(kind StreamKind) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.metaMu.Lock()
	if err := s.checkMutateMetaLocked(false); err != nil {
		s.metaMu.Unlock()
		return err
	}
	s.metaMu.Unlock()
	return s.flushActiveWriteLocked(s.active[kind])
}

// FlushAll flushes all active segments to disk without Fdatasync.
func (s *Store) FlushAll() error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.metaMu.Lock()
	if err := s.checkMutateMetaLocked(false); err != nil {
		s.metaMu.Unlock()
		return err
	}
	s.metaMu.Unlock()

	for _, as := range s.active {
		if err := s.flushActiveWriteLocked(as); err != nil {
			return err
		}
	}
	return nil
}

// Sync page-pads any partial tail page, flushes, and Fdatasyncs the active
// segment for kind (plus SyncDir on first sync) off writeMu, releasing
// WALReclaimFloor for the synced range without sealing the segment.
func (s *Store) Sync(kind StreamKind) error {
	return s.syncActiveStreams(kind, false)
}

// SyncAll page-pads any partial tail pages, flushes, and Fdatasyncs all active
// segments off writeMu without sealing them, advancing WALReclaimFloor only
// for spans covered by the completed sync.
func (s *Store) SyncAll() error {
	return s.syncActiveStreams(0, true)
}

// RollbackUnflushed discards any buffered-but-unflushed records in the active
// segment for kind (e.g., after Sync(kind) returns ErrNoSpace on pwrite before
// any bytes of the buffered tail became durable). Already-flushed bytes are
// preserved intact.
func (s *Store) RollbackUnflushed(kind StreamKind) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	as := s.active[kind]
	if as == nil || as.writeOff <= as.flushedOff {
		return
	}
	var keepBuf int
	if as.flushedOff > as.bufBaseOff {
		keepBuf = int(as.flushedOff - as.bufBaseOff)
	}
	if keepBuf <= len(as.buf) {
		as.buf = as.buf[:keepBuf]
	} else {
		as.buf = as.buf[:0]
	}
	if as.flushedMetaLen <= len(as.metaIndexBuf) {
		as.metaIndexBuf = as.metaIndexBuf[:as.flushedMetaLen]
	}
	as.writeOff = as.flushedOff
	as.recordCount = as.flushedRecordCount
	as.minWALSeq = as.flushedMinWALSeq
	as.maxWALSeq = as.flushedMaxWALSeq

	s.metaMu.Lock()
	if seg, ok := s.segments[as.segID]; ok {
		seg.validEndOff = as.writeOff
		seg.recordCount = as.recordCount
		seg.minWALSeq = as.minWALSeq
		seg.maxWALSeq = as.maxWALSeq
		if as.flushedOff == seg.syncedOff {
			seg.openMinWALSeq = 0
		}
	}
	s.metaMu.Unlock()
}

// Seal seals the active segment for kind if it is non-empty.
func (s *Store) Seal(kind StreamKind) (SegmentInfo, bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.metaMu.Lock()
	if err := s.checkMutateMetaLocked(false); err != nil {
		s.metaMu.Unlock()
		return SegmentInfo{}, false, err
	}
	s.metaMu.Unlock()

	as := s.active[kind]
	if as == nil || as.recordCount == 0 {
		return SegmentInfo{}, false, nil
	}
	info, err := s.sealActiveWriteLocked(as)
	if err != nil {
		return SegmentInfo{}, false, err
	}
	return info, true, nil
}

// SealAll seals all non-empty active segments.
func (s *Store) SealAll() ([]SegmentInfo, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.metaMu.Lock()
	if err := s.checkMutateMetaLocked(false); err != nil {
		s.metaMu.Unlock()
		return nil, err
	}
	s.metaMu.Unlock()

	kinds := make([]StreamKind, 0, len(s.active))
	for k := range s.active {
		kinds = append(kinds, k)
	}
	sort.Slice(kinds, func(i, j int) bool { return kinds[i] < kinds[j] })

	var out []SegmentInfo
	for _, k := range kinds {
		as := s.active[k]
		if as == nil || as.recordCount == 0 {
			continue
		}
		info, err := s.sealActiveWriteLocked(as)
		if err != nil {
			return out, err
		}
		out = append(out, info)
	}
	return out, nil
}

// SealIdleOlderThan seals every non-empty active segment whose age is at least maxAge.
func (s *Store) SealIdleOlderThan(maxAge time.Duration) (int, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.metaMu.Lock()
	if err := s.checkMutateMetaLocked(false); err != nil {
		s.metaMu.Unlock()
		return 0, err
	}
	s.metaMu.Unlock()

	now := s.clock.MonoNow()
	var toSeal []*activeSegment
	for _, as := range s.active {
		if as.recordCount > 0 && now-as.openedAt >= maxAge {
			toSeal = append(toSeal, as)
		}
	}
	sort.Slice(toSeal, func(i, j int) bool { return toSeal[i].segID < toSeal[j].segID })

	sealed := 0
	for _, as := range toSeal {
		if _, err := s.sealActiveWriteLocked(as); err != nil {
			return sealed, err
		}
		sealed++
	}
	return sealed, nil
}

// WALReclaimFloor returns the minimum unsynced WALSeq across all active
// segments, or 0 once every appended record has been durably synced or sealed.
func (s *Store) WALReclaimFloor() uint64 {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	var floor uint64
	for _, seg := range s.unsealedSegs {
		if seg.sealed || seg.deleting || seg.deleted {
			continue
		}
		if seg.openMinWALSeq > 0 && (floor == 0 || seg.openMinWALSeq < floor) {
			floor = seg.openMinWALSeq
		}
		for _, sp := range seg.unsyncedSpans {
			if sp.minWALSeq > 0 && (floor == 0 || sp.minWALSeq < floor) {
				floor = sp.minWALSeq
			}
		}
	}
	return floor
}

// WALReclaimLag returns currentWALSeq - WALReclaimFloor(), or 0 if no active
// segment pins the WAL floor or currentWALSeq <= floor.
func (s *Store) WALReclaimLag(currentWALSeq uint64) uint64 {
	floor := s.WALReclaimFloor()
	if floor == 0 || currentWALSeq <= floor {
		return 0
	}
	return currentWALSeq - floor
}

// ReadRecord reads and CRC-verifies a full record addressed by ref.
func (s *Store) ReadRecord(ctx context.Context, tenantID uint64, ref PayloadRef) (Record, error) {
	if ref.Length < RecordHeaderSize {
		return Record{}, fmt.Errorf("%w: invalid ref length %d", ErrCorruptRecord, ref.Length)
	}
	if uint64(ref.Offset) < HeaderSize {
		return Record{}, fmt.Errorf("%w: offset %d below header", ErrOffsetOutOfRange, ref.Offset)
	}

	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return Record{}, ErrClosed
	}
	if s.installing {
		s.metaMu.Unlock()
		return Record{}, ErrInstallInProgress
	}
	seg, ok := s.segments[ref.SegmentID]
	if !ok || seg.deleting || seg.deleted {
		s.metaMu.Unlock()
		return Record{}, fmt.Errorf("%w: segment %d", ErrSegmentNotFound, ref.SegmentID)
	}
	recEnd := uint64(ref.Offset) + uint64(ref.Length)
	if recEnd > seg.validEndOff {
		s.metaMu.Unlock()
		return Record{}, fmt.Errorf("%w: ref [%d,%d) exceeds validEndOff %d", ErrOffsetOutOfRange, ref.Offset, recEnd, seg.validEndOff)
	}
	seg.readPins++
	segName := seg.name
	sealed := seg.sealed
	flushedOff := seg.flushedOff
	gen := s.installGen
	s.metaMu.Unlock()

	defer s.releaseReadPinEntry(seg)

	counter := rangeReadCounter(ctx)
	var raw []byte
	var err error
	if sealed || recEnd <= flushedOff {
		raw, err = s.readDiskRange(ctx, counter, tenantID, segName, int64(ref.Offset), int(ref.Length), sealed, gen)
	} else {
		var wasSealed bool
		raw, wasSealed, err = s.readActiveRange(ctx, counter, tenantID, ref.SegmentID, segName, uint64(ref.Offset), uint64(ref.Length), gen)
		if wasSealed {
			sealed = true
		}
	}
	if err != nil {
		if !isNonFatalReadErr(err) {
			s.latchHalt(err)
		}
		return Record{}, err
	}

	rec, err := decodeAndVerifyRecord(raw, ref.SegmentID, ref.Offset)
	if err != nil {
		s.latchHalt(err)
		return Record{}, err
	}
	if rec.Ref.CRC32C != ref.CRC32C {
		crcErr := fmt.Errorf("%w: ref crc mismatch (ref=%#x rec=%#x)", ErrCorruptRecord, ref.CRC32C, rec.Ref.CRC32C)
		s.latchHalt(crcErr)
		return Record{}, crcErr
	}
	return rec, nil
}

// ReadPayload reads and CRC-verifies only the payload bytes addressed by ref.
func (s *Store) ReadPayload(ctx context.Context, tenantID uint64, ref PayloadRef) ([]byte, error) {
	rec, err := s.ReadRecord(ctx, tenantID, ref)
	if err != nil {
		return nil, err
	}
	return rec.Payload, nil
}

func isNonFatalReadErr(err error) bool {
	return errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, ErrClosed) ||
		errors.Is(err, ErrInstallInProgress) ||
		errors.Is(err, ErrSegmentNotFound) ||
		errors.Is(err, ErrOffsetOutOfRange) ||
		errors.Is(err, sys.ErrIOPoolClosed) ||
		errors.Is(err, ErrBufferTooLarge)
}

func (s *Store) readActiveRange(ctx context.Context, counter *ReadCounter, tenantID uint64, segID uint64, segName string, startOff, length uint64, expectedGen uint64) ([]byte, bool, error) {
	endOff := startOff + length

	s.writeMu.Lock()
	if s.writeInstallGen != expectedGen {
		s.writeMu.Unlock()
		return nil, false, ErrInstallInProgress
	}
	var as *activeSegment
	for _, cand := range s.active {
		if cand.segID == segID {
			as = cand
			break
		}
	}
	if as == nil {
		// Verify whether the segment was sealed concurrently vs store closed/installing.
		s.metaMu.Lock()
		closed := s.closed
		installing := s.installing || s.installGen != expectedGen
		seg := s.segments[segID]
		isSealed := seg != nil && !seg.deleting && !seg.deleted && seg.sealed
		s.metaMu.Unlock()
		s.writeMu.Unlock()

		if closed {
			return nil, false, ErrClosed
		}
		if installing {
			return nil, false, ErrInstallInProgress
		}
		if !isSealed {
			return nil, false, fmt.Errorf("%w: segment %d", ErrSegmentNotFound, segID)
		}
		data, err := s.readDiskRange(ctx, counter, tenantID, segName, int64(startOff), int(length), true, expectedGen)
		return data, true, err
	}
	if endOff > as.writeOff {
		s.writeMu.Unlock()
		return nil, false, ErrOffsetOutOfRange
	}
	if startOff >= as.bufBaseOff {
		out := make([]byte, length)
		copy(out, as.buf[startOff-as.bufBaseOff:endOff-as.bufBaseOff])
		s.writeMu.Unlock()
		return out, false, nil
	}
	if endOff <= as.bufBaseOff {
		s.writeMu.Unlock()
		data, err := s.readDiskRange(ctx, counter, tenantID, segName, int64(startOff), int(length), false, expectedGen)
		return data, false, err
	}
	// Record straddles disk [startOff, bufBaseOff) and active buffer [bufBaseOff, endOff).
	splitOff := as.bufBaseOff
	suffixLen := endOff - splitOff
	suffix := make([]byte, suffixLen)
	copy(suffix, as.buf[:suffixLen])
	s.writeMu.Unlock()

	prefix, err := s.readDiskRange(ctx, counter, tenantID, segName, int64(startOff), int(splitOff-startOff), false, expectedGen)
	if err != nil {
		return nil, false, err
	}
	out := make([]byte, length)
	copy(out, prefix)
	copy(out[len(prefix):], suffix)
	return out, false, nil
}

func (s *Store) readDiskRange(ctx context.Context, counter *ReadCounter, tenantID uint64, segName string, off int64, length int, adviseDontNeed bool, expectedGen uint64) ([]byte, error) {
	alignedOff := alignDownInt64(off, PageSize)
	alignedEnd := alignUpInt64(off+int64(length), PageSize)
	alignedLen := int(alignedEnd - alignedOff)

	chunkCap := poolMaxClass
	if s.readPool != nil {
		chunkCap = int(s.readPool.maxChunkLeaseBytes())
	}

	if alignedLen <= chunkCap {
		// Single-chunk fast path: acquire read buffer before registering on
		// ioWG so blocked pool waiters never stall BeginInstall or Close.
		var buf []byte
		if s.readPool != nil {
			lease, err := s.readPool.Acquire(ctx, tenantID, alignedLen)
			if err != nil {
				return nil, err
			}
			defer lease.Release()
			buf = lease.Bytes()
		} else {
			if ctx != nil {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			buf = make([]byte, alignedLen)
		}

		s.metaMu.Lock()
		if s.closed {
			s.metaMu.Unlock()
			return nil, ErrClosed
		}
		if s.installing || s.installGen != expectedGen {
			s.metaMu.Unlock()
			return nil, ErrInstallInProgress
		}
		s.ioWG.Add(1)
		s.metaMu.Unlock()
		defer s.ioWG.Done()

		fd, err := s.fdCache.acquire(segName)
		if err != nil {
			return nil, err
		}
		defer s.fdCache.release(fd)

		n, err := s.preadCounted(fd.file, buf, alignedOff, counter)
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		relStart := int(off - alignedOff)
		if n < relStart+length {
			return nil, fmt.Errorf("%w: short read (%d < %d)", ErrCorruptSegment, n, relStart+length)
		}
		if adviseDontNeed && !s.cfg.DisableAdvise {
			if adv, ok := fd.file.(sys.PageCacheAdviser); ok {
				_ = adv.AdviseDontNeed(alignedOff, int64(alignedLen))
			}
		}

		out := make([]byte, length)
		copy(out, buf[relStart:relStart+length])
		return out, nil
	}

	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	out := make([]byte, length)
	if err := s.readDiskRangeIntoSlice(ctx, counter, tenantID, segName, off, out, adviseDontNeed, expectedGen); err != nil {
		return nil, err
	}
	return out, nil
}

// readDiskRangeIntoSlice streams [off, off+len(dst)) from disk into dst using
// bounded page-aligned chunks of at most maxChunkLeaseBytes (holding at most
// one ReadBufferPool lease at a time, never stalling BeginInstall/Close).
func (s *Store) readDiskRangeIntoSlice(ctx context.Context, counter *ReadCounter, tenantID uint64, segName string, off int64, dst []byte, adviseDontNeed bool, expectedGen uint64) error {
	length := len(dst)
	if length == 0 {
		return nil
	}
	alignedOff := alignDownInt64(off, PageSize)
	alignedEnd := alignUpInt64(off+int64(length), PageSize)

	chunkCap := poolMaxClass
	if s.readPool != nil {
		chunkCap = int(s.readPool.maxChunkLeaseBytes())
	}
	assertInvariant(chunkCap >= PageSize && chunkCap%PageSize == 0, "readDiskRangeIntoSlice invalid chunkCap")

	var scratch []byte
	for chunkOff := alignedOff; chunkOff < alignedEnd; {
		step := int(min(int64(chunkCap), alignedEnd-chunkOff))
		err := func() error {
			var buf []byte
			if s.readPool != nil {
				lease, err := s.readPool.Acquire(ctx, tenantID, step)
				if err != nil {
					return err
				}
				defer lease.Release()
				buf = lease.Bytes()[:step]
			} else {
				if ctx != nil {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				if len(scratch) < step {
					scratch = make([]byte, step)
				}
				buf = scratch[:step]
			}

			s.metaMu.Lock()
			if s.closed {
				s.metaMu.Unlock()
				return ErrClosed
			}
			if s.installing || s.installGen != expectedGen {
				s.metaMu.Unlock()
				return ErrInstallInProgress
			}
			s.ioWG.Add(1)
			s.metaMu.Unlock()
			defer s.ioWG.Done()

			fd, err := s.fdCache.acquire(segName)
			if err != nil {
				return err
			}
			defer s.fdCache.release(fd)

			n, rerr := s.preadCounted(fd.file, buf, chunkOff, counter)
			if rerr != nil && !errors.Is(rerr, io.EOF) {
				return rerr
			}

			copyStart := max(chunkOff, off)
			copyEnd := min(chunkOff+int64(step), off+int64(length))
			relStart := int(copyStart - chunkOff)
			relEnd := int(copyEnd - chunkOff)
			if n < relEnd {
				return fmt.Errorf("%w: short read (%d < %d)", ErrCorruptSegment, n, relEnd)
			}
			if adviseDontNeed && !s.cfg.DisableAdvise {
				if adv, ok := fd.file.(sys.PageCacheAdviser); ok {
					_ = adv.AdviseDontNeed(chunkOff, int64(step))
				}
			}
			copy(dst[copyStart-off:copyEnd-off], buf[relStart:relEnd])
			return nil
		}()
		if err != nil {
			return err
		}
		chunkOff += int64(step)
	}
	return nil
}

// NextSegID returns the next segment ID that will be allocated.
func (s *Store) NextSegID() uint64 {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	return s.nextSegID
}

// AdvanceNextSegID raises the segment ID allocator monotonically to at least minID.
func (s *Store) AdvanceNextSegID(minID uint64) {
	if minID == 0 {
		return
	}
	s.metaMu.Lock()
	if minID > s.nextSegID {
		s.nextSegID = minID
	}
	s.metaMu.Unlock()
}

// VerifySegment performs a full-file header, footer, and FullFileCRC32C check
// on a sealed segment without halting the store on transient cancellation.
func (s *Store) VerifySegment(segID uint64) error {
	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return ErrClosed
	}
	if s.installing {
		s.metaMu.Unlock()
		return ErrInstallInProgress
	}
	seg, ok := s.segments[segID]
	if !ok || seg.deleting || seg.deleted {
		s.metaMu.Unlock()
		return fmt.Errorf("%w: segment %d", ErrSegmentNotFound, segID)
	}
	if !seg.sealed {
		s.metaMu.Unlock()
		return fmt.Errorf("%w: segment %d", ErrSegmentNotSealed, segID)
	}
	segName := seg.name
	seg.readPins++
	s.ioWG.Add(1)
	s.metaMu.Unlock()

	defer s.releaseReadPinEntry(seg)
	defer s.ioWG.Done()

	fd, err := s.fdCache.acquire(segName)
	if err != nil {
		return err
	}
	defer s.fdCache.release(fd)

	size, err := fd.file.Size()
	if err != nil {
		return err
	}
	if size < HeaderSize+FooterSize || size%PageSize != 0 {
		return fmt.Errorf("%w: invalid sealed file size %d", ErrCorruptSegment, size)
	}

	var hdrPage [HeaderSize]byte
	if n, rerr := s.preadAlignedFull(fd.file, hdrPage[:], 0); rerr != nil && !errors.Is(rerr, io.EOF) {
		return rerr
	} else if n != HeaderSize {
		return fmt.Errorf("%w: short header", ErrCorruptSegment)
	}
	hdr, err := decodeHeaderPage(hdrPage[:])
	if err != nil {
		return err
	}

	var ftrPage [FooterSize]byte
	footerOff := size - FooterSize
	if n, rerr := s.preadAlignedFull(fd.file, ftrPage[:], footerOff); rerr != nil && !errors.Is(rerr, io.EOF) {
		return rerr
	} else if n != FooterSize {
		return fmt.Errorf("%w: short footer", ErrCorruptSegment)
	}
	_, err = s.verifySealedFile(fd.file, segID, size, hdr, ftrPage[:])
	return err
}

// SegmentInfo returns metadata for segID if it exists and is not deleted.
func (s *Store) SegmentInfo(segID uint64) (SegmentInfo, bool) {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	seg, ok := s.segments[segID]
	if !ok || seg.deleting || seg.deleted {
		return SegmentInfo{}, false
	}
	return seg.toInfo(), true
}

// ListSegments returns metadata for all live segments sorted by SegmentID.
func (s *Store) ListSegments() []SegmentInfo {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	out := make([]SegmentInfo, 0, len(s.segments))
	for _, seg := range s.segments {
		if seg.deleting || seg.deleted {
			continue
		}
		out = append(out, seg.toInfo())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SegmentID < out[j].SegmentID })
	return out
}

func (s *Store) pwriteAligned(f sys.File, buf []byte, off int64) error {
	assertInvariant(off >= 0 && off%PageSize == 0, "pwriteAligned unaligned offset")
	assertInvariant(len(buf) > 0 && len(buf)%PageSize == 0, "pwriteAligned unaligned length")
	for written := 0; written < len(buf); {
		n, err := s.ioPool.Pwrite(f, buf[written:], off+int64(written))
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		written += n
	}
	return nil
}

func (s *Store) preadAligned(f sys.File, buf []byte, off int64) (int, error) {
	assertInvariant(off >= 0 && off%PageSize == 0, "preadAligned unaligned offset")
	assertInvariant(len(buf) > 0 && len(buf)%PageSize == 0, "preadAligned unaligned length")
	return s.ioPool.Pread(f, buf, off)
}

func (s *Store) preadAlignedFull(f sys.File, buf []byte, off int64) (int, error) {
	return s.preadCounted(f, buf, off, nil)
}

func (s *Store) preadCounted(f sys.File, buf []byte, off int64, counter *ReadCounter) (int, error) {
	assertInvariant(off >= 0 && off%PageSize == 0, "preadAlignedFull unaligned offset")
	assertInvariant(len(buf) > 0 && len(buf)%PageSize == 0, "preadAlignedFull unaligned length")
	total := 0
	for total < len(buf) {
		n, err := s.ioPool.Pread(f, buf[total:], off+int64(total))
		if n > 0 && counter != nil {
			counter.Calls.Add(1)
			counter.Bytes.Add(uint64(n))
		}
		if n > 0 {
			total += n
		}
		if err != nil {
			return total, err
		}
		if n == 0 || total%PageSize != 0 {
			return total, nil
		}
	}
	return total, nil
}
