package apiv2

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/inngest/inngest/pkg/api/v2/apiv2base"
	chdashboards "github.com/inngest/inngest/pkg/clickhouse/dashboards"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/duckdb/dashboards"
	apiv2 "github.com/inngest/inngest/proto/gen/api/v2"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	defaultSessionKeysLimit = 20
	maxSessionKeysLimit     = 100
	defaultSessionsLimit    = 20
	maxSessionsLimit        = 100
	defaultSessionRunsLimit = 20
	maxSessionRunsLimit     = 100
)

// ListSessionKeys backs GET /v2/sessions, calling directly into
// pkg/duckdb/dashboards' query-key registry against s.duckDB -- the same
// dual-write connection QueryInsights runs against (endpoints_insights.go),
// gated the same way: a nil s.duckDB means Sessions requires --duckdb dual-
// write to be enabled, not that the environment genuinely has none.
func (s *Service) ListSessionKeys(ctx context.Context, req *apiv2.ListSessionKeysRequest) (*apiv2.ListSessionKeysResponse, error) {
	if result := s.rateLimiter.CheckRateLimit(ctx, apiv2.V2_ListSessionKeys_FullMethodName); result.Limited {
		return nil, s.base.NewError(http.StatusTooManyRequests, apiv2base.ErrorRateLimited,
			"API rate limit exceeded. The request was rejected and no session keys were fetched.")
	}
	if s.duckDB == nil && s.clickHouse == nil {
		return nil, s.base.NewError(http.StatusNotImplemented, apiv2base.ErrorNotImplemented, "Sessions requires dual-write (--clickhouse or --duckdb) to be enabled")
	}

	limit, err := boundedLimit(req.Limit, defaultSessionKeysLimit, maxSessionKeysLimit)
	if err != nil {
		return nil, s.base.NewError(http.StatusBadRequest, apiv2base.ErrorInvalidFieldFormat, err.Error())
	}

	if s.clickHouse != nil {
		result, err := chdashboards.ListSessionKeys(ctx, s.clickHouse.Read, consts.DevServerAccountID, consts.DevServerEnvID, chdashboards.SessionKeysOpts{
			Search: req.GetSearch(),
			Cursor: req.GetCursor(),
			Limit:  limit,
		})
		if err != nil {
			return nil, s.sessionsError(err, "Unable to fetch session keys")
		}

		data := make([]*apiv2.SessionKey, len(result.Keys))
		for i, key := range result.Keys {
			data[i] = &apiv2.SessionKey{
				Id:        key.Key,
				CreatedAt: timestamppb.New(key.CreatedAt),
			}
		}

		var nextCursor string
		if len(result.Keys) > 0 {
			nextCursor = result.Keys[len(result.Keys)-1].Cursor
		}

		return &apiv2.ListSessionKeysResponse{
			Data:     data,
			Metadata: &apiv2.ResponseMetadata{FetchedAt: timestamppb.Now()},
			Page:     sessionsPage(limit, result.HasMore, nextCursor),
		}, nil
	}

	result, err := dashboards.ListSessionKeys(ctx, s.duckDB, consts.DevServerAccountID, consts.DevServerEnvID, dashboards.SessionKeysOpts{
		Search: req.GetSearch(),
		Cursor: req.GetCursor(),
		Limit:  limit,
	})
	if err != nil {
		return nil, s.sessionsError(err, "Unable to fetch session keys")
	}

	data := make([]*apiv2.SessionKey, len(result.Keys))
	for i, key := range result.Keys {
		data[i] = &apiv2.SessionKey{
			Id:        key.Key,
			CreatedAt: timestamppb.New(key.CreatedAt),
		}
	}

	var nextCursor string
	if len(result.Keys) > 0 {
		nextCursor = result.Keys[len(result.Keys)-1].Cursor
	}

	return &apiv2.ListSessionKeysResponse{
		Data:     data,
		Metadata: &apiv2.ResponseMetadata{FetchedAt: timestamppb.Now()},
		Page:     sessionsPage(limit, result.HasMore, nextCursor),
	}, nil
}

