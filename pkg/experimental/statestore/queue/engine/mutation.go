package engine

import (
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

// Op identifies one deterministic, clockless resolved queue mutation.
type Op uint8

const (
	OpEnqueue          Op = 1
	OpClaim            Op = 2
	OpExtendLease      Op = 3
	OpAckLease         Op = 4
	OpUnclaim          Op = 5
	OpRequeue          Op = 6
	OpCancelGroup      Op = 7
	OpCancelItem       Op = 8
	OpCancelPointer    Op = 9
	OpBulkCancel       Op = 10
	OpParkBucket       Op = 11
	OpUnparkBucket     Op = 12
	OpSetScopePriority Op = 13
	OpPauseScope       Op = 14
	OpUnpauseScope     Op = 15
	OpMutateItemByID   Op = 16
	OpReleaseSingleton Op = 17

	// OpReconcileRun repairs one tracked run that disagrees with the jobs in
	// the table.  GroupID names the run, ReconcileKind names the repair,
	// Pointer.Scope is the run's scope, NowMS is the finalize job's AtMS, and
	// Payload packs the 16-byte keys of the counted jobs that the primary found
	// missing from the table.
	OpReconcileRun Op = 18

	// OpTrackerDigest carries the run tracker digest that the primary computed
	// when it applied its previous OpTrackerDigest record.  EnqueueLSN is the
	// LSN of that record and GroupID contains the 128-bit digest.  every
	// replica compares it with its own digest at the same LSN.
	OpTrackerDigest Op = 19
)

// repair kinds carried in Mutation.ReconcileKind of an OpReconcileRun record.
const (
	// ReconcileKindEnqueueFinalize enqueues the finalize job of a
	// FinalizeOnEmpty run that has no counted jobs and no live finalize job.
	ReconcileKindEnqueueFinalize uint8 = 1
	// ReconcileKindRearm clears Finalizing on a run that has counted jobs and
	// no live finalize job, so the next time the run has no jobs it gets one.
	ReconcileKindRearm uint8 = 2
	// ReconcileKindDropMissing removes counted jobs that are not in the table
	// from the run tracker.
	ReconcileKindDropMissing uint8 = 3
	// ReconcileKindRetrackFinalize tracks the run of a live finalize job that
	// has no tracked run, as Finalizing with no counted jobs.
	ReconcileKindRetrackFinalize uint8 = 4
	// ReconcileKindAddMissing counts live jobs of a FinalizeOnEmpty run that
	// the run tracker does not count.  Payload packs a 16-byte key and the
	// 16-byte hash of its pointer for each job.
	ReconcileKindAddMissing uint8 = 5

	reconcileKindCount = 6
)

// maxReconcileKeys is the most 16-byte values one OpReconcileRun record
// carries.  a ReconcileKindAddMissing record carries two for each job.
const maxReconcileKeys = 256

// maxReconcileAdds is the most jobs one ReconcileKindAddMissing record adds.
const maxReconcileAdds = maxReconcileKeys / 2

// Mutation is one resolved queue state change written to the WAL by the primary
// and replayed deterministically without reading any clock or RNG.
//
// A single WAL record payload encodes one or more Mutations that apply
// atomically at the same LSN (e.g., CommitLease = [OpAckLease, OpEnqueue...],
// ClaimBatch = [OpUnparkBucket?, OpClaim...], UnclaimAndPark = [OpUnclaim..., OpParkBucket?]).
type Mutation struct {
	Op                      Op
	Pointer                 queue.PointerKey
	GroupID                 [16]byte
	GroupScope              [16]byte
	ItemIDHash              queue.ItemKey
	ItemID                  []byte
	ConstraintKeys          []byte
	Payload                 []byte
	AtMS                    int64
	NowMS                   int64
	LookaheadMS             int64
	EnqueueLSN              uint64
	ExpectedMutLSN          uint64
	SupersedeTombstoneLSN   uint64
	DropCanceled            bool
	Flags                   uint16
	Attempt                 uint32
	ScavengeCount           uint32
	ProvisionalExpiries     uint32
	LeaseToken              uint64
	LeaseExpiresAt          int64
	OwnerID                 [16]byte
	ClientID                []byte
	Provisional             bool
	Sequential              bool
	Confirm                 bool
	HasPointer              bool
	HasFlags                bool
	HasAttempt              bool
	ReplacePayload          bool
	ProvisionalExpiry       bool
	ConfirmedScavenge       bool
	IsScavenge              bool
	HasExpectedLeaseVersion bool
	ExpectedLeaseVersion    uint32
	ExpectedExpiresAtMS     int64
	ConditionalOnExpiry     bool
	WakeAtMS                int64
	StartMS                 int64
	EndMS                   int64
	IdempotencyTTLMS        int64
	ScopeLevel              uint8
	ScopeID                 [16]byte
	Priority                uint16
	PriorityVersion         uint64
	PauseVersion            uint64
	Explicit                bool
	MutateDelete            bool
	MutateHasAtMS           bool
	MutateResetAttempt      bool
	MutateHasSnapshot       bool
	MutateUnleasedOnly      bool
	SingletonKeyHash        [16]byte
	HasSingletonKey         bool
	TrackSingleton          bool
	ReconcileKind           uint8
}
