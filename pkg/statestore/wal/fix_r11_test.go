package wal_test

import (
	"bytes"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/wal"
)

// a truncate below a commit point that is recorded in memory but not yet
// persisted in wal.ckpt is refused.  it writes nothing, so a failing wal.ckpt
// write does not halt the WAL and the commit point stays.  a truncate to the
// recorded commit point is accepted and keeps it.
func TestFixR11TruncateBelowRecordedCommitRefused(t *testing.T) {
	fs := newCkptFaultFS(8711)
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	var hashAt35, hashAt38 uint64
	for i := 1; i <= 40; i++ {
		if _, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: []byte(fmt.Sprintf("r11-%d", i)),
		}); err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
		st, _ := w.ShardState(1)
		switch i {
		case 35:
			hashAt35 = st.PrefixHash
		case 38:
			hashAt38 = st.PrefixHash
		}
	}
	if err := w.PersistCommittedLSN(1, 30); err != nil {
		t.Fatalf("PersistCommittedLSN(30): %v", err)
	}
	w.RecordCommittedLSN(1, 38)
	staleBytes := readWALCkptBytes(t, fs.SimFS)

	// a write of wal.ckpt halts the WAL from here on.
	fs.mu.Lock()
	fs.failOpen = "wal.ckpt.tmp"
	fs.mu.Unlock()
	if err := w.AppendShardTruncate(1, 1, 35, hashAt35); !errors.Is(err, wal.ErrTruncateBelowCommitted) {
		t.Fatalf("AppendShardTruncate(35) err = %v, want ErrTruncateBelowCommitted", err)
	}
	if got := w.CommittedLSN(1); got != 38 {
		t.Fatalf("CommittedLSN(1) after refused truncate(35) = %d, want 38", got)
	}
	if got := w.PersistedCommittedLSN(1); got != 30 {
		t.Fatalf("PersistedCommittedLSN(1) after refused truncate(35) = %d, want 30", got)
	}
	if st, _ := w.ShardState(1); st.DurableLSN != 40 {
		t.Fatalf("DurableLSN after refused truncate(35) = %d, want 40", st.DurableLSN)
	}
	if err := w.Flush(); err != nil {
		t.Fatalf("Flush after refused truncate(35): %v", err)
	}
	if !bytes.Equal(readWALCkptBytes(t, fs.SimFS), staleBytes) {
		t.Fatalf("refused truncate(35) rewrote wal.ckpt")
	}

	if err := w.AppendShardTruncate(1, 1, 38, hashAt38); err != nil {
		t.Fatalf("AppendShardTruncate(38): %v", err)
	}
	if got := w.CommittedLSN(1); got != 38 {
		t.Fatalf("CommittedLSN(1) after truncate(38) = %d, want 38", got)
	}
	fs.mu.Lock()
	fs.failOpen = ""
	fs.mu.Unlock()
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	w2, err := wal.Open(fs.SimFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = w2.Close() }()
	if st, _ := w2.ShardState(1); st.DurableLSN != 38 {
		t.Fatalf("reopened DurableLSN = %d, want 38", st.DurableLSN)
	}
	if got := w2.PersistedCommittedLSN(1); got < 30 || got > 38 {
		t.Fatalf("reopened PersistedCommittedLSN(1) = %d, want 30..38", got)
	}
}
