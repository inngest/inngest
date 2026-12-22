package shard

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

const (
	fuzzCkptFileName   = "fuzz.ckpt.json"
	fuzzCkptTmpName    = "fuzz.ckpt.tmp"
	fuzzSnapStageFile  = "fuzz.snapshot.staged"
	fuzzQuarMarkerFile = "fuzz.quarantine.inprogress"
)

// fuzzFaultFS wraps *sim.SimFS to support targeted one-shot faults on specific
// filenames/operations and a freeze latch for clean mid-operation crash hooks
// (preventing a dying goroutine from mutating SimFS while unwinding after a
// simulated power loss).
type fuzzFaultFS struct {
	*sim.SimFS

	mu                   sync.Mutex
	frozen               bool
	failNextSyncDir      int
	failAllSyncDir       bool
	failNextMarkerWrites int
	failAllMarkerWrites  bool
	failNextCkptOpens    int
	skipCkptOpens        int
	failNextSegWrites    int
	unlinkedMarker       bool
	injectedErr          error
}

var (
	_ sys.FileStore = (*fuzzFaultFS)(nil)
	_ sys.Locker    = (*fuzzFaultFS)(nil)
)

func newFuzzFaultFS(base *sim.SimFS) *fuzzFaultFS {
	return &fuzzFaultFS{SimFS: base}
}

func (f *fuzzFaultFS) Freeze() {
	f.mu.Lock()
	f.frozen = true
	f.mu.Unlock()
}

func (f *fuzzFaultFS) UnfreezeAndResetFaults() {
	f.mu.Lock()
	f.frozen = false
	f.failNextSyncDir = 0
	f.failAllSyncDir = false
	f.failNextMarkerWrites = 0
	f.failAllMarkerWrites = false
	f.failNextCkptOpens = 0
	f.skipCkptOpens = 0
	f.failNextSegWrites = 0
	f.unlinkedMarker = false
	f.injectedErr = nil
	f.mu.Unlock()
	f.SimFS.ClearFaults()
}

func (f *fuzzFaultFS) errOrEIO() error {
	if f.injectedErr != nil {
		return f.injectedErr
	}
	return syscall.EIO
}

func (f *fuzzFaultFS) Open(name string) (sys.File, error) {
	f.mu.Lock()
	if f.frozen {
		f.mu.Unlock()
		return nil, sim.ErrInjectedIO
	}
	if name == installmarker.FileName {
		if f.failAllMarkerWrites || f.failNextMarkerWrites > 0 {
			if f.failNextMarkerWrites > 0 {
				f.failNextMarkerWrites--
			}
			err := f.errOrEIO()
			f.mu.Unlock()
			return nil, err
		}
	}
	if name == "wal.ckpt.tmp" {
		if f.skipCkptOpens > 0 {
			f.skipCkptOpens--
		} else if f.failNextCkptOpens > 0 {
			f.failNextCkptOpens--
			err := f.errOrEIO()
			f.mu.Unlock()
			return nil, err
		}
	}
	f.mu.Unlock()

	file, err := f.SimFS.Open(name)
	if err != nil {
		return nil, err
	}
	return &fuzzFaultFile{File: file, fs: f, name: name}, nil
}

func (f *fuzzFaultFS) Remove(name string) error {
	f.mu.Lock()
	if f.frozen {
		f.mu.Unlock()
		return sim.ErrInjectedIO
	}
	f.mu.Unlock()
	err := f.SimFS.Remove(name)
	if err == nil && name == installmarker.FileName {
		f.mu.Lock()
		f.unlinkedMarker = true
		f.mu.Unlock()
	}
	return err
}

func (f *fuzzFaultFS) Rename(oldName, newName string) error {
	f.mu.Lock()
	if f.frozen {
		f.mu.Unlock()
		return sim.ErrInjectedIO
	}
	f.mu.Unlock()
	return f.SimFS.Rename(oldName, newName)
}

func (f *fuzzFaultFS) SyncDir() error {
	f.mu.Lock()
	if f.frozen {
		f.mu.Unlock()
		return sim.ErrInjectedIO
	}
	if f.failAllSyncDir {
		err := f.errOrEIO()
		f.mu.Unlock()
		return err
	}
	if f.failNextSyncDir > 0 {
		f.failNextSyncDir--
		err := f.errOrEIO()
		f.mu.Unlock()
		return err
	}
	f.mu.Unlock()
	return f.SimFS.SyncDir()
}

func (f *fuzzFaultFS) Lock(name string) (io.Closer, error) {
	f.mu.Lock()
	if f.frozen {
		f.mu.Unlock()
		return nil, sim.ErrInjectedIO
	}
	f.mu.Unlock()
	return f.SimFS.Lock(name)
}

type fuzzFaultFile struct {
	sys.File
	fs   *fuzzFaultFS
	name string
}

func (ff *fuzzFaultFile) Pwrite(p []byte, off int64) (int, error) {
	ff.fs.mu.Lock()
	if ff.fs.frozen {
		ff.fs.mu.Unlock()
		return 0, sim.ErrInjectedIO
	}
	if strings.HasSuffix(ff.name, ".seg") && ff.fs.failNextSegWrites > 0 {
		ff.fs.failNextSegWrites--
		err := ff.fs.errOrEIO()
		ff.fs.mu.Unlock()
		return 0, err
	}
	ff.fs.mu.Unlock()
	return ff.File.Pwrite(p, off)
}

func (ff *fuzzFaultFile) Fdatasync() error {
	ff.fs.mu.Lock()
	if ff.fs.frozen {
		ff.fs.mu.Unlock()
		return sim.ErrInjectedIO
	}
	ff.fs.mu.Unlock()
	return ff.File.Fdatasync()
}

func (ff *fuzzFaultFile) Truncate(size int64) error {
	ff.fs.mu.Lock()
	if ff.fs.frozen {
		ff.fs.mu.Unlock()
		return sim.ErrInjectedIO
	}
	ff.fs.mu.Unlock()
	return ff.File.Truncate(size)
}

func (ff *fuzzFaultFile) Pread(p []byte, off int64) (int, error) {
	ff.fs.mu.Lock()
	if ff.fs.frozen {
		ff.fs.mu.Unlock()
		return 0, sim.ErrInjectedIO
	}
	ff.fs.mu.Unlock()
	return ff.File.Pread(p, off)
}

// fuzzListEngine is a SimFS-backed test Engine powered by the production
// *ListStaging implementation. It supports Checkpoint, NeedPersistedCommit
// headroom spills, InstallMarkerStore, QuarantineMarkerStore,
// SnapshotInstallVerifier, SnapshotInstallAborter, installRollbackObserver,
// LocalDataChecker, MaxPersistedLSNProvider, and BackgroundErrorChecker.
type fuzzListEngine struct {
	fs   *fuzzFaultFS
	mode VisibilityMode

	// orderMu is the caller ordering mutex held across Runtime.StageWithHook +
	// ListStaging.AddStagedWithWaiter (matching production engine contracts).
	orderMu sync.Mutex

	staging *ListStaging

	mu                sync.Mutex
	ckptLSN           uint64
	ckptData          map[string]string
	appliedLSN        uint64
	applied           map[string]string
	arenaMaxOps       int
	arenaHotOps       int
	spilledThroughLSN uint64
	spillCount        int
	deferNextCkpts    int

	writeMarkerErr   error
	removeMarkerErr  error
	wipeLocalErr     error
	spillErr         error
	ckptErr          error
	bgFatalErr       error
	onCheckpointHook func()
	abortCallCount   int
	closed           bool
}

type fuzzListEngineConfig struct {
	FS          *fuzzFaultFS
	Mode        VisibilityMode
	MaxBytes    int64
	MaxItems    int
	ApplyLimit  int
	ArenaMaxOps int
}

var (
	_ Engine                  = (*fuzzListEngine)(nil)
	_ InstallMarkerStore      = (*fuzzListEngine)(nil)
	_ QuarantineMarkerStore   = (*fuzzListEngine)(nil)
	_ LocalDataChecker        = (*fuzzListEngine)(nil)
	_ MaxPersistedLSNProvider = (*fuzzListEngine)(nil)
	_ BackgroundErrorChecker  = (*fuzzListEngine)(nil)
	_ SnapshotInstallVerifier = (*fuzzListEngine)(nil)
	_ SnapshotInstallAborter  = (*fuzzListEngine)(nil)
	_ installRollbackObserver = (*fuzzListEngine)(nil)
)

func newFuzzListEngine(cfg fuzzListEngineConfig) *fuzzListEngine {
	e := &fuzzListEngine{
		fs:          cfg.FS,
		mode:        cfg.Mode,
		ckptData:    make(map[string]string),
		applied:     make(map[string]string),
		arenaMaxOps: cfg.ArenaMaxOps,
	}
	e.staging = NewListStaging(ListStagingConfig{
		MaxBytes:   cfg.MaxBytes,
		MaxItems:   cfg.MaxItems,
		ApplyLimit: cfg.ApplyLimit,
		Validate: func(payload []byte) error {
			_, err := decodeMapOps(payload)
			return err
		},
		ApplyBatch:  e.applyBatch,
		ApplyMarker: e.applyMarker,
		OnTruncate:  e.onStagingTruncate,
		OnReset:     e.onStagingReset,
	})
	return e
}

// overlayListStaging wraps *ListStaging for VisibilityCommitOverlay engines so
// OutcomeFor reports committed staged entries as delivered immediately upon
// AdvanceCommit (matching VisibilityCommitOverlay semantics where Finish does
// not wait for asynchronous Apply).
type overlayListStaging struct {
	*ListStaging
}

func (s *overlayListStaging) OutcomeFor(id RecordID) (bool, error) {
	if delivered, err := s.ListStaging.OutcomeFor(id); delivered {
		return true, err
	}
	if id.Valid() && id.LSN <= s.ListStaging.CommittedLSN() {
		return true, nil
	}
	return false, nil
}

func (e *fuzzListEngine) Staging() Staging {
	if e.mode == VisibilityCommitOverlay {
		return &overlayListStaging{ListStaging: e.staging}
	}
	return e.staging
}

func (e *fuzzListEngine) applyBatch(entries []ListEntry) ListApplyResult {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.closed {
		return ListApplyResult{AppliedThrough: e.appliedLSN, Err: ErrClosed}
	}

	var (
		outcomes     []ListOutcome
		appliedCount int
	)
	for _, entry := range entries {
		ops, err := decodeMapOps(entry.Payload)
		if err != nil {
			return ListApplyResult{
				AppliedThrough: e.appliedLSN,
				Outcomes:       outcomes,
				Err:            err,
			}
		}
		if e.arenaMaxOps > 0 && e.arenaHotOps+len(ops) > e.arenaMaxOps {
			if appliedCount == 0 {
				return ListApplyResult{
					AppliedThrough:      e.appliedLSN,
					NeedPersistedCommit: entry.LSN,
				}
			}
			break
		}
		for _, op := range ops {
			e.applied[op.Key] = op.Val
		}
		e.arenaHotOps += len(ops)
		if entry.LSN > e.appliedLSN {
			e.appliedLSN = entry.LSN
		}
		if entry.ID.Valid() {
			outcomes = append(outcomes, ListOutcome{ID: entry.ID})
		}
		appliedCount++
	}
	return ListApplyResult{
		AppliedThrough: e.appliedLSN,
		Outcomes:       outcomes,
	}
}

func (e *fuzzListEngine) applyMarker(upTo uint64) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return ErrClosed
	}
	if upTo > e.appliedLSN {
		e.appliedLSN = upTo
	}
	return nil
}

func (e *fuzzListEngine) onStagingTruncate(afterLSN uint64) {
	if afterLSN != 0 {
		return
	}
	e.mu.Lock()
	clear(e.applied)
	clear(e.ckptData)
	e.appliedLSN = 0
	e.ckptLSN = 0
	e.arenaHotOps = 0
	e.spilledThroughLSN = 0
	e.mu.Unlock()
}

func (e *fuzzListEngine) onStagingReset(baseLSN uint64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if baseLSN == 0 {
		clear(e.applied)
		clear(e.ckptData)
		e.appliedLSN = 0
		e.ckptLSN = 0
		e.arenaHotOps = 0
		e.spilledThroughLSN = 0
		return
	}
	if baseLSN == e.ckptLSN {
		clear(e.applied)
		for k, v := range e.ckptData {
			e.applied[k] = v
		}
		e.appliedLSN = e.ckptLSN
		e.arenaHotOps = 0
		if e.spilledThroughLSN > baseLSN {
			e.spilledThroughLSN = baseLSN
		}
	}
}

func (e *fuzzListEngine) PutWithHook(ctx context.Context, rt *Runtime, useHook bool, ops ...mapOp) (Staged, error) {
	raw := encodeMapOps(ops...)

	e.orderMu.Lock()
	var (
		st  Staged
		err error
	)
	if useHook {
		st, err = rt.StageWithHook(raw, func(id RecordID) error {
			return e.staging.AddStagedWithWaiter(id, raw)
		})
	} else {
		st, err = rt.Stage(raw)
		if err == nil {
			if addErr := e.staging.AddStagedWithWaiter(st.ID, raw); addErr != nil {
				e.orderMu.Unlock()
				return st, addErr
			}
		}
	}
	e.orderMu.Unlock()
	if err != nil {
		return Staged{}, err
	}
	defer e.staging.ReleaseOutcome(st.ID)

	if err := rt.Finish(ctx, st); err != nil {
		return st, err
	}
	return st, nil
}

