package shard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

var (
	errMapTransient    = errors.New("mapengine: transient apply error")
	errMapFatalStorage = errors.New("mapengine: fatal storage corruption")
	errMapValidation   = errors.New("mapengine: caller validation error")
	errMapBadCut       = errors.New("mapengine: snapshot cut inconsistent")
)

type mapOp struct {
	Key string `json:"k"`
	Val string `json:"v"`
}

type mapPayload struct {
	Ops []mapOp `json:"ops"`
}

func encodeMapOps(ops ...mapOp) []byte {
	b, err := json.Marshal(mapPayload{Ops: ops})
	if err != nil {
		panic(err)
	}
	return b
}

func decodeMapOps(raw []byte) ([]mapOp, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("%w: empty payload", errMapValidation)
	}
	var p mapPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("%w: %v", errMapValidation, err)
	}
	if len(p.Ops) == 0 {
		return nil, fmt.Errorf("%w: no ops", errMapValidation)
	}
	return p.Ops, nil
}

type mapStagedEntry struct {
	lsn      uint64
	id       RecordID
	hasID    bool
	raw      []byte
	ops      []mapOp
	size     int64
	detError error
}

type mapCkptFile struct {
	CoveredLSN uint64            `json:"covered_lsn"`
	Data       map[string]string `json:"data"`
}

const (
	mapCkptFileName       = "map.ckpt.json"
	mapCkptTmpName        = "map.ckpt.tmp"
	mapInstallMarkerFile  = "map.install.inprogress"
	mapQuarMarkerFile     = "map.quarantine.inprogress"
	mapSnapStageFile      = "map.snapshot.staged"
)

type mapSnapStage struct {
	CoveredLSN uint64            `json:"covered_lsn"`
	CutValid   bool              `json:"cut_valid"`
	Data       map[string]string `json:"data"`
}

// mapEngine is a 5-behavior SimFS-backed test storage engine implementing
// Engine, Staging, InstallMarkerStore, QuarantineMarkerStore, LocalDataChecker,
// MaxPersistedLSNProvider, BackgroundErrorChecker, SnapshotInstallVerifier, and
// OutcomeProvider.
type mapEngine struct {
	fs   *sim.SimFS
	mode VisibilityMode

	// Ordering lock held by primary Put across Log.Stage + local Staging enqueue.
	orderMu sync.Mutex

	mu sync.Mutex

	// Durable checkpoint state (at checkpointLSN).
	ckptLSN  uint64
	ckptData map[string]string

	// Applied state (at appliedLSN).
	appliedLSN uint64
	applied    map[string]string

	// Staged records in LSN order (includes committed-unapplied + uncommitted).
	staged       []*mapStagedEntry
	stagedBytes  int64
	budgetBytes  int64
	committedLSN uint64
	persistedLSN uint64
	lastLSN      uint64

	// Behavior 2: partial multi-mutation apply state.
	partialApplyLimit int    // max ops applied per Apply call when > 0
	partialApplyLSN   uint64 // 0 when idle
	partialResumeIdx  int
	partialAppliedOps map[string]string

	// Behavior 3: checkpoint deferral control.
	deferNextCheckpoints int

	// Behavior 4: arena headroom spill simulation (NeedPersistedCommit).
	arenaMaxOps          int
	arenaHotOps          int
	spilledThroughLSN    uint64
	spillCount           int
	failNextSpillErr     error

	// Behavior 5: multi-LSN batching & key-coalescing metrics.
	batchMaxLSNs         int
	applyBatchCount      int
	applyCoalescedWrites int

	// Per-RecordID outcome tracking.
	outcomes map[RecordID]error

	// Fault injection hooks.
	applyErrQueue       []error
	ckptErrQueue        []error
	writeMarkerErr      error
	removeMarkerErr     error
	bgFatalErr          error
	blockApplyCh        chan struct{}
	applyStartedCh      chan struct{}
	onWriteMarkerHook   func()
	onCheckpointHook    func()
	quarantineCount     int
	applyCallsAfterClose int
	closed              bool
}

