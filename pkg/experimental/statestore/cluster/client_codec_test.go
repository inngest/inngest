package cluster

import (
	"errors"
	"fmt"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// TestWireErrorWALHaltedRoundTrip checks that a halted WAL reaches the client
// as fatal storage.  a generic code makes the client treat the node as healthy
// and retry writes that can never become durable on it.
func TestWireErrorWALHaltedRoundTrip(t *testing.T) {
	in := fmt.Errorf("kv put on shard 3: %w", wal.ErrWALHalted)
	we := EncodeWireError(in)
	require.Equal(t, WireErrWALHalted, we.Code)

	out := DecodeWireError(we)
	require.ErrorIs(t, out, wal.ErrWALHalted)
	require.Equal(t, in.Error(), out.Error())
	require.Equal(t, shard.ClassFatalStorage, shard.Classify(out))
	require.False(t, errors.Is(out, ErrNotPrimary))
}
