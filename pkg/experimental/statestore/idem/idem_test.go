package idem_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/idem"
	"github.com/inngest/inngest/pkg/experimental/statestore/outbox"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

type partitionBackend interface {
	Reader() outbox.PartitionReader
	Apply(fn func(w outbox.BatchWriter) error, seq uint64) error
}

type pebblePartitionBackend struct {
	h *pebblepool.PartitionHandle
}

func (b *pebblePartitionBackend) Reader() outbox.PartitionReader {
	return outbox.NewPebbleReader(b.h)
}

func (b *pebblePartitionBackend) Apply(fn func(w outbox.BatchWriter) error, seq uint64) error {
	return b.h.Apply(func(w *pebblepool.PartitionWriter) error {
		return fn(outbox.NewPebbleWriter(w))
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: seq}, seq)
}

type memPartitionBackend struct {
	h *pebblepool.MemPartitionHandle
}

func (b *memPartitionBackend) Reader() outbox.PartitionReader {
	return outbox.NewMemReader(b.h)
}

func (b *memPartitionBackend) Apply(fn func(w outbox.BatchWriter) error, seq uint64) error {
	return b.h.Apply(func(w *pebblepool.MemPartitionWriter) error {
		return fn(outbox.NewMemWriter(w))
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: seq}, seq)
}

func forEachBackend(t *testing.T, fn func(t *testing.T, makePart func(groupID uint32, partID partition.PartitionID) partitionBackend)) {
	t.Helper()

	t.Run("pebble", func(t *testing.T) {
		ctx := context.Background()
		pool, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:    t.TempDir(),
			Class:  pebblepool.ClassKV,
			NumDBs: 1,
		})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, pool.Close()) })

		fn(t, func(groupID uint32, partID partition.PartitionID) partitionBackend {
			h, err := pool.CreatePartition(ctx, groupID, partID, 1)
			require.NoError(t, err)
			t.Cleanup(func() { _ = h.Close() })
			return &pebblePartitionBackend{h: h}
		})
	})

	t.Run("mem", func(t *testing.T) {
		ctx := context.Background()
		pool, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, nil)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, pool.Close()) })

		fn(t, func(groupID uint32, partID partition.PartitionID) partitionBackend {
			h, err := pool.CreatePartition(ctx, groupID, partID, 1)
			require.NoError(t, err)
			t.Cleanup(func() { _ = h.Close() })
			return &memPartitionBackend{h: h}
		})
	})
}

func makeULID(n byte) ulid.ULID {
	var id ulid.ULID
	id[0] = 0x01
	id[15] = n
	return id
}

func countPrefix(t *testing.T, r outbox.PartitionReader, prefix byte) int {
	t.Helper()
	n := 0
	require.NoError(t, r.ScanPrefix([]byte{prefix}, func(_, _ []byte) error {
		n++
		return nil
	}))
	return n
}

func runLogicalKey(runID ulid.ULID) []byte {
	k := make([]byte, 1+16)
	k[0] = 0x05 // disjoint Run domain prefix
	copy(k[1:], runID[:])
	return k
}

