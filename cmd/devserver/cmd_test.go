package devserver

import (
	"context"
	"testing"

	connectgrpc "github.com/inngest/inngest/pkg/connect/grpc"
	"github.com/inngest/inngest/pkg/devserver"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"
)

func TestCommandConnectGRPCIPFlags(t *testing.T) {
	flags := map[string]cli.Flag{}
	for _, flag := range Command().Flags {
		for _, name := range flag.Names() {
			flags[name] = flag
		}
	}

	for _, name := range []string{"connect-gateway-grpc-ip", "connect-executor-grpc-ip"} {
		t.Run(name, func(t *testing.T) {
			flag, ok := flags[name]
			require.True(t, ok)
			require.Equal(t, connectgrpc.DefaultConnectGRPCIP, flag.Get())
		})
	}
}

func TestCommandStatestoreFlags(t *testing.T) {
	flags := map[string]cli.Flag{}
	for _, flag := range Command().Flags {
		for _, name := range flag.Names() {
			flags[name] = flag
		}
	}

	flag, ok := flags["statestore"]
	require.True(t, ok)
	require.Equal(t, false, flag.Get())

	dirFlag, ok := flags["statestore-dir"]
	require.True(t, ok)
	require.Equal(t, "", dirFlag.Get())
}

func TestDevStoreSelection(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		args                      []string
		state, queue, constraints bool
	}{
		{"default", nil, false, false, false},
		{"statestore", []string{"--statestore"}, true, true, true},
		{"queue only", []string{"--ssqueue"}, false, true, false},
		{"constraints only", []string{"--constraintapi"}, false, false, true},
		{"redis queue", []string{"--statestore", "--ssqueue=false"}, true, false, true},
		{"redis constraints", []string{"--constraintapi=false", "--statestore"}, true, true, false},
		{"state only", []string{"--statestore", "--ssqueue=false", "--constraintapi=false"}, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var opts devserver.StartOpts
			cmd := Command()
			cmd.Action = func(_ context.Context, cmd *cli.Command) error {
				configureStores(cmd, &opts)
				return nil
			}
			require.NoError(t, cmd.Run(t.Context(), append([]string{"dev"}, tc.args...)))
			require.Equal(t, tc.state, opts.UseStatestore)
			require.Equal(t, tc.queue, opts.UseSSQueue)
			require.Equal(t, tc.constraints, opts.UseConstraintAPI)
		})
	}
}
