package executor

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/inngest/inngest/pkg/execution/driver"
	"github.com/inngest/inngest/pkg/execution/objects"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/execution/state"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/inngest/inngest/pkg/util/errs"
	"github.com/stretchr/testify/require"
)

// objectDriverV1 records the object block that run puts on the context.  it
// answers with a retryable error, so the run stays open and Execute never
// reaches Finalize.
type objectDriverV1 struct {
	calls int
	seen  *driver.SDKObjectRequest
}

func (d *objectDriverV1) Name() string {
	return "http"
}

func (d *objectDriverV1) Execute(ctx context.Context, _ sv2.StateLoader, _ sv2.Metadata, _ queue.Item, _ inngest.Edge, step inngest.Step, _ int, _ int) (*state.DriverResponse, error) {
	d.calls++
	d.seen = driver.ObjectFromContext(ctx)
	msg := "object driver stub"
	return &state.DriverResponse{
		Step: step,
		Err:  &msg,
	}, nil
}

// objectDriverV2 stands in for the sync driver.  an object run must fail before
// it is called.
type objectDriverV2 struct {
	calls int
}

func (d *objectDriverV2) Name() string {
	return "httpv2"
}

func (d *objectDriverV2) Do(context.Context, sv2.StateLoader, driver.V2RequestOpts) (*state.DriverResponse, errs.UserError, errs.InternalError) {
	d.calls++
	return nil, nil, nil
}

// execute runs the one queued start item of the run through Execute, the
// way the executor service does.
func (h *objectHarness) execute(t *testing.T, id sv2.ID) (*state.DriverResponse, error) {
	t.Helper()
	scope := queue.Scope{
		AccountID:  id.Tenant.AccountID,
		EnvID:      id.Tenant.EnvID,
		FunctionID: id.FunctionID,
	}
	items, err := h.q.ItemsByRunID(h.ctx, h.shard, scope, id.RunID)
	require.NoError(t, err)
	require.Len(t, items, 1)
	item := items[0].Data
	edge, err := queue.GetEdge(item)
	require.NoError(t, err)
	return h.e.Execute(h.ctx, item.Identifier, item, edge.Edge)
}

// openAndCommit opens the instance for a scheduled trigger run and commits
// one state so the next request carries a version above zero.
func (h *objectHarness) openAndCommit(t *testing.T) {
	t.Helper()
	_, firstID := h.open(t)
	snap, err := h.store.Load(h.ctx, h.objectID("user-1"))
	require.NoError(t, err)
	_, err = h.store.Commit(h.ctx, objects.Commit{
		Base:  snap,
		RunID: firstID.RunID,
		State: json.RawMessage(`{"n":1}`),
	})
	require.NoError(t, err)
}

func TestExecuteObjectRequest(t *testing.T) {
	t.Run("async driver sees the object block", func(t *testing.T) {
		h := newObjectHarness(t)
		d := &objectDriverV1{}
		h.e.driverv1 = map[string]driver.DriverV1{
			d.Name(): d,
		}
		h.openAndCommit(t)

		req, id := h.request(h.wake(t, "wake-1"))
		_, _, err := h.e.Schedule(h.ctx, req)
		require.NoError(t, err)

		resp, err := h.execute(t, id)
		require.ErrorContains(t, err, "object driver stub")
		require.NotNil(t, resp)
		require.Equal(t, 1, d.calls)
		require.NotNil(t, d.seen)
		require.JSONEq(t, `{"n":1}`, string(d.seen.State))
		require.Equal(t, int64(1), d.seen.Version)
		require.Equal(t, "user-1", d.seen.Key)
		require.Equal(t, driver.SDKObjectInput{
			Kind: objects.InputWake,
			ID:   "wake-1",
		}, d.seen.Input)
	})

	t.Run("sync driver fails without retry", func(t *testing.T) {
		h := newObjectHarness(t)
		d := &objectDriverV2{}
		h.e.driverv2 = map[string]driver.DriverV2{
			d.Name(): d,
		}
		fn := h.req.Function
		fn.Driver.Metadata = map[string]any{
			"type": "sync",
		}
		h.e.fl = singletonRetryFunctionLoader{fn: &fn}
		h.openAndCommit(t)

		req, id := h.request(h.tick(t))
		_, _, err := h.e.Schedule(h.ctx, req)
		require.NoError(t, err)

		resp, err := h.execute(t, id)
		require.ErrorContains(t, err, "sync endpoint")
		require.False(t, queue.ShouldRetry(err, 0, 3))
		require.Nil(t, resp)
		require.Equal(t, 0, d.calls)
	})
}