func TestIdemCoreLifecycleParity(t *testing.T) {
	forEachBackend(t, func(t *testing.T, makePart func(uint32, partition.PartitionID) partitionBackend) {
		p := makePart(1, 10)
		k := idem.Key{AccountID: "acct-1", Key: "k1"}
		r1 := makeULID(1)
		r2 := makeULID(2)

		// Lookup on absent key returns StatusNotFound.
		ent, ok, err := idem.Lookup(p.Reader(), k, 1000)
		require.NoError(t, err)
		require.False(t, ok)
		require.Equal(t, idem.StatusNotFound, ent.Status)

		// Validation checks.
		require.ErrorIs(t, p.Apply(func(w outbox.BatchWriter) error {
			_, err := idem.ApplyClaimIfAbsent(p.Reader(), w, k, ulid.ULID{}, 1000, 500, 1)
			return err
		}, 1), idem.ErrInvalidRunID)
		require.ErrorIs(t, p.Apply(func(w outbox.BatchWriter) error {
			_, err := idem.ApplyClaimIfAbsent(p.Reader(), w, k, r1, 1000, 0, 1)
			return err
		}, 1), idem.ErrInvalidTTL)
		require.ErrorIs(t, p.Apply(func(w outbox.BatchWriter) error {
			_, err := idem.ApplyClaimIfAbsent(p.Reader(), w, k, r1, math.MaxInt64-5, 10, 1)
			return err
		}, 1), idem.ErrInvalidTTL)

		// ClaimIfAbsent creates active entry + expiry index.
		var claimRes idem.ClaimResult
		require.NoError(t, p.Apply(func(w outbox.BatchWriter) error {
			var err error
			claimRes, err = idem.ApplyClaimIfAbsent(p.Reader(), w, k, r1, 1000, 500, 1)
			return err
		}, 1))
		require.True(t, claimRes.Created)
		require.Equal(t, idem.StatusActive, claimRes.Status)
		require.Equal(t, r1, claimRes.OwnerRunID)
		require.Equal(t, int64(1500), claimRes.ExpiresAtMS)
		require.Equal(t, 1, countPrefix(t, p.Reader(), 0x40))
		require.Equal(t, 1, countPrefix(t, p.Reader(), 0x41))

		// Competing claim while unexpired returns existing owner with Created=false.
		require.NoError(t, p.Apply(func(w outbox.BatchWriter) error {
			var err error
			claimRes, err = idem.ApplyClaimIfAbsent(p.Reader(), w, k, r2, 1200, 500, 2)
			return err
		}, 2))
		require.False(t, claimRes.Created)
		require.Equal(t, idem.StatusActive, claimRes.Status)
		require.Equal(t, r1, claimRes.OwnerRunID)
		require.Equal(t, int64(1500), claimRes.ExpiresAtMS)

		// TombstoneIfOwner rejects wrong owner with ErrOwnerMismatch and zero writes.
		require.ErrorIs(t, p.Apply(func(w outbox.BatchWriter) error {
			_, err := idem.ApplyTombstoneIfOwner(p.Reader(), w, k, r2, 1200, 1400, 3)
			return err
		}, 3), idem.ErrOwnerMismatch)

		// TombstoneIfOwner never extends expiry when origExpiresAtMS > current.
		var tombRes idem.TombstoneResult
		require.NoError(t, p.Apply(func(w outbox.BatchWriter) error {
			var err error
			tombRes, err = idem.ApplyTombstoneIfOwner(p.Reader(), w, k, r1, 1200, 9999, 4)
			return err
		}, 4))
		require.True(t, tombRes.Tombstoned)
		require.Equal(t, int64(1500), tombRes.ExpiresAtMS)
		require.Equal(t, 1, countPrefix(t, p.Reader(), 0x41))

		// Idempotent re-tombstone without shortening is a no-op (Tombstoned=false).
		require.NoError(t, p.Apply(func(w outbox.BatchWriter) error {
			var err error
			tombRes, err = idem.ApplyTombstoneIfOwner(p.Reader(), w, k, r1, 1200, 1500, 5)
			return err
		}, 5))
		require.False(t, tombRes.Tombstoned)
		require.Equal(t, int64(1500), tombRes.ExpiresAtMS)

		// Genuine expiry shortening Min(1500, 1300) = 1300 updates 0x41 index cleanly.
		require.NoError(t, p.Apply(func(w outbox.BatchWriter) error {
			var err error
			tombRes, err = idem.ApplyTombstoneIfOwner(p.Reader(), w, k, r1, 1200, 1300, 6)
			return err
		}, 6))
		require.True(t, tombRes.Tombstoned)
		require.Equal(t, int64(1300), tombRes.ExpiresAtMS)
		require.Equal(t, 1, countPrefix(t, p.Reader(), 0x41), "old 0x41 key must be deleted on expiry shortening")

		// Verify OrigExpiresAtMS is preserved at 1500 while ExpiresAtMS is 1300.
		ent, ok, err = idem.Lookup(p.Reader(), k, 1250)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, idem.StatusTombstone, ent.Status)
		require.Equal(t, r1, ent.RunID)
		require.Equal(t, int64(1300), ent.ExpiresAtMS)
		require.Equal(t, int64(1500), ent.OrigExpiresAtMS)

		// ReleaseClaim on tombstoned key MUST be a safe no-op (never erases tombstone!).
		var relRes idem.ReleaseResult
		require.NoError(t, p.Apply(func(w outbox.BatchWriter) error {
			var err error
			relRes, err = idem.ApplyReleaseClaim(p.Reader(), w, k, r1, 1250)
			return err
		}, 7))
		require.False(t, relRes.Released)
		require.Equal(t, idem.StatusTombstone, relRes.CurrentStatus)
		require.Equal(t, r1, relRes.CurrentOwner)

		// Lookup at nowMS == 1300 sees StatusNotFound (expired), while raw entry remains until sweep or re-claim.
		ent, ok, err = idem.Lookup(p.Reader(), k, 1300)
		require.NoError(t, err)
		require.False(t, ok)
		require.Equal(t, idem.StatusNotFound, ent.Status)

		// Re-claim after expiry cleans up stale 0x41 index entry (no orphan leak!).
		require.NoError(t, p.Apply(func(w outbox.BatchWriter) error {
			var err error
			claimRes, err = idem.ApplyClaimIfAbsent(p.Reader(), w, k, r2, 1300, 700, 8)
			return err
		}, 8))
		require.True(t, claimRes.Created)
		require.Equal(t, r2, claimRes.OwnerRunID)
		require.Equal(t, int64(2000), claimRes.ExpiresAtMS)
		require.Equal(t, 1, countPrefix(t, p.Reader(), 0x40))
		require.Equal(t, 1, countPrefix(t, p.Reader(), 0x41))

		// ReleaseClaim with wrong owner r1 is a safe no-op.
		require.NoError(t, p.Apply(func(w outbox.BatchWriter) error {
			var err error
			relRes, err = idem.ApplyReleaseClaim(p.Reader(), w, k, r1, 1500)
			return err
		}, 9))
		require.False(t, relRes.Released)
		require.Equal(t, idem.StatusActive, relRes.CurrentStatus)
		require.Equal(t, r2, relRes.CurrentOwner)

		// ReleaseClaim with matching owner r2 deletes both primary and expiry index.
		require.NoError(t, p.Apply(func(w outbox.BatchWriter) error {
			var err error
			relRes, err = idem.ApplyReleaseClaim(p.Reader(), w, k, r2, 1500)
			return err
		}, 10))
		require.True(t, relRes.Released)
		require.Equal(t, idem.StatusNotFound, relRes.CurrentStatus)
		require.Equal(t, 0, countPrefix(t, p.Reader(), 0x40))
		require.Equal(t, 0, countPrefix(t, p.Reader(), 0x41))

		// Tombstone on absent key writes tombstone ONLY when origExpiresAtMS > nowMS.
		require.NoError(t, p.Apply(func(w outbox.BatchWriter) error {
			var err error
			tombRes, err = idem.ApplyTombstoneIfOwner(p.Reader(), w, k, r2, 1500, 1500, 11)
			return err
		}, 11))
		require.False(t, tombRes.Tombstoned)
		require.Equal(t, 0, countPrefix(t, p.Reader(), 0x40))

		require.NoError(t, p.Apply(func(w outbox.BatchWriter) error {
			var err error
			tombRes, err = idem.ApplyTombstoneIfOwner(p.Reader(), w, k, r2, 1500, 1900, 12)
			return err
		}, 12))
		require.True(t, tombRes.Tombstoned)
		require.Equal(t, int64(1900), tombRes.ExpiresAtMS)
		require.Equal(t, 1, countPrefix(t, p.Reader(), 0x40))
		require.Equal(t, 1, countPrefix(t, p.Reader(), 0x41))
	})
}

