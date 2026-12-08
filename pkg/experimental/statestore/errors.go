package statestore

import "github.com/inngest/inngest/pkg/experimental/statestore/record"

var (
	ErrNotFound          = record.ErrNotFound
	ErrAlreadyExists     = record.ErrAlreadyExists
	ErrTombstoned        = record.ErrTombstoned
	ErrDuplicateItem     = record.ErrDuplicateItem
	ErrIdempotentItem    = record.ErrIdempotentItem
	ErrLimitExceeded     = record.ErrLimitExceeded
	ErrAggregateExceeded = record.ErrAggregateExceeded
	ErrSubRecordNotFound = record.ErrSubRecordNotFound
	ErrMailboxClosed     = record.ErrMailboxClosed
	ErrInvalidArg        = record.ErrInvalidArg
)
