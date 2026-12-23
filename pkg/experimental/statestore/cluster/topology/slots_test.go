package topology

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	randv2 "math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/cespare/xxhash/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/oklog/ulid/v2"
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

type failingReader struct {
	err error
}

func (f failingReader) Read([]byte) (int, error) {
	return 0, f.err
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func TestRunSlotAndNewColocatedRunID(t *testing.T) {
	t.Run("exhaustive_all_4096_slots_and_bit_preservation", func(t *testing.T) {
		const ts uint64 = 1_765_432_109_876
		salts := []uint64{0, 0x0123456789abcdef, 0xfedcba9876543210, math.MaxUint64}

		for _, salt := range salts {
			var seed [32]byte
			binary.LittleEndian.PutUint64(seed[0:8], salt)
			binary.LittleEndian.PutUint64(seed[8:16], ts)
			rng := randv2.NewChaCha8(seed)
			rngMirror := randv2.NewChaCha8(seed)

			for slot := range uint16(SlotCount) {
				var rawEnt [10]byte
				_, _ = rngMirror.Read(rawEnt[:])

				id, err := NewColocatedRunID(ts, slot, salt, rng)
				require.NoError(t, err)
				require.Equal(t, ts, id.Time(), "salt=%#x slot=%d: timestamp must be preserved", salt, slot)
				require.Equal(t, slot, RunSlot(id, salt), "salt=%#x slot=%d: RunSlot must match target slot", salt, slot)

				// High 68 bits of entropy (id[6:14] + top 4 bits of id[14]) must be untouched.
				require.Equal(t, rawEnt[0:8], id[6:14], "salt=%#x slot=%d: id[6:14] must match raw entropy", salt, slot)
				require.Equal(t, rawEnt[8]&0xF0, id[14]&0xF0, "salt=%#x slot=%d: high 4 bits of id[14] must match raw entropy", salt, slot)

				// Verify exact mask formula independently.
				var buf [23]byte
				binary.LittleEndian.PutUint64(buf[0:8], salt)
				copy(buf[8:22], id[0:14])
				buf[22] = id[14] & 0xF0
				wantMask := uint16(xxhash.Sum64(buf[:]) & (SlotCount - 1))
				low12 := uint16(id[14]&0x0F)<<8 | uint16(id[15])
				require.Equal(t, slot, (low12^wantMask)&(SlotCount-1))
			}
		}
	})

	t.Run("colocation_with_IdemSlot", func(t *testing.T) {
		const salt uint64 = 0x9e3779b97f4a7c15
		const ts uint64 = 1_700_000_123_456
		rng := randv2.NewChaCha8([32]byte{1, 2, 3, 4})

		for i := range 2000 {
			acct := fmt.Sprintf("acct-%d", i%37)
			key := fmt.Sprintf("idem-key-%d-%s", i, strings.Repeat("x", i%40))
			idemSlot := IdemSlot(acct, key)

			runID, err := NewColocatedRunID(ts+uint64(i), idemSlot, salt, rng)
			require.NoError(t, err)
			require.Equal(t, idemSlot, RunSlot(runID, salt))
			require.Equal(t, ts+uint64(i), runID.Time())
		}
	})

	t.Run("timestamp_monotonicity_regardless_of_target_slot", func(t *testing.T) {
		const salt uint64 = 0xcafebabedeadbeef
		rng := randv2.NewChaCha8([32]byte{7, 8, 9})

		pairs := [][2]uint64{
			{0, 1},
			{1, 2},
			{1_700_000_000_000, 1_700_000_000_001},
			{1_700_000_000_000, 1_800_000_000_000},
			{maxULIDTime - 1, maxULIDTime},
		}
		targetSlots := []uint16{0, 1, 17, 2048, SlotCount - 2, SlotCount - 1}

		for _, pair := range pairs {
			ts1, ts2 := pair[0], pair[1]
			for _, s1 := range targetSlots {
				for _, s2 := range targetSlots {
					id1, err := NewColocatedRunID(ts1, s1, salt, rng)
					require.NoError(t, err)
					id2, err := NewColocatedRunID(ts2, s2, salt, rng)
					require.NoError(t, err)
					require.Equal(t, -1, bytes.Compare(id1[:], id2[:]),
						"ts1=%d (slot=%d) must sort strictly before ts2=%d (slot=%d)", ts1, s1, ts2, s2)
					require.Equal(t, s1, RunSlot(id1, salt))
					require.Equal(t, s2, RunSlot(id2, salt))
				}
			}
		}
	})

	t.Run("monotonic_external_ULIDs_uniform_distribution", func(t *testing.T) {
		const (
			samples = 100_000
			ts      = uint64(1_750_000_000_000)
			salt    = uint64(0x243f6a8885a308d3)
		)

		checkUniform := func(t *testing.T, name string, makeID func(i uint64) ulid.ULID) {
			t.Helper()
			var buckets [SlotCount]int
			for i := range uint64(samples) {
				slot := RunSlot(makeID(i), salt)
				require.Less(t, int(slot), SlotCount)
				buckets[slot]++
			}

			expected := float64(samples) / float64(SlotCount)
			var chiSq float64
			minCount, maxCount := samples, 0
			for _, c := range buckets {
				minCount = min(minCount, c)
				maxCount = max(maxCount, c)
				diff := float64(c) - expected
				chiSq += (diff * diff) / expected
			}
			t.Logf("%s: samples=%d expected=%.2f min=%d max=%d chi2=%.2f (df=%d)",
				name, samples, expected, minCount, maxCount, chiSq, SlotCount-1)

			// Every bucket must be hit and chi-squared (df=4095, mean=4095, sd≈90.5)
			// must be well within normal uniform bounds (< 4600 is >5.5σ).
			require.Greater(t, minCount, 0, "%s: every slot must receive samples", name)
			require.Less(t, chiSq, 4600.0, "%s: chi-squared too high for uniform distribution", name)
			require.Less(t, maxCount, int(expected*3), "%s: max bucket count excessively skewed", name)
		}

		// Pattern A: standard LSB-incrementing monotonic ULIDs in the same millisecond
		// (e.g., ulid.Monotonic incrementing from a random 80-bit base).
		var baseLSB ulid.ULID
		require.NoError(t, baseLSB.SetTime(ts))
		copy(baseLSB[6:16], []byte{0x12, 0x34, 0x56, 0x78, 0x9a, 0xbc, 0xde, 0xf0, 0x35, 0x79})
		checkUniform(t, "lsb_monotonic_same_ms", func(i uint64) ulid.ULID {
			id := baseLSB
			low := binary.BigEndian.Uint64(id[8:16]) + i
			binary.BigEndian.PutUint64(id[8:16], low)
			return id
		})

		// Pattern B: sequential counter in upper entropy bytes with constant low12=0,
		// directly exercising xxhash64 salt mixing on every ID.
		checkUniform(t, "upper_seq_constant_low12_same_ms", func(i uint64) ulid.ULID {
			var id ulid.ULID
			_ = id.SetTime(ts)
			binary.BigEndian.PutUint64(id[6:14], i)
			return id
		})
	})

	t.Run("salt_independence_and_adversarial_uninvertibility", func(t *testing.T) {
		const (
			samples    = 100_000
			ts         = uint64(1_750_000_000_000)
			salt1      = uint64(0x1111222233334444)
			salt2      = uint64(0x5555666677778888)
			targetSlot = uint16(1337)
		)

		// 1. Same external monotonic ULIDs under two different salts must map
		// independently (match rate ~1/4096, XOR deltas spread across all 4096).
		var matches int
		var xorDeltaCounts [SlotCount]int
		for i := range uint64(samples) {
			var id ulid.ULID
			_ = id.SetTime(ts)
			binary.BigEndian.PutUint64(id[6:14], i)
			binary.BigEndian.PutUint16(id[14:16], uint16(i))

			s1 := RunSlot(id, salt1)
			s2 := RunSlot(id, salt2)
			if s1 == s2 {
				matches++
			}
			xorDeltaCounts[s1^s2]++
		}
		// Expected matches = 100000 / 4096 ≈ 24.4. Allow generous 5x headroom to avoid any flake.
		require.Less(t, matches, 150, "distinct salts must not produce correlated slot assignments")
		var deltaMin int = samples
		for _, c := range xorDeltaCounts {
			deltaMin = min(deltaMin, c)
		}
		require.Greater(t, deltaMin, 0, "salt1^salt2 slot deltas must cover all 4096 values")

		// 2. Adversarial targeting test: an attacker generating 100,000 ULIDs steered
		// to a single hot slot under salt1 lands uniformly across all 4096 slots on a
		// cluster using unknown salt2.
		rng := randv2.NewChaCha8([32]byte{42, 43, 44})
		var victimBuckets [SlotCount]int
		for range samples {
			id, err := NewColocatedRunID(ts, targetSlot, salt1, rng)
			require.NoError(t, err)
			require.Equal(t, targetSlot, RunSlot(id, salt1))
			victimBuckets[RunSlot(id, salt2)]++
		}
		expected := float64(samples) / float64(SlotCount)
		var chiSq float64
		victimMin := samples
		for _, c := range victimBuckets {
			victimMin = min(victimMin, c)
			diff := float64(c) - expected
			chiSq += (diff * diff) / expected
		}
		require.Greater(t, victimMin, 0, "wrong-salt targeted ULIDs must hit every slot")
		require.Less(t, chiSq, 4600.0, "wrong-salt targeted ULIDs must remain uniform (chi2=%.2f)", chiSq)
	})

	t.Run("validation_errors_and_edge_cases", func(t *testing.T) {
		const salt uint64 = 0xabcdef0123456789
		rng := randv2.NewChaCha8([32]byte{9, 8, 7})

		for _, badSlot := range []uint16{SlotCount, SlotCount + 1, math.MaxUint16} {
			_, err := NewColocatedRunID(1_700_000_000_000, badSlot, salt, rng)
			require.ErrorIs(t, err, statestore.ErrInvalidArg)
		}

		for _, badTS := range []uint64{maxULIDTime + 1, 1 << 48, math.MaxUint64} {
			_, err := NewColocatedRunID(badTS, 0, salt, rng)
			require.ErrorIs(t, err, statestore.ErrInvalidArg)
		}

		// Boundary timestamps 0 and maxULIDTime must succeed.
		for _, edgeTS := range []uint64{0, maxULIDTime} {
			id, err := NewColocatedRunID(edgeTS, SlotCount-1, salt, rng)
			require.NoError(t, err)
			require.Equal(t, edgeTS, id.Time())
			require.Equal(t, uint16(SlotCount-1), RunSlot(id, salt))
		}

		// Nil rng and crypto/rand.Reader both succeed.
		idNil, err := NewColocatedRunID(1_700_000_000_000, 42, salt, nil)
		require.NoError(t, err)
		require.Equal(t, uint16(42), RunSlot(idNil, salt))

		idCrypto, err := NewColocatedRunID(1_700_000_000_000, 42, salt, rand.Reader)
		require.NoError(t, err)
		require.Equal(t, uint16(42), RunSlot(idCrypto, salt))
		require.NotEqual(t, idNil, idCrypto)

		// Short read and reader errors propagate.
		_, err = NewColocatedRunID(1_700_000_000_000, 7, salt, bytes.NewReader([]byte{1, 2, 3}))
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)

		boom := errors.New("entropy unavailable")
		_, err = NewColocatedRunID(1_700_000_000_000, 7, salt, failingReader{err: boom})
		require.ErrorIs(t, err, boom)
	})

	t.Run("zero_allocations", func(t *testing.T) {
		const salt uint64 = 0x517cc1b727220a95
		rng := randv2.NewChaCha8([32]byte{11, 22, 33})
		sampleID, err := NewColocatedRunID(1_700_000_000_000, 1234, salt, rng)
		require.NoError(t, err)

		runSlotAllocs := testing.AllocsPerRun(100, func() {
			_ = RunSlot(sampleID, salt)
		})
		require.Equal(t, 0.0, runSlotAllocs, "RunSlot must perform zero heap allocations")

		newIDChaChaAllocs := testing.AllocsPerRun(100, func() {
			_, _ = NewColocatedRunID(1_700_000_000_000, 1234, salt, rng)
		})
		require.Equal(t, 0.0, newIDChaChaAllocs, "NewColocatedRunID with *rand.ChaCha8 must perform zero heap allocations")

		newIDNilAllocs := testing.AllocsPerRun(100, func() {
			_, _ = NewColocatedRunID(1_700_000_000_000, 1234, salt, nil)
		})
		require.Equal(t, 0.0, newIDNilAllocs, "NewColocatedRunID with nil rng must perform zero heap allocations")
	})
}

