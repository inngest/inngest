package constraintapi

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/util/errs"
	"github.com/oklog/ulid/v2"
)

type CapacityManager interface {
	Check(ctx context.Context, req *CapacityCheckRequest) (*CapacityCheckResponse, errs.UserError, errs.InternalError)
	Acquire(ctx context.Context, req *CapacityAcquireRequest) (*CapacityAcquireResponse, errs.InternalError)
	ExtendLease(ctx context.Context, req *CapacityExtendLeaseRequest) (*CapacityExtendLeaseResponse, errs.InternalError)
	// AddLeaseConstraints atomically adds constraints and renews the lease. A denial leaves the original lease untouched.
	AddLeaseConstraints(ctx context.Context, req *CapacityExtendLeaseRequest, constraints []ConstraintItem) (*CapacityExtendLeaseResponse, []ConstraintItem, errs.InternalError)
	Release(ctx context.Context, req *CapacityReleaseRequest) (*CapacityReleaseResponse, errs.InternalError)
}

// CommitLevel says how many copies of a write must exist before the caller
// is answered.  only a replicated store reads it.  the Redis manager and an
// unreplicated memory manager ignore it.
type CommitLevel uint8

const (
	// CommitLevelDefault uses the default of the operation.
	CommitLevelDefault CommitLevel = iota
	// CommitLevelPrimary answers when the primary has applied the write.
	CommitLevelPrimary
	// CommitLevelTwo answers when the primary and one in-sync follower have
	// the write.
	CommitLevelTwo
	// CommitLevelAll answers when every in-sync replica has the write.
	CommitLevelAll
)

type CapacityCheckRequest struct {
	AccountID uuid.UUID

	// EnvID is used for identifying the function.
	EnvID uuid.UUID

	// FunctionID is used for identifying the function.
	// This is optional, in case no function-level constraints are checked.
	FunctionID uuid.UUID

	// Configuration represents the latest known constraint configuration (a subset of the function config).
	//
	// The server _may_ reject calls if it has recently seen a newer configuration. This is expected for a short
	// period after updating the configuration (as executors independently refresh the in-memory cache), but old
	// configurations should not be used for an extended time.
	Configuration ConstraintConfig

	// Constraints describes the constraints that should be checked for a request.
	//
	// This should include _all_ constraints that need to be checked to perform an operation.
	//
	// For example:
	// - To process a queue item, we need to check account, function, and optionally custom concurrency. If throttle is set,
	//   the request should also include throttle capacity.
	//
	// This design assumes that the other side _knows_ the current constraint.
	Constraints []ConstraintItem
}

type CapacityCheckResponse struct {
	// AvailableCapacity for given constraints and configuration
	AvailableCapacity int

	// LimitingConstraints contains constraints that
	// ended up reducing the number of leases from the expected Amount.
	LimitingConstraints []ConstraintItem

	// ExhaustedConstraints contains constraints that have zero capacity.
	ExhaustedConstraints []ConstraintItem

	// Detailed constraint usage for requested constraints
	Usage []ConstraintUsage

	// FairnessReduction specifies the capacity that was reserved for fairness reasons.
	FairnessReduction int

	RetryAfter time.Time

	internalDebugState checkScriptResponse
}

// Debug returns INTERNAL debug information
func (ac *CapacityCheckResponse) Debug() []string {
	return ac.internalDebugState.Debug
}

