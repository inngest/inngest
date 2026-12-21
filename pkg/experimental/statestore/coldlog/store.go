package coldlog

import (
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// Config configures a ColdLog Store instance.
type Config struct {
	FS                 sys.FileStore
	Clock              sys.Clock
	IOPool             *sys.IOPool
	IOPoolWorkers      int
	IOPoolSyncMode     bool
	ReadPool           *ReadBufferPool
	PartitionID        uint32
	Epoch              uint64
	SegmentTargetBytes uint64
	FlushThreshold     int
	MaxOpenFDs         int
	RecoveryWorkers    int
	DisableAdvise      bool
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

type segmentEntry struct {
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
	fileSize       uint64
	minWALSeq      uint64
	maxWALSeq      uint64
	fullFileCRC32C uint32
	sealed         bool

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
		Sealed:         e.sealed,
		EligibleGC:     e.liveRefEligible,
		ReadPins:       e.readPins,
		SnapPins:       e.snapPins,
		MovePins:       e.movePins,
		RelocPins:      e.relocPins,
	}
}

type activeSegment struct {
	segID       uint64
	name        string
	streamKind  StreamKind
	flags       uint16
	createdMS   int64
	epoch       uint64
	openedAt    time.Duration
	dirSynced   bool
	bufBaseOff  uint64
	buf         []byte
	writeOff    uint64
	flushedOff  uint64
	recordCount uint64
	minWALSeq   uint64
	maxWALSeq   uint64
	runningCRC  uint32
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
	importingSegs    map[uint64]struct{}
	nextSegID        uint64
	installGen       uint64
	closed           bool
	installing       bool
	needsInstallWipe bool
	haltedErr        error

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

	s := &Store{
		cfg:              cfg,
		fs:               cfg.FS,
		clock:            cfg.Clock,
		ioPool:           ioPool,
		ownPool:          ownPool,
		readPool:         cfg.ReadPool,
		fdCache:          newFDCache(cfg.FS, cfg.MaxOpenFDs),
		dirLock:          dirLock,
		active:           make(map[StreamKind]*activeSegment),
		writeInstallGen:  1,
		segments:         make(map[uint64]*segmentEntry),
		importingSegs:    make(map[uint64]struct{}),
		nextSegID:        1,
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
	dirtyDir := false

	for _, name := range names {
		if isTempFileName(name) {
			if rmErr := s.fs.Remove(name); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				return fmt.Errorf("coldlog: remove orphan temp %s: %w", name, rmErr)
			}
			dirtyDir = true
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

	unsealedByKind := make(map[StreamKind][]*recoveredSegment)
	for i := range results {
		res := &results[i]
		if res.remove {
			if rmErr := s.fs.Remove(segFiles[i].name); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				return fmt.Errorf("coldlog: remove empty segment %s: %w", segFiles[i].name, rmErr)
			}
			dirtyDir = true
			continue
		}
		s.segments[res.entry.segID] = res.entry
		if res.active != nil {
			unsealedByKind[res.active.streamKind] = append(unsealedByKind[res.active.streamKind], res)
		}
	}

	if dirtyDir {
		if err := s.ioPool.SyncDir(s.fs); err != nil {
			return fmt.Errorf("coldlog: sync dir after recovery cleanup: %w", err)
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

	s.nextSegID = maxSegID + 1
	if s.nextSegID == 0 {
		s.nextSegID = 1
	}
	return nil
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
			ftr, err := s.verifySealedFile(f, segID, size, hdr, ftrPage[:])
			if err == nil {
				entry := &segmentEntry{
					segID:          segID,
					name:           name,
					partitionID:    hdr.PartitionID,
					streamKind:     hdr.StreamKind,
					flags:          hdr.Flags,
					createdMS:      hdr.CreatedMS,
					epoch:          hdr.Epoch,
					recordCount:    ftr.RecordCount,
					validEndOff:    ftr.ValidEndOff,
					flushedOff:     ftr.ValidEndOff,
					fileSize:       uint64(size),
					minWALSeq:      ftr.MinWALSeq,
					maxWALSeq:      ftr.MaxWALSeq,
					fullFileCRC32C: ftr.FullFileCRC32C,
					sealed:         true,
				}
				return recoveredSegment{entry: entry}, nil
			}
			// If the footer itself decoded with valid magic, CRC32C, segment ID, and
			// ValidEndOff, the file is unambiguously a corrupted sealed segment.
			if decFtr, ftrErr := decodeFooterPage(ftrPage[:]); ftrErr == nil &&
				decFtr.SegmentID == segID &&
				decFtr.ValidEndOff >= HeaderSize &&
				decFtr.ValidEndOff <= footerOff &&
				alignUpU64(decFtr.ValidEndOff, PageSize) == footerOff {
				return recoveredSegment{}, err
			}
			// Otherwise, check whether a valid or torn unsealed record covers footerOff
			// (for example, arbitrary payload bytes matching "CFTR" at the page boundary).
			coversFooter, scanErr := s.unsealedRecordCoversOffset(f, segID, size, hdrPage[:], footerOff)
			if scanErr != nil {
				return recoveredSegment{}, scanErr
			}
			if !coversFooter {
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
	for pos+RecordHeaderSize <= uint64(len(live)) {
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

func (s *Store) verifySealedFile(f sys.File, segID uint64, fileSize int64, hdr segmentHeader, ftrPage []byte) (segmentFooter, error) {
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
	if ftr.ValidEndOff < HeaderSize || ftr.ValidEndOff > maxSegmentDataEnd || ftr.ValidEndOff > footerOff || alignUpU64(ftr.ValidEndOff, PageSize) != footerOff {
		return segmentFooter{}, fmt.Errorf("%w: footer validEndOff=%d inconsistent with footerOff=%d", ErrCorruptSegment, ftr.ValidEndOff, footerOff)
	}
	if hdr.SegmentID != segID {
		return segmentFooter{}, fmt.Errorf("%w: header segment id mismatch (want=%d got=%d)", ErrCorruptSegment, segID, hdr.SegmentID)
	}

	// Verify FullFileCRC32C over [0, footerOff) using 4 KiB-aligned reads.
	const chunkSize = 64 << 10
	buf := make([]byte, chunkSize)
	var crc uint32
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
		crc = crc32.Update(crc, crc32cTable, buf[:toRead])
		off += int64(toRead)
	}
	if crc != ftr.FullFileCRC32C {
		return segmentFooter{}, fmt.Errorf("%w: full-file crc mismatch (want=%#x got=%#x)", ErrCorruptSegment, ftr.FullFileCRC32C, crc)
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
		pos         uint64 = HeaderSize
		recordCount uint64
		minWALSeq   uint64
		maxWALSeq   uint64
	)

	for pos+RecordHeaderSize <= uint64(len(live)) {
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
		if _, err := decodeAndVerifyRecord(recBytes, segID, uint32(pos)); err != nil {
			break
		}
		recordCount++
		if rh.WALSeq > 0 {
			if minWALSeq == 0 || rh.WALSeq < minWALSeq {
				minWALSeq = rh.WALSeq
			}
			if rh.WALSeq > maxWALSeq {
				maxWALSeq = rh.WALSeq
			}
		}
		pos += uint64(rh.RecordLen)
	}

	if recordCount == 0 {
		return recoveredSegment{remove: true}, nil
	}

	validEndOff := pos
	alignedEnd := alignUpU64(validEndOff, PageSize)
	sectorBase := alignDownU64(validEndOff, PageSize)
	tailLen := int(validEndOff - sectorBase)

	needsCleanup := uint64(fileSize) != alignedEnd
	if !needsCleanup && tailLen > 0 {
		if !isAllZero(live[validEndOff:alignedEnd]) {
			needsCleanup = true
		}
	}

	if needsCleanup {
		if tailLen > 0 {
			var page [PageSize]byte
			copy(page[:tailLen], live[sectorBase:validEndOff])
			if err := s.pwriteAligned(f, page[:], int64(sectorBase)); err != nil {
				return recoveredSegment{}, err
			}
		}
		if uint64(fileSize) != alignedEnd {
			if err := s.ioPool.Truncate(f, int64(alignedEnd)); err != nil {
				return recoveredSegment{}, err
			}
		}
		if err := s.ioPool.Fdatasync(f); err != nil {
			return recoveredSegment{}, err
		}
	}

	runningCRC := crc32.Checksum(live[:sectorBase], crc32cTable)
	var tailBuf []byte
	if tailLen > 0 {
		tailBuf = make([]byte, tailLen, PageSize)
		copy(tailBuf, live[sectorBase:validEndOff])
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
		fileSize:    alignedEnd,
		minWALSeq:   minWALSeq,
		maxWALSeq:   maxWALSeq,
		sealed:      false,
	}
	act := &activeSegment{
		segID:       segID,
		name:        name,
		streamKind:  hdr.StreamKind,
		flags:       hdr.Flags,
		createdMS:   hdr.CreatedMS,
		epoch:       hdr.Epoch,
		openedAt:    s.clock.MonoNow(),
		dirSynced:   false,
		bufBaseOff:  sectorBase,
		buf:         tailBuf,
		writeOff:    validEndOff,
		flushedOff:  validEndOff,
		recordCount: recordCount,
		minWALSeq:   minWALSeq,
		maxWALSeq:   maxWALSeq,
		runningCRC:  runningCRC,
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
// it is sealed first and a new active segment is opened.
func (s *Store) Append(kind StreamKind, walSeq uint64, flags uint32, meta, payload []byte) (PayloadRef, error) {
	recLenU64 := uint64(RecordHeaderSize) + uint64(len(meta)) + uint64(len(payload))
	if HeaderSize+recLenU64 > maxSegmentDataEnd {
		return PayloadRef{}, ErrRecordTooLarge
	}
	recLen := uint32(recLenU64)

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.metaMu.Lock()
	if err := s.checkMutateMetaLocked(false); err != nil {
		s.metaMu.Unlock()
		return PayloadRef{}, err
	}
	s.metaMu.Unlock()

	as := s.active[kind]
	dataLimit := s.cfg.SegmentTargetBytes - FooterSize
	if as != nil && as.recordCount > 0 && as.writeOff+uint64(recLen) > dataLimit {
		if _, err := s.sealActiveWriteLocked(as); err != nil {
			return PayloadRef{}, err
		}
		as = nil
	}

	if as == nil {
		var err error
		as, err = s.createActiveWriteLocked(kind)
		if err != nil {
			return PayloadRef{}, err
		}
	}

	offset := uint32(as.writeOff)
	oldLen := len(as.buf)
	needLen := oldLen + int(recLen)
	if cap(as.buf) < alignUpInt(needLen, PageSize) {
		newCap := alignUpInt(max(needLen, cap(as.buf)*2), PageSize)
		next := make([]byte, needLen, newCap)
		copy(next, as.buf)
		as.buf = next
	} else {
		as.buf = as.buf[:needLen]
	}

	payloadCRC := encodeRecordInto(as.buf[oldLen:needLen], walSeq, flags, meta, payload)
	as.writeOff += uint64(recLen)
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
		return nil, s.latchHalt(err)
	}
	defer s.fdCache.release(fd)

	if err := s.pwriteAligned(fd.file, hdrPage[:], 0); err != nil {
		return nil, s.latchHalt(err)
	}
	// Make the header sector durable before writing any data sectors so a
	// concurrent SyncDir from another stream cannot expose an uninitialized
	// zero header with trailing data pages after a reordered/torn crash.
	if err := s.ioPool.Fdatasync(fd.file); err != nil {
		return nil, s.latchHalt(err)
	}

	as := &activeSegment{
		segID:      segID,
		name:       name,
		streamKind: kind,
		createdMS:  createdMS,
		epoch:      s.cfg.Epoch,
		openedAt:   openedAt,
		bufBaseOff: HeaderSize,
		buf:        make([]byte, 0, PageSize),
		writeOff:   HeaderSize,
		flushedOff: HeaderSize,
		runningCRC: crc32.Checksum(hdrPage[:], crc32cTable),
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
		fileSize:    HeaderSize,
	}

	s.metaMu.Lock()
	s.segments[segID] = entry
	s.metaMu.Unlock()
	s.active[kind] = as
	return as, nil
}

func (s *Store) flushActiveWriteLocked(as *activeSegment) error {
	if as == nil || as.writeOff == as.flushedOff {
		return nil
	}
	n := len(as.buf)
	if n == 0 {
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
		return s.latchHalt(err)
	}
	defer s.fdCache.release(fd)

	if err := s.pwriteAligned(fd.file, padded, int64(as.bufBaseOff)); err != nil {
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

func (s *Store) syncActiveWriteLocked(as *activeSegment) error {
	if as == nil {
		return nil
	}
	if err := s.flushActiveWriteLocked(as); err != nil {
		return err
	}
	fd, err := s.fdCache.acquire(as.name)
	if err != nil {
		return s.latchHalt(err)
	}
	defer s.fdCache.release(fd)

	if err := s.ioPool.Fdatasync(fd.file); err != nil {
		return s.latchHalt(err)
	}
	if !as.dirSynced {
		if err := s.ioPool.SyncDir(s.fs); err != nil {
			return s.latchHalt(err)
		}
		as.dirSynced = true
	}
	return nil
}

func (s *Store) sealActiveWriteLocked(as *activeSegment) (SegmentInfo, error) {
	if as == nil {
		return SegmentInfo{}, nil
	}
	if err := s.flushActiveWriteLocked(as); err != nil {
		return SegmentInfo{}, err
	}

	fd, err := s.fdCache.acquire(as.name)
	if err != nil {
		return SegmentInfo{}, s.latchHalt(err)
	}
	defer s.fdCache.release(fd)

	// Persist all data sectors before writing the footer sector so a power loss
	// mid-seal cannot leave a valid footer pointing at unwritten data pages.
	// In-place footer sealing relies on the 64-byte footer payload fitting
	// within a single 512-byte atomic disk sector so torn 4 KiB writes leave
	// either a complete footer or an all-zero sector.
	if err := s.ioPool.Fdatasync(fd.file); err != nil {
		return SegmentInfo{}, s.latchHalt(err)
	}

	footerOff := alignUpU64(as.writeOff, PageSize)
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
	assertInvariant(as.bufBaseOff+uint64(alignUpInt(len(as.buf), PageSize)) == footerOff, "seal footer offset mismatch")

	ftr := segmentFooter{
		Version:        FormatVersion,
		SegmentID:      as.segID,
		RecordCount:    as.recordCount,
		ValidEndOff:    as.writeOff,
		MinWALSeq:      as.minWALSeq,
		MaxWALSeq:      as.maxWALSeq,
		FullFileCRC32C: fullCRC,
	}
	ftrPage := encodeFooterPage(ftr)
	if err := s.pwriteAligned(fd.file, ftrPage[:], int64(footerOff)); err != nil {
		return SegmentInfo{}, s.latchHalt(err)
	}
	if err := s.ioPool.Fdatasync(fd.file); err != nil {
		return SegmentInfo{}, s.latchHalt(err)
	}
	if !as.dirSynced {
		if err := s.ioPool.SyncDir(s.fs); err != nil {
			return SegmentInfo{}, s.latchHalt(err)
		}
		as.dirSynced = true
	}

	finalSize := footerOff + FooterSize
	if !s.cfg.DisableAdvise {
		if adv, ok := fd.file.(sys.PageCacheAdviser); ok {
			_ = adv.AdviseDontNeed(0, int64(finalSize))
		}
	}

	delete(s.active, as.streamKind)

	s.metaMu.Lock()
	var info SegmentInfo
	if seg, ok := s.segments[as.segID]; ok {
		seg.validEndOff = as.writeOff
		seg.flushedOff = as.writeOff
		seg.fileSize = finalSize
		seg.recordCount = as.recordCount
		seg.minWALSeq = as.minWALSeq
		seg.maxWALSeq = as.maxWALSeq
		seg.fullFileCRC32C = fullCRC
		seg.sealed = true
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

// Sync flushes and Fdatasyncs the active segment for kind (plus SyncDir on
// first sync). Sync guarantees active-segment durability on disk, but does not
// release WALReclaimFloor; WAL floor release and crash durability independent
// of WAL replay are guaranteed upon Seal.
func (s *Store) Sync(kind StreamKind) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.metaMu.Lock()
	if err := s.checkMutateMetaLocked(false); err != nil {
		s.metaMu.Unlock()
		return err
	}
	s.metaMu.Unlock()
	return s.syncActiveWriteLocked(s.active[kind])
}

// SyncAll flushes and Fdatasyncs all active segments. SyncAll does not release
// WALReclaimFloor; call Seal or SealAll to seal segments and advance the floor.
func (s *Store) SyncAll() error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.metaMu.Lock()
	if err := s.checkMutateMetaLocked(false); err != nil {
		s.metaMu.Unlock()
		return err
	}
	s.metaMu.Unlock()

	for _, as := range s.active {
		if err := s.syncActiveWriteLocked(as); err != nil {
			return err
		}
	}
	return nil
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

// WALReclaimFloor returns the minimum WALSeq across all active (unsealed)
// segments, or 0 when every segment is sealed and durable.
func (s *Store) WALReclaimFloor() uint64 {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	var floor uint64
	for _, seg := range s.segments {
		if seg.sealed || seg.deleting || seg.deleted {
			continue
		}
		if seg.minWALSeq > 0 && (floor == 0 || seg.minWALSeq < floor) {
			floor = seg.minWALSeq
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

	var raw []byte
	var err error
	if sealed || recEnd <= flushedOff {
		raw, err = s.readDiskRange(ctx, tenantID, segName, int64(ref.Offset), int(ref.Length), sealed, gen)
	} else {
		var wasSealed bool
		raw, wasSealed, err = s.readActiveRange(ctx, tenantID, ref.SegmentID, segName, uint64(ref.Offset), uint64(ref.Length), gen)
		if wasSealed {
			sealed = true
		}
	}
	if err != nil {
		if sealed && !isNonFatalReadErr(err) {
			s.latchHalt(err)
		}
		return Record{}, err
	}

	rec, err := decodeAndVerifyRecord(raw, ref.SegmentID, ref.Offset)
	if err != nil {
		if sealed {
			s.latchHalt(err)
		}
		return Record{}, err
	}
	if rec.Ref.CRC32C != ref.CRC32C {
		crcErr := fmt.Errorf("%w: ref crc mismatch (ref=%#x rec=%#x)", ErrCorruptRecord, ref.CRC32C, rec.Ref.CRC32C)
		if sealed {
			s.latchHalt(crcErr)
		}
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
		errors.Is(err, sys.ErrIOPoolClosed) ||
		errors.Is(err, ErrBufferTooLarge)
}

func (s *Store) readActiveRange(ctx context.Context, tenantID uint64, segID uint64, segName string, startOff, length uint64, expectedGen uint64) ([]byte, bool, error) {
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
		data, err := s.readDiskRange(ctx, tenantID, segName, int64(startOff), int(length), true, expectedGen)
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
		data, err := s.readDiskRange(ctx, tenantID, segName, int64(startOff), int(length), false, expectedGen)
		return data, false, err
	}
	// Record straddles disk [startOff, bufBaseOff) and active buffer [bufBaseOff, endOff).
	splitOff := as.bufBaseOff
	suffixLen := endOff - splitOff
	suffix := make([]byte, suffixLen)
	copy(suffix, as.buf[:suffixLen])
	s.writeMu.Unlock()

	prefix, err := s.readDiskRange(ctx, tenantID, segName, int64(startOff), int(splitOff-startOff), false, expectedGen)
	if err != nil {
		return nil, false, err
	}
	out := make([]byte, length)
	copy(out, prefix)
	copy(out[len(prefix):], suffix)
	return out, false, nil
}

func (s *Store) readDiskRange(ctx context.Context, tenantID uint64, segName string, off int64, length int, adviseDontNeed bool, expectedGen uint64) ([]byte, error) {
	alignedOff := alignDownInt64(off, PageSize)
	alignedEnd := alignUpInt64(off+int64(length), PageSize)
	alignedLen := int(alignedEnd - alignedOff)

	// Acquire read buffer before registering on ioWG so blocked pool waiters
	// never stall BeginInstall or Close.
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

	n, err := s.preadAlignedFull(fd.file, buf, alignedOff)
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
	assertInvariant(off >= 0 && off%PageSize == 0, "preadAlignedFull unaligned offset")
	assertInvariant(len(buf) > 0 && len(buf)%PageSize == 0, "preadAlignedFull unaligned length")
	total := 0
	for total < len(buf) {
		n, err := s.ioPool.Pread(f, buf[total:], off+int64(total))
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
