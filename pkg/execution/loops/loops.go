// Package loops implements the state of a loop instance.  a loop is a function
// with one state record per key.  each input is one run, and the run reads
// the record at start and commits it back at the end.
package loops

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/domain"
	"github.com/inngest/inngest/pkg/event"
	"github.com/inngest/inngest/pkg/execution/state/kv"
	"github.com/inngest/inngest/pkg/expressions"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/oklog/ulid/v2"
	"google.golang.org/protobuf/types/known/structpb"
)

const (
	// Namespace is the kv namespace that prefixes every loop record.  kv
	// namespaces allow only letters, digits, '-', and '_'.
	Namespace = "loops"

	// OpenTTL is the default initial expiry for a loop record.
	OpenTTL = 24 * time.Hour

	// MaxSubscriptionTTL is the default longest ttl a loop subscription can
	// have.  a run that subscribes with a longer ttl fails without retry.
	MaxSubscriptionTTL = 30 * 24 * time.Hour

	// MinSubscriptionTTL is the shortest ttl a loop subscription can have.  a
	// run that subscribes with a shorter ttl fails without retry.
	MinSubscriptionTTL = time.Minute

	// ExpiredTTL is how long the kv entry of a record stays after its
	// ExpiresAt.  the expiry item or the next run of the key deletes an
	// expired record before then.  a record that neither deletes, for
	// example one whose expiry item was lost, is still removed.
	ExpiredTTL = 7 * 24 * time.Hour

	// ReturnStepID is the step id under which a run saves its LoopReturn
	// with end set, before the instance is deleted.  the instance record is
	// gone after the end, so this step is the only sign that the run already
	// ended the loop, and a retry replays it in place of an SDK request.  SDK
	// step ids are hex hashes, so this id cannot collide with one.
	ReturnStepID = "inngest.loop.return"
)

// InboxWatermark records the unread count and arrival-sequence watermark of
// one inbox at the start of a loop run.  PeekUpTo(MaxSeq) returns only events
// that were already in the inbox when the run started.
type InboxWatermark struct {
	Count  int    `json:"count"`
	MaxSeq uint64 `json:"max_seq"`
}

// InboxSnapshot is saved per run in InboxStore on the first request of a loop
// run.  Inboxes records each subscribed inbox's unread count and
// arrival-sequence watermark at that time.  every request of the run and the
// inbox API give the SDK only events up to MaxSeq, so a retry sees the same
// events and never an event that arrived later.
type InboxSnapshot struct {
	LoopID  ulid.ULID                 `json:"loop_id"`
	Inboxes map[string]InboxWatermark `json:"inboxes"`
}

// input kinds say why a run was started.  the executor derives one from
// the run's first event on every request and the SDK receives it in the
// loop request block.  nothing about the loop is stored on the run.
const (
	InputEvent        = "event"
	InputSubscription = "subscription"
	InputWake         = "wake"
	InputTick         = "tick"
	InputExpired      = "expired"
)

// internal event names that start a tick run, a wake run, an inbox run, and
// the run after a subscription expired.  the event data contains the loop
// key and the loop id of the record, and for a wake the wake id and for an
// inbox or an expired subscription the inbox id.
const (
	EventTick    = "inngest/loop.tick"
	EventWake    = "inngest/loop.wake"
	EventInbox   = "inngest/loop.inbox"
	EventExpired = "inngest/loop.expired"
)

// Input names the loop instance a run belongs to and the input that
// started the run.  Kind is one of the input constants.  ID is the wake id
// or the subscription id and empty otherwise.
type Input struct {
	Kind  string
	Scope string
	Key   LoopKey
	ID    string
	// LoopID is the LoopID of the record a tick or a wake was enqueued
	// for.  the executor drops the input when the record in the store has
	// another loop id.  without it a timer of an ended instance is delivered
	// to a new instance of the same key.  it is zero for a trigger.
	LoopID ulid.ULID
}

// NewTickEvent returns the event that starts a tick run for key.  loopID
// is the LoopID of the record the tick was enqueued for.  the event id is
// random and the timestamp is now, the time the input is handled.
func NewTickEvent(key LoopKey, loopID ulid.ULID) event.Event {
	return newLoopEvent(EventTick, map[string]any{
		"key":     key,
		"loop_id": loopID.String(),
	})
}

// NewWakeEvent returns the event that starts a wake run for key with the
// wake id.  loopID is the LoopID of the record the wake was enqueued
// for.  the event id is random and the timestamp is now, the time the
// input is handled.
func NewWakeEvent(key LoopKey, wakeID string, loopID ulid.ULID) event.Event {
	return newLoopEvent(EventWake, map[string]any{
		"key":     key,
		"id":      wakeID,
		"loop_id": loopID.String(),
	})
}

// NewInboxEvent returns the event that starts a run for key after an event
// went into the inbox with the given id.  loopID is the LoopID of the record
// that owns the inbox.
func NewInboxEvent(key LoopKey, inboxID string, loopID ulid.ULID) event.Event {
	return newLoopEvent(EventInbox, map[string]any{
		"key":     key,
		"id":      inboxID,
		"loop_id": loopID.String(),
	})
}

