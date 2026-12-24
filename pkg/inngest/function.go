package inngest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strings"
	"time"

	petname "github.com/dustinkirkland/golang-petname"
	"github.com/fatih/structs"
	"github.com/google/uuid"
	"github.com/gosimple/slug"
	multierror "github.com/hashicorp/go-multierror"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution/driver/schemes"
	"github.com/inngest/inngest/pkg/expressions"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/syscode"
	"github.com/inngest/inngest/pkg/util"
	"github.com/inngest/inngest/pkg/util/strduration"
	"github.com/inngest/inngest/pkg/util/strtimeout"
	"github.com/xhit/go-str2duration/v2"
)

const (
	DefaultStepName = "step-1"
)

// DeployedFunction reresents a synced function deployed to an Inngest environment.
//
// This contains the function definition, alongside tenant identifiers and whether the
// function is paused, draining, etc.
type DeployedFunction struct {
	// ID is an internal surrogate key representing this function.
	ID uuid.UUID
	// Slug is the function slug.
	Slug string
	// Function represents the deployed function
	Function Function
	// AccountID represents the account that the function is owned by
	AccountID uuid.UUID
	// EnvironmentID represents the environment that the function is deployed to
	EnvironmentID uuid.UUID
	// AppID represents the app that the function belongs to
	AppID uuid.UUID
	// AppName represents the app ID defined in user code.
	AppName string
	// PausedAt, if non-zero, indicates that the function is paused as of the given time.
	PausedAt time.Time
	// ArchivedAt, if non-zero, indicates that the function is archived as of the given time.
	ArchivedAt time.Time
	// DrainedAt, if non-zero, indicates that the function is draining as of the given time.
	DrainedAt time.Time
}

type ScheduledCronTrigger struct {
	Expression string
	Jitter     time.Duration
}

// Function represents a step function which is triggered whenever an event
// is received or on a schedule.  In essence, it contains:
//
// - Triggers, which represent when a function is invoked
//
// - Steps, which represent the individual steps of actions that the function calls.
//
// A function may be simple (ie. only having a single step) or complex (ie. many
// steps).  Simple functions are easy:  run the single step's action.  Complex functions
// represent steps as a DAG, with edges between the trigger and each step.
type Function struct {
	// ConfigVersion represents the configuration version.  This lets us add or change
	// JSON definitions within functions when unmarshalling.
	ConfigVersion int `json:"cv,omitempty"`

	// ID is an internal surrogate key representing this function.
	ID uuid.UUID `json:"id"`

	// FunctionVersion represents the version of this specific function.  The same
	// function ID may be updated many times over the lifetime of a function; this
	// represents the specific version for the functon ID.
	//
	// deprecated:  this should be removed.
	FunctionVersion int `json:"fv"`

	// Name is the descriptive name for the function
	Name string `json:"name"`

	// Slug is the human-friendly ID for the function
	Slug string `json:"slug"`

	// Object represents the config if this function is an object
	Object *Object `json:"object,omitempty"`

	// Metadata is free-form JSON the SDK attaches to the function.
	Metadata map[string]any `json:"metadata,omitempty"`

	Priority *Priority `json:"priority,omitempty"`

	// Timeouts represents timeouts for a function.
	Timeouts *Timeouts `json:"timeouts,omitempty"`

	// ConcurrencyLimits allows limiting the concurrency of running functions, optionally constrained
	// by individual concurrency keys.
	//
	// Users may specify up to 2 concurrency keys.
	Concurrency *ConcurrencyLimits `json:"concurrency,omitempty"`

	Debounce *Debounce `json:"debounce,omitempty"`

	// Checkpint represents checkpointing configuration.  If nil, checkpointing
	// is not enabled for this function.
	//
	// Note that checkpointing is an SDK concern and is not controlled by the executor.
	// This is included in function configuration for the UI only.
	Checkpoint *Checkpoint `json:"checkpoint,omitempty"`

	// Trigger represnets the trigger for the function.
	Triggers MultipleTriggers `json:"triggers"`

	// EventBatch determines how the function will process a list of incoming events
	EventBatch *EventBatchConfig `json:"batchEvents,omitempty"`

	// RateLimit allows specifying custom rate limiting for the function.  A RateLimit is
	// hard rate limiting:  any function invocations over the rate limit will be ignored and
	// will never run.
	RateLimit *RateLimit `json:"rateLimit,omitempty"`

	// Throttle represents a soft rate limit for gating function starts.  Any function runs
	// over the throttle period will be enqueued in the backlog to run at the next available
	// time.
	Throttle *Throttle `json:"throttle,omitempty"`

	// Cancel specifies cancellation signals for the function
	Cancel []Cancel `json:"cancel,omitempty"`

	// Singleton ensures that only one instance of the function runs at a time for a given key.
	// If another invocation is received while an instance is running, the behavior depends on
	// the mode property: `skip` will drop the new invocation, `cancel` will cancel the
	// running instance and start the new one.
	Singleton *Singleton `json:"singleton,omitempty"`

	// Actions represents the actions to take for this function.  If empty, this assumes
	// that we have a single action specified in the current directory using
	Steps []Step `json:"steps,omitempty"`

	// Driver represents driver parameters for executing the Inngest function.  Typically,
	// this is an HTTP driver with a URL.
	//
	// Sometimes, we may include additional information for eg. sync-based functions.
	Driver FunctionDriver `json:"driver,omitzero"`
}

