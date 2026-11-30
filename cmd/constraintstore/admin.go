package constraintstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/admin"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/tcp"
	"github.com/urfave/cli/v3"
)

// pollInterval is the wait between two tries of a request and between two
// status reads.
const pollInterval = 500 * time.Millisecond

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
	return admin.NewClient(tcp.New(), seeds), nil
}

// retry calls f until it returns an error that does not wrap
// cluster.ErrUnavailable or ctx ends.  a cluster with no Raft leader answers
// with that error, and it gets one again within an election.
func retry(ctx context.Context, f func() error) error {
	for {
		err := f()
		if !errors.Is(err, cluster.ErrUnavailable) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(pollInterval):
		}
	}
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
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
			if cmd.Bool("json") {
				return writeJSON(os.Stdout, st)
			}
			renderStatus(os.Stdout, st)
			return nil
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
			node := cmd.Args().First()
			cl, err := client(cmd)
			if err != nil {
				return err
			}
			timeout := cmd.Duration("timeout")
			beforeCtx, cancelBefore := context.WithTimeout(ctx, 10*time.Second)
			before, err := cl.Status(beforeCtx)
			cancelBefore()
			if err != nil {
				return err
			}
			drainCtx, cancelDrain := context.WithTimeout(ctx, timeout)
			drainErr := cl.Drain(drainCtx, node, timeout)
			cancelDrain()
			afterCtx, cancelAfter := context.WithTimeout(ctx, 10*time.Second)
			after, err := cl.Status(afterCtx)
			cancelAfter()
			if err != nil {
				return errors.Join(drainErr, err)
			}
			changes := changedRows(before.Table, after.Table)
			if cmd.Bool("json") {
				out := struct {
					Node    string
					Error   string `json:",omitempty"`
					Changed []rowChange
				}{
					Node:    node,
					Changed: changes,
				}
				if drainErr != nil {
					out.Error = drainErr.Error()
				}
				if err := writeJSON(os.Stdout, out); err != nil {
					return err
				}
			} else {
				renderChanges(os.Stdout, changes)
			}
			return drainErr
		},
	}
}

func replaceCommand() *cli.Command {
	return &cli.Command{
		Name:      "replace",
		Usage:     "Give the seats and the Raft vote of a node to a spare.",
		ArgsUsage: "<old> <new>",
		Description: "The old node must be out of every in-sync set, which a drain or its death does.  " +
			"The new node must be registered.  The command waits until the new node is in every in-sync set of its shards and has a Raft vote.",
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
			st, err := cl.Status(ctx)
			if err != nil {
				return err
			}
			if why := replaceBlocker(st.Table, old, by); why != "" {
				return cli.Exit(why, 1)
			}
			if err := retry(ctx, func() error { return cl.Replace(ctx, old, by) }); err != nil {
				return err
			}
			text := !cmd.Bool("json")
			if text {
				fmt.Printf("the table gave the seats of %s to %s\n", old, by)
			}
			last := ""
			for {
				st, err := cl.Status(ctx)
				if err == nil {
					line, done := replaceProgress(st, by)
					if text && line != last {
						fmt.Println(line)
						last = line
					}
					if done {
						break
					}
				}
				select {
				case <-ctx.Done():
					return fmt.Errorf("%s did not finish the replace: %w", by, ctx.Err())
				case <-time.After(pollInterval):
				}
			}
			if !text {
				return writeJSON(os.Stdout, map[string]string{
					"Old": old,
					"New": by,
				})
			}
			return nil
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
			shards, rf, nodes := cmd.Int("shards"), cmd.Int("rf"), cmd.StringSlice("nodes")
			if err := retry(ctx, func() error { return cl.Init(ctx, shards, rf, nodes) }); err != nil {
				return err
			}
			st, err := cl.Status(ctx)
			if err != nil {
				return err
			}
			if cmd.Bool("json") {
				return writeJSON(os.Stdout, st.Table)
			}
			fmt.Printf("the table has %d shards with %d replicas each\n", len(st.Table.Shards), st.Table.RF)
			return nil
		},
	}
}
