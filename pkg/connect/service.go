package connect

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	mathRand "math/rand"
	"net"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	connectConfig "github.com/inngest/inngest/pkg/config/connect"
	"github.com/inngest/inngest/pkg/connect/auth"
	"github.com/inngest/inngest/pkg/connect/grpc"
	"github.com/inngest/inngest/pkg/connect/state"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/telemetry/metrics"
	pb "github.com/inngest/inngest/proto/gen/connect/v1"
	"github.com/oklog/ulid/v2"
	"golang.org/x/sync/errgroup"
	grpcLib "google.golang.org/grpc"
)

const (
	GatewayInstrumentInterval = 20 * time.Second
	GatewayGCInterval         = 30 * time.Minute

	// DefaultGatewayPort is the default HTTP port the connect gateway binds to.
	DefaultGatewayPort = 8289

	// ReadyPath is the URL path of the gateway's readiness endpoint. Exported
	// so callers (notably cmd/doctor/healthcheck) can probe the same path the
	// gateway registers without the two drifting apart.
	ReadyPath = "/ready"
)

// WorkerStatusIntervalFunc returns the status reporting interval for a given
// account and environment. Returning 0 disables status reporting.
type WorkerStatusIntervalFunc func(ctx context.Context, accountID uuid.UUID, envID uuid.UUID) time.Duration

type gatewayOpt func(*connectGatewaySvc)

type connectionCounter struct {
	count  uint64
	waiter sync.WaitGroup
}

func (c *connectionCounter) Add() {
	c.waiter.Add(1)
	atomic.AddUint64(&c.count, 1)
}

func (c *connectionCounter) Done() {
	atomic.AddUint64(&c.count, ^uint64(0))
	c.waiter.Done()
}

func (c *connectionCounter) Count() uint64 {
	return atomic.LoadUint64(&c.count)
}

func (c *connectionCounter) Wait() {
	c.waiter.Wait()
}

var gatewayServerShutdownTimeout = 5 * time.Second

type ConnectEntitlementRetriever interface {
	AppsPerConnection(ctx context.Context, accountId uuid.UUID) (int, error)
}

type connectGatewaySvc struct {
	pb.ConnectGatewayServer

	gatewayPublicPort int
	grpcConfig        connectConfig.ConnectGRPCConfig

	gatewayRoutes  chi.Router
	maintenanceApi chi.Router

	grpcServer    *grpcLib.Server
	wsConnections sync.Map

	// gatewayId is a unique identifier, generated each time the service is started.
	// This should be used to uniquely identify the gateway instance when sending messages and routing requests.
	gatewayId ulid.ULID
	dev       bool

	logger logger.Logger

	runCtx context.Context

	auther       auth.Handler
	stateManager state.StateManager
	apiBaseUrl   string

	consecutiveWorkerHeartbeatMissesBeforeConnectionClose int
	workerHeartbeatInterval                               time.Duration
	workerRequestExtendLeaseInterval                      time.Duration
	workerRequestLeaseDuration                            time.Duration
	workerStatusInterval                                  WorkerStatusIntervalFunc
	drainAckTimeout                                       time.Duration

	hostname  string
	ipAddress net.IP

	// groupName specifies the name of the deployment group in case this gateway is one of many replicas.
	groupName string

	lifecycles []ConnectGatewayLifecycleListener

	isDraining      atomic.Bool
	connectionCount connectionCounter
	drainListener   *drainListener
	stateUpdateLock sync.Mutex
	gatewayStatus   state.GatewayStatus
	gatewayStatusOK bool

	grpcClientManager *grpc.GRPCClientManager[pb.ConnectExecutorClient]
}

func (c *connectGatewaySvc) MaintenanceAPI() http.Handler {
	return c.maintenanceApi
}

func (c *connectGatewaySvc) IsDraining() bool {
	return c.isDraining.Load()
}

func (c *connectGatewaySvc) IsDrained() bool {
	return c.connectionCount.Count() == 0
}

type drainListener struct {
	subscribers map[ulid.ULID]func()
	lock        sync.Mutex
}

func newDrainListener() *drainListener {
	return &drainListener{
		subscribers: make(map[ulid.ULID]func()),
	}
}