func TestSweepExpiredBoundedAndOrphanSafe(t *testing.T) {
	forEachBackend(t, func(t *testing.T, makePart func(uint32, partition.PartitionID) partitionBackend) {
		p := makePart(1, 11)
		k1 := idem.Key{AccountID: "a", Key: "k1"}
		k2 := idem.Key{AccountID: "a", Key: "k2"}
		k3 := idem.Key{AccountID: "a", Key: "k3"}
		kLive := idem.Key{AccountID: "a", Key: "kLive"}

		require.NoError(t, p.Apply(func(w outbox.BatchWriter) error {
			if _, err := idem.ApplyClaimIfAbsent(p.Reader(), w, k1, makeULID(1), 100, 50, 1); err != nil {
				return err
			}
			if _, err := idem.ApplyClaimIfAbsent(p.Reader(), w, k2, makeULID(2), 100, 100, 2); err != nil {
				return err
			}
			if _, err := idem.ApplyClaimIfAbsent(p.Reader(), w, k3, makeULID(3), 100, 150, 3); err != nil {
				return err
			}
			if _, err := idem.ApplyClaimIfAbsent(p.Reader(), w, kLive, makeULID(4), 100, 900, 4); err != nil {
				return err
			}
			// Inject an orphan older 0x41 index entry for kLive (simulating a lingered index key).
			orphanKey, err := idem.EncodeExpiryKey(120, kLive)
			if err != nil {
				return err
			}
			return w.Set(orphanKey, nil)
		}, 4))

		// First bounded sweep at cutoff=250 with limit=2:
		// Sorted expiry index keys: 120(kLive orphan), 150(k1), 200(k2), 250(k3), 1000(kLive live).
		var res idem.SweepResult
		require.NoError(t, p.Apply(func(w outbox.BatchWriter) error {
			var err error
			res, err = idem.ApplySweepExpired(p.Reader(), w, 250, 2)
			return err
		}, 5))
		require.Equal(t, 2, res.Scanned)
		require.Equal(t, 1, res.Deleted, "orphan index key must NOT delete live kLive primary")
		require.True(t, res.HasMore)

		// kLive primary must still be alive and intact!
		ent, ok, err := idem.Lookup(p.Reader(), kLive, 250)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, makeULID(4), ent.RunID)
		require.Equal(t, int64(1000), ent.ExpiresAtMS)

		// Second bounded sweep at cutoff=250 with limit=2 sweeps k2(200) and k3(250); next is 1000 > 250 so HasMore=false!
		require.NoError(t, p.Apply(func(w outbox.BatchWriter) error {
			var err error
			res, err = idem.ApplySweepExpired(p.Reader(), w, 250, 2)
			return err
		}, 6))
		require.Equal(t, 2, res.Scanned)
		require.Equal(t, 2, res.Deleted)
		require.False(t, res.HasMore, "next key at 1000 > cutoff 250, so HasMore must be false")

		require.Equal(t, 1, countPrefix(t, p.Reader(), 0x40))
		require.Equal(t, 1, countPrefix(t, p.Reader(), 0x41))

		// Sweep at math.MaxInt64 safely sweeps remaining key via [0x41, 0x42) upper bound.
		require.NoError(t, p.Apply(func(w outbox.BatchWriter) error {
			var err error
			res, err = idem.ApplySweepExpired(p.Reader(), w, math.MaxInt64, 10)
			return err
		}, 7))
		require.Equal(t, 1, res.Scanned)
		require.Equal(t, 1, res.Deleted)
		require.False(t, res.HasMore)
		require.Equal(t, 0, countPrefix(t, p.Reader(), 0x40))
		require.Equal(t, 0, countPrefix(t, p.Reader(), 0x41))
	})
}

