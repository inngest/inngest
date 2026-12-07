package engine_test

import (
	"context"
	"encoding/binary"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
)

// slowSyncWALFS wraps a sys.FileStore so Fdatasync advances clk by a
// dynamically configurable delay, simulating local WAL fsync latency without
// wall-clock sleeps.
type slowSyncWALFS struct {
	sys.FileStore
	clk     *sim.SimClock
	delayNS atomic.Int64
}

func newSlowSyncWALFS(base sys.FileStore, clk *sim.SimClock, delay time.Duration) *slowSyncWALFS {
	fs := &slowSyncWALFS{FileStore: base, clk: clk}
	fs.delayNS.Store(int64(delay))
	return fs
}

func (fs *slowSyncWALFS) SetDelay(d time.Duration) {
	fs.delayNS.Store(int64(d))
}

func (fs *slowSyncWALFS) Open(name string) (sys.File, error) {
	f, err := fs.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &slowSyncWALFile{File: f, fs: fs}, nil
}

type slowSyncWALFile struct {
	sys.File
	fs *slowSyncWALFS
}

func (f *slowSyncWALFile) Fdatasync() error {
	if d := time.Duration(f.fs.delayNS.Load()); d > 0 {
		f.fs.clk.Advance(d)
	}
	return f.File.Fdatasync()
}

type primaryLatencyLocalSyncHook struct {
	fn func(ctx context.Context, rec wal.Record, waitLocal func() error) error
}

func (h *primaryLatencyLocalSyncHook) OnMutation(ctx context.Context, rec wal.Record) error {
	return h.fn(ctx, rec, nil)
}

func (h *primaryLatencyLocalSyncHook) OnMutationWithLocalSync(ctx context.Context, rec wal.Record, waitLocal func() error) error {
	return h.fn(ctx, rec, waitLocal)
}

func makePrimaryLatencyULID(seq uint64) ulid.ULID {
	var id ulid.ULID
	binary.BigEndian.PutUint64(id[8:], seq)
	id[0] = 0x01
	return id
}

func TestPrimaryLocalApplyLatencyExcludesSlowFollowerQuorumWait(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := newSlowSyncWALFS(sim.NewSimFS(sim.NewRand(10101)), clk, 500*time.Microsecond)

	var (
		eng            *engine.Engine
		seenQueueDepth atomic.Uint32
		hookCalls      atomic.Int64
	)
	hook := &primaryLatencyLocalSyncHook{
		fn: func(_ context.Context, rec wal.Record, waitLocal func() error) error {
			hookCalls.Add(1)
			if d := eng.Telemetry().QueueDepth; d > seenQueueDepth.Load() {
				seenQueueDepth.Store(d)
			}
			// Run local WAL durability immediately (<1ms on SimClock).
			if waitLocal != nil {
				if err := waitLocal(); err != nil {
					return err
				}
			}
			// Simulate a slow follower quorum ack wait (100ms).
			clk.Advance(100 * time.Millisecond)
			eng.SetCommittedLSN(rec.LSN)
			return nil
		},
	}

	var err error
	eng, err = engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithWALStore(walFS, wal.WithPerShardLSN(true)),
		engine.WithReplicationHook(hook),
		engine.WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	id1 := makePrimaryLatencyULID(1)
	if _, err := eng.CreateRecord(ctx, statestore.CreateRecordReq{
		ID:     id1,
		Meta:   statestore.RecordMeta{ID: id1, Body: []byte(`{"v":1}`)},
		Events: [][]byte{[]byte(`{"name":"evt"}`)},
	}); err != nil {
		t.Fatalf("CreateRecord: %v", err)
	}
	if _, err := eng.AppendItem(ctx, statestore.AppendItemReq{
		ID:     id1,
		ItemID: "step-1",
		Data:   []byte(`"ok"`),
	}); err != nil {
		t.Fatalf("AppendItem: %v", err)
	}
	if err := eng.UpdateRecordMeta(ctx, id1, statestore.MetaPatch{
		Body:        []byte(`{"v":2}`),
		ReplaceBody: true,
	}); err != nil {
		t.Fatalf("UpdateRecordMeta: %v", err)
	}
	if err := eng.PutSubRecord(ctx, id1, statestore.PutSubRecordReq{
		Record: statestore.SubRecord{
			Label:   "defer",
			Key:     "k1",
			Status:  1,
			Payload: []byte(`{"p":1}`),
		},
	}); err != nil {
		t.Fatalf("PutSubRecord: %v", err)
	}
	if _, err := eng.SaveMailboxItem(ctx, id1, statestore.MailboxAppendReq{
		Mailbox: "mb-1",
		ItemID:  "msg-1",
		Value:   []byte(`"hello"`),
		ItemTag: "mb-1",
	}); err != nil {
		t.Fatalf("SaveMailboxItem: %v", err)
	}
	if _, err := eng.CreateRecord(ctx, statestore.CreateRecordReq{
		ID:              id1,
		Meta:            statestore.RecordMeta{ID: id1, Body: []byte(`{"v":3}`)},
		Events:          [][]byte{[]byte(`{"name":"evt"}`)},
		ReplaceIfExists: true,
	}); err != nil {
		t.Fatalf("CreateRecord(ReplaceIfExists): %v", err)
	}
	if err := eng.DeleteRecord(ctx, statestore.DeleteRecordReq{ID: id1}); err != nil {
		t.Fatalf("DeleteRecord: %v", err)
	}

	if hookCalls.Load() < 7 {
		t.Fatalf("expected at least 7 LocalSyncReplicationHook calls, got %d", hookCalls.Load())
	}
	if seenQueueDepth.Load() == 0 {
		t.Fatalf("expected non-zero QueueDepth while mutation was in flight")
	}

	tel := eng.Telemetry()
	if tel.QueueDepth != 0 {
		t.Fatalf("QueueDepth at rest = %d, want 0", tel.QueueDepth)
	}
	if tel.LocalApplyP99US == 0 {
		t.Fatalf("LocalApplyP99US = 0, want > 0 (500us local WAL sync)")
	}
	if tel.LocalApplyP99US >= 10_000 {
		t.Fatalf("LocalApplyP99US = %dus, want < 10000us (must exclude 100ms follower quorum ack wait)", tel.LocalApplyP99US)
	}
}

