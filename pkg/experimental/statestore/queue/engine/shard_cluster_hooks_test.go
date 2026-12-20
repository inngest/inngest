package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

func encodeTestEnqueueRecord(shardID uint32, term, lsn, prevHash uint64, ptr queue.PointerKey, itemID string, gid [16]byte, atMS, nowMS int64, payload []byte) wal.Record {
	enc := AppendMutations(nil, []Mutation{{
		Op:         OpEnqueue,
		Pointer:    ptr,
		ItemIDHash: queue.HashItemID([]byte(itemID)),
		ItemID:     []byte(itemID),
		GroupID:    gid,
		AtMS:       atMS,
		NowMS:      nowMS,
		Payload:    payload,
	}})
	return wal.Record{
		Type:       DefaultQueueRecordType,
		ShardID:    shardID,
		Term:       term,
		LSN:        lsn,
		PrefixHash: wal.NextPrefixHash(prevHash, term, lsn, DefaultQueueRecordType, enc),
		Payload:    enc,
	}
}

type memTagColdStore struct {
	*fakeColdQueueStore
}

func (m *memTagColdStore) SnapshotEngineTag() string {
	return "coldqueue-mem/v1"
}

type sizeOverrideFileStore struct {
	sys.FileStore
	mu    sync.Mutex
	sizes map[string]int64
}

type sizeOverrideFile struct {
	sys.File
	overrideSize int64
	hasOverride  bool
}

func (f *sizeOverrideFile) Size() (int64, error) {
	if f.hasOverride {
		return f.overrideSize, nil
	}
	return f.File.Size()
}

func (s *sizeOverrideFileStore) Open(name string) (sys.File, error) {
	f, err := s.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	sz, ok := s.sizes[name]
	s.mu.Unlock()
	return &sizeOverrideFile{File: f, overrideSize: sz, hasOverride: ok}, nil
}

type testRepHook struct {
	mu       sync.Mutex
	recs     []wal.Record
	err      error
	onCall   func(ctx context.Context, rec wal.Record) error
	mutateIn bool
}

func (h *testRepHook) OnMutation(ctx context.Context, rec wal.Record) error {
	h.mu.Lock()
	h.recs = append(h.recs, rec)
	err := h.err
	fn := h.onCall
	mutateIn := h.mutateIn
	h.mu.Unlock()
	if mutateIn && len(rec.Payload) > 0 {
		rec.Payload[0] ^= 0xff
	}
	if fn != nil {
		return fn(ctx, rec)
	}
	return err
}

type testLocalSyncRepHook struct {
	testRepHook
	syncCalled atomic.Int32
}

func (h *testLocalSyncRepHook) OnMutationWithLocalSync(ctx context.Context, rec wal.Record, waitLocal func() error) error {
	h.syncCalled.Add(1)
	if err := waitLocal(); err != nil {
		return err
	}
	return h.OnMutation(ctx, rec)
}

func waitUntil(t *testing.T, timeout time.Duration, step func(), cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		if step != nil {
			step()
		}
		time.Sleep(2 * time.Millisecond)
	}
	if !cond() {
		t.Fatalf("timed out waiting: %s", msg)
	}
}

func TestQueueShard_FollowerArenaFullKeepsAckingAndRecovers(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(7101))
	coldFS := sim.NewSimFS(sim.NewRand(7102))

	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	cold, err := coldqueue.Open(coldqueue.Options{
		FS:     coldFS,
		Clock:  clk,
		SyncIO: true,
	})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	coldIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/follower-arena-idx",
		FS:            vfs.NewMem(),
		MemTableBytes: 1 << 20,
	})
	if err != nil {
		_ = cold.Close()
		t.Fatalf("OpenPebbleColdIndex: %v", err)
	}

	const shardID uint32 = 11
	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:       shardID,
		VShard:        coldqueue.VShardID(shardID),
		WAL:           w,
		Cold:          cold,
		ColdIndex:     coldIdx,
		Clock:         clk,
		StartFenced:   true,
		DeferApply:    true,
		OverlayBytes:  2 << 20,
		ArenaMaxBytes: 16 << 10, // Small arena to force ErrArenaFull under follower load.
		MaxKHot:       2,
		MinKHot:       1,
	})
	if err != nil {
		_ = coldIdx.Close()
		_ = cold.Close()
		t.Fatalf("OpenShard: %v", err)
	}
	defer func() { _ = sh.Close() }()

	sh.UnfenceFollower(2)

	ptr := makePtr(1, 0, 11)
	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)
	payload := make([]byte, 1024)
	for i := range payload {
		payload[i] = byte(i%251 + 1)
	}

	const totalItems = 40
	var sawArenaErr atomic.Bool
	var prevHash uint64
	for i := 1; i <= totalItems; i++ {
		rec := encodeTestEnqueueRecord(shardID, 2, uint64(i), prevHash, ptr, fmt.Sprintf("arena-item-%03d", i), gid, now+int64(i), now, payload)
		prevHash = rec.PrefixHash
		if err := sh.ApplyReplicatedWithCommit([]wal.Record{rec}, uint64(i)); err != nil {
			t.Fatalf("ApplyReplicatedWithCommit(lsn=%d) must keep acking on ErrArenaFull, got %v", i, err)
		}
		if err := sh.UnhealthyError(); err != nil {
			t.Fatalf("UnhealthyError() must remain nil under arena pressure, got %v", err)
		}
		if errors.Is(sh.Table().LastApplyError(), queue.ErrArenaFull) {
			sawArenaErr.Store(true)
		}
	}

	// Wait for the per-shard background applier to persist + spill + drain all committed records.
	waitUntil(t, 5*time.Second, func() {
		clk.Advance(10 * time.Millisecond)
	}, func() bool {
		return sh.AppliedLSN() == totalItems && sh.Table().LastApplyError() == nil && !sh.HasPendingApply()
	}, fmt.Sprintf("applier recovery (applied=%d committed=%d err=%v)", sh.AppliedLSN(), sh.CommittedLSN(), sh.Table().LastApplyError()))

	if err := sh.UnhealthyError(); err != nil {
		t.Fatalf("UnhealthyError() after recovery = %v, want nil", err)
	}
	stats := sh.Table().Stats()
	if stats.BacklogSize != totalItems {
		t.Fatalf("BacklogSize = %d, want %d", stats.BacklogSize, totalItems)
	}
	if stats.ColdItemCount == 0 {
		t.Fatalf("expected items spilled to cold storage during arena recovery, got ColdItemCount=0")
	}
	_ = sawArenaErr.Load()
}

