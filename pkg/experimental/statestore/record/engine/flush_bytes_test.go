package engine

import (
	"bytes"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/oklog/ulid/v2"
)

func TestColdFlushBytesByReason(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1700000000, 0))
	rng := sim.NewRand(9848)
	walFS, coldFS := newTieredSimFS(rng)
	eng, err := New(
		WithClock(clk),
		WithArenaBytes(16<<20),
		WithKeyTTL(time.Hour),
		WithFlushAge(time.Second),
		WithHighWaterMark(1e-6),
		WithWALStore(walFS),
		WithWALCheckpointBudget(1),
		WithColdStore(coldFS, cold.WithSyncIO(true)),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	create := func() ulid.ULID {
		t.Helper()
		id := rng.NewULID(uint64(clk.NowMS()))
		if _, err := eng.CreateRecord(t.Context(), testSimpleCreateReq(id, "")); err != nil {
			t.Fatal(err)
		}
		return id
	}
	var want ColdFlushBytes
	check := func() {
		t.Helper()
		if got := eng.ColdFlushBytes(); got != want {
			t.Fatalf("flush bytes = %+v, want %+v", got, want)
		}
	}

	create()
	if _, err := eng.FlushForPressure(); err != nil {
		t.Fatal(err)
	}
	want.Pressure = cold.PageSize
	check()

	create()
	clk.Advance(2 * time.Second)
	if _, err := eng.FlushAgedRuns(); err != nil {
		t.Fatal(err)
	}
	want.Age = cold.PageSize
	check()

	create()
	if err := eng.FlushForRestart(t.Context(), eng.Runtime().DurableLSN()); err != nil {
		t.Fatal(err)
	}
	want.Restart = cold.PageSize
	check()

	create()
	if _, err := eng.FlushForWALBudget(); err != nil {
		t.Fatal(err)
	}
	want.WALBudget = cold.PageSize
	check()

	id := create()
	if _, err := engAppendItem(t.Context(), eng, id, "large", bytes.Repeat([]byte("x"), 512<<10), 0); err != nil {
		t.Fatal(err)
	}
	// the standard block is already open.  the cold file writes cover only
	// the new jumbo block and its manifest.
	before := coldFS.Stats().BytesWritten
	if err := eng.FlushRun(id); err != nil {
		t.Fatal(err)
	}
	want.Other = uint64(coldFS.Stats().BytesWritten - before)
	if want.Other <= 512<<10 {
		t.Fatalf("expected jumbo and manifest pages, got %d bytes", want.Other)
	}
	check()

	if _, err := engAppendItem(t.Context(), eng, id, "small", []byte("x"), 0); err != nil {
		t.Fatal(err)
	}
	if err := eng.FlushRun(id); err != nil {
		t.Fatal(err)
	}
	want.Other += 2 * cold.PageSize
	check()

	if err := eng.SealActiveColdBlock(); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.DefragStep(); err != nil {
		t.Fatal(err)
	}
	if err := engDelete(t.Context(), eng, id); err != nil {
		t.Fatal(err)
	}
	if err := eng.FlushTombstones(); err != nil {
		t.Fatal(err)
	}
	check()
}
