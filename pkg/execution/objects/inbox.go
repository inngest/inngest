package objects

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/domain"
	"github.com/inngest/inngest/pkg/execution/state/kv"
	"github.com/oklog/ulid/v2"
)

const (
	// InboxNamespace is the kv namespace that prefixes every inbox list.
	InboxNamespace = "object_inbox"

	// InboxTTL is the ttl that every write to an inbox sets.  it removes an
	// inbox that nothing deletes, for example the inbox of an instance that
	// expired.
	InboxTTL = consts.MaxWaitForEventTimeout

	// SubscriptionNamespace is the kv namespace that prefixes every
	// subscription index.  every write to an index sets InboxTTL.
	SubscriptionNamespace = "object_subs"

	// SnapshotNamespace is the kv namespace that prefixes every per-run inbox
	// snapshot.  every write sets InboxTTL, and Finalize deletes the snapshot
	// when the run finishes.
	SnapshotNamespace = "object_inbox_snap"
)

var (
	// ErrInboxFull means the inbox has no room for the event.  the event is
	// dropped and nothing is written.
	ErrInboxFull = errors.New("object: inbox full")
	// ErrEmptyInboxName means the Inbox has no Name.
	ErrEmptyInboxName = errors.New("object: inbox name must not be empty")
	// ErrNoObjectID means the Inbox has a zero ObjectID.  every instance
	// record has an object id, so no run reads an inbox without one.
	ErrNoObjectID = errors.New("object: inbox has no object id")
	// ErrInvalidInboxEvent means the event has a zero ID or is not valid
	// JSON.  nothing is written.
	ErrInvalidInboxEvent = errors.New("object: invalid inbox event")
)

// InboxStat describes an inbox without reading its event payloads.
type InboxStat struct {
	Count   int
	Bytes   int64
	LastSeq uint64
}

// InboxStore stores the unread events of object inboxes.  each call is atomic
// for one inbox, so pushes and removes that run at the same time do not lose
// events.
type InboxStore interface {
	// Push adds the event to the end of the inbox.  an event with an ID that
	// is already in the inbox writes nothing and returns nil.  after the
	// event is removed, a push with the same ID adds it again.  ErrInboxFull
	// means the event would take the inbox past consts.MaxObjectInboxEvents
	// events or consts.MaxObjectInboxSize bytes, and the event is dropped.
	Push(context.Context, Inbox, InboxEvent) error
	// Peek returns the first limit events in the order they arrived, or all
	// of them when limit is 0 or less.  it does not write.  a missing inbox
	// returns no events and no error.
	Peek(ctx context.Context, in Inbox, limit int) ([]InboxEvent, error)
	// PeekUpTo returns the first limit events with arrival number <= maxSeq
	// in the order they arrived, or all such events when limit is 0 or less.
	// when maxSeq is 0, no events are returned.  it does not write.  a missing
	// inbox returns no events and no error.
	PeekUpTo(ctx context.Context, in Inbox, maxSeq uint64, limit int) ([]InboxEvent, error)
	// Stat returns the unread count, payload byte total, and last arrival
	// number of the inbox without reading event payloads.  a missing inbox
	// returns the zero InboxStat and no error.
	Stat(ctx context.Context, in Inbox) (InboxStat, error)
	// Remove removes the events with the given ids.  ids that are not in the
	// inbox are ignored and a missing inbox is not an error, so a remove
	// that is done again after a crash returns nil and writes nothing.
	Remove(ctx context.Context, in Inbox, ids []ulid.ULID) error
	// Delete deletes the inbox and all its events.  a missing inbox is not
	// an error.  a push that runs at the same time can create the inbox
	// again.
	Delete(context.Context, Inbox) error

	// AddSubscription adds the inbox name to the subscription index of the
	// instance with the inbox's ObjectID, with the event name, the expression,
	// and the id of the pause that fill the inbox.  the cleanup of the
	// instance deletes only the inboxes the index names.  a name that is
	// already in the index writes nothing and keeps its first entry.
	AddSubscription(ctx context.Context, in Inbox, event string, expr string, pauseID uuid.UUID) error
	// Subscriptions returns the subscription index of the instance with
	// objectID, in the order the names were added.  a missing index returns no
	// subscriptions and no error.
	Subscriptions(ctx context.Context, tenant domain.Tenant, objectID ulid.ULID) ([]Subscription, error)
	// RemoveSubscription removes the inbox name from the subscription index.
	// it does not delete the inbox.  a name or an index that is missing is
	// not an error.
	RemoveSubscription(context.Context, Inbox) error
	// ClearSubscriptions deletes the subscription index of the instance with
	// objectID.  it does not delete the inboxes.  a missing index is not an
	// error.
	ClearSubscriptions(ctx context.Context, tenant domain.Tenant, objectID ulid.ULID) error

	// SaveSnapshot writes snap for runID only when no snapshot exists yet.
	// if a snapshot is already saved, it returns the saved snapshot and no
	// error, so retries of a run's first request see the same snapshot.
	SaveSnapshot(ctx context.Context, tenant domain.Tenant, runID ulid.ULID, snap InboxSnapshot) (InboxSnapshot, error)
	// LoadSnapshot returns the snapshot saved for runID.  when no snapshot is
	// saved, it returns ErrSnapshotNotFound.
	LoadSnapshot(ctx context.Context, tenant domain.Tenant, runID ulid.ULID) (InboxSnapshot, error)
	// DeleteSnapshot removes the snapshot saved for runID.  a missing
	// snapshot is not an error.
	DeleteSnapshot(ctx context.Context, tenant domain.Tenant, runID ulid.ULID) error
}

