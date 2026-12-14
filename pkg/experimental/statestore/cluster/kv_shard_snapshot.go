package cluster

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log/slog"
	"math"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine/kvpebble"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

const (
	// KVPebbleSnapshotEngineTag identifies Pebble checkpoint snapshots.
	KVPebbleSnapshotEngineTag = "pebble/v1"
	// KVMemSnapshotEngineTag identifies serialized MemEngine snapshots.
	KVMemSnapshotEngineTag = "mem/v1"

	kvMemSnapFilename    = "kv.snap"
	kvMemSnapTmpFilename = "kv.snap.tmp"
	kvMemSnapMagic       = uint32(0x4B56534E) // "KVSN"
	kvMemSnapVersion     = uint8(2)
)

var (
	kvSnapCRC32Table          = crc32.MakeTable(crc32.Castagnoli)
	fallbackSnapshotInstIDSeq atomic.Uint64
)

func nextSnapshotInstanceID() uint64 {
	var b [8]byte
	if _, err := rand.Read(b[:]); err == nil {
		if v := binary.LittleEndian.Uint64(b[:]); v != 0 {
			return v
		}
	}
	v := fallbackSnapshotInstIDSeq.Add(1)
	if v == 0 {
		v = fallbackSnapshotInstIDSeq.Add(1)
	}
	return v
}

// ReusableKVSnapshotEngine is an optional extension of KVSnapshotEngine for
// backends with write-once immutable snapshot files (such as Pebble SSTs).
type ReusableKVSnapshotEngine interface {
	SnapshotInstanceID() uint64
	IsImmutableSnapshotFile(family SnapshotFileFamily, name string) bool
	PruneSnapshotInstall(keep map[string]struct{}) error
}

// KVSnapshotEngine abstracts storage engine open, install markers, quarantine,
// and FileSnapshotStore file transfer for a KVShard so both kvpebble.Engine and
// kvstore.MemEngine share one shard lifecycle shell.
type KVSnapshotEngine interface {
	EngineTag() string
	Open() (kvengine.Engine, error)
	HasInstallMarker() (bool, error)
	WriteInstallMarker() error
	RemoveInstallMarker() error
	HasLocalData() (bool, error)
	WipeLocal() error
	Quarantine(lsn uint64, now time.Time, level slog.Level, attrs ...any) error

	PinSnapshot(eng kvengine.Engine, minSnapLSN uint64) (uint64, []SnapshotFile, func(), error)
	ReadSnapshotChunk(family SnapshotFileFamily, name string, off int64, buf []byte) (int, error)
	WipeForInstall() error
	WriteSnapshotChunk(family SnapshotFileFamily, name string, off int64, data []byte) error
	FinalizeSnapshotFile(family SnapshotFileFamily, name string) error
	CommitInstall(snapLSN uint64) (kvengine.Engine, error)
	AbortInstall()
	Close() error
}

// PinnedKVSnapshotEngine is an optional extension of KVSnapshotEngine that
// binds each snapshot pin to a unique handle so overlapping catchup sessions
// always read chunks from their own pinned snapshot files.
type PinnedKVSnapshotEngine interface {
	PinSnapshotWithHandle(eng kvengine.Engine, minSnapLSN uint64) (pinID uint64, actualSnapLSN uint64, files []SnapshotFile, unpin func(), err error)
	ReadSnapshotChunkForPin(pinID uint64, family SnapshotFileFamily, name string, off int64, buf []byte) (int, error)
}

func validSnapshotFilename(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	return !strings.ContainsAny(name, "/\\")
}

// PebbleKVSnapshotter implements KVSnapshotEngine for kvpebble.Engine using
// hardlinked Pebble checkpoints and atomic directory swap on install.
type PebbleKVSnapshotter struct {
	opts kvpebble.Options
	fs   vfs.FS

	instanceID atomic.Uint64

	mu         sync.Mutex
	nextPinID  uint64
	pins       []*pebblePinnedSnapshot
	pinsByID   map[uint64]*pebblePinnedSnapshot
	installing bool
	installDir string
}

type pebblePinnedSnapshot struct {
	id       uint64
	lsn      uint64
	dir      string
	files    map[string]struct{}
	refs     int
	unpinned bool
}

var (
	_ KVSnapshotEngine         = (*PebbleKVSnapshotter)(nil)
	_ PinnedKVSnapshotEngine   = (*PebbleKVSnapshotter)(nil)
	_ ReusableKVSnapshotEngine = (*PebbleKVSnapshotter)(nil)
)

// NewPebbleKVSnapshotter constructs a KVSnapshotEngine backed by kvpebble.Engine
// at opts.Dir on opts.FS (defaulting to vfs.Default when opts.FS is nil).
func NewPebbleKVSnapshotter(opts kvpebble.Options) (*PebbleKVSnapshotter, error) {
	if opts.Dir == "" {
		return nil, fmt.Errorf("cluster: PebbleKVSnapshotter requires non-empty Dir: %w", statestore.ErrInvalidArg)
	}
	fs := opts.FS
	if fs == nil {
		fs = vfs.Default
	}
	opts.Dir = fs.PathJoin(opts.Dir)
	if opts.Dir == "" || opts.Dir == "." || opts.Dir == "/" ||
		strings.HasSuffix(opts.Dir, "/") || strings.HasSuffix(opts.Dir, string(os.PathSeparator)) {
		return nil, fmt.Errorf("cluster: PebbleKVSnapshotter requires a non-root Dir: %w", statestore.ErrInvalidArg)
	}
	opts.FS = fs
	return &PebbleKVSnapshotter{
		opts: opts,
		fs:   fs,
	}, nil
}

func (p *PebbleKVSnapshotter) EngineTag() string {
	return KVPebbleSnapshotEngineTag
}

func (p *PebbleKVSnapshotter) parentDir() string {
	return p.fs.PathDir(p.opts.Dir)
}

func (p *PebbleKVSnapshotter) baseName() string {
	return p.fs.PathBase(p.opts.Dir)
}

func (p *PebbleKVSnapshotter) markerPath() string {
	return p.opts.Dir + ".install.inprogress"
}

func (p *PebbleKVSnapshotter) initDirPath() string {
	return p.opts.Dir + ".init"
}

func (p *PebbleKVSnapshotter) installDirPath() string {
	return p.opts.Dir + ".install"
}

func (p *PebbleKVSnapshotter) quarantineRoot() string {
	return p.opts.Dir + ".quarantine"
}

func syncVFSDir(fs vfs.FS, dir string) error {
	d, err := fs.OpenDir(dir)
	if err != nil && dir == "." && errors.Is(err, os.ErrNotExist) {
		d, err = fs.OpenDir("")
	}
	if err != nil {
		return err
	}
	syncErr := d.Sync()
	closeErr := d.Close()
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}