func TestQueueShard_FollowerOverlayFullRefusesBeforeWALAppend(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(7201))

	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	var pressureCalls atomic.Int32
	const shardID uint32 = 12
	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:       shardID,
		VShard:        coldqueue.VShardID(shardID),
		WAL:           w,
		Clock:         clk,
		StartFenced:   true,
		DeferApply:    true,
		OverlayBytes:  8 << 10,
		ArenaMaxBytes: 4 << 10,
		OnOverlayPressure: func() {
			pressureCalls.Add(1)
		},
	})
	if err != nil {
		t.Fatalf("OpenShard: %v", err)
	}
	defer func() { _ = sh.Close() }()

	sh.UnfenceFollower(2)
	// Pause background apply so replicated records accumulate in the overlay
	// until ErrOverlayFull refuses admission BEFORE WAL append (without relying
	// on follower apply stalling on ArenaMaxBytes).
	sh.Runtime().PauseAndDrainApply()
	defer sh.Runtime().ResumeApply()

	ptr := makePtr(1, 0, 12)
	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)
	payload := make([]byte, 2048)

	var rejectedAt uint64
	var durableBefore uint64
	var prevHash uint64
	for i := uint64(1); i <= 50; i++ {
		durableBefore = sh.DurableLSN()
		rec := encodeTestEnqueueRecord(shardID, 2, i, prevHash, ptr, fmt.Sprintf("ov-item-%03d", i), gid, now+int64(i), now, payload)
		prevHash = rec.PrefixHash
		err := sh.ApplyReplicatedWithCommit([]wal.Record{rec}, i)
		if errors.Is(err, queue.ErrOverlayFull) {
			rejectedAt = i
			break
		}
		if err != nil {
			t.Fatalf("unexpected error at lsn=%d: %v", i, err)
		}
	}
	if rejectedAt == 0 {
		t.Fatalf("expected ErrOverlayFull once overlay filled under stuck arena")
	}
	if got := sh.DurableLSN(); got != durableBefore {
		t.Fatalf("DurableLSN advanced on ErrOverlayFull: got %d, want %d (must refuse BEFORE WAL append)", got, durableBefore)
	}
	if pressureCalls.Load() == 0 {
		t.Fatalf("expected OnOverlayPressure to be invoked on ErrOverlayFull")
	}
	if err := sh.UnhealthyError(); err != nil {
		t.Fatalf("UnhealthyError() must remain nil on ErrOverlayFull/ErrArenaFull, got %v", err)
	}
}