func WithGatewayAuthHandler(auth auth.Handler) gatewayOpt {
	return func(c *connectGatewaySvc) {
		c.auther = auth
	}
}

func WithConnectionStateManager(m state.StateManager) gatewayOpt {
	return func(c *connectGatewaySvc) {
		c.stateManager = m
	}
}

func WithLifeCycles(lifecycles []ConnectGatewayLifecycleListener) gatewayOpt {
	return func(svc *connectGatewaySvc) {
		svc.lifecycles = lifecycles
	}
}

func WithDev() gatewayOpt {
	return func(svc *connectGatewaySvc) {
		svc.dev = true
	}
}

func WithStartAsDraining(isDraining bool) gatewayOpt {
	return func(svc *connectGatewaySvc) {
		svc.isDraining.Store(isDraining)
	}
}

func WithGatewayPublicPort(port int) gatewayOpt {
	return func(svc *connectGatewaySvc) {
		svc.gatewayPublicPort = port
	}
}

func WithGRPCConfig(config connectConfig.ConnectGRPCConfig) gatewayOpt {
	return func(svc *connectGatewaySvc) {
		svc.grpcConfig = config
	}
}

func WithApiBaseUrl(url string) gatewayOpt {
	return func(svc *connectGatewaySvc) {
		svc.apiBaseUrl = url
	}
}

func WithGroupName(groupName string) gatewayOpt {
	return func(svc *connectGatewaySvc) {
		svc.groupName = groupName
	}
}

func WithWorkerHeartbeatInterval(interval time.Duration) gatewayOpt {
	return func(svc *connectGatewaySvc) {
		svc.workerHeartbeatInterval = interval
	}
}

func WithWorkerExtendLeaseInterval(interval time.Duration) gatewayOpt {
	return func(svc *connectGatewaySvc) {
		svc.workerRequestExtendLeaseInterval = interval
	}
}

func WithWorkerRequestLeaseDuration(duration time.Duration) gatewayOpt {
	return func(svc *connectGatewaySvc) {
		svc.workerRequestLeaseDuration = duration
	}
}

func WithWorkerStatusInterval(fn WorkerStatusIntervalFunc) gatewayOpt {
	return func(svc *connectGatewaySvc) {
		svc.workerStatusInterval = fn
	}
}

func WithConsecutiveWorkerHeartbeatMissesBeforeConnectionClose(misses int) gatewayOpt {
	return func(svc *connectGatewaySvc) {
		svc.consecutiveWorkerHeartbeatMissesBeforeConnectionClose = misses
	}
}

func WithDrainAckTimeout(d time.Duration) gatewayOpt {
	return func(svc *connectGatewaySvc) {
		svc.drainAckTimeout = d
	}
}

func NewConnectGatewayService(opts ...gatewayOpt) *connectGatewaySvc {
	gateway := &connectGatewaySvc{
		gatewayId:         ulid.MustNew(ulid.Now(), rand.Reader),
		lifecycles:        []ConnectGatewayLifecycleListener{},
		drainListener:     newDrainListener(),
		gatewayPublicPort: 8080,
		grpcConfig: connectConfig.NewGRPCConfig(
			context.Background(),
			grpc.DefaultConnectGRPCIP, grpc.DefaultConnectGatewayGRPCPort,
			grpc.DefaultConnectGRPCIP, grpc.DefaultConnectExecutorGRPCPort,
		),

		workerHeartbeatInterval:          consts.ConnectWorkerHeartbeatInterval,
		workerRequestExtendLeaseInterval: consts.ConnectWorkerRequestExtendLeaseInterval,
		workerRequestLeaseDuration:       consts.ConnectWorkerRequestLeaseDuration,
		workerStatusInterval: func(_ context.Context, _ uuid.UUID, _ uuid.UUID) time.Duration {
			return consts.ConnectWorkerStatusInterval
		},
		consecutiveWorkerHeartbeatMissesBeforeConnectionClose: 5,
		drainAckTimeout: 25 * time.Second,

		grpcServer: grpcLib.NewServer(grpcLib.MaxRecvMsgSize(grpc.MaxMessageSize), grpcLib.KeepaliveEnforcementPolicy(grpc.ServerKeepaliveEnforcement)),
	}

	for _, opt := range opts {
		opt(gateway)
	}

	readinessHandler := func(writer http.ResponseWriter, request *http.Request) {
		if gateway.isDraining.Load() {
			writer.WriteHeader(http.StatusServiceUnavailable)
			return
		}

		writer.WriteHeader(http.StatusOK)
	}

	gateway.gatewayRoutes = chi.NewRouter().Group(func(r chi.Router) {
		// This is the v0 gateway connect API, which exposes the connect WebSocket endpoint handler
		v0Router := chi.NewRouter()

		// WebSocket endpoint
		v0Router.Handle("/connect", gateway.Handler())

		// Debug endpoint
		v0Router.Get("/", func(writer http.ResponseWriter, request *http.Request) {
			writer.WriteHeader(http.StatusOK)
			_, _ = writer.Write([]byte("."))
		})

		r.Mount("/v0", v0Router)

		// Readiness must be served to traffic port for load balancer health checks
		r.Get(ReadyPath, readinessHandler)
	})

	gateway.maintenanceApi = newMaintenanceApi(gateway)
	gateway.maintenanceApi.Get(ReadyPath, readinessHandler)

	// Optionally mount maintenance API on the gateway public routes
	if os.Getenv("INTERNAL_CONNECT_MAINTENANCE") == "1" {
		gateway.gatewayRoutes.Mount("/maintenance", gateway.maintenanceApi)
	}

	return gateway
}

