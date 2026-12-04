package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/domain"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/event"
	"github.com/inngest/inngest/pkg/execution"
	"github.com/inngest/inngest/pkg/execution/driver"
	"github.com/inngest/inngest/pkg/execution/loops"
	"github.com/inngest/inngest/pkg/execution/pauses"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/execution/state"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/expressions"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/inngest/inngest/pkg/util"
	"github.com/oklog/ulid/v2"
	"github.com/xhit/go-str2duration/v2"
)

// setLoopSemaphoreKey puts the resolved key on the keyed function semaphore
// that the loop key expression owns.  without it a tick or a wake would land
// in the bucket of whatever the event evaluated to.  a function synced
// without that semaphore has no exclusivity per key, so it is an error.
func setLoopSemaphoreKey(sems []constraintapi.Semaphore, fn inngest.Function, scope string, key string) error {
	id := constraintapi.SemaphoreIDFnKey(fn.ID, fn.Loop.Key)
	semKey := key
	if scope != "" {
		semKey = fmt.Sprintf("%d:%s:%s", len(scope), scope, key)
	}
	for i := range sems {
		if sems[i].ID == id {
			sems[i].EvaluatedKeyHash = util.XXHash(semKey)
			return nil
		}
	}
	return ErrNoLoopSemaphore
}

// checkLoopInstance drops a tick or a wake whose instance is gone, before
// the run is created.  it returns ErrLoopEnded for one.  a tick or a wake
// names its record by LoopID.  a record with a different LoopID is a new
// instance of the same key, and the input is dropped the same way.  without
// that check a timer of an ended instance starts a run on the new one.  a
// trigger is not checked and writes nothing here.  the first request of its
// run opens the instance in loopRequest, so only the run that has the key
// creates a record.  a record created here would be found by a run of the
// same key that is already in progress and whose own record expired, and
// that run would commit over it.
func (e *executor) checkLoopInstance(ctx context.Context, req execution.ScheduleRequest, in loops.Input) error {
	if in.Kind == loops.InputEvent {
		return nil
	}
	id := loops.NewScopedID(domain.NewTenant(req.AccountID, req.WorkspaceID), req.Function.ID, in.Scope, in.Key)
	snap, err := e.loops.Load(ctx, id)
	switch {
	case errors.Is(err, loops.ErrNotFound):
		return ErrLoopEnded
	case err != nil:
		return fmt.Errorf("error loading loop instance: %w", err)
	}
	if snap.LoopID != in.LoopID {
		return ErrLoopEnded
	}
	if snap.IsExpired(e.now()) {
		expired, err := e.expireLoopInstance(ctx, snap)
		if err != nil {
			return err
		}
		if expired {
			return ErrLoopEnded
		}
		snap, err = e.loops.Load(ctx, id)
		switch {
		case errors.Is(err, loops.ErrNotFound):
			return ErrLoopEnded
		case err != nil:
			return fmt.Errorf("error reloading loop instance: %w", err)
		}
		if snap.LoopID != in.LoopID {
			return ErrLoopEnded
		}
	}
	return nil
}

// loopInput derives the input of a run from its first event.  the run
// stores nothing about the loop, so every request and every return reads
// it from the event again.
func loopInput(ctx context.Context, fn inngest.Function, events []json.RawMessage) (loops.Input, error) {
	if len(events) == 0 {
		return loops.Input{}, fmt.Errorf("loop run has no event")
	}
	evt := map[string]any{}
	if err := json.Unmarshal(events[0], &evt); err != nil {
		return loops.Input{}, fmt.Errorf("error decoding loop run event: %w", err)
	}
	return loops.InputFromEvent(ctx, *fn.Loop, evt)
}

// loopRequest builds the loop block for one SDK request.  the run holds no
// copy of the state, so every request reads the instance from the store.
// a function without Loop gets nil.
//
// a run that already committed or ended does not reach the SDK again.  the
// store names the last run that committed, and a match returns a replay
// response in place of the loop block.  a run that ended the loop saved
// its LoopReturn under loops.ReturnStepID first, and a run whose stack
// names that step is replayed the same way.  run hands the replay to the
// normal handler, which commits nothing new and finishes the run with the
// stored state.  a trigger whose instance is missing opens one.  that is
// the first run of a key, or a run whose instance ended or expired while it
// was queued.  a tick or a wake whose instance is gone returns
// ErrLoopEnded, and run finishes the run as cancelled without a request.
// both apply only to a run with no saved steps.  a run with saved steps
// whose instance is gone fails without retry, since its steps ran against
// state that no longer exists.  a tick or a wake names its record by
// LoopID.  a record with a different LoopID is a new instance of the
// same key, and the instance of the input counts as gone.
//
// every request moves the expiry to now plus the idle TTL plus
// consts.MaxFunctionTimeout, unless the record already expires later.  the
// touch does not move the counter.  one SDK request runs for at most
// consts.MaxFunctionTimeout, so the record does not expire while a request
// is in progress, and a full idle TTL is left when the request returns.  a
// gap between two requests of one run that is shorter than the idle TTL
// then does not expire the record.  a commit sets the expiry again, so the
// extra time only stays on a record whose run did not commit.
//
// a trigger opens the record with a new LoopID, so a record that a retry
// of the same run opens after the first one expired shares no data with it.
// a request on a record at counter 0 enqueues the expiry item of the
// instance when it is missing.  that includes a record whose opening run
// stopped before it enqueued the item.  an item that is already queued is
// left at its time, since the item reads the record again when it runs.
// the item cleans up the expired instance without waiting for another run.
//
// the first request of a run saves a per-run inbox snapshot (LoopID and
// unread event ids per inbox) in InboxStore, and sends the counts in the loop
// request block.  the SDK fetches inbox events on demand from the API, which
// returns only the saved ids.
//
// what the handler of the response needs is set on i.loop.
func (e *executor) loopRequest(ctx context.Context, i *runInstance) (*driver.SDKLoopRequest, *state.DriverResponse, error) {
	md, fn := i.md, i.f
	if fn.Loop == nil {
		return nil, nil, nil
	}
	if e.loops == nil {
		return nil, nil, queue.NeverRetryError(ErrNoLoopStore)
	}
	in, err := loopInput(ctx, fn, i.events)
	if err != nil {
		return nil, nil, queue.NeverRetryError(fmt.Errorf("loop run %s: %w", md.ID.RunID, err))
	}
	id := loops.NewScopedID(domain.NewTenant(md.ID.Tenant.AccountID, md.ID.Tenant.EnvID), md.ID.FunctionID, in.Scope, in.Key)
	snap, err := e.loops.Load(ctx, id)
	found := err == nil
	if err != nil && !errors.Is(err, loops.ErrNotFound) {
		return nil, nil, fmt.Errorf("error loading loop instance: %w", err)
	}
	if found && snap.LastRunID != nil && *snap.LastRunID == md.ID.RunID {
		st := snap.State
		if st == nil {
			st = json.RawMessage("null")
		}
		i.loop = loopRequestInfo{
			replay: true,
			loopID: snap.LoopID,
		}
		return nil, loopReplay(fn, state.LoopReturn{
			State:   st,
			Version: snap.Counter - 1,
		}), nil
	}
	// a saved step id is on the run's stack, and Execute loads the
	// metadata on every attempt, so the stack names a return saved by an
	// earlier attempt of this run.  the step is read only then.
	if slices.Contains(md.Stack, loops.ReturnStepID) {
		saved, err := e.loadLoopReturn(ctx, md.ID)
		if err != nil {
			return nil, nil, err
		}
		i.loop = loopRequestInfo{
			replay: true,
			saved:  &saved,
		}
		return nil, loopReplay(fn, saved.Return), nil
	}
	if found && snap.IsExpired(e.now()) {
		expired, err := e.expireLoopInstance(ctx, snap)
		if err != nil {
			return nil, nil, err
		}
		if expired {
			found = false
		} else {
			snap, err = e.loops.Load(ctx, id)
			found = err == nil
			if err != nil && !errors.Is(err, loops.ErrNotFound) {
				return nil, nil, fmt.Errorf("error reloading loop instance: %w", err)
			}
		}
	}
	if found && in.Kind != loops.InputEvent && snap.LoopID != in.LoopID {
		found = false
	}
	if !found {
		if len(md.Stack) > 0 {
			return nil, nil, queue.NeverRetryError(fmt.Errorf("loop instance for key %q expired or was removed while run %s was running", in.Key, md.ID.RunID))
		}
		if in.Kind != loops.InputEvent {
			return nil, nil, fmt.Errorf("%w: run %s", ErrLoopEnded, md.ID.RunID)
		}
		snap, err = e.loops.Open(ctx, id)
		if err != nil {
			return nil, nil, fmt.Errorf("error opening loop instance: %w", err)
		}
	}
	// a record that never committed may belong to a run that died before
	// admission, so admit it again.  the index write is an idempotent overwrite.
	if !found || snap.Counter == 0 {
		if err := e.upsertLoopIndex(ctx, id, snap); err != nil {
			// Roll back the newly opened record so it is neither orphaned
			// without an expiry job nor able to bypass ErrScopeIndexFull on a
			// subsequent trigger.
			if endErr := e.loops.End(ctx, snap); endErr != nil && !errors.Is(endErr, loops.ErrNotFound) {
				e.log.Warn("error rolling back loop instance after index failure",
					"error", endErr,
					"loop_id", snap.LoopID,
					"scope", id.Scope,
				)
			}
			if errors.Is(err, loops.ErrScopeIndexFull) {
				return nil, nil, queue.NeverRetryError(fmt.Errorf("loop scope %q reached the active instance limit: %w", id.Scope, err))
			}
			return nil, nil, fmt.Errorf("error indexing loop instance: %w", err)
		}
	}
	var (
		subs       []loops.Subscription
		subsLoaded bool
	)
	if in.Kind == loops.InputExpired && len(md.Stack) == 0 && e.loopInbox != nil {
		subs, err = e.loopInbox.Subscriptions(ctx, id.Tenant, snap.LoopID)
		if err != nil {
			return nil, nil, fmt.Errorf("error reading loop subscriptions: %w", err)
		}
		subsLoaded = true
		for _, sub := range subs {
			if sub.Name == in.ID {
				return nil, nil, fmt.Errorf("%w: run %s", errLoopSubscriptionRenewed, md.ID.RunID)
			}
		}
	}
	touchAt := e.now().Add(loopIdleTTL(fn) + consts.MaxFunctionTimeout)
	if err := e.loops.Touch(ctx, id, touchAt); err != nil {
		return nil, nil, fmt.Errorf("error moving loop instance expiry: %w", err)
	}
	if snap.Counter == 0 {
		expiresAt := snap.ExpiresAt
		if !expiresAt.IsZero() && touchAt.After(expiresAt) {
			expiresAt = touchAt
		}
		if err := e.enqueueLoopExpire(ctx, md, id, snap.LoopID, expiresAt); err != nil {
			return nil, nil, fmt.Errorf("error enqueueing loop expiry: %w", err)
		}
	}
	inboxes, err := e.loopInboxMeta(ctx, i, id.Tenant, snap.LoopID, subs, subsLoaded)
	if err != nil {
		return nil, nil, err
	}
	snapCopy := snap
	i.loop = loopRequestInfo{
		loopID: snap.LoopID,
		snap:   &snapCopy,
	}
	return &driver.SDKLoopRequest{
		State:   snap.State,
		Card:    snap.Card,
		Version: snap.Counter,
		Scope:   in.Scope,
		Key:     in.Key,
		Input: driver.SDKLoopInput{
			Kind: in.Kind,
			ID:   in.ID,
		},
		Inboxes: inboxes,
	}, nil, nil
}

