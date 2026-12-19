package queue

const (
	// LeaseTokenShardShift is the bit offset of the 20-bit ShardID prefix
	// embedded in lease tokens when TableOptions.LeaseTokenPrefix is set.
	LeaseTokenShardShift = 44
	// LeaseTokenShardMask selects the upper 20-bit ShardID prefix of a lease token.
	LeaseTokenShardMask = uint64(0xFFFFF) << LeaseTokenShardShift
	// LeaseTokenSeqMask selects the lower 44-bit shard-local payload (volatile
	// bit + term/seq or replicated seq).
	LeaseTokenSeqMask = (uint64(1) << LeaseTokenShardShift) - 1
	// MaxLeaseTokenShardID is the maximum ShardID representable in the 20-bit prefix.
	MaxLeaseTokenShardID = (uint64(1) << 20) - 1

	// LeaseTokenVolatileBit partitions primary-local volatile provisional tokens
	// (bit 43 = 1) from replicated non-provisional lease tokens (bit 43 = 0).
	// Both share the upper 20-bit ShardID prefix so RouteQueueLease routes both
	// identically.
	LeaseTokenVolatileBit = uint64(1) << 43
	// LeaseTokenReplicatedSeqMask selects the lower 43-bit replicated monotonic
	// sequence space (strictly below LeaseTokenVolatileBit).
	LeaseTokenReplicatedSeqMask = LeaseTokenVolatileBit - 1

	// Volatile lease token layout below bit 43:
	//   [42:35] 8-bit primary term tag (changes on every promotion to fence
	//           stale ConfirmLease retries across failover)
	//   [34:0]  35-bit random-seeded per-term monotonic sequence
	LeaseTokenTermShift       = 35
	LeaseTokenTermMask        = uint64(0xFF) << LeaseTokenTermShift
	LeaseTokenVolatileSeqMask = (uint64(1) << LeaseTokenTermShift) - 1
)

// LeaseTokenPrefixForShard returns the upper 20-bit lease token prefix for shardID.
func LeaseTokenPrefixForShard(shardID uint32) uint64 {
	return (uint64(shardID) & MaxLeaseTokenShardID) << LeaseTokenShardShift
}

// ShardIDFromLeaseToken extracts the 20-bit ShardID prefix from tok.
func ShardIDFromLeaseToken(tok uint64) uint32 {
	return uint32((tok & LeaseTokenShardMask) >> LeaseTokenShardShift)
}

// IsVolatileLeaseToken reports whether tok was allocated in the primary-local
// volatile provisional token space (bit 43 set).
func IsVolatileLeaseToken(tok uint64) bool {
	return tok&LeaseTokenVolatileBit != 0
}

// FormatVolatileLeaseToken constructs a volatile provisional lease token with
// the upper 20-bit shard prefix, bit 43 set, 8-bit termTag, and 35-bit seq.
func FormatVolatileLeaseToken(prefix uint64, termTag uint8, seq uint64) uint64 {
	s := seq & LeaseTokenVolatileSeqMask
	if s == 0 {
		s = 1
	}
	return (prefix & LeaseTokenShardMask) |
		LeaseTokenVolatileBit |
		(uint64(termTag) << LeaseTokenTermShift) |
		s
}

// TermTagFromVolatileLeaseToken extracts the 8-bit term tag from a volatile
// lease token.
func TermTagFromVolatileLeaseToken(tok uint64) uint8 {
	return uint8((tok & LeaseTokenTermMask) >> LeaseTokenTermShift)
}
