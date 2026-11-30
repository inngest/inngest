package constraintstore

import (
	"context"
	"io"
	"os"
	"strconv"
	"time"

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
