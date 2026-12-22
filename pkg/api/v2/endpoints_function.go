package apiv2

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/api/v2/apiv2base"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/coreapi/graph/models"
	"github.com/inngest/inngest/pkg/event"
	"github.com/inngest/inngest/pkg/execution"
	"github.com/inngest/inngest/pkg/execution/executor"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/execution/state"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/telemetry/metrics"
	"github.com/inngest/inngest/pkg/util"
	apiv2 "github.com/inngest/inngest/proto/gen/api/v2"
	"github.com/oklog/ulid/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	defaultFunctionsLimit = 20
	maxFunctionsLimit     = 100
	maxBulkFunctionIDs    = 500
)

func (s *Service) GetFunction(ctx context.Context, req *apiv2.GetFunctionRequest) (*apiv2.GetFunctionResponse, error) {
	if req.AppId == "" || req.FunctionId == "" {
		return nil, s.base.NewError(http.StatusBadRequest, apiv2base.ErrorMissingField, "App ID and function ID are required")
	}

	if result := s.rateLimiter.CheckRateLimit(ctx, apiv2.V2_GetFunction_FullMethodName); result.Limited {
		return nil, s.base.NewError(http.StatusTooManyRequests, apiv2base.ErrorRateLimited,
			"API rate limit exceeded. The request was rejected and no function was fetched.")
	}

	if s.functions == nil {
		return nil, s.base.NewError(http.StatusNotImplemented, apiv2base.ErrorNotImplemented, "Get function is not yet implemented")
	}

	appID := decodePathParam(req.AppId)
	functionID := decodePathParam(req.FunctionId)

	fn, err := s.functions.GetFunctionByApp(ctx, appID, functionID)
	if err != nil {
		return nil, s.getFunctionError(err)
	}
	fn.AppName = appID
	fn.Function.Slug = publicFunctionID(appID, functionID, fn)

	return s.getFunctionResponse(ctx, fn), nil
}

func (s *Service) PauseFunction(ctx context.Context, req *apiv2.PauseFunctionRequest) (*apiv2.PauseFunctionResponse, error) {
	data, metadata, err := s.setFunctionPaused(ctx, req.AppId, req.FunctionId, functionPauseOperation{
		action: "pause", title: "Pause", pastAction: "paused",
		method: apiv2.V2_PauseFunction_FullMethodName,
		apply:  FunctionPauser.PauseFunction,
	})
	if err != nil {
		return nil, err
	}
	return &apiv2.PauseFunctionResponse{Data: data, Metadata: metadata}, nil
}

func (s *Service) ResumeFunction(ctx context.Context, req *apiv2.ResumeFunctionRequest) (*apiv2.ResumeFunctionResponse, error) {
	data, metadata, err := s.setFunctionPaused(ctx, req.AppId, req.FunctionId, functionPauseOperation{
		action: "resume", title: "Resume", pastAction: "resumed",
		method: apiv2.V2_ResumeFunction_FullMethodName,
		apply:  FunctionPauser.ResumeFunction,
	})
	if err != nil {
		return nil, err
	}
	return &apiv2.ResumeFunctionResponse{Data: data, Metadata: metadata}, nil
}

func (s *Service) ArchiveFunction(ctx context.Context, req *apiv2.ArchiveFunctionRequest) (*apiv2.ArchiveFunctionResponse, error) {
	data, metadata, err := s.setFunctionArchived(ctx, req.AppId, req.FunctionId, functionArchiveOperation{
		action: "archive", title: "Archive", pastAction: "archived",
		method: apiv2.V2_ArchiveFunction_FullMethodName,
		apply:  FunctionArchiver.ArchiveFunction,
	})
	if err != nil {
		return nil, err
	}
	return &apiv2.ArchiveFunctionResponse{Data: data, Metadata: metadata}, nil
}

func (s *Service) UnarchiveFunction(ctx context.Context, req *apiv2.UnarchiveFunctionRequest) (*apiv2.UnarchiveFunctionResponse, error) {
	data, metadata, err := s.setFunctionArchived(ctx, req.AppId, req.FunctionId, functionArchiveOperation{
		action: "unarchive", title: "Unarchive", pastAction: "unarchived",
		method: apiv2.V2_UnarchiveFunction_FullMethodName,
		apply:  FunctionArchiver.UnarchiveFunction,
	})
	if err != nil {
		return nil, err
	}
	return &apiv2.UnarchiveFunctionResponse{Data: data, Metadata: metadata}, nil
}