func (f Function) MaxAttempts() int {
	if len(f.Steps) == 0 {
		return consts.DefaultRetryCount
	}
	// TODO: Improve this please...
	return f.Steps[0].RetryCount() + 1
}

func (f Function) HasCronExpression(cron string) bool {
	for _, f := range f.Triggers {
		if f.CronTrigger != nil && f.CronTrigger.Cron == cron {
			return true
		}
	}
	return false
}

type RateLimit struct {
	// Limit is how often the function can be called within the specified period
	Limit uint `json:"limit"`
	// Period represents the time period for throttling the function
	Period string `json:"period"`
	// Key is an optional string to constrain throttling using event data.  For
	// example, if you want to throttle incoming notifications based off of a user's
	// ID in an event you can use the following key: "{{ event.user.id }}".  This ensures
	// that we throttle functions for each user independently.
	Key *string `json:"key,omitempty"`
}

func (r RateLimit) IsValid(ctx context.Context) error {
	if r.Limit <= 0 {
		return errors.New("limit must be greater than 0")
	}

	if r.Key != nil {
		if err := expressions.Validate(ctx, nil, *r.Key); err != nil {
			return fmt.Errorf("key is invalid: %w", err)
		}
	}

	if r.Period == "" {
		return errors.New("period must be specified")
	}
	dur, err := str2duration.ParseDuration(r.Period)
	if err != nil {
		return fmt.Errorf("failed to parse time duration: %w", err)
	}
	if dur > consts.FunctionIdempotencyPeriod {
		return fmt.Errorf("period must be less than %s", consts.FunctionIdempotencyPeriod)
	}

	return nil
}

// DeterministicUUID returns a deterministic V3 UUID based off of the SHA1
// hash of the function's name.
func (f *Function) DeterministicUUID() uuid.UUID {
	return DeterministicSha1UUID(f.Name + f.URI().String())
}

// Object is the config for a function that keeps state per key.  each input
// is one run.
type Object struct {
	// Kind names the SDK's type of object, for the dashboard, docs, and
	// validation.  the executor runs every kind the same way.
	Kind string `json:"kind"`
	// Scope is an optional expression over the event that partitions object
	// instances by sub-tenant (e.g. "event.data.user_id").  when set, object
	// identity is (fn, scope, key) and instances are indexed under scope.
	Scope string `json:"scope,omitempty"`
	// Key is an expression over the event that picks the object state.
	Key     string        `json:"key"`
	Tick    time.Duration `json:"tick,omitempty"`
	IdleTTL time.Duration `json:"idle_ttl,omitempty"`
}

