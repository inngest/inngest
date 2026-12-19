package shard

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// onLSN must run before any later record gets an LSN.  the queue table adds
// the apply bound of a stage in onLSN.  if a later LSN can commit first,
// apply passes the record before its hook puts it in the overlay.
func TestStageWithLSNHook_NoLaterLSNBeforeOnLSN(t *testing.T) {
	env := newTestRuntimeEnv(t, 46, mapEngineConfig{Mode: VisibilityCommitOverlay}, func(c *RuntimeConfig) {
		c.DisableBackgroundApplier = true
	})
	type staged struct {
		lsn uint64
		err error
	}
	later := make(chan staged, 1)
	var first uint64
	st, err := env.rt.StageWithLSNHook(encodeMapOps(mapOp{Key: "a", Val: "1"}), false, func(lsn uint64) {
		first = lsn
		go func() {
			st, err := env.rt.Stage(encodeMapOps(mapOp{Key: "b", Val: "2"}))
			later <- staged{lsn: st.ID.LSN, err: err}
		}()
		select {
		case got := <-later:
			t.Errorf("a later stage got LSN %d (err %v) before onLSN for LSN %d returned", got.lsn, got.err, lsn)
			later <- got
		case <-time.After(100 * time.Millisecond):
		}
	}, func(RecordID) error { return nil })
	require.NoError(t, err)
	require.Equal(t, st.ID.LSN, first)
	got := <-later
	require.NoError(t, got.err)
	require.Greater(t, got.lsn, first)
}
