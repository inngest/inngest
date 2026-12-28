package start

import (
	"github.com/inngest/inngest/pkg/api"
	connectgrpc "github.com/inngest/inngest/pkg/connect/grpc"
	"github.com/inngest/inngest/pkg/devserver"
	"github.com/urfave/cli/v3"
)

func Command() *cli.Command {
	cmd := &cli.Command{
		Name:        "start",
		Usage:       "Run the Inngest server with external persistence.",
		UsageText:   "inngest start [options]",
		Description: "Example: inngest start",
		Action:      action,

		Flags: []cli.Flag{
			// Base flags
			&cli.StringFlag{
				Name:  "config",
				Usage: "Path to an Inngest configuration file",
			},
			&cli.StringFlag{
				Name:  "host",
				Usage: "Inngest server hostname",
			},
			&cli.IntFlag{
				Name:    "port",
				Aliases: []string{"p"},
				Value:   api.DefaultAPIPort,
				Usage:   "Inngest server port",
			},
			&cli.StringSliceFlag{
				Name:    "sdk-url",
				Aliases: []string{"u"},
				Usage:   "App serve URLs to sync (ex. http://localhost:3000/api/inngest)",
			},
			&cli.StringFlag{
				Name:  "signing-key",
				Usage: "Signing key used to sign and validate data between the server and apps. Must be hex string with even number of chars",
			},
			&cli.StringSliceFlag{
				Name:  "event-key",
				Usage: "Event key(s) that will be used by apps to send events to the server.",
			},

			// Persistence flags
			&cli.StringFlag{
				Category: "Persistence",
				Name:     "sqlite-dir",
				Usage:    "Directory for where to write SQLite database.",
			},
			&cli.StringFlag{
				Category: "Persistence",
				Name:     "redis-uri",
				Usage:    "Redis server URI for external queue and run state. Defaults to self-contained, in-memory Redis server with periodic snapshot backups.",
			},
			&cli.StringFlag{
				Category: "Persistence",
				Name:     "postgres-uri",
				Usage:    "PostgreSQL database URI for configuration and history persistence. Defaults to SQLite database.",
			},
			&cli.IntFlag{
				Category: "Persistence",
				Name:     "postgres-max-idle-conns",
				Usage:    "Sets the maximum number of idle database connections in the PostgreSQL connection pool.",
				Value:    10,
			},
			&cli.IntFlag{
				Category: "Persistence",
				Name:     "postgres-max-open-conns",
				Usage:    "Sets the maximum number of open database connections allowed in the PostgreSQL connection pool.",
				Value:    100,
			},
			&cli.IntFlag{
				Category: "Persistence",
				Name:     "postgres-conn-max-idle-time",
				Usage:    "Sets the maximum amount of time, in minutes, a PostgreSQL connection may be idle.",
				Value:    5,
			},
			&cli.IntFlag{
				Category: "Persistence",
				Name:     "postgres-conn-max-lifetime",
				Usage:    "Sets the maximum amount of time, in minutes, a PostgreSQL connection may be reused.",
				Value:    30,
			},

			// Advanced flags
			&cli.IntFlag{
				Category: "Advanced",
				Name:     "poll-interval",
				Value:    0,
				Usage:    "Interval in seconds between polling for updates to apps",
			},
			&cli.IntFlag{
				Category: "Advanced",
				Name:     "retry-interval",
				Value:    0,
				Usage:    "Retry interval in seconds for linear backoff when retrying functions - must be 1 or above",
			},
			&cli.IntFlag{
				Category: "Advanced",
				Name:     "queue-workers",
				Value:    devserver.DefaultQueueWorkers,
				Usage:    "Number of executor workers to execute steps from the queue",
			},
			&cli.IntFlag{
				Category: "Advanced",
				Name:     "tick",
				Value:    devserver.DefaultTick,
				Usage:    "The interval (in milliseconds) at which the executor polls the queue",
			},
			&cli.IntFlag{
				Category: "Advanced",
				Name:     "connect-gateway-port",
				Value:    devserver.DefaultConnectGatewayPort,
				Usage:    "Port to expose connect gateway endpoint",
			},
			&cli.IntFlag{
				Category: "Advanced",
				Name:     "connect-gateway-grpc-port",
				Value:    devserver.DefaultConnectGatewayGRPCPort,
				Usage:    "Port to expose connect gateway gRPC endpoint",
			},
			&cli.IntFlag{
				Category: "Advanced",
				Name:     "connect-executor-grpc-port",
				Value:    devserver.DefaultConnectExecutorGRPCPort,
				Usage:    "Port to expose connect executor gRPC endpoint",
			},
			&cli.StringFlag{
				Category: "Advanced",
				Name:     "connect-gateway-grpc-ip",
				Value:    connectgrpc.DefaultConnectGRPCIP,
				Usage:    "IP address other instances use to reach the connect gateway gRPC server",
			},
			&cli.StringFlag{
				Category: "Advanced",
				Name:     "connect-executor-grpc-ip",
				Value:    connectgrpc.DefaultConnectGRPCIP,
				Usage:    "IP address other instances use to reach the connect executor gRPC server",
			},
			&cli.BoolFlag{
				Category: "Advanced",
				Name:     "no-ui",
				Usage:    "Disable the web UI and GraphQL API endpoint",
			},
			&cli.BoolFlag{
				Category: "Advanced",
				Name:     "duckdb",
				// `inngest start` always persists, so with
				// EXPERIMENTAL_DUCKDB_PERSISTENT_DUALWRITE=true this writes an
				// on-disk Iceberg lake's catalog into --postgres-uri's
				// database when set (see pkg/devserver's icebergConfigFor).
				Usage: "Enable the experimental DuckDB dual-write POC. Requires EXPERIMENTAL_DUCKDB_PERSISTENT_DUALWRITE=true, and when --postgres-uri is set, stores the Iceberg catalog tables in that same Postgres database",
				Value: false,
			},
			&cli.BoolFlag{
				Category: "Advanced",
				Name:     "duckdb-reads",
				Usage:    "Serve the GQL API and REST trace/run endpoints from DuckDB (requires --duckdb)",
				Value:    false,
			},
			&cli.BoolFlag{
				Category: "Advanced",
				Name:     "clickhouse",
				Usage:    "Enable ClickHouse tracing v3 dual-write (managed local server, remote server, or ClickHouse Cloud)",
				Value:    false,
			},
			&cli.BoolFlag{
				Category: "Advanced",
				Name:     "clickhouse-reads",
				Usage:    "Serve GQL and REST trace/run/event reads from ClickHouse (requires --clickhouse)",
				Value:    false,
			},
			&cli.StringFlag{
				Category: "Advanced",
				Name:     "clickhouse-mode",
				Usage:    "ClickHouse backend mode: auto, subprocess, remote, or cloud",
			},
			&cli.StringFlag{
				Category: "Advanced",
				Name:     "clickhouse-dsn",
				Usage:    "Remote ClickHouse server or ClickHouse Cloud DSN (clickhouse://, clickhouses://, http://, https://)",
			},
			&cli.StringFlag{
				Category: "Advanced",
				Name:     "clickhouse-readonly-dsn",
				Usage:    "Optional read-only ClickHouse DSN for Insights queries",
			},
			&cli.StringFlag{
				Category: "Advanced",
				Name:     "clickhouse-database",
				Usage:    "ClickHouse database name (default: inngest)",
			},
			&cli.StringFlag{
				Category: "Advanced",
				Name:     "clickhouse-bin",
				Usage:    "Explicit path to a local clickhouse binary for subprocess mode",
			},
			&cli.BoolFlag{
				Category: "Advanced",
				Name:     "clickhouse-skip-migrations",
				Usage:    "Skip running embedded ClickHouse migrations at startup",
				Value:    false,
				Hidden:   true,
			},
		},
	}

	return cmd
}
