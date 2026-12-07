package statestoretest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution/state"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/oklog/ulid/v2"
)

// PauseDeleteRecorder observes pause deletions triggered by RunService.Delete
// so conformance tests verify WithIsMigration skips cascading pause deletion.
type PauseDeleteRecorder = sys.PauseDeleteRecorder

type idemKey struct {
	accountID uuid.UUID
	key       string
}

type emptyIdemKey struct {
	accountID  uuid.UUID
	functionID uuid.UUID
	runID      ulid.ULID
}

type finalizationClaimKey struct {
	accountID   uuid.UUID
	hasExplicit bool
	explicitKey string
	functionID  uuid.UUID
	runID       ulid.ULID
}

type oracleIdem struct {
	runID       ulid.ULID
	isTombstone bool
	expiresAtMS int64
}

type oracleClaim struct {
	token       uint64
	expiresAtMS int64
}

type oracleRun struct {
	metadata   statev2.Metadata
	events     []json.RawMessage
	steps      map[string]json.RawMessage
	stepInputs map[string]json.RawMessage
	stack      []string
	pending    map[string]struct{}
	defers     map[string]statev2.Defer
	deferAgg   int // sum of len(Input) currently stored across all defers
	waits      map[string]statev2.InboxWait
	closed     map[string]string
	answered   map[string]statev2.InboxAnswer // key = inbox + "\x00" + waitID
}

// Oracle is a deterministic, in-memory reference model implementing the full
// statev2.RunService, statev2.FinalizationClaimAdapter, and
// statev2.MetadataSizeIncrementer contracts.
//
// It faithfully encodes every parity edge case from the production Redis and
// Scylla test suites and never calls time.Now() or crypto/rand directly.
type Oracle struct {
	mu           sync.Mutex
	clock        sim.Clock
	rng          *sim.Rand
	pauseDeleter PauseDeleteRecorder

	runs                 map[ulid.ULID]*oracleRun
	idem                 map[idemKey]*oracleIdem
	emptyIdem            map[emptyIdemKey]*oracleIdem
	claims               map[finalizationClaimKey]*oracleClaim
	nextToken            uint64
	runIndexTombstoneTTL time.Duration
}

var (
	_ statev2.RunService               = (*Oracle)(nil)
	_ statev2.FinalizationClaimAdapter = (*Oracle)(nil)
	_ statev2.MetadataSizeIncrementer  = (*Oracle)(nil)
)

// OracleOption configures an Oracle instance.
type OracleOption func(*Oracle)

// WithPauseDeleter attaches a PauseDeleteRecorder invoked on non-migration Delete.
func WithPauseDeleter(pd PauseDeleteRecorder) OracleOption {
	return func(o *Oracle) { o.pauseDeleter = pd }
}

// WithRunIndexTombstoneTTL configures Oracle's empty-idempotency-key tombstone
// expiration to match RunIndex's coarse-second TombstoneTTL window (used when
// fuzzing a standalone Run-only engine without ShardKindIdem).
func WithRunIndexTombstoneTTL(ttl time.Duration) OracleOption {
	return func(o *Oracle) { o.runIndexTombstoneTTL = ttl }
}

// NewOracle constructs a deterministic reference Oracle backed by clock and rng.
func NewOracle(clock sim.Clock, rng *sim.Rand, opts ...OracleOption) *Oracle {
	if clock == nil {
		clock = sim.NewSimClock(time.Time{})
	}
	if rng == nil {
		rng = sim.NewRand(1)
	}
	o := &Oracle{
		clock:     clock,
		rng:       rng,
		runs:      make(map[ulid.ULID]*oracleRun),
		idem:      make(map[idemKey]*oracleIdem),
		emptyIdem: make(map[emptyIdemKey]*oracleIdem),
		claims:    make(map[finalizationClaimKey]*oracleClaim),
	}
	for _, opt := range opts {
		opt(o)
	}
	return o
}

// ResourceStats implements sim.ConservationReporter for Oracle self-testing.
func (o *Oracle) ResourceStats() sim.ResourceStats {
	o.mu.Lock()
	defer o.mu.Unlock()
	return sim.ResourceStats{LiveRuns: int64(len(o.runs))}
}

func (o *Oracle) nowMS() int64 { return o.clock.NowMS() }

func (o *Oracle) getActiveIdemLocked(k idemKey, nowMS int64) *oracleIdem {
	entry, ok := o.idem[k]
	if !ok {
		return nil
	}
	if nowMS >= entry.expiresAtMS {
		delete(o.idem, k)
		return nil
	}
	return entry
}

func (o *Oracle) getActiveEmptyIdemLocked(k emptyIdemKey, nowMS int64) *oracleIdem {
	entry, ok := o.emptyIdem[k]
	if !ok {
		return nil
	}
	if o.runIndexTombstoneTTL > 0 && entry.isTombstone {
		if nowMS/1000 >= entry.expiresAtMS/1000 {
			delete(o.emptyIdem, k)
			return nil
		}
		return entry
	}
	if nowMS >= entry.expiresAtMS {
		delete(o.emptyIdem, k)
		return nil
	}
	return entry
}

