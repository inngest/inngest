package resolvers

// THIS CODE IS A STARTING POINT ONLY. IT WILL NOT BE UPDATED WITH SCHEMA CHANGES.

import (
	"database/sql"

	"github.com/inngest/inngest/pkg/api"
	chdriver "github.com/inngest/inngest/pkg/clickhouse/driver"
	"github.com/inngest/inngest/pkg/coreapi/generated"
	"github.com/inngest/inngest/pkg/cqrs"
	"github.com/inngest/inngest/pkg/execution"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/execution/runner"
	"github.com/inngest/inngest/pkg/history_reader"
)

type Resolver struct {
	Data          cqrs.Manager
	HistoryReader history_reader.Reader
	Runner        runner.Runner
	QueueReader   queue.RunQueueReader
	EventHandler  api.EventHandler
	Executor      execution.Executor
	ServerKind    string

	// DuckDB is the dual-write DuckDB connection Query.insights
	// executes against — nil unless --duckdb dual-write started
	// successfully, matching devserver.go's setupDualWrite. Unlike Data
	// (which always has a working non-DuckDB implementation to fall back
	// to), Query.insights has no fallback: a nil DuckDB means the
	// field errors instead of resolving.
	DuckDB *sql.DB

	// ClickHouse is the dual-write ClickHouse driver handle Query.insights
	// and Query.session* execute against when --clickhouse dual-write is
	// enabled — nil unless --clickhouse dual-write started successfully.
	ClickHouse *chdriver.Handle

	// LocalSigningKey is the key used to sign events for self-hosted services.
	LocalSigningKey string

	// RequireKeys defines whether event and signing keys are required for the
	// server to function. If this is true and signing keys are not defined,
	// the server will still boot but core actions such as syncing, runs, and
	// ingesting events will not work.
	RequireKeys bool
}

// Query returns generated.QueryResolver implementation.
func (r *Resolver) Query() generated.QueryResolver { return &queryResolver{r} }

func (r *Resolver) Mutation() generated.MutationResolver { return &mutationResolver{r} }

func (r *Resolver) Event() generated.EventResolver { return &eventResolver{r} }

func (r *Resolver) FunctionRun() generated.FunctionRunResolver { return &functionRunResolver{r} }

func (r *Resolver) FunctionRunV2() generated.FunctionRunV2Resolver { return &functionRunV2Resolver{r} }

func (r *Resolver) App() generated.AppResolver { return &appResolver{r} }

func (r *Resolver) Function() generated.FunctionResolver { return &functionResolver{r} }

func (r *Resolver) StreamItem() generated.StreamItemResolver { return &streamItemResolver{r} }

func (r *Resolver) RunsV2Connection() generated.RunsV2ConnectionResolver {
	return &runsV2ConnResolver{r}
}

func (r *Resolver) ConnectV1WorkerConnection() generated.ConnectV1WorkerConnectionResolver {
	return &connectV1workerConnectionConnResolver{r}
}

func (r *Resolver) ConnectV1WorkerConnectionsConnection() generated.ConnectV1WorkerConnectionsConnectionResolver {
	return &connectV1workerConnectionResolver{r}
}

func (r *Resolver) EventsConnection() generated.EventsConnectionResolver {
	return &eventsConnectionResolver{r}
}

func (r *Resolver) SessionRunsConnection() generated.SessionRunsConnectionResolver {
	return &sessionRunsConnResolver{r}
}

func (r *Resolver) EventV2() generated.EventV2Resolver {
	return &eventV2Resolver{r}
}

func (r *Resolver) RunDefer() generated.RunDeferResolver {
	return &runDeferResolver{r}
}

func (r *Resolver) RunDeferredFrom() generated.RunDeferredFromResolver {
	return &runDeferredFromResolver{r}
}

func (r *Resolver) RunInvokedFrom() generated.RunInvokedFromResolver {
	return &runInvokedFromResolver{r}
}

type mutationResolver struct{ *Resolver }
type queryResolver struct{ *Resolver }
type eventResolver struct{ *Resolver }
type appResolver struct{ *Resolver }

type functionRunResolver struct{ *Resolver }
type functionRunV2Resolver struct{ *Resolver }
type connectV1workerConnectionConnResolver struct{ *Resolver }
type connectV1workerConnectionResolver struct{ *Resolver }
type functionResolver struct{ *Resolver }
type streamItemResolver struct{ *Resolver }
type runsV2ConnResolver struct{ *Resolver }
type eventsConnectionResolver struct{ *Resolver }
type sessionRunsConnResolver struct{ *Resolver }
type runDeferResolver struct{ *Resolver }
type runDeferredFromResolver struct{ *Resolver }
type runInvokedFromResolver struct{ *Resolver }

type eventV2Resolver struct{ *Resolver }
