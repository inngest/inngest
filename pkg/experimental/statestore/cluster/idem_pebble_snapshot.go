package cluster

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strings"
	"sync"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
)

// HasFileSnapshot reports whether this IdemStore uses chunked FileSnapshotStore
// catchup (true when Pebble-backed, false for in-memory IdemStore).
func (s *IdemStore) HasFileSnapshot() bool {
	return s.pebble != nil
}

// FileSnapshotStore returns the FileSnapshotStore/PinnedSnapshotStore adapter
// for Pebble-backed IdemStore, or nil when in-memory.
func (s *IdemStore) FileSnapshotStore() FileSnapshotStore {
	if s.pebble == nil {
		return nil
	}
	return idemPebbleFileSnap{s: s}
}

// idemPebbleFileSnap adapts a Pebble-backed *IdemStore to both
// FileSnapshotStore and PinnedSnapshotStore so Replica catchup can stream
// hardlinked Pebble checkpoint SSTs without breaking in-memory IdemStore
// snapshot semantics.
type idemPebbleFileSnap struct {
	s *IdemStore
}

var (
	_ FileSnapshotStore     = idemPebbleFileSnap{}
	_ PinnedSnapshotStore   = idemPebbleFileSnap{}
	_ ReusableSnapshotStore = idemPebbleFileSnap{}
)

func (a idemPebbleFileSnap) SnapshotEngineTag() string {
	return IdemPebbleSnapshotEngineTag
}

func (a idemPebbleFileSnap) NeedsCatchup() bool {
	return a.s.NeedsCatchup()
}

func (a idemPebbleFileSnap) FlushForSnapshot(ctx context.Context, snapLSN uint64, _ int64) error {
	s := a.s
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return contextCauseOrErr(ctx)
	}
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	if snapLSN > 0 {
		if s.commitTracking.Load() && s.committedLSN.Load() < snapLSN {
			return fmt.Errorf("%w: idem committed lsn %d < snap lsn %d", ErrCatchupAborted, s.committedLSN.Load(), snapLSN)
		}
		if s.wal != nil && snapLSN > s.DurableLSN() {
			return fmt.Errorf("%w: idem snap lsn %d exceeds durable wal lsn %d", ErrCatchupAborted, snapLSN, s.DurableLSN())
		}
	}

	persistedLSN, err := s.persistCommitted(true, false, true)
	if err != nil {
		return err
	}
	if snapLSN > 0 && persistedLSN < snapLSN {
		return fmt.Errorf("%w: idem persisted lsn %d < snap lsn %d", ErrCatchupAborted, persistedLSN, snapLSN)
	}
	if err := ctx.Err(); err != nil {
		return contextCauseOrErr(ctx)
	}
	return nil
}

func (a idemPebbleFileSnap) PinSnapshot(minSnapLSN uint64) (uint64, []SnapshotFile, func(), error) {
	_, actualSnapLSN, files, unpin, err := a.PinSnapshotWithHandle(minSnapLSN)
	return actualSnapLSN, files, unpin, err
}

