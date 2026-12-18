package cluster

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func TestCatchupDeltaStreamLegacyFrames(t *testing.T) {
	// these frames end at PacePrewarm and SnapshotInstanceID.  an older
	// decoder stops there and ignores the extension.
	oldReq, err := hex.DecodeString("07000000020000000000000003000000000000006300000000000000020000006e32070000006e323a3930303001000000000000000a00000000000000bc0a000000000000000000")
	require.NoError(t, err)
	oldResp, err := hex.DecodeString("0700000001630000000000000003000000000000002a00000000000000ef0d0000000000000000000000000000000000000100000000000000000000000000000000")
	require.NoError(t, err)
	req := CatchupStartReqMsg{
		ShardID: 7, Epoch: 2, Term: 3, SessionID: 99, FollowerID: "n2", FollowerAddr: "n2:9000",
		LocalTerm: 1, LocalLSN: 10, LocalPrefixHash: 0xabc,
	}
	resp := CatchupStartRespMsg{ShardID: 7, OK: true, SessionID: 99, Term: 3, SnapLSN: 42, PrefixHash: 0xdef, DeltaMode: true}
	gotReq, err := DecodeCatchupStartReq(oldReq)
	require.NoError(t, err)
	require.Equal(t, req, gotReq)
	gotResp, err := DecodeCatchupStartResp(oldResp)
	require.NoError(t, err)
	require.Equal(t, resp, gotResp)

	for _, flag := range []byte{0, 1} {
		req.SupportsDeltaStream, resp.DeltaStream = flag == 1, flag == 1
		ext := []byte{1, 0, 0, 0, flag}
		require.Equal(t, append(oldReq, ext...), EncodeCatchupStartReq(req))
		require.Equal(t, append(oldResp, ext...), EncodeCatchupStartResp(resp))
		extended := []byte{2, 0, 0, 0, flag, 42}
		gotReq, err = DecodeCatchupStartReq(append(oldReq, extended...))
		require.NoError(t, err)
		require.Equal(t, req, gotReq)
		gotResp, err = DecodeCatchupStartResp(append(oldResp, extended...))
		require.NoError(t, err)
		require.Equal(t, resp, gotResp)
	}

	for _, broken := range [][]byte{{0, 0, 0, 0}, {2, 0, 0, 0, 1}} {
		_, err = DecodeCatchupStartReq(append(oldReq, broken...))
		require.ErrorIs(t, err, ErrInvalidMessage)
		_, err = DecodeCatchupStartResp(append(oldResp, broken...))
		require.ErrorIs(t, err, ErrInvalidMessage)
	}
}

func TestCatchupDeltaChunkDecodeLimits(t *testing.T) {
	wire := EncodeCatchupDeltaChunkResp(CatchupDeltaChunkRespMsg{})
	binary.LittleEndian.PutUint32(wire[len(wire)-4:], ^uint32(0))
	_, err := DecodeCatchupDeltaChunkResp(wire)
	require.ErrorIs(t, err, ErrInvalidMessage)

	rec := wal.Record{Type: wal.RecKVOp, Payload: make([]byte, maxCatchupDeltaChunkBytes-replRecordHeaderBytes+1)}
	wire = EncodeCatchupDeltaChunkResp(CatchupDeltaChunkRespMsg{OK: true, Records: []wal.Record{rec}})
	_, err = DecodeCatchupDeltaChunkResp(wire)
	require.ErrorIs(t, err, ErrInvalidMessage)
	rec.Payload = rec.Payload[:len(rec.Payload)-1]
	wire = EncodeCatchupDeltaChunkResp(CatchupDeltaChunkRespMsg{OK: true, Records: []wal.Record{rec}})
	got, err := DecodeCatchupDeltaChunkResp(wire)
	require.NoError(t, err)
	require.Len(t, got.Records, 1)
	require.Len(t, got.Records[0].Payload, len(rec.Payload))
}

func TestCatchupDeltaChunkDispatch(t *testing.T) {
	var n Node
	req := CatchupDeltaChunkReqMsg{ShardID: 7, SessionID: 99, FollowerID: "n2", Term: 3, FromLSN: 42, PrevPrefixHash: 123}
	wire := EncodeCatchupDeltaChunkReq(req)
	id, payload, err := n.HandleRPC(t.Context(), MsgCatchupDeltaChunkReq, wire)
	require.NoError(t, err)
	require.Equal(t, MsgCatchupDeltaChunkResp, id)
	got, err := DecodeCatchupDeltaChunkResp(payload)
	require.NoError(t, err)
	require.Equal(t, CatchupDeltaChunkRespMsg{ShardID: req.ShardID, SessionID: req.SessionID, Term: req.Term, ErrMsg: ErrWrongShard.Error()}, got)

	var r Replica
	_, _, err = n.HandleRPC(t.Context(), MsgCatchupDeltaChunkReq, wire[:4])
	require.ErrorIs(t, err, ErrInvalidMessage)
	_, _, err = r.HandleRPC(t.Context(), MsgCatchupDeltaChunkReq, wire[:4])
	require.ErrorIs(t, err, ErrInvalidMessage)
}

func TestCatchupDeltaStreamStrippedFlags(t *testing.T) {
	for _, tc := range []struct {
		name                string
		stripReq, stripResp bool
	}{
		{"legacy_follower", true, false},
		{"legacy_primary", true, true},
		{"lost_stream_flag", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			primary, follower, store, mt, _ := newDeltaTracePair(t)
			const extensionBytes = 5
			mt.Register("p", func(ctx context.Context, id uint8, payload []byte) (uint8, []byte, error) {
				require.NotEqual(t, MsgCatchupDeltaChunkReq, id)
				if id != MsgCatchupStartReq {
					return primary.HandleRPC(ctx, id, payload)
				}
				// old followers omit the flag.  old primaries stop reading
				// before the extension and omit it from the reply.
				if tc.stripReq {
					payload = payload[:len(payload)-extensionBytes]
				}
				respID, data, err := primary.HandleRPC(ctx, id, payload)
				require.NoError(t, err)
				start, err := DecodeCatchupStartResp(data)
				require.NoError(t, err)
				require.True(t, start.DeltaMode)
				require.Equal(t, !tc.stripReq, start.DeltaStream)
				if tc.stripReq {
					require.Len(t, start.DeltaRecords, 3)
				}
				if tc.stripResp {
					data = data[:len(data)-extensionBytes]
				}
				return respID, data, nil
			})
			err := follower.RunCatchup(t.Context(), "p", sim.NewSimFS(sim.NewRand(2)))
			if tc.stripReq {
				require.NoError(t, err)
				require.Equal(t, uint64(4), store.AppliedLSN())
			} else {
				require.ErrorIs(t, err, ErrInvalidMessage)
				require.Equal(t, uint64(1), store.AppliedLSN())
			}
			requireDeltaReleased(t, primary, 1)
		})
	}
}
