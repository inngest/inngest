package queue

import "time"

const (
	// DefaultClaimWorkMargin is subtracted from the caller's deadline before
	// stopping ClaimWork parking (25ms) so the primary has time to finish an
	// in-flight ClaimBatch and write the reply before the client times out.
	// Higher: fewer deadline-exceeded races under GC/network jitter, at the cost
	// of slightly shorter effective park duration on tight deadlines.
	// Lower: longer park utilization, at the cost of more ambiguous timeouts
	// requiring replay-cache deduplication.
	DefaultClaimWorkMargin = 25 * time.Millisecond

	// MaxClaimWorkParkSlice caps one server-side ClaimWork long-poll park slice
	// (15s) so idle RPCs still refresh deadlines and leadership checks. Tripled
	// from 5s to cut idle long-poll RPC churn 3x while staying safely under half
	// of TCP defaultReadTimeout (30s) including client attempt headroom (750ms).
	// Higher: fewer idle re-polls, at the cost of risking TCP read-timeout
	// collisions and slower recovery if cancel frames are lost.
	// Lower: quicker periodic deadline refresh, at the cost of 2-3x more idle
	// RPC/goroutine churn across idle shards.
	MaxClaimWorkParkSlice = 15 * time.Second

	// DefaultProvisionalLeaseTTL mirrors DefaultProvisionalTTLMS (2s) as a
	// time.Duration for ClaimWork callers omitting LeaseTTLMS.
	DefaultProvisionalLeaseTTL = time.Duration(DefaultProvisionalTTLMS) * time.Millisecond

	// DefaultClaimWorkReplayMaxEntries caps cached (OwnerID, Seq) entries in
	// ClaimWorkReplayCache (32,768) for idempotent retry after
	// ErrMutationOutcomeUnknown. Sized to hold ~2s of provisional claims across
	// >10k claims/sec per shard before FIFO eviction.
	// Higher: retains retry protection at extreme claim rates, at the cost of
	// larger per-shard map/list Go heap overhead.
	// Lower: tighter Go heap cap, at the cost of evicting live provisional
	// nonces before clients can retry dropped replies.
	DefaultClaimWorkReplayMaxEntries = 32768

	// DefaultClaimWorkReplayMinRemainingMS requires at least 200ms of remaining
	// provisional TTL before serving a cached ClaimWorkReplayCache hit so
	// retrying workers never receive near-expired leases that fail ConfirmLease.
	// Higher: more headroom for ConfirmLease RTT, at the cost of treating more
	// retries as cache misses (letting leases scavenge instead).
	// Lower: higher replay-hit window, at the cost of futile ConfirmLease RPCs.
	DefaultClaimWorkReplayMinRemainingMS int64 = 200

	// DefaultClaimWorkReplayMaxBytes caps total estimated payload memory held
	// per shard in ClaimWorkReplayCache (32 MiB). Doubled from 16 MiB to cover
	// higher ClaimWork concurrency and 32-item batches without prematurely
	// evicting active retry entries on ErrMutationOutcomeUnknown.
	// Higher: preserves replay deduplication for larger payloads/batches under
	// heavy concurrency, at the cost of more per-shard Go heap.
	// Lower: bounds Go heap tighter, at the cost of evicting replay entries
	// before ambiguous retries arrive (forcing wait for provisional expiry).
	DefaultClaimWorkReplayMaxBytes int64 = 32 << 20
)

// ClaimWorkReq long-polls a queue shard for ready work from the highest-priority
// or earliest-due ready pointer selected by ReadyHub's 25/75 policy.
type ClaimWorkReq struct {
	OwnerID     [16]byte
	Seq         uint64        // request number per OwnerID for idempotent retries on ErrMutationOutcomeUnknown
	ClientID    string        // opaque worker identifier forwarded to ClaimBatch
	MaxItems    int           // batch size (defaults to 1 if <= 0)
	LeaseTTLMS  int64         // provisional or direct lease TTL in ms
	Provisional bool          // cluster claims always start with a provisional lease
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

// ClaimWorkNodeReq long-polls a storage node across all (or a filtered subset
// of) its local primary queue shards for ready work, returning claimed items
// from whichever shard has due work or wakes first.
type ClaimWorkNodeReq struct {
	OwnerID     [16]byte
	Seq         uint64        // request number per OwnerID for idempotent retries on ErrMutationOutcomeUnknown
	ClientID    string        // opaque worker identifier forwarded to ClaimBatch
	MaxItems    int           // batch size (defaults to 1 if <= 0)
	LeaseTTLMS  int64         // provisional or direct lease TTL in ms
	Provisional bool          // cluster claims always start with a provisional lease
	LookaheadMS int64         // claim items due up to nowMS + LookaheadMS
	MaxWait     time.Duration // requested park duration (capped by ctx deadline - margin and MaxClaimWorkParkSlice)
	// ShardIDs optionally restricts watching/claiming to a subset of local
	// primary queue shards on the target node. Empty watches all local primary
	// queue shards hosted on the node.
	ShardIDs []uint32
}

// ClaimWorkNodeResp is returned by node-level multi-shard ClaimWork.
// When Resp.Items is non-empty, ShardID identifies the winning shard.
// When Resp.Items is empty, ShardID is 0, NextWakeMS hints the earliest known
// future wake timestamp across watched shards (0 if unknown/none), and
// PrimaryShardCount reports how many matching local primary queue shards the
// node currently hosts (0 lets clients quickly refresh routing on drain).
type ClaimWorkNodeResp struct {
	ShardID           uint32
	Resp              ClaimWorkResp
	NextWakeMS        int64
	PrimaryShardCount uint32
}
