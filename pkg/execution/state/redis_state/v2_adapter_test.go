package redis_state

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/oklog/ulid/v2"
	"github.com/redis/rueidis"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/event"
	"github.com/inngest/inngest/pkg/execution/state"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
)

func TestV2Adapter(t *testing.T) {
	ctx := context.Background()

	mr, err := miniredis.Run()
	require.NoError(t, err)
	defer mr.Close()

	rc, err := rueidis.NewClient(rueidis.ClientOption{
		InitAddress:  []string{mr.Addr()},
		DisableCache: true,
	})
	require.NoError(t, err)

	unshardedClient := NewUnshardedClient(rc, StateDefaultKey, QueueDefaultKey)
	shardedClient := NewShardedClient(ShardedClientOpts{
		UnshardedClient:        unshardedClient,
		FunctionRunStateClient: rc,
		BatchClient:            rc,
		StateDefaultKey:        StateDefaultKey,
		QueueDefaultKey:        QueueDefaultKey,
		FnRunIsSharded:         AlwaysShardOnRun,
	})
	pauseStore := NewPauseStore(unshardedClient.Pauses())

	mgr, err := New(
		ctx,
		WithShardedClient(shardedClient),
		WithPauseDeleter(pauseStore),
	)
	require.NoError(t, err)

	v2svc := MustRunServiceV2(mgr)

	functionID := uuid.New()
	accountID := uuid.New()
	workspaceID := uuid.New()
	appID := uuid.New()
	eventID := ulid.MustNew(ulid.Now(), rand.Reader)
	testRunID := ulid.MustNew(ulid.Now(), rand.Reader)
	testKey := fmt.Sprintf("test-key-%s", testRunID.String())

	testEvent := map[string]any{
		"name": "test.event",
		"data": map[string]any{
			"user_id": "123",
			"action":  "clicked",
		},
		"id": eventID.String(),
	}

	eventBytes, err := json.Marshal(testEvent)
	require.NoError(t, err)

	t.Run("Create returns serialized events", func(t *testing.T) {
		rawEvents := []json.RawMessage{json.RawMessage(`{"name":"first"}`), json.RawMessage(`{"name":"second"}`)}
		serializedEvents, err := event.NewSerializedEvents(rawEvents)
		require.NoError(t, err)
		runID := ulid.MustNew(ulid.Now(), rand.Reader)
		createdState, err := v2svc.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID: statev2.ID{
					RunID:      runID,
					FunctionID: functionID,
					Tenant: statev2.Tenant{
						AccountID: accountID,
						EnvID:     workspaceID,
						AppID:     appID,
					},
				},
				Config: *statev2.InitConfig(&statev2.Config{
					SpanID:      "serialized-events-span",
					Idempotency: "serialized-events-" + runID.String(),
				}),
			},
			SerializedEvents: serializedEvents,
		})
		require.NoError(t, err)
		require.Equal(t, rawEvents, createdState.Events)
	})

	t.Run("Create method functionality", func(t *testing.T) {
		stepData1 := map[string]any{"result": "step1_output", "count": 42}
		stepData2 := map[string]any{"result": "step2_output", "status": "completed"}

		v2Input := statev2.CreateState{
			Metadata: statev2.Metadata{
				ID: statev2.ID{
					RunID:      testRunID,
					FunctionID: functionID,
					Tenant: statev2.Tenant{
						AccountID: accountID,
						EnvID:     workspaceID,
						AppID:     appID,
					},
				},
				Config: *statev2.InitConfig(&statev2.Config{
					Context:         map[string]any{"test": "context", "user_id": "123", "trace": "abc123"},
					SpanID:          "test-span-id",
					EventIDs:        []ulid.ULID{eventID},
					Idempotency:     testKey,
					FunctionVersion: 42,
					RequestVersion:  1,
					HasAI:           true,
					ForceStepPlan:   true,
					PriorityFactor:  new(int64(100)),
					CustomConcurrencyKeys: []statev2.CustomConcurrency{
						{
							Key:   "f:" + functionID.String() + ":user-123",
							Hash:  "hash123",
							Limit: 5,
						},
						{
							Key:   "a:" + accountID.String() + ":account-limit",
							Hash:  "hash456",
							Limit: 10,
						},
					},
				}),
			},
			Events: []json.RawMessage{eventBytes},
			Steps: []state.MemoizedStep{
				{
					ID:   "step-1",
					Data: stepData1,
				},
				{
					ID:   "step-2",
					Data: stepData2,
				},
			},
			StepInputs: []state.MemoizedStep{
				{
					ID:   "step-1",
					Data: stepData1,
				},
				{
					ID:   "step-2",
					Data: stepData2,
				},
			},
		}

		createdState, err := v2svc.Create(ctx, v2Input)
		require.NoError(t, err)
		assert.NotZero(t, createdState.Metadata.ID.RunID)
		assert.Equal(t, functionID, createdState.Metadata.ID.FunctionID)
		assert.Equal(t, 2, len(createdState.Steps))
		assert.Nil(t, createdState.Metadata.Stack)

		t.Run("LoadState returns created state", func(t *testing.T) {
			loadedState, err := v2svc.LoadState(ctx, createdState.Metadata.ID)
			require.NoError(t, err)
			assert.Equal(t, createdState.Metadata.ID, loadedState.Metadata.ID)
			assert.Equal(t, len(createdState.Steps), len(loadedState.Steps))
		})

		t.Run("LoadEvents returns events", func(t *testing.T) {
			events, err := v2svc.LoadEvents(ctx, createdState.Metadata.ID)
			require.NoError(t, err)
			assert.Equal(t, 1, len(events))
		})

		t.Run("LoadMetadata returns metadata", func(t *testing.T) {
			metadata, err := v2svc.LoadMetadata(ctx, createdState.Metadata.ID)
			require.NoError(t, err)
			assert.Equal(t, createdState.Metadata.ID, metadata.ID)
			assert.Equal(t, testKey, metadata.Config.Idempotency)
		})

		t.Run("Exists returns true for existing state", func(t *testing.T) {
			exists, err := v2svc.Exists(ctx, createdState.Metadata.ID)
			require.NoError(t, err)
			assert.True(t, exists)
		})

		t.Run("UpdateMetadata works", func(t *testing.T) {
			config := statev2.MutableConfig{
				StartedAt:      time.Now(),
				RequestVersion: 2,
				ForceStepPlan:  true,
			}

			err := v2svc.UpdateMetadata(ctx, createdState.Metadata.ID, config)
			require.NoError(t, err)

			// Verify update by loading metadata
			metadata, err := v2svc.LoadMetadata(ctx, createdState.Metadata.ID)
			require.NoError(t, err)
			assert.Equal(t, int(2), metadata.Config.RequestVersion)
		})

		t.Run("SaveStep works", func(t *testing.T) {
			stepData := json.RawMessage(`{"result": "saved_step_output", "timestamp": "2023-01-01T00:00:00Z"}`)

			hasPending, err := v2svc.SaveStep(ctx, createdState.Metadata.ID, "new-step", stepData)
			require.NoError(t, err)
			assert.False(t, hasPending) // Should be false as we're not setting up pending steps
		})

		t.Run("SavePending works", func(t *testing.T) {
			pendingSteps := []string{"pending-step-1", "pending-step-2"}

			err := v2svc.SavePending(ctx, createdState.Metadata.ID, pendingSteps)
			require.NoError(t, err)
		})

		t.Run("LoadStack returns stack", func(t *testing.T) {
			stack, err := v2svc.LoadStack(ctx, createdState.Metadata.ID)
			require.NoError(t, err)
			assert.NotNil(t, stack)
		})

		t.Run("LoadSteps returns all steps", func(t *testing.T) {
			steps, err := v2svc.LoadSteps(ctx, createdState.Metadata.ID)
			require.NoError(t, err)
			// Should contain the 2 initial steps plus the "new-step" from SaveStep test
			assert.Equal(t, 3, len(steps))
			assert.Contains(t, steps, "step-1")
			assert.Contains(t, steps, "step-2")
			assert.Contains(t, steps, "new-step")
		})

		t.Run("LoadStepInputs returns only step inputs", func(t *testing.T) {
			stepInputs, err := v2svc.LoadStepInputs(ctx, createdState.Metadata.ID)
			require.NoError(t, err)
			// Should have the same step IDs as the full steps
			assert.Equal(t, 2, len(stepInputs))
			assert.Contains(t, stepInputs, "step-1")
			assert.Contains(t, stepInputs, "step-2")

			// Verify that step inputs are returned directly (not wrapped)
			for stepID, stepData := range stepInputs {
				var data map[string]any
				err := json.Unmarshal(stepData, &data)
				require.NoError(t, err)
				assert.NotNil(t, data, "Step %s should contain data", stepID)
			}
		})

		t.Run("LoadStepsWithIDs returns specific steps", func(t *testing.T) {
			// LoadStepsWithIDs only returns steps that have results, not just inputs
			// The created steps don't have results saved, but "new-step" does from SaveStep test
			requestedSteps := []string{"new-step"}
			steps, err := v2svc.LoadStepsWithIDs(ctx, createdState.Metadata.ID, requestedSteps)
			require.NoError(t, err)
			assert.Equal(t, 1, len(steps))
			assert.Contains(t, steps, "new-step")
		})

		t.Run("LoadStepsWithIDs with empty slice returns empty map", func(t *testing.T) {
			requestedSteps := []string{}
			steps, err := v2svc.LoadStepsWithIDs(ctx, createdState.Metadata.ID, requestedSteps)
			require.NoError(t, err)
			assert.Equal(t, 0, len(steps))
		})

		t.Run("LoadStepsWithIDs with non-existent step IDs returns partial results", func(t *testing.T) {
			requestedSteps := []string{"new-step", "non-existent-step"}
			steps, err := v2svc.LoadStepsWithIDs(ctx, createdState.Metadata.ID, requestedSteps)
			require.NoError(t, err)
			assert.Equal(t, 1, len(steps))
			assert.Contains(t, steps, "new-step")
			assert.NotContains(t, steps, "non-existent-step")
		})

		t.Run("Delete works", func(t *testing.T) {
			err := v2svc.Delete(ctx, createdState.Metadata.ID)
			require.NoError(t, err)

			// Verify deletion
			exists, err := v2svc.Exists(ctx, createdState.Metadata.ID)
			require.NoError(t, err)
			assert.False(t, exists)
		})
	})

	t.Run("Error cases", func(t *testing.T) {
		nonExistentID := statev2.ID{
			RunID:      ulid.MustNew(ulid.Now(), rand.Reader),
			FunctionID: functionID,
			Tenant: statev2.Tenant{
				AccountID: accountID,
				EnvID:     workspaceID,
				AppID:     appID,
			},
		}

		t.Run("LoadState with non-existent ID returns error", func(t *testing.T) {
			_, err := v2svc.LoadState(ctx, nonExistentID)
			assert.Error(t, err)
		})

		t.Run("LoadEvents with non-existent ID returns error", func(t *testing.T) {
			_, err := v2svc.LoadEvents(ctx, nonExistentID)
			assert.Error(t, err)
		})

		t.Run("LoadMetadata with non-existent ID returns error", func(t *testing.T) {
			_, err := v2svc.LoadMetadata(ctx, nonExistentID)
			assert.Error(t, err)
		})

		t.Run("LoadStack with non-existent ID returns empty slice", func(t *testing.T) {
			stack, err := v2svc.LoadStack(ctx, nonExistentID)
			require.NoError(t, err) // LoadStack typically doesn't error on non-existent runs
			assert.Equal(t, 0, len(stack))
		})

		t.Run("LoadSteps with non-existent ID returns empty map", func(t *testing.T) {
			steps, err := v2svc.LoadSteps(ctx, nonExistentID)
			require.NoError(t, err) // LoadSteps typically doesn't error on non-existent runs
			assert.Equal(t, 0, len(steps))
		})

		t.Run("LoadStepInputs with non-existent ID returns empty map", func(t *testing.T) {
			stepInputs, err := v2svc.LoadStepInputs(ctx, nonExistentID)
			require.NoError(t, err) // LoadStepInputs typically doesn't error on non-existent runs
			assert.Equal(t, 0, len(stepInputs))
		})

		t.Run("LoadStepsWithIDs with non-existent ID returns empty map", func(t *testing.T) {
			requestedSteps := []string{"step-1", "step-2"}
			steps, err := v2svc.LoadStepsWithIDs(ctx, nonExistentID, requestedSteps)
			require.NoError(t, err) // LoadStepsWithIDs typically doesn't error on non-existent runs
			assert.Equal(t, 0, len(steps))
		})

		t.Run("Exists returns false for non-existent ID", func(t *testing.T) {
			exists, err := v2svc.Exists(ctx, nonExistentID)
			require.NoError(t, err)
			assert.False(t, exists)
		})

		t.Run("UpdateMetadata with non-existent ID returns run not found", func(t *testing.T) {
			config := statev2.MutableConfig{
				StartedAt:      time.Now(),
				RequestVersion: 2,
				ForceStepPlan:  true,
			}

			err := v2svc.UpdateMetadata(ctx, nonExistentID, config)
			require.ErrorIs(t, err, state.ErrRunNotFound)

			exists, err := v2svc.Exists(ctx, nonExistentID)
			require.NoError(t, err)
			assert.False(t, exists, "the update must not make metadata for a run that does not exist")
		})

		t.Run("SaveStep with non-existent ID returns run not found", func(t *testing.T) {
			stepData := json.RawMessage(`{"result": "test"}`)
			keysBefore := mr.Keys()

			result, err := v2svc.SaveStep(ctx, nonExistentID, "test-step", stepData)
			require.ErrorIs(t, err, state.ErrRunNotFound)
			assert.False(t, result)
			assert.Equal(t, keysBefore, mr.Keys(), "the save must not make keys for a run that does not exist")
		})

		t.Run("SavePending with non-existent ID succeeds (no-op)", func(t *testing.T) {
			pendingSteps := []string{"step1", "step2"}

			err := v2svc.SavePending(ctx, nonExistentID, pendingSteps)
			assert.NoError(t, err) // Should be no-op, not error
		})

		t.Run("Delete with non-existent ID succeeds", func(t *testing.T) {
			err := v2svc.Delete(ctx, nonExistentID)
			assert.NoError(t, err)
			// Delete may return true even for non-existent IDs in this implementation
			// The actual behavior depends on the underlying Redis operations
		})

		t.Run("Create with duplicate idempotency key returns ErrIdentifierExists", func(t *testing.T) {
			duplicateRunID := ulid.MustNew(ulid.Now(), rand.Reader)
			duplicateKey := fmt.Sprintf("duplicate-key-%s", duplicateRunID.String())

			v2Input := statev2.CreateState{
				Metadata: statev2.Metadata{
					ID: statev2.ID{
						RunID:      duplicateRunID,
						FunctionID: functionID,
						Tenant: statev2.Tenant{
							AccountID: accountID,
							EnvID:     workspaceID,
							AppID:     appID,
						},
					},
					Config: *statev2.InitConfig(&statev2.Config{
						Context:         map[string]any{"test": "context"},
						SpanID:          "test-span-id",
						EventIDs:        []ulid.ULID{eventID},
						Idempotency:     duplicateKey,
						FunctionVersion: 42,
						RequestVersion:  1,
					}),
				},
				Events: []json.RawMessage{eventBytes},
			}

			// Create first time should succeed
			_, err1 := v2svc.Create(ctx, v2Input)
			require.NoError(t, err1)

			// Create second time with same idempotency key should return error
			_, err2 := v2svc.Create(ctx, v2Input)
			assert.ErrorIs(t, err2, state.ErrIdentifierExists)
		})

		t.Run("SaveStep with duplicate step ID returns ErrDuplicateResponse", func(t *testing.T) {
			freshRunID := ulid.MustNew(ulid.Now(), rand.Reader)
			freshKey := fmt.Sprintf("fresh-key-%s", freshRunID.String())

			freshInput := statev2.CreateState{
				Metadata: statev2.Metadata{
					ID: statev2.ID{
						RunID:      freshRunID,
						FunctionID: functionID,
						Tenant: statev2.Tenant{
							AccountID: accountID,
							EnvID:     workspaceID,
							AppID:     appID,
						},
					},
					Config: *statev2.InitConfig(&statev2.Config{
						Context:         map[string]any{"test": "context"},
						SpanID:          "test-span-id",
						EventIDs:        []ulid.ULID{eventID},
						Idempotency:     freshKey,
						FunctionVersion: 42,
						RequestVersion:  1,
					}),
				},
				Events: []json.RawMessage{eventBytes},
			}

			createdState, err := v2svc.Create(ctx, freshInput)
			require.NoError(t, err)

			stepID := "duplicate-step"
			stepData1 := json.RawMessage(`{"result": "first_save", "timestamp": "2023-01-01T00:00:00Z"}`)
			stepData2 := json.RawMessage(`{"result": "second_save", "timestamp": "2023-01-01T00:01:00Z"}`)

			// Save step first time
			_, err1 := v2svc.SaveStep(ctx, createdState.Metadata.ID, stepID, stepData1)
			assert.NoError(t, err1)

			// Save step second time with different data should return duplicate error
			_, err2 := v2svc.SaveStep(ctx, createdState.Metadata.ID, stepID, stepData2)
			assert.ErrorIs(t, err2, state.ErrDuplicateResponse)
		})

		t.Run("SaveStep with same data returns ErrIdempotentResponse", func(t *testing.T) {
			idempotentRunID := ulid.MustNew(ulid.Now(), rand.Reader)
			idempotentKey := fmt.Sprintf("idempotent-key-%s", idempotentRunID.String())

			idempotentInput := statev2.CreateState{
				Metadata: statev2.Metadata{
					ID: statev2.ID{
						RunID:      idempotentRunID,
						FunctionID: functionID,
						Tenant: statev2.Tenant{
							AccountID: accountID,
							EnvID:     workspaceID,
							AppID:     appID,
						},
					},
					Config: *statev2.InitConfig(&statev2.Config{
						Context:         map[string]any{"test": "context"},
						SpanID:          "test-span-id",
						EventIDs:        []ulid.ULID{eventID},
						Idempotency:     idempotentKey,
						FunctionVersion: 42,
						RequestVersion:  1,
					}),
				},
				Events: []json.RawMessage{eventBytes},
			}

			createdState, err := v2svc.Create(ctx, idempotentInput)
			require.NoError(t, err)

			stepID := "idempotent-step"
			stepData := json.RawMessage(`{"result": "same_data", "timestamp": "2023-01-01T00:00:00Z"}`)

			// Save step first time
			_, err1 := v2svc.SaveStep(ctx, createdState.Metadata.ID, stepID, stepData)
			assert.NoError(t, err1)

			// Save step second time with SAME data - reports the unchanged re-save
			_, err2 := v2svc.SaveStep(ctx, createdState.Metadata.ID, stepID, stepData)
			assert.ErrorIs(t, err2, statev2.ErrIdempotentResponse)
		})

		t.Run("SaveStep with same data reports accurate hasPending", func(t *testing.T) {
			runID := ulid.MustNew(ulid.Now(), rand.Reader)
			createdState, err := v2svc.Create(ctx, statev2.CreateState{
				Metadata: statev2.Metadata{
					ID: statev2.ID{
						RunID:      runID,
						FunctionID: functionID,
						Tenant: statev2.Tenant{
							AccountID: accountID,
							EnvID:     workspaceID,
							AppID:     appID,
						},
					},
					Config: *statev2.InitConfig(&statev2.Config{
						EventIDs:    []ulid.ULID{eventID},
						Idempotency: fmt.Sprintf("idempotent-pending-key-%s", runID.String()),
					}),
				},
				Events: []json.RawMessage{eventBytes},
			})
			require.NoError(t, err)
			id := createdState.Metadata.ID

			// Two parallel steps are pending.
			require.NoError(t, v2svc.SavePending(ctx, id, []string{"step-a", "step-b"}))
			dataA := json.RawMessage(`{"result": "a"}`)

			hasPending, err := v2svc.SaveStep(ctx, id, "step-a", dataA)
			require.NoError(t, err)
			require.True(t, hasPending, "step-b is still pending")

			hasPending, err = v2svc.SaveStep(ctx, id, "step-a", dataA)
			require.ErrorIs(t, err, statev2.ErrIdempotentResponse)
			require.True(t, hasPending, "idempotent re-save must still report step-b pending")

			hasPending, err = v2svc.SaveStep(ctx, id, "step-b", json.RawMessage(`{"result": "b"}`))
			require.NoError(t, err)
			require.False(t, hasPending, "nothing is pending once step-b finishes")

			hasPending, err = v2svc.SaveStep(ctx, id, "step-a", dataA)
			require.ErrorIs(t, err, statev2.ErrIdempotentResponse)
			require.False(t, hasPending, "idempotent re-save must report nothing pending")
		})
	})
}

