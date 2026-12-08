package record

import (
	"errors"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/storeerr"
)

var (
	ErrNotFound          = storeerr.ErrNotFound
	ErrAlreadyExists     = errors.New("statestore: already exists")
	ErrTombstoned        = errors.New("statestore: tombstoned")
	ErrDuplicateItem     = errors.New("statestore: duplicate item")
	ErrIdempotentItem    = errors.New("statestore: idempotent item")
	ErrLimitExceeded     = storeerr.ErrLimitExceeded
	ErrAggregateExceeded = errors.New("statestore: aggregate limit exceeded")
	ErrSubRecordNotFound = errors.New("statestore: sub-record not found")
	ErrMailboxClosed     = errors.New("statestore: mailbox closed")
	ErrInvalidArg        = storeerr.ErrInvalidArg
)
