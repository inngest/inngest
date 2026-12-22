package ssqueue

import (
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/stretchr/testify/require"
)

func TestLeaseIDLogicalTokenRoundTrip(t *testing.T) {
	const expiry = int64(1_790_000_000_123)
	replicated, err := stqueue.FormatLocalReplicatedToken(partition.PartitionSeq(stqueue.LeaseTokenReplicatedSeqMask))
	require.NoError(t, err)
	volatile, err := stqueue.FormatLocalVolatileToken(0xFF, stqueue.LeaseTokenVolatileSeqMask)
	require.NoError(t, err)
	smallVolatile, err := stqueue.FormatLocalVolatileToken(0, 1)
	require.NoError(t, err)

	for _, want := range []stqueue.LogicalLeaseToken{
		{PartitionID: 1, OwnershipEpoch: 1, Token: replicated},
		{PartitionID: 32767, OwnershipEpoch: 1<<20 - 1, Token: volatile},
		{PartitionID: 4096, OwnershipEpoch: 7, Token: smallVolatile},
	} {
		id := encodeLease(expiry, stqueue.SlotCount-1, 42, want)
		require.EqualValues(t, expiry, id.Time())
		tok, got := decodeLease(id)
		require.Equal(t, want, got)
		require.Equal(t, want.Token, tok)
	}
}

func TestLeaseIDWithoutPackableLogicalToken(t *testing.T) {
	small, err := stqueue.FormatLocalReplicatedToken(9)
	require.NoError(t, err)
	largeSeq, err := stqueue.FormatLocalReplicatedToken(partition.PartitionSeq(stqueue.LeaseTokenReplicatedSeqMask + 1))
	require.NoError(t, err)
	largeVolatile, err := stqueue.FormatLocalVolatileToken(1, stqueue.LeaseTokenVolatileSeqMask+1)
	require.NoError(t, err)
	wire := stqueue.LeaseTokenPrefixForShard(65535) | 77

	for name, logical := range map[string]stqueue.LogicalLeaseToken{
		"legacy engine":       {},
		"large partition":     {PartitionID: 32768, OwnershipEpoch: 1, Token: small},
		"large epoch":         {PartitionID: 1, OwnershipEpoch: 1 << 20, Token: small},
		"large sequence":      {PartitionID: 1, OwnershipEpoch: 1, Token: largeSeq},
		"large volatile":      {PartitionID: 1, OwnershipEpoch: 1, Token: largeVolatile},
		"unversioned lease":   {PartitionID: 1, OwnershipEpoch: 1, Token: 5},
		"missing partition":   {OwnershipEpoch: 1, Token: small},
		"missing owner epoch": {PartitionID: 1, Token: small},
	} {
		t.Run(name, func(t *testing.T) {
			id := encodeLease(1_790_000_000_123, stqueue.SlotCount-1, wire, logical)
			require.Equal(t, EncodeLeaseID(1_790_000_000_123, stqueue.SlotCount-1, wire), id)
			tok, got := decodeLease(id)
			require.Equal(t, wire, tok)
			require.Zero(t, got)
		})
	}
}
