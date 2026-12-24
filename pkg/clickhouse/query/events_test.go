package query

import (
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/cqrs"
	"github.com/inngest/inngest/pkg/event"
	tracingv3 "github.com/inngest/inngest/pkg/tracing/v3"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func TestGetEventsByInternalIDs(t *testing.T) {
	accountID, envID, srcUUID := uuid.New(), uuid.New(), uuid.New()
	m, ins := newTestManager(t, nil, accountID, envID)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	id1 := ulid.MustNew(ulid.Timestamp(now), rand.Reader)
	id2 := ulid.MustNew(ulid.Timestamp(now.Add(time.Millisecond)), rand.Reader)
	srcStr := srcUUID.String()

	require.NoError(t, ins.InsertEvents(ctx, []tracingv3.Event{
		{
			AccountID: accountID, EnvID: envID, InternalID: id1,
			ReceivedAt: now, Source: "test",
			EventID: "ext-1", EventName: "test/one", EventData: json.RawMessage(`{"k":"v"}`),
			EventV: "1", EventTS: now,
		},
		{
			AccountID: accountID, EnvID: envID, InternalID: id2,
			ReceivedAt: now.Add(time.Millisecond), Source: "key", SourceID: &srcStr,
			EventID: "ext-2", EventName: "test/two", EventData: json.RawMessage(`{"n":2}`),
			EventV: "2", EventTS: now.Add(time.Millisecond),
		},
	}))

	evts, err := m.GetEventsByInternalIDs(ctx, []ulid.ULID{id1, id2})
	require.NoError(t, err)
	require.Len(t, evts, 2)

	byID := map[ulid.ULID]*cqrs.Event{}
	for _, e := range evts {
		byID[e.GetInternalID()] = e
	}
	require.Equal(t, "test/one", byID[id1].EventName)
	require.Equal(t, accountID, byID[id1].AccountID)
	require.Equal(t, envID, byID[id1].WorkspaceID)
	require.Equal(t, map[string]any{"k": "v"}, byID[id1].EventData)
	require.Nil(t, byID[id1].SourceID)
	require.Equal(t, now.UnixMilli(), byID[id1].EventTS)
	require.WithinDuration(t, now, byID[id1].ReceivedAt, time.Millisecond)

	require.NotNil(t, byID[id2].SourceID)
	require.Equal(t, srcUUID, *byID[id2].SourceID)

	// Empty input
	empty, err := m.GetEventsByInternalIDs(ctx, nil)
	require.NoError(t, err)
	require.Empty(t, empty)

	// Single-ID lookup hit and sql.ErrNoRows miss.
	single, err := m.GetEventByInternalID(ctx, id1)
	require.NoError(t, err)
	require.Equal(t, "test/one", single.EventName)
	require.Equal(t, id1, single.GetInternalID())

	missing := ulid.MustNew(ulid.Timestamp(now.Add(2*time.Millisecond)), rand.Reader)
	_, err = m.GetEventByInternalID(ctx, missing)
	require.ErrorIs(t, err, sql.ErrNoRows)
}

func TestGetEventsByInternalIDsErrorsOnNonObjectEventData(t *testing.T) {
	accountID, envID := uuid.New(), uuid.New()
	m, ins := newTestManager(t, nil, accountID, envID)
	ctx := t.Context()

	id := ulid.MustNew(ulid.Now(), rand.Reader)
	now := time.Now().UTC().Truncate(time.Millisecond)
	require.NoError(t, ins.InsertEvents(ctx, []tracingv3.Event{{
		AccountID: accountID, EnvID: envID, InternalID: id,
		ReceivedAt: now, Source: "test", EventID: "ext", EventName: "test/bad",
		EventData: json.RawMessage(`[1,2,3]`), EventTS: now,
	}}))

	_, err := m.GetEventsByInternalIDs(ctx, []ulid.ULID{id})
	require.Error(t, err)
}

func TestGetEventsFiltersCountAndCursor(t *testing.T) {
	accountID, envID, otherAccount := uuid.New(), uuid.New(), uuid.New()
	m, ins := newTestManager(t, nil, accountID, envID)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)

	seed := func(acct uuid.UUID, name string, ts time.Time) ulid.ULID {
		id := ulid.MustNew(ulid.Timestamp(ts), rand.Reader)
		require.NoError(t, ins.InsertEvents(ctx, []tracingv3.Event{{
			AccountID: acct, EnvID: envID, InternalID: id,
			ReceivedAt: ts, Source: "test", EventID: id.String(), EventName: name,
			EventData: json.RawMessage(`{}`), EventV: "1", EventTS: ts,
		}}))
		return id
	}

	id1 := seed(accountID, "app/one", now.Add(-3*time.Second))
	id2 := seed(accountID, "app/two", now.Add(-2*time.Second))
	seed(accountID, "inngest/function.finished", now.Add(-time.Second))
	seed(otherAccount, "app/one", now.Add(-time.Second))

	// Default excludes internal inngest/* events and other accounts.
	evts, err := m.GetEvents(ctx, accountID, envID, &cqrs.WorkspaceEventsOpts{Limit: 10})
	require.NoError(t, err)
	require.Len(t, evts, 2)
	require.Equal(t, id2, evts[0].ID)
	require.Equal(t, id1, evts[1].ID)

	// Cursor paginates to older events.
	evts, err = m.GetEvents(ctx, accountID, envID, &cqrs.WorkspaceEventsOpts{Limit: 10, Cursor: &id2})
	require.NoError(t, err)
	require.Len(t, evts, 1)
	require.Equal(t, id1, evts[0].ID)

	// Names filter.
	evts, err = m.GetEvents(ctx, accountID, envID, &cqrs.WorkspaceEventsOpts{Limit: 10, Names: []string{"app/one"}})
	require.NoError(t, err)
	require.Len(t, evts, 1)
	require.Equal(t, "app/one", evts[0].EventName)

	// IncludeInternalEvents = true.
	evts, err = m.GetEvents(ctx, accountID, envID, &cqrs.WorkspaceEventsOpts{Limit: 10, IncludeInternalEvents: true})
	require.NoError(t, err)
	require.Len(t, evts, 3)

	// GetEventsCount matches filters and ignores cursor.
	count, err := m.GetEventsCount(ctx, accountID, envID, cqrs.WorkspaceEventsOpts{Limit: 10})
	require.NoError(t, err)
	require.Equal(t, int64(2), count)

	count, err = m.GetEventsCount(ctx, accountID, envID, cqrs.WorkspaceEventsOpts{Limit: 10, Names: []string{"app/one"}})
	require.NoError(t, err)
	require.Equal(t, int64(1), count)

	count, err = m.GetEventsCount(ctx, accountID, envID, cqrs.WorkspaceEventsOpts{Limit: 10, Cursor: &id2})
	require.NoError(t, err)
	require.Equal(t, int64(2), count, "cursor must not affect total count")
}

