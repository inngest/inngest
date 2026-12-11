package objects

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/domain"
	"github.com/inngest/inngest/pkg/execution/state/kv/kvredis"
	"github.com/oklog/ulid/v2"
	"github.com/redis/rueidis"
	"github.com/stretchr/testify/require"
)

func newInboxStore(t testing.TB) (InboxStore, *miniredis.Miniredis) {
	t.Helper()
	r := miniredis.RunT(t)
	r.SetTime(time.Now().UTC().Truncate(time.Millisecond))
	rc, err := rueidis.NewClient(rueidis.ClientOption{
		InitAddress:  []string{r.Addr()},
		DisableCache: true,
	})
	require.NoError(t, err)
	t.Cleanup(rc.Close)
	return NewInboxStore(kvredis.New(rc, "")), r
}

func testInbox() Inbox {
	return Inbox{
		Tenant: testID().Tenant,
		ObjectID: ulid.Make(),
		Name:   "inbox-1",
	}
}

func testEvent(n int) InboxEvent {
	return InboxEvent{
		ID:    ulid.Make(),
		Event: json.RawMessage(fmt.Sprintf(`{"name":"app/test","data":{"n":%d}}`, n)),
	}
}

// onlyKey returns the one redis key in r.  each test writes one inbox.
func onlyKey(t *testing.T, r *miniredis.Miniredis) string {
	t.Helper()
	keys := r.Keys()
	require.Len(t, keys, 1)
	return keys[0]
}

func inboxIDs(t *testing.T, s InboxStore, in Inbox) []ulid.ULID {
	t.Helper()
	got, err := s.Peek(context.Background(), in, 0)
	require.NoError(t, err)
	ids := []ulid.ULID{}
	for _, e := range got {
		ids = append(ids, e.ID)
	}
	return ids
}

func TestInboxPushPeekRemove(t *testing.T) {
	ctx := context.Background()
	s, _ := newInboxStore(t)
	in := testInbox()

	// a missing inbox has no events.
	got, err := s.Peek(ctx, in, 0)
	require.NoError(t, err)
	require.Empty(t, got)
	require.NoError(t, s.Remove(ctx, in, []ulid.ULID{ulid.Make()}))

	var pushed []InboxEvent
	for i := range 5 {
		ev := testEvent(i)
		require.NoError(t, s.Push(ctx, in, ev))
		pushed = append(pushed, ev)
	}

	all, err := s.Peek(ctx, in, 0)
	require.NoError(t, err)
	require.Equal(t, pushed, all)

	first, err := s.Peek(ctx, in, 2)
	require.NoError(t, err)
	require.Equal(t, pushed[:2], first)

	// an event that is pushed again before it is read is in the inbox once.
	require.NoError(t, s.Push(ctx, in, pushed[1]))
	require.Len(t, inboxIDs(t, s, in), 5)

	// removing some ids keeps the rest in order.  ids that are gone are
	// ignored.
	require.NoError(t, s.Remove(ctx, in, []ulid.ULID{pushed[3].ID, pushed[0].ID}))
	require.NoError(t, s.Remove(ctx, in, []ulid.ULID{pushed[3].ID, ulid.Make()}))
	require.NoError(t, s.Remove(ctx, in, nil))
	require.Equal(t, []ulid.ULID{pushed[1].ID, pushed[2].ID, pushed[4].ID}, inboxIDs(t, s, in))

	// an event that is pushed again after it was removed goes to the end.
	require.NoError(t, s.Push(ctx, in, pushed[0]))
	require.Equal(t, []ulid.ULID{pushed[1].ID, pushed[2].ID, pushed[4].ID, pushed[0].ID}, inboxIDs(t, s, in))
}

func TestInboxEventBytes(t *testing.T) {
	ctx := context.Background()
	s, _ := newInboxStore(t)
	in := testInbox()

	// the stored bytes are the pushed bytes, with white space and HTML
	// characters as they were.
	ev := InboxEvent{
		ID:    ulid.Make(),
		Event: json.RawMessage("{ \"data\" : {\"html\": \"<a href=\\\"x\\\">&</a>\"},\n \"n\": 1 }"),
	}
	require.NoError(t, s.Push(ctx, in, ev))
	got, err := s.Peek(ctx, in, 0)
	require.NoError(t, err)
	require.Equal(t, []InboxEvent{ev}, got)
}