// NewExpiredEvent returns the event that starts a run for key after the
// subscription with the given inbox id expired.  loopID is the LoopID of the
// record that owned the subscription.
func NewExpiredEvent(key LoopKey, inboxID string, loopID ulid.ULID) event.Event {
	return newLoopEvent(EventExpired, map[string]any{
		"key":     key,
		"id":      inboxID,
		"loop_id": loopID.String(),
	})
}

// WithEventScope attaches a sub-tenant scope to an internal loop event when
// scope is non-empty.
func WithEventScope(evt event.Event, scope string) event.Event {
	if scope == "" {
		return evt
	}
	if evt.Data == nil {
		evt.Data = map[string]any{}
	}
	evt.Data["scope"] = scope
	return evt
}

func newLoopEvent(name string, data map[string]any) event.Event {
	return event.Event{
		ID:        ulid.MustNew(ulid.Now(), rand.Reader).String(),
		Name:      name,
		Data:      data,
		Timestamp: time.Now().UnixMilli(),
	}
}

// InputFromEvent derives the input from the event map of a run's first
// event.  a tick, a wake, and an inbox event carry the key and the loop id
// in their data, and a wake or an inbox event also carries its id.  any other
// event is a trigger, and the key comes from the loop key expression.  a tick,
// a wake, or an inbox event with no valid loop id gives a zero LoopID.  every
// record has a non-zero loop id, so that input matches no record and the
// executor drops it.
func InputFromEvent(ctx context.Context, loop inngest.Loop, evt map[string]any) (Input, error) {
	name, _ := evt["name"].(string)
	switch name {
	case EventTick, EventWake, EventInbox, EventExpired:
	default:
		key, err := EvaluateKey(ctx, loop.Key, evt)
		if err != nil {
			return Input{}, err
		}
		var scope string
		if loop.Scope != "" {
			scope, err = EvaluateScope(ctx, loop.Scope, evt)
			if err != nil {
				return Input{}, err
			}
		}
		return Input{
			Kind:  InputEvent,
			Scope: scope,
			Key:   key,
		}, nil
	}

	data, _ := evt["data"].(map[string]any)
	key, _ := data["key"].(string)
	if key == "" {
		return Input{}, fmt.Errorf("loop: event %s has no key", name)
	}
	// the scope the instance was created with wins, even when empty: the
	// function may have gained a scope expression since.
	scope, _ := data["scope"].(string)
	in := Input{
		Kind:  InputTick,
		Scope: scope,
		Key:   key,
	}
	if s, _ := data["loop_id"].(string); s != "" {
		if loopID, err := ulid.Parse(s); err == nil {
			in.LoopID = loopID
		}
	}
	idName := ""
	switch name {
	case EventWake:
		in.Kind = InputWake
		idName = "wake id"
	case EventInbox:
		in.Kind = InputSubscription
		idName = "inbox id"
	case EventExpired:
		in.Kind = InputExpired
		idName = "inbox id"
	default:
		return in, nil
	}
	in.ID, _ = data["id"].(string)
	if in.ID == "" {
		return Input{}, fmt.Errorf("loop: event %s has no %s", name, idName)
	}
	return in, nil
}

var (
	ErrNotFound = errors.New("loop: instance not found")
	// ErrSnapshotNotFound means no inbox snapshot is saved for the run.
	ErrSnapshotNotFound = errors.New("loop: inbox snapshot not found")
	// ErrNoKey means the key expression evaluated to nil, false, or the
	// empty string.  no run is created for the event.
	ErrNoKey = errors.New("loop: key expression evaluated to no value")
	// ErrNoScope means the scope expression evaluated to nil, false, or the
	// empty string.  no run is created for the event.
	ErrNoScope = errors.New("loop: scope expression evaluated to no value")
	// ErrScopeRequired means a scoped operation was called without a scope.
	ErrScopeRequired = errors.New("loop: scope is required")
	// ErrConflict means the record moved or is gone since the run loaded
	// it.  the run fails without retry and the next tick reconciles.
	ErrConflict = errors.New("loop: state conflict")
)

// LoopKey represents the key for a loop, eg. the value of
// "event.data.user_id" from an event.
type LoopKey = string

// EvaluateKey evaluates the loop key expression against the event and
// returns the key as text.  the value is printed with %v, which is the same
// formatting the keyed function semaphore uses, so the two keys agree.
func EvaluateKey(ctx context.Context, expr string, evt map[string]any) (LoopKey, error) {
	return evaluateExpr(ctx, "key", expr, evt, ErrNoKey)
}

// EvaluateScope evaluates the loop scope expression against the event and
// returns the scope as text.
func EvaluateScope(ctx context.Context, expr string, evt map[string]any) (string, error) {
	return evaluateExpr(ctx, "scope", expr, evt, ErrNoScope)
}

