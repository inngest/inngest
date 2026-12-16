package admin_test

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/adapters/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/admin"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func TestRunRPCAttribution(t *testing.T) {
	tc := newTestTCPCluster(t, 2, 2, 1, 1, 0, nil)
	ctx := context.Background()
	addr := tc.nodes["n1"].addr
	svc := statestore.New(tc.storeClient)
	id := statev2.ID{
		RunID:      ulid.Make(),
		FunctionID: uuid.New(),
		Tenant:     statev2.Tenant{AccountID: uuid.New(), AppID: uuid.New()},
	}
	md := statev2.Metadata{ID: id}
	events := []json.RawMessage{json.RawMessage(`{"name":"test/evt"}`)}
	_, err := svc.Create(ctx, statev2.CreateState{Metadata: md, Events: events})
	require.NoError(t, err)
	require.NoError(t, svc.Migrate(ctx, statev2.MigrateState{Metadata: md, Events: events}))
	ok, err := svc.Exists(ctx, id)
	require.NoError(t, err)
	require.True(t, ok)
	_, err = svc.LoadMetadata(ctx, id)
	require.NoError(t, err)
	require.NoError(t, svc.SavePending(ctx, id, []string{"step"}))
	_, err = svc.SaveStep(ctx, id, "step", []byte(`{"ok":true}`))
	require.NoError(t, err)
	_, err = svc.LoadStepsWithIDs(ctx, id, []string{"step"})
	require.NoError(t, err)
	require.NoError(t, svc.UpdateMetadata(ctx, id, statev2.MutableConfig{RequestVersion: 2}))
	require.NoError(t, svc.IncrementMetadataSize(ctx, id, 1))
	_, err = svc.SaveInboxMessage(ctx, id, statev2.InboxMessage{Inbox: "x", StepID: "msg", Value: []byte(`{}`)})
	require.NoError(t, err)
	require.NoError(t, svc.SaveRejectedDefer(ctx, id, "fn", "defer"))
	require.NoError(t, svc.Delete(ctx, id))
	_, err = svc.LoadMetadata(ctx, id)
	require.Error(t, err)

	account := id.Tenant.AccountID.String()
	res, err := tc.adminClient.InspectTenant(ctx, addr, admin.TenantRequest{Tenant: account, Kind: "run"})
	require.NoError(t, err)
	require.Equal(t, int64(13), res.Summary.TotalOps)
	require.Equal(t, int64(4), res.Summary.TotalReads)
	require.Equal(t, int64(9), res.Summary.TotalWrites)
	require.Equal(t, int64(1), res.Summary.TotalErrors)
	require.Len(t, res.Summary.TopHotKeys, 1)
	require.Equal(t, id.RunID.String(), res.Summary.TopHotKeys[0].Key)
	require.Len(t, res.Snapshot.TopFunctionsByOps, 1)
	fn := res.Snapshot.TopFunctionsByOps[0]
	require.Equal(t, id.FunctionID.String(), fn.FunctionID)
	require.Equal(t, account, fn.Tenant)
	require.Equal(t, res.Summary.TotalOps, fn.EstOps)
	require.Equal(t, res.Summary.TotalReadBytes, fn.EstReadBytes)
	require.Equal(t, res.Summary.TotalWriteBytes, fn.EstWriteBytes)
	require.Equal(t, res.Summary.TotalErrors, fn.EstErrors)
	require.Len(t, res.Snapshot.TopAppsByOps, 1)
	require.Equal(t, id.Tenant.AppID.String(), res.Snapshot.TopAppsByOps[0].AppID)
	require.Equal(t, res.Summary.TotalOps, res.Snapshot.TopAppsByOps[0].EstOps)
	var buf bytes.Buffer
	require.NoError(t, admin.RenderTenant(&buf, res, false))
	require.Contains(t, buf.String(), id.FunctionID.String())
	require.Contains(t, buf.String(), id.Tenant.AppID.String())

	md.ID.RunID = ulid.Make()
	md.ID.FunctionID = uuid.New()
	md.Config.Idempotency = "explicit"
	_, err = svc.Create(ctx, statev2.CreateState{Metadata: md, Events: events})
	require.NoError(t, err)
	entry, err := svc.LookupIdempotency(ctx, md.ID, md.Config.Idempotency)
	require.NoError(t, err)
	require.NotNil(t, entry)
	require.Equal(t, md.ID.RunID, entry.RunID)
	lookup, err := tc.adminClient.TopK(ctx, addr, admin.TopKRequest{
		Tenant: account, FunctionID: md.ID.FunctionID.String(), TopN: 1, Kind: "run",
	})
	require.NoError(t, err)
	require.Len(t, lookup.Snapshot.TopFunctionsByOps, 1)
	require.Equal(t, md.ID.FunctionID.String(), lookup.Snapshot.TopFunctionsByOps[0].FunctionID)
	require.Equal(t, int64(1), lookup.Snapshot.TopFunctionsByOps[0].EstOps)
	require.Equal(t, int64(14), lookup.Snapshot.TopTenantsByOps[0].EstOps)

	// the attribution IDs must not change which record the caller reads.
	other := cluster.Attribution{FunctionID: uuid.New()}
	ok, err = tc.storeClient.RecordExists(cluster.WithAttribution(ctx, other), md.ID.RunID)
	require.NoError(t, err)
	require.True(t, ok)
	idem, err := tc.adminClient.InspectTenant(ctx, addr, admin.TenantRequest{Tenant: account, Kind: "idem"})
	require.NoError(t, err)
	require.Len(t, idem.Snapshot.TopFunctionsByOps, 1)
	require.Equal(t, md.ID.FunctionID.String(), idem.Snapshot.TopFunctionsByOps[0].FunctionID)
	require.Equal(t, int64(2), idem.Snapshot.TopFunctionsByOps[0].EstOps)
}
