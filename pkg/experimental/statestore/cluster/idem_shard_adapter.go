package cluster

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sync"

	"github.com/cockroachdb/pebble/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
)

// idemApplyOutcome carries the deterministic result produced by applying a
// primary-staged idempotency WAL mutation into committed stripe state.
type idemApplyOutcome struct {
	runID       ulid.ULID
	status      IdemClaimStatus
	expiresAtMS int64
}

type idemAppliedKey struct {
	mk  idemMapKey
	lsn uint64
}

// idemStagingWrapper wraps *shard.ListStaging so primary Stage+AddStaged,
// replicated/replayed Add, and Truncate serialize cleanly on s.stageOrderMu
// (lockrank.IdemOrder) and keep per-key gates synchronized with staged LSNs.
type idemStagingWrapper struct {
	store *IdemStore
	inner *shard.ListStaging
}

var (
	_ shard.Staging         = (*idemStagingWrapper)(nil)
	_ shard.StagingResetter = (*idemStagingWrapper)(nil)
	_ shard.OutcomeProvider = (*idemStagingWrapper)(nil)
)

func (w *idemStagingWrapper) Admit(items []shard.AdmitItem) (bool, error) {
	return w.inner.Admit(items)
}

func (w *idemStagingWrapper) Add(lsn uint64, payload []byte) error {
	if err := validateIdemWALPayload(payload); err != nil {
		return err
	}
	_, acct, key, _, _, err := decodeIdemWALPayload(payload)
	if err != nil {
		return err
	}
	mk := idemMapKey{accountID: acct, key: key}

	w.store.stageOrderMu.Lock()
	defer w.store.stageOrderMu.Unlock()

	if err := w.inner.Add(lsn, payload); err != nil {
		return err
	}
	// Track uncommitted replicated/replayed records in the per-key gate so a
	// promoted primary cannot stage a conflicting mutation for mk while an
	// earlier record for mk is still staged and unapplied.
	if lsn > w.inner.AppliedLSN() {
		w.store.registerStagedKeyGateLSN(mk, lsn)
	}
	return nil
}

func (w *idemStagingWrapper) SetLastLSN(lsn uint64)            { w.inner.SetLastLSN(lsn) }
func (w *idemStagingWrapper) SetPersistedCommitLSN(lsn uint64) { w.inner.SetPersistedCommitLSN(lsn) }
func (w *idemStagingWrapper) MinNonTruncatableLSN() uint64     { return w.inner.MinNonTruncatableLSN() }
func (w *idemStagingWrapper) AdvanceCommit(lsn uint64)         { w.inner.AdvanceCommit(lsn) }
func (w *idemStagingWrapper) Apply(upTo uint64) shard.ApplyResult {
	return w.inner.Apply(upTo)
}

func (w *idemStagingWrapper) Truncate(lsn uint64) {
	w.store.stageOrderMu.Lock()
	w.inner.Truncate(lsn)
	w.store.stageOrderMu.Unlock()
}

func (w *idemStagingWrapper) Reset(baseLSN uint64) {
	w.store.stageOrderMu.Lock()
	w.inner.Reset(baseLSN)
	w.store.stageOrderMu.Unlock()
}

func (w *idemStagingWrapper) Bytes() int64 { return w.inner.Bytes() }

func (w *idemStagingWrapper) OutcomeFor(id shard.RecordID) (bool, error) {
	return w.inner.OutcomeFor(id)
}

// idemShardEngine adapts *IdemStore to shard.Engine and its optional runtime
// capabilities. When the store has durable disk storage (Pebble or SnapFS), it
// is wrapped in idemMarkerEngine so InstallMarkerStore is exposed only when a
// durable marker file exists.
type idemShardEngine struct {
	store       *IdemStore
	staging     *shard.ListStaging
	stagingWrap idemStagingWrapper

	mu                sync.Mutex
	markedStartup     bool
	recoveredHasData  bool
	recoveredSnapTerm uint64
}

type idemMarkerEngine struct {
	*idemShardEngine
}

