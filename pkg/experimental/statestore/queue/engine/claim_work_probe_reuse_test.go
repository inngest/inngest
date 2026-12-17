package engine

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/stretchr/testify/require"
)

type probeReuseEnv struct {
	t    *testing.T
	hub  *ReadyHub
	tbl  *Table
	deps ClaimWorkDeps
	now  int64
	due  []queue.PointerKey
}

// newProbeReuseEnv fills the hub with due pointers and future pointers.  the
// hub overflows, and every due pointer stays in it.
func newProbeReuseEnv(t *testing.T, maxEntries, due, future int) *probeReuseEnv {
	t.Helper()
	clk, hub, tbl, deps := newBoundedSingleflightTestEnv(t, time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC), maxEntries)
	e := &probeReuseEnv{
		t:    t,
		hub:  hub,
		tbl:  tbl,
		deps: deps,
		now:  clk.NowMS(),
	}
	add := func(i int, atMS int64) queue.PointerKey {
		var l4 [16]byte
		l4[0], l4[1] = byte(i), byte(i>>8)+1
		ptr := queue.PointerKey{
			Scope: queue.ScopePath{
				L4: l4,
			},
		}
		_, err := tbl.Enqueue(context.Background(), queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  fmt.Appendf(nil, "item-%d", i),
			AtMS:    atMS,
		})
		require.NoError(t, err)
		return ptr
	}
	for i := range due {
		e.due = append(e.due, add(i, e.now))
	}
	for i := range future {
		add(due+i, e.now+L0ImmediateHorizonMS)
	}
	require.True(t, hub.IsDRAMOverflowed())
	for _, ptr := range e.due {
		require.True(t, e.inHub(ptr))
	}
	return e
}

func (e *probeReuseEnv) inHub(ptr queue.PointerKey) bool {
	e.hub.mu.Lock()
	defer e.hub.mu.Unlock()
	return e.hub.ready[ptr] != nil
}

func (e *probeReuseEnv) entry(ptr queue.PointerKey) (minAtMS int64, count int64, ver uint64) {
	e.t.Helper()
	e.hub.mu.Lock()
	defer e.hub.mu.Unlock()
	en := e.hub.ready[ptr]
	require.NotNil(e.t, en)
	return en.minAtMS, en.count, en.ver
}

// probe runs or reuses one probe and reports whether the table was scanned.
func (e *probeReuseEnv) probe(lookaheadMS int64) (res OverflowProbeResult, scanned bool) {
	e.t.Helper()
	before := e.hub.extProbeExecs.Load()
	out, _, err := runSingleflightExternalProbe(
		context.Background(), e.deps, func() int64 { return e.now }, e.now, lookaheadMS, false, &e.tbl.readyGen,
	)
	require.NoError(e.t, err)
	require.NoError(e.t, out.probeErr)
	return out.res, e.hub.extProbeExecs.Load() != before
}

// primeReuse probes until the hub has a result that the next caller reuses.
func (e *probeReuseEnv) primeReuse() {
	e.t.Helper()
	for range 4 {
		if res, scanned := e.probe(0); !scanned {
			require.Equal(e.t, len(e.due), res.FoundDue)
			require.Zero(e.t, res.Seeded)
			return
		}
	}
	e.t.Fatal("an unchanged hub is scanned again for each caller")
}

func TestExternalProbeReuse_StopsWhenEntryLeavesHub(t *testing.T) {
	e := newProbeReuseEnv(t, 8, 4, 12)
	e.primeReuse()

	ptr := e.due[1]
	_, _, ver := e.entry(ptr)
	require.True(t, e.hub.EvictIfVersion(ptr, ver))

	res, scanned := e.probe(0)
	require.True(t, scanned, "the pointer is due and is not in the hub")
	require.Positive(t, res.Seeded)
	require.True(t, e.inHub(ptr))
	e.primeReuse()
}

func TestExternalProbeReuse_StopsWhenEntryMovesLater(t *testing.T) {
	e := newProbeReuseEnv(t, 8, 4, 12)
	e.primeReuse()

	ptr := e.due[2]
	_, count, ver := e.entry(ptr)
	require.True(t, e.hub.UpdateMinAtIfVersion(ptr, e.now+time.Minute.Milliseconds(), count, ver))

	_, scanned := e.probe(0)
	require.True(t, scanned, "the hub time is later than the time in the table")
	minAt, _, _ := e.entry(ptr)
	require.Equal(t, e.now, minAt)
}

func TestExternalProbeReuse_StopsForLaterCutoff(t *testing.T) {
	e := newProbeReuseEnv(t, 8, 4, 12)
	e.primeReuse()

	_, scanned := e.probe(L0ImmediateHorizonMS - 1)
	require.False(t, scanned, "no item is due before the later cutoff")
	res, scanned := e.probe(L0ImmediateHorizonMS)
	require.True(t, scanned, "more items are due at the later cutoff")
	require.Greater(t, res.FoundDue, len(e.due))
}

// TestExternalProbeReuse_IncompletePassContinues uses more pointers than one
// pass examines.  each pass starts at the cursor of the last pass, so reuse of
// an incomplete result keeps the probe from the pointers after the cursor.
func TestExternalProbeReuse_IncompletePassContinues(t *testing.T) {
	const passKeys = 128 // the pass limit in ProbeOverflowIntoHub for a small hub
	e := newProbeReuseEnv(t, 8, 4, 3*passKeys)

	incomplete := 0
	for range 24 {
		res, scanned := e.probe(0)
		require.True(t, scanned)
		require.False(t, res.Complete)
		if res.FoundDue > 0 && res.Seeded == 0 {
			incomplete++
		}
	}
	require.Positive(t, incomplete, "no incomplete pass found a due pointer that was in the hub")
}
