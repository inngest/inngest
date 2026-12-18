// Package pebblesnap manages hard-linked Pebble checkpoint pins, staged
// snapshot installs, CRC32C verification, quarantine, and sibling install
// markers for a single Pebble directory. It knows nothing about multi-family
// cuts.
package pebblesnap

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log/slog"
	"maps"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

var (
	ErrInvalidArg           = errors.New("pebblesnap: invalid argument")
	ErrPinNotActive         = errors.New("pebblesnap: snapshot pin is not active")
	ErrFileNotInPin         = errors.New("pebblesnap: snapshot file is not in pin")
	ErrInstallNotActive     = errors.New("pebblesnap: snapshot install is not active")
	ErrFileAlreadyFinalized = errors.New("pebblesnap: snapshot file already finalized")
	ErrUnfinalizedFile      = errors.New("pebblesnap: unfinalized file in install staging")
	ErrChecksumMismatch     = errors.New("pebblesnap: snapshot file checksum mismatch")
	ErrClosed               = errors.New("pebblesnap: manager closed")
)

var (
	crc32cTable       = crc32.MakeTable(crc32.Castagnoli)
	fallbackInstIDSeq atomic.Uint64
)

func nextInstanceID() uint64 {
	var b [8]byte
	if _, err := rand.Read(b[:]); err == nil {
		if v := binary.LittleEndian.Uint64(b[:]); v != 0 {
			return v
		}
	}
	for {
		if v := fallbackInstIDSeq.Add(1); v != 0 {
			return v
		}
	}
}

// FileInfo describes one regular file inside a pinned Pebble checkpoint.
type FileInfo struct {
	Name   string
	Size   int64
	CRC32C uint32
}

// ValidFilename reports whether name is a safe single-component filename.
func ValidFilename(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	return !strings.ContainsAny(name, "/\\")
}

// IsImmutableFile reports whether name is an immutable Pebble SST within a
// single SnapshotInstanceID.
func IsImmutableFile(name string) bool {
	return ValidFilename(name) && strings.HasSuffix(name, ".sst")
}

type pinnedCheckpoint struct {
	id       uint64
	dir      string
	files    map[string]struct{}
	refs     int
	unpinned bool
	removed  bool
}

const maxCRCCacheEntries = 16384

type cachedFileCRC struct {
	size int64
	crc  uint32
}

type pendingPin struct {
	dir        string
	instID     uint64
	finalizing bool
}

// Manager owns checkpoint pin directories, install staging, quarantine, and
// sibling install markers for a single Pebble directory.
type Manager struct {
	dir    string
	fs     vfs.FS
	logger *slog.Logger

	instanceID atomic.Uint64

	mu               sync.Mutex
	ioCond           *sync.Cond
	closed           bool
	nextPinID        uint64
	pinsByID         map[uint64]*pinnedCheckpoint
	pendingPins      map[uint64]*pendingPin
	activePinReads   int
	crcCacheInstance uint64
	crcCache         map[string]cachedFileCRC
	installing       bool
	installDraining  bool
	installDir       string
	finalizedFiles   map[string]struct{}
	activeInstallIO  int
}

func defaultLogger(l *slog.Logger) *slog.Logger {
	if l != nil {
		return l
	}
	return slog.Default()
}

func (m *Manager) log() *slog.Logger {
	return defaultLogger(m.logger)
}

// NewManager constructs a Manager for Pebble directory dir on fs (defaulting to
// vfs.Default when fs is nil). dir must be non-empty and non-root.
func NewManager(dir string, fs vfs.FS) (*Manager, error) {
	return NewManagerWithLogger(dir, fs, nil)
}

// NewManagerWithLogger constructs a Manager like NewManager using logger
// (defaulting to slog.Default() when nil).
func NewManagerWithLogger(dir string, fs vfs.FS, logger *slog.Logger) (*Manager, error) {
	if dir == "" {
		return nil, fmt.Errorf("%w: empty dir", ErrInvalidArg)
	}
	if fs == nil {
		fs = vfs.Default
	}
	dir = fs.PathJoin(dir)
	if dir == "" || dir == "." || dir == "/" ||
		strings.HasSuffix(dir, "/") || strings.HasSuffix(dir, string(os.PathSeparator)) {
		return nil, fmt.Errorf("%w: non-root dir required, got %q", ErrInvalidArg, dir)
	}
	m := &Manager{
		dir:         dir,
		fs:          fs,
		logger:      logger,
		pinsByID:    make(map[uint64]*pinnedCheckpoint),
		pendingPins: make(map[uint64]*pendingPin),
	}
	m.ioCond = sync.NewCond(&m.mu)
	m.instanceID.Store(nextInstanceID())
	return m, nil
}

func (m *Manager) Dir() string            { return m.dir }
func (m *Manager) FS() vfs.FS             { return m.fs }
func (m *Manager) ParentDir() string      { return m.fs.PathDir(m.dir) }
func (m *Manager) BaseName() string       { return m.fs.PathBase(m.dir) }
func (m *Manager) MarkerDir() string      { return m.dir + ".marker" }
func (m *Manager) MarkerPath() string     { return m.fs.PathJoin(m.MarkerDir(), installmarker.FileName) }
func (m *Manager) InitDirPath() string    { return m.dir + ".init" }
func (m *Manager) InstallDirPath() string { return m.dir + ".install" }
func (m *Manager) QuarantineRoot() string { return m.dir + ".quarantine" }

// SnapshotInstanceID returns the current non-zero snapshot instance token.
// It rotates whenever the underlying DB directory is opened, wiped,
// quarantined, aborted, or replaced by CommitInstall.
func (m *Manager) SnapshotInstanceID() uint64 {
	return m.instanceID.Load()
}

