package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/domain"
	"github.com/inngest/inngest/pkg/execution/objects"
	"github.com/inngest/inngest/pkg/execution/pauses"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/execution/state"
	"github.com/inngest/inngest/pkg/execution/state/kv/kvredis"
	"github.com/inngest/inngest/pkg/execution/state/redis_state"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/jonboulle/clockwork"
	"github.com/oklog/ulid/v2"
	"github.com/redis/rueidis"
	"github.com/stretchr/testify/require"
)

// withObjectCleanup gives the harness executor a pause manager and an inbox
// store on the harness redis.  without them the cleanup of an instance skips
// the pauses and the inboxes.
func (h *objectHarness) withObjectCleanup(t *testing.T) {
	t.Helper()
	rc, err := rueidis.NewClient(rueidis.ClientOption{
		InitAddress:  []string{h.mr.Addr()},
		DisableCache: true,
	})
	require.NoError(t, err)
	t.Cleanup(rc.Close)
	uc := redis_state.NewUnshardedClient(rc, redis_state.StateDefaultKey, redis_state.QueueDefaultKey)
	h.e.pm = pauses.NewPauseStoreManager(uc)
	h.e.objectInbox = objects.NewInboxStore(kvredis.New(rc, ""))
}

// objectLeftovers is the data that leaveObjectData writes for one object id.
type objectLeftovers struct {
	objectID  ulid.ULID
	pause   state.Pause
	inboxes []objects.Inbox
}

// leaveObjectData writes what the instance of the harness key with objectID
// leaves behind.  that is one inbox pause under the object id, two inboxes
// with one event each, and a subscription index that names both.
func (h *objectHarness) leaveObjectData(t *testing.T, objectID ulid.ULID) objectLeftovers {
	t.Helper()
	id := h.objectID("user-1")
	evt := "app/inbox"
	p := state.Pause{
		ID:          uuid.New(),
		WorkspaceID: h.req.WorkspaceID,
		Identifier: state.PauseIdentifier{
			RunID:      objectID,
			FunctionID: h.req.Function.ID,
			AccountID:  h.req.AccountID,
		},
		Event:   &evt,
		Expires: state.Time(time.Now().Add(consts.MaxWaitForEventTimeout)),
	}
	_, err := h.e.pm.Write(h.ctx, pauses.Index{
		WorkspaceID: h.req.WorkspaceID,
		EventName:   evt,
	}, &p)
	require.NoError(t, err)

	left := objectLeftovers{
		objectID: objectID,
		pause:  p,
	}
	for _, name := range []string{"inbox-1", "inbox-2"} {
		in := objects.Inbox{
			Tenant: id.Tenant,
			ObjectID: objectID,
			Name:   name,
		}
		require.NoError(t, h.e.objectInbox.Push(h.ctx, in, objects.InboxEvent{
			ID:    ulid.Make(),
			Event: json.RawMessage(`{"name":"app/inbox"}`),
		}))
		require.NoError(t, h.e.objectInbox.AddSubscription(h.ctx, in, evt, "", p.ID))
		left.inboxes = append(left.inboxes, in)
	}
	h.requireLeftovers(t, left, true)
	return left
}

// requireLeftovers checks that all of the data in left is there, or that
// none of it is.
func (h *objectHarness) requireLeftovers(t *testing.T, left objectLeftovers, there bool) {
	t.Helper()
	_, err := h.e.pm.PauseByID(h.ctx, pauses.Index{
		WorkspaceID: h.req.WorkspaceID,
		EventName:   *left.pause.Event,
	}, left.pause.ID)
	if there {
		require.NoError(t, err)
	} else {
		require.ErrorIs(t, err, state.ErrPauseNotFound)
	}

	subs, err := h.e.objectInbox.Subscriptions(h.ctx, h.objectID("user-1").Tenant, left.objectID)
	require.NoError(t, err)
	names := objectSubscriptionNames(subs)
	if there {
		require.Equal(t, []string{"inbox-1", "inbox-2"}, names)
	} else {
		require.Empty(t, names)
	}

	for _, in := range left.inboxes {
		evts, err := h.e.objectInbox.Peek(h.ctx, in, 0)
		require.NoError(t, err)
		if there {
			require.Len(t, evts, 1)
		} else {
			require.Empty(t, evts)
		}
	}
}