func TestEventsCELMissingFields(t *testing.T) {
	accountID, envID := uuid.New(), uuid.New()
	m, ins := newTestManager(t, nil, accountID, envID)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	evts := []struct{ id, name, v string }{
		1: {"", "a", ""},
		2: {"id-2", "a", "1"},
		3: {"id-3", "", "2"},
	}
	ids := make([]ulid.ULID, len(evts))
	batch := make([]tracingv3.Event, 0, len(evts)-1)
	for i := 1; i < len(evts); i++ {
		ts := now.Add(time.Duration(i) * time.Millisecond)
		ids[i] = ulid.MustNew(ulid.Timestamp(ts), rand.Reader)
		batch = append(batch, tracingv3.Event{
			AccountID: accountID, EnvID: envID, InternalID: ids[i],
			ReceivedAt: now, Source: "test", EventID: evts[i].id, EventName: evts[i].name,
			EventData: json.RawMessage(`{}`), EventV: evts[i].v, EventTS: now,
		})
	}
	require.NoError(t, ins.InsertEvents(ctx, batch))

	tests := []struct {
		cel  string
		want []int
	}{
		{`event.v != ""`, []int{1, 2, 3}},
		{`event.v != "1"`, []int{1, 3}},
		{`event.v == "1"`, []int{2}},
		{`event.v == ""`, []int{}},
		{`event.v == null`, []int{1}},
		{`event.v != null`, []int{2, 3}},
		{`event.id == ""`, []int{1}},
		{`event.id != "id-2"`, []int{1, 3}},
		{`event.name == ""`, []int{3}},
		{`event.data != null`, []int{1, 2, 3}},
		{`event.ts > 0`, []int{1, 2, 3}},
	}
	for _, test := range tests {
		t.Run(test.cel, func(t *testing.T) {
			res, err := m.GetEvents(ctx, accountID, envID, &cqrs.WorkspaceEventsOpts{
				Limit: 10, Newest: now.Add(time.Minute), Oldest: now.Add(-time.Minute),
				IncludeInternalEvents: true, CEL: test.cel,
			})
			require.NoError(t, err)
			got := map[ulid.ULID]bool{}
			for _, e := range res {
				got[e.ID] = true
			}
			want := map[ulid.ULID]bool{}
			for _, i := range test.want {
				want[ids[i]] = true
			}
			for i := 1; i < len(evts); i++ {
				e := event.Event{ID: evts[i].id, Name: evts[i].name, Version: evts[i].v, Timestamp: now.UnixMilli(), Data: map[string]any{}}
				require.Equal(t, want[ids[i]], goEventMatches(t, test.cel, e), "event %d", i)
			}
			require.Equal(t, want, got)
		})
	}
}