var (
	_ shard.Engine                  = (*idemShardEngine)(nil)
	_ shard.BackgroundErrorChecker  = (*idemShardEngine)(nil)
	_ shard.LocalDataChecker        = (*idemShardEngine)(nil)
	_ shard.MaxPersistedLSNProvider = (*idemShardEngine)(nil)
	_ shard.QuarantineMarkerStore   = (*idemShardEngine)(nil)
	_ shard.SnapshotInstallVerifier = (*idemShardEngine)(nil)
	_ shard.SnapshotInstallAborter  = (*idemShardEngine)(nil)
	_ shard.InstallCompleteHook     = (*idemShardEngine)(nil)
	_ shard.InstallMarkerStore      = (*idemMarkerEngine)(nil)
)

const defaultIdemStagingMaxBytes int64 = 64 << 20 // 64 MiB

func newIdemShardEngine(s *IdemStore, cfg IdemStoreConfig) *idemShardEngine {
	maxBytes := cfg.StagingMaxBytes
	if maxBytes <= 0 {
		maxBytes = defaultIdemStagingMaxBytes
	}
	maxItems := cfg.StagingMaxItems
	if maxItems <= 0 {
		maxItems = idemPebbleHardOverlayMaxItems
		if s.pebble != nil && s.pebble.hardOverlayMaxItems > maxItems {
			maxItems = s.pebble.hardOverlayMaxItems
		}
	}
	e := &idemShardEngine{store: s}
	e.staging = shard.NewListStaging(shard.ListStagingConfig{
		MaxBytes:    maxBytes,
		MaxItems:    maxItems,
		Validate:    validateIdemWALPayload,
		ApplyBatch:  e.applyBatch,
		ApplyMarker: e.applyMarker,
		OnTruncate:  s.releaseKeyGatesAbove,
		OnReset:     func(uint64) { s.clearAllKeyGates() },
	})
	e.stagingWrap = idemStagingWrapper{
		store: s,
		inner: e.staging,
	}
	return e
}

func (e *idemShardEngine) Staging() shard.Staging {
	return &e.stagingWrap
}

func (e *idemShardEngine) SpillForHeadroom(_ context.Context, _ uint64) error {
	return nil
}

func (e *idemShardEngine) applyMarker(_ uint64) error {
	return nil
}

func (e *idemShardEngine) applyBatch(entries []shard.ListEntry) shard.ListApplyResult {
	s := e.store
	var (
		appliedThrough uint64
		appliedKeysBuf [16]idemAppliedKey
		appliedKeys    = appliedKeysBuf[:0]
	)
	for _, entry := range entries {
		rec := wal.Record{
			Type:    wal.RecUpdateMeta,
			ShardID: s.shardID,
			LSN:     entry.LSN,
			Payload: entry.Payload,
		}
		mk, _, err := s.applyRecordMemoryWithOutcome(rec)
		if err != nil {
			if len(appliedKeys) > 0 {
				s.releaseAppliedKeyGates(appliedKeys)
			}
			return shard.ListApplyResult{
				AppliedThrough: appliedThrough,
				Err:            err,
			}
		}
		appliedThrough = entry.LSN
		appliedKeys = append(appliedKeys, idemAppliedKey{mk: mk, lsn: entry.LSN})
	}
	if len(appliedKeys) > 0 {
		s.releaseAppliedKeyGates(appliedKeys)
	}
	// ListStaging.completeThroughLocked records a delivered (nil, nil) outcome
	// for every applied primary entry (e.ID.Valid()), matched strictly by full
	// RecordID{Term, LSN, StageGen}. Leaving Outcomes nil avoids per-batch
	// []ListOutcome and interface{} boxing allocations on the Claim hot path.
	return shard.ListApplyResult{
		AppliedThrough: appliedThrough,
	}
}

func (e *idemShardEngine) Checkpoint(ctx context.Context, upTo uint64, _ func(uint64) (uint64, error)) shard.CheckpointResult {
	s := e.store
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return shard.CheckpointResult{Err: contextCauseOrErr(ctx)}
	}
	if s.pebble != nil {
		// ReclaimWAL passes through Checkpoint; actively sweep a bounded batch
		// of expired keys before flushing committed overlay entries to Pebble SSTs.
		if _, err := s.sweepExpiredReclaimLocked(ctx); err != nil {
			return shard.CheckpointResult{Err: err}
		}
		if err := ctx.Err(); err != nil {
			return shard.CheckpointResult{Err: contextCauseOrErr(ctx)}
		}
		// a fenced follower in catchup flushes its committed records, else
		// its WAL floor does not move and the byte trigger forgets the shard.
		persisted, err := s.drainOverlayToPebbleReclaimLocked(upTo, true, true)
		if err != nil {
			s.pebble.recordPersistErr(err)
			return shard.CheckpointResult{Err: err}
		}
		s.pebble.clearPersistErr()
		return shard.CheckpointResult{CoveredLSN: persisted}
	}

	return s.checkpointMemoryReclaimLocked(ctx, upTo)
}

