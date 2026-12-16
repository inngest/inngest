package queueclient

import (
	"time"

	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

// ClaimWorkReq asks ClaimWork to lease due items from one (potential key-queue)
// bucket.  the ready scheduler chooses the bucket by
// weight or due time.  if no bucket has eligible work before the wait ends,
// the call returns an empty batch.
//
// the scanner builds one request per poll and limits MaxItems to the
// configured batch size and available worker slots.  it uses a new Seq for
// each claim.  in a cluster it polls each queue shard separately.
//
// for an immediate local claim of up to eight items due now, set MaxItems to
// 8 and leave LookaheadMS and Timeout at zero.  set Timeout to
// 100 * time.Millisecond to wait up to 100 milliseconds for work.
type ClaimWorkReq struct {
	// MaxItems limits the number of items leased from the chosen bucket.
	// zero or less requests one item.  a sequential bucket leases at most
	// one item at a time.
	//
	// the scanner uses defaultClaimBatchSize (16) unless WithClaimBatchSize
	// sets a different limit.
	//
	// the queue engine's ClaimBatch budgets 16 MiB for the encoded claim records,
	// including item payloads, IDs, and lease metadata.  after the first item,
	// it stops before the next item would exceed that budget and leaves the
	// rest queued.  a request for 100 items with 3 MiB payloads returns at
	// most five items in one claim.
	MaxItems int
	// LookaheadMS adds milliseconds to the current time when checking which
	// items are due.  zero includes only items due now or earlier, and 250
	// also includes items due up to 250 milliseconds from now.
	LookaheadMS int64
	// LeaseTTLMS sets the initial lease duration in milliseconds.  zero or
	// less uses the local backend's default for the lease type, or the
	// millisecond value of [stqueue.DefaultProvisionalLeaseTTL] in a cluster.
	LeaseTTLMS int64
	// Provisional reserves items so another worker cannot claim them during
	// the capacity check.  the worker calls ConfirmLease before
	// running the items.
	//
	// the scanner defaults to a 2-second provisional lease
	// ([stqueue.DefaultProvisionalLeaseTTL]) and a 30-second confirmed lease.
	// WithProvisionalLeaseTTL and WithLeaseTTL set those durations.
	//
	// a local claim with Provisional false starts with a confirmed lease.
	// cluster claims are always provisional so items from a lost reply are
	// eligible for requeue when the initial lease expires.
	Provisional bool
	// OwnerID is the ID a scanner reuses across claims.  the queue saves it on
	// each lease and uses it with Seq to identify a claim on retry.  the
	// cluster client supplies its own ID when OwnerID is zero.
	OwnerID [16]byte
	// Seq is the request number for a cluster claim.  use a higher number
	// for each new claim with the same OwnerID.  if a call times out or its
	// reply is lost, retry with the same OwnerID, Seq, and ShardID so the
	// queue can return the original items and leases.
	//
	// the tuple (OwnerID, Seq, ShardID) acts as an idempotency key while the
	// original primary has the cached reply and each lease in it has at least
	// 200 milliseconds left ([stqueue.DefaultClaimWorkReplayMinRemainingMS]).
	//
	// the cache uses the expiry from ClaimWork even after ConfirmLease.
	// a 2-second initial lease gives up to 1.8 seconds of replay, and a
	// 30-second initial lease gives up to 29.8 seconds.
	//
	// with Seq zero, the cluster client assigns a number and keeps it for
	// its own retries.  a separate call with Seq zero gets a new number.
	// to retry a call yourself, set nonzero OwnerID and Seq on the first call.
	Seq uint64
	// ClientID is an optional worker label recorded on the leases for
	// diagnostics such as expired leases.  workers with the same label appear
	// together in those stats.  the limit is [stqueue.MaxClientIDBytes] bytes.
	ClientID string
	// Timeout is how long to wait for due work.  zero or less skips that wait.
	// the context deadline can shorten the wait, and the cluster caps each
	// server wait at [stqueue.MaxClaimWorkParkSlice].
	Timeout time.Duration
	// ShardID selects one queue shard from [ClusterClient.QueueShardIDs].
	// the local backend uses its own shard and ignores ShardID.
	ShardID uint32
}

// ClaimWorkResp returns the selected bucket and its leases.  Items is empty
// if the wait ends without work.
type ClaimWorkResp struct {
	Pointer        stqueue.PointerKey
	Items          []stqueue.ClaimedItem
	RemainingCount int64
	NextAtMS       int64
	Priority       uint16
}

// ClaimWorkNodeReq asks ClaimWorkNode to lease due items from any matching
// local primary queue shard hosted on NodeID.
type ClaimWorkNodeReq struct {
	// NodeID identifies the target storage node from
	// [ClusterClient.QueuePrimaryNodeIDs].
	NodeID string
	// ShardIDs optionally restricts watching/claiming to a subset of local
	// primary queue shards on NodeID. Empty watches all local primary queue
	// shards on that node.
	ShardIDs    []uint32
	MaxItems    int
	LookaheadMS int64
	LeaseTTLMS  int64
	Provisional bool
	OwnerID     [16]byte
	Seq         uint64
	ClientID    string
	Timeout     time.Duration
}

// ClaimWorkNodeResp returns the winning shard ID, the claimed batch, and
// node-level wake/topology metadata.
type ClaimWorkNodeResp struct {
	ShardID uint32
	ClaimWorkResp
	NextWakeMS        int64
	PrimaryShardCount uint32
}
