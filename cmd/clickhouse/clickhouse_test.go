package clickhouse

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	chdriver "github.com/inngest/inngest/pkg/clickhouse/driver"
	"github.com/stretchr/testify/require"
)

// TestDownloadCommandUsesCacheWithoutNetwork proves the `clickhouse download`
// subcommand resolves --state-dir into a state dir and calls
// chdriver.EnsureBinary against it — pre-seeding the cache means this never
// touches the network, keeping the unit test hermetic.
func TestDownloadCommandUsesCacheWithoutNetwork(t *testing.T) {
	stateDir := t.TempDir()
	cached := chdriver.BinaryPath(stateDir)
	require.NoError(t, os.MkdirAll(filepath.Dir(cached), 0o700))
	require.NoError(t, os.WriteFile(cached, []byte("cached binary"), 0o700))

	cmd := Command()
	out := &bytes.Buffer{}
	cmd.Writer = out

	err := cmd.Run(context.Background(), []string{
		"clickhouse", "download",
		"--state-dir", stateDir,
	})
	require.NoError(t, err)
	require.Contains(t, out.String(), fmt.Sprintf("downloading clickhouse %s into %s", chdriver.PinnedVersion, stateDir),
		"must announce the version and destination before resolving the binary")
	require.Contains(t, out.String(), cached)
	require.Contains(t, out.String(), chdriver.PinnedVersion)
}

// TestDownloadCommandForceChecksSafetyBeforeDeleting proves --force delegates
// to EnsureBinaryForce so a symlinked cache dir is rejected without removing
// the target file.
func TestDownloadCommandForceChecksSafetyBeforeDeleting(t *testing.T) {
	stateDir := t.TempDir()
	victimDir := t.TempDir()
	victimBin := filepath.Join(victimDir, "clickhouse")
	require.NoError(t, os.WriteFile(victimBin, []byte("precious"), 0o700))
	require.NoError(t, os.Symlink(victimDir, filepath.Join(stateDir, "bin")))

	cmd := Command()
	out := &bytes.Buffer{}
	cmd.Writer = out

	err := cmd.Run(context.Background(), []string{
		"clickhouse", "download",
		"--state-dir", stateDir,
		"--force",
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "symlink")
	got, readErr := os.ReadFile(victimBin)
	require.NoError(t, readErr)
	require.Equal(t, "precious", string(got))
}

func TestCommandRegistersDownloadSubcommand(t *testing.T) {
	cmd := Command()
	out := &bytes.Buffer{}
	cmd.Writer = out

	err := cmd.Run(context.Background(), []string{"clickhouse", "--help"})
	require.NoError(t, err)
	require.Contains(t, out.String(), "download")
	require.NotContains(t, out.String(), "watch")
}

func TestWatchCommandExitsCleanlyWithoutPipeStdin(t *testing.T) {
	// RunSubprocessSupervisor returns non-zero when stdin is not a pipe (without
	// launching any child binary).
	code := chdriver.RunSubprocessSupervisor(chdriver.SupervisorConfig{
		BinPath:    "/nonexistent/clickhouse",
		ConfigPath: "/nonexistent/config.xml",
	})
	require.Equal(t, 1, code)
}