func (o *Oracle) Create(ctx context.Context, s statev2.CreateState) (statev2.State, error) {
	if len(s.Events) > 0 && s.SerializedEvents.Len() > 0 {
		return statev2.State{}, errors.New("sim oracle: CreateState must not specify both Events and SerializedEvents")
	}
	eventsCopy, eventSize, err := normalizeEvents(s.MaterializeEvents())
	if err != nil {
		return statev2.State{}, err
	}

	o.mu.Lock()
	defer o.mu.Unlock()

	nowMS := o.nowMS()
	id := s.Metadata.ID
	key := s.Metadata.Config.Idempotency

	var (
		ik                  idemKey
		ek                  emptyIdemKey
		needInsertIdem      bool
		needInsertEmptyIdem bool
	)

	if key != "" {
		ik = idemKey{accountID: id.Tenant.AccountID, key: key}
		if existing := o.getActiveIdemLocked(ik, nowMS); existing != nil {
			if existing.isTombstone {
				tombMD := cloneMetadata(s.Metadata)
				tombMD.ID.RunID = existing.runID
				return statev2.State{Metadata: tombMD}, state.ErrIdentifierTombstone
			}
			// If the run actually exists, return it (preserving existing run untouched).
			if run, ok := o.runs[existing.runID]; ok {
				return o.buildStateLocked(run), state.ErrIdentifierExists
			}
			// Phantom idempotency claim recovery (matching scylladb/write.go:55-68):
			// claim points to a missing run, so create under the existing RunID.
			id.RunID = existing.runID
			s.Metadata.ID.RunID = existing.runID
		} else {
			needInsertIdem = true
		}
	} else {
		ek = emptyIdemKey{
			accountID:  id.Tenant.AccountID,
			functionID: id.FunctionID,
			runID:      id.RunID,
		}
		if existing := o.getActiveEmptyIdemLocked(ek, nowMS); existing != nil {
			if existing.isTombstone {
				tombMD := cloneMetadata(s.Metadata)
				tombMD.ID.RunID = existing.runID
				return statev2.State{Metadata: tombMD}, state.ErrIdentifierTombstone
			}
			if run, ok := o.runs[existing.runID]; ok {
				return o.buildStateLocked(run), state.ErrIdentifierExists
			}
		} else {
			needInsertEmptyIdem = true
		}
	}

	if existingRun, exists := o.runs[id.RunID]; exists {
		return o.buildStateLocked(existingRun), state.ErrIdentifierExists
	}

	md := cloneMetadata(s.Metadata)
	md.ID = id
	md.Config.StartedAt = truncateMS(md.Config.StartedAt)
	md.Config.ScheduledAt = truncateMS(md.Config.ScheduledAt)

	steps := make(map[string]json.RawMessage, len(s.Steps))
	stepInputs := make(map[string]json.RawMessage, len(s.StepInputs))
	stack := make([]string, 0, len(s.Steps))

	stateSize := eventSize
	for _, st := range s.StepInputs {
		raw, err := json.Marshal(st.Data)
		if err != nil {
			return statev2.State{}, fmt.Errorf("sim oracle: marshal step input: %w", err)
		}
		if prev, dup := stepInputs[st.ID]; dup {
			stateSize -= len(prev)
		}
		stepInputs[st.ID] = raw
		stateSize += len(raw)
	}
	for _, st := range s.Steps {
		raw, err := json.Marshal(st.Data)
		if err != nil {
			return statev2.State{}, fmt.Errorf("sim oracle: marshal step: %w", err)
		}
		if prev, dup := steps[st.ID]; dup {
			stateSize -= len(prev)
		} else {
			if prevIn, hadInput := stepInputs[st.ID]; hadInput {
				stateSize -= len(prevIn)
			}
			stack = append(stack, st.ID)
		}
		steps[st.ID] = raw
		stateSize += len(raw)
	}

	md.Metrics.EventSize = eventSize
	md.Metrics.StepCount = len(steps)
	md.Metrics.StateSize = stateSize
	md.Metrics.MetadataSizeLoaded = md.Metrics.MetadataSize
	md.Stack = append([]string{}, stack...)

	run := &oracleRun{
		metadata:   md,
		events:     eventsCopy,
		steps:      steps,
		stepInputs: stepInputs,
		stack:      stack,
		pending:    make(map[string]struct{}),
		defers:     make(map[string]statev2.Defer),
		waits:      make(map[string]statev2.InboxWait),
		closed:     make(map[string]string),
		answered:   make(map[string]statev2.InboxAnswer),
	}
	// Commit run and idempotency entry atomically only after all validation and marshaling succeed.
	o.runs[id.RunID] = run
	if needInsertIdem {
		o.idem[ik] = &oracleIdem{
			runID:       id.RunID,
			isTombstone: false,
			expiresAtMS: nowMS + consts.FunctionIdempotencyPeriod.Milliseconds(),
		}
	} else if needInsertEmptyIdem {
		o.emptyIdem[ek] = &oracleIdem{
			runID:       id.RunID,
			isTombstone: false,
			expiresAtMS: nowMS + consts.FunctionIdempotencyPeriod.Milliseconds(),
		}
	}
	return o.buildStateLocked(run), nil
}