func (e *fuzzListEngine) StageOnly(rt *Runtime, useHook bool, ops ...mapOp) (Staged, error) {
	raw := encodeMapOps(ops...)

	e.orderMu.Lock()
	defer e.orderMu.Unlock()

	if useHook {
		return rt.StageWithHook(raw, func(id RecordID) error {
			return e.staging.AddStagedWithWaiter(id, raw)
		})
	}
	st, err := rt.Stage(raw)
	if err != nil {
		return Staged{}, err
	}
	if addErr := e.staging.AddStagedWithWaiter(st.ID, raw); addErr != nil {
		return st, addErr
	}
	return st, nil
}

func (e *fuzzListEngine) SnapshotAppliedState() (uint64, map[string]string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make(map[string]string, len(e.applied))
	for k, v := range e.applied {
		out[k] = v
	}
	return e.appliedLSN, out
}

func (e *fuzzListEngine) SnapshotVisibleMap(committedLSN uint64) map[string]string {
	_, out := e.SnapshotAppliedState()
	if e.mode != VisibilityCommitOverlay {
		return out
	}
	for _, entry := range e.staging.PendingEntries() {
		if entry.LSN > committedLSN {
			break
		}
		ops, err := decodeMapOps(entry.Payload)
		if err != nil {
			continue
		}
		for _, op := range ops {
			out[op.Key] = op.Val
		}
	}
	return out
}

func (e *fuzzListEngine) rebuildReplayFn(recs []wal.Record, targetLSN uint64) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	clear(e.applied)
	for k, v := range e.ckptData {
		e.applied[k] = v
	}
	e.appliedLSN = e.ckptLSN
	e.arenaHotOps = 0
	for _, rec := range recs {
		if rec.LSN <= e.ckptLSN {
			continue
		}
		if rec.Type == wal.RecKVOp {
			ops, err := decodeMapOps(rec.Payload)
			if err != nil {
				return err
			}
			for _, op := range ops {
				e.applied[op.Key] = op.Val
			}
		}
		if rec.LSN > e.appliedLSN {
			e.appliedLSN = rec.LSN
		}
	}
	if targetLSN > e.appliedLSN {
		e.appliedLSN = targetLSN
	}
	return nil
}

func (e *fuzzListEngine) SpillForHeadroom(_ context.Context, persistedLSN uint64) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.spillErr != nil {
		err := e.spillErr
		e.spillErr = nil
		return err
	}
	e.arenaHotOps = 0
	e.spillCount++
	if e.appliedLSN > e.spilledThroughLSN && e.appliedLSN <= persistedLSN {
		e.spilledThroughLSN = e.appliedLSN
	}
	return nil
}

func (e *fuzzListEngine) Checkpoint(_ context.Context, upTo uint64, persistCommit func(uint64) (uint64, error)) CheckpointResult {
	e.mu.Lock()
	hook := e.onCheckpointHook
	e.onCheckpointHook = nil
	e.mu.Unlock()
	if hook != nil {
		hook()
	}

	e.mu.Lock()
	if e.ckptErr != nil {
		err := e.ckptErr
		e.ckptErr = nil
		e.mu.Unlock()
		return CheckpointResult{Err: err}
	}
	if e.deferNextCkpts > 0 {
		e.deferNextCkpts--
		e.mu.Unlock()
		return CheckpointResult{Deferred: true}
	}
	target := min(upTo, e.appliedLSN)
	if target == 0 || target <= e.ckptLSN {
		covered := e.ckptLSN
		e.mu.Unlock()
		return CheckpointResult{CoveredLSN: covered}
	}
	e.mu.Unlock()

	if persistCommit != nil {
		persisted, err := persistCommit(target)
		if err != nil {
			return CheckpointResult{Err: err}
		}
		if persisted < target {
			target = persisted
		}
	}

	e.mu.Lock()
	if target == 0 || target <= e.ckptLSN {
		covered := e.ckptLSN
		e.mu.Unlock()
		return CheckpointResult{CoveredLSN: covered}
	}
	// Snapshot applied state only when e.appliedLSN == target (normal in sequential
	// fuzz steps; in concurrent mode, defer cleanly if appliedLSN moved past target).
	if e.appliedLSN != target {
		e.mu.Unlock()
		return CheckpointResult{Deferred: true}
	}
	snap := make(map[string]string, len(e.applied))
	for k, v := range e.applied {
		snap[k] = v
	}
	e.mu.Unlock()

	if err := writeJSONAtomic(e.fs, fuzzCkptFileName, fuzzCkptTmpName, mapCkptFile{
		CoveredLSN: target,
		Data:       snap,
	}); err != nil {
		return CheckpointResult{Err: err}
	}

	e.mu.Lock()
	e.ckptLSN = target
	e.ckptData = snap
	e.mu.Unlock()

	return CheckpointResult{CoveredLSN: target}
}

func (e *fuzzListEngine) Recover(_ context.Context) (uint64, error) {
	raw, err := readFileAll(e.fs, fuzzCkptFileName)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			e.mu.Lock()
			e.ckptLSN = 0
			clear(e.ckptData)
			e.appliedLSN = 0
			clear(e.applied)
			e.arenaHotOps = 0
			e.spilledThroughLSN = 0
			e.mu.Unlock()
			e.staging.Reset(0)
			return 0, nil
		}
		return 0, err
	}

	var ckpt mapCkptFile
	if err := json.Unmarshal(raw, &ckpt); err != nil {
		return 0, fmt.Errorf("%w: corrupt checkpoint: %v", errMapFatalStorage, err)
	}
	if ckpt.Data == nil {
		ckpt.Data = make(map[string]string)
	}

	e.mu.Lock()
	e.ckptLSN = ckpt.CoveredLSN
	e.ckptData = make(map[string]string, len(ckpt.Data))
	e.applied = make(map[string]string, len(ckpt.Data))
	for k, v := range ckpt.Data {
		e.ckptData[k] = v
		e.applied[k] = v
	}
	e.appliedLSN = ckpt.CoveredLSN
	e.arenaHotOps = 0
	e.spilledThroughLSN = ckpt.CoveredLSN
	e.mu.Unlock()

	e.staging.Reset(ckpt.CoveredLSN)
	return ckpt.CoveredLSN, nil
}

func (e *fuzzListEngine) WipeLocal() error {
	e.mu.Lock()
	if e.wipeLocalErr != nil {
		err := e.wipeLocalErr
		e.wipeLocalErr = nil
		e.mu.Unlock()
		return err
	}
	e.mu.Unlock()

	if err := e.fs.Remove(fuzzCkptFileName); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := e.fs.Remove(fuzzCkptTmpName); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := e.fs.Remove(fuzzSnapStageFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := e.fs.SyncDir(); err != nil {
		return err
	}

	e.mu.Lock()
	e.ckptLSN = 0
	clear(e.ckptData)
	e.appliedLSN = 0
	clear(e.applied)
	e.arenaHotOps = 0
	e.spilledThroughLSN = 0
	e.mu.Unlock()
	return nil
}

func (e *fuzzListEngine) ClassifyError(err error) (ErrorClass, bool) {
	switch {
	case errors.Is(err, errMapFatalStorage):
		return ClassFatalStorage, true
	case errors.Is(err, errMapTransient):
		return ClassTransient, true
	case errors.Is(err, errMapValidation):
		return ClassCallerValidation, true
	case errors.Is(err, sim.ErrInjectedIO), errors.Is(err, sim.ErrNoSpace), errors.Is(err, syscall.EIO):
		return ClassFatalStorage, true
	default:
		return ClassNone, false
	}
}

func (e *fuzzListEngine) Close() error {
	e.mu.Lock()
	e.closed = true
	e.mu.Unlock()
	return nil
}

func (e *fuzzListEngine) HasInstallMarker() (bool, error) {
	return installmarker.Has(e.fs)
}

func (e *fuzzListEngine) WriteInstallMarker() error {
	e.mu.Lock()
	if e.writeMarkerErr != nil {
		err := e.writeMarkerErr
		e.writeMarkerErr = nil
		e.mu.Unlock()
		return err
	}
	e.mu.Unlock()
	return installmarker.Write(e.fs)
}

func (e *fuzzListEngine) RemoveInstallMarker() error {
	e.mu.Lock()
	if e.removeMarkerErr != nil {
		err := e.removeMarkerErr
		e.removeMarkerErr = nil
		e.mu.Unlock()
		return err
	}
	e.mu.Unlock()
	return installmarker.Remove(e.fs)
}

func (e *fuzzListEngine) HasQuarantineMarker() (bool, error) {
	return fileExists(e.fs, fuzzQuarMarkerFile), nil
}

func (e *fuzzListEngine) WriteQuarantineMarker() error {
	return writeMarkerFile(e.fs, fuzzQuarMarkerFile)
}

func (e *fuzzListEngine) RemoveQuarantineMarker() error {
	if err := e.fs.Remove(fuzzQuarMarkerFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return e.fs.SyncDir()
}

func (e *fuzzListEngine) QuarantineLocal(_, _ uint64) error {
	if err := e.fs.Remove(fuzzCkptFileName); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return e.fs.SyncDir()
}

func (e *fuzzListEngine) HasLocalData() (bool, error) {
	return fileExists(e.fs, fuzzCkptFileName), nil
}

func (e *fuzzListEngine) MaxPersistedLSN() uint64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return max(e.ckptLSN, e.spilledThroughLSN)
}

func (e *fuzzListEngine) BackgroundError() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.bgFatalErr
}

func (e *fuzzListEngine) StageSnapshotFiles(coveredLSN uint64, data map[string]string, cutValid bool) error {
	copied := make(map[string]string, len(data))
	for k, v := range data {
		copied[k] = v
	}
	return writeJSONAtomic(e.fs, fuzzSnapStageFile, fuzzCkptTmpName, mapSnapStage{
		CoveredLSN: coveredLSN,
		CutValid:   cutValid,
		Data:       copied,
	})
}

func (e *fuzzListEngine) VerifyInstalledSnapshot(_ context.Context, expectedLSN uint64) (uint64, error) {
	raw, err := readFileAll(e.fs, fuzzSnapStageFile)
	if err != nil {
		return 0, err
	}
	var st mapSnapStage
	if err := json.Unmarshal(raw, &st); err != nil {
		return 0, err
	}
	if !st.CutValid {
		return 0, errMapBadCut
	}
	if st.CoveredLSN != expectedLSN {
		return st.CoveredLSN, nil
	}

	if err := writeJSONAtomic(e.fs, fuzzCkptFileName, fuzzCkptTmpName, mapCkptFile{
		CoveredLSN: st.CoveredLSN,
		Data:       st.Data,
	}); err != nil {
		return 0, err
	}
	_ = e.fs.Remove(fuzzSnapStageFile)
	_ = e.fs.SyncDir()

	e.mu.Lock()
	e.ckptLSN = st.CoveredLSN
	e.ckptData = make(map[string]string, len(st.Data))
	e.applied = make(map[string]string, len(st.Data))
	for k, v := range st.Data {
		e.ckptData[k] = v
		e.applied[k] = v
	}
	e.appliedLSN = st.CoveredLSN
	e.arenaHotOps = 0
	e.spilledThroughLSN = st.CoveredLSN
	e.mu.Unlock()

	return st.CoveredLSN, nil
}