func TestQueueShard_StartupQuarantine(t *testing.T) {
	ctx := context.Background()

	t.Run("ColdBlocksAndIndexAheadOfWAL", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_010_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(7301))
		coldFS := sim.NewSimFS(sim.NewRand(7302))
		idxFS := vfs.NewMem()

		w1, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		c1, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		idx1, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           "/qidx",
			FS:            idxFS,
			MemTableBytes: 1 << 20,
		})
		if err != nil {
			t.Fatalf("OpenPebbleColdIndex: %v", err)
		}
		sh1, err := OpenShard(ctx, ShardOptions{
			ShardID:     13,
			VShard:      13,
			WAL:         w1,
			Cold:        c1,
			ColdIndex:   idx1,
			Clock:       clk,
			AutoPersist: true,
			MaxKHot:     1,
			MinKHot:     1,
		})
		if err != nil {
			t.Fatalf("OpenShard 1: %v", err)
		}

		ptr := makePtr(1, 0, 13)
		now := clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)
		for i := 0; i < 6; i++ {
			if _, err := sh1.Table().Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("q-item-%d", i)),
				GroupID: gid,
				AtMS:    now + int64(i),
				Payload: []byte("payload-data"),
			}); err != nil {
				t.Fatalf("Enqueue %d: %v", i, err)
			}
		}
		if _, err := sh1.FlushAndCheckpoint(ctx); err != nil {
			t.Fatalf("FlushAndCheckpoint: %v", err)
		}
		if err := sh1.Close(); err != nil {
			t.Fatalf("sh1.Close: %v", err)
		}
		_ = w1.Close()

		// Pair existing coldFS + idxFS with a brand-new empty WAL (DurableLSN == 0).
		emptyWalFS := sim.NewSimFS(sim.NewRand(7303))
		w2, err := wal.Open(emptyWalFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("wal.Open 2: %v", err)
		}
		defer func() { _ = w2.Close() }()
		c2, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("coldqueue.Open 2: %v", err)
		}
		idx2, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           "/qidx",
			FS:            idxFS,
			MemTableBytes: 1 << 20,
		})
		if err != nil {
			t.Fatalf("OpenPebbleColdIndex 2: %v", err)
		}

		sh2, err := OpenShard(ctx, ShardOptions{
			ShardID:   13,
			VShard:    13,
			WAL:       w2,
			Cold:      c2,
			ColdIndex: idx2,
			Clock:     clk,
		})
		if err != nil {
			t.Fatalf("OpenShard 2 (quarantine): %v", err)
		}
		defer func() { _ = sh2.Close() }()

		if !sh2.NeedsCatchup() || !sh2.IsFenced() || !c2.HasInstallMarker() {
			t.Fatalf("expected NeedsCatchup=true, IsFenced=true, HasInstallMarker=true; got catchup=%v fenced=%v marker=%v",
				sh2.NeedsCatchup(), sh2.IsFenced(), c2.HasInstallMarker())
		}

		// Verify cold blocks were moved into quarantine/coldqueue-.../ and removed from top-level.
		names, err := coldFS.List()
		if err != nil {
			t.Fatalf("coldFS.List: %v", err)
		}
		var quarBlocks int
		for _, n := range names {
			if strings.HasPrefix(n, "qblk-") {
				t.Fatalf("unexpected unquarantined top-level block %q", n)
			}
			if strings.HasPrefix(n, sys.QuarantineDir+"/coldqueue-") && strings.HasSuffix(n, ".dat") {
				quarBlocks++
			}
		}
		if quarBlocks == 0 {
			t.Fatalf("expected quarantined cold blocks under %s/coldqueue-*, got files: %v", sys.QuarantineDir, names)
		}

		// Verify PebbleColdIndex was moved into /qidx.quarantine/...
		qIdxEntries, err := idxFS.List("/qidx.quarantine")
		if err != nil || len(qIdxEntries) == 0 {
			t.Fatalf("expected quarantined PebbleColdIndex under /qidx.quarantine, got entries=%v err=%v", qIdxEntries, err)
		}
	})

	t.Run("WALWipedWithNonEmptyColdIndexOnly", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_020_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(7311))
		coldFS := sim.NewSimFS(sim.NewRand(7312))
		idxFS := vfs.NewMem()

		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		defer func() { _ = w.Close() }()

		c, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           "/qidx-only",
			FS:            idxFS,
			MemTableBytes: 1 << 20,
		})
		if err != nil {
			t.Fatalf("OpenPebbleColdIndex: %v", err)
		}
		// Seed a durable epoch in PebbleColdIndex while cold store has 0 blocks and WAL DurableLSN == 0.
		if err := idx.PutBatch(1, []ColdIndexEntry{{
			ItemIDHash:  queue.HashItemID([]byte("orphan-idx-item")),
			GroupID:     makeGroupIDWithTS(clk.NowMS(), 1),
			PointerHash: coldqueue.PointerHash{1, 2, 3},
			EnqueueLSN:  1,
			SpillEpoch:  1,
			ItemID:      []byte("orphan-idx-item"),
		}}); err != nil {
			t.Fatalf("idx.PutBatch: %v", err)
		}
		if err := idx.Flush(ctx); err != nil {
			t.Fatalf("idx.Flush: %v", err)
		}
		if idx.MaxWrittenEpoch() == 0 {
			t.Fatalf("expected MaxWrittenEpoch > 0 before OpenShard")
		}

		sh, err := OpenShard(ctx, ShardOptions{
			ShardID:   14,
			VShard:    14,
			WAL:       w,
			Cold:      c,
			ColdIndex: idx,
			Clock:     clk,
		})
		if err != nil {
			t.Fatalf("OpenShard: %v", err)
		}
		defer func() { _ = sh.Close() }()

		if !sh.NeedsCatchup() || !sh.IsFenced() || !c.HasInstallMarker() {
			t.Fatalf("expected quarantine + catchup when DurableLSN==0 && coldIdx.MaxWrittenEpoch()>0")
		}
		qEntries, err := idxFS.List("/qidx-only.quarantine")
		if err != nil || len(qEntries) == 0 {
			t.Fatalf("expected PebbleColdIndex quarantined under /qidx-only.quarantine, got %v err=%v", qEntries, err)
		}
	})

	t.Run("MarkedStartupFinishesQuarantine", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_030_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(7321))
		coldFS := sim.NewSimFS(sim.NewRand(7322))
		idxFS := vfs.NewMem()

		w1, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		c1, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		idx1, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           "/qidx-marked",
			FS:            idxFS,
			MemTableBytes: 1 << 20,
		})
		if err != nil {
			t.Fatalf("OpenPebbleColdIndex: %v", err)
		}
		sh1, err := OpenShard(ctx, ShardOptions{
			ShardID:     15,
			VShard:      15,
			WAL:         w1,
			Cold:        c1,
			ColdIndex:   idx1,
			Clock:       clk,
			AutoPersist: true,
			MaxKHot:     1,
			MinKHot:     1,
		})
		if err != nil {
			t.Fatalf("OpenShard 1: %v", err)
		}
		ptr := makePtr(1, 0, 15)
		now := clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)
		for i := 0; i < 4; i++ {
			if _, err := sh1.Table().Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr, ItemID: []byte(fmt.Sprintf("m-item-%d", i)), GroupID: gid, AtMS: now + int64(i), Payload: []byte("v"),
			}); err != nil {
				t.Fatalf("Enqueue %d: %v", i, err)
			}
		}
		if _, err := sh1.FlushAndCheckpoint(ctx); err != nil {
			t.Fatalf("FlushAndCheckpoint: %v", err)
		}
		// Simulate crash right after WriteInstallMarker + WriteQuarantineMarker BEFORE Quarantine ran!
		if err := c1.WriteInstallMarker(); err != nil {
			t.Fatalf("WriteInstallMarker: %v", err)
		}
		if err := c1.WriteQuarantineMarker(); err != nil {
			t.Fatalf("WriteQuarantineMarker: %v", err)
		}
		_ = sh1.Close()
		_ = w1.Close()

		emptyWalFS := sim.NewSimFS(sim.NewRand(7323))
		w2, err := wal.Open(emptyWalFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("wal.Open 2: %v", err)
		}
		defer func() { _ = w2.Close() }()
		c2, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("coldqueue.Open 2: %v", err)
		}
		idx2, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           "/qidx-marked",
			FS:            idxFS,
			MemTableBytes: 1 << 20,
		})
		if err != nil {
			t.Fatalf("OpenPebbleColdIndex 2: %v", err)
		}
		sh2, err := OpenShard(ctx, ShardOptions{
			ShardID:   15,
			VShard:    15,
			WAL:       w2,
			Cold:      c2,
			ColdIndex: idx2,
			Clock:     clk,
		})
		if err != nil {
			t.Fatalf("OpenShard 2: %v", err)
		}
		defer func() { _ = sh2.Close() }()

		if !sh2.NeedsCatchup() || !c2.HasInstallMarker() {
			t.Fatalf("expected NeedsCatchup=true and install marker intact")
		}
		names, _ := coldFS.List()
		foundQuarBlock := false
		for _, n := range names {
			if strings.HasPrefix(n, sys.QuarantineDir+"/coldqueue-") && strings.HasSuffix(n, ".dat") {
				foundQuarBlock = true
			}
		}
		if !foundQuarBlock {
			t.Fatalf("expected marked startup to finish quarantining cold blocks, files=%v", names)
		}
		qEntries, err := idxFS.List("/qidx-marked.quarantine")
		if err != nil || len(qEntries) == 0 {
			t.Fatalf("expected marked startup to quarantine PebbleColdIndex, entries=%v err=%v", qEntries, err)
		}
	})

	t.Run("QuarantineMaxBytesEnforced", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_040_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(7331))
		rawColdFS := sim.NewSimFS(sim.NewRand(7332))
		ofs := &sizeOverrideFileStore{FileStore: rawColdFS, sizes: make(map[string]int64)}

		w1, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		c1, err := coldqueue.Open(coldqueue.Options{FS: ofs, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		sh1, err := OpenShard(ctx, ShardOptions{
			ShardID: 16, VShard: 16, WAL: w1, Cold: c1, Clock: clk, AutoPersist: true, MaxKHot: 1, MinKHot: 1,
		})
		if err != nil {
			t.Fatalf("OpenShard 1: %v", err)
		}
		ptr := makePtr(1, 0, 16)
		now := clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)
		for i := 0; i < 4; i++ {
			if _, err := sh1.Table().Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr, ItemID: []byte(fmt.Sprintf("cap-item-%d", i)), GroupID: gid, AtMS: now + int64(i), Payload: []byte("v"),
			}); err != nil {
				t.Fatalf("Enqueue %d: %v", i, err)
			}
		}
		if _, err := sh1.FlushAndCheckpoint(ctx); err != nil {
			t.Fatalf("FlushAndCheckpoint: %v", err)
		}
		_ = sh1.Close()
		_ = w1.Close()

		// Seed two pre-existing quarantine entries each accounting for half of
		// QuarantineMaxBytes so quarantining the current shard's blocks pushes
		// the total over sys.QuarantineMaxBytes and evicts the oldest entry.
		old1 := sys.QuarantineDir + "/coldqueue-1-100/qblk-000001.dat"
		old2 := sys.QuarantineDir + "/coldqueue-2-200/qblk-000001.dat"
		for _, qName := range []string{old1, old2} {
			f, err := rawColdFS.Open(qName)
			if err != nil {
				t.Fatalf("create pre-existing quarantine file %s: %v", qName, err)
			}
			if _, err := f.Pwrite([]byte("q"), 0); err != nil {
				_ = f.Close()
				t.Fatalf("write %s: %v", qName, err)
			}
			_ = f.Close()
		}
		ofs.mu.Lock()
		ofs.sizes[old1] = sys.QuarantineMaxBytes / 2
		ofs.sizes[old2] = sys.QuarantineMaxBytes / 2
		ofs.mu.Unlock()

		emptyWalFS := sim.NewSimFS(sim.NewRand(7333))
		w2, err := wal.Open(emptyWalFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("wal.Open 2: %v", err)
		}
		defer func() { _ = w2.Close() }()
		c2, err := coldqueue.Open(coldqueue.Options{FS: ofs, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("coldqueue.Open 2: %v", err)
		}
		sh2, err := OpenShard(ctx, ShardOptions{
			ShardID: 16, VShard: 16, WAL: w2, Cold: c2, Clock: clk,
		})
		if err != nil {
			t.Fatalf("OpenShard 2: %v", err)
		}
		defer func() { _ = sh2.Close() }()

		after, _ := rawColdFS.List()
		var hasOld1, hasOld2, hasNew bool
		for _, n := range after {
			if strings.HasPrefix(n, "qblk-") {
				t.Fatalf("expected top-level block moved to quarantine, still found %q", n)
			}
			switch {
			case n == old1:
				hasOld1 = true
			case n == old2:
				hasOld2 = true
			case strings.HasPrefix(n, sys.QuarantineDir+"/coldqueue-4-") && strings.HasSuffix(n, ".dat"):
				hasNew = true
			}
		}
		if hasOld1 || !hasOld2 || !hasNew {
			t.Fatalf("QuarantineMaxBytes cap pruning mismatch: hasOld1=%v hasOld2=%v hasNew=%v files=%v", hasOld1, hasOld2, hasNew, after)
		}
	})
}

