package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/cors"
	"github.com/inngest/inngest/pkg/config"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/coreapi/apiutil"
	"github.com/inngest/inngest/pkg/event"
	"github.com/inngest/inngest/pkg/eventstream"
	"github.com/inngest/inngest/pkg/headers"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/publicerr"
	"github.com/inngest/inngest/pkg/telemetry/metrics"
	itrace "github.com/inngest/inngest/pkg/telemetry/trace"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/errgroup"
)

// Constants set here are leveraged by start, dev, and, healthcheck commands
const (
	DefaultAPIPort = 8288
	HealthPath     = "/health"
)

type EventHandler func(context.Context, *event.Event, *event.SeededID) (string, error)

type Options struct {
	Config config.Config

	EventHandler EventHandler
	Logger       logger.Logger

	// LocalEventKeys are the keys used to send events to the local event API
	// from an app. If this is set, only keys that match one of these values
	// will be accepted.
	LocalEventKeys []string

	// RequireKeys defines whether event and signing keys are required for the
	// server to function. If this is true and signing keys are not defined,
	// the server will still boot but core actions such as syncing, runs, and
	// ingesting events will not work.
	RequireKeys bool

	// Middleware runs for every request, on every mount.  CORS preflight
	// requests do not reach it.
	Middleware []func(http.Handler) http.Handler
}

func NewAPI(o Options) (chi.Router, error) {
	logger := o.Logger.With("caller", "api")

	api := &API{
		Router:         chi.NewMux(),
		config:         o.Config,
		handler:        o.EventHandler,
		log:            logger,
		server:         &atomic.Pointer[http.Server]{},
		localEventKeys: o.LocalEventKeys,
		requireKeys:    o.RequireKeys,
	}

	cors := cors.New(cors.Options{
		AllowOriginFunc:  func(r *http.Request, origin string) bool { return true },
		AllowedMethods:   []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"},
		AllowedHeaders:   []string{"*"},
		ExposedHeaders:   []string{"Link", "Mcp-Session-Id"},
		AllowCredentials: false,
		MaxAge:           60 * 60, // 1 hour
	})
	api.Use(cors.Handler)
	api.Use(headers.StaticHeadersMiddleware(o.Config.GetServerKind()))
	// chi panics when middleware is added after a route.
	api.Use(o.Middleware...)

	api.Get(HealthPath, api.HealthCheck)
	api.Post("/e/{key}", api.ReceiveEvent)
	api.Post("/invoke/{slug}", api.Invoke)

	return api, nil
}

type API struct {
	chi.Router

	config config.Config

	handler EventHandler
	log     logger.Logger

	server *atomic.Pointer[http.Server]

	// localEventKeys are the keys used to send events to the local event API
	// from an app. If this is set, only keys that match one of these values
	// will be accepted.
	localEventKeys []string

	// requireKeys defines whether event and signing keys are required for the
	// server to function. If this is true and signing keys are not defined,
	// the server will still boot but core actions such as syncing, runs, and
	// ingesting events will not work.
	requireKeys bool
}

func (a *API) AddRoutes() {
}

