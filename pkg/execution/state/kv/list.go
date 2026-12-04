package kv

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

var (
	// ErrFull is returned by Push when the item would take the list past
	// WithMaxItems or WithMaxBytes.  nothing is written.
	ErrFull = errors.New("kv: list full")

	ErrInvalidItemID = errors.New("kv: item id must be 1 to 32 letters, digits, '-', and '_'")
)

// ListStat describes a list without reading its item values.  a missing list
// returns the zero value.
type ListStat struct {
	Count     int
	Bytes     int64
	LastSeq   uint64
	ExpiresAt time.Time
}

// ListStore stores bounded lists of items.  each key is one list.  calls on
// one list take effect one at a time, so a Push checks the ID and both
// limits against every item that earlier calls left in the list.  a list
// that expired reads as missing, and its items do not count against a
// limit.  lists and Store values do not share keys, so the same Key in a
// Store and in a ListStore names two different things.
type ListStore interface {
	// Push adds the item to the end of the list and returns true.  an item
	// with an ID that is already in the list writes nothing and returns
	// false and no error, unless WithOverwrite is set, in which case its
	// value is replaced in place and Push returns true.  ErrFull means the
	// item would take the list past WithMaxItems or WithMaxBytes, and nothing
	// is written.  a push that adds or replaces an item sets the expiry of
	// the list from WithExpiresAt or WithTTL.  without either the list does
	// not expire, and an earlier expiry is removed.
	Push(ctx context.Context, k Key, it Item, opts ...Option) (bool, error)
	// Peek returns the first limit items in the order they were pushed, or
	// all of them when limit is 0 or less.  it does not write.  a missing
	// list returns no items and no error.
	Peek(ctx context.Context, k Key, limit int) ([]Item, error)
	// PeekUpTo returns the first limit items with arrival number Seq <= maxSeq
	// in the order they were pushed, or all such items when limit is 0 or less.
	// when maxSeq is 0, no items are returned.  it does not write.  a missing
	// list returns no items and no error.
	PeekUpTo(ctx context.Context, k Key, maxSeq uint64, limit int) ([]Item, error)
	// Stat returns metadata about the list (item count, total value bytes,
	// last arrival number, and expiry) without reading its item values.
	// a missing list returns the zero ListStat and no error.
	Stat(ctx context.Context, k Key) (ListStat, error)
	// Remove removes the items with the given ids.  ids that are not in the
	// list are ignored, and a missing list is not an error.  a remove that
	// removes an item sets the expiry of the list the same way a Push does.
	Remove(ctx context.Context, k Key, ids []string, opts ...Option) error
	// Clear deletes the list and all its items.  a missing list is not an
	// error.
	Clear(ctx context.Context, k Key) error
}

// Item is one value in a list.
type Item struct {
	// ID names the item in its list.  it follows the rules of a key part,
	// which ValidateItemID checks.
	ID string
	// Seq is the arrival number of the item, set by the store on Push.
	// it increases strictly for each newly added item and is preserved when
	// an item is replaced in place with WithOverwrite.
	Seq uint64
	// Value is opaque bytes.  a store does not parse or change it, and Peek
	// returns exactly the bytes that were pushed.  WithMaxBytes counts
	// len(Value).
	Value json.RawMessage
}

// ValidateItemID checks that the id is non-empty, at most MaxPartLen bytes,
// and contains only ASCII letters, digits, '-', and '_'.
func ValidateItemID(id string) error {
	if id == "" || len(id) > MaxPartLen || !isIdent(id) {
		return ErrInvalidItemID
	}
	return nil
}
