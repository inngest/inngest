package sim

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

var (
	// ErrInjectedIO is returned when a simulated disk I/O error is injected.
	ErrInjectedIO = errors.New("sim: injected disk I/O error")
	// ErrNoSpace is returned when a simulated ENOSPC fault is injected.
	ErrNoSpace = errors.New("sim: no space left on device")
	// ErrFileClosed is returned when operating on a closed file handle.
	ErrFileClosed = errors.New("sim: file closed")
	// ErrUnalignedIO is returned when SetRequireAlignedIO is enabled and a Pread
	// or Pwrite offset or length is not a multiple of the required alignment.
	ErrUnalignedIO = errors.New("sim: unaligned direct I/O")
)

// File is the minimal random-access durable file interface shared by the
// production OS implementation and the fault-injecting SimFS implementation.
type File = sys.File

// FileStore abstracts directory-scoped file management for WAL segments,
// checkpoints, Raft snapshots, and 4 MB O_DIRECT block files.
type FileStore = sys.FileStore

// OSFileStore is the production FileStore backed by the real OS filesystem.
type OSFileStore = sys.OSFileStore

// NewOSFileStore creates dir if needed and returns an OSFileStore rooted there.
func NewOSFileStore(dir string) (*OSFileStore, error) {
	return sys.NewOSFileStore(dir)
}

// PowerLossMode controls how SimFS corrupts or drops un-fdatasynced writes on Crash.
type PowerLossMode int

const (
	// PowerLossDropAll discards every write after the last Fdatasync and every
	// file create/remove after the last SyncDir.
	PowerLossDropAll PowerLossMode = iota
	// PowerLossReorderSubset persists a random seeded subset of un-fdatasynced
	// writes (modeling NVMe write-back cache reordering).
	PowerLossReorderSubset
	// PowerLossTornPage leaves a half-written 4 KiB sector on one pending write
	// (modeling power loss mid-page write; CRC32C recovery must detect and drop it).
	PowerLossTornPage
)

// DiskStats tracks deterministic conservation and I/O counters on SimFS.
type DiskStats struct {
	BytesRead         int64
	BytesWritten      int64
	FdatasyncCount    int64
	SyncDirCount      int64
	OpenHandles       int
	LiveFiles         int
	TotalDurableBytes int64
	InjectedLatencyNS int64
}

type pendingOpKind uint8

const (
	opWrite pendingOpKind = iota
	opTrunc
)

type pendingOp struct {
	kind pendingOpKind
	off  int64
	data []byte
	size int64
}

type pendingRename struct {
	oldName string
	newName string
	ino     *simInode
}

type simInode struct {
	// durable contains bytes guaranteed persisted as of the last Fdatasync.
	durable []byte
	// live contains bytes visible to reads before crash (durable + pending).
	live []byte
	// pending tracks writes and truncates since the last Fdatasync in order.
	pending []pendingOp
	// bitRots maps byte offset -> xor mask, scoped to this inode across renames.
	bitRots map[int64]byte
}

// SimFS is an in-memory FileStore that lets tests reproduce disk errors and
// power loss.  it tracks the file bytes synced by Fdatasync separately from
// the created, removed, or renamed directory entries synced by SyncDir.
// a crash test can show that a file's bytes were saved but its name was lost
// because the directory was not synced.
type SimFS struct {
	mu             sync.Mutex
	rng            *Rand
	liveDir        map[string]*simInode
	durableDir     map[string]*simInode
	pendingRenames []pendingRename
	openInodes     map[*simInode]int
	crashEpoch     uint64
	locks          map[string]*simLock

	// Fault injection state.
	writeErr          error
	writeErrCount     int
	readErr           error
	readErrCount      int
	syncErr           error
	syncErrCount      int
	maxTotalBytes     int64 // 0 = unlimited (for ENOSPC testing)
	align             int64 // 0 = disabled; >0 requires offset & len % align == 0
	clock             *SimClock
	latencySpike      time.Duration
	latencySpikeCount int

	stats DiskStats
}