func (e *fuzzListEngine) AbortSnapshotInstall() error {
	e.mu.Lock()
	e.abortCallCount++
	e.mu.Unlock()

	if err := e.fs.Remove(fuzzCkptFileName); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := e.fs.Remove(fuzzSnapStageFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := e.fs.SyncDir(); err != nil {
		return err
	}
	e.mu.Lock()
	clear(e.ckptData)
	clear(e.applied)
	e.appliedLSN = 0
	e.ckptLSN = 0
	e.arenaHotOps = 0
	e.spilledThroughLSN = 0
	e.mu.Unlock()
	return nil
}

func (e *fuzzListEngine) OnInstallRollback() {
	e.mu.Lock()
	clear(e.applied)
	clear(e.ckptData)
	e.appliedLSN = 0
	e.ckptLSN = 0
	e.arenaHotOps = 0
	e.spilledThroughLSN = 0
	e.mu.Unlock()
	e.staging.Reset(0)
}

// ============================================================================
// Ground-Truth Logical Oracle for TestShardCrashAndFaultFuzzer
// ============================================================================

type oracleRec struct {
	lsn        uint64
	term       uint64
	recType    wal.RecordType
	ops        []mapOp
	payload    []byte
	prefixHash uint64
}

type oracleSnap struct {
	term       uint64
	lsn        uint64
	prefixHash uint64
	kv         map[string]string
}

type shardOracle struct {
	baseLSN              uint64
	baseTerm             uint64
	baseHash             uint64
	baseKV               map[string]string
	records              map[uint64]oracleRec
	maxLSN               uint64
	persistedCommitFloor uint64
	ackedPrimaryLSN      uint64
	pendingSnap          *oracleSnap
}

func newShardOracle() *shardOracle {
	return &shardOracle{
		baseKV:  make(map[string]string),
		records: make(map[uint64]oracleRec),
	}
}

func cloneStringMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func (o *shardOracle) recordAppend(lsn, term uint64, recType wal.RecordType, ops []mapOp, payload []byte, prefixHash uint64) {
	o.records[lsn] = oracleRec{
		lsn:        lsn,
		term:       term,
		recType:    recType,
		ops:        append([]mapOp(nil), ops...),
		payload:    bytes.Clone(payload),
		prefixHash: prefixHash,
	}
	if lsn > o.maxLSN {
		o.maxLSN = lsn
	}
}

func (o *shardOracle) truncateAbove(anchorLSN uint64) {
	for lsn := range o.records {
		if lsn > anchorLSN {
			delete(o.records, lsn)
		}
	}
	if o.maxLSN > anchorLSN {
		o.maxLSN = anchorLSN
	}
	if o.maxLSN < o.baseLSN {
		o.maxLSN = o.baseLSN
	}
}

func (o *shardOracle) resetTo(term, resetLSN, prefixHash uint64, kv map[string]string) {
	o.baseLSN = resetLSN
	o.baseTerm = term
	o.baseHash = prefixHash
	o.baseKV = cloneStringMap(kv)
	clear(o.records)
	o.maxLSN = resetLSN
	o.persistedCommitFloor = resetLSN
	o.ackedPrimaryLSN = resetLSN
	o.pendingSnap = nil
}

func (o *shardOracle) hashAt(lsn uint64) (uint64, bool) {
	if lsn == o.baseLSN {
		return o.baseHash, true
	}
	if rec, ok := o.records[lsn]; ok {
		return rec.prefixHash, true
	}
	return 0, false
}

func (o *shardOracle) kvAt(t *testing.T, lsn uint64) map[string]string {
	t.Helper()
	require.GreaterOrEqual(t, lsn, o.baseLSN, "oracle kvAt(%d) below baseLSN %d", lsn, o.baseLSN)
	out := cloneStringMap(o.baseKV)
	for i := o.baseLSN + 1; i <= lsn; i++ {
		rec, ok := o.records[i]
		require.True(t, ok, "oracle missing record at LSN %d (baseLSN=%d target=%d) — skipped LSN!", i, o.baseLSN, lsn)
		if rec.recType == wal.RecKVOp {
			for _, op := range rec.ops {
				out[op.Key] = op.Val
			}
		}
	}
	return out
}

func (o *shardOracle) observePersistedFloor(rt *Runtime) {
	if rt.NeedsCatchup() || rt.Installing() {
		return
	}
	wm := rt.Watermarks()
	var rBound uint64
	if wm.R > 0 {
		rBound = wm.R - 1
	}
	floor := max(wm.P, wm.K, rBound)
	if floor > o.persistedCommitFloor {
		o.persistedCommitFloor = floor
	}
}

// ============================================================================
// Harness for TestShardCrashAndFaultFuzzer
// ============================================================================

type shardFuzzHarness struct {
	t       *testing.T
	seed    int64
	shardID uint32
	rng     *rand.Rand
	trace   bool

	mode                      VisibilityMode
	applyNeedsPersistedCommit bool
	useCoord                  bool
	useBgApplier              bool
	maxStagingBytes           int64
	arenaMaxOps               int
	powerLossMode             sim.PowerLossMode

	clk       *sim.SimClock
	walSimFS  *sim.SimFS
	engSimFS  *sim.SimFS
	walFS     *fuzzFaultFS
	engFS     *fuzzFaultFS
	w         *wal.WAL
	coord     *wal.NodeWALCoordinator
	dirtySet  *DirtySet
	eng       *fuzzListEngine
	rt        *Runtime
	oracle    *shardOracle
	commitTrk bool
	useWaiter bool

	keyPool         []string
	activePins      []func()
	pendingOutcomes []RecordID
	valSeq          uint64
	step            int
}

func newShardFuzzHarness(t *testing.T, seed int64, trace bool) *shardFuzzHarness {
	t.Helper()
	rng := rand.New(rand.NewPCG(uint64(seed)*0x9e3779b97f4a7c15+1, uint64(seed)+17))

	var (
		mode                      VisibilityMode
		applyNeedsPersistedCommit bool
		useCoord                  bool
		maxStagingBytes           int64
		arenaMaxOps               int
	)
	switch seed % 4 {
	case 0:
		mode = VisibilityApplied
		applyNeedsPersistedCommit = false
		useCoord = true
		arenaMaxOps = 3
	case 1:
		mode = VisibilityApplied
		applyNeedsPersistedCommit = true
		useCoord = false
		arenaMaxOps = 4
	case 2:
		mode = VisibilityCommitOverlay
		applyNeedsPersistedCommit = true
		useCoord = true
		arenaMaxOps = 3
	default:
		mode = VisibilityCommitOverlay
		applyNeedsPersistedCommit = false
		useCoord = false
		maxStagingBytes = 256
		arenaMaxOps = 5
	}

	powerLoss := sim.PowerLossDropAll
	if seed%2 == 1 {
		powerLoss = sim.PowerLossReorderSubset
	}

	h := &shardFuzzHarness{
		t:                         t,
		seed:                      seed,
		shardID:                   uint32(7000 + seed),
		rng:                       rng,
		trace:                     trace,
		mode:                      mode,
		applyNeedsPersistedCommit: applyNeedsPersistedCommit,
		useCoord:                  useCoord,
		useBgApplier:              seed%4 == 3,
		maxStagingBytes:           maxStagingBytes,
		arenaMaxOps:               arenaMaxOps,
		powerLossMode:             powerLoss,
		clk:                       sim.NewSimClock(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)),
		walSimFS:                  sim.NewSimFS(sim.NewRand(uint64(seed*101 + 1))),
		engSimFS:                  sim.NewSimFS(sim.NewRand(uint64(seed*101 + 2))),
		dirtySet:                  NewDirtySet(),
		oracle:                    newShardOracle(),
		keyPool:                   []string{"k0", "k1", "k2", "k3", "k4", "k5", "k6", "k7"},
	}
	h.walFS = newFuzzFaultFS(h.walSimFS)
	h.engFS = newFuzzFaultFS(h.engSimFS)

	h.openRuntime(false, 1)
	return h
}

func (h *shardFuzzHarness) logf(format string, args ...any) {
	if h.trace {
		h.t.Logf("[seed=%d step=%d] "+format, append([]any{h.seed, h.step}, args...)...)
	}
}

func (h *shardFuzzHarness) openRuntime(commitTracking bool, term uint64) {
	h.t.Helper()
	h.walFS.UnfreezeAndResetFaults()
	h.engFS.UnfreezeAndResetFaults()

	w, err := wal.Open(h.walFS,
		wal.WithClock(h.clk),
		wal.WithPerShardLSN(true),
		wal.WithSegmentBytes(2048),
	)
	require.NoError(h.t, err)
	h.w = w

	if h.useCoord {
		h.coord = wal.NewNodeWALCoordinator(w, h.clk)
	} else {
		h.coord = nil
	}

	h.eng = newFuzzListEngine(fuzzListEngineConfig{
		FS:          h.engFS,
		Mode:        h.mode,
		MaxBytes:    h.maxStagingBytes,
		ArenaMaxOps: h.arenaMaxOps,
	})

	applyMode := ApplyModeManual
	if h.useBgApplier {
		applyMode = ApplyModeBackground
	}
	localPolicy := LocalCommitPersist
	if h.seed%2 == 1 {
		localPolicy = LocalCommitInWAL
	}

	rt, err := OpenRuntime(context.Background(), RuntimeConfig{
		ShardID:                   h.shardID,
		RecordType:                wal.RecKVOp,
		VisibilityMode:            h.mode,
		ApplyNeedsPersistedCommit: h.applyNeedsPersistedCommit,
		ApplyMode:                 applyMode,
		LocalCommitPolicy:         localPolicy,
		CommitTracking:            commitTracking,
		Engine:                    h.eng,
		WAL:                       h.w,
		WALCoord:                  h.coord,
		Clock:                     h.clk,
		DirtySet:                  h.dirtySet,
		Term:                      term,
		ApplierMinBackoff:         time.Millisecond,
		ApplierMaxBackoff:         5 * time.Millisecond,
	})
	require.NoError(h.t, err)
	h.rt = rt
	h.commitTrk = commitTracking
	h.useWaiter = false
	h.activePins = nil
	h.pendingOutcomes = nil
}

func (h *shardFuzzHarness) closeAllClean() {
	h.releaseAllPins()
	h.releaseAllPendingOutcomes()
	if h.rt != nil && !h.rt.Closed() {
		require.NoError(h.t, h.rt.Close())
	}
	if h.coord != nil {
		_ = h.coord.Close()
		h.coord = nil
	}
	if h.w != nil {
		_ = h.w.Close()
		h.w = nil
	}
}

func (h *shardFuzzHarness) releaseAllPins() {
	for _, unpin := range h.activePins {
		unpin()
	}
	h.activePins = nil
}

func (h *shardFuzzHarness) releaseAllPendingOutcomes() {
	if h.eng != nil {
		for _, id := range h.pendingOutcomes {
			h.eng.staging.ReleaseOutcome(id)
		}
	}
	h.pendingOutcomes = nil
}

func (h *shardFuzzHarness) nextOps() []mapOp {
	n := 1 + h.rng.IntN(2)
	ops := make([]mapOp, n)
	for i := 0; i < n; i++ {
		h.valSeq++
		ops[i] = mapOp{
			Key: h.keyPool[h.rng.IntN(len(h.keyPool))],
			Val: fmt.Sprintf("s%d_v%d", h.seed, h.valSeq),
		}
	}
	return ops
}

func (h *shardFuzzHarness) nextPowerLossMode() sim.PowerLossMode {
	if (h.seed+int64(h.step))%2 == 0 {
		return sim.PowerLossDropAll
	}
	return sim.PowerLossReorderSubset
}

func (h *shardFuzzHarness) waitBackgroundApplyQuiesced() {
	if !h.useBgApplier || h.rt == nil || h.rt.Closed() {
		return
	}
	h.rt.PauseAndDrainApply()
	h.rt.ResumeApply()
}

// assertShardInvariants is the strict per-step invariant checker executed after
// EVERY step, error/retry, crash/reopen, and final drain.
func (h *shardFuzzHarness) assertShardInvariants(label string) {
	h.t.Helper()
	if h.rt == nil || h.rt.Closed() {
		return
	}

	// Pause background apply while taking a consistent cross-layer snapshot.
	if h.useBgApplier {
		h.rt.PauseAndDrainApply()
		defer h.rt.ResumeApply()
	}

	// 1. Watermarks & LSNOrderInv.
	wm := h.rt.Watermarks()
	require.NoError(h.t, wm.CheckLSNOrder(), "[seed=%d step=%d %s] CheckLSNOrder failed: %+v", h.seed, h.step, label, wm)
	require.LessOrEqual(h.t, wm.A, wm.C, "[seed=%d step=%d %s] A=%d > C=%d", h.seed, h.step, label, wm.A, wm.C)
	require.LessOrEqual(h.t, wm.C, wm.D, "[seed=%d step=%d %s] C=%d > D=%d", h.seed, h.step, label, wm.C, wm.D)
	require.LessOrEqual(h.t, wm.P, wm.D, "[seed=%d step=%d %s] P=%d > D=%d", h.seed, h.step, label, wm.P, wm.D)
	if wm.WALRegistered && wm.F > 0 {
		require.LessOrEqual(h.t, wm.F-1, wm.K, "[seed=%d step=%d %s] F=%d > K+1 (K=%d)", h.seed, h.step, label, wm.F, wm.K)
	}
	if minPin := h.rt.MinActivePinLSN(); minPin > 0 && wm.WALRegistered && wm.F > 0 {
		require.LessOrEqual(h.t, wm.F, minPin, "[seed=%d step=%d %s] F=%d exceeded MinActivePinLSN=%d", h.seed, h.step, label, wm.F, minPin)
	}

	// 2. ListStaging internal consistency.
	st := h.eng.staging
	require.GreaterOrEqual(h.t, st.Bytes(), int64(0), "[seed=%d step=%d %s] negative staging bytes", h.seed, h.step, label)
	entries := st.PendingEntries()
	var sumBytes int64
	var prevEntryLSN uint64
	stApplied := st.AppliedLSN()
	for _, e := range entries {
		require.Greater(h.t, e.LSN, prevEntryLSN, "[seed=%d step=%d %s] non-monotonic staged LSN %d <= %d", h.seed, h.step, label, e.LSN, prevEntryLSN)
		require.Greater(h.t, e.LSN, stApplied, "[seed=%d step=%d %s] staged entry LSN %d <= staging appliedLSN %d", h.seed, h.step, label, e.LSN, stApplied)
		prevEntryLSN = e.LSN
		sumBytes += e.Bytes
	}
	require.Equal(h.t, sumBytes, st.Bytes(), "[seed=%d step=%d %s] staging byte accounting mismatch", h.seed, h.step, label)

	if h.rt.NeedsCatchup() || h.rt.Installing() {
		return
	}

	// 3. Applied engine KV state matches ground-truth committed prefix 1-to-1.
	engAppliedLSN, gotKV := h.eng.SnapshotAppliedState()
	require.Equal(h.t, wm.A, engAppliedLSN, "[seed=%d step=%d %s] runtime A=%d != engine appliedLSN=%d", h.seed, h.step, label, wm.A, engAppliedLSN)
	wantKV := h.oracle.kvAt(h.t, wm.A)
	require.Equal(h.t, wantKV, gotKV, "[seed=%d step=%d %s] applied KV mismatch at A=%d", h.seed, h.step, label, wm.A)

	if h.mode == VisibilityCommitOverlay {
		gotVis := h.eng.SnapshotVisibleMap(wm.C)
		wantVis := h.oracle.kvAt(h.t, wm.C)
		require.Equal(h.t, wantVis, gotVis, "[seed=%d step=%d %s] overlay visible KV mismatch at C=%d", h.seed, h.step, label, wm.C)
	}

	// Committed durability survival check.
	require.GreaterOrEqual(h.t, wm.C, h.oracle.persistedCommitFloor,
		"[seed=%d step=%d %s] C=%d regressed below persistedCommitFloor=%d", h.seed, h.step, label, wm.C, h.oracle.persistedCommitFloor)
	if !h.rt.CommitTracking() {
		require.GreaterOrEqual(h.t, wm.C, h.oracle.ackedPrimaryLSN,
			"[seed=%d step=%d %s] C=%d regressed below ackedPrimaryLSN=%d", h.seed, h.step, label, wm.C, h.oracle.ackedPrimaryLSN)
	}

	// 4. WAL durable records in [max(reclaimFloor, baseLSN+1), D] are strictly
	// monotonic, CRC-valid, and match oracle records 1-to-1.
	if h.w != nil && !h.w.Halted() && wm.WALRegistered && wm.D > 0 {
		fromLSN := max(wm.F, h.oracle.baseLSN+1)
		if fromLSN <= wm.D {
			var prevLSN uint64
			err := h.w.ReplayShardRange(h.shardID, fromLSN, wm.D, func(rec wal.Record) error {
				if rec.ShardID != h.shardID {
					return nil
				}
				if rec.Type == wal.RecShardReset || rec.Type == wal.RecShardTruncate || rec.Type == wal.RecCheckpoint {
					return nil
				}
				require.Greater(h.t, rec.LSN, prevLSN, "[seed=%d step=%d %s] WAL replay non-monotonic LSN %d <= %d", h.seed, h.step, label, rec.LSN, prevLSN)
				require.LessOrEqual(h.t, rec.LSN, wm.D, "[seed=%d step=%d %s] WAL replay LSN %d > D=%d", h.seed, h.step, label, rec.LSN, wm.D)
				prevLSN = rec.LSN

				orec, ok := h.oracle.records[rec.LSN]
				require.True(h.t, ok, "[seed=%d step=%d %s] WAL record at LSN %d not in oracle", h.seed, h.step, label, rec.LSN)
				require.Equal(h.t, orec.recType, rec.Type, "[seed=%d step=%d %s] WAL type mismatch at LSN %d", h.seed, h.step, label, rec.LSN)
				if rec.Type == wal.RecKVOp {
					require.Equal(h.t, orec.payload, rec.Payload, "[seed=%d step=%d %s] WAL payload mismatch at LSN %d", h.seed, h.step, label, rec.LSN)
				}
				if orec.prefixHash != 0 {
					require.Equal(h.t, orec.prefixHash, rec.PrefixHash, "[seed=%d step=%d %s] WAL prefixHash mismatch at LSN %d", h.seed, h.step, label, rec.LSN)
				}
				return nil
			})
			require.NoError(h.t, err, "[seed=%d step=%d %s] WAL ReplayShardRange[%d..%d] failed", h.seed, h.step, label, fromLSN, wm.D)
		}
	}
}