func (p *PebbleKVSnapshotter) cleanupLeftoverCheckpoints() {
	parent := p.parentDir()
	prefix := p.baseName() + ".ckpt-"
	names, err := p.fs.List(parent)
	if err != nil && parent == "." && errors.Is(err, os.ErrNotExist) {
		names, err = p.fs.List("")
	}
	if err != nil {
		return
	}
	p.mu.Lock()
	active := make(map[string]struct{}, len(p.pins))
	for _, pin := range p.pins {
		active[p.fs.PathBase(pin.dir)] = struct{}{}
	}
	p.mu.Unlock()
	removed := false
	for _, name := range names {
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		if _, pinned := active[name]; pinned {
			continue
		}
		if rmErr := p.fs.RemoveAll(p.fs.PathJoin(parent, name)); rmErr == nil {
			removed = true
		}
	}
	if removed {
		_ = syncParentDir(p.fs, parent)
	}
}

func syncParentDir(fs vfs.FS, dir string) error {
	if fs == vfs.Default {
		d, err := os.Open(dir)
		if err != nil {
			return err
		}
		syncErr := d.Sync()
		closeErr := d.Close()
		if syncErr != nil {
			return syncErr
		}
		return closeErr
	}
	return syncVFSDir(fs, dir)
}

func (p *PebbleKVSnapshotter) Open() (kvengine.Engine, error) {
	p.cleanupLeftoverCheckpoints()

	// Remove any leftover staging directory from an interrupted first-time
	// initialization. Existing non-empty database directories are never wiped.
	initDir := p.initDirPath()
	if _, err := p.fs.Stat(initDir); err == nil {
		if rmErr := p.fs.RemoveAll(initDir); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return nil, fmt.Errorf("cluster: remove leftover kv init dir: %w", rmErr)
		}
		if syncErr := syncParentDir(p.fs, p.parentDir()); syncErr != nil && !errors.Is(syncErr, os.ErrNotExist) {
			return nil, fmt.Errorf("cluster: sync parent dir after removing leftover kv init dir: %w", syncErr)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("cluster: stat kv init dir: %w", err)
	}

	needsInit := false
	removeEmptyDir := false
	info, statErr := p.fs.Stat(p.opts.Dir)
	switch {
	case errors.Is(statErr, os.ErrNotExist):
		needsInit = true
	case statErr != nil:
		return nil, fmt.Errorf("cluster: stat kv dir: %w", statErr)
	case info.IsDir():
		names, listErr := p.fs.List(p.opts.Dir)
		if listErr != nil {
			return nil, fmt.Errorf("cluster: list kv dir: %w", listErr)
		}
		if len(names) == 0 {
			needsInit = true
			removeEmptyDir = true
		}
	}

	if needsInit {
		// Initialize brand-new databases in a sibling staging directory and
		// rename atomically so a crash during initial Pebble creation cannot
		// leave a corrupt partial database at opts.Dir.
		initOpts := p.opts
		initOpts.Dir = initDir
		eng, err := kvpebble.Open(initOpts)
		if err != nil {
			_ = p.fs.RemoveAll(initDir)
			return nil, err
		}
		if err := eng.Close(); err != nil {
			_ = p.fs.RemoveAll(initDir)
			return nil, fmt.Errorf("cluster: close staged kv init engine: %w", err)
		}
		if err := syncVFSDir(p.fs, initDir); err != nil {
			_ = p.fs.RemoveAll(initDir)
			return nil, fmt.Errorf("cluster: sync staged kv init dir: %w", err)
		}
		if removeEmptyDir {
			if err := p.fs.Remove(p.opts.Dir); err != nil && !errors.Is(err, os.ErrNotExist) {
				_ = p.fs.RemoveAll(initDir)
				return nil, fmt.Errorf("cluster: remove empty kv dir before init rename: %w", err)
			}
		}
		if err := p.fs.Rename(initDir, p.opts.Dir); err != nil {
			_ = p.fs.RemoveAll(initDir)
			return nil, fmt.Errorf("cluster: rename staged kv init dir: %w", err)
		}
		if err := syncParentDir(p.fs, p.parentDir()); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("cluster: sync parent dir after creating kv dir: %w", err)
		}
	}

	eng, err := kvpebble.Open(p.opts)
	if err != nil {
		return nil, err
	}
	p.instanceID.Store(nextSnapshotInstanceID())
	return eng, nil
}

func (p *PebbleKVSnapshotter) SnapshotInstanceID() uint64 {
	return p.instanceID.Load()
}

func (p *PebbleKVSnapshotter) IsImmutableSnapshotFile(family SnapshotFileFamily, name string) bool {
	return family == SnapshotFamilyBlock && validSnapshotFilename(name) && strings.HasSuffix(name, ".sst")
}

