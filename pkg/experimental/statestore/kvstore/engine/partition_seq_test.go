package engine

import (
	"bytes"
	"context"
	"errors"
	"math"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/stretchr/testify/require"
)

// controllableLog is a test Log with configurable starting GroupLSN, payload
// capture, and injected stage errors/panics.
type controllableLog struct {
	mu          sync.Mutex
	nextLSN     uint64
	records     map[uint64][]byte
	failNextErr error
	panicNext   bool
}

func newControllableLog(startAfterLSN uint64) *controllableLog {
	return &controllableLog{
		nextLSN: startAfterLSN,
		records: make(map[uint64][]byte),
	}
}

func (l *controllableLog) Stage(payload []byte) (Staged, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.panicNext {
		l.panicNext = false
		panic("injected log stage panic")
	}
	if l.failNextErr != nil {
		err := l.failNextErr
		l.failNextErr = nil
		return Staged{}, err
	}
	l.nextLSN++
	lsn := l.nextLSN
	l.records[lsn] = bytes.Clone(payload)
	return Staged{LSN: lsn}, nil
}

func (l *controllableLog) Finish(context.Context, Staged) error { return nil }

func (l *controllableLog) WaitCommitted(context.Context, uint64) error { return nil }

func (l *controllableLog) lastLSN() uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.nextLSN
}

func (l *controllableLog) setNextLSN(lsn uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.nextLSN = lsn
}

func (l *controllableLog) payload(lsn uint64) []byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.records[lsn]
}

func TestRangeIndexThresholdUnchanged(t *testing.T) {
	require.Equal(t, 64, rangeIndexThreshold, "KV ordered pending-name index threshold must remain 64")
}

func TestMemEnginePartitionSeqCrashAndFlush(t *testing.T) {
	eng := NewMemEngine()
	k1 := valueKey(t, 1, "k1")
	k2 := valueKey(t, 1, "k2")

	require.Equal(t, partition.PartitionSeq(0), eng.AppliedPartitionSeq())

	// Non-empty mutation batch with PartitionSeq == 0 must be rejected.
	err := eng.ApplyWithPartitionSeq([]Mutation{
		{Op: OpPut, Key: k1, Meta: kvstore.Meta{Version: 1, ValueLen: 1}, Value: []byte("a")},
	}, 1, 0)
	require.ErrorIs(t, err, partition.ErrInvalidPartitionSeq)
	require.Equal(t, uint64(0), eng.AppliedLSN())
	require.Equal(t, partition.PartitionSeq(0), eng.AppliedPartitionSeq())

	// Control-only catch-up with PartitionSeq == 0 is allowed on empty engine.
	require.NoError(t, eng.ApplyWithPartitionSeq(nil, 5, 0))
	require.Equal(t, uint64(5), eng.AppliedLSN())
	require.Equal(t, partition.PartitionSeq(0), eng.AppliedPartitionSeq())

	// Apply batch 1 at GroupLSN 10, PartitionSeq 1 and flush.
	require.NoError(t, eng.ApplyWithPartitionSeq([]Mutation{
		{Op: OpPut, Key: k1, Meta: kvstore.Meta{Version: 1, ValueLen: 2}, Value: []byte("v1")},
	}, 10, 1))
	require.Equal(t, uint64(10), eng.AppliedLSN())
	require.Equal(t, partition.PartitionSeq(1), eng.AppliedPartitionSeq())
	flushed, err := eng.Flush()
	require.NoError(t, err)
	require.Equal(t, uint64(10), flushed)

	// Regressive PartitionSeq must be rejected atomically without mutating state.
	err = eng.ApplyWithPartitionSeq([]Mutation{
		{Op: OpPut, Key: k2, Meta: kvstore.Meta{Version: 2, ValueLen: 2}, Value: []byte("v2")},
	}, 11, 0)
	require.ErrorIs(t, err, partition.ErrInvalidPartitionSeq)
	require.Equal(t, uint64(10), eng.AppliedLSN())
	require.Equal(t, partition.PartitionSeq(1), eng.AppliedPartitionSeq())

	// Duplicate PartitionSeq (== livePartSeq) with non-empty mutations must be rejected.
	err = eng.ApplyWithPartitionSeq([]Mutation{
		{Op: OpPut, Key: k2, Meta: kvstore.Meta{Version: 2, ValueLen: 2}, Value: []byte("v2")},
	}, 11, 1)
	require.ErrorIs(t, err, partition.ErrNonMonotonicSeq)
	require.Equal(t, uint64(10), eng.AppliedLSN())
	require.Equal(t, partition.PartitionSeq(1), eng.AppliedPartitionSeq())

	// Regressive PartitionSeq (< livePartSeq) on empty/control catch-up must be rejected.
	err = eng.ApplyWithPartitionSeq(nil, 11, 0)
	require.ErrorIs(t, err, partition.ErrNonMonotonicSeq)
	require.Equal(t, uint64(10), eng.AppliedLSN())
	require.Equal(t, partition.PartitionSeq(1), eng.AppliedPartitionSeq())

	// Apply batch 2 (unflushed) at GroupLSN 11, PartitionSeq 2, then Crash.
	require.NoError(t, eng.ApplyWithPartitionSeq([]Mutation{
		{Op: OpPut, Key: k2, Meta: kvstore.Meta{Version: 2, ValueLen: 2}, Value: []byte("v2")},
	}, 11, 2))
	require.Equal(t, uint64(11), eng.AppliedLSN())
	require.Equal(t, partition.PartitionSeq(2), eng.AppliedPartitionSeq())

	eng.Crash()
	require.Equal(t, uint64(10), eng.AppliedLSN())
	require.Equal(t, partition.PartitionSeq(1), eng.AppliedPartitionSeq())

	_, ok, err := eng.GetMeta(k1)
	require.NoError(t, err)
	require.True(t, ok, "flushed key must survive Crash")
	_, ok, err = eng.GetMeta(k2)
	require.NoError(t, err)
	require.False(t, ok, "unflushed key must be rolled back on Crash")

	// Control-only catch-up preserves PartitionSeq == 1.
	require.NoError(t, eng.ApplyWithPartitionSeq(nil, 20, 1))
	require.Equal(t, uint64(20), eng.AppliedLSN())
	require.Equal(t, partition.PartitionSeq(1), eng.AppliedPartitionSeq())
}