func TestPrimaryLocalApplyLatencyDetectsSlowLocalWALSync(t *testing.T) {
	t.Run("replicated_local_sync", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		walFS := newSlowSyncWALFS(sim.NewSimFS(sim.NewRand(10201)), clk, 0)

		var eng *engine.Engine
		hook := &primaryLatencyLocalSyncHook{
			fn: func(_ context.Context, rec wal.Record, waitLocal func() error) error {
				if waitLocal != nil {
					if err := waitLocal(); err != nil {
						return err
					}
				}
				// Even with an extra 500ms follower wait after local WAL sync,
				// LocalApplyP99US should reflect the 80ms local WAL sync only.
				clk.Advance(500 * time.Millisecond)
				eng.SetCommittedLSN(rec.LSN)
				return nil
			},
		}

		var err error
		eng, err = engine.New(
			engine.WithClock(clk),
			engine.WithShardID(1),
			engine.WithArenaBytes(4<<20),
			engine.WithMaxRuns(256),
			engine.WithWALStore(walFS, wal.WithPerShardLSN(true)),
			engine.WithReplicationHook(hook),
			engine.WithKeyTTL(24*time.Hour),
		)
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer func() { _ = eng.Close() }()

		// Warm up initial WAL segment creation before injecting slow Fdatasync.
		id := makePrimaryLatencyULID(10)
		if _, err := eng.CreateRecord(ctx, statestore.CreateRecordReq{
			ID:     id,
			Meta:   statestore.RecordMeta{ID: id, Body: []byte(`{"v":1}`)},
			Events: [][]byte{[]byte(`{"name":"evt"}`)},
		}); err != nil {
			t.Fatalf("CreateRecord: %v", err)
		}

		walFS.SetDelay(80 * time.Millisecond)
		if _, err := eng.AppendItem(ctx, statestore.AppendItemReq{
			ID:     id,
			ItemID: "step-1",
			Data:   []byte(`"slow-local-wal"`),
		}); err != nil {
			t.Fatalf("AppendItem: %v", err)
		}

		tel := eng.Telemetry()
		if tel.LocalApplyP99US < 80_000 {
			t.Fatalf("LocalApplyP99US = %dus, want >= 80000us (80ms slow local WAL sync)", tel.LocalApplyP99US)
		}
		if tel.LocalApplyP99US >= 150_000 {
			t.Fatalf("LocalApplyP99US = %dus, want < 150000us (must exclude 500ms follower wait)", tel.LocalApplyP99US)
		}
	})

	t.Run("standalone", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		walFS := newSlowSyncWALFS(sim.NewSimFS(sim.NewRand(10202)), clk, 80*time.Millisecond)

		eng, err := engine.New(
			engine.WithClock(clk),
			engine.WithShardID(1),
			engine.WithArenaBytes(4<<20),
			engine.WithMaxRuns(256),
			engine.WithWALStore(walFS, wal.WithPerShardLSN(true)),
			engine.WithKeyTTL(24*time.Hour),
		)
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer func() { _ = eng.Close() }()

		id := makePrimaryLatencyULID(20)
		if _, err := eng.CreateRecord(ctx, statestore.CreateRecordReq{
			ID:     id,
			Meta:   statestore.RecordMeta{ID: id, Body: []byte(`{"v":1}`)},
			Events: [][]byte{[]byte(`{"name":"evt"}`)},
		}); err != nil {
			t.Fatalf("CreateRecord: %v", err)
		}

		tel := eng.Telemetry()
		if tel.LocalApplyP99US < 80_000 {
			t.Fatalf("LocalApplyP99US = %dus, want >= 80000us (80ms slow local WAL sync)", tel.LocalApplyP99US)
		}
	})
}

