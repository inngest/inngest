// Package constraintstore is the CLI of the replicated in-memory constraint
// store.  node runs one node.  the other commands send admin requests to a
// cluster that runs.
package constraintstore

import (
	"context"
	"errors"
	"time"

	"github.com/inngest/inngest/pkg/constraintapi/cluster/clusterfx"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/urfave/cli/v3"
)

// envPrefix starts the environment variable of every flag.
const envPrefix = "CONSTRAINT_STORE_"

// exitReplaced is the exit code of a node that another node replaced.
const exitReplaced = 3

func env(name string) cli.ValueSourceChain {
	return cli.EnvVars(envPrefix + name)
}

// Command returns the constraint-store command and its subcommands.
func Command() *cli.Command {
	return &cli.Command{
		Name:  "constraint-store",
		Usage: "Run and operate the replicated in-memory constraint store.",
		Flags: []cli.Flag{
			&cli.StringSliceFlag{
				Name:    "seeds",
				Sources: env("SEEDS"),
				Usage:   "Cluster addresses of nodes as host:port.  A node looks up each host in DNS in every discovery round.",
			},
		},
		Commands: []*cli.Command{
			nodeCommand(),
			statusCommand(),
			drainCommand(),
			replaceCommand(),
			initCommand(),
		},
	}
}

const nodeDescription = `Runs one node of the store.  Every start is a new node named
<name-prefix>-<random>.  The node keeps the Raft log and every shard in memory.

The node finds the others through --seeds.  When --bootstrap-expect nodes with
no cluster see each other, they form a cluster, and the Raft leader creates
--shards shards with --rf replicas each.  A node that finds a cluster joins it
as a spare.  The Raft leader gives the seats of a node that is dead for
--replace-after to a spare.

The first SIGINT or SIGTERM drains the node for at most --drain-timeout, then
stops it.  A second signal stops it at once.

A node that another node replaced exits with code 3.

GOGC is left to the environment.  GOGC=200 gave a P99 of 1.10 ms against
1.29 ms at 500k req/s, for 2.4 GB more memory.

/health on --health-addr answers 200 while the node is open.  /ready answers
200 when the node is registered, has a seat, is in sync in every shard where it
has a seat, and Raft has --bootstrap-expect voters.`

func nodeCommand() *cli.Command {
	return &cli.Command{
		Name:        "node",
		Usage:       "Run one node of the store.",
		Description: nodeDescription,
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:    "name-prefix",
				Sources: env("NAME_PREFIX"),
				Usage:   "Start of the node's name.  Empty means the host name.",
			},
			&cli.StringFlag{
				Name:     "addr",
				Sources:  env("ADDR"),
				Required: true,
				Usage:    "Address of the cluster transport.  Other nodes and clients dial it, so it must be routable.",
			},
			&cli.StringFlag{
				Name:     "raft-addr",
				Sources:  env("RAFT_ADDR"),
				Required: true,
				Usage:    "Address of the Raft TCP transport.  Other nodes dial it, so it must be routable.",
			},
			&cli.IntFlag{
				Name:    "bootstrap-expect",
				Value:   3,
				Sources: env("BOOTSTRAP_EXPECT"),
				Usage:   "Number of Raft voters.",
			},
			&cli.IntFlag{
				Name:    "shards",
				Value:   256,
				Sources: env("SHARDS"),
				Usage:   "Number of shards the cluster creates.  0 waits for the init command.",
			},
			&cli.IntFlag{
				Name:    "rf",
				Value:   3,
				Sources: env("RF"),
				Usage:   "Number of replicas of each shard.",
			},
			&cli.StringFlag{
				Name:    "health-addr",
				Value:   ":8080",
				Sources: env("HEALTH_ADDR"),
				Usage:   "Address of the HTTP server with /health and /ready.  Empty turns it off.",
			},
			&cli.DurationFlag{
				Name:    "ack-timeout",
				Sources: env("ACK_TIMEOUT"),
				Usage:   "How long an in-sync follower can be silent with records outstanding before the primary removes it.  0 means 300ms.",
			},
			&cli.DurationFlag{
				Name:    "heartbeat-interval",
				Value:   200 * time.Millisecond,
				Sources: env("HEARTBEAT_INTERVAL"),
				Usage:   "How often the node reports to the Raft leader.",
			},
			&cli.DurationFlag{
				Name:    "heartbeat-timeout",
				Value:   time.Second,
				Sources: env("HEARTBEAT_TIMEOUT"),
				Usage:   "Age of the last report at which the Raft leader treats a node as dead.",
			},
			&cli.DurationFlag{
				Name:    "dial-backoff",
				Sources: env("DIAL_BACKOFF"),
				Usage:   "Wait between two dials and two proposals for the same thing.  0 means 50ms.",
			},
			&cli.IntFlag{
				Name:    "tail-bytes",
				Sources: env("TAIL_BYTES"),
				Usage:   "Bytes of log records each replica keeps for followers that resume or join.  0 means 64 MiB.",
			},
			&cli.DurationFlag{
				Name:    "tail-window",
				Sources: env("TAIL_WINDOW"),
				Usage:   "How long each replica keeps a log record for followers.  0 means 10s.",
			},
			&cli.DurationFlag{
				Name:    "replace-after",
				Value:   10 * time.Second,
				Sources: env("REPLACE_AFTER"),
				Usage:   "How long a dead node keeps its seats before the Raft leader gives them to a spare.",
			},
			&cli.DurationFlag{
				Name:    "constraint-check-ttl",
				Value:   60 * time.Second,
				Sources: env("CONSTRAINT_CHECK_TTL"),
				Usage:   "How long an acquire idempotency key skips rate limit and throttle checks.",
			},
			&cli.DurationFlag{
				Name:    "drain-timeout",
				Value:   30 * time.Second,
				Sources: env("DRAIN_TIMEOUT"),
				Usage:   "Longest drain on the first signal.  Keep the pod's termination grace period above it.",
			},
		},
		Action: runNode,
	}
}

func runNode(ctx context.Context, cmd *cli.Command) error {
	err := clusterfx.Run(ctx, clusterfx.Config{
		NamePrefix:         cmd.String("name-prefix"),
		Addr:               cmd.String("addr"),
		RaftAddr:           cmd.String("raft-addr"),
		Seeds:              cmd.StringSlice("seeds"),
		BootstrapExpect:    cmd.Int("bootstrap-expect"),
		Shards:             cmd.Int("shards"),
		RF:                 cmd.Int("rf"),
		HealthAddr:         cmd.String("health-addr"),
		AckTimeout:         cmd.Duration("ack-timeout"),
		DialBackoff:        cmd.Duration("dial-backoff"),
		TailBytes:          cmd.Int("tail-bytes"),
		TailWindow:         cmd.Duration("tail-window"),
		HeartbeatInterval:  cmd.Duration("heartbeat-interval"),
		HeartbeatTimeout:   cmd.Duration("heartbeat-timeout"),
		ReplaceAfter:       cmd.Duration("replace-after"),
		ConstraintCheckTTL: cmd.Duration("constraint-check-ttl"),
		DrainTimeout:       cmd.Duration("drain-timeout"),
		Logger:             logger.StdlibLogger(ctx),
	})
	if errors.Is(err, clusterfx.ErrReplaced) {
		return cli.Exit("the node was replaced", exitReplaced)
	}
	return err
}