func (o *Oracle) Delete(ctx context.Context, id statev2.ID, opts ...statev2.DeleteOption) error {
	dopts := statev2.ApplyDeleteOpts(opts)

	o.mu.Lock()
	run, ok := o.runs[id.RunID]
	if ok {
		nowMS := o.nowMS()
		acctID := run.metadata.ID.Tenant.AccountID
		// Tombstone every active idempotency entry pointing to id.RunID (including
		// original keys retained when Migrate overwrote Config.Idempotency) so a
		// deleted run can never be resurrected via phantom claim recovery.
		for ik := range o.idem {
			if ik.accountID != acctID {
				continue
			}
			if existing := o.getActiveIdemLocked(ik, nowMS); existing != nil && existing.runID == id.RunID {
				existing.isTombstone = true
			}
		}
		ek := emptyIdemKey{
			accountID:  acctID,
			functionID: run.metadata.ID.FunctionID,
			runID:      id.RunID,
		}
		if o.runIndexTombstoneTTL > 0 {
			delSec := nowMS / 1000
			ttlSec := int64(o.runIndexTombstoneTTL / time.Second)
			o.emptyIdem[ek] = &oracleIdem{
				runID:       id.RunID,
				isTombstone: true,
				expiresAtMS: (delSec + ttlSec) * 1000,
			}
		} else if existing := o.getActiveEmptyIdemLocked(ek, nowMS); existing != nil && existing.runID == id.RunID {
			existing.isTombstone = true
		}
		delete(o.runs, id.RunID)
	}
	pd := o.pauseDeleter
	o.mu.Unlock()

	if !dopts.IsMigration && pd != nil {
		return pd.DeletePausesForRun(ctx, id.RunID, id.Tenant.EnvID)
	}
	return nil
}

func (o *Oracle) Exists(ctx context.Context, id statev2.ID) (bool, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	_, ok := o.runs[id.RunID]
	return ok, nil
}

func (o *Oracle) LookupIdempotency(ctx context.Context, id statev2.ID, key string) (*statev2.IdempotencyEntry, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if key == "" {
		return nil, nil
	}
	ik := idemKey{accountID: id.Tenant.AccountID, key: key}
	entry := o.getActiveIdemLocked(ik, o.nowMS())
	if entry == nil {
		return nil, nil
	}
	return &statev2.IdempotencyEntry{
		RunID:       entry.runID,
		IsTombstone: entry.isTombstone,
	}, nil
}

func (o *Oracle) UpdateMetadata(ctx context.Context, id statev2.ID, config statev2.MutableConfig) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	run, ok := o.runs[id.RunID]
	if !ok {
		return statev2.ErrRunNotFound
	}
	run.metadata.Config.RequestVersion = config.RequestVersion
	run.metadata.Config.ForceStepPlan = config.ForceStepPlan
	if run.metadata.Config.StartedAt.IsZero() && !config.StartedAt.IsZero() {
		run.metadata.Config.StartedAt = truncateMS(config.StartedAt)
	}
	if config.HasAI {
		run.metadata.Config.HasAI = true
	}
	return nil
}

func (o *Oracle) IncrementMetadataSize(ctx context.Context, id statev2.ID, delta int) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	run, ok := o.runs[id.RunID]
	if !ok {
		// Intentional no-orphan-key contract (unlike legacy Redis HINCRBY, we
		// refuse to materialize a metadata hash for a missing/deleted run).
		return statev2.ErrRunNotFound
	}
	// Match Redis HINCRBY signed accumulation without clamping negative totals.
	run.metadata.Metrics.MetadataSize += delta
	return nil
}

func (o *Oracle) SaveStep(ctx context.Context, id statev2.ID, stepID string, data []byte) (bool, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	run, ok := o.runs[id.RunID]
	if !ok {
		return false, statev2.ErrRunNotFound
	}
	if existing, exists := run.steps[stepID]; exists {
		if bytes.Equal(existing, data) {
			return len(run.pending) > 0, statev2.ErrIdempotentResponse
		}
		return false, statev2.ErrDuplicateResponse
	}

	cp := append([]byte(nil), data...)
	run.steps[stepID] = cp
	run.stack = append(run.stack, stepID)
	delete(run.pending, stepID)

	deltaSize := len(cp)
	if prevIn, hadInput := run.stepInputs[stepID]; hadInput {
		deltaSize -= len(prevIn)
	}
	run.metadata.Metrics.StateSize += deltaSize
	run.metadata.Metrics.StepCount++
	if mdDelta := state.MetadataSizeDeltaFromContext(ctx); mdDelta > 0 {
		run.metadata.Metrics.MetadataSize += mdDelta
	}
	return len(run.pending) > 0, nil
}

func (o *Oracle) SavePending(ctx context.Context, id statev2.ID, pending []string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	run, ok := o.runs[id.RunID]
	if !ok {
		return nil
	}
	next := make(map[string]struct{}, len(pending))
	for _, p := range pending {
		next[p] = struct{}{}
	}
	run.pending = next
	return nil
}

func (o *Oracle) ConsumePause(ctx context.Context, p state.Pause, opts state.ConsumePauseOpts) (state.ConsumePauseResult, error) {
	if p.DataKey == "" {
		return state.ConsumePauseResult{DidConsume: true}, nil
	}
	var raw []byte
	if b, ok := opts.Data.([]byte); ok && json.Valid(b) {
		raw = b
	} else {
		var err error
		raw, err = json.Marshal(opts.Data)
		if err != nil {
			return state.ConsumePauseResult{}, fmt.Errorf("sim oracle: marshal pause data: %w", err)
		}
	}
	id := statev2.IDFromPause(p)
	hasPending, err := o.SaveStep(ctx, id, p.DataKey, raw)
	switch {
	case err == nil:
		return state.ConsumePauseResult{DidConsume: true, HasPendingSteps: hasPending}, nil
	case errors.Is(err, statev2.ErrIdempotentResponse):
		return state.ConsumePauseResult{DidConsume: true, HasPendingSteps: hasPending}, nil
	case errors.Is(err, statev2.ErrDuplicateResponse):
		return state.ConsumePauseResult{DidConsume: false, HasPendingSteps: false}, nil
	default:
		return state.ConsumePauseResult{}, err
	}
}

