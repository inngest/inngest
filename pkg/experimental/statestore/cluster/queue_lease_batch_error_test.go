package cluster

import (
	"fmt"
	"testing"

	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/stretchr/testify/require"
)

func TestBatchFailureIndexPrefersUnknownOutcome(t *testing.T) {
	unknown := fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, ErrNotPrimary)
	queueUnknown := fmt.Errorf("commit: %w", stqueue.ErrMutationOutcomeUnknown)
	require.Equal(t, 0, batchFailureIndex([]error{ErrPartFrozen, ErrNotPrimary}))
	require.Equal(t, 1, batchFailureIndex([]error{ErrPartFrozen, unknown}))
	require.Equal(t, 2, batchFailureIndex([]error{ErrPartFrozen, ErrNotPrimary, queueUnknown}))
	require.Equal(t, 0, batchFailureIndex([]error{unknown, ErrPartFrozen}))
}
