package cold

import (
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/cespare/xxhash/v2"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/oklog/ulid/v2"
)

const (
	defaultMaxOpenHandles = 64

	// coldBatchWriteMaxBytes caps the contiguous 4 KiB-aligned staging buffer
	// used by WriteRunsBatch before triggering an early Pwrite + Fdatasync.
	coldBatchWriteMaxBytes = 1 << 20
)

// Option configures a cold Store.
type Option func(*storeConfig)

type storeConfig struct {
	clock                sys.Clock
	ioWorkers            int
	syncIO               bool
	syncIOSet            bool
	maxOpenHandles       int
	defragMaxBytesPerSec int64
}

// WithClock injects a sys.Clock (defaults to sys.NewRealClock()).
func WithClock(c sys.Clock) Option {
	return func(cfg *storeConfig) {
		if c != nil {
			cfg.clock = c
		}
	}
}

// WithIOWorkers configures the number of runtime.LockOSThread()-pinned I/O
// worker goroutines. Setting n <= 0 uses deterministic synchronous inline I/O.
func WithIOWorkers(n int) Option {
	return func(cfg *storeConfig) {
		cfg.ioWorkers = n
	}
}

// WithSyncIO forces deterministic inline I/O with zero background worker
// goroutines when enabled.
func WithSyncIO(enabled bool) Option {
	return func(cfg *storeConfig) {
		cfg.syncIO = enabled
		cfg.syncIOSet = true
	}
}

// WithMaxOpenHandles sets the maximum number of cached open block file handles.
func WithMaxOpenHandles(n int) Option {
	return func(cfg *storeConfig) {
		if n > 0 {
			cfg.maxOpenHandles = n
		}
	}
}

// WithDefragMaxBytesPerSec caps background defragmentation copy throughput in
// bytes per second by pacing between coalesced chunks. Setting bps <= 0
// disables pacing (default, unlimited).
func WithDefragMaxBytesPerSec(bps int64) Option {
	return func(cfg *storeConfig) {
		if bps > 0 {
			cfg.defragMaxBytesPerSec = bps
		} else {
			cfg.defragMaxBytesPerSec = 0
		}
	}
}

// StoreStats reports cold tier block conservation and I/O counters.
type StoreStats struct {
	AllocatedColdBlocks  int64
	AllocatedJumboBlocks int64
	FreeBlocks           int64
	DefraggedBlocks      int64
	BytesRead            int64
	BytesWritten         int64
	PreadCount           int64
	PwriteCount          int64
	OpenHandles          int
	ActiveBlockID        uint32
	ActiveBlockLiveBytes uint32
}

// RecoveredRun describes a live run recovered from cold block files.
type RecoveredRun struct {
	RunID      ulid.ULID
	Loc        ColdLoc
	Generation uint32
	IsManifest bool
}

// RecoveredState is returned by Store.Recover so the caller (e.g. Engine) can
// rebuild its in-memory RunIndex accurately after a restart or crash.
type RecoveredState struct {
	LiveRuns              map[ulid.ULID]RecoveredRun
	Tombstones            map[ulid.ULID]uint32
	TombstoneTargets      map[ulid.ULID][]BlockRef
	OrphanJumboReclaimed  int
	SealedBlocksScanned   int
	UnsealedBlocksScanned int
}

type cachedHandle struct {
	blockID  uint32
	file     sys.File
	inUse    int
	evicting bool
	lastSeq  uint64
}

type deltaBlockRef struct {
	BlockID    uint32
	BlockEpoch uint64
	PageOff    uint16
	PageCnt    uint16
}

type largeRunAccounting struct {
	RunID         ulid.ULID
	ManifestLoc   ColdLoc
	Generation    uint32
	JumboBlocks   []BlockRef
	DeltaRefs     []deltaBlockRef
	relocPeer     ColdLoc
	isRelocTarget bool
}

type pendingFreeJumbo struct {
	ref    BlockRef
	walLSN uint64
}

type blockSlot struct {
	BlockMeta
	readPins  atomic.Int32
	recycling bool
}

// runBlockSet stores the non-recycled standard BlockRefs holding any version
// of a run with zero inner heap allocation for single-block runs.
type runBlockSet struct {
	first BlockRef
	extra []BlockRef
}

func (set *runBlockSet) add(ref BlockRef) bool {
	if set.first == ref {
		return false
	}
	for _, r := range set.extra {
		if r == ref {
			return false
		}
	}
	set.extra = append(set.extra, ref)
	return true
}

func (set *runBlockSet) remove(ref BlockRef) bool {
	if set.first == ref {
		if len(set.extra) == 0 {
			set.first = BlockRef{}
			return true
		}
		last := len(set.extra) - 1
		set.first = set.extra[last]
		set.extra = set.extra[:last]
		if len(set.extra) == 0 {
			set.extra = nil
		}
		return false
	}
	for i, r := range set.extra {
		if r == ref {
			last := len(set.extra) - 1
			set.extra[i] = set.extra[last]
			set.extra = set.extra[:last]
			if len(set.extra) == 0 {
				set.extra = nil
			}
			return false
		}
	}
	return false
}

func (set runBlockSet) len() int {
	return 1 + len(set.extra)
}

type tombBlockGen struct {
	ref BlockRef
	gen uint32
}

// runTombSet stores per-block maximum tombstone generations for a run with zero
// inner heap allocation when tombstones for the run sit in a single block.
type runTombSet struct {
	first tombBlockGen
	extra []tombBlockGen
}

func (set *runTombSet) upsert(ref BlockRef, gen uint32) bool {
	if set.first.ref == ref {
		if gen > set.first.gen {
			set.first.gen = gen
		}
		return false
	}
	for i := range set.extra {
		if set.extra[i].ref == ref {
			if gen > set.extra[i].gen {
				set.extra[i].gen = gen
			}
			return false
		}
	}
	set.extra = append(set.extra, tombBlockGen{ref: ref, gen: gen})
	return true
}

func (set *runTombSet) remove(ref BlockRef) bool {
	if set.first.ref == ref {
		if len(set.extra) == 0 {
			set.first = tombBlockGen{}
			return true
		}
		last := len(set.extra) - 1
		set.first = set.extra[last]
		set.extra = set.extra[:last]
		if len(set.extra) == 0 {
			set.extra = nil
		}
		return false
	}
	for i := range set.extra {
		if set.extra[i].ref == ref {
			last := len(set.extra) - 1
			set.extra[i] = set.extra[last]
			set.extra = set.extra[:last]
			if len(set.extra) == 0 {
				set.extra = nil
			}
			return false
		}
	}
	return false
}

func (set runTombSet) maxGen() uint32 {
	m := set.first.gen
	for _, e := range set.extra {
		if e.gen > m {
			m = e.gen
		}
	}
	return m
}

// Store manages 4 MiB O_DIRECT-aligned cold write-blocks and Jumbo blocks over
// a sys.FileStore.
//
// Canonical lock order: closeMu -> opMu -> writeMu -> mu -> handleMu.
// Disk I/O (Pread, Pwrite, Fdatasync, Truncate, SyncDir) is NEVER performed
// while holding mu so readers, pins, and stats never stall behind writes or
// defragmentation fsyncs.
type Store struct {
	fs                   sys.FileStore
	clock                sys.Clock
	io                   *IOPool
	defragMaxBytesPerSec int64

	halted  atomic.Bool
	haltMu  sync.Mutex
	haltErr error

	closeMu   sync.Mutex
	opMu      sync.Mutex
	closing   bool
	closingCh chan struct{}
	opWG      sync.WaitGroup

	unpinMu      sync.Mutex
	unpinCond    *sync.Cond
	unpinWaiters atomic.Int32

	// writeMu serializes active-block mutations, block allocation/recycling,
	// and tombstone flushes while keeping mu unlocked across disk I/O.
	writeMu       sync.Mutex
	nextWriteSeq  uint64
	batchWriteBuf []byte

	mu                sync.RWMutex
	closed            bool
	blocks            map[uint32]*blockSlot
	largeRuns         map[ColdLoc]*largeRunAccounting
	freeBlocks        []uint32
	recycledMaxEpoch  map[uint32]uint64
	runBlocks         map[ulid.ULID]runBlockSet
	blockRuns         map[uint32][]ulid.ULID
	runTombBlocks     map[ulid.ULID]runTombSet
	blockTombRuns     map[uint32][]ulid.ULID
	nextBlockID       uint32
	activeBlockID     uint32
	activeCursor      uint16
	activeEntries     []FooterEntry
	activeMaxWriteSeq uint64
	pendingTombstones []TombstoneEntry
	pendingFreeJumbos []pendingFreeJumbo
	defraggedBlocks   int64

	handleMu       sync.Mutex
	handlesClosed  bool
	maxOpenHandles int
	handleSeq      uint64
	handles        map[uint32]*cachedHandle
}

// Open constructs a cold Store backed by fs. Call Recover() after Open if the
// directory may contain existing block files from a previous run.
func Open(fs sys.FileStore, opts ...Option) (*Store, error) {
	if fs == nil {
		return nil, errors.New("cold: nil FileStore")
	}
	cfg := storeConfig{
		clock:          sys.NewRealClock(),
		ioWorkers:      0,
		syncIO:         true,
		maxOpenHandles: defaultMaxOpenHandles,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	syncMode := cfg.syncIO
	if !cfg.syncIOSet && cfg.ioWorkers > 0 {
		syncMode = false
	}

	s := &Store{
		fs:                   fs,
		clock:                cfg.clock,
		io:                   NewIOPool(cfg.ioWorkers, syncMode),
		defragMaxBytesPerSec: cfg.defragMaxBytesPerSec,
		closingCh:            make(chan struct{}),
		blocks:               make(map[uint32]*blockSlot),
		largeRuns:            make(map[ColdLoc]*largeRunAccounting),
		recycledMaxEpoch:     make(map[uint32]uint64),
		runBlocks:            make(map[ulid.ULID]runBlockSet),
		blockRuns:            make(map[uint32][]ulid.ULID),
		runTombBlocks:        make(map[ulid.ULID]runTombSet),
		blockTombRuns:        make(map[uint32][]ulid.ULID),
		nextBlockID:          1,
		maxOpenHandles:       cfg.maxOpenHandles,
		handles:              make(map[uint32]*cachedHandle),
	}
	s.unpinCond = sync.NewCond(&s.unpinMu)
	return s, nil
}

func (s *Store) beginOp() error {
	s.opMu.Lock()
	if s.closing {
		s.opMu.Unlock()
		return ErrStoreClosed
	}
	s.opWG.Add(1)
	s.opMu.Unlock()
	return nil
}

func (s *Store) endOp() {
	s.opWG.Done()
}

// Close flushes pending tombstones (when not halted), waits for all active
// operations (including DefragOneBlock and I/O reads/writes) to finish, closes
// all cached open file handles, and stops any I/O worker goroutines. Close is
// safe to call concurrently and idempotent.
func (s *Store) Close() error {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()

	s.opMu.Lock()
	if s.closing {
		s.opMu.Unlock()
		return nil
	}
	s.closing = true
	close(s.closingCh)
	s.opMu.Unlock()

	// Drain all active top-level operations before flushing final tombstones
	// and closing file handles or the IOPool.
	s.opWG.Wait()

	var firstErr error
	s.writeMu.Lock()
	s.mu.RLock()
	needFlush := !s.closed && !s.halted.Load() && (len(s.pendingTombstones) > 0 || len(s.pendingFreeJumbos) > 0)
	s.mu.RUnlock()
	if needFlush {
		if _, err := s.flushTombstonesWriteLocked(); err != nil && !errors.Is(err, ErrStoreClosed) {
			firstErr = err
		}
	}
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.writeMu.Unlock()

	s.handleMu.Lock()
	s.handlesClosed = true
	for id, h := range s.handles {
		if err := h.file.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		delete(s.handles, id)
	}
	s.handleMu.Unlock()

	s.io.Close()
	return firstErr
}

// Halted reports whether the store latched ErrColdHalted after a sync failure.
func (s *Store) Halted() bool {
	return s.halted.Load()
}

// latchHalt records a fatal Fdatasync/SyncDir failure (Linux fsyncgate).
// Uses leaf haltMu so it is safe to invoke with or without s.mu held.
func (s *Store) latchHalt(err error) error {
	s.haltMu.Lock()
	if s.haltErr == nil {
		s.haltErr = err
	}
	s.halted.Store(true)
	s.haltMu.Unlock()
	return fmt.Errorf("%w: %v", ErrColdHalted, err)
}

func (s *Store) checkWritableLocked() error {
	if s.closed {
		return ErrStoreClosed
	}
	if s.halted.Load() {
		return ErrColdHalted
	}
	return nil
}

func (s *Store) checkWritable() error {
	s.mu.RLock()
	err := s.checkWritableLocked()
	s.mu.RUnlock()
	return err
}

func (s *Store) nowSec() uint32 {
	ms := s.clock.NowMS()
	if ms <= 0 {
		return 0
	}
	return uint32(ms / 1000)
}

func isNoSpaceErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no space") ||
		strings.Contains(msg, "disk full") ||
		strings.Contains(msg, "not enough space")
}

// pwriteFull writes all bytes of buf to f at off, latching ErrColdHalted on any
// non-ENOSPC / non-closed error or short write. Safe to call without s.mu.
func (s *Store) pwriteFull(f sys.File, buf []byte, off int64) error {
	n, err := s.io.Pwrite(f, buf, off)
	if err == nil && n != len(buf) {
		err = io.ErrShortWrite
	}
	if err != nil {
		if !isNoSpaceErr(err) && !errors.Is(err, ErrStoreClosed) {
			return s.latchHalt(err)
		}
		return err
	}
	return nil
}

func (s *Store) acquireHandle(blockID uint32) (*cachedHandle, error) {
	s.handleMu.Lock()
	defer s.handleMu.Unlock()

	if s.handlesClosed {
		return nil, ErrStoreClosed
	}

	if h, ok := s.handles[blockID]; ok && !h.evicting {
		h.inUse++
		s.handleSeq++
		h.lastSeq = s.handleSeq
		return h, nil
	}

	// Evict an idle LRU handle if at capacity.
	for len(s.handles) >= s.maxOpenHandles {
		var victim *cachedHandle
		for _, cand := range s.handles {
			if cand.inUse > 0 || cand.evicting {
				continue
			}
			if victim == nil || cand.lastSeq < victim.lastSeq {
				victim = cand
			}
		}
		if victim == nil {
			// All cached handles currently in use; temporarily allow exceeding soft cap.
			break
		}
		delete(s.handles, victim.blockID)
		_ = victim.file.Close()
	}

	f, err := s.fs.Open(blockFileName(blockID))
	if err != nil {
		return nil, err
	}
	s.handleSeq++
	h := &cachedHandle{
		blockID: blockID,
		file:    f,
		inUse:   1,
		lastSeq: s.handleSeq,
	}
	s.handles[blockID] = h
	return h, nil
}

func (s *Store) evictHandle(blockID uint32) {
	s.handleMu.Lock()
	defer s.handleMu.Unlock()
	if h, ok := s.handles[blockID]; ok {
		delete(s.handles, blockID)
		if h.inUse == 0 {
			_ = h.file.Close()
		} else {
			h.evicting = true
		}
	}
}

func (s *Store) releaseHandle(h *cachedHandle) {
	if h == nil {
		return
	}
	s.handleMu.Lock()
	defer s.handleMu.Unlock()
	if h.inUse > 0 {
		h.inUse--
	}
	if h.evicting && h.inUse == 0 {
		_ = h.file.Close()
	}
}

// PinBlock prevents blockID from being selected for defragmentation until
// UnpinBlock is called an equal number of times. Rejects BlockFree and
// BlockDefragging blocks.
func (s *Store) PinBlock(blockID uint32) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrStoreClosed
	}
	meta, ok := s.blocks[blockID]
	if !ok || meta.State == BlockFree || meta.recycling {
		return ErrInvalidColdLoc
	}
	if meta.State == BlockDefragging {
		return ErrBlockDefragging
	}
	meta.PinnedCount++
	return nil
}

// UnpinBlock decrements the pin count on blockID.
func (s *Store) UnpinBlock(blockID uint32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if meta, ok := s.blocks[blockID]; ok && meta.PinnedCount > 0 {
		meta.PinnedCount--
	}
}

// PinRunBlocks atomically validates and pins loc.BlockID() and, if loc is a
// Manifest, every DeltaSegment block referenced by that Manifest. If any block
// is BlockFree, BlockDefragging, or has a stale generation/epoch, no pins are
// acquired and an error wrapping ErrInvalidColdLoc is returned.
func (s *Store) PinRunBlocks(loc ColdLoc) ([]uint32, error) {
	if loc.IsZero() {
		return nil, ErrInvalidColdLoc
	}
	blockID, _, _, isManifest, blockGen := DecodeColdLoc(loc)

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, ErrStoreClosed
	}
	meta, ok := s.blocks[blockID]
	if !ok || meta.State == BlockFree || meta.recycling || epochToBlockGen(meta.BlockEpoch) != blockGen {
		return nil, ErrInvalidColdLoc
	}
	if meta.State == BlockDefragging {
		return nil, ErrBlockDefragging
	}

	ids := []uint32{blockID}
	seen := map[uint32]struct{}{blockID: {}}

	if isManifest {
		acct, aok := s.largeRuns[loc]
		if !aok {
			return nil, ErrInvalidColdLoc
		}
		for _, dr := range acct.DeltaRefs {
			dMeta, dok := s.blocks[dr.BlockID]
			if !dok || dMeta.State == BlockFree || dMeta.recycling || dMeta.BlockEpoch != dr.BlockEpoch {
				return nil, ErrInvalidColdLoc
			}
			if dMeta.State == BlockDefragging {
				return nil, ErrBlockDefragging
			}
			if _, dup := seen[dr.BlockID]; !dup {
				seen[dr.BlockID] = struct{}{}
				ids = append(ids, dr.BlockID)
			}
		}
	}

	for _, id := range ids {
		s.blocks[id].PinnedCount++
	}
	return ids, nil
}

// UnpinBlocks decrements the pin count on every block ID in ids.
func (s *Store) UnpinBlocks(ids []uint32) {
	if len(ids) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range ids {
		if meta, ok := s.blocks[id]; ok && meta.PinnedCount > 0 {
			meta.PinnedCount--
		}
	}
}

// BlockMetaCopy returns a snapshot of the BlockMeta for blockID, if present.
func (s *Store) BlockMetaCopy(blockID uint32) (BlockMeta, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	m, ok := s.blocks[blockID]
	if !ok {
		return BlockMeta{}, false
	}
	return m.BlockMeta, true
}

// pinBlockForRead validates blockID and blockGen under s.mu.RLock() and
// increments its transient read pin count so callers can safely drop s.mu
// before issuing Preads. Callers MUST call unpinBlockForRead(slot) before
// acquiring s.mu again.
func (s *Store) pinBlockForRead(blockID uint32, wantGen uint32) (*blockSlot, uint64, error) {
	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return nil, 0, ErrStoreClosed
	}
	slot, ok := s.blocks[blockID]
	if !ok || slot.State == BlockFree || slot.recycling || epochToBlockGen(slot.BlockEpoch) != wantGen {
		s.mu.RUnlock()
		return nil, 0, ErrInvalidColdLoc
	}
	epoch := slot.BlockEpoch
	slot.readPins.Add(1)
	s.mu.RUnlock()
	return slot, epoch, nil
}

func (s *Store) unpinBlockForRead(slot *blockSlot) {
	if slot == nil {
		return
	}
	if slot.readPins.Add(-1) == 0 && s.unpinWaiters.Load() > 0 {
		s.unpinMu.Lock()
		s.unpinCond.Broadcast()
		s.unpinMu.Unlock()
	}
}

func (s *Store) unpinBlocksForRead(slots []*blockSlot) {
	for _, slot := range slots {
		s.unpinBlockForRead(slot)
	}
}

// waitBlockReadUnpinned waits until all concurrent off-lock readers have
// finished Preading slot.
//
// Caller MUST NOT hold s.mu (to avoid stalling unrelated reads while waiting
// for a slow Pread). Caller MUST have already set slot.recycling = true under
// s.mu.Lock() and unlocked s.mu so no new readers can increment slot.readPins.
func (s *Store) waitBlockReadUnpinned(slot *blockSlot) {
	if slot.readPins.Load() == 0 {
		return
	}
	s.unpinWaiters.Add(1)
	defer s.unpinWaiters.Add(-1)
	s.unpinMu.Lock()
	for slot.readPins.Load() > 0 {
		s.unpinCond.Wait()
	}
	s.unpinMu.Unlock()
}