func TestColocatedClaimAndCreateAndDeleteRunRetention(t *testing.T) {
	forEachBackend(t, func(t *testing.T, makePart func(uint32, partition.PartitionID) partitionBackend) {
		p := makePart(1, 12)
		k := idem.Key{AccountID: "acct", Key: "k-coloc"}
		r1 := makeULID(10)
		r2 := makeULID(11)

		// Callback error must leave ZERO writes AND ZERO outbox trace events (full Overlay atomicity!).
		errBoom := errors.New("boom")
		var leakedOutboxEvents []outbox.TraceEvent
		err := p.Apply(func(w outbox.BatchWriter) error {
			tw := outbox.WithTraceSink(w, outbox.TraceSinkFunc(func(ev outbox.TraceEvent) {
				leakedOutboxEvents = append(leakedOutboxEvents, ev)
			}))
			_, cErr := idem.ApplyColocatedClaimAndCreate(p.Reader(), tw, k, r1, 100, 200, 1, func(r outbox.PartitionReader, bw outbox.BatchWriter) error {
				// RYOW check: newly staged claim is immediately readable inside createRun!
				ent, found, lErr := idem.Lookup(r, k, 100)
				require.NoError(t, lErr)
				require.True(t, found)
				require.Equal(t, r1, ent.RunID)

				if err := bw.Set(runLogicalKey(r1), []byte("should-not-commit")); err != nil {
					return err
				}
				if err := outbox.ApplyStageIntent(r, bw, outbox.Intent{
					Key:        outbox.OpKey{SourcePartID: 12, SourceOpID: 1},
					DestPartID: 99,
					Kind:       outbox.OpKindEnqueue,
					Payload:    []byte("enq-discard"),
				}); err != nil {
					return err
				}
				return errBoom
			})
			return cErr
		}, 1)
		require.ErrorIs(t, err, errBoom)
		require.Empty(t, leakedOutboxEvents, "errored createRun must NOT leak buffered outbox trace events")
		require.Equal(t, 0, countPrefix(t, p.Reader(), 0x40))
		require.Equal(t, 0, countPrefix(t, p.Reader(), 0x41))
		pending, pErr := outbox.PendingIntents(p.Reader(), 0)
		require.NoError(t, pErr)
		require.Empty(t, pending, "errored createRun must NOT leak staged outbox intents")
		_, found, err := p.Reader().Get(runLogicalKey(r1))
		require.NoError(t, err)
		require.False(t, found)

		// Successful single-batch colocated ClaimIfAbsent + CreateRun + chained OpKindEnqueue.
		createCalls := 0
		var res idem.ClaimResult
		require.NoError(t, p.Apply(func(w outbox.BatchWriter) error {
			tw := outbox.WithTraceSink(w, outbox.TraceSinkFunc(func(ev outbox.TraceEvent) {
				leakedOutboxEvents = append(leakedOutboxEvents, ev)
			}))
			var cErr error
			res, cErr = idem.ApplyColocatedClaimAndCreate(p.Reader(), tw, k, r1, 100, 200, 1, func(r outbox.PartitionReader, bw outbox.BatchWriter) error {
				createCalls++
				if err := bw.Set(runLogicalKey(r1), []byte("run-r1")); err != nil {
					return err
				}
				return outbox.ApplyStageIntent(r, bw, outbox.Intent{
					Key:        outbox.OpKey{SourcePartID: 12, SourceOpID: 1},
					DestPartID: 99,
					Kind:       outbox.OpKindEnqueue,
					Payload:    []byte("enq-r1"),
				})
			})
			return cErr
		}, 1))
		require.True(t, res.Created)
		require.Equal(t, 1, createCalls)
		require.Len(t, leakedOutboxEvents, 1)
		require.Equal(t, outbox.TraceStageIntent, leakedOutboxEvents[0].Kind)
		pending, pErr = outbox.PendingIntents(p.Reader(), 0)
		require.NoError(t, pErr)
		require.Len(t, pending, 1)
		require.Equal(t, outbox.OpKindEnqueue, pending[0].Kind)

		// Retry after lost reply must NOT invoke createRun.
		require.NoError(t, p.Apply(func(w outbox.BatchWriter) error {
			var cErr error
			res, cErr = idem.ApplyColocatedClaimAndCreate(p.Reader(), w, k, r2, 150, 200, 2, func(_ outbox.PartitionReader, bw outbox.BatchWriter) error {
				createCalls++
				return bw.Set(runLogicalKey(r2), []byte("run-r2"))
			})
			return cErr
		}, 2))
		require.False(t, res.Created)
		require.Equal(t, r1, res.OwnerRunID)
		require.Equal(t, 1, createCalls)

		// Tombstone, then DeleteRun -> unexpired tombstone MUST remain intact!
		require.NoError(t, p.Apply(func(w outbox.BatchWriter) error {
			_, tErr := idem.ApplyTombstoneIfOwner(p.Reader(), w, k, r1, 150, 250, 3)
			return tErr
		}, 3))
		require.NoError(t, p.Apply(func(w outbox.BatchWriter) error {
			return w.Delete(runLogicalKey(r1))
		}, 4))

		_, runFound, err := p.Reader().Get(runLogicalKey(r1))
		require.NoError(t, err)
		require.False(t, runFound)

		ent, ok, err := idem.Lookup(p.Reader(), k, 200)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, idem.StatusTombstone, ent.Status)
		require.Equal(t, r1, ent.RunID)
		require.Equal(t, int64(250), ent.ExpiresAtMS)
	})
}