// loopRequestInfo is what loopRequest found for one request of a loop run.
// loopRequest sets it on the run instance, and handleGeneratorLoopReturn
// reads it when it applies the return of the same request.
type loopRequestInfo struct {
	// replay is set when the response was built from the loop store or
	// from the saved loop return in place of an SDK request.  the handler
	// then enqueues no timer and saves nothing.
	replay bool
	// loopID is the LoopID of the loop record the request was built from.
	// the handler guards commits and ends with it and saves it with an end.
	// it is zero for a replay of a saved return.
	loopID ulid.ULID
	// snap is the snapshot loaded or opened for this request.  it carries the
	// kv version and prior state/card so Commit and End can perform a single
	// compare-and-set without re-reading the record.
	snap *loops.Snapshot
	// saved is the saved return a replayed end was built from.
	saved *savedLoopReturn
}

// savedLoopReturn is the value a run saves under loops.ReturnStepID before
// it ends the loop.  LoopID and Counter name the record the end is for,
// so a replayed end deletes that record and no other.
type savedLoopReturn struct {
	Return  state.LoopReturn `json:"return"`
	LoopID  ulid.ULID        `json:"loop_id"`
	Counter int64            `json:"counter"`
}

// loadLoopReturn reads the return a run saved before it ended the loop.
// one hash field is read.  a missing step fails the run without retry,
// since the stack named it.
func (e *executor) loadLoopReturn(ctx context.Context, id sv2.ID) (savedLoopReturn, error) {
	steps, err := e.smv2.LoadStepsWithIDs(ctx, id, []string{loops.ReturnStepID})
	if err != nil {
		return savedLoopReturn{}, fmt.Errorf("error loading saved loop return: %w", err)
	}
	raw, ok := steps[loops.ReturnStepID]
	if !ok {
		return savedLoopReturn{}, queue.NeverRetryError(fmt.Errorf("saved loop return of run %s is missing", id.RunID))
	}
	var saved savedLoopReturn
	if err := json.Unmarshal(raw, &saved); err != nil {
		return savedLoopReturn{}, queue.NeverRetryError(fmt.Errorf("saved loop return of run %s is invalid: %w", id.RunID, err))
	}
	return saved, nil
}

// cancelLoopRun finishes a loop run that must not call the SDK, for example
// a tick or wake run whose instance ended after the item was enqueued.  the
// run has no output and finishes as cancelled with reason.  the error
// returned is state.ErrFunctionCancelled, which the queue drops without a
// retry.
func (e *executor) cancelLoopRun(ctx context.Context, i *runInstance, reason string) error {
	if err := e.Finalize(ctx, execution.FinalizeOpts{
		Metadata: i.md,
		Response: execution.FinalizeResponse{
			Type:           execution.FinalizeResponseDriver,
			DriverResponse: state.DriverResponse{},
		},
		Optional: execution.FinalizeOptional{
			FnSlug:      i.f.GetSlug(),
			InputEvents: i.events,
			Cancel:      true,
			Reason:      reason,
		},
	}); err != nil {
		return fmt.Errorf("error finalizing run of an ended loop: %w", err)
	}
	req := execution.CancelRequest{}
	for _, l := range e.lifecycles {
		go l.OnFunctionCancelled(context.WithoutCancel(ctx), i.md, req, i.events)
	}
	syncNow := e.now()
	execution.SafelyInvokeSyncListeners(ctx, e.log, e.syncLifecycles, "OnFunctionCancelled", func(sl execution.SyncLifecycleListener) {
		sl.OnFunctionCancelled(ctx, i.md, req, i.events, syncNow)
	})
	e.runEventLifecycles(ctx, func(ctx context.Context, l execution.EventLifecycleListener) {
		l.OnRunCancelled(ctx, i.md.ID, req)
	})
	return state.ErrFunctionCancelled
}

// loopReplay builds the response a run gets in place of an SDK request
// when its LoopReturn already took effect.  the response holds one
// LoopReturn with no wake, so the handler enqueues nothing.
func loopReplay(fn inngest.Function, ret state.LoopReturn) *state.DriverResponse {
	data, err := json.Marshal(ret)
	if err != nil {
		data = json.RawMessage(`{"state":null,"version":0}`)
	}
	resp := &state.DriverResponse{
		StatusCode: 206,
		Generator: []*state.GeneratorOpcode{
			{
				ID:   "loop-return",
				Op:   enums.OpcodeLoopReturn,
				Data: data,
			},
		},
	}
	if len(fn.Steps) > 0 {
		resp.Step = fn.Steps[0]
	}
	return resp
}

// loopInvalid returns the error that fails a loop run without retry.
// HandleResponse serializes msg as the run output.
func loopInvalid(msg string) error {
	return state.WrapInStandardError(state.ErrLoopInvalid, state.InngestErrLoopInvalid, msg, "")
}

// validateLoopResponse checks a successful SDK response against the function
// before any opcode is handled.  a LoopReturn must come from a loop function.
// it may share the response with step.run outputs and nothing else.  a loop
// function must end every run with a LoopReturn, so a plain output or a
// RunComplete from one fails the run and commits nothing.
func validateLoopResponse(fn inngest.Function, resp *state.DriverResponse) error {
	returns := 0
	for _, op := range resp.Generator {
		if op != nil && op.Op == enums.OpcodeLoopReturn {
			returns++
		}
	}
	if returns > 0 {
		if returns > 1 {
			return loopInvalid(fmt.Sprintf("a response may hold one LoopReturn, got %d", returns))
		}
		for _, op := range resp.Generator {
			if op == nil {
				continue
			}
			switch op.Op {
			case enums.OpcodeLoopReturn, enums.OpcodeStepRun, enums.OpcodeStep:
			default:
				return loopInvalid(fmt.Sprintf("a LoopReturn may only be returned with step.run outputs, got %s", op.Op))
			}
		}
		if fn.Loop == nil {
			return loopInvalid(fmt.Sprintf("function %s is not a loop and returned a LoopReturn", fn.GetSlug()))
		}
		return nil
	}
	if fn.Loop != nil && resp.IsFunctionResult() {
		return loopInvalid("loop run ended without a LoopReturn")
	}
	return nil
}