func TestV2AdapterClaimFinalization(t *testing.T) {
	ctx := context.Background()

	mr, err := miniredis.Run()
	require.NoError(t, err)
	defer mr.Close()

	rc, err := rueidis.NewClient(rueidis.ClientOption{
		InitAddress:  []string{mr.Addr()},
		DisableCache: true,
	})
	require.NoError(t, err)
	defer rc.Close()

	unshardedClient := NewUnshardedClient(rc, StateDefaultKey, QueueDefaultKey)
	shardedClient := NewShardedClient(ShardedClientOpts{
		UnshardedClient:        unshardedClient,
		FunctionRunStateClient: rc,
		BatchClient:            rc,
		StateDefaultKey:        StateDefaultKey,
		QueueDefaultKey:        QueueDefaultKey,
		FnRunIsSharded:         AlwaysShardOnRun,
	})
	pauseStore := NewPauseStore(unshardedClient.Pauses())

	mgr, err := New(
		ctx,
		WithShardedClient(shardedClient),
		WithPauseDeleter(pauseStore),
	)
	require.NoError(t, err)

	v2svc := MustRunServiceV2(mgr)
	claimer, ok := v2svc.(statev2.FinalizationClaimAdapter)
	require.True(t, ok)

	functionID := uuid.New()
	accountID := uuid.New()
	workspaceID := uuid.New()
	appID := uuid.New()
	runID := ulid.MustNew(ulid.Now(), rand.Reader)
	eventID := ulid.MustNew(ulid.Now(), rand.Reader)

	rawEvent, err := json.Marshal(map[string]any{
		"name": "test.event",
		"id":   eventID.String(),
		"data": map[string]any{"ok": true},
	})
	require.NoError(t, err)

	md := statev2.Metadata{
		ID: statev2.ID{
			RunID:      runID,
			FunctionID: functionID,
			Tenant: statev2.Tenant{
				AccountID: accountID,
				EnvID:     workspaceID,
				AppID:     appID,
			},
		},
		Config: *statev2.InitConfig(&statev2.Config{
			EventIDs:        []ulid.ULID{eventID},
			Idempotency:     fmt.Sprintf("claim-finalize-%s", runID.String()),
			FunctionVersion: 1,
			RequestVersion:  1,
		}),
	}

	_, err = v2svc.Create(ctx, statev2.CreateState{
		Metadata: md,
		Events:   []json.RawMessage{rawEvent},
	})
	require.NoError(t, err)

	claim, err := claimer.ClaimFinalization(ctx, md)
	require.NoError(t, err)
	require.True(t, claim.Claimed())
	firstClaim := claim

	claim, err = claimer.ClaimFinalization(ctx, md)
	require.NoError(t, err)
	require.False(t, claim.Claimed())

	require.NoError(t, claim.Release(ctx), "duplicate claim release is a no-op")

	claim, err = claimer.ClaimFinalization(ctx, md)
	require.NoError(t, err)
	require.False(t, claim.Claimed())

	require.NoError(t, firstClaim.Release(ctx))

	claim, err = claimer.ClaimFinalization(ctx, md)
	require.NoError(t, err)
	require.True(t, claim.Claimed())
}