// RotateInstanceID generates a fresh non-zero SnapshotInstanceID strictly
// distinct from the previous value, clears any cached SST CRCs, and returns it.
func (m *Manager) RotateInstanceID() uint64 {
	m.mu.Lock()
	var next uint64
	for {
		prev := m.instanceID.Load()
		next = nextInstanceID()
		if next == 0 || next == prev {
			continue
		}
		if m.instanceID.CompareAndSwap(prev, next) {
			break
		}
	}
	m.crcCache = nil
	m.crcCacheInstance = 0
	m.mu.Unlock()
	return next
}

// IsImmutableFile reports whether name is an immutable Pebble SST within this
// manager's current SnapshotInstanceID.
func (m *Manager) IsImmutableFile(name string) bool {
	return IsImmutableFile(name)
}

// HasInstallMarker reports whether this directory's install marker exists.
func (m *Manager) HasInstallMarker() (bool, error) {
	return installmarker.HasVFS(m.fs, m.MarkerDir())
}

// WriteInstallMarker durably writes this directory's install marker.
func (m *Manager) WriteInstallMarker() error {
	return installmarker.WriteVFS(m.fs, m.MarkerDir())
}

// RemoveInstallMarker durably removes this directory's install marker.
func (m *Manager) RemoveInstallMarker() error {
	return installmarker.RemoveVFS(m.fs, m.MarkerDir())
}

// HasLocalData reports whether m.Dir() exists and contains at least one entry.
func (m *Manager) HasLocalData() (bool, error) {
	names, err := m.fs.List(m.dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return len(names) > 0, nil
}

// CleanupLeftoverCheckpoints removes any unpinned "<base>.ckpt-*" directories
// left behind in ParentDir by a previous process.
func (m *Manager) CleanupLeftoverCheckpoints() error {
	parent := m.ParentDir()
	prefix := m.BaseName() + ".ckpt-"
	names, err := m.fs.List(parent)
	if err != nil && parent == "." && errors.Is(err, os.ErrNotExist) {
		names, err = m.fs.List("")
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}

	m.mu.Lock()
	active := make(map[string]struct{}, len(m.pinsByID)+len(m.pendingPins))
	for _, pin := range m.pinsByID {
		active[m.fs.PathBase(pin.dir)] = struct{}{}
	}
	for _, pp := range m.pendingPins {
		active[m.fs.PathBase(pp.dir)] = struct{}{}
	}
	m.mu.Unlock()

	removed := false
	var firstErr error
	for _, name := range names {
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		if _, pinned := active[name]; pinned {
			continue
		}
		if rmErr := m.fs.RemoveAll(m.fs.PathJoin(parent, name)); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			if firstErr == nil {
				firstErr = rmErr
			}
			continue
		}
		removed = true
	}
	if removed {
		if syncErr := SyncParentDir(m.fs, parent); syncErr != nil && !errors.Is(syncErr, os.ErrNotExist) && firstErr == nil {
			firstErr = syncErr
		}
	}
	return firstErr
}

