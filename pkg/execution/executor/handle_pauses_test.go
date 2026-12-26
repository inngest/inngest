package executor

import (
	"context"
	"errors"
	"testing"
	"time"

	"crypto/rand"
	"sync"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/event"
	"github.com/inngest/inngest/pkg/execution"
	"github.com/inngest/inngest/pkg/execution/pauses"
	"github.com/inngest/inngest/pkg/execution/state"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/expressions/expragg"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func TestHandlePausesIteratorCompletion(t *testing.T) {
	readErr := errors.New("pause store unavailable")
	for _, tc := range []struct {
		name  string
		count int
		err   error
		want  error
	}{
		{name: "empty"},
		{name: "populated", count: 2},
		{name: "legacy completion", count: 1, err: context.Canceled},
		{name: "iterator failure", count: 1, err: readErr, want: readErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &executor{
				log:   logger.VoidLogger(),
				queue: &stubQueue{},
				smv2:  &stubRunService{},
				pm: &iterationPauseManager{iter: &completionPauseIterator{
					count: tc.count, err: tc.err,
				}},
			}
			result, err := e.HandlePauses(context.Background(), event.InternalEvent{
				Event: event.Event{Name: "test/event"},
			})
			if tc.want == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tc.want)
			}
			require.Equal(t, execution.HandlePauseResult{int32(tc.count), 0}, result)
		})
	}
}

type iterationPauseManager struct {
	pauses.Manager
	iter state.PauseIterator
}

func (m *iterationPauseManager) BufferLen(context.Context, pauses.Index) (int64, error) {
	return int64(m.iter.Count()), nil
}

func (m *iterationPauseManager) Aggregated(context.Context, pauses.Index, int64) (bool, error) {
	return false, nil
}

func (m *iterationPauseManager) PausesSince(context.Context, pauses.Index, time.Time) (state.PauseIterator, error) {
	return m.iter, nil
}

type completionPauseIterator struct {
	count int
	index int
	err   error
}

func (i *completionPauseIterator) Count() int   { return i.count }
func (i *completionPauseIterator) Index() int64 { return int64(i.index) }
func (i *completionPauseIterator) Error() error { return i.err }
func (i *completionPauseIterator) Next(context.Context) bool {
	if i.index >= i.count {
		return false
	}
	i.index++
	return true
}
func (i *completionPauseIterator) Val(context.Context) *state.Pause {
	expression := "false"
	return &state.Pause{Expression: &expression}
}

type cancelOrderingRunService struct {
	sv2.RunService
	exists bool
}

func (s *cancelOrderingRunService) Exists(context.Context, sv2.ID) (bool, error) {
	return s.exists, nil
}

func (s *cancelOrderingRunService) LoadMetadata(context.Context, sv2.ID, ...sv2.LoadMetadataOption) (sv2.Metadata, error) {
	return sv2.Metadata{}, sv2.ErrMetadataNotFound
}

type singlePauseManager struct {
	pauses.Manager
	pause      *state.Pause
	aggregated bool
	mu         sync.Mutex
	deleted    int
}

func (m *singlePauseManager) BufferLen(context.Context, pauses.Index) (int64, error) {
	return 1, nil
}

func (m *singlePauseManager) Aggregated(context.Context, pauses.Index, int64) (bool, error) {
	return m.aggregated, nil
}

func (m *singlePauseManager) PausesSince(context.Context, pauses.Index, time.Time) (state.PauseIterator, error) {
	return &slicePauseIterator{items: []*state.Pause{m.pause}}, nil
}

func (m *singlePauseManager) Delete(context.Context, pauses.Index, state.Pause, ...state.DeletePauseOpt) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deleted++
	return nil
}

type slicePauseIterator struct {
	items []*state.Pause
	idx   int
}

func (i *slicePauseIterator) Count() int                       { return len(i.items) }
func (i *slicePauseIterator) Index() int64                     { return int64(i.idx) }
func (i *slicePauseIterator) Error() error                     { return nil }
func (i *slicePauseIterator) Val(context.Context) *state.Pause { return i.items[i.idx-1] }
func (i *slicePauseIterator) Next(context.Context) bool {
	if i.idx >= len(i.items) {
		return false
	}
	i.idx++
	return true
}

type staticExprAggregator struct {
	expragg.Aggregator
	evals []*state.Pause
}

func (a *staticExprAggregator) EvaluateAsyncEvent(context.Context, event.TrackedEvent) ([]*state.Pause, int32, error) {
	return a.evals, int32(len(a.evals)), nil
}

func (a *staticExprAggregator) RemovePause(context.Context, expragg.EventEvaluable) error {
	return nil
}