func (e *idemShardEngine) Recover(_ context.Context) (uint64, error) {
	s := e.store
	if s.pebble != nil {
		p := s.pebble
		p.writeMu.Lock()
		p.dbMu.RLock()
		needOpen := p.db == nil
		p.dbMu.RUnlock()
		var (
			term    uint64
			diskLSN uint64
			hash    uint64
			err     error
		)
		if needOpen {
			var db *pebble.DB
			db, term, diskLSN, hash, err = p.openDB(false)
			if err != nil {
				p.writeMu.Unlock()
				return 0, err
			}
			p.dbMu.Lock()
			p.db = db
			p.dbMu.Unlock()
			p.setMetaState(term, diskLSN, hash)
		} else {
			diskLSN = p.persistedLSN.Load()
			term = p.persistedTerm.Load()
		}
		hasKey, keyErr := p.hasAnyPrimaryKeyLocked()
		p.hasPrimaryKeys.Store(keyErr == nil && hasKey)
		p.writeMu.Unlock()
		if keyErr != nil {
			return 0, keyErr
		}
		s.clearAllStripes()
		s.lastSnapLSN = diskLSN
		e.staging.Reset(diskLSN)
		e.mu.Lock()
		e.recoveredHasData = diskLSN > 0 || hasKey
		e.recoveredSnapTerm = term
		e.mu.Unlock()
		if diskLSN > 0 || hasKey {
			s.markHasData()
		}
		return diskLSN, nil
	}

	s.clearAllStripes()
	if s.snapFS == nil {
		s.lastSnapLSN = 0
		e.staging.Reset(0)
		e.mu.Lock()
		e.recoveredHasData = false
		e.recoveredSnapTerm = 0
		e.mu.Unlock()
		return 0, nil
	}

	snapTerm, snapLSN, _, snapItems, snapFound, _, err := s.loadDiskSnapshotLocked()
	if err != nil {
		return 0, err
	}
	if snapFound {
		for _, it := range snapItems {
			st := &s.stripes[idemStripeIndex(it.mk.accountID, it.mk.key)]
			st.mu.Lock()
			st.entries[it.mk] = it.ent
			st.mu.Unlock()
		}
		s.lastSnapLSN = snapLSN
		e.staging.Reset(snapLSN)
		e.mu.Lock()
		e.recoveredHasData = snapLSN > 0 || len(snapItems) > 0
		e.recoveredSnapTerm = snapTerm
		e.mu.Unlock()
		if len(snapItems) > 0 {
			s.markHasData()
		}
		return snapLSN, nil
	}

	s.lastSnapLSN = 0
	e.staging.Reset(0)
	e.mu.Lock()
	e.recoveredHasData = false
	e.recoveredSnapTerm = 0
	e.mu.Unlock()
	return 0, nil
}

func (e *idemShardEngine) HasLocalData() (bool, error) {
	e.mu.Lock()
	has := e.recoveredHasData
	e.mu.Unlock()
	return has, nil
}

func (e *idemShardEngine) MaxPersistedLSN() uint64 {
	if e.store.pebble != nil {
		return max(e.store.pebble.persistedLSN.Load(), e.store.pebble.appliedMemLSN.Load())
	}
	return 0
}

func (e *idemShardEngine) BackgroundError() error {
	if e.store.pebble != nil {
		return e.store.pebble.backgroundError()
	}
	return nil
}

// OnInstallComplete clears any Pebble-local fatal background error latch ONLY
// after a verified snapshot install finishes and removes its install marker.
func (e *idemShardEngine) OnInstallComplete() {
	if e.store.pebble != nil {
		e.store.pebble.bgFatalErr.Store(nil)
	}
}

func (e *idemShardEngine) HasQuarantineMarker() (bool, error) { return false, nil }
func (e *idemShardEngine) WriteQuarantineMarker() error       { return nil }
func (e *idemShardEngine) RemoveQuarantineMarker() error      { return nil }