// runFunction returns the function of the run.  the executor's own run
// instance already holds it.  any other RunContext loads it again.
func (e *executor) runFunction(ctx context.Context, runCtx execution.RunContext) (inngest.Function, error) {
	if i, ok := runCtx.(*runInstance); ok {
		return i.f, nil
	}
	md := runCtx.Metadata()
	ef, err := e.fl.LoadFunction(ctx, md.ID.Tenant.EnvID, md.ID.FunctionID)
	if err != nil {
		return inngest.Function{}, fmt.Errorf("error loading function for loop return: %w", err)
	}
	if ef == nil || ef.Function == nil {
		return inngest.Function{}, fmt.Errorf("function %s not found for loop return", md.ID.FunctionID)
	}
	return *ef.Function, nil
}

// handleGeneratorLoopReturn applies a LoopReturn and finishes the run with
// the loop state as the output.  the whole opcode is checked before any
// store or queue write, so an invalid one changes nothing.
//
// a return with end saves the return under loops.ReturnStepID in run state,
// then deletes the instance in one compare and swap on the echoed version
// and skips the commit.  an instance that is already gone counts as ended.
// after the delete the instance is cleaned up and its expiry item is
// dequeued.  any other return enqueues the wake and the tick, moves the
// expiry item to the expiry of the commit, applies the unsubscribes and
// subscriptions, and commits.  after the commit it removes the inbox events the run read.  a
// crash before that remove gives the same events to the next run again.  a commit can
// make the instance expire earlier than the time of the item.  both timers
// name the record by its LoopID.  after an end the timer handler drops any
// tick or wake still in the queue.  a timer that lands without its commit
// is harmless.  the timer handler drops an input for an instance that is
// gone, and the SDK handler ignores an unknown wake id.
//
// an error after the save or the commit retries the attempt, and loopRequest
// replays the saved or committed return on the retry, so the SDK never sees
// the same input twice.  a replay enqueues no timer.  a replayed end deletes
// the record only when it is the one the run saved, by LoopID, since a
// new trigger may have opened a fresh instance since.  a replayed commit
// is answered by the store with the state the run already committed.
func (e *executor) handleGeneratorLoopReturn(ctx context.Context, runCtx execution.RunContext, gen state.GeneratorOpcode, edge queue.PayloadEdge) error {
	md := runCtx.Metadata()
	fn, err := e.runFunction(ctx, runCtx)
	if err != nil {
		return err
	}
	if fn.Loop == nil {
		return loopInvalid(fmt.Sprintf("function %s is not a loop and returned a LoopReturn", fn.GetSlug()))
	}
	if e.loops == nil {
		return queue.NeverRetryError(ErrNoLoopStore)
	}
	in, err := loopInput(ctx, fn, runCtx.Events())
	if err != nil {
		return queue.NeverRetryError(fmt.Errorf("loop run %s: %w", md.ID.RunID, err))
	}
	// a RunContext that is not the executor's own run instance has no
	// request info.  the return is then handled as a first return, and the
	// loop id is read from the record below.
	var info loopRequestInfo
	if i, ok := runCtx.(*runInstance); ok {
		info = i.loop
	}
	replay, loopID, saved := info.replay, info.loopID, info.saved

	ret, err := gen.LoopReturn()
	if err != nil {
		return loopInvalid(fmt.Sprintf("invalid LoopReturn: %s", err))
	}
	for _, name := range ret.Unsubscribe {
		if name == "" {
			return loopInvalid("loop unsubscribe has no id")
		}
	}
	maxTTL := e.loopMaxSubscriptionTTL(ctx, domain.NewTenant(md.ID.Tenant.AccountID, md.ID.Tenant.EnvID))
	for _, sub := range ret.Subscribe {
		if err := validateLoopSubscribe(ctx, sub, maxTTL); err != nil {
			return err
		}
	}
	if len(ret.State) > consts.MaxLoopStateSize {
		return loopInvalid(fmt.Sprintf("loop state is %d bytes, the limit is %d bytes", len(ret.State), consts.MaxLoopStateSize))
	}
	if len(ret.Card) > consts.MaxLoopCardSize {
		return loopInvalid(fmt.Sprintf("loop card is %d bytes, the limit is %d bytes", len(ret.Card), consts.MaxLoopCardSize))
	}
	ttl := loopIdleTTL(fn)
	var after time.Duration
	if ret.Wake != nil && !ret.End {
		if ret.Wake.ID == "" {
			return loopInvalid("loop wake has no id")
		}
		after, err = str2duration.ParseDuration(ret.Wake.After)
		if err != nil || after <= 0 {
			return loopInvalid(fmt.Sprintf("loop wake %q has an invalid duration %q", ret.Wake.ID, ret.Wake.After))
		}
		// a longer wake keeps an idle instance alive past its TTL.  this cap
		// means every instance commits or expires within its TTL plus one
		// hour.
		if after > ttl {
			return loopInvalid(fmt.Sprintf("loop wake %q is %s away, the limit is the idle_ttl of %s.  to wait longer, wake again from the wake run", ret.Wake.ID, after, ttl))
		}
		if e.shards == nil {
			return queue.NeverRetryError(fmt.Errorf("executor has no shard registry"))
		}
	}

	id := loops.NewScopedID(domain.NewTenant(md.ID.Tenant.AccountID, md.ID.Tenant.EnvID), md.ID.FunctionID, in.Scope, in.Key)
	output := ret.State
	var baseSnap *loops.Snapshot
	if !replay {
		baseSnap, err = e.resolveLoopSnapshot(ctx, id, info.snap)
		if err != nil {
			return err
		}
		if baseSnap != nil {
			loopID = baseSnap.LoopID
		}
	}
	var existingSubs []loops.Subscription
	if !replay && !ret.End && loopID != (ulid.ULID{}) && e.loopInbox != nil && (len(ret.Subscribe) > 0 || len(ret.Unsubscribe) > 0) {
		existingSubs, err = e.loopInbox.Subscriptions(ctx, id.Tenant, loopID)
		if err != nil {
			return fmt.Errorf("error reading loop subscriptions: %w", err)
		}
	}
	if !replay && !ret.End && len(ret.Subscribe) > 0 && e.loopInbox != nil && loopID != (ulid.ULID{}) {
		if err := checkLoopSubscriptionCount(existingSubs, ret.Subscribe, ret.Unsubscribe); err != nil {
			return err
		}
	}
	if ret.End {
		if replay {
			if saved != nil {
				if err := e.endLoopAgain(ctx, id, *saved); err != nil {
					return err
				}
			}
		} else {
			if err := e.saveLoopReturn(ctx, md.ID, savedLoopReturn{
				Return:  *ret,
				LoopID:  loopID,
				Counter: ret.Version,
			}); err != nil {
				return err
			}
			endSnap := loops.Snapshot{ID: id}
			if baseSnap != nil && baseSnap.Counter == ret.Version {
				endSnap = *baseSnap
			}
			err := e.loops.End(ctx, endSnap)
			switch {
			case errors.Is(err, loops.ErrNotFound):
			case errors.Is(err, loops.ErrConflict):
				return loopInvalid(fmt.Sprintf("loop state moved under the run, version %d is stale", ret.Version))
			case err != nil:
				return fmt.Errorf("error ending loop instance: %w", err)
			}
			if err := e.cleanupEndedLoop(ctx, id, loopID); err != nil {
				return err
			}
		}
	} else if !replay {
		if ret.Wake != nil {
			if err := e.enqueueLoopWake(ctx, *md, id, loopID, ret.Wake.ID, after); err != nil {
				return fmt.Errorf("error enqueueing loop wake: %w", err)
			}
		}
		if err := e.enqueueLoopTick(ctx, *md, fn, id, loopID); err != nil {
			return fmt.Errorf("error enqueueing loop tick: %w", err)
		}
		var commitBase loops.Snapshot
		if baseSnap != nil {
			commitBase = *baseSnap
			if commitBase.Counter != ret.Version {
				commitBase.Version = 0
			}
		}
		// a wake gets one hour past its time, so a wake at the full TTL that
		// the queue runs late still finds the instance.
		expiry := ttl
		if ret.Wake != nil {
			expiry = max(ttl, after+time.Hour)
		}
		commit := loops.Commit{
			Base:      commitBase,
			RunID:     md.ID.RunID,
			State:     ret.State,
			Card:      ret.Card,
			ExpiresAt: e.now().Add(expiry),
		}
		if loopID != (ulid.ULID{}) {
			if err := e.moveLoopExpire(ctx, *md, id, loopID, commit.ExpiresAt); err != nil {
				return fmt.Errorf("error moving loop expiry: %w", err)
			}
			remainingSubs, err := e.unsubscribeLoopInboxes(ctx, id.Tenant, loopID, existingSubs, ret.Unsubscribe)
			if err != nil {
				return err
			}
			if err := e.subscribeLoopInboxes(ctx, *md, id, loopID, remainingSubs, ret.Subscribe); err != nil {
				return err
			}
		}
		snap, err := e.loops.Commit(ctx, commit)
		switch {
		case errors.Is(err, loops.ErrConflict):
			return loopInvalid(fmt.Sprintf("loop state moved under the run, version %d is stale", ret.Version))
		case err != nil:
			return fmt.Errorf("error committing loop state: %w", err)
		}
		output = snap.State
		if loopID != (ulid.ULID{}) {
			if err := e.upsertLoopIndex(ctx, id, snap); err != nil {
				e.log.Warn("error updating loop scope index",
					"error", err,
					"run_id", md.ID.RunID,
					"loop_id", loopID,
					"scope", id.Scope,
				)
			}
			if err := e.removeLoopInboxReads(ctx, id.Tenant, loopID, ret.Read); err != nil {
				e.log.Warn("error removing read events from loop inbox",
					"error", err,
					"run_id", md.ID.RunID,
					"loop_id", loopID,
				)
			}
		}
	}

	done := gen
	done.Op = enums.OpcodeRunComplete
	done.Data = output
	if len(done.Data) == 0 {
		done.Data = json.RawMessage("null")
	}
	// the run span and the finished listeners read the output from the
	// response, so the RunComplete replaces the LoopReturn there.
	if resp := runCtx.DriverResponse(); resp != nil {
		for i, op := range resp.Generator {
			if op != nil && op.Op == enums.OpcodeLoopReturn {
				resp.Generator[i] = &done
				break
			}
		}
	}
	e.deleteLoopInboxSnapshot(ctx, md.ID)
	return e.handleGeneratorFunctionFinished(ctx, runCtx, done, edge)
}