func TestV2AdapterFinalizationReleaseDoesNotDeleteNewerClaim(t *testing.T) {
	ctx := context.Background()

	mr, err := miniredis.Run()
	require.NoError(t, err)
	defer mr.Close()

	rc, err := rueidis.NewClient(rueidis.ClientOption{
		InitAddress:  []string{mr.Addr()},
		DisableCache: true,
	})
	require.NoError(t, err)
	defer rc.Close()

	unshardedClient := NewUnshardedClient(rc, StateDefaultKey, QueueDefaultKey)
	shardedClient := NewShardedClient(ShardedClientOpts{
		UnshardedClient:        unshardedClient,
		FunctionRunStateClient: rc,
		BatchClient:            rc,
		StateDefaultKey:        StateDefaultKey,
		QueueDefaultKey:        QueueDefaultKey,
		FnRunIsSharded:         AlwaysShardOnRun,
	})
	pauseStore := NewPauseStore(unshardedClient.Pauses())

	mgr, err := New(
		ctx,
		WithShardedClient(shardedClient),
		WithPauseDeleter(pauseStore),
	)
	require.NoError(t, err)

	v2svc := MustRunServiceV2(mgr)
	claimer, ok := v2svc.(statev2.FinalizationClaimAdapter)
	require.True(t, ok)

	functionID := uuid.New()
	accountID := uuid.New()
	workspaceID := uuid.New()
	appID := uuid.New()
	runID := ulid.MustNew(ulid.Now(), rand.Reader)
	eventID := ulid.MustNew(ulid.Now(), rand.Reader)

	rawEvent, err := json.Marshal(map[string]any{
		"name": "test.event",
		"id":   eventID.String(),
		"data": map[string]any{"ok": true},
	})
	require.NoError(t, err)

	md := statev2.Metadata{
		ID: statev2.ID{
			RunID:      runID,
			FunctionID: functionID,
			Tenant: statev2.Tenant{
				AccountID: accountID,
				EnvID:     workspaceID,
				AppID:     appID,
			},
		},
		Config: *statev2.InitConfig(&statev2.Config{
			EventIDs:        []ulid.ULID{eventID},
			Idempotency:     fmt.Sprintf("claim-finalize-newer-%s", runID.String()),
			FunctionVersion: 1,
			RequestVersion:  1,
		}),
	}

	_, err = v2svc.Create(ctx, statev2.CreateState{
		Metadata: md,
		Events:   []json.RawMessage{rawEvent},
	})
	require.NoError(t, err)

	firstClaim, err := claimer.ClaimFinalization(ctx, md)
	require.NoError(t, err)
	require.True(t, firstClaim.Claimed())

	// Simulate the first claim expiring while the first finalizer is still
	// running, then a retry acquiring a newer claim for the same run.
	mr.FastForward(consts.FunctionIdempotencyPeriod + time.Second)

	secondClaim, err := claimer.ClaimFinalization(ctx, md)
	require.NoError(t, err)
	require.True(t, secondClaim.Claimed())

	require.NoError(t, firstClaim.Release(ctx))

	thirdClaim, err := claimer.ClaimFinalization(ctx, md)
	require.NoError(t, err)
	require.False(t, thirdClaim.Claimed(), "old release must not delete a newer claim")
}

