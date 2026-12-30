package apiv2

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/cqrs"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/event"
	"github.com/inngest/inngest/pkg/execution"
	"github.com/inngest/inngest/pkg/execution/objects"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/inngest/inngest/pkg/tracing/metadata"
	v2pb "github.com/inngest/inngest/proto/gen/api/v2"
	"github.com/oklog/ulid/v2"
)

// App represents a synced app within an Inngest environment, alongside
// derived display data such as its function count.
type App struct {
	// ID is the user-facing app ID used in v2 API paths.
	ID string
	// InternalID is the internal surrogate key representing this app.
	InternalID uuid.UUID
	// Name is the app name.
	Name string
	// Method is how the app communicates with Inngest (serve, connect, api).
	Method enums.AppMethod
	// AppVersion is the user-defined app version, if set.
	AppVersion string
	// CreatedAt is when the app was first synced.
	CreatedAt time.Time
	// ArchivedAt, if non-zero, indicates that the app is archived as of the given time.
	ArchivedAt time.Time
	// FunctionCount is the number of functions in the app.
	FunctionCount int
	// LatestSync contains data reported by the latest app sync, if available.
	LatestSync *AppSync
}

type AppSync struct {
	Status      string
	SyncedAt    time.Time
	SdkLanguage string
	SdkVersion  string
	Framework   string
	URL         string
	Error       string
	AppVersion  string
}

type AppProvider interface {
	// GetApp returns an app given its external ID OR internal UUID.
	GetApp(ctx context.Context, identifier string) (App, error)
	// GetApps returns a stable page of apps.
	GetApps(ctx context.Context, opts GetAppsOpts) (*GetAppsResult, error)
}

type GetAppsOpts struct {
	Cursor   uuid.UUID
	Limit    int
	Archived bool
}

type GetAppsResult struct {
	Apps    []App
	HasMore bool
}

type AppSyncProvider interface {
	// ListAppSyncs returns syncs scoped to app and the current environment,
	// ordered by created_at DESC, id DESC. Cursor is the last returned sync ID
	// and is exclusive; an unknown cursor or one belonging to another app or
	// environment returns ErrInvalidCursor (HTTP 400).
	ListAppSyncs(ctx context.Context, app App, opts ListAppSyncsOpts) (*ListAppSyncsResult, error)
	// GetAppSync is scoped to app and the current environment. Missing syncs,
	// including those belonging to another app or environment, return ErrAppSyncNotFound.
	GetAppSync(ctx context.Context, app App, syncID uuid.UUID) (AppSyncRecord, error)
}

type ListAppSyncsOpts struct {
	Cursor uuid.UUID
	Limit  int
}

type ListAppSyncsResult struct {
	Syncs   []AppSyncRecord
	HasMore bool
}

type AppSyncRecord struct {
	ID          uuid.UUID
	Status      string
	URL         string
	SDKLanguage string
	SDKVersion  string
	Framework   string
	AppVersion  string
	Error       *SyncError
	CreatedAt   time.Time
}

type SyncError struct {
	Code    string
	Message string
}

type FunctionScheduler interface {
	// Schedule initializes a new function run, ensuring that the function will be
	// executed via our async execution engine as quickly as possible.
	//
	// This returns a run ID, metadata for the run, and any errors scheduling.
	//
	// If the run was impacted by flow control (idempotency, rate limiting, debounce, etc.),
	// metadata will be nil.  This will return the original run ID if runs were skipped due
	// to idemptoency.
	Schedule(ctx context.Context, req execution.ScheduleRequest) (*ulid.ULID, *sv2.Metadata, error)
}

type EventPublisher interface {
	Publish(ctx context.Context, event event.TrackedEvent) error
}

type EventSender func(context.Context, *event.Event) (string, error)

type EventProvider interface {
	GetEvent(ctx context.Context, id ulid.ULID) (*cqrs.Event, error)
	GetEvents(ctx context.Context, opts *cqrs.WorkspaceEventsOpts) ([]*cqrs.Event, error)
}

type FunctionPauser interface {
	// idempotent pause and resume; may apply asynchronously
	PauseFunction(context.Context, inngest.DeployedFunction) (inngest.DeployedFunction, error)
	ResumeFunction(context.Context, inngest.DeployedFunction) (inngest.DeployedFunction, error)
}

type FunctionArchiver interface {
	// idempotent archive and unarchive; preserve runs and pause state
	ArchiveFunction(context.Context, inngest.DeployedFunction) (inngest.DeployedFunction, error)
	UnarchiveFunction(context.Context, inngest.DeployedFunction) (inngest.DeployedFunction, error)
}

// FunctionLister lists functions across every app in an environment.
type FunctionLister interface {
	// ListFunctions returns a stable, ID-ordered page of functions across all
	// apps in the environment. Functions in archived apps are not returned.
	// Active functions are returned unless opts.Archived is set.
	ListFunctions(ctx context.Context, opts ListFunctionsOpts) (*ListFunctionsResult, error)
}

type ListFunctionsOpts struct {
	Cursor uuid.UUID
	Limit  int
	// MetadataType, if set, only returns functions whose metadata.type equals it.
	MetadataType string
	// Archived returns archived functions instead of active ones. Functions in
	// archived apps are excluded either way.
	Archived bool
}

type ListFunctionsResult struct {
	Functions []inngest.DeployedFunction
	HasMore   bool
}

