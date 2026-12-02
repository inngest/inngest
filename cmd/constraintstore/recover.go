package constraintstore

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/inngest/inngest/pkg/constraintapi/cluster/admin"
	"github.com/urfave/cli/v3"
)

const recoverDescription = `Makes the node at --node-addr the only Raft voter, and the primary and
the only in-sync member of every shard.  Use it when Raft has no leader because
it lost the voters it needs, for example two of three.

The node refuses when it or any node it can reach knows a Raft leader, and when
it is not in sync on every shard.  A replica blocks recovery if it is broken,
is receiving a state transfer, has unapplied records, or has seen a term above
the recovery term.  The check uses the table built from the Raft log.

The recovery drops every other node in the table and every other Raft server,
also a node with no vote.  Each of them must acknowledge retirement or be
confirmed stopped with --force-dead.  A node that acknowledges retirement exits
with code 3 and cannot start again on its Raft store.  A refused connection or
a reply from another node at the same address requires --force-dead with the
original node's name.  Confirm that the process stopped before using
--force-dead.  A live old quorum can retain its leader after recovery, and a
live node with no vote can stay open as a primary.

The command prints each node with its Raft vote and its proof.  Without --dry-run the command
needs --confirm.  The first line says whether anything changed.  When Raft
restarted and the table did not change, run the command again on the same node.

Every other node leaves the table.  A node that still runs stops with exit code
3 on its next report.  New nodes that join take the seats of the removed nodes
at once, and get votes until Raft has --bootstrap-expect voters again.`

func recoverCommand() *cli.Command {
	return &cli.Command{
		Name:        "recover",
		Usage:       "Make one node the only Raft voter and the source of every shard after Raft lost its quorum.",
		Description: recoverDescription,
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name:  "dry-run",
				Usage: "Print the plan and change nothing.",
			},
			&cli.BoolFlag{
				Name:  "confirm",
				Usage: "Drop the nodes in the plan.  Required without --dry-run.",
			},
			&cli.StringSliceFlag{
				Name:  "force-dead",
				Usage: "Confirm a stopped node that cannot be reached.  Repeat for each node.",
			},
			timeoutFlag(2 * time.Minute),
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			cl, err := nodeAddrClient(cmd)
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(ctx, cmd.Duration("timeout"))
			defer cancel()
			plan, err := cl.Recover(ctx, cmd.String("node-addr"), admin.RecoverOptions{
				DryRun:    cmd.Bool("dry-run"),
				Confirm:   cmd.Bool("confirm"),
				ForceDead: cmd.StringSlice("force-dead"),
			})
			return errors.Join(err, admin.RenderRecover(os.Stdout, plan, cmd.Bool("json")))
		},
	}
}
