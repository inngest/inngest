package statestore

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/admin"
	"github.com/inngest/inngest/pkg/experimental/statestore/topk"
	"github.com/urfave/cli/v3"
)

func debugCommand() *cli.Command {
	return &cli.Command{
		Name:  "debug",
		Usage: "Inspect internal cluster, shard, Raft, readiness, and Top-K state.",
		Flags: []cli.Flag{
			timeoutFlag(15 * time.Second),
		},
		Commands: []*cli.Command{
			{
				Name:  "raft",
				Usage: "Show the HashiCorp Raft state and membership of the node.",
				Action: debugAction(func(ctx context.Context, cl *admin.Client, target string, _ *cli.Command) (admin.RaftDebugResponse, error) {
					return cl.Raft(ctx, target)
				}, admin.RenderRaft),
			},
			{
				Name:  "reports",
				Usage: "Show coordinator heartbeat reports seen by the Raft leader, and optionally probe discovery seeds.",
				Flags: []cli.Flag{
					&cli.BoolFlag{
						Name:  "discover",
						Usage: "Run one non-mutating discovery round against configured join seeds.",
					},
				},
				Action: debugAction(func(ctx context.Context, cl *admin.Client, target string, cmd *cli.Command) (admin.ReportsDebugResponse, error) {
					return cl.Reports(ctx, target, cmd.Bool("discover"))
				}, admin.RenderReports),
			},
			{
				Name:      "shard",
				Usage:     "Show live replication, WAL, and traffic state for one shard replica.",
				ArgsUsage: "<id>",
				Action: debugAction(func(ctx context.Context, cl *admin.Client, target string, cmd *cli.Command) (admin.ShardDebugResponse, error) {
					if cmd.Args().Len() != 1 {
						return admin.ShardDebugResponse{}, cli.Exit("shard takes one shard ID", 2)
					}
					id, err := strconv.ParseUint(strings.TrimSpace(cmd.Args().First()), 10, 32)
					if err != nil {
						return admin.ShardDebugResponse{}, cli.Exit(fmt.Sprintf("invalid shard ID %q", cmd.Args().First()), 2)
					}
					return cl.Shard(ctx, target, uint32(id))
				}, admin.RenderShard),
			},
			debugShardsCommand(),
			{
				Name:  "table",
				Usage: "Show the cluster routing table.",
				Action: debugAction(func(ctx context.Context, cl *admin.Client, target string, _ *cli.Command) (*cluster.Table, error) {
					return cl.Table(ctx, target)
				}, admin.RenderTable),
			},
			{
				Name:  "ready",
				Usage: "Show whether the node is ready and diagnostic details, as /ready does.",
				Action: func(ctx context.Context, cmd *cli.Command) error {
					cl, target, err := targetClient(cmd)
					if err != nil {
						return err
					}
					defer func() { _ = cl.Close() }()

					callCtx, cancel := context.WithTimeout(ctx, cmd.Duration("timeout"))
					defer cancel()
					resp, err := cl.Ready(callCtx, target)
					if err != nil {
						return err
					}
					if err := admin.RenderReady(outWriter(cmd), resp, asJSON(cmd)); err != nil {
						return err
					}
					if !resp.Ready {
						return cli.Exit("", 1)
					}
					return nil
				},
			},
			debugTopKCommand(),
			debugTenantCommand(),
			debugWatchCommand(),
		},
	}
}

func debugShardsCommand() *cli.Command {
	return &cli.Command{
		Name:  "shards",
		Usage: "Show mounted shard replicas on one node or across the cluster.",
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name:  "cluster",
				Usage: "Fan out across all nodes in the cluster (uses --seeds, or --node-addr as seed).",
			},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			nodeAddr := strings.TrimSpace(cmd.String("node-addr"))
			seeds := cleanSeeds(cmd.StringSlice("seeds"))
			clusterWide := cmd.Bool("cluster") || (nodeAddr == "" && len(seeds) > 0)

			cl, target, err := targetClient(cmd)
			if err != nil {
				return err
			}
			defer func() { _ = cl.Close() }()

			callCtx, cancel := context.WithTimeout(ctx, cmd.Duration("timeout"))
			defer cancel()
			res, err := cl.Shards(callCtx, target, clusterWide)
			if err != nil {
				return err
			}
			return admin.RenderShards(outWriter(cmd), res, asJSON(cmd))
		},
	}
}

func functionIDFlag() cli.Flag {
	return &cli.StringFlag{Name: "function-id", Usage: "Show only this function in the function ranking. Tenant totals stay unchanged."}
}

