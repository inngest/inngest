package kvpebble

import (
	"context"
	"fmt"
)

// Checkpoint writes a copy of the database to destDir and returns the
// applied LSN that the copy contains.  destDir must not exist.  it must be on
// the same file system as the database, so that the sstables are hard links
// and not copies.
//
// Apply waits while the files are linked.  the first flush runs without that
// wait, so Apply waits only for the flush of what was applied during it.
//
// destDir then contains a complete Pebble database with these files.
//
//	NNNNNN.sst                               the sstables, as hard links
//	NNNNNN.blob                              the blob files, as hard links
//	MANIFEST-NNNNNN                          the list of live files, as a copy
//	marker.manifest.NNNNNN.MANIFEST-NNNNNN   names the manifest, no content
//	marker.format-version.NNNNNN.NNN         names the format version, no content
//	OPTIONS-NNNNNN                           the Pebble options, as a copy
//	NNNNNN.log                               one empty file
//
// Pebble makes the empty log file at every open, also with its WAL off.
func (e *Engine) Checkpoint(destDir string) (appliedLSN uint64, err error) {
	if err := e.closedErr(); err != nil {
		return 0, err
	}
	if stalled, stallErr := e.wouldWriteStall(); stalled && stallErr != nil {
		return 0, fmt.Errorf("statestore/kvpebble: checkpoint to %s: %w", destDir, stallErr)
	}
	if _, err := e.FlushContext(context.Background()); err != nil {
		return 0, err
	}

	e.applyMu.Lock()
	defer e.applyMu.Unlock()
	if err := e.closedErr(); err != nil {
		return 0, err
	}
	// a checkpoint does not contain the memtable.  no Apply can run now, so
	// after this flush the sstables contain exactly the applied LSN.
	lsn, err := e.FlushContext(context.Background())
	if err != nil {
		return 0, err
	}
	if err := e.closedErr(); err != nil {
		return 0, err
	}
	if stalled, stallErr := e.wouldWriteStall(); stalled && stallErr != nil {
		return 0, fmt.Errorf("statestore/kvpebble: checkpoint to %s: %w", destDir, stallErr)
	}
	if err := e.db.Checkpoint(destDir); err != nil {
		return 0, fmt.Errorf("statestore/kvpebble: checkpoint to %s: %w", destDir, err)
	}
	return lsn, nil
}

// OpenCheckpoint opens the database in a directory that Checkpoint wrote, or
// a copy of one.  it fails when opts.Dir does not contain a database, where
// Open makes an empty one.
func OpenCheckpoint(opts Options) (*Engine, error) {
	return open(opts, true)
}
