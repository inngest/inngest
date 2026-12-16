package cluster

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log/slog"
	"math"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/pebblesnap"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine/kvpebble"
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
	kvMemSnapVersion     = uint8(3)
)

var (
	kvSnapCRC32Table          = crc32.MakeTable(crc32.Castagnoli)
	fallbackSnapshotInstIDSeq atomic.Uint64
)

// nextSnapshotInstanceID returns a non-zero monotonically increasing local
// snapshot cache token without touching crypto/rand on open/replay paths.
func nextSnapshotInstanceID() uint64 {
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

	PinSnapshotWithHandle(eng kvengine.Engine, minSnapLSN uint64) (pinID uint64, actualSnapLSN uint64, files []SnapshotFile, unpin func(), err error)
	ReadSnapshotChunkForPin(pinID uint64, family SnapshotFileFamily, name string, off int64, buf []byte) (int, error)
	WipeForInstall() error
	WriteSnapshotChunk(family SnapshotFileFamily, name string, off int64, data []byte) error
	FinalizeSnapshotFile(family SnapshotFileFamily, name string, expectedChecksum uint32) error
	CommitInstall(snapLSN uint64) (kvengine.Engine, error)
	AbortInstall()
	Close() error
}

// CutVerifyingKVSnapshotEngine is an optional extension of KVSnapshotEngine
// that verifies an opened snapshot cut against expectedSnapLSN before the
// shard runtime appends RecShardReset or removes the install marker.
type CutVerifyingKVSnapshotEngine interface {
	VerifyCut(expectedSnapLSN uint64, opened kvengine.Engine) (uint64, error)
}

// TwoPhaseKVSnapshotEngine is an optional extension of KVSnapshotEngine that
// splits snapshot pinning into a fast locked phase (BeginPinSnapshot, which
// only creates a hard-linked checkpoint) and an off-lock phase
// (FinishPinSnapshot, which stats and CRC32C-checksums the immutable checkpoint
// files) so callers can release PauseAndDrainApply and engine/reclaim locks
// before hashing snapshot files.
type TwoPhaseKVSnapshotEngine interface {
	BeginPinSnapshot(eng kvengine.Engine, minSnapLSN uint64) (pinID uint64, actualSnapLSN uint64, err error)
	FinishPinSnapshot(pinID uint64) (files []SnapshotFile, unpin func(), err error)
	AbortPendingPin(pinID uint64)
}

// PebbleKVSnapshotter implements KVSnapshotEngine for kvpebble.Engine by
// delegating checkpoint pins, install staging, quarantine, and sibling install
// markers to internal/pebblesnap.
type PebbleKVSnapshotter struct {
	opts kvpebble.Options
	fs   vfs.FS
	mgr  *pebblesnap.Manager

	// instanceID mirrors mgr.SnapshotInstanceID() (0 before Open / after Close
	// or Abort) and lets white-box tests simulate instance rotation directly.
	instanceID atomic.Uint64
}

var (
	_ KVSnapshotEngine             = (*PebbleKVSnapshotter)(nil)
	_ ReusableKVSnapshotEngine     = (*PebbleKVSnapshotter)(nil)
	_ CutVerifyingKVSnapshotEngine = (*PebbleKVSnapshotter)(nil)
	_ TwoPhaseKVSnapshotEngine     = (*PebbleKVSnapshotter)(nil)
)

// NewPebbleKVSnapshotter constructs a KVSnapshotEngine backed by kvpebble.Engine
// at opts.Dir on opts.FS (defaulting to vfs.Default when opts.FS is nil).
func NewPebbleKVSnapshotter(opts kvpebble.Options) (*PebbleKVSnapshotter, error) {
	mgr, err := pebblesnap.NewManagerWithLogger(opts.Dir, opts.FS, opts.Logger)
	if err != nil {
		return nil, fmt.Errorf("cluster: PebbleKVSnapshotter %v: %w", err, statestore.ErrInvalidArg)
	}
	opts.Dir = mgr.Dir()
	opts.FS = mgr.FS()
	return &PebbleKVSnapshotter{
		opts: opts,
		fs:   mgr.FS(),
		mgr:  mgr,
	}, nil
}

