package queue

import "time"

const (
	// DefaultClaimWorkMargin is the safety margin subtracted from the caller's
	// context deadline before stopping pointer selection / parking so the
	// primary has time to finish an in-flight ClaimBatch and write the reply
	// before the client times out (Stage 5 D5).
	DefaultClaimWorkMargin = 25 * time.Millisecond

	// MaxClaimWorkParkSlice caps a single server-side ClaimWork park slice so
	// long-poll RPCs periodically refresh deadlines and leadership checks
	// (Stage 5 D5).
	MaxClaimWorkParkSlice = 5 * time.Second

	// DefaultProvisionalLeaseTTL is the default provisional lease duration
	// matching Table's DefaultProvisionalTTLMS (2 seconds, Stage 5 D5).
	DefaultProvisionalLeaseTTL = time.Duration(DefaultProvisionalTTLMS) * time.Millisecond

	// DefaultClaimWorkReplayMaxEntries bounds memory usage of
	// ClaimWorkReplayCache when no explicit cap is provided.
	DefaultClaimWorkReplayMaxEntries = 32768

	// DefaultClaimWorkReplayMinRemainingMS is the minimum remaining provisional
	// lease TTL required for a ClaimWorkReplayCache entry to be served on retry
	// so workers never receive near-expired leases that fail ConfirmLease.
	DefaultClaimWorkReplayMinRemainingMS int64 = 200

	// DefaultClaimWorkReplayMaxBytes caps total estimated payload memory held
	// in ClaimWorkReplayCache (16 MiB).
	DefaultClaimWorkReplayMaxBytes int64 = 16 << 20
)

// ClaimWorkReq long-polls a queue shard for ready work from the highest-priority
// or earliest-due ready pointer selected by ReadyHub's 25/75 policy.
type ClaimWorkReq struct {
	OwnerID     [16]byte
	Seq         uint64        // D5: per-owner monotonic nonce for idempotent retries on ErrMutationOutcomeUnknown
	ClientID    string        // opaque worker identifier forwarded to ClaimBatch
	MaxItems    int           // batch size (defaults to 1 if <= 0)
	LeaseTTLMS  int64         // provisional or direct lease TTL in ms
	Provisional bool          // true for provisional claims (always true on cluster wire per D5)
	LookaheadMS int64         // claim items due up to nowMS + LookaheadMS
	MaxWait     time.Duration // requested park duration (capped by ctx deadline - margin and MaxClaimWorkParkSlice)
	ShardID     uint32        // optional shard identifier (used in cluster mode)
}

// ClaimWorkResp is returned by RunClaimWork. Items is empty when the park
// budget elapses without any due work becoming available.
type ClaimWorkResp struct {
	Pointer        PointerKey
	Items          []ClaimedItem
	RemainingCount int64
	NextAtMS       int64
	Priority       uint16
}