func TestGetEventsCELMatchesExpressionSemantics(t *testing.T) {
	accountID, envID := uuid.New(), uuid.New()
	m, ins := newTestManager(t, nil, accountID, envID)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	tag := uuid.NewString()
	evts := []struct {
		name string
		data string
	}{
		1: {"x", fmt.Sprintf(`{"tag":%q,"a":1,"b":2}`, tag)},
		2: {"x", fmt.Sprintf(`{"tag":%q,"a":1,"b":3}`, tag)},
		3: {"y", fmt.Sprintf(`{"tag":%q,"a":"1","b":2}`, tag)},
		4: {"y", fmt.Sprintf(`{"tag":%q,"a":true,"c":"true"}`, tag)},
		5: {"z", fmt.Sprintf(`{"tag":%q,"a":-1,"a.b":"x","s":"xyz","list":[1,2]}`, tag)},
		6: {"xa", fmt.Sprintf(`{"tag":%q,"a":1,"b":1}`, tag)},
	}
	ids := make([]ulid.ULID, len(evts))
	batch := make([]tracingv3.Event, 0, len(evts)-1)
	for i := 1; i < len(evts); i++ {
		ts := now.Add(time.Duration(i) * time.Millisecond)
		ids[i] = ulid.MustNew(ulid.Timestamp(ts), rand.Reader)
		batch = append(batch, tracingv3.Event{
			AccountID: accountID, EnvID: envID, InternalID: ids[i],
			ReceivedAt: now, Source: "test", EventID: fmt.Sprintf("evt-%d", i), EventName: evts[i].name,
			EventData: json.RawMessage(evts[i].data), EventV: "", EventTS: now,
		})
	}
	require.NoError(t, ins.InsertEvents(ctx, batch))

	tests := []struct {
		cel  string
		want []int
	}{
		{`!(event.data.a == 1 && event.data.b == 2)`, []int{2, 3, 4, 5, 6}},
		{`!(event.data.a == "x" || event.data.b == 2)`, []int{2, 4, 5, 6}},
		{`event.data.a == event.data.b`, []int{6}},
		{`event.data.list == [1, 2]`, []int{5}},
		{`event.data.list != [1, 2]`, []int{1, 2, 3, 4, 6}},
		{`event.data.list == []`, []int{}},
		{`event.data.a == b"x"`, []int{}},
		{`event.v == null && event.data.a == -1`, []int{5}},
		{`event.v == null && event.data.a in [1, 2]`, []int{1, 2, 6}},
		{`event.v == null && event.data["a.b"] == "x"`, []int{5}},
		{`event.v == null && event.name.startsWith("x")`, []int{1, 2, 6}},
		{`event.v == null && event.data.s.contains("y")`, []int{5}},
		{`event.v == null && size(event.data.list) > 1`, []int{5}},
		{`event.foo == 2`, []int{}},
		{`event.data.a == 1 || event.foo == 2`, []int{1, 2, 6}},
		{`event.data.a == 1`, []int{1, 2, 6}},
		{`event.data.a == true`, []int{4}},
		{`event.data.c == true`, []int{}},
		{`event.data.a != 1`, []int{3, 4, 5}},
		{`event.data.b == null`, []int{4, 5}},
		{`event.name != "x"`, []int{3, 4, 5, 6}},
		{`event.id == 1`, []int{}},
	}

	for _, test := range tests {
		t.Run(test.cel, func(t *testing.T) {
			want := []string{}
			for i := len(test.want) - 1; i >= 0; i-- {
				want = append(want, ids[test.want[i]].String())
			}
			eventIDs := func(res []*cqrs.Event) []string {
				out := []string{}
				for _, e := range res {
					out = append(out, e.ID.String())
				}
				return out
			}

			opts := &cqrs.WorkspaceEventsOpts{
				Limit: 1, Newest: now.Add(time.Minute), Oldest: now.Add(-time.Minute),
				IncludeInternalEvents: true, CEL: test.cel,
			}
			got := []string{}
			for range evts {
				res, err := m.GetEvents(ctx, accountID, envID, opts)
				require.NoError(t, err)
				if len(res) == 0 {
					break
				}
				got = append(got, eventIDs(res)...)
				opts.Cursor = &res[len(res)-1].ID
			}
			require.Equal(t, want, got)

			count, err := m.GetEventsCount(ctx, accountID, envID, cqrs.WorkspaceEventsOpts{
				Limit: 1, Newest: now.Add(time.Minute), Oldest: now.Add(-time.Minute),
				IncludeInternalEvents: true, CEL: test.cel,
			})
			require.NoError(t, err)
			require.EqualValues(t, len(test.want), count)

			// Scope GetEventsByExpressions to this test's unique tag so parallel/other tests don't leak in.
			byExpr, err := m.GetEventsByExpressions(ctx, []string{
				fmt.Sprintf(`event.data.tag == %q`, tag), test.cel,
			})
			require.NoError(t, err)
			gotByExpr := map[string]bool{}
			for _, id := range eventIDs(byExpr) {
				gotByExpr[id] = true
			}
			wantByExpr := map[string]bool{}
			for _, id := range want {
				wantByExpr[id] = true
			}
			require.Equal(t, wantByExpr, gotByExpr)
		})
	}
}