func appIDFlag() cli.Flag {
	return &cli.StringFlag{Name: "app-id", Usage: "Show only this app in the app ranking. Tenant totals stay unchanged."}
}

func debugTopKCommand() *cli.Command {
	return &cli.Command{
		Name:  "topk",
		Usage: "Show rolling Top-K heavy hitters, unique key estimates, payload histogram, and hot keys.",
		Flags: []cli.Flag{
			&cli.BoolFlag{Name: "latency", Usage: "Include scoped latency histograms and percentiles."},
			&cli.StringFlag{Name: "group-by", Usage: "Rank RPC latency by tenant, app, or function."},
			&cli.StringFlag{Name: "function", Usage: "Filter latency and function rankings by function UUID."},
			&cli.StringFlag{Name: "app", Usage: "Filter latency and app rankings by app UUID."},
			&cli.StringFlag{Name: "watch-id", Usage: "Show samples collected by this latency watch."},
			&cli.IntFlag{
				Name:  "top",
				Value: topk.DefaultTopN,
				Usage: "Maximum number of entries in each Top-K table.",
			},
			&cli.IntFlag{
				Name:  "shard",
				Value: -1,
				Usage: "Query a single shard ID (-1 for all primary shards).",
			},
			&cli.StringFlag{
				Name:  "tenant",
				Usage: "Filter results to a single tenant ID.",
			},
			functionIDFlag(),
			appIDFlag(),
			&cli.StringFlag{
				Name:  "kind",
				Usage: "Filter results to a single shard kind (run, idem, kv, or queue).",
			},
			&cli.BoolFlag{
				Name:  "single-node",
				Usage: "Query only the target node without fanning out across the cluster.",
			},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			req, err := parseTopKRequestFlags(cmd)
			if err != nil {
				return err
			}
			req.LatencyGroup = strings.TrimSpace(cmd.String("group-by"))
			cl, target, err := targetClient(cmd)
			if err != nil {
				return err
			}
			defer func() { _ = cl.Close() }()

			callCtx, cancel := context.WithTimeout(ctx, cmd.Duration("timeout"))
			defer cancel()
			res, err := cl.TopK(callCtx, target, req)
			if err != nil {
				return err
			}
			return admin.RenderTopK(outWriter(cmd), res, asJSON(cmd))
		},
	}
}

func debugTenantCommand() *cli.Command {
	return &cli.Command{
		Name:      "tenant",
		Usage:     "Inspect rolling traffic, payload histogram, and hot keys for one tenant.",
		ArgsUsage: "[<tenant>]",
		Flags: []cli.Flag{
			&cli.BoolFlag{Name: "latency", Usage: "Include scoped latency histograms and percentiles."},
			&cli.StringFlag{Name: "function", Usage: "Filter latency and function rankings by function UUID."},
			&cli.StringFlag{Name: "app", Usage: "Filter latency and app rankings by app UUID."},
			&cli.StringFlag{Name: "watch-id", Usage: "Show samples collected by this latency watch."},
			&cli.StringFlag{
				Name:  "tenant",
				Usage: "Tenant ID to inspect (may also be provided as a positional argument).",
			},
			&cli.IntFlag{
				Name:  "top",
				Value: topk.DefaultTopN,
				Usage: "Maximum number of entries in each ranking.",
			},
			&cli.IntFlag{
				Name:  "shard",
				Value: -1,
				Usage: "Query a single shard ID (-1 for all primary shards).",
			},
			functionIDFlag(),
			appIDFlag(),
			&cli.StringFlag{
				Name:  "kind",
				Usage: "Filter results to a single shard kind (run, idem, kv, or queue).",
			},
			&cli.BoolFlag{
				Name:  "single-node",
				Usage: "Query only the target node without fanning out across the cluster.",
			},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			tenant, err := parseTenantArg(cmd)
			if err != nil {
				return err
			}
			topReq, err := parseTopKRequestFlags(cmd)
			if err != nil {
				return err
			}
			req := admin.TenantRequest{
				FunctionID:     topReq.FunctionID,
				AppID:          topReq.AppID,
				IncludeLatency: topReq.IncludeLatency,
				WatchID:        topReq.WatchID,
				Tenant:         tenant,
				TopN:       topReq.TopN,
				ShardID:    topReq.ShardID,
				Kind:       topReq.Kind,
				SingleNode: topReq.SingleNode,
			}

			cl, target, err := targetClient(cmd)
			if err != nil {
				return err
			}
			defer func() { _ = cl.Close() }()

			callCtx, cancel := context.WithTimeout(ctx, cmd.Duration("timeout"))
			defer cancel()
			res, err := cl.InspectTenant(callCtx, target, req)
			if err != nil {
				return err
			}
			return admin.RenderTenant(outWriter(cmd), res, asJSON(cmd))
		},
	}
}

