package wire

import (
	"encoding/binary"
	"errors"
	"fmt"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/topology"
	"math"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func TestPartitionMessageIDsNonClient(t *testing.T) {
	ids := []uint8{
		MsgPartSnapReadReq, MsgPartSnapReadResp,
		MsgPartSnapInstallReq, MsgPartSnapInstallResp,
		MsgPartTailFetchReq, MsgPartTailFetchResp,
		MsgPartTailInstallReq, MsgPartTailInstallResp,
		MsgPartFreezeReq, MsgPartFreezeResp,
		MsgPartStatusReq, MsgPartStatusResp,
		MsgPartActivateReq, MsgPartActivateResp,
		MsgPartUnfreezeReq, MsgPartUnfreezeResp,
		MsgPartReclaimReq, MsgPartReclaimResp,
	}
	seen := make(map[uint8]bool, len(ids))
	for i, id := range ids {
		require.Equal(t, MinPartMigMsgID+uint8(i), id)
		require.False(t, seen[id], "duplicate message ID %d", id)
		seen[id] = true
		require.True(t, IsPartitionMigrationMessageID(id))
		require.False(t, IsClientMessageID(id), "partition migration msg ID %d must not be a client message ID", id)
	}
	require.Equal(t, MaxPartMigMsgID, ids[len(ids)-1])
	require.False(t, IsPartitionMigrationMessageID(MinPartMigMsgID-1))
	require.False(t, IsPartitionMigrationMessageID(MaxPartMigMsgID+1))
}

func TestPartitionErrorWrappingAndWireRoundTrip(t *testing.T) {
	require.ErrorIs(t, ErrPartStaleEpoch, partition.ErrStaleOwnershipEpoch)
	require.ErrorIs(t, ErrPartStaleEpoch, partition.ErrOwnershipEpochMismatch)
	require.ErrorIs(t, ErrPartFutureEpoch, partition.ErrFutureOwnershipEpoch)
	require.ErrorIs(t, ErrPartFutureEpoch, partition.ErrOwnershipEpochMismatch)
	require.ErrorIs(t, ErrPartNotFound, topology.ErrPartitionNotFound)
	require.ErrorIs(t, ErrPartSeqGap, partition.ErrNonContiguousSeq)

	cases := []struct {
		name     string
		in       error
		wantCode PartErrorCode
		wantIs   []error
	}{
		{
			name:     "nil",
			in:       nil,
			wantCode: PartErrNone,
		},
		{
			name:     "frozen",
			in:       fmt.Errorf("partition 4: %w", ErrPartFrozen),
			wantCode: PartErrFrozen,
			wantIs:   []error{ErrPartFrozen},
		},
		{
			name:     "stale_epoch",
			in:       fmt.Errorf("epoch 1 < 2: %w", ErrPartStaleEpoch),
			wantCode: PartErrStaleEpoch,
			wantIs:   []error{ErrPartStaleEpoch, partition.ErrStaleOwnershipEpoch, partition.ErrOwnershipEpochMismatch},
		},
		{
			name:     "partition_stale_epoch_direct",
			in:       partition.ErrStaleOwnershipEpoch,
			wantCode: PartErrStaleEpoch,
			wantIs:   []error{ErrPartStaleEpoch, partition.ErrStaleOwnershipEpoch},
		},
		{
			name:     "future_epoch",
			in:       fmt.Errorf("epoch 5 > 3: %w", ErrPartFutureEpoch),
			wantCode: PartErrFutureEpoch,
			wantIs:   []error{ErrPartFutureEpoch, partition.ErrFutureOwnershipEpoch, partition.ErrOwnershipEpochMismatch},
		},
		{
			name:     "not_found",
			in:       fmt.Errorf("group 2: %w", ErrPartNotFound),
			wantCode: PartErrNotFound,
			wantIs:   []error{ErrPartNotFound, topology.ErrPartitionNotFound},
		},
		{
			name:     "seq_gap",
			in:       fmt.Errorf("expected 4 got 6: %w", ErrPartSeqGap),
			wantCode: PartErrSeqGap,
			wantIs:   []error{ErrPartSeqGap, partition.ErrNonContiguousSeq},
		},
		{
			name:     "reclaimed",
			in:       ErrPartReclaimed,
			wantCode: PartErrReclaimed,
			wantIs:   []error{ErrPartReclaimed},
		},
		{
			name:     "target_dead",
			in:       ErrPartTargetDead,
			wantCode: PartErrTargetDead,
			wantIs:   []error{ErrPartTargetDead},
		},
		{
			name:     "wire_not_primary",
			in:       &NotPrimaryError{ShardID: 9, PrimaryNode: "n2", PrimaryAddr: "10.0.0.2:9000", Epoch: 4, Term: 7, Reason: "stepped down"},
			wantCode: PartErrWire,
			wantIs:   []error{topology.ErrNotPrimary},
		},
		{
			name:     "wire_wal_halted",
			in:       fmt.Errorf("disk io: %w", wal.ErrWALHalted),
			wantCode: PartErrWire,
			wantIs:   []error{wal.ErrWALHalted},
		},
		{
			name:     "generic",
			in:       errors.New("custom remote failure"),
			wantCode: PartErrGeneric,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pe := EncodePartError(tc.in)
			require.Equal(t, tc.wantCode, pe.Code)
			require.Equal(t, tc.in == nil, pe.OK())

			// Round-trip through binary codec via PartFreezeResp.
			raw := EncodePartFreezeResp(PartFreezeResp{FrozenAtSeq: 12, Committed: tc.in == nil, Err: pe})
			dec, err := DecodePartFreezeResp(raw)
			require.NoError(t, err)
			require.Equal(t, pe, dec.Err)

			out := dec.Err.Err()
			if tc.in == nil {
				require.NoError(t, out)
				return
			}
			require.Error(t, out)
			for _, want := range tc.wantIs {
				require.ErrorIs(t, out, want)
			}
			if tc.name == "wire_not_primary" {
				var npe *NotPrimaryError
				require.ErrorAs(t, out, &npe)
				require.Equal(t, uint32(9), npe.ShardID)
				require.Equal(t, "n2", npe.PrimaryNode)
				require.Equal(t, uint64(7), npe.Term)
			}
		})
	}
}