func (o *Oracle) Migrate(ctx context.Context, s statev2.MigrateState) error {
	eventsCopy, eventSize, err := normalizeEvents(s.Events)
	if err != nil {
		return fmt.Errorf("sim oracle: migrate events: %w", err)
	}

	o.mu.Lock()
	defer o.mu.Unlock()

	md := cloneMetadata(s.Metadata)
	md.Config.StartedAt = truncateMS(md.Config.StartedAt)
	md.Config.ScheduledAt = truncateMS(md.Config.ScheduledAt)

	steps := make(map[string]json.RawMessage, len(s.Steps))
	for k, v := range s.Steps {
		steps[k] = append([]byte(nil), v...)
	}
	stepInputs := make(map[string]json.RawMessage, len(s.StepInputs))
	for k, v := range s.StepInputs {
		stepInputs[k] = append([]byte(nil), v...)
	}
	stack := append([]string{}, s.Stack...)
	pending := make(map[string]struct{}, len(s.PendingSteps))
	for _, p := range s.PendingSteps {
		pending[p] = struct{}{}
	}
	defers := make(map[string]statev2.Defer, len(s.Defers))
	deferAgg := 0
	for k, d := range s.Defers {
		dc := cloneDefer(d)
		if dc.HashedID == "" {
			dc.HashedID = k
		}
		defers[k] = dc
		deferAgg += len(dc.Input)
	}
	waits := make(map[string]statev2.InboxWait, len(s.InboxWaits.Waits))
	for _, w := range s.InboxWaits.Waits {
		waits[w.Inbox] = cloneInboxWait(w)
	}
	closed := make(map[string]string, len(s.InboxWaits.Closed))
	for _, inbox := range s.InboxWaits.Closed {
		closed[inbox] = "1"
	}
	answered := make(map[string]statev2.InboxAnswer, len(s.InboxWaits.Answered))
	for _, a := range s.InboxWaits.Answered {
		answered[answerKey(a.Inbox, a.WaitID)] = a
	}

	computedStateSize := eventSize
	for k, v := range stepInputs {
		if _, hasOut := steps[k]; !hasOut {
			computedStateSize += len(v)
		}
	}
	for _, v := range steps {
		computedStateSize += len(v)
	}
	if md.Metrics.EventSize == 0 && len(eventsCopy) > 0 {
		md.Metrics.EventSize = eventSize
	}
	if md.Metrics.StepCount == 0 && len(steps) > 0 {
		md.Metrics.StepCount = len(steps)
	}
	if md.Metrics.StateSize == 0 && (len(eventsCopy) > 0 || len(steps) > 0 || len(stepInputs) > 0) {
		md.Metrics.StateSize = computedStateSize
	}
	md.Metrics.MetadataSizeLoaded = md.Metrics.MetadataSize
	md.Stack = append([]string{}, stack...)

	o.runs[md.ID.RunID] = &oracleRun{
		metadata:   md,
		events:     eventsCopy,
		steps:      steps,
		stepInputs: stepInputs,
		stack:      stack,
		pending:    pending,
		defers:     defers,
		deferAgg:   deferAgg,
		waits:      waits,
		closed:     closed,
		answered:   answered,
	}
	if key := md.Config.Idempotency; key != "" {
		ik := idemKey{accountID: md.ID.Tenant.AccountID, key: key}
		nowMS := o.nowMS()
		if o.getActiveIdemLocked(ik, nowMS) == nil {
			o.idem[ik] = &oracleIdem{
				runID:       md.ID.RunID,
				isTombstone: false,
				expiresAtMS: nowMS + consts.FunctionIdempotencyPeriod.Milliseconds(),
			}
		}
	}
	return nil
}

// --- StateLoader ---

func (o *Oracle) LoadMetadata(ctx context.Context, id statev2.ID, opts ...statev2.LoadMetadataOption) (statev2.Metadata, error) {
	lopts := statev2.ApplyLoadMetadataOpts(opts)
	o.mu.Lock()
	defer o.mu.Unlock()
	run, ok := o.runs[id.RunID]
	if !ok {
		return statev2.Metadata{}, statev2.ErrRunNotFound
	}
	md := cloneMetadata(run.metadata)
	md.Metrics.MetadataSizeLoaded = md.Metrics.MetadataSize
	if lopts.OmitStackAndStepMetrics {
		md.Stack = nil
		md.Metrics.StepCount = 0
		md.Metrics.StateSize = 0
	} else {
		md.Stack = append([]string{}, run.stack...)
	}
	return md, nil
}

func (o *Oracle) LoadEvents(ctx context.Context, id statev2.ID) ([]json.RawMessage, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	run, ok := o.runs[id.RunID]
	if !ok {
		return nil, state.ErrEventNotFound
	}
	return cloneRawSlice(run.events), nil
}

func (o *Oracle) LoadSteps(ctx context.Context, id statev2.ID) (map[string]json.RawMessage, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	run, ok := o.runs[id.RunID]
	if !ok {
		return map[string]json.RawMessage{}, nil
	}
	return o.mergedStepsLocked(run), nil
}