// deleteLoopInboxSnapshot deletes the inbox snapshot of a loop run that is
// finished.  no request of the run reads it again.  a retry after the delete
// replays the return and does not call the SDK.  an error is logged, and the
// snapshot expires after loops.InboxTTL.
func (e *executor) deleteLoopInboxSnapshot(ctx context.Context, id sv2.ID) {
	if e.loopInbox == nil {
		return
	}
	tenant := domain.NewTenant(id.Tenant.AccountID, id.Tenant.EnvID)
	if err := e.loopInbox.DeleteSnapshot(ctx, tenant, id.RunID); err != nil {
		e.log.Error("error deleting loop inbox snapshot",
			"error", err,
			"run_id", id.RunID,
		)
	}
}

// loopIdleTTL returns the function's idle TTL, or the default when it has
// none.  a config that did not go through sync, such as a test fixture, has
// no TTL.  without the default every wake is rejected and every commit
// expires the instance at once.
func loopIdleTTL(fn inngest.Function) time.Duration {
	if fn.Loop.IdleTTL <= 0 {
		return consts.DefaultLoopIdleTTL
	}
	return fn.Loop.IdleTTL
}

// resolveLoopSnapshot returns the snapshot a return is for.  when loopRequest
// already loaded it, it is returned directly; otherwise (e.g. a RunContext
// that is not the executor's own runInstance) it is loaded from the store.
// a missing record returns nil and no error.
func (e *executor) resolveLoopSnapshot(ctx context.Context, id loops.ID, snap *loops.Snapshot) (*loops.Snapshot, error) {
	if snap != nil {
		return snap, nil
	}
	loaded, err := e.loops.Load(ctx, id)
	switch {
	case errors.Is(err, loops.ErrNotFound):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("error loading loop instance: %w", err)
	}
	return &loaded, nil
}

// saveLoopReturn writes the return under loops.ReturnStepID in run state.
// a step that already holds the same bytes counts as saved.  a step that
// holds other bytes is an error.
func (e *executor) saveLoopReturn(ctx context.Context, id sv2.ID, saved savedLoopReturn) error {
	data, err := json.Marshal(saved)
	if err != nil {
		return queue.NeverRetryError(fmt.Errorf("error encoding loop return: %w", err))
	}
	_, err = e.smv2.SaveStep(ctx, id, loops.ReturnStepID, data)
	if errors.Is(err, state.ErrIdempotentResponse) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("error saving loop return: %w", err)
	}
	return nil
}

// endLoopAgain deletes the record a replayed end is for, when the first
// end never landed.  the record is read first.  a record that is gone, or
// that a later trigger created, is left alone.  the saved counter is the
// compare and swap, so a record that moved since fails the run without
// retry like a first end.  a replayed end that does not conflict also cleans
// up the instance of the saved loop id, since the first attempt can fail after
// the delete and before the cleanup.
func (e *executor) endLoopAgain(ctx context.Context, id loops.ID, saved savedLoopReturn) error {
	if saved.LoopID == (ulid.ULID{}) {
		return nil
	}
	snap, err := e.loops.Load(ctx, id)
	switch {
	case errors.Is(err, loops.ErrNotFound):
		return e.cleanupEndedLoop(ctx, id, saved.LoopID)
	case err != nil:
		return fmt.Errorf("error loading loop instance to end it again: %w", err)
	}
	if snap.LoopID != saved.LoopID {
		return e.cleanupEndedLoop(ctx, id, saved.LoopID)
	}
	endSnap := loops.Snapshot{
		ID:      id,
		LoopID:  saved.LoopID,
		Counter: saved.Counter,
	}
	if snap.Counter == saved.Counter {
		endSnap.Version = snap.Version
	}
	err = e.loops.End(ctx, endSnap)
	switch {
	case errors.Is(err, loops.ErrNotFound):
	case errors.Is(err, loops.ErrConflict):
		return loopInvalid(fmt.Sprintf("loop state moved under the run, version %d is stale", saved.Counter))
	case err != nil:
		return fmt.Errorf("error ending loop instance again: %w", err)
	}
	return e.cleanupEndedLoop(ctx, id, saved.LoopID)
}

// noLoopIdempotency disables queue idempotency for loop timer and expiry
// items so completed items do not block a later enqueue with the same job id.
var noLoopIdempotency = time.Duration(0)

// resolveLoopShard uses the system queue shard when kind is set.  a wake
// uses the function's shard.
func (e *executor) resolveLoopShard(ctx context.Context, id loops.ID, kind *string) (queue.Scope, queue.QueueShard, error) {
	scope := queue.Scope{
		IsSystem:   kind != nil,
		AccountID:  id.Tenant.AccountID(),
		EnvID:      id.Tenant.EnvID(),
		FunctionID: id.FunctionID,
	}
	shard, err := e.shards.Resolve(ctx, scope, kind)
	if err != nil {
		return queue.Scope{}, nil, err
	}
	return scope, shard, nil
}

// cleanupEndedLoop cleans up the instance with loopID after a run ended it,
// and then dequeues the expiry item of the instance.  a missing item is not
// an error.  a leased item is dequeued too, and the queue then drops the
// check again that the item returns.  a cleanup error leaves the item in the
// queue, so the item cleans up the instance when no retry of the run does.
func (e *executor) cleanupEndedLoop(ctx context.Context, id loops.ID, loopID ulid.ULID) error {
	if loopID == (ulid.ULID{}) {
		return nil
	}
	if err := e.cleanupLoopInstance(ctx, id, loopID); err != nil {
		return err
	}
	if e.shards == nil {
		return nil
	}
	kind := queue.KindLoopExpire
	_, shard, err := e.resolveLoopShard(ctx, id, &kind)
	if err != nil {
		return fmt.Errorf("error resolving shard for loop expiry: %w", err)
	}
	err = shard.DequeueByJobID(ctx, queue.HashID(ctx, loopExpireJobID(loopID)))
	if err != nil && !errors.Is(err, queue.ErrQueueItemNotFound) {
		return fmt.Errorf("error dequeueing loop expiry: %w", err)
	}
	return nil
}

// upsertLoopIndex writes or updates the scope index entry for a scoped loop
// instance.  it is a no-op when no index is configured or the loop is unscoped.
func (e *executor) upsertLoopIndex(ctx context.Context, id loops.ID, snap loops.Snapshot) error {
	if e.loopIndex == nil || id.Scope == "" || snap.LoopID == (ulid.ULID{}) {
		return nil
	}
	// Touch extends the stored expiry by up to consts.MaxFunctionTimeout while
	// a run is in flight and the index is not rewritten then, so the entry
	// carries the same grace to stay listed.  the expiry job still removes it.
	expiresAt := snap.ExpiresAt
	if !expiresAt.IsZero() {
		expiresAt = expiresAt.Add(consts.MaxFunctionTimeout)
	}
	return e.loopIndex.Upsert(ctx, id.Tenant, loops.IndexEntry{
		LoopID:     snap.LoopID,
		FunctionID: id.FunctionID,
		Scope:      id.Scope,
		Key:        id.Key,
		Card:       snap.Card,
		UpdatedAt:  snap.UpdatedAt,
		ExpiresAt:  expiresAt,
	})
}