// Stats returns a snapshot of block accounting and I/O metrics.
func (s *Store) Stats() StoreStats {
	s.mu.RLock()
	var st StoreStats
	for _, m := range s.blocks {
		switch m.State {
		case BlockFree:
			st.FreeBlocks++
		case BlockJumbo:
			st.AllocatedJumboBlocks++
		case BlockSealed, BlockDefragging:
			st.AllocatedColdBlocks++
		case BlockActive:
			if m.LiveBytes > 0 {
				st.AllocatedColdBlocks++
			}
			st.ActiveBlockID = m.BlockID
			st.ActiveBlockLiveBytes = m.LiveBytes
		}
	}
	st.DefraggedBlocks = s.defraggedBlocks
	s.mu.RUnlock()

	s.handleMu.Lock()
	st.OpenHandles = len(s.handles)
	s.handleMu.Unlock()

	st.BytesRead = s.io.BytesRead()
	st.BytesWritten = s.io.BytesWritten()
	st.PreadCount = s.io.PreadCount()
	st.PwriteCount = s.io.PwriteCount()
	return st
}

// ResourceStats implements sys.ConservationReporter for quiescence checks.
func (s *Store) ResourceStats() sys.ResourceStats {
	st := s.Stats()
	return sys.ResourceStats{
		AllocatedColdBlocks:  st.AllocatedColdBlocks,
		AllocatedJumboBlocks: st.AllocatedJumboBlocks,
	}
}

// allocateBlockLocked reserves a blockID using FIFO reuse on freeBlocks so
// block epochs wear evenly across the pool. Caller must hold s.mu.Lock().
func (s *Store) allocateBlockLocked(state BlockState) (*blockSlot, error) {
	for len(s.freeBlocks) > 0 {
		id := s.freeBlocks[0]
		copy(s.freeBlocks, s.freeBlocks[1:])
		s.freeBlocks = s.freeBlocks[:len(s.freeBlocks)-1]
		meta, ok := s.blocks[id]
		if !ok || meta.State != BlockFree || meta.BlockEpoch >= MaxBlockGen {
			continue
		}
		meta.State = state
		meta.LiveBytes = 0
		meta.CreatedSec = s.nowSec()
		meta.PinnedCount = 0
		meta.OwnerRunID = ulid.ULID{}
		meta.OwnerGen = 0
		return meta, nil
	}
	if s.nextBlockID > MaxBlockID {
		return nil, ErrBlockLimitReached
	}
	id := s.nextBlockID
	s.nextBlockID++
	meta := &blockSlot{
		BlockMeta: BlockMeta{
			BlockID:    id,
			State:      state,
			BlockEpoch: 1,
			CreatedSec: s.nowSec(),
			DirSynced:  false,
		},
	}
	s.blocks[id] = meta
	return meta, nil
}

