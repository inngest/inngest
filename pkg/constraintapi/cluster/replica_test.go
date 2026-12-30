package cluster

import (
	"context"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/constraintapi/memory"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/stretchr/testify/require"
)

func TestReplicaFenceWaitsForInFlightStop(t *testing.T) {
	t.Run("idle stopping follower", func(t *testing.T) {
		n := &Node{
			cfg: Config{
				Name:        "n0",
				AckTimeout:  300 * time.Millisecond,
				DialBackoff: 10 * time.Millisecond,
			},
			ctx: context.Background(),
		}
		n.table.Store(&Table{})

		r, err := newReplica(n, 0, 1, ShardRow{
			Nonce:    1,
			Epoch:    1,
			Term:     1,
			Primary:  "n1",
			Replicas: []string{"n0", "n1"},
			InSync:   []string{"n0", "n1"},
		})
		require.NoError(t, err)
		t.Cleanup(func() { r.close() })

		// Attach a follower whose done channel we control so fol.stop() blocks
		// while idle() is in flight.
		fol := newFollower(r, "n1", 1)
		r.mu.Lock()
		r.fol = fol
		r.term = 1
		r.mu.Unlock()

		idleDone := make(chan struct{})
		go func() {
			defer close(idleDone)
			r.idle()
		}()

		// Wait until idle() has detached r.fol and is blocked inside fol.stop().
		eventually(t, 2*time.Second, func() bool {
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.fol == nil && len(r.stopping) == 1
		}, "idle did not detach follower")

		type fenceRes struct {
			lsn uint64
			ok  bool
		}
		fenced := make(chan fenceRes, 1)
		go func() {
			lsn, ok := r.fence(2)
			fenced <- fenceRes{lsn: lsn, ok: ok}
		}()

		// fence() must NOT return while fol.stop() is still running.
		select {
		case res := <-fenced:
			t.Fatalf("fence returned early before fol.stop() finished: %+v", res)
		case <-time.After(30 * time.Millisecond):
		}

		// Simulate follower finishing its last batch and exiting.
		r.lastLSN.Store(42)
		close(fol.done)

		select {
		case res := <-fenced:
			require.True(t, res.ok)
			require.Equal(t, uint64(42), res.lsn)
		case <-time.After(2 * time.Second):
			t.Fatal("fence did not return after fol.stop() finished")
		}
		<-idleDone
	})

	t.Run("follow stopping replicator", func(t *testing.T) {
		co := NewMemCoordinator(time.Hour, time.Hour)
		t.Cleanup(func() { _ = co.Close() })
		n := &Node{
			cfg: Config{
				Name:        "n0",
				AckTimeout:  300 * time.Millisecond,
				DialBackoff: 10 * time.Millisecond,
				Coordinator: co.Node("n0"),
			},
			ctx: context.Background(),
		}
		n.table.Store(&Table{})

		row := ShardRow{
			Nonce:    1,
			Epoch:    1,
			Term:     1,
			Primary:  "n0",
			Replicas: []string{"n0", "n1"},
			InSync:   []string{"n0", "n1"},
		}
		r, err := newReplica(n, 0, 1, row)
		require.NoError(t, err)
		t.Cleanup(func() { r.close() })

		// Build a replicator whose done channel we control so rep.stop() blocks
		// while follow() is in flight.
		rp, _ := newTestReplicator(t, row, co.Node("n0"))
		rp.r = r
		r.mu.Lock()
		r.mode = modePrimary
		r.primaryTerm = 1
		r.term = 1
		r.rep = rp
		r.open.Store(true)
		r.mu.Unlock()

		followDone := make(chan struct{})
		go func() {
			defer close(followDone)
			r.follow(ShardRow{
				Nonce:    1,
				Epoch:    2,
				Term:     2,
				Primary:  "n1",
				Replicas: []string{"n0", "n1"},
				InSync:   []string{"n0", "n1"},
			})
		}()

		eventually(t, 2*time.Second, func() bool {
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.rep == nil && len(r.stopping) == 1
		}, "follow did not detach replicator")

		type fenceRes struct {
			lsn uint64
			ok  bool
		}
		fenced := make(chan fenceRes, 1)
		go func() {
			lsn, ok := r.fence(2)
			fenced <- fenceRes{lsn: lsn, ok: ok}
		}()

		select {
		case res := <-fenced:
			t.Fatalf("fence returned early before rep.stop() finished: %+v", res)
		case <-time.After(30 * time.Millisecond):
		}

		// Let rep.stop() finish draining.
		r.lastLSN.Store(99)
		close(rp.done)

		select {
		case res := <-fenced:
			require.True(t, res.ok)
			require.Equal(t, uint64(99), res.lsn)
		case <-time.After(2 * time.Second):
			t.Fatal("fence did not return after rep.stop() finished")
		}
		<-followDone
	})
}

