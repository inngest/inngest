package engine

import (
	"bytes"
	"context"
	"errors"
	"runtime"
	"runtime/debug"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
)

// nopLog is a Log that commits every record at once and does not allocate.
type nopLog struct {
	next uint64
}

func (l *nopLog) Stage([]byte) (Staged, error) {
	l.next++
	return Staged{LSN: l.next}, nil
}

func (l *nopLog) Finish(context.Context, Staged) error {
	return nil
}

func (l *nopLog) WaitCommitted(context.Context, uint64) error {
	return nil
}

// TestAllocBudgets is the allocation budget of the hot operations on the
// memory engine with a log that does not allocate.
//
// the Table itself allocates nothing for Get, Set and Extend.  the key is a
// value and is the map key, the payload is written into a pooled buffer
// that is also the overlay's copy of the value, and the overlay record is
// pooled.  the one allocation of a Set that is also applied is in the
// memory engine, which keeps its own copy of every value.
func TestAllocBudgets(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector makes sync.Pool drop items")
	}
	if lockrank.Enabled {
		t.Skip("the lockrank build tag makes a lock allocate")
	}
	// the pools give their items to the garbage collector, and they have
	// one set of items for each P.  AllocsPerRun runs with one P.
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))

	clk := newFakeClock(1_700_000_000_000)
	eng := NewMemEngine()
	log := &nopLog{}
	tbl, err := NewTable(TableOptions{
		Engine: eng,
		Log:    log,
		Clock:  clk,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	ctx := context.Background()
	k := valueKey(t, 1, "state")
	lk := listKey(t, 1, "inbox")
	val := make([]byte, 2048)
	dst := make([]byte, 0, 4096)
	var version uint64

	set := func(expected *uint64) {
		meta, err := tbl.Set(ctx, kvstore.SetReq{
			Key:      k,
			Value:    val,
			Expected: expected,
			TTL:      time.Hour,
		})
		if err != nil {
			t.Fatalf("Set: %v", err)
		}
		version = meta.Version
	}
	extend := func() {
		// the clock moves, so each call has a later expiry and stages a
		// record.
		clk.advance(time.Millisecond)
		if err := tbl.Extend(ctx, k, clk.NowMS()+time.Hour.Milliseconds()); err != nil {
			t.Fatalf("Extend: %v", err)
		}
	}
	get := func() {
		meta, out, err := tbl.Get(ctx, k, dst[:0])
		if err != nil || len(out) != len(val) || meta.Version != version {
			t.Fatalf("Get returned version %d, %d bytes, %v", meta.Version, len(out), err)
		}
	}
	pushOverwrite := func() {
		ok, err := tbl.Push(ctx, kvstore.PushReq{
			Key:       lk,
			Item:      kvstore.Item{ID: "i1", Value: val},
			Overwrite: true,
			TTL:       time.Hour,
		})
		if err != nil || !ok {
			t.Fatalf("Push returned ok=%v err=%v", ok, err)
		}
	}
	stat := func() {
		st, err := tbl.Stat(ctx, lk)
		if err != nil || st.Count != 1 {
			t.Fatalf("Stat returned %+v, %v", st, err)
		}
	}
	commit := func() {
		if err := tbl.Commit(log.next); err != nil {
			t.Fatalf("Commit: %v", err)
		}
	}

	// the first writes take records and buffers from the heap.  Commit
	// puts them in the pools, and the measured calls take them from there.
	const runs = 200
	for range 2 * runs {
		set(nil)
		extend()
		pushOverwrite()
	}
	commit()

	cases := []struct {
		name string
		want float64
		fn   func()
	}{
		{
			name: "Get from the engine",
			fn:   get,
		},
		{
			name: "Stat from the engine",
			fn:   stat,
		},
		{
			name: "Extend",
			fn:   extend,
		},
		{
			name: "Extend and Commit",
			fn: func() {
				extend()
				commit()
			},
		},
		{
			name: "Set",
			fn: func() {
				set(nil)
			},
		},
		{
			name: "Set with an expected version",
			fn: func() {
				set(&version)
			},
		},
		{
			name: "Push overwrite",
			fn:   pushOverwrite,
		},
		{
			name: "Stat from the overlay",
			fn:   stat,
		},
		{
			name: "Get from the overlay",
			fn:   get,
		},
		{
			// the memory engine copies the value in Apply.
			name: "Set and Commit",
			want: 1,
			fn: func() {
				set(&version)
				commit()
			},
		},
	}
	for _, c := range cases {
		if c.name == "Get from the overlay" {
			set(nil)
			if tbl.OverlayBytes() == 0 {
				t.Fatalf("the overlay is empty")
			}
		}
		if c.name == "Stat from the overlay" {
			pushOverwrite()
			if tbl.OverlayBytes() == 0 {
				t.Fatalf("the overlay is empty")
			}
		}
		if got := testing.AllocsPerRun(runs, c.fn); got != c.want {
			t.Errorf("%s: %v allocations for each call, want %v", c.name, got, c.want)
		}
		commit()
		if tbl.OverlayBytes() != 0 {
			t.Fatalf("%s: %d overlay bytes after Commit", c.name, tbl.OverlayBytes())
		}
	}
}

func TestGetViewZeroCopy(t *testing.T) {
	clk := newFakeClock(1_700_000_000_000)
	eng := NewMemEngine()
	log := &nopLog{}
	tbl, err := NewTable(TableOptions{
		Engine: eng,
		Log:    log,
		Clock:  clk,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	ctx := context.Background()
	k := valueKey(t, 1, "view-key")
	want := bytes.Repeat([]byte("abcd1234"), 1024)

	if err := tbl.GetView(ctx, k, func(kvstore.Meta, []byte) error {
		t.Fatal("callback must not run on missing key")
		return nil
	}); !errors.Is(err, kvstore.ErrNotFound) {
		t.Fatalf("missing key GetView = %v, want ErrNotFound", err)
	}

	meta, err := tbl.Set(ctx, kvstore.SetReq{Key: k, Value: want, TTL: time.Hour})
	if err != nil {
		t.Fatalf("Set: %v", err)
	}

	// Overlay hit.
	if err := tbl.GetView(ctx, k, func(m kvstore.Meta, val []byte) error {
		if m.Version != meta.Version || m.ValueLen != uint32(len(want)) {
			t.Fatalf("overlay meta = %+v, want version=%d len=%d", m, meta.Version, len(want))
		}
		if !bytes.Equal(val, want) {
			t.Fatalf("overlay value mismatch")
		}
		return nil
	}); err != nil {
		t.Fatalf("overlay GetView: %v", err)
	}

	// Engine hit after Commit.
	if err := tbl.Commit(log.next); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := tbl.GetView(ctx, k, func(m kvstore.Meta, val []byte) error {
		if m.Version != meta.Version || m.ValueLen != uint32(len(want)) {
			t.Fatalf("engine meta = %+v, want version=%d len=%d", m, meta.Version, len(want))
		}
		if !bytes.Equal(val, want) {
			t.Fatalf("engine value mismatch")
		}
		return nil
	}); err != nil {
		t.Fatalf("engine GetView: %v", err)
	}

	if !raceEnabled && !lockrank.Enabled {
		defer debug.SetGCPercent(debug.SetGCPercent(-1))
		defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
		got := testing.AllocsPerRun(100, func() {
			if err := tbl.GetView(ctx, k, func(m kvstore.Meta, val []byte) error {
				if len(val) != len(want) || m.Version != meta.Version {
					t.Fatalf("unexpected view result")
				}
				return nil
			}); err != nil {
				t.Fatalf("GetView: %v", err)
			}
		})
		if got != 0 {
			t.Fatalf("GetView allocated %v times per run, want 0", got)
		}
	}
}