type CapacityAcquireRequest struct {
	// IdempotencyKey prevents performing the same lease request multiple times.
	IdempotencyKey string

	AccountID uuid.UUID

	// EnvID is used for identifying the function.
	EnvID uuid.UUID

	// FunctionID is used for identifying the function.
	FunctionID uuid.UUID

	// AppID is included for lifecycle reporting.
	AppID uuid.UUID

	// Configuration represents the latest known constraint configuration (a subset of the function config).
	//
	// The server _may_ reject calls if it has recently seen a newer configuration. This is expected for a short
	// period after updating the configuration (as executors independently refresh the in-memory cache), but old
	// configurations should not be used for an extended time.
	Configuration ConstraintConfig

	// Constraints describes the constraints that should be checked for a request.
	//
	// This should include _all_ constraints that need to be checked to perform an operation.
	//
	// For example:
	// - To process a queue item, we need to check account, function, and optionally custom concurrency. If throttle is set,
	//   the request should also include throttle capacity.
	//
	// This design assumes that the other side _knows_ the current constraint.
	Constraints []ConstraintItem

	// Amount specifies upper bound of requested capacity
	//
	// The Constraint API will check the provided constraints and calculate the
	// allowed capacity. This determines the number of created leases.
	Amount int

	// LeaseIdempotencyKeys represent individual idempotency keys to be used in case multiple leases are generated by the Acquire
	// request.
	//
	// This is useful to check the validity of individual leases using another Acquire call, as well as guaranteeing idempotency
	// in case the original lease expired by the time the respective item starts processing.
	LeaseIdempotencyKeys []string

	// LeaseRunIDs represent individual run IDs associated with the leases.
	// This may be empty in case the operation is not related to a run.
	//
	//
	// This may include duplicates: We may be acquiring leases for multiple items of the same run in parallel.
	LeaseRunIDs map[string]ulid.ULID

	// CurrentTime specifies the current time on the calling side. If this drifts too far from the manager, the request will be
	// rejected. For generating the lease expiry, we will use the current time on the manager side.
	//
	// This is a cheap check to prevent clock skew. We instrument the skew and will set a reasonable threshold over time.
	CurrentTime time.Time

	// Duration specifies the lease duration. This may be capped by the manager.
	Duration time.Duration

	// MaximumLifetime specifies the maximum lifetime for a lease.
	// If the caller attempts to extend a lease past this duration, the request will be rejected.
	MaximumLifetime time.Duration

	// BlockingThreshold optionally allows the server to hold the request up to the specific Duration
	// in case capacity is likely to be available within the duration.
	//
	// Setting this may reduce roundtrip-time.
	BlockingThreshold time.Duration

	// Source includes information on the calling service and processing mode for instrumentation purposes and to enforce fairness/avoid starvation.
	Source LeaseSource

	// RequestAttempt is the current request attempt. For retries, this should be > 0.
	// This is mainly used for instrumentation.
	RequestAttempt int

	// RequestTime is the time at which the underlying work was originally received
	// (e.g. the event ReceivedAt for run scheduling). Unlike CurrentTime, it is
	// stable across retries of the same work item.
	//
	// The in-process constraint cache uses RequestTime to bypass entries that
	// were populated after the work was received, allowing the capacity manager's
	// idempotency handling to take effect even when the cache is deployed.
	//
	// May be zero, in which case the cache treats the request as unanchored and
	// honors any non-expired entry.
	RequestTime time.Time

	// CommitLevel overrides how many copies of this write must exist before
	// the caller is answered.  zero uses the default of the operation.
	CommitLevel CommitLevel
}

// CapacityLease represents the tuple of LeaseID <-> IdempotencyKey which identifies the leased resource (event, queue item, etc.).
type CapacityLease struct {
	// LeaseID is set to the time of lease expiry and will change when extended.
	LeaseID ulid.ULID

	// IdempotencyKey represents the resource associated with the lease, e.g. a queue item or event.
	IdempotencyKey string

	// TODO: We can store additional lease details in here (e.g. selected worked in the case of worker concurrency)
}

type CapacityAcquireResponse struct {
	// Leases may contain anywhere between 0 and <Amount> IDs.
	//
	// Each lease will be identified by its idempotency key (set in LeaseIdempotencyKeys).
	//
	// Depending on the available constraint capacity, there may be
	// fewer leases than requested.
	Leases []CapacityLease

	// LimitingConstraints contains constraints that
	// ended up reducing the number of leases from the expected Amount.
	LimitingConstraints []ConstraintItem

	// ExhaustedConstraints contains constraints that have zero capacity
	// either before or after this acquire operation.
	ExhaustedConstraints []ConstraintItem

	// FairnessReduction specifies the capacity that was reserved for fairness reasons.
	FairnessReduction int

	// Usage contains current usage for constraints evaluated by Acquire.
	Usage []ConstraintUsage

	// OperationIdempotencyHit is true when this response was replayed from the
	// operation idempotency cache instead of applying a new state mutation.
	OperationIdempotencyHit bool

	RetryAfter time.Time

	internalDebugState acquireScriptResponse

	RequestID ulid.ULID
}

// Debug returns INTERNAL debug information
func (ac *CapacityAcquireResponse) Debug() []string {
	return ac.internalDebugState.Debug
}

type CapacityExtendLeaseRequest struct {
	// IdempotencyKey is the operation idempotency key
	IdempotencyKey string

	AccountID uuid.UUID

	// LeaseID is the current lease ID
	LeaseID ulid.ULID

	Duration time.Duration

	// Source includes information on the calling service and processing mode for instrumentation purposes.
	Source LeaseSource

	// RequestAttempt is the current request attempt. For retries, this should be > 0.
	// This is mainly used for instrumentation.
	RequestAttempt int

	// LeaseIssuedAt represents the time the initial lease was issued.
	// This can be used for routing lease extension request to the same shard.
	LeaseIssuedAt time.Time

	// CommitLevel overrides how many copies of this write must exist before
	// the caller is answered.  zero uses the default of the operation.
	CommitLevel CommitLevel
}