type mapEngineConfig struct {
	FS                *sim.SimFS
	Mode              VisibilityMode
	BudgetBytes       int64
	BatchMaxLSNs      int
	PartialApplyLimit int
	ArenaMaxOps       int
}

func newMapEngine(cfg mapEngineConfig) *mapEngine {
	if cfg.FS == nil {
		cfg.FS = sim.NewSimFS(sim.NewRand(1))
	}
	if cfg.BatchMaxLSNs <= 0 {
		cfg.BatchMaxLSNs = 1
	}
	return &mapEngine{
		fs:                cfg.FS,
		mode:              cfg.Mode,
		ckptData:          make(map[string]string),
		applied:           make(map[string]string),
		budgetBytes:       cfg.BudgetBytes,
		batchMaxLSNs:      cfg.BatchMaxLSNs,
		partialApplyLimit: cfg.PartialApplyLimit,
		arenaMaxOps:       cfg.ArenaMaxOps,
		outcomes:          make(map[RecordID]error),
	}
}

var (
	_ Engine                  = (*mapEngine)(nil)
	_ Staging                 = (*mapEngine)(nil)
	_ InstallMarkerStore      = (*mapEngine)(nil)
	_ QuarantineMarkerStore   = (*mapEngine)(nil)
	_ LocalDataChecker        = (*mapEngine)(nil)
	_ MaxPersistedLSNProvider = (*mapEngine)(nil)
	_ BackgroundErrorChecker  = (*mapEngine)(nil)
	_ SnapshotInstallVerifier = (*mapEngine)(nil)
	_ OutcomeProvider         = (*mapEngine)(nil)
)

func (m *mapEngine) Staging() Staging { return m }

// Put executes a primary mutation through rt.Stage -> local staged enqueue ->
// rt.Finish, following the exact Validate -> Prepare -> Stage -> Replicate ->
// Commit -> Apply contract.
func (m *mapEngine) Put(ctx context.Context, rt *Runtime, ops ...mapOp) (Staged, error) {
	raw := encodeMapOps(ops...)

	m.orderMu.Lock()
	st, err := rt.Stage(raw)
	if err != nil {
		m.orderMu.Unlock()
		return Staged{}, err
	}
	m.mu.Lock()
	m.enqueueStagedLocked(st.ID.LSN, st.ID, true, raw, ops)
	m.mu.Unlock()
	m.orderMu.Unlock()

	if err := rt.Finish(ctx, st); err != nil {
		return st, err
	}
	return st, nil
}

// StageOnly stages a primary write into WAL + Staging without calling Finish,
// useful for deterministic interleaving tests.
func (m *mapEngine) StageOnly(rt *Runtime, ops ...mapOp) (Staged, error) {
	raw := encodeMapOps(ops...)

	m.orderMu.Lock()
	defer m.orderMu.Unlock()

	st, err := rt.Stage(raw)
	if err != nil {
		return Staged{}, err
	}
	m.mu.Lock()
	m.enqueueStagedLocked(st.ID.LSN, st.ID, true, raw, ops)
	m.mu.Unlock()
	return st, nil
}

// Get reads key according to the engine's VisibilityMode:
//   - VisibilityCommitOverlay (KV): reads committed staged entries (LSN <= C) overlaid on applied state.
//   - VisibilityApplied (Queue): reads applied state (A) ONLY.
func (m *mapEngine) Get(key string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.mode == VisibilityCommitOverlay {
		for i := len(m.staged) - 1; i >= 0; i-- {
			e := m.staged[i]
			if e.lsn > m.committedLSN {
				continue
			}
			for j := len(e.ops) - 1; j >= 0; j-- {
				if e.ops[j].Key == key {
					return e.ops[j].Val, true
				}
			}
		}
	}
	v, ok := m.applied[key]
	return v, ok
}

// SnapshotAppliedMap returns a copy of the applied KV map (at A).
func (m *mapEngine) SnapshotAppliedMap() map[string]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]string, len(m.applied))
	for k, v := range m.applied {
		out[k] = v
	}
	return out
}

