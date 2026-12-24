package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

type overlayTestReplHook func(ctx context.Context, rec wal.Record) error

func (f overlayTestReplHook) OnMutation(ctx context.Context, rec wal.Record) error {
	return f(ctx, rec)
}

func overlayTestULID(n uint64) ulid.ULID {
	var id ulid.ULID
	id[0] = byte(n >> 40)
	id[1] = byte(n >> 32)
	id[2] = byte(n >> 24)
	id[3] = byte(n >> 16)
	id[4] = byte(n >> 8)
	id[5] = byte(n)
	id[14] = byte(n >> 8)
	id[15] = byte(n)
	return id
}

// TestRunOverlayBufferPoolFloorClassification verifies ceiling allocation in
// getRunBuf across all 13 size classes (256 B .. 1 MiB) + jumbo unpooled
// buffers (> 1 MiB), and floor classification in putRunBuf so undersized
// buffers can never poison a larger pool tier.
func TestRunOverlayBufferPoolFloorClassification(t *testing.T) {
	for cls := 0; cls < numRunBufClasses; cls++ {
		wantCap := 1 << (minRunBufShift + cls)
		req := wantCap
		if cls > 0 {
			req = (1 << (minRunBufShift + cls - 1)) + 1
		}
		b := getRunBuf(req)
		require.Equal(t, cls, b.class, "class for req=%d", req)
		require.GreaterOrEqual(t, cap(b.b), wantCap, "cap for req=%d", req)
		require.Equal(t, 0, len(b.b))
		putRunBuf(b)
	}

	// 0 returns nil; 1..256 B maps to class 0 (256 B).
	require.Nil(t, getRunBuf(0))
	for _, n := range []int{1, 17, 255, 256} {
		b := getRunBuf(n)
		require.Equal(t, 0, b.class)
		require.GreaterOrEqual(t, cap(b.b), 256)
		putRunBuf(b)
	}

	// Jumbo (> 1 MiB) allocates exact unpooled buffer with class == -1.
	jumboSize := (1 << maxRunPoolBufShift) + 4096
	jb := getRunBuf(jumboSize)
	require.Equal(t, -1, jb.class)
	require.GreaterOrEqual(t, cap(jb.b), jumboSize)
	putRunBuf(jb)

	// Floor classification on putRunBuf: a buffer with cap=700 (between 512 and
	// 1024) MUST be classified by floor into class 1 (512 B), NOT class 2 (1024 B),
	// even if its stored class field was mis-set to 2!
	undersized := &runOBuf{
		b:     make([]byte, 0, 700),
		class: 2,
	}
	putRunBuf(undersized)
	for i := 0; i < 16; i++ {
		got := getRunBuf(1024)
		require.GreaterOrEqual(t, cap(got.b), 1024, "class 2 poisoned by undersized buffer (cap=%d)", cap(got.b))
		putRunBuf(got)
	}

	// Buffer smaller than min class (cap=128) is dropped, never pooled into class 0.
	tiny := &runOBuf{b: make([]byte, 0, 128), class: 0}
	putRunBuf(tiny)
	for i := 0; i < 16; i++ {
		got := getRunBuf(256)
		require.GreaterOrEqual(t, cap(got.b), 256, "class 0 poisoned by tiny buffer (cap=%d)", cap(got.b))
		putRunBuf(got)
	}
}

// TestValidateRunWALPayloadFastZeroAllocs verifies that
// validateRunWALPayloadFast performs 0 heap allocations across all 14 Run WAL
// opcodes and rejects truncated/corrupt frames with parity against decodeWALRecord.
func TestValidateRunWALPayloadFastZeroAllocs(t *testing.T) {
	id := overlayTestULID(9001)
	nowMS := int64(1_770_000_000_000)
	var rk [16]byte
	copy(rk[:], "route-key-000001")

	must := func(b []byte, err error) []byte {
		t.Helper()
		require.NoError(t, err)
		return b
	}

	createHdr := hotRunHeader{
		RunID:           id,
		QueueRoutingKey: rk,
		EventSize:       7,
		StateSize:       7,
	}
	metaAux, err := encodeMetaAux([]byte(`{"k":"v"}`), metaAuxKeys{})
	require.NoError(t, err)
	encEvts, err := encodeEvents([][]byte{[]byte(`{"e":1}`)})
	require.NoError(t, err)
	encStepIn, err := encodeStepInputs(map[string][]byte{"s1": []byte(`{"in":1}`)})
	require.NoError(t, err)
	initItems := []record.KeyedBlob{{ID: "s0", Data: []byte(`{"out":0}`), Tag: "mb1"}}

	payloads := map[string][]byte{
		"create": must(encodeWALCreateRun(nowMS, id, &createHdr, metaAux, encEvts, encStepIn, initItems, 1)),
		"update_meta": must(encodeWALUpdateMeta(nowMS, id, record.MetaPatch{
			Body:          []byte(`{"k":"v2"}`),
			ReplaceBody:   true,
			UserFlagsMask: 0x0F,
			UserFlagsVal:  7,
		})),
		"inc_meta":    encodeWALIncrementMetaSize(nowMS, id, 42),
		"save_step":   must(encodeWALSaveStep(nowMS, id, "step-1", []byte(`{"ok":true}`), 5, "tag-a")),
		"set_pending": must(encodeWALSavePending(nowMS, id, []string{"p1", "p2"})),
		"delete":      encodeWALDeleteRun(nowMS, id, false, 1, nil, record.GlobalKeyRef{}, 0, nil),
		"put_subrec": must(encodeWALPutSubRecord(nowMS, id, record.PutSubRecordReq{
			Record: record.SubRecord{
				Key:     "d1",
				Label:   "fn",
				Status:  1,
				Payload: []byte(`{"defer":1}`),
			},
		})),
		"set_subrec_status": must(encodeWALSetSubRecordStatus(nowMS, id, "d1", 2, true)),
		"mb_save": must(encodeWALSaveMailboxItem(nowMS, id, record.MailboxAppendReq{
			Mailbox: "mb1",
			ItemID:  "m1",
			Value:   []byte(`{"m":1}`),
			ItemTag: "mb1",
		})),
		"mb_wait": must(encodeWALRecordMailboxWait(nowMS, id, record.MailboxWait{
			Mailbox:    "mb1",
			WaitID:     "w1",
			SeenItemID: "m1",
		})),
		"mb_timeout": must(encodeWALTimeoutMailboxWait(nowMS, id, "mb1", "w1", []byte(`{"to":1}`))),
		"mb_close": must(encodeWALCloseMailbox(nowMS, id, record.MailboxClose{
			Mailbox: "mb1",
			ItemID:  "close-1",
		})),
		"mb_del_wait": must(encodeWALDeleteMailboxWait(nowMS, id, "mb1", "w1")),
		"migrate": must(encodeWALMigrateRun(nowMS, record.CreateRecordReq{
			ID: id,
			Meta: record.RecordMeta{
				ID:              id,
				Body:            []byte(`{"k":"v"}`),
				QueueRoutingKey: rk,
			},
			Events: [][]byte{[]byte(`{"e":1}`)},
			Items:  initItems,
		}, metaAux, encEvts, encStepIn, 0, 2)),
	}

	for name, p := range payloads {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, validateRunWALPayloadFast(p))
			_, err := decodeWALRecord(wal.Record{Type: wal.RecRunOp, Payload: p})
			require.NoError(t, err)

			allocs := testing.AllocsPerRun(50, func() {
				if err := validateRunWALPayloadFast(p); err != nil {
					panic(err)
				}
			})
			require.Zero(t, allocs, "validateRunWALPayloadFast must be zero-alloc for %s", name)

			for _, cut := range []int{0, 1, 2, len(p) / 2, len(p) - 1} {
				if cut >= 0 && cut < len(p) {
					require.Error(t, validateRunWALPayloadFast(p[:cut]), "expected fast reject at cut=%d/%d", cut, len(p))
					_, decErr := decodeWALRecord(wal.Record{Type: wal.RecRunOp, Payload: p[:cut]})
					require.Error(t, decErr, "expected decode reject at cut=%d/%d", cut, len(p))
				}
			}
			// Bad opcode and bad payload version MUST fail fast validator.
			badOp := bytes.Clone(p)
			badOp[0] = 0xFE
			require.Error(t, validateRunWALPayloadFast(badOp))
			badVer := bytes.Clone(p)
			badVer[1] = 99
			require.Error(t, validateRunWALPayloadFast(badVer))
		})
	}
}

type fakePartitionHost struct {
	mu                sync.Mutex
	nextLSN           uint64
	nextSeq           partition.PartitionSeq
	committedLSN      atomic.Uint64
	staged            []stagedHostOp
	failNext          error
	failAfterOnStaged error
	eng               *Engine
	autoCom           bool
}

type stagedHostOp struct {
	lsn     uint64
	seq     partition.PartitionSeq
	payload []byte
	bypass  bool
}

func (h *fakePartitionHost) StageOp(
	ctx context.Context,
	payload []byte,
	bypassAdmission bool,
	onStaged func(lsn uint64, seq partition.PartitionSeq) error,
) (uint64, partition.PartitionSeq, uint64, func(context.Context) error, error) {
	h.mu.Lock()
	if h.failNext != nil {
		err := h.failNext
		h.failNext = nil
		h.mu.Unlock()
		return 0, 0, 0, nil, err
	}
	h.nextLSN++
	h.nextSeq++
	lsn := h.nextLSN
	seq := h.nextSeq
	cp := bytes.Clone(payload)
	h.staged = append(h.staged, stagedHostOp{lsn: lsn, seq: seq, payload: cp, bypass: bypassAdmission})
	if onStaged != nil {
		if err := onStaged(lsn, seq); err != nil {
			h.mu.Unlock()
			return 0, 0, 0, nil, err
		}
	}
	if h.failAfterOnStaged != nil {
		err := h.failAfterOnStaged
		h.failAfterOnStaged = nil
		h.mu.Unlock()
		return 0, 0, 0, nil, err
	}
	auto := h.autoCom
	eng := h.eng
	h.mu.Unlock()
	finish := func(context.Context) error {
		if auto && eng != nil {
			h.committedLSN.Store(lsn)
			eng.AdvanceOverlayCommit(lsn)
		}
		return nil
	}
	return lsn, seq, 0, finish, nil
}

func (h *fakePartitionHost) WaitCommitted(ctx context.Context, lsn uint64, resetGen uint64) error {
	for {
		if h.eng != nil && h.eng.overlayCommittedLSN() >= lsn {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Millisecond):
		}
	}
}

func (h *fakePartitionHost) CommittedLSN() uint64       { return h.committedLSN.Load() }
func (h *fakePartitionHost) ResetGen() uint64           { return 0 }
func (h *fakePartitionHost) IsFenced() bool             { return false }
func (h *fakePartitionHost) UnhealthyError() error      { return nil }
func (h *fakePartitionHost) CheckWriteAdmission() error { return nil }