func (c *connectGatewaySvc) Name() string {
	return "connect-gateway"
}

func (c *connectGatewaySvc) Pre(ctx context.Context) error {
	// Set up gateway-specific logger with info for correlations
	c.logger = logger.StdlibLogger(ctx).With("gateway_id", c.gatewayId)
	if c.dev {
		// Hide verbose connect gateway logs in dev server by default
		if os.Getenv("CONNECT_GATEWAY_FULL_LOGS") != "true" {
			c.logger = logger.VoidLogger()
		}
	}

	hostname, err := os.Hostname()
	if err != nil {
		return fmt.Errorf("could not get hostname: %w", err)
	}
	c.hostname = hostname

	c.ipAddress = c.grpcConfig.Gateway.IP
	c.logger = c.logger.With(
		"gateway_group", c.groupName,
		"gateway_hostname", c.hostname,
		"gateway_ip", c.ipAddress.String(),
	)

	if err := c.updateGatewayState(state.GatewayStatusStarting, "gateway service starting"); err != nil {
		return fmt.Errorf("could not set initial gateway state: %w", err)
	}

	c.grpcClientManager = grpc.NewGRPCClientManager(pb.NewConnectExecutorClient, grpc.WithLogger[pb.ConnectExecutorClient](c.logger))

	// Register gRPC server
	pb.RegisterConnectGatewayServer(c.grpcServer, c)

	return nil
}

func (c *connectGatewaySvc) heartbeat(ctx context.Context) {
	heartbeatTicker := time.NewTicker(consts.ConnectGatewayHeartbeatInterval)
	defer heartbeatTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-heartbeatTicker.C:
			status := state.GatewayStatusActive
			if c.isDraining.Load() {
				status = state.GatewayStatusDraining
			}

			err := c.updateGatewayState(status, "gateway heartbeat")
			if err != nil {
				c.logger.Error(fmt.Sprintf("could not update gateway state: %v", err))
			}
		}
	}
}

func (c *connectGatewaySvc) metricsTags() map[string]any {
	additionalTags := map[string]any{
		"gateway_id": c.gatewayId,
	}
	if c.groupName != "" {
		additionalTags["group_name"] = c.groupName
	}

	return additionalTags
}

func (c *connectGatewaySvc) instrument(ctx context.Context) {
	instrumentTicker := time.NewTicker(GatewayInstrumentInterval)
	defer instrumentTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-instrumentTicker.C:
		}

		additionalTags := c.metricsTags()

		metrics.GaugeConnectGatewayActiveConnections(ctx, int64(c.connectionCount.Count()), metrics.GaugeOpt{
			PkgName: pkgName,
			Tags:    additionalTags,
		})

		if c.isDraining.Load() {
			metrics.GaugeConnectDrainingGateway(ctx, 1, metrics.GaugeOpt{
				PkgName: pkgName,
				Tags:    additionalTags,
			})
			metrics.GaugeConnectActiveGateway(ctx, 0, metrics.GaugeOpt{
				PkgName: pkgName,
				Tags:    additionalTags,
			})
		} else {
			metrics.GaugeConnectActiveGateway(ctx, 1, metrics.GaugeOpt{
				PkgName: pkgName,
				Tags:    additionalTags,
			})
			metrics.GaugeConnectDrainingGateway(ctx, 0, metrics.GaugeOpt{
				PkgName: pkgName,
				Tags:    additionalTags,
			})
		}
	}
}