func TestGetEventsCELStreamsPastNonMatchingCandidates(t *testing.T) {
	accountID, envID := uuid.New(), uuid.New()
	m, ins := newTestManager(t, nil, accountID, envID)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	tag := uuid.NewString()
	const total = 3 * celMinCandidateBatch

	ids := make([]ulid.ULID, total)
	batch := make([]tracingv3.Event, total)
	for i := range total {
		ts := now.Add(time.Duration(i) * time.Millisecond)
		ids[i] = ulid.MustNew(ulid.Timestamp(ts), rand.Reader)
		batch[i] = tracingv3.Event{
			AccountID: accountID, EnvID: envID, InternalID: ids[i],
			ReceivedAt: now, Source: "test", EventID: fmt.Sprintf("evt-%d", i), EventName: "x",
			EventData: json.RawMessage(fmt.Sprintf(`{"tag":%q,"a":%d}`, tag, i%100)),
			EventV: "", EventTS: now,
		}
	}
	require.NoError(t, ins.InsertEvents(ctx, batch))

	cel := `event.data.a != 1 && event.data.a != 2 && !(event.data.a != 0 || event.name != "x")`
	want := []string{}
	for i := total - 1; i >= 0; i-- {
		if i%100 == 0 {
			want = append(want, ids[i].String())
		}
	}

	opts := &cqrs.WorkspaceEventsOpts{
		Limit: 2, Newest: now.Add(time.Minute), Oldest: now.Add(-time.Minute),
		IncludeInternalEvents: true, CEL: cel,
	}
	got := []string{}
	for range total {
		res, err := m.GetEvents(ctx, accountID, envID, opts)
		require.NoError(t, err)
		for _, e := range res {
			got = append(got, e.ID.String())
		}
		if len(res) < opts.Limit {
			break
		}
		opts.Cursor = &res[len(res)-1].ID
	}
	require.Equal(t, want, got)

	count, err := m.GetEventsCount(ctx, accountID, envID, cqrs.WorkspaceEventsOpts{
		Limit: 2, Newest: now.Add(time.Minute), Oldest: now.Add(-time.Minute),
		IncludeInternalEvents: true, CEL: cel,
	})
	require.NoError(t, err)
	require.EqualValues(t, len(want), count)

	byExpr, err := m.GetEventsByExpressions(ctx, []string{
		fmt.Sprintf(`event.data.tag == %q`, tag), cel,
	})
	require.NoError(t, err)
	require.Len(t, byExpr, len(want))
}

