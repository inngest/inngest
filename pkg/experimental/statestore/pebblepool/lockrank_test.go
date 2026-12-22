package pebblepool

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/objstorage/objstorageprovider"
	"github.com/cockroachdb/pebble/v2/sstable"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/stretchr/testify/require"
)

func mustPanicLockOrder(t *testing.T, fn func(), wantSubstrs ...string) {
	t.Helper()
	var got any
	func() {
		defer func() { got = recover() }()
		fn()
	}()
	require.NotNil(t, got, "expected panic")
	msg := fmt.Sprint(got)
	for _, s := range wantSubstrs {
		require.Contains(t, msg, s)
	}
}

func TestPebblePoolLockRankOrderAndInversions(t *testing.T) {
	var (
		kvCommit   lockrank.Mutex[lockrank.KVCommit]
		qCommit    lockrank.Mutex[lockrank.QueueCommit]
		csWrite    lockrank.Mutex[lockrank.ColdStoreWrite]
		ppClose    lockrank.Mutex[lockrank.PebblePoolClose]
		ppImport   lockrank.Mutex[lockrank.PebblePoolImport]
		ppReclaim  lockrank.Mutex[lockrank.PebblePoolReclaim]
		ppApply    lockrank.Mutex[lockrank.PebblePoolApply]
		ppInc      lockrank.RWMutex[lockrank.PebblePoolInc]
		ppGroupLSN lockrank.Mutex[lockrank.PebblePoolGroupLSN]
		ppState    lockrank.RWMutex[lockrank.PebblePoolState]
		ppMem      lockrank.RWMutex[lockrank.PebblePoolMem]
		ppFlush    lockrank.Mutex[lockrank.PebblePoolFlush]
		ppBGJob    lockrank.Mutex[lockrank.PebblePoolBGJob]
		csMeta     lockrank.Mutex[lockrank.ColdStoreMeta]
		clReadPool lockrank.Mutex[lockrank.ColdLogReadPool]
		rtAppState lockrank.Mutex[lockrank.RuntimeApplyState]
	)

	// Valid full lock chain from callers through pebblepool into ColdStoreMeta,
	// ColdLogReadPool, and RuntimeApplyState.
	kvCommit.Lock()
	qCommit.Lock()
	csWrite.Lock()
	ppClose.Lock()
	ppImport.Lock()
	ppReclaim.Lock()
	ppApply.Lock()
	ppInc.RLock()
	ppGroupLSN.Lock()
	ppState.RLock()
	ppMem.RLock()
	ppFlush.Lock()
	ppBGJob.Lock()
	csMeta.Lock()
	clReadPool.Lock()
	rtAppState.Lock()

	rtAppState.Unlock()
	clReadPool.Unlock()
	csMeta.Unlock()
	ppBGJob.Unlock()
	ppFlush.Unlock()
	ppMem.RUnlock()
	ppState.RUnlock()
	ppGroupLSN.Unlock()
	ppInc.RUnlock()
	ppApply.Unlock()
	ppReclaim.Unlock()
	ppImport.Unlock()
	ppClose.Unlock()
	csWrite.Unlock()
	qCommit.Unlock()
	kvCommit.Unlock()

	if !lockrank.Enabled {
		return
	}

	t.Run("ApplyAfterIncPanics", func(t *testing.T) {
		var apply lockrank.Mutex[lockrank.PebblePoolApply]
		var inc lockrank.RWMutex[lockrank.PebblePoolInc]
		inc.RLock()
		defer inc.RUnlock()
		mustPanicLockOrder(t, apply.Lock, "lock order", "PebblePoolApply", "PebblePoolInc")
	})

	t.Run("IncAfterGroupLSNPanics", func(t *testing.T) {
		var inc lockrank.RWMutex[lockrank.PebblePoolInc]
		var glsn lockrank.Mutex[lockrank.PebblePoolGroupLSN]
		glsn.Lock()
		defer glsn.Unlock()
		mustPanicLockOrder(t, inc.RLock, "lock order", "PebblePoolInc", "PebblePoolGroupLSN")
	})

	t.Run("GroupLSNAfterStatePanics", func(t *testing.T) {
		var glsn lockrank.Mutex[lockrank.PebblePoolGroupLSN]
		var st lockrank.RWMutex[lockrank.PebblePoolState]
		st.RLock()
		defer st.RUnlock()
		mustPanicLockOrder(t, glsn.Lock, "lock order", "PebblePoolGroupLSN", "PebblePoolState")
	})

	t.Run("StateAfterMemPanics", func(t *testing.T) {
		var st lockrank.RWMutex[lockrank.PebblePoolState]
		var mem lockrank.RWMutex[lockrank.PebblePoolMem]
		mem.Lock()
		defer mem.Unlock()
		mustPanicLockOrder(t, st.RLock, "lock order", "PebblePoolState", "PebblePoolMem")
	})

	t.Run("IncAfterFlushPanics", func(t *testing.T) {
		var inc lockrank.RWMutex[lockrank.PebblePoolInc]
		var flush lockrank.Mutex[lockrank.PebblePoolFlush]
		flush.Lock()
		defer flush.Unlock()
		mustPanicLockOrder(t, inc.Lock, "lock order", "PebblePoolInc", "PebblePoolFlush")
	})

	t.Run("ReclaimAfterIncPanics", func(t *testing.T) {
		var reclaim lockrank.Mutex[lockrank.PebblePoolReclaim]
		var inc lockrank.RWMutex[lockrank.PebblePoolInc]
		inc.RLock()
		defer inc.RUnlock()
		mustPanicLockOrder(t, reclaim.Lock, "lock order", "PebblePoolReclaim", "PebblePoolInc")
	})

	t.Run("ImportAfterIncPanics", func(t *testing.T) {
		var imp lockrank.Mutex[lockrank.PebblePoolImport]
		var inc lockrank.RWMutex[lockrank.PebblePoolInc]
		inc.RLock()
		defer inc.RUnlock()
		mustPanicLockOrder(t, imp.Lock, "lock order", "PebblePoolImport", "PebblePoolInc")
	})

	t.Run("ColdStoreWriteAfterApplyPanics", func(t *testing.T) {
		var write lockrank.Mutex[lockrank.ColdStoreWrite]
		var apply lockrank.Mutex[lockrank.PebblePoolApply]
		apply.Lock()
		defer apply.Unlock()
		mustPanicLockOrder(t, write.Lock, "lock order", "ColdStoreWrite", "PebblePoolApply")
	})

	t.Run("StateAfterColdStoreMetaPanics", func(t *testing.T) {
		var st lockrank.RWMutex[lockrank.PebblePoolState]
		var meta lockrank.Mutex[lockrank.ColdStoreMeta]
		meta.Lock()
		defer meta.Unlock()
		mustPanicLockOrder(t, st.RLock, "lock order", "PebblePoolState", "ColdStoreMeta")
	})

	t.Run("ApplyAfterColdStoreMetaPanics", func(t *testing.T) {
		var apply lockrank.Mutex[lockrank.PebblePoolApply]
		var meta lockrank.Mutex[lockrank.ColdStoreMeta]
		meta.Lock()
		defer meta.Unlock()
		mustPanicLockOrder(t, apply.Lock, "lock order", "PebblePoolApply", "ColdStoreMeta")
	})

	t.Run("ApplyMutexOrderedViolationPanics", func(t *testing.T) {
		var a, b applyMutex
		a.Lock()
		defer a.Unlock()
		mustPanicLockOrder(t, func() {
			b.lockOrdered(partition.PartitionID(5), partition.PartitionID(5))
		}, "applyMu multi-lock order violation")
		mustPanicLockOrder(t, func() {
			b.lockOrdered(partition.PartitionID(5), partition.PartitionID(3))
		}, "applyMu multi-lock order violation")
	})
}