// NewSimFS creates a deterministic SimFS using rng for crash fault choices.
func NewSimFS(rng *Rand) *SimFS {
	if rng == nil {
		rng = NewRand(1)
	}
	return &SimFS{
		rng:        rng,
		liveDir:    make(map[string]*simInode),
		durableDir: make(map[string]*simInode),
		openInodes: make(map[*simInode]int),
	}
}

// SetCapacityLimit caps total live bytes across all files (0 = unlimited).
// Exceeding this cap returns ErrNoSpace on Pwrite or extending Truncate.
func (s *SimFS) SetCapacityLimit(maxBytes int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.maxTotalBytes = maxBytes
}

// DiskSpace reports simulated available and total disk space when a capacity
// limit is configured via SetCapacityLimit. When unlimited (maxTotalBytes <= 0),
// it returns (0, 0, false).
func (s *SimFS) DiskSpace() (freeBytes, totalBytes uint64, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.maxTotalBytes <= 0 {
		return 0, 0, false
	}
	live := s.totalLiveBytesLocked()
	free := s.maxTotalBytes - live
	if free < 0 {
		free = 0
	}
	return uint64(free), uint64(s.maxTotalBytes), true
}

// SetRequireAlignedIO enforces O_DIRECT-style alignment on Pread and Pwrite.
// When align > 0, both offset and buffer length must be multiples of align or
// ErrUnalignedIO is returned. Setting align <= 0 disables the check.
func (s *SimFS) SetRequireAlignedIO(align int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if align < 0 {
		align = 0
	}
	s.align = align
}

// InjectWriteError causes the next count Pwrite or Truncate calls to fail with err.
// A negative count injects a sticky permanent fault until cleared via ClearFaults
// or overwritten. A zero count or nil err clears the write fault.
func (s *SimFS) InjectWriteError(err error, count int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil || count == 0 {
		s.writeErr = nil
		s.writeErrCount = 0
		return
	}
	s.writeErr = err
	s.writeErrCount = count
}

// InjectPermanentWriteError causes every subsequent Pwrite and Truncate call to
// fail with err until ClearFaults or another InjectWriteError call clears it.
func (s *SimFS) InjectPermanentWriteError(err error) {
	s.InjectWriteError(err, -1)
}

// InjectReadError causes the next count Pread calls to fail with err.
// A negative count injects a sticky permanent fault until cleared via ClearFaults
// or overwritten. A zero count or nil err clears the read fault.
func (s *SimFS) InjectReadError(err error, count int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil || count == 0 {
		s.readErr = nil
		s.readErrCount = 0
		return
	}
	s.readErr = err
	s.readErrCount = count
}

// InjectPermanentReadError causes every subsequent Pread call to fail with err
// until ClearFaults or another InjectReadError call clears it.
func (s *SimFS) InjectPermanentReadError(err error) {
	s.InjectReadError(err, -1)
}

// InjectSyncError causes the next count Fdatasync or SyncDir calls to fail with err.
// A negative count injects a sticky permanent fault until cleared via ClearFaults
// or overwritten. A zero count or nil err clears the sync fault.
func (s *SimFS) InjectSyncError(err error, count int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil || count == 0 {
		s.syncErr = nil
		s.syncErrCount = 0
		return
	}
	s.syncErr = err
	s.syncErrCount = count
}

// InjectPermanentSyncError causes every subsequent Fdatasync and SyncDir call to
// fail with err until ClearFaults or another InjectSyncError call clears it.
func (s *SimFS) InjectPermanentSyncError(err error) {
	s.InjectSyncError(err, -1)
}

// ClearFaults disarms all injected write, read, and sync errors (both counted
// and permanent).
func (s *SimFS) ClearFaults() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writeErr = nil
	s.writeErrCount = 0
	s.readErr = nil
	s.readErrCount = 0
	s.syncErr = nil
	s.syncErrCount = 0
}

func (s *SimFS) consumeWriteErrLocked() error {
	if s.writeErr == nil || s.writeErrCount == 0 {
		return nil
	}
	if s.writeErrCount > 0 {
		s.writeErrCount--
	}
	return s.writeErr
}

func (s *SimFS) consumeReadErrLocked() error {
	if s.readErr == nil || s.readErrCount == 0 {
		return nil
	}
	if s.readErrCount > 0 {
		s.readErrCount--
	}
	return s.readErr
}

