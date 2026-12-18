package state

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/inngest/inngest/pkg/util"
	"github.com/oklog/ulid/v2"
	"go.opentelemetry.io/otel/trace"
)

const (
	// PauseLeaseDuration is the lifetime that a pause's lease is valid for.
	PauseLeaseDuration = 5 * time.Second
)

var (
	// ErrStepIncomplete is returned when requesting output for a step that
	// has not yet completed.
	ErrStepIncomplete = fmt.Errorf("step has not yet completed")
	// ErrPauseNotFound is returned when attempting to lease or consume a pause
	// that doesn't exist within the backing state store.
	ErrPauseNotFound       = fmt.Errorf("pause not found")
	ErrInvokePauseNotFound = fmt.Errorf("invoke pause not found")
	ErrPauseNotInBuffer    = fmt.Errorf("pause not in buffer")
	ErrRunNotFound         = fmt.Errorf("run not found in state store")
	// ErrPauseLeased is returned when attempting to lease a pause that is
	// already leased by another event.
	ErrPauseLeased         = fmt.Errorf("pause already leased")
	ErrPauseAlreadyExists  = fmt.Errorf("pause already exists")
	ErrSignalConflict      = fmt.Errorf("signal wait already exists for another run")
	ErrIdentifierExists    = fmt.Errorf("identifier already exists")
	ErrIdentifierTombstone = fmt.Errorf("run for idempotency key is done")
	ErrInvalidIdentifier   = fmt.Errorf("identifier is not a valid ULID")
	ErrFunctionCancelled   = fmt.Errorf("function cancelled")
	ErrFunctionComplete    = fmt.Errorf("function completed")
	ErrFunctionFailed      = fmt.Errorf("function failed")
	ErrFunctionOverflowed  = fmt.Errorf("function has too many steps")
	ErrDuplicateResponse   = fmt.Errorf("duplicate response")
	// ErrIdempotentResponse is used when saving a step's result, and indicates that the step
	// already had the exact data in the state store.  This allows higher level code to save
	// the same step data multiple times relying on this error for idempotency checking.
	ErrIdempotentResponse = fmt.Errorf("idempotent response")
	ErrEventNotFound      = fmt.Errorf("event not found in state store")
	ErrFunctionPaused     = fmt.Errorf("function is paused")
	ErrStateOverflowed    = fmt.Errorf("state is too large")
	// ErrTimeoutTooLong is returned when a sleep or wait is scheduled further
	// into the future than the maximum allowed duration (one year).
	ErrTimeoutTooLong = fmt.Errorf("timeout exceeds the maximum duration")
	// ErrObjectInvalid is returned when an object run's response cannot be
	// committed, such as an ObjectReturn next to other opcodes, a stale
	// version, or a state over consts.MaxObjectStateSize.  the run fails
	// without retry.
	ErrObjectInvalid = fmt.Errorf("object return is invalid")
	// Error Connect Retry Errors
	ErrConnectWorkerCapacity = fmt.Errorf("connect workers at capacity")
	// ErrConnectNoHealthyConnection halts a run when routing finds no healthy
	// Connect worker connection, before anything is forwarded; it is always
	// retried and never consumes an attempt.
	ErrConnectNoHealthyConnection = fmt.Errorf("no healthy connect worker connection")
)

const (
	// ConnectNoHealthyConnectionRetryDelay is the fixed requeue delay while no
	// healthy Connect worker connection exists.  Always-retry errors never
	// advance the attempt, so without it every halted run would re-check
	// routing at the attempt-0 backoff.
	ConnectNoHealthyConnectionRetryDelay = time.Minute
	// ConnectNoHealthyConnectionRetryJitter spreads halted runs so a
	// reconnecting worker is not hit by every queued run at once.
	ConnectNoHealthyConnectionRetryJitter = 10 * time.Second
)

// IsMigration signals JIT-migration source cleanup; backends must skip pause
// cleanup since the run is still ongoing.
type DeleteOpts struct {
	IsMigration bool
}

type DeleteOption func(*DeleteOpts)