type functionArchiveOperation struct {
	action, title, pastAction, method string
	apply                             func(FunctionArchiver, context.Context, inngest.DeployedFunction) (inngest.DeployedFunction, error)
}

func (s *Service) setFunctionArchived(ctx context.Context, appID, functionID string, op functionArchiveOperation) (*apiv2.Function, *apiv2.ResponseMetadata, error) {
	if appID == "" || functionID == "" {
		return nil, nil, s.base.NewError(http.StatusBadRequest, apiv2base.ErrorMissingField, "App ID and function ID are required")
	}
	if result := s.rateLimiter.CheckRateLimit(ctx, op.method); result.Limited {
		return nil, nil, s.base.NewError(http.StatusTooManyRequests, apiv2base.ErrorRateLimited,
			"API rate limit exceeded. The request was rejected and no function was "+op.pastAction+".")
	}
	if s.functions == nil || s.functionArchiver == nil {
		return nil, nil, s.base.NewError(http.StatusNotImplemented, apiv2base.ErrorNotImplemented, op.title+" function is not yet implemented")
	}

	appID = decodePathParam(appID)
	functionID = decodePathParam(functionID)
	fn, err := s.functions.GetFunctionByApp(ctx, appID, functionID)
	if err != nil {
		if !errors.Is(err, ErrFunctionNotFound) {
			logger.From(ctx).Error("unable to fetch function", "error", err, "app_id", appID, "function_id", functionID, "method", op.method)
		}
		return nil, nil, s.getFunctionError(err)
	}
	fn, err = op.apply(s.functionArchiver, ctx, fn)
	if errors.Is(err, ErrFunctionNotFound) {
		return nil, nil, s.getFunctionError(err)
	}
	if err != nil {
		logger.From(ctx).Error("unable to "+op.action+" function", "error", err, "app_id", appID, "function_id", functionID, "method", op.method)
		return nil, nil, s.base.NewError(http.StatusInternalServerError, apiv2base.ErrorInternalError, "Unable to "+op.action+" function")
	}
	fn.AppName = appID
	fn.Function.Slug = publicFunctionID(appID, functionID, fn)
	return toFunction(fn, s.planConcurrencyLimit(ctx, fn)), &apiv2.ResponseMetadata{FetchedAt: timestamppb.Now()}, nil
}

func (s *Service) PauseFunctions(ctx context.Context, req *apiv2.PauseFunctionsRequest) (*apiv2.PauseFunctionsResponse, error) {
	data, metadata, err := s.setFunctionsPaused(ctx, req.AppId, req.FunctionIds, functionPauseOperation{
		action: "pause", title: "Pause", pastAction: "paused",
		method: apiv2.V2_PauseFunctions_FullMethodName,
		apply:  FunctionPauser.PauseFunction,
	})
	if err != nil {
		return nil, err
	}
	return &apiv2.PauseFunctionsResponse{Data: data, Metadata: metadata}, nil
}

func (s *Service) ResumeFunctions(ctx context.Context, req *apiv2.ResumeFunctionsRequest) (*apiv2.ResumeFunctionsResponse, error) {
	data, metadata, err := s.setFunctionsPaused(ctx, req.AppId, req.FunctionIds, functionPauseOperation{
		action: "resume", title: "Resume", pastAction: "resumed",
		method: apiv2.V2_ResumeFunctions_FullMethodName,
		apply:  FunctionPauser.ResumeFunction,
	})
	if err != nil {
		return nil, err
	}
	return &apiv2.ResumeFunctionsResponse{Data: data, Metadata: metadata}, nil
}

type functionPauseOperation struct {
	action, title, pastAction, method string
	apply                             func(FunctionPauser, context.Context, inngest.DeployedFunction) (inngest.DeployedFunction, error)
}

func (s *Service) setFunctionPaused(ctx context.Context, appID, functionID string, op functionPauseOperation) (*apiv2.Function, *apiv2.ResponseMetadata, error) {
	if appID == "" || functionID == "" {
		return nil, nil, s.base.NewError(http.StatusBadRequest, apiv2base.ErrorMissingField, "App ID and function ID are required")
	}
	if result := s.rateLimiter.CheckRateLimit(ctx, op.method); result.Limited {
		return nil, nil, s.base.NewError(http.StatusTooManyRequests, apiv2base.ErrorRateLimited,
			"API rate limit exceeded. The request was rejected and no function was "+op.pastAction+".")
	}
	if s.functions == nil || s.functionPauser == nil {
		return nil, nil, s.base.NewError(http.StatusNotImplemented, apiv2base.ErrorNotImplemented, op.title+" function is not yet implemented")
	}

	appID = decodePathParam(appID)
	functionID = decodePathParam(functionID)
	fn, failure := s.applyFunctionPause(ctx, appID, functionID, op)
	if failure != nil {
		return nil, nil, s.base.NewError(failure.status, failure.code, failure.message)
	}
	return toFunction(fn, s.planConcurrencyLimit(ctx, fn)), &apiv2.ResponseMetadata{FetchedAt: timestamppb.Now()}, nil
}