// TestPartitionSeqMigrationGroupLSNResetNoVersionRegression proves that
// migrating a partition from a high-GroupLSN source (GroupLSN >= 900_000_000,
// PartitionSeq = 50) to a low-GroupLSN destination (GroupLSN = 0 -> 1..) never
// regresses KV Meta.Version or list ItemSeq, and properly seeds TTL sweeps.
func TestPartitionSeqMigrationGroupLSNResetNoVersionRegression(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock(10_000)

	const (
		partID    = partition.PartitionID(42)
		srcEpoch  = partition.OwnershipEpoch(3)
		dstEpoch  = partition.OwnershipEpoch(4)
		srcBaseGL = uint64(900_000_000)
	)

	srcEng := NewMemEngine()
	srcLog := newControllableLog(srcBaseGL)
	srcTbl, err := NewTable(TableOptions{
		Engine:               srcEng,
		Log:                  srcLog,
		Clock:                clk,
		PartitionID:          partID,
		OwnershipEpoch:       srcEpoch,
		UsePartitionEnvelope: true,
	})
	require.NoError(t, err)

	// Advance physical GroupLSN floor via control record (RecTermBarrier) on Source.
	// Must NOT advance PartitionSeq!
	srcTbl.SetLastLSN(srcBaseGL)
	require.Equal(t, partition.PartitionSeq(0), srcTbl.LastPartitionSeq())

	kPerm := valueKey(t, 1, "perm")
	kTTL := valueKey(t, 1, "ttl-migrated")
	kCycle := valueKey(t, 1, "delete-recreate")
	kList := listKey(t, 1, "events")
	kListCleared := listKey(t, 1, "cleared-list")

	var ops uint64
	// 1..10: Set + overwrite permanent key.
	var lastPermMeta kvstore.Meta
	for i := 0; i < 10; i++ {
		m, serr := srcTbl.Set(ctx, kvstore.SetReq{Key: kPerm, Value: []byte("perm-val")})
		require.NoError(t, serr)
		require.LessOrEqual(t, m.Version, uint64(i+1))
		require.Less(t, m.Version, srcBaseGL, "version must be driven by PartitionSeq, never GroupLSN")
		lastPermMeta = m
		ops++
	}

	// Simulate intervening WAL control records at GroupLSN + 100.
	srcLog.setNextLSN(srcLog.lastLSN() + 100)
	srcTbl.SetLastLSN(srcLog.lastLSN())
	require.Equal(t, partition.PartitionSeq(ops), srcTbl.LastPartitionSeq())

	// 11..12: Set TTL key + Extend TTL key.
	ttlMeta, err := srcTbl.Set(ctx, kvstore.SetReq{Key: kTTL, Value: []byte("temp"), TTL: 5 * time.Second})
	require.NoError(t, err)
	ops++
	require.Equal(t, ops, ttlMeta.Version)
	require.NoError(t, srcTbl.Extend(ctx, kTTL, clk.NowMS()+10_000))
	ops++

	// 13..24: Delete and recreate kCycle 4 times (3 ops per cycle: Set, Delete, Set... -> 12 ops).
	var lastCycleMeta kvstore.Meta
	for i := 0; i < 6; i++ {
		m, serr := srcTbl.Set(ctx, kvstore.SetReq{Key: kCycle, Value: []byte("cycle")})
		require.NoError(t, serr)
		ops++
		require.Greater(t, m.Version, lastCycleMeta.Version)
		require.Less(t, m.Version, srcBaseGL)
		lastCycleMeta = m

		require.NoError(t, srcTbl.Delete(ctx, kvstore.DeleteReq{Key: kCycle}))
		ops++
	}

	// 25..44: Push 20 items into kList.
	for i := 0; i < 20; i++ {
		pushed, perr := srcTbl.Push(ctx, kvstore.PushReq{
			Key:  kList,
			Item: kvstore.Item{ID: string(rune('a' + i)), Value: []byte("item")},
		})
		require.NoError(t, perr)
		require.True(t, pushed)
		ops++
	}

	// 45..46: Push + Clear kListCleared.
	pushed, err := srcTbl.Push(ctx, kvstore.PushReq{
		Key:  kListCleared,
		Item: kvstore.Item{ID: "gone", Value: []byte("x")},
	})
	require.NoError(t, err)
	require.True(t, pushed)
	ops++
	require.NoError(t, srcTbl.Clear(ctx, kListCleared))
	ops++

	// 47..50: 4 more writes to reach PartitionSeq == 50 exactly.
	for i := 0; i < 4; i++ {
		kExtra := valueKey(t, 1, "extra-"+string(rune('0'+i)))
		m, serr := srcTbl.Set(ctx, kvstore.SetReq{Key: kExtra, Value: []byte("e")})
		require.NoError(t, serr)
		ops++
		require.Equal(t, ops, m.Version)
	}
	require.Equal(t, uint64(50), ops)

	// Commit and apply everything on Source, plus a trailing control record catch-up.
	require.NoError(t, srcTbl.Commit(srcLog.lastLSN()))
	controlTarget := srcLog.lastLSN() + 50
	srcTbl.AdvanceCommit(controlTarget)
	require.NoError(t, srcTbl.Apply(controlTarget))

	require.Equal(t, controlTarget, srcEng.AppliedLSN())
	require.Greater(t, srcEng.AppliedLSN(), srcBaseGL)
	require.Equal(t, partition.PartitionSeq(50), srcEng.AppliedPartitionSeq())
	require.Equal(t, partition.PartitionSeq(50), srcTbl.AppliedPartitionSeq())

	// Capture list stat on Source before migration.
	srcListStat, err := srcTbl.Stat(ctx, kList)
	require.NoError(t, err)
	require.Equal(t, uint32(20), srcListStat.Count)
	require.LessOrEqual(t, srcListStat.LastSeq, uint64(50))
	require.Greater(t, srcListStat.LastSeq, uint64(0))

	// Export logical snapshot from Source at PartitionSeq == 50.
	snapPartSeq, entries, err := srcEng.ExportLogicalSnapshot()
	require.NoError(t, err)
	require.Equal(t, partition.PartitionSeq(50), snapPartSeq)
	require.NotEmpty(t, entries)

	// Import into fresh Destination MemEngine (GroupLSN resets to 0!).
	dstEng := NewMemEngine()
	require.NoError(t, dstEng.ImportLogicalSnapshot(snapPartSeq, entries))
	require.Equal(t, uint64(0), dstEng.AppliedLSN())
	require.Equal(t, partition.PartitionSeq(50), dstEng.AppliedPartitionSeq())

	// Destination Crash right after snapshot import must preserve imported state.
	dstEng.Crash()
	require.Equal(t, uint64(0), dstEng.AppliedLSN())
	require.Equal(t, partition.PartitionSeq(50), dstEng.AppliedPartitionSeq())

	// Open Destination Table starting at physical GroupLSN = 1.
	dstLog := newControllableLog(0)
	dstTbl, err := NewTable(TableOptions{
		Engine:               dstEng,
		Log:                  dstLog,
		Clock:                clk,
		PartitionID:          partID,
		OwnershipEpoch:       dstEpoch,
		UsePartitionEnvelope: true,
	})
	require.NoError(t, err)
	require.Equal(t, partition.PartitionSeq(50), dstTbl.AppliedPartitionSeq())
	require.Equal(t, partition.PartitionSeq(50), dstTbl.LastPartitionSeq())
	require.Equal(t, uint64(0), dstEng.AppliedLSN())
	require.True(t, dstTbl.HasSweepableData(), "migrated partition with keys at GroupLSN==0 must seed TTL sweep hint")

	// Verify migrated values and list items are readable before any destination write.
	gotPermMeta, gotPermVal, err := dstTbl.Get(ctx, kPerm, nil)
	require.NoError(t, err)
	require.Equal(t, lastPermMeta.Version, gotPermMeta.Version)
	require.Equal(t, []byte("perm-val"), gotPermVal)

	gotItems, err := dstTbl.Peek(ctx, kList, 0, kvstore.NoMaxSeq)
	require.NoError(t, err)
	require.Len(t, gotItems, 20)
	require.Equal(t, srcListStat.LastSeq, gotItems[len(gotItems)-1].Seq)

	// Destination write 1 (GroupLSN = 1): recreate kCycle -> Meta.Version MUST be 51 (> 50, NOT 1!).
	recreatedMeta, err := dstTbl.Set(ctx, kvstore.SetReq{Key: kCycle, Value: []byte("post-mig")})
	require.NoError(t, err)
	require.Equal(t, uint64(1), dstLog.lastLSN())
	require.Equal(t, uint64(51), recreatedMeta.Version, "BugSeqResetToGroupLSN: Meta.Version must continue past 50")
	require.Greater(t, recreatedMeta.Version, lastCycleMeta.Version)

	// Destination write 2 (GroupLSN = 2): push onto migrated list kList -> ItemSeq MUST be > 50 (52)!
	pushed, err = dstTbl.Push(ctx, kvstore.PushReq{
		Key:  kList,
		Item: kvstore.Item{ID: "post-mig-item", Value: []byte("after")},
	})
	require.NoError(t, err)
	require.True(t, pushed)
	require.Equal(t, uint64(2), dstLog.lastLSN())

	gotItems, err = dstTbl.Peek(ctx, kList, 0, kvstore.NoMaxSeq)
	require.NoError(t, err)
	require.Len(t, gotItems, 21)
	require.Equal(t, uint64(52), gotItems[20].Seq, "BugSeqResetToGroupLSN: list ItemSeq must continue past 50")

	// Destination write 3 (GroupLSN = 3): recreate previously cleared list -> ItemSeq MUST be 53 (> 50)!
	pushed, err = dstTbl.Push(ctx, kvstore.PushReq{
		Key:  kListCleared,
		Item: kvstore.Item{ID: "reborn", Value: []byte("ok")},
	})
	require.NoError(t, err)
	require.True(t, pushed)
	rebornItems, err := dstTbl.Peek(ctx, kListCleared, 0, kvstore.NoMaxSeq)
	require.NoError(t, err)
	require.Len(t, rebornItems, 1)
	require.Equal(t, uint64(53), rebornItems[0].Seq)

	// Verify envelope staged at Destination GroupLSN = 1 carries PartitionSeq = 51 and dstEpoch.
	env1, err := partition.DecodeEnvelope(dstLog.payload(1), false)
	require.NoError(t, err)
	require.Equal(t, partID, env1.PartitionID)
	require.Equal(t, dstEpoch, env1.OwnershipEpoch)
	require.Equal(t, partition.PartitionSeq(51), env1.FirstSeq)
	require.Equal(t, uint32(1), env1.BatchCount)

	// Commit destination writes 1..3 and verify physical vs logical watermarks.
	require.NoError(t, dstTbl.Commit(dstLog.lastLSN()))
	require.Equal(t, uint64(3), dstEng.AppliedLSN())
	require.Equal(t, partition.PartitionSeq(53), dstEng.AppliedPartitionSeq())
	require.Equal(t, partition.PartitionSeq(53), dstTbl.AppliedPartitionSeq())

	// Expire migrated TTL key kTTL and verify Destination sweeps it cleanly.
	clk.advance(15 * time.Second)
	next, deleted, err := dstTbl.Sweep(ctx, nil, 64)
	require.NoError(t, err)
	require.Nil(t, next)
	require.Equal(t, 1, deleted, "migrated TTL key must be swept on destination")
	require.NoError(t, dstTbl.Commit(dstLog.lastLSN()))
	require.True(t, dstTbl.HasSweepableData())

	// Stage a new unapplied TTL write on Destination (GroupLSN=5, PartSeq=55)
	// and verify a full sweep does NOT prematurely clear HasSweepableData while unapplied!
	kNewTTL := valueKey(t, 1, "unapplied-dest-ttl")
	_, err = dstTbl.Set(ctx, kvstore.SetReq{Key: kNewTTL, Value: []byte("u"), TTL: time.Second})
	require.NoError(t, err)
	next, deleted, err = dstTbl.Sweep(ctx, nil, 64)
	require.NoError(t, err)
	require.Nil(t, next)
	require.Zero(t, deleted)
	require.True(t, dstTbl.HasSweepableData(), "unapplied destination TTL write must prevent clearing sweep hint")

	// Apply, expire, sweep, and confirm hint clears after second clean full sweep.
	require.NoError(t, dstTbl.Commit(dstLog.lastLSN()))
	clk.advance(5 * time.Second)
	next, deleted, err = dstTbl.Sweep(ctx, nil, 64)
	require.NoError(t, err)
	require.Nil(t, next)
	require.Equal(t, 1, deleted)
	require.NoError(t, dstTbl.Commit(dstLog.lastLSN()))

	next, deleted, err = dstTbl.Sweep(ctx, nil, 64)
	require.NoError(t, err)
	require.Nil(t, next)
	require.Zero(t, deleted)
	require.False(t, dstTbl.HasSweepableData(), "full sweep with zero TTL keys must clear sweep hint")
}

