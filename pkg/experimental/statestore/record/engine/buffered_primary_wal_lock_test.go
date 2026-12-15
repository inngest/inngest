package engine

import (
	"bytes"
	"context"
	"fmt"
	"runtime"
	"runtime/pprof"
	"strings"
	"sync"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/oklog/ulid/v2"
)

// a buffered primary acknowledges a run write in Runtime.Finish.  a read of
// the WAL lock there waits behind the WAL appends of other writers, so writes
// to different runs wait for each other.  the block profile must show no
// goroutine that blocked on the WAL lock inside Finish.
func TestBufferedPrimaryFinishDoesNotWaitOnWALLock(t *testing.T) {
	if testing.Short() {
		t.Skip("runs 64 concurrent writers")
	}
	if shard.InvariantsEnabled {
		t.Skip("an invariants build reads the WAL watermarks on every commit")
	}
	env := newS5BEnv(t, runBenchModes[0], 128, nil)
	ctx := context.Background()

	const (
		writers = 64
		steps   = 200
	)
	runs := make([]ulid.ULID, writers)
	for i := range runs {
		runs[i] = env.createRun(t)
	}

	runtime.SetBlockProfileRate(1)
	defer runtime.SetBlockProfileRate(0)

	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for s := 0; s < steps; s++ {
				if _, err := env.eng.AppendItem(ctx, record.AppendItemReq{
					ID:     runs[w],
					ItemID: fmt.Sprintf("s%04d", s),
					Data:   env.data,
				}); err != nil {
					mu.Lock()
					errs = append(errs, err)
					mu.Unlock()
					return
				}
			}
		}(w)
	}
	wg.Wait()
	runtime.SetBlockProfileRate(0)
	if len(errs) > 0 {
		t.Fatalf("AppendItem: %v", errs[0])
	}

	var buf bytes.Buffer
	if err := pprof.Lookup("block").WriteTo(&buf, 1); err != nil {
		t.Fatalf("block profile: %v", err)
	}
	for _, rec := range strings.Split(buf.String(), "\n\n") {
		if !strings.Contains(rec, "shard.(*Runtime).Finish") {
			continue
		}
		if strings.Contains(rec, "wal.(*WAL).ShardDurableLSN") || strings.Contains(rec, "wal.(*WAL).ShardStagedLSN") {
			t.Fatalf("Finish blocked on the WAL lock:\n%s", rec)
		}
	}
}
