package engine

import (
	"errors"
	"math"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func TestDefragDrainsBetweenMaintenanceTicks(t *testing.T) {
	h := newCrashEnv(t, 5588, WithBackgroundMaintenance(time.Hour))
	h.open()
	defer func() { _ = h.eng.Close() }()
	seal := func(id ulid.ULID) {
		t.Helper()
		require.NoError(t, h.eng.FlushRun(id))
		require.NoError(t, h.eng.SealActiveColdBlock())
	}

	// the first seal wakes the worker.  the clock stays still so the
	// worker cannot start its next pass while we fill the other files.
	live := h.newID()
	step := []byte(`"survivor"`)
	h.create(live, "", step)
	seal(live)
	require.Eventually(t, func() bool { return h.eng.ColdStats().DefraggedBlocks == 1 }, 5*time.Second, time.Millisecond)

	var dead [70]ulid.ULID
	for i := range dead {
		dead[i] = h.newID()
		h.create(dead[i], "", nil)
		seal(dead[i])
	}
	for _, id := range dead {
		require.NoError(t, engDelete(h.ctx, h.eng, id))
	}
	require.NoError(t, h.eng.FlushTombstones())
	before := h.eng.ColdStats()
	require.EqualValues(t, len(dead), before.DefragEligibleBlocks)
	require.EqualValues(t, len(dead)-1, before.DefragZeroLiveBlocks)
	require.Len(t, h.eng.defragKick, 1)

	// no more writes arrive.  the worker must request each later pass
	// itself, including the scan after it empties the first batch.
	require.Eventually(t, func() bool {
		h.clock.Advance(60 * time.Millisecond)
		return h.eng.ColdStats().DefraggedBlocks == before.DefraggedBlocks+int64(len(dead))
	}, 5*time.Second, time.Millisecond)
	after := h.eng.ColdStats()
	require.Zero(t, after.DefragEligibleBlocks)
	require.Equal(t, before.LiveBytes, after.LiveBytes)
	require.EqualValues(t, before.LiveBytes, after.DefragCopiedBytes-before.DefragCopiedBytes)
	require.Less(t, h.clock.MonoNow(), time.Hour)
	h.mustStep(live, step)
	h.crashAndReopen()
	h.mustStep(live, step)
	for _, id := range dead {
		if _, err := engLoadAll(h.ctx, h.eng, id); !errors.Is(err, record.ErrNotFound) {
			t.Fatalf("run %s after restart, got %v", id, err)
		}
	}
}

func TestDefragWorkerYieldsToFlushAndRechecksPins(t *testing.T) {
	h := newCrashEnv(t, 5590)
	h.open()
	defer h.eng.Close()
	for range 12 {
		id := h.newID()
		h.create(id, "", nil)
		require.NoError(t, h.eng.FlushRun(id))
		require.NoError(t, h.eng.SealActiveColdBlock())
	}
	e := h.eng
	e.defragKick = make(chan struct{}, 1)
	e.walBudgetKick = make(chan struct{}, 1)
	e.walBudgetKick <- struct{}{}
	var d defragWorker
	d.run(e)
	require.Zero(t, e.ColdStats().DefraggedBlocks)
	require.Len(t, e.defragKick, 1)
	<-e.defragKick
	<-e.walBudgetKick
	e.maintKick = make(chan struct{}, 1)
	e.maintKick <- struct{}{}
	d.run(e)
	require.EqualValues(t, 1, e.ColdStats().DefraggedBlocks)
	require.Len(t, e.defragKick, 1)
	<-e.maintKick
	<-e.defragKick

	_, unpin, err := e.cold.SnapshotBlocks()
	require.NoError(t, err)
	defer unpin()
	before := e.ColdStats()
	d.run(e)
	require.Equal(t, before.DefraggedBlocks, e.ColdStats().DefraggedBlocks)
	require.Empty(t, e.defragKick)
	unpin()
	d.run(e)
	require.Zero(t, e.ColdStats().DefragEligibleBlocks)
}

func TestDefragWorkerSkipsPinnedBatch(t *testing.T) {
	for _, tc := range []struct {
		name  string
		flush bool
	}{{"continue", false}, {"yield", true}} {
		t.Run(tc.name, func(t *testing.T) {
			h := newCrashEnv(t, 5593)
			h.open()
			e := h.eng
			defer e.Close()
			for range 65 {
				id := h.newID()
				h.create(id, "", nil)
				require.NoError(t, e.FlushRun(id))
				require.NoError(t, e.SealActiveColdBlock())
			}
			var d defragWorker
			_, err := e.defragStep(&d.batch)
			require.NoError(t, err)
			// pin the rest of the saved batch.  the next scan can
			// still retire the last file without waiting for unpins.
			ids := e.cold.DefragEligible()
			require.Len(t, ids, 64)
			for _, id := range ids[:63] {
				require.NoError(t, e.cold.PinBlock(id))
				defer e.cold.UnpinBlock(id)
			}
			e.defragKick = make(chan struct{}, 1)
			e.defragPressure.Store(defragCritical)
			if tc.flush {
				d.yielded = true
				e.walBudgetKick = make(chan struct{}, 1)
				e.walBudgetKick <- struct{}{}
				require.Equal(t, defragLimits(defragCritical, 1).pause, d.run(e))
				require.Len(t, e.defragKick, 1)
				require.EqualValues(t, 1, e.ColdStats().DefraggedBlocks)
				<-e.defragKick
				<-e.walBudgetKick
			}
			d.run(e)
			require.EqualValues(t, 2, e.ColdStats().DefraggedBlocks)
			require.Empty(t, e.defragKick)
		})
	}
}

func TestDefragWorkerBudget(t *testing.T) {
	e := &Engine{defragKick: make(chan struct{}, 1)}
	for _, tc := range []struct {
		free, total uint64
		level       uint32
		wake        bool
	}{
		{0, 0, defragNormal, false},
		{31, 100, defragNormal, false},
		{30, 100, defragPressure, true},
		{29, 100, defragPressure, false},
		{20, 100, defragCritical, true},
		{0, 100, defragCritical, false},
		{math.MaxUint64 / 4, math.MaxUint64, defragPressure, false},
		{math.MaxUint64, math.MaxUint64, defragNormal, false},
	} {
		e.SetDefragDiskSpace(tc.free, tc.total)
		require.Equal(t, tc.level, e.defragPressure.Load())
		require.Equal(t, tc.wake, len(e.defragKick) > 0)
		if tc.wake {
			<-e.defragKick
		}
	}
	normal := defragLimits(defragNormal, 1)
	busy := defragLimits(defragNormal, 100)
	critical := defragLimits(defragCritical, 1)
	require.Greater(t, busy.attempts, normal.attempts)
	require.Greater(t, critical.attempts, busy.attempts)
	require.Less(t, critical.pause, busy.pause)
	require.Less(t, busy.pause, normal.pause)
	require.Greater(t, normal.copyBytes, int64(0))
	require.Less(t, normal.copyBytes, int64(normal.attempts*cold.BlockSize))
}

func TestDefragWorkerLimitsCopiesBetweenPasses(t *testing.T) {
	h := newCrashEnv(t, 5591)
	h.open()
	defer h.eng.Close()

	step := makeIncompressibleJSONString(h.rng, 192<<10)
	var ids []ulid.ULID
	const blocks = 6
	for range blocks {
		for range 6 {
			id := h.newID()
			h.create(id, "", step)
			require.NoError(t, h.eng.FlushRun(id))
			ids = append(ids, id)
		}
		require.NoError(t, h.eng.SealActiveColdBlock())
	}

	before := h.eng.ColdStats()
	require.EqualValues(t, blocks, before.DefragEligibleBlocks)
	var d defragWorker
	d.run(h.eng)
	after := h.eng.ColdStats()
	budget := defragLimits(defragNormal, blocks)
	require.GreaterOrEqual(t, int64(after.DefragCopiedBytes), budget.copyBytes)
	require.Less(t, int64(after.DefragCopiedBytes), budget.copyBytes+cold.BlockSize/2)
	require.Positive(t, d.batch.Remaining())
	d.run(h.eng)
	require.Zero(t, d.batch.Remaining())
	for _, id := range ids {
		h.mustStep(id, step)
	}
}

func TestDefragWorkerBacksOffWhenDeleteNeedsColdRecord(t *testing.T) {
	h := newCrashEnv(t, 5592, WithWALDelay(time.Hour))
	h.open()
	defer func() { _ = h.eng.Close() }()
	id := h.newID()
	step := makeIncompressibleJSONString(h.rng, 300<<10)
	h.create(id, "", step)
	h.makeColdOnly(id)
	require.NoError(t, engDelete(h.ctx, h.eng, id))
	before := h.eng.ColdStats()
	require.NotZero(t, before.DefragEligibleBlocks)
	var d defragWorker
	delay := d.run(h.eng)
	after := h.eng.ColdStats()
	require.Equal(t, before.DefraggedBlocks, after.DefraggedBlocks)
	require.Greater(t, after.DefragAborts, before.DefragAborts)
	require.Greater(t, delay, defragLimits(defragNormal, 1).pause)
	h.crashAndReopen()
	h.mustStep(id, step)
}
