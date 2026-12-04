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
	"github.com/inngest/inngest/pkg/execution/loops"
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

// withLoopCleanup gives the harness executor a pause manager and an inbox
// store on the harness redis.  without them the cleanup of an instance skips
// the pauses and the inboxes.
func (h *loopHarness) withLoopCleanup(t *testing.T) {
	t.Helper()
	rc, err := rueidis.NewClient(rueidis.ClientOption{
		InitAddress:  []string{h.mr.Addr()},
		DisableCache: true,
	})
	require.NoError(t, err)
	t.Cleanup(rc.Close)
	uc := redis_state.NewUnshardedClient(rc, redis_state.StateDefaultKey, redis_state.QueueDefaultKey)
	h.e.pm = pauses.NewPauseStoreManager(uc)
	h.e.loopInbox = loops.NewInboxStore(kvredis.New(rc, ""))
}

// loopLeftovers is the data that leaveLoopData writes for one loop id.
type loopLeftovers struct {
	loopID  ulid.ULID
	pause   state.Pause
	inboxes []loops.Inbox
}

// leaveLoopData writes what the instance of the harness key with loopID
// leaves behind.  that is one inbox pause under the loop id, two inboxes
// with one event each, and a subscription index that names both.
func (h *loopHarness) leaveLoopData(t *testing.T, loopID ulid.ULID) loopLeftovers {
	t.Helper()
	id := h.loopID("user-1")
	evt := "app/inbox"
	p := state.Pause{
		ID:          uuid.New(),
		WorkspaceID: h.req.WorkspaceID,
		Identifier: state.PauseIdentifier{
			RunID:      loopID,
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

	left := loopLeftovers{
		loopID: loopID,
		pause:  p,
	}
	for _, name := range []string{"inbox-1", "inbox-2"} {
		in := loops.Inbox{
			Tenant: id.Tenant,
			LoopID: loopID,
			Name:   name,
		}
		require.NoError(t, h.e.loopInbox.Push(h.ctx, in, loops.InboxEvent{
			ID:    ulid.Make(),
			Event: json.RawMessage(`{"name":"app/inbox"}`),
		}))
		require.NoError(t, h.e.loopInbox.AddSubscription(h.ctx, in, evt, "", p.ID))
		left.inboxes = append(left.inboxes, in)
	}
	h.requireLeftovers(t, left, true)
	return left
}

// requireLeftovers checks that all of the data in left is there, or that
// none of it is.
func (h *loopHarness) requireLeftovers(t *testing.T, left loopLeftovers, there bool) {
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

	subs, err := h.e.loopInbox.Subscriptions(h.ctx, h.loopID("user-1").Tenant, left.loopID)
	require.NoError(t, err)
	names := loopSubscriptionNames(subs)
	if there {
		require.Equal(t, []string{"inbox-1", "inbox-2"}, names)
	} else {
		require.Empty(t, names)
	}

	for _, in := range left.inboxes {
		evts, err := h.e.loopInbox.Peek(h.ctx, in, 0)
		require.NoError(t, err)
		if there {
			require.Len(t, evts, 1)
		} else {
			require.Empty(t, evts)
		}
	}
}

// loadExpire loads the expiry item of the instance of the harness key with
// loopID.
func (h *loopHarness) loadExpire(t *testing.T, loopID ulid.ULID) (*queue.QueueItem, error) {
	t.Helper()
	jobID := loopExpireJobID(loopID)
	return h.shard.LoadQueueItem(h.ctx, queue.HashID(h.ctx, jobID))
}

// leaseExpire leases the expiry item of the instance of the harness key
// with loopID, the way the queue does while the item runs.
func (h *loopHarness) leaseExpire(t *testing.T, loopID ulid.ULID) *queue.QueueItem {
	t.Helper()
	item, err := h.loadExpire(t, loopID)
	require.NoError(t, err)
	_, err = h.shard.Lease(h.ctx, *item, time.Minute, time.Now())
	require.NoError(t, err)
	return item
}

// loopMetadata returns run metadata of the harness function with no run id.
func (h *loopHarness) loopMetadata() sv2.Metadata {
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
// with loopID, and loads it back the way the queue hands it to the service.
// an item that is already there is kept.
func (h *loopHarness) expireItem(t *testing.T, loopID ulid.ULID) queue.Item {
	t.Helper()
	require.NoError(t, h.e.enqueueLoopExpire(h.ctx, h.loopMetadata(), h.loopID("user-1"), loopID, time.Now().Add(loops.OpenTTL)))
	loaded, err := h.loadExpire(t, loopID)
	require.NoError(t, err)
	item := loaded.Data
	item.At = time.UnixMilli(loaded.AtMS)
	return item
}

// openThroughRun runs a trigger whose LoopReturn commits one state.  the
// record and its expiry item are then there the way the first run of a key
// leaves them.  it returns the loop id of the record.
func (h *loopHarness) openThroughRun(t *testing.T) ulid.ULID {
	t.Helper()
	d := &loopReturnDriver{
		echo: true,
		ops: []*state.GeneratorOpcode{
			loopReturnOp(t, state.LoopReturn{
				State: json.RawMessage(`{"n":1}`),
			}),
		},
	}
	id, resp, err := h.runLoop(t, d, nil)
	require.NoError(t, err)
	require.Nil(t, resp.Err)
	loopID := h.instanceLoopID(t)
	require.NotEqual(t, id.RunID, loopID)
	_, err = h.loadExpire(t, loopID)
	require.NoError(t, err)
	return loopID
}

// commitDriver returns a driver whose LoopReturn commits one state on the
// version of the request.
func commitDriver(t *testing.T) *loopReturnDriver {
	return &loopReturnDriver{
		echo: true,
		ops: []*state.GeneratorOpcode{
			loopReturnOp(t, state.LoopReturn{
				State: json.RawMessage(`{"n":2}`),
			}),
		},
	}
}

// endDriver returns a driver whose LoopReturn ends the loop on the version
// of the request.
func endDriver(t *testing.T) *loopReturnDriver {
	return &loopReturnDriver{
		echo: true,
		ops: []*state.GeneratorOpcode{
			loopReturnOp(t, state.LoopReturn{
				State: json.RawMessage(`{"done":true}`),
				End:   true,
			}),
		},
	}
}

// requireLoopExpireRecheck checks that err makes the queue run the expiry
// item again at the given time, on any attempt, with no attempt counted.
func requireLoopExpireRecheck(t *testing.T, err error, item queue.Item, at time.Time) {
	t.Helper()
	require.ErrorIs(t, err, errLoopNotExpired)
	require.True(t, queue.ShouldRetry(err, item.GetMaxAttempts()-1, item.GetMaxAttempts()))
	require.True(t, queue.IsAlwaysRetryable(err))
	retry := queue.AsRetryAtError(err)
	require.NotNil(t, retry)
	require.NotNil(t, retry.NextRetryAt())
	require.WithinDuration(t, at, *retry.NextRetryAt(), 5*time.Second)
}

// failingLoopInbox fails the first n clears of a subscription index.
type failingLoopInbox struct {
	loops.InboxStore
	clearFails int
}

var errInboxCrashed = errors.New("inbox store crashed")

func (s *failingLoopInbox) ClearSubscriptions(ctx context.Context, tenant domain.Tenant, loopID ulid.ULID) error {
	if s.clearFails > 0 {
		s.clearFails--
		return errInboxCrashed
	}
	return s.InboxStore.ClearSubscriptions(ctx, tenant, loopID)
}

// failingLoadStore fails every Load.
type failingLoadStore struct {
	loops.Store
}

var errLoadFailed = errors.New("store unavailable")

func (failingLoadStore) Load(context.Context, loops.ID) (loops.Snapshot, error) {
	return loops.Snapshot{}, errLoadFailed
}

// touchingStore touches the record before each Expire, the way a run that
// starts between the load and the delete of an expiry check does.
type touchingStore struct {
	loops.Store
	expiresAt time.Time
}

func (s *touchingStore) Expire(ctx context.Context, snap loops.Snapshot, now time.Time) error {
	if err := s.Store.Touch(ctx, snap.ID, s.expiresAt); err != nil {
		return err
	}
	return s.Store.Expire(ctx, snap, now)
}

// replacingStore ends the record and opens a new one before each Expire,
// the way a trigger that runs between the load and the delete of a check
// does.  opened is the new record.
type replacingStore struct {
	loops.Store
	opened loops.Snapshot
}

func (s *replacingStore) Expire(ctx context.Context, snap loops.Snapshot, now time.Time) error {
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

func TestLoopExpireEnqueued(t *testing.T) {
	t.Run("expiry is ready while the function is paused and key queues are enabled", func(t *testing.T) {
		h := newLoopHarness(t,
			queue.WithPartitionPausedGetter(func(context.Context, uuid.UUID) queue.PartitionPausedInfo {
				return queue.PartitionPausedInfo{Paused: true}
			}),
			queue.WithAllowKeyQueues(func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) bool {
				return true
			}),
		)
		h.withLoopCleanup(t)
		id := h.loopID("user-1")
		snap, err := h.store.Open(h.ctx, id)
		require.NoError(t, err)
		expiresAt := time.Now().Add(-2 * loopExpireMargin)
		_, err = h.store.Commit(h.ctx, loops.Commit{
			ID:        id,
			RunID:     ulid.Make(),
			LoopID:    snap.LoopID,
			Counter:   snap.Counter,
			ExpiresAt: expiresAt,
		})
		require.NoError(t, err)
		left := h.leaveLoopData(t, snap.LoopID)
		require.NoError(t, h.e.enqueueLoopExpire(h.ctx, h.loopMetadata(), id, snap.LoopID, expiresAt))

		until := time.Now().Add(time.Second)
		partitions, err := h.shard.PartitionPeek(h.ctx, true, until, 10)
		require.NoError(t, err)
		require.Len(t, partitions, 1)
		require.True(t, partitions[0].IsSystem())
		require.Equal(t, queue.KindLoopExpire, partitions[0].Queue())
		items, err := h.shard.Peek(h.ctx, partitions[0], until, 10)
		require.NoError(t, err)
		require.Len(t, items, 1)
		require.Equal(t, queue.KindLoopExpire, items[0].Data.Kind)
		require.NoError(t, h.e.handleLoopExpire(h.ctx, items[0].Data))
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
			after: consts.DefaultLoopIdleTTL + consts.MaxFunctionTimeout + loopExpireMargin,
		},
		{
			name:  "short idle ttl runs after the open expiry",
			ttl:   time.Hour,
			after: loops.OpenTTL + loopExpireMargin,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newLoopHarness(t)
			h.req.Function.Loop.IdleTTL = tt.ttl
			_, run := h.scheduleRun(t, nil)

			start := time.Now()
			_, _, err := h.e.loopRequest(h.ctx, run)
			require.NoError(t, err)
			// the loop id is a new id and not the run id.
			loopID := h.instanceLoopID(t)
			require.NotEqual(t, ulid.ULID{}, loopID)
			require.NotEqual(t, run.md.ID.RunID, loopID)

			item, err := h.loadExpire(t, loopID)
			require.NoError(t, err)
			require.Equal(t, queue.KindLoopExpire, item.Data.Kind)
			jobID := fmt.Sprintf("expire:%s", loopID)
			require.Equal(t, queue.HashID(h.ctx, jobID), item.ID)
			require.Equal(t, queue.PayloadLoop{
				Key:    "user-1",
				LoopID: loopID,
			}, item.Data.Payload)
			require.Equal(t, ulid.ULID{}, item.Data.Identifier.RunID)
			require.Equal(t, h.req.Function.ID, item.Data.Identifier.WorkflowID)
			require.Empty(t, item.Data.Semaphores)
			require.Empty(t, item.Data.CustomConcurrencyKeys)
			requireWithin(t, start.Add(tt.after), item.AtMS, 5*time.Second)

			// a retry of the request keeps the item at its time.
			time.Sleep(5 * time.Millisecond)
			_, _, err = h.e.loopRequest(h.ctx, run)
			require.NoError(t, err)
			again, err := h.loadExpire(t, loopID)
			require.NoError(t, err)
			require.Equal(t, item.AtMS, again.AtMS)
		})
	}

	t.Run("a request on an uncommitted record enqueues a missing item", func(t *testing.T) {
		h := newLoopHarness(t)
		// the opening run stopped after the open and before the enqueue.
		h.open(t)
		firstLoopID := h.instanceLoopID(t)
		_, err := h.loadExpire(t, firstLoopID)
		require.ErrorIs(t, err, queue.ErrQueueItemNotFound)

		_, tick := h.scheduleRun(t, h.tick(t))
		_, _, err = h.e.loopRequest(h.ctx, tick)
		require.NoError(t, err)
		_, err = h.loadExpire(t, firstLoopID)
		require.NoError(t, err)
	})

	t.Run("a request on a committed record enqueues nothing", func(t *testing.T) {
		h := newLoopHarness(t)
		loopID := h.openThroughRun(t)
		item, err := h.loadExpire(t, loopID)
		require.NoError(t, err)

		// the item ran and the queue dropped it.
		require.NoError(t, h.shard.Dequeue(h.ctx, *item))
		_, tick := h.scheduleRun(t, h.tick(t))
		_, _, err = h.e.loopRequest(h.ctx, tick)
		require.NoError(t, err)
		_, err = h.loadExpire(t, loopID)
		require.ErrorIs(t, err, queue.ErrQueueItemNotFound)
	})

	t.Run("a commit moves the item to the expiry of the commit", func(t *testing.T) {
		h := newLoopHarness(t)
		// the request puts the item after the touch expiry, the idle ttl
		// plus the longest request.  the commit expiry is the idle ttl.
		loopID := h.openThroughRun(t)
		snap, err := h.store.Load(h.ctx, h.loopID("user-1"))
		require.NoError(t, err)
		item, err := h.loadExpire(t, loopID)
		require.NoError(t, err)
		requireWithin(t, snap.ExpiresAt.Add(loopExpireMargin), item.AtMS, 5*time.Second)
	})

	t.Run("a commit while the item is leased leaves it at its time", func(t *testing.T) {
		h := newLoopHarness(t)
		loopID := h.openThroughRun(t)
		leased := h.leaseExpire(t, loopID)

		_, resp, err := h.runLoop(t, commitDriver(t), h.tick(t))
		require.NoError(t, err)
		require.Nil(t, resp.Err)
		snap, err := h.store.Load(h.ctx, h.loopID("user-1"))
		require.NoError(t, err)
		require.Equal(t, int64(2), snap.Counter)
		item, err := h.loadExpire(t, loopID)
		require.NoError(t, err)
		require.Equal(t, leased.AtMS, item.AtMS)
	})

	t.Run("a commit enqueues a missing item", func(t *testing.T) {
		h := newLoopHarness(t)
		loopID := h.openThroughRun(t)
		item, err := h.loadExpire(t, loopID)
		require.NoError(t, err)
		require.NoError(t, h.shard.Dequeue(h.ctx, *item))

		_, resp, err := h.runLoop(t, commitDriver(t), h.tick(t))
		require.NoError(t, err)
		require.Nil(t, resp.Err)
		snap, err := h.store.Load(h.ctx, h.loopID("user-1"))
		require.NoError(t, err)
		require.Equal(t, int64(2), snap.Counter)
		again, err := h.loadExpire(t, loopID)
		require.NoError(t, err)
		requireWithin(t, snap.ExpiresAt.Add(loopExpireMargin), again.AtMS, 5*time.Second)
	})
}

func TestHandleLoopExpire(t *testing.T) {
	t.Run("a record that is gone is cleaned up", func(t *testing.T) {
		h := newLoopHarness(t)
		h.withLoopCleanup(t)
		opened, err := h.store.Open(h.ctx, h.loopID("user-1"))
		require.NoError(t, err)
		loopID := opened.LoopID
		left := h.leaveLoopData(t, loopID)
		// another instance of the same key keeps its data.
		other := h.leaveLoopData(t, ulid.Make())
		item := h.expireItem(t, loopID)

		snap, err := h.store.Load(h.ctx, h.loopID("user-1"))
		require.NoError(t, err)
		require.NoError(t, h.store.End(h.ctx, snap))

		require.NoError(t, h.e.handleLoopExpire(h.ctx, item))
		h.requireLeftovers(t, left, false)
		h.requireLeftovers(t, other, true)

		// a second run of the item finds nothing and is not an error.
		require.NoError(t, h.e.handleLoopExpire(h.ctx, item))
		h.requireLeftovers(t, left, false)
		h.requireLeftovers(t, other, true)
	})

	t.Run("a record that expired is cleaned up", func(t *testing.T) {
		h := newLoopHarness(t)
		h.withLoopCleanup(t)
		opened, err := h.store.Open(h.ctx, h.loopID("user-1"))
		require.NoError(t, err)
		loopID := opened.LoopID
		left := h.leaveLoopData(t, loopID)
		item := h.expireItem(t, loopID)

		// the record is past its expiry and still in the store.
		h.e.clock = clockwork.NewFakeClockAt(time.Now().Add(loops.OpenTTL + time.Minute))
		_, err = h.store.Load(h.ctx, h.loopID("user-1"))
		require.NoError(t, err)
		require.NoError(t, h.e.handleLoopExpire(h.ctx, item))
		h.requireLeftovers(t, left, false)
		_, err = h.store.Load(h.ctx, h.loopID("user-1"))
		require.ErrorIs(t, err, loops.ErrNotFound)
	})

	t.Run("a record with another loop id cleans up the item's loop id", func(t *testing.T) {
		h := newLoopHarness(t)
		h.withLoopCleanup(t)
		opened, err := h.store.Open(h.ctx, h.loopID("user-1"))
		require.NoError(t, err)
		loopID := opened.LoopID
		left := h.leaveLoopData(t, loopID)
		item := h.expireItem(t, loopID)

		// the key ends and a later trigger opens a new instance before the
		// item runs.
		snap, err := h.store.Load(h.ctx, h.loopID("user-1"))
		require.NoError(t, err)
		require.NoError(t, h.store.End(h.ctx, snap))
		fresh, err := h.store.Open(h.ctx, h.loopID("user-1"))
		require.NoError(t, err)
		kept := h.leaveLoopData(t, fresh.LoopID)

		require.NoError(t, h.e.handleLoopExpire(h.ctx, item))
		h.requireLeftovers(t, left, false)
		h.requireLeftovers(t, kept, true)
		snap, err = h.store.Load(h.ctx, h.loopID("user-1"))
		require.NoError(t, err)
		require.Equal(t, fresh, snap)
	})

	t.Run("a live record runs the item again after its expiry", func(t *testing.T) {
		h := newLoopHarness(t)
		h.withLoopCleanup(t)
		opened, err := h.store.Open(h.ctx, h.loopID("user-1"))
		require.NoError(t, err)
		loopID := opened.LoopID
		snap, err := h.store.Commit(h.ctx, loops.Commit{
			ID:        h.loopID("user-1"),
			RunID:     ulid.Make(),
			LoopID:    loopID,
			Counter:   0,
			State:     json.RawMessage(`{}`),
			ExpiresAt: time.Now().Add(3 * time.Hour),
		})
		require.NoError(t, err)
		left := h.leaveLoopData(t, loopID)
		item := h.expireItem(t, loopID)

		err = h.e.handleLoopExpire(h.ctx, item)
		requireLoopExpireRecheck(t, err, item, snap.ExpiresAt.Add(loopExpireMargin))
		h.requireLeftovers(t, left, true)
	})

	t.Run("a touched record runs the item again after the touched expiry", func(t *testing.T) {
		h := newLoopHarness(t)
		h.withLoopCleanup(t)
		opened, err := h.store.Open(h.ctx, h.loopID("user-1"))
		require.NoError(t, err)
		loopID := opened.LoopID
		touched := time.Now().Add(loops.OpenTTL + 3*time.Hour).UTC()
		require.NoError(t, h.store.Touch(h.ctx, h.loopID("user-1"), touched))
		left := h.leaveLoopData(t, loopID)
		item := h.expireItem(t, loopID)

		// the item runs at the expiry of the open.
		h.e.clock = clockwork.NewFakeClockAt(time.Now().Add(loops.OpenTTL + loopExpireMargin))
		err = h.e.handleLoopExpire(h.ctx, item)
		requireLoopExpireRecheck(t, err, item, touched.Add(loopExpireMargin))
		h.requireLeftovers(t, left, true)
	})

	t.Run("a record touched during the check is checked again", func(t *testing.T) {
		h := newLoopHarness(t)
		h.withLoopCleanup(t)
		opened, err := h.store.Open(h.ctx, h.loopID("user-1"))
		require.NoError(t, err)
		loopID := opened.LoopID
		left := h.leaveLoopData(t, loopID)
		item := h.expireItem(t, loopID)

		touched := time.Now().Add(loops.OpenTTL + 3*time.Hour).UTC()
		h.e.loops = &touchingStore{
			Store:     h.store,
			expiresAt: touched,
		}
		h.e.clock = clockwork.NewFakeClockAt(time.Now().Add(loops.OpenTTL + loopExpireMargin))
		err = h.e.handleLoopExpire(h.ctx, item)
		requireLoopExpireRecheck(t, err, item, touched.Add(loopExpireMargin))
		h.requireLeftovers(t, left, true)
		snap, err := h.store.Load(h.ctx, h.loopID("user-1"))
		require.NoError(t, err)
		require.Equal(t, loopID, snap.LoopID)
	})

	t.Run("an error checks again later with no attempt counted", func(t *testing.T) {
		h := newLoopHarness(t)
		opened, err := h.store.Open(h.ctx, h.loopID("user-1"))
		require.NoError(t, err)
		item := h.expireItem(t, opened.LoopID)
		h.e.loops = failingLoadStore{
			Store: h.store,
		}

		now := time.Now()
		err = h.e.handleLoopExpire(h.ctx, item)
		require.ErrorIs(t, err, errLoadFailed)
		require.True(t, queue.IsAlwaysRetryable(err))
		require.True(t, queue.ShouldRetry(err, item.GetMaxAttempts()-1, item.GetMaxAttempts()))
		retry := queue.AsRetryAtError(err)
		require.NotNil(t, retry)
		require.NotNil(t, retry.NextRetryAt())
		require.WithinDuration(t, now.Add(loopExpireErrorDelay), *retry.NextRetryAt(), 5*time.Second)
	})

	t.Run("no pause manager and no inbox store is not an error", func(t *testing.T) {
		h := newLoopHarness(t)
		item := h.expireItem(t, ulid.Make())
		require.NoError(t, h.e.handleLoopExpire(h.ctx, item))
	})

	t.Run("an item without a loop id cleans up nothing", func(t *testing.T) {
		h := newLoopHarness(t)
		h.withLoopCleanup(t)
		loopID := ulid.Make()
		left := h.leaveLoopData(t, loopID)
		item := h.expireItem(t, loopID)
		item.Payload = queue.PayloadLoop{
			Key: "user-1",
		}
		require.NoError(t, h.e.handleLoopExpire(h.ctx, item))
		h.requireLeftovers(t, left, true)
	})

	t.Run("bad payload never retries", func(t *testing.T) {
		h := newLoopHarness(t)
		err := h.e.handleLoopExpire(h.ctx, queue.Item{
			Kind:       queue.KindLoopExpire,
			Identifier: state.Identifier{WorkflowID: h.req.Function.ID},
			Payload:    json.RawMessage(`{}`),
		})
		require.Error(t, err)
		require.False(t, queue.ShouldRetry(err, 0, 3))
	})
}

func TestLoopEndCleanup(t *testing.T) {
	t.Run("an end cleans up and dequeues the expiry item", func(t *testing.T) {
		h := newLoopHarness(t)
		h.withLoopCleanup(t)
		loopID := h.openThroughRun(t)
		left := h.leaveLoopData(t, loopID)
		other := h.leaveLoopData(t, ulid.Make())

		_, resp, err := h.runLoop(t, endDriver(t), h.tick(t))
		require.NoError(t, err)
		require.Nil(t, resp.Err)
		_, err = h.store.Load(h.ctx, h.loopID("user-1"))
		require.ErrorIs(t, err, loops.ErrNotFound)
		h.requireLeftovers(t, left, false)
		h.requireLeftovers(t, other, true)
		_, err = h.loadExpire(t, loopID)
		require.ErrorIs(t, err, queue.ErrQueueItemNotFound)
	})

	t.Run("a replayed end with the record gone cleans up", func(t *testing.T) {
		h := newLoopHarness(t)
		h.withLoopCleanup(t)
		loopID := h.openThroughRun(t)
		left := h.leaveLoopData(t, loopID)
		h.e.loops = &crashingStore{
			Store:    h.store,
			endFails: 1,
		}

		// the delete lands and the attempt fails before the cleanup.
		id, _, err := h.runLoop(t, endDriver(t), h.tick(t))
		require.ErrorIs(t, err, errStoreCrashed)
		_, err = h.store.Load(h.ctx, h.loopID("user-1"))
		require.ErrorIs(t, err, loops.ErrNotFound)
		h.requireLeftovers(t, left, true)
		_, err = h.loadExpire(t, loopID)
		require.NoError(t, err)

		// a later trigger opens a fresh instance before the retry.
		reopened, err := h.store.Open(h.ctx, h.loopID("user-1"))
		require.NoError(t, err)
		kept := h.leaveLoopData(t, reopened.LoopID)

		resp, err := h.retry(t, id, 1)
		require.NoError(t, err)
		require.Nil(t, resp.Err)
		h.requireRunGone(t, id)
		h.requireLeftovers(t, left, false)
		h.requireLeftovers(t, kept, true)
		_, err = h.loadExpire(t, loopID)
		require.ErrorIs(t, err, queue.ErrQueueItemNotFound)
		fresh, err := h.store.Load(h.ctx, h.loopID("user-1"))
		require.NoError(t, err)
		require.Equal(t, reopened.LoopID, fresh.LoopID)
	})

	t.Run("a cleanup error is retried and the retry cleans up", func(t *testing.T) {
		h := newLoopHarness(t)
		h.withLoopCleanup(t)
		loopID := h.openThroughRun(t)
		left := h.leaveLoopData(t, loopID)
		h.e.loopInbox = &failingLoopInbox{
			InboxStore: h.e.loopInbox,
			clearFails: 1,
		}

		id, _, err := h.runLoop(t, endDriver(t), h.tick(t))
		require.ErrorIs(t, err, errInboxCrashed)
		require.True(t, queue.ShouldRetry(err, 0, 3))
		// the failed attempt leaves the expiry item in the queue.
		_, err = h.loadExpire(t, loopID)
		require.NoError(t, err)

		resp, err := h.retry(t, id, 1)
		require.NoError(t, err)
		require.Nil(t, resp.Err)
		h.requireRunGone(t, id)
		h.requireLeftovers(t, left, false)
		_, err = h.loadExpire(t, loopID)
		require.ErrorIs(t, err, queue.ErrQueueItemNotFound)
	})

	t.Run("an end conflict cleans up nothing", func(t *testing.T) {
		h := newLoopHarness(t)
		h.withLoopCleanup(t)
		loopID := h.openThroughRun(t)
		left := h.leaveLoopData(t, loopID)

		// the end names version 0 and the record is at version 1.
		d := &loopReturnDriver{
			ops: []*state.GeneratorOpcode{
				loopReturnOp(t, state.LoopReturn{
					State:   json.RawMessage(`{"done":true}`),
					Version: 0,
					End:     true,
				}),
			},
		}
		id, resp, err := h.runLoop(t, d, h.tick(t))
		h.requireLoopFailed(t, id, resp, err, "loop state moved under the run")
		snap, err := h.store.Load(h.ctx, h.loopID("user-1"))
		require.NoError(t, err)
		require.Equal(t, loopID, snap.LoopID)
		h.requireLeftovers(t, left, true)
		_, err = h.loadExpire(t, loopID)
		require.NoError(t, err)
	})
}

func TestServiceLoopExpire(t *testing.T) {
	t.Run("the service run loop dispatches an expiry item", func(t *testing.T) {
		h := newLoopHarness(t)
		h.withLoopCleanup(t)
		loopID := ulid.Make()
		left := h.leaveLoopData(t, loopID)
		item := h.expireItem(t, loopID)
		require.Equal(t, queue.KindLoopExpire, item.Kind)
		require.Equal(t, queue.PayloadLoop{
			Key:    "user-1",
			LoopID: loopID,
		}, item.Payload)

		s, _, _ := h.loopService(t, h.req.Function)
		s.exec = h.e
		s.queueProcessor = loopInputProcessor{
			items: []queue.Item{item},
		}
		require.NoError(t, s.Run(h.ctx))
		h.requireLeftovers(t, left, false)
	})

	t.Run("a check again is not an unexpected error", func(t *testing.T) {
		h := newLoopHarness(t)
		snap, err := h.store.Open(h.ctx, h.loopID("user-1"))
		require.NoError(t, err)
		item := h.expireItem(t, snap.LoopID)
		s, _, _ := h.loopService(t, h.req.Function)
		s.exec = h.e

		err = s.handleLoopExpire(h.ctx, item)
		requireLoopExpireRecheck(t, err, item, snap.ExpiresAt.Add(loopExpireMargin))
		require.False(t, s.isUnexpectedRunError(err))
	})

	t.Run("an executor that is not the built-in one fails the item", func(t *testing.T) {
		h := newLoopHarness(t)
		item := h.expireItem(t, ulid.Make())
		s, _, _ := h.loopService(t, h.req.Function)
		err := s.handleLoopExpire(h.ctx, item)
		require.ErrorContains(t, err, "cannot handle loop expiry items")
	})

	t.Run("the payload decodes from JSON", func(t *testing.T) {
		loopID := ulid.Make()
		item := queue.Item{}
		raw := fmt.Sprintf(`{"kind":"loop-expire","payload":{"key":"user-1","kind":"","loop_id":%q}}`, loopID)
		require.NoError(t, json.Unmarshal([]byte(raw), &item))
		require.Equal(t, queue.PayloadLoop{
			Key:    "user-1",
			LoopID: loopID,
		}, item.Payload)
	})
}

// TestCheckLoopInstanceExpired runs the check of a tick whose record is
// expired when the tick arrives.
func TestCheckLoopInstanceExpired(t *testing.T) {
	tickOf := func(loopID ulid.ULID) loops.Input {
		return loops.Input{
			Kind:   loops.InputTick,
			Key:    "user-1",
			LoopID: loopID,
		}
	}

	t.Run("an expired record is deleted and the tick dropped", func(t *testing.T) {
		h := newLoopHarness(t)
		h.withLoopCleanup(t)
		opened, err := h.store.Open(h.ctx, h.loopID("user-1"))
		require.NoError(t, err)
		left := h.leaveLoopData(t, opened.LoopID)

		h.e.clock = clockwork.NewFakeClockAt(time.Now().Add(loops.OpenTTL + time.Minute))
		require.ErrorIs(t, h.e.checkLoopInstance(h.ctx, h.req, tickOf(opened.LoopID)), ErrLoopEnded)
		h.requireLeftovers(t, left, false)
		_, err = h.store.Load(h.ctx, h.loopID("user-1"))
		require.ErrorIs(t, err, loops.ErrNotFound)
	})

	t.Run("a record touched during the check keeps the tick", func(t *testing.T) {
		h := newLoopHarness(t)
		opened, err := h.store.Open(h.ctx, h.loopID("user-1"))
		require.NoError(t, err)
		h.e.loops = &touchingStore{
			Store:     h.store,
			expiresAt: time.Now().Add(loops.OpenTTL + 3*time.Hour).UTC(),
		}

		h.e.clock = clockwork.NewFakeClockAt(time.Now().Add(loops.OpenTTL + time.Minute))
		require.NoError(t, h.e.checkLoopInstance(h.ctx, h.req, tickOf(opened.LoopID)))
		snap, err := h.store.Load(h.ctx, h.loopID("user-1"))
		require.NoError(t, err)
		require.Equal(t, opened.LoopID, snap.LoopID)
	})

	t.Run("a record replaced during the check drops the tick", func(t *testing.T) {
		h := newLoopHarness(t)
		opened, err := h.store.Open(h.ctx, h.loopID("user-1"))
		require.NoError(t, err)
		replacing := &replacingStore{
			Store: h.store,
		}
		h.e.loops = replacing

		h.e.clock = clockwork.NewFakeClockAt(time.Now().Add(loops.OpenTTL + time.Minute))
		require.ErrorIs(t, h.e.checkLoopInstance(h.ctx, h.req, tickOf(opened.LoopID)), ErrLoopEnded)
		snap, err := h.store.Load(h.ctx, h.loopID("user-1"))
		require.NoError(t, err)
		require.NotEqual(t, opened.LoopID, snap.LoopID)
		require.Equal(t, replacing.opened, snap)
	})
}