func TestV2AdapterWithDisabledRetries(t *testing.T) {
	ctx := context.Background()

	mr, err := miniredis.Run()
	require.NoError(t, err)
	defer mr.Close()

	rc, err := rueidis.NewClient(rueidis.ClientOption{
		InitAddress:  []string{mr.Addr()},
		DisableCache: true,
	})
	require.NoError(t, err)

	unshardedClient := NewUnshardedClient(rc, StateDefaultKey, QueueDefaultKey)
	shardedClient := NewShardedClient(ShardedClientOpts{
		UnshardedClient:        unshardedClient,
		FunctionRunStateClient: rc,
		BatchClient:            rc,
		StateDefaultKey:        StateDefaultKey,
		QueueDefaultKey:        QueueDefaultKey,
		FnRunIsSharded:         AlwaysShardOnRun,
	})
	pauseStore := NewPauseStore(unshardedClient.Pauses())

	mgr, err := New(
		ctx,
		WithShardedClient(shardedClient),
		WithPauseDeleter(pauseStore),
	)
	require.NoError(t, err)

	v2svc := MustRunServiceV2(mgr, WithDisabledRetries())

	functionID := uuid.New()
	accountID := uuid.New()
	workspaceID := uuid.New()
	appID := uuid.New()
	eventID := ulid.MustNew(ulid.Now(), rand.Reader)
	testRunID := ulid.MustNew(ulid.Now(), rand.Reader)
	testKey := fmt.Sprintf("test-key-no-retry-%s", testRunID.String())

	testEvent := map[string]any{
		"name": "test.event",
		"data": map[string]any{
			"user_id": "123",
			"action":  "clicked",
		},
		"id": eventID.String(),
	}

	eventBytes, err := json.Marshal(testEvent)
	require.NoError(t, err)

	t.Run("Basic functionality works with disabled retries", func(t *testing.T) {
		v2Input := statev2.CreateState{
			Metadata: statev2.Metadata{
				ID: statev2.ID{
					RunID:      testRunID,
					FunctionID: functionID,
					Tenant: statev2.Tenant{
						AccountID: accountID,
						EnvID:     workspaceID,
						AppID:     appID,
					},
				},
				Config: *statev2.InitConfig(&statev2.Config{
					Context:         map[string]any{"test": "context"},
					SpanID:          "test-span-id",
					EventIDs:        []ulid.ULID{eventID},
					Idempotency:     testKey,
					FunctionVersion: 42,
					RequestVersion:  1,
				}),
			},
			Events: []json.RawMessage{eventBytes},
		}

		createdState, err := v2svc.Create(ctx, v2Input)
		require.NoError(t, err)
		assert.NotZero(t, createdState.Metadata.ID.RunID)

		// Test that other operations still work
		exists, err := v2svc.Exists(ctx, createdState.Metadata.ID)
		require.NoError(t, err)
		assert.True(t, exists)

		// Test SaveStep works without retries
		stepData := json.RawMessage(`{"result": "no_retry_test"}`)
		_, err = v2svc.SaveStep(ctx, createdState.Metadata.ID, "no-retry-step", stepData)
		require.NoError(t, err)
	})
}

