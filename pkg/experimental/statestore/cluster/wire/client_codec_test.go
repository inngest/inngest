package wire

import (
	"errors"
	"fmt"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/topology"
	"strings"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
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
	require.False(t, errors.Is(out, topology.ErrNotPrimary))
}

func TestWireErrOverloadedRoundTrip(t *testing.T) {
	reasons := []shard.OverloadReason{
		shard.OverloadWALPending,
		shard.OverloadOverlayBudget,
		shard.OverloadBackpressure,
		shard.OverloadDiskFull,
		shard.OverloadReason(99), // unknown/future reason survives wire transport
	}

	for _, reason := range reasons {
		t.Run(reason.String(), func(t *testing.T) {
			in := fmt.Errorf("rpc write on shard 7: %w", &shard.OverloadError{
				Reason: reason,
				Detail: "budget saturated",
			})
			we := EncodeWireError(in)
			require.Equal(t, WireErrOverloaded, we.Code)
			require.Equal(t, "budget saturated", we.Msg)
			require.Equal(t, []byte{byte(reason)}, we.Data)

			// Exercise binary framing round-trip as well as struct decode.
			var w BinWriter
			w.PutWireError(we)
			r := BinReader{B: w.Buf}
			framed, err := r.GetWireError()
			require.NoError(t, err)
			require.Equal(t, we, framed)

			out := DecodeWireError(framed)
			oe, ok := shard.IsOverload(out)
			require.True(t, ok, "expected *shard.OverloadError, got %T (%v)", out, out)
			require.Equal(t, reason, oe.Reason)
			require.Equal(t, "budget saturated", oe.Detail)
			require.Equal(t, fmt.Sprintf("statestore/shard: overloaded (%s): budget saturated", reason.String()), out.Error())
			require.Equal(t, 1, strings.Count(out.Error(), "statestore/shard: overloaded"), "error prefix must not be doubled: %q", out.Error())
			require.Equal(t, shard.ClassTransient, shard.Classify(out))
		})
	}

	t.Run("preserves_underlying_cause_without_doubling_prefix", func(t *testing.T) {
		in := &shard.OverloadError{
			Reason: shard.OverloadDiskFull,
			Detail: "wal volume low",
			Err:    errors.New("free bytes 5MiB < min 2GiB"),
		}
		out := DecodeWireError(EncodeWireError(in))
		oe, ok := shard.IsOverload(out)
		require.True(t, ok)
		require.Equal(t, shard.OverloadDiskFull, oe.Reason)
		require.Equal(t, "statestore/shard: overloaded (disk_full): wal volume low: free bytes 5MiB < min 2GiB", out.Error())
		require.Equal(t, 1, strings.Count(out.Error(), "statestore/shard: overloaded"))
	})

	t.Run("empty_data_defaults_to_unknown_reason", func(t *testing.T) {
		out := DecodeWireError(WireError{Code: WireErrOverloaded, Msg: "overloaded"})
		oe, ok := shard.IsOverload(out)
		require.True(t, ok)
		require.Equal(t, shard.OverloadUnknown, oe.Reason)
		require.Equal(t, "overloaded", oe.Detail)
	})

	t.Run("preserves_specific_sentinels_over_overload_wrapper", func(t *testing.T) {
		cases := []struct {
			name     string
			in       error
			wantCode WireErrorCode
			wantIs   error
		}{
			{
				name:     "wal_halted_wins",
				in:       &shard.OverloadError{Reason: shard.OverloadWALPending, Err: wal.ErrWALHalted},
				wantCode: WireErrWALHalted,
				wantIs:   wal.ErrWALHalted,
			},
			{
				name:     "kv_overlay_full_preserved",
				in:       &shard.OverloadError{Reason: shard.OverloadOverlayBudget, Err: kvstore.ErrOverlayFull},
				wantCode: WireErrKVOverlayFull,
				wantIs:   kvstore.ErrOverlayFull,
			},
			{
				name:     "queue_overlay_full_preserved",
				in:       &shard.OverloadError{Reason: shard.OverloadOverlayBudget, Err: stqueue.ErrOverlayFull},
				wantCode: WireErrQueueOverlayFull,
				wantIs:   stqueue.ErrOverlayFull,
			},
			{
				name:     "queue_arena_full_preserved",
				in:       &shard.OverloadError{Reason: shard.OverloadArenaMemory, Err: stqueue.ErrArenaFull},
				wantCode: WireErrQueueArenaFull,
				wantIs:   stqueue.ErrArenaFull,
			},
			{
				name:     "idem_overlay_full_limit_exceeded_preserved",
				in:       &shard.OverloadError{Reason: shard.OverloadOverlayBudget, Err: fmt.Errorf("%w: %w", ErrIdemOverlayFull, statestore.ErrLimitExceeded)},
				wantCode: WireErrLimitExceeded,
				wantIs:   statestore.ErrLimitExceeded,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				we := EncodeWireError(tc.in)
				require.Equal(t, tc.wantCode, we.Code)
				out := DecodeWireError(we)
				require.ErrorIs(t, out, tc.wantIs)
			})
		}
	})
}

func TestAdminClearNodeDegradedReqCodec(t *testing.T) {
	t.Run("round_trip", func(t *testing.T) {
		for _, nodeID := range []string{"node-1", "us-east-1a-storage-04", ""} {
			in := AdminClearNodeDegradedReq{NodeID: nodeID}
			encoded := EncodeAdminClearNodeDegradedReq(in)
			out, err := DecodeAdminClearNodeDegradedReq(encoded)
			require.NoError(t, err)
			require.Equal(t, in, out)
		}
	})

	t.Run("forward_compat_trailing_bytes_ignored", func(t *testing.T) {
		encoded := append(EncodeAdminClearNodeDegradedReq(AdminClearNodeDegradedReq{NodeID: "node-2"}), 0xde, 0xad)
		before := CodecTrailingBytesIgnored()
		out, err := DecodeAdminClearNodeDegradedReq(encoded)
		require.NoError(t, err)
		require.Equal(t, AdminClearNodeDegradedReq{NodeID: "node-2"}, out)
		require.GreaterOrEqual(t, CodecTrailingBytesIgnored(), before+2)
	})

	t.Run("malformed_inputs", func(t *testing.T) {
		cases := []struct {
			name string
			raw  []byte
		}{
			{name: "empty", raw: nil},
			{name: "truncated_len_prefix", raw: []byte{0x04, 0x00}},
			{name: "truncated_string_body", raw: []byte{0x06, 0x00, 0x00, 0x00, 'n', 'o', 'd'}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := DecodeAdminClearNodeDegradedReq(tc.raw)
				require.ErrorIs(t, err, ErrInvalidMessage)
			})
		}
	})
}