func WithIsMigration() DeleteOption {
	return func(o *DeleteOpts) { o.IsMigration = true }
}

func ApplyDeleteOpts(opts []DeleteOption) DeleteOpts {
	var o DeleteOpts
	for _, fn := range opts {
		fn(&o)
	}
	return o
}

const (
	// InngestErrFunctionOverflowed is the public error code for ErrFunctionOverflowed
	InngestErrFunctionOverflowed = "InngestErrFunctionOverflowed"
	// InngestErrStateOverflowed is the public error code for ErrStateOverflowed
	InngestErrStateOverflowed = "InngestErrStateOverflowed"
	// InngestErrTimeoutTooLong is the public error code for ErrTimeoutTooLong
	InngestErrTimeoutTooLong = "InngestErrTimeoutTooLong"
	// InngestErrObjectInvalid is the public error code for ErrObjectInvalid.
	InngestErrObjectInvalid = "InngestErrObjectInvalid"
	// InngestErrInternal is the public error code for runs that can't
	// continue because of a system error.
	InngestErrInternal = "InngestErrInternal"
)

// Identifier represents the unique identifier for a workflow run.
type Identifier struct {
	RunID ulid.ULID `json:"runID"`
	// WorkflowID tracks the internal ID of the function
	WorkflowID uuid.UUID `json:"wID"`
	// WorkflowVersion tracks the version of the function that was live
	// at the time of the trigger.
	WorkflowVersion int `json:"wv"`
	// EventID tracks the event ID that started the function.
	EventID ulid.ULID `json:"evtID"`
	// BatchID tracks the batch ID for the function, if the function uses batching.
	BatchID *ulid.ULID `json:"bID,omitempty"`
	// EventIDs tracks all the events associated with the function run
	EventIDs []ulid.ULID `json:"eventIDs"`
	// Key represents a unique user-defined key to be used as part of the
	// idempotency key.  This is appended to the workflow ID and workflow
	// version to create a full idempotency key (via the IdempotencyKey() method).
	//
	// If this is not present the RunID is used as this value.
	Key string `json:"key,omitempty"`
	// AccountID represents the account ID for this run
	AccountID uuid.UUID `json:"aID"`
	// WorkspaceID represents the ws ID for this run
	WorkspaceID uuid.UUID `json:"wsID"`
	// AppID represents the app ID for this run
	AppID uuid.UUID `json:"appID"`
	// If this is a rerun, the original run ID is stored here.
	OriginalRunID *ulid.ULID `json:"oRunID,omitempty"`
	// ReplayID stores the ID of the replay, if this identifier belongs to a replay.
	ReplayID *uuid.UUID `json:"rID,omitempty"`
	// PriorityFactor is the overall priority factor for this particular function
	// run.  This allows individual runs to take precedence within the same queue.
	// The higher the number (up to consts.PriorityFactorMax), the higher priority
	// this run has.  All next steps will use this as the factor when scheduling
	// future edge jobs (on their first attempt).
	PriorityFactor *int64 `json:"pf,omitempty"`
	// CustomConcurrencyKeys stores custom concurrency keys for this function run.  This
	// allows us to use custom concurrency keys for each job when processing steps for
	// the function, with cached expression results.
	// Deprecated: use CustomConcurrencyKeys on item instead
	CustomConcurrencyKeys []CustomConcurrency `json:"cck,omitempty"`
	// Semaphores stores the semaphore constraints acquired by the start job.
	// Persisted so that Finalize() can release manual-release semaphores.
	Semaphores []constraintapi.Semaphore `json:"sem,omitempty"`
}