func TestQueueShard_LargeWALStartupReplayBounded(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_050_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(7401))
	coldFS := sim.NewSimFS(sim.NewRand(7402))
	idxFS := vfs.NewMem()

	const shardID uint32 = 17
	const totalItems = 80
	ptr := makePtr(1, 0, uint64(shardID))
	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)
	payload := make([]byte, 1024)
	for i := range payload {
		payload[i] = byte(i%239 + 1)
	}

	// Populate WAL directly with 80 KiB of committed queue mutations (>4x OverlayBytes and >3x ArenaMaxBytes).
	w1, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open 1: %v", err)
	}
	var prevHash uint64
	for i := uint64(1); i <= totalItems; i++ {
		rec := encodeTestEnqueueRecord(shardID, 3, i, prevHash, ptr, fmt.Sprintf("replay-item-%03d", i), gid, now+int64(i), now, payload)
		prevHash = rec.PrefixHash
		sa, err := w1.AppendStagedSync(rec, true)
		if err != nil {
			t.Fatalf("AppendStagedSync %d: %v", i, err)
		}
		if err := w1.WaitDurable(sa); err != nil {
			t.Fatalf("WaitDurable %d: %v", i, err)
		}
	}
	if err := w1.PersistCommittedLSN(shardID, totalItems); err != nil {
		t.Fatalf("PersistCommittedLSN: %v", err)
	}
	_ = w1.Close()

	// Reopen with tight OverlayBytes (16 KiB) and ArenaMaxBytes (24 KiB).
	w2, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open 2: %v", err)
	}
	defer func() { _ = w2.Close() }()
	c2, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("coldqueue.Open 2: %v", err)
	}
	idx2, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/large-replay-idx",
		FS:            idxFS,
		MemTableBytes: 1 << 20,
	})
	if err != nil {
		_ = c2.Close()
		t.Fatalf("OpenPebbleColdIndex 2: %v", err)
	}

	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:       shardID,
		VShard:        coldqueue.VShardID(shardID),
		WAL:           w2,
		Cold:          c2,
		ColdIndex:     idx2,
		Clock:         clk,
		OverlayBytes:  16 << 10,
		ArenaMaxBytes: 24 << 10,
		MaxKHot:       2,
		MinKHot:       1,
	})
	if err != nil {
		_ = idx2.Close()
		_ = c2.Close()
		t.Fatalf("OpenShard bounded large-WAL replay failed: %v", err)
	}
	defer func() { _ = sh.Close() }()

	if sh.AppliedLSN() != totalItems || sh.CommittedLSN() != totalItems {
		t.Fatalf("AppliedLSN=%d CommittedLSN=%d, want %d", sh.AppliedLSN(), sh.CommittedLSN(), totalItems)
	}
	stats := sh.Table().Stats()
	if stats.BacklogSize != totalItems {
		t.Fatalf("BacklogSize = %d, want %d", stats.BacklogSize, totalItems)
	}
	if stats.ColdItemCount == 0 {
		t.Fatalf("expected incremental cold spills during large-WAL replay, got ColdItemCount=0")
	}
}

func TestQueueShard_NowMSMonotonicClampAndCheckpointRecovery(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.UnixMilli(1_000_000))
	walFS := sim.NewSimFS(sim.NewRand(7501))
	coldFS := sim.NewSimFS(sim.NewRand(7502))

	w1, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open 1: %v", err)
	}
	c1, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("coldqueue.Open 1: %v", err)
	}
	sh1, err := OpenShard(ctx, ShardOptions{
		ShardID:     18,
		VShard:      18,
		WAL:         w1,
		Cold:        c1,
		Clock:       clk,
		AutoPersist: true,
	})
	if err != nil {
		t.Fatalf("OpenShard 1: %v", err)
	}

	ptr := makePtr(1, 0, 18)
	gid := makeGroupIDWithTS(1_000_000, 1)
	if _, err := sh1.Table().Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("now-item-1"), GroupID: gid, AtMS: 1_000_000, Payload: []byte("a"),
	}); err != nil {
		t.Fatalf("Enqueue 1: %v", err)
	}
	clm1, err := sh1.Table().ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer: ptr, MaxItems: 1, LeaseTTLMS: 5_000, ClientID: "w1",
	})
	if err != nil || len(clm1.Items) != 1 {
		t.Fatalf("ClaimBatch 1: items=%d err=%v", len(clm1.Items), err)
	}
	if clm1.Items[0].LeaseExpiresAtMS != 1_005_000 {
		t.Fatalf("LeaseExpiresAtMS = %d, want 1005000", clm1.Items[0].LeaseExpiresAtMS)
	}
	if _, err := sh1.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}
	_ = sh1.Close()
	_ = w1.Close()

	// Reopen with a clock rolled BACKWARDS by 500s (to 500_000 ms).
	lagClk := sim.NewSimClock(time.UnixMilli(500_000))
	w2, err := wal.Open(walFS, wal.WithClock(lagClk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open 2: %v", err)
	}
	defer func() { _ = w2.Close() }()
	c2, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: lagClk, SyncIO: true})
	if err != nil {
		t.Fatalf("coldqueue.Open 2: %v", err)
	}
	sh2, err := OpenShard(ctx, ShardOptions{
		ShardID:     18,
		VShard:      18,
		WAL:         w2,
		Cold:        c2,
		Clock:       lagClk,
		AutoPersist: true,
	})
	if err != nil {
		t.Fatalf("OpenShard 2: %v", err)
	}
	defer func() { _ = sh2.Close() }()

	if _, err := sh2.Table().Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("now-item-2"), GroupID: gid, AtMS: 500_000, Payload: []byte("b"),
	}); err != nil {
		t.Fatalf("Enqueue 2: %v", err)
	}
	clm2, err := sh2.Table().ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer: ptr, MaxItems: 1, LeaseTTLMS: 5_000, ClientID: "w2",
	})
	if err != nil || len(clm2.Items) != 1 {
		t.Fatalf("ClaimBatch 2: items=%d err=%v", len(clm2.Items), err)
	}
	// Stamped NowMS must be clamped to >= 1_000_000 (recovered from 0x13 checkpoint),
	// so lease expiry must be >= 1_005_000, NEVER 505_000!
	if clm2.Items[0].LeaseExpiresAtMS < 1_005_000 {
		t.Fatalf("NowMS regressed after clock rollback + 0x13 recovery: LeaseExpiresAtMS=%d, want >= 1005000", clm2.Items[0].LeaseExpiresAtMS)
	}
}

