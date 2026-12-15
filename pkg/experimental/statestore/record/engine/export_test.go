package engine

import "github.com/inngest/inngest/pkg/experimental/statestore/wal"

const (
	RunWALOpCreate            = runWALOpCreate
	RunWALOpSaveStep          = runWALOpSaveStep
	RunWALOpUpdateMeta        = runWALOpUpdateMeta
	RunWALOpSavePending       = runWALOpSavePending
	RunWALOpDeleteRun         = runWALOpDeleteRun
	RunWALOpDeferOp           = runWALOpDeferOp
	RunWALOpInboxOp           = runWALOpInboxOp
	RunWALOpMigrateRun        = runWALOpMigrateRun
	RunWALOpIncrementMetaSize = runWALOpIncrementMetaSize
)

func runWALOpOf(rec wal.Record) uint8 {
	if rec.Type != wal.RecRunOp || len(rec.Payload) == 0 {
		return 0
	}
	return rec.Payload[0]
}

// RunWALOpOf returns the 1-byte sub-opcode for a wal.RecRunOp record, or 0.
func RunWALOpOf(rec wal.Record) uint8 {
	return runWALOpOf(rec)
}

func cloneEngineWALRecord(rec wal.Record) wal.Record {
	if len(rec.Payload) == 0 {
		rec.Payload = nil
		return rec
	}
	cp := make([]byte, len(rec.Payload))
	copy(cp, rec.Payload)
	rec.Payload = cp
	return rec
}

// ReadColdBlockChunkForTest exposes readColdBlockChunk strictly to external
// engine_test tests while keeping the unpinned read path unexported in
// production builds.
func (e *Engine) ReadColdBlockChunkForTest(filename string, off int64, buf []byte) (int, error) {
	return e.readColdBlockChunk(filename, off, buf)
}