func (s *Store) retireBlockIO(blockID uint32) error {
	s.evictHandle(blockID)
	if err := s.fs.Remove(blockFileName(blockID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return s.latchHalt(err)
	}
	if err := s.io.SyncDir(s.fs); err != nil {
		return s.latchHalt(err)
	}
	return nil
}

func (s *Store) retireBlockCommitLocked(meta *blockSlot, oldEpoch uint64) {
	if prev := s.recycledMaxEpoch[meta.BlockID]; oldEpoch > prev {
		s.recycledMaxEpoch[meta.BlockID] = oldEpoch
	}
	s.pruneBlockRunsLocked(meta.BlockID, oldEpoch)
	s.pruneBlockTombstonesLocked(meta.BlockID, oldEpoch)
	delete(s.blocks, meta.BlockID)
}

// retireBlockLocked permanently retires a block whose BlockEpoch reached
// MaxBlockGen so its 23-bit BlockGen tag in ColdLoc can never wrap around.
// Used during Recover while holding writeMu + s.mu.Lock().
func (s *Store) retireBlockLocked(meta *blockSlot, oldEpoch uint64) error {
	if err := s.retireBlockIO(meta.BlockID); err != nil {
		return err
	}
	s.retireBlockCommitLocked(meta, oldEpoch)
	return nil
}

// returnUnusedBlockWriteLocked reverts an uncommitted allocation after a
// Pwrite/Fdatasync error. Preserves meta.DirSynced so a subsequent reuse still
// calls SyncDir if the file was never directory-synced.
// Caller must hold writeMu.Lock() and must NOT hold s.mu.
func (s *Store) returnUnusedBlockWriteLocked(meta *blockSlot) {
	if meta == nil {
		return
	}
	s.mu.Lock()
	oldEpoch := meta.BlockEpoch
	meta.State = BlockFree
	meta.LiveBytes = 0
	meta.OwnerRunID = ulid.ULID{}
	meta.OwnerGen = 0
	meta.BlockEpoch++
	if meta.BlockEpoch >= MaxBlockGen {
		meta.recycling = true
		blockID := meta.BlockID
		s.mu.Unlock()
		if err := s.retireBlockIO(blockID); err == nil {
			s.mu.Lock()
			s.retireBlockCommitLocked(meta, oldEpoch)
			s.mu.Unlock()
		} else {
			s.mu.Lock()
			meta.recycling = false
			s.mu.Unlock()
		}
		return
	}
	s.freeBlocks = append(s.freeBlocks, meta.BlockID)
	s.mu.Unlock()
}

// initStandardBlockWriteLocked allocates and initializes a fresh active
// standard write-block, performing all disk I/O off s.mu.
// Caller must hold writeMu.Lock() and must NOT hold s.mu.
func (s *Store) initStandardBlockWriteLocked() error {
	s.mu.Lock()
	meta, err := s.allocateBlockLocked(BlockActive)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	blockID := meta.BlockID
	blockEpoch := meta.BlockEpoch
	createdSec := meta.CreatedSec
	dirSynced := meta.DirSynced
	s.mu.Unlock()

	h, err := s.acquireHandle(blockID)
	if err != nil {
		s.returnUnusedBlockWriteLocked(meta)
		return err
	}
	defer s.releaseHandle(h)

	// Write Page 0 (BlockHeader) + zeroed Page 1 in a single 8 KiB aligned Pwrite
	// so a recycled block never exposes stale Page 1 bytes before its first record.
	initBuf := make([]byte, 2*PageSize)
	encodeBlockHeader(initBuf[:PageSize], BlockHeader{
		Version:    FormatVersion,
		Flags:      0,
		BlockID:    blockID,
		BlockEpoch: blockEpoch,
		CreatedSec: createdSec,
	})
	if err := s.pwriteFull(h.file, initBuf, 0); err != nil {
		s.returnUnusedBlockWriteLocked(meta)
		return err
	}
	if err := s.io.Fdatasync(h.file); err != nil {
		s.returnUnusedBlockWriteLocked(meta)
		return s.latchHalt(err)
	}
	if !dirSynced {
		if err := s.io.SyncDir(s.fs); err != nil {
			s.returnUnusedBlockWriteLocked(meta)
			return s.latchHalt(err)
		}
		dirSynced = true
	}

	s.mu.Lock()
	meta.DirSynced = dirSynced
	s.activeBlockID = blockID
	s.activeCursor = 1
	s.activeEntries = s.activeEntries[:0]
	s.activeMaxWriteSeq = 0
	s.mu.Unlock()
	return nil
}

// SealActiveBlock writes the variable-length trailing footer to the current
// active standard write-block, flips Page 0's FlagBlockSealed bit, and syncs.
func (s *Store) SealActiveBlock() error {
	return s.sealActiveBlockWithFence(0, false)
}

// SealActiveBlockUpTo flushes only pending tombstones whose WALlsn == 0 or
// WALlsn <= maxWALlsn (leaving any tombstones backed by unsynced WAL records
// buffered in memory) and then seals the active standard write-block.
func (s *Store) SealActiveBlockUpTo(maxWALlsn uint64) error {
	return s.sealActiveBlockWithFence(maxWALlsn, true)
}

func (s *Store) sealActiveBlockWithFence(maxWALlsn uint64, hasLimit bool) error {
	if err := s.beginOp(); err != nil {
		return err
	}
	defer s.endOp()

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := s.checkWritable(); err != nil {
		return err
	}
	if _, err := s.flushTombstonesUpToWriteLocked(maxWALlsn, hasLimit); err != nil {
		return err
	}
	return s.sealActiveBlockWriteLocked()
}

func (s *Store) sealBlockIO(
	blockID uint32,
	blockEpoch uint64,
	createdSec uint32,
	activeCursor uint16,
	entries []FooterEntry,
	maxWriteSeq uint64,
) error {
	h, err := s.acquireHandle(blockID)
	if err != nil {
		return err
	}
	defer s.releaseHandle(h)

	footerBuf, footerPages := encodeFooterPages(entries, blockEpoch, maxWriteSeq)
	footerStartPage := BlockPages - int(footerPages)
	if int(activeCursor) > footerStartPage {
		return ErrCorruptData
	}

	// Step 1: Write trailing footer pages and Fdatasync BEFORE flipping Sealed
	// in Page 0 so PowerLossReorderSubset can never observe Sealed=1 without a
	// durable footer.
	if err := s.pwriteFull(h.file, footerBuf, int64(footerStartPage)*PageSize); err != nil {
		return err
	}
	if err := s.io.Fdatasync(h.file); err != nil {
		return s.latchHalt(err)
	}

	// Step 2: Update Page 0 with FlagBlockSealed and Fdatasync + SyncDir.
	page0 := make([]byte, PageSize)
	encodeBlockHeader(page0, BlockHeader{
		Version:    FormatVersion,
		Flags:      FlagBlockSealed,
		BlockID:    blockID,
		BlockEpoch: blockEpoch,
		CreatedSec: createdSec,
	})
	if err := s.pwriteFull(h.file, page0, 0); err != nil {
		return err
	}
	if err := s.io.Fdatasync(h.file); err != nil {
		return s.latchHalt(err)
	}
	if err := s.io.SyncDir(s.fs); err != nil {
		return s.latchHalt(err)
	}
	return nil
}

// sealActiveBlockWriteLocked seals the current active block performing all
// disk I/O off s.mu. Caller must hold writeMu.Lock() and must NOT hold s.mu.
func (s *Store) sealActiveBlockWriteLocked() error {
	s.mu.Lock()
	if s.activeBlockID == 0 {
		s.mu.Unlock()
		return nil
	}
	meta := s.blocks[s.activeBlockID]
	if meta == nil || meta.State != BlockActive {
		s.activeBlockID = 0
		s.activeCursor = 0
		s.activeEntries = nil
		s.activeMaxWriteSeq = 0
		s.mu.Unlock()
		return nil
	}
	if len(s.activeEntries) == 0 {
		// Nothing written to active block yet; leave unsealed or recycle if needed.
		s.mu.Unlock()
		return nil
	}
	blockID := meta.BlockID
	blockEpoch := meta.BlockEpoch
	createdSec := meta.CreatedSec
	activeCursor := s.activeCursor
	entries := s.activeEntries
	maxWriteSeq := s.activeMaxWriteSeq
	s.mu.Unlock()

	if err := s.sealBlockIO(blockID, blockEpoch, createdSec, activeCursor, entries, maxWriteSeq); err != nil {
		return err
	}

	s.mu.Lock()
	meta.DirSynced = true
	meta.State = BlockSealed
	s.activeBlockID = 0
	s.activeCursor = 0
	s.activeEntries = nil
	s.activeMaxWriteSeq = 0
	s.mu.Unlock()
	return nil
}

// sealActiveBlockLocked is used exclusively during Recover while holding
// writeMu + s.mu.Lock().
func (s *Store) sealActiveBlockLocked() error {
	if s.activeBlockID == 0 {
		return nil
	}
	meta := s.blocks[s.activeBlockID]
	if meta == nil || meta.State != BlockActive {
		s.activeBlockID = 0
		s.activeCursor = 0
		s.activeEntries = nil
		s.activeMaxWriteSeq = 0
		return nil
	}
	if len(s.activeEntries) == 0 {
		return nil
	}
	if err := s.sealBlockIO(meta.BlockID, meta.BlockEpoch, meta.CreatedSec, s.activeCursor, s.activeEntries, s.activeMaxWriteSeq); err != nil {
		return err
	}
	meta.DirSynced = true
	meta.State = BlockSealed
	s.activeBlockID = 0
	s.activeCursor = 0
	s.activeEntries = nil
	s.activeMaxWriteSeq = 0
	return nil
}

type batchRecordSpec struct {
	recType        RecordType
	runID          ulid.ULID
	gen            uint32
	flags          uint8
	payload        []byte
	pageCnt        uint16
	countLiveBytes bool
}

type batchRecordResult struct {
	blockID    uint32
	blockEpoch uint64
	pageOff    uint16
	pageCnt    uint16
}

// appendStandardRecordWriteLocked writes one 4 KiB-aligned record into the
// active standard write-block (sealing & rolling if needed) with all disk I/O
// performed off s.mu. Caller must hold writeMu.Lock() and must NOT hold s.mu.
func (s *Store) appendStandardRecordWriteLocked(
	recType RecordType,
	runID ulid.ULID,
	gen uint32,
	flags uint8,
	payload []byte,
	countLiveBytes bool,
) (blockID uint32, blockEpoch uint64, pageOff, pageCnt uint16, err error) {
	pageCnt = pagesForBytes(RecordHeaderSize + len(payload))
	// Worst-case a single record must leave room for Page 0 + at least 1 footer page.
	if int(pageCnt) > BlockPages-2 {
		return 0, 0, 0, 0, ErrRunTooLarge
	}

	s.mu.RLock()
	needSeal := false
	if s.activeBlockID != 0 {
		neededFooterPages := footerPagesForEntries(len(s.activeEntries) + 1)
		footerCursor := BlockPages - int(neededFooterPages)
		if int(s.activeCursor)+int(pageCnt) > footerCursor {
			needSeal = true
		}
	}
	hasActive := s.activeBlockID != 0
	s.mu.RUnlock()

	if needSeal {
		if err := s.sealActiveBlockWriteLocked(); err != nil {
			return 0, 0, 0, 0, err
		}
		hasActive = false
	}
	if !hasActive {
		if err := s.initStandardBlockWriteLocked(); err != nil {
			return 0, 0, 0, 0, err
		}
	}

	s.mu.RLock()
	meta := s.blocks[s.activeBlockID]
	blockID = meta.BlockID
	blockEpoch = meta.BlockEpoch
	pageOff = s.activeCursor
	s.mu.RUnlock()

	s.nextWriteSeq++
	writeSeq := s.nextWriteSeq
	frame := encodeRecordFrame(RecordHeader{
		BlockEpoch: blockEpoch,
		RecordType: recType,
		Flags:      flags,
		RunID:      runID,
		Generation: gen,
		Reserved:   0, // single-record write
		WriteSeq:   writeSeq,
	}, payload)

	h, err := s.acquireHandle(blockID)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	defer s.releaseHandle(h)

	if err := s.pwriteFull(h.file, frame, int64(pageOff)*PageSize); err != nil {
		if !errors.Is(err, ErrStoreClosed) {
			// Best-effort cleanup so partial writes (e.g. ENOSPC) never leave
			// torn bytes sitting past activeCursor.
			_ = s.io.Truncate(h.file, int64(pageOff)*PageSize)
		}
		return 0, 0, 0, 0, err
	}
	if err := s.io.Fdatasync(h.file); err != nil {
		return 0, 0, 0, 0, s.latchHalt(err)
	}

	s.mu.Lock()
	s.activeCursor += pageCnt
	s.activeEntries = append(s.activeEntries, FooterEntry{
		RunID:      runID,
		PageOff:    pageOff,
		PageCnt:    pageCnt,
		RecordType: recType,
		Flags:      flags,
		Generation: gen,
	})
	if writeSeq > s.activeMaxWriteSeq {
		s.activeMaxWriteSeq = writeSeq
	}
	if countLiveBytes {
		meta.LiveBytes += uint32(pageCnt) * PageSize
	}
	if recType != RecTombstoneBatch {
		s.recordRunBlockLocked(runID, BlockRef{BlockID: blockID, BlockEpoch: blockEpoch})
	}
	s.mu.Unlock()
	return blockID, blockEpoch, pageOff, pageCnt, nil
}

// flushStandardBatchChunkWriteLocked writes a contiguous slice of records (that
// fit in the current active block) in a single coalesced Pwrite + single
// Fdatasync off s.mu, stamping RecordHeader.Reserved with (startPage<<16)|count
// so crash recovery distinguishes torn uncommitted batches from mid-block bit-rot.
// Caller must hold writeMu.Lock() and must NOT hold s.mu.
func (s *Store) flushStandardBatchChunkWriteLocked(
	specs []batchRecordSpec,
	onCommitLocked func(blockID uint32, blockEpoch uint64, results []batchRecordResult),
) ([]batchRecordResult, error) {
	if len(specs) == 0 {
		return nil, nil
	}

	s.mu.RLock()
	meta := s.blocks[s.activeBlockID]
	blockID := meta.BlockID
	blockEpoch := meta.BlockEpoch
	startPage := s.activeCursor
	s.mu.RUnlock()

	reserved := packBatchReserved(startPage, uint16(len(specs)))
	batchBuf := s.batchWriteBuf[:0]
	results := make([]batchRecordResult, len(specs))
	writeSeqs := make([]uint64, len(specs))
	curPage := startPage
	for i, sp := range specs {
		s.nextWriteSeq++
		ws := s.nextWriteSeq
		writeSeqs[i] = ws
		batchBuf = appendRecordFrame(batchBuf, RecordHeader{
			BlockEpoch: blockEpoch,
			RecordType: sp.recType,
			Flags:      sp.flags,
			RunID:      sp.runID,
			Generation: sp.gen,
			Reserved:   reserved,
			WriteSeq:   ws,
		}, sp.payload)
		results[i] = batchRecordResult{
			blockID:    blockID,
			blockEpoch: blockEpoch,
			pageOff:    curPage,
			pageCnt:    sp.pageCnt,
		}
		curPage += sp.pageCnt
	}
	if cap(batchBuf) > coldBatchWriteMaxBytes {
		s.batchWriteBuf = nil
	} else {
		s.batchWriteBuf = batchBuf[:0]
	}

	h, err := s.acquireHandle(blockID)
	if err != nil {
		return nil, err
	}
	defer s.releaseHandle(h)

	if err := s.pwriteFull(h.file, batchBuf, int64(startPage)*PageSize); err != nil {
		if !errors.Is(err, ErrStoreClosed) {
			// Best-effort cleanup so partial writes (e.g. ENOSPC) never leave
			// torn bytes sitting past activeCursor.
			_ = s.io.Truncate(h.file, int64(startPage)*PageSize)
		}
		return nil, err
	}
	if err := s.io.Fdatasync(h.file); err != nil {
		return nil, s.latchHalt(err)
	}

	s.mu.Lock()
	blockRef := BlockRef{BlockID: blockID, BlockEpoch: blockEpoch}
	for i, sp := range specs {
		res := results[i]
		s.activeEntries = append(s.activeEntries, FooterEntry{
			RunID:      sp.runID,
			PageOff:    res.pageOff,
			PageCnt:    res.pageCnt,
			RecordType: sp.recType,
			Flags:      sp.flags,
			Generation: sp.gen,
		})
		if writeSeqs[i] > s.activeMaxWriteSeq {
			s.activeMaxWriteSeq = writeSeqs[i]
		}
		if sp.countLiveBytes {
			meta.LiveBytes += uint32(res.pageCnt) * PageSize
		}
		if sp.recType != RecTombstoneBatch {
			s.recordRunBlockLocked(sp.runID, blockRef)
		}
	}
	s.activeCursor = curPage
	if onCommitLocked != nil {
		onCommitLocked(blockID, blockEpoch, results)
	}
	s.mu.Unlock()
	return results, nil
}

// writeJumboBlockWriteLocked allocates and persists a single 4 MiB Jumbo block
// holding payload (len <= JumboUsableBytes) starting at offset PageSize,
// performing all disk I/O off s.mu.
// Caller must hold writeMu.Lock() and must NOT hold s.mu.
func (s *Store) writeJumboBlockWriteLocked(
	runID ulid.ULID,
	gen uint32,
	spanSeq, spanCount uint16,
	payload []byte,
) (SegmentEntry, BlockRef, error) {
	if len(payload) > JumboUsableBytes {
		return SegmentEntry{}, BlockRef{}, ErrRunTooLarge
	}

	s.mu.Lock()
	meta, err := s.allocateBlockLocked(BlockJumbo)
	if err != nil {
		s.mu.Unlock()
		return SegmentEntry{}, BlockRef{}, err
	}
	meta.OwnerRunID = runID
	meta.OwnerGen = gen
	blockID := meta.BlockID
	blockEpoch := meta.BlockEpoch
	createdSec := meta.CreatedSec
	dirSynced := meta.DirSynced
	s.mu.Unlock()

	h, err := s.acquireHandle(blockID)
	if err != nil {
		s.returnUnusedBlockWriteLocked(meta)
		return SegmentEntry{}, BlockRef{}, err
	}
	defer s.releaseHandle(h)

	// Build 4 KiB-aligned buffer containing Page 0 + aligned payload.
	alignedPayloadLen := alignUpPage(len(payload))
	if len(payload) == 0 {
		alignedPayloadLen = 0
	}
	fullBuf := make([]byte, PageSize+alignedPayloadLen)
	encodeBlockHeader(fullBuf[:PageSize], BlockHeader{
		Version:       FormatVersion,
		Flags:         FlagBlockJumbo,
		BlockID:       blockID,
		BlockEpoch:    blockEpoch,
		CreatedSec:    createdSec,
		RunID:         runID,
		Generation:    gen,
		StepSpanSeq:   spanSeq,
		StepSpanCount: spanCount,
		PayloadLen:    uint32(len(payload)),
		PayloadCRC32C: crc32c(payload),
	})
	copy(fullBuf[PageSize:], payload)

	if err := s.pwriteFull(h.file, fullBuf, 0); err != nil {
		s.returnUnusedBlockWriteLocked(meta)
		return SegmentEntry{}, BlockRef{}, err
	}
	if err := s.io.Fdatasync(h.file); err != nil {
		s.returnUnusedBlockWriteLocked(meta)
		return SegmentEntry{}, BlockRef{}, s.latchHalt(err)
	}
	if !dirSynced {
		if err := s.io.SyncDir(s.fs); err != nil {
			s.returnUnusedBlockWriteLocked(meta)
			return SegmentEntry{}, BlockRef{}, s.latchHalt(err)
		}
		dirSynced = true
	}

	s.mu.Lock()
	meta.DirSynced = dirSynced
	meta.LiveBytes = uint32(PageSize + alignedPayloadLen)
	s.mu.Unlock()

	flags := SegFlagJumbo
	if spanSeq > 0 {
		flags |= SegFlagSpanCont
	}
	seg := SegmentEntry{
		BlockID:    blockID,
		PageOff:    1,
		PageCnt:    uint16(alignedPayloadLen / PageSize),
		Flags:      flags,
		BlockEpoch: blockEpoch,
	}
	ref := BlockRef{BlockID: blockID, BlockEpoch: blockEpoch}
	return seg, ref, nil
}

// recycleBlockIO persists the incremented BlockFree Page 0 header BEFORE
// shrinking the file to PageSize, ordering:
//  1. Pwrite(page0, 0)
//  2. Fdatasync()  -- Page 0 (Flags=0, BlockEpoch=newEpoch) durable first
//  3. Truncate(PageSize)
//  4. Fdatasync()  -- shrunk length durable
//
// This prevents PowerLossReorderSubset from persisting Truncate(PageSize)
// while Page 0 still carries FlagBlockSealed or FlagBlockJumbo.
func (s *Store) recycleBlockIO(blockID uint32, newEpoch uint64) error {
	h, err := s.acquireHandle(blockID)
	if err != nil {
		return err
	}
	defer s.releaseHandle(h)

	page0 := make([]byte, PageSize)
	encodeBlockHeader(page0, BlockHeader{
		Version:    FormatVersion,
		Flags:      0,
		BlockID:    blockID,
		BlockEpoch: newEpoch,
		CreatedSec: 0,
	})
	if err := s.pwriteFull(h.file, page0, 0); err != nil {
		return err
	}
	if err := s.io.Fdatasync(h.file); err != nil {
		return s.latchHalt(err)
	}
	if err := s.io.Truncate(h.file, PageSize); err != nil {
		return s.latchHalt(err)
	}
	if err := s.io.Fdatasync(h.file); err != nil {
		return s.latchHalt(err)
	}
	return nil
}

// freeJumboBlockWriteLocked recycles a Jumbo block back to BlockFree (or
// retires it at MaxBlockGen), waiting for concurrent off-lock readers to unpin
// it OFF s.mu and performing all disk I/O off s.mu.
// Caller must hold writeMu.Lock() and must NOT hold s.mu.
func (s *Store) freeJumboBlockWriteLocked(ref BlockRef) error {
	s.mu.Lock()
	meta, ok := s.blocks[ref.BlockID]
	if !ok || meta.State != BlockJumbo || meta.BlockEpoch != ref.BlockEpoch {
		s.mu.Unlock()
		return nil
	}
	meta.recycling = true
	s.mu.Unlock()

	s.waitBlockReadUnpinned(meta)

	_, err := s.recycleBlockAlreadyPinnedWriteLocked(meta)
	return err
}

// recycleBlockAlreadyPinnedWriteLocked completes recycling a block that has
// already had meta.recycling = true set under s.mu and readPins drained to 0
// off s.mu.
// Caller must hold writeMu.Lock() and must NOT hold s.mu.
func (s *Store) recycleBlockAlreadyPinnedWriteLocked(meta *blockSlot) (uint64, error) {
	s.mu.RLock()
	blockID := meta.BlockID
	oldEpoch := meta.BlockEpoch
	s.mu.RUnlock()
	newEpoch := oldEpoch + 1

	if err := s.recycleBlockIO(blockID, newEpoch); err != nil {
		s.mu.Lock()
		meta.recycling = false
		s.mu.Unlock()
		return 0, err
	}

	if newEpoch >= MaxBlockGen {
		if err := s.retireBlockIO(blockID); err != nil {
			s.mu.Lock()
			meta.recycling = false
			s.mu.Unlock()
			return 0, err
		}
		s.mu.Lock()
		meta.recycling = false
		s.retireBlockCommitLocked(meta, oldEpoch)
		s.mu.Unlock()
		return newEpoch, nil
	}

	s.mu.Lock()
	if prev := s.recycledMaxEpoch[blockID]; oldEpoch > prev {
		s.recycledMaxEpoch[blockID] = oldEpoch
	}
	s.pruneBlockRunsLocked(blockID, oldEpoch)
	s.pruneBlockTombstonesLocked(blockID, oldEpoch)
	meta.BlockEpoch = newEpoch
	meta.State = BlockFree
	meta.LiveBytes = 0
	meta.CreatedSec = 0
	meta.PinnedCount = 0
	meta.OwnerRunID = ulid.ULID{}
	meta.OwnerGen = 0
	meta.recycling = false
	s.freeBlocks = append(s.freeBlocks, blockID)
	s.mu.Unlock()
	return newEpoch, nil
}

// recycleBlockLocked is used exclusively during Recover while holding
// writeMu + s.mu.Lock().
func (s *Store) recycleBlockLocked(meta *blockSlot) (uint64, error) {
	oldEpoch := meta.BlockEpoch
	newEpoch := oldEpoch + 1

	if err := s.recycleBlockIO(meta.BlockID, newEpoch); err != nil {
		return 0, err
	}

	if prev := s.recycledMaxEpoch[meta.BlockID]; oldEpoch > prev {
		s.recycledMaxEpoch[meta.BlockID] = oldEpoch
	}
	s.pruneBlockRunsLocked(meta.BlockID, oldEpoch)
	s.pruneBlockTombstonesLocked(meta.BlockID, oldEpoch)

	if newEpoch >= MaxBlockGen {
		if err := s.retireBlockLocked(meta, oldEpoch); err != nil {
			return 0, err
		}
		return newEpoch, nil
	}

	meta.BlockEpoch = newEpoch
	meta.State = BlockFree
	meta.LiveBytes = 0
	meta.CreatedSec = 0
	meta.PinnedCount = 0
	meta.OwnerRunID = ulid.ULID{}
	meta.OwnerGen = 0
	s.freeBlocks = append(s.freeBlocks, meta.BlockID)
	return newEpoch, nil
}

func (s *Store) hasOtherRunBlocksLocked(excludeID uint32) bool {
	for id, m := range s.blocks {
		if id == excludeID {
			continue
		}
		switch m.State {
		case BlockSealed, BlockDefragging:
			return true
		case BlockActive:
			for _, e := range s.activeEntries {
				if e.RecordType != RecTombstoneBatch {
					return true
				}
			}
		}
	}
	return false
}

func (s *Store) lookupLargeRunByDeltaLocked(runID ulid.ULID, blockID uint32, blockEpoch uint64, pageOff uint16) (ColdLoc, uint32, bool) {
	var bestLoc ColdLoc
	var bestGen uint32
	var found bool
	for loc, acct := range s.largeRuns {
		if acct.RunID != runID {
			continue
		}
		for _, dr := range acct.DeltaRefs {
			if dr.BlockID == blockID && dr.BlockEpoch == blockEpoch && dr.PageOff == pageOff {
				if !found || acct.Generation > bestGen {
					bestLoc = loc
					bestGen = acct.Generation
					found = true
				}
				break
			}
		}
	}
	return bestLoc, bestGen, found
}

func (s *Store) isJumboReferencedElsewhereLocked(ref BlockRef, excludeLoc ColdLoc) bool {
	var peer ColdLoc
	if acct, ok := s.largeRuns[excludeLoc]; ok {
		peer = acct.relocPeer
	}
	for loc, acct := range s.largeRuns {
		if loc == excludeLoc || (peer != 0 && loc == peer) {
			continue
		}
		for _, jb := range acct.JumboBlocks {
			if jb == ref {
				return true
			}
		}
	}
	return false
}

func (s *Store) isJumboReferencedAnyLocked(ref BlockRef) bool {
	for _, acct := range s.largeRuns {
		for _, jb := range acct.JumboBlocks {
			if jb == ref {
				return true
			}
		}
	}
	return false
}

func (s *Store) isDeltaReferencedAnyLocked(dr deltaBlockRef) bool {
	for _, acct := range s.largeRuns {
		for _, other := range acct.DeltaRefs {
			if other.BlockID == dr.BlockID && other.BlockEpoch == dr.BlockEpoch && other.PageOff == dr.PageOff {
				return true
			}
		}
	}
	return false
}

func (s *Store) isDeltaReferencedElsewhereLocked(dr deltaBlockRef, excludeLoc ColdLoc) bool {
	var peer ColdLoc
	if acct, ok := s.largeRuns[excludeLoc]; ok {
		peer = acct.relocPeer
	}
	for loc, acct := range s.largeRuns {
		if loc == excludeLoc || (peer != 0 && loc == peer) {
			continue
		}
		for _, other := range acct.DeltaRefs {
			if other.BlockID == dr.BlockID && other.BlockEpoch == dr.BlockEpoch && other.PageOff == dr.PageOff {
				return true
			}
		}
	}
	return false
}

func (s *Store) decLiveBytesLocked(blockID uint32, blockGen uint32, pageCnt uint16) {
	meta, ok := s.blocks[blockID]
	if !ok || epochToBlockGen(meta.BlockEpoch) != blockGen {
		return
	}
	delta := uint32(pageCnt) * PageSize
	if delta >= meta.LiveBytes {
		meta.LiveBytes = 0
	} else {
		meta.LiveBytes -= delta
	}
}

func (s *Store) decLiveBytesByEpochLocked(blockID uint32, blockEpoch uint64, pageCnt uint16) {
	meta, ok := s.blocks[blockID]
	if !ok || meta.BlockEpoch != blockEpoch {
		return
	}
	delta := uint32(pageCnt) * PageSize
	if delta >= meta.LiveBytes {
		meta.LiveBytes = 0
	} else {
		meta.LiveBytes -= delta
	}
}

// WriteRun persists data into the cold tier using Layout 1 (RecNormalRun) when
// total size <= 256 KiB and no single step exceeds 256 KiB, or Layout 2
// (RecManifest + Jumbo blocks, supporting multi-block spanned steps up to
// MaxStepBytes = 16 MiB) otherwise.
func (s *Store) WriteRun(data *ColdRunData) (ColdLoc, error) {
	if err := s.beginOp(); err != nil {
		return 0, err
	}
	defer s.endOp()

	if data == nil {
		return 0, ErrCorruptData
	}
	useNormal, err := shouldUseNormalRun(data)
	if err != nil {
		return 0, err
	}

	var payload []byte
	if useNormal {
		payload, err = encodeNormalRunPayload(data)
		if err != nil {
			return 0, err
		}
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := s.checkWritable(); err != nil {
		return 0, err
	}

	if useNormal {
		blockID, blockEpoch, pageOff, pageCnt, err := s.appendStandardRecordWriteLocked(
			RecNormalRun, data.RunID, data.Generation, 0, payload, true,
		)
		if err != nil {
			return 0, err
		}
		return EncodeColdLoc(blockID, pageOff, pageCnt, false, epochToBlockGen(blockEpoch)), nil
	}

	return s.writeManifestRunWriteLocked(data)
}

// WriteRunsBatch persists multiple cold runs using coalesced 4 KiB-aligned
// writes and a single Fdatasync per contiguous batch (up to 1 MiB or active
// block capacity, flushing early when either limit is reached).
//
// Large runs (Manifest + Jumbo blocks) flush any pending normal-run batch first
// and write their Jumbo/Manifest records cleanly. On a mid-batch error, every
// non-zero entry in the returned locs slice is guaranteed Fdatasync-durable on
// disk while zero entries were not committed.
func (s *Store) WriteRunsBatch(runs []*ColdRunData) ([]ColdLoc, error) {
	if len(runs) == 0 {
		return nil, nil
	}
	if err := s.beginOp(); err != nil {
		return nil, err
	}
	defer s.endOp()

	locs := make([]ColdLoc, len(runs))

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := s.checkWritable(); err != nil {
		return locs, err
	}

	var (
		stagedSpecs []batchRecordSpec
		stagedIdxs  []int
		batchBytes  int
		batchPages  uint16
	)

	flushStaged := func() error {
		if len(stagedSpecs) == 0 {
			return nil
		}
		results, err := s.flushStandardBatchChunkWriteLocked(stagedSpecs, nil)
		if err != nil {
			return err
		}
		for i, res := range results {
			locs[stagedIdxs[i]] = EncodeColdLoc(res.blockID, res.pageOff, res.pageCnt, false, epochToBlockGen(res.blockEpoch))
		}
		stagedSpecs = stagedSpecs[:0]
		stagedIdxs = stagedIdxs[:0]
		batchBytes = 0
		batchPages = 0
		return nil
	}

	for i, data := range runs {
		if data == nil {
			if err := flushStaged(); err != nil {
				return locs, err
			}
			return locs, ErrCorruptData
		}
		useNormal, err := shouldUseNormalRun(data)
		if err != nil {
			_ = flushStaged()
			return locs, err
		}
		if !useNormal {
			if err := flushStaged(); err != nil {
				return locs, err
			}
			loc, err := s.writeManifestRunWriteLocked(data)
			if err != nil {
				return locs, err
			}
			locs[i] = loc
			continue
		}

		payload, err := encodeNormalRunPayload(data)
		if err != nil {
			_ = flushStaged()
			return locs, err
		}
		pageCnt := pagesForBytes(RecordHeaderSize + len(payload))
		if int(pageCnt) > BlockPages-2 {
			_ = flushStaged()
			return locs, ErrRunTooLarge
		}
		frameBytes := int(pageCnt) * PageSize

		// Early-flush staged batch if appending this run exceeds our bounded
		// 1 MiB write buffer cap.
		if len(stagedSpecs) > 0 && batchBytes+frameBytes > coldBatchWriteMaxBytes {
			if err := flushStaged(); err != nil {
				return locs, err
			}
		}

		// Seal and roll active block if this run + footer growth won't fit.
		s.mu.RLock()
		activeID := s.activeBlockID
		activeCursor := s.activeCursor
		activeEntryCnt := len(s.activeEntries)
		s.mu.RUnlock()

		if activeID != 0 {
			neededFooterPages := footerPagesForEntries(activeEntryCnt + len(stagedSpecs) + 1)
			footerCursor := BlockPages - int(neededFooterPages)
			if int(activeCursor)+int(batchPages)+int(pageCnt) > footerCursor {
				if err := flushStaged(); err != nil {
					return locs, err
				}
				if err := s.sealActiveBlockWriteLocked(); err != nil {
					return locs, err
				}
				activeID = 0
			}
		}
		if activeID == 0 {
			if err := s.initStandardBlockWriteLocked(); err != nil {
				return locs, err
			}
		}

		stagedSpecs = append(stagedSpecs, batchRecordSpec{
			recType:        RecNormalRun,
			runID:          data.RunID,
			gen:            data.Generation,
			payload:        payload,
			pageCnt:        pageCnt,
			countLiveBytes: true,
		})
		stagedIdxs = append(stagedIdxs, i)
		batchBytes += frameBytes
		batchPages += pageCnt
	}

	err := flushStaged()
	return locs, err
}

func (s *Store) writeManifestRunWriteLocked(data *ColdRunData) (ColdLoc, error) {
	var (
		segments     []SegmentEntry
		jumboRefs    []BlockRef
		stepDir      = make([]StepDirEntry, 0, len(data.Steps))
		eventsSegIdx = EventsInlineSegIdx
		eventsOff    uint32
		eventsLen    = uint32(len(data.EventsBytes))
		eventsCRC    = crc32c(data.EventsBytes)
		inlineEvents []byte
	)

	// Cleanup helper if a Pwrite fails (e.g. ENOSPC) before Manifest commits.
	rollbackJumbos := func() {
		if s.halted.Load() {
			return
		}
		for _, ref := range jumboRefs {
			_ = s.freeJumboBlockWriteLocked(ref)
		}
	}

	// Write large Events into dedicated Jumbo segment(s) if > InlineEventsThreshold.
	if len(data.EventsBytes) > InlineEventsThreshold {
		firstIdx := len(segments)
		spanCount := (len(data.EventsBytes) + JumboUsableBytes - 1) / JumboUsableBytes
		if firstIdx+spanCount > MaxSegmentsPerManifest {
			return 0, ErrRunTooLarge
		}
		for k := 0; k < spanCount; k++ {
			start := k * JumboUsableBytes
			end := start + JumboUsableBytes
			if end > len(data.EventsBytes) {
				end = len(data.EventsBytes)
			}
			seg, ref, err := s.writeJumboBlockWriteLocked(data.RunID, data.Generation, uint16(k), uint16(spanCount), data.EventsBytes[start:end])
			if err != nil {
				rollbackJumbos()
				return 0, err
			}
			segments = append(segments, seg)
			jumboRefs = append(jumboRefs, ref)
		}
		eventsSegIdx = uint8(firstIdx)
		eventsOff = 0
	} else {
		inlineEvents = data.EventsBytes
	}

	// Pack steps into Jumbo blocks (spanned across consecutive Jumbo blocks if > JumboUsableBytes).
	var curBuf []byte
	flushCurBuf := func() error {
		if len(curBuf) == 0 {
			return nil
		}
		if len(segments) >= MaxSegmentsPerManifest {
			return ErrRunTooLarge
		}
		seg, ref, err := s.writeJumboBlockWriteLocked(data.RunID, data.Generation, 0, 1, curBuf)
		if err != nil {
			return err
		}
		segments = append(segments, seg)
		jumboRefs = append(jumboRefs, ref)
		curBuf = curBuf[:0]
		return nil
	}

	for _, st := range data.Steps {
		frame, err := encodeStepFrame(st)
		if err != nil {
			rollbackJumbos()
			return 0, err
		}
		if len(frame) > JumboUsableBytes {
			// Spanned step across consecutive 4 MiB Jumbo blocks (up to 5 for 16 MiB).
			if err := flushCurBuf(); err != nil {
				rollbackJumbos()
				return 0, err
			}
			firstSegIdx := len(segments)
			spanCount := (len(frame) + JumboUsableBytes - 1) / JumboUsableBytes
			if firstSegIdx+spanCount > MaxSegmentsPerManifest {
				rollbackJumbos()
				return 0, ErrRunTooLarge
			}
			for k := 0; k < spanCount; k++ {
				start := k * JumboUsableBytes
				end := start + JumboUsableBytes
				if end > len(frame) {
					end = len(frame)
				}
				seg, ref, err := s.writeJumboBlockWriteLocked(data.RunID, data.Generation, uint16(k), uint16(spanCount), frame[start:end])
				if err != nil {
					rollbackJumbos()
					return 0, err
				}
				segments = append(segments, seg)
				jumboRefs = append(jumboRefs, ref)
			}
			stepDir = append(stepDir, StepDirEntry{
				StepIDHash:  xxhash.Sum64String(st.ID),
				SegIdx:      uint8(firstSegIdx),
				OffsetInSeg: 0,
				Len:         uint32(len(frame)),
				CRC32C:      crc32c(frame),
				StackIndex:  st.StackIndex,
				Flags:       st.Flags,
			})
			continue
		}

		// Regular step fitting inside a single Jumbo block.
		if len(curBuf)+len(frame) > JumboUsableBytes {
			if err := flushCurBuf(); err != nil {
				rollbackJumbos()
				return 0, err
			}
		}
		segIdx := len(segments)
		if segIdx >= MaxSegmentsPerManifest {
			rollbackJumbos()
			return 0, ErrRunTooLarge
		}
		stepDir = append(stepDir, StepDirEntry{
			StepIDHash:  xxhash.Sum64String(st.ID),
			SegIdx:      uint8(segIdx),
			OffsetInSeg: uint32(len(curBuf)),
			Len:         uint32(len(frame)),
			CRC32C:      crc32c(frame),
			StackIndex:  st.StackIndex,
			Flags:       st.Flags,
		})
		curBuf = append(curBuf, frame...)
	}
	if err := flushCurBuf(); err != nil {
		rollbackJumbos()
		return 0, err
	}

	m := &parsedManifest{
		RunID:      data.RunID,
		Generation: data.Generation,
		Header: ManifestHeader{
			EventsOff:    eventsOff,
			EventsLen:    eventsLen,
			EventsSegIdx: eventsSegIdx,
			EventsCRC32C: eventsCRC,
		},
		MetaBytes:    data.MetaBytes,
		DeferBytes:   data.DeferBytes,
		StepInBytes:  data.StepInBytes,
		InlineEvents: inlineEvents,
		StackIDs:     data.StackIDs,
		Segments:     segments,
		StepDir:      stepDir,
	}
	manPayload, err := encodeManifestPayload(m)
	if err != nil {
		rollbackJumbos()
		return 0, err
	}

	blockID, blockEpoch, pageOff, pageCnt, err := s.appendStandardRecordWriteLocked(
		RecManifest, data.RunID, data.Generation, 0, manPayload, true,
	)
	if err != nil {
		rollbackJumbos()
		return 0, err
	}
	loc := EncodeColdLoc(blockID, pageOff, pageCnt, true, epochToBlockGen(blockEpoch))
	s.mu.Lock()
	s.largeRuns[loc] = &largeRunAccounting{
		RunID:       data.RunID,
		ManifestLoc: loc,
		Generation:  data.Generation,
		JumboBlocks: jumboRefs,
	}
	s.mu.Unlock()
	return loc, nil
}

// AppendDelta incrementally flushes updated metadata, optional updated defers
// (nil preserves existing DeferBytes), and newly appended steps onto an
// existing cold run without rewriting unchanged Jumbo blocks.
//
// For Manifest runs, only a compact RecDeltaSegment (plus new Jumbo blocks if
// any new step or compact batch exceeds 256 KiB) and a new RecManifest are
// written, and the old Manifest block's LiveBytes is decremented.
func (s *Store) AppendDelta(oldLoc ColdLoc, newGen uint32, updatedMeta, updatedDefers []byte, newSteps []ColdStep) (ColdLoc, error) {
	if err := s.beginOp(); err != nil {
		return 0, err
	}
	defer s.endOp()

	if oldLoc.IsZero() {
		return 0, ErrInvalidColdLoc
	}
	for _, st := range newSteps {
		if len(st.Data) > MaxStepBytes {
			return 0, ErrStepTooLarge
		}
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	oldBlockID, oldPageOff, oldPageCnt, isManifest, oldBlockGen := DecodeColdLoc(oldLoc)
	s.mu.RLock()
	if err := s.checkWritableLocked(); err != nil {
		s.mu.RUnlock()
		return 0, err
	}
	oldMeta, ok := s.blocks[oldBlockID]
	if !ok || oldMeta.State == BlockFree || oldMeta.recycling || epochToBlockGen(oldMeta.BlockEpoch) != oldBlockGen {
		s.mu.RUnlock()
		return 0, ErrInvalidColdLoc
	}
	oldBlockEpoch := oldMeta.BlockEpoch
	s.mu.RUnlock()

	if !isManifest {
		// Read existing NormalRun off s.mu, merge updates, and write as NormalRun or promote to Manifest.
		runData, err := s.readNormalRun(oldBlockID, oldBlockEpoch, oldPageOff, oldPageCnt)
		if err != nil {
			return 0, err
		}
		runData.Generation = newGen
		runData.MetaBytes = cloneBytes(updatedMeta)
		if updatedDefers != nil {
			runData.DeferBytes = cloneBytes(updatedDefers)
		}
		for _, st := range newSteps {
			runData.Steps = append(runData.Steps, st)
			runData.StackIDs = append(runData.StackIDs, st.ID)
		}
		useNormal, err := shouldUseNormalRun(runData)
		if err != nil {
			return 0, err
		}
		var newLoc ColdLoc
		if useNormal {
			payload, err := encodeNormalRunPayload(runData)
			if err != nil {
				return 0, err
			}
			bID, bEpoch, pOff, pCnt, err := s.appendStandardRecordWriteLocked(
				RecNormalRun, runData.RunID, newGen, 0, payload, true,
			)
			if err != nil {
				return 0, err
			}
			newLoc = EncodeColdLoc(bID, pOff, pCnt, false, epochToBlockGen(bEpoch))
		} else {
			newLoc, err = s.writeManifestRunWriteLocked(runData)
			if err != nil {
				return 0, err
			}
		}
		s.mu.Lock()
		s.decLiveBytesLocked(oldBlockID, oldBlockGen, oldPageCnt)
		s.mu.Unlock()
		return newLoc, nil
	}

	// Manifest incremental delta path: read ONLY the compact Manifest record
	// off s.mu (never touching existing Jumbo blocks!).
	oldMan, err := s.readManifest(oldBlockID, oldBlockEpoch, oldPageOff, oldPageCnt)
	if err != nil {
		return 0, err
	}

	defers := oldMan.DeferBytes
	if updatedDefers != nil {
		defers = updatedDefers
	}

	// Enforce MaxRunBytes (32 MiB + 1 MiB framing allowance) before allocating
	// any Jumbo or DeltaSegment blocks.
	totalBytes := int64(RecordHeaderSize+ManifestHeaderSize) +
		int64(len(updatedMeta)) +
		int64(len(defers)) +
		int64(len(oldMan.StepInBytes)) +
		int64(oldMan.Header.EventsLen) +
		4
	for _, id := range oldMan.StackIDs {
		totalBytes += 2 + int64(len(id))
	}
	for _, e := range oldMan.StepDir {
		totalBytes += StepDirEntrySize + int64(e.Len)
	}
	for _, st := range newSteps {
		totalBytes += 2 + int64(len(st.ID)) + StepDirEntrySize + int64(stepFrameSize(st))
	}
	if totalBytes > MaxRunBytes+(1<<20) {
		return 0, ErrRunTooLarge
	}

	// Count how many new segments newSteps would require; if adding them would
	// exceed MaxSegmentsPerManifest (255), compact the entire run into tightly
	// packed Jumbo blocks + a fresh Manifest instead of failing with ErrRunTooLarge.
	neededNewSegs := 0
	compactChunkBytes := 0
	for _, st := range newSteps {
		fsize := stepFrameSize(st)
		if len(st.Data) > NormalRunMaxBytes || fsize > NormalRunMaxBytes {
			neededNewSegs += (fsize + JumboUsableBytes - 1) / JumboUsableBytes
		} else {
			if compactChunkBytes > 0 && compactChunkBytes+fsize > JumboUsableBytes {
				neededNewSegs++
				compactChunkBytes = 0
			}
			compactChunkBytes += fsize
		}
	}
	if compactChunkBytes > 0 {
		neededNewSegs++
	}
	if len(oldMan.Segments)+neededNewSegs > MaxSegmentsPerManifest {
		compacted, err := s.readManifestRunWriteLocked(oldMan)
		if err != nil {
			return 0, err
		}
		compacted.Generation = newGen
		compacted.MetaBytes = cloneBytes(updatedMeta)
		if updatedDefers != nil {
			compacted.DeferBytes = cloneBytes(updatedDefers)
		}
		for _, st := range newSteps {
			compacted.Steps = append(compacted.Steps, st)
			compacted.StackIDs = append(compacted.StackIDs, st.ID)
		}
		newLoc, err := s.writeManifestRunWriteLocked(compacted)
		if err != nil {
			return 0, err
		}

		// The new compacted Manifest is already Fdatasync-durable; release old
		// Manifest/DeltaSegment LiveBytes and collect old unreferenced Jumbos.
		s.mu.Lock()
		s.decLiveBytesLocked(oldBlockID, oldBlockGen, oldPageCnt)
		oldAcct, hasOldAcct := s.largeRuns[oldLoc]
		if hasOldAcct {
			peer := oldAcct.relocPeer
			delete(s.largeRuns, oldLoc)
			if peer != 0 {
				if peerAcct, pok := s.largeRuns[peer]; pok && peerAcct.relocPeer == oldLoc {
					peerAcct.relocPeer = 0
					delete(s.largeRuns, peer)
				}
			}
		} else {
			oldAcct = buildLargeRunAccounting(oldMan.RunID, oldLoc, oldMan.Generation, oldMan.Segments)
		}
		if hasOldAcct {
			for _, dr := range oldAcct.DeltaRefs {
				if !s.isDeltaReferencedAnyLocked(dr) {
					s.decLiveBytesByEpochLocked(dr.BlockID, dr.BlockEpoch, dr.PageCnt)
				}
			}
		}
		var jumbosToFree []BlockRef
		for _, jb := range oldAcct.JumboBlocks {
			if !s.isJumboReferencedAnyLocked(jb) {
				jumbosToFree = append(jumbosToFree, jb)
			}
		}
		s.mu.Unlock()

		for _, jb := range jumbosToFree {
			if err := s.freeJumboBlockWriteLocked(jb); err != nil {
				return 0, err
			}
		}
		return newLoc, nil
	}

	segments := append([]SegmentEntry(nil), oldMan.Segments...)
	stepDir := append([]StepDirEntry(nil), oldMan.StepDir...)
	stackIDs := append([]string(nil), oldMan.StackIDs...)

	var newJumboRefs []BlockRef
	var newDeltaRefs []deltaBlockRef
	rollbackNew := func() {
		if s.halted.Load() {
			return
		}
		for _, jr := range newJumboRefs {
			_ = s.freeJumboBlockWriteLocked(jr)
		}
		if len(newDeltaRefs) > 0 {
			s.mu.Lock()
			for _, dr := range newDeltaRefs {
				s.decLiveBytesByEpochLocked(dr.BlockID, dr.BlockEpoch, dr.PageCnt)
			}
			s.mu.Unlock()
		}
	}

	// Partition newSteps into large steps (> 256 KiB -> Jumbo) and compact steps (-> chunked DeltaSegment/Jumbo).
	var compactFrames [][]byte
	var compactSteps []ColdStep

	for _, st := range newSteps {
		frame, err := encodeStepFrame(st)
		if err != nil {
			rollbackNew()
			return 0, err
		}
		stackIDs = append(stackIDs, st.ID)
		if len(st.Data) > NormalRunMaxBytes || len(frame) > NormalRunMaxBytes {
			firstSegIdx := len(segments)
			spanCount := (len(frame) + JumboUsableBytes - 1) / JumboUsableBytes
			if firstSegIdx+spanCount > MaxSegmentsPerManifest {
				rollbackNew()
				return 0, ErrRunTooLarge
			}
			for k := 0; k < spanCount; k++ {
				start := k * JumboUsableBytes
				end := start + JumboUsableBytes
				if end > len(frame) {
					end = len(frame)
				}
				seg, ref, err := s.writeJumboBlockWriteLocked(oldMan.RunID, newGen, uint16(k), uint16(spanCount), frame[start:end])
				if err != nil {
					rollbackNew()
					return 0, err
				}
				segments = append(segments, seg)
				newJumboRefs = append(newJumboRefs, ref)
			}
			stepDir = append(stepDir, StepDirEntry{
				StepIDHash:  xxhash.Sum64String(st.ID),
				SegIdx:      uint8(firstSegIdx),
				OffsetInSeg: 0,
				Len:         uint32(len(frame)),
				CRC32C:      crc32c(frame),
				StackIndex:  st.StackIndex,
				Flags:       st.Flags,
			})
		} else {
			compactFrames = append(compactFrames, frame)
			compactSteps = append(compactSteps, st)
		}
	}

	if len(compactFrames) > 0 {
		type stagedStep struct {
			step ColdStep
			off  uint32
			len  uint32
			crc  uint32
		}
		var (
			chunkBuf   []byte
			chunkSteps []stagedStep
		)
		flushChunk := func() error {
			if len(chunkBuf) == 0 {
				return nil
			}
			if len(segments) >= MaxSegmentsPerManifest {
				return ErrRunTooLarge
			}
			segIdx := uint8(len(segments))
			if len(chunkBuf)+RecordHeaderSize > NormalRunMaxBytes {
				seg, ref, err := s.writeJumboBlockWriteLocked(oldMan.RunID, newGen, 0, 1, chunkBuf)
				if err != nil {
					return err
				}
				segments = append(segments, seg)
				newJumboRefs = append(newJumboRefs, ref)
			} else {
				dBlockID, dEpoch, dPageOff, dPageCnt, err := s.appendStandardRecordWriteLocked(
					RecDeltaSegment, oldMan.RunID, newGen, 0, chunkBuf, true,
				)
				if err != nil {
					return err
				}
				segments = append(segments, SegmentEntry{
					BlockID:    dBlockID,
					PageOff:    dPageOff,
					PageCnt:    dPageCnt,
					Flags:      SegFlagDelta,
					BlockEpoch: dEpoch,
				})
				newDeltaRefs = append(newDeltaRefs, deltaBlockRef{
					BlockID:    dBlockID,
					BlockEpoch: dEpoch,
					PageOff:    dPageOff,
					PageCnt:    dPageCnt,
				})
			}
			for _, ss := range chunkSteps {
				stepDir = append(stepDir, StepDirEntry{
					StepIDHash:  xxhash.Sum64String(ss.step.ID),
					SegIdx:      segIdx,
					OffsetInSeg: ss.off,
					Len:         ss.len,
					CRC32C:      ss.crc,
					StackIndex:  ss.step.StackIndex,
					Flags:       ss.step.Flags,
				})
			}
			chunkBuf = chunkBuf[:0]
			chunkSteps = chunkSteps[:0]
			return nil
		}

		for i, frame := range compactFrames {
			if len(chunkBuf) > 0 && len(chunkBuf)+len(frame) > JumboUsableBytes {
				if err := flushChunk(); err != nil {
					rollbackNew()
					return 0, err
				}
			}
			chunkSteps = append(chunkSteps, stagedStep{
				step: compactSteps[i],
				off:  uint32(len(chunkBuf)),
				len:  uint32(len(frame)),
				crc:  crc32c(frame),
			})
			chunkBuf = append(chunkBuf, frame...)
		}
		if err := flushChunk(); err != nil {
			rollbackNew()
			return 0, err
		}
	}

	newMan := &parsedManifest{
		RunID:        oldMan.RunID,
		Generation:   newGen,
		Header:       oldMan.Header,
		MetaBytes:    updatedMeta,
		DeferBytes:   defers,
		StepInBytes:  oldMan.StepInBytes,
		InlineEvents: oldMan.InlineEvents,
		StackIDs:     stackIDs,
		Segments:     segments,
		StepDir:      stepDir,
	}
	manPayload, err := encodeManifestPayload(newMan)
	if err != nil {
		rollbackNew()
		return 0, err
	}

	mBlockID, mEpoch, mPageOff, mPageCnt, err := s.appendStandardRecordWriteLocked(
		RecManifest, oldMan.RunID, newGen, 0, manPayload, true,
	)
	if err != nil {
		rollbackNew()
		return 0, err
	}
	newLoc := EncodeColdLoc(mBlockID, mPageOff, mPageCnt, true, epochToBlockGen(mEpoch))

	// Old Manifest record is superseded; Jumbo blocks stay untouched!
	s.mu.Lock()
	s.decLiveBytesLocked(oldBlockID, oldBlockGen, oldPageCnt)

	if oldAcct, ok := s.largeRuns[oldLoc]; ok {
		peer := oldAcct.relocPeer
		delete(s.largeRuns, oldLoc)
		if peer != 0 {
			if peerAcct, pok := s.largeRuns[peer]; pok && peerAcct.relocPeer == oldLoc {
				peerAcct.relocPeer = 0
				delete(s.largeRuns, peer)
			}
		}
		jumbos := append(append([]BlockRef(nil), oldAcct.JumboBlocks...), newJumboRefs...)
		deltas := append(append([]deltaBlockRef(nil), oldAcct.DeltaRefs...), newDeltaRefs...)
		s.largeRuns[newLoc] = &largeRunAccounting{
			RunID:       oldMan.RunID,
			ManifestLoc: newLoc,
			Generation:  newGen,
			JumboBlocks: jumbos,
			DeltaRefs:   deltas,
		}
	} else {
		s.largeRuns[newLoc] = buildLargeRunAccounting(oldMan.RunID, newLoc, newGen, segments)
	}
	s.mu.Unlock()
	return newLoc, nil
}

func buildLargeRunAccounting(runID ulid.ULID, manLoc ColdLoc, gen uint32, segments []SegmentEntry) *largeRunAccounting {
	acct := &largeRunAccounting{
		RunID:       runID,
		ManifestLoc: manLoc,
		Generation:  gen,
	}
	for _, seg := range segments {
		if seg.Flags&SegFlagJumbo != 0 {
			acct.JumboBlocks = append(acct.JumboBlocks, BlockRef{
				BlockID:    seg.BlockID,
				BlockEpoch: seg.BlockEpoch,
			})
		} else if seg.Flags&SegFlagDelta != 0 {
			acct.DeltaRefs = append(acct.DeltaRefs, deltaBlockRef{
				BlockID:    seg.BlockID,
				BlockEpoch: seg.BlockEpoch,
				PageOff:    seg.PageOff,
				PageCnt:    seg.PageCnt,
			})
		}
	}
	return acct
}

const (
	// metaBatchMaxGapPages is the maximum page gap (64 KiB) coalesced into a
	// single sequential Pread by ReadMetadataBatch.
	metaBatchMaxGapPages = 16
	// metaBatchMaxChunkPages caps a single ReadMetadataBatch Pread at 1 MiB.
	metaBatchMaxChunkPages = 256
)

type coldMetaHeaderInfo struct {
	runID      ulid.ULID
	generation uint32
	metaPages  uint16
	metaLen    uint32
	metaCRC    uint32
	stepCount  uint32
	hdrSize    int
	isManifest bool
}

func parseColdMetaPage0(page0 []byte, blockEpoch uint64, pageCnt uint16, isManifest bool) (coldMetaHeaderInfo, error) {
	rh, err := decodeRecordHeader(page0)
	if err != nil {
		return coldMetaHeaderInfo{}, err
	}
	if rh.BlockEpoch != blockEpoch || rh.PageCount != pageCnt {
		return coldMetaHeaderInfo{}, ErrCorruptData
	}

	info := coldMetaHeaderInfo{
		runID:      rh.RunID,
		generation: rh.Generation,
		isManifest: isManifest,
	}
	if isManifest {
		if rh.RecordType != RecManifest {
			return coldMetaHeaderInfo{}, ErrCorruptData
		}
		mh, err := decodeManifestHeader(page0[RecordHeaderSize:])
		if err != nil {
			return coldMetaHeaderInfo{}, err
		}
		info.metaPages = mh.MetaPages
		info.metaLen = mh.MetaLen
		info.metaCRC = mh.MetaCRC32C
		info.stepCount = mh.StepCount
		info.hdrSize = ManifestHeaderSize
	} else {
		if rh.RecordType != RecNormalRun {
			return coldMetaHeaderInfo{}, ErrCorruptData
		}
		nh, err := decodeNeedleHeader(page0[RecordHeaderSize:])
		if err != nil {
			return coldMetaHeaderInfo{}, err
		}
		info.metaPages = nh.MetaPages
		info.metaLen = nh.MetaLen
		info.metaCRC = nh.MetaCRC32C
		info.stepCount = nh.StepCount
		info.hdrSize = NeedleHeaderSize
	}

	if info.metaPages == 0 || info.metaPages > pageCnt {
		return coldMetaHeaderInfo{}, ErrCorruptData
	}
	metaStart := uint64(RecordHeaderSize + info.hdrSize)
	metaEnd := metaStart + uint64(info.metaLen)
	if metaEnd > uint64(info.metaPages)*PageSize || uint64(info.hdrSize)+uint64(info.metaLen) > uint64(rh.PayloadLen) {
		return coldMetaHeaderInfo{}, ErrCorruptData
	}
	return info, nil
}

func finishColdMeta(full []byte, info coldMetaHeaderInfo) (*ColdMeta, error) {
	metaStart := RecordHeaderSize + info.hdrSize
	metaEnd := metaStart + int(info.metaLen)
	if metaEnd > len(full) {
		return nil, ErrCorruptData
	}
	metaSlice := full[metaStart:metaEnd]
	if !verifyNeedleMetaCRC(full[RecordHeaderSize:RecordHeaderSize+info.hdrSize], metaSlice, info.metaCRC) {
		return nil, ErrCorruptData
	}
	return &ColdMeta{
		RunID:      info.runID,
		Generation: info.generation,
		MetaBytes:  cloneBytes(metaSlice),
		StepCount:  info.stepCount,
		IsManifest: info.isManifest,
	}, nil
}

// ReadMetadata performs the fast-path cold metadata read: 1 x 4 KiB Pread when
// MetaPages == 1 (<= ~3976 B), or 2 Preads (Page 0 + 1 contiguous overflow
// Pread) when MetaPages > 1. Never touches DeferBytes, Events, or Steps, and
// drops s.mu before issuing disk I/O.
func (s *Store) ReadMetadata(loc ColdLoc) (*ColdMeta, error) {
	if err := s.beginOp(); err != nil {
		return nil, err
	}
	defer s.endOp()

	if loc.IsZero() {
		return nil, ErrInvalidColdLoc
	}
	blockID, pageOff, pageCnt, isManifest, blockGen := DecodeColdLoc(loc)

	slot, blockEpoch, err := s.pinBlockForRead(blockID, blockGen)
	if err != nil {
		return nil, err
	}
	defer s.unpinBlockForRead(slot)

	h, err := s.acquireHandle(blockID)
	if err != nil {
		return nil, err
	}
	defer s.releaseHandle(h)

	page0 := make([]byte, PageSize)
	n, err := s.io.Pread(h.file, page0, int64(pageOff)*PageSize)
	if err != nil || n != PageSize {
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		return nil, ErrCorruptData
	}

	info, err := parseColdMetaPage0(page0, blockEpoch, pageCnt, isManifest)
	if err != nil {
		return nil, err
	}

	full := page0
	if info.metaPages > 1 {
		extraBytes := int(info.metaPages-1) * PageSize
		full = make([]byte, int(info.metaPages)*PageSize)
		copy(full[:PageSize], page0)
		n2, err := s.io.Pread(h.file, full[PageSize:], int64(pageOff+1)*PageSize)
		if err != nil || n2 != extraBytes {
			if err != nil && !errors.Is(err, io.EOF) {
				return nil, err
			}
			return nil, ErrCorruptData
		}
	}

	return finishColdMeta(full, info)
}

type batchMetaItem struct {
	origIdx    int
	loc        ColdLoc
	pageOff    uint16
	pageCnt    uint16
	isManifest bool
	blockGen   uint32
}

// ReadMetadataBatch reads ColdMeta for every location in locs by grouping locs
// by BlockID, sorting by PageOff, pinning each block, and coalescing nearby
// pages (gaps up to 64 KiB, max 1 MiB per 4 KiB-aligned Pread) into sequential
// reads. Results are returned in the exact input order of locs.
func (s *Store) ReadMetadataBatch(locs []ColdLoc) ([]*ColdMeta, error) {
	if len(locs) == 0 {
		return nil, nil
	}
	if err := s.beginOp(); err != nil {
		return nil, err
	}
	defer s.endOp()

	byBlock := make(map[uint32][]batchMetaItem)
	blockIDs := make([]uint32, 0, 8)
	for i, loc := range locs {
		if loc.IsZero() {
			return nil, ErrInvalidColdLoc
		}
		blockID, pageOff, pageCnt, isManifest, blockGen := DecodeColdLoc(loc)
		if _, exists := byBlock[blockID]; !exists {
			blockIDs = append(blockIDs, blockID)
		}
		byBlock[blockID] = append(byBlock[blockID], batchMetaItem{
			origIdx:    i,
			loc:        loc,
			pageOff:    pageOff,
			pageCnt:    pageCnt,
			isManifest: isManifest,
			blockGen:   blockGen,
		})
	}
	sort.Slice(blockIDs, func(i, j int) bool { return blockIDs[i] < blockIDs[j] })

	results := make([]*ColdMeta, len(locs))
	for _, blockID := range blockIDs {
		items := byBlock[blockID]
		if err := s.readMetadataBatchBlock(blockID, items, results); err != nil {
			return nil, err
		}
	}
	return results, nil
}

func (s *Store) readMetadataBatchBlock(blockID uint32, items []batchMetaItem, results []*ColdMeta) error {
	sort.Slice(items, func(i, j int) bool {
		if items[i].pageOff != items[j].pageOff {
			return items[i].pageOff < items[j].pageOff
		}
		return items[i].origIdx < items[j].origIdx
	})

	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return ErrStoreClosed
	}
	slot, ok := s.blocks[blockID]
	if !ok || slot.State == BlockFree || slot.recycling {
		s.mu.RUnlock()
		return ErrInvalidColdLoc
	}
	blockEpoch := slot.BlockEpoch
	wantGen := epochToBlockGen(blockEpoch)
	for _, it := range items {
		if it.blockGen != wantGen {
			s.mu.RUnlock()
			return ErrInvalidColdLoc
		}
	}
	slot.readPins.Add(1)
	s.mu.RUnlock()
	defer s.unpinBlockForRead(slot)

	for _, it := range items {
		if int(it.pageOff) >= BlockPages {
			return ErrCorruptData
		}
	}

	h, err := s.acquireHandle(blockID)
	if err != nil {
		return err
	}
	defer s.releaseHandle(h)

	var chunkBuf []byte
	for i := 0; i < len(items); {
		chunkStart := int(items[i].pageOff)
		chunkEnd := chunkStart + 1
		j := i + 1
		for j < len(items) {
			nextStart := int(items[j].pageOff)
			nextEnd := nextStart + 1
			if nextStart-chunkEnd > metaBatchMaxGapPages {
				break
			}
			newEnd := chunkEnd
			if nextEnd > newEnd {
				newEnd = nextEnd
			}
			if newEnd-chunkStart > metaBatchMaxChunkPages {
				break
			}
			chunkEnd = newEnd
			j++
		}

		needBytes := (chunkEnd - chunkStart) * PageSize
		if cap(chunkBuf) < needBytes {
			chunkBuf = make([]byte, needBytes)
		} else {
			chunkBuf = chunkBuf[:needBytes]
		}
		n, err := s.io.Pread(h.file, chunkBuf, int64(chunkStart)*PageSize)
		if err != nil || n != needBytes {
			if err != nil && !errors.Is(err, io.EOF) {
				return err
			}
			return ErrCorruptData
		}

		for k := i; k < j; k++ {
			it := items[k]
			relOff := (int(it.pageOff) - chunkStart) * PageSize
			page0 := chunkBuf[relOff : relOff+PageSize]
			info, err := parseColdMetaPage0(page0, blockEpoch, it.pageCnt, it.isManifest)
			if err != nil {
				return err
			}
			var cm *ColdMeta
			if info.metaPages == 1 {
				cm, err = finishColdMeta(page0, info)
			} else if relOff+int(info.metaPages)*PageSize <= needBytes {
				cm, err = finishColdMeta(chunkBuf[relOff:relOff+int(info.metaPages)*PageSize], info)
			} else {
				extraBytes := int(info.metaPages-1) * PageSize
				full := make([]byte, int(info.metaPages)*PageSize)
				copy(full[:PageSize], page0)
				n2, err2 := s.io.Pread(h.file, full[PageSize:], int64(it.pageOff+1)*PageSize)
				if err2 != nil || n2 != extraBytes {
					if err2 != nil && !errors.Is(err2, io.EOF) {
						return err2
					}
					return ErrCorruptData
				}
				cm, err = finishColdMeta(full, info)
			}
			if err != nil {
				return err
			}
			results[it.origIdx] = cm
		}
		i = j
	}
	return nil
}

// ReadStepsWithIDs reads only the requested step IDs by probing StepDir and
// issuing targeted 4 KiB-aligned Preads for only those step byte ranges
// without holding s.mu across disk I/O.
func (s *Store) ReadStepsWithIDs(loc ColdLoc, stepIDs []string) ([]ColdStep, error) {
	if err := s.beginOp(); err != nil {
		return nil, err
	}
	defer s.endOp()

	if loc.IsZero() {
		return nil, ErrInvalidColdLoc
	}
	if len(stepIDs) == 0 {
		return nil, nil
	}
	blockID, pageOff, pageCnt, isManifest, blockGen := DecodeColdLoc(loc)

	slot, blockEpoch, err := s.pinBlockForRead(blockID, blockGen)
	if err != nil {
		return nil, err
	}

	if isManifest {
		m, err := s.readManifest(blockID, blockEpoch, pageOff, pageCnt)
		s.unpinBlockForRead(slot)
		if err != nil {
			return nil, err
		}

		// Collect candidate entries and the exact segment ranges they span
		// before pinning segment blocks under s.mu.RLock().
		type stepQuery struct {
			wantID string
			cands  []StepDirEntry
		}
		queries := make([]stepQuery, 0, len(stepIDs))
		var ranges []segRange
		for _, wantID := range stepIDs {
			cands := lookupStepDirByHash(m.StepDir, xxhash.Sum64String(wantID))
			if len(cands) == 0 {
				continue
			}
			queries = append(queries, stepQuery{wantID: wantID, cands: cands})
			for _, e := range cands {
				ranges = append(ranges, segRange{
					startSegIdx: e.SegIdx,
					offInSeg:    e.OffsetInSeg,
					length:      e.Len,
				})
			}
		}
		if len(queries) == 0 {
			return nil, nil
		}

		segPins, err := s.validateAndPinSegments(m.Segments, ranges)
		if err != nil {
			return nil, err
		}
		defer s.unpinBlocksForRead(segPins)

		out := make([]ColdStep, 0, len(queries))
		for _, q := range queries {
			for _, e := range q.cands {
				raw, err := s.readSegmentRangeUnpinned(m.Segments, e.SegIdx, e.OffsetInSeg, e.Len)
				if err != nil {
					return nil, err
				}
				if crc32c(raw) != e.CRC32C {
					return nil, ErrCorruptData
				}
				gotID, stepData, err := decodeStepFrame(raw)
				if err != nil {
					return nil, err
				}
				if gotID == q.wantID {
					out = append(out, ColdStep{
						ID:         gotID,
						Data:       stepData,
						StackIndex: e.StackIndex,
						Flags:      e.Flags,
					})
					break
				}
			}
		}
		return out, nil
	}
	defer s.unpinBlockForRead(slot)

	// NormalRun targeted step read: read Page 0 -> StepDir pages -> only requested step pages.
	h, err := s.acquireHandle(blockID)
	if err != nil {
		return nil, err
	}
	defer s.releaseHandle(h)

	page0 := make([]byte, PageSize)
	n, err := s.io.Pread(h.file, page0, int64(pageOff)*PageSize)
	if err != nil || n != PageSize {
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		return nil, ErrCorruptData
	}
	rh, err := decodeRecordHeader(page0)
	if err != nil || rh.BlockEpoch != blockEpoch || rh.PageCount != pageCnt || rh.RecordType != RecNormalRun {
		return nil, ErrCorruptData
	}
	if uint64(rh.PayloadLen) > uint64(rh.PageCount)*PageSize-RecordHeaderSize {
		return nil, ErrCorruptData
	}
	nh, err := decodeNeedleHeader(page0[RecordHeaderSize:])
	if err != nil {
		return nil, err
	}
	if nh.StepDirOff < NeedleHeaderSize {
		return nil, ErrCorruptData
	}
	if uint64(nh.StepCount)*StepDirEntrySize != uint64(nh.StepDirLen) {
		return nil, ErrCorruptData
	}
	if uint64(nh.StepDirOff)+uint64(nh.StepDirLen) > uint64(rh.PayloadLen) {
		return nil, ErrCorruptData
	}
	if nh.StepsLen > 0 && (nh.StepsOff < NeedleHeaderSize || uint64(nh.StepsOff)+uint64(nh.StepsLen) > uint64(rh.PayloadLen)) {
		return nil, ErrCorruptData
	}
	if nh.StepCount == 0 {
		return nil, nil
	}

	readRecSlice := func(payloadOff, length uint32) ([]byte, error) {
		endOff := uint64(payloadOff) + uint64(length)
		if endOff > uint64(rh.PayloadLen) {
			return nil, ErrCorruptData
		}
		recStart := uint64(RecordHeaderSize) + uint64(payloadOff)
		recEnd := recStart + uint64(length)
		if recEnd > uint64(rh.PageCount)*PageSize {
			return nil, ErrCorruptData
		}
		if recEnd <= PageSize {
			return page0[int(recStart):int(recEnd)], nil
		}
		fileStart := uint64(pageOff)*PageSize + recStart
		fileEnd := uint64(pageOff)*PageSize + recEnd
		alignedStart := fileStart &^ uint64(PageSize-1)
		alignedEnd := alignUpPage64(fileEnd)
		buf := make([]byte, int(alignedEnd-alignedStart))
		nr, err := s.io.Pread(h.file, buf, int64(alignedStart))
		if err != nil || nr != len(buf) {
			if err != nil && !errors.Is(err, io.EOF) {
				return nil, err
			}
			return nil, ErrCorruptData
		}
		sliceOff := int(fileStart - alignedStart)
		return buf[sliceOff : sliceOff+int(length)], nil
	}

	dirRaw, err := readRecSlice(nh.StepDirOff, nh.StepDirLen)
	if err != nil {
		return nil, err
	}
	stepDir := make([]StepDirEntry, int(nh.StepCount))
	for i := range stepDir {
		stepDir[i] = decodeStepDirEntry(dirRaw[i*StepDirEntrySize:])
	}

	out := make([]ColdStep, 0, len(stepIDs))
	for _, wantID := range stepIDs {
		cands := lookupStepDirByHash(stepDir, xxhash.Sum64String(wantID))
		for _, e := range cands {
			if uint64(e.OffsetInSeg)+uint64(e.Len) > uint64(nh.StepsLen) {
				return nil, ErrCorruptData
			}
			stepPayloadOff := uint64(nh.StepsOff) + uint64(e.OffsetInSeg)
			if stepPayloadOff+uint64(e.Len) > uint64(rh.PayloadLen) {
				return nil, ErrCorruptData
			}
			frame, err := readRecSlice(uint32(stepPayloadOff), e.Len)
			if err != nil {
				return nil, err
			}
			if crc32c(frame) != e.CRC32C {
				return nil, ErrCorruptData
			}
			gotID, stepData, err := decodeStepFrame(frame)
			if err != nil {
				return nil, err
			}
			if gotID == wantID {
				out = append(out, ColdStep{
					ID:         gotID,
					Data:       stepData,
					StackIndex: e.StackIndex,
					Flags:      e.Flags,
				})
				break
			}
		}
	}
	return out, nil
}

// ReadRun reads and CRC32C-verifies the complete ColdRunData at loc without
// holding s.mu across disk I/O.
func (s *Store) ReadRun(loc ColdLoc) (*ColdRunData, error) {
	if err := s.beginOp(); err != nil {
		return nil, err
	}
	defer s.endOp()

	if loc.IsZero() {
		return nil, ErrInvalidColdLoc
	}
	blockID, pageOff, pageCnt, isManifest, blockGen := DecodeColdLoc(loc)

	slot, blockEpoch, err := s.pinBlockForRead(blockID, blockGen)
	if err != nil {
		return nil, err
	}

	if !isManifest {
		defer s.unpinBlockForRead(slot)
		return s.readNormalRun(blockID, blockEpoch, pageOff, pageCnt)
	}

	m, err := s.readManifest(blockID, blockEpoch, pageOff, pageCnt)
	s.unpinBlockForRead(slot)
	if err != nil {
		return nil, err
	}

	ranges := make([]segRange, 0, len(m.StepDir)+1)
	if m.Header.EventsSegIdx != EventsInlineSegIdx && m.Header.EventsLen > 0 {
		ranges = append(ranges, segRange{
			startSegIdx: m.Header.EventsSegIdx,
			offInSeg:    m.Header.EventsOff,
			length:      m.Header.EventsLen,
		})
	}
	for _, e := range m.StepDir {
		ranges = append(ranges, segRange{
			startSegIdx: e.SegIdx,
			offInSeg:    e.OffsetInSeg,
			length:      e.Len,
		})
	}

	segPins, err := s.validateAndPinSegments(m.Segments, ranges)
	if err != nil {
		return nil, err
	}
	defer s.unpinBlocksForRead(segPins)

	return s.assembleManifestRunUnpinned(m)
}

// ReadDefers reads only the DeferBytes section for the run at loc without
// touching any Jumbo blocks or holding s.mu across disk I/O.
func (s *Store) ReadDefers(loc ColdLoc) ([]byte, error) {
	if err := s.beginOp(); err != nil {
		return nil, err
	}
	defer s.endOp()

	if loc.IsZero() {
		return nil, ErrInvalidColdLoc
	}
	blockID, pageOff, pageCnt, isManifest, blockGen := DecodeColdLoc(loc)

	slot, blockEpoch, err := s.pinBlockForRead(blockID, blockGen)
	if err != nil {
		return nil, err
	}
	defer s.unpinBlockForRead(slot)

	if isManifest {
		m, err := s.readManifest(blockID, blockEpoch, pageOff, pageCnt)
		if err != nil {
			return nil, err
		}
		return m.DeferBytes, nil
	}
	rh, payload, err := s.readRecordFrame(blockID, blockEpoch, pageOff, pageCnt)
	if err != nil {
		return nil, err
	}
	if rh.RecordType != RecNormalRun {
		return nil, ErrCorruptData
	}
	nh, err := decodeNeedleHeader(payload)
	if err != nil {
		return nil, err
	}
	defS, defE, err := checkSliceRange(len(payload), nh.DeferOff, nh.DeferLen)
	if err != nil {
		return nil, err
	}
	return cloneBytes(payload[defS:defE]), nil
}

// ReadStack reads only the StackIDs slice for the run at loc without touching
// any Jumbo blocks, decoding step payloads, or holding s.mu across disk I/O.
func (s *Store) ReadStack(loc ColdLoc) ([]string, error) {
	if err := s.beginOp(); err != nil {
		return nil, err
	}
	defer s.endOp()

	if loc.IsZero() {
		return nil, ErrInvalidColdLoc
	}
	blockID, pageOff, pageCnt, isManifest, blockGen := DecodeColdLoc(loc)

	slot, blockEpoch, err := s.pinBlockForRead(blockID, blockGen)
	if err != nil {
		return nil, err
	}
	defer s.unpinBlockForRead(slot)

	if isManifest {
		m, err := s.readManifest(blockID, blockEpoch, pageOff, pageCnt)
		if err != nil {
			return nil, err
		}
		return m.StackIDs, nil
	}
	rh, payload, err := s.readRecordFrame(blockID, blockEpoch, pageOff, pageCnt)
	if err != nil {
		return nil, err
	}
	if rh.RecordType != RecNormalRun {
		return nil, ErrCorruptData
	}
	nh, err := decodeNeedleHeader(payload)
	if err != nil {
		return nil, err
	}
	stS, stE, err := checkSliceRange(len(payload), nh.StackOff, nh.StackLen)
	if err != nil {
		return nil, err
	}
	return decodeStackIDs(payload[stS:stE])
}

// ReadStepInputs reads only the StepInBytes section for the run at loc without
// touching any Jumbo blocks, decoding step payloads, or holding s.mu across I/O.
func (s *Store) ReadStepInputs(loc ColdLoc) ([]byte, error) {
	if err := s.beginOp(); err != nil {
		return nil, err
	}
	defer s.endOp()

	if loc.IsZero() {
		return nil, ErrInvalidColdLoc
	}
	blockID, pageOff, pageCnt, isManifest, blockGen := DecodeColdLoc(loc)

	slot, blockEpoch, err := s.pinBlockForRead(blockID, blockGen)
	if err != nil {
		return nil, err
	}
	defer s.unpinBlockForRead(slot)

	if isManifest {
		m, err := s.readManifest(blockID, blockEpoch, pageOff, pageCnt)
		if err != nil {
			return nil, err
		}
		return m.StepInBytes, nil
	}
	rh, payload, err := s.readRecordFrame(blockID, blockEpoch, pageOff, pageCnt)
	if err != nil {
		return nil, err
	}
	if rh.RecordType != RecNormalRun {
		return nil, ErrCorruptData
	}
	nh, err := decodeNeedleHeader(payload)
	if err != nil {
		return nil, err
	}
	siS, siE, err := checkSliceRange(len(payload), nh.StepInOff, nh.StepInLen)
	if err != nil {
		return nil, err
	}
	return cloneBytes(payload[siS:siE]), nil
}

func (s *Store) readRecordFrame(blockID uint32, wantEpoch uint64, pageOff, pageCnt uint16) (RecordHeader, []byte, error) {
	h, err := s.acquireHandle(blockID)
	if err != nil {
		return RecordHeader{}, nil, err
	}
	defer s.releaseHandle(h)

	buf := make([]byte, int(pageCnt)*PageSize)
	n, err := s.io.Pread(h.file, buf, int64(pageOff)*PageSize)
	if err != nil || n != len(buf) {
		if err != nil && !errors.Is(err, io.EOF) {
			return RecordHeader{}, nil, err
		}
		return RecordHeader{}, nil, ErrCorruptData
	}
	rh, payload, err := verifyRecordFrame(buf)
	if err != nil {
		return RecordHeader{}, nil, err
	}
	if rh.BlockEpoch != wantEpoch || rh.PageCount != pageCnt {
		return RecordHeader{}, nil, ErrCorruptData
	}
	return rh, payload, nil
}

func (s *Store) readRecordFrameLocked(blockID uint32, wantEpoch uint64, pageOff, pageCnt uint16) (RecordHeader, []byte, error) {
	return s.readRecordFrame(blockID, wantEpoch, pageOff, pageCnt)
}

func (s *Store) readNormalRun(blockID uint32, wantEpoch uint64, pageOff, pageCnt uint16) (*ColdRunData, error) {
	rh, payload, err := s.readRecordFrame(blockID, wantEpoch, pageOff, pageCnt)
	if err != nil {
		return nil, err
	}
	if rh.RecordType != RecNormalRun {
		return nil, ErrCorruptData
	}
	return decodeNormalRunPayload(rh.RunID, rh.Generation, payload)
}

func (s *Store) readManifest(blockID uint32, wantEpoch uint64, pageOff, pageCnt uint16) (*parsedManifest, error) {
	rh, payload, err := s.readRecordFrame(blockID, wantEpoch, pageOff, pageCnt)
	if err != nil {
		return nil, err
	}
	if rh.RecordType != RecManifest {
		return nil, ErrCorruptData
	}
	return decodeManifestPayload(rh.RunID, rh.Generation, payload)
}

func (s *Store) readManifestLocked(blockID uint32, wantEpoch uint64, pageOff, pageCnt uint16) (*parsedManifest, error) {
	return s.readManifest(blockID, wantEpoch, pageOff, pageCnt)
}

type segRange struct {
	startSegIdx uint8
	offInSeg    uint32
	length      uint32
}

// validateSegmentRangeLocked checks segment bounds, BlockState matching
// SegFlagJumbo vs SegFlagDelta, BlockEpoch, span continuity, and capacity,
// appending any newly seen *blockSlot to *pins (when pins != nil).
// Caller must hold s.mu.RLock() or s.mu.Lock().
func (s *Store) validateSegmentRangeLocked(
	segments []SegmentEntry,
	r segRange,
	seen map[uint32]struct{},
	pins *[]*blockSlot,
) error {
	if r.length == 0 {
		return nil
	}
	if uint64(r.length) > MaxRunBytes+(1<<20) {
		return ErrCorruptData
	}
	rem := uint64(r.length)
	curSeg := int(r.startSegIdx)
	curOff := uint64(r.offInSeg)
	for rem > 0 {
		if curSeg >= len(segments) {
			return ErrCorruptData
		}
		seg := segments[curSeg]
		meta, ok := s.blocks[seg.BlockID]
		if !ok || meta.State == BlockFree || meta.recycling || (meta.BlockEpoch&MaxSegmentEpoch) != seg.BlockEpoch {
			return ErrInvalidColdLoc
		}
		var segCap uint64
		switch {
		case seg.Flags&SegFlagJumbo != 0:
			if seg.Flags&SegFlagDelta != 0 || meta.State != BlockJumbo {
				return ErrCorruptData
			}
			if curSeg > int(r.startSegIdx) && seg.Flags&SegFlagSpanCont == 0 {
				return ErrCorruptData
			}
			segCap = JumboUsableBytes
		case seg.Flags&SegFlagDelta != 0:
			if meta.State == BlockJumbo {
				return ErrCorruptData
			}
			if seg.PageOff == 0 || seg.PageCnt == 0 || int(seg.PageOff)+int(seg.PageCnt) > BlockPages {
				return ErrCorruptData
			}
			segCap = uint64(seg.PageCnt)*PageSize - RecordHeaderSize
			if curOff >= segCap || rem > segCap-curOff {
				return ErrCorruptData
			}
		default:
			return ErrCorruptData
		}
		if curOff >= segCap {
			return ErrCorruptData
		}
		if pins != nil {
			if _, dup := seen[seg.BlockID]; !dup {
				seen[seg.BlockID] = struct{}{}
				*pins = append(*pins, meta)
			}
		}
		avail := segCap - curOff
		take := rem
		if take > avail {
			take = avail
		}
		rem -= take
		curSeg++
		curOff = 0
	}
	return nil
}

func (s *Store) validateAndPinSegments(segments []SegmentEntry, ranges []segRange) ([]*blockSlot, error) {
	if len(ranges) == 0 {
		return nil, nil
	}
	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return nil, ErrStoreClosed
	}
	seen := make(map[uint32]struct{}, len(segments))
	pins := make([]*blockSlot, 0, len(segments))
	for _, r := range ranges {
		if err := s.validateSegmentRangeLocked(segments, r, seen, &pins); err != nil {
			s.mu.RUnlock()
			return nil, err
		}
	}
	for _, slot := range pins {
		slot.readPins.Add(1)
	}
	s.mu.RUnlock()
	return pins, nil
}

func (s *Store) readSegmentRangeUnpinned(segments []SegmentEntry, startSegIdx uint8, offInSeg, length uint32) ([]byte, error) {
	if length == 0 {
		return nil, nil
	}
	out := make([]byte, int(length))
	written := 0
	rem := int(length)
	curSeg := int(startSegIdx)
	curOff := int(offInSeg)

	for rem > 0 {
		seg := segments[curSeg]
		var baseOff, segCap int
		if seg.Flags&SegFlagJumbo != 0 {
			baseOff = PageSize
			segCap = JumboUsableBytes
		} else {
			baseOff = int(seg.PageOff)*PageSize + RecordHeaderSize
			segCap = int(seg.PageCnt)*PageSize - RecordHeaderSize
		}
		avail := segCap - curOff
		take := rem
		if take > avail {
			take = avail
		}

		fileStart := baseOff + curOff
		fileEnd := fileStart + take
		alignedStart := fileStart &^ (PageSize - 1)
		alignedEnd := alignUpPage(fileEnd)

		h, err := s.acquireHandle(seg.BlockID)
		if err != nil {
			return nil, err
		}
		buf := make([]byte, alignedEnd-alignedStart)
		n, err := s.io.Pread(h.file, buf, int64(alignedStart))
		s.releaseHandle(h)
		if err != nil || n != len(buf) {
			if err != nil && !errors.Is(err, io.EOF) {
				return nil, err
			}
			return nil, ErrCorruptData
		}

		copy(out[written:written+take], buf[fileStart-alignedStart:fileStart-alignedStart+take])
		written += take
		rem -= take
		curSeg++
		curOff = 0
	}
	return out, nil
}

func (s *Store) assembleManifestRunUnpinned(m *parsedManifest) (*ColdRunData, error) {
	eventsBytes := m.InlineEvents
	if m.Header.EventsSegIdx != EventsInlineSegIdx && m.Header.EventsLen > 0 {
		ev, err := s.readSegmentRangeUnpinned(m.Segments, m.Header.EventsSegIdx, m.Header.EventsOff, m.Header.EventsLen)
		if err != nil {
			return nil, err
		}
		if crc32c(ev) != m.Header.EventsCRC32C {
			return nil, ErrCorruptData
		}
		eventsBytes = ev
	}

	steps := make([]ColdStep, 0, len(m.StepDir))
	for _, e := range m.StepDir {
		raw, err := s.readSegmentRangeUnpinned(m.Segments, e.SegIdx, e.OffsetInSeg, e.Len)
		if err != nil {
			return nil, err
		}
		if crc32c(raw) != e.CRC32C {
			return nil, ErrCorruptData
		}
		id, stepData, err := decodeStepFrame(raw)
		if err != nil {
			return nil, err
		}
		steps = append(steps, ColdStep{
			ID:         id,
			Data:       stepData,
			StackIndex: e.StackIndex,
			Flags:      e.Flags,
		})
	}
	sort.Slice(steps, func(i, j int) bool {
		if steps[i].StackIndex != steps[j].StackIndex {
			return steps[i].StackIndex < steps[j].StackIndex
		}
		return steps[i].ID < steps[j].ID
	})

	return &ColdRunData{
		RunID:       m.RunID,
		Generation:  m.Generation,
		MetaBytes:   m.MetaBytes,
		DeferBytes:  m.DeferBytes,
		StepInBytes: m.StepInBytes,
		EventsBytes: eventsBytes,
		StackIDs:    m.StackIDs,
		Steps:       steps,
	}, nil
}

// readManifestRunWriteLocked validates and reads the complete ColdRunData for a
// parsed Manifest while the caller holds writeMu.Lock() without holding s.mu
// across disk I/O (used during AppendDelta segment compaction).
func (s *Store) readManifestRunWriteLocked(m *parsedManifest) (*ColdRunData, error) {
	s.mu.RLock()
	if m.Header.EventsSegIdx != EventsInlineSegIdx && m.Header.EventsLen > 0 {
		if err := s.validateSegmentRangeLocked(m.Segments, segRange{
			startSegIdx: m.Header.EventsSegIdx,
			offInSeg:    m.Header.EventsOff,
			length:      m.Header.EventsLen,
		}, nil, nil); err != nil {
			s.mu.RUnlock()
			return nil, err
		}
	}
	for _, e := range m.StepDir {
		if err := s.validateSegmentRangeLocked(m.Segments, segRange{
			startSegIdx: e.SegIdx,
			offInSeg:    e.OffsetInSeg,
			length:      e.Len,
		}, nil, nil); err != nil {
			s.mu.RUnlock()
			return nil, err
		}
	}
	s.mu.RUnlock()
	return s.assembleManifestRunUnpinned(m)
}

// DeleteRun accounts for deleting a cold run at loc:
//   - NormalRun: decrements BlockTable[blockID].LiveBytes, enqueues TOMBSTONE,
//     returns deduplicated BlockRefs covering loc plus all on-disk blocks
//     holding any version of runID.
//   - Manifest run: queues owned unreferenced Jumbo blocks onto
//     pendingFreeJumbos (freed only after FlushTombstones makes the tombstone
//     Fdatasync-durable), decrements LiveBytes on the Manifest and unshared
//     DeltaSegment blocks, removes LargeRunBlocks[loc], enqueues TOMBSTONE,
//     and returns deduplicated standard BlockRefs (including all runBlocks for
//     runID).
//
// DeleteRun NEVER performs disk writes or auto-flushes tombstones (and does not
// acquire writeMu so deletes never stall behind concurrent cold Fdatasyncs).
// Callers must flush the WAL first and then invoke FlushTombstones explicitly;
// the returned []TombstoneEntry slice is always nil.
func (s *Store) DeleteRun(runID ulid.ULID, gen uint32, loc ColdLoc) ([]BlockRef, []TombstoneEntry, error) {
	return s.DeleteRunWithLSN(runID, gen, loc, 0)
}

// DeleteRunWithLSN queues a cold tombstone fenced by walLSN (0 = unfenced) so
// FlushTombstonesUpTo and SealActiveBlockUpTo never persist this tombstone or
// free its Jumbo blocks before walLSN is durable in the WAL.
func (s *Store) DeleteRunWithLSN(runID ulid.ULID, gen uint32, loc ColdLoc, walLSN uint64) ([]BlockRef, []TombstoneEntry, error) {
	if err := s.beginOp(); err != nil {
		return nil, nil, err
	}
	defer s.endOp()

	if loc.IsZero() {
		return nil, nil, ErrInvalidColdLoc
	}

	blockID, pageOff, pageCnt, isManifest, blockGen := DecodeColdLoc(loc)

	// If loc is a Manifest not currently tracked in largeRuns (e.g., stale or
	// already-superseded Manifest loc), pin the block for read and read it off
	// s.mu before acquiring s.mu.Lock().
	var fallbackAcct *largeRunAccounting
	if isManifest {
		s.mu.RLock()
		if err := s.checkWritableLocked(); err != nil {
			s.mu.RUnlock()
			return nil, nil, err
		}
		_, inMap := s.largeRuns[loc]
		var (
			fallbackSlot  *blockSlot
			fallbackEpoch uint64
		)
		if !inMap {
			if meta, mok := s.blocks[blockID]; mok && meta.State != BlockFree && !meta.recycling && epochToBlockGen(meta.BlockEpoch) == blockGen {
				meta.readPins.Add(1)
				fallbackSlot = meta
				fallbackEpoch = meta.BlockEpoch
			}
		}
		s.mu.RUnlock()
		if fallbackSlot != nil {
			if m, err := s.readManifest(blockID, fallbackEpoch, pageOff, pageCnt); err == nil {
				fallbackAcct = buildLargeRunAccounting(m.RunID, loc, m.Generation, m.Segments)
			}
			s.unpinBlockForRead(fallbackSlot)
		}
	}

	s.mu.Lock()
	if err := s.checkWritableLocked(); err != nil {
		s.mu.Unlock()
		return nil, nil, err
	}

	var targets []BlockRef
	seen := make(map[BlockRef]struct{})
	addTarget := func(ref BlockRef) {
		if _, ok := seen[ref]; !ok {
			seen[ref] = struct{}{}
			targets = append(targets, ref)
		}
	}

	if !isManifest {
		if meta, ok := s.blocks[blockID]; ok && meta.State != BlockFree && epochToBlockGen(meta.BlockEpoch) == blockGen {
			s.decLiveBytesLocked(blockID, blockGen, pageCnt)
			addTarget(BlockRef{BlockID: blockID, BlockEpoch: meta.BlockEpoch})
		}
	} else {
		acct, inMap := s.largeRuns[loc]
		if !inMap {
			acct = fallbackAcct
		}

		// Step 1: Defer Jumbo freeing until FlushTombstones persists the
		// tombstone with Fdatasync so crashing before FlushTombstones leaves
		// the live Manifest + Jumbo run 100% recoverable.
		if acct != nil {
			for _, jb := range acct.JumboBlocks {
				if !s.isJumboReferencedElsewhereLocked(jb, loc) {
					s.pendingFreeJumbos = append(s.pendingFreeJumbos, pendingFreeJumbo{ref: jb, walLSN: walLSN})
				}
			}
			acct.JumboBlocks = nil
		}

		// Step 2: Atomically decrement LiveBytes and collect target blocks.
		if meta, mok := s.blocks[blockID]; mok && meta.State != BlockFree && epochToBlockGen(meta.BlockEpoch) == blockGen {
			if inMap {
				s.decLiveBytesLocked(blockID, blockGen, pageCnt)
			}
			addTarget(BlockRef{BlockID: blockID, BlockEpoch: meta.BlockEpoch})
		}

		if acct != nil {
			for _, dr := range acct.DeltaRefs {
				if dMeta, dok := s.blocks[dr.BlockID]; dok && dMeta.State != BlockFree && dMeta.BlockEpoch == dr.BlockEpoch {
					if inMap && !s.isDeltaReferencedElsewhereLocked(dr, loc) {
						s.decLiveBytesByEpochLocked(dr.BlockID, dr.BlockEpoch, dr.PageCnt)
					}
					addTarget(BlockRef{BlockID: dr.BlockID, BlockEpoch: dr.BlockEpoch})
				}
			}
			if inMap {
				peer := acct.relocPeer
				delete(s.largeRuns, loc)
				if peer != 0 {
					if peerAcct, pok := s.largeRuns[peer]; pok && peerAcct.relocPeer == loc {
						if acct.isRelocTarget {
							peerBID, _, _, _, peerBGen := DecodeColdLoc(peer)
							if pMeta, pmok := s.blocks[peerBID]; pmok && pMeta.State != BlockFree && epochToBlockGen(pMeta.BlockEpoch) == peerBGen {
								addTarget(BlockRef{BlockID: peerBID, BlockEpoch: pMeta.BlockEpoch})
							}
							for _, pdr := range peerAcct.DeltaRefs {
								if pdMeta, pdok := s.blocks[pdr.BlockID]; pdok && pdMeta.State != BlockFree && pdMeta.BlockEpoch == pdr.BlockEpoch {
									addTarget(BlockRef{BlockID: pdr.BlockID, BlockEpoch: pdr.BlockEpoch})
								}
							}
						}
						peerAcct.relocPeer = 0
						delete(s.largeRuns, peer)
					}
				}
			}
		}
	}

	// Include every non-recycled standard block holding ANY version of runID
	// (including superseded generations and concurrent defrag copies).
	if owned, ok := s.runBlocks[runID]; ok {
		if len(owned.extra) == 0 {
			addTarget(owned.first)
		} else {
			extra := make([]BlockRef, 0, owned.len())
			extra = append(extra, owned.first)
			extra = append(extra, owned.extra...)
			sort.Slice(extra, func(i, j int) bool {
				if extra[i].BlockID != extra[j].BlockID {
					return extra[i].BlockID < extra[j].BlockID
				}
				return extra[i].BlockEpoch < extra[j].BlockEpoch
			})
			for _, ref := range extra {
				addTarget(ref)
			}
		}
	}

	s.pendingTombstones = append(s.pendingTombstones, TombstoneEntry{
		RunID:      runID,
		Generation: gen,
		WALlsn:     walLSN,
	})
	s.mu.Unlock()
	return targets, nil, nil
}

// PendingTombstones returns the number of queued, not-yet-flushed tombstone
// entries awaiting an explicit FlushTombstones call.
func (s *Store) PendingTombstones() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.pendingTombstones)
}