func (s *Service) setFunctionsPaused(ctx context.Context, appID string, functionIDs []string, op functionPauseOperation) ([]*apiv2.FunctionPauseResult, *apiv2.ResponseMetadata, error) {
	if appID == "" || len(functionIDs) == 0 || slices.Contains(functionIDs, "") {
		return nil, nil, s.base.NewError(http.StatusBadRequest, apiv2base.ErrorMissingField, "App ID and function IDs are required")
	}
	if len(functionIDs) > maxBulkFunctionIDs {
		return nil, nil, s.base.NewError(http.StatusBadRequest, apiv2base.ErrorInvalidFieldFormat, fmt.Sprintf("Function IDs cannot exceed %d", maxBulkFunctionIDs))
	}
	seen := make(map[string]struct{}, len(functionIDs))
	for _, functionID := range functionIDs {
		if len(functionID) > 256 {
			return nil, nil, s.base.NewError(http.StatusBadRequest, apiv2base.ErrorInvalidFieldFormat, "Function IDs cannot exceed 256 bytes")
		}
		if _, ok := seen[functionID]; ok {
			return nil, nil, s.base.NewError(http.StatusBadRequest, apiv2base.ErrorInvalidFieldFormat, "Function IDs must be unique")
		}
		seen[functionID] = struct{}{}
	}
	if result := s.rateLimiter.CheckRateLimit(ctx, op.method); result.Limited {
		return nil, nil, s.base.NewError(http.StatusTooManyRequests, apiv2base.ErrorRateLimited,
			"API rate limit exceeded. The request was rejected and no functions were "+op.pastAction+".")
	}
	if s.functions == nil || s.functionPauser == nil {
		return nil, nil, s.base.NewError(http.StatusNotImplemented, apiv2base.ErrorNotImplemented, op.title+" functions is not yet implemented")
	}

	appID = decodePathParam(appID)
	var planLimit int
	planLimitLoaded := false
	data := make([]*apiv2.FunctionPauseResult, 0, len(functionIDs))
	for _, functionID := range functionIDs {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		fn, failure := s.applyFunctionPause(ctx, appID, functionID, op)
		item := &apiv2.FunctionPauseResult{FunctionId: functionID}
		if failure != nil {
			item.Result = &apiv2.FunctionPauseResult_Error{Error: &apiv2.Error{Code: failure.code, Message: failure.message}}
		} else {
			// limit is account-wide, fetch once
			if !planLimitLoaded {
				planLimit = s.planConcurrencyLimit(ctx, fn)
				planLimitLoaded = true
			}
			item.Result = &apiv2.FunctionPauseResult_Function{Function: toFunction(fn, planLimit)}
		}
		data = append(data, item)
	}
	return data, &apiv2.ResponseMetadata{FetchedAt: timestamppb.Now()}, nil
}

type functionPauseFailure struct {
	status        int
	code, message string
}

func (s *Service) applyFunctionPause(ctx context.Context, appID, functionID string, op functionPauseOperation) (inngest.DeployedFunction, *functionPauseFailure) {
	fn, err := s.functions.GetFunctionByApp(ctx, appID, functionID)
	if err != nil {
		if !errors.Is(err, ErrFunctionNotFound) {
			logger.From(ctx).Error("unable to fetch function", "error", err, "app_id", appID, "function_id", functionID, "method", op.method)
		}
		return inngest.DeployedFunction{}, functionLookupFailure(err)
	}
	if !fn.ArchivedAt.IsZero() && fn.ArchivedAt.Before(time.Now()) {
		return inngest.DeployedFunction{}, functionLookupFailure(ErrFunctionNotFound)
	}
	fn, err = op.apply(s.functionPauser, ctx, fn)
	if errors.Is(err, ErrFunctionNotFound) {
		return inngest.DeployedFunction{}, functionLookupFailure(err)
	}
	if errors.Is(err, ErrFunctionPauseScheduled) {
		return inngest.DeployedFunction{}, &functionPauseFailure{http.StatusConflict, apiv2base.ErrorFunctionPauseScheduled, "A scheduled pause cannot be resumed before it takes effect"}
	}
	if err != nil {
		logger.From(ctx).Error("unable to "+op.action+" function", "error", err, "app_id", appID, "function_id", functionID, "method", op.method)
		return inngest.DeployedFunction{}, &functionPauseFailure{http.StatusInternalServerError, apiv2base.ErrorInternalError, "Unable to " + op.action + " function"}
	}
	fn.AppName = appID
	fn.Function.Slug = publicFunctionID(appID, functionID, fn)
	return fn, nil
}

