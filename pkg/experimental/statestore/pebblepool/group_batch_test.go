package pebblepool

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/stretchr/testify/require"
)

func TestApplyGroupOps_AtomicAndGroupMeta(t *testing.T) {
	t.Run("pebble", func(t *testing.T) {
		ctx := context.Background()
		pool, _ := openTestPool(t, ClassKV, 1, nil, "/group-ops-atomic")
		db := pool.DBForGroup(7)

		const groupID uint32 = 7
		handles := make([]*PartitionHandle, 4)
		for i := range handles {
			h, err := db.CreatePartition(ctx, groupID, partition.PartitionID(i+1), 1)
			require.NoError(t, err)
			defer func() { _ = h.Close() }()
			handles[i] = h
		}

		// Empty ops with groupAppliedLSN > 0 updates GroupMeta monotonically.
		require.NoError(t, db.ApplyGroupOps(groupID, 5, nil))
		gm, ok, err := db.ReadGroupMeta(groupID)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, uint64(5), gm.AppliedGroupLSN)

		// Empty ops with lower groupAppliedLSN never regresses GroupMeta.
		require.NoError(t, db.ApplyGroupOps(groupID, 3, nil))
		gm, ok, err = db.ReadGroupMeta(groupID)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, uint64(5), gm.AppliedGroupLSN)

		// Single op fast path.
		require.NoError(t, db.ApplyGroupOps(groupID, 10, []GroupPartitionApply{
			{
				Handle: handles[0],
				Meta: PartitionMeta{
					AppliedGroupLSN:     9,
					AppliedPartitionSeq: 1,
				},
				Fn: func(w *PartitionWriter) error {
					return w.Set([]byte("k0"), []byte("v0"))
				},
			},
		}))
		v, found, err := handles[0].Get([]byte("k0"))
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, []byte("v0"), v)
		require.Equal(t, uint64(9), handles[0].Meta().AppliedGroupLSN)
		require.Equal(t, uint64(1), handles[0].Meta().AppliedPartitionSeq)
		gm, ok, err = db.ReadGroupMeta(groupID)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, uint64(10), gm.AppliedGroupLSN)

		// Multi-partition ops in unsorted handle order (4, 2, 3, 1).
		order := []int{3, 1, 2, 0}
		ops := make([]GroupPartitionApply, len(order))
		for i, hi := range order {
			partIdx := hi
			lsn := uint64(20 + partIdx)
			seq := uint64(2 + partIdx)
			ops[i] = GroupPartitionApply{
				Handle: handles[partIdx],
				Meta: PartitionMeta{
					AppliedGroupLSN:     lsn,
					AppliedPartitionSeq: seq,
				},
				Fn: func(w *PartitionWriter) error {
					return w.Set([]byte(fmt.Sprintf("key-%d", partIdx)), []byte(fmt.Sprintf("val-%d", partIdx)))
				},
			}
		}
		require.NoError(t, db.ApplyGroupOps(groupID, 25, ops))

		for i, h := range handles {
			got, found, err := h.Get([]byte(fmt.Sprintf("key-%d", i)))
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, []byte(fmt.Sprintf("val-%d", i)), got)

			m := h.Meta()
			require.Equal(t, uint64(20+i), m.AppliedGroupLSN)
			require.Equal(t, uint64(2+i), m.AppliedPartitionSeq)

			persisted, ok, err := db.ReadPartitionMeta(groupID, h.PartitionID())
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, m, persisted)
		}
		gm, ok, err = db.ReadGroupMeta(groupID)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, uint64(25), gm.AppliedGroupLSN)

		// Concurrent overlapping ApplyGroupOps in opposite handle orderings must be deadlock-free.
		var wg sync.WaitGroup
		for dir := 0; dir < 2; dir++ {
			wg.Add(1)
			go func(reverse bool) {
				defer wg.Done()
				for iter := 0; iter < 50; iter++ {
					hA, hB := handles[0], handles[3]
					if reverse {
						hA, hB = handles[3], handles[0]
					}
					key := []byte(fmt.Sprintf("conc-%v-%d", reverse, iter))
					err := db.ApplyGroupOps(groupID, uint64(100+iter), []GroupPartitionApply{
						{
							Handle: hA,
							Meta:   PartitionMeta{},
							Fn: func(w *PartitionWriter) error {
								return w.Set(key, []byte("a"))
							},
						},
						{
							Handle: hB,
							Meta:   PartitionMeta{},
							Fn: func(w *PartitionWriter) error {
								return w.Set(key, []byte("b"))
							},
						},
					})
					require.NoError(t, err)
				}
			}(dir == 1)
		}
		wg.Wait()
	})

	t.Run("mem", func(t *testing.T) {
		ctx := context.Background()
		mp, err := NewMemPool(ClassKV, 1, 0, nil)
		require.NoError(t, err)
		defer func() { _ = mp.Close() }()
		db := mp.DBForGroup(7)

		const groupID uint32 = 7
		handles := make([]*MemPartitionHandle, 4)
		for i := range handles {
			h, err := db.CreatePartition(ctx, groupID, partition.PartitionID(i+1), 1)
			require.NoError(t, err)
			defer func() { _ = h.Close() }()
			handles[i] = h
		}

		require.NoError(t, db.ApplyGroupOps(groupID, 5, nil))
		gm, ok, err := db.ReadGroupMeta(groupID)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, uint64(5), gm.AppliedGroupLSN)

		require.NoError(t, db.ApplyGroupOps(groupID, 3, nil))
		gm, ok, err = db.ReadGroupMeta(groupID)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, uint64(5), gm.AppliedGroupLSN)

		order := []int{3, 1, 2, 0}
		ops := make([]MemGroupPartitionApply, len(order))
		for i, hi := range order {
			partIdx := hi
			ops[i] = MemGroupPartitionApply{
				Handle: handles[partIdx],
				Meta: PartitionMeta{
					AppliedGroupLSN:     uint64(20 + partIdx),
					AppliedPartitionSeq: uint64(2 + partIdx),
				},
				Fn: func(w *MemPartitionWriter) error {
					return w.Set([]byte(fmt.Sprintf("key-%d", partIdx)), []byte(fmt.Sprintf("val-%d", partIdx)))
				},
			}
		}
		require.NoError(t, db.ApplyGroupOps(groupID, 25, ops))

		for i, h := range handles {
			got, found, err := h.Get([]byte(fmt.Sprintf("key-%d", i)))
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, []byte(fmt.Sprintf("val-%d", i)), got)

			m := h.Meta()
			require.Equal(t, uint64(20+i), m.AppliedGroupLSN)
			require.Equal(t, uint64(2+i), m.AppliedPartitionSeq)
		}
		gm, ok, err = db.ReadGroupMeta(groupID)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, uint64(25), gm.AppliedGroupLSN)
	})
}

