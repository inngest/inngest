// Package clickhouse provides the `inngest clickhouse` command group for
// managing the ClickHouse binary used by Inngest's local ClickHouse backend.
package clickhouse

import (
	"context"
	"fmt"
	"os"

	chdriver "github.com/inngest/inngest/pkg/clickhouse/driver"
	"github.com/inngest/inngest/pkg/util"
	"github.com/urfave/cli/v3"
)

func Command() *cli.Command {
	return &cli.Command{
		Name:  "clickhouse",
		Usage: "Manage the ClickHouse binary used by Inngest's local ClickHouse backend",
		Commands: []*cli.Command{
			downloadCommand(),
			watchCommand(),
		},
	}
}

func watchCommand() *cli.Command {
	return &cli.Command{
		Name:   "watch",
		Hidden: true,
		Usage:  "Internal helper: terminate a managed ClickHouse subprocess if its parent exits uncleanly",
		Flags: []cli.Flag{
			&cli.IntFlag{
				Name:     "pid",
				Required: true,
				Usage:    "PID of the managed ClickHouse subprocess to terminate on parent death",
			},
			&cli.StringFlag{
				Name:  "ephemeral-dir",
				Usage: "Optional ephemeral ClickHouse data directory to remove after termination",
			},
		},
		Action: func(_ context.Context, cmd *cli.Command) error {
			chdriver.RunParentDeathWatcher(int(cmd.Int("pid")), cmd.String("ephemeral-dir"))
			return nil
		},
	}
}

func downloadCommand() *cli.Command {
	return &cli.Command{
		Name: "download",
		Usage: fmt.Sprintf(
			"Download the pinned ClickHouse binary (%s) into the state directory",
			chdriver.PinnedVersion,
		),
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name: "state-dir",
				Usage: "Override the binary cache directory (the binary is cached under " +
					"<dir>/bin/clickhouse). Defaults to the per-user ClickHouse cache directory.",
			},
			&cli.BoolFlag{
				Name:  "force",
				Usage: "Re-download even if a cached binary is already present.",
			},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			return runDownload(ctx, cmd, cmd.String("state-dir"), cmd.Bool("force"))
		},
	}
}

// runDownload is downloadCommand's Action. When stateDirFlag is empty, it uses
// chdriver.DefaultCacheDir() so `inngest clickhouse download` and
// `inngest dev --clickhouse` share the same per-user binary cache.
func runDownload(ctx context.Context, cmd *cli.Command, stateDirFlag string, force bool) error {
	var (
		cacheDir string
		err      error
	)
	if stateDirFlag == "" {
		cacheDir = chdriver.DefaultCacheDir()
	} else {
		cacheDir, err = util.ResolveStateDir(stateDirFlag)
		if err != nil {
			return fmt.Errorf("resolving state directory: %w", err)
		}
	}

	fmt.Fprintf(cmd.Root().Writer, "downloading clickhouse %s into %s\n", chdriver.PinnedVersion, cacheDir)

	path := chdriver.BinaryPath(cacheDir)
	if err := removeCachedBinaryIfForced(path, force); err != nil {
		return err
	}

	resolved, err := chdriver.EnsureBinary(ctx, cacheDir)
	if err != nil {
		return fmt.Errorf("downloading clickhouse binary: %w", err)
	}

	fmt.Fprintf(cmd.Root().Writer, "clickhouse %s ready at %s\n", chdriver.PinnedVersion, resolved)
	return nil
}

// removeCachedBinaryIfForced deletes the binary already cached at path when
// force is set, so EnsureBinary's cache-hit short-circuit can't paper over a
// --force request with a stale file. A no-op (not an error) if nothing is
// cached there yet.
func removeCachedBinaryIfForced(path string, force bool) error {
	if !force {
		return nil
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("removing cached binary at %q: %w", path, err)
	}
	return nil
}