// objectKinds lists the values Object.Kind accepts.
var objectKinds = map[string]struct{}{
	"object": {},
	"fsm":    {},
	"agent":  {},
}

// objectJSON is the wire shape of Object.  tick and idle_ttl are str2duration
// strings such as "30s", the same as throttle.period.
type objectJSON struct {
	Kind    string `json:"kind"`
	Scope   string `json:"scope,omitempty"`
	Key     string `json:"key"`
	Tick    string `json:"tick,omitempty"`
	IdleTTL string `json:"idle_ttl,omitempty"`
}

func (o *Object) UnmarshalJSON(in []byte) error {
	input := objectJSON{}
	if err := json.Unmarshal(in, &input); err != nil {
		return err
	}

	o.Kind = input.Kind
	o.Scope = input.Scope
	o.Key = input.Key
	o.Tick = 0
	// an object synced without idle_ttl gets the default here, so the stored
	// config always names the TTL that commits use.
	o.IdleTTL = consts.DefaultObjectIdleTTL

	var err error
	if input.Tick != "" {
		if o.Tick, err = str2duration.ParseDuration(input.Tick); err != nil {
			return fmt.Errorf("The object tick of '%s' is invalid: %w", input.Tick, err)
		}
	}
	if input.IdleTTL != "" {
		if o.IdleTTL, err = str2duration.ParseDuration(input.IdleTTL); err != nil {
			return fmt.Errorf("The object idle_ttl of '%s' is invalid: %w", input.IdleTTL, err)
		}
	}
	return nil
}

func (o Object) MarshalJSON() ([]byte, error) {
	out := objectJSON{
		Kind:  o.Kind,
		Scope: o.Scope,
		Key:   o.Key,
	}
	if o.Tick != 0 {
		out.Tick = str2duration.String(o.Tick)
	}
	if o.IdleTTL != 0 {
		out.IdleTTL = str2duration.String(o.IdleTTL)
	}
	return json.Marshal(out)
}

// Throttle represents concurrency over time.
type Throttle struct {
	// Limit is how often the function can be called within the specified period.  The
	// minimum limit is 1.
	Limit uint `json:"limit"`
	// Period represents the time period for throttling the function.  The minimum
	// granularity is a single second.
	Period time.Duration `json:"period"`
	// Burst...
	Burst uint `json:"burst"`
	// Key is an optional string to constrain throttling using event data.  For
	// example, if you want to throttle incoming notifications based off of a user's
	// ID in an event you can use the following key: "{{ event.user.id }}".  This ensures
	// that we throttle functions for each user independently.
	Key *string `json:"key,omitempty"`
}

func (t *Throttle) UnmarshalJSON(in []byte) error {
	if t == nil {
		t = &Throttle{}
	}

	var err error
	input := struct {
		Limit  uint    `json:"limit"`
		Period string  `json:"period"`
		Burst  uint    `json:"burst"`
		Key    *string `json:"key,omitempty"`
	}{}
	if err = json.Unmarshal(in, &input); err != nil {
		return err
	}

	t.Limit = input.Limit
	t.Burst = input.Burst
	t.Key = input.Key
	t.Period, err = str2duration.ParseDuration(input.Period)

	// Normalization
	if t.Limit == 0 {
		t.Limit = 1
	}
	return err
}

func (t Throttle) MarshalJSON() ([]byte, error) {
	s := structs.New(t)
	s.TagName = "json"
	val := s.Map()
	// convert period to a string.
	val["period"] = str2duration.String(t.Period)
	return json.Marshal(val)
}