func (o *Oracle) LoadStepInputs(ctx context.Context, id statev2.ID) (map[string]json.RawMessage, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	run, ok := o.runs[id.RunID]
	if !ok {
		return map[string]json.RawMessage{}, nil
	}
	out := make(map[string]json.RawMessage, len(run.stepInputs))
	for k, v := range run.stepInputs {
		out[k] = append([]byte(nil), v...)
	}
	return out, nil
}

func (o *Oracle) LoadStepsWithIDs(ctx context.Context, id statev2.ID, stepIDs []string) (map[string]json.RawMessage, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make(map[string]json.RawMessage)
	run, ok := o.runs[id.RunID]
	if !ok || len(stepIDs) == 0 {
		return out, nil
	}
	for _, sid := range stepIDs {
		if v, exists := run.steps[sid]; exists {
			out[sid] = append([]byte(nil), v...)
		}
	}
	return out, nil
}

func (o *Oracle) LoadStack(ctx context.Context, id statev2.ID) ([]string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	run, ok := o.runs[id.RunID]
	if !ok {
		return []string{}, nil
	}
	return append([]string{}, run.stack...), nil
}

func (o *Oracle) LoadPending(ctx context.Context, id statev2.ID) ([]string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	run, ok := o.runs[id.RunID]
	if !ok {
		return []string{}, nil
	}
	out := make([]string, 0, len(run.pending))
	for p := range run.pending {
		out = append(out, p)
	}
	sort.Strings(out)
	return out, nil
}

func (o *Oracle) LoadState(ctx context.Context, id statev2.ID) (statev2.State, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	run, ok := o.runs[id.RunID]
	if !ok {
		return statev2.State{}, statev2.ErrRunNotFound
	}
	return o.buildStateLocked(run), nil
}

// --- Defers ---

func (o *Oracle) SaveDefer(ctx context.Context, id statev2.ID, d statev2.Defer) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	run, ok := o.runs[id.RunID]
	if !ok {
		return statev2.ErrRunNotFound
	}
	// Dup check FIRST (before count or aggregate caps).
	if _, exists := run.defers[d.HashedID]; exists {
		return nil
	}
	if len(run.defers) >= consts.MaxDefersPerRun {
		return statev2.ErrDeferLimitExceeded
	}
	if len(d.Input) > 0 && run.deferAgg+len(d.Input) > consts.MaxDeferInputAggregateSize {
		// Persist a Rejected sentinel consuming 1 count slot, 0 input bytes, nil Meta.
		run.defers[d.HashedID] = statev2.Defer{
			FnSlug:         d.FnSlug,
			HashedID:       d.HashedID,
			ScheduleStatus: enums.DeferStatusRejected,
		}
		return statev2.ErrDeferInputAggregateExceeded
	}
	dc := cloneDefer(d)
	run.defers[d.HashedID] = dc
	run.deferAgg += len(dc.Input)
	return nil
}

func (o *Oracle) SetDeferStatus(ctx context.Context, id statev2.ID, hashedID string, status enums.DeferStatus) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	run, ok := o.runs[id.RunID]
	if !ok {
		return statev2.ErrRunNotFound
	}
	d, exists := run.defers[hashedID]
	if !exists {
		return fmt.Errorf("defer not found for hashedID %q", hashedID)
	}
	d.ScheduleStatus = status
	if status == enums.DeferStatusAborted {
		run.deferAgg -= len(d.Input)
		d.Input = nil // Preserves d.Meta!
	}
	run.defers[hashedID] = d
	return nil
}

func (o *Oracle) SaveRejectedDefer(ctx context.Context, id statev2.ID, fnSlug string, hashedID string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	run, ok := o.runs[id.RunID]
	if !ok {
		return statev2.ErrRunNotFound
	}
	if _, exists := run.defers[hashedID]; exists {
		return nil
	}
	if len(run.defers) >= consts.MaxDefersPerRun {
		return statev2.ErrDeferLimitExceeded
	}
	run.defers[hashedID] = statev2.Defer{
		FnSlug:         fnSlug,
		HashedID:       hashedID,
		ScheduleStatus: enums.DeferStatusRejected,
	}
	return nil
}

func (o *Oracle) LoadDefers(ctx context.Context, id statev2.ID) (map[string]statev2.Defer, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make(map[string]statev2.Defer)
	run, ok := o.runs[id.RunID]
	if !ok {
		return out, nil
	}
	for k, d := range run.defers {
		out[k] = cloneDefer(d)
	}
	return out, nil
}

func (o *Oracle) LoadDefersMeta(ctx context.Context, id statev2.ID) (map[string]statev2.DeferMeta, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make(map[string]statev2.DeferMeta)
	run, ok := o.runs[id.RunID]
	if !ok {
		return out, nil
	}
	for k, d := range run.defers {
		var metaCopy json.RawMessage
		if len(d.Meta) > 0 {
			metaCopy = append([]byte(nil), d.Meta...)
		}
		out[k] = statev2.DeferMeta{
			FnSlug:         d.FnSlug,
			HashedID:       d.HashedID,
			ScheduleStatus: d.ScheduleStatus,
			Meta:           metaCopy,
		}
	}
	return out, nil
}

// --- Inbox ---