// cleanupLoopInstance removes what the instance with loopID leaves behind.
// it deletes every pause of loopID first, so events that arrive later match
// nothing, then removes the scope index entry, then removes each inbox the
// subscription index names, then the subscription index.  each step deletes
// only data keyed by loopID, so a later instance of the same key keeps its
// data and a second cleanup finds nothing to delete.
func (e *executor) cleanupLoopInstance(ctx context.Context, id loops.ID, loopID ulid.ULID) error {
	if loopID == (ulid.ULID{}) {
		return nil
	}
	if e.pm != nil {
		if err := e.pm.DeletePausesForRun(ctx, loopID, id.Tenant.EnvID()); err != nil {
			return fmt.Errorf("error deleting loop inbox pauses: %w", err)
		}
	}
	if e.loopIndex != nil && id.Scope != "" {
		if err := e.loopIndex.Delete(ctx, id.Tenant, id.Scope, loopID); err != nil {
			return fmt.Errorf("error deleting loop scope index entry: %w", err)
		}
	}
	if e.loopInbox == nil {
		return nil
	}
	subs, err := e.loopInbox.Subscriptions(ctx, id.Tenant, loopID)
	if err != nil {
		return fmt.Errorf("error reading loop subscriptions: %w", err)
	}
	for _, sub := range subs {
		if err := e.removeLoopInbox(ctx, id.Tenant, loopID, sub); err != nil {
			return err
		}
	}
	if err := e.loopInbox.ClearSubscriptions(ctx, id.Tenant, loopID); err != nil {
		return fmt.Errorf("error deleting loop subscriptions: %w", err)
	}
	return nil
}

// unsubscribeLoopInboxes removes the inboxes with the given names from the
// instance with loopID using the preloaded subscription list, returning the
// remaining subscriptions.  a name that the subscription index does not have
// is ignored, so a retry after a crash removes nothing twice.
func (e *executor) unsubscribeLoopInboxes(ctx context.Context, tenant domain.Tenant, loopID ulid.ULID, existing []loops.Subscription, names []string) ([]loops.Subscription, error) {
	if len(names) == 0 {
		return existing, nil
	}
	if e.loopInbox == nil {
		return nil, queue.NeverRetryError(fmt.Errorf("executor has no loop inbox store"))
	}
	remaining := make([]loops.Subscription, 0, len(existing))
	for _, sub := range existing {
		if !slices.Contains(names, sub.Name) {
			remaining = append(remaining, sub)
			continue
		}
		if err := e.removeLoopInbox(ctx, tenant, loopID, sub); err != nil {
			return nil, err
		}
	}
	return remaining, nil
}

// removeLoopInbox removes one inbox of the instance with loopID.  it deletes
// the pause first, so events that arrive later match nothing, then the inbox
// and its events, then the entry in the subscription index.  an unsubscribe
// and the cleanup of the instance both use it.  a step that finds nothing to
// delete is not an error, so a retry after a crash finishes the removal.  an
// event that matched the pause before the delete can still create the inbox
// again.  InboxTTL removes it, and a later subscribe to the same name reads
// that event.
func (e *executor) removeLoopInbox(ctx context.Context, tenant domain.Tenant, loopID ulid.ULID, sub loops.Subscription) error {
	_, err := util.WithRetry(ctx, "loop.removeLoopInbox", func(ctx context.Context) (struct{}, error) {
		if e.pm != nil && sub.Event != "" && sub.PauseID != uuid.Nil {
			idx := pauses.Index{
				WorkspaceID: tenant.EnvID(),
				EventName:   sub.Event,
			}
			pause, err := e.pm.PauseByID(ctx, idx, sub.PauseID)
			switch {
			case errors.Is(err, state.ErrPauseNotFound), err == nil && pause == nil:
			case err != nil:
				return struct{}{}, fmt.Errorf("error loading loop inbox pause %q: %w", sub.Name, err)
			default:
				if err := e.pm.Delete(ctx, idx, *pause); err != nil {
					return struct{}{}, fmt.Errorf("error deleting loop inbox pause %q: %w", sub.Name, err)
				}
				if e.exprAggregator != nil {
					if err := e.exprAggregator.RemovePause(ctx, pause); err != nil {
						e.log.Warn("error removing loop inbox pause from the aggregator", "error", err)
					}
				}
			}
		}
		in := loops.Inbox{
			Tenant: tenant,
			LoopID: loopID,
			Name:   sub.Name,
		}
		if err := e.loopInbox.Delete(ctx, in); err != nil {
			return struct{}{}, fmt.Errorf("error deleting loop inbox %q: %w", sub.Name, err)
		}
		if err := e.loopInbox.RemoveSubscription(ctx, in); err != nil {
			return struct{}{}, fmt.Errorf("error removing loop subscription %q: %w", sub.Name, err)
		}
		return struct{}{}, nil
	}, util.NewRetryConf())
	return err
}

// loopInboxPauseID returns the id of the pause that the run with runID writes
// to fill the inbox of sub in the instance with loopID.  a retry of the run
// gets the same id.  a subscribe in a later run gets a new id.  the pause store
// keeps a deleted pause id for 15 minutes, and a pause that is written again
// with that id in that time cannot be deleted later.
func loopInboxPauseID(loopID ulid.ULID, runID ulid.ULID, sub loops.Subscription) uuid.UUID {
	return inngest.DeterministicSha1UUID(loopID.String() + "\x00" + runID.String() + "\x00" + sub.Name + "\x00" + sub.Event + "\x00" + sub.If)
}

// expireLoopInstance deletes an expired record when its loop id, counter,
// and expiry are still the ones in snap, then cleans up the instance and
// dequeues its expiry item.  it returns false when a touch, a commit, or a
// new open changed the record first, and that record is left alone.
func (e *executor) expireLoopInstance(ctx context.Context, snap loops.Snapshot) (bool, error) {
	err := e.loops.Expire(ctx, snap, e.now())
	switch {
	case errors.Is(err, loops.ErrNotFound):
	case errors.Is(err, loops.ErrConflict):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("error expiring loop instance: %w", err)
	}
	if err := e.cleanupEndedLoop(ctx, snap.ID, snap.LoopID); err != nil {
		return false, err
	}
	return true, nil
}

// loopExpireMargin is how long after the expiry of a loop record its expiry
// item runs.  the hosts that write the expiry and the host that runs the
// item can have clocks that differ a little.
const loopExpireMargin = time.Minute

// loopExpireErrorDelay is how long an expiry item waits after an error
// before it checks again.  the error does not use an attempt, because one
// item checks for the whole life of its instance and the queue drops an item
// with no attempts left.
const loopExpireErrorDelay = 5 * time.Minute

// errLoopNotExpired makes the queue run an expiry item again later.
var errLoopNotExpired = errors.New("loop instance has not expired")

// handleLoopExpire deletes a matching expired record and cleans up its
// subscription data.  if the record is gone or has another LoopID, it cleans
// up only the subscription data for the item's LoopID.  a matching record
// with a future deadline requeues the item without using an attempt.
func (e *executor) handleLoopExpire(ctx context.Context, item queue.Item) error {
	payload, ok := item.Payload.(queue.PayloadLoop)
	if !ok {
		return queue.NeverRetryError(fmt.Errorf("unexpected loop expiry payload: %T", item.Payload))
	}
	if e.loops == nil {
		return queue.NeverRetryError(ErrNoLoopStore)
	}
	id := loops.NewScopedID(domain.NewTenant(item.Identifier.AccountID, item.Identifier.WorkspaceID), item.Identifier.WorkflowID, payload.Scope, payload.Key)
	at, err := e.checkLoopExpire(ctx, id, payload.LoopID)
	if err != nil {
		e.log.Warn("error checking loop expiry, checking again later",
			"error", err,
			"fn_id", item.Identifier.WorkflowID,
			"loop_id", payload.LoopID,
		)
		retry := e.now().Add(loopExpireErrorDelay)
		return queue.RetryAtError(queue.AlwaysRetryError(err), &retry)
	}
	if at == nil {
		return nil
	}
	return queue.RetryAtError(queue.AlwaysRetryError(errLoopNotExpired), at)
}

// checkLoopExpire uses the stored deadline because a touch or commit can
// move it after enqueue.  it returns the time to check again when the
// matching record has a future deadline.
func (e *executor) checkLoopExpire(ctx context.Context, id loops.ID, loopID ulid.ULID) (*time.Time, error) {
	for range 2 {
		snap, err := e.loops.Load(ctx, id)
		switch {
		case errors.Is(err, loops.ErrNotFound):
			return nil, e.cleanupLoopInstance(ctx, id, loopID)
		case err != nil:
			return nil, fmt.Errorf("error loading loop instance to check its expiry: %w", err)
		}
		if snap.LoopID != loopID {
			return nil, e.cleanupLoopInstance(ctx, id, loopID)
		}
		if snap.ExpiresAt.IsZero() {
			return nil, nil
		}
		now := e.now()
		if !snap.IsExpired(now) {
			at := snap.ExpiresAt.Add(loopExpireMargin)
			return &at, nil
		}
		// the record is deleted before the cleanup.  a cleanup that fails
		// then runs again on the next check, which finds no record.
		err = e.loops.Expire(ctx, snap, now)
		switch {
		case err == nil, errors.Is(err, loops.ErrNotFound):
			return nil, e.cleanupLoopInstance(ctx, id, loopID)
		case !errors.Is(err, loops.ErrConflict):
			return nil, fmt.Errorf("error expiring loop instance: %w", err)
		}
		// a touch or a commit changed the record after the load.  the next
		// pass reads it again.
	}
	at := e.now().Add(loopExpireMargin)
	return &at, nil
}