// ListSessions backs GET /v2/sessions/{sessionKey}.
func (s *Service) ListSessions(ctx context.Context, req *apiv2.ListSessionsRequest) (*apiv2.ListSessionsResponse, error) {
	if req.SessionKey == "" {
		return nil, s.base.NewError(http.StatusBadRequest, apiv2base.ErrorMissingField, "Session key is required")
	}
	if result := s.rateLimiter.CheckRateLimit(ctx, apiv2.V2_ListSessions_FullMethodName); result.Limited {
		return nil, s.base.NewError(http.StatusTooManyRequests, apiv2base.ErrorRateLimited,
			"API rate limit exceeded. The request was rejected and no sessions were fetched.")
	}
	if s.duckDB == nil && s.clickHouse == nil {
		return nil, s.base.NewError(http.StatusNotImplemented, apiv2base.ErrorNotImplemented, "Sessions requires dual-write (--clickhouse or --duckdb) to be enabled")
	}

	limit, err := boundedLimit(req.Limit, defaultSessionsLimit, maxSessionsLimit)
	if err != nil {
		return nil, s.base.NewError(http.StatusBadRequest, apiv2base.ErrorInvalidFieldFormat, err.Error())
	}
	from, err := optionalTimestamp(req.From, "from")
	if err != nil {
		return nil, s.base.NewError(http.StatusBadRequest, apiv2base.ErrorInvalidFieldFormat, err.Error())
	}
	until, err := optionalTimestamp(req.Until, "until")
	if err != nil {
		return nil, s.base.NewError(http.StatusBadRequest, apiv2base.ErrorInvalidFieldFormat, err.Error())
	}

	if s.clickHouse != nil {
		opts := chdashboards.SessionsOpts{
			Key:      req.SessionKey,
			IDSearch: req.GetSearch(),
			Cursor:   req.GetCursor(),
			Limit:    limit,
		}
		if from != nil {
			opts.From = *from
		}
		if until != nil {
			opts.Until = *until
		}

		result, err := chdashboards.ListSessions(ctx, s.clickHouse.Read, consts.DevServerAccountID, consts.DevServerEnvID, opts)
		if err != nil {
			return nil, s.sessionsError(err, "Unable to fetch sessions")
		}

		data := make([]*apiv2.SessionGroup, len(result.Sessions))
		for i, group := range result.Sessions {
			data[i] = toAPICHSessionGroup(group)
		}

		var nextCursor string
		if len(result.Sessions) > 0 {
			nextCursor = result.Sessions[len(result.Sessions)-1].Cursor
		}

		return &apiv2.ListSessionsResponse{
			Data:     data,
			Metadata: &apiv2.ResponseMetadata{FetchedAt: timestamppb.Now()},
			Page:     sessionsPage(limit, result.HasMore, nextCursor),
		}, nil
	}

	opts := dashboards.SessionsOpts{
		Key:      req.SessionKey,
		IDSearch: req.GetSearch(),
		Cursor:   req.GetCursor(),
		Limit:    limit,
	}
	if from != nil {
		opts.From = *from
	}
	if until != nil {
		opts.Until = *until
	}

	result, err := dashboards.ListSessions(ctx, s.duckDB, consts.DevServerAccountID, consts.DevServerEnvID, opts)
	if err != nil {
		return nil, s.sessionsError(err, "Unable to fetch sessions")
	}

	data := make([]*apiv2.SessionGroup, len(result.Sessions))
	for i, group := range result.Sessions {
		data[i] = toAPISessionGroup(group)
	}

	var nextCursor string
	if len(result.Sessions) > 0 {
		nextCursor = result.Sessions[len(result.Sessions)-1].Cursor
	}

	return &apiv2.ListSessionsResponse{
		Data:     data,
		Metadata: &apiv2.ResponseMetadata{FetchedAt: timestamppb.Now()},
		Page:     sessionsPage(limit, result.HasMore, nextCursor),
	}, nil
}