func TestQueueShard_LeaseTokenPrefixAndRestoreValidation(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_060_000, 0))

	// Reject ShardID exceeding legacy 16-bit prefix range (keeps bits [63:60] disjoint from v2 tags).
	if _, err := OpenShard(ctx, ShardOptions{
		ShardID: uint32(queue.MaxLegacyLeaseShardID) + 1,
		Clock:   clk,
	}); !errors.Is(err, queue.ErrInvalidArg) {
		t.Fatalf("expected ErrInvalidArg for ShardID > MaxLegacyLeaseShardID, got %v", err)
	}
	if _, err := OpenShard(ctx, ShardOptions{
		LeaseTokenPrefix: queue.LocalLeaseTokenKindReplicated,
		Clock:            clk,
	}); !errors.Is(err, queue.ErrInvalidArg) {
		t.Fatalf("expected ErrInvalidArg for LeaseTokenPrefix with v2 tag bits, got %v", err)
	}

	walFS := sim.NewSimFS(sim.NewRand(7601))
	coldFS := sim.NewSimFS(sim.NewRand(7602))
	w1, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open 1: %v", err)
	}
	c1, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("coldqueue.Open 1: %v", err)
	}
	const shard42 uint32 = 42
	sh1, err := OpenShard(ctx, ShardOptions{
		ShardID:     shard42,
		VShard:      coldqueue.VShardID(shard42),
		WAL:         w1,
		Cold:        c1,
		Clock:       clk,
		AutoPersist: true,
	})
	if err != nil {
		t.Fatalf("OpenShard 1: %v", err)
	}
	ptr := makePtr(1, 0, uint64(shard42))
	gid := makeGroupIDWithTS(clk.NowMS(), 1)
	if _, err := sh1.Table().Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("tok-item-1"), GroupID: gid, AtMS: clk.NowMS(), Payload: []byte("x"),
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	clm, err := sh1.Table().ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer: ptr, MaxItems: 1, LeaseTTLMS: 5_000, ClientID: "c1",
	})
	if err != nil || len(clm.Items) != 1 {
		t.Fatalf("ClaimBatch: %v", err)
	}
	tok := clm.Items[0].LeaseToken
	if gotShard := queue.ShardIDFromLeaseToken(tok); gotShard != shard42 {
		t.Fatalf("ShardIDFromLeaseToken(%#x) = %d, want %d", tok, gotShard, shard42)
	}
	if _, err := sh1.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}
	ckpt, ok := c1.LatestCheckpoint(coldqueue.VShardID(shard42))
	if !ok {
		t.Fatalf("expected checkpoint")
	}
	_ = sh1.Close()
	_ = w1.Close()

	// Restore checkpoint from shard 42 into a Table configured for shard 99 -> MUST FAIL!
	tblMismatch, err := NewTable(TableOptions{
		VShard:           99,
		Log:              NewLocalLog(),
		Clock:            clk,
		LeaseTokenPrefix: queue.LeaseTokenPrefixForShard(99),
	})
	if err != nil {
		t.Fatalf("NewTable 99: %v", err)
	}
	defer func() { _ = tblMismatch.Close() }()
	if err := tblMismatch.restoreFromCheckpointUnlocked(ckpt); err == nil {
		t.Fatalf("expected checkpoint restore with mismatched LeaseTokenPrefix to fail")
	}

	// Fresh snapshot with NextLeaseToken == 0 MUST succeed into shard 99 and issue shard 99 tokens.
	emptyPayload := encodeCheckpointPayload(&ckptSnapshot{NextLeaseToken: 0})
	if err := tblMismatch.restoreFromCheckpointUnlocked(coldqueue.CheckpointData{
		CheckpointLSN:      1,
		PersistedCommitLSN: 1,
		Payload:            emptyPayload,
	}); err != nil {
		t.Fatalf("expected fresh snapshot (NextLeaseToken==0) restore to succeed, got %v", err)
	}
	if got := tblMismatch.nextLeaseToken.Load(); got != queue.LeaseTokenPrefixForShard(99) {
		t.Fatalf("nextLeaseToken after fresh restore = %#x, want %#x", got, queue.LeaseTokenPrefixForShard(99))
	}
}

