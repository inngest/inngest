package cluster

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/constraintapi/memory"
	"github.com/stretchr/testify/require"
)

type stubStream struct {
	closed chan struct{}
}

func newStubStream() *stubStream {
	return &stubStream{closed: make(chan struct{})}
}

func (s *stubStream) Send(Message) error { return nil }
func (s *stubStream) Recv() (Message, error) {
	<-s.closed
	return nil, io.EOF
}
func (s *stubStream) Close() error {
	select {
	case <-s.closed:
	default:
		close(s.closed)
	}
	return nil
}

type rejectProposeCoord struct {
	Coordinator
	err error
}

func (c *rejectProposeCoord) Propose(context.Context, Command) error {
	return c.err
}

func newTestReplicator(t *testing.T, row ShardRow, coord Coordinator) (*replicator, *memory.Log) {
	t.Helper()
	if coord == nil {
		coord = NewMemCoordinator(time.Hour, time.Hour).Node("a")
	}
	n := &Node{
		cfg: Config{
			Name:        "a",
			AckTimeout:  300 * time.Millisecond,
			DialBackoff: 10 * time.Millisecond,
			Coordinator: coord,
		},
	}
	n.table.Store(&Table{})
	mgr, err := n.newManager(0, 1)
	require.NoError(t, err)
	t.Cleanup(func() { _ = mgr.Close() })
	log := memory.NewLog()
	mgr.Promote(log)

	r := &replica{
		n:     n,
		shard: 0,
		tail:  newTail(1<<20, time.Minute),
	}
	r.mgr.Store(mgr)
	rp := newReplicator(r, mgr, log, row.Term, 0, row)
	return rp, log
}

func TestReplicatorMarksLockedCommitLevelTwoWithProposedExpand(t *testing.T) {
	row := ShardRow{
		Epoch:    1,
		Term:     1,
		Primary:  "a",
		Replicas: []string{"a", "b", "c"},
		InSync:   []string{"a"},
	}
	rp, _ := newTestReplicator(t, row, nil)
	rp.lastLSN = 11
	rp.acks["b"] = 10

	// When n == 0 and b is expanding with proposed == true, CommitLevelTwo
	// must wait for b so LSN 11 is not acknowledged before b has it.
	rp.expanding["b"] = &expansion{target: 10, proposed: true, epoch: 1}
	two, all := rp.marksLocked()
	require.Equal(t, uint64(10), two)
	require.Equal(t, uint64(10), all)

	// Once b acknowledges LSN 11, both two and all advance to 11.
	rp.acks["b"] = 11
	two, all = rp.marksLocked()
	require.Equal(t, uint64(11), two)
	require.Equal(t, uint64(11), all)

	// With two proposed expanding followers (b at 11, c at 10) and n == 0,
	// two must wait for the minimum (10) because either could win ExpandInSync.
	rp.acks["c"] = 10
	rp.expanding["c"] = &expansion{target: 10, proposed: true, epoch: 1}
	two, all = rp.marksLocked()
	require.Equal(t, uint64(10), two)
	require.Equal(t, uint64(10), all)

	// Unproposed expanding followers do not hold back two when n == 0.
	delete(rp.expanding, "b")
	rp.expanding["c"] = &expansion{target: 10, proposed: false, epoch: 1}
	two, all = rp.marksLocked()
	require.Equal(t, uint64(11), two)
	require.Equal(t, uint64(10), all)

	// When another node is already in sync (n > 0), a proposed expanding node
	// cannot inflate two.
	rp.row.InSync = []string{"a", "b"}
	rp.acks["b"] = 9
	rp.acks["c"] = 11
	rp.expanding["c"] = &expansion{target: 10, proposed: true, epoch: 1}
	two, all = rp.marksLocked()
	require.Equal(t, uint64(9), two)
	require.Equal(t, uint64(9), all)
}

