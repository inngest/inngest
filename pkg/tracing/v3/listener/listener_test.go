package listener

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSanitizeLogValue(t *testing.T) {
	require.Equal(t, "plain-value", sanitizeLogValue("plain-value"))
	require.Equal(t, "line1line2", sanitizeLogValue("line1\nline2"))
	require.Equal(t, "line1line2line3", sanitizeLogValue("line1\r\nline2\rline3"))
	require.Equal(t, "", sanitizeLogValue("\r\n\n\r"))
}
