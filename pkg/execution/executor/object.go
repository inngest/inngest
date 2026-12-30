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
	"github.com/inngest/inngest/pkg/execution/objects"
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

// setObjectSemaphoreKey puts the resolved key on the keyed function semaphore
// that the object key expression owns.  without it a tick or a wake would land
// in the bucket of whatever the event evaluated to.  a function synced
// without that semaphore has no exclusivity per key, so it is an error.
func setObjectSemaphoreKey(sems []constraintapi.Semaphore, fn inngest.Function, scope string, key string) error {
	id := constraintapi.SemaphoreIDFnKey(fn.ID, fn.Object.Key)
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
	return ErrNoObjectSemaphore
}

// checkObjectInstance drops a tick or a wake whose instance is gone, before
// the run is created.  it returns ErrObjectEnded for one.  a tick or a wake
// names its record by ObjectID.  a record with a different ObjectID is a new
// instance of the same key, and the input is dropped the same way.  without
// that check a timer of an ended instance starts a run on the new one.  a
// trigger is not checked and writes nothing here.  the first request of its
// run opens the instance in objectRequest, so only the run that has the key
// creates a record.  a record created here would be found by a run of the
// same key that is already in progress and whose own record expired, and
// that run would commit over it.
func (e *executor) checkObjectInstance(ctx context.Context, req execution.ScheduleRequest, in objects.Input) error {
	if in.Kind == objects.InputEvent {
		return nil
	}
	id := objects.NewScopedID(domain.NewTenant(req.AccountID, req.WorkspaceID), req.Function.ID, in.Scope, in.Key)
	snap, err := e.objects.Load(ctx, id)
	switch {
	case errors.Is(err, objects.ErrNotFound):
		return ErrObjectEnded
	case err != nil:
		return fmt.Errorf("error loading object instance: %w", err)
	}
	if snap.ObjectID != in.ObjectID {
		return ErrObjectEnded
	}
	if snap.IsExpired(e.now()) {
		expired, err := e.expireObjectInstance(ctx, snap)
		if err != nil {
			return err
		}
		if expired {
			return ErrObjectEnded
		}
		snap, err = e.objects.Load(ctx, id)
		switch {
		case errors.Is(err, objects.ErrNotFound):
			return ErrObjectEnded
		case err != nil:
			return fmt.Errorf("error reloading object instance: %w", err)
		}
		if snap.ObjectID != in.ObjectID {
			return ErrObjectEnded
		}
	}
	return nil
}

// objectInput derives the input of a run from its first event.  the run
// stores nothing about the object, so every request and every return reads
// it from the event again.
func objectInput(ctx context.Context, fn inngest.Function, events []json.RawMessage) (objects.Input, error) {
	if len(events) == 0 {
		return objects.Input{}, fmt.Errorf("object run has no event")
	}
	evt := map[string]any{}
	if err := json.Unmarshal(events[0], &evt); err != nil {
		return objects.Input{}, fmt.Errorf("error decoding object run event: %w", err)
	}
	return objects.InputFromEvent(ctx, *fn.Object, evt)
}

// objectRequest builds the object block for one SDK request.  the run holds no
// copy of the state, so every request reads the instance from the store.
// a function without Object gets nil.
//
// a run that already committed or ended does not reach the SDK again.  the
// store names the last run that committed, and a match returns a replay
// response in place of the object block.  a run that ended the object saved
// its ObjectReturn under objects.ReturnStepID first, and a run whose stack
// names that step is replayed the same way.  run hands the replay to the
// normal handler, which commits nothing new and finishes the run with the
// stored state.  a trigger whose instance is missing opens one.  that is
// the first run of a key, or a run whose instance ended or expired while it
// was queued.  a tick or a wake whose instance is gone returns
// ErrObjectEnded, and run finishes the run as cancelled without a request.
// both apply only to a run with no saved steps.  a run with saved steps
// whose instance is gone fails without retry, since its steps ran against
// state that no longer exists.  a tick or a wake names its record by
// ObjectID.  a record with a different ObjectID is a new instance of the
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
// a trigger opens the record with a new ObjectID, so a record that a retry
// of the same run opens after the first one expired shares no data with it.
// a request on a record at counter 0 enqueues the expiry item of the
// instance when it is missing.  that includes a record whose opening run
// stopped before it enqueued the item.  an item that is already queued is
// left at its time, since the item reads the record again when it runs.
// the item cleans up the expired instance without waiting for another run.
//
// the first request of a run saves a per-run inbox snapshot (ObjectID and
// unread event ids per inbox) in InboxStore, and sends the counts in the object
// request block.  the SDK fetches inbox events on demand from the API, which
// returns only the saved ids.
//
// what the handler of the response needs is set on i.object.
func (e *executor) objectRequest(ctx context.Context, i *runInstance) (*driver.SDKObjectRequest, *state.DriverResponse, error) {
	md, fn := i.md, i.f
	if fn.Object == nil {
		return nil, nil, nil
	}
	if e.objects == nil {
		return nil, nil, queue.NeverRetryError(ErrNoObjectStore)
	}
	in, err := objectInput(ctx, fn, i.events)
	if err != nil {
		return nil, nil, queue.NeverRetryError(fmt.Errorf("object run %s: %w", md.ID.RunID, err))
	}
	id := objects.NewScopedID(domain.NewTenant(md.ID.Tenant.AccountID, md.ID.Tenant.EnvID), md.ID.FunctionID, in.Scope, in.Key)
	snap, err := e.objects.Load(ctx, id)
	found := err == nil
	if err != nil && !errors.Is(err, objects.ErrNotFound) {
		return nil, nil, fmt.Errorf("error loading object instance: %w", err)
	}
	if found && snap.LastRunID != nil && *snap.LastRunID == md.ID.RunID {
		st := snap.State
		if st == nil {
			st = json.RawMessage("null")
		}
		i.object = objectRequestInfo{
			replay: true,
			objectID: snap.ObjectID,
		}
		return nil, objectReplay(fn, state.ObjectReturn{
			State:   st,
			Version: snap.Counter - 1,
		}), nil
	}
	// a saved step id is on the run's stack, and Execute loads the
	// metadata on every attempt, so the stack names a return saved by an
	// earlier attempt of this run.  the step is read only then.
	if slices.Contains(md.Stack, objects.ReturnStepID) {
		saved, err := e.loadObjectReturn(ctx, md.ID)
		if err != nil {
			return nil, nil, err
		}
		i.object = objectRequestInfo{
			replay: true,
			saved:  &saved,
		}
		return nil, objectReplay(fn, saved.Return), nil
	}
	if found && snap.IsExpired(e.now()) {
		expired, err := e.expireObjectInstance(ctx, snap)
		if err != nil {
			return nil, nil, err
		}
		if expired {
			found = false
		} else {
			snap, err = e.objects.Load(ctx, id)
			found = err == nil
			if err != nil && !errors.Is(err, objects.ErrNotFound) {
				return nil, nil, fmt.Errorf("error reloading object instance: %w", err)
			}
		}
	}
	if found && in.Kind != objects.InputEvent && snap.ObjectID != in.ObjectID {
		found = false
	}
	if !found {
		if len(md.Stack) > 0 {
			return nil, nil, queue.NeverRetryError(fmt.Errorf("object instance for key %q expired or was removed while run %s was running", in.Key, md.ID.RunID))
		}
		if in.Kind != objects.InputEvent {
			return nil, nil, fmt.Errorf("%w: run %s", ErrObjectEnded, md.ID.RunID)
		}
		snap, err = e.objects.Open(ctx, id)
		if err != nil {
			return nil, nil, fmt.Errorf("error opening object instance: %w", err)
		}
	}
	// a record that never committed may belong to a run that died before
	// admission, so admit it again.  the index write is an idempotent overwrite.
	if !found || snap.Counter == 0 {
		if err := e.upsertObjectIndex(ctx, id, snap); err != nil {
			// Roll back the newly opened record so it is neither orphaned
			// without an expiry job nor able to bypass ErrScopeIndexFull on a
			// subsequent trigger.
			if endErr := e.objects.End(ctx, snap); endErr != nil && !errors.Is(endErr, objects.ErrNotFound) {
				e.log.Warn("error rolling back object instance after index failure",
					"error", endErr,
					"object_id", snap.ObjectID,
					"scope", id.Scope,
				)
			}
			if errors.Is(err, objects.ErrScopeIndexFull) {
				return nil, nil, queue.NeverRetryError(fmt.Errorf("object scope %q reached the active instance limit: %w", id.Scope, err))
			}
			return nil, nil, fmt.Errorf("error indexing object instance: %w", err)
		}
	}
	var (
		subs       []objects.Subscription
		subsLoaded bool
	)
	if in.Kind == objects.InputExpired && len(md.Stack) == 0 && e.objectInbox != nil {
		subs, err = e.objectInbox.Subscriptions(ctx, id.Tenant, snap.ObjectID)
		if err != nil {
			return nil, nil, fmt.Errorf("error reading object subscriptions: %w", err)
		}
		subsLoaded = true
		for _, sub := range subs {
			if sub.Name == in.ID {
				return nil, nil, fmt.Errorf("%w: run %s", errObjectSubscriptionRenewed, md.ID.RunID)
			}
		}
	}
	touchAt := e.now().Add(objectIdleTTL(fn) + consts.MaxFunctionTimeout)
	if err := e.objects.Touch(ctx, id, touchAt); err != nil {
		return nil, nil, fmt.Errorf("error moving object instance expiry: %w", err)
	}
	if snap.Counter == 0 {
		expiresAt := snap.ExpiresAt
		if !expiresAt.IsZero() && touchAt.After(expiresAt) {
			expiresAt = touchAt
		}
		if err := e.enqueueObjectExpire(ctx, md, id, snap.ObjectID, expiresAt); err != nil {
			return nil, nil, fmt.Errorf("error enqueueing object expiry: %w", err)
		}
	}
	inboxes, err := e.objectInboxMeta(ctx, i, id.Tenant, snap.ObjectID, subs, subsLoaded)
	if err != nil {
		return nil, nil, err
	}
	snapCopy := snap
	i.object = objectRequestInfo{
		objectID: snap.ObjectID,
		snap:   &snapCopy,
	}
	return &driver.SDKObjectRequest{
		State:   snap.State,
		Card:    snap.Card,
		Version: snap.Counter,
		Scope:   in.Scope,
		Key:     in.Key,
		Input: driver.SDKObjectInput{
			Kind: in.Kind,
			ID:   in.ID,
		},
		Inboxes: inboxes,
	}, nil, nil
}