func (s *Service) GetFunctions(ctx context.Context, req *apiv2.GetFunctionsRequest) (*apiv2.GetFunctionsResponse, error) {
	if req.AppId == "" {
		return nil, s.base.NewError(http.StatusBadRequest, apiv2base.ErrorMissingField, "App ID is required")
	}

	if result := s.rateLimiter.CheckRateLimit(ctx, apiv2.V2_GetFunctions_FullMethodName); result.Limited {
		return nil, s.base.NewError(http.StatusTooManyRequests, apiv2base.ErrorRateLimited,
			"API rate limit exceeded. The request was rejected and no functions were fetched.")
	}

	if s.functions == nil {
		return nil, s.base.NewError(http.StatusNotImplemented, apiv2base.ErrorNotImplemented, "Get functions is not yet implemented")
	}

	cursor, limit, err := functionsPageOpts(req.GetCursor(), req.GetLimit())
	if err != nil {
		return nil, s.base.NewError(http.StatusBadRequest, apiv2base.ErrorInvalidFieldFormat, err.Error())
	}

	appID := decodePathParam(req.AppId)
	result, err := s.functions.GetFunctions(ctx, appID, GetFunctionsOpts{
		Cursor: cursor,
		Limit:  limit,
	})
	if err != nil {
		logger.From(ctx).Error("unable to fetch functions", "error", err)
		return nil, s.base.NewError(http.StatusInternalServerError, apiv2base.ErrorInternalError, "Unable to fetch functions")
	}
	if result == nil {
		result = &GetFunctionsResult{}
	}

	data := make([]*apiv2.Function, 0, len(result.Functions))
	for _, fn := range result.Functions {
		fn.Function.Slug = publicFunctionID(appID, "", fn)
		data = append(data, toFunction(fn, s.planConcurrencyLimit(ctx, fn)))
	}

	return &apiv2.GetFunctionsResponse{
		Data:     data,
		Metadata: &apiv2.ResponseMetadata{FetchedAt: timestamppb.Now()},
		Page:     functionsPage(result.Functions, limit, result.HasMore),
	}, nil
}

// ListFunctions lists functions across every app in the environment.
func (s *Service) ListFunctions(ctx context.Context, req *apiv2.ListFunctionsRequest) (*apiv2.ListFunctionsResponse, error) {
	if result := s.rateLimiter.CheckRateLimit(ctx, apiv2.V2_ListFunctions_FullMethodName); result.Limited {
		return nil, s.base.NewError(http.StatusTooManyRequests, apiv2base.ErrorRateLimited,
			"API rate limit exceeded. The request was rejected and no functions were fetched.")
	}

	if s.functionLister == nil {
		return nil, s.base.NewError(http.StatusNotImplemented, apiv2base.ErrorNotImplemented, "List functions is not yet implemented")
	}

	cursor, limit, err := functionsPageOpts(req.GetCursor(), req.GetLimit())
	if err != nil {
		return nil, s.base.NewError(http.StatusBadRequest, apiv2base.ErrorInvalidFieldFormat, err.Error())
	}

	metadataType := req.GetMetadataType()
	if len(metadataType) > 256 {
		return nil, s.base.NewError(http.StatusBadRequest, apiv2base.ErrorInvalidFieldFormat, "Metadata type must be at most 256 bytes")
	}
	if strings.ContainsFunc(metadataType, unicode.IsControl) {
		return nil, s.base.NewError(http.StatusBadRequest, apiv2base.ErrorInvalidFieldFormat, "Metadata type must not contain control characters")
	}

	result, err := s.functionLister.ListFunctions(ctx, ListFunctionsOpts{
		Cursor:       cursor,
		Limit:        limit,
		MetadataType: metadataType,
		Archived:     req.GetArchived(),
	})
	if err != nil {
		logger.From(ctx).Error("unable to list functions", "error", err)
		return nil, s.base.NewError(http.StatusInternalServerError, apiv2base.ErrorInternalError, "Unable to list functions")
	}
	if result == nil {
		result = &ListFunctionsResult{}
	}

	data := make([]*apiv2.Function, 0, len(result.Functions))
	for _, fn := range result.Functions {
		data = append(data, toFunction(fn, s.planConcurrencyLimit(ctx, fn)))
	}

	return &apiv2.ListFunctionsResponse{
		Data:     data,
		Metadata: &apiv2.ResponseMetadata{FetchedAt: timestamppb.Now()},
		Page:     functionsPage(result.Functions, limit, result.HasMore),
	}, nil
}

