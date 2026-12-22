package queuev2

import (
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/stretchr/testify/require"
)

func TestIsDrainEnvelope(t *testing.T) {
	ack := WALOp{Kind: OpAckLease}
	for _, tc := range []struct {
		name string
		ops  []WALOp
		want bool
	}{
		{
			name: "ack batch",
			ops:  []WALOp{ack, ack},
			want: true,
		},
		{
			name: "requeue with the same payload",
			ops:  []WALOp{{Kind: OpRequeue, HasCarriedPayload: true, Payload: []byte("old")}},
			want: true,
		},
		{
			name: "requeue with a new payload",
			ops:  []WALOp{ack, {Kind: OpRequeue, HasCarriedPayload: true, ReplacePayload: true, Payload: []byte("new")}},
		},
		{
			name: "commit lease with no next item",
			ops:  []WALOp{{Kind: OpCommitLease}},
			want: true,
		},
		{
			name: "commit lease with a next item",
			ops:  []WALOp{{Kind: OpCommitLease, Items: []WALOp{{Kind: OpEnqueue}}}},
		},
		{
			name: "delete by id",
			ops:  []WALOp{{Kind: OpMutateItemByID, MutateDelete: true}},
			want: true,
		},
		{
			name: "reschedule by id",
			ops:  []WALOp{{Kind: OpMutateItemByID, MutateHasAtMS: true}},
		},
		{
			name: "ack and enqueue",
			ops:  []WALOp{ack, {Kind: OpEnqueue}},
		},
		{
			name: "pause",
			ops:  []WALOp{{Kind: OpPauseScope}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload, err := EncodeBatchOps(tc.ops)
			require.NoError(t, err)
			require.Equal(t, tc.want, IsDrainEnvelope(partition.MutationEnvelope{
				PartitionID:    1,
				OwnershipEpoch: 1,
				FirstSeq:       1,
				BatchCount:     uint32(len(tc.ops)),
				Payload:        payload,
			}))
		})
	}
}
