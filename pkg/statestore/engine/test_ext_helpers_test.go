package engine_test

import (
	"context"

	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/execution/state"
	execstatestore "github.com/inngest/inngest/pkg/execution/state/statestore"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/statestore"
	"github.com/inngest/inngest/pkg/statestore/engine"
)

var extDeferLimits = statestore.SubRecordLimits{
	MaxCount:    consts.MaxDefersPerRun,
	MaxAggBytes: consts.MaxDeferInputAggregateSize,
}

func extCreate(ctx context.Context, eng *engine.Engine, cs statev2.CreateState) (statev2.State, error) {
	return eng.Create(ctx, cs, execstatestore.RecordKeysForCreate(cs.Metadata.ID, cs.Metadata.Config.Idempotency))
}

func extMigrate(ctx context.Context, eng *engine.Engine, ms statev2.MigrateState) error {
	return eng.Migrate(ctx, ms, execstatestore.RecordKeysForCreate(ms.Metadata.ID, ms.Metadata.Config.Idempotency))
}

func extLookupIdem(ctx context.Context, eng *engine.Engine, id statev2.ID, key string) (*statev2.IdempotencyEntry, error) {
	return execstatestore.NewEngineService(eng).LookupIdempotency(ctx, id, key)
}

func extAcquireClaim(ctx context.Context, eng *engine.Engine, md statev2.Metadata) (statev2.FinalizationClaim, uint64, error) {
	ck := execstatestore.ClaimKeyForMetadata(md)
	lease, err := eng.AcquireLease(ctx, ck)
	if err != nil {
		return statev2.FinalizationClaim{}, 0, err
	}
	if !lease.Acquired {
		return statev2.NewFinalizationClaim(false, nil), 0, nil
	}
	tok := lease.Token
	return statev2.NewFinalizationClaim(true, func(relCtx context.Context) error {
		return eng.ReleaseLease(relCtx, ck, tok)
	}), tok, nil
}

func extClaim(ctx context.Context, eng *engine.Engine, md statev2.Metadata) (statev2.FinalizationClaim, error) {
	c, _, err := extAcquireClaim(ctx, eng, md)
	return c, err
}

func extReleaseClaim(ctx context.Context, eng *engine.Engine, md statev2.Metadata, token uint64) error {
	return eng.ReleaseLease(ctx, execstatestore.ClaimKeyForMetadata(md), token)
}

func extConsumePause(ctx context.Context, eng *engine.Engine, p state.Pause, opts state.ConsumePauseOpts) (state.ConsumePauseResult, error) {
	return execstatestore.NewEngineService(eng).ConsumePause(ctx, p, opts)
}
