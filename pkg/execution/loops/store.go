package loops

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
	// counter 0 with a fresh LoopID and the tenant's initial expiry when it
	// is missing.
	Open(context.Context, ID) (Snapshot, error)
	// Load returns the instance for a tick, a wake, a subscription, or the
	// API.  after loop.end it returns ErrNotFound.  the executor then
	// discards the input without starting a run, so a late timer or a late
	// subscription match cannot recreate an ended instance.
	Load(context.Context, ID) (Snapshot, error)
	// Commit writes the run's state, as long as the Commit's counter (and
	// LoopID, when non-zero) matches the stored record.
	//
	// a nil State means unchanged and keeps the stored state.  a second
	// commit by the same run returns the current snapshot and no error.
	// ErrConflict means the record moved or is gone, and the run fails
	// without retry.
	Commit(context.Context, Commit) (Snapshot, error)
	// End deletes the instance as long as the snapshot's counter (and LoopID,
	// when non-zero) matches the stored record.  ErrConflict means the record
	// moved.  ErrNotFound means the record is already gone.
	End(context.Context, Snapshot) error
	// Expire deletes the instance when the snapshot is expired at now and
	// the loop id, counter, and expiry of the record still match it.
	// ErrConflict means the snapshot is not expired, or the record was
	// touched, committed, or replaced.  ErrNotFound means the record is gone.
	Expire(ctx context.Context, snap Snapshot, now time.Time) error
	// Touch moves the instance's stored expiry to expiresAt when that is
	// later than the expiry it has.  the counter does not change, so a touch
	// cannot make a commit fail.  ErrNotFound means the record is gone, and
	// a touch does not create it.
	Touch(ctx context.Context, id ID, expiresAt time.Time) error
}

// casAttempts bounds the read-modify-write loops in Open, Commit, End, and
// Touch.  each extra pass covers a concurrent Touch or End.
const casAttempts = 3

// record is the value stored in the kv entry.  Counter is in the record
// and not the kv version, so a Touch that writes ExpiresAt does not change
// it.  a record past ExpiresAt is expired but stays in the store until End
// or Expire deletes it, or until its kv entry expires ExpiredTTL later.
type record struct {
	LoopID    ulid.ULID       `json:"l"`
	LastRunID *domain.RunID   `json:"r,omitempty"`
	Counter   int64           `json:"c,omitempty"`
	UpdatedAt time.Time       `json:"u"`
	ExpiresAt time.Time       `json:"e,omitzero"`
	State     json.RawMessage `json:"s"`
	Card      json.RawMessage `json:"k,omitempty"`
}

// store keeps one kv entry per instance.  the kv version guards each
// individual write against concurrent mutations, while record.Counter is
// the logical commit counter that Commit and End compare against.
type store struct {
	kv      kv.Store
	openTTL func(context.Context, domain.Tenant) time.Duration
}

type StoreOpt func(*store)

// WithOpenTTL sets the initial expiry for a tenant's new loop records.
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
		now := time.Now().UTC()
		rec := record{
			LoopID:    ulid.Make(),
			Counter:   0,
			UpdatedAt: now,
			ExpiresAt: now.Add(ttl),
			State:     json.RawMessage("null"),
		}
		e, err := s.write(ctx, key, rec, kv.WithExpected(0))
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
	return Snapshot{}, fmt.Errorf("loop: open gave up after %d attempts: %w", casAttempts, lastErr)
}

func (s *store) Load(ctx context.Context, id ID) (Snapshot, error) {
	e, rec, err := s.loadEntry(ctx, id.kvKey())
	if err != nil {
		return Snapshot{}, err
	}
	return toSnapshot(id, e, rec)
}

func (s *store) loadEntry(ctx context.Context, key kv.Key) (kv.Entry, record, error) {
	e, err := s.kv.Get(ctx, key)
	if err != nil {
		if errors.Is(err, kv.ErrNotFound) {
			return kv.Entry{}, record{}, ErrNotFound
		}
		return kv.Entry{}, record{}, err
	}
	var rec record
	if err := json.Unmarshal(e.Value, &rec); err != nil {
		return kv.Entry{}, record{}, fmt.Errorf("loop: decoding record: %w", err)
	}
	return e, rec, nil
}

func (s *store) Commit(ctx context.Context, c Commit) (Snapshot, error) {
	key := c.ID.kvKey()
	runID := c.RunID
	for range casAttempts {
		e, cur, err := s.loadEntry(ctx, key)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				return Snapshot{}, ErrConflict
			}
			return Snapshot{}, err
		}
		if c.LoopID != (ulid.ULID{}) && cur.LoopID != c.LoopID {
			return Snapshot{}, ErrConflict
		}
		if cur.Counter != c.Counter {
			curSnap, err := toSnapshot(c.ID, e, cur)
			if err != nil {
				return Snapshot{}, err
			}
			return s.resolveConflict(curSnap, c)
		}
		state := c.State
		if state == nil {
			state = cur.State
		}
		if state == nil {
			state = json.RawMessage("null")
		}
		card := c.Card
		if card == nil {
			card = cur.Card
		} else if string(card) == "null" {
			card = nil
		}
		rec := record{
			LoopID:    cur.LoopID,
			LastRunID: &runID,
			Counter:   c.Counter + 1,
			UpdatedAt: time.Now().UTC(),
			ExpiresAt: c.ExpiresAt.UTC(),
			State:     state,
			Card:      card,
		}
		written, err := s.write(ctx, key, rec, kv.WithExpected(e.Version))
		if err == nil {
			return toSnapshot(c.ID, written, rec)
		}
		if !errors.Is(err, kv.ErrConflict) {
			return Snapshot{}, err
		}
		// retry in case a concurrent Touch bumped the kv version without
		// moving Counter.
	}
	cur, err := s.Load(ctx, c.ID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return Snapshot{}, ErrConflict
		}
		return Snapshot{}, err
	}
	return s.resolveConflict(cur, c)
}