func TestInboxCountCap(t *testing.T) {
	ctx := context.Background()
	s, _ := newInboxStore(t)
	in := testInbox()

	var first InboxEvent
	for i := range consts.MaxObjectInboxEvents {
		ev := testEvent(i)
		if i == 0 {
			first = ev
		}
		require.NoError(t, s.Push(ctx, in, ev))
	}
	require.ErrorIs(t, s.Push(ctx, in, testEvent(99)), ErrInboxFull)

	// an event that is already in a full inbox is not an error.
	require.NoError(t, s.Push(ctx, in, first))
	require.Len(t, inboxIDs(t, s, in), consts.MaxObjectInboxEvents)

	// a remove makes room for one more event.
	require.NoError(t, s.Remove(ctx, in, []ulid.ULID{first.ID}))
	require.NoError(t, s.Push(ctx, in, testEvent(100)))
	require.ErrorIs(t, s.Push(ctx, in, testEvent(101)), ErrInboxFull)
}

func TestInboxByteCap(t *testing.T) {
	ctx := context.Background()
	s, _ := newInboxStore(t)
	in := testInbox()

	// count events of this size are exactly MaxObjectInboxSize.
	const count = 4
	const size = consts.MaxObjectInboxSize / count
	big := func() InboxEvent {
		return InboxEvent{
			ID:    ulid.Make(),
			Event: json.RawMessage(`"` + strings.Repeat("a", size-2) + `"`),
		}
	}
	small := func() InboxEvent {
		return InboxEvent{
			ID:    ulid.Make(),
			Event: json.RawMessage(`1`),
		}
	}
	first := big()
	require.NoError(t, s.Push(ctx, in, first))
	for range count - 1 {
		require.NoError(t, s.Push(ctx, in, big()))
	}
	require.ErrorIs(t, s.Push(ctx, in, big()), ErrInboxFull)
	require.ErrorIs(t, s.Push(ctx, in, small()), ErrInboxFull)
	require.Len(t, inboxIDs(t, s, in), count)

	// a remove gives the bytes of the event back.
	require.NoError(t, s.Remove(ctx, in, []ulid.ULID{first.ID}))
	require.NoError(t, s.Push(ctx, in, big()))
	require.ErrorIs(t, s.Push(ctx, in, small()), ErrInboxFull)
}

func TestInboxDelete(t *testing.T) {
	ctx := context.Background()
	s, r := newInboxStore(t)
	in := testInbox()

	// a missing inbox is not an error.
	require.NoError(t, s.Delete(ctx, in))

	require.NoError(t, s.Push(ctx, in, testEvent(1)))
	require.Len(t, r.Keys(), 1)
	require.NoError(t, s.Delete(ctx, in))
	st, err := s.Stat(ctx, in)
	require.NoError(t, err)
	require.Equal(t, InboxStat{}, st)
	require.Empty(t, inboxIDs(t, s, in))

	// a push after a delete starts a new inbox.
	ev := testEvent(2)
	require.NoError(t, s.Push(ctx, in, ev))
	require.Equal(t, []ulid.ULID{ev.ID}, inboxIDs(t, s, in))

	// the deletion tombstone expires cleanly.
	require.NoError(t, s.Delete(ctx, in))
	r.FastForward(time.Hour)
	require.Empty(t, r.Keys())
}

func TestInboxTTL(t *testing.T) {
	ctx := context.Background()
	s, r := newInboxStore(t)
	in := testInbox()

	ev := testEvent(1)
	require.NoError(t, s.Push(ctx, in, ev))
	key := onlyKey(t, r)
	require.Equal(t, InboxTTL, r.TTL(key))

	r.FastForward(time.Hour)
	kept := testEvent(2)
	require.NoError(t, s.Push(ctx, in, kept))
	require.Equal(t, InboxTTL, r.TTL(key))

	r.FastForward(time.Hour)
	require.NoError(t, s.Remove(ctx, in, []ulid.ULID{ev.ID}))
	require.Equal(t, InboxTTL, r.TTL(key))

	// a push and a remove that write nothing leave the ttl as it is.
	r.FastForward(time.Hour)
	require.NoError(t, s.Push(ctx, in, kept))
	require.NoError(t, s.Remove(ctx, in, []ulid.ULID{ulid.Make()}))
	require.Equal(t, InboxTTL-time.Hour, r.TTL(key))
}