// SnapshotVisibleMap returns the externally readable map according to VisibilityMode.
func (m *mapEngine) SnapshotVisibleMap() map[string]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]string, len(m.applied))
	for k, v := range m.applied {
		out[k] = v
	}
	if m.mode == VisibilityCommitOverlay {
		for _, e := range m.staged {
			if e.lsn > m.committedLSN {
				break
			}
			for _, op := range e.ops {
				out[op.Key] = op.Val
			}
		}
	}
	return out
}

func (m *mapEngine) StagedCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.staged)
}

func (m *mapEngine) PartialApplyLSN() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.partialApplyLSN
}

func (m *mapEngine) enqueueStagedLocked(lsn uint64, id RecordID, hasID bool, raw []byte, ops []mapOp) {
	sz := int64(len(raw))
	m.staged = append(m.staged, &mapStagedEntry{
		lsn:   lsn,
		id:    id,
		hasID: hasID,
		raw:   append([]byte(nil), raw...),
		ops:   ops,
		size:  sz,
	})
	m.stagedBytes += sz
	if lsn > m.lastLSN {
		m.lastLSN = lsn
	}
}

// Admit implements Staging.Admit, simulating mixed control/engine batches so
// records discarded by an in-batch reset/truncate do not consume budget.
func (m *mapEngine) Admit(items []AdmitItem) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	type simEntry struct {
		lsn  uint64
		size int64
	}
	simEntries := make([]simEntry, len(m.staged))
	simBytes := m.stagedBytes
	for i, e := range m.staged {
		simEntries[i] = simEntry{lsn: e.lsn, size: e.size}
	}

	for _, it := range items {
		switch it.Kind {
		case AdmitShardReset, AdmitShardTruncate:
			keep := simEntries[:0]
			var newBytes int64
			for _, se := range simEntries {
				if se.lsn <= it.AnchorLSN {
					keep = append(keep, se)
					newBytes += se.size
				}
			}
			simEntries = keep
			simBytes = newBytes
		case AdmitTermBarrier:
			// Control barrier consumes no staging budget.
		case AdmitEngineRecord:
			if _, err := decodeMapOps(it.Payload); err != nil {
				return false, err
			}
			sz := int64(len(it.Payload))
			simEntries = append(simEntries, simEntry{lsn: it.LSN, size: sz})
			simBytes += sz
		}
	}

	if m.budgetBytes > 0 && simBytes > m.budgetBytes {
		return false, nil
	}
	return true, nil
}

func (m *mapEngine) Add(lsn uint64, payload []byte) error {
	ops, err := decodeMapOps(payload)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.enqueueStagedLocked(lsn, RecordID{}, false, payload, ops)
	return nil
}

func (m *mapEngine) SetLastLSN(lsn uint64) {
	m.mu.Lock()
	if lsn > m.lastLSN {
		m.lastLSN = lsn
	}
	m.mu.Unlock()
}

func (m *mapEngine) SetPersistedCommitLSN(lsn uint64) {
	m.mu.Lock()
	if lsn > m.persistedLSN {
		m.persistedLSN = lsn
	}
	m.mu.Unlock()
}

func (m *mapEngine) MinNonTruncatableLSN() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return max(m.appliedLSN, m.persistedLSN, m.ckptLSN, m.partialApplyLSN, m.spilledThroughLSN)
}

func (m *mapEngine) AdvanceCommit(lsn uint64) {
	m.mu.Lock()
	if lsn > m.committedLSN {
		m.committedLSN = lsn
	}
	if m.mode == VisibilityCommitOverlay {
		for _, e := range m.staged {
			if e.lsn <= m.committedLSN && e.hasID {
				if _, exists := m.outcomes[e.id]; !exists {
					m.outcomes[e.id] = e.detError
				}
			}
		}
	}
	m.mu.Unlock()
}

func (m *mapEngine) OutcomeFor(id RecordID) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	err, ok := m.outcomes[id]
	return ok, err
}

