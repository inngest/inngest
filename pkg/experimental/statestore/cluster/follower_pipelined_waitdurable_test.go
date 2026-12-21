package cluster

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// followerSyncGateFS wraps a sys.FileStore to deterministically intercept,
// delay, fail, and count Fdatasync calls in follower replication tests.
type followerSyncGateFS struct {
	sys.FileStore

	mu          sync.Mutex
	fdatasyncs  atomic.Int64
	syncDelay   time.Duration
	gateOnce    bool
	gateArmed   bool
	enteredCh   chan struct{}
	releaseCh   chan struct{}
	failNextErr error
}

func newFollowerSyncGateFS(base sys.FileStore) *followerSyncGateFS {
	return &followerSyncGateFS{FileStore: base}
}

func (g *followerSyncGateFS) ArmGateOnce() (entered <-chan struct{}, release func()) {
	g.mu.Lock()
	g.gateOnce = true
	g.gateArmed = true
	g.enteredCh = make(chan struct{})
	g.releaseCh = make(chan struct{})
	entered = g.enteredCh
	rel := g.releaseCh
	g.mu.Unlock()
	var once sync.Once
	return entered, func() { once.Do(func() { close(rel) }) }
}

func (g *followerSyncGateFS) FailNextSync(err error) {
	g.mu.Lock()
	g.failNextErr = err
	g.mu.Unlock()
}

func (g *followerSyncGateFS) Open(name string) (sys.File, error) {
	f, err := g.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &followerSyncGateFile{File: f, g: g}, nil
}

type followerSyncGateFile struct {
	sys.File
	g *followerSyncGateFS
}

func (f *followerSyncGateFile) Fdatasync() error {
	f.g.fdatasyncs.Add(1)
	f.g.mu.Lock()
	var (
		entered chan struct{}
		release chan struct{}
		failErr error
		delay   = f.g.syncDelay
	)
	if f.g.gateArmed {
		entered = f.g.enteredCh
		release = f.g.releaseCh
		if f.g.gateOnce {
			f.g.gateArmed = false
		}
	}
	if f.g.failNextErr != nil {
		failErr = f.g.failNextErr
		f.g.failNextErr = nil
	}
	f.g.mu.Unlock()

	if entered != nil {
		close(entered)
		<-release
	}
	if delay > 0 {
		time.Sleep(delay)
	}
	if failErr != nil {
		return failErr
	}
	return f.File.Fdatasync()
}

func makeKVReplBatch(shardID uint32, term uint64, startLSN uint64, prevHash uint64, count int, valSize int, leaderCommit uint64, pipelined bool) (ReplBatchMsg, uint64) {
	recs := make([]wal.Record, count)
	h := prevHash
	val := makeDeterministicVal(valSize, byte(term))
	partID := defaultKVPartitionIDForGroup(shardID)
	for i := 0; i < count; i++ {
		lsn := startLSN + uint64(i)
		k := makeKVTestKey("ns", fmt.Sprintf("k-%d-%d", term, lsn))
		mutPayload := kvengine.AppendMutation(nil, kvengine.Mutation{
			Op:    kvengine.OpPut,
			Key:   k,
			Value: val,
		})
		payload, err := partition.EncodeEnvelope(partition.MutationEnvelope{
			PartitionID:    partID,
			OwnershipEpoch: 1,
			FirstSeq:       partition.PartitionSeq(lsn),
			BatchCount:     1,
			Payload:        mutPayload,
		})
		if err != nil {
			panic(err)
		}
		h = wal.NextPrefixHash(h, term, lsn, wal.RecPartitionBatch, payload)
		recs[i] = wal.Record{
			Type:       wal.RecPartitionBatch,
			ShardID:    shardID,
			Term:       term,
			LSN:        lsn,
			PrefixHash: h,
			Payload:    payload,
		}
	}
	return ReplBatchMsg{
		ShardID:            shardID,
		Epoch:              1,
		Term:               term,
		PrevLSN:            startLSN - 1,
		PrevPrefixHash:     prevHash,
		LeaderCommittedLSN: leaderCommit,
		Records:            recs,
		Pipelined:          pipelined,
	}, h
}

func openGatedKVFollower(t testing.TB, shardID uint32, overlayBytes int64) (*Follower, *KVGroup, *wal.WAL, *followerSyncGateFS) {
	t.Helper()
	clk := sys.NewRealClock()
	gateFS := newFollowerSyncGateFS(sim.NewSimFS(sim.NewRand(uint64(shardID) + 7701)))
	w, err := wal.Open(gateFS,
		wal.WithClock(clk),
		wal.WithPerShardLSN(true),
		wal.WithSegmentBytes(32<<20),
	)
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	memPool, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
	require.NoError(t, err)
	sh, err := OpenKVGroup(KVGroupConfig{
		GroupID:          shardID,
		Clock:            clk,
		WALCoord:         coord,
		WAL:              w,
		MemDB:            memPool.DBForGroup(shardID),
		OverlayBytes:     overlayBytes,
		CommitTracking:   true,
		DeferEngineApply: true,
	})
	require.NoError(t, err)
	sh.UnfenceFollower(1)

	f := NewFollower(shardID, sh, clk)
	f.SetWAL(w)
	require.NotNil(t, f.stagedStore, "KVGroup must implement stagedFollowerStore")

	t.Cleanup(func() {
		if !sh.Runtime().Closed() {
			_ = sh.Close()
		}
		_ = memPool.Close()
		_ = w.Close()
	})
	return f, sh, w, gateFS
}

func TestAllProductionShardKindsImplementStagedFollowerStore(t *testing.T) {
	var (
		_ stagedFollowerStore = (*QueueShard)(nil)
		_ stagedFollowerStore = (*KVGroup)(nil)
		_ stagedFollowerStore = (*IdemStore)(nil)
		_ stagedFollowerStore = (*engine.Engine)(nil)
	)
}

