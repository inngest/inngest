package cluster

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/stretchr/testify/require"
)

func findDirTenantForPartition(
	t *testing.T,
	tbl *Table,
	wantPart partition.PartitionID,
	ns, dir string,
) [32]byte {
	t.Helper()
	for i := 0; i < 200000; i++ {
		var tenant [32]byte
		binary.LittleEndian.PutUint64(tenant[0:8], uint64(i+1))
		binary.LittleEndian.PutUint64(tenant[8:16], uint64(wantPart)*977+uint64(i)*17)
		rk, err := kvstore.DirRouteKey(tenant, kvstore.KindValue, ns, dir)
		require.NoError(t, err)
		row, _, ok := tbl.RouteKVKeyPartition(rk)
		if ok && row.PartitionID == wantPart {
			return tenant
		}
	}
	t.Fatalf("could not find directory tenant routing to partition %d", wantPart)
	return [32]byte{}
}

func findKVListKeyForPartition(
	t *testing.T,
	tbl *Table,
	wantPart partition.PartitionID,
	prefix string,
) kvstore.Key {
	t.Helper()
	for i := 0; i < 200000; i++ {
		var tenant [32]byte
		binary.LittleEndian.PutUint64(tenant[0:8], uint64(i+1))
		binary.LittleEndian.PutUint64(tenant[8:16], uint64(wantPart)*523+uint64(i)*31)
		k, err := kvstore.NewDirKey(tenant, kvstore.KindList, "mig", prefix, fmt.Sprintf("list-%d", i))
		require.NoError(t, err)
		row, _, ok := tbl.RouteKVKeyPartition(k)
		if ok && row.PartitionID == wantPart {
			return k
		}
	}
	t.Fatalf("could not find list key routing to partition %d", wantPart)
	return kvstore.Key{}
}

func waitForKVGroupDead(t *testing.T, tc *kvTestCluster, ctrl *Controller, gid uint32) {
	t.Helper()
	h := NewControllerPartitionHealth(ctrl)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		tbl := tc.coord.Table()
		if !h.IsGroupAlive(tbl, gid) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for KV group %d to report dead", gid)
}

func drivePartitionMoveToIdle(
	t *testing.T,
	ctx context.Context,
	tc *kvTestCluster,
	ctrl *Controller,
	partID partition.PartitionID,
	wantOwner uint32,
	wantEpoch partition.OwnershipEpoch,
) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		_ = ctrl.Step(ctx)
		row, ok := tc.coord.Table().Partition(partID)
		require.True(t, ok)
		if row.Migration == nil && row.OwnerGroupID == wantOwner && row.OwnerActivated {
			if wantEpoch > 0 {
				require.Equal(t, wantEpoch, row.OwnershipEpoch)
			}
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	row, _ := tc.coord.Table().Partition(partID)
	t.Fatalf("timed out waiting for partition %d to finish migration (owner=%d epoch=%d activated=%v mig=%+v)",
		partID, row.OwnerGroupID, row.OwnershipEpoch, row.OwnerActivated, row.Migration)
}