func (o *Oracle) SaveInboxMessage(ctx context.Context, id statev2.ID, msg statev2.InboxMessage) (*statev2.InboxWake, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	run, ok := o.runs[id.RunID]
	if !ok {
		return nil, statev2.ErrRunNotFound
	}
	if _, isClosed := run.closed[msg.Inbox]; isClosed {
		return nil, statev2.ErrInboxClosed
	}
	if existing, exists := run.steps[msg.StepID]; exists {
		if !bytes.Equal(existing, msg.Value) {
			return nil, statev2.ErrDuplicateResponse
		}
		// Idempotent: write nothing, still evaluate wait below.
	} else {
		if msg.MaxSteps > 0 && run.metadata.Metrics.StepCount >= msg.MaxSteps {
			return nil, statev2.ErrInboxStepsFull
		}
		if msg.MaxStateSize > 0 && run.metadata.Metrics.StateSize+len(msg.Value) > msg.MaxStateSize {
			return nil, statev2.ErrInboxStateFull
		}
		cp := append([]byte(nil), msg.Value...)
		run.steps[msg.StepID] = cp
		run.stack = append(run.stack, msg.StepID)
		run.metadata.Metrics.StepCount++
		run.metadata.Metrics.StateSize += len(cp)
	}

	wait, hasWait := run.waits[msg.Inbox]
	if !hasWait {
		return nil, nil
	}
	if wait.Batch != nil {
		cut := inboxCut(run.stack, run.steps, msg.Inbox, wait.Seen, wait.Batch.Max)
		if cut == "" {
			return nil, nil
		}
		saveInboxCut(run, wait.ID, cut)
	} else {
		one := 1
		if inboxCut(run.stack, run.steps, msg.Inbox, wait.Seen, &one) == "" {
			return nil, nil
		}
	}
	delete(run.pending, wait.ID)
	return &statev2.InboxWake{
		Wait:        cloneInboxWait(wait),
		MessageStep: msg.StepID,
		HasPending:  len(run.pending) > 0,
	}, nil
}

func (o *Oracle) RecordInboxWait(ctx context.Context, id statev2.ID, wait statev2.InboxWait) (*statev2.InboxWake, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	run, ok := o.runs[id.RunID]
	if !ok {
		return nil, statev2.ErrRunNotFound
	}
	if _, isClosed := run.closed[wait.Inbox]; isClosed {
		delete(run.pending, wait.ID)
		return &statev2.InboxWake{
			Wait:       cloneInboxWait(wait),
			Closed:     true,
			HasPending: len(run.pending) > 0,
		}, nil
	}
	if wait.ParallelCoalesceKey != "" {
		if _, inPending := run.pending[wait.ID]; !inPending {
			if wait.Batch != nil {
				if _, saved := run.steps[wait.ID]; saved {
					return &statev2.InboxWake{
						Wait:       cloneInboxWait(wait),
						HasPending: len(run.pending) > 0,
					}, nil
				}
			} else if ans, ok := run.answered[answerKey(wait.Inbox, wait.ID)]; ok {
				return &statev2.InboxWake{
					Wait:        cloneInboxWait(wait),
					MessageStep: ans.MessageStep,
					HasPending:  len(run.pending) > 0,
				}, nil
			}
			return &statev2.InboxWake{
				Wait:  cloneInboxWait(wait),
				Ended: true,
			}, nil
		}
	}

	run.waits[wait.Inbox] = cloneInboxWait(wait)
	if wait.Batch != nil {
		cut := inboxCut(run.stack, run.steps, wait.Inbox, wait.Seen, wait.Batch.Max)
		if cut == "" && wait.Batch.Unread {
			cut = inboxCut(run.stack, run.steps, wait.Inbox, "", nil)
		}
		if wait.Batch.Drain || wait.Batch.Unread || cut != "" {
			saveInboxCut(run, wait.ID, cut)
			delete(run.pending, wait.ID)
			return &statev2.InboxWake{
				Wait:       cloneInboxWait(wait),
				HasPending: len(run.pending) > 0,
			}, nil
		}
		return nil, nil
	}

	one := 1
	first := inboxCut(run.stack, run.steps, wait.Inbox, wait.Seen, &one)
	if first != "" {
		run.answered[answerKey(wait.Inbox, wait.ID)] = statev2.InboxAnswer{
			Inbox:       wait.Inbox,
			WaitID:      wait.ID,
			MessageStep: first,
		}
		delete(run.pending, wait.ID)
		return &statev2.InboxWake{
			Wait:        cloneInboxWait(wait),
			MessageStep: first,
			HasPending:  len(run.pending) > 0,
		}, nil
	}
	return nil, nil
}

func (o *Oracle) TimeoutInboxWait(ctx context.Context, id statev2.ID, inbox string, waitID string, data []byte) (*statev2.InboxWake, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	run, ok := o.runs[id.RunID]
	if !ok {
		return nil, nil
	}
	wait, exists := run.waits[inbox]
	if !exists || wait.ID != waitID {
		return nil, nil
	}
	if _, saved := run.steps[waitID]; !saved {
		cp := append([]byte(nil), data...)
		run.steps[waitID] = cp
		run.stack = append(run.stack, waitID)
		run.metadata.Metrics.StepCount++
		run.metadata.Metrics.StateSize += len(cp)
	}
	delete(run.pending, waitID)
	return &statev2.InboxWake{
		Wait:       cloneInboxWait(wait),
		TimedOut:   true,
		HasPending: len(run.pending) > 0,
	}, nil
}