func TestHandlePausesCancelComparesAgainstTriggeringEventID(t *testing.T) {
	baseMs := uint64(time.Now().Add(-20 * time.Second).UnixMilli())
	triggerID := ulid.MustNew(baseMs, rand.Reader)
	cancelAfterTriggerBeforeRunID := ulid.MustNew(baseMs+1000, rand.Reader)
	cancelBeforeTriggerID := ulid.MustNew(baseMs-1000, rand.Reader)
	// Simulate scheduling delay >5s where pause.CreatedAt is saved at t+8s
	// (exceeding CreatedAfter's 5s fudge window relative to cancel at t+1s).
	runIDMintedLate := ulid.MustNew(baseMs+8000, rand.Reader)
	pauseSavedAt := time.UnixMilli(int64(baseMs + 8000))

	triggerStr := triggerID.String()

	for _, aggregated := range []bool{false, true} {
		mode := "naive"
		if aggregated {
			mode = "aggregated"
		}
		t.Run(mode+"_cancel_after_trigger_but_before_late_run_id_is_handled", func(t *testing.T) {
			p := &state.Pause{
				ID:          uuid.New(),
				WorkspaceID: uuid.New(),
				Identifier: state.PauseIdentifier{
					RunID:      runIDMintedLate,
					FunctionID: uuid.New(),
					AccountID:  uuid.New(),
				},
				Cancel:            true,
				Expires:           state.Time(time.Now().Add(time.Hour)),
				TriggeringEventID: &triggerStr,
				CreatedAt:         pauseSavedAt,
			}
			pm := &singlePauseManager{pause: p, aggregated: aggregated}
			e := &executor{
				log:            logger.VoidLogger(),
				queue:          &stubQueue{},
				smv2:           &cancelOrderingRunService{exists: true},
				pm:             pm,
				exprAggregator: &staticExprAggregator{evals: []*state.Pause{p}},
			}

			res, err := e.HandlePauses(context.Background(), trackedTestEvent{
				id: cancelAfterTriggerBeforeRunID,
				ev: event.Event{Name: "df/cancel"},
			})
			require.NoError(t, err)
			require.Equal(t, execution.HandlePauseResult{1, 1}, res)
			require.Equal(t, 1, pm.deleted)
		})

		t.Run(mode+"_cancel_before_trigger_is_skipped", func(t *testing.T) {
			p := &state.Pause{
				ID:          uuid.New(),
				WorkspaceID: uuid.New(),
				Identifier: state.PauseIdentifier{
					RunID:      runIDMintedLate,
					FunctionID: uuid.New(),
					AccountID:  uuid.New(),
				},
				Cancel:            true,
				Expires:           state.Time(time.Now().Add(time.Hour)),
				TriggeringEventID: &triggerStr,
			}
			pm := &singlePauseManager{pause: p, aggregated: aggregated}
			e := &executor{
				log:            logger.VoidLogger(),
				queue:          &stubQueue{},
				smv2:           &cancelOrderingRunService{exists: true},
				pm:             pm,
				exprAggregator: &staticExprAggregator{evals: []*state.Pause{p}},
			}

			res, err := e.HandlePauses(context.Background(), trackedTestEvent{
				id: cancelBeforeTriggerID,
				ev: event.Event{Name: "df/cancel"},
			})
			require.NoError(t, err)
			require.Equal(t, execution.HandlePauseResult{1, 0}, res)
			require.Equal(t, 0, pm.deleted)
		})

		t.Run(mode+"_legacy_pause_without_trigger_id_falls_back_to_run_id", func(t *testing.T) {
			p := &state.Pause{
				ID:          uuid.New(),
				WorkspaceID: uuid.New(),
				Identifier: state.PauseIdentifier{
					RunID:      runIDMintedLate,
					FunctionID: uuid.New(),
					AccountID:  uuid.New(),
				},
				Cancel:    true,
				Expires:   state.Time(time.Now().Add(time.Hour)),
				CreatedAt: pauseSavedAt,
			}
			pm := &singlePauseManager{pause: p, aggregated: aggregated}
			e := &executor{
				log:            logger.VoidLogger(),
				queue:          &stubQueue{},
				smv2:           &cancelOrderingRunService{exists: true},
				pm:             pm,
				exprAggregator: &staticExprAggregator{evals: []*state.Pause{p}},
			}

			res, err := e.HandlePauses(context.Background(), trackedTestEvent{
				id: cancelAfterTriggerBeforeRunID,
				ev: event.Event{Name: "df/cancel"},
			})
			require.NoError(t, err)
			require.Equal(t, execution.HandlePauseResult{1, 0}, res)
			require.Equal(t, 0, pm.deleted)
		})
	}
}

type trackedTestEvent struct {
	id ulid.ULID
	ev event.Event
}

func (t trackedTestEvent) GetEvent() event.Event     { return t.ev }
func (t trackedTestEvent) GetInternalID() ulid.ULID  { return t.id }
func (t trackedTestEvent) GetWorkspaceID() uuid.UUID { return uuid.Nil }
func (t trackedTestEvent) GetAccountID() uuid.UUID   { return uuid.Nil }
func (t trackedTestEvent) GetReceivedAt() time.Time  { return ulid.Time(t.id.Time()) }