// mustV2Service spins up a miniredis, wires a sharded manager against it, and
// returns the v2 RunService plus the miniredis handle for key inspection.
func mustV2Service(t *testing.T, ctx context.Context) (statev2.RunService, *miniredis.Miniredis) {
	t.Helper()
	mr, err := miniredis.Run()
	require.NoError(t, err)
	t.Cleanup(mr.Close)

	rc, err := rueidis.NewClient(rueidis.ClientOption{
		InitAddress:  []string{mr.Addr()},
		DisableCache: true,
	})
	require.NoError(t, err)

	unshardedClient := NewUnshardedClient(rc, StateDefaultKey, QueueDefaultKey)
	shardedClient := NewShardedClient(ShardedClientOpts{
		UnshardedClient:        unshardedClient,
		FunctionRunStateClient: rc,
		BatchClient:            rc,
		StateDefaultKey:        StateDefaultKey,
		QueueDefaultKey:        QueueDefaultKey,
		FnRunIsSharded:         AlwaysShardOnRun,
	})
	pauseStore := NewPauseStore(unshardedClient.Pauses())

	mgr, err := New(ctx,
		WithShardedClient(shardedClient),
		WithPauseDeleter(pauseStore),
	)
	require.NoError(t, err)
	return MustRunServiceV2(mgr), mr
}