func TestGetEventsByInternalIDsPartitionPruningAndMultiTenant(t *testing.T) {
	acct1, env1 := uuid.New(), uuid.New()
	acct2, env2 := uuid.New(), uuid.New()
	m1, ins := newTestManager(t, nil, acct1, env1)
	m2, _ := newTestManager(t, nil, acct2, env2)
	ctx := t.Context()

	// Two events across different weekly partitions (2 weeks apart) and different tenants,
	// plus a third event whose received_at is shifted 12h earlier than its ULID timestamp
	// (testing the ±1 day clock-skew slack across a potential week boundary).
	week1 := time.Date(2026, 3, 2, 0, 30, 0, 0, time.UTC) // Monday 00:30 UTC
	week3 := week1.AddDate(0, 0, 14)

	idWeek1 := ulid.MustNew(ulid.Timestamp(week1), rand.Reader)
	idWeek3 := ulid.MustNew(ulid.Timestamp(week3), rand.Reader)
	idSkewed := ulid.MustNew(ulid.Timestamp(week1), rand.Reader) // ULID in week1, received_at 12h earlier (prior Sunday -> previous week!)
	idMissing := ulid.MustNew(ulid.Timestamp(week3), rand.Reader)

	require.NoError(t, ins.InsertEvents(ctx, []tracingv3.Event{
		{
			AccountID: acct1, EnvID: env1, InternalID: idWeek1,
			ReceivedAt: week1, Source: "test", EventID: "w1", EventName: "prune/w1",
			EventData: json.RawMessage(`{"w":1}`), EventTS: week1,
		},
		{
			AccountID: acct2, EnvID: env2, InternalID: idWeek3,
			ReceivedAt: week3, Source: "test", EventID: "w3", EventName: "prune/w3",
			EventData: json.RawMessage(`{"w":3}`), EventTS: week3,
		},
		{
			AccountID: acct1, EnvID: env1, InternalID: idSkewed,
			ReceivedAt: week1.Add(-12 * time.Hour), Source: "test", EventID: "skew", EventName: "prune/skew",
			EventData: json.RawMessage(`{"skew":true}`), EventTS: week1.Add(-12 * time.Hour),
		},
	}))

	// Tenant 1 only sees its own events (never tenant 2's idWeek3).
	evts1, err := m1.GetEventsByInternalIDs(ctx, []ulid.ULID{idWeek1, idWeek3, idSkewed, idMissing})
	require.NoError(t, err)
	require.Len(t, evts1, 2)

	byID := map[ulid.ULID]*cqrs.Event{}
	for _, e := range evts1 {
		byID[e.ID] = e
	}
	require.Equal(t, acct1, byID[idWeek1].AccountID)
	require.Equal(t, "prune/w1", byID[idWeek1].EventName)
	require.Equal(t, "prune/skew", byID[idSkewed].EventName)
	require.NotContains(t, byID, idWeek3)

	// Tenant 2 only sees idWeek3 (never tenant 1's events).
	evts2, err := m2.GetEventsByInternalIDs(ctx, []ulid.ULID{idWeek1, idWeek3, idSkewed, idMissing})
	require.NoError(t, err)
	require.Len(t, evts2, 1)
	require.Equal(t, acct2, evts2[0].AccountID)
	require.Equal(t, idWeek3, evts2[0].ID)
	require.Equal(t, "prune/w3", evts2[0].EventName)

	// Missing-only lookup returns empty slice.
	none, err := m1.GetEventsByInternalIDs(ctx, []ulid.ULID{idMissing})
	require.NoError(t, err)
	require.Empty(t, none)
}