// FlushTombstones persists all queued TombstoneEntries as RecTombstoneBatch
// records in the active write-block with Fdatasync, frees any deferred Jumbo
// blocks once the tombstones are durable, and returns the exact entries
// durably flushed.
func (s *Store) FlushTombstones() ([]TombstoneEntry, error) {
	return s.flushTombstonesWithFence(0, false)
}

// FlushTombstonesUpTo persists only queued TombstoneEntries whose WALlsn == 0
// or WALlsn <= maxWALlsn, frees only their corresponding deferred Jumbo blocks,
// and leaves any tombstones with WALlsn > maxWALlsn queued in memory.
func (s *Store) FlushTombstonesUpTo(maxWALlsn uint64) ([]TombstoneEntry, error) {
	return s.flushTombstonesWithFence(maxWALlsn, true)
}

func (s *Store) flushTombstonesWithFence(maxWALlsn uint64, hasLimit bool) ([]TombstoneEntry, error) {
	if err := s.beginOp(); err != nil {
		return nil, err
	}
	defer s.endOp()

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := s.checkWritable(); err != nil {
		return nil, err
	}
	return s.flushTombstonesUpToWriteLocked(maxWALlsn, hasLimit)
}

func (s *Store) recordRunBlockLocked(runID ulid.ULID, ref BlockRef) {
	set, exists := s.runBlocks[runID]
	if !exists {
		s.runBlocks[runID] = runBlockSet{first: ref}
		s.blockRuns[ref.BlockID] = append(s.blockRuns[ref.BlockID], runID)
		return
	}
	if set.add(ref) {
		s.runBlocks[runID] = set
		s.blockRuns[ref.BlockID] = append(s.blockRuns[ref.BlockID], runID)
	}
}

