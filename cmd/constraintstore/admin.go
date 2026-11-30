package constraintstore

import (
	"context"
	"os"
	"time"

	"github.com/inngest/inngest/pkg/constraintapi/cluster/admin"
	"github.com/urfave/cli/v3"
)

func timeoutFlag(value time.Duration) cli.Flag {
	return &cli.DurationFlag{
		Name:  "timeout",
		Value: value,
		Usage: "Longest time the command waits.",
	}
}

func client(cmd *cli.Command) (*admin.Client, error) {
	seeds := cmd.StringSlice("seeds")
	if len(seeds) == 0 {
		return nil, cli.Exit("--seeds or "+envPrefix+"SEEDS is required", 2)
	}
	tr, err := clientTransport(cmd)
	if err != nil {
		return nil, err
	}
	return admin.NewClient(tr, seeds), nil
}

// nodeAddrClient returns a client whose only seed is --node-addr.
func nodeAddrClient(cmd *cli.Command) (*admin.Client, error) {
	addr := cmd.String("node-addr")
	if addr == "" {
		return nil, cli.Exit("--node-addr or "+envPrefix+"ADDR is required", 2)
	}
	tr, err := clientTransport(cmd)
	if err != nil {
		return nil, err
	}
	return admin.NewClient(tr, []string{addr}), nil
}

func statusCommand() *cli.Command {
	return &cli.Command{
		Name:  "status",
		Usage: "Show the Raft leader and voters, every node and every shard.",
		Flags: []cli.Flag{
			timeoutFlag(10 * time.Second),
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			cl, err := client(cmd)
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(ctx, cmd.Duration("timeout"))
			defer cancel()
			st, err := cl.Status(ctx)
			if err != nil {
				return err
			}
			return admin.RenderStatus(os.Stdout, st, cmd.Bool("json"))
		},
	}
}

func drainCommand() *cli.Command {
	return &cli.Command{
		Name:      "drain",
		Usage:     "Move every primary seat of a node away and take it out of every in-sync set.",
		ArgsUsage: "<node>",
		Flags: []cli.Flag{
			timeoutFlag(admin.DefaultDrainTimeout),
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			if cmd.Args().Len() != 1 {
				return cli.Exit("drain takes one node name", 2)
			}
			cl, err := client(cmd)
			if err != nil {
				return err
			}
			res, err := cl.DrainChanges(ctx, cmd.Args().First(), cmd.Duration("timeout"))
			if err != nil {
				return err
			}
			if err := admin.RenderDrain(os.Stdout, res, cmd.Bool("json")); err != nil {
				return err
			}
			return res.Err()
		},
	}
}

func replaceCommand() *cli.Command {
	return &cli.Command{
		Name:      "replace",
		Usage:     "Give the seats and the Raft vote of a node to a spare.",
		ArgsUsage: "<old> <new>",
		Description: "The old node must be out of every in-sync set, which a drain or its death does.  " +
			"The new node must be registered.  The command waits until the new node is in every in-sync set of its shards and has a Raft vote.  " +
			"It writes its progress to stderr.",
		Flags: []cli.Flag{
			timeoutFlag(5 * time.Minute),
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			if cmd.Args().Len() != 2 {
				return cli.Exit("replace takes the old and the new node name", 2)
			}
			old, by := cmd.Args().Get(0), cmd.Args().Get(1)
			cl, err := client(cmd)
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(ctx, cmd.Duration("timeout"))
			defer cancel()
			if err := cl.ReplaceWait(ctx, old, by, os.Stderr); err != nil {
				return err
			}
			return admin.RenderReplace(os.Stdout, old, by, cmd.Bool("json"))
		},
	}
}

func initCommand() *cli.Command {
	return &cli.Command{
		Name:  "init",
		Usage: "Create the shards of a cluster that runs with --shards 0.",
		Flags: []cli.Flag{
			&cli.IntFlag{
				Name:     "shards",
				Required: true,
				Sources:  env("SHARDS"),
				Usage:    "Number of shards.",
			},
			&cli.IntFlag{
				Name:     "rf",
				Required: true,
				Sources:  env("RF"),
				Usage:    "Number of replicas of each shard.",
			},
			&cli.StringSliceFlag{
				Name:  "nodes",
				Usage: "Nodes that get the seats.  Empty means every node in the table.",
			},
			timeoutFlag(time.Minute),
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			cl, err := client(cmd)
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(ctx, cmd.Duration("timeout"))
			defer cancel()
			tbl, err := cl.InitWait(ctx, cmd.Int("shards"), cmd.Int("rf"), cmd.StringSlice("nodes"))
			if err != nil {
				return err
			}
			return admin.RenderInit(os.Stdout, tbl, cmd.Bool("json"))
		},
	}
}
