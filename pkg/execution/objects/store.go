package objects

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/inngest/inngest/pkg/domain"
	"github.com/inngest/inngest/pkg/execution/state/kv"
	"github.com/oklog/ulid/v2"
)

type Store interface {
	// Open returns the instance for a declared trigger, and creates it at
	// counter 0 with a fresh ObjectID and the tenant's initial expiry when it
	// is missing.
	Open(context.Context, ID) (Snapshot, error)
	// Load returns the instance for a tick, a wake, a subscription, or the
	// API.  after object.end it returns ErrNotFound.  the executor then
	// discards the input without starting a run, so a late timer or a late
	// subscription match cannot recreate an ended instance.
	Load(context.Context, ID) (Snapshot, error)
	// Commit writes the run's state in a single compare-and-set on
	// Commit.Base.Version.
	//
	// a nil State keeps Base.State; a nil Card keeps Base.Card ("null" clears
	// it).  a second commit by the same run returns the current snapshot and
	// no error.  ErrConflict means the record moved or is gone, and the run
	// fails without retry.
	Commit(context.Context, Commit) (Snapshot, error)
	// End deletes the instance in a single compare-and-set on snap.Version.
	// ErrConflict means the record moved or was replaced.  ErrNotFound means
	// the record is already gone.
	End(context.Context, Snapshot) error
	// Expire deletes the instance when the snapshot is expired at now and
	// both snap.Version and snap.ExpiresAt still match the stored entry.
	// ErrConflict means the snapshot is not expired, or the record was
	// touched, committed, or replaced.  ErrNotFound means the record is gone.
	Expire(ctx context.Context, snap Snapshot, now time.Time) error
	// Touch moves the instance's stored expiry to expiresAt when that is
	// later than the expiry it has.  the version and counter do not change,
	// so a touch cannot make a commit fail.  ErrNotFound means the record is
	// gone, and a touch does not create it.
	Touch(ctx context.Context, id ID, expiresAt time.Time) error
}

// casAttempts bounds the create-or-load retry loop in Open.
const casAttempts = 3

// record is the value stored in the kv entry.  expiry lives in the kv entry's
// own metadata (at logical ExpiresAt + ExpiredTTL) rather than in this JSON
// blob, so Touch updates expiry via kv.Extend without reading or rewriting
// the object state.
type record struct {
	ObjectID  ulid.ULID       `json:"o"`
	LastRunID *domain.RunID   `json:"r,omitempty"`
	Counter   int64           `json:"c,omitempty"`
	UpdatedAt time.Time       `json:"u"`
	State     json.RawMessage `json:"s"`
	Card      json.RawMessage `json:"k,omitempty"`
}

// store keeps one kv entry per instance.  the monotonic kv version guards
// compare-and-set mutations directly without pre-write reads, while
// record.Counter tracks the logical commit count exposed to the SDK.
type store struct {
	kv      kv.Store
	openTTL func(context.Context, domain.Tenant) time.Duration
}

type StoreOpt func(*store)

// WithOpenTTL sets the initial expiry for a tenant's new object records.
// a nil function or a duration of zero or less uses OpenTTL.
func WithOpenTTL(fn func(context.Context, domain.Tenant) time.Duration) StoreOpt {
	return func(s *store) { s.openTTL = fn }
}