func TestPrimaryLocalApplyLatencyTimeWindowExpiry(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := newSlowSyncWALFS(sim.NewSimFS(sim.NewRand(10301)), clk, 80*time.Millisecond)

	var eng *engine.Engine
	hook := &primaryLatencyLocalSyncHook{
		fn: func(_ context.Context, rec wal.Record, waitLocal func() error) error {
			if waitLocal != nil {
				if err := waitLocal(); err != nil {
					return err
				}
			}
			clk.Advance(2 * time.Millisecond)
			eng.SetCommittedLSN(rec.LSN)
			return nil
		},
	}

	var err error
	eng, err = engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithWALStore(walFS, wal.WithPerShardLSN(true)),
		engine.WithReplicationHook(hook),
		engine.WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	id := makePrimaryLatencyULID(30)
	if _, err := eng.CreateRecord(ctx, statestore.CreateRecordReq{
		ID:     id,
		Meta:   statestore.RecordMeta{ID: id, Body: []byte(`{"v":1}`)},
		Events: [][]byte{[]byte(`{"name":"evt"}`)},
	}); err != nil {
		t.Fatalf("CreateRecord: %v", err)
	}

	if got := eng.Telemetry().LocalApplyP99US; got < 80_000 {
		t.Fatalf("spike LocalApplyP99US = %dus, want >= 80000us", got)
	}

	// Still inside the 10s sliding window: spike remains visible.
	clk.Advance(5 * time.Second)
	if got := eng.Telemetry().LocalApplyP99US; got < 80_000 {
		t.Fatalf("mid-window LocalApplyP99US = %dus, want >= 80000us", got)
	}

	// Advance past the 10s window while idle: P99 must decay cleanly back to 0.
	clk.Advance(5*time.Second + 100*time.Millisecond)
	if got := eng.Telemetry().LocalApplyP99US; got != 0 {
		t.Fatalf("expired LocalApplyP99US = %dus, want 0", got)
	}

	// Subsequent fast write after expiry must report only the new fast latency,
	// without the expired 80ms spike pinning P99.
	walFS.SetDelay(500 * time.Microsecond)
	if _, err := eng.AppendItem(ctx, statestore.AppendItemReq{
		ID:     id,
		ItemID: "step-fast",
		Data:   []byte(`"recovered"`),
	}); err != nil {
		t.Fatalf("AppendItem(fast): %v", err)
	}
	got := eng.Telemetry().LocalApplyP99US
	if got == 0 || got >= 10_000 {
		t.Fatalf("recovered LocalApplyP99US = %dus, want in (0, 10000)", got)
	}
}