// ListSessionRuns backs GET /v2/sessions/{sessionKey}/{sessionId}/runs.
func (s *Service) ListSessionRuns(ctx context.Context, req *apiv2.ListSessionRunsRequest) (*apiv2.ListSessionRunsResponse, error) {
	if req.SessionKey == "" || req.SessionId == "" {
		return nil, s.base.NewError(http.StatusBadRequest, apiv2base.ErrorMissingField, "Session key and session ID are required")
	}
	if result := s.rateLimiter.CheckRateLimit(ctx, apiv2.V2_ListSessionRuns_FullMethodName); result.Limited {
		return nil, s.base.NewError(http.StatusTooManyRequests, apiv2base.ErrorRateLimited,
			"API rate limit exceeded. The request was rejected and no session runs were fetched.")
	}
	if s.duckDB == nil && s.clickHouse == nil {
		return nil, s.base.NewError(http.StatusNotImplemented, apiv2base.ErrorNotImplemented, "Sessions requires dual-write (--clickhouse or --duckdb) to be enabled")
	}

	limit, err := boundedLimit(req.Limit, defaultSessionRunsLimit, maxSessionRunsLimit)
	if err != nil {
		return nil, s.base.NewError(http.StatusBadRequest, apiv2base.ErrorInvalidFieldFormat, err.Error())
	}
	from, err := optionalTimestamp(req.From, "from")
	if err != nil {
		return nil, s.base.NewError(http.StatusBadRequest, apiv2base.ErrorInvalidFieldFormat, err.Error())
	}
	until, err := optionalTimestamp(req.Until, "until")
	if err != nil {
		return nil, s.base.NewError(http.StatusBadRequest, apiv2base.ErrorInvalidFieldFormat, err.Error())
	}

	if s.clickHouse != nil {
		opts := chdashboards.SessionRunsOpts{
			Key:    req.SessionKey,
			ID:     req.SessionId,
			Cursor: req.GetCursor(),
			Limit:  limit,
		}
		if from != nil {
			opts.From = *from
		}
		if until != nil {
			opts.Until = *until
		}

		result, err := chdashboards.ListSessionRuns(ctx, s.clickHouse.Read, consts.DevServerAccountID, consts.DevServerEnvID, opts)
		if err != nil {
			return nil, s.sessionsError(err, "Unable to fetch session runs")
		}

		data := make([]*apiv2.SessionRun, len(result.Runs))
		for i, run := range result.Runs {
			data[i] = toAPICHSessionRun(run)
		}

		var nextCursor string
		if len(result.Runs) > 0 {
			nextCursor = result.Runs[len(result.Runs)-1].Cursor
		}

		return &apiv2.ListSessionRunsResponse{
			Data:     data,
			Metadata: &apiv2.ResponseMetadata{FetchedAt: timestamppb.Now()},
			Page:     sessionsPage(limit, result.HasMore, nextCursor),
		}, nil
	}

	opts := dashboards.SessionRunsOpts{
		Key:    req.SessionKey,
		ID:     req.SessionId,
		Cursor: req.GetCursor(),
		Limit:  limit,
	}
	if from != nil {
		opts.From = *from
	}
	if until != nil {
		opts.Until = *until
	}

	result, err := dashboards.ListSessionRuns(ctx, s.duckDB, consts.DevServerAccountID, consts.DevServerEnvID, opts)
	if err != nil {
		return nil, s.sessionsError(err, "Unable to fetch session runs")
	}

	data := make([]*apiv2.SessionRun, len(result.Runs))
	for i, run := range result.Runs {
		data[i] = toAPISessionRun(run)
	}

	var nextCursor string
	if len(result.Runs) > 0 {
		nextCursor = result.Runs[len(result.Runs)-1].Cursor
	}

	return &apiv2.ListSessionRunsResponse{
		Data:     data,
		Metadata: &apiv2.ResponseMetadata{FetchedAt: timestamppb.Now()},
		Page:     sessionsPage(limit, result.HasMore, nextCursor),
	}, nil
}

// sessionsError maps a dashboards error (DuckDB or ClickHouse) to its API
// error: a caller error (*InvalidArgumentError -- bad cursor, inverted time
// range, ...) is a 400 w/ its own message, anything else a 500 w/ internalMsg.
func (s *Service) sessionsError(err error, internalMsg string) error {
	if iae, ok := errors.AsType[*dashboards.InvalidArgumentError](err); ok {
		return s.invalidSessionsArgError(iae.Message)
	}
	if iae, ok := errors.AsType[*chdashboards.InvalidArgumentError](err); ok {
		return s.invalidSessionsArgError(iae.Message)
	}
	return s.base.NewError(http.StatusInternalServerError, apiv2base.ErrorInternalError, internalMsg)
}

func (s *Service) invalidSessionsArgError(msg string) error {
	if msg != "" {
		msg = strings.ToUpper(msg[:1]) + msg[1:]
	}
	return s.base.NewError(http.StatusBadRequest, apiv2base.ErrorInvalidRequest, msg)
}

// boundedLimit mirrors parseRunsPageOpts' limit handling (endpoints_runs.go):
// 0/unset falls back to defaultLimit, anything above maxLimit errors rather
// than silently clamping.
func boundedLimit(requested *int32, defaultLimit, maxLimit int) (int, error) {
	limit := defaultLimit
	if requested != nil {
		limit = int(*requested)
	}
	if limit < 1 {
		return 0, fmt.Errorf("Limit must be at least 1")
	}
	if limit > maxLimit {
		return 0, fmt.Errorf("Limit cannot exceed %d", maxLimit)
	}
	return limit, nil
}