// TestPartitionHostOverlayHooks exercises all PartitionHost integration hooks,
// verifying RecordSections.RunLSN == uint64(committedPartSeq), immutable
// QueueRoutingKey, TruncateOverlay, ResetOverlay, and v2 run_ckpt CoveredSeq.
func TestPartitionHostOverlayHooks(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_770_000_000, 0))
	host := &fakePartitionHost{autoCom: true}

	eng, err := New(
		WithClock(clk),
		WithArenaBytes(4<<20),
		WithMaxRuns(256),
		WithPartitionHost(host),
		WithOverlayMaxBytes(4<<20),
		WithKeyTTL(24*time.Hour),
	)
	require.NoError(t, err)
	defer func() { _ = eng.Close() }()
	host.eng = eng

	eng.AdvancePartitionSeqFloor(100)
	host.nextSeq = 100
	require.Equal(t, partition.PartitionSeq(100), eng.PartSeq())

	var rk [16]byte
	copy(rk[:], "queue-route-0001")
	id1 := overlayTestULID(10001)
	_, err = eng.CreateRecord(ctx, record.CreateRecordReq{
		ID: id1,
		Meta: record.RecordMeta{
			ID:              id1,
			Body:            []byte(`{"run":1}`),
			QueueRoutingKey: rk,
		},
		Events: [][]byte{[]byte(`{"e":1}`)},
	})
	require.NoError(t, err)
	require.True(t, eng.HasPendingOverlay())
	require.Greater(t, eng.OverlayBytes(), int64(0))

	// Committed overlay read immediately sees RunLSN == uint64(committedPartSeq) == 101
	// and QueueRoutingKey == rk before Apply.
	sec, err := eng.LoadSections(ctx, id1, record.SectionAll)
	require.NoError(t, err)
	require.Equal(t, uint64(101), sec.RunLSN)
	require.Equal(t, rk, sec.Meta.QueueRoutingKey)

	// Apply via ApplyOverlayUpTo and verify RunIndex handoff + OverlayBytes == 0.
	res := eng.ApplyOverlayUpTo(1)
	require.NoError(t, res.Err)
	require.Equal(t, uint64(1), res.AppliedThrough)
	require.Equal(t, partition.PartitionSeq(101), eng.AppliedPartSeq())
	require.Equal(t, int64(0), eng.OverlayBytes())
	require.False(t, eng.HasPendingOverlay())

	// QueueRoutingKey is immutable across UpdateRecordMeta.
	err = eng.UpdateRecordMeta(ctx, id1, record.MetaPatch{
		Body:        []byte(`{"run":1,"v":2}`),
		ReplaceBody: true,
	})
	require.NoError(t, err)
	res = eng.ApplyOverlayUpTo(2)
	require.NoError(t, res.Err)
	sec, err = eng.LoadSections(ctx, id1, record.SectionMeta)
	require.NoError(t, err)
	require.Equal(t, rk, sec.Meta.QueueRoutingKey)
	require.Equal(t, uint64(102), sec.RunLSN)

	// MigrateRecord (ReplaceIfExists) with zero QueueRoutingKey preserves existing QueueRoutingKey!
	_, err = eng.CreateRecord(ctx, record.CreateRecordReq{
		ID:              id1,
		Meta:            record.RecordMeta{ID: id1, Body: []byte(`{"run":1,"migrated":true}`)},
		Events:          [][]byte{[]byte(`{"e":2}`)},
		ReplaceIfExists: true,
	})
	require.NoError(t, err)
	sec, err = eng.LoadSections(ctx, id1, record.SectionMeta)
	require.NoError(t, err)
	require.Equal(t, rk, sec.Meta.QueueRoutingKey, "MigrateRecord with zero key must preserve QueueRoutingKey in overlay read")
	res = eng.ApplyOverlayUpTo(3)
	require.NoError(t, res.Err)
	sec, err = eng.LoadSections(ctx, id1, record.SectionMeta)
	require.NoError(t, err)
	require.Equal(t, rk, sec.Meta.QueueRoutingKey, "MigrateRecord with zero key must preserve QueueRoutingKey after Apply")

	// Follower / partition-hosted StagePartitionOp + TruncateOverlay + ApplyPartitionOp + ResetOverlay.
	id2 := overlayTestULID(10002)
	hdr2 := hotRunHeader{
		RunID:           id2,
		QueueRoutingKey: rk,
		EventSize:       7,
		StateSize:       7,
	}
	metaAux2, err := encodeMetaAux([]byte(`{"run":2}`), metaAuxKeys{})
	require.NoError(t, err)
	evts2, err := encodeEvents([][]byte{[]byte(`{"e":1}`)})
	require.NoError(t, err)
	pCreate, err := encodeWALCreateRun(clk.NowMS(), id2, &hdr2, metaAux2, evts2, nil, nil, 1)
	require.NoError(t, err)
	require.NoError(t, eng.StagePartitionOp(4, 104, pCreate))
	require.True(t, eng.HasPendingOverlay())
	// Uncommitted StagePartitionOp is NOT visible.
	_, err = eng.LoadSections(ctx, id2, record.SectionMeta)
	require.ErrorIs(t, err, record.ErrNotFound)

	// TruncateOverlay drops uncommitted LSN 4 and rewinds partSeq.
	eng.TruncateOverlay(3)
	require.False(t, eng.HasPendingOverlay())
	require.Equal(t, int64(0), eng.OverlayBytes())
	require.Equal(t, partition.PartitionSeq(103), eng.PartSeq())

	// Direct ApplyPartitionOp materializes id2 cleanly.
	require.NoError(t, eng.ApplyPartitionOp(ctx, 4, 104, pCreate))
	sec2, err := eng.LoadSections(ctx, id2, record.SectionMeta)
	require.NoError(t, err)
	require.Equal(t, rk, sec2.Meta.QueueRoutingKey)
	require.Equal(t, partition.PartitionSeq(104), eng.AppliedPartSeq())

	// ResetOverlay clears pending ops and resets watermarks.
	require.NoError(t, eng.StagePartitionOp(5, 105, pCreate))
	eng.ResetOverlay(10, 200)
	require.Equal(t, int64(0), eng.OverlayBytes())
	require.Equal(t, partition.PartitionSeq(200), eng.PartSeq())
	require.Equal(t, partition.PartitionSeq(200), eng.AppliedPartSeq())

	// Verify runCkpt v2 CoveredSeq round-trip.
	fs := sim.NewSimFS(sim.NewRand(77))
	require.NoError(t, writeRunCheckpoint(fs, runCheckpoint{ShardID: 1, CoveredLSN: 42, CoveredSeq: 999}))
	gotCkpt, err := readRunCheckpoint(fs)
	require.NoError(t, err)
	require.Equal(t, uint32(1), gotCkpt.ShardID)
	require.Equal(t, uint64(42), gotCkpt.CoveredLSN)
	require.Equal(t, partition.PartitionSeq(999), gotCkpt.CoveredSeq)
}

// TestHotDeleteAbovePersistedCommitPreservesFirstUnflushed is a focused
// regression test for BOTH BugHotDeleteClearsFirstUnflushed AND the P0
// tombstone-reuse bug found by everystate in RunPipeline.tla.
func TestHotDeleteAbovePersistedCommitPreservesFirstUnflushed(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_770_050_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(5501))
	coldFS := sim.NewSimFS(sim.NewRand(5502))

	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = coord.Close() }()

	eng, err := New(
		WithClock(clk),
		WithShardID(1),
		WithArenaBytes(4<<20),
		WithMaxRuns(256),
		WithColdStore(coldFS, cold.WithSyncIO(true)),
		WithSharedWAL(coord),
		WithCommitTracking(true),
		WithKeyTTL(24*time.Hour),
	)
	require.NoError(t, err)
	defer func() { _ = eng.Close() }()
	eng.SetTerm(1)

	// Capture WAL records for follower replay where P remains pinned at 1
	// across LSN 2 (Delete) and LSN 3 (recreate/migrate reusing the tombstone).
	var captured []wal.Record
	eng.SetReplicationHook(overlayTestReplHook(func(_ context.Context, rec wal.Record) error {
		cp := rec
		cp.Payload = bytes.Clone(rec.Payload)
		captured = append(captured, cp)
		eng.SetCommittedLSN(rec.LSN)
		return nil
	}))

	id := overlayTestULID(55001)
	// LSN 1: Create + apply + persist P=1.
	_, err = eng.CreateRecord(ctx, record.CreateRecordReq{
		ID:     id,
		Meta:   record.RecordMeta{ID: id, Body: []byte(`{"v":1}`)},
		Events: [][]byte{[]byte(`{"e":1}`)},
	})
	require.NoError(t, err)
	_, _, err = eng.Runtime().StepApplyUpTo(ctx, 1)
	require.NoError(t, err)
	require.NoError(t, eng.Runtime().PersistCommit(1))

	// LSN 2: Delete hot run while P stays 1 (delLSN = 2 > P = 1).
	require.NoError(t, eng.DeleteRecord(ctx, record.DeleteRecordReq{ID: id}))
	_, _, err = eng.Runtime().StepApplyUpTo(ctx, 2)
	require.NoError(t, err)

	// Because delLSN=2 > P=1, a crash at P=1 will roll back the Delete and must
	// still replay LSN 1 from WAL! Therefore adapter.Checkpoint(1) MUST return
	// CoveredLSN == 0 (preventing WAL reclaim of LSN 1 while P == 1).
	require.Equal(t, uint64(1), eng.checkpointLSNWithCapLocked(1),
		"hot delete above persistedCommit must keep FirstUnflushedLSN pinned so WAL cannot reclaim LSN 1")
	ckptRes := eng.adapter.Checkpoint(ctx, 1, nil)
	require.NoError(t, ckptRes.Err)
	require.Equal(t, uint64(0), ckptRes.CoveredLSN,
		"Checkpoint(P=1) must not advance CoveredLSN past 0 while hot delete at LSN 2 > P=1")

	// LSN 3: Re-create the SAME run ID reusing the tombstone (via ReplaceIfExists).
	_, err = eng.CreateRecord(ctx, record.CreateRecordReq{
		ID:              id,
		Meta:            record.RecordMeta{ID: id, Body: []byte(`{"v":3}`)},
		Events:          [][]byte{[]byte(`{"e":3}`)},
		ReplaceIfExists: true,
	})
	require.NoError(t, err)
	require.Len(t, captured, 3)

	// Replay LSN 1..3 on a follower where persistedCommit stays at P=1 across
	// LSN 2 (Delete) and LSN 3 (Migrate reusing tombstone): FirstUnflushedLSN
	// MUST stay pinned at 1 so Checkpoint(P=1) cannot reclaim LSN 1!
	fWalFS := sim.NewSimFS(sim.NewRand(5503))
	fColdFS := sim.NewSimFS(sim.NewRand(5504))
	fw, err := wal.Open(fWalFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	fCoord := wal.NewNodeWALCoordinator(fw, clk)
	defer func() { _ = fCoord.Close() }()
	fol, err := New(
		WithClock(clk),
		WithShardID(1),
		WithArenaBytes(4<<20),
		WithMaxRuns(256),
		WithColdStore(fColdFS, cold.WithSyncIO(true)),
		WithSharedWAL(fCoord),
		WithCommitTracking(true),
		WithStartFenced(true),
		WithKeyTTL(24*time.Hour),
	)
	require.NoError(t, err)
	defer func() { _ = fol.Close() }()
	fol.UnfenceFollower(1)

	require.NoError(t, fol.ApplyReplicatedWithCommit(captured[0:1], 1))
	require.NoError(t, fol.Runtime().PersistCommit(1))
	require.NoError(t, fol.ApplyReplicatedWithCommit(captured[1:3], 3))
	require.Equal(t, uint64(1), fol.Runtime().PersistedCommittedLSN())
	require.Equal(t, uint64(1), fol.checkpointLSNWithCapLocked(1),
		"recreating a tombstoned run whose DeleteLSN > persistedCommit must preserve FirstUnflushedLSN=1")
	fCkpt := fol.adapter.Checkpoint(ctx, 1, nil)
	require.NoError(t, fCkpt.Err)
	require.Equal(t, uint64(0), fCkpt.CoveredLSN,
		"Checkpoint(P=1) must stay pinned at 0 after tombstone reuse while P=1")
}