func TestPrimaryLocalApplyLatencyFailedHookSkippingWaitLocalDoesNotPollute(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := newSlowSyncWALFS(sim.NewSimFS(sim.NewRand(10401)), clk, 500*time.Microsecond)

	var (
		eng            *engine.Engine
		failHook       atomic.Bool
		leakedWaitDone = make(chan struct{})
	)
	errHookAborted := errors.New("quorum aborted before waitLocal")
	hook := &primaryLatencyLocalSyncHook{
		fn: func(_ context.Context, rec wal.Record, waitLocal func() error) error {
			if failHook.Load() {
				// Simulate a slow failed hook that returns without calling
				// waitLocal (for example, demotion/cancel during replication
				// setup). Also verify a leaked goroutine calling waitLocal
				// after return cannot pollute LocalApplyP99US.
				clk.Advance(250 * time.Millisecond)
				if waitLocal != nil {
					go func() {
						defer close(leakedWaitDone)
						_ = waitLocal()
					}()
				}
				return errHookAborted
			}
			if waitLocal != nil {
				if err := waitLocal(); err != nil {
					return err
				}
			}
			eng.SetCommittedLSN(rec.LSN)
			return nil
		},
	}

	var err error
	eng, err = engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithWALStore(walFS, wal.WithPerShardLSN(true)),
		engine.WithReplicationHook(hook),
		engine.WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// First mutation fails inside hook without calling waitLocal.
	failHook.Store(true)
	id1 := makePrimaryLatencyULID(40)
	if _, err := eng.CreateRecord(ctx, statestore.CreateRecordReq{
		ID:     id1,
		Meta:   statestore.RecordMeta{ID: id1, Body: []byte(`{"v":1}`)},
		Events: [][]byte{[]byte(`{"name":"evt"}`)},
	}); err == nil {
		t.Fatalf("CreateRecord unexpectedly succeeded when hook failed")
	}
	<-leakedWaitDone

	tel := eng.Telemetry()
	if tel.QueueDepth != 0 {
		t.Fatalf("QueueDepth after failed hook = %d, want 0", tel.QueueDepth)
	}
	if tel.LocalApplyP99US != 0 {
		t.Fatalf("LocalApplyP99US after failed hook skipping waitLocal = %dus, want 0", tel.LocalApplyP99US)
	}

	// Now succeed with a fast local WAL sync, then fail another mutation
	// without calling waitLocal; the 250ms failure must not inflate P99.
	failHook.Store(false)
	id2 := makePrimaryLatencyULID(41)
	if _, err := eng.CreateRecord(ctx, statestore.CreateRecordReq{
		ID:     id2,
		Meta:   statestore.RecordMeta{ID: id2, Body: []byte(`{"v":1}`)},
		Events: [][]byte{[]byte(`{"name":"evt"}`)},
	}); err != nil {
		t.Fatalf("CreateRecord(fast): %v", err)
	}
	telFast := eng.Telemetry()
	if telFast.LocalApplyP99US == 0 || telFast.LocalApplyP99US >= 10_000 {
		t.Fatalf("fast LocalApplyP99US = %dus, want in (0, 10000)", telFast.LocalApplyP99US)
	}

	leakedWaitDone = make(chan struct{})
	failHook.Store(true)
	if _, err := eng.AppendItem(ctx, statestore.AppendItemReq{
		ID:     id2,
		ItemID: "step-fail",
		Data:   []byte(`"fail"`),
	}); err == nil {
		t.Fatalf("AppendItem unexpectedly succeeded when hook failed")
	}
	<-leakedWaitDone

	telAfterSecondFail := eng.Telemetry()
	if telAfterSecondFail.QueueDepth != 0 {
		t.Fatalf("QueueDepth after second failed hook = %d, want 0", telAfterSecondFail.QueueDepth)
	}
	if telAfterSecondFail.LocalApplyP99US >= 10_000 {
		t.Fatalf("LocalApplyP99US = %dus, want < 10000us (failed hook must not pollute)", telAfterSecondFail.LocalApplyP99US)
	}
}

