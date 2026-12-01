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

// exitIncompatible is the exit code of a node that cannot follow the
// cluster.  the table refused its protocol versions, or it could not read
// the Raft log, a snapshot or the active protocol version.
const exitIncompatible = 4

func env(name string) cli.ValueSourceChain {
	return cli.EnvVars(envPrefix + name)
}

// Command returns the constraint-store command and its subcommands.
func Command() *cli.Command {
	return &cli.Command{
		Name:  "constraint-store",
		Usage: "Run and operate the replicated in-memory constraint store.",
		Flags: append([]cli.Flag{
			&cli.StringSliceFlag{
				Name:    "seeds",
				Sources: env("SEEDS"),
				Usage:   "Cluster addresses of nodes as host:port.  A node looks up each host in DNS in every discovery round.",
			},
			&cli.StringFlag{
				Name:    "node-addr",
				Sources: env("ADDR"),
				Usage:   "Cluster address of the one node that recover and debug talk to.  Inside a pod it is the address of the pod's own node.",
			},
		}, securityFlags()...),
		Commands: []*cli.Command{
			nodeCommand(),
			statusCommand(),
			drainCommand(),
			replaceCommand(),
			initCommand(),
			recoverCommand(),
			debugCommand(),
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

A node that cannot follow the cluster exits with code 4.  The table refused
its protocol versions, or it could not read a Raft log entry, a snapshot or
the active protocol version.  Start a release that speaks the active version.
The Raft leader raises the active version when every node in the table speaks
the newer one.  After that a node of an older release cannot join, so a
rollback is not possible.  --max-active-protocol keeps the version down
during a deploy.

With --password-file or CONSTRAINT_STORE_PASSWORD, each connection to --addr
and --raft-addr must send the password, and the node refuses others.
--accepted-passwords-file adds passwords that the node also accepts during a
password change.  With --tls-cert, --tls-key, --tls-ca and --tls-server-name,
both ports use TLS 1.3.  The node reads the files again when they change.

GOGC is left to the environment.  GOGC=200 gave a P99 of 1.10 ms against
1.29 ms at 500k req/s, for 2.4 GB more memory.

/health on --health-addr answers 200 while the node is open.  /ready answers
200 when the node is registered, has a seat, is in sync with healthy replicas
in every shard where it has a seat, and Raft has quorum and a leader.  With
--metrics prometheus, /metrics on --health-addr serves the metrics of the store
and of the Go runtime.`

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
			&cli.StringFlag{
				Name:    "metrics",
				Value:   clusterfx.MetricsPrometheus,
				Sources: env("METRICS"),
				Usage:   "Where metrics go.  prometheus serves /metrics on --health-addr, otlp sends them to OTEL_METRICS_COLLECTOR_ENDPOINT, none turns them off.",
			},
			&cli.BoolFlag{
				Name:    "pprof",
				Sources: env("PPROF"),
				Usage:   "Serve /debug/pprof on --health-addr.  Anyone who can reach that address can read profiles of the process.",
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
			&cli.IntFlag{
				Name:    "max-active-protocol",
				Sources: env("MAX_ACTIVE_PROTOCOL"),
				Usage:   "Highest protocol version the Raft leader activates.  0 means the newest version of this release.  Set it to the version of the previous release during a deploy to keep a rollback possible.",
			},
			&cli.StringFlag{
				Name:      "accepted-passwords-file",
				Sources:   env("ACCEPTED_PASSWORDS_FILE"),
				TakesFile: true,
				Usage:     "File with more passwords that the node accepts, one per line.  Use it to change the cluster password with no downtime.",
			},
			&cli.BoolFlag{
				Name:    "raft-mtls",
				Sources: env("RAFT_MTLS"),
				Usage:   "Raft connections also check a client certificate.  Each node sends --tls-cert and refuses a peer without a certificate signed by --tls-ca.",
			},
		},
		Action: runNode,
	}
}

func runNode(ctx context.Context, cmd *cli.Command) error {
	cfg, err := nodeConfig(ctx, cmd)
	if err != nil {
		return err
	}
	return exitCode(clusterfx.Run(ctx, cfg))
}

// nodeConfig builds the config of the node from the flags.
func nodeConfig(ctx context.Context, cmd *cli.Command) (clusterfx.Config, error) {
	logr := logger.StdlibLogger(ctx)
	pw, err := password(cmd)
	if err != nil {
		return clusterfx.Config{}, err
	}
	accepted, err := acceptedPasswords(cmd)
	if err != nil {
		return clusterfx.Config{}, err
	}
	tlsCfg, err := readNodeTLS(cmd, logr.With("component", "tls"))
	if err != nil {
		return clusterfx.Config{}, err
	}
	return clusterfx.Config{
		NamePrefix:         cmd.String("name-prefix"),
		Addr:               cmd.String("addr"),
		RaftAddr:           cmd.String("raft-addr"),
		Seeds:              cmd.StringSlice("seeds"),
		BootstrapExpect:    cmd.Int("bootstrap-expect"),
		Shards:             cmd.Int("shards"),
		RF:                 cmd.Int("rf"),
		HealthAddr:         cmd.String("health-addr"),
		Pprof:              cmd.Bool("pprof"),
		Metrics:            cmd.String("metrics"),
		AckTimeout:         cmd.Duration("ack-timeout"),
		DialBackoff:        cmd.Duration("dial-backoff"),
		TailBytes:          cmd.Int("tail-bytes"),
		TailWindow:         cmd.Duration("tail-window"),
		HeartbeatInterval:  cmd.Duration("heartbeat-interval"),
		HeartbeatTimeout:   cmd.Duration("heartbeat-timeout"),
		ReplaceAfter:       cmd.Duration("replace-after"),
		ConstraintCheckTTL: cmd.Duration("constraint-check-ttl"),
		DrainTimeout:       cmd.Duration("drain-timeout"),
		MaxActiveProtocol:  cmd.Int("max-active-protocol"),
		Logger:             logr,
		Password:           pw,
		AcceptedPasswords:  accepted,
		ServerTLS:          tlsCfg.server,
		ClientTLS:          tlsCfg.client,
		RaftServerTLS:      tlsCfg.raftServer,
		RaftClientTLS:      tlsCfg.raftClient,
	}, nil
}

// exitCode gives the error of a node that stopped by itself its exit code.
func exitCode(err error) error {
	switch {
	case errors.Is(err, clusterfx.ErrReplaced):
		return cli.Exit("the node was replaced", exitReplaced)
	case errors.Is(err, clusterfx.ErrIncompatible):
		return cli.Exit(err.Error(), exitIncompatible)
	}
	return err
}