// CleanupLeftoverTempDirs removes leftover .install, .init, and unpinned
// .ckpt-* directories from a prior crashed process.
func (m *Manager) CleanupLeftoverTempDirs() error {
	m.mu.Lock()
	installing := m.installing
	m.mu.Unlock()

	var errs []error
	if !installing {
		if err := m.fs.RemoveAll(m.InstallDirPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	if err := m.fs.RemoveAll(m.InitDirPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		errs = append(errs, err)
	}
	if err := m.CleanupLeftoverCheckpoints(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// EnsureInitialized cleans up leftover checkpoint and .init staging directories
// and, if m.Dir() does not exist or is empty, runs initFn(initDir) in a sibling
// staging directory and atomically renames it into m.Dir().
func (m *Manager) EnsureInitialized(initFn func(initDir string) error) error {
	_ = m.CleanupLeftoverCheckpoints()

	initDir := m.InitDirPath()
	if _, err := m.fs.Stat(initDir); err == nil {
		if rmErr := m.fs.RemoveAll(initDir); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return fmt.Errorf("pebblesnap: remove leftover init dir: %w", rmErr)
		}
		if syncErr := SyncParentDir(m.fs, m.ParentDir()); syncErr != nil && !errors.Is(syncErr, os.ErrNotExist) {
			return fmt.Errorf("pebblesnap: sync parent dir after removing leftover init dir: %w", syncErr)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("pebblesnap: stat init dir: %w", err)
	}

	needsInit := false
	removeEmptyDir := false
	info, statErr := m.fs.Stat(m.dir)
	switch {
	case errors.Is(statErr, os.ErrNotExist):
		needsInit = true
	case statErr != nil:
		return fmt.Errorf("pebblesnap: stat dir %s: %w", m.dir, statErr)
	case info.IsDir():
		names, listErr := m.fs.List(m.dir)
		if listErr != nil {
			return fmt.Errorf("pebblesnap: list dir %s: %w", m.dir, listErr)
		}
		if len(names) == 0 {
			needsInit = true
			removeEmptyDir = true
		}
	}

	if !needsInit {
		return nil
	}
	if initFn == nil {
		return fmt.Errorf("%w: nil initFn", ErrInvalidArg)
	}

	cleanupInit := func(opErr error) error {
		if rmErr := m.fs.RemoveAll(initDir); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return fmt.Errorf("%w (cleanup init dir: %w)", opErr, rmErr)
		}
		return opErr
	}

	if err := initFn(initDir); err != nil {
		return cleanupInit(err)
	}
	if err := SyncDir(m.fs, initDir); err != nil {
		return cleanupInit(fmt.Errorf("pebblesnap: sync staged init dir: %w", err))
	}
	if removeEmptyDir {
		if err := m.fs.Remove(m.dir); err != nil && !errors.Is(err, os.ErrNotExist) {
			return cleanupInit(fmt.Errorf("pebblesnap: remove empty dir before init rename: %w", err))
		}
	}
	if err := m.fs.Rename(initDir, m.dir); err != nil {
		return cleanupInit(fmt.Errorf("pebblesnap: rename staged init dir: %w", err))
	}
	m.RotateInstanceID()
	if err := SyncParentDir(m.fs, m.ParentDir()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("pebblesnap: sync parent dir after init rename: %w", err)
	}
	return nil
}

// WipeLocal drains active staging I/O, removes leftover checkpoints, staging
// directories, and m.Dir(), syncs ParentDir, and rotates SnapshotInstanceID.
func (m *Manager) WipeLocal() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return ErrClosed
	}
	for m.installDraining {
		m.ioCond.Wait()
	}
	if m.closed {
		m.mu.Unlock()
		return ErrClosed
	}
	m.installing = false
	m.installDir = ""
	m.finalizedFiles = nil
	m.installDraining = true
	for m.activeInstallIO > 0 {
		m.ioCond.Wait()
	}
	if m.closed {
		m.installDraining = false
		m.ioCond.Broadcast()
		m.mu.Unlock()
		return ErrClosed
	}
	m.mu.Unlock()

	defer func() {
		// Rotate again after removing m.dir so any concurrent BeginPin that
		// slipped in before RemoveAll cannot attach old files to the post-wipe
		// instance ID.
		m.RotateInstanceID()
		m.mu.Lock()
		m.installDraining = false
		m.ioCond.Broadcast()
		m.mu.Unlock()
	}()

	m.RotateInstanceID()
	if err := m.CleanupLeftoverCheckpoints(); err != nil {
		return err
	}
	if err := m.fs.RemoveAll(m.InitDirPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := m.fs.RemoveAll(m.InstallDirPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := m.fs.RemoveAll(m.dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := SyncParentDir(m.fs, m.ParentDir()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// BeginPin creates a hard-linked Pebble checkpoint directory using
// checkpointFn(ckptDir) without reading or checksumming any files, registers
// pinID in pendingPins so CleanupLeftoverCheckpoints protects it, and returns
// immediately.  callers with engine/reclaim locks should invoke BeginPin
// under lock, release their locks, and then invoke FinishPin(pinID) off-lock
// (or AbortPendingPin(pinID) if an intervening error occurs).
func (m *Manager) BeginPin(checkpointFn func(destDir string) error) (uint64, error) {
	if checkpointFn == nil {
		return 0, fmt.Errorf("%w: nil checkpointFn", ErrInvalidArg)
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return 0, ErrClosed
	}
	if m.installing || m.installDraining {
		m.mu.Unlock()
		return 0, fmt.Errorf("%w: snapshot install in progress", ErrPinNotActive)
	}
	m.nextPinID++
	pinID := m.nextPinID
	ckptDir := fmt.Sprintf("%s.ckpt-%d", m.dir, pinID)
	if m.pendingPins == nil {
		m.pendingPins = make(map[uint64]*pendingPin)
	}
	m.pendingPins[pinID] = &pendingPin{
		dir:    ckptDir,
		instID: m.SnapshotInstanceID(),
	}
	m.activePinReads++
	m.mu.Unlock()

	cleanupCkpt := func(opErr error) error {
		if rmErr := m.fs.RemoveAll(ckptDir); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return fmt.Errorf("%w (cleanup checkpoint %s: %w)", opErr, ckptDir, rmErr)
		}
		return opErr
	}

	var opErr error
	if err := m.fs.RemoveAll(ckptDir); err != nil && !errors.Is(err, os.ErrNotExist) {
		opErr = fmt.Errorf("pebblesnap: clear stale checkpoint %s: %w", ckptDir, err)
	} else if err := checkpointFn(ckptDir); err != nil {
		opErr = cleanupCkpt(err)
	}

	m.mu.Lock()
	if opErr != nil {
		delete(m.pendingPins, pinID)
		m.activePinReads--
		if m.activePinReads == 0 {
			m.ioCond.Broadcast()
		}
		m.mu.Unlock()
		return 0, opErr
	}
	if m.closed {
		delete(m.pendingPins, pinID)
		m.mu.Unlock()
		err := cleanupCkpt(ErrClosed)
		m.mu.Lock()
		m.activePinReads--
		if m.activePinReads == 0 {
			m.ioCond.Broadcast()
		}
		m.mu.Unlock()
		return 0, err
	}
	m.activePinReads--
	if m.activePinReads == 0 {
		m.ioCond.Broadcast()
	}
	m.mu.Unlock()
	return pinID, nil
}

// FinishPin completes a pending pin created by BeginPin by statting and
// computing Castagnoli CRC32C checksums of every regular file in the immutable
// hard-linked checkpoint directory completely off any engine lock, promoting
// pinID into pinsByID, and returning an idempotent unpin function.
func (m *Manager) FinishPin(pinID uint64) ([]FileInfo, func(), error) {
	return m.FinishPinContext(context.Background(), pinID)
}

// FinishPinContext removes the checkpoint directory if cancellation stops
// the scan.  the caller has no pin to release after an error.
func (m *Manager) FinishPinContext(ctx context.Context, pinID uint64) ([]FileInfo, func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	if m.closed {
		pp := m.pendingPins[pinID]
		if pp != nil && !pp.finalizing {
			delete(m.pendingPins, pinID)
			dir := pp.dir
			m.mu.Unlock()
			_ = m.fs.RemoveAll(dir)
			return nil, nil, ErrClosed
		}
		m.mu.Unlock()
		return nil, nil, ErrClosed
	}
	pp := m.pendingPins[pinID]
	if pp == nil || pp.finalizing {
		m.mu.Unlock()
		return nil, nil, fmt.Errorf("%w: pending pin %d", ErrPinNotActive, pinID)
	}
	pp.finalizing = true
	ckptDir := pp.dir
	instID := pp.instID
	m.activePinReads++
	m.mu.Unlock()

	cleanupAndDrop := func(opErr error) ([]FileInfo, func(), error) {
		if rmErr := m.fs.RemoveAll(ckptDir); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			opErr = fmt.Errorf("%w (cleanup checkpoint %s: %w)", opErr, ckptDir, rmErr)
		}
		m.mu.Lock()
		delete(m.pendingPins, pinID)
		m.activePinReads--
		if m.activePinReads == 0 {
			m.ioCond.Broadcast()
		}
		m.mu.Unlock()
		return nil, nil, opErr
	}

	names, err := m.fs.List(ckptDir)
	if err != nil {
		return cleanupAndDrop(fmt.Errorf("pebblesnap: list checkpoint %s: %w", ckptDir, err))
	}
	sort.Strings(names)

	type computedFileCRC struct {
		name  string
		entry cachedFileCRC
	}
	files := make([]FileInfo, 0, len(names))
	fileSet := make(map[string]struct{}, len(names))
	var computed []computedFileCRC
	var crcBuf [64 << 10]byte
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return cleanupAndDrop(err)
		}
		if name == "LOCK" {
			continue
		}
		fullPath := m.fs.PathJoin(ckptDir, name)
		info, statErr := m.fs.Stat(fullPath)
		if statErr != nil {
			return cleanupAndDrop(fmt.Errorf("pebblesnap: stat checkpoint file %s: %w", name, statErr))
		}
		if info.IsDir() {
			continue
		}
		sz := info.Size()
		immutable := IsImmutableFile(name)
		var (
			crc    uint32
			cached bool
		)
		if immutable {
			m.mu.Lock()
			curInst := m.SnapshotInstanceID()
			if m.crcCache != nil && m.crcCacheInstance != curInst {
				m.crcCache = nil
				m.crcCacheInstance = 0
			}
			if curInst == instID && m.crcCacheInstance == instID {
				if ent, ok := m.crcCache[name]; ok && ent.size == sz {
					crc = ent.crc
					cached = true
				}
			}
			m.mu.Unlock()
		}
		if !cached {
			var (
				bytesRead int64
				crcErr    error
			)
			crc, bytesRead, crcErr = crc32cPath(ctx, m.fs, fullPath, crcBuf[:])
			if crcErr != nil {
				return cleanupAndDrop(fmt.Errorf("pebblesnap: checksum checkpoint file %s: %w", name, crcErr))
			}
			if bytesRead != sz {
				return cleanupAndDrop(fmt.Errorf("pebblesnap: checksum checkpoint file %s: %w (read %d, stat %d)", name, io.ErrUnexpectedEOF, bytesRead, sz))
			}
			if immutable {
				computed = append(computed, computedFileCRC{
					name:  name,
					entry: cachedFileCRC{size: sz, crc: crc},
				})
			}
		}
		files = append(files, FileInfo{
			Name:   name,
			Size:   sz,
			CRC32C: crc,
		})
		fileSet[name] = struct{}{}
	}

	if err := ctx.Err(); err != nil {
		return cleanupAndDrop(err)
	}
	pin := &pinnedCheckpoint{
		id:    pinID,
		dir:   ckptDir,
		files: fileSet,
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return cleanupAndDrop(ErrClosed)
	}
	delete(m.pendingPins, pinID)
	if m.pinsByID == nil {
		m.pinsByID = make(map[uint64]*pinnedCheckpoint)
	}
	m.pinsByID[pinID] = pin
	if curInst := m.SnapshotInstanceID(); curInst == instID {
		if m.crcCacheInstance != instID {
			m.crcCache = make(map[string]cachedFileCRC, min(len(computed), maxCRCCacheEntries))
			m.crcCacheInstance = instID
		} else if m.crcCache == nil && len(computed) > 0 {
			m.crcCache = make(map[string]cachedFileCRC, min(len(computed), maxCRCCacheEntries))
		}
		if len(m.pendingPins) == 0 && pinID == m.nextPinID && m.crcCache != nil {
			for name := range m.crcCache {
				if _, keep := fileSet[name]; !keep {
					delete(m.crcCache, name)
				}
			}
		}
		for _, item := range computed {
			if _, exists := m.crcCache[item.name]; exists || len(m.crcCache) < maxCRCCacheEntries {
				m.crcCache[item.name] = item.entry
			}
		}
	} else if m.crcCache != nil && m.crcCacheInstance != curInst {
		m.crcCache = nil
		m.crcCacheInstance = 0
	}
	m.activePinReads--
	if m.activePinReads == 0 {
		m.ioCond.Broadcast()
	}
	m.mu.Unlock()

	var once sync.Once
	unpin := func() {
		once.Do(func() {
			m.releasePin(pin)
		})
	}
	return files, unpin, nil
}

// AbortPendingPin discards an unfinished pin created by BeginPin and removes
// its checkpoint directory. Safe and idempotent to call on unknown/already
// finished pinIDs.
func (m *Manager) AbortPendingPin(pinID uint64) {
	m.mu.Lock()
	pp := m.pendingPins[pinID]
	if pp == nil || pp.finalizing {
		m.mu.Unlock()
		return
	}
	dir := pp.dir
	delete(m.pendingPins, pinID)
	m.activePinReads++
	m.mu.Unlock()

	_ = m.fs.RemoveAll(dir)
	_ = SyncParentDir(m.fs, m.ParentDir())

	m.mu.Lock()
	m.activePinReads--
	if m.activePinReads == 0 {
		m.ioCond.Broadcast()
	}
	m.mu.Unlock()
}

// PinWithHandle creates a hard-linked Pebble checkpoint directory using
// checkpointFn(ckptDir), computes each file's size and CRC32C checksum,
// registers the pin under a unique monotonic pinID, and returns an idempotent
// unpin function that defers directory deletion until all in-flight
// ReadChunkForPin calls finish.
func (m *Manager) PinWithHandle(checkpointFn func(destDir string) error) (uint64, []FileInfo, func(), error) {
	pinID, err := m.BeginPin(checkpointFn)
	if err != nil {
		return 0, nil, nil, err
	}
	files, unpin, err := m.FinishPin(pinID)
	if err != nil {
		return 0, nil, nil, err
	}
	return pinID, files, unpin, nil
}

func (m *Manager) releasePin(pin *pinnedCheckpoint) {
	var removeDir string
	m.mu.Lock()
	pin.unpinned = true
	if pin.refs == 0 && !pin.removed {
		pin.removed = true
		removeDir = pin.dir
		delete(m.pinsByID, pin.id)
		m.activePinReads++
	}
	m.mu.Unlock()
	if removeDir != "" {
		_ = m.fs.RemoveAll(removeDir)
		_ = SyncParentDir(m.fs, m.ParentDir())
		m.mu.Lock()
		m.activePinReads--
		if m.activePinReads == 0 {
			m.ioCond.Broadcast()
		}
		m.mu.Unlock()
	}
}

// ReadChunkForPin reads bytes at offset off from file name strictly within
// active snapshot pinID. Unknown or released pinIDs return ErrPinNotActive.
func (m *Manager) ReadChunkForPin(pinID uint64, name string, off int64, buf []byte) (int, error) {
	if !ValidFilename(name) {
		return 0, fmt.Errorf("%w: invalid snapshot filename %q", ErrInvalidArg, name)
	}
	if off < 0 {
		return 0, fmt.Errorf("%w: negative snapshot read offset %d", ErrInvalidArg, off)
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return 0, ErrClosed
	}
	pin := m.pinsByID[pinID]
	if pin == nil || pin.unpinned {
		m.mu.Unlock()
		return 0, fmt.Errorf("%w: pin %d", ErrPinNotActive, pinID)
	}
	if _, ok := pin.files[name]; !ok {
		m.mu.Unlock()
		return 0, fmt.Errorf("%w: %q in pin %d", ErrFileNotInPin, name, pinID)
	}
	pin.refs++
	m.activePinReads++
	dir := pin.dir
	m.mu.Unlock()

	defer func() {
		var removeDir string
		m.mu.Lock()
		pin.refs--
		if pin.unpinned && pin.refs == 0 && !pin.removed {
			pin.removed = true
			removeDir = pin.dir
			delete(m.pinsByID, pin.id)
		}
		m.mu.Unlock()
		if removeDir != "" {
			_ = m.fs.RemoveAll(removeDir)
			_ = SyncParentDir(m.fs, m.ParentDir())
		}
		m.mu.Lock()
		m.activePinReads--
		if m.activePinReads == 0 {
			m.ioCond.Broadcast()
		}
		m.mu.Unlock()
	}()

	f, err := m.fs.Open(m.fs.PathJoin(dir, name))
	if err != nil {
		return 0, err
	}
	n, readErr := f.ReadAt(buf, off)
	closeErr := f.Close()
	if readErr != nil {
		return n, readErr
	}
	return n, closeErr
}

// PrepareInstallStaging wipes local target and staging directories, creates a
// clean sibling staging directory (<dir>.install), syncs ParentDir, rotates
// SnapshotInstanceID, and activates install mode.
func (m *Manager) PrepareInstallStaging() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return ErrClosed
	}
	for m.installDraining {
		m.ioCond.Wait()
	}
	if m.closed {
		m.mu.Unlock()
		return ErrClosed
	}
	m.installing = false
	m.installDir = ""
	m.finalizedFiles = nil
	m.installDraining = true
	for m.activeInstallIO > 0 {
		m.ioCond.Wait()
	}
	if m.closed {
		m.installDraining = false
		m.ioCond.Broadcast()
		m.mu.Unlock()
		return ErrClosed
	}
	m.mu.Unlock()

	activated := false
	defer func() {
		if !activated {
			m.mu.Lock()
			m.installDraining = false
			m.ioCond.Broadcast()
			m.mu.Unlock()
		}
	}()

	m.RotateInstanceID()

	installDir := m.InstallDirPath()
	if err := m.fs.RemoveAll(m.InitDirPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := m.fs.RemoveAll(installDir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := m.fs.RemoveAll(m.dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := m.fs.MkdirAll(installDir, 0o755); err != nil {
		return err
	}
	if err := SyncParentDir(m.fs, m.ParentDir()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		_ = m.fs.RemoveAll(installDir)
		return ErrClosed
	}
	m.installing = true
	m.installDir = installDir
	m.finalizedFiles = make(map[string]struct{})
	m.installDraining = false
	m.ioCond.Broadcast()
	activated = true
	m.mu.Unlock()
	return nil
}

// WriteChunk writes data at offset off of file name inside the active install
// staging directory. Safe for concurrent calls across distinct files. Rejects
// writes to files that have already been finalized via FinalizeFile.
func (m *Manager) WriteChunk(name string, off int64, data []byte) error {
	if !ValidFilename(name) {
		return fmt.Errorf("%w: invalid snapshot filename %q", ErrInvalidArg, name)
	}
	if off < 0 {
		return fmt.Errorf("%w: negative snapshot write offset %d", ErrInvalidArg, off)
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return ErrClosed
	}
	if !m.installing || m.installDraining || m.installDir == "" {
		m.mu.Unlock()
		return ErrInstallNotActive
	}
	if _, finalized := m.finalizedFiles[name]; finalized {
		m.mu.Unlock()
		return fmt.Errorf("%w: %q", ErrFileAlreadyFinalized, name)
	}
	dir := m.installDir
	m.activeInstallIO++
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		m.activeInstallIO--
		if m.activeInstallIO == 0 {
			m.ioCond.Broadcast()
		}
		m.mu.Unlock()
	}()

	f, err := m.fs.OpenReadWrite(m.fs.PathJoin(dir, name), vfs.WriteCategoryUnspecified)
	if err != nil {
		return err
	}
	for written := 0; written < len(data); {
		n, wErr := f.WriteAt(data[written:], off+int64(written))
		if wErr != nil {
			_ = f.Close()
			return wErr
		}
		if n == 0 {
			_ = f.Close()
			return io.ErrShortWrite
		}
		written += n
	}
	return f.Close()
}

// FinalizeFile ensures file name exists in the active staging directory
// (creating an empty file for zero-byte entries), unconditionally verifies
// full-file Castagnoli CRC32C against expectedCRC32C (0 matches only empty
// files), fsyncs the file, and syncs the staging directory.
func (m *Manager) FinalizeFile(name string, expectedCRC32C uint32) error {
	if !ValidFilename(name) {
		return fmt.Errorf("%w: invalid snapshot filename %q", ErrInvalidArg, name)
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return ErrClosed
	}
	if !m.installing || m.installDraining || m.installDir == "" {
		m.mu.Unlock()
		return ErrInstallNotActive
	}
	dir := m.installDir
	m.activeInstallIO++
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		m.activeInstallIO--
		if m.activeInstallIO == 0 {
			m.ioCond.Broadcast()
		}
		m.mu.Unlock()
	}()

	fullPath := m.fs.PathJoin(dir, name)
	f, err := m.fs.OpenReadWrite(fullPath, vfs.WriteCategoryUnspecified)
	if err != nil {
		return err
	}
	var buf [64 << 10]byte
	gotCRC, _, crcErr := crc32cReaderAt(context.Background(), f, buf[:])
	if crcErr != nil {
		_ = f.Close()
		return fmt.Errorf("pebblesnap: checksum staged file %q: %w", name, crcErr)
	}
	if gotCRC != expectedCRC32C {
		mismatchErr := fmt.Errorf("%w: file %q got 0x%08x want 0x%08x",
			ErrChecksumMismatch, name, gotCRC, expectedCRC32C)
		var errs []error
		errs = append(errs, mismatchErr)
		if closeErr := f.Close(); closeErr != nil {
			errs = append(errs, fmt.Errorf("pebblesnap: close corrupt staged file %q: %w", name, closeErr))
		}
		if rmErr := m.fs.Remove(fullPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("pebblesnap: remove corrupt staged file %q: %w", name, rmErr))
		}
		if syncErr := SyncDir(m.fs, dir); syncErr != nil && !errors.Is(syncErr, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("pebblesnap: syncdir after corrupt staged file %q: %w", name, syncErr))
		}
		return errors.Join(errs...)
	}
	syncErr := f.Sync()
	closeErr := f.Close()
	if syncErr != nil {
		return syncErr
	}
	if closeErr != nil {
		return closeErr
	}
	if err := SyncDir(m.fs, dir); err != nil {
		return err
	}
	m.mu.Lock()
	if m.installing && m.installDir == dir {
		if m.finalizedFiles == nil {
			m.finalizedFiles = make(map[string]struct{})
		}
		m.finalizedFiles[name] = struct{}{}
	}
	m.mu.Unlock()
	return nil
}

