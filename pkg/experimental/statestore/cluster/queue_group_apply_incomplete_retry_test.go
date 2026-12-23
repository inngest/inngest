package cluster

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
)

// a write that is refused before it is staged goes to the next primary.  a write
// that is already in the WAL keeps its unknown outcome.
func TestIncompleteApplyErrorsReachTheClient(t *testing.T) {
	n := &Node{}
	refused := fmt.Errorf("%w: %w", queueengine.ErrNotPrimary, queueengine.ErrApplyIncomplete)
	got := DecodeWireError(EncodeWireError(n.mapQueueGroupRPCErr(1, 0, 0, refused)))
	require.ErrorIs(t, got, ErrNotPrimary)
	require.NotErrorIs(t, got, engine.ErrMutationOutcomeUnknown)
	retry, _, _ := isRetryableClientError(got)
	require.True(t, retry)

	staged := fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, queueengine.ErrApplyIncomplete)
	got = DecodeWireError(EncodeWireError(n.mapQueueGroupRPCErr(1, 0, 0, staged)))
	require.ErrorIs(t, got, engine.ErrMutationOutcomeUnknown)
	require.NotErrorIs(t, got, ErrNotPrimary)
}