// Inbox represents an inbox of events for a specific object instance.
type Inbox struct {
	Tenant domain.Tenant
	// ObjectID is the ObjectID of the instance record that subscribed.  a later
	// instance of the same key has another object id, so it does not read the
	// events of an earlier instance.
	ObjectID ulid.ULID
	// Name is the inbox id that the SDK passed to object.Subscribe.
	Name string
}

// InboxEvent is an unread event in an inbox.
type InboxEvent struct {
	// ID is the internal id of the event.  a push with an ID that is already
	// in the inbox writes nothing, so an event that is pushed twice before it
	// is read is in the inbox once.
	ID ulid.ULID `json:"id"`
	// Event is the event as JSON, in the form the SDK receives it.  a store
	// returns the same bytes that were pushed.
	Event json.RawMessage `json:"event"`
}

// kvKey returns the kv key for the inbox.  the key part is
// uuid5(ObjectID, Name) as 32 hex characters.
func (in Inbox) kvKey() (kv.Key, error) {
	if in.Name == "" {
		return kv.Key{}, ErrEmptyInboxName
	}
	if in.ObjectID == (ulid.ULID{}) {
		return kv.Key{}, ErrNoObjectID
	}
	id := uuid.NewSHA1(uuid.UUID(in.ObjectID), []byte(in.Name))
	return kv.Key{
		Tenant:    in.Tenant,
		Namespace: InboxNamespace,
		Key:       hex.EncodeToString(id[:]),
	}, nil
}

// InboxKV is the kv store that InboxStore uses.  inboxes and subscriptions
// are lists, and each run's inbox snapshot is a key-value entry.
type InboxKV interface {
	kv.Store
	kv.ListStore
}

// inboxStore keeps one kv list per inbox, one kv list per subscription index,
// and one kv entry per run inbox snapshot.
type inboxStore struct {
	kv    kv.Store
	lists kv.ListStore
}

func NewInboxStore(store InboxKV) InboxStore {
	return &inboxStore{
		kv:    store,
		lists: store,
	}
}