func (s *Store) pruneBlockRunsLocked(blockID uint32, oldEpoch uint64) {
	runIDs, ok := s.blockRuns[blockID]
	if !ok {
		return
	}
	ref := BlockRef{BlockID: blockID, BlockEpoch: oldEpoch}
	for _, runID := range runIDs {
		if set, exists := s.runBlocks[runID]; exists {
			if set.remove(ref) {
				delete(s.runBlocks, runID)
			} else {
				s.runBlocks[runID] = set
			}
		}
	}
	delete(s.blockRuns, blockID)
}

// HasOnDiskBlocks reports whether any non-recycled standard block currently
// holds any version (RecNormalRun, RecManifest, or RecDeltaSegment) of runID.
func (s *Store) HasOnDiskBlocks(runID ulid.ULID) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.runBlocks[runID]
	return ok
}

// RunBlockRefs returns a sorted copy of all non-recycled standard BlockRefs
// currently holding any version of runID.
func (s *Store) RunBlockRefs(runID ulid.ULID) []BlockRef {
	s.mu.RLock()
	defer s.mu.RUnlock()
	set, ok := s.runBlocks[runID]
	if !ok {
		return nil
	}
	out := make([]BlockRef, 0, set.len())
	out = append(out, set.first)
	out = append(out, set.extra...)
	if len(out) > 1 {
		sort.Slice(out, func(i, j int) bool {
			if out[i].BlockID != out[j].BlockID {
				return out[i].BlockID < out[j].BlockID
			}
			return out[i].BlockEpoch < out[j].BlockEpoch
		})
	}
	return out
}