// resolveConflict returns the current snapshot when the same run already
// committed it, and ErrConflict otherwise.
func (s *store) resolveConflict(cur Snapshot, c Commit) (Snapshot, error) {
	if c.LoopID != (ulid.ULID{}) && cur.LoopID != c.LoopID {
		return Snapshot{}, ErrConflict
	}
	if cur.LastRunID != nil && *cur.LastRunID == c.RunID && cur.Counter == c.Counter+1 {
		return cur, nil
	}
	return Snapshot{}, ErrConflict
}

func (s *store) End(ctx context.Context, snap Snapshot) error {
	key := snap.ID.kvKey()
	for range casAttempts {
		e, cur, err := s.loadEntry(ctx, key)
		if err != nil {
			return err
		}
		if (snap.LoopID != (ulid.ULID{}) && cur.LoopID != snap.LoopID) || cur.Counter != snap.Counter {
			return ErrConflict
		}
		err = s.kv.Delete(ctx, key, kv.WithExpected(e.Version))
		if !errors.Is(err, kv.ErrConflict) {
			return err
		}
		// retry in case a concurrent Touch bumped the kv version without
		// moving Counter.
	}
	return s.conflictOrGone(ctx, snap.ID)
}

func (s *store) Expire(ctx context.Context, snap Snapshot, now time.Time) error {
	if !snap.IsExpired(now) {
		return ErrConflict
	}
	key := snap.ID.kvKey()
	e, cur, err := s.loadEntry(ctx, key)
	if err != nil {
		return err
	}
	if cur.LoopID != snap.LoopID || cur.Counter != snap.Counter || !cur.ExpiresAt.Equal(snap.ExpiresAt) {
		return ErrConflict
	}
	err = s.kv.Delete(ctx, key, kv.WithExpected(e.Version))
	if !errors.Is(err, kv.ErrConflict) {
		return err
	}
	return s.conflictOrGone(ctx, snap.ID)
}

func (s *store) Touch(ctx context.Context, id ID, expiresAt time.Time) error {
	key := id.kvKey()
	expiresAt = expiresAt.UTC()
	for range casAttempts {
		e, cur, err := s.loadEntry(ctx, key)
		if err != nil {
			return err
		}
		if cur.ExpiresAt.IsZero() || !expiresAt.After(cur.ExpiresAt) {
			return nil
		}
		cur.ExpiresAt = expiresAt
		_, err = s.write(ctx, key, cur, kv.WithExpected(e.Version))
		if err == nil {
			return nil
		}
		if !errors.Is(err, kv.ErrConflict) {
			return err
		}
	}
	return fmt.Errorf("loop: touch gave up after %d attempts: %w", casAttempts, ErrConflict)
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

// write encodes rec and stores it under key.  the caller sets UpdatedAt and
// ExpiresAt in utc, which has no monotonic reading, so a snapshot read back
// equals the one the writer returned.  a record with an ExpiresAt gets a kv
// TTL that ends ExpiredTTL after it.
func (s *store) write(ctx context.Context, key kv.Key, rec record, opts ...kv.Option) (kv.Entry, error) {
	val, err := json.Marshal(rec)
	if err != nil {
		return kv.Entry{}, fmt.Errorf("loop: encoding record: %w", err)
	}
	if !rec.ExpiresAt.IsZero() {
		opts = append(opts, kv.WithTTL(max(time.Until(rec.ExpiresAt.Add(ExpiredTTL)), time.Millisecond)))
	}
	e := kv.Entry{
		Key:   key,
		Value: val,
	}
	return s.kv.Set(ctx, e, opts...)
}

// toSnapshot builds the snapshot for an entry.  a stored "null" state is
// returned as nil so the executor sends the SDK no state.
func toSnapshot(id ID, e kv.Entry, rec record) (Snapshot, error) {
	if e.Version < 1 {
		return Snapshot{}, fmt.Errorf("loop: kv version %d below 1", e.Version)
	}
	state := rec.State
	if string(state) == "null" {
		state = nil
	}
	card := rec.Card
	if string(card) == "null" {
		card = nil
	}
	return Snapshot{
		ID:        id,
		LoopID:    rec.LoopID,
		State:     state,
		Card:      card,
		LastRunID: rec.LastRunID,
		Counter:   rec.Counter,
		UpdatedAt: rec.UpdatedAt.UTC(),
		ExpiresAt: rec.ExpiresAt.UTC(),
	}, nil
}