func (c *connectGatewaySvc) gc(ctx context.Context) {
	for {
		jitter := time.Minute * time.Duration(mathRand.Intn(30))
		periodWithJitter := GatewayGCInterval + jitter

		select {
		case <-ctx.Done():
			return
		case <-time.After(periodWithJitter):
		}

		{
			deleted, err := c.stateManager.GarbageCollectConnections(ctx)
			if err != nil {
				logger.StdlibLogger(ctx).Error("failed to garbage collect connections", "err", err)
			}
			logger.StdlibLogger(ctx).Debug("garbage-collected connections", "deleted", deleted)
		}

		{
			deleted, err := c.stateManager.GarbageCollectGateways(ctx)
			if err != nil {
				logger.StdlibLogger(ctx).Error("failed to garbage collect gateways", "err", err)
			}
			logger.StdlibLogger(ctx).Debug("garbage-collected gateways", "deleted", deleted)
		}

	}
}

func (c *connectGatewaySvc) Run(ctx context.Context) error {
	grpcAddr := fmt.Sprintf(":%d", c.grpcConfig.Gateway.Port)
	grpcListener, err := net.Listen("tcp", grpcAddr)
	if err != nil {
		c.logger.Error("could not listen for connect gateway grpc", "error", err, "addr", grpcAddr)
		return fmt.Errorf("could not listen for connect gateway grpc: %w", err)
	}
	defer grpcListener.Close()

	httpAddr := fmt.Sprintf(":%d", c.gatewayPublicPort)
	httpListener, err := net.Listen("tcp", httpAddr)
	if err != nil {
		return fmt.Errorf("could not listen for connect gateway api: %w", err)
	}
	defer httpListener.Close()

	return c.serve(ctx, httpListener, grpcListener)
}

func (c *connectGatewaySvc) serve(ctx context.Context, httpListener, grpcListener net.Listener) error {
	runCtx, cancelRun := context.WithCancel(ctx)
	c.runCtx = runCtx
	server := &http.Server{Handler: c.gatewayRoutes}
	c.logger.Info("starting connect gateway grpc server", "addr", grpcListener.Addr().String())

	shutdownDone := make(chan struct{})

	go func() {
		defer close(shutdownDone)
		<-runCtx.Done()

		c.logger.Info("shutting down gateway")

		err := c.DrainGateway()
		if err != nil {
			c.logger.Error(fmt.Sprintf("could not start draining gateway: %v", err))
			c.isDraining.Store(true)
			c.drainListener.Notify()
		}

		c.logger.Info("waiting for connections to drain")
		c.connectionCount.Wait()

		c.logger.Info("shutting down gateway api")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), gatewayServerShutdownTimeout)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			c.logger.Warn("graceful gateway api shutdown timed out, forcing close", "error", err)
			_ = server.Close()
		}

		c.logger.Info("shutting down gateway grpc server")
		grpcTimer := time.AfterFunc(gatewayServerShutdownTimeout, c.grpcServer.Stop)
		c.grpcServer.GracefulStop()
		grpcTimer.Stop()
	}()

	eg := errgroup.Group{}

	eg.Go(func() error {
		c.logger.Info("starting gateway api", "addr", httpListener.Addr().String())
		err := server.Serve(httpListener)
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}

		cancelRun()
		return err
	})

	eg.Go(func() error {
		err := c.grpcServer.Serve(grpcListener)
		cancelRun()
		return err
	})

	if !c.isDraining.Load() {
		err := c.updateGatewayState(state.GatewayStatusActive, "gateway server started")
		if err != nil {
			cancelRun()
			<-shutdownDone
			_ = eg.Wait()
			return fmt.Errorf("could not update gateway state: %w", err)
		}
	}

	// Periodically report current status
	go c.heartbeat(runCtx)

	// Periodically report metrics
	go c.instrument(runCtx)

	// Periodically garbage collect old connections
	go c.gc(runCtx)

	err := eg.Wait()
	cancelRun()
	<-shutdownDone
	return err
}

