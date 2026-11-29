package apiv2

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/inngest/inngest/pkg/api/v2/apiv2base"
	apiv2 "github.com/inngest/inngest/proto/gen/api/v2"
	"github.com/oklog/ulid/v2"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func (s *Service) GetLoopInbox(ctx context.Context, req *apiv2.GetLoopInboxRequest) (*apiv2.GetLoopInboxResponse, error) {
	if req.RunId == "" {
		return nil, s.base.NewError(http.StatusBadRequest, apiv2base.ErrorMissingField, "Run ID is required")
	}
	if req.Inbox == "" {
		return nil, s.base.NewError(http.StatusBadRequest, apiv2base.ErrorMissingField, "Inbox name is required")
	}

	if result := s.rateLimiter.CheckRateLimit(ctx, apiv2.V2_GetLoopInbox_FullMethodName); result.Limited {
		return nil, s.base.NewError(http.StatusTooManyRequests, apiv2base.ErrorRateLimited, "API rate limit exceeded")
	}

	if s.loopInbox == nil {
		return nil, s.base.NewError(http.StatusNotImplemented, apiv2base.ErrorNotImplemented, "Get loop inbox is not implemented")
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

	events, err := s.loopInbox.GetLoopInbox(ctx, runID, inbox, limit)
	switch {
	case errors.Is(err, ErrLoopRunStateGone):
		return nil, s.base.NewError(http.StatusGone, apiv2base.ErrorNotFound, "Runtime state is no longer available for this run")
	case err != nil:
		return nil, s.base.NewError(http.StatusInternalServerError, apiv2base.ErrorInternalError, "Unable to read loop inbox")
	}

	data := make([]*apiv2.LoopInboxEvent, 0, len(events))
	for _, ev := range events {
		var m map[string]any
		if err := json.Unmarshal(ev.Event, &m); err != nil {
			return nil, s.base.NewError(http.StatusInternalServerError, apiv2base.ErrorInternalError, "Unable to decode loop inbox event")
		}
		st, err := structpb.NewStruct(m)
		if err != nil {
			return nil, s.base.NewError(http.StatusInternalServerError, apiv2base.ErrorInternalError, "Unable to encode loop inbox event")
		}
		data = append(data, &apiv2.LoopInboxEvent{
			Id:    ev.ID.String(),
			Event: st,
		})
	}

	return &apiv2.GetLoopInboxResponse{
		Data: data,
		Metadata: &apiv2.ResponseMetadata{
			FetchedAt: timestamppb.New(time.Now()),
		},
	}, nil
}