func TestPartitionEnvelopeZeroCopyRoundTripAndContiguousValidation(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock(5_000)

	const (
		partID = partition.PartitionID(7)
		epoch1 = partition.OwnershipEpoch(2)
		epoch2 = partition.OwnershipEpoch(3)
	)

	// NewTable option validation for UsePartitionEnvelope.
	_, err := NewTable(TableOptions{
		Engine:               NewMemEngine(),
		Log:                  newControllableLog(0),
		Clock:                clk,
		UsePartitionEnvelope: true,
		OwnershipEpoch:       epoch1,
	})
	require.ErrorIs(t, err, kvstore.ErrInvalidArg, "missing PartitionID must be rejected")

	_, err = NewTable(TableOptions{
		Engine:               NewMemEngine(),
		Log:                  newControllableLog(0),
		Clock:                clk,
		UsePartitionEnvelope: true,
		PartitionID:          partID,
	})
	require.ErrorIs(t, err, kvstore.ErrInvalidArg, "missing OwnershipEpoch must be rejected")

	// Primary table using dynamic OwnershipEpochFn + SetOwnershipEpoch coverage.
	var dynEpoch atomic.Uint64
	dynEpoch.Store(uint64(epoch1))
	priEng := NewMemEngine()
	priLog := newControllableLog(100) // physical GroupLSN starts at 101
	priTbl, err := NewTable(TableOptions{
		Engine:               priEng,
		Log:                  priLog,
		Clock:                clk,
		PartitionID:          partID,
		OwnershipEpochFn:     func() partition.OwnershipEpoch { return partition.OwnershipEpoch(dynEpoch.Load()) },
		UsePartitionEnvelope: true,
	})
	require.NoError(t, err)
	require.Equal(t, partID, priTbl.PartitionID())
	require.Equal(t, epoch1, priTbl.OwnershipEpoch())

	// SetLastLSN (control record) advances ONLY GroupLSN, never PartitionSeq.
	priTbl.SetLastLSN(100)
	require.Equal(t, partition.PartitionSeq(0), priTbl.LastPartitionSeq())

	k1 := valueKey(t, 1, "alpha")
	k2 := valueKey(t, 1, "beta")
	lk := listKey(t, 1, "items")

	// 1. Failed Stage must rewind Sequencer with zero gap.
	injectedStageErr := errors.New("injected stage failure")
	priLog.mu.Lock()
	priLog.failNextErr = injectedStageErr
	priLog.mu.Unlock()
	_, err = priTbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("fail")})
	require.ErrorIs(t, err, injectedStageErr)
	require.Equal(t, partition.PartitionSeq(0), priTbl.LastPartitionSeq())
	require.Equal(t, int64(0), priTbl.OverlayBytes())

	// 2. Panicking Stage must also rewind Sequencer with zero gap and release locks/budget.
	priLog.mu.Lock()
	priLog.panicNext = true
	priLog.mu.Unlock()
	require.Panics(t, func() {
		_, _ = priTbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("panic")})
	})
	require.Equal(t, partition.PartitionSeq(0), priTbl.LastPartitionSeq())
	require.Equal(t, int64(0), priTbl.OverlayBytes())

	// 3. Invalid dynamic OwnershipEpoch == 0 fails PutEnvelopeHeader and rewinds Sequencer cleanly.
	dynEpoch.Store(0)
	_, err = priTbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("bad-epoch")})
	require.ErrorIs(t, err, partition.ErrInvalidOwnershipEpoch)
	require.Equal(t, partition.PartitionSeq(0), priTbl.LastPartitionSeq())
	require.Equal(t, int64(0), priTbl.OverlayBytes())
	dynEpoch.Store(uint64(epoch1))

	// 4. Perform all mutation types on Primary and verify 29-byte envelopes.
	m1, err := priTbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1"), TTL: time.Minute})
	require.NoError(t, err)
	require.Equal(t, uint64(1), m1.Version) // FirstSeq == 1 (no gap from failed/panicked stages!)
	lsn1 := priLog.lastLSN()
	require.Equal(t, uint64(101), lsn1)

	require.NoError(t, priTbl.Extend(ctx, k1, clk.NowMS()+120_000))
	lsn2 := priLog.lastLSN()

	// Bump dynamic OwnershipEpoch to epoch2 before subsequent writes.
	dynEpoch.Store(uint64(epoch2))
	_, err = priTbl.Set(ctx, kvstore.SetReq{Key: k2, Value: []byte("v2")})
	require.NoError(t, err)
	lsn3 := priLog.lastLSN()

	require.NoError(t, priTbl.Delete(ctx, kvstore.DeleteReq{Key: k2}))
	lsn4 := priLog.lastLSN()

	pushed, err := priTbl.Push(ctx, kvstore.PushReq{Key: lk, Item: kvstore.Item{ID: "i1", Value: []byte("a")}})
	require.NoError(t, err)
	require.True(t, pushed)
	lsn5 := priLog.lastLSN()

	pushed, err = priTbl.Push(ctx, kvstore.PushReq{Key: lk, Item: kvstore.Item{ID: "i2", Value: []byte("b")}})
	require.NoError(t, err)
	require.True(t, pushed)
	lsn6 := priLog.lastLSN()

	require.NoError(t, priTbl.Remove(ctx, kvstore.RemoveReq{Key: lk, IDs: []string{"i1"}}))
	lsn7 := priLog.lastLSN()

	require.NoError(t, priTbl.Clear(ctx, lk))
	lsn8 := priLog.lastLSN()

	lsns := []uint64{lsn1, lsn2, lsn3, lsn4, lsn5, lsn6, lsn7, lsn8}
	wantEpochs := []partition.OwnershipEpoch{epoch1, epoch1, epoch2, epoch2, epoch2, epoch2, epoch2, epoch2}
	for i, lsn := range lsns {
		raw := priLog.payload(lsn)
		require.Greater(t, len(raw), partition.EnvelopeHeaderSize)
		env, derr := partition.DecodeEnvelope(raw, true)
		require.NoError(t, derr)
		require.Equal(t, partID, env.PartitionID)
		require.Equal(t, wantEpochs[i], env.OwnershipEpoch)
		require.Equal(t, partition.PartitionSeq(i+1), env.FirstSeq)
		require.Equal(t, uint32(1), env.BatchCount)
		muts, merr := DecodeMutations(nil, env.Payload)
		require.NoError(t, merr)
		require.NotEmpty(t, muts)
	}

	// 5. Follower replication & ShardStaging.Admit validation.
	folEng := NewMemEngine()
	folTbl, err := NewTable(TableOptions{
		Engine:               folEng,
		Log:                  newControllableLog(0),
		Clock:                clk,
		PartitionID:          partID,
		OwnershipEpoch:       epoch1,
		UsePartitionEnvelope: true,
	})
	require.NoError(t, err)
	require.Equal(t, epoch1, folTbl.OwnershipEpoch())
	staging := NewShardStaging(folTbl, folEng, DefaultOverlayBytes)

	// Reject malformed/truncated envelope in both Admit and AddReplicated.
	shortPayload := []byte{1, 2, 3}
	ok, err := staging.Admit([]shard.AdmitItem{{Kind: shard.AdmitEngineRecord, LSN: 101, Payload: shortPayload}})
	require.False(t, ok)
	require.ErrorIs(t, err, partition.ErrInvalidEnvelope)
	cls, known := ClassifyError(err)
	require.True(t, known)
	require.Equal(t, shard.ClassFatalStorage, cls)

	err = folTbl.AddReplicated(101, shortPayload)
	require.ErrorIs(t, err, partition.ErrInvalidEnvelope)

	// Reject wrong PartitionID in both Admit and AddReplicated.
	wrongPartRaw, err := partition.EncodeEnvelope(partition.MutationEnvelope{
		PartitionID:    partID + 99,
		OwnershipEpoch: epoch1,
		FirstSeq:       1,
		BatchCount:     1,
		Payload:        encodePutPayload(k1, 1, []byte("wrong")),
	})
	require.NoError(t, err)
	ok, err = staging.Admit([]shard.AdmitItem{{Kind: shard.AdmitEngineRecord, LSN: 101, Payload: wrongPartRaw}})
	require.False(t, ok)
	require.ErrorIs(t, err, partition.ErrWrongPartition)
	err = folTbl.AddReplicated(101, wrongPartRaw)
	require.ErrorIs(t, err, partition.ErrWrongPartition)

	// Reject sequence gap (FirstSeq=2 when prev=0) in both Admit and AddReplicated.
	ok, err = staging.Admit([]shard.AdmitItem{{Kind: shard.AdmitEngineRecord, LSN: 101, Payload: priLog.payload(lsn2)}})
	require.False(t, ok)
	require.ErrorIs(t, err, partition.ErrNonContiguousSeq)
	err = folTbl.AddReplicated(101, priLog.payload(lsn2))
	require.ErrorIs(t, err, partition.ErrNonContiguousSeq)

	// Admit and replay lsn1..lsn4 cleanly (lsn1..2 at epoch1, lsn3..4 at epoch2 >= epoch1).
	var admitItems []shard.AdmitItem
	for _, lsn := range lsns[:4] {
		admitItems = append(admitItems, shard.AdmitItem{
			Kind:    shard.AdmitEngineRecord,
			LSN:     lsn,
			Payload: priLog.payload(lsn),
		})
	}
	ok, err = staging.Admit(admitItems)
	require.NoError(t, err)
	require.True(t, ok)
	for _, lsn := range lsns[:4] {
		require.NoError(t, staging.Add(lsn, priLog.payload(lsn)))
	}
	require.Equal(t, partition.PartitionSeq(4), folTbl.LastPartitionSeq())

	// Advance follower epoch to epoch2 after lsn1..lsn2 committed.
	folTbl.SetOwnershipEpoch(epoch2)
	require.Equal(t, epoch2, folTbl.OwnershipEpoch())

	// Reject duplicate / regressive FirstSeq (FirstSeq=4 after prev=4) in Admit and AddReplicated.
	dupSeqRaw, err := partition.EncodeEnvelope(partition.MutationEnvelope{
		PartitionID:    partID,
		OwnershipEpoch: epoch2,
		FirstSeq:       4,
		BatchCount:     1,
		Payload:        encodePutPayload(k1, 4, []byte("dup")),
	})
	require.NoError(t, err)
	ok, err = staging.Admit([]shard.AdmitItem{{Kind: shard.AdmitEngineRecord, LSN: lsn4 + 1, Payload: dupSeqRaw}})
	require.False(t, ok)
	require.ErrorIs(t, err, partition.ErrNonContiguousSeq)
	err = folTbl.AddReplicated(lsn4+1, dupSeqRaw)
	require.ErrorIs(t, err, partition.ErrNonContiguousSeq)

	// Test Truncate rollback of uncommitted overlay entries:
	// Commit only lsn1..lsn2, keep lsn3..lsn4 uncommitted, then Truncate(lsn2).
	staging.AdvanceCommit(lsn2)
	staging.Truncate(lsn2)
	require.Equal(t, partition.PartitionSeq(2), folTbl.LastPartitionSeq())

	// Re-admitting and re-adding lsn3..lsn8 after Truncate(lsn2) must succeed contiguously!
	for _, lsn := range lsns[2:] {
		ok, err = staging.Admit([]shard.AdmitItem{{Kind: shard.AdmitEngineRecord, LSN: lsn, Payload: priLog.payload(lsn)}})
		require.NoError(t, err)
		require.True(t, ok)
		require.NoError(t, staging.Add(lsn, priLog.payload(lsn)))
	}
	require.Equal(t, partition.PartitionSeq(8), folTbl.LastPartitionSeq())

	// Apply all 8 records and verify Follower engine matches Primary engine.
	staging.AdvanceCommit(lsn8)
	res := staging.Apply(lsn8)
	require.NoError(t, res.Err)
	require.Equal(t, lsn8, res.AppliedThrough)
	require.Equal(t, partition.PartitionSeq(8), folEng.AppliedPartitionSeq())
	require.Equal(t, partition.PartitionSeq(8), folTbl.AppliedPartitionSeq())

	// Verify multi-seq BatchCount > 1 envelope advances PartitionSeq by BatchCount.
	multiSeqRaw, err := partition.EncodeEnvelope(partition.MutationEnvelope{
		PartitionID:    partID,
		OwnershipEpoch: epoch2,
		FirstSeq:       9,
		BatchCount:     3, // occupies [9, 10, 11]
		Payload:        encodePutPayload(k2, 11, []byte("multi")),
	})
	require.NoError(t, err)
	require.NoError(t, folTbl.AddReplicated(lsn8+1, multiSeqRaw))
	require.Equal(t, partition.PartitionSeq(11), folTbl.LastPartitionSeq())

	// FirstSeq=10 (inside previous batch) must be rejected; FirstSeq=12 must be accepted.
	badNextRaw, err := partition.EncodeEnvelope(partition.MutationEnvelope{
		PartitionID:    partID,
		OwnershipEpoch: epoch2,
		FirstSeq:       10,
		BatchCount:     1,
		Payload:        encodePutPayload(k2, 12, []byte("bad")),
	})
	require.NoError(t, err)
	require.ErrorIs(t, folTbl.AddReplicated(lsn8+2, badNextRaw), partition.ErrNonContiguousSeq)

	// Truncate entire uncommitted overlay back to applied state (lsn8, PartSeq=8).
	folTbl.Truncate(lsn8)
	require.Equal(t, partition.PartitionSeq(8), folTbl.LastPartitionSeq())
	require.Equal(t, int64(0), folTbl.OverlayBytes())

	// Admit with AdmitShardTruncate(AnchorLSN=0) followed by replacement at PartSeq=9 succeeds.
	ok, err = staging.Admit([]shard.AdmitItem{
		{Kind: shard.AdmitShardTruncate, LSN: 0, AnchorLSN: 0},
		{Kind: shard.AdmitEngineRecord, LSN: lsn8 + 1, Payload: multiSeqRaw},
	})
	require.NoError(t, err)
	require.True(t, ok)

	// Verify AddReplicatedBounded budget rejection does NOT advance PartitionSeq.
	folTbl.SetOverlayBudget(1) // impossibly small
	require.ErrorIs(t, folTbl.AddReplicatedBounded(lsn8+1, multiSeqRaw), kvstore.ErrOverlayFull)
	require.Equal(t, partition.PartitionSeq(8), folTbl.LastPartitionSeq())
	folTbl.SetOverlayBudget(DefaultOverlayBytes)
	require.NoError(t, folTbl.AddReplicatedBounded(lsn8+1, multiSeqRaw))
	require.Equal(t, partition.PartitionSeq(11), folTbl.LastPartitionSeq())
}