type GetRunOpts struct {
	IncludeOutput bool
}

type GetRunsOpts struct {
	EventID       ulid.ULID
	Cursor        string
	Limit         int
	IncludeOutput bool
	From          *time.Time
	Until         *time.Time
	TimeField     RunTimeField
	Status        []v2pb.FunctionRunStatus
	AppIDs        []string
	FunctionIDs   []string
	IsDeferred    *bool
	Order         OrderDirection
	CEL           string
	Include       []RunListInclude
}

// RunListInclude is an expansion understood by the run provider.
type RunListInclude uint8

const (
	RunListIncludeDeferredFrom RunListInclude = iota + 1
)

type RunTimeField int

const (
	RunTimeFieldQueuedAt RunTimeField = iota
	RunTimeFieldStartedAt
	RunTimeFieldEndedAt
)

type OrderDirection int

const (
	OrderDirectionDesc OrderDirection = iota
	OrderDirectionAsc
)

type RunListItem struct {
	RunID        ulid.ULID
	Cursor       string
	QueuedAt     time.Time
	RunStartedAt time.Time
	EventID      ulid.ULID
	BatchID      *ulid.ULID
	Cron         *string
	Status       enums.RunStatus
	EndedAt      *time.Time
	Output       json.RawMessage

	FunctionID   string
	FunctionName string
	FunctionSlug string
	// FunctionPaused carries function state that is not stored on the run itself.
	FunctionPaused bool
	AppID          string
	EventName      string
	IsDeferred     *bool
	DeferredFrom   *RunDeferredFrom
}

// RunDeferredFrom intentionally omits parent run IDs. No run-list consumer
// uses them, and the underlying linkage can contain multiple IDs, so including
// them would make the expansion size depend on linkage count. Add them here
// when a run-list consumer needs them.
type RunDeferredFrom struct {
	FunctionSlug string
	FunctionName string
}

type GetRunsResult struct {
	Runs    []*RunListItem
	Cursor  string
	HasMore bool
}

type CreateReplayOpts struct {
	AppID      string
	Name       string
	FunctionID string
	From       time.Time
	Until      time.Time
	Statuses   []enums.ReplayRunStatus
}

type ReplayResult struct {
	ID        uuid.UUID
	CreatedAt time.Time
}

type ReplayProvider interface {
	// CreateReplay starts a replay for one function in the authenticated environment.
	// Cloud uses the existing function replay worker. Local work is asynchronous,
	// in memory, and lost on restart. Retrying creation creates another replay.
	CreateReplay(ctx context.Context, opts CreateReplayOpts) (ReplayResult, error)
}

type RunProvider interface {
	GetRun(ctx context.Context, runID ulid.ULID, opts GetRunOpts) (*cqrs.FunctionRun, error)
	GetRuns(ctx context.Context, opts GetRunsOpts) (*GetRunsResult, error)
	Rerun(ctx context.Context, runID ulid.ULID, opts RerunOpts) (ulid.ULID, error)
	Cancel(ctx context.Context, runID ulid.ULID) error
}

type RerunOpts struct {
	FromStep *RerunFromStep
}

type RerunFromStep struct {
	StepID string
	Input  json.RawMessage
}

type FunctionTraceReader interface {
	GetSpansByRunID(ctx context.Context, runID ulid.ULID) (*cqrs.OtelSpan, error)
	GetSpanOutput(ctx context.Context, id cqrs.SpanIdentifier) (*cqrs.SpanOutput, error)
	GetStepSpanByStepID(ctx context.Context, runID ulid.ULID, stepID string, accountID, workspaceID uuid.UUID) (*cqrs.OtelSpan, error)
}

type ScoreExperimentInput struct {
	ExperimentName string
	Variant        string
}

// ScoreInput describes a single named score recorded against a run, or against
// a specific step when StepID is set.
type ScoreInput struct {
	StepID     *string
	Experiment *ScoreExperimentInput
	Name       string
	// Value is a finite float64 or a bool.
	Value    any
	Metadata []metadata.Update
}

// CreateScoresParams describes one or more scores recorded against a run.
type CreateScoresParams struct {
	RunID  ulid.ULID
	Scores []ScoreInput
}

type ScoreProvider interface {
	// CreateScores records one or more scores for a run or step. Score writes
	// are best-effort; targets are not validated before writing, and scores for
	// missing runs or steps may not surface in queries. Implementations return
	// ErrScoresNotEnabled when the account cannot submit scores.
	CreateScores(ctx context.Context, params CreateScoresParams) error
}

type CreateCancellationOpts struct {
	From, Until time.Time
	If, Name    *string
}

type CancellationCreator interface {
	CreateCancellation(context.Context, inngest.DeployedFunction, CreateCancellationOpts) (*cqrs.Cancellation, error)
}

// ObjectStateReader loads the record of one object instance.  objects.Store
// satisfies it.
type ObjectStateReader interface {
	Load(ctx context.Context, id objects.ID) (objects.Snapshot, error)
}

// ObjectInboxProvider reads the unread events from an object inbox for a run.  it
// returns only events that were in the inbox at the run's first request.
type ObjectInboxProvider interface {
	GetObjectInbox(ctx context.Context, runID ulid.ULID, inbox string, limit int) ([]objects.InboxEvent, error)
}
