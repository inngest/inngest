package constraintstore

import (
	"context"
	"fmt"
	"io"
	"os"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/admin"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/raftcoord"
	"github.com/urfave/cli/v3"
)

func debugCommand() *cli.Command {
	return &cli.Command{
		Name:  "debug",
		Usage: "Show the internal state of the node at --node-addr.",
		Flags: []cli.Flag{
			timeoutFlag(15 * time.Second),
		},
		Commands: []*cli.Command{
			{
				Name:  "raft",
				Usage: "Show the Raft state and membership of the node.",
				Action: debugAction(func(ctx context.Context, cl *admin.Client, _ *cli.Command) (raftcoord.RaftStats, error) {
					return cl.RaftStats(ctx)
				}, admin.RenderRaft),
			},
			{
				Name:  "reports",
				Usage: "Show the last report of every node as the Raft leader sees it, and the replace it proposes now.",
				Action: debugAction(func(ctx context.Context, cl *admin.Client, _ *cli.Command) (raftcoord.Reports, error) {
					return cl.Reports(ctx)
				}, admin.RenderReports),
			},
			{
				Name:      "shard",
				Usage:     "Show the replicator, the follower, the tail and the manager of the node's replica of a shard.",
				ArgsUsage: "<shard>",
				Action: debugAction(func(ctx context.Context, cl *admin.Client, cmd *cli.Command) (cluster.ShardDebug, error) {
					shard, err := strconv.Atoi(cmd.Args().First())
					if err != nil || cmd.Args().Len() != 1 {
						return cluster.ShardDebug{}, cli.Exit("shard takes one shard number", 2)
					}
					return cl.ShardDebug(ctx, shard)
				}, admin.RenderShard),
			},
			{
				Name:  "table",
				Usage: "Show the table of the node as JSON.",
				Action: debugAction(func(ctx context.Context, cl *admin.Client, _ *cli.Command) (*cluster.Table, error) {
					return cl.Table(ctx)
				}, admin.RenderTable),
			},
			{
				Name:  "discover",
				Usage: "Ask every seed of the node whether it is in a cluster.  The node does not join or bootstrap.",
				Action: debugAction(func(ctx context.Context, cl *admin.Client, _ *cli.Command) (raftcoord.Discovery, error) {
					return cl.Discover(ctx)
				}, admin.RenderDiscover),
			},
			{
				Name:  "ready",
				Usage: "Show why the node is not ready, as /ready does.",
				Action: debugAction(func(ctx context.Context, cl *admin.Client, _ *cli.Command) (admin.DebugReadyReply, error) {
					return cl.Ready(ctx)
				}, admin.RenderReady),
			},
			debugTopKCommand(),
		},
	}
}

func debugTopKCommand() *cli.Command {
	return &cli.Command{
		Name:  "topk",
		Usage: "Show rolling Top-K heavy hitters, rolling unique keys, active sets, and keys-per-function histogram.",
		Flags: []cli.Flag{
			&cli.IntFlag{
				Name:  "top",
				Value: 20,
				Usage: "Maximum number of entries in each Top-K table (1-100).",
			},
			&cli.IntFlag{
				Name:  "shard",
				Value: -1,
				Usage: "Query a single shard (-1 for all primary shards).",
			},
			&cli.StringFlag{
				Name:  "account",
				Usage: "Filter results to a single account UUID.",
			},
			&cli.BoolFlag{
				Name:  "cluster",
				Usage: "Fan out across all nodes in the cluster (uses --seeds, or --node-addr as seed).",
			},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			opts := admin.TopKOptions{
				TopN: cmd.Int("top"),
			}
			shard := cmd.Int("shard")
			if shard < -1 {
				return cli.Exit("--shard must be >= -1", 2)
			}
			if shard >= 0 {
				opts.Shard = &shard
			}
			if acctStr := cmd.String("account"); acctStr != "" {
				id, err := uuid.Parse(acctStr)
				if err != nil {
					return cli.Exit(fmt.Sprintf("invalid --account UUID %q: %v", acctStr, err), 2)
				}
				opts.AccountID = id
			}

			var (
				cl  *admin.Client
				err error
			)
			switch {
			case cmd.Bool("cluster"):
				if len(cmd.StringSlice("seeds")) > 0 {
					cl, err = client(cmd)
				} else if cmd.String("node-addr") != "" {
					cl, err = nodeAddrClient(cmd)
				} else {
					cl, err = client(cmd)
				}
			case cmd.String("node-addr") != "":
				opts.SingleNode = true
				cl, err = nodeAddrClient(cmd)
			case len(cmd.StringSlice("seeds")) > 0:
				cl, err = client(cmd)
			default:
				cl, err = nodeAddrClient(cmd)
			}
			if err != nil {
				return err
			}

			ctx, cancel := context.WithTimeout(ctx, cmd.Duration("timeout"))
			defer cancel()
			res, err := cl.TopK(ctx, opts)
			if err != nil {
				return err
			}
			return admin.RenderTopK(os.Stdout, res, cmd.Bool("json"))
		},
	}
}

// debugAction returns the action of one debug command.  get calls one
// admin.Client method on a client to --node-addr, and render writes its
// answer.
func debugAction[T any](get func(context.Context, *admin.Client, *cli.Command) (T, error), render func(io.Writer, T, bool) error) cli.ActionFunc {
	return func(ctx context.Context, cmd *cli.Command) error {
		cl, err := nodeAddrClient(cmd)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(ctx, cmd.Duration("timeout"))
		defer cancel()
		v, err := get(ctx, cl, cmd)
		if err != nil {
			return err
		}
		return render(os.Stdout, v, cmd.Bool("json"))
	}
}