func (s *Store) recordTombstoneBatchLocked(blockID uint32, blockEpoch uint64, entries []TombstoneEntry) {
	ref := BlockRef{BlockID: blockID, BlockEpoch: blockEpoch}
	for _, te := range entries {
		set, exists := s.runTombBlocks[te.RunID]
		if !exists {
			s.runTombBlocks[te.RunID] = runTombSet{first: tombBlockGen{ref: ref, gen: te.Generation}}
			s.blockTombRuns[blockID] = append(s.blockTombRuns[blockID], te.RunID)
			continue
		}
		if set.upsert(ref, te.Generation) {
			s.blockTombRuns[blockID] = append(s.blockTombRuns[blockID], te.RunID)
		}
		s.runTombBlocks[te.RunID] = set
	}
}

func (s *Store) pruneBlockTombstonesLocked(blockID uint32, oldEpoch uint64) {
	runIDs, ok := s.blockTombRuns[blockID]
	if !ok {
		return
	}
	ref := BlockRef{BlockID: blockID, BlockEpoch: oldEpoch}
	for _, runID := range runIDs {
		if set, exists := s.runTombBlocks[runID]; exists {
			if set.remove(ref) {
				delete(s.runTombBlocks, runID)
			} else {
				s.runTombBlocks[runID] = set
			}
		}
	}
	delete(s.blockTombRuns, blockID)
}