type CustomConcurrency struct {
	// Key represents the actual evaluated concurrency key,
	// in the format of "$prefix:$id:$key" as generated by inngest.Concurrency.Evaluate.
	Key string `json:"k,omitempty"`
	// Hash represents the hash of the concurrency expression - unevaluated -
	// as defined in the function.  This lets us look up the latest concurrency
	// values as defined in the most recent version of the function and use
	// these concurrency values.  Without this, it's impossible to adjust concurrency
	// for in-progress functions.
	Hash string `json:"h,omitempty"`
	// Limit represents the limit at the time the function started.  If the concurrency
	// key is removed from the fn definition, this pre-computed value will be used instead.
	//
	// NOTE: If the value is removed from the last deployed function we could also disregard
	// this concurrency key.
	Limit int `json:"l"`

	// UnhashedEvaluatedKeyValue stores the unhashed evaluated key value.
	// This is only set after Schedule() or backlog normalization.
	UnhashedEvaluatedKeyValue string `json:"-"`
}

func (c CustomConcurrency) Validate() error {
	// Keys must always be in the format of "$prefix:$id:$key", in which prefix
	// is one of "f" | "e" | "a", depending on function, env, or account-level scopes.
	if len(c.Key) < 5 {
		return fmt.Errorf("invalid custom concurrency key length")
	}
	if c.Limit < 0 {
		return fmt.Errorf("invalid custom concurrency key limit")
	}
	switch c.Key[0] {
	case 'f', 'e', 'a':
	default:
		return fmt.Errorf("unknown concurrency key scope: %v", c.Key[0])
	}
	parts := strings.Split(c.Key, ":")
	if len(parts) != 3 {
		return fmt.Errorf("invalid custom concurrency key format")
	}
	return nil
}

// ParseKey returns the key's concurrency scope, the scope ID (fn or acct ID), the hash,
// or an error if the concurrency key is invalid.
func (c CustomConcurrency) ParseKey() (scope enums.ConcurrencyScope, id uuid.UUID, xxhash string, err error) {
	// Keys must always be in the format of "$prefix:$id:$key", in which prefix
	// is one of "f" | "e" | "a", depending on function, env, or account-level scopes.
	//
	// An example key is `f:${uuid}:${hash}`.
	if len(c.Key) < 5 { // Note: Minimum length is 5, eg. "f:1:1"
		return enums.ConcurrencyScopeFn, id, "", err
	}

	// TODO: Dont allocate, get index of colons and use offsets
	parts := strings.Split(c.Key, ":")
	if len(parts) != 3 {
		// Invalid by default
		return enums.ConcurrencyScopeFn, id, "", err
	}

	id, err = uuid.Parse(parts[1])

	switch parts[0] {
	case "f":
		return enums.ConcurrencyScopeFn, id, parts[2], err
	case "e":
		return enums.ConcurrencyScopeEnv, id, parts[2], err
	case "a":
		return enums.ConcurrencyScopeAccount, id, parts[2], err
	default:
		return enums.ConcurrencyScopeFn, id, parts[2], err
	}
}

// IdempotencyKey returns the unique key used to represent this single workflow
// run, across all steps.
//
// NOT to be used for step/queue idempotency keys; this is exclusively used for
// run-level idempotency. For that purpose, use `Metadata.IdempotencyKey()`.
func (i Identifier) IdempotencyKey() string {
	key := i.Key
	if i.Key == "" {
		return fmt.Sprintf("%s:%s", util.XXHash(i.WorkflowID), util.XXHash(i.RunID.String()))
	}
	return key
}