func TestExternalClaimOutboxAndLiveMigrationG1G2G1(t *testing.T) {
	ctx := context.Background()
	pool, err := pebblepool.Open(pebblepool.PoolConfig{
		Dir:    t.TempDir(),
		Class:  pebblepool.ClassKV,
		NumDBs: 2,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })

	const (
		groupG1 uint32                = 1
		groupG2 uint32                = 2
		pIdem   partition.PartitionID = 100
		pRun    partition.PartitionID = 200
	)

	idemH, err := pool.CreatePartition(ctx, groupG1, pIdem, 1)
	require.NoError(t, err)
	runH, err := pool.CreatePartition(ctx, groupG2, pRun, 1)
	require.NoError(t, err)
	t.Cleanup(func() {
		if idemH != nil {
			_ = idemH.Close()
		}
		if runH != nil {
			_ = runH.Close()
		}
	})

	migratePart := func(h *pebblepool.PartitionHandle, fromGroup, toGroup uint32, partID partition.PartitionID, newEpoch uint64) *pebblepool.PartitionHandle {
		var entries []pebblepool.Entry
		meta, expErr := pebblepool.ExportPartition(ctx, h, func(lk, val []byte) error {
			entries = append(entries, pebblepool.Entry{
				Key:   append([]byte(nil), lk...),
				Value: append([]byte(nil), val...),
			})
			return nil
		})
		require.NoError(t, expErr)
		meta.State = pebblepool.StateActive
		meta.OwnershipEpoch = newEpoch
		_, impErr := pebblepool.ImportPartition(ctx, pool.DBForGroup(toGroup), toGroup, partID, meta, pebblepool.NewSliceEntryIterator(entries))
		require.NoError(t, impErr)
		nextH, openErr := pool.OpenPartition(toGroup, partID)
		require.NoError(t, openErr)
		require.NoError(t, h.HideAndScheduleReclaim(ctx))
		require.NoError(t, h.Close())
		return nextH
	}

	reg := outbox.NewDestRegistry()
	const pQueue partition.PartitionID = 300
	rejectRun := map[ulid.ULID]bool{}
	deliveredRuns := map[ulid.ULID]int{}
	require.NoError(t, idem.RegisterExternalCreateHandler(reg, func(
		_ context.Context,
		r outbox.PartitionReader,
		w outbox.BatchWriter,
		destPartSeq partition.PartitionSeq,
		p idem.ExternalCreatePayload,
	) (outbox.Outcome, error) {
		// Stage a chained OpKindEnqueue intent using destPartSeq; on rejection
		// outbox.ApplyDelivery's Overlay MUST discard both run write and chained intent!
		if err := outbox.ApplyStageIntent(r, w, outbox.Intent{
			Key:        outbox.OpKey{SourcePartID: pRun, SourceOpID: destPartSeq},
			DestPartID: pQueue,
			Kind:       outbox.OpKindEnqueue,
			Payload:    p.RunPayload,
		}); err != nil {
			return outbox.Outcome{}, err
		}
		if rejectRun[p.RunID] {
			return outbox.Rejected(99), nil
		}
		deliveredRuns[p.RunID]++
		if err := w.Set(runLogicalKey(p.RunID), p.RunPayload); err != nil {
			return outbox.Outcome{}, err
		}
		return outbox.Accepted(), nil
	}))

	// 1. External claim on P_idem@G1 for key K1 -> stages outbox intent atomically.
	k1 := idem.Key{AccountID: "acct-1", Key: "k-ext-1"}
	er1 := makeULID(21)
	var claimRes idem.ClaimResult
	var intent1 outbox.Intent
	require.NoError(t, idemH.Apply(func(w *pebblepool.PartitionWriter) error {
		var cErr error
		claimRes, intent1, cErr = idem.ApplyExternalClaimWithOutbox(
			outbox.NewPebbleReader(idemH),
			outbox.NewPebbleWriter(w),
			pIdem, pRun, k1, er1, 1000, 500, 1, []byte("payload-er1"),
		)
		return cErr
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: 1}, 1))
	require.True(t, claimRes.Created)
	require.Equal(t, outbox.OpKindCreateRun, intent1.Kind)
	require.Equal(t, partition.PartitionSeq(1), intent1.Key.SourceOpID)

	// 2. Live migrate P_idem G1 -> G2 BEFORE outbox delivery!
	idemH = migratePart(idemH, groupG1, groupG2, pIdem, 2)

	// Verify both Idem entry AND pending outbox intent arrived atomically on G2!
	ent, ok, err := idem.Lookup(outbox.NewPebbleReader(idemH), k1, 1100)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, er1, ent.RunID)
	pending, err := outbox.PendingIntents(outbox.NewPebbleReader(idemH), 0)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, intent1.Key, pending[0].Key)

	// 3. Deliver intent1 to P_run@G2 (and verify chained OpKindEnqueue intent staged at destPartSeq=1!).
	var delRes outbox.DeliveryResult
	require.NoError(t, runH.Apply(func(w *pebblepool.PartitionWriter) error {
		var dErr error
		delRes, dErr = outbox.ApplyDelivery(ctx, pRun, 1, outbox.NewPebbleReader(runH), outbox.NewPebbleWriter(w), pending[0], reg)
		return dErr
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: 1}, 1))
	require.Equal(t, outbox.DeliveryApplied, delRes.Status)
	require.Equal(t, outbox.OutcomeAccepted, delRes.Outcome.Code)
	require.Equal(t, 1, deliveredRuns[er1])
	chained, err := outbox.PendingIntentsForDest(outbox.NewPebbleReader(runH), pQueue, 0)
	require.NoError(t, err)
	require.Len(t, chained, 1)
	require.Equal(t, partition.PartitionSeq(1), chained[0].Key.SourceOpID)
	require.Equal(t, outbox.OpKindEnqueue, chained[0].Kind)

	// 4. Bounce-back migrate P_idem G2 -> G1 (multi-hop reuse!) and resolve Accepted on G1.
	idemH = migratePart(idemH, groupG2, groupG1, pIdem, 3)
	var released bool
	var retThrough partition.PartitionSeq
	require.NoError(t, idemH.Apply(func(w *pebblepool.PartitionWriter) error {
		var rErr error
		released, retThrough, rErr = idem.ApplyExternalCreateResolution(
			outbox.NewPebbleReader(idemH),
			outbox.NewPebbleWriter(w),
			pRun, intent1.Key.SourceOpID, k1, er1, 1100, delRes.Outcome,
		)
		return rErr
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: 2}, 2))
	require.False(t, released)
	require.Equal(t, partition.PartitionSeq(1), retThrough)

	// Retire on P_run@G2, then migrate P_run G2 -> G1 and verify post-retire dup suppression!
	require.NoError(t, runH.Apply(func(w *pebblepool.PartitionWriter) error {
		return outbox.ApplyRetire(outbox.NewPebbleReader(runH), outbox.NewPebbleWriter(w), pRun, pRun, pIdem, retThrough)
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: 2}, 2))

	runH = migratePart(runH, groupG2, groupG1, pRun, 2)
	require.NoError(t, runH.Apply(func(w *pebblepool.PartitionWriter) error {
		var dErr error
		delRes, dErr = outbox.ApplyDelivery(ctx, pRun, 3, outbox.NewPebbleReader(runH), outbox.NewPebbleWriter(w), intent1, reg)
		return dErr
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: 2}, 2))
	require.Equal(t, outbox.DeliveryAlreadyRetired, delRes.Status)
	require.Equal(t, 1, deliveredRuns[er1])

	// 5. External rejection path: atomic owner-CAS ReleaseClaim + Outbox resolution!
	k2 := idem.Key{AccountID: "acct-1", Key: "k-ext-2"}
	er2 := makeULID(22)
	rejectRun[er2] = true
	var intent2 outbox.Intent
	require.NoError(t, idemH.Apply(func(w *pebblepool.PartitionWriter) error {
		var cErr error
		claimRes, intent2, cErr = idem.ApplyExternalClaimWithOutbox(
			outbox.NewPebbleReader(idemH),
			outbox.NewPebbleWriter(w),
			pIdem, pRun, k2, er2, 1200, 500, 3, []byte("payload-er2"),
		)
		return cErr
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: 3}, 3))
	require.True(t, claimRes.Created)

	require.NoError(t, runH.Apply(func(w *pebblepool.PartitionWriter) error {
		var dErr error
		delRes, dErr = outbox.ApplyDelivery(ctx, pRun, 3, outbox.NewPebbleReader(runH), outbox.NewPebbleWriter(w), intent2, reg)
		return dErr
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: 3}, 3))
	require.Equal(t, outbox.DeliveryApplied, delRes.Status)
	require.Equal(t, outbox.OutcomeRejected, delRes.Outcome.Code)
	// Chained OpKindEnqueue intent staged by rejected handler MUST be discarded!
	chainedAfterReject, err := outbox.PendingIntentsForDest(outbox.NewPebbleReader(runH), pQueue, 0)
	require.NoError(t, err)
	require.Len(t, chainedAfterReject, 1, "rejected external create must discard its chained OpKindEnqueue intent")

	require.NoError(t, idemH.Apply(func(w *pebblepool.PartitionWriter) error {
		var rErr error
		released, retThrough, rErr = idem.ApplyExternalCreateResolution(
			outbox.NewPebbleReader(idemH),
			outbox.NewPebbleWriter(w),
			pRun, intent2.Key.SourceOpID, k2, er2, 1250, delRes.Outcome,
		)
		return rErr
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: 4}, 4))
	require.True(t, released, "rejected reply must atomically release active claim")
	require.Equal(t, partition.PartitionSeq(3), retThrough)

	// Verify k2 is completely released and can be claimed again.
	_, ok, err = idem.Lookup(outbox.NewPebbleReader(idemH), k2, 1250)
	require.NoError(t, err)
	require.False(t, ok)

	// Duplicate resolution call is a pure idempotent no-op.
	require.NoError(t, idemH.Apply(func(w *pebblepool.PartitionWriter) error {
		var rErr error
		released, retThrough, rErr = idem.ApplyExternalCreateResolution(
			outbox.NewPebbleReader(idemH),
			outbox.NewPebbleWriter(w),
			pRun, intent2.Key.SourceOpID, k2, er2, 1250, delRes.Outcome,
		)
		return rErr
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: 4}, 4))
	require.False(t, released)
	require.Equal(t, partition.PartitionSeq(3), retThrough)

	// 6. External rejection when key was ALREADY tombstoned -> owner CAS MUST preserve tombstone!
	k3 := idem.Key{AccountID: "acct-1", Key: "k-ext-3"}
	er3 := makeULID(23)
	rejectRun[er3] = true
	var intent3 outbox.Intent
	require.NoError(t, idemH.Apply(func(w *pebblepool.PartitionWriter) error {
		var cErr error
		claimRes, intent3, cErr = idem.ApplyExternalClaimWithOutbox(
			outbox.NewPebbleReader(idemH),
			outbox.NewPebbleWriter(w),
			pIdem, pRun, k3, er3, 1300, 500, 5, nil,
		)
		return cErr
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: 5}, 5))
	require.True(t, claimRes.Created)

	// Tombstone k3 before rejected reply arrives.
	require.NoError(t, idemH.Apply(func(w *pebblepool.PartitionWriter) error {
		_, tErr := idem.ApplyTombstoneIfOwner(outbox.NewPebbleReader(idemH), outbox.NewPebbleWriter(w), k3, er3, 1350, 1700, 6)
		return tErr
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: 6}, 6))

	require.NoError(t, idemH.Apply(func(w *pebblepool.PartitionWriter) error {
		var rErr error
		released, retThrough, rErr = idem.ApplyExternalCreateResolution(
			outbox.NewPebbleReader(idemH),
			outbox.NewPebbleWriter(w),
			pRun, intent3.Key.SourceOpID, k3, er3, 1350, outbox.Rejected(99),
		)
		return rErr
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: 7}, 7))
	require.False(t, released, "rejected reply MUST NOT erase an unexpired tombstone")
	require.Equal(t, partition.PartitionSeq(5), retThrough)

	ent3, ok, err := idem.Lookup(outbox.NewPebbleReader(idemH), k3, 1400)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, idem.StatusTombstone, ent3.Status)
	require.Equal(t, er3, ent3.RunID)
	require.Equal(t, int64(1700), ent3.ExpiresAtMS)

	// Confirm ClaimStatus String coverage for readability.
	require.Equal(t, "NotFound", idem.StatusNotFound.String())
	require.Equal(t, "Active", idem.StatusActive.String())
	require.Equal(t, "Tombstone", idem.StatusTombstone.String())
	require.Equal(t, fmt.Sprintf("ClaimStatus(%d)", 9), idem.ClaimStatus(9).String())
}