func sessionsPage(limit int, hasMore bool, nextCursor string) *apiv2.Page {
	page := &apiv2.Page{
		HasMore: hasMore,
		Limit:   int32(limit),
	}
	if hasMore && nextCursor != "" {
		page.Cursor = &nextCursor
	}
	return page
}

// toAPIFunctionRef builds IDs the same way /v2/runs does (functionRefID and
// appRefID in endpoints_runs.go): the function ID w/o its app prefix, the
// full slug in Slug, and the app's name (its UUID if it has none). Runs only
// carry the stored slug, so there's no configured slug to prefer here.
func toAPIFunctionRef(fn dashboards.FunctionRef) *apiv2.FunctionRef {
	appID := fn.AppName
	if appID == "" {
		appID = fn.AppID.String()
	}
	ref := &apiv2.FunctionRef{
		Id:  PublicFunctionID(fn.AppName, fn.Slug, ""),
		App: &apiv2.AppRef{Id: appID},
	}
	if fn.Slug != "" {
		ref.Slug = new(fn.Slug)
	}
	return ref
}

func toAPISessionGroup(group dashboards.SessionGroup) *apiv2.SessionGroup {
	functions := make([]*apiv2.FunctionRef, len(group.Functions))
	for i, fn := range group.Functions {
		functions[i] = toAPIFunctionRef(fn)
	}
	return &apiv2.SessionGroup{
		Id:             group.ID,
		RunCount:       int32(group.RunCount),
		FailedRunCount: int32(group.FailedRunCount),
		FailureRate:    group.FailureRate(),
		LastActiveAt:   timestamppb.New(group.LastActiveAt),
		Functions:      functions,
	}
}

func toAPISessionRun(run dashboards.SessionRun) *apiv2.SessionRun {
	result := &apiv2.SessionRun{
		Id:       run.RunID,
		Function: toAPIFunctionRef(run.Function),
		Status:   toFunctionRunStatus(run.Status, false),
		QueuedAt: timestamppb.New(run.QueuedAt),
	}
	if run.EventName != "" {
		eventName := run.EventName
		result.EventName = &eventName
	}
	if !run.StartedAt.IsZero() {
		result.StartedAt = timestamppb.New(run.StartedAt)
	}
	if !run.EndedAt.IsZero() {
		result.EndedAt = timestamppb.New(run.EndedAt)
	}
	return result
}

func toAPICHFunctionRef(fn chdashboards.FunctionRef) *apiv2.FunctionRef {
	appID := fn.AppName
	if appID == "" {
		appID = fn.AppID.String()
	}
	ref := &apiv2.FunctionRef{
		Id:  PublicFunctionID(fn.AppName, fn.Slug, ""),
		App: &apiv2.AppRef{Id: appID},
	}
	if fn.Slug != "" {
		ref.Slug = new(fn.Slug)
	}
	return ref
}

func toAPICHSessionGroup(group chdashboards.SessionGroup) *apiv2.SessionGroup {
	functions := make([]*apiv2.FunctionRef, len(group.Functions))
	for i, fn := range group.Functions {
		functions[i] = toAPICHFunctionRef(fn)
	}
	return &apiv2.SessionGroup{
		Id:             group.ID,
		RunCount:       int32(group.RunCount),
		FailedRunCount: int32(group.FailedRunCount),
		FailureRate:    group.FailureRate(),
		LastActiveAt:   timestamppb.New(group.LastActiveAt),
		Functions:      functions,
	}
}

func toAPICHSessionRun(run chdashboards.SessionRun) *apiv2.SessionRun {
	result := &apiv2.SessionRun{
		Id:       run.RunID,
		Function: toAPICHFunctionRef(run.Function),
		Status:   toFunctionRunStatus(run.Status, false),
		QueuedAt: timestamppb.New(run.QueuedAt),
	}
	if run.EventName != "" {
		eventName := run.EventName
		result.EventName = &eventName
	}
	if !run.StartedAt.IsZero() {
		result.StartedAt = timestamppb.New(run.StartedAt)
	}
	if !run.EndedAt.IsZero() {
		result.EndedAt = timestamppb.New(run.EndedAt)
	}
	return result
}