func TestV2AdapterLoadMetadataPersistsSizeFields(t *testing.T) {
	ctx := context.Background()
	svc, _ := mustV2Service(t, ctx)

	event, err := json.Marshal(map[string]any{"name": "sizes.test", "data": map[string]any{"k": "v"}})
	require.NoError(t, err)
	stepData := map[string]any{"result": "ok"}

	id := statev2.ID{
		RunID:      ulid.MustNew(ulid.Now(), rand.Reader),
		FunctionID: uuid.New(),
		Tenant: statev2.Tenant{
			AccountID: uuid.New(),
			EnvID:     uuid.New(),
			AppID:     uuid.New(),
		},
	}
	_, err = svc.Create(ctx, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID: id,
			Config: *statev2.InitConfig(&statev2.Config{
				SpanID:      "sizes-span",
				Idempotency: "sizes-" + id.RunID.String(),
			}),
		},
		Events: []json.RawMessage{event},
		Steps: []state.MemoizedStep{
			{ID: "step-1", Data: stepData},
		},
	})
	require.NoError(t, err)

	md, err := svc.LoadMetadata(ctx, id)
	require.NoError(t, err)
	assert.Positive(t, md.Metrics.EventSize, "EventSize must be persisted (>0) after Create")
	assert.Positive(t, md.Metrics.StateSize, "StateSize must be persisted (>0) after Create")
	assert.Equal(t, 1, md.Metrics.StepCount, "StepCount must reflect memoized steps")
}

func TestV2AdapterScheduledAt(t *testing.T) {
	scheduledAt := time.Now().Add(time.Hour).Truncate(time.Millisecond)

	tests := []struct {
		name        string
		scheduledAt time.Time
		// legacy removes the field from the metadata hash, as for state
		// written before scheduled_at existed.
		legacy   bool
		expected time.Time
	}{
		{name: "set", scheduledAt: scheduledAt, expected: scheduledAt},
		{name: "unset"},
		{name: "legacy state without field", scheduledAt: scheduledAt, legacy: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			svc, mr := mustV2Service(t, ctx)

			event, err := json.Marshal(map[string]any{"name": "scheduled.test"})
			require.NoError(t, err)

			id := statev2.ID{
				RunID:      ulid.MustNew(ulid.Now(), rand.Reader),
				FunctionID: uuid.New(),
				Tenant: statev2.Tenant{
					AccountID: uuid.New(),
					EnvID:     uuid.New(),
					AppID:     uuid.New(),
				},
			}
			_, err = svc.Create(ctx, statev2.CreateState{
				Metadata: statev2.Metadata{
					ID: id,
					Config: *statev2.InitConfig(&statev2.Config{
						SpanID:      "scheduled-span",
						Idempotency: "scheduled-" + id.RunID.String(),
						ScheduledAt: tc.scheduledAt,
					}),
				},
				Events: []json.RawMessage{event},
			})
			require.NoError(t, err)

			if tc.legacy {
				var removed int
				for _, k := range mr.Keys() {
					if strings.HasSuffix(k, ":metadata:"+id.RunID.String()) {
						require.NotEmpty(t, mr.HGet(k, "schat"))
						mr.HDel(k, "schat")
						removed++
					}
				}
				require.Equal(t, 1, removed, "expected to remove schat from the metadata hash")
			}

			md, err := svc.LoadMetadata(ctx, id)
			require.NoError(t, err)
			assert.True(t, tc.expected.Equal(md.Config.ScheduledAt), "expected %s, got %s", tc.expected, md.Config.ScheduledAt)
			assert.Equal(t, tc.expected.IsZero(), md.Config.ScheduledAt.IsZero())

			// Migrate must carry the field across clusters.
			dstSvc, _ := mustV2Service(t, ctx)
			require.NoError(t, dstSvc.Migrate(ctx, statev2.MigrateState{
				Metadata: md,
				Events:   []json.RawMessage{event},
				Stack:    md.Stack,
			}))
			dstMD, err := dstSvc.LoadMetadata(ctx, id)
			require.NoError(t, err)
			assert.True(t, tc.expected.Equal(dstMD.Config.ScheduledAt), "expected %s, got %s", tc.expected, dstMD.Config.ScheduledAt)
		})
	}
}

