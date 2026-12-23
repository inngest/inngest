package wire

import (
	"context"
	"encoding/binary"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
)

// Attribution identifies the caller for run and idempotency traffic reports.
// each zero UUID means unknown.  the node uses these IDs only for Top-K.
type Attribution struct {
	AccountID  uuid.UUID
	FunctionID uuid.UUID
	AppID      uuid.UUID
}

type attributionKey struct{}

// WithAttribution sets the IDs for record RPCs made with ctx.  a call replaces
// all three IDs so a missing ID cannot refer to a different run.
func WithAttribution(ctx context.Context, a Attribution) context.Context {
	return context.WithValue(ctx, attributionKey{}, a)
}

// AttributionFromContext extracts caller attribution IDs attached by WithAttribution.
func AttributionFromContext(ctx context.Context) Attribution {
	a, _ := ctx.Value(attributionKey{}).(Attribution)
	return a
}

// AttributionID formats id as a string, or empty string for uuid.Nil.
func AttributionID(id uuid.UUID) string {
	if id == uuid.Nil {
		return ""
	}
	return id.String()
}

const (
	attributionTag  = 1
	attributionSize = 3 * 16
	// AttributionFieldSize is the encoded TLV size in bytes of an Attribution extension field.
	AttributionFieldSize = 1 + 4 + attributionSize
)

// WireSize returns the encoded wire size in bytes for a (0 when all IDs are zero).
func (a Attribution) WireSize() int {
	if a == (Attribution{}) {
		return 0
	}
	return AttributionFieldSize
}

// older nodes skip the field after the request body.  omit it if the
// extra bytes would cause the transport to reject the request.
func (w *BinWriter) finishRecordRequest(a Attribution) []byte {
	if a != (Attribution{}) && len(w.Buf) <= tcp.MaxBulkFrameBytes-AttributionFieldSize {
		var ids [attributionSize]byte
		copy(ids[:16], a.AccountID[:])
		copy(ids[16:32], a.FunctionID[:])
		copy(ids[32:], a.AppID[:])
		w.PutExtField(attributionTag, ids[:])
	}
	return w.Buf
}

// read only after the decoder consumes the request body.  item data can
// end with the same bytes as the field.  incomplete IDs do not fail the RPC.
func (r *BinReader) finishRecordRequest(h *ClientHeader) error {
	tail := r.B[r.Off:]
	if len(tail) >= AttributionFieldSize && tail[0] == attributionTag && binary.LittleEndian.Uint32(tail[1:5]) == attributionSize {
		copy(h.Attribution.AccountID[:], tail[5:21])
		copy(h.Attribution.FunctionID[:], tail[21:37])
		copy(h.Attribution.AppID[:], tail[37:53])
		r.Off += AttributionFieldSize
	}
	return r.CheckDone()
}
