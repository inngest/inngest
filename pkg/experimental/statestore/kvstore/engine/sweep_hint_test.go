package engine

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/stretchr/testify/require"
)

type sweepHookEngine struct {
	Engine
	onScanMeta func()
	fired      atomic.Bool
}

func (e *sweepHookEngine) ScanMeta(cursor []byte, limit int, fn func(kvstore.Key, kvstore.Meta) bool) ([]byte, error) {
	if e.onScanMeta != nil && e.fired.CompareAndSwap(false, true) {
		e.onScanMeta()
	}
	return e.Engine.ScanMeta(cursor, limit, fn)
}

func TestTableSweepHintTTLAndControlOnlyReopen(t *testing.T) {
	ctx := context.Background()

	t.Run("ControlOnlyApplyAndReopenDoesNotSetSweepHint", func(t *testing.T) {
		eng := NewMemEngine()
		clk := newFakeClock(1000)
		log := newFakeLog()
		tbl, err := NewTable(TableOptions{Engine: eng, Log: log, Clock: clk})
		require.NoError(t, err)

		require.False(t, tbl.HasSweepableData())
		// Apply a control-only record (e.g. RecTermBarrier): advances AppliedLSN with 0 keys.
		require.NoError(t, eng.Apply(nil, 5))
		require.Equal(t, uint64(5), eng.AppliedLSN())
		require.False(t, tbl.HasSweepableData())

		// Reopening a Table on that control-only engine must keep HasSweepableData == false!
		tblReopen, err := NewTable(TableOptions{Engine: eng, Log: log, Clock: clk})
		require.NoError(t, err)
		require.False(t, tblReopen.HasSweepableData(), "control-only reopened engine must not trigger sweeps")
	})

	t.Run("NonTTLWriteLeavesHintFalseAndTTLWriteClearsAfterExpiryAndFullSweep", func(t *testing.T) {
		eng := NewMemEngine()
		clk := newFakeClock(1000)
		log := newFakeLog()
		tbl, err := NewTable(TableOptions{Engine: eng, Log: log, Clock: clk})
		require.NoError(t, err)

		// Non-TTL key does not flip HasSweepableData.
		kNoTTL := valueKey(t, 1, "permanent")
		_, err = tbl.Set(ctx, kvstore.SetReq{Key: kNoTTL, Value: []byte("stay")})
		require.NoError(t, err)
		require.NoError(t, tbl.Commit(log.committedLSN()))
		require.False(t, tbl.HasSweepableData(), "non-TTL write must not mark shard sweepable")

		// TTL key flips HasSweepableData to true.
		kTTL := valueKey(t, 1, "ephemeral")
		_, err = tbl.Set(ctx, kvstore.SetReq{Key: kTTL, Value: []byte("temp"), TTL: time.Second})
		require.NoError(t, err)
		require.NoError(t, tbl.Commit(log.committedLSN()))
		require.True(t, tbl.HasSweepableData())

		// Full sweep before expiry sees live TTL key -> hint stays true.
		next, deleted, err := tbl.Sweep(ctx, nil, 64)
		require.NoError(t, err)
		require.Nil(t, next)
		require.Zero(t, deleted)
		require.True(t, tbl.HasSweepableData(), "live TTL key must retain sweep hint")

		// Advance past expiry: sweep deletes the expired key (still saw TTL key during scan).
		clk.advance(2 * time.Second)
		next, deleted, err = tbl.Sweep(ctx, nil, 64)
		require.NoError(t, err)
		require.Nil(t, next)
		require.Equal(t, 1, deleted)
		require.NoError(t, tbl.Commit(log.committedLSN()))
		require.True(t, tbl.HasSweepableData())

		// Subsequent full sweep sees zero TTL keys -> hint clears cleanly to false.
		next, deleted, err = tbl.Sweep(ctx, nil, 64)
		require.NoError(t, err)
		require.Nil(t, next)
		require.Zero(t, deleted)
		require.False(t, tbl.HasSweepableData(), "full sweep with zero TTL keys must clear sweep hint")

		// Reopening on the engine that still has permanent key starts conservative (true),
		// then one full sweep with zero TTL keys clears it to false.
		tblReopen, err := NewTable(TableOptions{Engine: eng, Log: log, Clock: clk})
		require.NoError(t, err)
		require.True(t, tblReopen.HasSweepableData())
		next, deleted, err = tblReopen.Sweep(ctx, nil, 64)
		require.NoError(t, err)
		require.Nil(t, next)
		require.Zero(t, deleted)
		require.False(t, tblReopen.HasSweepableData())
	})

	t.Run("UnappliedOverlayTTLAndTruncateGuardSweepHintClearing", func(t *testing.T) {
		eng := NewMemEngine()
		clk := newFakeClock(1000)
		log := newFakeLog()
		tbl, err := NewTable(TableOptions{Engine: eng, Log: log, Clock: clk})
		require.NoError(t, err)

		// Stage a TTL write into overlay without applying to eng yet.
		kTTL := valueKey(t, 1, "overlay-only")
		payload := AppendMutation(nil, Mutation{
			Op:    OpPut,
			Key:   kTTL,
			Meta:  kvstore.Meta{Version: 1, ExpiresAtMS: 2000, ValueLen: 1},
			Value: []byte("x"),
		})
		require.NoError(t, tbl.AddReplicated(1, payload))
		require.True(t, tbl.HasSweepableData())

		// Full sweep while TTL write is still unapplied in overlay MUST NOT clear hint.
		next, deleted, err := tbl.Sweep(ctx, nil, 64)
		require.NoError(t, err)
		require.Nil(t, next)
		require.Zero(t, deleted)
		require.True(t, tbl.HasSweepableData(), "unapplied overlay TTL write must prevent premature sweep hint clear")

		// Truncate the uncommitted TTL write back to 0 -> lastTTLLSN clamps to 0,
		// so a subsequent full sweep cleanly clears the hint.
		tbl.Truncate(0)
		next, deleted, err = tbl.Sweep(ctx, nil, 64)
		require.NoError(t, err)
		require.Nil(t, next)
		require.Zero(t, deleted)
		require.False(t, tbl.HasSweepableData(), "full sweep after truncating uncommitted TTL write must clear hint")
	})

	t.Run("ConcurrentTTLWriteDuringFullSweepPreventsClear", func(t *testing.T) {
		baseEng := NewMemEngine()
		clk := newFakeClock(1000)
		log := newFakeLog()
		hookEng := &sweepHookEngine{Engine: baseEng}
		tbl, err := NewTable(TableOptions{Engine: hookEng, Log: log, Clock: clk})
		require.NoError(t, err)

		// Seed a permanent key so NewTable/engine is non-empty, then write a TTL key during ScanMeta.
		kPerm := valueKey(t, 1, "perm")
		_, err = tbl.Set(ctx, kvstore.SetReq{Key: kPerm, Value: []byte("p")})
		require.NoError(t, err)
		require.NoError(t, tbl.Commit(log.committedLSN()))

		// Reopen to obtain conservative initial sweep hint on a non-empty engine.
		tbl2, err := NewTable(TableOptions{Engine: hookEng, Log: log, Clock: clk})
		require.NoError(t, err)
		require.True(t, tbl2.HasSweepableData())

		kConc := valueKey(t, 1, "concurrent-ttl")
		hookEng.onScanMeta = func() {
			_, setErr := tbl2.Set(ctx, kvstore.SetReq{Key: kConc, Value: []byte("c"), TTL: time.Minute})
			require.NoError(t, setErr)
		}

		next, deleted, err := tbl2.Sweep(ctx, nil, 64)
		require.NoError(t, err)
		require.Nil(t, next)
		require.Zero(t, deleted)
		require.True(t, tbl2.HasSweepableData(), "concurrent TTL write during full sweep must keep sweep hint set")
	})

	t.Run("CursorJumpDuringPartialFullSweepDoesNotClearHint", func(t *testing.T) {
		clk := newFakeClock(10_000)
		eng := NewMemEngine()
		log := newFakeLog()
		tbl, err := NewTable(TableOptions{Engine: eng, Log: log, Clock: clk})
		require.NoError(t, err)

		// Create 3 keys in sorted order on the same tenant/slot:
		//   "a" (no TTL) < "b" (live TTL) < "c" (no TTL)
		kA := valueKey(t, 1, "a")
		kB := valueKey(t, 1, "b")
		kC := valueKey(t, 1, "c")
		_, err = tbl.Set(ctx, kvstore.SetReq{Key: kA, Value: []byte("va")})
		require.NoError(t, err)
		_, err = tbl.Set(ctx, kvstore.SetReq{Key: kB, Value: []byte("vb"), TTL: time.Minute})
		require.NoError(t, err)
		_, err = tbl.Set(ctx, kvstore.SetReq{Key: kC, Value: []byte("vc")})
		require.NoError(t, err)
		require.NoError(t, tbl.Commit(log.committedLSN()))
		require.True(t, tbl.HasSweepableData())

		// Step 1: start a full sweep at cursor == nil with limit=1 (scans only "a", no TTL).
		next1, scanned1, deleted1, err := tbl.SweepBatch(ctx, nil, 1)
		require.NoError(t, err)
		require.Equal(t, 1, scanned1)
		require.Zero(t, deleted1)
		require.NotNil(t, next1, "precondition: partial sweep must return a non-nil cursor")

		// Obtain a cursor positioned AFTER "b" (pointing at "c") by probing eng.ScanMeta.
		jumpCursor, err := eng.ScanMeta(next1, 1, func(kvstore.Key, kvstore.Meta) bool { return true })
		require.NoError(t, err)
		require.NotNil(t, jumpCursor, "precondition: must have cursor past live TTL key 'b'")

		// Step 2: jump directly to jumpCursor (skipping live TTL key "b") and
		// finish to next == nil. The cursor mismatch must invalidate sweepFullActive
		// so HasSweepableData() stays true!
		next2, scanned2, deleted2, err := tbl.SweepBatch(ctx, jumpCursor, 64)
		require.NoError(t, err)
		require.Equal(t, 1, scanned2)
		require.Zero(t, deleted2)
		require.Nil(t, next2)
		require.True(t, tbl.HasSweepableData(), "cursor jump past a live TTL key must NOT clear HasSweepableData")

		// Step 3: expire "b", run an unbroken full sweep cursor==nil -> next==nil
		// to delete "b", then a second unbroken full sweep confirms 0 TTL keys and clears hint.
		clk.advance(2 * time.Minute)
		next, deleted, err := tbl.Sweep(ctx, nil, 64)
		require.NoError(t, err)
		require.Nil(t, next)
		require.Equal(t, 1, deleted)
		require.NoError(t, tbl.Commit(log.committedLSN()))
		require.True(t, tbl.HasSweepableData())

		next, deleted, err = tbl.Sweep(ctx, nil, 64)
		require.NoError(t, err)
		require.Nil(t, next)
		require.Zero(t, deleted)
		require.False(t, tbl.HasSweepableData(), "unbroken full sweep after TTL expiry must clear HasSweepableData")
	})
}