// MaxTombstoneGen returns the highest generation among all pending (unflushed)
// and live on-disk cold tombstones for runID, or 0 if no active cold tombstone
// exists for runID.
func (s *Store) MaxTombstoneGen(runID ulid.ULID) uint32 {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var maxGen uint32
	for _, te := range s.pendingTombstones {
		if te.RunID == runID && te.Generation > maxGen {
			maxGen = te.Generation
		}
	}
	if set, ok := s.runTombBlocks[runID]; ok {
		if g := set.maxGen(); g > maxGen {
			maxGen = g
		}
	}
	return maxGen
}

func (s *Store) drainPendingFreeJumbosWriteLocked(eligible []pendingFreeJumbo) error {
	for _, pj := range eligible {
		s.mu.RLock()
		referenced := s.isJumboReferencedAnyLocked(pj.ref)
		s.mu.RUnlock()

		if !referenced {
			if err := s.freeJumboBlockWriteLocked(pj.ref); err != nil {
				return err
			}
		}

		s.mu.Lock()
		for i, cur := range s.pendingFreeJumbos {
			if cur == pj {
				copy(s.pendingFreeJumbos[i:], s.pendingFreeJumbos[i+1:])
				s.pendingFreeJumbos[len(s.pendingFreeJumbos)-1] = pendingFreeJumbo{}
				s.pendingFreeJumbos = s.pendingFreeJumbos[:len(s.pendingFreeJumbos)-1]
				break
			}
		}
		s.mu.Unlock()
	}
	return nil
}

// writeTombstonePagesWriteLocked writes entries as coalesced 1-page
// RecTombstoneBatch records into the active block off s.mu, calling
// onCommittedLocked atomically under s.mu.Lock() for each durable chunk.
// Caller must hold writeMu.Lock() and must NOT hold s.mu.
func (s *Store) writeTombstonePagesWriteLocked(
	entries []TombstoneEntry,
	onCommittedLocked func(blockID uint32, blockEpoch uint64, committed []TombstoneEntry),
) error {
	for off := 0; off < len(entries); {
		s.mu.RLock()
		activeID := s.activeBlockID
		activeCursor := s.activeCursor
		activeEntryCnt := len(s.activeEntries)
		s.mu.RUnlock()

		// Ensure active block has space for at least 1 tombstone page.
		if activeID != 0 {
			neededFooter := footerPagesForEntries(activeEntryCnt + 1)
			if int(activeCursor)+1 > BlockPages-int(neededFooter) {
				if err := s.sealActiveBlockWriteLocked(); err != nil {
					return err
				}
				activeID = 0
			}
		}
		if activeID == 0 {
			if err := s.initStandardBlockWriteLocked(); err != nil {
				return err
			}
			s.mu.RLock()
			activeCursor = s.activeCursor
			activeEntryCnt = len(s.activeEntries)
			s.mu.RUnlock()
		}

		var specs []batchRecordSpec
		chunkStart := off
		chunkEnd := off
		for chunkEnd < len(entries) && len(specs)*PageSize+PageSize <= coldBatchWriteMaxBytes {
			nextPages := len(specs) + 1
			neededFooter := footerPagesForEntries(activeEntryCnt + nextPages)
			if int(activeCursor)+nextPages > BlockPages-int(neededFooter) {
				break
			}
			pageEnd := chunkEnd + MaxTombstonesPerPage
			if pageEnd > len(entries) {
				pageEnd = len(entries)
			}
			payload := encodeTombstoneBatch(entries[chunkEnd:pageEnd])
			specs = append(specs, batchRecordSpec{
				recType:        RecTombstoneBatch,
				payload:        payload,
				pageCnt:        1,
				countLiveBytes: false,
			})
			chunkEnd = pageEnd
		}

		chunkEntries := entries[chunkStart:chunkEnd]
		_, err := s.flushStandardBatchChunkWriteLocked(specs, func(blockID uint32, blockEpoch uint64, _ []batchRecordResult) {
			s.recordTombstoneBatchLocked(blockID, blockEpoch, chunkEntries)
			if onCommittedLocked != nil {
				onCommittedLocked(blockID, blockEpoch, chunkEntries)
			}
		})
		if err != nil {
			return err
		}
		off = chunkEnd
	}
	return nil
}

func (s *Store) flushTombstonesWriteLocked() ([]TombstoneEntry, error) {
	return s.flushTombstonesUpToWriteLocked(0, false)
}

func (s *Store) flushTombstonesUpToWriteLocked(maxWALlsn uint64, hasLimit bool) ([]TombstoneEntry, error) {
	s.mu.RLock()
	// Snapshot eligible pending tombstones AND eligible deferred Jumbo frees
	// under the same RLock so a Jumbo is never freed before its own tombstone
	// is durably flushed, and tombstones with WALlsn > maxWALlsn stay buffered.
	var toFlush []TombstoneEntry
	for _, te := range s.pendingTombstones {
		if !hasLimit || te.WALlsn == 0 || te.WALlsn <= maxWALlsn {
			toFlush = append(toFlush, te)
		}
	}
	var eligibleJumbos []pendingFreeJumbo
	for _, pj := range s.pendingFreeJumbos {
		if !hasLimit || pj.walLSN == 0 || pj.walLSN <= maxWALlsn {
			eligibleJumbos = append(eligibleJumbos, pj)
		}
	}
	s.mu.RUnlock()

	if len(toFlush) == 0 && len(eligibleJumbos) == 0 {
		return nil, nil
	}

	var flushed []TombstoneEntry
	if len(toFlush) > 0 {
		flushed = make([]TombstoneEntry, 0, len(toFlush))
		err := s.writeTombstonePagesWriteLocked(toFlush, func(_ uint32, _ uint64, committed []TombstoneEntry) {
			// Remove only the exact committed entries from s.pendingTombstones
			// (preserving order and keeping any entries with WALlsn > maxWALlsn
			// or concurrently appended entries intact).
			for _, cte := range committed {
				for i, cur := range s.pendingTombstones {
					if cur == cte {
						copy(s.pendingTombstones[i:], s.pendingTombstones[i+1:])
						s.pendingTombstones[len(s.pendingTombstones)-1] = TombstoneEntry{}
						s.pendingTombstones = s.pendingTombstones[:len(s.pendingTombstones)-1]
						break
					}
				}
			}
			flushed = append(flushed, committed...)
		})
		if err != nil {
			return flushed, err
		}
	}
	if len(eligibleJumbos) > 0 {
		if err := s.drainPendingFreeJumbosWriteLocked(eligibleJumbos); err != nil {
			return flushed, err
		}
	}
	return flushed, nil
}

// hasValidRecordAfterLocked probes pages (failedPageOff+1)..(BlockPages-1)
// (within size) for any valid, CRC32C-verified record belonging to blockEpoch
// that was written in a strictly later write than failedPageOff.
//
// Records stamped with batchCount > 1 and batchFirst <= failedPageOff belong to
// the SAME uncommitted coalesced batch Pwrite (WriteRunsBatch or batched defrag)
// that tore at failedPageOff under PowerLossReorderSubset, so they are skipped
// rather than mistaken for mid-block bit-rot.
func (s *Store) hasValidRecordAfterLocked(f sys.File, size int64, blockEpoch uint64, failedPageOff int) (bool, error) {
	pBuf := make([]byte, PageSize)
	for p := failedPageOff + 1; p < BlockPages && int64(p+1)*PageSize <= size; p++ {
		nr, err := s.io.Pread(f, pBuf, int64(p)*PageSize)
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return false, err
		}
		if nr != PageSize {
			break
		}
		rh, err := decodeRecordHeader(pBuf)
		if err != nil || rh.BlockEpoch != blockEpoch || rh.PageCount == 0 {
			continue
		}
		if p+int(rh.PageCount) > BlockPages || int64(p+int(rh.PageCount))*PageSize > size {
			continue
		}
		full := pBuf
		if rh.PageCount > 1 {
			full = make([]byte, int(rh.PageCount)*PageSize)
			copy(full[:PageSize], pBuf)
			extra := int(rh.PageCount-1) * PageSize
			nr2, err := s.io.Pread(f, full[PageSize:], int64(p+1)*PageSize)
			if err != nil {
				if errors.Is(err, io.EOF) {
					continue
				}
				return false, err
			}
			if nr2 != extra {
				continue
			}
		}
		if vrh, _, err := verifyRecordFrame(full); err == nil {
			batchFirst, batchCount := unpackBatchReserved(vrh.Reserved)
			if batchCount > 1 && batchFirst >= 1 && int(batchFirst) <= failedPageOff {
				// Surviving record from the same uncommitted torn batch; skip past it.
				p += int(vrh.PageCount) - 1
				continue
			}
			return true, nil
		}
	}
	return false, nil
}