// PruneStaging removes all entries in the active staging directory whose names
// are not in keep, and syncs the staging directory if anything was removed.
func (m *Manager) PruneStaging(keep map[string]struct{}) error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return ErrClosed
	}
	if !m.installing || m.installDraining || m.installDir == "" {
		m.mu.Unlock()
		return ErrInstallNotActive
	}
	dir := m.installDir
	m.activeInstallIO++
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		m.activeInstallIO--
		if m.activeInstallIO == 0 {
			m.ioCond.Broadcast()
		}
		m.mu.Unlock()
	}()

	names, err := m.fs.List(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	removed := false
	var pruned []string
	for _, name := range names {
		if _, ok := keep[name]; ok {
			continue
		}
		if err := m.fs.RemoveAll(m.fs.PathJoin(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		pruned = append(pruned, name)
		removed = true
	}
	if len(pruned) > 0 {
		m.mu.Lock()
		for _, name := range pruned {
			delete(m.finalizedFiles, name)
		}
		m.mu.Unlock()
	}
	if removed {
		if err := SyncDir(m.fs, dir); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// CommitInstall verifies every entry in the staging directory was finalized via
// FinalizeFile (pruning and rejecting any unverified files), syncs the staging
// directory, replaces targetDir (defaulting to m.Dir() when empty) via atomic
// rename, syncs the parent directory, exits install mode, and rotates
// SnapshotInstanceID.
func (m *Manager) CommitInstall(targetDir string) error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return ErrClosed
	}
	for m.installDraining {
		m.ioCond.Wait()
	}
	if m.closed {
		m.mu.Unlock()
		return ErrClosed
	}
	if !m.installing || m.installDir == "" {
		m.mu.Unlock()
		return ErrInstallNotActive
	}
	stagingDir := m.installDir
	m.installDraining = true
	for m.activeInstallIO > 0 {
		m.ioCond.Wait()
	}
	if m.closed {
		m.installDraining = false
		m.ioCond.Broadcast()
		m.mu.Unlock()
		return ErrClosed
	}
	if !m.installing || m.installDir != stagingDir {
		m.installDraining = false
		m.ioCond.Broadcast()
		m.mu.Unlock()
		return ErrInstallNotActive
	}
	finalized := maps.Clone(m.finalizedFiles)
	m.mu.Unlock()

	// Keep installDraining=true across validation + SyncDir + RemoveAll + Rename
	// so concurrent WriteChunk/FinalizeFile/PruneStaging calls cannot mutate
	// stagingDir while it is being committed.
	renamed := false
	defer func() {
		if renamed {
			// Always rotate after Rename before clearing installDraining so even
			// a post-rename SyncParentDir error cannot leave stale SST CRCs cached.
			m.RotateInstanceID()
		}
		m.mu.Lock()
		if renamed {
			m.installing = false
			m.installDir = ""
			m.finalizedFiles = nil
		}
		m.installDraining = false
		m.ioCond.Broadcast()
		m.mu.Unlock()
	}()

	names, listErr := m.fs.List(stagingDir)
	if listErr != nil {
		return fmt.Errorf("pebblesnap: list install staging %s: %w", stagingDir, listErr)
	}
	var unexpected []string
	var cleanupErrs []error
	for _, name := range names {
		// Pebble may create a zero-byte LOCK file if a caller pre-validates
		// stagingDir via ReadOnly pebble.Open before CommitInstall (FinishPin
		// likewise skips LOCK).
		if name == "LOCK" {
			continue
		}
		if _, ok := finalized[name]; ok {
			continue
		}
		unexpected = append(unexpected, name)
		if rmErr := m.fs.RemoveAll(m.fs.PathJoin(stagingDir, name)); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			cleanupErrs = append(cleanupErrs, fmt.Errorf("pebblesnap: prune unfinalized staged file %q: %w", name, rmErr))
		}
	}
	if len(unexpected) > 0 {
		sort.Strings(unexpected)
		if syncErr := SyncDir(m.fs, stagingDir); syncErr != nil && !errors.Is(syncErr, os.ErrNotExist) {
			cleanupErrs = append(cleanupErrs, fmt.Errorf("pebblesnap: syncdir after pruning unfinalized staged files: %w", syncErr))
		}
		baseErr := fmt.Errorf("%w: %v", ErrUnfinalizedFile, unexpected)
		if len(cleanupErrs) > 0 {
			return errors.Join(append([]error{baseErr}, cleanupErrs...)...)
		}
		return baseErr
	}

	if targetDir == "" {
		targetDir = m.dir
	} else {
		targetDir = m.fs.PathJoin(targetDir)
	}

	if err := SyncDir(m.fs, stagingDir); err != nil {
		return err
	}
	m.RotateInstanceID()
	if err := m.fs.RemoveAll(targetDir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := m.fs.Rename(stagingDir, targetDir); err != nil {
		return err
	}
	// Mark renamed immediately after Rename so a post-rename error never leaves
	// m.installing/m.installDir pointing at the moved directory and always
	// rotates SnapshotInstanceID in the defer.
	renamed = true

	if err := SyncParentDir(m.fs, m.fs.PathDir(targetDir)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// AbortInstall exits install mode, rotates SnapshotInstanceID, removes the
// staging directory if present, and syncs ParentDir.
func (m *Manager) AbortInstall() error {
	m.mu.Lock()
	for m.installDraining {
		m.ioCond.Wait()
	}
	dir := m.installDir
	m.installing = false
	m.installDir = ""
	m.finalizedFiles = nil
	m.installDraining = true
	for m.activeInstallIO > 0 {
		m.ioCond.Wait()
	}
	m.mu.Unlock()

	defer func() {
		// Rotate again after removing staging dir so no concurrent pin can
		// bind pre-abort state to the post-abort instance ID.
		m.RotateInstanceID()
		m.mu.Lock()
		m.installDraining = false
		m.ioCond.Broadcast()
		m.mu.Unlock()
	}()

	m.RotateInstanceID()

	if dir == "" {
		return nil
	}
	if _, statErr := m.fs.Stat(dir); statErr == nil {
		if err := m.fs.RemoveAll(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := SyncParentDir(m.fs, m.ParentDir()); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}
	return nil
}

// Quarantine moves targetDir (defaulting to m.Dir() when empty) into
// <targetDir>.quarantine (or deletes it when it alone exceeds
// sys.QuarantineMaxBytes), prunes oldest entries to stay under
// sys.QuarantineMaxBytes, syncs affected directories, and rotates
// SnapshotInstanceID.
func (m *Manager) Quarantine(targetDir string, lsn uint64, now time.Time, level slog.Level, attrs ...any) error {
	m.RotateInstanceID()

	if targetDir == "" {
		targetDir = m.dir
	} else {
		targetDir = m.fs.PathJoin(targetDir)
	}
	parentDir := m.fs.PathDir(targetDir)
	baseName := m.fs.PathBase(targetDir)
	quarRoot := targetDir + ".quarantine"

	if _, err := m.fs.Stat(targetDir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	// Rotate again after removing or renaming targetDir so a concurrent BeginPin
	// racing before Rename/RemoveAll cannot populate the post-quarantine cache.
	defer m.RotateInstanceID()
	size, err := m.dirTotalBytes(targetDir)
	if err != nil {
		return err
	}
	logr := m.log()
	logAttrs := append(slices.Clone(attrs), "bytes", size)
	if size > sys.QuarantineMaxBytes {
		logr.Error("statestore: local data ahead of the WAL is above the quarantine cap and is deleted", logAttrs...)
		return errors.Join(m.fs.RemoveAll(targetDir), SyncParentDir(m.fs, parentDir))
	}

	if err := m.fs.MkdirAll(quarRoot, 0o755); err != nil {
		return err
	}
	baseEntry := fmt.Sprintf("%s-%d-%d", baseName, lsn, now.Unix())
	entry := baseEntry
	dest := m.fs.PathJoin(quarRoot, entry)
	for suffix := 1; ; suffix++ {
		_, statErr := m.fs.Stat(dest)
		if errors.Is(statErr, os.ErrNotExist) {
			break
		}
		if statErr != nil {
			return statErr
		}
		entry = fmt.Sprintf("%s-%d", baseEntry, suffix)
		dest = m.fs.PathJoin(quarRoot, entry)
	}
	if err := m.fs.Rename(targetDir, dest); err != nil {
		return err
	}
	if err := errors.Join(SyncDir(m.fs, quarRoot), SyncParentDir(m.fs, parentDir)); err != nil {
		return err
	}
	logr.Log(context.Background(), level, "statestore: local data ahead of the WAL is moved to quarantine", append(logAttrs, "entry", entry)...)

	names, err := m.fs.List(quarRoot)
	if err != nil {
		return err
	}
	slices.SortFunc(names, sys.CompareQuarantineEntriesNewestFirst)
	var total int64
	for _, n := range names {
		full := m.fs.PathJoin(quarRoot, n)
		sz, szErr := m.dirTotalBytes(full)
		if szErr != nil {
			logr.Warn("statestore: failed to measure quarantine entry", append(logAttrs, "entry", n, "err", szErr)...)
			continue
		}
		if total+sz > sys.QuarantineMaxBytes {
			if rmErr := m.fs.RemoveAll(full); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				logr.Warn("statestore: failed to prune quarantine entry", append(logAttrs, "entry", n, "err", rmErr)...)
			}
			continue
		}
		total += sz
	}
	return SyncDir(m.fs, quarRoot)
}

func (m *Manager) dirTotalBytes(dir string) (int64, error) {
	names, err := m.fs.List(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, err
	}
	var total int64
	for _, name := range names {
		full := m.fs.PathJoin(dir, name)
		info, statErr := m.fs.Stat(full)
		if statErr != nil {
			if errors.Is(statErr, os.ErrNotExist) {
				continue
			}
			return 0, statErr
		}
		if info.IsDir() {
			sub, subErr := m.dirTotalBytes(full)
			if subErr != nil {
				return 0, subErr
			}
			total += sub
		} else {
			total += info.Size()
		}
	}
	return total, nil
}

// Close drains active staging I/O and active pin reads, marks all pins
// released, removes unreferenced pin directories and any active staging
// directory, and rejects future calls with ErrClosed. Safe to call multiple
// times.
func (m *Manager) Close() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	m.installing = false
	m.ioCond.Broadcast()
	for m.installDraining || m.activeInstallIO > 0 || m.activePinReads > 0 {
		m.ioCond.Wait()
	}
	dir := m.installDir
	m.installDir = ""
	m.finalizedFiles = nil
	m.crcCache = nil
	m.crcCacheInstance = 0

	var removeDirs []string
	for id, pp := range m.pendingPins {
		removeDirs = append(removeDirs, pp.dir)
		delete(m.pendingPins, id)
	}
	for id, pin := range m.pinsByID {
		pin.unpinned = true
		if pin.refs == 0 && !pin.removed {
			pin.removed = true
			removeDirs = append(removeDirs, pin.dir)
			delete(m.pinsByID, id)
		}
	}
	m.mu.Unlock()

	var errs []error
	for _, d := range removeDirs {
		if err := m.fs.RemoveAll(d); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	if dir != "" {
		if err := m.fs.RemoveAll(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func crc32cPath(ctx context.Context, fs vfs.FS, path string, buf []byte) (uint32, int64, error) {
	f, err := fs.Open(path)
	if err != nil {
		return 0, 0, err
	}
	sum, n, readErr := crc32cReaderAt(ctx, f, buf)
	closeErr := f.Close()
	if readErr != nil {
		return 0, n, readErr
	}
	return sum, n, closeErr
}

func crc32cReaderAt(ctx context.Context, r io.ReaderAt, buf []byte) (uint32, int64, error) {
	h := crc32.New(crc32cTable)
	var off int64
	for {
		if err := ctx.Err(); err != nil {
			return 0, off, err
		}
		n, err := r.ReadAt(buf, off)
		if n > 0 {
			_, _ = h.Write(buf[:n])
			off += int64(n)
		}
		if errors.Is(err, io.EOF) {
			return h.Sum32(), off, nil
		}
		if err != nil {
			return 0, off, err
		}
		if n == 0 {
			return 0, off, io.ErrUnexpectedEOF
		}
	}
}