func TestGetEventsByExpressionsOrderingAndCap(t *testing.T) {
	accountID, envID := uuid.New(), uuid.New()
	m, ins := newTestManager(t, nil, accountID, envID)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	tag := uuid.NewString()

	// Insert 5 events with identical received_at to verify deterministic
	// (received_at DESC, internal_id DESC) ordering and maxEventsByExprScan cap.
	ids := make([]ulid.ULID, 5)
	batch := make([]tracingv3.Event, 5)
	for i := range 5 {
		ts := now.Add(time.Duration(i) * time.Millisecond)
		ids[i] = ulid.MustNew(ulid.Timestamp(ts), rand.Reader)
		batch[i] = tracingv3.Event{
			AccountID: accountID, EnvID: envID, InternalID: ids[i],
			ReceivedAt: now, Source: "test", EventID: fmt.Sprintf("ord-%d", i), EventName: "ord/test",
			EventData: json.RawMessage(fmt.Sprintf(`{"tag":%q,"i":%d}`, tag, i)),
			EventTS:   now,
		}
	}
	require.NoError(t, ins.InsertEvents(ctx, batch))

	orig := maxEventsByExprScan
	t.Cleanup(func() { maxEventsByExprScan = orig })

	// Exact boundary (5 <= 5) succeeds in deterministic (received_at DESC, internal_id DESC) order.
	maxEventsByExprScan = 5
	got, err := m.GetEventsByExpressions(ctx, []string{fmt.Sprintf(`event.data.tag == %q`, tag)})
	require.NoError(t, err)
	require.Len(t, got, 5)
	require.Equal(t, ids[4], got[0].ID)
	require.Equal(t, ids[3], got[1].ID)
	require.Equal(t, ids[2], got[2].ID)

	// Exceeding the scan cap returns ErrCELScanLimitExceeded instead of silently truncating.
	maxEventsByExprScan = 3
	_, err = m.GetEventsByExpressions(ctx, []string{fmt.Sprintf(`event.data.tag == %q`, tag)})
	require.ErrorIs(t, err, ErrCELScanLimitExceeded)
}

func TestGetEventsSharedInternalIDPaginationAndOmitEventData(t *testing.T) {
	accountID, envID := uuid.New(), uuid.New()
	m, ins := newTestManager(t, nil, accountID, envID)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)

	sharedID := ulid.MustNew(ulid.Timestamp(now), rand.Reader)
	olderID := ulid.MustNew(ulid.Timestamp(now.Add(-time.Second)), rand.Reader)

	// Insert two distinct event_name rows sharing one seeded internal_id plus an
	// older distinct event.
	require.NoError(t, ins.InsertEvents(ctx, []tracingv3.Event{
		{
			AccountID: accountID, EnvID: envID, InternalID: sharedID,
			ReceivedAt: now, Source: "test", EventID: "seed-1", EventName: "dup/alpha",
			EventData: json.RawMessage(`{"which":"alpha"}`), EventTS: now,
		},
		{
			AccountID: accountID, EnvID: envID, InternalID: sharedID,
			ReceivedAt: now.Add(time.Millisecond), Source: "test", EventID: "seed-1", EventName: "dup/beta",
			EventData: json.RawMessage(`{"which":"beta"}`), EventTS: now,
		},
		{
			AccountID: accountID, EnvID: envID, InternalID: olderID,
			ReceivedAt: now.Add(-time.Second), Source: "test", EventID: "older-1", EventName: "dup/older",
			EventData: json.RawMessage(`{"which":"older"}`), EventTS: now.Add(-time.Second),
		},
	}))

	baseOpts := cqrs.WorkspaceEventsOpts{
		Oldest:                now.Add(-time.Minute),
		Newest:                now.Add(time.Minute),
		IncludeInternalEvents: true,
		Limit:                 1,
	}

	// Count and cursor pagination must agree and never drop rows across page boundaries.
	total, err := m.GetEventsCount(ctx, accountID, envID, baseOpts)
	require.NoError(t, err)
	require.EqualValues(t, 2, total)

	page1, err := m.GetEvents(ctx, accountID, envID, &baseOpts)
	require.NoError(t, err)
	require.Len(t, page1, 1)
	require.Equal(t, sharedID, page1[0].ID)
	require.Equal(t, "dup/beta", page1[0].EventName)

	page2Opts := baseOpts
	page2Opts.Cursor = &page1[0].ID
	page2, err := m.GetEvents(ctx, accountID, envID, &page2Opts)
	require.NoError(t, err)
	require.Len(t, page2, 1)
	require.Equal(t, olderID, page2[0].ID)

	// OmitEventData omits payload on both non-CEL and CEL paths.
	omitOpts := baseOpts
	omitOpts.Limit = 10
	omitOpts.OmitEventData = true
	omitted, err := m.GetEvents(ctx, accountID, envID, &omitOpts)
	require.NoError(t, err)
	require.Len(t, omitted, 2)
	for _, e := range omitted {
		require.Nil(t, e.EventData)
	}

	omitCELOpts := omitOpts
	omitCELOpts.CEL = `event.data.which == "beta"`
	omittedCEL, err := m.GetEvents(ctx, accountID, envID, &omitCELOpts)
	require.NoError(t, err)
	require.Len(t, omittedCEL, 1)
	require.Equal(t, sharedID, omittedCEL[0].ID)
	require.Nil(t, omittedCEL[0].EventData)
}
