package fn

import (
	"encoding/json"

	"github.com/inngest/inngestgo/internal/event"
)

// Input is the input data passed to your function.  It is comprised of the triggering event
// and call context.
type Input[DATA any] struct {
	Event    event.GenericEvent[DATA]   `json:"event"`
	Events   []event.GenericEvent[DATA] `json:"events"`
	InputCtx InputCtx                   `json:"ctx"`
}

type InputCtx struct {
	Env        string `json:"env"`
	FunctionID string `json:"fn_id"`
	RunID      string `json:"run_id"`
	StepID     string `json:"step_id"`
	Attempt    int    `json:"attempt"`
	RequestID  string `json:"request_id"`
	JobID      string `json:"job_id"`
}

// ObjectInputKind says what started an object run.
type ObjectInputKind string

const (
	// ObjectInputEvent is a run started by a triggering event.
	ObjectInputEvent ObjectInputKind = "event"
	// ObjectInputSubscription is a run started by an event the instance
	// subscribed to.  ObjectCtx.ID is the subscription id.
	ObjectInputSubscription ObjectInputKind = "subscription"
	// ObjectInputWake is a run started by a wake the instance asked for.
	// ObjectCtx.ID is the wake id.
	ObjectInputWake ObjectInputKind = "wake"
	// ObjectInputTick is a run started by the tick interval in the object
	// config.
	ObjectInputTick ObjectInputKind = "tick"
	// ObjectInputExpired is a run started after a subscription reached its
	// ttl and was removed.  ObjectCtx.ID is the subscription id.
	ObjectInputExpired ObjectInputKind = "expired"
)

// ObjectInput is the read-only input to an object handler.  Event, Events, and
// InputCtx match Input so the handler reads both through the same
// reflection path.  the state is the handler's third argument.
type ObjectInput[EVENT any] struct {
	Event    event.GenericEvent[EVENT]   `json:"event"`
	Events   []event.GenericEvent[EVENT] `json:"events"`
	InputCtx InputCtx                    `json:"ctx"`
	Object   ObjectCtx
}

// ObjectCtx says what kind of input started this run.  ID is the wake id or
// the subscription id for those kinds and empty otherwise.  Version is the
// state version the run loaded.
type ObjectCtx struct {
	Kind ObjectInputKind
	ID   string
	// Key is the value of the object's key expression for this instance.
	Key     string
	Version int64
}

// StatefulFunction is a function with a state record per key.
// InitialState returns the state for an instance that has no commit yet.
type StatefulFunction interface {
	InitialState() json.RawMessage
}
