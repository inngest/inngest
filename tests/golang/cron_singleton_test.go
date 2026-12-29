package golang

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngestgo"
	"github.com/inngest/inngestgo/step"
	"github.com/stretchr/testify/require"
)

// A cron tick that arrives while a singleton run is in progress is skipped.  It
// must not start a run later, between two ticks.
func TestCronSingletonSkip(t *testing.T) {
	t.Parallel()
	r := require.New(t)

	inngestClient, server, registerFuncs := NewSDKHandler(t, randomSuffix("cron-singleton"))
	defer server.Close()

	var (
		mu     sync.Mutex
		seen   = map[string]bool{}
		starts []time.Time
	)

	_, err := inngestgo.CreateFunction(
		inngestClient,
		inngestgo.FunctionOpts{
			ID:        "cron-singleton-skip",
			Singleton: &inngestgo.ConfigSingleton{Mode: enums.SingletonModeSkip},
		},
		inngestgo.CronTrigger("* * * * *"),
		func(ctx context.Context, input inngestgo.Input[any]) (any, error) {
			mu.Lock()
			if !seen[input.InputCtx.RunID] {
				seen[input.InputCtx.RunID] = true
				starts = append(starts, time.Now())
			}
			mu.Unlock()
			// Still running when the next tick arrives.
			step.Sleep(ctx, "busy", 65*time.Second)
			return nil, nil
		},
	)
	r.NoError(err)
	registerFuncs()

	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(starts)
	}
	r.Eventually(func() bool { return count() >= 2 }, 200*time.Second, time.Second)

	mu.Lock()
	defer mu.Unlock()
	// The tick after the first one is skipped, so the second run belongs to the
	// tick two minutes after the first.
	r.WithinDuration(starts[0].Add(2*time.Minute), starts[1], 15*time.Second)
}