func TestPebblePoolConcurrentLockRankStress(t *testing.T) {
	ctx := context.Background()
	fs := vfs.NewMem()
	pool, err := Open(PoolConfig{
		Dir:                "/lockrank-stress",
		FS:                 fs,
		Class:              ClassQueue,
		NumDBs:             2,
		TinyIngestMaxBytes: 1024,
		DisableAutoReclaim: true,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, pool.Close()) }()

	db := pool.DBForGroup(1)
	const groupID uint32 = 1

	h1, err := db.CreatePartition(ctx, groupID, 1, 1)
	require.NoError(t, err)
	defer func() { _ = h1.Close() }()

	h2, err := db.CreatePartition(ctx, groupID, 2, 1)
	require.NoError(t, err)
	defer func() { _ = h2.Close() }()

	h3, err := db.CreatePartition(ctx, groupID, 3, 1)
	require.NoError(t, err)
	defer func() { _ = h3.Close() }()

	// Simulated ColdStoreMeta lock exercised inside Apply and IngestSortedSST
	// callbacks to validate the production queue/coldstore lock nesting.
	var simulatedColdMeta lockrank.Mutex[lockrank.ColdStoreMeta]

	var (
		finiteWG   sync.WaitGroup
		bgWG       sync.WaitGroup
		errCh      = make(chan error, 16)
		stop       atomic.Bool
		groupLSN   atomic.Uint64
		h1Seq      atomic.Uint64
		h2Seq      atomic.Uint64
		h3Seq      atomic.Uint64
		h3Epoch    atomic.Uint64
		reclaimPID atomic.Uint64
	)
	h3Epoch.Store(1)
	reclaimPID.Store(100)

	reportErr := func(err error) {
		if err != nil {
			select {
			case errCh <- err:
			default:
			}
		}
	}

	// Worker 1: Single-partition Apply with read + ColdStoreMeta callback and
	// multi-partition ApplyGroupOps / ApplyGroupBatch.
	finiteWG.Add(1)
	go func() {
		defer finiteWG.Done()
		for i := range 40 {
			lsn := groupLSN.Add(1)
			seq := h1Seq.Add(1)
			key := makeQueueV2OrderKey(uint64(i%8+1), uint64(i+1), uint64(i+1))
			err := h1.Apply(func(w *PartitionWriter) error {
				if _, _, gerr := h1.Get(key); gerr != nil {
					return gerr
				}
				simulatedColdMeta.Lock()
				simulatedColdMeta.Unlock()
				return w.Set(key, bytes.Repeat([]byte{'a'}, 64))
			}, PartitionMeta{AppliedPartitionSeq: seq, OwnershipEpoch: 1}, lsn)
			if err != nil {
				reportErr(fmt.Errorf("h1.Apply: %w", err))
				return
			}

			if i%4 == 0 {
				lsn2 := groupLSN.Add(1)
				s1 := h1Seq.Add(1)
				s2 := h2Seq.Add(1)
				// Pass handles in reverse order to exercise canonical sorting + lockOrdered.
				err = db.ApplyGroupOps(groupID, lsn2, []GroupPartitionApply{
					{
						Handle: h2,
						Fn: func(w *PartitionWriter) error {
							return w.Set([]byte(fmt.Sprintf("g2-%d", i)), []byte("v2"))
						},
						Meta: PartitionMeta{AppliedPartitionSeq: s2, OwnershipEpoch: 1},
					},
					{
						Handle: h1,
						Fn: func(w *PartitionWriter) error {
							return w.Set([]byte(fmt.Sprintf("g1-%d", i)), []byte("v1"))
						},
						Meta: PartitionMeta{AppliedPartitionSeq: s1, OwnershipEpoch: 1},
					},
				})
				if err != nil {
					reportErr(fmt.Errorf("ApplyGroupOps: %w", err))
					return
				}
			}
			if i%5 == 0 {
				lsn3 := groupLSN.Add(1)
				s1 := h1Seq.Add(1)
				s2 := h2Seq.Add(1)
				err = db.ApplyGroupBatch(groupID, []*PartitionHandle{h2, h1}, lsn3, func(gw *GroupBatchWriter) error {
					w1, werr := gw.Partition(1)
					if werr != nil {
						return werr
					}
					w2, werr := gw.Partition(2)
					if werr != nil {
						return werr
					}
					if werr := w1.Set([]byte(fmt.Sprintf("gb1-%d", i)), []byte("b1")); werr != nil {
						return werr
					}
					if werr := w2.Set([]byte(fmt.Sprintf("gb2-%d", i)), []byte("b2")); werr != nil {
						return werr
					}
					if werr := gw.SetMeta(1, PartitionMeta{AppliedPartitionSeq: s1, OwnershipEpoch: 1}); werr != nil {
						return werr
					}
					return gw.SetMeta(2, PartitionMeta{AppliedPartitionSeq: s2, OwnershipEpoch: 1})
				})
				if err != nil {
					reportErr(fmt.Errorf("ApplyGroupBatch: %w", err))
					return
				}
			}
		}
	}()

	// Worker 2: Active-partition IngestSortedSST with ColdStoreMeta PostBuild callbacks.
	finiteWG.Add(1)
	go func() {
		defer finiteWG.Done()
		for round := range 12 {
			entries := make([]Entry, 0, 20)
			for j := range 20 {
				entries = append(entries, Entry{
					Key:   makeQueueV2ItemKey(uint64(round+1), uint64(j+1), uint64(j+1)),
					Value: bytes.Repeat([]byte{'b'}, 96),
				})
			}
			_, err := h2.IngestSortedSST(ctx, NewSliceEntryIterator(entries), IngestOptions{
				PostBuildDeletes: func() [][]byte {
					simulatedColdMeta.Lock()
					defer simulatedColdMeta.Unlock()
					return nil
				},
				PostBuildExcludeKeys: func() [][]byte {
					simulatedColdMeta.Lock()
					defer simulatedColdMeta.Unlock()
					return [][]byte{entries[0].Key}
				},
				PostBuildExcludeRanges: func() []KeyRange {
					simulatedColdMeta.Lock()
					defer simulatedColdMeta.Unlock()
					return nil
				},
			})
			if err != nil {
				reportErr(fmt.Errorf("IngestSortedSST: %w", err))
				return
			}
		}
	}()

	// Worker 3: Concurrent FlushContext + CachedGroupAppliedLSN while writes/reclaims run.
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		for !stop.Load() {
			if err := db.FlushContext(ctx); err != nil {
				reportErr(fmt.Errorf("FlushContext: %w", err))
				return
			}
			if _, err := db.CachedGroupAppliedLSN(groupID); err != nil {
				reportErr(fmt.Errorf("CachedGroupAppliedLSN: %w", err))
				return
			}
		}
	}()

	// Worker 4: ExportPartition + ImportPartition (both tiny-batch and SST-spilled).
	finiteWG.Add(1)
	go func() {
		defer finiteWG.Done()
		for round := range 8 {
			var exported []Entry
			_, err := ExportPartition(ctx, h1, func(lk, val []byte) error {
				exported = append(exported, Entry{
					Key:   bytes.Clone(lk),
					Value: bytes.Clone(val),
				})
				return nil
			})
			if err != nil {
				reportErr(fmt.Errorf("ExportPartition: %w", err))
				return
			}

			// Import into partition 3 with increasing epoch (replaces prior incarnation).
			ep := h3Epoch.Add(1)
			seq := h3Seq.Add(1)
			entries := make([]Entry, 0, 24)
			for k := range 24 {
				entries = append(entries, Entry{
					Key:   []byte(fmt.Sprintf("imp-%02d-%04d", round, k)),
					Value: bytes.Repeat([]byte{'c'}, 80),
				})
			}
			if round%2 == 0 {
				entries = entries[:2] // tiny batch fast path
			}
			_, err = ImportPartition(ctx, db, groupID, 3, PartitionMeta{
				State:               StateActive,
				OwnershipEpoch:      ep,
				AppliedPartitionSeq: seq,
			}, NewSliceEntryIterator(entries))
			if err != nil {
				reportErr(fmt.Errorf("ImportPartition: %w", err))
				return
			}
		}
	}()

	// Worker 5: Create -> Write -> HideAndScheduleReclaimWithMeta -> RunReclaimOnce churn.
	finiteWG.Add(1)
	go func() {
		defer finiteWG.Done()
		for range 10 {
			pid := partition.PartitionID(reclaimPID.Add(1))
			h, err := db.CreatePartition(ctx, groupID, pid, 1)
			if err != nil {
				reportErr(fmt.Errorf("CreatePartition(%d): %w", pid, err))
				return
			}
			err = h.Apply(func(w *PartitionWriter) error {
				return w.Set([]byte("ephemeral"), bytes.Repeat([]byte{'d'}, 128))
			}, PartitionMeta{AppliedPartitionSeq: 1, OwnershipEpoch: 1}, groupLSN.Add(1))
			if err != nil {
				_ = h.Close()
				reportErr(fmt.Errorf("ephemeral Apply(%d): %w", pid, err))
				return
			}
			if err := h.HideAndScheduleReclaimWithMeta(ctx, 2, groupLSN.Add(1)); err != nil {
				_ = h.Close()
				reportErr(fmt.Errorf("HideAndScheduleReclaim(%d): %w", pid, err))
				return
			}
			if err := h.Close(); err != nil {
				reportErr(fmt.Errorf("ephemeral Close(%d): %w", pid, err))
				return
			}
			if _, err := db.RunReclaimOnce(ctx, false); err != nil {
				reportErr(fmt.Errorf("RunReclaimOnce: %w", err))
				return
			}
		}
	}()

	finiteWG.Wait()
	stop.Store(true)
	bgWG.Wait()

	close(errCh)
	for err := range errCh {
		require.NoError(t, err)
	}

	// Post-drain verification: reclaim all retired incarnations and verify zero leaked pins.
	require.NoError(t, h3.Close())
	_, err = db.RunReclaimOnce(ctx, false)
	require.NoError(t, err)
	require.Zero(t, db.PinnedCount())
	require.Zero(t, db.ReclaimMetrics().PendingReclaims)
}