// loadExpire loads the expiry item of the instance of the harness key with
// objectID.
func (h *objectHarness) loadExpire(t *testing.T, objectID ulid.ULID) (*queue.QueueItem, error) {
	t.Helper()
	jobID := objectExpireJobID(objectID)
	return h.shard.LoadQueueItem(h.ctx, queue.HashID(h.ctx, jobID))
}

// leaseExpire leases the expiry item of the instance of the harness key
// with objectID, the way the queue does while the item runs.
func (h *objectHarness) leaseExpire(t *testing.T, objectID ulid.ULID) *queue.QueueItem {
	t.Helper()
	item, err := h.loadExpire(t, objectID)
	require.NoError(t, err)
	_, err = h.shard.Lease(h.ctx, *item, time.Minute, time.Now())
	require.NoError(t, err)
	return item
}

// objectMetadata returns run metadata of the harness function with no run id.
func (h *objectHarness) objectMetadata() sv2.Metadata {
	return sv2.Metadata{
		ID: sv2.ID{
			FunctionID: h.req.Function.ID,
			Tenant: sv2.Tenant{
				AccountID: h.req.AccountID,
				EnvID:     h.req.WorkspaceID,
				AppID:     h.req.AppID,
			},
		},
	}
}

// expireItem enqueues the expiry item of the instance of the harness key
// with objectID, and loads it back the way the queue hands it to the service.
// an item that is already there is kept.
func (h *objectHarness) expireItem(t *testing.T, objectID ulid.ULID) queue.Item {
	t.Helper()
	require.NoError(t, h.e.enqueueObjectExpire(h.ctx, h.objectMetadata(), h.objectID("user-1"), objectID, time.Now().Add(objects.OpenTTL)))
	loaded, err := h.loadExpire(t, objectID)
	require.NoError(t, err)
	item := loaded.Data
	item.At = time.UnixMilli(loaded.AtMS)
	return item
}

// openThroughRun runs a trigger whose ObjectReturn commits one state.  the
// record and its expiry item are then there the way the first run of a key
// leaves them.  it returns the object id of the record.
func (h *objectHarness) openThroughRun(t *testing.T) ulid.ULID {
	t.Helper()
	d := &objectReturnDriver{
		echo: true,
		ops: []*state.GeneratorOpcode{
			objectReturnOp(t, state.ObjectReturn{
				State: json.RawMessage(`{"n":1}`),
			}),
		},
	}
	id, resp, err := h.runObject(t, d, nil)
	require.NoError(t, err)
	require.Nil(t, resp.Err)
	objectID := h.instanceObjectID(t)
	require.NotEqual(t, id.RunID, objectID)
	_, err = h.loadExpire(t, objectID)
	require.NoError(t, err)
	return objectID
}

// commitDriver returns a driver whose ObjectReturn commits one state on the
// version of the request.
func commitDriver(t *testing.T) *objectReturnDriver {
	return &objectReturnDriver{
		echo: true,
		ops: []*state.GeneratorOpcode{
			objectReturnOp(t, state.ObjectReturn{
				State: json.RawMessage(`{"n":2}`),
			}),
		},
	}
}

// endDriver returns a driver whose ObjectReturn ends the object on the version
// of the request.
func endDriver(t *testing.T) *objectReturnDriver {
	return &objectReturnDriver{
		echo: true,
		ops: []*state.GeneratorOpcode{
			objectReturnOp(t, state.ObjectReturn{
				State: json.RawMessage(`{"done":true}`),
				End:   true,
			}),
		},
	}
}

// requireObjectExpireRecheck checks that err makes the queue run the expiry
// item again at the given time, on any attempt, with no attempt counted.
func requireObjectExpireRecheck(t *testing.T, err error, item queue.Item, at time.Time) {
	t.Helper()
	require.ErrorIs(t, err, errObjectNotExpired)
	require.True(t, queue.ShouldRetry(err, item.GetMaxAttempts()-1, item.GetMaxAttempts()))
	require.True(t, queue.IsAlwaysRetryable(err))
	retry := queue.AsRetryAtError(err)
	require.NotNil(t, retry)
	require.NotNil(t, retry.NextRetryAt())
	require.WithinDuration(t, at, *retry.NextRetryAt(), 5*time.Second)
}

// failingObjectInbox fails the first n clears of a subscription index.
type failingObjectInbox struct {
	objects.InboxStore
	clearFails int
}

var errInboxCrashed = errors.New("inbox store crashed")

