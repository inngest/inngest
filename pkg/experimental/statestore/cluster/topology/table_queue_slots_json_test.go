package topology

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTableQueueSlotsJSONOmittedWhenEmpty(t *testing.T) {
	nodes := []NodeRow{
		{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1", Voter: true},
		{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2", Voter: true},
		{ID: "n3", Addr: "n3:9000", AZ: "az-c", BootID: "b3", Voter: true},
	}

	noQueue, err := NewTable().Apply(Command{
		Type:          CmdInit,
		Nodes:         nodes,
		RF:            2,
		NumRunShards:  2,
		NumIdemShards: 1,
		NumKVShards:   1,
	})
	require.NoError(t, err)
	b, err := noQueue.MarshalBinary()
	require.NoError(t, err)
	require.NotContains(t, string(b), `"queue_slots"`)

	// a table with an explicit empty queue slot list decodes to the same table
	// and encodes to the same bytes.
	withEmpty := strings.Replace(string(b), `"epochs":`, `"queue_slots":[],"epochs":`, 1)
	require.NotEqual(t, string(b), withEmpty)
	for _, raw := range []string{string(b), withEmpty} {
		got, err := DecodeTable([]byte(raw))
		require.NoError(t, err)
		require.NoError(t, got.ValidateInvariants())
		again, err := got.MarshalBinary()
		require.NoError(t, err)
		require.Equal(t, string(b), string(again))
	}

	withQueue, err := NewTable().Apply(Command{
		Type:           CmdInit,
		Nodes:          nodes,
		RF:             2,
		NumRunShards:   2,
		NumIdemShards:  1,
		NumKVShards:    1,
		NumQueueShards: 2,
	})
	require.NoError(t, err)
	b, err = withQueue.MarshalBinary()
	require.NoError(t, err)
	require.Contains(t, string(b), `"queue_slots":[[`)
	got, err := DecodeTable(b)
	require.NoError(t, err)
	require.NoError(t, got.ValidateInvariants())
	require.Equal(t, withQueue.QueueSlots, got.QueueSlots)

	// a table with queue shards and no queue slots is rejected.
	noSlots := strings.Replace(string(b), `"queue_slots":`, `"queue_slots_unused":`, 1)
	got, err = DecodeTable([]byte(noSlots))
	if err == nil {
		require.Error(t, got.ValidateInvariants())
	}
}
