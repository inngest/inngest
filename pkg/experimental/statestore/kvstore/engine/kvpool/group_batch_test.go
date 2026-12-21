package kvpool

import (
	"context"
	"fmt"
	"testing"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/stretchr/testify/require"
)

func openTestGroupEngines(t *testing.T, usePebble bool, groupID uint32, partIDs ...partition.PartitionID) (engines []*Engine, readGroupLSN func() uint64) {
	t.Helper()
	ctx := context.Background()
	engines = make([]*Engine, len(partIDs))
	if usePebble {
		pool, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:                fmt.Sprintf("/kvpool-gb-%d", groupID),
			FS:                 vfs.NewMem(),
			Class:              pebblepool.ClassKV,
			NumDBs:             1,
			MemTableBytes:      1 << 20,
			DisableAutoReclaim: true,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = pool.Close() })
		db := pool.DBForGroup(groupID)
		for i, pid := range partIDs {
			h, err := db.CreatePartition(ctx, groupID, pid, 1)
			require.NoError(t, err)
			eng, err := New(h)
			require.NoError(t, err)
			t.Cleanup(func() { _ = eng.Close() })
			engines[i] = eng
		}
		readGroupLSN = func() uint64 {
			gm, ok, err := db.ReadGroupMeta(groupID)
			require.NoError(t, err)
			if !ok {
				return 0
			}
			return gm.AppliedGroupLSN
		}
		return engines, readGroupLSN
	}

	mp, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = mp.Close() })
	db := mp.DBForGroup(groupID)
	for i, pid := range partIDs {
		h, err := db.CreatePartition(ctx, groupID, pid, 1)
		require.NoError(t, err)
		eng, err := NewMem(h)
		require.NoError(t, err)
		t.Cleanup(func() { _ = eng.Close() })
		engines[i] = eng
	}
	readGroupLSN = func() uint64 {
		gm, ok, err := db.ReadGroupMeta(groupID)
		require.NoError(t, err)
		if !ok {
			return 0
		}
		return gm.AppliedGroupLSN
	}
	return engines, readGroupLSN
}

