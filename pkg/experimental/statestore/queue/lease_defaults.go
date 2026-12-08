package queue

const (
	// DefaultProvisionalTTLMS is the default 2-second TTL for provisional claims.
	DefaultProvisionalTTLMS int64 = 2_000

	// DefaultLeaseTTLMS is the default 20-second TTL for confirmed leases.
	DefaultLeaseTTLMS int64 = 20_000
)