func (p *PebbleKVSnapshotter) EngineTag() string      { return KVPebbleSnapshotEngineTag }
func (p *PebbleKVSnapshotter) parentDir() string      { return p.mgr.ParentDir() }
func (p *PebbleKVSnapshotter) baseName() string       { return p.mgr.BaseName() }
func (p *PebbleKVSnapshotter) markerPath() string     { return p.mgr.MarkerPath() }
func (p *PebbleKVSnapshotter) initDirPath() string    { return p.mgr.InitDirPath() }
func (p *PebbleKVSnapshotter) installDirPath() string { return p.mgr.InstallDirPath() }
func (p *PebbleKVSnapshotter) quarantineRoot() string { return p.mgr.QuarantineRoot() }

func (p *PebbleKVSnapshotter) Open() (kvengine.Engine, error) {
	if err := p.mgr.EnsureInitialized(func(initDir string) error {
		initOpts := p.opts
		initOpts.Dir = initDir
		eng, err := kvpebble.Open(initOpts)
		if err != nil {
			return err
		}
		if err := eng.Close(); err != nil {
			return fmt.Errorf("cluster: close staged kv init engine: %w", err)
		}
		return nil
	}); err != nil {
		return nil, err
	}

	eng, err := kvpebble.Open(p.opts)
	if err != nil {
		return nil, err
	}
	p.instanceID.Store(p.mgr.RotateInstanceID())
	return eng, nil
}

func (p *PebbleKVSnapshotter) SnapshotInstanceID() uint64 {
	return p.instanceID.Load()
}

func (p *PebbleKVSnapshotter) IsImmutableSnapshotFile(family SnapshotFileFamily, name string) bool {
	return family == SnapshotFamilyBlock && p.mgr.IsImmutableFile(name)
}

func (p *PebbleKVSnapshotter) PruneSnapshotInstall(keep map[string]struct{}) error {
	return p.mgr.PruneStaging(keep)
}

func (p *PebbleKVSnapshotter) HasInstallMarker() (bool, error) {
	return p.mgr.HasInstallMarker()
}

func (p *PebbleKVSnapshotter) WriteInstallMarker() error {
	return p.mgr.WriteInstallMarker()
}

func (p *PebbleKVSnapshotter) RemoveInstallMarker() error {
	return p.mgr.RemoveInstallMarker()
}

func (p *PebbleKVSnapshotter) HasLocalData() (bool, error) {
	return p.mgr.HasLocalData()
}

func (p *PebbleKVSnapshotter) WipeLocal() error {
	p.instanceID.Store(0)
	return p.mgr.WipeLocal()
}

func (p *PebbleKVSnapshotter) Quarantine(lsn uint64, now time.Time, level slog.Level, attrs ...any) error {
	p.instanceID.Store(0)
	return p.mgr.Quarantine(p.opts.Dir, lsn, now, level, attrs...)
}

// BeginPinSnapshot creates the fast hard-linked Pebble checkpoint without
// reading or CRC32C-checksumming any files. Callers should release engine /
// PauseAndDrainApply locks and then call FinishPinSnapshot(pinID) off-lock
// (or AbortPendingPin(pinID) on error).
func (p *PebbleKVSnapshotter) BeginPinSnapshot(eng kvengine.Engine, _ uint64) (uint64, uint64, error) {
	pe, ok := eng.(*kvpebble.Engine)
	if !ok || pe == nil {
		return 0, 0, fmt.Errorf("cluster: PebbleKVSnapshotter requires *kvpebble.Engine, got %T", eng)
	}

	var lsn uint64
	pinID, err := p.mgr.BeginPin(func(ckptDir string) error {
		var ckptErr error
		lsn, ckptErr = pe.Checkpoint(ckptDir)
		return ckptErr
	})
	if err != nil {
		return 0, 0, err
	}
	return pinID, lsn, nil
}

// FinishPinSnapshot stats and CRC32C-checksums the immutable hard-linked files
// created by BeginPinSnapshot(pinID) completely off any engine lock.
func (p *PebbleKVSnapshotter) FinishPinSnapshot(pinID uint64) ([]SnapshotFile, func(), error) {
	fileInfos, mgrUnpin, err := p.mgr.FinishPin(pinID)
	if err != nil {
		return nil, nil, err
	}
	files := make([]SnapshotFile, len(fileInfos))
	for i, fi := range fileInfos {
		files[i] = SnapshotFile{
			Family:   SnapshotFamilyBlock,
			Name:     fi.Name,
			Size:     fi.Size,
			Checksum: fi.CRC32C,
		}
	}
	return files, mgrUnpin, nil
}

// AbortPendingPin cleans up an unfinished pin created by BeginPinSnapshot.
func (p *PebbleKVSnapshotter) AbortPendingPin(pinID uint64) {
	p.mgr.AbortPendingPin(pinID)
}