func (s *SimFS) consumeSyncErrLocked() error {
	if s.syncErr == nil || s.syncErrCount == 0 {
		return nil
	}
	if s.syncErrCount > 0 {
		s.syncErrCount--
	}
	return s.syncErr
}

// SetClock attaches a SimClock to SimFS for simulated FTL I/O latency spikes.
// Passing nil disables virtual clock advancement on I/O operations.
func (s *SimFS) SetClock(c *SimClock) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clock = c
}

// InjectLatencySpike injects an FTL I/O latency spike of duration d for the
// next count Pread, Pwrite, or Fdatasync operations when a SimClock is attached.
func (s *SimFS) InjectLatencySpike(d time.Duration, count int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d <= 0 || count <= 0 {
		s.latencySpike = 0
		s.latencySpikeCount = 0
		return
	}
	s.latencySpike = d
	s.latencySpikeCount = count
}

// takeLatencySpikeLocked consumes one pending latency spike if a clock is
// attached and returns (clock, delay) so callers advance the clock after
// releasing s.mu (avoiding deadlocks if clock callbacks access SimFS).
func (s *SimFS) takeLatencySpikeLocked() (*SimClock, time.Duration) {
	if s.clock == nil || s.latencySpikeCount <= 0 || s.latencySpike <= 0 {
		return nil, 0
	}
	s.latencySpikeCount--
	d := s.latencySpike
	s.stats.InjectedLatencyNS += int64(d)
	return s.clock, d
}

// InjectBitRot flips bits (via xorMask; defaults to 0x01 if 0) on reads of the
// inode currently at filename at byte offset off. Scoped to the inode so it
// follows Rename and persists across crashes, without leaking onto newly
// created files after Remove + Open.
func (s *SimFS) InjectBitRot(filename string, off int64, xorMask byte) {
	if xorMask == 0 {
		xorMask = 0x01
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ino, ok := s.liveDir[filename]
	if !ok {
		return
	}
	if ino.bitRots == nil {
		ino.bitRots = make(map[int64]byte)
	}
	ino.bitRots[off] ^= xorMask
}

// ClearBitRot removes injected bit-rot masks for the inode currently at filename.
func (s *SimFS) ClearBitRot(filename string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ino, ok := s.liveDir[filename]; ok {
		ino.bitRots = nil
	}
}

// Open opens or creates a file in SimFS.
func (s *SimFS) Open(name string) (File, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ino, ok := s.liveDir[name]
	if !ok {
		ino = &simInode{}
		s.liveDir[name] = ino
	}
	s.openInodes[ino]++
	s.stats.OpenHandles++
	return &simFileHandle{fs: s, data: ino, epoch: s.crashEpoch}, nil
}

var (
	_ sys.Locker            = (*SimFS)(nil)
	_ sys.DiskSpaceProvider = (*SimFS)(nil)
)

// simLock is one owner's exclusive lock on a name in SimFS.
type simLock struct {
	fs   *SimFS
	name string
}

// Lock takes the exclusive lock name, like flock with LOCK_NB on a real
// directory, and materializes an empty lock file entry in liveDir so List()
// matches OSFileStore. It returns an error that wraps sys.ErrLocked while
// another owner has the lock. Crash releases every lock, the same way the
// kernel releases flock when a process dies.
func (s *SimFS) Lock(name string) (io.Closer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.locks[name]; ok {
		return nil, fmt.Errorf("%w: %s", sys.ErrLocked, name)
	}
	if s.locks == nil {
		s.locks = make(map[string]*simLock)
	}
	if _, exists := s.liveDir[name]; !exists {
		s.liveDir[name] = &simInode{}
	}
	l := &simLock{
		fs:   s,
		name: name,
	}
	s.locks[name] = l
	return l, nil
}

// Close releases the lock.  A lock that Crash already released does not
// release the lock of the owner that took it after the crash.
func (l *simLock) Close() error {
	l.fs.mu.Lock()
	defer l.fs.mu.Unlock()
	if l.fs.locks[l.name] == l {
		delete(l.fs.locks, l.name)
	}
	return nil
}

// Remove deletes a file from the live directory view (durable after SyncDir).
func (s *SimFS) Remove(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.liveDir[name]; !ok {
		return os.ErrNotExist
	}
	delete(s.liveDir, name)
	return nil
}

// Rename atomically moves oldName to newName in the live directory view,
// replacing any existing entry at newName. Like POSIX rename(2), the directory
// update is only crash-durable after SyncDir (and the moved file's contents are
// only crash-durable if Fdatasync was called on the file).
func (s *SimFS) Rename(oldName, newName string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ino, ok := s.liveDir[oldName]
	if !ok {
		return os.ErrNotExist
	}
	if oldName == newName {
		return nil
	}
	s.liveDir[newName] = ino
	delete(s.liveDir, oldName)
	s.pendingRenames = append(s.pendingRenames, pendingRename{
		oldName: oldName,
		newName: newName,
		ino:     ino,
	})
	return nil
}

// List returns sorted filenames currently visible in the directory.
func (s *SimFS) List() ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	names := make([]string, 0, len(s.liveDir))
	for name := range s.liveDir {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}

// SyncDir persists all pending file creations, renames, and removals.
func (s *SimFS) SyncDir() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.consumeSyncErrLocked(); err != nil {
		return err
	}
	s.stats.SyncDirCount++
	next := make(map[string]*simInode, len(s.liveDir))
	for name, ino := range s.liveDir {
		next[name] = ino
	}
	s.durableDir = next
	s.pendingRenames = nil
	return nil
}

