package cluster

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// TestCheckExpandLockedFinishesUnderContinuousUncommittedWrites reproduces the
// 1AZ soak stall where an expanding follower acks every committed record while
// continuous incoming writes keep headLSN strictly ahead of ackedLSN on every
// batch RTT.
func TestCheckExpandLockedFinishesUnderContinuousUncommittedWrites(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	tail := NewTail(1024, 4<<20)
	mt := NewMemTransport(nil)

	const shardID uint32 = 12

	for lsn := uint64(1); lsn <= 10; lsn++ {
		tail.Append(wal.Record{ShardID: shardID, Term: 4, LSN: lsn, Type: wal.RecCreateRun, Payload: []byte("init")})
	}

	var (
		readyPeer   atomic.Value
		readyCh     = make(chan string, 1)
		nextHeadLSN atomic.Uint64
		f2Batches   atomic.Int32
		// readyAfter is the f2 batch count when the expansion finished.  the
		// replicator keeps sending batches to f2 after that.
		readyAfter atomic.Int32
	)
	nextHeadLSN.Store(10)

	mt.Register("f1", func(_ context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		require.Equal(t, MsgReplBatch, msgID)
		batch, err := DecodeReplBatch(payload)
		require.NoError(t, err)
		dur := uint64(10)
		if n := len(batch.Records); n > 0 {
			dur = batch.Records[n-1].LSN
		}
		return MsgReplAck, EncodeReplAck(ReplAckMsg{
			ShardID:    shardID,
			Epoch:      batch.Epoch,
			Term:       batch.Term,
			BootID:     "f1-boot",
			OK:         true,
			DurableLSN: dur,
			AppliedLSN: dur,
		}), nil
	})

	var rep *Replicator
	// While every batch to f2 is in flight, stage a new uncommitted write so
	// headLSN stays strictly ahead of f2's ackedLSN across every RTT.
	mt.Register("f2", func(_ context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		require.Equal(t, MsgReplBatch, msgID)
		batch, err := DecodeReplBatch(payload)
		require.NoError(t, err)
		dur := uint64(10)
		if n := len(batch.Records); n > 0 {
			dur = batch.Records[n-1].LSN
			f2Batches.Add(1)
		}
		lsn := nextHeadLSN.Add(1)
		tail.Append(wal.Record{ShardID: shardID, Term: 4, LSN: lsn, Type: wal.RecCreateRun, Payload: []byte("live")})
		if rep != nil {
			rep.mu.Lock()
			if lsn > rep.headLSN {
				rep.headLSN = lsn
			}
			rep.mu.Unlock()
		}
		clk.Advance(time.Millisecond)
		return MsgReplAck, EncodeReplAck(ReplAckMsg{
			ShardID:    shardID,
			Epoch:      batch.Epoch,
			Term:       batch.Term,
			BootID:     "f2-boot",
			OK:         true,
			DurableLSN: dur,
			AppliedLSN: dur,
		}), nil
	})

	rep = NewReplicator(ReplicatorConfig{
		ShardID:     shardID,
		NodeID:      "p1",
		Term:        4,
		Epoch:       55,
		BaseLSN:     10,
		Replicas:    []string{"p1", "f1", "f2"},
		InSync:      []string{"p1", "f1"},
		Tail:        tail,
		Transport:   mt.Client("p1"),
		Clock:       clk,
		ResolveAddr: func(id string) string { return id },
		OnExpandingReady: func(peerID, _ string) {
			readyAfter.CompareAndSwap(0, f2Batches.Load())
			readyPeer.Store(peerID)
			select {
			case readyCh <- peerID:
			default:
			}
		},
	})
	defer rep.Stop()

	require.True(t, rep.RegisterExpanding("f2", "f2-boot", 8))
	rep.UpdateMembers(56, 4, []string{"p1", "f1", "f2"}, []string{"p1", "f1"}, []string{"f2"})

	lsn11 := nextHeadLSN.Add(1)
	tail.Append(wal.Record{ShardID: shardID, Term: 4, LSN: lsn11, Type: wal.RecCreateRun, Payload: []byte("trigger")})
	rep.mu.Lock()
	if lsn11 > rep.headLSN {
		rep.headLSN = lsn11
	}
	peers := make([]*peerState, 0, len(rep.peers))
	for _, p := range rep.peers {
		peers = append(peers, p)
	}
	rep.mu.Unlock()
	for _, p := range peers {
		signalWake(p.wakeCh)
	}

	select {
	case got := <-readyCh:
		require.Equal(t, "f2", got)
	case <-time.After(3 * time.Second):
		t.Fatalf("OnExpandingReady stalled under continuous writes (headLSN=%d, committed=%d)", rep.HeadLSN(), rep.CommittedLSN())
	}

	require.Equal(t, "f2", readyPeer.Load())
	require.Greater(t, rep.HeadLSN(), uint64(11))
	require.Positive(t, readyAfter.Load())
	require.LessOrEqual(t, readyAfter.Load(), int32(5))
}

