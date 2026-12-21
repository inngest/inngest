package coldstore

import "errors"

var (
	// ErrInvalidConfig is returned when Open receives invalid configuration.
	ErrInvalidConfig = errors.New("queue/coldstore: invalid config")
	// ErrClosed is returned when an operation targets a closed Store.
	ErrClosed = errors.New("queue/coldstore: store closed")
	// ErrCorruptIndex is returned when a Pebble index key or value is malformed.
	ErrCorruptIndex = errors.New("queue/coldstore: corrupt index entry")
	// ErrInvalidEntry is returned when a spill entry has invalid fields.
	ErrInvalidEntry = errors.New("queue/coldstore: invalid entry")
)