func TestFollowerPipelinedWaitDurableCoalescesFsyncs(t *testing.T) {
	f, _, w, gateFS := openGatedKVFollower(t, 11, 8<<20)

	const numBatches = 5
	const recsPerBatch = 3
	batches := make([]ReplBatchMsg, numBatches)
	var prevHash uint64
	for i := 0; i < numBatches; i++ {
		startLSN := uint64(i*recsPerBatch + 1)
		batches[i], prevHash = makeKVReplBatch(11, 1, startLSN, prevHash, recsPerBatch, 64, startLSN+recsPerBatch-1, i > 0)
	}
	finalLSN := uint64(numBatches * recsPerBatch)

	syncsBefore := gateFS.fdatasyncs.Load()
	entered, release := gateFS.ArmGateOnce()

	acks := make([]ReplAckMsg, numBatches)
	var wg sync.WaitGroup

	// Launch B1; wait until it is blocked inside Fdatasync #1.
	wg.Add(1)
	go func() {
		defer wg.Done()
		acks[0] = f.HandleBatchWithToken(context.Background(), batches[0], 0)
	}()
	<-entered

	// While B1 is blocked in WaitDurable (Fdatasync #1), durableLSN MUST still
	// be 0, and B2..B5 MUST enter StageReplicated without blocking on B1's fsync.
	_, durBefore, _, _ := f.State()
	require.Equal(t, uint64(0), durBefore, "durableLSN must never advance before WaitDurable")
	_, repDur, _, _, _, _ := f.ReportStats()
	require.Equal(t, uint64(0), repDur, "ReportStats must never advertise unsynced LSN")

	for i := 1; i < numBatches; i++ {
		idx := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			acks[idx] = f.HandleBatchWithToken(context.Background(), batches[idx], 0)
		}()
		// Wait deterministically for batch idx to stage in WAL while B1 is STILL
		// blocked in Fdatasync #1!
		wantStaged := uint64((idx + 1) * recsPerBatch)
		require.Eventually(t, func() bool {
			return w.ShardStagedLSN(11) >= wantStaged
		}, 2*time.Second, time.Millisecond, "batch %d failed to stage while B1 blocked in Fdatasync", idx)
	}

	// All 5 batches are staged in WAL while durableLSN is STILL 0!
	require.Equal(t, finalLSN, w.ShardStagedLSN(11))
	require.Equal(t, uint64(0), w.ShardDurableLSN(11))
	_, durStillZero, _, _ := f.State()
	require.Equal(t, uint64(0), durStillZero)

	// Release Fdatasync #1; B2..B5 coalesce into ONE Fdatasync #2!
	release()
	wg.Wait()

	for i, ack := range acks {
		require.True(t, ack.OK, "batch %d failed: %+v", i, ack)
		require.GreaterOrEqual(t, ack.DurableLSN, uint64((i+1)*recsPerBatch))
	}
	_, durAfter, _, hashAfter := f.State()
	require.Equal(t, finalLSN, durAfter)
	require.Equal(t, prevHash, hashAfter)
	require.Equal(t, int64(2), gateFS.fdatasyncs.Load()-syncsBefore,
		"5 pipelined batches must coalesce into 2 fsyncs (1 for B1 + 1 shared for B2..B5)")

	// Verify recentAnchors preserved every LSN in strictly ascending order.
	f.mu.Lock()
	require.Equal(t, 0, f.inFlightDurable)
	require.Empty(t, f.inFlightBatches)
	require.Len(t, f.recentAnchors, int(finalLSN))
	for i, anc := range f.recentAnchors {
		require.Equal(t, uint64(i+1), anc.LSN)
	}
	f.mu.Unlock()
}

func TestFollowerPipelinedWaitDurableQueueShardCoalescesFsyncs(t *testing.T) {
	clk := sys.NewRealClock()
	gateFS := newFollowerSyncGateFS(sim.NewSimFS(sim.NewRand(8801)))
	w, err := wal.Open(gateFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(32<<20))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	coldFS := sim.NewSimFS(sim.NewRand(8802))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	coldStore, err := coldqueue.Open(coldqueue.Options{
		FS:                    coldFS,
		Clock:                 clk,
		SyncIO:                true,
		PromoteThresholdBytes: 64 << 10,
		MaxStagingBytes:       256 << 10,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = coldStore.Close() })

	qs, err := OpenQueueShard(QueueShardConfig{
		ShardID:                 21,
		VShard:                  coldqueue.VShardID(21),
		Clock:                   clk,
		WALCoord:                coord,
		ColdStore:               coldStore,
		ColdIndex:               queueengine.NewMemColdIndex(),
		StartFenced:             true,
		CommitTracking:          true,
		DeferApply:              true,
		OverlayBytes:            4 << 20,
		MaxKHot:                 16,
		MinKHot:                 4,
		L0SlotMaxBytes:          1024,
		DefaultProvisionalTTLMS: 2000,
		DefaultLeaseTTLMS:       5000,
	})
	require.NoError(t, err)
	qs.UnfenceFollower(1)
	t.Cleanup(func() {
		_ = qs.Close()
		_ = w.Close()
	})

	f := NewFollower(21, qs, clk)
	f.SetWAL(w)
	require.NotNil(t, f.stagedStore)

	// Build 4 contiguous QueueShard enqueue batches.
	ptr := queueTestPtr(7, 21, 2101)
	nowMS := clk.NowMS()
	body := makeDeterministicVal(128, 7)
	makeQueueBatch := func(startLSN uint64, prevHash uint64, count int, pipelined bool) (ReplBatchMsg, uint64) {
		recs := make([]wal.Record, count)
		h := prevHash
		for i := 0; i < count; i++ {
			lsn := startLSN + uint64(i)
			r := queueTestEnqueueRecord(21, 1, lsn, h, ptr,
				fmt.Sprintf("q-pipe-%d", lsn), queueTestGroupID(lsn),
				nowMS+int64(lsn), nowMS, body)
			h = r.PrefixHash
			recs[i] = r
		}
		return ReplBatchMsg{
			ShardID:            21,
			Epoch:              1,
			Term:               1,
			PrevLSN:            startLSN - 1,
			PrevPrefixHash:     prevHash,
			LeaderCommittedLSN: startLSN + uint64(count) - 1,
			Records:            recs,
			Pipelined:          pipelined,
		}, h
	}

	b1, h1 := makeQueueBatch(1, 0, 2, false)
	b2, h2 := makeQueueBatch(3, h1, 2, true)
	b3, h3 := makeQueueBatch(5, h2, 2, true)
	b4, _ := makeQueueBatch(7, h3, 2, true)

	syncsBefore := gateFS.fdatasyncs.Load()
	entered, release := gateFS.ArmGateOnce()
	defer release()

	acks := make([]ReplAckMsg, 4)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		acks[0] = f.HandleBatchWithToken(context.Background(), b1, 0)
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("B1 did not enter Fdatasync")
	}

	for i, batch := range []ReplBatchMsg{b2, b3, b4} {
		idx := i + 1
		b := batch
		wg.Add(1)
		go func() {
			defer wg.Done()
			acks[idx] = f.HandleBatchWithToken(context.Background(), b, 0)
		}()
		wantStaged := uint64((idx + 1) * 2)
		require.Eventually(t, func() bool {
			return w.ShardStagedLSN(21) >= wantStaged
		}, 2*time.Second, time.Millisecond)
	}

	release()
	wg.Wait()

	for i, ack := range acks {
		require.True(t, ack.OK, "queue batch %d failed: %+v", i, ack)
	}
	require.Equal(t, uint64(8), w.ShardDurableLSN(21))
	require.Equal(t, int64(2), gateFS.fdatasyncs.Load()-syncsBefore)
}