// Crash simulates an abrupt power loss using mode.
// Under PowerLossDropAll, all un-SyncDired directory mutations (creates,
// renames, removes) are rolled back and un-Fdatasynced writes/truncates are
// discarded. Under PowerLossReorderSubset, pending renames may also persist
// with 50% seeded probability before un-Fdatasynced writes are reordered,
// catching callers that omit Fdatasync before Rename. All pre-crash file
// handles are invalidated and every Lock is released.
func (s *SimFS) Crash(mode PowerLossMode) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if mode == PowerLossReorderSubset {
		for _, pr := range s.pendingRenames {
			if s.rng.Chance(0.5) {
				s.durableDir[pr.newName] = pr.ino
				delete(s.durableDir, pr.oldName)
			}
		}
	}
	s.pendingRenames = nil

	// Sort durable filenames so seeded RNG draws are 100% deterministic.
	names := make([]string, 0, len(s.durableDir))
	for name := range s.durableDir {
		names = append(names, name)
	}
	sort.Strings(names)

	nextLive := make(map[string]*simInode, len(s.durableDir))
	seen := make(map[*simInode]struct{}, len(s.durableDir))
	for _, name := range names {
		ino := s.durableDir[name]
		if _, done := seen[ino]; !done {
			seen[ino] = struct{}{}
			// Apply fault mode to pending un-fdatasynced operations.
			switch mode {
			case PowerLossDropAll:
				// Discard all pending writes and truncations.
			case PowerLossReorderSubset:
				for _, op := range ino.pending {
					if !s.rng.Chance(0.5) {
						continue
					}
					switch op.kind {
					case opWrite:
						applyWrite(&ino.durable, op.off, op.data)
					case opTrunc:
						applyTruncate(&ino.durable, op.size)
					}
				}
			case PowerLossTornPage:
				var writes []pendingOp
				for _, op := range ino.pending {
					if op.kind == opWrite {
						writes = append(writes, op)
					}
				}
				if len(writes) > 0 {
					idx := s.rng.IntN(len(writes))
					pw := writes[idx]
					if len(pw.data) > 1 {
						// Model a realistic NVMe/SSD torn write: unwritten
						// portions retain the prior durable bytes at those
						// offsets (or 0x00 past prior durable EOF), producing
						// a mix of old and new sectors instead of random noise.
						torn := make([]byte, len(pw.data))
						if pw.off < int64(len(ino.durable)) {
							copy(torn, ino.durable[pw.off:])
						}
						const sectorSize = 512
						if len(pw.data) > sectorSize {
							numSectors := (len(pw.data) + sectorSize - 1) / sectorSize
							keepNew := make([]bool, numSectors)
							newCount := 0
							for sec := 0; sec < numSectors; sec++ {
								if s.rng.Chance(0.5) {
									keepNew[sec] = true
									newCount++
								}
							}
							// Guarantee a genuine torn mix: at least one new
							// sector and at least one old/zero sector.
							if newCount == 0 {
								keepNew[s.rng.IntN(numSectors)] = true
							} else if newCount == numSectors {
								keepNew[s.rng.IntN(numSectors)] = false
							}
							for sec, isNew := range keepNew {
								if !isNew {
									continue
								}
								start := sec * sectorSize
								end := start + sectorSize
								if end > len(pw.data) {
									end = len(pw.data)
								}
								copy(torn[start:end], pw.data[start:end])
							}
						} else {
							tear := 1 + s.rng.IntN(len(pw.data)-1)
							copy(torn[:tear], pw.data[:tear])
						}
						applyWrite(&ino.durable, pw.off, torn)
					}
				}
			}
			ino.live = append([]byte(nil), ino.durable...)
			ino.pending = nil
		}
		nextLive[name] = ino
	}
	s.liveDir = nextLive
	s.killLocked()
}

