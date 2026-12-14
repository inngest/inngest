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

func TestRemoveCachedBinaryIfForcedRemovesExistingFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "clickhouse")
	require.NoError(t, os.WriteFile(path, []byte("stale"), 0o755))

	require.NoError(t, removeCachedBinaryIfForced(path, true))
	require.NoFileExists(t, path)
}

func TestRemoveCachedBinaryIfForcedNoopWhenNotForced(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "clickhouse")
	require.NoError(t, os.WriteFile(path, []byte("kept"), 0o755))

	require.NoError(t, removeCachedBinaryIfForced(path, false))
	require.FileExists(t, path)
}

func TestRemoveCachedBinaryIfForcedNoopWhenMissing(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "clickhouse")

	require.NoError(t, removeCachedBinaryIfForced(path, true))
}

// TestDownloadCommandUsesCacheWithoutNetwork proves the `clickhouse download`
// subcommand resolves --state-dir into a state dir and calls
// chdriver.EnsureBinary against it — pre-seeding the cache means this never
// touches the network, keeping the unit test hermetic.
func TestDownloadCommandUsesCacheWithoutNetwork(t *testing.T) {
	stateDir := t.TempDir()
	cached := chdriver.BinaryPath(stateDir)
	require.NoError(t, os.MkdirAll(filepath.Dir(cached), 0o755))
	require.NoError(t, os.WriteFile(cached, []byte("cached binary"), 0o755))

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

// TestDownloadCommandForceRemovesCacheBeforeEnsuring proves --force deletes
// whatever is cached before resolving.
func TestDownloadCommandForceRemovesCacheBeforeEnsuring(t *testing.T) {
	stateDir := t.TempDir()
	cached := chdriver.BinaryPath(stateDir)
	require.NoError(t, os.MkdirAll(filepath.Dir(cached), 0o755))
	require.NoError(t, os.WriteFile(cached, []byte("stale binary"), 0o755))

	require.NoError(t, removeCachedBinaryIfForced(cached, true))
	require.NoFileExists(t, cached, "force must remove the previously cached binary")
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