// objectRequestInfo is what objectRequest found for one request of an object run.
// objectRequest sets it on the run instance, and handleGeneratorObjectReturn
// reads it when it applies the return of the same request.
type objectRequestInfo struct {
	// replay is set when the response was built from the object store or
	// from the saved object return in place of an SDK request.  the handler
	// then enqueues no timer and saves nothing.
	replay bool
	// objectID is the ObjectID of the object record the request was built from.
	// the handler guards commits and ends with it and saves it with an end.
	// it is zero for a replay of a saved return.
	objectID ulid.ULID
	// snap is the snapshot loaded or opened for this request.  it carries the
	// kv version and prior state/card so Commit and End can perform a single
	// compare-and-set without re-reading the record.
	snap *objects.Snapshot
	// saved is the saved return a replayed end was built from.
	saved *savedObjectReturn
}

// savedObjectReturn is the value a run saves under objects.ReturnStepID before
// it ends the object.  ObjectID and Counter name the record the end is for,
// so a replayed end deletes that record and no other.
type savedObjectReturn struct {
	Return  state.ObjectReturn `json:"return"`
	ObjectID  ulid.ULID        `json:"object_id"`
	Counter int64            `json:"counter"`
}

// loadObjectReturn reads the return a run saved before it ended the object.
// one hash field is read.  a missing step fails the run without retry,
// since the stack named it.
func (e *executor) loadObjectReturn(ctx context.Context, id sv2.ID) (savedObjectReturn, error) {
	steps, err := e.smv2.LoadStepsWithIDs(ctx, id, []string{objects.ReturnStepID})
	if err != nil {
		return savedObjectReturn{}, fmt.Errorf("error loading saved object return: %w", err)
	}
	raw, ok := steps[objects.ReturnStepID]
	if !ok {
		return savedObjectReturn{}, queue.NeverRetryError(fmt.Errorf("saved object return of run %s is missing", id.RunID))
	}
	var saved savedObjectReturn
	if err := json.Unmarshal(raw, &saved); err != nil {
		return savedObjectReturn{}, queue.NeverRetryError(fmt.Errorf("saved object return of run %s is invalid: %w", id.RunID, err))
	}
	return saved, nil
}