func TestFollowerPipelinedWaitDurableOutOfOrderReorderWakesOnStage(t *testing.T) {
	f, _, w, gateFS := openGatedKVFollower(t, 12, 8<<20)

	b1, h1 := makeKVReplBatch(12, 1, 1, 0, 3, 64, 3, false)
	b2, h2 := makeKVReplBatch(12, 1, 4, h1, 3, 64, 6, true)
	b3, _ := makeKVReplBatch(12, 1, 7, h2, 3, 64, 9, true)

	syncsBefore := gateFS.fdatasyncs.Load()
	entered, release := gateFS.ArmGateOnce()

	var (
		ack1, ack2, ack3 ReplAckMsg
		wg               sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		ack1 = f.HandleBatchWithToken(context.Background(), b1, 0)
	}()
	<-entered

	// Send B3 BEFORE B2 while B1 is blocked in Fdatasync #1; B3 parks in waitForReorderLocked.
	wg.Add(1)
	go func() {
		defer wg.Done()
		ack3 = f.HandleBatchWithToken(context.Background(), b3, 0)
	}()
	time.Sleep(5 * time.Millisecond)

	// Send B2; B2 stages 4..6 and wakes B3 IMMEDIATELY (before B1's Fdatasync completes!),
	// so B3 stages 7..9 into the SAME pending WAL batch!
	wg.Add(1)
	go func() {
		defer wg.Done()
		ack2 = f.HandleBatchWithToken(context.Background(), b2, 0)
	}()

	require.Eventually(t, func() bool {
		return w.ShardStagedLSN(12) == 9
	}, 2*time.Second, time.Millisecond, "B3 must wake on B2's stage and stage 7..9 while B1 is still in Fdatasync")
	require.Equal(t, uint64(0), w.ShardDurableLSN(12))

	release()
	wg.Wait()

	require.True(t, ack1.OK, "ack1: %+v", ack1)
	require.True(t, ack2.OK, "ack2: %+v", ack2)
	require.True(t, ack3.OK, "ack3: %+v", ack3)
	require.Equal(t, uint64(9), w.ShardDurableLSN(12))
	require.Equal(t, int64(2), gateFS.fdatasyncs.Load()-syncsBefore)
}

func TestFollowerPipelinedWaitDurableErrorAndBarrierRecovery(t *testing.T) {
	f, _, w, gateFS := openGatedKVFollower(t, 13, 8<<20)

	b1, h1 := makeKVReplBatch(13, 1, 1, 0, 2, 64, 2, false)
	b2, _ := makeKVReplBatch(13, 1, 3, h1, 2, 64, 4, true)

	entered, release := gateFS.ArmGateOnce()
	gateFS.FailNextSync(errors.New("simulated NVMe EIO"))

	var (
		ack1, ack2 ReplAckMsg
		wg         sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		ack1 = f.HandleBatchWithToken(context.Background(), b1, 0)
	}()
	<-entered

	wg.Add(1)
	go func() {
		defer wg.Done()
		ack2 = f.HandleBatchWithToken(context.Background(), b2, 0)
	}()
	require.Eventually(t, func() bool {
		return w.ShardStagedLSN(13) == 4
	}, 2*time.Second, time.Millisecond)

	release()
	wg.Wait()

	require.False(t, ack1.OK)
	require.False(t, ack2.OK)
	_, dur, _, _ := f.State()
	require.Equal(t, uint64(0), dur, "failed WaitDurable must never advance durableLSN")
	f.mu.Lock()
	require.Equal(t, 0, f.inFlightDurable)
	require.False(t, f.inFlightWaitFailed)
	f.mu.Unlock()
}