// TestRunOverlayMutantTargets contains focused behavioral tests that directly
// kill each of the 5 new runOverlay mutants in replication_mutant_test.go.
func TestRunOverlayMutantTargets(t *testing.T) {
	newPrimary := func(t *testing.T, seed uint64) (*Engine, *wal.NodeWALCoordinator) {
		t.Helper()
		clk := sim.NewSimClock(time.Unix(1_770_100_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(seed))
		coldFS := sim.NewSimFS(sim.NewRand(seed + 1))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		coord := wal.NewNodeWALCoordinator(w, clk)
		t.Cleanup(func() { _ = coord.Close() })
		eng, err := New(
			WithClock(clk),
			WithShardID(1),
			WithArenaBytes(4<<20),
			WithMaxRuns(256),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
			WithSharedWAL(coord),
			WithCommitTracking(true),
			WithKeyTTL(24*time.Hour),
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = eng.Close() })
		eng.SetTerm(1)
		return eng, coord
	}

	t.Run("ReadsUncommitted", func(t *testing.T) {
		ctx := context.Background()
		eng, _ := newPrimary(t, 6101)
		gate := make(chan struct{})
		staged := make(chan uint64, 1)
		eng.SetReplicationHook(overlayTestReplHook(func(hctx context.Context, rec wal.Record) error {
			staged <- rec.LSN
			select {
			case <-gate:
				eng.SetCommittedLSN(rec.LSN)
				return nil
			case <-hctx.Done():
				return hctx.Err()
			}
		}))

		id := overlayTestULID(61001)
		errCh := make(chan error, 1)
		go func() {
			_, err := eng.CreateRecord(ctx, record.CreateRecordReq{
				ID:     id,
				Meta:   record.RecordMeta{ID: id, Body: []byte(`{"v":1}`)},
				Events: [][]byte{[]byte(`{"e":1}`)},
			})
			errCh <- err
		}()
		require.Equal(t, uint64(1), <-staged)
		// While LSN 1 is uncommitted in sp.overlay[id], reads MUST NOT observe it.
		_, err := eng.LoadSections(ctx, id, record.SectionAll)
		require.ErrorIs(t, err, record.ErrNotFound, "LoadSections must not observe uncommitted Create in overlay")
		exists, err := eng.RecordExists(ctx, id)
		require.NoError(t, err)
		require.False(t, exists, "RecordExists must not observe uncommitted Create in overlay")

		close(gate)
		require.NoError(t, <-errCh)

		// Now LSN 1 is committed in overlay (A=0, C=1); stage uncommitted LSN 2 (SaveStep).
		gate2 := make(chan struct{})
		staged2 := make(chan uint64, 1)
		eng.SetReplicationHook(overlayTestReplHook(func(hctx context.Context, rec wal.Record) error {
			staged2 <- rec.LSN
			select {
			case <-gate2:
				eng.SetCommittedLSN(rec.LSN)
				return nil
			case <-hctx.Done():
				return hctx.Err()
			}
		}))
		go func() {
			_, err := eng.AppendItem(ctx, record.AppendItemReq{
				ID:     id,
				ItemID: "step-uncommitted",
				Data:   []byte(`{"secret":true}`),
			})
			errCh <- err
		}()
		require.Equal(t, uint64(2), <-staged2)

		sec, err := eng.LoadSections(ctx, id, record.SectionAll)
		require.NoError(t, err)
		require.NotContains(t, sec.Items, "step-uncommitted", "LoadSections must not fold uncommitted SaveStep")
		gotItems, err := eng.LoadItemsByID(ctx, id, []string{"step-uncommitted"})
		require.NoError(t, err)
		require.NotContains(t, gotItems, "step-uncommitted", "LoadItemsByID must not fold uncommitted SaveStep")

		close(gate2)
		require.NoError(t, <-errCh)
	})

	t.Run("UnlinkBeforeApply", func(t *testing.T) {
		ctx := context.Background()
		eng, _ := newPrimary(t, 6201)
		eng.SetReplicationHook(overlayTestReplHook(func(_ context.Context, rec wal.Record) error {
			eng.SetCommittedLSN(rec.LSN)
			return nil
		}))
		id := overlayTestULID(62001)
		_, err := eng.CreateRecord(ctx, record.CreateRecordReq{
			ID:     id,
			Meta:   record.RecordMeta{ID: id, Body: []byte(`{"v":1}`)},
			Events: [][]byte{[]byte(`{"e":1}`)},
		})
		require.NoError(t, err)
		_, err = eng.AppendItem(ctx, record.AppendItemReq{
			ID:     id,
			ItemID: "s1",
			Data:   []byte(`{"x":42}`),
		})
		require.NoError(t, err)

		_, _, err = eng.Runtime().StepApplyUpTo(ctx, 2)
		require.NoError(t, err)
		require.Equal(t, int64(0), eng.OverlayBytes())

		sec, err := eng.LoadSections(ctx, id, record.SectionAll)
		require.NoError(t, err)
		require.Equal(t, []byte(`{"x":42}`), sec.Items["s1"])
	})

	t.Run("FlushIgnoresPending", func(t *testing.T) {
		ctx := context.Background()
		eng, _ := newPrimary(t, 6301)
		eng.SetReplicationHook(overlayTestReplHook(func(_ context.Context, rec wal.Record) error {
			eng.SetCommittedLSN(rec.LSN)
			return nil
		}))
		id := overlayTestULID(63001)
		_, err := eng.CreateRecord(ctx, record.CreateRecordReq{
			ID:     id,
			Meta:   record.RecordMeta{ID: id, Body: []byte(`{"v":1}`)},
			Events: [][]byte{[]byte(`{"e":1}`)},
		})
		require.NoError(t, err)
		_, _, err = eng.Runtime().StepApplyUpTo(ctx, 1)
		require.NoError(t, err)
		require.NoError(t, eng.Runtime().PersistCommit(1))

		gate := make(chan struct{})
		staged := make(chan uint64, 1)
		eng.SetReplicationHook(overlayTestReplHook(func(hctx context.Context, rec wal.Record) error {
			staged <- rec.LSN
			select {
			case <-gate:
				eng.SetCommittedLSN(rec.LSN)
				return nil
			case <-hctx.Done():
				return hctx.Err()
			}
		}))
		errCh := make(chan error, 1)
		go func() {
			_, err := eng.AppendItem(ctx, record.AppendItemReq{
				ID:     id,
				ItemID: "s-pending",
				Data:   []byte(`{"p":1}`),
			})
			errCh <- err
		}()
		require.Equal(t, uint64(2), <-staged)

		// Routine FlushRun MUST skip id because sp.overlay[id] is non-empty!
		require.NoError(t, eng.FlushRun(id))
		sp, bi, ok := eng.index.tryRLockSprig(id)
		require.True(t, ok)
		_, ent, found := sp.findLocked(bi, id)
		tier := ent.TierState()
		sp.mu.RUnlock()
		require.True(t, found)
		require.Equal(t, TierHot, tier, "FlushRun must skip run with pending overlay records")

		close(gate)
		require.NoError(t, <-errCh)
	})

	t.Run("ParallelSaveStepConflict", func(t *testing.T) {
		ctx := context.Background()
		eng, _ := newPrimary(t, 6401)
		eng.SetReplicationHook(overlayTestReplHook(func(_ context.Context, rec wal.Record) error {
			eng.SetCommittedLSN(rec.LSN)
			return nil
		}))
		id := overlayTestULID(64001)
		_, err := eng.CreateRecord(ctx, record.CreateRecordReq{
			ID:     id,
			Meta:   record.RecordMeta{ID: id, Body: []byte(`{"v":1}`)},
			Events: [][]byte{[]byte(`{"e":1}`)},
		})
		require.NoError(t, err)
		_, _, err = eng.Runtime().StepApplyUpTo(ctx, 1)
		require.NoError(t, err)

		gate := make(chan struct{})
		staged := make(chan uint64, 4)
		eng.SetReplicationHook(overlayTestReplHook(func(hctx context.Context, rec wal.Record) error {
			staged <- rec.LSN
			select {
			case <-gate:
				eng.SetCommittedLSN(rec.LSN)
				return nil
			case <-hctx.Done():
				return hctx.Err()
			}
		}))

		err1 := make(chan error, 1)
		go func() {
			_, err := eng.AppendItem(ctx, record.AppendItemReq{
				ID:     id,
				ItemID: "s1",
				Data:   []byte(`{"v":1}`),
			})
			err1 <- err
		}()
		require.Equal(t, uint64(2), <-staged)

		// Distinct step "s2" MUST stage concurrently without waiting on LSN 2!
		err2 := make(chan error, 1)
		go func() {
			_, err := eng.AppendItem(ctx, record.AppendItemReq{
				ID:     id,
				ItemID: "s2",
				Data:   []byte(`{"v":2}`),
			})
			err2 <- err
		}()
		select {
		case lsn := <-staged:
			require.Equal(t, uint64(3), lsn, "distinct stepID must pipeline concurrently")
		case <-time.After(2 * time.Second):
			t.Fatal("distinct stepID SaveStep blocked on uncommitted sibling step")
		}

		// Same stepID "s1" with conflicting data MUST wait for LSN 2 to commit
		// and NEVER stage while LSN 2 is uncommitted!
		errDup := make(chan error, 1)
		go func() {
			_, err := eng.AppendItem(ctx, record.AppendItemReq{
				ID:     id,
				ItemID: "s1",
				Data:   []byte(`{"v":"conflict"}`),
			})
			errDup <- err
		}()
		select {
		case lsn := <-staged:
			close(gate)
			t.Fatalf("conflicting same-stepID SaveStep staged at LSN %d while prior SaveStep(s1) was uncommitted!", lsn)
		case <-time.After(40 * time.Millisecond):
		}

		close(gate)
		require.NoError(t, <-err1)
		require.NoError(t, <-err2)
		require.ErrorIs(t, <-errDup, record.ErrDuplicateItem, "conflicting same-stepID must see ErrDuplicateItem after commit")
	})

	t.Run("TruncateLeavesZombie", func(t *testing.T) {
		ctx := context.Background()
		eng, _ := newPrimary(t, 6501)
		var rec1 wal.Record
		eng.SetReplicationHook(overlayTestReplHook(func(_ context.Context, rec wal.Record) error {
			rec1 = rec
			eng.SetCommittedLSN(rec.LSN)
			return nil
		}))
		id1 := overlayTestULID(65001)
		_, err := eng.CreateRecord(ctx, record.CreateRecordReq{
			ID:     id1,
			Meta:   record.RecordMeta{ID: id1, Body: []byte(`{"v":1}`)},
			Events: [][]byte{[]byte(`{"e":1}`)},
		})
		require.NoError(t, err)
		_, _, err = eng.Runtime().StepApplyUpTo(ctx, 1)
		require.NoError(t, err)
		require.NoError(t, eng.Runtime().PersistCommit(1))

		id2 := overlayTestULID(65002)
		staged := make(chan uint64, 1)
		eng.SetReplicationHook(overlayTestReplHook(func(hctx context.Context, rec wal.Record) error {
			staged <- rec.LSN
			<-hctx.Done()
			return hctx.Err()
		}))
		wctx, cancel := context.WithCancel(ctx)
		errCh := make(chan error, 1)
		go func() {
			_, err := eng.CreateRecord(wctx, record.CreateRecordReq{
				ID:     id2,
				Meta:   record.RecordMeta{ID: id2, Body: []byte(`{"v":2}`)},
				Events: [][]byte{[]byte(`{"e":2}`)},
			})
			errCh <- err
		}()
		require.Equal(t, uint64(2), <-staged)
		cancel()
		require.Error(t, <-errCh)

		_, _, _, err = eng.Fence()
		require.NoError(t, err)
		require.NoError(t, eng.TruncateUnappliedSuffix(rec1.LSN, rec1.Term, rec1.PrefixHash))

		assertRunOverlayBijection(t, eng)
		require.Equal(t, int64(0), eng.OverlayBytes())
		sprigs := *eng.index.sprigs.Load()
		for i := range sprigs {
			sp := &sprigs[i]
			sp.mu.RLock()
			ov := sp.overlay
			sp.mu.RUnlock()
			require.Nil(t, ov, "sprig %d retained zombie sp.overlay after Truncate", i)
		}
	})

	t.Run("FlushAbovePersistedCommit", func(t *testing.T) {
		ctx := context.Background()
		eng, _ := newPrimary(t, 6601)
		eng.SetReplicationHook(overlayTestReplHook(func(_ context.Context, rec wal.Record) error {
			eng.SetCommittedLSN(rec.LSN)
			return nil
		}))
		id := overlayTestULID(66001)
		_, err := eng.CreateRecord(ctx, record.CreateRecordReq{
			ID:     id,
			Meta:   record.RecordMeta{ID: id, Body: []byte(`{"v":1}`)},
			Events: [][]byte{[]byte(`{"e":1}`)},
		})
		require.NoError(t, err)
		_, _, err = eng.Runtime().StepApplyUpTo(ctx, 1)
		require.NoError(t, err)
		require.Equal(t, uint64(0), eng.Runtime().PersistedCommittedLSN(), "precondition: P == 0 before FlushRun")

		// FlushRun MUST persist commit >= 1 into WAL before writing cold blocks!
		require.NoError(t, eng.FlushRun(id))
		require.GreaterOrEqual(t, eng.Runtime().PersistedCommittedLSN(), uint64(1),
			"FlushRun wrote to cold without persisting commit point >= lastMutLSN")
	})
}