func (p *PebbleKVSnapshotter) PruneSnapshotInstall(keep map[string]struct{}) error {
	p.mu.Lock()
	installing := p.installing
	dir := p.installDir
	p.mu.Unlock()
	if !installing || dir == "" {
		return errors.New("cluster: pebble snapshot install is not active")
	}
	names, err := p.fs.List(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	removed := false
	for _, name := range names {
		if _, ok := keep[name]; ok {
			continue
		}
		if err := p.fs.RemoveAll(p.fs.PathJoin(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		removed = true
	}
	if removed {
		if err := syncVFSDir(p.fs, dir); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func (p *PebbleKVSnapshotter) HasInstallMarker() (bool, error) {
	_, err := p.fs.Stat(p.markerPath())
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, fmt.Errorf("cluster: stat kv install marker: %w", err)
}

func (p *PebbleKVSnapshotter) WriteInstallMarker() error {
	return writePebbleInstallMarker(p.fs, p.parentDir(), p.markerPath(), "kv")
}

// writePebbleInstallMarker opens an existing marker in place.  pebble Create
// removes the file first.  if creation then fails, the next process cannot
// tell that the shard released its WAL records.
func writePebbleInstallMarker(fs vfs.FS, parent, path, kind string) error {
	_, statErr := fs.Stat(path)
	existed := statErr == nil
	if !existed && !errors.Is(statErr, os.ErrNotExist) {
		return fmt.Errorf("cluster: stat %s install marker before write (%w): %w", kind, engine.ErrInstallMarkerIndeterminate, statErr)
	}
	if err := sys.MkdirAllSynced(vfsDirs{fs: fs}, parent); err != nil {
		if existed {
			return fmt.Errorf("cluster: mkdir for %s install marker (%w): %w", kind, engine.ErrInstallMarkerIndeterminate, err)
		}
		return fmt.Errorf("cluster: mkdir for %s install marker: %w", kind, err)
	}

	var f vfs.File
	var err error
	if existed {
		f, err = fs.OpenReadWrite(path, vfs.WriteCategoryUnspecified)
		if err != nil {
			return fmt.Errorf("cluster: open %s install marker (%w): %w", kind, engine.ErrInstallMarkerIndeterminate, err)
		}
	} else {
		f, err = fs.Create(path, vfs.WriteCategoryUnspecified)
		if err != nil {
			return fmt.Errorf("cluster: create %s install marker: %w", kind, err)
		}
	}

	cleanup := func(op string, opErr error) error {
		if existed {
			return fmt.Errorf("cluster: %s %s install marker (%w): %w", op, kind, engine.ErrInstallMarkerIndeterminate, opErr)
		}
		if rmErr := fs.Remove(path); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return fmt.Errorf("cluster: %s %s install marker (%w): %w (cleanup remove: %w)", op, kind, engine.ErrInstallMarkerIndeterminate, opErr, rmErr)
		}
		if syncErr := syncParentDir(fs, parent); syncErr != nil {
			return fmt.Errorf("cluster: %s %s install marker (%w): %w (cleanup syncdir: %w)", op, kind, engine.ErrInstallMarkerIndeterminate, opErr, syncErr)
		}
		return fmt.Errorf("cluster: %s %s install marker: %w", op, kind, opErr)
	}
	if _, err := f.Write([]byte("inprogress\n")); err != nil {
		_ = f.Close()
		return cleanup("write", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return cleanup("sync", err)
	}
	if err := f.Close(); err != nil {
		return cleanup("close", err)
	}
	if err := syncParentDir(fs, parent); err != nil {
		return cleanup("sync parent dir for", err)
	}
	return nil
}

func (p *PebbleKVSnapshotter) RemoveInstallMarker() error {
	if err := p.fs.Remove(p.markerPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("cluster: remove kv install marker: %w", err)
	}
	if err := syncVFSDir(p.fs, p.parentDir()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("cluster: sync parent dir after removing kv install marker: %w", err)
	}
	return nil
}

func (p *PebbleKVSnapshotter) HasLocalData() (bool, error) {
	names, err := p.fs.List(p.opts.Dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return len(names) > 0, nil
}

func (p *PebbleKVSnapshotter) WipeLocal() error {
	p.instanceID.Store(0)
	p.cleanupLeftoverCheckpoints()
	if err := p.fs.RemoveAll(p.initDirPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := p.fs.RemoveAll(p.installDirPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := p.fs.RemoveAll(p.opts.Dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := syncVFSDir(p.fs, p.parentDir()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (p *PebbleKVSnapshotter) dirTotalBytes(dir string) int64 {
	names, err := p.fs.List(dir)
	if err != nil {
		return 0
	}
	var total int64
	for _, name := range names {
		full := p.fs.PathJoin(dir, name)
		info, err := p.fs.Stat(full)
		if err != nil {
			continue
		}
		if info.IsDir() {
			total += p.dirTotalBytes(full)
		} else {
			total += info.Size()
		}
	}
	return total
}

func (p *PebbleKVSnapshotter) Quarantine(lsn uint64, now time.Time, level slog.Level, attrs ...any) error {
	p.instanceID.Store(0)
	if _, err := p.fs.Stat(p.opts.Dir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	size := p.dirTotalBytes(p.opts.Dir)
	attrs = append(attrs, "bytes", size)
	if size > sys.QuarantineMaxBytes {
		slog.Error("statestore: local data ahead of the WAL is above the quarantine cap and is deleted", attrs...)
		return errors.Join(p.fs.RemoveAll(p.opts.Dir), syncVFSDir(p.fs, p.parentDir()))
	}

	quarRoot := p.quarantineRoot()
	if err := p.fs.MkdirAll(quarRoot, 0o755); err != nil {
		return err
	}
	baseEntry := fmt.Sprintf("%s-%d-%d", p.baseName(), lsn, now.Unix())
	entry := baseEntry
	dest := p.fs.PathJoin(quarRoot, entry)
	for suffix := 1; ; suffix++ {
		_, err := p.fs.Stat(dest)
		if errors.Is(err, os.ErrNotExist) {
			break
		}
		if err != nil {
			return err
		}
		entry = fmt.Sprintf("%s-%d", baseEntry, suffix)
		dest = p.fs.PathJoin(quarRoot, entry)
	}
	if err := p.fs.Rename(p.opts.Dir, dest); err != nil {
		return err
	}
	if err := errors.Join(syncVFSDir(p.fs, quarRoot), syncVFSDir(p.fs, p.parentDir())); err != nil {
		return err
	}
	slog.Log(context.Background(), level, "statestore: local data ahead of the WAL is moved to quarantine", append(attrs, "entry", entry)...)

	// Enforce the quarantine byte cap by keeping newest entries first.
	names, err := p.fs.List(quarRoot)
	if err != nil {
		return err
	}
	prefix := p.baseName() + "-"
	parseQuarantineOrder := func(n string) (int64, int64) {
		var tsField, suffixField string
		if rest, ok := strings.CutPrefix(n, prefix); ok {
			parts := strings.SplitN(rest, "-", 3)
			if len(parts) >= 2 {
				tsField = parts[1]
			}
			if len(parts) >= 3 {
				suffixField = parts[2]
			}
		} else {
			parts := strings.Split(n, "-")
			if len(parts) >= 3 {
				tsField = parts[2]
			}
			if len(parts) >= 4 {
				suffixField = parts[3]
			}
		}
		ts, _ := strconv.ParseInt(tsField, 10, 64)
		sfx, _ := strconv.ParseInt(suffixField, 10, 64)
		return ts, sfx
	}
	slices.SortFunc(names, func(a, b string) int {
		aTS, aSfx := parseQuarantineOrder(a)
		bTS, bSfx := parseQuarantineOrder(b)
		if c := cmp.Compare(bTS, aTS); c != 0 {
			return c
		}
		return cmp.Compare(bSfx, aSfx)
	})
	var total int64
	for _, n := range names {
		full := p.fs.PathJoin(quarRoot, n)
		sz := p.dirTotalBytes(full)
		if total+sz > sys.QuarantineMaxBytes {
			if err := p.fs.RemoveAll(full); err != nil {
				return err
			}
			continue
		}
		total += sz
	}
	return syncVFSDir(p.fs, quarRoot)
}

func (p *PebbleKVSnapshotter) PinSnapshot(eng kvengine.Engine, minSnapLSN uint64) (uint64, []SnapshotFile, func(), error) {
	_, lsn, files, unpin, err := p.PinSnapshotWithHandle(eng, minSnapLSN)
	return lsn, files, unpin, err
}

func (p *PebbleKVSnapshotter) PinSnapshotWithHandle(eng kvengine.Engine, _ uint64) (uint64, uint64, []SnapshotFile, func(), error) {
	pe, ok := eng.(*kvpebble.Engine)
	if !ok || pe == nil {
		return 0, 0, nil, nil, fmt.Errorf("cluster: PebbleKVSnapshotter requires *kvpebble.Engine, got %T", eng)
	}

	p.mu.Lock()
	p.nextPinID++
	pinID := p.nextPinID
	p.mu.Unlock()

	ckptDir := fmt.Sprintf("%s.ckpt-%d", p.opts.Dir, pinID)
	_ = p.fs.RemoveAll(ckptDir)
	lsn, err := pe.Checkpoint(ckptDir)
	if err != nil {
		_ = p.fs.RemoveAll(ckptDir)
		return 0, 0, nil, nil, err
	}

	names, err := p.fs.List(ckptDir)
	if err != nil {
		_ = p.fs.RemoveAll(ckptDir)
		return 0, 0, nil, nil, fmt.Errorf("cluster: list pebble checkpoint %s: %w", ckptDir, err)
	}
	sort.Strings(names)

	files := make([]SnapshotFile, 0, len(names))
	fileSet := make(map[string]struct{}, len(names))
	for _, name := range names {
		if name == "LOCK" {
			continue
		}
		info, err := p.fs.Stat(p.fs.PathJoin(ckptDir, name))
		if err != nil {
			_ = p.fs.RemoveAll(ckptDir)
			return 0, 0, nil, nil, fmt.Errorf("cluster: stat pebble checkpoint file %s: %w", name, err)
		}
		if info.IsDir() {
			continue
		}
		files = append(files, SnapshotFile{
			Family: SnapshotFamilyBlock,
			Name:   name,
			Size:   info.Size(),
		})
		fileSet[name] = struct{}{}
	}

	pin := &pebblePinnedSnapshot{
		id:    pinID,
		lsn:   lsn,
		dir:   ckptDir,
		files: fileSet,
	}
	p.mu.Lock()
	if p.pinsByID == nil {
		p.pinsByID = make(map[uint64]*pebblePinnedSnapshot)
	}
	p.pins = append(p.pins, pin)
	p.pinsByID[pinID] = pin
	p.mu.Unlock()

	var once sync.Once
	unpin := func() {
		once.Do(func() {
			p.releasePin(pin)
		})
	}
	return pinID, lsn, files, unpin, nil
}

func (p *PebbleKVSnapshotter) releasePin(pin *pebblePinnedSnapshot) {
	var removeDir string
	p.mu.Lock()
	pin.unpinned = true
	if pin.refs == 0 {
		removeDir = pin.dir
		p.removePinLocked(pin)
	}
	p.mu.Unlock()
	if removeDir != "" {
		_ = p.fs.RemoveAll(removeDir)
		_ = syncParentDir(p.fs, p.parentDir())
	}
}

func (p *PebbleKVSnapshotter) removePinLocked(target *pebblePinnedSnapshot) {
	delete(p.pinsByID, target.id)
	for i, pin := range p.pins {
		if pin == target {
			p.pins = append(p.pins[:i], p.pins[i+1:]...)
			return
		}
	}
}

func (p *PebbleKVSnapshotter) readFromPin(pin *pebblePinnedSnapshot, name string, off int64, buf []byte) (int, error) {
	defer func() {
		var removeDir string
		p.mu.Lock()
		pin.refs--
		if pin.unpinned && pin.refs == 0 {
			removeDir = pin.dir
			p.removePinLocked(pin)
		}
		p.mu.Unlock()
		if removeDir != "" {
			_ = p.fs.RemoveAll(removeDir)
		}
	}()

	f, err := p.fs.Open(p.fs.PathJoin(pin.dir, name))
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	return f.ReadAt(buf, off)
}

func (p *PebbleKVSnapshotter) ReadSnapshotChunk(family SnapshotFileFamily, name string, off int64, buf []byte) (int, error) {
	if family != SnapshotFamilyBlock {
		return 0, fmt.Errorf("cluster: pebble snapshot has no family %d", family)
	}
	if !validSnapshotFilename(name) {
		return 0, fmt.Errorf("cluster: invalid snapshot filename %q", name)
	}
	if off < 0 {
		return 0, fmt.Errorf("cluster: negative snapshot read offset %d", off)
	}

	p.mu.Lock()
	var pin *pebblePinnedSnapshot
	for i := len(p.pins) - 1; i >= 0; i-- {
		cand := p.pins[i]
		if cand.unpinned {
			continue
		}
		if _, ok := cand.files[name]; ok {
			pin = cand
			pin.refs++
			break
		}
	}
	p.mu.Unlock()
	if pin == nil {
		return 0, fmt.Errorf("cluster: snapshot file %q is not pinned", name)
	}
	return p.readFromPin(pin, name, off, buf)
}

func (p *PebbleKVSnapshotter) ReadSnapshotChunkForPin(pinID uint64, family SnapshotFileFamily, name string, off int64, buf []byte) (int, error) {
	if family != SnapshotFamilyBlock {
		return 0, fmt.Errorf("cluster: pebble snapshot has no family %d", family)
	}
	if !validSnapshotFilename(name) {
		return 0, fmt.Errorf("cluster: invalid snapshot filename %q", name)
	}
	if off < 0 {
		return 0, fmt.Errorf("cluster: negative snapshot read offset %d", off)
	}

	p.mu.Lock()
	cand := p.pinsByID[pinID]
	if cand == nil || cand.unpinned {
		p.mu.Unlock()
		return 0, fmt.Errorf("cluster: snapshot pin %d is not active", pinID)
	}
	if _, ok := cand.files[name]; !ok {
		p.mu.Unlock()
		return 0, fmt.Errorf("cluster: snapshot file %q is not in pin %d", name, pinID)
	}
	cand.refs++
	p.mu.Unlock()
	return p.readFromPin(cand, name, off, buf)
}

func (p *PebbleKVSnapshotter) WipeForInstall() error {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.instanceID.Store(0)
	installDir := p.installDirPath()
	if err := p.fs.RemoveAll(p.initDirPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := p.fs.RemoveAll(installDir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := p.fs.RemoveAll(p.opts.Dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := p.fs.MkdirAll(installDir, 0o755); err != nil {
		return err
	}
	if err := syncVFSDir(p.fs, p.parentDir()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	p.installing = true
	p.installDir = installDir
	return nil
}

func (p *PebbleKVSnapshotter) WriteSnapshotChunk(family SnapshotFileFamily, name string, off int64, data []byte) error {
	if family != SnapshotFamilyBlock {
		return fmt.Errorf("cluster: pebble snapshot has no family %d", family)
	}
	if !validSnapshotFilename(name) {
		return fmt.Errorf("cluster: invalid snapshot filename %q", name)
	}
	if off < 0 {
		return fmt.Errorf("cluster: negative snapshot write offset %d", off)
	}

	p.mu.Lock()
	installing := p.installing
	dir := p.installDir
	p.mu.Unlock()
	if !installing || dir == "" {
		return errors.New("cluster: pebble snapshot install is not active")
	}

	f, err := p.fs.OpenReadWrite(p.fs.PathJoin(dir, name), vfs.WriteCategoryUnspecified)
	if err != nil {
		return err
	}
	for written := 0; written < len(data); {
		n, wErr := f.WriteAt(data[written:], off+int64(written))
		if wErr != nil {
			_ = f.Close()
			return wErr
		}
		written += n
	}
	return f.Close()
}

func (p *PebbleKVSnapshotter) FinalizeSnapshotFile(family SnapshotFileFamily, name string) error {
	if family != SnapshotFamilyBlock {
		return fmt.Errorf("cluster: pebble snapshot has no family %d", family)
	}
	if !validSnapshotFilename(name) {
		return fmt.Errorf("cluster: invalid snapshot filename %q", name)
	}

	p.mu.Lock()
	installing := p.installing
	dir := p.installDir
	p.mu.Unlock()
	if !installing || dir == "" {
		return errors.New("cluster: pebble snapshot install is not active")
	}

	// OpenReadWrite creates an empty file for zero-byte Pebble markers and log
	// files that received no WriteSnapshotChunk call.
	f, err := p.fs.OpenReadWrite(p.fs.PathJoin(dir, name), vfs.WriteCategoryUnspecified)
	if err != nil {
		return err
	}
	syncErr := f.Sync()
	closeErr := f.Close()
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}

func (p *PebbleKVSnapshotter) CommitInstall(_ uint64) (kvengine.Engine, error) {
	p.mu.Lock()
	installing := p.installing
	dir := p.installDir
	p.mu.Unlock()
	if !installing || dir == "" {
		return nil, errors.New("cluster: pebble snapshot install is not active")
	}

	if err := syncVFSDir(p.fs, dir); err != nil {
		return nil, err
	}
	if err := p.fs.RemoveAll(p.opts.Dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err := p.fs.Rename(dir, p.opts.Dir); err != nil {
		return nil, err
	}
	if err := syncVFSDir(p.fs, p.parentDir()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	newEng, err := kvpebble.OpenCheckpoint(p.opts)
	if err != nil {
		return nil, err
	}

	p.instanceID.Store(nextSnapshotInstanceID())
	p.mu.Lock()
	p.installing = false
	p.installDir = ""
	p.mu.Unlock()
	return newEng, nil
}

func (p *PebbleKVSnapshotter) AbortInstall() {
	p.instanceID.Store(0)
	p.mu.Lock()
	dir := p.installDir
	p.installing = false
	p.installDir = ""
	p.mu.Unlock()
	if dir != "" {
		_ = p.fs.RemoveAll(dir)
		_ = syncVFSDir(p.fs, p.parentDir())
	}
}

func (p *PebbleKVSnapshotter) Close() error {
	p.instanceID.Store(0)
	p.mu.Lock()
	pins := p.pins
	p.pins = nil
	p.pinsByID = nil
	dir := p.installDir
	p.installing = false
	p.installDir = ""
	p.mu.Unlock()

	for _, pin := range pins {
		_ = p.fs.RemoveAll(pin.dir)
	}
	if dir != "" {
		_ = p.fs.RemoveAll(dir)
	}
	return nil
}

// -----------------------------------------------------------------------------
// MemKVSnapshotter (*kvstore.MemEngine)
// -----------------------------------------------------------------------------

// MemKVSnapshotter implements KVSnapshotEngine for kvstore.MemEngine using a
// deterministic CRC32C-checked binary snapshot file ("kv.snap"). When metaFS is
// provided, Flush atomically persists kv.snap to metaFS, install markers are
// persisted via engine.WriteInstallMarker, and Quarantine moves kv.snap via
// sys.QuarantineFile.
type MemKVSnapshotter struct {
	metaFS sys.FileStore

	mu         sync.Mutex
	initialEng *kvengine.MemEngine
	memMarker  bool
	nextPinID  uint64
	pins       []*memPinnedSnapshot
	pinsByID   map[uint64]*memPinnedSnapshot
	installing bool
	incoming   map[string][]byte
	finalized  map[string]bool
}

type memPinnedSnapshot struct {
	id   uint64
	data []byte
}

var (
	_ KVSnapshotEngine       = (*MemKVSnapshotter)(nil)
	_ PinnedKVSnapshotEngine = (*MemKVSnapshotter)(nil)
)

// NewMemKVSnapshotter constructs an in-memory KVSnapshotEngine wrapping eng
// (or a fresh kvstore.NewMemEngine() when eng is nil).
func NewMemKVSnapshotter(eng *kvengine.MemEngine) *MemKVSnapshotter {
	return &MemKVSnapshotter{
		initialEng: eng,
	}
}

// NewMemKVSnapshotterWithFS constructs a KVSnapshotEngine wrapping eng with
// durable snapshot persistence, install markers, and quarantine on metaFS.
func NewMemKVSnapshotterWithFS(eng *kvengine.MemEngine, metaFS sys.FileStore) *MemKVSnapshotter {
	return &MemKVSnapshotter{
		initialEng: eng,
		metaFS:     metaFS,
	}
}

type memPersistingEngine struct {
	*kvengine.MemEngine
	metaFS sys.FileStore
}

func (m *memPersistingEngine) Flush() (uint64, error) {
	lsn, err := m.MemEngine.Flush()
	if err != nil {
		return 0, err
	}
	if m.metaFS != nil {
		blob, err := encodeMemEngineSnapshot(m.MemEngine, lsn)
		if err != nil {
			return 0, err
		}
		if err := persistMemSnapFile(m.metaFS, blob); err != nil {
			return 0, err
		}
	}
	return lsn, nil
}

func (m *MemKVSnapshotter) EngineTag() string {
	return KVMemSnapshotEngineTag
}

func (m *MemKVSnapshotter) Open() (kvengine.Engine, error) {
	m.mu.Lock()
	initEng := m.initialEng
	m.initialEng = nil
	m.mu.Unlock()

	if m.metaFS != nil {
		blob, found, err := loadMemSnapFile(m.metaFS)
		if err != nil {
			return nil, err
		}
		if found {
			eng, err := decodeMemEngineSnapshot(blob)
			if err != nil {
				return nil, err
			}
			return &memPersistingEngine{MemEngine: eng, metaFS: m.metaFS}, nil
		}
	}
	if initEng == nil {
		initEng = kvengine.NewMemEngine()
	}
	if m.metaFS != nil {
		return &memPersistingEngine{MemEngine: initEng, metaFS: m.metaFS}, nil
	}
	return initEng, nil
}

func (m *MemKVSnapshotter) HasInstallMarker() (bool, error) {
	if m.metaFS != nil {
		return engine.HasInstallMarker(m.metaFS)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.memMarker, nil
}

func (m *MemKVSnapshotter) WriteInstallMarker() error {
	if m.metaFS != nil {
		return engine.WriteInstallMarker(m.metaFS)
	}
	m.mu.Lock()
	m.memMarker = true
	m.mu.Unlock()
	return nil
}

func (m *MemKVSnapshotter) RemoveInstallMarker() error {
	if m.metaFS != nil {
		return engine.RemoveInstallMarker(m.metaFS)
	}
	m.mu.Lock()
	m.memMarker = false
	m.mu.Unlock()
	return nil
}

func (m *MemKVSnapshotter) HasLocalData() (bool, error) {
	if m.metaFS != nil {
		names, err := m.metaFS.List()
		if err != nil {
			return false, err
		}
		return slices.Contains(names, kvMemSnapFilename), nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.initialEng != nil && m.initialEng.AppliedLSN() > 0, nil
}

func (m *MemKVSnapshotter) WipeLocal() error {
	m.mu.Lock()
	m.initialEng = nil
	m.mu.Unlock()

	if m.metaFS == nil {
		return nil
	}
	var firstErr error
	for _, name := range []string{kvMemSnapFilename, kvMemSnapTmpFilename} {
		if err := m.metaFS.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) && firstErr == nil {
			firstErr = err
		}
	}
	if err := m.metaFS.SyncDir(); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

func (m *MemKVSnapshotter) Quarantine(lsn uint64, now time.Time, level slog.Level, attrs ...any) error {
	m.mu.Lock()
	m.initialEng = nil
	m.mu.Unlock()

	if m.metaFS == nil {
		return nil
	}
	names, err := m.metaFS.List()
	if err != nil {
		return err
	}
	if !slices.Contains(names, kvMemSnapFilename) {
		return nil
	}
	return sys.QuarantineFile(m.metaFS, kvMemSnapFilename, lsn, now, level, attrs...)
}

func (m *MemKVSnapshotter) PinSnapshot(eng kvengine.Engine, minSnapLSN uint64) (uint64, []SnapshotFile, func(), error) {
	_, lsn, files, unpin, err := m.PinSnapshotWithHandle(eng, minSnapLSN)
	return lsn, files, unpin, err
}

func (m *MemKVSnapshotter) PinSnapshotWithHandle(eng kvengine.Engine, _ uint64) (uint64, uint64, []SnapshotFile, func(), error) {
	if eng == nil {
		return 0, 0, nil, nil, errors.New("cluster: MemKVSnapshotter cannot pin nil engine")
	}
	flushedLSN, err := eng.Flush()
	if err != nil {
		return 0, 0, nil, nil, err
	}
	blob, err := encodeMemEngineSnapshot(eng, flushedLSN)
	if err != nil {
		return 0, 0, nil, nil, err
	}

	m.mu.Lock()
	m.nextPinID++
	pinID := m.nextPinID
	pin := &memPinnedSnapshot{
		id:   pinID,
		data: blob,
	}
	if m.pinsByID == nil {
		m.pinsByID = make(map[uint64]*memPinnedSnapshot)
	}
	m.pins = append(m.pins, pin)
	m.pinsByID[pinID] = pin
	m.mu.Unlock()

	files := []SnapshotFile{
		{
			Family: SnapshotFamilyBlock,
			Name:   kvMemSnapFilename,
			Size:   int64(len(blob)),
		},
	}
	var once sync.Once
	unpin := func() {
		once.Do(func() {
			m.mu.Lock()
			delete(m.pinsByID, pin.id)
			for i, p := range m.pins {
				if p == pin {
					m.pins = append(m.pins[:i], m.pins[i+1:]...)
					break
				}
			}
			m.mu.Unlock()
		})
	}
	return pinID, flushedLSN, files, unpin, nil
}

func copySnapshotChunk(data []byte, off int64, buf []byte) (int, error) {
	if off >= int64(len(data)) {
		return 0, io.EOF
	}
	n := copy(buf, data[off:])
	if off+int64(n) >= int64(len(data)) {
		return n, io.EOF
	}
	return n, nil
}

func (m *MemKVSnapshotter) ReadSnapshotChunk(family SnapshotFileFamily, name string, off int64, buf []byte) (int, error) {
	if family != SnapshotFamilyBlock || name != kvMemSnapFilename {
		return 0, fmt.Errorf("cluster: mem snapshot has no file %q in family %d", name, family)
	}
	if off < 0 {
		return 0, fmt.Errorf("cluster: negative snapshot read offset %d", off)
	}

	m.mu.Lock()
	var data []byte
	if len(m.pins) > 0 {
		data = m.pins[len(m.pins)-1].data
	}
	m.mu.Unlock()
	if data == nil {
		return 0, fmt.Errorf("cluster: snapshot file %q is not pinned", name)
	}
	return copySnapshotChunk(data, off, buf)
}

func (m *MemKVSnapshotter) ReadSnapshotChunkForPin(pinID uint64, family SnapshotFileFamily, name string, off int64, buf []byte) (int, error) {
	if family != SnapshotFamilyBlock || name != kvMemSnapFilename {
		return 0, fmt.Errorf("cluster: mem snapshot has no file %q in family %d", name, family)
	}
	if off < 0 {
		return 0, fmt.Errorf("cluster: negative snapshot read offset %d", off)
	}

	m.mu.Lock()
	pin := m.pinsByID[pinID]
	var data []byte
	if pin != nil {
		data = pin.data
	}
	m.mu.Unlock()
	if data == nil {
		return 0, fmt.Errorf("cluster: snapshot pin %d is not active", pinID)
	}
	return copySnapshotChunk(data, off, buf)
}

func (m *MemKVSnapshotter) WipeForInstall() error {
	if err := m.WipeLocal(); err != nil {
		return err
	}
	m.mu.Lock()
	m.installing = true
	m.incoming = make(map[string][]byte)
	m.finalized = make(map[string]bool)
	m.mu.Unlock()
	return nil
}

func (m *MemKVSnapshotter) WriteSnapshotChunk(family SnapshotFileFamily, name string, off int64, data []byte) error {
	if family != SnapshotFamilyBlock {
		return fmt.Errorf("cluster: mem snapshot has no family %d", family)
	}
	if !validSnapshotFilename(name) {
		return fmt.Errorf("cluster: invalid snapshot filename %q", name)
	}
	if off < 0 {
		return fmt.Errorf("cluster: negative snapshot write offset %d", off)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.installing {
		return errors.New("cluster: mem snapshot install is not active")
	}
	buf := m.incoming[name]
	if off == 0 && len(data) == 0 {
		if buf == nil {
			m.incoming[name] = []byte{}
		}
		return nil
	}
	end := off + int64(len(data))
	if end > int64(len(buf)) {
		grown := make([]byte, end)
		copy(grown, buf)
		buf = grown
	}
	copy(buf[off:], data)
	m.incoming[name] = buf
	return nil
}

func (m *MemKVSnapshotter) FinalizeSnapshotFile(family SnapshotFileFamily, name string) error {
	if family != SnapshotFamilyBlock {
		return fmt.Errorf("cluster: mem snapshot has no family %d", family)
	}
	if !validSnapshotFilename(name) {
		return fmt.Errorf("cluster: invalid snapshot filename %q", name)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.installing {
		return errors.New("cluster: mem snapshot install is not active")
	}
	if _, ok := m.incoming[name]; !ok {
		m.incoming[name] = []byte{}
	}
	m.finalized[name] = true
	return nil
}

func (m *MemKVSnapshotter) CommitInstall(_ uint64) (kvengine.Engine, error) {
	m.mu.Lock()
	if !m.installing {
		m.mu.Unlock()
		return nil, errors.New("cluster: mem snapshot install is not active")
	}
	if !m.finalized[kvMemSnapFilename] {
		m.mu.Unlock()
		return nil, fmt.Errorf("cluster: mem snapshot missing finalized %q", kvMemSnapFilename)
	}
	blob := bytes.Clone(m.incoming[kvMemSnapFilename])
	m.mu.Unlock()

	eng, err := decodeMemEngineSnapshot(blob)
	if err != nil {
		return nil, err
	}
	if m.metaFS != nil {
		if err := persistMemSnapFile(m.metaFS, blob); err != nil {
			_ = eng.Close()
			return nil, err
		}
	}

	m.mu.Lock()
	m.installing = false
	m.incoming = nil
	m.finalized = nil
	m.mu.Unlock()

	if m.metaFS != nil {
		return &memPersistingEngine{MemEngine: eng, metaFS: m.metaFS}, nil
	}
	return eng, nil
}

func (m *MemKVSnapshotter) AbortInstall() {
	m.mu.Lock()
	m.installing = false
	m.incoming = nil
	m.finalized = nil
	m.mu.Unlock()
}

func (m *MemKVSnapshotter) Close() error {
	m.mu.Lock()
	m.pins = nil
	m.pinsByID = nil
	m.installing = false
	m.incoming = nil
	m.finalized = nil
	m.mu.Unlock()
	return nil
}

type kvMemSnapEntry struct {
	key   kvstore.Key
	meta  kvstore.Meta
	val   []byte
	items []kvstore.Item
}

func encodeMemEngineSnapshot(eng kvengine.Engine, appliedLSN uint64) ([]byte, error) {
	var entries []kvMemSnapEntry
	var cursor []byte
	for {
		var scanErr error
		next, err := eng.ScanMeta(cursor, 256, func(k kvstore.Key, meta kvstore.Meta) bool {
			if k.Kind == kvstore.KindList {
				var items []kvstore.Item
				if sErr := eng.ScanListItems(k, 0, kvstore.NoMaxSeq, func(seq uint64, id string, val []byte) bool {
					items = append(items, kvstore.Item{
						ID:    id,
						Seq:   seq,
						Value: bytes.Clone(val),
					})
					return true
				}); sErr != nil {
					scanErr = sErr
					return false
				}
				entries = append(entries, kvMemSnapEntry{
					key:   k,
					meta:  meta,
					items: items,
				})
				return true
			}
			meta, pin, ok, gErr := eng.Get(k)
			if gErr != nil {
				scanErr = gErr
				return false
			}
			if !ok {
				pin.Release()
				return true
			}
			val := bytes.Clone(pin.Bytes)
			pin.Release()
			entries = append(entries, kvMemSnapEntry{
				key:  k,
				meta: meta,
				val:  val,
			})
			return true
		})
		if scanErr != nil {
			return nil, scanErr
		}
		if err != nil {
			return nil, err
		}
		if next == nil {
			break
		}
		cursor = next
	}

	w := newBinWriter(32 + len(entries)*128)
	w.putUint32(kvMemSnapMagic)
	w.putUint8(kvMemSnapVersion)
	w.putUint64(appliedLSN)
	w.putUint32(uint32(len(entries)))
	for _, ent := range entries {
		w.buf = append(w.buf, ent.key.Tenant[:]...)
		w.putUint8(uint8(ent.key.Kind))
		w.putUint8(ent.key.NSLen)
		w.buf = append(w.buf, ent.key.NS[:ent.key.NSLen]...)
		w.putUint8(ent.key.NameLen)
		w.buf = append(w.buf, ent.key.Name[:ent.key.NameLen]...)
		w.putUint64(ent.meta.Version)
		w.putInt64(ent.meta.ExpiresAtMS)
		w.putUint32(ent.meta.Count)
		w.putUint64(ent.meta.Bytes)
		w.putUint64(ent.meta.LastSeq)
		if ent.key.Kind == kvstore.KindList {
			w.putUint32(uint32(len(ent.items)))
			for _, it := range ent.items {
				w.putUint64(it.Seq)
				w.putUint8(uint8(len(it.ID)))
				w.buf = append(w.buf, it.ID...)
				w.putUint32(uint32(len(it.Value)))
				w.buf = append(w.buf, it.Value...)
			}
		} else {
			w.putUint32(uint32(len(ent.val)))
			w.buf = append(w.buf, ent.val...)
		}
	}
	checksum := crc32.Checksum(w.buf, kvSnapCRC32Table)
	w.putUint32(checksum)
	return w.buf, nil
}

func decodeMemEngineSnapshot(blob []byte) (*kvengine.MemEngine, error) {
	const minHeaderBytes = 4 + 1 + 8 + 4 + 4
	if len(blob) < minHeaderBytes {
		return nil, fmt.Errorf("%w: truncated kv mem snapshot (%d bytes)", ErrInvalidMessage, len(blob))
	}
	body := blob[:len(blob)-4]
	wantCRC := binary.LittleEndian.Uint32(blob[len(blob)-4:])
	gotCRC := crc32.Checksum(body, kvSnapCRC32Table)
	if gotCRC != wantCRC {
		return nil, fmt.Errorf("%w: kv mem snapshot checksum mismatch (got 0x%x, want 0x%x)", ErrInvalidMessage, gotCRC, wantCRC)
	}

	r := newBinReader(body)
	magic, err := r.getUint32()
	if err != nil {
		return nil, err
	}
	if magic != kvMemSnapMagic {
		return nil, fmt.Errorf("%w: bad kv mem snapshot magic 0x%x", ErrInvalidMessage, magic)
	}
	ver, err := r.getUint8()
	if err != nil {
		return nil, err
	}
	if ver != kvMemSnapVersion {
		return nil, fmt.Errorf("%w: unsupported kv mem snapshot version %d", ErrInvalidMessage, ver)
	}
	appliedLSN, err := r.getUint64()
	if err != nil {
		return nil, err
	}
	count, err := r.getUint32()
	if err != nil {
		return nil, err
	}
	const minEntryBytes = 32 + 1 + 1 + 1 + 8 + 8 + 4 + 8 + 8 + 4
	if uint64(count) > uint64(r.remaining()/minEntryBytes) || count > math.MaxInt32 {
		return nil, fmt.Errorf("%w: implausible kv mem snapshot entry count %d", ErrInvalidMessage, count)
	}

	muts := make([]kvengine.Mutation, 0, count)
	for range count {
		if r.remaining() < 32+1+1 {
			return nil, fmt.Errorf("%w: truncated kv mem snapshot key", ErrInvalidMessage)
		}
		var k kvstore.Key
		copy(k.Tenant[:], r.b[r.off:r.off+32])
		r.off += 32
		kind, err := r.getUint8()
		if err != nil {
			return nil, err
		}
		k.Kind = kvstore.Kind(kind)
		nsLen, err := r.getUint8()
		if err != nil {
			return nil, err
		}
		if nsLen > kvstore.MaxPartLen || r.remaining() < int(nsLen)+1 {
			return nil, fmt.Errorf("%w: invalid kv mem snapshot namespace len %d", ErrInvalidMessage, nsLen)
		}
		k.NSLen = nsLen
		copy(k.NS[:nsLen], r.b[r.off:r.off+int(nsLen)])
		r.off += int(nsLen)

		nameLen, err := r.getUint8()
		if err != nil {
			return nil, err
		}
		if nameLen > kvstore.MaxPartLen || r.remaining() < int(nameLen) {
			return nil, fmt.Errorf("%w: invalid kv mem snapshot name len %d", ErrInvalidMessage, nameLen)
		}
		k.NameLen = nameLen
		copy(k.Name[:nameLen], r.b[r.off:r.off+int(nameLen)])
		r.off += int(nameLen)

		var meta kvstore.Meta
		if meta.Version, err = r.getUint64(); err != nil {
			return nil, err
		}
		if meta.ExpiresAtMS, err = r.getInt64(); err != nil {
			return nil, err
		}
		if meta.Count, err = r.getUint32(); err != nil {
			return nil, err
		}
		if meta.Bytes, err = r.getUint64(); err != nil {
			return nil, err
		}
		if meta.LastSeq, err = r.getUint64(); err != nil {
			return nil, err
		}

		switch k.Kind {
		case kvstore.KindValue:
			valLen, err := r.getUint32()
			if err != nil {
				return nil, err
			}
			if valLen > kvstore.MaxValueBytes || r.remaining() < int(valLen) {
				return nil, fmt.Errorf("%w: invalid kv mem snapshot value len %d", ErrInvalidMessage, valLen)
			}
			val := bytes.Clone(r.b[r.off : r.off+int(valLen)])
			r.off += int(valLen)
			meta.ValueLen = valLen

			muts = append(muts, kvengine.Mutation{
				Op:    kvengine.OpPut,
				Key:   k,
				Meta:  meta,
				Value: val,
			})
		case kvstore.KindList:
			itemCount, err := r.getUint32()
			if err != nil {
				return nil, err
			}
			const minItemBytes = 8 + 1 + 4
			if uint64(itemCount) > uint64(r.remaining()/minItemBytes) || itemCount > math.MaxInt32 {
				return nil, fmt.Errorf("%w: implausible kv mem snapshot list item count %d", ErrInvalidMessage, itemCount)
			}
			for range itemCount {
				seq, err := r.getUint64()
				if err != nil {
					return nil, err
				}
				if seq == 0 {
					return nil, fmt.Errorf("%w: invalid kv mem snapshot list item seq 0", ErrInvalidMessage)
				}
				idLen, err := r.getUint8()
				if err != nil {
					return nil, err
				}
				if idLen > kvstore.MaxPartLen || r.remaining() < int(idLen)+4 {
					return nil, fmt.Errorf("%w: invalid kv mem snapshot list item id len %d", ErrInvalidMessage, idLen)
				}
				var idBuf [kvstore.MaxPartLen]byte
				copy(idBuf[:idLen], r.b[r.off:r.off+int(idLen)])
				r.off += int(idLen)

				valLen, err := r.getUint32()
				if err != nil {
					return nil, err
				}
				if valLen > kvstore.MaxValueBytes || r.remaining() < int(valLen) {
					return nil, fmt.Errorf("%w: invalid kv mem snapshot list item value len %d", ErrInvalidMessage, valLen)
				}
				val := bytes.Clone(r.b[r.off : r.off+int(valLen)])
				r.off += int(valLen)

				muts = append(muts, kvengine.Mutation{
					Op:        kvengine.OpPutListItem,
					Key:       k,
					ItemSeq:   seq,
					ItemIDLen: idLen,
					ItemID:    idBuf,
					Value:     val,
				})
			}
			muts = append(muts, kvengine.Mutation{
				Op:   kvengine.OpSetMeta,
				Key:  k,
				Meta: meta,
			})
		default:
			return nil, fmt.Errorf("%w: unknown kv mem snapshot kind %d", ErrInvalidMessage, k.Kind)
		}
	}
	if err := r.checkDone(); err != nil {
		return nil, err
	}

	eng := kvengine.NewMemEngine()
	if appliedLSN > 0 {
		if err := eng.Apply(muts, appliedLSN); err != nil {
			_ = eng.Close()
			return nil, err
		}
		if _, err := eng.Flush(); err != nil {
			_ = eng.Close()
			return nil, err
		}
	}
	return eng, nil
}

func persistMemSnapFile(fs sys.FileStore, blob []byte) error {
	f, err := fs.Open(kvMemSnapTmpFilename)
	if err != nil {
		return fmt.Errorf("cluster: open %s: %w", kvMemSnapTmpFilename, err)
	}
	if err := f.Truncate(0); err != nil {
		_ = f.Close()
		return fmt.Errorf("cluster: truncate %s: %w", kvMemSnapTmpFilename, err)
	}
	if _, err := f.Pwrite(blob, 0); err != nil {
		_ = f.Close()
		return fmt.Errorf("cluster: write %s: %w", kvMemSnapTmpFilename, err)
	}
	if err := f.Fdatasync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("cluster: sync %s: %w", kvMemSnapTmpFilename, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("cluster: close %s: %w", kvMemSnapTmpFilename, err)
	}
	if err := fs.Rename(kvMemSnapTmpFilename, kvMemSnapFilename); err != nil {
		return fmt.Errorf("cluster: rename %s: %w", kvMemSnapFilename, err)
	}
	if err := fs.SyncDir(); err != nil {
		return fmt.Errorf("cluster: sync dir for %s: %w", kvMemSnapFilename, err)
	}
	return nil
}

func loadMemSnapFile(fs sys.FileStore) ([]byte, bool, error) {
	names, err := fs.List()
	if err != nil {
		return nil, false, fmt.Errorf("cluster: list kv mem snap dir: %w", err)
	}
	if slices.Contains(names, kvMemSnapTmpFilename) {
		_ = fs.Remove(kvMemSnapTmpFilename)
	}
	if !slices.Contains(names, kvMemSnapFilename) {
		return nil, false, nil
	}
	f, err := fs.Open(kvMemSnapFilename)
	if err != nil {
		return nil, false, fmt.Errorf("cluster: open %s: %w", kvMemSnapFilename, err)
	}
	defer func() { _ = f.Close() }()
	sz, err := f.Size()
	if err != nil {
		return nil, false, fmt.Errorf("cluster: stat %s: %w", kvMemSnapFilename, err)
	}
	buf := make([]byte, sz)
	n, err := f.Pread(buf, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, false, fmt.Errorf("cluster: read %s: %w", kvMemSnapFilename, err)
	}
	if int64(n) != sz {
		return nil, false, fmt.Errorf("%w: short read %s (%d < %d)", ErrInvalidMessage, kvMemSnapFilename, n, sz)
	}
	return buf, true, nil
}