func TestFollowerPipelinedWaitDurableBarrierSerialization(t *testing.T) {
	t.Run("truncation waits for in-flight WaitDurable", func(t *testing.T) {
		f, _, _, gateFS := openGatedKVFollower(t, 14, 8<<20)
		// Seed committed LSN 1..2 first (uncommitted LSN 3..4 will be in-flight).
		b0, h0 := makeKVReplBatch(14, 1, 1, 0, 2, 64, 2, false)
		ack0 := f.HandleBatch(b0)
		require.True(t, ack0.OK)

		b1, _ := makeKVReplBatch(14, 1, 3, h0, 2, 64, 2, false)
		entered, release := gateFS.ArmGateOnce()
		b1Done := make(chan ReplAckMsg, 1)
		go func() { b1Done <- f.HandleBatch(b1) }()
		<-entered

		// Term 2 truncation back to LSN 2 arrives while B1 is blocked in Fdatasync.
		bTrunc, hTrunc := makeKVReplBatch(14, 2, 3, h0, 2, 64, 2, false)
		bTrunc.TruncateToLSN = 2
		bTrunc.TruncateToTerm = 1
		bTrunc.TruncateToHash = h0
		truncDone := make(chan ReplAckMsg, 1)
		go func() { truncDone <- f.HandleBatch(bTrunc) }()

		// Truncation MUST NOT complete while B1 is in Fdatasync.
		select {
		case ack := <-truncDone:
			t.Fatalf("truncation completed while B1 was still in WaitDurable: %+v", ack)
		case <-time.After(15 * time.Millisecond):
		}

		release()
		ack1 := <-b1Done
		require.True(t, ack1.OK, "ack1: %+v", ack1)
		ackT := <-truncDone
		require.True(t, ackT.OK, "ackT: %+v", ackT)
		lastTerm, dur, _, ph := f.State()
		require.Equal(t, uint64(2), lastTerm)
		require.Equal(t, uint64(4), dur)
		require.Equal(t, hTrunc, ph)
	})

	t.Run("term change waits for in-flight WaitDurable", func(t *testing.T) {
		f, _, _, gateFS := openGatedKVFollower(t, 15, 8<<20)
		b1, h1 := makeKVReplBatch(15, 1, 1, 0, 2, 64, 2, false)
		entered, release := gateFS.ArmGateOnce()
		b1Done := make(chan ReplAckMsg, 1)
		go func() { b1Done <- f.HandleBatch(b1) }()
		<-entered

		b2, h2 := makeKVReplBatch(15, 2, 3, h1, 2, 64, 4, false)
		b2Done := make(chan ReplAckMsg, 1)
		go func() { b2Done <- f.HandleBatch(b2) }()

		select {
		case ack := <-b2Done:
			t.Fatalf("term-2 batch bypassed barrier while term-1 batch was in WaitDurable: %+v", ack)
		case <-time.After(15 * time.Millisecond):
		}

		release()
		require.True(t, (<-b1Done).OK)
		ack2 := <-b2Done
		require.True(t, ack2.OK, "ack2: %+v", ack2)
		lastTerm, dur, _, ph := f.State()
		require.Equal(t, uint64(2), lastTerm)
		require.Equal(t, uint64(4), dur)
		require.Equal(t, h2, ph)
	})

	t.Run("stale term waits and is rejected after higher-term in-flight batch", func(t *testing.T) {
		f, _, _, gateFS := openGatedKVFollower(t, 16, 8<<20)
		b1, _ := makeKVReplBatch(16, 2, 1, 0, 2, 64, 2, false)
		entered, release := gateFS.ArmGateOnce()
		b1Done := make(chan ReplAckMsg, 1)
		go func() { b1Done <- f.HandleBatch(b1) }()
		<-entered

		bOld, _ := makeKVReplBatch(16, 1, 1, 0, 2, 64, 2, false)
		oldDone := make(chan ReplAckMsg, 1)
		go func() { oldDone <- f.HandleBatch(bOld) }()

		select {
		case ack := <-oldDone:
			t.Fatalf("stale-term batch bypassed barrier: %+v", ack)
		case <-time.After(15 * time.Millisecond):
		}

		release()
		require.True(t, (<-b1Done).OK)
		ackOld := <-oldDone
		require.False(t, ackOld.OK)
		require.Contains(t, ackOld.ErrMsg, ErrTermStale.Error())
	})

	t.Run("heartbeat waits for in-flight WaitDurable and avoids false lsn_gap", func(t *testing.T) {
		f, _, _, gateFS := openGatedKVFollower(t, 17, 8<<20)
		b1, h1 := makeKVReplBatch(17, 1, 1, 0, 3, 64, 0, false)
		entered, release := gateFS.ArmGateOnce()
		b1Done := make(chan ReplAckMsg, 1)
		go func() { b1Done <- f.HandleBatch(b1) }()
		<-entered

		hbDone := make(chan ReplAckMsg, 1)
		go func() {
			hbDone <- f.HandleBatch(ReplBatchMsg{
				ShardID:            17,
				Epoch:              1,
				Term:               1,
				PrevLSN:            3,
				PrevPrefixHash:     h1,
				LeaderCommittedLSN: 3,
			})
		}()

		select {
		case ack := <-hbDone:
			t.Fatalf("heartbeat bypassed barrier while B1 was in WaitDurable: %+v", ack)
		case <-time.After(15 * time.Millisecond):
		}

		release()
		require.True(t, (<-b1Done).OK)
		hbAck := <-hbDone
		require.True(t, hbAck.OK, "heartbeat after barrier must succeed without false lsn_gap: %+v", hbAck)
		require.False(t, hbAck.NeedCatchup)
		require.Equal(t, uint64(3), hbAck.DurableLSN)
	})

	t.Run("overlap duplicate waits and deduplicates cleanly", func(t *testing.T) {
		f, _, _, gateFS := openGatedKVFollower(t, 18, 8<<20)
		b0, h0 := makeKVReplBatch(18, 1, 1, 0, 2, 64, 2, false)
		require.True(t, f.HandleBatch(b0).OK)

		b1, _ := makeKVReplBatch(18, 1, 3, h0, 2, 64, 4, false)
		entered, release := gateFS.ArmGateOnce()
		b1Done := make(chan ReplAckMsg, 1)
		go func() { b1Done <- f.HandleBatch(b1) }()
		<-entered

		dupDone := make(chan ReplAckMsg, 1)
		go func() { dupDone <- f.HandleBatch(b0) }()
		select {
		case ack := <-dupDone:
			t.Fatalf("overlap batch bypassed barrier: %+v", ack)
		case <-time.After(15 * time.Millisecond):
		}

		release()
		require.True(t, (<-b1Done).OK)
		dupAck := <-dupDone
		require.True(t, dupAck.OK, "dupAck: %+v", dupAck)
		require.Equal(t, uint64(4), dupAck.DurableLSN)
	})

	t.Run("prefix hash mismatch waits and returns NeedTruncate with B1 anchors", func(t *testing.T) {
		f, _, _, gateFS := openGatedKVFollower(t, 19, 8<<20)
		b1, h1 := makeKVReplBatch(19, 1, 1, 0, 2, 64, 2, false)
		entered, release := gateFS.ArmGateOnce()
		b1Done := make(chan ReplAckMsg, 1)
		go func() { b1Done <- f.HandleBatch(b1) }()
		<-entered

		badNext, _ := makeKVReplBatch(19, 1, 3, h1^0xdeadbeef, 1, 64, 2, true)
		badDone := make(chan ReplAckMsg, 1)
		go func() { badDone <- f.HandleBatch(badNext) }()

		select {
		case ack := <-badDone:
			t.Fatalf("mismatched batch bypassed barrier: %+v", ack)
		case <-time.After(15 * time.Millisecond):
		}

		release()
		require.True(t, (<-b1Done).OK)
		badAck := <-badDone
		require.False(t, badAck.OK)
		require.True(t, badAck.NeedTruncate)
		require.Equal(t, uint64(2), badAck.DurableLSN)
		require.NotEmpty(t, badAck.Anchors)
		require.Equal(t, uint64(2), badAck.Anchors[0].LSN)
	})

	t.Run("SyncFromStore waits for in-flight WaitDurable", func(t *testing.T) {
		f, _, _, gateFS := openGatedKVFollower(t, 20, 8<<20)
		b1, h1 := makeKVReplBatch(20, 1, 1, 0, 2, 64, 2, false)
		entered, release := gateFS.ArmGateOnce()
		b1Done := make(chan ReplAckMsg, 1)
		go func() { b1Done <- f.HandleBatch(b1) }()
		<-entered

		syncDone := make(chan struct{})
		go func() {
			f.SyncFromStore()
			close(syncDone)
		}()
		select {
		case <-syncDone:
			t.Fatal("SyncFromStore returned while WaitDurable was still in flight")
		case <-time.After(15 * time.Millisecond):
		}

		release()
		require.True(t, (<-b1Done).OK)
		<-syncDone
		_, dur, _, ph := f.State()
		require.Equal(t, uint64(2), dur)
		require.Equal(t, h1, ph)
	})

	t.Run("AbortOrderWaiters cancels barrier waiter immediately while B1 is in WaitDurable", func(t *testing.T) {
		f, _, _, gateFS := openGatedKVFollower(t, 22, 8<<20)
		b1, h1 := makeKVReplBatch(22, 1, 1, 0, 2, 64, 2, false)
		entered, release := gateFS.ArmGateOnce()
		b1Done := make(chan ReplAckMsg, 1)
		go func() { b1Done <- f.HandleBatch(b1) }()
		<-entered

		tok := f.AbortGen()
		b2, _ := makeKVReplBatch(22, 2, 3, h1, 1, 64, 3, false)
		b2Done := make(chan ReplAckMsg, 1)
		go func() { b2Done <- f.HandleBatchWithToken(context.Background(), b2, tok) }()
		time.Sleep(5 * time.Millisecond)

		f.AbortOrderWaiters()
		select {
		case ack := <-b2Done:
			require.False(t, ack.OK)
			require.Contains(t, ack.ErrMsg, "replica role changing")
		case <-time.After(time.Second):
			t.Fatal("barrier waiter did not abort on AbortOrderWaiters")
		}

		release()
		require.True(t, (<-b1Done).OK)
	})
}

func TestFollowerPipelinedWaitDurableOverlayFullNoFalseDivergence(t *testing.T) {
	// Size overlay so B1 fits comfortably, while B1+B2 exceeds the budget.
	b1, h1 := makeKVReplBatch(23, 1, 1, 0, 1, 2048, 0, false)
	b2, _ := makeKVReplBatch(23, 1, 2, h1, 1, 2048, 0, true)

	f, sh, w, gateFS := openGatedKVFollower(t, 23, 3072)
	entered, release := gateFS.ArmGateOnce()

	b1Done := make(chan ReplAckMsg, 1)
	go func() { b1Done <- f.HandleBatch(b1) }()
	<-entered

	// B2 arrives while B1 is blocked in Fdatasync #1; B1 is already staged in
	// KV overlay so B2 hits OverloadOverlayBudget cleanly with ZERO WAL writes
	// and MUST NOT falsely latch applyDiverged!
	ack2 := f.HandleBatch(b2)
	require.False(t, ack2.OK)
	require.False(t, ack2.NeedCatchup, "overlay_full during pipelined in-flight batch must NOT latch NeedCatchup: %+v", ack2)
	require.Equal(t, shard.OverloadOverlayBudget, ack2.OverloadReason)
	require.False(t, f.ApplyDiverged(), "overlay_full must NOT latch applyDiverged")
	require.Equal(t, uint64(1), w.ShardStagedLSN(23), "rejected B2 must not advance WAL StagedLSN")

	release()
	ack1 := <-b1Done
	require.True(t, ack1.OK, "ack1: %+v", ack1)
	require.Equal(t, uint64(1), ack1.DurableLSN)

	// Drain overlay by advancing commit and applying B1, then B2 succeeds.
	hbAck := f.HandleBatch(ReplBatchMsg{
		ShardID:            23,
		Epoch:              1,
		Term:               1,
		PrevLSN:            1,
		PrevPrefixHash:     h1,
		LeaderCommittedLSN: 1,
	})
	require.True(t, hbAck.OK)
	require.NoError(t, sh.FlushPendingReplicated())

	ack2Retry := f.HandleBatch(b2)
	require.True(t, ack2Retry.OK, "B2 retry after draining overlay must succeed: %+v", ack2Retry)
	require.Equal(t, uint64(2), ack2Retry.DurableLSN)
}

