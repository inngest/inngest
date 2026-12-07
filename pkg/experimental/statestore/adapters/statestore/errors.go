package statestore

import (
	"errors"
	"fmt"

	"github.com/inngest/inngest/pkg/execution/state"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	rootstatestore "github.com/inngest/inngest/pkg/experimental/statestore"
)

func translateSentinel(err, from, to error) (error, bool) {
	if !errors.Is(err, from) {
		return nil, false
	}
	if err == from || err.Error() == from.Error() {
		return to, true
	}
	return fmt.Errorf("%w: %s", to, err.Error()), true
}

func mapCreateError(err error) error {
	if err == nil {
		return nil
	}
	if mapped, ok := translateSentinel(err, rootstatestore.ErrAlreadyExists, state.ErrIdentifierExists); ok {
		return mapped
	}
	if mapped, ok := translateSentinel(err, rootstatestore.ErrTombstoned, state.ErrIdentifierTombstone); ok {
		return mapped
	}
	return err
}

func mapRunNotFoundError(err error) error {
	if err == nil {
		return nil
	}
	if mapped, ok := translateSentinel(err, rootstatestore.ErrNotFound, statev2.ErrRunNotFound); ok {
		return mapped
	}
	return err
}

func mapLoadEventsError(err error) error {
	if err == nil {
		return nil
	}
	if mapped, ok := translateSentinel(err, rootstatestore.ErrNotFound, state.ErrEventNotFound); ok {
		return mapped
	}
	return err
}

func mapSaveStepError(err error) error {
	if err == nil {
		return nil
	}
	if mapped, ok := translateSentinel(err, rootstatestore.ErrNotFound, statev2.ErrRunNotFound); ok {
		return mapped
	}
	if mapped, ok := translateSentinel(err, rootstatestore.ErrDuplicateItem, statev2.ErrDuplicateResponse); ok {
		return mapped
	}
	if mapped, ok := translateSentinel(err, rootstatestore.ErrIdempotentItem, statev2.ErrIdempotentResponse); ok {
		return mapped
	}
	return err
}

func mapSaveDeferError(err error) error {
	if err == nil {
		return nil
	}
	if mapped, ok := translateSentinel(err, rootstatestore.ErrNotFound, statev2.ErrRunNotFound); ok {
		return mapped
	}
	if mapped, ok := translateSentinel(err, rootstatestore.ErrLimitExceeded, statev2.ErrDeferLimitExceeded); ok {
		return mapped
	}
	if mapped, ok := translateSentinel(err, rootstatestore.ErrAggregateExceeded, statev2.ErrDeferInputAggregateExceeded); ok {
		return mapped
	}
	return err
}

func mapSetDeferStatusError(err error, hashedID string) error {
	if err == nil {
		return nil
	}
	if mapped, ok := translateSentinel(err, rootstatestore.ErrNotFound, statev2.ErrRunNotFound); ok {
		return mapped
	}
	if errors.Is(err, rootstatestore.ErrSubRecordNotFound) {
		return fmt.Errorf("defer not found for hashedID %q", hashedID)
	}
	return err
}

func mapSaveInboxMessageError(err error) error {
	if err == nil {
		return nil
	}
	if mapped, ok := translateSentinel(err, rootstatestore.ErrNotFound, statev2.ErrRunNotFound); ok {
		return mapped
	}
	if mapped, ok := translateSentinel(err, rootstatestore.ErrMailboxClosed, statev2.ErrInboxClosed); ok {
		return mapped
	}
	if mapped, ok := translateSentinel(err, rootstatestore.ErrDuplicateItem, statev2.ErrDuplicateResponse); ok {
		return mapped
	}
	if mapped, ok := translateSentinel(err, rootstatestore.ErrLimitExceeded, statev2.ErrInboxStepsFull); ok {
		return mapped
	}
	if mapped, ok := translateSentinel(err, rootstatestore.ErrAggregateExceeded, statev2.ErrInboxStateFull); ok {
		return mapped
	}
	return err
}