// Metadata must be stored for each workflow run, allowing the runner to inspect
// when the execution started, the number of steps enqueued, and the number of
// steps finalized.
//
// Pre-1.0, this is the only way to detect whether a function's execution has
// finished.  Functions may have many parallel branches with conditional execution.
// Given this, no single step can tell whether it's the last step within a function.
type Metadata struct {
	// Identifier stores the full identifier for the run, such that the only
	// thing needed to load the State run is the run ID.
	Identifier Identifier `json:"id"`

	// Status returns the function status for this run.
	Status enums.RunStatus `json:"status"`

	// Debugger represents whether this function was started via the debugger.
	Debugger bool `json:"debugger"`

	// RunType indicates the run type for this particular flow.  This allows
	// us to store whether this is eg. a manual retry
	RunType *string `json:"runType,omitempty"`

	// Name stores the name of the workflow as it started.
	//
	// DEPRECATED
	Name string `json:"name"`

	// Version represents the version of _metadata_ in particular.
	//
	// TODO: This should be removed and made specific to each particular state
	// implementation.
	Version int `json:"version"`

	// StartedAt records the time when the function started
	StartedAt time.Time `json:"sat"`

	// RequestVersion represents the executor request versioning/hashing style
	// used to manage state.
	//
	// TS v3, Go, Rust, Elixir, and Java all use the same hashing style (1).
	//
	// TS v1 + v2 use a unique hashing style (0) which cannot be transferred
	// to other languages.
	//
	// This lets us send the hashing style to SDKs so that we can execute in
	// the correct format with backcompat guarantees built in.
	//
	// NOTE: We can only know this the first time an SDK is responding to a step.
	RequestVersion int `json:"rv"`

	// Context allows storing any other contextual data in metadata.
	Context map[string]any `json:"ctx,omitempty"`

	// DisableImmediateExecution is used to tell the SDK whether it should
	// disallow immediate execution of steps as they are found.
	DisableImmediateExecution bool `json:"disableImmediateExecution,omitempty"`

	// SpanID is the spanID used for this function run.
	SpanID string `json:"sid"`
	HasAI  bool   `json:"hasAI,omitempty"`
}

func (md *Metadata) GetSpanID() (*trace.SpanID, error) {
	if md.SpanID != "" {
		sid, err := trace.SpanIDFromHex(md.SpanID)
		return &sid, err
	}

	return nil, fmt.Errorf("invalid otel spanID")
}

type MetadataUpdate struct {
	DisableImmediateExecution bool      `json:"disableImmediateExecution,omitempty"`
	RequestVersion            int       `json:"rv"`
	StartedAt                 time.Time `json:"sat"`
	HasAI                     bool      `json:"hasAI,omitempty"`
}

// State represents the current state of a fn run.  It is data-structure
// agnostic;  each backing store can change the structure of the state to
// suit its implementation.
//
// It is assumed that, once initialized, state does not error when returning
// data for the given identifier.
type State interface {
	// Metadata returns the run metadata, including the started at time
	// as well as the pending count.
	Metadata() Metadata

	// Identifier returns the identifier for this functionrun.
	Identifier() Identifier

	// RunID returns the ID for the specific run.
	RunID() ulid.ULID

	// WorkflowID returns the workflow ID for the run
	WorkflowID() uuid.UUID

	// Stack returns a slice of step IDs representing the order in which
	// data is saved to the state store.  This, in effect, strongly orders
	// function steps so that we know the sequence of completed steps.
	Stack() []string

	// Event is the root data that triggers the workflow, which is typically
	// an Inngest event.
	Event() map[string]any

	// Events is the list of events that are used to trigger the workflow,
	// which is typically a list of Inngest event.
	Events() []map[string]any

	// Actions returns a map of all output from each individual action.
	Actions() map[string]any

	// Errors returns all actions that have errored.
	Errors() map[string]error

	// ActionID returns the action output or error for the given ID.
	ActionID(id string) (any, error)

	// ActionComplete returns whether the action with the given ID has finished,
	// ie. has completed with data stored in state.
	//
	// Note that if an action has errored this should return false.
	ActionComplete(id string) bool

	CronSchedule() *string
	IsCron() bool
}

// PauseDeleter manages pause deletion for runs.
type PauseDeleter interface {
	DeletePausesForRun(ctx context.Context, runID ulid.ULID, workspaceID uuid.UUID) error
}

// Manager represents a state manager which can both load and mutate state.
type Manager interface {
	StateLoader
	Mutater
}

// FunctionNotifier is an optional interface that state stores can fulfil,
// invoking callbacks when functions start, complete, error, or permanently
// fail. These callbacks cannot error;  they are not retried. Callbacks are
// called after the state store commits state for functions.
//
// This exists on state stores as states manage the distributed waitgroup
// counts monitoring the number of running steps;  once this counter reaches
// zero the function completes.  Only the state store can monitor when
// functions truly complete successfully.
//
// If a state store fulfils this interface these notifications will be
// called.
type FunctionNotifier interface {
	// OnFunctionStatus adds a new callback which is invoked each time
	// a function changes status.
	OnFunctionStatus(f FunctionCallback)
}