func TestFollowerPipelinedWaitDurableCloseDuringInFlight(t *testing.T) {
	f, sh, _, gateFS := openGatedKVFollower(t, 24, 8<<20)
	b1, _ := makeKVReplBatch(24, 1, 1, 0, 2, 64, 2, false)

	entered, release := gateFS.ArmGateOnce()
	b1Done := make(chan ReplAckMsg, 1)
	go func() { b1Done <- f.HandleBatch(b1) }()
	<-entered

	// Close the shard concurrently while B1 is off-mutex in WaitDurable.
	closeDone := make(chan error, 1)
	go func() { closeDone <- sh.Close() }()
	time.Sleep(10 * time.Millisecond)

	release()
	require.NoError(t, <-closeDone)
	ack1 := <-b1Done
	require.False(t, ack1.OK)
	require.False(t, ack1.NeedCatchup, "clean close during WaitDurable must not latch NeedCatchup: %+v", ack1)
	require.False(t, f.ApplyDiverged())
}

type reverseCompleteHookStore struct {
	*KVGroup
	pauseFirstEnter   chan struct{}
	pauseFirstRelease chan struct{}
	calls             atomic.Int32
}

func (s *reverseCompleteHookStore) CompleteReplicatedWithCommit(stage shard.ReplicatedStage, leaderCommittedLSN uint64) error {
	if s.calls.Add(1) == 1 {
		close(s.pauseFirstEnter)
		<-s.pauseFirstRelease
	}
	return s.KVGroup.CompleteReplicatedWithCommit(stage, leaderCommittedLSN)
}

func TestFollowerPipelinedWaitDurableReversePhase4Completion(t *testing.T) {
	clk := sys.NewRealClock()
	gateFS := newFollowerSyncGateFS(sim.NewSimFS(sim.NewRand(2501)))
	w, err := wal.Open(gateFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(32<<20))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	memPool, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
	require.NoError(t, err)
	sh, err := OpenKVGroup(KVGroupConfig{
		GroupID:          25,
		Clock:            clk,
		WALCoord:         coord,
		WAL:              w,
		MemDB:            memPool.DBForGroup(25),
		OverlayBytes:     8 << 20,
		CommitTracking:   true,
		DeferEngineApply: true,
	})
	require.NoError(t, err)
	sh.UnfenceFollower(1)
	t.Cleanup(func() {
		_ = sh.Close()
		_ = memPool.Close()
		_ = w.Close()
	})

	hook := &reverseCompleteHookStore{
		KVGroup:           sh,
		pauseFirstEnter:   make(chan struct{}),
		pauseFirstRelease: make(chan struct{}),
	}
	f := NewFollower(25, hook, clk)
	f.SetWAL(w)

	b1, h1 := makeKVReplBatch(25, 1, 1, 0, 3, 64, 3, false)
	b2, h2 := makeKVReplBatch(25, 1, 4, h1, 3, 64, 6, true)

	b1Done := make(chan ReplAckMsg, 1)
	go func() { b1Done <- f.HandleBatch(b1) }()
	<-hook.pauseFirstEnter

	// B1 is paused in Phase 3 (before Phase 4); B2 runs all the way through
	// Phase 1..4 FIRST!
	ack2 := f.HandleBatch(b2)
	require.True(t, ack2.OK, "ack2: %+v", ack2)
	require.Equal(t, uint64(6), ack2.DurableLSN)
	require.Equal(t, h2, ack2.PrefixHash)

	// Release B1 into Phase 4; B1 must NOT regress durableLSN or corrupt anchors!
	close(hook.pauseFirstRelease)
	ack1 := <-b1Done
	require.True(t, ack1.OK, "ack1: %+v", ack1)
	require.Equal(t, uint64(6), ack1.DurableLSN)

	_, dur, _, ph := f.State()
	require.Equal(t, uint64(6), dur)
	require.Equal(t, h2, ph)
	f.mu.Lock()
	require.Equal(t, 0, f.inFlightDurable)
	require.Len(t, f.recentAnchors, 6)
	for i := 0; i < 6; i++ {
		require.Equal(t, uint64(i+1), f.recentAnchors[i].LSN)
	}
	f.mu.Unlock()
}

// legacyFollowerStoreAdapter wraps *KVGroup exposing only followerStore (hiding
// stagedFollowerStore) so benchmarks can compare off-mutex WaitDurable vs the
// legacy held-mutex path on identical hardware and WAL configuration.
type legacyFollowerStoreAdapter struct {
	inner *KVGroup
}

func (a legacyFollowerStoreAdapter) ApplyReplicated(recs []wal.Record) error {
	return a.inner.ApplyReplicated(recs)
}
func (a legacyFollowerStoreAdapter) ApplyReplicatedWithCommit(recs []wal.Record, leaderCommittedLSN uint64) error {
	return a.inner.ApplyReplicatedWithCommit(recs, leaderCommittedLSN)
}
func (a legacyFollowerStoreAdapter) FlushPendingReplicated() error {
	return a.inner.FlushPendingReplicated()
}
func (a legacyFollowerStoreAdapter) TruncateUnappliedSuffix(anchorLSN, anchorTerm, anchorHash uint64) error {
	return a.inner.TruncateUnappliedSuffix(anchorLSN, anchorTerm, anchorHash)
}
func (a legacyFollowerStoreAdapter) WALState() (uint64, uint64, uint64, uint64) {
	return a.inner.WALState()
}
func (a legacyFollowerStoreAdapter) AppliedLSN() uint64     { return a.inner.AppliedLSN() }
func (a legacyFollowerStoreAdapter) CommittedLSN() uint64   { return a.inner.CommittedLSN() }
func (a legacyFollowerStoreAdapter) SetCommittedLSN(l uint64) { a.inner.SetCommittedLSN(l) }

