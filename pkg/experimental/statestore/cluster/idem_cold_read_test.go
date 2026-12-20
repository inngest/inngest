package cluster

import (
	"syscall"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func TestIdemColdReadRevalidation(t *testing.T) {
	for _, mode := range []string{"overlay", "evict", "delete", "panic", "overlap"} {
		t.Run(mode, func(t *testing.T) {
			st := &idemStripe{entries: make(map[idemMapKey]idemEntry)}
			mk := idemMapKey{accountID: "account", key: "key"}
			calls := 0
			get := func(k idemMapKey) (idemEntry, bool, error) {
				calls++
				if !st.mu.TryLock() {
					t.Fatal("stripe held during cold read")
				}
				defer st.mu.Unlock()
				if mode == "panic" {
					panic("read")
				}
				updated := idemEntry{walLSN: 2}
				st.entries[k] = updated
				if mode != "overlay" {
					delete(st.entries, k)
					st.noteColdChangeLocked(k, &updated)
				}
				if mode == "delete" {
					st.noteColdChangeLocked(k, nil)
				}
				if mode == "overlap" {
					cur, found, _, err := st.readColdLocked(k, func(idemMapKey) (idemEntry, bool, error) {
						st.mu.Lock()
						defer st.mu.Unlock()
						st.noteColdChangeLocked(k, &idemEntry{walLSN: 3})
						return updated, true, nil
					})
					require.NoError(t, err)
					require.True(t, found)
					require.EqualValues(t, 3, cur.walLSN)
				}
				return idemEntry{walLSN: 1}, true, nil
			}
			read := func() {
				st.mu.Lock()
				defer st.mu.Unlock()
				ent, ok, overlay, err := st.readColdLocked(mk, get)
				require.NoError(t, err)
				require.Equal(t, mode != "delete", ok)
				require.Equal(t, mode == "overlay", overlay)
				if mode == "overlap" {
					require.EqualValues(t, 3, ent.walLSN)
				} else if ok {
					require.EqualValues(t, 2, ent.walLSN)
				}
			}
			if mode == "panic" {
				require.PanicsWithValue(t, "read", read)
			} else {
				read()
			}
			require.Equal(t, 1, calls)
			require.True(t, st.mu.TryLock())
			defer st.mu.Unlock()
			require.Empty(t, st.coldReads)
		})
	}
}

func TestIdemColdReadOverlapsPebbleDrain(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1700000000, 0))
	w, err := wal.Open(sim.NewSimFS(sim.NewRand(349)), wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	t.Cleanup(func() { require.NoError(t, coord.Close()) })
	s, _ := newTestIdemStoreForMode(t, idemBackendMode{pebble: true}, clk, coord, false, false, 128)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	mk := idemMapKey{accountID: "account", key: "key"}
	st := &s.stripes[idemStripeIndex(mk.accountID, mk.key)]
	run := ulid.ULID{1}
	st.mu.Lock()
	defer st.mu.Unlock()
	result, ok, overlay, err := st.readColdLocked(mk, func(k idemMapKey) (idemEntry, bool, error) {
		old, found, err := s.pebble.get(k)
		require.NoError(t, err)
		require.False(t, found)
		_, status, err := s.Claim(t.Context(), k.accountID, k.key, run, time.Hour)
		require.NoError(t, err)
		require.Equal(t, IdemClaimCreated, status)
		require.NoError(t, s.ReclaimWAL())
		return old, found, nil
	})
	require.NoError(t, err)
	require.True(t, ok)
	require.False(t, overlay)
	require.Equal(t, run, result.runID)
	require.Empty(t, st.coldReads)
}