// Timeouts represents timeouts for the function. If any of the timeouts are hit, the function
// will be marked as cancelled with a cancellation reason.
type Timeouts struct {
	// Start represents the timeout for starting a function.  If the time between scheduling
	// and starting a function exceeds this value, the function will be cancelled.  Note that
	// this is inclusive of time between retries.
	//
	// A function may exceed this duration because of concurrency limits, throttling, etc.
	Start *string `json:"start,omitempty"`

	// Finish represents the time between a function starting and the function finishing.
	// If a function takes longer than this time to finish, the function is marked as cancelled.
	// The start time is taken from the time that the first successful function request begins,
	// and does not include the time spent in the queue before the function starts.
	//
	// Note that if the final request to a function begins before this timeout, and completes
	// after this timeout, the function will succeed.
	Finish *string `json:"finish,omitempty"`
}

func (t Timeouts) StartDuration() *time.Duration {
	if t.Start == nil || *t.Start == "" {
		return nil
	}
	if dur, err := str2duration.ParseDuration(*t.Start); err == nil {
		return &dur
	}
	return nil
}

func (t Timeouts) FinishDuration() *time.Duration {
	if t.Finish == nil || *t.Finish == "" {
		return nil
	}
	if dur, err := str2duration.ParseDuration(*t.Finish); err == nil {
		return &dur
	}
	return nil
}

type Priority struct {
	Run *string `json:"run"`
}

type Debounce struct {
	Key     *string `json:"key,omitempty"`
	Period  string  `json:"period"`
	Timeout *string `json:"timeout,omitempty"`
}

func (d Debounce) TimeoutDuration() *time.Duration {
	if d.Timeout == nil || *d.Timeout == "" {
		return nil
	}
	if dur, err := str2duration.ParseDuration(*d.Timeout); err == nil {
		return &dur
	}
	return nil
}

// validateOptionalDuration returns an error if val is set to anything other than
// a non-negative duration.  Empty strings are allowed, as the duration accessors
// treat them as unset.  Those accessors also ignore values they can't parse, so
// these must be rejected when the function is validated.
func validateOptionalDuration(name string, val *string) error {
	if val == nil || *val == "" {
		return nil
	}
	dur, err := str2duration.ParseDuration(*val)
	if err != nil {
		return fmt.Errorf("The %s of '%s' is invalid: %w", name, *val, err)
	}
	if dur < 0 {
		return fmt.Errorf("The %s of '%s' must not be negative", name, *val)
	}
	return nil
}

// Cancel represents a cancellation signal for a function.  When specified, this
// will set up pauses which automatically cancel the function based off of matching
// events and expressions.
type Cancel struct {
	Event   string  `json:"event"`
	Timeout *string `json:"timeout,omitempty"`
	If      *string `json:"if,omitempty"`
}

// ConcurrencyLimit returns the limit for the function itself, ie. the concurrnecy limit
// set without keys and scoped to the function.
func (f Function) ConcurrencyLimit() int {
	if f.Concurrency != nil {
		return f.Concurrency.PartitionConcurrency()
	}
	return 0
}

// GetSlug returns the function slug, defaulting to creating a slug of the function name.
func (f Function) GetSlug() string {
	if f.Slug != "" {
		return f.Slug
	}
	return strings.ToLower(slug.Make(f.Name))
}

// IsScheduled indicates if the function is a cron function or not
func (f Function) IsScheduled() bool {
	for _, t := range f.Triggers {
		if t.CronTrigger != nil {
			return true
		}
	}
	return false
}

// ScheduleExpression returns all the cron expression strings for the function
func (f Function) ScheduleExpressions() []string {
	cronTriggers := f.ScheduleTriggers()

	var cronExpressions []string
	for _, t := range cronTriggers {
		cronExpressions = append(cronExpressions, t.Expression)
	}
	return cronExpressions
}