func (c *connectGatewaySvc) updateGatewayState(status state.GatewayStatus, reason string) error {
	c.stateUpdateLock.Lock()
	defer c.stateUpdateLock.Unlock()

	previous := c.gatewayStatus
	previousOK := c.gatewayStatusOK

	err := c.stateManager.UpsertGateway(context.Background(), &state.Gateway{
		Id:                c.gatewayId,
		Status:            status,
		LastHeartbeatAtMS: time.Now().UnixMilli(),
		Hostname:          c.hostname,
		IPAddress:         c.ipAddress,
	})
	if err != nil {
		c.logger.Error("failed to update gateway status in state", "status", status, "reason", reason, "error", err)

		return fmt.Errorf("could not upsert gateway: %w", err)
	}

	c.gatewayStatus = status
	c.gatewayStatusOK = true

	if !previousOK || previous != status {
		from := ""
		if previousOK {
			from = string(previous)
		}
		c.logger.Info("gateway status transition",
			"from", from,
			"to", status,
			"reason", reason,
			"active_connections", c.connectionCount.Count(),
			"is_draining", c.isDraining.Load(),
		)
	}

	return nil
}

func (c *connectGatewaySvc) Stop(ctx context.Context) error {
	// Clean up gateway
	err := c.stateManager.DeleteGateway(ctx, c.gatewayId)
	if err != nil {
		return fmt.Errorf("could not delete gateway: %w", err)
	}

	return nil
}

func (c *drainListener) OnDrain(f func()) func() {
	id := ulid.MustNew(ulid.Now(), rand.Reader)

	c.lock.Lock()
	defer c.lock.Unlock()
	c.subscribers[id] = f

	return func() {
		c.lock.Lock()
		defer c.lock.Unlock()
		delete(c.subscribers, id)
	}
}

func (c *drainListener) Notify() {
	c.lock.Lock()
	defer c.lock.Unlock()

	for _, f := range c.subscribers {
		f()
	}
}

func (c *connectGatewaySvc) GetState() (*state.Gateway, error) {
	gatewayState, err := c.stateManager.GetGateway(context.Background(), c.gatewayId)
	if err != nil {
		return nil, fmt.Errorf("could not get gateway state: %w", err)
	}

	return gatewayState, nil
}

func (c *connectGatewaySvc) DrainGateway() error {
	c.logger.Info("gateway drain requested", "active_connections", c.connectionCount.Count())
	err := c.updateGatewayState(state.GatewayStatusDraining, "gateway drain requested")
	if err != nil {
		return fmt.Errorf("could not update gateway state: %w", err)
	}
	c.isDraining.Store(true)
	c.drainListener.Notify()
	c.logger.Info("gateway drain notification sent", "active_connections", c.connectionCount.Count())
	return nil
}

func (c *connectGatewaySvc) ActivateGateway() error {
	c.logger.Info("gateway activation requested", "active_connections", c.connectionCount.Count())
	err := c.updateGatewayState(state.GatewayStatusActive, "gateway activation requested")
	if err != nil {
		return fmt.Errorf("could not update gateway state: %w", err)
	}
	c.isDraining.Store(false)
	c.logger.Info("gateway activated", "active_connections", c.connectionCount.Count())
	return nil
}

// getOrCreateGRPCClient gets the executor IP and returns a gRPC client for that executor,
// creating one if it doesn't exist.
func (c *connectGatewaySvc) getOrCreateGRPCClient(ctx context.Context, envID uuid.UUID, requestId string) (pb.ConnectExecutorClient, error) {
	ip, err := c.stateManager.GetExecutorIP(ctx, envID, requestId)
	if err != nil {
		return nil, err
	}
	executorIP := ip.String()

	grpcURL := net.JoinHostPort(executorIP, fmt.Sprintf("%d", c.grpcConfig.Executor.Port))

	return c.grpcClientManager.GetOrCreateClient(ctx, executorIP, grpcURL)
}