func TestReplicaFollowDoesNotRegressTerm(t *testing.T) {
	co := NewMemCoordinator(time.Hour, time.Hour)
	t.Cleanup(func() { _ = co.Close() })
	n := &Node{
		cfg: Config{
			Name:        "n0",
			AckTimeout:  300 * time.Millisecond,
			DialBackoff: 10 * time.Millisecond,
			Coordinator: co.Node("n0"),
		},
		ctx: context.Background(),
	}
	n.table.Store(&Table{})

	row := ShardRow{
		Nonce:    1,
		Epoch:    1,
		Term:     1,
		Primary:  "n0",
		Replicas: []string{"n0", "n1"},
		InSync:   []string{"n0", "n1"},
	}
	r, err := newReplica(n, 0, 1, row)
	require.NoError(t, err)
	t.Cleanup(func() { r.close() })

	// Attach a replicator whose done channel we control so follow() blocks in
	// finishStop() after unlocking r.mu.
	rp, _ := newTestReplicator(t, row, co.Node("n0"))
	rp.r = r
	r.mu.Lock()
	r.mode = modePrimary
	r.primaryTerm = 1
	r.term = 1
	r.rep = rp
	r.open.Store(true)
	r.mu.Unlock()

	followDone := make(chan struct{})
	go func() {
		defer close(followDone)
		// n0 is out of InSync so follow() proceeds through replaceManager()
		// and re-acquires r.mu instead of returning early in shrinkSelf().
		r.follow(ShardRow{
			Nonce:    1,
			Epoch:    2,
			Term:     2,
			Primary:  "n1",
			Replicas: []string{"n0", "n1"},
			InSync:   []string{"n1"},
		})
	}()

	eventually(t, 2*time.Second, func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.rep == nil && len(r.stopping) == 1
	}, "follow did not detach replicator")

	type fenceRes struct {
		lsn uint64
		ok  bool
	}
	fenced := make(chan fenceRes, 1)
	go func() {
		lsn, ok := r.fence(5)
		fenced <- fenceRes{lsn: lsn, ok: ok}
	}()

	eventually(t, 2*time.Second, func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.term == 5
	}, "fence did not advance term")

	// Unblock rep.stop() so follow(term=2) resumes and re-locks r.mu.
	close(rp.done)

	select {
	case res := <-fenced:
		require.True(t, res.ok)
	case <-time.After(2 * time.Second):
		t.Fatal("fence did not return after rep.stop() finished")
	}

	select {
	case <-followDone:
	case <-time.After(2 * time.Second):
		t.Fatal("follow did not return after rep.stop() finished")
	}

	r.mu.Lock()
	term := r.term
	fol := r.fol
	r.mu.Unlock()
	require.Equal(t, uint64(5), term)
	require.Nil(t, fol)
}

func TestReplicaFenceRejectsInvalidStateAfterStop(t *testing.T) {
	cases := []struct {
		name      string
		invalidate func(t *testing.T, r *replica, fol *follower)
	}{
		{
			name: "becomes modeBroken while stopping",
			invalidate: func(_ *testing.T, r *replica, fol *follower) {
				r.markBroken(fol)
			},
		},
		{
			name: "becomes transferring while stopping",
			invalidate: func(t *testing.T, r *replica, _ *follower) {
				_, err := r.beginTransfer()
				require.NoError(t, err)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			n := &Node{
				cfg: Config{
					Name:        "n0",
					AckTimeout:  300 * time.Millisecond,
					DialBackoff: 10 * time.Millisecond,
				},
				ctx: context.Background(),
			}
			n.table.Store(&Table{})

			r, err := newReplica(n, 0, 1, ShardRow{
				Nonce:    1,
				Epoch:    1,
				Term:     1,
				Primary:  "n1",
				Replicas: []string{"n0", "n1"},
				InSync:   []string{"n0", "n1"},
			})
			require.NoError(t, err)
			t.Cleanup(func() { r.close() })

			fol := newFollower(r, "n1", 1)
			r.mu.Lock()
			r.mode = modeFollower
			r.fol = fol
			r.term = 1
			r.mu.Unlock()
			r.lastLSN.Store(42)

			type fenceRes struct {
				lsn uint64
				ok  bool
			}
			fenced := make(chan fenceRes, 1)
			go func() {
				lsn, ok := r.fence(2)
				fenced <- fenceRes{lsn: lsn, ok: ok}
			}()

			eventually(t, 2*time.Second, func() bool {
				r.mu.Lock()
				defer r.mu.Unlock()
				return r.fol == nil && len(r.stopping) == 1
			}, "fence did not detach follower")

			tc.invalidate(t, r, fol)
			close(fol.done)

			select {
			case res := <-fenced:
				require.False(t, res.ok)
				require.Equal(t, uint64(0), res.lsn)
			case <-time.After(2 * time.Second):
				t.Fatal("fence did not return after fol.stop() finished")
			}
		})
	}
}