func (s *failingObjectInbox) ClearSubscriptions(ctx context.Context, tenant domain.Tenant, objectID ulid.ULID) error {
	if s.clearFails > 0 {
		s.clearFails--
		return errInboxCrashed
	}
	return s.InboxStore.ClearSubscriptions(ctx, tenant, objectID)
}

// failingLoadStore fails every Load.
type failingLoadStore struct {
	objects.Store
}

var errLoadFailed = errors.New("store unavailable")

func (failingLoadStore) Load(context.Context, objects.ID) (objects.Snapshot, error) {
	return objects.Snapshot{}, errLoadFailed
}

// touchingStore touches the record before each Expire, the way a run that
// starts between the load and the delete of an expiry check does.
type touchingStore struct {
	objects.Store
	expiresAt time.Time
}

func (s *touchingStore) Expire(ctx context.Context, snap objects.Snapshot, now time.Time) error {
	if err := s.Store.Touch(ctx, snap.ID, s.expiresAt); err != nil {
		return err
	}
	return s.Store.Expire(ctx, snap, now)
}

// replacingStore ends the record and opens a new one before each Expire,
// the way a trigger that runs between the load and the delete of a check
// does.  opened is the new record.
type replacingStore struct {
	objects.Store
	opened objects.Snapshot
}

func (s *replacingStore) Expire(ctx context.Context, snap objects.Snapshot, now time.Time) error {
	if err := s.Store.End(ctx, snap); err != nil {
		return err
	}
	opened, err := s.Store.Open(ctx, snap.ID)
	if err != nil {
		return err
	}
	s.opened = opened
	return s.Store.Expire(ctx, snap, now)
}