func (o *Oracle) CloseInbox(ctx context.Context, id statev2.ID, closing statev2.InboxClose) (*statev2.InboxWake, bool, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	run, ok := o.runs[id.RunID]
	if !ok {
		return nil, false, statev2.ErrRunNotFound
	}
	if _, saved := run.steps[closing.StepID]; !saved {
		saveInboxCut(run, closing.StepID, inboxCut(run.stack, run.steps, closing.Inbox, "", nil))
	}
	delete(run.pending, closing.StepID)
	run.closed[closing.Inbox] = closing.StepID

	if wait, hasWait := run.waits[closing.Inbox]; hasWait {
		delete(run.pending, wait.ID)
		hasPending := len(run.pending) > 0
		return &statev2.InboxWake{
			Wait:       cloneInboxWait(wait),
			Closed:     true,
			HasPending: hasPending,
		}, hasPending, nil
	}
	return nil, len(run.pending) > 0, nil
}

func (o *Oracle) DeleteInboxWait(ctx context.Context, id statev2.ID, inbox string, waitID string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	run, ok := o.runs[id.RunID]
	if !ok {
		return nil
	}
	delete(run.answered, answerKey(inbox, waitID))
	if wait, exists := run.waits[inbox]; exists && wait.ID == waitID {
		delete(run.waits, inbox)
	}
	return nil
}

func (o *Oracle) LoadInboxWaits(ctx context.Context, id statev2.ID) (statev2.InboxWaitSet, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	run, ok := o.runs[id.RunID]
	if !ok {
		return statev2.InboxWaitSet{}, nil
	}
	waits := make([]statev2.InboxWait, 0, len(run.waits))
	for _, w := range run.waits {
		waits = append(waits, cloneInboxWait(w))
	}
	sort.Slice(waits, func(i, j int) bool { return waits[i].Inbox < waits[j].Inbox })

	closed := make([]string, 0, len(run.closed))
	for inbox := range run.closed {
		closed = append(closed, inbox)
	}
	sort.Strings(closed)

	answered := make([]statev2.InboxAnswer, 0, len(run.answered))
	for _, a := range run.answered {
		answered = append(answered, a)
	}
	sort.Slice(answered, func(i, j int) bool {
		if answered[i].Inbox != answered[j].Inbox {
			return answered[i].Inbox < answered[j].Inbox
		}
		return answered[i].WaitID < answered[j].WaitID
	})

	return statev2.InboxWaitSet{
		Waits:    waits,
		Closed:   closed,
		Answered: answered,
	}, nil
}

// --- FinalizationClaimAdapter ---

func (o *Oracle) ClaimFinalization(ctx context.Context, md statev2.Metadata) (statev2.FinalizationClaim, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	nowMS := o.nowMS()
	var key finalizationClaimKey
	if md.Config.Idempotency != "" {
		key = finalizationClaimKey{
			accountID:   md.ID.Tenant.AccountID,
			hasExplicit: true,
			explicitKey: md.Config.Idempotency,
		}
	} else {
		key = finalizationClaimKey{
			accountID:   md.ID.Tenant.AccountID,
			hasExplicit: false,
			functionID:  md.ID.FunctionID,
			runID:       md.ID.RunID,
		}
	}
	if existing, ok := o.claims[key]; ok {
		if nowMS < existing.expiresAtMS {
			return statev2.NewFinalizationClaim(false, nil), nil
		}
		delete(o.claims, key)
	}
	o.nextToken++
	token := o.nextToken
	o.claims[key] = &oracleClaim{
		token:       token,
		expiresAtMS: nowMS + consts.FunctionIdempotencyPeriod.Milliseconds(),
	}
	release := func(ctx context.Context) error {
		o.mu.Lock()
		defer o.mu.Unlock()
		// Token-fenced compare-and-delete: late Release must never delete a newer claim.
		if cur, ok := o.claims[key]; ok && cur.token == token {
			delete(o.claims, key)
		}
		return nil
	}
	return statev2.NewFinalizationClaim(true, release), nil
}

// --- Internal helpers ---

func (o *Oracle) mergedStepsLocked(run *oracleRun) map[string]json.RawMessage {
	out := make(map[string]json.RawMessage, len(run.stepInputs)+len(run.steps))
	for k, rawIn := range run.stepInputs {
		inBytes := rawIn
		if len(inBytes) == 0 {
			inBytes = []byte("null")
		}
		wrapped := make([]byte, 0, len(inBytes)+10)
		wrapped = append(wrapped, `{"input":`...)
		wrapped = append(wrapped, inBytes...)
		wrapped = append(wrapped, '}')
		out[k] = wrapped
	}
	for k, rawOut := range run.steps {
		out[k] = append([]byte(nil), rawOut...)
	}
	return out
}

func (o *Oracle) buildStateLocked(run *oracleRun) statev2.State {
	md := cloneMetadata(run.metadata)
	md.Stack = append([]string{}, run.stack...)
	md.Metrics.MetadataSizeLoaded = md.Metrics.MetadataSize
	return statev2.State{
		Metadata: md,
		Events:   cloneRawSlice(run.events),
		Steps:    o.mergedStepsLocked(run),
	}
}

func inboxCut(stack []string, steps map[string]json.RawMessage, inbox, seen string, max *int) string {
	startIdx := 0
	if seen != "" {
		for i := len(stack) - 1; i >= 0; i-- {
			if stack[i] == seen {
				startIdx = i + 1
				break
			}
		}
	}
	if max == nil {
		for i := len(stack) - 1; i >= startIdx; i-- {
			if isInboxMessageStep(steps[stack[i]], inbox) {
				return stack[i]
			}
		}
		return ""
	}
	if *max <= 0 {
		return ""
	}
	last := ""
	count := 0
	for i := startIdx; i < len(stack); i++ {
		if isInboxMessageStep(steps[stack[i]], inbox) {
			last = stack[i]
			count++
			if count >= *max {
				return last
			}
		}
	}
	return last
}