func (s *Service) getFunctionError(err error) error {
	failure := functionLookupFailure(err)
	return s.base.NewError(failure.status, failure.code, failure.message)
}

func functionLookupFailure(err error) *functionPauseFailure {
	if errors.Is(err, ErrFunctionNotFound) {
		return &functionPauseFailure{http.StatusNotFound, apiv2base.ErrorNotFound, "Function not found"}
	}
	return &functionPauseFailure{http.StatusInternalServerError, apiv2base.ErrorInternalError, "Unable to fetch function"}
}

func (s *Service) getFunctionResponse(ctx context.Context, fn inngest.DeployedFunction) *apiv2.GetFunctionResponse {
	return &apiv2.GetFunctionResponse{
		Data:     toFunction(fn, s.planConcurrencyLimit(ctx, fn)),
		Metadata: &apiv2.ResponseMetadata{FetchedAt: timestamppb.Now()},
	}
}

func functionsPageOpts(cursor string, requestedLimit int32) (uuid.UUID, int, error) {
	limit := int(requestedLimit)
	if limit == 0 {
		limit = defaultFunctionsLimit
	}
	if limit < 1 {
		return uuid.Nil, 0, fmt.Errorf("Limit must be at least 1")
	}
	if limit > maxFunctionsLimit {
		return uuid.Nil, 0, fmt.Errorf("Limit cannot exceed %d", maxFunctionsLimit)
	}

	parsedCursor := uuid.Nil
	if cursor != "" {
		decodedCursor, err := decodeFunctionsCursor(cursor)
		if err != nil {
			return uuid.Nil, 0, fmt.Errorf("Cursor is invalid")
		}
		parsedCursor = decodedCursor
	}

	return parsedCursor, limit, nil
}

func functionsPage(functions []inngest.DeployedFunction, limit int, hasMore bool) *apiv2.Page {
	page := &apiv2.Page{
		HasMore: hasMore,
		Limit:   int32(limit),
	}
	if hasMore && len(functions) > 0 {
		nextCursor := encodeFunctionsCursor(functions[len(functions)-1].ID)
		page.Cursor = &nextCursor
	}
	return page
}

func encodeFunctionsCursor(functionID uuid.UUID) string {
	return functionID.String()
}

func decodeFunctionsCursor(cursor string) (uuid.UUID, error) {
	return uuid.Parse(cursor)
}