func TestObjectExpireEnqueued(t *testing.T) {
	t.Run("expiry is ready while the function is paused and key queues are enabled", func(t *testing.T) {
		h := newObjectHarness(t,
			queue.WithPartitionPausedGetter(func(context.Context, uuid.UUID) queue.PartitionPausedInfo {
				return queue.PartitionPausedInfo{Paused: true}
			}),
			queue.WithAllowKeyQueues(func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) bool {
				return true
			}),
		)
		h.withObjectCleanup(t)
		id := h.objectID("user-1")
		snap, err := h.store.Open(h.ctx, id)
		require.NoError(t, err)
		expiresAt := time.Now().Add(-2 * objectExpireMargin)
		_, err = h.store.Commit(h.ctx, objects.Commit{
			Base:      snap,
			RunID:     ulid.Make(),
			ExpiresAt: expiresAt,
		})
		require.NoError(t, err)
		left := h.leaveObjectData(t, snap.ObjectID)
		require.NoError(t, h.e.enqueueObjectExpire(h.ctx, h.objectMetadata(), id, snap.ObjectID, expiresAt))

		until := time.Now().Add(time.Second)
		partitions, err := h.shard.PartitionPeek(h.ctx, true, until, 10)
		require.NoError(t, err)
		require.Len(t, partitions, 1)
		require.True(t, partitions[0].IsSystem())
		require.Equal(t, queue.KindObjectExpire, partitions[0].Queue())
		items, err := h.shard.Peek(h.ctx, partitions[0], until, 10)
		require.NoError(t, err)
		require.Len(t, items, 1)
		require.Equal(t, queue.KindObjectExpire, items[0].Data.Kind)
		require.NoError(t, h.e.handleObjectExpire(h.ctx, items[0].Data))
		h.requireLeftovers(t, left, false)
	})

	for _, tt := range []struct {
		name string
		ttl  time.Duration
		// after is how long after the request the item runs.
		after time.Duration
	}{
		{
			name:  "default idle ttl runs after the touch expiry",
			after: consts.DefaultObjectIdleTTL + consts.MaxFunctionTimeout + objectExpireMargin,
		},
		{
			name:  "short idle ttl runs after the open expiry",
			ttl:   time.Hour,
			after: objects.OpenTTL + objectExpireMargin,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newObjectHarness(t)
			h.req.Function.Object.IdleTTL = tt.ttl
			_, run := h.scheduleRun(t, nil)

			start := time.Now()
			_, _, err := h.e.objectRequest(h.ctx, run)
			require.NoError(t, err)
			// the object id is a new id and not the run id.
			objectID := h.instanceObjectID(t)
			require.NotEqual(t, ulid.ULID{}, objectID)
			require.NotEqual(t, run.md.ID.RunID, objectID)

			item, err := h.loadExpire(t, objectID)
			require.NoError(t, err)
			require.Equal(t, queue.KindObjectExpire, item.Data.Kind)
			jobID := fmt.Sprintf("expire:%s", objectID)
			require.Equal(t, queue.HashID(h.ctx, jobID), item.ID)
			require.Equal(t, queue.PayloadObject{
				Key:    "user-1",
				ObjectID: objectID,
			}, item.Data.Payload)
			require.Equal(t, ulid.ULID{}, item.Data.Identifier.RunID)
			require.Equal(t, h.req.Function.ID, item.Data.Identifier.WorkflowID)
			require.Empty(t, item.Data.Semaphores)
			require.Empty(t, item.Data.CustomConcurrencyKeys)
			requireWithin(t, start.Add(tt.after), item.AtMS, 5*time.Second)

			// a retry of the request keeps the item at its time.
			time.Sleep(5 * time.Millisecond)
			_, _, err = h.e.objectRequest(h.ctx, run)
			require.NoError(t, err)
			again, err := h.loadExpire(t, objectID)
			require.NoError(t, err)
			require.Equal(t, item.AtMS, again.AtMS)
		})
	}

	t.Run("a request on an uncommitted record enqueues a missing item", func(t *testing.T) {
		h := newObjectHarness(t)
		// the opening run stopped after the open and before the enqueue.
		h.open(t)
		firstObjectID := h.instanceObjectID(t)
		_, err := h.loadExpire(t, firstObjectID)
		require.ErrorIs(t, err, queue.ErrQueueItemNotFound)

		_, tick := h.scheduleRun(t, h.tick(t))
		_, _, err = h.e.objectRequest(h.ctx, tick)
		require.NoError(t, err)
		_, err = h.loadExpire(t, firstObjectID)
		require.NoError(t, err)
	})

	t.Run("a request on a committed record enqueues nothing", func(t *testing.T) {
		h := newObjectHarness(t)
		objectID := h.openThroughRun(t)
		item, err := h.loadExpire(t, objectID)
		require.NoError(t, err)

		// the item ran and the queue dropped it.
		require.NoError(t, h.shard.Dequeue(h.ctx, *item))
		_, tick := h.scheduleRun(t, h.tick(t))
		_, _, err = h.e.objectRequest(h.ctx, tick)
		require.NoError(t, err)
		_, err = h.loadExpire(t, objectID)
		require.ErrorIs(t, err, queue.ErrQueueItemNotFound)
	})

	t.Run("a commit moves the item to the expiry of the commit", func(t *testing.T) {
		h := newObjectHarness(t)
		// the request puts the item after the touch expiry, the idle ttl
		// plus the longest request.  the commit expiry is the idle ttl.
		objectID := h.openThroughRun(t)
		snap, err := h.store.Load(h.ctx, h.objectID("user-1"))
		require.NoError(t, err)
		item, err := h.loadExpire(t, objectID)
		require.NoError(t, err)
		requireWithin(t, snap.ExpiresAt.Add(objectExpireMargin), item.AtMS, 5*time.Second)
	})

	t.Run("a commit while the item is leased leaves it at its time", func(t *testing.T) {
		h := newObjectHarness(t)
		objectID := h.openThroughRun(t)
		leased := h.leaseExpire(t, objectID)

		_, resp, err := h.runObject(t, commitDriver(t), h.tick(t))
		require.NoError(t, err)
		require.Nil(t, resp.Err)
		snap, err := h.store.Load(h.ctx, h.objectID("user-1"))
		require.NoError(t, err)
		require.Equal(t, int64(2), snap.Counter)
		item, err := h.loadExpire(t, objectID)
		require.NoError(t, err)
		require.Equal(t, leased.AtMS, item.AtMS)
	})

	t.Run("a commit enqueues a missing item", func(t *testing.T) {
		h := newObjectHarness(t)
		objectID := h.openThroughRun(t)
		item, err := h.loadExpire(t, objectID)
		require.NoError(t, err)
		require.NoError(t, h.shard.Dequeue(h.ctx, *item))

		_, resp, err := h.runObject(t, commitDriver(t), h.tick(t))
		require.NoError(t, err)
		require.Nil(t, resp.Err)
		snap, err := h.store.Load(h.ctx, h.objectID("user-1"))
		require.NoError(t, err)
		require.Equal(t, int64(2), snap.Counter)
		again, err := h.loadExpire(t, objectID)
		require.NoError(t, err)
		requireWithin(t, snap.ExpiresAt.Add(objectExpireMargin), again.AtMS, 5*time.Second)
	})
}

