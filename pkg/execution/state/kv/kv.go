package kv

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/inngest/inngest/pkg/domain"
)

const (
	// KeySep joins the tenant, namespace, optional directory, and key in the text form.
	KeySep = '/'

	// MaxNamespaceLen caps the namespace part.
	MaxNamespaceLen = 32

	// MaxDirectoryLen caps the directory part.
	MaxDirectoryLen = 64

	// MaxKeyLen caps the key name part.
	MaxKeyLen = 128

	// MaxItemIDLen caps a list item identifier.
	MaxItemIDLen = 32

	// MaxPartLen caps the namespace and list item id parts (32 bytes).
	MaxPartLen = MaxNamespaceLen

	// MaxTextLen is the longest text form a valid Key can have.  stores use it
	// to size a stack buffer when building a backend key.
	MaxTextLen = domain.TenantTextLen + 1 + MaxNamespaceLen + 1 + MaxDirectoryLen + 1 + MaxKeyLen
)

var (
	// ErrNotFound is returned by Get when the key has no value.
	ErrNotFound = errors.New("kv: key not found")
	// ErrConflict is returned by Set and Delete when WithExpected names a
	// version other than the one in the store.  nothing is written.
	ErrConflict = errors.New("kv: version conflict")

	ErrEmptyNamespace   = errors.New("kv: namespace must not be empty")
	ErrEmptyDirectory   = errors.New("kv: directory must not be empty")
	ErrEmptyKey         = errors.New("kv: key must not be empty")
	ErrNamespaceTooLong = errors.New("kv: namespace must be at most 32 bytes")
	ErrDirectoryTooLong = errors.New("kv: directory must be at most 64 bytes")
	ErrKeyTooLong       = errors.New("kv: key must be at most 128 bytes")
	ErrInvalidNamespace = errors.New("kv: namespace must contain only letters, digits, '-', and '_'")
	ErrInvalidDirectory = errors.New("kv: directory must contain only letters, digits, '-', '_', and ':'")
	ErrInvalidKey       = errors.New("kv: key must contain only letters, digits, '-', '_', and ':'")
	ErrInvalidRange     = errors.New("kv: invalid range request")
)

// Store represents a KV store for state.  every write bumps the entry's
// version, and WithExpected turns a write into a compare and set on it.
type Store interface {
	Get(context.Context, Key) (Entry, error)
	// Set writes a value and returns the entry with its new version and
	// expiry.  WithExpiresAt sets an absolute expiry; otherwise WithTTL sets a
	// relative expiry from now.  without either the key does not expire, and
	// an earlier expiry is removed.
	Set(context.Context, Entry, ...Option) (Entry, error)
	// Delete removes one key.  without WithExpected or WithExpectedExpiresAt,
	// a missing key is not an error.
	Delete(context.Context, Key, ...Option) error
	// Extend moves the key's expiry to expiresAt (millisecond precision) when
	// that is strictly later than the expiry the key has.  the value and the
	// version do not change, so it cannot conflict with a compare and set on
	// version alone.  a key without an expiry keeps none.  a missing key
	// returns ErrNotFound and is not created.
	Extend(context.Context, Key, time.Time) error
}

// Entry represents one value in a KV store.
type Entry struct {
	Key   Key
	Value json.RawMessage
	// Version is set by the store.  it is positive for an existing key,
	// increases on every write, and never repeats for a key even across
	// deletes.  a missing key has version 0.
	Version int64
	// ExpiresAt is when the entry expires in UTC (millisecond precision).
	// zero means no expiry.  Get and Set populate it.
	ExpiresAt time.Time
}