func (e *idemShardEngine) QuarantineLocal(markerLSN, walLSN uint64) error {
	s := e.store
	if s.pebble != nil {
		p := s.pebble
		p.writeMu.Lock()
		closeErr := p.closeDBLocked()
		p.writeMu.Unlock()
		if closeErr != nil {
			return closeErr
		}
		return s.quarantinePebbleLocked(markerLSN, walLSN, false)
	}
	if s.snapFS != nil {
		return s.quarantineSnapLocked(markerLSN, walLSN, false)
	}
	return nil
}

func (e *idemShardEngine) WipeLocal() error {
	s := e.store
	if s.rt != nil {
		// Latch any pending Pebble background fatal error into Runtime before
		// closing/wiping the old DB so a failed install cannot lose it.
		_ = s.rt.UnhealthyError()
	}
	installing := s.rt != nil && s.rt.Installing()

	e.mu.Lock()
	marked := e.markedStartup
	e.markedStartup = false
	e.recoveredHasData = false
	e.mu.Unlock()

	if s.pebble != nil {
		p := s.pebble
		p.writeMu.Lock()
		if err := p.closeDBLocked(); err != nil {
			p.writeMu.Unlock()
			return err
		}
		p.writeMu.Unlock()

		if installing {
			if err := p.mgr.PrepareInstallStaging(); err != nil {
				return err
			}
			p.setMetaState(0, 0, 0)
			p.sweepCursor = nil
			p.hasPrimaryKeys.Store(false)
			s.clearAllStripes()
			s.clearAllKeyGates()
			s.lastSnapLSN = 0
			s.hasData.Store(false)
			return nil
		}

		if marked {
			if err := s.handleMarkedPebbleStartupLocked(); err != nil {
				return err
			}
		} else {
			if err := p.wipeLocal(); err != nil {
				return err
			}
		}
		p.writeMu.Lock()
		db, t, l, h, err := p.openDB(false)
		if err != nil {
			p.writeMu.Unlock()
			return err
		}
		p.dbMu.Lock()
		p.db = db
		p.dbMu.Unlock()
		p.setMetaState(t, l, h)
		p.writeMu.Unlock()

		p.sweepCursor = nil
		p.hasPrimaryKeys.Store(false)
		s.clearAllStripes()
		s.clearAllKeyGates()
		s.lastSnapLSN = 0
		s.hasData.Store(false)
		return nil
	}

	// In-memory IdemStore (with or without SnapFS).
	if marked && !installing && s.snapFS != nil && s.wal != nil {
		// If a crash happened with install.inprogress while idem.snap was ahead
		// of the WAL, quarantine idem.snap before wiping local files.
		names, listErr := s.snapFS.List()
		if listErr != nil {
			return listErr
		}
		if slices.Contains(names, idemSnapFilename) {
			if err := s.wal.Flush(); err != nil {
				return err
			}
			walSt, _ := s.wal.ShardState(s.shardID)
			if _, snapLSN, _, _, readErr := s.readDiskSnapshotFileLocked(idemSnapFilename); readErr == nil && snapLSN > walSt.DurableLSN {
				if err := s.quarantineSnapLocked(snapLSN, walSt.DurableLSN, false); err != nil {
					return err
				}
			}
		}
	}

	if s.snapFS != nil {
		if err := s.removeDiskSnapshotsLocked(); err != nil {
			return err
		}
	}
	s.clearAllStripes()
	s.clearAllKeyGates()
	s.lastSnapLSN = 0
	s.hasData.Store(false)
	if installing {
		s.memSnap.beginInstall()
	} else {
		s.memSnap.abortInstall()
	}
	return nil
}

type idemOpenedSnapshot struct {
	metaTerm uint64
	metaLSN  uint64
	metaHash uint64
	isPebble bool
}

var _ shard.SnapshotCutVerifier = (*idemShardEngine)(nil)

func (e *idemShardEngine) OpenInstalledSnapshot(_ context.Context, _ shard.SnapshotCutManifest) (any, error) {
	s := e.store
	if s.rt != nil && !s.rt.Installing() {
		return nil, errors.New("cluster: idem reset from snapshot without active install")
	}
	if s.pebble == nil {
		return &idemOpenedSnapshot{isPebble: false}, nil
	}
	p := s.pebble
	p.writeMu.Lock()
	metaTerm, metaLSN, metaHash, err := p.readStagedMeta()
	p.writeMu.Unlock()
	if err != nil {
		return nil, err
	}
	return &idemOpenedSnapshot{
		metaTerm: metaTerm,
		metaLSN:  metaLSN,
		metaHash: metaHash,
		isPebble: true,
	}, nil
}