func (s *inboxStore) Push(ctx context.Context, in Inbox, ev InboxEvent) error {
	key, err := in.kvKey()
	if err != nil {
		return err
	}
	if ev.ID == (ulid.ULID{}) || !json.Valid(ev.Event) {
		return ErrInvalidInboxEvent
	}
	item := kv.Item{
		ID:    ev.ID.String(),
		Value: ev.Event,
	}
	_, err = s.lists.Push(
		ctx,
		key,
		item,
		kv.WithMaxItems(consts.MaxObjectInboxEvents),
		kv.WithMaxBytes(consts.MaxObjectInboxSize),
		kv.WithTTL(InboxTTL),
	)
	if errors.Is(err, kv.ErrFull) {
		return ErrInboxFull
	}
	return err
}

func (s *inboxStore) Peek(ctx context.Context, in Inbox, limit int) ([]InboxEvent, error) {
	key, err := in.kvKey()
	if err != nil {
		return nil, err
	}
	items, err := s.lists.Peek(ctx, key, limit)
	if err != nil {
		return nil, err
	}
	return decodeInboxEvents(items)
}

func (s *inboxStore) PeekUpTo(ctx context.Context, in Inbox, maxSeq uint64, limit int) ([]InboxEvent, error) {
	key, err := in.kvKey()
	if err != nil {
		return nil, err
	}
	items, err := s.lists.PeekUpTo(ctx, key, maxSeq, limit)
	if err != nil {
		return nil, err
	}
	return decodeInboxEvents(items)
}

func (s *inboxStore) Stat(ctx context.Context, in Inbox) (InboxStat, error) {
	key, err := in.kvKey()
	if err != nil {
		return InboxStat{}, err
	}
	st, err := s.lists.Stat(ctx, key)
	if err != nil {
		return InboxStat{}, err
	}
	return InboxStat{
		Count:   st.Count,
		Bytes:   st.Bytes,
		LastSeq: st.LastSeq,
	}, nil
}

func decodeInboxEvents(items []kv.Item) ([]InboxEvent, error) {
	events := make([]InboxEvent, len(items))
	for i, it := range items {
		id, err := ulid.ParseStrict(it.ID)
		if err != nil {
			return nil, fmt.Errorf("object: decoding inbox event id %q: %w", it.ID, err)
		}
		events[i] = InboxEvent{
			ID:    id,
			Event: it.Value,
		}
	}
	return events, nil
}

func (s *inboxStore) Remove(ctx context.Context, in Inbox, ids []ulid.ULID) error {
	key, err := in.kvKey()
	if err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	itemIDs := make([]string, len(ids))
	for i, id := range ids {
		itemIDs[i] = id.String()
	}
	return s.lists.Remove(ctx, key, itemIDs, kv.WithTTL(InboxTTL))
}

func (s *inboxStore) Delete(ctx context.Context, in Inbox) error {
	key, err := in.kvKey()
	if err != nil {
		return err
	}
	return s.lists.Clear(ctx, key)
}

// Subscription is one entry in a subscription index.  Event and If are the
// event name and the expression of the inbox pause, and PauseID is its id.
// an unsubscribe finds the pause with Event and PauseID and deletes it.
type Subscription struct {
	Name    string    `json:"name"`
	Event   string    `json:"event,omitempty"`
	If      string    `json:"if,omitempty"`
	PauseID uuid.UUID `json:"pause_id"`
}

// subscriptionsKey returns the kv key of the subscription index of the
// instance with objectID.
func subscriptionsKey(tenant domain.Tenant, objectID ulid.ULID) (kv.Key, error) {
	if objectID == (ulid.ULID{}) {
		return kv.Key{}, ErrNoObjectID
	}
	return kv.Key{
		Tenant:    tenant,
		Namespace: SubscriptionNamespace,
		Key:       objectID.String(),
	}, nil
}

// subscriptionItemID returns the item id of an inbox name in a subscription
// index.  it is uuid5(ObjectID, name) as 32 hex characters, so any name gives
// a valid item id.
func subscriptionItemID(in Inbox) (string, error) {
	if in.Name == "" {
		return "", ErrEmptyInboxName
	}
	id := uuid.NewSHA1(uuid.UUID(in.ObjectID), []byte(in.Name))
	return hex.EncodeToString(id[:]), nil
}