func TestExternalCreateResolutionValidationTracesCorruptAndEdgeCases(t *testing.T) {
	ctx := context.Background()

	forEachBackend(t, func(t *testing.T, makePart func(groupID uint32, partID partition.PartitionID) partitionBackend) {
		const (
			pIdem partition.PartitionID = 100
			pRun  partition.PartitionID = 200
		)
		src := makePart(1, pIdem)
		dst := makePart(2, pRun)

		k1 := idem.Key{AccountID: "acct-1", Key: "k-val-1"}
		kOther := idem.Key{AccountID: "acct-1", Key: "k-val-other"}
		r1 := makeULID(51)
		rOther := makeULID(52)

		// Stage external claim + outbox intent at op 1, and a non-CreateRun OpKindEnqueue at op 2.
		var idemEvs []idem.TraceEvent
		var obEvs []outbox.TraceEvent
		require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
			// Test trace sink composability: outbox outer, idem inner.
			tw := outbox.WithTraceSink(
				idem.WithTraceSink(w, idem.TraceSinkFunc(func(ev idem.TraceEvent) {
					idemEvs = append(idemEvs, ev)
				})),
				outbox.TraceSinkFunc(func(ev outbox.TraceEvent) {
					obEvs = append(obEvs, ev)
				}),
			)
			_, _, cErr := idem.ApplyExternalClaimWithOutbox(src.Reader(), tw, pIdem, pRun, k1, r1, 1000, 500, 1, nil)
			return cErr
		}, 1))
		require.Len(t, idemEvs, 1)
		require.Equal(t, idem.TraceExternalClaimWithOutbox, idemEvs[0].Kind)
		require.Len(t, obEvs, 1)
		require.Equal(t, outbox.TraceStageIntent, obEvs[0].Kind)

		require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
			ov := outbox.NewOverlay(src.Reader(), w)
			if _, cErr := idem.ApplyClaimIfAbsent(ov, ov, kOther, rOther, 1000, 500, 2); cErr != nil {
				return cErr
			}
			if sErr := outbox.ApplyStageIntent(ov, ov, outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: pIdem, SourceOpID: 2},
				DestPartID: pRun,
				Kind:       outbox.OpKindEnqueue,
				Payload:    []byte("not-create-run"),
			}); sErr != nil {
				return sErr
			}
			return ov.Flush()
		}, 2))

		// 1. Mismatched (k, runID) on op 1 MUST fail with outbox.ErrInvalidIntent and leave state untouched.
		err := src.Apply(func(w outbox.BatchWriter) error {
			_, _, rErr := idem.ApplyExternalCreateResolution(src.Reader(), w, pRun, 1, kOther, rOther, 1050, outbox.Rejected(1))
			return rErr
		}, 3)
		require.ErrorIs(t, err, outbox.ErrInvalidIntent)

		// 2. Non-OpKindCreateRun pending intent at op 2 MUST fail with outbox.ErrInvalidIntent and leave kOther active.
		err = src.Apply(func(w outbox.BatchWriter) error {
			_, _, rErr := idem.ApplyExternalCreateResolution(src.Reader(), w, pRun, 2, kOther, rOther, 1050, outbox.Rejected(1))
			return rErr
		}, 3)
		require.ErrorIs(t, err, outbox.ErrInvalidIntent)

		entOther, okOther, err := idem.Lookup(src.Reader(), kOther, 1050)
		require.NoError(t, err)
		require.True(t, okOther)
		require.Equal(t, rOther, entOther.RunID)

		// 3. Reverse trace sink nesting order (idem outer, outbox inner) forwards BOTH idem and outbox TraceResolution!
		idemEvs = nil
		obEvs = nil
		var released bool
		require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
			tw := idem.WithTraceSink(
				outbox.WithTraceSink(w, outbox.TraceSinkFunc(func(ev outbox.TraceEvent) {
					obEvs = append(obEvs, ev)
				})),
				idem.TraceSinkFunc(func(ev idem.TraceEvent) {
					idemEvs = append(idemEvs, ev)
				}),
			)
			var rErr error
			released, _, rErr = idem.ApplyExternalCreateResolution(src.Reader(), tw, pRun, 1, k1, r1, 1050, outbox.Rejected(7))
			return rErr
		}, 3))
		require.True(t, released)
		require.Len(t, idemEvs, 1)
		require.Equal(t, idem.TraceExternalResolve, idemEvs[0].Kind)
		require.Len(t, obEvs, 1)
		require.Equal(t, outbox.TraceResolution, obEvs[0].Kind)

		// 4. RegisterExternalCreateHandler rejects corrupt payload permanently with ReasonBadExternalCreatePayload.
		reg := outbox.NewDestRegistry()
		require.NoError(t, idem.RegisterExternalCreateHandler(reg, func(_ context.Context, _ outbox.PartitionReader, _ outbox.BatchWriter, _ partition.PartitionSeq, _ idem.ExternalCreatePayload) (outbox.Outcome, error) {
			t.Fatal("corrupt payload must not invoke onCreate")
			return outbox.Accepted(), nil
		}))
		var delRes outbox.DeliveryResult
		require.NoError(t, dst.Apply(func(w outbox.BatchWriter) error {
			var dErr error
			delRes, dErr = outbox.ApplyDelivery(ctx, pRun, 1, dst.Reader(), w, outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: pIdem, SourceOpID: 99},
				DestPartID: pRun,
				Kind:       outbox.OpKindCreateRun,
				Payload:    []byte{0xFF, 0x00, 0x01},
			}, reg)
			return dErr
		}, 1))
		require.Equal(t, outbox.DeliveryApplied, delRes.Status)
		require.Equal(t, outbox.OutcomeRejected, delRes.Outcome.Code)
		require.Equal(t, idem.ReasonBadExternalCreatePayload, delRes.Outcome.Reason)

		// 5. Rejected resolution racing with key expiry + re-claim by a DIFFERENT active owner preserves new owner.
		kRace := idem.Key{AccountID: "acct-1", Key: "k-race"}
		rOld := makeULID(53)
		rNew := makeULID(54)
		require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
			_, _, cErr := idem.ApplyExternalClaimWithOutbox(src.Reader(), w, pIdem, pRun, kRace, rOld, 2000, 100, 4, nil)
			return cErr
		}, 4))
		// Expire at 2100 and re-claim by rNew with TTL 500 (expires 2600).
		require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
			res, cErr := idem.ApplyClaimIfAbsent(src.Reader(), w, kRace, rNew, 2150, 500, 5)
			require.NoError(t, cErr)
			require.True(t, res.Created)
			return nil
		}, 5))
		// Late rejected reply for rOld resolves outbox op 4 but MUST NOT release rNew's active claim.
		require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
			var rErr error
			released, _, rErr = idem.ApplyExternalCreateResolution(src.Reader(), w, pRun, 4, kRace, rOld, 2200, outbox.Rejected(9))
			return rErr
		}, 6))
		require.False(t, released)
		entRace, okRace, err := idem.Lookup(src.Reader(), kRace, 2200)
		require.NoError(t, err)
		require.True(t, okRace)
		require.Equal(t, idem.StatusActive, entRace.Status)
		require.Equal(t, rNew, entRace.RunID)

		// 6. ApplySweepExpired across negative, zero, and math.MinInt64 timestamps.
		kMin := idem.Key{AccountID: "acct-neg", Key: "k-min"}
		kNeg := idem.Key{AccountID: "acct-neg", Key: "k-neg"}
		kZero := idem.Key{AccountID: "acct-neg", Key: "k-zero"}
		require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
			ov := outbox.NewOverlay(src.Reader(), w)
			// Claim at MinInt64 with ttl 1 -> expires MinInt64+1.
			if _, err := idem.ApplyClaimIfAbsent(ov, ov, kMin, makeULID(61), math.MinInt64, 1, 7); err != nil {
				return err
			}
			// Claim at -50 with ttl 50 -> expires 0.
			if _, err := idem.ApplyClaimIfAbsent(ov, ov, kNeg, makeULID(62), -50, 50, 8); err != nil {
				return err
			}
			// Claim at 0 with ttl 10 -> expires 10.
			if _, err := idem.ApplyClaimIfAbsent(ov, ov, kZero, makeULID(63), 0, 10, 9); err != nil {
				return err
			}
			return ov.Flush()
		}, 9))

		var sweep idem.SweepResult
		require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
			var sErr error
			sweep, sErr = idem.ApplySweepExpired(src.Reader(), w, 0, 10)
			return sErr
		}, 10))
		require.Equal(t, 2, sweep.Scanned)
		require.Equal(t, 2, sweep.Deleted)
		require.False(t, sweep.HasMore)
		_, foundMin, err := idem.GetRawEntry(src.Reader(), kMin)
		require.NoError(t, err)
		require.False(t, foundMin)
		_, foundNeg, err := idem.GetRawEntry(src.Reader(), kNeg)
		require.NoError(t, err)
		require.False(t, foundNeg)
		_, foundZero, err := idem.GetRawEntry(src.Reader(), kZero)
		require.NoError(t, err)
		require.True(t, foundZero)
	})
}
