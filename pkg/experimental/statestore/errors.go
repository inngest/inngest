package statestore

import "errors"

var (
	ErrNotFound          = errors.New("statestore: not found")
	ErrAlreadyExists     = errors.New("statestore: already exists")
	ErrTombstoned        = errors.New("statestore: tombstoned")
	ErrDuplicateItem     = errors.New("statestore: duplicate item")
	ErrIdempotentItem    = errors.New("statestore: idempotent item")
	ErrLimitExceeded     = errors.New("statestore: limit exceeded")
	ErrAggregateExceeded = errors.New("statestore: aggregate limit exceeded")
	ErrSubRecordNotFound = errors.New("statestore: sub-record not found")
	ErrMailboxClosed     = errors.New("statestore: mailbox closed")
	ErrInvalidArg        = errors.New("statestore: invalid argument")
)
