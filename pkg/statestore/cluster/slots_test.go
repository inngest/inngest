package cluster

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/cespare/xxhash/v2"
	"github.com/stretchr/testify/require"
)

func slotTestNodes(n int) []NodeRow {
	nodes := make([]NodeRow, 0, n)
	for i := range n {
		nodes = append(nodes, NodeRow{
			ID:     fmt.Sprintf("n%d", i+1),
			Addr:   fmt.Sprintf("10.0.0.%d:7000", i+1),
			AZ:     fmt.Sprintf("az-%d", i%3),
			BootID: fmt.Sprintf("boot-%d", i+1),
		})
	}
	return nodes
}

func slotTestTable(t *testing.T, runShards, idemShards int) *Table {
	t.Helper()
	tbl, err := NewTable().Apply(Command{
		Type:          CmdInit,
		Nodes:         slotTestNodes(6),
		RF:            2,
		NumRunShards:  runShards,
		NumIdemShards: idemShards,
	})
	require.NoError(t, err)
	require.NoError(t, tbl.ValidateInvariants())
	return tbl
}

func TestSlotTableEvenAndDeterministic(t *testing.T) {
	for _, n := range []int{1, 2, 3, 4, 5, 7, 16, 100, 256, 1000, SlotCount} {
		t.Run(fmt.Sprintf("shards=%d", n), func(t *testing.T) {
			ids := make([]uint32, 0, n)
			for i := range n {
				ids = append(ids, uint32(1000+i*3))
			}
			st := NewEvenSlotTable(ids)
			require.Len(t, st.shards, SlotCount)

			counts := map[uint32]int{}
			for slot := range SlotCount {
				id, ok := st.Route(uint16(slot))
				require.True(t, ok)
				counts[id]++
				if slot > 0 {
					require.GreaterOrEqual(t, id, st.shards[slot-1], "each shard owns one range of adjacent slots")
				}
			}
			require.Len(t, counts, n, "every shard owns at least one slot")
			minCount, maxCount := SlotCount, 0
			for _, id := range ids {
				minCount = min(minCount, counts[id])
				maxCount = max(maxCount, counts[id])
			}
			require.LessOrEqual(t, maxCount-minCount, 1)

			reversed := slices.Clone(ids)
			slices.Reverse(reversed)
			input := slices.Clone(reversed)
			require.Equal(t, st, NewEvenSlotTable(input), "the input order must not change the result")
			require.Equal(t, reversed, input, "NewEvenSlotTable must not sort the caller's slice")
		})
	}

	empty := NewEvenSlotTable(nil)
	require.Empty(t, empty.shards)
	_, ok := empty.Route(0)
	require.False(t, ok)
}

func TestSlotOfMatchesIdemSlot(t *testing.T) {
	// 32 bytes is the xxhash block size.  the keys on each side of it use
	// different code paths in the streaming digest.
	for _, tc := range []struct {
		account string
		key     string
	}{
		{"", ""},
		{"acct-123", "idem-key-456"},
		{"acct", strings.Repeat("k", 26)},
		{"acct", strings.Repeat("k", 27)},
		{strings.Repeat("a", 40), strings.Repeat("k", 300)},
	} {
		want := uint16(xxhash.Sum64String(tc.account+"\x00"+tc.key) & (SlotCount - 1))
		require.Equal(t, want, IdemSlot(tc.account, tc.key))
		require.Equal(t, want, SlotOf([]byte(tc.account+"\x00"+tc.key)))
		require.Less(t, int(want), SlotCount)
	}

	longKey := strings.Repeat("k", 300)
	allocs := testing.AllocsPerRun(100, func() {
		_ = IdemSlot("acct-123", longKey)
	})
	require.Equal(t, 0.0, allocs)
}

func TestRouteIdemSpreadsKeysOverInitShards(t *testing.T) {
	tbl := slotTestTable(t, 2, 8)
	counts := map[uint32]int{}
	const samples = 80_000
	for i := range samples {
		row, ok := tbl.RouteIdem("acct", fmt.Sprintf("key-%d", i))
		require.True(t, ok)
		require.Equal(t, ShardKindIdem, row.Kind)
		counts[row.ShardID]++
	}
	require.Len(t, counts, 8)
	for id, c := range counts {
		require.InDelta(t, samples/8, c, samples/8*0.1, "shard %d", id)
	}
}

func TestRouteIdemStableAcrossAddShards(t *testing.T) {
	tbl := slotTestTable(t, 2, 4)
	initShards := slices.Clone(tbl.IdemShardIDs)

	const samples = 20_000
	before := make([]uint32, samples)
	for i := range samples {
		row, ok := tbl.RouteIdem(fmt.Sprintf("acct-%d", i%17), fmt.Sprintf("key-%d", i))
		require.True(t, ok)
		before[i] = row.ShardID
	}

	grown, err := tbl.Apply(Command{
		Type:      CmdAddShards,
		Count:     3,
		ShardKind: ShardKindIdem,
	})
	require.NoError(t, err)
	require.NoError(t, grown.ValidateInvariants())
	require.Len(t, grown.IdemShardIDs, 7)
	require.Equal(t, tbl.IdemSlots, grown.IdemSlots)

	// the decoded table is the one that clients and nodes route with.
	raw, err := grown.MarshalBinary()
	require.NoError(t, err)
	decoded, err := DecodeTable(raw)
	require.NoError(t, err)
	require.NoError(t, decoded.ValidateInvariants())
	require.Equal(t, grown.IdemSlots, decoded.IdemSlots)

	for _, routed := range []*Table{grown, decoded} {
		for i := range samples {
			row, ok := routed.RouteIdem(fmt.Sprintf("acct-%d", i%17), fmt.Sprintf("key-%d", i))
			require.True(t, ok)
			require.Equal(t, before[i], row.ShardID, "key %d moved", i)
		}
		for slot := range SlotCount {
			id, ok := routed.IdemSlots.Route(uint16(slot))
			require.True(t, ok)
			require.Contains(t, initShards, id, "a shard from CmdAddShards must own no slot")
		}
	}

	// a run shard does not change the idem slots.
	withRun, err := grown.Apply(Command{
		Type:      CmdAddShards,
		Count:     2,
		ShardKind: ShardKindRun,
	})
	require.NoError(t, err)
	require.NoError(t, withRun.ValidateInvariants())
	require.Equal(t, tbl.IdemSlots, withRun.IdemSlots)
}