func TestPartTailBatchLastSeq(t *testing.T) {
	last, err := (PartTailBatch{FirstSeq: 10, BatchCount: 1}).LastSeq()
	require.NoError(t, err)
	require.Equal(t, partition.PartitionSeq(10), last)

	last, err = (PartTailBatch{FirstSeq: 10, BatchCount: 5}).LastSeq()
	require.NoError(t, err)
	require.Equal(t, partition.PartitionSeq(14), last)

	_, err = (PartTailBatch{FirstSeq: 0, BatchCount: 1}).LastSeq()
	require.ErrorIs(t, err, partition.ErrInvalidPartitionSeq)

	_, err = (PartTailBatch{FirstSeq: 1, BatchCount: 0}).LastSeq()
	require.ErrorIs(t, err, partition.ErrInvalidBatchCount)

	_, err = (PartTailBatch{FirstSeq: math.MaxUint64, BatchCount: 2}).LastSeq()
	require.ErrorIs(t, err, partition.ErrPartitionSeqOverflow)
}

func checkTruncateAndTrailing[T any](t *testing.T, enc []byte, decode func([]byte) (T, error)) {
	t.Helper()
	// Every strict prefix must fail with ErrInvalidMessage.
	for i := range len(enc) {
		_, err := decode(enc[:i])
		require.ErrorIs(t, err, ErrInvalidMessage, "prefix len %d/%d should fail", i, len(enc))
	}
	// Trailing bytes must fail with ErrInvalidMessage.
	withTrailing := append(append([]byte(nil), enc...), 0x00)
	_, err := decode(withTrailing)
	require.ErrorIs(t, err, ErrInvalidMessage, "trailing byte should fail")
}