// ============================================================================
// Step Actions
// ============================================================================

func (h *shardFuzzHarness) ensureHealthyForNormalOps() bool {
	if h.w != nil && h.w.Halted() {
		h.logf("reopening halted WAL")
		h.cleanRestart()
	}
	if h.rt.NeedsCatchup() || h.rt.Installing() || h.rt.UnhealthyError() != nil {
		h.completeCatchupInstallClean()
	}
	return !h.rt.NeedsCatchup() && !h.rt.Installing() && h.rt.UnhealthyError() == nil
}

func (h *shardFuzzHarness) cleanRestart() {
	h.t.Helper()
	term := h.rt.Term()
	commitTrk := h.rt.CommitTracking()
	h.oracle.observePersistedFloor(h.rt)
	h.closeAllClean()
	h.openRuntime(commitTrk, term)
	h.reconcileOracleAfterReopen(commitTrk, false)
	h.assertShardInvariants("clean_restart")
}

func (h *shardFuzzHarness) reconcileOracleAfterReopen(reopenedWithCommitTracking bool, fromInstallCrash bool) {
	h.t.Helper()
	if h.rt.NeedsCatchup() {
		return
	}
	wm := h.rt.Watermarks()

	// If a crash occurred during ResetFromSnapshot and recovery opened cleanly
	// at the new snapshot without NeedsCatchup, adopt pendingSnap!
	if fromInstallCrash && h.oracle.pendingSnap != nil && wm.K == h.oracle.pendingSnap.lsn && wm.D >= h.oracle.pendingSnap.lsn {
		snap := h.oracle.pendingSnap
		h.oracle.resetTo(snap.term, snap.lsn, snap.prefixHash, snap.kv)
		return
	}

	// Trim any unsynced tail records lost in the crash above recovered D.
	h.oracle.truncateAbove(wm.D)
	if reopenedWithCommitTracking {
		// Volatile C that was not persisted before crash may not survive
		// CommitTracking=true reopen; persistedCommitFloor MUST survive.
		require.GreaterOrEqual(h.t, wm.C, h.oracle.persistedCommitFloor,
			"[seed=%d step=%d] lost persisted commit across crash: C=%d < floor=%d", h.seed, h.step, wm.C, h.oracle.persistedCommitFloor)
	}
	h.oracle.observePersistedFloor(h.rt)
}

func (h *shardFuzzHarness) stepPrimaryWrite() {
	if !h.ensureHealthyForNormalOps() {
		return
	}
	if h.rt.Fenced() || h.rt.ReplicaOnly() {
		if err := h.rt.Unfence(h.rt.Term()); err != nil {
			h.logf("primary unfence err=%v", err)
			return
		}
	}

	variant := h.rng.IntN(4)
	ops := h.nextOps()
	useHook := h.rng.IntN(2) == 0

	switch variant {
	case 0, 1:
		// Normal primary write (CommitTracking=false).
		h.rt.SetReadCommitWaiter(nil)
		h.rt.SetCommitTracking(false)
		h.commitTrk = false
		h.useWaiter = false
		st, err := h.eng.PutWithHook(context.Background(), h.rt, useHook, ops...)
		if err != nil {
			h.logf("primary PutWithHook err=%v", err)
			if st.ID.Valid() {
				h.oracle.recordAppend(st.ID.LSN, st.ID.Term, wal.RecKVOp, ops, st.Record.Payload, st.Record.PrefixHash)
			}
			return
		}
		h.oracle.recordAppend(st.ID.LSN, st.ID.Term, wal.RecKVOp, ops, st.Record.Payload, st.Record.PrefixHash)
		if st.ID.LSN > h.oracle.ackedPrimaryLSN {
			h.oracle.ackedPrimaryLSN = st.ID.LSN
		}
		h.oracle.observePersistedFloor(h.rt)
		// Also verify WaitReadVisible on primary.
		_ = h.rt.WaitReadVisible(context.Background(), st.ID.LSN)
		h.logf("primary Put ok lsn=%d term=%d", st.ID.LSN, st.ID.Term)

	case 2:
		// Primary write with ReadCommitWaiter installed (CommitTracking=true).
		failWaiter := h.rng.IntN(4) == 0
		h.rt.SetReadCommitWaiter(ReadCommitWaiterFunc(func(_ context.Context, lsn uint64) error {
			if failWaiter {
				return context.DeadlineExceeded
			}
			h.rt.AdvanceCommit(lsn)
			return nil
		}))
		h.commitTrk = true
		h.useWaiter = true
		st, err := h.eng.PutWithHook(context.Background(), h.rt, useHook, ops...)
		if st.ID.Valid() {
			h.oracle.recordAppend(st.ID.LSN, st.ID.Term, wal.RecKVOp, ops, st.Record.Payload, st.Record.PrefixHash)
		}
		if err == nil {
			h.oracle.observePersistedFloor(h.rt)
			_ = h.rt.WaitReadVisible(context.Background(), st.ID.LSN)
		}
		h.rt.SetReadCommitWaiter(nil)
		h.logf("primary Put(ReadCommitWaiter fail=%v) lsn=%d err=%v", failWaiter, st.ID.LSN, err)

	case 3:
		// Stage-only (uncommitted primary suffix to feed truncation / crash).
		st, err := h.eng.StageOnly(h.rt, useHook, ops...)
		if err != nil {
			h.logf("primary StageOnly err=%v", err)
			return
		}
		h.pendingOutcomes = append(h.pendingOutcomes, st.ID)
		h.oracle.recordAppend(st.ID.LSN, st.ID.Term, wal.RecKVOp, ops, st.Record.Payload, st.Record.PrefixHash)
		if h.rng.IntN(2) == 0 {
			_ = h.w.WaitDurable(st.Append)
		}
		h.logf("primary StageOnly lsn=%d", st.ID.LSN)
	}
}

func (h *shardFuzzHarness) becomeFollower() bool {
	if !h.ensureHealthyForNormalOps() {
		return false
	}
	if !h.rt.ReplicaOnly() || h.rt.Fenced() {
		if _, _, _, err := h.rt.Fence(); err != nil {
			return false
		}
		if err := h.rt.UnfenceFollower(h.rt.Term()); err != nil {
			return false
		}
	}
	h.rt.SetCommitTracking(true)
	h.commitTrk = true
	return true
}

func (h *shardFuzzHarness) stepFollowerStagedPipeline() {
	if !h.becomeFollower() {
		return
	}
	// Flush any prior staged records so WALState gives the exact tip.
	if err := h.w.Flush(); err != nil {
		return
	}
	term, durLSN, _, prevHash := h.rt.WALState()
	if term == 0 {
		term = max(h.rt.Term(), 1)
	}
	if h.rng.IntN(3) == 0 {
		term++
	}

	numBatches := 2 + h.rng.IntN(2) // 2 or 3 pipelined batches
	type stagedBatch struct {
		st      ReplicatedStage
		recs    []wal.Record
		opsList [][]mapOp
		lastLSN uint64
	}
	var batches []stagedBatch
	curLSN := durLSN
	curHash := prevHash

	for b := 0; b < numBatches; b++ {
		batchSize := 1 + h.rng.IntN(2)
		recs := make([]wal.Record, 0, batchSize)
		opsList := make([][]mapOp, 0, batchSize)
		for i := 0; i < batchSize; i++ {
			curLSN++
			ops := h.nextOps()
			payload := encodeMapOps(ops...)
			curHash = wal.NextPrefixHash(curHash, term, curLSN, wal.RecKVOp, payload)
			recs = append(recs, wal.Record{
				Type:       wal.RecKVOp,
				ShardID:    h.shardID,
				Term:       term,
				LSN:        curLSN,
				PrefixHash: curHash,
				Payload:    payload,
			})
			opsList = append(opsList, ops)
		}
		st, err := h.rt.StageReplicated(recs)
		if err != nil {
			if oe, ok := IsOverload(err); ok && oe.Reason == OverloadOverlayBudget {
				// Expected under tight budget: drain committed apply and stop batching.
				_ = h.rt.DrainApply(context.Background())
				break
			}
			h.logf("StageReplicated err=%v", err)
			break
		}
		for i, rec := range recs {
			h.oracle.recordAppend(rec.LSN, rec.Term, rec.Type, opsList[i], rec.Payload, rec.PrefixHash)
		}
		batches = append(batches, stagedBatch{st: st, recs: recs, opsList: opsList, lastLSN: curLSN})
	}
	if len(batches) == 0 {
		return
	}

	// Occasionally leave the last batch unsynced (will be flushed or crashed later).
	leaveLastUnsynced := h.rng.IntN(5) == 0
	waitCount := len(batches)
	if leaveLastUnsynced && waitCount > 1 {
		waitCount--
	}

	// WaitReplicatedDurable in reverse order so the highest batch coalesces fsyncs!
	for i := waitCount - 1; i >= 0; i-- {
		require.NoError(h.t, h.rt.WaitReplicatedDurable(batches[i].st))
	}

	// CompleteReplicatedWithCommit OUT OF ORDER (reverse / shuffled)!
	perm := h.rng.Perm(waitCount)
	for _, idx := range perm {
		commitLSN := batches[idx].lastLSN
		if h.rng.IntN(3) == 0 {
			commitLSN = 0 // leave some records uncommitted
		}
		err := h.rt.CompleteReplicatedWithCommit(batches[idx].st, commitLSN)
		require.NoError(h.t, err)
	}
	h.oracle.observePersistedFloor(h.rt)
	h.logf("follower StageReplicated pipeline batches=%d waited=%d leaveUnsynced=%v D=%d C=%d",
		len(batches), waitCount, leaveLastUnsynced, h.rt.DurableLSN(), h.rt.CommittedLSN())
}

