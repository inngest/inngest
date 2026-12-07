package statestore

import (
	"context"
	"io"
	"os"
	"strings"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/admin"
	"github.com/urfave/cli/v3"
)

func timeoutFlag(value time.Duration) cli.Flag {
	return &cli.DurationFlag{
		Name:  "timeout",
		Value: value,
		Usage: "Longest time the command waits.",
	}
}

func outWriter(cmd *cli.Command) io.Writer {
	if cmd != nil && cmd.Root().Writer != nil {
		return cmd.Root().Writer
	}
	return os.Stdout
}

// asJSON returns true if --json is set on this command or any ancestor command
// (such as the top-level inngest CLI's global --json flag).
func asJSON(cmd *cli.Command) bool {
	if cmd == nil {
		return false
	}
	for _, c := range cmd.Lineage() {
		if c.Bool("json") {
			return true
		}
	}
	return false
}

func cleanSeeds(raw []string) []string {
	out := make([]string, 0, len(raw))
	for _, s := range raw {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func newAdminClient(cmd *cli.Command, seeds []string) (*admin.Client, error) {
	tcpCfg, err := clientTCPConfig(cmd)
	if err != nil {
		return nil, err
	}
	cl := admin.NewTCPClient(tcpCfg, seeds...)
	if d := cmd.Duration("timeout"); d > 0 {
		cl.SetRPCTimeout(d)
	}
	return cl, nil
}

// targetClient builds an admin client targeting --node-addr (falling back to
// --seeds when --node-addr is unset).
func targetClient(cmd *cli.Command) (*admin.Client, string, error) {
	nodeAddr := strings.TrimSpace(cmd.String("node-addr"))
	seeds := cleanSeeds(cmd.StringSlice("seeds"))
	if nodeAddr == "" && len(seeds) == 0 {
		return nil, "", cli.Exit("--node-addr or --seeds is required", 2)
	}
	clientSeeds := seeds
	if nodeAddr != "" {
		clientSeeds = append([]string{nodeAddr}, seeds...)
	}
	cl, err := newAdminClient(cmd, clientSeeds)
	if err != nil {
		return nil, "", err
	}
	return cl, nodeAddr, nil
}

func statusCommand() *cli.Command {
	return &cli.Command{
		Name:  "status",
		Usage: "Show the status of a node (--node-addr) or the entire cluster (--cluster / --seeds).",
		Flags: []cli.Flag{
			timeoutFlag(10 * time.Second),
			&cli.BoolFlag{
				Name:  "cluster",
				Usage: "Show cluster-wide status across all discovered nodes (uses --seeds, or --node-addr as seed).",
			},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			nodeAddr := strings.TrimSpace(cmd.String("node-addr"))
			seeds := cleanSeeds(cmd.StringSlice("seeds"))
			clusterWide := cmd.Bool("cluster") || (nodeAddr == "" && len(seeds) > 0)

			if clusterWide {
				if len(seeds) == 0 && nodeAddr != "" {
					seeds = []string{nodeAddr}
				}
				if len(seeds) == 0 {
					return cli.Exit("--seeds or --node-addr is required", 2)
				}
				cl, err := newAdminClient(cmd, seeds)
				if err != nil {
					return err
				}
				defer func() { _ = cl.Close() }()

				callCtx, cancel := context.WithTimeout(ctx, cmd.Duration("timeout"))
				defer cancel()
				res, err := cl.ClusterStatus(callCtx, seeds)
				if err != nil {
					return err
				}
				return admin.RenderClusterStatus(outWriter(cmd), res, asJSON(cmd))
			}

			if nodeAddr == "" {
				return cli.Exit("--node-addr or --seeds is required", 2)
			}
			cl, err := newAdminClient(cmd, []string{nodeAddr})
			if err != nil {
				return err
			}
			defer func() { _ = cl.Close() }()

			callCtx, cancel := context.WithTimeout(ctx, cmd.Duration("timeout"))
			defer cancel()
			st, err := cl.Status(callCtx, nodeAddr)
			if err != nil {
				return err
			}
			return admin.RenderStatus(outWriter(cmd), st, asJSON(cmd))
		},
	}
}