func (a idemPebbleFileSnap) PinSnapshotWithHandle(minSnapLSN uint64) (uint64, uint64, []SnapshotFile, func(), error) {
	s := a.s
	p := s.pebble
	if s.closed.Load() {
		return 0, 0, nil, nil, engine.ErrEngineClosed
	}

	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()

	if s.closed.Load() {
		return 0, 0, nil, nil, engine.ErrEngineClosed
	}
	if minSnapLSN > 0 && s.commitTracking.Load() && s.committedLSN.Load() < minSnapLSN {
		return 0, 0, nil, nil, fmt.Errorf("%w: idem committed lsn %d < snap lsn %d", ErrCatchupAborted, s.committedLSN.Load(), minSnapLSN)
	}

	if _, err := s.persistCommittedReclaimLocked(true, false, true); err != nil {
		return 0, 0, nil, nil, err
	}

	// reclaimMu already serializes PinSnapshotWithHandle against Close,
	// Restore, RebuildFromWAL, WipeForInstall, ResetFromSnapshot,
	// AbortSnapshotInstall, and persistCommitted; keep applyMu released so
	// db.Flush and db.Checkpoint never stall concurrent follower applies.
	if s.closed.Load() {
		return 0, 0, nil, nil, engine.ErrEngineClosed
	}
	if p.installing.Load() || s.needsCatchup.Load() {
		return 0, 0, nil, nil, fmt.Errorf("%w: idem shard requires catchup", ErrCatchupAborted)
	}

	p.writeMu.Lock()
	p.dbMu.RLock()
	if p.db == nil {
		p.dbMu.RUnlock()
		p.writeMu.Unlock()
		return 0, 0, nil, nil, engine.ErrFenced
	}
	// Ensure any memtable mutations (e.g. from SweepExpired or a prior apply)
	// are flushed to SSTs before Checkpoint creates hardlinks.
	if err := p.db.Flush(); err != nil {
		p.dbMu.RUnlock()
		p.writeMu.Unlock()
		return 0, 0, nil, nil, fmt.Errorf("cluster: flush idem pebble before checkpoint: %w", err)
	}
	actualLSN := p.appliedMemLSN.Load()
	for {
		cur := p.persistedLSN.Load()
		if actualLSN <= cur {
			actualLSN = cur
			break
		}
		if p.persistedLSN.CompareAndSwap(cur, actualLSN) {
			break
		}
	}
	if actualLSN < minSnapLSN {
		p.dbMu.RUnlock()
		p.writeMu.Unlock()
		return 0, 0, nil, nil, fmt.Errorf("%w: idem pebble persisted lsn %d < min snap lsn %d", ErrCatchupAborted, actualLSN, minSnapLSN)
	}
	if s.commitTracking.Load() && actualLSN > s.committedLSN.Load() {
		p.dbMu.RUnlock()
		p.writeMu.Unlock()
		return 0, 0, nil, nil, fmt.Errorf("%w: idem pebble persisted lsn %d exceeds committed lsn %d", ErrCatchupAborted, actualLSN, s.committedLSN.Load())
	}

	p.snapMu.Lock()
	p.nextPinID++
	pinID := p.nextPinID
	p.snapMu.Unlock()

	ckptDir := fmt.Sprintf("%s.ckpt-%d", p.dir, pinID)
	_ = p.fs.RemoveAll(ckptDir)
	ckptErr := p.db.Checkpoint(ckptDir)
	p.dbMu.RUnlock()
	p.writeMu.Unlock()
	if ckptErr != nil {
		_ = p.fs.RemoveAll(ckptDir)
		return 0, 0, nil, nil, fmt.Errorf("cluster: checkpoint idem pebble to %s: %w", ckptDir, ckptErr)
	}

	names, err := p.fs.List(ckptDir)
	if err != nil {
		_ = p.fs.RemoveAll(ckptDir)
		return 0, 0, nil, nil, fmt.Errorf("cluster: list idem pebble checkpoint %s: %w", ckptDir, err)
	}
	sort.Strings(names)

	files := make([]SnapshotFile, 0, len(names))
	fileSet := make(map[string]struct{}, len(names))
	for _, name := range names {
		if name == "LOCK" {
			continue
		}
		info, statErr := p.fs.Stat(p.fs.PathJoin(ckptDir, name))
		if statErr != nil {
			_ = p.fs.RemoveAll(ckptDir)
			return 0, 0, nil, nil, fmt.Errorf("cluster: stat idem pebble checkpoint file %s: %w", name, statErr)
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

	pin := &idemPebblePin{
		id:    pinID,
		lsn:   actualLSN,
		dir:   ckptDir,
		files: fileSet,
	}
	p.snapMu.Lock()
	if p.pinsByID == nil {
		p.pinsByID = make(map[uint64]*idemPebblePin)
	}
	p.pins = append(p.pins, pin)
	p.pinsByID[pinID] = pin
	p.snapMu.Unlock()

	var once sync.Once
	unpin := func() {
		once.Do(func() {
			p.releasePin(pin)
		})
	}
	return pinID, actualLSN, files, unpin, nil
}

func (p *idemPebbleBackend) releasePin(pin *idemPebblePin) {
	var removeDir string
	p.snapMu.Lock()
	pin.unpinned = true
	if pin.refs == 0 {
		removeDir = pin.dir
		p.removePinLocked(pin)
	}
	p.snapMu.Unlock()
	if removeDir != "" {
		_ = p.fs.RemoveAll(removeDir)
		_ = syncParentDir(p.fs, p.parentDir())
	}
}

func (p *idemPebbleBackend) removePinLocked(target *idemPebblePin) {
	delete(p.pinsByID, target.id)
	for i, pin := range p.pins {
		if pin == target {
			p.pins = append(p.pins[:i], p.pins[i+1:]...)
			return
		}
	}
}

func (p *idemPebbleBackend) readFromPin(pin *idemPebblePin, name string, off int64, buf []byte) (int, error) {
	defer func() {
		var removeDir string
		p.snapMu.Lock()
		pin.refs--
		if pin.unpinned && pin.refs == 0 {
			removeDir = pin.dir
			p.removePinLocked(pin)
		}
		p.snapMu.Unlock()
		if removeDir != "" {
			_ = p.fs.RemoveAll(removeDir)
			_ = syncParentDir(p.fs, p.parentDir())
		}
	}()

	f, err := p.fs.Open(p.fs.PathJoin(pin.dir, name))
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	return f.ReadAt(buf, off)
}

func (a idemPebbleFileSnap) ReadSnapshotChunk(family SnapshotFileFamily, name string, off int64, buf []byte) (int, error) {
	s := a.s
	if s.closed.Load() {
		return 0, engine.ErrEngineClosed
	}
	if family != SnapshotFamilyBlock {
		return 0, fmt.Errorf("cluster: idem pebble snapshot has no family %d", family)
	}
	if !validSnapshotFilename(name) {
		return 0, fmt.Errorf("cluster: invalid snapshot filename %q", name)
	}
	if off < 0 {
		return 0, fmt.Errorf("cluster: negative snapshot read offset %d", off)
	}

	p := s.pebble
	p.snapMu.Lock()
	var pin *idemPebblePin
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
	p.snapMu.Unlock()
	if pin == nil {
		return 0, fmt.Errorf("cluster: snapshot file %q is not pinned", name)
	}
	return p.readFromPin(pin, name, off, buf)
}

func (a idemPebbleFileSnap) ReadSnapshotChunkForPin(pinID uint64, family SnapshotFileFamily, name string, off int64, buf []byte) (int, error) {
	s := a.s
	if s.closed.Load() {
		return 0, engine.ErrEngineClosed
	}
	if family != SnapshotFamilyBlock {
		return 0, fmt.Errorf("cluster: idem pebble snapshot has no family %d", family)
	}
	if !validSnapshotFilename(name) {
		return 0, fmt.Errorf("cluster: invalid snapshot filename %q", name)
	}
	if off < 0 {
		return 0, fmt.Errorf("cluster: negative snapshot read offset %d", off)
	}

	p := s.pebble
	p.snapMu.Lock()
	cand := p.pinsByID[pinID]
	if cand == nil || cand.unpinned {
		p.snapMu.Unlock()
		return 0, fmt.Errorf("cluster: snapshot pin %d is not active", pinID)
	}
	if _, ok := cand.files[name]; !ok {
		p.snapMu.Unlock()
		return 0, fmt.Errorf("cluster: snapshot file %q is not in pin %d", name, pinID)
	}
	cand.refs++
	p.snapMu.Unlock()
	return p.readFromPin(cand, name, off, buf)
}

func (a idemPebbleFileSnap) WipeForInstall() error {
	s := a.s
	p := s.pebble
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	s.fenced.Store(true)

	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	s.stageMu.Lock()
	s.stageMu.Unlock() //nolint:staticcheck // intentional barrier draining in-flight WAL staging

	if err := p.writeInstallMarker(); err != nil {
		return err
	}
	s.latchNeedsCatchupAndFence()
	p.installing.Store(true)

	p.writeMu.Lock()
	closeErr := p.closeDBLocked()
	if closeErr != nil {
		p.writeMu.Unlock()
		p.installing.Store(false)
		return closeErr
	}

	installDir := p.installDirPath()
	var wipeErr error
	if err := p.fs.RemoveAll(p.initDirPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		wipeErr = err
	}
	if wipeErr == nil {
		if err := p.fs.RemoveAll(installDir); err != nil && !errors.Is(err, os.ErrNotExist) {
			wipeErr = err
		}
	}
	if wipeErr == nil {
		if err := p.fs.RemoveAll(p.dir); err != nil && !errors.Is(err, os.ErrNotExist) {
			wipeErr = err
		}
	}
	if wipeErr == nil {
		wipeErr = p.fs.MkdirAll(installDir, 0o755)
	}
	if wipeErr == nil {
		if err := syncParentDir(p.fs, p.parentDir()); err != nil && !errors.Is(err, os.ErrNotExist) {
			wipeErr = err
		}
	}
	p.setMetaState(0, 0, 0)
	p.writeMu.Unlock()
	if wipeErr != nil {
		p.installing.Store(false)
		return wipeErr
	}

	p.snapMu.Lock()
	p.installActive = true
	p.installDir = installDir
	p.snapMu.Unlock()

	s.clearAllStripes()
	clear(s.pendingReplicated)
	s.pendingReplicated = nil
	s.pendingMinLSN.Store(0)
	s.lastSnapLSN = 0
	s.appliedLSN.Store(0)
	s.committedLSN.Store(0)
	return nil
}

func (a idemPebbleFileSnap) WriteSnapshotChunk(family SnapshotFileFamily, name string, off int64, data []byte) error {
	s := a.s
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	if family != SnapshotFamilyBlock {
		return fmt.Errorf("cluster: idem pebble snapshot has no family %d", family)
	}
	if !validSnapshotFilename(name) {
		return fmt.Errorf("cluster: invalid snapshot filename %q", name)
	}
	if off < 0 {
		return fmt.Errorf("cluster: negative snapshot write offset %d", off)
	}

	p := s.pebble
	if !p.installing.Load() {
		return errors.New("cluster: idem pebble snapshot install is not active")
	}
	p.snapMu.Lock()
	active := p.installActive
	dir := p.installDir
	p.snapMu.Unlock()
	if !active || dir == "" {
		return errors.New("cluster: idem pebble snapshot install is not active")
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

func (a idemPebbleFileSnap) FinalizeSnapshotFile(family SnapshotFileFamily, name string) error {
	s := a.s
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	if family != SnapshotFamilyBlock {
		return fmt.Errorf("cluster: idem pebble snapshot has no family %d", family)
	}
	if !validSnapshotFilename(name) {
		return fmt.Errorf("cluster: invalid snapshot filename %q", name)
	}

	p := s.pebble
	if !p.installing.Load() {
		return errors.New("cluster: idem pebble snapshot install is not active")
	}
	p.snapMu.Lock()
	active := p.installActive
	dir := p.installDir
	p.snapMu.Unlock()
	if !active || dir == "" {
		return errors.New("cluster: idem pebble snapshot install is not active")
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

func (a idemPebbleFileSnap) SnapshotInstanceID() uint64 {
	if a.s.closed.Load() {
		return 0
	}
	return a.s.pebble.instanceID.Load()
}

func (a idemPebbleFileSnap) IsImmutableSnapshotFile(family SnapshotFileFamily, name string) bool {
	return family == SnapshotFamilyBlock && validSnapshotFilename(name) && strings.HasSuffix(name, ".sst")
}

func (a idemPebbleFileSnap) PruneSnapshotInstall(keep map[string]struct{}) error {
	s := a.s
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	p := s.pebble
	if !p.installing.Load() {
		return errors.New("cluster: idem pebble snapshot install is not active")
	}
	p.snapMu.Lock()
	active := p.installActive
	dir := p.installDir
	p.snapMu.Unlock()
	if !active || dir == "" {
		return errors.New("cluster: idem pebble snapshot install is not active")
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

func (a idemPebbleFileSnap) ResetFromSnapshot(term, snapLSN, prefixHash uint64) error {
	s := a.s
	p := s.pebble

	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	s.applyMu.Lock()
	defer s.applyMu.Unlock()

	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	if !p.installing.Load() {
		return errors.New("cluster: idem reset from snapshot without active install")
	}

	p.snapMu.Lock()
	active := p.installActive
	installDir := p.installDir
	p.snapMu.Unlock()
	if !active || installDir == "" {
		return errors.New("cluster: idem reset from snapshot without active install")
	}

	if err := syncVFSDir(p.fs, installDir); err != nil {
		return err
	}

	p.writeMu.Lock()
	if err := p.closeDBLocked(); err != nil {
		p.writeMu.Unlock()
		return err
	}
	if err := p.fs.RemoveAll(p.dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		p.writeMu.Unlock()
		return err
	}
	if err := p.fs.Rename(installDir, p.dir); err != nil {
		p.writeMu.Unlock()
		return err
	}
	if err := syncParentDir(p.fs, p.parentDir()); err != nil && !errors.Is(err, os.ErrNotExist) {
		p.writeMu.Unlock()
		return err
	}

	newDB, _, metaLSN, _, err := p.openDB(true)
	if err != nil {
		p.writeMu.Unlock()
		return err
	}
	if metaLSN != snapLSN {
		_ = newDB.Close()
		p.writeMu.Unlock()
		return fmt.Errorf("cluster: installed idem snapshot applied lsn %d does not match snap lsn %d", metaLSN, snapLSN)
	}
	p.writeMu.Unlock()

	s.stageMu.Lock()
	s.ensureWALRegistered()
	if s.wal != nil {
		if err := s.wal.AppendShardReset(s.shardID, term, snapLSN, prefixHash); err != nil {
			s.stageMu.Unlock()
			_ = newDB.Close()
			return err
		}
		if snapLSN > 0 {
			if err := s.wal.PersistCommittedLSN(s.shardID, snapLSN); err != nil {
				s.stageMu.Unlock()
				_ = newDB.Close()
				return err
			}
		}
	}
	if s.walCoord != nil {
		var resetCkpt uint64
		if snapLSN > 0 {
			resetCkpt = snapLSN + 1
		}
		s.walCoord.ResetShardCheckpoint(s.shardID, resetCkpt)
	}
	s.stageMu.Unlock()

	if err := p.removeInstallMarker(); err != nil {
		_ = newDB.Close()
		return err
	}

	p.writeMu.Lock()
	p.dbMu.Lock()
	oldDB := p.db
	p.db = newDB
	p.dbMu.Unlock()
	p.setMetaState(term, snapLSN, prefixHash)
	p.writeMu.Unlock()
	if oldDB != nil {
		_ = oldDB.Close()
	}

	p.snapMu.Lock()
	p.installActive = false
	p.installDir = ""
	p.snapMu.Unlock()

	s.clearAllStripes()
	clear(s.pendingReplicated)
	s.pendingReplicated = nil
	s.pendingMinLSN.Store(0)
	s.lastSnapLSN = snapLSN
	s.term.Store(term)
	s.appliedLSN.Store(snapLSN)
	s.committedLSN.Store(snapLSN)
	p.installing.Store(false)
	s.needsCatchup.Store(false)
	return nil
}

func (a idemPebbleFileSnap) AbortSnapshotInstall() {
	s := a.s
	p := s.pebble

	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	s.applyMu.Lock()
	defer s.applyMu.Unlock()

	if !p.installing.Load() {
		return
	}

	p.snapMu.Lock()
	dir := p.installDir
	p.installActive = false
	p.installDir = ""
	p.snapMu.Unlock()

	if dir != "" {
		_ = p.fs.RemoveAll(dir)
		_ = syncParentDir(p.fs, p.parentDir())
	}

	s.needsCatchup.Store(true)

	p.writeMu.Lock()
	_ = p.closeDBLocked()
	wipeErr := p.wipeLocal()
	if wipeErr != nil {
		slog.Error("statestore: failed to wipe local idem pebble dir during aborted snapshot install",
			"shard_id", s.shardID, "err", wipeErr)
	}
	if wipeErr == nil && !s.closed.Load() {
		if db, t, l, h, err := p.openDB(false); err == nil {
			p.dbMu.Lock()
			p.db = db
			p.dbMu.Unlock()
			p.setMetaState(t, l, h)
		}
	}
	p.writeMu.Unlock()

	s.clearAllStripes()
	clear(s.pendingReplicated)
	s.pendingReplicated = nil
	s.pendingMinLSN.Store(0)
	s.lastSnapLSN = 0
	s.appliedLSN.Store(0)
	s.committedLSN.Store(0)
	p.installing.Store(false)
}