// Recover scans all blk-*.dat files in FileStore, rebuilds BlockTable and
// LargeRunBlocks, verifies sealed footers, forward-scans unsealed active blocks
// (failing closed with ErrCorruptData on mid-block corruption and cleanly
// truncating any genuine torn tail), reconciles tombstones, records complete
// per-run block ownership (runBlocks) and TombstoneTargets, and reclaims any
// orphan Jumbo blocks whose Manifest never committed before a crash.
func (s *Store) Recover() (*RecoveredState, error) {
	if err := s.beginOp(); err != nil {
		return nil, err
	}
	defer s.endOp()

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, ErrStoreClosed
	}
	if s.halted.Load() {
		return nil, ErrColdHalted
	}

	// Close any stale open handles from before recovery.
	s.handleMu.Lock()
	for id, h := range s.handles {
		_ = h.file.Close()
		delete(s.handles, id)
	}
	s.handleMu.Unlock()

	names, err := s.fs.List()
	if err != nil {
		return nil, err
	}

	s.blocks = make(map[uint32]*blockSlot)
	s.largeRuns = make(map[ColdLoc]*largeRunAccounting)
	s.freeBlocks = nil
	s.recycledMaxEpoch = make(map[uint32]uint64)
	s.runBlocks = make(map[ulid.ULID]runBlockSet)
	s.blockRuns = make(map[uint32][]ulid.ULID)
	s.runTombBlocks = make(map[ulid.ULID]runTombSet)
	s.blockTombRuns = make(map[uint32][]ulid.ULID)
	s.nextBlockID = 1
	s.activeBlockID = 0
	s.activeCursor = 0
	s.activeEntries = nil
	s.activeMaxWriteSeq = 0
	s.pendingTombstones = nil
	s.pendingFreeJumbos = nil

	type recCand struct {
		blockID    uint32
		blockEpoch uint64
		entry      FooterEntry
		writeSeq   uint64
		hasSeq     bool
	}
	type unsealedCand struct {
		blockID     uint32
		cursor      uint16
		entries     []FooterEntry
		maxWriteSeq uint64
	}
	type corruptJumboInfo struct {
		epoch uint64
	}

	var (
		jumboBlocks       []BlockHeader
		jumboHeaders      = make(map[uint32]BlockHeader)
		jumboSizeOK       = make(map[uint32]bool)
		corruptJumbos     = make(map[uint32]corruptJumboInfo)
		uncommittedOrFree = make(map[uint32]struct{})
		allRecords        []recCand
		tombstones        = make(map[ulid.ULID]uint32)
		unsealed          []unsealedCand
		maxWriteSeq       uint64
		res               = &RecoveredState{
			LiveRuns:         make(map[ulid.ULID]RecoveredRun),
			Tombstones:       tombstones,
			TombstoneTargets: make(map[ulid.ULID][]BlockRef),
		}
	)

	applyTombstones := func(blockID uint32, blockEpoch uint64, entries []TombstoneEntry) {
		s.recordTombstoneBatchLocked(blockID, blockEpoch, entries)
		for _, te := range entries {
			if prev, ok := tombstones[te.RunID]; !ok || te.Generation > prev {
				tombstones[te.RunID] = te.Generation
			}
		}
	}

	// Phase 1: Scan all block files, deferring torn/corrupt Jumbo candidates
	// and <PageSize uncommitted files to Phase 2 so we only fail closed if a
	// committed RecManifest actually references them.
	for _, name := range names {
		blockID, ok := parseBlockFileName(name)
		if !ok {
			continue
		}
		if blockID >= s.nextBlockID {
			s.nextBlockID = blockID + 1
		}

		h, err := s.acquireHandle(blockID)
		if err != nil {
			return nil, err
		}
		size, err := h.file.Size()
		if err != nil {
			s.releaseHandle(h)
			return nil, err
		}
		if size < PageSize {
			// Uncommitted brand-new block file (0-byte or partial header before
			// Page 0 was durable); reset cleanly in Phase 2 unless referenced.
			s.releaseHandle(h)
			uncommittedOrFree[blockID] = struct{}{}
			continue
		}

		page0 := make([]byte, PageSize)
		n, err := s.io.Pread(h.file, page0, 0)
		if err != nil && !errors.Is(err, io.EOF) {
			s.releaseHandle(h)
			return nil, err
		}
		var hdr BlockHeader
		headerOK := n == PageSize
		if headerOK {
			hdr, err = decodeBlockHeader(page0)
			if err != nil || hdr.BlockID != blockID || hdr.BlockEpoch == 0 {
				headerOK = false
			}
		}
		if !headerOK {
			if size < 2*PageSize {
				// Uncommitted brand-new or recycling block whose Page 0 tore
				// before Page 1 was written.
				s.releaseHandle(h)
				uncommittedOrFree[blockID] = struct{}{}
				continue
			}
			// size >= 2*PageSize with corrupt/torn Page 0: inspect Page 1.
			page1 := make([]byte, PageSize)
			n1, err1 := s.io.Pread(h.file, page1, PageSize)
			if err1 != nil && !errors.Is(err1, io.EOF) {
				s.releaseHandle(h)
				return nil, err1
			}
			s.releaseHandle(h)
			if n1 == PageSize {
				if page1[0] == recordMagic[0] && page1[1] == recordMagic[1] &&
					page1[2] == recordMagic[2] && page1[3] == recordMagic[3] {
					// Committed standard block whose Page 0 suffered bit-rot.
					return nil, ErrCorruptData
				}
				if size == 2*PageSize {
					allZero := true
					for _, b := range page1 {
						if b != 0 {
							allZero = false
							break
						}
					}
					if allZero {
						// Uncommitted initStandardBlockWriteLocked (8 KiB Page 0 + zeroed Page 1).
						uncommittedOrFree[blockID] = struct{}{}
						continue
					}
				}
			}
			// Non-recordMagic data pages with torn/corrupt Page 0: either an
			// uncommitted in-flight Jumbo write whose data pages hit disk before
			// Page 0 under PowerLossReorderSubset, or a committed Jumbo with
			// Page-0 bit-rot. Park for Phase 2 Manifest cross-check.
			corruptJumbos[blockID] = corruptJumboInfo{epoch: 0}
			continue
		}

		// Case 1: Jumbo block.
		if hdr.Flags&FlagBlockJumbo != 0 {
			if hdr.Flags != FlagBlockJumbo || hdr.PayloadLen > JumboUsableBytes ||
				hdr.StepSpanCount == 0 || hdr.StepSpanSeq >= hdr.StepSpanCount {
				s.releaseHandle(h)
				corruptJumbos[blockID] = corruptJumboInfo{epoch: hdr.BlockEpoch}
				continue
			}
			alignedPayload := int64(0)
			if hdr.PayloadLen > 0 {
				alignedPayload = int64(alignUpPage(int(hdr.PayloadLen)))
			}
			if size < int64(PageSize)+alignedPayload {
				// Truncated Jumbo payload; defer to Phase 2 Manifest cross-check.
				s.releaseHandle(h)
				corruptJumbos[blockID] = corruptJumboInfo{epoch: hdr.BlockEpoch}
				continue
			}
			// Verify PayloadCRC32C in bounded 256 KiB 4 KiB-aligned chunks so
			// torn uncommitted Jumbo payloads are parked in corruptJumbos
			// rather than causing startup failures if unreferenced.
			crcOK := true
			if hdr.PayloadLen > 0 {
				const verifyChunkBytes = 256 << 10
				bufSize := alignedPayload
				if bufSize > verifyChunkBytes {
					bufSize = verifyChunkBytes
				}
				vBuf := make([]byte, bufSize)
				var gotCRC uint32
				remainingPayload := int64(hdr.PayloadLen)
				for off := int64(0); off < alignedPayload; {
					chunk := alignedPayload - off
					if chunk > int64(len(vBuf)) {
						chunk = int64(len(vBuf))
					}
					nr, rErr := s.io.Pread(h.file, vBuf[:chunk], int64(PageSize)+off)
					if rErr != nil && !errors.Is(rErr, io.EOF) {
						s.releaseHandle(h)
						return nil, rErr
					}
					if int64(nr) != chunk {
						crcOK = false
						break
					}
					hashLen := chunk
					if hashLen > remainingPayload {
						hashLen = remainingPayload
					}
					if hashLen > 0 {
						gotCRC = crc32.Update(gotCRC, crc32cTable, vBuf[:hashLen])
						remainingPayload -= hashLen
					}
					off += chunk
				}
				if crcOK && gotCRC != hdr.PayloadCRC32C {
					crcOK = false
				}
			} else if hdr.PayloadCRC32C != crc32c(nil) {
				crcOK = false
			}
			s.releaseHandle(h)
			if !crcOK {
				corruptJumbos[blockID] = corruptJumboInfo{epoch: hdr.BlockEpoch}
				continue
			}
			jumboBlocks = append(jumboBlocks, hdr)
			jumboHeaders[blockID] = hdr
			jumboSizeOK[blockID] = true
			s.blocks[blockID] = &blockSlot{
				BlockMeta: BlockMeta{
					BlockID:    blockID,
					State:      BlockJumbo,
					BlockEpoch: hdr.BlockEpoch,
					CreatedSec: hdr.CreatedSec,
					OwnerRunID: hdr.RunID,
					OwnerGen:   hdr.Generation,
					LiveBytes:  uint32(PageSize + int(alignedPayload)),
				},
			}
			continue
		}

		// Case 2: Sealed standard block — read ONLY Page 1023 (+ remaining footer pages).
		if hdr.Flags&FlagBlockSealed != 0 {
			if hdr.Flags != FlagBlockSealed {
				s.releaseHandle(h)
				return nil, ErrCorruptData
			}
			res.SealedBlocksScanned++
			if size < BlockSize {
				s.releaseHandle(h)
				return nil, ErrCorruptData
			}
			page1023 := make([]byte, PageSize)
			n, err := s.io.Pread(h.file, page1023, int64(BlockPages-1)*PageSize)
			if err != nil || n != PageSize {
				s.releaseHandle(h)
				if err != nil && !errors.Is(err, io.EOF) {
					return nil, err
				}
				return nil, ErrCorruptData
			}
			bt, err := decodeBlockTrailer(page1023)
			if err != nil || bt.BlockEpoch != hdr.BlockEpoch {
				s.releaseHandle(h)
				return nil, ErrCorruptData
			}
			if bt.MaxWriteSeq > maxWriteSeq {
				maxWriteSeq = bt.MaxWriteSeq
			}
			footerBuf := page1023
			if bt.FooterPageCount > 1 {
				extra := int(bt.FooterPageCount-1) * PageSize
				footerBuf = make([]byte, int(bt.FooterPageCount)*PageSize)
				startPage := BlockPages - int(bt.FooterPageCount)
				n2, err := s.io.Pread(h.file, footerBuf[:extra], int64(startPage)*PageSize)
				if err != nil || n2 != extra {
					s.releaseHandle(h)
					if err != nil && !errors.Is(err, io.EOF) {
						return nil, err
					}
					return nil, ErrCorruptData
				}
				copy(footerBuf[extra:], page1023)
			}
			entries, err := decodeFooterEntries(footerBuf, bt)
			if err != nil {
				s.releaseHandle(h)
				return nil, ErrCorruptData
			}
			s.releaseHandle(h)

			s.blocks[blockID] = &blockSlot{
				BlockMeta: BlockMeta{
					BlockID:    blockID,
					State:      BlockSealed,
					BlockEpoch: hdr.BlockEpoch,
					CreatedSec: hdr.CreatedSec,
				},
			}
			for _, e := range entries {
				if e.RecordType == RecTombstoneBatch {
					_, payload, err := s.readRecordFrameLocked(blockID, hdr.BlockEpoch, e.PageOff, e.PageCnt)
					if err != nil {
						return nil, err
					}
					ts, err := decodeTombstoneBatch(payload)
					if err != nil {
						return nil, err
					}
					applyTombstones(blockID, hdr.BlockEpoch, ts)
					continue
				}
				allRecords = append(allRecords, recCand{
					blockID:    blockID,
					blockEpoch: hdr.BlockEpoch,
					entry:      e,
				})
			}
			continue
		}

		// Case 3: Unsealed standard block — recycled empty block or active block
		// requiring forward scan from Page 1.
		if hdr.Flags != 0 {
			s.releaseHandle(h)
			return nil, ErrCorruptData
		}
		if size == PageSize {
			s.releaseHandle(h)
			meta := &blockSlot{
				BlockMeta: BlockMeta{
					BlockID:    blockID,
					State:      BlockFree,
					BlockEpoch: hdr.BlockEpoch,
				},
			}
			s.blocks[blockID] = meta
			if hdr.BlockEpoch >= MaxBlockGen {
				if err := s.retireBlockLocked(meta, hdr.BlockEpoch); err != nil {
					return nil, err
				}
			} else {
				s.freeBlocks = append(s.freeBlocks, blockID)
			}
			continue
		}

		res.UnsealedBlocksScanned++
		var (
			pageOff     uint16 = 1
			entries     []FooterEntry
			blockMaxSeq uint64
			stoppedBad  bool
		)
		for int64(pageOff+1)*PageSize <= size && int(pageOff) < BlockPages {
			pBuf := make([]byte, PageSize)
			nr, err := s.io.Pread(h.file, pBuf, int64(pageOff)*PageSize)
			if err != nil || nr != PageSize {
				if err != nil && !errors.Is(err, io.EOF) {
					s.releaseHandle(h)
					return nil, err
				}
				stoppedBad = true
				break
			}
			rh, err := decodeRecordHeader(pBuf)
			if err != nil || rh.BlockEpoch != hdr.BlockEpoch {
				stoppedBad = true
				break
			}
			if int(pageOff)+int(rh.PageCount) > BlockPages || int64(pageOff+rh.PageCount)*PageSize > size {
				stoppedBad = true
				break
			}
			full := pBuf
			if rh.PageCount > 1 {
				full = make([]byte, int(rh.PageCount)*PageSize)
				copy(full[:PageSize], pBuf)
				extra := int(rh.PageCount-1) * PageSize
				nr2, err := s.io.Pread(h.file, full[PageSize:], int64(pageOff+1)*PageSize)
				if err != nil || nr2 != extra {
					if err != nil && !errors.Is(err, io.EOF) {
						s.releaseHandle(h)
						return nil, err
					}
					stoppedBad = true
					break
				}
			}
			vrh, payload, err := verifyRecordFrame(full)
			if err != nil {
				stoppedBad = true
				break
			}
			if vrh.RecordType == RecTombstoneBatch {
				ts, err := decodeTombstoneBatch(payload)
				if err != nil {
					stoppedBad = true
					break
				}
				applyTombstones(blockID, hdr.BlockEpoch, ts)
			}
			fe := FooterEntry{
				RunID:      vrh.RunID,
				PageOff:    pageOff,
				PageCnt:    vrh.PageCount,
				RecordType: vrh.RecordType,
				Flags:      vrh.Flags,
				Generation: vrh.Generation,
			}
			entries = append(entries, fe)
			if vrh.WriteSeq > blockMaxSeq {
				blockMaxSeq = vrh.WriteSeq
			}
			if vrh.WriteSeq > maxWriteSeq {
				maxWriteSeq = vrh.WriteSeq
			}
			if vrh.RecordType != RecTombstoneBatch {
				allRecords = append(allRecords, recCand{
					blockID:    blockID,
					blockEpoch: hdr.BlockEpoch,
					entry:      fe,
					writeSeq:   vrh.WriteSeq,
					hasSeq:     true,
				})
			}
			pageOff += vrh.PageCount
		}
		if stoppedBad {
			hasLater, probeErr := s.hasValidRecordAfterLocked(h.file, size, hdr.BlockEpoch, int(pageOff))
			if probeErr != nil {
				s.releaseHandle(h)
				return nil, probeErr
			}
			if hasLater {
				s.releaseHandle(h)
				return nil, ErrCorruptData
			}
		}
		if len(entries) > 0 {
			validBytes := int64(pageOff) * PageSize
			if validBytes < size {
				if err := s.io.Truncate(h.file, validBytes); err != nil {
					s.releaseHandle(h)
					return nil, s.latchHalt(err)
				}
			}
			// Re-dirty all valid pages [0 .. validBytes) in 256 KiB 4 KiB-aligned
			// chunks via Pwrite + Fdatasync before Recover returns. Adopting an
			// unsealed block from OS page cache after a kill or failed Fdatasync
			// (Linux fsyncgate) without re-dirtying and syncing would lose those
			// runs on a subsequent power loss once WAL segments are reclaimed.
			const redirtyChunkBytes = 256 << 10
			bufSize := validBytes
			if bufSize > redirtyChunkBytes {
				bufSize = redirtyChunkBytes
			}
			redirtyBuf := make([]byte, bufSize)
			for off := int64(0); off < validBytes; {
				chunk := validBytes - off
				if chunk > int64(len(redirtyBuf)) {
					chunk = int64(len(redirtyBuf))
				}
				nr, rErr := s.io.Pread(h.file, redirtyBuf[:chunk], off)
				if rErr != nil || int64(nr) != chunk {
					s.releaseHandle(h)
					if rErr != nil && !errors.Is(rErr, io.EOF) {
						return nil, rErr
					}
					return nil, ErrCorruptData
				}
				if err := s.pwriteFull(h.file, redirtyBuf[:chunk], off); err != nil {
					s.releaseHandle(h)
					return nil, err
				}
				off += chunk
			}
			if err := s.io.Fdatasync(h.file); err != nil {
				s.releaseHandle(h)
				return nil, s.latchHalt(err)
			}
		}
		s.releaseHandle(h)

		if len(entries) == 0 {
			// Recycle & truncate unsealed size > PageSize block with 0 valid records.
			meta := &blockSlot{
				BlockMeta: BlockMeta{
					BlockID:    blockID,
					State:      BlockActive,
					BlockEpoch: hdr.BlockEpoch,
					CreatedSec: hdr.CreatedSec,
				},
			}
			s.blocks[blockID] = meta
			if _, err := s.recycleBlockLocked(meta); err != nil {
				return nil, err
			}
		} else {
			s.blocks[blockID] = &blockSlot{
				BlockMeta: BlockMeta{
					BlockID:    blockID,
					State:      BlockActive,
					BlockEpoch: hdr.BlockEpoch,
					CreatedSec: hdr.CreatedSec,
				},
			}
			unsealed = append(unsealed, unsealedCand{
				blockID:     blockID,
				cursor:      pageOff,
				entries:     entries,
				maxWriteSeq: blockMaxSeq,
			})
		}
	}

	// Keep highest-ID unsealed block as activeBlock; seal any older unsealed blocks.
	if len(unsealed) > 0 {
		sort.Slice(unsealed, func(i, j int) bool { return unsealed[i].blockID < unsealed[j].blockID })
		for i := 0; i < len(unsealed)-1; i++ {
			u := unsealed[i]
			s.activeBlockID = u.blockID
			s.activeCursor = u.cursor
			s.activeEntries = u.entries
			s.activeMaxWriteSeq = u.maxWriteSeq
			if err := s.sealActiveBlockLocked(); err != nil {
				return nil, err
			}
		}
		last := unsealed[len(unsealed)-1]
		s.activeBlockID = last.blockID
		s.activeCursor = last.cursor
		s.activeEntries = last.entries
		s.activeMaxWriteSeq = last.maxWriteSeq
	}

	// Record complete per-run on-disk block ownership (runBlocks) for EVERY
	// valid RecNormalRun, RecManifest, and RecDeltaSegment across every
	// non-free block (regardless of generation or tombstone presence), and
	// populate TombstoneTargets for already-tombstoned runs.
	tombTargetSeen := make(map[ulid.ULID]map[BlockRef]struct{})
	for i := range allRecords {
		rc := allRecords[i]
		bm, ok := s.blocks[rc.blockID]
		if !ok || bm.State == BlockFree || bm.BlockEpoch != rc.blockEpoch {
			continue
		}
		ref := BlockRef{BlockID: rc.blockID, BlockEpoch: rc.blockEpoch}
		if rc.entry.RecordType == RecNormalRun || rc.entry.RecordType == RecManifest || rc.entry.RecordType == RecDeltaSegment {
			s.recordRunBlockLocked(rc.entry.RunID, ref)
		}
		if tGen, deleted := tombstones[rc.entry.RunID]; deleted && rc.entry.Generation <= tGen {
			seenMap := tombTargetSeen[rc.entry.RunID]
			if seenMap == nil {
				seenMap = make(map[BlockRef]struct{})
				tombTargetSeen[rc.entry.RunID] = seenMap
			}
			if _, dup := seenMap[ref]; !dup {
				seenMap[ref] = struct{}{}
				res.TombstoneTargets[rc.entry.RunID] = append(res.TombstoneTargets[rc.entry.RunID], ref)
			}
		}
	}

	// Collect ALL non-tombstoned RecNormalRun / RecManifest candidates per RunID
	// so that if an aborted DeltaSegment relocation leaves a newer RecManifest
	// pointing to a stale/recycled block epoch, recovery falls back cleanly to
	// the next-highest valid candidate instead of losing the run and reclaiming
	// its Jumbo blocks.
	resolveWriteSeq := func(rc *recCand) (uint64, error) {
		if rc.hasSeq {
			return rc.writeSeq, nil
		}
		h, err := s.acquireHandle(rc.blockID)
		if err != nil {
			return 0, err
		}
		defer s.releaseHandle(h)
		p0 := make([]byte, PageSize)
		n, err := s.io.Pread(h.file, p0, int64(rc.entry.PageOff)*PageSize)
		if err != nil || n != PageSize {
			if err != nil && !errors.Is(err, io.EOF) {
				return 0, err
			}
			return 0, ErrCorruptData
		}
		rh, err := decodeRecordHeader(p0)
		if err != nil {
			return 0, err
		}
		if rh.BlockEpoch != rc.blockEpoch {
			return 0, ErrCorruptData
		}
		rc.writeSeq = rh.WriteSeq
		rc.hasSeq = true
		if rh.WriteSeq > maxWriteSeq {
			maxWriteSeq = rh.WriteSeq
		}
		return rc.writeSeq, nil
	}

	candsByRun := make(map[ulid.ULID][]recCand)
	for i := range allRecords {
		rc := allRecords[i]
		if rc.entry.RecordType != RecNormalRun && rc.entry.RecordType != RecManifest {
			continue
		}
		if tGen, deleted := tombstones[rc.entry.RunID]; deleted && rc.entry.Generation <= tGen {
			continue
		}
		candsByRun[rc.entry.RunID] = append(candsByRun[rc.entry.RunID], rc)
	}

	// Sort each run's candidates descending by (Generation, WriteSeq, BlockID, PageOff),
	// resolving WriteSeq lazily only when multiple candidates tie on Generation
	// across different blocks.
	for runID, cands := range candsByRun {
		if len(cands) <= 1 {
			continue
		}
		sort.Slice(cands, func(i, j int) bool {
			if cands[i].entry.Generation != cands[j].entry.Generation {
				return cands[i].entry.Generation > cands[j].entry.Generation
			}
			if cands[i].blockID != cands[j].blockID {
				return cands[i].blockID > cands[j].blockID
			}
			return cands[i].entry.PageOff > cands[j].entry.PageOff
		})
		for start := 0; start < len(cands); {
			end := start + 1
			multiBlock := false
			for end < len(cands) && cands[end].entry.Generation == cands[start].entry.Generation {
				if cands[end].blockID != cands[start].blockID {
					multiBlock = true
				}
				end++
			}
			if multiBlock {
				for k := start; k < end; k++ {
					if _, err := resolveWriteSeq(&cands[k]); err != nil {
						return nil, err
					}
				}
				sub := cands[start:end]
				sort.Slice(sub, func(i, j int) bool {
					if sub[i].writeSeq != sub[j].writeSeq {
						return sub[i].writeSeq > sub[j].writeSeq
					}
					if sub[i].blockID != sub[j].blockID {
						return sub[i].blockID > sub[j].blockID
					}
					return sub[i].entry.PageOff > sub[j].entry.PageOff
				})
			}
			start = end
		}
		candsByRun[runID] = cands
	}
	s.nextWriteSeq = maxWriteSeq

	// Phase 2: Reconstruct LiveBytes, LargeRunBlocks (keyed by ColdLoc), and
	// referenced Jumbo blocks by picking the highest-ranked valid candidate per
	// run, cross-checking corruptJumbos and uncommittedOrFree so genuine
	// corruption of a committed Jumbo fails closed while torn uncommitted
	// Jumbos are cleanly recycled to BlockFree.
	referencedJumbos := make(map[uint32]bool)
	for runID, cands := range candsByRun {
		sawCorruptJumbo := false
		recovered := false
		for _, rc := range cands {
			isMan := rc.entry.RecordType == RecManifest
			loc := EncodeColdLoc(
				rc.blockID,
				rc.entry.PageOff,
				rc.entry.PageCnt,
				isMan,
				epochToBlockGen(rc.blockEpoch),
			)
			if isMan {
				m, err := s.readManifestLocked(rc.blockID, rc.blockEpoch, rc.entry.PageOff, rc.entry.PageCnt)
				if err != nil {
					return nil, err
				}
				// Verify all referenced segments exist with matching BlockEpoch,
				// BlockState, OwnerRunID, file size, and span sequence.
				valid := true
				for segIdx, seg := range m.Segments {
					if seg.Flags&SegFlagJumbo != 0 {
						if _, isCorrupt := corruptJumbos[seg.BlockID]; isCorrupt {
							sawCorruptJumbo = true
							valid = false
							break
						}
						if _, isUncommitted := uncommittedOrFree[seg.BlockID]; isUncommitted {
							sawCorruptJumbo = true
							valid = false
							break
						}
					}
					bm, ok := s.blocks[seg.BlockID]
					if !ok || bm.State == BlockFree || (bm.BlockEpoch&MaxSegmentEpoch) != seg.BlockEpoch {
						valid = false
						break
					}
					switch {
					case seg.Flags&SegFlagJumbo != 0:
						if seg.Flags&SegFlagDelta != 0 || bm.State != BlockJumbo {
							return nil, ErrCorruptData
						}
						jh, jOk := jumboHeaders[seg.BlockID]
						if !jOk || !jumboSizeOK[seg.BlockID] || jh.RunID != runID {
							return nil, ErrCorruptData
						}
						if seg.Flags&SegFlagSpanCont != 0 {
							if segIdx == 0 || jh.StepSpanSeq == 0 {
								return nil, ErrCorruptData
							}
							prevSeg := m.Segments[segIdx-1]
							prevJH, prevOK := jumboHeaders[prevSeg.BlockID]
							if prevSeg.Flags&SegFlagJumbo == 0 || !prevOK ||
								prevJH.StepSpanCount != jh.StepSpanCount ||
								prevJH.StepSpanSeq+1 != jh.StepSpanSeq {
								return nil, ErrCorruptData
							}
						} else if jh.StepSpanSeq != 0 {
							return nil, ErrCorruptData
						}
					case seg.Flags&SegFlagDelta != 0:
						if bm.State == BlockJumbo || seg.PageOff == 0 || seg.PageCnt == 0 ||
							int(seg.PageOff)+int(seg.PageCnt) > BlockPages {
							return nil, ErrCorruptData
						}
					default:
						return nil, ErrCorruptData
					}
				}
				if !valid {
					// Fall back to the next-highest candidate (e.g., prior valid
					// Manifest when an aborted DeltaSegment relocation left a
					// dangling newer Manifest pointing to a recycled block epoch).
					continue
				}
				acct := buildLargeRunAccounting(runID, loc, rc.entry.Generation, m.Segments)
				s.largeRuns[loc] = acct
				for _, jb := range acct.JumboBlocks {
					referencedJumbos[jb.BlockID] = true
				}
				for _, dr := range acct.DeltaRefs {
					if bm, ok := s.blocks[dr.BlockID]; ok {
						bm.LiveBytes += uint32(dr.PageCnt) * PageSize
					}
				}
			}
			if bm, ok := s.blocks[rc.blockID]; ok {
				bm.LiveBytes += uint32(rc.entry.PageCnt) * PageSize
			}
			res.LiveRuns[runID] = RecoveredRun{
				RunID:      runID,
				Loc:        loc,
				Generation: rc.entry.Generation,
				IsManifest: isMan,
			}
			recovered = true
			break
		}
		if !recovered && sawCorruptJumbo {
			return nil, ErrCorruptData
		}
	}

	// Reclaim orphan Jumbo blocks whose Manifest never committed or was deleted.
	for _, jb := range jumboBlocks {
		if referencedJumbos[jb.BlockID] {
			continue
		}
		meta := s.blocks[jb.BlockID]
		if meta == nil || meta.State != BlockJumbo {
			continue
		}
		if _, err := s.recycleBlockLocked(meta); err != nil {
			return nil, err
		}
		res.OrphanJumboReclaimed++
	}

	// Recycle uncommitted torn Jumbo blocks (not referenced by any winning
	// committed RecManifest) cleanly back to BlockFree.
	if len(corruptJumbos) > 0 {
		corruptIDs := make([]uint32, 0, len(corruptJumbos))
		for id := range corruptJumbos {
			corruptIDs = append(corruptIDs, id)
		}
		sort.Slice(corruptIDs, func(i, j int) bool { return corruptIDs[i] < corruptIDs[j] })
		for _, id := range corruptIDs {
			info := corruptJumbos[id]
			newEpoch := info.epoch + 1
			if newEpoch == 0 {
				newEpoch = 1
			}
			if err := s.recycleBlockIO(id, newEpoch); err != nil {
				return nil, err
			}
			if info.epoch > 0 && info.epoch > s.recycledMaxEpoch[id] {
				s.recycledMaxEpoch[id] = info.epoch
			}
			if newEpoch >= MaxBlockGen {
				if err := s.retireBlockIO(id); err != nil {
					return nil, err
				}
			} else {
				s.blocks[id] = &blockSlot{
					BlockMeta: BlockMeta{
						BlockID:    id,
						State:      BlockFree,
						BlockEpoch: newEpoch,
					},
				}
				s.freeBlocks = append(s.freeBlocks, id)
			}
			res.OrphanJumboReclaimed++
		}
	}

	// Reset uncommitted brand-new (<PageSize or all-zero Page 1) block files
	// cleanly to BlockFree.
	if len(uncommittedOrFree) > 0 {
		freeIDs := make([]uint32, 0, len(uncommittedOrFree))
		for id := range uncommittedOrFree {
			freeIDs = append(freeIDs, id)
		}
		sort.Slice(freeIDs, func(i, j int) bool { return freeIDs[i] < freeIDs[j] })
		for _, id := range freeIDs {
			if err := s.recycleBlockIO(id, 1); err != nil {
				return nil, err
			}
			s.blocks[id] = &blockSlot{
				BlockMeta: BlockMeta{
					BlockID:    id,
					State:      BlockFree,
					BlockEpoch: 1,
				},
			}
			s.freeBlocks = append(s.freeBlocks, id)
		}
	}

	// Sync directory entries for all recovered files and mark them DirSynced.
	if err := s.io.SyncDir(s.fs); err != nil {
		return nil, s.latchHalt(err)
	}
	for _, m := range s.blocks {
		m.DirSynced = true
	}

	return res, nil
}