// Kill simulates a SIGKILL without power loss.  every file handle stops working
// and every Lock is released.  the next Open still reads all written bytes from
// the page cache, also the bytes that a failed Fdatasync did not save.
func (s *SimFS) Kill() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.killLocked()
}

func (s *SimFS) killLocked() {
	s.openInodes = make(map[*simInode]int)
	s.locks = nil
	s.crashEpoch++
	s.stats.OpenHandles = 0
}

// DurableSnapshot returns a deterministic deep copy of all durable file bytes
// (useful for comparing replicas or checking bit-for-bit seed determinism).
func (s *SimFS) DurableSnapshot() map[string][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string][]byte, len(s.durableDir))
	for name, ino := range s.durableDir {
		out[name] = append([]byte(nil), ino.durable...)
	}
	return out
}

// Stats returns a snapshot of disk I/O and conservation metrics.
func (s *SimFS) Stats() DiskStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.stats
	st.LiveFiles = len(s.liveDir)
	st.TotalDurableBytes = 0
	for _, ino := range s.durableDir {
		st.TotalDurableBytes += int64(len(ino.durable))
	}
	return st
}

func (s *SimFS) totalLiveBytesLocked() int64 {
	seen := make(map[*simInode]struct{}, len(s.liveDir)+len(s.openInodes))
	var total int64
	for _, ino := range s.liveDir {
		if _, ok := seen[ino]; ok {
			continue
		}
		seen[ino] = struct{}{}
		total += int64(len(ino.live))
	}
	for ino := range s.openInodes {
		if _, ok := seen[ino]; ok {
			continue
		}
		seen[ino] = struct{}{}
		total += int64(len(ino.live))
	}
	return total
}

type simFileHandle struct {
	fs     *SimFS
	data   *simInode
	epoch  uint64
	closed bool
}

func (h *simFileHandle) Pread(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("sim: negative offset %d", off)
	}
	var spikeClk *SimClock
	var spikeDur time.Duration
	defer func() {
		if spikeClk != nil {
			spikeClk.Advance(spikeDur)
		}
	}()
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	if h.closed || h.epoch != h.fs.crashEpoch {
		return 0, ErrFileClosed
	}
	if h.fs.align > 0 && (off%h.fs.align != 0 || int64(len(p))%h.fs.align != 0) {
		return 0, ErrUnalignedIO
	}
	if err := h.fs.consumeReadErrLocked(); err != nil {
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}
	spikeClk, spikeDur = h.fs.takeLatencySpikeLocked()
	if off >= int64(len(h.data.live)) {
		return 0, io.EOF
	}
	n := copy(p, h.data.live[off:])
	h.fs.stats.BytesRead += int64(n)
	if len(h.data.bitRots) > 0 {
		for rotOff, mask := range h.data.bitRots {
			if rotOff >= off && rotOff < off+int64(n) {
				p[rotOff-off] ^= mask
			}
		}
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (h *simFileHandle) Pwrite(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("sim: negative offset %d", off)
	}
	var spikeClk *SimClock
	var spikeDur time.Duration
	defer func() {
		if spikeClk != nil {
			spikeClk.Advance(spikeDur)
		}
	}()
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	if h.closed || h.epoch != h.fs.crashEpoch {
		return 0, ErrFileClosed
	}
	if h.fs.align > 0 && (off%h.fs.align != 0 || int64(len(p))%h.fs.align != 0) {
		return 0, ErrUnalignedIO
	}
	if err := h.fs.consumeWriteErrLocked(); err != nil {
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}
	if off > math.MaxInt64-int64(len(p)) {
		return 0, ErrNoSpace
	}
	end := off + int64(len(p))
	if h.fs.maxTotalBytes > 0 && end > int64(len(h.data.live)) {
		growth := end - int64(len(h.data.live))
		if growth > h.fs.maxTotalBytes-h.fs.totalLiveBytesLocked() {
			return 0, ErrNoSpace
		}
	}
	cp := append([]byte(nil), p...)
	applyWrite(&h.data.live, off, cp)
	h.data.pending = append(h.data.pending, pendingOp{kind: opWrite, off: off, data: cp})
	h.fs.stats.BytesWritten += int64(len(p))
	spikeClk, spikeDur = h.fs.takeLatencySpikeLocked()
	return len(p), nil
}