func TestPartitionEnvelopeHotPathZeroExtraAllocs(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector makes sync.Pool drop items")
	}
	if lockrank.Enabled {
		t.Skip("the lockrank build tag makes a lock allocate")
	}
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))

	clk := newFakeClock(1_700_000_000_000)
	eng := NewMemEngine()
	log := &nopLog{}
	tbl, err := NewTable(TableOptions{
		Engine:               eng,
		Log:                  log,
		Clock:                clk,
		PartitionID:          partition.PartitionID(1),
		OwnershipEpoch:       partition.OwnershipEpoch(1),
		UsePartitionEnvelope: true,
	})
	require.NoError(t, err)

	ctx := context.Background()
	k := valueKey(t, 1, "hot-env")
	val := make([]byte, 2048)

	// Warm pools.
	for range 200 {
		_, err := tbl.Set(ctx, kvstore.SetReq{Key: k, Value: val, TTL: time.Hour})
		require.NoError(t, err)
		clk.advance(time.Millisecond)
		require.NoError(t, tbl.Extend(ctx, k, clk.NowMS()+time.Hour.Milliseconds()))
	}
	require.NoError(t, tbl.Commit(log.next))

	if got := testing.AllocsPerRun(100, func() {
		if _, err := tbl.Set(ctx, kvstore.SetReq{Key: k, Value: val, TTL: time.Hour}); err != nil {
			t.Fatalf("Set: %v", err)
		}
	}); got != 0 {
		t.Fatalf("Set with UsePartitionEnvelope allocated %v times/run, want 0", got)
	}
	require.NoError(t, tbl.Commit(log.next))

	if got := testing.AllocsPerRun(100, func() {
		clk.advance(time.Millisecond)
		if err := tbl.Extend(ctx, k, clk.NowMS()+time.Hour.Milliseconds()); err != nil {
			t.Fatalf("Extend: %v", err)
		}
	}); got != 0 {
		t.Fatalf("Extend with UsePartitionEnvelope allocated %v times/run, want 0", got)
	}
	require.NoError(t, tbl.Commit(log.next))
}