func parseTopKRequestFlags(cmd *cli.Command) (admin.TopKRequest, error) {
	topN := cmd.Int("top")
	if topN <= 0 {
		return admin.TopKRequest{}, cli.Exit("--top must be > 0", 2)
	}
	shard := cmd.Int("shard")
	if shard < -1 || shard == 0 {
		return admin.TopKRequest{}, cli.Exit("--shard must be -1 (all primary shards) or >= 1", 2)
	}
	kind := strings.TrimSpace(cmd.String("kind"))
	if kind != "" {
		if _, err := cluster.ParseShardKind(kind); err != nil {
			return admin.TopKRequest{}, cli.Exit(fmt.Sprintf("invalid --kind %q (valid: run, idem, kv, queue)", kind), 2)
		}
	}
	fnID := strings.TrimSpace(cmd.String("function-id"))
	if fnID == "" {
		fnID = strings.TrimSpace(cmd.String("function"))
	}
	appID := strings.TrimSpace(cmd.String("app-id"))
	if appID == "" {
		appID = strings.TrimSpace(cmd.String("app"))
	}
	return admin.TopKRequest{
		FunctionID:     fnID,
		AppID:          appID,
		IncludeLatency: cmd.Bool("latency"),
		WatchID:        strings.TrimSpace(cmd.String("watch-id")),
		TopN:       topN,
		ShardID:    shard,
		Tenant:     strings.TrimSpace(cmd.String("tenant")),
		Kind:       kind,
		SingleNode: cmd.Bool("single-node"),
	}, nil
}

func parseTenantArg(cmd *cli.Command) (string, error) {
	if cmd.Args().Len() > 1 {
		return "", cli.Exit("tenant takes at most one positional tenant argument", 2)
	}
	flagTenant := strings.TrimSpace(cmd.String("tenant"))
	posTenant := strings.TrimSpace(cmd.Args().First())
	if flagTenant != "" && posTenant != "" && flagTenant != posTenant {
		return "", cli.Exit("specify tenant with either positional <tenant> or --tenant, not both", 2)
	}
	tenant := flagTenant
	if tenant == "" {
		tenant = posTenant
	}
	if tenant == "" {
		return "", cli.Exit("tenant is required (pass <tenant> or --tenant)", 2)
	}
	return tenant, nil
}

// debugAction runs a single debug RPC against the resolved node target and
// writes the rendered output.
func debugAction[T any](
	get func(context.Context, *admin.Client, string, *cli.Command) (T, error),
	render func(io.Writer, T, bool) error,
) cli.ActionFunc {
	return func(ctx context.Context, cmd *cli.Command) error {
		cl, target, err := targetClient(cmd)
		if err != nil {
			return err
		}
		defer func() { _ = cl.Close() }()

		callCtx, cancel := context.WithTimeout(ctx, cmd.Duration("timeout"))
		defer cancel()
		v, err := get(callCtx, cl, target, cmd)
		if err != nil {
			return err
		}
		return render(outWriter(cmd), v, asJSON(cmd))
	}
}

func debugWatchCommand() *cli.Command {
	return &cli.Command{
		Name:  "watch",
		Usage: "Collect every matching RPC until expiry. Read the rolling results with debug tenant --watch-id.",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "tenant", Required: true, Usage: "Tenant ID to watch."},
			&cli.StringFlag{Name: "function", Usage: "Limit the watch to a function UUID."},
			&cli.StringFlag{Name: "app", Usage: "Limit the watch to an app UUID."},
			&cli.DurationFlag{Name: "duration", Value: 5 * time.Minute, Usage: "How long to collect samples, up to 10 minutes."},
		},
		Action: debugAction(func(ctx context.Context, cl *admin.Client, target string, cmd *cli.Command) (admin.WatchResult, error) {
			return cl.WatchLatency(ctx, target, cluster.LatencyWatch{
				Tenant: cmd.String("tenant"), FunctionID: strings.TrimSpace(cmd.String("function")), AppID: strings.TrimSpace(cmd.String("app")), Duration: cmd.Duration("duration"),
			})
		}, admin.RenderWatch),
	}
}
