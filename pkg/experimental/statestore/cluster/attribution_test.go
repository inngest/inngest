package cluster

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func TestAttributionWireCompatibility(t *testing.T) {
	req := RunIDReq{Header: ClientHeader{ShardID: 4, Epoch: 2, TableVersion: 8}, ID: ulid.Make()}
	base := EncodeRunIDReq(req)
	require.Len(t, base, 4+8+8+16)
	a := Attribution{AccountID: uuid.New(), FunctionID: uuid.New(), AppID: uuid.New()}
	tagged := req
	tagged.Header.Attribution = a
	wire := EncodeRunIDReq(tagged)
	require.Equal(t, base, wire[:len(base)])
	require.Len(t, wire, len(base)+attributionFieldSize)
	for cut := len(base); cut < len(wire); cut++ {
		decoded, err := DecodeRunIDReq(wire[:cut])
		require.NoError(t, err)
		require.Equal(t, req, decoded)
	}
	decoded, err := DecodeRunIDReq(append(wire, 0xde, 0xad))
	require.NoError(t, err)
	require.Equal(t, tagged, decoded)
	require.Equal(t, int64(len(base)), runOutcome(decoded.Header, decoded.ID, wire).writeBytes)

	// a step ID can contain a complete copy of the attribution field.
	steps := LoadStepsWithIDsReq{Header: req.Header, ID: req.ID, ItemIDs: []string{string(wire[len(base):])}}
	got, err := DecodeLoadStepsWithIDsReq(EncodeLoadStepsWithIDsReq(steps))
	require.NoError(t, err)
	require.Equal(t, steps, got)
}

func TestAttributionIsPerCall(t *testing.T) {
	a := Attribution{AccountID: uuid.New(), FunctionID: uuid.New(), AppID: uuid.New()}
	parent := WithAttribution(context.Background(), a)
	partial := Attribution{FunctionID: uuid.New()}
	child := WithAttribution(parent, partial)
	require.Equal(t, a, attributionFromContext(parent))
	require.Equal(t, partial, attributionFromContext(child))
	require.Zero(t, attributionFromContext(WithAttribution(parent, Attribution{})))
	require.Empty(t, attributionID(uuid.Nil))
}
