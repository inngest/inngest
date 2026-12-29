package headers

import (
	"net/http"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/consts"
	"github.com/stretchr/testify/require"
)

func TestRetryAfterSeconds(t *testing.T) {
	// Move well inside a second so that measuring from the start of the
	// current second would schedule the retry visibly early.
	time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(1500 * time.Millisecond)))

	for _, tc := range []struct {
		value string
		want  time.Duration
	}{
		{"5", 5 * time.Second},
		{"60", time.Minute},
		{"1", consts.MinRetryDuration},
	} {
		h := http.Header{}
		h.Set("Retry-After", tc.value)

		before := time.Now().UTC()
		actual := RetryAfter(h)
		after := time.Now().UTC()

		require.NotNil(t, actual, tc.value)
		require.WithinRange(t, *actual, before.Add(tc.want), after.Add(tc.want), tc.value)
	}
}