// TestCheckExpandLockedWaitsForCommittedAndIgnoresBootIDChange verifies that
// a tableExpanding peer cannot finish below committedLSN, finishes as soon as
// it acks committedLSN even with uncommitted writes ahead, and never fires
// OnExpandingReady on an ack whose BootID changed (aborting expansion).
func TestCheckExpandLockedWaitsForCommittedAndIgnoresBootIDChange(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	tail := NewTail(1024, 4<<20)
	mt := NewMemTransport(nil)
	for lsn := uint64(1); lsn <= 20; lsn++ {
		tail.Append(wal.Record{ShardID: 1, Term: 2, LSN: lsn, Type: wal.RecCreateRun, Payload: []byte("x")})
	}

	var (
		readyCalls atomic.Int32
		slowCalls  atomic.Int32
	)
	mt.Register("f2", func(_ context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		require.Equal(t, MsgReplBatch, msgID)
		batch, err := DecodeReplBatch(payload)
		require.NoError(t, err)
		return MsgReplAck, EncodeReplAck(ReplAckMsg{
			ShardID:    1,
			Epoch:      batch.Epoch,
			Term:       batch.Term,
			BootID:     "f2-boot-NEW",
			OK:         true,
			DurableLSN: 20,
			AppliedLSN: 20,
		}), nil
	})

	rep := NewReplicator(ReplicatorConfig{
		ShardID:     1,
		NodeID:      "p1",
		Term:        2,
		Epoch:       2,
		BaseLSN:     15,
		Tail:        tail,
		Transport:   mt.Client("p1"),
		Clock:       clk,
		ResolveAddr: func(id string) string { return id },
		OnExpandingReady: func(_, _ string) {
			readyCalls.Add(1)
		},
		OnSlowFollower: func(_ string, isHardTimeout bool, _ uint64) {
			if isHardTimeout {
				slowCalls.Add(1)
			}
		},
	})
	defer rep.Stop()
	rep.mu.Lock()
	rep.headLSN = 50
	rep.mu.Unlock()

	p := rep.newPeerLocked("f2", false, true, true, 1)
	p.bootID = "f2-boot-OLD"
	p.seenPostCatchupAck = true

	// Acking below committedLSN (14 < 15) must not finish.
	p.ackedLSN = 14
	act, _ := rep.checkExpandLocked(p, clk.MonoNow())
	require.Equal(t, expandActionNone, act)

	// Acking committedLSN (15) finishes even though headLSN is 50.
	p.ackedLSN = 15
	act, boot := rep.checkExpandLocked(p, clk.MonoNow())
	require.Equal(t, expandActionFinish, act)
	require.Equal(t, "f2-boot-OLD", boot)

	// A heartbeat ack with a changed BootID must abort expansion without firing OnExpandingReady.
	p.hasExpandAttempt = false
	p.ackedLSN = 15
	p.commitWaitLSN = 16
	ok, _ := rep.sendCommitHeartbeat(p, 0, 15, false, 0, 0, 0, false)
	require.True(t, ok)
	require.Zero(t, p.commitWaitLSN)
	require.Equal(t, int32(1), slowCalls.Load())
	require.Equal(t, int32(0), readyCalls.Load())
}
