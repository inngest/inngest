package service

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStartAllShutdownErrors(t *testing.T) {
	failure := errors.New("database write failed")
	canceled := fmt.Errorf("scan partitions: %w", fmt.Errorf("peek: %w", context.Canceled))
	for _, tc := range []struct {
		name    string
		cancel  bool
		runErr  error
		stopErr error
		want    error
	}{
		{name: "clean shutdown", cancel: true},
		{name: "direct cancellation", cancel: true, runErr: context.Canceled},
		{name: "wrapped cancellation", cancel: true, runErr: canceled},
		{name: "unexpected cancellation", runErr: canceled, want: context.Canceled},
		{name: "run failure during shutdown", cancel: true, runErr: failure, want: failure},
		{name: "wrapped failure during shutdown", cancel: true, runErr: fmt.Errorf("scan: %w", failure), want: failure},
		{name: "joined failure and cancellation", cancel: true, runErr: errors.Join(canceled, failure), want: failure},
		{name: "wrapped joined failure", cancel: true, runErr: fmt.Errorf("scan: %w", errors.Join(canceled, failure)), want: failure},
		{name: "cleanup failure after cancellation", cancel: true, runErr: canceled, stopErr: failure, want: failure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			stopped := false
			var stopContextErr error
			svc := mockserver{
				pre: func(context.Context) error { return nil },
				run: func(context.Context) error {
					if tc.cancel {
						cancel()
					}
					return tc.runErr
				},
				stop: func(ctx context.Context) error {
					stopped = true
					stopContextErr = ctx.Err()
					return tc.stopErr
				},
			}
			err := StartAll(ctx, svc)
			if tc.want == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tc.want)
			}
			require.True(t, stopped, "Stop must run even when Run fails")
			require.NoError(t, stopContextErr, "cleanup needs an uncanceled context")
		})
	}
}