func TestMemPoolConcurrentLockRankStress(t *testing.T) {
	ctx := context.Background()
	pool, err := NewMemPool(ClassQueue, 2, 512, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, pool.Close()) }()

	db := pool.DBForGroup(1)
	const groupID uint32 = 1

	h1, err := db.CreatePartition(ctx, groupID, 1, 1)
	require.NoError(t, err)
	defer func() { _ = h1.Close() }()

	h2, err := db.CreatePartition(ctx, groupID, 2, 1)
	require.NoError(t, err)
	defer func() { _ = h2.Close() }()

	var (
		simulatedColdMeta lockrank.Mutex[lockrank.ColdStoreMeta]
		wg                sync.WaitGroup
		errCh             = make(chan error, 16)
		groupLSN          atomic.Uint64
		h1Seq             atomic.Uint64
		h2Seq             atomic.Uint64
	)

	reportErr := func(err error) {
		if err != nil {
			select {
			case errCh <- err:
			default:
			}
		}
	}

	// Worker 1: Single Apply (with Get + ColdStoreMeta callback) and multi-partition ApplyGroupOps.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range 30 {
			key := []byte(fmt.Sprintf("mk-%04d", i))
			err := h1.Apply(func(w *MemPartitionWriter) error {
				if _, _, gerr := h1.Get(key); gerr != nil {
					return gerr
				}
				simulatedColdMeta.Lock()
				simulatedColdMeta.Unlock()
				return w.Set(key, bytes.Repeat([]byte{'m'}, 64))
			}, PartitionMeta{AppliedPartitionSeq: h1Seq.Add(1), OwnershipEpoch: 1}, groupLSN.Add(1))
			if err != nil {
				reportErr(fmt.Errorf("mem h1.Apply: %w", err))
				return
			}

			if i%3 == 0 {
				err = db.ApplyGroupOps(groupID, groupLSN.Add(1), []MemGroupPartitionApply{
					{
						Handle: h2,
						Fn: func(w *MemPartitionWriter) error {
							return w.Set([]byte(fmt.Sprintf("mg2-%d", i)), []byte("v2"))
						},
						Meta: PartitionMeta{AppliedPartitionSeq: h2Seq.Add(1), OwnershipEpoch: 1},
					},
					{
						Handle: h1,
						Fn: func(w *MemPartitionWriter) error {
							return w.Set([]byte(fmt.Sprintf("mg1-%d", i)), []byte("v1"))
						},
						Meta: PartitionMeta{AppliedPartitionSeq: h1Seq.Add(1), OwnershipEpoch: 1},
					},
				})
				if err != nil {
					reportErr(fmt.Errorf("mem ApplyGroupOps: %w", err))
					return
				}
			}
		}
	}()

	// Worker 2: IngestSortedSST with ColdStoreMeta callbacks + FlushContext + ExportMemGroupDurable.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for round := range 10 {
			entries := make([]Entry, 0, 16)
			for j := range 16 {
				entries = append(entries, Entry{
					Key:   []byte(fmt.Sprintf("ing-%02d-%04d", round, j)),
					Value: bytes.Repeat([]byte{'n'}, 64),
				})
			}
			_, err := h2.IngestSortedSST(ctx, NewSliceEntryIterator(entries), IngestOptions{
				PostBuildDeletes: func() [][]byte {
					simulatedColdMeta.Lock()
					defer simulatedColdMeta.Unlock()
					return nil
				},
				PostBuildExcludeKeys: func() [][]byte {
					simulatedColdMeta.Lock()
					defer simulatedColdMeta.Unlock()
					return [][]byte{entries[0].Key}
				},
			})
			if err != nil {
				reportErr(fmt.Errorf("mem IngestSortedSST: %w", err))
				return
			}
			if err := db.FlushContext(ctx); err != nil {
				reportErr(fmt.Errorf("mem FlushContext: %w", err))
				return
			}
			if _, _, _, err := db.ExportMemGroupDurable(ctx, groupID); err != nil {
				reportErr(fmt.Errorf("ExportMemGroupDurable: %w", err))
				return
			}
		}
	}()

	// Worker 3: ExportMemPartition + ImportMemPartition + HideAndScheduleReclaimWithMeta + RunReclaimOnce.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for round := range 8 {
			_, err := ExportMemPartition(ctx, h1, func(lk, val []byte) error {
				return nil
			})
			if err != nil {
				reportErr(fmt.Errorf("ExportMemPartition: %w", err))
				return
			}

			pid := partition.PartitionID(200 + round)
			entries := make([]Entry, 0, 12)
			for k := range 12 {
				entries = append(entries, Entry{
					Key:   []byte(fmt.Sprintf("mimp-%02d-%04d", round, k)),
					Value: bytes.Repeat([]byte{'p'}, 64),
				})
			}
			_, err = ImportMemPartition(ctx, db, groupID, pid, PartitionMeta{
				State:               StateActive,
				OwnershipEpoch:      1,
				AppliedPartitionSeq: 1,
			}, NewSliceEntryIterator(entries))
			if err != nil {
				reportErr(fmt.Errorf("ImportMemPartition(%d): %w", pid, err))
				return
			}
			mh, err := db.OpenPartition(groupID, pid)
			if err != nil {
				reportErr(fmt.Errorf("OpenPartition(%d): %w", pid, err))
				return
			}
			if err := mh.HideAndScheduleReclaimWithMeta(ctx, 2, groupLSN.Add(1)); err != nil {
				_ = mh.Close()
				reportErr(fmt.Errorf("mem HideAndScheduleReclaim(%d): %w", pid, err))
				return
			}
			if err := mh.Close(); err != nil {
				reportErr(fmt.Errorf("mem Close(%d): %w", pid, err))
				return
			}
			if _, err := db.RunReclaimOnce(ctx, true); err != nil {
				reportErr(fmt.Errorf("mem RunReclaimOnce: %w", err))
				return
			}
		}
	}()

	wg.Wait()
	close(errCh)
	for err := range errCh {
		require.NoError(t, err)
	}

	// Exercise Crash + post-drain accounting under lockrank.
	require.NoError(t, db.FlushContext(ctx))
	_, err = db.RunReclaimOnce(ctx, false)
	require.NoError(t, err)
	require.Zero(t, db.PinnedCount())
	require.Zero(t, db.ReclaimMetrics().PendingReclaims)
	require.NoError(t, db.Crash())
	require.Zero(t, db.PinnedCount())
}

