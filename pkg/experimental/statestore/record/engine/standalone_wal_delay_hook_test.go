package engine

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// a LocalSyncReplicationHook on a WAL of its own with T_wal > 0 publishes the
// commit when waitLocal returns.  the write must then finish.
func TestStandaloneWALDelayHookWriteFinishes(t *testing.T) {
	walFS, err := sys.NewOSFileStore(filepath.Join(t.TempDir(), "wal"))
	if err != nil {
		t.Fatal(err)
	}
	hook := &syncWALCommitHook{}
	eng, err := New(
		WithClock(newAtomicBenchClock(time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC))),
		WithShardID(1),
		WithWALStore(walFS, wal.WithPerShardLSN(true)),
		WithWALDelay(2*time.Millisecond),
		WithCommitTracking(true),
		WithReplicationHook(hook),
		WithKeyTTL(time.Hour),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()
	hook.eng.Store(eng)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := eng.CreateRecord(ctx, makeFenceTestCreateState(makeFenceTestRunID(1), "k")); err != nil {
		t.Fatalf("CreateRecord: %v (C=%d D=%d)", err, eng.CommittedLSN(), eng.DurableLSN())
	}
}
