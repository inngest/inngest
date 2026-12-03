package cluster_test

import (
	"context"
	"fmt"

	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/execution/state"
	execstatestore "github.com/inngest/inngest/pkg/execution/state/statestore"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/statestore"
	"github.com/inngest/inngest/pkg/statestore/cluster"
	"github.com/inngest/inngest/pkg/statestore/engine"
)

var extDeferLimits = statestore.SubRecordLimits{
	MaxCount:    consts.MaxDefersPerRun,
	MaxAggBytes: consts.MaxDeferInputAggregateSize,
}

type extKeyedBackend interface {
	Create(ctx context.Context, s statev2.CreateState, keys statestore.RecordKeys) (statev2.State, error)
	Migrate(ctx context.Context, s statev2.MigrateState, keys statestore.RecordKeys) error
}

func extCreate(ctx context.Context, target any, cs statev2.CreateState) (statev2.State, error) {
	switch t := target.(type) {
	case extKeyedBackend:
		return t.Create(ctx, cs, execstatestore.RecordKeysForCreate(cs.Metadata.ID, cs.Metadata.Config.Idempotency))
	case statev2.RunService:
		return t.Create(ctx, cs)
	default:
		panic(fmt.Sprintf("extCreate: unsupported target %T", target))
	}
}

func extMigrate(ctx context.Context, target any, ms statev2.MigrateState) error {
	switch t := target.(type) {
	case extKeyedBackend:
		return t.Migrate(ctx, ms, execstatestore.RecordKeysForCreate(ms.Metadata.ID, ms.Metadata.Config.Idempotency))
	case statev2.RunService:
		return t.Migrate(ctx, ms)
	default:
		panic(fmt.Sprintf("extMigrate: unsupported target %T", target))
	}
}

func extLookupIdem(ctx context.Context, target any, id statev2.ID, key string) (*statev2.IdempotencyEntry, error) {
	switch t := target.(type) {
	case *cluster.Client:
		return execstatestore.New(t).LookupIdempotency(ctx, id, key)
	case *engine.Engine:
		return execstatestore.NewEngineService(t).LookupIdempotency(ctx, id, key)
	case statev2.RunService:
		return t.LookupIdempotency(ctx, id, key)
	default:
		panic(fmt.Sprintf("extLookupIdem: unsupported target %T", target))
	}
}

func extClaim(ctx context.Context, target any, md statev2.Metadata) (statev2.FinalizationClaim, error) {
	switch t := target.(type) {
	case *cluster.Client:
		return execstatestore.New(t).ClaimFinalization(ctx, md)
	case *engine.Engine:
		return execstatestore.NewEngineService(t).ClaimFinalization(ctx, md)
	case statev2.FinalizationClaimAdapter:
		return t.ClaimFinalization(ctx, md)
	default:
		panic(fmt.Sprintf("extClaim: unsupported target %T", target))
	}
}

func extConsumePause(ctx context.Context, target any, p state.Pause, opts state.ConsumePauseOpts) (state.ConsumePauseResult, error) {
	switch t := target.(type) {
	case *cluster.Client:
		return execstatestore.New(t).ConsumePause(ctx, p, opts)
	case *engine.Engine:
		return execstatestore.NewEngineService(t).ConsumePause(ctx, p, opts)
	case statev2.RunService:
		return t.ConsumePause(ctx, p, opts)
	default:
		panic(fmt.Sprintf("extConsumePause: unsupported target %T", target))
	}
}