type CapacityExtendLeaseResponse struct {
	// LeaseID is set to the next lease ID. If this is unset, the lease may have already expired.
	LeaseID *ulid.ULID

	AccountID  uuid.UUID
	EnvID      uuid.UUID
	AppID      uuid.UUID
	FunctionID uuid.UUID

	// Usage contains current usage for constraints associated with the lease.
	Usage []ConstraintUsage

	// OperationIdempotencyHit is true when this response was replayed from the
	// operation idempotency cache instead of applying a new state mutation.
	OperationIdempotencyHit bool

	internalDebugState extendLeaseScriptResponse
}

type CapacityReleaseRequest struct {
	// IdempotencyKey is the operation idempotency key
	IdempotencyKey string

	AccountID uuid.UUID

	// LeaseID is the current lease ID
	LeaseID ulid.ULID

	// Source includes information on the calling service and processing mode for instrumentation purposes.
	Source LeaseSource

	// RequestAttempt is the current request attempt. For retries, this should be > 0.
	// This is mainly used for instrumentation.
	RequestAttempt int

	// LeaseIssuedAt represents the time the initial lease was issued.
	// This can be used for routing the lease release request to the same shard.
	LeaseIssuedAt time.Time

	// CommitLevel overrides how many copies of this write must exist before
	// the caller is answered.  zero uses the default of the operation.
	CommitLevel CommitLevel

	// ForceReleaseSemaphores decrements manual-release semaphores on this
	// lease as if they were auto-release.  the queue sets it when a start
	// item exits and its run has not started.  Finalize releases only for a
	// run that has StartedAt in run metadata, so without it the slot stays
	// taken.
	ForceReleaseSemaphores bool
}

type CapacityReleaseResponse struct {
	AccountID  uuid.UUID
	EnvID      uuid.UUID
	AppID      uuid.UUID
	FunctionID uuid.UUID

	// CreationSource returns where this lease was created
	CreationSource LeaseSource

	// Usage contains current usage for constraints associated with the lease
	// after the release mutation has been applied.
	Usage []ConstraintUsage

	// OperationIdempotencyHit is true when this response was replayed from the
	// operation idempotency cache instead of applying a new state mutation.
	OperationIdempotencyHit bool

	internalDebugState releaseScriptResponse
}

type RunProcessingMode int

const (
	// RunProcessingModeBackground is used for regular (async) run scheduling and execution.
	RunProcessingModeBackground RunProcessingMode = iota
	// RunProcessingModeDurableEndpoint is used for requests sent by Durable Endpoints / Checkpointing
	RunProcessingModeDurableEndpoint
)

func (r RunProcessingMode) String() string {
	switch r {
	case 1:
		return "durable_endpoint"
	default:
		return "background"
	}
}

type CallerLocation int

const (
	CallerLocationUnknown CallerLocation = iota

	// CallerLocationSchedule is hit before scheduling a run
	CallerLocationSchedule

	// CallerLocationBacklogRefill is hit before refilling items from a backlog to a ready queue
	CallerLocationBacklogRefill

	// CallerLocationItemLease is hit before leasing a queue item
	CallerLocationItemLease

	CallerLocationCheckpoint

	CallerLocationLeaseScavenge
)

func (c CallerLocation) String() string {
	switch c {
	case 1:
		return "schedule"
	case 2:
		return "backlog_refill"
	case 3:
		return "item_lease"
	case 4:
		return "checkpoint"
	case 5:
		return "lease_scavenge"
	default:
		return "unknown"
	}
}

type LeaseService int

const (
	ServiceUnknown LeaseService = iota
	ServiceNewRuns
	ServiceExecutor
	ServiceAPI
	ServiceConstraintScavenger
)

func (s LeaseService) String() string {
	switch s {
	case 1:
		return "new_runs"
	case 2:
		return "executor"
	case 3:
		return "api"
	case 4:
		return "constraint-scavenger"
	default:
		return "unknown"
	}
}

type LeaseSource struct {
	// Service refers to the origin service (new-runs, api, executor)
	Service LeaseService

	// Location refers to the lifecycle step requiring constraint checks
	Location CallerLocation

	RunProcessingMode RunProcessingMode
}

type UseConstraintAPIFn func(ctx context.Context, accountID uuid.UUID) (enable bool)

type EnableHighCardinalityInstrumentation func(ctx context.Context, accountID, envID, functionID uuid.UUID) (enable bool)