// ScheduleTriggers returns all cron trigger expressions together with their parsed jitter.
// Jitter validation is expected to have already occurred at the registration boundary
// via CronTrigger.Validate(). If parsing fails here, jitter defaults to zero.
func (f Function) ScheduleTriggers() []ScheduledCronTrigger {
	var cronTriggers []ScheduledCronTrigger
	for _, t := range f.Triggers {
		if t.CronTrigger == nil {
			continue
		}

		jitter, err := t.CronTrigger.JitterDuration()
		if err != nil {
			logger.StdlibLogger(context.Background()).Warn("unparseable cron jitter, defaulting to zero")
		}

		cronTriggers = append(cronTriggers, ScheduledCronTrigger{
			Expression: t.CronTrigger.Cron,
			Jitter:     jitter,
		})
	}
	return cronTriggers
}

// CronJitter returns the parsed jitter duration for the given cron expression,
// or zero if the expression is not found or jitter is not configured.
func (f Function) CronJitter(expr string) time.Duration {
	for _, t := range f.ScheduleTriggers() {
		if t.Expression == expr {
			return t.Jitter
		}
	}
	return 0
}

func (f Function) IsBatchEnabled() bool {
	if f.EventBatch == nil {
		return false
	}
	return f.EventBatch.IsEnabled()
}