func TestQueueShard_FlushForSnapshotPinConcurrentSpillAndEngineTags(t *testing.T) {
	ctx := context.Background()

	t.Run("SnapshotEngineTags", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_070_000, 0))
		c1, err := coldqueue.Open(coldqueue.Options{FS: sim.NewSimFS(sim.NewRand(7701)), Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("coldqueue.Open 1: %v", err)
		}
		pIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: "/tag-pebble", FS: vfs.NewMem(), MemTableBytes: 1 << 20})
		if err != nil {
			t.Fatalf("OpenPebbleColdIndex: %v", err)
		}
		shPebble, err := OpenShard(ctx, ShardOptions{ShardID: 1, VShard: 1, Cold: c1, ColdIndex: pIdx, Clock: clk})
		if err != nil {
			t.Fatalf("OpenShard pebble: %v", err)
		}
		if got := shPebble.SnapshotEngineTag(); got != SnapshotEngineTagColdIndex || !strings.HasSuffix(got, "/v1") {
			t.Fatalf("odirect+pebble tag = %q, want %q (v1)", got, SnapshotEngineTagColdIndex)
		}
		if !shPebble.AcceptsSnapshotEngineTag(SnapshotEngineTagColdIndex) {
			t.Fatalf("pebble v1 shard must accept matching v1 tag")
		}
		for _, badTag := range []string{
			SnapshotEngineTagODirectMemIdx,
			SnapshotEngineTagMemMemIdx,
			"coldqueue-odirect+pebbleidx/v2",
			"coldqueue-odirect+pebbleidx/v99",
			coldqueue.SnapshotEngineTagODirect,
			"",
		} {
			if shPebble.AcceptsSnapshotEngineTag(badTag) {
				t.Fatalf("pebble v1 shard must reject incompatible tag %q", badTag)
			}
		}
		_ = shPebble.Close()

		c2, err := coldqueue.Open(coldqueue.Options{FS: sim.NewSimFS(sim.NewRand(7702)), Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("coldqueue.Open 2: %v", err)
		}
		shMemIdx, err := OpenShard(ctx, ShardOptions{ShardID: 2, VShard: 2, Cold: c2, ColdIndex: NewMemColdIndex(), Clock: clk})
		if err != nil {
			t.Fatalf("OpenShard memidx: %v", err)
		}
		if got := shMemIdx.SnapshotEngineTag(); got != SnapshotEngineTagODirectMemIdx || !strings.HasSuffix(got, "/v1") {
			t.Fatalf("odirect+memidx tag = %q, want %q (v1)", got, SnapshotEngineTagODirectMemIdx)
		}
		if !shMemIdx.AcceptsSnapshotEngineTag(SnapshotEngineTagODirectMemIdx) {
			t.Fatalf("odirect+memidx v1 shard must accept matching v1 tag")
		}
		if shMemIdx.AcceptsSnapshotEngineTag(SnapshotEngineTagColdIndex) ||
			shMemIdx.AcceptsSnapshotEngineTag(SnapshotEngineTagMemMemIdx) ||
			shMemIdx.AcceptsSnapshotEngineTag("coldqueue-odirect+memidx/v2") ||
			shMemIdx.AcceptsSnapshotEngineTag("coldqueue-odirect+memidx/v99") {
			t.Fatalf("odirect+memidx v1 shard must reject mismatched backend or unknown version tag")
		}
		_ = shMemIdx.Close()

		memCold := &memTagColdStore{fakeColdQueueStore: newFakeColdQueueStore()}
		shMemBoth, err := OpenShard(ctx, ShardOptions{ShardID: 3, VShard: 3, Cold: memCold, ColdIndex: NewMemColdIndex(), Clock: clk})
		if err != nil {
			t.Fatalf("OpenShard mem+memidx: %v", err)
		}
		if got := shMemBoth.SnapshotEngineTag(); got != SnapshotEngineTagMemMemIdx || !strings.HasSuffix(got, "/v1") {
			t.Fatalf("mem+memidx tag = %q, want %q (v1)", got, SnapshotEngineTagMemMemIdx)
		}
		if !shMemBoth.AcceptsSnapshotEngineTag(SnapshotEngineTagMemMemIdx) {
			t.Fatalf("mem+memidx v1 shard must accept matching v1 tag")
		}
		if shMemBoth.AcceptsSnapshotEngineTag(SnapshotEngineTagODirectMemIdx) ||
			shMemBoth.AcceptsSnapshotEngineTag(SnapshotEngineTagColdIndex) ||
			shMemBoth.AcceptsSnapshotEngineTag("coldqueue-mem+memidx/v2") ||
			shMemBoth.AcceptsSnapshotEngineTag("coldqueue-mem+memidx/v99") {
			t.Fatalf("mem+memidx v1 shard must reject mismatched backend or unknown version tag")
		}
		_ = shMemBoth.Close()

		c4, err := coldqueue.Open(coldqueue.Options{FS: sim.NewSimFS(sim.NewRand(7704)), Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("coldqueue.Open 4: %v", err)
		}
		shNoIdx, err := OpenShard(ctx, ShardOptions{ShardID: 4, VShard: 4, Cold: c4, Clock: clk})
		if err != nil {
			t.Fatalf("OpenShard no idx: %v", err)
		}
		if got := shNoIdx.SnapshotEngineTag(); got != coldqueue.SnapshotEngineTagODirect {
			t.Fatalf("odirect-only tag = %q, want %q", got, coldqueue.SnapshotEngineTagODirect)
		}
		if !shNoIdx.AcceptsSnapshotEngineTag(coldqueue.SnapshotEngineTagODirect) {
			t.Fatalf("odirect-only shard must accept its own tag")
		}
		if shNoIdx.AcceptsSnapshotEngineTag(SnapshotEngineTagColdIndex) ||
			shNoIdx.AcceptsSnapshotEngineTag("coldqueue-odirect+pebbleidx/v2") ||
			shNoIdx.AcceptsSnapshotEngineTag("coldqueue-odirect+pebbleidx/v99") {
			t.Fatalf("odirect-only shard must reject coldidx tags")
		}
		_ = shNoIdx.Close()
	})

	t.Run("FlushForSnapshotUnderContinuousWritersAndPinConcurrentSpill", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_075_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(7711))
		coldFS := sim.NewSimFS(sim.NewRand(7712))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		defer func() { _ = w.Close() }()
		c, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		idx := NewMemColdIndex()
		sh, err := OpenShard(ctx, ShardOptions{
			ShardID:   21,
			VShard:    21,
			WAL:       w,
			Cold:      c,
			ColdIndex: idx,
			Clock:     clk,
			MaxKHot:                2,
			MinKHot:                1,
			DisableShallowColdFIFO: true,
			// AutoPersist=false intentionally so continuous writers push appliedLSN ahead of persistedCommitLSN!
		})
		if err != nil {
			t.Fatalf("OpenShard: %v", err)
		}
		defer func() { _ = sh.Close() }()

		ptr := makePtr(1, 0, 21)
		now := clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)

		// Seed initial items so we have a committed LSN to flush.
		var seedLSN uint64
		for i := 0; i < 6; i++ {
			res, err := sh.Table().Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr, ItemID: []byte(fmt.Sprintf("seed-%d", i)), GroupID: gid, AtMS: now + int64(i), Payload: []byte("p"),
			})
			if err != nil {
				t.Fatalf("seed Enqueue %d: %v", i, err)
			}
			seedLSN = res.LSN
		}

		// Start continuous writers racing with FlushForSnapshot!
		stopWriters := make(chan struct{})
		var wg sync.WaitGroup
		var writeSeq atomic.Int64
		for g := 0; g < 2; g++ {
			wg.Add(1)
			go func(gidNum int) {
				defer wg.Done()
				for {
					select {
					case <-stopWriters:
						return
					default:
					}
					n := writeSeq.Add(1)
					_, _ = sh.Table().Enqueue(ctx, queue.EnqueueReq{
						Pointer: ptr,
						ItemID:  []byte(fmt.Sprintf("cont-%d-%d", gidNum, n)),
						GroupID: gid,
						AtMS:    now + 100 + n,
						Payload: []byte("cw"),
					})
				}
			}(g)
		}

		// Wait until writers have pushed beyond seedLSN, then call FlushForSnapshot.
		waitUntil(t, 2*time.Second, nil, func() bool {
			return writeSeq.Load() >= 10
		}, "continuous writers to start")

		if err := sh.FlushForSnapshot(ctx, seedLSN, 0); err != nil {
			close(stopWriters)
			wg.Wait()
			t.Fatalf("FlushForSnapshot(%d) under continuous writers failed: %v", seedLSN, err)
		}
		close(stopWriters)
		wg.Wait()

		ckpt1 := sh.LastCheckpointLSN()
		if ckpt1 < seedLSN {
			t.Fatalf("LastCheckpointLSN = %d, want >= %d", ckpt1, seedLSN)
		}

		// Now simulate a concurrent spill advancing cold.MaxPersistedLSN() > hotCkptLSN
		// between FlushForSnapshot and PinSnapshotWithHandle!
		var postLSN uint64
		for i := 0; i < 6; i++ {
			res, err := sh.Table().Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr, ItemID: []byte(fmt.Sprintf("post-%d", i)), GroupID: gid, AtMS: now + 10_000 + int64(i), Payload: []byte("spill"),
			})
			if err != nil {
				t.Fatalf("post Enqueue %d: %v", i, err)
			}
			postLSN = res.LSN
		}
		if err := sh.PersistCommit(postLSN); err != nil {
			t.Fatalf("PersistCommit(%d): %v", postLSN, err)
		}
		sh.Table().spillPointerUpTo(ptr, 1, postLSN)
		if err := c.FlushUpTo(ctx, 21, postLSN); err != nil {
			t.Fatalf("cold.FlushUpTo: %v", err)
		}
		if coldMax := c.MaxPersistedLSN(); coldMax <= ckpt1 {
			t.Fatalf("expected coldMax (%d) > hotCkptLSN (%d) before PinSnapshotWithHandle", coldMax, ckpt1)
		}

		// PinSnapshotWithHandle MUST cut a checkpoint under coldGateMu instead of failing ErrSnapshotTooNew!
		pinID, actualLSN, files, unpin, err := sh.PinSnapshotWithHandle(ckpt1)
		if err != nil {
			t.Fatalf("PinSnapshotWithHandle with concurrent spill failed: %v", err)
		}
		if pinID == 0 || actualLSN < ckpt1 || len(files) == 0 {
			unpin()
			t.Fatalf("unexpected pin result: pinID=%d actualLSN=%d files=%d", pinID, actualLSN, len(files))
		}
		if gotMin := sh.MinActiveSnapLSN(); gotMin != actualLSN {
			unpin()
			t.Fatalf("MinActiveSnapLSN() = %d, want %d", gotMin, actualLSN)
		}
		if _, err := sh.MaintainCold(ctx, now+20_000, 0); err != nil {
			unpin()
			t.Fatalf("MaintainCold while pinned: %v", err)
		}
		unpin()
		if gotMin := sh.MinActiveSnapLSN(); gotMin != 0 {
			t.Fatalf("MinActiveSnapLSN() after unpin = %d, want 0", gotMin)
		}
	})

	t.Run("FlushForSnapshotFlushesBufferedWAL", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_075_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(7743))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithWALDelay(time.Hour), wal.WithLZ4(false))
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		coord := wal.NewNodeWALCoordinator(w, clk)
		defer func() { _ = coord.Close() }()

		c, err := coldqueue.Open(coldqueue.Options{FS: sim.NewSimFS(sim.NewRand(7744)), Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		sh, err := OpenShard(ctx, ShardOptions{
			ShardID:        22,
			VShard:         22,
			WAL:            w,
			WALCoord:       coord,
			Cold:           c,
			ColdIndex:      NewMemColdIndex(),
			Clock:          clk,
			CommitTracking: true,
		})
		if err != nil {
			t.Fatalf("OpenShard: %v", err)
		}
		defer func() { _ = sh.Close() }()

		// Simulate RF>=2 buffered primary WAL where peer quorum ack commits before local Fdatasync.
		coord.SetShardAutoSync(22, false)
		sh.SetReplicationHook(repHookFunc(func(_ context.Context, rec wal.Record) error {
			sh.SetCommittedLSN(rec.LSN)
			return nil
		}))

		ptr := makePtr(1, 22, 1)
		gid := makeGroupIDWithTS(clk.NowMS(), 1)
		res, err := sh.Table().Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte("buffered-1"), GroupID: gid, AtMS: clk.NowMS() + 5000, Payload: []byte("p"),
		})
		if err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		snapLSN := res.LSN
		if sh.CommittedLSN() < snapLSN {
			t.Fatalf("CommittedLSN = %d, want >= %d", sh.CommittedLSN(), snapLSN)
		}
		if dur := sh.DurableLSN(); dur >= snapLSN {
			t.Fatalf("precondition failed: DurableLSN = %d >= snapLSN %d", dur, snapLSN)
		}
		if err := sh.FlushForSnapshot(ctx, snapLSN, 0); err != nil {
			t.Fatalf("FlushForSnapshot(%d) with buffered WAL failed: %v", snapLSN, err)
		}
		if dur := sh.DurableLSN(); dur < snapLSN {
			t.Fatalf("DurableLSN = %d after FlushForSnapshot, want >= %d", dur, snapLSN)
		}
		// Genuinely unstaged future LSN must still fail with ErrSnapshotTooNew.
		sh.SetCommittedLSN(snapLSN + 1)
		if err := sh.FlushForSnapshot(ctx, snapLSN+1, 0); !errors.Is(err, coldqueue.ErrSnapshotTooNew) {
			t.Fatalf("FlushForSnapshot(%d) = %v, want ErrSnapshotTooNew", snapLSN+1, err)
		}
	})
}