func TestTableRunSlotSaltCloneAndCodec(t *testing.T) {
	t.Run("init_clone_and_codec_roundtrip", func(t *testing.T) {
		const wantSalt uint64 = 0x8a5cd789635d2dff
		cmd := Command{
			Type:          CmdInit,
			Nodes:         slotTestNodes(6),
			RF:            2,
			NumRunShards:  4,
			NumIdemShards: 2,
			RunSlotSalt:   wantSalt,
		}

		// Command JSON roundtrip preserves RunSlotSalt.
		cmdRaw, err := EncodeCommand(cmd)
		require.NoError(t, err)
		require.Contains(t, string(cmdRaw), `"run_slot_salt"`)
		cmdDec, err := DecodeCommand(cmdRaw)
		require.NoError(t, err)
		require.Equal(t, wantSalt, cmdDec.RunSlotSalt)

		tbl, err := NewTable().Apply(cmdDec)
		require.NoError(t, err)
		require.NoError(t, tbl.ValidateInvariants())
		require.Equal(t, wantSalt, tbl.RunSlotSalt)

		// Clone copies RunSlotSalt independently.
		cloned := tbl.Clone()
		require.Equal(t, wantSalt, cloned.RunSlotSalt)
		cloned.RunSlotSalt = 0x1234
		require.Equal(t, wantSalt, tbl.RunSlotSalt)

		// MarshalBinary / DecodeTable roundtrip preserves RunSlotSalt byte-identically.
		raw, err := tbl.MarshalBinary()
		require.NoError(t, err)
		require.Contains(t, string(raw), fmt.Sprintf(`"run_slot_salt":%d`, wantSalt))

		decoded, err := DecodeTable(raw)
		require.NoError(t, err)
		require.NoError(t, decoded.ValidateInvariants())
		require.Equal(t, wantSalt, decoded.RunSlotSalt)

		reEncoded, err := decoded.MarshalBinary()
		require.NoError(t, err)
		require.Equal(t, raw, reEncoded)
	})

	t.Run("legacy_omitted_run_slot_salt_decodes_to_zero", func(t *testing.T) {
		tbl := slotTestTable(t, 2, 2)
		require.Equal(t, uint64(0), tbl.RunSlotSalt)

		raw, err := tbl.MarshalBinary()
		require.NoError(t, err)
		require.NotContains(t, string(raw), `"run_slot_salt"`)

		decoded, err := DecodeTable(raw)
		require.NoError(t, err)
		require.NoError(t, decoded.ValidateInvariants())
		require.Equal(t, uint64(0), decoded.RunSlotSalt)
	})

	t.Run("NewRunSlotSalt", func(t *testing.T) {
		salt1, err := NewRunSlotSalt(nil)
		require.NoError(t, err)
		require.NotZero(t, salt1)

		salt2, err := NewRunSlotSalt(rand.Reader)
		require.NoError(t, err)
		require.NotZero(t, salt2)
		require.NotEqual(t, salt1, salt2)

		// Skips leading zero 8-byte block and returns next non-zero value.
		var buf [16]byte
		binary.LittleEndian.PutUint64(buf[8:16], 0xdeadbeef01020304)
		got, err := NewRunSlotSalt(bytes.NewReader(buf[:]))
		require.NoError(t, err)
		require.Equal(t, uint64(0xdeadbeef01020304), got)

		// All-zero reader fails cleanly instead of looping forever.
		_, err = NewRunSlotSalt(zeroReader{})
		require.ErrorIs(t, err, statestore.ErrInvalidArg)

		// Short read errors cleanly.
		_, err = NewRunSlotSalt(bytes.NewReader([]byte{1, 2, 3}))
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	})
}