func TestQueueComparerNameVersionAndLegacyMismatchRejection(t *testing.T) {
	require.Equal(t, "statestore.pebblepool.queue/v3", QueueComparerName)
	require.Equal(t, QueueComparerName, QueueComparer.Name)

	ctx := context.Background()
	fs := vfs.NewMem()

	// 1. Fresh ClassQueue pool persists QueueComparerName in SST properties.
	const dirV2 = "/queue-comparer-v2"
	pool, err := Open(PoolConfig{
		Dir:                dirV2,
		FS:                 fs,
		Class:              ClassQueue,
		NumDBs:             1,
		DisableAutoReclaim: true,
	})
	require.NoError(t, err)
	db := pool.DBForGroup(1)
	h, err := db.CreatePartition(ctx, 1, 1, 1)
	require.NoError(t, err)
	require.NoError(t, h.Apply(func(w *PartitionWriter) error {
		return w.Set(makeQueueV2ItemKey(7, 11, 1), []byte("payload"))
	}, PartitionMeta{AppliedPartitionSeq: 1, OwnershipEpoch: 1}, 1))
	require.NoError(t, db.FlushContext(ctx))
	require.NoError(t, h.Close())

	dbDir := db.Dir()
	require.NoError(t, pool.Close())

	entries, err := fs.List(dbDir)
	require.NoError(t, err)
	roOpts := &pebble.Options{Comparer: QueueComparer}
	roOpts.EnsureDefaults()
	readerOpts := roOpts.MakeReaderOptions()
	checkedSSTs := 0
	for _, name := range entries {
		if !strings.HasSuffix(name, ".sst") {
			continue
		}
		path := fs.PathJoin(dbDir, name)
		f, oerr := fs.Open(path)
		if errors.Is(oerr, os.ErrNotExist) {
			continue
		}
		require.NoError(t, oerr)
		readable, rerr := objstorageprovider.NewFileReadable(f, fs, &objstorageprovider.ReadaheadConfig{}, path)
		require.NoError(t, rerr)
		reader, srerr := sstable.NewReader(ctx, readable, readerOpts)
		require.NoError(t, srerr)
		props, perr := reader.ReadPropertiesBlock(ctx, nil)
		require.NoError(t, perr)
		require.Equal(t, QueueComparerName, props.ComparerName)
		require.NoError(t, reader.Close())
		checkedSSTs++
	}
	require.Positive(t, checkedSSTs)

	// 2. Opening a ClassQueue directory initialized with legacy v1 comparer name
	// must fail cleanly at Open instead of silently misreading v1 prefix Blooms.
	const dirV1 = "/queue-comparer-legacy-v1"
	require.NoError(t, mkdirAllSyncedVFS(fs, dirV1))
	require.NoError(t, ensureOrValidatePoolMeta(fs, dirV1, ClassQueue, 1))

	legacyCmp := *QueueComparer
	legacyCmp.Name = "statestore.pebblepool.queue/v1"
	legacyDBDir := fs.PathJoin(dirV1, "db-0")
	legacyOpts := &pebble.Options{
		FS:         fs,
		DisableWAL: true,
		Comparer:   &legacyCmp,
		Logger:     quietLogger{},
	}
	legacyDB, err := pebble.Open(legacyDBDir, legacyOpts)
	require.NoError(t, err)
	var k [DataPrefixLen + 1 + 8 + 16 + 8]byte
	k[0] = nsData
	binary.BigEndian.PutUint64(k[1:9], 1)
	binary.BigEndian.PutUint64(k[9:17], 1)
	k[17] = QueueV2ItemFamily
	require.NoError(t, legacyDB.Set(k[:], []byte("old"), pebble.NoSync))
	require.NoError(t, legacyDB.Flush())
	require.NoError(t, legacyDB.Close())

	reopened, err := Open(PoolConfig{
		Dir:                dirV1,
		FS:                 fs,
		Class:              ClassQueue,
		NumDBs:             1,
		DisableAutoReclaim: true,
	})
	require.Error(t, err)
	require.Nil(t, reopened)
	require.Contains(t, err.Error(), "statestore.pebblepool.queue/v1")
}