func TestHandleObjectExpire(t *testing.T) {
	t.Run("a record that is gone is cleaned up", func(t *testing.T) {
		h := newObjectHarness(t)
		h.withObjectCleanup(t)
		opened, err := h.store.Open(h.ctx, h.objectID("user-1"))
		require.NoError(t, err)
		objectID := opened.ObjectID
		left := h.leaveObjectData(t, objectID)
		// another instance of the same key keeps its data.
		other := h.leaveObjectData(t, ulid.Make())
		item := h.expireItem(t, objectID)

		snap, err := h.store.Load(h.ctx, h.objectID("user-1"))
		require.NoError(t, err)
		require.NoError(t, h.store.End(h.ctx, snap))

		require.NoError(t, h.e.handleObjectExpire(h.ctx, item))
		h.requireLeftovers(t, left, false)
		h.requireLeftovers(t, other, true)

		// a second run of the item finds nothing and is not an error.
		require.NoError(t, h.e.handleObjectExpire(h.ctx, item))
		h.requireLeftovers(t, left, false)
		h.requireLeftovers(t, other, true)
	})

	t.Run("a record that expired is cleaned up", func(t *testing.T) {
		h := newObjectHarness(t)
		h.withObjectCleanup(t)
		opened, err := h.store.Open(h.ctx, h.objectID("user-1"))
		require.NoError(t, err)
		objectID := opened.ObjectID
		left := h.leaveObjectData(t, objectID)
		item := h.expireItem(t, objectID)

		// the record is past its expiry and still in the store.
		h.e.clock = clockwork.NewFakeClockAt(time.Now().Add(objects.OpenTTL + time.Minute))
		_, err = h.store.Load(h.ctx, h.objectID("user-1"))
		require.NoError(t, err)
		require.NoError(t, h.e.handleObjectExpire(h.ctx, item))
		h.requireLeftovers(t, left, false)
		_, err = h.store.Load(h.ctx, h.objectID("user-1"))
		require.ErrorIs(t, err, objects.ErrNotFound)
	})

	t.Run("a record with another object id cleans up the item's object id", func(t *testing.T) {
		h := newObjectHarness(t)
		h.withObjectCleanup(t)
		opened, err := h.store.Open(h.ctx, h.objectID("user-1"))
		require.NoError(t, err)
		objectID := opened.ObjectID
		left := h.leaveObjectData(t, objectID)
		item := h.expireItem(t, objectID)

		// the key ends and a later trigger opens a new instance before the
		// item runs.
		snap, err := h.store.Load(h.ctx, h.objectID("user-1"))
		require.NoError(t, err)
		require.NoError(t, h.store.End(h.ctx, snap))
		fresh, err := h.store.Open(h.ctx, h.objectID("user-1"))
		require.NoError(t, err)
		kept := h.leaveObjectData(t, fresh.ObjectID)

		require.NoError(t, h.e.handleObjectExpire(h.ctx, item))
		h.requireLeftovers(t, left, false)
		h.requireLeftovers(t, kept, true)
		snap, err = h.store.Load(h.ctx, h.objectID("user-1"))
		require.NoError(t, err)
		require.Equal(t, fresh, snap)
	})

	t.Run("a live record runs the item again after its expiry", func(t *testing.T) {
		h := newObjectHarness(t)
		h.withObjectCleanup(t)
		opened, err := h.store.Open(h.ctx, h.objectID("user-1"))
		require.NoError(t, err)
		objectID := opened.ObjectID
		snap, err := h.store.Commit(h.ctx, objects.Commit{
			Base:      opened,
			RunID:     ulid.Make(),
			State:     json.RawMessage(`{}`),
			ExpiresAt: time.Now().Add(3 * time.Hour),
		})
		require.NoError(t, err)
		left := h.leaveObjectData(t, objectID)
		item := h.expireItem(t, objectID)

		err = h.e.handleObjectExpire(h.ctx, item)
		requireObjectExpireRecheck(t, err, item, snap.ExpiresAt.Add(objectExpireMargin))
		h.requireLeftovers(t, left, true)
	})

	t.Run("a touched record runs the item again after the touched expiry", func(t *testing.T) {
		h := newObjectHarness(t)
		h.withObjectCleanup(t)
		opened, err := h.store.Open(h.ctx, h.objectID("user-1"))
		require.NoError(t, err)
		objectID := opened.ObjectID
		touched := time.Now().Add(objects.OpenTTL + 3*time.Hour).UTC()
		require.NoError(t, h.store.Touch(h.ctx, h.objectID("user-1"), touched))
		left := h.leaveObjectData(t, objectID)
		item := h.expireItem(t, objectID)

		// the item runs at the expiry of the open.
		h.e.clock = clockwork.NewFakeClockAt(time.Now().Add(objects.OpenTTL + objectExpireMargin))
		err = h.e.handleObjectExpire(h.ctx, item)
		requireObjectExpireRecheck(t, err, item, touched.Add(objectExpireMargin))
		h.requireLeftovers(t, left, true)
	})

	t.Run("a record touched during the check is checked again", func(t *testing.T) {
		h := newObjectHarness(t)
		h.withObjectCleanup(t)
		opened, err := h.store.Open(h.ctx, h.objectID("user-1"))
		require.NoError(t, err)
		objectID := opened.ObjectID
		left := h.leaveObjectData(t, objectID)
		item := h.expireItem(t, objectID)

		touched := time.Now().Add(objects.OpenTTL + 3*time.Hour).UTC()
		h.e.objects = &touchingStore{
			Store:     h.store,
			expiresAt: touched,
		}
		h.e.clock = clockwork.NewFakeClockAt(time.Now().Add(objects.OpenTTL + objectExpireMargin))
		err = h.e.handleObjectExpire(h.ctx, item)
		requireObjectExpireRecheck(t, err, item, touched.Add(objectExpireMargin))
		h.requireLeftovers(t, left, true)
		snap, err := h.store.Load(h.ctx, h.objectID("user-1"))
		require.NoError(t, err)
		require.Equal(t, objectID, snap.ObjectID)
	})

	t.Run("an error checks again later with no attempt counted", func(t *testing.T) {
		h := newObjectHarness(t)
		opened, err := h.store.Open(h.ctx, h.objectID("user-1"))
		require.NoError(t, err)
		item := h.expireItem(t, opened.ObjectID)
		h.e.objects = failingLoadStore{
			Store: h.store,
		}

		now := time.Now()
		err = h.e.handleObjectExpire(h.ctx, item)
		require.ErrorIs(t, err, errLoadFailed)
		require.True(t, queue.IsAlwaysRetryable(err))
		require.True(t, queue.ShouldRetry(err, item.GetMaxAttempts()-1, item.GetMaxAttempts()))
		retry := queue.AsRetryAtError(err)
		require.NotNil(t, retry)
		require.NotNil(t, retry.NextRetryAt())
		require.WithinDuration(t, now.Add(objectExpireErrorDelay), *retry.NextRetryAt(), 5*time.Second)
	})

	t.Run("no pause manager and no inbox store is not an error", func(t *testing.T) {
		h := newObjectHarness(t)
		item := h.expireItem(t, ulid.Make())
		require.NoError(t, h.e.handleObjectExpire(h.ctx, item))
	})

	t.Run("an item without an object id cleans up nothing", func(t *testing.T) {
		h := newObjectHarness(t)
		h.withObjectCleanup(t)
		objectID := ulid.Make()
		left := h.leaveObjectData(t, objectID)
		item := h.expireItem(t, objectID)
		item.Payload = queue.PayloadObject{
			Key: "user-1",
		}
		require.NoError(t, h.e.handleObjectExpire(h.ctx, item))
		h.requireLeftovers(t, left, true)
	})

	t.Run("bad payload never retries", func(t *testing.T) {
		h := newObjectHarness(t)
		err := h.e.handleObjectExpire(h.ctx, queue.Item{
			Kind:       queue.KindObjectExpire,
			Identifier: state.Identifier{WorkflowID: h.req.Function.ID},
			Payload:    json.RawMessage(`{}`),
		})
		require.Error(t, err)
		require.False(t, queue.ShouldRetry(err, 0, 3))
	})
}