// Validate returns an error if the function definition is invalid.
func (f Function) Validate(ctx context.Context) error {
	var err error
	if f.Name == "" {
		err = multierror.Append(err, fmt.Errorf("A function name is required"))
	}

	if f.Concurrency != nil {
		if cerr := f.Concurrency.Validate(ctx); cerr != nil {
			err = multierror.Append(err, cerr)
		}
	}

	if terr := f.Triggers.Validate(ctx); terr != nil {
		err = multierror.Append(err, terr)
	}

	if f.EventBatch != nil {
		if berr := f.EventBatch.IsValid(ctx); berr != nil {
			err = multierror.Append(err, berr)
		}

		if len(f.Cancel) > 0 {
			err = multierror.Append(err, syscode.Error{
				Code:    syscode.CodeComboUnsupported,
				Message: "Batching and cancellation are mutually exclusive",
			})
		}

		if f.Debounce != nil {
			err = multierror.Append(err, syscode.Error{
				Code:    syscode.CodeComboUnsupported,
				Message: "Batching and debouncing are mutually exclusive",
			})
		}

		if f.Singleton != nil {
			err = multierror.Append(err, syscode.Error{
				Code:    syscode.CodeComboUnsupported,
				Message: "Batching and singletons are mutually exclusive",
			})
		}

	}

	for _, step := range f.Steps {
		if step.Name == "" {
			err = multierror.Append(err, fmt.Errorf("All steps must have a name"))
		}

		uri, serr := url.Parse(step.URI)
		if serr != nil {
			err = multierror.Append(err, fmt.Errorf("Steps must have a valid URI"))
		}
		switch uri.Scheme {
		case "http", "https", "ws", "wss":
			continue
		default:
			if !schemes.Registered(uri.Scheme) {
				err = multierror.Append(err, fmt.Errorf("Non-supported step schema: %s", uri.Scheme))
			}
		}
	}

	if f.Driver.URI == "" {
		// Backwards compatible functions:  we used to store driver information in "steps", allowing DAGs
		// in functions.  We no longer need this.
		if len(f.Steps) != 1 {
			err = multierror.Append(err, fmt.Errorf("Functions must contain one step"))
		}
	}

	// Validate priority expression
	if f.Priority != nil && f.Priority.Run != nil {
		if _, exprErr := expressions.NewExpressionEvaluator(ctx, *f.Priority.Run); exprErr != nil {
			err = multierror.Append(err, fmt.Errorf("Priority.Run expression is invalid: %s", exprErr))
		}
		// NOTE: Priority.Run is not valid when batch is enabled.
		if f.EventBatch != nil {
			err = multierror.Append(err, fmt.Errorf("A function cannot specify Priority.Run and Batch together"))
		}
	}

	if f.Timeouts != nil {
		if terr := validateOptionalDuration("start timeout", f.Timeouts.Start); terr != nil {
			err = multierror.Append(err, terr)
		}
		if terr := validateOptionalDuration("finish timeout", f.Timeouts.Finish); terr != nil {
			err = multierror.Append(err, terr)
		}
	}

	// Validate cancellation expressions and timeouts
	for _, c := range f.Cancel {
		if c.Timeout != nil {
			if _, terr := strtimeout.ParseTimeout(*c.Timeout, time.Now); terr != nil {
				err = multierror.Append(err, fmt.Errorf("Cancellation timeout is invalid: %w", terr))
			}
		}
		if c.If != nil {
			if exprErr := expressions.Validate(ctx, expressions.DefaultRestrictiveValidationPolicy(), *c.If); exprErr != nil {
				err = multierror.Append(err, fmt.Errorf("Cancellation expression is invalid: %s", exprErr))
			}
		}
	}

	if len(f.Cancel) > consts.MaxCancellations {
		err = multierror.Append(err, fmt.Errorf("This function exceeds the max number of cancellation events: %d", consts.MaxCancellations))
	}

	if f.Debounce != nil {
		if f.Debounce.Key != nil && *f.Debounce.Key == "" {
			// Some clients may send an empty string.
			f.Debounce.Key = nil
		}
		if f.Debounce.Key != nil {
			// Ensure the expression is valid if present.
			if exprErr := expressions.Validate(ctx, nil, *f.Debounce.Key); exprErr != nil {
				err = multierror.Append(err, fmt.Errorf("Debounce expression is invalid: %s", exprErr))
			}
		}

		period, perr := str2duration.ParseDuration(f.Debounce.Period)
		if perr != nil {
			err = multierror.Append(err, fmt.Errorf("The debounce period of '%s' is invalid: %w", f.Debounce.Period, perr))
		}
		if period < consts.MinDebouncePeriod {
			err = multierror.Append(err, fmt.Errorf("The debounce period of '%s' is less than the min of: %s", f.Debounce.Period, consts.MinDebouncePeriod))
		}
		if period > consts.MaxDebouncePeriod {
			err = multierror.Append(err, fmt.Errorf("The debounce period of '%s' is greater than the max of: %s", f.Debounce.Period, consts.MaxDebouncePeriod))
		}
		if terr := validateOptionalDuration("debounce timeout", f.Debounce.Timeout); terr != nil {
			err = multierror.Append(err, terr)
		}
	}

	// Validate rate limit expression
	if f.RateLimit != nil {
		if rateLimitErr := f.RateLimit.IsValid(ctx); rateLimitErr != nil {
			err = multierror.Append(err, rateLimitErr)
		}
	}

	if f.Object != nil {
		if oerr := f.validateObject(ctx); oerr != nil {
			err = multierror.Append(err, oerr)
		}
	}

	return err
}

