// Package server has the flag handling, tracer setup, and signal handling
// that `inngest dev` and `inngest start` share.
package server

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	localconfig "github.com/inngest/inngest/cmd/internal/config"
	"github.com/inngest/inngest/pkg/api"
	"github.com/inngest/inngest/pkg/config"
	connectconfig "github.com/inngest/inngest/pkg/config/connect"
	connectgrpc "github.com/inngest/inngest/pkg/connect/grpc"
	"github.com/inngest/inngest/pkg/devserver"
	itrace "github.com/inngest/inngest/pkg/telemetry/trace"
	"github.com/urfave/cli/v3"
)

// SetAddress sets the address of the event API and the core API from --host
// and --port.
func SetAddress(cmd *cli.Command, conf *config.Config) {
	port := localconfig.GetIntValue(cmd, "port", api.DefaultAPIPort)
	conf.EventAPI.Port = port
	conf.CoreAPI.Port = port

	if host := localconfig.GetValue(cmd, "host", ""); host != "" {
		conf.EventAPI.Addr = host
		conf.CoreAPI.Addr = host
	}
}

// ConnectGRPCConfig returns the gRPC config of the connect gateway and the
// connect executor from the connect-*-grpc-ip and connect-*-grpc-port flags.
func ConnectGRPCConfig(ctx context.Context, cmd *cli.Command) (connectconfig.ConnectGRPCConfig, error) {
	gatewayIP := localconfig.GetValue(cmd, "connect-gateway-grpc-ip", connectgrpc.DefaultConnectGRPCIP)
	executorIP := localconfig.GetValue(cmd, "connect-executor-grpc-ip", connectgrpc.DefaultConnectGRPCIP)
	if err := localconfig.ValidateConnectGRPCIPs(gatewayIP, executorIP); err != nil {
		return connectconfig.ConnectGRPCConfig{}, err
	}

	return connectconfig.NewGRPCConfig(
		ctx,
		gatewayIP,
		localconfig.GetIntValue(cmd, "connect-gateway-grpc-port", devserver.DefaultConnectGatewayGRPCPort),
		executorIP,
		localconfig.GetIntValue(cmd, "connect-executor-grpc-port", devserver.DefaultConnectExecutorGRPCPort),
	), nil
}

// SetupTracers sends user spans to the local server. Only export system spans
// when configured because the local server has no system trace receiver.
// Both tracers are process-wide and must be set up before their first use.
func SetupTracers(ctx context.Context, port int, systemEndpoint, systemURLPath string) (func(), error) {
	endpoint := fmt.Sprintf("localhost:%d", port)
	if err := itrace.NewUserTracer(ctx, itrace.TracerOpts{
		ServiceName:   "tracing",
		TraceEndpoint: endpoint,
		TraceURLPath:  "/dev/traces",
		Type:          itrace.TracerTypeOTLPHTTP,
	}); err != nil {
		return nil, fmt.Errorf("could not set up the user tracer: %w", err)
	}

	if err := itrace.NewSystemTracer(ctx, systemTracerOpts(endpoint, systemEndpoint, systemURLPath)); err != nil {
		_ = itrace.CloseUserTracer(ctx)
		return nil, fmt.Errorf("could not set up the system tracer: %w", err)
	}

	return func() {
		_ = itrace.CloseSystemTracer(ctx)
		_ = itrace.CloseUserTracer(ctx)
	}, nil
}

func systemTracerOpts(localEndpoint, endpoint, path string) itrace.TracerOpts {
	opts := itrace.TracerOpts{ServiceName: "tracing-system", Type: itrace.TracerTypeNoop}
	if endpoint != "" || path != "" {
		opts.Type = itrace.TracerTypeOTLPHTTP
		opts.TraceEndpoint = cmp.Or(endpoint, localEndpoint)
		opts.TraceURLPath = cmp.Or(path, "/dev/traces/system")
	}
	return opts
}

// ExitAfterSignals exits the process with code 0 when it receives the
// count-th interrupt, terminate, or quit signal.  devserver.New also receives
// each signal, and stops the server gracefully on the first one.  so a count
// of 2 lets a second signal end a slow stop.  each beforeExit function runs
// before the process exits.
func ExitAfterSignals(count int, beforeExit ...func()) {
	signals := make(chan os.Signal, count)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM, syscall.SIGQUIT)
	go func() {
		for range count {
			<-signals
		}
		for _, fn := range beforeExit {
			fn()
		}
		os.Exit(0)
	}()
}

// ExitAfterHangup runs beforeExit and exits the process when the terminal
// closes.  it does nothing when the process ignores SIGHUP, so a server started
// with nohup keeps running.
func ExitAfterHangup(beforeExit func()) {
	if signal.Ignored(syscall.SIGHUP) {
		return
	}
	hangup := make(chan os.Signal, 1)
	signal.Notify(hangup, syscall.SIGHUP)
	go func() {
		<-hangup
		beforeExit()
		// 128 + SIGHUP is the exit code that a shell reports for a hangup.
		os.Exit(128 + int(syscall.SIGHUP))
	}()
}
