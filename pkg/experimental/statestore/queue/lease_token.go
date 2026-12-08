package queue

const (
	// LeaseTokenShardShift is the bit offset of the 20-bit ShardID prefix
	// embedded in lease tokens when TableOptions.LeaseTokenPrefix is set.
	LeaseTokenShardShift = 44
	// LeaseTokenShardMask selects the upper 20-bit ShardID prefix of a lease token.
	LeaseTokenShardMask = uint64(0xFFFFF) << LeaseTokenShardShift
	// LeaseTokenSeqMask selects the lower 44-bit per-shard monotonic sequence.
	LeaseTokenSeqMask = (uint64(1) << LeaseTokenShardShift) - 1
	// MaxLeaseTokenShardID is the maximum ShardID representable in the 20-bit prefix.
	MaxLeaseTokenShardID = (uint64(1) << 20) - 1
)

// LeaseTokenPrefixForShard returns the upper 20-bit lease token prefix for shardID.
func LeaseTokenPrefixForShard(shardID uint32) uint64 {
	return (uint64(shardID) & MaxLeaseTokenShardID) << LeaseTokenShardShift
}

// ShardIDFromLeaseToken extracts the 20-bit ShardID prefix from tok.
func ShardIDFromLeaseToken(tok uint64) uint32 {
	return uint32((tok & LeaseTokenShardMask) >> LeaseTokenShardShift)
}