// TestLiveKVPartitionMoveActiveWorkloadZeroViolations runs continuous concurrent
// KV traffic (Set, Get, CAS, Delete/Recreate, Extend, Range, ListPush/Peek/Remove/Stat)
// against a moving partition P and a stationary sibling partition P2 on a real
// 3-node RF3 disk-backed pebblepool-kv TCP cluster while driving all 7 migration
// steps (G1 -> G2). Asserts 0 lost committed writes, 0 CAS violations, 0 version
// regressions, 0 stale linearizable reads, 0 errors on sibling P2, and full RF3
// InSync preservation.
func TestLiveKVPartitionMoveActiveWorkloadZeroViolations(t *testing.T) {
	ctx := context.Background()
	tc := newKVTestCluster(t, kvClusterOpts{
		numNodes:           3,
		numKVShards:        2,
		rf:                 3,
		useMemEngine:       false, // real disk-backed pebblepool-kv
		useMemTransport:    false, // real loopback TCP
		clientMaxRetries:   50,
		clientRetryBackoff: 10 * time.Millisecond,
	})
	defer tc.close()

	tbl := tc.coord.Table()
	require.Len(t, tbl.KVShardIDs, 2)
	g1, g2 := tbl.KVShardIDs[0], tbl.KVShardIDs[1]
	g1Parts := tbl.PartitionsForGroup(g1)
	require.GreaterOrEqual(t, len(g1Parts), 2)
	partP := g1Parts[0].PartitionID
	partP2 := g1Parts[1].PartitionID

	// Keys in moving partition P:
	// - 2 dedicated Set/Get/CAS/Extend keys
	// - 1 shared contending-CAS key
	// - 1 Delete/Recreate monotonic-version key
	// - 1 dedicated directory for KVRange scans
	// - 1 List key for ListPush/Peek/Remove/Stat
	pKeys := findKVKeysForPartition(t, tbl, partP, "live", 4)
	kDedicated1, kDedicated2, kSharedCAS, kDelRec := pKeys[0], pKeys[1], pKeys[2], pKeys[3]
	rangeTenant := findDirTenantForPartition(t, tbl, partP, "mig", "rangedir")
	listKeyP := findKVListKeyForPartition(t, tbl, partP, "livelist")

	// Keys in stationary sibling partition P2 on G1.
	sibKeys := findKVKeysForPartition(t, tbl, partP2, "sib", 2)

	// Seed shared CAS key before workers start.
	initCASMeta, err := tc.client.KVSet(ctx, kvstore.SetReq{
		Key:   kSharedCAS,
		Value: []byte("cas-init"),
		TTL:   time.Hour,
	})
	require.NoError(t, err)

	ctrlNode := tc.nodes[tc.nodeOrder[0]]
	ctrl := NewController(tc.coord, ctrlNode.ControllerConfig(ControllerConfig{
		Clock: tc.clk,
		PartitionMoveConfig: PartitionMoveConfig{
			MaxFreezeTailGap: 32,
		},
	}))
	waitForKVGroupsAlive(t, tc, ctrl, g1, g2)

	var (
		errMu          sync.Mutex
		pErrors        []string
		p2Errors       []string
		casViolations  atomic.Int64
		verRegressions atomic.Int64
		staleReads     atomic.Int64
		lostWrites     atomic.Int64
		totalOps       atomic.Int64
	)
	recordPErr := func(format string, args ...any) {
		errMu.Lock()
		pErrors = append(pErrors, fmt.Sprintf(format, args...))
		errMu.Unlock()
	}
	recordP2Err := func(format string, args ...any) {
		errMu.Lock()
		p2Errors = append(p2Errors, fmt.Sprintf(format, args...))
		errMu.Unlock()
	}

	type committedState struct {
		key kvstore.Key
		val []byte
		ver uint64
	}
	var (
		finalMu      sync.Mutex
		finalChecked []committedState
	)
	recordFinal := func(k kvstore.Key, v []byte, ver uint64) {
		finalMu.Lock()
		finalChecked = append(finalChecked, committedState{key: k, val: bytes.Clone(v), ver: ver})
		finalMu.Unlock()
	}

	stopCh := make(chan struct{})
	var wg sync.WaitGroup

	// Worker 1 & 2: Dedicated Set -> Get -> CAS -> Extend -> Get on P.
	for idx, key := range []kvstore.Key{kDedicated1, kDedicated2} {
		wIdx := idx
		k := key
		wg.Add(1)
		go func() {
			defer wg.Done()
			var (
				lastVer uint64
				lastVal []byte
				step    int
			)
			for {
				select {
				case <-stopCh:
					if lastVer > 0 {
						recordFinal(k, lastVal, lastVer)
					}
					return
				default:
				}
				step++
				val := []byte(fmt.Sprintf("w%d-set-%d", wIdx, step))
				req := kvstore.SetReq{Key: k, Value: val, TTL: time.Hour}
				if lastVer > 0 {
					v := lastVer
					req.Expected = &v
				}
				meta, wErr := tc.client.KVSet(ctx, req)
				if wErr != nil {
					recordPErr("dedicated[%d] step %d Set/CAS failed: %v", wIdx, step, wErr)
					return
				}
				if meta.Version <= lastVer {
					verRegressions.Add(1)
				}
				lastVer = meta.Version
				lastVal = val
				totalOps.Add(1)

				// Linearizable Get must observe exact committed write.
				gotMeta, gotVal, gErr := tc.client.KVGet(ctx, k)
				if gErr != nil {
					recordPErr("dedicated[%d] step %d Get failed: %v", wIdx, step, gErr)
					return
				}
				if gotMeta.Version < lastVer || !bytes.Equal(gotVal, lastVal) {
					staleReads.Add(1)
				}
				totalOps.Add(1)

				// Extend TTL and verify linearizable Get reflects extended expiry.
				newExp := time.Now().Add(2*time.Hour + time.Duration(step)*time.Second).UnixMilli()
				if eErr := tc.client.KVExtend(ctx, k, newExp); eErr != nil {
					recordPErr("dedicated[%d] step %d Extend failed: %v", wIdx, step, eErr)
					return
				}
				gotMeta2, gotVal2, gErr2 := tc.client.KVGet(ctx, k)
				if gErr2 != nil {
					recordPErr("dedicated[%d] step %d Get-after-Extend failed: %v", wIdx, step, gErr2)
					return
				}
				if gotMeta2.Version < lastVer || !bytes.Equal(gotVal2, lastVal) || gotMeta2.ExpiresAtMS < newExp {
					staleReads.Add(1)
				}
				totalOps.Add(1)
			}
		}()
	}

	// Worker 3 & 4: Two contending CAS goroutines racing on kSharedCAS.
	type casSuccess struct {
		expected uint64
		newVer   uint64
		val      []byte
	}
	var (
		casMu        sync.Mutex
		casSuccesses []casSuccess
		casHighest   = casSuccess{expected: 0, newVer: initCASMeta.Version, val: []byte("cas-init")}
	)
	for gIdx := range 2 {
		gorID := gIdx
		wg.Add(1)
		go func() {
			defer wg.Done()
			var iter int
			for {
				select {
				case <-stopCh:
					return
				default:
				}
				iter++
				curMeta, _, gErr := tc.client.KVGet(ctx, kSharedCAS)
				if gErr != nil {
					recordPErr("cas[%d] Get failed: %v", gorID, gErr)
					return
				}
				exp := curMeta.Version
				val := []byte(fmt.Sprintf("cas-g%d-i%d-exp%d", gorID, iter, exp))
				newMeta, sErr := tc.client.KVSet(ctx, kvstore.SetReq{
					Key:      kSharedCAS,
					Value:    val,
					Expected: &exp,
					TTL:      time.Hour,
				})
				if errors.Is(sErr, kvstore.ErrConflict) {
					totalOps.Add(1)
					continue
				}
				if sErr != nil {
					recordPErr("cas[%d] Set failed: %v", gorID, sErr)
					return
				}
				if newMeta.Version <= exp {
					verRegressions.Add(1)
				}
				casMu.Lock()
				rec := casSuccess{expected: exp, newVer: newMeta.Version, val: val}
				casSuccesses = append(casSuccesses, rec)
				if newMeta.Version > casHighest.newVer {
					casHighest = rec
				}
				casMu.Unlock()
				totalOps.Add(1)
			}
		}()
	}

	// Worker 5: Delete + Recreate monotonic version worker on P.
	wg.Add(1)
	go func() {
		defer wg.Done()
		var (
			lastVer uint64
			lastVal []byte
			present bool
			iter    int
		)
		for {
			select {
			case <-stopCh:
				if present && lastVer > 0 {
					recordFinal(kDelRec, lastVal, lastVer)
				}
				return
			default:
			}
			iter++
			val := []byte(fmt.Sprintf("delrec-%d", iter))
			meta, sErr := tc.client.KVSet(ctx, kvstore.SetReq{Key: kDelRec, Value: val, TTL: time.Hour})
			if sErr != nil {
				recordPErr("delrec iter %d Set failed: %v", iter, sErr)
				return
			}
			if meta.Version <= lastVer {
				verRegressions.Add(1)
			}
			lastVer = meta.Version
			lastVal = val
			present = true
			totalOps.Add(1)

			gotMeta, gotVal, gErr := tc.client.KVGet(ctx, kDelRec)
			if gErr != nil || gotMeta.Version != lastVer || !bytes.Equal(gotVal, lastVal) {
				staleReads.Add(1)
			}
			totalOps.Add(1)

			exp := lastVer
			if dErr := tc.client.KVDelete(ctx, kvstore.DeleteReq{Key: kDelRec, Expected: &exp}); dErr != nil {
				recordPErr("delrec iter %d Delete failed: %v", iter, dErr)
				return
			}
			present = false
			totalOps.Add(1)

			_, _, gErrAfterDel := tc.client.KVGet(ctx, kDelRec)
			if !errors.Is(gErrAfterDel, kvstore.ErrNotFound) {
				staleReads.Add(1)
			}
			totalOps.Add(1)
		}
	}()

	// Worker 6: Directory KVRange worker on P.
	expectedRange := make(map[string][]byte)
	var rangeMu sync.Mutex
	wg.Add(1)
	go func() {
		defer wg.Done()
		var iter int
		for {
			select {
			case <-stopCh:
				return
			default:
			}
			iter++
			name := fmt.Sprintf("rk-%02d", iter%8)
			k, kErr := kvstore.NewDirKey(rangeTenant, kvstore.KindValue, "mig", "rangedir", name)
			if kErr != nil {
				recordPErr("range NewDirKey failed: %v", kErr)
				return
			}
			val := []byte(fmt.Sprintf("rval-%d", iter))
			if _, sErr := tc.client.KVSet(ctx, kvstore.SetReq{Key: k, Value: val, TTL: time.Hour}); sErr != nil {
				recordPErr("range iter %d Set failed: %v", iter, sErr)
				return
			}
			rangeMu.Lock()
			expectedRange[name] = val
			snapCount := len(expectedRange)
			rangeMu.Unlock()
			totalOps.Add(1)

			resp, rErr := tc.client.KVRange(ctx, kvstore.RangeReq{
				Tenant:    rangeTenant,
				Kind:      kvstore.KindValue,
				Namespace: "mig",
				Directory: "rangedir",
				Limit:     32,
			})
			if rErr != nil {
				recordPErr("range iter %d KVRange failed: %v", iter, rErr)
				return
			}
			if len(resp.Entries) != snapCount {
				staleReads.Add(1)
			} else {
				rangeMu.Lock()
				for _, ent := range resp.Entries {
					want, ok := expectedRange[ent.Key.PartName()]
					if !ok || !bytes.Equal(ent.Value, want) {
						staleReads.Add(1)
						break
					}
				}
				rangeMu.Unlock()
			}
			totalOps.Add(1)
		}
	}()

	// Worker 7: ListPush / ListPeek / ListStat / ListRemove worker on P.
	expectedList := make(map[string][]byte)
	var listMu sync.Mutex
	wg.Add(1)
	go func() {
		defer wg.Done()
		var (
			seq     int
			liveIDs []string
		)
		for {
			select {
			case <-stopCh:
				return
			default:
			}
			seq++
			itemID := fmt.Sprintf("item-%04d", seq)
			itemVal := []byte(fmt.Sprintf("lval-%d", seq))
			pushed, pErr := tc.client.KVListPush(ctx, kvstore.PushReq{
				Key:  listKeyP,
				Item: kvstore.Item{ID: itemID, Value: itemVal},
				TTL:  time.Hour,
			})
			if pErr != nil {
				recordPErr("list seq %d Push failed: %v", seq, pErr)
				return
			}
			if !pushed {
				lostWrites.Add(1)
			}
			listMu.Lock()
			expectedList[itemID] = itemVal
			liveIDs = append(liveIDs, itemID)
			wantLen := len(expectedList)
			listMu.Unlock()
			totalOps.Add(1)

			stat, stErr := tc.client.KVListStat(ctx, listKeyP)
			if stErr != nil {
				recordPErr("list seq %d Stat failed: %v", seq, stErr)
				return
			}
			if int(stat.Count) != wantLen {
				staleReads.Add(1)
			}
			totalOps.Add(1)

			items, pkErr := tc.client.KVListPeek(ctx, listKeyP, wantLen+10, math.MaxUint64)
			if pkErr != nil {
				recordPErr("list seq %d Peek failed: %v", seq, pkErr)
				return
			}
			if len(items) != wantLen {
				staleReads.Add(1)
			} else {
				listMu.Lock()
				for _, it := range items {
					if want, ok := expectedList[it.ID]; !ok || !bytes.Equal(it.Value, want) {
						staleReads.Add(1)
						break
					}
				}
				listMu.Unlock()
			}
			totalOps.Add(1)

			// Keep list bounded by removing oldest item once > 6 items live.
			if len(liveIDs) > 6 {
				remID := liveIDs[0]
				liveIDs = liveIDs[1:]
				if rmErr := tc.client.KVListRemove(ctx, kvstore.RemoveReq{
					Key: listKeyP,
					IDs: []string{remID},
				}); rmErr != nil {
					recordPErr("list seq %d Remove failed: %v", seq, rmErr)
					return
				}
				listMu.Lock()
				delete(expectedList, remID)
				listMu.Unlock()
				totalOps.Add(1)
			}
		}
	}()

	// Worker 8: Stationary sibling partition P2 on G1 — MUST see 0 errors!
	var sibOps atomic.Int64
	wg.Add(1)
	go func() {
		defer wg.Done()
		var lastVer [2]uint64
		var step int
		for {
			select {
			case <-stopCh:
				return
			default:
			}
			step++
			idx := step % 2
			val := []byte(fmt.Sprintf("sib-%d-%d", idx, step))
			req := kvstore.SetReq{Key: sibKeys[idx], Value: val, TTL: time.Hour}
			if lastVer[idx] > 0 {
				v := lastVer[idx]
				req.Expected = &v
			}
			meta, sErr := tc.client.KVSet(ctx, req)
			if sErr != nil {
				recordP2Err("sibling[%d] step %d Set failed: %v", idx, step, sErr)
				return
			}
			if meta.Version <= lastVer[idx] {
				verRegressions.Add(1)
			}
			lastVer[idx] = meta.Version
			gotMeta, gotVal, gErr := tc.client.KVGet(ctx, sibKeys[idx])
			if gErr != nil {
				recordP2Err("sibling[%d] step %d Get failed: %v", idx, step, gErr)
				return
			}
			if gotMeta.Version != lastVer[idx] || !bytes.Equal(gotVal, val) {
				staleReads.Add(1)
			}
			sibOps.Add(1)
		}
	}()

	// Wait for active traffic to warm up before starting migration.
	kvClusterWaitUntil(t, 5*time.Second, "active workload warming up", func() bool {
		return totalOps.Load() >= 30 && sibOps.Load() >= 10
	})

	// Start Step 1a migration G1 -> G2 while traffic is actively running!
	require.NoError(t, ctrl.StartPartitionMove(ctx, partP, g2))

	var (
		freezeStartedAt time.Time
		activatedAt     time.Time
	)
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		_ = ctrl.Step(ctx)
		row, ok := tc.coord.Table().Partition(partP)
		require.True(t, ok)
		if freezeStartedAt.IsZero() && row.Migration != nil && row.Migration.FreezeSent {
			freezeStartedAt = time.Now()
		}
		if activatedAt.IsZero() && row.OwnerGroupID == g2 && row.OwnerActivated {
			activatedAt = time.Now()
		}
		if row.Migration == nil && row.OwnerGroupID == g2 && row.OwnerActivated {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Keep traffic running briefly post-migration to verify steady-state on G2.
	opsAtDone := totalOps.Load()
	kvClusterWaitUntil(t, 5*time.Second, "post-migration traffic on G2", func() bool {
		return totalOps.Load() >= opsAtDone+30
	})

	close(stopCh)
	wg.Wait()

	require.False(t, freezeStartedAt.IsZero(), "expected FreezeSent observation")
	require.False(t, activatedAt.IsZero(), "expected OwnerActivated observation")
	t.Logf("live RF3 migration G1->G2 completed: freeze-to-activate pause=%v, totalOps=%d, siblingOps=%d",
		activatedAt.Sub(freezeStartedAt), totalOps.Load(), sibOps.Load())

	// Check CAS uniqueness across contending goroutines.
	seenExp := make(map[uint64]bool, len(casSuccesses))
	seenNew := make(map[uint64]bool, len(casSuccesses))
	for _, s := range casSuccesses {
		if seenExp[s.expected] || seenNew[s.newVer] {
			casViolations.Add(1)
		}
		seenExp[s.expected] = true
		seenNew[s.newVer] = true
	}

	// Verify zero violations, non-vacuous workload coverage, & zero errors.
	require.Empty(t, pErrors, "unexpected errors on moving partition P: %v", pErrors)
	require.Empty(t, p2Errors, "expected 0 errors on stationary sibling partition P2: %v", p2Errors)
	require.NotEmpty(t, casSuccesses, "expected contending CAS successes during live workload")
	require.NotEmpty(t, expectedRange, "expected directory range writes during live workload")
	require.NotEmpty(t, expectedList, "expected list items during live workload")
	require.GreaterOrEqual(t, len(finalChecked), 2, "expected dedicated workers to record final committed states")
	require.Zero(t, casViolations.Load(), "expected 0 CAS violations")
	require.Zero(t, verRegressions.Load(), "expected 0 version regressions")
	require.Zero(t, staleReads.Load(), "expected 0 stale linearizable reads")
	require.Zero(t, lostWrites.Load(), "expected 0 lost committed writes")

	// Final migration state + RF3 InSync preservation.
	finalTbl := tc.coord.Table()
	finalRow, ok := finalTbl.Partition(partP)
	require.True(t, ok)
	require.Nil(t, finalRow.Migration)
	require.Equal(t, g2, finalRow.OwnerGroupID)
	require.Equal(t, partition.OwnershipEpoch(2), finalRow.OwnershipEpoch)
	require.True(t, finalRow.OwnerActivated)
	require.Len(t, finalTbl.Shards[g1].InSync, 3, "G1 must stay at full RF3 InSync")
	require.Len(t, finalTbl.Shards[g2].InSync, 3, "G2 must stay at full RF3 InSync")

	// Final read-back verification of every committed key, shared CAS key, range dir, and list.
	_, err = tc.client.RefreshTable(ctx)
	require.NoError(t, err)
	for _, st := range finalChecked {
		gotMeta, gotVal, gErr := tc.client.KVGet(ctx, st.key)
		require.NoError(t, gErr)
		require.Equal(t, st.ver, gotMeta.Version)
		require.Equal(t, st.val, gotVal)
	}
	gotCASMeta, gotCASVal, err := tc.client.KVGet(ctx, kSharedCAS)
	require.NoError(t, err)
	require.Equal(t, casHighest.newVer, gotCASMeta.Version)
	require.Equal(t, casHighest.val, gotCASVal)

	finalRange, err := tc.client.KVRange(ctx, kvstore.RangeReq{
		Tenant:    rangeTenant,
		Kind:      kvstore.KindValue,
		Namespace: "mig",
		Directory: "rangedir",
		Limit:     32,
	})
	require.NoError(t, err)
	require.Len(t, finalRange.Entries, len(expectedRange))
	for _, ent := range finalRange.Entries {
		require.Equal(t, expectedRange[ent.Key.PartName()], ent.Value)
	}

	finalList, err := tc.client.KVListPeek(ctx, listKeyP, len(expectedList)+10, math.MaxUint64)
	require.NoError(t, err)
	require.Len(t, finalList, len(expectedList))
	for _, it := range finalList {
		require.Equal(t, expectedList[it.ID], it.Value)
	}
}

// TestLiveKVPartitionMoveSameNodeSharedPebblePool co-locates G1 and G2 on the
// same nodes sharing ONE pebblepool-kv DB (KVPebblePoolDBs: 1), writes > 128 KiB
// (forcing the sstable.NewWriter + DB.Ingest path instead of tiny batch fast path),
// migrates P from G1 -> G2, reclaims G1 + triggers pebblepool physical reclaim,
// and verifies 100% of G2's keys/lists and all sibling partitions remain intact.
func TestLiveKVPartitionMoveSameNodeSharedPebblePool(t *testing.T) {
	ctx := context.Background()
	tc := newKVTestCluster(t, kvClusterOpts{
		numNodes:        3,
		numKVShards:     2,
		rf:              3,
		useMemEngine:    false, // real disk-backed pebblepool-kv
		useMemTransport: false, // real loopback TCP
		kvPebblePoolDBs: 1,     // G1 and G2 share ONE pebblepool.DB on every node!
	})
	defer tc.close()

	tbl := tc.coord.Table()
	require.Len(t, tbl.KVShardIDs, 2)
	g1, g2 := tbl.KVShardIDs[0], tbl.KVShardIDs[1]

	// Assert G1 and G2 truly share the exact same single pebblepool.DB on every node.
	for _, nid := range tc.nodeOrder {
		n := tc.nodes[nid]
		require.NotNil(t, n.kvPool)
		require.Equal(t, 1, n.kvPool.NumDBs())
		require.Same(t, n.kvPool.DBForGroup(g1), n.kvPool.DBForGroup(g2),
			"node %s must host G1 and G2 on the exact same pebblepool.DB", nid)
	}

	g1Parts := tbl.PartitionsForGroup(g1)
	g2Parts := tbl.PartitionsForGroup(g2)
	require.GreaterOrEqual(t, len(g1Parts), 2)
	require.GreaterOrEqual(t, len(g2Parts), 1)
	partP := g1Parts[0].PartitionID
	partSibG1 := g1Parts[1].PartitionID
	partExistG2 := g2Parts[0].PartitionID

	// Write 40 x 4 KiB = 160 KiB (> 128 KiB > 64 KiB TinyIngestMaxBytes) + 10 x 2 KiB list items.
	const numKeys = 40
	const valSize = 4096
	pKeys := findKVKeysForPartition(t, tbl, partP, "sst", numKeys)
	expectedVals := make([][]byte, numKeys)
	totalLogicalBytes := 0
	for i, k := range pKeys {
		payload := bytes.Repeat([]byte{byte('a' + (i % 26))}, valSize)
		binary.LittleEndian.PutUint64(payload[0:8], uint64(i+1))
		_, err := tc.client.KVSet(ctx, kvstore.SetReq{Key: k, Value: payload, TTL: time.Hour})
		require.NoError(t, err)
		expectedVals[i] = payload
		totalLogicalBytes += len(payload)
	}

	listKey := findKVListKeyForPartition(t, tbl, partP, "sstlist")
	expectedItems := make(map[string][]byte, 10)
	for i := range 10 {
		id := fmt.Sprintf("sst-item-%02d", i)
		val := bytes.Repeat([]byte{byte('A' + i)}, 2048)
		pushed, err := tc.client.KVListPush(ctx, kvstore.PushReq{
			Key:  listKey,
			Item: kvstore.Item{ID: id, Value: val},
			TTL:  time.Hour,
		})
		require.NoError(t, err)
		require.True(t, pushed)
		expectedItems[id] = val
		totalLogicalBytes += len(val)
	}
	require.Greater(t, totalLogicalBytes, 128<<10, "must exceed 128 KiB to force SST ingest path")

	// Write sibling keys on G1 (partSibG1) and existing keys on G2 (partExistG2).
	sibKeyG1 := findKVKeysForPartition(t, tbl, partSibG1, "sibg1", 1)[0]
	existKeyG2 := findKVKeysForPartition(t, tbl, partExistG2, "existg2", 1)[0]
	_, err := tc.client.KVSet(ctx, kvstore.SetReq{Key: sibKeyG1, Value: []byte("sibling-g1-intact"), TTL: time.Hour})
	require.NoError(t, err)
	_, err = tc.client.KVSet(ctx, kvstore.SetReq{Key: existKeyG2, Value: []byte("existing-g2-intact"), TTL: time.Hour})
	require.NoError(t, err)

	ctrlNode := tc.nodes[tc.nodeOrder[0]]
	ctrl := NewController(tc.coord, ctrlNode.ControllerConfig(ControllerConfig{
		Clock: tc.clk,
		PartitionMoveConfig: PartitionMoveConfig{
			SnapChunkBytes:        32 << 10, // multi-chunk transfer over bulk lane
			FreezeOnlyWhenZeroLag: true,
		},
	}))
	waitForKVGroupsAlive(t, tc, ctrl, g1, g2)

	require.NoError(t, ctrl.StartPartitionMove(ctx, partP, g2))
	drivePartitionMoveToIdle(t, ctx, tc, ctrl, partP, g2, 2)
	waitForNodesReconciledVersion(t, tc, tc.coord.Table().Version)

	// Flush pending deferred applies on G1 across all 3 nodes so logical reclaim
	// schedules physical reclaim in pebblepool, then run physical reclaim!
	for _, nid := range tc.nodeOrder {
		n := tc.nodes[nid]
		require.NoError(t, n.KVGroup(g1).FlushPendingReplicatedContext(ctx))
		require.NoError(t, n.KVGroup(g2).FlushPendingReplicatedContext(ctx))
		stats, rErr := n.kvPool.RunReclaimOnce(ctx, true)
		require.NoError(t, rErr)
		require.GreaterOrEqual(t, stats.Reclaimed, 1,
			"node %s must physically reclaim G1's retired incarnation on shared DB", nid)
	}

	// Verify 100% of G2's keys, list items, and sibling partitions are intact!
	_, err = tc.client.RefreshTable(ctx)
	require.NoError(t, err)
	for i, k := range pKeys {
		_, got, gErr := tc.client.KVGet(ctx, k)
		require.NoError(t, gErr, "key %d missing after shared-DB migration + physical reclaim", i)
		require.Equal(t, expectedVals[i], got, "key %d value mismatch", i)
	}
	items, err := tc.client.KVListPeek(ctx, listKey, 20, math.MaxUint64)
	require.NoError(t, err)
	require.Len(t, items, len(expectedItems))
	for _, it := range items {
		require.Equal(t, expectedItems[it.ID], it.Value)
	}
	_, gotSib, err := tc.client.KVGet(ctx, sibKeyG1)
	require.NoError(t, err)
	require.Equal(t, []byte("sibling-g1-intact"), gotSib)
	_, gotExist, err := tc.client.KVGet(ctx, existKeyG2)
	require.NoError(t, err)
	require.Equal(t, []byte("existing-g2-intact"), gotExist)
}

// TestLiveKVPartitionMoveMultiHopBounceBackAndNodeRestart verifies G1 -> G2
// (Epoch 1->2) -> G1 (Epoch 2->3) bounce-back with strict monotonic Meta.Version
// across every hop (proving BugSeqResetToGroupLSN impossible), physical reclaim
// on both G1 and G2, followed by stopping and restarting a node from disk and
// verifying shared-group WAL replay + post-restart serving with 100% intact data.
func TestLiveKVPartitionMoveMultiHopBounceBackAndNodeRestart(t *testing.T) {
	ctx := context.Background()
	tc := newKVTestCluster(t, kvClusterOpts{
		numNodes:           3,
		numKVShards:        2,
		rf:                 3,
		useMemEngine:       false, // real disk-backed pebblepool-kv
		useMemTransport:    false, // real loopback TCP
		reportInterval:     50 * time.Millisecond,
		clientMaxRetries:   30,
		clientRetryBackoff: 15 * time.Millisecond,
	})
	defer tc.close()

	tbl := tc.coord.Table()
	require.Len(t, tbl.KVShardIDs, 2)
	g1, g2 := tbl.KVShardIDs[0], tbl.KVShardIDs[1]
	partP := tbl.PartitionsForGroup(g1)[0].PartitionID

	keys := findKVKeysForPartition(t, tbl, partP, "hop", 5)
	kPersist, kUpdate, kDelRec, kHop2, kHop3 := keys[0], keys[1], keys[2], keys[3], keys[4]
	listKey := findKVListKeyForPartition(t, tbl, partP, "hoplist")

	ctrlNode := tc.nodes[tc.nodeOrder[0]]
	ctrl := NewController(tc.coord, ctrlNode.ControllerConfig(ControllerConfig{
		Clock:         tc.clk,
		NodeDeadAfter: 500 * time.Millisecond,
		PartitionMoveConfig: PartitionMoveConfig{
			FreezeOnlyWhenZeroLag: true,
		},
	}))
	waitForKVGroupsAlive(t, tc, ctrl, g1, g2)

	// --- Epoch 1 on G1 ---
	mPersist1, err := tc.client.KVSet(ctx, kvstore.SetReq{Key: kPersist, Value: []byte("ep1-persist"), TTL: time.Hour})
	require.NoError(t, err)
	mUpdate1, err := tc.client.KVSet(ctx, kvstore.SetReq{Key: kUpdate, Value: []byte("ep1-update"), TTL: time.Hour})
	require.NoError(t, err)
	mDel1, err := tc.client.KVSet(ctx, kvstore.SetReq{Key: kDelRec, Value: []byte("ep1-delrec"), TTL: time.Hour})
	require.NoError(t, err)
	pushed, err := tc.client.KVListPush(ctx, kvstore.PushReq{Key: listKey, Item: kvstore.Item{ID: "h1", Value: []byte("v1")}, TTL: time.Hour})
	require.NoError(t, err)
	require.True(t, pushed)

	// --- Hop 1: G1 -> G2 (Epoch 1 -> 2) ---
	require.NoError(t, ctrl.StartPartitionMove(ctx, partP, g2))
	drivePartitionMoveToIdle(t, ctx, tc, ctrl, partP, g2, 2)
	waitForNodesReconciledVersion(t, tc, tc.coord.Table().Version)
	_, err = tc.client.RefreshTable(ctx)
	require.NoError(t, err)

	// --- Epoch 2 on G2: write, update, delete+recreate verifying strict Meta.Version increase ---
	mUpdate2, err := tc.client.KVSet(ctx, kvstore.SetReq{
		Key:      kUpdate,
		Value:    []byte("ep2-update"),
		Expected: &mUpdate1.Version,
		TTL:      time.Hour,
	})
	require.NoError(t, err)
	require.Greater(t, mUpdate2.Version, mUpdate1.Version)

	require.NoError(t, tc.client.KVDelete(ctx, kvstore.DeleteReq{Key: kDelRec, Expected: &mDel1.Version}))
	mDel2, err := tc.client.KVSet(ctx, kvstore.SetReq{Key: kDelRec, Value: []byte("ep2-recreated"), TTL: time.Hour})
	require.NoError(t, err)
	require.Greater(t, mDel2.Version, mDel1.Version)

	mHop2, err := tc.client.KVSet(ctx, kvstore.SetReq{Key: kHop2, Value: []byte("ep2-new"), TTL: time.Hour})
	require.NoError(t, err)
	require.Greater(t, mHop2.Version, mDel2.Version)
	pushed, err = tc.client.KVListPush(ctx, kvstore.PushReq{Key: listKey, Item: kvstore.Item{ID: "h2", Value: []byte("v2")}, TTL: time.Hour})
	require.NoError(t, err)
	require.True(t, pushed)

	// --- Hop 2 (Bounce-Back): G2 -> G1 (Epoch 2 -> 3) ---
	require.NoError(t, ctrl.StartPartitionMove(ctx, partP, g1))
	drivePartitionMoveToIdle(t, ctx, tc, ctrl, partP, g1, 3)
	waitForNodesReconciledVersion(t, tc, tc.coord.Table().Version)
	_, err = tc.client.RefreshTable(ctx)
	require.NoError(t, err)

	// --- Epoch 3 on G1: verify versions STILL strictly increase (BugSeqResetToGroupLSN impossible!) ---
	mUpdate3, err := tc.client.KVSet(ctx, kvstore.SetReq{
		Key:      kUpdate,
		Value:    []byte("ep3-update"),
		Expected: &mUpdate2.Version,
		TTL:      time.Hour,
	})
	require.NoError(t, err)
	require.Greater(t, mUpdate3.Version, mUpdate2.Version)

	require.NoError(t, tc.client.KVDelete(ctx, kvstore.DeleteReq{Key: kDelRec, Expected: &mDel2.Version}))
	mDel3, err := tc.client.KVSet(ctx, kvstore.SetReq{Key: kDelRec, Value: []byte("ep3-recreated"), TTL: time.Hour})
	require.NoError(t, err)
	require.Greater(t, mDel3.Version, mHop2.Version, "recreated key version must exceed Epoch 2 PartitionSeq")
	require.Greater(t, mDel3.Version, mDel2.Version)

	mHop3, err := tc.client.KVSet(ctx, kvstore.SetReq{Key: kHop3, Value: []byte("ep3-new"), TTL: time.Hour})
	require.NoError(t, err)
	require.Greater(t, mHop3.Version, mDel3.Version)
	pushed, err = tc.client.KVListPush(ctx, kvstore.PushReq{Key: listKey, Item: kvstore.Item{ID: "h3", Value: []byte("v3")}, TTL: time.Hour})
	require.NoError(t, err)
	require.True(t, pushed)

	// Trigger physical reclaim on both G1 and G2 across all 3 nodes.
	for _, nid := range tc.nodeOrder {
		n := tc.nodes[nid]
		require.NoError(t, n.KVGroup(g1).FlushPendingReplicatedContext(ctx))
		require.NoError(t, n.KVGroup(g2).FlushPendingReplicatedContext(ctx))
		stats, rErr := n.kvPool.RunReclaimOnce(ctx, true)
		require.NoError(t, rErr)
		require.GreaterOrEqual(t, stats.Reclaimed, 2,
			"node %s should physically reclaim retired incarnations on both G1 and G2", nid)
	}

	// Stop and restart a node from disk (keeping ctrlNode alive).
	victim := tc.nodeOrder[1]
	tc.shutdownNodeForRestart(victim)
	tc.startRestartedNode(victim)

	// Wait for restarted node to replay shared WAL cleanly and rejoin RF3 InSync on both groups.
	kvClusterWaitUntil(t, 20*time.Second, "restarted node rejoins RF3 InSync on G1 and G2", func() bool {
		for _, nid := range tc.nodeOrder {
			if n := tc.nodes[nid]; n != nil {
				_, _ = n.SendReport(ctx)
			}
		}
		_ = ctrl.Step(ctx)
		cur := tc.coord.Table()
		for _, gid := range []uint32{g1, g2} {
			sr := cur.Shards[gid]
			if len(sr.InSync) != 3 || !slices.Contains(sr.InSync, victim) || sr.MinCommittedTerm < sr.Term {
				return false
			}
		}
		vNode := tc.nodes[victim]
		if vNode == nil || vNode.KVGroup(g1) == nil || vNode.KVGroup(g2) == nil {
			return false
		}
		return !vNode.KVGroup(g1).NeedsCatchup() && !vNode.KVGroup(g2).NeedsCatchup()
	})

	// Transfer G1 primary to the restarted node so it directly serves reads and writes!
	srG1 := tc.coord.Table().Shards[g1]
	if srG1.Primary != victim {
		require.NoError(t, tc.nodes[srG1.Primary].SendTransferPrimary(ctx, srG1.Primary, g1, victim, srG1.Term))
		kvClusterWaitUntil(t, 10*time.Second, "restarted node becomes open G1 primary", func() bool {
			for _, nid := range tc.nodeOrder {
				if n := tc.nodes[nid]; n != nil {
					_, _ = n.SendReport(ctx)
				}
			}
			_ = ctrl.Step(ctx)
			cur := tc.coord.Table()
			sr := cur.Shards[g1]
			if sr.Primary != victim || sr.MinCommittedTerm < sr.Term {
				return false
			}
			rep := tc.nodes[victim].Replica(g1)
			return rep != nil && rep.IsOpen()
		})
	}
	_, err = tc.client.RefreshTable(ctx)
	require.NoError(t, err)

	// Verify 100% of committed keys & list items survived bounce-back + physical reclaim + disk restart.
	for _, tcKV := range []struct {
		key kvstore.Key
		val string
		ver uint64
	}{
		{kPersist, "ep1-persist", mPersist1.Version},
		{kUpdate, "ep3-update", mUpdate3.Version},
		{kDelRec, "ep3-recreated", mDel3.Version},
		{kHop2, "ep2-new", mHop2.Version},
		{kHop3, "ep3-new", mHop3.Version},
	} {
		gotMeta, gotVal, gErr := tc.client.KVGet(ctx, tcKV.key)
		require.NoError(t, gErr)
		require.Equal(t, tcKV.ver, gotMeta.Version)
		require.Equal(t, []byte(tcKV.val), gotVal)
	}
	items, err := tc.client.KVListPeek(ctx, listKey, 10, math.MaxUint64)
	require.NoError(t, err)
	require.Len(t, items, 3)
	gotItems := make(map[string]string, len(items))
	for _, it := range items {
		gotItems[it.ID] = string(it.Value)
	}
	require.Equal(t, map[string]string{"h1": "v1", "h2": "v2", "h3": "v3"}, gotItems)

	// One more write on restarted G1 primary proves monotonic Meta.Version continues cleanly.
	mAfterRestart, err := tc.client.KVSet(ctx, kvstore.SetReq{
		Key:      kUpdate,
		Value:    []byte("post-restart-update"),
		Expected: &mUpdate3.Version,
		TTL:      time.Hour,
	})
	require.NoError(t, err)
	require.Greater(t, mAfterRestart.Version, mUpdate3.Version)
	require.NoError(t, tc.client.KVDelete(ctx, kvstore.DeleteReq{Key: kDelRec, Expected: &mDel3.Version}))
	mRecAfterRestart, err := tc.client.KVSet(ctx, kvstore.SetReq{
		Key:   kDelRec,
		Value: []byte("post-restart-recreated"),
		TTL:   time.Hour,
	})
	require.NoError(t, err)
	require.Greater(t, mRecAfterRestart.Version, mHop3.Version)
}

// TestLiveKVPartitionMovePrimaryFailoverAfterFreeze pauses immediately after
// Step 3 durable FreezePartition commits on G1 (before Step 5 PublishOwner),
// kills G1's primary, elects a new G1 primary from its RF3 InSync followers,
// and verifies:
//
//	(a) freeze survived primary failover (FreezeDurabilityAcrossFailover),
//	(b) a direct linearizable read AND write against the new G1 primary at the
//	    frozen epoch are BOTH rejected with ErrPartFrozen (LinearizableReadsFresh),
//	(c) Controller resumes and completes Steps 4..7 cleanly with zero lost writes.
func TestLiveKVPartitionMovePrimaryFailoverAfterFreeze(t *testing.T) {
	ctx := context.Background()
	tc := newKVTestCluster(t, kvClusterOpts{
		numNodes:           3,
		numKVShards:        2,
		rf:                 3,
		useMemEngine:       false, // real disk-backed pebblepool-kv
		useMemTransport:    false, // real loopback TCP
		reportInterval:     50 * time.Millisecond,
		clientMaxRetries:   30,
		clientRetryBackoff: 15 * time.Millisecond,
	})
	defer tc.close()

	tbl := tc.coord.Table()
	require.Len(t, tbl.KVShardIDs, 2)
	g1, g2 := tbl.KVShardIDs[0], tbl.KVShardIDs[1]
	partP := tbl.PartitionsForGroup(g1)[0].PartitionID

	oldG1Primary := tbl.Shards[g1].Primary
	var ctrlNodeID string
	for _, nid := range tc.nodeOrder {
		if nid != oldG1Primary {
			ctrlNodeID = nid
			break
		}
	}
	require.NotEmpty(t, ctrlNodeID)

	keys := findKVKeysForPartition(t, tbl, partP, "fofreeze", 3)
	k1, k2, k3 := keys[0], keys[1], keys[2]
	m1, err := tc.client.KVSet(ctx, kvstore.SetReq{Key: k1, Value: []byte("before-freeze-1"), TTL: time.Hour})
	require.NoError(t, err)
	m2, err := tc.client.KVSet(ctx, kvstore.SetReq{Key: k2, Value: []byte("before-freeze-2"), TTL: time.Hour})
	require.NoError(t, err)

	// Clear unroutable "mem-leader" LeaderAddr so standalone MemCoordinator
	// timeout_shrink commits directly instead of attempting TCP dial to "mem-leader".
	tc.coord.mu.Lock()
	tc.coord.leaderAddr = ""
	tc.coord.mu.Unlock()

	ctrlNode := tc.nodes[ctrlNodeID]
	ctrl := NewController(tc.coord, ctrlNode.ControllerConfig(ControllerConfig{
		Clock:         tc.clk,
		NodeDeadAfter: 400 * time.Millisecond,
		PartitionMoveConfig: PartitionMoveConfig{
			FreezeOnlyWhenZeroLag: true,
		},
	}))
	// Separate failover-only controller (Transport: nil -> partMover: nil) so we
	// can drive primary election & InSync shrink while holding partition move
	// paused strictly between Step 3 durable freeze and Step 5 PublishOwner!
	electCfg := ctrlNode.ControllerConfig(ControllerConfig{
		Clock:         tc.clk,
		NodeDeadAfter: 400 * time.Millisecond,
	})
	electCfg.Transport = nil
	electCtrl := NewController(tc.coord, electCfg)

	waitForKVGroupsAlive(t, tc, ctrl, g1, g2)
	moveClient := NewTransportPartitionMoveClient(tc.coord.Table, ctrlNode.transport)

	// Step 1a -> Step 3 durable freeze on G1 (stopping strictly before Step 5 PublishOwner).
	require.NoError(t, ctrl.StartPartitionMove(ctx, partP, g2))
	var frozenAtSeq partition.PartitionSeq
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		require.NoError(t, ctrl.Step(ctx))
		row, ok := tc.coord.Table().Partition(partP)
		require.True(t, ok)
		require.Equal(t, g1, row.OwnerGroupID, "must pause before Step 5 PublishOwner")
		if row.Migration != nil && row.Migration.FreezeSent {
			st, stErr := moveClient.PartitionStatus(ctx, g1, PartStatusReq{PartitionID: partP})
			if stErr == nil && st.Err.OK() && st.Frozen {
				frozenAtSeq = st.FrozenAtSeq
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	require.GreaterOrEqual(t, frozenAtSeq, partition.PartitionSeq(2), "expected durable freeze after 2 committed writes")

	// Kill G1's primary and drive failover election on surviving RF3 followers!
	tc.stopNode(oldG1Primary)

	var newG1Primary string
	kvClusterWaitUntil(t, 15*time.Second, "new G1 primary elected and dead primary shrunk from G1 and G2", func() bool {
		for _, nid := range tc.nodeOrder {
			if nid == oldG1Primary {
				continue
			}
			if n := tc.nodes[nid]; n != nil {
				_, _ = n.SendReport(ctx)
			}
		}
		_ = electCtrl.Step(ctx)
		cur := tc.coord.Table()
		sr1 := cur.Shards[g1]
		sr2 := cur.Shards[g2]
		if sr1.Primary == "" || sr1.Primary == oldG1Primary || sr1.MinCommittedTerm < sr1.Term {
			return false
		}
		if slices.Contains(sr1.InSync, oldG1Primary) || slices.Contains(sr2.InSync, oldG1Primary) {
			return false
		}
		if sr2.Primary == "" || sr2.Primary == oldG1Primary || sr2.MinCommittedTerm < sr2.Term {
			return false
		}
		rep1 := tc.nodes[sr1.Primary].Replica(g1)
		rep2 := tc.nodes[sr2.Primary].Replica(g2)
		if rep1 == nil || !rep1.IsOpen() || rep2 == nil || !rep2.IsOpen() {
			return false
		}
		newG1Primary = sr1.Primary
		return true
	})
	require.NotEqual(t, oldG1Primary, newG1Primary)

	// Confirm CP still paused before Step 5 PublishOwner.
	pausedRow, ok := tc.coord.Table().Partition(partP)
	require.True(t, ok)
	require.Equal(t, g1, pausedRow.OwnerGroupID)
	require.Equal(t, partition.OwnershipEpoch(1), pausedRow.OwnershipEpoch)
	require.NotNil(t, pausedRow.Migration)
	require.True(t, pausedRow.Migration.FreezeSent)

	// (a) Verify freeze survived primary failover (FreezeDurabilityAcrossFailover).
	stAfterFailover, err := moveClient.PartitionStatus(ctx, g1, PartStatusReq{PartitionID: partP})
	require.NoError(t, err)
	require.NoError(t, stAfterFailover.Err.Err())
	require.True(t, stAfterFailover.Frozen, "durable freeze MUST survive G1 primary failover")
	require.Equal(t, partition.OwnershipEpoch(1), stAfterFailover.LocalEpoch)
	require.Equal(t, frozenAtSeq, stAfterFailover.FrozenAtSeq)

	// (b) Direct client linearizable read AND write to new G1 primary at frozen
	// epoch MUST BOTH be rejected with ErrPartFrozen (LinearizableReadsFresh).
	curTbl := tc.coord.Table()
	sr1 := curTbl.Shards[g1]
	directHdr := ClientHeader{
		ShardID:        g1,
		Epoch:          sr1.Epoch,
		TableVersion:   curTbl.Version,
		PartitionID:    partP,
		OwnershipEpoch: 1,
	}

	getPayload, err := appendKVGetReq(nil, KVGetReq{Header: directHdr, Key: k1})
	require.NoError(t, err)
	respID, respBytes, err := tc.clientTr.Call(ctx, tc.addrs[newG1Primary], MsgKVGet, getPayload)
	require.NoError(t, err)
	require.Equal(t, MsgKVGet, respID)
	getResp, err := DecodeKVGetResp(respBytes)
	require.NoError(t, err)
	require.ErrorIs(t, DecodeWireError(getResp.Err), ErrPartFrozen,
		"direct linearizable read on frozen new primary must fail with ErrPartFrozen")

	setPayload, err := appendKVSetReq(nil, KVSetReq{
		Header: directHdr,
		Key:    k3,
		Value:  []byte("must-be-rejected-while-frozen"),
		TTL:    time.Hour,
	})
	require.NoError(t, err)
	respID, respBytes, err = tc.clientTr.Call(ctx, tc.addrs[newG1Primary], MsgKVSet, setPayload)
	require.NoError(t, err)
	require.Equal(t, MsgKVSet, respID)
	setResp, err := DecodeKVSetResp(respBytes)
	require.NoError(t, err)
	require.ErrorIs(t, DecodeWireError(setResp.Err), ErrPartFrozen,
		"direct write on frozen new primary must fail with ErrPartFrozen")

	// (c) Resume Controller and complete Steps 4..7 cleanly with zero lost writes!
	drivePartitionMoveToIdle(t, ctx, tc, ctrl, partP, g2, 2)
	_, err = tc.client.RefreshTable(ctx)
	require.NoError(t, err)

	gotM1, gotV1, err := tc.client.KVGet(ctx, k1)
	require.NoError(t, err)
	require.Equal(t, m1.Version, gotM1.Version)
	require.Equal(t, []byte("before-freeze-1"), gotV1)
	gotM2, gotV2, err := tc.client.KVGet(ctx, k2)
	require.NoError(t, err)
	require.Equal(t, m2.Version, gotM2.Version)
	require.Equal(t, []byte("before-freeze-2"), gotV2)

	// New writes on G2 succeed with strictly increasing Meta.Version!
	m3, err := tc.client.KVSet(ctx, kvstore.SetReq{Key: k3, Value: []byte("after-cutover-3"), TTL: time.Hour})
	require.NoError(t, err)
	require.Greater(t, m3.Version, m2.Version)
	_, gotV3, err := tc.client.KVGet(ctx, k3)
	require.NoError(t, err)
	require.Equal(t, []byte("after-cutover-3"), gotV3)
}

// TestLiveKVPartitionMoveDeadDestinationRecoveries exercises all three dead-
// destination recovery paths on real 6-node RF3 disk-backed pebblepool-kv TCP
// clusters (where G1 and G2 occupy disjoint 3-node RF3 replica sets):
//
//	A. Pre-freeze target death -> CmdPartitionCancelPreFreeze (same epoch)
//	B. Post-freeze target death -> CmdPartitionAbortMigration + Unfreeze + CompleteAbort (epoch+1)
//	C. Post-publish dead target before Step 6 AckActivated -> CmdPartitionRecoverDeadDest + Unfreeze + CompleteAbort (epoch+2)
func TestLiveKVPartitionMoveDeadDestinationRecoveries(t *testing.T) {
	setupDisjointCluster := func(t *testing.T) (
		*kvTestCluster, *Controller, *TransportPartitionMoveClient,
		uint32, uint32, []string, partition.PartitionID,
	) {
		t.Helper()
		tc := newKVTestCluster(t, kvClusterOpts{
			numNodes:           6,
			numKVShards:        2,
			rf:                 3,
			useMemEngine:       false, // real disk-backed pebblepool-kv
			useMemTransport:    false, // real loopback TCP
			reportInterval:     50 * time.Millisecond,
			clientMaxRetries:   30,
			clientRetryBackoff: 15 * time.Millisecond,
		})
		t.Cleanup(tc.close)

		tbl := tc.coord.Table()
		require.Len(t, tbl.KVShardIDs, 2)
		g1, g2 := tbl.KVShardIDs[0], tbl.KVShardIDs[1]
		g1Reps := tbl.Shards[g1].Replicas
		g2Reps := tbl.Shards[g2].Replicas
		require.Len(t, g1Reps, 3)
		require.Len(t, g2Reps, 3)
		for _, id := range g2Reps {
			require.False(t, slices.Contains(g1Reps, id),
				"expected disjoint 3-node sets for G1 (%v) and G2 (%v)", g1Reps, g2Reps)
		}

		// Host Controller on a G1 node so it remains alive when G2's nodes stop.
		ctrlNode := tc.nodes[g1Reps[0]]
		ctrl := NewController(tc.coord, ctrlNode.ControllerConfig(ControllerConfig{
			Clock:         tc.clk,
			NodeDeadAfter: 350 * time.Millisecond,
			PartitionMoveConfig: PartitionMoveConfig{
				FreezeOnlyWhenZeroLag: true,
			},
		}))
		waitForKVGroupsAlive(t, tc, ctrl, g1, g2)
		moveClient := NewTransportPartitionMoveClient(tc.coord.Table, ctrlNode.transport)
		partP := tbl.PartitionsForGroup(g1)[0].PartitionID
		return tc, ctrl, moveClient, g1, g2, slices.Clone(g2Reps), partP
	}

	stopGroupNodes := func(tc *kvTestCluster, nodeIDs []string) {
		for _, id := range nodeIDs {
			tc.stopNode(id)
		}
	}

	t.Run("PreFreezeTargetDeath_CancelPreFreeze", func(t *testing.T) {
		ctx := context.Background()
		tc, ctrl, _, g1, g2, g2Reps, partP := setupDisjointCluster(t)

		keys := findKVKeysForPartition(t, tc.coord.Table(), partP, "prefreeze", 2)
		m1, err := tc.client.KVSet(ctx, kvstore.SetReq{Key: keys[0], Value: []byte("before-cancel"), TTL: time.Hour})
		require.NoError(t, err)

		require.NoError(t, ctrl.StartPartitionMove(ctx, partP, g2))
		// Let Step 1b install snapshot (still pre-freeze, FreezeSent == false).
		require.NoError(t, ctrl.Step(ctx))
		row, ok := tc.coord.Table().Partition(partP)
		require.True(t, ok)
		require.NotNil(t, row.Migration)
		require.False(t, row.Migration.FreezeSent, "must stop target before FreezeSent")

		// Kill all G2 nodes and wait for health check to observe G2 dead.
		stopGroupNodes(tc, g2Reps)
		waitForKVGroupDead(t, tc, ctrl, g2)

		// Controller commits CmdPartitionCancelPreFreeze at the SAME epoch (1)!
		drivePartitionMoveToIdle(t, ctx, tc, ctrl, partP, g1, 1)

		// G1 continues serving live client reads & writes at Epoch 1!
		_, err = tc.client.RefreshTable(ctx)
		require.NoError(t, err)
		gotM1, gotV1, err := tc.client.KVGet(ctx, keys[0])
		require.NoError(t, err)
		require.Equal(t, m1.Version, gotM1.Version)
		require.Equal(t, []byte("before-cancel"), gotV1)

		m2, err := tc.client.KVSet(ctx, kvstore.SetReq{Key: keys[1], Value: []byte("after-cancel"), TTL: time.Hour})
		require.NoError(t, err)
		require.Greater(t, m2.Version, m1.Version)
	})

	t.Run("PostFreezeTargetDeath_AbortAndUnfreeze", func(t *testing.T) {
		ctx := context.Background()
		tc, ctrl, moveClient, g1, g2, g2Reps, partP := setupDisjointCluster(t)

		keys := findKVKeysForPartition(t, tc.coord.Table(), partP, "postfreeze", 2)
		m1, err := tc.client.KVSet(ctx, kvstore.SetReq{Key: keys[0], Value: []byte("before-abort"), TTL: time.Hour})
		require.NoError(t, err)

		require.NoError(t, ctrl.StartPartitionMove(ctx, partP, g2))
		// Drive until G1 is durably frozen (before Step 5 PublishOwner).
		frozenObserved := false
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			require.NoError(t, ctrl.Step(ctx))
			row, ok := tc.coord.Table().Partition(partP)
			require.True(t, ok)
			require.Equal(t, g1, row.OwnerGroupID)
			if row.Migration != nil && row.Migration.FreezeSent {
				st, stErr := moveClient.PartitionStatus(ctx, g1, PartStatusReq{PartitionID: partP})
				if stErr == nil && st.Err.OK() && st.Frozen {
					frozenObserved = true
					break
				}
			}
			time.Sleep(15 * time.Millisecond)
		}
		require.True(t, frozenObserved, "expected G1 to reach durable frozen state before killing target G2")

		// Kill all G2 nodes -> no alternate warm group -> AbortMigration + Unfreeze + CompleteAbort.
		stopGroupNodes(tc, g2Reps)
		waitForKVGroupDead(t, tc, ctrl, g2)

		observedAborting := false
		deadline = time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			_ = ctrl.Step(ctx)
			row, ok := tc.coord.Table().Partition(partP)
			require.True(t, ok)
			if row.Migration != nil && row.Migration.Aborting {
				observedAborting = true
				require.Equal(t, g1, row.OwnerGroupID)
				require.Equal(t, partition.OwnershipEpoch(2), row.OwnershipEpoch)
			}
			if row.Migration == nil && row.OwnerGroupID == g1 && row.OwnerActivated {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		require.True(t, observedAborting, "expected CmdPartitionAbortMigration (Aborting=true, Epoch=2)")

		finalRow, ok := tc.coord.Table().Partition(partP)
		require.True(t, ok)
		require.Nil(t, finalRow.Migration)
		require.Equal(t, g1, finalRow.OwnerGroupID)
		require.Equal(t, partition.OwnershipEpoch(2), finalRow.OwnershipEpoch)
		require.True(t, finalRow.OwnerActivated)

		// Verify G1 resumed serving live client reads & writes at Epoch 2 with zero lost writes.
		_, err = tc.client.RefreshTable(ctx)
		require.NoError(t, err)
		gotM1, gotV1, err := tc.client.KVGet(ctx, keys[0])
		require.NoError(t, err)
		require.Equal(t, m1.Version, gotM1.Version)
		require.Equal(t, []byte("before-abort"), gotV1)

		m2, err := tc.client.KVSet(ctx, kvstore.SetReq{Key: keys[1], Value: []byte("after-abort-ep2"), TTL: time.Hour})
		require.NoError(t, err)
		require.Greater(t, m2.Version, m1.Version)
	})

	t.Run("PostPublishDeadTarget_RecoverDeadDest", func(t *testing.T) {
		ctx := context.Background()
		tc, ctrl, _, g1, g2, g2Reps, partP := setupDisjointCluster(t)

		keys := findKVKeysForPartition(t, tc.coord.Table(), partP, "postpub", 2)
		m1, err := tc.client.KVSet(ctx, kvstore.SetReq{Key: keys[0], Value: []byte("before-recover"), TTL: time.Hour})
		require.NoError(t, err)

		require.NoError(t, ctrl.StartPartitionMove(ctx, partP, g2))
		// Step strictly until Step 5 CmdPartitionPublishOwner commits (before Step 6 AckActivated).
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			require.NoError(t, ctrl.Step(ctx))
			row, ok := tc.coord.Table().Partition(partP)
			require.True(t, ok)
			if row.OwnerGroupID == g2 && !row.OwnerActivated {
				require.Equal(t, partition.OwnershipEpoch(2), row.OwnershipEpoch)
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		pubRow, ok := tc.coord.Table().Partition(partP)
		require.True(t, ok)
		require.Equal(t, g2, pubRow.OwnerGroupID)
		require.False(t, pubRow.OwnerActivated, "must stop target before Step 6 AckActivated")

		// Kill all G2 nodes right after Step 5 PublishOwner!
		stopGroupNodes(tc, g2Reps)
		waitForKVGroupDead(t, tc, ctrl, g2)

		// Controller commits CmdPartitionRecoverDeadDest (Owner=G1, Epoch=3) +
		// UnfreezePartition(G1) + CmdPartitionCompleteAbort!
		observedRecover := false
		deadline = time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			_ = ctrl.Step(ctx)
			row, ok := tc.coord.Table().Partition(partP)
			require.True(t, ok)
			if row.Migration != nil && row.Migration.Aborting {
				observedRecover = true
				require.Equal(t, g1, row.OwnerGroupID)
				require.Equal(t, partition.OwnershipEpoch(3), row.OwnershipEpoch)
			}
			if row.Migration == nil && row.OwnerGroupID == g1 && row.OwnerActivated {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		require.True(t, observedRecover, "expected CmdPartitionRecoverDeadDest (Owner=G1, Epoch=3, Aborting=true)")

		finalRow, ok := tc.coord.Table().Partition(partP)
		require.True(t, ok)
		require.Nil(t, finalRow.Migration)
		require.Equal(t, g1, finalRow.OwnerGroupID)
		require.Equal(t, partition.OwnershipEpoch(3), finalRow.OwnershipEpoch)
		require.True(t, finalRow.OwnerActivated)

		// Verify G1 resumed serving live client reads & writes at Epoch 3 with zero lost writes.
		_, err = tc.client.RefreshTable(ctx)
		require.NoError(t, err)
		gotM1, gotV1, err := tc.client.KVGet(ctx, keys[0])
		require.NoError(t, err)
		require.Equal(t, m1.Version, gotM1.Version)
		require.Equal(t, []byte("before-recover"), gotV1)

		m2, err := tc.client.KVSet(ctx, kvstore.SetReq{Key: keys[1], Value: []byte("after-recover-ep3"), TTL: time.Hour})
		require.NoError(t, err)
		require.Greater(t, m2.Version, m1.Version)
	})
}

// TestLiveKVPartitionMovePausedApplierLag pauses the background applier
// (PauseAndDrainApply) on destination G2 right around Step 6 ActivatePartition,
// commits live client writes on G2 while background Apply lags behind, resumes
// the applier, and verifies partSeq never regresses, all writes apply cleanly,
// and subsequent writes continue with strictly monotonic Meta.Version.
func TestLiveKVPartitionMovePausedApplierLag(t *testing.T) {
	ctx := context.Background()
	tc := newKVTestCluster(t, kvClusterOpts{
		numNodes:           3,
		numKVShards:        2,
		rf:                 3,
		useMemEngine:       false, // real disk-backed pebblepool-kv
		useMemTransport:    false, // real loopback TCP
		clientMaxRetries:   30,
		clientRetryBackoff: 15 * time.Millisecond,
	})
	defer tc.close()

	tbl := tc.coord.Table()
	require.Len(t, tbl.KVShardIDs, 2)
	g1, g2 := tbl.KVShardIDs[0], tbl.KVShardIDs[1]
	partP := tbl.PartitionsForGroup(g1)[0].PartitionID

	keys := findKVKeysForPartition(t, tbl, partP, "lag", 5)
	k1, k2, k3, k4, k5 := keys[0], keys[1], keys[2], keys[3], keys[4]
	listKey := findKVListKeyForPartition(t, tbl, partP, "laglist")

	m1, err := tc.client.KVSet(ctx, kvstore.SetReq{Key: k1, Value: []byte("pre-1"), TTL: time.Hour})
	require.NoError(t, err)
	m2, err := tc.client.KVSet(ctx, kvstore.SetReq{Key: k2, Value: []byte("pre-2"), TTL: time.Hour})
	require.NoError(t, err)

	ctrlNode := tc.nodes[tc.nodeOrder[0]]
	ctrl := NewController(tc.coord, ctrlNode.ControllerConfig(ControllerConfig{
		Clock: tc.clk,
		PartitionMoveConfig: PartitionMoveConfig{
			MaxFreezeTailGap: 32,
		},
	}))
	waitForKVGroupsAlive(t, tc, ctrl, g1, g2)

	// Drive migration strictly to Step 5 CmdPartitionPublishOwner (before Step 6 ActivatePartition).
	require.NoError(t, ctrl.StartPartitionMove(ctx, partP, g2))
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		require.NoError(t, ctrl.Step(ctx))
		row, ok := tc.coord.Table().Partition(partP)
		require.True(t, ok)
		if row.OwnerGroupID == g2 && !row.OwnerActivated {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	pubTbl := tc.coord.Table()
	pubRow, ok := pubTbl.Partition(partP)
	require.True(t, ok)
	require.Equal(t, g2, pubRow.OwnerGroupID)
	require.False(t, pubRow.OwnerActivated)

	// Pause background applier on destination G2's primary BEFORE Step 6 ActivatePartition!
	g2PrimaryID := pubTbl.Shards[g2].Primary
	g2PrimaryKV := tc.nodes[g2PrimaryID].KVGroup(g2)
	require.NotNil(t, g2PrimaryKV)
	g2PrimaryKV.rt.PauseAndDrainApply()
	resumed := false
	defer func() {
		if !resumed {
			g2PrimaryKV.rt.ResumeApply()
		}
	}()

	appliedBeforePause := g2PrimaryKV.EngineAppliedLSN()

	// Step 6: ActivatePartition + CmdPartitionAckActivated commits while applier is paused!
	require.NoError(t, ctrl.Step(ctx))
	ackTbl := tc.coord.Table()
	ackRow, ok := ackTbl.Partition(partP)
	require.True(t, ok)
	require.Equal(t, g2, ackRow.OwnerGroupID)
	require.True(t, ackRow.OwnerActivated)
	waitForNodesReconciledVersion(t, tc, ackTbl.Version)
	_, err = tc.client.RefreshTable(ctx)
	require.NoError(t, err)

	g2Part := g2PrimaryKV.partition(partP)
	require.NotNil(t, g2Part)
	seqAfterActivate := g2Part.tbl.LastPartitionSeq()
	require.GreaterOrEqual(t, seqAfterActivate, partition.PartitionSeq(2))

	// Commit live client writes on G2 while background applier is STILL paused!
	m3, err := tc.client.KVSet(ctx, kvstore.SetReq{Key: k3, Value: []byte("lag-write-3"), TTL: time.Hour})
	require.NoError(t, err)
	require.Greater(t, m3.Version, m2.Version)
	seqAfter3 := g2Part.tbl.LastPartitionSeq()
	require.Greater(t, seqAfter3, seqAfterActivate, "partSeq must strictly advance under paused applier")

	m4, err := tc.client.KVSet(ctx, kvstore.SetReq{Key: k4, Value: []byte("lag-write-4"), TTL: time.Hour})
	require.NoError(t, err)
	require.Greater(t, m4.Version, m3.Version)
	seqAfter4 := g2Part.tbl.LastPartitionSeq()
	require.Greater(t, seqAfter4, seqAfter3)

	pushed, err := tc.client.KVListPush(ctx, kvstore.PushReq{
		Key:  listKey,
		Item: kvstore.Item{ID: "lag-item-1", Value: []byte("lag-list-val")},
		TTL:  time.Hour,
	})
	require.NoError(t, err)
	require.True(t, pushed)
	seqBeforeResume := g2Part.tbl.LastPartitionSeq()
	require.Greater(t, seqBeforeResume, seqAfter4)

	// Confirm background engine apply truly lagged behind CommittedLSN while paused!
	require.Equal(t, appliedBeforePause, g2PrimaryKV.EngineAppliedLSN(),
		"EngineAppliedLSN must stay paused while PauseAndDrainApply is held")
	require.Greater(t, g2PrimaryKV.CommittedLSN(), g2PrimaryKV.EngineAppliedLSN())

	// Overlay reads must still serve every committed write while applier is paused.
	_, got3Paused, err := tc.client.KVGet(ctx, k3)
	require.NoError(t, err)
	require.Equal(t, []byte("lag-write-3"), got3Paused)

	// Resume applier and drain all lagged apply entries (including kvPartOpActivate + writes).
	g2PrimaryKV.rt.ResumeApply()
	resumed = true
	require.NoError(t, g2PrimaryKV.FlushPendingReplicatedContext(ctx))
	require.GreaterOrEqual(t, g2PrimaryKV.EngineAppliedLSN(), g2PrimaryKV.CommittedLSN())

	// partSeq MUST NOT regress after lagged Apply completes!
	require.Equal(t, seqBeforeResume, g2Part.tbl.LastPartitionSeq(),
		"lagged Apply must NEVER regress partSeq backwards")

	// Complete Step 7 (ReclaimPartition on G1 -> idle).
	drivePartitionMoveToIdle(t, ctx, tc, ctrl, partP, g2, 2)

	// Subsequent writes succeed with strictly monotonic versions and all data intact!
	m5, err := tc.client.KVSet(ctx, kvstore.SetReq{Key: k5, Value: []byte("post-resume-5"), TTL: time.Hour})
	require.NoError(t, err)
	require.Greater(t, m5.Version, m4.Version)
	require.Greater(t, g2Part.tbl.LastPartitionSeq(), seqBeforeResume)

	for _, tcKV := range []struct {
		key kvstore.Key
		val string
		ver uint64
	}{
		{k1, "pre-1", m1.Version},
		{k2, "pre-2", m2.Version},
		{k3, "lag-write-3", m3.Version},
		{k4, "lag-write-4", m4.Version},
		{k5, "post-resume-5", m5.Version},
	} {
		gotMeta, gotVal, gErr := tc.client.KVGet(ctx, tcKV.key)
		require.NoError(t, gErr)
		require.Equal(t, tcKV.ver, gotMeta.Version)
		require.Equal(t, []byte(tcKV.val), gotVal)
	}
	items, err := tc.client.KVListPeek(ctx, listKey, 10, math.MaxUint64)
	require.NoError(t, err)
	require.Len(t, items, 1)
	require.Equal(t, "lag-item-1", items[0].ID)
	require.Equal(t, []byte("lag-list-val"), items[0].Value)
}

// TestLivePartitionMoveHotWritersDefaultConfig verifies that an RF3 disk-backed
// live partition migration (forward G1 -> G2 and bounce-back G2 -> G1) using
// default PartitionMoveConfig{} (NOT FreezeOnlyWhenZeroLag) and default
// Controller.StepInterval (250ms) completes cleanly under continuous high-rate
// concurrent writes with 0 client errors, 0 version regressions, and 0 lost
// committed writes.
func TestLivePartitionMoveHotWritersDefaultConfig(t *testing.T) {
	ctx := context.Background()
	tc := newKVTestCluster(t, kvClusterOpts{
		numNodes:           3,
		numKVShards:        2,
		rf:                 3,
		useMemEngine:       false, // real disk-backed pebblepool-kv
		useMemTransport:    false, // real loopback TCP
		clientMaxRetries:   60,
		clientRetryBackoff: 15 * time.Millisecond,
	})
	defer tc.close()

	tbl := tc.coord.Table()
	require.Len(t, tbl.KVShardIDs, 2)
	g1, g2 := tbl.KVShardIDs[0], tbl.KVShardIDs[1]
	partP := tbl.PartitionsForGroup(g1)[0].PartitionID

	const numWriters = 8
	keys := findKVKeysForPartition(t, tbl, partP, "hotdefault", numWriters)

	// Explicitly use default PartitionMoveConfig{} and default StepInterval (250ms),
	// matching the production AWS Spot configuration where the old Step 2
	// lagBefore > 16 check livelocked above 64 writes/s.
	ctrlNode := tc.nodes[tc.nodeOrder[0]]
	ctrl := NewController(tc.coord, ctrlNode.ControllerConfig(ControllerConfig{
		Clock:               tc.clk,
		PartitionMoveConfig: PartitionMoveConfig{},
	}))
	waitForKVGroupsAlive(t, tc, ctrl, g1, g2)
	ctrl.Start(ctx)
	defer ctrl.Stop()

	type finalWrite struct {
		key kvstore.Key
		val []byte
		ver uint64
	}
	var (
		errMu          sync.Mutex
		workerErrs     []string
		finalMu        sync.Mutex
		finals         = make([]finalWrite, numWriters)
		totalWrites    atomic.Int64
		verRegressions atomic.Int64
	)
	recordErr := func(format string, args ...any) {
		errMu.Lock()
		workerErrs = append(workerErrs, fmt.Sprintf(format, args...))
		errMu.Unlock()
	}

	stopCh := make(chan struct{})
	var wg sync.WaitGroup
	for i := range numWriters {
		wIdx := i
		key := keys[i]
		wg.Add(1)
		go func() {
			defer wg.Done()
			var (
				step    int
				lastVer uint64
				lastVal []byte
			)
			for {
				select {
				case <-stopCh:
					finalMu.Lock()
					finals[wIdx] = finalWrite{key: key, val: lastVal, ver: lastVer}
					finalMu.Unlock()
					return
				default:
				}
				step++
				val := []byte(fmt.Sprintf("hot-w%d-s%d", wIdx, step))
				meta, err := tc.client.KVSet(ctx, kvstore.SetReq{
					Key:   key,
					Value: val,
					TTL:   time.Hour,
				})
				if err != nil {
					recordErr("writer[%d] step %d KVSet failed: %v", wIdx, step, err)
					return
				}
				if meta.Version <= lastVer {
					verRegressions.Add(1)
				}
				lastVer = meta.Version
				lastVal = val
				totalWrites.Add(1)
			}
		}()
	}

	// Ensure hot writers are actively pushing sustained write traffic before Hop 1.
	kvClusterWaitUntil(t, 10*time.Second, "hot writers warm up", func() bool {
		return totalWrites.Load() >= 150
	})

	waitMoveIdle := func(wantOwner uint32, wantEpoch partition.OwnershipEpoch) {
		t.Helper()
		kvClusterWaitUntil(t, 30*time.Second, fmt.Sprintf("partition %d reaches owner=%d epoch=%d", partP, wantOwner, wantEpoch), func() bool {
			row, ok := tc.coord.Table().Partition(partP)
			return ok && row.Migration == nil && row.OwnerGroupID == wantOwner && row.OwnerActivated && row.OwnershipEpoch == wantEpoch
		})
	}

	// Hop 1: G1 -> G2 (Epoch 1 -> 2) under sustained concurrent writes.
	require.NoError(t, ctrl.StartPartitionMove(ctx, partP, g2))
	waitMoveIdle(g2, 2)

	writesAfterHop1 := totalWrites.Load()
	kvClusterWaitUntil(t, 10*time.Second, "sustained hot writes on G2 before bounce-back", func() bool {
		return totalWrites.Load() >= writesAfterHop1+100
	})

	// Hop 2 (bounce-back): G2 -> G1 (Epoch 2 -> 3) under sustained concurrent writes.
	require.NoError(t, ctrl.StartPartitionMove(ctx, partP, g1))
	waitMoveIdle(g1, 3)

	writesAfterHop2 := totalWrites.Load()
	kvClusterWaitUntil(t, 10*time.Second, "post-bounce-back hot writes on G1", func() bool {
		return totalWrites.Load() >= writesAfterHop2+50
	})

	close(stopCh)
	wg.Wait()

	require.Empty(t, workerErrs, "expected 0 client errors across both live hops: %v", workerErrs)
	require.Zero(t, verRegressions.Load(), "expected 0 version regressions across both live hops")
	require.GreaterOrEqual(t, totalWrites.Load(), int64(300))
	t.Logf("live RF3 default-config G1->G2->G1 completed under hot writers: totalWrites=%d", totalWrites.Load())

	finalTbl := tc.coord.Table()
	finalRow, ok := finalTbl.Partition(partP)
	require.True(t, ok)
	require.Nil(t, finalRow.Migration)
	require.Equal(t, g1, finalRow.OwnerGroupID)
	require.Equal(t, partition.OwnershipEpoch(3), finalRow.OwnershipEpoch)
	require.True(t, finalRow.OwnerActivated)
	require.Len(t, finalTbl.Shards[g1].InSync, 3)
	require.Len(t, finalTbl.Shards[g2].InSync, 3)

	// Read back every writer's final committed value and version: 0 lost writes.
	_, err := tc.client.RefreshTable(ctx)
	require.NoError(t, err)
	for i, fw := range finals {
		require.Greater(t, fw.ver, uint64(0), "writer %d must have committed writes", i)
		gotMeta, gotVal, gErr := tc.client.KVGet(ctx, fw.key)
		require.NoError(t, gErr)
		require.Equal(t, fw.ver, gotMeta.Version, "writer %d version mismatch", i)
		require.Equal(t, fw.val, gotVal, "writer %d value mismatch", i)
	}
}
