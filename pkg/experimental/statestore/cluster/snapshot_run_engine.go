package cluster

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"

	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
)

const runEngineSnapshotTag = "run-engine/1"

// runEngineSnapshot is the FileSnapshotStore of a run shard. Cold block files
// are stored in SnapshotFamilyBlock.  the run.cut file is the one
// SnapshotFamilyAux file.  the follower rejects the blocks without it.
// NeedsCatchup and AbortSnapshotInstall come from the engine.
type runEngineSnapshot struct {
	*engine.Engine
}

var _ FileSnapshotStore = runEngineSnapshot{}

// NewRunEngineSnapshot returns the FileSnapshotStore that a run shard replica
// uses to send and install snapshots of eng.
func NewRunEngineSnapshot(eng *engine.Engine) FileSnapshotStore {
	return runEngineSnapshot{Engine: eng}
}

func (s runEngineSnapshot) SnapshotEngineTag() string {
	return runEngineSnapshotTag
}

func (s runEngineSnapshot) FlushForSnapshot(ctx context.Context, snapLSN uint64, maxBytesPerSec int64) error {
	return s.FlushDirtyForSnapshot(ctx, snapLSN, maxBytesPerSec)
}

func (s runEngineSnapshot) PinSnapshotWithHandle(snapLSN uint64) (uint64, uint64, []SnapshotFile, func(), error) {
	snap, err := s.PinCatchupSnapshotUpTo(snapLSN)
	if err != nil {
		return 0, 0, nil, nil, err
	}
	files := make([]SnapshotFile, 0, len(snap.ColdBlocks)+1)
	for _, b := range snap.ColdBlocks {
		files = append(files, SnapshotFile{
			Family:   SnapshotFamilyBlock,
			Name:     b.Filename,
			Size:     b.Size,
			Checksum: snap.Checksums[b.Filename],
		})
	}
	files = append(files, SnapshotFile{
		Family:   SnapshotFamilyAux,
		Name:     engine.RunCutFileName,
		Size:     int64(len(snap.Cut)),
		Checksum: snap.CutChecksum,
	})
	return snap.PinID, snapLSN, files, snap.Unpin, nil
}

func (s runEngineSnapshot) ReadSnapshotChunkForPin(pinID uint64, family SnapshotFileFamily, name string, off int64, buf []byte) (int, error) {
	switch family {
	case SnapshotFamilyBlock:
		return s.Engine.ReadSnapshotChunkForPin(pinID, name, off, buf)
	case SnapshotFamilyAux:
		if name == engine.RunCutFileName {
			return s.Engine.ReadRunCutChunkForPin(pinID, off, buf)
		}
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
	case SnapshotFamilyAux:
		if name == engine.RunCutFileName {
			return s.WriteRunCutChunk(off, data)
		}
	}
	return fmt.Errorf("cluster: unknown snapshot file family %d", family)
}

func (s runEngineSnapshot) FinalizeSnapshotFile(family SnapshotFileFamily, name string, expectedChecksum uint32) error {
	switch family {
	case SnapshotFamilyBlock:
		return s.FinalizeColdBlockWithChecksum(name, expectedChecksum)
	case SnapshotFamilyAux:
		if name == engine.RunCutFileName {
			return s.FinalizeRunCut(expectedChecksum)
		}
	}
	return fmt.Errorf("cluster: unknown snapshot file family %d", family)
}

func (s runEngineSnapshot) ResetFromSnapshot(term, snapLSN, prefixHash uint64) error {
	return s.ResetFromColdSnapshot(term, snapLSN, prefixHash)
}

func (s runEngineSnapshot) stageEmptySnapshotForReset() error {
	if s.Engine == nil || s.Runtime() == nil {
		return nil
	}
	buf := make([]byte, 4096)
	copy(buf[0:4], "RCUT")
	binary.LittleEndian.PutUint16(buf[4:6], 1)
	binary.LittleEndian.PutUint32(buf[6:10], s.Runtime().ShardID())
	crcTable := crc32.MakeTable(crc32.Castagnoli)
	binary.LittleEndian.PutUint32(buf[30:34], crc32.Checksum(buf[:30], crcTable))
	if err := s.WriteSnapshotChunk(SnapshotFamilyAux, engine.RunCutFileName, 0, buf); err != nil {
		if errors.Is(err, engine.ErrColdNotConfigured) {
			return nil
		}
		return err
	}
	return s.FinalizeSnapshotFile(SnapshotFamilyAux, engine.RunCutFileName, crc32.Checksum(buf, crcTable))
}
