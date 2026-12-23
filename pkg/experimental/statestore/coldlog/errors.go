package coldlog

import (
	"errors"
	"fmt"
)

var (
	// ErrClosed is returned when an operation targets a closed Store or ReadBufferPool.
	ErrClosed = errors.New("coldlog: store closed")
	// ErrColdHalted is latched after a fatal disk I/O or sealed-segment corruption error.
	ErrColdHalted = errors.New("coldlog: store halted")
	// ErrNeedsCatchup is returned by Open when an incomplete install marker is present.
	ErrNeedsCatchup = errors.New("coldlog: install marker present, needs catchup")
	// ErrCorruptSegment indicates a corrupted segment header, footer, or full-file CRC.
	ErrCorruptSegment = errors.New("coldlog: corrupt segment")
	// ErrCorruptRecord indicates a corrupted record header, length, or CRC32C.
	ErrCorruptRecord = errors.New("coldlog: corrupt record")
	// ErrSegmentNotFound is returned when a referenced segment ID does not exist.
	ErrSegmentNotFound = errors.New("coldlog: segment not found")
	// ErrSegmentNotSealed is returned when an operation requires a sealed segment.
	ErrSegmentNotSealed = errors.New("coldlog: segment not sealed")
	// ErrSegmentRelocating is returned when a segment already has an active relocation.
	ErrSegmentRelocating = errors.New("coldlog: segment already relocating")
	// ErrInvalidConfig is returned when Open or NewReadBufferPool receives invalid settings.
	ErrInvalidConfig = errors.New("coldlog: invalid config")
	// ErrRecordTooLarge is returned when a record exceeds Config.MaxRecordBytes or the maximum addressable segment offset.
	ErrRecordTooLarge = errors.New("coldlog: record too large")
	// ErrOffsetOutOfRange is returned when a read or chunk offset is out of bounds.
	ErrOffsetOutOfRange = errors.New("coldlog: offset out of range")
	// ErrInstallInProgress is returned when mutating ops run while an install is active.
	ErrInstallInProgress = errors.New("coldlog: install in progress")
	// ErrBufferTooLarge is returned when a read buffer request exceeds configured pool caps.
	ErrBufferTooLarge = errors.New("coldlog: buffer request exceeds pool limit")
	// ErrUserFooterTooLarge is returned when BuildUserFooter exceeds MaxUserFooterBytes.
	ErrUserFooterTooLarge = errors.New("coldlog: user footer exceeds maximum size")
)

type haltedError struct {
	cause error
}

func (e *haltedError) Error() string {
	return fmt.Sprintf("%s: %v", ErrColdHalted.Error(), e.cause)
}

func (e *haltedError) Unwrap() []error {
	return []error{ErrColdHalted, e.cause}
}

func wrapHalted(cause error) error {
	if cause == nil {
		return nil
	}
	if errors.Is(cause, ErrColdHalted) {
		return cause
	}
	return &haltedError{cause: cause}
}