// validateObject checks the object block against the rest of the config.  a
// singleton, function concurrency, a keyed step concurrency limit, or a
// sync endpoint is rejected.  an object takes one input per run, so batching
// and debouncing are rejected.
func (f Function) validateObject(ctx context.Context) error {
	var err error

	if f.Object.Key == "" {
		err = multierror.Append(err, fmt.Errorf("An object key is required"))
	} else if exprErr := expressions.Validate(ctx, nil, f.Object.Key); exprErr != nil {
		err = multierror.Append(err, fmt.Errorf("Object key expression is invalid: %s", exprErr))
	}

	if f.Object.Scope != "" {
		if exprErr := expressions.Validate(ctx, nil, f.Object.Scope); exprErr != nil {
			err = multierror.Append(err, fmt.Errorf("Object scope expression is invalid: %s", exprErr))
		}
	}

	if _, ok := objectKinds[f.Object.Kind]; !ok {
		err = multierror.Append(err, fmt.Errorf("The object kind of '%s' is invalid: must be one of object, fsm, agent", f.Object.Kind))
	}

	if f.Object.Tick < 0 {
		err = multierror.Append(err, fmt.Errorf("The object tick of '%s' must not be negative", f.Object.Tick))
	}
	if f.Object.IdleTTL < consts.MinObjectIdleTTL || f.Object.IdleTTL > consts.MaxObjectIdleTTL {
		err = multierror.Append(err, fmt.Errorf("The object idle_ttl of '%s' must be between %s and %s", f.Object.IdleTTL, consts.MinObjectIdleTTL, consts.MaxObjectIdleTTL))
	}
	// each tick run commits and moves the expiry.  a tick that the queue
	// runs after the instance expired finds nothing, and the object stops.
	if f.Object.Tick > 0 && f.Object.Tick > f.Object.IdleTTL-consts.MinObjectTickTTLGap {
		err = multierror.Append(err, fmt.Errorf("The object tick of '%s' must be at least %s less than the idle_ttl of '%s'", f.Object.Tick, consts.MinObjectTickTTLGap, f.Object.IdleTTL))
	}

	// a driver metadata type of "sync" selects the httpv2 sync driver.  a
	// sync request carries no object block, so the run has no state to work
	// on.
	if typ, _ := f.Driver.Metadata["type"].(string); typ == "sync" {
		err = multierror.Append(err, syscode.Error{
			Code:    syscode.CodeComboUnsupported,
			Message: "An object cannot run on a sync endpoint",
		})
	}

	if f.Singleton != nil {
		err = multierror.Append(err, syscode.Error{
			Code:    syscode.CodeComboUnsupported,
			Message: "Objects and singletons are mutually exclusive",
		})
	}
	if f.IsBatchEnabled() {
		err = multierror.Append(err, syscode.Error{
			Code:    syscode.CodeComboUnsupported,
			Message: "Objects and batching are mutually exclusive",
		})
	}
	if f.Debounce != nil {
		err = multierror.Append(err, syscode.Error{
			Code:    syscode.CodeComboUnsupported,
			Message: "Objects and debouncing are mutually exclusive",
		})
	}

	if f.Concurrency != nil && len(f.Concurrency.Fn) > 0 {
		err = multierror.Append(err, syscode.Error{
			Code:    syscode.CodeComboUnsupported,
			Message: "An object cannot set function concurrency.  An object always runs one input per key",
		})
	}
	if f.Concurrency != nil && f.Concurrency.hasKeyedStepLimit() {
		err = multierror.Append(err, syscode.Error{
			Code:    syscode.CodeComboUnsupported,
			Message: "Objects and keyed step concurrency limits are mutually exclusive",
		})
	}

	return err
}

// RunPriorityFactor returns the run priority factor for this function, given an input event.
func (f Function) RunPriorityFactor(ctx context.Context, event map[string]any) (int64, error) {
	if f.Priority == nil || f.Priority.Run == nil {
		return 0, nil
	}

	// Validate the expression first.
	if err := expressions.Validate(ctx, nil, *f.Priority.Run); err != nil {
		return 0, fmt.Errorf("Priority.Run expression is invalid: %s", err)
	}

	expr, err := expressions.NewExpressionEvaluator(ctx, *f.Priority.Run)
	if err != nil {
		// This should never happen.
		return 0, fmt.Errorf("Priority.Run expression is invalid: %s", err)
	}

	val, err := expr.Evaluate(ctx, expressions.NewData(map[string]any{"event": event}))
	if err != nil {
		return 0, fmt.Errorf("Priority.Run expression errored: %s", err)
	}

	var result int64

	switch v := val.(type) {
	case int:
		result = int64(v)
	case int64:
		result = v
	case float64:
		// Event data is JSON-decoded, so numbers in expressions
		// evaluate as CEL doubles. Accept integral values and reject
		// anything with a fractional part or outside the int64 range.
		if v != math.Trunc(v) || v >= float64(uint64(1)<<63) || v < math.MinInt64 {
			return 0, fmt.Errorf("Priority.Run expression returned non-int: %v", val)
		}
		result = int64(v)
	default:
		return 0, fmt.Errorf("Priority.Run expression returned non-int: %v", val)
	}

	// Apply bounds
	if result > consts.PriorityFactorMax {
		return consts.PriorityFactorMax, nil
	}
	if result < consts.PriorityFactorMin {
		return consts.PriorityFactorMin, nil
	}

	return result, nil
}