func (h *simFileHandle) Fdatasync() error {
	var spikeClk *SimClock
	var spikeDur time.Duration
	defer func() {
		if spikeClk != nil {
			spikeClk.Advance(spikeDur)
		}
	}()
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	if h.closed || h.epoch != h.fs.crashEpoch {
		return ErrFileClosed
	}
	if err := h.fs.consumeSyncErrLocked(); err != nil {
		// Linux fsyncgate semantics: a failed fdatasync clears dirty page flags
		// without persisting pending writes to durable storage, so a subsequent
		// retry returns nil while those writes are lost on crash.
		h.data.pending = nil
		return err
	}
	h.fs.stats.FdatasyncCount++
	for _, op := range h.data.pending {
		switch op.kind {
		case opWrite:
			applyWrite(&h.data.durable, op.off, op.data)
		case opTrunc:
			applyTruncate(&h.data.durable, op.size)
		}
	}
	h.data.pending = nil
	spikeClk, spikeDur = h.fs.takeLatencySpikeLocked()
	return nil
}

func (h *simFileHandle) Truncate(size int64) error {
	if size < 0 {
		return fmt.Errorf("sim: negative truncate size %d", size)
	}
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	if h.closed || h.epoch != h.fs.crashEpoch {
		return ErrFileClosed
	}
	if err := h.fs.consumeWriteErrLocked(); err != nil {
		return err
	}
	if h.fs.maxTotalBytes > 0 && size > int64(len(h.data.live)) {
		growth := size - int64(len(h.data.live))
		if growth > h.fs.maxTotalBytes-h.fs.totalLiveBytesLocked() {
			return ErrNoSpace
		}
	}
	applyTruncate(&h.data.live, size)
	h.data.pending = append(h.data.pending, pendingOp{kind: opTrunc, size: size})
	return nil
}

func (h *simFileHandle) Size() (int64, error) {
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	if h.closed || h.epoch != h.fs.crashEpoch {
		return 0, ErrFileClosed
	}
	return int64(len(h.data.live)), nil
}

func (h *simFileHandle) Close() error {
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	if h.closed {
		return nil
	}
	h.closed = true
	if h.epoch == h.fs.crashEpoch {
		if h.fs.stats.OpenHandles > 0 {
			h.fs.stats.OpenHandles--
		}
		if cnt := h.fs.openInodes[h.data]; cnt <= 1 {
			delete(h.fs.openInodes, h.data)
		} else {
			h.fs.openInodes[h.data] = cnt - 1
		}
	}
	return nil
}

func applyWrite(buf *[]byte, off int64, data []byte) {
	end := off + int64(len(data))
	if end > int64(len(*buf)) {
		next := make([]byte, end)
		copy(next, *buf)
		*buf = next
	}
	copy((*buf)[off:end], data)
}

func applyTruncate(buf *[]byte, size int64) {
	if size < int64(len(*buf)) {
		*buf = (*buf)[:size]
	} else if size > int64(len(*buf)) {
		ext := make([]byte, size)
		copy(ext, *buf)
		*buf = ext
	}
}
