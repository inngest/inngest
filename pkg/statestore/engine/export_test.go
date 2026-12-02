package engine

// AbandonAfterCrash simulates abrupt process death (power loss / SIGKILL)
// without flushing, syncing, or writing anything to the WAL or cold FileStores.
// It marks the Engine closed and releases its off-heap anonymous mmap regions
// so crash-recovery tests do not leak virtual memory mappings while preserving
// true post-crash disk state.
func (e *Engine) AbandonAfterCrash() {
	e.stopMaintenance()
	e.broadcastCommitWaiters()
	e.notifySnapshotPauseChanged()
	e.lifecycleMu.LockAll()
	defer e.lifecycleMu.UnlockAll()

	if e.closed.Swap(true) {
		return
	}
	e.broadcastCommitWaiters()
	e.notifySnapshotPauseChanged()
	// Intentionally detach e.wal, e.cold, and e.auxSpill WITHOUT calling Close()
	// because Close() flushes and Fdatasyncs pending WAL/tombstone buffers to disk.
	e.wal = nil
	e.cold = nil
	e.auxSpill = nil
	_ = e.index.Close()
	_ = e.alloc.Close()
	_ = e.idem.Close()
	_ = e.claims.Close()
}