// InvokeFunction invokes a function either synchronously or asynchronously.
func (s *Service) InvokeFunction(ctx context.Context, req *apiv2.InvokeFunctionRequest) (*apiv2.InvokeFunctionResponse, error) {
	if err := validateInvokeRequest(ctx, req); err != nil {
		return nil, err
	}

	// URI-decode path parameters to handle encoded characters (e.g. %2F for slashes)
	req.FunctionId = decodePathParam(req.FunctionId)
	req.AppId = decodePathParam(req.AppId)

	if result := s.rateLimiter.CheckRateLimit(ctx, apiv2.V2_InvokeFunction_FullMethodName); result.Limited {
		return nil, s.base.NewError(http.StatusTooManyRequests, apiv2base.ErrorRateLimited,
			"API rate limit exceeded. The request was rejected and no function was invoked.")
	}

	if s.functions == nil || s.executor == nil || s.eventPublisher == nil {
		return nil, s.base.NewError(http.StatusNotImplemented, apiv2base.ErrorNotImplemented, "Invoke is not yet implemented")
	}

	f, err := s.functions.GetFunctionByApp(ctx, req.AppId, req.FunctionId)
	if err != nil {
		return nil, s.getFunctionError(err)
	}

	var idempotencyHash string
	if req.IdempotencyKey != nil {
		idempotencyHash = util.XXHash(*req.IdempotencyKey)
	}

	// Create an invoke event using the data from the above request.
	// Pass this into an event publisher, and use this event within the schedule request.
	eventID := ulid.MustNew(ulid.Now(), rand.Reader)
	data := req.GetData().AsMap()
	data[consts.InngestEventDataPrefix] = event.InngestMetadata{
		InvokeType:           "api",
		InvokeFnID:           f.ID.String(),
		InvokeIdempotencyKey: idempotencyHash,
	}
	event := event.BaseTrackedEvent{
		ID:          eventID,
		AccountID:   f.AccountID,
		WorkspaceID: f.EnvironmentID,
		Event: event.Event{
			ID:        eventID.String(),
			Name:      consts.FnInvokeName,
			Data:      data,
			Timestamp: time.Now().UnixMilli(),
		},
	}
	if err := s.eventPublisher.Publish(context.WithoutCancel(ctx), event); err != nil {
		return nil, s.base.NewError(http.StatusInternalServerError, apiv2base.ErrorInternalError, "Unable to publish invoke event")
	}

	// Schedule the function directly, instead of waiting for pubsub.  This improves latency
	// in the fast path, and is necessary for us to return the run ID.
	sr := execution.NewScheduleRequest(f)
	sr.FastPath = execution.FastPathOptions{Enabled: true}
	sr.IdempotencyKey = &idempotencyHash
	sr.Events = append(sr.Events, event)
	runID, _, err := s.executor.Schedule(ctx, sr)
	scheduleStatus := executor.ScheduleStatus(err)

	go func() {
		// Record metrics for function invocation
		metrics.RecordCounterMetric(ctx, 1, metrics.CounterOpt{
			PkgName:     "apiv2",
			MetricName:  "function_invoke_total",
			Description: "Total number of function invocation attempts via API",
			Tags: map[string]any{
				"status": scheduleStatus,
			},
		})
	}()

	switch scheduleStatus {
	case "success":
		// XXX: We should eventually allow sync invokes.  If this is a sync invoke, we want
		// to await the run and ensure that it's finished.  We only do this for up to N seconds,
		// then respond with a status code and the run information.
		//
		// In order to enable this, we very much need to consider rate limits and requests
		// to the backing data store (eg. Clickhouse).  Instead of polling this, we probably
		// want a pub/sub system with a polling check every N secondss (ie. 30) so that we
		// don't hammer the DB with hundreds of thousands of these sync invokes concurrently
		// running.
		return &apiv2.InvokeFunctionResponse{
			Data: &apiv2.InvokeFunctionData{
				RunId: runID.String(),
			},
			Metadata: &apiv2.ResponseMetadata{
				FetchedAt: timestamppb.Now(),
			},
		}, nil
	case "rate_limited":
		return nil, s.base.NewError(
			http.StatusUnprocessableEntity,
			apiv2base.ErrorRateLimited,
			"Function execution rate limit exceeded. Please try again later.",
		)
	case "debounced":
		return nil, s.base.NewError(
			http.StatusUnprocessableEntity,
			apiv2base.ErrorFunctionDebounced,
			"Function invocation was debounced.",
		)
	case "skipped":
		msg := "Function invocation was skipped."
		var skipped executor.SkippedError
		if errors.As(err, &skipped) {
			msg = fmt.Sprintf("Function invocation was skipped: %s.", skipped.Reason)
		}
		return nil, s.base.NewError(
			http.StatusUnprocessableEntity,
			apiv2base.ErrorFunctionSkipped,
			msg,
		)
	case "idempotency":
		_ = grpc.SetHeader(ctx, metadata.Pairs("x-http-code", "409"))
		return &apiv2.InvokeFunctionResponse{
			Data: &apiv2.InvokeFunctionData{
				RunId: runID.String(),
			},
			Metadata: &apiv2.ResponseMetadata{
				FetchedAt: timestamppb.Now(),
			},
		}, nil
	}

	// Check for idempotency errors that ScheduleStatus didn't classify.
	// This can happen when sentinel errors lose their identity crossing
	// gRPC boundaries (e.g. the cloud state proxy).
	if isIdempotencyError(err) {
		_ = grpc.SetHeader(ctx, metadata.Pairs("x-http-code", "409"))
		return &apiv2.InvokeFunctionResponse{
			Data: &apiv2.InvokeFunctionData{
				RunId: runID.String(),
			},
			Metadata: &apiv2.ResponseMetadata{
				FetchedAt: timestamppb.Now(),
			},
		}, nil
	}

	logger.From(ctx).Error("error invoking function via api", "error", err)
	return nil, s.base.NewError(http.StatusInternalServerError, apiv2base.ErrorInternalError, "There was an error invoking your function")
}

func decodePathParam(value string) string {
	if decoded, err := url.PathUnescape(value); err == nil {
		return decoded
	}
	return value
}