func (h *shardFuzzHarness) stepFollowerAppendMixed() {
	if !h.becomeFollower() {
		return
	}
	if err := h.w.Flush(); err != nil {
		return
	}
	term, durLSN, _, prevHash := h.rt.WALState()
	if term == 0 {
		term = max(h.rt.Term(), 1)
	}

	choice := h.rng.IntN(4)
	switch choice {
	case 0:
		// Mixed [RecShardTruncate(anchor), Data...] truncating uncommitted suffix.
		minFloor := h.rt.minNonTruncatableLSN()
		if durLSN <= minFloor {
			// Also test illegal truncate below C if C > 0!
			if c := h.rt.CommittedLSN(); c > 0 {
				ops := h.nextOps()
				payload := encodeMapOps(ops...)
				hEvil := wal.NextPrefixHash(0, term+1, 1, wal.RecKVOp, payload)
				err := h.rt.AppendReplicated([]wal.Record{
					{Type: wal.RecShardTruncate, ShardID: h.shardID, Term: term + 1, LSN: 0, PrefixHash: 0},
					{Type: wal.RecKVOp, ShardID: h.shardID, Term: term + 1, LSN: 1, PrefixHash: hEvil, Payload: payload},
				})
				require.ErrorIs(h.t, err, wal.ErrTruncateBelowCommitted)
				h.logf("follower mixed illegal truncate below C=%d rejected cleanly", c)
			}
			return
		}
		anchor := minFloor
		if durLSN > minFloor+1 {
			anchor = minFloor + uint64(h.rng.IntN(int(durLSN-minFloor)))
		}
		anchorHash, ok := h.oracle.hashAt(anchor)
		if !ok {
			return
		}
		newTerm := term
		if h.rng.IntN(2) == 0 {
			newTerm++
		}
		ops := h.nextOps()
		payload := encodeMapOps(ops...)
		newLSN := anchor + 1
		newHash := wal.NextPrefixHash(anchorHash, newTerm, newLSN, wal.RecKVOp, payload)
		batch := []wal.Record{
			{Type: wal.RecShardTruncate, ShardID: h.shardID, Term: newTerm, LSN: anchor, PrefixHash: anchorHash},
			{Type: wal.RecKVOp, ShardID: h.shardID, Term: newTerm, LSN: newLSN, PrefixHash: newHash, Payload: payload},
		}
		err := h.rt.AppendReplicated(batch)
		if err != nil {
			if _, ok := IsOverload(err); ok {
				return
			}
			h.logf("mixed truncate+data err=%v", err)
			return
		}
		h.oracle.truncateAbove(anchor)
		h.oracle.recordAppend(newLSN, newTerm, wal.RecKVOp, ops, payload, newHash)
		h.logf("follower AppendReplicated mixed [Truncate(%d), Data(%d)] term=%d", anchor, newLSN, newTerm)

	case 1:
		// Mixed [RecShardReset(anchor), Data...].
		ckpt := h.rt.CheckpointLSN()
		if ckpt > 0 && h.rng.IntN(2) == 0 {
			// Negative control: reset below checkpoint MUST be rejected with ErrNeedsCatchup.
			ops := h.nextOps()
			payload := encodeMapOps(ops...)
			hNew := wal.NextPrefixHash(0, term+1, 1, wal.RecKVOp, payload)
			err := h.rt.AppendReplicated([]wal.Record{
				{Type: wal.RecShardReset, ShardID: h.shardID, Term: term + 1, LSN: 0, PrefixHash: 0},
				{Type: wal.RecKVOp, ShardID: h.shardID, Term: term + 1, LSN: 1, PrefixHash: hNew, Payload: payload},
			})
			require.ErrorIs(h.t, err, ErrNeedsCatchup)
			h.logf("follower mixed reset below ckpt=%d rejected with ErrNeedsCatchup", ckpt)
			return
		}
		// Valid reset to ckpt (or 0 when ckpt == 0) + fresh replacement data!
		resetLSN := ckpt
		resetHash, ok := h.oracle.hashAt(resetLSN)
		if !ok {
			return
		}
		if resetLSN > 0 && resetHash == 0 {
			return
		}
		resetKV := h.oracle.kvAt(h.t, resetLSN)
		newTerm := term + 1
		ops := h.nextOps()
		payload := encodeMapOps(ops...)
		newLSN := resetLSN + 1
		newHash := wal.NextPrefixHash(resetHash, newTerm, newLSN, wal.RecKVOp, payload)
		batch := []wal.Record{
			{Type: wal.RecShardReset, ShardID: h.shardID, Term: newTerm, LSN: resetLSN, PrefixHash: resetHash},
			{Type: wal.RecKVOp, ShardID: h.shardID, Term: newTerm, LSN: newLSN, PrefixHash: newHash, Payload: payload},
		}
		err := h.rt.AppendReplicated(batch)
		if err != nil {
			if _, ok := IsOverload(err); ok {
				return
			}
			h.logf("mixed reset+data err=%v", err)
			return
		}
		h.oracle.resetTo(newTerm, resetLSN, resetHash, resetKV)
		h.oracle.recordAppend(newLSN, newTerm, wal.RecKVOp, ops, payload, newHash)
		h.logf("follower AppendReplicated mixed [Reset(%d), Data(%d)] term=%d", resetLSN, newLSN, newTerm)

	case 2:
		// Mixed [RecTermBarrier, Data...].
		newTerm := term + 1
		tbLSN := durLSN + 1
		tbPayload := wal.EncodeTermBarrier(wal.TermBarrierPayload{
			Term:     newTerm,
			PrevTerm: term,
			PrevLSN:  durLSN,
		})
		h1 := wal.NextPrefixHash(prevHash, newTerm, tbLSN, wal.RecTermBarrier, tbPayload)
		ops := h.nextOps()
		dataPayload := encodeMapOps(ops...)
		dataLSN := tbLSN + 1
		h2 := wal.NextPrefixHash(h1, newTerm, dataLSN, wal.RecKVOp, dataPayload)
		batch := []wal.Record{
			{Type: wal.RecTermBarrier, ShardID: h.shardID, Term: newTerm, LSN: tbLSN, PrefixHash: h1, Payload: tbPayload},
			{Type: wal.RecKVOp, ShardID: h.shardID, Term: newTerm, LSN: dataLSN, PrefixHash: h2, Payload: dataPayload},
		}
		err := h.rt.AppendReplicated(batch)
		if err != nil {
			if _, ok := IsOverload(err); ok {
				return
			}
			return
		}
		h.oracle.recordAppend(tbLSN, newTerm, wal.RecTermBarrier, nil, tbPayload, h1)
		h.oracle.recordAppend(dataLSN, newTerm, wal.RecKVOp, ops, dataPayload, h2)
		h.logf("follower AppendReplicated [TermBarrier(%d), Data(%d)] term=%d", tbLSN, dataLSN, newTerm)

	case 3:
		// Plain data batch via AppendReplicated + AdvanceCommit.
		ops := h.nextOps()
		payload := encodeMapOps(ops...)
		newLSN := durLSN + 1
		newHash := wal.NextPrefixHash(prevHash, term, newLSN, wal.RecKVOp, payload)
		err := h.rt.AppendReplicated([]wal.Record{{
			Type:       wal.RecKVOp,
			ShardID:    h.shardID,
			Term:       term,
			LSN:        newLSN,
			PrefixHash: newHash,
			Payload:    payload,
		}})
		if err != nil {
			if _, ok := IsOverload(err); ok {
				return
			}
			return
		}
		h.oracle.recordAppend(newLSN, term, wal.RecKVOp, ops, payload, newHash)
		if h.rng.IntN(2) == 0 {
			h.rt.AdvanceCommit(newLSN)
		}
	}
}

func (h *shardFuzzHarness) stepCommitPersistApply() {
	if !h.ensureHealthyForNormalOps() {
		return
	}
	d := h.rt.DurableLSN()
	c := h.rt.CommittedLSN()
	switch h.rng.IntN(4) {
	case 0:
		if d > c {
			target := c + 1 + uint64(h.rng.IntN(int(d-c)))
			h.rt.AdvanceCommit(target)
			h.logf("AdvanceCommit(%d) -> C=%d", target, h.rt.CommittedLSN())
		}
	case 1:
		if c > 0 {
			_ = h.rt.PersistCommit(c)
			h.oracle.observePersistedFloor(h.rt)
			h.logf("PersistCommit(%d) -> P=%d", c, h.rt.PersistedCommittedLSN())
		}
	case 2:
		h.rt.NotifyPersistedCommit()
		h.oracle.observePersistedFloor(h.rt)
	case 3:
		if h.rng.IntN(2) == 0 {
			_, _, err := h.rt.StepApply(context.Background())
			if err != nil {
				h.logf("StepApply err=%v", err)
			}
		} else {
			err := h.rt.DrainApply(context.Background())
			if err != nil {
				h.logf("DrainApply err=%v", err)
			}
		}
		h.oracle.observePersistedFloor(h.rt)
	}
}

func (h *shardFuzzHarness) stepRoleFenceBarrier() {
	if !h.ensureHealthyForNormalOps() {
		return
	}
	switch h.rng.IntN(4) {
	case 0:
		_, _, _, err := h.rt.Fence()
		require.NoError(h.t, err)
		h.logf("Fence term=%d D=%d", h.rt.Term(), h.rt.DurableLSN())
	case 1:
		newTerm := h.rt.Term()
		if h.rng.IntN(2) == 0 {
			newTerm++
		}
		err := h.rt.Unfence(newTerm)
		if err == nil {
			h.logf("Unfence(primary) term=%d", h.rt.Term())
		}
	case 2:
		newTerm := h.rt.Term()
		if h.rng.IntN(2) == 0 {
			newTerm++
		}
		err := h.rt.UnfenceFollower(newTerm)
		if err == nil {
			h.logf("UnfenceFollower term=%d", h.rt.Term())
		}
	case 3:
		newTerm := h.rt.Term() + 1
		lsn, err := h.rt.AppendTermBarrier(newTerm)
		require.NoError(h.t, err)
		if lsn > 0 {
			_, _, _, ph := h.rt.WALState()
			h.oracle.recordAppend(lsn, newTerm, wal.RecTermBarrier, nil, nil, ph)
		}
		h.logf("AppendTermBarrier term=%d lsn=%d", newTerm, lsn)
	}
}

func (h *shardFuzzHarness) stepTruncateOrRebuild() {
	if !h.ensureHealthyForNormalOps() {
		return
	}
	if !h.rt.Fenced() && !h.rt.ReplicaOnly() {
		if _, _, _, err := h.rt.Fence(); err != nil {
			return
		}
	}
	if err := h.w.Flush(); err != nil {
		return
	}

	if h.rng.IntN(2) == 0 {
		// Truncate (same-term OR cross-term!).
		d := h.rt.DurableLSN()
		minFloor := h.rt.minNonTruncatableLSN()
		if d <= minFloor {
			return
		}
		anchor := minFloor
		if d > minFloor+1 {
			anchor = minFloor + uint64(h.rng.IntN(int(d-minFloor)))
		}
		anchorHash, ok := h.oracle.hashAt(anchor)
		if !ok {
			return
		}
		anchorTerm := h.rt.Term()
		if h.rng.IntN(2) == 0 {
			anchorTerm++ // cross-term truncate
		}
		err := h.rt.Truncate(anchorTerm, anchor, anchorHash)
		require.NoError(h.t, err)
		h.oracle.truncateAbove(anchor)
		h.logf("Truncate(term=%d anchor=%d) ok", anchorTerm, anchor)
	} else {
		// RebuildFromWAL (bounded rollback) OR RebuildFromWALAll.
		if h.rng.IntN(2) == 0 {
			floor := max(h.rt.PersistedCommittedLSN(), h.rt.CheckpointLSN(), h.eng.MaxPersistedLSN())
			d := h.rt.DurableLSN()
			if d < floor {
				return
			}
			target := floor
			if d > floor {
				target = floor + uint64(h.rng.IntN(int(d-floor+1)))
			}
			// Only pick target whose anchor exists in WAL (i.e. >= baseLSN).
			if target < h.oracle.baseLSN {
				target = h.oracle.baseLSN
			}
			err := h.rt.RebuildFromWAL(context.Background(), target, h.eng.rebuildReplayFn)
			if err != nil {
				h.logf("RebuildFromWAL(%d) err=%v", target, err)
				return
			}
			h.oracle.truncateAbove(target)
			h.oracle.observePersistedFloor(h.rt)
			h.logf("RebuildFromWAL(bounded target=%d) ok A=%d C=%d D=%d", target, h.rt.AppliedLSN(), h.rt.CommittedLSN(), h.rt.DurableLSN())
		} else {
			err := h.rt.RebuildFromWALAll(context.Background(), h.eng.rebuildReplayFn)
			if err != nil {
				h.logf("RebuildFromWALAll err=%v", err)
				return
			}
			h.oracle.observePersistedFloor(h.rt)
			h.logf("RebuildFromWALAll ok A=%d C=%d D=%d", h.rt.AppliedLSN(), h.rt.CommittedLSN(), h.rt.DurableLSN())
		}
	}
}