func TestPrimaryLocalApplyLatencyMutationObserverExcludesPostWaitWALDelay(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := newSlowSyncWALFS(sim.NewSimFS(sim.NewRand(10501)), clk, 500*time.Microsecond)

	var (
		eng            *engine.Engine
		seenQueueDepth atomic.Uint32
		failObs        atomic.Bool
	)
	obs := func(rec wal.Record, waitWAL func() error) error {
		if d := eng.Telemetry().QueueDepth; d > seenQueueDepth.Load() {
			seenQueueDepth.Store(d)
		}
		if failObs.Load() {
			clk.Advance(300 * time.Millisecond)
			return errors.New("observer aborted before waitWAL")
		}
		if err := waitWAL(); err != nil {
			return err
		}
		// Post-waitWAL delay simulates remote replication wait; must be excluded.
		clk.Advance(150 * time.Millisecond)
		eng.SetCommittedLSN(rec.LSN)
		return nil
	}

	var err error
	eng, err = engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithWALStore(walFS, wal.WithPerShardLSN(true)),
		engine.WithMutationObserver(obs),
		engine.WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	id := makePrimaryLatencyULID(50)
	if _, err := eng.CreateRecord(ctx, statestore.CreateRecordReq{
		ID:     id,
		Meta:   statestore.RecordMeta{ID: id, Body: []byte(`{"v":1}`)},
		Events: [][]byte{[]byte(`{"name":"evt"}`)},
	}); err != nil {
		t.Fatalf("CreateRecord: %v", err)
	}
	if _, err := eng.AppendItem(ctx, statestore.AppendItemReq{
		ID:     id,
		ItemID: "step-1",
		Data:   []byte(`"ok"`),
	}); err != nil {
		t.Fatalf("AppendItem: %v", err)
	}

	if seenQueueDepth.Load() == 0 {
		t.Fatalf("expected non-zero QueueDepth inside MutationObserver")
	}
	tel := eng.Telemetry()
	if tel.QueueDepth != 0 {
		t.Fatalf("QueueDepth at rest = %d, want 0", tel.QueueDepth)
	}
	if tel.LocalApplyP99US < 500 || tel.LocalApplyP99US >= 10_000 {
		t.Fatalf("LocalApplyP99US = %dus, want in [500, 10000) (exclude 150ms post-waitWAL delay)", tel.LocalApplyP99US)
	}

	// Observer failing without calling waitWAL must not pollute LocalApplyP99US.
	failObs.Store(true)
	if _, err := eng.AppendItem(ctx, statestore.AppendItemReq{
		ID:     id,
		ItemID: "step-fail",
		Data:   []byte(`"fail"`),
	}); err == nil {
		t.Fatalf("AppendItem unexpectedly succeeded when observer failed")
	}
	telAfterFail := eng.Telemetry()
	if telAfterFail.QueueDepth != 0 {
		t.Fatalf("QueueDepth after failed observer = %d, want 0", telAfterFail.QueueDepth)
	}
	if telAfterFail.LocalApplyP99US >= 10_000 {
		t.Fatalf("LocalApplyP99US = %dus, want < 10000us (failed observer must not pollute)", telAfterFail.LocalApplyP99US)
	}
}