func TestQueueShard_ClusterLifecycleHooks(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_080_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(7801))
	coldFS := sim.NewSimFS(sim.NewRand(7802))

	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()
	c, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}

	const shardID uint32 = 25
	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:     shardID,
		VShard:      coldqueue.VShardID(shardID),
		WAL:         w,
		Cold:        c,
		Clock:       clk,
		Term:        1,
		AutoPersist: true,
	})
	if err != nil {
		t.Fatalf("OpenShard: %v", err)
	}
	defer func() { _ = sh.Close() }()

	if sh.ShardID() != shardID {
		t.Fatalf("ShardID() = %d, want %d", sh.ShardID(), shardID)
	}

	// 1. FenceCh is open initially when StartFenced=false, closes on Fence(), stays closed, reopens on Unfence().
	ch1 := sh.FenceCh()
	select {
	case <-ch1:
		t.Fatalf("expected FenceCh open before Fence")
	default:
	}

	// 2. LocalSyncReplicationHook + Payload clone safety + ErrMutationOutcomeUnknown wrapping.
	hook := &testLocalSyncRepHook{testRepHook: testRepHook{mutateIn: true}}
	sh.SetReplicationHook(hook)

	ptr := makePtr(1, 0, uint64(shardID))
	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)
	r1, err := sh.Table().Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("hook-1"), GroupID: gid, AtMS: now, Payload: []byte("hello"),
	})
	if err != nil {
		t.Fatalf("Enqueue with hook: %v", err)
	}
	if hook.syncCalled.Load() != 1 {
		t.Fatalf("expected OnMutationWithLocalSync called once, got %d", hook.syncCalled.Load())
	}
	// Verify mutating rec.Payload inside hook did NOT corrupt the item stored in Table!
	gotItem, err := sh.GetItem(ctx, queue.HashItemID([]byte("hook-1")))
	if err != nil || string(gotItem.Payload) != "hello" {
		t.Fatalf("GetItem after hook mutation = (%q, %v), want (%q, nil)", string(gotItem.Payload), err, "hello")
	}

	// Hook error after staging MUST be wrapped in ErrMutationOutcomeUnknown.
	boom := errors.New("simulated quorum loss")
	hook.mu.Lock()
	hook.err = boom
	hook.mu.Unlock()
	_, err = sh.Table().Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("hook-fail"), GroupID: gid, AtMS: now, Payload: []byte("x"),
	})
	if !errors.Is(err, queue.ErrMutationOutcomeUnknown) || !errors.Is(err, boom) {
		t.Fatalf("expected ErrMutationOutcomeUnknown wrapping boom, got %v", err)
	}
	sh.SetReplicationHook(nil)

	// 3. Fence returns durable WAL state and closes FenceCh.
	term, lastLSN, _, err := sh.Fence()
	if err != nil {
		t.Fatalf("Fence: %v", err)
	}
	if term != 1 || lastLSN < r1.LSN {
		t.Fatalf("Fence returned term=%d lastLSN=%d, want term=1 lastLSN>=%d", term, lastLSN, r1.LSN)
	}
	select {
	case <-ch1:
	default:
		t.Fatalf("expected FenceCh closed after Fence")
	}
	// Calling Fence again is idempotent and leaves FenceCh closed.
	if _, _, _, err := sh.Fence(); err != nil {
		t.Fatalf("second Fence: %v", err)
	}
	select {
	case <-sh.FenceCh():
	default:
		t.Fatalf("expected FenceCh still closed while fenced")
	}

	// 4. TruncateUnappliedSuffix on committed LSN-1 fails with ErrSuffixAlreadyApplied;
	//    truncating uncommitted tail (hook-fail at r1.LSN+1) to r1.LSN succeeds!
	if err := sh.TruncateUnappliedSuffix(0, 1, 0); !errors.Is(err, queue.ErrSuffixAlreadyApplied) {
		t.Fatalf("expected ErrSuffixAlreadyApplied, got %v", err)
	}
	if err := sh.RebuildFromWAL(0); !errors.Is(err, queue.ErrNeedCatchup) || !errors.Is(err, wal.ErrTruncateBelowCommitted) {
		t.Fatalf("expected RebuildFromWAL(0) to wrap BOTH ErrNeedCatchup and ErrTruncateBelowCommitted, got %v", err)
	}

	// UnfenceFollower clears fenced but keeps primary writes blocked (replicaOnly=true).
	sh.UnfenceFollower(3)
	if sh.IsFenced() || sh.Term() != 3 {
		t.Fatalf("after UnfenceFollower(3): fenced=%v term=%d", sh.IsFenced(), sh.Term())
	}
	if _, err := sh.Stage([]byte("blocked-on-follower")); !errors.Is(err, queue.ErrFenced) {
		t.Fatalf("expected Stage blocked on follower with ErrFenced, got %v", err)
	}
	// TruncateUnappliedSuffix is allowed on follower-only (clientWritesBlocked == true).
	st, _ := w.ShardState(shardID)
	_ = st
	// Resolve anchor hash for r1.LSN via ReplayShardRange.
	var anchorTerm, anchorHash uint64
	_ = w.ReplayShardRange(shardID, r1.LSN, r1.LSN, func(rec wal.Record) error {
		anchorTerm = rec.Term
		anchorHash = rec.PrefixHash
		return nil
	})
	if err := sh.TruncateUnappliedSuffix(r1.LSN, anchorTerm, anchorHash); err != nil {
		t.Fatalf("TruncateUnappliedSuffix(%d): %v", r1.LSN, err)
	}

	// 5. AppendTermBarrier bumps term & LSN cleanly.
	barrierLSN, err := sh.AppendTermBarrier(5)
	if err != nil {
		t.Fatalf("AppendTermBarrier(5): %v", err)
	}
	if sh.Term() != 5 || barrierLSN != r1.LSN+1 {
		t.Fatalf("after AppendTermBarrier(5): term=%d lsn=%d, want term=5 lsn=%d", sh.Term(), barrierLSN, r1.LSN+1)
	}
	sh.SetCommittedLSN(barrierLSN)
	if err := sh.FlushPendingReplicatedContext(ctx); err != nil {
		t.Fatalf("FlushPendingReplicatedContext: %v", err)
	}

	// 6. Unfence(6) reopens FenceCh and enables primary writes & WithTable.
	_, _, _, _ = sh.Fence()
	sh.Unfence(6)
	if sh.IsFenced() || sh.Term() != 6 {
		t.Fatalf("after Unfence(6): fenced=%v term=%d", sh.IsFenced(), sh.Term())
	}
	ch2 := sh.FenceCh()
	select {
	case <-ch2:
		t.Fatalf("expected fresh open FenceCh after Unfence")
	default:
	}

	// TruncateUnappliedSuffix MUST reject unfenced primary with ErrNotFenced.
	if err := sh.TruncateUnappliedSuffix(barrierLSN, 6, 0); !errors.Is(err, queue.ErrNotFenced) {
		t.Fatalf("expected ErrNotFenced on unfenced primary, got %v", err)
	}

	// 7. WithTable pins active table open until callback finishes (pauseAndDrainOps barrier).
	entered := make(chan struct{})
	release := make(chan struct{})
	withDone := make(chan error, 1)
	go func() {
		withDone <- sh.WithTable(func(tbl *Table) error {
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered

	wipeDone := make(chan error, 1)
	go func() {
		wipeDone <- sh.WipeForInstall()
	}()
	select {
	case err := <-wipeDone:
		t.Fatalf("WipeForInstall returned early while WithTable was active: %v", err)
	case <-time.After(25 * time.Millisecond):
	}
	close(release)
	if err := <-withDone; err != nil {
		t.Fatalf("WithTable: %v", err)
	}
	if err := <-wipeDone; err != nil {
		t.Fatalf("WipeForInstall after WithTable release: %v", err)
	}
	// WithTable returns ErrFenced while installing / needsCatchup.
	if err := sh.WithTable(func(*Table) error { return nil }); !errors.Is(err, queue.ErrFenced) {
		t.Fatalf("expected WithTable ErrFenced during install, got %v", err)
	}
	if err := sh.AbortSnapshotInstall(); err != nil {
		t.Fatalf("AbortSnapshotInstall: %v", err)
	}

	// 8. TruncateWALAnchor refuses below committed floor with wal.ErrTruncateBelowCommitted,
	//    and sets term=0 unconditionally on an uncommitted shard!
	if err := sh.TruncateWALAnchor(0, 0, 0); !errors.Is(err, wal.ErrTruncateBelowCommitted) {
		t.Fatalf("expected TruncateWALAnchor(0,0,0) below committed to fail with ErrTruncateBelowCommitted, got %v", err)
	}
	wFresh, err := wal.Open(sim.NewSimFS(sim.NewRand(7809)), wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open fresh: %v", err)
	}
	defer func() { _ = wFresh.Close() }()
	shFresh, err := OpenShard(ctx, ShardOptions{
		ShardID:        26,
		VShard:         26,
		WAL:            wFresh,
		Clock:          clk,
		Term:           5,
		CommitTracking: true,
	})
	if err != nil {
		t.Fatalf("OpenShard fresh: %v", err)
	}
	defer func() { _ = shFresh.Close() }()
	if _, err := shFresh.Stage([]byte("uncommitted")); err != nil {
		t.Fatalf("Stage fresh: %v", err)
	}
	if _, _, _, err := shFresh.Fence(); err != nil {
		t.Fatalf("Fence fresh: %v", err)
	}
	if err := shFresh.TruncateWALAnchor(0, 0, 0); err != nil {
		t.Fatalf("TruncateWALAnchor(0,0,0) on uncommitted shard: %v", err)
	}
	if shFresh.Term() != 0 {
		t.Fatalf("TruncateWALAnchor(0,0,0) term = %d, want 0", shFresh.Term())
	}
}
