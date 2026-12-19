package coldqueue

import (
	"context"
	"errors"
)

// WriteCheckpoint cuts, writes, commits and recycles a checkpoint in one call,
// with no work between the steps.
func (s *ODirectFIFOWheelStore) WriteCheckpoint(ctx context.Context, vshard VShardID, ckpt CheckpointData) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	w, err := s.CutCheckpoint(vshard, ckpt)
	if err != nil {
		return err
	}
	if err := w.Write(ctx); err != nil {
		return err
	}
	if err := w.Commit(); err != nil && !errors.Is(err, ErrCheckpointSuperseded) {
		return err
	}
	w.Recycle()
	return nil
}