func TestInboxKey(t *testing.T) {
	ctx := context.Background()
	s, _ := newInboxStore(t)
	in := testInbox()

	k, err := in.kvKey()
	require.NoError(t, err)
	require.NoError(t, k.Validate())
	require.Equal(t, InboxNamespace, k.Namespace)
	require.Equal(t, in.Tenant, k.Tenant)
	require.Len(t, k.Key, 32)

	// a name that is not a valid kv key part still gives a valid key.
	odd := in
	odd.Name = "inbox / with spaces and ünïcode " + strings.Repeat("x", 100)
	oddKey, err := odd.kvKey()
	require.NoError(t, err)
	require.NoError(t, oddKey.Validate())

	otherLoop := in
	otherLoop.ObjectID = ulid.Make()
	name := in
	name.Name = "inbox-2"
	otherTenant := in
	otherTenant.Tenant = domain.NewTenant(uuid.New(), uuid.New())

	require.NoError(t, s.Push(ctx, in, testEvent(1)))
	for _, other := range []Inbox{otherLoop, name, otherTenant, odd} {
		otherKey, err := other.kvKey()
		require.NoError(t, err)
		require.NotEqual(t, k, otherKey)
		require.Empty(t, inboxIDs(t, s, other))
	}

	// an inbox does not share a key with the instance record.
	require.NotEqual(t, testID().kvKey(), k)
}

func TestInboxInvalid(t *testing.T) {
	ctx := context.Background()
	s, r := newInboxStore(t)
	in := testInbox()

	noName := in
	noName.Name = ""
	noObjectID := in
	noObjectID.ObjectID = ulid.ULID{}
	for _, tc := range []struct {
		in   Inbox
		want error
	}{
		{
			in:   noName,
			want: ErrEmptyInboxName,
		},
		{
			in:   noObjectID,
			want: ErrNoObjectID,
		},
	} {
		require.ErrorIs(t, s.Push(ctx, tc.in, testEvent(1)), tc.want)
		_, err := s.Peek(ctx, tc.in, 0)
		require.ErrorIs(t, err, tc.want)
		require.ErrorIs(t, s.Remove(ctx, tc.in, []ulid.ULID{ulid.Make()}), tc.want)
		require.ErrorIs(t, s.Delete(ctx, tc.in), tc.want)
	}

	noID := testEvent(1)
	noID.ID = ulid.ULID{}
	require.ErrorIs(t, s.Push(ctx, in, noID), ErrInvalidInboxEvent)
	for _, raw := range []json.RawMessage{nil, {}, json.RawMessage(`{bad`)} {
		ev := InboxEvent{
			ID:    ulid.Make(),
			Event: raw,
		}
		require.ErrorIs(t, s.Push(ctx, in, ev), ErrInvalidInboxEvent)
	}
	require.Empty(t, r.Keys())
}

func TestSubscriptions(t *testing.T) {
	ctx := context.Background()
	s, r := newInboxStore(t)
	in := testInbox()
	tenant, objectID := in.Tenant, in.ObjectID
	named := func(name string) Inbox {
		out := in
		out.Name = name
		return out
	}
	odd := "inbox / with spaces and ünïcode " + strings.Repeat("x", 100)

	// a missing index has no names.
	names, err := s.Subscriptions(ctx, tenant, objectID)
	require.NoError(t, err)
	require.Empty(t, names)
	require.NoError(t, s.RemoveSubscription(ctx, in))
	require.NoError(t, s.ClearSubscriptions(ctx, tenant, objectID))

	// a name that is added again is in the index once, and the names keep
	// the order they were added.
	pauseIDs := map[string]uuid.UUID{}
	for _, name := range []string{"inbox-1", "inbox-2", odd} {
		pauseIDs[name] = uuid.New()
		require.NoError(t, s.AddSubscription(ctx, named(name), "app/"+name, "async.data.n > 1", pauseIDs[name]))
	}
	// a name that is added again keeps its first entry.
	require.NoError(t, s.AddSubscription(ctx, named("inbox-1"), "app/other", "", uuid.New()))
	names, err = s.Subscriptions(ctx, tenant, objectID)
	require.NoError(t, err)
	require.Equal(t, []Subscription{
		{
			Name:    "inbox-1",
			Event:   "app/inbox-1",
			If:      "async.data.n > 1",
			PauseID: pauseIDs["inbox-1"],
		},
		{
			Name:    "inbox-2",
			Event:   "app/inbox-2",
			If:      "async.data.n > 1",
			PauseID: pauseIDs["inbox-2"],
		},
		{
			Name:    odd,
			Event:   "app/" + odd,
			If:      "async.data.n > 1",
			PauseID: pauseIDs[odd],
		},
	}, names)
	key := onlyKey(t, r)
	require.Equal(t, InboxTTL, r.TTL(key))

	// a remove takes out one name and a name that is gone is ignored.
	require.NoError(t, s.RemoveSubscription(ctx, named("inbox-2")))
	require.NoError(t, s.RemoveSubscription(ctx, named("inbox-2")))
	names, err = s.Subscriptions(ctx, tenant, objectID)
	require.NoError(t, err)
	require.Equal(t, []string{"inbox-1", odd}, subscriptionNames(names))

	// the index is not an inbox, so the inbox of a name has no events.
	require.Empty(t, inboxIDs(t, s, in))

	require.NoError(t, s.ClearSubscriptions(ctx, tenant, objectID))
	names, err = s.Subscriptions(ctx, tenant, objectID)
	require.NoError(t, err)
	require.Empty(t, names)
	r.FastForward(time.Hour)
	require.Empty(t, r.Keys())
}