func TestV2AdapterMigrate(t *testing.T) {
	ctx := context.Background()
	srcSvc, srcMR := mustV2Service(t, ctx)
	dstSvc, dstMR := mustV2Service(t, ctx)

	id := statev2.ID{
		RunID:      ulid.MustNew(ulid.Now(), rand.Reader),
		FunctionID: uuid.New(),
		Tenant: statev2.Tenant{
			AccountID: uuid.New(),
			EnvID:     uuid.New(),
			AppID:     uuid.New(),
		},
	}
	owner := constraintapi.RunSemaphoreOwner(id.RunID)
	sem := constraintapi.Semaphore{ID: constraintapi.SemaphoreIDFn(id.FunctionID), Weight: 1, Release: constraintapi.SemaphoreReleaseManual}
	event, err := json.Marshal(map[string]any{"name": "migrate.test"})
	require.NoError(t, err)

	// Seed source with a run + pre-memoized step + step_input + pending step + defer.
	_, err = srcSvc.Create(ctx, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID: id,
			Config: *statev2.InitConfig(&statev2.Config{
				SpanID:         "src-span",
				Idempotency:    "migrate-" + id.RunID.String(),
				SemaphoreOwner: &owner,
				Semaphores:     []constraintapi.Semaphore{sem},
			}),
		},
		Events: []json.RawMessage{event},
		Steps: []state.MemoizedStep{
			{ID: "step-a", Data: map[string]any{"v": 1}},
		},
		StepInputs: []state.MemoizedStep{
			{ID: "step-input-1", Data: map[string]any{"in": "a"}},
		},
	})
	require.NoError(t, err)
	require.NoError(t, srcSvc.SavePending(ctx, id, []string{"pending-1"}))
	require.NoError(t, srcSvc.SaveDefer(ctx, id, statev2.Defer{
		FnSlug: "migrate/deferred", HashedID: "hash-1",
		Input: json.RawMessage(`{"payload":"one"}`),
	}))

	// Build a MigrateState from the source, filtering wrapped inputs out of Steps.
	md, err := srcSvc.LoadMetadata(ctx, id)
	require.NoError(t, err)
	require.Equal(t, &owner, md.Config.SemaphoreOwner)
	require.Equal(t, []constraintapi.Semaphore{sem}, md.Config.Semaphores)
	events, err := srcSvc.LoadEvents(ctx, id)
	require.NoError(t, err)
	steps, err := srcSvc.LoadSteps(ctx, id)
	require.NoError(t, err)
	inputs, err := srcSvc.LoadStepInputs(ctx, id)
	require.NoError(t, err)
	pending, err := srcSvc.LoadPending(ctx, id)
	require.NoError(t, err)
	defers, err := srcSvc.LoadDefers(ctx, id)
	require.NoError(t, err)

	pureSteps := make(map[string]json.RawMessage, len(steps))
	for k, v := range steps {
		var probe map[string]json.RawMessage
		if err := json.Unmarshal(v, &probe); err == nil && len(probe) == 1 {
			if _, isInputWrap := probe["input"]; isInputWrap {
				continue
			}
		}
		pureSteps[k] = v
	}

	migrateState := statev2.MigrateState{
		Metadata:     md,
		Events:       events,
		Steps:        pureSteps,
		StepInputs:   inputs,
		Stack:        md.Stack,
		PendingSteps: pending,
		Defers:       defers,
	}
	require.NoError(t, dstSvc.Migrate(ctx, migrateState))
	dstMetadata, err := dstSvc.LoadMetadata(ctx, id)
	require.NoError(t, err)
	require.Equal(t, &owner, dstMetadata.Config.SemaphoreOwner)
	require.Equal(t, []constraintapi.Semaphore{sem}, dstMetadata.Config.Semaphores)

	// Idempotency keys are intentionally not migrated (they expire naturally
	// on the source cluster), so filter them out before comparing.
	filterKeys := func(keys []string) []string {
		out := make([]string, 0, len(keys))
		for _, k := range keys {
			if strings.Contains(k, ":key:") {
				continue
			}
			out = append(out, k)
		}
		return out
	}
	assert.ElementsMatch(t, filterKeys(srcMR.Keys()), filterKeys(dstMR.Keys()), "redis keys must match after migrate")

	// LoadState output must match between source and destination.
	srcState, err := srcSvc.LoadState(ctx, id)
	require.NoError(t, err)
	dstState, err := dstSvc.LoadState(ctx, id)
	require.NoError(t, err)
	srcJSON, err := json.Marshal(srcState.Steps)
	require.NoError(t, err)
	dstJSON, err := json.Marshal(dstState.Steps)
	require.NoError(t, err)
	assert.JSONEq(t, string(srcJSON), string(dstJSON), "steps must match")

	srcPending, err := srcSvc.LoadPending(ctx, id)
	require.NoError(t, err)
	dstPending, err := dstSvc.LoadPending(ctx, id)
	require.NoError(t, err)
	assert.ElementsMatch(t, srcPending, dstPending, "pending must match")

	srcDefers, err := srcSvc.LoadDefers(ctx, id)
	require.NoError(t, err)
	dstDefers, err := dstSvc.LoadDefers(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, srcDefers, dstDefers, "defers must match")

	before := dstMR.Dump()
	require.NoError(t, dstSvc.Migrate(ctx, migrateState))
	assert.Equal(t, before, dstMR.Dump(), "re-running Migrate with the same snapshot must not change destination state")
}

func TestV2AdapterLookupIdempotency(t *testing.T) {
	ctx := context.Background()
	svc, _ := mustV2Service(t, ctx)

	id := statev2.ID{
		RunID:      ulid.MustNew(ulid.Now(), rand.Reader),
		FunctionID: uuid.New(),
		Tenant: statev2.Tenant{
			AccountID: uuid.New(),
			EnvID:     uuid.New(),
			AppID:     uuid.New(),
		},
	}
	key := "lookup-" + id.RunID.String()

	// Missing key returns (nil, nil).
	entry, err := svc.LookupIdempotency(ctx, id, key)
	require.NoError(t, err)
	assert.Nil(t, entry)

	// After Create, LookupIdempotency returns a non-tombstone entry.
	_, err = svc.Create(ctx, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID: id,
			Config: *statev2.InitConfig(&statev2.Config{
				SpanID:      "lookup-span",
				Idempotency: key,
			}),
		},
		Events: []json.RawMessage{[]byte(`{"name":"lookup.test"}`)},
	})
	require.NoError(t, err)

	entry, err = svc.LookupIdempotency(ctx, id, key)
	require.NoError(t, err)
	require.NotNil(t, entry)
	assert.Equal(t, id.RunID, entry.RunID)
	assert.False(t, entry.IsTombstone)

	// After Delete, LookupIdempotency returns a tombstone entry.
	require.NoError(t, svc.Delete(ctx, id))

	entry, err = svc.LookupIdempotency(ctx, id, key)
	require.NoError(t, err)
	require.NotNil(t, entry)
	assert.Equal(t, id.RunID, entry.RunID)
	assert.True(t, entry.IsTombstone)
}

func TestV2AdapterLookupIdempotencyCleansUpOldMarkerOnlyTombstone(t *testing.T) {
	ctx := context.Background()
	svc, redis := mustV2Service(t, ctx)
	id := statev2.ID{
		RunID:      ulid.MustNew(ulid.Now(), rand.Reader),
		FunctionID: uuid.New(),
		Tenant: statev2.Tenant{
			AccountID: uuid.New(),
			EnvID:     uuid.New(),
			AppID:     uuid.New(),
		},
	}
	key := "old-marker-only-tombstone"
	redisKey := fmt.Sprintf("{estate:%s}:key:%s", id.Tenant.AccountID, key)
	require.NoError(t, redis.Set(redisKey, string(consts.FunctionIdempotencyTombstone)))

	entry, err := svc.LookupIdempotency(ctx, id, key)
	require.NoError(t, err)
	assert.Nil(t, entry)
	assert.False(t, redis.Exists(redisKey))

	require.NoError(t, redis.Set(redisKey, string(consts.FunctionIdempotencyTombstone)))
	redis.SetTTL(redisKey, time.Hour)
	entry, err = svc.LookupIdempotency(ctx, id, key)
	require.NoError(t, err)
	require.NotNil(t, entry)
	assert.True(t, entry.IsTombstone)
	assert.True(t, redis.Exists(redisKey))
}

// recordingPauseDeleter counts DeletePausesForRun calls for verifying
// Delete's cascade behavior.
type recordingPauseDeleter struct{ calls int }