func TestInitWithoutIdemShardsHasNoSlots(t *testing.T) {
	tbl := slotTestTable(t, 2, 0)
	require.Empty(t, tbl.IdemSlots.shards)
	_, ok := tbl.RouteIdem("acct", "key")
	require.False(t, ok)

	raw, err := tbl.MarshalBinary()
	require.NoError(t, err)
	decoded, err := DecodeTable(raw)
	require.NoError(t, err)
	require.NoError(t, decoded.ValidateInvariants())
	require.Empty(t, decoded.IdemSlots.shards)
}

func TestCloneDoesNotShareSlots(t *testing.T) {
	tbl := slotTestTable(t, 2, 4)
	clone := tbl.Clone()
	require.Equal(t, tbl.IdemSlots, clone.IdemSlots)
	clone.IdemSlots.shards[0] = 999_999
	require.NotEqual(t, tbl.IdemSlots.shards[0], clone.IdemSlots.shards[0])
	require.NoError(t, tbl.ValidateInvariants())
}

func TestValidateInvariantsRejectsBadSlots(t *testing.T) {
	base := slotTestTable(t, 2, 4)

	t.Run("slot points at a missing shard", func(t *testing.T) {
		tbl := base.Clone()
		tbl.IdemSlots.shards[17] = 999_999
		require.ErrorContains(t, tbl.ValidateInvariants(), "idem slot 17 points at shard 999999")
	})

	t.Run("slot points at a run shard", func(t *testing.T) {
		tbl := base.Clone()
		tbl.IdemSlots.shards[SlotCount-1] = tbl.RunShardIDs[0]
		require.ErrorContains(t, tbl.ValidateInvariants(), fmt.Sprintf("idem slot %d points at shard %d", SlotCount-1, tbl.RunShardIDs[0]))
	})

	t.Run("idem shards without slots", func(t *testing.T) {
		tbl := base.Clone()
		tbl.IdemSlots = SlotTable{}
		require.ErrorContains(t, tbl.ValidateInvariants(), "idem slot table has 0 slots")
	})

	t.Run("short slot table", func(t *testing.T) {
		tbl := base.Clone()
		tbl.IdemSlots.shards = tbl.IdemSlots.shards[:SlotCount-1]
		require.ErrorContains(t, tbl.ValidateInvariants(), "idem slot table has 4095 slots")
	})

	t.Run("slots without idem shards", func(t *testing.T) {
		tbl := slotTestTable(t, 2, 0)
		tbl.IdemSlots = NewEvenSlotTable(tbl.RunShardIDs)
		require.ErrorContains(t, tbl.ValidateInvariants(), "there are no idem shards")
	})
}

func TestSlotTableJSON(t *testing.T) {
	st := NewEvenSlotTable([]uint32{7, 8, 9, 10})
	raw, err := json.Marshal(st)
	require.NoError(t, err)
	require.JSONEq(t, `[[7,1024],[8,1024],[9,1024],[10,1024]]`, string(raw))

	var decoded SlotTable
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.Equal(t, st, decoded)

	raw, err = json.Marshal(SlotTable{})
	require.NoError(t, err)
	require.Equal(t, `[]`, string(raw))
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.Empty(t, decoded.shards)

	// slots that alternate between two shards are the largest encoding.
	worst := SlotTable{shards: make([]uint32, SlotCount)}
	for slot := range worst.shards {
		worst.shards[slot] = uint32(4_000_000_000 + slot%2)
	}
	raw, err = json.Marshal(worst)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.Equal(t, worst, decoded)
	t.Logf("slot table with %d ranges and 10 digit shard IDs: %d bytes", SlotCount, len(raw))

	require.Error(t, json.Unmarshal([]byte(`[[7,1024]]`), &decoded), "a slot count that is not 0 or SlotCount")
	require.Error(t, json.Unmarshal([]byte(`[[7,4096],[8,1]]`), &decoded))
	require.Error(t, json.Unmarshal([]byte(`[[7,4294967295],[8,4294967295]]`), &decoded))
	require.Error(t, json.Unmarshal([]byte(`{"7":4096}`), &decoded))
}

func TestTableEncodedSizeWithSlots(t *testing.T) {
	// MaxSmallFrameBytes in the tcp package is 256 KiB.  a table reply that
	// is larger does not fit in one control frame.
	const controlFrameBytes = 256 << 10

	for _, tc := range []struct {
		run  int
		idem int
	}{
		{16, 0},
		{16, 4},
		{16, 64},
		{16, 256},
	} {
		tbl := slotTestTable(t, tc.run, tc.idem)
		raw, err := tbl.MarshalBinary()
		require.NoError(t, err)
		slots, err := json.Marshal(tbl.IdemSlots)
		require.NoError(t, err)
		t.Logf("run=%d idem=%d nodes=6 rf=2: table %d bytes, of which idem_slots %d bytes", tc.run, tc.idem, len(raw), len(slots))
		require.Less(t, len(raw), controlFrameBytes)
	}
}