// plainEngineOnly wraps Engine without implementing PartitionSeqEngine.
type plainEngineOnly struct {
	Engine
}

func TestNewTableRejectsUsePartitionEnvelopeWithoutPartitionSeqEngine(t *testing.T) {
	_, err := NewTable(TableOptions{
		Engine:               plainEngineOnly{Engine: NewMemEngine()},
		Log:                  newControllableLog(0),
		Clock:                newFakeClock(1000),
		PartitionID:          partition.PartitionID(1),
		OwnershipEpoch:       partition.OwnershipEpoch(1),
		UsePartitionEnvelope: true,
	})
	require.ErrorIs(t, err, kvstore.ErrInvalidArg)
}

func TestAdmitPostTruncateSequenceContiguity(t *testing.T) {
	const (
		partID = partition.PartitionID(11)
		epoch  = partition.OwnershipEpoch(2)
	)
	k := valueKey(t, 1, "admit-trunc")
	makeEnv := func(seq partition.PartitionSeq, ver uint64) []byte {
		t.Helper()
		raw, err := partition.EncodeEnvelope(partition.MutationEnvelope{
			PartitionID:    partID,
			OwnershipEpoch: epoch,
			FirstSeq:       seq,
			BatchCount:     1,
			Payload:        encodePutPayload(k, ver, []byte("val")),
		})
		require.NoError(t, err)
		return raw
	}

	rec1 := makeEnv(1, 1)
	rec2 := makeEnv(2, 2)
	rec99 := makeEnv(99, 99)

	for _, tc := range []struct {
		name      string
		maxBudget int64
	}{
		{name: "bounded_budget", maxBudget: DefaultOverlayBytes},
		{name: "unbounded_budget", maxBudget: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// P1-1: pre-existing overlay records at LSN 10 (seq=1) and LSN 11 (seq=2),
			// truncated via non-zero AnchorLSN inside Admit.
			eng := NewMemEngine()
			tbl, err := NewTable(TableOptions{
				Engine:               eng,
				Log:                  newControllableLog(0),
				Clock:                newFakeClock(1000),
				PartitionID:          partID,
				OwnershipEpoch:       epoch,
				UsePartitionEnvelope: true,
			})
			require.NoError(t, err)
			st := NewShardStaging(tbl, eng, tc.maxBudget)

			require.NoError(t, st.Add(10, rec1))
			require.NoError(t, st.Add(11, rec2))

			// Valid replacement after AnchorLSN=10 (remaining seq=1 -> next must be 2).
			ok, err := st.Admit([]shard.AdmitItem{
				{Kind: shard.AdmitShardTruncate, LSN: 0, AnchorLSN: 10},
				{Kind: shard.AdmitEngineRecord, LSN: 11, Payload: rec2},
			})
			require.NoError(t, err)
			require.True(t, ok)

			// Non-contiguous gap after AnchorLSN=10 (seq=99 instead of 2) MUST be rejected!
			ok, err = st.Admit([]shard.AdmitItem{
				{Kind: shard.AdmitShardTruncate, LSN: 0, AnchorLSN: 10},
				{Kind: shard.AdmitEngineRecord, LSN: 11, Payload: rec99},
			})
			require.False(t, ok)
			require.ErrorIs(t, err, partition.ErrNonContiguousSeq)

			// Duplicate seq=1 after AnchorLSN=10 MUST be rejected!
			ok, err = st.Admit([]shard.AdmitItem{
				{Kind: shard.AdmitShardTruncate, LSN: 0, AnchorLSN: 10},
				{Kind: shard.AdmitEngineRecord, LSN: 11, Payload: rec1},
			})
			require.False(t, ok)
			require.ErrorIs(t, err, partition.ErrNonContiguousSeq)

			// Truncate below all overlay records (AnchorLSN=5 -> appliedPartSeq=0 -> next must be 1).
			ok, err = st.Admit([]shard.AdmitItem{
				{Kind: shard.AdmitShardTruncate, LSN: 0, AnchorLSN: 5},
				{Kind: shard.AdmitEngineRecord, LSN: 6, Payload: rec1},
			})
			require.NoError(t, err)
			require.True(t, ok)

			ok, err = st.Admit([]shard.AdmitItem{
				{Kind: shard.AdmitShardTruncate, LSN: 0, AnchorLSN: 5},
				{Kind: shard.AdmitEngineRecord, LSN: 6, Payload: rec2},
			})
			require.False(t, ok)
			require.ErrorIs(t, err, partition.ErrNonContiguousSeq)

			// P1-2: intra-batch [Rec@10(seq=1), Rec@11(seq=2), Truncate(10), Rec@11(...)]
			// on empty overlay (must track inBatch even when budget < 0!).
			eng2 := NewMemEngine()
			tbl2, err := NewTable(TableOptions{
				Engine:               eng2,
				Log:                  newControllableLog(0),
				Clock:                newFakeClock(1000),
				PartitionID:          partID,
				OwnershipEpoch:       epoch,
				UsePartitionEnvelope: true,
			})
			require.NoError(t, err)
			st2 := NewShardStaging(tbl2, eng2, tc.maxBudget)

			ok, err = st2.Admit([]shard.AdmitItem{
				{Kind: shard.AdmitEngineRecord, LSN: 10, Payload: rec1},
				{Kind: shard.AdmitEngineRecord, LSN: 11, Payload: rec2},
				{Kind: shard.AdmitShardTruncate, LSN: 0, AnchorLSN: 10},
				{Kind: shard.AdmitEngineRecord, LSN: 11, Payload: rec2},
			})
			require.NoError(t, err)
			require.True(t, ok)

			ok, err = st2.Admit([]shard.AdmitItem{
				{Kind: shard.AdmitEngineRecord, LSN: 10, Payload: rec1},
				{Kind: shard.AdmitEngineRecord, LSN: 11, Payload: rec2},
				{Kind: shard.AdmitShardTruncate, LSN: 0, AnchorLSN: 10},
				{Kind: shard.AdmitEngineRecord, LSN: 11, Payload: rec99},
			})
			require.False(t, ok)
			require.ErrorIs(t, err, partition.ErrNonContiguousSeq)

			ok, err = st2.Admit([]shard.AdmitItem{
				{Kind: shard.AdmitEngineRecord, LSN: 10, Payload: rec1},
				{Kind: shard.AdmitEngineRecord, LSN: 11, Payload: rec2},
				{Kind: shard.AdmitShardTruncate, LSN: 0, AnchorLSN: 10},
				{Kind: shard.AdmitEngineRecord, LSN: 11, Payload: rec1},
			})
			require.False(t, ok)
			require.ErrorIs(t, err, partition.ErrNonContiguousSeq)
		})
	}
}

