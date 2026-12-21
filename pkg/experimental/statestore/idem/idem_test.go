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
	Apply(fn func(tx outbox.Txn) error, seq uint64) error
}

func applyPebbleTxn(h *pebblepool.PartitionHandle, seq uint64, fn func(tx outbox.Txn) error) error {
	return h.Apply(func(w *pebblepool.PartitionWriter) error {
		ov := outbox.NewOverlay(outbox.NewPebbleReader(h), outbox.NewPebbleWriter(w))
		defer ov.Discard()
		if err := fn(ov); err != nil {
			return err
		}
		return ov.Flush()
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: seq}, seq)
}

type pebblePartitionBackend struct {
	h *pebblepool.PartitionHandle
}

func (b *pebblePartitionBackend) Reader() outbox.PartitionReader {
	return outbox.NewPebbleReader(b.h)
}

func (b *pebblePartitionBackend) Apply(fn func(tx outbox.Txn) error, seq uint64) error {
	return applyPebbleTxn(b.h, seq, fn)
}

type memPartitionBackend struct {
	h *pebblepool.MemPartitionHandle
}

func (b *memPartitionBackend) Reader() outbox.PartitionReader {
	return outbox.NewMemReader(b.h)
}

func (b *memPartitionBackend) Apply(fn func(tx outbox.Txn) error, seq uint64) error {
	return b.h.Apply(func(w *pebblepool.MemPartitionWriter) error {
		ov := outbox.NewOverlay(outbox.NewMemReader(b.h), outbox.NewMemWriter(w))
		defer ov.Discard()
		if err := fn(ov); err != nil {
			return err
		}
		return ov.Flush()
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
		require.ErrorIs(t, p.Apply(func(tx outbox.Txn) error {
			_, err := idem.ApplyClaimIfAbsent(tx, k, ulid.ULID{}, 1000, 500, 1)
			return err
		}, 1), idem.ErrInvalidRunID)
		require.ErrorIs(t, p.Apply(func(tx outbox.Txn) error {
			_, err := idem.ApplyClaimIfAbsent(tx, k, r1, 1000, 0, 1)
			return err
		}, 1), idem.ErrInvalidTTL)
		require.ErrorIs(t, p.Apply(func(tx outbox.Txn) error {
			_, err := idem.ApplyClaimIfAbsent(tx, k, r1, math.MaxInt64-5, 10, 1)
			return err
		}, 1), idem.ErrInvalidTTL)

		// ClaimIfAbsent creates active entry + expiry index.
		var claimRes idem.ClaimResult
		require.NoError(t, p.Apply(func(tx outbox.Txn) error {
			var err error
			claimRes, err = idem.ApplyClaimIfAbsent(tx, k, r1, 1000, 500, 1)
			return err
		}, 1))
		require.True(t, claimRes.Created)
		require.Equal(t, idem.StatusActive, claimRes.Status)
		require.Equal(t, r1, claimRes.OwnerRunID)
		require.Equal(t, int64(1500), claimRes.ExpiresAtMS)
		require.Equal(t, 1, countPrefix(t, p.Reader(), 0x40))
		require.Equal(t, 1, countPrefix(t, p.Reader(), 0x41))

		// Competing claim while unexpired returns existing owner with Created=false.
		require.NoError(t, p.Apply(func(tx outbox.Txn) error {
			var err error
			claimRes, err = idem.ApplyClaimIfAbsent(tx, k, r2, 1200, 500, 2)
			return err
		}, 2))
		require.False(t, claimRes.Created)
		require.Equal(t, idem.StatusActive, claimRes.Status)
		require.Equal(t, r1, claimRes.OwnerRunID)
		require.Equal(t, int64(1500), claimRes.ExpiresAtMS)

		// TombstoneIfOwner rejects wrong owner with ErrOwnerMismatch and zero writes.
		require.ErrorIs(t, p.Apply(func(tx outbox.Txn) error {
			_, err := idem.ApplyTombstoneIfOwner(tx, k, r2, 1200, 1400, 3)
			return err
		}, 3), idem.ErrOwnerMismatch)

		// TombstoneIfOwner never extends expiry when origExpiresAtMS > current.
		var tombRes idem.TombstoneResult
		require.NoError(t, p.Apply(func(tx outbox.Txn) error {
			var err error
			tombRes, err = idem.ApplyTombstoneIfOwner(tx, k, r1, 1200, 9999, 4)
			return err
		}, 4))
		require.True(t, tombRes.Tombstoned)
		require.Equal(t, int64(1500), tombRes.ExpiresAtMS)
		require.Equal(t, 1, countPrefix(t, p.Reader(), 0x41))

		// Idempotent re-tombstone without shortening is a no-op (Tombstoned=false).
		require.NoError(t, p.Apply(func(tx outbox.Txn) error {
			var err error
			tombRes, err = idem.ApplyTombstoneIfOwner(tx, k, r1, 1200, 1500, 5)
			return err
		}, 5))
		require.False(t, tombRes.Tombstoned)
		require.Equal(t, int64(1500), tombRes.ExpiresAtMS)

		// Genuine expiry shortening Min(1500, 1300) = 1300 updates 0x41 index cleanly.
		require.NoError(t, p.Apply(func(tx outbox.Txn) error {
			var err error
			tombRes, err = idem.ApplyTombstoneIfOwner(tx, k, r1, 1200, 1300, 6)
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

		// ReleaseClaim on tombstoned key must be a safe no-op (never erases tombstone).
		var relRes idem.ReleaseResult
		require.NoError(t, p.Apply(func(tx outbox.Txn) error {
			var err error
			relRes, err = idem.ApplyReleaseClaim(tx, k, r1, 1250)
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

		// Re-claim after expiry cleans up stale 0x41 index entry (no orphan leak).
		require.NoError(t, p.Apply(func(tx outbox.Txn) error {
			var err error
			claimRes, err = idem.ApplyClaimIfAbsent(tx, k, r2, 1300, 700, 8)
			return err
		}, 8))
		require.True(t, claimRes.Created)
		require.Equal(t, r2, claimRes.OwnerRunID)
		require.Equal(t, int64(2000), claimRes.ExpiresAtMS)
		require.Equal(t, 1, countPrefix(t, p.Reader(), 0x40))
		require.Equal(t, 1, countPrefix(t, p.Reader(), 0x41))

		// ReleaseClaim with wrong owner r1 is a safe no-op.
		require.NoError(t, p.Apply(func(tx outbox.Txn) error {
			var err error
			relRes, err = idem.ApplyReleaseClaim(tx, k, r1, 1500)
			return err
		}, 9))
		require.False(t, relRes.Released)
		require.Equal(t, idem.StatusActive, relRes.CurrentStatus)
		require.Equal(t, r2, relRes.CurrentOwner)

		// ReleaseClaim with matching owner r2 deletes both primary and expiry index.
		require.NoError(t, p.Apply(func(tx outbox.Txn) error {
			var err error
			relRes, err = idem.ApplyReleaseClaim(tx, k, r2, 1500)
			return err
		}, 10))
		require.True(t, relRes.Released)
		require.Equal(t, idem.StatusNotFound, relRes.CurrentStatus)
		require.Equal(t, 0, countPrefix(t, p.Reader(), 0x40))
		require.Equal(t, 0, countPrefix(t, p.Reader(), 0x41))

		// Tombstone on absent key writes tombstone only when origExpiresAtMS > nowMS.
		require.NoError(t, p.Apply(func(tx outbox.Txn) error {
			var err error
			tombRes, err = idem.ApplyTombstoneIfOwner(tx, k, r2, 1500, 1500, 11)
			return err
		}, 11))
		require.False(t, tombRes.Tombstoned)
		require.Equal(t, 0, countPrefix(t, p.Reader(), 0x40))

		require.NoError(t, p.Apply(func(tx outbox.Txn) error {
			var err error
			tombRes, err = idem.ApplyTombstoneIfOwner(tx, k, r2, 1500, 1900, 12)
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

		require.NoError(t, p.Apply(func(tx outbox.Txn) error {
			if _, err := idem.ApplyClaimIfAbsent(tx, k1, makeULID(1), 100, 50, 1); err != nil {
				return err
			}
			if _, err := idem.ApplyClaimIfAbsent(tx, k2, makeULID(2), 100, 100, 2); err != nil {
				return err
			}
			if _, err := idem.ApplyClaimIfAbsent(tx, k3, makeULID(3), 100, 150, 3); err != nil {
				return err
			}
			if _, err := idem.ApplyClaimIfAbsent(tx, kLive, makeULID(4), 100, 900, 4); err != nil {
				return err
			}
			// Inject an orphan older 0x41 index entry for kLive (simulating a lingered index key).
			orphanKey, err := idem.EncodeExpiryKey(120, kLive)
			if err != nil {
				return err
			}
			return tx.Set(orphanKey, nil)
		}, 4))

		// First bounded sweep at cutoff=250 with limit=2:
		// Sorted expiry index keys: 120(kLive orphan), 150(k1), 200(k2), 250(k3), 1000(kLive live).
		var res idem.SweepResult
		require.NoError(t, p.Apply(func(tx outbox.Txn) error {
			var err error
			res, err = idem.ApplySweepExpired(tx, 250, 2)
			return err
		}, 5))
		require.Equal(t, 2, res.Scanned)
		require.Equal(t, 1, res.Deleted, "orphan index key must not delete live kLive primary")
		require.True(t, res.HasMore)

		// kLive primary must still be alive and intact.
		ent, ok, err := idem.Lookup(p.Reader(), kLive, 250)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, makeULID(4), ent.RunID)
		require.Equal(t, int64(1000), ent.ExpiresAtMS)

		// Second bounded sweep at cutoff=250 with limit=2 sweeps k2(200) and k3(250); next is 1000 > 250 so HasMore=false.
		require.NoError(t, p.Apply(func(tx outbox.Txn) error {
			var err error
			res, err = idem.ApplySweepExpired(tx, 250, 2)
			return err
		}, 6))
		require.Equal(t, 2, res.Scanned)
		require.Equal(t, 2, res.Deleted)
		require.False(t, res.HasMore, "next key at 1000 > cutoff 250, so HasMore must be false")

		require.Equal(t, 1, countPrefix(t, p.Reader(), 0x40))
		require.Equal(t, 1, countPrefix(t, p.Reader(), 0x41))

		// Sweep at math.MaxInt64 safely sweeps remaining key via [0x41, 0x42) upper bound.
		require.NoError(t, p.Apply(func(tx outbox.Txn) error {
			var err error
			res, err = idem.ApplySweepExpired(tx, math.MaxInt64, 10)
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
		const pColoc partition.PartitionID = 12
		p := makePart(1, pColoc)
		k := idem.Key{AccountID: "acct", Key: "k-coloc"}
		r1 := makeULID(10)
		r2 := makeULID(11)

		// Callback error must leave zero writes and zero outbox trace events (full Overlay atomicity).
		errBoom := errors.New("boom")
		var leakedOutboxEvents []outbox.TraceEvent
		err := p.Apply(func(tx outbox.Txn) error {
			traced := outbox.WithTraceSink(tx, outbox.TraceSinkFunc(func(ev outbox.TraceEvent) {
				leakedOutboxEvents = append(leakedOutboxEvents, ev)
			}))
			_, cErr := idem.ApplyColocatedClaimAndCreate(traced, k, r1, 100, 200, 1, func(subTx outbox.Txn) error {
				// RYOW check: newly staged claim is immediately readable inside createRun.
				ent, found, lErr := idem.Lookup(subTx, k, 100)
				require.NoError(t, lErr)
				require.True(t, found)
				require.Equal(t, r1, ent.RunID)

				if err := subTx.Set(runLogicalKey(r1), []byte("should-not-commit")); err != nil {
					return err
				}
				if err := outbox.ApplyStageIntent(subTx, pColoc, outbox.Intent{
					Key:        outbox.OpKey{SourcePartID: pColoc, SourceOpID: 1},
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
		require.Empty(t, leakedOutboxEvents, "errored createRun must not leak buffered outbox trace events")
		require.Equal(t, 0, countPrefix(t, p.Reader(), 0x40))
		require.Equal(t, 0, countPrefix(t, p.Reader(), 0x41))
		pending, pErr := outbox.PendingIntents(p.Reader(), 0)
		require.NoError(t, pErr)
		require.Empty(t, pending, "errored createRun must not leak staged outbox intents")
		_, found, err := p.Reader().Get(runLogicalKey(r1))
		require.NoError(t, err)
		require.False(t, found)

		// Successful single-batch colocated ClaimIfAbsent + CreateRun + chained OpKindEnqueue.
		createCalls := 0
		var res idem.ClaimResult
		require.NoError(t, p.Apply(func(tx outbox.Txn) error {
			traced := outbox.WithTraceSink(tx, outbox.TraceSinkFunc(func(ev outbox.TraceEvent) {
				leakedOutboxEvents = append(leakedOutboxEvents, ev)
			}))
			var cErr error
			res, cErr = idem.ApplyColocatedClaimAndCreate(traced, k, r1, 100, 200, 1, func(subTx outbox.Txn) error {
				createCalls++
				if err := subTx.Set(runLogicalKey(r1), []byte("run-r1")); err != nil {
					return err
				}
				return outbox.ApplyStageIntent(subTx, pColoc, outbox.Intent{
					Key:        outbox.OpKey{SourcePartID: pColoc, SourceOpID: 1},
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

		// Retry after lost reply must not invoke createRun.
		require.NoError(t, p.Apply(func(tx outbox.Txn) error {
			var cErr error
			res, cErr = idem.ApplyColocatedClaimAndCreate(tx, k, r2, 150, 200, 2, func(subTx outbox.Txn) error {
				createCalls++
				return subTx.Set(runLogicalKey(r2), []byte("run-r2"))
			})
			return cErr
		}, 2))
		require.False(t, res.Created)
		require.Equal(t, r1, res.OwnerRunID)
		require.Equal(t, 1, createCalls)

		// Tombstone, then DeleteRun -> unexpired tombstone must remain intact.
		require.NoError(t, p.Apply(func(tx outbox.Txn) error {
			_, tErr := idem.ApplyTombstoneIfOwner(tx, k, r1, 150, 250, 3)
			return tErr
		}, 3))
		require.NoError(t, p.Apply(func(tx outbox.Txn) error {
			return tx.Delete(runLogicalKey(r1))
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
		tx outbox.Txn,
		destPartSeq partition.PartitionSeq,
		p idem.ExternalCreatePayload,
	) (outbox.Outcome, error) {
		// Stage a chained OpKindEnqueue intent using destPartSeq; on rejection
		// outbox.ApplyDelivery's Overlay must discard both run write and chained intent.
		if err := outbox.ApplyStageIntent(tx, pRun, outbox.Intent{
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
		if err := tx.Set(runLogicalKey(p.RunID), p.RunPayload); err != nil {
			return outbox.Outcome{}, err
		}
		return outbox.Accepted(), nil
	}))

	// 1. External claim on P_idem@G1 for key K1 -> stages outbox intent atomically.
	k1 := idem.Key{AccountID: "acct-1", Key: "k-ext-1"}
	er1 := makeULID(21)
	var claimRes idem.ClaimResult
	var intent1 outbox.Intent
	require.NoError(t, applyPebbleTxn(idemH, 1, func(tx outbox.Txn) error {
		var cErr error
		claimRes, intent1, cErr = idem.ApplyExternalClaimWithOutbox(
			tx, pIdem, pRun, k1, er1, 1000, 500, 1, []byte("payload-er1"),
		)
		return cErr
	}))
	require.True(t, claimRes.Created)
	require.Equal(t, outbox.OpKindCreateRun, intent1.Kind)
	require.Equal(t, partition.PartitionSeq(1), intent1.Key.SourceOpID)

	// 2. Live migrate P_idem G1 -> G2 before outbox delivery.
	idemH = migratePart(idemH, groupG1, groupG2, pIdem, 2)

	// Verify both Idem entry and pending outbox intent arrived atomically on G2.
	ent, ok, err := idem.Lookup(outbox.NewPebbleReader(idemH), k1, 1100)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, er1, ent.RunID)
	pending, err := outbox.PendingIntents(outbox.NewPebbleReader(idemH), 0)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, intent1.Key, pending[0].Key)

	// 3. Deliver intent1 to P_run@G2 (and verify chained OpKindEnqueue intent staged at destPartSeq=1).
	var delRes outbox.DeliveryResult
	require.NoError(t, applyPebbleTxn(runH, 1, func(tx outbox.Txn) error {
		var dErr error
		delRes, dErr = outbox.ApplyDelivery(ctx, pRun, 1, tx, pending[0], reg)
		return dErr
	}))
	require.Equal(t, outbox.DeliveryApplied, delRes.Status)
	require.Equal(t, outbox.OutcomeAccepted, delRes.Outcome.Code)
	require.Equal(t, 1, deliveredRuns[er1])
	chained, err := outbox.PendingIntentsForDest(outbox.NewPebbleReader(runH), pQueue, 0)
	require.NoError(t, err)
	require.Len(t, chained, 1)
	require.Equal(t, partition.PartitionSeq(1), chained[0].Key.SourceOpID)
	require.Equal(t, outbox.OpKindEnqueue, chained[0].Kind)

	// 4. Bounce-back migrate P_idem G2 -> G1 (multi-hop reuse) and resolve Accepted on G1.
	idemH = migratePart(idemH, groupG2, groupG1, pIdem, 3)
	var released bool
	var retThrough partition.PartitionSeq
	require.NoError(t, applyPebbleTxn(idemH, 2, func(tx outbox.Txn) error {
		var rErr error
		released, retThrough, rErr = idem.ApplyExternalCreateResolution(
			tx, pIdem, pRun, intent1.Key, k1, er1, 1100, delRes.Outcome,
		)
		return rErr
	}))
	require.False(t, released)
	require.Equal(t, partition.PartitionSeq(1), retThrough)

	// Retire on P_run@G2, then migrate P_run G2 -> G1 and verify post-retire dup suppression.
	require.NoError(t, applyPebbleTxn(runH, 2, func(tx outbox.Txn) error {
		return outbox.ApplyRetire(tx, pRun, pRun, pIdem, retThrough)
	}))

	runH = migratePart(runH, groupG2, groupG1, pRun, 2)
	require.NoError(t, applyPebbleTxn(runH, 2, func(tx outbox.Txn) error {
		var dErr error
		delRes, dErr = outbox.ApplyDelivery(ctx, pRun, 3, tx, intent1, reg)
		return dErr
	}))
	require.Equal(t, outbox.DeliveryAlreadyRetired, delRes.Status)
	require.Equal(t, 1, deliveredRuns[er1])

	// 5. External rejection path: atomic owner-CAS ReleaseClaim + Outbox resolution.
	k2 := idem.Key{AccountID: "acct-1", Key: "k-ext-2"}
	er2 := makeULID(22)
	rejectRun[er2] = true
	var intent2 outbox.Intent
	require.NoError(t, applyPebbleTxn(idemH, 3, func(tx outbox.Txn) error {
		var cErr error
		claimRes, intent2, cErr = idem.ApplyExternalClaimWithOutbox(
			tx, pIdem, pRun, k2, er2, 1200, 500, 3, []byte("payload-er2"),
		)
		return cErr
	}))
	require.True(t, claimRes.Created)

	require.NoError(t, applyPebbleTxn(runH, 3, func(tx outbox.Txn) error {
		var dErr error
		delRes, dErr = outbox.ApplyDelivery(ctx, pRun, 3, tx, intent2, reg)
		return dErr
	}))
	require.Equal(t, outbox.DeliveryApplied, delRes.Status)
	require.Equal(t, outbox.OutcomeRejected, delRes.Outcome.Code)
	// Chained OpKindEnqueue intent staged by rejected handler must be discarded.
	chainedAfterReject, err := outbox.PendingIntentsForDest(outbox.NewPebbleReader(runH), pQueue, 0)
	require.NoError(t, err)
	require.Len(t, chainedAfterReject, 1, "rejected external create must discard its chained OpKindEnqueue intent")

	require.NoError(t, applyPebbleTxn(idemH, 4, func(tx outbox.Txn) error {
		var rErr error
		released, retThrough, rErr = idem.ApplyExternalCreateResolution(
			tx, pIdem, pRun, intent2.Key, k2, er2, 1250, delRes.Outcome,
		)
		return rErr
	}))
	require.True(t, released, "rejected reply must atomically release active claim")
	require.Equal(t, partition.PartitionSeq(3), retThrough)

	// Verify k2 is completely released and can be claimed again.
	_, ok, err = idem.Lookup(outbox.NewPebbleReader(idemH), k2, 1250)
	require.NoError(t, err)
	require.False(t, ok)

	// Duplicate resolution call is a pure idempotent no-op.
	require.NoError(t, applyPebbleTxn(idemH, 4, func(tx outbox.Txn) error {
		var rErr error
		released, retThrough, rErr = idem.ApplyExternalCreateResolution(
			tx, pIdem, pRun, intent2.Key, k2, er2, 1250, delRes.Outcome,
		)
		return rErr
	}))
	require.False(t, released)
	require.Equal(t, partition.PartitionSeq(3), retThrough)

	// 6. External rejection when key was already tombstoned -> owner CAS must preserve tombstone.
	k3 := idem.Key{AccountID: "acct-1", Key: "k-ext-3"}
	er3 := makeULID(23)
	rejectRun[er3] = true
	var intent3 outbox.Intent
	require.NoError(t, applyPebbleTxn(idemH, 5, func(tx outbox.Txn) error {
		var cErr error
		claimRes, intent3, cErr = idem.ApplyExternalClaimWithOutbox(
			tx, pIdem, pRun, k3, er3, 1300, 500, 5, nil,
		)
		return cErr
	}))
	require.True(t, claimRes.Created)

	// Tombstone k3 before rejected reply arrives.
	require.NoError(t, applyPebbleTxn(idemH, 6, func(tx outbox.Txn) error {
		_, tErr := idem.ApplyTombstoneIfOwner(tx, k3, er3, 1350, 1700, 6)
		return tErr
	}))

	require.NoError(t, applyPebbleTxn(idemH, 7, func(tx outbox.Txn) error {
		var rErr error
		released, retThrough, rErr = idem.ApplyExternalCreateResolution(
			tx, pIdem, pRun, intent3.Key, k3, er3, 1350, outbox.Rejected(99),
		)
		return rErr
	}))
	require.False(t, released, "rejected reply must not erase an unexpired tombstone")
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
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			// Test trace sink composability: outbox outer, idem inner.
			traced := outbox.WithTraceSink(
				idem.WithTraceSink(tx, idem.TraceSinkFunc(func(ev idem.TraceEvent) {
					idemEvs = append(idemEvs, ev)
				})),
				outbox.TraceSinkFunc(func(ev outbox.TraceEvent) {
					obEvs = append(obEvs, ev)
				}),
			)
			_, _, cErr := idem.ApplyExternalClaimWithOutbox(traced, pIdem, pRun, k1, r1, 1000, 500, 1, nil)
			return cErr
		}, 1))
		require.Len(t, idemEvs, 1)
		require.Equal(t, idem.TraceExternalClaimWithOutbox, idemEvs[0].Kind)
		require.Len(t, obEvs, 1)
		require.Equal(t, outbox.TraceStageIntent, obEvs[0].Kind)

		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			if _, cErr := idem.ApplyClaimIfAbsent(tx, kOther, rOther, 1000, 500, 2); cErr != nil {
				return cErr
			}
			return outbox.ApplyStageIntent(tx, pIdem, outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: pIdem, SourceOpID: 2},
				DestPartID: pRun,
				Kind:       outbox.OpKindEnqueue,
				Payload:    []byte("not-create-run"),
			})
		}, 2))

		// 0. Wrong localPartID (both key.SourcePartID mismatch and stored pending intent mismatch)
		// must fail with outbox.ErrWrongPartition and leave both outbox and idempotency state untouched.
		err := src.Apply(func(tx outbox.Txn) error {
			_, _, rErr := idem.ApplyExternalCreateResolution(
				tx, pIdem+1, pRun, outbox.OpKey{SourcePartID: pIdem, SourceOpID: 1}, k1, r1, 1050, outbox.Rejected(1),
			)
			return rErr
		}, 3)
		require.ErrorIs(t, err, outbox.ErrWrongPartition)

		err = src.Apply(func(tx outbox.Txn) error {
			_, _, rErr := idem.ApplyExternalCreateResolution(
				tx, pIdem+1, pRun, outbox.OpKey{SourcePartID: pIdem + 1, SourceOpID: 1}, k1, r1, 1050, outbox.Rejected(1),
			)
			return rErr
		}, 3)
		require.ErrorIs(t, err, outbox.ErrWrongPartition)

		ent1, ok1, err := idem.Lookup(src.Reader(), k1, 1050)
		require.NoError(t, err)
		require.True(t, ok1)
		require.Equal(t, idem.StatusActive, ent1.Status)
		require.Equal(t, r1, ent1.RunID)
		pendingOp1, foundOp1, err := outbox.PendingIntent(src.Reader(), pRun, 1)
		require.NoError(t, err)
		require.True(t, foundOp1)
		require.Equal(t, pIdem, pendingOp1.Key.SourcePartID)
		ackedWrongPart, err := outbox.SourceAckedThrough(src.Reader(), pRun)
		require.NoError(t, err)
		require.Equal(t, partition.PartitionSeq(0), ackedWrongPart)

		// 1. Mismatched (k, runID) on op 1 must fail with outbox.ErrInvalidIntent and leave state untouched.
		err = src.Apply(func(tx outbox.Txn) error {
			_, _, rErr := idem.ApplyExternalCreateResolution(
				tx, pIdem, pRun, outbox.OpKey{SourcePartID: pIdem, SourceOpID: 1}, kOther, rOther, 1050, outbox.Rejected(1),
			)
			return rErr
		}, 3)
		require.ErrorIs(t, err, outbox.ErrInvalidIntent)

		// 2. Non-OpKindCreateRun pending intent at op 2 must fail with outbox.ErrInvalidIntent and leave kOther active.
		err = src.Apply(func(tx outbox.Txn) error {
			_, _, rErr := idem.ApplyExternalCreateResolution(
				tx, pIdem, pRun, outbox.OpKey{SourcePartID: pIdem, SourceOpID: 2}, kOther, rOther, 1050, outbox.Rejected(1),
			)
			return rErr
		}, 3)
		require.ErrorIs(t, err, outbox.ErrInvalidIntent)

		entOther, okOther, err := idem.Lookup(src.Reader(), kOther, 1050)
		require.NoError(t, err)
		require.True(t, okOther)
		require.Equal(t, rOther, entOther.RunID)

		// 3. Reverse trace sink nesting order (idem outer, outbox inner) forwards both idem and outbox TraceResolution.
		idemEvs = nil
		obEvs = nil
		var released bool
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			traced := idem.WithTraceSink(
				outbox.WithTraceSink(tx, outbox.TraceSinkFunc(func(ev outbox.TraceEvent) {
					obEvs = append(obEvs, ev)
				})),
				idem.TraceSinkFunc(func(ev idem.TraceEvent) {
					idemEvs = append(idemEvs, ev)
				}),
			)
			var rErr error
			released, _, rErr = idem.ApplyExternalCreateResolution(
				traced, pIdem, pRun, outbox.OpKey{SourcePartID: pIdem, SourceOpID: 1}, k1, r1, 1050, outbox.Rejected(7),
			)
			return rErr
		}, 3))
		require.True(t, released)
		require.Len(t, idemEvs, 1)
		require.Equal(t, idem.TraceExternalResolve, idemEvs[0].Kind)
		require.Len(t, obEvs, 1)
		require.Equal(t, outbox.TraceResolution, obEvs[0].Kind)

		// 3b. Foreign OpKey.SourcePartID even after op 1 is resolved (!foundPending, SourceAckedThrough >= 1)
		// must still return outbox.ErrWrongPartition instead of silently returning curAcked.
		ackedAfterResolve, err := outbox.SourceAckedThrough(src.Reader(), pRun)
		require.NoError(t, err)
		require.GreaterOrEqual(t, ackedAfterResolve, partition.PartitionSeq(1))
		_, stillPendingOp1, err := outbox.PendingIntent(src.Reader(), pRun, 1)
		require.NoError(t, err)
		require.False(t, stillPendingOp1)
		err = src.Apply(func(tx outbox.Txn) error {
			_, _, rErr := idem.ApplyExternalCreateResolution(
				tx, pIdem, pRun, outbox.OpKey{SourcePartID: pIdem + 1, SourceOpID: 1}, k1, r1, 1050, outbox.Rejected(7),
			)
			return rErr
		}, 3)
		require.ErrorIs(t, err, outbox.ErrWrongPartition)

		// 4. RegisterExternalCreateHandler rejects corrupt payload permanently with ReasonBadExternalCreatePayload.
		reg := outbox.NewDestRegistry()
		require.NoError(t, idem.RegisterExternalCreateHandler(reg, func(_ context.Context, _ outbox.Txn, _ partition.PartitionSeq, _ idem.ExternalCreatePayload) (outbox.Outcome, error) {
			t.Fatal("corrupt payload must not invoke onCreate")
			return outbox.Accepted(), nil
		}))
		var delRes outbox.DeliveryResult
		require.NoError(t, dst.Apply(func(tx outbox.Txn) error {
			var dErr error
			delRes, dErr = outbox.ApplyDelivery(ctx, pRun, 1, tx, outbox.Intent{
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

		// 5. Rejected resolution racing with key expiry + re-claim by a different active owner preserves new owner.
		kRace := idem.Key{AccountID: "acct-1", Key: "k-race"}
		rOld := makeULID(53)
		rNew := makeULID(54)
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			_, _, cErr := idem.ApplyExternalClaimWithOutbox(tx, pIdem, pRun, kRace, rOld, 2000, 100, 4, nil)
			return cErr
		}, 4))
		// Expire at 2100 and re-claim by rNew with TTL 500 (expires 2600).
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			res, cErr := idem.ApplyClaimIfAbsent(tx, kRace, rNew, 2150, 500, 5)
			require.NoError(t, cErr)
			require.True(t, res.Created)
			return nil
		}, 5))
		// Late rejected reply for rOld resolves outbox op 4 but must not release rNew's active claim.
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			var rErr error
			released, _, rErr = idem.ApplyExternalCreateResolution(
				tx, pIdem, pRun, outbox.OpKey{SourcePartID: pIdem, SourceOpID: 4}, kRace, rOld, 2200, outbox.Rejected(9),
			)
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
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			// Claim at MinInt64 with ttl 1 -> expires MinInt64+1.
			if _, err := idem.ApplyClaimIfAbsent(tx, kMin, makeULID(61), math.MinInt64, 1, 7); err != nil {
				return err
			}
			// Claim at -50 with ttl 50 -> expires 0.
			if _, err := idem.ApplyClaimIfAbsent(tx, kNeg, makeULID(62), -50, 50, 8); err != nil {
				return err
			}
			// Claim at 0 with ttl 10 -> expires 10.
			if _, err := idem.ApplyClaimIfAbsent(tx, kZero, makeULID(63), 0, 10, 9); err != nil {
				return err
			}
			return nil
		}, 9))

		var sweep idem.SweepResult
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			var sErr error
			sweep, sErr = idem.ApplySweepExpired(tx, 0, 10)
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

// TestIdemTraceBufferingInOverlayAndApplyDelivery verifies that idem trace
// events emitted inside an outbox.Overlay or outbox.ApplyDelivery handler are
// buffered until Flush and dropped on Discard or OutcomeRejected.
func TestIdemTraceBufferingInOverlayAndApplyDelivery(t *testing.T) {
	ctx := context.Background()

	forEachBackend(t, func(t *testing.T, makePart func(groupID uint32, partID partition.PartitionID) partitionBackend) {
		const (
			pRun  partition.PartitionID = 200
			pIdem partition.PartitionID = 100
		)
		p := makePart(1, pIdem)

		k := idem.Key{AccountID: "acct-trace", Key: "k-tomb"}
		r1 := makeULID(95)
		require.NoError(t, p.Apply(func(tx outbox.Txn) error {
			res, err := idem.ApplyClaimIfAbsent(tx, k, r1, 1000, 500, 1)
			require.NoError(t, err)
			require.True(t, res.Created)
			return nil
		}, 1))

		reg := outbox.NewDestRegistry()
		shouldReject := true
		require.NoError(t, reg.Register(outbox.OpKindIdemTombstone, func(
			_ context.Context,
			subTx outbox.Txn,
			destPartSeq partition.PartitionSeq,
			_ outbox.Intent,
		) (outbox.Outcome, error) {
			tombRes, err := idem.ApplyTombstoneIfOwner(subTx, k, r1, 1100, 1400, destPartSeq)
			if err != nil {
				return outbox.Outcome{}, err
			}
			require.True(t, tombRes.Tombstoned)
			if shouldReject {
				return outbox.Rejected(42), nil
			}
			return outbox.Accepted(), nil
		}))

		// 1. ApplyDelivery with OutcomeRejected must drop buffered TraceTombstone events and mutations.
		var idemEvs []idem.TraceEvent
		idemSink := idem.TraceSinkFunc(func(ev idem.TraceEvent) {
			idemEvs = append(idemEvs, ev)
		})
		var delRes outbox.DeliveryResult
		require.NoError(t, p.Apply(func(tx outbox.Txn) error {
			var dErr error
			delRes, dErr = outbox.ApplyDelivery(ctx, pIdem, 2, idem.WithTraceSink(tx, idemSink), outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: pRun, SourceOpID: 1},
				DestPartID: pIdem,
				Kind:       outbox.OpKindIdemTombstone,
			}, reg)
			return dErr
		}, 2))
		require.Equal(t, outbox.DeliveryApplied, delRes.Status)
		require.Equal(t, outbox.OutcomeRejected, delRes.Outcome.Code)
		require.Empty(t, idemEvs, "rejected ApplyDelivery must emit zero TraceTombstone events")

		ent, ok, err := idem.Lookup(p.Reader(), k, 1100)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, idem.StatusActive, ent.Status, "rejected ApplyDelivery must not commit tombstone")

		// 2. ApplyDelivery with OutcomeAccepted must emit exactly one TraceTombstone event on Flush.
		shouldReject = false
		require.NoError(t, p.Apply(func(tx outbox.Txn) error {
			var dErr error
			delRes, dErr = outbox.ApplyDelivery(ctx, pIdem, 3, idem.WithTraceSink(tx, idemSink), outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: pRun, SourceOpID: 2},
				DestPartID: pIdem,
				Kind:       outbox.OpKindIdemTombstone,
			}, reg)
			return dErr
		}, 3))
		require.Equal(t, outbox.DeliveryApplied, delRes.Status)
		require.Equal(t, outbox.OutcomeAccepted, delRes.Outcome.Code)
		require.Len(t, idemEvs, 1)
		require.Equal(t, idem.TraceTombstone, idemEvs[0].Kind)
		require.Equal(t, k, idemEvs[0].Key)
		require.Equal(t, r1, idemEvs[0].RunID)
		require.Equal(t, int64(1400), idemEvs[0].ExpiresAtMS)
		require.Equal(t, partition.PartitionSeq(3), idemEvs[0].PartitionSeq)

		ent, ok, err = idem.Lookup(p.Reader(), k, 1100)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, idem.StatusTombstone, ent.Status)

		// 3. Direct wrapping idem.WithTraceSink(ov, idemSink): Discard leaks zero events; Flush emits once.
		k2 := idem.Key{AccountID: "acct-trace", Key: "k-direct-ov"}
		r2 := makeULID(96)
		idemEvs = nil

		require.NoError(t, p.Apply(func(tx outbox.Txn) error {
			ovDiscard := outbox.NewOverlay(tx, tx)
			tracedDiscard := idem.WithTraceSink(ovDiscard, idemSink)
			res, cErr := idem.ApplyClaimIfAbsent(tracedDiscard, k2, r2, 1200, 500, 4)
			if cErr != nil {
				return cErr
			}
			require.True(t, res.Created)
			require.Empty(t, idemEvs, "trace event must remain buffered before Flush")
			ovDiscard.Discard()
			require.Empty(t, idemEvs, "ov.Discard must leak zero trace events")
			return nil
		}, 4))
		require.Empty(t, idemEvs)
		_, foundK2, err := idem.Lookup(p.Reader(), k2, 1200)
		require.NoError(t, err)
		require.False(t, foundK2)

		require.NoError(t, p.Apply(func(tx outbox.Txn) error {
			ovFlush := outbox.NewOverlay(tx, tx)
			defer ovFlush.Discard()
			tracedFlush := idem.WithTraceSink(ovFlush, idemSink)
			res, cErr := idem.ApplyClaimIfAbsent(tracedFlush, k2, r2, 1200, 500, 5)
			if cErr != nil {
				return cErr
			}
			require.True(t, res.Created)
			require.Empty(t, idemEvs, "trace event must remain buffered until ov.Flush")
			if fErr := ovFlush.Flush(); fErr != nil {
				return fErr
			}
			return nil
		}, 5))
		require.Len(t, idemEvs, 1, "ov.Flush must emit buffered trace event exactly once")
		require.Equal(t, idem.TraceClaimCreated, idemEvs[0].Kind)
		require.Equal(t, k2, idemEvs[0].Key)
		require.Equal(t, r2, idemEvs[0].RunID)
		require.Equal(t, partition.PartitionSeq(5), idemEvs[0].PartitionSeq)
	})
}