func TestPartitionCodecRoundTripAndMalformed(t *testing.T) {
	t.Run("PartSnapReadReq", func(t *testing.T) {
		for _, in := range []PartSnapReadReq{
			{},
			{
				GroupID:        2,
				PartitionID:    42,
				OwnershipEpoch: 7,
				SnapID:         99,
				Cursor:         []byte("tenant-a/key-100"),
				MaxBytes:       1 << 20,
			},
		} {
			enc := EncodePartSnapReadReq(in)
			out, err := DecodePartSnapReadReq(enc)
			require.NoError(t, err)
			require.Equal(t, in, out)
			checkTruncateAndTrailing(t, enc, DecodePartSnapReadReq)

			// Verify decoded Cursor does not alias input wire buffer.
			if len(out.Cursor) > 0 {
				enc[len(enc)-5] ^= 0xff
				require.Equal(t, in.Cursor, out.Cursor)
			}
		}

		// CloseOnly == true encodes a trailing 0x01 byte; legacy frames without
		// the trailing byte decode cleanly with CloseOnly == false.
		closeReq := PartSnapReadReq{
			GroupID:        2,
			PartitionID:    42,
			OwnershipEpoch: 7,
			SnapID:         99,
			CloseOnly:      true,
		}
		encClose := EncodePartSnapReadReq(closeReq)
		decClose, err := DecodePartSnapReadReq(encClose)
		require.NoError(t, err)
		require.Equal(t, closeReq, decClose)

		// Stripping the trailing 0x01 yields the legacy CloseOnly == false frame.
		legacyRaw := encClose[:len(encClose)-1]
		decLegacy, err := DecodePartSnapReadReq(legacyRaw)
		require.NoError(t, err)
		require.False(t, decLegacy.CloseOnly)
		require.Equal(t, closeReq.SnapID, decLegacy.SnapID)

		// Invalid close_only flag values (0x00, 0x02) and trailing bytes must fail.
		for _, badFlag := range []byte{0x00, 0x02, 0xff} {
			bad := append(append([]byte(nil), legacyRaw...), badFlag)
			_, err := DecodePartSnapReadReq(bad)
			require.ErrorIs(t, err, ErrInvalidMessage)
		}
		withExtra := append(append([]byte(nil), encClose...), 0x01)
		_, err = DecodePartSnapReadReq(withExtra)
		require.ErrorIs(t, err, ErrInvalidMessage)
	})

	t.Run("PartSnapReadResp", func(t *testing.T) {
		for _, in := range []PartSnapReadResp{
			{},
			{
				SnapID:         123,
				SnapSeq:        456,
				OwnershipEpoch: 3,
				Entries: []PartSnapEntry{
					{Key: []byte("k1"), Value: []byte("v1")},
					{Key: []byte("k2"), Value: nil},
				},
				NextCursor: []byte("k2"),
				Done:       true,
				Err:        EncodePartError(ErrPartFrozen),
			},
		} {
			enc := EncodePartSnapReadResp(in)
			out, err := DecodePartSnapReadResp(enc)
			require.NoError(t, err)
			require.Equal(t, in, out)
			checkTruncateAndTrailing(t, enc, DecodePartSnapReadResp)
		}
	})

	t.Run("PartSnapInstallReq", func(t *testing.T) {
		for _, in := range []PartSnapInstallReq{
			{},
			{
				GroupID:       3,
				PartitionID:   17,
				ExpectedEpoch: 4,
				SnapID:        55,
				SnapSeq:       100,
				Entries: []PartSnapEntry{
					{Key: []byte("a"), Value: []byte("1")},
					{Key: []byte("b"), Value: []byte("2")},
				},
				Final:      true,
				TargetGen:  9,
				ChunkIndex: 13,
			},
		} {
			enc := EncodePartSnapInstallReq(in)
			out, err := DecodePartSnapInstallReq(enc)
			require.NoError(t, err)
			require.Equal(t, in, out)
			checkTruncateAndTrailing(t, enc, DecodePartSnapInstallReq)
		}
	})

	t.Run("PartSnapInstallResp", func(t *testing.T) {
		for _, in := range []PartSnapInstallResp{
			{},
			{DurableSeq: 88, SnapInstalled: true, Err: EncodePartError(ErrPartStaleEpoch)},
		} {
			enc := EncodePartSnapInstallResp(in)
			out, err := DecodePartSnapInstallResp(enc)
			require.NoError(t, err)
			require.Equal(t, in, out)
			checkTruncateAndTrailing(t, enc, DecodePartSnapInstallResp)
		}
	})

	t.Run("PartTailFetchReq", func(t *testing.T) {
		for _, in := range []PartTailFetchReq{
			{},
			{GroupID: 1, PartitionID: 5, OwnershipEpoch: 2, AfterSeq: 100, MaxBytes: 64 << 10},
		} {
			enc := EncodePartTailFetchReq(in)
			out, err := DecodePartTailFetchReq(enc)
			require.NoError(t, err)
			require.Equal(t, in, out)
			checkTruncateAndTrailing(t, enc, DecodePartTailFetchReq)
		}
	})

	t.Run("PartTailFetchResp", func(t *testing.T) {
		for _, in := range []PartTailFetchResp{
			{},
			{
				Batches: []PartTailBatch{
					{FirstSeq: 11, BatchCount: 2, Payload: []byte("batch-1")},
					{FirstSeq: 13, BatchCount: 1, Payload: []byte("batch-2")},
				},
				CommittedSeq: 13,
				Frozen:       true,
				FrozenAtSeq:  13,
				Err:          EncodePartError(&NotPrimaryError{ShardID: 1, PrimaryNode: "n3"}),
			},
		} {
			enc := EncodePartTailFetchResp(in)
			out, err := DecodePartTailFetchResp(enc)
			require.NoError(t, err)
			require.Equal(t, in, out)
			checkTruncateAndTrailing(t, enc, DecodePartTailFetchResp)
		}
	})

	t.Run("PartTailInstallReq", func(t *testing.T) {
		for _, in := range []PartTailInstallReq{
			{},
			{
				GroupID:       2,
				PartitionID:   9,
				ExpectedEpoch: 3,
				Batches: []PartTailBatch{
					{FirstSeq: 20, BatchCount: 3, Payload: []byte{1, 2, 3, 4}},
				},
				TargetGen: 11,
			},
		} {
			enc := EncodePartTailInstallReq(in)
			out, err := DecodePartTailInstallReq(enc)
			require.NoError(t, err)
			require.Equal(t, in, out)
			checkTruncateAndTrailing(t, enc, DecodePartTailInstallReq)
		}
	})

	t.Run("PartTailInstallResp", func(t *testing.T) {
		for _, in := range []PartTailInstallResp{
			{},
			{DurableSeq: 22, Err: EncodePartError(ErrPartSeqGap)},
		} {
			enc := EncodePartTailInstallResp(in)
			out, err := DecodePartTailInstallResp(enc)
			require.NoError(t, err)
			require.Equal(t, in, out)
			checkTruncateAndTrailing(t, enc, DecodePartTailInstallResp)
		}
	})

	t.Run("PartFreezeReq", func(t *testing.T) {
		for _, in := range []PartFreezeReq{
			{},
			{GroupID: 1, PartitionID: 7, ExpectedEpoch: 4},
		} {
			enc := EncodePartFreezeReq(in)
			out, err := DecodePartFreezeReq(enc)
			require.NoError(t, err)
			require.Equal(t, in, out)
			checkTruncateAndTrailing(t, enc, DecodePartFreezeReq)
		}
	})

	t.Run("PartFreezeResp", func(t *testing.T) {
		for _, in := range []PartFreezeResp{
			{},
			{FrozenAtSeq: 77, Committed: true, Err: EncodePartError(ErrPartStaleEpoch)},
		} {
			enc := EncodePartFreezeResp(in)
			out, err := DecodePartFreezeResp(enc)
			require.NoError(t, err)
			require.Equal(t, in, out)
			checkTruncateAndTrailing(t, enc, DecodePartFreezeResp)
		}
	})

	t.Run("PartStatusReq", func(t *testing.T) {
		for _, in := range []PartStatusReq{
			{},
			{GroupID: 4, PartitionID: 19},
		} {
			enc := EncodePartStatusReq(in)
			out, err := DecodePartStatusReq(enc)
			require.NoError(t, err)
			require.Equal(t, in, out)
			checkTruncateAndTrailing(t, enc, DecodePartStatusReq)
		}
	})

	t.Run("PartStatusResp", func(t *testing.T) {
		for _, in := range []PartStatusResp{
			{},
			{
				LocalEpoch:    5,
				Active:        true,
				Frozen:        true,
				FrozenAtSeq:   102,
				Reclaimed:     false,
				SnapInstalled: true,
				SnapEpoch:     5,
				DurableSeq:    102,
				Err:           EncodePartError(ErrPartNotFound),
			},
		} {
			enc := EncodePartStatusResp(in)
			out, err := DecodePartStatusResp(enc)
			require.NoError(t, err)
			require.Equal(t, in, out)
			checkTruncateAndTrailing(t, enc, DecodePartStatusResp)
		}
	})

	t.Run("PartActivateReq", func(t *testing.T) {
		for _, in := range []PartActivateReq{
			{},
			{GroupID: 2, PartitionID: 3, Epoch: 6, ExpectedSeq: 500, TargetGen: 14},
		} {
			enc := EncodePartActivateReq(in)
			out, err := DecodePartActivateReq(enc)
			require.NoError(t, err)
			require.Equal(t, in, out)
			checkTruncateAndTrailing(t, enc, DecodePartActivateReq)
		}
	})

	t.Run("PartActivateResp", func(t *testing.T) {
		for _, in := range []PartActivateResp{
			{},
			{Activated: true, Err: EncodePartError(ErrPartFutureEpoch)},
		} {
			enc := EncodePartActivateResp(in)
			out, err := DecodePartActivateResp(enc)
			require.NoError(t, err)
			require.Equal(t, in, out)
			checkTruncateAndTrailing(t, enc, DecodePartActivateResp)
		}
	})

	t.Run("PartUnfreezeReq", func(t *testing.T) {
		for _, in := range []PartUnfreezeReq{
			{},
			{GroupID: 1, PartitionID: 8, ExpectedEpoch: 2, NewEpoch: 4},
		} {
			enc := EncodePartUnfreezeReq(in)
			out, err := DecodePartUnfreezeReq(enc)
			require.NoError(t, err)
			require.Equal(t, in, out)
			checkTruncateAndTrailing(t, enc, DecodePartUnfreezeReq)
		}
	})

	t.Run("PartUnfreezeResp", func(t *testing.T) {
		for _, in := range []PartUnfreezeResp{
			{},
			{Unfrozen: true, Err: EncodePartError(ErrPartStaleEpoch)},
		} {
			enc := EncodePartUnfreezeResp(in)
			out, err := DecodePartUnfreezeResp(enc)
			require.NoError(t, err)
			require.Equal(t, in, out)
			checkTruncateAndTrailing(t, enc, DecodePartUnfreezeResp)
		}
	})

	t.Run("PartReclaimReq", func(t *testing.T) {
		for _, in := range []PartReclaimReq{
			{},
			{
				GroupID:            1,
				PartitionID:        11,
				ReclaimBelowEpoch:  3,
				TargetGen:          15,
				ExpectedLocalEpoch: 2,
				ExpectedSnapEpoch:  1,
			},
		} {
			enc := EncodePartReclaimReq(in)
			out, err := DecodePartReclaimReq(enc)
			require.NoError(t, err)
			require.Equal(t, in, out)
			checkTruncateAndTrailing(t, enc, DecodePartReclaimReq)
		}
	})

	t.Run("PartReclaimResp", func(t *testing.T) {
		for _, in := range []PartReclaimResp{
			{},
			{Reclaimed: true, Err: EncodePartError(ErrPartReclaimed)},
		} {
			enc := EncodePartReclaimResp(in)
			out, err := DecodePartReclaimResp(enc)
			require.NoError(t, err)
			require.Equal(t, in, out)
			checkTruncateAndTrailing(t, enc, DecodePartReclaimResp)
		}
	})
}