func (h *shardFuzzHarness) stepReclaimAndPin() {
	if !h.ensureHealthyForNormalOps() {
		return
	}
	switch h.rng.IntN(4) {
	case 0:
		// PinWAL or unpin.
		if len(h.activePins) > 0 && h.rng.IntN(2) == 0 {
			unpin := h.activePins[0]
			h.activePins = h.activePins[1:]
			unpin()
			h.logf("UnpinWAL remaining=%d minPin=%d", len(h.activePins), h.rt.MinActivePinLSN())
		} else if d := h.rt.DurableLSN(); d > 0 {
			pinLSN := uint64(1)
			if k := h.rt.CheckpointLSN(); k > 0 {
				pinLSN = k
			}
			unpin := h.rt.PinWAL(pinLSN)
			h.activePins = append(h.activePins, unpin)
			h.logf("PinWAL(%d) active=%d minPin=%d", pinLSN, len(h.activePins), h.rt.MinActivePinLSN())
		}

	case 1:
		// Normal ReclaimWAL (+ segment seal/reclaim).
		_ = h.rt.DrainApply(context.Background())
		err := h.rt.ReclaimWAL(context.Background())
		require.NoError(h.t, err)
		if h.coord != nil {
			_ = h.w.SealActiveSegment()
			_, _ = h.coord.Reclaim(0)
		} else {
			_ = h.w.SealActiveSegment()
			eff := h.rt.ReclaimFloor()
			if eff > 0 && h.rt.WALRegistered() {
				_, _ = h.w.Reclaim(func(sid uint32) uint64 {
					if sid == h.shardID {
						return eff
					}
					return ^uint64(0)
				}, 0)
			}
		}
		h.oracle.observePersistedFloor(h.rt)
		h.logf("ReclaimWAL K=%d F=%d R=%d", h.rt.CheckpointLSN(), h.rt.ReclaimFloor(), h.rt.ReplayStartLSN())

	case 2:
		// ReclaimWAL racing Fence() or AppendTermBarrier() inside Engine.Checkpoint!
		_ = h.rt.DrainApply(context.Background())
		raceBarrier := h.rng.IntN(2) == 0
		h.eng.mu.Lock()
		h.eng.onCheckpointHook = func() {
			if raceBarrier {
				newTerm := h.rt.Term() + 1
				if lsn, bErr := h.rt.AppendTermBarrier(newTerm); bErr == nil && lsn > 0 {
					_, _, _, ph := h.rt.WALState()
					h.oracle.recordAppend(lsn, newTerm, wal.RecTermBarrier, nil, nil, ph)
				}
			} else {
				_, _, _, _ = h.rt.Fence()
			}
		}
		h.eng.mu.Unlock()
		err := h.rt.ReclaimWAL(context.Background())
		require.NoError(h.t, err)
		h.oracle.observePersistedFloor(h.rt)
		h.logf("ReclaimWAL racing %s done K=%d F=%d", map[bool]string{true: "AppendTermBarrier", false: "Fence"}[raceBarrier], h.rt.CheckpointLSN(), h.rt.ReclaimFloor())

	case 3:
		// Checkpoint without floor publication (with occasional deferral).
		if h.rng.IntN(3) == 0 {
			h.eng.mu.Lock()
			h.eng.deferNextCkpts = 1
			h.eng.mu.Unlock()
		}
		_, err := h.rt.Checkpoint(context.Background(), h.rng.IntN(2) == 0)
		require.NoError(h.t, err)
		h.oracle.observePersistedFloor(h.rt)
	}
}

func (h *shardFuzzHarness) buildFreshSnapshot() oracleSnap {
	h.valSeq++
	base := max(h.rt.DurableLSN(), h.oracle.maxLSN, h.oracle.baseLSN)
	snapLSN := base + 1 + uint64(h.rng.IntN(5))
	snapTerm := max(h.rt.Term(), h.oracle.baseTerm) + 1
	kv := make(map[string]string, 3)
	for i := 0; i < 3; i++ {
		h.valSeq++
		k := h.keyPool[h.rng.IntN(len(h.keyPool))]
		kv[k] = fmt.Sprintf("snap_s%d_v%d", h.seed, h.valSeq)
	}
	payload := encodeMapOps(mapOp{Key: "snap_anchor", Val: fmt.Sprintf("%d", snapLSN)})
	hash := wal.NextPrefixHash(0xabcdef1234567890, snapTerm, snapLSN, wal.RecKVOp, payload)
	return oracleSnap{
		term:       snapTerm,
		lsn:        snapLSN,
		prefixHash: hash,
		kv:         kv,
	}
}

func (h *shardFuzzHarness) completeCatchupInstallClean() {
	h.t.Helper()
	if h.w != nil && h.w.Halted() {
		h.cleanRestart()
	}
	h.walFS.UnfreezeAndResetFaults()
	h.engFS.UnfreezeAndResetFaults()
	h.releaseAllPins()
	h.releaseAllPendingOutcomes()

	snap := h.buildFreshSnapshot()
	h.oracle.pendingSnap = &snap

	if !h.rt.Installing() {
		require.NoError(h.t, h.rt.WipeForInstall())
	}
	require.NoError(h.t, h.eng.StageSnapshotFiles(snap.lsn, snap.kv, true))
	require.NoError(h.t, h.rt.ResetFromSnapshot(context.Background(), snap.term, snap.lsn, snap.prefixHash))
	h.oracle.resetTo(snap.term, snap.lsn, snap.prefixHash, snap.kv)
	h.assertShardInvariants("catchup_install_clean")
}

// stepSnapshotInstallWithLiveFaults exercises WipeForInstall -> ResetFromSnapshot
// with injected transient errors at ALL 6 fault sites (WriteInstallMarker,
// WipeLocal, AppendShardReset, SetCheckpoint, PersistCommittedLSN,
// RemoveInstallMarker) followed by AbortSnapshotInstall or live retry WITHOUT
// crashing!
func (h *shardFuzzHarness) stepSnapshotInstallWithLiveFaults() {
	if h.w != nil && h.w.Halted() {
		h.cleanRestart()
	}
	h.releaseAllPins()
	h.releaseAllPendingOutcomes()

	faultSite := h.rng.IntN(7)
	snap := h.buildFreshSnapshot()
	h.oracle.pendingSnap = &snap

	switch faultSite {
	case 0:
		// Clean WipeForInstall -> ResetFromSnapshot.
		require.NoError(h.t, h.rt.WipeForInstall())
		h.assertShardInvariants("install_wiped")
		require.NoError(h.t, h.eng.StageSnapshotFiles(snap.lsn, snap.kv, true))
		require.NoError(h.t, h.rt.ResetFromSnapshot(context.Background(), snap.term, snap.lsn, snap.prefixHash))
		h.oracle.resetTo(snap.term, snap.lsn, snap.prefixHash, snap.kv)
		h.logf("install clean snapLSN=%d term=%d", snap.lsn, snap.term)

	case 1:
		// Fault at WriteInstallMarker (normal error OR ErrInstallMarkerIndeterminate) -> live retry!
		h.eng.mu.Lock()
		if h.rng.IntN(2) == 0 {
			h.eng.writeMarkerErr = syscall.EIO
		} else {
			h.eng.writeMarkerErr = fmt.Errorf("%w: syncdir timeout", ErrInstallMarkerIndeterminate)
		}
		h.eng.mu.Unlock()
		err := h.rt.WipeForInstall()
		require.Error(h.t, err)
		h.assertShardInvariants("install_fault_write_marker")
		// Live retry without crashing!
		require.NoError(h.t, h.rt.WipeForInstall())
		require.NoError(h.t, h.eng.StageSnapshotFiles(snap.lsn, snap.kv, true))
		require.NoError(h.t, h.rt.ResetFromSnapshot(context.Background(), snap.term, snap.lsn, snap.prefixHash))
		h.oracle.resetTo(snap.term, snap.lsn, snap.prefixHash, snap.kv)
		h.logf("install fault WriteInstallMarker + live retry ok snapLSN=%d", snap.lsn)

	case 2:
		// Fault at WipeLocal -> live retry OR AbortSnapshotInstall without crashing!
		h.eng.mu.Lock()
		h.eng.wipeLocalErr = errMapTransient
		h.eng.mu.Unlock()
		err := h.rt.WipeForInstall()
		require.Error(h.t, err)
		require.False(h.t, h.rt.Installing())
		require.True(h.t, h.rt.NeedsCatchup())
		h.assertShardInvariants("install_fault_wipe_local")
		if h.rng.IntN(2) == 0 {
			require.NoError(h.t, h.rt.AbortSnapshotInstall())
			h.assertShardInvariants("install_fault_wipe_local_abort")
		}
		// Live retry without crashing!
		require.NoError(h.t, h.rt.WipeForInstall())
		require.NoError(h.t, h.eng.StageSnapshotFiles(snap.lsn, snap.kv, true))
		require.NoError(h.t, h.rt.ResetFromSnapshot(context.Background(), snap.term, snap.lsn, snap.prefixHash))
		h.oracle.resetTo(snap.term, snap.lsn, snap.prefixHash, snap.kv)
		h.logf("install fault WipeLocal + live retry ok snapLSN=%d", snap.lsn)

	case 3:
		// Fault at AppendShardReset (either missing PrefixHash live-retryable OR WAL segment write EIO).
		require.NoError(h.t, h.rt.WipeForInstall())
		require.NoError(h.t, h.eng.StageSnapshotFiles(snap.lsn, snap.kv, true))
		if h.rng.IntN(2) == 0 {
			// Live non-WAL-halting error (missing prefixHash) -> live retry!
			err := h.rt.ResetFromSnapshot(context.Background(), snap.term, snap.lsn, 0)
			require.ErrorIs(h.t, err, wal.ErrPrefixHashMismatch)
			h.assertShardInvariants("install_fault_append_reset_hash")
			require.NoError(h.t, h.rt.ResetFromSnapshot(context.Background(), snap.term, snap.lsn, snap.prefixHash))
			h.oracle.resetTo(snap.term, snap.lsn, snap.prefixHash, snap.kv)
			h.logf("install fault AppendShardReset(hash) + live retry ok")
		} else {
			// WAL segment write EIO during AppendShardReset -> rollback -> AbortSnapshotInstall -> WAL reopen.
			h.walFS.mu.Lock()
			h.walFS.failNextSegWrites = 1
			h.walFS.mu.Unlock()
			err := h.rt.ResetFromSnapshot(context.Background(), snap.term, snap.lsn, snap.prefixHash)
			require.Error(h.t, err)
			h.assertShardInvariants("install_fault_append_reset_eio")
			require.NoError(h.t, h.rt.AbortSnapshotInstall())
			h.assertShardInvariants("install_fault_append_reset_abort")
			h.walFS.UnfreezeAndResetFaults()
			h.cleanRestart()
			h.completeCatchupInstallClean()
			h.logf("install fault AppendShardReset(EIO) + abort + restart ok")
		}

	case 4:
		// Fault at SetCheckpoint (standalone WAL) or PersistCommittedLSN (coord WAL).
		require.NoError(h.t, h.rt.WipeForInstall())
		require.NoError(h.t, h.eng.StageSnapshotFiles(snap.lsn, snap.kv, true))
		h.walFS.mu.Lock()
		h.walFS.skipCkptOpens = 0
		h.walFS.failNextCkptOpens = 1
		h.walFS.mu.Unlock()
		err := h.rt.ResetFromSnapshot(context.Background(), snap.term, snap.lsn, snap.prefixHash)
		h.walFS.UnfreezeAndResetFaults()
		if err != nil {
			h.assertShardInvariants("install_fault_set_ckpt")
			require.NoError(h.t, h.rt.AbortSnapshotInstall())
			h.assertShardInvariants("install_fault_set_ckpt_abort")
			h.cleanRestart()
			h.completeCatchupInstallClean()
			h.logf("install fault SetCheckpoint + abort + restart ok")
		} else {
			h.oracle.resetTo(snap.term, snap.lsn, snap.prefixHash, snap.kv)
		}

	case 5:
		// Fault at PersistCommittedLSN (skip SetCheckpoint's wal.ckpt.tmp write when coord==nil).
		require.NoError(h.t, h.rt.WipeForInstall())
		require.NoError(h.t, h.eng.StageSnapshotFiles(snap.lsn, snap.kv, true))
		h.walFS.mu.Lock()
		if h.coord == nil {
			// 1st wal.ckpt.tmp is SetCheckpoint (or AppendShardReset clamp), fail the next one (PersistCommittedLSN).
			h.walFS.skipCkptOpens = 1
		} else {
			h.walFS.skipCkptOpens = 0
		}
		h.walFS.failNextCkptOpens = 1
		h.walFS.mu.Unlock()
		err := h.rt.ResetFromSnapshot(context.Background(), snap.term, snap.lsn, snap.prefixHash)
		h.walFS.UnfreezeAndResetFaults()
		if err != nil {
			h.assertShardInvariants("install_fault_persist_commit")
			require.NoError(h.t, h.rt.AbortSnapshotInstall())
			h.assertShardInvariants("install_fault_persist_commit_abort")
			h.cleanRestart()
			h.completeCatchupInstallClean()
			h.logf("install fault PersistCommittedLSN + abort + restart ok")
		} else {
			h.oracle.resetTo(snap.term, snap.lsn, snap.prefixHash, snap.kv)
		}

	case 6:
		// Fault at RemoveInstallMarker (post-unlink SyncDir EIO -> ErrInstallMarkerIndeterminate),
		// exercising BOTH rewrite-succeeds and rewrite-fails branches, followed by AbortSnapshotInstall
		// or live retry WITHOUT crashing!
		require.NoError(h.t, h.rt.WipeForInstall())
		require.NoError(h.t, h.eng.StageSnapshotFiles(snap.lsn, snap.kv, true))
		rewriteFails := h.rng.IntN(2) == 0
		h.engFS.mu.Lock()
		h.engFS.failNextSyncDir = 1
		if rewriteFails {
			h.engFS.failNextMarkerWrites = 1
		}
		h.engFS.mu.Unlock()
		err := h.rt.ResetFromSnapshot(context.Background(), snap.term, snap.lsn, snap.prefixHash)
		h.engFS.UnfreezeAndResetFaults()
		if err != nil {
			h.assertShardInvariants("install_fault_remove_marker")
			if h.rng.IntN(2) == 0 {
				// AbortSnapshotInstall then re-install live without crashing!
				require.NoError(h.t, h.rt.AbortSnapshotInstall())
				h.assertShardInvariants("install_fault_remove_marker_abort")
				require.NoError(h.t, h.rt.WipeForInstall())
			}
			// Live retry ResetFromSnapshot without crashing!
			require.NoError(h.t, h.eng.StageSnapshotFiles(snap.lsn, snap.kv, true))
			require.NoError(h.t, h.rt.ResetFromSnapshot(context.Background(), snap.term, snap.lsn, snap.prefixHash))
			h.oracle.resetTo(snap.term, snap.lsn, snap.prefixHash, snap.kv)
			h.logf("install fault RemoveInstallMarker(rewriteFails=%v) + live retry ok", rewriteFails)
		} else {
			h.oracle.resetTo(snap.term, snap.lsn, snap.prefixHash, snap.kv)
		}
	}
}