// cancelObjectRun finishes an object run that must not call the SDK, for example
// a tick or wake run whose instance ended after the item was enqueued.  the
// run has no output and finishes as cancelled with reason.  the error
// returned is state.ErrFunctionCancelled, which the queue drops without a
// retry.
func (e *executor) cancelObjectRun(ctx context.Context, i *runInstance, reason string) error {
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
		return fmt.Errorf("error finalizing run of an ended object: %w", err)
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

// objectReplay builds the response a run gets in place of an SDK request
// when its ObjectReturn already took effect.  the response holds one
// ObjectReturn with no wake, so the handler enqueues nothing.
func objectReplay(fn inngest.Function, ret state.ObjectReturn) *state.DriverResponse {
	data, err := json.Marshal(ret)
	if err != nil {
		data = json.RawMessage(`{"state":null,"version":0}`)
	}
	resp := &state.DriverResponse{
		StatusCode: 206,
		Generator: []*state.GeneratorOpcode{
			{
				ID:   "object-return",
				Op:   enums.OpcodeObjectReturn,
				Data: data,
			},
		},
	}
	if len(fn.Steps) > 0 {
		resp.Step = fn.Steps[0]
	}
	return resp
}

// objectInvalid returns the error that fails an object run without retry.
// HandleResponse serializes msg as the run output.
func objectInvalid(msg string) error {
	return state.WrapInStandardError(state.ErrObjectInvalid, state.InngestErrObjectInvalid, msg, "")
}

// validateObjectResponse checks a successful SDK response against the function
// before any opcode is handled.  an ObjectReturn must come from an object function.
// it may share the response with step.run outputs and nothing else.  a object
// function must end every run with an ObjectReturn, so a plain output or a
// RunComplete from one fails the run and commits nothing.
func validateObjectResponse(fn inngest.Function, resp *state.DriverResponse) error {
	returns := 0
	for _, op := range resp.Generator {
		if op != nil && op.Op == enums.OpcodeObjectReturn {
			returns++
		}
	}
	if returns > 0 {
		if returns > 1 {
			return objectInvalid(fmt.Sprintf("a response may hold one ObjectReturn, got %d", returns))
		}
		for _, op := range resp.Generator {
			if op == nil {
				continue
			}
			switch op.Op {
			case enums.OpcodeObjectReturn, enums.OpcodeStepRun, enums.OpcodeStep:
			default:
				return objectInvalid(fmt.Sprintf("an ObjectReturn may only be returned with step.run outputs, got %s", op.Op))
			}
		}
		if fn.Object == nil {
			return objectInvalid(fmt.Sprintf("function %s is not an object and returned an ObjectReturn", fn.GetSlug()))
		}
		return nil
	}
	if fn.Object != nil && resp.IsFunctionResult() {
		return objectInvalid("object run ended without an ObjectReturn")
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
		return inngest.Function{}, fmt.Errorf("error loading function for object return: %w", err)
	}
	if ef == nil || ef.Function == nil {
		return inngest.Function{}, fmt.Errorf("function %s not found for object return", md.ID.FunctionID)
	}
	return *ef.Function, nil
}

// handleGeneratorObjectReturn applies an ObjectReturn and finishes the run with
// the object state as the output.  the whole opcode is checked before any
// store or queue write, so an invalid one changes nothing.
//
// a return with end saves the return under objects.ReturnStepID in run state,
// then deletes the instance in one compare and swap on the echoed version
// and skips the commit.  an instance that is already gone counts as ended.
// after the delete the instance is cleaned up and its expiry item is
// dequeued.  any other return enqueues the wake and the tick, moves the
// expiry item to the expiry of the commit, applies the unsubscribes and
// subscriptions, and commits.  after the commit it removes the inbox events the run read.  a
// crash before that remove gives the same events to the next run again.  a commit can
// make the instance expire earlier than the time of the item.  both timers
// name the record by its ObjectID.  after an end the timer handler drops any
// tick or wake still in the queue.  a timer that lands without its commit
// is harmless.  the timer handler drops an input for an instance that is
// gone, and the SDK handler ignores an unknown wake id.
//
// an error after the save or the commit retries the attempt, and objectRequest
// replays the saved or committed return on the retry, so the SDK never sees
// the same input twice.  a replay enqueues no timer.  a replayed end deletes
// the record only when it is the one the run saved, by ObjectID, since a
// new trigger may have opened a fresh instance since.  a replayed commit
// is answered by the store with the state the run already committed.
func (e *executor) handleGeneratorObjectReturn(ctx context.Context, runCtx execution.RunContext, gen state.GeneratorOpcode, edge queue.PayloadEdge) error {
	md := runCtx.Metadata()
	fn, err := e.runFunction(ctx, runCtx)
	if err != nil {
		return err
	}
	if fn.Object == nil {
		return objectInvalid(fmt.Sprintf("function %s is not an object and returned an ObjectReturn", fn.GetSlug()))
	}
	if e.objects == nil {
		return queue.NeverRetryError(ErrNoObjectStore)
	}
	in, err := objectInput(ctx, fn, runCtx.Events())
	if err != nil {
		return queue.NeverRetryError(fmt.Errorf("object run %s: %w", md.ID.RunID, err))
	}
	// a RunContext that is not the executor's own run instance has no
	// request info.  the return is then handled as a first return, and the
	// object id is read from the record below.
	var info objectRequestInfo
	if i, ok := runCtx.(*runInstance); ok {
		info = i.object
	}
	replay, objectID, saved := info.replay, info.objectID, info.saved

	ret, err := gen.ObjectReturn()
	if err != nil {
		return objectInvalid(fmt.Sprintf("invalid ObjectReturn: %s", err))
	}
	for _, name := range ret.Unsubscribe {
		if name == "" {
			return objectInvalid("object unsubscribe has no id")
		}
	}
	maxTTL := e.objectMaxSubscriptionTTL(ctx, domain.NewTenant(md.ID.Tenant.AccountID, md.ID.Tenant.EnvID))
	for _, sub := range ret.Subscribe {
		if err := validateObjectSubscribe(ctx, sub, maxTTL); err != nil {
			return err
		}
	}
	if len(ret.State) > consts.MaxObjectStateSize {
		return objectInvalid(fmt.Sprintf("object state is %d bytes, the limit is %d bytes", len(ret.State), consts.MaxObjectStateSize))
	}
	if len(ret.Card) > consts.MaxObjectCardSize {
		return objectInvalid(fmt.Sprintf("object card is %d bytes, the limit is %d bytes", len(ret.Card), consts.MaxObjectCardSize))
	}
	ttl := objectIdleTTL(fn)
	var after time.Duration
	if ret.Wake != nil && !ret.End {
		if ret.Wake.ID == "" {
			return objectInvalid("object wake has no id")
		}
		after, err = str2duration.ParseDuration(ret.Wake.After)
		if err != nil || after <= 0 {
			return objectInvalid(fmt.Sprintf("object wake %q has an invalid duration %q", ret.Wake.ID, ret.Wake.After))
		}
		// a longer wake keeps an idle instance alive past its TTL.  this cap
		// means every instance commits or expires within its TTL plus one
		// hour.
		if after > ttl {
			return objectInvalid(fmt.Sprintf("object wake %q is %s away, the limit is the idle_ttl of %s.  to wait longer, wake again from the wake run", ret.Wake.ID, after, ttl))
		}
		if e.shards == nil {
			return queue.NeverRetryError(fmt.Errorf("executor has no shard registry"))
		}
	}

	id := objects.NewScopedID(domain.NewTenant(md.ID.Tenant.AccountID, md.ID.Tenant.EnvID), md.ID.FunctionID, in.Scope, in.Key)
	output := ret.State
	var baseSnap *objects.Snapshot
	if !replay {
		baseSnap, err = e.resolveObjectSnapshot(ctx, id, info.snap)
		if err != nil {
			return err
		}
		if baseSnap != nil {
			objectID = baseSnap.ObjectID
		}
	}
	var existingSubs []objects.Subscription
	if !replay && !ret.End && objectID != (ulid.ULID{}) && e.objectInbox != nil && (len(ret.Subscribe) > 0 || len(ret.Unsubscribe) > 0) {
		existingSubs, err = e.objectInbox.Subscriptions(ctx, id.Tenant, objectID)
		if err != nil {
			return fmt.Errorf("error reading object subscriptions: %w", err)
		}
	}
	if !replay && !ret.End && len(ret.Subscribe) > 0 && e.objectInbox != nil && objectID != (ulid.ULID{}) {
		if err := checkObjectSubscriptionCount(existingSubs, ret.Subscribe, ret.Unsubscribe); err != nil {
			return err
		}
	}
	if ret.End {
		if replay {
			if saved != nil {
				if err := e.endObjectAgain(ctx, id, *saved); err != nil {
					return err
				}
			}
		} else {
			if err := e.saveObjectReturn(ctx, md.ID, savedObjectReturn{
				Return:  *ret,
				ObjectID:  objectID,
				Counter: ret.Version,
			}); err != nil {
				return err
			}
			endSnap := objects.Snapshot{ID: id}
			if baseSnap != nil && baseSnap.Counter == ret.Version {
				endSnap = *baseSnap
			}
			err := e.objects.End(ctx, endSnap)
			switch {
			case errors.Is(err, objects.ErrNotFound):
			case errors.Is(err, objects.ErrConflict):
				return objectInvalid(fmt.Sprintf("object state moved under the run, version %d is stale", ret.Version))
			case err != nil:
				return fmt.Errorf("error ending object instance: %w", err)
			}
			if err := e.cleanupEndedObject(ctx, id, objectID); err != nil {
				return err
			}
		}
	} else if !replay {
		if ret.Wake != nil {
			if err := e.enqueueObjectWake(ctx, *md, id, objectID, ret.Wake.ID, after); err != nil {
				return fmt.Errorf("error enqueueing object wake: %w", err)
			}
		}
		if err := e.enqueueObjectTick(ctx, *md, fn, id, objectID); err != nil {
			return fmt.Errorf("error enqueueing object tick: %w", err)
		}
		var commitBase objects.Snapshot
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
		commit := objects.Commit{
			Base:      commitBase,
			RunID:     md.ID.RunID,
			State:     ret.State,
			Card:      ret.Card,
			ExpiresAt: e.now().Add(expiry),
		}
		if objectID != (ulid.ULID{}) {
			if err := e.moveObjectExpire(ctx, *md, id, objectID, commit.ExpiresAt); err != nil {
				return fmt.Errorf("error moving object expiry: %w", err)
			}
			remainingSubs, err := e.unsubscribeObjectInboxes(ctx, id.Tenant, objectID, existingSubs, ret.Unsubscribe)
			if err != nil {
				return err
			}
			if err := e.subscribeObjectInboxes(ctx, *md, id, objectID, remainingSubs, ret.Subscribe); err != nil {
				return err
			}
		}
		snap, err := e.objects.Commit(ctx, commit)
		switch {
		case errors.Is(err, objects.ErrConflict):
			return objectInvalid(fmt.Sprintf("object state moved under the run, version %d is stale", ret.Version))
		case err != nil:
			return fmt.Errorf("error committing object state: %w", err)
		}
		output = snap.State
		if objectID != (ulid.ULID{}) {
			if err := e.upsertObjectIndex(ctx, id, snap); err != nil {
				e.log.Warn("error updating object scope index",
					"error", err,
					"run_id", md.ID.RunID,
					"object_id", objectID,
					"scope", id.Scope,
				)
			}
			if err := e.removeObjectInboxReads(ctx, id.Tenant, objectID, ret.Read); err != nil {
				e.log.Warn("error removing read events from object inbox",
					"error", err,
					"run_id", md.ID.RunID,
					"object_id", objectID,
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
	// response, so the RunComplete replaces the ObjectReturn there.
	if resp := runCtx.DriverResponse(); resp != nil {
		for i, op := range resp.Generator {
			if op != nil && op.Op == enums.OpcodeObjectReturn {
				resp.Generator[i] = &done
				break
			}
		}
	}
	e.deleteObjectInboxSnapshot(ctx, md.ID)
	return e.handleGeneratorFunctionFinished(ctx, runCtx, done, edge)
}

// deleteObjectInboxSnapshot deletes the inbox snapshot of an object run that is
// finished.  no request of the run reads it again.  a retry after the delete
// replays the return and does not call the SDK.  an error is logged, and the
// snapshot expires after objects.InboxTTL.
func (e *executor) deleteObjectInboxSnapshot(ctx context.Context, id sv2.ID) {
	if e.objectInbox == nil {
		return
	}
	tenant := domain.NewTenant(id.Tenant.AccountID, id.Tenant.EnvID)
	if err := e.objectInbox.DeleteSnapshot(ctx, tenant, id.RunID); err != nil {
		e.log.Error("error deleting object inbox snapshot",
			"error", err,
			"run_id", id.RunID,
		)
	}
}

// objectIdleTTL returns the function's idle TTL, or the default when it has
// none.  a config that did not go through sync, such as a test fixture, has
// no TTL.  without the default every wake is rejected and every commit
// expires the instance at once.
func objectIdleTTL(fn inngest.Function) time.Duration {
	if fn.Object.IdleTTL <= 0 {
		return consts.DefaultObjectIdleTTL
	}
	return fn.Object.IdleTTL
}

// resolveObjectSnapshot returns the snapshot a return is for.  when objectRequest
// already loaded it, it is returned directly; otherwise (e.g. a RunContext
// that is not the executor's own runInstance) it is loaded from the store.
// a missing record returns nil and no error.
func (e *executor) resolveObjectSnapshot(ctx context.Context, id objects.ID, snap *objects.Snapshot) (*objects.Snapshot, error) {
	if snap != nil {
		return snap, nil
	}
	loaded, err := e.objects.Load(ctx, id)
	switch {
	case errors.Is(err, objects.ErrNotFound):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("error loading object instance: %w", err)
	}
	return &loaded, nil
}

// saveObjectReturn writes the return under objects.ReturnStepID in run state.
// a step that already holds the same bytes counts as saved.  a step that
// holds other bytes is an error.
func (e *executor) saveObjectReturn(ctx context.Context, id sv2.ID, saved savedObjectReturn) error {
	data, err := json.Marshal(saved)
	if err != nil {
		return queue.NeverRetryError(fmt.Errorf("error encoding object return: %w", err))
	}
	_, err = e.smv2.SaveStep(ctx, id, objects.ReturnStepID, data)
	if errors.Is(err, state.ErrIdempotentResponse) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("error saving object return: %w", err)
	}
	return nil
}

// endObjectAgain deletes the record a replayed end is for, when the first
// end never landed.  the record is read first.  a record that is gone, or
// that a later trigger created, is left alone.  the saved counter is the
// compare and swap, so a record that moved since fails the run without
// retry like a first end.  a replayed end that does not conflict also cleans
// up the instance of the saved object id, since the first attempt can fail after
// the delete and before the cleanup.
func (e *executor) endObjectAgain(ctx context.Context, id objects.ID, saved savedObjectReturn) error {
	if saved.ObjectID == (ulid.ULID{}) {
		return nil
	}
	snap, err := e.objects.Load(ctx, id)
	switch {
	case errors.Is(err, objects.ErrNotFound):
		return e.cleanupEndedObject(ctx, id, saved.ObjectID)
	case err != nil:
		return fmt.Errorf("error loading object instance to end it again: %w", err)
	}
	if snap.ObjectID != saved.ObjectID {
		return e.cleanupEndedObject(ctx, id, saved.ObjectID)
	}
	endSnap := objects.Snapshot{
		ID:      id,
		ObjectID:  saved.ObjectID,
		Counter: saved.Counter,
	}
	if snap.Counter == saved.Counter {
		endSnap.Version = snap.Version
	}
	err = e.objects.End(ctx, endSnap)
	switch {
	case errors.Is(err, objects.ErrNotFound):
	case errors.Is(err, objects.ErrConflict):
		return objectInvalid(fmt.Sprintf("object state moved under the run, version %d is stale", saved.Counter))
	case err != nil:
		return fmt.Errorf("error ending object instance again: %w", err)
	}
	return e.cleanupEndedObject(ctx, id, saved.ObjectID)
}

// noObjectIdempotency disables queue idempotency for object timer and expiry
// items so completed items do not block a later enqueue with the same job id.
var noObjectIdempotency = time.Duration(0)

// resolveObjectShard uses the system queue shard when kind is set.  a wake
// uses the function's shard.
func (e *executor) resolveObjectShard(ctx context.Context, id objects.ID, kind *string) (queue.Scope, queue.QueueShard, error) {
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

// cleanupEndedObject cleans up the instance with objectID after a run ended it,
// and then dequeues the expiry item of the instance.  a missing item is not
// an error.  a leased item is dequeued too, and the queue then drops the
// check again that the item returns.  a cleanup error leaves the item in the
// queue, so the item cleans up the instance when no retry of the run does.
func (e *executor) cleanupEndedObject(ctx context.Context, id objects.ID, objectID ulid.ULID) error {
	if objectID == (ulid.ULID{}) {
		return nil
	}
	if err := e.cleanupObjectInstance(ctx, id, objectID); err != nil {
		return err
	}
	if e.shards == nil {
		return nil
	}
	kind := queue.KindObjectExpire
	_, shard, err := e.resolveObjectShard(ctx, id, &kind)
	if err != nil {
		return fmt.Errorf("error resolving shard for object expiry: %w", err)
	}
	err = shard.DequeueByJobID(ctx, queue.HashID(ctx, objectExpireJobID(objectID)))
	if err != nil && !errors.Is(err, queue.ErrQueueItemNotFound) {
		return fmt.Errorf("error dequeueing object expiry: %w", err)
	}
	return nil
}

// upsertObjectIndex writes or updates the scope index entry for a scoped object
// instance.  it is a no-op when no index is configured or the object is unscoped.
func (e *executor) upsertObjectIndex(ctx context.Context, id objects.ID, snap objects.Snapshot) error {
	if e.objectIndex == nil || id.Scope == "" || snap.ObjectID == (ulid.ULID{}) {
		return nil
	}
	// Touch extends the stored expiry by up to consts.MaxFunctionTimeout while
	// a run is in flight and the index is not rewritten then, so the entry
	// carries the same grace to stay listed.  the expiry job still removes it.
	expiresAt := snap.ExpiresAt
	if !expiresAt.IsZero() {
		expiresAt = expiresAt.Add(consts.MaxFunctionTimeout)
	}
	return e.objectIndex.Upsert(ctx, id.Tenant, objects.IndexEntry{
		ObjectID:     snap.ObjectID,
		FunctionID: id.FunctionID,
		Scope:      id.Scope,
		Key:        id.Key,
		Card:       snap.Card,
		UpdatedAt:  snap.UpdatedAt,
		ExpiresAt:  expiresAt,
	})
}

// cleanupObjectInstance removes what the instance with objectID leaves behind.
// it deletes every pause of objectID first, so events that arrive later match
// nothing, then removes the scope index entry, then removes each inbox the
// subscription index names, then the subscription index.  each step deletes
// only data keyed by objectID, so a later instance of the same key keeps its
// data and a second cleanup finds nothing to delete.
func (e *executor) cleanupObjectInstance(ctx context.Context, id objects.ID, objectID ulid.ULID) error {
	if objectID == (ulid.ULID{}) {
		return nil
	}
	if e.pm != nil {
		if err := e.pm.DeletePausesForRun(ctx, objectID, id.Tenant.EnvID()); err != nil {
			return fmt.Errorf("error deleting object inbox pauses: %w", err)
		}
	}
	if e.objectIndex != nil && id.Scope != "" {
		if err := e.objectIndex.Delete(ctx, id.Tenant, id.Scope, objectID); err != nil {
			return fmt.Errorf("error deleting object scope index entry: %w", err)
		}
	}
	if e.objectInbox == nil {
		return nil
	}
	subs, err := e.objectInbox.Subscriptions(ctx, id.Tenant, objectID)
	if err != nil {
		return fmt.Errorf("error reading object subscriptions: %w", err)
	}
	for _, sub := range subs {
		if err := e.removeObjectInbox(ctx, id.Tenant, objectID, sub); err != nil {
			return err
		}
	}
	if err := e.objectInbox.ClearSubscriptions(ctx, id.Tenant, objectID); err != nil {
		return fmt.Errorf("error deleting object subscriptions: %w", err)
	}
	return nil
}

// unsubscribeObjectInboxes removes the inboxes with the given names from the
// instance with objectID using the preloaded subscription list, returning the
// remaining subscriptions.  a name that the subscription index does not have
// is ignored, so a retry after a crash removes nothing twice.
func (e *executor) unsubscribeObjectInboxes(ctx context.Context, tenant domain.Tenant, objectID ulid.ULID, existing []objects.Subscription, names []string) ([]objects.Subscription, error) {
	if len(names) == 0 {
		return existing, nil
	}
	if e.objectInbox == nil {
		return nil, queue.NeverRetryError(fmt.Errorf("executor has no object inbox store"))
	}
	remaining := make([]objects.Subscription, 0, len(existing))
	for _, sub := range existing {
		if !slices.Contains(names, sub.Name) {
			remaining = append(remaining, sub)
			continue
		}
		if err := e.removeObjectInbox(ctx, tenant, objectID, sub); err != nil {
			return nil, err
		}
	}
	return remaining, nil
}

// removeObjectInbox removes one inbox of the instance with objectID.  it deletes
// the pause first, so events that arrive later match nothing, then the inbox
// and its events, then the entry in the subscription index.  an unsubscribe
// and the cleanup of the instance both use it.  a step that finds nothing to
// delete is not an error, so a retry after a crash finishes the removal.  an
// event that matched the pause before the delete can still create the inbox
// again.  InboxTTL removes it, and a later subscribe to the same name reads
// that event.
func (e *executor) removeObjectInbox(ctx context.Context, tenant domain.Tenant, objectID ulid.ULID, sub objects.Subscription) error {
	_, err := util.WithRetry(ctx, "object.removeObjectInbox", func(ctx context.Context) (struct{}, error) {
		if e.pm != nil && sub.Event != "" && sub.PauseID != uuid.Nil {
			idx := pauses.Index{
				WorkspaceID: tenant.EnvID(),
				EventName:   sub.Event,
			}
			pause, err := e.pm.PauseByID(ctx, idx, sub.PauseID)
			switch {
			case errors.Is(err, state.ErrPauseNotFound), err == nil && pause == nil:
			case err != nil:
				return struct{}{}, fmt.Errorf("error loading object inbox pause %q: %w", sub.Name, err)
			default:
				if err := e.pm.Delete(ctx, idx, *pause); err != nil {
					return struct{}{}, fmt.Errorf("error deleting object inbox pause %q: %w", sub.Name, err)
				}
				if e.exprAggregator != nil {
					if err := e.exprAggregator.RemovePause(ctx, pause); err != nil {
						e.log.Warn("error removing object inbox pause from the aggregator", "error", err)
					}
				}
			}
		}
		in := objects.Inbox{
			Tenant: tenant,
			ObjectID: objectID,
			Name:   sub.Name,
		}
		if err := e.objectInbox.Delete(ctx, in); err != nil {
			return struct{}{}, fmt.Errorf("error deleting object inbox %q: %w", sub.Name, err)
		}
		if err := e.objectInbox.RemoveSubscription(ctx, in); err != nil {
			return struct{}{}, fmt.Errorf("error removing object subscription %q: %w", sub.Name, err)
		}
		return struct{}{}, nil
	}, util.NewRetryConf())
	return err
}

// objectInboxPauseID returns the id of the pause that the run with runID writes
// to fill the inbox of sub in the instance with objectID.  a retry of the run
// gets the same id.  a subscribe in a later run gets a new id.  the pause store
// keeps a deleted pause id for 15 minutes, and a pause that is written again
// with that id in that time cannot be deleted later.
func objectInboxPauseID(objectID ulid.ULID, runID ulid.ULID, sub objects.Subscription) uuid.UUID {
	return inngest.DeterministicSha1UUID(objectID.String() + "\x00" + runID.String() + "\x00" + sub.Name + "\x00" + sub.Event + "\x00" + sub.If)
}

// expireObjectInstance deletes an expired record when its object id, counter,
// and expiry are still the ones in snap, then cleans up the instance and
// dequeues its expiry item.  it returns false when a touch, a commit, or a
// new open changed the record first, and that record is left alone.
func (e *executor) expireObjectInstance(ctx context.Context, snap objects.Snapshot) (bool, error) {
	err := e.objects.Expire(ctx, snap, e.now())
	switch {
	case errors.Is(err, objects.ErrNotFound):
	case errors.Is(err, objects.ErrConflict):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("error expiring object instance: %w", err)
	}
	if err := e.cleanupEndedObject(ctx, snap.ID, snap.ObjectID); err != nil {
		return false, err
	}
	return true, nil
}

// objectExpireMargin is how long after the expiry of an object record its expiry
// item runs.  the hosts that write the expiry and the host that runs the
// item can have clocks that differ a little.
const objectExpireMargin = time.Minute

// objectExpireErrorDelay is how long an expiry item waits after an error
// before it checks again.  the error does not use an attempt, because one
// item checks for the whole life of its instance and the queue drops an item
// with no attempts left.
const objectExpireErrorDelay = 5 * time.Minute

// errObjectNotExpired makes the queue run an expiry item again later.
var errObjectNotExpired = errors.New("object instance has not expired")

// handleObjectExpire deletes a matching expired record and cleans up its
// subscription data.  if the record is gone or has another ObjectID, it cleans
// up only the subscription data for the item's ObjectID.  a matching record
// with a future deadline requeues the item without using an attempt.
func (e *executor) handleObjectExpire(ctx context.Context, item queue.Item) error {
	payload, ok := item.Payload.(queue.PayloadObject)
	if !ok {
		return queue.NeverRetryError(fmt.Errorf("unexpected object expiry payload: %T", item.Payload))
	}
	if e.objects == nil {
		return queue.NeverRetryError(ErrNoObjectStore)
	}
	id := objects.NewScopedID(domain.NewTenant(item.Identifier.AccountID, item.Identifier.WorkspaceID), item.Identifier.WorkflowID, payload.Scope, payload.Key)
	at, err := e.checkObjectExpire(ctx, id, payload.ObjectID)
	if err != nil {
		e.log.Warn("error checking object expiry, checking again later",
			"error", err,
			"fn_id", item.Identifier.WorkflowID,
			"object_id", payload.ObjectID,
		)
		retry := e.now().Add(objectExpireErrorDelay)
		return queue.RetryAtError(queue.AlwaysRetryError(err), &retry)
	}
	if at == nil {
		return nil
	}
	return queue.RetryAtError(queue.AlwaysRetryError(errObjectNotExpired), at)
}

// checkObjectExpire uses the stored deadline because a touch or commit can
// move it after enqueue.  it returns the time to check again when the
// matching record has a future deadline.
func (e *executor) checkObjectExpire(ctx context.Context, id objects.ID, objectID ulid.ULID) (*time.Time, error) {
	for range 2 {
		snap, err := e.objects.Load(ctx, id)
		switch {
		case errors.Is(err, objects.ErrNotFound):
			return nil, e.cleanupObjectInstance(ctx, id, objectID)
		case err != nil:
			return nil, fmt.Errorf("error loading object instance to check its expiry: %w", err)
		}
		if snap.ObjectID != objectID {
			return nil, e.cleanupObjectInstance(ctx, id, objectID)
		}
		if snap.ExpiresAt.IsZero() {
			return nil, nil
		}
		now := e.now()
		if !snap.IsExpired(now) {
			at := snap.ExpiresAt.Add(objectExpireMargin)
			return &at, nil
		}
		// the record is deleted before the cleanup.  a cleanup that fails
		// then runs again on the next check, which finds no record.
		err = e.objects.Expire(ctx, snap, now)
		switch {
		case err == nil, errors.Is(err, objects.ErrNotFound):
			return nil, e.cleanupObjectInstance(ctx, id, objectID)
		case !errors.Is(err, objects.ErrConflict):
			return nil, fmt.Errorf("error expiring object instance: %w", err)
		}
		// a touch or a commit changed the record after the load.  the next
		// pass reads it again.
	}
	at := e.now().Add(objectExpireMargin)
	return &at, nil
}

// enqueueObjectWake puts one KindObjectWake item on the function's partition at
// now plus after.  the job id is wake:<object_id>:<wake id>, so a later
// return with the same wake id moves that item instead of adding one.
// a new instance of the same key has another object id, so its wake does not
// move the item of an ended instance.  the item has no run id, no
// semaphore, no concurrency key, and no idempotency period, so a wake id
// can be used again once its item ran.  an item that is leased right now is
// left alone, since that wake is already being turned into an input.  the
// requeue happens before the commit, so a commit conflict after it leaves
// the moved item at its new time.  the wake then runs at the time the
// losing run asked for, and the SDK sees a wake id its state may not know.
func (e *executor) enqueueObjectWake(ctx context.Context, md sv2.Metadata, id objects.ID, objectID ulid.ULID, wakeID string, after time.Duration) error {
	if e.shards == nil {
		return fmt.Errorf("executor has no shard registry")
	}
	jobID := objectTimerJobID(objectID, objects.InputWake, wakeID)
	at := e.now().Add(after)
	item := objectTimerItem(md, id, objectID, jobID, queue.KindObjectWake, objects.InputWake, wakeID)
	opts := queue.EnqueueOpts{
		IdempotencyPeriod: &noObjectIdempotency,
	}
	err := e.queue.Enqueue(ctx, item, at, opts)
	if !errors.Is(err, queue.ErrQueueItemExists) {
		return err
	}

	scope, shard, err := e.resolveObjectShard(ctx, id, nil)
	if err != nil {
		return fmt.Errorf("error resolving shard for object wake: %w", err)
	}
	err = e.queue.RequeueByJobID(ctx, scope, shard.Name(), jobID, at)
	switch {
	case errors.Is(err, queue.ErrQueueItemNotFound):
		return e.queue.Enqueue(ctx, item, at, opts)
	case errors.Is(err, queue.ErrQueueItemAlreadyLeased):
		e.log.Warn("object wake item is leased, leaving it in place",
			"job_id", jobID,
			"run_id", md.ID.RunID,
		)
		return nil
	}
	return err
}

// enqueueObjectTick puts one KindObjectTick item on the function's partition at
// now plus the function's tick.  the job id is tick:<object_id>, so a pending
// tick is kept and a second one is not added.  a pending tick of an ended
// instance has another object id and does not stop the tick of a new instance
// of the same key.  a function without a tick enqueues nothing.
func (e *executor) enqueueObjectTick(ctx context.Context, md sv2.Metadata, fn inngest.Function, id objects.ID, objectID ulid.ULID) error {
	if fn.Object == nil || fn.Object.Tick <= 0 {
		return nil
	}
	jobID := objectTimerJobID(objectID, objects.InputTick, "")
	at := e.now().Add(fn.Object.Tick)
	item := objectTimerItem(md, id, objectID, jobID, queue.KindObjectTick, objects.InputTick, "")
	err := e.queue.Enqueue(ctx, item, at, queue.EnqueueOpts{
		IdempotencyPeriod: &noObjectIdempotency,
	})
	if errors.Is(err, queue.ErrQueueItemExists) {
		return nil
	}
	return err
}

// enqueueObjectExpire puts the expiry item on a system queue so cleanup runs
// when the function is paused.  an item that is already queued keeps its
// time, and a finished item does not block a later enqueue.
func (e *executor) enqueueObjectExpire(ctx context.Context, md sv2.Metadata, id objects.ID, objectID ulid.ULID, expiresAt time.Time) error {
	if objectID == (ulid.ULID{}) || expiresAt.IsZero() {
		return nil
	}
	jobID := objectExpireJobID(objectID)
	kind := queue.KindObjectExpire
	item := objectTimerItem(md, id, objectID, jobID, kind, "", "")
	item.QueueName = &kind
	err := e.queue.Enqueue(ctx, item, expiresAt.Add(objectExpireMargin), queue.EnqueueOpts{
		IdempotencyPeriod: &noObjectIdempotency,
	})
	if errors.Is(err, queue.ErrQueueItemExists) {
		return nil
	}
	return err
}

// moveObjectExpire moves the expiry item of the instance with objectID to one
// margin past expiresAt, and enqueues it when it is missing.  a leased item
// is left as it is and queues itself again for the expiry it read.  when
// that read came before a commit, the cleanup of an instance that then goes
// idle runs up to consts.MaxFunctionTimeout late.
func (e *executor) moveObjectExpire(ctx context.Context, md sv2.Metadata, id objects.ID, objectID ulid.ULID, expiresAt time.Time) error {
	if objectID == (ulid.ULID{}) || expiresAt.IsZero() {
		return nil
	}
	if e.shards == nil {
		return e.enqueueObjectExpire(ctx, md, id, objectID, expiresAt)
	}
	kind := queue.KindObjectExpire
	_, shard, err := e.resolveObjectShard(ctx, id, &kind)
	if err != nil {
		return fmt.Errorf("error resolving shard for object expiry: %w", err)
	}
	err = shard.RequeueByJobID(ctx, objectExpireJobID(objectID), expiresAt.Add(objectExpireMargin))
	switch {
	case errors.Is(err, queue.ErrQueueItemNotFound):
		return e.enqueueObjectExpire(ctx, md, id, objectID, expiresAt)
	case errors.Is(err, queue.ErrQueueItemAlreadyLeased):
		return nil
	}
	return err
}

// finalizeFailedObjectRun deletes the inbox snapshot of an object run that
// finishes as failed or cancelled, and enqueues the tick so the instance
// keeps going.  a completed run did both in the ObjectReturn handler.  the
// function and the object record are loaded here, since the run stores
// nothing about the object beyond its semaphore.  the tick names the record
// by its ObjectID.  a record that is gone gets no tick, and a tick or a wake run of an ended instance
// enqueues no tick for a new instance of the same key.  the run is already
// final, so an error is logged and not returned.
func (e *executor) finalizeFailedObjectRun(ctx context.Context, md sv2.Metadata, status enums.StepStatus, events []json.RawMessage) {
	if status != enums.StepStatusFailed && status != enums.StepStatusCancelled {
		return
	}
	if e.objects == nil || e.queue == nil || e.fl == nil || len(events) == 0 {
		return
	}
	// an object run always carries its keyed semaphore, so a run without one
	// is not an object run and the function is not loaded for it.
	if len(md.Config.Semaphores) == 0 {
		return
	}
	ef, err := e.fl.LoadFunction(ctx, md.ID.Tenant.EnvID, md.ID.FunctionID)
	if err != nil {
		e.log.Warn("error loading function to tick a finished object run",
			"error", err,
			"run_id", md.ID.RunID,
		)
		return
	}
	if ef == nil || ef.Function == nil || ef.Function.Object == nil {
		return
	}
	e.deleteObjectInboxSnapshot(ctx, md.ID)
	if ef.Function.Object.Tick <= 0 {
		return
	}
	fn := *ef.Function
	in, err := objectInput(ctx, fn, events)
	if err != nil {
		e.log.Warn("object run finished and its tick could not be enqueued",
			"error", err,
			"run_id", md.ID.RunID,
		)
		return
	}
	id := objects.NewScopedID(domain.NewTenant(md.ID.Tenant.AccountID, md.ID.Tenant.EnvID), md.ID.FunctionID, in.Scope, in.Key)
	snap, err := e.objects.Load(ctx, id)
	switch {
	case errors.Is(err, objects.ErrNotFound):
		return
	case err != nil:
		e.log.Error("error loading object instance to tick a finished run",
			"error", err,
			"run_id", md.ID.RunID,
		)
		return
	}
	if snap.IsExpired(e.now()) {
		return
	}
	if in.Kind != objects.InputEvent && snap.ObjectID != in.ObjectID {
		return
	}
	if err := e.enqueueObjectTick(ctx, md, fn, id, snap.ObjectID); err != nil {
		e.log.Error("error enqueueing object tick after a finished run",
			"error", err,
			"run_id", md.ID.RunID,
		)
	}
}

// objectTimerJobID returns the queue job id of the tick, wake, or inbox item
// of an instance.  each lifecycle of a key has its own ObjectID, so the items
// of an ended instance and of a new instance of the same key are distinct
// queue items.
func objectTimerJobID(objectID ulid.ULID, kind string, inputID string) string {
	switch kind {
	case objects.InputWake:
		return objectJobID("wake", objectID, inputID)
	case objects.InputSubscription:
		return objectJobID("inbox", objectID, inputID)
	default:
		return objectJobID("tick", objectID, "")
	}
}

// objectExpireJobID returns the queue job id of the expiry item of the
// instance with objectID.  each record of a key has its own item.
func objectExpireJobID(objectID ulid.ULID) string {
	return objectJobID("expire", objectID, "")
}

func objectJobID(prefix string, objectID ulid.ULID, suffix string) string {
	var id [ulid.EncodedSize]byte
	_ = objectID.MarshalTextTo(id[:])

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

// objectTimerItem builds the queue item for a tick, a wake, or an expiry.  the
// item has the function, account, env, and app ids and no run id, no
// semaphore, and no concurrency key.  a tick or a wake creates its run when
// the item is handled.  the payload has the ObjectID of the record, which
// the handler compares with the record in the store.
func objectTimerItem(md sv2.Metadata, id objects.ID, objectID ulid.ULID, jobID string, kind string, input string, inputID string) queue.Item {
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
		Payload: queue.PayloadObject{
			Scope:  id.Scope,
			Key:    id.Key,
			Kind:   input,
			ID:     inputID,
			ObjectID: objectID,
		},
	}
}

// objectInboxMeta returns how many events each inbox gives this run.  the first
// request stats each subscribed inbox and saves its count and arrival-sequence
// watermark in InboxStore, and later requests and retries read it back.  the
// SDK fetches the events from the inbox API, which peeks only up to the saved
// watermark.  an instance with no subscriptions saves nothing and returns nil.
func (e *executor) objectInboxMeta(ctx context.Context, i *runInstance, tenant domain.Tenant, objectID ulid.ULID, subs []objects.Subscription, subsLoaded bool) (map[string]driver.SDKObjectInbox, error) {
	if e.objectInbox == nil {
		return nil, nil
	}
	snap, err := e.objectInbox.LoadSnapshot(ctx, tenant, i.md.ID.RunID)
	if err == nil {
		return sdkObjectInboxes(snap.Inboxes), nil
	}
	if !errors.Is(err, objects.ErrSnapshotNotFound) {
		return nil, fmt.Errorf("error loading object inbox snapshot: %w", err)
	}
	// a run that already has completed steps and no snapshot had no
	// subscriptions on its first request.  subscriptions only change on
	// ObjectReturn when the run ends, so later requests have none either.
	if len(i.md.Stack) > 0 {
		return nil, nil
	}
	if !subsLoaded {
		subs, err = e.objectInbox.Subscriptions(ctx, tenant, objectID)
		if err != nil {
			return nil, fmt.Errorf("error reading object subscriptions: %w", err)
		}
	}
	if len(subs) == 0 {
		return nil, nil
	}
	snap = objects.InboxSnapshot{
		ObjectID:  objectID,
		Inboxes: make(map[string]objects.InboxWatermark, len(subs)),
	}
	for _, sub := range subs {
		st, err := e.objectInbox.Stat(ctx, objects.Inbox{
			Tenant: tenant,
			ObjectID: objectID,
			Name:   sub.Name,
		})
		if err != nil {
			return nil, fmt.Errorf("error reading object inbox %q: %w", sub.Name, err)
		}
		snap.Inboxes[sub.Name] = objects.InboxWatermark{
			Count:  st.Count,
			MaxSeq: st.LastSeq,
		}
	}
	saved, err := e.objectInbox.SaveSnapshot(ctx, tenant, i.md.ID.RunID, snap)
	if err != nil {
		return nil, fmt.Errorf("error saving object inbox snapshot: %w", err)
	}
	return sdkObjectInboxes(saved.Inboxes), nil
}

// sdkObjectInboxes returns the number of events each inbox gives the run, for
// the object block of the SDK request.
func sdkObjectInboxes(inboxes map[string]objects.InboxWatermark) map[string]driver.SDKObjectInbox {
	if len(inboxes) == 0 {
		return nil
	}
	out := make(map[string]driver.SDKObjectInbox, len(inboxes))
	for name, mark := range inboxes {
		out[name] = driver.SDKObjectInbox{
			Count: mark.Count,
		}
	}
	return out
}

// objectMaxSubscriptionTTL returns the longest ttl of the tenant's object
// subscriptions.
func (e *executor) objectMaxSubscriptionTTL(ctx context.Context, tenant domain.Tenant) time.Duration {
	var ttl time.Duration
	if e.objectSubscriptionMaxTTL != nil {
		ttl = e.objectSubscriptionMaxTTL(ctx, tenant)
	}
	if ttl <= 0 {
		return objects.MaxSubscriptionTTL
	}
	return ttl
}

// validateObjectSubscribe checks one subscription of an ObjectReturn.  a ttl must
// be at least objects.MinSubscriptionTTL and no longer than maxTTL.
func validateObjectSubscribe(ctx context.Context, sub state.ObjectSubscribe, maxTTL time.Duration) error {
	if sub.ID == "" {
		return objectInvalid("object subscription has no id")
	}
	if sub.Event == "" {
		return objectInvalid(fmt.Sprintf("object subscription %q has no event", sub.ID))
	}
	if sub.TTL != "" {
		ttl, err := str2duration.ParseDuration(sub.TTL)
		if err != nil || ttl <= 0 {
			return objectInvalid(fmt.Sprintf("object subscription %q has an invalid ttl %q", sub.ID, sub.TTL))
		}
		if ttl < objects.MinSubscriptionTTL {
			return objectInvalid(fmt.Sprintf("object subscription %q has a ttl of %s, the minimum is %s", sub.ID, ttl, objects.MinSubscriptionTTL))
		}
		if ttl > maxTTL {
			return objectInvalid(fmt.Sprintf("object subscription %q has a ttl of %s, the limit is %s", sub.ID, ttl, maxTTL))
		}
	}
	if sub.If != "" {
		err := expressions.Validate(ctx, expressions.DefaultRestrictiveValidationPolicy(), sub.If)
		if errors.Is(err, expressions.ErrCompileFailed) {
			return objectInvalid(fmt.Sprintf("object subscription %q has an invalid if expression: %s", sub.ID, err))
		}
	}
	return nil
}

// checkObjectSubscriptionCount fails the run without retry when the new
// subscriptions take the instance past consts.MaxObjectSubscriptions inboxes.
// the unsubscribes of the same return are applied before the subscribes, so
// they are removed before the new ones are counted.
func checkObjectSubscriptionCount(existing []objects.Subscription, subs []state.ObjectSubscribe, unsubs []string) error {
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
	if len(inboxes) > consts.MaxObjectSubscriptions {
		return objectInvalid(fmt.Sprintf("object subscribes to %d inboxes, the limit is %d", len(inboxes), consts.MaxObjectSubscriptions))
	}
	return nil
}

// subscribeObjectInboxes adds each inbox to the subscription index of the
// instance with objectID, then writes the pause that fills the inbox.  the
// index comes first, so the cleanup of the instance finds every inbox a pause
// can push to.  the pause belongs to the instance and not to the run, so the
// cleanup deletes it with the other pauses of objectID.  a subscription that an
// earlier run made with the same event and expression is left as it is.  one
// with a different event or expression removes the old pause, inbox, and index
// entry first so the new subscription replaces it.  a retry of the same run
// writes the same entry and pause again, which changes nothing.  a
// subscription with a ttl gets a pause that expires at the ttl and a
// KindObjectSubscriptionExpire item that removes it then.  a subscription that
// is left as it is keeps the expiry it was created with.
func (e *executor) subscribeObjectInboxes(ctx context.Context, md sv2.Metadata, id objects.ID, objectID ulid.ULID, existing []objects.Subscription, subs []state.ObjectSubscribe) error {
	if len(subs) == 0 {
		return nil
	}
	if e.pm == nil || e.objectInbox == nil {
		return queue.NeverRetryError(fmt.Errorf("executor has no pause manager or object inbox store"))
	}
	byName := make(map[string]objects.Subscription, len(existing)+len(subs))
	for _, sub := range existing {
		byName[sub.Name] = sub
	}
	now := e.now()
	for _, sub := range subs {
		next := objects.Subscription{
			Name:  sub.ID,
			Event: sub.Event,
			If:    sub.If,
		}
		next.PauseID = objectInboxPauseID(objectID, md.ID.RunID, next)
		// validateObjectSubscribe already checked the ttl.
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
				if err := e.removeObjectInbox(ctx, id.Tenant, objectID, prev); err != nil {
					return err
				}
			}
		}
		in := objects.Inbox{
			Tenant: id.Tenant,
			ObjectID: objectID,
			Name:   sub.ID,
		}
		if err := e.objectInbox.AddSubscription(ctx, in, sub.Event, sub.If, next.PauseID); err != nil {
			return fmt.Errorf("error adding object subscription %q: %w", sub.ID, err)
		}
		byName[sub.ID] = next
		pause := state.Pause{
			ID:          next.PauseID,
			WorkspaceID: md.ID.Tenant.EnvID,
			Identifier: state.PauseIdentifier{
				RunID:      objectID,
				FunctionID: md.ID.FunctionID,
				AccountID:  md.ID.Tenant.AccountID,
			},
			// the pause store needs an expiry.  the cleanup of the instance
			// deletes the pause before then.
			Expires: state.Time(now.Add(consts.MaxWaitForEventTimeout)),
			Event:   &sub.Event,
			Subscribe: &state.PauseSubscribe{
				Inbox:     sub.ID,
				ObjectKey:   id.Key,
				ObjectScope: id.Scope,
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
		_, err := util.WithRetry(ctx, "pause.subscribeObjectInboxes", func(ctx context.Context) (int, error) {
			return e.pm.Write(ctx, idx, &pause)
		}, util.NewRetryConf(util.WithRetryConfRetryableErrors(pauses.WritePauseRetryableError)))
		if err != nil && !errors.Is(err, state.ErrPauseAlreadyExists) {
			return fmt.Errorf("error writing object inbox pause %q: %w", sub.ID, err)
		}
		if ttl > 0 {
			if err := e.enqueueObjectSubscriptionExpire(ctx, md, id, objectID, sub.ID, next.PauseID, now.Add(ttl)); err != nil {
				return fmt.Errorf("error enqueueing object subscription expiry %q: %w", sub.ID, err)
			}
		}
	}
	return nil
}

// enqueueObjectSubscriptionExpire puts the KindObjectSubscriptionExpire item of
// one subscription on a system queue, to run at the subscription's ttl.  the
// system queue runs the removal even when the account has no free
// concurrency.  the job id contains the pause id, so each subscription of a
// name has its own item and a retry of the same run keeps the item that is
// queued.
func (e *executor) enqueueObjectSubscriptionExpire(ctx context.Context, md sv2.Metadata, id objects.ID, objectID ulid.ULID, inboxID string, pauseID uuid.UUID, at time.Time) error {
	jobID := objectJobID("expired", objectID, inboxID+":"+pauseID.String())
	item := objectTimerItem(md, id, objectID, jobID, queue.KindObjectSubscriptionExpire, objects.InputExpired, inboxID)
	payload := item.Payload.(queue.PayloadObject)
	payload.PauseID = pauseID
	item.Payload = payload
	kind := queue.KindObjectSubscriptionExpire
	item.QueueName = &kind
	err := e.queue.Enqueue(ctx, item, at, queue.EnqueueOpts{
		IdempotencyPeriod: &noObjectIdempotency,
	})
	if errors.Is(err, queue.ErrQueueItemExists) {
		return nil
	}
	return err
}

// expireObjectSubscription removes the subscription of a
// KindObjectSubscriptionExpire item the way inbox.End does, and reports whether
// it removed one.  it removes nothing when the index has no subscription with
// the item's name and pause id, which is the case after an unsubscribe, a
// replace, or the cleanup of the instance.
func (e *executor) expireObjectSubscription(ctx context.Context, item queue.Item) (bool, error) {
	payload, ok := item.Payload.(queue.PayloadObject)
	if !ok {
		return false, queue.NeverRetryError(fmt.Errorf("unexpected object subscription expiry payload: %T", item.Payload))
	}
	if e.objectInbox == nil {
		return false, queue.NeverRetryError(fmt.Errorf("executor has no object inbox store"))
	}
	tenant := domain.NewTenant(item.Identifier.AccountID, item.Identifier.WorkspaceID)
	subs, err := e.objectInbox.Subscriptions(ctx, tenant, payload.ObjectID)
	if err != nil {
		return false, fmt.Errorf("error reading object subscriptions: %w", err)
	}
	for _, sub := range subs {
		if sub.Name != payload.ID || sub.PauseID != payload.PauseID {
			continue
		}
		if err := e.removeObjectInbox(ctx, tenant, payload.ObjectID, sub); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}

// removeObjectInboxReads removes the events with the ids the run read.  a
// remove by id that runs twice removes nothing the second time, so a second
// commit of the same run cannot remove events that arrived later.  a crash
// before the remove leaves the events in the inbox, and the next run reads
// them again.
func (e *executor) removeObjectInboxReads(ctx context.Context, tenant domain.Tenant, objectID ulid.ULID, read map[string][]ulid.ULID) error {
	if e.objectInbox == nil {
		return nil
	}
	for name, ids := range read {
		in := objects.Inbox{
			Tenant: tenant,
			ObjectID: objectID,
			Name:   name,
		}
		if err := e.objectInbox.Remove(ctx, in, ids); err != nil {
			return fmt.Errorf("error removing read events from object inbox %q: %w", name, err)
		}
	}
	return nil
}

// pushObjectInbox adds an event that matched an object inbox pause to the inbox,
// then enqueues the item that starts a run to read it.  the object record is
// not read.  an event that arrives after the instance ended goes into an inbox
// that nothing reads, and InboxTTL removes it.  a full inbox drops the event.
func (e *executor) pushObjectInbox(ctx context.Context, evt event.TrackedEvent, arrival *inboxArrival) error {
	if e.objectInbox == nil {
		return nil
	}
	data, err := json.Marshal(evt.GetEvent().Map())
	if err != nil {
		return fmt.Errorf("error encoding object inbox event: %w", err)
	}
	tenant := domain.NewTenant(arrival.id.Tenant.AccountID, arrival.id.Tenant.EnvID)
	in := objects.Inbox{
		Tenant: tenant,
		ObjectID: arrival.id.RunID,
		Name:   arrival.inbox,
	}
	err = e.objectInbox.Push(ctx, in, objects.InboxEvent{
		ID:    evt.GetInternalID(),
		Event: data,
	})
	if errors.Is(err, objects.ErrInboxFull) {
		e.log.Warn("object inbox is full, dropping event",
			"event_id", evt.GetInternalID(),
			"object_id", arrival.id.RunID,
			"inbox", arrival.inbox,
		)
		return nil
	}
	if err != nil {
		return fmt.Errorf("error pushing to object inbox %q: %w", arrival.inbox, err)
	}
	id := objects.NewScopedID(tenant, arrival.id.FunctionID, arrival.objectScope, arrival.objectKey)
	return e.enqueueObjectInbox(ctx, id, arrival.id.RunID, arrival.inbox)
}

// enqueueObjectInbox puts one KindObjectInbox item on the function's partition,
// to run now.  the job id is inbox:<object_id>:<inbox id>, so events that arrive
// while the item waits share one run.  an event that arrives while the item is
// leased adds no item, and the next tick or the next event reads it.
func (e *executor) enqueueObjectInbox(ctx context.Context, id objects.ID, objectID ulid.ULID, inboxID string) error {
	md := sv2.Metadata{
		ID: sv2.ID{
			FunctionID: id.FunctionID,
			Tenant: sv2.Tenant{
				AccountID: id.Tenant.AccountID(),
				EnvID:     id.Tenant.EnvID(),
			},
		},
	}
	jobID := objectTimerJobID(objectID, objects.InputSubscription, inboxID)
	item := objectTimerItem(md, id, objectID, jobID, queue.KindObjectInbox, objects.InputSubscription, inboxID)
	err := e.queue.Enqueue(ctx, item, e.now(), queue.EnqueueOpts{
		IdempotencyPeriod: &noObjectIdempotency,
	})
	if errors.Is(err, queue.ErrQueueItemExists) {
		return nil
	}
	return err
}
