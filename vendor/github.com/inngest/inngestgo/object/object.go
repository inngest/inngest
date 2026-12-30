// Package object holds the calls an object handler makes to say what happens
// after the run.  a handler ends with return object.Wake(ctx, id, d),
// return object.End(ctx), or return nil.  none of the calls hijack control.
// the calls are collected during the run and sent once, in the ObjectReturn
// opcode, when the handler returns nil.  the last call per id wins and End
// wins over Wake.
package object

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	sdkerrors "github.com/inngest/inngestgo/errors"
	"github.com/inngest/inngestgo/internal/event"
	"github.com/inngest/inngestgo/internal/fn"
	"github.com/inngest/inngestgo/internal/sdkrequest"
	"github.com/inngest/inngestgo/step"
)

// ErrNotInFunction is the panic value when an object call runs outside of an
// Inngest function call context.
var ErrNotInFunction = step.ErrNotInFunction

// SubscribeOpts configures a subscription.  Event is the event name.  If
// is a CEL expression over the event.  TTL is how long the subscription lives
// after it is created.  a zero TTL has no limit, and a negative TTL fails the
// run.  at the TTL the subscription is removed as Inbox.End removes it, and
// the instance runs once with Object.Kind set to expired and Object.ID set to the
// subscription id.  a run that is in progress at the TTL and subscribes again
// keeps the subscription, and the expired run does not happen.  a TTL below
// one minute or above the server's limit fails the run.
type SubscribeOpts struct {
	Event string
	If    string
	TTL   time.Duration
}

// Wake runs the instance again after the given duration.  the run that
// follows has Object.Kind set to wake and Object.ID set to id.
func Wake(ctx context.Context, id string, after time.Duration) error {
	mgr := manager(ctx, "object.Wake")
	if id == "" {
		fail(mgr, fmt.Errorf("object.Wake requires a non-empty id"))
	}
	if after <= 0 {
		fail(mgr, fmt.Errorf("object.Wake requires a duration above zero"))
	}
	mgr.Object().Wake(id, after)
	return nil
}

// End finishes the instance after this run.  the state is still committed.
func End(ctx context.Context) error {
	mgr := manager(ctx, "object.End")
	mgr.Object().End()
	return nil
}

// Subscribe puts each event that matches opts into the inbox id and runs
// the instance again.  the run that follows has Object.Kind set to
// subscription and Object.ID set to id.  each call sends the subscription, so
// a changed Event or If replaces the subscription with the same id.  a call
// with the same Event and If keeps the subscription and its expiry.  D is the
// type of the event data, as in ObjectInput.  an fsm cannot subscribe.
func Subscribe[D any](ctx context.Context, id string, opts SubscribeOpts) (*Inbox[D], error) {
	mgr := manager(ctx, "object.Subscribe")
	if mgr.ObjectKind() == fn.ObjectKindFSM {
		fail(mgr, fmt.Errorf("object.Subscribe called in an fsm.  an fsm cannot subscribe to events"))
	}
	if id == "" {
		fail(mgr, fmt.Errorf("object.Subscribe requires a non-empty id"))
	}
	if opts.Event == "" {
		fail(mgr, fmt.Errorf("object.Subscribe requires a non-empty event"))
	}
	if opts.TTL < 0 {
		fail(mgr, fmt.Errorf("object.Subscribe requires a ttl of zero or above"))
	}
	mgr.Object().Subscribe(id, opts.Event, opts.If, opts.TTL)
	return &Inbox[D]{id: id}, nil
}

// Inbox reads the events that a subscription put into its inbox.  a run
// reads only the events that were in the inbox when the run started.  reads
// never wait for events.  the server removes the events a run read after
// the run commits its state.  if the run fails, the next attempt reads the
// same events.
type Inbox[D any] struct {
	id string
}

// Next returns the next unread event, or nil when the run has no unread
// events.  an event whose data does not decode into D returns an error and
// is deleted from the inbox when the handler returns nil.
func (i *Inbox[D]) Next(ctx context.Context) (*event.GenericEvent[D], error) {
	mgr := manager(ctx, "inbox.Next")
	events, err := i.read(ctx, mgr, 1)
	if err != nil || len(events) == 0 {
		return nil, err
	}
	return &events[0], nil
}

// Batch returns all unread events.  with n, it returns at most n events.
// when the data of an event does not decode into D, Batch returns the
// events before it and an error.  that event is deleted from the inbox when
// the handler returns nil, and the events after it stay unread.
func (i *Inbox[D]) Batch(ctx context.Context, n ...int) ([]event.GenericEvent[D], error) {
	mgr := manager(ctx, "inbox.Batch")
	limit := -1
	switch {
	case len(n) > 1, len(n) == 1 && n[0] <= 0:
		fail(mgr, fmt.Errorf("inbox.Batch requires one limit above zero, or no limit"))
	case len(n) == 1:
		limit = n[0]
	}
	return i.read(ctx, mgr, limit)
}

// End removes the subscription and deletes the events in its inbox when the
// handler returns nil.
func (i *Inbox[D]) End(ctx context.Context) error {
	return Unsubscribe(ctx, i.id)
}

func (i *Inbox[D]) read(ctx context.Context, mgr sdkrequest.InvocationManager, n int) ([]event.GenericEvent[D], error) {
	var out []event.GenericEvent[D]
	err := sdkrequest.ReadObjectInbox(ctx, mgr, i.id, n, func(raw json.RawMessage) error {
		var ev event.GenericEvent[D]
		if err := json.Unmarshal(raw, &ev); err != nil {
			return err
		}
		out = append(out, ev)
		return nil
	})
	return out, err
}

// Unsubscribe removes the subscription with the given id.
func Unsubscribe(ctx context.Context, id string) error {
	mgr := manager(ctx, "object.Unsubscribe")
	if id == "" {
		fail(mgr, fmt.Errorf("object.Unsubscribe requires a non-empty id"))
	}
	mgr.Object().Unsubscribe(id)
	return nil
}

// manager returns the invocation manager for an object run.  it panics with
// ErrNotInFunction outside of a function and fails the run without retry
// when the function is not an object or the call is inside a step callback.
func manager(ctx context.Context, name string) sdkrequest.InvocationManager {
	mgr, ok := sdkrequest.Manager(ctx)
	if !ok {
		panic(ErrNotInFunction)
	}
	if !mgr.IsObject() {
		fail(mgr, fmt.Errorf("%s called outside an object function", name))
	}
	if step.IsWithinStep(ctx) {
		fail(mgr, fmt.Errorf("%s called inside a step.  call it from the handler body", name))
	}
	return mgr
}

// fail ends the run with the error and no retry.
func fail(mgr sdkrequest.InvocationManager, err error) {
	mgr.SetErr(sdkerrors.NoRetryError(err))
	panic(sdkrequest.ControlHijack{})
}
