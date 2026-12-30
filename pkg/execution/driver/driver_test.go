package driver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/inngest/inngest/pkg/consts"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/stretchr/testify/require"
)

// marshalStateLoader serves one event and no steps.
type marshalStateLoader struct{}

func (marshalStateLoader) LoadMetadata(context.Context, sv2.ID, ...sv2.LoadMetadataOption) (sv2.Metadata, error) {
	return sv2.Metadata{}, nil
}

func (marshalStateLoader) LoadEvents(context.Context, sv2.ID) ([]json.RawMessage, error) {
	return []json.RawMessage{json.RawMessage(`{"name":"test","data":{}}`)}, nil
}

func (marshalStateLoader) LoadSteps(context.Context, sv2.ID) (map[string]json.RawMessage, error) {
	return map[string]json.RawMessage{}, nil
}

func (marshalStateLoader) LoadStepInputs(context.Context, sv2.ID) (map[string]json.RawMessage, error) {
	return nil, nil
}

func (marshalStateLoader) LoadStepsWithIDs(context.Context, sv2.ID, []string) (map[string]json.RawMessage, error) {
	return nil, nil
}

func (marshalStateLoader) LoadStack(context.Context, sv2.ID) ([]string, error) {
	return nil, nil
}

func (marshalStateLoader) LoadPending(context.Context, sv2.ID) ([]string, error) {
	return nil, nil
}

func (marshalStateLoader) LoadState(context.Context, sv2.ID) (sv2.State, error) {
	return sv2.State{}, nil
}

func (marshalStateLoader) LoadDefers(context.Context, sv2.ID) (map[string]sv2.Defer, error) {
	return nil, nil
}

func (marshalStateLoader) LoadDefersMeta(context.Context, sv2.ID) (map[string]sv2.DeferMeta, error) {
	return nil, nil
}

func TestMarshalV1Object(t *testing.T) {
	md := sv2.Metadata{
		Config: *sv2.InitConfig(&sv2.Config{}),
	}
	step := inngest.Step{
		ID: "step",
	}

	t.Run("object on ctx fills the block", func(t *testing.T) {
		ctx := WithObject(context.Background(), &SDKObjectRequest{
			State:   json.RawMessage(`{"n":1}`),
			Version: 2,
			Key:     "user-1",
			Input: SDKObjectInput{
				Kind: "wake",
				ID:   "soak",
			},
		})
		byt, err := MarshalV1(ctx, marshalStateLoader{}, md, step, 0, "env", 0, 1, "")
		require.NoError(t, err)

		req := SDKRequest{}
		require.NoError(t, json.Unmarshal(byt, &req))
		require.NotNil(t, req.Object)
		require.JSONEq(t, `{"n":1}`, string(req.Object.State))
		require.Equal(t, int64(2), req.Object.Version)
		require.Equal(t, "user-1", req.Object.Key)
		require.Equal(t, SDKObjectInput{
			Kind: "wake",
			ID:   "soak",
		}, req.Object.Input)
	})

	t.Run("offloading keeps the full object state", func(t *testing.T) {
		data, err := json.Marshal(strings.Repeat("x", consts.MaxObjectStateSize-2))
		require.NoError(t, err)
		ctx := WithObject(context.Background(), &SDKObjectRequest{State: data})
		byt, err := MarshalV1(ctx, marshalStateLoader{}, md, step, 0, "env", 0, 1, "")
		require.NoError(t, err)

		req := SDKRequest{}
		require.NoError(t, json.Unmarshal(byt, &req))
		require.True(t, req.UseAPI)
		require.NotNil(t, req.Object)
		require.Equal(t, data, []byte(req.Object.State))
	})

	t.Run("no object on ctx leaves it nil", func(t *testing.T) {
		byt, err := MarshalV1(context.Background(), marshalStateLoader{}, md, step, 0, "env", 0, 1, "")
		require.NoError(t, err)
		require.NotContains(t, string(byt), `"object"`)

		req := SDKRequest{}
		require.NoError(t, json.Unmarshal(byt, &req))
		require.Nil(t, req.Object)
	})
}