func newColdExpiryStore(t *testing.T) (*IdemStore, *sim.SimClock) {
	t.Helper()
	clk := sim.NewSimClock(time.Unix(1700000000, 0))
	w, err := wal.Open(sim.NewSimFS(sim.NewRand(349)), wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	t.Cleanup(func() { require.NoError(t, coord.Close()) })
	s, _ := newTestIdemStoreForMode(t, idemBackendMode{pebble: true}, clk, coord, false, false, 128)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	_, status, err := s.Claim(t.Context(), "acct", "key", ulid.ULID{1}, 10*time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, IdemClaimCreated, status)
	require.NoError(t, s.ReclaimWAL())
	require.Zero(t, s.overlayCount.Load())
	return s, clk
}

func TestIdemColdReadCrossesExpiry(t *testing.T) {
	for _, op := range []string{"claim", "lookup", "tombstone"} {
		t.Run(op, func(t *testing.T) {
			s, clk := newColdExpiryStore(t)
			mk := idemMapKey{accountID: "acct", key: "key"}
			st := &s.stripes[idemStripeIndex(mk.accountID, mk.key)]
			ctx := t.Context()
			ttl := 5 * time.Millisecond
			exp := clk.NowMS() + 100
			done := make(chan struct{})
			var status IdemClaimStatus
			var err error
			func() {
				s.pebble.dbMu.Lock()
				defer s.pebble.dbMu.Unlock()
				go func() {
					defer close(done)
					switch op {
					case "claim":
						_, status, err = s.Claim(ctx, "acct", "key", ulid.ULID{2}, ttl)
					case "lookup":
						_, status, err = s.LookupContext(ctx, "acct", "key")
					case "tombstone":
						err = s.TombstoneWithRunID(ctx, "acct", "key", ulid.ULID{2}, exp)
					}
				}()
				require.Eventually(t, func() bool {
					st.mu.RLock()
					defer st.mu.RUnlock()
					return st.coldReads[mk].readers > 0
				}, 5*time.Second, time.Millisecond)
				clk.Advance(11 * time.Millisecond)
			}()
			<-done
			require.NoError(t, err)
			switch op {
			case "claim":
				require.Equal(t, IdemClaimCreated, status)
				clk.Advance(ttl - time.Millisecond)
				got, next, err := s.Claim(ctx, "acct", "key", ulid.ULID{3}, ttl)
				require.NoError(t, err)
				require.Equal(t, IdemClaimExists, next)
				require.Equal(t, ulid.ULID{2}, got)
			case "lookup":
				require.Equal(t, IdemClaimNotFound, status)
			case "tombstone":
				got, next, err := s.LookupContext(ctx, "acct", "key")
				require.NoError(t, err)
				require.Equal(t, IdemClaimTombstone, next)
				require.Equal(t, ulid.ULID{2}, got)
			}
		})
	}
}

func TestIdemStandaloneReadErrorAcrossRestore(t *testing.T) {
	for _, restore := range []bool{false, true} {
		s, _ := newColdExpiryStore(t)
		require.Error(t, s.RebuildFromWAL(0))
		require.True(t, s.rt.NeedsCatchup())
		require.NoError(t, s.rt.UnhealthyError())
		gen := s.rt.StageGen()
		if restore {
			require.NoError(t, s.Restore(nil, 0, 0, 0))
			require.ErrorIs(t, s.recordStandaloneReadError(gen, syscall.EIO), shard.ErrNeedsCatchup)
			require.NoError(t, s.rt.UnhealthyError())
		} else {
			require.NoError(t, s.recordStandaloneReadError(gen, syscall.EIO))
			require.ErrorIs(t, s.rt.UnhealthyError(), syscall.EIO)
		}
	}
}

func TestIdemPrimaryGateAcrossRestore(t *testing.T) {
	s, clk := newColdExpiryStore(t)
	mk := idemMapKey{accountID: "acct", key: "pending"}
	st := &s.stripes[idemStripeIndex(mk.accountID, mk.key)]
	gen := s.rt.StageGen()
	old, err := s.acquirePrimaryKeyGate(t.Context(), mk)
	require.NoError(t, err)
	require.True(t, st.ownsPrimaryGate(mk, old))
	require.NoError(t, s.Restore(nil, 0, 0, 0))
	require.False(t, st.ownsPrimaryGate(mk, old))
	current, err := s.acquirePrimaryKeyGate(t.Context(), mk)
	require.NoError(t, err)
	defer s.releaseUnboundKeyGate(mk, current)
	for _, bypass := range []bool{false, true} {
		op := idemWALOpClaim
		if bypass {
			op = idemWALOpTombstone
		}
		payload := encodeIdemWALPayload(op, mk.accountID, mk.key, ulid.ULID{2}, clk.NowMS()+100)
		_, err = s.stagePrimaryKey(mk, old, s.rt.StageGen(), payload, bypass)
		require.ErrorIs(t, err, shard.ErrFenced)
		_, err = s.stagePrimaryKey(mk, current, gen, payload, bypass)
		require.ErrorIs(t, err, shard.ErrFenced)
	}
	s.releaseUnboundKeyGate(mk, old)
	require.True(t, st.ownsPrimaryGate(mk, current))
	require.Zero(t, s.engAdapter.staging.Len())
}
