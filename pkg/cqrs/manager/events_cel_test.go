package manager

import (
	"context"
	"crypto/rand"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/cqrs"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func TestParseExactEventIDCEL(t *testing.T) {
	got, ok := parseExactEventIDCEL(`event.id == "order-123"`)
	require.True(t, ok)
	require.Equal(t, "order-123", got)

	got, ok = parseExactEventIDCEL(`  event.id == "quote\"slash\\"  `)
	require.True(t, ok)
	require.Equal(t, `quote"slash\`, got)

	for _, rejected := range []string{
		`event.name == "app/test"`,
		`event.data.id == "order-123"`,
		`event.id == "a" || event.name == "b"`,
		`event.id != "order-123"`,
		`event.id == 123`,
		`event.id == 'single-quoted'`,
	} {
		_, ok := parseExactEventIDCEL(rejected)
		require.False(t, ok, "expected %q to be rejected", rejected)
	}
}

func TestGetEventsExactExternalEventIDCEL(t *testing.T) {
	ctx := context.Background()
	cm, cleanup := initCQRS(t)
	defer cleanup()

	now := time.Now().UTC().Truncate(time.Millisecond)
	id1 := ulid.MustNew(ulid.Timestamp(now), rand.Reader)
	id2 := ulid.MustNew(ulid.Timestamp(now.Add(time.Millisecond)), rand.Reader)

	require.NoError(t, cm.InsertEvent(ctx, cqrs.Event{
		ID:        id1,
		EventID:   "ext-order-123",
		EventName: "shop/order.created",
		EventData: map[string]any{"k": "v1"},
		EventTS:   now.UnixMilli(),
	}))
	require.NoError(t, cm.InsertEvent(ctx, cqrs.Event{
		ID:        id2,
		EventID:   "ext-order-456",
		EventName: "inngest/function.finished",
		EventData: map[string]any{"k": "v2"},
		EventTS:   now.UnixMilli(),
	}))

	evts, err := cm.GetEvents(ctx, uuid.Nil, uuid.Nil, &cqrs.WorkspaceEventsOpts{
		Limit:                 1,
		Oldest:                time.Unix(0, 0).UTC(),
		Newest:                now.Add(time.Hour),
		CEL:                   `event.id == "ext-order-456"`,
		IncludeInternalEvents: true,
	})
	require.NoError(t, err)
	require.Len(t, evts, 1)
	require.Equal(t, id2, evts[0].ID)

	cnt, err := cm.GetEventsCount(ctx, uuid.Nil, uuid.Nil, cqrs.WorkspaceEventsOpts{
		Limit:                 1,
		Oldest:                time.Unix(0, 0).UTC(),
		Newest:                now.Add(time.Hour),
		CEL:                   `event.id == "ext-order-456"`,
		IncludeInternalEvents: true,
	})
	require.NoError(t, err)
	require.Equal(t, int64(1), cnt)

	// General CEL expressions still require --clickhouse-reads or --duckdb-reads.
	_, err = cm.GetEvents(ctx, uuid.Nil, uuid.Nil, &cqrs.WorkspaceEventsOpts{
		Limit:  10,
		Oldest: time.Unix(0, 0).UTC(),
		Newest: now.Add(time.Hour),
		CEL:    `event.data.k == "v1"`,
	})
	require.ErrorContains(t, err, "--clickhouse-reads")
}