func TestApplyGroupBatch_AtomicAndWatermarks(t *testing.T) {
	for _, usePebble := range []bool{false, true} {
		name := "mem"
		if usePebble {
			name = "pebble"
		}
		t.Run(name, func(t *testing.T) {
			const groupID uint32 = 42
			engs, readGroupLSN := openTestGroupEngines(t, usePebble, groupID, 1, 2, 3, 4)

			// Apply in unsorted PartitionID order (4, 2, 1, 3) with both value and list mutations.
			order := []int{3, 1, 0, 2}
			items := make([]GroupBatchItem, len(order))
			for i, idx := range order {
				k := valueKey(t, byte(idx+1), "ns", fmt.Sprintf("v-%d", idx))
				val := []byte(fmt.Sprintf("payload-%d", idx))
				muts := []kvengine.Mutation{
					{
						Op:    kvengine.OpPut,
						Key:   k,
						Meta:  kvstore.Meta{Version: 1, ValueLen: uint32(len(val))},
						Value: val,
					},
				}
				if idx == 2 {
					lk := listKey(t, 3, "ns", "mylist")
					muts = append(muts,
						kvengine.Mutation{
							Op:   kvengine.OpSetMeta,
							Key:  lk,
							Meta: kvstore.Meta{Version: 1, Count: 1},
						},
						kvengine.Mutation{
							Op:        kvengine.OpPutListItem,
							Key:       lk,
							ItemSeq:   1,
							ItemIDLen: 2,
							ItemID:    [kvstore.MaxItemIDLen]byte{'i', '1'},
							Value:     []byte("item-one"),
						},
					)
				}
				items[i] = GroupBatchItem{
					Engine:   engs[idx],
					Muts:     muts,
					GroupLSN: uint64(10 + idx),
					PartSeq:  partition.PartitionSeq(1 + idx),
				}
			}

			require.NoError(t, ApplyGroupBatch(groupID, 15, items))
			require.Equal(t, uint64(15), readGroupLSN())

			for i, eng := range engs {
				require.Equal(t, uint64(10+i), eng.AppliedLSN())
				require.Equal(t, partition.PartitionSeq(1+i), eng.AppliedPartitionSeq())
				k := valueKey(t, byte(i+1), "ns", fmt.Sprintf("v-%d", i))
				m, pinned, ok, err := eng.Get(k)
				require.NoError(t, err)
				require.True(t, ok)
				require.Equal(t, uint64(1), m.Version)
				require.Equal(t, []byte(fmt.Sprintf("payload-%d", i)), pinned.Bytes)
				pinned.Release()
			}

			// Verify list item on partition 3.
			lk := listKey(t, 3, "ns", "mylist")
			seq, vlen, ok, err := engs[2].GetListItemSeq(lk, "i1")
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, uint64(1), seq)
			require.Equal(t, uint32(len("item-one")), vlen)

			// Single-item ApplyGroupBatch with groupAppliedLSN > item.GroupLSN updates
			// partition meta to item.GroupLSN and GroupMeta to groupAppliedLSN.
			k0 := valueKey(t, 1, "ns", "v-0-next")
			require.NoError(t, ApplyGroupBatch(groupID, 25, []GroupBatchItem{
				{
					Engine: engs[0],
					Muts: []kvengine.Mutation{
						{
							Op:    kvengine.OpPut,
							Key:   k0,
							Meta:  kvstore.Meta{Version: 2, ValueLen: 4},
							Value: []byte("next"),
						},
					},
					GroupLSN: 20,
					PartSeq:  2,
				},
			}))
			require.Equal(t, uint64(20), engs[0].AppliedLSN())
			require.Equal(t, partition.PartitionSeq(2), engs[0].AppliedPartitionSeq())
			require.Equal(t, uint64(25), readGroupLSN())
		})
	}
}

