package cluster

import (
	"context"
	"errors"
	"strings"
	"testing"

	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/oklog/ulid/v2"
)

// TestFinalizationClaimRenewSubOpIsReserved checks that a request with the
// reserved renew sub-op still decodes, and that a node answers it with an
// error that the client decodes.  the node does not touch a shard for it.
func TestFinalizationClaimRenewSubOpIsReserved(t *testing.T) {
	md := statev2.Metadata{
		ID: statev2.ID{RunID: ulid.MustNew(1_766_000_000_000, nil)},
	}
	full, err := EncodeFinalizationClaimReq(FinalizationClaimReq{
		Header:   ClientHeader{ShardID: 3},
		SubOp:    FinalizationClaimRenew,
		Metadata: md,
		HandleID: 42,
		TTLMS:    60_000,
	})
	if err != nil {
		t.Fatalf("EncodeFinalizationClaimReq: %v", err)
	}
	// a request without TTLMS has the shape of an acquire or release from an
	// older client.
	short := full[:len(full)-8]

	for name, payload := range map[string][]byte{
		"with ttl":    full,
		"without ttl": short,
	} {
		t.Run(name, func(t *testing.T) {
			req, err := DecodeFinalizationClaimReq(payload)
			if err != nil {
				t.Fatalf("DecodeFinalizationClaimReq: %v", err)
			}
			if req.SubOp != FinalizationClaimRenew || req.HandleID != 42 || req.Metadata.ID.RunID != md.ID.RunID {
				t.Fatalf("decoded request = %+v", req)
			}

			n := &Node{}
			msgID, b, err := n.handleFinalizationClaim(context.Background(), MsgFinalizationClaim, payload)
			if err != nil || msgID != MsgFinalizationClaim {
				t.Fatalf("handleFinalizationClaim: msgID=%d err=%v", msgID, err)
			}
			resp, err := DecodeFinalizationClaimResp(b)
			if err != nil {
				t.Fatalf("DecodeFinalizationClaimResp: %v", err)
			}
			if resp.Claimed || resp.HandleID != 0 {
				t.Fatalf("response = %+v, want no claim", resp)
			}
			werr := DecodeWireError(resp.Err)
			if !errors.Is(werr, ErrInvalidMessage) || !strings.Contains(werr.Error(), "renew is not supported") {
				t.Fatalf("response error = %v, want ErrInvalidMessage for the renew sub-op", werr)
			}
		})
	}
}