func TestTruncateLegacyTTLHintClampClearsAfterCommitAndSweep(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock(1000)
	eng := NewMemEngine()
	log := newControllableLog(10)
	tbl, err := NewTable(TableOptions{
		Engine: eng,
		Log:    log,
		Clock:  clk,
	})
	require.NoError(t, err)

	// Raise floor via SetLastLSN(10) (e.g. RecTermBarrier), stage TTL write at LSN 11.
	tbl.SetLastLSN(10)
	kTTL := valueKey(t, 1, "trunc-ttl")
	_, err = tbl.Set(ctx, kvstore.SetReq{Key: kTTL, Value: []byte("temp"), TTL: time.Second})
	require.NoError(t, err)
	require.Equal(t, uint64(11), log.lastLSN())
	require.True(t, tbl.HasSweepableData())

	// Truncate drops LSN 11; Commit(10) / Apply(10) advances AppliedLSN to 10 with 0 keys.
	// lastTTLPartSeq and lastTTLLSN must clamp to keepPartSeq (0) / keepLSN (0) so
	// a subsequent full Sweep clears HasSweepableData cleanly!
	tbl.Truncate(10)
	require.NoError(t, tbl.Commit(10))
	require.NoError(t, tbl.Apply(10))

	next, deleted, err := tbl.Sweep(ctx, nil, 64)
	require.NoError(t, err)
	require.Nil(t, next)
	require.Zero(t, deleted)
	require.False(t, tbl.HasSweepableData(), "sweep after truncating uncommitted TTL write above SetLastLSN floor must clear hint")
}