func BenchmarkFollowerHandleBatchPipelinedWaitDurable(b *testing.B) {
	const (
		pipelineDepth = 8
		syncLatency   = 250 * time.Microsecond
	)

	runBench := func(b *testing.B, useStaged bool) {
		clk := sys.NewRealClock()
		gateFS := newFollowerSyncGateFS(sim.NewSimFS(sim.NewRand(9901)))
		gateFS.syncDelay = syncLatency
		w, err := wal.Open(gateFS,
			wal.WithClock(clk),
			wal.WithPerShardLSN(true),
			wal.WithSegmentBytes(64<<20),
		)
		require.NoError(b, err)
		coord := wal.NewNodeWALCoordinator(w, clk)
		memPool, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
		require.NoError(b, err)
		sh, err := OpenKVGroup(KVGroupConfig{
			GroupID:          31,
			Clock:            clk,
			WALCoord:         coord,
			WAL:              w,
			MemDB:            memPool.DBForGroup(31),
			OverlayBytes:     64 << 20,
			CommitTracking:   true,
			DeferEngineApply: true,
		})
		require.NoError(b, err)
		sh.UnfenceFollower(1)
		b.Cleanup(func() {
			_ = sh.Close()
			_ = memPool.Close()
			_ = w.Close()
		})

		var store followerStore = sh
		if !useStaged {
			store = legacyFollowerStoreAdapter{inner: sh}
		}
		f := NewFollower(31, store, clk)
		f.SetWAL(w)

		// Pre-generate b.N contiguous single-record batches so benchmark measures
		// only HandleBatchWithToken + WAL staging/fsync coalescing.
		batches := make([]ReplBatchMsg, b.N)
		var prevHash uint64
		for i := 0; i < b.N; i++ {
			batches[i], prevHash = makeKVReplBatch(31, 1, uint64(i+1), prevHash, 1, 128, uint64(i+1), i > 0)
		}

		syncsBefore := gateFS.fdatasyncs.Load()
		b.ResetTimer()
		sem := make(chan struct{}, pipelineDepth)
		var wg sync.WaitGroup
		for i := 0; i < b.N; i++ {
			sem <- struct{}{}
			batch := batches[i]
			wg.Add(1)
			go func() {
				defer func() {
					<-sem
					wg.Done()
				}()
				ack := f.HandleBatchWithToken(context.Background(), batch, 0)
				if !ack.OK {
					b.Errorf("batch lsn=%d failed: %+v", batch.Records[0].LSN, ack)
				}
			}()
		}
		wg.Wait()
		b.StopTimer()
		syncs := gateFS.fdatasyncs.Load() - syncsBefore
		if b.N > 0 {
			b.ReportMetric(float64(syncs)/float64(b.N), "fsyncs/batch")
		}
	}

	b.Run("LegacyHeldMutex", func(b *testing.B) { runBench(b, false) })
	b.Run("OffMutexStaged", func(b *testing.B) { runBench(b, true) })
}

func TestFollowerRunExclusiveDrainsInFlightAndBlocksNewBatches(t *testing.T) {
	f, _, _, gateFS := openGatedKVFollower(t, 32, 8<<20)
	b1, h1 := makeKVReplBatch(32, 1, 1, 0, 2, 64, 2, false)
	b2, _ := makeKVReplBatch(32, 1, 3, h1, 2, 64, 4, true)

	entered, release := gateFS.ArmGateOnce()
	b1Done := make(chan ReplAckMsg, 1)
	go func() { b1Done <- f.HandleBatch(b1) }()
	<-entered

	exEntered := make(chan struct{})
	exRelease := make(chan struct{})
	exDone := make(chan struct{})
	go func() {
		f.RunExclusive(func() {
			close(exEntered)
			<-exRelease
		})
		close(exDone)
	}()

	// RunExclusive must wait until B1 exits WaitDurable.
	select {
	case <-exEntered:
		t.Fatal("RunExclusive entered while B1 was still in WaitDurable")
	case <-time.After(15 * time.Millisecond):
	}

	release()
	require.True(t, (<-b1Done).OK)
	<-exEntered

	// While RunExclusive holds exclusiveHolders > 0, new batches must be rejected.
	ackDuring := f.HandleBatch(b2)
	require.False(t, ackDuring.OK)
	require.Contains(t, ackDuring.ErrMsg, "follower truncation in progress")

	close(exRelease)
	<-exDone

	ackAfter := f.HandleBatch(b2)
	require.True(t, ackAfter.OK, "ackAfter: %+v", ackAfter)
	require.Equal(t, uint64(4), ackAfter.DurableLSN)
}

type fencedBeforeCompleteHookStore struct {
	*KVGroup
	enterComplete   chan struct{}
	releaseComplete chan struct{}
	once            sync.Once
}

func (s *fencedBeforeCompleteHookStore) CompleteReplicatedWithCommit(stage shard.ReplicatedStage, leaderCommittedLSN uint64) error {
	s.once.Do(func() {
		close(s.enterComplete)
		<-s.releaseComplete
	})
	return s.KVGroup.CompleteReplicatedWithCommit(stage, leaderCommittedLSN)
}

func TestFollowerPipelinedWaitDurablePromotionFencedDoesNotLatchDivergence(t *testing.T) {
	clk := sys.NewRealClock()
	gateFS := newFollowerSyncGateFS(sim.NewSimFS(sim.NewRand(3301)))
	w, err := wal.Open(gateFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(32<<20))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	memPool, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
	require.NoError(t, err)
	sh, err := OpenKVGroup(KVGroupConfig{
		GroupID:          33,
		Clock:            clk,
		WALCoord:         coord,
		WAL:              w,
		MemDB:            memPool.DBForGroup(33),
		OverlayBytes:     8 << 20,
		CommitTracking:   true,
		DeferEngineApply: true,
	})
	require.NoError(t, err)
	sh.UnfenceFollower(1)
	t.Cleanup(func() {
		_ = sh.Close()
		_ = memPool.Close()
		_ = w.Close()
	})

	hook := &fencedBeforeCompleteHookStore{
		KVGroup:         sh,
		enterComplete:   make(chan struct{}),
		releaseComplete: make(chan struct{}),
	}
	f := NewFollower(33, hook, clk)
	f.SetWAL(w)

	b1, _ := makeKVReplBatch(33, 1, 1, 0, 2, 64, 2, false)
	b1Done := make(chan ReplAckMsg, 1)
	go func() { b1Done <- f.HandleBatch(b1) }()
	<-hook.enterComplete

	// Fence + promote to open primary while B1 is between WaitDurable and CompleteReplicated.
	_, _, _, err = sh.Fence()
	require.NoError(t, err)
	sh.Unfence(2)
	close(hook.releaseComplete)

	ack1 := <-b1Done
	require.False(t, ack1.OK)
	require.False(t, ack1.NeedCatchup, "promotion fence must not latch NeedCatchup: %+v", ack1)
	require.False(t, f.ApplyDiverged(), "promotion fence must not latch applyDiverged")
}

type divergingSiblingHookStore struct {
	*KVGroup
	b1Enter   chan struct{}
	b1Release chan struct{}
	calls     atomic.Int32
}

func (s *divergingSiblingHookStore) CompleteReplicatedWithCommit(stage shard.ReplicatedStage, leaderCommittedLSN uint64) error {
	c := s.calls.Add(1)
	if c == 1 {
		// B1 succeeds CompleteReplicatedWithCommit, then pauses before returning to Phase 4.
		err := s.KVGroup.CompleteReplicatedWithCommit(stage, leaderCommittedLSN)
		close(s.b1Enter)
		<-s.b1Release
		return err
	}
	// B2 fails with a fatal error after WaitDurable -> latches applyDiverged in Phase 4!
	return errors.New("fatal engine apply failure on sibling B2")
}