// URI returns the function's URI.  It is expected that the function has already been
// validated.
func (f Function) URI() *url.URL {
	if f.Driver.URI == "" {
		// Backcompat - use the step URI if the function driver doesnt exist.
		if url, _ := url.Parse(f.Steps[0].URI); url != nil {
			return url
		}
	}

	if url, _ := url.Parse(f.Driver.URI); url != nil {
		return url
	}
	return &url.URL{}
}

// DeterministicAppUUID returns a deterministic V3 UUID based off of the SHA1
// hash of the app's URL.
func DeterministicAppUUID(url string) uuid.UUID {
	return DeterministicSha1UUID(url)
}

// DeterministicSha1UUID returns a deterministic V3 UUID based off of the SHA1
// hash of the input string.
func DeterministicSha1UUID(str string) uuid.UUID {
	return util.DeterministicUUID([]byte(str))
}

func RandomID() (string, error) {
	// Generate a 6 character long hex string.  This is the suffix to
	// our DSN prefix, which decreases the chance of collosion by 1/16,777,216.
	// This makes the total chance of collisions from an _empty_ keyspace
	// 1 in 3,435,034,312,704 (we'll ignore birthday problems).
	byt := make([]byte, 3)
	if _, err := rand.Read(byt); err != nil {
		return "", fmt.Errorf("error generating ID: %w", err)
	}
	petname.NonDeterministicMode()
	return fmt.Sprintf("%s-%s", petname.Generate(2, "-"), hex.EncodeToString(byt)), nil
}

type Singleton struct {
	// Key is an optional string used to scope singleton execution based on event data.
	// For example, to ensure only one function runs at a time per user, you can set the key to
	// "{{ event.user.id }}". This guarantees that only one instance runs for each unique key.
	Key *string `json:"key,omitempty"`

	// Mode determines how to handle a new run when another singleton instance is already active.
	// Use `skip` to skip the new run, or `cancel` to stop the current instance and run the new one.
	Mode enums.SingletonMode `json:"mode"`
}

// Checkpoint represents checkpoint configuration.
type Checkpoint struct {
	// BatchSteps represents the maximum number of steps to execute before checkpointing. When this
	// limit is hit, checkpointing will occur and the SDK will block until checkpointing completes.
	//
	// This must be higher than zero to enable batching of steps.  When enabled with BatchInterval,
	// whichever limit is hit first will checkpoint steps.
	BatchSteps int `json:"batch_steps,omitempty,omitzero"`

	// BatchInterval represents the maximum time that we wait after a step runs before checkpointing.
	// When this limit is hit, checkpointing will occur and the SDK will block until checkpointing completes.
	//
	// This must be higher than zero to enable batching based off of durations.  When enabled with BatchSteps,
	// whichever lmiit is hit first will checkpoint steps.
	//
	// This is a string-encoded time.Duration field.
	BatchInterval strduration.Duration `json:"batch_interval,omitempty,omitzero"`

	// MaxRuntime indicates the maximum duration that a function can execute for before Inngest requires
	// a fresh re-entry.  This is useful for serverless functions, ensuring that a fresh request is made
	// after a maximum amount of time.
	//
	// This is a string-encoded time.Duration field.
	MaxRuntime strduration.Duration `json:"max_runtime,omitempty,omitzero"`
}