func TestMemEngineImportLogicalSnapshotValidationPreservesState(t *testing.T) {
	eng := NewMemEngine()
	kExisting := valueKey(t, 1, "existing")
	kNew := valueKey(t, 1, "new")
	lk := listKey(t, 1, "bad-list")

	require.NoError(t, eng.ApplyWithPartitionSeq([]Mutation{
		{Op: OpPut, Key: kExisting, Meta: kvstore.Meta{Version: 5, ValueLen: 4}, Value: []byte("stay")},
	}, 10, 5))
	_, err := eng.Flush()
	require.NoError(t, err)

	// Invalid partSeq == 0 with non-empty entries must fail without clearing existing state.
	err = eng.ImportLogicalSnapshot(0, []MemSnapshotEntry{
		{Key: kNew, Meta: kvstore.Meta{Version: 1, ValueLen: 1}, Value: []byte("x")},
	})
	require.ErrorIs(t, err, partition.ErrInvalidPartitionSeq)
	require.Equal(t, uint64(10), eng.AppliedLSN())
	require.Equal(t, partition.PartitionSeq(5), eng.AppliedPartitionSeq())
	meta, ok, err := eng.GetMeta(kExisting)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, uint64(5), meta.Version)

	// List entry containing an item with Seq == 0 must fail without clearing existing state.
	err = eng.ImportLogicalSnapshot(7, []MemSnapshotEntry{
		{
			Key:  lk,
			Meta: kvstore.Meta{Version: 7, Count: 1},
			Items: []MemSnapshotListItem{
				{Seq: 0, ID: "bad", Value: []byte("v")},
			},
		},
	})
	require.ErrorIs(t, err, kvstore.ErrInvalidArg)
	require.Equal(t, uint64(10), eng.AppliedLSN())
	require.Equal(t, partition.PartitionSeq(5), eng.AppliedPartitionSeq())
	_, ok, err = eng.GetMeta(kExisting)
	require.NoError(t, err)
	require.True(t, ok)
}

func TestLegacyAddReplicatedOverflowAndClassifyPartitionErrors(t *testing.T) {
	eng := NewMemEngine()
	tbl, err := NewTable(TableOptions{
		Engine: eng,
		Log:    newControllableLog(0),
		Clock:  newFakeClock(1000),
	})
	require.NoError(t, err)

	// Simulate legacy prevPartSeq == math.MaxUint64 while lsn=1 > lastLSN=0.
	tbl.lastPartSeq.Store(math.MaxUint64)
	k := valueKey(t, 1, "overflow")
	err = tbl.AddReplicated(1, encodePutPayload(k, 1, []byte("x")))
	require.ErrorIs(t, err, partition.ErrPartitionSeqOverflow)

	// Verify ClassifyError classifies all partition envelope/sequence integrity errors as ClassFatalStorage.
	for _, pe := range []error{
		partition.ErrInvalidEnvelope,
		partition.ErrWrongPartition,
		partition.ErrNonContiguousSeq,
		partition.ErrPartitionSeqOverflow,
	} {
		cls, ok := ClassifyError(pe)
		require.True(t, ok, "ClassifyError(%v) must match", pe)
		require.Equal(t, shard.ClassFatalStorage, cls, "ClassifyError(%v)", pe)
		require.Equal(t, shard.ClassFatalStorage, shard.Classify(pe), "shard.Classify(%v)", pe)
	}
}

