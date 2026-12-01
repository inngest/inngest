package constraintstore

import (
	"context"
	"io"
	"net"
	"os"
	"sync"
	"testing"

	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/admin"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/raftcoord"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/tcp"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"
)

// fakeRecoverer answers every recovery with one plan and records the dry
// run flag and the forced voters of each call.
type fakeRecoverer struct {
	admin.Membership
	mu     sync.Mutex
	dryRun []bool
	force  [][]string
}

func (f *fakeRecoverer) Recover(_ context.Context, opts raftcoord.RecoverOptions) (raftcoord.RecoverPlan, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dryRun = append(f.dryRun, opts.DryRun)
	f.force = append(f.force, opts.ForceDead)
	plan := raftcoord.RecoverPlan{
		Node: "n0",
		Nodes: []raftcoord.RecoverNode{
			{
				ID:    "n1",
				Voter: true,
				Proof: raftcoord.ProofFence,
			},
			{
				ID:    "n2",
				Voter: true,
				Proof: raftcoord.ProofForced,
			},
			{
				ID:    "n3",
				Proof: raftcoord.ProofForced,
			},
		},
	}
	if !opts.DryRun {
		plan.Stage = raftcoord.RecoverDone
	}
	return plan, nil
}

// runCLI runs the command with args and returns what it wrote to stdout
// and its exit code.  an error that sets no exit code gives -1.
func runCLI(t *testing.T, args ...string) (string, int) {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	stdout := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = stdout }()

	root := Command()
	root.ExitErrHandler = func(context.Context, *cli.Command, error) {}
	runErr := root.Run(context.Background(), append([]string{"constraint-store"}, args...))
	require.NoError(t, w.Close())
	out, err := io.ReadAll(r)
	require.NoError(t, err)
	code := 0
	if exit, ok := runErr.(cli.ExitCoder); ok {
		code = exit.ExitCode()
	} else if runErr != nil {
		code = -1
	}
	return string(out), code
}

// TestRecoverCommand checks that recover without --confirm sends only a dry
// run, prints the nodes it would drop, and fails.  with --confirm it runs
// the recovery.
func TestRecoverCommand(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	mux := cluster.NewMux()
	fake := &fakeRecoverer{}
	admin.NewServer(nil, fake, mux)
	closer, err := tcp.New().Listen(addr, mux.Accept)
	require.NoError(t, err)
	t.Cleanup(func() { _ = closer.Close() })

	_, code := runCLI(t, "recover")
	require.Equal(t, 2, code, "--node-addr is required")

	out, code := runCLI(t, "--node-addr", addr, "recover")
	require.Equal(t, -1, code, "the recovery was not confirmed")
	require.Contains(t, out, "Raft voters dropped: n1, n2")
	require.Contains(t, out, "nothing changed")
	require.Contains(t, out, "n3    no         -        --force-dead")

	out, code = runCLI(t, "--node-addr", addr, "recover", "--dry-run")
	require.Equal(t, 0, code)
	require.Contains(t, out, "Raft voters dropped: n1, n2")

	out, code = runCLI(t, "--node-addr", addr, "recover", "--confirm", "--force-dead", "n2", "--force-dead", "n3")
	require.Equal(t, 0, code)
	require.Contains(t, out, "recovered on n0")
	require.Contains(t, out, "Raft voters dropped: n1, n2")
	require.Contains(t, out, "n2    yes        -        --force-dead")

	fake.mu.Lock()
	defer fake.mu.Unlock()
	require.Equal(t, []bool{true, true, false}, fake.dryRun)
	require.Equal(t, [][]string{
		nil,
		nil,
		{
			"n2",
			"n3",
		},
	}, fake.force)
}
