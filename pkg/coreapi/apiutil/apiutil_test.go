package apiutil

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/publicerr"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

type stubRunService struct {
	statev2.RunService

	loadMetadata func(ctx context.Context, id statev2.ID, opts ...statev2.LoadMetadataOption) (statev2.Metadata, error)
	deleteRun    func(ctx context.Context, id statev2.ID, opts ...statev2.DeleteOption) error
}

func (s *stubRunService) LoadMetadata(ctx context.Context, id statev2.ID, opts ...statev2.LoadMetadataOption) (statev2.Metadata, error) {
	return s.loadMetadata(ctx, id, opts...)
}

func (s *stubRunService) Delete(ctx context.Context, id statev2.ID, opts ...statev2.DeleteOption) error {
	return s.deleteRun(ctx, id, opts...)
}

func TestCancelRun(t *testing.T) {
	ctx := context.Background()
	accountID := uuid.New()
	envID := uuid.New()
	appID := uuid.New()
	fnID := uuid.New()
	runID := ulid.Make()

	fullID := statev2.ID{
		RunID:      runID,
		FunctionID: fnID,
		Tenant: statev2.Tenant{
			AccountID: accountID,
			EnvID:     envID,
			AppID:     appID,
		},
	}

	t.Run("nil state manager returns error", func(t *testing.T) {
		err := CancelRun(ctx, nil, accountID, runID)
		require.Error(t, err)
	})

	t.Run("not found returns 404", func(t *testing.T) {
		for _, notFoundErr := range []error{statev2.ErrRunNotFound, statev2.ErrMetadataNotFound} {
			svc := &stubRunService{
				loadMetadata: func(ctx context.Context, id statev2.ID, opts ...statev2.LoadMetadataOption) (statev2.Metadata, error) {
					return statev2.Metadata{}, notFoundErr
				},
			}
			err := CancelRun(ctx, svc, accountID, runID)
			var pubErr publicerr.Error
			require.ErrorAs(t, err, &pubErr)
			require.Equal(t, 404, pubErr.Status)
		}
	})

	t.Run("metadata load failure returns 500", func(t *testing.T) {
		svc := &stubRunService{
			loadMetadata: func(ctx context.Context, id statev2.ID, opts ...statev2.LoadMetadataOption) (statev2.Metadata, error) {
				return statev2.Metadata{}, errors.New("backend unavailable")
			},
		}
		err := CancelRun(ctx, svc, accountID, runID)
		var pubErr publicerr.Error
		require.ErrorAs(t, err, &pubErr)
		require.Equal(t, 500, pubErr.Status)
	})

	t.Run("deletes run with loaded metadata ID", func(t *testing.T) {
		var loadedID, deletedID statev2.ID
		svc := &stubRunService{
			loadMetadata: func(ctx context.Context, id statev2.ID, opts ...statev2.LoadMetadataOption) (statev2.Metadata, error) {
				loadedID = id
				return statev2.Metadata{ID: fullID}, nil
			},
			deleteRun: func(ctx context.Context, id statev2.ID, opts ...statev2.DeleteOption) error {
				deletedID = id
				return nil
			},
		}

		require.NoError(t, CancelRun(ctx, svc, accountID, runID))
		require.Equal(t, runID, loadedID.RunID)
		require.Equal(t, accountID, loadedID.Tenant.AccountID)
		require.Equal(t, fullID, deletedID)
	})

	t.Run("concurrent delete race is idempotent", func(t *testing.T) {
		svc := &stubRunService{
			loadMetadata: func(ctx context.Context, id statev2.ID, opts ...statev2.LoadMetadataOption) (statev2.Metadata, error) {
				return statev2.Metadata{ID: fullID}, nil
			},
			deleteRun: func(ctx context.Context, id statev2.ID, opts ...statev2.DeleteOption) error {
				return statev2.ErrRunNotFound
			},
		}

		require.NoError(t, CancelRun(ctx, svc, accountID, runID))
	})

	t.Run("delete failure returns 500", func(t *testing.T) {
		svc := &stubRunService{
			loadMetadata: func(ctx context.Context, id statev2.ID, opts ...statev2.LoadMetadataOption) (statev2.Metadata, error) {
				return statev2.Metadata{ID: fullID}, nil
			},
			deleteRun: func(ctx context.Context, id statev2.ID, opts ...statev2.DeleteOption) error {
				return errors.New("delete failed")
			},
		}

		err := CancelRun(ctx, svc, accountID, runID)
		var pubErr publicerr.Error
		require.ErrorAs(t, err, &pubErr)
		require.Equal(t, 500, pubErr.Status)
	})
}