func TestPartitionCodecCorruptLengthBoundsAndBools(t *testing.T) {
	t.Run("oversized_snap_entry_count_rejected_without_oom", func(t *testing.T) {
		// Header for PartSnapReadResp: SnapID(8) + SnapSeq(8) + Epoch(8) + EntriesCount(4)
		buf := make([]byte, 28)
		binary.LittleEndian.PutUint32(buf[24:28], math.MaxUint32)
		_, err := DecodePartSnapReadResp(buf)
		require.ErrorIs(t, err, ErrInvalidMessage)

		binary.LittleEndian.PutUint32(buf[24:28], MaxPartSnapEntries+1)
		_, err = DecodePartSnapReadResp(buf)
		require.ErrorIs(t, err, ErrInvalidMessage)
	})

	t.Run("oversized_tail_batch_count_rejected_without_oom", func(t *testing.T) {
		buf := make([]byte, 24)
		binary.LittleEndian.PutUint32(buf[20:24], math.MaxUint32)
		_, err := DecodePartTailInstallReq(buf)
		require.ErrorIs(t, err, ErrInvalidMessage)

		binary.LittleEndian.PutUint32(buf[20:24], MaxPartTailBatches+1)
		_, err = DecodePartTailInstallReq(buf)
		require.ErrorIs(t, err, ErrInvalidMessage)
	})

	t.Run("oversized_cursor_rejected", func(t *testing.T) {
		buf := make([]byte, 36)
		// GroupID(4) + PartID(8) + Epoch(8) + SnapID(8) + CursorLen(4)
		binary.LittleEndian.PutUint32(buf[28:32], MaxPartCursorBytes+1)
		_, err := DecodePartSnapReadReq(buf)
		require.ErrorIs(t, err, ErrInvalidMessage)
	})

	t.Run("oversized_wire_error_msg_rejected", func(t *testing.T) {
		// PartActivateResp: Activated(1) + Code(2) + MsgLen(4)
		buf := make([]byte, 7)
		buf[0] = 0
		binary.LittleEndian.PutUint16(buf[1:3], uint16(PartErrFrozen))
		binary.LittleEndian.PutUint32(buf[3:7], MaxPartWireErrMsgBytes+1)
		_, err := DecodePartActivateResp(buf)
		require.ErrorIs(t, err, ErrInvalidMessage)
	})

	t.Run("invalid_bool_bytes_rejected", func(t *testing.T) {
		enc := EncodePartActivateResp(PartActivateResp{Activated: true})
		enc[0] = 2
		_, err := DecodePartActivateResp(enc)
		require.ErrorIs(t, err, ErrInvalidMessage)

		encStatus := EncodePartStatusResp(PartStatusResp{Active: true})
		encStatus[8] = 0xff // Active bool byte
		_, err = DecodePartStatusResp(encStatus)
		require.ErrorIs(t, err, ErrInvalidMessage)
	})

	t.Run("part_err_wire_with_wire_err_none_rejected", func(t *testing.T) {
		// Activated(1) + PartErrWire(2) + WireErrNone(2)
		buf := make([]byte, 5)
		buf[0] = 0
		binary.LittleEndian.PutUint16(buf[1:3], uint16(PartErrWire))
		binary.LittleEndian.PutUint16(buf[3:5], uint16(WireErrNone))
		_, err := DecodePartActivateResp(buf)
		require.ErrorIs(t, err, ErrInvalidMessage)

		// Defense in depth: DecodePartError never returns nil for non-None PartWireError.
		pe := PartWireError{Code: PartErrWire, Wire: WireError{Code: WireErrNone}}
		require.False(t, pe.OK())
		require.Error(t, pe.Err())

		// Encoder converts malformed PartErrWire(WireErrNone) to decodable PartErrGeneric.
		enc := EncodePartActivateResp(PartActivateResp{Err: pe})
		dec, err := DecodePartActivateResp(enc)
		require.NoError(t, err)
		require.Equal(t, PartErrGeneric, dec.Err.Code)
		require.Error(t, dec.Err.Err())
	})

	t.Run("encoder_enforces_decoder_bounds", func(t *testing.T) {
		require.Panics(t, func() {
			_ = EncodePartSnapReadReq(PartSnapReadReq{Cursor: make([]byte, MaxPartCursorBytes+1)})
		})

		// Oversized error messages are clamped safely to MaxPartWireErrMsgBytes.
		hugeMsg := make([]byte, MaxPartWireErrMsgBytes+512)
		for i := range hugeMsg {
			hugeMsg[i] = 'x'
		}
		enc := EncodePartReclaimResp(PartReclaimResp{
			Err: PartWireError{Code: PartErrGeneric, Msg: string(hugeMsg)},
		})
		dec, err := DecodePartReclaimResp(enc)
		require.NoError(t, err)
		require.Len(t, dec.Err.Msg, int(MaxPartWireErrMsgBytes))
	})
}
