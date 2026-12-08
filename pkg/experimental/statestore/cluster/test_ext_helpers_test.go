package cluster_test

import (
	"context"
	"errors"
	"fmt"

	"github.com/inngest/inngest/pkg/execution/state"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore"
	execstatestore "github.com/inngest/inngest/pkg/experimental/statestore/adapters/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
)

func extUnmapCreateErr(err error) error {
	switch {
	case errors.Is(err, state.ErrIdentifierExists):
		return statestore.ErrAlreadyExists
	case errors.Is(err, state.ErrIdentifierTombstone):
		return statestore.ErrTombstoned
	default:
		return err
	}
}

func extSvc(target any) *execstatestore.Service {
	switch t := target.(type) {
	case *execstatestore.Service:
		return t
	case *cluster.Client:
		return execstatestore.New(t)
	case *engine.Engine:
		return execstatestore.NewEngineService(t)
	default:
		panic(fmt.Sprintf("extSvc: unsupported target %T", target))
	}
}

func extCreate(ctx context.Context, target any, cs statev2.CreateState) (statev2.State, error) {
	switch t := target.(type) {
	case *cluster.Client:
		st, err := execstatestore.New(t).Create(ctx, cs)
		return st, extUnmapCreateErr(err)
	case *engine.Engine:
		st, err := execstatestore.NewEngineService(t).Create(ctx, cs)
		return st, extUnmapCreateErr(err)
	case statev2.RunService:
		return t.Create(ctx, cs)
	default:
		panic(fmt.Sprintf("extCreate: unsupported target %T", target))
	}
}

func extMigrate(ctx context.Context, target any, ms statev2.MigrateState) error {
	switch t := target.(type) {
	case *cluster.Client:
		return execstatestore.New(t).Migrate(ctx, ms)
	case *engine.Engine:
		return execstatestore.NewEngineService(t).Migrate(ctx, ms)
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