func TestSubscriptionsTTL(t *testing.T) {
	ctx := context.Background()
	s, r := newInboxStore(t)
	in := testInbox()

	require.NoError(t, s.AddSubscription(ctx, in, "app/inbox", "", uuid.New()))
	key := onlyKey(t, r)
	require.Equal(t, InboxTTL, r.TTL(key))

	r.FastForward(time.Hour)
	other := in
	other.Name = "inbox-2"
	require.NoError(t, s.AddSubscription(ctx, other, "app/inbox", "", uuid.New()))
	require.Equal(t, InboxTTL, r.TTL(key))

	r.FastForward(time.Hour)
	require.NoError(t, s.RemoveSubscription(ctx, other))
	require.Equal(t, InboxTTL, r.TTL(key))
}

// TestSubscriptionsIsolated checks that the index of one instance does not
// read or change the index of another loop id or tenant.
func TestSubscriptionsIsolated(t *testing.T) {
	ctx := context.Background()
	s, _ := newInboxStore(t)
	in := testInbox()

	otherLoop := in
	otherLoop.ObjectID = ulid.Make()
	otherTenant := in
	otherTenant.Tenant = domain.NewTenant(uuid.New(), uuid.New())
	others := []Inbox{otherLoop, otherTenant}

	require.NoError(t, s.AddSubscription(ctx, in, "app/inbox", "", uuid.New()))
	for _, other := range others {
		names, err := s.Subscriptions(ctx, other.Tenant, other.ObjectID)
		require.NoError(t, err)
		require.Empty(t, names)
		require.NoError(t, s.AddSubscription(ctx, other, "app/inbox", "", uuid.New()))
	}

	require.NoError(t, s.RemoveSubscription(ctx, otherLoop))
	require.NoError(t, s.ClearSubscriptions(ctx, otherTenant.Tenant, otherTenant.ObjectID))
	names, err := s.Subscriptions(ctx, in.Tenant, in.ObjectID)
	require.NoError(t, err)
	require.Equal(t, []string{in.Name}, subscriptionNames(names))

	// the index of an instance does not share a key with its inboxes or its
	// record.
	idx, err := subscriptionsKey(in.Tenant, in.ObjectID)
	require.NoError(t, err)
	require.NoError(t, idx.Validate())
	require.Equal(t, SubscriptionNamespace, idx.Namespace)
	inboxKey, err := in.kvKey()
	require.NoError(t, err)
	require.NotEqual(t, inboxKey, idx)
	require.NotEqual(t, testID().kvKey(), idx)
}

func TestSubscriptionsInvalid(t *testing.T) {
	ctx := context.Background()
	s, r := newInboxStore(t)
	in := testInbox()

	noName := in
	noName.Name = ""
	require.ErrorIs(t, s.AddSubscription(ctx, noName, "app/inbox", "", uuid.New()), ErrEmptyInboxName)
	require.ErrorIs(t, s.RemoveSubscription(ctx, noName), ErrEmptyInboxName)

	noObjectID := in
	noObjectID.ObjectID = ulid.ULID{}
	require.ErrorIs(t, s.AddSubscription(ctx, noObjectID, "app/inbox", "", uuid.New()), ErrNoObjectID)
	require.ErrorIs(t, s.RemoveSubscription(ctx, noObjectID), ErrNoObjectID)
	_, err := s.Subscriptions(ctx, in.Tenant, ulid.ULID{})
	require.ErrorIs(t, err, ErrNoObjectID)
	require.ErrorIs(t, s.ClearSubscriptions(ctx, in.Tenant, ulid.ULID{}), ErrNoObjectID)
	require.Empty(t, r.Keys())
}