func TestObjectEndCleanup(t *testing.T) {
	t.Run("an end cleans up and dequeues the expiry item", func(t *testing.T) {
		h := newObjectHarness(t)
		h.withObjectCleanup(t)
		objectID := h.openThroughRun(t)
		left := h.leaveObjectData(t, objectID)
		other := h.leaveObjectData(t, ulid.Make())

		_, resp, err := h.runObject(t, endDriver(t), h.tick(t))
		require.NoError(t, err)
		require.Nil(t, resp.Err)
		_, err = h.store.Load(h.ctx, h.objectID("user-1"))
		require.ErrorIs(t, err, objects.ErrNotFound)
		h.requireLeftovers(t, left, false)
		h.requireLeftovers(t, other, true)
		_, err = h.loadExpire(t, objectID)
		require.ErrorIs(t, err, queue.ErrQueueItemNotFound)
	})

	t.Run("a replayed end with the record gone cleans up", func(t *testing.T) {
		h := newObjectHarness(t)
		h.withObjectCleanup(t)
		objectID := h.openThroughRun(t)
		left := h.leaveObjectData(t, objectID)
		h.e.objects = &crashingStore{
			Store:    h.store,
			endFails: 1,
		}

		// the delete lands and the attempt fails before the cleanup.
		id, _, err := h.runObject(t, endDriver(t), h.tick(t))
		require.ErrorIs(t, err, errStoreCrashed)
		_, err = h.store.Load(h.ctx, h.objectID("user-1"))
		require.ErrorIs(t, err, objects.ErrNotFound)
		h.requireLeftovers(t, left, true)
		_, err = h.loadExpire(t, objectID)
		require.NoError(t, err)

		// a later trigger opens a fresh instance before the retry.
		reopened, err := h.store.Open(h.ctx, h.objectID("user-1"))
		require.NoError(t, err)
		kept := h.leaveObjectData(t, reopened.ObjectID)

		resp, err := h.retry(t, id, 1)
		require.NoError(t, err)
		require.Nil(t, resp.Err)
		h.requireRunGone(t, id)
		h.requireLeftovers(t, left, false)
		h.requireLeftovers(t, kept, true)
		_, err = h.loadExpire(t, objectID)
		require.ErrorIs(t, err, queue.ErrQueueItemNotFound)
		fresh, err := h.store.Load(h.ctx, h.objectID("user-1"))
		require.NoError(t, err)
		require.Equal(t, reopened.ObjectID, fresh.ObjectID)
	})

	t.Run("a cleanup error is retried and the retry cleans up", func(t *testing.T) {
		h := newObjectHarness(t)
		h.withObjectCleanup(t)
		objectID := h.openThroughRun(t)
		left := h.leaveObjectData(t, objectID)
		h.e.objectInbox = &failingObjectInbox{
			InboxStore: h.e.objectInbox,
			clearFails: 1,
		}

		id, _, err := h.runObject(t, endDriver(t), h.tick(t))
		require.ErrorIs(t, err, errInboxCrashed)
		require.True(t, queue.ShouldRetry(err, 0, 3))
		// the failed attempt leaves the expiry item in the queue.
		_, err = h.loadExpire(t, objectID)
		require.NoError(t, err)

		resp, err := h.retry(t, id, 1)
		require.NoError(t, err)
		require.Nil(t, resp.Err)
		h.requireRunGone(t, id)
		h.requireLeftovers(t, left, false)
		_, err = h.loadExpire(t, objectID)
		require.ErrorIs(t, err, queue.ErrQueueItemNotFound)
	})

	t.Run("an end conflict cleans up nothing", func(t *testing.T) {
		h := newObjectHarness(t)
		h.withObjectCleanup(t)
		objectID := h.openThroughRun(t)
		left := h.leaveObjectData(t, objectID)

		// the end names version 0 and the record is at version 1.
		d := &objectReturnDriver{
			ops: []*state.GeneratorOpcode{
				objectReturnOp(t, state.ObjectReturn{
					State:   json.RawMessage(`{"done":true}`),
					Version: 0,
					End:     true,
				}),
			},
		}
		id, resp, err := h.runObject(t, d, h.tick(t))
		h.requireObjectFailed(t, id, resp, err, "object state moved under the run")
		snap, err := h.store.Load(h.ctx, h.objectID("user-1"))
		require.NoError(t, err)
		require.Equal(t, objectID, snap.ObjectID)
		h.requireLeftovers(t, left, true)
		_, err = h.loadExpire(t, objectID)
		require.NoError(t, err)
	})
}

