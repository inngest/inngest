package cluster

import (
	"context"
	"fmt"

	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
)

const runEngineSnapshotTag = "run-engine/1"

// runEngineSnapshot is the FileSnapshotStore of a run shard. Cold block files
// are stored in SnapshotFamilyBlock. NeedsCatchup and AbortSnapshotInstall
// come from the engine.
type runEngineSnapshot struct {
	*engine.Engine
}

func (s runEngineSnapshot) SnapshotEngineTag() string {
	return runEngineSnapshotTag
}

func (s runEngineSnapshot) FlushForSnapshot(ctx context.Context, snapLSN uint64, maxBytesPerSec int64) error {
	return s.FlushDirtyForSnapshot(ctx, snapLSN, maxBytesPerSec)
}

func (s runEngineSnapshot) PinSnapshot(snapLSN uint64) (uint64, []SnapshotFile, func(), error) {
	snap, err := s.PinCatchupSnapshotUpTo(snapLSN)
	if err != nil {
		return 0, nil, nil, err
	}
	files := make([]SnapshotFile, 0, len(snap.ColdBlocks))
	for _, b := range snap.ColdBlocks {
		files = append(files, SnapshotFile{
			Family: SnapshotFamilyBlock,
			Name:   b.Filename,
			Size:   b.Size,
		})
	}
	return snapLSN, files, snap.Unpin, nil
}

func (s runEngineSnapshot) ReadSnapshotChunk(family SnapshotFileFamily, name string, off int64, buf []byte) (int, error) {
	switch family {
	case SnapshotFamilyBlock:
		return s.ReadColdBlockChunk(name, off, buf)
	}
	return 0, fmt.Errorf("cluster: unknown snapshot file family %d", family)
}

func (s runEngineSnapshot) WipeForInstall() error {
	return s.WipeColdAndAuxForInstall()
}

func (s runEngineSnapshot) WriteSnapshotChunk(family SnapshotFileFamily, name string, off int64, data []byte) error {
	switch family {
	case SnapshotFamilyBlock:
		return s.WriteColdBlockChunk(name, off, data)
	}
	return fmt.Errorf("cluster: unknown snapshot file family %d", family)
}

func (s runEngineSnapshot) FinalizeSnapshotFile(family SnapshotFileFamily, name string) error {
	switch family {
	case SnapshotFamilyBlock:
		return s.FinalizeColdBlock(name)
	}
	return fmt.Errorf("cluster: unknown snapshot file family %d", family)
}

func (s runEngineSnapshot) ResetFromSnapshot(term, snapLSN, prefixHash uint64) error {
	return s.ResetFromColdSnapshot(term, snapLSN, prefixHash)
}