// TestEnvelopeOwnershipEpochValidation verifies P2-11: when UsePartitionEnvelope
// is true, AddReplicated and ShardStaging.Admit reject envelopes carrying a
// stale OwnershipEpoch (< table.OwnershipEpoch()) with partition.ErrStaleOwnershipEpoch
// and fail closed when either envelope or table epoch is 0.
func TestEnvelopeOwnershipEpochValidation(t *testing.T) {
	const partID = partition.PartitionID(42)
	eng := NewMemEngine()
	tbl, err := NewTable(TableOptions{
		Engine:               eng,
		Log:                  newControllableLog(0),
		Clock:                newFakeClock(1000),
		PartitionID:          partID,
		OwnershipEpoch:       9,
		UsePartitionEnvelope: true,
	})
	require.NoError(t, err)
	staging := NewShardStaging(tbl, eng, DefaultOverlayBytes)

	k := valueKey(t, 1, "epoch-check")

	// Table at epoch 9 MUST reject an epoch-1 envelope in both Admit and AddReplicated.
	staleEnv, err := partition.EncodeEnvelope(partition.MutationEnvelope{
		PartitionID:    partID,
		OwnershipEpoch: 1,
		FirstSeq:       1,
		BatchCount:     1,
		Payload:        encodePutPayload(k, 1, []byte("stale")),
	})
	require.NoError(t, err)

	ok, err := staging.Admit([]shard.AdmitItem{{Kind: shard.AdmitEngineRecord, LSN: 1, Payload: staleEnv}})
	require.False(t, ok)
	require.ErrorIs(t, err, partition.ErrStaleOwnershipEpoch)

	// Also verify Admit's reset/truncate branch rejects stale epochs.
	ok, err = staging.Admit([]shard.AdmitItem{
		{Kind: shard.AdmitShardTruncate, AnchorLSN: 0},
		{Kind: shard.AdmitEngineRecord, LSN: 1, Payload: staleEnv},
	})
	require.False(t, ok)
	require.ErrorIs(t, err, partition.ErrStaleOwnershipEpoch)

	err = tbl.AddReplicated(1, staleEnv)
	require.ErrorIs(t, err, partition.ErrStaleOwnershipEpoch)
	require.Equal(t, partition.PartitionSeq(0), tbl.LastPartitionSeq())

	// Epoch == 9 (equal) and Epoch == 10 (newer) MUST be accepted.
	eqEnv, err := partition.EncodeEnvelope(partition.MutationEnvelope{
		PartitionID:    partID,
		OwnershipEpoch: 9,
		FirstSeq:       1,
		BatchCount:     1,
		Payload:        encodePutPayload(k, 1, []byte("v9")),
	})
	require.NoError(t, err)
	ok, err = staging.Admit([]shard.AdmitItem{{Kind: shard.AdmitEngineRecord, LSN: 1, Payload: eqEnv}})
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, tbl.AddReplicated(1, eqEnv))

	newerEnv, err := partition.EncodeEnvelope(partition.MutationEnvelope{
		PartitionID:    partID,
		OwnershipEpoch: 10,
		FirstSeq:       2,
		BatchCount:     1,
		Payload:        encodePutPayload(k, 2, []byte("v10")),
	})
	require.NoError(t, err)
	ok, err = staging.Admit([]shard.AdmitItem{{Kind: shard.AdmitEngineRecord, LSN: 2, Payload: newerEnv}})
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, tbl.AddReplicated(2, newerEnv))

	// Fail closed when table OwnershipEpoch is zeroed.
	tbl.SetOwnershipEpoch(0)
	nextEnv, err := partition.EncodeEnvelope(partition.MutationEnvelope{
		PartitionID:    partID,
		OwnershipEpoch: 10,
		FirstSeq:       3,
		BatchCount:     1,
		Payload:        encodePutPayload(k, 3, []byte("zero-tbl")),
	})
	require.NoError(t, err)
	ok, err = staging.Admit([]shard.AdmitItem{{Kind: shard.AdmitEngineRecord, LSN: 3, Payload: nextEnv}})
	require.False(t, ok)
	require.ErrorIs(t, err, partition.ErrStaleOwnershipEpoch)
	err = tbl.AddReplicated(3, nextEnv)
	require.ErrorIs(t, err, partition.ErrStaleOwnershipEpoch)

	// Raw envelope with OwnershipEpoch == 0 fails closed on decode.
	tbl.SetOwnershipEpoch(9)
	zeroEpochEnv := append([]byte(nil), nextEnv...)
	// Envelope header layout: [version:1][partID:8][epoch:8]... -> bytes 9..17 are epoch.
	for i := 9; i < 17; i++ {
		zeroEpochEnv[i] = 0
	}
	ok, err = staging.Admit([]shard.AdmitItem{{Kind: shard.AdmitEngineRecord, LSN: 3, Payload: zeroEpochEnv}})
	require.False(t, ok)
	require.ErrorIs(t, err, partition.ErrInvalidOwnershipEpoch)
	err = tbl.AddReplicated(3, zeroEpochEnv)
	require.ErrorIs(t, err, partition.ErrInvalidOwnershipEpoch)
}

// TestMemEngineExportLogicalSnapshotClosed verifies P2-15: ExportLogicalSnapshot
// returns ErrClosed when called on a closed MemEngine instead of (0, nil).
func TestMemEngineExportLogicalSnapshotClosed(t *testing.T) {
	eng := NewMemEngine()
	k := valueKey(t, 1, "closed-snap")
	require.NoError(t, eng.ApplyWithPartitionSeq([]Mutation{
		{Op: OpPut, Key: k, Meta: kvstore.Meta{Version: 1, ValueLen: 2}, Value: []byte("ok")},
	}, 1, 1))

	seq, entries, err := eng.ExportLogicalSnapshot()
	require.NoError(t, err)
	require.Equal(t, partition.PartitionSeq(1), seq)
	require.Len(t, entries, 1)

	require.NoError(t, eng.Close())

	seq, entries, err = eng.ExportLogicalSnapshot()
	require.ErrorIs(t, err, ErrClosed)
	require.Equal(t, partition.PartitionSeq(0), seq)
	require.Nil(t, entries)
}