func (m *mapEngine) Apply(upTo uint64) ApplyResult {
	m.mu.Lock()
	if m.closed {
		m.applyCallsAfterClose++
		m.mu.Unlock()
		return ApplyResult{AppliedThrough: m.appliedLSN, Err: ErrClosed}
	}
	startCh := m.applyStartedCh
	blockCh := m.blockApplyCh
	m.mu.Unlock()

	if startCh != nil {
		select {
		case startCh <- struct{}{}:
		default:
		}
	}
	if blockCh != nil {
		<-blockCh
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if m.closed {
		m.applyCallsAfterClose++
		return ApplyResult{AppliedThrough: m.appliedLSN, Err: ErrClosed}
	}

	if len(m.applyErrQueue) > 0 {
		err := m.applyErrQueue[0]
		m.applyErrQueue = m.applyErrQueue[1:]
		if errors.Is(err, errMapTransient) {
			return ApplyResult{AppliedThrough: m.appliedLSN, Stalled: true, Err: err}
		}
		return ApplyResult{AppliedThrough: m.appliedLSN, Err: err}
	}

	limit := min(upTo, m.committedLSN)
	if limit == 0 || len(m.staged) == 0 {
		return ApplyResult{AppliedThrough: m.appliedLSN}
	}

	// Behavior 2: resume or start partial multi-mutation apply on head record.
	if m.partialApplyLimit > 0 {
		head := m.staged[0]
		if head.lsn > limit {
			return ApplyResult{AppliedThrough: m.appliedLSN}
		}
		if m.arenaMaxOps > 0 && m.arenaHotOps >= m.arenaMaxOps {
			return ApplyResult{AppliedThrough: m.appliedLSN, NeedPersistedCommit: limit}
		}
		if m.partialApplyLSN == 0 && len(head.ops) > m.partialApplyLimit {
			m.partialApplyLSN = head.lsn
			m.partialResumeIdx = 0
			m.partialAppliedOps = make(map[string]string)
		}
		if m.partialApplyLSN == head.lsn {
			end := min(m.partialResumeIdx+m.partialApplyLimit, len(head.ops))
			for i := m.partialResumeIdx; i < end; i++ {
				op := head.ops[i]
				m.partialAppliedOps[op.Key] = op.Val
			}
			m.partialResumeIdx = end
			if m.partialResumeIdx < len(head.ops) {
				// Partial apply: head stays in staged, A does NOT advance past head.
				return ApplyResult{
					AppliedThrough: m.appliedLSN,
					Partial:        true,
				}
			}
			// Final chunk completed: commit all partial ops atomically into applied map.
			for k, v := range m.partialAppliedOps {
				m.applied[k] = v
			}
			m.arenaHotOps += len(head.ops)
			m.partialApplyLSN = 0
			m.partialResumeIdx = 0
			m.partialAppliedOps = nil
			if head.hasID {
				m.outcomes[head.id] = head.detError
			}
			m.appliedLSN = head.lsn
			m.stagedBytes -= head.size
			m.staged = m.staged[1:]
			return ApplyResult{AppliedThrough: m.appliedLSN}
		}
	}

	// Behavior 5: multi-LSN single-batch apply with same-key coalescing.
	batchEnd := 0
	for batchEnd < len(m.staged) && batchEnd < m.batchMaxLSNs {
		e := m.staged[batchEnd]
		if e.lsn > limit {
			break
		}
		// Behavior 4: headroom check before popping any record.
		if m.arenaMaxOps > 0 && m.arenaHotOps+len(e.ops) > m.arenaMaxOps {
			if batchEnd == 0 {
				return ApplyResult{
					AppliedThrough:      m.appliedLSN,
					NeedPersistedCommit: limit,
				}
			}
			break
		}
		batchEnd++
	}

	if batchEnd == 0 {
		return ApplyResult{AppliedThrough: m.appliedLSN}
	}

	// Coalesce writes across the entire batch into one key->val map.
	coalesced := make(map[string]string)
	rawOps := 0
	for i := 0; i < batchEnd; i++ {
		e := m.staged[i]
		for _, op := range e.ops {
			coalesced[op.Key] = op.Val
			rawOps++
		}
	}
	if rawOps > len(coalesced) {
		m.applyCoalescedWrites += rawOps - len(coalesced)
	}
	for k, v := range coalesced {
		m.applied[k] = v
	}
	m.arenaHotOps += len(coalesced)
	m.applyBatchCount++

	// Publish outcomes for every record in the batch BEFORE popping from staged.
	var lastApplied uint64
	for i := 0; i < batchEnd; i++ {
		e := m.staged[i]
		if e.hasID {
			m.outcomes[e.id] = e.detError
		}
		m.stagedBytes -= e.size
		lastApplied = e.lsn
	}
	m.staged = m.staged[batchEnd:]
	if lastApplied > m.appliedLSN {
		m.appliedLSN = lastApplied
	}

	return ApplyResult{AppliedThrough: m.appliedLSN}
}

func (m *mapEngine) Truncate(lsn uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()

	keep := m.staged[:0]
	var newBytes int64
	for _, e := range m.staged {
		if e.lsn <= lsn {
			keep = append(keep, e)
			newBytes += e.size
		}
	}
	m.staged = keep
	m.stagedBytes = newBytes

	if m.partialApplyLSN > lsn {
		m.partialApplyLSN = 0
		m.partialResumeIdx = 0
		m.partialAppliedOps = nil
	}
	if lsn == 0 {
		m.partialApplyLSN = 0
		m.partialResumeIdx = 0
		m.partialAppliedOps = nil
		clear(m.applied)
		m.appliedLSN = 0
		m.committedLSN = 0
		m.persistedLSN = 0
		m.ckptLSN = 0
		clear(m.ckptData)
		m.arenaHotOps = 0
		m.spilledThroughLSN = 0
	}
	if m.lastLSN > lsn {
		m.lastLSN = lsn
	}
}

func (m *mapEngine) Bytes() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.stagedBytes
}