// enqueueLoopWake puts one KindLoopWake item on the function's partition at
// now plus after.  the job id is wake:<loop_id>:<wake id>, so a later
// return with the same wake id moves that item instead of adding one.
// a new instance of the same key has another loop id, so its wake does not
// move the item of an ended instance.  the item has no run id, no
// semaphore, no concurrency key, and no idempotency period, so a wake id
// can be used again once its item ran.  an item that is leased right now is
// left alone, since that wake is already being turned into an input.  the
// requeue happens before the commit, so a commit conflict after it leaves
// the moved item at its new time.  the wake then runs at the time the
// losing run asked for, and the SDK sees a wake id its state may not know.
func (e *executor) enqueueLoopWake(ctx context.Context, md sv2.Metadata, id loops.ID, loopID ulid.ULID, wakeID string, after time.Duration) error {
	if e.shards == nil {
		return fmt.Errorf("executor has no shard registry")
	}
	jobID := loopTimerJobID(loopID, loops.InputWake, wakeID)
	at := e.now().Add(after)
	item := loopTimerItem(md, id, loopID, jobID, queue.KindLoopWake, loops.InputWake, wakeID)
	opts := queue.EnqueueOpts{
		IdempotencyPeriod: &noLoopIdempotency,
	}
	err := e.queue.Enqueue(ctx, item, at, opts)
	if !errors.Is(err, queue.ErrQueueItemExists) {
		return err
	}

	scope, shard, err := e.resolveLoopShard(ctx, id, nil)
	if err != nil {
		return fmt.Errorf("error resolving shard for loop wake: %w", err)
	}
	err = e.queue.RequeueByJobID(ctx, scope, shard.Name(), jobID, at)
	switch {
	case errors.Is(err, queue.ErrQueueItemNotFound):
		return e.queue.Enqueue(ctx, item, at, opts)
	case errors.Is(err, queue.ErrQueueItemAlreadyLeased):
		e.log.Warn("loop wake item is leased, leaving it in place",
			"job_id", jobID,
			"run_id", md.ID.RunID,
		)
		return nil
	}
	return err
}

// enqueueLoopTick puts one KindLoopTick item on the function's partition at
// now plus the function's tick.  the job id is tick:<loop_id>, so a pending
// tick is kept and a second one is not added.  a pending tick of an ended
// instance has another loop id and does not stop the tick of a new instance
// of the same key.  a function without a tick enqueues nothing.
func (e *executor) enqueueLoopTick(ctx context.Context, md sv2.Metadata, fn inngest.Function, id loops.ID, loopID ulid.ULID) error {
	if fn.Loop == nil || fn.Loop.Tick <= 0 {
		return nil
	}
	jobID := loopTimerJobID(loopID, loops.InputTick, "")
	at := e.now().Add(fn.Loop.Tick)
	item := loopTimerItem(md, id, loopID, jobID, queue.KindLoopTick, loops.InputTick, "")
	err := e.queue.Enqueue(ctx, item, at, queue.EnqueueOpts{
		IdempotencyPeriod: &noLoopIdempotency,
	})
	if errors.Is(err, queue.ErrQueueItemExists) {
		return nil
	}
	return err
}

// enqueueLoopExpire puts the expiry item on a system queue so cleanup runs
// when the function is paused.  an item that is already queued keeps its
// time, and a finished item does not block a later enqueue.
func (e *executor) enqueueLoopExpire(ctx context.Context, md sv2.Metadata, id loops.ID, loopID ulid.ULID, expiresAt time.Time) error {
	if loopID == (ulid.ULID{}) || expiresAt.IsZero() {
		return nil
	}
	jobID := loopExpireJobID(loopID)
	kind := queue.KindLoopExpire
	item := loopTimerItem(md, id, loopID, jobID, kind, "", "")
	item.QueueName = &kind
	err := e.queue.Enqueue(ctx, item, expiresAt.Add(loopExpireMargin), queue.EnqueueOpts{
		IdempotencyPeriod: &noLoopIdempotency,
	})
	if errors.Is(err, queue.ErrQueueItemExists) {
		return nil
	}
	return err
}

// moveLoopExpire moves the expiry item of the instance with loopID to one
// margin past expiresAt, and enqueues it when it is missing.  a leased item
// is left as it is and queues itself again for the expiry it read.  when
// that read came before a commit, the cleanup of an instance that then goes
// idle runs up to consts.MaxFunctionTimeout late.
func (e *executor) moveLoopExpire(ctx context.Context, md sv2.Metadata, id loops.ID, loopID ulid.ULID, expiresAt time.Time) error {
	if loopID == (ulid.ULID{}) || expiresAt.IsZero() {
		return nil
	}
	if e.shards == nil {
		return e.enqueueLoopExpire(ctx, md, id, loopID, expiresAt)
	}
	kind := queue.KindLoopExpire
	_, shard, err := e.resolveLoopShard(ctx, id, &kind)
	if err != nil {
		return fmt.Errorf("error resolving shard for loop expiry: %w", err)
	}
	err = shard.RequeueByJobID(ctx, loopExpireJobID(loopID), expiresAt.Add(loopExpireMargin))
	switch {
	case errors.Is(err, queue.ErrQueueItemNotFound):
		return e.enqueueLoopExpire(ctx, md, id, loopID, expiresAt)
	case errors.Is(err, queue.ErrQueueItemAlreadyLeased):
		return nil
	}
	return err
}

// finalizeFailedLoopRun deletes the inbox snapshot of a loop run that
// finishes as failed or cancelled, and enqueues the tick so the instance
// keeps going.  a completed run did both in the LoopReturn handler.  the
// function and the loop record are loaded here, since the run stores
// nothing about the loop beyond its semaphore.  the tick names the record
// by its LoopID.  a record that is gone gets no tick, and a tick or a wake run of an ended instance
// enqueues no tick for a new instance of the same key.  the run is already
// final, so an error is logged and not returned.
func (e *executor) finalizeFailedLoopRun(ctx context.Context, md sv2.Metadata, status enums.StepStatus, events []json.RawMessage) {
	if status != enums.StepStatusFailed && status != enums.StepStatusCancelled {
		return
	}
	if e.loops == nil || e.queue == nil || e.fl == nil || len(events) == 0 {
		return
	}
	// a loop run always carries its keyed semaphore, so a run without one
	// is not a loop run and the function is not loaded for it.
	if len(md.Config.Semaphores) == 0 {
		return
	}
	ef, err := e.fl.LoadFunction(ctx, md.ID.Tenant.EnvID, md.ID.FunctionID)
	if err != nil {
		e.log.Warn("error loading function to tick a finished loop run",
			"error", err,
			"run_id", md.ID.RunID,
		)
		return
	}
	if ef == nil || ef.Function == nil || ef.Function.Loop == nil {
		return
	}
	e.deleteLoopInboxSnapshot(ctx, md.ID)
	if ef.Function.Loop.Tick <= 0 {
		return
	}
	fn := *ef.Function
	in, err := loopInput(ctx, fn, events)
	if err != nil {
		e.log.Warn("loop run finished and its tick could not be enqueued",
			"error", err,
			"run_id", md.ID.RunID,
		)
		return
	}
	id := loops.NewScopedID(domain.NewTenant(md.ID.Tenant.AccountID, md.ID.Tenant.EnvID), md.ID.FunctionID, in.Scope, in.Key)
	snap, err := e.loops.Load(ctx, id)
	switch {
	case errors.Is(err, loops.ErrNotFound):
		return
	case err != nil:
		e.log.Error("error loading loop instance to tick a finished run",
			"error", err,
			"run_id", md.ID.RunID,
		)
		return
	}
	if snap.IsExpired(e.now()) {
		return
	}
	if in.Kind != loops.InputEvent && snap.LoopID != in.LoopID {
		return
	}
	if err := e.enqueueLoopTick(ctx, md, fn, id, snap.LoopID); err != nil {
		e.log.Error("error enqueueing loop tick after a finished run",
			"error", err,
			"run_id", md.ID.RunID,
		)
	}
}

// loopTimerJobID returns the queue job id of the tick, wake, or inbox item
// of an instance.  each lifecycle of a key has its own LoopID, so the items
// of an ended instance and of a new instance of the same key are distinct
// queue items.
func loopTimerJobID(loopID ulid.ULID, kind string, inputID string) string {
	switch kind {
	case loops.InputWake:
		return loopJobID("wake", loopID, inputID)
	case loops.InputSubscription:
		return loopJobID("inbox", loopID, inputID)
	default:
		return loopJobID("tick", loopID, "")
	}
}

// loopExpireJobID returns the queue job id of the expiry item of the
// instance with loopID.  each record of a key has its own item.
func loopExpireJobID(loopID ulid.ULID) string {
	return loopJobID("expire", loopID, "")
}