type FunctionCallback func(context.Context, Identifier, enums.RunStatus)

// StateLoader allows loading of previously stored state based off of a given Identifier.
type StateLoader interface {
	// Exists checks whether the run ID exists.
	Exists(ctx context.Context, accountId uuid.UUID, runID ulid.ULID) (bool, error)

	// Metadata returns run metadata for the given identifier.  It may be cheaper
	// than a full load in cases where only the metadata is necessary.
	Metadata(ctx context.Context, accountId uuid.UUID, runID ulid.ULID) (*Metadata, error)

	// Load returns run state for the given identifier.
	Load(ctx context.Context, accountId uuid.UUID, runID ulid.ULID) (State, error)
}

// FunctionLoader loads function definitions based off of an identifier.
type FunctionLoader interface {
	// LoadFunction should always return the latest live version of a function
	LoadFunction(ctx context.Context, envID, fnID uuid.UUID) (*ExecutorFunction, error)
}

type ExecutorFunction struct {
	Function *inngest.Function `json:"function"`
	// Paused indicates whether the function is currently paused.
	Paused bool `json:"paused"`
}

// Mutater mutates state for a given identifier, storing the state and returning
// the new state.
//
// It accepst any starting state as its input.  This is usually, and locally in dev,
// a map[string]interface{} containing event data.
type Mutater interface {
	// New creates a new state for the given run ID, using the event as the input data for the root workflow.
	//
	// If the IdempotencyKey within Identifier already exists, the state implementation should return
	// ErrIdentifierExists.
	New(ctx context.Context, input Input) (State, error)

	UpdateMetadata(ctx context.Context, accountId uuid.UUID, runID ulid.ULID, md MetadataUpdate) error

	// Delete removes state from the state store.
	Delete(ctx context.Context, i Identifier, opts ...DeleteOption) error

	// SetStatus sets a status specifically.
	SetStatus(ctx context.Context, i Identifier, status enums.RunStatus) error

	// SaveResponse saves the driver response for the attempt to the backing state store.
	//
	// SaveResponse must only be called to commit a steps data to state, eg. for final errors
	// or for step output.
	SaveResponse(
		ctx context.Context,
		i Identifier,
		stepID string,
		marshalledOutput string,
	) (hasPending bool, err error)

	// ConsumePause consumes a pause, writing the consumed data to state.
	ConsumePause(ctx context.Context, p Pause, opts ConsumePauseOpts) (ConsumePauseResult, error)
}

type MemoizedStep struct {
	ID   string `json:"id"`
	Data any    `json:"data"`
}

type SignalStepReturn struct {
	Signal string          `json:"signal"`
	Data   json.RawMessage `json:"data"`
}

// Input is the input for creating new state.  The required fields are Workflow,
// Identifier and Input;  the rest of the data is stored within the state store as
// metadata.
type Input struct {
	// Identifier represents the identifier
	Identifier Identifier

	// EventBatchData is the input data for initializing the workflow run,
	// which is a list of EventData
	EventBatchData []map[string]any

	// Debugger represents whether this function was started via the debugger.
	Debugger bool

	// RunType indicates the run type for this particular flow.  This allows
	// us to store whether this is eg. a manual retry
	RunType *string `json:"runType,omitempty"`

	// Steps allows users to specify pre-defined steps to run workflows from
	// arbitrary points.
	Steps []MemoizedStep

	// StepInputs allows users to specify pre-defined step inputs to run
	// workflows from arbitrary points.
	StepInputs []MemoizedStep

	// Context is additional context for the run stored in metadata.
	Context map[string]any

	// SpanID is the id used for the new function run
	SpanID string

	// RequestVersion represents the executor request versioning/hashing style
	// used to manage state.
	RequestVersion *int

	// ScheduledAt is the time the run was due to start.
	ScheduledAt time.Time
}