func (m *mapEngine) SpillForHeadroom(_ context.Context, persistedLSN uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failNextSpillErr != nil {
		err := m.failNextSpillErr
		m.failNextSpillErr = nil
		return err
	}
	if persistedLSN > m.persistedLSN {
		m.persistedLSN = persistedLSN
	}
	// Free hot arena ops covered by persistedLSN.
	m.arenaHotOps = 0
	m.spillCount++
	if m.appliedLSN > m.spilledThroughLSN && m.appliedLSN <= m.persistedLSN {
		m.spilledThroughLSN = m.appliedLSN
	}
	return nil
}

func (m *mapEngine) Checkpoint(_ context.Context, upTo uint64, persistCommit func(uint64) (uint64, error)) CheckpointResult {
	m.mu.Lock()
	hook := m.onCheckpointHook
	m.mu.Unlock()
	if hook != nil {
		hook()
	}

	m.mu.Lock()
	if len(m.ckptErrQueue) > 0 {
		err := m.ckptErrQueue[0]
		m.ckptErrQueue = m.ckptErrQueue[1:]
		m.mu.Unlock()
		return CheckpointResult{Err: err}
	}
	// Behavior 3: never checkpoint past a partially applied record; defer cleanly.
	if m.partialApplyLSN > 0 {
		m.mu.Unlock()
		return CheckpointResult{Deferred: true}
	}
	if m.deferNextCheckpoints > 0 {
		m.deferNextCheckpoints--
		m.mu.Unlock()
		return CheckpointResult{Deferred: true}
	}

	target := min(upTo, m.appliedLSN)
	if target == 0 || target <= m.ckptLSN {
		covered := m.ckptLSN
		m.mu.Unlock()
		return CheckpointResult{CoveredLSN: covered}
	}
	m.mu.Unlock()

	// Ask runtime to persist commit inside checkpoint cut if needed.
	if persistCommit != nil {
		persisted, err := persistCommit(target)
		if err != nil {
			return CheckpointResult{Err: err}
		}
		if persisted < target {
			target = persisted
		}
	}

	m.mu.Lock()
	if m.partialApplyLSN > 0 {
		m.mu.Unlock()
		return CheckpointResult{Deferred: true}
	}
	if target == 0 || target <= m.ckptLSN {
		covered := m.ckptLSN
		m.mu.Unlock()
		return CheckpointResult{CoveredLSN: covered}
	}
	snap := make(map[string]string, len(m.applied))
	for k, v := range m.applied {
		snap[k] = v
	}
	m.mu.Unlock()

	if err := writeJSONAtomic(m.fs, mapCkptFileName, mapCkptTmpName, mapCkptFile{
		CoveredLSN: target,
		Data:       snap,
	}); err != nil {
		return CheckpointResult{Err: err}
	}

	m.mu.Lock()
	m.ckptLSN = target
	m.ckptData = snap
	m.mu.Unlock()

	return CheckpointResult{CoveredLSN: target}
}