func (p *PebbleKVSnapshotter) PinSnapshotWithHandle(eng kvengine.Engine, minSnapLSN uint64) (uint64, uint64, []SnapshotFile, func(), error) {
	pinID, lsn, err := p.BeginPinSnapshot(eng, minSnapLSN)
	if err != nil {
		return 0, 0, nil, nil, err
	}
	files, mgrUnpin, err := p.FinishPinSnapshot(pinID)
	if err != nil {
		return 0, 0, nil, nil, err
	}
	return pinID, lsn, files, mgrUnpin, nil
}

func (p *PebbleKVSnapshotter) ReadSnapshotChunkForPin(pinID uint64, family SnapshotFileFamily, name string, off int64, buf []byte) (int, error) {
	if family != SnapshotFamilyBlock {
		return 0, fmt.Errorf("cluster: pebble snapshot has no family %d", family)
	}
	return p.mgr.ReadChunkForPin(pinID, name, off, buf)
}

func (p *PebbleKVSnapshotter) WipeForInstall() error {
	p.instanceID.Store(0)
	return p.mgr.PrepareInstallStaging()
}

func (p *PebbleKVSnapshotter) WriteSnapshotChunk(family SnapshotFileFamily, name string, off int64, data []byte) error {
	if family != SnapshotFamilyBlock {
		return fmt.Errorf("cluster: pebble snapshot has no family %d", family)
	}
	return p.mgr.WriteChunk(name, off, data)
}

func (p *PebbleKVSnapshotter) FinalizeSnapshotFile(family SnapshotFileFamily, name string, expectedChecksum uint32) error {
	if family != SnapshotFamilyBlock {
		return fmt.Errorf("cluster: pebble snapshot has no family %d", family)
	}
	return p.mgr.FinalizeFile(name, expectedChecksum)
}

func (p *PebbleKVSnapshotter) CommitInstall(_ uint64) (kvengine.Engine, error) {
	if err := p.mgr.CommitInstall(p.opts.Dir); err != nil {
		return nil, err
	}
	newEng, err := kvpebble.OpenCheckpoint(p.opts)
	if err != nil {
		return nil, err
	}
	p.instanceID.Store(p.mgr.SnapshotInstanceID())
	return newEng, nil
}

// VerifyCut checks that the opened Pebble snapshot engine covers exactly
// expectedSnapLSN before WAL reset or install-marker removal.
func (p *PebbleKVSnapshotter) VerifyCut(expectedSnapLSN uint64, opened kvengine.Engine) (uint64, error) {
	if opened == nil {
		return 0, errors.New("cluster: pebble snapshot VerifyCut received nil engine")
	}
	engLSN := opened.AppliedLSN()
	if engLSN != expectedSnapLSN {
		return engLSN, fmt.Errorf("cluster: installed pebble kv snapshot applied lsn %d does not match snap lsn %d", engLSN, expectedSnapLSN)
	}
	return engLSN, nil
}

func (p *PebbleKVSnapshotter) AbortInstall() {
	p.instanceID.Store(0)
	_ = p.mgr.AbortInstall()
}

func (p *PebbleKVSnapshotter) Close() error {
	p.instanceID.Store(0)
	return p.mgr.Close()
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
	logger *slog.Logger

	mu         sync.Mutex
	initialEng *kvengine.MemEngine
	memMarker  bool
	nextPinID  uint64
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
	_ KVSnapshotEngine             = (*MemKVSnapshotter)(nil)
	_ CutVerifyingKVSnapshotEngine = (*MemKVSnapshotter)(nil)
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
		return installmarker.Has(m.metaFS)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.memMarker, nil
}

func (m *MemKVSnapshotter) WriteInstallMarker() error {
	if m.metaFS != nil {
		return installmarker.Write(m.metaFS)
	}
	m.mu.Lock()
	m.memMarker = true
	m.mu.Unlock()
	return nil
}