func TestFollowerPipelinedWaitDurableSurvivingSiblingRejectsOnApplyDiverged(t *testing.T) {
	clk := sys.NewRealClock()
	gateFS := newFollowerSyncGateFS(sim.NewSimFS(sim.NewRand(3401)))
	w, err := wal.Open(gateFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(32<<20))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	memPool, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
	require.NoError(t, err)
	sh, err := OpenKVGroup(KVGroupConfig{
		GroupID:          34,
		Clock:            clk,
		WALCoord:         coord,
		WAL:              w,
		MemDB:            memPool.DBForGroup(34),
		OverlayBytes:     8 << 20,
		CommitTracking:   true,
		DeferEngineApply: true,
	})
	require.NoError(t, err)
	sh.UnfenceFollower(1)
	t.Cleanup(func() {
		_ = sh.Close()
		_ = memPool.Close()
		_ = w.Close()
	})

	hook := &divergingSiblingHookStore{
		KVGroup:   sh,
		b1Enter:   make(chan struct{}),
		b1Release: make(chan struct{}),
	}
	f := NewFollower(34, hook, clk)
	f.SetWAL(w)

	b1, h1 := makeKVReplBatch(34, 1, 1, 0, 3, 64, 3, false)
	b2, _ := makeKVReplBatch(34, 1, 4, h1, 3, 64, 6, true)

	b1Done := make(chan ReplAckMsg, 1)
	go func() { b1Done <- f.HandleBatch(b1) }()
	<-hook.b1Enter

	// B2 chains on B1, succeeds WaitDurable, fails CompleteReplicatedWithCommit -> latches applyDiverged!
	ack2 := f.HandleBatch(b2)
	require.False(t, ack2.OK)
	require.True(t, ack2.NeedCatchup)
	require.True(t, f.ApplyDiverged())

	// Release B1 into Phase 4; P1-4 requires B1 to reject with NeedCatchup=true
	// and NEVER advance f.durableLSN across the diverged state!
	close(hook.b1Release)
	ack1 := <-b1Done
	require.False(t, ack1.OK, "surviving sibling must not ack OK once applyDiverged is latched: %+v", ack1)
	require.True(t, ack1.NeedCatchup)
	_, dur, _, _ := f.State()
	require.Equal(t, uint64(0), dur, "surviving sibling must not advance durableLSN after applyDiverged")
	f.mu.Lock()
	require.Equal(t, 0, f.inFlightDurable)
	f.mu.Unlock()
}

func TestFollowerPipelinedWaitDurableBarrierNoStarvation(t *testing.T) {
	f, _, w, gateFS := openGatedKVFollower(t, 35, 8<<20)
	b1, h1 := makeKVReplBatch(35, 1, 1, 0, 2, 64, 2, false)
	b2, _ := makeKVReplBatch(35, 1, 3, h1, 2, 64, 4, true)

	entered, release := gateFS.ArmGateOnce()
	b1Done := make(chan ReplAckMsg, 1)
	go func() { b1Done <- f.HandleBatch(b1) }()
	<-entered

	// Start a barrier waiter (SyncFromStore) while B1 is in WaitDurable.
	syncDone := make(chan struct{})
	go func() {
		f.SyncFromStore()
		close(syncDone)
	}()
	require.Eventually(t, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.inFlightBarrierWaiters > 0
	}, time.Second, time.Millisecond)

	// P1-5: While inFlightBarrierWaiters > 0, contiguous same-term B2 MUST NOT
	// chain onto B1 and starve the barrier waiter!
	b2Done := make(chan ReplAckMsg, 1)
	go func() { b2Done <- f.HandleBatch(b2) }()
	time.Sleep(15 * time.Millisecond)
	require.Equal(t, uint64(2), w.ShardStagedLSN(35), "B2 must not pipeline while a barrier waiter is queued")

	release()
	require.True(t, (<-b1Done).OK)
	<-syncDone
	ack2 := <-b2Done
	require.True(t, ack2.OK, "ack2: %+v", ack2)
	require.Equal(t, uint64(4), ack2.DurableLSN)
}

func TestFollowerStaleTermAndAbortedBarrierDoNotCorruptLeaderCommittedLSN(t *testing.T) {
	f, _, _, gateFS := openGatedKVFollower(t, 36, 8<<20)
	b0, h0 := makeKVReplBatch(36, 2, 1, 0, 2, 64, 5, false)
	require.True(t, f.HandleBatch(b0).OK)
	require.Equal(t, uint64(5), f.LeaderCommittedLSN())

	// Block a term-2 batch in Fdatasync so we can test both stale-term and
	// aborted higher-term batches arriving during in-flight WaitDurable.
	b1, h1 := makeKVReplBatch(36, 2, 3, h0, 2, 64, 5, false)
	entered, release := gateFS.ArmGateOnce()
	b1Done := make(chan ReplAckMsg, 1)
	go func() { b1Done <- f.HandleBatch(b1) }()
	<-entered

	// Stale term-1 batch with bogus LeaderCommittedLSN=999 must not corrupt atomicLeaderCommitted.
	stale, _ := makeKVReplBatch(36, 1, 1, 0, 1, 64, 999, false)
	staleAck := f.HandleBatch(stale)
	require.False(t, staleAck.OK)
	require.Equal(t, uint64(5), f.LeaderCommittedLSN())

	// Higher-term batch aborted while waiting at barrier must not prematurely bump leaderCommittedTerm.
	tok := f.AbortGen()
	higher, _ := makeKVReplBatch(36, 3, 5, h1, 1, 64, 777, false)
	higherDone := make(chan ReplAckMsg, 1)
	go func() { higherDone <- f.HandleBatchWithToken(context.Background(), higher, tok) }()
	require.Eventually(t, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.inFlightBarrierWaiters > 0
	}, time.Second, time.Millisecond)

	f.AbortOrderWaiters()
	higherAck := <-higherDone
	require.False(t, higherAck.OK)
	require.Equal(t, uint64(5), f.LeaderCommittedLSN(), "aborted barrier batch must not advance LeaderCommittedLSN")

	release()
	require.True(t, (<-b1Done).OK)
	require.Equal(t, uint64(5), f.LeaderCommittedLSN())
}

type panicWaitHookStore struct {
	*KVGroup
	panicOnce sync.Once
	failErr   error
}

func (s *panicWaitHookStore) WaitReplicatedDurable(stage shard.ReplicatedStage) error {
	if s.failErr != nil {
		return s.failErr
	}
	didPanic := false
	s.panicOnce.Do(func() {
		didPanic = true
	})
	if didPanic {
		panic("simulated WaitReplicatedDurable panic")
	}
	return s.KVGroup.WaitReplicatedDurable(stage)
}

func TestFollowerPipelinedWaitDurablePanicReleasesInFlightSlot(t *testing.T) {
	clk := sys.NewRealClock()
	gateFS := newFollowerSyncGateFS(sim.NewSimFS(sim.NewRand(3701)))
	w, err := wal.Open(gateFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(32<<20))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	memPool, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
	require.NoError(t, err)
	sh, err := OpenKVGroup(KVGroupConfig{
		GroupID:          37,
		Clock:            clk,
		WALCoord:         coord,
		WAL:              w,
		MemDB:            memPool.DBForGroup(37),
		OverlayBytes:     8 << 20,
		CommitTracking:   true,
		DeferEngineApply: true,
	})
	require.NoError(t, err)
	sh.UnfenceFollower(1)
	t.Cleanup(func() {
		_ = sh.Close()
		_ = memPool.Close()
		_ = w.Close()
	})

	hook := &panicWaitHookStore{KVGroup: sh}
	f := NewFollower(37, hook, clk)
	f.SetWAL(w)

	b1, _ := makeKVReplBatch(37, 1, 1, 0, 2, 64, 2, false)
	require.Panics(t, func() {
		_ = f.HandleBatch(b1)
	})

	// P2-3: Panic-safety defer must have decremented inFlightDurable back to 0.
	f.mu.Lock()
	require.Equal(t, 0, f.inFlightDurable)
	require.Greater(t, f.inFlightFailGen, uint64(0))
	f.mu.Unlock()

	// SyncFromStore must return immediately without deadlocking.
	done := make(chan struct{})
	go func() {
		f.SyncFromStore()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("SyncFromStore deadlocked after WaitReplicatedDurable panic")
	}
}