func (m *mapEngine) Recover(_ context.Context) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	raw, err := readFileAll(m.fs, mapCkptFileName)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			m.ckptLSN = 0
			m.ckptData = make(map[string]string)
			m.appliedLSN = 0
			m.applied = make(map[string]string)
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
	m.ckptLSN = ckpt.CoveredLSN
	m.ckptData = make(map[string]string, len(ckpt.Data))
	m.applied = make(map[string]string, len(ckpt.Data))
	for k, v := range ckpt.Data {
		m.ckptData[k] = v
		m.applied[k] = v
	}
	m.appliedLSN = ckpt.CoveredLSN
	if ckpt.CoveredLSN > m.lastLSN {
		m.lastLSN = ckpt.CoveredLSN
	}
	return ckpt.CoveredLSN, nil
}

func (m *mapEngine) WipeLocal() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	_ = m.fs.Remove(mapCkptFileName)
	_ = m.fs.Remove(mapCkptTmpName)
	_ = m.fs.Remove(mapSnapStageFile)
	_ = m.fs.SyncDir()

	m.ckptLSN = 0
	m.ckptData = make(map[string]string)
	m.appliedLSN = 0
	m.applied = make(map[string]string)
	m.staged = nil
	m.stagedBytes = 0
	m.committedLSN = 0
	m.persistedLSN = 0
	m.lastLSN = 0
	m.partialApplyLSN = 0
	m.partialResumeIdx = 0
	m.partialAppliedOps = nil
	m.arenaHotOps = 0
	m.spilledThroughLSN = 0
	return nil
}

func (m *mapEngine) ClassifyError(err error) (ErrorClass, bool) {
	switch {
	case errors.Is(err, errMapFatalStorage):
		return ClassFatalStorage, true
	case errors.Is(err, errMapTransient):
		return ClassTransient, true
	case errors.Is(err, errMapValidation):
		return ClassCallerValidation, true
	case errors.Is(err, sim.ErrInjectedIO), errors.Is(err, sim.ErrNoSpace):
		return ClassFatalStorage, true
	default:
		return ClassNone, false
	}
}

func (m *mapEngine) Close() error {
	m.mu.Lock()
	m.closed = true
	m.mu.Unlock()
	return nil
}

// InstallMarkerStore implementation.

func (m *mapEngine) HasInstallMarker() (bool, error) {
	return fileExists(m.fs, mapInstallMarkerFile), nil
}

func (m *mapEngine) WriteInstallMarker() error {
	m.mu.Lock()
	hook := m.onWriteMarkerHook
	err := m.writeMarkerErr
	m.writeMarkerErr = nil
	m.mu.Unlock()

	if hook != nil {
		hook()
	}
	if err != nil {
		return err
	}
	return writeMarkerFile(m.fs, mapInstallMarkerFile)
}