// TestInboxConcurrentPush checks that a burst of pushes to one inbox fills
// it to consts.MaxObjectInboxEvents and that every other push gets
// ErrInboxFull.
func TestInboxConcurrentPush(t *testing.T) {
	ctx := context.Background()
	s, _ := newInboxStore(t)
	in := testInbox()

	const pushers = 2 * consts.MaxObjectInboxEvents
	events := make([]InboxEvent, pushers)
	errs := make([]error, pushers)
	for i := range events {
		events[i] = testEvent(i)
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range pushers {
		wg.Go(func() {
			<-start
			errs[i] = s.Push(ctx, in, events[i])
		})
	}
	close(start)
	wg.Wait()

	added := map[ulid.ULID]bool{}
	full := 0
	for i, err := range errs {
		switch {
		case err == nil:
			added[events[i].ID] = true
		case errors.Is(err, ErrInboxFull):
			full++
		default:
			t.Fatalf("push %d: %v", i, err)
		}
	}
	require.Len(t, added, consts.MaxObjectInboxEvents)
	require.Equal(t, pushers-consts.MaxObjectInboxEvents, full)

	got := inboxIDs(t, s, in)
	require.Len(t, got, consts.MaxObjectInboxEvents)
	for _, id := range got {
		require.True(t, added[id], "event %s is in the inbox but its push failed", id)
	}
}

// subscriptionNames returns the names of subs, in order.
func subscriptionNames(subs []Subscription) []string {
	names := make([]string, len(subs))
	for i, sub := range subs {
		names[i] = sub.Name
	}
	return names
}

func TestInboxStatAndPeekUpTo(t *testing.T) {
	ctx := context.Background()
	s, _ := newInboxStore(t)
	in := testInbox()

	st, err := s.Stat(ctx, in)
	require.NoError(t, err)
	require.Equal(t, InboxStat{}, st)

	got, err := s.PeekUpTo(ctx, in, 100, 0)
	require.NoError(t, err)
	require.Empty(t, got)

	ev1, ev2, ev3 := testEvent(1), testEvent(2), testEvent(3)
	require.NoError(t, s.Push(ctx, in, ev1))
	require.NoError(t, s.Push(ctx, in, ev2))

	st12, err := s.Stat(ctx, in)
	require.NoError(t, err)
	require.Equal(t, 2, st12.Count)
	require.Equal(t, int64(len(ev1.Event)+len(ev2.Event)), st12.Bytes)
	require.Greater(t, st12.LastSeq, uint64(0))

	// Push ev3 after capturing st12.LastSeq.
	require.NoError(t, s.Push(ctx, in, ev3))

	bounded, err := s.PeekUpTo(ctx, in, st12.LastSeq, 0)
	require.NoError(t, err)
	require.Equal(t, []InboxEvent{ev1, ev2}, bounded)

	limited, err := s.PeekUpTo(ctx, in, st12.LastSeq, 1)
	require.NoError(t, err)
	require.Equal(t, []InboxEvent{ev1}, limited)

	zero, err := s.PeekUpTo(ctx, in, 0, 0)
	require.NoError(t, err)
	require.Empty(t, zero)

	bad := in
	bad.Name = ""
	_, err = s.Stat(ctx, bad)
	require.ErrorIs(t, err, ErrEmptyInboxName)
	_, err = s.PeekUpTo(ctx, bad, st12.LastSeq, 0)
	require.ErrorIs(t, err, ErrEmptyInboxName)
}

func TestInboxSnapshot(t *testing.T) {
	ctx := context.Background()
	s, r := newInboxStore(t)
	in := testInbox()
	tenant, objectID := in.Tenant, in.ObjectID
	runID := ulid.Make()

	_, err := s.LoadSnapshot(ctx, tenant, runID)
	require.ErrorIs(t, err, ErrSnapshotNotFound)
	require.NoError(t, s.DeleteSnapshot(ctx, tenant, runID))

	first := InboxSnapshot{
		ObjectID: objectID,
		Inboxes: map[string]InboxWatermark{
			"orders": {Count: 2, MaxSeq: 100},
		},
	}
	saved, err := s.SaveSnapshot(ctx, tenant, runID, first)
	require.NoError(t, err)
	require.Equal(t, first, saved)

	key := onlyKey(t, r)
	require.Equal(t, InboxTTL, r.TTL(key))

	// a second SaveSnapshot for the same run keeps and returns the first one.
	second := InboxSnapshot{
		ObjectID: objectID,
		Inboxes: map[string]InboxWatermark{
			"orders": {Count: 3, MaxSeq: 101},
		},
	}
	saved, err = s.SaveSnapshot(ctx, tenant, runID, second)
	require.NoError(t, err)
	require.Equal(t, first, saved)

	loaded, err := s.LoadSnapshot(ctx, tenant, runID)
	require.NoError(t, err)
	require.Equal(t, first, loaded)

	require.NoError(t, s.DeleteSnapshot(ctx, tenant, runID))
	_, err = s.LoadSnapshot(ctx, tenant, runID)
	require.ErrorIs(t, err, ErrSnapshotNotFound)
	r.FastForward(time.Hour)
	require.Empty(t, r.Keys())
}