// Options controls settings for a write to a Store or a ListStore.  stores
// read it through ApplyOptions.
type Options struct {
	// Expected is the version the key must have for the write to happen.
	// zero means the key must not exist.  nil means no check.  a ListStore
	// ignores it.
	Expected *int64
	// ExpectedExpiresAt, when non-nil, requires the key's current expiry
	// (at millisecond precision; zero means no expiry or missing) to match
	// *ExpectedExpiresAt for Delete to happen.  on a mismatch the store
	// returns ErrConflict.  Set and ListStore ignore it.
	ExpectedExpiresAt *time.Time
	// TTL is how long the key lives after the write when ExpiresAt is zero.
	// zero means no expiry.  Delete ignores it.
	TTL time.Duration
	// ExpiresAt is the absolute time when the key expires (millisecond
	// precision).  when non-zero it takes precedence over TTL.  Delete
	// ignores it.
	ExpiresAt time.Time
	// MaxItems is the most items a list can contain.  zero means no limit.
	// only Push reads it.
	MaxItems int
	// MaxBytes is the most bytes of item values a list can contain.  zero
	// means no limit.  only Push reads it.
	MaxBytes int64
	// Overwrite lets Push replace an item with the same ID instead of
	// treating it as a duplicate.  only Push reads it.
	Overwrite bool
}

// Option changes one setting on a write to a Store or a ListStore.
type Option func(*Options)

// WithExpected makes the write a compare and set.  the write happens only
// when the key is at version v, and v of zero means the key must not
// exist.  on a mismatch the store returns ErrConflict.
func WithExpected(v int64) Option {
	return func(o *Options) {
		o.Expected = &v
	}
}

// WithExpectedExpiresAt requires the key's current expiry (at millisecond
// precision; zero means no expiry or missing) to match t for Delete to happen.
// on a mismatch the store returns ErrConflict.
func WithExpectedExpiresAt(t time.Time) Option {
	return func(o *Options) {
		u := t.UTC()
		o.ExpectedExpiresAt = &u
	}
}

// WithTTL makes the key expire d after the write when WithExpiresAt is not set.
func WithTTL(d time.Duration) Option {
	return func(o *Options) {
		o.TTL = d
	}
}

// WithExpiresAt makes the key expire at the absolute time t (millisecond
// precision).  when non-zero it takes precedence over WithTTL.
func WithExpiresAt(t time.Time) Option {
	return func(o *Options) {
		o.ExpiresAt = t
	}
}

// WithMaxItems makes a Push return ErrFull when the list already contains n
// items.
func WithMaxItems(n int) Option {
	return func(o *Options) {
		o.MaxItems = n
	}
}

// WithMaxBytes makes a Push return ErrFull when the item would take the
// values in the list past n bytes.
func WithMaxBytes(n int64) Option {
	return func(o *Options) {
		o.MaxBytes = n
	}
}

// WithOverwrite makes a Push replace an existing item with the same ID
// instead of ignoring it as a duplicate.  MaxItems is not checked on a
// replacement since the item count does not grow; MaxBytes is checked
// against the new total byte size.
func WithOverwrite() Option {
	return func(o *Options) {
		o.Overwrite = true
	}
}

// ApplyOptions folds opts into an Options value.
func ApplyOptions(opts ...Option) Options {
	var o Options
	for _, opt := range opts {
		opt(&o)
	}
	return o
}

// Key represents one key in a KV store.
type Key struct {
	// Tenant represents the owner of the key.
	Tenant domain.Tenant
	// Namespace is the heirarchy for the KV space.  There can be
	// many namespaces within a single tenant.
	Namespace string
	// Directory is optional; when non-empty, it groups keys into a
	// single-shard, range-scannable directory within the namespace.
	Directory string
	// Key is the actual key in the tenant's namespace (and optional directory).
	Key string
}

// Validate checks that the namespace is 1 to MaxNamespaceLen bytes, the
// optional directory is at most MaxDirectoryLen bytes, the key is 1 to
// MaxKeyLen bytes, and each part contains only its allowed ASCII characters.
//
// this keeps the text form unambiguous, since no part can contain the
// separator.
func (k Key) Validate() error {
	if err := validateNamespace(k.Namespace); err != nil {
		return err
	}
	if k.Directory != "" {
		if len(k.Directory) > MaxDirectoryLen {
			return ErrDirectoryTooLong
		}
		if !isDirOrKeyIdent(k.Directory) {
			return ErrInvalidDirectory
		}
	}
	if k.Key == "" {
		return ErrEmptyKey
	}
	if len(k.Key) > MaxKeyLen {
		return ErrKeyTooLong
	}
	if !isDirOrKeyIdent(k.Key) {
		return ErrInvalidKey
	}
	return nil
}