// crashAndReopen simulates an abrupt power loss (PowerLossDropAll or
// PowerLossReorderSubset) and reopens WAL + Runtime cleanly, optionally
// injecting a SECOND crash mid-OpenRuntime recovery!
func (h *shardFuzzHarness) crashAndReopen(mode sim.PowerLossMode, doubleCrash bool, fromInstallCrash bool) {
	h.t.Helper()
	term := h.rt.Term()
	reopenCommitTrk := h.rng.IntN(2) == 0 || h.commitTrk

	if h.rt != nil && !h.rt.Closed() {
		h.rt.AbandonWALAfterCrash()
	}
	h.walSimFS.Crash(mode)
	h.engSimFS.Crash(mode)
	h.walFS.UnfreezeAndResetFaults()
	h.engFS.UnfreezeAndResetFaults()

	if doubleCrash {
		// Mid-recovery crash #2 during OpenRuntime!
		recoverPoints := []string{
			"shard.recover.start",
			"shard.recover.before_coverage",
			"shard.recover.before_replay",
		}
		targetPoint := recoverPoints[h.rng.IntN(len(recoverPoints))]
		var hit atomic.Bool
		sim.SetPointHook(func(point string) {
			if point == targetPoint && hit.CompareAndSwap(false, true) {
				h.walFS.Freeze()
				h.engFS.Freeze()
			}
		})
		wTmp, wErr := wal.Open(h.walFS,
			wal.WithClock(h.clk),
			wal.WithPerShardLSN(true),
			wal.WithSegmentBytes(2048),
		)
		if wErr == nil {
			var cTmp *wal.NodeWALCoordinator
			if h.useCoord {
				cTmp = wal.NewNodeWALCoordinator(wTmp, h.clk)
			}
			engTmp := newFuzzListEngine(fuzzListEngineConfig{
				FS:          h.engFS,
				Mode:        h.mode,
				MaxBytes:    h.maxStagingBytes,
				ArenaMaxOps: h.arenaMaxOps,
			})
			rtTmp, rErr := OpenRuntime(context.Background(), RuntimeConfig{
				ShardID:                   h.shardID,
				RecordType:                wal.RecKVOp,
				VisibilityMode:            h.mode,
				ApplyNeedsPersistedCommit: h.applyNeedsPersistedCommit,
				ApplyMode:                 ApplyModeManual,
				CommitTracking:            reopenCommitTrk,
				Engine:                    engTmp,
				WAL:                       wTmp,
				WALCoord:                  cTmp,
				Clock:                     h.clk,
				DirtySet:                  h.dirtySet,
				Term:                      term,
			})
			sim.SetPointHook(nil)
			if rErr == nil && rtTmp != nil {
				rtTmp.AbandonWALAfterCrash()
			}
		} else {
			sim.SetPointHook(nil)
		}
		// Second power loss (alternate mode)!
		mode2 := sim.PowerLossDropAll
		if mode == sim.PowerLossDropAll {
			mode2 = sim.PowerLossReorderSubset
		}
		h.walSimFS.Crash(mode2)
		h.engSimFS.Crash(mode2)
		h.walFS.UnfreezeAndResetFaults()
		h.engFS.UnfreezeAndResetFaults()
		h.logf("double crash during OpenRuntime point=%s hit=%v", targetPoint, hit.Load())
	}

	h.openRuntime(reopenCommitTrk, term)
	h.reconcileOracleAfterReopen(reopenCommitTrk, fromInstallCrash)
	h.assertShardInvariants("after_crash_reopen")
}

func (h *shardFuzzHarness) stepCrashOrDoubleCrash() {
	mode := h.nextPowerLossMode()
	doubleCrash := h.rng.IntN(2) == 0
	scenario := h.rng.IntN(5)

	switch scenario {
	case 0:
		// Crash after unsynced stage (primary or follower).
		if h.ensureHealthyForNormalOps() {
			if !h.rt.Fenced() && !h.rt.ReplicaOnly() {
				ops := h.nextOps()
				if st, err := h.eng.StageOnly(h.rt, true, ops...); err == nil {
					h.pendingOutcomes = append(h.pendingOutcomes, st.ID)
					h.oracle.recordAppend(st.ID.LSN, st.ID.Term, wal.RecKVOp, ops, st.Record.Payload, st.Record.PrefixHash)
				}
			}
		}
		h.crashAndReopen(mode, doubleCrash, false)
		h.logf("crash(unsynced mode=%d double=%v) D=%d C=%d A=%d K=%d", mode, doubleCrash, h.rt.DurableLSN(), h.rt.CommittedLSN(), h.rt.AppliedLSN(), h.rt.CheckpointLSN())

	case 1:
		// Crash mid-WipeForInstall!
		if h.w != nil && h.w.Halted() {
			h.cleanRestart()
		}
		points := []string{"shard.install.before_marker", "shard.install.wiped"}
		target := points[h.rng.IntN(len(points))]
		var hit atomic.Bool
		sim.SetPointHook(func(point string) {
			if point == target && hit.CompareAndSwap(false, true) {
				h.walFS.Freeze()
				h.engFS.Freeze()
			}
		})
		_ = h.rt.WipeForInstall()
		sim.SetPointHook(nil)
		h.crashAndReopen(mode, doubleCrash, true)
		h.logf("crash(mid-WipeForInstall point=%s hit=%v) needsCatchup=%v", target, hit.Load(), h.rt.NeedsCatchup())

	case 2:
		// Crash mid-ResetFromSnapshot!
		if h.w != nil && h.w.Halted() {
			h.cleanRestart()
		}
		h.releaseAllPins()
		h.releaseAllPendingOutcomes()
		snap := h.buildFreshSnapshot()
		h.oracle.pendingSnap = &snap
		if !h.rt.Installing() {
			if err := h.rt.WipeForInstall(); err != nil {
				return
			}
		}
		if err := h.eng.StageSnapshotFiles(snap.lsn, snap.kv, true); err != nil {
			return
		}
		points := []string{
			"shard.install.before_wal_reset",
			"shard.install.before_coord_reset",
			"shard.install.before_remove_marker",
			"shard.install.before_watermarks",
			"shard.install.before_complete",
		}
		target := points[h.rng.IntN(len(points))]
		var hit atomic.Bool
		sim.SetPointHook(func(point string) {
			if point == target && hit.CompareAndSwap(false, true) {
				h.walFS.Freeze()
				h.engFS.Freeze()
			}
		})
		_ = h.rt.ResetFromSnapshot(context.Background(), snap.term, snap.lsn, snap.prefixHash)
		sim.SetPointHook(nil)
		h.crashAndReopen(mode, doubleCrash, true)
		h.logf("crash(mid-ResetFromSnapshot point=%s hit=%v) needsCatchup=%v K=%d D=%d",
			target, hit.Load(), h.rt.NeedsCatchup(), h.rt.CheckpointLSN(), h.rt.DurableLSN())

	case 3:
		// Crash mid-ReclaimWAL!
		if !h.ensureHealthyForNormalOps() {
			return
		}
		_ = h.rt.DrainApply(context.Background())
		points := []string{
			"shard.reclaim.before_checkpoint",
			"shard.reclaim.after_checkpoint",
			"shard.reclaim.before_publish_floor",
		}
		target := points[h.rng.IntN(len(points))]
		var hit atomic.Bool
		sim.SetPointHook(func(point string) {
			if point == target && hit.CompareAndSwap(false, true) {
				h.walFS.Freeze()
				h.engFS.Freeze()
			}
		})
		_ = h.rt.ReclaimWAL(context.Background())
		sim.SetPointHook(nil)
		h.crashAndReopen(mode, doubleCrash, false)
		h.logf("crash(mid-ReclaimWAL point=%s hit=%v) K=%d F=%d", target, hit.Load(), h.rt.CheckpointLSN(), h.rt.ReclaimFloor())

	case 4:
		// Explicit double crash right after normal work.
		h.crashAndReopen(mode, true, false)
		h.logf("crash(double mode=%d) D=%d C=%d A=%d K=%d", mode, h.rt.DurableLSN(), h.rt.CommittedLSN(), h.rt.AppliedLSN(), h.rt.CheckpointLSN())
	}
}

// endOfSeedDrainAndVerify executes the post-drain resource-return gate:
// drains all staged/committed work, checkpoints + reclaims WAL, releases all
// WAL pins, asserts zero leaked waiters/pins/staging bytes/outcomes, exact KV
// equivalence, and clean Close().
func (h *shardFuzzHarness) endOfSeedDrainAndVerify() {
	h.t.Helper()
	h.ensureHealthyForNormalOps()
	h.releaseAllPins()
	h.releaseAllPendingOutcomes()

	if h.rt.Fenced() {
		require.NoError(h.t, h.rt.Unfence(h.rt.Term()))
	}
	require.NoError(h.t, h.w.Flush())

	d := h.rt.DurableLSN()
	if d > h.rt.CommittedLSN() {
		h.rt.AdvanceCommit(d)
	}
	if d > 0 {
		require.NoError(h.t, h.rt.PersistCommit(d))
	}
	require.NoError(h.t, h.rt.DrainApply(context.Background()))
	h.waitBackgroundApplyQuiesced()

	h.eng.mu.Lock()
	h.eng.deferNextCkpts = 0
	h.eng.ckptErr = nil
	h.eng.spillErr = nil
	h.eng.onCheckpointHook = nil
	h.eng.mu.Unlock()

	require.NoError(h.t, h.rt.ReclaimWAL(context.Background()))
	if h.coord != nil {
		_ = h.w.SealActiveSegment()
		_, err := h.coord.Reclaim(0)
		require.NoError(h.t, err)
	} else {
		_ = h.w.SealActiveSegment()
		if eff := h.rt.ReclaimFloor(); eff > 0 && h.rt.WALRegistered() {
			_, err := h.w.Reclaim(func(sid uint32) uint64 {
				if sid == h.shardID {
					return eff
				}
				return ^uint64(0)
			}, 0)
			require.NoError(h.t, err)
		}
	}
	h.oracle.observePersistedFloor(h.rt)
	h.assertShardInvariants("post_drain")

	// Strict post-drain resource-return assertions.
	wm := h.rt.Watermarks()
	require.Equal(h.t, wm.D, wm.C, "[seed=%d] post-drain C != D", h.seed)
	require.Equal(h.t, wm.D, wm.A, "[seed=%d] post-drain A != D", h.seed)
	require.Equal(h.t, wm.D, wm.K, "[seed=%d] post-drain K != D", h.seed)
	require.Equal(h.t, uint64(0), h.rt.MinActivePinLSN(), "[seed=%d] leaked WAL pin after drain", h.seed)
	require.Equal(h.t, 0, h.eng.staging.Len(), "[seed=%d] leaked staged entries after drain", h.seed)
	require.Equal(h.t, int64(0), h.eng.staging.Bytes(), "[seed=%d] leaked staged bytes after drain", h.seed)
	require.Equal(h.t, 0, h.eng.staging.OutcomeCount(), "[seed=%d] leaked primary outcomes after drain", h.seed)
	require.False(h.t, h.rt.hasCommitWaiters(), "[seed=%d] leaked commit waiters after drain", h.seed)
	require.False(h.t, h.rt.hasApplyWaiters(), "[seed=%d] leaked apply waiters after drain", h.seed)

	// Drain DirtySet cleanly and close runtime/WAL.
	_ = h.dirtySet.TakeDirty(nil)
	h.closeAllClean()
	require.Equal(h.t, 0, h.dirtySet.Len(), "[seed=%d] DirtySet non-empty after Close", h.seed)
}

func envIntOrDefault(key string, def int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 {
		return def
	}
	return v
}

// TestShardCrashAndFaultFuzzer runs an always-on deterministic seed battery
// (default 16 seeds x 100 steps, configurable via SHARD_FUZZ_SEEDS,
// SHARD_FUZZ_STEPS, SHARD_FUZZ_TRACE=1) exercising primary writes, follower
// staged pipelines, mixed control batches, fencing/barriers/truncation/rebuild,
// ReclaimWAL+PinWAL, snapshot install live non-crash faults, and abrupt power
// loss + double crashes during recovery with per-step invariant checking.
func TestShardCrashAndFaultFuzzer(t *testing.T) {
	defer sim.SetPointHook(nil)

	numSeeds := envIntOrDefault("SHARD_FUZZ_SEEDS", 16)
	numSteps := envIntOrDefault("SHARD_FUZZ_STEPS", 100)
	trace := os.Getenv("SHARD_FUZZ_TRACE") == "1"

	for seed := int64(1); seed <= int64(numSeeds); seed++ {
		seed := seed
		t.Run(fmt.Sprintf("seed_%02d", seed), func(t *testing.T) {
			defer sim.SetPointHook(nil)
			h := newShardFuzzHarness(t, seed, trace)

			for step := 0; step < numSteps; step++ {
				h.step = step
				roll := h.rng.IntN(100)
				switch {
				case roll < 22:
					h.stepPrimaryWrite()
				case roll < 38:
					h.stepFollowerStagedPipeline()
				case roll < 50:
					h.stepFollowerAppendMixed()
				case roll < 64:
					h.stepCommitPersistApply()
				case roll < 74:
					h.stepRoleFenceBarrier()
				case roll < 82:
					h.stepTruncateOrRebuild()
				case roll < 90:
					h.stepReclaimAndPin()
				case roll < 95:
					h.stepSnapshotInstallWithLiveFaults()
				default:
					h.stepCrashOrDoubleCrash()
				}
				h.assertShardInvariants(fmt.Sprintf("step_%d", step))
			}

			h.endOfSeedDrainAndVerify()
		})
	}
}