func TestServiceObjectExpire(t *testing.T) {
	t.Run("the service run object dispatches an expiry item", func(t *testing.T) {
		h := newObjectHarness(t)
		h.withObjectCleanup(t)
		objectID := ulid.Make()
		left := h.leaveObjectData(t, objectID)
		item := h.expireItem(t, objectID)
		require.Equal(t, queue.KindObjectExpire, item.Kind)
		require.Equal(t, queue.PayloadObject{
			Key:    "user-1",
			ObjectID: objectID,
		}, item.Payload)

		s, _, _ := h.objectService(t, h.req.Function)
		s.exec = h.e
		s.queueProcessor = objectInputProcessor{
			items: []queue.Item{item},
		}
		require.NoError(t, s.Run(h.ctx))
		h.requireLeftovers(t, left, false)
	})

	t.Run("a check again is not an unexpected error", func(t *testing.T) {
		h := newObjectHarness(t)
		snap, err := h.store.Open(h.ctx, h.objectID("user-1"))
		require.NoError(t, err)
		item := h.expireItem(t, snap.ObjectID)
		s, _, _ := h.objectService(t, h.req.Function)
		s.exec = h.e

		err = s.handleObjectExpire(h.ctx, item)
		requireObjectExpireRecheck(t, err, item, snap.ExpiresAt.Add(objectExpireMargin))
		require.False(t, s.isUnexpectedRunError(err))
	})

	t.Run("an executor that is not the built-in one fails the item", func(t *testing.T) {
		h := newObjectHarness(t)
		item := h.expireItem(t, ulid.Make())
		s, _, _ := h.objectService(t, h.req.Function)
		err := s.handleObjectExpire(h.ctx, item)
		require.ErrorContains(t, err, "cannot handle object expiry items")
	})

	t.Run("the payload decodes from JSON", func(t *testing.T) {
		objectID := ulid.Make()
		item := queue.Item{}
		raw := fmt.Sprintf(`{"kind":"object-expire","payload":{"key":"user-1","kind":"","object_id":%q}}`, objectID)
		require.NoError(t, json.Unmarshal([]byte(raw), &item))
		require.Equal(t, queue.PayloadObject{
			Key:    "user-1",
			ObjectID: objectID,
		}, item.Payload)
	})
}