func (m *mapEngine) RemoveInstallMarker() error {
	m.mu.Lock()
	err := m.removeMarkerErr
	m.removeMarkerErr = nil
	m.mu.Unlock()
	if err != nil {
		return err
	}
	if err := m.fs.Remove(mapInstallMarkerFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return m.fs.SyncDir()
}

// QuarantineMarkerStore implementation.

func (m *mapEngine) HasQuarantineMarker() (bool, error) {
	return fileExists(m.fs, mapQuarMarkerFile), nil
}

func (m *mapEngine) WriteQuarantineMarker() error {
	return writeMarkerFile(m.fs, mapQuarMarkerFile)
}

func (m *mapEngine) RemoveQuarantineMarker() error {
	if err := m.fs.Remove(mapQuarMarkerFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return m.fs.SyncDir()
}

func (m *mapEngine) QuarantineLocal(_, _ uint64) error {
	m.mu.Lock()
	m.quarantineCount++
	m.mu.Unlock()
	_ = m.fs.Remove(mapCkptFileName)
	return m.fs.SyncDir()
}

// LocalDataChecker, MaxPersistedLSNProvider, BackgroundErrorChecker.

func (m *mapEngine) HasLocalData() (bool, error) {
	return fileExists(m.fs, mapCkptFileName), nil
}

func (m *mapEngine) MaxPersistedLSN() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return max(m.ckptLSN, m.spilledThroughLSN)
}

func (m *mapEngine) BackgroundError() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.bgFatalErr
}

// StageSnapshotFiles writes a candidate snapshot cut onto disk during an active
// WipeForInstall -> ResetFromSnapshot cycle.
func (m *mapEngine) StageSnapshotFiles(coveredLSN uint64, data map[string]string, cutValid bool) error {
	copied := make(map[string]string, len(data))
	for k, v := range data {
		copied[k] = v
	}
	return writeJSONAtomic(m.fs, mapSnapStageFile, mapCkptTmpName, mapSnapStage{
		CoveredLSN: coveredLSN,
		CutValid:   cutValid,
		Data:       copied,
	})
}

// VerifyInstalledSnapshot implements SnapshotInstallVerifier.
func (m *mapEngine) VerifyInstalledSnapshot(_ context.Context, expectedLSN uint64) (uint64, error) {
	raw, err := readFileAll(m.fs, mapSnapStageFile)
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

	if err := writeJSONAtomic(m.fs, mapCkptFileName, mapCkptTmpName, mapCkptFile{
		CoveredLSN: st.CoveredLSN,
		Data:       st.Data,
	}); err != nil {
		return 0, err
	}
	_ = m.fs.Remove(mapSnapStageFile)
	_ = m.fs.SyncDir()

	m.mu.Lock()
	m.ckptLSN = st.CoveredLSN
	m.ckptData = make(map[string]string, len(st.Data))
	m.applied = make(map[string]string, len(st.Data))
	for k, v := range st.Data {
		m.ckptData[k] = v
		m.applied[k] = v
	}
	m.appliedLSN = st.CoveredLSN
	m.mu.Unlock()
	return st.CoveredLSN, nil
}

// FileStore helpers for SimFS.

func writeMarkerFile(fs sys.FileStore, name string) error {
	f, err := fs.Open(name)
	if err != nil {
		return err
	}
	if err := f.Truncate(0); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Pwrite([]byte("1\n"), 0); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Fdatasync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return fs.SyncDir()
}

func writeJSONAtomic(fs sys.FileStore, finalName, tmpName string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	f, err := fs.Open(tmpName)
	if err != nil {
		return err
	}
	if err := f.Truncate(0); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Pwrite(data, 0); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Fdatasync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := fs.Rename(tmpName, finalName); err != nil {
		return err
	}
	return fs.SyncDir()
}

func readFileAll(fs sys.FileStore, name string) ([]byte, error) {
	if !fileExists(fs, name) {
		return nil, os.ErrNotExist
	}
	f, err := fs.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sz, err := f.Size()
	if err != nil {
		return nil, err
	}
	buf := make([]byte, sz)
	if sz > 0 {
		if _, err := f.Pread(buf, 0); err != nil {
			return nil, err
		}
	}
	return buf, nil
}

func fileExists(fs sys.FileStore, name string) bool {
	names, err := fs.List()
	if err != nil {
		return false
	}
	for _, n := range names {
		if n == name {
			return true
		}
	}
	return false
}
