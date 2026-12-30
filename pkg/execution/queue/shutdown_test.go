package queue

import (
	"context"
	"crypto/rand"
	"errors"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/execution/state"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

type testQuitError struct{ error }

func (testQuitError) AlwaysRetryable() {}
func (testQuitError) Quit()            {}

// quitIgnoringScanner, like the FDB pointer scanner, never reads the
// processor's quit channel. It dispatches items, then waits for shutdown.
type quitIgnoringScanner struct {
	items int
}

func (s quitIgnoringScanner) Run(ctx context.Context, rt QueueScannerRuntime) error {
	for range s.items {
		leaseID := ulid.MustNew(ulid.Timestamp(time.Now().Add(QueueLeaseDuration)), rand.Reader)
		item := QueueItem{
			ID:         ulid.MustNew(ulid.Now(), rand.Reader).String(),
			FunctionID: uuid.New(),
			LeaseID:    &leaseID,
			Data: Item{
				Kind: KindEdge,
				Identifier: state.Identifier{
					AccountID:   uuid.New(),
					WorkspaceID: uuid.New(),
					WorkflowID:  uuid.New(),
					RunID:       ulid.MustNew(ulid.Now(), rand.Reader),
				},
			},
		}
		// A worker releases its slot when the job ends.
		if err := rt.WorkerSemaphore.Acquire(ctx, 1); err != nil {
			return err
		}
		if _, err := rt.Dispatch(ctx, ProcessItem{I: item}); err != nil {
			return err
		}
	}
	<-ctx.Done()
	return nil
}

// TestRunReturnsWhenQuitErrorsExceedBufferWithCustomScanner: jobs returning a
// QuitError send on quit, which only the Redis partition scanner reads. With a
// custom scanner the buffer (one slot per worker) fills, and a blocking send
// would hold the job in wg so Run never returns after shutdown.
func TestRunReturnsWhenQuitErrorsExceedBufferWithCustomScanner(t *testing.T) {
	const workers = 1
	const items = workers + 1 // one more QuitError than the quit buffer holds

	shard := &mockScannerShard{
		mockShardForIterator: &mockShardForIterator{name: "shard-a"},
		scanner:              quitIgnoringScanner{items: items},
	}
	registry, err := NewSingleShardRegistry(shard)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	q, err := New(ctx, "test", registry, WithNumWorkers(workers))
	require.NoError(t, err)

	var ran atomic.Int32
	runErr := make(chan error, 1)
	go func() {
		runErr <- q.Run(ctx, func(context.Context, RunInfo, Item) (RunResult, error) {
			ran.Add(1)
			return RunResult{}, testQuitError{errors.New("critical")}
		})
	}()

	require.Eventually(t, func() bool { return ran.Load() == items }, 10*time.Second, 10*time.Millisecond)

	cancel()
	select {
	case err := <-runErr:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after shutdown: an in-progress job is blocked sending on quit")
	}
}

//go:noinline
func blockForStackReport(release <-chan struct{}, _ int) {
	<-release
}

// TestGoroutineStacksGroupsSameCallAcrossCreators: goroutines blocked at the
// same call, started by different goroutines with different arguments, are
// reported as one stack with their total count.
func TestGoroutineStacksGroupsSameCallAcrossCreators(t *testing.T) {
	const creators, perCreator = 3, 4
	release := make(chan struct{})
	defer close(release)

	var started sync.WaitGroup
	started.Add(creators * perCreator)
	for c := range creators {
		go func() {
			for i := range perCreator {
				go func() {
					started.Done()
					blockForStackReport(release, c*perCreator+i)
				}()
			}
		}()
	}
	started.Wait()

	var stacks []string
	require.Eventually(t, func() bool {
		stacks = goroutineStacks("queue.blockForStackReport", 10)
		return len(stacks) == 1 && strings.HasPrefix(stacks[0], strconv.Itoa(creators*perCreator)+" goroutines:\n")
	}, 5*time.Second, 10*time.Millisecond, "stacks: %v", stacks)
	require.Contains(t, stacks[0], "queue.blockForStackReport ")
	require.Contains(t, stacks[0], "shutdown_test.go:")
	require.NotContains(t, stacks[0], "0x")
}