func loopJobID(prefix string, loopID ulid.ULID, suffix string) string {
	var id [ulid.EncodedSize]byte
	_ = loopID.MarshalTextTo(id[:])

	var b strings.Builder
	n := len(prefix) + 1 + len(id)
	if suffix != "" {
		n += 1 + len(suffix)
	}
	b.Grow(n)
	b.WriteString(prefix)
	b.WriteByte(':')
	b.Write(id[:])
	if suffix != "" {
		b.WriteByte(':')
		b.WriteString(suffix)
	}
	return b.String()
}

// loopTimerItem builds the queue item for a tick, a wake, or an expiry.  the
// item has the function, account, env, and app ids and no run id, no
// semaphore, and no concurrency key.  a tick or a wake creates its run when
// the item is handled.  the payload has the LoopID of the record, which
// the handler compares with the record in the store.
func loopTimerItem(md sv2.Metadata, id loops.ID, loopID ulid.ULID, jobID string, kind string, input string, inputID string) queue.Item {
	maxAttempts := consts.MaxRetries + 1
	return queue.Item{
		JobID:       &jobID,
		WorkspaceID: md.ID.Tenant.EnvID,
		Kind:        kind,
		Identifier: state.Identifier{
			AccountID:   md.ID.Tenant.AccountID,
			WorkspaceID: md.ID.Tenant.EnvID,
			AppID:       md.ID.Tenant.AppID,
			WorkflowID:  md.ID.FunctionID,
		},
		Attempt:     0,
		MaxAttempts: &maxAttempts,
		Payload: queue.PayloadLoop{
			Scope:  id.Scope,
			Key:    id.Key,
			Kind:   input,
			ID:     inputID,
			LoopID: loopID,
		},
	}
}

// loopInboxMeta returns how many events each inbox gives this run.  the first
// request stats each subscribed inbox and saves its count and arrival-sequence
// watermark in InboxStore, and later requests and retries read it back.  the
// SDK fetches the events from the inbox API, which peeks only up to the saved
// watermark.  an instance with no subscriptions saves nothing and returns nil.
func (e *executor) loopInboxMeta(ctx context.Context, i *runInstance, tenant domain.Tenant, loopID ulid.ULID, subs []loops.Subscription, subsLoaded bool) (map[string]driver.SDKLoopInbox, error) {
	if e.loopInbox == nil {
		return nil, nil
	}
	snap, err := e.loopInbox.LoadSnapshot(ctx, tenant, i.md.ID.RunID)
	if err == nil {
		return sdkLoopInboxes(snap.Inboxes), nil
	}
	if !errors.Is(err, loops.ErrSnapshotNotFound) {
		return nil, fmt.Errorf("error loading loop inbox snapshot: %w", err)
	}
	// a run that already has completed steps and no snapshot had no
	// subscriptions on its first request.  subscriptions only change on
	// LoopReturn when the run ends, so later requests have none either.
	if len(i.md.Stack) > 0 {
		return nil, nil
	}
	if !subsLoaded {
		subs, err = e.loopInbox.Subscriptions(ctx, tenant, loopID)
		if err != nil {
			return nil, fmt.Errorf("error reading loop subscriptions: %w", err)
		}
	}
	if len(subs) == 0 {
		return nil, nil
	}
	snap = loops.InboxSnapshot{
		LoopID:  loopID,
		Inboxes: make(map[string]loops.InboxWatermark, len(subs)),
	}
	for _, sub := range subs {
		st, err := e.loopInbox.Stat(ctx, loops.Inbox{
			Tenant: tenant,
			LoopID: loopID,
			Name:   sub.Name,
		})
		if err != nil {
			return nil, fmt.Errorf("error reading loop inbox %q: %w", sub.Name, err)
		}
		snap.Inboxes[sub.Name] = loops.InboxWatermark{
			Count:  st.Count,
			MaxSeq: st.LastSeq,
		}
	}
	saved, err := e.loopInbox.SaveSnapshot(ctx, tenant, i.md.ID.RunID, snap)
	if err != nil {
		return nil, fmt.Errorf("error saving loop inbox snapshot: %w", err)
	}
	return sdkLoopInboxes(saved.Inboxes), nil
}

// sdkLoopInboxes returns the number of events each inbox gives the run, for
// the loop block of the SDK request.
func sdkLoopInboxes(inboxes map[string]loops.InboxWatermark) map[string]driver.SDKLoopInbox {
	if len(inboxes) == 0 {
		return nil
	}
	out := make(map[string]driver.SDKLoopInbox, len(inboxes))
	for name, mark := range inboxes {
		out[name] = driver.SDKLoopInbox{
			Count: mark.Count,
		}
	}
	return out
}

// loopMaxSubscriptionTTL returns the longest ttl of the tenant's loop
// subscriptions.
func (e *executor) loopMaxSubscriptionTTL(ctx context.Context, tenant domain.Tenant) time.Duration {
	var ttl time.Duration
	if e.loopSubscriptionMaxTTL != nil {
		ttl = e.loopSubscriptionMaxTTL(ctx, tenant)
	}
	if ttl <= 0 {
		return loops.MaxSubscriptionTTL
	}
	return ttl
}

// validateLoopSubscribe checks one subscription of a LoopReturn.  a ttl must
// be at least loops.MinSubscriptionTTL and no longer than maxTTL.
func validateLoopSubscribe(ctx context.Context, sub state.LoopSubscribe, maxTTL time.Duration) error {
	if sub.ID == "" {
		return loopInvalid("loop subscription has no id")
	}
	if sub.Event == "" {
		return loopInvalid(fmt.Sprintf("loop subscription %q has no event", sub.ID))
	}
	if sub.TTL != "" {
		ttl, err := str2duration.ParseDuration(sub.TTL)
		if err != nil || ttl <= 0 {
			return loopInvalid(fmt.Sprintf("loop subscription %q has an invalid ttl %q", sub.ID, sub.TTL))
		}
		if ttl < loops.MinSubscriptionTTL {
			return loopInvalid(fmt.Sprintf("loop subscription %q has a ttl of %s, the minimum is %s", sub.ID, ttl, loops.MinSubscriptionTTL))
		}
		if ttl > maxTTL {
			return loopInvalid(fmt.Sprintf("loop subscription %q has a ttl of %s, the limit is %s", sub.ID, ttl, maxTTL))
		}
	}
	if sub.If != "" {
		err := expressions.Validate(ctx, expressions.DefaultRestrictiveValidationPolicy(), sub.If)
		if errors.Is(err, expressions.ErrCompileFailed) {
			return loopInvalid(fmt.Sprintf("loop subscription %q has an invalid if expression: %s", sub.ID, err))
		}
	}
	return nil
}

// checkLoopSubscriptionCount fails the run without retry when the new
// subscriptions take the instance past consts.MaxLoopSubscriptions inboxes.
// the unsubscribes of the same return are applied before the subscribes, so
// they are removed before the new ones are counted.
func checkLoopSubscriptionCount(existing []loops.Subscription, subs []state.LoopSubscribe, unsubs []string) error {
	if len(subs) == 0 {
		return nil
	}
	inboxes := make(map[string]struct{}, len(existing)+len(subs))
	for _, sub := range existing {
		inboxes[sub.Name] = struct{}{}
	}
	for _, name := range unsubs {
		delete(inboxes, name)
	}
	for _, sub := range subs {
		inboxes[sub.ID] = struct{}{}
	}
	if len(inboxes) > consts.MaxLoopSubscriptions {
		return loopInvalid(fmt.Sprintf("loop subscribes to %d inboxes, the limit is %d", len(inboxes), consts.MaxLoopSubscriptions))
	}
	return nil
}