func (a *API) Start(ctx context.Context) error {
	if a.server == nil {
		a.server = &atomic.Pointer[http.Server]{}
	}
	srv := &http.Server{
		Addr:        fmt.Sprintf("%s:%d", a.config.EventAPI.Addr, a.config.EventAPI.Port),
		Handler:     a.Router,
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	a.server.Store(srv)

	a.log.Info("starting server", "addr", srv.Addr)

	lerrChan := make(chan error, 1)
	go func() {
		lerrChan <- srv.ListenAndServe()
	}()

	select {
	case <-ctx.Done():
		a.log.Info("shutting down server")
		return srv.Shutdown(ctx)
	case err := <-lerrChan:
		return err
	}
}

func (a *API) Stop(ctx context.Context) error {
	if a.server == nil {
		return nil
	}
	srv := a.server.Load()
	if srv == nil {
		return nil
	}

	if err := srv.Shutdown(ctx); err != nil {
		a.log.Warn("graceful server shutdown timed out, forcing close", "error", err)
		return srv.Close()
	}
	return nil
}

func (a API) HealthCheck(w http.ResponseWriter, r *http.Request) {
	a.log.Trace("healthcheck")
	w.Header().Add("Content-Type", "application/json")
	a.writeResponse(w, apiResponse{
		StatusCode: http.StatusOK,
		Message:    "OK",
	})
}

func (a API) ReceiveEvent(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	// If self hosting and keys are not defined, error.
	if a.requireKeys && len(a.localEventKeys) == 0 {
		a.log.Error("rejecting event; event keys are required to process events securely")
		w.Header().Add("Content-Type", "application/json")
		a.writeResponse(w, apiResponse{
			StatusCode: http.StatusServiceUnavailable,
			Error:      "Event keys are required to process events securely",
		})
		return
	}

	key := chi.URLParam(r, "key")
	if key == "" {
		a.log.Error("rejecting event; event key is required")
		w.Header().Add("Content-Type", "application/json")
		a.writeResponse(w, apiResponse{
			StatusCode: http.StatusUnauthorized,
			Error:      "Event key is required",
		})

		return
	}

	if len(a.localEventKeys) > 0 {
		var found bool
		for _, k := range a.localEventKeys {
			if k == key {
				found = true
				break
			}
		}

		if !found {
			a.log.Error("rejecting event; event key not recognized")
			w.Header().Add("Content-Type", "application/json")
			a.writeResponse(w, apiResponse{
				StatusCode: http.StatusUnauthorized,
				Error:      "Event key not found",
			})
			return
		}
	}

	reqCtx := r.Context()
	ctx, cancel := context.WithCancel(reqCtx)
	defer cancel()

	// Create a new trace that may have a link to a previous one
	ctx = itrace.UserTracer().Propagator().Extract(ctx, propagation.HeaderCarrier(r.Header))

	// Create a new channel which receives a stream of events from the incoming HTTP request
	stream := make(chan eventstream.StreamItem)
	eg, ctx := errgroup.WithContext(ctx)
	eg.Go(func() error {
		return eventstream.ParseStream(
			ctx,
			r.Body,
			stream,
			consts.AbsoluteMaxEventSize,
			r.Header.Get("Content-Type"),
		)
	})

	// Handle every event even if some fail, matching Cloud. ids has one entry
	// per event in the order they were sent, with "" for each event that
	// failed, and the response reports the first failure.
	var (
		max      int
		ids      = make([]string, consts.MaxEvents)
		status   = http.StatusOK
		firstErr error
	)
	eg.Go(func() error {
		index := 0
		for s := range stream {
			index++
			if max < s.N {
				max = s.N
			}

			evt := event.Event{}
			if err := json.Unmarshal(s.Item, &evt); err != nil {
				return err
			}

			id, code, err := a.receiveOne(ctx, r, &evt, index)
			if err != nil {
				if firstErr == nil {
					status, firstErr = code, err
				}
				continue
			}
			ids[s.N] = id
		}
		return nil
	})

	// A body that fails to parse stops the batch, since the events after it
	// can't be read. ParseStream also returns nil when the request context is
	// canceled mid-batch (e.g. during graceful shutdown), so never report HTTP
	// 200 if the request context was canceled before the batch finished.
	if err := eg.Wait(); err != nil && firstErr == nil {
		status, firstErr = http.StatusBadRequest, err
	} else if firstErr == nil && reqCtx.Err() != nil {
		status, firstErr = http.StatusServiceUnavailable, reqCtx.Err()
	}

	if max+1 > len(ids) {
		max = len(ids) - 1
	}

	resp := apiutil.EventAPIResponse{
		IDs:    ids[0 : max+1],
		Status: status,
	}
	if firstErr != nil {
		resp.Error = firstErr.Error()
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(resp)
}

// receiveOne normalizes and handles a single event from an ingest batch,
// returning its internal ID or the status code to report if it fails.
func (a API) receiveOne(ctx context.Context, r *http.Request, evt *event.Event, index int) (string, int, error) {
	ts := time.Now()
	sessionsMetrics, err := event.NormalizeInbound(ctx, evt, ts)
	if err != nil {
		if errors.Is(err, event.ErrInternalEventName) {
			return "", http.StatusBadRequest, err
		}
		return "", http.StatusNotAcceptable, err
	}
	metrics.IncrEventSessionsResolvedCounter(
		ctx,
		"ingest",
		sessionsMetrics.Manual,
		sessionsMetrics.Propagated,
		sessionsMetrics.Nulling,
		metrics.CounterOpt{PkgName: metricsPkgName},
	)

	ctx, span := itrace.UserTracer().Provider().
		Tracer(consts.OtelScopeEvent).
		Start(ctx, consts.OtelSpanEvent,
			trace.WithTimestamp(ts),
			trace.WithNewRoot(),
			trace.WithLinks(trace.LinkFromContext(ctx)),
		)
	defer span.End()

	seed := event.SeededIDFromString(
		r.Header.Get(headers.HeaderEventIDSeed),
		index,
	)
	id, err := a.handler(ctx, evt, seed)
	if err != nil {
		a.log.Error("error handling event", "error", err, "event", evt.Name)
		return "", http.StatusInternalServerError, err
	}
	return id, 0, nil
}

// Invoke creates an event to invoke a specific function.
func (a API) Invoke(w http.ResponseWriter, r *http.Request) {
	// XXX: In OSS self hosting, check signing keys here.

	// Get the function slug from the route parameter.   This is the function
	// we'll invoke.  Any request is passed as the event data to the function.
	slug := chi.URLParam(r, "slug")
	if slug == "" {
		_ = publicerr.WriteHTTP(w, publicerr.Errorf(400, "Function slug is required"))
		return
	}
	slug, err := url.QueryUnescape(slug)
	if err != nil {
		_ = publicerr.WriteHTTP(w, publicerr.Wrap(err, 400, "Unable to decode function slug"))
		return
	}

	rawEvt := event.Event{}
	if err := json.NewDecoder(r.Body).Decode(&rawEvt); err != nil {
		_ = publicerr.WriteHTTP(w, publicerr.Wrap(err, 400, "Unable to read post data request"))
		return
	}

	newInvOpts := event.NewInvocationEventOpts{
		Event: rawEvt,
		FnID:  slug,
	}
	evt := event.NewInvocationEvent(newInvOpts)

	// Merge the two session layers before the event is handled. The merge
	// reports the pre-merge state of both layers for adoption metrics.
	sessionsMetrics := evt.Event.Meta.ResolveSessions()
	metrics.IncrEventSessionsResolvedCounter(
		r.Context(),
		"invoke_http",
		sessionsMetrics.Manual,
		sessionsMetrics.Propagated,
		sessionsMetrics.Nulling,
		metrics.CounterOpt{PkgName: metricsPkgName},
	)

	// Validate after the merge
	if err := evt.Event.Validate(r.Context()); err != nil {
		_ = publicerr.WriteHTTP(w, publicerr.Wrap(err, 400, "Invalid invocation event"))
		return
	}

	seed := event.SeededIDFromString(
		r.Header.Get(headers.HeaderEventIDSeed),
		0,
	)
	evtID, err := a.handler(r.Context(), &evt.Event, seed)
	if err != nil {
		_ = publicerr.WriteHTTP(w, publicerr.Wrapf(err, 500, "Unable to create invocation event: %s", err))
		return
	}

	// TODO: If await is true as a query parameter, await the data from the function.
	_ = json.NewEncoder(w).Encode(apiutil.InvokeAPIResponse{
		ID:     evtID,
		Status: 200,
	})
}