func isInboxMessageStep(raw json.RawMessage, inbox string) bool {
	if len(raw) == 0 {
		return false
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return false
	}
	v, ok := obj["inngest/inbox"]
	if !ok {
		return false
	}
	var s string
	if err := json.Unmarshal(v, &s); err != nil {
		return false
	}
	return s == inbox
}

func saveInboxCut(run *oracleRun, stepID, cut string) {
	if _, exists := run.steps[stepID]; exists {
		return
	}
	var val []byte
	if cut == "" {
		val = []byte(`{"cut":null}`)
	} else {
		val, _ = json.Marshal(struct {
			Cut string `json:"cut"`
		}{Cut: cut})
	}
	run.steps[stepID] = val
	run.stack = append(run.stack, stepID)
	run.metadata.Metrics.StepCount++
	run.metadata.Metrics.StateSize += len(val)
}

func answerKey(inbox, waitID string) string {
	return inbox + "\x00" + waitID
}

func truncateMS(t time.Time) time.Time {
	if t.IsZero() {
		return time.Time{}
	}
	return time.UnixMilli(t.UnixMilli()).UTC()
}

func normalizeEvents(in []json.RawMessage) ([]json.RawMessage, int, error) {
	if len(in) == 0 {
		return []json.RawMessage{}, 2, nil
	}
	normalized := make([]json.RawMessage, len(in))
	eventSize := 2 + len(in) - 1 // '[' + ']' + commas
	for i, raw := range in {
		if len(raw) == 0 || !json.Valid(raw) {
			return nil, 0, fmt.Errorf("sim oracle: invalid or empty event[%d]", i)
		}
		cp := make([]byte, len(raw))
		copy(cp, raw)
		normalized[i] = cp
		eventSize += len(cp)
	}
	return normalized, eventSize, nil
}

func cloneRawSlice(in []json.RawMessage) []json.RawMessage {
	if in == nil {
		return nil
	}
	out := make([]json.RawMessage, len(in))
	for i, b := range in {
		if b != nil {
			out[i] = append([]byte(nil), b...)
		}
	}
	return out
}

func cloneDefer(d statev2.Defer) statev2.Defer {
	out := d
	if len(d.Input) > 0 {
		out.Input = append([]byte(nil), d.Input...)
	} else {
		out.Input = nil
	}
	if len(d.Meta) > 0 {
		out.Meta = append([]byte(nil), d.Meta...)
	} else {
		out.Meta = nil
	}
	return out
}

func cloneInboxWait(w statev2.InboxWait) statev2.InboxWait {
	out := w
	if w.Batch != nil {
		b := *w.Batch
		if b.Max != nil {
			m := *b.Max
			b.Max = &m
		}
		out.Batch = &b
	}
	if w.MaxAttempts != nil {
		ma := *w.MaxAttempts
		out.MaxAttempts = &ma
	}
	return out
}

func cloneMetadata(md statev2.Metadata) statev2.Metadata {
	out := statev2.Metadata{
		ID: md.ID,
		Metrics: statev2.RunMetrics{
			StateSize:          md.Metrics.StateSize,
			EventSize:          md.Metrics.EventSize,
			StepCount:          md.Metrics.StepCount,
			MetadataSize:       md.Metrics.MetadataSize,
			MetadataSizeLoaded: md.Metrics.MetadataSizeLoaded,
		},
	}
	if md.Stack != nil {
		out.Stack = append([]string{}, md.Stack...)
	}
	cfg := statev2.Config{
		FunctionVersion: md.Config.FunctionVersion,
		SpanID:          md.Config.SpanID,
		StartedAt:       md.Config.StartedAt,
		ScheduledAt:     md.Config.ScheduledAt,
		RequestVersion:  md.Config.RequestVersion,
		Idempotency:     md.Config.Idempotency,
		HasAI:           md.Config.HasAI,
		ForceStepPlan:   md.Config.ForceStepPlan,
	}
	if md.Config.BatchID != nil {
		b := *md.Config.BatchID
		cfg.BatchID = &b
	}
	if md.Config.EventIDs != nil {
		cfg.EventIDs = append([]ulid.ULID{}, md.Config.EventIDs...)
	}
	if md.Config.ReplayID != nil {
		r := *md.Config.ReplayID
		cfg.ReplayID = &r
	}
	if md.Config.OriginalRunID != nil {
		o := *md.Config.OriginalRunID
		cfg.OriginalRunID = &o
	}
	if md.Config.PriorityFactor != nil {
		p := *md.Config.PriorityFactor
		cfg.PriorityFactor = &p
	}
	if md.Config.CustomConcurrencyKeys != nil {
		cfg.CustomConcurrencyKeys = append([]statev2.CustomConcurrency{}, md.Config.CustomConcurrencyKeys...)
	}
	if md.Config.Semaphores != nil {
		cfg.Semaphores = append(cfg.Semaphores[:0:0], md.Config.Semaphores...)
	}
	if md.Config.Context != nil {
		if raw, err := json.Marshal(md.Config.Context); err == nil {
			var cp map[string]any
			if err := json.Unmarshal(raw, &cp); err == nil {
				cfg.Context = cp
			}
		}
	}
	statev2.InitConfig(&cfg)
	out.Config = cfg
	return out
}