// assertRunOverlayBijection verifies raw-storage invariants on Engine's overlay.
func assertRunOverlayBijection(t testing.TB, e *Engine) {
	t.Helper()
	if e.applyQ == nil {
		return
	}
	q := e.applyQ

	type qEntry struct {
		rec     *runOverlayRec
		lsn     uint64
		partSeq partition.PartitionSeq
		cost    int64
		runID   ulid.ULID
	}
	q.mu.Lock()
	var qList []qEntry
	var sumQBytes int64
	var prevLSN uint64
	var prevSeq partition.PartitionSeq
	for cur := q.head; cur != nil; cur = cur.qNext {
		require.Greater(t, cur.lsn, prevLSN, "applyQ LSN not strictly increasing (%d <= %d)", cur.lsn, prevLSN)
		if cur.partSeq.Valid() && prevSeq.Valid() {
			require.Greater(t, cur.partSeq, prevSeq, "applyQ partSeq not strictly increasing (%d <= %d)", cur.partSeq, prevSeq)
		}
		prevLSN = cur.lsn
		prevSeq = cur.partSeq
		sumQBytes += cur.cost
		qList = append(qList, qEntry{
			rec:     cur,
			lsn:     cur.lsn,
			partSeq: cur.partSeq,
			cost:    cur.cost,
			runID:   cur.runID,
		})
	}
	qBytes := q.qBytes.Load()
	qCount := q.qCount.Load()
	liveBytes := q.liveBytes.Load()
	q.mu.Unlock()

	require.Equal(t, sumQBytes, qBytes, "applyQ.qBytes drift")
	require.Equal(t, int64(len(qList)), qCount, "applyQ.qCount drift")
	require.GreaterOrEqual(t, liveBytes, qBytes, "liveBytes < qBytes")

	inQ := make(map[*runOverlayRec]bool, len(qList))
	for _, qe := range qList {
		inQ[qe.rec] = true
	}
	seenInSprigs := make(map[*runOverlayRec]bool, len(qList))
	var sprigBytes int64
	sprigs := *e.index.sprigs.Load()
	for i := range sprigs {
		sp := &sprigs[i]
		sp.mu.RLock()
		if sp.overlay != nil {
			require.NotEmpty(t, sp.overlay, "sprig %d has non-nil empty sp.overlay map", i)
			for rid, chain := range sp.overlay {
				require.NotNil(t, chain, "sprig %d run %s has nil chain", i, rid)
				require.Greater(t, chain.count, 0, "sprig %d run %s has 0-count chain", i, rid)
				var cnt, structCnt, pendCnt, defCnt, inbCnt int
				var prevRunLSN uint64
				for cur := chain.head; cur != nil; cur = cur.runNext {
					require.Equal(t, rid, cur.runID, "overlay rec runID mismatch")
					require.True(t, cur.inSprig.Load(), "overlay rec in sprig has inSprig=false")
					require.Greater(t, cur.lsn, prevRunLSN, "per-run overlay chain LSN not strictly increasing")
					prevRunLSN = cur.lsn
					require.True(t, inQ[cur], "overlay rec lsn=%d in sprig %d missing from applyQ (zombie)", cur.lsn, i)
					seenInSprigs[cur] = true
					sprigBytes += cur.cost
					cnt++
					if cur.flags&ovFlagStructural != 0 {
						structCnt++
					}
					if cur.flags&ovFlagPendingMut != 0 {
						pendCnt++
					}
					if cur.flags&ovFlagDeferOp != 0 {
						defCnt++
					}
					if cur.flags&ovFlagInboxOp != 0 {
						inbCnt++
					}
				}
				require.Equal(t, chain.count, cnt, "chain.count mismatch")
				require.Equal(t, chain.structCount, structCnt, "chain.structCount mismatch")
				require.Equal(t, chain.pendingMutCount, pendCnt, "chain.pendingMutCount mismatch")
				require.Equal(t, chain.deferOpCount, defCnt, "chain.deferOpCount mismatch")
				require.Equal(t, chain.inboxOpCount, inbCnt, "chain.inboxOpCount mismatch")
			}
		}
		sp.mu.RUnlock()
	}

	require.Equal(t, len(qList), len(seenInSprigs), "applyQ <-> sp.overlay bijection mismatch (inQ=%d, inSprigs=%d)", len(qList), len(seenInSprigs))
	require.Equal(t, sumQBytes, sprigBytes, "applyQ bytes != sprig overlay bytes")

	if e.rt != nil {
		wm := e.rt.Watermarks()
		require.LessOrEqual(t, wm.A, wm.C, "watermark A (%d) > C (%d)", wm.A, wm.C)
		require.LessOrEqual(t, wm.C, wm.D, "watermark C (%d) > D (%d)", wm.C, wm.D)
		require.LessOrEqual(t, wm.D, wm.S, "watermark D (%d) > S (%d)", wm.D, wm.S)
	}
}

type fuzzRunOracle struct {
	live            bool
	body            []byte
	userFlags       uint8
	metaSize        int64
	queueRoutingKey [16]byte
	items           map[string][]byte
	pending         []string
	subRecs         map[string]uint8
	mbClosed        map[string]bool
	mbWaits         map[string]map[string]bool
}

func cloneFuzzOracle(src map[ulid.ULID]*fuzzRunOracle) map[ulid.ULID]*fuzzRunOracle {
	out := make(map[ulid.ULID]*fuzzRunOracle, len(src))
	for id, r := range src {
		cp := &fuzzRunOracle{
			live:            r.live,
			body:            bytes.Clone(r.body),
			userFlags:       r.userFlags,
			metaSize:        r.metaSize,
			queueRoutingKey: r.queueRoutingKey,
			items:           make(map[string][]byte, len(r.items)),
			pending:         append([]string(nil), r.pending...),
			subRecs:         make(map[string]uint8, len(r.subRecs)),
			mbClosed:        make(map[string]bool, len(r.mbClosed)),
			mbWaits:         make(map[string]map[string]bool, len(r.mbWaits)),
		}
		for k, v := range r.items {
			cp.items[k] = bytes.Clone(v)
		}
		for k, v := range r.subRecs {
			cp.subRecs[k] = v
		}
		for k, v := range r.mbClosed {
			cp.mbClosed[k] = v
		}
		for mb, ws := range r.mbWaits {
			wcp := make(map[string]bool, len(ws))
			for wid, ok := range ws {
				wcp[wid] = ok
			}
			cp.mbWaits[mb] = wcp
		}
		out[id] = cp
	}
	return out
}

// TestRunOverlayFuzzer runs an always-on deterministic 24-seed battery (<3s)
// driving all 14 Run operations, QueueRoutingKey immutability, partial commit,
// partial/OOM apply, FlushRun, FlushDirtyForSnapshot, Truncate + LSN reuse,
// live non-crash faults (ErrOverlayFull, Stage/hook error + live retry),
// SimFS power-loss crash/reopen, per-step raw-storage bijection checks, and
// end-of-seed drain asserting OverlayBytes() == 0 & every sp.overlay == nil.
//
// Env knobs:
//   - RUN_OVERLAY_FUZZ_SEEDS (default 24)
//   - RUN_OVERLAY_FUZZ_STEPS (default 48)
//   - RUN_OVERLAY_FUZZ_TRACE=1
func TestRunOverlayFuzzer(t *testing.T) {
	seeds := 24
	if v := os.Getenv("RUN_OVERLAY_FUZZ_SEEDS"); v != "" {
		n, err := strconv.Atoi(v)
		require.NoError(t, err)
		seeds = n
	}
	steps := 48
	if v := os.Getenv("RUN_OVERLAY_FUZZ_STEPS"); v != "" {
		n, err := strconv.Atoi(v)
		require.NoError(t, err)
		steps = n
	}
	trace := os.Getenv("RUN_OVERLAY_FUZZ_TRACE") == "1"

	for s := 0; s < seeds; s++ {
		seed := uint64(0x61b1_0000 + s)
		t.Run(fmt.Sprintf("seed_%d", s), func(t *testing.T) {
			runOneOverlayFuzzSeed(t, seed, steps, trace)
		})
	}
}

