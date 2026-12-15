package engine

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

// TestMutationWaitFailsAfterTruncateBeforeWait checks a mutation that reads an
// uncommitted Delete's LSN from the index and then waits for it.  a truncate
// and unfence between the read and the wait remove that LSN.  the mutation
// must return ErrFenced and not wait until a later write commits the LSN.
func TestMutationWaitFailsAfterTruncateBeforeWait(t *testing.T) {
	ctx := context.Background()
	m := newMarkerTestEngine(t, 9380)
	id := makeFenceTestRunID(9381)
	_, err := m.eng.CreateRecord(ctx, makeFenceTestCreateState(id, "wait-truncate"))
	require.NoError(t, err)
	term, committed, _, hash := m.eng.WALState()
	m.commit.Store(false)
	requireOutcomeUnknown(t, "Delete", engDelete(ctx, m.eng, id))

	var once sync.Once
	rollErr := make(chan error, 1)
	sim.SetPointHook(func(point string) {
		if point != "record.mutation.before_commit_wait" {
			return
		}
		once.Do(func() {
			if _, _, _, err := m.eng.Fence(); err != nil {
				rollErr <- err
				return
			}
			if err := m.eng.TruncateWAL(term, committed, hash); err != nil {
				rollErr <- err
				return
			}
			if err := m.eng.RebuildFromWAL(committed); err != nil {
				rollErr <- err
				return
			}
			m.commit.Store(true)
			m.eng.Unfence(term)
			rollErr <- nil
		})
	})
	t.Cleanup(func() { sim.SetPointHook(nil) })

	done := make(chan error, 1)
	go func() {
		_, err := engAppendItem(ctx, m.eng, id, "step-1", []byte(`{"data":"step"}`), 0)
		done <- err
	}()
	select {
	case err := <-done:
		require.ErrorIs(t, err, ErrFenced)
	case <-time.After(5 * time.Second):
		t.Fatal("AppendItem waited for a Delete LSN that a truncate removed")
	}
	select {
	case err := <-rollErr:
		require.NoError(t, err)
	default:
		t.Fatal("AppendItem did not reach its commit wait")
	}
}