func TestApplyGroupOps_ErrorAtomicityAndValidation(t *testing.T) {
	t.Run("pebble", func(t *testing.T) {
		ctx := context.Background()
		pool, _ := openTestPool(t, ClassKV, 1, nil, "/group-ops-errors")
		db := pool.DBForGroup(11)

		const groupID uint32 = 11
		h1, err := db.CreatePartition(ctx, groupID, 1, 2)
		require.NoError(t, err)
		defer func() { _ = h1.Close() }()
		h2, err := db.CreatePartition(ctx, groupID, 2, 2)
		require.NoError(t, err)
		defer func() { _ = h2.Close() }()
		h3, err := db.CreatePartition(ctx, groupID, 3, 2)
		require.NoError(t, err)
		defer func() { _ = h3.Close() }()

		// Seed initial state.
		require.NoError(t, db.ApplyGroupOps(groupID, 10, []GroupPartitionApply{
			{
				Handle: h1,
				Meta:   PartitionMeta{AppliedGroupLSN: 9, AppliedPartitionSeq: 1},
				Fn:     func(w *PartitionWriter) error { return w.Set([]byte("a"), []byte("init1")) },
			},
			{
				Handle: h2,
				Meta:   PartitionMeta{AppliedGroupLSN: 10, AppliedPartitionSeq: 1},
				Fn:     func(w *PartitionWriter) error { return w.Set([]byte("b"), []byte("init2")) },
			},
		}))

		// Duplicate partID rejected.
		err = db.ApplyGroupOps(groupID, 11, []GroupPartitionApply{
			{Handle: h1, Meta: PartitionMeta{AppliedGroupLSN: 11, AppliedPartitionSeq: 2}},
			{Handle: h1, Meta: PartitionMeta{AppliedGroupLSN: 11, AppliedPartitionSeq: 2}},
		})
		require.ErrorIs(t, err, ErrInvalidGroupBatch)

		// Wrong groupID rejected.
		err = db.ApplyGroupOps(groupID+1, 11, []GroupPartitionApply{
			{Handle: h1},
			{Handle: h2},
		})
		require.ErrorIs(t, err, ErrInvalidGroupBatch)

		// Callback error on 2nd handle aborts the ENTIRE batch leaving h1 untouched.
		boom := errors.New("injected callback error")
		err = db.ApplyGroupOps(groupID, 15, []GroupPartitionApply{
			{
				Handle: h1,
				Meta:   PartitionMeta{AppliedGroupLSN: 14, AppliedPartitionSeq: 2},
				Fn:     func(w *PartitionWriter) error { return w.Set([]byte("a"), []byte("aborted")) },
			},
			{
				Handle: h2,
				Meta:   PartitionMeta{AppliedGroupLSN: 15, AppliedPartitionSeq: 2},
				Fn:     func(w *PartitionWriter) error { return boom },
			},
		})
		require.ErrorIs(t, err, boom)
		v1, ok, err := h1.Get([]byte("a"))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, []byte("init1"), v1)
		require.Equal(t, uint64(9), h1.Meta().AppliedGroupLSN)
		require.Equal(t, uint64(1), h1.Meta().AppliedPartitionSeq)
		gm, ok, err := db.ReadGroupMeta(groupID)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, uint64(10), gm.AppliedGroupLSN)

		// Stale epoch on h2 aborts the ENTIRE batch leaving h1 untouched.
		err = db.ApplyGroupOps(groupID, 16, []GroupPartitionApply{
			{
				Handle: h1,
				Meta:   PartitionMeta{OwnershipEpoch: 2, AppliedGroupLSN: 16, AppliedPartitionSeq: 2},
				Fn:     func(w *PartitionWriter) error { return w.Set([]byte("a"), []byte("stale-epoch")) },
			},
			{
				Handle: h2,
				Meta:   PartitionMeta{OwnershipEpoch: 1, AppliedGroupLSN: 16, AppliedPartitionSeq: 2},
				Fn:     func(w *PartitionWriter) error { return w.Set([]byte("b"), []byte("stale-epoch")) },
			},
		})
		require.ErrorIs(t, err, ErrStaleEpoch)
		v1, ok, err = h1.Get([]byte("a"))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, []byte("init1"), v1)
		require.Equal(t, uint64(9), h1.Meta().AppliedGroupLSN)

		// Freeze h2 -> ErrPartitionFrozen aborts ENTIRE batch leaving h1 untouched.
		require.NoError(t, h2.ApplyControlMeta(PartitionMeta{
			State:       StateFrozen,
			FrozenEpoch: 2,
			FrozenAtSeq: 1,
		}, 11))
		err = db.ApplyGroupOps(groupID, 20, []GroupPartitionApply{
			{
				Handle: h1,
				Meta:   PartitionMeta{AppliedGroupLSN: 19, AppliedPartitionSeq: 2},
				Fn:     func(w *PartitionWriter) error { return w.Set([]byte("a"), []byte("frozen-sibling")) },
			},
			{
				Handle: h2,
				Meta:   PartitionMeta{AppliedGroupLSN: 20, AppliedPartitionSeq: 2},
				Fn:     func(w *PartitionWriter) error { return w.Set([]byte("b"), []byte("frozen-target")) },
			},
		})
		require.ErrorIs(t, err, ErrPartitionFrozen)
		v1, ok, err = h1.Get([]byte("a"))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, []byte("init1"), v1)
		require.Equal(t, uint64(9), h1.Meta().AppliedGroupLSN)
		gm, ok, err = db.ReadGroupMeta(groupID)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, uint64(11), gm.AppliedGroupLSN)

		// Hide h3 -> ErrPartitionDeleted aborts ENTIRE batch leaving h1 untouched.
		require.NoError(t, h3.HideAndScheduleReclaim(ctx))
		err = db.ApplyGroupOps(groupID, 25, []GroupPartitionApply{
			{
				Handle: h1,
				Meta:   PartitionMeta{AppliedGroupLSN: 24, AppliedPartitionSeq: 2},
				Fn:     func(w *PartitionWriter) error { return w.Set([]byte("a"), []byte("deleted-sibling")) },
			},
			{
				Handle: h3,
				Meta:   PartitionMeta{AppliedGroupLSN: 25, AppliedPartitionSeq: 2},
				Fn:     func(w *PartitionWriter) error { return w.Set([]byte("c"), []byte("deleted-target")) },
			},
		})
		require.ErrorIs(t, err, ErrPartitionDeleted)
		v1, ok, err = h1.Get([]byte("a"))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, []byte("init1"), v1)
	})

	t.Run("mem", func(t *testing.T) {
		ctx := context.Background()
		mp, err := NewMemPool(ClassKV, 1, 0, nil)
		require.NoError(t, err)
		defer func() { _ = mp.Close() }()
		db := mp.DBForGroup(11)

		const groupID uint32 = 11
		h1, err := db.CreatePartition(ctx, groupID, 1, 2)
		require.NoError(t, err)
		defer func() { _ = h1.Close() }()
		h2, err := db.CreatePartition(ctx, groupID, 2, 2)
		require.NoError(t, err)
		defer func() { _ = h2.Close() }()
		h3, err := db.CreatePartition(ctx, groupID, 3, 2)
		require.NoError(t, err)
		defer func() { _ = h3.Close() }()

		require.NoError(t, db.ApplyGroupOps(groupID, 10, []MemGroupPartitionApply{
			{
				Handle: h1,
				Meta:   PartitionMeta{AppliedGroupLSN: 9, AppliedPartitionSeq: 1},
				Fn:     func(w *MemPartitionWriter) error { return w.Set([]byte("a"), []byte("init1")) },
			},
			{
				Handle: h2,
				Meta:   PartitionMeta{AppliedGroupLSN: 10, AppliedPartitionSeq: 1},
				Fn:     func(w *MemPartitionWriter) error { return w.Set([]byte("b"), []byte("init2")) },
			},
		}))

		// Duplicate partID rejected.
		err = db.ApplyGroupOps(groupID, 11, []MemGroupPartitionApply{
			{Handle: h1},
			{Handle: h1},
		})
		require.ErrorIs(t, err, ErrInvalidGroupBatch)

		// Callback error aborts atomically.
		boom := errors.New("mem callback boom")
		err = db.ApplyGroupOps(groupID, 15, []MemGroupPartitionApply{
			{
				Handle: h1,
				Meta:   PartitionMeta{AppliedGroupLSN: 14, AppliedPartitionSeq: 2},
				Fn:     func(w *MemPartitionWriter) error { return w.Set([]byte("a"), []byte("aborted")) },
			},
			{
				Handle: h2,
				Meta:   PartitionMeta{AppliedGroupLSN: 15, AppliedPartitionSeq: 2},
				Fn:     func(w *MemPartitionWriter) error { return boom },
			},
		})
		require.ErrorIs(t, err, boom)
		v1, ok, err := h1.Get([]byte("a"))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, []byte("init1"), v1)
		require.Equal(t, uint64(9), h1.Meta().AppliedGroupLSN)

		// Frozen h2 aborts atomically.
		require.NoError(t, h2.ApplyControlMeta(PartitionMeta{
			State:       StateFrozen,
			FrozenEpoch: 2,
			FrozenAtSeq: 1,
		}, 11))
		err = db.ApplyGroupOps(groupID, 20, []MemGroupPartitionApply{
			{
				Handle: h1,
				Meta:   PartitionMeta{AppliedGroupLSN: 19, AppliedPartitionSeq: 2},
				Fn:     func(w *MemPartitionWriter) error { return w.Set([]byte("a"), []byte("frozen-sibling")) },
			},
			{
				Handle: h2,
				Meta:   PartitionMeta{AppliedGroupLSN: 20, AppliedPartitionSeq: 2},
				Fn:     func(w *MemPartitionWriter) error { return w.Set([]byte("b"), []byte("frozen-target")) },
			},
		})
		require.ErrorIs(t, err, ErrPartitionFrozen)
		v1, ok, err = h1.Get([]byte("a"))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, []byte("init1"), v1)

		// Deleted h3 aborts atomically.
		require.NoError(t, h3.HideAndScheduleReclaim(ctx))
		err = db.ApplyGroupOps(groupID, 25, []MemGroupPartitionApply{
			{
				Handle: h1,
				Meta:   PartitionMeta{AppliedGroupLSN: 24, AppliedPartitionSeq: 2},
				Fn:     func(w *MemPartitionWriter) error { return w.Set([]byte("a"), []byte("del-sibling")) },
			},
			{
				Handle: h3,
				Meta:   PartitionMeta{AppliedGroupLSN: 25, AppliedPartitionSeq: 2},
				Fn:     func(w *MemPartitionWriter) error { return w.Set([]byte("c"), []byte("del-target")) },
			},
		})
		require.ErrorIs(t, err, ErrPartitionDeleted)
		v1, ok, err = h1.Get([]byte("a"))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, []byte("init1"), v1)
	})
}