func publicFunctionID(appID string, requestedFunctionID string, fn inngest.DeployedFunction) string {
	if requestedFunctionID != "" && requestedFunctionID != fn.Slug &&
		(fn.Function.Slug == "" || fn.Function.Slug == fn.Slug) {
		return requestedFunctionID
	}
	return PublicFunctionID(appID, fn.Slug, fn.Function.Slug)
}

// isIdempotencyError checks whether the given error represents an idempotency
// conflict. It first checks via errors.Is for the standard sentinel errors,
// then falls back to string matching for cases where the sentinel identity is
// lost crossing gRPC boundaries (e.g. the cloud state proxy).
func isIdempotencyError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, queue.ErrQueueItemExists) ||
		errors.Is(err, executor.ErrFunctionSkippedIdempotency) ||
		errors.Is(err, state.ErrIdentifierExists) {
		return true
	}
	// Fallback: check the error string for known idempotency error messages
	// that may have been serialized across gRPC boundaries.
	msg := err.Error()
	return strings.Contains(msg, state.ErrIdentifierExists.Error()) ||
		strings.Contains(msg, queue.ErrQueueItemExists.Error()) ||
		strings.Contains(msg, executor.ErrFunctionSkippedIdempotency.Error())
}

func (s *Service) planConcurrencyLimit(ctx context.Context, fn inngest.DeployedFunction) int {
	if s.functionConfig == nil {
		return models.UnknownPlanConcurrencyLimit
	}
	return s.functionConfig.PlanConcurrencyLimit(ctx, fn)
}

func toFunction(fn inngest.DeployedFunction, planConcurrencyLimit int) *apiv2.Function {
	return &apiv2.Function{
		Id:         functionRefID(fn),
		Name:       fn.Function.Name,
		Slug:       functionRefID(fn),
		IsPaused:   !fn.PausedAt.IsZero() && fn.PausedAt.Before(time.Now()),
		IsArchived: !fn.ArchivedAt.IsZero() && fn.ArchivedAt.Before(time.Now()),
		App:        toFunctionApp(fn),
		Triggers:   toFunctionTriggers(fn.Function.Triggers),
		Configuration: toFunctionConfiguration(
			fn.Function,
			planConcurrencyLimit,
		),
		Metadata: toFunctionMetadata(fn.Function.Metadata),
	}
}

// toFunctionMetadata returns nil for empty metadata so the field is omitted.
// Values that cannot be represented as a protobuf Struct are dropped rather
// than failing the whole response.
func toFunctionMetadata(metadata map[string]any) *structpb.Struct {
	if len(metadata) == 0 {
		return nil
	}
	result, err := structpb.NewStruct(metadata)
	if err != nil {
		return nil
	}
	return result
}

func toFunctionApp(fn inngest.DeployedFunction) *apiv2.FunctionApp {
	return &apiv2.FunctionApp{
		Id: appRefID(fn),
	}
}

func toFunctionTriggers(triggers inngest.MultipleTriggers) []*apiv2.FunctionTrigger {
	result := make([]*apiv2.FunctionTrigger, 0, len(triggers))
	for _, trigger := range triggers {
		if trigger.EventTrigger != nil {
			result = append(result, &apiv2.FunctionTrigger{
				Type:  apiv2.FunctionTriggerType_FUNCTION_TRIGGER_TYPE_EVENT,
				Value: trigger.Event,
				If:    trigger.Expression,
			})
		}
		if trigger.CronTrigger != nil {
			result = append(result, &apiv2.FunctionTrigger{
				Type:  apiv2.FunctionTriggerType_FUNCTION_TRIGGER_TYPE_CRON,
				Value: trigger.Cron,
			})
		}
	}
	return result
}

func toFunctionConfiguration(fn inngest.Function, planConcurrencyLimit int) *apiv2.FunctionConfiguration {
	if len(fn.Steps) == 0 {
		fn.Steps = []inngest.Step{{}}
	}

	config := models.ToFunctionConfiguration(&fn, planConcurrencyLimit)
	if config == nil {
		return nil
	}

	return &apiv2.FunctionConfiguration{
		Cancellations: toFunctionCancellationConfigurations(config.Cancellations),
		Retries:       toFunctionRetryConfiguration(config.Retries),
		Priority:      config.Priority,
		EventsBatch:   toFunctionEventsBatchConfiguration(config.EventsBatch),
		Concurrency:   toFunctionConcurrencyConfigurations(config.Concurrency),
		RateLimit:     toFunctionRateLimitConfiguration(config.RateLimit),
		Debounce:      toFunctionDebounceConfiguration(config.Debounce),
		Throttle:      toFunctionThrottleConfiguration(config.Throttle),
		Singleton:     toFunctionSingletonConfiguration(config.Singleton),
	}
}