func (e *idemShardEngine) VerifyCut(_ context.Context, manifest shard.SnapshotCutManifest, opened any) (uint64, error) {
	s := e.store
	snap, ok := opened.(*idemOpenedSnapshot)
	if !ok || snap == nil {
		return 0, errors.New("cluster: idem VerifyCut received invalid opened handle")
	}
	if snap.isPebble {
		p := s.pebble
		if snap.metaLSN != manifest.SnapLSN {
			return snap.metaLSN, fmt.Errorf("cluster: installed idem snapshot applied lsn %d does not match snap lsn %d", snap.metaLSN, manifest.SnapLSN)
		}
		if manifest.SnapLSN > 0 && manifest.PrefixHash != 0 {
			if s.wal != nil {
				if snap.metaHash != manifest.PrefixHash {
					return snap.metaLSN, fmt.Errorf("cluster: installed idem snapshot prefix hash 0x%x does not match expected 0x%x: %w",
						snap.metaHash, manifest.PrefixHash, wal.ErrPrefixHashMismatch)
				}
			} else if snap.metaHash != 0 && snap.metaHash != manifest.PrefixHash {
				return snap.metaLSN, fmt.Errorf("cluster: installed idem snapshot prefix hash 0x%x does not match expected 0x%x: %w",
					snap.metaHash, manifest.PrefixHash, wal.ErrPrefixHashMismatch)
			}
		}

		// Commit staging into the live Pebble directory ONLY after cut
		// verification succeeds so a mismatched snapshot never replaces p.dir.
		p.writeMu.Lock()
		if err := p.closeDBLocked(); err != nil {
			p.writeMu.Unlock()
			return 0, err
		}
		if err := p.mgr.CommitInstall(p.dir); err != nil {
			p.writeMu.Unlock()
			return 0, err
		}
		newDB, metaTerm, metaLSN, metaHash, err := p.openDB(true)
		if err != nil {
			p.writeMu.Unlock()
			return 0, err
		}
		p.dbMu.Lock()
		p.db = newDB
		p.dbMu.Unlock()
		p.setMetaState(metaTerm, metaLSN, metaHash)
		p.sweepCursor = nil
		p.hasPrimaryKeys.Store(metaLSN > 0)
		p.writeMu.Unlock()

		s.clearAllStripes()
		s.clearAllKeyGates()
		s.lastSnapLSN = metaLSN
		e.staging.Reset(metaLSN)
		if metaLSN > 0 {
			s.markHasData()
		} else {
			s.hasData.Store(false)
		}
		return metaLSN, nil
	}

	return s.commitMemSnapshotInstallLocked(manifest.SnapLSN, manifest.PrefixHash, e.staging)
}

func (e *idemShardEngine) VerifyInstalledSnapshot(ctx context.Context, expectedLSN uint64) (uint64, error) {
	manifest := shard.SnapshotCutManifest{SnapLSN: expectedLSN}
	opened, err := e.OpenInstalledSnapshot(ctx, manifest)
	if err != nil {
		return 0, err
	}
	return e.VerifyCut(ctx, manifest, opened)
}

func (e *idemShardEngine) AbortSnapshotInstall() error {
	s := e.store
	if s.rt != nil {
		_ = s.rt.UnhealthyError()
	}
	if s.pebble != nil {
		p := s.pebble
		p.writeMu.Lock()
		_ = p.closeDBLocked()
		_ = p.mgr.AbortInstall()
		wipeErr := p.wipeLocal()
		if wipeErr != nil {
			s.log().Error("statestore: failed to wipe local idem pebble dir during aborted snapshot install",
				"shard_id", s.shardID, "err", wipeErr)
		}
		if wipeErr == nil && (s.rt == nil || !s.rt.Closed()) {
			if db, t, l, h, err := p.openDB(false); err == nil {
				p.dbMu.Lock()
				p.db = db
				p.dbMu.Unlock()
				p.setMetaState(t, l, h)
			}
		}
		p.sweepCursor = nil
		p.hasPrimaryKeys.Store(false)
		p.writeMu.Unlock()

		s.clearAllStripes()
		s.clearAllKeyGates()
		s.lastSnapLSN = 0
		s.hasData.Store(false)
		return wipeErr
	}

	s.memSnap.abortInstall()
	var wipeErr error
	if s.snapFS != nil {
		wipeErr = s.removeDiskSnapshotsLocked()
	}
	s.clearAllStripes()
	s.clearAllKeyGates()
	s.lastSnapLSN = 0
	s.hasData.Store(false)
	return wipeErr
}