func evaluateExpr(ctx context.Context, label string, expr string, evt map[string]any, emptyErr error) (string, error) {
	val, err := expressions.Evaluate(ctx, expr, map[string]any{"event": evt})
	if err != nil {
		return "", fmt.Errorf("loop: evaluating %s %q: %w", label, expr, err)
	}
	// a field that is missing from the event evaluates to false, and an
	// explicit null evaluates to structpb.NullValue.
	switch v := val.(type) {
	case nil, structpb.NullValue:
		return "", emptyErr
	case bool:
		if !v {
			return "", emptyErr
		}
	}
	out := fmt.Sprintf("%v", val)
	if out == "" {
		return "", emptyErr
	}
	return out, nil
}

// NewID returns a new unscoped loop ID.
func NewID(t domain.Tenant, fnID domain.FunctionID, key LoopKey) ID {
	return ID{Tenant: t, FunctionID: fnID, Key: key}
}

// NewScopedID returns a new loop ID with an optional sub-tenant scope.
func NewScopedID(t domain.Tenant, fnID domain.FunctionID, scope string, key LoopKey) ID {
	return ID{Tenant: t, FunctionID: fnID, Scope: scope, Key: key}
}

type ID struct {
	Tenant domain.Tenant
	// FunctionID is the function that owns the loop.
	FunctionID domain.FunctionID
	// Scope is the optional sub-tenant scope (e.g. end-user or org ID) that
	// partitions loop instances and enables scoped discovery.
	Scope string
	// Key is the key the loop was started with.  one function has one
	// instance per (Scope, Key).
	Key LoopKey
}

// InstanceID returns uuid5(FunctionID, Key) for unscoped loops and
// uuid5(uuid5(FunctionID, Scope), Key) for scoped loops.  two loops in one
// env keyed by the same value in different scopes or functions get different
// ids, without delimiter collisions even when Scope or Key contain null bytes.
func (id ID) InstanceID() uuid.UUID {
	if id.Scope == "" {
		return uuid.NewSHA1(id.FunctionID, []byte(id.Key))
	}
	return uuid.NewSHA1(uuid.NewSHA1(id.FunctionID, []byte(id.Scope)), []byte(id.Key))
}

// kvKey returns the kv key for the instance.  the key part is the instance
// id as 32 hex characters, which fits kv.MaxPartLen.
func (id ID) kvKey() kv.Key {
	iid := id.InstanceID()
	return kv.Key{
		Tenant:    id.Tenant,
		Namespace: Namespace,
		Key:       hex.EncodeToString(iid[:]),
	}
}

type Snapshot struct {
	ID ID
	// LoopID is the unique id that Open gave this instance.  each Open of a
	// key generates a new id, so it names one lifecycle of the key.  an end
	// that is replayed after a crash compares it with the value it saved, so
	// a record that a later trigger created is left alone.  a tick item, a
	// wake item, and an expiry item have it too, and inbox pauses are owned
	// by it.
	LoopID ulid.ULID
	// State is the marshalled state for the loop.  the state is one kv
	// entry.  it is nil until the first commit.
	State json.RawMessage
	// Card is the optional externally readable status card committed alongside
	// State.  it is nil until set.
	Card      json.RawMessage
	LastRunID *domain.RunID
	// Counter is the number of commits so far.  it also acts as a lock for
	// each commit.  a record that Open created and no run has committed is
	// at 0.
	Counter int64
	// Version is the monotonic kv version of the entry returned by Open,
	// Load, or Commit.  passing it back to Commit, End, or Expire enables a
	// single compare-and-set without re-reading the record.
	Version int64
	// UpdatedAt is when the last Open or Commit wrote the record.  a Touch
	// does not change it.
	UpdatedAt time.Time
	// ExpiresAt is when the instance expires.  zero means no expiry.  Open
	// and Commit set it, and a Touch moves it later.  a record past it is
	// expired even though it is still in the store.
	ExpiresAt time.Time
}

// IsExpired reports whether the snapshot has an expiry at or before now.
func (s Snapshot) IsExpired(now time.Time) bool {
	return !s.ExpiresAt.IsZero() && !s.ExpiresAt.After(now)
}

// Commit represents a commit to the loops state, which happens at the end of a
// function run.  each loop is an iteration over a Base snapshot by a single run.
type Commit struct {
	// Base is the snapshot the run loaded.  Commit writes with a single
	// compare-and-set on Base.Version, preserving Base.LoopID and using
	// Base.State and Base.Card when State or Card is nil.
	Base  Snapshot
	RunID domain.RunID
	// State is the new state.  nil leaves Base.State unchanged.  for empty
	// state write the JSON object "{}".
	State json.RawMessage
	// Card is the new status card.  nil leaves Base.Card unchanged; "null"
	// clears it.
	Card json.RawMessage
	// ExpiresAt sets the instance's expiry deadline.  zero clears the deadline.
	ExpiresAt time.Time
}
