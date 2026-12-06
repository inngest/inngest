package queue

// Op identifies one deterministic, clockless resolved queue mutation.
type Op uint8

const (
	OpEnqueue       Op = 1
	OpClaim         Op = 2
	OpExtendLease   Op = 3
	OpAckLease      Op = 4
	OpUnclaim       Op = 5
	OpRequeue       Op = 6
	OpCancelGroup   Op = 7
	OpCancelItem    Op = 8
	OpCancelPointer Op = 9
	OpBulkCancel    Op = 10
	OpParkBucket       Op = 11
	OpUnparkBucket     Op = 12
	OpSetScopePriority Op = 13
	OpPauseScope       Op = 14
	OpUnpauseScope     Op = 15
	OpMutateItemByID   Op = 16
	OpReleaseSingleton Op = 17
)

// Mutation is one resolved queue state change written to the WAL by the primary
// and replayed deterministically without reading any clock or RNG.
//
// A single WAL record payload encodes one or more Mutations that apply
// atomically at the same LSN (e.g., CommitLease = [OpAckLease, OpEnqueue...],
// ClaimBatch = [OpUnparkBucket?, OpClaim...], UnclaimAndPark = [OpUnclaim..., OpParkBucket?]).
type Mutation struct {
	Op             Op
	Pointer        PointerKey
	GroupID        [16]byte
	GroupScope     [16]byte
	ItemIDHash     ItemKey
	ItemID         []byte
	ConstraintKeys []byte
	Payload        []byte
	AtMS                int64
	NowMS               int64
	LookaheadMS         int64
	EnqueueLSN          uint64
	ExpectedMutLSN      uint64
	Flags               uint16
	Attempt             uint32
	ScavengeCount       uint32
	ProvisionalExpiries uint32
	LeaseToken        uint64
	LeaseExpiresAt    int64
	OwnerID           [16]byte
	ClientID          []byte
	Provisional       bool
	Sequential     bool
	Confirm        bool
	HasPointer        bool
	HasFlags          bool
	HasAttempt        bool
	ReplacePayload    bool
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
}