func TestApplyGroupBatch_ErrorAtomicity(t *testing.T) {
	for _, usePebble := range []bool{false, true} {
		name := "mem"
		if usePebble {
			name = "pebble"
		}
		t.Run(name, func(t *testing.T) {
			const groupID uint32 = 43
			engs, readGroupLSN := openTestGroupEngines(t, usePebble, groupID, 1, 2, 3)

			// Seed initial applied state.
			k1 := valueKey(t, 1, "ns", "k1")
			k2 := valueKey(t, 2, "ns", "k2")
			require.NoError(t, ApplyGroupBatch(groupID, 10, []GroupBatchItem{
				{
					Engine: engs[0],
					Muts: []kvengine.Mutation{
						{Op: kvengine.OpPut, Key: k1, Meta: kvstore.Meta{Version: 1, ValueLen: 2}, Value: []byte("v1")},
					},
					GroupLSN: 9,
					PartSeq:  5,
				},
				{
					Engine: engs[1],
					Muts: []kvengine.Mutation{
						{Op: kvengine.OpPut, Key: k2, Meta: kvstore.Meta{Version: 1, ValueLen: 2}, Value: []byte("v2")},
					},
					GroupLSN: 10,
					PartSeq:  5,
				},
			}))

			assertUnchanged := func(expectedEng2LSN uint64) {
				t.Helper()
				require.Equal(t, uint64(9), engs[0].AppliedLSN())
				require.Equal(t, partition.PartitionSeq(5), engs[0].AppliedPartitionSeq())
				require.Equal(t, uint64(10), engs[1].AppliedLSN())
				require.Equal(t, partition.PartitionSeq(5), engs[1].AppliedPartitionSeq())
				require.Equal(t, expectedEng2LSN, engs[2].AppliedLSN())
				require.Equal(t, partition.PartitionSeq(0), engs[2].AppliedPartitionSeq())
				_, pinned, ok, err := engs[0].Get(k1)
				require.NoError(t, err)
				require.True(t, ok)
				require.Equal(t, []byte("v1"), pinned.Bytes)
				pinned.Release()
			}

			// Duplicate partition rejected.
			err := ApplyGroupBatch(groupID, 12, []GroupBatchItem{
				{Engine: engs[0], GroupLSN: 11, PartSeq: 6},
				{Engine: engs[0], GroupLSN: 12, PartSeq: 7},
			})
			require.ErrorIs(t, err, pebblepool.ErrInvalidGroupBatch)
			assertUnchanged(0)

			// Non-monotonic GroupLSN on engs[1] rejects entire batch.
			err = ApplyGroupBatch(groupID, 15, []GroupBatchItem{
				{
					Engine: engs[0],
					Muts: []kvengine.Mutation{
						{Op: kvengine.OpPut, Key: k1, Meta: kvstore.Meta{Version: 2, ValueLen: 3}, Value: []byte("bad")},
					},
					GroupLSN: 14,
					PartSeq:  6,
				},
				{
					Engine: engs[1],
					Muts: []kvengine.Mutation{
						{Op: kvengine.OpPut, Key: k2, Meta: kvstore.Meta{Version: 2, ValueLen: 3}, Value: []byte("bad")},
					},
					GroupLSN: 10, // == curLSN -> error
					PartSeq:  6,
				},
			})
			require.Error(t, err)
			require.Equal(t, uint64(10), readGroupLSN())
			assertUnchanged(0)

			// Non-monotonic PartitionSeq on engs[1] rejects entire batch.
			err = ApplyGroupBatch(groupID, 15, []GroupBatchItem{
				{
					Engine: engs[0],
					Muts: []kvengine.Mutation{
						{Op: kvengine.OpPut, Key: k1, Meta: kvstore.Meta{Version: 2, ValueLen: 3}, Value: []byte("bad")},
					},
					GroupLSN: 14,
					PartSeq:  6,
				},
				{
					Engine: engs[1],
					Muts: []kvengine.Mutation{
						{Op: kvengine.OpPut, Key: k2, Meta: kvstore.Meta{Version: 2, ValueLen: 3}, Value: []byte("bad")},
					},
					GroupLSN: 15,
					PartSeq:  5, // == curPartSeq with len(Muts)>0 -> ErrNonMonotonicSeq
				},
			})
			require.ErrorIs(t, err, partition.ErrNonMonotonicSeq)
			require.Equal(t, uint64(10), readGroupLSN())
			assertUnchanged(0)

			// Freeze engs[2] -> ErrPartitionFrozen rejects entire batch leaving engs[0] untouched.
			require.NoError(t, engs[2].ApplyControlMeta(pebblepool.PartitionMeta{
				State:       pebblepool.StateFrozen,
				FrozenEpoch: 1,
				FrozenAtSeq: 0,
			}, 11))
			err = ApplyGroupBatch(groupID, 20, []GroupBatchItem{
				{
					Engine: engs[0],
					Muts: []kvengine.Mutation{
						{Op: kvengine.OpPut, Key: k1, Meta: kvstore.Meta{Version: 2, ValueLen: 3}, Value: []byte("bad")},
					},
					GroupLSN: 19,
					PartSeq:  6,
				},
				{
					Engine: engs[2],
					Muts: []kvengine.Mutation{
						{Op: kvengine.OpPut, Key: valueKey(t, 3, "ns", "k3"), Meta: kvstore.Meta{Version: 1, ValueLen: 2}, Value: []byte("v3")},
					},
					GroupLSN: 20,
					PartSeq:  1,
				},
			})
			require.ErrorIs(t, err, pebblepool.ErrPartitionFrozen)
			require.Equal(t, uint64(11), readGroupLSN())
			assertUnchanged(11)
		})
	}
}