// ============================================================================
// TestShardConcurrentPipelineFenceInstallRace (Below-TLA+ -race / lockrank /
// invariants concurrent stress test across 9 goroutines on ONE live Runtime)
// ============================================================================

func TestShardConcurrentPipelineFenceInstallRace(t *testing.T) {
	const shardID uint32 = 8801

	clk := sim.NewSimClock(time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC))
	walSimFS := sim.NewSimFS(sim.NewRand(8801))
	engSimFS := sim.NewSimFS(sim.NewRand(8802))
	walFS := newFuzzFaultFS(walSimFS)
	engFS := newFuzzFaultFS(engSimFS)

	w, err := wal.Open(walFS,
		wal.WithClock(clk),
		wal.WithPerShardLSN(true),
		wal.WithSegmentBytes(4096),
	)
	require.NoError(t, err)
	defer func() { _ = w.Close() }()

	coord := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = coord.Close() }()

	dirtySet := NewDirtySet()
	eng := newFuzzListEngine(fuzzListEngineConfig{
		FS:          engFS,
		Mode:        VisibilityApplied,
		MaxBytes:    64 * 1024,
		ArenaMaxOps: 8,
	})

	rt, err := OpenRuntime(context.Background(), RuntimeConfig{
		ShardID:                   shardID,
		RecordType:                wal.RecKVOp,
		VisibilityMode:            VisibilityApplied,
		ApplyNeedsPersistedCommit: false,
		ApplyMode:                 ApplyModeBackground,
		LocalCommitPolicy:         LocalCommitPersist,
		CommitTracking:            false,
		Engine:                    eng,
		WAL:                       w,
		WALCoord:                  coord,
		Clock:                     clk,
		DirtySet:                  dirtySet,
		Term:                      1,
		ApplierMinBackoff:         time.Millisecond,
		ApplierMaxBackoff:         5 * time.Millisecond,
	})
	require.NoError(t, err)

	// Install a non-blocking ReadCommitWaiter that advances commit up to lsn.
	rt.SetReadCommitWaiter(ReadCommitWaiterFunc(func(_ context.Context, lsn uint64) error {
		rt.AdvanceCommit(lsn)
		return nil
	}))

	ctx, cancel := context.WithTimeout(context.Background(), 350*time.Millisecond)
	defer cancel()

	var (
		wg         sync.WaitGroup
		writeSeq   atomic.Uint64
		invErrMu   sync.Mutex
		invErr     error
		followerMu sync.Mutex // coordinates follower sequence generation ONLY (never held across WaitDurable/Complete)
	)
	recordInvErr := func(e error) {
		if e == nil {
			return
		}
		invErrMu.Lock()
		if invErr == nil {
			invErr = e
		}
		invErrMu.Unlock()
	}

	// Goroutines 1 & 2: Primary writers (Stage / StageWithHook + Finish + WaitReadVisible + WithEngine).
	for g := 0; g < 2; g++ {
		gid := g
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				seq := writeSeq.Add(1)
				op := mapOp{
					Key: fmt.Sprintf("pk%d", seq%16),
					Val: fmt.Sprintf("g%d_v%d", gid, seq),
				}
				wctx, wcancel := context.WithTimeout(ctx, 15*time.Millisecond)
				st, err := eng.PutWithHook(wctx, rt, seq%2 == 0, op)
				wcancel()
				if err == nil && st.ID.Valid() {
					rctx, rcancel := context.WithTimeout(ctx, 5*time.Millisecond)
					_ = rt.WaitReadVisible(rctx, st.ID.LSN)
					rcancel()
				}
				_ = rt.WithEngine(func(_ Engine) error {
					_ = eng.staging.Bytes()
					return nil
				})
			}
		}()
	}

	// Goroutines 3 & 4: Follower replicators (StageReplicated -> WaitReplicatedDurable ->
	// out-of-order CompleteReplicatedWithCommit + AppendReplicated).
	for g := 0; g < 2; g++ {
		gid := g
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				if !rt.ReplicaOnly() || rt.Fenced() || rt.Installing() || rt.NeedsCatchup() {
					time.Sleep(time.Millisecond)
					continue
				}
				if gid == 0 {
					// Pipelined StageReplicated -> off-lock WaitReplicatedDurable -> reverse CompleteReplicatedWithCommit.
					followerMu.Lock()
					term, _, stagedLSN, prevHash := rt.WALState()
					if term == 0 {
						term = max(rt.Term(), 1)
					}
					seq1 := writeSeq.Add(1)
					p1 := encodeMapOps(mapOp{Key: fmt.Sprintf("fk%d", seq1%16), Val: fmt.Sprintf("fv%d", seq1)})
					lsn1 := stagedLSN + 1
					h1 := wal.NextPrefixHash(prevHash, term, lsn1, wal.RecKVOp, p1)
					b1 := []wal.Record{{Type: wal.RecKVOp, ShardID: shardID, Term: term, LSN: lsn1, PrefixHash: h1, Payload: p1}}

					seq2 := writeSeq.Add(1)
					p2 := encodeMapOps(mapOp{Key: fmt.Sprintf("fk%d", seq2%16), Val: fmt.Sprintf("fv%d", seq2)})
					lsn2 := lsn1 + 1
					h2 := wal.NextPrefixHash(h1, term, lsn2, wal.RecKVOp, p2)
					b2 := []wal.Record{{Type: wal.RecKVOp, ShardID: shardID, Term: term, LSN: lsn2, PrefixHash: h2, Payload: p2}}

					st1, err1 := rt.StageReplicated(b1)
					var st2 ReplicatedStage
					var err2 error
					if err1 == nil {
						st2, err2 = rt.StageReplicated(b2)
					}
					followerMu.Unlock()

					if err1 == nil {
						if err2 == nil {
							// Wait and complete OUT OF ORDER!
							if wErr := rt.WaitReplicatedDurable(st2); wErr == nil {
								_ = rt.CompleteReplicatedWithCommit(st2, lsn2)
							}
						}
						if wErr := rt.WaitReplicatedDurable(st1); wErr == nil {
							_ = rt.CompleteReplicatedWithCommit(st1, lsn1)
						}
					}
				} else {
					// Direct AppendReplicated.
					followerMu.Lock()
					term, durLSN, _, prevHash := rt.WALState()
					if term == 0 {
						term = max(rt.Term(), 1)
					}
					seq := writeSeq.Add(1)
					p := encodeMapOps(mapOp{Key: fmt.Sprintf("ak%d", seq%16), Val: fmt.Sprintf("av%d", seq)})
					lsn := durLSN + 1
					h := wal.NextPrefixHash(prevHash, term, lsn, wal.RecKVOp, p)
					_ = rt.AppendReplicated([]wal.Record{{
						Type:       wal.RecKVOp,
						ShardID:    shardID,
						Term:       term,
						LSN:        lsn,
						PrefixHash: h,
						Payload:    p,
					}})
					followerMu.Unlock()
				}
			}
		}()
	}

	// Goroutine 5: Commit & Persist driver (AdvanceCommit + NotifyPersistedCommit + PersistCommit).
	wg.Add(1)
	go func() {
		defer wg.Done()
		for ctx.Err() == nil {
			d := rt.DurableLSN()
			if d > 0 {
				rt.AdvanceCommit(d)
				_ = rt.PersistCommit(d)
			}
			rt.NotifyPersistedCommit()
			rt.SyncDurableCommitToWAL()
			_ = rt.HasUnpersistedCommit()
			time.Sleep(time.Millisecond)
		}
	}()

	// Goroutine 6: Fence / Unfence / UnfenceFollower / AppendTermBarrier / Truncate driver.
	wg.Add(1)
	go func() {
		defer wg.Done()
		rng := rand.New(rand.NewPCG(8806, 1))
		for ctx.Err() == nil {
			switch rng.IntN(5) {
			case 0:
				_, _, _, _ = rt.Fence()
			case 1:
				_ = rt.Unfence(rt.Term() + 1)
			case 2:
				_ = rt.UnfenceFollower(rt.Term() + 1)
			case 3:
				_, _ = rt.AppendTermBarrier(rt.Term() + 1)
			case 4:
				_, _, _, _ = rt.Fence()
				term, durLSN, _, ph := rt.WALState()
				if durLSN > 0 {
					_ = rt.Truncate(term, durLSN, ph)
				}
			}
			time.Sleep(3 * time.Millisecond)
		}
	}()

	// Goroutine 7: ReclaimWAL + Checkpoint + PinWAL / UnpinWAL driver.
	wg.Add(1)
	go func() {
		defer wg.Done()
		rng := rand.New(rand.NewPCG(8807, 2))
		for ctx.Err() == nil {
			pinLSN := max(rt.CheckpointLSN(), uint64(1))
			unpin := rt.PinWAL(pinLSN)
			rctx, rcancel := context.WithTimeout(ctx, 20*time.Millisecond)
			if rng.IntN(2) == 0 {
				_ = rt.ReclaimWAL(rctx)
			} else {
				_, _ = rt.Checkpoint(rctx, true)
			}
			rcancel()
			unpin()
			time.Sleep(2 * time.Millisecond)
		}
	}()

	// Goroutine 8: DirtySet concurrent MarkDirty / TakeDirty / Remove (fast + overflow).
	wg.Add(1)
	go func() {
		defer wg.Done()
		rng := rand.New(rand.NewPCG(8808, 3))
		var scratch []uint32
		for ctx.Err() == nil {
			id := uint32(rng.IntN(256))
			if rng.IntN(3) == 0 {
				id += dirtyFastLimit // exercise overflow stripes too
			}
			dirtySet.MarkDirty(id)
			dirtySet.MarkDirty(shardID)
			if rng.IntN(4) == 0 {
				scratch = dirtySet.TakeDirty(scratch[:0])
			}
			if rng.IntN(5) == 0 {
				dirtySet.Remove(id)
			}
			_ = dirtySet.Len()
		}
	}()

	// Goroutine 9: Periodic WipeForInstall -> ResetFromSnapshot / AbortSnapshotInstall +
	// continuous watermark invariant monitor.
	wg.Add(1)
	go func() {
		defer wg.Done()
		installCount := 0
		for ctx.Err() == nil {
			// Sample untorn Watermarks under stable resetGen/stageGen.
			rg1 := rt.ResetGen()
			sg1 := rt.StageGen()
			wm := rt.Watermarks()
			rg2 := rt.ResetGen()
			sg2 := rt.StageGen()
			if rg1 == rg2 && sg1 == sg2 && !rt.Installing() && !rt.Wiping() && !rt.NeedsCatchup() {
				if err := wm.CheckLSNOrder(); err != nil {
					// Confirm once more under a fresh stable snapshot to rule out atomic read skew.
					rg3 := rt.ResetGen()
					sg3 := rt.StageGen()
					wm2 := rt.Watermarks()
					if rg3 == rt.ResetGen() && sg3 == rt.StageGen() && !rt.Installing() && !rt.Wiping() && !rt.NeedsCatchup() {
						if err2 := wm2.CheckLSNOrder(); err2 != nil {
							recordInvErr(fmt.Errorf("concurrent CheckLSNOrder violated: %w", err2))
						}
					}
				}
			}
			if eng.staging.Bytes() < 0 {
				recordInvErr(fmt.Errorf("negative ListStaging.Bytes(): %d", eng.staging.Bytes()))
			}

			// Periodically drive a live WipeForInstall -> ResetFromSnapshot (or Abort + re-install).
			installCount++
			if installCount%40 == 0 && ctx.Err() == nil {
				if wErr := rt.WipeForInstall(); wErr == nil {
					snapLSN := max(rt.DurableLSN(), writeSeq.Load()) + 100
					snapTerm := rt.Term() + 2
					snapKV := map[string]string{"snap": fmt.Sprintf("v%d", installCount)}
					snapPayload := encodeMapOps(mapOp{Key: "snap", Val: fmt.Sprintf("v%d", installCount)})
					snapHash := wal.NextPrefixHash(0x12345678, snapTerm, snapLSN, wal.RecKVOp, snapPayload)
					if installCount%80 == 0 {
						_ = rt.AbortSnapshotInstall()
						if wErr2 := rt.WipeForInstall(); wErr2 == nil {
							if sErr := eng.StageSnapshotFiles(snapLSN, snapKV, true); sErr == nil {
								_ = rt.ResetFromSnapshot(ctx, snapTerm, snapLSN, snapHash)
							}
						}
					} else if sErr := eng.StageSnapshotFiles(snapLSN, snapKV, true); sErr == nil {
						_ = rt.ResetFromSnapshot(ctx, snapTerm, snapLSN, snapHash)
					}
					_ = rt.Unfence(rt.Term())
				}
			}
			time.Sleep(time.Millisecond)
		}
	}()

	wg.Wait()

	invErrMu.Lock()
	gotInvErr := invErr
	invErrMu.Unlock()
	require.NoError(t, gotInvErr)

	// Final invariant check & clean close.
	require.NoError(t, rt.Watermarks().CheckLSNOrder())
	require.Equal(t, uint64(0), rt.MinActivePinLSN(), "WAL pin leaked after concurrent stress")
	require.NoError(t, rt.Close())
	require.True(t, rt.Closed())
}