func (s *inboxStore) AddSubscription(ctx context.Context, in Inbox, event string, expr string, pauseID uuid.UUID) error {
	key, err := subscriptionsKey(in.Tenant, in.ObjectID)
	if err != nil {
		return err
	}
	itemID, err := subscriptionItemID(in)
	if err != nil {
		return err
	}
	val, err := json.Marshal(Subscription{
		Name:    in.Name,
		Event:   event,
		If:      expr,
		PauseID: pauseID,
	})
	if err != nil {
		return fmt.Errorf("object: encoding subscription: %w", err)
	}
	item := kv.Item{
		ID:    itemID,
		Value: val,
	}
	_, err = s.lists.Push(ctx, key, item, kv.WithTTL(InboxTTL))
	return err
}

func (s *inboxStore) Subscriptions(ctx context.Context, tenant domain.Tenant, objectID ulid.ULID) ([]Subscription, error) {
	key, err := subscriptionsKey(tenant, objectID)
	if err != nil {
		return nil, err
	}
	items, err := s.lists.Peek(ctx, key, 0)
	if err != nil {
		return nil, err
	}
	subs := make([]Subscription, len(items))
	for i, it := range items {
		if err := json.Unmarshal(it.Value, &subs[i]); err != nil {
			return nil, fmt.Errorf("object: decoding subscription %q: %w", it.ID, err)
		}
	}
	return subs, nil
}

func (s *inboxStore) RemoveSubscription(ctx context.Context, in Inbox) error {
	key, err := subscriptionsKey(in.Tenant, in.ObjectID)
	if err != nil {
		return err
	}
	itemID, err := subscriptionItemID(in)
	if err != nil {
		return err
	}
	return s.lists.Remove(ctx, key, []string{itemID}, kv.WithTTL(InboxTTL))
}

func (s *inboxStore) ClearSubscriptions(ctx context.Context, tenant domain.Tenant, objectID ulid.ULID) error {
	key, err := subscriptionsKey(tenant, objectID)
	if err != nil {
		return err
	}
	return s.lists.Clear(ctx, key)
}

func snapshotKVKey(tenant domain.Tenant, runID ulid.ULID) kv.Key {
	return kv.Key{
		Tenant:    tenant,
		Namespace: SnapshotNamespace,
		Key:       runID.String(),
	}
}

func (s *inboxStore) SaveSnapshot(ctx context.Context, tenant domain.Tenant, runID ulid.ULID, snap InboxSnapshot) (InboxSnapshot, error) {
	if snap.ObjectID == (ulid.ULID{}) {
		return InboxSnapshot{}, ErrNoObjectID
	}
	data, err := json.Marshal(snap)
	if err != nil {
		return InboxSnapshot{}, fmt.Errorf("object: encoding inbox snapshot: %w", err)
	}
	_, err = s.kv.Set(
		ctx,
		kv.Entry{
			Key:   snapshotKVKey(tenant, runID),
			Value: data,
		},
		kv.WithExpected(0),
		kv.WithTTL(InboxTTL),
	)
	if errors.Is(err, kv.ErrConflict) {
		return s.LoadSnapshot(ctx, tenant, runID)
	}
	if err != nil {
		return InboxSnapshot{}, err
	}
	return snap, nil
}

func (s *inboxStore) LoadSnapshot(ctx context.Context, tenant domain.Tenant, runID ulid.ULID) (InboxSnapshot, error) {
	entry, err := s.kv.Get(ctx, snapshotKVKey(tenant, runID))
	if errors.Is(err, kv.ErrNotFound) {
		return InboxSnapshot{}, ErrSnapshotNotFound
	}
	if err != nil {
		return InboxSnapshot{}, err
	}
	var snap InboxSnapshot
	if err := json.Unmarshal(entry.Value, &snap); err != nil {
		return InboxSnapshot{}, fmt.Errorf("object: decoding inbox snapshot: %w", err)
	}
	return snap, nil
}

func (s *inboxStore) DeleteSnapshot(ctx context.Context, tenant domain.Tenant, runID ulid.ULID) error {
	return s.kv.Delete(ctx, snapshotKVKey(tenant, runID))
}