func toFunctionCancellationConfigurations(configs []*models.CancellationConfiguration) []*apiv2.FunctionCancellationConfiguration {
	result := make([]*apiv2.FunctionCancellationConfiguration, 0, len(configs))
	for _, config := range configs {
		result = append(result, &apiv2.FunctionCancellationConfiguration{
			Event:     config.Event,
			Timeout:   config.Timeout,
			Condition: config.Condition,
		})
	}
	return result
}

func toFunctionRetryConfiguration(config *models.RetryConfiguration) *apiv2.FunctionRetryConfiguration {
	if config == nil {
		return nil
	}
	return &apiv2.FunctionRetryConfiguration{
		Value:     int32(config.Value),
		IsDefault: config.IsDefault,
	}
}

func toFunctionEventsBatchConfiguration(config *models.EventsBatchConfiguration) *apiv2.FunctionEventsBatchConfiguration {
	if config == nil {
		return nil
	}
	return &apiv2.FunctionEventsBatchConfiguration{
		MaxSize: int32(config.MaxSize),
		Timeout: config.Timeout,
		Key:     config.Key,
	}
}

func toFunctionConcurrencyConfigurations(configs []*models.ConcurrencyConfiguration) []*apiv2.FunctionConcurrencyConfiguration {
	result := make([]*apiv2.FunctionConcurrencyConfiguration, 0, len(configs))
	for _, config := range configs {
		item := &apiv2.FunctionConcurrencyConfiguration{
			Scope: toFunctionConcurrencyScope(config.Scope),
			Key:   config.Key,
		}
		if config.Limit != nil {
			item.Limit = &apiv2.FunctionConcurrencyLimitConfiguration{
				Value:       int32(config.Limit.Value),
				IsPlanLimit: config.Limit.IsPlanLimit,
			}
		}
		result = append(result, item)
	}
	return result
}

func toFunctionConcurrencyScope(scope models.ConcurrencyScope) apiv2.FunctionConcurrencyScope {
	switch scope {
	case models.ConcurrencyScopeAccount:
		return apiv2.FunctionConcurrencyScope_FUNCTION_CONCURRENCY_SCOPE_ACCOUNT
	case models.ConcurrencyScopeEnvironment:
		return apiv2.FunctionConcurrencyScope_FUNCTION_CONCURRENCY_SCOPE_ENVIRONMENT
	default:
		return apiv2.FunctionConcurrencyScope_FUNCTION_CONCURRENCY_SCOPE_FUNCTION
	}
}

func toFunctionRateLimitConfiguration(config *models.RateLimitConfiguration) *apiv2.FunctionRateLimitConfiguration {
	if config == nil {
		return nil
	}
	return &apiv2.FunctionRateLimitConfiguration{
		Limit:  int32(config.Limit),
		Period: config.Period,
		Key:    config.Key,
	}
}

func toFunctionDebounceConfiguration(config *models.DebounceConfiguration) *apiv2.FunctionDebounceConfiguration {
	if config == nil {
		return nil
	}
	return &apiv2.FunctionDebounceConfiguration{
		Period: config.Period,
		Key:    config.Key,
	}
}

func toFunctionThrottleConfiguration(config *models.ThrottleConfiguration) *apiv2.FunctionThrottleConfiguration {
	if config == nil {
		return nil
	}
	return &apiv2.FunctionThrottleConfiguration{
		Burst:  int32(config.Burst),
		Key:    config.Key,
		Limit:  int32(config.Limit),
		Period: config.Period,
	}
}

func toFunctionSingletonConfiguration(config *models.SingletonConfiguration) *apiv2.FunctionSingletonConfiguration {
	if config == nil {
		return nil
	}
	return &apiv2.FunctionSingletonConfiguration{
		Mode: toFunctionSingletonMode(config.Mode),
		Key:  config.Key,
	}
}

func toFunctionSingletonMode(mode models.SingletonMode) apiv2.FunctionSingletonMode {
	switch mode {
	case models.SingletonModeCancel:
		return apiv2.FunctionSingletonMode_FUNCTION_SINGLETON_MODE_CANCEL
	default:
		return apiv2.FunctionSingletonMode_FUNCTION_SINGLETON_MODE_SKIP
	}
}
