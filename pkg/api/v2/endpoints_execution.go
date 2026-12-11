package apiv2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/inngest/inngest/pkg/api/v2/apiv2base"
	"github.com/inngest/inngest/pkg/domain"
	"github.com/inngest/inngest/pkg/execution/objects"
	apiv2 "github.com/inngest/inngest/proto/gen/api/v2"
	"github.com/oklog/ulid/v2"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func (s *Service) GetObjectInbox(ctx context.Context, req *apiv2.GetObjectInboxRequest) (*apiv2.GetObjectInboxResponse, error) {
	if req.RunId == "" {
		return nil, s.base.NewError(http.StatusBadRequest, apiv2base.ErrorMissingField, "Run ID is required")
	}
	if req.Inbox == "" {
		return nil, s.base.NewError(http.StatusBadRequest, apiv2base.ErrorMissingField, "Inbox name is required")
	}

	if result := s.rateLimiter.CheckRateLimit(ctx, apiv2.V2_GetObjectInbox_FullMethodName); result.Limited {
		return nil, s.base.NewError(http.StatusTooManyRequests, apiv2base.ErrorRateLimited, "API rate limit exceeded")
	}

	if s.objectInbox == nil {
		return nil, s.base.NewError(http.StatusNotImplemented, apiv2base.ErrorNotImplemented, "Get object inbox is not implemented")
	}

	runID, err := ulid.Parse(decodePathParam(req.RunId))
	if err != nil {
		return nil, s.base.NewError(http.StatusBadRequest, apiv2base.ErrorInvalidFieldFormat, "Run ID must be a valid ULID")
	}
	inbox := decodePathParam(req.Inbox)
	if inbox == "" {
		return nil, s.base.NewError(http.StatusBadRequest, apiv2base.ErrorMissingField, "Inbox name is required")
	}

	var limit int
	if req.Limit != nil {
		if *req.Limit <= 0 {
			return nil, s.base.NewError(http.StatusBadRequest, apiv2base.ErrorInvalidFieldFormat, "Limit must be a positive integer")
		}
		limit = int(*req.Limit)
	}

	events, err := s.objectInbox.GetObjectInbox(ctx, runID, inbox, limit)
	switch {
	case errors.Is(err, ErrObjectRunStateGone):
		return nil, s.base.NewError(http.StatusGone, apiv2base.ErrorNotFound, "Runtime state is no longer available for this run")
	case err != nil:
		return nil, s.base.NewError(http.StatusInternalServerError, apiv2base.ErrorInternalError, "Unable to read object inbox")
	}

	data := make([]*apiv2.ObjectInboxEvent, 0, len(events))
	for _, ev := range events {
		var m map[string]any
		if err := json.Unmarshal(ev.Event, &m); err != nil {
			return nil, s.base.NewError(http.StatusInternalServerError, apiv2base.ErrorInternalError, "Unable to decode object inbox event")
		}
		st, err := structpb.NewStruct(m)
		if err != nil {
			return nil, s.base.NewError(http.StatusInternalServerError, apiv2base.ErrorInternalError, "Unable to encode object inbox event")
		}
		data = append(data, &apiv2.ObjectInboxEvent{
			Id:    ev.ID.String(),
			Event: st,
		})
	}

	return &apiv2.GetObjectInboxResponse{
		Data: data,
		Metadata: &apiv2.ResponseMetadata{
			FetchedAt: timestamppb.New(time.Now()),
		},
	}, nil
}

// GetObjectState returns the committed state of the instance of an object function
// for a key.  it reads only, so a caller sees whatever the last run for the
// key committed.
func (s *Service) GetObjectState(ctx context.Context, req *apiv2.GetObjectStateRequest) (*apiv2.GetObjectStateResponse, error) {
	if req.AppId == "" || req.FunctionId == "" {
		return nil, s.base.NewError(http.StatusBadRequest, apiv2base.ErrorMissingField, "App ID and function ID are required")
	}
	if req.Key == "" {
		return nil, s.base.NewError(http.StatusBadRequest, apiv2base.ErrorMissingField, "An object key is required")
	}

	if result := s.rateLimiter.CheckRateLimit(ctx, apiv2.V2_GetObjectState_FullMethodName); result.Limited {
		return nil, s.base.NewError(http.StatusTooManyRequests, apiv2base.ErrorRateLimited, "API rate limit exceeded")
	}

	if s.objectStates == nil || s.functions == nil {
		return nil, s.base.NewError(http.StatusNotImplemented, apiv2base.ErrorNotImplemented, "Get object state is not implemented")
	}

	fn, err := s.functions.GetFunctionByApp(ctx, decodePathParam(req.AppId), decodePathParam(req.FunctionId))
	if err != nil {
		return nil, s.getFunctionError(err)
	}

	// a scoped object has one instance per (scope, key), so the same key
	// without its scope names another instance.
	id := objects.NewScopedID(domain.NewTenant(fn.AccountID, fn.EnvironmentID), fn.ID, req.GetScope(), req.Key)

	snap, err := s.objectStates.Load(ctx, id)
	if err != nil && !errors.Is(err, objects.ErrNotFound) {
		return nil, s.base.NewError(http.StatusInternalServerError, apiv2base.ErrorInternalError, "Unable to load object state")
	}

	// an expired record stays in the store until its expiry item deletes
	// it.  the instance is already gone.
	if snap.IsExpired(time.Now()) {
		snap = objects.Snapshot{}
	}

	metadata := &apiv2.ResponseMetadata{FetchedAt: timestamppb.New(time.Now())}

	version := objectStateVersion(snap)

	// a caller that says which version it has gets the state only when a
	// later commit moved it.
	if version != "" && req.Version != nil && *req.Version == version {
		return &apiv2.GetObjectStateResponse{
			Data:     &apiv2.ObjectState{Version: version, Unchanged: true},
			Metadata: metadata,
		}, nil
	}

	state := structpb.NewNullValue()
	if snap.State != nil {
		state = &structpb.Value{}
		if err := state.UnmarshalJSON(snap.State); err != nil {
			return nil, s.base.NewError(http.StatusInternalServerError, apiv2base.ErrorInternalError, "Unable to decode object state")
		}
	}

	return &apiv2.GetObjectStateResponse{
		Data:     &apiv2.ObjectState{State: state, Version: version},
		Metadata: metadata,
	}, nil
}

// objectStateVersion names one commit of one instance.  the commit counter
// starts again at 0 each time a key is opened, so the counter alone repeats
// across instances of a key.  it is empty until the first commit.
func objectStateVersion(snap objects.Snapshot) string {
	if snap.Counter == 0 {
		return ""
	}
	return fmt.Sprintf("%s:%d", snap.ObjectID, snap.Counter)
}
