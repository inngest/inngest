package sdk

import (
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/inngest"
	"github.com/stretchr/testify/require"
)

func TestSDKFunctionObject(t *testing.T) {
	object := &inngest.Object{
		Kind:    "object",
		Key:     "event.data.id",
		Tick:    30 * time.Second,
		IdleTTL: time.Hour,
	}

	s := SDKFunction{
		Name: "object",
		Triggers: []inngest.Trigger{
			{
				EventTrigger: &inngest.EventTrigger{
					Event: "object/start",
				},
			},
		},
		Object: object,
		Steps: map[string]SDKStep{
			"step": {
				ID:   "step",
				Name: "step",
				Runtime: map[string]any{
					"url": "https://www.example.net/api/inngest",
				},
			},
		},
	}

	fn, err := s.Function()
	require.NoError(t, err)
	require.Equal(t, object, fn.Object)

	s.Object = nil
	fn, err = s.Function()
	require.NoError(t, err)
	require.Nil(t, fn.Object)
}