func (e *idemShardEngine) ClassifyError(err error) (shard.ErrorClass, bool) {
	if err == nil {
		return shard.ClassNone, false
	}
	if errors.Is(err, ErrIdemOverlayFull) {
		return shard.ClassTransient, true
	}
	if pebble.IsCorruptionError(err) ||
		errors.Is(err, pebble.ErrCorruption) ||
		errors.Is(err, pebble.ErrReadOnly) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, engine.ErrInstallMarkerIndeterminate) ||
		errors.Is(err, installmarker.ErrIndeterminate) ||
		errors.Is(err, ErrIncompatibleFormat) {
		return shard.ClassFatalStorage, true
	}
	if errors.Is(err, engine.ErrEngineClosed) ||
		errors.Is(err, pebble.ErrClosed) ||
		errors.Is(err, engine.ErrFenced) ||
		errors.Is(err, engine.ErrMutationOutcomeUnknown) ||
		errors.Is(err, engine.ErrNeedCatchup) ||
		errors.Is(err, ErrNeedCatchup) ||
		errors.Is(err, ErrNotPrimary) ||
		errors.Is(err, ErrCatchupAborted) {
		return shard.ClassRuntimeControl, true
	}
	if errors.Is(err, ErrNotFenced) ||
		errors.Is(err, ErrInvalidMessage) ||
		errors.Is(err, engine.ErrSuffixAlreadyApplied) ||
		errors.Is(err, statestore.ErrInvalidArg) {
		return shard.ClassCallerValidation, true
	}
	return shard.ClassNone, false
}

func (e *idemShardEngine) Close() error {
	s := e.store
	s.clearAllKeyGates()
	s.memSnap.close()
	if s.pebble != nil {
		return s.pebble.close()
	}
	return nil
}

// -----------------------------------------------------------------------------
// idemMarkerEngine: InstallMarkerStore for disk-backed IdemStore (Pebble/SnapFS)
// -----------------------------------------------------------------------------

func (e *idemMarkerEngine) HasInstallMarker() (bool, error) {
	s := e.store
	var (
		marked bool
		err    error
	)
	if s.pebble != nil {
		marked, err = s.pebble.mgr.HasInstallMarker()
	} else if s.snapFS != nil {
		marked, err = installmarker.Has(s.snapFS)
	}
	if err == nil && marked {
		e.mu.Lock()
		e.markedStartup = true
		e.mu.Unlock()
	}
	return marked, err
}

var _ shard.LocalDataKeeper = (*idemMarkerEngine)(nil)

func (e *idemMarkerEngine) KeepFS() sys.FileStore { return normalizeFileStore(e.store.keepFS) }

func (e *idemMarkerEngine) KeepLocal() error {
	s := e.store
	if p := s.pebble; p != nil {
		p.writeMu.Lock()
		err := p.closeDBLocked()
		p.sweepCursor = nil
		p.writeMu.Unlock()
		if err != nil {
			return err
		}
		p.setMetaState(0, 0, 0)
		p.hasPrimaryKeys.Store(false)
	}
	e.mu.Lock()
	e.recoveredHasData = false
	e.markedStartup = false
	e.mu.Unlock()
	s.clearAllStripes()
	s.clearAllKeyGates()
	s.lastSnapLSN = 0
	s.hasData.Store(false)
	return nil
}