func TestFollowerReorderWaiterWakesImmediatelyOnSoleInFlightClosedErr(t *testing.T) {
	clk := sys.NewRealClock()
	gateFS := newFollowerSyncGateFS(sim.NewSimFS(sim.NewRand(3801)))
	w, err := wal.Open(gateFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(32<<20))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	memPool, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
	require.NoError(t, err)
	sh, err := OpenKVGroup(KVGroupConfig{
		GroupID:          38,
		Clock:            clk,
		WALCoord:         coord,
		WAL:              w,
		MemDB:            memPool.DBForGroup(38),
		OverlayBytes:     8 << 20,
		CommitTracking:   true,
		DeferEngineApply: true,
	})
	require.NoError(t, err)
	sh.UnfenceFollower(1)
	t.Cleanup(func() {
		_ = sh.Close()
		_ = memPool.Close()
		_ = w.Close()
	})

	// Gate B1 in WaitReplicatedDurable, then return ErrWALClosed while B2 is parked in reorder wait.
	waitEntered := make(chan struct{})
	waitRelease := make(chan struct{})
	hook := &closedWaitHookStore{
		KVGroup:     sh,
		waitEntered: waitEntered,
		waitRelease: waitRelease,
	}
	f := NewFollower(38, hook, clk)
	f.SetWAL(w)

	b1, h1 := makeKVReplBatch(38, 1, 1, 0, 2, 64, 2, false)
	_, h2 := makeKVReplBatch(38, 1, 3, h1, 2, 64, 4, true)
	b3, _ := makeKVReplBatch(38, 1, 5, h2, 2, 64, 6, true)

	b1Done := make(chan ReplAckMsg, 1)
	go func() { b1Done <- f.HandleBatch(b1) }()
	<-waitEntered

	// Park B3 (bulk payload => 300ms reorder timeout) in waitForReorderLocked.
	b3.Records[0].Payload = makeDeterministicVal(MaxSmallFrameBytes+1024, 9)
	start := time.Now()
	b3Done := make(chan ReplAckMsg, 1)
	go func() { b3Done <- f.HandleBatch(b3) }()
	time.Sleep(5 * time.Millisecond)

	// Fail B1 with wal.ErrWALClosed; P2-5 requires B3 to wake immediately via
	// inFlightFailGen instead of sleeping 300ms for defaultFollowerBulkReorderWait!
	close(waitRelease)
	ack1 := <-b1Done
	require.False(t, ack1.OK)
	require.False(t, ack1.NeedCatchup)

	ack3 := <-b3Done
	elapsed := time.Since(start)
	require.False(t, ack3.OK)
	require.Less(t, elapsed, 150*time.Millisecond, "reorder waiter should wake immediately on inFlightFailGen bump, took %v", elapsed)
}

type closedWaitHookStore struct {
	*KVGroup
	waitEntered chan struct{}
	waitRelease chan struct{}
	once        sync.Once
}

func (s *closedWaitHookStore) WaitReplicatedDurable(stage shard.ReplicatedStage) error {
	closed := false
	s.once.Do(func() {
		close(s.waitEntered)
		<-s.waitRelease
		closed = true
	})
	if closed {
		return wal.ErrWALClosed
	}
	return s.KVGroup.WaitReplicatedDurable(stage)
}

func TestFollowerPipelinedWaitDurableWrongTermAckRejectedAfterMembershipAdvance(t *testing.T) {
	f, _, _, gateFS := openGatedKVFollower(t, 39, 8<<20)
	b1, h1 := makeKVReplBatch(39, 1, 1, 0, 2, 64, 2, false)

	entered, release := gateFS.ArmGateOnce()
	b1Done := make(chan ReplAckMsg, 1)
	go func() { b1Done <- f.HandleBatch(b1) }()
	<-entered

	// Advance membership to term 2 while term-1 B1 is in WaitDurable.
	f.UpdateMembership(2, 2)
	release()

	ack1 := <-b1Done
	// P1-4 (ReplicatorPeer.tla BugWrongTermAck): Must NOT return OK:true with
	// Term=2 to a deposed term-1 primary! Local WAL records are still durably recorded.
	require.False(t, ack1.OK, "deposed term-1 batch must not get OK:true after term advanced to 2: %+v", ack1)
	require.Contains(t, ack1.ErrMsg, ErrTermStale.Error())
	require.Equal(t, uint64(2), ack1.Term)
	require.Equal(t, uint64(2), ack1.DurableLSN)
	require.Equal(t, h1, ack1.PrefixHash)
}

func TestFollowerRunExclusiveSerializesConcurrentHolders(t *testing.T) {
	f, _, _, _ := openGatedKVFollower(t, 40, 8<<20)

	h1Entered := make(chan struct{})
	h1Release := make(chan struct{})
	h1Done := make(chan struct{})
	go func() {
		f.RunExclusive(func() {
			close(h1Entered)
			<-h1Release
		})
		close(h1Done)
	}()
	<-h1Entered

	// P2-1: Second RunExclusive must wait until the first RunExclusive finishes!
	h2Entered := make(chan struct{})
	h2Done := make(chan struct{})
	go func() {
		f.RunExclusive(func() {
			close(h2Entered)
		})
		close(h2Done)
	}()
	select {
	case <-h2Entered:
		t.Fatal("second RunExclusive entered concurrently with first RunExclusive")
	case <-time.After(15 * time.Millisecond):
	}

	close(h1Release)
	<-h1Done
	select {
	case <-h2Done:
	case <-time.After(time.Second):
		t.Fatal("second RunExclusive did not complete after first exited")
	}
}

func TestFollowerPipelinedWaitDurableWALHaltDoesNotLatchApplyDiverged(t *testing.T) {
	f, _, _, gateFS := openGatedKVFollower(t, 41, 8<<20)
	b1, _ := makeKVReplBatch(41, 1, 1, 0, 2, 64, 2, false)

	entered, release := gateFS.ArmGateOnce()
	gateFS.FailNextSync(errors.New("simulated NVMe EIO halt"))
	b1Done := make(chan ReplAckMsg, 1)
	go func() { b1Done <- f.HandleBatch(b1) }()
	<-entered
	release()

	ack1 := <-b1Done
	// P2-2: Node-wide WAL halt must match checkStoreHealthLocked (NeedCatchup:false,
	// applyDiverged:false) rather than latching shard divergence.
	require.False(t, ack1.OK)
	require.False(t, ack1.NeedCatchup, "WAL halt should not set NeedCatchup: %+v", ack1)
	require.False(t, f.ApplyDiverged(), "WAL halt should not latch applyDiverged")
}