func (m *MemKVSnapshotter) RemoveInstallMarker() error {
	if m.metaFS != nil {
		return installmarker.Remove(m.metaFS)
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

// SetLogger configures the logger used for quarantine warnings on this snapshotter.
func (m *MemKVSnapshotter) SetLogger(l *slog.Logger) {
	m.mu.Lock()
	m.logger = l
	m.mu.Unlock()
}

func (m *MemKVSnapshotter) Quarantine(lsn uint64, now time.Time, level slog.Level, attrs ...any) error {
	m.mu.Lock()
	m.initialEng = nil
	logr := m.logger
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
	return sys.QuarantineFileWithLogger(m.metaFS, kvMemSnapFilename, lsn, now, logr, level, attrs...)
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
	m.pinsByID[pinID] = pin
	m.mu.Unlock()

	files := []SnapshotFile{
		{
			Family:   SnapshotFamilyBlock,
			Name:     kvMemSnapFilename,
			Size:     int64(len(blob)),
			Checksum: crc32.Checksum(blob, kvSnapCRC32Table),
		},
	}
	var once sync.Once
	unpin := func() {
		once.Do(func() {
			m.mu.Lock()
			delete(m.pinsByID, pin.id)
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
	if !pebblesnap.ValidFilename(name) {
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

func (m *MemKVSnapshotter) FinalizeSnapshotFile(family SnapshotFileFamily, name string, expectedChecksum uint32) error {
	if family != SnapshotFamilyBlock {
		return fmt.Errorf("cluster: mem snapshot has no family %d", family)
	}
	if !pebblesnap.ValidFilename(name) {
		return fmt.Errorf("cluster: invalid snapshot filename %q", name)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.installing {
		return errors.New("cluster: mem snapshot install is not active")
	}
	data, ok := m.incoming[name]
	if !ok {
		data = []byte{}
		m.incoming[name] = data
	}
	gotCRC := crc32.Checksum(data, kvSnapCRC32Table)
	if gotCRC != expectedChecksum {
		delete(m.incoming, name)
		delete(m.finalized, name)
		return fmt.Errorf("%w: mem kv snapshot %q checksum mismatch (got 0x%08x, want 0x%08x)",
			ErrInvalidMessage, name, gotCRC, expectedChecksum)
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

// VerifyCut checks that the opened in-memory KV snapshot engine covers exactly
// expectedSnapLSN before WAL reset or install-marker removal.
func (m *MemKVSnapshotter) VerifyCut(expectedSnapLSN uint64, opened kvengine.Engine) (uint64, error) {
	if opened == nil {
		return 0, errors.New("cluster: mem snapshot VerifyCut received nil engine")
	}
	engLSN := opened.AppliedLSN()
	if engLSN != expectedSnapLSN {
		return engLSN, fmt.Errorf("cluster: installed mem kv snapshot applied lsn %d does not match snap lsn %d", engLSN, expectedSnapLSN)
	}
	return engLSN, nil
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
		w.putUint8(ent.key.DirLen)
		w.buf = append(w.buf, ent.key.Dir[:ent.key.DirLen]...)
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
	const minEntryBytes = 32 + 1 + 1 + 1 + 1 + 8 + 8 + 4 + 8 + 8 + 4
	if uint64(count) > uint64(r.remaining()/minEntryBytes) || count > math.MaxInt32 {
		return nil, fmt.Errorf("%w: implausible kv mem snapshot entry count %d", ErrInvalidMessage, count)
	}

	muts := make([]kvengine.Mutation, 0, count)
	for range count {
		if r.remaining() < 32+1+1+1+1 {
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
		if nsLen > kvstore.MaxNamespaceLen || r.remaining() < int(nsLen)+2 {
			return nil, fmt.Errorf("%w: invalid kv mem snapshot namespace len %d", ErrInvalidMessage, nsLen)
		}
		k.NSLen = nsLen
		copy(k.NS[:nsLen], r.b[r.off:r.off+int(nsLen)])
		r.off += int(nsLen)

		dirLen, err := r.getUint8()
		if err != nil {
			return nil, err
		}
		if dirLen > kvstore.MaxDirectoryLen || r.remaining() < int(dirLen)+1 {
			return nil, fmt.Errorf("%w: invalid kv mem snapshot dir len %d", ErrInvalidMessage, dirLen)
		}
		k.DirLen = dirLen
		copy(k.Dir[:dirLen], r.b[r.off:r.off+int(dirLen)])
		r.off += int(dirLen)

		nameLen, err := r.getUint8()
		if err != nil {
			return nil, err
		}
		if nameLen > kvstore.MaxNameLen || r.remaining() < int(nameLen) {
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
				if idLen > kvstore.MaxItemIDLen || r.remaining() < int(idLen)+4 {
					return nil, fmt.Errorf("%w: invalid kv mem snapshot list item id len %d", ErrInvalidMessage, idLen)
				}
				var idBuf [kvstore.MaxItemIDLen]byte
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
	if err := r.checkExact(); err != nil {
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
