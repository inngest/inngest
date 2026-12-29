package api

import (
	"context"
	"errors"
	"testing"

	"github.com/inngest/inngest/pkg/config"
	"github.com/inngest/inngest/pkg/cqrs"
	"github.com/inngest/inngest/pkg/event"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/pubsub"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

type failingPublisher struct{}

func (failingPublisher) Publish(context.Context, string, pubsub.Message) error {
	return errors.New("unavailable")
}

type pendingEvents struct {
	cqrs.Manager
	ids map[ulid.ULID]struct{}
}

func (p pendingEvents) InsertEvent(_ context.Context, e cqrs.Event) error {
	p.ids[e.ID] = struct{}{}
	return nil
}

func (p pendingEvents) FinishPendingEvent(_ context.Context, id ulid.ULID) error {
	delete(p.ids, id)
	return nil
}

func TestHandleEventReturnsPublishError(t *testing.T) {
	ctx := context.Background()
	c := config.Config{}
	c.EventStream.Service.Concrete = &config.InMemoryMessaging{Topic: "events"}
	events := pendingEvents{ids: map[ulid.ULID]struct{}{}}
	s := &Server{config: c, publisher: failingPublisher{}, log: logger.StdlibLogger(ctx), events: events}

	_, err := s.handleEvent(ctx, &event.Event{Name: "test/event"}, nil)
	require.Error(t, err)
	require.Empty(t, events.ids)
}