func runOneOverlayFuzzSeed(t *testing.T, seed uint64, steps int, trace bool) {
	t.Helper()
	ctx := context.Background()
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	clk := sim.NewSimClock(time.Unix(1_770_500_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(seed + 1))
	coldFS := sim.NewSimFS(sim.NewRand(seed + 2))

	openPair := func() (*Engine, *wal.NodeWALCoordinator) {
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		coord := wal.NewNodeWALCoordinator(w, clk)
		eng, err := New(
			WithClock(clk),
			WithShardID(1),
			WithArenaBytes(2<<20),
			WithMaxOverflowBytes(4<<20),
			WithMaxRuns(128),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
			WithSharedWAL(coord),
			WithCommitTracking(true),
			WithOverlayMaxBytes(8<<20),
			WithKeyTTL(24*time.Hour),
		)
		require.NoError(t, err)
		return eng, coord
	}

	eng, coord := openPair()
	defer func() {
		if eng != nil {
			_ = eng.Close()
		}
		if coord != nil {
			_ = coord.Close()
		}
	}()
	term := uint64(1)
	eng.SetTerm(term)

	var failNextHook atomic.Bool
	var autoCommitHook atomic.Bool
	autoCommitHook.Store(true)
	type anchorMeta struct {
		term uint64
		hash uint64
	}
	var anchorMu sync.Mutex
	anchorsByLSN := map[uint64]anchorMeta{0: {term: 0, hash: 0}}
	attachHook := func(e *Engine) {
		e.SetReplicationHook(overlayTestReplHook(func(_ context.Context, rec wal.Record) error {
			if failNextHook.Swap(false) {
				return errors.New("transient hook error")
			}
			anchorMu.Lock()
			anchorsByLSN[rec.LSN] = anchorMeta{term: rec.Term, hash: rec.PrefixHash}
			anchorMu.Unlock()
			if autoCommitHook.Load() {
				e.SetCommittedLSN(rec.LSN)
			}
			return nil
		}))
	}
	attachHook(eng)

	runIDs := make([]ulid.ULID, 4)
	for i := range runIDs {
		runIDs[i] = overlayTestULID(seed*100 + uint64(i+1))
	}

	oracle := make(map[ulid.ULID]*fuzzRunOracle, len(runIDs))
	snapsByLSN := map[uint64]map[ulid.ULID]*fuzzRunOracle{0: cloneFuzzOracle(oracle)}
	type pendingEffect struct {
		apply func(map[ulid.ULID]*fuzzRunOracle)
	}
	pendingByLSN := map[uint64]pendingEffect{}
	oracleLSN := uint64(0)

	syncOracleToCommitted := func(e *Engine) {
		c := e.CommittedLSN()
		for lsn := oracleLSN + 1; lsn <= c; lsn++ {
			if eff, ok := pendingByLSN[lsn]; ok {
				eff.apply(oracle)
				delete(pendingByLSN, lsn)
			}
			snapsByLSN[lsn] = cloneFuzzOracle(oracle)
			oracleLSN = lsn
		}
	}

	verifyAllInvariants := func(stepLabel string) {
		t.Helper()
		// Quiesce background applier during raw applyQ <-> sp.overlay bijection check
		// so we never observe the benign 50ns handoff between sp.mu.Unlock() and q.mu.Lock().
		if eng.rt != nil {
			eng.rt.PauseAndDrainApply()
			defer eng.rt.ResumeApply()
		}
		syncOracleToCommitted(eng)
		assertRunOverlayBijection(t, eng)
		for _, id := range runIDs {
			exp := oracle[id]
			exists, err := eng.RecordExists(ctx, id)
			require.NoError(t, err, "%s: RecordExists(%s)", stepLabel, id)
			if exp == nil || !exp.live {
				require.False(t, exists, "%s: run %s expected absent/dead", stepLabel, id)
				_, err := eng.LoadSections(ctx, id, record.SectionAll)
				require.ErrorIs(t, err, record.ErrNotFound, "%s: LoadSections(%s) expected ErrNotFound", stepLabel, id)
				continue
			}
			require.True(t, exists, "%s: run %s expected live", stepLabel, id)
			sec, err := eng.LoadSections(ctx, id, record.SectionAll)
			require.NoError(t, err, "%s: LoadSections(%s)", stepLabel, id)
			require.Equal(t, exp.body, sec.Meta.Body, "%s: run %s Meta.Body mismatch", stepLabel, id)
			require.Equal(t, exp.userFlags, sec.Meta.UserFlags, "%s: run %s UserFlags mismatch", stepLabel, id)
			require.Equal(t, exp.queueRoutingKey, sec.Meta.QueueRoutingKey, "%s: run %s QueueRoutingKey drifted", stepLabel, id)
			for sid, wantData := range exp.items {
				require.Equal(t, wantData, sec.Items[sid], "%s: run %s item %s mismatch", stepLabel, id, sid)
			}
			if len(exp.items) > 0 {
				keys := make([]string, 0, len(exp.items))
				for k := range exp.items {
					keys = append(keys, k)
				}
				byID, err := eng.LoadItemsByID(ctx, id, keys)
				require.NoError(t, err, "%s: LoadItemsByID(%s)", stepLabel, id)
				for _, k := range keys {
					require.Equal(t, exp.items[k], byID[k], "%s: run %s LoadItemsByID[%s] mismatch", stepLabel, id, k)
				}
			}
		}
	}

	stepCounter := 0
	for step := 0; step < steps; step++ {
		clk.Advance(time.Millisecond * 10)
		id := runIDs[rng.IntN(len(runIDs))]
		st := oracle[id]
		isLive := st != nil && st.live
		op := rng.IntN(22)
		if trace {
			t.Logf("seed=%d step=%d op=%d run=%s live=%v C=%d A=%d S=%d ovBytes=%d",
				seed, step, op, id, isLive, eng.CommittedLSN(), eng.AppliedLSN(), eng.Runtime().StagedLSN(), eng.OverlayBytes())
		}

		hasUncomm := eng.Runtime().StagedLSN() > eng.CommittedLSN()

		switch {
		case op == 0 || (!isLive && op < 4 && !hasUncomm):
			if isLive || hasUncomm {
				continue
			}
			var rk [16]byte
			if rng.IntN(2) == 0 {
				copy(rk[:], fmt.Sprintf("rk-%04d-%06d", step, seed%1000))
			}
			body := []byte(fmt.Sprintf(`{"seed":%d,"step":%d}`, seed, step))
			_, err := eng.CreateRecord(ctx, record.CreateRecordReq{
				ID:     id,
				Meta:   record.RecordMeta{ID: id, Body: body, QueueRoutingKey: rk},
				Events: [][]byte{[]byte(`{"e":1}`)},
			})
			if errors.Is(err, record.ErrTombstoned) {
				// Expected when re-creating a previously deleted ULID within KeyTTL.
				continue
			}
			require.NoError(t, err)
			lsn := eng.Runtime().StagedLSN()
			bodyCP := bytes.Clone(body)
			pendingByLSN[lsn] = pendingEffect{apply: func(m map[ulid.ULID]*fuzzRunOracle) {
				m[id] = &fuzzRunOracle{
					live:            true,
					body:            bodyCP,
					queueRoutingKey: rk,
					items:           map[string][]byte{},
					subRecs:         map[string]uint8{},
					mbClosed:        map[string]bool{},
					mbWaits:         map[string]map[string]bool{},
				}
			}}

		case op == 1 && isLive && !hasUncomm:
			body := []byte(fmt.Sprintf(`{"upd":%d}`, step))
			flags := uint8(step % 16)
			err := eng.UpdateRecordMeta(ctx, id, record.MetaPatch{
				Body:          body,
				ReplaceBody:   true,
				UserFlagsMask: 0xFF,
				UserFlagsVal:  flags,
			})
			require.NoError(t, err)
			lsn := eng.Runtime().StagedLSN()
			bodyCP := bytes.Clone(body)
			pendingByLSN[lsn] = pendingEffect{apply: func(m map[ulid.ULID]*fuzzRunOracle) {
				if r := m[id]; r != nil && r.live {
					r.body = bodyCP
					r.userFlags = flags
				}
			}}

		case op == 2 && isLive && !hasUncomm:
			err := eng.IncrementMetaSize(ctx, id, 16)
			require.NoError(t, err)
			lsn := eng.Runtime().StagedLSN()
			pendingByLSN[lsn] = pendingEffect{apply: func(m map[ulid.ULID]*fuzzRunOracle) {
				if r := m[id]; r != nil && r.live {
					r.metaSize += 16
				}
			}}

		case (op == 3 || op == 4) && isLive && !hasUncomm:
			stepCounter++
			sid := fmt.Sprintf("step-%d", stepCounter)
			data := []byte(fmt.Sprintf(`{"step":%d,"payload":"%032d"}`, stepCounter, stepCounter))
			_, err := eng.AppendItem(ctx, record.AppendItemReq{
				ID:     id,
				ItemID: sid,
				Data:   data,
			})
			require.NoError(t, err)
			lsn := eng.Runtime().StagedLSN()
			dataCP := bytes.Clone(data)
			pendingByLSN[lsn] = pendingEffect{apply: func(m map[ulid.ULID]*fuzzRunOracle) {
				if r := m[id]; r != nil && r.live {
					r.items[sid] = dataCP
				}
			}}

		case op == 5 && isLive && !hasUncomm:
			pend := []string{fmt.Sprintf("p-%d", step)}
			err := eng.SetPending(ctx, id, pend)
			require.NoError(t, err)
			lsn := eng.Runtime().StagedLSN()
			pendingByLSN[lsn] = pendingEffect{apply: func(m map[ulid.ULID]*fuzzRunOracle) {
				if r := m[id]; r != nil && r.live {
					r.pending = pend
				}
			}}

		case op == 6 && isLive && !hasUncomm:
			key := fmt.Sprintf("def-%d", step%3)
			err := eng.PutSubRecord(ctx, id, record.PutSubRecordReq{
				Record: record.SubRecord{
					Key:     key,
					Label:   "fn",
					Status:  1,
					Payload: []byte(`{"d":1}`),
				},
			})
			if err == nil {
				lsn := eng.Runtime().StagedLSN()
				pendingByLSN[lsn] = pendingEffect{apply: func(m map[ulid.ULID]*fuzzRunOracle) {
					if r := m[id]; r != nil && r.live {
						r.subRecs[key] = 1
					}
				}}
			}

		case op == 7 && isLive && !hasUncomm && len(st.subRecs) > 0:
			var key string
			for k := range st.subRecs {
				key = k
				break
			}
			err := eng.SetSubRecordStatus(ctx, id, key, 2, false)
			require.NoError(t, err)
			lsn := eng.Runtime().StagedLSN()
			pendingByLSN[lsn] = pendingEffect{apply: func(m map[ulid.ULID]*fuzzRunOracle) {
				if r := m[id]; r != nil && r.live {
					r.subRecs[key] = 2
				}
			}}

		case op == 8 && isLive && !hasUncomm:
			mb := "mb0"
			if !st.mbClosed[mb] {
				switch rng.IntN(5) {
				case 0:
					stepCounter++
					itemID := fmt.Sprintf("mbi-%d", stepCounter)
					data := []byte(fmt.Sprintf(`{"mb":%d}`, stepCounter))
					_, err := eng.SaveMailboxItem(ctx, id, record.MailboxAppendReq{
						Mailbox: mb,
						ItemID:  itemID,
						Value:   data,
						ItemTag: mb,
					})
					if err == nil {
						lsn := eng.Runtime().StagedLSN()
						dataCP := bytes.Clone(data)
						pendingByLSN[lsn] = pendingEffect{apply: func(m map[ulid.ULID]*fuzzRunOracle) {
							if r := m[id]; r != nil && r.live {
								r.items[itemID] = dataCP
							}
						}}
					}
				case 1:
					wid := fmt.Sprintf("w-%d", step%2)
					_, err := eng.RecordMailboxWait(ctx, id, record.MailboxWait{
						Mailbox: mb,
						WaitID:  wid,
					})
					if err == nil {
						lsn := eng.Runtime().StagedLSN()
						pendingByLSN[lsn] = pendingEffect{apply: func(m map[ulid.ULID]*fuzzRunOracle) {
							if r := m[id]; r != nil && r.live {
								if r.mbWaits[mb] == nil {
									r.mbWaits[mb] = map[string]bool{}
								}
								r.mbWaits[mb][wid] = true
							}
						}}
					}
				case 2:
					if len(st.mbWaits[mb]) > 0 {
						var wid string
						for w := range st.mbWaits[mb] {
							wid = w
							break
						}
						_, err := eng.TimeoutMailboxWait(ctx, id, mb, wid, []byte(`{"timeout":true}`))
						if err == nil {
							lsn := eng.Runtime().StagedLSN()
							pendingByLSN[lsn] = pendingEffect{apply: func(m map[ulid.ULID]*fuzzRunOracle) {
								if r := m[id]; r != nil && r.live {
									delete(r.mbWaits[mb], wid)
									r.items[wid] = []byte(`{"timeout":true}`)
								}
							}}
						}
					}
				case 3:
					if len(st.mbWaits[mb]) > 0 {
						var wid string
						for w := range st.mbWaits[mb] {
							wid = w
							break
						}
						err := eng.DeleteMailboxWait(ctx, id, mb, wid)
						if err == nil {
							lsn := eng.Runtime().StagedLSN()
							pendingByLSN[lsn] = pendingEffect{apply: func(m map[ulid.ULID]*fuzzRunOracle) {
								if r := m[id]; r != nil && r.live {
									delete(r.mbWaits[mb], wid)
								}
							}}
						}
					}
				case 4:
					_, _, err := eng.CloseMailbox(ctx, id, record.MailboxClose{
						Mailbox: mb,
						ItemID:  fmt.Sprintf("mb-close-%d", step),
					})
					if err == nil {
						lsn := eng.Runtime().StagedLSN()
						pendingByLSN[lsn] = pendingEffect{apply: func(m map[ulid.ULID]*fuzzRunOracle) {
							if r := m[id]; r != nil && r.live {
								r.mbClosed[mb] = true
							}
						}}
					}
				}
			}

		case op == 9 && isLive && !hasUncomm:
			var newRK [16]byte
			keepOld := rng.IntN(2) == 0
			if !keepOld {
				copy(newRK[:], fmt.Sprintf("rk-mig-%04d", step))
			}
			body := []byte(fmt.Sprintf(`{"mig":%d}`, step))
			_, err := eng.CreateRecord(ctx, record.CreateRecordReq{
				ID:              id,
				Meta:            record.RecordMeta{ID: id, Body: body, QueueRoutingKey: newRK},
				Events:          [][]byte{[]byte(`{"em":1}`)},
				ReplaceIfExists: true,
			})
			require.NoError(t, err)
			lsn := eng.Runtime().StagedLSN()
			bodyCP := bytes.Clone(body)
			pendingByLSN[lsn] = pendingEffect{apply: func(m map[ulid.ULID]*fuzzRunOracle) {
				oldRK := [16]byte{}
				if prev := m[id]; prev != nil && prev.live {
					oldRK = prev.queueRoutingKey
				}
				effRK := newRK
				if effRK == ([16]byte{}) {
					effRK = oldRK
				}
				m[id] = &fuzzRunOracle{
					live:            true,
					body:            bodyCP,
					queueRoutingKey: effRK,
					items:           map[string][]byte{},
					subRecs:         map[string]uint8{},
					mbClosed:        map[string]bool{},
					mbWaits:         map[string]map[string]bool{},
				}
			}}

		case op == 10 && isLive && !hasUncomm:
			err := eng.DeleteRecord(ctx, record.DeleteRecordReq{ID: id})
			require.NoError(t, err)
			lsn := eng.Runtime().StagedLSN()
			pendingByLSN[lsn] = pendingEffect{apply: func(m map[ulid.ULID]*fuzzRunOracle) {
				if r := m[id]; r != nil {
					r.live = false
				}
			}}

		case op == 11 || op == 12:
			c := eng.CommittedLSN()
			a := eng.AppliedLSN()
			if c > a {
				target := a + 1 + uint64(rng.IntN(int(c-a)))
				_, _, err := eng.Runtime().StepApplyUpTo(ctx, target)
				require.NoError(t, err)
			}

		case op == 13:
			c := eng.CommittedLSN()
			if c > eng.Runtime().PersistedCommittedLSN() {
				require.NoError(t, eng.Runtime().PersistCommit(c))
			}
			_ = eng.FlushRun(id)

		case op == 14:
			c := eng.CommittedLSN()
			if c > 0 {
				if c > eng.Runtime().PersistedCommittedLSN() {
					require.NoError(t, eng.Runtime().PersistCommit(c))
				}
				require.NoError(t, eng.FlushDirtyForSnapshot(ctx, c, 0))
			}

		case op == 15 && !hasUncomm:
			// Live non-crash fault #1: ErrOverlayFull admission rejection + live retry!
			origMax := eng.applyQ.maxBytes.Load()
			eng.applyQ.maxBytes.Store(1)
			if isLive {
				err := eng.UpdateRecordMeta(ctx, id, record.MetaPatch{
					Body: []byte(`{"fail":1}`), ReplaceBody: true,
				})
				require.ErrorIs(t, err, ErrOverlayFull, "tiny overlay budget must fail with ErrOverlayFull")
			} else {
				_, err := eng.CreateRecord(ctx, record.CreateRecordReq{
					ID:              id,
					Meta:            record.RecordMeta{ID: id, Body: []byte(`{"fail":1}`)},
					Events:          [][]byte{[]byte(`{"e":1}`)},
					ReplaceIfExists: st != nil,
				})
				require.ErrorIs(t, err, ErrOverlayFull, "tiny overlay budget must fail with ErrOverlayFull")
			}
			eng.applyQ.maxBytes.Store(origMax)

		case op == 16 && !hasUncomm:
			// Live non-crash fault #2: transient replication hook error -> leaves
			// uncommitted suffix in overlay -> Fence + TruncateUnappliedSuffix + Unfence + live retry!
			beforeC := eng.CommittedLSN()
			if beforeC > eng.AppliedLSN() {
				_, _, err := eng.Runtime().StepApplyUpTo(ctx, beforeC)
				require.NoError(t, err)
			}
			if beforeC > eng.Runtime().PersistedCommittedLSN() {
				require.NoError(t, eng.Runtime().PersistCommit(beforeC))
			}
			failNextHook.Store(true)
			if isLive {
				err := eng.UpdateRecordMeta(ctx, id, record.MetaPatch{
					Body: []byte(`{"uncommitted":true}`), ReplaceBody: true,
				})
				require.Error(t, err)
			} else {
				_, err := eng.CreateRecord(ctx, record.CreateRecordReq{
					ID:              id,
					Meta:            record.RecordMeta{ID: id, Body: []byte(`{"uncommitted":true}`)},
					Events:          [][]byte{[]byte(`{"e":1}`)},
					ReplaceIfExists: st != nil,
				})
				require.Error(t, err)
			}
			verifyAllInvariants(fmt.Sprintf("step=%d_pre_truncate", step))
			_, _, _, err := eng.Fence()
			require.NoError(t, err)
			anchorMu.Lock()
			anc := anchorsByLSN[beforeC]
			anchorMu.Unlock()
			require.NoError(t, eng.TruncateUnappliedSuffix(beforeC, anc.term, anc.hash))
			term++
			eng.Unfence(term)

		case op == 17 && !hasUncomm:
			// Crash + SimFS PowerLoss (PowerLossDropAll or PowerLossReorderSubset) + Recover!
			c := eng.CommittedLSN()
			if c > eng.Runtime().PersistedCommittedLSN() {
				require.NoError(t, eng.Runtime().PersistCommit(c))
			}
			pBefore := eng.Runtime().PersistedCommittedLSN()
			require.NoError(t, eng.Close())
			require.NoError(t, coord.Close())
			eng = nil
			coord = nil

			if rng.IntN(2) == 0 {
				walFS.Crash(sim.PowerLossDropAll)
				coldFS.Crash(sim.PowerLossDropAll)
			} else {
				walFS.Crash(sim.PowerLossReorderSubset)
				coldFS.Crash(sim.PowerLossReorderSubset)
			}

			eng, coord = openPair()
			recC := eng.CommittedLSN()
			require.GreaterOrEqual(t, recC, pBefore, "recovered C regressed below persisted P")
			if recC > eng.AppliedLSN() {
				_, _, err := eng.Runtime().StepApplyUpTo(ctx, recC)
				require.NoError(t, err)
			}
			term++
			eng.Unfence(term)
			attachHook(eng)
			if snap, ok := snapsByLSN[recC]; ok {
				oracle = cloneFuzzOracle(snap)
				oracleLSN = recC
			}
		}

		verifyAllInvariants(fmt.Sprintf("step=%d_op=%d", step, op))
	}

	// End-of-seed drain & resource-return gate.
	if c := eng.CommittedLSN(); c > eng.AppliedLSN() {
		_, _, err := eng.Runtime().StepApplyUpTo(ctx, c)
		require.NoError(t, err)
	}
	for _, id := range runIDs {
		if st := oracle[id]; st != nil && st.live {
			require.NoError(t, eng.DeleteRecord(ctx, record.DeleteRecordReq{ID: id}))
			st.live = false
		}
	}
	if c := eng.CommittedLSN(); c > eng.AppliedLSN() {
		_, _, err := eng.Runtime().StepApplyUpTo(ctx, c)
		require.NoError(t, err)
	}
	if c := eng.CommittedLSN(); c > eng.Runtime().PersistedCommittedLSN() {
		require.NoError(t, eng.Runtime().PersistCommit(c))
	}
	assertRunOverlayBijection(t, eng)
	require.Equal(t, int64(0), eng.OverlayBytes(), "end-of-seed OverlayBytes must return to 0")
	require.False(t, eng.HasPendingOverlay(), "end-of-seed HasPendingOverlay must be false")
	sprigs := *eng.index.sprigs.Load()
	for i := range sprigs {
		sp := &sprigs[i]
		sp.mu.RLock()
		ov := sp.overlay
		sp.mu.RUnlock()
		require.Nil(t, ov, "end-of-seed sprig %d sp.overlay must be nil", i)
	}
}

// TestRunOverlayConcurrentStress races k=16 parallel same-run SaveSteps
// (distinct + colliding stepIDs), concurrent LoadSections/LoadItemsByID/
// RecordExists readers, UpdateRecordMeta, background StepApplyUpTo, and
// FlushRun under -race, asserting zero races, zero lost committed steps,
// zero uncommitted reads, and clean drain back to OverlayBytes() == 0.
func TestRunOverlayConcurrentStress(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_770_600_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(8801))
	coldFS := sim.NewSimFS(sim.NewRand(8802))

	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = coord.Close() }()

	eng, err := New(
		WithClock(clk),
		WithShardID(1),
		WithArenaBytes(8<<20),
		WithMaxOverflowBytes(16<<20),
		WithMaxRuns(256),
		WithColdStore(coldFS, cold.WithSyncIO(true)),
		WithSharedWAL(coord),
		WithCommitTracking(true),
		WithOverlayMaxBytes(16<<20),
		WithKeyTTL(24*time.Hour),
	)
	require.NoError(t, err)
	defer func() { _ = eng.Close() }()
	eng.SetTerm(1)

	eng.SetReplicationHook(overlayTestReplHook(func(_ context.Context, rec wal.Record) error {
		eng.SetCommittedLSN(rec.LSN)
		return nil
	}))

	var rk [16]byte
	copy(rk[:], "stress-route-key")
	id := overlayTestULID(88001)
	_, err = eng.CreateRecord(ctx, record.CreateRecordReq{
		ID:     id,
		Meta:   record.RecordMeta{ID: id, Body: []byte(`{"stress":true}`), QueueRoutingKey: rk},
		Events: [][]byte{[]byte(`{"e":1}`)},
	})
	require.NoError(t, err)
	_, _, err = eng.Runtime().StepApplyUpTo(ctx, 1)
	require.NoError(t, err)

	const workers = 16
	const stepsPerWorker = 12
	var (
		wg      sync.WaitGroup
		stopBg  atomic.Bool
		errOnce sync.Once
		firstEr error
	)
	recordErr := func(err error) {
		if err != nil {
			errOnce.Do(func() { firstEr = err })
		}
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for !stopBg.Load() {
			if c := eng.CommittedLSN(); c > eng.AppliedLSN() {
				_, _, err := eng.Runtime().StepApplyUpTo(ctx, c)
				if err != nil && !errors.Is(err, ErrEngineClosed) {
					recordErr(err)
					return
				}
			}
			if c := eng.CommittedLSN(); c > eng.Runtime().PersistedCommittedLSN() {
				_ = eng.Runtime().PersistCommit(c)
			}
			_ = eng.FlushRun(id)
			time.Sleep(time.Millisecond)
		}
	}()

	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stopBg.Load() {
				sec, err := eng.LoadSections(ctx, id, record.SectionAll)
				if err != nil {
					recordErr(err)
					return
				}
				if sec.Meta.QueueRoutingKey != rk {
					recordErr(fmt.Errorf("QueueRoutingKey drifted: %x != %x", sec.Meta.QueueRoutingKey, rk))
					return
				}
				_, err = eng.LoadItemsByID(ctx, id, []string{"w0-s0", "shared-0"})
				if err != nil {
					recordErr(err)
					return
				}
				ok, err := eng.RecordExists(ctx, id)
				if err != nil || !ok {
					recordErr(fmt.Errorf("RecordExists failed: ok=%v err=%v", ok, err))
					return
				}
			}
		}()
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			err := eng.UpdateRecordMeta(ctx, id, record.MetaPatch{
				Body:          []byte(fmt.Sprintf(`{"u":%d}`, i)),
				ReplaceBody:   true,
				UserFlagsMask: 0xFF,
				UserFlagsVal:  uint8(i),
			})
			if err != nil {
				recordErr(err)
				return
			}
		}
	}()

	var writerWG sync.WaitGroup
	for wIdx := 0; wIdx < workers; wIdx++ {
		wIdx := wIdx
		writerWG.Add(1)
		go func() {
			defer writerWG.Done()
			for j := 0; j < stepsPerWorker; j++ {
				sid := fmt.Sprintf("w%d-s%d", wIdx, j)
				data := []byte(fmt.Sprintf(`{"w":%d,"j":%d}`, wIdx, j))
				if _, err := eng.AppendItem(ctx, record.AppendItemReq{
					ID:     id,
					ItemID: sid,
					Data:   data,
				}); err != nil {
					recordErr(err)
					return
				}
				sharedID := fmt.Sprintf("shared-%d", j%3)
				if _, err := eng.AppendItem(ctx, record.AppendItemReq{
					ID:     id,
					ItemID: sharedID,
					Data:   []byte(`{"shared":1}`),
				}); err != nil && !errors.Is(err, record.ErrIdempotentItem) && !errors.Is(err, record.ErrDuplicateItem) {
					recordErr(err)
					return
				}
			}
		}()
	}

	writerWG.Wait()
	stopBg.Store(true)
	wg.Wait()
	require.NoError(t, firstEr)

	if c := eng.CommittedLSN(); c > eng.AppliedLSN() {
		_, _, err := eng.Runtime().StepApplyUpTo(ctx, c)
		require.NoError(t, err)
	}
	assertRunOverlayBijection(t, eng)
	require.Equal(t, int64(0), eng.OverlayBytes())
	require.False(t, eng.HasPendingOverlay())

	sec, err := eng.LoadSections(ctx, id, record.SectionAll)
	require.NoError(t, err)
	require.Equal(t, rk, sec.Meta.QueueRoutingKey)
	for wIdx := 0; wIdx < workers; wIdx++ {
		for j := 0; j < stepsPerWorker; j++ {
			sid := fmt.Sprintf("w%d-s%d", wIdx, j)
			want := []byte(fmt.Sprintf(`{"w":%d,"j":%d}`, wIdx, j))
			require.Equal(t, want, sec.Items[sid], "lost or corrupted step %s", sid)
		}
	}
	for j := 0; j < 3; j++ {
		require.Equal(t, []byte(`{"shared":1}`), sec.Items[fmt.Sprintf("shared-%d", j)])
	}
}

