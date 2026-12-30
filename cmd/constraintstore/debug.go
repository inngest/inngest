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
			debugAccountCommand(),
			debugShardsCommand(),
		},
	}
}

// debugClient builds an admin client and reports whether the command should
// talk only to --node-addr (singleNode=true) or route/fan-out via the cluster
// table (singleNode=false).
func debugClient(cmd *cli.Command) (cl *admin.Client, singleNode bool, err error) {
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
		singleNode = true
		cl, err = nodeAddrClient(cmd)
	case len(cmd.StringSlice("seeds")) > 0:
		cl, err = client(cmd)
	default:
		cl, err = nodeAddrClient(cmd)
	}
	return cl, singleNode, err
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

			cl, singleNode, err := debugClient(cmd)
			if err != nil {
				return err
			}
			opts.SingleNode = singleNode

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

func debugAccountCommand() *cli.Command {
	return &cli.Command{
		Name:      "account",
		Usage:     "Inspect live constraint counters (concurrency, semaphore, rate limit, throttle) for an account.",
		ArgsUsage: "<account-uuid>",
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:  "function",
				Usage: "Filter counters to a single function UUID.",
			},
			&cli.IntFlag{
				Name:  "limit",
				Value: 200,
				Usage: "Maximum number of counters to return (1-1000).",
			},
			&cli.BoolFlag{
				Name:  "cluster",
				Usage: "Route directly to the account's primary shard via the cluster table (uses --seeds, or --node-addr as seed).",
			},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			if cmd.Args().Len() != 1 {
				return cli.Exit("account takes one account UUID", 2)
			}
			acctID, err := uuid.Parse(cmd.Args().First())
			if err != nil || acctID == uuid.Nil {
				return cli.Exit(fmt.Sprintf("invalid account UUID %q", cmd.Args().First()), 2)
			}
			opts := admin.AccountInspectOptions{
				AccountID: acctID,
				Limit:     cmd.Int("limit"),
			}
			if fnStr := cmd.String("function"); fnStr != "" {
				fnID, err := uuid.Parse(fnStr)
				if err != nil {
					return cli.Exit(fmt.Sprintf("invalid --function UUID %q: %v", fnStr, err), 2)
				}
				opts.FunctionID = fnID
			}

			cl, singleNode, err := debugClient(cmd)
			if err != nil {
				return err
			}
			opts.SingleNode = singleNode

			ctx, cancel := context.WithTimeout(ctx, cmd.Duration("timeout"))
			defer cancel()
			res, err := cl.InspectAccount(ctx, opts)
			if err != nil {
				return err
			}
			return admin.RenderAccountInspect(os.Stdout, res, cmd.Bool("json"))
		},
	}
}

func debugShardsCommand() *cli.Command {
	return &cli.Command{
		Name:  "shards",
		Usage: "Show hot-shard skew ranked by RPS, limited RPS, active leases, sets, tail bytes, pending commits, or follower lag.",
		Flags: []cli.Flag{
			&cli.IntFlag{
				Name:  "top",
				Value: 20,
				Usage: "Maximum number of shards to display (1-256).",
			},
			&cli.StringFlag{
				Name:  "sort",
				Value: "rps",
				Usage: "Sort descending by: rps, limited_rps, leases, sets, tail, pending, or lag.",
			},
			&cli.BoolFlag{
				Name:  "cluster",
				Usage: "Fan out across all nodes in the cluster (uses --seeds, or --node-addr as seed).",
			},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			opts := admin.ShardsOptions{
				TopN:   cmd.Int("top"),
				SortBy: cmd.String("sort"),
			}

			cl, singleNode, err := debugClient(cmd)
			if err != nil {
				return err
			}
			opts.SingleNode = singleNode

			ctx, cancel := context.WithTimeout(ctx, cmd.Duration("timeout"))
			defer cancel()
			res, err := cl.Shards(ctx, opts)
			if err != nil {
				return err
			}
			return admin.RenderShards(os.Stdout, res, cmd.Bool("json"))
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
