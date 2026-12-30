package connect

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/inngest/inngest/pkg/connect/state"
	"github.com/inngest/inngest/pkg/logger"
	pb "github.com/inngest/inngest/proto/gen/connect/v1"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
	grpcLib "google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

type stubGatewayStateManager struct {
	state.StateManager
	upsertErr error
	upserts   atomic.Int32
}

func (s *stubGatewayStateManager) UpsertGateway(_ context.Context, _ *state.Gateway) error {
	s.upserts.Add(1)
	return s.upsertErr
}

func newServeTestGateway(t *testing.T, sm state.StateManager, routes chi.Router, grpcSrv *grpcLib.Server) (*connectGatewaySvc, net.Listener, net.Listener) {
	t.Helper()
	httpLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	grpcLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	if routes == nil {
		routes = chi.NewRouter()
	}
	if grpcSrv == nil {
		grpcSrv = grpcLib.NewServer()
	}

	svc := &connectGatewaySvc{
		gatewayId:     ulid.Make(),
		ipAddress:     net.ParseIP("127.0.0.1"),
		logger:        logger.StdlibLogger(context.Background()),
		stateManager:  sm,
		gatewayRoutes: routes,
		grpcServer:    grpcSrv,
		drainListener: newDrainListener(),
	}
	return svc, httpLn, grpcLn
}

func TestConnectGatewayServe_DrainsAndExitsOnStateUpdateFailure(t *testing.T) {
	sm := &stubGatewayStateManager{upsertErr: errors.New("redis unavailable")}
	svc, httpLn, grpcLn := newServeTestGateway(t, sm, nil, nil)

	drainNotified := make(chan struct{})
	svc.drainListener.OnDrain(func() {
		close(drainNotified)
	})

	err := svc.serve(context.Background(), httpLn, grpcLn)
	require.Error(t, err)
	require.ErrorContains(t, err, "could not update gateway state")
	require.True(t, svc.isDraining.Load(), "serve must enter draining state when initial state update fails")

	select {
	case <-drainNotified:
	default:
		t.Fatal("expected drainListener to be notified on state update failure")
	}
}

func TestConnectGatewayServe_HTTPFailureCancelsRunAndStopsGRPC(t *testing.T) {
	sm := &stubGatewayStateManager{}
	svc, httpLn, grpcLn := newServeTestGateway(t, sm, nil, nil)

	// Close the HTTP listener immediately so server.Serve fails, which must
	// trigger cancelRun() and cleanly shut down the gRPC server without hanging.
	require.NoError(t, httpLn.Close())

	done := make(chan error, 1)
	go func() {
		done <- svc.serve(context.Background(), httpLn, grpcLn)
	}()

	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("serve did not shut down gRPC server after HTTP Serve failure")
	}
}

type blockingGatewayGRPCServer struct {
	pb.UnimplementedConnectGatewayServer
	started chan struct{}
	release chan struct{}
}

func (b *blockingGatewayGRPCServer) Forward(ctx context.Context, _ *pb.ForwardRequest) (*pb.ForwardResponse, error) {
	close(b.started)
	select {
	case <-b.release:
	case <-ctx.Done():
	}
	return &pb.ForwardResponse{}, nil
}

func TestConnectGatewayServe_ShutdownTimeoutForcesHTTPAndGRPCStop(t *testing.T) {
	origTimeout := gatewayServerShutdownTimeout
	gatewayServerShutdownTimeout = 100 * time.Millisecond
	t.Cleanup(func() {
		gatewayServerShutdownTimeout = origTimeout
	})

	httpStarted := make(chan struct{})
	httpRelease := make(chan struct{})
	t.Cleanup(func() { close(httpRelease) })

	routes := chi.NewRouter()
	routes.Get("/stuck", func(w http.ResponseWriter, r *http.Request) {
		close(httpStarted)
		<-httpRelease
	})

	grpcStarted := make(chan struct{})
	grpcRelease := make(chan struct{})
	t.Cleanup(func() { close(grpcRelease) })

	grpcSrv := grpcLib.NewServer()
	pb.RegisterConnectGatewayServer(grpcSrv, &blockingGatewayGRPCServer{
		started: grpcStarted,
		release: grpcRelease,
	})

	sm := &stubGatewayStateManager{}
	svc, httpLn, grpcLn := newServeTestGateway(t, sm, routes, grpcSrv)

	ctx, cancel := context.WithCancel(context.Background())
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- svc.serve(ctx, httpLn, grpcLn)
	}()

	// Fire a stuck HTTP request.
	httpDone := make(chan error, 1)
	go func() {
		resp, err := http.Get("http://" + httpLn.Addr().String() + "/stuck")
		if err == nil {
			_ = resp.Body.Close()
		}
		httpDone <- err
	}()
	select {
	case <-httpStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("stuck HTTP request did not start")
	}

	// Fire a stuck gRPC unary request.
	conn, err := grpcLib.NewClient(grpcLn.Addr().String(), grpcLib.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	client := pb.NewConnectGatewayClient(conn)

	grpcDone := make(chan error, 1)
	go func() {
		_, err := client.Forward(context.Background(), &pb.ForwardRequest{})
		grpcDone <- err
	}()
	select {
	case <-grpcStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("stuck gRPC request did not start")
	}

	start := time.Now()
	cancel()

	select {
	case err := <-serveDone:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("serve did not finish after gatewayServerShutdownTimeout forced HTTP Close and gRPC Stop")
	}
	require.Less(t, time.Since(start), 2*time.Second)

	// Both stuck clients must be unblocked by forced close/stop before handlers are released.
	select {
	case err := <-httpDone:
		require.Error(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("stuck HTTP client stayed open after forced server.Close()")
	}
	select {
	case err := <-grpcDone:
		require.Error(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("stuck gRPC client stayed open after forced grpcServer.Stop()")
	}
}