// TestRunOverlayAdversarialRegressions covers every P0/P1/P2/P3 finding caught
// during independent adversarial review of Seam 6.1b-1.
func TestRunOverlayAdversarialRegressions(t *testing.T) {
	ctx := context.Background()

	t.Run("P0_1_PostOnStagedFailureAndOOMMigrateApply", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_771_000_000, 0))
		host := &fakePartitionHost{autoCom: true}
		eng, err := New(
			WithClock(clk),
			WithArenaBytes(4<<20),
			WithMaxRuns(128),
			WithPartitionHost(host),
			WithKeyTTL(24*time.Hour),
		)
		require.NoError(t, err)
		defer func() { _ = eng.Close() }()
		host.eng = eng

		// Part A: StageOp fails AFTER onStaged already enqueued rec into applyQ.
		// sp.linkOverlayLocked ran inside onStaged under applyQ.mu, so
		// applyQ <-> sp.overlay bijection MUST hold immediately and TruncateOverlay
		// must cleanly release the record.
		id := overlayTestULID(9001)
		host.failAfterOnStaged = errors.New("injected post-onStaged WAL error")
		_, err = eng.CreateRecord(ctx, record.CreateRecordReq{
			ID:     id,
			Meta:   record.RecordMeta{ID: id, Body: []byte(`{"k":"v"}`)},
			Events: [][]byte{[]byte(`{"e":1}`)},
		})
		require.Error(t, err)
		assertRunOverlayBijection(t, eng)
		require.Greater(t, eng.OverlayBytes(), int64(0))
		eng.TruncateOverlay(0)
		assertRunOverlayBijection(t, eng)
		require.Equal(t, int64(0), eng.OverlayBytes())
		require.False(t, eng.HasPendingOverlay())

		// Part B: Concurrent OOM MigrateRecord / ApplyOverlayUpTo under -race.
		// A slab OOM BEFORE sp.mu.Lock() must leave rec linked in sp.overlay
		// (rec.inSprig.Load() == true) and NOT advance appliedLSN or drop rec.
		// With 8 MiB arena (2 x 4 MiB slabs): Class 0 (4 KiB headers) takes 1
		// slab, and Class 3 (256 KiB chunks, 16 chunks/slab, maxAutoStepChunkClass=3)
		// takes the 2nd slab. Filling 15 chunks of Class 3 leaves 1 chunk free,
		// so a MigrateRecord requiring 2 x 256 KiB chunks deterministically hits
		// ErrOutOfMemory during off-sprig slab allocation before sp.mu.Lock().
		walFS := sim.NewSimFS(sim.NewRand(9002))
		coldFS := sim.NewSimFS(sim.NewRand(9003))
		eng2, err := New(
			WithClock(clk),
			WithArenaBytes(8<<20),
			WithMaxRuns(256),
			WithWALStore(walFS, wal.WithPerShardLSN(true), wal.WithSegmentBytes(512<<10)),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
			WithKeyTTL(24*time.Hour),
		)
		require.NoError(t, err)
		defer func() { _ = eng2.Close() }()

		bigPayload := bytes.Repeat([]byte("A"), 128<<10) // Class 3 (256 KiB)
		var fillerIDs []ulid.ULID
		for i := 0; i < 15; i++ {
			fid := overlayTestULID(uint64(9010 + i))
			_, err := eng2.CreateRecord(ctx, record.CreateRecordReq{
				ID:     fid,
				Meta:   record.RecordMeta{ID: fid, Body: []byte(`{"f":1}`)},
				Events: [][]byte{[]byte(`{"e":1}`)},
			})
			require.NoError(t, err)
			_, err = eng2.AppendItem(ctx, record.AppendItemReq{ID: fid, ItemID: "big", Data: bigPayload})
			require.NoError(t, err)
			fillerIDs = append(fillerIDs, fid)
			_, _, err = eng2.Runtime().StepApplyUpTo(ctx, eng2.CommittedLSN())
			require.NoError(t, err)
		}
		eng2.Runtime().PauseAndDrainApply()

		// Stage a MigrateRecord requiring 2 Class-3 (256 KiB) chunks -> hits OOM!
		migID := overlayTestULID(9099)
		_, err = eng2.CreateRecord(ctx, record.CreateRecordReq{
			ID:              migID,
			ReplaceIfExists: true,
			Meta:            record.RecordMeta{ID: migID, Body: []byte(`{"mig":true}`)},
			Events:          [][]byte{[]byte(`{"e":1}`)},
			Items: []record.KeyedBlob{
				{ID: "m1", Data: bytes.Repeat([]byte("M"), 128<<10)},
				{ID: "m2", Data: bytes.Repeat([]byte("N"), 128<<10)},
			},
			Order: []string{"m1", "m2"},
		})
		require.NoError(t, err)
		migLSN := eng2.CommittedLSN()
		preApplied := eng2.applyQ.appliedLSN.Load()

		// Race concurrent LoadSections readers against ApplyOverlayUpTo hitting OOM.
		var wg sync.WaitGroup
		stopRead := atomic.Bool{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stopRead.Load() {
				sec, rErr := eng2.LoadSections(ctx, migID, record.SectionAll)
				if rErr == nil {
					_ = sec.Items["m1"]
				}
			}
		}()
		oomRes := eng2.ApplyOverlayUpTo(migLSN)
		stopRead.Store(true)
		wg.Wait()

		require.ErrorIs(t, oomRes.Err, ErrOutOfMemory)
		require.Equal(t, preApplied, oomRes.AppliedThrough, "OOM before sp.mu must not advance appliedLSN")
		require.Equal(t, preApplied, eng2.applyQ.appliedLSN.Load())
		require.Equal(t, migLSN, oomRes.NeedPersistedCommit)
		assertRunOverlayBijection(t, eng2)

		// Spill fillers to cold and retry ApplyOverlayUpTo -> must succeed with zero lost data.
		require.NoError(t, eng2.Runtime().PersistCommit(migLSN))
		for _, fid := range fillerIDs {
			require.NoError(t, eng2.FlushRun(fid))
		}
		okRes := eng2.ApplyOverlayUpTo(migLSN)
		require.NoError(t, okRes.Err)
		require.Equal(t, migLSN, okRes.AppliedThrough)
		assertRunOverlayBijection(t, eng2)
		require.Equal(t, int64(0), eng2.OverlayBytes())
		sec, err := eng2.LoadSections(ctx, migID, record.SectionAll)
		require.NoError(t, err)
		require.Equal(t, bytes.Repeat([]byte("M"), 128<<10), sec.Items["m1"])
		require.Equal(t, bytes.Repeat([]byte("N"), 128<<10), sec.Items["m2"])
	})

	t.Run("P0_2_LoadItemsByIDUncommittedShadowAndFuzzyCold", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_771_000_100, 0))
		coldFS := sim.NewSimFS(sim.NewRand(9004))
		host := &fakePartitionHost{autoCom: true}
		eng, err := New(
			WithClock(clk),
			WithArenaBytes(4<<20),
			WithMaxRuns(128),
			WithPartitionHost(host),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
			WithKeyTTL(24*time.Hour),
		)
		require.NoError(t, err)
		defer func() { _ = eng.Close() }()
		host.eng = eng

		// Part A: Committed unapplied SaveStep(R, "s1", "v1") followed by
		// uncommitted Delete(R) + Create(R) + SaveStep(R, "s1", "v2").
		id := overlayTestULID(9101)
		_, err = eng.CreateRecord(ctx, record.CreateRecordReq{
			ID:     id,
			Meta:   record.RecordMeta{ID: id, Body: []byte(`{"v":1}`)},
			Events: [][]byte{[]byte(`{"e":1}`)},
		})
		require.NoError(t, err)
		res := eng.ApplyOverlayUpTo(host.CommittedLSN())
		require.NoError(t, res.Err)

		_, err = eng.AppendItem(ctx, record.AppendItemReq{ID: id, ItemID: "s1", Data: []byte(`"v1"`)})
		require.NoError(t, err)
		c := host.CommittedLSN()

		// Stage uncommitted Delete + Create + SaveStep("s1", "v2") directly via StagePartitionOp.
		delPayload := encodeWALDeleteRun(clk.NowMS(), id, true, 3, nil, record.GlobalKeyRef{}, 0, nil)
		require.NoError(t, eng.StagePartitionOp(c+1, partition.PartitionSeq(c+1), delPayload))
		createHdr := hotRunHeader{RunID: id, EventSize: 7, StateSize: 7}
		createPayload, err := encodeWALCreateRun(clk.NowMS(), id, &createHdr, nil, mustEncodeEvents(t, [][]byte{[]byte(`{"e":2}`)}), nil, nil, 4)
		require.NoError(t, err)
		require.NoError(t, eng.StagePartitionOp(c+2, partition.PartitionSeq(c+2), createPayload))
		ssPayload, _, err := encodeWALSaveStepOwned(clk.NowMS(), id, "s1", []byte(`"v2"`), 0, "")
		require.NoError(t, err)
		require.NoError(t, eng.StagePartitionOp(c+3, partition.PartitionSeq(c+3), ssPayload))

		items, err := eng.LoadItemsByID(ctx, id, []string{"s1"})
		require.NoError(t, err)
		require.Equal(t, []byte(`"v1"`), items["s1"], "LoadItemsByID must never read uncommitted SaveStep shadowing committed s1")

		// Clean up uncommitted ops before Part B.
		eng.TruncateOverlay(c)
		res = eng.ApplyOverlayUpTo(c)
		require.NoError(t, res.Err)

		// Part B: Fuzzy snapshot cold shadow — cold has "s1":"v2", catchupColdFlushed[id]=c2+10,
		// and a committed overlay SaveStep("s1":"v1") sits at lsn=c2+1 <= c2+10.
		id2 := overlayTestULID(9102)
		_, err = eng.CreateRecord(ctx, record.CreateRecordReq{
			ID:     id2,
			Meta:   record.RecordMeta{ID: id2, Body: []byte(`{"v":2}`)},
			Events: [][]byte{[]byte(`{"e":2}`)},
		})
		require.NoError(t, err)
		_, err = eng.AppendItem(ctx, record.AppendItemReq{ID: id2, ItemID: "s1", Data: []byte(`"v2"`)})
		require.NoError(t, err)
		c2 := host.CommittedLSN()
		res = eng.ApplyOverlayUpTo(c2)
		require.NoError(t, res.Err)
		eng.adapter.Staging().(*runOverlayStaging).SetPersistedCommitLSN(c2)
		require.NoError(t, eng.FlushRun(id2))

		staleLSN := c2 + 1
		eng.setCatchupColdFlushed(map[ulid.ULID]uint64{id2: c2 + 10}, c2+10)
		stalePayload, _, err := encodeWALSaveStepOwned(clk.NowMS(), id2, "s1", []byte(`"v1"`), 0, "")
		require.NoError(t, err)
		require.NoError(t, eng.StagePartitionOp(staleLSN, partition.PartitionSeq(staleLSN), stalePayload))
		eng.AdvanceOverlayCommit(staleLSN)

		items2, err := eng.LoadItemsByID(ctx, id2, []string{"s1"})
		require.NoError(t, err)
		require.Equal(t, []byte(`"v2"`), items2["s1"], "LoadItemsByID must ignore fuzzy-superseded overlay SaveStep <= catchupColdFlushed")
	})

	t.Run("P1_1_ConcurrentDeleteRunWithLSNNoDoubleQueue", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_771_000_200, 0))
		walFS := sim.NewSimFS(sim.NewRand(9005))
		coldFS := sim.NewSimFS(sim.NewRand(9006))
		eng, err := New(
			WithClock(clk),
			WithArenaBytes(16<<20),
			WithMaxRuns(256),
			WithWALStore(walFS, wal.WithPerShardLSN(true), wal.WithSegmentBytes(64<<10)),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
			WithKeyTTL(24*time.Hour),
		)
		require.NoError(t, err)
		defer func() { _ = eng.Close() }()

		ids := make([]ulid.ULID, 20)
		for i := range ids {
			ids[i] = overlayTestULID(uint64(9200 + i))
			_, err := eng.CreateRecord(ctx, record.CreateRecordReq{
				ID:     ids[i],
				Meta:   record.RecordMeta{ID: ids[i], Body: []byte(`{"c":1}`)},
				Events: [][]byte{[]byte(`{"e":1}`)},
			})
			require.NoError(t, err)
			_, err = eng.AppendItem(ctx, record.AppendItemReq{
				ID:     ids[i],
				ItemID: "s",
				Data:   bytes.Repeat([]byte("X"), 4096),
			})
			require.NoError(t, err)
			require.NoError(t, eng.FlushRun(ids[i]))
		}

		// Race concurrent DeleteRecord + FlushTombstones / queueUnqueuedColdDeletesLocked.
		var wg sync.WaitGroup
		stopFlush := atomic.Bool{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stopFlush.Load() {
				_ = eng.FlushTombstones()
			}
		}()
		for _, id := range ids {
			require.NoError(t, eng.DeleteRecord(ctx, record.DeleteRecordReq{ID: id, SkipOutbox: true}))
		}
		_, _, err = eng.Runtime().StepApplyUpTo(ctx, eng.CommittedLSN())
		require.NoError(t, err)
		stopFlush.Store(true)
		wg.Wait()

		require.NoError(t, eng.FlushTombstones())
		require.False(t, eng.hasUnpersistedColdDeletes(), "all cold deletes must be flushed")
		quiesceAndVerifyConservation(t, eng)
	})

	t.Run("P1_2_ResetClearsCatchupColdFlushed", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_771_000_300, 0))
		walFS := sim.NewSimFS(sim.NewRand(9007))
		coldFS := sim.NewSimFS(sim.NewRand(9008))
		eng, err := New(
			WithClock(clk),
			WithArenaBytes(4<<20),
			WithMaxRuns(128),
			WithWALStore(walFS, wal.WithPerShardLSN(true), wal.WithSegmentBytes(64<<10)),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
			WithKeyTTL(24*time.Hour),
		)
		require.NoError(t, err)
		defer func() { _ = eng.Close() }()
		eng.Runtime().PauseAndDrainApply()

		id := overlayTestULID(9301)
		eng.setCatchupColdFlushed(map[ulid.ULID]uint64{id: 10}, 10)
		require.Equal(t, uint64(10), eng.catchupColdFlushedForRun(id))

		// Simulating RecShardReset(0) outside recovery/rebuild must clear stale catchupColdFlushed.
		staging := eng.adapter.Staging().(*runOverlayStaging)
		staging.Reset(0)
		require.Equal(t, uint64(0), eng.catchupColdFlushedForRun(id))

		// Subsequent mutations at lsn <= 10 must apply and be readable.
		createHdr := hotRunHeader{RunID: id, EventSize: 7, StateSize: 7}
		createPayload, err := encodeWALCreateRun(clk.NowMS(), id, &createHdr, nil, mustEncodeEvents(t, [][]byte{[]byte(`{"e":1}`)}), nil, nil, 1)
		require.NoError(t, err)
		require.NoError(t, staging.Add(1, createPayload))
		ssPayload, _, err := encodeWALSaveStepOwned(clk.NowMS(), id, "s1", []byte(`"fresh"`), 0, "")
		require.NoError(t, err)
		require.NoError(t, staging.Add(2, ssPayload))
		staging.AdvanceCommit(2)

		secBefore, err := eng.LoadSections(ctx, id, record.SectionAll)
		require.NoError(t, err)
		require.Equal(t, []byte(`"fresh"`), secBefore.Items["s1"])

		res := staging.Apply(2)
		require.NoError(t, res.Err)
		require.Equal(t, uint64(2), res.AppliedThrough)

		secAfter, err := eng.LoadSections(ctx, id, record.SectionAll)
		require.NoError(t, err)
		require.Equal(t, []byte(`"fresh"`), secAfter.Items["s1"])
	})

	t.Run("P1_3_PipelinedDeleteNextGenMonotonic", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_771_000_400, 0))
		host := &fakePartitionHost{autoCom: false}
		eng, err := New(
			WithClock(clk),
			WithArenaBytes(4<<20),
			WithMaxRuns(128),
			WithPartitionHost(host),
			WithKeyTTL(24*time.Hour),
		)
		require.NoError(t, err)
		defer func() { _ = eng.Close() }()
		host.eng = eng

		id := overlayTestULID(9401)
		host.autoCom = true
		_, err = eng.CreateRecord(ctx, record.CreateRecordReq{
			ID:     id,
			Meta:   record.RecordMeta{ID: id, Body: []byte(`{"g":1}`)},
			Events: [][]byte{[]byte(`{"e":1}`)},
		})
		require.NoError(t, err)
		res := eng.ApplyOverlayUpTo(host.CommittedLSN())
		require.NoError(t, res.Err)

		// Stage 3 uncommitted SaveSteps, then pipeline DeleteRecord behind them.
		host.autoCom = false
		for i := 1; i <= 3; i++ {
			_, err := eng.AppendItem(ctx, record.AppendItemReq{
				ID:     id,
				ItemID: fmt.Sprintf("s%d", i),
				Data:   []byte(`"ok"`),
			})
			require.NoError(t, err)
		}
		require.NoError(t, eng.DeleteRecord(ctx, record.DeleteRecordReq{ID: id, SkipOutbox: true}))

		// Commit all 4 ops and compare overlayRunModel.gen with materialized RunIndexEntry.Generation.
		topLSN := host.nextLSN
		host.committedLSN.Store(topLSN)
		eng.AdvanceOverlayCommit(topLSN)

		hint := uint32(eng.index.SprigFor(id))
		sp, bi, ok := eng.index.tryRLockSprig(id)
		require.True(t, ok)
		slot, ent, found := sp.findLocked(bi, id)
		m, _, err := eng.loadCommittedModelLocked(sp, slot, ent, found, id, topLSN, hint, 0, nil)
		sp.mu.RUnlock()
		require.NoError(t, err)
		require.False(t, m.live)
		require.True(t, m.tombstoned)
		require.GreaterOrEqual(t, m.gen, uint32(5), "Delete pipelined behind 3 SaveSteps must compute gen >= 5")

		res = eng.ApplyOverlayUpTo(topLSN)
		require.NoError(t, res.Err)
		entAfter, ok := eng.IndexLookup(id)
		require.True(t, ok)
		require.Equal(t, TierTombstone, entAfter.TierState())
		require.Equal(t, m.gen, entAfter.Generation, "materialized tombstone Generation must match overlayRunModel")
	})

	t.Run("P2_1_UnlinkTruncateRestoresStepIdx", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_771_000_500, 0))
		host := &fakePartitionHost{autoCom: false}
		eng, err := New(
			WithClock(clk),
			WithArenaBytes(4<<20),
			WithMaxRuns(128),
			WithPartitionHost(host),
			WithKeyTTL(24*time.Hour),
		)
		require.NoError(t, err)
		defer func() { _ = eng.Close() }()
		host.eng = eng

		id := overlayTestULID(9501)
		host.autoCom = true
		_, err = eng.CreateRecord(ctx, record.CreateRecordReq{
			ID:     id,
			Meta:   record.RecordMeta{ID: id, Body: []byte(`{"idx":1}`)},
			Events: [][]byte{[]byte(`{"e":1}`)},
		})
		require.NoError(t, err)
		res := eng.ApplyOverlayUpTo(host.CommittedLSN())
		require.NoError(t, res.Err)
		baseLSN := host.CommittedLSN()

		// Stage 10 SaveSteps (> 8 so stepIdx is built) with structCount == 0,
		// including an earlier "s1" at baseLSN+1 and a later duplicate "s1" at baseLSN+10.
		for i := 1; i <= 9; i++ {
			lsn := baseLSN + uint64(i)
			p, _, err := encodeWALSaveStepOwned(clk.NowMS(), id, fmt.Sprintf("s%d", i), []byte(`"v1"`), 0, "")
			require.NoError(t, err)
			require.NoError(t, eng.StagePartitionOp(lsn, partition.PartitionSeq(lsn), p))
		}
		dupLSN := baseLSN + 10
		dupP, _, err := encodeWALSaveStepOwned(clk.NowMS(), id, "s1", []byte(`"v2"`), 0, "")
		require.NoError(t, err)
		require.NoError(t, eng.StagePartitionOp(dupLSN, partition.PartitionSeq(dupLSN), dupP))

		// Truncate back to baseLSN+9 (dropping only dupLSN).
		eng.TruncateOverlay(baseLSN + 9)
		sp, _, ok := eng.index.tryRLockSprig(id)
		require.True(t, ok)
		chain := sp.overlay[id]
		require.NotNil(t, chain)
		require.NotNil(t, chain.stepIdx, "expected stepIdx to be built for count > 8")
		require.Equal(t, 0, chain.structCount)
		foundS1 := chain.findSaveStepLocked("s1")
		sp.mu.RUnlock()
		require.NotNil(t, foundS1, "Truncate must restore earlier s1 into stepIdx even when structCount == 0")
		require.Equal(t, baseLSN+1, foundS1.lsn)
	})

	t.Run("P2_2_ApplyPartitionOpPostUnlinkColdDeleteError", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_771_000_600, 0))
		coldFS := sim.NewSimFS(sim.NewRand(9009))
		host := &fakePartitionHost{autoCom: true}
		eng, err := New(
			WithClock(clk),
			WithArenaBytes(4<<20),
			WithMaxRuns(128),
			WithPartitionHost(host),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
			WithKeyTTL(24*time.Hour),
		)
		require.NoError(t, err)
		defer func() { _ = eng.Close() }()
		host.eng = eng

		id := overlayTestULID(9601)
		_, err = eng.CreateRecord(ctx, record.CreateRecordReq{
			ID:     id,
			Meta:   record.RecordMeta{ID: id, Body: []byte(`{"cold":1}`)},
			Events: [][]byte{[]byte(`{"e":1}`)},
		})
		require.NoError(t, err)
		c1 := host.CommittedLSN()
		res := eng.ApplyOverlayUpTo(c1)
		require.NoError(t, res.Err)
		staging := eng.adapter.Staging().(*runOverlayStaging)
		staging.SetPersistedCommitLSN(c1)
		require.NoError(t, eng.FlushRun(id))

		// Stage a DeleteRun into applyQ, halt cold store so DeleteRunWithLSN
		// fails AFTER RunIndex mutation + sp.overlay unlink.
		delLSN := c1 + 1
		delSeq := partition.PartitionSeq(delLSN)
		delPayload := encodeWALDeleteRun(clk.NowMS(), id, true, 3, nil, record.GlobalKeyRef{}, 0, nil)
		require.NoError(t, eng.StagePartitionOp(delLSN, delSeq, delPayload))
		eng.AdvanceOverlayCommit(delLSN)

		coldFS.InjectSyncError(sim.ErrInjectedIO, 1)
		require.Error(t, eng.cold.SealActiveBlock())
		err = eng.ApplyPartitionOp(ctx, delLSN, delSeq, delPayload)
		require.Error(t, err)

		// fakeRec was already unlinked from sp.overlay; ApplyPartitionOp MUST
		// also have dequeued it from applyQ so bijection and OverlayBytes == 0 hold.
		assertRunOverlayBijection(t, eng)
		require.Equal(t, int64(0), staging.PendingCount())
		require.Equal(t, int64(0), eng.OverlayBytes())
	})

	t.Run("P2_4_And_P3_13_ZeroRouteMigratePreservesQueueRoutingKey", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_771_000_700, 0))
		coldFS := sim.NewSimFS(sim.NewRand(9010))
		host := &fakePartitionHost{autoCom: true}
		eng, err := New(
			WithClock(clk),
			WithArenaBytes(4<<20),
			WithMaxRuns(128),
			WithPartitionHost(host),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
			WithKeyTTL(24*time.Hour),
		)
		require.NoError(t, err)
		defer func() { _ = eng.Close() }()
		host.eng = eng

		rk := [16]byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88, 0x99, 0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0xFF, 0x01}

		// Part A (P3-13): Create(rk) + zero-route Migrate both unapplied in overlay.
		idA := overlayTestULID(9701)
		_, err = eng.CreateRecord(ctx, record.CreateRecordReq{
			ID:     idA,
			Meta:   record.RecordMeta{ID: idA, Body: []byte(`{"a":1}`), QueueRoutingKey: rk},
			Events: [][]byte{[]byte(`{"e":1}`)},
		})
		require.NoError(t, err)
		// Stage a raw zero-route RecMigrateRun directly on top of the unapplied Create.
		migLSN := host.CommittedLSN() + 1
		migReq := record.CreateRecordReq{
			ID:     idA,
			Meta:   record.RecordMeta{ID: idA, Body: []byte(`{"a":2}`)},
			Events: [][]byte{[]byte(`{"e":2}`)},
		}
		migPayload, err := encodeWALMigrateRun(clk.NowMS(), migReq, nil, nil, nil, hdrFlagMigrated, 2)
		require.NoError(t, err)
		require.NoError(t, eng.StagePartitionOp(migLSN, partition.PartitionSeq(migLSN), migPayload))
		host.nextLSN = migLSN
		host.nextSeq = partition.PartitionSeq(migLSN)
		host.committedLSN.Store(migLSN)
		eng.AdvanceOverlayCommit(migLSN)

		secOv, err := eng.LoadSections(ctx, idA, record.SectionMeta)
		require.NoError(t, err)
		require.Equal(t, rk, secOv.Meta.QueueRoutingKey, "overlay LoadSections must preserve QueueRoutingKey across Create -> zero-route Migrate")

		res := eng.ApplyOverlayUpTo(migLSN)
		require.NoError(t, res.Err)
		secMat, err := eng.LoadSections(ctx, idA, record.SectionMeta)
		require.NoError(t, err)
		require.Equal(t, rk, secMat.Meta.QueueRoutingKey, "materialized Migrate must preserve QueueRoutingKey from hot Create")

		// Part B (P2-4): Cold run with QueueRoutingKey=rk, then replay zero-route Migrate via ApplyPartitionOp.
		idB := overlayTestULID(9702)
		_, err = eng.CreateRecord(ctx, record.CreateRecordReq{
			ID:     idB,
			Meta:   record.RecordMeta{ID: idB, Body: []byte(`{"b":1}`), QueueRoutingKey: rk},
			Events: [][]byte{[]byte(`{"e":1}`)},
		})
		require.NoError(t, err)
		cB := host.CommittedLSN()
		res = eng.ApplyOverlayUpTo(cB)
		require.NoError(t, res.Err)
		eng.adapter.Staging().(*runOverlayStaging).SetPersistedCommitLSN(cB)
		require.NoError(t, eng.FlushRun(idB))

		migColdLSN := cB + 1
		migColdReq := record.CreateRecordReq{
			ID:     idB,
			Meta:   record.RecordMeta{ID: idB, Body: []byte(`{"b":2}`)},
			Events: [][]byte{[]byte(`{"e":3}`)},
		}
		migColdPayload, err := encodeWALMigrateRun(clk.NowMS(), migColdReq, nil, nil, nil, hdrFlagMigrated, 3)
		require.NoError(t, err)
		require.NoError(t, eng.ApplyPartitionOp(ctx, migColdLSN, partition.PartitionSeq(migColdLSN), migColdPayload))
		secColdMat, err := eng.LoadSections(ctx, idB, record.SectionMeta)
		require.NoError(t, err)
		require.Equal(t, rk, secColdMat.Meta.QueueRoutingKey, "materialized zero-route Migrate over cold run must preserve QueueRoutingKey")
	})

	t.Run("P3_12_CloseAndAbandonDrainOverlayBytes", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_771_000_800, 0))
		for _, mode := range []string{"close", "abandon"} {
			host := &fakePartitionHost{autoCom: true}
			eng, err := New(
				WithClock(clk),
				WithArenaBytes(4<<20),
				WithMaxRuns(64),
				WithPartitionHost(host),
				WithKeyTTL(24*time.Hour),
			)
			require.NoError(t, err)
			host.eng = eng

			id := overlayTestULID(9801)
			_, err = eng.CreateRecord(ctx, record.CreateRecordReq{
				ID:     id,
				Meta:   record.RecordMeta{ID: id, Body: []byte(`{"d":1}`)},
				Events: [][]byte{[]byte(`{"e":1}`)},
			})
			require.NoError(t, err)
			require.Greater(t, eng.OverlayBytes(), int64(0))

			if mode == "close" {
				require.NoError(t, eng.Close())
			} else {
				eng.AbandonAfterCrash()
			}
			require.Equal(t, int64(0), eng.OverlayBytes(), "mode=%s must drain OverlayBytes to 0", mode)
			require.False(t, eng.HasPendingOverlay(), "mode=%s must clear HasPendingOverlay", mode)
		}
	})
}

func mustEncodeEvents(t *testing.T, evts [][]byte) []byte {
	t.Helper()
	b, err := encodeEvents(evts)
	require.NoError(t, err)
	return b
}
