package apiv2

import (
	"errors"

	"github.com/inngest/inngest/pkg/enums"
)

var (
	ErrFunctionNotFound            = errors.New("function not found")
	ErrFunctionPaused              = errors.New("function is paused")
	ErrFunctionPauseScheduled      = errors.New("function pause is scheduled")
	ErrAppNotFound                 = errors.New("app not found")
	ErrAppSyncNotFound             = errors.New("sync not found")
	ErrInvalidCursor               = errors.New("invalid cursor")
	ErrRunNotFound                 = errors.New("run not found")
	ErrEventNotFound               = errors.New("event not found")
	ErrCronRerunNotSupported       = errors.New("cron rerun is not supported")
	ErrRerunStepNotFound           = errors.New("rerun step not found")
	ErrRerunStepAmbiguous          = errors.New("rerun step name is ambiguous")
	ErrObjectRerunFromStep         = errors.New("object run cannot be rerun from a step")
	ErrRunAlreadyCancelled         = errors.New("run is already cancelled")
	ErrRunEnded                    = errors.New("run has already ended")
	ErrExpressionInvalid           = errors.New("expression is invalid")
	ErrPausedRunStatusNotSupported = errors.New("filtering runs by paused status is not supported")
	ErrReplayInvalid               = errors.New("replay is invalid")

	// ErrScoresNotEnabled is returned by ScoreProvider implementations when
	// score submission is not enabled for the authenticated account.
	ErrScoresNotEnabled = errors.New("scores are not enabled")
)

// RunCancellability returns an error when a run's status prevents cancellation.
func RunCancellability(status enums.RunStatus) error {
	//
	// RunStatusEnded includes cancelled runs, so preserve the more specific error.
	if status == enums.RunStatusCancelled {
		return ErrRunAlreadyCancelled
	}
	if enums.RunStatusEnded(status) {
		return ErrRunEnded
	}
	return nil
}