func TestReplicatorDropsReplacedNodeAndUnblocksCommitAll(t *testing.T) {
	row := ShardRow{
		Epoch:    1,
		Term:     1,
		Primary:  "a",
		Replicas: []string{"a", "b", "c"},
		InSync:   []string{"a"},
	}
	rp, log := newTestReplicator(t, row, nil)

	s := newStubStream()
	fc := &followerConn{
		node:  "b",
		s:     s,
		ready: true,
		wake:  make(chan struct{}, 1),
		done:  make(chan struct{}),
	}
	rp.mu.Lock()
	rp.lastLSN = 5
	rp.conns["b"] = fc
	rp.acks["b"] = 3
	rp.expanding["b"] = &expansion{target: 5, proposed: false, epoch: 1}
	_, b := log.Drain(nil)
	rp.pending = append(rp.pending, pendingHandle{lsn: 5, b: b, at: time.Now()})
	rp.resolveLocked()
	require.Len(t, rp.pending, 1, "CommitLevelAll must wait while b is expanding")
	rp.mu.Unlock()

	// ReplaceNode removes b from row.Replicas and puts d in its seat.
	rp.setRow(ShardRow{
		Epoch:    2,
		Term:     1,
		Primary:  "a",
		Replicas: []string{"a", "d", "c"},
		InSync:   []string{"a"},
	})

	rp.mu.Lock()
	require.NotContains(t, rp.conns, "b", "replaced node connection must be dropped")
	require.NotContains(t, rp.expanding, "b", "replaced node expansion must be deleted")
	require.Empty(t, rp.pending, "CommitLevelAll must unblock after replaced node is dropped")
	rp.mu.Unlock()
	require.True(t, isClosed(s.closed), "replaced node stream must be closed")
}

func TestReplicatorExpandAbortsOnErrRejected(t *testing.T) {
	row := ShardRow{
		Epoch:    1,
		Term:     1,
		Primary:  "a",
		Replicas: []string{"a", "b", "c"},
		InSync:   []string{"a"},
	}
	coord := &rejectProposeCoord{err: ErrRejected}
	rp, log := newTestReplicator(t, row, coord)

	s := newStubStream()
	fc := &followerConn{
		node:  "b",
		s:     s,
		ready: true,
		wake:  make(chan struct{}, 1),
		done:  make(chan struct{}),
	}
	ex := &expansion{target: 5, proposed: true, epoch: 1}
	rp.mu.Lock()
	rp.lastLSN = 6
	rp.conns["b"] = fc
	rp.acks["b"] = 5
	rp.expanding["b"] = ex
	_, b := log.Drain(nil)
	rp.pending = append(rp.pending, pendingHandle{lsn: 6, b: b, at: time.Now()})
	rp.resolveLocked()
	require.Len(t, rp.pending, 1)
	rp.mu.Unlock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		rp.expand("b", ex)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("expand did not abort on ErrRejected")
	}

	rp.mu.Lock()
	require.NotContains(t, rp.expanding, "b")
	require.NotContains(t, rp.conns, "b")
	require.Empty(t, rp.pending, "CommitLevelAll must unblock after rejected ExpandInSync")
	rp.mu.Unlock()
	require.True(t, isClosed(s.closed))
}

// TestReplicatorExpandKeepsFollowerWhenRejectedTryCommitted covers a retry of
// ExpandInSync that the table rejects because an earlier try committed.  the
// row that puts the follower in sync arrives after the rejection.  the
// follower must keep its stream.
func TestReplicatorExpandKeepsFollowerWhenRejectedTryCommitted(t *testing.T) {
	row := ShardRow{
		Epoch:    1,
		Term:     1,
		Primary:  "a",
		Replicas: []string{"a", "b"},
		InSync:   []string{"a"},
	}
	coord := &rejectProposeCoord{err: ErrRejected}
	rp, _ := newTestReplicator(t, row, coord)

	s := newStubStream()
	fc := &followerConn{
		node:  "b",
		s:     s,
		ready: true,
		wake:  make(chan struct{}, 1),
		done:  make(chan struct{}),
	}
	ex := &expansion{target: 5, proposed: true, epoch: 1}
	rp.mu.Lock()
	rp.lastLSN = 5
	rp.conns["b"] = fc
	rp.acks["b"] = 5
	rp.expanding["b"] = ex
	rp.mu.Unlock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		rp.expand("b", ex)
	}()

	time.Sleep(50 * time.Millisecond)
	next := row
	next.Epoch = 2
	next.InSync = []string{"a", "b"}
	rp.setRow(next)

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("expand did not return after the row changed")
	}
	rp.mu.Lock()
	require.Same(t, fc, rp.conns["b"], "a follower in the in-sync set must keep its stream")
	rp.mu.Unlock()
	require.False(t, isClosed(s.closed))
}