func TestPrimaryLocalApplyLatencyApplyReplicatedAndReplayDoNotPollute(t *testing.T) {
	ctx := context.Background()
	primaryClk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	rawPrimaryWAL := sim.NewSimFS(sim.NewRand(10601))

	var (
		mu   sync.Mutex
		recs []wal.Record
		prim *engine.Engine
	)
	var err error
	prim, err = engine.New(
		engine.WithClock(primaryClk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithWALStore(rawPrimaryWAL, wal.WithPerShardLSN(true)),
		engine.WithMutationObserver(func(rec wal.Record, waitWAL func() error) error {
			if err := waitWAL(); err != nil {
				return err
			}
			mu.Lock()
			cp := rec
			cp.Payload = append([]byte(nil), rec.Payload...)
			recs = append(recs, cp)
			mu.Unlock()
			prim.SetCommittedLSN(rec.LSN)
			return nil
		}),
		engine.WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("primary engine.New: %v", err)
	}

	id := makePrimaryLatencyULID(60)
	if _, err := prim.CreateRecord(ctx, statestore.CreateRecordReq{
		ID:     id,
		Meta:   statestore.RecordMeta{ID: id, Body: []byte(`{"v":1}`)},
		Events: [][]byte{[]byte(`{"name":"evt"}`)},
	}); err != nil {
		t.Fatalf("CreateRecord: %v", err)
	}
	if _, err := prim.AppendItem(ctx, statestore.AppendItemReq{
		ID:     id,
		ItemID: "step-1",
		Data:   []byte(`"ok"`),
	}); err != nil {
		t.Fatalf("AppendItem: %v", err)
	}
	if err := prim.UpdateRecordMeta(ctx, id, statestore.MetaPatch{
		Body:        []byte(`{"v":2}`),
		ReplaceBody: true,
	}); err != nil {
		t.Fatalf("UpdateRecordMeta: %v", err)
	}
	lastLSN := prim.CommittedLSN()
	if err := prim.Close(); err != nil {
		t.Fatalf("primary Close: %v", err)
	}
	if len(recs) < 3 {
		t.Fatalf("expected >= 3 replicated WAL records, got %d", len(recs))
	}

	// 1. Follower ApplyReplicated with slow local WAL sync must not pollute
	// LocalApplyP99US or QueueDepth.
	follClk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	follWAL := newSlowSyncWALFS(sim.NewSimFS(sim.NewRand(10602)), follClk, 50*time.Millisecond)
	foll, err := engine.New(
		engine.WithClock(follClk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithWALStore(follWAL, wal.WithPerShardLSN(true)),
		engine.WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("follower engine.New: %v", err)
	}
	defer func() { _ = foll.Close() }()

	if err := foll.ApplyReplicated(recs); err != nil {
		t.Fatalf("ApplyReplicated: %v", err)
	}
	if tel := foll.Telemetry(); tel.LocalApplyP99US != 0 || tel.QueueDepth != 0 {
		t.Fatalf("follower Telemetry after ApplyReplicated = %+v, want LocalApplyP99US=0 QueueDepth=0", tel)
	}

	// 2. WAL replay (RebuildFromWAL) must not pollute LocalApplyP99US or QueueDepth.
	replayClk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	replayWAL := newSlowSyncWALFS(rawPrimaryWAL, replayClk, 50*time.Millisecond)
	rebuilt, err := engine.New(
		engine.WithClock(replayClk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithWALStore(replayWAL, wal.WithPerShardLSN(true)),
		engine.WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("rebuilt engine.New: %v", err)
	}
	defer func() { _ = rebuilt.Close() }()

	if err := rebuilt.RebuildFromWAL(lastLSN); err != nil {
		t.Fatalf("RebuildFromWAL: %v", err)
	}
	if tel := rebuilt.Telemetry(); tel.LocalApplyP99US != 0 || tel.QueueDepth != 0 {
		t.Fatalf("rebuilt Telemetry after RebuildFromWAL = %+v, want LocalApplyP99US=0 QueueDepth=0", tel)
	}
}

func TestPrimaryLocalApplyLatencyZeroMonoClockAndConcurrentRace(t *testing.T) {
	t.Run("mono_zero_and_wraparound_non_resurrection", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		if clk.MonoNow() != 0 {
			t.Fatalf("expected fresh SimClock MonoNow() == 0, got %v", clk.MonoNow())
		}
		walFS := newSlowSyncWALFS(sim.NewSimFS(sim.NewRand(10701)), clk, 0)

		eng, err := engine.New(
			engine.WithClock(clk),
			engine.WithShardID(1),
			engine.WithArenaBytes(4<<20),
			engine.WithMaxRuns(256),
			engine.WithWALStore(walFS, wal.WithPerShardLSN(true)),
			engine.WithKeyTTL(60*24*time.Hour),
		)
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer func() { _ = eng.Close() }()

		// Record 0us sample at MonoNow() == 0 (bit 31 valid flag keeps packed != 0).
		id0 := makePrimaryLatencyULID(70)
		if _, err := eng.CreateRecord(ctx, statestore.CreateRecordReq{
			ID:     id0,
			Meta:   statestore.RecordMeta{ID: id0, Body: []byte(`{"v":1}`)},
			Events: [][]byte{[]byte(`{"name":"evt"}`)},
		}); err != nil {
			t.Fatalf("CreateRecord(0us): %v", err)
		}
		if tel := eng.Telemetry(); tel.LocalApplyP99US != 0 || tel.QueueDepth != 0 {
			t.Fatalf("Telemetry after 0us write at MonoNow=0 = %+v, want LocalApplyP99US=0 QueueDepth=0", tel)
		}

		// Record a 2ms sample starting at MonoNow() == 0.
		walFS.SetDelay(2 * time.Millisecond)
		if _, err := eng.AppendItem(ctx, statestore.AppendItemReq{
			ID:     id0,
			ItemID: "step-2ms",
			Data:   []byte(`"2ms"`),
		}); err != nil {
			t.Fatalf("AppendItem(2ms): %v", err)
		}
		if got := eng.Telemetry().LocalApplyP99US; got < 2000 {
			t.Fatalf("LocalApplyP99US = %dus, want >= 2000us", got)
		}

		// Expire past 10s so Telemetry() lazily CAS-zeros the expired slot.
		clk.Advance(15 * time.Second)
		if got := eng.Telemetry().LocalApplyP99US; got != 0 {
			t.Fatalf("expired LocalApplyP99US = %dus, want 0", got)
		}

		// Advance across 32-bit monotonic millisecond wraparound (~49.7 days)
		// back to the same uint32 ms timestamp; cleared slot must not resurrect.
		const wrapPeriod = time.Duration(uint64(1)<<32) * time.Millisecond
		clk.Advance(wrapPeriod - 15*time.Second)
		if got := eng.Telemetry().LocalApplyP99US; got != 0 {
			t.Fatalf("post-wraparound LocalApplyP99US = %dus, want 0 (must not resurrect)", got)
		}
	})

	t.Run("concurrent_mutations_and_telemetry_race", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		walFS := newSlowSyncWALFS(sim.NewSimFS(sim.NewRand(10702)), clk, 100*time.Microsecond)

		var eng *engine.Engine
		hook := &primaryLatencyLocalSyncHook{
			fn: func(_ context.Context, rec wal.Record, waitLocal func() error) error {
				if waitLocal != nil {
					if err := waitLocal(); err != nil {
						return err
					}
				}
				eng.SetCommittedLSN(rec.LSN)
				return nil
			},
		}

		var err error
		eng, err = engine.New(
			engine.WithClock(clk),
			engine.WithShardID(1),
			engine.WithArenaBytes(8<<20),
			engine.WithMaxRuns(512),
			engine.WithWALStore(walFS, wal.WithPerShardLSN(true)),
			engine.WithReplicationHook(hook),
			engine.WithKeyTTL(24*time.Hour),
		)
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer func() { _ = eng.Close() }()

		const (
			numWriters      = 8
			writesPerWriter = 16
			numReaders      = 4
		)
		var (
			writersWG sync.WaitGroup
			readersWG sync.WaitGroup
			stopRead  atomic.Bool
			writeErr  atomic.Value
		)

		for r := 0; r < numReaders; r++ {
			readersWG.Add(1)
			go func() {
				defer readersWG.Done()
				for !stopRead.Load() {
					_ = eng.Telemetry()
				}
			}()
		}

		for w := 0; w < numWriters; w++ {
			writersWG.Add(1)
			go func(worker int) {
				defer writersWG.Done()
				for i := 0; i < writesPerWriter; i++ {
					seq := uint64(1000 + worker*writesPerWriter + i)
					id := makePrimaryLatencyULID(seq)
					if _, err := eng.CreateRecord(ctx, statestore.CreateRecordReq{
						ID:     id,
						Meta:   statestore.RecordMeta{ID: id, Body: []byte(`{"v":1}`)},
						Events: [][]byte{[]byte(`{"name":"evt"}`)},
					}); err != nil {
						writeErr.Store(err)
						return
					}
				}
			}(w)
		}

		writersWG.Wait()
		stopRead.Store(true)
		readersWG.Wait()

		if v := writeErr.Load(); v != nil {
			t.Fatalf("concurrent write error: %v", v)
		}
		tel := eng.Telemetry()
		if tel.QueueDepth != 0 {
			t.Fatalf("QueueDepth after concurrent writes = %d, want 0", tel.QueueDepth)
		}
		if tel.LocalApplyP99US == 0 {
			t.Fatalf("LocalApplyP99US after concurrent writes = 0, want > 0")
		}
	})
}

type dynamicSlowColdReadFS struct {
	sys.FileStore
	clk     *sim.SimClock
	delayNS atomic.Int64
}

func newDynamicSlowColdReadFS(base sys.FileStore, clk *sim.SimClock, delay time.Duration) *dynamicSlowColdReadFS {
	fs := &dynamicSlowColdReadFS{FileStore: base, clk: clk}
	fs.delayNS.Store(int64(delay))
	return fs
}

func (fs *dynamicSlowColdReadFS) SetDelay(d time.Duration) {
	fs.delayNS.Store(int64(d))
}

func (fs *dynamicSlowColdReadFS) Open(name string) (sys.File, error) {
	f, err := fs.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(name, "blk-") {
		return &dynamicSlowColdReadFile{File: f, fs: fs}, nil
	}
	return f, nil
}

type dynamicSlowColdReadFile struct {
	sys.File
	fs *dynamicSlowColdReadFS
}

func (f *dynamicSlowColdReadFile) Pread(p []byte, off int64) (int, error) {
	if d := time.Duration(f.fs.delayNS.Load()); d > 0 {
		f.fs.clk.Advance(d)
	}
	return f.File.Pread(p, off)
}

func TestTelemetryDiskReadP99USTimeWindowExpiry(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(10801))
	coldFS := newDynamicSlowColdReadFS(sim.NewSimFS(sim.NewRand(10802)), clk, 60*time.Millisecond)

	eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithWALStore(walFS, wal.WithPerShardLSN(true)),
		engine.WithColdStore(coldFS, cold.WithSyncIO(true)),
		engine.WithKeyTTL(60*24*time.Hour),
	)
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	id := makePrimaryLatencyULID(80)
	if _, err := eng.CreateRecord(ctx, statestore.CreateRecordReq{
		ID:     id,
		Meta:   statestore.RecordMeta{ID: id, Body: []byte(`{"v":1}`)},
		Events: [][]byte{[]byte(`{"name":"evt"}`)},
	}); err != nil {
		t.Fatalf("CreateRecord: %v", err)
	}
	if _, err := eng.AppendItem(ctx, statestore.AppendItemReq{
		ID:     id,
		ItemID: "step-1",
		Data:   []byte(`"cold-val"`),
	}); err != nil {
		t.Fatalf("AppendItem: %v", err)
	}
	if err := eng.FlushRun(id); err != nil {
		t.Fatalf("FlushRun: %v", err)
	}

	// Trigger a 60ms cold read spike.
	if _, err := eng.LoadSections(ctx, id, statestore.SectionMeta|statestore.SectionOrder); err != nil {
		t.Fatalf("LoadSections(cold): %v", err)
	}
	if got := eng.Telemetry().DiskReadP99US; got < 60_000 {
		t.Fatalf("spike DiskReadP99US = %dus, want >= 60000us", got)
	}

	// Mid-window (5s): spike must still be visible.
	clk.Advance(5 * time.Second)
	if got := eng.Telemetry().DiskReadP99US; got < 60_000 {
		t.Fatalf("mid-window DiskReadP99US = %dus, want >= 60000us", got)
	}

	// Past 10s window: DiskReadP99US must decay cleanly back to 0 and lazily
	// clear the expired slot.
	clk.Advance(5*time.Second + 100*time.Millisecond)
	if got := eng.Telemetry().DiskReadP99US; got != 0 {
		t.Fatalf("expired DiskReadP99US = %dus, want 0", got)
	}

	// Advance across 32-bit ms wraparound (~49.7 days): cleared slot must not
	// resurrect.
	const wrapPeriod = time.Duration(uint64(1)<<32) * time.Millisecond
	clk.Advance(wrapPeriod - (10*time.Second + 100*time.Millisecond))
	if got := eng.Telemetry().DiskReadP99US; got != 0 {
		t.Fatalf("post-wraparound DiskReadP99US = %dus, want 0", got)
	}

	// Subsequent fast cold read after expiry must report only the new fast
	// latency without the expired 60ms spike pinning P99.
	coldFS.SetDelay(1 * time.Millisecond)
	if _, err := eng.LoadSections(ctx, id, statestore.SectionMeta|statestore.SectionOrder); err != nil {
		t.Fatalf("LoadSections(fast cold): %v", err)
	}
	got := eng.Telemetry().DiskReadP99US
	if got < 1000 || got >= 10_000 {
		t.Fatalf("recovered DiskReadP99US = %dus, want in [1000, 10000)", got)
	}
}