// KeptSummary reads the durable checkpoint LSN strictly read-only without
// opening a writable Pebble DB or mutating files on disk.
func (e *idemMarkerEngine) KeptSummary() (uint64, map[string]uint64) {
	s := e.store
	if p := s.pebble; p != nil {
		if lsn := p.persistedLSN.Load(); lsn > 0 {
			return lsn, nil
		}
		roOpts := &pebble.Options{
			FS:                 p.fs,
			Cache:              p.cache,
			DisableWAL:         true,
			ErrorIfNotExists:   true,
			ReadOnly:           true,
			FormatMajorVersion: pebble.FormatNewest,
			Logger:             idemQuietLogger{},
		}
		roDB, err := p.compactions.Open(p.dir, roOpts)
		if err == nil {
			_, lsn, _, metaErr := readIdemPebbleMeta(roDB)
			_ = roDB.Close()
			if metaErr == nil {
				return lsn, nil
			}
		}
		return 0, nil
	}
	if s.lastSnapLSN > 0 {
		return s.lastSnapLSN, nil
	}
	if s.snapFS != nil {
		if names, err := s.snapFS.List(); err == nil && slices.Contains(names, idemSnapFilename) {
			if _, snapLSN, _, _, readErr := s.readDiskSnapshotFileLocked(idemSnapFilename); readErr == nil {
				return snapLSN, nil
			}
		}
	}
	return 0, nil
}

func wrapIdemInstallMarkerErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, installmarker.ErrIndeterminate) || errors.Is(err, engine.ErrInstallMarkerIndeterminate) {
		return fmt.Errorf("%w: %w: %w", shard.ErrInstallMarkerIndeterminate, engine.ErrInstallMarkerIndeterminate, err)
	}
	return err
}

func (e *idemMarkerEngine) WriteInstallMarker() error {
	s := e.store
	if s.pebble != nil {
		return wrapIdemInstallMarkerErr(s.pebble.mgr.WriteInstallMarker())
	}
	if s.snapFS != nil {
		return wrapIdemInstallMarkerErr(installmarker.Write(s.snapFS))
	}
	return nil
}

func (e *idemMarkerEngine) RemoveInstallMarker() error {
	s := e.store
	if s.pebble != nil {
		return wrapIdemInstallMarkerErr(s.pebble.mgr.RemoveInstallMarker())
	}
	if s.snapFS != nil {
		return wrapIdemInstallMarkerErr(installmarker.Remove(s.snapFS))
	}
	return nil
}

// -----------------------------------------------------------------------------
// Error sentinel mapping (shard.Err* -> cluster/engine sentinels)
// -----------------------------------------------------------------------------

func mapIdemShardErr(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := shard.IsOverload(err); ok {
		return err
	}
	if errors.Is(err, shard.ErrMutationOutcomeUnknown) {
		if errors.Is(err, engine.ErrMutationOutcomeUnknown) {
			return err
		}
		if errors.Is(err, shard.ErrClosed) {
			return fmt.Errorf("%w: %w: %w", engine.ErrMutationOutcomeUnknown, engine.ErrEngineClosed, err)
		}
		if errors.Is(err, shard.ErrFenced) || errors.Is(err, shard.ErrNotPrimary) {
			return fmt.Errorf("%w: %w: %w", engine.ErrMutationOutcomeUnknown, engine.ErrFenced, err)
		}
		return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, err)
	}
	if errors.Is(err, shard.ErrClosed) {
		if errors.Is(err, engine.ErrEngineClosed) {
			return err
		}
		return fmt.Errorf("%w: %w", engine.ErrEngineClosed, err)
	}
	if errors.Is(err, shard.ErrFenced) || errors.Is(err, shard.ErrNotPrimary) {
		if errors.Is(err, engine.ErrFenced) {
			return err
		}
		return fmt.Errorf("%w: %w", engine.ErrFenced, err)
	}
	if errors.Is(err, shard.ErrNeedsCatchup) {
		if errors.Is(err, ErrNeedCatchup) {
			return err
		}
		return fmt.Errorf("%w: %w", ErrNeedCatchup, err)
	}
	if errors.Is(err, wal.ErrTruncateBelowCommitted) {
		if errors.Is(err, engine.ErrSuffixAlreadyApplied) {
			return err
		}
		return fmt.Errorf("%w: %w", engine.ErrSuffixAlreadyApplied, err)
	}
	return err
}

func (s *IdemStore) removeDiskSnapshotsLocked() error {
	if s.snapFS == nil {
		return nil
	}
	var firstErr error
	for _, name := range []string{idemSnapFilename, idemSnapTmpFilename} {
		if err := s.snapFS.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) && firstErr == nil {
			firstErr = err
		}
	}
	if err := s.snapFS.SyncDir(); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}