// ValidateDirectory checks that namespace is a valid namespace and directory
// is non-empty, at most MaxDirectoryLen bytes, and contains only ASCII
// letters, digits, '-', '_', and ':'.
func ValidateDirectory(namespace, directory string) error {
	if err := validateNamespace(namespace); err != nil {
		return err
	}
	if directory == "" {
		return ErrEmptyDirectory
	}
	if len(directory) > MaxDirectoryLen {
		return ErrDirectoryTooLong
	}
	if !isDirOrKeyIdent(directory) {
		return ErrInvalidDirectory
	}
	return nil
}

// ValidateRangeBound reports whether s is empty or at most MaxKeyLen bytes
// containing only ASCII letters, digits, '-', '_', and ':'.
func ValidateRangeBound(s string) bool {
	if len(s) > MaxKeyLen {
		return false
	}
	return isDirOrKeyIdent(s)
}

func validateNamespace(ns string) error {
	if ns == "" {
		return ErrEmptyNamespace
	}
	if len(ns) > MaxNamespaceLen {
		return ErrNamespaceTooLong
	}
	if !isIdent(ns) {
		return ErrInvalidNamespace
	}
	return nil
}

// isIdent reports whether s contains only ASCII letters, digits, '-', and '_'.
func isIdent(s string) bool {
	for i := 0; i < len(s); i++ {
		// can optimize via swar
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z',
			c >= 'A' && c <= 'Z',
			c >= '0' && c <= '9',
			c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}

// isDirOrKeyIdent reports whether s contains only ASCII letters, digits,
// '-', '_', and ':'.
func isDirOrKeyIdent(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z',
			c >= 'A' && c <= 'Z',
			c >= '0' && c <= '9',
			c == '-', c == '_', c == ':':
		default:
			return false
		}
	}
	return true
}

// textLen is the exact byte length of the text form, so each writer
// allocates once.
func (k Key) textLen() int {
	n := domain.TenantTextLen + 1 + len(k.Namespace) + 1 + len(k.Key)
	if k.Directory != "" {
		n += 1 + len(k.Directory)
	}
	return n
}

// String returns "tenant/namespace/key" when Directory is empty, or
// "tenant/namespace/directory/key" when Directory is non-empty.  the tenant
// is written through a stack buffer, so the only allocation is the returned
// string.
func (k Key) String() string {
	var tenant [domain.TenantTextLen]byte
	tb, _ := k.Tenant.AppendText(tenant[:0])

	var sb strings.Builder
	sb.Grow(k.textLen())
	sb.Write(tb)
	sb.WriteByte(KeySep)
	sb.WriteString(k.Namespace)
	if k.Directory != "" {
		sb.WriteByte(KeySep)
		sb.WriteString(k.Directory)
	}
	sb.WriteByte(KeySep)
	sb.WriteString(k.Key)
	return sb.String()
}

// AppendText implements encoding.TextAppender.  it does not allocate when
// b has room for the text form.
func (k Key) AppendText(b []byte) ([]byte, error) {
	b, _ = k.Tenant.AppendText(b)
	b = append(b, KeySep)
	b = append(b, k.Namespace...)
	if k.Directory != "" {
		b = append(b, KeySep)
		b = append(b, k.Directory...)
	}
	b = append(b, KeySep)
	b = append(b, k.Key...)
	return b, nil
}

// MarshalText implements encoding.TextMarshaler.
func (k Key) MarshalText() ([]byte, error) {
	return k.AppendText(make([]byte, 0, k.textLen()))
}