func TestReplicaFenceRejectsSupersededTerm(t *testing.T) {
	co := NewMemCoordinator(time.Hour, time.Hour)
	t.Cleanup(func() { _ = co.Close() })
	n := &Node{
		cfg: Config{
			Name:        "n0",
			AckTimeout:  300 * time.Millisecond,
			DialBackoff: 10 * time.Millisecond,
			Coordinator: co.Node("n0"),
		},
		ctx: context.Background(),
	}
	n.table.Store(&Table{})

	row := ShardRow{
		Nonce:    1,
		Epoch:    1,
		Term:     1,
		Primary:  "n1",
		Replicas: []string{"n0", "n1"},
		InSync:   []string{"n0", "n1"},
	}
	r, err := newReplica(n, 0, 1, row)
	require.NoError(t, err)
	t.Cleanup(func() { r.close() })

	fol := newFollower(r, "n1", 1)
	r.mu.Lock()
	r.mode = modeFollower
	r.fol = fol
	r.term = 1
	r.mu.Unlock()
	r.lastLSN.Store(42)

	type fenceRes struct {
		lsn uint64
		ok  bool
	}
	fenced2 := make(chan fenceRes, 1)
	go func() {
		lsn, ok := r.fence(2)
		fenced2 <- fenceRes{lsn: lsn, ok: ok}
	}()

	eventually(t, 2*time.Second, func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.fol == nil && len(r.stopping) == 1
	}, "fence(2) did not detach follower")

	// A higher-term fence(3) arrives while fence(2) is waiting on fol.stop().
	fenced3 := make(chan fenceRes, 1)
	go func() {
		lsn, ok := r.fence(3)
		fenced3 <- fenceRes{lsn: lsn, ok: ok}
	}()

	eventually(t, 2*time.Second, func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.term == 3
	}, "fence(3) did not advance term")

	close(fol.done)

	res2 := <-fenced2
	require.False(t, res2.ok, "superseded fence(2) must return ok=false")
	require.Equal(t, uint64(0), res2.lsn)

	res3 := <-fenced3
	require.True(t, res3.ok, "winning fence(3) must return ok=true")
	require.Equal(t, uint64(42), res3.lsn)
}

func TestReplicaApplyTailDoesNotAdvanceLSNOnApplyError(t *testing.T) {
	co := NewMemCoordinator(time.Hour, time.Hour)
	t.Cleanup(func() { _ = co.Close() })
	n := &Node{
		cfg: Config{
			Name:        "n0",
			AckTimeout:  300 * time.Millisecond,
			DialBackoff: 10 * time.Millisecond,
			Coordinator: co.Node("n0"),
		},
		ctx:  context.Background(),
		logr: logger.StdlibLogger(context.Background()),
	}
	n.table.Store(&Table{})

	row := ShardRow{
		Nonce:    1,
		Epoch:    1,
		Term:     1,
		Primary:  "n1",
		Replicas: []string{"n0", "n1"},
		InSync:   []string{"n0", "n1"},
	}
	r, err := newReplica(n, 0, 1, row)
	require.NoError(t, err)
	t.Cleanup(func() { r.close() })

	// RecGrant referencing an unknown constraint set causes mgr.Apply to fail.
	badRecs := []memory.Record{{Kind: memory.RecGrant, SetID: 999}}
	data := AppendRecords(nil, badRecs)

	ok := r.applyTail(context.Background(), TailReply{
		OK:       true,
		FirstLSN: 1,
		Count:    1,
		Data:     data,
	})
	require.False(t, ok)
	require.Equal(t, uint64(0), r.lastLSN.Load(), "lastLSN must not advance when mgr.Apply fails")
	_, tailRecords := r.tail.size()
	require.Equal(t, 0, tailRecords, "tail must not record entries when mgr.Apply fails")
	r.mu.Lock()
	mode := r.mode
	r.mu.Unlock()
	require.Equal(t, modeBroken, mode)
}