func NewStore(kv kv.Store, opts ...StoreOpt) Store {
	s := &store{kv: kv}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

func (s *store) Open(ctx context.Context, id ID) (Snapshot, error) {
	var ttl time.Duration
	if s.openTTL != nil {
		ttl = s.openTTL(ctx, id.Tenant)
	}
	if ttl <= 0 {
		ttl = OpenTTL
	}
	key := id.kvKey()
	var lastErr error
	for range casAttempts {
		now := time.Now().UTC().Truncate(time.Millisecond)
		rec := record{
			ObjectID:  ulid.Make(),
			Counter:   0,
			UpdatedAt: now,
			State:     json.RawMessage("null"),
		}
		e, err := s.write(ctx, key, rec, now.Add(ttl), kv.WithExpected(0))
		if err == nil {
			return toSnapshot(id, e, rec)
		}
		if !errors.Is(err, kv.ErrConflict) {
			return Snapshot{}, err
		}
		snap, err := s.Load(ctx, id)
		if err == nil {
			return snap, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return Snapshot{}, err
		}
		lastErr = err
	}
	return Snapshot{}, fmt.Errorf("object: open gave up after %d attempts: %w", casAttempts, lastErr)
}

func (s *store) Load(ctx context.Context, id ID) (Snapshot, error) {
	e, err := s.kv.Get(ctx, id.kvKey())
	if err != nil {
		if errors.Is(err, kv.ErrNotFound) {
			return Snapshot{}, ErrNotFound
		}
		return Snapshot{}, err
	}
	var rec record
	if err := json.Unmarshal(e.Value, &rec); err != nil {
		return Snapshot{}, fmt.Errorf("object: decoding record: %w", err)
	}
	return toSnapshot(id, e, rec)
}

func (s *store) Commit(ctx context.Context, c Commit) (Snapshot, error) {
	base := c.Base
	if base.Version <= 0 || base.ObjectID == (ulid.ULID{}) {
		return Snapshot{}, ErrConflict
	}
	state := c.State
	if state == nil {
		state = base.State
	}
	if state == nil {
		state = json.RawMessage("null")
	}
	card := c.Card
	if card == nil {
		card = base.Card
	} else if string(card) == "null" {
		card = nil
	}
	runID := c.RunID
	rec := record{
		ObjectID:  base.ObjectID,
		LastRunID: &runID,
		Counter:   base.Counter + 1,
		UpdatedAt: time.Now().UTC().Truncate(time.Millisecond),
		State:     state,
		Card:      card,
	}
	written, err := s.write(ctx, base.ID.kvKey(), rec, c.ExpiresAt, kv.WithExpected(base.Version))
	if err == nil {
		return toSnapshot(base.ID, written, rec)
	}
	if !errors.Is(err, kv.ErrConflict) {
		return Snapshot{}, err
	}
	cur, loadErr := s.Load(ctx, base.ID)
	if loadErr != nil {
		if errors.Is(loadErr, ErrNotFound) {
			return Snapshot{}, ErrConflict
		}
		return Snapshot{}, loadErr
	}
	if cur.ObjectID == base.ObjectID && cur.LastRunID != nil && *cur.LastRunID == c.RunID && cur.Counter == base.Counter+1 {
		return cur, nil
	}
	return Snapshot{}, ErrConflict
}

func (s *store) End(ctx context.Context, snap Snapshot) error {
	if snap.Version <= 0 {
		return s.conflictOrGone(ctx, snap.ID)
	}
	err := s.kv.Delete(ctx, snap.ID.kvKey(), kv.WithExpected(snap.Version))
	if !errors.Is(err, kv.ErrConflict) {
		return err
	}
	return s.conflictOrGone(ctx, snap.ID)
}

func (s *store) Expire(ctx context.Context, snap Snapshot, now time.Time) error {
	if !snap.IsExpired(now) {
		return ErrConflict
	}
	if snap.Version <= 0 {
		return s.conflictOrGone(ctx, snap.ID)
	}
	kvExpiresAt := snap.ExpiresAt.UTC().Add(ExpiredTTL)
	err := s.kv.Delete(ctx, snap.ID.kvKey(), kv.WithExpected(snap.Version), kv.WithExpectedExpiresAt(kvExpiresAt))
	if !errors.Is(err, kv.ErrConflict) {
		return err
	}
	return s.conflictOrGone(ctx, snap.ID)
}

func (s *store) Touch(ctx context.Context, id ID, expiresAt time.Time) error {
	var kvExpiresAt time.Time
	if !expiresAt.IsZero() {
		kvExpiresAt = expiresAt.UTC().Add(ExpiredTTL)
	}
	err := s.kv.Extend(ctx, id.kvKey(), kvExpiresAt)
	if errors.Is(err, kv.ErrNotFound) {
		return ErrNotFound
	}
	return err
}

// conflictOrGone returns ErrNotFound when the record is gone and
// ErrConflict when it is there.  a missing key is at kv version 0, so a
// compare and set reports a conflict for it as well.
func (s *store) conflictOrGone(ctx context.Context, id ID) error {
	_, err := s.Load(ctx, id)
	switch {
	case errors.Is(err, ErrNotFound):
		return ErrNotFound
	case err != nil:
		return err
	}
	return ErrConflict
}

// write encodes rec and stores it under key.  a record with a non-zero
// expiresAt gets an absolute kv expiry at expiresAt + ExpiredTTL.
func (s *store) write(ctx context.Context, key kv.Key, rec record, expiresAt time.Time, opts ...kv.Option) (kv.Entry, error) {
	val, err := json.Marshal(rec)
	if err != nil {
		return kv.Entry{}, fmt.Errorf("object: encoding record: %w", err)
	}
	if !expiresAt.IsZero() {
		opts = append(opts, kv.WithExpiresAt(expiresAt.UTC().Add(ExpiredTTL)))
	}
	e := kv.Entry{
		Key:   key,
		Value: val,
	}
	return s.kv.Set(ctx, e, opts...)
}

// toSnapshot builds the snapshot for an entry.  a stored "null" state is
// returned as nil so the executor sends the SDK no state.  ExpiresAt is
// derived from the kv entry's expiry minus ExpiredTTL.
func toSnapshot(id ID, e kv.Entry, rec record) (Snapshot, error) {
	if e.Version < 1 {
		return Snapshot{}, fmt.Errorf("object: kv version %d below 1", e.Version)
	}
	state := rec.State
	if string(state) == "null" {
		state = nil
	}
	card := rec.Card
	if string(card) == "null" {
		card = nil
	}
	var expiresAt time.Time
	if !e.ExpiresAt.IsZero() {
		expiresAt = e.ExpiresAt.Add(-ExpiredTTL).UTC()
	}
	return Snapshot{
		ID:        id,
		ObjectID:  rec.ObjectID,
		State:     state,
		Card:      card,
		LastRunID: rec.LastRunID,
		Counter:   rec.Counter,
		Version:   e.Version,
		UpdatedAt: rec.UpdatedAt.UTC(),
		ExpiresAt: expiresAt,
	}, nil
}
