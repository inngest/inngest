package queue

const (
	// DefaultProvisionalTTLMS sets the short initial TTL (2s) for two-phase
	// provisional ClaimWork leases before the worker commits via ConfirmLease.
	// Keeps crashed or disconnected workers from stranding items for long while
	// comfortably covering normal ClaimWork + ConfirmLease round-trips.
	// Higher: tolerates slower worker confirmation/GC pauses, at the cost of
	// longer head-of-line stalls when a worker crashes before ConfirmLease.
	// Lower: faster recovery from dropped claims, at the cost of false
	// provisional expiries and wasted retries under transient latency spikes.
	DefaultProvisionalTTLMS int64 = 2_000

	// DefaultLeaseTTLMS sets the default confirmed execution lease duration
	// (20s) before an unacknowledged item becomes eligible for scavenging.
	// Matches standard worker heartbeat/extension cadence without excessive
	// ExtendLease RPC chatter.
	// Higher: fewer ExtendLease RPCs for long-running jobs, at the cost of
	// slower redelivery if a worker dies mid-execution.
	// Lower: quicker crash redelivery, at the cost of more ExtendLease traffic
	// and higher risk of duplicate execution under worker GC pauses.
	DefaultLeaseTTLMS int64 = 20_000
)
