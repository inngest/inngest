package constraintstore

import (
	"errors"
	"fmt"
	"testing"

	"github.com/inngest/inngest/pkg/constraintapi/cluster/clusterfx"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"
)

// TestExitCode checks that a replaced node and a node that cannot follow the
// cluster exit with different codes, and that other errors keep their text.
func TestExitCode(t *testing.T) {
	code := func(err error) int {
		var ec cli.ExitCoder
		require.True(t, errors.As(exitCode(err), &ec), "%v", err)
		return ec.ExitCode()
	}
	require.Equal(t, 3, code(clusterfx.ErrReplaced))
	require.Equal(t, 4, code(fmt.Errorf("%w: refused", clusterfx.ErrIncompatible)))
	require.NotEqual(t, exitReplaced, exitIncompatible)

	other := errors.New("listen failed")
	require.Equal(t, other, exitCode(other))
	require.NoError(t, exitCode(nil))
}