// subscribeLoopInboxes adds each inbox to the subscription index of the
// instance with loopID, then writes the pause that fills the inbox.  the
// index comes first, so the cleanup of the instance finds every inbox a pause
// can push to.  the pause belongs to the instance and not to the run, so the
// cleanup deletes it with the other pauses of loopID.  a subscription that an
// earlier run made with the same event and expression is left as it is.  one
// with a different event or expression removes the old pause, inbox, and index
// entry first so the new subscription replaces it.  a retry of the same run
// writes the same entry and pause again, which changes nothing.  a
// subscription with a ttl gets a pause that expires at the ttl and a
// KindLoopSubscriptionExpire item that removes it then.  a subscription that
// is left as it is keeps the expiry it was created with.
func (e *executor) subscribeLoopInboxes(ctx context.Context, md sv2.Metadata, id loops.ID, loopID ulid.ULID, existing []loops.Subscription, subs []state.LoopSubscribe) error {
	if len(subs) == 0 {
		return nil
	}
	if e.pm == nil || e.loopInbox == nil {
		return queue.NeverRetryError(fmt.Errorf("executor has no pause manager or loop inbox store"))
	}
	byName := make(map[string]loops.Subscription, len(existing)+len(subs))
	for _, sub := range existing {
		byName[sub.Name] = sub
	}
	now := e.now()
	for _, sub := range subs {
		next := loops.Subscription{
			Name:  sub.ID,
			Event: sub.Event,
			If:    sub.If,
		}
		next.PauseID = loopInboxPauseID(loopID, md.ID.RunID, next)
		// validateLoopSubscribe already checked the ttl.
		var ttl time.Duration
		if sub.TTL != "" {
			ttl, _ = str2duration.ParseDuration(sub.TTL)
		}
		if prev, ok := byName[sub.ID]; ok {
			same := prev.Event == next.Event && prev.If == next.If
			if same && prev.PauseID != next.PauseID {
				continue
			}
			if !same {
				if err := e.removeLoopInbox(ctx, id.Tenant, loopID, prev); err != nil {
					return err
				}
			}
		}
		in := loops.Inbox{
			Tenant: id.Tenant,
			LoopID: loopID,
			Name:   sub.ID,
		}
		if err := e.loopInbox.AddSubscription(ctx, in, sub.Event, sub.If, next.PauseID); err != nil {
			return fmt.Errorf("error adding loop subscription %q: %w", sub.ID, err)
		}
		byName[sub.ID] = next
		pause := state.Pause{
			ID:          next.PauseID,
			WorkspaceID: md.ID.Tenant.EnvID,
			Identifier: state.PauseIdentifier{
				RunID:      loopID,
				FunctionID: md.ID.FunctionID,
				AccountID:  md.ID.Tenant.AccountID,
			},
			// the pause store needs an expiry.  the cleanup of the instance
			// deletes the pause before then.
			Expires: state.Time(now.Add(consts.MaxWaitForEventTimeout)),
			Event:   &sub.Event,
			Subscribe: &state.PauseSubscribe{
				Inbox:     sub.ID,
				LoopKey:   id.Key,
				LoopScope: id.Scope,
			},
			CreatedAt: now,
		}
		if sub.If != "" {
			pause.Expression = &sub.If
		}
		if ttl > 0 {
			pause.Expires = state.Time(now.Add(ttl))
		}
		idx := pauses.Index{
			WorkspaceID: md.ID.Tenant.EnvID,
			EventName:   sub.Event,
		}
		_, err := util.WithRetry(ctx, "pause.subscribeLoopInboxes", func(ctx context.Context) (int, error) {
			return e.pm.Write(ctx, idx, &pause)
		}, util.NewRetryConf(util.WithRetryConfRetryableErrors(pauses.WritePauseRetryableError)))
		if err != nil && !errors.Is(err, state.ErrPauseAlreadyExists) {
			return fmt.Errorf("error writing loop inbox pause %q: %w", sub.ID, err)
		}
		if ttl > 0 {
			if err := e.enqueueLoopSubscriptionExpire(ctx, md, id, loopID, sub.ID, next.PauseID, now.Add(ttl)); err != nil {
				return fmt.Errorf("error enqueueing loop subscription expiry %q: %w", sub.ID, err)
			}
		}
	}
	return nil
}

// enqueueLoopSubscriptionExpire puts the KindLoopSubscriptionExpire item of
// one subscription on a system queue, to run at the subscription's ttl.  the
// system queue runs the removal even when the account has no free
// concurrency.  the job id contains the pause id, so each subscription of a
// name has its own item and a retry of the same run keeps the item that is
// queued.
func (e *executor) enqueueLoopSubscriptionExpire(ctx context.Context, md sv2.Metadata, id loops.ID, loopID ulid.ULID, inboxID string, pauseID uuid.UUID, at time.Time) error {
	jobID := loopJobID("expired", loopID, inboxID+":"+pauseID.String())
	item := loopTimerItem(md, id, loopID, jobID, queue.KindLoopSubscriptionExpire, loops.InputExpired, inboxID)
	payload := item.Payload.(queue.PayloadLoop)
	payload.PauseID = pauseID
	item.Payload = payload
	kind := queue.KindLoopSubscriptionExpire
	item.QueueName = &kind
	err := e.queue.Enqueue(ctx, item, at, queue.EnqueueOpts{
		IdempotencyPeriod: &noLoopIdempotency,
	})
	if errors.Is(err, queue.ErrQueueItemExists) {
		return nil
	}
	return err
}

// expireLoopSubscription removes the subscription of a
// KindLoopSubscriptionExpire item the way inbox.End does, and reports whether
// it removed one.  it removes nothing when the index has no subscription with
// the item's name and pause id, which is the case after an unsubscribe, a
// replace, or the cleanup of the instance.
func (e *executor) expireLoopSubscription(ctx context.Context, item queue.Item) (bool, error) {
	payload, ok := item.Payload.(queue.PayloadLoop)
	if !ok {
		return false, queue.NeverRetryError(fmt.Errorf("unexpected loop subscription expiry payload: %T", item.Payload))
	}
	if e.loopInbox == nil {
		return false, queue.NeverRetryError(fmt.Errorf("executor has no loop inbox store"))
	}
	tenant := domain.NewTenant(item.Identifier.AccountID, item.Identifier.WorkspaceID)
	subs, err := e.loopInbox.Subscriptions(ctx, tenant, payload.LoopID)
	if err != nil {
		return false, fmt.Errorf("error reading loop subscriptions: %w", err)
	}
	for _, sub := range subs {
		if sub.Name != payload.ID || sub.PauseID != payload.PauseID {
			continue
		}
		if err := e.removeLoopInbox(ctx, tenant, payload.LoopID, sub); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}

// removeLoopInboxReads removes the events with the ids the run read.  a
// remove by id that runs twice removes nothing the second time, so a second
// commit of the same run cannot remove events that arrived later.  a crash
// before the remove leaves the events in the inbox, and the next run reads
// them again.
func (e *executor) removeLoopInboxReads(ctx context.Context, tenant domain.Tenant, loopID ulid.ULID, read map[string][]ulid.ULID) error {
	if e.loopInbox == nil {
		return nil
	}
	for name, ids := range read {
		in := loops.Inbox{
			Tenant: tenant,
			LoopID: loopID,
			Name:   name,
		}
		if err := e.loopInbox.Remove(ctx, in, ids); err != nil {
			return fmt.Errorf("error removing read events from loop inbox %q: %w", name, err)
		}
	}
	return nil
}

// pushLoopInbox adds an event that matched a loop inbox pause to the inbox,
// then enqueues the item that starts a run to read it.  the loop record is
// not read.  an event that arrives after the instance ended goes into an inbox
// that nothing reads, and InboxTTL removes it.  a full inbox drops the event.
func (e *executor) pushLoopInbox(ctx context.Context, evt event.TrackedEvent, arrival *inboxArrival) error {
	if e.loopInbox == nil {
		return nil
	}
	data, err := json.Marshal(evt.GetEvent().Map())
	if err != nil {
		return fmt.Errorf("error encoding loop inbox event: %w", err)
	}
	tenant := domain.NewTenant(arrival.id.Tenant.AccountID, arrival.id.Tenant.EnvID)
	in := loops.Inbox{
		Tenant: tenant,
		LoopID: arrival.id.RunID,
		Name:   arrival.inbox,
	}
	err = e.loopInbox.Push(ctx, in, loops.InboxEvent{
		ID:    evt.GetInternalID(),
		Event: data,
	})
	if errors.Is(err, loops.ErrInboxFull) {
		e.log.Warn("loop inbox is full, dropping event",
			"event_id", evt.GetInternalID(),
			"loop_id", arrival.id.RunID,
			"inbox", arrival.inbox,
		)
		return nil
	}
	if err != nil {
		return fmt.Errorf("error pushing to loop inbox %q: %w", arrival.inbox, err)
	}
	id := loops.NewScopedID(tenant, arrival.id.FunctionID, arrival.loopScope, arrival.loopKey)
	return e.enqueueLoopInbox(ctx, id, arrival.id.RunID, arrival.inbox)
}

// enqueueLoopInbox puts one KindLoopInbox item on the function's partition,
// to run now.  the job id is inbox:<loop_id>:<inbox id>, so events that arrive
// while the item waits share one run.  an event that arrives while the item is
// leased adds no item, and the next tick or the next event reads it.
func (e *executor) enqueueLoopInbox(ctx context.Context, id loops.ID, loopID ulid.ULID, inboxID string) error {
	md := sv2.Metadata{
		ID: sv2.ID{
			FunctionID: id.FunctionID,
			Tenant: sv2.Tenant{
				AccountID: id.Tenant.AccountID(),
				EnvID:     id.Tenant.EnvID(),
			},
		},
	}
	jobID := loopTimerJobID(loopID, loops.InputSubscription, inboxID)
	item := loopTimerItem(md, id, loopID, jobID, queue.KindLoopInbox, loops.InputSubscription, inboxID)
	err := e.queue.Enqueue(ctx, item, e.now(), queue.EnqueueOpts{
		IdempotencyPeriod: &noLoopIdempotency,
	})
	if errors.Is(err, queue.ErrQueueItemExists) {
		return nil
	}
	return err
}