func (r *recordingPauseDeleter) DeletePausesForRun(_ context.Context, _ ulid.ULID, _ uuid.UUID) error {
	r.calls++
	return nil
}

func TestV2AdapterDeleteWithIsMigration(t *testing.T) {
	ctx := context.Background()

	mr, err := miniredis.Run()
	require.NoError(t, err)
	defer mr.Close()

	rc, err := rueidis.NewClient(rueidis.ClientOption{
		InitAddress:  []string{mr.Addr()},
		DisableCache: true,
	})
	require.NoError(t, err)

	unsharded := NewUnshardedClient(rc, StateDefaultKey, QueueDefaultKey)
	sharded := NewShardedClient(ShardedClientOpts{
		UnshardedClient:        unsharded,
		FunctionRunStateClient: rc,
		BatchClient:            rc,
		StateDefaultKey:        StateDefaultKey,
		QueueDefaultKey:        QueueDefaultKey,
		FnRunIsSharded:         AlwaysShardOnRun,
	})
	rec := &recordingPauseDeleter{}
	mgr, err := New(ctx,
		WithShardedClient(sharded),
		WithPauseDeleter(rec),
	)
	require.NoError(t, err)
	svc := MustRunServiceV2(mgr)

	seed := func(t *testing.T) statev2.ID {
		t.Helper()
		id := statev2.ID{
			RunID:      ulid.MustNew(ulid.Now(), rand.Reader),
			FunctionID: uuid.New(),
			Tenant: statev2.Tenant{
				AccountID: uuid.New(),
				EnvID:     uuid.New(),
				AppID:     uuid.New(),
			},
		}
		_, err := svc.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID: id,
				Config: *statev2.InitConfig(&statev2.Config{
					SpanID:      "delete-span",
					Idempotency: "delete-" + id.RunID.String(),
				}),
			},
			Events: []json.RawMessage{[]byte(`{"name":"delete.test"}`)},
		})
		require.NoError(t, err)
		return id
	}

	// Normal Delete cascades to pauseDeleter.
	id1 := seed(t)
	before := rec.calls
	require.NoError(t, svc.Delete(ctx, id1))
	assert.Equal(t, before+1, rec.calls, "normal Delete must call DeletePausesForRun")

	// Delete with WithIsMigration skips the pauseDeleter.
	id2 := seed(t)
	before = rec.calls
	require.NoError(t, svc.Delete(ctx, id2, state.WithIsMigration()))
	assert.Equal(t, before, rec.calls, "Delete with WithIsMigration must skip pause cleanup")
}

// A run migrated while a read waits keeps the read: the next message of its
// inbox wakes it on the destination, and an inbox that was closed stays
// closed.
func TestV2AdapterMigrateKeepsInboxWaits(t *testing.T) {
	ctx := context.Background()
	srcSvc, _ := mustV2Service(t, ctx)
	dstSvc, _ := mustV2Service(t, ctx)

	id := statev2.ID{
		RunID:      ulid.MustNew(ulid.Now(), rand.Reader),
		FunctionID: uuid.New(),
		Tenant:     statev2.Tenant{AccountID: uuid.New(), EnvID: uuid.New(), AppID: uuid.New()},
	}
	event, err := json.Marshal(map[string]any{"name": "migrate.test"})
	require.NoError(t, err)

	_, err = srcSvc.Create(ctx, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     id,
			Config: *statev2.InitConfig(&statev2.Config{SpanID: "src-span", Idempotency: "migrate-waits-" + id.RunID.String()}),
		},
		Events: []json.RawMessage{event},
	})
	require.NoError(t, err)
	require.NoError(t, srcSvc.SavePending(ctx, id, []string{"read-1", "close-1"}))

	wait := statev2.InboxWait{ID: "read-1", Inbox: "inbox-1", Seen: "", Timer: true, Incoming: "read-1", GroupID: "group-1"}
	wake, err := srcSvc.RecordInboxWait(ctx, id, wait)
	require.NoError(t, err)
	require.Nil(t, wake, "nothing to read yet")

	_, _, err = srcSvc.CloseInbox(ctx, id, statev2.InboxClose{StepID: "close-1", Inbox: "inbox-2"})
	require.NoError(t, err)

	recorded, err := srcSvc.LoadInboxWaits(ctx, id)
	require.NoError(t, err)
	require.Equal(t, []statev2.InboxWait{wait}, recorded.Waits)
	require.Equal(t, []string{"inbox-2"}, recorded.Closed)

	md, err := srcSvc.LoadMetadata(ctx, id)
	require.NoError(t, err)
	events, err := srcSvc.LoadEvents(ctx, id)
	require.NoError(t, err)
	steps, err := srcSvc.LoadSteps(ctx, id)
	require.NoError(t, err)
	pending, err := srcSvc.LoadPending(ctx, id)
	require.NoError(t, err)

	require.NoError(t, dstSvc.Migrate(ctx, statev2.MigrateState{
		Metadata:     md,
		Events:       events,
		Steps:        steps,
		Stack:        md.Stack,
		PendingSteps: pending,
		InboxWaits:   recorded,
	}))

	moved, err := dstSvc.LoadInboxWaits(ctx, id)
	require.NoError(t, err)
	require.Equal(t, recorded, moved)

	wake, err = dstSvc.SaveInboxMessage(ctx, id, statev2.InboxMessage{
		StepID: "m1",
		Inbox:  "inbox-1",
		Value:  []byte(`{"inngest/inbox":"inbox-1","data":{"name":"a.b"}}`),
	})
	require.NoError(t, err)
	require.NotNil(t, wake)
	require.Equal(t, "read-1", wake.Wait.ID)
	require.Equal(t, "m1", wake.MessageStep)

	_, err = dstSvc.SaveInboxMessage(ctx, id, statev2.InboxMessage{
		StepID: "m2",
		Inbox:  "inbox-2",
		Value:  []byte(`{"inngest/inbox":"inbox-2","data":{"name":"a.b"}}`),
	})
	require.ErrorIs(t, err, statev2.ErrInboxClosed, "a message for a closed inbox is dropped")

	late, err := dstSvc.RecordInboxWait(ctx, id, statev2.InboxWait{ID: "read-2", Inbox: "inbox-2"})
	require.NoError(t, err)
	require.NotNil(t, late)
	require.True(t, late.Closed, "a read recorded after its inbox closed is ended")
}