// TestCheckObjectInstanceExpired runs the check of a tick whose record is
// expired when the tick arrives.
func TestCheckObjectInstanceExpired(t *testing.T) {
	tickOf := func(objectID ulid.ULID) objects.Input {
		return objects.Input{
			Kind:   objects.InputTick,
			Key:    "user-1",
			ObjectID: objectID,
		}
	}

	t.Run("an expired record is deleted and the tick dropped", func(t *testing.T) {
		h := newObjectHarness(t)
		h.withObjectCleanup(t)
		opened, err := h.store.Open(h.ctx, h.objectID("user-1"))
		require.NoError(t, err)
		left := h.leaveObjectData(t, opened.ObjectID)

		h.e.clock = clockwork.NewFakeClockAt(time.Now().Add(objects.OpenTTL + time.Minute))
		require.ErrorIs(t, h.e.checkObjectInstance(h.ctx, h.req, tickOf(opened.ObjectID)), ErrObjectEnded)
		h.requireLeftovers(t, left, false)
		_, err = h.store.Load(h.ctx, h.objectID("user-1"))
		require.ErrorIs(t, err, objects.ErrNotFound)
	})

	t.Run("a record touched during the check keeps the tick", func(t *testing.T) {
		h := newObjectHarness(t)
		opened, err := h.store.Open(h.ctx, h.objectID("user-1"))
		require.NoError(t, err)
		h.e.objects = &touchingStore{
			Store:     h.store,
			expiresAt: time.Now().Add(objects.OpenTTL + 3*time.Hour).UTC(),
		}

		h.e.clock = clockwork.NewFakeClockAt(time.Now().Add(objects.OpenTTL + time.Minute))
		require.NoError(t, h.e.checkObjectInstance(h.ctx, h.req, tickOf(opened.ObjectID)))
		snap, err := h.store.Load(h.ctx, h.objectID("user-1"))
		require.NoError(t, err)
		require.Equal(t, opened.ObjectID, snap.ObjectID)
	})

	t.Run("a record replaced during the check drops the tick", func(t *testing.T) {
		h := newObjectHarness(t)
		opened, err := h.store.Open(h.ctx, h.objectID("user-1"))
		require.NoError(t, err)
		replacing := &replacingStore{
			Store: h.store,
		}
		h.e.objects = replacing

		h.e.clock = clockwork.NewFakeClockAt(time.Now().Add(objects.OpenTTL + time.Minute))
		require.ErrorIs(t, h.e.checkObjectInstance(h.ctx, h.req, tickOf(opened.ObjectID)), ErrObjectEnded)
		snap, err := h.store.Load(h.ctx, h.objectID("user-1"))
		require.NoError(t, err)
		require.NotEqual(t, opened.ObjectID, snap.ObjectID)
		require.Equal(t, replacing.opened, snap)
	})
}
